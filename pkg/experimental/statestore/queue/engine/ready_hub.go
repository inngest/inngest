package engine

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"math/bits"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// DefaultReadyHubOverflowProbeInterval sets how many successful claims run
	// between active-claim overflow probes when ReadyHub is overflowed or
	// evicted ready pointers exist (8). Halved from 16 to discover overflowed
	// and cold-evicted pointers twice as fast under high cardinality.
	// Higher: lower probe scan CPU/IOPS on the claim hot path, at the cost of
	// slower discovery and higher tail latency for overflowed pointers.
	// Lower: faster overflow discovery, at the cost of more frequent DRAM/cold
	// probe scans per claim.
	DefaultReadyHubOverflowProbeInterval uint64 = 8
	// DefaultReadyHubRotationDispatchInterval sets how many SelectNext picks run
	// between guaranteed dispatch turns for queued overflow-rotation candidates
	// (4). Halved from 8 to cut starvation tail latency when many tenants
	// overflow a bounded ReadyHub.
	// Higher: lets resident high-priority/earliest entries dominate longer, at
	// the cost of slower draining for overflowed tenants.
	// Lower: faster anti-starvation drain of rotated candidates, at the cost of
	// giving a larger share of picks to overflowed buckets over top-priority ones.
	DefaultReadyHubRotationDispatchInterval uint64 = 4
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

// ReadyHubOptions configures ReadyHub's selector weights, memory bounds, and
// overflow rotation cadence. Zero MaxEntries and MaxEntriesPerScope leave the
// hub unbounded (matching NewReadyHub).
type ReadyHubOptions struct {
	Clock                    sys.Clock
	TopN                     int    // retained for config compatibility; weighted selection now samples all due L4 scopes in O(log G)
	ScopeCap                 int
	MaxEntries               int    // 0 = unbounded total ready+deferred entries
	MaxEntriesPerScope       int    // 0 = unbounded per-L4 ready+deferred entries
	OverflowProbeInterval    uint64 // default DefaultReadyHubOverflowProbeInterval (8)
	RotationDispatchInterval uint64 // default DefaultReadyHubRotationDispatchInterval (4)
}

type dramProbeCursor struct {
	stripe int
	offset int
}

type coldProbeCursor struct {
	hasCursor        bool
	afterMinAtMS     int64
	afterScopeL4     [16]byte
	hasPtrCursor     bool
	afterPtrMinAtMS  int64
	afterPointerHash coldqueue.PointerHash
	resumeStage      ColdReadyScanStage
	beforeEpoch      uint64
	resumeColdCount  int64
	resumeSpillEpoch uint64
	// MVCC snapshot identity captured with this cursor so intra-slot epoch
	// fields are revalidated cleanly if writes advance the epoch between calls.
	snapshotMaxValid uint64
	snapshotAborted  []EpochRange
}

func cloneColdProbeCursor(c coldProbeCursor) coldProbeCursor {
	if len(c.snapshotAborted) > 0 {
		c.snapshotAborted = slices.Clone(c.snapshotAborted)
	} else {
		c.snapshotAborted = nil
	}
	return c
}

type readyEntry struct {
	ptr               queue.PointerKey
	routeHash         uint64
	minAtMS           int64
	count             int64
	priority          uint16
	awaitingConfirm   bool
	confirmDeadlineMS int64
	ver               uint64
	authSeq           uint64
	heapIdx           int  // index in owning l4ReadyGroup.ptrs (min-heap, -1 if not in heap)
	scopeMaxHeapIdx   int  // index in owning l4ReadyGroup.ptrsMax (max-heap, -1 if not in heap)
	maxHeapIdx        int  // index in ReadyHub.selectableMaxHeap (max-heap, -1 if not in heap)
	deferredIdx       int  // index in ReadyHub.deferredHeap (min-heap, -1 if not in heap)
	deferredMaxIdx    int  // index in ReadyHub.deferredMaxHeap (max-heap, -1 if not in heap)
	scopeDefMaxIdx    int  // index in ReadyHub.scopeDeferredMax[l4] (max-heap, -1 if not in heap)
	inRotationQueue   bool // true iff linked into ReadyHub's intrusive rotation FIFO
	rotPrev           *readyEntry
	rotNext           *readyEntry
}

func newReadyEntry(ev queue.ReadyEvent, prio uint16, ver uint64) *readyEntry {
	return &readyEntry{
		ptr:               ev.Pointer,
		routeHash:         ev.Pointer.RouteHash(),
		minAtMS:           ev.MinAtMS,
		count:             ev.Count,
		priority:          prio,
		awaitingConfirm:   ev.AwaitingConfirm,
		confirmDeadlineMS: ev.ProvisionalLeaseUntilMS,
		ver:               ver,
		authSeq:           ev.EventSeq,
		heapIdx:           -1,
		scopeMaxHeapIdx:   -1,
		maxHeapIdx:        -1,
		deferredIdx:       -1,
		deferredMaxIdx:    -1,
		scopeDefMaxIdx:    -1,
	}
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

type scopeReadyMaxHeap []*readyEntry

func (h scopeReadyMaxHeap) Len() int { return len(h) }
func (h scopeReadyMaxHeap) Less(i, j int) bool {
	if h[i].minAtMS != h[j].minAtMS {
		return h[i].minAtMS > h[j].minAtMS
	}
	return h[i].routeHash > h[j].routeHash
}

func (h scopeReadyMaxHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].scopeMaxHeapIdx = i
	h[j].scopeMaxHeapIdx = j
}

func (h *scopeReadyMaxHeap) Push(x any) {
	e := x.(*readyEntry)
	e.scopeMaxHeapIdx = len(*h)
	*h = append(*h, e)
}

func (h *scopeReadyMaxHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.scopeMaxHeapIdx = -1
	*h = old[:n-1]
	return e
}

type globalReadyMaxHeap []*readyEntry

func (h globalReadyMaxHeap) Len() int { return len(h) }
func (h globalReadyMaxHeap) Less(i, j int) bool {
	if h[i].minAtMS != h[j].minAtMS {
		return h[i].minAtMS > h[j].minAtMS
	}
	return h[i].routeHash > h[j].routeHash
}

func (h globalReadyMaxHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].maxHeapIdx = i
	h[j].maxHeapIdx = j
}

func (h *globalReadyMaxHeap) Push(x any) {
	e := x.(*readyEntry)
	e.maxHeapIdx = len(*h)
	*h = append(*h, e)
}

func (h *globalReadyMaxHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.maxHeapIdx = -1
	*h = old[:n-1]
	return e
}

type l4ReadyGroup struct {
	l4        [16]byte
	ptrs      readyMinHeap      // min-heap of selectable *readyEntry for this L4 scope
	ptrsMax   scopeReadyMaxHeap // max-heap of selectable *readyEntry for O(log N) scope eviction
	minAtMS   int64             // cached ptrs[0].minAtMS
	dueIdx    int               // 0-based index in ReadyHub.dueTree.groups (-1 if in futureHeap)
	dueWeight uint64            // cached weight in ReadyHub.dueTree (0 if not due)
	dueMinIdx int               // index in ReadyHub.dueMinHeap (-1 if not due)
	dueMaxIdx int               // index in ReadyHub.dueMaxHeap (-1 if not due)
	futureIdx int               // index in ReadyHub.futureHeap (-1 if due)
}

func l4GroupLessMin(a, b *l4ReadyGroup) bool {
	if a.minAtMS != b.minAtMS {
		return a.minAtMS < b.minAtMS
	}
	return bytes.Compare(a.l4[:], b.l4[:]) < 0
}

type l4FutureMinHeap []*l4ReadyGroup

func (h l4FutureMinHeap) Len() int           { return len(h) }
func (h l4FutureMinHeap) Less(i, j int) bool { return l4GroupLessMin(h[i], h[j]) }

func (h l4FutureMinHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].futureIdx = i
	h[j].futureIdx = j
}

func (h *l4FutureMinHeap) Push(x any) {
	g := x.(*l4ReadyGroup)
	g.futureIdx = len(*h)
	*h = append(*h, g)
}

func (h *l4FutureMinHeap) Pop() any {
	old := *h
	n := len(old)
	g := old[n-1]
	old[n-1] = nil
	g.futureIdx = -1
	*h = old[:n-1]
	return g
}

type l4DueMinHeap []*l4ReadyGroup

func (h l4DueMinHeap) Len() int           { return len(h) }
func (h l4DueMinHeap) Less(i, j int) bool { return l4GroupLessMin(h[i], h[j]) }

func (h l4DueMinHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].dueMinIdx = i
	h[j].dueMinIdx = j
}

func (h *l4DueMinHeap) Push(x any) {
	g := x.(*l4ReadyGroup)
	g.dueMinIdx = len(*h)
	*h = append(*h, g)
}

func (h *l4DueMinHeap) Pop() any {
	old := *h
	n := len(old)
	g := old[n-1]
	old[n-1] = nil
	g.dueMinIdx = -1
	*h = old[:n-1]
	return g
}

type l4DueMaxHeap []*l4ReadyGroup

func (h l4DueMaxHeap) Len() int           { return len(h) }
func (h l4DueMaxHeap) Less(i, j int) bool { return l4GroupLessMin(h[j], h[i]) }

func (h l4DueMaxHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].dueMaxIdx = i
	h[j].dueMaxIdx = j
}

func (h *l4DueMaxHeap) Push(x any) {
	g := x.(*l4ReadyGroup)
	g.dueMaxIdx = len(*h)
	*h = append(*h, g)
}

func (h *l4DueMaxHeap) Pop() any {
	old := *h
	n := len(old)
	g := old[n-1]
	old[n-1] = nil
	g.dueMaxIdx = -1
	*h = old[:n-1]
	return g
}

// dueScopeTree indexes all due-now L4 scopes (minAtMS <= lastCutoffMS) in a
// dense 0-indexed slice paired with a 1-indexed Fenwick tree (binary indexed
// tree) of scope weights. Append, swap-remove, weight update, and binary-lifting
// weighted lookup are all O(log G) with zero heap allocations on SelectNext.
type dueScopeTree struct {
	groups      []*l4ReadyGroup
	bit         []uint64 // 1-indexed; bit[0] unused, len(bit) == len(groups)+1 when non-empty
	totalWeight uint64
}

func (t *dueScopeTree) add(g *l4ReadyGroup, weight uint64) {
	if len(t.bit) == 0 {
		t.bit = append(t.bit, 0)
	}
	idx := len(t.groups)
	g.dueIdx = idx
	g.dueWeight = weight
	t.groups = append(t.groups, g)

	pos := idx + 1
	parent := pos - (pos & -pos)
	sum := weight
	for j := pos - 1; j > parent; j -= j & -j {
		sum += t.bit[j]
	}
	t.bit = append(t.bit, sum)
	t.totalWeight += weight
}

func (t *dueScopeTree) update(g *l4ReadyGroup, newWeight uint64) {
	if g.dueIdx < 0 || g.dueWeight == newWeight {
		return
	}
	diff := newWeight - g.dueWeight
	g.dueWeight = newWeight
	t.totalWeight += diff
	n := len(t.groups)
	for pos := g.dueIdx + 1; pos <= n; pos += pos & -pos {
		t.bit[pos] += diff
	}
}

