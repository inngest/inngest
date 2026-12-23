package engine

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// DefaultReadyHubMaxEntries caps total ready+deferred pointer entries held
	// in a bounded ReadyHub (500k).
	DefaultReadyHubMaxEntries = 500_000
	// DefaultReadyHubMaxEntriesPerScope caps ready+deferred pointer entries per
	// L4 scope in a bounded ReadyHub (2,500 = 0.5% of DefaultReadyHubMaxEntries).
	DefaultReadyHubMaxEntriesPerScope = 2_500
	// DefaultReadyHubMaxEntriesPerL1 is the recommended per-L1 (account/tenant)
	// ready+deferred entry cap in bounded multi-tenant deployments (10,000 = 2%
	// of DefaultReadyHubMaxEntries).
	DefaultReadyHubMaxEntriesPerL1 = 10_000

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
	// readyHubReclaimThreshold is the high-water entry count above which
	// ReadyHub re-allocates fresh maps and drops oversized slice backing arrays
	// upon draining back to zero entries (or on a small SyncReadyBounded reset),
	// preventing Go map buckets and heap slices from retaining burst peak memory
	// indefinitely.
	readyHubReclaimThreshold = 4096
	// readyGroupSmallMax caps the compact sorted slice used by l4ReadyGroup for
	// low-cardinality pseudo-L5 scopes (2..8 pointers) before promoting to an
	// inner readyWeightTree, avoiding a 1.4 KiB B+Tree leaf allocation on 2-bucket
	// scopes (e.g., 1 normal + 1 finalize bucket).
	readyGroupSmallMax = 8
	// readyGroupSmallDemote is the hysteresis threshold at which an inner
	// readyWeightTree demotes back to the compact sorted slice, avoiding leaf
	// allocation churn when scope cardinality oscillates around readyGroupSmallMax.
	readyGroupSmallDemote = 4
	// readyHubSelectDeferralReleaseBatch caps how many expired deferrals a
	// single SelectNext call releases back into the selectable index under
	// ReadyHub.mu, bounding lock hold time during mass lease-expiry bursts.
	readyHubSelectDeferralReleaseBatch = 128
	// a large ready tree can make one batch slow.  check elapsed time
	// between entries so other tenants can use the hub during a drain.
	readyHubDeferralReleaseBudget = 400 * time.Microsecond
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

// ReadyHubOptions configures ReadyHub's hierarchical selector caps, memory
// bounds, and overflow rotation cadence.
//
// OPERATIONAL NOTE FOR MULTI-TENANT SYSTEMS:
// Zero MaxEntries, MaxEntriesPerScope, and MaxEntriesPerL1 leave the hub
// unbounded (matching NewReadyHub). While the hierarchical L1 -> L2 -> L3 -> L4
// -> L5 selector guarantees fair weighted dispatch (default L1ScopeCap=1 gives
// strict 1:1 per-tenant odds even if one tenant has 10,000 functions), fair
// *admission* into a bounded ReadyHub ALSO requires setting MaxEntriesPerL1:
// without MaxEntriesPerL1, a single tenant with thousands of distinct L4
// functions (each below MaxEntriesPerScope) can consume the global MaxEntries
// budget and evict smaller tenants into overflow probes. Multi-tenant
// production systems SHOULD always configure MaxEntries, MaxEntriesPerScope,
// and MaxEntriesPerL1 (see DefaultReadyHubMaxEntriesPerL1) and ensure callers
// populate non-zero Scope.L1 tenant IDs on every PointerKey.
type ReadyHubOptions struct {
	Clock sys.Clock
	TopN  int // retained for config compatibility; weighted selection samples all due scopes in O(log N)
	// ScopeCap caps how many L5 key-queue buckets per L4 function contribute
	// weight (default DefaultReadySelectorScopeCap = 4).
	ScopeCap int
	// L1ScopeCap caps how many L2 child scopes per L1 tenant contribute weight
	// at the top-level selector (default DefaultReadySelectorL1Cap = 1 for strict
	// 1:1 per-tenant fairness).
	L1ScopeCap int
	// L2ScopeCap caps how many L3 apps per L2 environment contribute weight
	// inside an L1 tenant (default DefaultReadySelectorL2Cap = 1 so multi-app
	// preview environments cannot outweigh a single-app production environment).
	L2ScopeCap int
	// L3ScopeCap caps how many L4 functions per L3 app contribute weight inside
	// an L2 environment (default DefaultReadySelectorL3Cap = 4).
	L3ScopeCap         int
	MaxEntries         int // 0 = unbounded total ready+deferred entries
	MaxEntriesPerScope int // 0 = unbounded per-L4 ready+deferred entries
	// MaxEntriesPerL1 caps total selectable + deferred entries per effective L1
	// tenant (0 = unbounded, lazy heaps disabled). MUST be set in bounded
	// multi-tenant deployments (see DefaultReadyHubMaxEntriesPerL1) so a single
	// high-function-count tenant cannot monopolize MaxEntries.
	MaxEntriesPerL1          int
	OverflowProbeInterval    uint64 // default DefaultReadyHubOverflowProbeInterval (8)
	RotationDispatchInterval uint64 // default DefaultReadyHubRotationDispatchInterval (4)
	// Budget optionally attaches this hub to a node-wide elastic ReadyHubBudget
	// so idle shards do not hoard capacity while active shards borrow unused
	// node capacity up to Budget.TotalEntries().
	Budget ReadyHubBudget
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
	afterPointerHash queue.PointerHash
}

func cloneColdProbeCursor(c coldProbeCursor) coldProbeCursor {
	return c
}

type readyEntry struct {
	ptr               queue.PointerKey
	routeHash         uint64
	entryID           uint64 // monotonic per-entry tie-breaker for inner readyWeightTree
	minAtMS           int64
	indexedMinAtMS    int64 // minAtMS currently keyed in owning l4ReadyGroup.ptrs
	count             int64
	priority          uint16
	treeWeight        uint16 // cached resolved weight >= 1 when indexed in l4ReadyGroup.ptrs (0 when solo/non-selectable)
	selectable        bool
	awaitingConfirm   bool
	confirmDeadlineMS int64
	ver               uint64
	authSeq           uint64
	maxHeapIdx        int  // index in ReadyHub.selectableMaxHeap (max-heap, -1 if not in heap)
	l1SelMaxIdx       int  // index in ReadyHub.l1SelectableMax[l1] (max-heap, -1 if not tracked)
	deferredIdx       int  // index in ReadyHub.deferredHeap (min-heap, -1 if not in heap)
	deferredMaxIdx    int  // index in ReadyHub.deferredMaxHeap (max-heap, -1 if not in heap)
	scopeDefMaxIdx    int  // index in ReadyHub.scopeDeferredMax[l4] (max-heap, -1 if not in heap)
	l1DefMaxIdx       int  // index in ReadyHub.l1DeferredMax[l1] (max-heap, -1 if not tracked)
	inRotationQueue   bool // true iff linked into ReadyHub's intrusive rotation FIFO
	rotPrev           *readyEntry
	rotNext           *readyEntry
}

func (e *readyEntry) isSelectable() bool {
	return e.selectable
}

func (e *readyEntry) treeKey() readyTreeKey {
	return readyTreeKey{minAt: e.indexedMinAtMS, hi: e.routeHash, lo: e.entryID}
}

func newReadyEntry(ev queue.ReadyEvent, prio uint16, ver uint64, entryID uint64) *readyEntry {
	return &readyEntry{
		ptr:               ev.Pointer,
		routeHash:         ev.Pointer.RouteHash(),
		entryID:           entryID,
		minAtMS:           ev.MinAtMS,
		indexedMinAtMS:    ev.MinAtMS,
		count:             ev.Count,
		priority:          prio,
		awaitingConfirm:   ev.AwaitingConfirm,
		confirmDeadlineMS: ev.ProvisionalLeaseUntilMS,
		ver:               ver,
		authSeq:           ev.EventSeq,
		maxHeapIdx:        -1,
		l1SelMaxIdx:       -1,
		deferredIdx:       -1,
		deferredMaxIdx:    -1,
		scopeDefMaxIdx:    -1,
		l1DefMaxIdx:       -1,
	}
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
	key    l4GroupKey
	l4     [16]byte
	parent *l3ReadyGroup

	// Selectable entries in this L4 scope (mutually exclusive storage tiers):
	//   - len == 1: stored inline in solo (zero extra allocations).
	//   - small != nil (2 <= len <= readyGroupSmallMax): compact sorted slice in
	//     ascending treeKey order (avoids allocating a 1.4 KiB B+Tree leaf on
	//     low-cardinality 2..8 bucket scopes).
	//   - ptrs != nil (len > readyGroupSmallDemote): weight-augmented B+Tree
	//     ordered by (minAtMS, routeHash, entryID).
	solo  *readyEntry
	small []*readyEntry
	ptrs  *readyWeightTree[*readyEntry]

	minAtMS        int64  // cached earliestEntry().minAtMS
	l4Hi           uint64 // big-endian l4[:8] for native key ordering
	l4Lo           uint64 // big-endian l4[8:] for native key ordering
	earliestWeight uint16 // cached resolved weight of earliestEntry()
	treeWeight     uint64 // cached weight indexed in parent l3ReadyGroup
}

func (g *l4ReadyGroup) treeKey() readyTreeKey {
	return readyTreeKey{minAt: g.minAtMS, hi: g.l4Hi, lo: g.l4Lo}
}

func (g *l4ReadyGroup) tierKey() readyTreeKey { return g.treeKey() }
func (g *l4ReadyGroup) tierMinAtMS() int64    { return g.minAtMS }
func (g *l4ReadyGroup) tierWeight() uint64    { return g.treeWeight }

func (g *l4ReadyGroup) selectWeighted(cutoffMS int64, rng *rand.Rand) *readyEntry {
	if g.solo != nil {
		return g.solo
	}
	if g.small != nil {
		return g.selectWeightedSmall(cutoffMS, rng)
	}
	dueW := g.ptrs.prefixWeight(cutoffMS)
	return g.ptrs.findByWeight(rng.Uint64N(dueW))
}

func (g *l4ReadyGroup) len() int {
	if g.ptrs != nil {
		return g.ptrs.len()
	}
	if len(g.small) > 0 {
		return len(g.small)
	}
	if g.solo != nil {
		return 1
	}
	return 0
}

func (g *l4ReadyGroup) earliestEntry() *readyEntry {
	if g.ptrs != nil {
		e, _ := g.ptrs.min()
		return e
	}
	if len(g.small) > 0 {
		return g.small[0]
	}
	return g.solo
}

func (g *l4ReadyGroup) latestEntry() *readyEntry {
	if g.ptrs != nil {
		e, _ := g.ptrs.max()
		return e
	}
	if len(g.small) > 0 {
		return g.small[len(g.small)-1]
	}
	return g.solo
}

