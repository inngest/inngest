package engine

import (
	"math"
	"sync"
	"sync/atomic"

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
)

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

// asyncSpillWorker drains excess HeadWindow items (> K_hot) to cold storage
// asynchronously off the foreground Enqueue / CommitLease RPC path so hot-path
// tail latency is never blocked by LZ4 compression, O_DIRECT cold writes,
// Pebble WriteSpillBatch, or concurrent checkpoint fsyncs holding coldGateMu.
//
// Foreground arena pressure safety invariant:
//   - reserveArenaCapacity (table.go) and reserveArenaBytes synchronously call
//     spillForArenaHeadroomForBytes when the off-heap Arena cannot satisfy a
//     foreground reservation, so deferring opportunistic > K_hot spills to this
//     background worker cannot cause spurious ErrArenaFull under tight
//     ArenaMaxBytes budgets.
//
// Lock ordering invariant:
//   - asyncSpillWorker.mu is a strict leaf mutex: it is NEVER held while
//     calling spillPointerAsync or acquiring any lockrank mutex (st.mu,
//     coldGateMu, cmu, trackerMu, etc.), and callers never acquire it while
//     holding any Table lock.
type asyncSpillWorker struct {
	tbl      *Table
	capLimit int

	mu       sync.Mutex
	ring     []asyncSpillEntry
	head     int
	tail     int
	count    int
	lastGen  uint64
	queued   map[queue.PointerKey]struct{}
	active   bool
	closed   bool
	idleCond *sync.Cond

	wakeCh chan struct{}
	stopCh chan struct{}
	wg     sync.WaitGroup

	enqueued atomic.Uint64
	dropped  atomic.Uint64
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

func (w *asyncSpillWorker) clearLocked() {
	if w.count == 0 {
		return
	}
	clear(w.queued)
	w.head = 0
	w.tail = 0
	w.count = 0
	if !w.active {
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

func (w *asyncSpillWorker) popNext() (entry asyncSpillEntry, ok bool, closed bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return asyncSpillEntry{}, false, true
	}
	if w.count == 0 {
		return asyncSpillEntry{}, false, false
	}
	entry = w.ring[w.head]
	w.head = (w.head + 1) % len(w.ring)
	w.count--
	delete(w.queued, entry.ptr)
	w.active = true
	return entry, true, false
}

func (w *asyncSpillWorker) finishOne() {
	w.mu.Lock()
	w.active = false
	if w.count == 0 || w.closed {
		w.idleCond.Broadcast()
	}
	w.mu.Unlock()
}

// runOne executes a single popped spill hint with a deferred finishOne so
// w.active can never stay stuck true if a panic occurs and is recovered.
func (w *asyncSpillWorker) runOne(entry asyncSpillEntry) {
	defer w.finishOne()
	if !w.tbl.closed.Load() && w.tbl.restoreGen.Load() == entry.restoreGen {
		w.tbl.spillPointerAsync(entry.ptr, entry.restoreGen)
	}
}

func (w *asyncSpillWorker) run() {
	defer w.wg.Done()
	for {
		entry, ok, closed := w.popNext()
		if closed {
			return
		}
		if ok {
			w.runOne(entry)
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
	for !w.closed && (w.count > 0 || w.active) {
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
