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
	// DefaultIndexSprigs is the maximum auto-scaled number of lock-striped index
	// sprigs. When numSprigs == 0, RunIndex auto-scales a power-of-2 sprig count
	// in [1, DefaultIndexSprigs] targeting ~defaultTargetSlotsPerSprig runs per
	// sprig.
	DefaultIndexSprigs = 128

	// defaultTargetSlotsPerSprig is the target runs-per-sprig used when
	// auto-scaling numSprigs == 0 so small/medium shards avoid excessive
	// per-sprig balls-into-bins headroom while large shards keep full
	// DefaultIndexSprigs concurrency.
	defaultTargetSlotsPerSprig = 4096

	// DefaultMaxRuns is the default capacity of RunIndex (128K logical runs;
	// 32 bytes per off-heap entry, ~5.0 MiB total mmap (~40 B/run) with
	// auto-scaled 32 sprigs and 1.25x Lemire hash buckets, zero Go heap pointers).
	DefaultMaxRuns = 1 << 17 // 131,072

	// DefaultTombstoneTTLSec is the default RunIndex tombstone retention window
	// before a tombstone slot may be recycled (5 minutes, matching Section 3.3).
	DefaultTombstoneTTLSec uint32 = 300

	// NilSlot is the 24-bit intrusive hash-chain, free-list, and tombstone-list
	// terminator (supports up to 16,777,215 slots per sprig).
	NilSlot uint32 = 0x00FFFFFF

	// Tier states packed into RunIndexEntry.NextAndState bits 24..26.
	TierEmpty            uint8 = 0
	TierHot              uint8 = 1
	TierCold             uint8 = 2
	TierColdWithHotDelta uint8 = 3
	TierFlushing         uint8 = 4
	TierTombstone        uint8 = 5

	// Bit layout of RunIndexEntry.NextAndState (uint32):
	//   bits  0..23: NextSlot (24 bits; NilSlot = 0x00FFFFFF)
	//   bits 24..26: TierState (3 bits)
	//   bit      27: HasInbox (1 bit)
	//   bits 28..29: ColdTombState (2 bits: 0=none, 1=pending, 2=recorded)
	//   bit      30: ColdVerOverride (1 bit: TierCold has sp.coldVer[slot] entry)
	//   bit      31: reserved
	nextSlotMask             uint32 = 0x00FFFFFF
	tierStateShift           uint32 = 24
	tierStateMask            uint32 = 0x7 << tierStateShift
	entryFlagHasInbox        uint32 = 1 << 27
	coldTombStateShift       uint32 = 28
	coldTombStateMask        uint32 = 0x3 << coldTombStateShift
	entryFlagColdVerOverride uint32 = 1 << 30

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

// RunIndexEntry is a 32-byte (half cache line), pointer-free off-heap index
// record stored inside an anonymous mmap region.
type RunIndexEntry struct {
	RunID        [16]byte // ULID
	Loc          uint64   // HotHandle (Hot/Delta/Flushing) | ColdLoc (Cold) | packed(tombPrev, tombNext) (Tombstone)
	Generation   uint32   // monotonic per-run mutation/delete epoch
	NextAndState uint32   // [spare:1][coldVerOverride:1][coldTombState:2][hasInbox:1][tierState:3][nextSlot:24]
}

// Compile-time assertion: RunIndexEntry MUST be exactly 32 bytes (half a cache line).
var _ [32]byte = [unsafe.Sizeof(RunIndexEntry{})]byte{}

func makeRunIndexEntry(runID [16]byte, loc uint64, gen uint32, tier uint8, hasInbox bool) RunIndexEntry {
	ns := NilSlot | ((uint32(tier) & 0x7) << tierStateShift)
	if hasInbox {
		ns |= entryFlagHasInbox
	}
	return RunIndexEntry{
		RunID:        runID,
		Loc:          loc,
		Generation:   gen,
		NextAndState: ns,
	}
}

// TierState returns the 3-bit tier state packed in NextAndState.
func (e RunIndexEntry) TierState() uint8 {
	return uint8((e.NextAndState & tierStateMask) >> tierStateShift)
}

