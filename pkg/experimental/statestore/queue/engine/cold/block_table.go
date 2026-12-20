package coldqueue

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// defaultMaxStagingBytes caps total buffered 64 KiB shared-slab staging
	// memory per ODirectFIFOWheelStore (128 MiB = 2,048 slabs; allocated lazily).
	// Doubled from 64 MiB to absorb concurrent cold-spill bursts across high
	// pointer fan-out before LRU-flushing partial shared slabs to disk.
	// Higher: better slab packing and fewer partial-slab write IOPS under burst
	// spills, at the cost of higher peak staging RAM per active queue shard.
	// Lower: tighter staging RAM ceiling, at the cost of more frequent partial
	// slab flushes and higher disk write-amp.
	defaultMaxStagingBytes int64 = 128 << 20
	// defaultMaxDedicatedBuffers caps concurrent in-RAM 4 MiB dedicated block
	// buffers (0x10/0x12) for promoted heavy-hitter FIFOs and wheel buckets (64;
	// allocated lazily). Doubled from 32 to cut LRU seal-and-evict churn during
	// high-fanout spills and multi-bucket wheel cascades.
	// Higher: keeps more hot heavy-hitter streams unsealed in RAM (fewer partial
	// 4 MiB seals), at the cost of up to 4 MiB extra peak RAM per active buffer.
	// Lower: bounds worst-case dedicated buffer RAM tighter, at the cost of more
	// frequent premature block seals and write-amp under wide bursts.
	defaultMaxDedicatedBuffers int = 64
	// defaultPromoteThresholdBytes (2 MiB = 32 × 64 KiB slots) and
	// defaultPromoteThresholdSegs (32 segments) trigger promoting a pointer's
	// cold FIFO from shared 64 KiB slabs (0x11) to dedicated 4 MiB blocks (0x10),
	// trading per-pointer isolation against shared-slab fragmentation.
	// Higher: fewer dedicated 4 MiB allocations for medium backlogs, at the cost
	// of longer shared-slab chains and higher defrag/reclaim overhead.
	// Lower: faster sequential pop I/O for heavy hitters, at the cost of more
	// partially filled 4 MiB blocks and dedicated-buffer pressure.
	defaultPromoteThresholdBytes int64 = 2 << 20 // 2 MiB (32 × 64 KiB slots)
	defaultPromoteThresholdSegs  int   = 32
	// defaultMaxOpenHandles caps lazily cached open block file descriptors per
	// store (2,048). Raised from 256 to eliminate open/close FD thrashing across
	// deep cold FIFO and multi-level timing-wheel working sets.
	// Higher: fewer open/close syscalls on cold reads, at the cost of higher
	// per-process FD usage across many mounted queue shards (check ulimit -n).
	// Lower: conserves OS file descriptors on dense nodes, at the cost of
	// open/close syscall churn during deep cold pop/cascade workloads.
	defaultMaxOpenHandles int = 2048
	// defaultStormThresholdBytes (16 MiB) is the per-bucket pending byte
	// threshold at which wheel writes bypass shared slabs directly into
	// dedicated 4 MiB wheel blocks (0x12) to contain scheduled-job storms.
	// Higher: keeps medium wheel buckets in shared slabs longer, at the cost of
	// higher shared-slab pressure during scheduled spikes.
	// Lower: isolates scheduled storms into dedicated blocks sooner, at the cost
	// of consuming dedicated-buffer slots on moderate buckets.
	defaultStormThresholdBytes int64 = 16 << 20 // 16 MiB
)

// Options configures ODirectFIFOWheelStore.
type Options struct {
	FS                    sys.FileStore
	Clock                 sys.Clock
	Logger                *slog.Logger
	IOPool                *sys.IOPool
	IOWorkers             int
	SyncIO                bool
	MaxStagingBytes       int64
	MaxDedicatedBuffers   int
	PromoteThresholdBytes int64
	MaxOpenHandles        int
	StormThresholdBytes   int64
}

// BlockState tracks the lifecycle state of a 4 MiB physical block.
type BlockState uint8

const (
	BlockStateFree BlockState = iota
	BlockStateAllocating
	BlockStateActive
	BlockStateSealed
	BlockStatePendingRecycle
	BlockStateRecycling
)

type ptrLaneKey struct {
	vshard VShardID
	ptr    PointerHash
	lane   LaneID
}

type wheelBucketKey struct {
	vshard        VShardID
	level         uint8
	bucketTimeSec int64
}

type sharedActiveKey struct {
	vshard VShardID
	parked bool
}

type retiredSlotKey struct {
	blockID    uint32
	blockEpoch uint64
	slotIdx    uint16
}

// coldSegRef represents one logical immutable (or active tail) cold segment in
// a FIFO chain or timing-wheel bucket: either a whole 0x10/0x12 block or one
// 64 KiB slot inside a 0x11 shared slab block.
type coldSegRef struct {
	blockID    uint32
	blockEpoch uint64
	blockType  BlockType
	slotIdx    uint16 // valid when blockType == BlockTypeFIFOSharedSlab
	seqNum     uint64

	vshard        VShardID
	ownerKind     uint8 // SlotOwnerFIFO or SlotOwnerWheel
	ptr           PointerHash
	lane          LaneID
	wheelLevel    uint8
	bucketTimeSec int64
	parked        bool

	minAtMS         int64
	maxAtMS         int64
	minGroupTS      int64
	maxGroupTS      int64
	minEnqueueLSN   uint64
	maxEnqueueLSN   uint64
	scrubBarrierLSN uint64

	totalItems      uint32
	consumedIdx     uint32
	consumedLSN     uint64
	readPage        uint16 // 1-based sequential read cursor page for 0x10/0x12
	readPageBaseIdx uint32 // item index starting at FirstRecOff of readPage
	layoutGen       uint64 // incremented when RAM dedicatedBuf pages are rebuilt (e.g., LanePriority sort)
	validBytes      int64
	usedPages       uint16 // for 0x10/0x12
	sealed          bool
	live            bool
}

// effectiveMinLSN returns max(minEnqueueLSN, scrubBarrierLSN) for seg, treating
// uninitialized math.MaxUint64 as 0.
func (seg *coldSegRef) effectiveMinLSN() uint64 {
	if seg == nil {
		return 0
	}
	minLSN := seg.minEnqueueLSN
	if minLSN == math.MaxUint64 {
		minLSN = 0
	}
	if seg.scrubBarrierLSN > minLSN {
		return seg.scrubBarrierLSN
	}
	return minLSN
}

const (
	// SharedOwnerKind bitmask values for 0x11 shared blocks. A legacy/pre-split
	// recovered block can contain both FIFO and Wheel slots and therefore have both
	// bits set so watermark pruning stays conservative for both pools.
	sharedKindFIFO  uint8 = 1 << 0
	sharedKindWheel uint8 = 1 << 1
)

