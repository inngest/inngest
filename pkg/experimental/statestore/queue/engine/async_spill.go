package engine

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// AsyncColdSpillMode controls whether opportunistic Enqueue / CommitLease cold
// spills (> K_hot) execute on the per-Table background asyncSpillWorker or
// synchronously inline via maybeSpillPointer.
type AsyncColdSpillMode uint8

const (
	// AsyncColdSpillAuto (default): enables the background async cold spill
	// worker whenever Cold != nil on a real clock, and falls back to
	// synchronous maybeSpillPointer under a deterministic *sim.SimClock so
	// seeded crash simulations (SimFS.Crash) remain 100% deterministic and
	// never leak or race background spill goroutines across simulated SIGKILL.
	AsyncColdSpillAuto AsyncColdSpillMode = iota
	// AsyncColdSpillEnabled forces the background async cold spill worker on
	// whenever Cold != nil (even under *sim.SimClock, e.g. for async spill tests).
	AsyncColdSpillEnabled
	// AsyncColdSpillDisabled forces synchronous inline maybeSpillPointer spills.
	AsyncColdSpillDisabled
)

func shouldStartAsyncSpill(mode AsyncColdSpillMode, clk sys.Clock) bool {
	switch mode {
	case AsyncColdSpillEnabled:
		return true
	case AsyncColdSpillDisabled:
		return false
	default:
		_, isSim := clk.(*sim.SimClock)
		return !isSim
	}
}

const (
	// defaultAsyncSpillQueueCap caps the number of distinct dirty pointers held
	// in a Table's deduplicated background spill queue. Overflow hints are
	// dropped without blocking foreground Enqueue / CommitLease RPCs because
	// MaintainCold and synchronous reserveArenaCapacity headroom spills cover
	// any unspilled pointers.
	defaultAsyncSpillQueueCap = 4096
	initialAsyncSpillRingCap  = 64

	// asyncSpillMaxHysteresis caps the excess HeadWindow items above effective
	// K_hot accumulated before asyncSpillWorker triggers an opportunistic cold
	// spill. Coalescing 1-item overflows into batches of >= hysteresis avoids
	// spill/refill ping-pong and Pebble write-amplification while keeping
	// HeadWindow overshoot tightly bounded (<= +12.5% of DefaultMaxKHot=512).
	asyncSpillMaxHysteresis = 64

	// maxApplyAsyncSpillPtrsPerBatch bounds distinct hot pointers collected per
	// follower/replicated apply batch for background asyncSpillWorker spilling.
	maxApplyAsyncSpillPtrsPerBatch = 64

	// maxAsyncHeadroomPtrsPerPass bounds how many pointers a single background
	// arena-headroom pass spills before yielding back to asyncSpillWorker's
	// main loop so queued pointer spills, Close(), and RestoreFromCheckpoint()
	// remain responsive.
	maxAsyncHeadroomPtrsPerPass = 64

	// maxAsyncHeadroomFutureBatchesPerPass bounds far-future L0 spill batches
	// per background arena-headroom pass (each batch releases coldGateMu).
	maxAsyncHeadroomFutureBatchesPerPass = 4

	// Exponential cooldown bounds when an async arena-headroom pass reclaims
	// zero or negligible bytes (e.g. when Arena >= 80% is pinned by active
	// inProg leases while persistedCommitLSN advances every ~1 ms).
	asyncHeadroomMinCooldown = 10 * time.Millisecond
	asyncHeadroomMaxCooldown = 250 * time.Millisecond
)

// arenaAsyncHighWaterBytes returns the allocated-byte threshold at which
// proactive background arena-headroom spilling triggers. For arenas >= 4 MiB it
// guarantees at least max(20%, 2 MiB) of runway (clamped to >= 50% of cap);
// for smaller test budgets it triggers at 80%.
func arenaAsyncHighWaterBytes(maxBytes int64) int64 {
	if maxBytes <= 0 {
		return 0
	}
	if maxBytes >= 4<<20 {
		margin := max(maxBytes/5, int64(2<<20))
		return max(maxBytes/2, maxBytes-margin)
	}
	return maxBytes * 4 / 5
}

