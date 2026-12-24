package engine

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/bits"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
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

	// DefaultRunIndexSoftWatermarkPermille is the shared RunIndexBudget fill
	// threshold (85.0%) at which client CreateRecord calls shed new runs with
	// ErrIndexBudgetSoftLimit while allowing in-flight mutations, deletes, and
	// replication apply to proceed unimpeded.
	DefaultRunIndexSoftWatermarkPermille = 850

	// DefaultInitialGrowableMaxRuns is the default initial logical run sizing
	// hint when a RunIndex is created in growable mode (WithRunIndexBudget)
	// without an explicit WithInitialMaxRuns (65,536 runs across 128 sprigs =
	// 512 slots/sprig, ~2.5 MiB/shard initial footprint).
	DefaultInitialGrowableMaxRuns = 1 << 16 // 65,536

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

	// Bounded O(1) tombstone reclamation limits per allocSlotLockedWithOverdraft call.
	maxTombReclaimPerAlloc = 8
	maxTombForceEvict      = 8
	maxTombScan            = 64
)

var (
	// ErrIndexFull is returned when a sprig has no available slots (all live or
	// pinned by CanReclaimTombstone).
	ErrIndexFull = errors.New("engine: run index sprig full")
	// ErrIndexBudgetSoftLimit is returned to client CreateRecord calls when a
	// node-wide RunIndexBudget reaches its 85% soft watermark.
	ErrIndexBudgetSoftLimit = errors.New("engine: run index budget soft limit reached")
	// ErrIndexClosed is returned when operating on a closed RunIndex.
	ErrIndexClosed = errors.New("engine: run index closed")
)

// RunIndexBudget is a thread-safe, lock-free node-wide off-heap byte budget
// shared across multiple RunIndex/Engine instances on the same node.
type RunIndexBudget struct {
	limitBytes         atomic.Int64 // <= 0 means unlimited
	usedBytes          atomic.Int64
	softRejects        atomic.Uint64
	replayOverdrafts   atomic.Uint64
	peakOverdraftBytes atomic.Int64
	overdraftWarn      storemetrics.WarnLimiter

	// replicatedOverdrafts counts follower replicated applies that took bytes
	// above the limit.  replicatedOverdraftsCleared is the count at the last
	// read of ReplicatedApplyOverdraftBytes that found no overdraft.
	replicatedOverdrafts        atomic.Uint64
	replicatedOverdraftsCleared atomic.Uint64
	replicatedOverdraftWarn     storemetrics.WarnLimiter
}

// NewRunIndexBudget creates a shared RunIndexBudget with the given byte cap
// (<= 0 means unlimited).
func NewRunIndexBudget(limitBytes int64) *RunIndexBudget {
	b := &RunIndexBudget{}
	if limitBytes > 0 {
		b.limitBytes.Store(limitBytes)
	}
	return b
}

// LimitBytes returns the configured byte limit (0 means unlimited).
func (b *RunIndexBudget) LimitBytes() int64 {
	if b == nil {
		return 0
	}
	return b.limitBytes.Load()
}

// UsedBytes returns the total currently reserved off-heap RunIndex bytes.
func (b *RunIndexBudget) UsedBytes() int64 {
	if b == nil {
		return 0
	}
	return b.usedBytes.Load()
}

// FillRatio returns UsedBytes / LimitBytes, or 0 if unlimited.
func (b *RunIndexBudget) FillRatio() float64 {
	if b == nil {
		return 0
	}
	limit := b.limitBytes.Load()
	if limit <= 0 {
		return 0
	}
	return float64(b.usedBytes.Load()) / float64(limit)
}

// SoftPressure reports whether the budget has reached or exceeded the 85% soft
// watermark (DefaultRunIndexSoftWatermarkPermille).
func (b *RunIndexBudget) SoftPressure() bool {
	if b == nil {
		return false
	}
	limit := b.limitBytes.Load()
	if limit <= 0 {
		return false
	}
	used := b.usedBytes.Load()
	if used <= 0 {
		return false
	}
	if used >= limit {
		return true
	}
	if limit <= math.MaxInt64/1000 {
		return used*1000 >= limit*DefaultRunIndexSoftWatermarkPermille
	}
	return float64(used)*1000.0 >= float64(limit)*float64(DefaultRunIndexSoftWatermarkPermille)
}

// Reserve atomically reserves delta bytes from the budget via CAS. If delta <= 0
// it returns true. If limit > 0 and used+delta > limit it returns false without
// modifying usedBytes.
func (b *RunIndexBudget) Reserve(delta int64) bool {
	if b == nil || delta <= 0 {
		return true
	}
	limit := b.limitBytes.Load()
	for {
		cur := b.usedBytes.Load()
		if cur > math.MaxInt64-delta {
			return false
		}
		next := cur + delta
		if limit > 0 && next > limit {
			return false
		}
		if b.usedBytes.CompareAndSwap(cur, next) {
			return true
		}
	}
}

// ReserveAllowOverdraft atomically adds delta bytes to usedBytes even when
// usedBytes+delta exceeds limitBytes, clamping against int64 overflow. It is
// used by recovery and replay paths that must materialize already-committed
// WAL/cold state rather than failing startup with ErrIndexFull. When limitBytes
// is positive and the resulting usedBytes sits above limitBytes, it records a
// replay overdraft and returns the number of bytes above limitBytes (0 when
// within limit or unlimited).
func (b *RunIndexBudget) ReserveAllowOverdraft(delta int64) (overdraftBytes int64) {
	if b == nil || delta <= 0 {
		return 0
	}
	limit := b.limitBytes.Load()
	for {
		cur := b.usedBytes.Load()
		var next int64
		if cur > math.MaxInt64-delta {
			next = math.MaxInt64
		} else {
			next = cur + delta
		}
		if b.usedBytes.CompareAndSwap(cur, next) {
			if limit > 0 && next > limit {
				overdraft := next - limit
				b.RecordReplayOverdraft(overdraft)
				return overdraft
			}
			return 0
		}
	}
}

// Release atomically returns delta bytes to the budget, clamped at >= 0.
func (b *RunIndexBudget) Release(delta int64) {
	if b == nil || delta <= 0 {
		return
	}
	limit := b.limitBytes.Load()
	for {
		cur := b.usedBytes.Load()
		next := cur - delta
		if next < 0 {
			next = 0
		}
		if b.usedBytes.CompareAndSwap(cur, next) {
			if limit > 0 && next <= limit {
				b.overdraftWarn.Succeed()
				b.replicatedOverdraftWarn.Succeed()
			}
			return
		}
	}
}

// RecordSoftReject increments the soft-watermark admission rejection counter.
func (b *RunIndexBudget) RecordSoftReject() {
	if b == nil {
		return
	}
	b.softRejects.Add(1)
}

