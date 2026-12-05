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
	// TopN limits each returned Top-K list (defaults to 20, capped at 100).
	TopN int
	// FilterAccount optionally restricts returned entries to Scope.L1 == FilterAccount.
	FilterAccount *[16]byte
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

// telemetryTracker maintains rolling 5-10m half-window sketches, latency
// histograms, and Little's Law accumulators in pure DRAM (0 WAL/NVMe).
type telemetryTracker struct {
	mu         sync.Mutex
	cur        *telemetryHalfWindow
	prev       *telemetryHalfWindow
	curStartMS int64
	hasPrev    bool
}

func newTelemetryTracker() *telemetryTracker {
	return &telemetryTracker{
		cur:  newTelemetryHalfWindow(),
		prev: newTelemetryHalfWindow(),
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

func (tt *telemetryTracker) RecordEnqueue(nowMS int64, ptr PointerKey, keyHash uint64) {
	tt.mu.Lock()
	tt.advanceLocked(nowMS)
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
	tt.mu.Unlock()
}

func (tt *telemetryTracker) RecordClaim(nowMS int64, ptr PointerKey, sysLatMS, sojLatMS int64) {
	if sysLatMS < 0 {
		sysLatMS = 0
	}
	if sojLatMS < 0 {
		sojLatMS = 0
	}
	qWait := sysLatMS + sojLatMS

	tt.mu.Lock()
	tt.advanceLocked(nowMS)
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
	tt.mu.Unlock()
}

func (tt *telemetryTracker) RecordAck(nowMS int64, ptr PointerKey, execDurMS int64) {
	if execDurMS < 0 {
		execDurMS = 0
	}
	tt.mu.Lock()
	tt.advanceLocked(nowMS)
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
	tt.mu.Unlock()
}

func (tt *telemetryTracker) RecordZombie(nowMS int64, clientID string) {
	if clientID == "" {
		return
	}
	tt.mu.Lock()
	tt.advanceLocked(nowMS)
	tt.cur.clients.add(clientID, 0, 0, 1)
	tt.mu.Unlock()
}

func (tt *telemetryTracker) Clear() {
	tt.mu.Lock()
	tt.cur.reset()
	tt.prev.reset()
	tt.curStartMS = 0
	tt.hasPrev = false
	tt.mu.Unlock()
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

// TelemetrySnapshot returns a pure-DRAM, cross-shard mergeable snapshot of
// rolling Top-K traffic, 16-bin histograms, and per-Env / per-Function
// Little's Law (L = λ · W) diagnostics.
func (t *Table) TelemetrySnapshot(nowMS int64, opts TopKOptions) TopKSnapshot {
	if nowMS <= 0 {
		nowMS = t.clock.NowMS()
	}
	topN := normalizeTopN(opts.TopN)

	// 1. Collect live L (BacklogSize, InProgCount) per Env & Function and live
	//    BucketDepthBins by locking one QueueStripe at a time.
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

	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if opts.FilterAccount != nil && ptr.Scope.L1 != *opts.FilterAccount {
				continue
			}
			bl := ps.backlog()
			ip := ps.inProgCount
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

	// KeysPerFunctionBins from per-group HLL estimates (falling back to live bucket count).
	var keysPerFuncBins [16]int64
	var maxFuncKeys int64
	t.sketches.mu.Lock()
	seenFuncGroup := make(map[[16]byte]bool)
	for grp, gs := range t.sketches.groups {
		est := int64(math.Round(gs.hll.Estimate()))
		if est <= 0 {
			continue
		}
		if opts.FilterAccount != nil {
			// Check if grp belongs to any live function in FilterAccount.
			matched := false
			for sc := range funcLive {
				if sc.L4 == grp {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		seenFuncGroup[grp] = true
		keysPerFuncBins[log16Bin(est)]++
		if est > maxFuncKeys {
			maxFuncKeys = est
		}
	}
	t.sketches.mu.Unlock()
	for sc, cnt := range funcBuckets {
		if seenFuncGroup[sc.L4] || cnt <= 0 {
			continue
		}
		keysPerFuncBins[log16Bin(cnt)]++
		if cnt > maxFuncKeys {
			maxFuncKeys = cnt
		}
	}

	// 2. Snapshot rolling cur + prev windows under telemetry mutex.
	t.telemetry.mu.Lock()
	t.telemetry.advanceLocked(nowMS)
	winSec := t.telemetry.windowSecondsLocked(nowMS)

	var snap TopKSnapshot
	snap.WindowSeconds = winSec
	snap.BacklogSize = totalBacklog
	snap.InProgCount = totalInProg
	snap.TotalWIP = totalBacklog + totalInProg
	snap.BucketDepthBins = bucketDepthBins
	snap.KeysPerFunctionBins = keysPerFuncBins
	snap.MaxFunctionKeys = maxFuncKeys

	windows := []*telemetryHalfWindow{t.telemetry.cur}
	if t.telemetry.hasPrev {
		windows = append(windows, t.telemetry.prev)
	}

	// Combine HLL + histograms.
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
	snap.RollingUniqueKeys = uint64(math.Round(estimateHLLRegs(&snap.HLLRegs)))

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
	t.telemetry.mu.Unlock()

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
	out.EnvLittlesLaw = finalizeLittlesLaw(envLLMap, out.WindowSeconds)
	out.FunctionLittlesLaw = finalizeLittlesLaw(fnLLMap, out.WindowSeconds)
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
