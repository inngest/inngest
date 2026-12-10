package engine

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

var (
	// ErrWaitTimeout is returned by ReadyHub.WaitForReady* when the wait
	// deadline or next wake timestamp elapses without a ready wake.
	ErrWaitTimeout = errors.New("statestore/queue: ready hub wait timeout")
	// ErrWaitAborted is returned by ReadyHub.WaitForReadyWithAbort when the
	// caller-supplied abort channel (e.g. Shard.FenceCh) is closed.
	ErrWaitAborted = errors.New("statestore/queue: ready hub wait aborted")

	closedReadyChan = func() <-chan struct{} {
		ch := make(chan struct{})
		close(ch)
		return ch
	}()
)

type readyEntry struct {
	ptr               queue.PointerKey
	routeHash         uint64
	minAtMS           int64
	count             int64
	priority          uint16
	awaitingConfirm   bool
	confirmDeadlineMS int64
	ver               uint64
	heapIdx           int // index in owning l4ReadyGroup.ptrs (-1 if not in heap)
	deferredIdx       int // index in ReadyHub.deferredHeap (-1 if not in heap)
}

type readyMinHeap []*readyEntry

func (h readyMinHeap) Len() int { return len(h) }
func (h readyMinHeap) Less(i, j int) bool {
	if h[i].minAtMS != h[j].minAtMS {
		return h[i].minAtMS < h[j].minAtMS
	}
	return h[i].routeHash < h[j].routeHash
}

func (h readyMinHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIdx = i
	h[j].heapIdx = j
}

func (h *readyMinHeap) Push(x any) {
	e := x.(*readyEntry)
	e.heapIdx = len(*h)
	*h = append(*h, e)
}

func (h *readyMinHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.heapIdx = -1
	*h = old[:n-1]
	return e
}

type l4ReadyGroup struct {
	l4      [16]byte
	ptrs    readyMinHeap // min-heap of selectable *readyEntry for this L4 scope
	minAtMS int64        // cached ptrs[0].minAtMS
	heapIdx int          // index in ReadyHub.scopeHeap (-1 if not in heap)
}

type l4ScopeHeap []*l4ReadyGroup

func (h l4ScopeHeap) Len() int { return len(h) }
func (h l4ScopeHeap) Less(i, j int) bool {
	if h[i].minAtMS != h[j].minAtMS {
		return h[i].minAtMS < h[j].minAtMS
	}
	return bytes.Compare(h[i].l4[:], h[j].l4[:]) < 0
}

func (h l4ScopeHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIdx = i
	h[j].heapIdx = j
}

func (h *l4ScopeHeap) Push(x any) {
	g := x.(*l4ReadyGroup)
	g.heapIdx = len(*h)
	*h = append(*h, g)
}

func (h *l4ScopeHeap) Pop() any {
	old := *h
	n := len(old)
	g := old[n-1]
	old[n-1] = nil
	g.heapIdx = -1
	*h = old[:n-1]
	return g
}

type deferredEntryHeap []*readyEntry

func (h deferredEntryHeap) Len() int { return len(h) }
func (h deferredEntryHeap) Less(i, j int) bool {
	if h[i].confirmDeadlineMS != h[j].confirmDeadlineMS {
		return h[i].confirmDeadlineMS < h[j].confirmDeadlineMS
	}
	if h[i].routeHash != h[j].routeHash {
		return h[i].routeHash < h[j].routeHash
	}
	if h[i].ptr.BucketID != h[j].ptr.BucketID {
		return h[i].ptr.BucketID < h[j].ptr.BucketID
	}
	return h[i].ptr.KeyHash < h[j].ptr.KeyHash
}

func (h deferredEntryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].deferredIdx = i
	h[j].deferredIdx = j
}

func (h *deferredEntryHeap) Push(x any) {
	e := x.(*readyEntry)
	e.deferredIdx = len(*h)
	*h = append(*h, e)
}

func (h *deferredEntryHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.deferredIdx = -1
	*h = old[:n-1]
	return e
}

type scopeCandidate struct {
	group  *l4ReadyGroup
	weight uint64
}

type ptrCandidate struct {
	entry  *readyEntry
	weight uint16
}

type readyWaiter struct {
	ch     chan struct{}
	done   bool
	linked bool
	prev   *readyWaiter
	next   *readyWaiter
}

// ReadyHub tracks ready pointers and wakes waiting callers in order.  it
// defers pointers while a provisional lease awaits confirmation.  SelectNext
// uses scope priorities and EarliestDuePickInterval to choose a pointer.
//
// All time measurements and timers use the injected sys.Clock (no direct wall
// clock calls). ReadyHub.mu has lockrank.QueueReady [36] and is a strict leaf
// lock: it must never be held while acquiring any Table or Shard lock.
type ReadyHub struct {
	mu       lockrank.Mutex[lockrank.QueueReady]
	clock    sys.Clock
	closed   atomic.Bool
	topN     int
	scopeCap int

	resyncing  atomic.Bool
	resyncDone chan struct{}

	ready           map[queue.PointerKey]*readyEntry
	deferred        map[queue.PointerKey]*readyEntry
	deferredHeap    deferredEntryHeap
	groups          map[[16]byte]*l4ReadyGroup
	scopeHeap       l4ScopeHeap
	selectableCount int
	waitHead        *readyWaiter
	waitTail        *readyWaiter
	waitCount       int

	// Reusable scratch buffers for zero-alloc SelectNext (guarded by mu).
	selectPoppedGroups []*l4ReadyGroup
	selectCandidates   []scopeCandidate
	selectPoppedPtrs   []ptrCandidate

	resolvePriority func(queue.PointerKey) uint16

	nextVer               uint64
	selectSeq             uint64
	rng                   *rand.Rand
	externalGen           atomic.Uint64
	probedExternalGen     atomic.Uint64
	nextExternalProbeAtMS atomic.Int64
}

