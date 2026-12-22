package coldstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	DefaultSpillPoolMaxBytes          int64         = 32 << 20  // 32 MiB
	DefaultSpillChunkBytes            int           = 512 << 10 // 512 KiB (64 concurrent chunks in 32 MiB pool)
	DefaultDirectColdLeadMS           int64         = 60_000    // 60s
	DefaultFutureBucketMS             int64         = 60_000    // 60s
	DefaultMaxOpenFutureBuckets       int           = 32
	DefaultMaxOpenHeavyStreams        int           = 32
	DefaultHeavyPointerThresholdBytes int64         = 256 << 10 // 256 KiB
	DefaultMaxSegmentsPerSST          int           = 64
	DefaultMaxSSTDueSpanMS            int64         = 30_000 // 30s
	DefaultMinEntriesForDueSpanSST    int           = 4096
	DefaultMinBytesForDueSpanSST      int64         = 4 << 20
	DefaultMaxPendingDeltaAge         time.Duration = 5 * time.Second
	DefaultMaxPendingDeltaEntries     int           = 16_384
	DefaultHardPendingDeltaEntries    int           = 65_536
	DefaultMaxCoalesceGapBytes        uint32        = 16 << 10  // 16 KiB
	DefaultMaxCoalesceReadBytes       uint32        = 256 << 10 // 256 KiB
	maxRelocRemapEntries              int           = 131_072
	maxRelocReadRetries               int           = 8
	maxRelocRemapHops                 int           = 16
	maxScanHeadFloorEntries           int           = 65_536
)

type scanOrderFloor struct {
	atMS    int64
	itemKey queue.ItemKey
}

var maxItemKey = queue.ItemKey{
	0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
}

func compareScanOrderFloor(aAtMS int64, aKey queue.ItemKey, b scanOrderFloor) int {
	if aAtMS < b.atMS {
		return -1
	}
	if aAtMS > b.atMS {
		return 1
	}
	return bytes.Compare(aKey[:], b.itemKey[:])
}

func nextOrderFloor(atMS int64, itemKey queue.ItemKey) (scanOrderFloor, bool) {
	k := itemKey
	for i := len(k) - 1; i >= 0; i-- {
		k[i]++
		if k[i] != 0 {
			return scanOrderFloor{atMS: atMS, itemKey: k}, true
		}
	}
	if atMS == math.MaxInt64 {
		return scanOrderFloor{}, false
	}
	return scanOrderFloor{atMS: atMS + 1}, true
}

// Config configures a Queue v2 coldstore.Store instance.
type Config struct {
	ColdLog *coldlog.Store
	Index   IndexBackend
	Pebble  *pebblepool.PartitionHandle
	Mem     *pebblepool.MemPartitionHandle
	Clock   sys.Clock

	SpillPoolMaxBytes          int64
	SpillPoolBudget            *atomic.Int64
	SpillPoolNodeMaxBytes      int64
	SpillChunkBytes            int
	DirectColdLeadMS           int64
	FutureBucketMS             int64
	MaxOpenFutureBuckets       int
	MaxOpenHeavyStreams        int
	HeavyPointerThresholdBytes int64

	MaxSegmentsPerSST       int
	MaxSSTDueSpanMS         int64
	MinEntriesForDueSpanSST int
	MinBytesForDueSpanSST   int64
	MaxPendingDeltaAge      time.Duration
	MaxPendingDeltaEntries  int
	DisableAutoSSTFlush     bool
	DeferAutoSSTFlush       bool

	DisableCoalescing    bool
	MaxCoalesceGapBytes  uint32
	MaxCoalesceReadBytes uint32
	BloomBits            uint64
	// SingleCut activates Single-Cut mode during Open before recoverFromIndex so
	// Open never unlinks sealed segments that may be referenced by an uncommitted
	// checkpoint.bin pendingCut.Rewrites.
	SingleCut bool
}

func (c *Config) normalize() error {
	if c.ColdLog == nil {
		return fmt.Errorf("%w: ColdLog is required", ErrInvalidConfig)
	}
	if c.Index == nil {
		switch {
		case c.Pebble != nil:
			c.Index = NewPebbleBackend(c.Pebble)
		case c.Mem != nil:
			c.Index = NewMemBackend(c.Mem)
		default:
			return fmt.Errorf("%w: Index, Pebble, or Mem backend is required", ErrInvalidConfig)
		}
	}
	if c.Clock == nil {
		c.Clock = sys.NewRealClock()
	}
	if c.SpillChunkBytes <= 0 {
		c.SpillChunkBytes = DefaultSpillChunkBytes
	}
	if c.SpillPoolMaxBytes <= 0 {
		c.SpillPoolMaxBytes = DefaultSpillPoolMaxBytes
	}
	if c.SpillPoolMaxBytes < int64(c.SpillChunkBytes) {
		return fmt.Errorf("%w: SpillPoolMaxBytes (%d) < SpillChunkBytes (%d)", ErrInvalidConfig, c.SpillPoolMaxBytes, c.SpillChunkBytes)
	}
	if c.SpillPoolBudget != nil && c.SpillPoolNodeMaxBytes <= 0 {
		c.SpillPoolNodeMaxBytes = c.SpillPoolMaxBytes
	}
	if c.DirectColdLeadMS <= 0 {
		c.DirectColdLeadMS = DefaultDirectColdLeadMS
	}
	if c.FutureBucketMS <= 0 {
		c.FutureBucketMS = DefaultFutureBucketMS
	}
	if c.MaxOpenFutureBuckets <= 0 {
		c.MaxOpenFutureBuckets = DefaultMaxOpenFutureBuckets
	}
	if c.MaxOpenHeavyStreams <= 0 {
		c.MaxOpenHeavyStreams = DefaultMaxOpenHeavyStreams
	}
	if c.HeavyPointerThresholdBytes <= 0 {
		c.HeavyPointerThresholdBytes = DefaultHeavyPointerThresholdBytes
	}
	if c.MaxSegmentsPerSST <= 0 {
		c.MaxSegmentsPerSST = DefaultMaxSegmentsPerSST
	}
	if c.MaxSSTDueSpanMS <= 0 {
		c.MaxSSTDueSpanMS = DefaultMaxSSTDueSpanMS
	}
	if c.MinEntriesForDueSpanSST <= 0 {
		c.MinEntriesForDueSpanSST = DefaultMinEntriesForDueSpanSST
	}
	if c.MinBytesForDueSpanSST <= 0 {
		c.MinBytesForDueSpanSST = DefaultMinBytesForDueSpanSST
	}
	if c.MaxPendingDeltaAge <= 0 {
		c.MaxPendingDeltaAge = DefaultMaxPendingDeltaAge
	}
	if c.MaxPendingDeltaEntries <= 0 {
		c.MaxPendingDeltaEntries = DefaultMaxPendingDeltaEntries
	}
	if c.MaxCoalesceGapBytes == 0 {
		c.MaxCoalesceGapBytes = DefaultMaxCoalesceGapBytes
	}
	if c.MaxCoalesceReadBytes == 0 {
		c.MaxCoalesceReadBytes = DefaultMaxCoalesceReadBytes
	}
	if c.BloomBits == 0 {
		c.BloomBits = DefaultBloomBits
	}
	return nil
}

// Stats reports Queue v2 coldstore write accounting, spill-pool usage, bloom
// hit/miss counters, SST ingest stats, and relocation stats.
type Stats struct {
	SchedulingIndexBytesWritten uint64
	ExactItemIndexBytesWritten  uint64
	MetaIndexBytesWritten       uint64
	SSTIngests                  uint64
	SSTKeysIngested             uint64
	SSTFilteredDeletes          uint64
	WriteStalls                 uint64
	BloomHits                   uint64
	BloomNegatives              uint64
	SpillFlushes                uint64
	ImmediateSpillBytes         uint64
	FutureSpillBytes            uint64
	HeavySpillBytes             uint64
	HeavyQueuePromotions        uint64
	SpillPoolInUseBytes         int64
	SpillPoolCachedBytes        int64
	SpillPoolPeakBytes          int64
	Relocations                 uint64
	RelocatedLiveItems          uint64
	RelocatedSkippedItems       uint64
	PendingDeltaEntries         uint64
	// GCCountMismatches counts the segments that GC found with a live count that
	// is too low, with a record that it cannot check, or without a file.
	GCCountMismatches uint64
}

type inFlightDeleteState struct {
	count  int
	maxGen uint64
}

type deferredRecycle struct {
	segID       uint64
	fileSize    uint64
	relocHandle *coldlog.RelocateHandle
	deleteMan   bool
	minApplySeq uint64
}

// Store implements the Queue v2 cold storage tier combining placement streams
// over a shared bounded SpillPool, pebblepool-queue v2 scheduling/exact/meta
// indices, bounded pendingDelta with bulk SST ingest, lock-free coldItemBloom,
// lazy tombstones, grouped primary read assembly, and two-phase relocation.
//
// Lock order (strict DAG):
//
//	ColdStoreWrite (47) -> ColdStoreMeta (48)
//	ColdStoreWrite (47) -> coldlog.* (49..52)
//	IndexBackend.applyMu -> ColdStoreMeta (48) (only inside Apply and IngestSortedSST callbacks)
//
// ColdStoreMeta is never held across any coldlog or IndexBackend call.
type Store struct {
	cfg     Config
	coldlog *coldlog.Store
	index   IndexBackend
	clock   sys.Clock
	bloom   atomic.Pointer[coldItemBloom]

	// Guarded by writeMu (ColdStoreWrite [47]).
	writeMu    lockrank.Mutex[lockrank.ColdStoreWrite]
	pool       *spillPool
	immBuf     *streamBuffer
	futureBufs map[coldlog.StreamKind]*streamBuffer
	heavyBufs  map[uint64]*streamBuffer

	// Minimum non-zero WALSeq across all active spill buffers (written under writeMu).
	minSpillWALSeq atomic.Uint64

	// Seqlock epochs bounding SST ingest visibility for ScanDueEligibility.
	ingestEpoch atomic.Uint64
	flushEpoch  atomic.Uint64

	// Checkpoint-gated cutoff preventing GC from pruning 0x7C group/bulk cancel
	// markers ahead of durable checkpoint.bin.
	cancelPruneCutoffEnabled atomic.Bool
	cancelPruneCutoffSeq     atomic.Uint64

	// Tracks long-running FlushPendingSST / RelocateSegment operations for Close drain.
	opWG sync.WaitGroup

	// Guarded by metaMu (ColdStoreMeta [48]).
	metaMu                      lockrank.Mutex[lockrank.ColdStoreMeta]
	closed                      bool
	rebuildingBloom             *coldItemBloom
	queueBacklogBytes           map[uint64]int64
	heavyKindByQueue            map[uint64]coldlog.StreamKind
	nextHeavySlot               uint64
	pendingExact                map[exactKey]*ColdItem
	pendingByQueue              map[uint64]map[orderKey]*ColdItem
	pendingByGroup              map[[16]byte]map[exactKey]struct{}
	pendingByItem               map[queue.ItemKey]map[exactKey]struct{}
	pendingCountByQueue         map[uint64]int
	pendingSegCounts            map[uint64]int
	pendingBytes                int64
	pendingMinAtMS              int64
	pendingMaxAtMS              int64
	pendingOldestMono           time.Duration
	pendingMinWALSeq            uint64
	bufferedSpillCount          int
	bufferedItems               map[exactKey]*ColdItem
	bufferedLiveGen             map[exactKey]uint64
	bufferedByQueue             map[uint64]map[orderKey]*ColdItem
	bufferedByGroup             map[[16]byte]map[exactKey]struct{}
	bufferedByItem              map[queue.ItemKey]map[exactKey]struct{}
	bufferedCountByItem         map[bufferedItemKey]int
	bufferedCountByQueue        map[uint64]int
	bufferedOrderDups           map[orderKey]int
	flushingExact               map[exactKey]*ColdItem
	flushingByQueue             map[uint64]map[orderKey]*ColdItem
	flushingByGroup             map[[16]byte]map[exactKey]struct{}
	flushingByItem              map[queue.ItemKey]map[exactKey]struct{}
	flushingCountByQueue        map[uint64]int
	flushingSegCounts           map[uint64]int
	flushingItems               []ColdItem
	flushingMinWALSeq           uint64
	nextSSTMetaPinID            uint64
	pendingSSTMetaWALPins       map[uint64]uint64
	pendingConflictedEligs      map[eligKey]struct{}
	deferredManifestDecs        map[uint64]ackSegment
	relocApplyingSrc            map[uint64]struct{}
	provingDeadSegs             map[uint64]struct{}
	buildActive                 bool
	buildDone                   chan struct{}
	buildPostDeletes            [][]byte
	buildPostExcludes           [][]byte
	buildExcludedManifests      map[uint64]struct{}
	buildModifiedElig           map[eligKey]struct{}
	indexedAcks                 map[*indexedAck]struct{}
	buildExcludeStoreMeta       bool
	metaMutationGen             uint64
	inFlightDeleted             map[exactKey]inFlightDeleteState
	inFlightReputGen            map[exactKey]uint64
	inFlightIngestedGen         map[exactKey]uint64
	relocWatchers               map[*relocWatcher]struct{}
	relocDestSegs               map[uint64]int
	relocRemap                  map[uint64]*relocSegRemap
	relocRemapEntries           int
	relocRemapSeq               uint64
	scanHeadFloor               map[uint64]scanOrderFloor
	scanHeadGen                 uint64
	bulkCancels                 map[uint64]uint64
	windowedBulkCancels         map[uint64][]WindowedBulkCancel
	windowedBulkGen             uint64
	sweptWindowedBulkSeq        map[uint64]uint64
	windowedBulkCursor          map[uint64]scanOrderFloor
	groupCancels                map[uint64]uint64 // legacy 0x7C|0x02 decode/prune only
	dbQueueCount                map[uint64]int64
	segGroupFilter              map[uint64]*segIDFilter
	segQueueFilter              map[uint64]*segIDFilter
	maxCancelSeq                uint64
	sweptCancelSeq              map[uint64]uint64
	sparseSegments              map[uint64]sparseSample
	pendingDeferredRecycles     map[uint64]deferredRecycle
	manifests                   map[uint64]SegmentManifest
	dirtyManifests              map[uint64]struct{}
	storeMeta                   StoreMeta
	legacyStoreMeta             bool
	dirtyApplyMinWALSeq         uint64
	flushingDirtyApplyMinWALSeq uint64
	dirtyFlushActive            bool
	dirtyFlushGen               uint64
	dirtyFlushDone              chan struct{}
	beforeRelocApplyHook        func(ctx context.Context, srcSegID uint64, dstSegIDs []uint64) error
	afterGCListHook             func()
	beforeGCProveDeadHook       func()
	beforeCommitCutApplyHook    func()
	afterWinBulkPlanHook        func()
	testWindowedBulkScanBudget  int

	// Single-Cut double-buffered overlay state (guarded by metaMu).
	singleCutEnabled   bool
	appliedCutSeq      uint64
	appliedCutGen      uint64
	appliedCutApplySeq uint64
	durableCutSeq      uint64
	inFlightCutSeq     uint64
	inFlightCutGen     uint64
	activeCut          *singleCutLayer
	inFlightCut        *singleCutLayer
	cutCommitActive    bool
	cutCommitDone      chan struct{}
	cutApplyDone       chan struct{}

	// Tracks IndexBackend.Apply durability and in-flight Apply commits against FlushIndex.
	applySeq                atomic.Uint64
	flushedApplySeq         atomic.Uint64
	lastExactDeleteApplySeq atomic.Uint64
	inFlightApplies         atomic.Int64
	groupCancelCount        atomic.Int64
	overlayGroupCancelCount atomic.Int64
	windowedBulkCancelCount atomic.Int64
	bloomInserts            atomic.Uint64
	bloomDeletes            atomic.Uint64

	// Observability counters.
	statsSchedIndexBytes     atomic.Uint64
	statsExactIndexBytes     atomic.Uint64
	statsMetaIndexBytes      atomic.Uint64
	statsSSTIngests          atomic.Uint64
	statsSSTKeysIngested     atomic.Uint64
	statsSSTFilteredDeletes  atomic.Uint64
	statsWriteStalls         atomic.Uint64
	statsBloomHits           atomic.Uint64
	statsBloomNegatives      atomic.Uint64
	statsSpillFlushes        atomic.Uint64
	statsImmediateSpillBytes atomic.Uint64
	statsFutureSpillBytes    atomic.Uint64
	statsHeavySpillBytes     atomic.Uint64
	statsHeavyPromotions     atomic.Uint64
	statsSpillPoolInUse      atomic.Int64
	statsSpillPoolCached     atomic.Int64
	statsSpillPoolPeak       atomic.Int64
	statsRelocations         atomic.Uint64
	statsRelocatedLive       atomic.Uint64
	statsRelocatedSkipped    atomic.Uint64
	statsRecycledSegments    atomic.Uint64
	statsGCCountMismatches   atomic.Uint64
}

// Open initializes a Queue v2 coldstore.Store and recovers manifests, lazy
// tombstones, store metadata, per-queue backlog state, orphan sealed segments,
// and coldItemBloom from the configured IndexBackend.
func Open(cfg Config) (*Store, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	s := &Store{
		cfg:                     cfg,
		coldlog:                 cfg.ColdLog,
		index:                   cfg.Index,
		clock:                   cfg.Clock,
		pool:                    newSpillPoolWithBudget(cfg.SpillPoolMaxBytes, cfg.SpillChunkBytes, cfg.SpillPoolBudget, cfg.SpillPoolNodeMaxBytes),
		futureBufs:              make(map[coldlog.StreamKind]*streamBuffer),
		heavyBufs:               make(map[uint64]*streamBuffer),
		queueBacklogBytes:       make(map[uint64]int64),
		heavyKindByQueue:        make(map[uint64]coldlog.StreamKind),
		pendingExact:            make(map[exactKey]*ColdItem),
		pendingByQueue:          make(map[uint64]map[orderKey]*ColdItem),
		pendingByGroup:          make(map[[16]byte]map[exactKey]struct{}),
		pendingByItem:           make(map[queue.ItemKey]map[exactKey]struct{}),
		pendingCountByQueue:     make(map[uint64]int),
		pendingSegCounts:        make(map[uint64]int),
		bufferedItems:           make(map[exactKey]*ColdItem),
		bufferedLiveGen:         make(map[exactKey]uint64),
		bufferedByQueue:         make(map[uint64]map[orderKey]*ColdItem),
		bufferedByGroup:         make(map[[16]byte]map[exactKey]struct{}),
		bufferedByItem:          make(map[queue.ItemKey]map[exactKey]struct{}),
		bufferedCountByItem:     make(map[bufferedItemKey]int),
		bufferedCountByQueue:    make(map[uint64]int),
		bufferedOrderDups:       make(map[orderKey]int),
		pendingSSTMetaWALPins:   make(map[uint64]uint64),
		pendingConflictedEligs:  make(map[eligKey]struct{}),
		deferredManifestDecs:    make(map[uint64]ackSegment),
		relocApplyingSrc:        make(map[uint64]struct{}),
		provingDeadSegs:         make(map[uint64]struct{}),
		inFlightDeleted:         make(map[exactKey]inFlightDeleteState),
		inFlightReputGen:        make(map[exactKey]uint64),
		inFlightIngestedGen:     make(map[exactKey]uint64),
		relocWatchers:           make(map[*relocWatcher]struct{}),
		relocDestSegs:           make(map[uint64]int),
		relocRemap:              make(map[uint64]*relocSegRemap),
		scanHeadFloor:           make(map[uint64]scanOrderFloor),
		bulkCancels:             make(map[uint64]uint64),
		windowedBulkCancels:     make(map[uint64][]WindowedBulkCancel),
		sweptWindowedBulkSeq:    make(map[uint64]uint64),
		windowedBulkCursor:      make(map[uint64]scanOrderFloor),
		groupCancels:            make(map[uint64]uint64),
		dbQueueCount:            make(map[uint64]int64),
		segGroupFilter:          make(map[uint64]*segIDFilter),
		segQueueFilter:          make(map[uint64]*segIDFilter),
		sweptCancelSeq:          make(map[uint64]uint64),
		pendingDeferredRecycles: make(map[uint64]deferredRecycle),
		manifests:               make(map[uint64]SegmentManifest),
		dirtyManifests:          make(map[uint64]struct{}),
		singleCutEnabled:        cfg.SingleCut,
	}
	if cfg.SingleCut {
		s.activeCut = newSingleCutLayer()
	}
	s.bloom.Store(newColdItemBloom(cfg.BloomBits))
	if err := s.recoverFromIndex(); err != nil {
		return nil, err
	}
	return s, nil
}

