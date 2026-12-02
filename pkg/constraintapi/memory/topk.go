package memory

import (
	"cmp"
	"fmt"
	"math"
	"math/bits"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
)

const (
	// topKWindow is the duration of one half of the cur/prev sliding window,
	// giving a 5-10 minute effective rolling window.
	topKWindow   = 5 * time.Minute
	topKWindowMS = int64(topKWindow / time.Millisecond)

	// topKCapacity bounds every Space-Saving sketch to a fixed number of
	// tracked keys so memory never grows with key cardinality.
	topKCapacity = 64

	defaultTopN = 20
	maxTopN     = 100

	// hllP and hllM configure a 12-bit HyperLogLog (4096 registers = 4 KB per
	// window, 8 KB total for cur + prev).
	hllP = 12
	hllM = 1 << hllP
	// alpha12 is the Flajolet et al. bias correction constant for m = 4096:
	// 0.7213 / (1 + 1.079 / 4096).
	hllAlpha12 = 0.7213 / (1.0 + 1.079/float64(hllM))
)

// KeysPerFunctionBinLabels are the human-readable labels for the 16 log-scale
// histogram bins in TopKSnapshot.KeysPerFunctionBins.
var KeysPerFunctionBinLabels = [16]string{
	"1", "2", "3-4", "5-8", "9-16", "17-32", "33-64", "65-128",
	"129-256", "257-512", "513-1024", "1025-2048", "2049-4096",
	"4097-8192", "8193-16384", "16385+",
}

// TopKOptions configures (*Manager).TopK.
type TopKOptions struct {
	// TopN is the maximum number of entries returned in each Top-K list.
	// Values <= 0 default to 20; values > 100 are capped to 100.
	TopN int `json:"top_n,omitempty"`
	// AccountID filters all Top-K lists, LiveSets, and KeysPerFunctionBins to
	// that account when non-nil.
	AccountID uuid.UUID `json:"account_id,omitempty"`
}

// AccountTrafficEntry is one account in the rolling Top-K traffic sketch.
// Space-Saving guarantees that the observed sampled weight lies in
// [EstReqs - EstReqsError, EstReqs]; Samples is the number of raw samples
// observed for this entry since it entered the sketch.
type AccountTrafficEntry struct {
	AccountID       uuid.UUID `json:"account_id"`
	EstReqs         int64     `json:"est_reqs"`
	EstReqsError    int64     `json:"est_reqs_error"`
	Samples         int64     `json:"samples"`
	EstLimited      int64     `json:"est_limited"`
	EstExhausted    int64     `json:"est_exhausted"`
	EstRPS          float64   `json:"est_rps"`
	EstLimitedRPS   float64   `json:"est_limited_rps"`
	EstExhaustedRPS float64   `json:"est_exhausted_rps"`
}

// FunctionTrafficEntry is one function in the rolling Top-K traffic sketch.
type FunctionTrafficEntry struct {
	AccountID       uuid.UUID `json:"account_id"`
	EnvID           uuid.UUID `json:"env_id"`
	FunctionID      uuid.UUID `json:"function_id"`
	EstReqs         int64     `json:"est_reqs"`
	EstReqsError    int64     `json:"est_reqs_error"`
	Samples         int64     `json:"samples"`
	EstLimited      int64     `json:"est_limited"`
	EstExhausted    int64     `json:"est_exhausted"`
	EstRPS          float64   `json:"est_rps"`
	EstLimitedRPS   float64   `json:"est_limited_rps"`
	EstExhaustedRPS float64   `json:"est_exhausted_rps"`
}

// HotKeyEntry is one resolved constraint counter in the rolling Top-K traffic
// sketch.  CellKey uniquely identifies the resolved counter so distinct scopes
// or expressions never collapse, and shared account/env counters aggregate
// across functions (with FunctionID empty).
type HotKeyEntry struct {
	CellKey         string                       `json:"cell_key"`
	AccountID       uuid.UUID                    `json:"account_id"`
	EnvID           uuid.UUID                    `json:"env_id,omitempty"`
	FunctionID      uuid.UUID                    `json:"function_id,omitempty"`
	Scope           string                       `json:"scope,omitempty"`
	Kind            constraintapi.ConstraintKind `json:"kind"`
	KeyHash         string                       `json:"key_hash"`
	EstReqs         int64                        `json:"est_reqs"`
	EstReqsError    int64                        `json:"est_reqs_error"`
	Samples         int64                        `json:"samples"`
	EstLimited      int64                        `json:"est_limited"`
	EstExhausted    int64                        `json:"est_exhausted"`
	EstRPS          float64                      `json:"est_rps"`
	EstLimitedRPS   float64                      `json:"est_limited_rps"`
	EstExhaustedRPS float64                      `json:"est_exhausted_rps"`
}

// AccountSetsEntry is one account's exact active constraint set and lease counts.
type AccountSetsEntry struct {
	AccountID    uuid.UUID `json:"account_id"`
	ActiveSets   int64     `json:"active_sets"`
	ActiveLeases int64     `json:"active_leases"`
}

// FunctionSetsEntry is one function's exact active constraint set and lease counts.
type FunctionSetsEntry struct {
	AccountID    uuid.UUID `json:"account_id"`
	EnvID        uuid.UUID `json:"env_id"`
	FunctionID   uuid.UUID `json:"function_id"`
	ActiveSets   int64     `json:"active_sets"`
	ActiveLeases int64     `json:"active_leases"`
}