// arenaAsyncLowWaterBytes returns the target allocated bytes for background
// arena-headroom spilling (65% of cap when high-water is 80%, and always
// strictly below high-water with a ~15-19% hysteresis band).
func arenaAsyncLowWaterBytes(maxBytes int64) int64 {
	if maxBytes <= 0 {
		return 0
	}
	high := arenaAsyncHighWaterBytes(maxBytes)
	low := maxBytes * 13 / 20
	if capLow := high * 13 / 16; capLow < low {
		low = capLow
	}
	return low
}

// arenaAsyncEmergencyWaterBytes returns the allocated-byte threshold (>= 92%
// of maxBytes) at which background headroom spilling is permitted to zero
// pointers (kHot = 0) when AllowZeroMinKHot is enabled or on a follower replica,
// preventing ErrArenaFull without causing ClaimBatch refill thrashing at 80%.
func arenaAsyncEmergencyWaterBytes(maxBytes int64) int64 {
	if maxBytes <= 0 {
		return 0
	}
	high := arenaAsyncHighWaterBytes(maxBytes)
	var em int64
	if maxBytes >= 12<<20 {
		margin := max(maxBytes/12, int64(1<<20))
		em = maxBytes - margin
	} else {
		em = maxBytes * 92 / 100
	}
	if em < high {
		return high
	}
	return em
}

// asyncSpillHysteresis returns the batch hysteresis above effective K_hot
// required before opportunistic async spilling runs. Parked pointers
// (effKHot == 0) and tiny test budgets (effKHot <= 1) return 1 so spilling
// triggers immediately at hw.Len() > effKHot.
func asyncSpillHysteresis(effKHot int) int {
	if effKHot <= 1 {
		return 1
	}
	return min(asyncSpillMaxHysteresis, effKHot/2)
}

// needsAsyncSpillLocked reports whether ps has exceeded effective K_hot by at
// least asyncSpillHysteresis (accounting for pinned provisional reservations,
// matching spillPointerUpToInternalLocked). Caller locks st.mu.
func (t *Table) needsAsyncSpillLocked(ps *pointerState, kHot int) bool {
	if ps == nil || ps.evictPinCount != 0 {
		return false
	}
	effKHot := effectivePointerKHotLocked(ps, kHot)
	threshold := effKHot + asyncSpillHysteresis(effKHot)
	if effKHot > 0 && !ps.parked {
		threshold += int(t.volatileProvCountLocked(ps))
	}
	return ps.hw.Len() >= threshold
}

type asyncSpillEntry struct {
	ptr        queue.PointerKey
	restoreGen uint64
}

type asyncSpillWorkKind uint8

const (
	asyncSpillWorkNone asyncSpillWorkKind = iota
	asyncSpillWorkPointer
	asyncSpillWorkHeadroom
)

type asyncSpillWork struct {
	kind       asyncSpillWorkKind
	ptr        queue.PointerKey
	restoreGen uint64
}

// asyncSpillWorker drains excess HeadWindow items (> K_hot) and proactive
// arena-headroom spills to cold storage asynchronously off foreground RPCs and
// follower runApplier so hot paths are never blocked by LZ4 compression,
// O_DIRECT cold writes, Pebble WriteSpillBatch, or concurrent checkpoint fsyncs
// holding coldGateMu.
//
// Foreground arena pressure safety invariant:
//   - reserveArenaCapacity (table.go), reserveArenaBytes, and the follower
//     ErrArenaFull -> NeedPersistedCommit -> SpillForHeadroom fallback remain
//     fully intact as the hard safety net if a burst outpaces this worker.
//
// Lock ordering invariant:
//   - asyncSpillWorker.mu is a strict leaf mutex: it is NEVER held while
//     calling into Table or acquiring any lockrank mutex (st.mu, coldGateMu,
//     cmu, trackerMu, etc.), and callers never acquire it while holding any
//     Table lock.
type asyncSpillWorker struct {
	tbl      *Table
	capLimit int

	mu             sync.Mutex
	ring           []asyncSpillEntry
	head           int
	tail           int
	count          int
	lastGen        uint64
	queued         map[queue.PointerKey]struct{}
	headroomQueued bool
	headroomGen    uint64
	lastWorkKind   asyncSpillWorkKind
	active         bool
	closed         bool
	idleCond       *sync.Cond

	// Lock-free fast-path coalescing for proactive arena-headroom spill hints.
	headroomPending    atomic.Bool
	headroomPendingGen atomic.Uint64
	// Zero/negligible-progress suppression and monotonic exponential cooldown
	// (preventing stripe-scan storms when Arena >= 80% is pinned by active
	// inProg leases while persistedCommitLSN ticks every ~1 ms).
	noProgressPersistedLSN  atomic.Uint64
	noProgressWasEmergency  atomic.Bool
	headroomCooldownUntilNS atomic.Int64
	headroomCooldownNS      atomic.Int64

	wakeCh chan struct{}
	stopCh chan struct{}
	wg     sync.WaitGroup

	enqueued         atomic.Uint64
	dropped          atomic.Uint64
	headroomEnqueued atomic.Uint64
	headroomSpills   atomic.Uint64
	headroomPasses   atomic.Uint64
}