// IsFrozen reports whether the underlying pebblepool partition is currently in
// pebblepool.StateFrozen (read-only for a partition move).
func (s *Store) IsFrozen() bool {
	if s == nil {
		return false
	}
	if f, ok := s.index.(interface{ IsFrozen() bool }); ok {
		return f.IsFrozen()
	}
	switch b := s.index.(type) {
	case *pebbleBackend:
		return b != nil && b.h != nil && b.h.Meta().State == pebblepool.StateFrozen
	case *memBackend:
		return b != nil && b.h != nil && b.h.Meta().State == pebblepool.StateFrozen
	}
	if s.cfg.Pebble != nil {
		return s.cfg.Pebble.Meta().State == pebblepool.StateFrozen
	}
	if s.cfg.Mem != nil {
		return s.cfg.Mem.Meta().State == pebblepool.StateFrozen
	}
	return false
}

func (s *Store) recoverFromIndex() error {
	// 1. Recover 0x7C|0x01 segment manifests.
	low, up := metaSubtypeBounds(MetaSubtypeSegmentManifest)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		segID, err := DecodeSegmentManifestKey(k)
		if err != nil {
			return err
		}
		m, err := DecodeSegmentManifestVal(segID, v)
		if err != nil {
			return err
		}
		s.manifests[segID] = m
		return nil
	}); err != nil {
		return err
	}

	// 2. Recover 0x7C|0x02 partition-wide group cancel tombstones.
	low, up = metaSubtypeBounds(MetaSubtypeGroupCancel)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		gHash, err := DecodeGroupCancelKey(k)
		if err != nil {
			return err
		}
		seq, err := DecodeCancelVal(v)
		if err != nil {
			return err
		}
		if seq > s.groupCancels[gHash] {
			s.groupCancels[gHash] = seq
		}
		if seq > s.maxCancelSeq {
			s.maxCancelSeq = seq
		}
		return nil
	}); err != nil {
		return err
	}
	s.groupCancelCount.Store(int64(len(s.groupCancels)))

	// 3. Recover 0x7C|0x03 bulk cancel tombstones.
	low, up = metaSubtypeBounds(MetaSubtypeBulkCancel)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		qID, err := DecodeBulkCancelKey(k)
		if err != nil {
			return err
		}
		seq, err := DecodeCancelVal(v)
		if err != nil {
			return err
		}
		if seq > s.bulkCancels[qID] {
			s.bulkCancels[qID] = seq
		}
		if seq > s.maxCancelSeq {
			s.maxCancelSeq = seq
		}
		return nil
	}); err != nil {
		return err
	}

	// 3b. Recover 0x7C|0x05 windowed bulk cancel tombstones.
	low, up = metaSubtypeBounds(MetaSubtypeWindowedBulkCancel)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		qID, cancelSeq, err := DecodeWindowedBulkCancelKey(k)
		if err != nil {
			return err
		}
		startMS, endMS, err := DecodeWindowedBulkCancelVal(v)
		if err != nil {
			return err
		}
		s.addWindowedBulkCancelMetaLocked(WindowedBulkCancel{
			QueueID:   qID,
			StartMS:   startMS,
			EndMS:     endMS,
			CancelSeq: cancelSeq,
		})
		return nil
	}); err != nil {
		return err
	}

	// 4. Recover 0x7C|0x04 StoreMeta and advance monotonic coldlog NextSegID.
	var smKey [StoreMetaKeyLen]byte
	if raw, ok, err := s.index.Get(EncodeStoreMetaKey(&smKey)); err != nil {
		return err
	} else if ok {
		m, err := DecodeStoreMetaVal(raw)
		if err != nil {
			return err
		}
		s.storeMeta = m
		s.legacyStoreMeta = len(raw) == LegacyStoreMetaValLen
	}
	if s.storeMeta.NextSegID > 0 {
		s.coldlog.AdvanceNextSegID(s.storeMeta.NextSegID)
	}
	if curNext := s.coldlog.NextSegID(); curNext > s.storeMeta.NextSegID {
		s.storeMeta.NextSegID = curNext
	}

	// 4b. Recover 0x7C|0x08 Single-Cut (AppliedCutSeq, AppliedCutGen) (default 0, 0).
	var cutKey [AppliedCutSeqKeyLen]byte
	if raw, ok, err := s.index.Get(EncodeAppliedCutSeqKey(&cutKey)); err != nil {
		return err
	} else if ok {
		seq, gen, err := DecodeAppliedCutMetaVal(raw)
		if err != nil {
			return err
		}
		s.appliedCutSeq = seq
		s.appliedCutGen = gen
	}

	// 5. Scan 0x7B ExactItem keys to rebuild coldItemBloom, queue backlog,
	// per-group/per-queue physical counts, per-segment filters, and
	// authoritative per-segment live/dead/MinEnqueueSeq stats.
	coldlogSegs := s.coldlog.ListSegments()
	presentSegs := make(map[uint64]coldlog.SegmentInfo, len(coldlogSegs))
	for _, seg := range coldlogSegs {
		presentSegs[seg.SegmentID] = seg
	}
	var estManifestLive uint64
	for _, m := range s.manifests {
		estManifestLive += uint64(m.LiveCount)
	}
	if targetBits := max(s.cfg.BloomBits, bloomBitsForCount(estManifestLive)); targetBits > s.bloom.Load().numBits() {
		s.bloom.Store(newColdItemBloom(targetBits))
	}

	type segScanStats struct {
		liveCount     uint32
		liveBytes     uint64
		minAtMS       int64
		maxAtMS       int64
		hasLive       bool
		minEnqueueSeq uint64
	}
	type staleMissingKey struct {
		queueID    uint64
		atMS       int64
		itemKey    queue.ItemKey
		enqueueSeq uint64
		groupID    [16]byte
	}
	bloom := s.bloom.Load()
	frozen := s.frozenAtOpen()
	segStats := make(map[uint64]*segScanStats)
	eligibility := make(map[eligKey]recoveryTotals)
	var staleMissingCanceled []staleMissingKey
	low, up = familyBounds(FamilyExactItem)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		itemKey, enqSeq, err := DecodeExactItemKey(k)
		if err != nil {
			return err
		}
		ev, err := DecodeExactItemVal(v)
		if err != nil {
			return err
		}
		qID := ev.QueueID
		segID := ev.Ref.SegmentID
		canceled := s.isCanceledMetaLocked(qID, ev.GroupID, enqSeq, ev.Flags)
		if canceled && segID != 0 {
			if _, segExists := presentSegs[segID]; !segExists {
				// Stale canceled 0x7B pointing at a segment no longer on disk:
				// sweep it during recovery (when writable) and force 0x7A repair.
				ek := eligKey{atMS: ev.AtMS, queueID: qID}
				if _, seen := eligibility[ek]; !seen {
					eligibility[ek] = recoveryTotals{}
				}
				if !frozen {
					staleMissingCanceled = append(staleMissingCanceled, staleMissingKey{
						queueID:    qID,
						atMS:       ev.AtMS,
						itemKey:    itemKey,
						enqueueSeq: enqSeq,
						groupID:    ev.GroupID,
					})
				}
				return nil
			}
		}

		// Lazy cancels leave physical order keys in the eligibility count.
		ek := eligKey{atMS: ev.AtMS, queueID: qID}
		totals := eligibility[ek]
		totals.exact++
		if totals.minExact == 0 || (enqSeq > 0 && enqSeq < totals.minExact) {
			totals.minExact = enqSeq
		}
		totals.lastExact = max(totals.lastExact, enqSeq)
		eligibility[ek] = totals

		s.incDBCountsMetaLocked(qID)
		s.addSegFiltersMetaLocked(segID, qID, ev.GroupID, ev.Flags)

		var st *segScanStats
		if segID != 0 {
			st = segStats[segID]
			if st == nil {
				st = &segScanStats{}
				segStats[segID] = st
			}
			if enqSeq > 0 && (st.minEnqueueSeq == 0 || enqSeq < st.minEnqueueSeq) {
				st.minEnqueueSeq = enqSeq
			}
		}
		// a canceled row counts until GC sweeps it or DeleteItem removes it.
		// without this a delete of the row lowers the count of a live item,
		// and GC then unlinks the segment that contains that item.
		if st != nil {
			st.liveCount++
			st.liveBytes += uint64(ev.EncodedLen)
		}
		s.queueBacklogBytes[qID] += int64(ev.EncodedLen)
		if canceled {
			return nil
		}
		bloom.Add(itemKey)
		if st != nil {
			if !st.hasLive {
				st.minAtMS = ev.AtMS
				st.maxAtMS = ev.AtMS
				st.hasLive = true
			} else {
				if ev.AtMS < st.minAtMS {
					st.minAtMS = ev.AtMS
				}
				if ev.AtMS > st.maxAtMS {
					st.maxAtMS = ev.AtMS
				}
			}
		}
		if s.queueBacklogBytes[qID] >= s.cfg.HeavyPointerThresholdBytes {
			if _, ok := s.heavyKindByQueue[qID]; !ok {
				maxSlots := uint64(s.cfg.MaxOpenHeavyStreams)
				if maxSlots == 0 || maxSlots > maxHeavyStreamSlots {
					maxSlots = maxHeavyStreamSlots
				}
				slot := s.nextHeavySlot % maxSlots
				s.nextHeavySlot++
				s.heavyKindByQueue[qID] = StreamKindHeavyBase + coldlog.StreamKind(slot)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	s.bloomInserts.Store(0)
	s.bloomDeletes.Store(0)
	if len(staleMissingCanceled) > 0 && !frozen {
		const sweepBatchSize = 256
		for start := 0; start < len(staleMissingCanceled); start += sweepBatchSize {
			chunk := staleMissingCanceled[start:min(start+sweepBatchSize, len(staleMissingCanceled))]
			if err := s.applyIndex(func(w IndexWriter) error {
				var oKey [OrderKeyLen]byte
				var xKey [ExactItemKeyLen]byte
				delOrder := make([]bool, len(chunk))
				for i, sc := range chunk {
					rawO, okO, gerr := s.index.Get(EncodeOrderKey(&oKey, sc.queueID, sc.atMS, sc.itemKey))
					if gerr != nil {
						return gerr
					}
					if okO {
						if ov, derr := DecodeOrderVal(rawO); derr == nil && ov.EnqueueSeq == sc.enqueueSeq {
							delOrder[i] = true
						}
					}
				}
				s.metaMu.Lock()
				s.recordDirtyApplyMetaLocked(s.storeMeta.AppliedWALSeq)
				s.metaMu.Unlock()
				for i, sc := range chunk {
					if delOrder[i] {
						if err := w.Delete(EncodeOrderKey(&oKey, sc.queueID, sc.atMS, sc.itemKey)); err != nil {
							return err
						}
					}
					if err := w.Delete(EncodeExactItemKey(&xKey, sc.itemKey, sc.enqueueSeq)); err != nil {
						return err
					}
					if err := deleteGroupRow(w, sc.groupID, sc.queueID, sc.itemKey, sc.enqueueSeq); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
	}
	if !frozen {
		if err := s.recoverEligibility(eligibility); err != nil {
			return err
		}
		if len(staleMissingCanceled) > 0 {
			if err := s.FlushIndex(context.Background()); err != nil {
				return err
			}
		}
	}

	// 6. Reconcile coldlog segments and SegmentManifests authoritatively against
	// the full 0x7B scan so a crash between IngestSortedSST and persistSSTMetadata
	// never leaves stale LiveCount or missing manifests, and segments still
	// referenced by canceled 0x7B keys remain tracked until GC cleans up Pebble.
	var staleManifestIDs []uint64
	for _, seg := range coldlogSegs {
		st, hasRef := segStats[seg.SegmentID]
		if !hasRef {
			// Never unlink sealed zero-ref segments inside Open()/recoverFromIndex():
			// a sealed segment may be referenced solely by an uncommitted
			// checkpoint.bin pendingCut.Rewrites that RestoreFromCheckpoint has
			// not yet committed to Pebble 0x7B (including on a first-checkpoint
			// 0 -> N double crash between PurgeAboveSeq and CommitCheckpointCut,
			// even if the caller did not set Config.SingleCut before Open()).
			// Reconcile any stale LiveCount > 0 down to 0 so RunMaintenanceGC
			// recycles truly dead sealed segments cleanly after restore completes.
			if prevMan, hadMan := s.manifests[seg.SegmentID]; hadMan && prevMan.LiveCount > 0 {
				prevMan.DeadCount += prevMan.LiveCount
				prevMan.LiveCount = 0
				prevMan.LiveBytes = 0
				s.manifests[seg.SegmentID] = prevMan
				s.dirtyManifests[seg.SegmentID] = struct{}{}
			}
			continue
		}
		prev, hadPrev := s.manifests[seg.SegmentID]
		var deadCount uint32
		if seg.RecordCount > uint64(st.liveCount) {
			deadCount = uint32(seg.RecordCount - uint64(st.liveCount))
		}
		if hadPrev && prev.DeadCount > deadCount {
			deadCount = prev.DeadCount
		}
		minWAL := seg.MinWALSeq
		if minWAL == 0 && hadPrev {
			minWAL = prev.MinWALSeq
		}
		maxWAL := seg.MaxWALSeq
		if hadPrev && prev.MaxWALSeq > maxWAL {
			maxWAL = prev.MaxWALSeq
		}
		minAt := st.minAtMS
		maxAt := st.maxAtMS
		if !st.hasLive && hadPrev {
			minAt = prev.MinAtMS
			maxAt = prev.MaxAtMS
		}
		minEnq := st.minEnqueueSeq
		if minEnq == 0 && hadPrev {
			minEnq = prev.MinEnqueueSeq
		}
		reconciled := SegmentManifest{
			SegmentID:     seg.SegmentID,
			StreamKind:    seg.StreamKind,
			MinWALSeq:     minWAL,
			MaxWALSeq:     maxWAL,
			LiveCount:     st.liveCount,
			DeadCount:     deadCount,
			LiveBytes:     st.liveBytes,
			MinAtMS:       minAt,
			MaxAtMS:       maxAt,
			MinEnqueueSeq: minEnq,
		}
		s.manifests[seg.SegmentID] = reconciled
		if !hadPrev || reconciled != prev {
			s.dirtyManifests[seg.SegmentID] = struct{}{}
		}
	}

	// Remove orphan manifests for segments no longer present in coldlog.
	for segID := range s.manifests {
		if _, exists := presentSegs[segID]; !exists {
			delete(s.manifests, segID)
			delete(s.dirtyManifests, segID)
			delete(s.segGroupFilter, segID)
			delete(s.segQueueFilter, segID)
			staleManifestIDs = append(staleManifestIDs, segID)
		}
	}
	if len(staleManifestIDs) > 0 && !frozen {
		if err := s.applyIndex(func(w IndexWriter) error {
			var mKey [SegmentManifestKeyL]byte
			for _, segID := range staleManifestIDs {
				if err := w.Delete(EncodeSegmentManifestKey(&mKey, segID)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// RebuildBloom constructs a fresh lock-free coldItemBloom from Pebble 0x7B plus
// pendingDelta/flushingDelta and swaps it atomically so long-lived churn can
// clear stale filter bits without false negatives during rotation.
func (s *Store) RebuildBloom(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	if s.rebuildingBloom != nil {
		s.metaMu.Unlock()
		return nil
	}
	s.opWG.Add(1)
	estLive := s.estimatedLiveItemsMetaLocked()
	fresh := newColdItemBloom(max(s.cfg.BloomBits, bloomBitsForCount(estLive)))
	// Populate bufferedItems, pendingExact, and flushingExact before unlocking
	// metaMu so a concurrent flush cannot cause a false negative in fresh.
	for _, it := range s.bufferedItems {
		if !s.isCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
			fresh.Add(it.ItemKey)
		}
	}
	for _, it := range s.pendingExact {
		if !s.isCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
			fresh.Add(it.ItemKey)
		}
	}
	for _, it := range s.flushingExact {
		if !s.isCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
			fresh.Add(it.ItemKey)
		}
	}
	if s.singleCutEnabled {
		if s.inFlightCut != nil {
			for _, it := range s.inFlightCut.rewrites {
				fresh.Add(it.ItemKey)
			}
		}
		if s.activeCut != nil {
			for _, it := range s.activeCut.rewrites {
				fresh.Add(it.ItemKey)
			}
		}
	}
	s.rebuildingBloom = fresh
	s.metaMu.Unlock()
	defer s.opWG.Done()

	swapped := false
	defer func() {
		if !swapped {
			s.metaMu.Lock()
			if s.rebuildingBloom == fresh {
				s.rebuildingBloom = nil
			}
			s.metaMu.Unlock()
		}
	}()

	low, up := familyBounds(FamilyExactItem)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		itemKey, enqSeq, err := DecodeExactItemKey(k)
		if err != nil {
			return err
		}
		ev, err := DecodeExactItemVal(v)
		if err != nil {
			return err
		}
		s.metaMu.Lock()
		canceled := s.isCanceledMetaLocked(ev.QueueID, ev.GroupID, enqSeq, ev.Flags)
		s.metaMu.Unlock()
		if !canceled {
			fresh.Add(itemKey)
		}
		return nil
	}); err != nil {
		return err
	}

	s.metaMu.Lock()
	for _, it := range s.bufferedItems {
		if !s.isCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
			fresh.Add(it.ItemKey)
		}
	}
	for _, it := range s.pendingExact {
		if !s.isCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
			fresh.Add(it.ItemKey)
		}
	}
	for _, it := range s.flushingExact {
		if !s.isCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
			fresh.Add(it.ItemKey)
		}
	}
	if s.singleCutEnabled {
		if s.inFlightCut != nil {
			for _, it := range s.inFlightCut.rewrites {
				fresh.Add(it.ItemKey)
			}
		}
		if s.activeCut != nil {
			for _, it := range s.activeCut.rewrites {
				fresh.Add(it.ItemKey)
			}
		}
	}
	s.bloom.Store(fresh)
	s.rebuildingBloom = nil
	s.bloomInserts.Store(0)
	s.bloomDeletes.Store(0)
	swapped = true
	s.metaMu.Unlock()
	return nil
}

func (s *Store) scanRange(lower, upper []byte, fn func(k, v []byte) error) error {
	it, err := s.index.NewIter(lower, upper)
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	for ok := it.First(); ok; ok = it.Next() {
		if err := fn(it.LogicalKey(), it.Value()); err != nil {
			return err
		}
	}
	return it.Error()
}

// Close marks the store closed, drains all in-flight FlushPendingSST,
// RelocateSegment, and RebuildBloom operations, and releases all SpillPool chunks.
// Callers retain ownership of ColdLog and IndexBackend.
func (s *Store) Close() error {
	s.writeMu.Lock()
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		s.writeMu.Unlock()
		return nil
	}
	s.closed = true
	s.metaMu.Unlock()
	s.writeMu.Unlock()

	// Drain in-flight background/long-running operations before releasing buffers.
	s.opWG.Wait()

	s.writeMu.Lock()
	if s.immBuf != nil && s.immBuf.chunk != nil {
		s.pool.release(s.immBuf.chunk)
		s.immBuf = nil
	}
	for k, sb := range s.futureBufs {
		if sb.chunk != nil {
			s.pool.release(sb.chunk)
		}
		delete(s.futureBufs, k)
	}
	for k, sb := range s.heavyBufs {
		if sb.chunk != nil {
			s.pool.release(sb.chunk)
		}
		delete(s.heavyBufs, k)
	}
	s.pool.ShrinkIdle()
	s.statsSpillPoolInUse.Store(s.pool.inUseBytes)
	s.statsSpillPoolCached.Store(s.pool.cachedBytes)
	s.minSpillWALSeq.Store(0)

	var deferredHandles []*coldlog.RelocateHandle
	s.metaMu.Lock()
	s.bufferedSpillCount = 0
	clear(s.bufferedItems)
	clear(s.bufferedLiveGen)
	clear(s.bufferedByQueue)
	clear(s.bufferedByGroup)
	clear(s.bufferedByItem)
	clear(s.bufferedCountByItem)
	clear(s.bufferedCountByQueue)
	clear(s.bufferedOrderDups)
	clear(s.pendingByGroup)
	clear(s.pendingByItem)
	clear(s.pendingCountByQueue)
	s.flushingByGroup = nil
	s.flushingByItem = nil
	s.flushingCountByQueue = nil
	clear(s.pendingSSTMetaWALPins)
	clear(s.pendingConflictedEligs)
	clear(s.deferredManifestDecs)
	clear(s.relocApplyingSrc)
	clear(s.provingDeadSegs)
	clear(s.inFlightReputGen)
	clear(s.inFlightIngestedGen)
	clear(s.dbQueueCount)
	clear(s.windowedBulkCancels)
	clear(s.sweptWindowedBulkSeq)
	clear(s.windowedBulkCursor)
	s.windowedBulkCancelCount.Store(0)
	clear(s.segGroupFilter)
	clear(s.segQueueFilter)
	for segID, dr := range s.pendingDeferredRecycles {
		if dr.relocHandle != nil {
			deferredHandles = append(deferredHandles, dr.relocHandle)
		}
		delete(s.pendingDeferredRecycles, segID)
	}
	clear(s.relocRemap)
	s.relocRemapEntries = 0
	clear(s.scanHeadFloor)
	s.scanHeadGen++
	clear(s.sparseSegments)
	s.activeCut = nil
	s.inFlightCut = nil
	s.inFlightCutSeq = 0
	s.inFlightCutGen = 0
	s.overlayGroupCancelCount.Store(0)
	s.metaMu.Unlock()
	s.writeMu.Unlock()
	for _, h := range deferredHandles {
		h.Abort()
	}
	return nil
}

// applyIndex executes fn inside IndexBackend.Apply while tracking in-flight
// commits so flushDirtyApplies never clears dirtyApplyMinWALSeq early.
func (s *Store) applyIndex(fn func(w IndexWriter) error) error {
	s.inFlightApplies.Add(1)
	defer s.inFlightApplies.Add(-1)
	return s.index.Apply(fn, 0)
}

// Spill buffers entries into placement streams sharing the bounded SpillPool,
// automatically flushing full chunks to coldlog and pendingDelta in delivery
// order, and triggering bulk SST ingest when delta thresholds are reached.
//
// do not run a put and a delete of the same item at the same time.  see
// DeleteItemWithWALSeq.
func (s *Store) Spill(ctx context.Context, entries ...SpillEntry) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(entries) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.writeMu.Lock()
	err := func() error {
		defer s.writeMu.Unlock()
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		s.metaMu.Unlock()

		for _, e := range entries {
			if _, err := s.bufferSpillEntryWriteLocked(ctx, e); err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil {
		return err
	}
	return s.maybeAutoFlushPendingSST(ctx)
}

// PutDirectCold routes a single entry through the sorted SpillPool and 256 KiB
// heavy-pointer promotion pipeline while keeping it immediately visible to all
// read, scan, and lookup methods. It never leaves an entry exposed on error.
//
// do not run a put and a delete of the same item at the same time.  see
// DeleteItemWithWALSeq.
func (s *Store) PutDirectCold(ctx context.Context, entry SpillEntry) (ColdItem, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ColdItem{}, err
	}
	if entry.QueueID == 0 {
		return ColdItem{}, fmt.Errorf("%w: queueID must be non-zero", ErrInvalidEntry)
	}

	s.writeMu.Lock()
	item, err := func() (ColdItem, error) {
		defer s.writeMu.Unlock()
		if s.IsFrozen() {
			return ColdItem{}, pebblepool.ErrPartitionFrozen
		}
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return ColdItem{}, ErrClosed
		}
		s.metaMu.Unlock()

		return s.bufferSpillEntryWriteLocked(ctx, entry)
	}()
	if err != nil {
		return ColdItem{}, err
	}
	// Best-effort auto-flush after acceptance: never return an error once the
	// entry is already accepted into coldstore so callers never fall back to
	// hot storage and double-deliver the item.
	_ = s.maybeAutoFlushPendingSST(ctx)
	return item, nil
}

// FlushSpillBuffers flushes all buffered SpillPool chunks into coldlog (sorted
// in delivery order) and publishes their entries into pendingDelta, returning
// 100% of SpillPool chunks immediately.
func (s *Store) FlushSpillBuffers(ctx context.Context) error {
	if err := s.flushAllSpillBuffersInternal(ctx); err != nil {
		return err
	}
	return s.maybeAutoFlushPendingSST(ctx)
}

// FlushAndSync flushes all buffered spill chunks to coldlog, page-pads and
// Fdatasyncs all active coldlog segments without sealing them (releasing
// coldlog.WALReclaimFloor() to 0), and flushes pending index Apply mutations.
func (s *Store) FlushAndSync(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.FlushSpillBuffers(ctx); err != nil {
		return err
	}

	s.writeMu.Lock()
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		s.writeMu.Unlock()
		return ErrClosed
	}
	s.metaMu.Unlock()

	err := s.coldlog.SyncAll()
	s.writeMu.Unlock()
	if err != nil {
		return err
	}
	if err := s.persistSingleCutDirtyManifests(ctx); err != nil {
		return err
	}
	return s.FlushIndex(ctx)
}