// ShardMetricsSummary is a lightweight point-in-time summary of one shard's
// rolling traffic and exact live state counts.
type ShardMetricsSummary struct {
	WindowSeconds     float64 `json:"window_seconds"`
	EstRPS            float64 `json:"est_rps"`
	EstLimitedRPS     float64 `json:"est_limited_rps"`
	RollingUniqueKeys uint64  `json:"rolling_unique_keys"`
	LiveSets          int64   `json:"live_sets"`
	LiveSemaphores    int64   `json:"live_semaphores"`
	LiveGCRA          int64   `json:"live_gcra"`
	LiveLeases        int64   `json:"live_leases"`
}

// TopKSnapshot is a point-in-time snapshot of a shard's (or merged shards')
// rolling heavy hitters, rolling unique keys, exact live state counts, and
// keys-per-function distribution.
type TopKSnapshot struct {
	WindowSeconds float64 `json:"window_seconds"`

	RollingUniqueKeys uint64 `json:"rolling_unique_keys"`

	LiveSets       int64 `json:"live_sets"`
	LiveSemaphores int64 `json:"live_semaphores"`
	LiveGCRA       int64 `json:"live_gcra"`
	LiveLeases     int64 `json:"live_leases"`

	KeysPerFunctionBins [16]int64 `json:"keys_per_function_bins"`
	MaxFunctionKeys     int64     `json:"max_function_keys"`

	TopAccountsByReqs  []AccountTrafficEntry  `json:"top_accounts_by_reqs"`
	TopFunctionsByReqs []FunctionTrafficEntry `json:"top_functions_by_reqs"`
	TopHotKeys         []HotKeyEntry          `json:"top_hot_keys"`

	TopAccountsBySets    []AccountSetsEntry  `json:"top_accounts_by_sets"`
	TopFunctionsBySets   []FunctionSetsEntry `json:"top_functions_by_sets"`
	TopAccountsByLeases  []AccountSetsEntry  `json:"top_accounts_by_leases"`
	TopFunctionsByLeases []FunctionSetsEntry `json:"top_functions_by_leases"`
}

type fnKey struct {
	accountID  uuid.UUID
	envID      uuid.UUID
	functionID uuid.UUID
}

// hotKey identifies one resolved counter (by cellKey) along with its
// deterministic scope and entity attribution.  Non-function scopes leave
// functionID zero so shared account/env counters aggregate across functions.
type hotKey struct {
	cell       cellKey
	accountID  uuid.UUID
	envID      uuid.UUID
	functionID uuid.UUID
	scope      string
	kind       constraintapi.ConstraintKind
	keyHash    string
}

func formatCellKey(k cellKey) string {
	return fmt.Sprintf("%016x%016x", k.a, k.b)
}

type ssEntry[K comparable] struct {
	key       K
	reqs      int64
	reqsErr   int64
	samples   int64
	limited   int64
	exhausted int64
}

// spaceSaving is a fixed-capacity Space-Saving heavy-hitter sketch with zero
// heap allocations on update.  It records both the canonical Space-Saving
// eviction error bound (reqsErr) and raw sample counts (samples) so callers
// can distinguish genuinely busy keys from quiet keys that inherited weight
// from an evicted slot.
type spaceSaving[K comparable] struct {
	entries [topKCapacity]ssEntry[K]
	n       int
}

func (s *spaceSaving[K]) add(key K, reqsDelta, limitedDelta, exhaustedDelta int64) {
	for i := 0; i < s.n; i++ {
		if s.entries[i].key == key {
			s.entries[i].reqs += reqsDelta
			s.entries[i].samples++
			s.entries[i].limited += limitedDelta
			s.entries[i].exhausted += exhaustedDelta
			return
		}
	}
	if s.n < topKCapacity {
		s.entries[s.n] = ssEntry[K]{
			key:       key,
			reqs:      reqsDelta,
			samples:   1,
			limited:   limitedDelta,
			exhausted: exhaustedDelta,
		}
		s.n++
		return
	}
	minIdx := 0
	for i := 1; i < topKCapacity; i++ {
		if s.entries[i].reqs < s.entries[minIdx].reqs ||
			(s.entries[i].reqs == s.entries[minIdx].reqs && s.entries[i].limited < s.entries[minIdx].limited) {
			minIdx = i
		}
	}
	inherited := s.entries[minIdx].reqs
	s.entries[minIdx] = ssEntry[K]{
		key:       key,
		reqs:      inherited + reqsDelta,
		reqsErr:   inherited,
		samples:   1,
		limited:   limitedDelta,
		exhausted: exhaustedDelta,
	}
}

// hll12 is a 12-bit HyperLogLog (4096 registers) with linear counting for
// small cardinalities and zero allocations on update.
type hll12 struct {
	regs [hllM]uint8
}

func (h *hll12) add(hash uint64) {
	idx := hash >> (64 - hllP)
	// Set the bit right below the remaining (64-hllP) bits so LeadingZeros64
	// is bounded to [0, 64-hllP] and rho is in [1, 64-hllP+1].
	w := (hash << hllP) | (uint64(1) << (hllP - 1))
	rho := uint8(bits.LeadingZeros64(w)) + 1
	if rho > h.regs[idx] {
		h.regs[idx] = rho
	}
}

func (h *hll12) mergeFrom(other *hll12) {
	for i := range h.regs {
		if other.regs[i] > h.regs[i] {
			h.regs[i] = other.regs[i]
		}
	}
}

