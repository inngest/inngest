package engine

import (
	"math"
	"math/bits"
	"sort"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// bucketHLLPrecision is p=8 (256 byte registers, ~6.5% standard error).
	bucketHLLPrecision = 8
	// bucketHLLRegisters is 2^8 = 256 registers per lazy per-bucket HLL sketch.
	bucketHLLRegisters = 1 << bucketHLLPrecision

	// bucketHLLAlphaM is the standard HLL bias correction constant for m=256.
	bucketHLLAlphaM = 0.7213 / (1.0 + 1.079/float64(bucketHLLRegisters))

	// bucketTopKCap is the per-bucket Space-Saving heavy-hitter capacity for
	// colliding raw keys sharing one bounded bucket.
	bucketTopKCap = 16

	// bucketKeySampleMaxLen caps per-bucket stored KeySample copies so large
	// opaque samples cannot bloat DRAM.
	bucketKeySampleMaxLen = 64

	// bucketAckWindowMS is the 30-second sliding window size used for smooth
	// per-bucket completion-rate tracking (two windows => smooth decay to 0
	// over 60 seconds of inactivity).
	bucketAckWindowMS int64 = 30_000

	// bucketExecEMAAlpha is the EWMA smoothing factor for per-bucket execution
	// time (ackMS - claimMS).
	bucketExecEMAAlpha = 0.2

	// defaultBucketTopN is the default cap for TopBucketsBy* rankings in
	// TelemetrySnapshot when TopKOptions.TopN <= 0.
	defaultBucketTopN = 16

	// bucketRankingTopKeysCap caps TopKeys returned inside each
	// BucketRankingEntry in TelemetrySnapshot.
	bucketRankingTopKeysCap = 5
)

// observabilityKeyHash returns the un-modulo'd 64-bit hash used for
// cardinality and heavy-hitter observability sketches:
// RawKeyHash -> xxhash(KeySample) -> Pointer.KeyHash -> Pointer.RouteHash().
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

func cloneCappedKeySample(src []byte) []byte {
	if len(src) == 0 {
		return nil
	}
	n := min(len(src), bucketKeySampleMaxLen)
	cp := make([]byte, n)
	copy(cp, src[:n])
	return cp
}

// bucketHLL is a compact 256-byte HyperLogLog sketch (p=8, ~6.5% std error)
// lazily allocated only on buckets that observe >= 2 distinct raw keys.
type bucketHLL struct {
	regs [bucketHLLRegisters]uint8
}

// AddHash observes a 64-bit hash with zero heap allocations.
func (h *bucketHLL) AddHash(hash uint64) {
	idx := hash >> (64 - bucketHLLPrecision)
	// Keep remaining 56 bits shifted left; set sentinel bit at bit 7 so rho is in [1..57].
	w := (hash << bucketHLLPrecision) | (uint64(1) << (bucketHLLPrecision - 1))
	rho := uint8(bits.LeadingZeros64(w) + 1)
	if rho > h.regs[idx] {
		h.regs[idx] = rho
	}
}

// Estimate returns the estimated distinct cardinality.
func (h *bucketHLL) Estimate() float64 {
	var sum float64
	var zeros int
	for i := 0; i < bucketHLLRegisters; i++ {
		v := h.regs[i]
		if v == 0 {
			zeros++
		}
		if int(v) < len(hllInvPow2) {
			sum += hllInvPow2[v]
		} else {
			sum += math.Ldexp(1.0, -int(v))
		}
	}
	if zeros == bucketHLLRegisters {
		return 0
	}
	m := float64(bucketHLLRegisters)
	est := bucketHLLAlphaM * m * m / sum
	// Small-range linear counting correction.
	if est <= 2.5*m && zeros > 0 {
		return m * math.Log(m/float64(zeros))
	}
	return est
}

// Merge folds other into h via element-wise max.
func (h *bucketHLL) Merge(other *bucketHLL) {
	if other == nil {
		return
	}
	for i := 0; i < bucketHLLRegisters; i++ {
		if other.regs[i] > h.regs[i] {
			h.regs[i] = other.regs[i]
		}
	}
}