// FlushAndSeal flushes all buffered spill chunks to coldlog, seals and
// Fdatasyncs all active coldlog segments, updates manifests, and flushes
// pending index Apply mutations. Intended for snapshot/move cuts and shutdown.
func (s *Store) FlushAndSeal(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.FlushSpillBuffers(ctx); err != nil {
		return err
	}

	s.writeMu.Lock()
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		s.writeMu.Unlock()
		return ErrClosed
	}
	s.metaMu.Unlock()

	sealed, err := s.coldlog.SealAll()
	if err != nil {
		s.writeMu.Unlock()
		return err
	}
	if len(sealed) > 0 {
		s.metaMu.Lock()
		for _, info := range sealed {
			if m, ok := s.manifests[info.SegmentID]; ok {
				if info.MinWALSeq > 0 && (m.MinWALSeq == 0 || info.MinWALSeq < m.MinWALSeq) {
					m.MinWALSeq = info.MinWALSeq
				}
				if info.MaxWALSeq > m.MaxWALSeq {
					m.MaxWALSeq = info.MaxWALSeq
				}
				s.manifests[info.SegmentID] = m
				s.dirtyManifests[info.SegmentID] = struct{}{}
			}
		}
		s.metaMu.Unlock()
	}
	s.writeMu.Unlock()
	if err := s.persistSingleCutDirtyManifests(ctx); err != nil {
		return err
	}
	return s.FlushIndex(ctx)
}

func (s *Store) persistSingleCutDirtyManifests(ctx context.Context) error {
	var dirtySnap []SegmentManifest
	s.metaMu.Lock()
	if s.singleCutEnabled && !s.closed && len(s.dirtyManifests) > 0 {
		dirtySnap = make([]SegmentManifest, 0, len(s.dirtyManifests))
		for segID := range s.dirtyManifests {
			if m, ok := s.manifests[segID]; ok {
				dirtySnap = append(dirtySnap, m)
			}
		}
	}
	metaSnap := s.storeMeta
	s.metaMu.Unlock()
	if len(dirtySnap) == 0 {
		return nil
	}
	return s.persistSSTMetadata(ctx, dirtySnap, metaSnap, 0, 0)
}

// DeleteItem deletes a cold item from pendingDelta/flushingDelta and Pebble,
// coordinating with any in-flight SST build so the item can never resurrect.
func (s *Store) DeleteItem(ctx context.Context, queueID uint64, atMS int64, itemKey queue.ItemKey, enqueueSeq uint64) error {
	return s.DeleteItemWithWALSeq(ctx, queueID, atMS, itemKey, enqueueSeq, 0)
}

// DeleteItemWithWALSeq deletes a cold item and pins WALReclaimFloor at walSeq
// (or pre-Apply AppliedWALSeq when walSeq == 0) until Pebble flushes.
//
// the caller runs the puts and the deletes of one item one after the other.  if
// they overlap, the order row of the old due time can stay and point at a
// deleted segment.
func (s *Store) DeleteItemWithWALSeq(ctx context.Context, queueID uint64, atMS int64, itemKey queue.ItemKey, enqueueSeq, walSeq uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	if s.deleteDeferredItemMetaLocked(queueID, atMS, itemKey, enqueueSeq, walSeq) {
		s.metaMu.Unlock()
		return nil
	}
	s.metaMu.Unlock()

	return s.deleteItemDirectWithWALSeq(ctx, queueID, atMS, itemKey, enqueueSeq, walSeq)
}

func (s *Store) deleteItemDirectWithWALSeq(ctx context.Context, queueID uint64, atMS int64, itemKey queue.ItemKey, enqueueSeq, walSeq uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	ek := exactKey{queueID: queueID, itemKey: itemKey, enqueueSeq: enqueueSeq}
	okKey := orderKey{queueID: queueID, atMS: atMS, itemKey: itemKey}

	var xKeyBuf [ExactItemKeyLen]byte
	exactBytes := EncodeExactItemKey(&xKeyBuf, itemKey, enqueueSeq)

	// Step 1: Register delete under metaMu before touching Pebble so any
	// concurrent IngestSortedSST PostBuildDeletes callback observes it.
	var (
		extraAtMSBuf  [4]int64
		extraAtMS     = extraAtMSBuf[:0]
		preAppliedWAL uint64
		preScanGen    uint64
		removedEncLen uint32
		delGen        uint64
		knownGroupID  [16]byte
	)
	addExtraAtMS := func(candidate int64) {
		if candidate == atMS {
			return
		}
		for _, existing := range extraAtMS {
			if existing == candidate {
				return
			}
		}
		extraAtMS = append(extraAtMS, candidate)
	}
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	preAppliedWAL = s.storeMeta.AppliedWALSeq
	preScanGen = s.scanHeadGen
	if bufItem, isBuffered := s.bufferedItems[ek]; isBuffered {
		addExtraAtMS(bufItem.AtMS)
		if bufItem.GroupID != ([16]byte{}) {
			knownGroupID = bufItem.GroupID
		}
		s.removeBufferedItemMetaLocked(ek, bufItem.AtMS)
		s.bufferedSpillCount = len(s.bufferedItems)
		s.decBacklogMetaLocked(queueID, bufItem.EncodedLen)
		removedEncLen = bufItem.EncodedLen
	}
	s.metaMutationGen++
	delGen = s.metaMutationGen
	delState := s.inFlightDeleted[ek]
	delState.count++
	if delGen > delState.maxGen {
		delState.maxGen = delGen
	}
	s.inFlightDeleted[ek] = delState
	for w := range s.relocWatchers {
		w.deleted[ek] = struct{}{}
	}

	if it, exists := s.pendingExact[ek]; exists {
		addExtraAtMS(it.AtMS)
		if it.GroupID != ([16]byte{}) {
			knownGroupID = it.GroupID
		}
		s.dropCopyMetaLocked(it)
		removedEncLen = it.EncodedLen
		delete(s.pendingExact, ek)
		delByGroup(s.pendingByGroup, it.GroupID, ek)
		delByItem(s.pendingByItem, it.ItemKey, ek)
		if n := s.pendingCountByQueue[queueID] - 1; n <= 0 {
			delete(s.pendingCountByQueue, queueID)
		} else {
			s.pendingCountByQueue[queueID] = n
		}
		s.pendingBytes -= int64(it.EncodedLen)
		if s.pendingBytes < 0 {
			s.pendingBytes = 0
		}
		s.decPendingSegCountMetaLocked(it.Ref.SegmentID)
		storedOK := orderKey{queueID: queueID, atMS: it.AtMS, itemKey: itemKey}
		restoreSurvivingOrderKeyMetaLocked(s.pendingExact, s.pendingByQueue, s.pendingCountByQueue, storedOK, enqueueSeq)
		if storedOK != okKey {
			restoreSurvivingOrderKeyMetaLocked(s.pendingExact, s.pendingByQueue, s.pendingCountByQueue, okKey, enqueueSeq)
		}
		if it.WALSeq == s.pendingMinWALSeq {
			s.recomputePendingMinWALSeqMetaLocked()
		}
	}

	if it, exists := s.flushingExact[ek]; exists {
		addExtraAtMS(it.AtMS)
		if it.GroupID != ([16]byte{}) {
			knownGroupID = it.GroupID
		}
		// after the ingest starts this copy is a row, and the row delete below
		// drops it.
		if !s.ingestStartedMetaLocked() {
			s.dropCopyMetaLocked(it)
		}
		removedEncLen = it.EncodedLen
		delete(s.flushingExact, ek)
		delByGroup(s.flushingByGroup, it.GroupID, ek)
		delByItem(s.flushingByItem, it.ItemKey, ek)
		if n := s.flushingCountByQueue[queueID] - 1; n <= 0 {
			delete(s.flushingCountByQueue, queueID)
		} else {
			s.flushingCountByQueue[queueID] = n
		}
		s.decFlushingSegCountMetaLocked(it.Ref.SegmentID)
		storedOK := orderKey{queueID: queueID, atMS: it.AtMS, itemKey: itemKey}
		restoreSurvivingOrderKeyMetaLocked(s.flushingExact, s.flushingByQueue, s.flushingCountByQueue, storedOK, enqueueSeq)
		if storedOK != okKey {
			restoreSurvivingOrderKeyMetaLocked(s.flushingExact, s.flushingByQueue, s.flushingCountByQueue, okKey, enqueueSeq)
		}
		if it.WALSeq == s.flushingMinWALSeq {
			s.recomputeFlushingMinWALSeqMetaLocked()
		}
	}

	if s.buildActive {
		shouldDeleteOrderInBuild := func(checkAtMS int64) bool {
			checkOK := orderKey{queueID: queueID, atMS: checkAtMS, itemKey: itemKey}
			if qMap, ok := s.bufferedByQueue[queueID]; ok {
				if cur, found := qMap[checkOK]; found && cur.EnqueueSeq > enqueueSeq {
					return false
				}
			}
			if qMap, ok := s.pendingByQueue[queueID]; ok {
				if cur, found := qMap[checkOK]; found && cur.EnqueueSeq > enqueueSeq {
					return false
				}
			}
			if qMap, ok := s.flushingByQueue[queueID]; ok {
				if cur, found := qMap[checkOK]; found && cur.EnqueueSeq > enqueueSeq {
					return false
				}
			}
			return true
		}
		s.buildPostDeletes = append(s.buildPostDeletes, slices.Clone(exactBytes))
		if knownGroupID != ([16]byte{}) {
			var gKeyBuf [GroupItemKeyLen]byte
			s.buildPostDeletes = append(s.buildPostDeletes, slices.Clone(EncodeGroupItemKey(&gKeyBuf, knownGroupID, queueID, itemKey, enqueueSeq)))
		}
		if shouldDeleteOrderInBuild(atMS) {
			var oKeyBuf [OrderKeyLen]byte
			s.buildPostDeletes = append(s.buildPostDeletes, slices.Clone(EncodeOrderKey(&oKeyBuf, queueID, atMS, itemKey)))
		}
		s.buildModifiedElig[eligKey{atMS: atMS, queueID: queueID}] = struct{}{}
		for _, storedAt := range extraAtMS {
			if shouldDeleteOrderInBuild(storedAt) {
				var altOBuf [OrderKeyLen]byte
				s.buildPostDeletes = append(s.buildPostDeletes, slices.Clone(EncodeOrderKey(&altOBuf, queueID, storedAt, itemKey)))
			}
			s.buildModifiedElig[eligKey{atMS: storedAt, queueID: queueID}] = struct{}{}
		}
	}
	s.metaMu.Unlock()

	defer func() {
		s.metaMu.Lock()
		if st := s.inFlightDeleted[ek]; st.count <= 1 {
			delete(s.inFlightDeleted, ek)
			delete(s.inFlightReputGen, ek)
			delete(s.inFlightIngestedGen, ek)
		} else {
			st.count--
			s.inFlightDeleted[ek] = st
		}
		s.metaMu.Unlock()
	}()

	pinWAL := walSeq
	if pinWAL == 0 {
		if preAppliedWAL > 0 {
			pinWAL = preAppliedWAL
		} else if enqueueSeq > 0 {
			pinWAL = enqueueSeq
		} else {
			pinWAL = 1
		}
	}

	// Step 2: Inside Apply (under applyMu), resolve live 0x7B ref/segID/AtMS,
	// verify 0x79 EnqueueSeq ownership across both caller atMS and any stored
	// AtMS, read 0x7A eligibility counts, update manifest + queue backlog + WAL
	// floor pin under metaMu, and stage all mutations atomically.
	type orderDeleteTarget struct {
		atMS       int64
		orderKey   [OrderKeyLen]byte
		eligKey    [EligibilityKeyLen]byte
		eligExists bool
		eligCnt    uint32
		eligMinSeq uint64
		eligMaxSeq uint64
	}
	var (
		commitSegID         uint64
		commitEncLen        uint32
		wroteManifest       bool
		skippedByReput      bool
		deletedOrderAtMSBuf [5]int64
		deletedOrderAtMS    []int64
		deletedExactInDB    bool
		metaBytes           uint64
		schedBytes          uint64
		delAck              = &indexedAck{}
		registeredDelAck    bool
	)
	defer func() {
		if registeredDelAck {
			s.metaMu.Lock()
			delete(s.indexedAcks, delAck)
			registeredDelAck = false
			s.metaMu.Unlock()
		}
	}()
	if err := s.applyIndex(func(w IndexWriter) error {
		commitSegID = 0
		commitEncLen = 0
		wroteManifest = false
		skippedByReput = false
		deletedOrderAtMS = deletedOrderAtMSBuf[:0]
		deletedExactInDB = false
		metaBytes = 0
		schedBytes = 0

		// Phase 2a: Read live Pebble state under applyMu BEFORE acquiring metaMu.
		existedInDB := false
		decodedDBExact := false
		var dbExactVal ExactItemValue
		var targetSegID uint64
		var targetEncLen uint32
		if rawX, okX, gerr := s.index.Get(exactBytes); gerr != nil {
			return gerr
		} else if okX {
			if ev, derr := DecodeExactItemVal(rawX); derr == nil && ev.QueueID == queueID {
				existedInDB = true
				dbExactVal = ev
				decodedDBExact = true
				// Always prefer current Pebble ref segID in case relocation moved it.
				targetSegID = ev.Ref.SegmentID
				targetEncLen = ev.EncodedLen
			}
		}

		// Deduplicate candidate AtMS values (caller atMS, Step 1 in-memory storedAt,
		// and Pebble 0x7B dbExactVal.AtMS) so stale atMS never orphans 0x79/0x7A.
		var candAtMSBuf [5]int64
		candAtMS := candAtMSBuf[:0]
		addCandAtMS := func(c int64) {
			for _, existing := range candAtMS {
				if existing == c {
					return
				}
			}
			candAtMS = append(candAtMS, c)
		}
		addCandAtMS(atMS)
		for _, storedAt := range extraAtMS {
			addCandAtMS(storedAt)
		}
		if decodedDBExact {
			addCandAtMS(dbExactVal.AtMS)
		}

		// a newer version of the item that is only in memory does not keep this
		// row.  that version writes its own order row at ingest, and a cancel can
		// drop it before then.
		var targetsBuf [5]orderDeleteTarget
		orderTargets := targetsBuf[:0]
		for _, cAtMS := range candAtMS {
			var t orderDeleteTarget
			t.atMS = cAtMS
			oBytes := EncodeOrderKey(&t.orderKey, queueID, cAtMS, itemKey)
			rawO, okO, oerr := s.index.Get(oBytes)
			if oerr != nil {
				return oerr
			}
			if !okO {
				continue
			}
			ov, derr := DecodeOrderVal(rawO)
			if derr != nil || ov.EnqueueSeq != enqueueSeq {
				continue
			}
			eBytes := EncodeEligibilityKey(&t.eligKey, cAtMS, queueID)
			rawE, okE, eerr := s.index.Get(eBytes)
			if eerr != nil {
				return eerr
			}
			if okE {
				cnt, minS, maxS, derr := DecodeEligibilityVal(rawE)
				if derr != nil {
					return derr
				}
				t.eligExists = true
				t.eligCnt = cnt
				t.eligMinSeq = minS
				t.eligMaxSeq = maxS
			}
			orderTargets = append(orderTargets, t)
		}

		if !existedInDB && len(orderTargets) == 0 {
			// Neither 0x7B nor matching 0x79 exists in Pebble (for example a pure
			// in-memory/overlay item already removed in Step 1); skip no-op Pebble
			// write and avoid spuriously pinning WALReclaimFloor.
			return nil
		}

		// Phase 2b: Compute manifest snapshot, register in-flight ack delta,
		// build exclusions, and dirtyApplyMinWALSeq under metaMu WITHOUT
		// mutating live s.manifests, DB counts, or backlog before Apply commits.
		var (
			writeManifest bool
			newMan        SegmentManifest
		)
		s.metaMu.Lock()
		if s.inFlightIngestedGen[ek] > delGen {
			// A newer concurrent re-put of this exactKey has already ingested into Pebble.
			// Do not delete the newer entry from Pebble or decrement its counters.
			skippedByReput = true
			s.metaMu.Unlock()
			return nil
		}
		var delAckSegs map[uint64]ackSegment
		if targetSegID != 0 {
			commitSegID = targetSegID
			commitEncLen = targetEncLen
			_, relocatingSrc := s.relocApplyingSrc[targetSegID]
			_, provingDead := s.provingDeadSegs[targetSegID]
			if !relocatingSrc && !provingDead {
				d := ackSegment{count: 1, bytes: uint64(targetEncLen)}
				pending, overlap := s.pendingIndexedAckDeltaMetaLocked(targetSegID)
				if m, mok := s.manifests[targetSegID]; mok {
					newMan = applyAckDeltaToManifest(m, mergeAckSegment(pending, d))
					if overlap {
						s.dirtyManifests[targetSegID] = struct{}{}
					}
					delAckSegs = map[uint64]ackSegment{targetSegID: d}
					writeManifest = true
					wroteManifest = true
					if s.buildActive {
						s.buildExcludedManifests[targetSegID] = struct{}{}
					}
				} else if pending.addCount > 0 || s.relocDestSegs[targetSegID] > 0 {
					// Brand-new dstSeg committed by a concurrent relocateSegment or
					// CommitCheckpointCut whose post-commit metaMu update has not
					// yet created s.manifests[targetSegID]. Register the decrement
					// in s.indexedAcks and mark dirty for reconciliation.
					delAckSegs = map[uint64]ackSegment{targetSegID: d}
					s.dirtyManifests[targetSegID] = struct{}{}
				}
			}
		} else if targetEncLen > 0 {
			commitEncLen = targetEncLen
		}
		var delAckElig map[eligKey]uint32
		if len(orderTargets) > 0 {
			delAckElig = make(map[eligKey]uint32, len(orderTargets))
			for i := range orderTargets {
				delAckElig[eligKey{atMS: orderTargets[i].atMS, queueID: queueID}]++
			}
		}
		if len(delAckSegs) > 0 || len(delAckElig) > 0 {
			if s.indexedAcks == nil {
				s.indexedAcks = make(map[*indexedAck]struct{})
			}
			delAck.segments = delAckSegs
			delAck.elig = delAckElig
			s.indexedAcks[delAck] = struct{}{}
			registeredDelAck = true
		}
		if s.buildActive {
			for _, cAtMS := range candAtMS {
				s.buildModifiedElig[eligKey{atMS: cAtMS, queueID: queueID}] = struct{}{}
			}
		}
		s.recordDirtyApplyMetaLocked(pinWAL)
		s.recordExactDeleteApplyMetaLocked()
		s.metaMu.Unlock()

		// Phase 2c: Stage atomic Pebble batch mutations.
		for i := range orderTargets {
			if err := w.Delete(orderTargets[i].orderKey[:]); err != nil {
				return err
			}
			deletedOrderAtMS = append(deletedOrderAtMS, orderTargets[i].atMS)
		}
		if existedInDB {
			if err := w.Delete(exactBytes); err != nil {
				return err
			}
			if err := deleteGroupRow(w, dbExactVal.GroupID, queueID, itemKey, enqueueSeq); err != nil {
				return err
			}
		}
		deletedExactInDB = existedInDB
		for i := range orderTargets {
			t := &orderTargets[i]
			if !t.eligExists {
				continue
			}
			if t.eligCnt <= 1 {
				if err := w.Delete(t.eligKey[:]); err != nil {
					return err
				}
			} else {
				var eVal [EligibilityValLen]byte
				evBytes := EncodeEligibilityVal(&eVal, t.eligCnt-1, t.eligMinSeq, t.eligMaxSeq)
				if err := w.Set(t.eligKey[:], evBytes); err != nil {
					return err
				}
				schedBytes += uint64(len(t.eligKey) + len(evBytes))
			}
		}
		if writeManifest {
			var mKey [SegmentManifestKeyL]byte
			var mVal [SegmentManifestValL]byte
			mk := EncodeSegmentManifestKey(&mKey, commitSegID)
			mv := EncodeSegmentManifestVal(&mVal, newMan)
			if err := w.Set(mk, mv); err != nil {
				return err
			}
			metaBytes += uint64(len(mk) + len(mv))
		}
		return nil
	}); err != nil {
		return err
	}
	if !skippedByReput && (registeredDelAck || commitSegID != 0 || deletedExactInDB || commitEncLen > 0 || len(deletedOrderAtMS) > 0) {
		s.metaMu.Lock()
		if registeredDelAck {
			delAck.committed = true
			delete(s.indexedAcks, delAck)
			registeredDelAck = false
		}
		if commitSegID != 0 {
			d := ackSegment{count: 1, bytes: uint64(commitEncLen)}
			s.applyPostCommitManifestDecMetaLocked(commitSegID, d)
			if !wroteManifest {
				if _, exists := s.manifests[commitSegID]; exists {
					s.dirtyManifests[commitSegID] = struct{}{}
				}
			}
		}
		if deletedExactInDB {
			s.decDBCountsMetaLocked(queueID)
		}
		if commitEncLen > 0 {
			s.decBacklogMetaLocked(queueID, commitEncLen)
		}
		if len(deletedOrderAtMS) > 0 && !s.closed && !s.buildActive && s.scanHeadGen == preScanGen {
			for _, delAtMS := range deletedOrderAtMS {
				if floor, ok := s.scanHeadFloor[queueID]; ok && floor.atMS == delAtMS && floor.itemKey == itemKey {
					if next, okNext := nextOrderFloor(delAtMS, itemKey); okNext {
						s.scanHeadFloor[queueID] = next
					}
				}
			}
		}
		s.metaMu.Unlock()
	}
	if deletedExactInDB || removedEncLen > 0 {
		s.bloomDeletes.Add(1)
	}
	if schedBytes > 0 {
		s.statsSchedIndexBytes.Add(schedBytes)
	}
	if metaBytes > 0 {
		s.statsMetaIndexBytes.Add(metaBytes)
	}
	return nil
}