func (t *dueScopeTree) remove(g *l4ReadyGroup) {
	idx := g.dueIdx
	if idx < 0 {
		return
	}
	n := len(t.groups)
	lastIdx := n - 1
	removedWeight := g.dueWeight
	t.totalWeight -= removedWeight

	if idx == lastIdx {
		t.groups[lastIdx] = nil
		t.groups = t.groups[:lastIdx]
		t.bit = t.bit[:n]
		g.dueIdx = -1
		g.dueWeight = 0
		return
	}

	last := t.groups[lastIdx]
	t.groups[idx] = last
	last.dueIdx = idx
	t.groups[lastIdx] = nil
	t.groups = t.groups[:lastIdx]
	// Dropping bit[n] never disturbs bit[1..lastIdx] because every Fenwick cell
	// at p <= lastIdx only covers indices <= p < n.
	t.bit = t.bit[:n]

	if diff := last.dueWeight - removedWeight; diff != 0 {
		for pos := idx + 1; pos <= lastIdx; pos += pos & -pos {
			t.bit[pos] += diff
		}
	}

	g.dueIdx = -1
	g.dueWeight = 0
}

// findByWeight returns the first group whose cumulative weight strictly exceeds
// target (0 <= target < totalWeight) using O(log G) Fenwick binary lifting.
func (t *dueScopeTree) findByWeight(target uint64) *l4ReadyGroup {
	n := len(t.groups)
	if n == 0 {
		return nil
	}
	if n == 1 {
		return t.groups[0]
	}
	pos := 0
	for step := 1 << (bits.Len(uint(n)) - 1); step > 0; step >>= 1 {
		next := pos + step
		if next <= n && t.bit[next] <= target {
			target -= t.bit[next]
			pos = next
		}
	}
	if pos >= n {
		return t.groups[n-1]
	}
	return t.groups[pos]
}

func (t *dueScopeTree) clear() {
	clear(t.groups)
	t.groups = t.groups[:0]
	t.bit = t.bit[:0]
	t.totalWeight = 0
}

func deferredEntryLessMin(a, b *readyEntry) bool {
	if a.confirmDeadlineMS != b.confirmDeadlineMS {
		return a.confirmDeadlineMS < b.confirmDeadlineMS
	}
	if a.routeHash != b.routeHash {
		return a.routeHash < b.routeHash
	}
	if a.ptr.BucketID != b.ptr.BucketID {
		return a.ptr.BucketID < b.ptr.BucketID
	}
	return a.ptr.KeyHash < b.ptr.KeyHash
}

type deferredEntryHeap []*readyEntry

func (h deferredEntryHeap) Len() int           { return len(h) }
func (h deferredEntryHeap) Less(i, j int) bool { return deferredEntryLessMin(h[i], h[j]) }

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

type deferredEntryMaxHeap []*readyEntry

func (h deferredEntryMaxHeap) Len() int           { return len(h) }
func (h deferredEntryMaxHeap) Less(i, j int) bool { return deferredEntryLessMin(h[j], h[i]) }

func (h deferredEntryMaxHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].deferredMaxIdx = i
	h[j].deferredMaxIdx = j
}

func (h *deferredEntryMaxHeap) Push(x any) {
	e := x.(*readyEntry)
	e.deferredMaxIdx = len(*h)
	*h = append(*h, e)
}

func (h *deferredEntryMaxHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.deferredMaxIdx = -1
	*h = old[:n-1]
	return e
}

type scopeDeferredMaxHeap []*readyEntry

func (h scopeDeferredMaxHeap) Len() int           { return len(h) }
func (h scopeDeferredMaxHeap) Less(i, j int) bool { return deferredEntryLessMin(h[j], h[i]) }

func (h scopeDeferredMaxHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].scopeDefMaxIdx = i
	h[j].scopeDefMaxIdx = j
}

func (h *scopeDeferredMaxHeap) Push(x any) {
	e := x.(*readyEntry)
	e.scopeDefMaxIdx = len(*h)
	*h = append(*h, e)
}

func (h *scopeDeferredMaxHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.scopeDefMaxIdx = -1
	*h = old[:n-1]
	return e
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

// ReadyHub tracks ready pointers and wakes waiting callers in order. It defers
// pointers while a provisional lease awaits confirmation. SelectNext uses scope
// priorities, EarliestDuePickInterval, and periodic rotation dispatch turns to
// choose a pointer while enforcing optional memory bounds across selectable and
// deferred entries combined.
//
// All time measurements and timers use the injected sys.Clock (no direct wall
// clock calls). ReadyHub.mu has lockrank.QueueReady [36] and is a strict leaf
// lock: it must never be held while acquiring any Table or Shard lock.
type ReadyHub struct {
	mu       lockrank.Mutex[lockrank.QueueReady]
	clock    sys.Clock
	closed   atomic.Bool
	scopeCap int

	maxEntries               atomic.Int64
	maxEntriesPerScope       atomic.Int64
	overflowProbeInterval    uint64
	rotationDispatchInterval uint64

	resyncing  atomic.Bool
	resyncDone chan struct{}

	ready             map[queue.PointerKey]*readyEntry
	deferred          map[queue.PointerKey]*readyEntry
	deferredHeap      deferredEntryHeap
	deferredMaxHeap   deferredEntryMaxHeap
	scopeDeferredMax  map[[16]byte]*scopeDeferredMaxHeap
	scopeTotalCount   map[[16]byte]int
	groups            map[[16]byte]*l4ReadyGroup
	dueTree           dueScopeTree    // due-now L4 scopes (minAtMS <= lastCutoffMS) for O(log G) weighted selection
	dueMinHeap        l4DueMinHeap    // min-heap over due scopes for O(1) earliest-due SLA & HasDueWork
	dueMaxHeap        l4DueMaxHeap    // max-heap over due scopes for O(k log G) demotion when cutoffMS decreases
	futureHeap        l4FutureMinHeap // min-heap over future L4 scopes (minAtMS > lastCutoffMS, or all before first SelectNext)
	hasCutoff         bool
	lastCutoffMS      int64
	selectableMaxHeap globalReadyMaxHeap
	selectableCount   int

	// Intrusive FIFO queue of selectable entries admitted or refreshed by
	// rotating overflow probes. Every entry in this list is already inside
	// h.ready (zero extra capacity beyond maxEntries/maxEntriesPerScope).
	rotHead               *readyEntry
	rotTail               *readyEntry
	rotLen                int
	dispatchesSinceRotate uint64

	waitHead        *readyWaiter
	waitTail        *readyWaiter
	waitCount       int
	wakeSink        atomic.Pointer[func(wake int)]
	pendingSinkWake int

	// Reusable scratch buffer for zero-alloc intra-scope SelectNext (guarded by mu).
	selectPoppedPtrs []ptrCandidate

	resolvePriority func(queue.PointerKey) uint16

	nextVer   uint64
	selectSeq uint64
	rng       *rand.Rand

	// Overflow tracking and resumable probe cursors (mutated under mu).
	overflowed        atomic.Bool
	dramOverflowed    atomic.Bool
	coldOverflowed    atomic.Bool
	overflowEvictGen  uint64
	scopePauseGen     uint64
	lastScopePauseSeq uint64
	pausedScopes      map[readyHubScopeKey]uint64
	dramCursor        dramProbeCursor
	coldCursor        coldProbeCursor
	claimsSinceProbe  atomic.Uint64
	rotProbeSeq       atomic.Uint64

	externalGen             atomic.Uint64
	probedExternalGen       atomic.Uint64
	nextExternalProbeAtMS   atomic.Int64
	nextExternalConfirmAtMS atomic.Int64
	extProbeFlight          *externalProbeFlight // guarded by mu
	lastEmptyExtProbe       *externalProbeFlight // guarded by mu
	extProbeExecs           atomic.Uint64        // non-rotating ProbeOverflowIntoHub executions
}

var (
	_ queue.ReadyObserver      = (*ReadyHub)(nil)
	_ queue.ReadyEventObserver = (*ReadyHub)(nil)
	_ readyPriorityNotifier    = (*ReadyHub)(nil)
)

// NewReadyHub constructs an unbounded ReadyHub driven by clock (defaults to
// sys.NewRealClock() if nil). topN is retained for API compatibility; a
// non-positive scopeCap falls back to DefaultReadySelectorScopeCap.
func NewReadyHub(clock sys.Clock, topN, scopeCap int) *ReadyHub {
	return NewReadyHubWithOptions(ReadyHubOptions{
		Clock:    clock,
		TopN:     topN,
		ScopeCap: scopeCap,
	})
}

// NewReadyHubWithOptions constructs a ReadyHub with optional global and
// per-L4 entry bounds and overflow rotation intervals.
func NewReadyHubWithOptions(opts ReadyHubOptions) *ReadyHub {
	clk := opts.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	scopeCap := opts.ScopeCap
	if scopeCap <= 0 {
		scopeCap = queue.DefaultReadySelectorScopeCap
	}
	maxEntries := opts.MaxEntries
	if maxEntries < 0 {
		maxEntries = 0
	}
	maxPerScope := opts.MaxEntriesPerScope
	if maxPerScope < 0 {
		maxPerScope = 0
	}
	probeInterval := opts.OverflowProbeInterval
	if probeInterval == 0 {
		probeInterval = DefaultReadyHubOverflowProbeInterval
	}
	rotInterval := opts.RotationDispatchInterval
	if rotInterval == 0 {
		rotInterval = DefaultReadyHubRotationDispatchInterval
	}
	h := &ReadyHub{
		clock:                    clk,
		scopeCap:                 scopeCap,
		overflowProbeInterval:    probeInterval,
		rotationDispatchInterval: rotInterval,
		ready:                    make(map[queue.PointerKey]*readyEntry),
		deferred:                 make(map[queue.PointerKey]*readyEntry),
		scopeDeferredMax:         make(map[[16]byte]*scopeDeferredMaxHeap),
		scopeTotalCount:          make(map[[16]byte]int),
		groups:                   make(map[[16]byte]*l4ReadyGroup),
		selectPoppedPtrs:         make([]ptrCandidate, 0, scopeCap),
		rng:                      rand.New(rand.NewPCG(0x5eed1234, 0x9e3779b9)),
	}
	h.maxEntries.Store(int64(maxEntries))
	h.maxEntriesPerScope.Store(int64(maxPerScope))
	return h
}

// Clock returns the sys.Clock bound to this ReadyHub.
func (h *ReadyHub) Clock() sys.Clock {
	return h.clock
}

// SetWakeSink registers an optional non-blocking callback invoked strictly
// after ReadyHub.mu is released whenever readiness wakes occur without a local
// ReadyHub waiter (wake > 0) or on broadcast wakes (wake < 0). Pass nil to clear.
func (h *ReadyHub) SetWakeSink(fn func(wake int)) {
	if fn == nil {
		h.wakeSink.Store(nil)
		return
	}
	h.wakeSink.Store(&fn)
}

func (h *ReadyHub) unlockAndNotify() {
	wake := h.pendingSinkWake
	h.pendingSinkWake = 0
	h.mu.Unlock()
	if wake != 0 {
		if sink := h.wakeSink.Load(); sink != nil {
			(*sink)(wake)
		}
	}
}

// MaxEntries returns the configured global cap on selectable + deferred entries
// (0 means unbounded).
func (h *ReadyHub) MaxEntries() int {
	return int(h.maxEntries.Load())
}

// MaxEntriesPerScope returns the configured per-L4 cap on selectable + deferred
// entries (0 means unbounded).
func (h *ReadyHub) MaxEntriesPerScope() int {
	return int(h.maxEntriesPerScope.Load())
}

// OverflowProbeInterval returns the number of successful claims between
// active-claim overflow probes.
func (h *ReadyHub) OverflowProbeInterval() uint64 {
	return h.overflowProbeInterval
}

// RotationDispatchInterval returns the number of SelectNext picks between
// guaranteed dispatch turns for queued rotation candidates.
func (h *ReadyHub) RotationDispatchInterval() uint64 {
	return h.rotationDispatchInterval
}

// Len returns the total number of entries (selectable + deferred) currently
// tracked in ReadyHub.
func (h *ReadyHub) Len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.ready)
}