// SoftRejects returns the total number of client CreateRecord calls rejected
// due to soft watermark pressure.
func (b *RunIndexBudget) SoftRejects() uint64 {
	if b == nil {
		return 0
	}
	return b.softRejects.Load()
}

// RecordReplayOverdraft increments the recovery/replay overdraft counter and
// updates the observed peak overdraft bytes above limitBytes.
func (b *RunIndexBudget) RecordReplayOverdraft(overdraftBytes int64) {
	if b == nil {
		return
	}
	b.replayOverdrafts.Add(1)
	if overdraftBytes <= 0 {
		return
	}
	for {
		cur := b.peakOverdraftBytes.Load()
		if overdraftBytes <= cur {
			return
		}
		if b.peakOverdraftBytes.CompareAndSwap(cur, overdraftBytes) {
			return
		}
	}
}

// ReplayOverdrafts returns the total number of recovery/replay reservations
// that exceeded the configured RunIndexBudget limit.
func (b *RunIndexBudget) ReplayOverdrafts() uint64 {
	if b == nil {
		return 0
	}
	return b.replayOverdrafts.Load()
}

// OverdraftBytes returns how many bytes UsedBytes currently sits above
// LimitBytes, or 0 if within limit or unlimited.
func (b *RunIndexBudget) OverdraftBytes() int64 {
	if b == nil {
		return 0
	}
	limit := b.limitBytes.Load()
	if limit <= 0 {
		return 0
	}
	used := b.usedBytes.Load()
	if used <= limit {
		return 0
	}
	return used - limit
}

// PeakOverdraftBytes returns the maximum bytes above LimitBytes reached by any
// recovery/replay overdraft reservation.
func (b *RunIndexBudget) PeakOverdraftBytes() int64 {
	if b == nil {
		return 0
	}
	return b.peakOverdraftBytes.Load()
}

func (b *RunIndexBudget) warnReplayOverdraft(logr *slog.Logger, nowMono time.Duration, source string, shardID uint32, deltaBytes, overdraftBytes int64) {
	if b == nil || overdraftBytes <= 0 {
		return
	}
	shouldLog, consecutive, suppressed := b.overdraftWarn.Fail(nowMono, time.Time{}, ErrIndexFull)
	if !shouldLog {
		return
	}
	defaultLogger(logr).Warn("statestore: run index budget exceeded during recovery/replay",
		"source", source,
		"shard_id", shardID,
		"delta_bytes", deltaBytes,
		"used_bytes", b.UsedBytes(),
		"limit_bytes", b.LimitBytes(),
		"overdraft_bytes", overdraftBytes,
		"consecutive", consecutive,
		"suppressed", suppressed,
	)
}

// reportReplicatedApplyOverdraft counts a follower replicated apply that took
// bytes above the limit and logs an error.  replicated apply has no ceiling,
// so the run index of the node can grow until the process runs out of memory.
func (b *RunIndexBudget) reportReplicatedApplyOverdraft(logr *slog.Logger, nowMono time.Duration, shardID uint32, deltaBytes, overdraftBytes int64) {
	if b == nil || overdraftBytes <= 0 {
		return
	}
	b.replicatedOverdrafts.Add(1)
	shouldLog, consecutive, suppressed := b.replicatedOverdraftWarn.Fail(nowMono, time.Time{}, ErrIndexFull)
	if !shouldLog {
		return
	}
	defaultLogger(logr).Error("statestore: follower replicated apply took run index budget above the limit",
		"source", "replicated_apply",
		"shard_id", shardID,
		"delta_bytes", deltaBytes,
		"used_bytes", b.UsedBytes(),
		"limit_bytes", b.LimitBytes(),
		"overdraft_bytes", overdraftBytes,
		"consecutive", consecutive,
		"suppressed", suppressed,
	)
}

// ReplicatedApplyOverdrafts returns the number of follower replicated applies
// that took run index bytes above the limit.
func (b *RunIndexBudget) ReplicatedApplyOverdrafts() uint64 {
	if b == nil {
		return 0
	}
	return b.replicatedOverdrafts.Load()
}

// ReplicatedApplyOverdraftBytes returns OverdraftBytes after a follower
// replicated apply took bytes above the limit, and zero again after a read
// that finds the budget back within its limit.
func (b *RunIndexBudget) ReplicatedApplyOverdraftBytes() int64 {
	if b == nil {
		return 0
	}
	n := b.replicatedOverdrafts.Load()
	if n == b.replicatedOverdraftsCleared.Load() {
		return 0
	}
	over := b.OverdraftBytes()
	if over > 0 {
		return over
	}
	for {
		cur := b.replicatedOverdraftsCleared.Load()
		if cur >= n || b.replicatedOverdraftsCleared.CompareAndSwap(cur, n) {
			return 0
		}
	}
}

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

// HotHandle returns Loc when the entry contains a hot HeadChunk (TierHot,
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
}

// ReclaimFunc is called when a run's off-heap hot slab chunks are detached and
// ready to be freed (on Delete or Migrate overwrite). Standalone mode frees
// immediately when nil; replication can defer invoking release() until
// Delete.LSN <= committedLSN.
type ReclaimFunc func(runID ulid.ULID, generation uint32, release func())

// isHotTier reports whether tier represents a DRAM-resident hot/delta/flushing
// run tracked in indexSprig.hotSlots.
func isHotTier(tier uint8) bool {
	return tier == TierHot || tier == TierColdWithHotDelta || tier == TierFlushing
}

// indexSprig is a lock-striped partition inside a RunIndex.
type indexSprig struct {
	mu                 lockrank.RWMutex[lockrank.RunSprig]
	owner              *RunIndex
	region             []byte                  // per-sprig anonymous mmap [entries | buckets]
	entries            []RunIndexEntry         // slice into region
	buckets            []uint32                // stores slotIdx+1 (0 = empty), slice into region
	tombMeta           map[uint32]tombSlotMeta // lazy sparse metadata for active TierTombstone slots only
	coldVer            map[uint32]uint32       // lazy sparse coldBlockVer overrides for TierCold slots only
	hotSlots           map[uint32]struct{}     // lazy O(hotRuns) set of slots in {TierHot, TierColdWithHotDelta, TierFlushing}
	earlyTombEvictions atomic.Uint64
	numBuckets         uint32
	bumpSlot           uint32
	freeHead           uint32 // intrusive free list via entries[slot].NextSlot() (NilSlot = empty)
	tombHead           uint32 // oldest tombstone slot (NilSlot = empty)
	tombTail           uint32 // newest tombstone slot (NilSlot = empty)
	initialCap         uint32 // shrink floor for this sprig
	maxCap             uint32 // hard per-sprig ceiling (<= NilSlot - 1)
	slotCap            atomic.Uint32
	liveCount          atomic.Uint32
	tombCount          atomic.Uint32
	hotCount           atomic.Uint32
	earlyTombEvicted   atomic.Bool
	overlay            map[ulid.ULID]*runOverlayChain // lazy per-run overlay chains (occupies [184..192), exact 192B)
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
	HotRuns            int64
	Capacity           int64
	AllocatedBytes     int64
	NumSprigs          int
	MaxSprigUsed       int64
	MaxSprigCapacity   int64
	MaxSprigFillRatio  float64
	EarlyTombEvictions uint64
}