// DeleteExactItemsUpToSeq deletes all cold items matching (queueID, itemKey) with
// EnqueueSeq <= maxEnqueueSeq (ignoring cancel watermarks) from buffered/pending/flushing
// and Pebble, including their 0x79 order and 0x7A eligibility rows.
func (s *Store) DeleteExactItemsUpToSeq(ctx context.Context, queueID uint64, itemKey queue.ItemKey, maxEnqueueSeq uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	type purgeTarget struct {
		enqueueSeq uint64
		atMS       int64
	}
	var targets []purgeTarget
	var seen map[uint64]struct{}
	addTarget := func(enqSeq uint64, atMS int64) {
		if enqSeq > maxEnqueueSeq {
			return
		}
		if len(targets) == 0 {
			targets = append(targets, purgeTarget{enqueueSeq: enqSeq, atMS: atMS})
			return
		}
		if seen == nil {
			if targets[0].enqueueSeq == enqSeq {
				return
			}
			seen = map[uint64]struct{}{targets[0].enqueueSeq: {}}
		}
		if _, dup := seen[enqSeq]; dup {
			return
		}
		seen[enqSeq] = struct{}{}
		targets = append(targets, purgeTarget{enqueueSeq: enqSeq, atMS: atMS})
	}

	// Step 1: Collect matching in-memory items without filtering by cancel watermarks.
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	if s.bufferedCountByItem[bufferedItemKey{queueID, itemKey}] > 0 {
		for ek, it := range s.bufferedItems {
			if ek.queueID == queueID && ek.itemKey == itemKey && ek.enqueueSeq <= maxEnqueueSeq {
				addTarget(ek.enqueueSeq, it.AtMS)
			}
		}
	}
	if s.pendingCountByQueue[queueID] > 0 {
		for ek, it := range s.pendingExact {
			if ek.queueID == queueID && ek.itemKey == itemKey && ek.enqueueSeq <= maxEnqueueSeq {
				addTarget(ek.enqueueSeq, it.AtMS)
			}
		}
	}
	if s.flushingCountByQueue[queueID] > 0 {
		for ek, it := range s.flushingExact {
			if ek.queueID == queueID && ek.itemKey == itemKey && ek.enqueueSeq <= maxEnqueueSeq {
				addTarget(ek.enqueueSeq, it.AtMS)
			}
		}
	}
	if s.singleCutEnabled {
		if s.activeCut != nil && s.activeCut.rewriteCountByQ[queueID] > 0 {
			for ek, it := range s.activeCut.rewrites {
				if ek.queueID == queueID && ek.itemKey == itemKey && ek.enqueueSeq <= maxEnqueueSeq {
					addTarget(ek.enqueueSeq, it.AtMS)
				}
			}
		}
		if s.inFlightCut != nil && s.inFlightCut.rewriteCountByQ[queueID] > 0 {
			for ek, it := range s.inFlightCut.rewrites {
				if ek.queueID == queueID && ek.itemKey == itemKey && ek.enqueueSeq <= maxEnqueueSeq {
					addTarget(ek.enqueueSeq, it.AtMS)
				}
			}
		}
	}
	s.metaMu.Unlock()

	// Step 2: Scan Pebble 0x7B prefix off metaMu (do not short-circuit on
	// coldItemBloom because reopen/RebuildBloom omits lazily-canceled rows).
	low, up := exactItemPrefixBounds(itemKey)
	it, err := s.index.NewIter(low, up)
	if err != nil {
		return err
	}
	for ok := it.First(); ok; ok = it.Next() {
		ik, enqSeq, derr := DecodeExactItemKey(it.LogicalKey())
		if derr != nil {
			_ = it.Close()
			return derr
		}
		if ik != itemKey {
			continue
		}
		if enqSeq > maxEnqueueSeq {
			break
		}
		ev, verr := DecodeExactItemVal(it.Value())
		if verr != nil {
			_ = it.Close()
			return verr
		}
		if ev.QueueID != queueID {
			continue
		}
		addTarget(enqSeq, ev.AtMS)
	}
	ierr := it.Error()
	cerr := it.Close()
	if ierr != nil {
		return ierr
	}
	if cerr != nil {
		return cerr
	}

	if len(targets) > 1 {
		slices.SortFunc(targets, func(a, b purgeTarget) int {
			if a.enqueueSeq < b.enqueueSeq {
				return -1
			}
			if a.enqueueSeq > b.enqueueSeq {
				return 1
			}
			return 0
		})
	}
	for _, t := range targets {
		if err := s.DeleteItemWithWALSeq(ctx, queueID, t.atMS, itemKey, t.enqueueSeq, 0); err != nil {
			return err
		}
	}
	return nil
}