// bucketTopK is a fixed-capacity (16) Space-Saving heavy-hitter tracker for
// colliding raw keys sharing one bounded bucket.
type bucketTopK struct {
	entries [bucketTopKCap]queue.TopKeyEntry
	n       int
}

// Observe increments keyHash's count by weight (defaults to 1 when weight == 0).
func (b *bucketTopK) Observe(keyHash uint64, keySample []byte, weight uint64) {
	if weight == 0 {
		weight = 1
	}
	for i := 0; i < b.n; i++ {
		if b.entries[i].KeyHash == keyHash {
			b.entries[i].Count += weight
			if len(b.entries[i].KeySample) == 0 && len(keySample) > 0 {
				b.entries[i].KeySample = cloneCappedKeySample(keySample)
			}
			return
		}
	}
	sampleCopy := cloneCappedKeySample(keySample)
	if b.n < bucketTopKCap {
		b.entries[b.n] = queue.TopKeyEntry{
			KeyHash:   keyHash,
			KeySample: sampleCopy,
			Count:     weight,
			Error:     0,
		}
		b.n++
		return
	}
	minIdx := 0
	for i := 1; i < bucketTopKCap; i++ {
		if b.entries[i].Count < b.entries[minIdx].Count {
			minIdx = i
		}
	}
	minCount := b.entries[minIdx].Count
	b.entries[minIdx] = queue.TopKeyEntry{
		KeyHash:   keyHash,
		KeySample: sampleCopy,
		Count:     minCount + weight,
		Error:     minCount,
	}
}

// TopK returns up to n heaviest entries sorted descending by Count.
func (b *bucketTopK) TopK(n int) []queue.TopKeyEntry {
	if b.n == 0 || n <= 0 {
		return nil
	}
	cp := make([]queue.TopKeyEntry, b.n)
	for i := 0; i < b.n; i++ {
		e := b.entries[i]
		cp[i] = queue.TopKeyEntry{
			KeyHash:   e.KeyHash,
			KeySample: cloneBytes(e.KeySample),
			Count:     e.Count,
			Error:     e.Error,
		}
	}
	sort.Slice(cp, func(i, j int) bool {
		if cp[i].Count != cp[j].Count {
			return cp[i].Count > cp[j].Count
		}
		return cp[i].KeyHash < cp[j].KeyHash
	})
	if n < len(cp) {
		cp = cp[:n]
	}
	return cp
}

// bucketStatsSketch contains per-bucket HLL + Space-Saving Top-K and is ONLY
// allocated lazily on pointerState once a 2nd distinct rawKeyHash arrives.
type bucketStatsSketch struct {
	hll           bucketHLL
	topK          bucketTopK
	totalObserved uint64
}

// observeRawKeyLocked records a raw key hash & optional sample on ps.
// Single-key buckets allocate zero sketch structs (ps.sketch remains nil).
// Caller locks st.mu.
func (ps *pointerState) observeRawKeyLocked(rawKeyHash uint64, keySample []byte) {
	if rawKeyHash == 0 {
		return
	}
	if ps.sketch != nil {
		ps.sketch.hll.AddHash(rawKeyHash)
		ps.sketch.topK.Observe(rawKeyHash, keySample, 1)
		ps.sketch.totalObserved++
		return
	}
	if ps.firstRawKeyHash == 0 {
		ps.firstRawKeyHash = rawKeyHash
		ps.firstKeyCount = 1
		if len(keySample) > 0 {
			ps.firstKeySample = cloneCappedKeySample(keySample)
		}
		return
	}
	if ps.firstRawKeyHash == rawKeyHash {
		ps.firstKeyCount++
		if len(ps.firstKeySample) == 0 && len(keySample) > 0 {
			ps.firstKeySample = cloneCappedKeySample(keySample)
		}
		return
	}
	// 2nd distinct rawKeyHash observed: lazily promote to compact HLL + Top-K sketch.
	sk := &bucketStatsSketch{
		totalObserved: ps.firstKeyCount + 1,
	}
	sk.hll.AddHash(ps.firstRawKeyHash)
	sk.topK.Observe(ps.firstRawKeyHash, ps.firstKeySample, ps.firstKeyCount)
	sk.hll.AddHash(rawKeyHash)
	sk.topK.Observe(rawKeyHash, keySample, 1)
	ps.sketch = sk
	ps.firstKeySample = nil
}