// RunIndexConfig configures a RunIndex constructed via NewRunIndexWithConfig.
type RunIndexConfig struct {
	// MaxRuns is the logical run capacity.
	// When Budget == nil && InitialRuns == 0 (fixed mode), 0 normalizes to
	// DefaultMaxRuns.
	// When Budget != nil || InitialRuns > 0 (growable mode), 0 means uncapped
	// per shard (governed by Budget and the 24-bit per-sprig slot ceiling),
	// while > 0 acts as an optional hard per-shard ceiling.
	MaxRuns int

	// InitialRuns is an optional initial logical run sizing hint in growable
	// mode. When 0 with Budget != nil, defaults to DefaultInitialGrowableMaxRuns
	// (65,536), clamped to MaxRuns when MaxRuns > 0.
	InitialRuns int

	// NumSprigs is the lock-striped sprig count (0 = auto-scaled power of 2;
	// explicit > 0 rounded up to a power of 2).
	NumSprigs int

	// TombstoneTTLSec is the tombstone retention window in seconds
	// (0 = DefaultTombstoneTTLSec).
	TombstoneTTLSec uint32

	// Budget is an optional node-wide shared atomic byte budget.
	Budget *RunIndexBudget

	// AllowInitialOverdraft allows NewRunIndexWithConfig to reserve the
	// initial off-heap footprint via Budget.ReserveAllowOverdraft rather than
	// failing with ErrIndexFull when reopening a persisted shard whose peer
	// shards' recovery temporarily pushed Budget past LimitBytes (or after an
	// operator lowered the budget).
	AllowInitialOverdraft bool

	// PreReservedBytes is an optional count of bytes already reserved against
	// Budget by the caller (e.g., during parallel shard mounting) to be adopted
	// directly by NewRunIndexWithConfig without releasing them back to the
	// shared pool before mmap. Ignored when Budget == nil or == 0.
	PreReservedBytes int64

	// DisarmPreReserved, if non-nil, is invoked once NewRunIndexWithConfig
	// adopts ownership of PreReservedBytes so the caller's deferred rollback
	// becomes a no-op. It is not called if NewRunIndexWithConfig fails before
	// adopting PreReservedBytes; if mmap fails afterward, NewRunIndexWithConfig
	// releases the full adopted footprint itself.
	DisarmPreReserved func()
}

// RunIndex is an off-heap mmap-backed primary index partitioned across
// cache-line-padded lock-striped sprigs. Zero Go heap pointers are held per run.
type RunIndex struct {
	// CanReclaimTombstone is an optional hook consulted before recycling
	// a tombstoned slot (nil = always reclaimable once TTL has elapsed). Must
	// be configured before concurrent index operations begin.
	CanReclaimTombstone func(slotIdx uint32, ent *RunIndexEntry) bool

	closeMu            sync.Mutex
	budget             *RunIndexBudget
	allocatedBytes     atomic.Int64
	initOverdraftBytes int64
	initDeltaBytes     int64
	sprigs             atomic.Pointer[[]indexSprig]
	numSprigs          int
	sprigMask          uint64
	tombstoneTTLSec    uint32
	closed             atomic.Bool
}

type runIndexLayout struct {
	numSprigs         int
	initSlotsPerSprig int
	maxSlotsPerSprig  int
	slotsPerSprig     int // alias for initSlotsPerSprig (backwards-compat with internal tests)
	bucketsPerSprig   int
	regionBytes       int
	totalBytes        int
}

func sprigRegionLayout(slots int) (buckets int, entriesBytes int, regionBytes int, err error) {
	if slots < 4 {
		slots = 4
	}
	if slots > math.MaxInt/2 || uint64(slots) >= uint64(NilSlot) {
		return 0, 0, 0, fmt.Errorf("engine: slotsPerSprig %d overflows bounds", slots)
	}
	// ~1.25x buckets per slot (max load factor ~0.8) with Lemire fast-range
	// reduction, avoiding 2x..4x power-of-2 bucket over-allocation.
	extraBuckets := slots / 4
	if slots > math.MaxInt-extraBuckets {
		return 0, 0, 0, fmt.Errorf("engine: bucketsPerSprig overflows signed int")
	}
	buckets = slots + extraBuckets
	if buckets < 4 {
		buckets = 4
	}
	if uint64(buckets) > math.MaxUint32 {
		return 0, 0, 0, fmt.Errorf("engine: bucketsPerSprig %d overflows uint32", buckets)
	}
	entrySize := int(unsafe.Sizeof(RunIndexEntry{}))
	if slots > math.MaxInt/entrySize || buckets > math.MaxInt/4 {
		return 0, 0, 0, fmt.Errorf("engine: run index sprig mmap size overflow")
	}
	entriesBytes = slots * entrySize
	bucketsBytes := buckets * 4
	if entriesBytes > math.MaxInt-bucketsBytes {
		return 0, 0, 0, fmt.Errorf("engine: run index sprig mmap size overflow")
	}
	rawBytes := entriesBytes + bucketsBytes
	if rawBytes <= 0 || rawBytes > math.MaxInt-4095 {
		return 0, 0, 0, fmt.Errorf("engine: run index sprig mmap size overflow")
	}
	regionBytes = (rawBytes + 4095) &^ 4095
	return buckets, entriesBytes, regionBytes, nil
}

// runIndexMmapFn indirection allows tests to deterministically simulate mmap
// failures during RunIndex construction.
var runIndexMmapFn = mmapAnon