// CancelGroup cancels all non-finalize cold items matching the exact 16-byte
// groupID with EnqueueSeq <= maxCancelSeq across all queues in the partition.
//
// In Single-Cut mode (queue/v2 production), CancelGroup performs ZERO Pebble
// reads/writes and ZERO coldlog reads during WAL Apply — recording exact
// groupID in activeCut.groupCancels so CommitCheckpointCut sweeps [0x78|groupID]
// atomically without writing any persistent 0x7C|0x02 lazy tombstone.
// In legacy non-Single-Cut mode, CancelGroup sweeps [0x78|groupID] directly.
func (s *Store) CancelGroup(ctx context.Context, _ uint64, groupID [16]byte, maxCancelSeq uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if groupID == ([16]byte{}) || maxCancelSeq == 0 {
		return nil
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	if s.singleCutEnabled {
		if maxCancelSeq <= s.effectiveGroupCancelSeqMetaLocked(groupID) {
			s.metaMu.Unlock()
			return nil
		}
		if s.activeCut == nil {
			s.activeCut = newSingleCutLayer()
		}
		s.activeCut.addGroupCancel(groupID, maxCancelSeq)
		s.overlayGroupCancelCount.Store(int64(s.overlayGroupCancelCountMetaLocked()))
		for _, dropped := range s.activeCut.pruneRewritesForGroupCancel(groupID, maxCancelSeq) {
			s.dropCopyMetaLocked(dropped)
		}
		s.metaMu.Unlock()
		return nil
	}
	preAppliedWAL := s.storeMeta.AppliedWALSeq
	s.metaMu.Unlock()

	pinWAL := minNonZeroU64(maxCancelSeq, preAppliedWAL)
	return s.sweepGroupDirect(ctx, groupID, maxCancelSeq, pinWAL)
}

// BulkCancelWindow records a per-queue time-window BulkCancel matching
// non-finalize cold items with non-zero GroupID whose 48-bit ULID creation
// timestamp falls in [startMS, endMS] and EnqueueSeq <= maxCancelSeq.
// In Single-Cut mode, records in activeCut with zero Pebble I/O; CommitCheckpointCut
// persists 0x7C|0x05 and RunMaintenanceGC sweeps matching rows with zero
// coldlog payload reads (C6).
func (s *Store) BulkCancelWindow(ctx context.Context, queueID uint64, startMS, endMS int64, maxCancelSeq uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if queueID == 0 || maxCancelSeq == 0 {
		return nil
	}
	if startMS <= 0 && endMS == math.MaxInt64 {
		return s.BulkCancel(ctx, queueID, maxCancelSeq)
	}

	rule := WindowedBulkCancel{
		QueueID:   queueID,
		StartMS:   startMS,
		EndMS:     endMS,
		CancelSeq: maxCancelSeq,
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	if s.singleCutEnabled {
		if s.activeCut == nil {
			s.activeCut = newSingleCutLayer()
		}
		if s.activeCut.addWindowedBulkCancel(rule) {
			s.refreshWindowedBulkCancelCountMetaLocked()
		}
		for _, dropped := range s.activeCut.pruneRewritesForWindowedBulkCancel(rule) {
			s.dropCopyMetaLocked(dropped)
		}
		s.metaMu.Unlock()
		return nil
	}
	preAppliedWAL := s.storeMeta.AppliedWALSeq
	s.metaMu.Unlock()

	pinWAL := minNonZeroU64(maxCancelSeq, preAppliedWAL)
	var kBuf [WindowedBulkCancelKeyLen]byte
	var vBuf [WindowedBulkCancelValLen]byte
	k := EncodeWindowedBulkCancelKey(&kBuf, queueID, maxCancelSeq)
	v := EncodeWindowedBulkCancelVal(&vBuf, startMS, endMS)
	if err := s.applyIndex(func(w IndexWriter) error {
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		s.recordDirtyApplyMetaLocked(pinWAL)
		s.metaMu.Unlock()
		return w.Set(k, v)
	}); err != nil {
		return err
	}

	s.metaMu.Lock()
	s.addWindowedBulkCancelMetaLocked(rule)
	s.pruneCanceledWindowedBulkMetaLocked(rule)
	s.metaMu.Unlock()
	s.statsMetaIndexBytes.Add(uint64(len(k) + len(v)))
	return nil
}

func (s *Store) addWindowedBulkCancelMetaLocked(rule WindowedBulkCancel) {
	if rule.QueueID == 0 || rule.CancelSeq == 0 {
		return
	}
	for _, ex := range s.windowedBulkCancels[rule.QueueID] {
		if ex == rule {
			return
		}
	}
	s.windowedBulkCancels[rule.QueueID] = append(s.windowedBulkCancels[rule.QueueID], rule)
	s.windowedBulkGen++
	delete(s.windowedBulkCursor, rule.QueueID)
	if rule.CancelSeq > s.maxCancelSeq {
		s.maxCancelSeq = rule.CancelSeq
	}
	if swept := s.sweptWindowedBulkSeq[rule.QueueID]; swept >= rule.CancelSeq {
		delete(s.sweptWindowedBulkSeq, rule.QueueID)
	}
	s.refreshWindowedBulkCancelCountMetaLocked()
}

func (s *Store) removeWindowedBulkCancelBySeqMetaLocked(queueID, cancelSeq uint64) {
	rules := s.windowedBulkCancels[queueID]
	if len(rules) == 0 {
		return
	}
	keep := rules[:0]
	for _, r := range rules {
		if r.CancelSeq == cancelSeq {
			continue
		}
		keep = append(keep, r)
	}
	if len(keep) == 0 {
		delete(s.windowedBulkCancels, queueID)
		delete(s.sweptWindowedBulkSeq, queueID)
		delete(s.windowedBulkCursor, queueID)
	} else {
		s.windowedBulkCancels[queueID] = keep
	}
	s.refreshWindowedBulkCancelCountMetaLocked()
}

func (s *Store) refreshWindowedBulkCancelCountMetaLocked() {
	var total int64
	for _, rules := range s.windowedBulkCancels {
		total += int64(len(rules))
	}
	if s.singleCutEnabled {
		if s.activeCut != nil {
			total += int64(s.activeCut.windowedBulkCount)
		}
		if s.inFlightCut != nil {
			total += int64(s.inFlightCut.windowedBulkCount)
		}
	}
	s.windowedBulkCancelCount.Store(total)
}

func (s *Store) matchesCommittedWindowedBulkCancelMetaLocked(queueID uint64, groupID [16]byte, enqueueSeq uint64, flags uint16) bool {
	if flags&queue.ItemFlagFinalize != 0 {
		return false
	}
	for _, w := range s.windowedBulkCancels[queueID] {
		if w.Matches(groupID, enqueueSeq, flags) {
			return true
		}
	}
	return false
}

// BulkCancel lazily records a monotonic queue-wide cancel tombstone (0x7C|0x03)
// canceling all items in queueID with EnqueueSeq <= maxCancelSeq.
func (s *Store) BulkCancel(ctx context.Context, queueID, maxCancelSeq uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if queueID == 0 || maxCancelSeq == 0 {
		return nil
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	if s.singleCutEnabled {
		if maxCancelSeq <= s.effectiveBulkCancelSeqMetaLocked(queueID) {
			s.metaMu.Unlock()
			return nil
		}
		if s.activeCut == nil {
			s.activeCut = newSingleCutLayer()
		}
		s.activeCut.addBulkCancel(queueID, maxCancelSeq)
		for _, dropped := range s.activeCut.pruneRewritesForBulkCancel(queueID, maxCancelSeq) {
			s.dropCopyMetaLocked(dropped)
		}
		s.metaMu.Unlock()
		return nil
	}
	if maxCancelSeq <= s.bulkCancels[queueID] {
		s.metaMu.Unlock()
		return nil
	}
	preAppliedWAL := s.storeMeta.AppliedWALSeq
	s.metaMu.Unlock()

	pinWAL := minNonZeroU64(maxCancelSeq, preAppliedWAL)
	var kBuf [BulkCancelKeyLen]byte
	var vBuf [CancelValLen]byte
	k := EncodeBulkCancelKey(&kBuf, queueID)
	var written bool

	// Write 0x7C|0x03 inside Apply WITHOUT mutating s.bulkCancels before Apply
	// commits so a failed Apply never leaks an uncommitted cancel to Relocate,
	// RebuildBloom, or Spill. Read Pebble's current value under applyMu first so
	// a concurrent lower BulkCancel never regresses a committed higher cancel.
	if err := s.applyIndex(func(w IndexWriter) error {
		written = false
		if raw, ok, gerr := s.index.Get(k); gerr != nil {
			return gerr
		} else if ok {
			if dbSeq, derr := DecodeCancelVal(raw); derr == nil && maxCancelSeq <= dbSeq {
				return nil
			}
		}
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		if maxCancelSeq <= s.bulkCancels[queueID] {
			s.metaMu.Unlock()
			return nil
		}
		s.recordDirtyApplyMetaLocked(pinWAL)
		s.metaMu.Unlock()

		written = true
		return w.Set(k, EncodeCancelVal(&vBuf, maxCancelSeq))
	}); err != nil {
		return err
	}

	if written {
		s.metaMu.Lock()
		if maxCancelSeq > s.bulkCancels[queueID] {
			s.bulkCancels[queueID] = maxCancelSeq
		}
		if maxCancelSeq > s.maxCancelSeq {
			s.maxCancelSeq = maxCancelSeq
		}
		s.pruneCanceledBulkMetaLocked(queueID, maxCancelSeq)
		s.metaMu.Unlock()
		s.statsMetaIndexBytes.Add(uint64(len(k) + CancelValLen))
	}
	return nil
}

func minNonZeroU64(a, b uint64) uint64 {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	if a < b {
		return a
	}
	return b
}

func (s *Store) recordDirtyApplyMetaLocked(walSeq uint64) {
	s.applySeq.Add(1)
	pinSeq := walSeq
	if pinSeq == 0 {
		if s.storeMeta.AppliedWALSeq > 0 {
			pinSeq = s.storeMeta.AppliedWALSeq
		} else {
			pinSeq = 1
		}
	}
	if s.dirtyApplyMinWALSeq == 0 || pinSeq < s.dirtyApplyMinWALSeq {
		s.dirtyApplyMinWALSeq = pinSeq
	}
}

func (s *Store) recordExactDeleteApplyMetaLocked() {
	seq := s.applySeq.Load()
	for {
		prev := s.lastExactDeleteApplySeq.Load()
		if prev >= seq || s.lastExactDeleteApplySeq.CompareAndSwap(prev, seq) {
			return
		}
	}
}

func (s *Store) pruneCanceledGroupMetaLocked(groupID [16]byte, maxCancelSeq uint64) {
	if groupID == ([16]byte{}) || maxCancelSeq == 0 {
		return
	}
	if gSet := s.bufferedByGroup[groupID]; len(gSet) > 0 {
		var toRemove []exactKey
		for ek := range gSet {
			it, ok := s.bufferedItems[ek]
			if !ok {
				delete(gSet, ek)
				continue
			}
			if it.Flags&queue.ItemFlagFinalize == 0 && it.GroupID == groupID && it.EnqueueSeq <= maxCancelSeq {
				toRemove = append(toRemove, ek)
			}
		}
		for _, ek := range toRemove {
			if it, ok := s.bufferedItems[ek]; ok {
				s.removeBufferedItemMetaLocked(ek, it.AtMS)
				s.bufferedSpillCount = len(s.bufferedItems)
				s.decBacklogMetaLocked(it.QueueID, it.EncodedLen)
			}
		}
		if len(gSet) == 0 {
			delete(s.bufferedByGroup, groupID)
		}
	}

	pruneMap := func(
		exactMap map[exactKey]*ColdItem,
		byQueue map[uint64]map[orderKey]*ColdItem,
		byGroup map[[16]byte]map[exactKey]struct{},
		byItem map[queue.ItemKey]map[exactKey]struct{},
		countByQueue map[uint64]int,
		decSeg func(uint64),
		isPending bool,
		curMinWAL uint64,
	) (removedMinWAL bool) {
		unindexed := isPending || !s.ingestStartedMetaLocked()
		gSet := byGroup[groupID]
		if len(gSet) == 0 {
			return false
		}
		for ek := range gSet {
			it, ok := exactMap[ek]
			if !ok {
				delete(gSet, ek)
				continue
			}
			if it.Flags&queue.ItemFlagFinalize == 0 && it.GroupID == groupID && it.EnqueueSeq <= maxCancelSeq {
				delete(gSet, ek)
				delete(exactMap, ek)
				delByItem(byItem, it.ItemKey, ek)
				if countByQueue != nil {
					if n := countByQueue[it.QueueID] - 1; n <= 0 {
						delete(countByQueue, it.QueueID)
					} else {
						countByQueue[it.QueueID] = n
					}
				}
				okKey := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
				restoreSurvivingOrderKeyMetaLocked(exactMap, byQueue, countByQueue, okKey, it.EnqueueSeq)
				if decSeg != nil {
					decSeg(it.Ref.SegmentID)
				}
				if isPending {
					s.pendingBytes -= int64(it.EncodedLen)
					if s.pendingBytes < 0 {
						s.pendingBytes = 0
					}
				}
				if unindexed {
					s.dropCopyMetaLocked(it)
				}
				if it.WALSeq == curMinWAL {
					removedMinWAL = true
				}
			}
		}
		if len(gSet) == 0 {
			delete(byGroup, groupID)
		}
		return removedMinWAL
	}
	if pruneMap(s.pendingExact, s.pendingByQueue, s.pendingByGroup, s.pendingByItem, s.pendingCountByQueue, s.decPendingSegCountMetaLocked, true, s.pendingMinWALSeq) {
		s.recomputePendingMinWALSeqMetaLocked()
	}
	if pruneMap(s.flushingExact, s.flushingByQueue, s.flushingByGroup, s.flushingByItem, s.flushingCountByQueue, s.decFlushingSegCountMetaLocked, false, s.flushingMinWALSeq) {
		s.recomputeFlushingMinWALSeqMetaLocked()
	}
}

func (s *Store) pruneCanceledBulkMetaLocked(queueID, maxCancelSeq uint64) {
	s.pruneCanceledQueueMatchMetaLocked(queueID, func(it *ColdItem) bool {
		return it.EnqueueSeq <= maxCancelSeq
	})
}

func (s *Store) pruneCanceledWindowedBulkMetaLocked(w WindowedBulkCancel) {
	s.pruneCanceledQueueMatchMetaLocked(w.QueueID, func(it *ColdItem) bool {
		return w.Matches(it.GroupID, it.EnqueueSeq, it.Flags)
	})
}

func (s *Store) pruneCanceledQueueMatchMetaLocked(queueID uint64, match func(*ColdItem) bool) {
	if len(s.bufferedOrderDups) == 0 {
		if qMap := s.bufferedByQueue[queueID]; len(qMap) > 0 {
			var matched []ColdItem
			for _, it := range qMap {
				if match(it) {
					matched = append(matched, *it)
				}
			}
			for _, it := range matched {
				ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
				s.removeBufferedItemMetaLocked(ek, it.AtMS)
				s.bufferedSpillCount = len(s.bufferedItems)
				s.decBacklogMetaLocked(it.QueueID, it.EncodedLen)
			}
		}
	} else {
		var matched []ColdItem
		for _, it := range s.bufferedItems {
			if it.QueueID == queueID && match(it) {
				matched = append(matched, *it)
			}
		}
		for _, it := range matched {
			ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
			s.removeBufferedItemMetaLocked(ek, it.AtMS)
			s.bufferedSpillCount = len(s.bufferedItems)
			s.decBacklogMetaLocked(it.QueueID, it.EncodedLen)
		}
	}

	pruneMap := func(
		exactMap map[exactKey]*ColdItem,
		byQueue map[uint64]map[orderKey]*ColdItem,
		byGroup map[[16]byte]map[exactKey]struct{},
		byItem map[queue.ItemKey]map[exactKey]struct{},
		countByQueue map[uint64]int,
		decSeg func(uint64),
		isPending bool,
		curMinWAL uint64,
	) (removedMinWAL bool) {
		unindexed := isPending || !s.ingestStartedMetaLocked()
		decQueueCount := func(qID uint64) {
			if countByQueue == nil {
				return
			}
			if n := countByQueue[qID] - 1; n <= 0 {
				delete(countByQueue, qID)
			} else {
				countByQueue[qID] = n
			}
		}
		qMap := byQueue[queueID]
		if len(qMap) == 0 && countByQueue[queueID] == 0 {
			return false
		}
		if countByQueue[queueID] > len(qMap) {
			for ek, it := range exactMap {
				if it.QueueID == queueID && match(it) {
					delete(exactMap, ek)
					decQueueCount(it.QueueID)
					delByGroup(byGroup, it.GroupID, ek)
					delByItem(byItem, it.ItemKey, ek)
					okKey := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
					restoreSurvivingOrderKeyMetaLocked(exactMap, byQueue, countByQueue, okKey, it.EnqueueSeq)
					if decSeg != nil {
						decSeg(it.Ref.SegmentID)
					}
					if isPending {
						s.pendingBytes -= int64(it.EncodedLen)
						if s.pendingBytes < 0 {
							s.pendingBytes = 0
						}
					}
					if unindexed {
						s.dropCopyMetaLocked(it)
					}
					if it.WALSeq == curMinWAL {
						removedMinWAL = true
					}
				}
			}
			return removedMinWAL
		}
		for okKey, it := range qMap {
			if match(it) {
				ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
				delete(qMap, okKey)
				delete(exactMap, ek)
				decQueueCount(it.QueueID)
				delByGroup(byGroup, it.GroupID, ek)
				delByItem(byItem, it.ItemKey, ek)
				if decSeg != nil {
					decSeg(it.Ref.SegmentID)
				}
				if isPending {
					s.pendingBytes -= int64(it.EncodedLen)
					if s.pendingBytes < 0 {
						s.pendingBytes = 0
					}
				}
				if unindexed {
					s.dropCopyMetaLocked(it)
				}
				if it.WALSeq == curMinWAL {
					removedMinWAL = true
				}
			}
		}
		if len(qMap) == 0 {
			delete(byQueue, queueID)
		}
		return removedMinWAL
	}
	if pruneMap(s.pendingExact, s.pendingByQueue, s.pendingByGroup, s.pendingByItem, s.pendingCountByQueue, s.decPendingSegCountMetaLocked, true, s.pendingMinWALSeq) {
		s.recomputePendingMinWALSeqMetaLocked()
	}
	if pruneMap(s.flushingExact, s.flushingByQueue, s.flushingByGroup, s.flushingByItem, s.flushingCountByQueue, s.decFlushingSegCountMetaLocked, false, s.flushingMinWALSeq) {
		s.recomputeFlushingMinWALSeqMetaLocked()
	}
}

func (s *Store) isCanceledMetaLocked(queueID uint64, groupID [16]byte, enqueueSeq uint64, flags uint16) bool {
	if bulkSeq, ok := s.bulkCancels[queueID]; ok && enqueueSeq <= bulkSeq {
		return true
	}
	if flags&queue.ItemFlagFinalize != 0 {
		return false
	}
	if s.matchesCommittedWindowedBulkCancelMetaLocked(queueID, groupID, enqueueSeq, flags) {
		return true
	}
	if len(s.groupCancels) > 0 && groupID != ([16]byte{}) {
		if grpSeq, ok := s.groupCancels[GroupIDHash64(groupID)]; ok && enqueueSeq <= grpSeq {
			return true
		}
	}
	return false
}

func (s *Store) recomputePendingMinWALSeqMetaLocked() {
	var minSeq uint64
	for _, it := range s.pendingExact {
		if it.WALSeq > 0 && (minSeq == 0 || it.WALSeq < minSeq) {
			minSeq = it.WALSeq
		}
	}
	s.pendingMinWALSeq = minSeq
}

func (s *Store) recomputeFlushingMinWALSeqMetaLocked() {
	var minSeq uint64
	for _, it := range s.flushingExact {
		if it.WALSeq > 0 && (minSeq == 0 || it.WALSeq < minSeq) {
			minSeq = it.WALSeq
		}
	}
	s.flushingMinWALSeq = minSeq
}

// HasItemAny performs a lock-free partition-wide coldItemBloom probe over itemKey.
// A false result guarantees itemKey does not exist in ANY queue in the cold store.
func (s *Store) HasItemAny(itemKey queue.ItemKey) bool {
	if s.bloom.Load().MayContain(itemKey) {
		s.statsBloomHits.Add(1)
		return true
	}
	s.statsBloomNegatives.Add(1)
	return false
}

// HasItem performs a lock-free partition-wide coldItemBloom probe over itemKey.
// A false result guarantees the item does not exist in the cold store.
func (s *Store) HasItem(_ uint64, itemKey queue.ItemKey) bool {
	return s.HasItemAny(itemKey)
}

// LookupExactItem looks up an exact cold item by (queueID, itemKey, enqueueSeq),
// short-circuiting negative lookups via the lock-free coldItemBloom and merging
// pendingDelta, flushingDelta, lazy tombstones, and Pebble cleanly.
func (s *Store) LookupExactItem(ctx context.Context, queueID uint64, itemKey queue.ItemKey, enqueueSeq uint64) (ColdItem, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return ColdItem{}, false, err
		}
	}
	if !s.HasItemAny(itemKey) {
		return ColdItem{}, false, nil
	}

	ek := exactKey{queueID: queueID, itemKey: itemKey, enqueueSeq: enqueueSeq}
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ColdItem{}, false, ErrClosed
	}
	_, isBuffered := s.bufferedItems[ek]
	s.metaMu.Unlock()
	if isBuffered {
		if err := s.flushSpillBuffersForQueue(ctx, queueID); err != nil {
			return ColdItem{}, false, err
		}
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ColdItem{}, false, ErrClosed
	}
	if s.isInFlightDeletedMetaLocked(ek) {
		s.metaMu.Unlock()
		return ColdItem{}, false, nil
	}
	if bulkSeq := s.effectiveBulkCancelSeqMetaLocked(queueID); bulkSeq > 0 && enqueueSeq <= bulkSeq {
		s.metaMu.Unlock()
		return ColdItem{}, false, nil
	}
	if s.singleCutEnabled {
		if s.activeCut != nil {
			if it, ok := s.activeCut.rewrites[ek]; ok {
				cp := *it
				canceled := s.isEffectiveCanceledMetaLocked(cp.QueueID, cp.GroupID, cp.EnqueueSeq, cp.Flags)
				s.metaMu.Unlock()
				if canceled {
					return ColdItem{}, false, nil
				}
				return cp, true, nil
			}
			if _, del := s.activeCut.deletes[ek]; del {
				s.metaMu.Unlock()
				return ColdItem{}, false, nil
			}
		}
		if s.inFlightCut != nil {
			if it, ok := s.inFlightCut.rewrites[ek]; ok {
				cp := *it
				canceled := s.isEffectiveCanceledMetaLocked(cp.QueueID, cp.GroupID, cp.EnqueueSeq, cp.Flags)
				s.metaMu.Unlock()
				if canceled {
					return ColdItem{}, false, nil
				}
				return cp, true, nil
			}
			if _, del := s.inFlightCut.deletes[ek]; del {
				s.metaMu.Unlock()
				return ColdItem{}, false, nil
			}
		}
	}
	if it, ok := s.pendingExact[ek]; ok {
		cp := *it
		canceled := s.isEffectiveCanceledMetaLocked(cp.QueueID, cp.GroupID, cp.EnqueueSeq, cp.Flags)
		s.metaMu.Unlock()
		if canceled {
			return ColdItem{}, false, nil
		}
		return cp, true, nil
	}
	if it, ok := s.flushingExact[ek]; ok {
		cp := *it
		canceled := s.isEffectiveCanceledMetaLocked(cp.QueueID, cp.GroupID, cp.EnqueueSeq, cp.Flags)
		s.metaMu.Unlock()
		if canceled {
			return ColdItem{}, false, nil
		}
		return cp, true, nil
	}
	s.metaMu.Unlock()

	var xKeyBuf [ExactItemKeyLen]byte
	raw, ok, err := s.index.Get(EncodeExactItemKey(&xKeyBuf, itemKey, enqueueSeq))
	if err != nil || !ok {
		return ColdItem{}, false, err
	}
	ev, err := DecodeExactItemVal(raw)
	if err != nil {
		return ColdItem{}, false, err
	}
	if ev.QueueID != queueID {
		return ColdItem{}, false, nil
	}

	s.metaMu.Lock()
	canceled := s.isEffectiveCanceledMetaLocked(queueID, ev.GroupID, enqueueSeq, ev.Flags)
	inFlightDel := s.isInFlightDeletedMetaLocked(ek)
	masked := s.isBaseItemMaskedMetaLocked(ek)
	var rwItem ColdItem
	var hasRW bool
	if masked && !inFlightDel {
		rwItem, hasRW = s.lookupOverlayRewriteMetaLocked(ek, true)
	}
	s.metaMu.Unlock()
	if inFlightDel {
		return ColdItem{}, false, nil
	}
	if masked {
		if hasRW {
			return rwItem, true, nil
		}
		return ColdItem{}, false, nil
	}
	if canceled {
		return ColdItem{}, false, nil
	}

	return ColdItem{
		QueueID:    queueID,
		AtMS:       ev.AtMS,
		ItemKey:    itemKey,
		EnqueueSeq: enqueueSeq,
		Attempt:    ev.Attempt,
		Flags:      ev.Flags,
		EncodedLen: ev.EncodedLen,
		GroupID:    ev.GroupID,
		Ref:        ev.Ref,
	}, true, nil
}

