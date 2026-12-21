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
	// latency stays low during wake-up reclamation.
	DefaultReadyHubBudgetReclaimBatch = 64
	// DefaultReadyHubBudgetPerHubFloor is the default guaranteed per-hub entry
	// floor when ElasticReadyHubBudgetConfig.PerHubFloor is 0 and TotalEntries > 0.
	// Automatically clamped to TotalEntries / registeredHubs whenever
	// PerHubFloor * registeredHubs > TotalEntries.
	DefaultReadyHubBudgetPerHubFloor = 256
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
	Reclaims         uint64
	ReclaimedEntries uint64
	BorrowHits       uint64
	BorrowMisses     uint64
}

// ElasticReadyHubBudget manages a node-wide ReadyHub entry budget with a small
// guaranteed floor per registered shard, lock-free chunked elastic borrowing of
// idle capacity, zero hoarding by idle shards, and bounded-batch reclamation
// when newly mounted or waking shards require their guaranteed floor.
//
// Lock ordering:
//   - Hot path under ReadyHub.mu (lockrank.QueueReady) uses pure atomics and
//     never acquires ElasticReadyHubBudget.mu.
//   - Cold/reclaim paths acquire ElasticReadyHubBudget.mu
//     (lockrank.QueueReadyBudget, strictly above QueueReady) only to snapshot
//     or mutate the hub registry, and release it before invoking any ReadyHub
//     method.
type ElasticReadyHubBudget struct {
	totalEntries int64
	configFloor  int64
	chunkSize    int64
	reclaimBatch int64

	free            atomic.Int64
	effectiveFloor  atomic.Int64
	floorNeedCount  atomic.Int64
	inFlightReclaim atomic.Int64

	borrowHits       atomic.Uint64
	borrowMisses     atomic.Uint64
	reclaims         atomic.Uint64
	reclaimedEntries atomic.Uint64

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
// background floor-reclamation goroutine cleanly.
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

	b := &ElasticReadyHubBudget{
		totalEntries: total,
		configFloor:  cfgFloor,
		chunkSize:    chunk,
		reclaimBatch: reclaimBatch,
		hubs:         make(map[*ReadyHub]struct{}),
	}
	b.free.Store(total)
	if total > 0 {
		b.effectiveFloor.Store(min(cfgFloor, total))
		b.reclaimCh = make(chan struct{}, 1)
		b.stopCh = make(chan struct{})
		b.wg.Add(1)
		go b.reclaimLoop()
	}
	return b
}

// Close stops the background floor-reclamation goroutine. Safe to call multiple
// times.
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

