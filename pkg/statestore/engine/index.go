package engine

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/cespare/xxhash/v2"
	"github.com/oklog/ulid/v2"
)

const (
	// DefaultIndexSprigs is the default number of lock-striped index sprigs.
	DefaultIndexSprigs = 128

	// DefaultMaxRuns is the default capacity of RunIndex (128K entries = 8 MiB
	// of off-heap mmap memory, zero Go heap pointers).
	DefaultMaxRuns = 1 << 17 // 131,072

	// DefaultTombstoneTTLSec is the default RunIndex tombstone retention window
	// before a tombstone slot may be recycled (5 minutes, matching Section 3.3).
	DefaultTombstoneTTLSec uint32 = 300

	// NilSlot is the intrusive hash-chain and tombstone-list terminator.
	NilSlot uint32 = 0xFFFFFFFF

	// Tier states stored in RunIndexEntry.TierState.
	TierEmpty            uint8 = 0
	TierHot              uint8 = 1
	TierCold             uint8 = 2
	TierColdWithHotDelta uint8 = 3
	TierFlushing         uint8 = 4
	TierTombstone        uint8 = 5

	// Bit flags stored in RunIndexEntry.Flags.
	FlagUser0        uint8 = 1 << 0
	FlagUser1        uint8 = 1 << 1
	FlagStartedAtSet uint8 = 1 << 2
	FlagHasDefers    uint8 = 1 << 3
	FlagHasInbox     uint8 = 1 << 4
	FlagHasPauses    uint8 = 1 << 5

	// Upper bounds to prevent signed int / uint32 overflow in constructor math.
	maxIndexSprigs = 1 << 20 // 1,048,576 sprigs
	maxIndexRuns   = 1 << 28 // ~268M runs

	// Bounded O(1) tombstone reclamation limits per allocSlotLocked call.
	maxTombReclaimPerAlloc = 8
	maxTombForceEvict      = 8
	maxTombScan            = 64
)

var (
	// ErrIndexFull is returned when a sprig has no available slots (all live or
	// pinned by CanReclaimTombstone).
	ErrIndexFull = errors.New("engine: run index sprig full")
	// ErrIndexClosed is returned when operating on a closed RunIndex.
	ErrIndexClosed = errors.New("engine: run index closed")
)

// RunIndexEntry is a 64-byte (single cache line), pointer-free off-heap index
// record stored inside an anonymous mmap region. It mirrors Section 3.1 of the
// state store architecture plan.
type RunIndexEntry struct {
	RunID          [16]byte // ULID
	HotHandle      uint64   // SlabHandle (0 if cold-only or tombstoned)
	ColdLoc        uint64   // [blockID:20][pageOff:10][pageCnt:10][jumbo:1][blockGen:23]
	Generation     uint32   // monotonic per-run mutation/flush/defrag epoch
	StateSize      uint32   // total bytes (<= 32MB)
	LastTouchSec   uint32   // coarse unix sec (aging, eviction, tombstone TTL)
	MetadataSize   uint32   // cumulative metadata span bytes
	NextSlot       uint32   // intrusive hash chain index (0xFFFFFFFF = nil)
	StepCount      uint16   // <= 10,000
	ReqVersion     uint16   // RequestVersion (two's-complement int16)
	TierState      uint8    // 0=Empty, 1=Hot, 2=Cold, 3=ColdWithHotDelta, 4=Flushing, 5=Tombstone
	Flags          uint8    // HasAI | ForceStepPlan | StartedAtSet | HasDefers | HasInbox | HasPauses
	DeferCount     uint8    // <= 20
	PendingCount   uint8    // in-flight parallel steps (saturated at 255)
	StartedAtDelta uint32   // seconds offset from ULID timestamp (0 if unset)
}

// Compile-time assertion: RunIndexEntry MUST be exactly 64 bytes (1 cache line).
var _ [64]byte = [unsafe.Sizeof(RunIndexEntry{})]byte{}

// SlotSyncMeta is a 40-byte, pointer-free off-heap metadata record stored in a
// parallel anonymous mmap array alongside RunIndexEntry for cold flushing
// and replication LSN tracking.
type SlotSyncMeta struct {
	InFlightLSN       uint64
	FirstUnflushedLSN uint64
	LastMutLSN        uint64
	DeleteLSN         uint64
	ColdTargetBlock   uint64
}

// Compile-time assertion: SlotSyncMeta MUST be exactly 40 bytes.
var _ [40]byte = [unsafe.Sizeof(SlotSyncMeta{})]byte{}

// ColdTargetBlock packs the cold tombstone state sentinel in the lower 32 bits
// and the node-local cold record version written to cold.Store in the upper 32
// bits, keeping SlotSyncMeta at 40 bytes without heap pointers.
func (m *SlotSyncMeta) coldTombState() uint64 {
	return m.ColdTargetBlock & 0xFFFFFFFF
}

func (m *SlotSyncMeta) setColdTombState(v uint64) {
	m.ColdTargetBlock = (m.ColdTargetBlock &^ 0xFFFFFFFF) | (v & 0xFFFFFFFF)
}

func (m *SlotSyncMeta) coldBlockVer() uint32 {
	return uint32(m.ColdTargetBlock >> 32)
}

func (m *SlotSyncMeta) setColdBlockVer(v uint32) {
	m.ColdTargetBlock = (m.ColdTargetBlock & 0xFFFFFFFF) | (uint64(v) << 32)
}