// BlockMeta is the in-memory BlockTable entry for one physical 4 MiB block.
type BlockMeta struct {
	BlockID         uint32
	BlockEpoch      uint64
	BlockType       BlockType
	SharedOwnerKind uint8 // bitmask of sharedKindFIFO | sharedKindWheel for 0x11 shared blocks
	State           BlockState
	VShard          VShardID
	PointerHash     PointerHash
	Lane            LaneID
	Flags           uint8
	WheelLevel      uint8
	BucketTimeSec   int64
	SeqNum          uint64
	CreatedAtMS     int64

	MinAtMS         int64
	MaxAtMS         int64
	MinGroupTS      int64
	MaxGroupTS      int64
	MinEnqueueLSN   uint64
	MaxEnqueueLSN   uint64
	ScrubBarrierLSN uint64

	TotalItems int32
	LiveItems  int32
	TotalSlots int32
	LiveSlots  int32
	ValidBytes int64
	UsedPages  uint16

	PinnedCount         int32
	ReadPins            int32
	CkptPinnedSeq       uint64 // non-zero when the current durable 0x13 checkpoint for VShard depends on this block
	RecycleAfterCkptSeq uint64 // non-zero when physical recycle must wait until s.ckptSeq[VShard] >= RecycleAfterCkptSeq

	// empty scans rotate in retry order.  only wheel blocks wait
	// until the retry time so a draining bucket can empty first.
	scrubRetryMS      int64
	wheelScrubPending bool

	// For 0x10 / 0x12: the single segment belonging to this block.
	Seg *coldSegRef
	// For 0x11: per-slot segment references (nil if unused or freed).
	Slots [SharedSlotsPerBlock]*coldSegRef
	// For active 0x11 blocks: writer currently owning appends to this block, plus
	// deferred-free state when all existing slots drain while an off-lock slot write
	// or sync/seal is in flight (w.ioBusy == true). dedicatedFlushing provides the
	// equivalent guard for 0x10/0x12 dedicated blocks while flushDedicatedLocked
	// writes pages/footer off-lock.
	activeWriter         *sharedBlockWriter
	dedicatedFlushing    bool
	pendingFreeAfterIO   bool
	pendingFreeDeferCkpt bool

	// Cached full-file Castagnoli CRC32C for immutable sealed/pending-recycle blocks
	// (protected by s.mu). Cleared before recycling touches disk.
	cachedCRC32C   uint32
	cachedCRCSize  int64
	cachedCRCEpoch uint64
	hasCachedCRC   bool
}

func (m *BlockMeta) clearCachedCRC() {
	m.cachedCRC32C = 0
	m.cachedCRCSize = 0
	m.cachedCRCEpoch = 0
	m.hasCachedCRC = false
}

// stagingSlab is an in-RAM Tier-1 64 KiB staging buffer for either a FIFO
// pointer lane or a wheel bucket.
type stagingSlab struct {
	ownerKind     uint8 // SlotOwnerFIFO or SlotOwnerWheel
	vshard        VShardID
	ptr           PointerHash
	lane          LaneID
	parked        bool
	wheelLevel    uint8
	bucketTimeSec int64

	buf           []byte // capacity SharedSlotSize; items start at SlotHeaderSize
	payloadLen    int
	itemCount     uint32
	consumedIdx   uint32
	minAtMS       int64
	maxAtMS       int64
	minGroupTS    int64
	maxGroupTS    int64
	minEnqueueLSN uint64
	maxEnqueueLSN uint64

	// Global staging LRU links (newest at head, oldest at tail).
	lruPrev *stagingSlab
	lruNext *stagingSlab

	// popping is true while PopFIFO/AdvanceWheel/flushStagingSlabLocked is draining
	// or flushing this slab outside s.mu. Concurrent writers/flushers/evictors skip
	// or wait on popDone so flushed items are never double-delivered or mutated.
	popping  bool
	popDone  chan struct{}
	detached bool
	resetGen uint64
}

// sharedBlockWriter tracks an active 0x11 block receiving 64 KiB slots.
type sharedBlockWriter struct {
	ownerKind    uint8 // SlotOwnerFIFO or SlotOwnerWheel
	vshard       VShardID
	parked       bool
	blockID      uint32
	blockEpoch   uint64
	nextSlot     uint16
	syncedSlot   uint16
	needsRewrite bool // set on Fdatasync error so retry re-dirties slots (fsyncgate safety)
	ioBusy       bool // true while disk write/Fdatasync/seal I/O is running outside s.mu
	ioDone       chan struct{}
	entries      [SharedSlotsPerBlock]SlotDirEntry
}

// dedicatedBuf is an active Tier-2 4 MiB write buffer for a 0x10 or 0x12 block.
type dedicatedBuf struct {
	ownerKind     uint8 // SlotOwnerFIFO or SlotOwnerWheel
	vshard        VShardID
	ptr           PointerHash
	lane          LaneID
	wheelLevel    uint8
	bucketTimeSec int64

	blockID    uint32
	blockEpoch uint64
	blockType  BlockType
	seqNum     uint64
	seg        *coldSegRef

	// Page-aligned backing buffer containing pages 1..allocatedPages (index 0 = page 1).
	// bufPtr owns the pooled slice header; it is returned via releaseBufLocked only
	// after detached && !flushing so off-lock pwriteFull never races with pool reuse.
	bufPtr         *[]byte
	buf            []byte
	curPage        uint16 // 1..DataPagesPerBlock
	curPageOff     uint16 // 0..PagePayloadCapacity
	curPageFirst   uint16 // NoFirstRecOff if none yet
	curPageItems   uint16
	curPageMaxAtMS int64

	flushedPages    uint16
	unflushedMinLSN uint64
	unflushedMaxLSN uint64

	pageFirstRecOff [DataPagesPerBlock]uint16
	sortedDirty     bool    // true when LanePriority items were appended out of (AtMS, ItemIDHash) order
	lastAtMS        int64   // AtMS of last item in buffer (tracks monotonic sortedness)
	lastItemIDHash  ItemKey // ItemIDHash of last item in buffer
	totalItems      uint32
	totalValidBytes uint32
	minAtMS         int64
	maxAtMS         int64
	minGroupTS      int64
	maxGroupTS      int64
	minEnqueueLSN   uint64
	maxEnqueueLSN   uint64

	// Global dedicated-buffer LRU links (newest at head, oldest at tail).
	lruPrev *dedicatedBuf
	lruNext *dedicatedBuf
	inLRU   bool

	// flushing is true while flushDedicatedLocked performs disk I/O outside s.mu.
	flushing  bool
	flushDone chan struct{}
	detached  bool
	resetGen  uint64
}

type ptrFIFOState struct {
	vshard              VShardID
	ptr                 PointerHash
	lane                LaneID
	parked              bool
	nextSeqNum          uint64
	segs                []*coldSegRef
	staging             *stagingSlab
	dedicated           *dedicatedBuf
	allocatingDedicated chan struct{}
	tier2Bytes          int64
	tier1Segs           int
}

type wheelBucketState struct {
	vshard              VShardID
	level               uint8
	bucketTimeSec       int64
	nextSeqNum          uint64
	maxSegEpoch         uint64
	segs                []*coldSegRef
	staging             *stagingSlab
	dedicated           *dedicatedBuf
	allocatingDedicated chan struct{}
	tier2Bytes          int64
	tier1Segs           int
}

type openHandle struct {
	blockID  uint32
	file     sys.File
	inUse    int
	evicting bool
	prev     *openHandle
	next     *openHandle
}

type snapshotPin struct {
	pinID    uint64
	files    map[string]SnapshotFile
	blockIDs []uint32
}

type pendingSnapBlock struct {
	blockID       uint32
	blockType     BlockType
	blockEpoch    uint64
	meta          *BlockMeta
	cachedCRC32C  uint32
	cachedCRCSize int64
	hasCachedCRC  bool
}

type pendingSnapshotPin struct {
	pinID     uint64
	pinGen    uint64
	live      []pendingSnapBlock
	pinnedIDs []uint32
}

