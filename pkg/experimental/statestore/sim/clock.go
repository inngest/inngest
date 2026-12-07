package sim

import (
	"container/heap"
	"math"
	"math/bits"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// Timer is a cancellable/resettable timer returned by Clock.
type Timer = sys.Timer

// Clock abstracts wall-clock and monotonic time so engine and cluster code run
// identically under real wall time and single-threaded discrete-event simulation.
type Clock = sys.Clock

// RealClock is the production Clock implementation backed by the OS clock.
type RealClock = sys.RealClock

// NewRealClock constructs a RealClock anchored at the current monotonic instant.
func NewRealClock() *RealClock {
	return sys.NewRealClock()
}

// SimClock is a deterministic discrete-event clock ordered strictly by
// (fireAtNS, seq). Advancing virtual time fires all scheduled events in exact
// total order without spawning goroutines or touching real wall time.
type SimClock struct {
	mu             sync.Mutex
	baseNS         int64
	monoNS         int64
	lastHookMonoNS int64
	nextSeq        uint64
	events         eventHeap
	nodes          map[string]*NodeClock
	advanceHooks   []func(time.Duration)
}

// OnAdvance registers a callback invoked whenever virtual time advances (in
// Advance, Step, or Drain), keeping external mocks like miniredis in lockstep.
func (c *SimClock) OnAdvance(fn func(time.Duration)) {
	if fn == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.advanceHooks = append(c.advanceHooks, fn)
}

// NewSimClock constructs a SimClock starting at start (defaults to 2026-01-01 UTC).
func NewSimClock(start time.Time) *SimClock {
	if start.IsZero() {
		start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return &SimClock{
		baseNS: start.UTC().UnixNano(),
		nodes:  make(map[string]*NodeClock),
	}
}

func (c *SimClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Unix(0, addSatInt64(c.baseNS, c.monoNS)).UTC()
}

func (c *SimClock) NowMS() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return addSatInt64(c.baseNS, c.monoNS) / int64(time.Millisecond)
}

func (c *SimClock) MonoNow() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Duration(c.monoNS)
}

func (c *SimClock) AfterFunc(d time.Duration, fn func()) Timer {
	return c.schedule(d, fn)
}

func (c *SimClock) schedule(d time.Duration, fn func()) *simTimer {
	if d < 0 {
		d = 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextSeq++
	ev := &simEvent{
		fireAtNS: addSatInt64(c.monoNS, int64(d)),
		seq:      c.nextSeq,
		fn:       fn,
		index:    -1,
	}
	heap.Push(&c.events, ev)
	return &simTimer{clock: c, ev: ev}
}

func (c *SimClock) scheduleNode(node *NodeClock, d time.Duration, fn func()) *simTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextSeq++
	ev := &simEvent{
		fireAtNS: node.computeFireAtNS(c.monoNS, d),
		seq:      c.nextSeq,
		fn:       fn,
		node:     node,
		index:    -1,
	}
	heap.Push(&c.events, ev)
	return &simTimer{clock: c, ev: ev}
}

// scheduleForNode schedules fn to fire after SimClock duration d (in global
// virtual time, unaffected by node oscillator drift), tagged with node so any
// active or subsequently injected OS pause on node defers delivery until the
// pause ends.
func (c *SimClock) scheduleForNode(node *NodeClock, d time.Duration, fn func()) *simTimer {
	if d < 0 {
		d = 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	fireAt := addSatInt64(c.monoNS, int64(d))
	if node != nil {
		if pauseUntil, paused := node.pauseUntilAt(fireAt); paused {
			fireAt = pauseUntil
		}
	}
	c.nextSeq++
	ev := &simEvent{
		fireAtNS: fireAt,
		seq:      c.nextSeq,
		fn:       fn,
		node:     node,
		index:    -1,
	}
	heap.Push(&c.events, ev)
	return &simTimer{clock: c, ev: ev}
}

// takeAdvanceHooksLocked snapshots hooks and returns the time delta since the
// last notification, advancing lastHookMonoNS. Caller must hold c.mu.
func (c *SimClock) takeAdvanceHooksLocked() (time.Duration, []func(time.Duration)) {
	delta := c.monoNS - c.lastHookMonoNS
	if delta <= 0 {
		return 0, nil
	}
	c.lastHookMonoNS = c.monoNS
	if len(c.advanceHooks) == 0 {
		return 0, nil
	}
	hooks := append([]func(time.Duration){}, c.advanceHooks...)
	return time.Duration(delta), hooks
}

func runAdvanceHooks(delta time.Duration, hooks []func(time.Duration)) {
	if delta <= 0 || len(hooks) == 0 {
		return
	}
	for _, h := range hooks {
		h(delta)
	}
}

// Pending returns the number of currently scheduled uncancelled events.
func (c *SimClock) Pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.events)
}