// SetTierState updates the 3-bit tier state packed in NextAndState.
func (e *RunIndexEntry) SetTierState(state uint8) {
	e.NextAndState = (e.NextAndState &^ tierStateMask) | ((uint32(state) & 0x7) << tierStateShift)
}

// NextSlot returns the 24-bit intrusive hash-chain / free-list slot index.
func (e RunIndexEntry) NextSlot() uint32 {
	return e.NextAndState & nextSlotMask
}

// SetNextSlot updates the 24-bit intrusive hash-chain / free-list slot index.
func (e *RunIndexEntry) SetNextSlot(slot uint32) {
	e.NextAndState = (e.NextAndState &^ nextSlotMask) | (slot & nextSlotMask)
}

// HasInbox reports whether the run has pending inbox records to drain.
func (e RunIndexEntry) HasInbox() bool {
	return e.NextAndState&entryFlagHasInbox != 0
}

// SetHasInbox updates the HasInbox bit in NextAndState.
func (e *RunIndexEntry) SetHasInbox(v bool) {
	if v {
		e.NextAndState |= entryFlagHasInbox
	} else {
		e.NextAndState &^= entryFlagHasInbox
	}
}

// ColdTombState returns the 2-bit cold tombstone state (0=none, 1=pending, 2=recorded).
func (e RunIndexEntry) ColdTombState() uint8 {
	return uint8((e.NextAndState & coldTombStateMask) >> coldTombStateShift)
}

// SetColdTombState updates the 2-bit cold tombstone state in NextAndState.
func (e *RunIndexEntry) SetColdTombState(v uint8) {
	e.NextAndState = (e.NextAndState &^ coldTombStateMask) | ((uint32(v) & 0x3) << coldTombStateShift)
}

// HasColdVerOverride reports whether this TierCold entry has a sparse
// coldBlockVer override in indexSprig.coldVer (because coldBlockVer != Generation).
func (e RunIndexEntry) HasColdVerOverride() bool {
	return e.NextAndState&entryFlagColdVerOverride != 0
}

// SetHasColdVerOverride updates the ColdVerOverride bit in NextAndState.
func (e *RunIndexEntry) SetHasColdVerOverride(v bool) {
	if v {
		e.NextAndState |= entryFlagColdVerOverride
	} else {
		e.NextAndState &^= entryFlagColdVerOverride
	}
}

// HotHandle returns Loc when the entry holds a hot HeadChunk (TierHot,
// TierColdWithHotDelta, or TierFlushing), and 0 otherwise.
func (e RunIndexEntry) HotHandle() uint64 {
	switch e.TierState() {
	case TierHot, TierColdWithHotDelta, TierFlushing:
		return e.Loc
	default:
		return 0
	}
}

// SetHotHandle stores a hot HeadChunk handle in Loc.
func (e *RunIndexEntry) SetHotHandle(h uint64) {
	e.Loc = h
}

// ColdLoc returns Loc when the entry is TierCold, and 0 otherwise.
// For TierColdWithHotDelta and TierFlushing runs, the cold location is stored
// inside hotRunHeader.ColdLoc in the HeadChunk.
func (e RunIndexEntry) ColdLoc() uint64 {
	if e.TierState() == TierCold {
		return e.Loc
	}
	return 0
}

// SetColdLoc stores a cold location in Loc.
func (e *RunIndexEntry) SetColdLoc(loc uint64) {
	e.Loc = loc
}

// IsLive reports whether e represents an active (non-empty, non-tombstone) run.
func (e RunIndexEntry) IsLive() bool {
	s := e.TierState()
	return s == TierHot ||
		s == TierCold ||
		s == TierColdWithHotDelta ||
		s == TierFlushing
}

func (e *RunIndexEntry) tombPrev() uint32 {
	return uint32(e.Loc)
}

func (e *RunIndexEntry) tombNext() uint32 {
	return uint32(e.Loc >> 32)
}

func (e *RunIndexEntry) setTombPrev(v uint32) {
	e.Loc = (e.Loc & 0xFFFFFFFF00000000) | uint64(v)
}