// IsLive reports whether e represents an active (non-empty, non-tombstone) run.
func (e *RunIndexEntry) IsLive() bool {
	return e.TierState == TierHot ||
		e.TierState == TierCold ||
		e.TierState == TierColdWithHotDelta ||
		e.TierState == TierFlushing
}

// ReclaimFunc is called when a run's off-heap hot slab chunks are detached and
// ready to be freed (on Delete or Migrate overwrite). Standalone mode frees
// immediately when nil; replication can defer invoking release() until
// Delete.LSN <= committedLSN.
type ReclaimFunc func(runID ulid.ULID, generation uint32, release func())

// indexSpring is a lock striped partition inside a RunIndex
type indexSprig struct {
	mu               sync.RWMutex
	owner            *RunIndex
	entries          []RunIndexEntry // slice into RunIndex.mmapRegion
	buckets          []uint32        // stores slotIdx+1 (0 = empty), backed by mmapRegion
	tombPrev         []uint32        // intrusive FIFO tombstone prev (slotIdx+1, 0 = nil), backed by mmapRegion
	tombNext         []uint32        // intrusive FIFO tombstone next (slotIdx+1, 0 = nil), backed by mmapRegion
	syncMeta         []SlotSyncMeta  // parallel LSN metadata, backed by syncMetaMmap
	bucketMask       uint32
	sprigBits        uint
	bumpSlot         uint32
	freeHead         uint32 // intrusive free list via entries[slot].NextSlot (NilSlot = empty)
	tombHead         uint32 // oldest tombstone slot (NilSlot = empty)
	tombTail         uint32 // newest tombstone slot (NilSlot = empty)
	liveCount          atomic.Uint32
	tombCount          atomic.Uint32
	earlyTombEvictions atomic.Uint64
	earlyTombEvicted   atomic.Bool
	_                  [52]byte // pad to exact 256B (4x64B cache lines) to prevent false sharing
}

// Compile-time assertions: indexSprig MUST be exactly 256 bytes (4x64B cache
// lines) to eliminate false sharing between adjacent sprigs.
var (
	_ [256]byte = [unsafe.Sizeof(indexSprig{})]byte{}
	_ [0]byte   = [unsafe.Sizeof(indexSprig{}) % 64]byte{}
)

// RunIndexStats is a lock-free operational snapshot of a RunIndex's occupancy,
// off-heap mmap footprint, per-sprig skew, and early tombstone eviction count.
type RunIndexStats struct {
	LiveRuns           int64
	Tombstones         int64
	Capacity           int64
	AllocatedBytes     int64
	NumSprigs          int
	MaxSprigUsed       int64
	MaxSprigCapacity   int64
	MaxSprigFillRatio  float64
	EarlyTombEvictions uint64
}

// RunIndex is an off-heap mmap-backed primary index partitioned across
// cache-line-padded lock-striped sprigs. Zero Go heap pointers are held per run.
type RunIndex struct {
	// CanReclaimTombstone is an optional hook consulted before recycling
	// a tombstoned slot (nil = always reclaimable once TTL has elapsed). Must
	// be configured before concurrent index operations begin.
	CanReclaimTombstone func(slotIdx uint32, ent *RunIndexEntry) bool

	closeMu         sync.Mutex
	mmapRegion      []byte
	syncMetaMmap    []byte
	allocatedBytes  int64
	slotsPerSprig   int
	sprigs          atomic.Pointer[[]indexSprig]
	numSprigs       int
	sprigMask       uint64
	sprigBits       uint
	tombstoneTTLSec uint32
	closed          atomic.Bool
}

type runIndexLayout struct {
	numSprigs       int
	slotsPerSprig   int
	bucketsPerSprig int
	totalSlots      int
	totalBuckets    int
	entriesBytes    int
	tombPrevOff     int
	tombNextOff     int
	totalBytes      int
	syncMetaBytes   int
}

