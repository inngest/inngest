package engine

import (
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
)

const (
	// DefaultReadyHubBudgetChunk is the default lock-free entry-credit chunk
	// size borrowed from or returned to an ElasticReadyHubBudget on the
	// ReadyHub.mu hot path.
	DefaultReadyHubBudgetChunk = 64
	// DefaultReadyHubBudgetReclaimBatch caps how many entries a single reclaim
	// step evicts under a borrower's ReadyHub.mu so borrower SelectNext tail
	// latency stays low during wake-up and fair-share reclamation.
	DefaultReadyHubBudgetReclaimBatch = 64
	// DefaultReadyHubBudgetPerHubFloor is the default guaranteed per-hub entry
	// floor when ElasticReadyHubBudgetConfig.PerHubFloor is 0 and TotalEntries > 0.
	// Automatically clamped to TotalEntries / registeredHubs whenever
	// PerHubFloor * registeredHubs > TotalEntries.
	DefaultReadyHubBudgetPerHubFloor = 256
	// readyHubBudgetL1GCThreshold is the number of L1 counters transitioning
	// to zero before reclaimLoop is signaled to sweep tombstoned entries from
	// l1Counts off ReadyHub.mu.
	readyHubBudgetL1GCThreshold = 1024
)

// ReadyHubBudget coordinates a node-wide ReadyHub entry cap across multiple
// mounted ReadyHub instances without acquiring any budget mutex under
// ReadyHub.mu.
type ReadyHubBudget interface {
	// TotalEntries returns the node-wide entry cap (0 = unbounded).
	TotalEntries() int64
	// EffectiveFloor returns the guaranteed per-hub entry floor under the
	// current registered hub count.
	EffectiveFloor() int64
	// ChunkSize returns the preferred lock-free credit borrow/return chunk size.
	ChunkSize() int64
	// Register attaches h to this budget. Must not be called while holding h.mu.
	Register(h *ReadyHub)
	// Unregister detaches h from this budget and returns any remaining granted
	// credits to the shared pool. Must not be called while holding h.mu.
	Unregister(h *ReadyHub)
	// TryBorrow attempts a lock-free atomic borrow of entry credits on the
	// ReadyHub.mu hot path. It must never acquire any mutex.
	TryBorrow(h *ReadyHub, curGranted, maxBorrow int64) int64
	// ReturnCredits returns freed entry credits to the shared pool via
	// lock-free atomics. It must never acquire any mutex.
	ReturnCredits(n int64)
}

// ElasticReadyHubBudgetConfig configures a node-wide ElasticReadyHubBudget.
type ElasticReadyHubBudgetConfig struct {
	// TotalEntries is the node-wide entry cap across all registered hubs
	// (0 = unbounded).
	TotalEntries int
	// PerHubFloor is the guaranteed minimum entries per registered hub.
	// When 0 and TotalEntries > 0, defaults to DefaultReadyHubBudgetPerHubFloor.
	// Automatically clamped to TotalEntries / numHubs when
	// PerHubFloor * numHubs > TotalEntries.
	PerHubFloor int
	// MaxEntriesPerL1 caps total ready+deferred entries per L1 tenant across
	// ALL registered hubs on the node (0 = unbounded at node level).
	MaxEntriesPerL1 int
	// ChunkSize is the lock-free borrow/return credit chunk size
	// (default DefaultReadyHubBudgetChunk = 64).
	ChunkSize int
	// ReclaimBatch caps how many entries one reclaim step evicts under a
	// borrower's ReadyHub.mu (default DefaultReadyHubBudgetReclaimBatch = 64).
	ReclaimBatch int
}

// ReadyHubBudgetStats snapshots entry credit accounting and reclamation
// counters for an ElasticReadyHubBudget.
type ReadyHubBudgetStats struct {
	TotalEntries     int64
	UsedEntries      int64
	GrantedEntries   int64
	FreeEntries      int64
	RegisteredHubs   int
	EffectiveFloor   int64
	FairShare        int64
	Reclaims         uint64
	ReclaimedEntries uint64
	BorrowHits       uint64
	BorrowMisses     uint64
}