func newAsyncSpillWorker(tbl *Table, capLimit int) *asyncSpillWorker {
	if capLimit <= 0 {
		capLimit = defaultAsyncSpillQueueCap
	}
	w := &asyncSpillWorker{
		tbl:      tbl,
		capLimit: capLimit,
		lastGen:  tbl.restoreGen.Load(),
		wakeCh:   make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
	}
	w.idleCond = sync.NewCond(&w.mu)
	w.wg.Add(1)
	go w.run()
	return w
}

func (w *asyncSpillWorker) resetHeadroomBackoff() {
	w.noProgressPersistedLSN.Store(0)
	w.noProgressWasEmergency.Store(false)
	w.headroomCooldownUntilNS.Store(0)
	w.headroomCooldownNS.Store(0)
}

func (w *asyncSpillWorker) recordHeadroomCooldown(nowNS int64) {
	next := w.headroomCooldownNS.Load() * 2
	if next < int64(asyncHeadroomMinCooldown) {
		next = int64(asyncHeadroomMinCooldown)
	}
	if next > int64(asyncHeadroomMaxCooldown) {
		next = int64(asyncHeadroomMaxCooldown)
	}
	w.headroomCooldownNS.Store(next)
	w.headroomCooldownUntilNS.Store(nowNS + next)
}

func (w *asyncSpillWorker) clearLocked() {
	hadWork := w.count > 0 || w.headroomQueued
	if w.count > 0 {
		clear(w.queued)
		w.head = 0
		w.tail = 0
		w.count = 0
	}
	w.headroomQueued = false
	w.headroomPending.Store(false)
	w.lastWorkKind = asyncSpillWorkNone
	w.resetHeadroomBackoff()
	if hadWork && !w.active {
		w.idleCond.Broadcast()
	}
}

func (w *asyncSpillWorker) growRingLocked() {
	oldCap := len(w.ring)
	newCap := initialAsyncSpillRingCap
	if oldCap > 0 {
		newCap = oldCap * 2
	}
	if newCap > w.capLimit {
		newCap = w.capLimit
	}
	next := make([]asyncSpillEntry, newCap)
	if w.count > 0 {
		first := copy(next, w.ring[w.head:])
		if first < w.count {
			copy(next[first:], w.ring[:w.count-first])
		}
	}
	w.ring = next
	w.head = 0
	w.tail = w.count
}

func (w *asyncSpillWorker) enqueue(ptr queue.PointerKey, restoreGen uint64) bool {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return false
	}
	// Directional generation check: ignore stale hints from goroutines
	// preempted across RestoreFromCheckpoint so they can never wipe live
	// post-restore hints; only clear & advance on a strictly newer generation.
	if restoreGen < w.lastGen {
		w.mu.Unlock()
		return false
	}
	if restoreGen > w.lastGen {
		w.clearLocked()
		w.lastGen = restoreGen
	}
	if _, dup := w.queued[ptr]; dup {
		w.mu.Unlock()
		return false
	}
	if w.count >= w.capLimit {
		w.dropped.Add(1)
		w.mu.Unlock()
		return false
	}
	if w.count == len(w.ring) {
		w.growRingLocked()
	}
	if w.queued == nil {
		w.queued = make(map[queue.PointerKey]struct{}, min(initialAsyncSpillRingCap, w.capLimit))
	}
	w.ring[w.tail] = asyncSpillEntry{ptr: ptr, restoreGen: restoreGen}
	w.tail = (w.tail + 1) % len(w.ring)
	w.count++
	w.queued[ptr] = struct{}{}
	w.enqueued.Add(1)
	w.mu.Unlock()

	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
	return true
}