func computeRunIndexLayout(maxRuns int, numSprigs int) (runIndexLayout, error) {
	if numSprigs < 0 || maxRuns < 0 {
		return runIndexLayout{}, fmt.Errorf("engine: invalid run index bounds (maxRuns=%d, numSprigs=%d)", maxRuns, numSprigs)
	}
	if maxRuns == 0 {
		maxRuns = DefaultMaxRuns
	}
	if numSprigs == 0 {
		numSprigs = DefaultIndexSprigs
	}
	if numSprigs > maxIndexSprigs {
		return runIndexLayout{}, fmt.Errorf("engine: numSprigs %d exceeds max %d", numSprigs, maxIndexSprigs)
	}
	numSprigs = nextPow2(numSprigs)
	if numSprigs == 0 || numSprigs > maxIndexSprigs {
		return runIndexLayout{}, fmt.Errorf("engine: numSprigs %d overflows supported bounds", numSprigs)
	}

	if maxRuns > maxIndexRuns {
		return runIndexLayout{}, fmt.Errorf("engine: maxRuns %d exceeds max %d", maxRuns, maxIndexRuns)
	}
	minRuns := numSprigs * 4
	if maxRuns < minRuns {
		maxRuns = minRuns
	}
	// Overflow-safe ceiling division (maxRuns >= 4).
	mean := (maxRuns-1)/numSprigs + 1
	slotsPerSprig := mean
	if numSprigs > 1 {
		// Provision balls-into-bins headroom (>5 sigma + 16 slots) per sprig so
		// uniform random ULIDs fit 100% of maxRuns across all sprigs without
		// hitting ErrIndexFull prematurely. Single-sprig indices have zero
		// inter-sprig hash skew and preserve exact capacity.
		headroom := int(math.Ceil(5.0*math.Sqrt(float64(mean)))) + 16
		if slotsPerSprig > math.MaxInt-headroom {
			return runIndexLayout{}, fmt.Errorf("engine: slotsPerSprig %d + headroom %d overflows bounds", slotsPerSprig, headroom)
		}
		slotsPerSprig += headroom
	}
	if slotsPerSprig < 4 {
		slotsPerSprig = 4
	}
	if slotsPerSprig > math.MaxInt/2 || uint64(slotsPerSprig) >= uint64(NilSlot) {
		return runIndexLayout{}, fmt.Errorf("engine: slotsPerSprig %d overflows bounds", slotsPerSprig)
	}
	// Load factor <= 0.5 for fast hash-chain lookup.
	bucketsPerSprig := nextPow2(slotsPerSprig * 2)
	if bucketsPerSprig == 0 {
		return runIndexLayout{}, fmt.Errorf("engine: bucketsPerSprig overflows signed int")
	}

	if slotsPerSprig > math.MaxInt/numSprigs || bucketsPerSprig > math.MaxInt/numSprigs {
		return runIndexLayout{}, fmt.Errorf("engine: index size overflow")
	}
	totalSlots := numSprigs * slotsPerSprig
	totalBuckets := numSprigs * bucketsPerSprig
	if totalSlots <= 0 || totalBuckets <= 0 {
		return runIndexLayout{}, fmt.Errorf("engine: index size overflow")
	}

	entrySize := int(unsafe.Sizeof(RunIndexEntry{}))
	if totalSlots > math.MaxInt/entrySize || totalBuckets > math.MaxInt/4 {
		return runIndexLayout{}, fmt.Errorf("engine: run index mmap size overflow")
	}
	entriesBytes := totalSlots * entrySize
	bucketsBytes := totalBuckets * 4
	tombLinksBytes := totalSlots * 4
	// Layout inside mmapRegion (all 4-byte or 64-byte aligned, page-rounded):
	//   [entries | buckets | tombPrev | tombNext]
	if entriesBytes > math.MaxInt-bucketsBytes {
		return runIndexLayout{}, fmt.Errorf("engine: run index mmap size overflow")
	}
	tombPrevOff := entriesBytes + bucketsBytes
	if tombPrevOff > math.MaxInt-tombLinksBytes {
		return runIndexLayout{}, fmt.Errorf("engine: run index mmap size overflow")
	}
	tombNextOff := tombPrevOff + tombLinksBytes
	if tombNextOff > math.MaxInt-tombLinksBytes {
		return runIndexLayout{}, fmt.Errorf("engine: run index mmap size overflow")
	}
	rawBytes := tombNextOff + tombLinksBytes
	if rawBytes <= 0 || rawBytes > math.MaxInt-4095 {
		return runIndexLayout{}, fmt.Errorf("engine: run index mmap size overflow")
	}
	totalBytes := (rawBytes + 4095) &^ 4095

	syncMetaSize := int(unsafe.Sizeof(SlotSyncMeta{}))
	if totalSlots > math.MaxInt/syncMetaSize {
		return runIndexLayout{}, fmt.Errorf("engine: syncMeta mmap size overflow")
	}
	syncMetaRaw := totalSlots * syncMetaSize
	if syncMetaRaw <= 0 || syncMetaRaw > math.MaxInt-4095 {
		return runIndexLayout{}, fmt.Errorf("engine: syncMeta mmap size overflow")
	}
	syncMetaBytes := (syncMetaRaw + 4095) &^ 4095

	return runIndexLayout{
		numSprigs:       numSprigs,
		slotsPerSprig:   slotsPerSprig,
		bucketsPerSprig: bucketsPerSprig,
		totalSlots:      totalSlots,
		totalBuckets:    totalBuckets,
		entriesBytes:    entriesBytes,
		tombPrevOff:     tombPrevOff,
		tombNextOff:     tombNextOff,
		totalBytes:      totalBytes,
		syncMetaBytes:   syncMetaBytes,
	}, nil
}

// EstimateRunIndexBytes returns the exact off-heap anonymous mmap byte
// footprint of a RunIndex configured with maxRuns (0 = DefaultMaxRuns) and
// numSprigs (0 = DefaultIndexSprigs).
func EstimateRunIndexBytes(maxRuns int, numSprigs int) (int64, error) {
	layout, err := computeRunIndexLayout(maxRuns, numSprigs)
	if err != nil {
		return 0, err
	}
	if int64(layout.totalBytes) > math.MaxInt64-int64(layout.syncMetaBytes) {
		return 0, fmt.Errorf("engine: run index total bytes overflow")
	}
	return int64(layout.totalBytes) + int64(layout.syncMetaBytes), nil
}