// ODirectFIFOWheelStore is a no-LSM 4 MiB O_DIRECT FIFO-segment and
// disk-backed hierarchical timing wheel implementation of ColdQueueStore.
type ODirectFIFOWheelStore struct {
	fs         sys.FileStore
	clock      sys.Clock
	logger     *slog.Logger
	io         *sys.IOPool
	ownsIOPool bool
	dirLock    io.Closer

	maxStagingBytes       int64
	maxDedicatedBuffers   int
	promoteThresholdBytes int64
	maxOpenHandles        int
	stormThresholdBytes   int64

	// mu (QueueCold) protects block table, chains, wheel, checkpoints, pins, and stats.
	mu lockrank.Mutex[lockrank.QueueCold]
	// ioMu (QueueColdIO) protects open-file handle LRU; strictly ordered after mu.
	ioMu lockrank.Mutex[lockrank.QueueColdIO]

	closed       bool
	needsCatchup bool

	// Lifecycle fencing for off-lock disk I/O and state resets (protected by mu).
	activeOffLockIO int
	offLockIODone   chan struct{}
	resetGen        uint64
	inRecover       bool
	recoverDone     chan struct{}

	// BlockTable & allocator
	blocks         map[uint32]*BlockMeta
	freeBlocks     []uint32
	nextBlockID    uint32
	nextBlockEpoch uint64

	// FIFO state
	fifos                   map[ptrLaneKey]*ptrFIFOState
	parkedPtrs              map[ptrKey]bool
	popWatermarks           map[ptrLaneKey]uint64
	popWatermarkBlockEpoch  map[ptrLaneKey]uint64
	popWatermarkSharedEpoch map[ptrLaneKey]uint64

	// Wheel state
	wheel                       map[wheelBucketKey]*wheelBucketState
	wheelIndex                  map[wheelLevelKey]*wheelSecTree
	wheelSeqWatermarks          map[wheelBucketKey]uint64
	wheelSeqWatermarkBlockEpoch map[wheelBucketKey]uint64

	// Shared 0x11 active writers segregated by owner pool (FIFO vs Wheel) and vshard+parked.
	activeSharedFIFO      map[sharedActiveKey]*sharedBlockWriter
	activeSharedWheel     map[sharedActiveKey]*sharedBlockWriter
	allocatingSharedFIFO  map[sharedActiveKey]chan struct{}
	allocatingSharedWheel map[sharedActiveKey]chan struct{}

	// Tier-1 staging slab LRU
	stagingHead  *stagingSlab
	stagingTail  *stagingSlab
	stagingCount int64

	// Tier-2 dedicated buffer LRU & strict cap tracking
	dedicatedHead          *dedicatedBuf
	dedicatedTail          *dedicatedBuf
	allocatedDedicatedBufs int
	dedicatedWait          chan struct{}

	// Checkpoints (0x13) per vshard
	ckptBlocks      map[VShardID][]uint32
	ckptData        map[VShardID]CheckpointData
	ckptSeq         map[VShardID]uint64
	ckptAllocSeq    map[VShardID]uint64
	wheelFastFwds   map[uint32]WheelFastForwardEntry // blockID -> fast-forward entry
	retiredSlots    map[retiredSlotKey]struct{}      // mid-chain retired 0x11 slots until block physically recycled
	maxPersistedLSN uint64

	// Snapshot pins
	nextPinID   uint64
	pins        map[uint64]*snapshotPin
	pendingPins map[uint64]*pendingSnapshotPin

	// Open handle LRU (protected exclusively by ioMu)
	ioClosed   bool
	handles    map[uint32]*openHandle
	handleHead *openHandle
	handleTail *openHandle

	inspection inspectionCounters

	// Cumulative counters (protected by mu)
	bytesWritten int64
	bytesRead    int64
	blocksFreed  int64
	defragCycles int64
	fastForwards int64

	closeOnce           sync.Once
	hasPendingBlockWork atomic.Bool
}

type ptrKey struct {
	vshard VShardID
	ptr    PointerHash
}

var (
	_ ColdQueueStore           = (*ODirectFIFOWheelStore)(nil)
	_ InstallPhasedColdStore   = (*ODirectFIFOWheelStore)(nil)
	_ CheckpointCutPruner      = (*ODirectFIFOWheelStore)(nil)
	_ ColdWheelInspectionStore = (*ODirectFIFOWheelStore)(nil)
	_ ColdMaintenanceStore     = (*ODirectFIFOWheelStore)(nil)
)

// Open constructs and initializes an ODirectFIFOWheelStore on opts.FS.
// Call Recover(ctx) to reload existing on-disk blocks after opening an existing directory.
func Open(opts Options) (*ODirectFIFOWheelStore, error) {
	if opts.FS == nil {
		return nil, fmt.Errorf("%w: nil FS", ErrInvalidArg)
	}
	if opts.Clock == nil {
		opts.Clock = sys.NewRealClock()
	}
	if opts.MaxStagingBytes <= 0 {
		opts.MaxStagingBytes = defaultMaxStagingBytes
	}
	if opts.MaxDedicatedBuffers <= 0 {
		opts.MaxDedicatedBuffers = defaultMaxDedicatedBuffers
	}
	if opts.PromoteThresholdBytes <= 0 {
		opts.PromoteThresholdBytes = defaultPromoteThresholdBytes
	}
	if opts.MaxOpenHandles <= 0 {
		opts.MaxOpenHandles = defaultMaxOpenHandles
	}
	if opts.StormThresholdBytes <= 0 {
		opts.StormThresholdBytes = defaultStormThresholdBytes
	}

	var dirLock io.Closer
	if locker, ok := opts.FS.(sys.Locker); ok {
		var err error
		dirLock, err = locker.Lock(DirLockFile)
		if err != nil {
			return nil, fmt.Errorf("coldqueue: lock directory: %w", err)
		}
	}

	ioPool := opts.IOPool
	ownsPool := false
	if ioPool == nil {
		syncMode := opts.SyncIO || opts.IOWorkers <= 0
		ioPool = sys.NewIOPool(opts.IOWorkers, syncMode)
		ownsPool = true
	}

	s := &ODirectFIFOWheelStore{
		fs:                          opts.FS,
		clock:                       opts.Clock,
		logger:                      opts.Logger,
		io:                          ioPool,
		ownsIOPool:                  ownsPool,
		dirLock:                     dirLock,
		maxStagingBytes:             opts.MaxStagingBytes,
		maxDedicatedBuffers:         opts.MaxDedicatedBuffers,
		promoteThresholdBytes:       opts.PromoteThresholdBytes,
		maxOpenHandles:              opts.MaxOpenHandles,
		stormThresholdBytes:         opts.StormThresholdBytes,
		blocks:                      make(map[uint32]*BlockMeta),
		nextBlockID:                 1,
		nextBlockEpoch:              1,
		fifos:                       make(map[ptrLaneKey]*ptrFIFOState),
		parkedPtrs:                  make(map[ptrKey]bool),
		popWatermarks:               make(map[ptrLaneKey]uint64),
		popWatermarkBlockEpoch:      make(map[ptrLaneKey]uint64),
		popWatermarkSharedEpoch:     make(map[ptrLaneKey]uint64),
		wheel:                       make(map[wheelBucketKey]*wheelBucketState),
		wheelIndex:                  make(map[wheelLevelKey]*wheelSecTree),
		wheelSeqWatermarks:          make(map[wheelBucketKey]uint64),
		wheelSeqWatermarkBlockEpoch: make(map[wheelBucketKey]uint64),
		activeSharedFIFO:            make(map[sharedActiveKey]*sharedBlockWriter),
		activeSharedWheel:           make(map[sharedActiveKey]*sharedBlockWriter),
		allocatingSharedFIFO:        make(map[sharedActiveKey]chan struct{}),
		allocatingSharedWheel:       make(map[sharedActiveKey]chan struct{}),
		ckptBlocks:                  make(map[VShardID][]uint32),
		ckptData:                    make(map[VShardID]CheckpointData),
		ckptSeq:                     make(map[VShardID]uint64),
		ckptAllocSeq:                make(map[VShardID]uint64),
		wheelFastFwds:               make(map[uint32]WheelFastForwardEntry),
		retiredSlots:                make(map[retiredSlotKey]struct{}),
		nextPinID:                   1,
		pins:                        make(map[uint64]*snapshotPin),
		pendingPins:                 make(map[uint64]*pendingSnapshotPin),
		handles:                     make(map[uint32]*openHandle),
	}

	if s.HasInstallMarker() {
		s.needsCatchup = true
	}

	return s, nil
}

// Close releases all cached file handles, stops the owned IOPool (if any), and unlocks the directory.
func (s *ODirectFIFOWheelStore) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.refreshPendingBlockWorkLocked()
		s.notifyDedicatedWaitLocked()
		s.waitOffLockIOLocked()
		s.releaseAllDedicatedBufsLocked()
		s.refreshPendingBlockWorkLocked()
		toClose := s.detachAllHandlesLocked(true)
		s.mu.Unlock()

		for _, f := range toClose {
			_ = f.Close()
		}
		if s.ownsIOPool && s.io != nil {
			s.io.Close()
		}
		if s.dirLock != nil {
			closeErr = s.dirLock.Close()
		}
	})
	return closeErr
}