func (h *hll12) count() uint64 {
	var sum float64
	var zeros int
	for _, r := range h.regs {
		if r == 0 {
			zeros++
			sum += 1.0
		} else {
			sum += math.Ldexp(1.0, -int(r))
		}
	}
	est := hllAlpha12 * float64(hllM) * float64(hllM) / sum
	if est <= 2.5*float64(hllM) && zeros > 0 {
		est = float64(hllM) * math.Log(float64(hllM)/float64(zeros))
	}
	return uint64(math.Round(est))
}

func splitmix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// hashCellKey mixes a 128-bit cellKey into a uniformly distributed 64-bit hash
// via SplitMix64 for HLL insertion.
func hashCellKey(k cellKey) uint64 {
	return splitmix64(k.a ^ splitmix64(k.b))
}

type topKWindowState struct {
	accounts     spaceSaving[uuid.UUID]
	funcs        spaceSaving[fnKey]
	keys         spaceSaving[hotKey]
	hll          hll12
	totalReqs    int64
	totalLimited int64
}

type topKTracker struct {
	// epoch increments on every window rotation; nextRotateMS is the timestamp
	// at which curStartMS + topKWindowMS elapses.  Both are read atomically on
	// the hot path so ensureSetRecorded costs two atomic loads per cached set
	// lookup and only acquires mu once per 5-minute window per active set.
	epoch        atomic.Int64
	nextRotateMS atomic.Int64

	mu         sync.Mutex
	curStartMS int64
	hasPrev    bool
	cur        *topKWindowState
	prev       *topKWindowState
}

func newTopKTracker(nowMS int64) *topKTracker {
	tk := &topKTracker{
		curStartMS: nowMS,
		cur:        &topKWindowState{},
		prev:       &topKWindowState{},
	}
	tk.epoch.Store(1)
	tk.nextRotateMS.Store(nowMS + topKWindowMS)
	return tk
}

func (t *topKTracker) rotateLocked(nowMS int64) {
	elapsed := nowMS - t.curStartMS
	if elapsed < topKWindowMS {
		return
	}
	if elapsed >= 2*topKWindowMS {
		*t.prev = topKWindowState{}
		*t.cur = topKWindowState{}
		t.hasPrev = false
		t.curStartMS = nowMS
	} else {
		t.prev, t.cur = t.cur, t.prev
		*t.cur = topKWindowState{}
		t.hasPrev = true
		t.curStartMS += topKWindowMS
	}
	t.epoch.Add(1)
	t.nextRotateMS.Store(t.curStartMS + topKWindowMS)
}

func (t *topKTracker) rotate(nowMS int64) {
	t.mu.Lock()
	t.rotateLocked(nowMS)
	t.mu.Unlock()
}

// ensureSetRecorded adds s's constraint keys to the current window's HLL on
// the set's first use in each window.  Cached sets that stay live across
// window boundaries therefore remain counted in RollingUniqueKeys while active.
func (t *topKTracker) ensureSetRecorded(nowMS int64, s *constraintSet) {
	if len(s.constraints) == 0 {
		return
	}
	if nowMS < t.nextRotateMS.Load() && s.hllEpoch.Load() == t.epoch.Load() {
		return
	}
	t.mu.Lock()
	t.rotateLocked(nowMS)
	ep := t.epoch.Load()
	if s.hllEpoch.Swap(ep) != ep {
		for i := range s.constraints {
			rc := &s.constraints[i]
			t.cur.hll.add(hashCellKey(rc.hot.cell))
		}
	}
	t.mu.Unlock()
}

func constraintInList(list []uint8, idx uint8) bool {
	for _, i := range list {
		if i == idx {
			return true
		}
	}
	return false
}

func (m *Manager) observeAcquire(nowMS int64, set *constraintSet, rec *acquireRecord) {
	tk := m.topk.Load()
	if tk == nil {
		return
	}
	// Only a grant shortfall (granted < requested) counts as limited and
	// enters the 1-in-8 sampling group.  Consuming the last available slot
	// while receiving a full grant sets rec.ne > 0 without being limited, so
	// exhaustion is tracked separately.
	isLimited := rec.granted < rec.requested
	var weight int64
	if isLimited {
		if rand.Uint32()&7 != 0 {
			return
		}
		weight = 8
	} else {
		if rand.Uint32()&63 != 0 {
			return
		}
		weight = 64
	}
	tk.recordAcquire(nowMS, set, rec, weight)
}

func (t *topKTracker) recordAcquire(nowMS int64, set *constraintSet, rec *acquireRecord, weight int64) {
	isLimited := rec.granted < rec.requested
	isExhausted := rec.ne > 0
	var limitedDelta, exhaustedDelta int64
	if isLimited {
		limitedDelta = weight
	}
	if isExhausted {
		exhaustedDelta = weight
	}
	t.mu.Lock()
	t.rotateLocked(nowMS)
	t.cur.totalReqs += weight
	t.cur.totalLimited += limitedDelta
	t.cur.accounts.add(set.accountID, weight, limitedDelta, exhaustedDelta)
	t.cur.funcs.add(fnKey{
		accountID:  set.accountID,
		envID:      set.envID,
		functionID: set.functionID,
	}, weight, limitedDelta, exhaustedDelta)
	for i := range set.constraints {
		rc := &set.constraints[i]
		var cLimited, cExhausted int64
		if isLimited && constraintInList(rec.limiting[:rec.nl], uint8(i)) {
			cLimited = weight
		}
		if isExhausted && constraintInList(rec.exhausted[:rec.ne], uint8(i)) {
			cExhausted = weight
		}
		t.cur.keys.add(rc.hot, weight, cLimited, cExhausted)
	}
	t.mu.Unlock()
}