// NewRunIndex allocates an off-heap RunIndex with capacity for at least maxRuns
// entries partitioned across numSprigs (rounded up to a power of 2, min 1).
func NewRunIndex(maxRuns int, numSprigs int, tombstoneTTLSec uint32) (*RunIndex, error) {
	layout, err := computeRunIndexLayout(maxRuns, numSprigs)
	if err != nil {
		return nil, err
	}

	region, err := mmapAnon(layout.totalBytes)
	if err != nil {
		return nil, fmt.Errorf("engine: mmap run index (%d bytes): %w", layout.totalBytes, err)
	}
	syncMetaMmap, err := mmapAnon(layout.syncMetaBytes)
	if err != nil {
		_ = munmapAnon(region)
		return nil, fmt.Errorf("engine: mmap run index syncMeta (%d bytes): %w", layout.syncMetaBytes, err)
	}

	allEntries := unsafe.Slice((*RunIndexEntry)(unsafe.Pointer(&region[0])), layout.totalSlots)
	allBuckets := unsafe.Slice((*uint32)(unsafe.Pointer(&region[layout.entriesBytes])), layout.totalBuckets)
	allTombPrev := unsafe.Slice((*uint32)(unsafe.Pointer(&region[layout.tombPrevOff])), layout.totalSlots)
	allTombNext := unsafe.Slice((*uint32)(unsafe.Pointer(&region[layout.tombNextOff])), layout.totalSlots)
	allSyncMeta := unsafe.Slice((*SlotSyncMeta)(unsafe.Pointer(&syncMetaMmap[0])), layout.totalSlots)

	sprigBits := uint(bits.TrailingZeros(uint(layout.numSprigs)))

	if tombstoneTTLSec == 0 {
		tombstoneTTLSec = DefaultTombstoneTTLSec
	}

	idx := &RunIndex{
		mmapRegion:      region,
		syncMetaMmap:    syncMetaMmap,
		allocatedBytes:  int64(len(region)) + int64(len(syncMetaMmap)),
		slotsPerSprig:   layout.slotsPerSprig,
		numSprigs:       layout.numSprigs,
		sprigMask:       uint64(layout.numSprigs - 1),
		sprigBits:       sprigBits,
		tombstoneTTLSec: tombstoneTTLSec,
	}

	sprigs := make([]indexSprig, layout.numSprigs)
	for i := 0; i < layout.numSprigs; i++ {
		eStart := i * layout.slotsPerSprig
		bStart := i * layout.bucketsPerSprig
		sprigs[i] = indexSprig{
			owner:      idx,
			entries:    allEntries[eStart : eStart+layout.slotsPerSprig],
			buckets:    allBuckets[bStart : bStart+layout.bucketsPerSprig],
			tombPrev:   allTombPrev[eStart : eStart+layout.slotsPerSprig],
			tombNext:   allTombNext[eStart : eStart+layout.slotsPerSprig],
			syncMeta:   allSyncMeta[eStart : eStart+layout.slotsPerSprig],
			bucketMask: uint32(layout.bucketsPerSprig - 1),
			sprigBits:  sprigBits,
			freeHead:   NilSlot,
			tombHead:   NilSlot,
			tombTail:   NilSlot,
		}
	}
	idx.sprigs.Store(&sprigs)
	return idx, nil
}

// Close unmaps the RunIndex off-heap regions after acquiring every sprig's
// write lock so all in-flight operations complete safely. It is idempotent.
func (idx *RunIndex) Close() error {
	idx.closeMu.Lock()
	defer idx.closeMu.Unlock()

	if idx.closed.Load() {
		return nil
	}
	idx.closed.Store(true)

	spPtr := idx.sprigs.Swap(nil)
	if spPtr != nil {
		sprigs := *spPtr
		for i := range sprigs {
			sprigs[i].mu.Lock()
		}
		for i := range sprigs {
			sprigs[i].entries = nil
			sprigs[i].buckets = nil
			sprigs[i].tombPrev = nil
			sprigs[i].tombNext = nil
			sprigs[i].syncMeta = nil
			sprigs[i].liveCount.Store(0)
			sprigs[i].tombCount.Store(0)
		}
		var firstErr error
		if err := munmapAnon(idx.mmapRegion); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := munmapAnon(idx.syncMetaMmap); err != nil && firstErr == nil {
			firstErr = err
		}
		idx.mmapRegion = nil
		idx.syncMetaMmap = nil
		for i := range sprigs {
			sprigs[i].mu.Unlock()
		}
		return firstErr
	}
	return nil
}

// PreFault eagerly faults all off-heap mmap pages backing RunIndex into RSS
// to avoid first-touch minor page-fault latency spikes during hot operations.
// Safe to call concurrently with operations or Close(); no-op after Close().
func (idx *RunIndex) PreFault() {
	idx.closeMu.Lock()
	defer idx.closeMu.Unlock()

	if idx.closed.Load() {
		return
	}
	spPtr := idx.sprigs.Load()
	if spPtr == nil {
		return
	}
	sprigs := *spPtr
	for i := range sprigs {
		sprigs[i].mu.Lock()
	}
	prefaultPages(idx.mmapRegion)
	prefaultPages(idx.syncMetaMmap)
	for i := range sprigs {
		sprigs[i].mu.Unlock()
	}
}

// LiveRuns returns the count of currently live runs across all sprigs.
func (idx *RunIndex) LiveRuns() int64 {
	if idx.closed.Load() {
		return 0
	}
	spPtr := idx.sprigs.Load()
	if spPtr == nil {
		return 0
	}
	sprigs := *spPtr
	var total int64
	for i := range sprigs {
		total += int64(sprigs[i].liveCount.Load())
	}
	return total
}

