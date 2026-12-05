package queue

import (
	"math"
	"math/bits"
	"sort"
	"sync"
	"time"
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
)

// KeysPerFunctionBinLabels are the human-readable labels for the 16 log-scale
// histogram bins in TopKSnapshot.KeysPerFunctionBins.
var KeysPerFunctionBinLabels = [16]string{
	"1", "2", "3-4", "5-8", "9-16", "17-32", "33-64", "65-128",
	"129-256", "257-512", "513-1024", "1025-2048", "2049-4096",
	"4097-8192", "8193-16384", "16385+",
}

// TopKOptions configures Table.TelemetrySnapshot.
type TopKOptions struct {
	// TopN limits each returned Top-K list (defaults to 20, capped at 100;
	// bucket rankings default to 16 when TopN <= 0).
	TopN int
	// FilterAccount optionally restricts returned entries to Scope.L1 == FilterAccount.
	FilterAccount *[16]byte
	// FilterScope optionally restricts bucket rankings to pointers matching
	// FilterScope at FilterLevel (ScopeLevelL1..ScopeLevelL4). Zero means all.
	FilterScope *ScopePath
	FilterLevel uint8
}

// BucketRankingEntry is one active queue bucket (pointer) in the live Top-K
// depth, cardinality, or burndown rankings.
type BucketRankingEntry struct {
	Pointer        PointerKey
	Depth          int64
	HotCount       int64
	L0Count        int64
	ColdCount      int64
	InProgCount    int64
	Parked         bool
	ParkWakeAtMS   int64
	NextAtMS       int64
	EstCardinality float64
	TopKeys        []TopKeyEntry
	TotalObserved  uint64
	MeanExecTimeMS float64
	CompletionRate float64
	EstBurndownSec float64
	BurndownKnown  bool
	BurndownSource string
}

// AccountTrafficEntry is one account (Scope.L1) in the rolling Top-K sketch.
type AccountTrafficEntry struct {
	AccountID      [16]byte
	Enqueues       int64
	Claims         int64
	Acks           int64
	Scavenges      int64
	Parks          int64
	EstOps         int64
	EstOpsError    int64
	Samples        int64
	EstEnqueueRPS  float64
	EstClaimRPS    float64
	EstAckRPS      float64
	EstScavengeRPS float64
	EstParkRPS     float64
}

// EnvTrafficEntry is one environment (Scope.L2) in the rolling Top-K sketch.
type EnvTrafficEntry struct {
	AccountID      [16]byte
	EnvID          [16]byte
	Enqueues       int64
	Claims         int64
	Acks           int64
	Scavenges      int64
	Parks          int64
	EstOps         int64
	EstOpsError    int64
	Samples        int64
	EstEnqueueRPS  float64
	EstClaimRPS    float64
	EstAckRPS      float64
	EstScavengeRPS float64
	EstParkRPS     float64
}

// FunctionTrafficEntry is one function/group (Scope.L4) in the rolling Top-K sketch.
type FunctionTrafficEntry struct {
	Scope          ScopePath
	Enqueues       int64
	Claims         int64
	Acks           int64
	Scavenges      int64
	Parks          int64
	EstOps         int64
	EstOpsError    int64
	Samples        int64
	EstEnqueueRPS  float64
	EstClaimRPS    float64
	EstAckRPS      float64
	EstScavengeRPS float64
	EstParkRPS     float64
}

// HotKeyEntry is one queue pointer/key bucket in the rolling Top-K sketch.
type HotKeyEntry struct {
	Pointer        PointerKey
	Enqueues       int64
	Claims         int64
	Acks           int64
	Scavenges      int64
	Parks          int64
	EstOps         int64
	EstOpsError    int64
	Samples        int64
	EstEnqueueRPS  float64
	EstClaimRPS    float64
	EstAckRPS      float64
	EstScavengeRPS float64
	EstParkRPS     float64
}

// ClientTrafficEntry is one ClientID in the rolling death/scavenge Top-K sketch.
type ClientTrafficEntry struct {
	ClientID          string
	ConfirmedDeaths   int64
	ProvisionalDeaths int64
	StaleTokenRejects int64
	EstOps            int64
	EstOpsError       int64
	Samples           int64
	EstDeathRPS       float64
	EstZombieRPS      float64
}

// LittlesLawMetrics captures live queue occupancy (L), rolling rates (λ, μ),
// observed wait/execution times (W), and derived Little's Law diagnostics for
// one Env (Scope.L2) or Function (Scope.L4).
type LittlesLawMetrics struct {
	Scope ScopePath

	// Exact live L:
	BacklogSize int64 // L_queue
	InProgCount int64 // L_wip
	TotalWIP    int64 // L_queue + L_wip

	// Additive rolling totals (preserved for exact cross-shard merge):
	EnqueueCount     int64
	ClaimCount       int64
	AckCount         int64
	ScavengeCount    int64
	SumSystemWaitMS  int64
	SumSojournWaitMS int64
	SumQueueWaitMS   int64
	SumExecTimeMS    int64

	// Rolling rates (per second):
	ArrivalRate    float64 // λ_in  = EnqueueCount / WindowSeconds
	DispatchRate   float64 // λ_claim = ClaimCount / WindowSeconds
	CompletionRate float64 // μ_ack = AckCount / WindowSeconds
	ScavengeRate   float64 // ScavengeCount / WindowSeconds

	// Observed mean wait/residence times (ms):
	MeanSystemWaitMS  float64
	MeanSojournWaitMS float64
	MeanQueueWaitMS   float64
	MeanExecTimeMS    float64

	// Derived Little's Law metrics:
	ImpliedQueueWaitSec      float64 // L_queue / λ_in
	ImpliedWIPTimeSec        float64 // L_wip / μ_ack
	ImpliedTotalResidenceSec float64 // (L_queue + L_wip) / λ_in
	EstDrainSec              float64 // L_queue / μ_ack
	SaturationRatio          float64 // λ_in / μ_ack
	LittlesLawDrift          float64 // TotalWIP - λ_in * ((MeanQueueWaitMS + MeanExecTimeMS)/1000)
}