// Advance moves virtual time forward by d and fires every scheduled event whose
// fire time is <= target, in strict (fireAtNS, seq) order. Returns the number
// of events executed.
func (c *SimClock) Advance(d time.Duration) int {
	if d < 0 {
		return 0
	}
	c.mu.Lock()
	targetNS := addSatInt64(c.monoNS, int64(d))
	fired := 0
	for len(c.events) > 0 && c.events[0].fireAtNS <= targetNS {
		ev := heap.Pop(&c.events).(*simEvent)
		if ev.cancelled {
			continue
		}
		if ev.node != nil {
			checkNS := c.monoNS
			if ev.fireAtNS > checkNS {
				checkNS = ev.fireAtNS
			}
			if pauseUntil, paused := ev.node.pauseUntilAt(checkNS); paused {
				ev.fireAtNS = pauseUntil
				heap.Push(&c.events, ev)
				continue
			}
		}
		if ev.fireAtNS > c.monoNS {
			c.monoNS = ev.fireAtNS
		}
		hookDelta, hooks := c.takeAdvanceHooksLocked()
		fn := ev.fn
		c.mu.Unlock()
		runAdvanceHooks(hookDelta, hooks)
		if fn != nil {
			fn()
		}
		fired++
		c.mu.Lock()
	}
	if targetNS > c.monoNS {
		c.monoNS = targetNS
	}
	hookDelta, hooks := c.takeAdvanceHooksLocked()
	c.mu.Unlock()
	runAdvanceHooks(hookDelta, hooks)
	return fired
}

// Step advances virtual time to the next pending event and fires it.
// Returns false if no events are scheduled.
func (c *SimClock) Step() bool {
	c.mu.Lock()
	for len(c.events) > 0 {
		ev := heap.Pop(&c.events).(*simEvent)
		if ev.cancelled {
			continue
		}
		if ev.node != nil {
			checkNS := c.monoNS
			if ev.fireAtNS > checkNS {
				checkNS = ev.fireAtNS
			}
			if pauseUntil, paused := ev.node.pauseUntilAt(checkNS); paused {
				ev.fireAtNS = pauseUntil
				heap.Push(&c.events, ev)
				continue
			}
		}
		if ev.fireAtNS > c.monoNS {
			c.monoNS = ev.fireAtNS
		}
		hookDelta, hooks := c.takeAdvanceHooksLocked()
		fn := ev.fn
		c.mu.Unlock()
		runAdvanceHooks(hookDelta, hooks)
		if fn != nil {
			fn()
		}
		return true
	}
	c.mu.Unlock()
	return false
}

// Drain fires pending events until the queue is empty or maxSteps is reached.
func (c *SimClock) Drain(maxSteps int) int {
	fired := 0
	for fired < maxSteps && c.Step() {
		fired++
	}
	return fired
}

// ExistingNodeClock returns the per-node clock for nodeID if one was previously
// registered via NodeClock, or nil without creating one.
func (c *SimClock) ExistingNodeClock(nodeID string) *NodeClock {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nodes[nodeID]
}