// Stats returns a lock-free snapshot of RunIndex occupancy, off-heap memory
// allocation, per-sprig skew, and early tombstone eviction counts.
func (idx *RunIndex) Stats() RunIndexStats {
	if idx == nil || idx.closed.Load() {
		return RunIndexStats{}
	}
	spPtr := idx.sprigs.Load()
	if spPtr == nil {
		return RunIndexStats{}
	}
	sprigs := *spPtr
	maxSprigCap := int64(idx.slotsPerSprig)
	var (
		totalLive    int64
		totalTomb    int64
		maxSprigUsed int64
		earlyEvict   uint64
	)
	for i := range sprigs {
		live := int64(sprigs[i].liveCount.Load())
		tomb := int64(sprigs[i].tombCount.Load())
		used := live + tomb
		if used > maxSprigCap {
			used = maxSprigCap
		}
		if used > maxSprigUsed {
			maxSprigUsed = used
		}
		totalLive += live
		totalTomb += tomb
		earlyEvict += sprigs[i].earlyTombEvictions.Load()
	}
	var fillRatio float64
	if maxSprigCap > 0 {
		fillRatio = float64(maxSprigUsed) / float64(maxSprigCap)
	}
	return RunIndexStats{
		LiveRuns:           totalLive,
		Tombstones:         totalTomb,
		Capacity:           int64(idx.numSprigs) * maxSprigCap,
		AllocatedBytes:     idx.allocatedBytes,
		NumSprigs:          idx.numSprigs,
		MaxSprigUsed:       maxSprigUsed,
		MaxSprigCapacity:   maxSprigCap,
		MaxSprigFillRatio:  fillRatio,
		EarlyTombEvictions: earlyEvict,
	}
}

// HadEarlyTombEviction reports (lock-free) whether the sprig owning runID has
// ever evicted a within-TTL tombstone early due to index pressure.
func (idx *RunIndex) HadEarlyTombEviction(runID ulid.ULID) bool {
	if idx.closed.Load() {
		return false
	}
	spPtr := idx.sprigs.Load()
	if spPtr == nil {
		return false
	}
	sprigs := *spPtr
	si := int(xxhash.Sum64(runID[:]) & idx.sprigMask)
	return sprigs[si].hadEarlyTombEviction()
}

func (sp *indexSprig) hadEarlyTombEviction() bool {
	return sp.earlyTombEvicted.Load()
}

// NumSprigs returns the number of lock-striped sprigs.
func (idx *RunIndex) NumSprigs() int {
	return idx.numSprigs
}

// SprigFor returns the sprig index [0..NumSprigs-1] that owns runID.
func (idx *RunIndex) SprigFor(runID ulid.ULID) int {
	return int(xxhash.Sum64(runID[:]) & idx.sprigMask)
}

// LoadSyncMeta returns a copy of the off-heap SlotSyncMeta for (sprig,
// slotIdx) while holding the sprig read lock, or (SlotSyncMeta{}, false) if the
// index is closed or the coordinates are out of bounds. Callers that already
// hold the sprig lock should use sp.syncMetaAt(slotIdx) instead.
func (idx *RunIndex) LoadSyncMeta(sprig int, slotIdx uint32) (SlotSyncMeta, bool) {
	if idx.closed.Load() {
		return SlotSyncMeta{}, false
	}
	spPtr := idx.sprigs.Load()
	if spPtr == nil {
		return SlotSyncMeta{}, false
	}
	sprigs := *spPtr
	if sprig < 0 || sprig >= len(sprigs) {
		return SlotSyncMeta{}, false
	}
	sp := &sprigs[sprig]
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	if idx.closed.Load() || int(slotIdx) >= len(sp.syncMeta) {
		return SlotSyncMeta{}, false
	}
	return sp.syncMeta[slotIdx], true
}

// WithSyncMeta invokes fn with a pointer to the off-heap SlotSyncMeta for
// (sprig, slotIdx) while holding the sprig write lock. The pointer passed to fn
// MUST NOT be retained after fn returns. Returns false if fn is nil, the index
// is closed, or the coordinates are out of bounds.
func (idx *RunIndex) WithSyncMeta(sprig int, slotIdx uint32, fn func(*SlotSyncMeta)) bool {
	if fn == nil || idx.closed.Load() {
		return false
	}
	spPtr := idx.sprigs.Load()
	if spPtr == nil {
		return false
	}
	sprigs := *spPtr
	if sprig < 0 || sprig >= len(sprigs) {
		return false
	}
	sp := &sprigs[sprig]
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if idx.closed.Load() || int(slotIdx) >= len(sp.syncMeta) {
		return false
	}
	fn(&sp.syncMeta[slotIdx])
	return true
}

// syncMetaAt returns the off-heap SlotSyncMeta for slotIdx while sp.mu is held.
func (sp *indexSprig) syncMetaAt(slotIdx uint32) *SlotSyncMeta {
	return &sp.syncMeta[slotIdx]
}

// tryLockSprig acquires the write lock on the sprig owning runID. Returns
// (nil, 0, false) if the index has been closed.
func (idx *RunIndex) tryLockSprig(runID ulid.ULID) (*indexSprig, uint32, bool) {
	if idx.closed.Load() {
		return nil, 0, false
	}
	spPtr := idx.sprigs.Load()
	if spPtr == nil {
		return nil, 0, false
	}
	sprigs := *spPtr
	h := xxhash.Sum64(runID[:])
	si := int(h & idx.sprigMask)
	sp := &sprigs[si]
	sp.mu.Lock()
	if idx.closed.Load() {
		sp.mu.Unlock()
		return nil, 0, false
	}
	bi := uint32(h>>idx.sprigBits) & sp.bucketMask
	return sp, bi, true
}