func (m *Manager) observeCheck(nowMS int64, set *constraintSet) {
	tk := m.topk.Load()
	if tk == nil {
		return
	}
	if rand.Uint32()&63 != 0 {
		return
	}
	const weight = int64(64)
	tk.mu.Lock()
	tk.rotateLocked(nowMS)
	tk.cur.totalReqs += weight
	tk.cur.accounts.add(set.accountID, weight, 0, 0)
	tk.cur.funcs.add(fnKey{
		accountID:  set.accountID,
		envID:      set.envID,
		functionID: set.functionID,
	}, weight, 0, 0)
	for i := range set.constraints {
		rc := &set.constraints[i]
		tk.cur.keys.add(rc.hot, weight, 0, 0)
	}
	tk.mu.Unlock()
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

func keysPerFunctionBin(n int64) int {
	if n <= 1 {
		return 0
	}
	b := bits.Len64(uint64(n - 1))
	if b >= 16 {
		return 15
	}
	return b
}

func compareUUID(a, b uuid.UUID) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

type trafficTotals struct {
	reqs      int64
	reqsErr   int64
	samples   int64
	limited   int64
	exhausted int64
}

func (t *trafficTotals) add(e reqStats) {
	t.reqs += e.reqs
	t.reqsErr += e.reqsErr
	t.samples += e.samples
	t.limited += e.limited
	t.exhausted += e.exhausted
}

type reqStats struct {
	reqs      int64
	reqsErr   int64
	samples   int64
	limited   int64
	exhausted int64
}

// TopK returns a point-in-time snapshot of rolling heavy hitters, rolling
// unique keys, exact live state counts, and the keys-per-function histogram.
// Safe to call concurrently with Acquire/Check/Release/Scavenge and safe when
// called on a follower (returns live-only state with empty traffic sketches).
func (m *Manager) TopK(opts TopKOptions) TopKSnapshot {
	topN := normalizeTopN(opts.TopN)
	nowMS := m.nowMS()

	var snap TopKSnapshot

	// 1. Copy out rolling sketches and HLL under the fast tracker mutex.
	if tk := m.topk.Load(); tk != nil {
		tk.mu.Lock()
		tk.rotateLocked(nowMS)

		elapsedMS := max(nowMS-tk.curStartMS, 0)
		totalMS := elapsedMS
		if tk.hasPrev {
			totalMS += topKWindowMS
		}
		windowSec := float64(totalMS) / 1000.0
		if windowSec < 1.0 {
			windowSec = 1.0
		}
		snap.WindowSeconds = windowSec

		mergedHLL := tk.cur.hll
		if tk.hasPrev {
			mergedHLL.mergeFrom(&tk.prev.hll)
		}

		curAccts := tk.cur.accounts
		curFuncs := tk.cur.funcs
		curKeys := tk.cur.keys
		hasPrev := tk.hasPrev
		var prevAccts spaceSaving[uuid.UUID]
		var prevFuncs spaceSaving[fnKey]
		var prevKeys spaceSaving[hotKey]
		if hasPrev {
			prevAccts = tk.prev.accounts
			prevFuncs = tk.prev.funcs
			prevKeys = tk.prev.keys
		}
		tk.mu.Unlock()

		snap.RollingUniqueKeys = mergedHLL.count()

		// Merge cur + prev sketches.
		acctMap := make(map[uuid.UUID]trafficTotals, curAccts.n+prevAccts.n)
		addAccts := func(ss *spaceSaving[uuid.UUID]) {
			for i := 0; i < ss.n; i++ {
				e := ss.entries[i]
				if opts.AccountID != uuid.Nil && e.key != opts.AccountID {
					continue
				}
				v := acctMap[e.key]
				v.add(reqStats{e.reqs, e.reqsErr, e.samples, e.limited, e.exhausted})
				acctMap[e.key] = v
			}
		}
		addAccts(&curAccts)
		if hasPrev {
			addAccts(&prevAccts)
		}
		if len(acctMap) > 0 {
			snap.TopAccountsByReqs = make([]AccountTrafficEntry, 0, len(acctMap))
			for id, v := range acctMap {
				snap.TopAccountsByReqs = append(snap.TopAccountsByReqs, AccountTrafficEntry{
					AccountID:       id,
					EstReqs:         v.reqs,
					EstReqsError:    v.reqsErr,
					Samples:         v.samples,
					EstLimited:      v.limited,
					EstExhausted:    v.exhausted,
					EstRPS:          float64(v.reqs) / windowSec,
					EstLimitedRPS:   float64(v.limited) / windowSec,
					EstExhaustedRPS: float64(v.exhausted) / windowSec,
				})
			}
			sortAccountTraffic(snap.TopAccountsByReqs)
			if len(snap.TopAccountsByReqs) > topN {
				snap.TopAccountsByReqs = snap.TopAccountsByReqs[:topN]
			}
		}

		fnMap := make(map[fnKey]trafficTotals, curFuncs.n+prevFuncs.n)
		addFuncs := func(ss *spaceSaving[fnKey]) {
			for i := 0; i < ss.n; i++ {
				e := ss.entries[i]
				if opts.AccountID != uuid.Nil && e.key.accountID != opts.AccountID {
					continue
				}
				v := fnMap[e.key]
				v.add(reqStats{e.reqs, e.reqsErr, e.samples, e.limited, e.exhausted})
				fnMap[e.key] = v
			}
		}
		addFuncs(&curFuncs)
		if hasPrev {
			addFuncs(&prevFuncs)
		}
		if len(fnMap) > 0 {
			snap.TopFunctionsByReqs = make([]FunctionTrafficEntry, 0, len(fnMap))
			for k, v := range fnMap {
				snap.TopFunctionsByReqs = append(snap.TopFunctionsByReqs, FunctionTrafficEntry{
					AccountID:       k.accountID,
					EnvID:           k.envID,
					FunctionID:      k.functionID,
					EstReqs:         v.reqs,
					EstReqsError:    v.reqsErr,
					Samples:         v.samples,
					EstLimited:      v.limited,
					EstExhausted:    v.exhausted,
					EstRPS:          float64(v.reqs) / windowSec,
					EstLimitedRPS:   float64(v.limited) / windowSec,
					EstExhaustedRPS: float64(v.exhausted) / windowSec,
				})
			}
			sortFunctionTraffic(snap.TopFunctionsByReqs)
			if len(snap.TopFunctionsByReqs) > topN {
				snap.TopFunctionsByReqs = snap.TopFunctionsByReqs[:topN]
			}
		}

		keyMap := make(map[hotKey]trafficTotals, curKeys.n+prevKeys.n)
		addKeys := func(ss *spaceSaving[hotKey]) {
			for i := 0; i < ss.n; i++ {
				e := ss.entries[i]
				if opts.AccountID != uuid.Nil && e.key.accountID != opts.AccountID {
					continue
				}
				v := keyMap[e.key]
				v.add(reqStats{e.reqs, e.reqsErr, e.samples, e.limited, e.exhausted})
				keyMap[e.key] = v
			}
		}
		addKeys(&curKeys)
		if hasPrev {
			addKeys(&prevKeys)
		}
		if len(keyMap) > 0 {
			snap.TopHotKeys = make([]HotKeyEntry, 0, len(keyMap))
			for k, v := range keyMap {
				snap.TopHotKeys = append(snap.TopHotKeys, HotKeyEntry{
					CellKey:         formatCellKey(k.cell),
					AccountID:       k.accountID,
					EnvID:           k.envID,
					FunctionID:      k.functionID,
					Scope:           k.scope,
					Kind:            k.kind,
					KeyHash:         k.keyHash,
					EstReqs:         v.reqs,
					EstReqsError:    v.reqsErr,
					Samples:         v.samples,
					EstLimited:      v.limited,
					EstExhausted:    v.exhausted,
					EstRPS:          float64(v.reqs) / windowSec,
					EstLimitedRPS:   float64(v.limited) / windowSec,
					EstExhaustedRPS: float64(v.exhausted) / windowSec,
				})
			}
			sortHotKeys(snap.TopHotKeys)
			if len(snap.TopHotKeys) > topN {
				snap.TopHotKeys = snap.TopHotKeys[:topN]
			}
		}
	}

	// 2. Walk live state read-only (safe concurrently with mutations).
	type setLeaseCounts struct {
		sets   int64
		leases int64
	}
	acctCounts := map[uuid.UUID]setLeaseCounts{}
	fnCounts := map[fnKey]setLeaseCounts{}
	m.sets.Range(func(_, v any) bool {
		s := v.(*constraintSet)
		if opts.AccountID != uuid.Nil && s.accountID != opts.AccountID {
			return true
		}
		leases := s.activeLeases.Load()
		snap.LiveSets++
		ac := acctCounts[s.accountID]
		ac.sets++
		ac.leases += leases
		acctCounts[s.accountID] = ac
		fk := fnKey{
			accountID:  s.accountID,
			envID:      s.envID,
			functionID: s.functionID,
		}
		fc := fnCounts[fk]
		fc.sets++
		fc.leases += leases
		fnCounts[fk] = fc
		return true
	})

	for _, c := range fnCounts {
		snap.KeysPerFunctionBins[keysPerFunctionBin(c.sets)]++
		if c.sets > snap.MaxFunctionKeys {
			snap.MaxFunctionKeys = c.sets
		}
	}

	if len(acctCounts) > 0 {
		snap.TopAccountsBySets = make([]AccountSetsEntry, 0, len(acctCounts))
		var byLeases []AccountSetsEntry
		for id, c := range acctCounts {
			e := AccountSetsEntry{
				AccountID:    id,
				ActiveSets:   c.sets,
				ActiveLeases: c.leases,
			}
			snap.TopAccountsBySets = append(snap.TopAccountsBySets, e)
			if c.leases > 0 {
				byLeases = append(byLeases, e)
			}
		}
		sortAccountSets(snap.TopAccountsBySets)
		if len(snap.TopAccountsBySets) > topN {
			snap.TopAccountsBySets = snap.TopAccountsBySets[:topN]
		}
		if len(byLeases) > 0 {
			sortAccountLeases(byLeases)
			if len(byLeases) > topN {
				byLeases = byLeases[:topN]
			}
			snap.TopAccountsByLeases = byLeases
		}
	}

	if len(fnCounts) > 0 {
		snap.TopFunctionsBySets = make([]FunctionSetsEntry, 0, len(fnCounts))
		var byLeases []FunctionSetsEntry
		for k, c := range fnCounts {
			e := FunctionSetsEntry{
				AccountID:    k.accountID,
				EnvID:        k.envID,
				FunctionID:   k.functionID,
				ActiveSets:   c.sets,
				ActiveLeases: c.leases,
			}
			snap.TopFunctionsBySets = append(snap.TopFunctionsBySets, e)
			if c.leases > 0 {
				byLeases = append(byLeases, e)
			}
		}
		sortFunctionSets(snap.TopFunctionsBySets)
		if len(snap.TopFunctionsBySets) > topN {
			snap.TopFunctionsBySets = snap.TopFunctionsBySets[:topN]
		}
		if len(byLeases) > 0 {
			sortFunctionLeases(byLeases)
			if len(byLeases) > topN {
				byLeases = byLeases[:topN]
			}
			snap.TopFunctionsByLeases = byLeases
		}
	}

	m.sems.Range(func(_, v any) bool {
		if _, alive := v.(*semaphoreCell).load(); alive {
			snap.LiveSemaphores++
		}
		return true
	})
	m.gcra.Range(func(_, v any) bool {
		if v.(*gcraCell).alive() {
			snap.LiveGCRA++
		}
		return true
	})
	snap.LiveLeases = int64(m.slab.live())

	return snap
}

// ShardMetricsSummary returns a lightweight point-in-time summary of rolling
// shard-level RPS, rolling unique keys, and exact live state counts without
// copying or sorting heavy-hitter sketches.
func (m *Manager) ShardMetricsSummary() ShardMetricsSummary {
	nowMS := m.nowMS()
	var out ShardMetricsSummary

	if tk := m.topk.Load(); tk != nil {
		tk.mu.Lock()
		tk.rotateLocked(nowMS)

		elapsedMS := max(nowMS-tk.curStartMS, 0)
		totalMS := elapsedMS
		totalReqs := tk.cur.totalReqs
		totalLimited := tk.cur.totalLimited
		mergedHLL := tk.cur.hll
		if tk.hasPrev {
			totalMS += topKWindowMS
			totalReqs += tk.prev.totalReqs
			totalLimited += tk.prev.totalLimited
			mergedHLL.mergeFrom(&tk.prev.hll)
		}
		tk.mu.Unlock()

		windowSec := float64(totalMS) / 1000.0
		if windowSec < 1.0 {
			windowSec = 1.0
		}
		out.WindowSeconds = windowSec
		out.EstRPS = float64(totalReqs) / windowSec
		out.EstLimitedRPS = float64(totalLimited) / windowSec
		out.RollingUniqueKeys = mergedHLL.count()
	}

	m.sets.Range(func(_, _ any) bool {
		out.LiveSets++
		return true
	})
	m.sems.Range(func(_, v any) bool {
		if _, alive := v.(*semaphoreCell).load(); alive {
			out.LiveSemaphores++
		}
		return true
	})
	m.gcra.Range(func(_, v any) bool {
		if v.(*gcraCell).alive() {
			out.LiveGCRA++
		}
		return true
	})
	out.LiveLeases = int64(m.slab.live())

	return out
}

type mergeHotKey struct {
	cellKey    string
	accountID  uuid.UUID
	envID      uuid.UUID
	functionID uuid.UUID
	scope      string
	kind       constraintapi.ConstraintKind
	keyHash    string
}

// MergeTopK merges multiple shard or node TopKSnapshots into a single combined
// snapshot truncated to topN entries per list.
func MergeTopK(snaps []TopKSnapshot, topN int) TopKSnapshot {
	topN = normalizeTopN(topN)
	if len(snaps) == 0 {
		return TopKSnapshot{}
	}

	type setLeaseCounts struct {
		sets   int64
		leases int64
	}
	var out TopKSnapshot
	acctReqs := map[uuid.UUID]*AccountTrafficEntry{}
	fnReqs := map[fnKey]*FunctionTrafficEntry{}
	hotKeys := map[mergeHotKey]*HotKeyEntry{}
	acctCounts := map[uuid.UUID]setLeaseCounts{}
	fnCounts := map[fnKey]setLeaseCounts{}

	for i := range snaps {
		s := &snaps[i]
		if s.WindowSeconds > out.WindowSeconds {
			out.WindowSeconds = s.WindowSeconds
		}
		out.RollingUniqueKeys += s.RollingUniqueKeys
		out.LiveSets += s.LiveSets
		out.LiveSemaphores += s.LiveSemaphores
		out.LiveGCRA += s.LiveGCRA
		out.LiveLeases += s.LiveLeases
		for b := range out.KeysPerFunctionBins {
			out.KeysPerFunctionBins[b] += s.KeysPerFunctionBins[b]
		}
		if s.MaxFunctionKeys > out.MaxFunctionKeys {
			out.MaxFunctionKeys = s.MaxFunctionKeys
		}

		for _, e := range s.TopAccountsByReqs {
			cur := acctReqs[e.AccountID]
			if cur == nil {
				cp := e
				acctReqs[e.AccountID] = &cp
			} else {
				cur.EstReqs += e.EstReqs
				cur.EstReqsError += e.EstReqsError
				cur.Samples += e.Samples
				cur.EstLimited += e.EstLimited
				cur.EstExhausted += e.EstExhausted
				cur.EstRPS += e.EstRPS
				cur.EstLimitedRPS += e.EstLimitedRPS
				cur.EstExhaustedRPS += e.EstExhaustedRPS
			}
		}
		for _, e := range s.TopFunctionsByReqs {
			k := fnKey{accountID: e.AccountID, envID: e.EnvID, functionID: e.FunctionID}
			cur := fnReqs[k]
			if cur == nil {
				cp := e
				fnReqs[k] = &cp
			} else {
				cur.EstReqs += e.EstReqs
				cur.EstReqsError += e.EstReqsError
				cur.Samples += e.Samples
				cur.EstLimited += e.EstLimited
				cur.EstExhausted += e.EstExhausted
				cur.EstRPS += e.EstRPS
				cur.EstLimitedRPS += e.EstLimitedRPS
				cur.EstExhaustedRPS += e.EstExhaustedRPS
			}
		}
		for _, e := range s.TopHotKeys {
			var k mergeHotKey
			if e.CellKey != "" {
				k = mergeHotKey{cellKey: e.CellKey}
			} else {
				k = mergeHotKey{
					accountID:  e.AccountID,
					envID:      e.EnvID,
					functionID: e.FunctionID,
					scope:      e.Scope,
					kind:       e.Kind,
					keyHash:    e.KeyHash,
				}
			}
			cur := hotKeys[k]
			if cur == nil {
				cp := e
				hotKeys[k] = &cp
			} else {
				cur.EstReqs += e.EstReqs
				cur.EstReqsError += e.EstReqsError
				cur.Samples += e.Samples
				cur.EstLimited += e.EstLimited
				cur.EstExhausted += e.EstExhausted
				cur.EstRPS += e.EstRPS
				cur.EstLimitedRPS += e.EstLimitedRPS
				cur.EstExhaustedRPS += e.EstExhaustedRPS
			}
		}
		// Deduplicate per snapshot across TopAccountsBySets and TopAccountsByLeases
		// so an account appearing in both lists on one shard is never double-counted.
		snapAccts := make(map[uuid.UUID]AccountSetsEntry, len(s.TopAccountsBySets)+len(s.TopAccountsByLeases))
		for _, e := range s.TopAccountsBySets {
			snapAccts[e.AccountID] = e
		}
		for _, e := range s.TopAccountsByLeases {
			snapAccts[e.AccountID] = e
		}
		for id, e := range snapAccts {
			cur := acctCounts[id]
			cur.sets += e.ActiveSets
			cur.leases += e.ActiveLeases
			acctCounts[id] = cur
		}

		snapFns := make(map[fnKey]FunctionSetsEntry, len(s.TopFunctionsBySets)+len(s.TopFunctionsByLeases))
		for _, e := range s.TopFunctionsBySets {
			k := fnKey{accountID: e.AccountID, envID: e.EnvID, functionID: e.FunctionID}
			snapFns[k] = e
		}
		for _, e := range s.TopFunctionsByLeases {
			k := fnKey{accountID: e.AccountID, envID: e.EnvID, functionID: e.FunctionID}
			snapFns[k] = e
		}
		for k, e := range snapFns {
			cur := fnCounts[k]
			cur.sets += e.ActiveSets
			cur.leases += e.ActiveLeases
			fnCounts[k] = cur
		}
	}

	if len(acctReqs) > 0 {
		out.TopAccountsByReqs = make([]AccountTrafficEntry, 0, len(acctReqs))
		for _, e := range acctReqs {
			out.TopAccountsByReqs = append(out.TopAccountsByReqs, *e)
		}
		sortAccountTraffic(out.TopAccountsByReqs)
		if len(out.TopAccountsByReqs) > topN {
			out.TopAccountsByReqs = out.TopAccountsByReqs[:topN]
		}
	}

	if len(fnReqs) > 0 {
		out.TopFunctionsByReqs = make([]FunctionTrafficEntry, 0, len(fnReqs))
		for _, e := range fnReqs {
			out.TopFunctionsByReqs = append(out.TopFunctionsByReqs, *e)
		}
		sortFunctionTraffic(out.TopFunctionsByReqs)
		if len(out.TopFunctionsByReqs) > topN {
			out.TopFunctionsByReqs = out.TopFunctionsByReqs[:topN]
		}
	}

	if len(hotKeys) > 0 {
		out.TopHotKeys = make([]HotKeyEntry, 0, len(hotKeys))
		for _, e := range hotKeys {
			out.TopHotKeys = append(out.TopHotKeys, *e)
		}
		sortHotKeys(out.TopHotKeys)
		if len(out.TopHotKeys) > topN {
			out.TopHotKeys = out.TopHotKeys[:topN]
		}
	}

	if len(acctCounts) > 0 {
		out.TopAccountsBySets = make([]AccountSetsEntry, 0, len(acctCounts))
		var byLeases []AccountSetsEntry
		for id, c := range acctCounts {
			e := AccountSetsEntry{
				AccountID:    id,
				ActiveSets:   c.sets,
				ActiveLeases: c.leases,
			}
			out.TopAccountsBySets = append(out.TopAccountsBySets, e)
			if c.leases > 0 {
				byLeases = append(byLeases, e)
			}
		}
		sortAccountSets(out.TopAccountsBySets)
		if len(out.TopAccountsBySets) > topN {
			out.TopAccountsBySets = out.TopAccountsBySets[:topN]
		}
		if len(byLeases) > 0 {
			sortAccountLeases(byLeases)
			if len(byLeases) > topN {
				byLeases = byLeases[:topN]
			}
			out.TopAccountsByLeases = byLeases
		}
	}

	if len(fnCounts) > 0 {
		out.TopFunctionsBySets = make([]FunctionSetsEntry, 0, len(fnCounts))
		var byLeases []FunctionSetsEntry
		for k, c := range fnCounts {
			e := FunctionSetsEntry{
				AccountID:    k.accountID,
				EnvID:        k.envID,
				FunctionID:   k.functionID,
				ActiveSets:   c.sets,
				ActiveLeases: c.leases,
			}
			out.TopFunctionsBySets = append(out.TopFunctionsBySets, e)
			if c.leases > 0 {
				byLeases = append(byLeases, e)
			}
		}
		sortFunctionSets(out.TopFunctionsBySets)
		if len(out.TopFunctionsBySets) > topN {
			out.TopFunctionsBySets = out.TopFunctionsBySets[:topN]
		}
		if len(byLeases) > 0 {
			sortFunctionLeases(byLeases)
			if len(byLeases) > topN {
				byLeases = byLeases[:topN]
			}
			out.TopFunctionsByLeases = byLeases
		}
	}

	return out
}

func compareTraffic(aReqs, aErr, aLimited, aSamples, bReqs, bErr, bLimited, bSamples int64) int {
	// Rank by guaranteed lower bound (reqs - err) first so a quiet key that
	// just evicted a busy slot cannot outrank genuinely heavy keys.
	aMin := aReqs - aErr
	bMin := bReqs - bErr
	if c := cmp.Compare(bMin, aMin); c != 0 {
		return c
	}
	if c := cmp.Compare(bReqs, aReqs); c != 0 {
		return c
	}
	if c := cmp.Compare(bLimited, aLimited); c != 0 {
		return c
	}
	return cmp.Compare(bSamples, aSamples)
}

func sortAccountTraffic(s []AccountTrafficEntry) {
	slices.SortFunc(s, func(a, b AccountTrafficEntry) int {
		if c := compareTraffic(a.EstReqs, a.EstReqsError, a.EstLimited, a.Samples, b.EstReqs, b.EstReqsError, b.EstLimited, b.Samples); c != 0 {
			return c
		}
		return compareUUID(a.AccountID, b.AccountID)
	})
}

func sortFunctionTraffic(s []FunctionTrafficEntry) {
	slices.SortFunc(s, func(a, b FunctionTrafficEntry) int {
		if c := compareTraffic(a.EstReqs, a.EstReqsError, a.EstLimited, a.Samples, b.EstReqs, b.EstReqsError, b.EstLimited, b.Samples); c != 0 {
			return c
		}
		if c := compareUUID(a.AccountID, b.AccountID); c != 0 {
			return c
		}
		if c := compareUUID(a.EnvID, b.EnvID); c != 0 {
			return c
		}
		return compareUUID(a.FunctionID, b.FunctionID)
	})
}

func sortHotKeys(s []HotKeyEntry) {
	slices.SortFunc(s, func(a, b HotKeyEntry) int {
		if c := compareTraffic(a.EstReqs, a.EstReqsError, a.EstLimited, a.Samples, b.EstReqs, b.EstReqsError, b.EstLimited, b.Samples); c != 0 {
			return c
		}
		if c := compareUUID(a.AccountID, b.AccountID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Scope, b.Scope); c != 0 {
			return c
		}
		if c := compareUUID(a.FunctionID, b.FunctionID); c != 0 {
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
}

func sortAccountSets(s []AccountSetsEntry) {
	slices.SortFunc(s, func(a, b AccountSetsEntry) int {
		if c := cmp.Compare(b.ActiveSets, a.ActiveSets); c != 0 {
			return c
		}
		if c := cmp.Compare(b.ActiveLeases, a.ActiveLeases); c != 0 {
			return c
		}
		return compareUUID(a.AccountID, b.AccountID)
	})
}

func sortAccountLeases(s []AccountSetsEntry) {
	slices.SortFunc(s, func(a, b AccountSetsEntry) int {
		if c := cmp.Compare(b.ActiveLeases, a.ActiveLeases); c != 0 {
			return c
		}
		if c := cmp.Compare(b.ActiveSets, a.ActiveSets); c != 0 {
			return c
		}
		return compareUUID(a.AccountID, b.AccountID)
	})
}

func sortFunctionSets(s []FunctionSetsEntry) {
	slices.SortFunc(s, func(a, b FunctionSetsEntry) int {
		if c := cmp.Compare(b.ActiveSets, a.ActiveSets); c != 0 {
			return c
		}
		if c := cmp.Compare(b.ActiveLeases, a.ActiveLeases); c != 0 {
			return c
		}
		if c := compareUUID(a.AccountID, b.AccountID); c != 0 {
			return c
		}
		if c := compareUUID(a.EnvID, b.EnvID); c != 0 {
			return c
		}
		return compareUUID(a.FunctionID, b.FunctionID)
	})
}

func sortFunctionLeases(s []FunctionSetsEntry) {
	slices.SortFunc(s, func(a, b FunctionSetsEntry) int {
		if c := cmp.Compare(b.ActiveLeases, a.ActiveLeases); c != 0 {
			return c
		}
		if c := cmp.Compare(b.ActiveSets, a.ActiveSets); c != 0 {
			return c
		}
		if c := compareUUID(a.AccountID, b.AccountID); c != 0 {
			return c
		}
		if c := compareUUID(a.EnvID, b.EnvID); c != 0 {
			return c
		}
		return compareUUID(a.FunctionID, b.FunctionID)
	})
}