// IsOverflowed reports whether ReadyHub has dropped or evicted entries (or
// received a bounded sync with unfinished DRAM/cold work) requiring overflow
// probing to rediscover unseen ready pointers.
func (h *ReadyHub) IsOverflowed() bool {
	return h.overflowed.Load()
}

// IsDRAMOverflowed reports whether resident DRAM stripes may contain ready
// pointers not currently held in ReadyHub.
func (h *ReadyHub) IsDRAMOverflowed() bool {
	return h.dramOverflowed.Load()
}

// SetLimits dynamically updates MaxEntries and MaxEntriesPerScope (0 =
// unbounded) and evicts excess entries immediately while favoring claimable
// entries over deferred entries.
func (h *ReadyHub) SetLimits(maxEntries, maxEntriesPerScope int) {
	if maxEntries < 0 {
		maxEntries = 0
	}
	if maxEntriesPerScope < 0 {
		maxEntriesPerScope = 0
	}
	h.mu.Lock()
	defer h.unlockAndNotify()
	h.maxEntries.Store(int64(maxEntries))
	h.maxEntriesPerScope.Store(int64(maxEntriesPerScope))

	evictedAny := false
	if maxEntriesPerScope > 0 {
		for l4, count := range h.scopeTotalCount {
			for count > maxEntriesPerScope {
				var victim *readyEntry
				if sd := h.scopeDeferredMax[l4]; sd != nil && len(*sd) > 0 {
					victim = (*sd)[0]
				} else if g := h.groups[l4]; g != nil && len(g.ptrsMax) > 0 {
					victim = g.ptrsMax[0]
				}
				if victim == nil {
					break
				}
				h.evictCapVictimLocked(victim)
				evictedAny = true
				count = h.scopeTotalCount[l4]
			}
		}
	}
	if maxEntries > 0 {
		for len(h.ready) > maxEntries {
			var victim *readyEntry
			if len(h.deferredMaxHeap) > 0 {
				victim = h.deferredMaxHeap[0]
			} else if len(h.selectableMaxHeap) > 0 {
				victim = h.selectableMaxHeap[0]
			}
			if victim == nil {
				break
			}
			h.evictCapVictimLocked(victim)
			evictedAny = true
		}
	}
	if evictedAny {
		h.externalGen.Add(1)
		if !h.closed.Load() && !h.resyncing.Load() {
			h.wakeOneLocked()
		}
	}
	for rotCap := h.rotationQueueCapLocked(); h.rotLen > rotCap && h.rotTail != nil; {
		h.removeFromRotationQueueLocked(h.rotTail)
	}
}

// SetResyncing marks the hub as resyncing (e.g. during primary promotion).
// While resyncing, SelectNext and HasDueWork do not serve stale ready state
// and WaitForReady* callers wait for resync completion. Clearing the flag
// (true -> false) closes ResyncDoneCh and wakes all parked waiters.
func (h *ReadyHub) SetResyncing(v bool) {
	h.mu.Lock()
	defer h.unlockAndNotify()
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

func (h *ReadyHub) rotationQueueCapLocked() int {
	maxG := int(h.maxEntries.Load())
	if maxG <= 0 {
		return 32
	}
	if maxG == 1 {
		return 1
	}
	// Cap at 32 (matching the unbounded cap once maxG >= 128) so overflow
	// probes can stage enough rotating candidates to keep multi-worker drain
	// moving without evicting most of the bounded hub.
	// Higher: deeper overflow-rotation buffer per probe, at the cost of more
	// protected hub slots and O(rotCap log N) victim-skip work during eviction.
	// Lower: fewer protected slots, at the cost of stalling multi-worker drain
	// of overflowed tenants between probes.
	return max(1, min(maxG/4, 32))
}

// RotationQueueCap returns the maximum number of selectable entries allowed in
// the rotation dispatch queue under the current MaxEntries limit.
func (h *ReadyHub) RotationQueueCap() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rotationQueueCapLocked()
}

// OverflowEvictGen returns the current overflow eviction generation counter.
func (h *ReadyHub) OverflowEvictGen() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.overflowEvictGen
}

// ScopePauseGen returns a monotonically increasing counter bumped on every
// ReadyEventScopePaused transition.
func (h *ReadyHub) ScopePauseGen() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.scopePauseGen
}

type readyHubScopeKey struct {
	level uint8
	id    [16]byte
}

func (h *ReadyHub) isPointerPausedAtSeqLocked(ptr queue.PointerKey, eventSeq uint64) bool {
	if len(h.pausedScopes) == 0 || queue.IsFinalizePointer(ptr) {
		return false
	}
	if seq, ok := h.pausedScopes[readyHubScopeKey{level: queue.ScopeLevelL4, id: ptr.Scope.L4}]; ok && (eventSeq == 0 || seq == 0 || eventSeq < seq) {
		return true
	}
	if seq, ok := h.pausedScopes[readyHubScopeKey{level: queue.ScopeLevelL3, id: ptr.Scope.L3}]; ok && (eventSeq == 0 || seq == 0 || eventSeq < seq) {
		return true
	}
	if seq, ok := h.pausedScopes[readyHubScopeKey{level: queue.ScopeLevelL2, id: ptr.Scope.L2}]; ok && (eventSeq == 0 || seq == 0 || eventSeq < seq) {
		return true
	}
	if seq, ok := h.pausedScopes[readyHubScopeKey{level: queue.ScopeLevelL1, id: ptr.Scope.L1}]; ok && (eventSeq == 0 || seq == 0 || eventSeq < seq) {
		return true
	}
	return false
}

func (h *ReadyHub) nextRotationProbeTurn() uint64 {
	return h.rotProbeSeq.Add(1)
}

func (h *ReadyHub) enqueueRotationLocked(e *readyEntry) {
	if e == nil || e.inRotationQueue || e.heapIdx < 0 {
		return
	}
	e.rotPrev = h.rotTail
	e.rotNext = nil
	e.inRotationQueue = true
	if h.rotTail != nil {
		h.rotTail.rotNext = e
	} else {
		h.rotHead = e
	}
	h.rotTail = e
	h.rotLen++
}

func (h *ReadyHub) insertRotationAfterLocked(prev, e *readyEntry) {
	if e == nil || e.inRotationQueue || e.heapIdx < 0 {
		return
	}
	var next *readyEntry
	if prev != nil {
		next = prev.rotNext
		prev.rotNext = e
	} else {
		next = h.rotHead
		h.rotHead = e
	}
	e.rotPrev = prev
	e.rotNext = next
	if next != nil {
		next.rotPrev = e
	} else {
		h.rotTail = e
	}
	e.inRotationQueue = true
	h.rotLen++
}

func (h *ReadyHub) removeFromRotationQueueLocked(e *readyEntry) {
	if e == nil || !e.inRotationQueue {
		return
	}
	if e.rotPrev != nil {
		e.rotPrev.rotNext = e.rotNext
	} else {
		h.rotHead = e.rotNext
	}
	if e.rotNext != nil {
		e.rotNext.rotPrev = e.rotPrev
	} else {
		h.rotTail = e.rotPrev
	}
	e.rotPrev = nil
	e.rotNext = nil
	e.inRotationQueue = false
	h.rotLen--
}

func (h *ReadyHub) popRotationLocked() *readyEntry {
	e := h.rotHead
	if e == nil {
		return nil
	}
	h.removeFromRotationQueueLocked(e)
	return e
}

func (h *ReadyHub) clearRotationQueueLocked() {
	for cur := h.rotHead; cur != nil; {
		next := cur.rotNext
		cur.rotPrev = nil
		cur.rotNext = nil
		cur.inRotationQueue = false
		cur = next
	}
	h.rotHead = nil
	h.rotTail = nil
	h.rotLen = 0
}

func (h *ReadyHub) computeGroupWeightLocked(g *l4ReadyGroup) uint64 {
	w := h.entryPriorityLocked(g.ptrs[0])
	if w == 0 {
		w = 1
	}
	return uint64(w) * uint64(min(len(g.ptrs), h.scopeCap))
}

func (h *ReadyHub) insertDueGroupLocked(g *l4ReadyGroup) {
	w := h.computeGroupWeightLocked(g)
	h.dueTree.add(g, w)
	heap.Push(&h.dueMinHeap, g)
	heap.Push(&h.dueMaxHeap, g)
}

func (h *ReadyHub) removeDueGroupLocked(g *l4ReadyGroup) {
	h.dueTree.remove(g)
	if g.dueMinIdx >= 0 {
		heap.Remove(&h.dueMinHeap, g.dueMinIdx)
	}
	if g.dueMaxIdx >= 0 {
		heap.Remove(&h.dueMaxHeap, g.dueMaxIdx)
	}
}

func (h *ReadyHub) reconcileGroupAfterMutationLocked(g *l4ReadyGroup) {
	newMin := g.ptrs[0].minAtMS
	minChanged := newMin != g.minAtMS
	g.minAtMS = newMin

	shouldBeDue := h.hasCutoff && g.minAtMS <= h.lastCutoffMS
	if g.dueIdx >= 0 {
		if !shouldBeDue {
			h.removeDueGroupLocked(g)
			heap.Push(&h.futureHeap, g)
			return
		}
		if minChanged {
			heap.Fix(&h.dueMinHeap, g.dueMinIdx)
			heap.Fix(&h.dueMaxHeap, g.dueMaxIdx)
		}
		if newWeight := h.computeGroupWeightLocked(g); newWeight != g.dueWeight {
			h.dueTree.update(g, newWeight)
		}
		return
	}

	if shouldBeDue {
		if g.futureIdx >= 0 {
			heap.Remove(&h.futureHeap, g.futureIdx)
		}
		h.insertDueGroupLocked(g)
		return
	}
	if minChanged && g.futureIdx >= 0 {
		heap.Fix(&h.futureHeap, g.futureIdx)
	}
}

// syncDueCutoffLocked maintains the partition invariant at cutoffMS:
// every due group has minAtMS <= cutoffMS and every future group has
// minAtMS > cutoffMS. Steady-state monotonic calls with no newly due scopes
// execute in O(1).
func (h *ReadyHub) syncDueCutoffLocked(cutoffMS int64) {
	if !h.hasCutoff || cutoffMS > h.lastCutoffMS {
		for len(h.futureHeap) > 0 && h.futureHeap[0].minAtMS <= cutoffMS {
			g := heap.Pop(&h.futureHeap).(*l4ReadyGroup)
			h.insertDueGroupLocked(g)
		}
	} else if cutoffMS < h.lastCutoffMS {
		for len(h.dueMaxHeap) > 0 && h.dueMaxHeap[0].minAtMS > cutoffMS {
			g := h.dueMaxHeap[0]
			h.removeDueGroupLocked(g)
			heap.Push(&h.futureHeap, g)
		}
	}
	h.lastCutoffMS = cutoffMS
	h.hasCutoff = true
}

func (h *ReadyHub) hasDueWorkLocked(cutoffMS int64) bool {
	if len(h.dueMinHeap) > 0 && h.dueMinHeap[0].minAtMS <= cutoffMS {
		return true
	}
	return len(h.futureHeap) > 0 && h.futureHeap[0].minAtMS <= cutoffMS
}