// tryRLockSprig acquires the read lock on the sprig owning runID. Returns
// (nil, 0, false) if the index has been closed.
func (idx *RunIndex) tryRLockSprig(runID ulid.ULID) (*indexSprig, uint32, bool) {
	if idx.closed.Load() {
		return nil, 0, false
	}
	spPtr := idx.sprigs.Load()
	if spPtr == nil {
		return nil, 0, false
	}
	sprigs := *spPtr
	h := xxhash.Sum64(runID[:])
	si := int(h & idx.sprigMask)
	sp := &sprigs[si]
	sp.mu.RLock()
	if idx.closed.Load() {
		sp.mu.RUnlock()
		return nil, 0, false
	}
	bi := uint32(h>>idx.sprigBits) & sp.bucketMask
	return sp, bi, true
}

func (idx *RunIndex) lockSprig(runID ulid.ULID) (*indexSprig, uint32) {
	sp, bi, ok := idx.tryLockSprig(runID)
	if !ok {
		return nil, 0
	}
	return sp, bi
}

// findLocked searches the intrusive hash chain at bucketIdx for runID.
// Returns (slotIndex, entry, found). Safe under either RLock or Lock.
func (sp *indexSprig) findLocked(bucketIdx uint32, runID ulid.ULID) (uint32, *RunIndexEntry, bool) {
	cur := sp.buckets[bucketIdx]
	for cur != 0 {
		slot := cur - 1
		e := &sp.entries[slot]
		if e.RunID == runID {
			return slot, e, true
		}
		if e.NextSlot == NilSlot {
			break
		}
		cur = e.NextSlot + 1
	}
	return NilSlot, nil, false
}

func (sp *indexSprig) isInTombListLocked(slot uint32) bool {
	return sp.tombHead == slot || sp.tombPrev[slot] != 0 || sp.tombNext[slot] != 0
}

// pushTombstoneLocked appends slot to the tail of sp's intrusive FIFO tombstone
// list in O(1) and increments tombCount.
func (sp *indexSprig) pushTombstoneLocked(slot uint32) {
	if sp.isInTombListLocked(slot) {
		return
	}
	sp.tombPrev[slot] = 0
	sp.tombNext[slot] = 0
	if sp.tombTail == NilSlot {
		sp.tombHead = slot
		sp.tombTail = slot
	} else {
		sp.tombPrev[slot] = sp.tombTail + 1
		sp.tombNext[sp.tombTail] = slot + 1
		sp.tombTail = slot
	}
	sp.tombCount.Add(1)
}

// repositionTombstoneLocked inserts (or moves) slot into sp's intrusive FIFO
// tombstone list in ascending LastTouchSec order so reclaimExpiredLocked always
// sees oldest tombstones first even when recovery adjusts LastTouchSec.
func (sp *indexSprig) repositionTombstoneLocked(slot uint32) {
	if sp.isInTombListLocked(slot) {
		sp.unlinkTombstoneLocked(slot)
	}
	ts := sp.entries[slot].LastTouchSec
	sp.tombPrev[slot] = 0
	sp.tombNext[slot] = 0

	if sp.tombTail == NilSlot {
		sp.tombHead = slot
		sp.tombTail = slot
		sp.tombCount.Add(1)
		return
	}
	// Fast path: newer or equal to tail.
	if sp.entries[sp.tombTail].LastTouchSec <= ts {
		sp.tombPrev[slot] = sp.tombTail + 1
		sp.tombNext[sp.tombTail] = slot + 1
		sp.tombTail = slot
		sp.tombCount.Add(1)
		return
	}
	// Walk backward from tail to find the last node with LastTouchSec <= ts.
	cur := sp.tombTail
	for cur != NilSlot && sp.entries[cur].LastTouchSec > ts {
		prevEnc := sp.tombPrev[cur]
		if prevEnc == 0 {
			cur = NilSlot
		} else {
			cur = prevEnc - 1
		}
	}
	if cur == NilSlot {
		// Insert at head.
		oldHead := sp.tombHead
		sp.tombNext[slot] = oldHead + 1
		sp.tombPrev[oldHead] = slot + 1
		sp.tombHead = slot
	} else {
		// Insert right after cur.
		nextEnc := sp.tombNext[cur]
		sp.tombPrev[slot] = cur + 1
		sp.tombNext[slot] = nextEnc
		sp.tombNext[cur] = slot + 1
		if nextEnc != 0 {
			sp.tombPrev[nextEnc-1] = slot + 1
		} else {
			sp.tombTail = slot
		}
	}
	sp.tombCount.Add(1)
}

// unlinkTombstoneLocked removes slot from sp's intrusive FIFO tombstone list in
// O(1) and decrements tombCount (used on Migrate overwrite, tombstone reuse, or
// stale non-tombstone link cleanup).
func (sp *indexSprig) unlinkTombstoneLocked(slot uint32) bool {
	if !sp.isInTombListLocked(slot) {
		return false
	}
	prevEnc := sp.tombPrev[slot]
	nextEnc := sp.tombNext[slot]
	if prevEnc != 0 {
		sp.tombNext[prevEnc-1] = nextEnc
	} else if nextEnc != 0 {
		sp.tombHead = nextEnc - 1
	} else {
		sp.tombHead = NilSlot
	}
	if nextEnc != 0 {
		sp.tombPrev[nextEnc-1] = prevEnc
	} else if prevEnc != 0 {
		sp.tombTail = prevEnc - 1
	} else {
		sp.tombTail = NilSlot
	}
	sp.tombPrev[slot] = 0
	sp.tombNext[slot] = 0
	if c := sp.tombCount.Load(); c > 0 {
		sp.tombCount.Store(c - 1)
	}
	return true
}