func (w *asyncSpillWorker) scheduleHeadroom(restoreGen uint64) bool {
	if w.tbl != nil && restoreGen < w.tbl.restoreGen.Load() {
		return false
	}
	if w.headroomPending.Load() && w.headroomPendingGen.Load() == restoreGen {
		return false
	}
	w.mu.Lock()
	if w.closed || restoreGen < w.lastGen || (w.tbl != nil && restoreGen < w.tbl.restoreGen.Load()) {
		w.mu.Unlock()
		return false
	}
	if restoreGen > w.lastGen {
		w.clearLocked()
		w.lastGen = restoreGen
	}
	if w.headroomQueued && w.headroomGen == restoreGen {
		w.mu.Unlock()
		return false
	}
	w.headroomQueued = true
	w.headroomGen = restoreGen
	w.headroomPendingGen.Store(restoreGen)
	w.headroomPending.Store(true)
	w.headroomEnqueued.Add(1)
	w.mu.Unlock()

	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
	return true
}

func (w *asyncSpillWorker) popNext() (work asyncSpillWork, ok bool, closed bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return asyncSpillWork{}, false, true
	}
	// Prioritize arena-headroom reclamation ahead of per-pointer spills on a
	// fresh burst, while alternating when self-rescheduling so queued pointer
	// spills in w.ring are never starved.
	if w.headroomQueued && (w.count == 0 || w.lastWorkKind != asyncSpillWorkHeadroom) {
		gen := w.headroomGen
		w.headroomQueued = false
		w.headroomPending.Store(false)
		w.active = true
		w.lastWorkKind = asyncSpillWorkHeadroom
		return asyncSpillWork{kind: asyncSpillWorkHeadroom, restoreGen: gen}, true, false
	}
	if w.count == 0 {
		return asyncSpillWork{}, false, false
	}
	entry := w.ring[w.head]
	w.head = (w.head + 1) % len(w.ring)
	w.count--
	delete(w.queued, entry.ptr)
	w.active = true
	w.lastWorkKind = asyncSpillWorkPointer
	return asyncSpillWork{kind: asyncSpillWorkPointer, ptr: entry.ptr, restoreGen: entry.restoreGen}, true, false
}

func (w *asyncSpillWorker) finishOne() {
	w.mu.Lock()
	w.active = false
	if (w.count == 0 && !w.headroomQueued) || w.closed {
		w.idleCond.Broadcast()
	}
	w.mu.Unlock()
}

// runOne executes a single popped spill hint with a deferred finishOne so
// w.active can never stay stuck true if a panic occurs and is recovered.
func (w *asyncSpillWorker) runOne(work asyncSpillWork) {
	defer w.finishOne()
	if !w.tbl.closed.Load() && w.tbl.restoreGen.Load() == work.restoreGen {
		switch work.kind {
		case asyncSpillWorkPointer:
			w.tbl.spillPointerAsync(work.ptr, work.restoreGen)
		case asyncSpillWorkHeadroom:
			w.tbl.spillForArenaHeadroomAsync(work.restoreGen)
		}
	}
}

func (w *asyncSpillWorker) run() {
	defer w.wg.Done()
	for {
		work, ok, closed := w.popNext()
		if closed {
			return
		}
		if ok {
			w.runOne(work)
			continue
		}
		select {
		case <-w.stopCh:
			return
		case <-w.wakeCh:
		}
	}
}

func (w *asyncSpillWorker) drain() {
	w.mu.Lock()
	for !w.closed && (w.count > 0 || w.headroomQueued || w.active) {
		w.idleCond.Wait()
	}
	for w.active {
		w.idleCond.Wait()
	}
	w.mu.Unlock()
}