// LookupExactItemUnfiltered returns the exact cold item for (queueID, itemKey, enqueueSeq)
// from buffered/pending/flushing/Pebble WITHOUT filtering by group/bulk cancel watermarks.
func (s *Store) LookupExactItemUnfiltered(ctx context.Context, queueID uint64, itemKey queue.ItemKey, enqueueSeq uint64) (ColdItem, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return ColdItem{}, false, err
		}
	}

	ek := exactKey{queueID: queueID, itemKey: itemKey, enqueueSeq: enqueueSeq}
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ColdItem{}, false, ErrClosed
	}
	if s.isInFlightDeletedMetaLocked(ek) {
		s.metaMu.Unlock()
		return ColdItem{}, false, nil
	}
	if s.singleCutEnabled {
		if s.activeCut != nil {
			if it, ok := s.activeCut.rewrites[ek]; ok {
				cp := *it
				s.metaMu.Unlock()
				return cp, true, nil
			}
			if _, del := s.activeCut.deletes[ek]; del {
				s.metaMu.Unlock()
				return ColdItem{}, false, nil
			}
		}
		if s.inFlightCut != nil {
			if it, ok := s.inFlightCut.rewrites[ek]; ok {
				cp := *it
				s.metaMu.Unlock()
				return cp, true, nil
			}
			if _, del := s.inFlightCut.deletes[ek]; del {
				s.metaMu.Unlock()
				return ColdItem{}, false, nil
			}
		}
	}
	if it, ok := s.bufferedItems[ek]; ok {
		cp := *it
		s.metaMu.Unlock()
		return cp, true, nil
	}
	if it, ok := s.pendingExact[ek]; ok {
		cp := *it
		s.metaMu.Unlock()
		return cp, true, nil
	}
	if it, ok := s.flushingExact[ek]; ok {
		cp := *it
		s.metaMu.Unlock()
		return cp, true, nil
	}
	s.metaMu.Unlock()

	// Do not short-circuit on coldItemBloom because reopen/RebuildBloom omits
	// lazily-canceled 0x7B rows that remain physically present in Pebble.
	var xKeyBuf [ExactItemKeyLen]byte
	raw, ok, err := s.index.Get(EncodeExactItemKey(&xKeyBuf, itemKey, enqueueSeq))
	if err != nil || !ok {
		return ColdItem{}, false, err
	}
	ev, err := DecodeExactItemVal(raw)
	if err != nil {
		return ColdItem{}, false, err
	}
	if ev.QueueID != queueID {
		return ColdItem{}, false, nil
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ColdItem{}, false, ErrClosed
	}
	inFlightDel := s.isInFlightDeletedMetaLocked(ek)
	masked := s.isBaseItemMaskedMetaLocked(ek)
	var rwItem ColdItem
	var hasRW bool
	if masked && !inFlightDel {
		rwItem, hasRW = s.lookupOverlayRewriteMetaLocked(ek, false)
	}
	s.metaMu.Unlock()
	if inFlightDel {
		return ColdItem{}, false, nil
	}
	if masked {
		if hasRW {
			return rwItem, true, nil
		}
		return ColdItem{}, false, nil
	}

	return ColdItem{
		QueueID:    queueID,
		AtMS:       ev.AtMS,
		ItemKey:    itemKey,
		EnqueueSeq: enqueueSeq,
		Attempt:    ev.Attempt,
		Flags:      ev.Flags,
		EncodedLen: ev.EncodedLen,
		GroupID:    ev.GroupID,
		Ref:        ev.Ref,
	}, true, nil
}

// ResolveExactItem resolves the replica-local coldlog PayloadRef for primary
// lazy resolution (never called on follower lease replay).
func (s *Store) ResolveExactItem(ctx context.Context, queueID uint64, itemKey queue.ItemKey, enqueueSeq uint64) (coldlog.PayloadRef, bool, error) {
	item, ok, err := s.LookupExactItem(ctx, queueID, itemKey, enqueueSeq)
	if err != nil || !ok {
		return coldlog.PayloadRef{}, false, err
	}
	return item.Ref, true, nil
}

// LookupExactByItemKey locates the latest live cold item matching itemKey
// across ALL queues in the partition in O(1): one lock-free partition-wide
// coldItemBloom probe, O(1) in-memory maps, and a single Pebble prefix seek on
// [0x7B | ItemKey(16B)]. Closes A5 (cross-pointer duplicate detection) and C10
// (O(1) by-ID item lookup).
func (s *Store) LookupExactByItemKey(ctx context.Context, itemKey queue.ItemKey) (ColdItem, bool, error) {
	return s.lookupByItemKeyFiltered(ctx, 0, itemKey)
}

// LookupByItemKey locates the latest live cold item matching (queueID, itemKey)
// across pendingDelta, flushingDelta, Single-Cut overlays, and the partition-wide
// 0x7B index in Pebble, short-circuiting negatives via coldItemBloom.
func (s *Store) LookupByItemKey(ctx context.Context, queueID uint64, itemKey queue.ItemKey) (ColdItem, bool, error) {
	return s.lookupByItemKeyFiltered(ctx, queueID, itemKey)
}

func (s *Store) lookupByItemKeyFiltered(ctx context.Context, queueID uint64, itemKey queue.ItemKey) (ColdItem, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return ColdItem{}, false, err
		}
	}
	if !s.HasItemAny(itemKey) {
		return ColdItem{}, false, nil
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ColdItem{}, false, ErrClosed
	}
	var flushQIDs []uint64
	if queueID != 0 {
		if s.bufferedCountByItem[bufferedItemKey{queueID, itemKey}] > 0 {
			flushQIDs = []uint64{queueID}
		}
	} else if ekSet := s.bufferedByItem[itemKey]; len(ekSet) > 0 {
		seenQ := make(map[uint64]struct{}, len(ekSet))
		for ek := range ekSet {
			if _, dup := seenQ[ek.queueID]; !dup {
				seenQ[ek.queueID] = struct{}{}
				flushQIDs = append(flushQIDs, ek.queueID)
			}
		}
	}
	s.metaMu.Unlock()
	for _, fq := range flushQIDs {
		if err := s.flushSpillBuffersForQueue(ctx, fq); err != nil {
			return ColdItem{}, false, err
		}
	}

	low, up := exactItemPrefixBounds(itemKey)
	for {
		e1, err := s.waitEpochQuiet(ctx)
		if err != nil {
			return ColdItem{}, false, err
		}

		// Open Pebble iterator first, then snapshot in-memory overlays + epochs
		// so a concurrent FlushPendingSST or CommitCheckpointCut cannot tear the view.
		it, err := s.index.NewIter(low, up)
		if err != nil {
			return ColdItem{}, false, err
		}

		var (
			best    ColdItem
			hasBest bool
		)
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			_ = it.Close()
			return ColdItem{}, false, ErrClosed
		}
		e2 := s.ingestEpoch.Load()
		f2 := s.flushEpoch.Load()
		consistent := (e2 == f2 && e1 == e2)
		if consistent {
			considerByItem := func(byItem map[queue.ItemKey]map[exactKey]struct{}, items map[exactKey]*ColdItem, layer int) {
				ekSet := byItem[itemKey]
				if len(ekSet) == 0 {
					return
				}
				for ek := range ekSet {
					if queueID != 0 && ek.queueID != queueID {
						continue
					}
					item := items[ek]
					if item == nil {
						continue
					}
					if s.isInFlightDeletedMetaLocked(ek) {
						continue
					}
					if s.isEffectiveCanceledMetaLocked(item.QueueID, item.GroupID, item.EnqueueSeq, item.Flags) {
						continue
					}
					if layer == 0 && s.isBaseItemMaskedMetaLocked(ek) {
						continue
					}
					if layer == 1 && s.isInFlightItemMaskedMetaLocked(ek) {
						continue
					}
					if !hasBest || item.EnqueueSeq > best.EnqueueSeq {
						best = *item
						hasBest = true
					}
				}
			}
			considerByItem(s.pendingByItem, s.pendingExact, 0)
			considerByItem(s.flushingByItem, s.flushingExact, 0)
			if s.singleCutEnabled {
				if s.inFlightCut != nil {
					considerByItem(s.inFlightCut.rewriteByItem, s.inFlightCut.rewrites, 1)
				}
				if s.activeCut != nil {
					considerByItem(s.activeCut.rewriteByItem, s.activeCut.rewrites, 2)
				}
			}
		}
		s.metaMu.Unlock()
		if !consistent {
			_ = it.Close()
			continue
		}

		retry := false
		for ok := it.First(); ok; ok = it.Next() {
			ik, enqSeq, derr := DecodeExactItemKey(it.LogicalKey())
			if derr != nil {
				_ = it.Close()
				return ColdItem{}, false, derr
			}
			if ik != itemKey {
				continue
			}
			ev, verr := DecodeExactItemVal(it.Value())
			if verr != nil {
				_ = it.Close()
				return ColdItem{}, false, verr
			}
			if queueID != 0 && ev.QueueID != queueID {
				continue
			}
			ek := exactKey{queueID: ev.QueueID, itemKey: ik, enqueueSeq: enqSeq}
			s.metaMu.Lock()
			if s.ingestEpoch.Load() != e1 || s.flushEpoch.Load() != e1 {
				s.metaMu.Unlock()
				retry = true
				break
			}
			canceled := s.isEffectiveCanceledMetaLocked(ev.QueueID, ev.GroupID, enqSeq, ev.Flags)
			inFlightDel := s.isInFlightDeletedMetaLocked(ek)
			masked := s.isBaseItemMaskedMetaLocked(ek)
			var rwItem ColdItem
			var hasRW bool
			if masked && !inFlightDel {
				rwItem, hasRW = s.lookupOverlayRewriteMetaLocked(ek, true)
			}
			s.metaMu.Unlock()
			if inFlightDel {
				continue
			}
			if masked {
				if hasRW && (queueID == 0 || rwItem.QueueID == queueID) && (!hasBest || rwItem.EnqueueSeq > best.EnqueueSeq) {
					best = rwItem
					hasBest = true
				}
				continue
			}
			if canceled {
				continue
			}
			if !hasBest || enqSeq > best.EnqueueSeq {
				best = ColdItem{
					QueueID:    ev.QueueID,
					AtMS:       ev.AtMS,
					ItemKey:    ik,
					EnqueueSeq: enqSeq,
					Attempt:    ev.Attempt,
					Flags:      ev.Flags,
					EncodedLen: ev.EncodedLen,
					GroupID:    ev.GroupID,
					Ref:        ev.Ref,
				}
				hasBest = true
			}
		}
		if retry {
			_ = it.Close()
			continue
		}
		ierr := it.Error()
		cerr := it.Close()
		if ierr != nil {
			return ColdItem{}, false, ierr
		}
		if cerr != nil {
			return ColdItem{}, false, cerr
		}
		return best, hasBest, nil
	}
}

// ApplyMetaBatch executes fn inside IndexBackend.Apply and pins
// WALReclaimFloor at walSeq until FlushIndex flushes the Pebble memtable.
func (s *Store) ApplyMetaBatch(ctx context.Context, walSeq uint64, fn func(w IndexWriter) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.applyIndex(func(w IndexWriter) error {
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		s.recordDirtyApplyMetaLocked(walSeq)
		s.metaMu.Unlock()
		return fn(w)
	})
}

// SetBeforeRelocateApplyHook installs an optional synchronization hook invoked
// in RelocateSegment after destination segments are sealed and before Pebble
// refs are swung in Step 4. Used by split-relocation conformance tests.
func (s *Store) SetBeforeRelocateApplyHook(fn func(ctx context.Context, srcSegID uint64, dstSegIDs []uint64) error) {
	s.metaMu.Lock()
	s.beforeRelocApplyHook = fn
	s.metaMu.Unlock()
}

// ScanDueOrder returns up to limit live cold items for queueID with AtMS <= maxAtMS
// in strict ascending (AtMS, ItemKey) order, merging pendingDelta, flushingDelta,
// and Pebble while applying lazy tombstones and in-flight deletes consistently.
func (s *Store) ScanDueOrder(ctx context.Context, queueID uint64, maxAtMS int64, limit int) ([]ColdItem, error) {
	return s.ScanDueOrderInto(ctx, queueID, maxAtMS, limit, nil)
}

// ForEachIndexRow calls fn for each index row of queueID in due time order.  it
// reads the index only, so callers must use it before the store accepts writes.
// rows of canceled scopes are included, as they are in the eligibility counts.
func (s *Store) ForEachIndexRow(ctx context.Context, queueID uint64, fn func(ColdItem)) error {
	var (
		lowBuf [OrderKeyLen]byte
		upBuf  [17]byte
	)
	low, up := orderQueueBoundsInto(&lowBuf, &upBuf, queueID, math.MaxInt64, nil)
	it, err := s.index.NewIter(low, up)
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	n := 0
	for ok := it.First(); ok; ok = it.Next() {
		if n++; n%4096 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		_, atMS, itemKey, err := DecodeOrderKey(it.LogicalKey())
		if err != nil {
			return err
		}
		ov, err := DecodeOrderVal(it.Value())
		if err != nil {
			return err
		}
		fn(ColdItem{
			QueueID:    queueID,
			AtMS:       atMS,
			ItemKey:    itemKey,
			EnqueueSeq: ov.EnqueueSeq,
			Attempt:    ov.Attempt,
			Flags:      ov.Flags,
			EncodedLen: ov.EncodedLen,
			GroupID:    ov.GroupID,
			Ref:        ov.Ref,
		})
	}
	return it.Error()
}

// ScanDueOrderInto uses dst as scratch space for the scan result.
// callers must finish reading the result before reusing dst.
func (s *Store) ScanDueOrderInto(ctx context.Context, queueID uint64, maxAtMS int64, limit int, dst []ColdItem) ([]ColdItem, error) {
	return s.scanDueOrder(ctx, queueID, maxAtMS, limit, [16]byte{}, nil, dst)
}

// ScanDueOrderAfterInto returns up to limit live cold items for queueID with
// AtMS <= maxAtMS strictly after the cursor (afterAtMS, afterItemKey) in
// ascending (AtMS, ItemKey) order, using dst as scratch space. Unlike
// scanHeadFloor, cursor continuation is stateless and never mutates
// Store.scanHeadFloor, so concurrent inserts at earlier timestamps are never
// hidden.
func (s *Store) ScanDueOrderAfterInto(
	ctx context.Context,
	queueID uint64,
	afterAtMS int64,
	afterItemKey queue.ItemKey,
	hasCursor bool,
	maxAtMS int64,
	limit int,
	dst []ColdItem,
) ([]ColdItem, error) {
	if !hasCursor {
		return s.scanDueOrder(ctx, queueID, maxAtMS, limit, [16]byte{}, nil, dst)
	}
	startFloor, ok := nextOrderFloor(afterAtMS, afterItemKey)
	if !ok || startFloor.atMS > maxAtMS {
		return dst[:0], nil
	}
	return s.scanDueOrder(ctx, queueID, maxAtMS, limit, [16]byte{}, &startFloor, dst)
}

// ScanDueOrderGroup returns the items of ScanDueOrder that belong to the exact
// 16-byte groupID (plus items with zero GroupID when groupID != zero).
func (s *Store) ScanDueOrderGroup(ctx context.Context, queueID uint64, groupID [16]byte, limit int) ([]ColdItem, error) {
	return s.scanDueOrder(ctx, queueID, math.MaxInt64, limit, groupID, nil, nil)
}

