package queuev2

import (
	"bytes"
	"context"
	"math"
	"math/bits"
	"slices"
	"sort"
	"sync"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
)

const (
	bucketAckWindowMS       int64   = 30_000
	bucketExecEMAAlpha      float64 = 0.2
	defaultTelemetryTopN            = 20
	maxTelemetryTopN                = 100
	defaultBucketTopN               = 16
	bucketRankingTopKeysCap         = 5
	telemetryWindowSec              = 60.0
	hllAlphaM4096                   = 0.7213 / (1.0 + 1.079/float64(queue.HLLRegisters))
	maxTrackedClients               = 4096
	maxTrackedGroups                = 4096
	maxTrackedTrafficKeys           = 4096
)

func observabilityKeyHash(req queue.EnqueueReq) uint64 {
	if req.RawKeyHash != 0 {
		return req.RawKeyHash
	}
	if len(req.KeySample) > 0 {
		return xxhash.Sum64(req.KeySample)
	}
	if req.Pointer.KeyHash != 0 {
		return req.Pointer.KeyHash
	}
	return req.Pointer.RouteHash()
}

func log2HistBin(v int64) int {
	if v <= 1 {
		return 0
	}
	b := bits.Len64(uint64(v - 1))
	if b >= queue.DepthHistBins {
		return queue.DepthHistBins - 1
	}
	return b
}

func hllAddHash(regs *[queue.HLLRegisters]uint8, hash uint64) {
	idx := hash >> (64 - queue.HLLPrecision)
	w := (hash << queue.HLLPrecision) | (uint64(1) << (queue.HLLPrecision - 1))
	rho := uint8(bits.LeadingZeros64(w) + 1)
	if rho > regs[idx] {
		regs[idx] = rho
	}
}

func hllEstimate(regs *[queue.HLLRegisters]uint8) float64 {
	var sum float64
	var zeros int
	for i := 0; i < queue.HLLRegisters; i++ {
		v := regs[i]
		if v == 0 {
			zeros++
		}
		sum += math.Ldexp(1.0, -int(v))
	}
	if zeros == queue.HLLRegisters {
		return 0
	}
	m := float64(queue.HLLRegisters)
	est := hllAlphaM4096 * m * m / sum
	if est <= 2.5*m && zeros > 0 {
		return m * math.Log(m/float64(zeros))
	}
	return est
}

// Feed desc.Store pointer-free side tables under stripe lock.

func observePointerSketchLocked(st *partitionStripe, h desc.QueueHandle, rawKeyHash uint64, keySample []byte) {
	if rawKeyHash == 0 {
		return
	}
	sk, _ := st.store.GetSketchSide(h)
	if sk.FirstRawKeyHash == 0 {
		sk.FirstRawKeyHash = rawKeyHash
		sk.FirstKeyCount = 1
		if len(keySample) > 0 {
			sk.SetFirstKeySample(keySample)
		}
		_ = st.store.SetSketchSide(h, sk)
		return
	}
	if sk.FirstRawKeyHash == rawKeyHash {
		sk.FirstKeyCount++
		if sk.FirstKeySampleLen == 0 && len(keySample) > 0 {
			sk.SetFirstKeySample(keySample)
		}
		_ = st.store.SetSketchSide(h, sk)
		return
	}
	// Update bounded 4-slot heavy-hitter table inline inside SketchSide.
	for i := range sk.HeavyKeyHash {
		if sk.HeavyKeyHash[i] == rawKeyHash {
			if sk.HeavyKeyCount[i] < math.MaxUint32 {
				sk.HeavyKeyCount[i]++
			}
			_ = st.store.SetSketchSide(h, sk)
			return
		}
	}
	minIdx := -1
	for i := range sk.HeavyKeyHash {
		if sk.HeavyKeyHash[i] == 0 {
			sk.HeavyKeyHash[i] = rawKeyHash
			sk.HeavyKeyCount[i] = 1
			_ = st.store.SetSketchSide(h, sk)
			return
		}
		if minIdx < 0 || sk.HeavyKeyCount[i] < sk.HeavyKeyCount[minIdx] {
			minIdx = i
		}
	}
	if minIdx >= 0 {
		sk.HeavyKeyHash[minIdx] = rawKeyHash
		if sk.HeavyKeyCount[minIdx] < math.MaxUint32 {
			sk.HeavyKeyCount[minIdx]++
		}
		_ = st.store.SetSketchSide(h, sk)
	}
}

func recordPointerAckTelemetryLocked(st *partitionStripe, h desc.QueueHandle, nowMS, execMS int64) {
	if execMS < 0 {
		execMS = 0
	}
	ts, _ := st.store.GetTelemetrySide(h)
	if !ts.HasExecEMA {
		ts.EMAExecMS = float64(execMS)
		ts.HasExecEMA = true
	} else {
		ts.EMAExecMS = bucketExecEMAAlpha*float64(execMS) + (1.0-bucketExecEMAAlpha)*ts.EMAExecMS
	}

	winIdx := nowMS / bucketAckWindowMS
	if ts.AckWinIdx == 0 && ts.AckWinCur == 0 && ts.AckWinPrev == 0 {
		ts.AckWinIdx = winIdx
		ts.AckWinCur = 1
	} else if winIdx == ts.AckWinIdx {
		ts.AckWinCur++
	} else if winIdx == ts.AckWinIdx+1 {
		ts.AckWinPrev = ts.AckWinCur
		ts.AckWinCur = 1
		ts.AckWinIdx = winIdx
	} else if winIdx > ts.AckWinIdx+1 {
		ts.AckWinPrev = 0
		ts.AckWinCur = 1
		ts.AckWinIdx = winIdx
	} else {
		ts.AckWinCur++
	}
	if nowMS > ts.LastAckMS {
		ts.LastAckMS = nowMS
	}
	_ = st.store.SetTelemetrySide(h, ts)
}

func bucketCompletionRate(ts desc.TelemetrySide, nowMS int64) float64 {
	if ts.AckWinCur == 0 && ts.AckWinPrev == 0 {
		return 0
	}
	if ts.LastAckMS > 0 && nowMS-ts.LastAckMS >= 2*bucketAckWindowMS {
		return 0
	}
	curIdx := nowMS / bucketAckWindowMS
	delta := curIdx - ts.AckWinIdx
	if delta >= 2 {
		return 0
	}
	var cur, prev uint32
	var elapsedInCurMS int64
	if delta <= 0 {
		cur = ts.AckWinCur
		prev = ts.AckWinPrev
		elapsedInCurMS = maxInt64(0, nowMS-ts.AckWinIdx*bucketAckWindowMS)
		if elapsedInCurMS > bucketAckWindowMS {
			elapsedInCurMS = bucketAckWindowMS
		}
	} else {
		cur = 0
		prev = ts.AckWinCur
		elapsedInCurMS = maxInt64(0, nowMS-curIdx*bucketAckWindowMS)
		if elapsedInCurMS > bucketAckWindowMS {
			elapsedInCurMS = bucketAckWindowMS
		}
	}
	weight := 1.0 - float64(elapsedInCurMS)/float64(bucketAckWindowMS)
	if weight < 0 {
		weight = 0
	}
	weightedCount := float64(cur) + weight*float64(prev)
	if weightedCount <= 0 {
		return 0
	}
	return weightedCount / (float64(bucketAckWindowMS) / 1000.0)
}

func bucketSketchMetrics(sk desc.SketchSide, has bool, topKeysCap int) (estCard float64, topKeys []queue.TopKeyEntry, totalObs uint64) {
	if !has || sk.FirstRawKeyHash == 0 {
		return 0, nil, 0
	}
	totalObs = sk.FirstKeyCount
	distinct := 1
	entries := make([]queue.TopKeyEntry, 0, 5)
	entries = append(entries, queue.TopKeyEntry{
		KeyHash:   sk.FirstRawKeyHash,
		KeySample: slices.Clone(sk.FirstKeySampleSlice()),
		Count:     sk.FirstKeyCount,
	})
	for i := range sk.HeavyKeyHash {
		if sk.HeavyKeyHash[i] != 0 && sk.HeavyKeyCount[i] > 0 {
			distinct++
			totalObs += uint64(sk.HeavyKeyCount[i])
			entries = append(entries, queue.TopKeyEntry{
				KeyHash: sk.HeavyKeyHash[i],
				Count:   uint64(sk.HeavyKeyCount[i]),
			})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Count != entries[j].Count {
			return entries[i].Count > entries[j].Count
		}
		return entries[i].KeyHash < entries[j].KeyHash
	})
	if topKeysCap > 0 && len(entries) > topKeysCap {
		entries = entries[:topKeysCap]
	}
	return float64(distinct), entries, totalObs
}

func computeBurndown(depth, inProgCount int64, bucketRate, bucketExecMS, funcMeanExecMS, funcCompletionRate float64) (burndownSec float64, known bool, source string) {
	if depth <= 0 {
		return 0, true, "empty"
	}
	if bucketRate > 0 {
		return float64(depth) / bucketRate, true, "bucket_rate"
	}
	if bucketExecMS > 0 {
		conc := maxInt64(1, inProgCount)
		return (float64(depth) * bucketExecMS / 1000.0) / float64(conc), true, "bucket_exec_time"
	}
	if funcCompletionRate > 0 {
		return float64(depth) / funcCompletionRate, true, "function_rate"
	}
	if funcMeanExecMS > 0 {
		conc := maxInt64(1, inProgCount)
		return (float64(depth) * funcMeanExecMS / 1000.0) / float64(conc), true, "function_exec_time"
	}
	return 0, false, "unknown"
}

// Pure-DRAM observability store (strict leaf sync.Mutex, zero NVMe/WAL writes).

type groupSketchState struct {
	groupScope    [16]byte
	hllCur        [queue.HLLRegisters]uint8
	hllPrev       [queue.HLLRegisters]uint8
	topKeys       []queue.TopKeyEntry
	totalObserved uint64
	depthHist     [queue.DepthHistBins]uint64
}