func mapSprigRegion(slots int) (region []byte, entries []RunIndexEntry, buckets []uint32, numBuckets uint32, err error) {
	bCnt, entriesBytes, regionBytes, err := sprigRegionLayout(slots)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	region, err = runIndexMmapFn(regionBytes)
	if err != nil {
		return nil, nil, nil, 0, fmt.Errorf("engine: mmap run index (%d bytes): %w", regionBytes, err)
	}
	entries = unsafe.Slice((*RunIndexEntry)(unsafe.Pointer(&region[0])), slots)
	buckets = unsafe.Slice((*uint32)(unsafe.Pointer(&region[entriesBytes])), bCnt)
	return region, entries, buckets, uint32(bCnt), nil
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

func slotsWithHeadroom(maxRuns, numSprigs int) (int, error) {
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
			return 0, fmt.Errorf("engine: slotsPerSprig %d + headroom %d overflows bounds", slotsPerSprig, headroom)
		}
		slotsPerSprig += headroom
	}
	if slotsPerSprig < 4 {
		slotsPerSprig = 4
	}
	if slotsPerSprig > math.MaxInt/2 || uint64(slotsPerSprig) >= uint64(NilSlot) {
		return 0, fmt.Errorf("engine: slotsPerSprig %d overflows bounds", slotsPerSprig)
	}
	return slotsPerSprig, nil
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

	slotsPerSprig, err := slotsWithHeadroom(maxRuns, numSprigs)
	if err != nil {
		return runIndexLayout{}, err
	}
	bucketsPerSprig, _, regionBytes, err := sprigRegionLayout(slotsPerSprig)
	if err != nil {
		return runIndexLayout{}, err
	}
	if regionBytes > math.MaxInt/numSprigs {
		return runIndexLayout{}, fmt.Errorf("engine: run index mmap size overflow")
	}
	totalBytes := numSprigs * regionBytes

	return runIndexLayout{
		numSprigs:         numSprigs,
		initSlotsPerSprig: slotsPerSprig,
		maxSlotsPerSprig:  slotsPerSprig,
		slotsPerSprig:     slotsPerSprig,
		bucketsPerSprig:   bucketsPerSprig,
		regionBytes:       regionBytes,
		totalBytes:        totalBytes,
	}, nil
}

func computeGrowableRunIndexLayout(maxRuns int, initialRuns int, numSprigs int) (runIndexLayout, error) {
	if numSprigs < 0 || maxRuns < 0 || initialRuns < 0 {
		return runIndexLayout{}, fmt.Errorf("engine: invalid run index bounds (maxRuns=%d, initialRuns=%d, numSprigs=%d)", maxRuns, initialRuns, numSprigs)
	}
	if maxRuns > maxIndexRuns {
		return runIndexLayout{}, fmt.Errorf("engine: maxRuns %d exceeds max %d", maxRuns, maxIndexRuns)
	}
	if initialRuns > maxIndexRuns {
		return runIndexLayout{}, fmt.Errorf("engine: initialRuns %d exceeds max %d", initialRuns, maxIndexRuns)
	}
	if numSprigs == 0 {
		if maxRuns == 0 {
			numSprigs = DefaultIndexSprigs
		} else {
			numSprigs = defaultNumSprigsFor(maxRuns)
		}
	}
	if numSprigs > maxIndexSprigs {
		return runIndexLayout{}, fmt.Errorf("engine: numSprigs %d exceeds max %d", numSprigs, maxIndexSprigs)
	}
	numSprigs = nextPow2(numSprigs)
	if numSprigs == 0 || numSprigs > maxIndexSprigs {
		return runIndexLayout{}, fmt.Errorf("engine: numSprigs %d overflows supported bounds", numSprigs)
	}

	var maxSlotsPerSprig int
	if maxRuns == 0 {
		maxSlotsPerSprig = int(NilSlot - 1)
	} else {
		var err error
		maxSlotsPerSprig, err = slotsWithHeadroom(maxRuns, numSprigs)
		if err != nil {
			return runIndexLayout{}, err
		}
	}

	initRuns := initialRuns
	if initRuns == 0 {
		initRuns = DefaultInitialGrowableMaxRuns
	}
	if maxRuns > 0 && initRuns > maxRuns {
		initRuns = maxRuns
	}
	initSlotsPerSprig := (initRuns-1)/numSprigs + 1
	if initSlotsPerSprig < 4 {
		initSlotsPerSprig = 4
	}
	if initSlotsPerSprig > maxSlotsPerSprig {
		initSlotsPerSprig = maxSlotsPerSprig
	}

	bucketsPerSprig, _, regionBytes, err := sprigRegionLayout(initSlotsPerSprig)
	if err != nil {
		return runIndexLayout{}, err
	}
	if regionBytes > math.MaxInt/numSprigs {
		return runIndexLayout{}, fmt.Errorf("engine: run index mmap size overflow")
	}
	totalBytes := numSprigs * regionBytes

	return runIndexLayout{
		numSprigs:         numSprigs,
		initSlotsPerSprig: initSlotsPerSprig,
		maxSlotsPerSprig:  maxSlotsPerSprig,
		slotsPerSprig:     initSlotsPerSprig,
		bucketsPerSprig:   bucketsPerSprig,
		regionBytes:       regionBytes,
		totalBytes:        totalBytes,
	}, nil
}

// EstimateRunIndexBytes returns the exact off-heap anonymous mmap byte
// footprint of a fixed RunIndex configured with maxRuns (0 = DefaultMaxRuns)
// and numSprigs (0 = auto-scaled power-of-2 in [1, DefaultIndexSprigs]
// targeting ~4096 runs/sprig).
func EstimateRunIndexBytes(maxRuns int, numSprigs int) (int64, error) {
	layout, err := computeRunIndexLayout(maxRuns, numSprigs)
	if err != nil {
		return 0, err
	}
	return int64(layout.totalBytes), nil
}

// EstimateInitialRunIndexBytes returns the initial off-heap anonymous mmap byte
// footprint of a growable RunIndex configured with maxRuns (0 = uncapped per
// shard), initialRuns (0 = DefaultInitialGrowableMaxRuns = 65,536, clamped to
// maxRuns when maxRuns > 0), and numSprigs (0 = auto-scaled).
func EstimateInitialRunIndexBytes(maxRuns, initialRuns, numSprigs int) (int64, error) {
	layout, err := computeGrowableRunIndexLayout(maxRuns, initialRuns, numSprigs)
	if err != nil {
		return 0, err
	}
	return int64(layout.totalBytes), nil
}

// NewRunIndex allocates a fixed-capacity off-heap RunIndex with capacity for at
// least maxRuns entries partitioned across numSprigs (0 = auto-scaled power-of-2
// in [1, DefaultIndexSprigs] targeting ~4096 runs/sprig; explicit > 0 rounded
// up to a power of 2).
func NewRunIndex(maxRuns int, numSprigs int, tombstoneTTLSec uint32) (*RunIndex, error) {
	return NewRunIndexWithConfig(RunIndexConfig{
		MaxRuns:         maxRuns,
		NumSprigs:       numSprigs,
		TombstoneTTLSec: tombstoneTTLSec,
	})
}

