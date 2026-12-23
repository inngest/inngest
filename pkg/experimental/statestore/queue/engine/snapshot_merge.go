package engine

import (
	"math"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	mergeTopKCap  = 64
	mergeMaxTopN  = 100
)

type mergeEnvScopeKey struct {
	L1 [16]byte
	L2 [16]byte
}

// spaceSavingTopK merges Top-K heavy-hitter lists across partitions/nodes.
type spaceSavingTopK struct {
	entries []queue.TopKeyEntry
}

func (s *spaceSavingTopK) merge(other []queue.TopKeyEntry) {
	if len(other) == 0 {
		return
	}
	byKey := make(map[uint64]queue.TopKeyEntry, len(s.entries)+len(other))
	for _, e := range s.entries {
		byKey[e.KeyHash] = e
	}
	for _, e := range other {
		if cur, ok := byKey[e.KeyHash]; ok {
			cur.Count += e.Count
			cur.Error += e.Error
			if len(cur.KeySample) == 0 && len(e.KeySample) > 0 {
				cur.KeySample = append([]byte(nil), e.KeySample...)
			}
			byKey[e.KeyHash] = cur
		} else {
			cp := e
			if len(e.KeySample) > 0 {
				cp.KeySample = append([]byte(nil), e.KeySample...)
			}
			byKey[e.KeyHash] = cp
		}
	}
	merged := make([]queue.TopKeyEntry, 0, len(byKey))
	for _, e := range byKey {
		merged = append(merged, e)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].Count != merged[j].Count {
			return merged[i].Count > merged[j].Count
		}
		return merged[i].KeyHash < merged[j].KeyHash
	})
	if len(merged) > queue.TopKCapacity {
		merged = merged[:queue.TopKCapacity]
	}
	s.entries = merged
}

func (s *spaceSavingTopK) topK(n int) []queue.TopKeyEntry {
	if len(s.entries) == 0 {
		return nil
	}
	cp := make([]queue.TopKeyEntry, len(s.entries))
	for i, e := range s.entries {
		cp[i] = queue.TopKeyEntry{
			KeyHash: e.KeyHash,
			Count:   e.Count,
			Error:   e.Error,
		}
		if len(e.KeySample) > 0 {
			cp[i].KeySample = make([]byte, len(e.KeySample))
			copy(cp[i].KeySample, e.KeySample)
		}
	}
	sort.Slice(cp, func(i, j int) bool {
		if cp[i].Count != cp[j].Count {
			return cp[i].Count > cp[j].Count
		}
		return cp[i].KeyHash < cp[j].KeyHash
	})
	if n > 0 && n < len(cp) {
		cp = cp[:n]
	}
	return cp
}

// MergeGroupSketches merges per-node GroupSketchesSnapshots into a cluster-wide
// aggregate (element-wise max HLL, merged Top-64, summed depth histogram & backlog).
func MergeGroupSketches(snaps ...queue.GroupSketchesSnapshot) queue.GroupSketchesSnapshot {
	var out queue.GroupSketchesSnapshot
	if len(snaps) == 0 {
		return out
	}
	out.GroupScope = snaps[0].GroupScope
	var topK spaceSavingTopK
	for i := range snaps {
		s := &snaps[i]
		hllMergeInto(&out.HLLCur, &s.HLLCur)
		hllMergeInto(&out.HLLPrev, &s.HLLPrev)
		topK.merge(s.TopKeys)
		out.TotalObserved += s.TotalObserved
		for j := 0; j < queue.DepthHistBins; j++ {
			out.DepthHistogram[j] += s.DepthHistogram[j]
		}
		out.BacklogSize += s.BacklogSize
	}
	var combined [queue.HLLRegisters]uint8
	for j := 0; j < queue.HLLRegisters; j++ {
		combined[j] = max(out.HLLCur[j], out.HLLPrev[j])
	}
	out.EstimatedUniqueKeys = hllEstimate(&combined)
	out.TopKeys = topK.topK(queue.TopKCapacity)
	return out
}