func (s *ODirectFIFOWheelStore) beginOffLockIOLocked() {
	s.activeOffLockIO++
}

func (s *ODirectFIFOWheelStore) endOffLockIOLocked() {
	if s.activeOffLockIO > 0 {
		s.activeOffLockIO--
	}
	if s.activeOffLockIO == 0 && s.offLockIODone != nil {
		close(s.offLockIODone)
		s.offLockIODone = nil
	}
}

func (s *ODirectFIFOWheelStore) waitOffLockIOLocked() {
	for s.activeOffLockIO > 0 {
		if s.offLockIODone == nil {
			s.offLockIODone = make(chan struct{})
		}
		ch := s.offLockIODone
		s.mu.Unlock()
		<-ch
		s.mu.Lock()
	}
}

func (s *ODirectFIFOWheelStore) waitLifecycleQuiescentLocked() {
	for s.activeOffLockIO > 0 || s.inRecover {
		var ch chan struct{}
		if s.activeOffLockIO > 0 {
			if s.offLockIODone == nil {
				s.offLockIODone = make(chan struct{})
			}
			ch = s.offLockIODone
		} else {
			if s.recoverDone == nil {
				s.recoverDone = make(chan struct{})
			}
			ch = s.recoverDone
		}
		s.mu.Unlock()
		<-ch
		s.mu.Lock()
	}
}

func (s *ODirectFIFOWheelStore) checkOpenLocked() error {
	if s.closed {
		return ErrStoreClosed
	}
	if s.needsCatchup {
		return ErrNeedsCatchup
	}
	return nil
}

// --- Open-File Handle LRU (strictly under s.ioMu, rank QueueColdIO) ---

func (s *ODirectFIFOWheelStore) moveHandleToFrontLocked(h *openHandle) {
	if s.handleHead == h {
		return
	}
	s.unlinkHandleLocked(h)
	h.prev = nil
	h.next = s.handleHead
	if s.handleHead != nil {
		s.handleHead.prev = h
	} else {
		s.handleTail = h
	}
	s.handleHead = h
}

func (s *ODirectFIFOWheelStore) unlinkHandleLocked(h *openHandle) {
	if h.prev != nil {
		h.prev.next = h.next
	} else if s.handleHead == h {
		s.handleHead = h.next
	}
	if h.next != nil {
		h.next.prev = h.prev
	} else if s.handleTail == h {
		s.handleTail = h.prev
	}
	h.prev = nil
	h.next = nil
}

func (s *ODirectFIFOWheelStore) acquireHandle(blockID uint32) (*openHandle, error) {
	s.ioMu.Lock()
	if s.ioClosed {
		s.ioMu.Unlock()
		return nil, ErrStoreClosed
	}
	if h, ok := s.handles[blockID]; ok {
		h.inUse++
		s.moveHandleToFrontLocked(h)
		s.ioMu.Unlock()
		return h, nil
	}
	s.ioMu.Unlock()

	f, err := s.fs.Open(blockFileName(blockID))
	if err != nil {
		return nil, err
	}

	var toClose []sys.File
	s.ioMu.Lock()
	if s.ioClosed {
		s.ioMu.Unlock()
		_ = f.Close()
		return nil, ErrStoreClosed
	}
	if existing, ok := s.handles[blockID]; ok {
		existing.inUse++
		s.moveHandleToFrontLocked(existing)
		s.ioMu.Unlock()
		_ = f.Close()
		return existing, nil
	}
	h := &openHandle{
		blockID: blockID,
		file:    f,
		inUse:   1,
	}
	s.handles[blockID] = h
	h.next = s.handleHead
	if s.handleHead != nil {
		s.handleHead.prev = h
	} else {
		s.handleTail = h
	}
	s.handleHead = h

	// Evict least recently used idle handles if above cap.
	cur := s.handleTail
	for len(s.handles) > s.maxOpenHandles && cur != nil {
		prev := cur.prev
		if cur != h && cur.inUse == 0 {
			delete(s.handles, cur.blockID)
			s.unlinkHandleLocked(cur)
			cur.evicting = true
			toClose = append(toClose, cur.file)
		}
		cur = prev
	}
	s.ioMu.Unlock()

	for _, cf := range toClose {
		_ = cf.Close()
	}
	return h, nil
}

func (s *ODirectFIFOWheelStore) releaseHandle(h *openHandle) {
	if h == nil {
		return
	}
	var closeFile sys.File
	s.ioMu.Lock()
	h.inUse--
	if h.evicting && h.inUse == 0 {
		closeFile = h.file
	}
	s.ioMu.Unlock()
	if closeFile != nil {
		_ = closeFile.Close()
	}
}

func (s *ODirectFIFOWheelStore) evictHandle(blockID uint32) {
	var closeFile sys.File
	s.ioMu.Lock()
	if h, ok := s.handles[blockID]; ok {
		delete(s.handles, blockID)
		s.unlinkHandleLocked(h)
		h.evicting = true
		if h.inUse == 0 {
			closeFile = h.file
		}
	}
	s.ioMu.Unlock()
	if closeFile != nil {
		_ = closeFile.Close()
	}
}

func (s *ODirectFIFOWheelStore) detachAllHandlesLocked(markClosed bool) []sys.File {
	var toClose []sys.File
	s.ioMu.Lock()
	if markClosed {
		s.ioClosed = true
	}
	for id, h := range s.handles {
		delete(s.handles, id)
		h.prev = nil
		h.next = nil
		h.evicting = true
		if h.inUse == 0 {
			toClose = append(toClose, h.file)
		}
	}
	s.handleHead = nil
	s.handleTail = nil
	s.ioMu.Unlock()
	return toClose
}

func (s *ODirectFIFOWheelStore) closeAllHandles() {
	for _, f := range s.detachAllHandlesLocked(false) {
		_ = f.Close()
	}
}

// --- Aligned I/O helpers through IOPool ---

