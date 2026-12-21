package queuev2

import (
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
)

const (
	// DefaultArenaBudgetChunkBytes is the default lock-free byte-credit chunk
	// size borrowed from or returned to an ElasticArenaBudget on the Arena.mu
	// hot path (1 MiB).
	DefaultArenaBudgetChunkBytes int64 = 1 << 20
	// DefaultArenaFloorBytes is the default guaranteed lazy per-arena floor
	// when ArenaBudgetConfig.PerArenaFloorBytes is 0 and TotalBytes > 0 (4 MiB).
	// Automatically clamped to generalPoolBytes / max(1, registeredArenas).
	DefaultArenaFloorBytes int64 = 4 << 20
	// DefaultArenaHeadroomPercent is the default fraction of TotalBytes
	// reserved strictly for quiet tenants below TenantSoftCapBytes (15%).
	DefaultArenaHeadroomPercent int64 = 15
	// DefaultArenaTenantSoftCapPercent is the default per-L1 tenant threshold
	// above which a tenant cannot draw from ReservedHeadroomBytes (25%).
	DefaultArenaTenantSoftCapPercent int64 = 25
	// DefaultArenaSpillHighWaterRatio is the default general-pool utilization
	// ratio above which SpillNeeded returns true and SpillSignalCallback fires.
	DefaultArenaSpillHighWaterRatio = 0.80
	// arenaBudgetL1GCThreshold is the number of L1 counters reaching zero
	// before reclaimLoop sweeps tombstoned zero counters off Arena.mu.
	arenaBudgetL1GCThreshold = 1024
)

// ArenaEvictor is optionally attached to an Arena (for example by a Partition)
// to spill hot items to cold storage when another arena needs its floor or
// fair share of node-wide arena memory.
//
// Implementations are invoked strictly off ElasticArenaBudget.mu and off
// Arena.mu. They should free up to targetBytes from the associated Arena via
// Arena.Free and return the number of bytes freed.
type ArenaEvictor interface {
	TryReclaimBytes(targetBytes int64) int64
}

// ArenaEvictorFunc adapts a plain function to ArenaEvictor.
type ArenaEvictorFunc func(targetBytes int64) int64

// TryReclaimBytes implements ArenaEvictor.
func (f ArenaEvictorFunc) TryReclaimBytes(targetBytes int64) int64 {
	if f == nil {
		return 0
	}
	return f(targetBytes)
}

// ArenaBudgetConfig configures a node-wide ElasticArenaBudget.
type ArenaBudgetConfig struct {
	// TotalBytes is the node-wide hot arena byte cap across all registered
	// arenas (0 = unbounded).
	TotalBytes int64
	// PerArenaFloorBytes is the guaranteed lazy floor per registered arena.
	// When 0 and TotalBytes > 0, defaults to DefaultArenaFloorBytes (4 MiB).
	// Set < 0 to explicitly disable per-arena floor. Automatically clamped to
	// generalPoolBytes / max(1, len(arenas)).
	PerArenaFloorBytes int64
	// ChunkBytes is the lock-free borrow/return chunk size
	// (default DefaultArenaBudgetChunkBytes = 1 MiB).
	ChunkBytes int64
	// ReservedHeadroomBytes is headroom reserved strictly for quiet tenants
	// below TenantSoftCapBytes. When 0 and TotalBytes > 0, defaults to 15% of
	// TotalBytes. Set < 0 to explicitly disable reserved headroom.
	ReservedHeadroomBytes int64
	// TenantSoftCapBytes is the per-L1 tenant threshold above which that tenant
	// cannot draw from ReservedHeadroomBytes. When 0 and TotalBytes > 0,
	// defaults to 25% of TotalBytes. Set < 0 to disable headroom eligibility.
	TenantSoftCapBytes int64
	// TenantHardCapBytes is an optional absolute node-wide per-L1 byte cap
	// across all registered arenas (0 = unbounded).
	TenantHardCapBytes int64
	// SpillHighWaterRatio is the general-pool utilization ratio in (0, 1] above
	// which SpillNeeded returns true and SpillSignalCallback fires
	// (default DefaultArenaSpillHighWaterRatio = 0.80).
	SpillHighWaterRatio float64
	// SpillSignalCallback is optionally invoked strictly off ElasticArenaBudget.mu
	// and off Arena.mu when general-pool utilization crosses SpillHighWaterRatio
	// or when reserved headroom is tapped. Callers using Partition must note that
	// Arena.Alloc may execute while Partition holds QueueCommit and QueueStripe,
	// so SpillSignalCallback must only signal asynchronously (for example, a
	// non-blocking channel send) and never call back synchronously into Partition.
	SpillSignalCallback func()
}

// ArenaBudgetStats snapshots byte-credit accounting and reclamation counters
// for an ElasticArenaBudget.
type ArenaBudgetStats struct {
	TotalBytes            int64
	GeneralPoolBytes      int64
	ReservedHeadroomBytes int64
	FreeGeneralBytes      int64
	FreeHeadroomBytes     int64
	GrantedGeneralBytes   int64
	UsedGeneralBytes      int64
	UsedHeadroomBytes     int64
	InFlightBytes         int64
	RegisteredArenas      int
	ActiveArenas          int64
	EffectiveFloorBytes   int64
	FairShareBytes        int64
	TenantSoftCapBytes    int64
	TenantHardCapBytes    int64
	BorrowHits            uint64
	BorrowMisses          uint64
	HeadroomHits          uint64
	HeadroomMisses        uint64
	Reclaims              uint64
	ReclaimedBytes        uint64
	SpillSignals          uint64
}

