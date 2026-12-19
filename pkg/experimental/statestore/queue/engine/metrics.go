package engine

import (
	"encoding/binary"
	"math"
	"math/bits"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// topKWindowMS is one half of the rotating cur/prev rolling window (5m),
	// yielding a 5-10 minute effective rolling window.
	topKWindowMS int64 = int64(5 * time.Minute / time.Millisecond)

	// telemetryTopKCap is the fixed Space-Saving capacity per rolling sketch.
	telemetryTopKCap = 64

	defaultTopN = 20
	maxTopN     = 100

	maxTelemetryScopes = 1024

	// telemetryShardCount partitions hot-path scope/group telemetry across 16
	// independent shards hashed by Scope.L4 to eliminate single-mutex
	// contention on Enqueue/ClaimBatch/Ack/CommitLease. Global capacity caps
	// (maxSketchGroups, maxTelemetryScopes) are enforced across all shards via
	// atomic counters + non-blocking cross-shard TryLock() eviction so skewed
	// or zero-L4 workloads retain full capacity.
	telemetryShardCount = 16
	telemetryShardMask  = telemetryShardCount - 1
)

func tryReserveSlot(counter *atomic.Int64, limit int64) bool {
	for {
		cur := counter.Load()
		if cur >= limit {
			return false
		}
		if counter.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func telemetryShardIndex(l4 [16]byte) int {
	h := binary.LittleEndian.Uint64(l4[:8]) ^ (binary.LittleEndian.Uint64(l4[8:]) * 0x9e3779b97f4a7c15)
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	h ^= h >> 31
	return int(h & telemetryShardMask)
}

func computeDerived(m *queue.LittlesLawMetrics, windowSec float64) {
	m.TotalWIP = m.BacklogSize + m.InProgCount
	if windowSec <= 0 {
		windowSec = 1.0
	}
	m.ArrivalRate = float64(m.EnqueueCount) / windowSec
	m.DispatchRate = float64(m.ClaimCount) / windowSec
	m.CompletionRate = float64(m.AckCount) / windowSec
	m.ScavengeRate = float64(m.ScavengeCount) / windowSec

	if m.ClaimCount > 0 {
		m.MeanSystemWaitMS = float64(m.SumSystemWaitMS) / float64(m.ClaimCount)
		m.MeanSojournWaitMS = float64(m.SumSojournWaitMS) / float64(m.ClaimCount)
		m.MeanQueueWaitMS = float64(m.SumQueueWaitMS) / float64(m.ClaimCount)
	}
	if m.AckCount > 0 {
		m.MeanExecTimeMS = float64(m.SumExecTimeMS) / float64(m.AckCount)
	}

	if m.ArrivalRate > 0 {
		m.ImpliedQueueWaitSec = float64(m.BacklogSize) / m.ArrivalRate
		m.ImpliedTotalResidenceSec = float64(m.TotalWIP) / m.ArrivalRate
	}
	if m.CompletionRate > 0 {
		m.ImpliedWIPTimeSec = float64(m.InProgCount) / m.CompletionRate
		m.EstDrainSec = float64(m.BacklogSize) / m.CompletionRate
		m.SaturationRatio = m.ArrivalRate / m.CompletionRate
	}
	obsResidenceSec := (m.MeanQueueWaitMS + m.MeanExecTimeMS) / 1000.0
	m.LittlesLawDrift = float64(m.TotalWIP) - m.ArrivalRate*obsResidenceSec
}

// ============================================================================
// Internal Fixed-Capacity Rolling Space-Saving & Telemetry State
// ============================================================================

type envScopeKey struct {
	L1 [16]byte
	L2 [16]byte
}

type ssTrafficEntry[K comparable] struct {
	key       K
	ops       int64
	opsErr    int64
	samples   int64
	enqueues  int64
	claims    int64
	acks      int64
	scavenges int64
	parks     int64
}

type ssTraffic[K comparable] struct {
	entries [telemetryTopKCap]ssTrafficEntry[K]
	n       int
}

func (s *ssTraffic[K]) reset() {
	clear(s.entries[:s.n])
	s.n = 0
}

func (s *ssTraffic[K]) add(key K, enq, clm, ack, scav, park int64) {
	delta := enq + clm + ack + scav + park
	if delta <= 0 {
		delta = 1
	}
	for i := 0; i < s.n; i++ {
		if s.entries[i].key == key {
			s.entries[i].ops += delta
			s.entries[i].samples++
			s.entries[i].enqueues += enq
			s.entries[i].claims += clm
			s.entries[i].acks += ack
			s.entries[i].scavenges += scav
			s.entries[i].parks += park
			return
		}
	}
	if s.n < telemetryTopKCap {
		s.entries[s.n] = ssTrafficEntry[K]{
			key:       key,
			ops:       delta,
			samples:   1,
			enqueues:  enq,
			claims:    clm,
			acks:      ack,
			scavenges: scav,
			parks:     park,
		}
		s.n++
		return
	}
	minIdx := 0
	for i := 1; i < telemetryTopKCap; i++ {
		if s.entries[i].ops < s.entries[minIdx].ops {
			minIdx = i
		}
	}
	inherited := s.entries[minIdx].ops
	s.entries[minIdx] = ssTrafficEntry[K]{
		key:       key,
		ops:       inherited + delta,
		opsErr:    inherited,
		samples:   1,
		enqueues:  enq,
		claims:    clm,
		acks:      ack,
		scavenges: scav,
		parks:     park,
	}
}

type ssClientEntry struct {
	clientID          string
	ops               int64
	opsErr            int64
	samples           int64
	confirmedDeaths   int64
	provisionalDeaths int64
	staleRejects      int64
}

type ssClientTraffic struct {
	entries [telemetryTopKCap]ssClientEntry
	n       int
}

func (s *ssClientTraffic) reset() {
	clear(s.entries[:s.n])
	s.n = 0
}

func (s *ssClientTraffic) add(clientID string, conf, prov, stale int64) {
	if clientID == "" {
		return
	}
	delta := conf + prov + stale
	if delta <= 0 {
		return
	}
	for i := 0; i < s.n; i++ {
		if s.entries[i].clientID == clientID {
			s.entries[i].ops += delta
			s.entries[i].samples++
			s.entries[i].confirmedDeaths += conf
			s.entries[i].provisionalDeaths += prov
			s.entries[i].staleRejects += stale
			return
		}
	}
	if s.n < telemetryTopKCap {
		s.entries[s.n] = ssClientEntry{
			clientID:          clientID,
			ops:               delta,
			samples:           1,
			confirmedDeaths:   conf,
			provisionalDeaths: prov,
			staleRejects:      stale,
		}
		s.n++
		return
	}
	minIdx := 0
	for i := 1; i < telemetryTopKCap; i++ {
		if s.entries[i].ops < s.entries[minIdx].ops {
			minIdx = i
		}
	}
	inherited := s.entries[minIdx].ops
	s.entries[minIdx] = ssClientEntry{
		clientID:          clientID,
		ops:               inherited + delta,
		opsErr:            inherited,
		samples:           1,
		confirmedDeaths:   conf,
		provisionalDeaths: prov,
		staleRejects:      stale,
	}
}

type littlesAccum struct {
	scope            queue.ScopePath
	latency          *queue.ScopeLatency
	enqueues         int64
	claims           int64
	acks             int64
	scavenges        int64
	sumSystemWaitMS  int64
	sumSojournWaitMS int64
	sumQueueWaitMS   int64
	sumExecTimeMS    int64
	prev             *littlesAccum
	next             *littlesAccum
}

type littlesLRU struct {
	head *littlesAccum
	tail *littlesAccum
}

func (l *littlesLRU) unlink(a *littlesAccum) {
	if a.prev != nil {
		a.prev.next = a.next
	} else if l.head == a {
		l.head = a.next
	}
	if a.next != nil {
		a.next.prev = a.prev
	} else if l.tail == a {
		l.tail = a.prev
	}
	a.prev = nil
	a.next = nil
}

func (l *littlesLRU) pushFront(a *littlesAccum) {
	a.prev = nil
	a.next = l.head
	if l.head != nil {
		l.head.prev = a
	} else {
		l.tail = a
	}
	l.head = a
}

func (l *littlesLRU) moveToFront(a *littlesAccum) {
	if l.head == a {
		return
	}
	l.unlink(a)
	l.pushFront(a)
}

func (l *littlesLRU) reset() {
	l.head = nil
	l.tail = nil
}

type telemetryHalfWindow struct {
	hll            HLL
	accounts       ssTraffic[[16]byte]
	envs           ssTraffic[envScopeKey]
	funcs          ssTraffic[queue.ScopePath]
	hotKeys        ssTraffic[queue.PointerKey]
	sysLat         [16]int64
	sojLat         [16]int64
	execDur        [16]int64
	envLL          map[envScopeKey]*littlesAccum
	envLRU         littlesLRU
	funcLL         map[queue.ScopePath]*littlesAccum
	funcLRU        littlesLRU
	latencyEvicted bool
}

func newTelemetryHalfWindow() *telemetryHalfWindow {
	return &telemetryHalfWindow{
		envLL:  make(map[envScopeKey]*littlesAccum),
		funcLL: make(map[queue.ScopePath]*littlesAccum),
	}
}

func (w *telemetryHalfWindow) reset() {
	clear(w.hll.Regs[:])
	w.accounts.reset()
	w.envs.reset()
	w.funcs.reset()
	w.hotKeys.reset()
	clear(w.sysLat[:])
	clear(w.sojLat[:])
	clear(w.execDur[:])
	clear(w.envLL)
	w.envLRU.reset()
	clear(w.funcLL)
	w.funcLRU.reset()
	w.latencyEvicted = false
}

func (w *telemetryHalfWindow) evictEnvTailLocked() *littlesAccum {
	victim := w.envLRU.tail
	if victim == nil {
		return nil
	}
	w.envLRU.unlink(victim)
	delete(w.envLL, envScopeKey{L1: victim.scope.L1, L2: victim.scope.L2})
	*victim = littlesAccum{}
	return victim
}

func (w *telemetryHalfWindow) evictFuncTailLocked() *littlesAccum {
	a := w.funcLRU.tail
	if a == nil {
		return nil
	}
	w.funcLRU.unlink(a)
	delete(w.funcLL, a.scope)
	if a.latency != nil {
		if a.claims > 0 || a.acks > 0 {
			w.latencyEvicted = true
		}
		*a.latency = queue.ScopeLatency{}
	}
	*a = littlesAccum{latency: a.latency}
	return a
}

func (s *telemetryShard) envAccumLocked(tt *telemetryTracker, sc queue.ScopePath) *littlesAccum {
	w := s.cur
	k := envScopeKey{L1: sc.L1, L2: sc.L2}
	if a, ok := w.envLL[k]; ok {
		w.envLRU.moveToFront(a)
		return a
	}
	var a *littlesAccum
	if tryReserveSlot(&tt.totalCurEnvScopes, maxTelemetryScopes) {
		a = &littlesAccum{}
	} else if victim := w.evictEnvTailLocked(); victim != nil {
		a = victim
	} else {
		for off := 1; off < telemetryShardCount; off++ {
			other := &tt.shards[(s.idx+off)&telemetryShardMask]
			if !other.mu.TryLock() {
				continue
			}
			if other.cur != nil {
				a = other.cur.evictEnvTailLocked()
			}
			other.mu.Unlock()
			if a != nil {
				break
			}
		}
		if a == nil {
			return nil
		}
	}
	a.scope = queue.ScopePath{L1: sc.L1, L2: sc.L2}
	w.envLL[k] = a
	w.envLRU.pushFront(a)
	return a
}

func (s *telemetryShard) funcAccumLocked(tt *telemetryTracker, sc queue.ScopePath) *littlesAccum {
	w := s.cur
	if a, ok := w.funcLL[sc]; ok {
		w.funcLRU.moveToFront(a)
		return a
	}
	var a *littlesAccum
	if tryReserveSlot(&tt.totalCurFuncScopes, maxTelemetryScopes) {
		a = &littlesAccum{}
	} else if victim := w.evictFuncTailLocked(); victim != nil {
		a = victim
	} else {
		for off := 1; off < telemetryShardCount; off++ {
			other := &tt.shards[(s.idx+off)&telemetryShardMask]
			if !other.mu.TryLock() {
				continue
			}
			if other.cur != nil {
				a = other.cur.evictFuncTailLocked()
			}
			other.mu.Unlock()
			if a != nil {
				break
			}
		}
		if a == nil {
			return nil
		}
	}
	a.scope = sc
	w.funcLL[sc] = a
	w.funcLRU.pushFront(a)
	return a
}

// log16Bin maps a non-negative integer value into a 16-bin log2 histogram:
//
//	bin 0: <=1, bin 1: 2, bin 2: 3..4, bin 3: 5..8, ..., bin 15: >= 16385.
func log16Bin(v int64) int {
	if v <= 1 {
		return 0
	}
	b := bits.Len64(uint64(v - 1))
	if b >= 16 {
		return 15
	}
	return b
}

type trackedClient struct {
	key               clientKey
	confirmedDeaths   uint64
	provisionalDeaths uint64
	staleTokenRejects uint64
	activeLeases      int64
	lastDeathAtMS     int64

	// Intrusive idle-only LRU list (linked iff activeLeases <= 0).
	// idleClientHead = MRU idle, idleClientTail = LRU idle (O(1) eviction victim).
	idlePrev *trackedClient
	idleNext *trackedClient
	inIdle   bool
}

// telemetryShard holds the per-L4-shard rolling windows, histograms, Little's
// Law accumulators, and per-group sketches under its own leaf mutex.
type telemetryShard struct {
	idx        int
	mu         sync.Mutex
	cur        *telemetryHalfWindow
	prev       *telemetryHalfWindow
	curStartMS int64
	hasPrev    bool

	// Per-GroupScope (L4) observability sketches assigned to this shard;
	// global cap maxSketchGroups is enforced via tt.totalGroups + O(1)
	// intrusive LRU eviction of idle (backlog <= 0) groups.
	groups         map[[16]byte]*groupSketch
	idleGroupHead  *groupSketch
	idleGroupTail  *groupSketch
	idleGroupCount int

	_ [64]byte // pad to avoid false sharing across adjacent shard mutexes
}

func (s *telemetryShard) ensureWindowsLocked() {
	if s.cur == nil {
		s.cur = newTelemetryHalfWindow()
		s.prev = newTelemetryHalfWindow()
	}
}

func (s *telemetryShard) ensureGroupsLocked() {
	if s.groups == nil {
		s.groups = make(map[[16]byte]*groupSketch)
	}
}

// telemetryTracker maintains all pure-DRAM observability state (rolling 5-10m
// half-window sketches, latency histograms, Little's Law accumulators, per-L4
// group sketches, and client death/zombie state). Scope and group telemetry is
// sharded 16-way by Scope.L4 so hot-path Enqueue/Claim/Ack writers never
// contend on a single tracker mutex; client death/active-lease state lives
// under its own leaf mutex clientMu.
//
// Lock order: t.cmu -> applyMu -> {shards[i].mu (one at a time; cross-shard
// eviction uses non-blocking TryLock), clientMu}.
// Hot-path Record* methods lock only one shard (or clientMu), never applyMu.
type telemetryTracker struct {
	baseStartMS        atomic.Int64
	totalGroups        atomic.Int64
	totalIdleGroups    atomic.Int64
	totalCurEnvScopes  atomic.Int64
	totalCurFuncScopes atomic.Int64
	shards             [telemetryShardCount]telemetryShard

	// applyMu serializes unlockCommit / bufferTelemetryLocked apply replays
	// and Clear() so bucket depth and client lease deltas are applied in strict
	// commit order and t.applyTelemSpare handoff stays race-free without
	// contending with foreground RecordEnqueue / RecordClaimBatch / RecordAck.
	applyMu sync.Mutex

	// Per-client death, provisional expiry, and zombie rejection telemetry,
	// bounded to maxTrackedClients via O(1) intrusive LRU eviction of idle
	// (activeLeases <= 0) entries, keyed by fixed-size clientKey (0 allocs).
	clientMu           sync.Mutex
	clientCur          ssClientTraffic
	clientPrev         ssClientTraffic
	clientCurStartMS   int64
	clientHasPrev      bool
	topDead            SpaceSavingTopK
	topProvisionalDead SpaceSavingTopK
	topZombie          SpaceSavingTopK
	clients            map[clientKey]*trackedClient
	idleClientHead     *trackedClient
	idleClientTail     *trackedClient
}

func newTelemetryTracker() *telemetryTracker {
	tt := &telemetryTracker{
		clients: make(map[clientKey]*trackedClient),
	}
	for i := range tt.shards {
		tt.shards[i].idx = i
	}
	return tt
}

func (tt *telemetryTracker) shardOf(l4 [16]byte) *telemetryShard {
	return &tt.shards[telemetryShardIndex(l4)]
}

func (tt *telemetryTracker) groupCount() int {
	total := 0
	for i := range tt.shards {
		s := &tt.shards[i]
		s.mu.Lock()
		total += len(s.groups)
		s.mu.Unlock()
	}
	return total
}

func (tt *telemetryTracker) curScopeCounts() (envCount, funcCount int) {
	for i := range tt.shards {
		s := &tt.shards[i]
		s.mu.Lock()
		if s.cur != nil {
			envCount += len(s.cur.envLL)
			funcCount += len(s.cur.funcLL)
		}
		s.mu.Unlock()
	}
	return envCount, funcCount
}

func (s *telemetryShard) unlinkIdleGroupLocked(tt *telemetryTracker, gs *groupSketch) {
	if !gs.inIdle {
		return
	}
	if gs.idlePrev != nil {
		gs.idlePrev.idleNext = gs.idleNext
	} else if s.idleGroupHead == gs {
		s.idleGroupHead = gs.idleNext
	}
	if gs.idleNext != nil {
		gs.idleNext.idlePrev = gs.idlePrev
	} else if s.idleGroupTail == gs {
		s.idleGroupTail = gs.idlePrev
	}
	gs.idlePrev = nil
	gs.idleNext = nil
	gs.inIdle = false
	s.idleGroupCount--
	tt.totalIdleGroups.Add(-1)
}

func (s *telemetryShard) pushFrontIdleGroupLocked(tt *telemetryTracker, gs *groupSketch) {
	if gs.inIdle {
		return
	}
	gs.idlePrev = nil
	gs.idleNext = s.idleGroupHead
	if s.idleGroupHead != nil {
		s.idleGroupHead.idlePrev = gs
	} else {
		s.idleGroupTail = gs
	}
	s.idleGroupHead = gs
	gs.inIdle = true
	s.idleGroupCount++
	tt.totalIdleGroups.Add(1)
}

func (s *telemetryShard) moveIdleGroupToFrontLocked(tt *telemetryTracker, gs *groupSketch) {
	if !gs.inIdle || s.idleGroupHead == gs {
		return
	}
	s.unlinkIdleGroupLocked(tt, gs)
	s.pushFrontIdleGroupLocked(tt, gs)
}

func (s *telemetryShard) getOrCreateGroupLocked(tt *telemetryTracker, scope [16]byte) *groupSketch {
	s.ensureGroupsLocked()
	if gs, ok := s.groups[scope]; ok {
		if gs.inIdle {
			s.moveIdleGroupToFrontLocked(tt, gs)
		}
		return gs
	}
	var gs *groupSketch
	if tryReserveSlot(&tt.totalGroups, maxSketchGroups) {
		gs = &groupSketch{scope: scope}
	} else if victim := s.idleGroupTail; victim != nil {
		// O(1) eviction of least-recently-used idle (backlog <= 0) group sketch
		// on the local shard, reusing the ~8.5 KiB struct in-place.
		s.unlinkIdleGroupLocked(tt, victim)
		delete(s.groups, victim.scope)
		*victim = groupSketch{scope: scope}
		gs = victim
	} else if tt.totalIdleGroups.Load() > 0 {
		// Reclaim an idle group from another shard using non-blocking TryLock
		// (guaranteed deadlock-free), reusing the ~8.5 KiB struct in-place.
		for off := 1; off < telemetryShardCount; off++ {
			other := &tt.shards[(s.idx+off)&telemetryShardMask]
			if !other.mu.TryLock() {
				continue
			}
			victim := other.idleGroupTail
			if victim != nil {
				other.unlinkIdleGroupLocked(tt, victim)
				delete(other.groups, victim.scope)
			}
			other.mu.Unlock()
			if victim != nil {
				*victim = groupSketch{scope: scope}
				gs = victim
				break
			}
		}
		if gs == nil {
			return nil
		}
	} else {
		return nil
	}
	s.groups[scope] = gs
	s.pushFrontIdleGroupLocked(tt, gs)
	return gs
}

func (tt *telemetryTracker) unlinkIdleClientLocked(ent *trackedClient) {
	if !ent.inIdle {
		return
	}
	if ent.idlePrev != nil {
		ent.idlePrev.idleNext = ent.idleNext
	} else if tt.idleClientHead == ent {
		tt.idleClientHead = ent.idleNext
	}
	if ent.idleNext != nil {
		ent.idleNext.idlePrev = ent.idlePrev
	} else if tt.idleClientTail == ent {
		tt.idleClientTail = ent.idlePrev
	}
	ent.idlePrev = nil
	ent.idleNext = nil
	ent.inIdle = false
}

func (tt *telemetryTracker) pushFrontIdleClientLocked(ent *trackedClient) {
	if ent.inIdle {
		return
	}
	ent.idlePrev = nil
	ent.idleNext = tt.idleClientHead
	if tt.idleClientHead != nil {
		tt.idleClientHead.idlePrev = ent
	} else {
		tt.idleClientTail = ent
	}
	tt.idleClientHead = ent
	ent.inIdle = true
}

func (tt *telemetryTracker) moveIdleClientToFrontLocked(ent *trackedClient) {
	if !ent.inIdle || tt.idleClientHead == ent {
		return
	}
	tt.unlinkIdleClientLocked(ent)
	tt.pushFrontIdleClientLocked(ent)
}

func (tt *telemetryTracker) getOrCreateClientLocked(key clientKey) *trackedClient {
	if ent, ok := tt.clients[key]; ok {
		if ent.inIdle {
			tt.moveIdleClientToFrontLocked(ent)
		}
		return ent
	}
	var ent *trackedClient
	if len(tt.clients) >= maxTrackedClients {
		// O(1) eviction of least-recently-used idle (activeLeases <= 0) client,
		// reusing the struct in-place with zero allocations.
		victim := tt.idleClientTail
		if victim == nil {
			return nil
		}
		tt.unlinkIdleClientLocked(victim)
		delete(tt.clients, victim.key)
		*victim = trackedClient{key: key}
		ent = victim
	} else {
		ent = &trackedClient{key: key}
	}
	tt.clients[key] = ent
	tt.pushFrontIdleClientLocked(ent)
	return ent
}

func (s *telemetryShard) updateBucketDepthLocked(tt *telemetryTracker, scope [16]byte, oldDepth, newDepth int64) {
	if oldDepth == newDepth {
		return
	}
	gs, ok := s.groups[scope]
	if !ok {
		if newDepth <= 0 {
			return
		}
		if tt.totalGroups.Load() >= maxSketchGroups && tt.totalIdleGroups.Load() <= 0 {
			return
		}
		gs = s.getOrCreateGroupLocked(tt, scope)
		if gs == nil {
			return
		}
		gs.hist.UpdateDepth(0, newDepth)
		gs.backlog = newDepth
		if gs.backlog > 0 {
			s.unlinkIdleGroupLocked(tt, gs)
		}
		return
	}
	prevBacklog := gs.backlog
	gs.hist.UpdateDepth(oldDepth, newDepth)
	gs.backlog += newDepth - oldDepth
	if gs.backlog < 0 {
		gs.backlog = 0
	}
	if prevBacklog <= 0 && gs.backlog > 0 {
		s.unlinkIdleGroupLocked(tt, gs)
	} else if prevBacklog > 0 && gs.backlog <= 0 {
		s.pushFrontIdleGroupLocked(tt, gs)
	} else if gs.backlog <= 0 {
		s.moveIdleGroupToFrontLocked(tt, gs)
	}
}

func (tt *telemetryTracker) adjustClientActiveLocked(key clientKey, delta int64) {
	if key.isEmpty() || delta == 0 {
		return
	}
	ent, ok := tt.clients[key]
	if !ok {
		if delta < 0 {
			return
		}
		if len(tt.clients) >= maxTrackedClients && tt.idleClientTail == nil {
			return
		}
		ent = tt.getOrCreateClientLocked(key)
		if ent == nil {
			return
		}
	}
	prevActive := ent.activeLeases
	ent.activeLeases += delta
	if ent.activeLeases < 0 {
		ent.activeLeases = 0
	}
	if prevActive <= 0 && ent.activeLeases > 0 {
		tt.unlinkIdleClientLocked(ent)
	} else if prevActive > 0 && ent.activeLeases <= 0 {
		tt.pushFrontIdleClientLocked(ent)
	} else if ent.activeLeases <= 0 {
		tt.moveIdleClientToFrontLocked(ent)
	}
}

func (s *telemetryShard) recordEnqueueLocked(tt *telemetryTracker, ptr queue.PointerKey, keyHash uint64, keySample []byte) {
	w := s.cur
	w.hll.AddHash(keyHash)
	w.accounts.add(ptr.Scope.L1, 1, 0, 0, 0, 0)
	w.envs.add(envScopeKey{L1: ptr.Scope.L1, L2: ptr.Scope.L2}, 1, 0, 0, 0, 0)
	w.funcs.add(ptr.Scope, 1, 0, 0, 0, 0)
	w.hotKeys.add(ptr, 1, 0, 0, 0, 0)
	if a := s.envAccumLocked(tt, ptr.Scope); a != nil {
		a.enqueues++
	}
	if a := s.funcAccumLocked(tt, ptr.Scope); a != nil {
		a.enqueues++
	}
	if gs := s.getOrCreateGroupLocked(tt, ptr.Scope.L4); gs != nil {
		if gs.hll.addHashChanged(keyHash) {
			gs.hllGen++
			gs.estDirty = true
		}
		gs.topK.Observe(keyHash, keySample, 1)
		gs.totalObserved++
	}
}

func (s *telemetryShard) recordClaimLocked(tt *telemetryTracker, ptr queue.PointerKey, sysLatMS, sojLatMS int64) {
	if sysLatMS < 0 {
		sysLatMS = 0
	}
	if sojLatMS < 0 {
		sojLatMS = 0
	}
	qWait := sysLatMS + sojLatMS
	if qWait < 0 {
		qWait = math.MaxInt64
	}

	w := s.cur
	w.accounts.add(ptr.Scope.L1, 0, 1, 0, 0, 0)
	w.envs.add(envScopeKey{L1: ptr.Scope.L1, L2: ptr.Scope.L2}, 0, 1, 0, 0, 0)
	w.funcs.add(ptr.Scope, 0, 1, 0, 0, 0)
	w.hotKeys.add(ptr, 0, 1, 0, 0, 0)
	w.sysLat[log16Bin(sysLatMS)]++
	w.sojLat[log16Bin(sojLatMS)]++
	if a := s.envAccumLocked(tt, ptr.Scope); a != nil {
		a.claims++
		a.sumSystemWaitMS += sysLatMS
		a.sumSojournWaitMS += sojLatMS
		a.sumQueueWaitMS += qWait
	}
	if a := s.funcAccumLocked(tt, ptr.Scope); a != nil {
		a.claims++
		a.sumSystemWaitMS += sysLatMS
		a.sumSojournWaitMS += sojLatMS
		a.sumQueueWaitMS += qWait
		l := a.timings()
		l.SystemWait.Observe(millisecondsToUS(sysLatMS))
		l.SojournWait.Observe(millisecondsToUS(sojLatMS))
		l.QueueWait.Observe(millisecondsToUS(qWait))
	}
}

func (s *telemetryShard) recordAckLocked(tt *telemetryTracker, ptr queue.PointerKey, execDurMS int64) {
	if execDurMS < 0 {
		execDurMS = 0
	}
	w := s.cur
	w.accounts.add(ptr.Scope.L1, 0, 0, 1, 0, 0)
	w.envs.add(envScopeKey{L1: ptr.Scope.L1, L2: ptr.Scope.L2}, 0, 0, 1, 0, 0)
	w.funcs.add(ptr.Scope, 0, 0, 1, 0, 0)
	w.hotKeys.add(ptr, 0, 0, 1, 0, 0)
	w.execDur[log16Bin(execDurMS)]++
	if a := s.envAccumLocked(tt, ptr.Scope); a != nil {
		a.acks++
		a.sumExecTimeMS += execDurMS
	}
	if a := s.funcAccumLocked(tt, ptr.Scope); a != nil {
		a.acks++
		a.sumExecTimeMS += execDurMS
		a.timings().Execution.Observe(millisecondsToUS(execDurMS))
	}
}

func snapWindowStartToGrid(base, nowMS int64) int64 {
	if base != 0 && nowMS >= base {
		return base + ((nowMS-base)/topKWindowMS)*topKWindowMS
	}
	return nowMS
}

func (s *telemetryShard) advanceLocked(tt *telemetryTracker, nowMS int64, isWrite bool) {
	if s.curStartMS == 0 {
		base := tt.baseStartMS.Load()
		if base == 0 {
			if !isWrite {
				return
			}
			if tt.baseStartMS.CompareAndSwap(0, nowMS) {
				base = nowMS
			} else {
				base = tt.baseStartMS.Load()
			}
		}
		s.curStartMS = base
	}
	elapsed := nowMS - s.curStartMS
	if elapsed < topKWindowMS {
		return
	}
	if elapsed >= 2*topKWindowMS {
		if s.cur != nil {
			tt.totalCurEnvScopes.Add(-int64(len(s.cur.envLL)))
			tt.totalCurFuncScopes.Add(-int64(len(s.cur.funcLL)))
			s.cur.reset()
		}
		if s.prev != nil {
			s.prev.reset()
		}
		s.hasPrev = false
		// Snap onto the shared baseStartMS grid so idle shards never drift
		// out of phase with active shards across >= 2*topKWindowMS gaps.
		s.curStartMS = snapWindowStartToGrid(tt.baseStartMS.Load(), nowMS)
		return
	}
	// Rotate cur -> prev and clear new cur.
	if s.cur != nil || s.prev != nil {
		s.ensureWindowsLocked()
		tt.totalCurEnvScopes.Add(-int64(len(s.cur.envLL)))
		tt.totalCurFuncScopes.Add(-int64(len(s.cur.funcLL)))
		s.prev, s.cur = s.cur, s.prev
		s.cur.reset()
		s.hasPrev = true
	}
	s.curStartMS += topKWindowMS
}

func (s *telemetryShard) windowSecondsLocked(nowMS int64) float64 {
	return windowSecondsFromStart(s.curStartMS, s.hasPrev, nowMS)
}

func windowSecondsFromStart(curStartMS int64, hasPrev bool, nowMS int64) float64 {
	if curStartMS == 0 {
		return 1.0
	}
	elapsed := nowMS - curStartMS
	if elapsed < 0 {
		elapsed = 0
	}
	if hasPrev {
		return float64(topKWindowMS+elapsed) / 1000.0
	}
	if elapsed == 0 {
		return 1.0
	}
	return float64(elapsed) / 1000.0
}

func (tt *telemetryTracker) advanceClientLocked(nowMS int64, isWrite bool) {
	if tt.clientCurStartMS == 0 {
		if !isWrite {
			return
		}
		base := tt.baseStartMS.Load()
		if base == 0 {
			if tt.baseStartMS.CompareAndSwap(0, nowMS) {
				base = nowMS
			} else {
				base = tt.baseStartMS.Load()
			}
		}
		tt.clientCurStartMS = base
	}
	elapsed := nowMS - tt.clientCurStartMS
	if elapsed < topKWindowMS {
		return
	}
	if elapsed >= 2*topKWindowMS {
		tt.clientCur.reset()
		tt.clientPrev.reset()
		tt.clientHasPrev = false
		tt.clientCurStartMS = snapWindowStartToGrid(tt.baseStartMS.Load(), nowMS)
		return
	}
	tt.clientPrev = tt.clientCur
	tt.clientCur.reset()
	tt.clientHasPrev = true
	tt.clientCurStartMS += topKWindowMS
}

type OperationCounts struct {
	WindowSeconds float64 `json:"window_seconds"`
	Partial       bool    `json:"partial"`
	Enqueues      int64   `json:"enqueues"`
	Claims        int64   `json:"claims"`
	Acks          int64   `json:"acks"`
	Parks         int64   `json:"parks"`
	Scavenges     int64   `json:"scavenges"`
}

// OperationCounts reads the rolling counters before ranking.  summing
// the first page of a ranking would omit less active queues.
func (t *Table) OperationCounts() OperationCounts {
	tt := t.telemetry
	now := t.clock.NowMS()
	var out OperationCounts
	add := func(w *telemetryHalfWindow) {
		for _, e := range w.accounts.entries[:w.accounts.n] {
			out.Partial = out.Partial || e.opsErr > 0
			out.Enqueues += e.enqueues
			out.Claims += e.claims
			out.Acks += e.acks
			out.Parks += e.parks
			out.Scavenges += e.scavenges
		}
	}
	for i := range tt.shards {
		s := &tt.shards[i]
		s.mu.Lock()
		if s.cur != nil {
			s.advanceLocked(tt, now, false)
			if ws := s.windowSecondsLocked(now); ws > out.WindowSeconds {
				out.WindowSeconds = ws
			}
			add(s.cur)
			if s.hasPrev {
				add(s.prev)
			}
		}
		s.mu.Unlock()
	}
	if out.WindowSeconds <= 0 {
		out.WindowSeconds = 1.0
	}
	return out
}

func (tt *telemetryTracker) RecordEnqueue(nowMS int64, ptr queue.PointerKey, keyHash uint64, keySample []byte) {
	s := tt.shardOf(ptr.Scope.L4)
	s.mu.Lock()
	s.ensureWindowsLocked()
	s.advanceLocked(tt, nowMS, true)
	s.recordEnqueueLocked(tt, ptr, keyHash, keySample)
	s.mu.Unlock()
}

func (tt *telemetryTracker) RecordClaimBatch(nowMS int64, ptr queue.PointerKey, items []queue.ClaimedItem) {
	if len(items) == 0 {
		return
	}
	s := tt.shardOf(ptr.Scope.L4)
	s.mu.Lock()
	s.ensureWindowsLocked()
	s.advanceLocked(tt, nowMS, true)
	for i := range items {
		s.recordClaimLocked(tt, ptr, items[i].SystemLatencyMS, items[i].SojournLatencyMS)
	}
	s.mu.Unlock()
}

func (tt *telemetryTracker) RecordAck(nowMS int64, ptr queue.PointerKey, execDurMS int64) {
	s := tt.shardOf(ptr.Scope.L4)
	s.mu.Lock()
	s.ensureWindowsLocked()
	s.advanceLocked(tt, nowMS, true)
	s.recordAckLocked(tt, ptr, execDurMS)
	s.mu.Unlock()
}

func (tt *telemetryTracker) RecordCommitLease(nowMS int64, ackPtr queue.PointerKey, ackExecMS int64, next []queue.EnqueueReq, obsHashes []uint64) {
	curIdx := telemetryShardIndex(ackPtr.Scope.L4)
	s := &tt.shards[curIdx]
	s.mu.Lock()
	s.ensureWindowsLocked()
	s.advanceLocked(tt, nowMS, true)
	s.recordAckLocked(tt, ackPtr, ackExecMS)
	for i := range next {
		idx := telemetryShardIndex(next[i].Pointer.Scope.L4)
		if idx != curIdx {
			s.mu.Unlock()
			curIdx = idx
			s = &tt.shards[curIdx]
			s.mu.Lock()
			s.ensureWindowsLocked()
			s.advanceLocked(tt, nowMS, true)
		}
		s.recordEnqueueLocked(tt, next[i].Pointer, obsHashes[i], next[i].KeySample)
	}
	s.mu.Unlock()
}

func (tt *telemetryTracker) RecordPark(nowMS int64, ptr queue.PointerKey) {
	s := tt.shardOf(ptr.Scope.L4)
	s.mu.Lock()
	s.ensureWindowsLocked()
	s.advanceLocked(tt, nowMS, true)
	w := s.cur
	w.accounts.add(ptr.Scope.L1, 0, 0, 0, 0, 1)
	w.envs.add(envScopeKey{L1: ptr.Scope.L1, L2: ptr.Scope.L2}, 0, 0, 0, 0, 1)
	w.funcs.add(ptr.Scope, 0, 0, 0, 0, 1)
	w.hotKeys.add(ptr, 0, 0, 0, 0, 1)
	s.mu.Unlock()
}

func (tt *telemetryTracker) RecordScavenge(nowMS int64, ptr queue.PointerKey, clientID string, provisional bool) {
	s := tt.shardOf(ptr.Scope.L4)
	s.mu.Lock()
	s.ensureWindowsLocked()
	s.advanceLocked(tt, nowMS, true)
	w := s.cur
	w.accounts.add(ptr.Scope.L1, 0, 0, 0, 1, 0)
	w.envs.add(envScopeKey{L1: ptr.Scope.L1, L2: ptr.Scope.L2}, 0, 0, 0, 1, 0)
	w.funcs.add(ptr.Scope, 0, 0, 0, 1, 0)
	w.hotKeys.add(ptr, 0, 0, 0, 1, 0)
	if a := s.envAccumLocked(tt, ptr.Scope); a != nil {
		a.scavenges++
	}
	if a := s.funcAccumLocked(tt, ptr.Scope); a != nil {
		a.scavenges++
	}
	s.mu.Unlock()

	if clientID != "" {
		cidBytes := []byte(clientID)
		cidHash := xxhash.Sum64(cidBytes)
		ck := clientKeyFromString(clientID)
		tt.clientMu.Lock()
		tt.advanceClientLocked(nowMS, true)
		if provisional {
			tt.clientCur.add(clientID, 0, 1, 0)
			tt.topProvisionalDead.Observe(cidHash, cidBytes, 1)
		} else {
			tt.clientCur.add(clientID, 1, 0, 0)
			tt.topDead.Observe(cidHash, cidBytes, 1)
		}
		if ent := tt.getOrCreateClientLocked(ck); ent != nil {
			if provisional {
				ent.provisionalDeaths++
			} else {
				ent.confirmedDeaths++
			}
			if nowMS > ent.lastDeathAtMS {
				ent.lastDeathAtMS = nowMS
			}
		}
		tt.clientMu.Unlock()
	}
}

func (tt *telemetryTracker) RecordStaleTokenReject(nowMS int64, clientID string) {
	if clientID == "" {
		return
	}
	b := []byte(clientID)
	h := xxhash.Sum64(b)
	ck := clientKeyFromString(clientID)
	tt.clientMu.Lock()
	tt.advanceClientLocked(nowMS, true)
	tt.clientCur.add(clientID, 0, 0, 1)
	tt.topZombie.Observe(h, b, 1)
	if ent := tt.getOrCreateClientLocked(ck); ent != nil {
		ent.staleTokenRejects++
		if nowMS > ent.lastDeathAtMS {
			ent.lastDeathAtMS = nowMS
		}
	}
	tt.clientMu.Unlock()
}

func (tt *telemetryTracker) AdjustClientActiveKey(key clientKey, delta int64) {
	if key.isEmpty() || delta == 0 {
		return
	}
	tt.clientMu.Lock()
	tt.adjustClientActiveLocked(key, delta)
	tt.clientMu.Unlock()
}

func (tt *telemetryTracker) UpdateBucketDepth(scope [16]byte, oldDepth, newDepth int64) {
	if oldDepth == newDepth {
		return
	}
	s := tt.shardOf(scope)
	s.mu.Lock()
	s.updateBucketDepthLocked(tt, scope, oldDepth, newDepth)
	s.mu.Unlock()
}

// applyTelemetry is one bucket depth change and one client lease change made
// by apply while cmu is locked.  each update clamps at zero and moves entries
// on and off the idle lists, so entries replayed out of order corrupt the
// group and client telemetry.
type applyTelemetry struct {
	scope    [16]byte
	oldDepth int64
	newDepth int64
	client   clientKey
	delta    int64
}

// applyTelemetryFlushLen caps the buffer so a large drain, such as replay at
// startup, does not grow it without limit.
const applyTelemetryFlushLen = 256

// bufferTelemetryLocked adds one entry to t.applyTelem.  the caller locks cmu.
// unlockCommit replays the entries after cmu is unlocked.
func (t *Table) bufferTelemetryLocked(scope [16]byte, oldDepth, newDepth int64, client clientKey, delta int64) {
	if oldDepth == newDepth && (client.isEmpty() || delta == 0) {
		return
	}
	if len(t.applyTelem) >= applyTelemetryFlushLen {
		t.telemetry.applyMu.Lock()
		t.telemetry.replayApply(t.applyTelem)
		t.telemetry.applyMu.Unlock()
		t.applyTelem = t.applyTelem[:0]
	}
	t.applyTelem = append(t.applyTelem, applyTelemetry{
		scope:    scope,
		oldDepth: oldDepth,
		newDepth: newDepth,
		client:   client,
		delta:    delta,
	})
}

// replayApply replays buffered commit telemetry in strict commit order, locking
// at most one scope shard (batching consecutive same-shard updates) and then
// clientMu once if any entry updated client active leases. Caller locks applyMu.
func (tt *telemetryTracker) replayApply(buf []applyTelemetry) {
	hasClient := false
	curIdx := -1
	for i := range buf {
		e := &buf[i]
		if !e.client.isEmpty() && e.delta != 0 {
			hasClient = true
		}
		if e.oldDepth == e.newDepth {
			continue
		}
		idx := telemetryShardIndex(e.scope)
		if idx != curIdx {
			if curIdx >= 0 {
				tt.shards[curIdx].mu.Unlock()
			}
			tt.shards[idx].mu.Lock()
			curIdx = idx
		}
		tt.shards[idx].updateBucketDepthLocked(tt, e.scope, e.oldDepth, e.newDepth)
	}
	if curIdx >= 0 {
		tt.shards[curIdx].mu.Unlock()
	}
	if hasClient {
		tt.clientMu.Lock()
		for i := range buf {
			e := &buf[i]
			if !e.client.isEmpty() && e.delta != 0 {
				tt.adjustClientActiveLocked(e.client, e.delta)
			}
		}
		tt.clientMu.Unlock()
	}
}

// unlockCommit unlocks cmu and replays the telemetry that apply buffered while
// cmu was locked.  applyMu is locked before cmu is unlocked, so the next drain
// cannot replay its entries ahead of these.  every cmu unlock after a drain
// must use it, or the buffered entries reach the tracker late.
func (t *Table) unlockCommit() {
	if len(t.applyTelem) == 0 {
		t.cmu.Unlock()
		return
	}
	tt := t.telemetry
	tt.applyMu.Lock()
	buf := t.applyTelem
	t.applyTelem = t.applyTelemSpare[:0]
	t.applyTelemSpare = nil
	t.cmu.Unlock()
	tt.replayApply(buf)
	t.applyTelemSpare = buf[:0]
	tt.applyMu.Unlock()
}

func (tt *telemetryTracker) RotateHLL() {
	for i := range tt.shards {
		s := &tt.shards[i]
		s.mu.Lock()
		for _, gs := range s.groups {
			gs.hll.Rotate()
			gs.hllGen++
			gs.estDirty = true
		}
		s.mu.Unlock()
	}
}

func (tt *telemetryTracker) GroupSketches(groupScope [16]byte) (queue.GroupSketchesSnapshot, bool) {
	s := tt.shardOf(groupScope)
	s.mu.Lock()
	gs, ok := s.groups[groupScope]
	if !ok {
		s.mu.Unlock()
		return queue.GroupSketchesSnapshot{}, false
	}
	snap := queue.GroupSketchesSnapshot{
		GroupScope:     groupScope,
		HLLCur:         gs.hll.Cur.Regs,
		HLLPrev:        gs.hll.Prev.Regs,
		TopKeys:        gs.topK.TopK(queue.TopKCapacity),
		TotalObserved:  gs.totalObserved,
		DepthHistogram: gs.hist.Bins,
		BacklogSize:    gs.backlog,
	}
	hasPrev := gs.hll.hasPrev
	dirty := gs.estDirty
	cachedEst := gs.cachedEst
	gen := gs.hllGen
	s.mu.Unlock()

	if !dirty {
		snap.EstimatedUniqueKeys = cachedEst
		return snap, true
	}
	var est float64
	if !hasPrev {
		est = estimateHLLRegs(&snap.HLLCur)
	} else {
		var combined [queue.HLLRegisters]uint8
		for i := 0; i < queue.HLLRegisters; i++ {
			combined[i] = max(snap.HLLCur[i], snap.HLLPrev[i])
		}
		est = estimateHLLRegs(&combined)
	}
	snap.EstimatedUniqueKeys = est
	s.mu.Lock()
	if cur := s.groups[groupScope]; cur == gs && cur.hllGen == gen {
		cur.cachedEst = est
		cur.estDirty = false
	}
	s.mu.Unlock()
	return snap, true
}

func (tt *telemetryTracker) ClientDeathSnapshot() queue.ClientDeathSnapshot {
	tt.clientMu.Lock()
	defer tt.clientMu.Unlock()
	clients := make([]queue.ClientDeathEntry, 0, len(tt.clients))
	for _, ent := range tt.clients {
		clients = append(clients, queue.ClientDeathEntry{
			ClientID:          ent.key.String(),
			ConfirmedDeaths:   ent.confirmedDeaths,
			ProvisionalDeaths: ent.provisionalDeaths,
			StaleTokenRejects: ent.staleTokenRejects,
			ActiveLeases:      ent.activeLeases,
			LastDeathAtMS:     ent.lastDeathAtMS,
		})
	}
	sort.Slice(clients, func(i, j int) bool {
		if clients[i].ConfirmedDeaths != clients[j].ConfirmedDeaths {
			return clients[i].ConfirmedDeaths > clients[j].ConfirmedDeaths
		}
		if clients[i].StaleTokenRejects != clients[j].StaleTokenRejects {
			return clients[i].StaleTokenRejects > clients[j].StaleTokenRejects
		}
		return clients[i].ClientID < clients[j].ClientID
	})
	return queue.ClientDeathSnapshot{
		TopDeadClients:             tt.topDead.TopK(queue.TopKCapacity),
		TopProvisionalDeathClients: tt.topProvisionalDead.TopK(queue.TopKCapacity),
		TopZombieClients:           tt.topZombie.TopK(queue.TopKCapacity),
		Clients:                    clients,
	}
}

func (tt *telemetryTracker) Clear() {
	// Acquire applyMu (obeying t.cmu -> applyMu -> {shards[i].mu, clientMu})
	// so any in-flight unlockCommit replayApply(buf) drains completely before
	// Clear resets state during RestoreFromCheckpoint.
	tt.applyMu.Lock()
	defer tt.applyMu.Unlock()
	tt.baseStartMS.Store(0)
	for i := range tt.shards {
		s := &tt.shards[i]
		s.mu.Lock()
		if s.cur != nil {
			tt.totalCurEnvScopes.Add(-int64(len(s.cur.envLL)))
			tt.totalCurFuncScopes.Add(-int64(len(s.cur.funcLL)))
			s.cur.reset()
		}
		if s.prev != nil {
			s.prev.reset()
		}
		s.curStartMS = 0
		s.hasPrev = false
		if len(s.groups) > 0 {
			tt.totalGroups.Add(-int64(len(s.groups)))
			clear(s.groups)
		}
		if s.idleGroupCount > 0 {
			tt.totalIdleGroups.Add(-int64(s.idleGroupCount))
			s.idleGroupCount = 0
		}
		s.idleGroupHead = nil
		s.idleGroupTail = nil
		s.mu.Unlock()
	}
	tt.clientMu.Lock()
	tt.clientCur.reset()
	tt.clientPrev.reset()
	tt.clientCurStartMS = 0
	tt.clientHasPrev = false
	tt.topDead = SpaceSavingTopK{}
	tt.topProvisionalDead = SpaceSavingTopK{}
	tt.topZombie = SpaceSavingTopK{}
	clear(tt.clients)
	tt.idleClientHead = nil
	tt.idleClientTail = nil
	tt.clientMu.Unlock()
}

// FunctionRates returns the rolling mean execution time (ms) and completion
// rate (acks/sec) for scope across the active cur+prev telemetry windows.
func (tt *telemetryTracker) FunctionRates(nowMS int64, scope queue.ScopePath) (meanExecMS float64, completionRate float64) {
	s := tt.shardOf(scope.L4)
	s.mu.Lock()
	if s.cur == nil {
		s.mu.Unlock()
		return 0, 0
	}
	s.advanceLocked(tt, nowMS, false)
	winSec := s.windowSecondsLocked(nowMS)
	var acks, sumExecMS int64
	if a := s.cur.funcLL[scope]; a != nil {
		acks += a.acks
		sumExecMS += a.sumExecTimeMS
	}
	if s.hasPrev {
		if a := s.prev.funcLL[scope]; a != nil {
			acks += a.acks
			sumExecMS += a.sumExecTimeMS
		}
	}
	s.mu.Unlock()
	if acks > 0 {
		meanExecMS = float64(sumExecMS) / float64(acks)
		if winSec <= 0 {
			winSec = 1.0
		}
		completionRate = float64(acks) / winSec
	}
	return meanExecMS, completionRate
}

func normalizeTopN(n int) int {
	if n <= 0 {
		return defaultTopN
	}
	if n > maxTopN {
		return maxTopN
	}
	return n
}

func normalizeBucketTopN(n int) int {
	if n <= 0 {
		return defaultBucketTopN
	}
	if n > maxTopN {
		return maxTopN
	}
	return n
}

func bucketDepthBetter(a, b queue.BucketRankingEntry) bool {
	if a.Depth != b.Depth {
		return a.Depth > b.Depth
	}
	return a.Pointer.RouteHash() < b.Pointer.RouteHash()
}

func bucketCardBetter(a, b queue.BucketRankingEntry) bool {
	if a.EstCardinality != b.EstCardinality {
		return a.EstCardinality > b.EstCardinality
	}
	if a.Depth != b.Depth {
		return a.Depth > b.Depth
	}
	return a.Pointer.RouteHash() < b.Pointer.RouteHash()
}

func bucketBurndownBetter(a, b queue.BucketRankingEntry) bool {
	if a.EstBurndownSec != b.EstBurndownSec {
		return a.EstBurndownSec > b.EstBurndownSec
	}
	if a.Depth != b.Depth {
		return a.Depth > b.Depth
	}
	return a.Pointer.RouteHash() < b.Pointer.RouteHash()
}

// topNBuckets maintains a bounded top-N slice without heap allocations for
// non-qualifying candidates.
type topNBuckets struct {
	items    []queue.BucketRankingEntry
	limit    int
	better   func(a, b queue.BucketRankingEntry) bool
	worstIdx int
}

func newTopNBuckets(limit int, better func(a, b queue.BucketRankingEntry) bool) topNBuckets {
	return topNBuckets{
		items:    make([]queue.BucketRankingEntry, 0, limit),
		limit:    limit,
		better:   better,
		worstIdx: -1,
	}
}

func (tb *topNBuckets) wouldAccept(cand queue.BucketRankingEntry) bool {
	if tb.limit <= 0 {
		return false
	}
	if len(tb.items) < tb.limit {
		return true
	}
	return tb.better(cand, tb.items[tb.worstIdx])
}

func (tb *topNBuckets) recomputeWorst() {
	if len(tb.items) == 0 {
		tb.worstIdx = -1
		return
	}
	w := 0
	for i := 1; i < len(tb.items); i++ {
		if tb.better(tb.items[w], tb.items[i]) {
			w = i
		}
	}
	tb.worstIdx = w
}

func (tb *topNBuckets) insert(entry queue.BucketRankingEntry) {
	if tb.limit <= 0 {
		return
	}
	if len(tb.items) < tb.limit {
		tb.items = append(tb.items, entry)
		if len(tb.items) == tb.limit {
			tb.recomputeWorst()
		}
		return
	}
	if tb.better(entry, tb.items[tb.worstIdx]) {
		tb.items[tb.worstIdx] = entry
		tb.recomputeWorst()
	}
}

func (tb *topNBuckets) finalize() []queue.BucketRankingEntry {
	if len(tb.items) == 0 {
		return nil
	}
	sort.Slice(tb.items, func(i, j int) bool {
		return tb.better(tb.items[i], tb.items[j])
	})
	return tb.items
}

func envMatchesScopeFilter(k envScopeKey, scope queue.ScopePath, level uint8) bool {
	var zero [16]byte
	switch level {
	case queue.ScopeLevelL1:
		return k.L1 == scope.L1
	case queue.ScopeLevelL2:
		if k.L2 != scope.L2 {
			return false
		}
		return scope.L1 == zero || k.L1 == scope.L1
	case queue.ScopeLevelL3, queue.ScopeLevelL4:
		if scope.L1 != zero && k.L1 != scope.L1 {
			return false
		}
		return scope.L2 == zero || k.L2 == scope.L2
	default:
		return false
	}
}

func accountMatchesScopeFilter(acct [16]byte, scope queue.ScopePath, level uint8) bool {
	var zero [16]byte
	if level == queue.ScopeLevelL1 {
		return acct == scope.L1
	}
	return scope.L1 == zero || acct == scope.L1
}

// TelemetrySnapshot returns a pure-DRAM, cross-shard mergeable snapshot of
// rolling Top-K traffic, 16-bin histograms, per-bucket Top-K rankings, and
// per-Env / per-Function Little's Law (L = λ · W) diagnostics.
func (t *Table) TelemetrySnapshot(nowMS int64, opts queue.TopKOptions) queue.TopKSnapshot {
	if nowMS <= 0 {
		nowMS = t.clock.NowMS()
	}
	topN := normalizeTopN(opts.TopN)
	bucketTopN := normalizeBucketTopN(opts.TopN)
	hasScopeFilter := opts.FilterScope != nil && isValidScopeLevel(opts.FilterLevel)

	// 1. Snapshot rolling cur + prev windows across all 16 telemetry shards
	//    (locking one shard at a time) plus client rolling traffic so
	//    per-function rolling rates (fnLLMap) are available as fallbacks when
	//    computing per-bucket burndown during the stripe walk.
	var snap queue.TopKSnapshot
	var winSec float64
	var latencySamples []*queue.ScopeLatency

	// Merge Top-K accounts, envs, functions, hot keys, clients across all shards + cur/prev.
	acctMap := make(map[[16]byte]*queue.AccountTrafficEntry)
	envMap := make(map[envScopeKey]*queue.EnvTrafficEntry)
	fnMap := make(map[queue.ScopePath]*queue.FunctionTrafficEntry)
	hkMap := make(map[queue.PointerKey]*queue.HotKeyEntry)
	clMap := make(map[string]*queue.ClientTrafficEntry)

	envLLMap := make(map[envScopeKey]*queue.LittlesLawMetrics)
	fnLLMap := make(map[queue.ScopePath]*queue.LittlesLawMetrics)

	type groupEst struct {
		grp [16]byte
		est int64
	}
	type dirtyGroupSnap struct {
		shardIdx int
		grp      [16]byte
		gs       *groupSketch
		gen      uint64
		prevIdx  int
		cur      [queue.HLLRegisters]uint8
		estF     float64
	}
	var groupEsts []groupEst
	var dirtyGroups []dirtyGroupSnap
	var dirtyPrevRegs [][queue.HLLRegisters]uint8

	mergeHalfWindow := func(w *telemetryHalfWindow) {
		for i := 0; i < queue.HLLRegisters; i++ {
			if w.hll.Regs[i] > snap.HLLRegs[i] {
				snap.HLLRegs[i] = w.hll.Regs[i]
			}
		}
		for i := 0; i < 16; i++ {
			snap.SystemLatencyBinsMS[i] += w.sysLat[i]
			snap.SojournLatencyBinsMS[i] += w.sojLat[i]
			snap.ExecDurationBinsMS[i] += w.execDur[i]
		}
		for i := 0; i < w.accounts.n; i++ {
			e := &w.accounts.entries[i]
			if opts.FilterAccount != nil && e.key != *opts.FilterAccount {
				continue
			}
			if hasScopeFilter && !accountMatchesScopeFilter(e.key, *opts.FilterScope, opts.FilterLevel) {
				continue
			}
			cur := acctMap[e.key]
			if cur == nil {
				cur = &queue.AccountTrafficEntry{AccountID: e.key}
				acctMap[e.key] = cur
			}
			cur.Enqueues += e.enqueues
			cur.Claims += e.claims
			cur.Acks += e.acks
			cur.Scavenges += e.scavenges
			cur.Parks += e.parks
			cur.EstOps += e.ops
			cur.EstOpsError += e.opsErr
			cur.Samples += e.samples
		}
		for i := 0; i < w.envs.n; i++ {
			e := &w.envs.entries[i]
			if opts.FilterAccount != nil && e.key.L1 != *opts.FilterAccount {
				continue
			}
			if hasScopeFilter && !envMatchesScopeFilter(e.key, *opts.FilterScope, opts.FilterLevel) {
				continue
			}
			cur := envMap[e.key]
			if cur == nil {
				cur = &queue.EnvTrafficEntry{AccountID: e.key.L1, EnvID: e.key.L2}
				envMap[e.key] = cur
			}
			cur.Enqueues += e.enqueues
			cur.Claims += e.claims
			cur.Acks += e.acks
			cur.Scavenges += e.scavenges
			cur.Parks += e.parks
			cur.EstOps += e.ops
			cur.EstOpsError += e.opsErr
			cur.Samples += e.samples
		}
		for i := 0; i < w.funcs.n; i++ {
			e := &w.funcs.entries[i]
			if opts.FilterAccount != nil && e.key.L1 != *opts.FilterAccount {
				continue
			}
			if hasScopeFilter && !pointerMatchesScopePath(queue.PointerKey{Scope: e.key}, *opts.FilterScope, opts.FilterLevel) {
				continue
			}
			cur := fnMap[e.key]
			if cur == nil {
				cur = &queue.FunctionTrafficEntry{Scope: e.key}
				fnMap[e.key] = cur
			}
			cur.Enqueues += e.enqueues
			cur.Claims += e.claims
			cur.Acks += e.acks
			cur.Scavenges += e.scavenges
			cur.Parks += e.parks
			cur.EstOps += e.ops
			cur.EstOpsError += e.opsErr
			cur.Samples += e.samples
		}
		for i := 0; i < w.hotKeys.n; i++ {
			e := &w.hotKeys.entries[i]
			if opts.FilterAccount != nil && e.key.Scope.L1 != *opts.FilterAccount {
				continue
			}
			if hasScopeFilter && !pointerMatchesScopePath(e.key, *opts.FilterScope, opts.FilterLevel) {
				continue
			}
			cur := hkMap[e.key]
			if cur == nil {
				cur = &queue.HotKeyEntry{Pointer: e.key}
				hkMap[e.key] = cur
			}
			cur.Enqueues += e.enqueues
			cur.Claims += e.claims
			cur.Acks += e.acks
			cur.Scavenges += e.scavenges
			cur.Parks += e.parks
			cur.EstOps += e.ops
			cur.EstOpsError += e.opsErr
			cur.Samples += e.samples
		}
		for k, acc := range w.envLL {
			if opts.FilterAccount != nil && k.L1 != *opts.FilterAccount {
				continue
			}
			if hasScopeFilter && !envMatchesScopeFilter(k, *opts.FilterScope, opts.FilterLevel) {
				continue
			}
			m := envLLMap[k]
			if m == nil {
				m = &queue.LittlesLawMetrics{Scope: acc.scope}
				envLLMap[k] = m
			}
			m.EnqueueCount += acc.enqueues
			m.ClaimCount += acc.claims
			m.AckCount += acc.acks
			m.ScavengeCount += acc.scavenges
			m.SumSystemWaitMS += acc.sumSystemWaitMS
			m.SumSojournWaitMS += acc.sumSojournWaitMS
			m.SumQueueWaitMS += acc.sumQueueWaitMS
			m.SumExecTimeMS += acc.sumExecTimeMS
		}
		if opts.IncludeLatency && w.latencyEvicted {
			snap.LatencyPartial = true
		}
		for sc, acc := range w.funcLL {
			if opts.FilterAccount != nil && sc.L1 != *opts.FilterAccount {
				continue
			}
			if hasScopeFilter && !pointerMatchesScopePath(queue.PointerKey{Scope: sc}, *opts.FilterScope, opts.FilterLevel) {
				continue
			}
			if opts.IncludeLatency && acc.latency != nil && (acc.claims > 0 || acc.acks > 0) {
				// copy before releasing the lock.  a later claim can
				// reuse this accumulator for a different function.
				sample := *acc.latency
				sample.Scope = sc
				latencySamples = append(latencySamples, &sample)
			}
			m := fnLLMap[sc]
			if m == nil {
				m = &queue.LittlesLawMetrics{Scope: sc}
				fnLLMap[sc] = m
			}
			m.EnqueueCount += acc.enqueues
			m.ClaimCount += acc.claims
			m.AckCount += acc.acks
			m.ScavengeCount += acc.scavenges
			m.SumSystemWaitMS += acc.sumSystemWaitMS
			m.SumSojournWaitMS += acc.sumSojournWaitMS
			m.SumQueueWaitMS += acc.sumQueueWaitMS
			m.SumExecTimeMS += acc.sumExecTimeMS
		}
	}

	tt := t.telemetry
	for idx := range tt.shards {
		s := &tt.shards[idx]
		s.mu.Lock()
		if s.cur != nil {
			s.advanceLocked(tt, nowMS, false)
			if ws := s.windowSecondsLocked(nowMS); ws > winSec {
				winSec = ws
			}
			mergeHalfWindow(s.cur)
			if s.hasPrev {
				mergeHalfWindow(s.prev)
			}
		}
		for grp, gs := range s.groups {
			if !gs.estDirty {
				if est := int64(math.Round(gs.cachedEst)); est > 0 {
					groupEsts = append(groupEsts, groupEst{grp: grp, est: est})
				}
				continue
			}
			prevIdx := -1
			if gs.hll.hasPrev {
				prevIdx = len(dirtyPrevRegs)
				dirtyPrevRegs = append(dirtyPrevRegs, gs.hll.Prev.Regs)
			}
			dirtyGroups = append(dirtyGroups, dirtyGroupSnap{
				shardIdx: idx,
				grp:      grp,
				gs:       gs,
				gen:      gs.hllGen,
				prevIdx:  prevIdx,
				cur:      gs.hll.Cur.Regs,
			})
		}
		s.mu.Unlock()
	}

	mergeClientTraffic := func(ct *ssClientTraffic) {
		for i := 0; i < ct.n; i++ {
			e := &ct.entries[i]
			cur := clMap[e.clientID]
			if cur == nil {
				cur = &queue.ClientTrafficEntry{ClientID: e.clientID}
				clMap[e.clientID] = cur
			}
			cur.ConfirmedDeaths += e.confirmedDeaths
			cur.ProvisionalDeaths += e.provisionalDeaths
			cur.StaleTokenRejects += e.staleRejects
			cur.EstOps += e.ops
			cur.EstOpsError += e.opsErr
			cur.Samples += e.samples
		}
	}
	tt.clientMu.Lock()
	if tt.clientCurStartMS != 0 {
		tt.advanceClientLocked(nowMS, false)
		if tt.clientCur.n > 0 || tt.clientHasPrev {
			if ws := windowSecondsFromStart(tt.clientCurStartMS, tt.clientHasPrev, nowMS); ws > winSec {
				winSec = ws
			}
		}
		mergeClientTraffic(&tt.clientCur)
		if tt.clientHasPrev {
			mergeClientTraffic(&tt.clientPrev)
		}
	}
	tt.clientMu.Unlock()

	if winSec <= 0 {
		winSec = 1.0
	}
	snap.WindowSeconds = winSec

	// Run all HLL estimations strictly OUTSIDE shard mutexes so
	// TelemetrySnapshot never blocks foreground Enqueue/Claim/Ack apply.
	snap.RollingUniqueKeys = uint64(math.Round(estimateHLLRegs(&snap.HLLRegs)))
	if len(dirtyGroups) > 0 {
		for i := range dirtyGroups {
			d := &dirtyGroups[i]
			if d.prevIdx >= 0 {
				prev := &dirtyPrevRegs[d.prevIdx]
				for r := 0; r < queue.HLLRegisters; r++ {
					if prev[r] > d.cur[r] {
						d.cur[r] = prev[r]
					}
				}
			}
			d.estF = estimateHLLRegs(&d.cur)
			if est := int64(math.Round(d.estF)); est > 0 {
				groupEsts = append(groupEsts, groupEst{grp: d.grp, est: est})
			}
		}
		// dirtyGroups are already ordered by shardIdx; write back one shard at a time.
		curShard := -1
		for i := range dirtyGroups {
			d := &dirtyGroups[i]
			if d.shardIdx != curShard {
				if curShard >= 0 {
					tt.shards[curShard].mu.Unlock()
				}
				curShard = d.shardIdx
				tt.shards[curShard].mu.Lock()
			}
			if cur := tt.shards[curShard].groups[d.grp]; cur == d.gs && cur.hllGen == d.gen {
				cur.cachedEst = d.estF
				cur.estDirty = false
			}
		}
		if curShard >= 0 {
			tt.shards[curShard].mu.Unlock()
		}
	}

	// 2. Collect live L (BacklogSize, InProgCount) per Env & Function, live
	//    BucketDepthBins, and Top-K bucket rankings (Depth, Cardinality,
	//    Burndown) by locking one QueueStripe at a time (never nesting locks).
	type liveL struct {
		scope    queue.ScopePath
		backlog  int64
		inProg   int64
		oldestMS int64
	}
	envLive := make(map[envScopeKey]*liveL)
	funcLive := make(map[queue.ScopePath]*liveL)
	funcBuckets := make(map[queue.ScopePath]int64)
	var bucketDepthBins [16]int64
	var totalBacklog, totalInProg int64

	topByDepth := newTopNBuckets(bucketTopN, bucketDepthBetter)
	topByCard := newTopNBuckets(bucketTopN, bucketCardBetter)
	topByBurndown := newTopNBuckets(bucketTopN, bucketBurndownBetter)

	effWinSec := winSec
	if effWinSec <= 0 {
		effWinSec = 1.0
	}

	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if opts.FilterAccount != nil && ptr.Scope.L1 != *opts.FilterAccount {
				continue
			}
			if hasScopeFilter && !pointerMatchesScopePath(ptr, *opts.FilterScope, opts.FilterLevel) {
				continue
			}
			bl := t.unreservedBacklogLocked(ps)
			ip := ps.inProgCount + t.volatileProvCountLocked(ps)
			estCard := ps.estCardinalityLocked()

			if bl > 0 || estCard > 0 {
				var fnMeanExecMS, fnCompRate float64
				if fm := fnLLMap[ptr.Scope]; fm != nil && fm.AckCount > 0 {
					fnMeanExecMS = float64(fm.SumExecTimeMS) / float64(fm.AckCount)
					fnCompRate = float64(fm.AckCount) / effWinSec
				}
				var burndownSec float64
				var burndownKnown bool
				if bl > 0 {
					burndownSec, burndownKnown, _ = t.computeBurndownLocked(ps, nowMS, fnMeanExecMS, fnCompRate)
				}
				probe := queue.BucketRankingEntry{
					Pointer:        ptr,
					Depth:          bl,
					EstCardinality: estCard,
					EstBurndownSec: burndownSec,
					BurndownKnown:  burndownKnown,
				}
				wantDepth := bl > 0 && topByDepth.wouldAccept(probe)
				wantCard := estCard > 0 && topByCard.wouldAccept(probe)
				wantBurndown := bl > 0 && burndownKnown && topByBurndown.wouldAccept(probe)
				if wantDepth || wantCard || wantBurndown {
					full := t.bucketRankingEntryLocked(ps, nowMS, fnMeanExecMS, fnCompRate, bucketRankingTopKeysCap)
					if wantDepth {
						topByDepth.insert(full)
					}
					if wantCard {
						topByCard.insert(full)
					}
					if wantBurndown {
						topByBurndown.insert(full)
					}
				}
			}

			if bl <= 0 && ip <= 0 {
				continue
			}
			totalBacklog += bl
			totalInProg += ip
			if bl > 0 {
				bucketDepthBins[log16Bin(bl)]++
				funcBuckets[ptr.Scope]++
			}
			ek := envScopeKey{L1: ptr.Scope.L1, L2: ptr.Scope.L2}
			el := envLive[ek]
			if el == nil {
				el = &liveL{scope: queue.ScopePath{L1: ptr.Scope.L1, L2: ptr.Scope.L2}}
				envLive[ek] = el
			}
			el.backlog += bl
			el.inProg += ip

			fl := funcLive[ptr.Scope]
			if fl == nil {
				fl = &liveL{scope: ptr.Scope}
				funcLive[ptr.Scope] = fl
			}
			fl.backlog += bl
			fl.inProg += ip
			if opts.IncludeLatency {
				fl.oldestMS = max(fl.oldestMS, t.eligibleAgeLocked(ptr, ps, nowMS))
			}
		}
		st.mu.Unlock()
	}

	// KeysPerFunctionBins from per-group HLL estimates captured under step 1's
	// single telemetry lock (falling back to live bucket count).
	var keysPerFuncBins [16]int64
	var maxFuncKeys int64
	seenFuncGroup := make(map[[16]byte]bool, len(groupEsts))
	for _, ge := range groupEsts {
		if opts.FilterAccount != nil || hasScopeFilter {
			// Check if grp belongs to any live function matching the filter.
			matched := false
			for sc := range funcLive {
				if sc.L4 == ge.grp {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		seenFuncGroup[ge.grp] = true
		keysPerFuncBins[log16Bin(ge.est)]++
		if ge.est > maxFuncKeys {
			maxFuncKeys = ge.est
		}
	}
	for sc, cnt := range funcBuckets {
		if seenFuncGroup[sc.L4] || cnt <= 0 {
			continue
		}
		keysPerFuncBins[log16Bin(cnt)]++
		if cnt > maxFuncKeys {
			maxFuncKeys = cnt
		}
	}

	snap.BacklogSize = totalBacklog
	snap.InProgCount = totalInProg
	snap.TotalWIP = totalBacklog + totalInProg
	snap.BucketDepthBins = bucketDepthBins
	snap.KeysPerFunctionBins = keysPerFuncBins
	snap.MaxFunctionKeys = maxFuncKeys

	// Fold live L into Env and Function Little's Law maps (even for idle-rate queues with stuck backlog!).
	for k, l := range envLive {
		m := envLLMap[k]
		if m == nil {
			m = &queue.LittlesLawMetrics{Scope: l.scope}
			envLLMap[k] = m
		}
		m.BacklogSize += l.backlog
		m.InProgCount += l.inProg
	}
	var rows latencyRows
	if opts.IncludeLatency {
		rows = make(latencyRows)
		// this snapshot reads only resident pointers.  evicted heads
		// can have older work in the cold index.
		if t.HasEvictedReadyPointers() || t.unhydratedDeltaCount.Load() > 0 {
			snap.LatencyPartial = true
		}
		for _, sample := range latencySamples {
			rows.rollup(sample.Scope, sample, 0, opts)
		}
	}
	for sc, l := range funcLive {
		if opts.IncludeLatency && l.oldestMS > 0 {
			rows.rollup(sc, nil, l.oldestMS, opts)
		}
		m := fnLLMap[sc]
		if m == nil {
			m = &queue.LittlesLawMetrics{Scope: sc}
			fnLLMap[sc] = m
		}
		m.BacklogSize += l.backlog
		m.InProgCount += l.inProg
	}

	// Finalize rates, sort, and cap to topN.
	snap.TopAccounts = finalizeAccountTraffic(acctMap, winSec, topN)
	snap.TopEnvs = finalizeEnvTraffic(envMap, winSec, topN)
	snap.TopFunctions = finalizeFunctionTraffic(fnMap, winSec, topN)
	snap.TopHotKeys = finalizeHotKeyTraffic(hkMap, winSec, topN)
	snap.TopDeadClients = finalizeClientTraffic(clMap, winSec, topN)
	snap.TopBucketsByDepth = topByDepth.finalize()
	snap.TopBucketsByCardinality = topByCard.finalize()
	snap.TopBucketsByBurndown = topByBurndown.finalize()
	snap.EnvLittlesLaw = finalizeLittlesLaw(envLLMap, winSec)
	snap.FunctionLittlesLaw = finalizeLittlesLaw(fnLLMap, winSec)
	rows.finish(&snap, topN)

	return snap
}

func finalizeAccountTraffic(m map[[16]byte]*queue.AccountTrafficEntry, winSec float64, topN int) []queue.AccountTrafficEntry {
	out := make([]queue.AccountTrafficEntry, 0, len(m))
	for _, e := range m {
		e.EstEnqueueRPS = float64(e.Enqueues) / winSec
		e.EstClaimRPS = float64(e.Claims) / winSec
		e.EstAckRPS = float64(e.Acks) / winSec
		e.EstScavengeRPS = float64(e.Scavenges) / winSec
		e.EstParkRPS = float64(e.Parks) / winSec
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EstOps != out[j].EstOps {
			return out[i].EstOps > out[j].EstOps
		}
		return string(out[i].AccountID[:]) < string(out[j].AccountID[:])
	})
	if len(out) > topN {
		out = out[:topN]
	}
	return out
}

func finalizeEnvTraffic(m map[envScopeKey]*queue.EnvTrafficEntry, winSec float64, topN int) []queue.EnvTrafficEntry {
	out := make([]queue.EnvTrafficEntry, 0, len(m))
	for _, e := range m {
		e.EstEnqueueRPS = float64(e.Enqueues) / winSec
		e.EstClaimRPS = float64(e.Claims) / winSec
		e.EstAckRPS = float64(e.Acks) / winSec
		e.EstScavengeRPS = float64(e.Scavenges) / winSec
		e.EstParkRPS = float64(e.Parks) / winSec
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EstOps != out[j].EstOps {
			return out[i].EstOps > out[j].EstOps
		}
		return string(out[i].EnvID[:]) < string(out[j].EnvID[:])
	})
	if len(out) > topN {
		out = out[:topN]
	}
	return out
}

func finalizeFunctionTraffic(m map[queue.ScopePath]*queue.FunctionTrafficEntry, winSec float64, topN int) []queue.FunctionTrafficEntry {
	out := make([]queue.FunctionTrafficEntry, 0, len(m))
	for _, e := range m {
		e.EstEnqueueRPS = float64(e.Enqueues) / winSec
		e.EstClaimRPS = float64(e.Claims) / winSec
		e.EstAckRPS = float64(e.Acks) / winSec
		e.EstScavengeRPS = float64(e.Scavenges) / winSec
		e.EstParkRPS = float64(e.Parks) / winSec
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EstOps != out[j].EstOps {
			return out[i].EstOps > out[j].EstOps
		}
		return string(out[i].Scope.L4[:]) < string(out[j].Scope.L4[:])
	})
	if len(out) > topN {
		out = out[:topN]
	}
	return out
}