// totalObservedLocked returns the exact total number of raw-key observations
// recorded on ps (consistent denominator for TopKeys share calculations).
// Caller locks st.mu.
func (ps *pointerState) totalObservedLocked() uint64 {
	if ps.sketch != nil {
		return ps.sketch.totalObserved
	}
	return ps.firstKeyCount
}

// recordAckLocked updates per-bucket execution time EWMA and rolling 30s
// completion-rate sliding windows. Caller locks st.mu.
func (ps *pointerState) recordAckLocked(nowMS int64, execMS int64) {
	if execMS < 0 {
		execMS = 0
	}
	if !ps.hasExecEMA {
		ps.emaExecMS = float64(execMS)
		ps.hasExecEMA = true
	} else {
		ps.emaExecMS = bucketExecEMAAlpha*float64(execMS) + (1.0-bucketExecEMAAlpha)*ps.emaExecMS
	}

	winIdx := nowMS / bucketAckWindowMS
	if ps.ackWinIdx == 0 && ps.ackWinCur == 0 && ps.ackWinPrev == 0 {
		ps.ackWinIdx = winIdx
		ps.ackWinCur = 1
	} else if winIdx == ps.ackWinIdx {
		ps.ackWinCur++
	} else if winIdx == ps.ackWinIdx+1 {
		ps.ackWinPrev = ps.ackWinCur
		ps.ackWinCur = 1
		ps.ackWinIdx = winIdx
	} else if winIdx > ps.ackWinIdx+1 {
		ps.ackWinPrev = 0
		ps.ackWinCur = 1
		ps.ackWinIdx = winIdx
	} else {
		// Stale/out-of-order timestamp within existing window.
		ps.ackWinCur++
	}
	if nowMS > ps.lastAckMS {
		ps.lastAckMS = nowMS
	}
}

// estCardinalityLocked returns the estimated distinct raw-key cardinality in ps.
// Caller locks st.mu.
func (ps *pointerState) estCardinalityLocked() float64 {
	if ps.sketch != nil {
		return ps.sketch.hll.Estimate()
	}
	if ps.firstRawKeyHash != 0 {
		return 1
	}
	return 0
}

// topKeysLocked returns up to maxN colliding raw keys tracked for ps.
// Caller locks st.mu.
func (ps *pointerState) topKeysLocked(maxN int) []queue.TopKeyEntry {
	if maxN <= 0 {
		return nil
	}
	if ps.sketch != nil {
		return ps.sketch.topK.TopK(maxN)
	}
	if ps.firstRawKeyHash != 0 && ps.firstKeyCount > 0 {
		return []queue.TopKeyEntry{
			{
				KeyHash:   ps.firstRawKeyHash,
				KeySample: cloneBytes(ps.firstKeySample),
				Count:     ps.firstKeyCount,
			},
		}
	}
	return nil
}