// NewRunIndexWithConfig allocates an off-heap RunIndex according to cfg. When
// cfg.Budget != nil or cfg.InitialRuns > 0, each sprig starts small and grows
// independently by doubling on demand up to its cap and shared Budget.
func NewRunIndexWithConfig(cfg RunIndexConfig) (*RunIndex, error) {
	if cfg.InitialRuns < 0 || cfg.PreReservedBytes < 0 {
		return nil, fmt.Errorf("engine: invalid run index bounds (maxRuns=%d, initialRuns=%d, numSprigs=%d, preReserved=%d)",
			cfg.MaxRuns, cfg.InitialRuns, cfg.NumSprigs, cfg.PreReservedBytes)
	}
	var (
		layout runIndexLayout
		err    error
	)
	if cfg.Budget != nil || cfg.InitialRuns > 0 {
		layout, err = computeGrowableRunIndexLayout(cfg.MaxRuns, cfg.InitialRuns, cfg.NumSprigs)
	} else {
		layout, err = computeRunIndexLayout(cfg.MaxRuns, cfg.NumSprigs)
	}
	if err != nil {
		return nil, err
	}

	totalInitBytes := int64(layout.totalBytes)
	var initOverdraftBytes, initDeltaBytes int64
	if cfg.Budget != nil {
		preReserved := cfg.PreReservedBytes
		diff := totalInitBytes - preReserved
		switch {
		case diff > 0:
			if cfg.AllowInitialOverdraft {
				initOverdraftBytes = cfg.Budget.ReserveAllowOverdraft(diff)
				initDeltaBytes = diff
			} else if !cfg.Budget.Reserve(diff) {
				return nil, fmt.Errorf("%w: initial run index (%d bytes) exceeds budget", ErrIndexFull, totalInitBytes)
			}
			if preReserved > 0 && cfg.DisarmPreReserved != nil {
				cfg.DisarmPreReserved()
			}
		case diff == 0:
			if preReserved > 0 && cfg.DisarmPreReserved != nil {
				cfg.DisarmPreReserved()
			}
		default:
			// Caller pre-reserved more than totalInitBytes: adopt ownership
			// first, then release only the excess so reserved bytes never dip
			// below totalInitBytes.
			if cfg.DisarmPreReserved != nil {
				cfg.DisarmPreReserved()
			}
			cfg.Budget.Release(-diff)
		}
	}

	tombstoneTTLSec := cfg.TombstoneTTLSec
	if tombstoneTTLSec == 0 {
		tombstoneTTLSec = DefaultTombstoneTTLSec
	}

	idx := &RunIndex{
		budget:             cfg.Budget,
		initOverdraftBytes: initOverdraftBytes,
		initDeltaBytes:     initDeltaBytes,
		numSprigs:          layout.numSprigs,
		sprigMask:          uint64(layout.numSprigs - 1),
		tombstoneTTLSec:    tombstoneTTLSec,
	}

	sprigs := make([]indexSprig, layout.numSprigs)
	for i := 0; i < layout.numSprigs; i++ {
		region, entries, buckets, numBuckets, mErr := mapSprigRegion(layout.initSlotsPerSprig)
		if mErr != nil {
			for j := 0; j < i; j++ {
				_ = munmapAnon(sprigs[j].region)
			}
			if cfg.Budget != nil {
				cfg.Budget.Release(totalInitBytes)
			}
			return nil, mErr
		}
		sprigs[i] = indexSprig{
			owner:      idx,
			region:     region,
			entries:    entries,
			buckets:    buckets,
			numBuckets: numBuckets,
			freeHead:   NilSlot,
			tombHead:   NilSlot,
			tombTail:   NilSlot,
			initialCap: uint32(layout.initSlotsPerSprig),
			maxCap:     uint32(layout.maxSlotsPerSprig),
		}
		sprigs[i].slotCap.Store(uint32(layout.initSlotsPerSprig))
	}
	idx.allocatedBytes.Store(totalInitBytes)
	idx.sprigs.Store(&sprigs)
	return idx, nil
}

// Budget returns the shared RunIndexBudget attached to idx, or nil.
func (idx *RunIndex) Budget() *RunIndexBudget {
	if idx == nil {
		return nil
	}
	return idx.budget
}

// SoftPressure reports whether idx's shared RunIndexBudget (if any) has reached
// its 85% soft watermark.
func (idx *RunIndex) SoftPressure() bool {
	if idx == nil || idx.budget == nil {
		return false
	}
	return idx.budget.SoftPressure()
}

// Close unmaps all per-sprig off-heap regions after acquiring every sprig's
// write lock so all in-flight operations complete safely, and releases reserved
// bytes back to any attached RunIndexBudget. It is idempotent.
func (idx *RunIndex) Close() error {
	if idx == nil {
		return nil
	}
	idx.closeMu.Lock()
	defer idx.closeMu.Unlock()

	if idx.closed.Load() {
		return nil
	}
	idx.closed.Store(true)

	spPtr := idx.sprigs.Swap(nil)
	var firstErr error
	if spPtr != nil {
		sprigs := *spPtr
		for i := range sprigs {
			sprigs[i].mu.Lock()
			if err := munmapAnon(sprigs[i].region); err != nil && firstErr == nil {
				firstErr = err
			}
			sprigs[i].region = nil
			sprigs[i].entries = nil
			sprigs[i].buckets = nil
			sprigs[i].tombMeta = nil
			sprigs[i].coldVer = nil
			sprigs[i].hotSlots = nil
			sprigs[i].overlay = nil
			sprigs[i].slotCap.Store(0)
			sprigs[i].liveCount.Store(0)
			sprigs[i].tombCount.Store(0)
			sprigs[i].hotCount.Store(0)
			sprigs[i].mu.Unlock()
		}
	}
	if released := idx.allocatedBytes.Swap(0); released > 0 && idx.budget != nil {
		idx.budget.Release(released)
	}
	return firstErr
}