// NodeClock returns (creating if needed) a per-node clock view over SimClock
// supporting independent wall-clock skew, monotonic drift, and OS-pause stalls.
func (c *SimClock) NodeClock(nodeID string) *NodeClock {
	c.mu.Lock()
	defer c.mu.Unlock()
	if nc, ok := c.nodes[nodeID]; ok {
		return nc
	}
	nc := &NodeClock{
		parent:       c,
		nodeID:       nodeID,
		driftAnchor:  c.monoNS,
		monoAtAnchor: c.monoNS,
	}
	c.nodes[nodeID] = nc
	return nc
}

// NodeClock is a per-node Clock view backed by a shared SimClock.
// It supports:
//   - wallSkew: simulates NTP skew (+15s/+40s) for Epochs[] testing
//   - driftPPM: simulates monotonic oscillator drift (±ε) for Primary Lease testing
//   - pauseUntilNS: simulates OS/hypervisor preemption stalls
type NodeClock struct {
	parent       *SimClock
	nodeID       string
	mu           sync.Mutex
	wallSkewNS   int64
	driftPPM     int64
	driftAnchor  int64
	monoAtAnchor int64
	pauseUntilNS int64
}

// SetWallSkew injects a wall-clock offset relative to SimClock.
func (n *NodeClock) SetWallSkew(skew time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.wallSkewNS = int64(skew)
}

// SetMonoDriftPPM sets a monotonic drift rate in parts-per-million
// (e.g., +10000 = +1% fast, -10000 = -1% slow). Preserves monotonicity.
func (n *NodeClock) SetMonoDriftPPM(ppm int64) {
	now := int64(n.parent.MonoNow())
	n.mu.Lock()
	defer n.mu.Unlock()
	n.monoAtAnchor = n.monoLocked(now)
	n.driftAnchor = now
	n.driftPPM = ppm
}

// InjectPause simulates an OS preemption pause lasting d from now.
// Timers scheduled on this NodeClock will not fire before the pause ends.
func (n *NodeClock) InjectPause(d time.Duration) {
	if d <= 0 {
		return
	}
	now := int64(n.parent.MonoNow())
	n.mu.Lock()
	defer n.mu.Unlock()
	until := addSatInt64(now, int64(d))
	if until > n.pauseUntilNS {
		n.pauseUntilNS = until
	}
}

// IsPaused reports whether this node is currently inside an injected OS pause.
func (n *NodeClock) IsPaused() bool {
	now := int64(n.parent.MonoNow())
	n.mu.Lock()
	defer n.mu.Unlock()
	return now < n.pauseUntilNS
}

// pauseUntilAt reports whether this node is paused at parentMonoNS and returns
// the SimClock instant when the pause ends. Acquires only n.mu so SimClock may
// safely call it while holding c.mu.
func (n *NodeClock) pauseUntilAt(parentMonoNS int64) (int64, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if parentMonoNS < n.pauseUntilNS {
		return n.pauseUntilNS, true
	}
	return 0, false
}

func (n *NodeClock) monoLocked(parentMonoNS int64) int64 {
	delta := parentMonoNS - n.driftAnchor
	if delta <= 0 {
		return n.monoAtAnchor
	}
	// Apply drift in ppm using 128-bit arithmetic while guaranteeing
	// non-decreasing monotonic time without int64 wrap-around.
	scale := 1_000_000 + n.driftPPM
	if scale <= 0 {
		return n.monoAtAnchor
	}
	adjusted := scaleDuration(delta, scale, 1_000_000)
	return addSatInt64(n.monoAtAnchor, adjusted)
}

func (n *NodeClock) computeFireAtNS(parentMono int64, d time.Duration) int64 {
	if d < 0 {
		d = 0
	}
	n.mu.Lock()
	// Convert node-local duration into SimClock duration accounting for drift
	// using 128-bit arithmetic to avoid int64 overflow on long durations.
	scale := 1_000_000 + n.driftPPM
	if scale <= 0 {
		scale = 1
	}
	realNS := scaleDuration(int64(d), 1_000_000, scale)
	fireAt := addSatInt64(parentMono, realNS)
	if fireAt < n.pauseUntilNS {
		fireAt = n.pauseUntilNS
	}
	n.mu.Unlock()
	return fireAt
}