func finalizeHotKeyTraffic(m map[queue.PointerKey]*queue.HotKeyEntry, winSec float64, topN int) []queue.HotKeyEntry {
	out := make([]queue.HotKeyEntry, 0, len(m))
	for _, e := range m {
		e.EstEnqueueRPS = float64(e.Enqueues) / winSec
		e.EstClaimRPS = float64(e.Claims) / winSec
		e.EstAckRPS = float64(e.Acks) / winSec
		e.EstScavengeRPS = float64(e.Scavenges) / winSec
		e.EstParkRPS = float64(e.Parks) / winSec
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EstOps != out[j].EstOps {
			return out[i].EstOps > out[j].EstOps
		}
		return out[i].Pointer.RouteHash() < out[j].Pointer.RouteHash()
	})
	if len(out) > topN {
		out = out[:topN]
	}
	return out
}

func finalizeClientTraffic(m map[string]*queue.ClientTrafficEntry, winSec float64, topN int) []queue.ClientTrafficEntry {
	out := make([]queue.ClientTrafficEntry, 0, len(m))
	for _, e := range m {
		e.EstDeathRPS = float64(e.ConfirmedDeaths+e.ProvisionalDeaths) / winSec
		e.EstZombieRPS = float64(e.StaleTokenRejects) / winSec
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EstOps != out[j].EstOps {
			return out[i].EstOps > out[j].EstOps
		}
		return out[i].ClientID < out[j].ClientID
	})
	if len(out) > topN {
		out = out[:topN]
	}
	return out
}