func (g *l4ReadyGroup) smallSearch(k readyTreeKey) int {
	lo, hi := 0, len(g.small)
	for lo < hi {
		mid := (lo + hi) >> 1
		if g.small[mid].treeKey().less(k) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func (g *l4ReadyGroup) smallInsertSorted(e *readyEntry) {
	pos := g.smallSearch(e.treeKey())
	g.small = append(g.small, nil)
	copy(g.small[pos+1:], g.small[pos:])
	g.small[pos] = e
}

func (g *l4ReadyGroup) addEntry(e *readyEntry, resolveWeight func(*readyEntry) uint16) {
	if g.ptrs == nil && g.small == nil && g.solo == nil {
		e.selectable = true
		e.indexedMinAtMS = e.minAtMS
		e.treeWeight = 0
		g.solo = e
		return
	}
	if g.solo != nil {
		// Upgrade 1 -> 2 into compact sorted slice (avoids 1.4 KiB B+Tree leaf).
		old := g.solo
		g.solo = nil
		old.indexedMinAtMS = old.minAtMS
		old.treeWeight = resolveWeight(old)

		e.selectable = true
		e.indexedMinAtMS = e.minAtMS
		e.treeWeight = resolveWeight(e)

		if e.treeKey().less(old.treeKey()) {
			g.small = []*readyEntry{e, old}
		} else {
			g.small = []*readyEntry{old, e}
		}
		return
	}
	if g.small != nil {
		w := resolveWeight(e)
		e.selectable = true
		e.indexedMinAtMS = e.minAtMS
		e.treeWeight = w
		if len(g.small) < readyGroupSmallMax {
			g.smallInsertSorted(e)
			return
		}
		// Promote readyGroupSmallMax -> B+Tree.
		ptrs := &readyWeightTree[*readyEntry]{}
		for _, prev := range g.small {
			ptrs.insert(prev.treeKey(), prev, uint64(prev.treeWeight))
		}
		ptrs.insert(e.treeKey(), e, uint64(w))
		g.small = nil
		g.ptrs = ptrs
		return
	}
	w := resolveWeight(e)
	e.selectable = true
	e.indexedMinAtMS = e.minAtMS
	e.treeWeight = w
	g.ptrs.insert(e.treeKey(), e, uint64(w))
}

func (g *l4ReadyGroup) updateEntry(e *readyEntry, resolveWeight func(*readyEntry) uint16) {
	if g.solo == e {
		e.indexedMinAtMS = e.minAtMS
		return
	}
	if g.small != nil {
		newW := resolveWeight(e)
		e.treeWeight = newW
		if e.minAtMS != e.indexedMinAtMS {
			pos := g.smallSearch(e.treeKey())
			if pos < len(g.small) && g.small[pos] == e {
				copy(g.small[pos:], g.small[pos+1:])
				g.small[len(g.small)-1] = nil
				g.small = g.small[:len(g.small)-1]
			}
			e.indexedMinAtMS = e.minAtMS
			g.smallInsertSorted(e)
		}
		return
	}
	if g.ptrs == nil {
		return
	}
	newW := resolveWeight(e)
	if e.minAtMS != e.indexedMinAtMS {
		g.ptrs.delete(e.treeKey())
		e.indexedMinAtMS = e.minAtMS
		e.treeWeight = newW
		g.ptrs.insert(e.treeKey(), e, uint64(newW))
		return
	}
	if e.treeWeight != newW {
		e.treeWeight = newW
		g.ptrs.updateWeight(e.treeKey(), uint64(newW))
	}
}

func (g *l4ReadyGroup) removeEntry(e *readyEntry) {
	if !e.selectable {
		return
	}
	if g.solo == e {
		g.solo = nil
		e.selectable = false
		e.treeWeight = 0
		return
	}
	if g.small != nil {
		pos := g.smallSearch(e.treeKey())
		if pos < len(g.small) && g.small[pos] == e {
			last := len(g.small) - 1
			copy(g.small[pos:], g.small[pos+1:])
			g.small[last] = nil
			g.small = g.small[:last]
		}
		e.selectable = false
		e.treeWeight = 0
		if len(g.small) == 1 {
			rem := g.small[0]
			g.small = nil
			g.solo = rem
			rem.treeWeight = 0
		} else if len(g.small) == 0 {
			g.small = nil
		}
		return
	}
	if g.ptrs != nil {
		g.ptrs.delete(e.treeKey())
		e.selectable = false
		e.treeWeight = 0
		n := g.ptrs.len()
		if n == 0 {
			g.ptrs = nil
		} else if n == 1 {
			rem, _ := g.ptrs.min()
			g.ptrs = nil
			g.solo = rem
			rem.treeWeight = 0
		} else if n <= readyGroupSmallDemote {
			// Demote with hysteresis back to compact sorted slice so the B+Tree
			// leaf is reclaimed once cardinality shrinks well below promotion.
			small := make([]*readyEntry, 0, n)
			g.ptrs.forEach(func(x *readyEntry) bool {
				small = append(small, x)
				return true
			})
			g.ptrs = nil
			g.small = small
		}
	}
}

func (g *l4ReadyGroup) selectWeightedSmall(cutoffMS int64, rng *rand.Rand) *readyEntry {
	var dueW uint64
	dueN := 0
	for _, e := range g.small {
		if e.minAtMS > cutoffMS {
			break
		}
		dueW += uint64(e.treeWeight)
		dueN++
	}
	if dueN <= 1 {
		return g.small[0]
	}
	target := rng.Uint64N(dueW)
	for i := range dueN - 1 {
		w := uint64(g.small[i].treeWeight)
		if target < w {
			return g.small[i]
		}
		target -= w
	}
	return g.small[dueN-1]
}

func (g *l4ReadyGroup) forEachEntry(fn func(*readyEntry) bool) bool {
	if g.ptrs != nil {
		stopped := false
		g.ptrs.forEach(func(e *readyEntry) bool {
			if !fn(e) {
				stopped = true
				return false
			}
			return true
		})
		return !stopped
	}
	if len(g.small) > 0 {
		for _, e := range g.small {
			if !fn(e) {
				return false
			}
		}
		return true
	}
	if g.solo != nil {
		return fn(g.solo)
	}
	return true
}

func (g *l4ReadyGroup) forEachEntryReverse(fn func(*readyEntry) bool) bool {
	if g.ptrs != nil {
		stopped := false
		g.ptrs.forEachReverse(func(e *readyEntry) bool {
			if !fn(e) {
				stopped = true
				return false
			}
			return true
		})
		return !stopped
	}
	if len(g.small) > 0 {
		for i := len(g.small) - 1; i >= 0; i-- {
			if !fn(g.small[i]) {
				return false
			}
		}
		return true
	}
	if g.solo != nil {
		return fn(g.solo)
	}
	return true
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

type readyWaiter struct {
	ch     chan struct{}
	scope  readyHubScopeKey // level == 0 for global waiters, L1..L4 for scoped waiters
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
// clock calls). ReadyHub.mu has lockrank.QueueReady [32] and is a strict leaf
// lock: it must never be held while acquiring any Table, Shard, or
// QueueReadyBudget lock.
type ReadyHub struct {
	mu       lockrank.TimedMutex[lockrank.QueueReady]
	clock    sys.Clock
	closed   atomic.Bool
	scopeCap int // L4 -> L5 cap
	l1Cap    int // L1 -> L2 cap
	l2Cap    int // L2 -> L3 cap
	l3Cap    int // L3 -> L4 cap

	maxEntries               atomic.Int64
	maxEntriesPerScope       atomic.Int64
	maxEntriesPerL1          atomic.Int64
	overflowProbeInterval    uint64
	rotationDispatchInterval uint64

	budget           ReadyHubBudget // guarded by mu
	budgetGranted    atomic.Int64   // written under mu, read lock-free by budget
	budgetNeedsFloor atomic.Bool    // written under mu, read lock-free by reclaimer
	budgetNeedsFair  atomic.Bool    // written under mu, read lock-free by reclaimer
	budgetActive     atomic.Bool    // written under mu; mirrors membership in eb.activeHubs
	entryCount       atomic.Int64   // mirrors len(ready), written under mu, read lock-free

	resyncing  atomic.Bool
	resyncDone chan struct{}

	ready             map[queue.PointerKey]*readyEntry
	deferred          map[queue.PointerKey]*readyEntry
	deferredHeap      deferredEntryHeap
	deferredCount     atomic.Int64 // mirrors len(deferredHeap) for lock-free HasDeferrals
	deferredMaxHeap   deferredEntryMaxHeap
	scopeDeferredMax  map[[16]byte]*scopeDeferredMaxHeap
	scopeTotalCount   map[[16]byte]int
	l1TotalCount      map[l1GroupKey]int
	l1CountNodes      map[l1GroupKey]*l1CountEntry        // O(1) lookup into l1CountHeap
	l1CountHeap       l1CountMaxHeap                      // O(1) heaviest L1 tenant peek for reclamation
	l1SelectableMax   map[l1GroupKey]*l1SelectableMaxHeap // maintained lazily only when maxEntriesPerL1 > 0
	l1DeferredMax     map[l1GroupKey]*l1DeferredMaxHeap   // maintained lazily only when maxEntriesPerL1 > 0
	l1Groups          map[l1GroupKey]*l1ReadyGroup
	l2Groups          map[l2GroupKey]*l2ReadyGroup
	l3Groups          map[l3GroupKey]*l3ReadyGroup
	l4Groups          map[l4GroupKey]*l4ReadyGroup
	rawL4Groups       map[[16]byte]l4GroupList // raw Scope.L4 -> l4ReadyGroup(s) for MaxEntriesPerScope & L4 pauses
	byScope           map[readyHubScopeKey]scopeTargetList
	l1Tree            readyWeightTree[*l1ReadyGroup] // all L1 scopes ordered by (minAtMS, hi, lo) with subtree weights
	selectableMaxHeap globalReadyMaxHeap
	selectableCount   int
	peakReadyLen      int

	// Intrusive FIFO queue of selectable entries admitted or refreshed by
	// rotating overflow probes. Every entry in this list is already inside
	// h.ready (zero extra capacity beyond maxEntries/maxEntriesPerScope).
	rotHead               *readyEntry
	rotTail               *readyEntry
	rotLen                int
	rotLenAtomic          atomic.Int32 // mirrors rotLen for lock-free NeedsRotateProbe
	dispatchesSinceRotate uint64

	waitHead            *readyWaiter
	waitTail            *readyWaiter
	waitCount           int
	waitCountAtomic     atomic.Int64 // mirrors waitCount for lock-free WaiterCount and WakeOneIfDue
	scopedWaiters       map[readyHubScopeKey]*scopedWaiterQueue
	scopedWaiterCount   atomic.Int64 // total parked scoped waiters across all L1..L4 queues
	wakeSink            atomic.Pointer[func(wake int)]
	externalWaiterCheck atomic.Pointer[func() bool]
	pendingSinkWake     int

	resolvePriority      func(queue.PointerKey) uint16
	resolveScopePriority func(level uint8, scope queue.ScopePath) uint16

	nextVer         uint64
	nextEntryID     uint64
	nextGroupID     uint64
	selectSeq       uint64
	scopedSelectSeq uint64 // independent 25/75 counter for SelectNextForScope (prevents phase-lock with SelectNext)
	rng             *rand.Rand

	// Overflow tracking and resumable probe cursors (mutated under mu).
	overflowed        atomic.Bool
	dramOverflowed    atomic.Bool
	coldOverflowed    atomic.Bool
	overflowEvictGen  uint64
	entryLossGen      uint64 // bumped when an entry leaves the hub or moves to a later time
	syncGen           uint64 // bumped on SyncReadyBounded, SetResyncing(true), and Close
	cursorGen         uint64 // bumped on SyncReadyBounded, SetResyncing(true), Close, and cursor commit
	scopePauseGen     uint64
	lastScopePauseSeq uint64
	pausedScopes      map[readyHubScopeKey]uint64
	dramCursor        dramProbeCursor
	coldCursor        coldProbeCursor
	claimsSinceProbe  atomic.Uint64
	rotProbeSeq       atomic.Uint64
	rotProbeInFlight  atomic.Bool

	externalGen             atomic.Uint64
	probedExternalGen       atomic.Uint64
	nextExternalProbeAtMS   atomic.Int64
	nextExternalConfirmAtMS atomic.Int64
	extProbeExecs           atomic.Uint64 // non-rotating ProbeOverflowIntoHub executions

	// Strictly bounded FIFO ring recording the latest authoritative EventSeq
	// of recently deleted/parked pointers (len(removedSeq) <= readyHubRemovedSeqCap)
	// so delayed stale ReadyEventReady snapshots arriving after deletion cannot
	// resurrect removed pointers without introducing an unbounded tombstone map.
	removedSeq     map[queue.PointerKey]uint64
	removedSeqRing []removedAuthEntry
	removedSeqHead int
}

const readyHubRemovedSeqCap = 4096

type removedAuthEntry struct {
	ptr queue.PointerKey
	seq uint64
}

func (h *ReadyHub) recordRemovedAuthSeqLocked(ptr queue.PointerKey, seq uint64) {
	if seq == 0 {
		return
	}
	if cur, ok := h.removedSeq[ptr]; ok && seq <= cur {
		return
	}
	if h.removedSeq == nil {
		h.removedSeq = make(map[queue.PointerKey]uint64, 64)
	}
	if len(h.removedSeqRing) < readyHubRemovedSeqCap {
		h.removedSeqRing = append(h.removedSeqRing, removedAuthEntry{ptr: ptr, seq: seq})
	} else {
		old := h.removedSeqRing[h.removedSeqHead]
		if cur, ok := h.removedSeq[old.ptr]; ok && cur == old.seq {
			delete(h.removedSeq, old.ptr)
		}
		h.removedSeqRing[h.removedSeqHead] = removedAuthEntry{ptr: ptr, seq: seq}
		h.removedSeqHead++
		if h.removedSeqHead >= readyHubRemovedSeqCap {
			h.removedSeqHead = 0
		}
	}
	h.removedSeq[ptr] = seq
}

func (h *ReadyHub) isStaleAfterRemovalLocked(ptr queue.PointerKey, eventSeq uint64) bool {
	if eventSeq == 0 || len(h.removedSeq) == 0 {
		return false
	}
	remSeq, ok := h.removedSeq[ptr]
	return ok && eventSeq <= remSeq
}

func (h *ReadyHub) clearRemovedAuthSeqLocked(ptr queue.PointerKey) {
	if len(h.removedSeq) > 0 {
		delete(h.removedSeq, ptr)
	}
}

func (h *ReadyHub) clearAllRemovedAuthSeqLocked() {
	h.removedSeq = nil
	h.removedSeqRing = nil
	h.removedSeqHead = 0
}

var (
	_ queue.ReadyObserver      = (*ReadyHub)(nil)
	_ queue.ReadyEventObserver = (*ReadyHub)(nil)
	_ ReadyScopeControlSink    = (*ReadyHub)(nil)
)

func claimCutoffMS(nowMS, lookaheadMS int64) int64 {
	if lookaheadMS > 0 && nowMS > math.MaxInt64-lookaheadMS {
		return math.MaxInt64
	}
	if lookaheadMS < 0 && nowMS < math.MinInt64-lookaheadMS {
		return math.MinInt64
	}
	return nowMS + lookaheadMS
}

func pointerMatchesScope(ptr queue.PointerKey, level uint8, scopeID [16]byte) bool {
	switch level {
	case queue.ScopeLevelL1:
		return ptr.Scope.L1 == scopeID
	case queue.ScopeLevelL2:
		return ptr.Scope.L2 == scopeID
	case queue.ScopeLevelL3:
		return ptr.Scope.L3 == scopeID
	case queue.ScopeLevelL4:
		return ptr.Scope.L4 == scopeID
	default:
		return false
	}
}

// NewReadyHub constructs an unbounded ReadyHub driven by clock (defaults to
// sys.NewRealClock() if nil). topN is retained for API compatibility; a
// non-positive scopeCap falls back to DefaultReadySelectorScopeCap.
//
// IMPORTANT (MULTI-TENANT SYSTEMS): NewReadyHub leaves MaxEntries,
// MaxEntriesPerScope, and MaxEntriesPerL1 unbounded (0). Multi-tenant
// production deployments SHOULD construct ReadyHub via NewReadyHubWithOptions
// with explicit MaxEntries, MaxEntriesPerScope, and MaxEntriesPerL1 (see
// DefaultReadyHubMaxEntriesPerL1) — or call SetLimits + SetL1Limit — so a
// single tenant fanning out across thousands of L4 functions cannot exhaust
// resident DRAM slots and force smaller tenants into overflow probes.
func NewReadyHub(clock sys.Clock, topN, scopeCap int) *ReadyHub {
	return NewReadyHubWithOptions(ReadyHubOptions{
		Clock:    clock,
		TopN:     topN,
		ScopeCap: scopeCap,
	})
}

// NewReadyHubWithOptions constructs a ReadyHub with hierarchical L1 -> L2 -> L3
// -> L4 -> L5 fairness, optional global/per-L4/per-L1 memory bounds, and
// overflow rotation intervals.
//
// OPERATIONAL GUIDANCE (MULTI-TENANT SYSTEMS):
//   - Always set MaxEntriesPerL1 > 0 whenever MaxEntries > 0 in a multi-tenant
//     cluster (e.g., DefaultReadyHubMaxEntriesPerL1 divided by mounted shards).
//     MaxEntriesPerL1 defaults to 0 (no per-L1 admission cap, zero heap
//     overhead) for standalone/single-tenant callers; leaving it at 0 in a
//     bounded multi-tenant deployment allows one noisy L1 tenant with thousands
//     of L4 functions to fill MaxEntries while staying under MaxEntriesPerScope
//     on every individual function.
//   - Keep L1ScopeCap and L2ScopeCap at their defaults (1) for strict 1:1
//     per-tenant and per-environment weighted fairness, and ensure all
//     PointerKeys populate a non-zero Scope.L1 (zero Scope.L1 falls back to
//     synthetic per-L4 roots).
func NewReadyHubWithOptions(opts ReadyHubOptions) *ReadyHub {
	clk := opts.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	scopeCap := opts.ScopeCap
	if scopeCap <= 0 {
		scopeCap = queue.DefaultReadySelectorScopeCap
	}
	l1Cap := opts.L1ScopeCap
	if l1Cap <= 0 {
		l1Cap = queue.DefaultReadySelectorL1Cap
	}
	l2Cap := opts.L2ScopeCap
	if l2Cap <= 0 {
		l2Cap = queue.DefaultReadySelectorL2Cap
	}
	l3Cap := opts.L3ScopeCap
	if l3Cap <= 0 {
		l3Cap = queue.DefaultReadySelectorL3Cap
	}
	maxEntries := opts.MaxEntries
	if maxEntries < 0 {
		maxEntries = 0
	}
	maxPerScope := opts.MaxEntriesPerScope
	if maxPerScope < 0 {
		maxPerScope = 0
	}
	maxPerL1 := opts.MaxEntriesPerL1
	if maxPerL1 < 0 {
		maxPerL1 = 0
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
		l1Cap:                    l1Cap,
		l2Cap:                    l2Cap,
		l3Cap:                    l3Cap,
		overflowProbeInterval:    probeInterval,
		rotationDispatchInterval: rotInterval,
		ready:                    make(map[queue.PointerKey]*readyEntry),
		deferred:                 make(map[queue.PointerKey]*readyEntry),
		scopeDeferredMax:         make(map[[16]byte]*scopeDeferredMaxHeap),
		scopeTotalCount:          make(map[[16]byte]int),
		l1TotalCount:             make(map[l1GroupKey]int),
		l1CountNodes:             make(map[l1GroupKey]*l1CountEntry),
		l1Groups:                 make(map[l1GroupKey]*l1ReadyGroup),
		l2Groups:                 make(map[l2GroupKey]*l2ReadyGroup),
		l3Groups:                 make(map[l3GroupKey]*l3ReadyGroup),
		l4Groups:                 make(map[l4GroupKey]*l4ReadyGroup),
		rawL4Groups:              make(map[[16]byte]l4GroupList),
		byScope:                  make(map[readyHubScopeKey]scopeTargetList),
		rng:                      rand.New(rand.NewPCG(0x5eed1234, 0x9e3779b9)),
	}
	if maxPerL1 > 0 {
		h.l1SelectableMax = make(map[l1GroupKey]*l1SelectableMaxHeap)
		h.l1DeferredMax = make(map[l1GroupKey]*l1DeferredMaxHeap)
	}
	h.maxEntries.Store(int64(maxEntries))
	h.maxEntriesPerScope.Store(int64(maxPerScope))
	h.maxEntriesPerL1.Store(int64(maxPerL1))
	if opts.Budget != nil {
		opts.Budget.Register(h)
	}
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

// SetExternalWaiterCheck registers an optional lock-free callback reporting
// whether an external waiter multiplexer (such as cluster's nodeQueueWakeHub)
// has parked waiters. Used by cap-rejection to wake parked external waiters
// without bumping externalGen when ReadyHub already holds due work. Pass nil
// to clear.
func (h *ReadyHub) SetExternalWaiterCheck(fn func() bool) {
	if fn == nil {
		h.externalWaiterCheck.Store(nil)
		return
	}
	h.externalWaiterCheck.Store(&fn)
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

// MaxEntriesPerL1 returns the configured per-L1 cap on selectable + deferred
// entries (0 means unbounded).
func (h *ReadyHub) MaxEntriesPerL1() int {
	return int(h.maxEntriesPerL1.Load())
}

// Budget returns the attached node-wide ReadyHubBudget, or nil if standalone.
func (h *ReadyHub) Budget() ReadyHubBudget {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.budget
}

// BudgetGranted returns the number of entry credits currently granted to this
// ReadyHub by its attached ReadyHubBudget (0 when standalone). Lock-free.
func (h *ReadyHub) BudgetGranted() int64 {
	return h.budgetGranted.Load()
}

type l1CountEntry struct {
	key   l1GroupKey
	count int
	idx   int
}

type l1CountMaxHeap []*l1CountEntry

func (h *l1CountMaxHeap) push(e *l1CountEntry) {
	e.idx = len(*h)
	*h = append(*h, e)
	h.up(e.idx)
}

func (h *l1CountMaxHeap) fix(e *l1CountEntry) {
	if e.idx < 0 || e.idx >= len(*h) {
		return
	}
	if !h.down(e.idx, len(*h)) {
		h.up(e.idx)
	}
}

func (h *l1CountMaxHeap) remove(e *l1CountEntry) {
	i := e.idx
	if i < 0 || i >= len(*h) {
		return
	}
	n := len(*h) - 1
	if i != n {
		(*h)[i] = (*h)[n]
		(*h)[i].idx = i
	}
	(*h)[n] = nil
	*h = (*h)[:n]
	e.idx = -1
	if i < n {
		if !h.down(i, n) {
			h.up(i)
		}
	}
}

func (h *l1CountMaxHeap) up(j int) {
	s := *h
	for {
		i := (j - 1) / 2
		if i == j || s[j].count <= s[i].count {
			break
		}
		s[i], s[j] = s[j], s[i]
		s[i].idx = i
		s[j].idx = j
		j = i
	}
}

func (h *l1CountMaxHeap) down(i0, n int) bool {
	s := *h
	i := i0
	for {
		j1 := 2*i + 1
		if j1 >= n || j1 < 0 {
			break
		}
		j := j1
		if j2 := j1 + 1; j2 < n && s[j2].count > s[j1].count {
			j = j2
		}
		if s[j].count <= s[i].count {
			break
		}
		s[i], s[j] = s[j], s[i]
		s[i].idx = i
		s[j].idx = j
		i = j
	}
	return i > i0
}

func (h *ReadyHub) incL1CountLocked(k1 l1GroupKey) {
	n := h.l1TotalCount[k1] + 1
	h.l1TotalCount[k1] = n
	if node := h.l1CountNodes[k1]; node != nil {
		node.count = n
		h.l1CountHeap.fix(node)
		return
	}
	node := &l1CountEntry{key: k1, count: n, idx: -1}
	h.l1CountNodes[k1] = node
	h.l1CountHeap.push(node)
}

func (h *ReadyHub) decL1CountLocked(k1 l1GroupKey) {
	n := h.l1TotalCount[k1] - 1
	if n <= 0 {
		delete(h.l1TotalCount, k1)
		if node := h.l1CountNodes[k1]; node != nil {
			h.l1CountHeap.remove(node)
			delete(h.l1CountNodes, k1)
		}
		return
	}
	h.l1TotalCount[k1] = n
	if node := h.l1CountNodes[k1]; node != nil {
		node.count = n
		h.l1CountHeap.fix(node)
	}
}

func (h *ReadyHub) syncBudgetActiveLocked() {
	eb, ok := h.budget.(*ElasticReadyHubBudget)
	if !ok || eb.totalEntries <= 0 {
		return
	}
	wantActive := h.budgetGranted.Load() > 0 || h.budgetNeedsFloor.Load() || h.budgetNeedsFair.Load()
	if wantActive {
		if h.budgetActive.CompareAndSwap(false, true) {
			eb.activeHubs.Add(1)
		}
	} else {
		if h.budgetActive.CompareAndSwap(true, false) {
			eb.activeHubs.Add(-1)
		}
	}
}

func (h *ReadyHub) clearBudgetActiveLocked() {
	if h.budgetActive.CompareAndSwap(true, false) {
		if eb, ok := h.budget.(*ElasticReadyHubBudget); ok {
			eb.activeHubs.Add(-1)
		}
	}
}

func (h *ReadyHub) markNeedsFloorLocked(eb *ElasticReadyHubBudget) {
	if eb == nil {
		return
	}
	if h.budgetNeedsFloor.CompareAndSwap(false, true) {
		eb.floorNeedCount.Add(1)
	}
	h.syncBudgetActiveLocked()
}

func (h *ReadyHub) clearNeedsFloorLocked() {
	if h.budgetNeedsFloor.CompareAndSwap(true, false) {
		if eb, ok := h.budget.(*ElasticReadyHubBudget); ok {
			eb.floorNeedCount.Add(-1)
		}
	}
	h.syncBudgetActiveLocked()
}

func (h *ReadyHub) clearNeedsFloorIfSatisfied(eb *ElasticReadyHubBudget, floor int64) {
	h.mu.Lock()
	if h.budget == eb && h.budgetGranted.Load() >= floor {
		h.clearNeedsFloorLocked()
	}
	h.mu.Unlock()
}

func (h *ReadyHub) markNeedsFairLocked(eb *ElasticReadyHubBudget) {
	if eb == nil {
		return
	}
	if h.budgetNeedsFair.CompareAndSwap(false, true) {
		eb.fairNeedCount.Add(1)
	}
	h.syncBudgetActiveLocked()
}

func (h *ReadyHub) clearNeedsFairLocked() {
	if h.budgetNeedsFair.CompareAndSwap(true, false) {
		if eb, ok := h.budget.(*ElasticReadyHubBudget); ok {
			eb.fairNeedCount.Add(-1)
		}
	}
	h.syncBudgetActiveLocked()
}

func (h *ReadyHub) clearNeedsFairIfSatisfied(eb *ElasticReadyHubBudget, fair int64) {
	h.mu.Lock()
	if h.budget == eb && h.budgetGranted.Load() >= fair {
		h.clearNeedsFairLocked()
	}
	h.mu.Unlock()
}

func (h *ReadyHub) clearNeedsFairIfSatisfiedOrHasHeadroom(eb *ElasticReadyHubBudget, fair int64) {
	h.mu.Lock()
	if h.budget == eb {
		granted := h.budgetGranted.Load()
		if granted >= fair || int64(len(h.ready)) < granted || (h.maxEntries.Load() > 0 && granted >= h.maxEntries.Load()) {
			h.clearNeedsFairLocked()
		}
	}
	h.mu.Unlock()
}

func (h *ReadyHub) releaseAllNodeL1Locked() {
	eb, ok := h.budget.(*ElasticReadyHubBudget)
	if !ok || eb.maxEntriesPerL1 <= 0 {
		return
	}
	for k1, cnt := range h.l1TotalCount {
		if cnt > 0 {
			eb.releaseL1(k1, int64(cnt))
		}
	}
}

func (h *ReadyHub) enableL1HeapsLocked() {
	if h.l1SelectableMax != nil {
		return
	}
	h.l1SelectableMax = make(map[l1GroupKey]*l1SelectableMaxHeap, len(h.l1Groups))
	h.l1DeferredMax = make(map[l1GroupKey]*l1DeferredMaxHeap)
	for _, e := range h.ready {
		k1 := effectiveL1Key(e.ptr.Scope)
		if e.isSelectable() {
			h.pushL1SelectableMaxLocked(k1, e)
		} else if _, isDef := h.deferred[e.ptr]; isDef {
			h.pushL1DeferredMaxLocked(k1, e)
		}
	}
}

func (h *ReadyHub) attachBudget(b ReadyHubBudget, initialGrant int64, credited *int64) bool {
	h.mu.Lock()
	if h.closed.Load() {
		h.mu.Unlock()
		return false
	}
	if h.budget == b {
		h.mu.Unlock()
		return true
	}
	var oldB ReadyHubBudget
	var oldDrained int64
	if h.budget != nil {
		h.clearNeedsFloorLocked()
		h.clearNeedsFairLocked()
		h.clearBudgetActiveLocked()
		h.releaseAllNodeL1Locked()
		oldB = h.budget
		oldDrained = h.budgetGranted.Swap(0)
		h.budget = nil
	}

	eb, isElastic := b.(*ElasticReadyHubBudget)
	total := b.TotalEntries()
	accept := int64(0)
	evictedAny := false

	// Configure caps and trim pre-existing entries BEFORE binding h.budget so
	// eviction does not prematurely release un-acquired node-wide L1 counts.
	if isElastic && eb.maxEntriesPerL1 > 0 {
		prevL1 := h.maxEntriesPerL1.Load()
		if prevL1 == 0 || prevL1 > eb.maxEntriesPerL1 {
			h.maxEntriesPerL1.Store(eb.maxEntriesPerL1)
		}
		if prevL1 == 0 {
			h.enableL1HeapsLocked()
		}
	}

	if total > 0 {
		curMax := h.maxEntries.Load()
		if curMax == 0 || curMax > total {
			h.maxEntries.Store(total)
			curMax = total
		}
		accept = initialGrant
		if accept < 0 {
			accept = 0
		}
		if curMax > 0 && accept > curMax {
			accept = curMax
		}
		for int64(len(h.ready)) > accept {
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

	// Acquire node-wide L1 counts for any surviving pre-existing entries,
	// evicting excess per-L1 entries on h if another shard already holds the L1 cap.
	if isElastic && eb.maxEntriesPerL1 > 0 && len(h.ready) > 0 {
		for k1, count := range h.l1TotalCount {
			acquired := 0
			for acquired < count {
				if eb.tryAcquireL1(k1) {
					acquired++
				} else {
					break
				}
			}
			for h.l1TotalCount[k1] > acquired {
				var victim *readyEntry
				if ld := h.l1DeferredMax[k1]; ld != nil && len(*ld) > 0 {
					victim = (*ld)[0]
				} else if ls := h.l1SelectableMax[k1]; ls != nil && len(*ls) > 0 {
					victim = (*ls)[0]
				}
				if victim == nil {
					break
				}
				h.evictCapVictimLocked(victim)
				evictedAny = true
			}
		}
	}

	h.budget = b
	if total > 0 {
		h.budgetGranted.Store(accept)
		if isElastic && accept > 0 {
			eb.inFlightReclaim.Add(-accept)
		}
		if credited != nil {
			*credited = accept
		}
		h.syncBudgetActiveLocked()
	} else {
		h.budgetGranted.Store(0)
	}
	if evictedAny {
		h.externalGen.Add(1)
		if !h.closed.Load() && !h.resyncing.Load() {
			h.wakeOneLocked()
		}
		for rotCap := h.rotationQueueCap(); h.rotLen > rotCap && h.rotTail != nil; {
			h.removeFromRotationQueueLocked(h.rotTail)
		}
	}
	if oldB != nil {
		defer func() {
			if oldDrained > 0 {
				oldB.ReturnCredits(oldDrained)
			}
			oldB.Unregister(h)
		}()
	}
	h.unlockAndNotify()
	return true
}

func (h *ReadyHub) detachBudget(b ReadyHubBudget) int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.budget != b {
		return 0
	}
	h.clearNeedsFloorLocked()
	h.clearNeedsFairLocked()
	h.clearBudgetActiveLocked()
	h.releaseAllNodeL1Locked()
	h.clearAllRemovedAuthSeqLocked()
	drained := h.budgetGranted.Swap(0)
	h.budget = nil
	return drained
}

func (h *ReadyHub) grantBudgetCredits(eb *ElasticReadyHubBudget, n int64, credited *int64) int64 {
	if n <= 0 {
		return 0
	}
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() || h.budget != eb {
		return 0
	}
	cur := h.budgetGranted.Load()
	accept := n
	if maxG := h.maxEntries.Load(); maxG > 0 {
		if cur >= maxG {
			h.clearNeedsFloorLocked()
			h.clearNeedsFairLocked()
			return 0
		}
		if cur+accept > maxG {
			accept = maxG - cur
		}
	}
	if accept <= 0 {
		return 0
	}
	newGranted := h.budgetGranted.Add(accept)
	eb.inFlightReclaim.Add(-accept)
	if credited != nil {
		*credited = accept
	}
	floor := eb.EffectiveFloor()
	fair := eb.FairShare()
	maxG := h.maxEntries.Load()
	if newGranted >= floor || (maxG > 0 && newGranted >= maxG) {
		h.clearNeedsFloorLocked()
	}
	if newGranted >= fair || (maxG > 0 && newGranted >= maxG) {
		h.clearNeedsFairLocked()
	}
	h.syncBudgetActiveLocked()
	if h.overflowed.Load() && !h.resyncing.Load() {
		h.externalGen.Add(1)
		h.wakeOneLocked()
	}
	return accept
}

func latestChildOf[C tierChild](g *tierGroup[C]) (C, bool) {
	if g.tree != nil {
		return g.tree.max()
	}
	if len(g.small) > 0 {
		return g.small[len(g.small)-1], true
	}
	if g.hasSolo {
		return g.solo, true
	}
	var zero C
	return zero, false
}

func latestEntryForL1Group(l1g *l1ReadyGroup) *readyEntry {
	if l1g == nil {
		return nil
	}
	l2g, ok := latestChildOf(&l1g.tierGroup)
	if !ok || l2g == nil {
		return nil
	}
	l3g, ok := latestChildOf(&l2g.tierGroup)
	if !ok || l3g == nil {
		return nil
	}
	l4g, ok := latestChildOf(&l3g.tierGroup)
	if !ok || l4g == nil {
		return nil
	}
	return l4g.latestEntry()
}

func (h *ReadyHub) pickReclaimVictimLocked() *readyEntry {
	// Fast path for single-tenant hubs: O(1) global deferred-before-selectable.
	if len(h.l1CountHeap) <= 1 {
		if len(h.deferredMaxHeap) > 0 {
			return h.deferredMaxHeap[0]
		}
		if len(h.selectableMaxHeap) > 0 {
			return h.selectableMaxHeap[0]
		}
		return nil
	}

	// Multi-tenant O(1) peek of the heaviest local L1 tenant via l1CountHeap[0].
	heavyK1 := h.l1CountHeap[0].key
	if h.l1CapEnabledLocked() {
		if ld := h.l1DeferredMax[heavyK1]; ld != nil && len(*ld) > 0 {
			return (*ld)[0]
		}
		if ls := h.l1SelectableMax[heavyK1]; ls != nil && len(*ls) > 0 {
			return (*ls)[0]
		}
		if len(h.deferredMaxHeap) > 0 {
			return h.deferredMaxHeap[0]
		}
		if len(h.selectableMaxHeap) > 0 {
			return h.selectableMaxHeap[0]
		}
		return nil
	}

	// Without per-L1 heaps: preserve deferred-before-claimable in O(1), then
	// target the heaviest L1 tenant's latest selectable entry in O(log N).
	if len(h.deferredMaxHeap) > 0 {
		return h.deferredMaxHeap[0]
	}
	if e := latestEntryForL1Group(h.l1Groups[heavyK1]); e != nil {
		return e
	}
	if len(h.selectableMaxHeap) > 0 {
		return h.selectableMaxHeap[0]
	}
	return nil
}

func (h *ReadyHub) reclaimExcessEntries(eb *ElasticReadyHubBudget, need, floor, maxEvict int64, reclaimedOut *int64) int64 {
	if need <= 0 {
		return 0
	}
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() || h.budget != eb {
		return 0
	}
	granted := h.budgetGranted.Load()
	excess := granted - floor
	if excess <= 0 {
		return 0
	}
	target := min(need, excess)

	// Reclaim unused local slack first before evicting any resident entry.
	used := int64(len(h.ready))
	slack := max(int64(0), granted-used)
	reclaimed := min(target, slack)

	remain := target - reclaimed
	if maxEvict > 0 && remain > maxEvict {
		remain = maxEvict
	}
	var evicted int64
	for evicted < remain && len(h.ready) > 0 {
		victim := h.pickReclaimVictimLocked()
		if victim == nil {
			break
		}
		h.evictCapVictimLocked(victim)
		evicted++
	}
	reclaimed += evicted
	if reclaimed <= 0 {
		return 0
	}
	h.budgetGranted.Add(-reclaimed)
	h.syncBudgetActiveLocked()
	eb.inFlightReclaim.Add(reclaimed)
	if reclaimedOut != nil {
		*reclaimedOut += reclaimed
	}
	if evicted > 0 {
		h.externalGen.Add(1)
		if !h.closed.Load() && !h.resyncing.Load() {
			h.wakeOneLocked()
		}
		for rotCap := h.rotationQueueCap(); h.rotLen > rotCap && h.rotTail != nil; {
			h.removeFromRotationQueueLocked(h.rotTail)
		}
	}
	return reclaimed
}

func (h *ReadyHub) maybeReturnBudgetCreditsLocked() {
	if h.budget == nil || h.budget.TotalEntries() <= 0 {
		return
	}
	granted := h.budgetGranted.Load()
	maxG := h.maxEntries.Load()
	used := int64(len(h.ready))
	if maxG > 0 && granted >= maxG {
		h.clearNeedsFloorLocked()
		h.clearNeedsFairLocked()
	}
	if used == 0 && !h.overflowed.Load() {
		h.clearNeedsFloorLocked()
		h.clearNeedsFairLocked()
	}
	if granted <= 0 {
		return
	}
	slack := granted - used
	if slack <= 0 {
		return
	}
	chunk := h.budget.ChunkSize()
	if chunk <= 0 {
		chunk = DefaultReadyHubBudgetChunk
	}

	var ret int64
	if used == 0 && !h.overflowed.Load() {
		// Return all credits once a non-overflowed hub drains completely so
		// idle shards never hoard node capacity.
		ret = granted
	} else if slack >= 2*chunk {
		// Retain one chunk of headroom above used to prevent boundary thrashing.
		ret = slack - chunk
	}
	if maxG > 0 && granted-ret > maxG {
		ret = min(slack, granted-maxG)
	}
	if ret > 0 {
		h.budgetGranted.Add(-ret)
		h.syncBudgetActiveLocked()
		h.budget.ReturnCredits(ret)
	}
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
				} else {
					victim = h.latestSelectableForRawL4Locked(l4)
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
	for rotCap := h.rotationQueueCap(); h.rotLen > rotCap && h.rotTail != nil; {
		h.removeFromRotationQueueLocked(h.rotTail)
	}
	if maxEntries > 0 && h.budgetGranted.Load() >= int64(maxEntries) {
		h.clearNeedsFloorLocked()
		h.clearNeedsFairLocked()
	}
	if evictedAny || (maxEntries > 0 && h.budgetGranted.Load() > int64(maxEntries)) {
		h.maybeReturnBudgetCreditsLocked()
	}
}

// SetL1Limit dynamically updates the optional per-L1 entry cap (0 = unbounded)
// and evicts excess entries per L1 immediately while favoring claimable entries
// over deferred entries.
//
// In multi-tenant deployments using dynamic per-shard memory rebalancing (such
// as cluster nodes calling SetLimits on shard mount/unmount), callers SHOULD
// also call SetL1Limit with a proportional per-shard L1 budget (derived from
// DefaultReadyHubMaxEntriesPerL1) so per-tenant admission isolation scales with
// MaxEntries.
func (h *ReadyHub) SetL1Limit(maxEntriesPerL1 int) {
	if maxEntriesPerL1 < 0 {
		maxEntriesPerL1 = 0
	}
	h.mu.Lock()
	defer h.unlockAndNotify()
	if eb, ok := h.budget.(*ElasticReadyHubBudget); ok && eb.maxEntriesPerL1 > 0 {
		if maxEntriesPerL1 == 0 || int64(maxEntriesPerL1) > eb.maxEntriesPerL1 {
			maxEntriesPerL1 = int(eb.maxEntriesPerL1)
		}
	}
	prev := int(h.maxEntriesPerL1.Swap(int64(maxEntriesPerL1)))
	if maxEntriesPerL1 == 0 {
		if prev > 0 {
			for _, e := range h.ready {
				e.l1SelMaxIdx = -1
				e.l1DefMaxIdx = -1
			}
			h.l1SelectableMax = nil
			h.l1DeferredMax = nil
		}
		return
	}
	if prev == 0 {
		h.l1SelectableMax = make(map[l1GroupKey]*l1SelectableMaxHeap, len(h.l1Groups))
		h.l1DeferredMax = make(map[l1GroupKey]*l1DeferredMaxHeap)
		for _, e := range h.ready {
			k1 := effectiveL1Key(e.ptr.Scope)
			if e.isSelectable() {
				h.pushL1SelectableMaxLocked(k1, e)
			} else if _, isDef := h.deferred[e.ptr]; isDef {
				h.pushL1DeferredMaxLocked(k1, e)
			}
		}
	}
	evictedAny := false
	for k1, count := range h.l1TotalCount {
		for count > maxEntriesPerL1 {
			var victim *readyEntry
			if ld := h.l1DeferredMax[k1]; ld != nil && len(*ld) > 0 {
				victim = (*ld)[0]
			} else if ls := h.l1SelectableMax[k1]; ls != nil && len(*ls) > 0 {
				victim = (*ls)[0]
			}
			if victim == nil {
				break
			}
			h.evictCapVictimLocked(victim)
			evictedAny = true
			count = h.l1TotalCount[k1]
		}
	}
	if evictedAny {
		h.externalGen.Add(1)
		if !h.closed.Load() && !h.resyncing.Load() {
			h.wakeOneLocked()
		}
		h.maybeReturnBudgetCreditsLocked()
	}
}

// SetAllLimits atomically updates the global, per-L4 scope, and per-L1 tenant
// entry caps (0 = unbounded) under a single lock acquisition and evicts excess
// entries in strict tenant-fairness order: per-L4 scope -> per-L1 tenant ->
// global cap. Trimming per-scope and per-L1 before the global cap ensures
// dynamic tightening (e.g., on cluster shard mount) trims whale tenants rather
// than evicting smaller tenants first.
func (h *ReadyHub) SetAllLimits(maxEntries, maxEntriesPerScope, maxEntriesPerL1 int) {
	if maxEntries < 0 {
		maxEntries = 0
	}
	if maxEntriesPerScope < 0 {
		maxEntriesPerScope = 0
	}
	if maxEntriesPerL1 < 0 {
		maxEntriesPerL1 = 0
	}
	h.mu.Lock()
	defer h.unlockAndNotify()
	if eb, ok := h.budget.(*ElasticReadyHubBudget); ok && eb.maxEntriesPerL1 > 0 {
		if maxEntriesPerL1 == 0 || int64(maxEntriesPerL1) > eb.maxEntriesPerL1 {
			maxEntriesPerL1 = int(eb.maxEntriesPerL1)
		}
	}
	h.maxEntries.Store(int64(maxEntries))
	h.maxEntriesPerScope.Store(int64(maxEntriesPerScope))
	prevL1 := int(h.maxEntriesPerL1.Swap(int64(maxEntriesPerL1)))
	if maxEntriesPerL1 == 0 && prevL1 > 0 {
		for _, e := range h.ready {
			e.l1SelMaxIdx = -1
			e.l1DefMaxIdx = -1
		}
		h.l1SelectableMax = nil
		h.l1DeferredMax = nil
	} else if maxEntriesPerL1 > 0 && prevL1 == 0 {
		h.l1SelectableMax = make(map[l1GroupKey]*l1SelectableMaxHeap, len(h.l1Groups))
		h.l1DeferredMax = make(map[l1GroupKey]*l1DeferredMaxHeap)
		for _, e := range h.ready {
			k1 := effectiveL1Key(e.ptr.Scope)
			if e.isSelectable() {
				h.pushL1SelectableMaxLocked(k1, e)
			} else if _, isDef := h.deferred[e.ptr]; isDef {
				h.pushL1DeferredMaxLocked(k1, e)
			}
		}
	}

	evictedAny := false
	// 1. Per-L4 scope cap first.
	if maxEntriesPerScope > 0 {
		for l4, count := range h.scopeTotalCount {
			for count > maxEntriesPerScope {
				var victim *readyEntry
				if sd := h.scopeDeferredMax[l4]; sd != nil && len(*sd) > 0 {
					victim = (*sd)[0]
				} else {
					victim = h.latestSelectableForRawL4Locked(l4)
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
	// 2. Per-L1 tenant cap second (before global cap so whales are trimmed first).
	if maxEntriesPerL1 > 0 {
		for k1, count := range h.l1TotalCount {
			for count > maxEntriesPerL1 {
				var victim *readyEntry
				if ld := h.l1DeferredMax[k1]; ld != nil && len(*ld) > 0 {
					victim = (*ld)[0]
				} else if ls := h.l1SelectableMax[k1]; ls != nil && len(*ls) > 0 {
					victim = (*ls)[0]
				}
				if victim == nil {
					break
				}
				h.evictCapVictimLocked(victim)
				evictedAny = true
				count = h.l1TotalCount[k1]
			}
		}
	}
	// 3. Global hub cap last.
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
	for rotCap := h.rotationQueueCap(); h.rotLen > rotCap && h.rotTail != nil; {
		h.removeFromRotationQueueLocked(h.rotTail)
	}
	if maxEntries > 0 && h.budgetGranted.Load() >= int64(maxEntries) {
		h.clearNeedsFloorLocked()
		h.clearNeedsFairLocked()
	}
	if evictedAny || (maxEntries > 0 && h.budgetGranted.Load() > int64(maxEntries)) {
		h.maybeReturnBudgetCreditsLocked()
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
		h.syncGen++
		h.cursorGen++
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

func (h *ReadyHub) rotationQueueCap() int {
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
// the rotation dispatch queue under the current MaxEntries limit. Lock-free.
func (h *ReadyHub) RotationQueueCap() int {
	return h.rotationQueueCap()
}

// NeedsRotateProbe reports whether the rotation dispatch queue has spare
// capacity for additional rotating overflow-probe candidates. Lock-free.
func (h *ReadyHub) NeedsRotateProbe() bool {
	return h.rotLenAtomic.Load() < int32(h.RotationQueueCap())
}

// TryBeginInlineRotateProbe acquires single-flight ownership for an inline
// rotating overflow probe (used when ClaimWorkDeps.TriggerRotateProbe is nil).
// Callers receiving true MUST call EndInlineRotateProbe (typically via defer).
func (h *ReadyHub) TryBeginInlineRotateProbe() bool {
	return h.rotProbeInFlight.CompareAndSwap(false, true)
}

// EndInlineRotateProbe releases single-flight ownership acquired via
// TryBeginInlineRotateProbe.
func (h *ReadyHub) EndInlineRotateProbe() {
	h.rotProbeInFlight.Store(false)
}

// IsClosed reports whether Close has been called on this ReadyHub. Lock-free.
func (h *ReadyHub) IsClosed() bool {
	return h.closed.Load()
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

// SyncGen returns a monotonically increasing counter bumped on every
// SyncReadyBounded, SetResyncing(true), and Close transition so in-flight
// overflow probes can discard stale seeds and cursor commits across fence /
// unfence / resync boundaries.
func (h *ReadyHub) SyncGen() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.syncGen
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
	if e == nil || e.inRotationQueue || !e.isSelectable() {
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
	h.rotLenAtomic.Store(int32(h.rotLen))
}

func (h *ReadyHub) insertRotationAfterLocked(prev, e *readyEntry) {
	if e == nil || e.inRotationQueue || !e.isSelectable() {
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
	h.rotLenAtomic.Store(int32(h.rotLen))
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
	h.rotLenAtomic.Store(int32(h.rotLen))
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
	h.rotLenAtomic.Store(0)
}

func (h *ReadyHub) l1CapEnabledLocked() bool {
	return h.maxEntriesPerL1.Load() > 0
}

func (h *ReadyHub) pushL1SelectableMaxLocked(k1 l1GroupKey, e *readyEntry) {
	ls := h.l1SelectableMax[k1]
	if ls == nil {
		ls = &l1SelectableMaxHeap{}
		h.l1SelectableMax[k1] = ls
	}
	if e.l1SelMaxIdx >= 0 {
		ls.fix(e)
	} else {
		ls.push(e)
	}
}

func (h *ReadyHub) removeL1SelectableMaxLocked(k1 l1GroupKey, e *readyEntry) {
	if e.l1SelMaxIdx < 0 {
		return
	}
	if ls := h.l1SelectableMax[k1]; ls != nil {
		ls.remove(e)
		if len(*ls) == 0 {
			delete(h.l1SelectableMax, k1)
		}
	} else {
		e.l1SelMaxIdx = -1
	}
}

func (h *ReadyHub) pushL1DeferredMaxLocked(k1 l1GroupKey, e *readyEntry) {
	ld := h.l1DeferredMax[k1]
	if ld == nil {
		ld = &l1DeferredMaxHeap{}
		h.l1DeferredMax[k1] = ld
	}
	if e.l1DefMaxIdx >= 0 {
		ld.fix(e)
	} else {
		ld.push(e)
	}
}

func (h *ReadyHub) removeL1DeferredMaxLocked(k1 l1GroupKey, e *readyEntry) {
	if e.l1DefMaxIdx < 0 {
		return
	}
	if ld := h.l1DeferredMax[k1]; ld != nil {
		ld.remove(e)
		if len(*ld) == 0 {
			delete(h.l1DeferredMax, k1)
		}
	} else {
		e.l1DefMaxIdx = -1
	}
}

func (h *ReadyHub) registerByScopeLocked(level uint8, id [16]byte, c scopeNode) {
	if id == zeroScopeID {
		return
	}
	sk := readyHubScopeKey{level: level, id: id}
	list := h.byScope[sk]
	list.add(c)
	h.byScope[sk] = list
}

func (h *ReadyHub) unregisterByScopeLocked(level uint8, id [16]byte, c scopeNode) {
	if id == zeroScopeID {
		return
	}
	sk := readyHubScopeKey{level: level, id: id}
	list, ok := h.byScope[sk]
	if !ok {
		return
	}
	if list.remove(c) {
		delete(h.byScope, sk)
	} else {
		h.byScope[sk] = list
	}
}

func (h *ReadyHub) registerRawL4Locked(l4 [16]byte, g *l4ReadyGroup) {
	list := h.rawL4Groups[l4]
	list.add(g)
	h.rawL4Groups[l4] = list
}

func (h *ReadyHub) unregisterRawL4Locked(l4 [16]byte, g *l4ReadyGroup) {
	list, ok := h.rawL4Groups[l4]
	if !ok {
		return
	}
	if list.remove(g) {
		delete(h.rawL4Groups, l4)
	} else {
		h.rawL4Groups[l4] = list
	}
}

func (h *ReadyHub) latestSelectableForRawL4Locked(l4 [16]byte) *readyEntry {
	list, ok := h.rawL4Groups[l4]
	if !ok {
		return nil
	}
	var best *readyEntry
	list.forEach(func(g *l4ReadyGroup) bool {
		e := g.latestEntry()
		if e != nil && (best == nil || l1SelectableMaxLess(e, best)) {
			best = e
		}
		return true
	})
	return best
}

func (h *ReadyHub) scopeWeightLocked(level uint8, scope queue.ScopePath, fallbackEntry *readyEntry) uint16 {
	if h.resolveScopePriority != nil {
		p := h.resolveScopePriority(level, scope)
		if p == 0 {
			return 1
		}
		return p
	}
	if h.resolvePriority != nil {
		var masked queue.ScopePath
		switch level {
		case queue.ScopeLevelL1:
			masked = queue.ScopePath{L1: scope.L1}
		case queue.ScopeLevelL2:
			masked = queue.ScopePath{L2: scope.L2}
		case queue.ScopeLevelL3:
			masked = queue.ScopePath{L3: scope.L3}
		case queue.ScopeLevelL4:
			masked = queue.ScopePath{L4: scope.L4}
		default:
			return queue.DefaultScopePriority
		}
		// Use a non-zero sentinel bucket identity so ScopeLevelPointer overrides
		// on zero-BucketID pointers never collide with level-local scope lookups.
		p := h.resolvePriority(queue.PointerKey{
			Scope:     masked,
			BucketVer: math.MaxUint32,
			BucketID:  math.MaxUint64,
			KeyHash:   math.MaxUint64,
		})
		if p == 0 {
			return 1
		}
		return p
	}
	return h.entryWeightLocked(fallbackEntry)
}

func (h *ReadyHub) l4UnitWeightLocked(g *l4ReadyGroup) uint16 {
	earliest := g.earliestEntry()
	return h.scopeWeightLocked(queue.ScopeLevelL4, earliest.ptr.Scope, earliest)
}

func (h *ReadyHub) l3UnitWeightLocked(g *l3ReadyGroup) uint16 {
	earliest := g.earliestEntry()
	return h.scopeWeightLocked(queue.ScopeLevelL3, earliest.ptr.Scope, earliest)
}

func (h *ReadyHub) l2UnitWeightLocked(g *l2ReadyGroup) uint16 {
	earliest := g.earliestEntry()
	return h.scopeWeightLocked(queue.ScopeLevelL2, earliest.ptr.Scope, earliest)
}

func (h *ReadyHub) l1UnitWeightLocked(g *l1ReadyGroup) uint16 {
	earliest := g.earliestEntry()
	level := queue.ScopeLevelL1
	if g.synthetic {
		level = queue.ScopeLevelL4
	}
	return h.scopeWeightLocked(level, earliest.ptr.Scope, earliest)
}

func (h *ReadyHub) computeGroupWeightLocked(g *l4ReadyGroup) uint64 {
	w := h.l4UnitWeightLocked(g)
	return uint64(w) * uint64(min(g.len(), h.scopeCap))
}

func (h *ReadyHub) computeL3WeightLocked(g *l3ReadyGroup) uint64 {
	w := h.l3UnitWeightLocked(g)
	return uint64(w) * uint64(min(g.len(), h.l3Cap))
}

func (h *ReadyHub) computeL2WeightLocked(g *l2ReadyGroup) uint64 {
	w := h.l2UnitWeightLocked(g)
	return uint64(w) * uint64(min(g.len(), h.l2Cap))
}

func (h *ReadyHub) computeL1WeightLocked(g *l1ReadyGroup) uint64 {
	w := h.l1UnitWeightLocked(g)
	return uint64(w) * uint64(min(g.len(), h.l1Cap))
}

func (h *ReadyHub) reconcileL1Locked(l1g *l1ReadyGroup) {
	earliest := l1g.earliestEntry()
	newMin := earliest.minAtMS
	newEW := h.l1UnitWeightLocked(l1g)
	newWeight := uint64(newEW) * uint64(min(l1g.len(), h.l1Cap))
	l1g.earliestWeight = newEW
	if newMin == l1g.minAtMS {
		if newWeight != l1g.treeWeight {
			h.l1Tree.updateWeight(l1g.tierKey(), newWeight)
			l1g.treeWeight = newWeight
		}
		return
	}
	oldKey := l1g.tierKey()
	h.l1Tree.delete(oldKey)
	l1g.minAtMS = newMin
	l1g.treeWeight = newWeight
	h.l1Tree.insert(l1g.tierKey(), l1g, newWeight)
}

func (h *ReadyHub) reconcileL2Locked(l2g *l2ReadyGroup) {
	earliest := l2g.earliestEntry()
	newMin := earliest.minAtMS
	newEW := h.l2UnitWeightLocked(l2g)
	newWeight := uint64(newEW) * uint64(min(l2g.len(), h.l2Cap))
	if newMin == l2g.minAtMS && newWeight == l2g.treeWeight && newEW == l2g.earliestWeight {
		return
	}
	l2g.earliestWeight = newEW
	if newMin != l2g.minAtMS || newWeight != l2g.treeWeight {
		oldKey := l2g.tierKey()
		l2g.minAtMS = newMin
		l2g.treeWeight = newWeight
		l2g.parent.reconcileChild(oldKey, l2g)
	}
	h.reconcileL1Locked(l2g.parent)
}

func (h *ReadyHub) reconcileL3Locked(l3g *l3ReadyGroup) {
	earliest := l3g.earliestEntry()
	newMin := earliest.minAtMS
	newEW := h.l3UnitWeightLocked(l3g)
	newWeight := uint64(newEW) * uint64(min(l3g.len(), h.l3Cap))
	if newMin == l3g.minAtMS && newWeight == l3g.treeWeight && newEW == l3g.earliestWeight {
		return
	}
	l3g.earliestWeight = newEW
	if newMin != l3g.minAtMS || newWeight != l3g.treeWeight {
		oldKey := l3g.tierKey()
		l3g.minAtMS = newMin
		l3g.treeWeight = newWeight
		l3g.parent.reconcileChild(oldKey, l3g)
	}
	h.reconcileL2Locked(l3g.parent)
}

func (h *ReadyHub) reconcileGroupAfterMutationLocked(g *l4ReadyGroup) {
	earliest := g.earliestEntry()
	newMin := earliest.minAtMS
	newEW := h.l4UnitWeightLocked(g)
	newWeight := uint64(newEW) * uint64(min(g.len(), h.scopeCap))
	if newMin == g.minAtMS && newWeight == g.treeWeight && newEW == g.earliestWeight {
		return
	}
	g.earliestWeight = newEW
	if newMin != g.minAtMS || newWeight != g.treeWeight {
		oldKey := g.tierKey()
		g.minAtMS = newMin
		g.treeWeight = newWeight
		g.parent.reconcileChild(oldKey, g)
	}
	h.reconcileL3Locked(g.parent)
}

func (h *ReadyHub) refreshGroupWeightsLocked(g *l4ReadyGroup) {
	if g.ptrs != nil {
		g.ptrs.refreshWeights(func(e *readyEntry) uint64 {
			w := h.entryWeightLocked(e)
			e.treeWeight = w
			return uint64(w)
		})
	} else {
		for _, e := range g.small {
			e.treeWeight = h.entryWeightLocked(e)
		}
	}
	g.earliestWeight = h.l4UnitWeightLocked(g)
	g.treeWeight = uint64(g.earliestWeight) * uint64(min(g.len(), h.scopeCap))
}

func (h *ReadyHub) refreshL3SubtreeWeightsLocked(l3g *l3ReadyGroup) {
	l3g.forEachChild(func(l4g *l4ReadyGroup) bool {
		h.refreshGroupWeightsLocked(l4g)
		return true
	})
	l3g.refreshChildWeights()
	l3g.earliestWeight = h.l3UnitWeightLocked(l3g)
	l3g.treeWeight = uint64(l3g.earliestWeight) * uint64(min(l3g.len(), h.l3Cap))
}

func (h *ReadyHub) refreshL2SubtreeWeightsLocked(l2g *l2ReadyGroup) {
	l2g.forEachChild(func(l3g *l3ReadyGroup) bool {
		h.refreshL3SubtreeWeightsLocked(l3g)
		return true
	})
	l2g.refreshChildWeights()
	l2g.earliestWeight = h.l2UnitWeightLocked(l2g)
	l2g.treeWeight = uint64(l2g.earliestWeight) * uint64(min(l2g.len(), h.l2Cap))
}

func (h *ReadyHub) refreshL1SubtreeWeightsLocked(l1g *l1ReadyGroup) {
	l1g.forEachChild(func(l2g *l2ReadyGroup) bool {
		h.refreshL2SubtreeWeightsLocked(l2g)
		return true
	})
	l1g.refreshChildWeights()
	l1g.earliestWeight = h.l1UnitWeightLocked(l1g)
	l1g.treeWeight = uint64(l1g.earliestWeight) * uint64(min(l1g.len(), h.l1Cap))
}

func (h *ReadyHub) hasDueWorkLocked(cutoffMS int64) bool {
	minL1, ok := h.l1Tree.min()
	return ok && minL1.minAtMS <= cutoffMS
}

func (h *ReadyHub) refreshAllDueWeightsLocked() {
	for _, l1g := range h.l1Groups {
		h.refreshL1SubtreeWeightsLocked(l1g)
	}
	h.l1Tree.refreshWeights(func(l1g *l1ReadyGroup) uint64 {
		return l1g.treeWeight
	})
}

func (h *ReadyHub) ensureL3ParentLocked(k1 l1GroupKey, k2 l2GroupKey, k3 l3GroupKey, initialMinAt int64, initWeight uint64) (*l3ReadyGroup, bool) {
	if l3g, ok := h.l3Groups[k3]; ok {
		return l3g, false
	}
	l2g, l2Created := h.ensureL2ParentLocked(k1, k2, initialMinAt, initWeight)
	hi, lo := scopeIDHiLo(k3.l3)
	l3g := &l3ReadyGroup{
		tierGroup: tierGroup[*l4ReadyGroup]{
			level:      queue.ScopeLevelL3,
			id:         k3.l3,
			hi:         hi,
			lo:         lo,
			minAtMS:    initialMinAt,
			treeWeight: initWeight,
		},
		key:    k3,
		parent: l2g,
	}
	h.l3Groups[k3] = l3g
	h.registerByScopeLocked(queue.ScopeLevelL3, k3.l3, l3g)
	return l3g, l2Created
}

func (h *ReadyHub) ensureL2ParentLocked(k1 l1GroupKey, k2 l2GroupKey, initialMinAt int64, initWeight uint64) (*l2ReadyGroup, bool) {
	if l2g, ok := h.l2Groups[k2]; ok {
		return l2g, false
	}
	l1g, l1Created := h.ensureL1ParentLocked(k1, initialMinAt, initWeight)
	hi, lo := scopeIDHiLo(k2.l2)
	l2g := &l2ReadyGroup{
		tierGroup: tierGroup[*l3ReadyGroup]{
			level:      queue.ScopeLevelL2,
			id:         k2.l2,
			hi:         hi,
			lo:         lo,
			minAtMS:    initialMinAt,
			treeWeight: initWeight,
		},
		key:    k2,
		parent: l1g,
	}
	h.l2Groups[k2] = l2g
	h.registerByScopeLocked(queue.ScopeLevelL2, k2.l2, l2g)
	return l2g, l1Created
}

func (h *ReadyHub) ensureL1ParentLocked(k1 l1GroupKey, initialMinAt int64, initWeight uint64) (*l1ReadyGroup, bool) {
	if l1g, ok := h.l1Groups[k1]; ok {
		return l1g, false
	}
	h.nextGroupID++
	hi, _ := scopeIDHiLo(k1.id)
	l1g := &l1ReadyGroup{
		tierGroup: tierGroup[*l2ReadyGroup]{
			level:      queue.ScopeLevelL1,
			id:         k1.id,
			synthetic:  k1.synthetic,
			hi:         hi,
			lo:         h.nextGroupID,
			minAtMS:    initialMinAt,
			treeWeight: initWeight,
		},
		key: k1,
	}
	h.l1Groups[k1] = l1g
	if !k1.synthetic {
		h.registerByScopeLocked(queue.ScopeLevelL1, k1.id, l1g)
	}
	return l1g, true
}

func (h *ReadyHub) pushSelectableLocked(e *readyEntry) {
	if e.isSelectable() {
		h.fixSelectableLocked(e)
		return
	}
	k1, k2, k3, k4 := scopePathKeys(e.ptr.Scope)
	l4 := e.ptr.Scope.L4
	g, ok := h.l4Groups[k4]
	if !ok {
		l4Hi, l4Lo := scopeIDHiLo(l4)
		g = &l4ReadyGroup{
			key:     k4,
			l4:      l4,
			l4Hi:    l4Hi,
			l4Lo:    l4Lo,
			minAtMS: e.minAtMS,
		}
		g.addEntry(e, h.entryWeightLocked)
		heap.Push(&h.selectableMaxHeap, e)
		if h.l1CapEnabledLocked() {
			h.pushL1SelectableMaxLocked(k1, e)
		}
		h.selectableCount++
		g.earliestWeight = h.l4UnitWeightLocked(g)
		g.treeWeight = h.computeGroupWeightLocked(g)

		l3Existed := h.l3Groups[k3] != nil
		l2Existed := h.l2Groups[k2] != nil
		l1Existed := h.l1Groups[k1] != nil
		initW := uint64(g.earliestWeight)
		l3g, _ := h.ensureL3ParentLocked(k1, k2, k3, e.minAtMS, initW)
		g.parent = l3g
		h.l4Groups[k4] = g
		h.registerRawL4Locked(l4, g)
		h.registerByScopeLocked(queue.ScopeLevelL4, l4, g)

		l3g.addChild(g)
		if !l3Existed {
			l3g.minAtMS = e.minAtMS
			l3g.earliestWeight = h.l3UnitWeightLocked(l3g)
			l3g.treeWeight = h.computeL3WeightLocked(l3g)
			l2g := l3g.parent
			l2g.addChild(l3g)
			if !l2Existed {
				l2g.minAtMS = e.minAtMS
				l2g.earliestWeight = h.l2UnitWeightLocked(l2g)
				l2g.treeWeight = h.computeL2WeightLocked(l2g)
				l1g := l2g.parent
				l1g.addChild(l2g)
				if !l1Existed {
					l1g.minAtMS = e.minAtMS
					l1g.earliestWeight = h.l1UnitWeightLocked(l1g)
					l1g.treeWeight = h.computeL1WeightLocked(l1g)
					h.l1Tree.insert(l1g.tierKey(), l1g, l1g.treeWeight)
				} else {
					h.reconcileL1Locked(l1g)
				}
			} else {
				h.reconcileL2Locked(l2g)
			}
		} else {
			h.reconcileL3Locked(l3g)
		}
		return
	}
	g.addEntry(e, h.entryWeightLocked)
	heap.Push(&h.selectableMaxHeap, e)
	if h.l1CapEnabledLocked() {
		h.pushL1SelectableMaxLocked(k1, e)
	}
	h.selectableCount++
	h.reconcileGroupAfterMutationLocked(g)
}

func (h *ReadyHub) fixSelectableLocked(e *readyEntry) {
	if !e.isSelectable() {
		return
	}
	k1, _, _, k4 := scopePathKeys(e.ptr.Scope)
	g := h.l4Groups[k4]
	if g == nil {
		return
	}
	g.updateEntry(e, h.entryWeightLocked)
	if e.maxHeapIdx >= 0 {
		heap.Fix(&h.selectableMaxHeap, e.maxHeapIdx)
	}
	if h.l1CapEnabledLocked() && e.l1SelMaxIdx >= 0 {
		h.pushL1SelectableMaxLocked(k1, e)
	}
	h.reconcileGroupAfterMutationLocked(g)
}

func (h *ReadyHub) removeSelectableLocked(e *readyEntry) {
	h.removeFromRotationQueueLocked(e)
	if !e.isSelectable() {
		return
	}
	k1, _, _, k4 := scopePathKeys(e.ptr.Scope)
	g := h.l4Groups[k4]
	if g == nil {
		e.selectable = false
		e.treeWeight = 0
		if e.maxHeapIdx >= 0 {
			heap.Remove(&h.selectableMaxHeap, e.maxHeapIdx)
		}
		h.removeL1SelectableMaxLocked(k1, e)
		return
	}
	g.removeEntry(e)
	if e.maxHeapIdx >= 0 {
		heap.Remove(&h.selectableMaxHeap, e.maxHeapIdx)
	}
	h.removeL1SelectableMaxLocked(k1, e)
	h.selectableCount--
	if g.len() > 0 {
		h.reconcileGroupAfterMutationLocked(g)
		return
	}
	l3g := g.parent
	l3g.removeChild(g.tierKey(), g)
	delete(h.l4Groups, k4)
	h.unregisterRawL4Locked(g.l4, g)
	h.unregisterByScopeLocked(queue.ScopeLevelL4, g.l4, g)
	if l3g.len() > 0 {
		h.reconcileL3Locked(l3g)
		return
	}
	l2g := l3g.parent
	l2g.removeChild(l3g.tierKey(), l3g)
	delete(h.l3Groups, l3g.key)
	h.unregisterByScopeLocked(queue.ScopeLevelL3, l3g.id, l3g)
	if l2g.len() > 0 {
		h.reconcileL2Locked(l2g)
		return
	}
	l1g := l2g.parent
	l1g.removeChild(l2g.tierKey(), l2g)
	delete(h.l2Groups, l2g.key)
	h.unregisterByScopeLocked(queue.ScopeLevelL2, l2g.id, l2g)
	if l1g.len() > 0 {
		h.reconcileL1Locked(l1g)
		return
	}
	h.l1Tree.delete(l1g.tierKey())
	delete(h.l1Groups, l1g.key)
	if !l1g.synthetic {
		h.unregisterByScopeLocked(queue.ScopeLevelL1, l1g.id, l1g)
	}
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
		h.deferredCount.Store(int64(len(h.deferredHeap)))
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
	if h.l1CapEnabledLocked() {
		h.pushL1DeferredMaxLocked(effectiveL1Key(e.ptr.Scope), e)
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
		h.deferredCount.Store(int64(len(h.deferredHeap)))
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
	if e.l1DefMaxIdx >= 0 {
		h.removeL1DeferredMaxLocked(effectiveL1Key(e.ptr.Scope), e)
	}
}

func (h *ReadyHub) removeDeferredByPtrLocked(ptr queue.PointerKey) {
	if existing, ok := h.deferred[ptr]; ok {
		h.removeDeferredLocked(existing)
	}
}

func (h *ReadyHub) insertReadyMapLocked(e *readyEntry) {
	h.ready[e.ptr] = e
	h.entryCount.Store(int64(len(h.ready)))
	h.scopeTotalCount[e.ptr.Scope.L4]++
	h.incL1CountLocked(effectiveL1Key(e.ptr.Scope))
	if n := len(h.ready); n > h.peakReadyLen {
		h.peakReadyLen = n
	}
}

// reclaimEmptyStorageLocked releases oversized map bucket arrays and slice
// backing arrays once ReadyHub drains completely after a large burst. Caller
// holds h.mu and must not be iterating over h.ready, tier maps, or
// h.scopeTotalCount.
func (h *ReadyHub) reclaimEmptyStorageLocked() {
	if len(h.ready) != 0 || len(h.deferred) != 0 || len(h.l4Groups) != 0 || h.peakReadyLen < readyHubReclaimThreshold {
		return
	}
	h.ready = make(map[queue.PointerKey]*readyEntry)
	h.deferred = make(map[queue.PointerKey]*readyEntry)
	h.scopeDeferredMax = make(map[[16]byte]*scopeDeferredMaxHeap)
	h.scopeTotalCount = make(map[[16]byte]int)
	h.l1TotalCount = make(map[l1GroupKey]int)
	h.l1CountNodes = make(map[l1GroupKey]*l1CountEntry)
	h.l1CountHeap = nil
	if h.l1CapEnabledLocked() {
		h.l1SelectableMax = make(map[l1GroupKey]*l1SelectableMaxHeap)
		h.l1DeferredMax = make(map[l1GroupKey]*l1DeferredMaxHeap)
	}
	h.l1Groups = make(map[l1GroupKey]*l1ReadyGroup)
	h.l2Groups = make(map[l2GroupKey]*l2ReadyGroup)
	h.l3Groups = make(map[l3GroupKey]*l3ReadyGroup)
	h.l4Groups = make(map[l4GroupKey]*l4ReadyGroup)
	h.rawL4Groups = make(map[[16]byte]l4GroupList)
	h.byScope = make(map[readyHubScopeKey]scopeTargetList)
	h.l1Tree.clear()
	h.selectableMaxHeap = nil
	h.deferredHeap = nil
	h.deferredCount.Store(0)
	h.deferredMaxHeap = nil
	h.peakReadyLen = 0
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
		h.entryCount.Store(int64(len(h.ready)))
		h.entryLossGen++
		l4 := e.ptr.Scope.L4
		if n := h.scopeTotalCount[l4] - 1; n <= 0 {
			delete(h.scopeTotalCount, l4)
		} else {
			h.scopeTotalCount[l4] = n
		}
		k1 := effectiveL1Key(e.ptr.Scope)
		h.decL1CountLocked(k1)
		if eb, ok := h.budget.(*ElasticReadyHubBudget); ok && eb.maxEntriesPerL1 > 0 {
			eb.releaseL1(k1, 1)
		}
		if len(h.ready) == 0 {
			h.reclaimEmptyStorageLocked()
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

func (h *ReadyHub) pickL1SelectableVictimLocked(
	k1 l1GroupKey,
	incomingMinAtMS int64,
	rotateAdmit bool,
	cutoffMS int64,
) *readyEntry {
	ls := h.l1SelectableMax[k1]
	if ls == nil || len(*ls) == 0 {
		return nil
	}
	rotDue := rotateAdmit && incomingMinAtMS <= cutoffMS
	if !rotDue {
		top := (*ls)[0]
		if top.minAtMS <= incomingMinAtMS {
			return nil
		}
		if !top.inRotationQueue {
			return top
		}
		var popped [40]*readyEntry
		poppedSlice := popped[:0]
		var victim *readyEntry
		for len(*ls) > 0 {
			cur := (*ls)[0]
			if cur.minAtMS <= incomingMinAtMS {
				break
			}
			if !cur.inRotationQueue {
				victim = cur
				break
			}
			poppedSlice = append(poppedSlice, ls.pop())
		}
		for _, e := range poppedSlice {
			ls.push(e)
		}
		return victim
	}

	// Rotating admission of a due candidate at L1 cap: prefer latest non-rotation
	// entry, falling back to latest rotation entry strictly later than incoming.
	maxInspect := h.rotLen + 4
	if maxInspect > 40 {
		maxInspect = 40
	}
	var popped [40]*readyEntry
	poppedSlice := popped[:0]
	var nonRotVictim, rotVictim *readyEntry
	for len(*ls) > 0 && len(poppedSlice) < maxInspect {
		cur := ls.pop()
		poppedSlice = append(poppedSlice, cur)
		if !cur.inRotationQueue {
			nonRotVictim = cur
			break
		}
		if rotVictim == nil && cur.minAtMS > incomingMinAtMS {
			rotVictim = cur
		}
	}
	for _, e := range poppedSlice {
		ls.push(e)
	}
	if nonRotVictim != nil {
		return nonRotVictim
	}
	return rotVictim
}

func (h *ReadyHub) pickSelectableVictimLocked(
	incomingL4 [16]byte,
	incomingMinAtMS int64,
	rotateAdmit bool,
	cutoffMS int64,
	scopeOnly bool,
) *readyEntry {
	if scopeOnly {
		list, ok := h.rawL4Groups[incomingL4]
		if !ok || list.len() == 0 {
			return nil
		}
		// Walk entries in descending (minAtMS, routeHash) order in O(rotLen)
		// without mutating the index, preferring a non-rotation victim over a
		// rotating entry in the same scope.
		var nonRotVictim *readyEntry
		var rotVictim *readyEntry
		rotDue := rotateAdmit && incomingMinAtMS <= cutoffMS
		list.forEach(func(g *l4ReadyGroup) bool {
			g.forEachEntryReverse(func(top *readyEntry) bool {
				if !rotDue && top.minAtMS <= incomingMinAtMS {
					return false
				}
				if !top.inRotationQueue {
					if nonRotVictim == nil || l1SelectableMaxLess(top, nonRotVictim) {
						nonRotVictim = top
					}
					return false
				}
				if top.minAtMS > incomingMinAtMS && (rotVictim == nil || l1SelectableMaxLess(top, rotVictim)) {
					rotVictim = top
				}
				return true
			})
			return true
		})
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
			if list, ok := h.rawL4Groups[cur.ptr.Scope.L4]; ok && list.totalEntries() > 1 {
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

func (h *ReadyHub) capRejectNotifyLocked(ev queue.ReadyEvent, wasOverflowed bool, notifyCapReject bool) {
	if !notifyCapReject {
		return
	}
	minL1, hasMin := h.l1Tree.min()
	var hasDueNow bool
	if h.clock != nil {
		hasDueNow = hasMin && minL1.minAtMS <= h.clock.NowMS()
	} else {
		hasDueNow = hasMin
	}
	earlierThanResident := hasMin && ev.MinAtMS < minL1.minAtMS
	// Only bump externalGen on the initial transition to overflowed, when a
	// local waiter is parked, when no resident pointer is currently due at
	// clock.NowMS(), or when the rejected entry is strictly earlier than every
	// resident selectable entry.
	if !wasOverflowed || h.waitCount > 0 || h.scopedWaiterCount.Load() > 0 || !hasDueNow || earlierThanResident {
		h.externalGen.Add(1)
		if !h.resyncing.Load() {
			h.wakeForPointerLocked(ev.Pointer)
		}
		return
	}
	// If an external multiplexer (e.g. ClaimWorkNode's nodeQueueWakeHub) has
	// parked waiters, wake one without bumping externalGen so parked waiters
	// never miss a wakeup and active ClaimWork loops avoid a probe storm.
	if !h.resyncing.Load() {
		if check := h.externalWaiterCheck.Load(); check != nil && (*check)() {
			h.wakeOneLocked()
		}
	}
}

// admitNewEntryLocked enforces MaxEntries, MaxEntriesPerScope (L4), and
// MaxEntriesPerL1 for a pointer not currently in h.ready, strictly favoring
// claimable entries over deferred entries. Returns (entry, true) if admitted,
// or (nil, false) if rejected by cap.
func (h *ReadyHub) admitNewEntryLocked(
	ev queue.ReadyEvent,
	prio uint16,
	rotateAdmit bool,
	cutoffMS int64,
	notifyCapReject bool,
) (*readyEntry, bool) {
	l4 := ev.Pointer.Scope.L4
	k1 := effectiveL1Key(ev.Pointer.Scope)
	maxGlobal := int(h.maxEntries.Load())
	maxScope := int(h.maxEntriesPerScope.Load())
	maxL1 := int(h.maxEntriesPerL1.Load())
	atScopeCap := maxScope > 0 && h.scopeTotalCount[l4] >= maxScope
	atL1Cap := maxL1 > 0 && h.l1TotalCount[k1] >= maxL1

	var (
		eb             *ElasticReadyHubBudget
		hasNodeL1      bool
		nodeL1Acquired bool
	)
	if b, ok := h.budget.(*ElasticReadyHubBudget); ok && b.maxEntriesPerL1 > 0 {
		eb = b
		hasNodeL1 = true
		if !atL1Cap {
			if eb.tryAcquireL1(k1) {
				nodeL1Acquired = true
			} else {
				atL1Cap = true
			}
		}
	}
	releaseOnReject := func() {
		if nodeL1Acquired {
			eb.releaseL1(k1, 1)
		}
	}

	atGlobalCap := maxGlobal > 0 && len(h.ready) >= maxGlobal
	if !atGlobalCap && !atScopeCap && !atL1Cap && h.budget != nil && h.budget.TotalEntries() > 0 {
		granted := h.budgetGranted.Load()
		if int64(len(h.ready)) >= granted {
			var maxBorrow int64
			if maxGlobal > 0 {
				maxBorrow = int64(maxGlobal) - granted
			}
			if got := h.budget.TryBorrow(h, granted, maxBorrow); got > 0 {
				newGranted := h.budgetGranted.Add(got)
				if newGranted >= h.budget.EffectiveFloor() || (maxGlobal > 0 && newGranted >= int64(maxGlobal)) {
					h.clearNeedsFloorLocked()
				}
				if eb != nil && (newGranted >= eb.FairShare() || (maxGlobal > 0 && newGranted >= int64(maxGlobal))) {
					h.clearNeedsFairLocked()
				}
				h.syncBudgetActiveLocked()
			} else {
				atGlobalCap = true
			}
		}
	}

	if ev.AwaitingConfirm {
		// Incoming deferred entry: never evict a claimable selectable entry.
		var l4Victim, l1Victim, globalVictim *readyEntry
		if atScopeCap {
			sd := h.scopeDeferredMax[l4]
			if sd != nil && len(*sd) > 0 && (*sd)[0].confirmDeadlineMS > ev.ProvisionalLeaseUntilMS {
				l4Victim = (*sd)[0]
			} else {
				releaseOnReject()
				h.markOverflowedLocked(ev.MinAtMS, true, ev.ProvisionalLeaseUntilMS)
				return nil, false
			}
		}
		if atL1Cap && (l4Victim == nil || effectiveL1Key(l4Victim.ptr.Scope) != k1) {
			ld := h.l1DeferredMax[k1]
			if ld != nil && len(*ld) > 0 && (*ld)[0].confirmDeadlineMS > ev.ProvisionalLeaseUntilMS {
				l1Victim = (*ld)[0]
			} else {
				releaseOnReject()
				h.markOverflowedLocked(ev.MinAtMS, true, ev.ProvisionalLeaseUntilMS)
				return nil, false
			}
		}
		if atGlobalCap && l4Victim == nil && l1Victim == nil {
			if len(h.deferredMaxHeap) > 0 && h.deferredMaxHeap[0].confirmDeadlineMS > ev.ProvisionalLeaseUntilMS {
				globalVictim = h.deferredMaxHeap[0]
			} else {
				releaseOnReject()
				h.markOverflowedLocked(ev.MinAtMS, true, ev.ProvisionalLeaseUntilMS)
				return nil, false
			}
		}
		if hasNodeL1 && !nodeL1Acquired {
			eb.addL1(k1, 1)
		}
		if l4Victim != nil {
			h.evictCapVictimLocked(l4Victim)
		}
		if l1Victim != nil && l1Victim != l4Victim {
			h.evictCapVictimLocked(l1Victim)
		}
		if globalVictim != nil {
			h.evictCapVictimLocked(globalVictim)
		}
		h.nextVer++
		h.nextEntryID++
		e := newReadyEntry(ev, prio, h.nextVer, h.nextEntryID)
		h.insertReadyMapLocked(e)
		h.addOrUpdateDeferredLocked(e)
		return e, true
	}

	// Incoming claimable entry (!ev.AwaitingConfirm): always prefer evicting a
	// deferred entry before evicting a claimable selectable entry.
	var (
		transferRot  bool
		rotPrev      *readyEntry
		l4Victim     *readyEntry
		l1Victim     *readyEntry
		globalVictim *readyEntry
	)
	if atScopeCap {
		if sd := h.scopeDeferredMax[l4]; sd != nil && len(*sd) > 0 {
			l4Victim = (*sd)[0]
		} else if victim := h.pickSelectableVictimLocked(l4, ev.MinAtMS, rotateAdmit, cutoffMS, true); victim != nil {
			l4Victim = victim
		} else {
			releaseOnReject()
			wasOverflowed := h.overflowed.Load()
			h.markOverflowedLocked(ev.MinAtMS, false, 0)
			h.capRejectNotifyLocked(ev, wasOverflowed, notifyCapReject)
			return nil, false
		}
	}
	if atL1Cap && (l4Victim == nil || effectiveL1Key(l4Victim.ptr.Scope) != k1) {
		if ld := h.l1DeferredMax[k1]; ld != nil && len(*ld) > 0 {
			l1Victim = (*ld)[0]
		} else if victim := h.pickL1SelectableVictimLocked(k1, ev.MinAtMS, rotateAdmit, cutoffMS); victim != nil {
			l1Victim = victim
		} else {
			releaseOnReject()
			wasOverflowed := h.overflowed.Load()
			h.markOverflowedLocked(ev.MinAtMS, false, 0)
			h.capRejectNotifyLocked(ev, wasOverflowed, notifyCapReject)
			return nil, false
		}
	}
	if atGlobalCap && l4Victim == nil && l1Victim == nil {
		if len(h.deferredMaxHeap) > 0 {
			globalVictim = h.deferredMaxHeap[0]
		} else if victim := h.pickSelectableVictimLocked(l4, ev.MinAtMS, rotateAdmit, cutoffMS, false); victim != nil {
			globalVictim = victim
		} else {
			releaseOnReject()
			wasOverflowed := h.overflowed.Load()
			h.markOverflowedLocked(ev.MinAtMS, false, 0)
			h.capRejectNotifyLocked(ev, wasOverflowed, notifyCapReject)
			return nil, false
		}
	}

	if hasNodeL1 && !nodeL1Acquired {
		eb.addL1(k1, 1)
	}

	if l4Victim != nil {
		if l4Victim.inRotationQueue {
			transferRot = true
			rotPrev = l4Victim.rotPrev
		}
		h.evictCapVictimLocked(l4Victim)
	}
	if l1Victim != nil && l1Victim != l4Victim {
		if transferRot && rotPrev == l1Victim {
			// l1Victim immediately preceded l4Victim in the rotation FIFO; advance
			// rotPrev before evicting l1Victim so insertRotationAfterLocked never
			// links onto an evicted, unlinked node.
			rotPrev = l1Victim.rotPrev
		} else if !transferRot && l1Victim.inRotationQueue {
			transferRot = true
			rotPrev = l1Victim.rotPrev
		}
		h.evictCapVictimLocked(l1Victim)
	}
	if globalVictim != nil {
		h.evictCapVictimLocked(globalVictim)
	}

	h.nextVer++
	h.nextEntryID++
	e := newReadyEntry(ev, prio, h.nextVer, h.nextEntryID)
	e.awaitingConfirm = false
	e.confirmDeadlineMS = 0
	h.insertReadyMapLocked(e)
	h.pushSelectableLocked(e)
	if transferRot {
		h.insertRotationAfterLocked(rotPrev, e)
	}
	return e, true
}

// VerifyInvariants checks internal consistency of ReadyHub's weight-augmented
// B+Trees, selectable/deferred eviction max-heaps, per-scope caps, and
// intrusive rotation queue. Intended for white-box tests and diagnostics.
func (h *ReadyHub) VerifyInvariants() error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if len(h.removedSeq) > readyHubRemovedSeqCap || len(h.removedSeqRing) > readyHubRemovedSeqCap {
		return fmt.Errorf("readyHub: removedSeq exceeded cap (map=%d ring=%d cap=%d)", len(h.removedSeq), len(h.removedSeqRing), readyHubRemovedSeqCap)
	}
	if len(h.deferred) != len(h.deferredHeap) {
		return fmt.Errorf("readyHub: deferred map len (%d) != deferredHeap len (%d)", len(h.deferred), len(h.deferredHeap))
	}
	if got := h.deferredCount.Load(); got != int64(len(h.deferredHeap)) {
		return fmt.Errorf("readyHub: deferredCount (%d) != deferredHeap len (%d)", got, len(h.deferredHeap))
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
		if e.selectable || e.treeWeight != 0 || e.maxHeapIdx >= 0 {
			return fmt.Errorf("readyHub: deferred entry also has selectable state (selectable=%v treeWeight=%d maxHeapIdx=%d)",
				e.selectable, e.treeWeight, e.maxHeapIdx)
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

	if len(h.l1Groups) != h.l1Tree.len() {
		return fmt.Errorf("readyHub: l1Groups len (%d) != l1Tree len (%d)", len(h.l1Groups), h.l1Tree.len())
	}

	verifyGroupPtrs := func(g *l4ReadyGroup) error {
		if cur, ok := h.l4Groups[g.key]; !ok || cur != g {
			return fmt.Errorf("readyHub: l4 group %x not in l4Groups map", g.l4)
		}
		gLen := g.len()
		if gLen == 0 {
			return fmt.Errorf("readyHub: empty l4ReadyGroup %x still indexed", g.l4)
		}
		if gLen == 1 {
			if g.solo == nil || g.small != nil || g.ptrs != nil {
				return fmt.Errorf("readyHub: group %x len=1 must use solo (solo=%v small=%v ptrs=%v)",
					g.l4, g.solo != nil, g.small != nil, g.ptrs != nil)
			}
			e := g.solo
			_, _, _, ek4 := scopePathKeys(e.ptr.Scope)
			if ek4 != g.key || !e.selectable || e.indexedMinAtMS != e.minAtMS || e.treeWeight != 0 {
				return fmt.Errorf("readyHub: group %x solo entry invalid state (sel=%v idxMin=%d min=%d tw=%d)",
					g.l4, e.selectable, e.indexedMinAtMS, e.minAtMS, e.treeWeight)
			}
			if e.deferredIdx >= 0 || e.deferredMaxIdx >= 0 || e.scopeDefMaxIdx >= 0 {
				return fmt.Errorf("readyHub: solo selectable entry has deferred idx (%d,%d,%d)", e.deferredIdx, e.deferredMaxIdx, e.scopeDefMaxIdx)
			}
			if cur, ok := h.ready[e.ptr]; !ok || cur != e {
				return fmt.Errorf("readyHub: group %x solo entry not in ready map", g.l4)
			}
		} else if g.small != nil {
			if g.solo != nil || g.ptrs != nil {
				return fmt.Errorf("readyHub: group %x small tier must be exclusive (solo=%v ptrs=%v)", g.l4, g.solo != nil, g.ptrs != nil)
			}
			if len(g.small) < 2 || len(g.small) > readyGroupSmallMax {
				return fmt.Errorf("readyHub: group %x small len=%d out of [2,%d]", g.l4, len(g.small), readyGroupSmallMax)
			}
			var prevKey readyTreeKey
			for i, e := range g.small {
				_, _, _, ek4 := scopePathKeys(e.ptr.Scope)
				if ek4 != g.key {
					return fmt.Errorf("readyHub: group %x small[%d] has wrong path", g.l4, i)
				}
				if !e.selectable || e.indexedMinAtMS != e.minAtMS {
					return fmt.Errorf("readyHub: group %x small[%d] invalid state (sel=%v idxMin=%d min=%d)",
						g.l4, i, e.selectable, e.indexedMinAtMS, e.minAtMS)
				}
				if i > 0 && !prevKey.less(e.treeKey()) {
					return fmt.Errorf("readyHub: group %x small order violated at %d", g.l4, i)
				}
				prevKey = e.treeKey()
				wantW := h.entryWeightLocked(e)
				if e.treeWeight != wantW || e.treeWeight == 0 {
					return fmt.Errorf("readyHub: group %x small[%d] treeWeight=%d, want %d", g.l4, i, e.treeWeight, wantW)
				}
				if e.deferredIdx >= 0 || e.deferredMaxIdx >= 0 || e.scopeDefMaxIdx >= 0 {
					return fmt.Errorf("readyHub: small selectable entry has deferred idx (%d,%d,%d)", e.deferredIdx, e.deferredMaxIdx, e.scopeDefMaxIdx)
				}
				if cur, ok := h.ready[e.ptr]; !ok || cur != e {
					return fmt.Errorf("readyHub: group %x small[%d] not in ready map", g.l4, i)
				}
			}
		} else {
			if g.solo != nil || g.ptrs == nil || g.ptrs.len() <= readyGroupSmallDemote {
				return fmt.Errorf("readyHub: group %x len=%d must use ptrs tree (solo=%v ptrs=%v)", g.l4, gLen, g.solo != nil, g.ptrs != nil)
			}
			if err := g.ptrs.verify(
				func(e *readyEntry) readyTreeKey { return e.treeKey() },
				func(e *readyEntry) uint64 { return uint64(h.entryWeightLocked(e)) },
			); err != nil {
				return fmt.Errorf("readyHub: group %x ptrs tree: %w", g.l4, err)
			}
			var entryErr error
			g.ptrs.forEach(func(e *readyEntry) bool {
				_, _, _, ek4 := scopePathKeys(e.ptr.Scope)
				if ek4 != g.key {
					entryErr = fmt.Errorf("readyHub: group %x entry has wrong path", g.l4)
					return false
				}
				if !e.selectable || e.indexedMinAtMS != e.minAtMS {
					entryErr = fmt.Errorf("readyHub: group %x entry invalid state (sel=%v idxMin=%d min=%d)",
						g.l4, e.selectable, e.indexedMinAtMS, e.minAtMS)
					return false
				}
				wantW := h.entryWeightLocked(e)
				if e.treeWeight != wantW || e.treeWeight == 0 {
					entryErr = fmt.Errorf("readyHub: group %x entry treeWeight=%d, want %d", g.l4, e.treeWeight, wantW)
					return false
				}
				if e.deferredIdx >= 0 || e.deferredMaxIdx >= 0 || e.scopeDefMaxIdx >= 0 {
					entryErr = fmt.Errorf("readyHub: selectable entry has deferred idx (%d,%d,%d)", e.deferredIdx, e.deferredMaxIdx, e.scopeDefMaxIdx)
					return false
				}
				if cur, ok := h.ready[e.ptr]; !ok || cur != e {
					entryErr = fmt.Errorf("readyHub: group %x entry not in ready map", g.l4)
					return false
				}
				return true
			})
			if entryErr != nil {
				return entryErr
			}
		}
		earliest := g.earliestEntry()
		if earliest == nil || g.minAtMS != earliest.minAtMS {
			return fmt.Errorf("readyHub: group %x minAtMS (%d) != earliestEntry (%v)", g.l4, g.minAtMS, earliest)
		}
		wantW := h.computeGroupWeightLocked(g)
		if g.treeWeight != wantW || g.treeWeight == 0 {
			return fmt.Errorf("readyHub: group %x treeWeight = %d, want %d", g.l4, g.treeWeight, wantW)
		}
		return nil
	}

	if err := h.l1Tree.verify(
		func(l1g *l1ReadyGroup) readyTreeKey { return l1g.tierKey() },
		func(l1g *l1ReadyGroup) uint64 { return h.computeL1WeightLocked(l1g) },
	); err != nil {
		return err
	}
	totalSelectable := 0
	seenL2 := 0
	seenL3 := 0
	seenL4 := 0
	var treeErr error
	h.l1Tree.forEach(func(l1g *l1ReadyGroup) bool {
		if cur, ok := h.l1Groups[l1g.key]; !ok || cur != l1g {
			treeErr = fmt.Errorf("readyHub: l1 group %x not in l1Groups map", l1g.id)
			return false
		}
		wantL1W := h.computeL1WeightLocked(l1g)
		if l1g.treeWeight != wantL1W || l1g.treeWeight == 0 {
			treeErr = fmt.Errorf("readyHub: l1 group %x treeWeight=%d, want %d", l1g.id, l1g.treeWeight, wantL1W)
			return false
		}
		if err := l1g.verifyChildren("l1Group", func(l2g *l2ReadyGroup) error {
			seenL2++
			if cur, ok := h.l2Groups[l2g.key]; !ok || cur != l2g || l2g.parent != l1g {
				return fmt.Errorf("readyHub: l2 group %x map/parent mismatch", l2g.id)
			}
			wantL2W := h.computeL2WeightLocked(l2g)
			if l2g.treeWeight != wantL2W || l2g.treeWeight == 0 {
				return fmt.Errorf("readyHub: l2 group %x treeWeight=%d, want %d", l2g.id, l2g.treeWeight, wantL2W)
			}
			return l2g.verifyChildren("l2Group", func(l3g *l3ReadyGroup) error {
				seenL3++
				if cur, ok := h.l3Groups[l3g.key]; !ok || cur != l3g || l3g.parent != l2g {
					return fmt.Errorf("readyHub: l3 group %x map/parent mismatch", l3g.id)
				}
				wantL3W := h.computeL3WeightLocked(l3g)
				if l3g.treeWeight != wantL3W || l3g.treeWeight == 0 {
					return fmt.Errorf("readyHub: l3 group %x treeWeight=%d, want %d", l3g.id, l3g.treeWeight, wantL3W)
				}
				return l3g.verifyChildren("l3Group", func(l4g *l4ReadyGroup) error {
					seenL4++
					if l4g.parent != l3g {
						return fmt.Errorf("readyHub: l4 group %x parent mismatch", l4g.l4)
					}
					if err := verifyGroupPtrs(l4g); err != nil {
						return err
					}
					totalSelectable += l4g.len()
					return nil
				})
			})
		}); err != nil {
			treeErr = err
			return false
		}
		return true
	})
	if treeErr != nil {
		return treeErr
	}
	if seenL2 != len(h.l2Groups) || seenL3 != len(h.l3Groups) || seenL4 != len(h.l4Groups) {
		return fmt.Errorf("readyHub: tier map count mismatch l2(%d!=%d) l3(%d!=%d) l4(%d!=%d)",
			seenL2, len(h.l2Groups), seenL3, len(h.l3Groups), seenL4, len(h.l4Groups))
	}
	rawL4Nodes := 0
	for l4, list := range h.rawL4Groups {
		if list.len() == 0 {
			return fmt.Errorf("readyHub: empty rawL4Groups bucket for %x", l4)
		}
		rawL4Nodes += list.len()
	}
	if rawL4Nodes != len(h.l4Groups) {
		return fmt.Errorf("readyHub: rawL4Groups count (%d) != l4Groups (%d)", rawL4Nodes, len(h.l4Groups))
	}
	expectedByScope := 0
	for _, l1g := range h.l1Groups {
		if !l1g.synthetic {
			expectedByScope++
		}
	}
	for _, l2g := range h.l2Groups {
		if l2g.id != zeroScopeID {
			expectedByScope++
		}
	}
	for _, l3g := range h.l3Groups {
		if l3g.id != zeroScopeID {
			expectedByScope++
		}
	}
	for _, l4g := range h.l4Groups {
		if l4g.l4 != zeroScopeID {
			expectedByScope++
		}
	}
	actualByScope := 0
	for sk, list := range h.byScope {
		if list.len() == 0 {
			return fmt.Errorf("readyHub: empty byScope bucket for level=%d id=%x", sk.level, sk.id)
		}
		actualByScope += list.len()
	}
	if actualByScope != expectedByScope {
		return fmt.Errorf("readyHub: byScope entries (%d) != expected (%d)", actualByScope, expectedByScope)
	}
	if totalSelectable != h.selectableCount {
		return fmt.Errorf("readyHub: selectableCount (%d) != sum(group.len) (%d)", h.selectableCount, totalSelectable)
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
	if got := h.entryCount.Load(); got != int64(len(h.ready)) {
		return fmt.Errorf("readyHub: entryCount (%d) != len(ready) (%d)", got, len(h.ready))
	}
	if h.budget != nil && h.budget.TotalEntries() > 0 {
		granted := h.budgetGranted.Load()
		if granted < 0 {
			return fmt.Errorf("readyHub: negative budgetGranted (%d)", granted)
		}
		if int64(len(h.ready)) > granted {
			return fmt.Errorf("readyHub: len(ready) (%d) exceeds budgetGranted (%d)", len(h.ready), granted)
		}
		if granted > h.budget.TotalEntries() {
			return fmt.Errorf("readyHub: budgetGranted (%d) exceeds budget TotalEntries (%d)", granted, h.budget.TotalEntries())
		}
	}

	countedPerScope := make(map[[16]byte]int, len(h.scopeTotalCount))
	countedPerL1 := make(map[l1GroupKey]int, len(h.l1TotalCount))
	rotCountInReady := 0
	for ptr, e := range h.ready {
		if e.ptr != ptr {
			return fmt.Errorf("readyHub: ready map key mismatch")
		}
		countedPerScope[ptr.Scope.L4]++
		countedPerL1[effectiveL1Key(ptr.Scope)]++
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
	if len(countedPerL1) != len(h.l1TotalCount) {
		return fmt.Errorf("readyHub: l1TotalCount len (%d) != actual L1 scopes (%d)", len(h.l1TotalCount), len(countedPerL1))
	}
	if len(h.l1CountNodes) != len(h.l1TotalCount) || len(h.l1CountHeap) != len(h.l1TotalCount) {
		return fmt.Errorf("readyHub: l1CountHeap (%d) / l1CountNodes (%d) != l1TotalCount (%d)",
			len(h.l1CountHeap), len(h.l1CountNodes), len(h.l1TotalCount))
	}
	for i, node := range h.l1CountHeap {
		if node == nil || node.idx != i {
			return fmt.Errorf("readyHub: l1CountHeap[%d] invalid idx", i)
		}
		if cur, ok := h.l1CountNodes[node.key]; !ok || cur != node {
			return fmt.Errorf("readyHub: l1CountHeap[%d] missing from l1CountNodes", i)
		}
		if got := h.l1TotalCount[node.key]; got != node.count {
			return fmt.Errorf("readyHub: l1CountHeap[%d].count (%d) != l1TotalCount (%d)", i, node.count, got)
		}
		if i > 0 {
			parent := (i - 1) / 2
			if h.l1CountHeap[i].count > h.l1CountHeap[parent].count {
				return fmt.Errorf("readyHub: l1CountHeap order violated at %d > parent %d", i, parent)
			}
		}
	}
	maxL1 := int(h.maxEntriesPerL1.Load())
	for k1, want := range countedPerL1 {
		got, ok := h.l1TotalCount[k1]
		if !ok || got != want {
			return fmt.Errorf("readyHub: l1TotalCount[%x] = %d, want %d", k1.id, got, want)
		}
		if maxL1 > 0 && got > maxL1 {
			return fmt.Errorf("readyHub: L1 %x count (%d) exceeds maxEntriesPerL1 (%d)", k1.id, got, maxL1)
		}
	}
	if maxL1 > 0 {
		totalL1Sel := 0
		for k1, ls := range h.l1SelectableMax {
			if ls == nil || len(*ls) == 0 {
				return fmt.Errorf("readyHub: empty l1SelectableMax bucket for %x", k1.id)
			}
			for i, e := range *ls {
				if effectiveL1Key(e.ptr.Scope) != k1 || e.l1SelMaxIdx != i || !e.isSelectable() {
					return fmt.Errorf("readyHub: l1SelectableMax[%x][%d] invalid state", k1.id, i)
				}
				if i > 0 {
					parent := (i - 1) / 2
					if l1SelectableMaxLess((*ls)[i], (*ls)[parent]) {
						return fmt.Errorf("readyHub: l1SelectableMax[%x] heap order violated at %d", k1.id, i)
					}
				}
			}
			totalL1Sel += len(*ls)
		}
		if totalL1Sel != h.selectableCount {
			return fmt.Errorf("readyHub: sum(l1SelectableMax) (%d) != selectableCount (%d)", totalL1Sel, h.selectableCount)
		}
		totalL1Def := 0
		for k1, ld := range h.l1DeferredMax {
			if ld == nil || len(*ld) == 0 {
				return fmt.Errorf("readyHub: empty l1DeferredMax bucket for %x", k1.id)
			}
			for i, e := range *ld {
				if effectiveL1Key(e.ptr.Scope) != k1 || e.l1DefMaxIdx != i {
					return fmt.Errorf("readyHub: l1DeferredMax[%x][%d] invalid state", k1.id, i)
				}
				if _, ok := h.deferred[e.ptr]; !ok {
					return fmt.Errorf("readyHub: l1DeferredMax[%x][%d] not in deferred map", k1.id, i)
				}
				if i > 0 {
					parent := (i - 1) / 2
					if l1DeferredMaxLess((*ld)[i], (*ld)[parent]) {
						return fmt.Errorf("readyHub: l1DeferredMax[%x] heap order violated at %d", k1.id, i)
					}
				}
			}
			totalL1Def += len(*ld)
		}
		if totalL1Def != len(h.deferred) {
			return fmt.Errorf("readyHub: sum(l1DeferredMax) (%d) != deferred (%d)", totalL1Def, len(h.deferred))
		}
	} else {
		if len(h.l1SelectableMax) != 0 || len(h.l1DeferredMax) != 0 {
			return fmt.Errorf("readyHub: L1 heaps non-empty while maxEntriesPerL1 == 0 (sel=%d def=%d)",
				len(h.l1SelectableMax), len(h.l1DeferredMax))
		}
		for _, e := range h.ready {
			if e.l1SelMaxIdx != -1 || e.l1DefMaxIdx != -1 {
				return fmt.Errorf("readyHub: entry has stale L1 heap idx (%d,%d) while maxEntriesPerL1 == 0",
					e.l1SelMaxIdx, e.l1DefMaxIdx)
			}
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
		if !cur.isSelectable() {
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
	if got := h.rotLenAtomic.Load(); got != int32(h.rotLen) {
		return fmt.Errorf("readyHub: rotLenAtomic (%d) != rotLen (%d)", got, h.rotLen)
	}
	if got := h.waitCountAtomic.Load(); got != int64(h.waitCount) {
		return fmt.Errorf("readyHub: waitCountAtomic (%d) != waitCount (%d)", got, h.waitCount)
	}
	scopedCount := 0
	for sk, q := range h.scopedWaiters {
		if q == nil || q.count <= 0 || q.head == nil || q.tail == nil {
			return fmt.Errorf("readyHub: invalid empty scopedWaiters bucket for level=%d id=%x", sk.level, sk.id)
		}
		walked := 0
		var prev *readyWaiter
		for cur := q.head; cur != nil; cur = cur.next {
			if cur.prev != prev || !cur.linked || cur.scope != sk {
				return fmt.Errorf("readyHub: scopedWaiters linkage mismatch for level=%d id=%x", sk.level, sk.id)
			}
			prev = cur
			walked++
		}
		if prev != q.tail || walked != q.count {
			return fmt.Errorf("readyHub: scopedWaiters count=%d walked=%d for level=%d id=%x", q.count, walked, sk.level, sk.id)
		}
		scopedCount += walked
	}
	if got := h.scopedWaiterCount.Load(); got != int64(scopedCount) {
		return fmt.Errorf("readyHub: scopedWaiterCount (%d) != actual (%d)", got, scopedCount)
	}
	if h.rotLen > h.rotationQueueCap() {
		return fmt.Errorf("readyHub: rotation queue len (%d) exceeds cap (%d)", h.rotLen, h.rotationQueueCap())
	}
	return nil
}

// SetPriorityResolver binds ReadyHub to Table's replicated scopeControl
// priority resolver so ReadyHub never duplicates unpersisted priority state.
func (h *ReadyHub) SetPriorityResolver(fn func(queue.PointerKey) uint16) {
	h.mu.Lock()
	h.resolvePriority = fn
	if len(h.l1Groups) > 0 {
		h.refreshAllDueWeightsLocked()
	}
	h.mu.Unlock()
}

// SetScopePriorityResolver binds ReadyHub to Table's strict per-tier scope
// priority resolver so each hierarchy tier (L1..L4) resolves weight strictly
// from its own level without upward or downward leakage.
func (h *ReadyHub) SetScopePriorityResolver(fn func(level uint8, scope queue.ScopePath) uint16) {
	h.mu.Lock()
	h.resolveScopePriority = fn
	if len(h.l1Groups) > 0 {
		h.refreshAllDueWeightsLocked()
	}
	h.mu.Unlock()
}

// SetPriorityResolvers atomically binds both the leaf pointer priority resolver
// and the strict per-tier scope priority resolver under a single lock
// acquisition, performing at most one weight refresh pass.
func (h *ReadyHub) SetPriorityResolvers(
	ptrFn func(queue.PointerKey) uint16,
	scopeFn func(level uint8, scope queue.ScopePath) uint16,
) {
	h.mu.Lock()
	h.resolvePriority = ptrFn
	h.resolveScopePriority = scopeFn
	if len(h.l1Groups) > 0 {
		h.refreshAllDueWeightsLocked()
	}
	h.mu.Unlock()
}

// ClearPriorityResolvers atomically clears both priority resolvers so fenced,
// demoted, wiped, or closed shards do not pin old *Table instances in memory.
func (h *ReadyHub) ClearPriorityResolvers() {
	h.SetPriorityResolvers(nil, nil)
}

// HasPriorityResolvers reports whether the pointer and scope priority resolvers
// are currently bound.
func (h *ReadyHub) HasPriorityResolvers() (ptrBound, scopeBound bool) {
	h.mu.Lock()
	ptrBound = h.resolvePriority != nil
	scopeBound = h.resolveScopePriority != nil
	h.mu.Unlock()
	return ptrBound, scopeBound
}

// OnScopePriorityChanged updates cached hierarchical scope and pointer weights
// after a replicated scope or pointer priority mutation in Table.
func (h *ReadyHub) OnScopePriorityChanged(level uint8, scopeID [16]byte, ptr queue.PointerKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() || (h.resolvePriority == nil && h.resolveScopePriority == nil) || len(h.l4Groups) == 0 {
		return
	}
	switch level {
	case queue.ScopeLevelPointer:
		_, _, _, k4 := scopePathKeys(ptr.Scope)
		if g := h.l4Groups[k4]; g != nil {
			if e, ok := h.ready[ptr]; ok && e.selectable {
				if g.ptrs != nil {
					if newW := h.entryWeightLocked(e); newW != e.treeWeight {
						e.treeWeight = newW
						g.ptrs.updateWeight(e.treeKey(), uint64(newW))
					}
				} else if g.small != nil {
					e.treeWeight = h.entryWeightLocked(e)
				}
			}
			h.reconcileGroupAfterMutationLocked(g)
			if l1g := g.parent.parent.parent; l1g.synthetic {
				h.reconcileL1Locked(l1g)
			}
		}
	case queue.ScopeLevelL4:
		if list, ok := h.rawL4Groups[scopeID]; ok {
			list.forEach(func(g *l4ReadyGroup) bool {
				oldKey := g.tierKey()
				oldW := g.treeWeight
				h.refreshGroupWeightsLocked(g)
				if g.treeWeight != oldW {
					g.parent.reconcileChild(oldKey, g)
					h.reconcileL3Locked(g.parent)
				}
				if l1g := g.parent.parent.parent; l1g.synthetic {
					h.reconcileL1Locked(l1g)
				}
				return true
			})
		}
	case queue.ScopeLevelL3:
		if scopeID == zeroScopeID {
			h.refreshAllDueWeightsLocked()
			return
		}
		if list, ok := h.byScope[readyHubScopeKey{level: queue.ScopeLevelL3, id: scopeID}]; ok {
			list.forEach(func(c scopeNode) bool {
				l3g := c.(*l3ReadyGroup)
				oldKey := l3g.tierKey()
				oldW := l3g.treeWeight
				h.refreshL3SubtreeWeightsLocked(l3g)
				if l3g.treeWeight != oldW {
					l3g.parent.reconcileChild(oldKey, l3g)
					h.reconcileL2Locked(l3g.parent)
				}
				if l1g := l3g.parent.parent; l1g.synthetic {
					h.reconcileL1Locked(l1g)
				}
				return true
			})
		}
	case queue.ScopeLevelL2:
		if scopeID == zeroScopeID {
			h.refreshAllDueWeightsLocked()
			return
		}
		if list, ok := h.byScope[readyHubScopeKey{level: queue.ScopeLevelL2, id: scopeID}]; ok {
			list.forEach(func(c scopeNode) bool {
				l2g := c.(*l2ReadyGroup)
				oldKey := l2g.tierKey()
				oldW := l2g.treeWeight
				h.refreshL2SubtreeWeightsLocked(l2g)
				if l2g.treeWeight != oldW {
					l2g.parent.reconcileChild(oldKey, l2g)
					h.reconcileL1Locked(l2g.parent)
				} else if l2g.parent.synthetic {
					h.reconcileL1Locked(l2g.parent)
				}
				return true
			})
		}
	case queue.ScopeLevelL1:
		if scopeID == zeroScopeID {
			h.refreshAllDueWeightsLocked()
			return
		}
		if list, ok := h.byScope[readyHubScopeKey{level: queue.ScopeLevelL1, id: scopeID}]; ok {
			list.forEach(func(c scopeNode) bool {
				l1g := c.(*l1ReadyGroup)
				oldW := l1g.treeWeight
				h.refreshL1SubtreeWeightsLocked(l1g)
				if l1g.treeWeight != oldW {
					h.l1Tree.updateWeight(l1g.tierKey(), l1g.treeWeight)
				}
				return true
			})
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

// SyncReadyReturningPresent replaces ReadyHub's contents with events and
// atomically returns the exact set of pointers resident in h.ready after
// applying stale-removal filtering and MaxEntries/per-scope cap eviction.
func (h *ReadyHub) SyncReadyReturningPresent(events []queue.ReadyEvent) map[queue.PointerKey]struct{} {
	return h.syncReadyBounded(events, false, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0, false, nil, nil, true)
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
	h.syncReadyBounded(events, dramOverflowed, dramCursor, coldOverflowed, coldCursor, nextItemWakeAtMS, nextConfirmWakeAtMS, false, nil, nil, false)
}

// SyncReadyBoundedWithResolvers atomically binds both priority resolvers and
// replaces ReadyHub's contents in a single O(N) pass under h.mu, avoiding extra
// full-hub weight rebuilds and eliminating any non-atomic resolver window.
func (h *ReadyHub) SyncReadyBoundedWithResolvers(
	events []queue.ReadyEvent,
	dramOverflowed bool,
	dramCursor dramProbeCursor,
	coldOverflowed bool,
	coldCursor coldProbeCursor,
	nextItemWakeAtMS int64,
	nextConfirmWakeAtMS int64,
	ptrFn func(queue.PointerKey) uint16,
	scopeFn func(level uint8, scope queue.ScopePath) uint16,
) {
	h.syncReadyBounded(events, dramOverflowed, dramCursor, coldOverflowed, coldCursor, nextItemWakeAtMS, nextConfirmWakeAtMS, true, ptrFn, scopeFn, false)
}

func (h *ReadyHub) syncReadyBounded(
	events []queue.ReadyEvent,
	dramOverflowed bool,
	dramCursor dramProbeCursor,
	coldOverflowed bool,
	coldCursor coldProbeCursor,
	nextItemWakeAtMS int64,
	nextConfirmWakeAtMS int64,
	bindResolvers bool,
	ptrFn func(queue.PointerKey) uint16,
	scopeFn func(level uint8, scope queue.ScopePath) uint16,
	returnPresent bool,
) map[queue.PointerKey]struct{} {
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() {
		return nil
	}
	if bindResolvers {
		h.resolvePriority = ptrFn
		h.resolveScopePriority = scopeFn
	}
	// Preserve any strictly newer authoritative entry already in h.ready for a
	// pointer present in events so SyncReady never rolls back a concurrent
	// Enqueue/Wake/Unpause that raced with the snapshot pass.
	var overrides map[int]queue.ReadyEvent
	if len(h.ready) > 0 && len(events) > 0 {
		for i, ev := range events {
			if ev.Kind != queue.ReadyEventReady || ev.EventSeq == 0 {
				continue
			}
			if old, ok := h.ready[ev.Pointer]; ok && old.authSeq > ev.EventSeq {
				if overrides == nil {
					overrides = make(map[int]queue.ReadyEvent)
				}
				ov := ev
				ov.MinAtMS = old.minAtMS
				ov.Count = old.count
				ov.Priority = old.priority
				ov.AwaitingConfirm = old.awaitingConfirm
				ov.ProvisionalLeaseUntilMS = old.confirmDeadlineMS
				ov.EventSeq = old.authSeq
				overrides[i] = ov
			}
		}
	}
	h.clearRotationQueueLocked()
	h.releaseAllNodeL1Locked()
	clear(h.ready)
	h.entryCount.Store(0)
	clear(h.deferred)
	clear(h.scopeDeferredMax)
	clear(h.scopeTotalCount)
	clear(h.l1TotalCount)
	clear(h.l1CountNodes)
	clear(h.l1CountHeap)
	h.l1CountHeap = h.l1CountHeap[:0]
	clear(h.l1SelectableMax)
	clear(h.l1DeferredMax)
	clear(h.l1Groups)
	clear(h.l2Groups)
	clear(h.l3Groups)
	clear(h.l4Groups)
	clear(h.rawL4Groups)
	clear(h.byScope)
	clear(h.pausedScopes)
	h.l1Tree.clear()
	clear(h.selectableMaxHeap)
	h.selectableMaxHeap = h.selectableMaxHeap[:0]
	clear(h.deferredHeap)
	h.deferredHeap = h.deferredHeap[:0]
	h.deferredCount.Store(0)
	clear(h.deferredMaxHeap)
	h.deferredMaxHeap = h.deferredMaxHeap[:0]
	h.selectableCount = 0
	expectedLen := len(events)
	if maxG := int(h.maxEntries.Load()); maxG > 0 && expectedLen > maxG {
		expectedLen = maxG
	}
	if h.peakReadyLen >= readyHubReclaimThreshold && expectedLen < h.peakReadyLen/4 {
		h.reclaimEmptyStorageLocked()
		h.pausedScopes = nil
	}
	h.dispatchesSinceRotate = 0
	h.claimsSinceProbe.Store(0)
	h.syncGen++
	h.cursorGen++
	h.overflowEvictGen++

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
	for i, ev := range events {
		if overrides != nil {
			if ov, ok := overrides[i]; ok {
				ev = ov
			}
		}
		if ev.Kind != queue.ReadyEventReady {
			continue
		}
		if h.isStaleAfterRemovalLocked(ev.Pointer, ev.EventSeq) {
			continue
		}
		prio := ev.Priority
		if prio == 0 {
			prio = queue.DefaultScopePriority
		}
		if e, exists := h.ready[ev.Pointer]; exists {
			if ev.EventSeq > 0 && e.authSeq > 0 && ev.EventSeq < e.authSeq {
				continue
			}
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
				if e.isSelectable() {
					h.fixSelectableLocked(e)
				} else {
					h.pushSelectableLocked(e)
				}
			}
			continue
		}
		e, admitted := h.admitNewEntryLocked(ev, prio, false, 0, false)
		if admitted {
			if ev.EventSeq > 0 {
				h.clearRemovedAuthSeqLocked(ev.Pointer)
			}
			if !e.awaitingConfirm && !resyncing {
				h.wakeForPointerLocked(e.ptr)
			}
		}
	}
	if len(h.ready) == 0 {
		h.reclaimEmptyStorageLocked()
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
	h.maybeReturnBudgetCreditsLocked()
	if !returnPresent || len(h.ready) == 0 {
		return nil
	}
	present := make(map[queue.PointerKey]struct{}, len(h.ready))
	for ptr := range h.ready {
		present[ptr] = struct{}{}
	}
	return present
}

type probeCursorSnapshot struct {
	dramCursor dramProbeCursor
	coldCursor coldProbeCursor
	evictGen   uint64
	syncGen    uint64
	cursorGen  uint64
}

func (h *ReadyHub) takeProbeCursorSnapshot() probeCursorSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return probeCursorSnapshot{
		dramCursor: h.dramCursor,
		coldCursor: cloneColdProbeCursor(h.coldCursor),
		evictGen:   h.overflowEvictGen,
		syncGen:    h.syncGen,
		cursorGen:  h.cursorGen,
	}
}

// TakeProbeCursors returns a consistent copy of the saved DRAM and cold
// overflow cursors along with the current overflow eviction generation.
func (h *ReadyHub) TakeProbeCursors() (dramProbeCursor, coldProbeCursor, uint64) {
	snap := h.takeProbeCursorSnapshot()
	return snap.dramCursor, snap.coldCursor, snap.evictGen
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
	h.commitProbeCursors(
		dramCursor, dramScanned, dramExhausted, tableResidentReadyCount,
		coldCursor, coldScanned, coldExhausted, startEvictGen,
		false, 0, false, 0,
	)
}

func (h *ReadyHub) commitProbeCursors(
	dramCursor dramProbeCursor,
	dramScanned bool,
	dramExhausted bool,
	tableResidentReadyCount int64,
	coldCursor coldProbeCursor,
	coldScanned bool,
	coldExhausted bool,
	startEvictGen uint64,
	checkSyncGen bool,
	startSyncGen uint64,
	checkCursorGen bool,
	startCursorGen uint64,
) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() || h.resyncing.Load() {
		return
	}
	if checkSyncGen && h.syncGen != startSyncGen {
		return
	}
	if checkCursorGen && h.cursorGen != startCursorGen {
		// Another probe already advanced the saved cursors concurrently; never
		// rewind dramCursor/coldCursor or clear overflow flags from a stale scan.
		return
	}
	committed := false
	if dramScanned {
		h.dramCursor = dramCursor
		committed = true
		if dramExhausted && h.overflowEvictGen == startEvictGen && tableResidentReadyCount <= int64(len(h.ready)) {
			h.dramOverflowed.Store(false)
		}
	}
	if coldScanned {
		h.coldCursor = cloneColdProbeCursor(coldCursor)
		committed = true
		if coldExhausted && h.overflowEvictGen == startEvictGen {
			h.coldOverflowed.Store(false)
		}
	}
	if committed {
		h.cursorGen++
	}
	h.overflowed.Store(h.dramOverflowed.Load() || h.coldOverflowed.Load())
	if !h.overflowed.Load() && len(h.ready) == 0 {
		h.maybeReturnBudgetCreditsLocked()
	}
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
	h.OnReadyEventApplied(ev)
}

// OnReadyEventApplied applies ev to ReadyHub and reports whether it was
// accepted (not dropped as stale or closed). Callers that also maintain
// secondary routing caches (e.g. ptrToPart) can skip caching rejected events.
func (h *ReadyHub) OnReadyEventApplied(ev queue.ReadyEvent) bool {
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() {
		return false
	}
	return h.onReadyEventLocked(ev, true)
}

// OnReadyEventAndDeferIfDue atomically applies an authoritative ReadyEvent and,
// when the resulting entry is selectable and due at cutoffMS (and not
// AwaitingConfirm), places it directly into transient deferral until
// deferDeadlineMS under the same h.mu acquisition without waking parked
// workers in between. Returns whether ev was accepted.
func (h *ReadyHub) OnReadyEventAndDeferIfDue(ev queue.ReadyEvent, cutoffMS, deferDeadlineMS int64) bool {
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() {
		return false
	}
	shouldDefer := ev.Kind == queue.ReadyEventReady && !ev.AwaitingConfirm && ev.MinAtMS <= cutoffMS
	applied := h.onReadyEventLocked(ev, !shouldDefer)
	if !applied || !shouldDefer {
		return applied
	}
	e, ok := h.ready[ev.Pointer]
	if !ok {
		return applied
	}
	e.confirmDeadlineMS = deferDeadlineMS
	h.removeSelectableLocked(e)
	h.addOrUpdateDeferredLocked(e)
	return applied
}

func (h *ReadyHub) onReadyEventLocked(ev queue.ReadyEvent, allowWake bool) bool {
	switch ev.Kind {
	case queue.ReadyEventReady:
		if h.isPointerPausedAtSeqLocked(ev.Pointer, ev.EventSeq) {
			return false
		}
		prio := ev.Priority
		if prio == 0 {
			prio = queue.DefaultScopePriority
		}
		if e, ok := h.ready[ev.Pointer]; ok {
			if ev.EventSeq > 0 && e.authSeq > 0 && ev.EventSeq < e.authSeq {
				return false
			}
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
				return true
			}

			h.removeDeferredLocked(e)
			e.awaitingConfirm = false
			e.confirmDeadlineMS = 0
			if e.isSelectable() {
				h.fixSelectableLocked(e)
			} else {
				h.pushSelectableLocked(e)
			}
			if allowWake && !h.resyncing.Load() {
				h.wakeForPointerLocked(e.ptr)
			}
			return true
		}

		if h.isStaleAfterRemovalLocked(ev.Pointer, ev.EventSeq) {
			return false
		}
		if ev.IsDelta && ev.MinAtMS == math.MaxInt64 {
			// Metadata-only unhydrated delta (e.g., awaitingConfirm transition
			// on a pointer whose ready items live in evicted cold storage):
			// never admit a phantom entry if it is not currently in ReadyHub.
			return false
		}
		e, admitted := h.admitNewEntryLocked(ev, prio, false, 0, allowWake)
		if admitted {
			if ev.EventSeq > 0 {
				h.clearRemovedAuthSeqLocked(ev.Pointer)
			}
			if allowWake && !e.awaitingConfirm && !h.resyncing.Load() {
				h.wakeForPointerLocked(e.ptr)
			}
		}
		return admitted

	case queue.ReadyEventEmpty, queue.ReadyEventParked:
		if e, ok := h.ready[ev.Pointer]; ok {
			if ev.EventSeq > 0 && e.authSeq > 0 && ev.EventSeq < e.authSeq {
				return false
			}
			h.deleteEntryLocked(e)
			h.maybeReturnBudgetCreditsLocked()
		} else {
			h.removeDeferredByPtrLocked(ev.Pointer)
		}
		if ev.EventSeq > 0 {
			h.recordRemovedAuthSeqLocked(ev.Pointer, ev.EventSeq)
		} else {
			// Unconditional removal (e.g., partition retirement / move out)
			// clears any prior removal watermark for ptr.
			h.clearRemovedAuthSeqLocked(ev.Pointer)
		}
		return true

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
			h.maybeReturnBudgetCreditsLocked()
		}
		return true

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
		return true
	}
	return false
}

// evictPausedScopeLocked removes all non-finalize entries matching
// (level, scopeID) from ReadyHub. Uses O(subtree) indexed lookup via byScope /
// rawL4Groups for non-zero L1..L4 pauses (plus O(deferred) for L1..L3 deferred
// entries) and falls back to scanning h.ready only for zero scope IDs.
func (h *ReadyHub) evictPausedScopeLocked(level uint8, scopeID [16]byte) int {
	var victims []*readyEntry
	if level == queue.ScopeLevelL4 {
		if list, ok := h.rawL4Groups[scopeID]; ok {
			list.forEach(func(g *l4ReadyGroup) bool {
				g.forEachEntry(func(e *readyEntry) bool {
					if !queue.IsFinalizePointer(e.ptr) {
						victims = append(victims, e)
					}
					return true
				})
				return true
			})
		}
		if sd := h.scopeDeferredMax[scopeID]; sd != nil && len(*sd) > 0 {
			for _, e := range *sd {
				if !queue.IsFinalizePointer(e.ptr) {
					victims = append(victims, e)
				}
			}
		}
	} else if scopeID != zeroScopeID {
		if list, ok := h.byScope[readyHubScopeKey{level: level, id: scopeID}]; ok {
			list.forEach(func(c scopeNode) bool {
				c.forEachEntry(func(e *readyEntry) bool {
					if !queue.IsFinalizePointer(e.ptr) {
						victims = append(victims, e)
					}
					return true
				})
				return true
			})
		}
		if level == queue.ScopeLevelL1 && h.l1CapEnabledLocked() {
			if ld := h.l1DeferredMax[l1GroupKey{id: scopeID}]; ld != nil {
				for _, e := range *ld {
					if !queue.IsFinalizePointer(e.ptr) {
						victims = append(victims, e)
					}
				}
			}
		} else {
			for _, e := range h.deferred {
				if !queue.IsFinalizePointer(e.ptr) && pointerMatchesScope(e.ptr, level, scopeID) {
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
			if e.isSelectable() {
				h.fixSelectableLocked(e)
			} else {
				h.pushSelectableLocked(e)
			}
			if !h.resyncing.Load() {
				h.wakeForPointerLocked(ptr)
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
		h.wakeForPointerLocked(e.ptr)
	}
}

// OnPointerEmpty implements ReadyObserver.
func (h *ReadyHub) OnPointerEmpty(ptr queue.PointerKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.ready[ptr]; ok {
		h.deleteEntryLocked(e)
		h.maybeReturnBudgetCreditsLocked()
	} else {
		h.removeDeferredByPtrLocked(ptr)
	}
	h.clearRemovedAuthSeqLocked(ptr)
}

// OnPointerParked implements ReadyObserver.
func (h *ReadyHub) OnPointerParked(ptr queue.PointerKey, _ int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.ready[ptr]; ok {
		h.deleteEntryLocked(e)
		h.maybeReturnBudgetCreditsLocked()
	} else {
		h.removeDeferredByPtrLocked(ptr)
	}
	h.clearRemovedAuthSeqLocked(ptr)
}

// EvictIfVersion removes ptr from the ready set only if its current version
// still equals snapVer. If a concurrent ReadyEventReady bumped the pointer's
// version after SelectNext, this is a clean no-op.
func (h *ReadyHub) EvictIfVersion(ptr queue.PointerKey, snapVer uint64) bool {
	return h.EvictIfVersionWithSeq(ptr, snapVer, 0)
}

// EvictIfVersionWithSeq removes ptr from the ready set only if its current
// version still equals snapVer and authSeq is not strictly older than
// e.authSeq. When authSeq > 0, it records authSeq in removedSeq so concurrent
// stale probes cannot resurrect the evicted pointer.
func (h *ReadyHub) EvictIfVersionWithSeq(ptr queue.PointerKey, snapVer, authSeq uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() {
		return false
	}
	e, ok := h.ready[ptr]
	if !ok || e.ver != snapVer {
		return false
	}
	if authSeq > 0 && e.authSeq > 0 && authSeq < e.authSeq {
		return false
	}
	h.deleteEntryLocked(e)
	if authSeq > 0 {
		h.recordRemovedAuthSeqLocked(ptr, authSeq)
	}
	h.maybeReturnBudgetCreditsLocked()
	return true
}

// ParkIfVersion removes ptr from the ready set only if its current version
// still equals snapVer.
func (h *ReadyHub) ParkIfVersion(ptr queue.PointerKey, wakeAtMS int64, snapVer uint64) bool {
	return h.ParkIfVersionWithSeq(ptr, wakeAtMS, snapVer, 0)
}

// ParkIfVersionWithSeq removes ptr from the ready set only if its current
// version still equals snapVer, fencing removal with authSeq when > 0.
func (h *ReadyHub) ParkIfVersionWithSeq(ptr queue.PointerKey, _ int64, snapVer, authSeq uint64) bool {
	return h.EvictIfVersionWithSeq(ptr, snapVer, authSeq)
}

// UpdateMinAtIfVersion updates ptr's minAtMS/count only if its current version
// still equals snapVer.
func (h *ReadyHub) UpdateMinAtIfVersion(ptr queue.PointerKey, minAtMS int64, count int64, snapVer uint64) bool {
	return h.UpdateMinAtIfVersionWithSeq(ptr, minAtMS, count, snapVer, 0)
}

// UpdateMinAtIfVersionWithSeq updates ptr's minAtMS/count only if its current
// version still equals snapVer and authSeq is not strictly older than
// e.authSeq, advancing e.authSeq when authSeq > e.authSeq.
func (h *ReadyHub) UpdateMinAtIfVersionWithSeq(ptr queue.PointerKey, minAtMS, count int64, snapVer, authSeq uint64) bool {
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() {
		return false
	}
	e, ok := h.ready[ptr]
	if !ok || e.ver != snapVer {
		return false
	}
	if authSeq > 0 && e.authSeq > 0 && authSeq < e.authSeq {
		return false
	}
	if minAtMS > e.minAtMS {
		h.entryLossGen++
	}
	h.nextVer++
	e.ver = h.nextVer
	if authSeq > e.authSeq {
		e.authSeq = authSeq
	}
	e.minAtMS = minAtMS
	e.count = count
	if _, isDeferred := h.deferred[ptr]; !isDeferred {
		if e.isSelectable() {
			h.fixSelectableLocked(e)
		} else {
			h.pushSelectableLocked(e)
		}
		if !h.resyncing.Load() {
			h.wakeForPointerLocked(ptr)
		}
	}
	return true
}

// EvictPointers removes ptrs from ReadyHub in a single lock acquisition and
// bumps syncGen so any concurrent off-lock probe started prior to eviction
// cannot resurrect removed pointers.
func (h *ReadyHub) EvictPointers(ptrs []queue.PointerKey) {
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() {
		return
	}
	h.syncGen++
	for _, ptr := range ptrs {
		if e, ok := h.ready[ptr]; ok {
			h.deleteEntryLocked(e)
		}
	}
	h.maybeReturnBudgetCreditsLocked()
}

// AwaitingConfirmIfVersion moves ptr into deferred awaitingConfirm state only
// if its current version still equals snapVer. If a concurrent ReadyEventReady
// (for example a fresh Enqueue onto a non-FIFO pointer) bumped ptr's version
// after SelectNext, this is a clean no-op so newly available work stays
// selectable instead of stalling until confirmDeadlineMS.
func (h *ReadyHub) AwaitingConfirmIfVersion(
	ptr queue.PointerKey,
	minAtMS int64,
	confirmDeadlineMS int64,
	snapVer uint64,
) bool {
	return h.AwaitingConfirmIfVersionWithSeq(ptr, minAtMS, confirmDeadlineMS, snapVer, 0)
}

// AwaitingConfirmIfVersionWithSeq behaves like AwaitingConfirmIfVersion and,
// when authSeq > e.authSeq, advances e.authSeq so stale off-lock snapshots
// taken prior to the provisional reservation cannot clobber AwaitingConfirm.
func (h *ReadyHub) AwaitingConfirmIfVersionWithSeq(
	ptr queue.PointerKey,
	minAtMS int64,
	confirmDeadlineMS int64,
	snapVer uint64,
	authSeq uint64,
) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() {
		return false
	}
	e, ok := h.ready[ptr]
	if !ok || e.ver != snapVer {
		return false
	}
	if authSeq > 0 && e.authSeq > 0 && authSeq < e.authSeq {
		return false
	}
	if minAtMS > e.minAtMS {
		h.entryLossGen++
	}
	h.nextVer++
	e.ver = h.nextVer
	if authSeq > e.authSeq {
		e.authSeq = authSeq
	}
	e.minAtMS = minAtMS
	e.count = 0
	e.awaitingConfirm = true
	if existing, isDeferred := h.deferred[ptr]; isDeferred && existing.awaitingConfirm {
		if confirmDeadlineMS > existing.confirmDeadlineMS {
			existing.confirmDeadlineMS = confirmDeadlineMS
		}
	} else {
		e.confirmDeadlineMS = confirmDeadlineMS
	}
	h.removeSelectableLocked(e)
	h.addOrUpdateDeferredLocked(e)
	return true
}

// DeferTransientIfVersion places a brief transient deferral on ptr only if its
// current version still equals snapVer.
func (h *ReadyHub) DeferTransientIfVersion(ptr queue.PointerKey, deadlineMS int64, snapVer uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() {
		return false
	}
	e, ok := h.ready[ptr]
	if !ok || e.ver != snapVer {
		return false
	}
	if existing, isDeferred := h.deferred[ptr]; isDeferred {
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

// DeferTransientIfAuthSeq places a brief transient deferral on ptr only if
// authSeq > 0 and ptr's current authSeq still equals authSeq so a concurrent
// Enqueue or wake with a strictly higher EventSeq is never deferred.
func (h *ReadyHub) DeferTransientIfAuthSeq(ptr queue.PointerKey, deadlineMS int64, authSeq uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() {
		return false
	}
	e, ok := h.ready[ptr]
	if !ok || authSeq == 0 || e.authSeq != authSeq {
		return false
	}
	if existing, isDeferred := h.deferred[ptr]; isDeferred {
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
	if h.closed.Load() {
		return
	}
	e, ok := h.ready[ptr]
	if !ok {
		return
	}
	if existing, isDeferred := h.deferred[ptr]; isDeferred {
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

// ReleaseExpiredDeferrals wakes workers for expired pointers in bounded batches.
func (h *ReadyHub) ReleaseExpiredDeferrals(nowMS int64) {
	h.ReleaseExpiredDeferralsContext(context.Background(), nowMS)
}

// ReleaseExpiredDeferralsContext runs one batch even if earlier work used
// the leader's time budget.  check for cancellation between batches so a
// slow leader pass cannot starve expired pointers.
func (h *ReadyHub) ReleaseExpiredDeferralsContext(ctx context.Context, nowMS int64) {
	if ctx == nil {
		ctx = context.Background()
	}
	remaining := h.releaseExpiredDeferralBatch(nowMS, math.MaxInt)
	for remaining > 0 && ctx.Err() == nil {
		remaining = h.releaseExpiredDeferralBatch(nowMS, remaining)
	}
}

func (h *ReadyHub) releaseExpiredDeferralBatch(nowMS int64, remaining int) int {
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() || !h.hasExpiredDeferralLocked(nowMS) {
		return 0
	}
	// new deferrals between batches must not keep this call running forever.
	remaining = min(remaining, len(h.deferredHeap))
	start := h.clock.MonoNow()
	resyncing := h.resyncing.Load()
	for range min(remaining, readyHubSelectDeferralReleaseBatch) {
		if e := h.releaseDeferralLocked(); e != nil && !resyncing {
			h.wakeForPointerLocked(e.ptr)
		}
		remaining--
		if !h.hasExpiredDeferralLocked(nowMS) {
			return 0
		}
		if h.clock.MonoNow()-start >= readyHubDeferralReleaseBudget {
			break
		}
	}
	return remaining
}

func (h *ReadyHub) releaseDeferralLocked() *readyEntry {
	e := h.deferredHeap[0]
	h.removeDeferredLocked(e)
	e.awaitingConfirm = false
	e.confirmDeadlineMS = 0
	if h.ready[e.ptr] != e || e.isSelectable() {
		return nil
	}
	h.nextVer++
	e.ver = h.nextVer
	h.pushSelectableLocked(e)
	return e
}

func (h *ReadyHub) hasExpiredDeferralLocked(nowMS int64) bool {
	return len(h.deferredHeap) > 0 && h.deferredHeap[0].confirmDeadlineMS <= nowMS
}

// HasDeferrals reports in O(1) without acquiring ReadyHub.mu whether ReadyHub
// currently holds any deferred entries awaiting confirmation or transient
// deferral expiry.
func (h *ReadyHub) HasDeferrals() bool {
	return h != nil && !h.closed.Load() && h.deferredCount.Load() > 0
}

// HasExpiredDeferrals reports whether ReadyHub currently holds at least one
// deferred entry whose confirmation or transient deferral deadline is <= nowMS.
func (h *ReadyHub) HasExpiredDeferrals(nowMS int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() || h.resyncing.Load() {
		return false
	}
	return h.hasExpiredDeferralLocked(nowMS)
}

// releaseExpiredDeferralsLocked moves up to maxRelease expired deferred entries
// back into the selectable index (maxRelease <= 0 drains all expired entries).
// Returns the earliest remaining deferral deadline clamped to >= 1 when any
// deferred entries remain, or 0 when deferredHeap is empty.
func (h *ReadyHub) releaseExpiredDeferralsLocked(nowMS int64, maxRelease int) int64 {
	released := 0
	resyncing := h.resyncing.Load()
	for h.hasExpiredDeferralLocked(nowMS) {
		if maxRelease > 0 && released >= maxRelease {
			break
		}
		if e := h.releaseDeferralLocked(); e != nil && !resyncing {
			h.wakeScopedForPointerLocked(e.ptr)
		}
		released++
	}
	if len(h.deferredHeap) > 0 {
		earliest := h.deferredHeap[0].confirmDeadlineMS
		if earliest <= 0 {
			return 1
		}
		return earliest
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

func (h *ReadyHub) entryWeightLocked(e *readyEntry) uint16 {
	w := h.entryPriorityLocked(e)
	if w == 0 {
		return 1
	}
	return w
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

// HasPointer reports whether ptr is currently resident in ReadyHub (either
// selectable or deferred).
func (h *ReadyHub) HasPointer(ptr queue.PointerKey) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.ready[ptr]
	return ok
}

// IndexedPriority returns the actual scheduling weight currently indexed inside
// ReadyHub's B+Tree / group structures for ptr (without re-evaluating live
// external priority resolvers). Returns (0, false) if ptr is not resident.
func (h *ReadyHub) IndexedPriority(ptr queue.PointerKey) (uint16, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.ready[ptr]
	if !ok {
		return 0, false
	}
	if e.isSelectable() {
		if e.treeWeight > 0 {
			return e.treeWeight, true
		}
		_, _, _, k4 := scopePathKeys(e.ptr.Scope)
		if g := h.l4Groups[k4]; g != nil && g.earliestWeight > 0 {
			return g.earliestWeight, true
		}
	}
	if e.priority > 0 {
		return e.priority, true
	}
	return queue.DefaultScopePriority, true
}

// PeekNextWakeMS inspects ReadyHub read-only (without mutating selectSeq,
// rotation queue, RNG state, or deferred entries) and returns (nowMS, true)
// when due work or an expired deferral is already ready at (nowMS, lookaheadMS),
// or (earliestWakeMS, false) with the earliest upcoming wake timestamp (0 if none).
func (h *ReadyHub) PeekNextWakeMS(nowMS, lookaheadMS int64) (int64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() || h.resyncing.Load() {
		return 0, false
	}
	cutoffMS := claimCutoffMS(nowMS, lookaheadMS)
	var earliest int64
	if minL1, hasAny := h.l1Tree.min(); hasAny {
		if minL1.minAtMS <= cutoffMS {
			return nowMS, true
		}
		earliest = wakeAtFromMinMS(minL1.minAtMS, lookaheadMS)
	}
	if len(h.deferredHeap) > 0 {
		top := h.deferredHeap[0]
		if top.confirmDeadlineMS <= nowMS {
			// Bounded O(1) scan over heap prefix when expired deferrals exist.
			limit := min(len(h.deferredHeap), 32)
			for i := range limit {
				d := h.deferredHeap[i]
				if d.confirmDeadlineMS > nowMS {
					dMS := d.confirmDeadlineMS
					if dMS <= 0 {
						dMS = 1
					}
					if earliest == 0 || dMS < earliest {
						earliest = dMS
					}
					continue
				}
				if d.awaitingConfirm || d.minAtMS <= cutoffMS {
					return nowMS, true
				}
				w := wakeAtFromMinMS(d.minAtMS, lookaheadMS)
				if earliest == 0 || w < earliest {
					earliest = w
				}
			}
			// If more deferrals exist beyond the inspected prefix, wake immediately
			// so SelectNext can drain expired deferrals and expose any due/nearer entries.
			if len(h.deferredHeap) > limit {
				return nowMS, true
			}
			if earliest == 0 {
				earliest = wakeAtFromMinMS(top.minAtMS, lookaheadMS)
			}
		} else {
			dMS := top.confirmDeadlineMS
			if dMS <= 0 {
				dMS = 1
			}
			if earliest == 0 || dMS < earliest {
				earliest = dMS
			}
		}
	}
	if extItem := h.nextExternalProbeAtMS.Load(); extItem > 0 {
		w := wakeAtFromMinMS(extItem, lookaheadMS)
		if w <= nowMS {
			return nowMS, true
		}
		if earliest == 0 || w < earliest {
			earliest = w
		}
	}
	if extConfirm := h.nextExternalConfirmAtMS.Load(); extConfirm > 0 {
		if extConfirm <= nowMS {
			return nowMS, true
		}
		if earliest == 0 || extConfirm < earliest {
			earliest = extConfirm
		}
	}
	return earliest, false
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
	return int(h.waitCountAtomic.Load())
}

func wakeAtFromMinMS(minAtMS, lookaheadMS int64) int64 {
	var nextWakeMS int64
	if lookaheadMS < 0 && minAtMS > math.MaxInt64+lookaheadMS {
		nextWakeMS = math.MaxInt64
	} else if lookaheadMS > 0 && minAtMS < math.MinInt64+lookaheadMS {
		nextWakeMS = 1
	} else {
		nextWakeMS = minAtMS - lookaheadMS
	}
	if nextWakeMS <= 0 {
		nextWakeMS = 1
	}
	return nextWakeMS
}

// SelectNext picks the next due ready pointer and returns the readiness
// version for ClaimWork. Every rotationDispatchInterval picks, when due
// candidates from rotating overflow probes are queued, SelectNext dispatches
// a live rotation candidate directly so overflowed scopes cannot starve under
// sustained load. Otherwise the first pick in each EarliestDuePickInterval
// cycle takes the earliest due bucket and the other picks perform O(log G)
// weighted random selection across all due L4 scopes via the weight-augmented
// B+Tree.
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

	earliestDeferralMS := h.releaseExpiredDeferralsLocked(nowMS, readyHubSelectDeferralReleaseBatch)
	cutoffMS := claimCutoffMS(nowMS, lookaheadMS)

	minL1, hasAny := h.l1Tree.min()
	if !hasAny || minL1.minAtMS > cutoffMS {
		var nextWakeMS int64
		if hasAny {
			nextWakeMS = wakeAtFromMinMS(minL1.minAtMS, lookaheadMS)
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
		e := minL1.earliestEntry()
		h.removeFromRotationQueueLocked(e)
		return e.ptr, h.entryPriorityLocked(e), 0, e.ver, true
	}

	if h.rotLen > 0 && h.rotationDispatchInterval > 0 && h.dispatchesSinceRotate >= h.rotationDispatchInterval {
		for h.rotLen > 0 {
			e := h.popRotationLocked()
			if e == nil {
				break
			}
			if cur, ok := h.ready[e.ptr]; !ok || cur != e || !e.isSelectable() {
				continue
			}
			if e.minAtMS <= cutoffMS {
				h.dispatchesSinceRotate = 0
				return e.ptr, h.entryPriorityLocked(e), 0, e.ver, true
			}
		}
	}

	var winL1 *l1ReadyGroup
	if h.l1Tree.len() == 1 {
		winL1 = minL1
	} else {
		dueW := h.l1Tree.prefixWeight(cutoffMS)
		winL1 = h.l1Tree.findByWeight(h.rng.Uint64N(dueW))
	}

	chosen := winL1.selectWeighted(cutoffMS, h.rng)
	h.removeFromRotationQueueLocked(chosen)
	return chosen.ptr, h.entryPriorityLocked(chosen), 0, chosen.ver, true
}

// HasDueWork reports whether ReadyHub currently has at least one selectable
// pointer due within lookaheadMS at nowMS (and is not closed or resyncing).
func (h *ReadyHub) HasDueWork(nowMS, lookaheadMS int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed.Load() || h.resyncing.Load() {
		return false
	}
	return h.hasDueWorkLocked(claimCutoffMS(nowMS, lookaheadMS))
}

// WakeOne wakes the oldest sleeping WaitForReady* caller, if any.
func (h *ReadyHub) WakeOne() {
	h.mu.Lock()
	h.wakeOneLocked()
	h.unlockAndNotify()
}

func (h *ReadyHub) hasPotentialWaiters() bool {
	if h.waitCountAtomic.Load() > 0 {
		return true
	}
	// When a wakeSink is registered (e.g., cluster's nodeQueueWakeHub), we must
	// still signal it so ClaimWorkNode callers in their Snapshot() -> Wait()
	// scan-to-park window observe the sequence bump and never miss a wake.
	return h.wakeSink.Load() != nil
}

// WakeOneIfDue wakes a single parked waiter (and signals any registered wakeSink)
// when force is true or ReadyHub currently has due selectable work, an expired
// deferral pending release, or a pending external overflow probe at
// (nowMS, lookaheadMS).
//
// When no local waiters are parked and no external waiters can be listening,
// WakeOneIfDue returns immediately without acquiring ReadyHub.mu. Otherwise it
// combines the readiness check and wake into a single ReadyHub.mu acquisition.
func (h *ReadyHub) WakeOneIfDue(nowMS, lookaheadMS int64, force bool) {
	if !h.hasPotentialWaiters() || h.closed.Load() || h.resyncing.Load() {
		return
	}
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() || h.resyncing.Load() || !h.hasPotentialWaiters() {
		return
	}
	if force ||
		h.hasDueWorkLocked(claimCutoffMS(nowMS, lookaheadMS)) ||
		h.hasExpiredDeferralLocked(nowMS) ||
		h.HasPendingExternalProbeAt(nowMS, lookaheadMS) {
		h.wakeOneLocked()
	}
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

// SeedColdReadyAtSyncGen behaves like SeedColdReady, fencing against any
// intervening SyncReady or EvictPointers since startSyncGen and returning the
// pointers admitted or confirmed as live in ReadyHub.
func (h *ReadyHub) SeedColdReadyAtSyncGen(events []queue.ReadyEvent, startSyncGen uint64) (seeded int, accepted []queue.PointerKey) {
	return h.seedOverflowReadyGuardedAccepted(events, seedOverflowGuard{
		rotateAdmit:  false,
		wakeOnFirst:  false,
		checkSyncGen: true,
		startSyncGen: startSyncGen,
	}, true)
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

// SeedOverflowReadyAtSyncGen behaves like SeedOverflowReady, fencing against
// any intervening SyncReady or EvictPointers since startSyncGen and returning
// the pointers admitted or confirmed as live in ReadyHub.
func (h *ReadyHub) SeedOverflowReadyAtSyncGen(
	events []queue.ReadyEvent,
	rotateAdmit bool,
	cutoffMS int64,
	startSyncGen uint64,
) (seeded int, accepted []queue.PointerKey) {
	return h.seedOverflowReadyGuardedAccepted(events, seedOverflowGuard{
		rotateAdmit:  rotateAdmit,
		wakeOnFirst:  rotateAdmit,
		cutoffMS:     cutoffMS,
		checkSyncGen: true,
		startSyncGen: startSyncGen,
	}, true)
}

type seedOverflowGuard struct {
	rotateAdmit   bool
	wakeOnFirst   bool
	cutoffMS      int64
	maxRotAdd     int
	checkEvictGen bool
	startEvictGen uint64
	checkPauseGen bool
	startPauseGen uint64
	checkSyncGen  bool
	startSyncGen  uint64
}

func (h *ReadyHub) seedOverflowReady(
	events []queue.ReadyEvent,
	rotateAdmit bool,
	cutoffMS int64,
	maxRotAdd int,
	checkEvictGen bool,
	startEvictGen uint64,
) int {
	return h.seedOverflowReadyGuarded(events, seedOverflowGuard{
		rotateAdmit:   rotateAdmit,
		wakeOnFirst:   rotateAdmit,
		cutoffMS:      cutoffMS,
		maxRotAdd:     maxRotAdd,
		checkEvictGen: checkEvictGen,
		startEvictGen: startEvictGen,
	})
}

func (h *ReadyHub) seedOverflowReadyGuarded(
	events []queue.ReadyEvent,
	opts seedOverflowGuard,
) int {
	seeded, _ := h.seedOverflowReadyGuardedAccepted(events, opts, false)
	return seeded
}

func (h *ReadyHub) seedOverflowReadyGuardedAccepted(
	events []queue.ReadyEvent,
	opts seedOverflowGuard,
	collectAccepted bool,
) (int, []queue.PointerKey) {
	if len(events) == 0 {
		return 0, nil
	}
	h.mu.Lock()
	defer h.unlockAndNotify()
	if h.closed.Load() || h.resyncing.Load() {
		return 0, nil
	}
	if opts.checkSyncGen && h.syncGen != opts.startSyncGen {
		return 0, nil
	}
	if opts.checkPauseGen && h.scopePauseGen != opts.startPauseGen {
		h.overflowed.Store(true)
		return 0, nil
	}
	rotCap := h.rotationQueueCap()
	maxRotAdd := opts.maxRotAdd
	if maxRotAdd <= 0 || maxRotAdd > rotCap {
		maxRotAdd = rotCap
	}
	intervenedEvict := opts.checkEvictGen && h.overflowEvictGen != opts.startEvictGen
	seeded := 0
	rotAdded := 0
	var accepted []queue.PointerKey
	if collectAccepted {
		accepted = make([]queue.PointerKey, 0, len(events))
	}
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
			if collectAccepted {
				accepted = append(accepted, ev.Pointer)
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
				// Discovery probes are hints: preserve Table/claim-owned
				// AwaitingConfirm while folding any earlier minAtMS or larger count.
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
				h.wakeScopedForPointerLocked(e.ptr)
				seeded++
			}
			// Do not re-queue entries that are already selectable in h.ready.
			continue
		}

		if h.isStaleAfterRemovalLocked(ev.Pointer, ev.EventSeq) {
			continue
		}
		if ev.AwaitingConfirm && intervenedEvict {
			// Skip inserting a potentially stale deferred probe snapshot after
			// an intervening cap eviction; keep overflowed set for a fresh probe.
			h.markOverflowedLocked(ev.MinAtMS, true, ev.ProvisionalLeaseUntilMS)
			continue
		}

		canRotate := opts.rotateAdmit && !ev.AwaitingConfirm && ev.MinAtMS <= opts.cutoffMS && h.rotLen < rotCap && rotAdded < maxRotAdd
		e, admitted := h.admitNewEntryLocked(ev, prio, canRotate, opts.cutoffMS, false)
		if !admitted {
			continue
		}
		if collectAccepted {
			accepted = append(accepted, ev.Pointer)
		}
		if ev.EventSeq > 0 {
			h.clearRemovedAuthSeqLocked(ev.Pointer)
		}
		if !e.awaitingConfirm {
			if canRotate && !e.inRotationQueue {
				h.enqueueRotationLocked(e)
				rotAdded++
			}
			h.wakeScopedForPointerLocked(e.ptr)
			seeded++
		}
	}
	if seeded > 1 || (opts.wakeOnFirst && seeded > 0) {
		h.wakeOneLocked()
	}
	return seeded, accepted
}

// ExternalGen returns a monotonically increasing counter bumped under h.mu on
// urgent external readiness transitions (such as NotifyExternalReady,
// ScopeUnpaused, bounded SyncReady, or cap-rejection on the initial overflow
// transition / with parked waiters / with no due groups) so ClaimWork avoids
// lost wakeups when probing overflowed or evicted ready pointers before parking.
func (h *ReadyHub) ExternalGen() uint64 {
	return h.externalGen.Load()
}

// HasUrgentExternalProbe reports whether an urgent Table-side readiness
// transition (such as NotifyExternalReady, ScopeUnpaused, bounded SyncReady,
// or a cap-rejection when ReadyHub had no due work or had parked waiters) has
// bumped externalGen since the last clean non-rotating external probe.
func (h *ReadyHub) HasUrgentExternalProbe() bool {
	return h.externalGen.Load() != h.probedExternalGen.Load()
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
	if nextAt := h.nextExternalProbeAtMS.Load(); nextAt > 0 && claimCutoffMS(nowMS, lookaheadMS) >= nextAt {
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
	h.waitCountAtomic.Store(int64(h.waitCount))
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
	h.waitCountAtomic.Store(int64(h.waitCount))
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
	h.wakeAllScopedLocked()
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
	if !h.resyncing.Load() && (h.hasDueWorkLocked(claimCutoffMS(nowMS, lookaheadMS)) || h.hasExpiredDeferralLocked(nowMS)) {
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

// Close permanently shuts down the ReadyHub and wakes all waiting goroutines.
func (h *ReadyHub) Close() {
	h.mu.Lock()
	if h.closed.Load() {
		h.unlockAndNotify()
		return
	}
	h.closed.Store(true)
	h.resyncing.Store(false)
	h.syncGen++
	h.cursorGen++
	if h.resyncDone != nil {
		close(h.resyncDone)
		h.resyncDone = nil
	}
	h.clearNeedsFloorLocked()
	h.clearNeedsFairLocked()
	h.clearBudgetActiveLocked()
	h.releaseAllNodeL1Locked()
	h.clearAllRemovedAuthSeqLocked()
	b := h.budget
	drained := h.budgetGranted.Swap(0)
	h.budget = nil
	h.wakeAllLocked()
	if b != nil {
		defer func() {
			if drained > 0 {
				b.ReturnCredits(drained)
			}
			b.Unregister(h)
		}()
	}
	h.unlockAndNotify()
}