func (h *ReadyHub) refreshAllDueWeightsLocked() {
	for _, g := range h.dueTree.groups {
		if w := h.computeGroupWeightLocked(g); w != g.dueWeight {
			h.dueTree.update(g, w)
		}
	}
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
			l4:        l4,
			minAtMS:   e.minAtMS,
			dueIdx:    -1,
			dueMinIdx: -1,
			dueMaxIdx: -1,
			futureIdx: -1,
		}
		h.groups[l4] = g
		heap.Push(&g.ptrs, e)
		heap.Push(&g.ptrsMax, e)
		heap.Push(&h.selectableMaxHeap, e)
		if h.hasCutoff && g.minAtMS <= h.lastCutoffMS {
			h.insertDueGroupLocked(g)
		} else {
			heap.Push(&h.futureHeap, g)
		}
		h.selectableCount++
		return
	}
	heap.Push(&g.ptrs, e)
	heap.Push(&g.ptrsMax, e)
	heap.Push(&h.selectableMaxHeap, e)
	h.selectableCount++
	h.reconcileGroupAfterMutationLocked(g)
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
	if e.scopeMaxHeapIdx >= 0 {
		heap.Fix(&g.ptrsMax, e.scopeMaxHeapIdx)
	}
	if e.maxHeapIdx >= 0 {
		heap.Fix(&h.selectableMaxHeap, e.maxHeapIdx)
	}
	h.reconcileGroupAfterMutationLocked(g)
}

func (h *ReadyHub) removeSelectableLocked(e *readyEntry) {
	h.removeFromRotationQueueLocked(e)
	if e.heapIdx < 0 {
		return
	}
	g := h.groups[e.ptr.Scope.L4]
	if g == nil {
		e.heapIdx = -1
		e.scopeMaxHeapIdx = -1
		if e.maxHeapIdx >= 0 {
			heap.Remove(&h.selectableMaxHeap, e.maxHeapIdx)
		}
		return
	}
	heap.Remove(&g.ptrs, e.heapIdx)
	if e.scopeMaxHeapIdx >= 0 {
		heap.Remove(&g.ptrsMax, e.scopeMaxHeapIdx)
	}
	if e.maxHeapIdx >= 0 {
		heap.Remove(&h.selectableMaxHeap, e.maxHeapIdx)
	}
	h.selectableCount--
	if len(g.ptrs) == 0 {
		if g.dueIdx >= 0 {
			h.removeDueGroupLocked(g)
		} else if g.futureIdx >= 0 {
			heap.Remove(&h.futureHeap, g.futureIdx)
		}
		delete(h.groups, g.l4)
		return
	}
	h.reconcileGroupAfterMutationLocked(g)
}

