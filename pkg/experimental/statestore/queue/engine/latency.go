package engine

import (
	"bytes"
	"math"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

func millisecondsToUS(ms int64) uint64 {
	if ms <= 0 {
		return 0
	}
	if uint64(ms) > math.MaxUint64/1000 {
		return math.MaxUint64
	}
	return uint64(ms) * 1000
}

func (a *littlesAccum) timings() *queue.ScopeLatency {
	if a.latency == nil {
		a.latency = &queue.ScopeLatency{}
	}
	return a.latency
}

func (t *Table) eligibleAgeLocked(ptr queue.PointerKey, ps *pointerState, nowMS int64) int64 {
	if !ps.isReady || !t.canBeReadyLocked(ps) || ps.awaitingConfirmLocked() || t.scopeCtrl.IsPointerPaused(ptr) {
		return 0
	}
	at, ok := t.minUnreservedHotOrColdAtMSLocked(ps)
	if !ok {
		return 0
	}
	age, _ := computeClaimLatency(nowMS, at, ps.lastUnparkedAtMS)
	return age
}

// ScopeLatencySnapshot reports one scope, the window in seconds, and whether
// samples can be missing.  a tenant can have more functions than a ranked
// snapshot returns, so combine all matching functions before any ranking.
func (t *Table) ScopeLatencySnapshot(nowMS int64, scope queue.ScopePath, level uint8) (queue.ScopeLatency, float64, bool) {
	return t.latencySnapshot(nowMS, scope, level, false)
}

// QueueLatencySnapshot includes system jobs with an empty scope.
// the ranked scope lists omit those jobs.
func (t *Table) QueueLatencySnapshot(nowMS int64) (queue.ScopeLatency, float64, bool) {
	return t.latencySnapshot(nowMS, queue.ScopePath{}, 0, true)
}

// QueueHistograms reads job timings for the dashboard.  the refresh skips
// the scan of all queue pointers needed to find the oldest eligible job.
func (t *Table) QueueHistograms() (queue.ScopeLatency, float64, bool) {
	return t.latencyHistograms(t.clock.NowMS(), queue.ScopePath{}, 0, true)
}

func (t *Table) latencyHistograms(nowMS int64, scope queue.ScopePath, level uint8, all bool) (queue.ScopeLatency, float64, bool) {
	row := queue.ScopeLatency{Scope: scope, Level: level}
	partial := false
	var seconds float64
	tt := t.telemetry
	add := func(w *telemetryHalfWindow) {
		partial = partial || w.latencyEvicted
		for sc, a := range w.funcLL {
			if a.latency != nil && (all || pointerMatchesScopePath(queue.PointerKey{Scope: sc}, scope, level)) {
				row.Merge(a.latency)
			}
		}
	}
	for i := range tt.shards {
		s := &tt.shards[i]
		s.mu.Lock()
		if s.cur != nil {
			s.advanceLocked(tt, nowMS, false)
			if ws := s.windowSecondsLocked(nowMS); ws > seconds {
				seconds = ws
			}
			add(s.cur)
			if s.hasPrev {
				add(s.prev)
			}
		}
		s.mu.Unlock()
	}
	if seconds <= 0 {
		seconds = 1.0
	}
	return row, seconds, partial
}

func (t *Table) latencySnapshot(nowMS int64, scope queue.ScopePath, level uint8, all bool) (queue.ScopeLatency, float64, bool) {
	if nowMS <= 0 {
		nowMS = t.clock.NowMS()
	}
	row, seconds, partial := t.latencyHistograms(nowMS, scope, level, all)
	partial = partial || t.HasEvictedReadyPointers() || t.unhydratedDeltaCount.Load() > 0

	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if all || pointerMatchesScopePath(ptr, scope, level) {
				row.OldestEligibleAgeMS = max(row.OldestEligibleAgeMS, t.eligibleAgeLocked(ptr, ps, nowMS))
			}
		}
		st.mu.Unlock()
	}
	return row, seconds, partial
}