// beginStop signals the worker to stop and discards queued hints without
// blocking. Callers must pair it with waitStopped strictly off Table locks.
func (w *asyncSpillWorker) beginStop() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	w.clearLocked()
	w.idleCond.Broadcast()
	close(w.stopCh)
	w.mu.Unlock()
}

func (w *asyncSpillWorker) waitStopped() {
	w.wg.Wait()
}

// scheduleAsyncSpill enqueues ptr for deduplicated background cold spilling if
// cold storage is enabled, committed items are persisted, and ptr's HeadWindow
// currently exceeds effective K_hot. When the async worker is disabled (e.g.
// under deterministic *sim.SimClock or AsyncColdSpillDisabled), falls back to
// synchronous maybeSpillPointer. Never blocks foreground RPCs on cold I/O or
// coldGateMu when the async worker is enabled.
func (t *Table) scheduleAsyncSpill(ptr queue.PointerKey) {
	if t.cold == nil || t.closed.Load() {
		return
	}
	if t.asyncSpill == nil {
		t.maybeSpillPointer(ptr)
		return
	}
	if t.persistedCommitLSN.Load() == 0 {
		return
	}
	// Capture restoreGen BEFORE inspecting st.ptrs so a pre-restore needSpill
	// observation can never be stamped with a post-restore generation.
	restoreGen := t.restoreGen.Load()
	kHot := t.AdaptiveKHot()
	// Fast path: skip the async spill queue completely until HeadWindow exceeds
	// effective K_hot by at least asyncSpillHysteresis.
	st := t.stripeOf(ptr)
	st.mu.Lock()
	needSpill := t.needsAsyncSpillLocked(st.ptrs[ptr], kHot)
	st.mu.Unlock()
	if !needSpill {
		return
	}
	t.asyncSpill.enqueue(ptr, restoreGen)
}

// spillPointerAsync performs a background cold spill for ptr on behalf of
// asyncSpillWorker. Unlike maybeSpillPointer (which uses coldGateMu.TryLock so
// synchronous callers never block on checkpoint fsyncs), the background worker
// waits on coldGateMu.Lock so spills queued during an active checkpoint execute
// immediately once coldGateMu is released.
func (t *Table) spillPointerAsync(ptr queue.PointerKey, restoreGen uint64) {
	if t.cold == nil || t.closed.Load() || t.restoreGen.Load() != restoreGen {
		return
	}
	if t.persistedCommitLSN.Load() == 0 {
		return
	}
	kHot := t.AdaptiveKHot()
	st := t.stripeOf(ptr)
	st.mu.Lock()
	needSpill := t.needsAsyncSpillLocked(st.ptrs[ptr], kHot)
	st.mu.Unlock()
	if !needSpill {
		return
	}

	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	if t.closed.Load() || t.restoreGen.Load() != restoreGen {
		return
	}
	if t.persistedCommitLSN.Load() == 0 {
		return
	}
	kHot = t.AdaptiveKHot()
	t.drainPendingColdOpsUnderGateLocked()
	// Pass math.MaxUint64 so spillPointerUpToInternalLocked samples the latest
	// persistedCommitLSN AFTER locking st.mu, preventing a concurrent Enqueue's
	// newly persisted tail item from being skipped in favor of an earlier head item.
	_ = t.spillPointerUpToLocked(ptr, kHot, math.MaxUint64)
}

// DrainAsyncSpills waits until all queued and in-flight background cold spills
// on this Table have completed (or the Table is closed). No-op when no async
// spill worker is active. Callers must not hold any Table lock.
func (t *Table) DrainAsyncSpills() {
	if t == nil || t.asyncSpill == nil {
		return
	}
	t.asyncSpill.drain()
}

// recordApplyAsyncSpillPtrLocked buffers a hot pointer observed exceeding
// needsAsyncSpillLocked during replicated/follower apply. Caller locks cmu.
func (t *Table) recordApplyAsyncSpillPtrLocked(ptr queue.PointerKey) {
	if len(t.applyAsyncSpillPtrs) >= maxApplyAsyncSpillPtrsPerBatch {
		return
	}
	for i := range t.applyAsyncSpillPtrs {
		if t.applyAsyncSpillPtrs[i] == ptr {
			return
		}
	}
	t.applyAsyncSpillPtrs = append(t.applyAsyncSpillPtrs, ptr)
}