type trafficCounters struct {
	enqueues         int64
	claims           int64
	acks             int64
	scavenges        int64
	parks            int64
	sumSystemWaitMS  int64
	sumSojournWaitMS int64
	sumExecTimeMS    int64
}

type funcTrafficState struct {
	scope queue.ScopePath
	trafficCounters
}

type envTrafficKey struct {
	l1 [16]byte
	l2 [16]byte
}

type clientDeathState struct {
	confirmedDeaths   uint64
	provisionalDeaths uint64
	staleTokenRejects uint64
	activeLeases      int64
	lastDeathAtMS     int64
}

type telemetryStore struct {
	mu sync.Mutex

	globalHLL      [queue.HLLRegisters]uint8
	sysLatBinsMS   [16]int64
	sojLatBinsMS   [16]int64
	execDurBinsMS  [16]int64
	groups         map[[16]byte]*groupSketchState
	accounts       map[[16]byte]*trafficCounters
	envs           map[envTrafficKey]*trafficCounters
	functions      map[[16]byte]*funcTrafficState
	hotKeys        map[queue.PointerKey]*trafficCounters
	clients        map[string]*clientDeathState
	lastObservedMS int64
}

func newTelemetryStore() *telemetryStore {
	return &telemetryStore{
		groups:    make(map[[16]byte]*groupSketchState),
		accounts:  make(map[[16]byte]*trafficCounters),
		envs:      make(map[envTrafficKey]*trafficCounters),
		functions: make(map[[16]byte]*funcTrafficState),
		hotKeys:   make(map[queue.PointerKey]*trafficCounters),
		clients:   make(map[string]*clientDeathState),
	}
}

func (t *telemetryStore) recordEnqueue(nowMS int64, ptr queue.PointerKey, rawKeyHash uint64, keySample []byte, newDepth int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if nowMS > t.lastObservedMS {
		t.lastObservedMS = nowMS
	}
	if rawKeyHash != 0 {
		hllAddHash(&t.globalHLL, rawKeyHash)
	}
	if ptr.Scope.L4 != ([16]byte{}) {
		gs := t.groups[ptr.Scope.L4]
		if gs == nil && len(t.groups) < maxTrackedGroups {
			gs = &groupSketchState{groupScope: ptr.Scope.L4}
			t.groups[ptr.Scope.L4] = gs
		}
		if gs != nil {
			if rawKeyHash != 0 {
				hllAddHash(&gs.hllCur, rawKeyHash)
				gs.totalObserved++
				observeTopK(&gs.topKeys, queue.TopKCapacity, rawKeyHash, keySample)
			}
			if newDepth > 0 {
				gs.depthHist[log2HistBin(newDepth)]++
			}
		}
	}
	t.bumpAccountLocked(ptr.Scope.L1).enqueues++
	t.bumpEnvLocked(ptr.Scope.L1, ptr.Scope.L2).enqueues++
	t.bumpFuncLocked(ptr.Scope).enqueues++
	t.bumpHotKeyLocked(ptr).enqueues++
}

func (t *telemetryStore) recordClaim(nowMS int64, ptr queue.PointerKey, atMS int64, clientID string, isProv bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if nowMS > t.lastObservedMS {
		t.lastObservedMS = nowMS
	}
	waitMS := maxInt64(0, nowMS-atMS)
	t.sysLatBinsMS[log2HistBin(waitMS)]++
	t.sojLatBinsMS[log2HistBin(waitMS)]++

	ac := t.bumpAccountLocked(ptr.Scope.L1)
	ac.claims++
	ac.sumSystemWaitMS += waitMS
	ac.sumSojournWaitMS += waitMS

	ev := t.bumpEnvLocked(ptr.Scope.L1, ptr.Scope.L2)
	ev.claims++
	ev.sumSystemWaitMS += waitMS
	ev.sumSojournWaitMS += waitMS

	fn := t.bumpFuncLocked(ptr.Scope)
	fn.claims++
	fn.sumSystemWaitMS += waitMS
	fn.sumSojournWaitMS += waitMS

	t.bumpHotKeyLocked(ptr).claims++

	if !isProv && clientID != "" {
		cs := t.bumpClientLocked(clientID)
		if cs != nil {
			cs.activeLeases++
		}
	}
}

func (t *telemetryStore) recordInProgDelta(clientID string, delta int64) {
	if clientID == "" || delta == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	cs := t.bumpClientLocked(clientID)
	if cs != nil {
		cs.activeLeases += delta
		if cs.activeLeases < 0 {
			cs.activeLeases = 0
		}
	}
}

func (t *telemetryStore) recordAck(nowMS int64, ptr queue.PointerKey, execMS int64) {
	if execMS < 0 {
		execMS = 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if nowMS > t.lastObservedMS {
		t.lastObservedMS = nowMS
	}
	t.execDurBinsMS[log2HistBin(execMS)]++

	ac := t.bumpAccountLocked(ptr.Scope.L1)
	ac.acks++
	ac.sumExecTimeMS += execMS

	ev := t.bumpEnvLocked(ptr.Scope.L1, ptr.Scope.L2)
	ev.acks++
	ev.sumExecTimeMS += execMS

	fn := t.bumpFuncLocked(ptr.Scope)
	fn.acks++
	fn.sumExecTimeMS += execMS

	t.bumpHotKeyLocked(ptr).acks++
}

func (t *telemetryStore) recordPark(nowMS int64, ptr queue.PointerKey) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if nowMS > t.lastObservedMS {
		t.lastObservedMS = nowMS
	}
	t.bumpAccountLocked(ptr.Scope.L1).parks++
	t.bumpEnvLocked(ptr.Scope.L1, ptr.Scope.L2).parks++
	t.bumpFuncLocked(ptr.Scope).parks++
	t.bumpHotKeyLocked(ptr).parks++
}

func (t *telemetryStore) recordScavengeDeath(nowMS int64, ptr queue.PointerKey, clientID string, provisional bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if nowMS > t.lastObservedMS {
		t.lastObservedMS = nowMS
	}
	t.bumpAccountLocked(ptr.Scope.L1).scavenges++
	t.bumpEnvLocked(ptr.Scope.L1, ptr.Scope.L2).scavenges++
	t.bumpFuncLocked(ptr.Scope).scavenges++
	t.bumpHotKeyLocked(ptr).scavenges++

	if clientID != "" {
		cs := t.bumpClientLocked(clientID)
		if cs != nil {
			if provisional {
				cs.provisionalDeaths++
			} else {
				cs.confirmedDeaths++
			}
			if nowMS > cs.lastDeathAtMS {
				cs.lastDeathAtMS = nowMS
			}
		}
	}
}

func (t *telemetryStore) recordStaleTokenReject(nowMS int64, clientID string) {
	if clientID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if nowMS > t.lastObservedMS {
		t.lastObservedMS = nowMS
	}
	cs := t.bumpClientLocked(clientID)
	if cs != nil {
		cs.staleTokenRejects++
	}
}

func (t *telemetryStore) functionRates(scope queue.ScopePath) (meanExecMS, completionRate float64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	fn, ok := t.functions[scope.L4]
	if !ok || fn.acks == 0 {
		return 0, 0
	}
	meanExecMS = float64(fn.sumExecTimeMS) / float64(fn.acks)
	completionRate = float64(fn.acks) / telemetryWindowSec
	return meanExecMS, completionRate
}

func (t *telemetryStore) bumpAccountLocked(l1 [16]byte) *trafficCounters {
	c := t.accounts[l1]
	if c == nil {
		if len(t.accounts) >= maxTrackedTrafficKeys {
			return &trafficCounters{}
		}
		c = &trafficCounters{}
		t.accounts[l1] = c
	}
	return c
}

func (t *telemetryStore) bumpEnvLocked(l1, l2 [16]byte) *trafficCounters {
	k := envTrafficKey{l1: l1, l2: l2}
	c := t.envs[k]
	if c == nil {
		if len(t.envs) >= maxTrackedTrafficKeys {
			return &trafficCounters{}
		}
		c = &trafficCounters{}
		t.envs[k] = c
	}
	return c
}

func (t *telemetryStore) bumpFuncLocked(scope queue.ScopePath) *funcTrafficState {
	c := t.functions[scope.L4]
	if c == nil {
		if len(t.functions) >= maxTrackedTrafficKeys {
			return &funcTrafficState{scope: scope}
		}
		c = &funcTrafficState{scope: scope}
		t.functions[scope.L4] = c
	}
	return c
}

func (t *telemetryStore) bumpHotKeyLocked(ptr queue.PointerKey) *trafficCounters {
	c := t.hotKeys[ptr]
	if c == nil {
		if len(t.hotKeys) >= maxTrackedTrafficKeys {
			return &trafficCounters{}
		}
		c = &trafficCounters{}
		t.hotKeys[ptr] = c
	}
	return c
}

func (t *telemetryStore) bumpClientLocked(clientID string) *clientDeathState {
	c := t.clients[clientID]
	if c == nil {
		if len(t.clients) >= maxTrackedClients {
			return nil
		}
		c = &clientDeathState{}
		t.clients[clientID] = c
	}
	return c
}

func observeTopK(entries *[]queue.TopKeyEntry, capLimit int, keyHash uint64, keySample []byte) {
	s := *entries
	for i := range s {
		if s[i].KeyHash == keyHash {
			s[i].Count++
			if len(s[i].KeySample) == 0 && len(keySample) > 0 {
				s[i].KeySample = cloneCappedBytes(keySample, 64)
			}
			return
		}
	}
	sample := cloneCappedBytes(keySample, 64)
	if len(s) < capLimit {
		*entries = append(s, queue.TopKeyEntry{
			KeyHash:   keyHash,
			KeySample: sample,
			Count:     1,
		})
		return
	}
	minIdx := 0
	for i := 1; i < len(s); i++ {
		if s[i].Count < s[minIdx].Count {
			minIdx = i
		}
	}
	minCnt := s[minIdx].Count
	s[minIdx] = queue.TopKeyEntry{
		KeyHash:   keyHash,
		KeySample: sample,
		Count:     minCnt + 1,
		Error:     minCnt,
	}
}