func (s *Store) scanDueOrder(ctx context.Context, queueID uint64, maxAtMS int64, limit int, groupID [16]byte, cursorFloor *scanOrderFloor, dst []ColdItem) ([]ColdItem, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if limit <= 0 {
		return nil, nil
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return nil, ErrClosed
	}
	hasBuffered := s.bufferedCountByQueue[queueID] > 0
	s.metaMu.Unlock()
	if hasBuffered {
		if err := s.flushSpillBuffersForQueue(ctx, queueID); err != nil {
			return nil, err
		}
	}

	for {
		e1, err := s.waitEpochQuiet(ctx)
		if err != nil {
			return nil, err
		}

		// Capture ephemeral scanHeadFloor first to bound the Pebble iterator;
		// if floor already exceeds maxAtMS, snapshot memItems under the same lock
		// and return directly on the fast path without opening a Pebble iterator.
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return nil, ErrClosed
		}
		floor, hasFloor := s.scanHeadFloor[queueID]
		if hasFloor && floor.atMS > maxAtMS {
			e2 := s.ingestEpoch.Load()
			f2 := s.flushEpoch.Load()
			if e2 != f2 || e2 != e1 {
				s.metaMu.Unlock()
				continue
			}
			bulkSeq := s.effectiveBulkCancelSeqMetaLocked(queueID)
			var delSet map[exactKey]struct{}
			if len(s.inFlightDeleted) > 0 {
				for ek := range s.inFlightDeleted {
					if ek.queueID == queueID && s.isInFlightDeletedMetaLocked(ek) {
						if delSet == nil {
							delSet = make(map[exactKey]struct{})
						}
						delSet[ek] = struct{}{}
					}
				}
			}
			var memByOrder map[orderKey]ColdItem
			addMemOrder := func(it *ColdItem) {
				if it.AtMS > maxAtMS {
					return
				}
				if cursorFloor != nil && compareScanOrderFloor(it.AtMS, it.ItemKey, *cursorFloor) < 0 {
					return
				}
				if memByOrder == nil {
					memByOrder = make(map[orderKey]ColdItem)
				}
				okKey := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
				if prev, exists := memByOrder[okKey]; !exists || it.EnqueueSeq >= prev.EnqueueSeq {
					memByOrder[okKey] = *it
				}
			}
			if qMap := s.flushingByQueue[queueID]; len(qMap) > 0 {
				for _, it := range qMap {
					ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
					if !s.isBaseItemMaskedMetaLocked(ek) {
						addMemOrder(it)
					}
				}
			}
			if qMap := s.pendingByQueue[queueID]; len(qMap) > 0 {
				for _, it := range qMap {
					ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
					if !s.isBaseItemMaskedMetaLocked(ek) {
						addMemOrder(it)
					}
				}
			}
			if s.singleCutEnabled {
				if s.inFlightCut != nil {
					if qMap := s.inFlightCut.rewriteByQueue[queueID]; len(qMap) > 0 {
						for _, it := range qMap {
							ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
							if !s.isInFlightItemMaskedMetaLocked(ek) {
								addMemOrder(it)
							}
						}
					}
				}
				if s.activeCut != nil {
					if qMap := s.activeCut.rewriteByQueue[queueID]; len(qMap) > 0 {
						for _, it := range qMap {
							addMemOrder(it)
						}
					}
				}
			}
			s.metaMu.Unlock()

			var memItems []ColdItem
			if len(memByOrder) > 0 {
				memItems = make([]ColdItem, 0, len(memByOrder))
				for _, it := range memByOrder {
					if bulkSeq > 0 && it.EnqueueSeq <= bulkSeq {
						continue
					}
					if s.isEffectiveGroupOrWindowCanceled(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
						continue
					}
					if delSet != nil {
						if _, del := delSet[exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}]; del {
							continue
						}
					}
					if groupID == ([16]byte{}) || it.GroupID == ([16]byte{}) || it.GroupID == groupID {
						memItems = append(memItems, it)
					}
				}
				slices.SortFunc(memItems, compareColdItemOrder)
			}
			if len(memItems) > limit {
				return memItems[:limit], nil
			}
			return memItems, nil
		}
		s.metaMu.Unlock()

		var (
			lowBuf           [OrderKeyLen]byte
			upBuf            [17]byte
			floorPtr         *scanOrderFloor
			effFloor         scanOrderFloor
			useScanHeadFloor bool
		)
		if cursorFloor != nil {
			effFloor = *cursorFloor
			if hasFloor && compareScanOrderFloor(floor.atMS, floor.itemKey, effFloor) > 0 {
				effFloor = floor
				useScanHeadFloor = true
			}
			floorPtr = &effFloor
		} else if hasFloor {
			floorPtr = &floor
			useScanHeadFloor = true
		}
		low, up := orderQueueBoundsInto(&lowBuf, &upBuf, queueID, maxAtMS, floorPtr)
		it, err := s.index.NewIter(low, up)
		if err != nil {
			return nil, err
		}

		// Snapshot overlay, in-memory buffers, and epochs AFTER opening Pebble's
		// iterator so a concurrent FlushPendingSST or CommitCheckpointCut cannot
		// drop a rewrite or resurrect a deleted row.
		var (
			bulkSeq                 uint64
			floorGen                uint64
			wasBuildActive          bool
			delSet                  map[exactKey]struct{}
			baseMaskSnap            map[exactKey]struct{}
			checkOverlayDeletesLive bool
			memByOrder              map[orderKey]ColdItem
		)
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			_ = it.Close()
			return nil, ErrClosed
		}
		e2 := s.ingestEpoch.Load()
		f2 := s.flushEpoch.Load()
		floorOK := true
		if useScanHeadFloor {
			curFloor, ok := s.scanHeadFloor[queueID]
			if !ok || compareScanOrderFloor(curFloor.atMS, curFloor.itemKey, floor) < 0 {
				floorOK = false
			}
		}
		consistent := (e2 == f2 && e1 == e2 && floorOK)
		if consistent {
			bulkSeq = s.effectiveBulkCancelSeqMetaLocked(queueID)
			floorGen = s.scanHeadGen
			wasBuildActive = s.buildActive
			if len(s.inFlightDeleted) > 0 {
				for ek := range s.inFlightDeleted {
					if ek.queueID == queueID && s.isInFlightDeletedMetaLocked(ek) {
						if delSet == nil {
							delSet = make(map[exactKey]struct{})
						}
						delSet[ek] = struct{}{}
					}
				}
			}

			// Always snapshot ALL Single-Cut rewrites for queueID into baseMaskSnap
			// atomically with memByOrder so a concurrent rewrite added after releasing
			// metaMu can NEVER mask a Pebble row that was not yet in memByOrder.
			// Only deferred deletes (which are monotonic removals) use live probing
			// when > 64 to avoid O(N) map copies on large drains.
			if s.singleCutEnabled {
				var delCnt, rwCnt int
				if s.activeCut != nil {
					delCnt += len(s.activeCut.deletesByQueue[queueID])
					rwCnt += s.activeCut.rewriteCountByQ[queueID]
				}
				if s.inFlightCut != nil {
					delCnt += len(s.inFlightCut.deletesByQueue[queueID])
					rwCnt += s.inFlightCut.rewriteCountByQ[queueID]
				}
				snapCap := rwCnt
				if delCnt <= 64 {
					snapCap += delCnt
				} else {
					checkOverlayDeletesLive = true
				}
				if snapCap > 0 {
					baseMaskSnap = make(map[exactKey]struct{}, snapCap)
					if delCnt <= 64 {
						if s.activeCut != nil {
							for ek := range s.activeCut.deletesByQueue[queueID] {
								baseMaskSnap[ek] = struct{}{}
							}
						}
						if s.inFlightCut != nil {
							for ek := range s.inFlightCut.deletesByQueue[queueID] {
								baseMaskSnap[ek] = struct{}{}
							}
						}
					}
					addRewriteMasks := func(layer *singleCutLayer) {
						if layer == nil || layer.rewriteCountByQ[queueID] == 0 {
							return
						}
						qMap := layer.rewriteByQueue[queueID]
						if layer.rewriteCountByQ[queueID] > len(qMap) {
							for ek := range layer.rewrites {
								if ek.queueID == queueID {
									baseMaskSnap[ek] = struct{}{}
								}
							}
						} else {
							for _, item := range qMap {
								baseMaskSnap[exactKey{queueID: item.QueueID, itemKey: item.ItemKey, enqueueSeq: item.EnqueueSeq}] = struct{}{}
							}
						}
					}
					addRewriteMasks(s.activeCut)
					addRewriteMasks(s.inFlightCut)
				}
			}

			addMemOrder := func(item *ColdItem) {
				if item.AtMS > maxAtMS {
					return
				}
				if cursorFloor != nil && compareScanOrderFloor(item.AtMS, item.ItemKey, *cursorFloor) < 0 {
					return
				}
				if memByOrder == nil {
					memByOrder = make(map[orderKey]ColdItem)
				}
				okKey := orderKey{queueID: item.QueueID, atMS: item.AtMS, itemKey: item.ItemKey}
				if prev, exists := memByOrder[okKey]; !exists || item.EnqueueSeq >= prev.EnqueueSeq {
					memByOrder[okKey] = *item
				}
			}
			if qMap := s.flushingByQueue[queueID]; len(qMap) > 0 {
				for _, item := range qMap {
					ek := exactKey{queueID: item.QueueID, itemKey: item.ItemKey, enqueueSeq: item.EnqueueSeq}
					if !s.isBaseItemMaskedMetaLocked(ek) {
						addMemOrder(item)
					}
				}
			}
			if qMap := s.pendingByQueue[queueID]; len(qMap) > 0 {
				for _, item := range qMap {
					ek := exactKey{queueID: item.QueueID, itemKey: item.ItemKey, enqueueSeq: item.EnqueueSeq}
					if !s.isBaseItemMaskedMetaLocked(ek) {
						addMemOrder(item)
					}
				}
			}
			if s.singleCutEnabled {
				if s.inFlightCut != nil {
					if qMap := s.inFlightCut.rewriteByQueue[queueID]; len(qMap) > 0 {
						for _, item := range qMap {
							ek := exactKey{queueID: item.QueueID, itemKey: item.ItemKey, enqueueSeq: item.EnqueueSeq}
							if !s.isInFlightItemMaskedMetaLocked(ek) {
								addMemOrder(item)
							}
						}
					}
				}
				if s.activeCut != nil {
					if qMap := s.activeCut.rewriteByQueue[queueID]; len(qMap) > 0 {
						for _, item := range qMap {
							addMemOrder(item)
						}
					}
				}
			}
		}
		s.metaMu.Unlock()
		if !consistent {
			_ = it.Close()
			continue
		}

		isCanceled := func(item ColdItem) bool {
			if bulkSeq > 0 && item.EnqueueSeq <= bulkSeq {
				return true
			}
			return s.isEffectiveGroupOrWindowCanceled(item.QueueID, item.GroupID, item.EnqueueSeq, item.Flags)
		}
		isInFlightDeleted := func(item ColdItem) bool {
			if delSet == nil {
				return false
			}
			_, del := delSet[exactKey{queueID: item.QueueID, itemKey: item.ItemKey, enqueueSeq: item.EnqueueSeq}]
			return del
		}
		isBaseMasked := func(item ColdItem) (bool, bool) {
			ek := exactKey{queueID: item.QueueID, itemKey: item.ItemKey, enqueueSeq: item.EnqueueSeq}
			if baseMaskSnap != nil {
				if _, masked := baseMaskSnap[ek]; masked {
					return true, false
				}
			}
			if checkOverlayDeletesLive {
				s.metaMu.Lock()
				if s.ingestEpoch.Load() != e1 || s.flushEpoch.Load() != e1 {
					s.metaMu.Unlock()
					return false, true
				}
				// If a concurrent reschedule put ek into BOTH deletes and rewrites
				// after our snapshot (so memByOrder did not capture the rewrite),
				// retry cleanly rather than returning a stale pre-cut Pebble row.
				masked := false
				if s.activeCut != nil {
					if _, del := s.activeCut.deletes[ek]; del {
						if s.activeCut.rewrites[ek] != nil {
							s.metaMu.Unlock()
							return false, true
						}
						masked = true
					}
				}
				if !masked && s.inFlightCut != nil {
					if _, del := s.inFlightCut.deletes[ek]; del {
						if s.inFlightCut.rewrites[ek] != nil || (s.activeCut != nil && s.activeCut.rewrites[ek] != nil) {
							s.metaMu.Unlock()
							return false, true
						}
						masked = true
					}
				}
				s.metaMu.Unlock()
				return masked, false
			}
			return false, false
		}

		var memItems []ColdItem
		if len(memByOrder) > 0 {
			memItems = make([]ColdItem, 0, len(memByOrder))
			for _, item := range memByOrder {
				if !isCanceled(item) && !isInFlightDeleted(item) {
					memItems = append(memItems, item)
				}
			}
			slices.SortFunc(memItems, compareColdItemOrder)
		}

		var (
			out             = slices.Grow(dst[:0], min(limit, 64))
			memIdx          int
			dbValid         = it.First()
			dbItem          ColdItem
			haveDB          bool
			firstStopFloor  scanOrderFloor
			hasFirstStop    bool
			skippedCanceled int
		)

		// an item of another group still replaces an older row with the same order
		// key, so the group check runs after the merge.
		emit := func(item *ColdItem) {
			if groupID == ([16]byte{}) || item.GroupID == ([16]byte{}) || item.GroupID == groupID {
				out = append(out, *item)
			}
		}

		loadNextDB := func() error {
			haveDB = false
			for dbValid {
				qID, atMS, itemKey, derr := DecodeOrderKey(it.LogicalKey())
				if derr != nil {
					return derr
				}
				ov, verr := DecodeOrderVal(it.Value())
				if verr != nil {
					return verr
				}
				dbValid = it.Next()
				cand := ColdItem{
					QueueID:    qID,
					AtMS:       atMS,
					ItemKey:    itemKey,
					EnqueueSeq: ov.EnqueueSeq,
					Attempt:    ov.Attempt,
					Flags:      ov.Flags,
					EncodedLen: ov.EncodedLen,
					GroupID:    ov.GroupID,
					Ref:        ov.Ref,
				}
				masked, epochChanged := isBaseMasked(cand)
				if epochChanged {
					return errEpochChanged
				}
				if isCanceled(cand) || masked {
					skippedCanceled++
					continue
				}
				// Never advance scanHeadFloor past an item skipped only because of an
				// uncommitted in-flight DeleteItem that could still fail and roll back.
				if !hasFirstStop {
					firstStopFloor = scanOrderFloor{atMS: atMS, itemKey: itemKey}
					hasFirstStop = true
				}
				if isInFlightDeleted(cand) {
					continue
				}
				dbItem = cand
				haveDB = true
				return nil
			}
			return it.Error()
		}

		if err := loadNextDB(); err != nil {
			_ = it.Close()
			if errors.Is(err, errEpochChanged) {
				continue
			}
			return nil, err
		}

		retry := false
		for len(out) < limit && (memIdx < len(memItems) || haveDB) {
			switch {
			case memIdx >= len(memItems):
				emit(&dbItem)
				if err := loadNextDB(); err != nil {
					_ = it.Close()
					if errors.Is(err, errEpochChanged) {
						retry = true
						break
					}
					return nil, err
				}
			case !haveDB:
				emit(&memItems[memIdx])
				memIdx++
			default:
				cmp := compareColdItemOrder(memItems[memIdx], dbItem)
				switch {
				case cmp < 0:
					emit(&memItems[memIdx])
					memIdx++
				case cmp > 0:
					emit(&dbItem)
					if err := loadNextDB(); err != nil {
						_ = it.Close()
						if errors.Is(err, errEpochChanged) {
							retry = true
							break
						}
						return nil, err
					}
				default:
					if memItems[memIdx].EnqueueSeq >= dbItem.EnqueueSeq {
						emit(&memItems[memIdx])
					} else {
						emit(&dbItem)
					}
					memIdx++
					if err := loadNextDB(); err != nil {
						_ = it.Close()
						if errors.Is(err, errEpochChanged) {
							retry = true
							break
						}
						return nil, err
					}
				}
			}
			if retry {
				break
			}
		}
		if retry {
			continue
		}

		ierr := it.Error()
		cerr := it.Close()
		if ierr != nil {
			return nil, ierr
		}
		if cerr != nil {
			return nil, cerr
		}

		if checkOverlayDeletesLive && (s.ingestEpoch.Load() != e1 || s.flushEpoch.Load() != e1) {
			continue
		}

		// Update ephemeral scanHeadFloor if no SST ingest was active, this was
		// a head-of-queue scan (cursorFloor == nil), and no concurrent
		// insert/ingest bumped scanHeadGen while we were scanning Pebble.
		if !wasBuildActive && cursorFloor == nil {
			if hasFirstStop {
				if !hasFloor || compareScanOrderFloor(firstStopFloor.atMS, firstStopFloor.itemKey, floor) > 0 {
					s.metaMu.Lock()
					if !s.closed && !s.buildActive && s.scanHeadGen == floorGen {
						s.setScanHeadFloorMetaLocked(queueID, firstStopFloor)
					}
					s.metaMu.Unlock()
				}
			} else if maxAtMS == math.MaxInt64 {
				if skippedCanceled == 0 {
					if hasFloor {
						s.metaMu.Lock()
						if !s.closed && !s.buildActive && s.scanHeadGen == floorGen {
							delete(s.scanHeadFloor, queueID)
						}
						s.metaMu.Unlock()
					}
				} else {
					endFloor := scanOrderFloor{atMS: math.MaxInt64, itemKey: maxItemKey}
					if !hasFloor || compareScanOrderFloor(endFloor.atMS, endFloor.itemKey, floor) > 0 {
						s.metaMu.Lock()
						if !s.closed && !s.buildActive && s.scanHeadGen == floorGen {
							s.setScanHeadFloorMetaLocked(queueID, endFloor)
						}
						s.metaMu.Unlock()
					}
				}
			} else if skippedCanceled > 0 || hasFloor {
				nextFloor := scanOrderFloor{atMS: maxAtMS + 1}
				if !hasFloor || compareScanOrderFloor(nextFloor.atMS, nextFloor.itemKey, floor) > 0 {
					s.metaMu.Lock()
					if !s.closed && !s.buildActive && s.scanHeadGen == floorGen {
						s.setScanHeadFloorMetaLocked(queueID, nextFloor)
					}
					s.metaMu.Unlock()
				}
			}
		}

		return out, nil
	}
}

func (s *Store) rewindScanHeadFloorMetaLocked(queueID uint64, atMS int64, itemKey queue.ItemKey) {
	s.scanHeadGen++
	if floor, ok := s.scanHeadFloor[queueID]; ok {
		if compareScanOrderFloor(atMS, itemKey, floor) < 0 {
			s.scanHeadFloor[queueID] = scanOrderFloor{atMS: atMS, itemKey: itemKey}
		}
	}
}

func (s *Store) setScanHeadFloorMetaLocked(queueID uint64, floor scanOrderFloor) {
	if cur, exists := s.scanHeadFloor[queueID]; exists {
		if compareScanOrderFloor(floor.atMS, floor.itemKey, cur) <= 0 {
			return
		}
	} else if len(s.scanHeadFloor) >= maxScanHeadFloorEntries {
		return
	}
	s.scanHeadFloor[queueID] = floor
}

func (s *Store) pruneScanHeadFloor() {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.closed || len(s.scanHeadFloor) == 0 {
		return
	}
	if len(s.manifests) == 0 && len(s.pendingExact) == 0 && len(s.flushingExact) == 0 && s.bufferedSpillCount == 0 {
		clear(s.scanHeadFloor)
		return
	}
	for qid := range s.scanHeadFloor {
		if s.queueBacklogBytes[qid] <= 0 &&
			len(s.pendingByQueue[qid]) == 0 &&
			len(s.flushingByQueue[qid]) == 0 &&
			s.bufferedCountByQueue[qid] == 0 {
			delete(s.scanHeadFloor, qid)
		}
	}
}

var errEpochChanged = errors.New("coldstore: ingest/cut epoch changed during scan")

func (s *Store) waitEpochQuiet(ctx context.Context) (uint64, error) {
	for {
		e1 := s.ingestEpoch.Load()
		f1 := s.flushEpoch.Load()
		if e1 == f1 {
			return e1, nil
		}
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return 0, ErrClosed
		}
		if e := s.ingestEpoch.Load(); e == s.flushEpoch.Load() {
			s.metaMu.Unlock()
			return e, nil
		}
		var done chan struct{}
		if s.buildActive {
			done = s.buildDone
		} else if s.cutApplyDone != nil {
			done = s.cutApplyDone
		} else if s.cutCommitActive {
			done = s.cutCommitDone
		}
		s.metaMu.Unlock()
		if done != nil {
			if ctx != nil {
				select {
				case <-done:
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			} else {
				<-done
			}
		} else {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
			}
			runtime.Gosched()
		}
	}
}

func compareColdItemOrder(a, b ColdItem) int {
	if a.AtMS < b.AtMS {
		return -1
	}
	if a.AtMS > b.AtMS {
		return 1
	}
	return bytes.Compare(a.ItemKey[:], b.ItemKey[:])
}

// ScanDueEligibility returns up to limit eligibility entries with AtMS <= maxAtMS
// in strict ascending (AtMS, QueueID) order, merging pendingDelta, flushingDelta,
// and Pebble 0x7A entries without double-counting across concurrent SST flushes
// and filtering out bulk-canceled entries.
func (s *Store) ScanDueEligibility(ctx context.Context, maxAtMS int64, limit int) ([]EligibilityEntry, error) {
	return s.ScanDueEligibilityAfter(ctx, 0, 0, false, maxAtMS, limit)
}