var (
	_ queue.ReadyObserver      = (*ReadyHub)(nil)
	_ queue.ReadyEventObserver = (*ReadyHub)(nil)
)

// NewReadyHub constructs a ReadyHub driven by clock (defaults to
// sys.NewRealClock() if nil). Non-positive topN or scopeCap fall back to
// DefaultReadySelectorTopN and DefaultReadySelectorScopeCap.
func NewReadyHub(clock sys.Clock, topN, scopeCap int) *ReadyHub {
	if clock == nil {
		clock = sys.NewRealClock()
	}
	if topN <= 0 {
		topN = queue.DefaultReadySelectorTopN
	}
	if scopeCap <= 0 {
		scopeCap = queue.DefaultReadySelectorScopeCap
	}
	return &ReadyHub{
		clock:              clock,
		topN:               topN,
		scopeCap:           scopeCap,
		ready:              make(map[queue.PointerKey]*readyEntry),
		deferred:           make(map[queue.PointerKey]*readyEntry),
		groups:             make(map[[16]byte]*l4ReadyGroup),
		selectPoppedGroups: make([]*l4ReadyGroup, 0, topN),
		selectCandidates:   make([]scopeCandidate, 0, topN),
		selectPoppedPtrs:   make([]ptrCandidate, 0, scopeCap),
		rng:                rand.New(rand.NewPCG(0x5eed1234, 0x9e3779b9)),
	}
}

// Clock returns the sys.Clock bound to this ReadyHub.
func (h *ReadyHub) Clock() sys.Clock {
	return h.clock
}

// SetResyncing marks the hub as resyncing (e.g. during primary promotion).
// While resyncing, SelectNext and HasDueWork do not serve stale ready state
// and WaitForReady* callers wait for resync completion. Clearing the flag
// (true -> false) closes ResyncDoneCh and wakes all parked waiters.
func (h *ReadyHub) SetResyncing(v bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() {
		h.resyncing.Store(false)
		if h.resyncDone != nil {
			close(h.resyncDone)
			h.resyncDone = nil
		}
		return
	}
	prev := h.resyncing.Swap(v)
	if v && !prev {
		h.resyncDone = make(chan struct{})
	} else if !v && prev {
		if h.resyncDone != nil {
			close(h.resyncDone)
			h.resyncDone = nil
		}
		h.wakeAllLocked()
	}
}

// IsResyncing reports whether ReadyHub is currently being resynchronized from
// an authoritative Table snapshot.
func (h *ReadyHub) IsResyncing() bool {
	return h.resyncing.Load()
}

// ResyncDoneCh returns a channel that is closed once the current resync
// finishes (or an already-closed channel if the hub is not resyncing).
func (h *ReadyHub) ResyncDoneCh() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.resyncDone != nil {
		return h.resyncDone
	}
	return closedReadyChan
}

func (h *ReadyHub) pushSelectableLocked(e *readyEntry) {
	if e.heapIdx >= 0 {
		h.fixSelectableLocked(e)
		return
	}
	l4 := e.ptr.Scope.L4
	g, ok := h.groups[l4]
	if !ok {
		g = &l4ReadyGroup{
			l4:      l4,
			minAtMS: e.minAtMS,
			heapIdx: -1,
		}
		h.groups[l4] = g
		heap.Push(&g.ptrs, e)
		heap.Push(&h.scopeHeap, g)
		h.selectableCount++
		return
	}
	heap.Push(&g.ptrs, e)
	h.selectableCount++
	if newMin := g.ptrs[0].minAtMS; newMin != g.minAtMS {
		g.minAtMS = newMin
		heap.Fix(&h.scopeHeap, g.heapIdx)
	}
}

func (h *ReadyHub) fixSelectableLocked(e *readyEntry) {
	if e.heapIdx < 0 {
		return
	}
	g := h.groups[e.ptr.Scope.L4]
	if g == nil {
		return
	}
	heap.Fix(&g.ptrs, e.heapIdx)
	if newMin := g.ptrs[0].minAtMS; newMin != g.minAtMS {
		g.minAtMS = newMin
		heap.Fix(&h.scopeHeap, g.heapIdx)
	}
}

func (h *ReadyHub) removeSelectableLocked(e *readyEntry) {
	if e.heapIdx < 0 {
		return
	}
	g := h.groups[e.ptr.Scope.L4]
	if g == nil {
		e.heapIdx = -1
		return
	}
	heap.Remove(&g.ptrs, e.heapIdx)
	h.selectableCount--
	if len(g.ptrs) == 0 {
		if g.heapIdx >= 0 {
			heap.Remove(&h.scopeHeap, g.heapIdx)
		}
		delete(h.groups, g.l4)
		return
	}
	if newMin := g.ptrs[0].minAtMS; newMin != g.minAtMS {
		g.minAtMS = newMin
		heap.Fix(&h.scopeHeap, g.heapIdx)
	}
}