func cloneCappedBytes(src []byte, maxLen int) []byte {
	if len(src) == 0 {
		return nil
	}
	n := min(len(src), maxLen)
	cp := make([]byte, n)
	copy(cp, src[:n])
	return cp
}

func pointerMatchesScopePath(ptr queue.PointerKey, scope queue.ScopePath, level uint8) bool {
	switch level {
	case queue.ScopeLevelL1:
		return ptr.Scope.L1 == scope.L1
	case queue.ScopeLevelL2:
		return ptr.Scope.L1 == scope.L1 && ptr.Scope.L2 == scope.L2
	case queue.ScopeLevelL3:
		return ptr.Scope.L1 == scope.L1 && ptr.Scope.L2 == scope.L2 && ptr.Scope.L3 == scope.L3
	case queue.ScopeLevelL4:
		return ptr.Scope.L4 == scope.L4
	default:
		return false
	}
}

func isValidScopeLevel(level uint8) bool {
	return level >= queue.ScopeLevelL1 && level <= queue.ScopeLevelL4
}

// Public Partition read, inspection, telemetry, and QueueStats APIs.

// QueueStats returns exact queue accounting and resource conservation metrics
// matching queue.QueueStore.Stats().
func (p *Partition) QueueStats() queue.QueueStats {
	p.commitMu.Lock()
	appliedSeq := uint64(p.appliedSeq)
	committedSeq := uint64(p.committedSeq)
	checkpointSeq := uint64(p.checkpointSeq)
	p.commitMu.Unlock()

	hotProv, coldProv := p.prov.TotalHotColdCounts()
	inProgTotal := int64(p.inProg.Len()) + hotProv + coldProv

	var hotTotal, coldTotal, readyPtrs, parkedPtrs int64
	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			_, d, ok := st.store.LookupByID(qid)
			if !ok {
				continue
			}
			ptr, okPtr := st.store.PointerKeyFor(d)
			if !okPtr {
				continue
			}
			hl := int64(d.HotLen())
			cl := int64(d.ColdCount())
			hotTotal += hl
			coldTotal += cl
			parked := d.HasFlag(desc.FlagParked)
			if parked {
				parkedPtrs++
			}
			if !parked && !p.tracker.isPointerPaused(ptr) {
				unres := hl + cl - int64(d.ProvisionalCount())
				seqBlocked := d.HasFlag(desc.FlagSequential) && d.InProgCount() > 0
				if !seqBlocked && (unres > 0 || (d.ProvisionalCount() > 0 && hl+cl > 0)) {
					readyPtrs++
				}
			}
		}
		st.mu.Unlock()
	}

	hotNet := maxInt64(0, hotTotal-hotProv)
	coldNet := maxInt64(0, coldTotal-coldProv)
	arenaSt := p.arena.Stats()
	cg, ci, cp, br := p.tracker.counts()

	return queue.QueueStats{
		BacklogSize:          hotNet + coldNet,
		InProgCount:          inProgTotal,
		ReadyPointerCount:    readyPtrs,
		ParkedPointerCount:   parkedPtrs,
		HotItemCount:         hotNet,
		L0ItemCount:          0,
		ColdItemCount:        coldNet,
		PendingFinalizeCount: 0,
		AllocatedHotChunks:   arenaSt.AllocatedChunks,
		AllocatedHotBytes:    arenaSt.AllocatedBytes,
		AdaptiveKHot:         p.cfg.HotHeadMaxItems,
		OverlayBytes:         0,
		CommittedLSN:         committedSeq,
		PersistedCommitLSN:   committedSeq,
		AppliedLSN:           appliedSeq,
		CheckpointLSN:        checkpointSeq,
		CanceledGroups:       cg,
		CanceledItems:        ci,
		CanceledPointers:     cp,
		BulkCancelRules:      br,
		ScavengeDropped:      p.scavengeDropped.Load(),
	}
}

// GetItem returns a complete point-in-time snapshot of one live item by
// itemIDHash across inProg, hot, and cold tiers. Cold reads use
// coldstore.LookupByItemKey + coldstore.ReadPayloadBatch with zero hot Arena
// bytes allocated.
func (p *Partition) GetItem(ctx context.Context, itemIDHash queue.ItemKey) (queue.StoredItem, error) {
	if p.closedAtomic.Load() {
		return queue.StoredItem{}, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return queue.StoredItem{}, ErrNotPrimary
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return queue.StoredItem{}, err
	}

	// 1. Check replicated inProg.
	if entry, ok := p.inProg.Get(itemIDHash); ok {
		body, err := p.readEntryBodyPrimary(ctx, entry)
		if err != nil {
			return queue.StoredItem{}, err
		}
		return queue.StoredItem{
			Pointer:             entry.Pointer,
			ItemID:              body.ItemID,
			ItemIDHash:          entry.ItemKey,
			GroupID:             entry.GroupID,
			AtMS:                entry.AtMS,
			EnqueueLSN:          entry.EnqueueSeq,
			Flags:               entry.Flags,
			ConstraintKeys:      body.ConstraintKeys,
			Payload:             body.Payload,
			Attempt:             entry.Attempt,
			ScavengeCount:       entry.ScavengeCount,
			ProvisionalExpiries: entry.ProvisionalExpiries,
			InProgress:          true,
			LeaseToken:          entry.Token.Token,
			LeaseExpiresAtMS:    entry.LeaseExpiresAtMS,
			ClientID:            entry.ClientID,
			Provisional:         false,
			Location:            queue.ItemLocInProg,
		}, nil
	}

	loc, found, err := p.locateItemPrimary(ctx, itemIDHash, nil, true)
	if err != nil {
		return queue.StoredItem{}, err
	}
	if !found {
		return queue.StoredItem{}, queue.ErrNotFound
	}

	stored := queue.StoredItem{
		Pointer:             loc.pointer,
		ItemID:              loc.body.ItemID,
		ItemIDHash:          loc.itemKey,
		GroupID:             loc.groupID,
		AtMS:                loc.atMS,
		EnqueueLSN:          loc.enqueueSeq,
		Flags:               loc.flags,
		ConstraintKeys:      loc.body.ConstraintKeys,
		Payload:             loc.body.Payload,
		Attempt:             loc.attempt,
		ScavengeCount:       loc.scavengeCount,
		ProvisionalExpiries: loc.provisionalExpiries,
		Location:            queue.ItemLocHot,
	}
	if loc.isCold {
		stored.Location = queue.ItemLocCold
	}
	if pe, isProv := p.prov.Lookup(itemIDHash); isProv {
		stored.InProgress = true
		stored.Location = queue.ItemLocInProg
		stored.LeaseToken = pe.Token.Token
		stored.LeaseExpiresAtMS = pe.LeaseExpiresAtMS
		stored.ClientID = pe.ClientID
		stored.Provisional = true
	}
	return stored, nil
}