// ElasticArenaBudget manages a node-wide hot arena byte cap with strictly lazy
// per-arena floors, lock-free chunked borrowing of idle capacity, reserved
// headroom for quiet tenants below TenantSoftCapBytes, optional node-wide
// per-L1 hard caps, and off-lock reclamation hooks.
//
// Lock ordering:
//   - Hot path under Arena.mu (lockrank.QueueArena, rank 35) uses pure atomics
//     and sync.Map and never acquires ElasticArenaBudget.mu.
//   - Lifecycle and reclaim paths acquire ElasticArenaBudget.mu
//     (lockrank.QueueArenaBudget, rank 34, strictly above QueueArena) only to
//     snapshot or mutate the arena registry, and release it before invoking any
//     Arena method or ArenaEvictor callback.
type ElasticArenaBudget struct {
	totalBytes            int64
	generalPoolBytes      int64
	reservedHeadroomBytes int64
	configFloorBytes      int64
	chunkBytes            int64
	tenantSoftCapBytes    int64
	tenantHardCapBytes    int64
	spillHighWaterRatio   float64
	spillLowWaterRatio    float64
	spillSignalCallback   func()

	freeGeneralBytes    atomic.Int64
	freeHeadroomBytes   atomic.Int64
	liveGeneralBytes    atomic.Int64
	liveHeadroomBytes   atomic.Int64
	inFlightBytes       atomic.Int64
	effectiveFloorBytes atomic.Int64
	activeArenas        atomic.Int64
	floorNeedCount      atomic.Int64
	fairNeedCount       atomic.Int64
	reclaimActive       atomic.Int64
	zeroL1Count         atomic.Int64
	spillLatched        atomic.Bool

	borrowHits     atomic.Uint64
	borrowMisses   atomic.Uint64
	headroomHits   atomic.Uint64
	headroomMisses atomic.Uint64
	reclaims       atomic.Uint64
	reclaimedBytes atomic.Uint64
	spillSignals   atomic.Uint64

	// l1Bytes maps [16]byte -> *atomic.Int64 tracking total allocated arena
	// bytes per L1 tenant across all registered arenas. Zero counters are
	// tombstoned via CAS(0, -1) before CompareAndDelete to prevent ABA races.
	l1Bytes sync.Map

	mu     lockrank.Mutex[lockrank.QueueArenaBudget]
	arenas map[*Arena]struct{}

	reclaimCh chan struct{}
	stopCh    chan struct{}
	closed    atomic.Bool
	wg        sync.WaitGroup
}

func percentOf(total, pct int64) int64 {
	return (total/100)*pct + ((total%100)*pct)/100
}

// NewElasticArenaBudget constructs a node-wide elastic arena byte budget.
// Call Close when shutting down to stop the background reclamation goroutine.
func NewElasticArenaBudget(cfg ArenaBudgetConfig) *ElasticArenaBudget {
	total := max(int64(0), cfg.TotalBytes)

	var headroom int64
	if total > 0 {
		switch {
		case cfg.ReservedHeadroomBytes < 0:
			headroom = 0
		case cfg.ReservedHeadroomBytes == 0:
			headroom = percentOf(total, DefaultArenaHeadroomPercent)
		default:
			headroom = min(cfg.ReservedHeadroomBytes, total)
		}
	}
	generalPool := total - headroom

	chunk := cfg.ChunkBytes
	if chunk <= 0 {
		chunk = DefaultArenaBudgetChunkBytes
	}
	if generalPool > 0 && chunk > generalPool {
		chunk = generalPool
	}

	var cfgFloor int64
	if generalPool > 0 {
		switch {
		case cfg.PerArenaFloorBytes < 0:
			cfgFloor = 0
		case cfg.PerArenaFloorBytes == 0:
			cfgFloor = min(DefaultArenaFloorBytes, generalPool)
		default:
			cfgFloor = min(cfg.PerArenaFloorBytes, generalPool)
		}
	}

	var softCap int64
	if total > 0 {
		switch {
		case cfg.TenantSoftCapBytes < 0:
			softCap = 0
		case cfg.TenantSoftCapBytes == 0:
			softCap = percentOf(total, DefaultArenaTenantSoftCapPercent)
		default:
			softCap = cfg.TenantSoftCapBytes
		}
	}

	hardCap := max(int64(0), cfg.TenantHardCapBytes)

	highWater := cfg.SpillHighWaterRatio
	if !(highWater > 0 && highWater <= 1) {
		highWater = DefaultArenaSpillHighWaterRatio
	}
	lowWater := max(0.0, highWater-0.10)

	b := &ElasticArenaBudget{
		totalBytes:            total,
		generalPoolBytes:      generalPool,
		reservedHeadroomBytes: headroom,
		configFloorBytes:      cfgFloor,
		chunkBytes:            chunk,
		tenantSoftCapBytes:    softCap,
		tenantHardCapBytes:    hardCap,
		spillHighWaterRatio:   highWater,
		spillLowWaterRatio:    lowWater,
		spillSignalCallback:   cfg.SpillSignalCallback,
		arenas:                make(map[*Arena]struct{}),
	}
	b.freeGeneralBytes.Store(generalPool)
	b.freeHeadroomBytes.Store(headroom)
	if generalPool > 0 {
		b.effectiveFloorBytes.Store(min(cfgFloor, generalPool))
	}
	if total > 0 || hardCap > 0 {
		b.reclaimCh = make(chan struct{}, 1)
		b.stopCh = make(chan struct{})
		b.wg.Add(1)
		go b.reclaimLoop()
	}
	return b
}