func (e *RunIndexEntry) setTombNext(v uint32) {
	e.Loc = (e.Loc & 0x00000000FFFFFFFF) | (uint64(v) << 32)
}

// tombSlotMeta stores pointer-free per-slot metadata solely for active
// TierTombstone slots in indexSprig.tombMeta.
type tombSlotMeta struct {
	LastTouchSec      uint32
	ColdBlockVer      uint32
	DeleteLSN         uint64
	FirstUnflushedLSN uint64
	LastMutLSN        uint64
	InFlightLSN       uint64
}

// ReclaimFunc is called when a run's off-heap hot slab chunks are detached and
// ready to be freed (on Delete or Migrate overwrite). Standalone mode frees
// immediately when nil; replication can defer invoking release() until
// Delete.LSN <= committedLSN.
type ReclaimFunc func(runID ulid.ULID, generation uint32, release func())

// indexSprig is a lock-striped partition inside a RunIndex.
type indexSprig struct {
	mu                 sync.RWMutex
	owner              *RunIndex
	entries            []RunIndexEntry         // slice into RunIndex.mmapRegion
	buckets            []uint32                // stores slotIdx+1 (0 = empty), backed by mmapRegion
	tombMeta           map[uint32]tombSlotMeta // lazy sparse metadata for active TierTombstone slots only
	coldVer            map[uint32]uint32       // lazy sparse coldBlockVer overrides for TierCold slots only
	earlyTombEvictions atomic.Uint64
	numBuckets         uint32
	bumpSlot           uint32
	freeHead           uint32 // intrusive free list via entries[slot].NextSlot() (NilSlot = empty)
	tombHead           uint32 // oldest tombstone slot (NilSlot = empty)
	tombTail           uint32 // newest tombstone slot (NilSlot = empty)
	liveCount          atomic.Uint32
	tombCount          atomic.Uint32
	earlyTombEvicted   atomic.Bool
	_                  [56]byte // pad to exact 192B (3x64B cache lines) to prevent false sharing
}

// Compile-time assertions: indexSprig MUST be exactly 192 bytes (3x64B cache
// lines) to eliminate false sharing between adjacent sprigs.
var (
	_ [192]byte = [unsafe.Sizeof(indexSprig{})]byte{}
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
	allocatedBytes  int64
	slotsPerSprig   int
	sprigs          atomic.Pointer[[]indexSprig]
	numSprigs       int
	sprigMask       uint64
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
	totalBytes      int
}

// defaultNumSprigsFor picks a power-of-2 sprig count in [1, DefaultIndexSprigs]
// targeting ~defaultTargetSlotsPerSprig runs per sprig so small/medium shards
// avoid excessive per-sprig balls-into-bins headroom while large shards keep
// full DefaultIndexSprigs concurrency.
func defaultNumSprigsFor(maxRuns int) int {
	if maxRuns <= defaultTargetSlotsPerSprig {
		return 1
	}
	n := nextPow2((maxRuns-1)/defaultTargetSlotsPerSprig + 1)
	if n == 0 || n > DefaultIndexSprigs {
		return DefaultIndexSprigs
	}
	return n
}

// bucketIndex maps hash h into [0, numBuckets) using Lemire's fast range
// reduction on the upper 32 bits of h (independent of the low sprigBits <= 20).
func bucketIndex(h uint64, numBuckets uint32) uint32 {
	return uint32((uint64(uint32(h>>32)) * uint64(numBuckets)) >> 32)
}