func (h *ReadyHub) addOrUpdateDeferredLocked(e *readyEntry) {
	if existing, ok := h.deferred[e.ptr]; ok && existing != e {
		if existing.deferredIdx >= 0 {
			heap.Remove(&h.deferredHeap, existing.deferredIdx)
		}
	}
	h.deferred[e.ptr] = e
	if e.deferredIdx >= 0 {
		heap.Fix(&h.deferredHeap, e.deferredIdx)
	} else {
		heap.Push(&h.deferredHeap, e)
	}
}

func (h *ReadyHub) removeDeferredLocked(e *readyEntry) {
	if e == nil {
		return
	}
	if cur, ok := h.deferred[e.ptr]; ok && cur == e {
		delete(h.deferred, e.ptr)
	}
	if e.deferredIdx >= 0 {
		heap.Remove(&h.deferredHeap, e.deferredIdx)
	}
}

func (h *ReadyHub) removeDeferredByPtrLocked(ptr queue.PointerKey) {
	if existing, ok := h.deferred[ptr]; ok {
		h.removeDeferredLocked(existing)
	}
}

// VerifyInvariants checks internal consistency of ReadyHub's two-level scope
// heap and deferred-entry min-heap. Intended for white-box tests and diagnostics.
func (h *ReadyHub) VerifyInvariants() error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if len(h.deferred) != len(h.deferredHeap) {
		return fmt.Errorf("readyHub: deferred map len (%d) != deferredHeap len (%d)", len(h.deferred), len(h.deferredHeap))
	}
	for i, e := range h.deferredHeap {
		if e.deferredIdx != i {
			return fmt.Errorf("readyHub: deferredHeap[%d].deferredIdx = %d", i, e.deferredIdx)
		}
		if cur, ok := h.deferred[e.ptr]; !ok || cur != e {
			return fmt.Errorf("readyHub: deferredHeap[%d] not in deferred map", i)
		}
		if e.heapIdx >= 0 {
			return fmt.Errorf("readyHub: deferred entry also has heapIdx=%d", e.heapIdx)
		}
		if i > 0 {
			parent := (i - 1) / 2
			if h.deferredHeap.Less(i, parent) {
				return fmt.Errorf("readyHub: deferredHeap order violated at %d < parent %d", i, parent)
			}
		}
	}

	if len(h.groups) != len(h.scopeHeap) {
		return fmt.Errorf("readyHub: groups len (%d) != scopeHeap len (%d)", len(h.groups), len(h.scopeHeap))
	}
	totalSelectable := 0
	for i, g := range h.scopeHeap {
		if g.heapIdx != i {
			return fmt.Errorf("readyHub: scopeHeap[%d].heapIdx = %d", i, g.heapIdx)
		}
		if cur, ok := h.groups[g.l4]; !ok || cur != g {
			return fmt.Errorf("readyHub: scopeHeap[%d] not in groups map", i)
		}
		if len(g.ptrs) == 0 {
			return fmt.Errorf("readyHub: empty l4ReadyGroup %x still in scopeHeap", g.l4)
		}
		if g.minAtMS != g.ptrs[0].minAtMS {
			return fmt.Errorf("readyHub: group minAtMS (%d) != ptrs[0].minAtMS (%d)", g.minAtMS, g.ptrs[0].minAtMS)
		}
		if i > 0 {
			parent := (i - 1) / 2
			if h.scopeHeap.Less(i, parent) {
				return fmt.Errorf("readyHub: scopeHeap order violated at %d < parent %d", i, parent)
			}
		}
		for j, e := range g.ptrs {
			if e.heapIdx != j {
				return fmt.Errorf("readyHub: group ptrs[%d].heapIdx = %d", j, e.heapIdx)
			}
			if e.deferredIdx >= 0 {
				return fmt.Errorf("readyHub: selectable entry has deferredIdx=%d", e.deferredIdx)
			}
			if cur, ok := h.ready[e.ptr]; !ok || cur != e {
				return fmt.Errorf("readyHub: group ptrs[%d] not in ready map", j)
			}
			if j > 0 {
				parent := (j - 1) / 2
				if g.ptrs.Less(j, parent) {
					return fmt.Errorf("readyHub: group ptrs order violated at %d < parent %d", j, parent)
				}
			}
		}
		totalSelectable += len(g.ptrs)
	}
	if totalSelectable != h.selectableCount {
		return fmt.Errorf("readyHub: selectableCount (%d) != sum(group.ptrs) (%d)", h.selectableCount, totalSelectable)
	}
	if totalSelectable+len(h.deferred) != len(h.ready) {
		return fmt.Errorf("readyHub: selectable (%d) + deferred (%d) != ready (%d)", totalSelectable, len(h.deferred), len(h.ready))
	}
	return nil
}

// SetPriorityResolver binds ReadyHub to Table's replicated scopeControl
// priority resolver so ReadyHub never duplicates unpersisted priority state.
func (h *ReadyHub) SetPriorityResolver(fn func(queue.PointerKey) uint16) {
	h.mu.Lock()
	h.resolvePriority = fn
	h.mu.Unlock()
}