// Close stops the background reclamation goroutine and sweeps zero L1 counters.
// Safe to call multiple times.
func (b *ElasticArenaBudget) Close() {
	if b == nil {
		return
	}
	if !b.closed.CompareAndSwap(false, true) {
		return
	}
	if b.stopCh != nil {
		close(b.stopCh)
		b.wg.Wait()
	}
	b.gcZeroL1Counters()
}

// TotalBytes returns the configured node-wide arena byte cap (0 = unbounded).
func (b *ElasticArenaBudget) TotalBytes() int64 {
	if b == nil {
		return 0
	}
	return b.totalBytes
}

// GeneralPoolBytes returns TotalBytes - ReservedHeadroomBytes.
func (b *ElasticArenaBudget) GeneralPoolBytes() int64 {
	if b == nil {
		return 0
	}
	return b.generalPoolBytes
}

// ReservedHeadroomBytes returns the byte capacity reserved for quiet tenants.
func (b *ElasticArenaBudget) ReservedHeadroomBytes() int64 {
	if b == nil {
		return 0
	}
	return b.reservedHeadroomBytes
}

// EffectiveFloorBytes returns the guaranteed per-arena floor under the current
// registered arena count. Lock-free.
func (b *ElasticArenaBudget) EffectiveFloorBytes() int64 {
	if b == nil || b.generalPoolBytes <= 0 {
		return 0
	}
	return b.effectiveFloorBytes.Load()
}

// FairShareBytes returns the current dynamic fair-share target across active
// arenas. Rebounds immediately as arenas drain or unregister. Lock-free.
func (b *ElasticArenaBudget) FairShareBytes() int64 {
	if b == nil || b.generalPoolBytes <= 0 {
		return 0
	}
	floor := b.effectiveFloorBytes.Load()
	active := b.activeArenas.Load()
	if active <= 0 {
		active = 1
	}
	fair := b.generalPoolBytes / active
	if fair < floor {
		fair = floor
	}
	return fair
}

// ChunkBytes returns the lock-free credit borrow/return chunk size.
func (b *ElasticArenaBudget) ChunkBytes() int64 {
	if b == nil {
		return DefaultArenaBudgetChunkBytes
	}
	return b.chunkBytes
}

// TenantSoftCapBytes returns the per-L1 headroom eligibility threshold.
func (b *ElasticArenaBudget) TenantSoftCapBytes() int64 {
	if b == nil {
		return 0
	}
	return b.tenantSoftCapBytes
}

// TenantHardCapBytes returns the configured node-wide per-L1 byte cap
// (0 = unbounded).
func (b *ElasticArenaBudget) TenantHardCapBytes() int64 {
	if b == nil {
		return 0
	}
	return b.tenantHardCapBytes
}

func (b *ElasticArenaBudget) tracksL1() bool {
	return b != nil && (b.totalBytes > 0 || b.tenantHardCapBytes > 0)
}

// L1Bytes returns the current node-wide allocated arena bytes tracked for l1
// across all registered arenas. Lock-free.
func (b *ElasticArenaBudget) L1Bytes(l1 [16]byte) int64 {
	if !b.tracksL1() {
		return 0
	}
	if v, ok := b.l1Bytes.Load(l1); ok {
		if n := v.(*atomic.Int64).Load(); n > 0 {
			return n
		}
	}
	return 0
}

// GeneralPoolPressure returns current general-pool utilization in [0.0, 1.0].
// Lock-free.
func (b *ElasticArenaBudget) GeneralPoolPressure() float64 {
	if b == nil || b.totalBytes <= 0 {
		return 0
	}
	if b.generalPoolBytes <= 0 {
		if b.liveHeadroomBytes.Load() > 0 {
			return 1.0
		}
		return 0
	}
	used := b.liveGeneralBytes.Load()
	if used <= 0 {
		return 0
	}
	if used >= b.generalPoolBytes {
		return 1.0
	}
	return float64(used) / float64(b.generalPoolBytes)
}

// SpillNeeded reports whether node-wide arena pressure has crossed the
// spill high-water mark or tapped reserved headroom. Lock-free.
func (b *ElasticArenaBudget) SpillNeeded() bool {
	if b == nil || b.totalBytes <= 0 {
		return false
	}
	return b.GeneralPoolPressure() >= b.spillHighWaterRatio || b.liveHeadroomBytes.Load() > 0
}

// ShouldSpill reports whether hot items for tenantL1 should be spilled to cold
// storage before hitting ErrArenaFull. Quiet tenants below TenantSoftCapBytes
// are spared while whale tenants above the soft cap are targeted first.
func (b *ElasticArenaBudget) ShouldSpill(tenantL1 [16]byte) bool {
	if b == nil {
		return false
	}
	l1Used := b.L1Bytes(tenantL1)
	if b.tenantHardCapBytes > 0 && float64(l1Used) >= float64(b.tenantHardCapBytes)*b.spillHighWaterRatio {
		return true
	}
	if b.totalBytes <= 0 || !b.SpillNeeded() {
		return false
	}
	if b.tenantSoftCapBytes > 0 {
		return l1Used >= b.tenantSoftCapBytes
	}
	return l1Used > 0
}