func finalizeLittlesLaw[K comparable](m map[K]*queue.LittlesLawMetrics, winSec float64) []queue.LittlesLawMetrics {
	out := make([]queue.LittlesLawMetrics, 0, len(m))
	for _, e := range m {
		computeDerived(e, winSec)
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalWIP != out[j].TotalWIP {
			return out[i].TotalWIP > out[j].TotalWIP
		}
		if out[i].EnqueueCount != out[j].EnqueueCount {
			return out[i].EnqueueCount > out[j].EnqueueCount
		}
		if out[i].Scope.L4 != out[j].Scope.L4 {
			return string(out[i].Scope.L4[:]) < string(out[j].Scope.L4[:])
		}
		return string(out[i].Scope.L2[:]) < string(out[j].Scope.L2[:])
	})
	return out
}

// MergeTopKSnapshots merges multiple per-shard / per-node TopKSnapshots into
// one cluster-wide snapshot: summing live L, rolling counts, latency sums, and
// 16-bin histograms, taking element-wise max on HLL registers, merging Top-K
// tables, and recomputing all rates & Little's Law metrics from merged totals.
func MergeTopKSnapshots(snaps ...queue.TopKSnapshot) queue.TopKSnapshot {
	var out queue.TopKSnapshot
	if len(snaps) == 0 {
		return out
	}

	acctMap := make(map[[16]byte]*queue.AccountTrafficEntry)
	envMap := make(map[envScopeKey]*queue.EnvTrafficEntry)
	fnMap := make(map[queue.ScopePath]*queue.FunctionTrafficEntry)
	hkMap := make(map[queue.PointerKey]*queue.HotKeyEntry)
	clMap := make(map[string]*queue.ClientTrafficEntry)
	envLLMap := make(map[envScopeKey]*queue.LittlesLawMetrics)
	fnLLMap := make(map[queue.ScopePath]*queue.LittlesLawMetrics)
	depthBuckets := make(map[queue.PointerKey]*queue.BucketRankingEntry)
	cardBuckets := make(map[queue.PointerKey]*queue.BucketRankingEntry)
	burndownBuckets := make(map[queue.PointerKey]*queue.BucketRankingEntry)
	rows := make(latencyRows)

	for i := range snaps {
		s := &snaps[i]
		out.LatencyPartial = out.LatencyPartial || s.LatencyPartial
		for j := range s.Latency {
			entry := &s.Latency[j]
			rows.add(entry.Scope, entry.Level, entry, entry.OldestEligibleAgeMS)
		}
		if s.WindowSeconds > out.WindowSeconds {
			out.WindowSeconds = s.WindowSeconds
		}
		out.BacklogSize += s.BacklogSize
		out.InProgCount += s.InProgCount
		if s.MaxFunctionKeys > out.MaxFunctionKeys {
			out.MaxFunctionKeys = s.MaxFunctionKeys
		}
		for j := 0; j < queue.HLLRegisters; j++ {
			if s.HLLRegs[j] > out.HLLRegs[j] {
				out.HLLRegs[j] = s.HLLRegs[j]
			}
		}
		for j := 0; j < 16; j++ {
			out.BucketDepthBins[j] += s.BucketDepthBins[j]
			out.KeysPerFunctionBins[j] += s.KeysPerFunctionBins[j]
			out.SystemLatencyBinsMS[j] += s.SystemLatencyBinsMS[j]
			out.SojournLatencyBinsMS[j] += s.SojournLatencyBinsMS[j]
			out.ExecDurationBinsMS[j] += s.ExecDurationBinsMS[j]
		}

		for _, e := range s.TopAccounts {
			cur := acctMap[e.AccountID]
			if cur == nil {
				cur = &queue.AccountTrafficEntry{AccountID: e.AccountID}
				acctMap[e.AccountID] = cur
			}
			cur.Enqueues += e.Enqueues
			cur.Claims += e.Claims
			cur.Acks += e.Acks
			cur.Scavenges += e.Scavenges
			cur.Parks += e.Parks
			cur.EstOps += e.EstOps
			cur.EstOpsError += e.EstOpsError
			cur.Samples += e.Samples
		}
		for _, e := range s.TopEnvs {
			k := envScopeKey{L1: e.AccountID, L2: e.EnvID}
			cur := envMap[k]
			if cur == nil {
				cur = &queue.EnvTrafficEntry{AccountID: e.AccountID, EnvID: e.EnvID}
				envMap[k] = cur
			}
			cur.Enqueues += e.Enqueues
			cur.Claims += e.Claims
			cur.Acks += e.Acks
			cur.Scavenges += e.Scavenges
			cur.Parks += e.Parks
			cur.EstOps += e.EstOps
			cur.EstOpsError += e.EstOpsError
			cur.Samples += e.Samples
		}
		for _, e := range s.TopFunctions {
			cur := fnMap[e.Scope]
			if cur == nil {
				cur = &queue.FunctionTrafficEntry{Scope: e.Scope}
				fnMap[e.Scope] = cur
			}
			cur.Enqueues += e.Enqueues
			cur.Claims += e.Claims
			cur.Acks += e.Acks
			cur.Scavenges += e.Scavenges
			cur.Parks += e.Parks
			cur.EstOps += e.EstOps
			cur.EstOpsError += e.EstOpsError
			cur.Samples += e.Samples
		}
		for _, e := range s.TopHotKeys {
			cur := hkMap[e.Pointer]
			if cur == nil {
				cur = &queue.HotKeyEntry{Pointer: e.Pointer}
				hkMap[e.Pointer] = cur
			}
			cur.Enqueues += e.Enqueues
			cur.Claims += e.Claims
			cur.Acks += e.Acks
			cur.Scavenges += e.Scavenges
			cur.Parks += e.Parks
			cur.EstOps += e.EstOps
			cur.EstOpsError += e.EstOpsError
			cur.Samples += e.Samples
		}
		for _, e := range s.TopDeadClients {
			cur := clMap[e.ClientID]
			if cur == nil {
				cur = &queue.ClientTrafficEntry{ClientID: e.ClientID}
				clMap[e.ClientID] = cur
			}
			cur.ConfirmedDeaths += e.ConfirmedDeaths
			cur.ProvisionalDeaths += e.ProvisionalDeaths
			cur.StaleTokenRejects += e.StaleTokenRejects
			cur.EstOps += e.EstOps
			cur.EstOpsError += e.EstOpsError
			cur.Samples += e.Samples
		}
		for _, e := range s.EnvLittlesLaw {
			k := envScopeKey{L1: e.Scope.L1, L2: e.Scope.L2}
			cur := envLLMap[k]
			if cur == nil {
				cur = &queue.LittlesLawMetrics{Scope: e.Scope}
				envLLMap[k] = cur
			}
			mergeLittlesTotals(cur, &e)
		}
		for _, e := range s.FunctionLittlesLaw {
			cur := fnLLMap[e.Scope]
			if cur == nil {
				cur = &queue.LittlesLawMetrics{Scope: e.Scope}
				fnLLMap[e.Scope] = cur
			}
			mergeLittlesTotals(cur, &e)
		}
		mergeBucketRankingInto(depthBuckets, s.TopBucketsByDepth)
		mergeBucketRankingInto(cardBuckets, s.TopBucketsByCardinality)
		mergeBucketRankingInto(burndownBuckets, s.TopBucketsByBurndown)
	}

	if out.WindowSeconds <= 0 {
		out.WindowSeconds = 1.0
	}
	out.TotalWIP = out.BacklogSize + out.InProgCount
	out.RollingUniqueKeys = uint64(math.Round(estimateHLLRegs(&out.HLLRegs)))
	out.TopAccounts = finalizeAccountTraffic(acctMap, out.WindowSeconds, telemetryTopKCap)
	out.TopEnvs = finalizeEnvTraffic(envMap, out.WindowSeconds, telemetryTopKCap)
	out.TopFunctions = finalizeFunctionTraffic(fnMap, out.WindowSeconds, telemetryTopKCap)
	out.TopHotKeys = finalizeHotKeyTraffic(hkMap, out.WindowSeconds, telemetryTopKCap)
	out.TopDeadClients = finalizeClientTraffic(clMap, out.WindowSeconds, telemetryTopKCap)
	out.TopBucketsByDepth = finalizeMergedBuckets(depthBuckets, bucketDepthBetter, false, telemetryTopKCap)
	out.TopBucketsByCardinality = finalizeMergedBuckets(cardBuckets, bucketCardBetter, false, telemetryTopKCap)
	out.TopBucketsByBurndown = finalizeMergedBuckets(burndownBuckets, bucketBurndownBetter, true, telemetryTopKCap)
	out.EnvLittlesLaw = finalizeLittlesLaw(envLLMap, out.WindowSeconds)
	out.FunctionLittlesLaw = finalizeLittlesLaw(fnLLMap, out.WindowSeconds)
	rows.finish(&out, maxTopN)
	return out
}

