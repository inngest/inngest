package sim

import (
	"errors"
	"sort"
	"sync"
	"time"
)

var (
	// ErrNodeNotFound is returned when sending to an unregistered node.
	ErrNodeNotFound = errors.New("sim: destination node not registered")
	// ErrNodeDead is returned when sending from or to a killed node.
	ErrNodeDead = errors.New("sim: node is dead")
	// ErrLinkPartitioned is returned when a directed link is partitioned.
	ErrLinkPartitioned = errors.New("sim: link partitioned")
)

// MessageHandler receives delivered messages on a simulated node.
type MessageHandler func(from string, streamID uint32, msg any)

type directedLink struct {
	from string
	to   string
}

type linkConfig struct {
	partitioned      bool
	stalled          bool
	hasDelayOverride bool
	baseDelay        time.Duration
	jitter           time.Duration
	dropRate         float64
	dupRate          float64
}

type streamKey struct {
	from     string
	to       string
	streamID uint32
}

type stalledPacket struct {
	from     string
	to       string
	streamID uint32
	msg      any
}

type simNode struct {
	id          string
	az          string
	alive       bool
	incarnation uint64
	handler     MessageHandler
}

// NetStats tracks deterministic network delivery and fault statistics.
type NetStats struct {
	Sent       int64
	Delivered  int64
	Dropped    int64
	Duplicated int64
	Stalled    int64
}

// SimNet is a single-threaded, seed-reproducible discrete-event message network
// backed by SimClock and SimRand.
//
// Unlike cluster.MemNetwork, SimNet supports:
//   - Directed asymmetric partitions (A->B blocked while B->A open)
//   - Per-stream FIFO delivery with cross-stream out-of-order jitter
//   - Zone/AZ-pair latency brownouts (for testing RF=1 circuit breakers)
//   - Seeded packet drops, duplicates, stalls, and abrupt node kills
type SimNet struct {
	mu    sync.Mutex
	clock *SimClock
	rng   *Rand

	defaultBase   time.Duration
	defaultJitter time.Duration
	silentDrops   bool

	nodes         map[string]*simNode
	links         map[directedLink]*linkConfig
	zoneDelays    map[directedLink][2]time.Duration // (azFrom, azTo) -> (base, jitter)
	streamLastDue map[streamKey]int64
	stalled       map[directedLink][]stalledPacket
	stats         NetStats
}

// NewSimNet constructs a deterministic network attached to clock and rng.
func NewSimNet(clock *SimClock, rng *Rand) *SimNet {
	if rng == nil {
		rng = NewRand(1)
	}
	return &SimNet{
		clock:         clock,
		rng:           rng,
		defaultBase:   200 * time.Microsecond,
		defaultJitter: 100 * time.Microsecond,
		nodes:         make(map[string]*simNode),
		links:         make(map[directedLink]*linkConfig),
		zoneDelays:    make(map[directedLink][2]time.Duration),
		streamLastDue: make(map[streamKey]int64),
		stalled:       make(map[directedLink][]stalledPacket),
	}
}

// SetSilentDrops toggles TCP-blackhole mode. When enabled, Send on a
// partitioned link or to a dead/unknown destination silently drops the packet
// and returns nil (so senders only discover failure via timeout). Defaults to
// false for backwards compatibility.
func (n *SimNet) SetSilentDrops(enabled bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.silentDrops = enabled
}

// RegisterNode registers a node in availability zone az with a delivery handler.
func (n *SimNet) RegisterNode(id, az string, handler MessageHandler) {
	n.mu.Lock()
	defer n.mu.Unlock()
	inc := uint64(1)
	if prev, ok := n.nodes[id]; ok {
		inc = prev.incarnation + 1
	}
	n.nodes[id] = &simNode{
		id:          id,
		az:          az,
		alive:       true,
		incarnation: inc,
		handler:     handler,
	}
}

// KillNode marks node dead so future sends from it fail and in-flight or future
// deliveries to it are dropped until RestartNode is called. Packets the node
// already emitted onto the wire before crashing can still reach live receivers.
func (n *SimNet) KillNode(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if nd, ok := n.nodes[id]; ok {
		nd.alive = false
		nd.incarnation++
	}
	for k := range n.stalled {
		if k.from == id || k.to == id {
			delete(n.stalled, k)
		}
	}
	for k, lc := range n.links {
		if k.from == id || k.to == id {
			lc.stalled = false
		}
	}
	for sk := range n.streamLastDue {
		if sk.from == id || sk.to == id {
			delete(n.streamLastDue, sk)
		}
	}
}

// RestartNode marks a killed node alive again with a fresh handler.
func (n *SimNet) RestartNode(id string, handler MessageHandler) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if nd, ok := n.nodes[id]; ok {
		nd.alive = true
		nd.incarnation++
		if handler != nil {
			nd.handler = handler
		}
	}
}