func (m *LittlesLawMetrics) computeDerived(windowSec float64) {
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

// TopKSnapshot is a pure-DRAM, cross-shard mergeable telemetry snapshot
// mirroring pkg/constraintapi/memory/topk.go conventions without importing it.
type TopKSnapshot struct {
	WindowSeconds float64

	// Global rolling unique keys (HLL p=12 registers preserved for exact merge).
	HLLRegs           [HLLRegisters]uint8
	RollingUniqueKeys uint64

	// Live aggregate L:
	BacklogSize int64
	InProgCount int64
	TotalWIP    int64

	// 16-bin log-scale histograms (mergeable via bin-wise sum):
	BucketDepthBins      [16]int64
	KeysPerFunctionBins  [16]int64
	MaxFunctionKeys      int64
	SystemLatencyBinsMS  [16]int64
	SojournLatencyBinsMS [16]int64
	ExecDurationBinsMS   [16]int64

	// Space-Saving Top-K rankings:
	TopAccounts    []AccountTrafficEntry
	TopEnvs        []EnvTrafficEntry
	TopFunctions   []FunctionTrafficEntry
	TopHotKeys     []HotKeyEntry
	TopDeadClients []ClientTrafficEntry

	// Live per-bucket Top-K rankings:
	TopBucketsByDepth       []BucketRankingEntry
	TopBucketsByCardinality []BucketRankingEntry
	TopBucketsByBurndown    []BucketRankingEntry

	// Little's Law (L = λ · W) per Env (Scope.L2) and per Function (Scope.L4):
	EnvLittlesLaw      []LittlesLawMetrics
	FunctionLittlesLaw []LittlesLawMetrics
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
	scope            ScopePath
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
	hll      HLL
	accounts ssTraffic[[16]byte]
	envs     ssTraffic[envScopeKey]
	funcs    ssTraffic[ScopePath]
	hotKeys  ssTraffic[PointerKey]
	clients  ssClientTraffic
	sysLat   [16]int64
	sojLat   [16]int64
	execDur  [16]int64
	envLL    map[envScopeKey]*littlesAccum
	envLRU   littlesLRU
	funcLL   map[ScopePath]*littlesAccum
	funcLRU  littlesLRU
}

func newTelemetryHalfWindow() *telemetryHalfWindow {
	return &telemetryHalfWindow{
		envLL:  make(map[envScopeKey]*littlesAccum),
		funcLL: make(map[ScopePath]*littlesAccum),
	}
}

func (w *telemetryHalfWindow) reset() {
	clear(w.hll.Regs[:])
	w.accounts.reset()
	w.envs.reset()
	w.funcs.reset()
	w.hotKeys.reset()
	w.clients.reset()
	clear(w.sysLat[:])
	clear(w.sojLat[:])
	clear(w.execDur[:])
	clear(w.envLL)
	w.envLRU.reset()
	clear(w.funcLL)
	w.funcLRU.reset()
}

func (w *telemetryHalfWindow) envAccum(sc ScopePath) *littlesAccum {
	k := envScopeKey{L1: sc.L1, L2: sc.L2}
	if a, ok := w.envLL[k]; ok {
		w.envLRU.moveToFront(a)
		return a
	}
	if len(w.envLL) >= maxTelemetryScopes {
		if victim := w.envLRU.tail; victim != nil {
			w.envLRU.unlink(victim)
			delete(w.envLL, envScopeKey{L1: victim.scope.L1, L2: victim.scope.L2})
		} else {
			return nil
		}
	}
	a := &littlesAccum{scope: ScopePath{L1: sc.L1, L2: sc.L2}}
	w.envLL[k] = a
	w.envLRU.pushFront(a)
	return a
}

func (w *telemetryHalfWindow) funcAccum(sc ScopePath) *littlesAccum {
	if a, ok := w.funcLL[sc]; ok {
		w.funcLRU.moveToFront(a)
		return a
	}
	if len(w.funcLL) >= maxTelemetryScopes {
		if victim := w.funcLRU.tail; victim != nil {
			w.funcLRU.unlink(victim)
			delete(w.funcLL, victim.scope)
		} else {
			return nil
		}
	}
	a := &littlesAccum{scope: sc}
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

// telemetryTracker maintains all pure-DRAM observability state (rolling 5-10m
// half-window sketches, latency histograms, Little's Law accumulators, per-L4
// group sketches, and client death/zombie state) under a single leaf mutex
// (0 WAL/NVMe, never acquires any other lock while held).
type telemetryTracker struct {
	mu         sync.Mutex
	cur        *telemetryHalfWindow
	prev       *telemetryHalfWindow
	curStartMS int64
	hasPrev    bool

	// Per-GroupScope (L4) observability sketches, bounded to maxSketchGroups
	// via O(1) intrusive LRU eviction of idle (backlog <= 0) groups.
	groups        map[[16]byte]*groupSketch
	idleGroupHead *groupSketch
	idleGroupTail *groupSketch

	// Per-client death, provisional expiry, and zombie rejection telemetry,
	// bounded to maxTrackedClients via O(1) intrusive LRU eviction of idle
	// (activeLeases <= 0) entries, keyed by fixed-size clientKey (0 allocs).
	topDead            SpaceSavingTopK
	topProvisionalDead SpaceSavingTopK
	topZombie          SpaceSavingTopK
	clients            map[clientKey]*trackedClient
	idleClientHead     *trackedClient
	idleClientTail     *trackedClient
}

func newTelemetryTracker() *telemetryTracker {
	return &telemetryTracker{
		cur:     newTelemetryHalfWindow(),
		prev:    newTelemetryHalfWindow(),
		groups:  make(map[[16]byte]*groupSketch),
		clients: make(map[clientKey]*trackedClient),
	}
}

func (tt *telemetryTracker) unlinkIdleGroupLocked(gs *groupSketch) {
	if !gs.inIdle {
		return
	}
	if gs.idlePrev != nil {
		gs.idlePrev.idleNext = gs.idleNext
	} else if tt.idleGroupHead == gs {
		tt.idleGroupHead = gs.idleNext
	}
	if gs.idleNext != nil {
		gs.idleNext.idlePrev = gs.idlePrev
	} else if tt.idleGroupTail == gs {
		tt.idleGroupTail = gs.idlePrev
	}
	gs.idlePrev = nil
	gs.idleNext = nil
	gs.inIdle = false
}

func (tt *telemetryTracker) pushFrontIdleGroupLocked(gs *groupSketch) {
	if gs.inIdle {
		return
	}
	gs.idlePrev = nil
	gs.idleNext = tt.idleGroupHead
	if tt.idleGroupHead != nil {
		tt.idleGroupHead.idlePrev = gs
	} else {
		tt.idleGroupTail = gs
	}
	tt.idleGroupHead = gs
	gs.inIdle = true
}

func (tt *telemetryTracker) moveIdleGroupToFrontLocked(gs *groupSketch) {
	if !gs.inIdle || tt.idleGroupHead == gs {
		return
	}
	tt.unlinkIdleGroupLocked(gs)
	tt.pushFrontIdleGroupLocked(gs)
}

func (tt *telemetryTracker) getOrCreateGroupLocked(scope [16]byte) *groupSketch {
	if gs, ok := tt.groups[scope]; ok {
		if gs.inIdle {
			tt.moveIdleGroupToFrontLocked(gs)
		}
		return gs
	}
	var gs *groupSketch
	if len(tt.groups) >= maxSketchGroups {
		// O(1) eviction of least-recently-used idle (backlog <= 0) group sketch,
		// reusing the ~8.5 KiB struct in-place to eliminate allocation churn.
		victim := tt.idleGroupTail
		if victim == nil {
			return nil
		}
		tt.unlinkIdleGroupLocked(victim)
		delete(tt.groups, victim.scope)
		*victim = groupSketch{scope: scope}
		gs = victim
	} else {
		gs = &groupSketch{scope: scope}
	}
	tt.groups[scope] = gs
	tt.pushFrontIdleGroupLocked(gs)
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

func (tt *telemetryTracker) updateBucketDepthLocked(scope [16]byte, oldDepth, newDepth int64) {
	if oldDepth == newDepth {
		return
	}
	gs, ok := tt.groups[scope]
	if !ok {
		if newDepth <= 0 {
			return
		}
		if len(tt.groups) >= maxSketchGroups && tt.idleGroupTail == nil {
			return
		}
		gs = tt.getOrCreateGroupLocked(scope)
		if gs == nil {
			return
		}
		gs.hist.UpdateDepth(0, newDepth)
		gs.backlog = newDepth
		if gs.backlog > 0 {
			tt.unlinkIdleGroupLocked(gs)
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
		tt.unlinkIdleGroupLocked(gs)
	} else if prevBacklog > 0 && gs.backlog <= 0 {
		tt.pushFrontIdleGroupLocked(gs)
	} else if gs.backlog <= 0 {
		tt.moveIdleGroupToFrontLocked(gs)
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

func (tt *telemetryTracker) recordEnqueueLocked(ptr PointerKey, keyHash uint64, keySample []byte) {
	w := tt.cur
	w.hll.AddHash(keyHash)
	w.accounts.add(ptr.Scope.L1, 1, 0, 0, 0, 0)
	w.envs.add(envScopeKey{L1: ptr.Scope.L1, L2: ptr.Scope.L2}, 1, 0, 0, 0, 0)
	w.funcs.add(ptr.Scope, 1, 0, 0, 0, 0)
	w.hotKeys.add(ptr, 1, 0, 0, 0, 0)
	if a := w.envAccum(ptr.Scope); a != nil {
		a.enqueues++
	}
	if a := w.funcAccum(ptr.Scope); a != nil {
		a.enqueues++
	}
	if gs := tt.getOrCreateGroupLocked(ptr.Scope.L4); gs != nil {
		if gs.hll.addHashChanged(keyHash) {
			gs.hllGen++
			gs.estDirty = true
		}
		gs.topK.Observe(keyHash, keySample, 1)
		gs.totalObserved++
	}
}

func (tt *telemetryTracker) recordClaimLocked(ptr PointerKey, sysLatMS, sojLatMS int64) {
	if sysLatMS < 0 {
		sysLatMS = 0
	}
	if sojLatMS < 0 {
		sojLatMS = 0
	}
	qWait := sysLatMS + sojLatMS

	w := tt.cur
	w.accounts.add(ptr.Scope.L1, 0, 1, 0, 0, 0)
	w.envs.add(envScopeKey{L1: ptr.Scope.L1, L2: ptr.Scope.L2}, 0, 1, 0, 0, 0)
	w.funcs.add(ptr.Scope, 0, 1, 0, 0, 0)
	w.hotKeys.add(ptr, 0, 1, 0, 0, 0)
	w.sysLat[log16Bin(sysLatMS)]++
	w.sojLat[log16Bin(sojLatMS)]++
	if a := w.envAccum(ptr.Scope); a != nil {
		a.claims++
		a.sumSystemWaitMS += sysLatMS
		a.sumSojournWaitMS += sojLatMS
		a.sumQueueWaitMS += qWait
	}
	if a := w.funcAccum(ptr.Scope); a != nil {
		a.claims++
		a.sumSystemWaitMS += sysLatMS
		a.sumSojournWaitMS += sojLatMS
		a.sumQueueWaitMS += qWait
	}
}

func (tt *telemetryTracker) recordAckLocked(ptr PointerKey, execDurMS int64) {
	if execDurMS < 0 {
		execDurMS = 0
	}
	w := tt.cur
	w.accounts.add(ptr.Scope.L1, 0, 0, 1, 0, 0)
	w.envs.add(envScopeKey{L1: ptr.Scope.L1, L2: ptr.Scope.L2}, 0, 0, 1, 0, 0)
	w.funcs.add(ptr.Scope, 0, 0, 1, 0, 0)
	w.hotKeys.add(ptr, 0, 0, 1, 0, 0)
	w.execDur[log16Bin(execDurMS)]++
	if a := w.envAccum(ptr.Scope); a != nil {
		a.acks++
		a.sumExecTimeMS += execDurMS
	}
	if a := w.funcAccum(ptr.Scope); a != nil {
		a.acks++
		a.sumExecTimeMS += execDurMS
	}
}

func (tt *telemetryTracker) advanceLocked(nowMS int64) {
	if tt.curStartMS == 0 {
		tt.curStartMS = nowMS
		return
	}
	elapsed := nowMS - tt.curStartMS
	if elapsed < topKWindowMS {
		return
	}
	if elapsed >= 2*topKWindowMS {
		tt.cur.reset()
		tt.prev.reset()
		tt.hasPrev = false
		tt.curStartMS = nowMS
		return
	}
	// Rotate cur -> prev and clear new cur.
	tt.prev, tt.cur = tt.cur, tt.prev
	tt.cur.reset()
	tt.hasPrev = true
	tt.curStartMS += topKWindowMS
}

func (tt *telemetryTracker) windowSecondsLocked(nowMS int64) float64 {
	if tt.curStartMS == 0 {
		return 1.0
	}
	elapsed := nowMS - tt.curStartMS
	if elapsed < 0 {
		elapsed = 0
	}
	if tt.hasPrev {
		return float64(topKWindowMS+elapsed) / 1000.0
	}
	if elapsed == 0 {
		return 1.0
	}
	return float64(elapsed) / 1000.0
}

func (tt *telemetryTracker) RecordEnqueue(nowMS int64, ptr PointerKey, keyHash uint64, keySample []byte) {
	tt.mu.Lock()
	tt.advanceLocked(nowMS)
	tt.recordEnqueueLocked(ptr, keyHash, keySample)
	tt.mu.Unlock()
}

func (tt *telemetryTracker) RecordClaim(nowMS int64, ptr PointerKey, sysLatMS, sojLatMS int64) {
	tt.mu.Lock()
	tt.advanceLocked(nowMS)
	tt.recordClaimLocked(ptr, sysLatMS, sojLatMS)
	tt.mu.Unlock()
}

func (tt *telemetryTracker) RecordClaimBatch(nowMS int64, ptr PointerKey, items []ClaimedItem) {
	if len(items) == 0 {
		return
	}
	tt.mu.Lock()
	tt.advanceLocked(nowMS)
	for i := range items {
		tt.recordClaimLocked(ptr, items[i].SystemLatencyMS, items[i].SojournLatencyMS)
	}
	tt.mu.Unlock()
}

func (tt *telemetryTracker) RecordAck(nowMS int64, ptr PointerKey, execDurMS int64) {
	tt.mu.Lock()
	tt.advanceLocked(nowMS)
	tt.recordAckLocked(ptr, execDurMS)
	tt.mu.Unlock()
}

func (tt *telemetryTracker) RecordCommitLease(nowMS int64, ackPtr PointerKey, ackExecMS int64, next []EnqueueReq, obsHashes []uint64) {
	tt.mu.Lock()
	tt.advanceLocked(nowMS)
	tt.recordAckLocked(ackPtr, ackExecMS)
	for i := range next {
		tt.recordEnqueueLocked(next[i].Pointer, obsHashes[i], next[i].KeySample)
	}
	tt.mu.Unlock()
}

func (tt *telemetryTracker) RecordPark(nowMS int64, ptr PointerKey) {
	tt.mu.Lock()
	tt.advanceLocked(nowMS)
	w := tt.cur
	w.accounts.add(ptr.Scope.L1, 0, 0, 0, 0, 1)
	w.envs.add(envScopeKey{L1: ptr.Scope.L1, L2: ptr.Scope.L2}, 0, 0, 0, 0, 1)
	w.funcs.add(ptr.Scope, 0, 0, 0, 0, 1)
	w.hotKeys.add(ptr, 0, 0, 0, 0, 1)
	tt.mu.Unlock()
}

func (tt *telemetryTracker) RecordScavenge(nowMS int64, ptr PointerKey, clientID string, provisional bool) {
	var cidBytes []byte
	var cidHash uint64
	if clientID != "" {
		cidBytes = []byte(clientID)
		cidHash = HashItemID(cidBytes)
	}
	tt.mu.Lock()
	tt.advanceLocked(nowMS)
	w := tt.cur
	w.accounts.add(ptr.Scope.L1, 0, 0, 0, 1, 0)
	w.envs.add(envScopeKey{L1: ptr.Scope.L1, L2: ptr.Scope.L2}, 0, 0, 0, 1, 0)
	w.funcs.add(ptr.Scope, 0, 0, 0, 1, 0)
	w.hotKeys.add(ptr, 0, 0, 0, 1, 0)
	if provisional {
		w.clients.add(clientID, 0, 1, 0)
	} else {
		w.clients.add(clientID, 1, 0, 0)
	}
	if a := w.envAccum(ptr.Scope); a != nil {
		a.scavenges++
	}
	if a := w.funcAccum(ptr.Scope); a != nil {
		a.scavenges++
	}
	if clientID != "" {
		if provisional {
			tt.topProvisionalDead.Observe(cidHash, cidBytes, 1)
		} else {
			tt.topDead.Observe(cidHash, cidBytes, 1)
		}
		if ent := tt.getOrCreateClientLocked(clientKeyFromString(clientID)); ent != nil {
			if provisional {
				ent.provisionalDeaths++
			} else {
				ent.confirmedDeaths++
			}
			if nowMS > ent.lastDeathAtMS {
				ent.lastDeathAtMS = nowMS
			}
		}
	}
	tt.mu.Unlock()
}

func (tt *telemetryTracker) RecordStaleTokenReject(nowMS int64, clientID string) {
	if clientID == "" {
		return
	}
	b := []byte(clientID)
	h := HashItemID(b)
	ck := clientKeyFromString(clientID)
	tt.mu.Lock()
	tt.advanceLocked(nowMS)
	tt.cur.clients.add(clientID, 0, 0, 1)
	tt.topZombie.Observe(h, b, 1)
	if ent := tt.getOrCreateClientLocked(ck); ent != nil {
		ent.staleTokenRejects++
		if nowMS > ent.lastDeathAtMS {
			ent.lastDeathAtMS = nowMS
		}
	}
	tt.mu.Unlock()
}

func (tt *telemetryTracker) AdjustClientActiveKey(key clientKey, delta int64) {
	if key.isEmpty() || delta == 0 {
		return
	}
	tt.mu.Lock()
	tt.adjustClientActiveLocked(key, delta)
	tt.mu.Unlock()
}

func (tt *telemetryTracker) AdjustClientActive(clientID string, delta int64) {
	if clientID == "" || delta == 0 {
		return
	}
	tt.AdjustClientActiveKey(clientKeyFromString(clientID), delta)
}

func (tt *telemetryTracker) UpdateBucketDepth(scope [16]byte, oldDepth, newDepth int64) {
	if oldDepth == newDepth {
		return
	}
	tt.mu.Lock()
	tt.updateBucketDepthLocked(scope, oldDepth, newDepth)
	tt.mu.Unlock()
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
		t.telemetry.mu.Lock()
		t.telemetry.replayApplyLocked(t.applyTelem)
		t.telemetry.mu.Unlock()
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

func (tt *telemetryTracker) replayApplyLocked(buf []applyTelemetry) {
	for i := range buf {
		e := &buf[i]
		tt.updateBucketDepthLocked(e.scope, e.oldDepth, e.newDepth)
		tt.adjustClientActiveLocked(e.client, e.delta)
	}
}

// unlockCommit unlocks cmu and replays the telemetry that apply buffered while
// cmu was locked.  tt.mu is locked before cmu is unlocked, so the next drain
// cannot replay its entries ahead of these.  every cmu unlock after a drain
// must use it, or the buffered entries reach the tracker late.
func (t *Table) unlockCommit() {
	if len(t.applyTelem) == 0 {
		t.cmu.Unlock()
		return
	}
	tt := t.telemetry
	tt.mu.Lock()
	buf := t.applyTelem
	t.applyTelem = t.applyTelemSpare[:0]
	t.applyTelemSpare = nil
	t.cmu.Unlock()
	tt.replayApplyLocked(buf)
	t.applyTelemSpare = buf[:0]
	tt.mu.Unlock()
}

func (tt *telemetryTracker) RotateHLL() {
	tt.mu.Lock()
	for _, gs := range tt.groups {
		gs.hll.Rotate()
		gs.hllGen++
		gs.estDirty = true
	}
	tt.mu.Unlock()
}

func (tt *telemetryTracker) GroupSketches(groupScope [16]byte) (GroupSketchesSnapshot, bool) {
	tt.mu.Lock()
	gs, ok := tt.groups[groupScope]
	if !ok {
		tt.mu.Unlock()
		return GroupSketchesSnapshot{}, false
	}
	snap := GroupSketchesSnapshot{
		GroupScope:    groupScope,
		HLLCur:        gs.hll.Cur.Regs,
		HLLPrev:       gs.hll.Prev.Regs,
		TopKeys:       gs.topK.TopK(TopKCapacity),
		TotalObserved: gs.totalObserved,
		DepthHistogram: gs.hist.Bins,
		BacklogSize:   gs.backlog,
	}
	hasPrev := gs.hll.hasPrev
	dirty := gs.estDirty
	cachedEst := gs.cachedEst
	gen := gs.hllGen
	tt.mu.Unlock()

	if !dirty {
		snap.EstimatedUniqueKeys = cachedEst
		return snap, true
	}
	var est float64
	if !hasPrev {
		est = estimateHLLRegs(&snap.HLLCur)
	} else {
		var combined [HLLRegisters]uint8
		for i := 0; i < HLLRegisters; i++ {
			combined[i] = max(snap.HLLCur[i], snap.HLLPrev[i])
		}
		est = estimateHLLRegs(&combined)
	}
	snap.EstimatedUniqueKeys = est
	tt.mu.Lock()
	if cur := tt.groups[groupScope]; cur == gs && cur.hllGen == gen {
		cur.cachedEst = est
		cur.estDirty = false
	}
	tt.mu.Unlock()
	return snap, true
}

func (tt *telemetryTracker) ClientDeathSnapshot() ClientDeathSnapshot {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	clients := make([]ClientDeathEntry, 0, len(tt.clients))
	for _, ent := range tt.clients {
		clients = append(clients, ClientDeathEntry{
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
	return ClientDeathSnapshot{
		TopDeadClients:             tt.topDead.TopK(TopKCapacity),
		TopProvisionalDeathClients: tt.topProvisionalDead.TopK(TopKCapacity),
		TopZombieClients:           tt.topZombie.TopK(TopKCapacity),
		Clients:                    clients,
	}
}

func (tt *telemetryTracker) Clear() {
	tt.mu.Lock()
	tt.cur.reset()
	tt.prev.reset()
	tt.curStartMS = 0
	tt.hasPrev = false
	clear(tt.groups)
	tt.idleGroupHead = nil
	tt.idleGroupTail = nil
	tt.topDead = SpaceSavingTopK{}
	tt.topProvisionalDead = SpaceSavingTopK{}
	tt.topZombie = SpaceSavingTopK{}
	clear(tt.clients)
	tt.idleClientHead = nil
	tt.idleClientTail = nil
	tt.mu.Unlock()
}

// FunctionRates returns the rolling mean execution time (ms) and completion
// rate (acks/sec) for scope across the active cur+prev telemetry windows.
func (tt *telemetryTracker) FunctionRates(nowMS int64, scope ScopePath) (meanExecMS float64, completionRate float64) {
	tt.mu.Lock()
	tt.advanceLocked(nowMS)
	winSec := tt.windowSecondsLocked(nowMS)
	var acks, sumExecMS int64
	if a := tt.cur.funcLL[scope]; a != nil {
		acks += a.acks
		sumExecMS += a.sumExecTimeMS
	}
	if tt.hasPrev {
		if a := tt.prev.funcLL[scope]; a != nil {
			acks += a.acks
			sumExecMS += a.sumExecTimeMS
		}
	}
	tt.mu.Unlock()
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

func bucketDepthBetter(a, b BucketRankingEntry) bool {
	if a.Depth != b.Depth {
		return a.Depth > b.Depth
	}
	return a.Pointer.RouteHash() < b.Pointer.RouteHash()
}

func bucketCardBetter(a, b BucketRankingEntry) bool {
	if a.EstCardinality != b.EstCardinality {
		return a.EstCardinality > b.EstCardinality
	}
	if a.Depth != b.Depth {
		return a.Depth > b.Depth
	}
	return a.Pointer.RouteHash() < b.Pointer.RouteHash()
}

func bucketBurndownBetter(a, b BucketRankingEntry) bool {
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
	items    []BucketRankingEntry
	limit    int
	better   func(a, b BucketRankingEntry) bool
	worstIdx int
}

func newTopNBuckets(limit int, better func(a, b BucketRankingEntry) bool) topNBuckets {
	return topNBuckets{
		items:    make([]BucketRankingEntry, 0, limit),
		limit:    limit,
		better:   better,
		worstIdx: -1,
	}
}

func (tb *topNBuckets) wouldAccept(cand BucketRankingEntry) bool {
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

func (tb *topNBuckets) insert(entry BucketRankingEntry) {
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

func (tb *topNBuckets) finalize() []BucketRankingEntry {
	if len(tb.items) == 0 {
		return nil
	}
	sort.Slice(tb.items, func(i, j int) bool {
		return tb.better(tb.items[i], tb.items[j])
	})
	return tb.items
}

func envMatchesScopeFilter(k envScopeKey, scope ScopePath, level uint8) bool {
	var zero [16]byte
	switch level {
	case ScopeLevelL1:
		return k.L1 == scope.L1
	case ScopeLevelL2:
		if k.L2 != scope.L2 {
			return false
		}
		return scope.L1 == zero || k.L1 == scope.L1
	case ScopeLevelL3, ScopeLevelL4:
		if scope.L1 != zero && k.L1 != scope.L1 {
			return false
		}
		return scope.L2 == zero || k.L2 == scope.L2
	default:
		return false
	}
}

func accountMatchesScopeFilter(acct [16]byte, scope ScopePath, level uint8) bool {
	var zero [16]byte
	if level == ScopeLevelL1 {
		return acct == scope.L1
	}
	return scope.L1 == zero || acct == scope.L1
}

// TelemetrySnapshot returns a pure-DRAM, cross-shard mergeable snapshot of
// rolling Top-K traffic, 16-bin histograms, per-bucket Top-K rankings, and
// per-Env / per-Function Little's Law (L = λ · W) diagnostics.
func (t *Table) TelemetrySnapshot(nowMS int64, opts TopKOptions) TopKSnapshot {
	if nowMS <= 0 {
		nowMS = t.clock.NowMS()
	}
	topN := normalizeTopN(opts.TopN)
	bucketTopN := normalizeBucketTopN(opts.TopN)
	hasScopeFilter := opts.FilterScope != nil && isValidScopeLevel(opts.FilterLevel)

	// 1. Snapshot rolling cur + prev windows under telemetry mutex first so
	//    per-function rolling rates (fnLLMap) are available as fallbacks when
	//    computing per-bucket burndown during the stripe walk.
	t.telemetry.mu.Lock()
	t.telemetry.advanceLocked(nowMS)
	winSec := t.telemetry.windowSecondsLocked(nowMS)

	var snap TopKSnapshot
	snap.WindowSeconds = winSec

	windows := []*telemetryHalfWindow{t.telemetry.cur}
	if t.telemetry.hasPrev {
		windows = append(windows, t.telemetry.prev)
	}

	// Combine HLL + histograms (HLL estimation runs strictly outside tt.mu).
	for _, w := range windows {
		for i := 0; i < HLLRegisters; i++ {
			if w.hll.Regs[i] > snap.HLLRegs[i] {
				snap.HLLRegs[i] = w.hll.Regs[i]
			}
		}
		for i := 0; i < 16; i++ {
			snap.SystemLatencyBinsMS[i] += w.sysLat[i]
			snap.SojournLatencyBinsMS[i] += w.sojLat[i]
			snap.ExecDurationBinsMS[i] += w.execDur[i]
		}
	}

	// Merge Top-K accounts, envs, functions, hot keys, clients across cur+prev.
	acctMap := make(map[[16]byte]*AccountTrafficEntry)
	envMap := make(map[envScopeKey]*EnvTrafficEntry)
	fnMap := make(map[ScopePath]*FunctionTrafficEntry)
	hkMap := make(map[PointerKey]*HotKeyEntry)
	clMap := make(map[string]*ClientTrafficEntry)

	envLLMap := make(map[envScopeKey]*LittlesLawMetrics)
	fnLLMap := make(map[ScopePath]*LittlesLawMetrics)

	for _, w := range windows {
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
				cur = &AccountTrafficEntry{AccountID: e.key}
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
				cur = &EnvTrafficEntry{AccountID: e.key.L1, EnvID: e.key.L2}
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
			if hasScopeFilter && !pointerMatchesScopePath(PointerKey{Scope: e.key}, *opts.FilterScope, opts.FilterLevel) {
				continue
			}
			cur := fnMap[e.key]
			if cur == nil {
				cur = &FunctionTrafficEntry{Scope: e.key}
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
				cur = &HotKeyEntry{Pointer: e.key}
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
		for i := 0; i < w.clients.n; i++ {
			e := &w.clients.entries[i]
			cur := clMap[e.clientID]
			if cur == nil {
				cur = &ClientTrafficEntry{ClientID: e.clientID}
				clMap[e.clientID] = cur
			}
			cur.ConfirmedDeaths += e.confirmedDeaths
			cur.ProvisionalDeaths += e.provisionalDeaths
			cur.StaleTokenRejects += e.staleRejects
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
				m = &LittlesLawMetrics{Scope: acc.scope}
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
		for sc, acc := range w.funcLL {
			if opts.FilterAccount != nil && sc.L1 != *opts.FilterAccount {
				continue
			}
			if hasScopeFilter && !pointerMatchesScopePath(PointerKey{Scope: sc}, *opts.FilterScope, opts.FilterLevel) {
				continue
			}
			m := fnLLMap[sc]
			if m == nil {
				m = &LittlesLawMetrics{Scope: sc}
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
	type groupEst struct {
		grp [16]byte
		est int64
	}
	type dirtyGroupSnap struct {
		grp     [16]byte
		gs      *groupSketch
		gen     uint64
		prevIdx int
		cur     [HLLRegisters]uint8
		estF    float64
	}
	var groupEsts []groupEst
	var dirtyGroups []dirtyGroupSnap
	var dirtyPrevRegs [][HLLRegisters]uint8
	if len(t.telemetry.groups) > 0 {
		groupEsts = make([]groupEst, 0, len(t.telemetry.groups))
		for grp, gs := range t.telemetry.groups {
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
				grp:     grp,
				gs:      gs,
				gen:     gs.hllGen,
				prevIdx: prevIdx,
				cur:     gs.hll.Cur.Regs,
			})
		}
	}
	t.telemetry.mu.Unlock()

	// Run all HLL estimations strictly OUTSIDE telemetryTracker.mu so
	// TelemetrySnapshot never blocks foreground Enqueue/Claim/Ack apply.
	snap.RollingUniqueKeys = uint64(math.Round(estimateHLLRegs(&snap.HLLRegs)))
	if len(dirtyGroups) > 0 {
		for i := range dirtyGroups {
			d := &dirtyGroups[i]
			if d.prevIdx >= 0 {
				prev := &dirtyPrevRegs[d.prevIdx]
				for r := 0; r < HLLRegisters; r++ {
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
		t.telemetry.mu.Lock()
		for i := range dirtyGroups {
			d := &dirtyGroups[i]
			if cur := t.telemetry.groups[d.grp]; cur == d.gs && cur.hllGen == d.gen {
				cur.cachedEst = d.estF
				cur.estDirty = false
			}
		}
		t.telemetry.mu.Unlock()
	}

	// 2. Collect live L (BacklogSize, InProgCount) per Env & Function, live
	//    BucketDepthBins, and Top-K bucket rankings (Depth, Cardinality,
	//    Burndown) by locking one QueueStripe at a time (never nesting locks).
	type liveL struct {
		scope   ScopePath
		backlog int64
		inProg  int64
	}
	envLive := make(map[envScopeKey]*liveL)
	funcLive := make(map[ScopePath]*liveL)
	funcBuckets := make(map[ScopePath]int64)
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
			bl := ps.backlog()
			ip := ps.inProgCount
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
					burndownSec, burndownKnown, _ = ps.computeBurndownLocked(nowMS, fnMeanExecMS, fnCompRate)
				}
				probe := BucketRankingEntry{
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
					full := ps.bucketRankingEntryLocked(nowMS, fnMeanExecMS, fnCompRate, bucketRankingTopKeysCap)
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
				el = &liveL{scope: ScopePath{L1: ptr.Scope.L1, L2: ptr.Scope.L2}}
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
			m = &LittlesLawMetrics{Scope: l.scope}
			envLLMap[k] = m
		}
		m.BacklogSize += l.backlog
		m.InProgCount += l.inProg
	}
	for sc, l := range funcLive {
		m := fnLLMap[sc]
		if m == nil {
			m = &LittlesLawMetrics{Scope: sc}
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

	return snap
}

func finalizeAccountTraffic(m map[[16]byte]*AccountTrafficEntry, winSec float64, topN int) []AccountTrafficEntry {
	out := make([]AccountTrafficEntry, 0, len(m))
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

func finalizeEnvTraffic(m map[envScopeKey]*EnvTrafficEntry, winSec float64, topN int) []EnvTrafficEntry {
	out := make([]EnvTrafficEntry, 0, len(m))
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

func finalizeFunctionTraffic(m map[ScopePath]*FunctionTrafficEntry, winSec float64, topN int) []FunctionTrafficEntry {
	out := make([]FunctionTrafficEntry, 0, len(m))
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

func finalizeHotKeyTraffic(m map[PointerKey]*HotKeyEntry, winSec float64, topN int) []HotKeyEntry {
	out := make([]HotKeyEntry, 0, len(m))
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

func finalizeClientTraffic(m map[string]*ClientTrafficEntry, winSec float64, topN int) []ClientTrafficEntry {
	out := make([]ClientTrafficEntry, 0, len(m))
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

func finalizeLittlesLaw[K comparable](m map[K]*LittlesLawMetrics, winSec float64) []LittlesLawMetrics {
	out := make([]LittlesLawMetrics, 0, len(m))
	for _, e := range m {
		e.computeDerived(winSec)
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
func MergeTopKSnapshots(snaps ...TopKSnapshot) TopKSnapshot {
	var out TopKSnapshot
	if len(snaps) == 0 {
		return out
	}

	acctMap := make(map[[16]byte]*AccountTrafficEntry)
	envMap := make(map[envScopeKey]*EnvTrafficEntry)
	fnMap := make(map[ScopePath]*FunctionTrafficEntry)
	hkMap := make(map[PointerKey]*HotKeyEntry)
	clMap := make(map[string]*ClientTrafficEntry)
	envLLMap := make(map[envScopeKey]*LittlesLawMetrics)
	fnLLMap := make(map[ScopePath]*LittlesLawMetrics)
	depthBuckets := make(map[PointerKey]*BucketRankingEntry)
	cardBuckets := make(map[PointerKey]*BucketRankingEntry)
	burndownBuckets := make(map[PointerKey]*BucketRankingEntry)

	for i := range snaps {
		s := &snaps[i]
		if s.WindowSeconds > out.WindowSeconds {
			out.WindowSeconds = s.WindowSeconds
		}
		out.BacklogSize += s.BacklogSize
		out.InProgCount += s.InProgCount
		if s.MaxFunctionKeys > out.MaxFunctionKeys {
			out.MaxFunctionKeys = s.MaxFunctionKeys
		}
		for j := 0; j < HLLRegisters; j++ {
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
				cur = &AccountTrafficEntry{AccountID: e.AccountID}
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
				cur = &EnvTrafficEntry{AccountID: e.AccountID, EnvID: e.EnvID}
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
				cur = &FunctionTrafficEntry{Scope: e.Scope}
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
				cur = &HotKeyEntry{Pointer: e.Pointer}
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
				cur = &ClientTrafficEntry{ClientID: e.ClientID}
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
				cur = &LittlesLawMetrics{Scope: e.Scope}
				envLLMap[k] = cur
			}
			mergeLittlesTotals(cur, &e)
		}
		for _, e := range s.FunctionLittlesLaw {
			cur := fnLLMap[e.Scope]
			if cur == nil {
				cur = &LittlesLawMetrics{Scope: e.Scope}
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
	return out
}

func cloneBucketRankingEntry(e BucketRankingEntry) BucketRankingEntry {
	cp := e
	if len(e.TopKeys) > 0 {
		cp.TopKeys = make([]TopKeyEntry, len(e.TopKeys))
		for i, k := range e.TopKeys {
			cp.TopKeys[i] = TopKeyEntry{
				KeyHash:   k.KeyHash,
				KeySample: cloneBytes(k.KeySample),
				Count:     k.Count,
				Error:     k.Error,
			}
		}
	}
	return cp
}

func mergeBucketRankingInto(dst map[PointerKey]*BucketRankingEntry, src []BucketRankingEntry) {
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

func finalizeMergedBuckets(m map[PointerKey]*BucketRankingEntry, better func(a, b BucketRankingEntry) bool, onlyKnownBurndown bool, topN int) []BucketRankingEntry {
	if len(m) == 0 {
		return nil
	}
	out := make([]BucketRankingEntry, 0, len(m))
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

func mergeLittlesTotals(dst, src *LittlesLawMetrics) {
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