// PeekPointer returns a non-destructive slice of queued items for req.Pointer
// sorted in ascending (AtMS, ItemKey) order across hot and cold tiers, with
// FromMS/UntilMS/MaxItems and cursor pagination. Cold payloads are read via
// ReadPayloadBatch with zero hot Arena bytes allocated.
func (p *Partition) PeekPointer(ctx context.Context, req queue.PeekPointerReq) ([]queue.StoredItem, error) {
	if p.closedAtomic.Load() {
		return nil, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return nil, ErrNotPrimary
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.MaxItems < 0 {
		return nil, queue.ErrInvalidArg
	}
	maxItems := req.MaxItems
	if maxItems == 0 {
		maxItems = 256
	}
	if req.FromMS != 0 && req.UntilMS != 0 && req.UntilMS < req.FromMS {
		return nil, nil
	}
	if req.HasAfterCursor && req.UntilMS != 0 && req.AfterAtMS > req.UntilMS {
		return nil, nil
	}

	inRange := func(atMS int64) bool {
		if req.FromMS != 0 && atMS < req.FromMS {
			return false
		}
		if req.UntilMS != 0 && atMS > req.UntilMS {
			return false
		}
		return true
	}
	afterCursor := func(atMS int64, id queue.ItemKey) bool {
		if !req.HasAfterCursor {
			return true
		}
		if atMS != req.AfterAtMS {
			return atMS > req.AfterAtMS
		}
		return bytes.Compare(id[:], req.AfterItemIDHash[:]) > 0
	}

	type peekCand struct {
		atMS       int64
		itemKey    queue.ItemKey
		enqueueSeq uint64
		isCold     bool
		hotItem    desc.HotItem
		hotRaw     []byte
		coldItem   coldstore.ColdItem
	}

	// 1. Collect matching hot items (copying Arena bytes under stripe lock).
	st := &p.stripes[req.Pointer.StripeIndex()]
	st.mu.Lock()
	h, d, found := st.store.LookupByPointer(req.Pointer)
	if !found {
		st.mu.Unlock()
		return nil, nil
	}
	qid := d.QueueID()
	coldCount := d.ColdCount()

	var hotCands []peekCand
	hotKeys := make(map[queue.ItemKey]struct{})
	_ = st.store.ForEachHot(h, func(hi desc.HotItem) bool {
		if req.UntilMS != 0 && hi.AtMS > req.UntilMS {
			return false
		}
		if p.prov.IsReserved(hi.ItemKey) || p.inProg.Contains(hi.ItemKey) {
			return true
		}
		if !inRange(hi.AtMS) || !afterCursor(hi.AtMS, hi.ItemKey) {
			return true
		}
		if !isFinalizeHotItem(req.Pointer, hi) &&
			(p.tracker.isCanceled(hi.ItemKey, hi.GroupID, req.Pointer.Scope.L4, hi.EnqueueSeq) ||
				p.tracker.isPointerCanceledAt(req.Pointer, hi.EnqueueSeq)) {
			return true
		}
		raw, ok := p.arena.BytesCopy(ArenaHandle(hi.PayloadRef))
		if !ok {
			return true
		}
		hotKeys[hi.ItemKey] = struct{}{}
		hotCands = append(hotCands, peekCand{
			atMS:       hi.AtMS,
			itemKey:    hi.ItemKey,
			enqueueSeq: hi.EnqueueSeq,
			isCold:     false,
			hotItem:    hi,
			hotRaw:     raw,
		})
		return len(hotCands) < maxItems
	})
	st.mu.Unlock()

	coldMaxAt := int64(math.MaxInt64)
	if req.UntilMS != 0 {
		coldMaxAt = req.UntilMS
	}

	// 2. Scan coldstore in due order, expanding scanLimit if cursor/FromMS/tombstones skip prefix items.
	inProgPtr := p.inProg.CountByPointer(req.Pointer)
	provPtr := p.prov.CountByPointer(req.Pointer)
	scanLimit := maxItems + inProgPtr + provPtr + 64
	maxScanLimit := int(coldCount) + inProgPtr + provPtr + 256
	if maxScanLimit < scanLimit {
		maxScanLimit = scanLimit
	}

	var out []queue.StoredItem
	segNotFoundRetries := 0
	for {
		var coldItems []coldstore.ColdItem
		if coldCount > 0 {
			var err error
			coldItems, err = p.cold.ScanDueOrder(ctx, qid, coldMaxAt, scanLimit)
			if err != nil {
				return nil, err
			}
		}

		merged := make([]peekCand, 0, len(hotCands)+len(coldItems))
		merged = append(merged, hotCands...)
		seenKey := make(map[queue.ItemKey]struct{}, len(hotCands)+len(coldItems))
		for k := range hotKeys {
			seenKey[k] = struct{}{}
		}
		for _, ci := range coldItems {
			if _, dup := seenKey[ci.ItemKey]; dup {
				continue
			}
			if p.inProg.Contains(ci.ItemKey) || p.prov.IsReserved(ci.ItemKey) {
				continue
			}
			if !inRange(ci.AtMS) || !afterCursor(ci.AtMS, ci.ItemKey) {
				continue
			}
			if p.tracker.isItemTombstonedForPointer(req.Pointer, ci.ItemKey, ci.EnqueueSeq) || p.tracker.isPointerCanceledAt(req.Pointer, ci.EnqueueSeq) {
				continue
			}
			seenKey[ci.ItemKey] = struct{}{}
			merged = append(merged, peekCand{
				atMS:       ci.AtMS,
				itemKey:    ci.ItemKey,
				enqueueSeq: ci.EnqueueSeq,
				isCold:     true,
				coldItem:   ci,
			})
		}

		slices.SortFunc(merged, func(a, b peekCand) int {
			if a.atMS < b.atMS {
				return -1
			}
			if a.atMS > b.atMS {
				return 1
			}
			return bytes.Compare(a.itemKey[:], b.itemKey[:])
		})

		// Lazily decode/read payloads in bounded chunks so we never read more cold payloads than needed.
		out = out[:0]
		retrySegNotFound := false
		for offset := 0; offset < len(merged) && len(out) < maxItems; {
			need := maxItems - len(out)
			chunkEnd := min(offset+need, len(merged))

			var coldRefs []coldlog.PayloadRef
			var coldPos []int
			for idx := offset; idx < chunkEnd; idx++ {
				if merged[idx].isCold {
					coldRefs = append(coldRefs, merged[idx].coldItem.Ref)
					coldPos = append(coldPos, idx)
				}
			}

			coldBodies := make(map[int]itemBody, len(coldPos))
			if len(coldRefs) > 0 {
				if err := func() error {
					lease, rerr := p.readColdPayloadBatch(ctx, tenantIDFromL1(req.Pointer.Scope.L1), coldRefs)
					if rerr != nil {
						return rerr
					}
					defer lease.Release()
					for i, pos := range coldPos {
						body, derr := decodeItemBody(lease.Payload(i))
						if derr != nil {
							return derr
						}
						coldBodies[pos] = body
					}
					return nil
				}(); err != nil {
					if isTransientSegmentNotFound(err) && segNotFoundRetries < 3 {
						segNotFoundRetries++
						retrySegNotFound = true
						break
					}
					return nil, err
				}
			}

			for idx := offset; idx < chunkEnd && len(out) < maxItems; idx++ {
				c := merged[idx]
				if c.isCold {
					body := coldBodies[idx]
					if !isFinalizeItem(body.Flags, req.Pointer, body.GroupID, c.itemKey) &&
						p.tracker.isCanceled(c.itemKey, body.GroupID, req.Pointer.Scope.L4, c.enqueueSeq) {
						continue
					}
					out = append(out, queue.StoredItem{
						Pointer:             req.Pointer,
						ItemID:              body.ItemID,
						ItemIDHash:          c.itemKey,
						GroupID:             body.GroupID,
						AtMS:                c.atMS,
						EnqueueLSN:          c.enqueueSeq,
						Flags:               body.Flags,
						ConstraintKeys:      body.ConstraintKeys,
						Payload:             body.Payload,
						Attempt:             body.Attempt,
						ScavengeCount:       body.ScavengeCount,
						ProvisionalExpiries: body.ProvisionalExpiries,
						Location:            queue.ItemLocCold,
					})
				} else {
					body, derr := decodeItemBody(c.hotRaw)
					if derr != nil {
						return nil, derr
					}
					out = append(out, queue.StoredItem{
						Pointer:             req.Pointer,
						ItemID:              body.ItemID,
						ItemIDHash:          c.itemKey,
						GroupID:             body.GroupID,
						AtMS:                c.atMS,
						EnqueueLSN:          c.enqueueSeq,
						Flags:               body.Flags,
						ConstraintKeys:      body.ConstraintKeys,
						Payload:             body.Payload,
						Attempt:             body.Attempt,
						ScavengeCount:       max(body.ScavengeCount, uint32(c.hotItem.ScavengeCount)),
						ProvisionalExpiries: max(body.ProvisionalExpiries, uint32(c.hotItem.ProvisionalExpiries)),
						Location:            queue.ItemLocHot,
					})
				}
			}
			offset = chunkEnd
		}
		if retrySegNotFound {
			continue
		}

		needMoreCold := false
		if coldCount > 0 && len(coldItems) == scanLimit && scanLimit < maxScanLimit {
			if len(out) < maxItems {
				needMoreCold = true
			} else if len(out) > 0 {
				lastCold := coldItems[len(coldItems)-1]
				lastOut := out[len(out)-1]
				if lastCold.AtMS < lastOut.AtMS ||
					(lastCold.AtMS == lastOut.AtMS && bytes.Compare(lastCold.ItemKey[:], lastOut.ItemIDHash[:]) <= 0) {
					needMoreCold = true
				}
			}
		}
		if needMoreCold {
			nextLimit := scanLimit * 2
			if nextLimit > maxScanLimit {
				nextLimit = maxScanLimit
			}
			scanLimit = nextLimit
			continue
		}
		break
	}
	return out, nil
}

// ScopeStats aggregates per-scope queue counts across all 256 stripes matching
// scope at level (ScopeLevelL1..ScopeLevelL4).
func (p *Partition) ScopeStats(scope queue.ScopePath, level uint8) queue.ScopeStatsResp {
	if !isValidScopeLevel(level) {
		return queue.ScopeStatsResp{}
	}
	nowMS := p.clock.NowMS()
	var resp queue.ScopeStatsResp

	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			h, d, ok := st.store.LookupByID(qid)
			if !ok {
				continue
			}
			ptr, okPtr := st.store.PointerKeyFor(d)
			if !okPtr || !pointerMatchesScopePath(ptr, scope, level) {
				continue
			}
			parked := d.HasFlag(desc.FlagParked)
			if d.HotLen() == 0 && d.ColdCount() == 0 && d.InProgCount() == 0 && !parked {
				continue
			}
			_, coldProv := p.prov.CountsByPointer(ptr)
			resp.PointerCount++
			resp.InProgCount += int64(d.InProgCount()) + int64(d.ProvisionalCount())
			resp.ColdCount += maxInt64(0, int64(d.ColdCount())-coldProv)
			if parked {
				resp.ParkedCount++
			}
			if d.HotLen() > 0 {
				_ = st.store.ForEachHot(h, func(hi desc.HotItem) bool {
					if p.prov.IsReserved(hi.ItemKey) {
						return true
					}
					if hi.AtMS <= nowMS {
						resp.ReadyCount++
					} else {
						resp.FutureCount++
					}
					return true
				})
			}
		}
		st.mu.Unlock()
	}
	return resp
}

// ListPointers returns summaries of all active pointers matching scope at level
// (level == 0 returns all active pointers on the partition).
func (p *Partition) ListPointers(scope queue.ScopePath, level uint8) []queue.PointerSummary {
	if level != 0 && !isValidScopeLevel(level) {
		return nil
	}
	var out []queue.PointerSummary
	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			h, d, ok := st.store.LookupByID(qid)
			if !ok {
				continue
			}
			ptr, okPtr := st.store.PointerKeyFor(d)
			if !okPtr {
				continue
			}
			if level != 0 && !pointerMatchesScopePath(ptr, scope, level) {
				continue
			}
			parked := d.HasFlag(desc.FlagParked)
			if d.HotLen() == 0 && d.ColdCount() == 0 && d.InProgCount() == 0 && !parked {
				continue
			}
			hotProv, coldProv := p.prov.CountsByPointer(ptr)
			var parkWake int64
			if parked {
				if ps, has := st.store.GetParkSide(h); has {
					parkWake = ps.WakeAtMS
				}
			}
			provCnt := int64(d.ProvisionalCount())
			var provUntil int64
			if provCnt > 0 {
				provUntil = p.prov.MaxExpiryForPointer(ptr)
			}
			out = append(out, queue.PointerSummary{
				Pointer:                 ptr,
				MinAtMS:                 p.pointerMinAtLocked(st, h, d),
				HotCount:                maxInt64(0, int64(d.HotLen())-hotProv),
				L0Count:                 0,
				ColdCount:               maxInt64(0, int64(d.ColdCount())-coldProv),
				ColdWheelCount:          0,
				InProgCount:             int64(d.InProgCount()) + provCnt,
				ProvisionalCount:        provCnt,
				AwaitingConfirm:         provCnt > 0,
				ProvisionalLeaseUntilMS: provUntil,
				Parked:                  parked,
				ParkWakeAtMS:            parkWake,
				Paused:                  p.tracker.isPointerPaused(ptr),
				Sequential:              d.HasFlag(desc.FlagSequential),
			})
		}
		st.mu.Unlock()
	}
	return out
}