func cloneBucketRankingEntry(e queue.BucketRankingEntry) queue.BucketRankingEntry {
	cp := e
	if len(e.TopKeys) > 0 {
		cp.TopKeys = make([]queue.TopKeyEntry, len(e.TopKeys))
		for i, k := range e.TopKeys {
			cp.TopKeys[i] = queue.TopKeyEntry{
				KeyHash:   k.KeyHash,
				KeySample: cloneBytes(k.KeySample),
				Count:     k.Count,
				Error:     k.Error,
			}
		}
	}
	return cp
}

func mergeBucketRankingInto(dst map[queue.PointerKey]*queue.BucketRankingEntry, src []queue.BucketRankingEntry) {
	for _, e := range src {
		cur := dst[e.Pointer]
		if cur == nil {
			cp := cloneBucketRankingEntry(e)
			dst[e.Pointer] = &cp
			continue
		}
		cur.Depth += e.Depth
		cur.HotCount += e.HotCount
		cur.L0Count += e.L0Count
		cur.ColdCount += e.ColdCount
		cur.InProgCount += e.InProgCount
		if e.Parked {
			cur.Parked = true
			if e.ParkWakeAtMS > cur.ParkWakeAtMS {
				cur.ParkWakeAtMS = e.ParkWakeAtMS
			}
		}
		if e.NextAtMS != 0 && (cur.NextAtMS == 0 || e.NextAtMS < cur.NextAtMS) {
			cur.NextAtMS = e.NextAtMS
		}
		if e.EstCardinality > cur.EstCardinality {
			cur.EstCardinality = e.EstCardinality
		}
		if len(e.TopKeys) > 0 {
			var merged SpaceSavingTopK
			merged.Merge(cur.TopKeys)
			merged.Merge(e.TopKeys)
			cur.TopKeys = merged.TopK(bucketRankingTopKeysCap)
		}
		cur.TotalObserved += e.TotalObserved
		if e.MeanExecTimeMS > cur.MeanExecTimeMS {
			cur.MeanExecTimeMS = e.MeanExecTimeMS
		}
		cur.CompletionRate += e.CompletionRate
		if cur.BurndownKnown || e.BurndownKnown {
			if cur.Depth <= 0 {
				cur.EstBurndownSec = 0
			} else if cur.CompletionRate > 0 {
				cur.EstBurndownSec = float64(cur.Depth) / cur.CompletionRate
			} else if cur.MeanExecTimeMS > 0 {
				conc := max(int64(1), cur.InProgCount)
				cur.EstBurndownSec = (float64(cur.Depth) * cur.MeanExecTimeMS / 1000.0) / float64(conc)
			} else if !cur.BurndownKnown || e.EstBurndownSec > cur.EstBurndownSec {
				cur.EstBurndownSec = e.EstBurndownSec
			}
			cur.BurndownKnown = true
			if cur.BurndownSource == "" || cur.BurndownSource == "unknown" || cur.BurndownSource == "empty" {
				cur.BurndownSource = e.BurndownSource
			}
		}
	}
}