func computeRunIndexLayout(maxRuns int, numSprigs int) (runIndexLayout, error) {
	if numSprigs < 0 || maxRuns < 0 {
		return runIndexLayout{}, fmt.Errorf("engine: invalid run index bounds (maxRuns=%d, numSprigs=%d)", maxRuns, numSprigs)
	}
	if maxRuns == 0 {
		maxRuns = DefaultMaxRuns
	}
	if maxRuns > maxIndexRuns {
		return runIndexLayout{}, fmt.Errorf("engine: maxRuns %d exceeds max %d", maxRuns, maxIndexRuns)
	}
	if numSprigs == 0 {
		numSprigs = defaultNumSprigsFor(maxRuns)
	}
	if numSprigs > maxIndexSprigs {
		return runIndexLayout{}, fmt.Errorf("engine: numSprigs %d exceeds max %d", numSprigs, maxIndexSprigs)
	}
	numSprigs = nextPow2(numSprigs)
	if numSprigs == 0 || numSprigs > maxIndexSprigs {
		return runIndexLayout{}, fmt.Errorf("engine: numSprigs %d overflows supported bounds", numSprigs)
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
	// ~1.25x buckets per slot (max load factor ~0.8) with Lemire fast-range
	// reduction, avoiding 2x..4x power-of-2 bucket over-allocation.
	extraBuckets := slotsPerSprig / 4
	if slotsPerSprig > math.MaxInt-extraBuckets {
		return runIndexLayout{}, fmt.Errorf("engine: bucketsPerSprig overflows signed int")
	}
	bucketsPerSprig := slotsPerSprig + extraBuckets
	if bucketsPerSprig < 4 {
		bucketsPerSprig = 4
	}
	if uint64(bucketsPerSprig) > math.MaxUint32 {
		return runIndexLayout{}, fmt.Errorf("engine: bucketsPerSprig %d overflows uint32", bucketsPerSprig)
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
	// Layout inside mmapRegion (32-byte and 4-byte aligned, page-rounded):
	//   [entries | buckets]
	if entriesBytes > math.MaxInt-bucketsBytes {
		return runIndexLayout{}, fmt.Errorf("engine: run index mmap size overflow")
	}
	rawBytes := entriesBytes + bucketsBytes
	if rawBytes <= 0 || rawBytes > math.MaxInt-4095 {
		return runIndexLayout{}, fmt.Errorf("engine: run index mmap size overflow")
	}
	totalBytes := (rawBytes + 4095) &^ 4095

	return runIndexLayout{
		numSprigs:       numSprigs,
		slotsPerSprig:   slotsPerSprig,
		bucketsPerSprig: bucketsPerSprig,
		totalSlots:      totalSlots,
		totalBuckets:    totalBuckets,
		entriesBytes:    entriesBytes,
		totalBytes:      totalBytes,
	}, nil
}

// EstimateRunIndexBytes returns the exact off-heap anonymous mmap byte
// footprint of a RunIndex configured with maxRuns (0 = DefaultMaxRuns) and
// numSprigs (0 = auto-scaled power-of-2 in [1, DefaultIndexSprigs] targeting
// ~4096 runs/sprig; ~5.0 MiB / ~40 B/run for default 128K runs).
func EstimateRunIndexBytes(maxRuns int, numSprigs int) (int64, error) {
	layout, err := computeRunIndexLayout(maxRuns, numSprigs)
	if err != nil {
		return 0, err
	}
	return int64(layout.totalBytes), nil
}

// NewRunIndex allocates an off-heap RunIndex with capacity for at least maxRuns
// entries partitioned across numSprigs (0 = auto-scaled power-of-2 in
// [1, DefaultIndexSprigs] targeting ~4096 runs/sprig; explicit > 0 rounded up
// to a power of 2).
func NewRunIndex(maxRuns int, numSprigs int, tombstoneTTLSec uint32) (*RunIndex, error) {
	layout, err := computeRunIndexLayout(maxRuns, numSprigs)
	if err != nil {
		return nil, err
	}

	region, err := mmapAnon(layout.totalBytes)
	if err != nil {
		return nil, fmt.Errorf("engine: mmap run index (%d bytes): %w", layout.totalBytes, err)
	}

	allEntries := unsafe.Slice((*RunIndexEntry)(unsafe.Pointer(&region[0])), layout.totalSlots)
	allBuckets := unsafe.Slice((*uint32)(unsafe.Pointer(&region[layout.entriesBytes])), layout.totalBuckets)

	if tombstoneTTLSec == 0 {
		tombstoneTTLSec = DefaultTombstoneTTLSec
	}

	idx := &RunIndex{
		mmapRegion:      region,
		allocatedBytes:  int64(len(region)),
		slotsPerSprig:   layout.slotsPerSprig,
		numSprigs:       layout.numSprigs,
		sprigMask:       uint64(layout.numSprigs - 1),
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
			numBuckets: uint32(layout.bucketsPerSprig),
			freeHead:   NilSlot,
			tombHead:   NilSlot,
			tombTail:   NilSlot,
		}
	}
	idx.sprigs.Store(&sprigs)
	return idx, nil
}

// Close unmaps the RunIndex off-heap region after acquiring every sprig's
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
			sprigs[i].tombMeta = nil
			sprigs[i].coldVer = nil
			sprigs[i].liveCount.Store(0)
			sprigs[i].tombCount.Store(0)
		}
		err := munmapAnon(idx.mmapRegion)
		idx.mmapRegion = nil
		for i := range sprigs {
			sprigs[i].mu.Unlock()
		}
		return err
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