func (b *ElasticArenaBudget) checkSpillTrigger() bool {
	if b == nil || b.spillSignalCallback == nil || !b.SpillNeeded() {
		return false
	}
	return b.spillLatched.CompareAndSwap(false, true)
}

func (b *ElasticArenaBudget) maybeResetSpillLatch() {
	if b == nil || !b.spillLatched.Load() {
		return
	}
	if b.liveHeadroomBytes.Load() == 0 && b.GeneralPoolPressure() < b.spillLowWaterRatio {
		b.spillLatched.CompareAndSwap(true, false)
	}
}

func (b *ElasticArenaBudget) notifySpillSignal() {
	if b == nil || b.spillSignalCallback == nil {
		return
	}
	b.spillSignals.Add(1)
	b.spillSignalCallback()
}

func (b *ElasticArenaBudget) l1Counter(l1 [16]byte) *atomic.Int64 {
	if v, ok := b.l1Bytes.Load(l1); ok {
		return v.(*atomic.Int64)
	}
	c := &atomic.Int64{}
	actual, _ := b.l1Bytes.LoadOrStore(l1, c)
	return actual.(*atomic.Int64)
}

// tryReserveL1WithCache reserves delta bytes on l1's atomic counter, using
// cachedCounter if non-nil to avoid sync.Map boxing on the hot path.
func (b *ElasticArenaBudget) tryReserveL1WithCache(l1 [16]byte, cachedCounter *atomic.Int64, delta int64) (*atomic.Int64, int64, bool) {
	if !b.tracksL1() || delta <= 0 {
		return cachedCounter, 0, true
	}
	c := cachedCounter
	for {
		if c == nil {
			c = b.l1Counter(l1)
		}
		for {
			cur := c.Load()
			if cur < 0 {
				b.l1Bytes.CompareAndDelete(l1, c)
				c = nil
				break
			}
			next := cur + delta
			if b.tenantHardCapBytes > 0 && next > b.tenantHardCapBytes {
				return c, cur, false
			}
			if c.CompareAndSwap(cur, next) {
				return c, next, true
			}
		}
	}
}

func (b *ElasticArenaBudget) releaseL1Counter(l1 [16]byte, c *atomic.Int64, n int64) {
	if !b.tracksL1() || n <= 0 {
		return
	}
	if c == nil {
		v, ok := b.l1Bytes.Load(l1)
		if !ok {
			return
		}
		c = v.(*atomic.Int64)
	}
	rem := c.Add(-n)
	assertInvariant(rem >= 0, "elastic arena budget L1 byte counter underflow")
	if rem == 0 {
		if b.zeroL1Count.Add(1) >= arenaBudgetL1GCThreshold {
			b.signalReclaim()
		}
	}
}

func (b *ElasticArenaBudget) gcZeroL1Counters() {
	if !b.tracksL1() {
		return
	}
	b.l1Bytes.Range(func(k, v any) bool {
		c := v.(*atomic.Int64)
		if c.Load() == 0 && c.CompareAndSwap(0, -1) {
			b.l1Bytes.CompareAndDelete(k, c)
		}
		return true
	})
}

func (b *ElasticArenaBudget) hasPendingDemand() bool {
	return b.floorNeedCount.Load() > 0 || b.fairNeedCount.Load() > 0 || b.reclaimActive.Load() > 0
}

func (b *ElasticArenaBudget) signalReclaim() {
	if b.reclaimCh == nil || b.closed.Load() {
		return
	}
	select {
	case b.reclaimCh <- struct{}{}:
	default:
	}
}

func (b *ElasticArenaBudget) recomputeEffectiveFloorLocked() int64 {
	if b.generalPoolBytes <= 0 {
		b.effectiveFloorBytes.Store(0)
		return 0
	}
	n := int64(len(b.arenas))
	if n <= 0 {
		n = 1
	}
	floor := b.configFloorBytes
	if maxFair := b.generalPoolBytes / n; floor > maxFair {
		floor = maxFair
	}
	b.effectiveFloorBytes.Store(floor)
	return floor
}

func (b *ElasticArenaBudget) snapshotArenas(dst []*Arena) ([]*Arena, int64) {
	b.mu.Lock()
	dst = dst[:0]
	for a := range b.arenas {
		dst = append(dst, a)
	}
	floor := b.effectiveFloorBytes.Load()
	b.mu.Unlock()
	return dst, floor
}

func (b *ElasticArenaBudget) takeFreeGeneral(want int64) int64 {
	if want <= 0 {
		return 0
	}
	for {
		avail := b.freeGeneralBytes.Load()
		if avail <= 0 {
			return 0
		}
		take := min(want, avail)
		if b.freeGeneralBytes.CompareAndSwap(avail, avail-take) {
			return take
		}
	}
}