// Reset clears all entries and resets every sprig back to its initialCap floor
// in-place without closing the RunIndex or temporarily releasing/double-counting
// its initial RunIndexBudget reservation. Any grown capacity above initialCap
// is swapped to a fresh initialCap mmap and the surplus bytes are released back
// to any attached RunIndexBudget.
func (idx *RunIndex) Reset() error {
	if idx == nil {
		return nil
	}
	idx.closeMu.Lock()
	defer idx.closeMu.Unlock()

	if idx.closed.Load() {
		return ErrEngineClosed
	}
	spPtr := idx.sprigs.Load()
	if spPtr == nil {
		return ErrEngineClosed
	}
	sprigs := *spPtr

	type mappedInit struct {
		region     []byte
		entries    []RunIndexEntry
		buckets    []uint32
		numBuckets uint32
	}
	var replacements map[int]mappedInit
	var netDelta int64
	for i := range sprigs {
		sp := &sprigs[i]
		sp.mu.Lock()
		needRemap := uint32(len(sp.entries)) != sp.initialCap || len(sp.region) == 0
		initCap := sp.initialCap
		oldLen := int64(len(sp.region))
		sp.mu.Unlock()
		if !needRemap {
			continue
		}
		region, entries, buckets, numBuckets, err := mapSprigRegion(int(initCap))
		if err != nil {
			for _, m := range replacements {
				_ = munmapAnon(m.region)
			}
			return err
		}
		if replacements == nil {
			replacements = make(map[int]mappedInit)
		}
		replacements[i] = mappedInit{
			region:     region,
			entries:    entries,
			buckets:    buckets,
			numBuckets: numBuckets,
		}
		netDelta += int64(len(region)) - oldLen
	}

	if netDelta > 0 && idx.budget != nil {
		if !idx.budget.Reserve(netDelta) {
			for _, m := range replacements {
				_ = munmapAnon(m.region)
			}
			return fmt.Errorf("%w: reset run index (+%d bytes) exceeds budget", ErrIndexFull, netDelta)
		}
	}

	for i := range sprigs {
		sp := &sprigs[i]
		sp.mu.Lock()
		if repl, ok := replacements[i]; ok {
			oldRegion := sp.region
			sp.region = repl.region
			sp.entries = repl.entries
			sp.buckets = repl.buckets
			sp.numBuckets = repl.numBuckets
			if len(oldRegion) > 0 {
				_ = munmapAnon(oldRegion)
			}
		} else {
			clear(sp.region)
		}
		sp.bumpSlot = 0
		sp.freeHead = NilSlot
		sp.tombHead = NilSlot
		sp.tombTail = NilSlot
		sp.tombMeta = nil
		sp.coldVer = nil
		sp.hotSlots = nil
		sp.overlay = nil
		sp.slotCap.Store(sp.initialCap)
		sp.liveCount.Store(0)
		sp.tombCount.Store(0)
		sp.hotCount.Store(0)
		sp.earlyTombEvictions.Store(0)
		sp.earlyTombEvicted.Store(false)
		sp.mu.Unlock()
	}

	if netDelta != 0 {
		idx.allocatedBytes.Add(netDelta)
		if idx.budget != nil && netDelta < 0 {
			idx.budget.Release(-netDelta)
		}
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
		prefaultPages(sprigs[i].region)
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
	var (
		totalLive    int64
		totalTomb    int64
		totalHot     int64
		totalCap     int64
		maxSprigUsed int64
		maxSprigCap  int64
		maxFillRatio float64
		earlyEvict   uint64
	)
	for i := range sprigs {
		live := int64(sprigs[i].liveCount.Load())
		tomb := int64(sprigs[i].tombCount.Load())
		hot := int64(sprigs[i].hotCount.Load())
		capI := int64(sprigs[i].slotCap.Load())
		used := live + tomb
		if capI > 0 && used > capI {
			used = capI
		}
		if used > maxSprigUsed {
			maxSprigUsed = used
		}
		if capI > maxSprigCap {
			maxSprigCap = capI
		}
		if capI > 0 {
			if ratio := float64(used) / float64(capI); ratio > maxFillRatio {
				maxFillRatio = ratio
			}
		}
		totalLive += live
		totalTomb += tomb
		totalHot += hot
		totalCap += capI
		earlyEvict += sprigs[i].earlyTombEvictions.Load()
	}
	return RunIndexStats{
		LiveRuns:           totalLive,
		Tombstones:         totalTomb,
		HotRuns:            totalHot,
		Capacity:           totalCap,
		AllocatedBytes:     idx.allocatedBytes.Load(),
		NumSprigs:          idx.numSprigs,
		MaxSprigUsed:       maxSprigUsed,
		MaxSprigCapacity:   maxSprigCap,
		MaxSprigFillRatio:  maxFillRatio,
		EarlyTombEvictions: earlyEvict,
	}
}

// ShrinkIdleSprigs compacts and halves idle sprigs whose occupancy (live +
// tombstones) has fallen strictly below 25% of current capacity (while above
// their initialCap floor), releasing freed off-heap mmap bytes back to the OS
// and any attached RunIndexBudget. Safe to call concurrently with all index
// operations and Close().
func (idx *RunIndex) ShrinkIdleSprigs() (shrunkSprigs int, freedBytes int64) {
	return idx.ShrinkIdleSprigsAt(0)
}

// ShrinkIdleSprigsAt behaves like ShrinkIdleSprigs, and when nowSec > 0 also
// reclaims expired tombstones on candidate idle sprigs (live < cap/4) or any
// sprig with tombstones while the shared RunIndexBudget is under soft pressure,
// so completely idle post-burst shards release memory without waiting for new
// CreateRecord traffic.
func (idx *RunIndex) ShrinkIdleSprigsAt(nowSec uint32) (shrunkSprigs int, freedBytes int64) {
	if idx == nil || idx.closed.Load() {
		return 0, 0
	}
	spPtr := idx.sprigs.Load()
	if spPtr == nil {
		return 0, 0
	}
	softPressure := idx.SoftPressure()
	sprigs := *spPtr
	for i := range sprigs {
		sp := &sprigs[i]
		curCap := sp.slotCap.Load()
		live := sp.liveCount.Load()
		tomb := sp.tombCount.Load()
		canShrink := curCap > sp.initialCap && live < curCap/4 && (live+tomb < curCap/4 || (nowSec > 0 && tomb > 0))
		reclaimForPressure := nowSec > 0 && softPressure && tomb > 0
		if !canShrink && !reclaimForPressure {
			continue
		}

		sp.mu.Lock()
		if idx.closed.Load() || len(sp.entries) == 0 {
			sp.mu.Unlock()
			return shrunkSprigs, freedBytes
		}
		if nowSec > 0 && sp.tombHead != NilSlot {
			sp.reclaimExpiredLocked(nowSec, idx.tombstoneTTLSec, len(sp.entries), true)
		}
		var (
			freed int64
			ok    bool
		)
		if uint32(len(sp.entries)) > sp.initialCap {
			freed, ok = sp.shrinkLocked()
		}
		sp.mu.Unlock()
		if ok {
			shrunkSprigs++
			freedBytes += freed
		}
	}
	return shrunkSprigs, freedBytes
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
		if len(sp.tombMeta) == 0 {
			sp.tombMeta = nil
		}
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
		if len(sp.coldVer) == 0 {
			sp.coldVer = nil
		}
	}
}

func (sp *indexSprig) markHotLocked(slot uint32) {
	if sp.hotSlots == nil {
		sp.hotSlots = make(map[uint32]struct{})
	}
	sp.hotSlots[slot] = struct{}{}
	sp.hotCount.Store(uint32(len(sp.hotSlots)))
}

func (sp *indexSprig) unmarkHotLocked(slot uint32) {
	if sp.hotSlots != nil {
		delete(sp.hotSlots, slot)
		sp.hotCount.Store(uint32(len(sp.hotSlots)))
		if len(sp.hotSlots) == 0 {
			sp.hotSlots = nil
		}
	}
}