func (n *NodeClock) Now() time.Time {
	n.parent.mu.Lock()
	base := addSatInt64(n.parent.baseNS, n.parent.monoNS)
	n.parent.mu.Unlock()

	n.mu.Lock()
	skew := n.wallSkewNS
	n.mu.Unlock()
	return time.Unix(0, addSatInt64(base, skew)).UTC()
}

func (n *NodeClock) NowMS() int64 {
	return n.Now().UnixMilli()
}

func (n *NodeClock) MonoNow() time.Duration {
	parentMono := int64(n.parent.MonoNow())
	n.mu.Lock()
	defer n.mu.Unlock()
	return time.Duration(n.monoLocked(parentMono))
}

func (n *NodeClock) AfterFunc(d time.Duration, fn func()) Timer {
	st := n.parent.scheduleNode(n, d, fn)
	return &nodeTimer{node: n, inner: st}
}

// scaleDuration computes floor(x * num / denom) using 128-bit unsigned
// arithmetic, clamping to math.MaxInt64 on overflow.
func scaleDuration(x, num, denom int64) int64 {
	if x <= 0 || num <= 0 || denom <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(x), uint64(num))
	d := uint64(denom)
	if hi >= d {
		return math.MaxInt64
	}
	q, _ := bits.Div64(hi, lo, d)
	if q > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(q)
}

func addSatInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

type nodeTimer struct {
	node  *NodeClock
	inner *simTimer
}

func (t *nodeTimer) Stop() bool {
	return t.inner.Stop()
}

func (t *nodeTimer) Reset(d time.Duration) bool {
	c := t.inner.clock
	c.mu.Lock()
	defer c.mu.Unlock()
	wasActive := !t.inner.ev.cancelled && t.inner.ev.index >= 0
	if wasActive {
		heap.Remove(&c.events, t.inner.ev.index)
	}
	c.nextSeq++
	t.inner.ev.cancelled = false
	t.inner.ev.fireAtNS = t.node.computeFireAtNS(c.monoNS, d)
	t.inner.ev.seq = c.nextSeq
	heap.Push(&c.events, t.inner.ev)
	return wasActive
}

type simTimer struct {
	clock *SimClock
	ev    *simEvent
}

func (t *simTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	if t.ev.cancelled || t.ev.index < 0 {
		return false
	}
	t.ev.cancelled = true
	heap.Remove(&t.clock.events, t.ev.index)
	return true
}

func (t *simTimer) Reset(d time.Duration) bool {
	if d < 0 {
		d = 0
	}
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	wasActive := !t.ev.cancelled && t.ev.index >= 0
	if wasActive {
		heap.Remove(&t.clock.events, t.ev.index)
	}
	t.clock.nextSeq++
	t.ev.cancelled = false
	t.ev.fireAtNS = addSatInt64(t.clock.monoNS, int64(d))
	t.ev.seq = t.clock.nextSeq
	heap.Push(&t.clock.events, t.ev)
	return wasActive
}

type simEvent struct {
	fireAtNS  int64
	seq       uint64
	fn        func()
	node      *NodeClock
	cancelled bool
	index     int
}

type eventHeap []*simEvent

func (h eventHeap) Len() int { return len(h) }
func (h eventHeap) Less(i, j int) bool {
	if h[i].fireAtNS != h[j].fireAtNS {
		return h[i].fireAtNS < h[j].fireAtNS
	}
	return h[i].seq < h[j].seq
}
func (h eventHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}
func (h *eventHeap) Push(x any) {
	ev := x.(*simEvent)
	ev.index = len(*h)
	*h = append(*h, ev)
}
func (h *eventHeap) Pop() any {
	old := *h
	n := len(old)
	ev := old[n-1]
	old[n-1] = nil
	ev.index = -1
	*h = old[:n-1]
	return ev
}
