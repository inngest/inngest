package memory

import (
	"cmp"
	"math"
	"slices"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
)

const (
	defaultInspectLimit = 200
	maxInspectLimit     = 1000
)

// AccountInspectOptions configures (*Manager).InspectAccount.
type AccountInspectOptions struct {
	AccountID  uuid.UUID `json:"account_id"`
	FunctionID uuid.UUID `json:"function_id,omitempty"`
	// Limit bounds the number of counters returned.  Values <= 0 default to
	// 200; values > 1000 are capped to 1000.
	Limit int `json:"limit,omitempty"`
}

// CounterInspectEntry is the live state of one resolved constraint counter
// referenced by an account's active constraint sets.
type CounterInspectEntry struct {
	CellKey    string                       `json:"cell_key"`
	Scope      string                       `json:"scope"`
	EnvID      uuid.UUID                    `json:"env_id,omitempty"`
	FunctionID uuid.UUID                    `json:"function_id,omitempty"`
	Kind       constraintapi.ConstraintKind `json:"kind"`
	KeyHash    string                       `json:"key_hash,omitempty"`

	// Concurrency / semaphore fields
	Usage       int64  `json:"usage"`
	Capacity    int64  `json:"capacity"`
	Available   int64  `json:"available"`
	Weight      int64  `json:"weight,omitempty"`
	ReleaseMode string `json:"release_mode,omitempty"`

	// GCRA (rate limit / throttle) fields
	Limit        int   `json:"limit,omitempty"`
	PeriodMS     int64 `json:"period_ms,omitempty"`
	Burst        int   `json:"burst,omitempty"`
	TATMS        int64 `json:"tat_ms,omitempty"`
	ExpiresAtMS  int64 `json:"expires_at_ms,omitempty"`
	RetryAfterMS int64 `json:"retry_after_ms,omitempty"`

	ActiveLeases int64 `json:"active_leases"`
	Exhausted    bool  `json:"exhausted"`
}

// AccountInspectSnapshot is a point-in-time live counter snapshot for one
// account (optionally filtered to a single function).
type AccountInspectSnapshot struct {
	NowMS         int64                 `json:"now_ms"`
	AccountID     uuid.UUID             `json:"account_id"`
	FunctionID    uuid.UUID             `json:"function_id,omitempty"`
	ActiveSets    int64                 `json:"active_sets"`
	ActiveLeases  int64                 `json:"active_leases"`
	TotalCounters int                   `json:"total_counters"`
	Truncated     bool                  `json:"truncated,omitempty"`
	Counters      []CounterInspectEntry `json:"counters"`
}

func normalizeInspectLimit(limit int) int {
	if limit <= 0 {
		return defaultInspectLimit
	}
	if limit > maxInspectLimit {
		return maxInspectLimit
	}
	return limit
}

// peekSemCell reads a counter without allocating or replacing dead pointers.
func (m *Manager) peekSemCell(p *atomic.Pointer[semaphoreCell], key cellKey) int64 {
	if c := p.Load(); c != nil {
		if v, ok := c.load(); ok {
			return v
		}
	}
	return m.peekSem(key)
}

// peekGCRACell reads a GCRA cell without allocating or replacing dead pointers.
func (m *Manager) peekGCRACell(p *atomic.Pointer[gcraCell], key cellKey, nowMS int64) (tat float64, expiresAtMS int64, present bool) {
	if c := p.Load(); c != nil {
		st := c.state.Load()
		if st != deadGCRA {
			if st == nil || st.expiresAt <= nowMS {
				return 0, 0, false
			}
			return st.tat, st.expiresAt, true
		}
	}
	v, ok := m.gcra.Load(key)
	if !ok {
		return 0, 0, false
	}
	st := v.(*gcraCell).state.Load()
	if st == nil || st == deadGCRA || st.expiresAt <= nowMS {
		return 0, 0, false
	}
	return st.tat, st.expiresAt, true
}