// markTombstoneWithGenLocked transitions a live entry at slot to TierTombstone
// with the exact supplied generation, clears HotHandle/PendingCount/DeferCount,
// updates liveCount, and appends slot to the FIFO tombstone list in O(1).
func (sp *indexSprig) markTombstoneWithGenLocked(slot uint32, nowSec uint32, gen uint32) SlabHandle {
	e := &sp.entries[slot]
	oldHandle := SlabHandle(e.HotHandle)
	e.HotHandle = 0
	e.TierState = TierTombstone
	e.Generation = gen
	e.LastTouchSec = nowSec
	e.PendingCount = 0
	e.DeferCount = 0
	if c := sp.liveCount.Load(); c > 0 {
		sp.liveCount.Store(c - 1)
	}
	sp.pushTombstoneLocked(slot)
	return oldHandle
}

// markTombstoneLocked transitions a live entry at slot to TierTombstone, bumps
// Generation (skipping 0 on wrap), clears HotHandle/PendingCount/DeferCount,
// updates liveCount, and appends slot to the FIFO tombstone list in O(1).
func (sp *indexSprig) markTombstoneLocked(slot uint32, nowSec uint32) (oldHandle SlabHandle, gen uint32) {
	e := &sp.entries[slot]
	e.Generation++
	if e.Generation == 0 {
		e.Generation = 1
	}
	gen = e.Generation
	oldHandle = sp.markTombstoneWithGenLocked(slot, nowSec, gen)
	return oldHandle, gen
}

func (sp *indexSprig) canReclaimLocked(slot uint32, e *RunIndexEntry) bool {
	if sp.owner == nil || sp.owner.CanReclaimTombstone == nil {
		return true
	}
	return sp.owner.CanReclaimTombstone(slot, e)
}

func (sp *indexSprig) unlinkHashLocked(slot uint32, runID [16]byte) {
	h := xxhash.Sum64(runID[:])
	b := uint32(h>>sp.sprigBits) & sp.bucketMask
	prev := NilSlot
	cur := sp.buckets[b]
	for cur != 0 {
		s := cur - 1
		next := sp.entries[s].NextSlot
		if s == slot {
			if prev == NilSlot {
				if next == NilSlot {
					sp.buckets[b] = 0
				} else {
					sp.buckets[b] = next + 1
				}
			} else {
				sp.entries[prev].NextSlot = next
			}
			return
		}
		prev = s
		if next == NilSlot {
			break
		}
		cur = next + 1
	}
}

// reclaimExpiredLocked scans expired tombstones from the FIFO head, skipping
// pinned entries (CanReclaimTombstone == false) and reclaiming up to maxReclaim
// unpinned expired tombstones. On the normal fast path (fullScan == false),
// scanning is bounded to maxTombScan (O(1)). When the sprig is full
// (fullScan == true), scanning proceeds past >64 pinned tombstones up to all
// tombstones in the sprig so an expired unpinned tombstone behind them is
// reclaimed rather than falsely returning ErrIndexFull.
func (sp *indexSprig) reclaimExpiredLocked(nowSec uint32, ttlSec uint32, maxReclaim int, fullScan bool) int {
	maxScan := maxTombScan
	if fullScan {
		maxScan = int(sp.tombCount.Load())
		if maxScan < len(sp.entries) {
			// Guard against any stale tombCount undercount while remaining bounded.
			maxScan = len(sp.entries)
		}
	}
	reclaimed := 0
	scanned := 0
	cur := sp.tombHead
	for cur != NilSlot && reclaimed < maxReclaim && scanned < maxScan {
		nextEnc := sp.tombNext[cur]
		nextSlot := NilSlot
		if nextEnc != 0 {
			nextSlot = nextEnc - 1
		}

		e := &sp.entries[cur]
		if e.TierState != TierTombstone {
			// Clean up stale link if a legacy caller overwrote a tombstone without unlinking,
			// decrementing tombCount so accounting never leaks.
			sp.unlinkTombstoneLocked(cur)
			cur = nextSlot
			continue
		}

		expired := nowSec >= e.LastTouchSec && nowSec-e.LastTouchSec >= ttlSec
		if !expired {
			// FIFO list is ordered by deletion time; remaining nodes are newer.
			break
		}

		scanned++
		if sp.canReclaimLocked(cur, e) {
			sp.unlinkHashLocked(cur, e.RunID)
			sp.unlinkTombstoneLocked(cur)
			sp.entries[cur] = RunIndexEntry{NextSlot: sp.freeHead}
			sp.syncMeta[cur] = SlotSyncMeta{}
			sp.freeHead = cur
			reclaimed++
		}
		cur = nextSlot
	}
	return reclaimed
}