func finalizeMergedBuckets(m map[queue.PointerKey]*queue.BucketRankingEntry, better func(a, b queue.BucketRankingEntry) bool, onlyKnownBurndown bool, topN int) []queue.BucketRankingEntry {
	if len(m) == 0 {
		return nil
	}
	out := make([]queue.BucketRankingEntry, 0, len(m))
	for _, e := range m {
		if onlyKnownBurndown && (!e.BurndownKnown || e.Depth <= 0) {
			continue
		}
		out = append(out, *e)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool {
		return better(out[i], out[j])
	})
	if topN > 0 && len(out) > topN {
		out = out[:topN]
	}
	return out
}

func mergeLittlesTotals(dst, src *queue.LittlesLawMetrics) {
	dst.BacklogSize += src.BacklogSize
	dst.InProgCount += src.InProgCount
	dst.EnqueueCount += src.EnqueueCount
	dst.ClaimCount += src.ClaimCount
	dst.AckCount += src.AckCount
	dst.ScavengeCount += src.ScavengeCount
	dst.SumSystemWaitMS += src.SumSystemWaitMS
	dst.SumSojournWaitMS += src.SumSojournWaitMS
	dst.SumQueueWaitMS += src.SumQueueWaitMS
	dst.SumExecTimeMS += src.SumExecTimeMS
}