// tryBorrowGeneral attempts a lock-free atomic borrow of at least minNeeded
// general-pool bytes on the Arena.mu hot path. Never acquires
// ElasticArenaBudget.mu and never drains partial bytes below minNeeded.
func (b *ElasticArenaBudget) tryBorrowGeneral(curGranted, minNeeded, maxBorrow int64) int64 {
	if b == nil || b.generalPoolBytes <= 0 || minNeeded <= 0 {
		return 0
	}
	if maxBorrow > 0 && minNeeded > maxBorrow {
		return 0
	}
	floor := b.effectiveFloorBytes.Load()
	fair := b.FairShareBytes()
	targetFloor := floor
	targetFair := fair
	if maxBorrow > 0 {
		capLimit := curGranted + maxBorrow
		if capLimit < targetFloor {
			targetFloor = capLimit
		}
		if capLimit < targetFair {
			targetFair = capLimit
		}
	}
	belowFloor := curGranted < targetFloor
	belowFair := curGranted < targetFair

	// Priority 1: preserve free general credits for waking below-floor arenas.
	floorDemand := b.floorNeedCount.Load()
	fairDemand := b.fairNeedCount.Load()
	var reserve int64
	if !belowFloor && floorDemand > 0 && floor > 0 {
		if floorDemand > b.generalPoolBytes/floor {
			reserve = b.generalPoolBytes
		} else {
			reserve = floorDemand * floor
		}
	} else if !belowFair && fairDemand > 0 && b.chunkBytes > 0 {
		if fairDemand > b.generalPoolBytes/b.chunkBytes {
			reserve = b.generalPoolBytes
		} else {
			reserve = fairDemand * b.chunkBytes
		}
	}

	want := max(b.chunkBytes, minNeeded)
	if belowFloor && floorDemand > 0 {
		if toFloor := targetFloor - curGranted; toFloor >= minNeeded && want > toFloor {
			want = toFloor
		}
	} else if belowFair && fairDemand > 0 {
		if toFair := targetFair - curGranted; toFair >= minNeeded && want > toFair {
			want = toFair
		}
	}
	if maxBorrow > 0 && want > maxBorrow {
		want = maxBorrow
	}

	for {
		avail := b.freeGeneralBytes.Load()
		usable := avail - reserve
		if usable < minNeeded {
			b.borrowMisses.Add(1)
			return 0
		}
		take := min(want, usable)
		if take < minNeeded {
			take = minNeeded
		}
		if b.freeGeneralBytes.CompareAndSwap(avail, avail-take) {
			b.borrowHits.Add(1)
			return take
		}
	}
}

// returnGeneral returns freed general-pool bytes via lock-free atomics.
func (b *ElasticArenaBudget) returnGeneral(n int64) {
	if b == nil || b.generalPoolBytes <= 0 || n <= 0 {
		return
	}
	b.freeGeneralBytes.Add(n)
	if b.hasPendingDemand() {
		b.signalReclaim()
	}
}

// tryTakeHeadroom atomically reserves exact n bytes from ReservedHeadroomBytes.
func (b *ElasticArenaBudget) tryTakeHeadroom(n int64) bool {
	if b == nil || b.reservedHeadroomBytes <= 0 || n <= 0 {
		return false
	}
	for {
		avail := b.freeHeadroomBytes.Load()
		if avail < n {
			b.headroomMisses.Add(1)
			return false
		}
		if b.freeHeadroomBytes.CompareAndSwap(avail, avail-n) {
			b.headroomHits.Add(1)
			return true
		}
	}
}

// returnHeadroom returns freed headroom bytes via lock-free atomics.
func (b *ElasticArenaBudget) returnHeadroom(n int64) {
	if b == nil || b.reservedHeadroomBytes <= 0 || n <= 0 {
		return
	}
	b.freeHeadroomBytes.Add(n)
}

func (b *ElasticArenaBudget) returnInFlightToGeneral(n int64) {
	if n <= 0 {
		return
	}
	b.freeGeneralBytes.Add(n)
	b.inFlightBytes.Add(-n)
	if b.hasPendingDemand() {
		b.signalReclaim()
	}
}

func (b *ElasticArenaBudget) grantInFlightToArena(a *Arena, n int64) int64 {
	if n <= 0 {
		return 0
	}
	var credited int64
	defer func() {
		if rem := n - credited; rem > 0 {
			b.returnInFlightToGeneral(rem)
		}
	}()
	a.grantGeneralCredits(b, n, &credited)
	if credited > 0 && b.hasPendingDemand() {
		b.signalReclaim()
	}
	return credited
}

// Register attaches an empty Arena to this budget with strictly lazy floors:
// an idle arena attaches with 0 granted bytes and triggers zero borrowing or
// eviction from busy arenas. Must not be called while holding a.mu.
func (b *ElasticArenaBudget) Register(a *Arena) {
	if b == nil || a == nil || b.closed.Load() || a.IsClosed() {
		return
	}

	b.mu.Lock()
	if b.closed.Load() || a.IsClosed() {
		b.mu.Unlock()
		return
	}
	if _, exists := b.arenas[a]; exists {
		b.mu.Unlock()
		return
	}
	// Hold QueueArenaBudget (rank 34) across attachBudget (QueueArena, rank 35)
	// so concurrent Register/Unregister/Close cannot leave a orphaned in b.arenas.
	if !a.attachBudget(b) {
		b.mu.Unlock()
		return
	}
	b.arenas[a] = struct{}{}
	b.recomputeEffectiveFloorLocked()
	b.mu.Unlock()
}