// SyncReady replaces the ready set with the authoritative snapshot returned by
// Table.ReadyPointers() (used on startup, crash recovery, and primary
// promotion), honoring Table-owned AwaitingConfirm provisional leases.
func (h *ReadyHub) SyncReady(events []queue.ReadyEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() {
		return
	}
	clear(h.ready)
	clear(h.deferred)
	clear(h.groups)
	clear(h.scopeHeap)
	h.scopeHeap = h.scopeHeap[:0]
	clear(h.deferredHeap)
	h.deferredHeap = h.deferredHeap[:0]
	h.selectableCount = 0

	resyncing := h.resyncing.Load()
	for _, ev := range events {
		if ev.Kind != queue.ReadyEventReady {
			continue
		}
		prio := ev.Priority
		if prio == 0 {
			prio = queue.DefaultScopePriority
		}
		h.nextVer++
		e := &readyEntry{
			ptr:               ev.Pointer,
			routeHash:         ev.Pointer.RouteHash(),
			minAtMS:           ev.MinAtMS,
			count:             ev.Count,
			priority:          prio,
			awaitingConfirm:   ev.AwaitingConfirm,
			confirmDeadlineMS: ev.ProvisionalLeaseUntilMS,
			ver:               h.nextVer,
			heapIdx:           -1,
			deferredIdx:       -1,
		}
		h.ready[ev.Pointer] = e
		if ev.AwaitingConfirm {
			h.addOrUpdateDeferredLocked(e)
			continue
		}
		h.pushSelectableLocked(e)
		if !resyncing {
			h.wakeOneLocked()
		}
	}
}

// OnReadyEvent implements ReadyEventObserver, applying Table-owned readiness
// transitions and authoritative AwaitingConfirm / ProvisionalLeaseUntilMS state.
func (h *ReadyHub) OnReadyEvent(ev queue.ReadyEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() {
		return
	}

	switch ev.Kind {
	case queue.ReadyEventReady:
		prio := ev.Priority
		if prio == 0 {
			prio = queue.DefaultScopePriority
		}
		h.nextVer++
		e, ok := h.ready[ev.Pointer]
		if !ok {
			e = &readyEntry{
				ptr:         ev.Pointer,
				routeHash:   ev.Pointer.RouteHash(),
				minAtMS:     ev.MinAtMS,
				count:       ev.Count,
				priority:    prio,
				ver:         h.nextVer,
				heapIdx:     -1,
				deferredIdx: -1,
			}
			h.ready[ev.Pointer] = e
		} else {
			if ev.IsDelta {
				// Preserve an earlier cold base minAtMS; only lower minAtMS
				// when the hot delta introduces an earlier item.
				if ev.MinAtMS < e.minAtMS {
					e.minAtMS = ev.MinAtMS
				}
				if ev.Count > e.count {
					e.count = ev.Count
				}
			} else {
				e.minAtMS = ev.MinAtMS
				e.count = ev.Count
			}
			e.priority = prio
			e.ver = h.nextVer
		}

		if ev.AwaitingConfirm {
			e.awaitingConfirm = true
			e.confirmDeadlineMS = ev.ProvisionalLeaseUntilMS
			h.removeSelectableLocked(e)
			h.addOrUpdateDeferredLocked(e)
			return
		}

		h.removeDeferredByPtrLocked(ev.Pointer)
		e.awaitingConfirm = false
		e.confirmDeadlineMS = 0
		if e.heapIdx >= 0 {
			h.fixSelectableLocked(e)
		} else {
			h.pushSelectableLocked(e)
		}
		if !h.resyncing.Load() {
			h.wakeOneLocked()
		}

	case queue.ReadyEventEmpty, queue.ReadyEventParked:
		if e, ok := h.ready[ev.Pointer]; ok {
			h.removeSelectableLocked(e)
			delete(h.ready, ev.Pointer)
		}
		h.removeDeferredByPtrLocked(ev.Pointer)
	}
}

// OnPointerReady implements ReadyObserver.
func (h *ReadyHub) OnPointerReady(ptr queue.PointerKey, minAtMS int64, count int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() {
		return
	}

	h.nextVer++
	e, ok := h.ready[ptr]
	if !ok {
		e = &readyEntry{
			ptr:         ptr,
			routeHash:   ptr.RouteHash(),
			minAtMS:     minAtMS,
			count:       count,
			ver:         h.nextVer,
			heapIdx:     -1,
			deferredIdx: -1,
		}
		if deferred, isDeferred := h.deferred[ptr]; isDeferred {
			e.awaitingConfirm = deferred.awaitingConfirm
			e.confirmDeadlineMS = deferred.confirmDeadlineMS
			h.addOrUpdateDeferredLocked(e)
			h.ready[ptr] = e
			return
		}
		h.ready[ptr] = e
		h.pushSelectableLocked(e)
		if !h.resyncing.Load() {
			h.wakeOneLocked()
		}
		return
	}

	e.minAtMS = minAtMS
	e.count = count
	e.ver = h.nextVer
	if _, isDeferred := h.deferred[ptr]; !isDeferred {
		if e.heapIdx >= 0 {
			h.fixSelectableLocked(e)
		} else {
			h.pushSelectableLocked(e)
		}
		if !h.resyncing.Load() {
			h.wakeOneLocked()
		}
	}
}

// OnPointerEmpty implements ReadyObserver.
func (h *ReadyHub) OnPointerEmpty(ptr queue.PointerKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.ready[ptr]; ok {
		h.removeSelectableLocked(e)
		delete(h.ready, ptr)
	}
	h.removeDeferredByPtrLocked(ptr)
}