// ElasticReadyHubBudget manages a node-wide ReadyHub entry budget with a small
// guaranteed floor per active shard, lock-free chunked elastic borrowing of
// idle capacity, zero hoarding by idle shards, fair-share reclamation among
// multiple active hubs, optional node-wide per-L1 tenant caps, and bounded-batch
// reclamation.
//
// Lock ordering:
//   - Hot path under ReadyHub.mu (lockrank.QueueReady) uses pure atomics and
//     sync.Map and never acquires ElasticReadyHubBudget.mu.
//   - Cold/reclaim paths acquire ElasticReadyHubBudget.mu
//     (lockrank.QueueReadyBudget, strictly above QueueReady) only to snapshot
//     or mutate the hub registry, and release it before invoking any ReadyHub
//     method.
type ElasticReadyHubBudget struct {
	totalEntries    int64
	configFloor     int64
	maxEntriesPerL1 int64
	chunkSize       int64
	reclaimBatch    int64

	free            atomic.Int64
	effectiveFloor  atomic.Int64
	activeHubs      atomic.Int64
	floorNeedCount  atomic.Int64
	fairNeedCount   atomic.Int64
	inFlightReclaim atomic.Int64
	zeroL1Count     atomic.Int64

	borrowHits       atomic.Uint64
	borrowMisses     atomic.Uint64
	reclaims         atomic.Uint64
	reclaimedEntries atomic.Uint64

	// l1Counts maps l1GroupKey -> *atomic.Int64 tracking total resident entries
	// per L1 tenant across all registered hubs (lock-free under QueueReady).
	// Lazy cleanup tombstones zero counters via CAS(0, -1) before CompareAndDelete
	// to avoid split-counter ABA races.
	l1Counts sync.Map

	mu   lockrank.Mutex[lockrank.QueueReadyBudget]
	hubs map[*ReadyHub]struct{}

	reclaimCh chan struct{}
	stopCh    chan struct{}
	closed    atomic.Bool
	wg        sync.WaitGroup
}

var _ ReadyHubBudget = (*ElasticReadyHubBudget)(nil)

// NewElasticReadyHubBudget constructs a node-wide elastic ReadyHub entry budget.
// Call Close when shutting down the owning Node (or test) to stop the
// background floor/fair-share reclamation goroutine cleanly.
func NewElasticReadyHubBudget(cfg ElasticReadyHubBudgetConfig) *ElasticReadyHubBudget {
	total := max(int64(0), int64(cfg.TotalEntries))
	chunk := int64(cfg.ChunkSize)
	if chunk <= 0 {
		chunk = DefaultReadyHubBudgetChunk
	}
	if total > 0 && chunk > total {
		chunk = total
	}
	reclaimBatch := int64(cfg.ReclaimBatch)
	if reclaimBatch <= 0 {
		reclaimBatch = DefaultReadyHubBudgetReclaimBatch
	}
	cfgFloor := int64(cfg.PerHubFloor)
	if cfgFloor < 0 {
		cfgFloor = 0
	}
	if cfgFloor == 0 && total > 0 {
		cfgFloor = DefaultReadyHubBudgetPerHubFloor
	}
	if total > 0 && cfgFloor > total {
		cfgFloor = total
	}
	maxPerL1 := max(int64(0), int64(cfg.MaxEntriesPerL1))
	if total > 0 && maxPerL1 > total {
		maxPerL1 = total
	}

	b := &ElasticReadyHubBudget{
		totalEntries:    total,
		configFloor:     cfgFloor,
		maxEntriesPerL1: maxPerL1,
		chunkSize:       chunk,
		reclaimBatch:    reclaimBatch,
		hubs:            make(map[*ReadyHub]struct{}),
	}
	b.free.Store(total)
	if total > 0 {
		b.effectiveFloor.Store(min(cfgFloor, total))
	}
	if total > 0 || maxPerL1 > 0 {
		b.reclaimCh = make(chan struct{}, 1)
		b.stopCh = make(chan struct{})
		b.wg.Add(1)
		go b.reclaimLoop()
	}
	return b
}