// Unregister detaches a from this budget and returns all of its granted
// general credits, headroom credits, and L1 reservations cleanly. Safe to call
// concurrently or multiple times. Must not be called while holding a.mu.
func (b *ElasticArenaBudget) Unregister(a *Arena) {
	if b == nil || a == nil {
		return
	}
	b.mu.Lock()
	delete(b.arenas, a)
	b.recomputeEffectiveFloorLocked()
	drainedGen, drainedHead, liveGen, liveHead := a.detachBudget(b)
	empty := len(b.arenas) == 0
	b.mu.Unlock()

	if b.totalBytes > 0 {
		if liveGen > 0 {
			b.liveGeneralBytes.Add(-liveGen)
		}
		if liveHead > 0 {
			b.liveHeadroomBytes.Add(-liveHead)
		}
	}
	if drainedGen > 0 {
		b.returnGeneral(drainedGen)
	}
	if drainedHead > 0 {
		b.returnHeadroom(drainedHead)
	}
	b.maybeResetSpillLatch()
	if empty {
		b.gcZeroL1Counters()
	}
}

// EnsureFloor synchronously ensures a holds at least EffectiveFloorBytes
// general credits (clamped to a's MaxBytes minus headroom usage if configured),
// taking from freeGeneralBytes first and reclaiming from over-floor arenas if
// needed. Must not be called while holding any Arena.mu.
func (b *ElasticArenaBudget) EnsureFloor(a *Arena) int64 {
	if b == nil || a == nil || b.generalPoolBytes <= 0 {
		return 0
	}
	floor := b.effectiveFloorBytes.Load()
	if a.maxBytes > 0 {
		floor = min(floor, a.generalCapAtomic())
	}
	cur := a.grantedBytes.Load()
	if cur >= floor {
		a.clearNeedsFloorIfSatisfied(b, floor)
		return cur
	}
	need := floor - cur
	if taken := b.takeFreeGeneral(need); taken > 0 {
		b.inFlightBytes.Add(taken)
		accepted := b.grantInFlightToArena(a, taken)
		need -= accepted
		if accepted == 0 {
			return a.grantedBytes.Load()
		}
	}
	if need > 0 {
		b.reclaimFromDonorsAtFloor(need, floor, a, a)
	}
	return a.grantedBytes.Load()
}

// ReclaimFor synchronously reclaims up to needBytes of general credits from
// over-floor arenas back into freeGeneralBytes (largest borrowers first).
// Invokes registered ArenaEvictor callbacks strictly off ElasticArenaBudget.mu
// and off Arena.mu.
func (b *ElasticArenaBudget) ReclaimFor(needBytes int64) int64 {
	if b == nil || b.generalPoolBytes <= 0 || needBytes <= 0 {
		return 0
	}
	b.reclaimActive.Add(1)
	defer b.reclaimActive.Add(-1)
	return b.reclaimFromDonorsAtFloor(needBytes, b.effectiveFloorBytes.Load(), nil, nil)
}

type arenaDonorCandidate struct {
	arena  *Arena
	excess int64
}

func (b *ElasticArenaBudget) reclaimFromDonorsAtFloor(need, minDonorFloor int64, exclude, target *Arena) int64 {
	if need <= 0 || b.generalPoolBytes <= 0 {
		return 0
	}
	var (
		arenasBuf []*Arena
		donors    []arenaDonorCandidate
		totalGot  int64
		floor     int64
	)
	for totalGot < need {
		if target != nil && target.IsClosed() {
			break
		}
		arenasBuf, floor = b.snapshotArenas(arenasBuf)
		donorFloor := max(floor, minDonorFloor)
		donors = donors[:0]
		for _, a := range arenasBuf {
			if a == exclude || a == target || a.IsClosed() {
				continue
			}
			if excess := a.grantedBytes.Load() - donorFloor; excess > 0 {
				donors = append(donors, arenaDonorCandidate{arena: a, excess: excess})
			}
		}
		if len(donors) == 0 {
			break
		}
		slices.SortFunc(donors, func(x, y arenaDonorCandidate) int {
			if x.excess > y.excess {
				return -1
			}
			if x.excess < y.excess {
				return 1
			}
			return 0
		})
		madeProgress := false
		targetClosed := false
		for _, cand := range donors {
			if totalGot >= need {
				break
			}
			remain := need - totalGot
			if target != nil {
				targetCap := donorFloor
				if target.maxBytes > 0 {
					targetCap = min(targetCap, target.generalCapAtomic())
				}
				shortfall := targetCap - target.grantedBytes.Load()
				if shortfall <= 0 {
					if donorFloor <= floor {
						target.clearNeedsFloorIfSatisfied(b, targetCap)
					} else {
						target.clearNeedsFairIfSatisfied(b, targetCap)
					}
					return totalGot
				}
				if remain > shortfall {
					remain = shortfall
				}
			}

			// Step 1: reclaim unused chunk slack immediately without spilling live items.
			gotSlack, slackDrained := b.transferSlackFromDonor(cand.arena, remain, donorFloor, target, &targetClosed)
			if gotSlack > 0 {
				madeProgress = true
				totalGot += gotSlack
				remain -= gotSlack
				b.reclaims.Add(1)
				b.reclaimedBytes.Add(uint64(gotSlack))
			}
			if targetClosed || totalGot >= need || remain <= 0 || (target != nil && gotSlack < slackDrained) {
				if target != nil && gotSlack < slackDrained {
					targetClosed = true
				}
				break
			}

			// Step 2: invoke donor's ArenaEvictor strictly off both locks to spill hot items.
			ev := cand.arena.evictor()
			if ev == nil {
				continue
			}
			donorExcess := cand.arena.grantedBytes.Load() - donorFloor
			if donorExcess <= 0 {
				continue
			}
			evictTarget := min(remain, donorExcess)
			if evictTarget <= 0 {
				continue
			}
			beforeGranted := cand.arena.grantedBytes.Load()
			_ = ev.TryReclaimBytes(evictTarget)

			// Sweep any newly freed slack that remained on donor into freeGeneral or target.
			afterSlack, afterDrained := b.transferSlackFromDonor(cand.arena, remain, donorFloor, target, &targetClosed)
			if afterSlack > 0 {
				madeProgress = true
				totalGot += afterSlack
				remain -= afterSlack
				b.reclaims.Add(1)
				b.reclaimedBytes.Add(uint64(afterSlack))
			}
			if targetClosed || totalGot >= need || remain <= 0 || (target != nil && afterSlack < afterDrained) {
				if target != nil && afterSlack < afterDrained {
					targetClosed = true
				}
				break
			}

			// If donor.Free already returned bytes directly to freeGeneralBytes because
			// hasPendingDemand was true, claim them for target (or count them for ReclaimFor).
			directReturned := max(int64(0), beforeGranted-cand.arena.grantedBytes.Load()-afterDrained)
			if directReturned > 0 {
				if target != nil {
					if taken := b.takeFreeGeneral(min(remain, directReturned)); taken > 0 {
						b.inFlightBytes.Add(taken)
						accepted := b.grantInFlightToArena(target, taken)
						if accepted > 0 {
							madeProgress = true
							totalGot += accepted
							remain -= accepted
							b.reclaims.Add(1)
							b.reclaimedBytes.Add(uint64(accepted))
						}
						if accepted < taken {
							targetClosed = true
							break
						}
					}
				} else {
					madeProgress = true
					totalGot += directReturned
					b.reclaims.Add(1)
					b.reclaimedBytes.Add(uint64(directReturned))
				}
			}
		}
		if !madeProgress || targetClosed {
			break
		}
		if totalGot < need {
			runtime.Gosched()
		}
	}
	return totalGot
}