func (n *SimNet) linkLocked(from, to string) *linkConfig {
	k := directedLink{from: from, to: to}
	lc, ok := n.links[k]
	if !ok {
		lc = &linkConfig{}
		n.links[k] = lc
	}
	return lc
}

// PartitionOneWay blocks traffic from -> to while leaving to -> from unchanged.
func (n *SimNet) PartitionOneWay(from, to string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.linkLocked(from, to).partitioned = true
}

// HealOneWay restores traffic from -> to.
func (n *SimNet) HealOneWay(from, to string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.linkLocked(from, to).partitioned = false
}

// Partition symmetrically blocks traffic between a and b.
func (n *SimNet) Partition(a, b string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.linkLocked(a, b).partitioned = true
	n.linkLocked(b, a).partitioned = true
}

// Heal symmetrically restores traffic between a and b.
func (n *SimNet) Heal(a, b string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.linkLocked(a, b).partitioned = false
	n.linkLocked(b, a).partitioned = false
}

// Isolate partitions id from every other registered node.
func (n *SimNet) Isolate(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	peers := n.sortedNodeIDsLocked()
	for _, p := range peers {
		if p == id {
			continue
		}
		n.linkLocked(id, p).partitioned = true
		n.linkLocked(p, id).partitioned = true
	}
}

// Rejoin heals all partitions involving id.
func (n *SimNet) Rejoin(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	peers := n.sortedNodeIDsLocked()
	for _, p := range peers {
		if p == id {
			continue
		}
		n.linkLocked(id, p).partitioned = false
		n.linkLocked(p, id).partitioned = false
	}
}

// HealAll clears all partitions and stalls across the entire network.
func (n *SimNet) HealAll() {
	n.mu.Lock()
	defer n.mu.Unlock()
	links := make([]directedLink, 0, len(n.links))
	for k := range n.links {
		links = append(links, k)
	}
	sort.Slice(links, func(i, j int) bool {
		if links[i].from != links[j].from {
			return links[i].from < links[j].from
		}
		return links[i].to < links[j].to
	})
	var toFlush []stalledPacket
	for _, k := range links {
		lc := n.links[k]
		lc.partitioned = false
		if lc.stalled {
			lc.stalled = false
			toFlush = append(toFlush, n.stalled[k]...)
			delete(n.stalled, k)
		}
	}
	// Re-schedule flushed packets while holding n.mu so concurrent Send calls
	// cannot overtake buffered packets and break per-stream FIFO order.
	for _, pkt := range toFlush {
		_ = n.sendLocked(pkt.from, pkt.to, pkt.streamID, pkt.msg)
	}
}

// SetLinkDelay overrides latency (base + uniform [0, jitter]) on from -> to.
func (n *SimNet) SetLinkDelay(from, to string, base, jitter time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	lc := n.linkLocked(from, to)
	lc.hasDelayOverride = true
	lc.baseDelay = base
	lc.jitter = jitter
}

// SetZoneDelay sets cross-AZ latency between azFrom -> azTo (models AZ brownouts).
func (n *SimNet) SetZoneDelay(azFrom, azTo string, base, jitter time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.zoneDelays[directedLink{from: azFrom, to: azTo}] = [2]time.Duration{base, jitter}
}

// SetDropRate sets packet drop probability [0, 1] on from -> to.
func (n *SimNet) SetDropRate(from, to string, p float64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.linkLocked(from, to).dropRate = p
}

// SetDupRate sets packet duplication probability [0, 1] on from -> to.
func (n *SimNet) SetDupRate(from, to string, p float64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.linkLocked(from, to).dupRate = p
}

// StallLink buffers packets sent on from -> to until UnstallLink is called.
func (n *SimNet) StallLink(from, to string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.linkLocked(from, to).stalled = true
}

// UnstallLink releases buffered packets on from -> to in FIFO order.
func (n *SimNet) UnstallLink(from, to string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	k := directedLink{from: from, to: to}
	n.linkLocked(from, to).stalled = false
	pkts := n.stalled[k]
	delete(n.stalled, k)
	// Re-schedule stalled packets while holding n.mu so concurrent Send calls
	// cannot overtake buffered packets and break per-stream FIFO order.
	for _, pkt := range pkts {
		_ = n.sendLocked(pkt.from, pkt.to, pkt.streamID, pkt.msg)
	}
}

// Send schedules msg for deterministic delivery from -> to on streamID.
// Preserves FIFO ordering per (from, to, streamID) while allowing cross-stream
// reordering based on seeded link/zone jitter.
func (n *SimNet) Send(from, to string, streamID uint32, msg any) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.sendLocked(from, to, streamID, msg)
}