// takeApplyAsyncSpillPtrsLocked detaches any buffered follower async spill
// pointers along with the current restoreGen before cmu is released.
func (t *Table) takeApplyAsyncSpillPtrsLocked() ([]queue.PointerKey, uint64) {
	if len(t.applyAsyncSpillPtrs) == 0 {
		return nil, 0
	}
	ptrs := t.applyAsyncSpillPtrs
	t.applyAsyncSpillPtrs = nil
	return ptrs, t.restoreGen.Load()
}

// enqueueApplyAsyncSpills submits pointers collected during replicated/follower
// apply to asyncSpillWorker strictly off all Table locks.
func (t *Table) enqueueApplyAsyncSpills(ptrs []queue.PointerKey, restoreGen uint64) {
	if len(ptrs) == 0 || t.asyncSpill == nil || t.closed.Load() {
		return
	}
	if t.restoreGen.Load() != restoreGen || t.persistedCommitLSN.Load() == 0 {
		return
	}
	for _, ptr := range ptrs {
		t.asyncSpill.enqueue(ptr, restoreGen)
	}
}

func (t *Table) isFollowerReplica() bool {
	if sl, ok := t.log.(*ShardLogAdapter); ok {
		if rt := sl.runtime(); rt != nil {
			return rt.ReplicaOnly()
		}
	}
	return false
}

// maybeScheduleAsyncArenaHeadroomSpill triggers a coalesced background
// arena-headroom spill when allocated Arena bytes cross the high-water mark
// and persisted commits are available to spill. Lock-free on the common path
// (< high-water or already queued); callers must not hold any Table lock.
func (t *Table) maybeScheduleAsyncArenaHeadroomSpill() {
	if t.asyncSpill == nil || t.cold == nil || t.closed.Load() {
		return
	}
	maxBytes := t.arena.MaxBytes()
	if maxBytes <= 0 {
		return
	}
	alloc := t.arena.AllocatedBytes()
	if alloc < arenaAsyncHighWaterBytes(maxBytes) {
		return
	}
	persisted := t.persistedCommitLSN.Load()
	if persisted == 0 {
		return
	}
	// Allow a one-shot bypass of gentle-tier backoff if Arena crossed into the
	// emergency watermark where kHot = 0 spilling is permitted.
	inEmergency := alloc >= arenaAsyncEmergencyWaterBytes(maxBytes) && (t.allowZeroMinKHot || t.isFollowerReplica())
	bypassBackoff := inEmergency && !t.asyncSpill.noProgressWasEmergency.Load()
	if !bypassBackoff {
		if t.asyncSpill.noProgressPersistedLSN.Load() == persisted {
			return
		}
		if until := t.asyncSpill.headroomCooldownUntilNS.Load(); until != 0 && int64(t.clock.MonoNow()) < until {
			return
		}
	}
	t.asyncSpill.scheduleHeadroom(t.restoreGen.Load())
}