func (h *ReadyHub) addOrUpdateDeferredLocked(e *readyEntry) {
	h.removeFromRotationQueueLocked(e)
	if existing, ok := h.deferred[e.ptr]; ok && existing != e {
		h.removeDeferredLocked(existing)
	}
	h.deferred[e.ptr] = e
	if e.deferredIdx >= 0 {
		heap.Fix(&h.deferredHeap, e.deferredIdx)
	} else {
		heap.Push(&h.deferredHeap, e)
	}
	if e.deferredMaxIdx >= 0 {
		heap.Fix(&h.deferredMaxHeap, e.deferredMaxIdx)
	} else {
		heap.Push(&h.deferredMaxHeap, e)
	}
	l4 := e.ptr.Scope.L4
	sd := h.scopeDeferredMax[l4]
	if sd == nil {
		sd = &scopeDeferredMaxHeap{}
		h.scopeDeferredMax[l4] = sd
	}
	if e.scopeDefMaxIdx >= 0 {
		heap.Fix(sd, e.scopeDefMaxIdx)
	} else {
		heap.Push(sd, e)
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
	if e.deferredMaxIdx >= 0 {
		heap.Remove(&h.deferredMaxHeap, e.deferredMaxIdx)
	}
	if e.scopeDefMaxIdx >= 0 {
		l4 := e.ptr.Scope.L4
		if sd := h.scopeDeferredMax[l4]; sd != nil {
			heap.Remove(sd, e.scopeDefMaxIdx)
			if len(*sd) == 0 {
				delete(h.scopeDeferredMax, l4)
			}
		} else {
			e.scopeDefMaxIdx = -1
		}
	}
}

func (h *ReadyHub) removeDeferredByPtrLocked(ptr queue.PointerKey) {
	if existing, ok := h.deferred[ptr]; ok {
		h.removeDeferredLocked(existing)
	}
}

func (h *ReadyHub) insertReadyMapLocked(e *readyEntry) {
	h.ready[e.ptr] = e
	h.scopeTotalCount[e.ptr.Scope.L4]++
}

func (h *ReadyHub) deleteEntryLocked(e *readyEntry) {
	if e == nil {
		return
	}
	h.removeFromRotationQueueLocked(e)
	h.removeSelectableLocked(e)
	h.removeDeferredLocked(e)
	if cur, ok := h.ready[e.ptr]; ok && cur == e {
		delete(h.ready, e.ptr)
		l4 := e.ptr.Scope.L4
		if n := h.scopeTotalCount[l4] - 1; n <= 0 {
			delete(h.scopeTotalCount, l4)
		} else {
			h.scopeTotalCount[l4] = n
		}
	}
}

func (h *ReadyHub) markOverflowedLocked(itemMinAtMS int64, isDeferred bool, confirmDeadlineMS int64) {
	h.overflowEvictGen++
	h.overflowed.Store(true)
	h.dramOverflowed.Store(true)
	if isDeferred {
		if confirmDeadlineMS > 0 {
			if cur := h.nextExternalConfirmAtMS.Load(); cur == 0 || confirmDeadlineMS < cur {
				h.nextExternalConfirmAtMS.Store(confirmDeadlineMS)
			}
		}
		return
	}
	if itemMinAtMS > 0 {
		if cur := h.nextExternalProbeAtMS.Load(); cur == 0 || itemMinAtMS < cur {
			h.nextExternalProbeAtMS.Store(itemMinAtMS)
		}
	}
}

func (h *ReadyHub) evictCapVictimLocked(victim *readyEntry) {
	if victim == nil {
		return
	}
	isDef := victim.awaitingConfirm || victim.deferredIdx >= 0
	itemMin := victim.minAtMS
	confDL := victim.confirmDeadlineMS
	h.deleteEntryLocked(victim)
	h.markOverflowedLocked(itemMin, isDef, confDL)
}

func (h *ReadyHub) pickSelectableVictimLocked(
	incomingL4 [16]byte,
	incomingMinAtMS int64,
	rotateAdmit bool,
	cutoffMS int64,
	scopeOnly bool,
) *readyEntry {
	if scopeOnly {
		g := h.groups[incomingL4]
		if g == nil || len(g.ptrsMax) == 0 {
			return nil
		}
		// Inspect at most rotLen+1 entries from g.ptrsMax in O(rotCap log K)
		// to prefer evicting a non-rotation entry before replacing a rotating
		// entry in the same scope.
		var popped [40]*readyEntry
		poppedSlice := popped[:0]
		var nonRotVictim *readyEntry
		var rotVictim *readyEntry
		rotDue := rotateAdmit && incomingMinAtMS <= cutoffMS
		for len(g.ptrsMax) > 0 {
			top := g.ptrsMax[0]
			if !rotDue && top.minAtMS <= incomingMinAtMS {
				break
			}
			if !top.inRotationQueue {
				nonRotVictim = top
				break
			}
			if rotVictim == nil && top.minAtMS > incomingMinAtMS {
				rotVictim = top
			}
			poppedSlice = append(poppedSlice, heap.Pop(&g.ptrsMax).(*readyEntry))
		}
		for _, e := range poppedSlice {
			heap.Push(&g.ptrsMax, e)
		}
		if nonRotVictim != nil {
			return nonRotVictim
		}
		return rotVictim
	}

	if len(h.selectableMaxHeap) == 0 {
		return nil
	}
	if !rotateAdmit || incomingMinAtMS > cutoffMS {
		top := h.selectableMaxHeap[0]
		if top.minAtMS <= incomingMinAtMS {
			return nil
		}
		if !top.inRotationQueue {
			return top
		}
		// Never evict an inRotationQueue entry for a non-rotating arrival at
		// any MaxEntries >= 1. Pop at most rotLen entries in O(rotCap log N)
		// to find the latest-due non-rotation victim.
		var popped [40]*readyEntry
		poppedSlice := popped[:0]
		var victim *readyEntry
		for len(h.selectableMaxHeap) > 0 {
			cur := h.selectableMaxHeap[0]
			if cur.minAtMS <= incomingMinAtMS {
				break
			}
			if !cur.inRotationQueue {
				victim = cur
				break
			}
			poppedSlice = append(poppedSlice, heap.Pop(&h.selectableMaxHeap).(*readyEntry))
		}
		for _, e := range poppedSlice {
			heap.Push(&h.selectableMaxHeap, e)
		}
		return victim
	}

	// Rotating admission of a due candidate at global cap: inspect a bounded
	// prefix of selectableMaxHeap in O(log N) (at most rotLen + 4 pops),
	// skipping inRotationQueue entries and preferring a multi-entry other
	// scope, then any other scope, then any non-rotation entry.
	maxInspect := h.rotLen + 4
	if maxInspect > 40 {
		maxInspect = 40
	}
	var popped [40]*readyEntry
	poppedSlice := popped[:0]
	var bestMultiOther, bestOther, bestAny *readyEntry
	for len(h.selectableMaxHeap) > 0 && len(poppedSlice) < maxInspect {
		cur := heap.Pop(&h.selectableMaxHeap).(*readyEntry)
		poppedSlice = append(poppedSlice, cur)
		if cur.inRotationQueue {
			continue
		}
		if bestAny == nil {
			bestAny = cur
		}
		if cur.ptr.Scope.L4 != incomingL4 {
			if bestOther == nil {
				bestOther = cur
			}
			if g := h.groups[cur.ptr.Scope.L4]; g != nil && len(g.ptrs) > 1 {
				bestMultiOther = cur
				break
			}
		}
	}
	for _, e := range poppedSlice {
		heap.Push(&h.selectableMaxHeap, e)
	}
	if bestMultiOther != nil {
		return bestMultiOther
	}
	if bestOther != nil {
		return bestOther
	}
	return bestAny
}

// admitNewEntryLocked enforces MaxEntries and MaxEntriesPerScope for a pointer
// not currently in h.ready, strictly favoring claimable entries over deferred
// entries. Returns (entry, true) if admitted, or (nil, false) if rejected by
// cap. When notifyCapReject is true and a live claimable entry is dropped by
// cap, bumps externalGen and wakes a parked waiter so no wakeup is lost.
func (h *ReadyHub) admitNewEntryLocked(
	ev queue.ReadyEvent,
	prio uint16,
	rotateAdmit bool,
	cutoffMS int64,
	notifyCapReject bool,
) (*readyEntry, bool) {
	l4 := ev.Pointer.Scope.L4
	maxGlobal := int(h.maxEntries.Load())
	maxScope := int(h.maxEntriesPerScope.Load())
	atScopeCap := maxScope > 0 && h.scopeTotalCount[l4] >= maxScope
	atGlobalCap := maxGlobal > 0 && len(h.ready) >= maxGlobal

	if ev.AwaitingConfirm {
		// Incoming deferred entry: never evict a claimable selectable entry.
		if atScopeCap {
			sd := h.scopeDeferredMax[l4]
			if sd != nil && len(*sd) > 0 && (*sd)[0].confirmDeadlineMS > ev.ProvisionalLeaseUntilMS {
				h.evictCapVictimLocked((*sd)[0])
			} else {
				h.markOverflowedLocked(ev.MinAtMS, true, ev.ProvisionalLeaseUntilMS)
				return nil, false
			}
		} else if atGlobalCap {
			if len(h.deferredMaxHeap) > 0 && h.deferredMaxHeap[0].confirmDeadlineMS > ev.ProvisionalLeaseUntilMS {
				h.evictCapVictimLocked(h.deferredMaxHeap[0])
			} else {
				h.markOverflowedLocked(ev.MinAtMS, true, ev.ProvisionalLeaseUntilMS)
				return nil, false
			}
		}
		h.nextVer++
		e := newReadyEntry(ev, prio, h.nextVer)
		h.insertReadyMapLocked(e)
		h.addOrUpdateDeferredLocked(e)
		return e, true
	}

	// Incoming claimable entry (!ev.AwaitingConfirm): always prefer evicting a
	// deferred entry before evicting a claimable selectable entry.
	var (
		transferRot bool
		rotPrev     *readyEntry
	)
	if atScopeCap {
		if sd := h.scopeDeferredMax[l4]; sd != nil && len(*sd) > 0 {
			h.evictCapVictimLocked((*sd)[0])
		} else if victim := h.pickSelectableVictimLocked(l4, ev.MinAtMS, rotateAdmit, cutoffMS, true); victim != nil {
			if victim.inRotationQueue {
				transferRot = true
				rotPrev = victim.rotPrev
			}
			h.evictCapVictimLocked(victim)
		} else {
			h.markOverflowedLocked(ev.MinAtMS, false, 0)
			if notifyCapReject {
				h.externalGen.Add(1)
				if !h.resyncing.Load() {
					h.wakeOneLocked()
				}
			}
			return nil, false
		}
	} else if atGlobalCap {
		if len(h.deferredMaxHeap) > 0 {
			h.evictCapVictimLocked(h.deferredMaxHeap[0])
		} else if victim := h.pickSelectableVictimLocked(l4, ev.MinAtMS, rotateAdmit, cutoffMS, false); victim != nil {
			h.evictCapVictimLocked(victim)
		} else {
			h.markOverflowedLocked(ev.MinAtMS, false, 0)
			if notifyCapReject {
				h.externalGen.Add(1)
				if !h.resyncing.Load() {
					h.wakeOneLocked()
				}
			}
			return nil, false
		}
	}

	h.nextVer++
	e := newReadyEntry(ev, prio, h.nextVer)
	e.awaitingConfirm = false
	e.confirmDeadlineMS = 0
	h.insertReadyMapLocked(e)
	h.pushSelectableLocked(e)
	if transferRot {
		h.insertRotationAfterLocked(rotPrev, e)
	}
	return e, true
}

// VerifyInvariants checks internal consistency of ReadyHub's two-level scope
// heap, selectable/deferred eviction max-heaps, per-scope caps, and intrusive
// rotation queue. Intended for white-box tests and diagnostics.
func (h *ReadyHub) VerifyInvariants() error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if len(h.deferred) != len(h.deferredHeap) {
		return fmt.Errorf("readyHub: deferred map len (%d) != deferredHeap len (%d)", len(h.deferred), len(h.deferredHeap))
	}
	if len(h.deferred) != len(h.deferredMaxHeap) {
		return fmt.Errorf("readyHub: deferred map len (%d) != deferredMaxHeap len (%d)", len(h.deferred), len(h.deferredMaxHeap))
	}
	for i, e := range h.deferredHeap {
		if e.deferredIdx != i {
			return fmt.Errorf("readyHub: deferredHeap[%d].deferredIdx = %d", i, e.deferredIdx)
		}
		if cur, ok := h.deferred[e.ptr]; !ok || cur != e {
			return fmt.Errorf("readyHub: deferredHeap[%d] not in deferred map", i)
		}
		if cur, ok := h.ready[e.ptr]; !ok || cur != e {
			return fmt.Errorf("readyHub: deferredHeap[%d] not in ready map", i)
		}
		if e.heapIdx >= 0 || e.scopeMaxHeapIdx >= 0 || e.maxHeapIdx >= 0 {
			return fmt.Errorf("readyHub: deferred entry also has selectable heap idx (%d,%d,%d)", e.heapIdx, e.scopeMaxHeapIdx, e.maxHeapIdx)
		}
		if e.inRotationQueue {
			return fmt.Errorf("readyHub: deferred entry is in rotation queue")
		}
		if i > 0 {
			parent := (i - 1) / 2
			if h.deferredHeap.Less(i, parent) {
				return fmt.Errorf("readyHub: deferredHeap order violated at %d < parent %d", i, parent)
			}
		}
	}
	for i, e := range h.deferredMaxHeap {
		if e.deferredMaxIdx != i {
			return fmt.Errorf("readyHub: deferredMaxHeap[%d].deferredMaxIdx = %d", i, e.deferredMaxIdx)
		}
		if cur, ok := h.deferred[e.ptr]; !ok || cur != e {
			return fmt.Errorf("readyHub: deferredMaxHeap[%d] not in deferred map", i)
		}
		if i > 0 {
			parent := (i - 1) / 2
			if h.deferredMaxHeap.Less(i, parent) {
				return fmt.Errorf("readyHub: deferredMaxHeap order violated at %d < parent %d", i, parent)
			}
		}
	}

	totalScopeDef := 0
	for l4, sd := range h.scopeDeferredMax {
		if sd == nil || len(*sd) == 0 {
			return fmt.Errorf("readyHub: empty scopeDeferredMax bucket for %x", l4)
		}
		for i, e := range *sd {
			if e.ptr.Scope.L4 != l4 {
				return fmt.Errorf("readyHub: scopeDeferredMax[%x][%d] has wrong L4 %x", l4, i, e.ptr.Scope.L4)
			}
			if e.scopeDefMaxIdx != i {
				return fmt.Errorf("readyHub: scopeDeferredMax[%x][%d].scopeDefMaxIdx = %d", l4, i, e.scopeDefMaxIdx)
			}
			if cur, ok := h.deferred[e.ptr]; !ok || cur != e {
				return fmt.Errorf("readyHub: scopeDeferredMax[%x][%d] not in deferred map", l4, i)
			}
			if i > 0 {
				parent := (i - 1) / 2
				if sd.Less(i, parent) {
					return fmt.Errorf("readyHub: scopeDeferredMax[%x] order violated at %d < parent %d", l4, i, parent)
				}
			}
		}
		totalScopeDef += len(*sd)
	}
	if totalScopeDef != len(h.deferred) {
		return fmt.Errorf("readyHub: sum(scopeDeferredMax) (%d) != deferred (%d)", totalScopeDef, len(h.deferred))
	}

	dueN := len(h.dueTree.groups)
	if len(h.groups) != dueN+len(h.futureHeap) {
		return fmt.Errorf("readyHub: groups len (%d) != due (%d) + future (%d)", len(h.groups), dueN, len(h.futureHeap))
	}
	if dueN != len(h.dueMinHeap) || dueN != len(h.dueMaxHeap) {
		return fmt.Errorf("readyHub: dueTree (%d) != dueMinHeap (%d) or dueMaxHeap (%d)", dueN, len(h.dueMinHeap), len(h.dueMaxHeap))
	}
	if !h.hasCutoff && dueN > 0 {
		return fmt.Errorf("readyHub: dueTree non-empty (%d) while hasCutoff=false", dueN)
	}
	if dueN == 0 {
		if h.dueTree.totalWeight != 0 {
			return fmt.Errorf("readyHub: empty dueTree has totalWeight=%d", h.dueTree.totalWeight)
		}
		if len(h.dueTree.bit) > 1 {
			return fmt.Errorf("readyHub: empty dueTree has bit len=%d", len(h.dueTree.bit))
		}
	} else {
		if len(h.dueTree.bit) != dueN+1 {
			return fmt.Errorf("readyHub: dueTree bit len (%d) != dueN+1 (%d)", len(h.dueTree.bit), dueN+1)
		}
		if h.dueTree.bit[0] != 0 {
			return fmt.Errorf("readyHub: dueTree bit[0] = %d, want 0", h.dueTree.bit[0])
		}
	}

	verifyGroupPtrs := func(g *l4ReadyGroup) error {
		if cur, ok := h.groups[g.l4]; !ok || cur != g {
			return fmt.Errorf("readyHub: group %x not in groups map", g.l4)
		}
		if len(g.ptrs) == 0 {
			return fmt.Errorf("readyHub: empty l4ReadyGroup %x still indexed", g.l4)
		}
		if len(g.ptrs) != len(g.ptrsMax) {
			return fmt.Errorf("readyHub: group %x ptrs (%d) != ptrsMax (%d)", g.l4, len(g.ptrs), len(g.ptrsMax))
		}
		if g.minAtMS != g.ptrs[0].minAtMS {
			return fmt.Errorf("readyHub: group minAtMS (%d) != ptrs[0].minAtMS (%d)", g.minAtMS, g.ptrs[0].minAtMS)
		}
		for j, e := range g.ptrs {
			if e.heapIdx != j {
				return fmt.Errorf("readyHub: group ptrs[%d].heapIdx = %d", j, e.heapIdx)
			}
			if e.deferredIdx >= 0 || e.deferredMaxIdx >= 0 || e.scopeDefMaxIdx >= 0 {
				return fmt.Errorf("readyHub: selectable entry has deferred idx (%d,%d,%d)", e.deferredIdx, e.deferredMaxIdx, e.scopeDefMaxIdx)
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
		for j, e := range g.ptrsMax {
			if e.scopeMaxHeapIdx != j {
				return fmt.Errorf("readyHub: group ptrsMax[%d].scopeMaxHeapIdx = %d", j, e.scopeMaxHeapIdx)
			}
			if cur, ok := h.ready[e.ptr]; !ok || cur != e {
				return fmt.Errorf("readyHub: group ptrsMax[%d] not in ready map", j)
			}
			if j > 0 {
				parent := (j - 1) / 2
				if g.ptrsMax.Less(j, parent) {
					return fmt.Errorf("readyHub: group ptrsMax order violated at %d < parent %d", j, parent)
				}
			}
		}
		return nil
	}

	totalSelectable := 0
	var prefix []uint64
	if dueN > 0 {
		prefix = make([]uint64, dueN+1)
	}
	var sumDueWeight uint64
	for i, g := range h.dueTree.groups {
		if g.dueIdx != i {
			return fmt.Errorf("readyHub: dueTree.groups[%d].dueIdx = %d", i, g.dueIdx)
		}
		if g.futureIdx != -1 {
			return fmt.Errorf("readyHub: due group %x also has futureIdx = %d", g.l4, g.futureIdx)
		}
		if g.dueMinIdx < 0 || g.dueMinIdx >= dueN || h.dueMinHeap[g.dueMinIdx] != g {
			return fmt.Errorf("readyHub: due group %x dueMinIdx = %d mismatch", g.l4, g.dueMinIdx)
		}
		if g.dueMaxIdx < 0 || g.dueMaxIdx >= dueN || h.dueMaxHeap[g.dueMaxIdx] != g {
			return fmt.Errorf("readyHub: due group %x dueMaxIdx = %d mismatch", g.l4, g.dueMaxIdx)
		}
		if err := verifyGroupPtrs(g); err != nil {
			return err
		}
		if g.minAtMS > h.lastCutoffMS {
			return fmt.Errorf("readyHub: due group %x has minAtMS (%d) > lastCutoffMS (%d)", g.l4, g.minAtMS, h.lastCutoffMS)
		}
		wantW := h.computeGroupWeightLocked(g)
		if g.dueWeight != wantW || g.dueWeight == 0 {
			return fmt.Errorf("readyHub: due group %x weight = %d, want %d", g.l4, g.dueWeight, wantW)
		}
		sumDueWeight += g.dueWeight
		prefix[i+1] = sumDueWeight
		totalSelectable += len(g.ptrs)
	}
	if sumDueWeight != h.dueTree.totalWeight {
		return fmt.Errorf("readyHub: dueTree totalWeight = %d, want %d", h.dueTree.totalWeight, sumDueWeight)
	}
	for pos := 1; pos <= dueN; pos++ {
		wantCell := prefix[pos] - prefix[pos-(pos&-pos)]
		if h.dueTree.bit[pos] != wantCell {
			return fmt.Errorf("readyHub: dueTree bit[%d] = %d, want %d", pos, h.dueTree.bit[pos], wantCell)
		}
	}
	for i, g := range h.dueMinHeap {
		if g.dueMinIdx != i {
			return fmt.Errorf("readyHub: dueMinHeap[%d].dueMinIdx = %d", i, g.dueMinIdx)
		}
		if i > 0 {
			parent := (i - 1) / 2
			if h.dueMinHeap.Less(i, parent) {
				return fmt.Errorf("readyHub: dueMinHeap order violated at %d < parent %d", i, parent)
			}
		}
	}
	for i, g := range h.dueMaxHeap {
		if g.dueMaxIdx != i {
			return fmt.Errorf("readyHub: dueMaxHeap[%d].dueMaxIdx = %d", i, g.dueMaxIdx)
		}
		if i > 0 {
			parent := (i - 1) / 2
			if h.dueMaxHeap.Less(i, parent) {
				return fmt.Errorf("readyHub: dueMaxHeap order violated at %d < parent %d", i, parent)
			}
		}
	}
	for i, g := range h.futureHeap {
		if g.futureIdx != i {
			return fmt.Errorf("readyHub: futureHeap[%d].futureIdx = %d", i, g.futureIdx)
		}
		if g.dueIdx != -1 || g.dueMinIdx != -1 || g.dueMaxIdx != -1 || g.dueWeight != 0 {
			return fmt.Errorf("readyHub: future group %x has due state (%d,%d,%d,%d)", g.l4, g.dueIdx, g.dueMinIdx, g.dueMaxIdx, g.dueWeight)
		}
		if err := verifyGroupPtrs(g); err != nil {
			return err
		}
		if h.hasCutoff && g.minAtMS <= h.lastCutoffMS {
			return fmt.Errorf("readyHub: future group %x has minAtMS (%d) <= lastCutoffMS (%d)", g.l4, g.minAtMS, h.lastCutoffMS)
		}
		if i > 0 {
			parent := (i - 1) / 2
			if h.futureHeap.Less(i, parent) {
				return fmt.Errorf("readyHub: futureHeap order violated at %d < parent %d", i, parent)
			}
		}
		totalSelectable += len(g.ptrs)
	}
	if totalSelectable != h.selectableCount {
		return fmt.Errorf("readyHub: selectableCount (%d) != sum(group.ptrs) (%d)", h.selectableCount, totalSelectable)
	}
	if len(h.selectableMaxHeap) != h.selectableCount {
		return fmt.Errorf("readyHub: selectableMaxHeap len (%d) != selectableCount (%d)", len(h.selectableMaxHeap), h.selectableCount)
	}
	for i, e := range h.selectableMaxHeap {
		if e.maxHeapIdx != i {
			return fmt.Errorf("readyHub: selectableMaxHeap[%d].maxHeapIdx = %d", i, e.maxHeapIdx)
		}
		if cur, ok := h.ready[e.ptr]; !ok || cur != e {
			return fmt.Errorf("readyHub: selectableMaxHeap[%d] not in ready map", i)
		}
		if i > 0 {
			parent := (i - 1) / 2
			if h.selectableMaxHeap.Less(i, parent) {
				return fmt.Errorf("readyHub: selectableMaxHeap order violated at %d < parent %d", i, parent)
			}
		}
	}
	if totalSelectable+len(h.deferred) != len(h.ready) {
		return fmt.Errorf("readyHub: selectable (%d) + deferred (%d) != ready (%d)", totalSelectable, len(h.deferred), len(h.ready))
	}

	if maxG := int(h.maxEntries.Load()); maxG > 0 && len(h.ready) > maxG {
		return fmt.Errorf("readyHub: len(ready) (%d) exceeds maxEntries (%d)", len(h.ready), maxG)
	}

	countedPerScope := make(map[[16]byte]int, len(h.scopeTotalCount))
	rotCountInReady := 0
	for ptr, e := range h.ready {
		if e.ptr != ptr {
			return fmt.Errorf("readyHub: ready map key mismatch")
		}
		countedPerScope[ptr.Scope.L4]++
		if e.inRotationQueue {
			rotCountInReady++
		}
	}
	if len(countedPerScope) != len(h.scopeTotalCount) {
		return fmt.Errorf("readyHub: scopeTotalCount len (%d) != actual scopes (%d)", len(h.scopeTotalCount), len(countedPerScope))
	}
	maxS := int(h.maxEntriesPerScope.Load())
	for l4, want := range countedPerScope {
		got, ok := h.scopeTotalCount[l4]
		if !ok || got != want {
			return fmt.Errorf("readyHub: scopeTotalCount[%x] = %d, want %d", l4, got, want)
		}
		if maxS > 0 && got > maxS {
			return fmt.Errorf("readyHub: scope %x count (%d) exceeds maxEntriesPerScope (%d)", l4, got, maxS)
		}
	}

	// Verify intrusive rotation FIFO bijection.
	walked := 0
	var prev *readyEntry
	for cur := h.rotHead; cur != nil; cur = cur.rotNext {
		if cur.rotPrev != prev {
			return fmt.Errorf("readyHub: rotation queue prev pointer mismatch at %d", walked)
		}
		if !cur.inRotationQueue {
			return fmt.Errorf("readyHub: rotation queue node has inRotationQueue=false")
		}
		if mapped, ok := h.ready[cur.ptr]; !ok || mapped != cur {
			return fmt.Errorf("readyHub: rotation queue node not in ready map")
		}
		if cur.heapIdx < 0 {
			return fmt.Errorf("readyHub: rotation queue node is not selectable")
		}
		prev = cur
		walked++
		if walked > len(h.ready) {
			return fmt.Errorf("readyHub: rotation queue cycle detected")
		}
	}
	if prev != h.rotTail {
		return fmt.Errorf("readyHub: rotation queue tail mismatch")
	}
	if walked != h.rotLen || walked != rotCountInReady {
		return fmt.Errorf("readyHub: rotation queue len=%d walked=%d inReady=%d", h.rotLen, walked, rotCountInReady)
	}
	if h.rotLen > h.rotationQueueCapLocked() {
		return fmt.Errorf("readyHub: rotation queue len (%d) exceeds cap (%d)", h.rotLen, h.rotationQueueCapLocked())
	}
	return nil
}

// SetPriorityResolver binds ReadyHub to Table's replicated scopeControl
// priority resolver so ReadyHub never duplicates unpersisted priority state.
func (h *ReadyHub) SetPriorityResolver(fn func(queue.PointerKey) uint16) {
	h.mu.Lock()
	h.resolvePriority = fn
	h.refreshAllDueWeightsLocked()
	h.mu.Unlock()
}

// OnScopePriorityChanged updates cached due-scope weights after a replicated
// scope or pointer priority mutation in Table.
func (h *ReadyHub) OnScopePriorityChanged(level uint8, scopeID [16]byte, ptr queue.PointerKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() || h.resolvePriority == nil || len(h.dueTree.groups) == 0 {
		return
	}
	switch level {
	case queue.ScopeLevelL4:
		if g := h.groups[scopeID]; g != nil && g.dueIdx >= 0 {
			if w := h.computeGroupWeightLocked(g); w != g.dueWeight {
				h.dueTree.update(g, w)
			}
		}
	case queue.ScopeLevelPointer:
		if g := h.groups[ptr.Scope.L4]; g != nil && g.dueIdx >= 0 && len(g.ptrs) > 0 && g.ptrs[0].ptr == ptr {
			if w := h.computeGroupWeightLocked(g); w != g.dueWeight {
				h.dueTree.update(g, w)
			}
		}
	case queue.ScopeLevelL1, queue.ScopeLevelL2, queue.ScopeLevelL3:
		for _, g := range h.dueTree.groups {
			if pointerMatchesScope(g.ptrs[0].ptr, level, scopeID) {
				if w := h.computeGroupWeightLocked(g); w != g.dueWeight {
					h.dueTree.update(g, w)
				}
			}
		}
	default:
		h.refreshAllDueWeightsLocked()
	}
}

// SyncReady replaces the ready set with the authoritative snapshot returned by
// Table.ReadyPointers() (used on startup, crash recovery, and primary
// promotion), honoring Table-owned AwaitingConfirm provisional leases and any
// configured memory bounds.
func (h *ReadyHub) SyncReady(events []queue.ReadyEvent) {
	h.SyncReadyBounded(events, false, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)
}

// SyncReadyBounded replaces ReadyHub's contents with a bounded seed slice and
// records unfinished DRAM/cold overflow flags, resumable cursors, and wake
// hints from Table.SyncReadyHubErr.
func (h *ReadyHub) SyncReadyBounded(
	events []queue.ReadyEvent,
	dramOverflowed bool,
	dramCursor dramProbeCursor,
	coldOverflowed bool,
	coldCursor coldProbeCursor,
	nextItemWakeAtMS int64,
	nextConfirmWakeAtMS int64,
) {
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() {
		return
	}
	h.clearRotationQueueLocked()
	clear(h.ready)
	clear(h.deferred)
	clear(h.scopeDeferredMax)
	clear(h.scopeTotalCount)
	clear(h.groups)
	clear(h.pausedScopes)
	h.dueTree.clear()
	clear(h.dueMinHeap)
	h.dueMinHeap = h.dueMinHeap[:0]
	clear(h.dueMaxHeap)
	h.dueMaxHeap = h.dueMaxHeap[:0]
	clear(h.futureHeap)
	h.futureHeap = h.futureHeap[:0]
	h.hasCutoff = false
	h.lastCutoffMS = 0
	clear(h.selectableMaxHeap)
	h.selectableMaxHeap = h.selectableMaxHeap[:0]
	clear(h.deferredHeap)
	h.deferredHeap = h.deferredHeap[:0]
	clear(h.deferredMaxHeap)
	h.deferredMaxHeap = h.deferredMaxHeap[:0]
	h.selectableCount = 0
	h.dispatchesSinceRotate = 0
	h.claimsSinceProbe.Store(0)

	if nextItemWakeAtMS > 0 {
		h.nextExternalProbeAtMS.Store(nextItemWakeAtMS)
	} else {
		h.nextExternalProbeAtMS.Store(0)
	}
	if nextConfirmWakeAtMS > 0 {
		h.nextExternalConfirmAtMS.Store(nextConfirmWakeAtMS)
	} else {
		h.nextExternalConfirmAtMS.Store(0)
	}
	h.dramCursor = dramCursor
	h.coldCursor = cloneColdProbeCursor(coldCursor)
	h.overflowed.Store(false)
	h.dramOverflowed.Store(false)
	h.coldOverflowed.Store(false)

	resyncing := h.resyncing.Load()
	for _, ev := range events {
		if ev.Kind != queue.ReadyEventReady {
			continue
		}
		prio := ev.Priority
		if prio == 0 {
			prio = queue.DefaultScopePriority
		}
		if e, exists := h.ready[ev.Pointer]; exists {
			h.nextVer++
			e.minAtMS = ev.MinAtMS
			e.count = ev.Count
			e.priority = prio
			e.ver = h.nextVer
			if ev.EventSeq > e.authSeq {
				e.authSeq = ev.EventSeq
			}
			if ev.AwaitingConfirm {
				e.awaitingConfirm = true
				e.confirmDeadlineMS = ev.ProvisionalLeaseUntilMS
				h.removeSelectableLocked(e)
				h.addOrUpdateDeferredLocked(e)
			} else {
				h.removeDeferredLocked(e)
				e.awaitingConfirm = false
				e.confirmDeadlineMS = 0
				if e.heapIdx >= 0 {
					h.fixSelectableLocked(e)
				} else {
					h.pushSelectableLocked(e)
				}
			}
			continue
		}
		e, admitted := h.admitNewEntryLocked(ev, prio, false, 0, false)
		if admitted && !e.awaitingConfirm && !resyncing {
			h.wakeOneLocked()
		}
	}

	if dramOverflowed {
		h.dramOverflowed.Store(true)
	}
	if coldOverflowed {
		h.coldOverflowed.Store(true)
	}
	if h.dramOverflowed.Load() || h.coldOverflowed.Load() {
		h.overflowed.Store(true)
		h.externalGen.Add(1)
	}
}

// TakeProbeCursors returns a consistent copy of the saved DRAM and cold
// overflow cursors along with the current overflow eviction generation.
func (h *ReadyHub) TakeProbeCursors() (dramProbeCursor, coldProbeCursor, uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dramCursor, cloneColdProbeCursor(h.coldCursor), h.overflowEvictGen
}

// CommitProbeCursors persists updated DRAM and cold probe cursors and clears
// overflow flags once a full scan finishes with no intervening cap evictions
// and ReadyHub contains at least tableResidentReadyCount entries.
func (h *ReadyHub) CommitProbeCursors(
	dramCursor dramProbeCursor,
	dramScanned bool,
	dramExhausted bool,
	tableResidentReadyCount int64,
	coldCursor coldProbeCursor,
	coldScanned bool,
	coldExhausted bool,
	startEvictGen uint64,
) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if dramScanned {
		h.dramCursor = dramCursor
		if dramExhausted && h.overflowEvictGen == startEvictGen && tableResidentReadyCount <= int64(len(h.ready)) {
			h.dramOverflowed.Store(false)
		}
	}
	if coldScanned {
		h.coldCursor = cloneColdProbeCursor(coldCursor)
		if coldExhausted && h.overflowEvictGen == startEvictGen {
			h.coldOverflowed.Store(false)
		}
	}
	h.overflowed.Store(h.dramOverflowed.Load() || h.coldOverflowed.Load())
}

// ShouldActiveClaimProbe increments the successful-claim counter and reports
// whether this claim should trigger an active-claim overflow rotation probe.
func (h *ReadyHub) ShouldActiveClaimProbe() bool {
	n := h.claimsSinceProbe.Add(1)
	interval := h.overflowProbeInterval
	if interval == 0 {
		interval = DefaultReadyHubOverflowProbeInterval
	}
	return n%interval == 0
}

// OnReadyEvent implements ReadyEventObserver, applying Table-owned readiness
// transitions and authoritative AwaitingConfirm / ProvisionalLeaseUntilMS state.
func (h *ReadyHub) OnReadyEvent(ev queue.ReadyEvent) {
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() {
		return
	}

	switch ev.Kind {
	case queue.ReadyEventReady:
		if h.isPointerPausedAtSeqLocked(ev.Pointer, ev.EventSeq) {
			return
		}
		prio := ev.Priority
		if prio == 0 {
			prio = queue.DefaultScopePriority
		}
		if e, ok := h.ready[ev.Pointer]; ok {
			h.nextVer++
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
			if ev.EventSeq > e.authSeq {
				e.authSeq = ev.EventSeq
			}

			if ev.AwaitingConfirm {
				e.awaitingConfirm = true
				e.confirmDeadlineMS = ev.ProvisionalLeaseUntilMS
				h.removeSelectableLocked(e)
				h.addOrUpdateDeferredLocked(e)
				return
			}

			h.removeDeferredLocked(e)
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
			return
		}

		e, admitted := h.admitNewEntryLocked(ev, prio, false, 0, true)
		if admitted && !e.awaitingConfirm && !h.resyncing.Load() {
			h.wakeOneLocked()
		}

	case queue.ReadyEventEmpty, queue.ReadyEventParked:
		if e, ok := h.ready[ev.Pointer]; ok {
			h.deleteEntryLocked(e)
		} else {
			h.removeDeferredByPtrLocked(ev.Pointer)
		}

	case queue.ReadyEventScopePaused:
		if ev.EventSeq > h.lastScopePauseSeq {
			h.lastScopePauseSeq = ev.EventSeq
		}
		h.scopePauseGen++
		h.overflowEvictGen++
		if h.pausedScopes == nil {
			h.pausedScopes = make(map[readyHubScopeKey]uint64)
		}
		key := readyHubScopeKey{level: ev.ScopeLevel, id: ev.ScopeID}
		if cur, ok := h.pausedScopes[key]; !ok || ev.EventSeq >= cur {
			h.pausedScopes[key] = ev.EventSeq
		}
		evicted := h.evictPausedScopeLocked(ev.ScopeLevel, ev.ScopeID)
		if evicted > 0 {
			h.overflowed.Store(true)
			h.dramOverflowed.Store(true)
			h.nextExternalProbeAtMS.Store(0)
			h.nextExternalConfirmAtMS.Store(0)
			h.externalGen.Add(1)
			if !h.resyncing.Load() {
				h.wakeAllLocked()
			}
		}

	case queue.ReadyEventScopeUnpaused:
		delete(h.pausedScopes, readyHubScopeKey{level: ev.ScopeLevel, id: ev.ScopeID})
		h.overflowEvictGen++
		h.overflowed.Store(true)
		h.dramOverflowed.Store(true)
		h.nextExternalProbeAtMS.Store(0)
		h.nextExternalConfirmAtMS.Store(0)
		h.externalGen.Add(1)
		if !h.resyncing.Load() {
			h.wakeAllLocked()
		}
	}
}

// evictPausedScopeLocked removes all non-finalize entries matching
// (level, scopeID) from ReadyHub. Uses O(entries in L4) indexed lookup for
// L4 pauses and bounded scan over h.ready for L1..L3 pauses. Caller locks h.mu.
func (h *ReadyHub) evictPausedScopeLocked(level uint8, scopeID [16]byte) int {
	var victims []*readyEntry
	if level == queue.ScopeLevelL4 {
		if g := h.groups[scopeID]; g != nil && len(g.ptrs) > 0 {
			for _, e := range g.ptrs {
				if !queue.IsFinalizePointer(e.ptr) {
					victims = append(victims, e)
				}
			}
		}
		if sd := h.scopeDeferredMax[scopeID]; sd != nil && len(*sd) > 0 {
			for _, e := range *sd {
				if !queue.IsFinalizePointer(e.ptr) {
					victims = append(victims, e)
				}
			}
		}
	} else {
		for _, e := range h.ready {
			if !queue.IsFinalizePointer(e.ptr) && pointerMatchesScope(e.ptr, level, scopeID) {
				victims = append(victims, e)
			}
		}
	}
	for _, v := range victims {
		h.deleteEntryLocked(v)
	}
	return len(victims)
}

// OnPointerReady implements ReadyObserver.
func (h *ReadyHub) OnPointerReady(ptr queue.PointerKey, minAtMS int64, count int64) {
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() {
		return
	}

	if e, ok := h.ready[ptr]; ok {
		h.nextVer++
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
		return
	}

	ev := queue.ReadyEvent{
		Kind:    queue.ReadyEventReady,
		Pointer: ptr,
		MinAtMS: minAtMS,
		Count:   count,
	}
	e, admitted := h.admitNewEntryLocked(ev, 0, false, 0, true)
	if admitted && !e.awaitingConfirm && !h.resyncing.Load() {
		h.wakeOneLocked()
	}
}

// OnPointerEmpty implements ReadyObserver.
func (h *ReadyHub) OnPointerEmpty(ptr queue.PointerKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.ready[ptr]; ok {
		h.deleteEntryLocked(e)
	} else {
		h.removeDeferredByPtrLocked(ptr)
	}
}

// OnPointerParked implements ReadyObserver.
func (h *ReadyHub) OnPointerParked(ptr queue.PointerKey, _ int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.ready[ptr]; ok {
		h.deleteEntryLocked(e)
	} else {
		h.removeDeferredByPtrLocked(ptr)
	}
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
	h.deleteEntryLocked(e)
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
	defer h.unlockAndNotify()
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
	defer h.unlockAndNotify()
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
		e := h.deferredHeap[0]
		h.removeDeferredLocked(e)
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
// version for ClaimWork. Every rotationDispatchInterval picks, when due
// candidates from rotating overflow probes are queued, SelectNext dispatches
// a live rotation candidate directly so overflowed scopes cannot starve under
// sustained load. Otherwise the first pick in each EarliestDuePickInterval
// cycle takes the earliest due bucket and the other picks perform O(log G)
// weighted random selection across all due L4 scopes via the due Fenwick tree.
//
// When no pointer is currently due, nextWakeMS applies lookaheadMS strictly to
// future item due times and never to confirmation or transient deferral
// deadlines.
func (h *ReadyHub) SelectNext(nowMS, lookaheadMS int64) (queue.PointerKey, uint16, int64, uint64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed.Load() || h.resyncing.Load() {
		return queue.PointerKey{}, 0, 0, 0, false
	}

	earliestDeferralMS := h.releaseExpiredDeferralsLocked(nowMS)
	cutoffMS := nowMS + lookaheadMS
	h.syncDueCutoffLocked(cutoffMS)

	if len(h.dueTree.groups) == 0 {
		var nextWakeMS int64
		if len(h.futureHeap) > 0 {
			nextWakeMS = h.futureHeap[0].minAtMS - lookaheadMS
			if nextWakeMS <= 0 {
				nextWakeMS = 1
			}
		}
		if earliestDeferralMS > 0 && (nextWakeMS == 0 || earliestDeferralMS < nextWakeMS) {
			nextWakeMS = earliestDeferralMS
		}
		return queue.PointerKey{}, 0, nextWakeMS, 0, false
	}

	seq := h.selectSeq
	h.selectSeq++
	h.dispatchesSinceRotate++

	if seq%queue.EarliestDuePickInterval == 0 {
		e := h.dueMinHeap[0].ptrs[0]
		h.removeFromRotationQueueLocked(e)
		return e.ptr, h.entryPriorityLocked(e), 0, e.ver, true
	}

	if h.rotLen > 0 && h.rotationDispatchInterval > 0 && h.dispatchesSinceRotate >= h.rotationDispatchInterval {
		for h.rotLen > 0 {
			e := h.popRotationLocked()
			if e == nil {
				break
			}
			if cur, ok := h.ready[e.ptr]; !ok || cur != e || e.heapIdx < 0 {
				continue
			}
			if e.minAtMS <= cutoffMS {
				h.dispatchesSinceRotate = 0
				return e.ptr, h.entryPriorityLocked(e), 0, e.ver, true
			}
		}
	}

	var winG *l4ReadyGroup
	if len(h.dueTree.groups) == 1 {
		winG = h.dueTree.groups[0]
	} else {
		target := h.rng.Uint64N(h.dueTree.totalWeight)
		winG = h.dueTree.findByWeight(target)
	}

	if len(winG.ptrs) == 1 || h.scopeCap <= 1 {
		e := winG.ptrs[0]
		h.removeFromRotationQueueLocked(e)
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

	h.removeFromRotationQueueLocked(chosen.entry)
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
	return h.hasDueWorkLocked(nowMS + lookaheadMS)
}

// WakeOne wakes the oldest sleeping WaitForReady* caller, if any.
func (h *ReadyHub) WakeOne() {
	h.mu.Lock()
	h.wakeOneLocked()
	h.unlockAndNotify()
}

// WakeAll wakes every sleeping WaitForReady* caller (used on Fence after
// closing FenceCh and when a resync completes).
func (h *ReadyHub) WakeAll() {
	h.mu.Lock()
	h.wakeAllLocked()
	h.unlockAndNotify()
}

// SeedColdReady inserts or updates discovered evicted ready pointers without
// overwriting an earlier hot entry or disturbing deferred entries. Returns the
// number of selectable pointers added or moved earlier.
func (h *ReadyHub) SeedColdReady(events []queue.ReadyEvent) int {
	return h.SeedOverflowReady(events, false, 0)
}

// SeedOverflowReady inserts or refreshes discovered DRAM or cold ready
// pointers while honoring MaxEntries, MaxEntriesPerScope, and Table-owned
// AwaitingConfirm state. When rotateAdmit is true, newly admitted due selectable
// candidates (minAtMS <= cutoffMS) are enqueued in the bounded rotation queue
// so SelectNext gives them a guaranteed dispatch turn. Returns the number of
// selectable pointers added or moved earlier.
func (h *ReadyHub) SeedOverflowReady(events []queue.ReadyEvent, rotateAdmit bool, cutoffMS int64) int {
	return h.seedOverflowReady(events, rotateAdmit, cutoffMS, 0, false, 0)
}

func (h *ReadyHub) seedOverflowReady(
	events []queue.ReadyEvent,
	rotateAdmit bool,
	cutoffMS int64,
	maxRotAdd int,
	checkEvictGen bool,
	startEvictGen uint64,
) int {
	return h.seedOverflowReadyGuarded(events, rotateAdmit, cutoffMS, maxRotAdd, checkEvictGen, startEvictGen, false, 0)
}

func (h *ReadyHub) seedOverflowReadyGuarded(
	events []queue.ReadyEvent,
	rotateAdmit bool,
	cutoffMS int64,
	maxRotAdd int,
	checkEvictGen bool,
	startEvictGen uint64,
	checkPauseGen bool,
	startPauseGen uint64,
) int {
	if len(events) == 0 {
		return 0
	}
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() || h.resyncing.Load() {
		return 0
	}
	if checkPauseGen && h.scopePauseGen != startPauseGen {
		h.overflowed.Store(true)
		return 0
	}
	rotCap := h.rotationQueueCapLocked()
	if maxRotAdd <= 0 || maxRotAdd > rotCap {
		maxRotAdd = rotCap
	}
	intervenedEvict := checkEvictGen && h.overflowEvictGen != startEvictGen
	seeded := 0
	rotAdded := 0
	for _, ev := range events {
		if ev.Kind != queue.ReadyEventReady {
			continue
		}
		if h.isPointerPausedAtSeqLocked(ev.Pointer, ev.EventSeq) {
			continue
		}
		prio := ev.Priority
		if prio == 0 {
			prio = queue.DefaultScopePriority
		}
		if e, ok := h.ready[ev.Pointer]; ok {
			if ev.EventSeq > 0 && e.authSeq > 0 && ev.EventSeq < e.authSeq {
				// Reject stale probe snapshot strictly older than the last
				// authoritative Table transition applied to this entry.
				continue
			}
			if ev.AwaitingConfirm {
				if !e.awaitingConfirm && e.deferredIdx < 0 {
					// Never re-defer an already selectable entry from a probe.
					continue
				}
				if ev.MinAtMS < e.minAtMS {
					e.minAtMS = ev.MinAtMS
				}
				if ev.Count > e.count {
					e.count = ev.Count
				}
				e.awaitingConfirm = true
				if ev.ProvisionalLeaseUntilMS > e.confirmDeadlineMS {
					e.confirmDeadlineMS = ev.ProvisionalLeaseUntilMS
				}
				if ev.EventSeq > e.authSeq {
					e.authSeq = ev.EventSeq
				}
				h.removeSelectableLocked(e)
				h.addOrUpdateDeferredLocked(e)
				continue
			}
			if e.awaitingConfirm {
				if ev.EventSeq > 0 && ev.EventSeq > e.authSeq {
					// Authoritative Table transition cleared provisional state
					// (for example ConfirmLease on an unhydrated delta).
					h.removeDeferredLocked(e)
					e.awaitingConfirm = false
					e.confirmDeadlineMS = 0
					e.authSeq = ev.EventSeq
					if ev.MinAtMS < e.minAtMS {
						e.minAtMS = ev.MinAtMS
					}
					if ev.Count > e.count {
						e.count = ev.Count
					}
					e.priority = prio
					h.nextVer++
					e.ver = h.nextVer
					h.pushSelectableLocked(e)
					seeded++
					continue
				}
				if ev.MinAtMS < e.minAtMS {
					e.minAtMS = ev.MinAtMS
				}
				if ev.Count > e.count {
					e.count = ev.Count
				}
				continue
			}
			if e.deferredIdx >= 0 {
				// Preserve transient deferral while folding any earlier cold timestamp.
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
			if ev.EventSeq > e.authSeq {
				e.authSeq = ev.EventSeq
			}
			if changed {
				h.nextVer++
				e.ver = h.nextVer
				h.fixSelectableLocked(e)
				seeded++
			}
			// Do not re-queue entries that are already selectable in h.ready.
			continue
		}

		if ev.AwaitingConfirm && intervenedEvict {
			// Skip inserting a potentially stale deferred probe snapshot after
			// an intervening cap eviction; keep overflowed set for a fresh probe.
			h.markOverflowedLocked(ev.MinAtMS, true, ev.ProvisionalLeaseUntilMS)
			continue
		}

		canRotate := rotateAdmit && !ev.AwaitingConfirm && ev.MinAtMS <= cutoffMS && h.rotLen < rotCap && rotAdded < maxRotAdd
		e, admitted := h.admitNewEntryLocked(ev, prio, canRotate, cutoffMS, false)
		if !admitted {
			continue
		}
		if !e.awaitingConfirm {
			if canRotate && !e.inRotationQueue {
				h.enqueueRotationLocked(e)
				rotAdded++
			}
			seeded++
		}
	}
	if seeded > 1 {
		h.wakeOneLocked()
	}
	return seeded
}

// ExternalGen returns a monotonically increasing counter bumped under h.mu on
// every NotifyExternalReady call or cap-rejection so ClaimWork avoids lost
// wakeups when probing overflowed or evicted ready pointers before parking.
func (h *ReadyHub) ExternalGen() uint64 {
	return h.externalGen.Load()
}

// HasPendingExternalProbe reports whether a Table-side external readiness
// notification (or a previously discovered future wake timestamp) requires
// probing overflowed/evicted ready pointers before selecting from ReadyHub.
func (h *ReadyHub) HasPendingExternalProbe(cutoffMS int64) bool {
	return h.HasPendingExternalProbeAt(cutoffMS, 0)
}

// HasPendingExternalProbeAt checks externalGen changes, item due wake hints
// (using nowMS + lookaheadMS), and confirmation deadline wake hints (using
// nowMS verbatim without lookahead).
func (h *ReadyHub) HasPendingExternalProbeAt(nowMS, lookaheadMS int64) bool {
	if h.externalGen.Load() != h.probedExternalGen.Load() {
		return true
	}
	if nextAt := h.nextExternalProbeAtMS.Load(); nextAt > 0 && nowMS+lookaheadMS >= nextAt {
		return true
	}
	if nextConfirm := h.nextExternalConfirmAtMS.Load(); nextConfirm > 0 && nowMS >= nextConfirm {
		return true
	}
	return false
}

// MarkExternalProbeDone records that overflowed/evicted ready pointers were
// probed at seenGen with an optional earliest future item wake timestamp.
func (h *ReadyHub) MarkExternalProbeDone(seenGen uint64, nextWakeAtMS int64, hasNextWake bool) {
	h.MarkExternalProbeDoneWithConfirm(seenGen, nextWakeAtMS, hasNextWake, 0, false)
}

// MarkExternalProbeDoneWithConfirm records that overflowed/evicted ready
// pointers were probed at seenGen with separate item due time and confirmation
// deadline wake hints.
func (h *ReadyHub) MarkExternalProbeDoneWithConfirm(
	seenGen uint64,
	nextItemWakeAtMS int64,
	hasItemWake bool,
	nextConfirmWakeAtMS int64,
	hasConfirmWake bool,
) {
	h.mu.Lock()
	if seenGen > h.probedExternalGen.Load() {
		h.probedExternalGen.Store(seenGen)
	}
	if h.externalGen.Load() == seenGen {
		if hasItemWake && nextItemWakeAtMS > 0 {
			h.nextExternalProbeAtMS.Store(nextItemWakeAtMS)
		} else {
			h.nextExternalProbeAtMS.Store(0)
		}
		if hasConfirmWake && nextConfirmWakeAtMS > 0 {
			h.nextExternalConfirmAtMS.Store(nextConfirmWakeAtMS)
		} else {
			h.nextExternalConfirmAtMS.Store(0)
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
	h.nextExternalConfirmAtMS.Store(0)
	h.externalGen.Add(1)
	if !h.closed.Load() && !h.resyncing.Load() {
		h.wakeAllLocked()
	}
	h.unlockAndNotify()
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
			break
		}
	}
	// Always signal wakeSink (bumping nodeQueueWakeHub sequence counters and
	// waking at most one matching node waiter) even when a local per-shard
	// waiter was popped, so ClaimWorkNode waiters with wider lookahead or in
	// their scan-to-park window never miss a readiness transition.
	if h.pendingSinkWake >= 0 {
		h.pendingSinkWake++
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
	h.pendingSinkWake = -1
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
	return h.waitForReadyWithAbortAt(ctx, abortCh, nowMS, lookaheadMS, wakeAtMS, timeout, false, 0, nil)
}

// WaitForReadyWithAbortAtGen is like WaitForReadyWithAbortAt, returning
// immediately if NotifyExternalReady or cap-rejection ran since seenExternalGen
// was sampled.
func (h *ReadyHub) WaitForReadyWithAbortAtGen(ctx context.Context, abortCh <-chan struct{}, nowMS, lookaheadMS, wakeAtMS int64, timeout time.Duration, seenExternalGen uint64) error {
	return h.waitForReadyWithAbortAt(ctx, abortCh, nowMS, lookaheadMS, wakeAtMS, timeout, true, seenExternalGen, nil)
}

// WaitForReadyWithAbortAtGenCheck behaves like WaitForReadyWithAbortAtGen and
// additionally invokes readyGenChanged (a lock-free atomic check such as
// tbl.ReadyGen() != sampledGen) under h.mu before registering the waiter so
// concurrent Table readiness transitions racing an overflow probe never cause
// a lost wakeup.
func (h *ReadyHub) WaitForReadyWithAbortAtGenCheck(
	ctx context.Context,
	abortCh <-chan struct{},
	nowMS, lookaheadMS, wakeAtMS int64,
	timeout time.Duration,
	seenExternalGen uint64,
	readyGenChanged func() bool,
) error {
	return h.waitForReadyWithAbortAt(ctx, abortCh, nowMS, lookaheadMS, wakeAtMS, timeout, true, seenExternalGen, readyGenChanged)
}

func (h *ReadyHub) waitForReadyWithAbortAt(
	ctx context.Context,
	abortCh <-chan struct{},
	nowMS, lookaheadMS, wakeAtMS int64,
	timeout time.Duration,
	checkExtGen bool,
	seenExternalGen uint64,
	readyGenChanged func() bool,
) error {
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
	if readyGenChanged != nil && readyGenChanged() {
		h.mu.Unlock()
		return nil
	}
	if cur := h.clock.NowMS(); cur > nowMS {
		nowMS = cur
	}
	if !h.resyncing.Load() && h.hasDueWorkLocked(nowMS+lookaheadMS) {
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
		h.unlockAndNotify()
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
	defer h.unlockAndNotify()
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