// Close stops the background reclamation goroutine and cleans up zero L1
// counters. Safe to call multiple times.
func (b *ElasticReadyHubBudget) Close() {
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

// TotalEntries returns the configured node-wide entry cap (0 = unbounded).
func (b *ElasticReadyHubBudget) TotalEntries() int64 {
	if b == nil {
		return 0
	}
	return b.totalEntries
}

// EffectiveFloor returns the guaranteed per-hub entry floor under the current
// registered hub count. Lock-free.
func (b *ElasticReadyHubBudget) EffectiveFloor() int64 {
	if b == nil || b.totalEntries <= 0 {
		return 0
	}
	return b.effectiveFloor.Load()
}

// FairShare returns the current dynamic fair-share target across active hubs.
// Rebounds immediately as hubs drain to zero or unregister. Lock-free.
func (b *ElasticReadyHubBudget) FairShare() int64 {
	if b == nil || b.totalEntries <= 0 {
		return 0
	}
	floor := b.effectiveFloor.Load()
	active := b.activeHubs.Load()
	if active <= 0 {
		active = 1
	}
	fair := b.totalEntries / active
	if fair < floor {
		fair = floor
	}
	return fair
}

// MaxEntriesPerL1 returns the configured node-wide per-L1 entry cap (0 = unbounded).
func (b *ElasticReadyHubBudget) MaxEntriesPerL1() int64 {
	if b == nil {
		return 0
	}
	return b.maxEntriesPerL1
}

// ChunkSize returns the lock-free borrow/return chunk size.
func (b *ElasticReadyHubBudget) ChunkSize() int64 {
	if b == nil {
		return DefaultReadyHubBudgetChunk
	}
	return b.chunkSize
}

// L1Count returns the current node-wide resident entry count tracked for l1ID
// across all registered hubs (for observability and tests).
func (b *ElasticReadyHubBudget) L1Count(l1ID [16]byte) int64 {
	if b == nil || b.maxEntriesPerL1 <= 0 {
		return 0
	}
	k1 := l1GroupKey{id: l1ID}
	if v, ok := b.l1Counts.Load(k1); ok {
		if n := v.(*atomic.Int64).Load(); n > 0 {
			return n
		}
	}
	return 0
}

func (b *ElasticReadyHubBudget) l1Counter(k1 l1GroupKey) *atomic.Int64 {
	if v, ok := b.l1Counts.Load(k1); ok {
		return v.(*atomic.Int64)
	}
	c := &atomic.Int64{}
	actual, _ := b.l1Counts.LoadOrStore(k1, c)
	return actual.(*atomic.Int64)
}

func (b *ElasticReadyHubBudget) tryAcquireL1(k1 l1GroupKey) bool {
	if b == nil || b.maxEntriesPerL1 <= 0 {
		return true
	}
	for {
		c := b.l1Counter(k1)
		for {
			cur := c.Load()
			if cur < 0 {
				// Counter was tombstoned by lazy GC; remove and retry fresh load.
				b.l1Counts.CompareAndDelete(k1, c)
				break
			}
			if cur >= b.maxEntriesPerL1 {
				return false
			}
			if c.CompareAndSwap(cur, cur+1) {
				return true
			}
		}
	}
}

// addL1 unconditionally adds delta > 0 for an in-place same-L1 replacement
// where a same-L1 victim is about to be evicted under ReadyHub.mu.
func (b *ElasticReadyHubBudget) addL1(k1 l1GroupKey, delta int64) {
	if b == nil || b.maxEntriesPerL1 <= 0 || delta <= 0 {
		return
	}
	for {
		c := b.l1Counter(k1)
		for {
			cur := c.Load()
			if cur < 0 {
				b.l1Counts.CompareAndDelete(k1, c)
				break
			}
			if c.CompareAndSwap(cur, cur+delta) {
				return
			}
		}
	}
}

func (b *ElasticReadyHubBudget) releaseL1(k1 l1GroupKey, n int64) {
	if b == nil || b.maxEntriesPerL1 <= 0 || n <= 0 {
		return
	}
	if v, ok := b.l1Counts.Load(k1); ok {
		if v.(*atomic.Int64).Add(-n) == 0 {
			if b.zeroL1Count.Add(1) >= readyHubBudgetL1GCThreshold {
				b.signalReclaim()
			}
		}
	}
}

func (b *ElasticReadyHubBudget) l1MapLen() int {
	if b == nil {
		return 0
	}
	n := 0
	b.l1Counts.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}

func (b *ElasticReadyHubBudget) gcZeroL1Counters() {
	if b == nil || b.maxEntriesPerL1 <= 0 {
		return
	}
	b.l1Counts.Range(func(k, v any) bool {
		c := v.(*atomic.Int64)
		if c.Load() == 0 && c.CompareAndSwap(0, -1) {
			b.l1Counts.CompareAndDelete(k, c)
		}
		return true
	})
}

// Stats returns a point-in-time snapshot of budget usage and reclamation stats.
// Safe to call concurrently; never acquires any ReadyHub.mu.
func (b *ElasticReadyHubBudget) Stats() ReadyHubBudgetStats {
	if b == nil {
		return ReadyHubBudgetStats{}
	}
	b.mu.Lock()
	regCount := len(b.hubs)
	var used, granted int64
	for h := range b.hubs {
		used += h.entryCount.Load()
		granted += h.budgetGranted.Load()
	}
	floor := b.effectiveFloor.Load()
	fair := b.FairShare()
	b.mu.Unlock()

	return ReadyHubBudgetStats{
		TotalEntries:     b.totalEntries,
		UsedEntries:      used,
		GrantedEntries:   granted,
		FreeEntries:      b.free.Load(),
		RegisteredHubs:   regCount,
		EffectiveFloor:   floor,
		FairShare:        fair,
		Reclaims:         b.reclaims.Load(),
		ReclaimedEntries: b.reclaimedEntries.Load(),
		BorrowHits:       b.borrowHits.Load(),
		BorrowMisses:     b.borrowMisses.Load(),
	}
}

func (b *ElasticReadyHubBudget) hasPendingDemand() bool {
	return b.floorNeedCount.Load() > 0 || b.fairNeedCount.Load() > 0
}

func (b *ElasticReadyHubBudget) recomputeEffectiveFloorLocked() int64 {
	if b.totalEntries <= 0 {
		b.effectiveFloor.Store(0)
		return 0
	}
	n := int64(len(b.hubs))
	if n <= 0 {
		n = 1
	}
	floor := b.configFloor
	if maxFair := b.totalEntries / n; floor > maxFair {
		floor = maxFair
	}
	b.effectiveFloor.Store(floor)
	return floor
}

func (b *ElasticReadyHubBudget) removeHub(h *ReadyHub) {
	b.mu.Lock()
	delete(b.hubs, h)
	b.recomputeEffectiveFloorLocked()
	empty := len(b.hubs) == 0
	b.mu.Unlock()
	if empty {
		b.gcZeroL1Counters()
	}
}

func (b *ElasticReadyHubBudget) snapshotHubs(dst []*ReadyHub) ([]*ReadyHub, int64) {
	b.mu.Lock()
	dst = dst[:0]
	for h := range b.hubs {
		dst = append(dst, h)
	}
	floor := b.effectiveFloor.Load()
	b.mu.Unlock()
	return dst, floor
}

func (b *ElasticReadyHubBudget) signalReclaim() {
	if b.reclaimCh == nil || b.closed.Load() {
		return
	}
	select {
	case b.reclaimCh <- struct{}{}:
	default:
	}
}

func (b *ElasticReadyHubBudget) takeFree(want int64) int64 {
	if want <= 0 {
		return 0
	}
	for {
		avail := b.free.Load()
		if avail <= 0 {
			return 0
		}
		take := min(want, avail)
		if b.free.CompareAndSwap(avail, avail-take) {
			return take
		}
	}
}

func (b *ElasticReadyHubBudget) returnInFlightToFree(n int64) {
	if n <= 0 {
		return
	}
	b.free.Add(n)
	b.inFlightReclaim.Add(-n)
	if b.hasPendingDemand() {
		b.signalReclaim()
	}
}

func (b *ElasticReadyHubBudget) grantInFlightToHub(h *ReadyHub, n int64) int64 {
	if n <= 0 {
		return 0
	}
	var credited int64
	defer func() {
		if rem := n - credited; rem > 0 {
			b.returnInFlightToFree(rem)
		}
	}()
	h.grantBudgetCredits(b, n, &credited)
	if credited > 0 && b.hasPendingDemand() {
		b.signalReclaim()
	}
	return credited
}

// TryBorrow attempts a lock-free atomic borrow of entry credits from the shared
// pool on the ReadyHub.mu hot path. It never acquires ElasticReadyHubBudget.mu.
// When credits are exhausted, it marks h for Priority-1 floor reclamation (if
// below EffectiveFloor) or Priority-2 fair-share reclamation (if below FairShare)
// and wakes the background reclaimer.
func (b *ElasticReadyHubBudget) TryBorrow(h *ReadyHub, curGranted, maxBorrow int64) int64 {
	if b == nil || b.totalEntries <= 0 {
		return 0
	}
	floor := b.effectiveFloor.Load()
	fair := b.FairShare()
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

	// Priority 1: yield freed credits to waking below-floor hubs first.
	floorDemand := b.floorNeedCount.Load() > 0
	if !belowFloor && floorDemand {
		b.borrowMisses.Add(1)
		if belowFair && h != nil {
			h.markNeedsFairLocked(b)
			b.signalReclaim()
		}
		return 0
	}
	// Priority 2: yield freed credits to active hubs climbing toward fairShare.
	fairDemand := b.fairNeedCount.Load() > 0
	if !belowFair && fairDemand {
		b.borrowMisses.Add(1)
		return 0
	}

	want := b.chunkSize
	if belowFloor && floorDemand {
		if toFloor := targetFloor - curGranted; want > toFloor {
			want = toFloor
		}
	} else if belowFair && fairDemand {
		if toFair := targetFair - curGranted; want > toFair {
			want = toFair
		}
	}
	if maxBorrow > 0 && want > maxBorrow {
		want = maxBorrow
	}
	if want <= 0 {
		return 0
	}

	for {
		avail := b.free.Load()
		if avail <= 0 {
			b.borrowMisses.Add(1)
			if h != nil {
				if belowFloor {
					h.markNeedsFloorLocked(b)
					b.signalReclaim()
				} else if belowFair {
					h.markNeedsFairLocked(b)
					b.signalReclaim()
				}
			}
			return 0
		}
		take := min(want, avail)
		if b.free.CompareAndSwap(avail, avail-take) {
			b.borrowHits.Add(1)
			if avail-take == 0 && h != nil {
				if belowFloor && curGranted+take < targetFloor {
					h.markNeedsFloorLocked(b)
					b.signalReclaim()
				} else if belowFair && curGranted+take < targetFair {
					h.markNeedsFairLocked(b)
					b.signalReclaim()
				}
			}
			return take
		}
	}
}

// ReturnCredits returns freed entry credits to the shared free pool via
// lock-free atomics. Never acquires ElasticReadyHubBudget.mu.
func (b *ElasticReadyHubBudget) ReturnCredits(n int64) {
	if b == nil || b.totalEntries <= 0 || n <= 0 {
		return
	}
	b.free.Add(n)
	if b.hasPendingDemand() {
		b.signalReclaim()
	}
}

// Register attaches h to this budget with strictly lazy floors:
//   - An idle hub (0 entries) attaches with granted == 0 and performs zero
//     eager borrowing or eviction from busy shards. Credits are acquired lazily
//     on first demand via TryBorrow / reclaimLoop.
//   - A pre-filled hub (existing > 0 entries) takes free credits first and
//     reclaims at most EffectiveFloor from other hubs, clamping h itself if
//     existing exceeds min(existing, max(free, EffectiveFloor)) so one newly
//     registered pre-filled hub can never evict the rest of the node.
//
// Must NOT be called while holding h.mu.
func (b *ElasticReadyHubBudget) Register(h *ReadyHub) {
	if b == nil || h == nil || h.IsClosed() {
		return
	}

	b.mu.Lock()
	if _, exists := b.hubs[h]; exists {
		b.mu.Unlock()
		return
	}
	b.hubs[h] = struct{}{}
	floor := b.recomputeEffectiveFloorLocked()
	b.mu.Unlock()

	if b.totalEntries <= 0 {
		var credited int64
		if !h.attachBudget(b, 0, &credited) {
			b.removeHub(h)
			return
		}
		b.mu.Lock()
		_, stillReg := b.hubs[h]
		b.mu.Unlock()
		if !stillReg || h.IsClosed() {
			_ = h.detachBudget(b)
			b.removeHub(h)
		}
		return
	}

	var held int64
	var credited int64
	defer func() {
		if rem := held - credited; rem > 0 {
			b.returnInFlightToFree(rem)
		}
	}()

	existing := int64(h.Len())
	if existing > 0 {
		maxGrant := existing
		if maxG := int64(h.MaxEntries()); maxG > 0 && maxGrant > maxG {
			maxGrant = maxG
		}
		if maxGrant > b.totalEntries {
			maxGrant = b.totalEntries
		}
		if taken := b.takeFree(maxGrant); taken > 0 {
			b.inFlightReclaim.Add(taken)
			held += taken
		}
		// Never reclaim more than effectiveFloor for a pre-filled hub; excess
		// entries on h itself are trimmed inside attachBudget.
		reclaimCap := min(maxGrant, floor)
		if held < reclaimCap {
			b.reclaimIntoInFlight(reclaimCap-held, floor, h, &held)
		}
	}

	ok := h.attachBudget(b, held, &credited)
	if !ok {
		b.removeHub(h)
		return
	}

	// Re-check membership under b.mu so a concurrent Unregister(h) racing
	// between initial hub insertion and attachBudget cannot leave h attached
	// while absent from b.hubs.
	b.mu.Lock()
	_, stillReg := b.hubs[h]
	b.mu.Unlock()
	if !stillReg || h.IsClosed() {
		b.Unregister(h)
		return
	}
	if b.hasPendingDemand() {
		b.signalReclaim()
	}
}

// Unregister detaches h from this budget and returns all of its remaining
// granted credits back to the shared pool. Safe to call concurrently with
// h.Close() or multiple times. Must NOT be called while holding h.mu.
func (b *ElasticReadyHubBudget) Unregister(h *ReadyHub) {
	if b == nil || h == nil {
		return
	}
	b.mu.Lock()
	delete(b.hubs, h)
	b.recomputeEffectiveFloorLocked()
	empty := len(b.hubs) == 0
	b.mu.Unlock()

	drained := h.detachBudget(b)
	if drained > 0 && b.totalEntries > 0 {
		b.free.Add(drained)
		if b.hasPendingDemand() {
			b.signalReclaim()
		}
	}
	if empty {
		b.gcZeroL1Counters()
	}
}

// EnsureFloor synchronously ensures h holds at least EffectiveFloor entry
// credits (clamped to h.MaxEntries() if smaller), taking from free credits
// first and reclaiming from over-floor borrowers in bounded steps if needed.
// Must NOT be called while holding h.mu.
func (b *ElasticReadyHubBudget) EnsureFloor(h *ReadyHub) int64 {
	if b == nil || h == nil || b.totalEntries <= 0 {
		return 0
	}
	floor := b.effectiveFloor.Load()
	if maxG := int64(h.MaxEntries()); maxG > 0 && floor > maxG {
		floor = maxG
	}
	cur := h.budgetGranted.Load()
	if cur >= floor {
		h.clearNeedsFloorIfSatisfied(b, floor)
		return cur
	}
	need := floor - cur
	if taken := b.takeFree(need); taken > 0 {
		b.inFlightReclaim.Add(taken)
		accepted := b.grantInFlightToHub(h, taken)
		need -= accepted
		if accepted == 0 {
			return h.budgetGranted.Load()
		}
	}
	if need > 0 {
		b.reclaimFromBorrowersAtCap(need, floor, h, h)
	}
	return h.budgetGranted.Load()
}

// ReclaimFor synchronously reclaims up to need entry credits from over-floor
// borrowers back into the shared free pool in bounded steps (largest borrowers
// first). Must NOT be called while holding any ReadyHub.mu.
func (b *ElasticReadyHubBudget) ReclaimFor(need int64) int64 {
	if b == nil || b.totalEntries <= 0 || need <= 0 {
		return 0
	}
	return b.reclaimFromBorrowersAtCap(need, b.effectiveFloor.Load(), nil, nil)
}

type borrowerCandidate struct {
	hub    *ReadyHub
	excess int64
}

func (b *ElasticReadyHubBudget) reclaimIntoInFlight(need, minDonorFloor int64, exclude *ReadyHub, heldOut *int64) int64 {
	if need <= 0 || b.totalEntries <= 0 {
		return 0
	}
	var (
		hubsBuf   []*ReadyHub
		borrowers []borrowerCandidate
		totalGot  int64
		floor     int64
	)
	for totalGot < need {
		hubsBuf, floor = b.snapshotHubs(hubsBuf)
		donorFloor := max(floor, minDonorFloor)
		borrowers = borrowers[:0]
		for _, h := range hubsBuf {
			if h == exclude || h.IsClosed() {
				continue
			}
			if excess := h.budgetGranted.Load() - donorFloor; excess > 0 {
				borrowers = append(borrowers, borrowerCandidate{hub: h, excess: excess})
			}
		}
		if len(borrowers) == 0 {
			break
		}
		slices.SortFunc(borrowers, func(a, c borrowerCandidate) int {
			if a.excess > c.excess {
				return -1
			}
			if a.excess < c.excess {
				return 1
			}
			return 0
		})
		madeProgress := false
		for _, cand := range borrowers {
			if totalGot >= need {
				break
			}
			remain := need - totalGot
			got := cand.hub.reclaimExcessEntries(b, remain, donorFloor, b.reclaimBatch, heldOut)
			if got <= 0 {
				continue
			}
			madeProgress = true
			totalGot += got
			b.reclaims.Add(1)
			b.reclaimedEntries.Add(uint64(got))
		}
		if !madeProgress {
			break
		}
		if totalGot < need {
			runtime.Gosched()
		}
	}
	return totalGot
}

func (b *ElasticReadyHubBudget) reclaimFromBorrowersAtCap(need, minDonorFloor int64, exclude, targetHub *ReadyHub) int64 {
	if need <= 0 || b.totalEntries <= 0 {
		return 0
	}
	var (
		hubsBuf   []*ReadyHub
		borrowers []borrowerCandidate
		totalGot  int64
		floor     int64
	)
	for totalGot < need {
		if targetHub != nil && targetHub.IsClosed() {
			break
		}
		hubsBuf, floor = b.snapshotHubs(hubsBuf)
		donorFloor := max(floor, minDonorFloor)
		borrowers = borrowers[:0]
		for _, h := range hubsBuf {
			if h == exclude || h == targetHub || h.IsClosed() {
				continue
			}
			if excess := h.budgetGranted.Load() - donorFloor; excess > 0 {
				borrowers = append(borrowers, borrowerCandidate{hub: h, excess: excess})
			}
		}
		if len(borrowers) == 0 {
			break
		}
		slices.SortFunc(borrowers, func(a, c borrowerCandidate) int {
			if a.excess > c.excess {
				return -1
			}
			if a.excess < c.excess {
				return 1
			}
			return 0
		})
		madeProgress := false
		targetClosed := false
		for _, cand := range borrowers {
			if totalGot >= need {
				break
			}
			remain := need - totalGot
			if targetHub != nil {
				targetCap := donorFloor
				if maxG := int64(targetHub.MaxEntries()); maxG > 0 && targetCap > maxG {
					targetCap = maxG
				}
				shortfall := targetCap - targetHub.budgetGranted.Load()
				if shortfall <= 0 {
					if donorFloor <= floor {
						targetHub.clearNeedsFloorIfSatisfied(b, targetCap)
					} else {
						targetHub.clearNeedsFairIfSatisfied(b, targetCap)
					}
					return totalGot
				}
				if remain > shortfall {
					remain = shortfall
				}
			}
			var got int64
			handed := false
			func() {
				defer func() {
					if !handed && got > 0 {
						b.returnInFlightToFree(got)
					}
				}()
				cand.hub.reclaimExcessEntries(b, remain, donorFloor, b.reclaimBatch, &got)
				if got <= 0 {
					return
				}
				madeProgress = true
				b.reclaims.Add(1)
				b.reclaimedEntries.Add(uint64(got))
				if targetHub != nil {
					handed = true
					accepted := b.grantInFlightToHub(targetHub, got)
					totalGot += got
					if accepted == 0 {
						targetClosed = true
					}
				} else {
					handed = true
					b.returnInFlightToFree(got)
					totalGot += got
				}
			}()
			if targetClosed {
				break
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

func (b *ElasticReadyHubBudget) reclaimLoop() {
	defer b.wg.Done()
	var hubsBuf []*ReadyHub
	for {
		select {
		case <-b.stopCh:
			return
		case <-b.reclaimCh:
			if b.totalEntries > 0 {
				hubsBuf = b.serviceDemand(hubsBuf)
			}
			if b.zeroL1Count.Load() >= readyHubBudgetL1GCThreshold {
				b.zeroL1Count.Store(0)
				b.gcZeroL1Counters()
			}
		}
	}
}

func (b *ElasticReadyHubBudget) serviceDemand(hubsBuf []*ReadyHub) []*ReadyHub {
	for !b.closed.Load() {
		var floor int64
		hubsBuf, floor = b.snapshotHubs(hubsBuf)
		fair := b.FairShare()

		anyNeedy := false
		anyProgress := false

		// Priority 1: bring all below-floor demanding hubs up to effectiveFloor.
		for _, h := range hubsBuf {
			if b.closed.Load() {
				return hubsBuf
			}
			if !h.budgetNeedsFloor.Load() {
				continue
			}
			targetFloor := floor
			if maxG := int64(h.MaxEntries()); maxG > 0 && targetFloor > maxG {
				targetFloor = maxG
			}
			cur := h.budgetGranted.Load()
			if cur >= targetFloor {
				h.clearNeedsFloorIfSatisfied(b, targetFloor)
				continue
			}
			anyNeedy = true
			need := targetFloor - cur
			if taken := b.takeFree(need); taken > 0 {
				b.inFlightReclaim.Add(taken)
				accepted := b.grantInFlightToHub(h, taken)
				if accepted > 0 {
					anyProgress = true
					need -= accepted
				} else {
					continue
				}
			}
			if need > 0 {
				if got := b.reclaimFromBorrowersAtCap(need, floor, h, h); got > 0 {
					anyProgress = true
				}
			}
		}

		// Priority 2: bring demanding hubs below fairShare up in demand-driven
		// proportional steps from borrowers strictly above fairShare.
		for _, h := range hubsBuf {
			if b.closed.Load() {
				return hubsBuf
			}
			if !h.budgetNeedsFair.Load() {
				continue
			}
			targetFair := fair
			if maxG := int64(h.MaxEntries()); maxG > 0 && targetFair > maxG {
				targetFair = maxG
			}
			cur := h.budgetGranted.Load()
			if cur >= targetFair {
				h.clearNeedsFairIfSatisfied(b, targetFair)
				continue
			}
			anyNeedy = true
			step := min(targetFair-cur, max(b.chunkSize*4, cur))
			need := step
			if taken := b.takeFree(need); taken > 0 {
				b.inFlightReclaim.Add(taken)
				accepted := b.grantInFlightToHub(h, taken)
				if accepted > 0 {
					anyProgress = true
					need -= accepted
				} else {
					h.clearNeedsFairIfSatisfiedOrHasHeadroom(b, targetFair)
					continue
				}
			}
			if need > 0 {
				if got := b.reclaimFromBorrowersAtCap(need, fair, h, h); got > 0 {
					anyProgress = true
				}
			}
			h.clearNeedsFairIfSatisfiedOrHasHeadroom(b, targetFair)
		}

		if !anyNeedy || !anyProgress || !b.hasPendingDemand() {
			return hubsBuf
		}
	}
	return hubsBuf
}