// OnPointerParked implements ReadyObserver.
func (h *ReadyHub) OnPointerParked(ptr queue.PointerKey, _ int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.ready[ptr]; ok {
		h.removeSelectableLocked(e)
		delete(h.ready, ptr)
	}
	h.removeDeferredByPtrLocked(ptr)
}

// EvictIfVersion removes ptr from the ready set only if its current version
// still equals snapVer. If a concurrent ReadyEventReady bumped the pointer's
// version after SelectNext, this is a clean no-op.
func (h *ReadyHub) EvictIfVersion(ptr queue.PointerKey, snapVer uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.ready[ptr]
	if !ok || e.ver != snapVer {
		return false
	}
	h.removeSelectableLocked(e)
	delete(h.ready, ptr)
	h.removeDeferredByPtrLocked(ptr)
	return true
}

// ParkIfVersion removes ptr from the ready set only if its current version
// still equals snapVer.
func (h *ReadyHub) ParkIfVersion(ptr queue.PointerKey, _ int64, snapVer uint64) bool {
	return h.EvictIfVersion(ptr, snapVer)
}

// UpdateMinAtIfVersion updates ptr's minAtMS/count only if its current version
// still equals snapVer.
func (h *ReadyHub) UpdateMinAtIfVersion(ptr queue.PointerKey, minAtMS int64, count int64, snapVer uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() {
		return false
	}
	e, ok := h.ready[ptr]
	if !ok || e.ver != snapVer {
		return false
	}
	e.minAtMS = minAtMS
	e.count = count
	if _, isDeferred := h.deferred[ptr]; !isDeferred {
		if e.heapIdx >= 0 {
			h.fixSelectableLocked(e)
		} else {
			h.pushSelectableLocked(e)
		}
		if !h.resyncing.Load() {
			h.wakeOneLocked()
		}
	}
	return true
}

// DeferTransientIfVersion places a brief transient deferral on ptr only if its
// current version still equals snapVer.
func (h *ReadyHub) DeferTransientIfVersion(ptr queue.PointerKey, deadlineMS int64, snapVer uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.ready[ptr]
	if !ok || e.ver != snapVer {
		return false
	}
	if existing, isDeferred := h.deferred[ptr]; isDeferred && existing.awaitingConfirm {
		if deadlineMS > existing.confirmDeadlineMS {
			existing.confirmDeadlineMS = deadlineMS
			h.addOrUpdateDeferredLocked(existing)
		}
		return true
	}
	e.confirmDeadlineMS = deadlineMS
	h.removeSelectableLocked(e)
	h.addOrUpdateDeferredLocked(e)
	return true
}

// DeferTransient briefly keeps ptr out of the ready selection heap without
// marking it as awaitingConfirm so ClaimWork never spins on a temporarily
// unclaimable pointer (e.g. sequential-busy or concurrent pendingClaims).
func (h *ReadyHub) DeferTransient(ptr queue.PointerKey, deadlineMS int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.ready[ptr]
	if !ok {
		return
	}
	if existing, isDeferred := h.deferred[ptr]; isDeferred && existing.awaitingConfirm {
		if deadlineMS > existing.confirmDeadlineMS {
			existing.confirmDeadlineMS = deadlineMS
			h.addOrUpdateDeferredLocked(existing)
		}
		return
	}
	e.confirmDeadlineMS = deadlineMS
	h.removeSelectableLocked(e)
	h.addOrUpdateDeferredLocked(e)
}

// ReleaseExpiredDeferrals releases any deferrals whose deadline has passed and
// wakes a waiting worker for each released pointer (unless resyncing).
func (h *ReadyHub) ReleaseExpiredDeferrals(nowMS int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	before := h.selectableCount
	h.releaseExpiredDeferralsLocked(nowMS)
	if !h.resyncing.Load() {
		for i := before; i < h.selectableCount; i++ {
			h.wakeOneLocked()
		}
	}
}

func (h *ReadyHub) releaseExpiredDeferralsLocked(nowMS int64) int64 {
	for len(h.deferredHeap) > 0 && h.deferredHeap[0].confirmDeadlineMS <= nowMS {
		e := heap.Pop(&h.deferredHeap).(*readyEntry)
		delete(h.deferred, e.ptr)
		e.awaitingConfirm = false
		e.confirmDeadlineMS = 0
		if cur, stillReady := h.ready[e.ptr]; stillReady && cur == e && e.heapIdx < 0 {
			h.nextVer++
			e.ver = h.nextVer
			h.pushSelectableLocked(e)
		}
	}
	if len(h.deferredHeap) > 0 {
		return h.deferredHeap[0].confirmDeadlineMS
	}
	return 0
}

// IsAwaitingConfirm reports whether ptr is currently deferred in awaitingConfirm.
func (h *ReadyHub) IsAwaitingConfirm(ptr queue.PointerKey) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.deferred[ptr]
	return ok && e.awaitingConfirm
}

func (h *ReadyHub) entryPriorityLocked(e *readyEntry) uint16 {
	if h.resolvePriority != nil {
		if p := h.resolvePriority(e.ptr); p > 0 {
			return p
		}
	}
	if e.priority > 0 {
		return e.priority
	}
	return queue.DefaultScopePriority
}

func (h *ReadyHub) effectivePriorityLocked(ptr queue.PointerKey) uint16 {
	if h.resolvePriority != nil {
		if p := h.resolvePriority(ptr); p > 0 {
			return p
		}
	}
	if e, ok := h.ready[ptr]; ok && e.priority > 0 {
		return e.priority
	}
	return queue.DefaultScopePriority
}