func (s *ODirectFIFOWheelStore) pwriteFull(f sys.File, data []byte, off int64) error {
	written := 0
	for written < len(data) {
		n, err := s.io.Pwrite(f, data[written:], off+int64(written))
		if n > 0 {
			written += n
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func (s *ODirectFIFOWheelStore) preadFull(f sys.File, buf []byte, off int64) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := s.io.Pread(f, buf[total:], off+int64(total))
		if n > 0 {
			total += n
		}
		if err != nil {
			if errors.Is(err, io.EOF) && total == len(buf) {
				return total, nil
			}
			return total, err
		}
		if n == 0 {
			return total, io.EOF
		}
	}
	return total, nil
}

// --- Block Allocation & Recycling ---

// allocateBlockLocked reserves a blockID under s.mu in transitional
// BlockStateAllocating, releases s.mu while writing and syncing its write-once
// Page 0 header via IOPool, and re-acquires s.mu to finalize BlockStateActive
// (or roll back cleanly on I/O error or concurrent close).
// the caller locks s.mu on entry, and s.mu is still locked on return.
func (s *ODirectFIFOWheelStore) allocateBlockLocked(hdr BlockHeader) (*BlockMeta, error) {
	if err := s.checkOpenLocked(); err != nil {
		return nil, err
	}

	var blockID uint32
	reused := false
	if len(s.freeBlocks) > 0 {
		blockID = s.freeBlocks[0]
		s.freeBlocks = s.freeBlocks[1:]
		reused = true
	} else {
		blockID = s.nextBlockID
		s.nextBlockID++
	}

	prevMeta := s.blocks[blockID]
	epoch := s.nextBlockEpoch
	if prevMeta != nil && epoch <= prevMeta.BlockEpoch {
		epoch = prevMeta.BlockEpoch + 1
	}
	s.nextBlockEpoch = epoch + 1

	hdr.BlockID = blockID
	hdr.BlockEpoch = epoch
	if hdr.PrevBlockID == 0 {
		hdr.PrevBlockID = NoPrevBlockID
	}

	var sharedOwnerKind uint8
	if hdr.BlockType == BlockTypeFIFOSharedSlab {
		if hdr.Flags&BlockFlagSharedWheel != 0 {
			sharedOwnerKind = sharedKindWheel
		} else {
			sharedOwnerKind = sharedKindFIFO
		}
	}

	meta := &BlockMeta{
		BlockID:         blockID,
		BlockEpoch:      epoch,
		BlockType:       hdr.BlockType,
		SharedOwnerKind: sharedOwnerKind,
		State:           BlockStateAllocating,
		VShard:          hdr.VShardID,
		PointerHash:     hdr.PointerHash,
		Lane:            hdr.LaneID,
		Flags:           hdr.Flags,
		WheelLevel:      hdr.WheelLevel,
		BucketTimeSec:   hdr.BucketTimeSec,
		SeqNum:          hdr.SeqNum,
		MinAtMS:         EmptyWatermarkMS,
		MaxAtMS:         math.MinInt64,
		MinGroupTS:      math.MaxInt64,
		MaxGroupTS:      0,
		MinEnqueueLSN:   math.MaxUint64,
		ScrubBarrierLSN: hdr.ScrubBarrierLSN,
	}
	s.blocks[blockID] = meta
	s.refreshPendingBlockWorkLocked()

	page0 := encodeBlockHeaderPage(hdr)
	allocGen := s.resetGen
	s.beginOffLockIOLocked()

	// Perform all file creation, Page 0 write, truncate, Fdatasync, and SyncDir
	// strictly OUTSIDE s.mu so slow disk syncs never stall concurrent operations.
	s.mu.Unlock()

	var ioErr error
	fileTouched := false
	h, err := s.acquireHandle(blockID)
	if err != nil {
		ioErr = err
	} else {
		fileTouched = true
		ioErr = s.pwriteFull(h.file, page0[:], 0)
		if ioErr == nil && reused {
			// If reusing a previously larger block file, ensure no stale tail remains.
			ioErr = s.io.Truncate(h.file, PageSize)
		}
		if ioErr == nil {
			ioErr = s.io.Fdatasync(h.file)
		}
		s.releaseHandle(h)
		if ioErr == nil {
			ioErr = s.io.SyncDir(s.fs)
		}
	}

	s.mu.Lock()
	s.endOffLockIOLocked()

	rollbackAllocLocked := func() {
		if s.resetGen != allocGen || s.blocks[blockID] != meta {
			return
		}
		if reused {
			if prevMeta != nil {
				if epoch > prevMeta.BlockEpoch {
					prevMeta.BlockEpoch = epoch
				}
				prevMeta.clearCachedCRC()
				prevMeta.State = BlockStateFree
				s.blocks[blockID] = prevMeta
			} else {
				s.blocks[blockID] = &BlockMeta{
					BlockID:    blockID,
					BlockEpoch: epoch,
					BlockType:  BlockTypeFree,
					State:      BlockStateFree,
				}
			}
			s.freeBlocks = append([]uint32{blockID}, s.freeBlocks...)
		} else if s.nextBlockID == blockID+1 && !fileTouched {
			delete(s.blocks, blockID)
			s.nextBlockID--
		} else {
			// Another goroutine already allocated a higher blockID or the file was
			// touched on disk; place blockID on freeBlocks with bumped epoch so reuse
			// safely overwrites and truncates it without leaking block IDs.
			s.blocks[blockID] = &BlockMeta{
				BlockID:    blockID,
				BlockEpoch: epoch,
				BlockType:  BlockTypeFree,
				State:      BlockStateFree,
			}
			s.freeBlocks = append(s.freeBlocks, blockID)
		}
		s.refreshPendingBlockWorkLocked()
	}

	if ioErr != nil {
		rollbackAllocLocked()
		return nil, ioErr
	}
	if err := s.checkOpenLocked(); err != nil {
		rollbackAllocLocked()
		return nil, err
	}
	if s.resetGen != allocGen || s.blocks[blockID] != meta {
		return nil, ErrNeedsCatchup
	}

	s.bytesWritten += PageSize
	meta.CreatedAtMS = s.clock.NowMS()
	meta.State = BlockStateActive
	return meta, nil
}

// isCheckpointPinnedLocked reports whether meta's on-disk contents must remain
// intact until a durable 0x13 checkpoint supersedes it. Physical recycling is
// deferred both for blocks pinned by a prior durable checkpoint (CkptPinnedSeq)
// AND for blocks written and drained/retired before a superseding checkpoint
// commits (RecycleAfterCkptSeq), preventing data loss on crash between a
// DRAM-only PopFIFO/AdvanceWheel/Defrag and the next durable WriteCheckpoint.
func (s *ODirectFIFOWheelStore) isCheckpointPinnedLocked(meta *BlockMeta) bool {
	if meta == nil || meta.BlockType == BlockTypeCheckpointMeta {
		return false
	}
	cur := s.ckptSeq[meta.VShard]
	if meta.RecycleAfterCkptSeq > 0 && cur < meta.RecycleAfterCkptSeq {
		return true
	}
	if meta.CkptPinnedSeq > 0 && cur <= meta.CkptPinnedSeq {
		return true
	}
	return false
}

func (s *ODirectFIFOWheelStore) sharedPoolLocked(ownerKind uint8) (map[sharedActiveKey]*sharedBlockWriter, map[sharedActiveKey]chan struct{}) {
	if ownerKind == SlotOwnerWheel {
		return s.activeSharedWheel, s.allocatingSharedWheel
	}
	return s.activeSharedFIFO, s.allocatingSharedFIFO
}

func (s *ODirectFIFOWheelStore) isSharedWriterBusyLocked(meta *BlockMeta) bool {
	if meta == nil || meta.BlockType != BlockTypeFIFOSharedSlab {
		return false
	}
	if meta.activeWriter != nil && meta.activeWriter.ioBusy {
		return true
	}
	ak := sharedActiveKey{vshard: meta.VShard, parked: (meta.Flags & BlockFlagParked) != 0}
	if w, exists := s.activeSharedFIFO[ak]; exists && w.blockID == meta.BlockID && w.ioBusy {
		return true
	}
	if w, exists := s.activeSharedWheel[ak]; exists && w.blockID == meta.BlockID && w.ioBusy {
		return true
	}
	return false
}

// finishPendingFreeAfterIOLocked completes a deferred free of a 0x11 shared
// block whose existing slots all drained while a sharedBlockWriter had ioBusy
// set, if the finished I/O did not leave any live slots in the block.
func (s *ODirectFIFOWheelStore) finishPendingFreeAfterIOLocked(meta *BlockMeta) {
	if meta == nil {
		return
	}
	if meta.pendingFreeAfterIO && meta.LiveSlots <= 0 && meta.LiveItems <= 0 {
		deferCkpt := meta.pendingFreeDeferCkpt
		meta.pendingFreeAfterIO = false
		meta.pendingFreeDeferCkpt = false
		s.freeBlockLocked(meta.BlockID, deferCkpt)
		return
	}
	s.maybeRecycleDeferredLocked(meta)
}

// markBlockFreeLocked frees blockID in memory and leaves its data on disk.
// with deferUntilCkpt a data block keeps its data until a durable 0x13
// checkpoint after the current or in-flight one.  it returns the meta if the
// block went from live to dead, and nil if not.  maybeRecycleDeferredLocked
// removes the data.
func (s *ODirectFIFOWheelStore) markBlockFreeLocked(blockID uint32, deferUntilCkpt bool) *BlockMeta {
	meta, ok := s.blocks[blockID]
	if !ok ||
		meta.State == BlockStateFree ||
		meta.State == BlockStatePendingRecycle ||
		meta.State == BlockStateAllocating ||
		meta.State == BlockStateRecycling {
		return nil
	}
	// Never transition an active 0x11 shared block or an active 0x10/0x12 dedicated
	// block to PendingRecycle while off-lock write/sync/seal I/O is in flight;
	// defer the free check until the I/O finishes so BeginPinSnapshot never pins
	// and caches a half-written block and no in-flight write is lost.
	if s.isSharedWriterBusyLocked(meta) || meta.dedicatedFlushing {
		meta.pendingFreeAfterIO = true
		if deferUntilCkpt {
			meta.pendingFreeDeferCkpt = true
		}
		return nil
	}
	// If this was an active 0x11 writer, detach it.
	if meta.BlockType == BlockTypeFIFOSharedSlab {
		ak := sharedActiveKey{vshard: meta.VShard, parked: (meta.Flags & BlockFlagParked) != 0}
		if w, exists := s.activeSharedFIFO[ak]; exists && w.blockID == blockID {
			delete(s.activeSharedFIFO, ak)
		}
		if w, exists := s.activeSharedWheel[ak]; exists && w.blockID == blockID {
			delete(s.activeSharedWheel, ak)
		}
		meta.activeWriter = nil
	}
	meta.pendingFreeAfterIO = false
	meta.pendingFreeDeferCkpt = false
	delete(s.wheelFastFwds, blockID)

	if deferUntilCkpt && meta.BlockType != BlockTypeCheckpointMeta {
		baseSeq := s.ckptSeq[meta.VShard]
		if s.ckptAllocSeq[meta.VShard] > baseSeq {
			baseSeq = s.ckptAllocSeq[meta.VShard]
		}
		needSeq := baseSeq + 1
		if needSeq > meta.RecycleAfterCkptSeq {
			meta.RecycleAfterCkptSeq = needSeq
		}
	}

	meta.LiveItems = 0
	meta.LiveSlots = 0
	meta.Seg = nil
	for i := range meta.Slots {
		meta.Slots[i] = nil
	}
	meta.State = BlockStatePendingRecycle
	s.refreshPendingBlockWorkLocked()
	return meta
}

// freeBlockLocked logically frees blockID and physically recycles it immediately
// if PinnedCount == 0 && ReadPins == 0 && not pinned by the current/next 0x13
// checkpoint. When deferUntilCkpt is true for a data block, physical recycling
// is deferred until a durable 0x13 checkpoint supersedes the current/in-flight
// checkpoint sequence for meta.VShard.
// Returns true if the block transitioned from live to dead.
func (s *ODirectFIFOWheelStore) freeBlockLocked(blockID uint32, deferUntilCkpt bool) bool {
	meta := s.markBlockFreeLocked(blockID, deferUntilCkpt)
	if meta == nil {
		return false
	}
	s.maybeRecycleDeferredLocked(meta)
	return true
}

func (s *ODirectFIFOWheelStore) recordRetiredSlotLocked(blockID uint32, blockEpoch uint64, slotIdx uint16) {
	if blockID == 0 || blockEpoch == 0 || int(slotIdx) >= SharedSlotsPerBlock {
		return
	}
	s.retiredSlots[retiredSlotKey{
		blockID:    blockID,
		blockEpoch: blockEpoch,
		slotIdx:    slotIdx,
	}] = struct{}{}
	s.refreshPendingBlockWorkLocked()
}

// recycleBlockLocked transitions meta from BlockStatePendingRecycle to
// transitional BlockStateRecycling, releases s.mu to write a free Page 0 with a
// bumped BlockEpoch, truncate to PageSize, and Fdatasync, and re-acquires s.mu
// to transition meta to BlockStateFree and enqueue blockID onto the FIFO free list
// (or restore BlockStatePendingRecycle on I/O error so the block is never leaked).
func (s *ODirectFIFOWheelStore) recycleBlockLocked(meta *BlockMeta) {
	if meta == nil || meta.State != BlockStatePendingRecycle {
		return
	}
	if s.closed || (s.needsCatchup && !s.inRecover) || s.blocks[meta.BlockID] != meta {
		return
	}
	if meta.PinnedCount > 0 || meta.ReadPins > 0 || s.isCheckpointPinnedLocked(meta) {
		return
	}

	blockID := meta.BlockID
	oldVShard := meta.VShard
	oldType := meta.BlockType
	oldEpoch := meta.BlockEpoch
	freeEpoch := s.nextBlockEpoch
	if freeEpoch <= meta.BlockEpoch {
		freeEpoch = meta.BlockEpoch + 1
	}
	s.nextBlockEpoch = freeEpoch + 1
	// Clear cached CRC before entering BlockStateRecycling and releasing s.mu:
	// off-lock recycle I/O overwrites Page 0 and restores BlockStatePendingRecycle
	// with the old BlockEpoch if Truncate/Fdatasync fails.
	meta.clearCachedCRC()
	meta.State = BlockStateRecycling

	hdr := BlockHeader{
		BlockType:   BlockTypeFree,
		BlockID:     blockID,
		BlockEpoch:  freeEpoch,
		PrevBlockID: NoPrevBlockID,
	}
	page0 := encodeBlockHeaderPage(hdr)
	recycleGen := s.resetGen
	s.beginOffLockIOLocked()

	// Perform recycle Page-0 overwrite, truncate, and Fdatasync strictly OUTSIDE s.mu.
	s.mu.Unlock()

	var ioErr error
	h, err := s.acquireHandle(blockID)
	if err != nil {
		ioErr = err
	} else {
		ioErr = s.pwriteFull(h.file, page0[:], 0)
		if ioErr == nil {
			ioErr = s.io.Truncate(h.file, PageSize)
		}
		if ioErr == nil {
			ioErr = s.io.Fdatasync(h.file)
		}
		s.releaseHandle(h)
	}

	s.mu.Lock()
	s.endOffLockIOLocked()
	if s.resetGen != recycleGen || s.blocks[blockID] != meta {
		return
	}
	if ioErr != nil {
		// Restore PendingRecycle so no block is leaked or reused prematurely.
		meta.State = BlockStatePendingRecycle
		return
	}

	s.bytesWritten += PageSize

	// Prune any retired-slot tombstones for this physically recycled (blockID, oldEpoch).
	if oldType == BlockTypeFIFOSharedSlab {
		for slotIdx := uint16(0); slotIdx < SharedSlotsPerBlock; slotIdx++ {
			delete(s.retiredSlots, retiredSlotKey{
				blockID:    blockID,
				blockEpoch: oldEpoch,
				slotIdx:    slotIdx,
			})
		}
	}

	meta.BlockType = BlockTypeFree
	meta.SharedOwnerKind = 0
	meta.BlockEpoch = freeEpoch
	meta.State = BlockStateFree
	meta.UsedPages = 0
	meta.ValidBytes = 0
	meta.TotalItems = 0
	meta.TotalSlots = 0
	meta.ScrubBarrierLSN = 0
	meta.CkptPinnedSeq = 0
	meta.RecycleAfterCkptSeq = 0
	s.freeBlocks = append(s.freeBlocks, blockID)
	s.blocksFreed++
	s.refreshPendingBlockWorkLocked()
	if oldType != BlockTypeCheckpointMeta {
		s.pruneWatermarksLocked(oldVShard)
	}
}

// pruneWatermarksLocked deletes drained FIFO popWatermarks and wheelSeqWatermarks
// for vshard once the owner has no live state and no live/pending on-disk block
// can still reference a segment at or below the recorded block epoch.  Caller locks s.mu.
func (s *ODirectFIFOWheelStore) pruneWatermarksLocked(vshard VShardID) {
	if len(s.popWatermarks) == 0 && len(s.wheelSeqWatermarks) == 0 {
		return
	}
	var minSharedFIFOEpoch uint64
	var minWheelOrSharedEpoch uint64
	var hasDedicatedFIFO map[ptrLaneKey]struct{}
	for _, meta := range s.blocks {
		if meta.VShard != vshard || meta.State == BlockStateFree ||
			meta.BlockType == BlockTypeCheckpointMeta || meta.BlockType == BlockTypeFree {
			continue
		}
		switch meta.BlockType {
		case BlockTypeFIFOSharedSlab:
			if meta.BlockEpoch > 0 {
				if meta.SharedOwnerKind == 0 || meta.SharedOwnerKind&sharedKindFIFO != 0 {
					if minSharedFIFOEpoch == 0 || meta.BlockEpoch < minSharedFIFOEpoch {
						minSharedFIFOEpoch = meta.BlockEpoch
					}
				}
				if meta.SharedOwnerKind == 0 || meta.SharedOwnerKind&sharedKindWheel != 0 {
					if minWheelOrSharedEpoch == 0 || meta.BlockEpoch < minWheelOrSharedEpoch {
						minWheelOrSharedEpoch = meta.BlockEpoch
					}
				}
			}
		case BlockTypeWheelBucket:
			if meta.BlockEpoch > 0 && (minWheelOrSharedEpoch == 0 || meta.BlockEpoch < minWheelOrSharedEpoch) {
				minWheelOrSharedEpoch = meta.BlockEpoch
			}
		case BlockTypeFIFODedicated:
			if hasDedicatedFIFO == nil {
				hasDedicatedFIFO = make(map[ptrLaneKey]struct{})
			}
			hasDedicatedFIFO[ptrLaneKey{vshard: meta.VShard, ptr: meta.PointerHash, lane: meta.Lane}] = struct{}{}
		}
	}

	for k := range s.popWatermarks {
		if k.vshard != vshard {
			continue
		}
		if s.fifos[k] != nil {
			continue
		}
		if _, hasDed := hasDedicatedFIFO[k]; hasDed {
			continue
		}
		sharedEpoch := s.popWatermarkSharedEpoch[k]
		if sharedEpoch == 0 || minSharedFIFOEpoch == 0 || minSharedFIFOEpoch > sharedEpoch {
			delete(s.popWatermarks, k)
			delete(s.popWatermarkBlockEpoch, k)
			delete(s.popWatermarkSharedEpoch, k)
		}
	}
	for wk := range s.wheelSeqWatermarks {
		if wk.vshard != vshard {
			continue
		}
		if s.wheel[wk] != nil {
			continue
		}
		wmEpoch := s.wheelSeqWatermarkBlockEpoch[wk]
		if minWheelOrSharedEpoch == 0 || (wmEpoch > 0 && minWheelOrSharedEpoch > wmEpoch) {
			delete(s.wheelSeqWatermarks, wk)
			delete(s.wheelSeqWatermarkBlockEpoch, wk)
		}
	}
}

func coldIndexKeyOf(it ColdItem) ColdIndexKey {
	return ColdIndexKey{
		ItemIDHash:  it.ItemIDHash,
		GroupID:     it.GroupID,
		PointerHash: it.PointerHash,
		EnqueueLSN:  it.EnqueueLSN,
		LastMutLSN:  effectiveItemLSN(it),
	}
}

// MinLiveSegmentLSN returns the minimum non-zero effective min LSN
// (max(minEnqueueLSN, scrubBarrierLSN)) across all active/sealed data blocks
// (0x10/0x11/0x12), live RAM staging slabs, and open dedicated buffers
// belonging to vshard (0 if none).
func (s *ODirectFIFOWheelStore) MinLiveSegmentLSN(vshard VShardID) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.minLiveSegmentLSNLocked(vshard)
}