// completionRateLocked computes the smooth per-second completion rate over the
// rolling 30s+30s sliding window, decaying smoothly to 0 after 60s without
// completions. Caller locks st.mu.
func (ps *pointerState) completionRateLocked(nowMS int64) float64 {
	if ps.ackWinCur == 0 && ps.ackWinPrev == 0 {
		return 0
	}
	if ps.lastAckMS > 0 && nowMS-ps.lastAckMS >= 2*bucketAckWindowMS {
		return 0
	}
	curIdx := nowMS / bucketAckWindowMS
	delta := curIdx - ps.ackWinIdx
	if delta >= 2 {
		return 0
	}
	var cur, prev uint32
	var elapsedInCurMS int64
	if delta <= 0 {
		cur = ps.ackWinCur
		prev = ps.ackWinPrev
		elapsedInCurMS = max(int64(0), nowMS-ps.ackWinIdx*bucketAckWindowMS)
		if elapsedInCurMS > bucketAckWindowMS {
			elapsedInCurMS = bucketAckWindowMS
		}
	} else {
		// delta == 1: previous current window is now decaying across this 30s window.
		cur = 0
		prev = ps.ackWinCur
		elapsedInCurMS = max(int64(0), nowMS-curIdx*bucketAckWindowMS)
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

func computeBurndown(depth, inProgCount int64, bucketRate, bucketExecMS, funcMeanExecMS, funcCompletionRate float64) (burndownSec float64, known bool, source string) {
	if depth <= 0 {
		return 0, true, "empty"
	}
	if bucketRate > 0 {
		return float64(depth) / bucketRate, true, "bucket_rate"
	}
	if bucketExecMS > 0 {
		conc := max(int64(1), inProgCount)
		return (float64(depth) * bucketExecMS / 1000.0) / float64(conc), true, "bucket_exec_time"
	}
	if funcCompletionRate > 0 {
		return float64(depth) / funcCompletionRate, true, "function_rate"
	}
	if funcMeanExecMS > 0 {
		conc := max(int64(1), inProgCount)
		return (float64(depth) * funcMeanExecMS / 1000.0) / float64(conc), true, "function_exec_time"
	}
	return 0, false, "unknown"
}

// computeBurndownLocked estimates seconds required to drain ps's current backlog
// using bucket-level rate/exec time first and falling back to function-level
// rolling telemetry. Caller locks st.mu.
func (t *Table) computeBurndownLocked(ps *pointerState, nowMS int64, funcMeanExecMS float64, funcCompletionRate float64) (burndownSec float64, known bool, source string) {
	volProv := t.volatileProvCountLocked(ps)
	return computeBurndown(t.unreservedBacklogLocked(ps), ps.inProgCount+volProv, ps.completionRateLocked(nowMS), ps.emaExecMS, funcMeanExecMS, funcCompletionRate)
}

// bucketRankingEntryLocked builds a BucketRankingEntry snapshot for ps.
// Caller locks st.mu.
func (t *Table) bucketRankingEntryLocked(ps *pointerState, nowMS int64, funcMeanExecMS float64, funcCompletionRate float64, topKeysCap int) queue.BucketRankingEntry {
	var nextAtMS int64
	if minAt, ok := t.minUnreservedHotOrColdAtMSLocked(ps); ok {
		nextAtMS = minAt
	}
	var parkWake int64
	if ps.parked {
		parkWake = ps.wakeAtMS
	}
	volProv := t.volatileProvCountLocked(ps)
	burndownSec, burndownKnown, burndownSource := t.computeBurndownLocked(ps, nowMS, funcMeanExecMS, funcCompletionRate)
	return queue.BucketRankingEntry{
		Pointer:        ps.ptr,
		Depth:          t.unreservedBacklogLocked(ps),
		HotCount:       t.unreservedHotLenLocked(ps),
		L0Count:        ps.l0Count,
		ColdCount:      ps.coldCount,
		InProgCount:    ps.inProgCount + volProv,
		Parked:         ps.parked,
		ParkWakeAtMS:   parkWake,
		NextAtMS:       nextAtMS,
		EstCardinality: ps.estCardinalityLocked(),
		TopKeys:        ps.topKeysLocked(topKeysCap),
		TotalObserved:  ps.totalObservedLocked(),
		MeanExecTimeMS: ps.emaExecMS,
		CompletionRate: ps.completionRateLocked(nowMS),
		EstBurndownSec: burndownSec,
		BurndownKnown:  burndownKnown,
		BurndownSource: burndownSource,
	}
}