// EffectivePriority returns the resolved scheduling weight for ptr
// (Pointer -> L4 -> L3 -> L2 -> L1 -> DefaultScopePriority).
func (h *ReadyHub) EffectivePriority(ptr queue.PointerKey) uint16 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.effectivePriorityLocked(ptr)
}

// SelectSeq returns the number of successful pointer selections performed by
// SelectNext.
func (h *ReadyHub) SelectSeq() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.selectSeq
}

// WaiterCount returns the number of currently parked WaitForReady* callers.
func (h *ReadyHub) WaiterCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.waitCount
}

// SelectNext picks the next due ready pointer and returns the readiness
// version for ClaimWork.  the first pick in each EarliestDuePickInterval
// cycle takes the bucket with the earliest due work.  the other picks use
// weights among a limited set of scopes and buckets.
func (h *ReadyHub) SelectNext(nowMS, lookaheadMS int64) (queue.PointerKey, uint16, int64, uint64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed.Load() || h.resyncing.Load() {
		return queue.PointerKey{}, 0, 0, 0, false
	}

	earliestDeferralMS := h.releaseExpiredDeferralsLocked(nowMS)
	cutoffMS := nowMS + lookaheadMS

	if len(h.scopeHeap) == 0 || h.scopeHeap[0].minAtMS > cutoffMS {
		var nextWakeMS int64
		if len(h.scopeHeap) > 0 {
			nextWakeMS = h.scopeHeap[0].minAtMS - lookaheadMS
		}
		if earliestDeferralMS > 0 && (nextWakeMS == 0 || earliestDeferralMS < nextWakeMS) {
			nextWakeMS = earliestDeferralMS
		}
		return queue.PointerKey{}, 0, nextWakeMS, 0, false
	}

	seq := h.selectSeq
	h.selectSeq++

	if seq%queue.EarliestDuePickInterval == 0 {
		e := h.scopeHeap[0].ptrs[0]
		return e.ptr, h.entryPriorityLocked(e), 0, e.ver, true
	}

	var winG *l4ReadyGroup
	if len(h.scopeHeap) == 1 {
		winG = h.scopeHeap[0]
	} else {
		poppedGroups := h.selectPoppedGroups[:0]
		candidates := h.selectCandidates[:0]
		var totalWeight uint64

		for len(h.scopeHeap) > 0 && len(candidates) < h.topN {
			if h.scopeHeap[0].minAtMS > cutoffMS {
				break
			}
			g := heap.Pop(&h.scopeHeap).(*l4ReadyGroup)
			poppedGroups = append(poppedGroups, g)

			w := h.entryPriorityLocked(g.ptrs[0])
			if w == 0 {
				w = 1
			}
			gw := uint64(w) * uint64(min(len(g.ptrs), h.scopeCap))
			candidates = append(candidates, scopeCandidate{group: g, weight: gw})
			totalWeight += gw
		}
		for _, g := range poppedGroups {
			heap.Push(&h.scopeHeap, g)
		}

		if len(candidates) == 0 {
			winG = h.scopeHeap[0]
		} else if len(candidates) == 1 {
			winG = candidates[0].group
		} else {
			target := h.rng.Uint64N(totalWeight)
			var acc uint64
			winG = candidates[len(candidates)-1].group
			for _, c := range candidates {
				acc += c.weight
				if target < acc {
					winG = c.group
					break
				}
			}
		}

		clear(poppedGroups)
		h.selectPoppedGroups = poppedGroups[:0]
		clear(candidates)
		h.selectCandidates = candidates[:0]
	}

	if len(winG.ptrs) == 1 || h.scopeCap <= 1 {
		e := winG.ptrs[0]
		w := h.entryPriorityLocked(e)
		if w == 0 {
			w = 1
		}
		return e.ptr, w, 0, e.ver, true
	}

	// Pop up to scopeCap due entries from winG.ptrs and select weighted by
	// each entry's effective priority (honoring per-pointer overrides).
	poppedPtrs := h.selectPoppedPtrs[:0]
	var ptrTotalWeight uint64
	for len(winG.ptrs) > 0 && len(poppedPtrs) < h.scopeCap {
		if winG.ptrs[0].minAtMS > cutoffMS {
			break
		}
		e := heap.Pop(&winG.ptrs).(*readyEntry)
		w := h.entryPriorityLocked(e)
		if w == 0 {
			w = 1
		}
		poppedPtrs = append(poppedPtrs, ptrCandidate{entry: e, weight: w})
		ptrTotalWeight += uint64(w)
	}
	for _, c := range poppedPtrs {
		heap.Push(&winG.ptrs, c.entry)
	}

	var chosen ptrCandidate
	if len(poppedPtrs) == 1 {
		chosen = poppedPtrs[0]
	} else {
		target := h.rng.Uint64N(ptrTotalWeight)
		var acc uint64
		chosen = poppedPtrs[len(poppedPtrs)-1]
		for _, c := range poppedPtrs {
			acc += uint64(c.weight)
			if target < acc {
				chosen = c
				break
			}
		}
	}

	clear(poppedPtrs)
	h.selectPoppedPtrs = poppedPtrs[:0]

	return chosen.entry.ptr, chosen.weight, 0, chosen.entry.ver, true
}