// keep only one set of histograms per function while processing claims.
// combine the samples for each parent after releasing the telemetry lock.
type latencyRows map[uint8]map[queue.ScopePath]*latencyEntry

type latencyEntry struct {
	scope    queue.ScopePath
	oldestMS int64
	// a stalled queue can have a backlog without a single claimed item.
	// allocate the histograms only for scopes that have samples.
	samples *queue.ScopeLatency
}

func (rows latencyRows) rollup(sc queue.ScopePath, samples *queue.ScopeLatency, age int64, opts queue.TopKOptions) {
	first := queue.ScopeLevelL1
	if opts.FilterScope != nil && isValidScopeLevel(opts.FilterLevel) {
		first = opts.FilterLevel
	}
	for level := queue.ScopeLevelL4; level >= first; level-- {
		if scopeIDForLevel(queue.PointerKey{Scope: sc}, level) != ([16]byte{}) {
			rows.add(sc, level, samples, age)
		}
		switch level {
		case queue.ScopeLevelL4:
			sc.L4 = [16]byte{}
		case queue.ScopeLevelL3:
			sc.L3 = [16]byte{}
		case queue.ScopeLevelL2:
			sc.L2 = [16]byte{}
		}
	}
}

func (rows latencyRows) add(scope queue.ScopePath, level uint8, sample *queue.ScopeLatency, age int64) {
	m := rows[level]
	if m == nil {
		m = make(map[queue.ScopePath]*latencyEntry)
		rows[level] = m
	}
	e := m[scope]
	if e == nil {
		e = &latencyEntry{scope: scope}
		m[scope] = e
	}
	e.oldestMS = max(e.oldestMS, age)
	if sample == nil {
		return
	}
	if e.samples == nil {
		cp := *sample
		e.samples = &cp
		return
	}
	e.samples.Merge(sample)
}

func (e *latencyEntry) slowestUS() uint64 {
	if e.samples == nil {
		return 0
	}
	return max(e.samples.QueueWait.MaxUS, e.samples.Execution.MaxUS)
}

func (rows latencyRows) finish(out *queue.TopKSnapshot, limit int) {
	var count int
	for _, m := range rows {
		count += min(len(m), limit)
	}
	if count == 0 {
		return
	}
	out.Latency = make([]queue.ScopeLatency, 0, count)
	for level := queue.ScopeLevelL1; level <= queue.ScopeLevelL4; level++ {
		m := rows[level]
		if len(m) == 0 {
			continue
		}
		entries := make([]*latencyEntry, 0, len(m))
		for _, e := range m {
			entries = append(entries, e)
		}
		sort.Slice(entries, func(i, j int) bool {
			a, b := entries[i], entries[j]
			if a.oldestMS != b.oldestMS {
				return a.oldestMS > b.oldestMS
			}
			if a.slowestUS() != b.slowestUS() {
				return a.slowestUS() > b.slowestUS()
			}
			x, y := a.scope, b.scope
			if x.L1 != y.L1 {
				return bytes.Compare(x.L1[:], y.L1[:]) < 0
			}
			if x.L2 != y.L2 {
				return bytes.Compare(x.L2[:], y.L2[:]) < 0
			}
			if x.L3 != y.L3 {
				return bytes.Compare(x.L3[:], y.L3[:]) < 0
			}
			return bytes.Compare(x.L4[:], y.L4[:]) < 0
		})
		if len(entries) > limit {
			out.LatencyPartial = true
			entries = entries[:limit]
		}
		for _, e := range entries {
			var entry queue.ScopeLatency
			if e.samples != nil {
				entry = *e.samples
			}
			entry.Scope = e.scope
			entry.Level = level
			entry.OldestEligibleAgeMS = e.oldestMS
			out.Latency = append(out.Latency, entry)
		}
	}
}