// ReadyPointers returns a snapshot of all currently ready, non-parked,
// non-paused pointers across all 256 stripes.
func (p *Partition) ReadyPointers() []queue.ReadyEvent {
	var out []queue.ReadyEvent
	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			h, d, ok := st.store.LookupByID(qid)
			if !ok {
				continue
			}
			ptr, okPtr := st.store.PointerKeyFor(d)
			if !okPtr {
				continue
			}
			if d.HasFlag(desc.FlagParked) || p.tracker.isPointerPaused(ptr) {
				continue
			}
			if d.HasFlag(desc.FlagSequential) && d.InProgCount() > 0 {
				continue
			}
			total := int64(d.HotLen()) + int64(d.ColdCount())
			if total == 0 {
				continue
			}
			provCnt := int64(d.ProvisionalCount())
			unreserved := maxInt64(0, total-provCnt)
			awaiting := unreserved == 0 && provCnt > 0
			var leaseUntil int64
			if awaiting {
				leaseUntil = p.prov.MaxExpiryForPointer(ptr)
			}
			out = append(out, queue.ReadyEvent{
				Kind:                    queue.ReadyEventReady,
				Pointer:                 ptr,
				MinAtMS:                 p.pointerMinAtLocked(st, h, d),
				Count:                   unreserved,
				Priority:                p.tracker.resolvePriority(ptr),
				ProvisionalCount:        provCnt,
				AwaitingConfirm:         awaiting,
				ProvisionalLeaseUntilMS: leaseUntil,
			})
		}
		st.mu.Unlock()
	}
	return out
}

// ItemsByGroup returns all live tracked jobs for groupID across inProg, hot,
// and cold tiers. Cold reads use ReadPayloadBatch with zero hot Arena bytes.
func (p *Partition) ItemsByGroup(ctx context.Context, groupID [16]byte) (queue.ItemsByGroupResp, error) {
	if p.closedAtomic.Load() {
		return queue.ItemsByGroupResp{}, queue.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return queue.ItemsByGroupResp{}, err
	}

	var items []queue.GroupJobSummary
	seen := make(map[queue.ItemKey]struct{})
	foundOnPtr := make(map[queue.PointerKey]uint32)

	// 1. Confirmed inProg items for groupID.
	for _, ip := range p.inProg.ByGroup(groupID) {
		seen[ip.ItemKey] = struct{}{}
		foundOnPtr[ip.Pointer]++
		items = append(items, queue.GroupJobSummary{
			ItemIDHash:  ip.ItemKey,
			PointerHash: ip.Pointer.PointerHash(),
			Pointer:     ip.Pointer,
			AtMS:        ip.AtMS,
			EnqueueLSN:  ip.EnqueueSeq,
			InProg:      true,
			InCold:      ip.IsCold,
		})
	}

	// 2. Walk only pointers with live items for groupID.
	qidCounts := p.tracker.qidsAndCountsForGroup(groupID)
	type coldScanPtr struct {
		ptr       queue.PointerKey
		qid       uint64
		coldCount uint32
	}
	var coldPtrs []coldScanPtr
	var totalExpected uint32
	for _, qc := range qidCounts {
		totalExpected += qc.count
		stripeIdx, qid := unpackQID(qc.qid)
		st := &p.stripes[stripeIdx]
		st.mu.Lock()
		h, d, found := st.store.LookupByID(qid)
		if found {
			ptr, hasPtr := st.store.PointerKeyFor(d)
			if hasPtr {
				_ = st.store.ForEachHot(h, func(hi desc.HotItem) bool {
					if hi.GroupID != groupID {
						return true
					}
					if _, dup := seen[hi.ItemKey]; dup {
						return true
					}
					if !isFinalizeHotItem(ptr, hi) &&
						(p.tracker.isCanceled(hi.ItemKey, hi.GroupID, ptr.Scope.L4, hi.EnqueueSeq) ||
							p.tracker.isPointerCanceledAt(ptr, hi.EnqueueSeq)) {
						return true
					}
					seen[hi.ItemKey] = struct{}{}
					foundOnPtr[ptr]++
					items = append(items, queue.GroupJobSummary{
						ItemIDHash:  hi.ItemKey,
						PointerHash: ptr.PointerHash(),
						Pointer:     ptr,
						AtMS:        hi.AtMS,
						EnqueueLSN:  hi.EnqueueSeq,
						InProg:      p.prov.IsReserved(hi.ItemKey),
						InCold:      false,
					})
					return true
				})
				// Skip scanning coldstore on this pointer when all live items of
				// groupID on ptr were already accounted for in inProg and hot.
				if d.ColdCount() > 0 && foundOnPtr[ptr] < qc.count {
					coldPtrs = append(coldPtrs, coldScanPtr{ptr: ptr, qid: qid, coldCount: d.ColdCount()})
				}
			}
		}
		st.mu.Unlock()
	}

	// 3. On Primary, resolve remaining cold items for groupID. For tracked
	// FinalizeOnEmpty runs whose item set matches totalExpected, resolve each
	// missing ItemKey in O(1) via LookupByItemKey instead of scanning coldstore.
	if p.Role() == RolePrimary && len(coldPtrs) > 0 {
		trackedKeys, trackedScope, trackedFin, trackedFOE := p.runs.TrackedRunItemKeys(groupID)
		trackedTotal := uint32(len(trackedKeys))
		if trackedFin {
			trackedTotal++
		}
		if trackedFOE && trackedTotal == totalExpected {
			missing := make([]queue.ItemKey, 0, len(trackedKeys)+1)
			for _, k := range trackedKeys {
				if _, already := seen[k]; !already {
					missing = append(missing, k)
				}
			}
			if trackedFin {
				finKey := queue.FinalizeItemKey(groupID)
				if _, already := seen[finKey]; !already {
					missing = append(missing, finKey)
				}
			}
			finPtr := queue.FinalizePointer(trackedScope)
			for _, cp := range coldPtrs {
				isFinPtr := cp.ptr == finPtr
				for _, k := range missing {
					if _, already := seen[k]; already {
						continue
					}
					if isFinPtr && !queue.IsFinalizeItemKey(groupID, k) {
						continue
					}
					if !isFinPtr && queue.IsFinalizeItemKey(groupID, k) {
						continue
					}
					if !p.cold.HasItem(cp.qid, k) {
						continue
					}
					ci, ok, err := p.lookupColdByItemKey(ctx, cp.qid, k)
					if err != nil {
						return queue.ItemsByGroupResp{}, err
					}
					if !ok {
						continue
					}
					if p.tracker.isItemTombstonedForPointer(cp.ptr, ci.ItemKey, ci.EnqueueSeq) ||
						p.tracker.isPointerCanceledAt(cp.ptr, ci.EnqueueSeq) ||
						(!isFinPtr && p.tracker.isCanceled(ci.ItemKey, groupID, cp.ptr.Scope.L4, ci.EnqueueSeq)) {
						continue
					}
					seen[ci.ItemKey] = struct{}{}
					items = append(items, queue.GroupJobSummary{
						ItemIDHash:  ci.ItemKey,
						PointerHash: cp.ptr.PointerHash(),
						Pointer:     cp.ptr,
						AtMS:        ci.AtMS,
						EnqueueLSN:  ci.EnqueueSeq,
						InProg:      p.prov.IsReserved(ci.ItemKey),
						InCold:      true,
					})
				}
			}
		} else {
			gHash := groupIDHash64(groupID)
			for _, cp := range coldPtrs {
				limit := int(cp.coldCount) + p.inProg.CountByPointer(cp.ptr) + 64
				for attempt := 0; attempt < 4; attempt++ {
					cItems, err := p.cold.ScanDueOrder(ctx, cp.qid, math.MaxInt64, limit)
					if err != nil {
						return queue.ItemsByGroupResp{}, err
					}
					var matching []coldstore.ColdItem
					var refs []coldlog.PayloadRef
					for _, ci := range cItems {
						if _, dup := seen[ci.ItemKey]; dup {
							continue
						}
						if gHash != 0 && ci.GroupIDHash != 0 && ci.GroupIDHash != gHash {
							continue
						}
						if p.tracker.isItemTombstonedForPointer(cp.ptr, ci.ItemKey, ci.EnqueueSeq) || p.tracker.isPointerCanceledAt(cp.ptr, ci.EnqueueSeq) {
							continue
						}
						matching = append(matching, ci)
						refs = append(refs, ci.Ref)
					}
					if len(refs) == 0 {
						break
					}
					rerr := func() error {
						lease, rerr := p.readColdPayloadBatch(ctx, tenantIDFromL1(cp.ptr.Scope.L1), refs)
						if rerr != nil {
							return rerr
						}
						defer lease.Release()
						for i, ci := range matching {
							body, derr := decodeItemBody(lease.Payload(i))
							if derr != nil {
								return derr
							}
							if body.GroupID != groupID {
								continue
							}
							if !isFinalizeItem(body.Flags, cp.ptr, body.GroupID, ci.ItemKey) &&
								p.tracker.isCanceled(ci.ItemKey, body.GroupID, cp.ptr.Scope.L4, ci.EnqueueSeq) {
								continue
							}
							seen[ci.ItemKey] = struct{}{}
							items = append(items, queue.GroupJobSummary{
								ItemIDHash:  ci.ItemKey,
								PointerHash: cp.ptr.PointerHash(),
								Pointer:     cp.ptr,
								AtMS:        ci.AtMS,
								EnqueueLSN:  ci.EnqueueSeq,
								InProg:      p.prov.IsReserved(ci.ItemKey),
								InCold:      true,
							})
						}
						return nil
					}()
					if rerr != nil {
						if isTransientSegmentNotFound(rerr) {
							if attempt < 3 {
								continue
							}
							break
						}
						return queue.ItemsByGroupResp{}, rerr
					}
					break
				}
			}
		}
	}

	return queue.ItemsByGroupResp{
		GroupID: groupID,
		Items:   items,
	}, nil
}