func (m *Manager) buildCounterInspectEntry(pc passCtx, rc *resolvedConstraint) CounterInspectEntry {
	entry := CounterInspectEntry{
		CellKey:    formatCellKey(rc.hot.cell),
		Scope:      rc.hot.scope,
		EnvID:      rc.hot.envID,
		FunctionID: rc.hot.functionID,
		Kind:       rc.item.Kind,
		KeyHash:    rc.hot.keyHash,
	}

	switch rc.item.Kind {
	case constraintapi.ConstraintKindConcurrency:
		entry.Usage = m.peekSemCell(&rc.usage, rc.usageKey)
		entry.Capacity = int64(rc.limits.Limit)
		if entry.Capacity > entry.Usage {
			entry.Available = entry.Capacity - entry.Usage
		}
		entry.Exhausted = entry.Usage >= entry.Capacity

	case constraintapi.ConstraintKindSemaphore:
		entry.Usage = m.peekSemCell(&rc.usage, rc.usageKey)
		entry.Capacity = m.peekSemCell(&rc.capacity, rc.capacityKey)
		if entry.Capacity > entry.Usage {
			entry.Available = entry.Capacity - entry.Usage
		}
		entry.Weight = rc.weight
		if rc.release == constraintapi.SemaphoreReleaseManual {
			entry.ReleaseMode = "manual"
		} else {
			entry.ReleaseMode = "auto"
		}
		entry.Exhausted = entry.Capacity <= 0 || entry.Usage+rc.weight > entry.Capacity

	case constraintapi.ConstraintKindRateLimit, constraintapi.ConstraintKindThrottle:
		entry.Limit = rc.limits.Limit
		entry.Burst = rc.limits.Burst
		if rc.item.Kind == constraintapi.ConstraintKindRateLimit {
			entry.PeriodMS = int64(rc.limits.Period) / 1_000_000
		} else {
			entry.PeriodMS = int64(rc.limits.Period)
		}

		tat, expiresAtMS, present := m.peekGCRACell(&rc.gcra, rc.stateKey, pc.nowMS)
		res, _, _, _ := rc.gcraStep(pc, tat, present, 0)
		entry.Usage = max(res.Usage, 0)
		entry.Capacity = int64(rc.limits.Limit)
		entry.Available = int64(max(res.Remaining, 0))

		if present {
			if rc.item.Kind == constraintapi.ConstraintKindRateLimit {
				entry.TATMS = toInteger(tat / 1_000_000)
			} else {
				entry.TATMS = toInteger(tat)
			}
			entry.ExpiresAtMS = expiresAtMS
		}
		if res.RetryAfter > 0 {
			if rc.item.Kind == constraintapi.ConstraintKindRateLimit {
				entry.RetryAfterMS = max(int64(math.Ceil(res.RetryAfter/1_000_000)), 1)
			} else {
				entry.RetryAfterMS = max(int64(math.Ceil(res.RetryAfter)), 1)
			}
			entry.Exhausted = true
		}
	}

	return entry
}

// InspectAccount returns a read-only live snapshot of all resolved constraint
// counters referenced by opts.AccountID's active constraint sets (optionally
// narrowed to opts.FunctionID).  Safe to call concurrently with mutations.
func (m *Manager) InspectAccount(opts AccountInspectOptions) AccountInspectSnapshot {
	limit := normalizeInspectLimit(opts.Limit)
	now := m.clock.Now()
	pc := passCtx{
		nowMS: now.UnixMilli(),
		nowNS: now.UnixNano(),
	}

	snap := AccountInspectSnapshot{
		NowMS:      pc.nowMS,
		AccountID:  opts.AccountID,
		FunctionID: opts.FunctionID,
	}
	if opts.AccountID == uuid.Nil {
		return snap
	}

	type counterAcc struct {
		entry         CounterInspectEntry
		configVersion int
	}
	byCell := map[cellKey]*counterAcc{}

	m.sets.Range(func(_, v any) bool {
		s := v.(*constraintSet)
		if s.accountID != opts.AccountID {
			return true
		}
		if opts.FunctionID != uuid.Nil && s.functionID != opts.FunctionID {
			return true
		}
		setLeases := s.activeLeases.Load()
		snap.ActiveSets++
		snap.ActiveLeases += setLeases

		var seenInSet [constraintapi.MaxConstraints]cellKey
		nSeen := 0
		for i := range s.constraints {
			rc := &s.constraints[i]
			cell := rc.hot.cell
			dup := false
			for j := 0; j < nSeen; j++ {
				if seenInSet[j] == cell {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			if nSeen < len(seenInSet) {
				seenInSet[nSeen] = cell
				nSeen++
			}

			acc := byCell[cell]
			if acc == nil {
				entry := m.buildCounterInspectEntry(pc, rc)
				entry.ActiveLeases = setLeases
				byCell[cell] = &counterAcc{
					entry:         entry,
					configVersion: s.configVersion,
				}
				continue
			}
			totalLeases := acc.entry.ActiveLeases + setLeases
			if s.configVersion > acc.configVersion {
				acc.entry = m.buildCounterInspectEntry(pc, rc)
				acc.configVersion = s.configVersion
			}
			acc.entry.ActiveLeases = totalLeases
		}
		return true
	})

	if len(byCell) == 0 {
		return snap
	}

	entries := make([]CounterInspectEntry, 0, len(byCell))
	for _, acc := range byCell {
		entries = append(entries, acc.entry)
	}

	slices.SortFunc(entries, func(a, b CounterInspectEntry) int {
		if a.Exhausted != b.Exhausted {
			if a.Exhausted {
				return -1
			}
			return 1
		}
		aScore := max(a.Usage, a.RetryAfterMS)
		bScore := max(b.Usage, b.RetryAfterMS)
		if c := cmp.Compare(bScore, aScore); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Usage, a.Usage); c != 0 {
			return c
		}
		if c := cmp.Compare(b.RetryAfterMS, a.RetryAfterMS); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Scope, b.Scope); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		if c := cmp.Compare(a.KeyHash, b.KeyHash); c != 0 {
			return c
		}
		return cmp.Compare(a.CellKey, b.CellKey)
	})

	snap.TotalCounters = len(entries)
	if len(entries) > limit {
		entries = entries[:limit]
		snap.Truncated = true
	}
	snap.Counters = entries
	return snap
}