// pushFreeSlotLocked clears per-slot sparse metadata and pushes slot onto the
// sprig's intrusive free list.
func (sp *indexSprig) pushFreeSlotLocked(slot uint32) {
	sp.clearTombMetaLocked(slot)
	sp.clearColdVerOverrideLocked(slot, &sp.entries[slot])
	sp.unmarkHotLocked(slot)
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

func (sp *indexSprig) bucketForID(id ulid.ULID) uint32 {
	return bucketIndex(xxhash.Sum64(id[:]), sp.numBuckets)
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
	sp.unmarkHotLocked(slot)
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

// growTargetLocked returns the slot capacity that the next growLocked maps
// and the RunIndexBudget bytes that it reserves, which are 0 when the growth
// fits in the current 4 KiB pages.  ok is false when the sprig cannot grow.
// the caller must own sp.mu.
func (sp *indexSprig) growTargetLocked() (newCap int, deltaBytes int64, ok bool) {
	curCap := uint32(len(sp.entries))
	if curCap == 0 || curCap >= sp.maxCap {
		return 0, 0, false
	}
	newCap64 := uint64(curCap) * 2
	if newCap64 > uint64(sp.maxCap) {
		newCap64 = uint64(sp.maxCap)
	}
	newCap = int(newCap64)
	if newCap <= int(curCap) {
		return 0, 0, false
	}
	_, _, newRegionBytes, err := sprigRegionLayout(newCap)
	if err != nil {
		return 0, 0, false
	}
	return newCap, int64(newRegionBytes) - int64(len(sp.region)), true
}

// growLocked doubles this sprig's off-heap mmap region (clamped to sp.maxCap)
// when space permits in any attached RunIndexBudget. When allowOverdraft is
// true, budget reservations use ReserveAllowOverdraft so recovery/replay of
// already-committed WAL or cold state never fails with ErrIndexFull. Returns
// whether growth succeeded along with the reserved byte delta and any overdraft
// above Budget.LimitBytes. Existing slot indices, tombMeta, coldVer, hotSlots,
// and tombstone prev/next links stay unchanged.
func (sp *indexSprig) growLocked(allowOverdraft bool) (grown bool, deltaBytes int64, overdraftBytes int64) {
	newCap, deltaBytes, ok := sp.growTargetLocked()
	if !ok {
		return false, 0, 0
	}

	newBucketsCnt, entriesBytes, newRegionBytes, err := sprigRegionLayout(newCap)
	if err != nil {
		return false, 0, 0
	}
	oldRegion := sp.region

	idx := sp.owner
	if idx != nil && idx.budget != nil && deltaBytes > 0 {
		if allowOverdraft {
			overdraftBytes = idx.budget.ReserveAllowOverdraft(deltaBytes)
		} else if !idx.budget.Reserve(deltaBytes) {
			return false, 0, 0
		}
	}

	newRegion, err := mmapAnon(newRegionBytes)
	if err != nil {
		if idx != nil && idx.budget != nil && deltaBytes > 0 {
			idx.budget.Release(deltaBytes)
		}
		return false, 0, 0
	}

	newEntries := unsafe.Slice((*RunIndexEntry)(unsafe.Pointer(&newRegion[0])), newCap)
	newBuckets := unsafe.Slice((*uint32)(unsafe.Pointer(&newRegion[entriesBytes])), newBucketsCnt)

	limit := int(sp.bumpSlot)
	if limit > len(sp.entries) {
		limit = len(sp.entries)
	}
	copy(newEntries[:limit], sp.entries[:limit])

	newNumBuckets := uint32(newBucketsCnt)
	for slot := uint32(0); slot < uint32(limit); slot++ {
		e := &newEntries[slot]
		if e.TierState() == TierEmpty {
			continue
		}
		h := xxhash.Sum64(e.RunID[:])
		b := bucketIndex(h, newNumBuckets)
		oldHead := newBuckets[b]
		if oldHead == 0 {
			e.SetNextSlot(NilSlot)
		} else {
			e.SetNextSlot(oldHead - 1)
		}
		newBuckets[b] = slot + 1
	}

	sp.region = newRegion
	sp.entries = newEntries
	sp.buckets = newBuckets
	sp.numBuckets = newNumBuckets
	sp.slotCap.Store(uint32(newCap))

	if idx != nil && deltaBytes != 0 {
		idx.allocatedBytes.Add(deltaBytes)
	}
	_ = munmapAnon(oldRegion)
	return true, deltaBytes, overdraftBytes
}

// shrinkLocked compacts active entries and halves this sprig's off-heap region
// (down to sp.initialCap) when active occupancy is strictly below 25% of
// current capacity. Returns bytes released and whether a shrink occurred.
func (sp *indexSprig) shrinkLocked() (int64, bool) {
	curCap := uint32(len(sp.entries))
	if curCap <= sp.initialCap {
		return 0, false
	}
	if sp.liveCount.Load()+sp.tombCount.Load() >= curCap/4 {
		return 0, false
	}

	newCap := curCap / 2
	if newCap < sp.initialCap {
		newCap = sp.initialCap
	}
	if newCap >= curCap {
		return 0, false
	}

	limit := sp.bumpSlot
	if limit > curCap {
		limit = curCap
	}
	var activeCount uint32
	for slot := uint32(0); slot < limit; slot++ {
		if sp.entries[slot].TierState() != TierEmpty {
			activeCount++
		}
	}
	if activeCount >= curCap/4 || activeCount > newCap {
		return 0, false
	}

	newRegion, newEntries, newBuckets, newNumBuckets, err := mapSprigRegion(int(newCap))
	if err != nil {
		return 0, false
	}

	remap := make([]uint32, limit)
	var newCount uint32
	for oldSlot := uint32(0); oldSlot < limit; oldSlot++ {
		e := sp.entries[oldSlot]
		if e.TierState() == TierEmpty {
			continue
		}
		newSlot := newCount
		newCount++
		newEntries[newSlot] = e
		remap[oldSlot] = newSlot + 1
	}

	remapSlot := func(old uint32) uint32 {
		if old == NilSlot || old >= limit {
			return NilSlot
		}
		r := remap[old]
		if r == 0 {
			return NilSlot
		}
		return r - 1
	}

	sp.tombHead = remapSlot(sp.tombHead)
	sp.tombTail = remapSlot(sp.tombTail)
	for newSlot := uint32(0); newSlot < newCount; newSlot++ {
		e := &newEntries[newSlot]
		if e.TierState() == TierTombstone {
			if prevEnc := e.tombPrev(); prevEnc != 0 {
				if oldPrev := prevEnc - 1; oldPrev < limit && remap[oldPrev] != 0 {
					e.setTombPrev(remap[oldPrev])
				} else {
					e.setTombPrev(0)
				}
			}
			if nextEnc := e.tombNext(); nextEnc != 0 {
				if oldNext := nextEnc - 1; oldNext < limit && remap[oldNext] != 0 {
					e.setTombNext(remap[oldNext])
				} else {
					e.setTombNext(0)
				}
			}
		}
	}

	if len(sp.tombMeta) > 0 {
		newTM := make(map[uint32]tombSlotMeta, len(sp.tombMeta))
		for oldSlot, m := range sp.tombMeta {
			if oldSlot < limit && remap[oldSlot] != 0 {
				newTM[remap[oldSlot]-1] = m
			}
		}
		if len(newTM) > 0 {
			sp.tombMeta = newTM
		} else {
			sp.tombMeta = nil
		}
	} else {
		sp.tombMeta = nil
	}

	if len(sp.coldVer) > 0 {
		newCV := make(map[uint32]uint32, len(sp.coldVer))
		for oldSlot, v := range sp.coldVer {
			if oldSlot < limit && remap[oldSlot] != 0 {
				newCV[remap[oldSlot]-1] = v
			}
		}
		if len(newCV) > 0 {
			sp.coldVer = newCV
		} else {
			sp.coldVer = nil
		}
	} else {
		sp.coldVer = nil
	}

	if len(sp.hotSlots) > 0 {
		newHS := make(map[uint32]struct{}, len(sp.hotSlots))
		for oldSlot := range sp.hotSlots {
			if oldSlot < limit && remap[oldSlot] != 0 {
				newHS[remap[oldSlot]-1] = struct{}{}
			}
		}
		if len(newHS) > 0 {
			sp.hotSlots = newHS
			sp.hotCount.Store(uint32(len(newHS)))
		} else {
			sp.hotSlots = nil
			sp.hotCount.Store(0)
		}
	} else {
		sp.hotSlots = nil
		sp.hotCount.Store(0)
	}

	for newSlot := uint32(0); newSlot < newCount; newSlot++ {
		e := &newEntries[newSlot]
		h := xxhash.Sum64(e.RunID[:])
		b := bucketIndex(h, newNumBuckets)
		oldHead := newBuckets[b]
		if oldHead == 0 {
			e.SetNextSlot(NilSlot)
		} else {
			e.SetNextSlot(oldHead - 1)
		}
		newBuckets[b] = newSlot + 1
	}

	oldRegion := sp.region
	freed := int64(len(oldRegion)) - int64(len(newRegion))
	sp.region = newRegion
	sp.entries = newEntries
	sp.buckets = newBuckets
	sp.numBuckets = newNumBuckets
	sp.bumpSlot = newCount
	sp.freeHead = NilSlot
	sp.slotCap.Store(newCap)

	idx := sp.owner
	if idx != nil && freed != 0 {
		idx.allocatedBytes.Add(-freed)
		if idx.budget != nil && freed > 0 {
			idx.budget.Release(freed)
		}
	}
	_ = munmapAnon(oldRegion)
	return freed, true
}

// canAllocWithoutGrowLocked reports whether sp has an already-allocated slot
// available on freeHead or below bumpSlot so allocating a slot requires zero
// additional off-heap RunIndexBudget bytes.  the caller locks sp.mu.
func (sp *indexSprig) canAllocWithoutGrowLocked() bool {
	return sp.freeHead != NilSlot || sp.bumpSlot < uint32(len(sp.entries))
}

// allocSlotLockedWithOverdraft allocates a slot in sp.  it reclaims expired
// tombstones first, then grows the sprig, then evicts tombstones inside their
// TTL.  allowOverdraft lets the growth go above the budget, and the call
// returns the grown bytes and the bytes above the limit.
func (sp *indexSprig) allocSlotLockedWithOverdraft(nowSec uint32, ttlSec uint32, allowOverdraft bool) (uint32, int64, int64, error) {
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
		sp.unmarkHotLocked(slot)
		return slot, 0, 0, nil
	}
	if int(sp.bumpSlot) < len(sp.entries) {
		slot := sp.bumpSlot
		sp.bumpSlot++
		sp.entries[slot] = RunIndexEntry{NextAndState: NilSlot}
		sp.clearTombMetaLocked(slot)
		sp.clearColdVerOverrideLocked(slot, &sp.entries[slot])
		sp.unmarkHotLocked(slot)
		return slot, 0, 0, nil
	}
	// Sprig is full and all expired unpinned tombstones have been checked:
	// try doubling this sprig's off-heap mmap before resorting to early
	// within-TTL tombstone eviction.
	if grown, deltaBytes, overdraftBytes := sp.growLocked(allowOverdraft); grown && int(sp.bumpSlot) < len(sp.entries) {
		slot := sp.bumpSlot
		sp.bumpSlot++
		sp.entries[slot] = RunIndexEntry{NextAndState: NilSlot}
		sp.clearTombMetaLocked(slot)
		sp.clearColdVerOverrideLocked(slot, &sp.entries[slot])
		sp.unmarkHotLocked(slot)
		return slot, deltaBytes, overdraftBytes, nil
	}
	// Sprig is completely out of free slots and cannot grow: last-resort
	// eviction of oldest reclaimable tombstones, scanning past >64 pinned
	// entries if needed.
	if sp.tombHead != NilSlot {
		if sp.evictWithinTTLLocked(maxTombForceEvict, true) > 0 {
			slot := sp.freeHead
			sp.freeHead = sp.entries[slot].NextSlot()
			sp.entries[slot] = RunIndexEntry{NextAndState: NilSlot}
			sp.clearTombMetaLocked(slot)
			sp.clearColdVerOverrideLocked(slot, &sp.entries[slot])
			sp.unmarkHotLocked(slot)
			return slot, 0, 0, nil
		}
	}
	return NilSlot, 0, 0, ErrIndexFull
}

// insertNewLocked inserts a freshly allocated slot into its current hash bucket
// chain (recomputing the bucket index against sp.numBuckets so a preceding
// growLocked resize never leaves a stale bucket index) and updates hotSlots.
func (sp *indexSprig) insertNewLocked(_ uint32, slot uint32, entry RunIndexEntry) *RunIndexEntry {
	b := bucketIndex(xxhash.Sum64(entry.RunID[:]), sp.numBuckets)
	oldHead := sp.buckets[b]
	if oldHead == 0 {
		entry.SetNextSlot(NilSlot)
	} else {
		entry.SetNextSlot(oldHead - 1)
	}
	sp.entries[slot] = entry
	sp.buckets[b] = slot + 1
	if isHotTier(entry.TierState()) {
		sp.markHotLocked(slot)
	} else {
		sp.unmarkHotLocked(slot)
	}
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