// InspectBucket returns a point-in-time diagnostic snapshot of one active queue
// bucket combining desc.Store's SketchSide and TelemetrySide with priority and
// pause state.
func (p *Partition) InspectBucket(ptr queue.PointerKey) (queue.BucketInspection, bool) {
	if p.closedAtomic.Load() {
		return queue.BucketInspection{}, false
	}
	nowMS := p.clock.NowMS()
	funcMeanExecMS, funcCompRate := p.telemetry.functionRates(ptr.Scope)
	prio := p.tracker.resolvePriority(ptr)
	paused := p.tracker.isPointerPaused(ptr)

	st := &p.stripes[ptr.StripeIndex()]
	st.mu.Lock()
	h, d, found := st.store.LookupByPointer(ptr)
	if !found {
		st.mu.Unlock()
		return queue.BucketInspection{}, false
	}
	entry := p.bucketRankingEntryLocked(st, h, d, ptr, nowMS, funcMeanExecMS, funcCompRate, 16)
	st.mu.Unlock()

	return queue.BucketInspection{
		BucketRankingEntry: entry,
		Priority:           prio,
		Paused:             paused,
	}, true
}

func (p *Partition) bucketRankingEntryLocked(
	st *partitionStripe,
	h desc.QueueHandle,
	d *desc.Descriptor,
	ptr queue.PointerKey,
	nowMS int64,
	funcMeanExecMS, funcCompRate float64,
	topKeysCap int,
) queue.BucketRankingEntry {
	hotProv, coldProv := p.prov.CountsByPointer(ptr)
	hotCnt := maxInt64(0, int64(d.HotLen())-hotProv)
	coldCnt := maxInt64(0, int64(d.ColdCount())-coldProv)
	depth := hotCnt + coldCnt
	inProgCnt := int64(d.InProgCount()) + int64(d.ProvisionalCount())
	parked := d.HasFlag(desc.FlagParked)
	var parkWake int64
	if parked {
		if ps, has := st.store.GetParkSide(h); has {
			parkWake = ps.WakeAtMS
		}
	}
	nextAt := p.pointerMinAtLocked(st, h, d)

	sk, hasSk := st.store.GetSketchSide(h)
	estCard, topKeys, totalObs := bucketSketchMetrics(sk, hasSk, topKeysCap)

	ts, _ := st.store.GetTelemetrySide(h)
	compRate := bucketCompletionRate(ts, nowMS)
	burndownSec, burndownKnown, burndownSource := computeBurndown(depth, inProgCnt, compRate, ts.EMAExecMS, funcMeanExecMS, funcCompRate)

	return queue.BucketRankingEntry{
		Pointer:        ptr,
		Depth:          depth,
		HotCount:       hotCnt,
		L0Count:        0,
		ColdCount:      coldCnt,
		InProgCount:    inProgCnt,
		Parked:         parked,
		ParkWakeAtMS:   parkWake,
		NextAtMS:       nextAt,
		EstCardinality: estCard,
		TopKeys:        topKeys,
		TotalObserved:  totalObs,
		MeanExecTimeMS: ts.EMAExecMS,
		CompletionRate: compRate,
		EstBurndownSec: burndownSec,
		BurndownKnown:  burndownKnown,
		BurndownSource: burndownSource,
	}
}

// InspectItem returns a point-in-time diagnostic snapshot of one live item
// combining its StoredItem, bucket telemetry, 0-based queue position ahead in
// its bucket, and estimated start/finish ETAs.
func (p *Partition) InspectItem(ctx context.Context, itemIDHash queue.ItemKey) (queue.ItemInspection, error) {
	if p.closedAtomic.Load() {
		return queue.ItemInspection{}, queue.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return queue.ItemInspection{}, err
	}

	item, err := p.GetItem(ctx, itemIDHash)
	if err != nil {
		return queue.ItemInspection{}, err
	}
	nowMS := p.clock.NowMS()
	bucket, bucketOK := p.InspectBucket(item.Pointer)
	if !bucketOK {
		bucket.Pointer = item.Pointer
	}
	funcMeanExecMS, funcCompRate := p.telemetry.functionRates(item.Pointer.Scope)
	scheduledWaitMS := maxInt64(0, item.AtMS-nowMS)

	resp := queue.ItemInspection{
		Item:            item,
		Bucket:          bucket,
		ScheduledWaitMS: scheduledWaitMS,
	}

	if item.Location == queue.ItemLocInProg {
		resp.Position = 0
		resp.PositionExact = true
		resp.EstQueueWaitSec = 0
		resp.EstStartETASec = 0

		var elapsedMS int64
		if ip, ok := p.inProg.Get(itemIDHash); ok {
			elapsedMS = maxInt64(0, nowMS-ip.ClaimedAtMS)
		} else if pe, ok := p.prov.Lookup(itemIDHash); ok {
			elapsedMS = maxInt64(0, nowMS-pe.ClaimedAtMS)
		}
		conc := float64(maxInt64(1, bucket.InProgCount))
		var estExecMS float64
		switch {
		case bucket.MeanExecTimeMS > 0:
			estExecMS = bucket.MeanExecTimeMS
			resp.ETAKnown = true
			resp.ETASource = "bucket_exec_time"
		case funcMeanExecMS > 0:
			estExecMS = funcMeanExecMS
			resp.ETAKnown = true
			resp.ETASource = "function_exec_time"
		case bucket.CompletionRate > 0:
			estExecMS = (conc / bucket.CompletionRate) * 1000.0
			resp.ETAKnown = true
			resp.ETASource = "bucket_rate"
		case funcCompRate > 0:
			estExecMS = (conc / funcCompRate) * 1000.0
			resp.ETAKnown = true
			resp.ETASource = "function_rate"
		default:
			resp.ETAKnown = false
			resp.ETASource = "unknown"
		}
		if resp.ETAKnown {
			remMS := estExecMS - float64(elapsedMS)
			if remMS < 0 {
				remMS = 0
			}
			resp.EstFinishETASec = remMS / 1000.0
		}
		return resp, nil
	}

	// Count items strictly ahead of (item.AtMS, item.ItemIDHash) across hot + cold.
	var ahead int64
	exact := true
	var qid uint64
	var coldCount uint32

	st := &p.stripes[item.Pointer.StripeIndex()]
	st.mu.Lock()
	if h, d, found := st.store.LookupByPointer(item.Pointer); found {
		qid = d.QueueID()
		coldCount = d.ColdCount()
		_ = st.store.ForEachHot(h, func(hi desc.HotItem) bool {
			if hi.AtMS > item.AtMS || (hi.AtMS == item.AtMS && hi.ItemKey.Compare(item.ItemIDHash) >= 0) {
				return false
			}
			if !p.prov.IsReserved(hi.ItemKey) && !p.inProg.Contains(hi.ItemKey) {
				ahead++
			}
			return true
		})
	}
	st.mu.Unlock()

	if coldCount > 0 && qid != 0 {
		if p.tracker.hasGroupOrBulkCancelsForScope(item.Pointer.Scope.L4) {
			exact = false
		}
		const maxExactColdScan = 4096
		scanLimit := min(int(coldCount)+p.inProg.CountByPointer(item.Pointer)+64, maxExactColdScan)
		if coldItems, cerr := p.cold.ScanDueOrder(ctx, qid, item.AtMS, scanLimit); cerr == nil {
			if len(coldItems) == scanLimit {
				exact = false
			}
			for _, ci := range coldItems {
				if ci.AtMS > item.AtMS || (ci.AtMS == item.AtMS && ci.ItemKey.Compare(item.ItemIDHash) >= 0) {
					break
				}
				if p.inProg.Contains(ci.ItemKey) || p.prov.IsReserved(ci.ItemKey) {
					continue
				}
				if p.tracker.isItemTombstonedForPointer(item.Pointer, ci.ItemKey, ci.EnqueueSeq) || p.tracker.isPointerCanceledAt(item.Pointer, ci.EnqueueSeq) {
					continue
				}
				ahead++
			}
		} else {
			exact = false
		}
	}

	resp.Position = ahead
	resp.PositionExact = exact

	conc := float64(maxInt64(1, bucket.InProgCount))
	var estExecSec float64
	switch {
	case bucket.CompletionRate > 0:
		resp.EstQueueWaitSec = float64(ahead) / bucket.CompletionRate
		if bucket.MeanExecTimeMS > 0 {
			estExecSec = bucket.MeanExecTimeMS / 1000.0
		} else {
			estExecSec = conc / bucket.CompletionRate
		}
		resp.ETAKnown = true
		resp.ETASource = "bucket_rate"
	case bucket.MeanExecTimeMS > 0:
		estExecSec = bucket.MeanExecTimeMS / 1000.0
		resp.EstQueueWaitSec = (float64(ahead) * estExecSec) / conc
		resp.ETAKnown = true
		resp.ETASource = "bucket_exec_time"
	case funcCompRate > 0:
		resp.EstQueueWaitSec = float64(ahead) / funcCompRate
		if funcMeanExecMS > 0 {
			estExecSec = funcMeanExecMS / 1000.0
		} else {
			estExecSec = conc / funcCompRate
		}
		resp.ETAKnown = true
		resp.ETASource = "function_rate"
	case funcMeanExecMS > 0:
		estExecSec = funcMeanExecMS / 1000.0
		resp.EstQueueWaitSec = (float64(ahead) * estExecSec) / conc
		resp.ETAKnown = true
		resp.ETASource = "function_exec_time"
	default:
		resp.ETAKnown = false
		resp.ETASource = "unknown"
	}

	schedSec := float64(scheduledWaitMS) / 1000.0
	resp.EstStartETASec = schedSec
	if resp.ETAKnown && resp.EstQueueWaitSec > resp.EstStartETASec {
		resp.EstStartETASec = resp.EstQueueWaitSec
	}
	if resp.ETAKnown {
		resp.EstFinishETASec = resp.EstStartETASec + estExecSec
	}
	return resp, nil
}