// HasDueWork reports whether ReadyHub currently has at least one selectable
// pointer due within lookaheadMS at nowMS (and is not closed or resyncing).
func (h *ReadyHub) HasDueWork(nowMS, lookaheadMS int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() || h.resyncing.Load() {
		return false
	}
	return len(h.scopeHeap) > 0 && h.scopeHeap[0].minAtMS <= nowMS+lookaheadMS
}

// WakeOne wakes the oldest sleeping WaitForReady* caller, if any.
func (h *ReadyHub) WakeOne() {
	h.mu.Lock()
	h.wakeOneLocked()
	h.mu.Unlock()
}

// WakeAll wakes every sleeping WaitForReady* caller (used on Fence after
// closing FenceCh and when a resync completes).
func (h *ReadyHub) WakeAll() {
	h.mu.Lock()
	h.wakeAllLocked()
	h.mu.Unlock()
}

// NotifyExternalReady wakes parked waiters when disk-only readiness changes
// occur outside resident DRAM pointer events (such as unpausing a scope whose
// ready pointers are currently evicted to ColdIndex).
// SeedColdReady inserts or updates discovered evicted ready pointers without
// overwriting an earlier hot entry or disturbing deferred entries. Returns the
// number of selectable pointers added or moved earlier.
func (h *ReadyHub) SeedColdReady(events []queue.ReadyEvent) int {
	if len(events) == 0 {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() || h.resyncing.Load() {
		return 0
	}
	seeded := 0
	for _, ev := range events {
		if ev.Kind != queue.ReadyEventReady {
			continue
		}
		prio := ev.Priority
		if prio == 0 {
			prio = queue.DefaultScopePriority
		}
		if e, ok := h.ready[ev.Pointer]; ok {
			if e.awaitingConfirm || e.deferredIdx >= 0 {
				// Do not un-defer a pointer awaiting confirmation or transient defer;
				// preserve any earlier cold timestamp if present.
				if ev.MinAtMS < e.minAtMS {
					e.minAtMS = ev.MinAtMS
				}
				if ev.Count > e.count {
					e.count = ev.Count
				}
				continue
			}
			changed := false
			if ev.MinAtMS < e.minAtMS {
				e.minAtMS = ev.MinAtMS
				changed = true
			}
			if ev.Count > e.count {
				e.count = ev.Count
			}
			if prio != e.priority {
				e.priority = prio
				changed = true
			}
			if changed {
				h.nextVer++
				e.ver = h.nextVer
				h.fixSelectableLocked(e)
				seeded++
			}
			continue
		}
		h.nextVer++
		e := &readyEntry{
			ptr:         ev.Pointer,
			routeHash:   ev.Pointer.RouteHash(),
			minAtMS:     ev.MinAtMS,
			count:       ev.Count,
			priority:    prio,
			ver:         h.nextVer,
			heapIdx:     -1,
			deferredIdx: -1,
		}
		h.ready[ev.Pointer] = e
		h.pushSelectableLocked(e)
		seeded++
	}
	if seeded > 1 {
		h.wakeOneLocked()
	}
	return seeded
}

// ExternalGen returns a monotonically increasing counter bumped under h.mu on
// every NotifyExternalReady call so ClaimWork can avoid lost wakeups when
// probing evicted ready pointers before parking.
func (h *ReadyHub) ExternalGen() uint64 {
	return h.externalGen.Load()
}

// HasPendingExternalProbe reports whether a Table-side external readiness
// notification (or a previously discovered future cold-ready wake timestamp)
// requires probing evicted ready pointers before selecting from ReadyHub.
func (h *ReadyHub) HasPendingExternalProbe(cutoffMS int64) bool {
	if h.externalGen.Load() != h.probedExternalGen.Load() {
		return true
	}
	if nextAt := h.nextExternalProbeAtMS.Load(); nextAt > 0 && cutoffMS >= nextAt {
		return true
	}
	return false
}

// MarkExternalProbeDone records that evicted ready pointers were probed at
// seenGen (with an optional earliest future wake timestamp nextWakeAtMS).
func (h *ReadyHub) MarkExternalProbeDone(seenGen uint64, nextWakeAtMS int64, hasNextWake bool) {
	h.mu.Lock()
	if seenGen > h.probedExternalGen.Load() {
		h.probedExternalGen.Store(seenGen)
	}
	if h.externalGen.Load() == seenGen {
		if hasNextWake && nextWakeAtMS > 0 {
			h.nextExternalProbeAtMS.Store(nextWakeAtMS)
		} else {
			h.nextExternalProbeAtMS.Store(0)
		}
	}
	h.mu.Unlock()
}

// NotifyExternalReady wakes parked ClaimWork waiters after a Table-side change
// (such as unpausing a scope or unparking an evicted delta) may have made
// disk-only evicted ready pointers claimable.
func (h *ReadyHub) NotifyExternalReady() {
	h.mu.Lock()
	h.nextExternalProbeAtMS.Store(0)
	h.externalGen.Add(1)
	if !h.closed.Load() && !h.resyncing.Load() {
		h.wakeAllLocked()
	}
	h.mu.Unlock()
}

func (h *ReadyHub) enqueueWaiterLocked(w *readyWaiter) {
	w.prev = h.waitTail
	w.next = nil
	w.linked = true
	if h.waitTail != nil {
		h.waitTail.next = w
	} else {
		h.waitHead = w
	}
	h.waitTail = w
	h.waitCount++
}

func (h *ReadyHub) unlinkWaiterLocked(w *readyWaiter) {
	if !w.linked {
		return
	}
	if w.prev != nil {
		w.prev.next = w.next
	} else {
		h.waitHead = w.next
	}
	if w.next != nil {
		w.next.prev = w.prev
	} else {
		h.waitTail = w.prev
	}
	w.prev = nil
	w.next = nil
	w.linked = false
	h.waitCount--
}

func (h *ReadyHub) wakeOneLocked() {
	for h.waitHead != nil {
		w := h.waitHead
		h.unlinkWaiterLocked(w)
		if !w.done {
			w.done = true
			close(w.ch)
			return
		}
	}
}

func (h *ReadyHub) wakeAllLocked() {
	for h.waitHead != nil {
		w := h.waitHead
		h.unlinkWaiterLocked(w)
		if !w.done {
			w.done = true
			close(w.ch)
		}
	}
}

// WaitForReady parks the caller in FIFO order until a pointer becomes ready
// within lookaheadMS, wakeAtMS / timeout elapses on the hub's sys.Clock, ctx
// is canceled, or the hub closes.
func (h *ReadyHub) WaitForReady(ctx context.Context, lookaheadMS, wakeAtMS int64, timeout time.Duration) error {
	return h.WaitForReadyWithAbort(ctx, nil, lookaheadMS, wakeAtMS, timeout)
}

// WaitForReadyWithAbort parks the caller in FIFO order like WaitForReady, and
// also returns ErrWaitAborted immediately if abortCh is closed (e.g. a shard
// FenceCh). All timing uses the hub's sys.Clock exclusively.
func (h *ReadyHub) WaitForReadyWithAbort(ctx context.Context, abortCh <-chan struct{}, lookaheadMS, wakeAtMS int64, timeout time.Duration) error {
	return h.WaitForReadyWithAbortAt(ctx, abortCh, h.clock.NowMS(), lookaheadMS, wakeAtMS, timeout)
}

// WaitForReadyWithAbortAt behaves like WaitForReadyWithAbort but evaluates due
// readiness and wakeAtMS offsets relative to caller-provided nowMS (e.g.
// Table.EffectiveNowMS(clock.NowMS()) after failover with a lagging local clock).
func (h *ReadyHub) WaitForReadyWithAbortAt(ctx context.Context, abortCh <-chan struct{}, nowMS, lookaheadMS, wakeAtMS int64, timeout time.Duration) error {
	return h.waitForReadyWithAbortAt(ctx, abortCh, nowMS, lookaheadMS, wakeAtMS, timeout, false, 0)
}

// WaitForReadyWithAbortAtGen is like WaitForReadyWithAbortAt, returning
// immediately if NotifyExternalReady ran since seenExternalGen was sampled so
// disk-only unpause/unpark wakes racing with a cold-ready probe are never lost.
func (h *ReadyHub) WaitForReadyWithAbortAtGen(ctx context.Context, abortCh <-chan struct{}, nowMS, lookaheadMS, wakeAtMS int64, timeout time.Duration, seenExternalGen uint64) error {
	return h.waitForReadyWithAbortAt(ctx, abortCh, nowMS, lookaheadMS, wakeAtMS, timeout, true, seenExternalGen)
}

func (h *ReadyHub) waitForReadyWithAbortAt(ctx context.Context, abortCh <-chan struct{}, nowMS, lookaheadMS, wakeAtMS int64, timeout time.Duration, checkExtGen bool, seenExternalGen uint64) error {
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

	h.mu.Lock()
	if h.closed.Load() {
		h.mu.Unlock()
		return queue.ErrClosed
	}
	if checkExtGen && h.externalGen.Load() != seenExternalGen {
		h.mu.Unlock()
		return nil
	}
	if cur := h.clock.NowMS(); cur > nowMS {
		nowMS = cur
	}
	if !h.resyncing.Load() && len(h.scopeHeap) > 0 && h.scopeHeap[0].minAtMS <= nowMS+lookaheadMS {
		h.mu.Unlock()
		return nil
	}
	w := &readyWaiter{ch: make(chan struct{})}
	h.enqueueWaiterLocked(w)
	h.mu.Unlock()

	cleanup := func(woken bool) {
		h.mu.Lock()
		wasPopped := !w.linked
		w.done = true
		h.unlinkWaiterLocked(w)
		// If WakeOne() popped this waiter right as it exited due to cancel,
		// abort, or timeout without consuming the wake, pass the baton to the
		// next parked waiter so a wake is never lost.
		if !woken && wasPopped && !h.closed.Load() {
			h.wakeOneLocked()
		}
		h.mu.Unlock()
	}

	// Re-check abortCh after registering waiter so a fence that closed abortCh
	// and called WakeAll concurrently cannot be missed.
	select {
	case <-abortCh:
		cleanup(false)
		return ErrWaitAborted
	default:
	}

	waitDur := timeout
	if wakeAtMS > 0 {
		untilWake := time.Duration(wakeAtMS-nowMS) * time.Millisecond
		if untilWake < time.Millisecond {
			untilWake = time.Millisecond
		}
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

// Close permanently shuts down the ReadyHub and wakes all waiting goroutines.
func (h *ReadyHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() {
		return
	}
	h.closed.Store(true)
	h.resyncing.Store(false)
	if h.resyncDone != nil {
		close(h.resyncDone)
		h.resyncDone = nil
	}
	h.wakeAllLocked()
}