func (b *ElasticArenaBudget) transferSlackFromDonor(donor *Arena, remain, donorFloor int64, target *Arena, targetClosed *bool) (accepted, drained int64) {
	if remain <= 0 {
		return 0, 0
	}
	var got int64
	handed := false
	defer func() {
		if !handed && got > 0 {
			b.returnInFlightToGeneral(got)
		}
	}()
	donor.reclaimUnusedSlack(b, remain, donorFloor, &got)
	if got <= 0 {
		return 0, 0
	}
	handed = true
	if target != nil {
		acc := b.grantInFlightToArena(target, got)
		if acc == 0 {
			*targetClosed = true
		}
		return acc, got
	}
	b.returnInFlightToGeneral(got)
	return got, got
}

func (b *ElasticArenaBudget) reclaimLoop() {
	defer b.wg.Done()
	var arenasBuf []*Arena
	for {
		select {
		case <-b.stopCh:
			return
		case <-b.reclaimCh:
			if b.generalPoolBytes > 0 {
				arenasBuf = b.serviceDemand(arenasBuf)
			}
			if b.zeroL1Count.Load() >= arenaBudgetL1GCThreshold {
				b.zeroL1Count.Store(0)
				b.gcZeroL1Counters()
			}
		}
	}
}

func (b *ElasticArenaBudget) serviceDemand(arenasBuf []*Arena) []*Arena {
	for !b.closed.Load() {
		var floor int64
		arenasBuf, floor = b.snapshotArenas(arenasBuf)
		fair := b.FairShareBytes()

		anyNeedy := false
		anyProgress := false

		// Priority 1: bring below-floor demanding arenas up to effectiveFloorBytes.
		for _, a := range arenasBuf {
			if b.closed.Load() {
				return arenasBuf
			}
			if !a.needsFloor.Load() {
				continue
			}
			targetFloor := floor
			if a.maxBytes > 0 {
				targetFloor = min(targetFloor, a.generalCapAtomic())
			}
			cur := a.grantedBytes.Load()
			if cur >= targetFloor {
				a.clearNeedsFloorIfSatisfied(b, targetFloor)
				continue
			}
			anyNeedy = true
			need := targetFloor - cur
			if taken := b.takeFreeGeneral(need); taken > 0 {
				b.inFlightBytes.Add(taken)
				accepted := b.grantInFlightToArena(a, taken)
				if accepted > 0 {
					anyProgress = true
					need -= accepted
				} else {
					continue
				}
			}
			if need > 0 {
				if got := b.reclaimFromDonorsAtFloor(need, floor, a, a); got > 0 {
					anyProgress = true
				}
			}
		}

		// Priority 2: bring demanding arenas below fairShareBytes up in bounded steps.
		for _, a := range arenasBuf {
			if b.closed.Load() {
				return arenasBuf
			}
			if !a.needsFair.Load() {
				continue
			}
			targetFair := fair
			if a.maxBytes > 0 {
				targetFair = min(targetFair, a.generalCapAtomic())
			}
			cur := a.grantedBytes.Load()
			if cur >= targetFair {
				a.clearNeedsFairIfSatisfied(b, targetFair)
				continue
			}
			anyNeedy = true
			chunkStep := b.generalPoolBytes
			if b.chunkBytes <= b.generalPoolBytes/4 {
				chunkStep = b.chunkBytes * 4
			}
			step := min(targetFair-cur, max(chunkStep, cur))
			need := step
			if taken := b.takeFreeGeneral(need); taken > 0 {
				b.inFlightBytes.Add(taken)
				accepted := b.grantInFlightToArena(a, taken)
				if accepted > 0 {
					anyProgress = true
					need -= accepted
				} else {
					a.clearNeedsFairIfSatisfiedOrHasSlack(b, targetFair)
					continue
				}
			}
			if need > 0 {
				if got := b.reclaimFromDonorsAtFloor(need, fair, a, a); got > 0 {
					anyProgress = true
				}
			}
			a.clearNeedsFairIfSatisfiedOrHasSlack(b, targetFair)
		}

		if !anyNeedy || !anyProgress || !b.hasPendingDemand() {
			return arenasBuf
		}
	}
	return arenasBuf
}