func (s *ODirectFIFOWheelStore) minLiveSegmentLSNLocked(vshard VShardID) uint64 {
	var minLSN uint64
	consider := func(lsn uint64) {
		if lsn == 0 || lsn == math.MaxUint64 {
			return
		}
		if minLSN == 0 || lsn < minLSN {
			minLSN = lsn
		}
	}
	for _, meta := range s.blocks {
		if meta.VShard != vshard || (meta.State != BlockStateActive && meta.State != BlockStateSealed) {
			continue
		}
		switch meta.BlockType {
		case BlockTypeFIFODedicated, BlockTypeWheelBucket:
			if meta.Seg != nil && meta.Seg.live && meta.Seg.consumedIdx < meta.Seg.totalItems {
				consider(meta.Seg.effectiveMinLSN())
			}
		case BlockTypeFIFOSharedSlab:
			for _, sl := range meta.Slots {
				if sl != nil && sl.live && sl.consumedIdx < sl.totalItems {
					consider(sl.effectiveMinLSN())
				}
			}
		}
	}
	for slab := s.stagingHead; slab != nil; slab = slab.lruNext {
		if slab.vshard == vshard && !slab.detached && slab.consumedIdx < slab.itemCount {
			consider(slab.minEnqueueLSN)
		}
	}
	for _, st := range s.fifos {
		if st.vshard == vshard && st.dedicated != nil && !st.dedicated.detached && st.dedicated.totalItems > 0 {
			if st.dedicated.seg == nil {
				consider(st.dedicated.minEnqueueLSN)
			} else if st.dedicated.seg.live && st.dedicated.seg.consumedIdx < st.dedicated.seg.totalItems {
				consider(st.dedicated.seg.effectiveMinLSN())
			}
		}
	}
	for _, wb := range s.wheel {
		if wb.vshard == vshard && wb.dedicated != nil && !wb.dedicated.detached && wb.dedicated.totalItems > 0 {
			if wb.dedicated.seg == nil {
				consider(wb.dedicated.minEnqueueLSN)
			} else if wb.dedicated.seg.live && wb.dedicated.seg.consumedIdx < wb.dedicated.seg.totalItems {
				consider(wb.dedicated.seg.effectiveMinLSN())
			}
		}
	}
	return minLSN
}