// spillForArenaHeadroomAsync proactively reclaims Arena bytes down to the
// low-water mark on asyncSpillWorker (strictly off runApplier and foreground
// RPCs). Uses tiered reclamation so active primaries stay warm at 80% Arena
// (trimming oversized tails and far-future L0 first) and only zeroes pointers
// (kHot = 0) at the emergency watermark (>= 92%) when AllowZeroMinKHot is
// enabled or on a follower replica. Releases coldGateMu between every pointer
// spill and every future L0 batch so checkpoints, claims, Close(), and
// RestoreFromCheckpoint() are never starved.
func (t *Table) spillForArenaHeadroomAsync(restoreGen uint64) {
	if t.cold == nil || t.closed.Load() || t.restoreGen.Load() != restoreGen {
		return
	}
	maxBytes := t.arena.MaxBytes()
	if maxBytes <= 0 {
		return
	}
	highWater := arenaAsyncHighWaterBytes(maxBytes)
	lowWater := arenaAsyncLowWaterBytes(maxBytes)
	emergencyWater := arenaAsyncEmergencyWaterBytes(maxBytes)
	allocBefore := t.arena.AllocatedBytes()
	if allocBefore < highWater {
		return
	}
	persistedLSN := t.persistedCommitLSN.Load()
	if persistedLSN == 0 {
		return
	}
	if t.asyncSpill != nil {
		// Re-check suppression/cooldown in case a second headroom hint was
		// queued while the previous zero-progress pass was still in flight.
		inEmergency := allocBefore >= emergencyWater && (t.allowZeroMinKHot || t.isFollowerReplica())
		bypassBackoff := inEmergency && !t.asyncSpill.noProgressWasEmergency.Load()
		if !bypassBackoff {
			if t.asyncSpill.noProgressPersistedLSN.Load() == persistedLSN {
				return
			}
			if until := t.asyncSpill.headroomCooldownUntilNS.Load(); until != 0 && int64(t.clock.MonoNow()) < until {
				return
			}
		}
		t.asyncSpill.headroomPasses.Add(1)
	}

	var (
		totalSpilled    int
		totalFreedBytes int64
		hadColdErr      bool
	)
	runKHotPass := func(kHot int) {
		if t.closed.Load() || t.restoreGen.Load() != restoreGen || t.arena.AllocatedBytes() <= lowWater {
			return
		}
		cands, evictPtrs := t.collectHeadroomLRUCands(kHot, queue.PointerKey{}, false, nil, maxSpillTailScanPerStripe)
		tried := make(map[queue.PointerKey]struct{}, min(len(cands), maxAsyncHeadroomPtrsPerPass))
		if len(cands) > maxAsyncHeadroomPtrsPerPass {
			cands = cands[:maxAsyncHeadroomPtrsPerPass]
		}
		phaseSpilled := 0
		for _, c := range cands {
			if t.closed.Load() || t.restoreGen.Load() != restoreGen || t.arena.AllocatedBytes() <= lowWater {
				return
			}
			if t.persistedCommitLSN.Load() == 0 {
				return
			}
			tried[c.ptr] = struct{}{}
			// Pass math.MaxUint64 so spillPointerUpToInternalLocked samples the
			// latest persistedCommitLSN AFTER locking st.mu.
			n, freed, err := t.spillPointerUpToCount(c.ptr, kHot, math.MaxUint64, restoreGen)
			phaseSpilled += n
			totalSpilled += n
			totalFreedBytes += freed
			if err != nil {
				hadColdErr = true
				return
			}
		}
		// If the oldest LRU tail candidates held only unpersisted/reserved
		// items, perform one bounded fallback scan skipping tried pointers.
		if phaseSpilled == 0 && !t.closed.Load() && t.restoreGen.Load() == restoreGen && t.arena.AllocatedBytes() > lowWater {
			remCands, remEvict := t.collectHeadroomLRUCands(kHot, queue.PointerKey{}, false, tried, 0)
			if len(remCands) > maxAsyncHeadroomPtrsPerPass {
				remCands = remCands[:maxAsyncHeadroomPtrsPerPass]
			}
			for _, c := range remCands {
				if t.closed.Load() || t.restoreGen.Load() != restoreGen || t.arena.AllocatedBytes() <= lowWater {
					return
				}
				if t.persistedCommitLSN.Load() == 0 {
					return
				}
				n, freed, err := t.spillPointerUpToCount(c.ptr, kHot, math.MaxUint64, restoreGen)
				phaseSpilled += n
				totalSpilled += n
				totalFreedBytes += freed
				if err != nil {
					hadColdErr = true
					return
				}
			}
			if len(evictPtrs) == 0 {
				evictPtrs = remEvict
			}
		}
		if kHot == 0 && t.allowZeroMinKHot && t.coldPtrEvictionEnabled && len(evictPtrs) > 0 {
			if len(evictPtrs) > maxAsyncHeadroomPtrsPerPass {
				evictPtrs = evictPtrs[:maxAsyncHeadroomPtrsPerPass]
			}
			const evictChunk = 8
			for i := 0; i < len(evictPtrs); i += evictChunk {
				if t.closed.Load() || t.restoreGen.Load() != restoreGen {
					return
				}
				end := min(i+evictChunk, len(evictPtrs))
				t.coldGateMu.Lock()
				if !t.closed.Load() && t.restoreGen.Load() == restoreGen {
					for _, ptr := range evictPtrs[i:end] {
						if _, evErr := t.tryEvictPointerUnderColdGateLocked(ptr); evErr != nil {
							t.recordColdIdxRetryErr(evErr)
						}
					}
				}
				t.coldGateMu.Unlock()
			}
		}
	}

	// Phase 1: Gentle warm trimming. Preserve at least warmFloor items per
	// active pointer first (preventing ClaimBatch refill thrashing on primaries
	// configured with AllowZeroMinKHot=true, MinKHot=0 at 80% Arena), then trim
	// down to headroomSpillKHot() if it is > 0 and below warmFloor.
	warmFloor := min(t.maxKHot, DefaultMinKHot)
	if warmFloor < 1 {
		warmFloor = 1
	}
	if t.minKHot > warmFloor {
		warmFloor = t.minKHot
	}
	adaptiveKHot := max(t.AdaptiveKHot(), warmFloor)
	runKHotPass(adaptiveKHot)
	if !hadColdErr && warmFloor < adaptiveKHot && t.arena.AllocatedBytes() > lowWater {
		runKHotPass(warmFloor)
	}
	if !hadColdErr {
		if baseKHot := t.headroomSpillKHot(); baseKHot > 0 && baseKHot < warmFloor && t.arena.AllocatedBytes() > lowWater {
			runKHotPass(baseKHot)
		}
	}

	// Phase 2: Spill far-future L0 items (releasing coldGateMu per <= 256-item batch).
	for b := 0; !hadColdErr && b < maxAsyncHeadroomFutureBatchesPerPass; b++ {
		if t.closed.Load() || t.restoreGen.Load() != restoreGen || t.arena.AllocatedBytes() <= lowWater {
			break
		}
		curPersisted := t.persistedCommitLSN.Load()
		if curPersisted == 0 {
			break
		}
		n, freed, err, done := t.spillFutureBatch(context.Background(), curPersisted, restoreGen)
		totalSpilled += n
		totalFreedBytes += freed
		if err != nil {
			hadColdErr = true
			break
		}
		if done {
			break
		}
	}

	// Phase 3: Emergency kHot = 0 reclamation. Only zero hot pointers when Arena
	// is still at or above the emergency watermark (>= 92%) AND zeroing is
	// permitted (AllowZeroMinKHot or follower replica), keeping primary pointers
	// warm at 80..91% Arena.
	triedEmergency := false
	if !hadColdErr && !t.closed.Load() && t.restoreGen.Load() == restoreGen &&
		t.arena.AllocatedBytes() >= emergencyWater &&
		(t.allowZeroMinKHot || t.isFollowerReplica()) {
		triedEmergency = true
		runKHotPass(0)
	}

	if t.asyncSpill == nil || t.closed.Load() || t.restoreGen.Load() != restoreGen {
		return
	}
	minMeaningfulReclaim := min(int64(64<<10), max(int64(arenaClassSizes[0]), (highWater-lowWater)/16))
	allocAfter := t.arena.AllocatedBytes()
	if totalFreedBytes >= minMeaningfulReclaim || (totalSpilled > 0 && allocAfter <= lowWater) {
		t.asyncSpill.headroomSpills.Add(1)
		t.asyncSpill.resetHeadroomBackoff()
		// If the per-pass pointer/batch cap or concurrent allocations left the
		// arena at or above high-water, re-schedule another pass after yielding
		// to asyncSpillWorker's main loop.
		if allocAfter >= highWater {
			t.asyncSpill.scheduleHeadroom(restoreGen)
		}
		return
	}
	if totalSpilled > 0 {
		t.asyncSpill.headroomSpills.Add(1)
	}
	// Only latch zero/negligible-progress backoff when the arena cap did not
	// change, Arena is still above low-water, and no cold error aborted the pass.
	if t.arena.MaxBytes() == maxBytes && allocAfter > lowWater && !hadColdErr {
		t.asyncSpill.noProgressWasEmergency.Store(triedEmergency)
		t.asyncSpill.recordHeadroomCooldown(int64(t.clock.MonoNow()))
		if totalFreedBytes == 0 && t.persistedCommitLSN.Load() == persistedLSN {
			t.asyncSpill.noProgressPersistedLSN.Store(persistedLSN)
		}
	}
}