// Stats returns a point-in-time snapshot of budget usage and reclamation
// counters. Safe to call concurrently; never acquires any Arena.mu.
func (b *ElasticArenaBudget) Stats() ArenaBudgetStats {
	if b == nil {
		return ArenaBudgetStats{}
	}
	b.mu.Lock()
	regCount := len(b.arenas)
	var granted, headroomUsed int64
	for a := range b.arenas {
		granted += a.grantedBytes.Load()
		headroomUsed += a.headroomUsedBytes.Load()
	}
	floor := b.effectiveFloorBytes.Load()
	fair := b.FairShareBytes()
	b.mu.Unlock()

	return ArenaBudgetStats{
		TotalBytes:            b.totalBytes,
		GeneralPoolBytes:      b.generalPoolBytes,
		ReservedHeadroomBytes: b.reservedHeadroomBytes,
		FreeGeneralBytes:      b.freeGeneralBytes.Load(),
		FreeHeadroomBytes:     b.freeHeadroomBytes.Load(),
		GrantedGeneralBytes:   granted,
		UsedGeneralBytes:      b.liveGeneralBytes.Load(),
		UsedHeadroomBytes:     headroomUsed,
		InFlightBytes:         b.inFlightBytes.Load(),
		RegisteredArenas:      regCount,
		ActiveArenas:          b.activeArenas.Load(),
		EffectiveFloorBytes:   floor,
		FairShareBytes:        fair,
		TenantSoftCapBytes:    b.tenantSoftCapBytes,
		TenantHardCapBytes:    b.tenantHardCapBytes,
		BorrowHits:            b.borrowHits.Load(),
		BorrowMisses:          b.borrowMisses.Load(),
		HeadroomHits:          b.headroomHits.Load(),
		HeadroomMisses:        b.headroomMisses.Load(),
		Reclaims:              b.reclaims.Load(),
		ReclaimedBytes:        b.reclaimedBytes.Load(),
		SpillSignals:          b.spillSignals.Load(),
	}
}

// CheckConservation verifies exact byte conservation at a quiescent point:
// freeGeneralBytes + freeHeadroomBytes + sum(arena.grantedBytes) +
// sum(arena.headroomUsedBytes) == TotalBytes, and inFlightBytes == 0.
func (b *ElasticArenaBudget) CheckConservation() error {
	if b == nil || b.totalBytes <= 0 {
		return nil
	}
	st := b.Stats()
	if st.InFlightBytes != 0 {
		return fmt.Errorf("arena budget conservation: inFlightBytes=%d want 0", st.InFlightBytes)
	}
	if st.FreeGeneralBytes < 0 || st.FreeHeadroomBytes < 0 || st.GrantedGeneralBytes < 0 || st.UsedHeadroomBytes < 0 {
		return fmt.Errorf("arena budget conservation: negative counter freeGen=%d freeHead=%d granted=%d headUsed=%d",
			st.FreeGeneralBytes, st.FreeHeadroomBytes, st.GrantedGeneralBytes, st.UsedHeadroomBytes)
	}
	generalSum := st.FreeGeneralBytes + st.GrantedGeneralBytes
	if generalSum != st.GeneralPoolBytes {
		return fmt.Errorf("arena budget general conservation: free(%d)+granted(%d)=%d != generalPool(%d)",
			st.FreeGeneralBytes, st.GrantedGeneralBytes, generalSum, st.GeneralPoolBytes)
	}
	headroomSum := st.FreeHeadroomBytes + st.UsedHeadroomBytes
	if headroomSum != st.ReservedHeadroomBytes {
		return fmt.Errorf("arena budget headroom conservation: free(%d)+used(%d)=%d != reservedHeadroom(%d)",
			st.FreeHeadroomBytes, st.UsedHeadroomBytes, headroomSum, st.ReservedHeadroomBytes)
	}
	totalSum := st.FreeGeneralBytes + st.FreeHeadroomBytes + st.GrantedGeneralBytes + st.UsedHeadroomBytes
	if totalSum != st.TotalBytes {
		return fmt.Errorf("arena budget total conservation: sum=%d != total=%d", totalSum, st.TotalBytes)
	}
	return nil
}