// maybeRecycleDeferredLocked checks whether meta can now be physically recycled
// after a pin, readPin, or checkpoint pin clears.
func (s *ODirectFIFOWheelStore) maybeRecycleDeferredLocked(meta *BlockMeta) {
	if meta != nil && meta.State == BlockStatePendingRecycle && meta.PinnedCount == 0 && meta.ReadPins == 0 && !s.isCheckpointPinnedLocked(meta) {
		s.recycleBlockLocked(meta)
	}
}

// --- Staging Slab LRU helpers (caller locks s.mu) ---

func (s *ODirectFIFOWheelStore) addStagingLRULocked(slab *stagingSlab) {
	slab.lruPrev = nil
	slab.lruNext = s.stagingHead
	if s.stagingHead != nil {
		s.stagingHead.lruPrev = slab
	} else {
		s.stagingTail = slab
	}
	s.stagingHead = slab
	s.stagingCount++
	s.refreshPendingBlockWorkLocked()
}

func (s *ODirectFIFOWheelStore) touchStagingLRULocked(slab *stagingSlab) {
	if s.stagingHead == slab {
		return
	}
	s.unlinkStagingLRULocked(slab)
	slab.lruPrev = nil
	slab.lruNext = s.stagingHead
	if s.stagingHead != nil {
		s.stagingHead.lruPrev = slab
	} else {
		s.stagingTail = slab
	}
	s.stagingHead = slab
}

func (s *ODirectFIFOWheelStore) removeStagingLRULocked(slab *stagingSlab) {
	s.unlinkStagingLRULocked(slab)
	if s.stagingCount > 0 {
		s.stagingCount--
	}
	s.refreshPendingBlockWorkLocked()
}

func (s *ODirectFIFOWheelStore) unlinkStagingLRULocked(slab *stagingSlab) {
	if slab.lruPrev != nil {
		slab.lruPrev.lruNext = slab.lruNext
	} else if s.stagingHead == slab {
		s.stagingHead = slab.lruNext
	}
	if slab.lruNext != nil {
		slab.lruNext.lruPrev = slab.lruPrev
	} else if s.stagingTail == slab {
		s.stagingTail = slab.lruPrev
	}
	slab.lruPrev = nil
	slab.lruNext = nil
}