// Sparse per-slot metadata helpers (all require sp.mu to be held).

func (sp *indexSprig) tombMetaLocked(slot uint32) tombSlotMeta {
	if sp.tombMeta == nil {
		return tombSlotMeta{}
	}
	return sp.tombMeta[slot]
}

func (sp *indexSprig) setTombMetaLocked(slot uint32, m tombSlotMeta) {
	if sp.tombMeta == nil {
		sp.tombMeta = make(map[uint32]tombSlotMeta)
	}
	sp.tombMeta[slot] = m
}

func (sp *indexSprig) clearTombMetaLocked(slot uint32) {
	if sp.tombMeta != nil {
		delete(sp.tombMeta, slot)
	}
}

func (sp *indexSprig) tombLastTouchSecLocked(slot uint32) uint32 {
	if sp.tombMeta == nil {
		return 0
	}
	return sp.tombMeta[slot].LastTouchSec
}

func (sp *indexSprig) coldVerOverrideLocked(slot uint32, e *RunIndexEntry) uint32 {
	if !e.HasColdVerOverride() || sp.coldVer == nil {
		return 0
	}
	return sp.coldVer[slot]
}

func (sp *indexSprig) setColdVerOverrideLocked(slot uint32, e *RunIndexEntry, ver uint32) {
	if ver == 0 || ver == e.Generation {
		sp.clearColdVerOverrideLocked(slot, e)
		return
	}
	if sp.coldVer == nil {
		sp.coldVer = make(map[uint32]uint32)
	}
	sp.coldVer[slot] = ver
	e.SetHasColdVerOverride(true)
}

func (sp *indexSprig) clearColdVerOverrideLocked(slot uint32, e *RunIndexEntry) {
	if e != nil && e.HasColdVerOverride() {
		e.SetHasColdVerOverride(false)
	}
	if sp.coldVer != nil {
		delete(sp.coldVer, slot)
	}
}

// pushFreeSlotLocked clears per-slot sparse metadata and pushes slot onto the
// sprig's intrusive free list.
func (sp *indexSprig) pushFreeSlotLocked(slot uint32) {
	sp.clearTombMetaLocked(slot)
	sp.clearColdVerOverrideLocked(slot, &sp.entries[slot])
	sp.entries[slot] = RunIndexEntry{NextAndState: sp.freeHead}
	sp.freeHead = slot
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
	bi := bucketIndex(h, sp.numBuckets)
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
	bi := bucketIndex(h, sp.numBuckets)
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
		next := e.NextSlot()
		if next == NilSlot {
			break
		}
		cur = next + 1
	}
	return NilSlot, nil, false
}

func (sp *indexSprig) isInTombListLocked(slot uint32) bool {
	e := &sp.entries[slot]
	return sp.tombHead == slot || e.tombPrev() != 0 || e.tombNext() != 0
}