// GroupSketches returns a mergeable snapshot of the DRAM observability sketches
// (HLL, Space-Saving Top-K, and depth histogram) for groupScope.
func (p *Partition) GroupSketches(groupScope [16]byte) (queue.GroupSketchesSnapshot, bool) {
	p.telemetry.mu.Lock()
	gs, ok := p.telemetry.groups[groupScope]
	if !ok {
		p.telemetry.mu.Unlock()
		return queue.GroupSketchesSnapshot{}, false
	}
	topCopy := make([]queue.TopKeyEntry, len(gs.topKeys))
	for i, e := range gs.topKeys {
		topCopy[i] = queue.TopKeyEntry{
			KeyHash:   e.KeyHash,
			KeySample: slices.Clone(e.KeySample),
			Count:     e.Count,
			Error:     e.Error,
		}
	}
	snap := queue.GroupSketchesSnapshot{
		GroupScope:          gs.groupScope,
		HLLCur:              gs.hllCur,
		HLLPrev:             gs.hllPrev,
		EstimatedUniqueKeys: hllEstimate(&gs.hllCur),
		TopKeys:             topCopy,
		TotalObserved:       gs.totalObserved,
		DepthHistogram:      gs.depthHist,
	}
	p.telemetry.mu.Unlock()

	sort.Slice(snap.TopKeys, func(i, j int) bool {
		if snap.TopKeys[i].Count != snap.TopKeys[j].Count {
			return snap.TopKeys[i].Count > snap.TopKeys[j].Count
		}
		return snap.TopKeys[i].KeyHash < snap.TopKeys[j].KeyHash
	})

	ss := p.ScopeStats(queue.ScopePath{L4: groupScope}, queue.ScopeLevelL4)
	snap.BacklogSize = ss.ReadyCount + ss.FutureCount + ss.ColdCount
	return snap, true
}

// ClientDeathStats returns a mergeable snapshot of per-client lease-expiry and
// zombie-rejection telemetry (pure DRAM, zero NVMe/WAL).
func (p *Partition) ClientDeathStats() queue.ClientDeathSnapshot {
	p.telemetry.mu.Lock()
	clients := make([]queue.ClientDeathEntry, 0, len(p.telemetry.clients))
	topDead := make([]queue.TopKeyEntry, 0, len(p.telemetry.clients))
	topProv := make([]queue.TopKeyEntry, 0, len(p.telemetry.clients))
	topZombie := make([]queue.TopKeyEntry, 0, len(p.telemetry.clients))
	for cid, st := range p.telemetry.clients {
		clients = append(clients, queue.ClientDeathEntry{
			ClientID:          cid,
			ConfirmedDeaths:   st.confirmedDeaths,
			ProvisionalDeaths: st.provisionalDeaths,
			StaleTokenRejects: st.staleTokenRejects,
			ActiveLeases:      st.activeLeases,
			LastDeathAtMS:     st.lastDeathAtMS,
		})
		h := xxhash.Sum64String(cid)
		if st.confirmedDeaths > 0 {
			topDead = append(topDead, queue.TopKeyEntry{KeyHash: h, KeySample: []byte(cid), Count: st.confirmedDeaths})
		}
		if st.provisionalDeaths > 0 {
			topProv = append(topProv, queue.TopKeyEntry{KeyHash: h, KeySample: []byte(cid), Count: st.provisionalDeaths})
		}
		if st.staleTokenRejects > 0 {
			topZombie = append(topZombie, queue.TopKeyEntry{KeyHash: h, KeySample: []byte(cid), Count: st.staleTokenRejects})
		}
	}
	p.telemetry.mu.Unlock()

	sort.Slice(clients, func(i, j int) bool { return clients[i].ClientID < clients[j].ClientID })
	sortTop := func(s []queue.TopKeyEntry) []queue.TopKeyEntry {
		sort.Slice(s, func(i, j int) bool {
			if s[i].Count != s[j].Count {
				return s[i].Count > s[j].Count
			}
			return s[i].KeyHash < s[j].KeyHash
		})
		if len(s) > queue.TopKCapacity {
			s = s[:queue.TopKCapacity]
		}
		return s
	}
	return queue.ClientDeathSnapshot{
		TopDeadClients:             sortTop(topDead),
		TopProvisionalDeathClients: sortTop(topProv),
		TopZombieClients:           sortTop(topZombie),
		Clients:                    clients,
	}
}