func (s *ODirectFIFOWheelStore) allocStagingSlabLocked(ownerKind uint8, vshard VShardID, ptr PointerHash, lane LaneID, parked bool, level uint8, bucketSec int64) (*stagingSlab, error) {
	// Enforce node-wide MaxStagingBytes cap by LRU-flushing oldest non-popping partial slab(s).
	for s.stagingTail != nil && (s.stagingCount+1)*SharedSlotSize > s.maxStagingBytes {
		var victim *stagingSlab
		for cur := s.stagingTail; cur != nil; cur = cur.lruPrev {
			if !cur.popping {
				victim = cur
				break
			}
		}
		if victim == nil {
			break
		}
		if _, err := s.flushStagingSlabLocked(victim, false); err != nil {
			return nil, err
		}
		if err := s.checkOpenLocked(); err != nil {
			return nil, err
		}
	}
	slab := &stagingSlab{
		ownerKind:     ownerKind,
		vshard:        vshard,
		ptr:           ptr,
		lane:          lane,
		parked:        parked,
		wheelLevel:    level,
		bucketTimeSec: bucketSec,
		buf:           make([]byte, SharedSlotSize),
		minAtMS:       EmptyWatermarkMS,
		maxAtMS:       math.MinInt64,
		minGroupTS:    math.MaxInt64,
		maxGroupTS:    0,
		minEnqueueLSN: math.MaxUint64,
		resetGen:      s.resetGen,
	}
	s.addStagingLRULocked(slab)
	return slab, nil
}

// --- Dedicated Buffer LRU & Cap Enforcement (caller locks s.mu) ---

func (s *ODirectFIFOWheelStore) addDedicatedLRUReservedLocked(db *dedicatedBuf) {
	if db == nil || db.inLRU {
		return
	}
	db.lruPrev = nil
	db.lruNext = s.dedicatedHead
	if s.dedicatedHead != nil {
		s.dedicatedHead.lruPrev = db
	} else {
		s.dedicatedTail = db
	}
	s.dedicatedHead = db
	db.inLRU = true
}

func (s *ODirectFIFOWheelStore) touchDedicatedLRULocked(db *dedicatedBuf) {
	if db == nil || !db.inLRU || s.dedicatedHead == db {
		return
	}
	s.unlinkDedicatedLRULocked(db)
	db.lruPrev = nil
	db.lruNext = s.dedicatedHead
	if s.dedicatedHead != nil {
		s.dedicatedHead.lruPrev = db
	} else {
		s.dedicatedTail = db
	}
	s.dedicatedHead = db
	db.inLRU = true
}

func (s *ODirectFIFOWheelStore) unlinkDedicatedLRULocked(db *dedicatedBuf) {
	if db == nil || !db.inLRU {
		return
	}
	if db.lruPrev != nil {
		db.lruPrev.lruNext = db.lruNext
	} else if s.dedicatedHead == db {
		s.dedicatedHead = db.lruNext
	}
	if db.lruNext != nil {
		db.lruNext.lruPrev = db.lruPrev
	} else if s.dedicatedTail == db {
		s.dedicatedTail = db.lruPrev
	}
	db.lruPrev = nil
	db.lruNext = nil
	db.inLRU = false
}

func (s *ODirectFIFOWheelStore) dedicatedWaitLocked() chan struct{} {
	if s.dedicatedWait == nil {
		s.dedicatedWait = make(chan struct{})
	}
	return s.dedicatedWait
}

func (s *ODirectFIFOWheelStore) notifyDedicatedWaitLocked() {
	if s.dedicatedWait != nil {
		close(s.dedicatedWait)
		s.dedicatedWait = nil
	}
}

// evictOneDedicatedLocked flushes and seals the least-recently-used open
// dedicated buffer (or waits if all slots are currently in-flight) to keep
// s.allocatedDedicatedBufs <= s.maxDedicatedBuffers.
func (s *ODirectFIFOWheelStore) evictOneDedicatedLocked() error {
	for cur := s.dedicatedTail; cur != nil; cur = cur.lruPrev {
		if !cur.flushing {
			return s.flushDedicatedLocked(cur, true)
		}
	}
	ch := s.dedicatedWaitLocked()
	s.mu.Unlock()
	<-ch
	s.mu.Lock()
	return s.checkOpenLocked()
}

// --- Stats & Accounting ---

// HasPendingBlockWork reports in O(1) without acquiring s.mu whether the store
// holds any non-free, non-checkpoint blocks, staging slabs, dedicated buffers,
// active snapshot pins, or retired metadata that require periodic maintenance
// passes.
func (s *ODirectFIFOWheelStore) HasPendingBlockWork() bool {
	return s.hasPendingBlockWork.Load()
}

func (s *ODirectFIFOWheelStore) computePendingBlockWorkLocked() bool {
	if s.closed {
		return false
	}
	if s.stagingCount > 0 ||
		s.allocatedDedicatedBufs > 0 ||
		len(s.pins) > 0 ||
		len(s.pendingPins) > 0 ||
		len(s.activeSharedFIFO) > 0 ||
		len(s.activeSharedWheel) > 0 ||
		len(s.retiredSlots) > 0 ||
		len(s.wheelFastFwds) > 0 {
		return true
	}
	ckptCount := 0
	for _, ids := range s.ckptBlocks {
		ckptCount += len(ids)
	}
	return len(s.blocks) > len(s.freeBlocks)+ckptCount
}

func (s *ODirectFIFOWheelStore) refreshPendingBlockWorkLocked() {
	s.hasPendingBlockWork.Store(s.computePendingBlockWorkLocked())
}

// Stats reports exact block, staging-slab, and I/O accounting.
func (s *ODirectFIFOWheelStore) Stats() StoreStats {
	s.mu.Lock()
	defer s.mu.Unlock()

	var st StoreStats
	st.Inspection = s.InspectionStats()
	st.AllocatedStagingSlabs = s.stagingCount
	st.BytesWritten = s.bytesWritten
	st.BytesRead = s.bytesRead
	st.BlocksFreed = s.blocksFreed
	st.DefragCycles = s.defragCycles
	st.FastForwards = s.fastForwards

	for _, meta := range s.blocks {
		if meta.PinnedCount > 0 {
			st.PinnedBlocks++
		}
		if meta.State != BlockStateActive && meta.State != BlockStateSealed {
			continue
		}
		if meta.BlockType == BlockTypeCheckpointMeta && meta.State != BlockStateSealed {
			continue
		}
		st.LiveBlocks++
		st.LiveItems += int64(meta.LiveItems)
		st.LiveSlots += int64(meta.LiveSlots)
		switch meta.BlockType {
		case BlockTypeFIFODedicated:
			st.DedicatedBlocks++
		case BlockTypeFIFOSharedSlab:
			st.SharedSlabBlocks++
		case BlockTypeWheelBucket:
			st.WheelBlocks++
		case BlockTypeCheckpointMeta:
			st.CheckpointBlocks++
		}
	}

	// Include live items currently buffered in Tier-1 RAM staging slabs.
	for slab := s.stagingHead; slab != nil; slab = slab.lruNext {
		if slab.itemCount > slab.consumedIdx {
			st.LiveItems += int64(slab.itemCount - slab.consumedIdx)
		}
	}

	return st
}

// decLiveItemsLocked subtracts n from m.LiveItems and stops at zero.  the
// caller locks ODirectFIFOWheelStore.mu.
func (m *BlockMeta) decLiveItemsLocked(n int32) {
	m.LiveItems -= n
	if m.LiveItems < 0 {
		m.LiveItems = 0
	}
}

// clampBlockLiveItemsLocked ensures meta.LiveItems never exceeds the total
// unconsumed items across all remaining live segments of meta.
func (s *ODirectFIFOWheelStore) clampBlockLiveItemsLocked(meta *BlockMeta) {
	if meta == nil {
		return
	}
	var maxLive int32
	switch meta.BlockType {
	case BlockTypeFIFODedicated, BlockTypeWheelBucket:
		if meta.Seg != nil && meta.Seg.live && meta.Seg.totalItems > meta.Seg.consumedIdx {
			maxLive = int32(meta.Seg.totalItems - meta.Seg.consumedIdx)
		}
	case BlockTypeFIFOSharedSlab:
		for _, sl := range meta.Slots {
			if sl != nil && sl.live && sl.totalItems > sl.consumedIdx {
				maxLive += int32(sl.totalItems - sl.consumedIdx)
			}
		}
	}
	if meta.LiveItems > maxLive {
		meta.LiveItems = maxLive
	}
	if meta.LiveItems < 0 {
		meta.LiveItems = 0
	}
}

func removeFileIgnoreNotExist(fs sys.FileStore, name string) error {
	err := fs.Remove(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
