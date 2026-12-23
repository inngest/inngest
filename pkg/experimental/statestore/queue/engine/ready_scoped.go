package engine

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const maxDurationMS = math.MaxInt64 / int64(time.Millisecond)

// msDeltaToDuration converts (wakeAtMS - nowMS) milliseconds to a positive
// time.Duration (>= 1ms) without int64 overflow on far-future wake timestamps.
func msDeltaToDuration(wakeAtMS, nowMS int64) time.Duration {
	if wakeAtMS <= nowMS {
		return time.Millisecond
	}
	if nowMS < 0 && wakeAtMS > math.MaxInt64+nowMS {
		return time.Duration(math.MaxInt64)
	}
	deltaMS := wakeAtMS - nowMS
	if deltaMS <= 1 {
		return time.Millisecond
	}
	if deltaMS >= maxDurationMS {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(deltaMS) * time.Millisecond
}

type scopedWaiterQueue struct {
	head  *readyWaiter
	tail  *readyWaiter
	count int
}

// ScopedWaiterCount returns the total number of currently parked
// WaitForReadyForScope callers across all scope filters.
func (h *ReadyHub) ScopedWaiterCount() int {
	return int(h.scopedWaiterCount.Load())
}

func (h *ReadyHub) enqueueScopedWaiterLocked(sk readyHubScopeKey, w *readyWaiter) {
	if h.scopedWaiters == nil {
		h.scopedWaiters = make(map[readyHubScopeKey]*scopedWaiterQueue)
	}
	q := h.scopedWaiters[sk]
	if q == nil {
		q = &scopedWaiterQueue{}
		h.scopedWaiters[sk] = q
	}
	w.scope = sk
	w.prev = q.tail
	w.next = nil
	w.linked = true
	if q.tail != nil {
		q.tail.next = w
	} else {
		q.head = w
	}
	q.tail = w
	q.count++
	h.scopedWaiterCount.Add(1)
}

func (h *ReadyHub) unlinkScopedWaiterLocked(w *readyWaiter) {
	if !w.linked || w.scope.level == 0 {
		return
	}
	q := h.scopedWaiters[w.scope]
	if q != nil {
		if w.prev != nil {
			w.prev.next = w.next
		} else {
			q.head = w.next
		}
		if w.next != nil {
			w.next.prev = w.prev
		} else {
			q.tail = w.prev
		}
		q.count--
		if q.count <= 0 {
			delete(h.scopedWaiters, w.scope)
		}
	}
	w.prev = nil
	w.next = nil
	w.linked = false
	h.scopedWaiterCount.Add(-1)
}

func (h *ReadyHub) wakeOneForScopeKeyLocked(sk readyHubScopeKey) bool {
	if len(h.scopedWaiters) == 0 {
		return false
	}
	q := h.scopedWaiters[sk]
	if q == nil {
		return false
	}
	for q.head != nil {
		w := q.head
		h.unlinkScopedWaiterLocked(w)
		if !w.done {
			w.done = true
			close(w.ch)
			return true
		}
	}
	return false
}

// wakeScopedForPointerLocked wakes at most one parked scoped waiter at each
// matching hierarchy level (L4, L3, L2, L1) of ptr. Costs a single atomic load
// when no scoped waiters are parked.
func (h *ReadyHub) wakeScopedForPointerLocked(ptr queue.PointerKey) {
	if h.scopedWaiterCount.Load() == 0 {
		return
	}
	h.wakeOneForScopeKeyLocked(readyHubScopeKey{level: queue.ScopeLevelL4, id: ptr.Scope.L4})
	if ptr.Scope.L3 != zeroScopeID {
		h.wakeOneForScopeKeyLocked(readyHubScopeKey{level: queue.ScopeLevelL3, id: ptr.Scope.L3})
	}
	if ptr.Scope.L2 != zeroScopeID {
		h.wakeOneForScopeKeyLocked(readyHubScopeKey{level: queue.ScopeLevelL2, id: ptr.Scope.L2})
	}
	if ptr.Scope.L1 != zeroScopeID {
		h.wakeOneForScopeKeyLocked(readyHubScopeKey{level: queue.ScopeLevelL1, id: ptr.Scope.L1})
	}
}

func (h *ReadyHub) wakeForPointerLocked(ptr queue.PointerKey) {
	h.wakeOneLocked()
	h.wakeScopedForPointerLocked(ptr)
}

// WakeOneForPointer wakes one unscoped waiter (and signals any registered
// wakeSink) plus at most one parked scoped waiter at each matching hierarchy
// level of ptr, all under a single h.mu acquisition.
func (h *ReadyHub) WakeOneForPointer(ptr queue.PointerKey) {
	h.mu.Lock()
	h.wakeForPointerLocked(ptr)
	h.unlockAndNotify()
}

// WakeOneForPointers wakes one unscoped waiter (and signals any registered
// wakeSink) plus matching parked scoped waiters for each pointer in ptrs,
// all under a single h.mu acquisition.
func (h *ReadyHub) WakeOneForPointers(ptrs []queue.PointerKey) {
	h.mu.Lock()
	h.wakeOneLocked()
	if h.scopedWaiterCount.Load() > 0 {
		for i := range ptrs {
			h.wakeScopedForPointerLocked(ptrs[i])
		}
	}
	h.unlockAndNotify()
}

func (h *ReadyHub) wakeAllScopedLocked() {
	if len(h.scopedWaiters) == 0 {
		return
	}
	for _, q := range h.scopedWaiters {
		for q.head != nil {
			w := q.head
			h.unlinkScopedWaiterLocked(w)
			if !w.done {
				w.done = true
				close(w.ch)
			}
		}
	}
}

func (h *ReadyHub) lookupScopeNodesLocked(filter queue.ScopeFilter) (scopeTargetList, bool) {
	if !filter.Valid() {
		return scopeTargetList{}, false
	}
	if filter.ScopeID != zeroScopeID {
		list, ok := h.byScope[readyHubScopeKey{level: filter.Level, id: filter.ScopeID}]
		if !ok || list.len() == 0 {
			return scopeTargetList{}, false
		}
		return list, true
	}
	// Only ScopeLevelL4 permits ScopeID == zeroScopeID (validated by filter.Valid()).
	raw, ok := h.rawL4Groups[zeroScopeID]
	if !ok || raw.len() == 0 {
		return scopeTargetList{}, false
	}
	if raw.solo != nil {
		return scopeTargetList{solo: raw.solo}, true
	}
	out := scopeTargetList{extra: make([]scopeNode, len(raw.extra))}
	for i, g := range raw.extra {
		out.extra[i] = g
	}
	return out, true
}

func (h *ReadyHub) hasDueWorkForScopeLocked(filter queue.ScopeFilter, cutoffMS int64) bool {
	if filter.IsZero() {
		return h.hasDueWorkLocked(cutoffMS)
	}
	list, ok := h.lookupScopeNodesLocked(filter)
	if !ok {
		return false
	}
	found := false
	list.forEach(func(c scopeNode) bool {
		if c.tierMinAtMS() <= cutoffMS {
			found = true
			return false
		}
		return true
	})
	return found
}

func (h *ReadyHub) hasExpiredDeferralForScopeLocked(filter queue.ScopeFilter, nowMS int64) bool {
	if filter.IsZero() {
		return h.hasExpiredDeferralLocked(nowMS)
	}
	if !filter.Valid() || len(h.deferredHeap) == 0 || h.deferredHeap[0].confirmDeadlineMS > nowMS {
		return false
	}
	if filter.Level == queue.ScopeLevelL4 {
		sd := h.scopeDeferredMax[filter.ScopeID]
		if sd == nil {
			return false
		}
		for _, e := range *sd {
			if e.confirmDeadlineMS <= nowMS {
				return true
			}
		}
		return false
	}
	if filter.Level == queue.ScopeLevelL1 && h.l1CapEnabledLocked() {
		ld := h.l1DeferredMax[l1GroupKey{id: filter.ScopeID}]
		if ld == nil {
			return false
		}
		for _, e := range *ld {
			if e.confirmDeadlineMS <= nowMS {
				return true
			}
		}
		return false
	}
	// Walk deferredHeap pruning subtrees with confirmDeadlineMS > nowMS.
	n := len(h.deferredHeap)
	var stackBuf [64]int
	stack := append(stackBuf[:0], 0)
	for len(stack) > 0 {
		idx := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		e := h.deferredHeap[idx]
		if e.confirmDeadlineMS > nowMS {
			continue
		}
		if pointerMatchesScope(e.ptr, filter.Level, filter.ScopeID) {
			return true
		}
		if right := 2*idx + 2; right < n && h.deferredHeap[right].confirmDeadlineMS <= nowMS {
			stack = append(stack, right)
		}
		if left := 2*idx + 1; left < n && h.deferredHeap[left].confirmDeadlineMS <= nowMS {
			stack = append(stack, left)
		}
	}
	return false
}

// earliestDeferralForScopeLocked returns the earliest deferral deadline strictly
// matching filter (clamped to >= 1 if any exist, or 0 if none exist). Called
// only on the !ok (no due selectable work) path of SelectNextForScope.
func (h *ReadyHub) earliestDeferralForScopeLocked(filter queue.ScopeFilter) int64 {
	if len(h.deferredHeap) == 0 || !filter.Valid() {
		return 0
	}
	var earliest int64
	hasAny := false
	update := func(e *readyEntry) {
		if !hasAny || e.confirmDeadlineMS < earliest {
			earliest = e.confirmDeadlineMS
			hasAny = true
		}
	}
	if filter.Level == queue.ScopeLevelL4 {
		if sd := h.scopeDeferredMax[filter.ScopeID]; sd != nil {
			for _, e := range *sd {
				update(e)
			}
		}
	} else if filter.Level == queue.ScopeLevelL1 && h.l1CapEnabledLocked() {
		if ld := h.l1DeferredMax[l1GroupKey{id: filter.ScopeID}]; ld != nil {
			for _, e := range *ld {
				update(e)
			}
		}
	} else {
		for _, e := range h.deferredHeap {
			if pointerMatchesScope(e.ptr, filter.Level, filter.ScopeID) {
				update(e)
			}
		}
	}
	if !hasAny {
		return 0
	}
	if earliest <= 0 {
		return 1
	}
	return earliest
}

// releaseExpiredDeferralsForScopeLocked deterministically releases up to
// maxRelease expired deferred entries matching filter back into the selectable
// index. Only called when len(h.deferredHeap) > 0 && h.deferredHeap[0].confirmDeadlineMS <= nowMS
// so the hot path performs zero deferral scans when no deferrals are expired.
func (h *ReadyHub) releaseExpiredDeferralsForScopeLocked(filter queue.ScopeFilter, nowMS int64, maxRelease int) {
	if len(h.deferredHeap) == 0 || h.deferredHeap[0].confirmDeadlineMS > nowMS || !filter.Valid() {
		return
	}
	var relBuf [readyHubSelectDeferralReleaseBatch]*readyEntry
	toRelease := relBuf[:0]
	limit := maxRelease
	if limit <= 0 || limit > len(relBuf) {
		limit = len(relBuf)
	}

	// Deterministic min-heap DFS over deferredHeap (never Go map iteration) so
	// SimClock replays select the exact same expired subset every run.
	n := len(h.deferredHeap)
	var stackBuf [64]int
	stack := append(stackBuf[:0], 0)
	for len(stack) > 0 && len(toRelease) < limit {
		idx := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		e := h.deferredHeap[idx]
		if e.confirmDeadlineMS > nowMS {
			continue
		}
		if pointerMatchesScope(e.ptr, filter.Level, filter.ScopeID) {
			toRelease = append(toRelease, e)
		}
		if right := 2*idx + 2; right < n && h.deferredHeap[right].confirmDeadlineMS <= nowMS {
			stack = append(stack, right)
		}
		if left := 2*idx + 1; left < n && h.deferredHeap[left].confirmDeadlineMS <= nowMS {
			stack = append(stack, left)
		}
	}

	resyncing := h.resyncing.Load()
	for _, e := range toRelease {
		h.removeDeferredLocked(e)
		e.awaitingConfirm = false
		e.confirmDeadlineMS = 0
		if cur, stillReady := h.ready[e.ptr]; stillReady && cur == e && !e.isSelectable() {
			h.nextVer++
			e.ver = h.nextVer
			h.pushSelectableLocked(e)
			if !resyncing {
				h.wakeScopedForPointerLocked(e.ptr)
			}
		}
	}
}

// SelectNextForScope selects the next due ready pointer strictly within filter
// (L1, L2, L3, or L4) using ReadyHub's 25/75 earliest-due / hierarchical
// weighted policy rooted at that scope's subtree (using an independent
// scopedSelectSeq counter so global SelectNext's 25/75 cadence cannot phase-lock).
//
// If filter is zero, delegates to SelectNext. When no pointer in filter is
// currently due, nextWakeMS reflects strictly filter's earliest future item due
// time or deferral deadline. If SelectNextForScope hits its bounded per-call
// deferral-release cap while more expired deferrals remain in filter, it returns
// ok=false with nextWakeMS > 0 && nextWakeMS <= nowMS, signaling callers to
// retry immediately (bounded by ctx/deadline) to release the next batch.
func (h *ReadyHub) SelectNextForScope(filter queue.ScopeFilter, nowMS, lookaheadMS int64) (queue.PointerKey, uint16, int64, uint64, bool) {
	if filter.IsZero() {
		return h.SelectNext(nowMS, lookaheadMS)
	}
	if !filter.Valid() {
		return queue.PointerKey{}, 0, 0, 0, false
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed.Load() || h.resyncing.Load() {
		return queue.PointerKey{}, 0, 0, 0, false
	}

	if len(h.deferredHeap) > 0 && h.deferredHeap[0].confirmDeadlineMS <= nowMS {
		h.releaseExpiredDeferralsForScopeLocked(filter, nowMS, readyHubSelectDeferralReleaseBatch)
	}
	cutoffMS := claimCutoffMS(nowMS, lookaheadMS)

	list, ok := h.lookupScopeNodesLocked(filter)
	if !ok {
		return queue.PointerKey{}, 0, h.earliestDeferralForScopeLocked(filter), 0, false
	}

	var minNode scopeNode
	list.forEach(func(c scopeNode) bool {
		if minNode == nil || c.tierKey().less(minNode.tierKey()) {
			minNode = c
		}
		return true
	})
	if minNode == nil || minNode.tierMinAtMS() > cutoffMS {
		var nextWakeMS int64
		if minNode != nil {
			nextWakeMS = wakeAtFromMinMS(minNode.tierMinAtMS(), lookaheadMS)
		}
		if earliestDef := h.earliestDeferralForScopeLocked(filter); earliestDef > 0 && (nextWakeMS == 0 || earliestDef < nextWakeMS) {
			nextWakeMS = earliestDef
		}
		return queue.PointerKey{}, 0, nextWakeMS, 0, false
	}

	seq := h.scopedSelectSeq
	h.scopedSelectSeq++

	if seq%queue.EarliestDuePickInterval == 0 {
		e := minNode.earliestEntry()
		h.removeFromRotationQueueLocked(e)
		return e.ptr, h.entryPriorityLocked(e), 0, e.ver, true
	}

	var targetNode scopeNode
	if list.len() == 1 {
		targetNode = minNode
	} else {
		var dueW uint64
		list.forEach(func(c scopeNode) bool {
			if c.tierMinAtMS() <= cutoffMS {
				dueW += c.tierWeight()
			}
			return true
		})
		target := h.rng.Uint64N(dueW)
		list.forEach(func(c scopeNode) bool {
			if c.tierMinAtMS() > cutoffMS {
				return true
			}
			w := c.tierWeight()
			if target < w {
				targetNode = c
				return false
			}
			target -= w
			return true
		})
		if targetNode == nil {
			targetNode = minNode
		}
	}

	chosen := targetNode.selectWeighted(cutoffMS, h.rng)
	h.removeFromRotationQueueLocked(chosen)
	return chosen.ptr, h.entryPriorityLocked(chosen), 0, chosen.ver, true
}

// HasDueWorkForScope reports whether ReadyHub currently has at least one
// selectable pointer matching filter due within lookaheadMS at nowMS.
func (h *ReadyHub) HasDueWorkForScope(filter queue.ScopeFilter, nowMS, lookaheadMS int64) bool {
	if filter.IsZero() {
		return h.HasDueWork(nowMS, lookaheadMS)
	}
	if !filter.Valid() {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() || h.resyncing.Load() {
		return false
	}
	return h.hasDueWorkForScopeLocked(filter, claimCutoffMS(nowMS, lookaheadMS))
}

// WakeOneIfDueForScope wakes one parked waiter subscribed to filter (zero-lock
// fast path when no scoped waiters exist) when force is true or filter currently
// has due selectable work, an expired deferral pending release, or a pending
// external overflow probe.
func (h *ReadyHub) WakeOneIfDueForScope(filter queue.ScopeFilter, nowMS, lookaheadMS int64, force bool) {
	if filter.IsZero() {
		h.WakeOneIfDue(nowMS, lookaheadMS, force)
		return
	}
	if !filter.Valid() || h.scopedWaiterCount.Load() == 0 || h.closed.Load() || h.resyncing.Load() {
		return
	}
	sk := readyHubScopeKey{level: filter.Level, id: filter.ScopeID}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() || h.resyncing.Load() || h.scopedWaiters[sk] == nil {
		return
	}
	if force ||
		h.hasDueWorkForScopeLocked(filter, claimCutoffMS(nowMS, lookaheadMS)) ||
		h.hasExpiredDeferralForScopeLocked(filter, nowMS) ||
		h.HasPendingExternalProbeAt(nowMS, lookaheadMS) {
		h.wakeOneForScopeKeyLocked(sk)
	}
}

// WaitForReadyForScope parks the caller in FIFO order on filter's dedicated
// waiter queue until a pointer matching filter becomes ready within lookaheadMS,
// wakeAtMS / timeout elapses on the hub's sys.Clock, ctx is canceled, abortCh
// closes, or the hub closes. Unrelated scopes' ready events never wake this caller.
func (h *ReadyHub) WaitForReadyForScope(
	ctx context.Context,
	filter queue.ScopeFilter,
	abortCh <-chan struct{},
	nowMS, lookaheadMS, wakeAtMS int64,
	timeout time.Duration,
) error {
	return h.waitForReadyForScope(ctx, filter, abortCh, nowMS, lookaheadMS, wakeAtMS, timeout, false, 0, nil)
}

// WaitForReadyForScopeAtGenCheck behaves like WaitForReadyForScope and
// atomically checks both externalGen and readyGenChanged under h.mu before
// registering the scoped waiter so concurrent overflow/external transitions or
// deferred WAL commits racing the pre-park scan never cause a lost wakeup.
func (h *ReadyHub) WaitForReadyForScopeAtGenCheck(
	ctx context.Context,
	filter queue.ScopeFilter,
	abortCh <-chan struct{},
	nowMS, lookaheadMS, wakeAtMS int64,
	timeout time.Duration,
	seenExternalGen uint64,
	readyGenChanged func() bool,
) error {
	return h.waitForReadyForScope(ctx, filter, abortCh, nowMS, lookaheadMS, wakeAtMS, timeout, true, seenExternalGen, readyGenChanged)
}

func (h *ReadyHub) waitForReadyForScope(
	ctx context.Context,
	filter queue.ScopeFilter,
	abortCh <-chan struct{},
	nowMS, lookaheadMS, wakeAtMS int64,
	timeout time.Duration,
	checkExtGen bool,
	seenExternalGen uint64,
	readyGenChanged func() bool,
) error {
	if filter.IsZero() {
		return h.waitForReadyWithAbortAt(ctx, abortCh, nowMS, lookaheadMS, wakeAtMS, timeout, checkExtGen, seenExternalGen, readyGenChanged)
	}
	if !filter.Valid() {
		return ErrWaitTimeout
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-abortCh:
		return ErrWaitAborted
	default:
	}

	sk := readyHubScopeKey{level: filter.Level, id: filter.ScopeID}
	h.mu.Lock()
	if h.closed.Load() {
		h.mu.Unlock()
		return queue.ErrClosed
	}
	if checkExtGen && h.externalGen.Load() != seenExternalGen {
		h.mu.Unlock()
		return nil
	}
	if readyGenChanged != nil && readyGenChanged() {
		h.mu.Unlock()
		return nil
	}
	if cur := h.clock.NowMS(); cur > nowMS {
		nowMS = cur
	}
	if !h.resyncing.Load() && (h.hasDueWorkForScopeLocked(filter, claimCutoffMS(nowMS, lookaheadMS)) || h.hasExpiredDeferralForScopeLocked(filter, nowMS)) {
		h.mu.Unlock()
		return nil
	}
	w := &readyWaiter{ch: make(chan struct{})}
	h.enqueueScopedWaiterLocked(sk, w)
	h.mu.Unlock()

	cleanup := func(woken bool) {
		h.mu.Lock()
		wasPopped := !w.linked
		w.done = true
		h.unlinkScopedWaiterLocked(w)
		if !woken && wasPopped && !h.closed.Load() {
			h.wakeOneForScopeKeyLocked(sk)
		}
		h.mu.Unlock()
	}

	select {
	case <-abortCh:
		cleanup(false)
		return ErrWaitAborted
	default:
	}

	waitDur := timeout
	if wakeAtMS > 0 {
		untilWake := msDeltaToDuration(wakeAtMS, nowMS)
		if waitDur <= 0 || untilWake < waitDur {
			waitDur = untilWake
		}
	}

	var timerCh <-chan struct{}
	var clkTimer sys.Timer
	if waitDur > 0 {
		ch := make(chan struct{})
		timerCh = ch
		var fireOnce sync.Once
		clkTimer = h.clock.AfterFunc(waitDur, func() {
			fireOnce.Do(func() { close(ch) })
		})
	}

	woken := false
	defer func() {
		if clkTimer != nil {
			clkTimer.Stop()
		}
		cleanup(woken)
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-abortCh:
		return ErrWaitAborted
	case <-w.ch:
		select {
		case <-abortCh:
			return ErrWaitAborted
		default:
		}
		if h.closed.Load() {
			return queue.ErrClosed
		}
		woken = true
		return nil
	case <-timerCh:
		return ErrWaitTimeout
	}
}