// ScanDueEligibilityAfter is a paginated variant of ScanDueEligibility that
// returns entries strictly greater than (afterAtMS, afterQueueID) when hasCursor is true.
func (s *Store) ScanDueEligibilityAfter(ctx context.Context, afterAtMS int64, afterQueueID uint64, hasCursor bool, maxAtMS int64, limit int) ([]EligibilityEntry, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if limit <= 0 {
		return nil, nil
	}

	low, up := eligibilityBounds(maxAtMS)
	if hasCursor {
		var curBuf [EligibilityKeyLen]byte
		low = slices.Clone(EncodeEligibilityKey(&curBuf, afterAtMS, afterQueueID))
		// Advance cursor by 1 bit to form an exclusive lower bound.
		incremented := false
		for i := len(low) - 1; i >= 1; i-- {
			low[i]++
			if low[i] != 0 {
				incremented = true
				break
			}
		}
		if !incremented {
			return nil, nil
		}
		if bytes.Compare(low, up) >= 0 {
			return nil, nil
		}
	}

	for {
		// Seqlock check: if an SST ingest or checkpoint cut commit is mid-commit
		// (ingestEpoch != flushEpoch), wait for it to retire flushingExact /
		// inFlightCut so NewIter and metaMu observe a consistent cut.
		e1, err := s.waitEpochQuiet(ctx)
		if err != nil {
			return nil, err
		}

		// Open Pebble iterator first, then snapshot in-memory state + epochs.
		it, err := s.index.NewIter(low, up)
		if err != nil {
			return nil, err
		}

		type agg struct {
			count  uint32
			minSeq uint64
			maxSeq uint64
		}
		memByOrder := make(map[orderKey]*ColdItem)
		var bulkSnapshot map[uint64]uint64
		var hasOverlayDeletes bool

		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			_ = it.Close()
			return nil, ErrClosed
		}
		e2 := s.ingestEpoch.Load()
		f2 := s.flushEpoch.Load()
		consistent := (e2 == f2 && e1 == e2)
		if consistent {
			if len(s.bulkCancels) > 0 || (s.singleCutEnabled && ((s.activeCut != nil && len(s.activeCut.bulkCancels) > 0) || (s.inFlightCut != nil && len(s.inFlightCut.bulkCancels) > 0))) {
				bulkSnapshot = make(map[uint64]uint64, len(s.bulkCancels))
				for q, seq := range s.bulkCancels {
					bulkSnapshot[q] = seq
				}
				if s.singleCutEnabled {
					if s.inFlightCut != nil {
						for q, seq := range s.inFlightCut.bulkCancels {
							if seq > bulkSnapshot[q] {
								bulkSnapshot[q] = seq
							}
						}
					}
					if s.activeCut != nil {
						for q, seq := range s.activeCut.bulkCancels {
							if seq > bulkSnapshot[q] {
								bulkSnapshot[q] = seq
							}
						}
					}
				}
			}
			addMem := func(it *ColdItem, layer int) {
				if it.AtMS > maxAtMS {
					return
				}
				if hasCursor && (it.AtMS < afterAtMS || (it.AtMS == afterAtMS && it.QueueID <= afterQueueID)) {
					return
				}
				if s.isEffectiveCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
					return
				}
				ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
				if s.isInFlightDeletedMetaLocked(ek) {
					return
				}
				if layer == 0 && s.isBaseItemMaskedMetaLocked(ek) {
					return
				}
				if layer == 1 && s.isInFlightItemMaskedMetaLocked(ek) {
					return
				}
				okKey := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
				if prev, exists := memByOrder[okKey]; !exists || it.EnqueueSeq >= prev.EnqueueSeq {
					memByOrder[okKey] = it
				}
			}
			for _, it := range s.flushingExact {
				addMem(it, 0)
			}
			for _, it := range s.pendingExact {
				addMem(it, 0)
			}
			for _, it := range s.bufferedItems {
				addMem(it, 0)
			}
			if s.singleCutEnabled {
				if s.inFlightCut != nil {
					for _, it := range s.inFlightCut.rewrites {
						addMem(it, 1)
					}
					if len(s.inFlightCut.deletesByElig) > 0 {
						hasOverlayDeletes = true
					}
				}
				if s.activeCut != nil {
					for _, it := range s.activeCut.rewrites {
						addMem(it, 2)
					}
					if len(s.activeCut.deletesByElig) > 0 {
						hasOverlayDeletes = true
					}
				}
			}
		}
		s.metaMu.Unlock()

		if !consistent {
			_ = it.Close()
			continue
		}

		memAgg := make(map[eligKey]agg)
		for _, mItem := range memByOrder {
			k := eligKey{atMS: mItem.AtMS, queueID: mItem.QueueID}
			cur := memAgg[k]
			cur.count++
			if cur.minSeq == 0 || (mItem.EnqueueSeq > 0 && mItem.EnqueueSeq < cur.minSeq) {
				cur.minSeq = mItem.EnqueueSeq
			}
			if mItem.EnqueueSeq > cur.maxSeq {
				cur.maxSeq = mItem.EnqueueSeq
			}
			memAgg[k] = cur
		}

		memList := make([]EligibilityEntry, 0, len(memAgg))
		for k, a := range memAgg {
			memList = append(memList, EligibilityEntry{
				AtMS:          k.atMS,
				QueueID:       k.queueID,
				Count:         a.count,
				MinEnqueueSeq: a.minSeq,
				MaxEnqueueSeq: a.maxSeq,
			})
		}
		slices.SortFunc(memList, compareElig)

		var (
			out     = make([]EligibilityEntry, 0, min(limit, 64))
			memIdx  int
			dbValid = it.First()
			dbEntry EligibilityEntry
			haveDB  bool
			oKeyBuf [OrderKeyLen]byte
		)

		loadNextDB := func() error {
			haveDB = false
			for dbValid {
				atMS, qID, derr := DecodeEligibilityKey(it.LogicalKey())
				if derr != nil {
					return derr
				}
				cnt, minSeq, maxSeq, verr := DecodeEligibilityVal(it.Value())
				if verr != nil {
					return verr
				}
				dbValid = it.Next()
				if cnt == 0 {
					continue
				}
				if bulkSnapshot != nil {
					if bSeq, ok := bulkSnapshot[qID]; ok && maxSeq <= bSeq {
						continue
					}
				}
				if hasOverlayDeletes {
					if dels := s.snapshotOverlayDeletesForElig(eligKey{atMS: atMS, queueID: qID}); len(dels) > 0 {
						var sub uint32
						for _, dp := range dels {
							rawO, okO, oerr := s.index.Get(EncodeOrderKey(&oKeyBuf, dp.key.queueID, dp.key.atMS, dp.key.itemKey))
							if oerr != nil {
								return oerr
							}
							if !okO {
								continue
							}
							ov, oderr := DecodeOrderVal(rawO)
							if oderr != nil {
								return oderr
							}
							if dp.matches(ov.EnqueueSeq) {
								sub++
							}
						}
						if s.ingestEpoch.Load() != e1 || s.flushEpoch.Load() != e1 {
							return errEpochChanged
						}
						if sub >= cnt {
							continue
						}
						cnt -= sub
					} else if s.ingestEpoch.Load() != e1 || s.flushEpoch.Load() != e1 {
						return errEpochChanged
					}
				}
				dbEntry = EligibilityEntry{
					AtMS:          atMS,
					QueueID:       qID,
					Count:         cnt,
					MinEnqueueSeq: minSeq,
					MaxEnqueueSeq: maxSeq,
				}
				haveDB = true
				return nil
			}
			return it.Error()
		}

		if err := loadNextDB(); err != nil {
			_ = it.Close()
			if errors.Is(err, errEpochChanged) {
				continue
			}
			return nil, err
		}

		retry := false
		for len(out) < limit && (memIdx < len(memList) || haveDB) {
			switch {
			case memIdx >= len(memList):
				out = append(out, dbEntry)
				if err := loadNextDB(); err != nil {
					_ = it.Close()
					if errors.Is(err, errEpochChanged) {
						retry = true
						break
					}
					return nil, err
				}
			case !haveDB:
				out = append(out, memList[memIdx])
				memIdx++
			default:
				cmp := compareElig(memList[memIdx], dbEntry)
				switch {
				case cmp < 0:
					out = append(out, memList[memIdx])
					memIdx++
				case cmp > 0:
					out = append(out, dbEntry)
					if err := loadNextDB(); err != nil {
						_ = it.Close()
						if errors.Is(err, errEpochChanged) {
							retry = true
							break
						}
						return nil, err
					}
				default:
					// Merges DB and in-memory bucket counts in O(1) without per-item Pebble
					// lookups; callers doing low-memory restore must guard PutDirectCold with
					// LookupExactItemUnfiltered to avoid temporary double-counting before SST
					// ingest deduplicates 0x79/0x7A.
					merged := dbEntry
					merged.Count += memList[memIdx].Count
					if memList[memIdx].MinEnqueueSeq > 0 && (merged.MinEnqueueSeq == 0 || memList[memIdx].MinEnqueueSeq < merged.MinEnqueueSeq) {
						merged.MinEnqueueSeq = memList[memIdx].MinEnqueueSeq
					}
					if memList[memIdx].MaxEnqueueSeq > merged.MaxEnqueueSeq {
						merged.MaxEnqueueSeq = memList[memIdx].MaxEnqueueSeq
					}
					out = append(out, merged)
					memIdx++
					if err := loadNextDB(); err != nil {
						_ = it.Close()
						if errors.Is(err, errEpochChanged) {
							retry = true
							break
						}
						return nil, err
					}
				}
			}
			if retry {
				break
			}
		}
		if retry {
			continue
		}

		ierr := it.Error()
		cerr := it.Close()
		if ierr != nil {
			return nil, ierr
		}
		if cerr != nil {
			return nil, cerr
		}
		return out, nil
	}
}

func compareElig(a, b EligibilityEntry) int {
	if a.AtMS < b.AtMS {
		return -1
	}
	if a.AtMS > b.AtMS {
		return 1
	}
	if a.QueueID < b.QueueID {
		return -1
	}
	if a.QueueID > b.QueueID {
		return 1
	}
	return 0
}

// WALReclaimFloor returns the minimum non-zero WALSeq across coldlog unsealed
// segments, buffered SpillPool chunks, pendingDelta, in-flight SST builds, and
// unflushed Pebble Apply mutations. Returns 0 only when every entry is durable
// in both coldlog and Pebble.
func (s *Store) WALReclaimFloor() uint64 {
	var floor uint64
	consider := func(seq uint64) {
		if seq > 0 && (floor == 0 || seq < floor) {
			floor = seq
		}
	}
	consider(s.minSpillWALSeq.Load())
	s.metaMu.Lock()
	consider(s.pendingMinWALSeq)
	consider(s.flushingMinWALSeq)
	for _, seq := range s.pendingSSTMetaWALPins {
		consider(seq)
	}
	consider(s.dirtyApplyMinWALSeq)
	consider(s.flushingDirtyApplyMinWALSeq)
	if s.singleCutEnabled {
		if s.activeCut != nil {
			consider(s.activeCut.minWALSeq)
		}
		if s.inFlightCut != nil {
			consider(s.inFlightCut.minWALSeq)
		}
	}
	s.metaMu.Unlock()
	consider(s.coldlog.WALReclaimFloor())
	return floor
}

// WALReclaimLag returns currentWALSeq - WALReclaimFloor(), or 0 when nothing
// pins the WAL floor or currentWALSeq <= floor.
func (s *Store) WALReclaimLag(currentWALSeq uint64) uint64 {
	floor := s.WALReclaimFloor()
	if floor == 0 || currentWALSeq <= floor {
		return 0
	}
	return currentWALSeq - floor
}

// IsHeavyQueue reports whether queueID has been promoted to a dedicated heavy-pointer stream.
func (s *Store) IsHeavyQueue(queueID uint64) bool {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	_, ok := s.heavyKindByQueue[queueID]
	return ok
}

// SegmentManifest returns the tracked manifest for segID, if present.
func (s *Store) SegmentManifest(segID uint64) (SegmentManifest, bool) {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	m, ok := s.manifests[segID]
	return m, ok
}

// ListSegmentManifests returns all tracked segment manifests sorted by SegmentID.
func (s *Store) ListSegmentManifests() []SegmentManifest {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	out := make([]SegmentManifest, 0, len(s.manifests))
	for _, m := range s.manifests {
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b SegmentManifest) int {
		if a.SegmentID < b.SegmentID {
			return -1
		}
		if a.SegmentID > b.SegmentID {
			return 1
		}
		return 0
	})
	return out
}

// SetCancelPruneCutoff enables checkpoint-gated pruning for 0x7C group and
// bulk cancel markers in standalone (non-Single-Cut) coldstore mode. Once
// enabled, RunMaintenanceGC never prunes a cancel marker with cancelSeq >
// cutoffSeq so crash recovery before the next checkpoint observes durable
// cancel watermarks ahead of checkpoint.bin.
//
// In Single-Cut mode (EnableSingleCut), 0x7C group/bulk cancel markers are
// only written to Pebble inside CommitCheckpointCut strictly after
// checkpoint.bin is durable, so every Pebble 0x7C cancel already satisfies
// cancelSeq <= appliedCutSeq <= ckptSeq without calling SetCancelPruneCutoff.
func (s *Store) SetCancelPruneCutoff(cutoffSeq uint64) {
	s.cancelPruneCutoffSeq.Store(cutoffSeq)
	s.cancelPruneCutoffEnabled.Store(true)
}

// HasAnyData reports whether coldstore currently tracks any live/pending cold
// items, segment manifests, or Single-Cut overlay entries in O(1) without allocating.
func (s *Store) HasAnyData() bool {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.bufferedSpillCount > 0 || len(s.pendingExact) > 0 || len(s.flushingExact) > 0 ||
		len(s.manifests) > 0 || len(s.dbQueueCount) > 0 {
		return true
	}
	if s.singleCutEnabled {
		if (s.activeCut != nil && s.activeCut.size() > 0) ||
			(s.inFlightCut != nil && s.inFlightCut.size() > 0) {
			return true
		}
	}
	return false
}

// MaxKnownQueueID returns the largest QueueID present in coldstore's durable
// bulk-cancel table or live queue counts so Partition recovery never rewinds
// qidSeq onto a QueueID still covered by a durable BulkCancel watermark.
func (s *Store) MaxKnownQueueID() uint64 {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	var maxQID uint64
	for qID := range s.bulkCancels {
		if qID > maxQID {
			maxQID = qID
		}
	}
	for qID := range s.windowedBulkCancels {
		if qID > maxQID {
			maxQID = qID
		}
	}
	for qID := range s.dbQueueCount {
		if qID > maxQID {
			maxQID = qID
		}
	}
	for qID := range s.pendingCountByQueue {
		if qID > maxQID {
			maxQID = qID
		}
	}
	for qID := range s.bufferedCountByQueue {
		if qID > maxQID {
			maxQID = qID
		}
	}
	for qID := range s.flushingCountByQueue {
		if qID > maxQID {
			maxQID = qID
		}
	}
	if s.singleCutEnabled {
		if s.activeCut != nil {
			for qID := range s.activeCut.bulkCancels {
				if qID > maxQID {
					maxQID = qID
				}
			}
			for qID := range s.activeCut.windowedBulkCancels {
				if qID > maxQID {
					maxQID = qID
				}
			}
			for qID := range s.activeCut.rewriteCountByQ {
				if qID > maxQID {
					maxQID = qID
				}
			}
		}
		if s.inFlightCut != nil {
			for qID := range s.inFlightCut.bulkCancels {
				if qID > maxQID {
					maxQID = qID
				}
			}
			for qID := range s.inFlightCut.windowedBulkCancels {
				if qID > maxQID {
					maxQID = qID
				}
			}
			for qID := range s.inFlightCut.rewriteCountByQ {
				if qID > maxQID {
					maxQID = qID
				}
			}
		}
	}
	return maxQID
}

// IsBulkCanceled reports whether enqueueSeq on queueID is covered by a durable
// BulkCancel watermark (which ScanDueEligibilityAfter filters out).
func (s *Store) IsBulkCanceled(queueID, enqueueSeq uint64) bool {
	if queueID == 0 || enqueueSeq == 0 {
		return false
	}
	s.metaMu.Lock()
	seq := s.effectiveBulkCancelSeqMetaLocked(queueID)
	s.metaMu.Unlock()
	return seq > 0 && enqueueSeq <= seq
}

// StoreMeta returns the current persisted StoreMeta snapshot.
func (s *Store) StoreMeta() StoreMeta {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return s.storeMeta
}

// IsLegacyStoreMeta reports whether the persisted 0x7C|0x04 StoreMeta record
// was recovered in the legacy 32-byte format (without CheckpointSeq) and has
// not yet been rewritten in the 40-byte format.
func (s *Store) IsLegacyStoreMeta() bool {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return s.legacyStoreMeta
}

// SetStoreMeta persists StoreMeta to 0x7C|0x04 in Pebble monotonically and
// updates the in-memory copy, excluding 0x7C|0x04 from any in-flight SST build.
func (s *Store) SetStoreMeta(ctx context.Context, meta StoreMeta) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var (
		kBuf    [StoreMetaKeyLen]byte
		vBuf    [StoreMetaValLen]byte
		merged  StoreMeta
		prev    StoreMeta
		updated bool
	)
	curNextSegID := s.coldlog.NextSegID()
	k := EncodeStoreMetaKey(&kBuf)

	if err := s.applyIndex(func(w IndexWriter) error {
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		prev = s.storeMeta
		merged = meta
		if merged.AppliedWALSeq < prev.AppliedWALSeq {
			merged.AppliedWALSeq = prev.AppliedWALSeq
		}
		if merged.NextQueueID < prev.NextQueueID {
			merged.NextQueueID = prev.NextQueueID
		}
		if merged.DurableDeltaSeq < prev.DurableDeltaSeq {
			merged.DurableDeltaSeq = prev.DurableDeltaSeq
		}
		if merged.NextSegID < prev.NextSegID {
			merged.NextSegID = prev.NextSegID
		}
		if merged.CheckpointSeq < prev.CheckpointSeq {
			merged.CheckpointSeq = prev.CheckpointSeq
		}
		if curNextSegID > merged.NextSegID {
			merged.NextSegID = curNextSegID
		}
		s.storeMeta = merged
		updated = true
		if s.buildActive {
			s.buildExcludeStoreMeta = true
		}
		pinWAL := meta.AppliedWALSeq
		if pinWAL == 0 {
			pinWAL = prev.AppliedWALSeq
		}
		s.recordDirtyApplyMetaLocked(pinWAL)
		s.metaMu.Unlock()

		return w.Set(k, EncodeStoreMetaVal(&vBuf, merged))
	}); err != nil {
		if updated {
			s.metaMu.Lock()
			if s.storeMeta == merged {
				s.storeMeta = prev
			}
			s.metaMu.Unlock()
		}
		return err
	}

	s.metaMu.Lock()
	s.legacyStoreMeta = false
	s.metaMu.Unlock()
	s.statsMetaIndexBytes.Add(uint64(len(k) + StoreMetaValLen))
	return nil
}

// Stats returns a point-in-time snapshot of Store metrics.
func (s *Store) Stats() Stats {
	s.metaMu.Lock()
	pendingDelta := uint64(len(s.pendingExact))
	s.metaMu.Unlock()
	return Stats{
		SchedulingIndexBytesWritten: s.statsSchedIndexBytes.Load(),
		ExactItemIndexBytesWritten:  s.statsExactIndexBytes.Load(),
		MetaIndexBytesWritten:       s.statsMetaIndexBytes.Load(),
		SSTIngests:                  s.statsSSTIngests.Load(),
		SSTKeysIngested:             s.statsSSTKeysIngested.Load(),
		SSTFilteredDeletes:          s.statsSSTFilteredDeletes.Load(),
		WriteStalls:                 s.statsWriteStalls.Load(),
		BloomHits:                   s.statsBloomHits.Load(),
		BloomNegatives:              s.statsBloomNegatives.Load(),
		SpillFlushes:                s.statsSpillFlushes.Load(),
		ImmediateSpillBytes:         s.statsImmediateSpillBytes.Load(),
		FutureSpillBytes:            s.statsFutureSpillBytes.Load(),
		HeavySpillBytes:             s.statsHeavySpillBytes.Load(),
		HeavyQueuePromotions:        s.statsHeavyPromotions.Load(),
		SpillPoolInUseBytes:         s.statsSpillPoolInUse.Load(),
		SpillPoolCachedBytes:        s.statsSpillPoolCached.Load(),
		SpillPoolPeakBytes:          s.statsSpillPoolPeak.Load(),
		Relocations:                 s.statsRelocations.Load(),
		RelocatedLiveItems:          s.statsRelocatedLive.Load(),
		RelocatedSkippedItems:       s.statsRelocatedSkipped.Load(),
		PendingDeltaEntries:         pendingDelta,
		GCCountMismatches:           s.statsGCCountMismatches.Load(),
	}
}

func addByGroup(m map[[16]byte]map[exactKey]struct{}, groupID [16]byte, ek exactKey) {
	if groupID == ([16]byte{}) {
		return
	}
	set := m[groupID]
	if set == nil {
		set = make(map[exactKey]struct{}, 1)
		m[groupID] = set
	}
	set[ek] = struct{}{}
}

func delByGroup(m map[[16]byte]map[exactKey]struct{}, groupID [16]byte, ek exactKey) {
	if groupID == ([16]byte{}) || m == nil {
		return
	}
	if set := m[groupID]; set != nil {
		delete(set, ek)
		if len(set) == 0 {
			delete(m, groupID)
		}
	}
}

func addByItem(m map[queue.ItemKey]map[exactKey]struct{}, itemKey queue.ItemKey, ek exactKey) {
	set := m[itemKey]
	if set == nil {
		set = make(map[exactKey]struct{}, 1)
		m[itemKey] = set
	}
	set[ek] = struct{}{}
}

func delByItem(m map[queue.ItemKey]map[exactKey]struct{}, itemKey queue.ItemKey, ek exactKey) {
	if m == nil {
		return
	}
	if set := m[itemKey]; set != nil {
		delete(set, ek)
		if len(set) == 0 {
			delete(m, itemKey)
		}
	}
}

func (s *Store) isInFlightDeletedMetaLocked(ek exactKey) bool {
	del, ok := s.inFlightDeleted[ek]
	if !ok || del.count <= 0 {
		return false
	}
	return s.inFlightReputGen[ek] <= del.maxGen
}

func (s *Store) incDBCountsMetaLocked(queueID uint64) {
	if queueID != 0 {
		s.dbQueueCount[queueID]++
	}
}

func (s *Store) decDBCountsMetaLocked(queueID uint64) {
	if queueID != 0 {
		if n := s.dbQueueCount[queueID] - 1; n <= 0 {
			delete(s.dbQueueCount, queueID)
		} else {
			s.dbQueueCount[queueID] = n
		}
	}
}

func (s *Store) addSegFiltersMetaLocked(segID, queueID uint64, groupID [16]byte, flags uint16) {
	if segID == 0 {
		return
	}
	if queueID != 0 {
		qf := s.segQueueFilter[segID]
		if qf == nil {
			qf = &segIDFilter{}
			s.segQueueFilter[segID] = qf
		}
		qf.Add(queueID)
	}
	if len(s.groupCancels) > 0 {
		gf := s.segGroupFilter[segID]
		if gf == nil {
			gf = &segIDFilter{}
			s.segGroupFilter[segID] = gf
		}
		if groupID != ([16]byte{}) && flags&queue.ItemFlagFinalize == 0 {
			gf.Add(GroupIDHash64(groupID))
		}
	}
}

func (s *Store) estimatedLiveItemsMetaLocked() uint64 {
	total := uint64(len(s.bufferedItems) + len(s.pendingExact) + len(s.flushingExact))
	if s.singleCutEnabled {
		if s.activeCut != nil {
			total += uint64(len(s.activeCut.rewrites))
		}
		if s.inFlightCut != nil {
			total += uint64(len(s.inFlightCut.rewrites))
		}
	}
	for _, m := range s.manifests {
		total += uint64(m.LiveCount)
	}
	return total
}