// pushTombstoneLocked appends slot to the tail of sp's intrusive FIFO tombstone
// list in O(1) and increments tombCount. Callers must clear e.Loc before
// calling when transitioning from a live tier so HotHandle/ColdLoc bits are not
// mistaken for tombstone links.
func (sp *indexSprig) pushTombstoneLocked(slot uint32) {
	if sp.isInTombListLocked(slot) {
		return
	}
	e := &sp.entries[slot]
	e.Loc = 0
	if sp.tombTail == NilSlot {
		sp.tombHead = slot
		sp.tombTail = slot
	} else {
		e.setTombPrev(sp.tombTail + 1)
		sp.entries[sp.tombTail].setTombNext(slot + 1)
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
	ts := sp.tombLastTouchSecLocked(slot)
	e := &sp.entries[slot]
	e.Loc = 0

	if sp.tombTail == NilSlot {
		sp.tombHead = slot
		sp.tombTail = slot
		sp.tombCount.Add(1)
		return
	}
	// Fast path: newer or equal to tail.
	if sp.tombLastTouchSecLocked(sp.tombTail) <= ts {
		e.setTombPrev(sp.tombTail + 1)
		sp.entries[sp.tombTail].setTombNext(slot + 1)
		sp.tombTail = slot
		sp.tombCount.Add(1)
		return
	}
	// Walk backward from tail to find the last node with LastTouchSec <= ts.
	cur := sp.tombTail
	for cur != NilSlot && sp.tombLastTouchSecLocked(cur) > ts {
		prevEnc := sp.entries[cur].tombPrev()
		if prevEnc == 0 {
			cur = NilSlot
		} else {
			cur = prevEnc - 1
		}
	}
	if cur == NilSlot {
		// Insert at head.
		oldHead := sp.tombHead
		e.setTombNext(oldHead + 1)
		sp.entries[oldHead].setTombPrev(slot + 1)
		sp.tombHead = slot
	} else {
		// Insert right after cur.
		nextEnc := sp.entries[cur].tombNext()
		e.setTombPrev(cur + 1)
		e.setTombNext(nextEnc)
		sp.entries[cur].setTombNext(slot + 1)
		if nextEnc != 0 {
			sp.entries[nextEnc-1].setTombPrev(slot + 1)
		} else {
			sp.tombTail = slot
		}
	}
	sp.tombCount.Add(1)
}

// unlinkTombstoneLocked removes slot from sp's intrusive FIFO tombstone list in
// O(1) and decrements tombCount (used on Migrate overwrite, tombstone reuse, or
// stale non-tombstone link cleanup). It intentionally does NOT clear tombMeta
// because repositionTombstoneLocked calls unlinkTombstoneLocked before
// re-inserting; callers reclaiming or reusing a slot call clearTombMetaLocked.
func (sp *indexSprig) unlinkTombstoneLocked(slot uint32) bool {
	if !sp.isInTombListLocked(slot) {
		return false
	}
	e := &sp.entries[slot]
	prevEnc := e.tombPrev()
	nextEnc := e.tombNext()
	if prevEnc != 0 {
		sp.entries[prevEnc-1].setTombNext(nextEnc)
	} else if nextEnc != 0 {
		sp.tombHead = nextEnc - 1
	} else {
		sp.tombHead = NilSlot
	}
	if nextEnc != 0 {
		sp.entries[nextEnc-1].setTombPrev(prevEnc)
	} else if prevEnc != 0 {
		sp.tombTail = prevEnc - 1
	} else {
		sp.tombTail = NilSlot
	}
	e.Loc = 0
	if c := sp.tombCount.Load(); c > 0 {
		sp.tombCount.Store(c - 1)
	}
	return true
}

// markTombstoneWithGenLocked transitions a live entry at slot to TierTombstone
// with the exact supplied generation, clears Loc/HasInbox/ColdTombState and
// any coldVer override, records LastTouchSec in tombMeta, updates liveCount,
// and appends slot to the FIFO tombstone list in O(1).
func (sp *indexSprig) markTombstoneWithGenLocked(slot uint32, nowSec uint32, gen uint32) SlabHandle {
	e := &sp.entries[slot]
	oldHandle := SlabHandle(e.HotHandle())
	sp.clearColdVerOverrideLocked(slot, e)
	e.Loc = 0
	e.SetTierState(TierTombstone)
	e.SetHasInbox(false)
	e.SetColdTombState(0)
	e.Generation = gen
	sp.setTombMetaLocked(slot, tombSlotMeta{LastTouchSec: nowSec})
	if c := sp.liveCount.Load(); c > 0 {
		sp.liveCount.Store(c - 1)
	}
	sp.pushTombstoneLocked(slot)
	return oldHandle
}

// markTombstoneLocked transitions a live entry at slot to TierTombstone, bumps
// Generation (skipping 0 on wrap), clears Loc and sparse coldVer override,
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
	b := bucketIndex(h, sp.numBuckets)
	prev := NilSlot
	cur := sp.buckets[b]
	for cur != 0 {
		s := cur - 1
		next := sp.entries[s].NextSlot()
		if s == slot {
			if prev == NilSlot {
				if next == NilSlot {
					sp.buckets[b] = 0
				} else {
					sp.buckets[b] = next + 1
				}
			} else {
				sp.entries[prev].SetNextSlot(next)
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
		e := &sp.entries[cur]
		nextEnc := e.tombNext()
		nextSlot := NilSlot
		if nextEnc != 0 {
			nextSlot = nextEnc - 1
		}

		if e.TierState() != TierTombstone {
			// Clean up stale link if a legacy caller overwrote a tombstone without unlinking,
			// decrementing tombCount so accounting never leaks.
			sp.unlinkTombstoneLocked(cur)
			sp.clearTombMetaLocked(cur)
			cur = nextSlot
			continue
		}

		lastTouch := sp.tombLastTouchSecLocked(cur)
		expired := nowSec >= lastTouch && nowSec-lastTouch >= ttlSec
		if !expired {
			// FIFO list is ordered by deletion time; remaining nodes are newer.
			break
		}

		scanned++
		if sp.canReclaimLocked(cur, e) {
			sp.unlinkHashLocked(cur, e.RunID)
			sp.unlinkTombstoneLocked(cur)
			sp.pushFreeSlotLocked(cur)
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
		e := &sp.entries[cur]
		nextEnc := e.tombNext()
		nextSlot := NilSlot
		if nextEnc != 0 {
			nextSlot = nextEnc - 1
		}

		if e.TierState() != TierTombstone {
			sp.unlinkTombstoneLocked(cur)
			sp.clearTombMetaLocked(cur)
			cur = nextSlot
			continue
		}

		scanned++
		if sp.canReclaimLocked(cur, e) {
			sp.unlinkHashLocked(cur, e.RunID)
			sp.unlinkTombstoneLocked(cur)
			sp.pushFreeSlotLocked(cur)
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
		sp.freeHead = sp.entries[slot].NextSlot()
		sp.entries[slot] = RunIndexEntry{NextAndState: NilSlot}
		sp.clearTombMetaLocked(slot)
		sp.clearColdVerOverrideLocked(slot, &sp.entries[slot])
		return slot, nil
	}
	if int(sp.bumpSlot) < len(sp.entries) {
		slot := sp.bumpSlot
		sp.bumpSlot++
		sp.entries[slot] = RunIndexEntry{NextAndState: NilSlot}
		sp.clearTombMetaLocked(slot)
		sp.clearColdVerOverrideLocked(slot, &sp.entries[slot])
		return slot, nil
	}
	// Sprig is completely out of free slots: last-resort eviction of oldest
	// reclaimable tombstones, scanning past >64 pinned entries if needed.
	if sp.tombHead != NilSlot {
		if sp.evictWithinTTLLocked(maxTombForceEvict, true) > 0 {
			slot := sp.freeHead
			sp.freeHead = sp.entries[slot].NextSlot()
			sp.entries[slot] = RunIndexEntry{NextAndState: NilSlot}
			sp.clearTombMetaLocked(slot)
			sp.clearColdVerOverrideLocked(slot, &sp.entries[slot])
			return slot, nil
		}
	}
	return NilSlot, ErrIndexFull
}

// insertNewLocked inserts a freshly allocated slot into bucketIdx's chain.
func (sp *indexSprig) insertNewLocked(bucketIdx uint32, slot uint32, entry RunIndexEntry) *RunIndexEntry {
	oldHead := sp.buckets[bucketIdx]
	if oldHead == 0 {
		entry.SetNextSlot(NilSlot)
	} else {
		entry.SetNextSlot(oldHead - 1)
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