// evictWithinTTLLocked is a last-resort eviction invoked ONLY when a sprig has
// zero free/bump slots left. It scans past pinned entries (up to maxTombScan
// when fullScan == false, or the full tombstone list when fullScan == true)
// and evicts up to maxEvict tombstones allowed by CanReclaimTombstone,
// starting from the oldest FIFO head.
func (sp *indexSprig) evictWithinTTLLocked(maxEvict int, fullScan bool) int {
	maxScan := maxTombScan
	if fullScan {
		maxScan = len(sp.entries)
	}
	reclaimed := 0
	scanned := 0
	cur := sp.tombHead
	for cur != NilSlot && reclaimed < maxEvict && scanned < maxScan {
		nextEnc := sp.tombNext[cur]
		nextSlot := NilSlot
		if nextEnc != 0 {
			nextSlot = nextEnc - 1
		}

		e := &sp.entries[cur]
		if e.TierState != TierTombstone {
			sp.unlinkTombstoneLocked(cur)
			cur = nextSlot
			continue
		}

		scanned++
		if sp.canReclaimLocked(cur, e) {
			sp.unlinkHashLocked(cur, e.RunID)
			sp.unlinkTombstoneLocked(cur)
			sp.entries[cur] = RunIndexEntry{NextSlot: sp.freeHead}
			sp.syncMeta[cur] = SlotSyncMeta{}
			sp.freeHead = cur
			reclaimed++
		}
		cur = nextSlot
	}
	if reclaimed > 0 {
		sp.earlyTombEvictions.Add(uint64(reclaimed))
		sp.earlyTombEvicted.Store(true)
	}
	return reclaimed
}

// allocSlotLocked allocates a slot within sp in bounded O(1) on non-full
// sprigs, scanning up to maxTombScan entries to reclaim up to
// maxTombReclaimPerAlloc expired tombstones from the FIFO head first. When the
// sprig is completely full (freeHead == NilSlot && bumpSlot >= len(entries)),
// it performs a full scan past >64 pinned tombstones to reclaim expired
// unpinned tombstones before falling back to within-TTL tombstone eviction.
func (sp *indexSprig) allocSlotLocked(nowSec uint32, ttlSec uint32) (uint32, error) {
	full := sp.freeHead == NilSlot && int(sp.bumpSlot) >= len(sp.entries)
	if sp.tombHead != NilSlot {
		sp.reclaimExpiredLocked(nowSec, ttlSec, maxTombReclaimPerAlloc, full)
	}
	if sp.freeHead != NilSlot {
		slot := sp.freeHead
		sp.freeHead = sp.entries[slot].NextSlot
		sp.entries[slot] = RunIndexEntry{NextSlot: NilSlot}
		sp.syncMeta[slot] = SlotSyncMeta{}
		return slot, nil
	}
	if int(sp.bumpSlot) < len(sp.entries) {
		slot := sp.bumpSlot
		sp.bumpSlot++
		sp.entries[slot] = RunIndexEntry{NextSlot: NilSlot}
		sp.syncMeta[slot] = SlotSyncMeta{}
		return slot, nil
	}
	// Sprig is completely out of free slots: last-resort eviction of oldest
	// reclaimable tombstones, scanning past >64 pinned entries if needed.
	if sp.tombHead != NilSlot {
		if sp.evictWithinTTLLocked(maxTombForceEvict, true) > 0 {
			slot := sp.freeHead
			sp.freeHead = sp.entries[slot].NextSlot
			sp.entries[slot] = RunIndexEntry{NextSlot: NilSlot}
			sp.syncMeta[slot] = SlotSyncMeta{}
			return slot, nil
		}
	}
	return NilSlot, ErrIndexFull
}

// insertNewLocked inserts a freshly allocated slot into bucketIdx's chain.
func (sp *indexSprig) insertNewLocked(bucketIdx uint32, slot uint32, entry RunIndexEntry) *RunIndexEntry {
	oldHead := sp.buckets[bucketIdx]
	if oldHead == 0 {
		entry.NextSlot = NilSlot
	} else {
		entry.NextSlot = oldHead - 1
	}
	sp.entries[slot] = entry
	sp.buckets[bucketIdx] = slot + 1
	return &sp.entries[slot]
}

// Lookup returns a copy of the RunIndexEntry for runID and whether it was found
// (including tombstones).
func (idx *RunIndex) Lookup(runID ulid.ULID) (RunIndexEntry, bool) {
	sp, bi, ok := idx.tryRLockSprig(runID)
	if !ok {
		return RunIndexEntry{}, false
	}
	defer sp.mu.RUnlock()
	_, e, found := sp.findLocked(bi, runID)
	if !found {
		return RunIndexEntry{}, false
	}
	return *e, true
}

// Delete transitions a live entry to TierTombstone, bumps Generation++, clears
// HotHandle, appends the slot to the FIFO tombstone list, and returns the
// detached HotHandle, new Generation, and whether the run was previously live.
func (idx *RunIndex) Delete(runID ulid.ULID, nowSec uint32) (oldHandle SlabHandle, gen uint32, wasLive bool) {
	sp, bi, ok := idx.tryLockSprig(runID)
	if !ok {
		return InvalidHandle, 0, false
	}
	defer sp.mu.Unlock()
	slot, e, found := sp.findLocked(bi, runID)
	if !found || !e.IsLive() {
		return InvalidHandle, 0, false
	}
	oldHandle, gen = sp.markTombstoneLocked(slot, nowSec)
	return oldHandle, gen, true
}

// nextPow2 returns the smallest power of 2 >= n, or 0 if it would overflow
// signed int.
func nextPow2(n int) int {
	if n <= 1 {
		return 1
	}
	shift := bits.Len(uint(n - 1))
	if shift >= bits.UintSize-1 {
		return 0
	}
	return 1 << shift
}