// MergeClientDeathSnapshots merges per-shard / per-node ClientDeathSnapshots
// into a cluster-wide ranking of dead, provisional-expiring, and zombie clients.
func MergeClientDeathSnapshots(snaps ...queue.ClientDeathSnapshot) queue.ClientDeathSnapshot {
	var topDead, topProv, topZombie spaceSavingTopK
	byClient := make(map[string]queue.ClientDeathEntry)
	for i := range snaps {
		s := &snaps[i]
		topDead.merge(s.TopDeadClients)
		topProv.merge(s.TopProvisionalDeathClients)
		topZombie.merge(s.TopZombieClients)
		for _, cl := range s.Clients {
			cur := byClient[cl.ClientID]
			cur.ClientID = cl.ClientID
			cur.ConfirmedDeaths += cl.ConfirmedDeaths
			cur.ProvisionalDeaths += cl.ProvisionalDeaths
			cur.StaleTokenRejects += cl.StaleTokenRejects
			cur.ActiveLeases += cl.ActiveLeases
			if cl.LastDeathAtMS > cur.LastDeathAtMS {
				cur.LastDeathAtMS = cl.LastDeathAtMS
			}
			byClient[cl.ClientID] = cur
		}
	}
	clients := make([]queue.ClientDeathEntry, 0, len(byClient))
	for _, cl := range byClient {
		clients = append(clients, cl)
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
		TopDeadClients:             topDead.topK(queue.TopKCapacity),
		TopProvisionalDeathClients: topProv.topK(queue.TopKCapacity),
		TopZombieClients:           topZombie.topK(queue.TopKCapacity),
		Clients:                    clients,
	}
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
	envMap := make(map[mergeEnvScopeKey]*queue.EnvTrafficEntry)
	fnMap := make(map[queue.ScopePath]*queue.FunctionTrafficEntry)
	hkMap := make(map[queue.PointerKey]*queue.HotKeyEntry)
	clMap := make(map[string]*queue.ClientTrafficEntry)
	envLLMap := make(map[mergeEnvScopeKey]*queue.LittlesLawMetrics)
	fnLLMap := make(map[queue.ScopePath]*queue.LittlesLawMetrics)
	depthBuckets := make(map[queue.PointerKey]*queue.BucketRankingEntry)
	cardBuckets := make(map[queue.PointerKey]*queue.BucketRankingEntry)
	burndownBuckets := make(map[queue.PointerKey]*queue.BucketRankingEntry)
	rows := make(scopeLatencyRollup)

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
		hllMergeInto(&out.HLLRegs, &s.HLLRegs)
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
			k := mergeEnvScopeKey{L1: e.AccountID, L2: e.EnvID}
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
			k := mergeEnvScopeKey{L1: e.Scope.L1, L2: e.Scope.L2}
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
	out.RollingUniqueKeys = uint64(math.Round(hllEstimate(&out.HLLRegs)))
	out.TopAccounts = finalizeAccountTraffic(acctMap, out.WindowSeconds, mergeTopKCap)
	out.TopEnvs = finalizeEnvTraffic(envMap, out.WindowSeconds, mergeTopKCap)
	out.TopFunctions = finalizeFunctionTraffic(fnMap, out.WindowSeconds, mergeTopKCap)
	out.TopHotKeys = finalizeHotKeyTraffic(hkMap, out.WindowSeconds, mergeTopKCap)
	out.TopDeadClients = finalizeClientTraffic(clMap, out.WindowSeconds, mergeTopKCap)
	out.TopBucketsByDepth = finalizeMergedBuckets(depthBuckets, bucketDepthBetter, false, mergeTopKCap)
	out.TopBucketsByCardinality = finalizeMergedBuckets(cardBuckets, bucketCardBetter, false, mergeTopKCap)
	out.TopBucketsByBurndown = finalizeMergedBuckets(burndownBuckets, bucketBurndownBetter, true, mergeTopKCap)
	out.EnvLittlesLaw = finalizeLittlesLaw(envLLMap, out.WindowSeconds)
	out.FunctionLittlesLaw = finalizeLittlesLaw(fnLLMap, out.WindowSeconds)
	rows.finish(&out, mergeMaxTopN)
	return out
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

func finalizeEnvTraffic(m map[mergeEnvScopeKey]*queue.EnvTrafficEntry, winSec float64, topN int) []queue.EnvTrafficEntry {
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

func computeMergedLittlesDerived(m *queue.LittlesLawMetrics, windowSec float64) {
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

func finalizeLittlesLaw[K comparable](m map[K]*queue.LittlesLawMetrics, winSec float64) []queue.LittlesLawMetrics {
	out := make([]queue.LittlesLawMetrics, 0, len(m))
	for _, e := range m {
		computeMergedLittlesDerived(e, winSec)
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

func cloneBucketRankingEntry(e queue.BucketRankingEntry) queue.BucketRankingEntry {
	cp := e
	if len(e.TopKeys) > 0 {
		cp.TopKeys = make([]queue.TopKeyEntry, len(e.TopKeys))
		for i, k := range e.TopKeys {
			var sample []byte
			if len(k.KeySample) > 0 {
				sample = append([]byte(nil), k.KeySample...)
			}
			cp.TopKeys[i] = queue.TopKeyEntry{
				KeyHash:   k.KeyHash,
				KeySample: sample,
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
			var merged spaceSavingTopK
			merged.merge(cur.TopKeys)
			merged.merge(e.TopKeys)
			cur.TopKeys = merged.topK(bucketRankingTopKeysCap)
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