func (n *SimNet) sendLocked(from, to string, streamID uint32, msg any) error {
	src, okSrc := n.nodes[from]
	dst, okDst := n.nodes[to]
	if !okSrc {
		return ErrNodeNotFound
	}
	if !okDst {
		if n.silentDrops {
			n.stats.Dropped++
			if !src.alive {
				return ErrNodeDead
			}
			return nil
		}
		return ErrNodeNotFound
	}
	if !src.alive {
		n.stats.Dropped++
		return ErrNodeDead
	}
	if !dst.alive {
		n.stats.Dropped++
		if n.silentDrops {
			return nil
		}
		return ErrNodeDead
	}

	k := directedLink{from: from, to: to}
	lc := n.links[k]
	if lc != nil && lc.partitioned {
		n.stats.Dropped++
		if n.silentDrops {
			return nil
		}
		return ErrLinkPartitioned
	}
	if lc != nil && lc.stalled {
		n.stalled[k] = append(n.stalled[k], stalledPacket{
			from: from, to: to, streamID: streamID, msg: msg,
		})
		n.stats.Stalled++
		return nil
	}

	n.stats.Sent++
	if lc != nil && lc.dropRate > 0 && n.rng.Chance(lc.dropRate) {
		n.stats.Dropped++
		return nil
	}

	delay := n.computeDelayLocked(src, dst, lc)
	nowNS := int64(n.clock.MonoNow())
	dueNS := addSatInt64(nowNS, int64(delay))
	sk := streamKey{from: from, to: to, streamID: streamID}
	if last := n.streamLastDue[sk]; dueNS < last {
		dueNS = last
	}
	n.streamLastDue[sk] = dueNS
	deliverDelay := time.Duration(dueNS - nowNS)

	dup := lc != nil && lc.dupRate > 0 && n.rng.Chance(lc.dupRate)
	var dupDelay time.Duration
	if dup {
		n.stats.Duplicated++
		extra := n.rng.DurationRange(10*time.Microsecond, 2*time.Millisecond)
		// Saturating addition guarantees dupDueNS >= dueNS, and advancing
		// streamLastDue[sk] ensures subsequent messages on the same stream
		// never overtake the duplicate.
		dupDueNS := addSatInt64(dueNS, int64(extra))
		n.streamLastDue[sk] = dupDueNS
		dupDelay = time.Duration(dupDueNS - nowNS)
	}

	// Schedule under n.mu so concurrent senders preserve strict FIFO seq order
	// on SimClock. SimClock scheduling only locks clock.mu (and dst NodeClock.mu)
	// and never runs fn synchronously, keeping lock order strictly
	// SimNet.mu -> SimClock.mu -> NodeClock.mu.
	dstInc := dst.incarnation
	n.scheduleDeliverLocked(from, to, dstInc, streamID, msg, deliverDelay)
	if dup {
		n.scheduleDeliverLocked(from, to, dstInc, streamID, msg, dupDelay)
	}
	return nil
}

func (n *SimNet) scheduleDeliverLocked(from, to string, dstInc uint64, streamID uint32, msg any, delay time.Duration) {
	deliverFn := func() {
		n.mu.Lock()
		dst, okDst := n.nodes[to]
		if !okDst || !dst.alive || dst.incarnation != dstInc {
			n.stats.Dropped++
			n.mu.Unlock()
			return
		}
		if lc := n.links[directedLink{from: from, to: to}]; lc != nil && lc.partitioned {
			n.stats.Dropped++
			n.mu.Unlock()
			return
		}
		handler := dst.handler
		n.stats.Delivered++
		n.mu.Unlock()
		if handler != nil {
			handler(from, streamID, msg)
		}
	}
	if dstNC := n.clock.ExistingNodeClock(to); dstNC != nil {
		n.clock.scheduleForNode(dstNC, delay, deliverFn)
	} else {
		n.clock.AfterFunc(delay, deliverFn)
	}
}

func (n *SimNet) computeDelayLocked(src, dst *simNode, lc *linkConfig) time.Duration {
	base := n.defaultBase
	jitter := n.defaultJitter
	if zd, ok := n.zoneDelays[directedLink{from: src.az, to: dst.az}]; ok {
		base = zd[0]
		jitter = zd[1]
	}
	if lc != nil && lc.hasDelayOverride {
		base = lc.baseDelay
		jitter = lc.jitter
	}
	if base < 0 {
		base = 0
	}
	if jitter <= 0 {
		return base
	}
	return time.Duration(addSatInt64(int64(base), int64(n.rng.DurationRange(0, jitter))))
}

func (n *SimNet) sortedNodeIDsLocked() []string {
	ids := make([]string, 0, len(n.nodes))
	for id := range n.nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Stats returns deterministic network delivery counters.
func (n *SimNet) Stats() NetStats {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.stats
}