// ChunkSize returns the lock-free borrow/return chunk size.
func (b *ElasticReadyHubBudget) ChunkSize() int64 {
	if b == nil {
		return DefaultReadyHubBudgetChunk
	}
	return b.chunkSize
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
	b.mu.Unlock()

	return ReadyHubBudgetStats{
		TotalEntries:     b.totalEntries,
		UsedEntries:      used,
		GrantedEntries:   granted,
		FreeEntries:      b.free.Load(),
		RegisteredHubs:   regCount,
		EffectiveFloor:   floor,
		Reclaims:         b.reclaims.Load(),
		ReclaimedEntries: b.reclaimedEntries.Load(),
		BorrowHits:       b.borrowHits.Load(),
		BorrowMisses:     b.borrowMisses.Load(),
	}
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
	b.mu.Unlock()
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
	if b.floorNeedCount.Load() > 0 {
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
	if credited > 0 && b.floorNeedCount.Load() > 0 {
		b.signalReclaim()
	}
	return credited
}

// TryBorrow attempts a lock-free atomic borrow of entry credits from the shared
// pool on the ReadyHub.mu hot path. It never acquires ElasticReadyHubBudget.mu.
// When curGranted < EffectiveFloor and free credits are exhausted, it marks h
// as needing its floor and wakes the background reclaimer.
func (b *ElasticReadyHubBudget) TryBorrow(h *ReadyHub, curGranted, maxBorrow int64) int64 {
	if b == nil || b.totalEntries <= 0 {
		return 0
	}
	targetFloor := b.effectiveFloor.Load()
	if maxBorrow > 0 && curGranted+maxBorrow < targetFloor {
		targetFloor = curGranted + maxBorrow
	}
	belowFloor := curGranted < targetFloor

	// Yield newly freed credits to waking below-floor hubs before letting
	// over-floor elastic borrowers expand further.
	floorDemand := b.floorNeedCount.Load() > 0
	if !belowFloor && floorDemand {
		b.borrowMisses.Add(1)
		return 0
	}

	want := b.chunkSize
	if belowFloor && floorDemand {
		if toFloor := targetFloor - curGranted; want > toFloor {
			want = toFloor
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
			if belowFloor && h != nil {
				h.markNeedsFloorLocked(b)
				b.signalReclaim()
			}
			return 0
		}
		take := min(want, avail)
		if b.free.CompareAndSwap(avail, avail-take) {
			b.borrowHits.Add(1)
			if belowFloor && curGranted+take < targetFloor && avail-take == 0 && h != nil {
				h.markNeedsFloorLocked(b)
				b.signalReclaim()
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
	if b.floorNeedCount.Load() > 0 {
		b.signalReclaim()
	}
}

// Register attaches h to this budget. Idle hubs do not hoard credits when the
// shared pool already has at least EffectiveFloor free credits. If the free
// pool has fewer than EffectiveFloor credits because busy shards borrowed idle
// capacity (or if h already holds entries), Register immediately reclaims from
// over-floor borrowers in bounded steps so h starts with its guaranteed floor.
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

	existing := int64(h.Len())
	freeNow := b.free.Load()
	var target int64
	if existing > 0 {
		target = max(existing, floor)
	} else if freeNow < floor {
		target = floor
	}
	if maxG := int64(h.MaxEntries()); maxG > 0 && target > maxG {
		target = maxG
	}

	var held int64
	var credited int64
	defer func() {
		if rem := held - credited; rem > 0 {
			b.returnInFlightToFree(rem)
		}
	}()

	if target > 0 {
		if taken := b.takeFree(target); taken > 0 {
			b.inFlightReclaim.Add(taken)
			held += taken
		}
		if held < target {
			b.reclaimIntoInFlight(target-held, h, &held)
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
	if b.floorNeedCount.Load() > 0 {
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
	b.mu.Unlock()

	drained := h.detachBudget(b)
	if drained > 0 && b.totalEntries > 0 {
		b.free.Add(drained)
		if b.floorNeedCount.Load() > 0 {
			b.signalReclaim()
		}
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
		b.reclaimFromBorrowers(need, h, h)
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
	return b.reclaimFromBorrowers(need, nil, nil)
}

type borrowerCandidate struct {
	hub    *ReadyHub
	excess int64
}

func (b *ElasticReadyHubBudget) reclaimIntoInFlight(need int64, exclude *ReadyHub, heldOut *int64) int64 {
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
		borrowers = borrowers[:0]
		for _, h := range hubsBuf {
			if h == exclude || h.IsClosed() {
				continue
			}
			if excess := h.budgetGranted.Load() - floor; excess > 0 {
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
			got := cand.hub.reclaimExcessEntries(b, remain, floor, b.reclaimBatch, heldOut)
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

func (b *ElasticReadyHubBudget) reclaimFromBorrowers(need int64, exclude, targetHub *ReadyHub) int64 {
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
		borrowers = borrowers[:0]
		for _, h := range hubsBuf {
			if h == exclude || h == targetHub || h.IsClosed() {
				continue
			}
			if excess := h.budgetGranted.Load() - floor; excess > 0 {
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
				targetFloor := floor
				if maxG := int64(targetHub.MaxEntries()); maxG > 0 && targetFloor > maxG {
					targetFloor = maxG
				}
				shortfall := targetFloor - targetHub.budgetGranted.Load()
				if shortfall <= 0 {
					targetHub.clearNeedsFloorIfSatisfied(b, targetFloor)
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
				cand.hub.reclaimExcessEntries(b, remain, floor, b.reclaimBatch, &got)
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
			hubsBuf = b.serviceFloorDemand(hubsBuf)
		}
	}
}

func (b *ElasticReadyHubBudget) serviceFloorDemand(hubsBuf []*ReadyHub) []*ReadyHub {
	for !b.closed.Load() {
		var floor int64
		hubsBuf, floor = b.snapshotHubs(hubsBuf)
		anyNeedy := false
		anyProgress := false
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
				if got := b.reclaimFromBorrowers(need, h, h); got > 0 {
					anyProgress = true
				}
			}
		}
		if !anyNeedy || !anyProgress || b.floorNeedCount.Load() <= 0 {
			return hubsBuf
		}
	}
	return hubsBuf
}