// TelemetrySnapshot returns a mergeable pure-DRAM Top-K, bucket ranking, and
// Little's Law telemetry snapshot across all active pointers on this partition.
func (p *Partition) TelemetrySnapshot(nowMS int64, opts queue.TopKOptions) queue.TopKSnapshot {
	if nowMS <= 0 {
		nowMS = p.clock.NowMS()
	}
	topN := opts.TopN
	if topN <= 0 {
		topN = defaultTelemetryTopN
	}
	if topN > maxTelemetryTopN {
		topN = maxTelemetryTopN
	}
	bucketTopN := opts.TopN
	if bucketTopN <= 0 {
		bucketTopN = defaultBucketTopN
	}
	if bucketTopN > maxTelemetryTopN {
		bucketTopN = maxTelemetryTopN
	}

	snap := queue.TopKSnapshot{
		WindowSeconds: telemetryWindowSec,
	}

	// Copy rolling telemetry counters under telemetry.mu.
	p.telemetry.mu.Lock()
	snap.HLLRegs = p.telemetry.globalHLL
	snap.RollingUniqueKeys = uint64(math.Round(hllEstimate(&snap.HLLRegs)))
	snap.SystemLatencyBinsMS = p.telemetry.sysLatBinsMS
	snap.SojournLatencyBinsMS = p.telemetry.sojLatBinsMS
	snap.ExecDurationBinsMS = p.telemetry.execDurBinsMS

	for accID, c := range p.telemetry.accounts {
		if opts.FilterAccount != nil && accID != *opts.FilterAccount {
			continue
		}
		ops := c.enqueues + c.claims + c.acks + c.scavenges + c.parks
		snap.TopAccounts = append(snap.TopAccounts, queue.AccountTrafficEntry{
			AccountID:      accID,
			Enqueues:       c.enqueues,
			Claims:         c.claims,
			Acks:           c.acks,
			Scavenges:      c.scavenges,
			Parks:          c.parks,
			EstOps:         ops,
			Samples:        ops,
			EstEnqueueRPS:  float64(c.enqueues) / telemetryWindowSec,
			EstClaimRPS:    float64(c.claims) / telemetryWindowSec,
			EstAckRPS:      float64(c.acks) / telemetryWindowSec,
			EstScavengeRPS: float64(c.scavenges) / telemetryWindowSec,
			EstParkRPS:     float64(c.parks) / telemetryWindowSec,
		})
	}
	for ek, c := range p.telemetry.envs {
		if opts.FilterAccount != nil && ek.l1 != *opts.FilterAccount {
			continue
		}
		ops := c.enqueues + c.claims + c.acks + c.scavenges + c.parks
		snap.TopEnvs = append(snap.TopEnvs, queue.EnvTrafficEntry{
			AccountID:      ek.l1,
			EnvID:          ek.l2,
			Enqueues:       c.enqueues,
			Claims:         c.claims,
			Acks:           c.acks,
			Scavenges:      c.scavenges,
			Parks:          c.parks,
			EstOps:         ops,
			Samples:        ops,
			EstEnqueueRPS:  float64(c.enqueues) / telemetryWindowSec,
			EstClaimRPS:    float64(c.claims) / telemetryWindowSec,
			EstAckRPS:      float64(c.acks) / telemetryWindowSec,
			EstScavengeRPS: float64(c.scavenges) / telemetryWindowSec,
			EstParkRPS:     float64(c.parks) / telemetryWindowSec,
		})
	}
	funcRates := make(map[[16]byte][2]float64, len(p.telemetry.functions))
	funcCounters := make(map[[16]byte]funcTrafficState, len(p.telemetry.functions))
	for l4, f := range p.telemetry.functions {
		if f.acks > 0 {
			funcRates[l4] = [2]float64{float64(f.sumExecTimeMS) / float64(f.acks), float64(f.acks) / telemetryWindowSec}
		}
		funcCounters[l4] = *f
		if opts.FilterAccount != nil && f.scope.L1 != *opts.FilterAccount {
			continue
		}
		ops := f.enqueues + f.claims + f.acks + f.scavenges + f.parks
		snap.TopFunctions = append(snap.TopFunctions, queue.FunctionTrafficEntry{
			Scope:          f.scope,
			Enqueues:       f.enqueues,
			Claims:         f.claims,
			Acks:           f.acks,
			Scavenges:      f.scavenges,
			Parks:          f.parks,
			EstOps:         ops,
			Samples:        ops,
			EstEnqueueRPS:  float64(f.enqueues) / telemetryWindowSec,
			EstClaimRPS:    float64(f.claims) / telemetryWindowSec,
			EstAckRPS:      float64(f.acks) / telemetryWindowSec,
			EstScavengeRPS: float64(f.scavenges) / telemetryWindowSec,
			EstParkRPS:     float64(f.parks) / telemetryWindowSec,
		})
	}
	for ptr, c := range p.telemetry.hotKeys {
		if opts.FilterAccount != nil && ptr.Scope.L1 != *opts.FilterAccount {
			continue
		}
		ops := c.enqueues + c.claims + c.acks + c.scavenges + c.parks
		snap.TopHotKeys = append(snap.TopHotKeys, queue.HotKeyEntry{
			Pointer:        ptr,
			Enqueues:       c.enqueues,
			Claims:         c.claims,
			Acks:           c.acks,
			Scavenges:      c.scavenges,
			Parks:          c.parks,
			EstOps:         ops,
			Samples:        ops,
			EstEnqueueRPS:  float64(c.enqueues) / telemetryWindowSec,
			EstClaimRPS:    float64(c.claims) / telemetryWindowSec,
			EstAckRPS:      float64(c.acks) / telemetryWindowSec,
			EstScavengeRPS: float64(c.scavenges) / telemetryWindowSec,
			EstParkRPS:     float64(c.parks) / telemetryWindowSec,
		})
	}
	for cid, cs := range p.telemetry.clients {
		deaths := int64(cs.confirmedDeaths + cs.provisionalDeaths)
		zombies := int64(cs.staleTokenRejects)
		if deaths == 0 && zombies == 0 {
			continue
		}
		snap.TopDeadClients = append(snap.TopDeadClients, queue.ClientTrafficEntry{
			ClientID:          cid,
			ConfirmedDeaths:   int64(cs.confirmedDeaths),
			ProvisionalDeaths: int64(cs.provisionalDeaths),
			StaleTokenRejects: zombies,
			EstOps:            deaths + zombies,
			Samples:           deaths + zombies,
			EstDeathRPS:       float64(deaths) / telemetryWindowSec,
			EstZombieRPS:      float64(zombies) / telemetryWindowSec,
		})
	}
	envCounters := make(map[envTrafficKey]trafficCounters, len(p.telemetry.envs))
	for k, v := range p.telemetry.envs {
		envCounters[k] = *v
	}
	p.telemetry.mu.Unlock()

	// Walk live descriptors for live backlog, bucket rankings, histograms, and Little's Law.
	type liveL struct {
		scope   queue.ScopePath
		backlog int64
		inProg  int64
	}
	envLive := make(map[envTrafficKey]*liveL)
	funcLive := make(map[[16]byte]*liveL)
	keysPerFunc := make(map[[16]byte]int64)
	var allBuckets []queue.BucketRankingEntry

	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			h, d, ok := st.store.LookupByID(qid)
			if !ok {
				continue
			}
			ptr, okPtr := st.store.PointerKeyFor(d)
			if !okPtr {
				continue
			}
			if opts.FilterAccount != nil && ptr.Scope.L1 != *opts.FilterAccount {
				continue
			}
			if opts.FilterScope != nil && opts.FilterLevel != 0 && !pointerMatchesScopePath(ptr, *opts.FilterScope, opts.FilterLevel) {
				continue
			}
			fr := funcRates[ptr.Scope.L4]
			be := p.bucketRankingEntryLocked(st, h, d, ptr, nowMS, fr[0], fr[1], bucketRankingTopKeysCap)
			if be.Depth == 0 && be.InProgCount == 0 && !be.Parked {
				continue
			}
			snap.BacklogSize += be.Depth
			snap.InProgCount += be.InProgCount
			if be.Depth > 0 {
				snap.BucketDepthBins[log2HistBin(be.Depth)]++
			}
			keysPerFunc[ptr.Scope.L4]++
			allBuckets = append(allBuckets, be)

			ek := envTrafficKey{l1: ptr.Scope.L1, l2: ptr.Scope.L2}
			el := envLive[ek]
			if el == nil {
				el = &liveL{scope: queue.ScopePath{L1: ptr.Scope.L1, L2: ptr.Scope.L2}}
				envLive[ek] = el
			}
			el.backlog += be.Depth
			el.inProg += be.InProgCount

			fl := funcLive[ptr.Scope.L4]
			if fl == nil {
				fl = &liveL{scope: ptr.Scope}
				funcLive[ptr.Scope.L4] = fl
			}
			fl.backlog += be.Depth
			fl.inProg += be.InProgCount
		}
		st.mu.Unlock()
	}
	snap.TotalWIP = snap.BacklogSize + snap.InProgCount

	for _, cnt := range keysPerFunc {
		if cnt > 0 {
			snap.KeysPerFunctionBins[log2HistBin(cnt)]++
			if cnt > snap.MaxFunctionKeys {
				snap.MaxFunctionKeys = cnt
			}
		}
	}

	// Sort and cap Top-K traffic lists.
	sort.Slice(snap.TopAccounts, func(i, j int) bool { return snap.TopAccounts[i].EstOps > snap.TopAccounts[j].EstOps })
	if len(snap.TopAccounts) > topN {
		snap.TopAccounts = snap.TopAccounts[:topN]
	}
	sort.Slice(snap.TopEnvs, func(i, j int) bool { return snap.TopEnvs[i].EstOps > snap.TopEnvs[j].EstOps })
	if len(snap.TopEnvs) > topN {
		snap.TopEnvs = snap.TopEnvs[:topN]
	}
	sort.Slice(snap.TopFunctions, func(i, j int) bool { return snap.TopFunctions[i].EstOps > snap.TopFunctions[j].EstOps })
	if len(snap.TopFunctions) > topN {
		snap.TopFunctions = snap.TopFunctions[:topN]
	}
	sort.Slice(snap.TopHotKeys, func(i, j int) bool { return snap.TopHotKeys[i].EstOps > snap.TopHotKeys[j].EstOps })
	if len(snap.TopHotKeys) > topN {
		snap.TopHotKeys = snap.TopHotKeys[:topN]
	}
	sort.Slice(snap.TopDeadClients, func(i, j int) bool { return snap.TopDeadClients[i].EstOps > snap.TopDeadClients[j].EstOps })
	if len(snap.TopDeadClients) > topN {
		snap.TopDeadClients = snap.TopDeadClients[:topN]
	}

	// Bucket rankings: Depth, Cardinality, Burndown.
	if len(allBuckets) > 0 {
		byDepth := slices.Clone(allBuckets)
		sort.Slice(byDepth, func(i, j int) bool { return byDepth[i].Depth > byDepth[j].Depth })
		if len(byDepth) > bucketTopN {
			byDepth = byDepth[:bucketTopN]
		}
		snap.TopBucketsByDepth = byDepth

		byCard := slices.Clone(allBuckets)
		sort.Slice(byCard, func(i, j int) bool { return byCard[i].EstCardinality > byCard[j].EstCardinality })
		if len(byCard) > bucketTopN {
			byCard = byCard[:bucketTopN]
		}
		snap.TopBucketsByCardinality = byCard

		var withBurndown []queue.BucketRankingEntry
		for _, b := range allBuckets {
			if b.BurndownKnown && b.EstBurndownSec > 0 {
				withBurndown = append(withBurndown, b)
			}
		}
		sort.Slice(withBurndown, func(i, j int) bool { return withBurndown[i].EstBurndownSec > withBurndown[j].EstBurndownSec })
		if len(withBurndown) > bucketTopN {
			withBurndown = withBurndown[:bucketTopN]
		}
		snap.TopBucketsByBurndown = withBurndown
	}

	buildLL := func(scope queue.ScopePath, backlog, inProg int64, c trafficCounters) queue.LittlesLawMetrics {
		m := queue.LittlesLawMetrics{
			Scope:            scope,
			BacklogSize:      backlog,
			InProgCount:      inProg,
			TotalWIP:         backlog + inProg,
			EnqueueCount:     c.enqueues,
			ClaimCount:       c.claims,
			AckCount:         c.acks,
			ScavengeCount:    c.scavenges,
			SumSystemWaitMS:  c.sumSystemWaitMS,
			SumSojournWaitMS: c.sumSojournWaitMS,
			SumQueueWaitMS:   c.sumSojournWaitMS,
			SumExecTimeMS:    c.sumExecTimeMS,
			ArrivalRate:      float64(c.enqueues) / telemetryWindowSec,
			DispatchRate:     float64(c.claims) / telemetryWindowSec,
			CompletionRate:   float64(c.acks) / telemetryWindowSec,
			ScavengeRate:     float64(c.scavenges) / telemetryWindowSec,
		}
		if c.claims > 0 {
			m.MeanSystemWaitMS = float64(c.sumSystemWaitMS) / float64(c.claims)
			m.MeanSojournWaitMS = float64(c.sumSojournWaitMS) / float64(c.claims)
			m.MeanQueueWaitMS = m.MeanSojournWaitMS
		}
		if c.acks > 0 {
			m.MeanExecTimeMS = float64(c.sumExecTimeMS) / float64(c.acks)
		}
		if m.ArrivalRate > 0 {
			m.ImpliedQueueWaitSec = float64(backlog) / m.ArrivalRate
			m.ImpliedTotalResidenceSec = float64(m.TotalWIP) / m.ArrivalRate
		}
		if m.CompletionRate > 0 {
			m.ImpliedWIPTimeSec = float64(inProg) / m.CompletionRate
			m.EstDrainSec = float64(backlog) / m.CompletionRate
			m.SaturationRatio = m.ArrivalRate / m.CompletionRate
		}
		m.LittlesLawDrift = float64(m.TotalWIP) - m.ArrivalRate*((m.MeanQueueWaitMS+m.MeanExecTimeMS)/1000.0)
		return m
	}

	for ek, el := range envLive {
		snap.EnvLittlesLaw = append(snap.EnvLittlesLaw, buildLL(el.scope, el.backlog, el.inProg, envCounters[ek]))
	}
	sort.Slice(snap.EnvLittlesLaw, func(i, j int) bool { return snap.EnvLittlesLaw[i].TotalWIP > snap.EnvLittlesLaw[j].TotalWIP })
	if len(snap.EnvLittlesLaw) > topN {
		snap.EnvLittlesLaw = snap.EnvLittlesLaw[:topN]
	}

	for l4, fl := range funcLive {
		snap.FunctionLittlesLaw = append(snap.FunctionLittlesLaw, buildLL(fl.scope, fl.backlog, fl.inProg, funcCounters[l4].trafficCounters))
	}
	sort.Slice(snap.FunctionLittlesLaw, func(i, j int) bool { return snap.FunctionLittlesLaw[i].TotalWIP > snap.FunctionLittlesLaw[j].TotalWIP })
	if len(snap.FunctionLittlesLaw) > topN {
		snap.FunctionLittlesLaw = snap.FunctionLittlesLaw[:topN]
	}

	return snap
}
