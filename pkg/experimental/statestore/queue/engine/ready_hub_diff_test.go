package engine

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// readyHubOracle is a simple brute-force reference model of ReadyHub's
// scheduling, priority, deferral, and cap-eviction semantics. It stores all
// entries in plain maps and computes every query by scanning, providing an
// implementation-independent specification to test ReadyHub against across
// data-structure refactors.
type readyHubOracle struct {
	scopeCap           int
	maxEntries         int
	maxEntriesPerScope int
	resolvePriority    func(queue.PointerKey) uint16

	entries map[queue.PointerKey]*oracleEntry
	rotFIFO []queue.PointerKey // mirrors ReadyHub's intrusive rotation queue
}

type oracleEntry struct {
	ptr               queue.PointerKey
	routeHash         uint64
	minAtMS           int64
	count             int64
	priority          uint16
	awaitingConfirm   bool
	deferred          bool
	confirmDeadlineMS int64
	inRot             bool
}

func newReadyHubOracle(scopeCap, maxEntries, maxPerScope int, resolve func(queue.PointerKey) uint16) *readyHubOracle {
	return &readyHubOracle{
		scopeCap:           scopeCap,
		maxEntries:         maxEntries,
		maxEntriesPerScope: maxPerScope,
		resolvePriority:    resolve,
		entries:            make(map[queue.PointerKey]*oracleEntry),
	}
}

func (o *readyHubOracle) rotCap() int {
	if o.maxEntries <= 0 {
		return 32
	}
	if o.maxEntries == 1 {
		return 1
	}
	return max(1, min(o.maxEntries/4, 32))
}

func (o *readyHubOracle) entryWeight(e *oracleEntry) uint16 {
	if o.resolvePriority != nil {
		if p := o.resolvePriority(e.ptr); p > 0 {
			return p
		}
	}
	if e.priority > 0 {
		return e.priority
	}
	return queue.DefaultScopePriority
}

func (o *readyHubOracle) removeFromRot(ptr queue.PointerKey) {
	if e, ok := o.entries[ptr]; ok {
		e.inRot = false
	}
	for i, p := range o.rotFIFO {
		if p == ptr {
			o.rotFIFO = append(o.rotFIFO[:i], o.rotFIFO[i+1:]...)
			return
		}
	}
}

func (o *readyHubOracle) deleteEntry(ptr queue.PointerKey) {
	o.removeFromRot(ptr)
	delete(o.entries, ptr)
}

func oracleEntryLessMin(a, b *oracleEntry) bool {
	if a.minAtMS != b.minAtMS {
		return a.minAtMS < b.minAtMS
	}
	return a.routeHash < b.routeHash
}

func oracleDeferredLessMin(a, b *oracleEntry) bool {
	if a.confirmDeadlineMS != b.confirmDeadlineMS {
		return a.confirmDeadlineMS < b.confirmDeadlineMS
	}
	if a.routeHash != b.routeHash {
		return a.routeHash < b.routeHash
	}
	if a.ptr.BucketID != b.ptr.BucketID {
		return a.ptr.BucketID < b.ptr.BucketID
	}
	return a.ptr.KeyHash < b.ptr.KeyHash
}

func (o *readyHubOracle) scopeCount(l4 [16]byte) int {
	n := 0
	for _, e := range o.entries {
		if e.ptr.Scope.L4 == l4 {
			n++
		}
	}
	return n
}

func (o *readyHubOracle) maxDeferred(scopeOnly bool, l4 [16]byte) *oracleEntry {
	var best *oracleEntry
	for _, e := range o.entries {
		if !e.deferred {
			continue
		}
		if scopeOnly && e.ptr.Scope.L4 != l4 {
			continue
		}
		if best == nil || oracleDeferredLessMin(best, e) {
			best = e
		}
	}
	return best
}

func (o *readyHubOracle) sortedSelectableDesc(scopeOnly bool, l4 [16]byte) []*oracleEntry {
	var list []*oracleEntry
	for _, e := range o.entries {
		if e.deferred {
			continue
		}
		if scopeOnly && e.ptr.Scope.L4 != l4 {
			continue
		}
		list = append(list, e)
	}
	slices.SortFunc(list, func(a, b *oracleEntry) int {
		if a.minAtMS != b.minAtMS {
			if a.minAtMS > b.minAtMS {
				return -1
			}
			return 1
		}
		if a.routeHash > b.routeHash {
			return -1
		}
		if a.routeHash < b.routeHash {
			return 1
		}
		return 0
	})
	return list
}

func (o *readyHubOracle) pickSelectableVictim(l4 [16]byte, incomingMinAtMS int64, rotateAdmit bool, cutoffMS int64, scopeOnly bool) *oracleEntry {
	desc := o.sortedSelectableDesc(scopeOnly, l4)
	if len(desc) == 0 {
		return nil
	}
	if scopeOnly {
		var nonRot, rotV *oracleEntry
		rotDue := rotateAdmit && incomingMinAtMS <= cutoffMS
		for _, top := range desc {
			if !rotDue && top.minAtMS <= incomingMinAtMS {
				break
			}
			if !top.inRot {
				nonRot = top
				break
			}
			if rotV == nil && top.minAtMS > incomingMinAtMS {
				rotV = top
			}
		}
		if nonRot != nil {
			return nonRot
		}
		return rotV
	}

	if !rotateAdmit || incomingMinAtMS > cutoffMS {
		for _, cur := range desc {
			if cur.minAtMS <= incomingMinAtMS {
				return nil
			}
			if !cur.inRot {
				return cur
			}
		}
		return nil
	}

	maxInspect := min(len(o.rotFIFO)+4, 40)
	if maxInspect > len(desc) {
		maxInspect = len(desc)
	}
	var bestMultiOther, bestOther, bestAny *oracleEntry
	for _, cur := range desc[:maxInspect] {
		if cur.inRot {
			continue
		}
		if bestAny == nil {
			bestAny = cur
		}
		if cur.ptr.Scope.L4 != l4 {
			if bestOther == nil {
				bestOther = cur
			}
			// Count selectable entries in cur's L4
			cnt := 0
			for _, x := range o.entries {
				if !x.deferred && x.ptr.Scope.L4 == cur.ptr.Scope.L4 {
					cnt++
				}
			}
			if cnt > 1 {
				bestMultiOther = cur
				break
			}
		}
	}
	if bestMultiOther != nil {
		return bestMultiOther
	}
	if bestOther != nil {
		return bestOther
	}
	return bestAny
}

func (o *readyHubOracle) onReadyEvent(ev queue.ReadyEvent) {
	switch ev.Kind {
	case queue.ReadyEventReady:
		prio := ev.Priority
		if prio == 0 {
			prio = queue.DefaultScopePriority
		}
		if e, ok := o.entries[ev.Pointer]; ok {
			e.minAtMS = ev.MinAtMS
			e.count = ev.Count
			e.priority = prio
			if ev.AwaitingConfirm {
				o.removeFromRot(e.ptr)
				e.awaitingConfirm = true
				e.deferred = true
				e.confirmDeadlineMS = ev.ProvisionalLeaseUntilMS
				return
			}
			e.awaitingConfirm = false
			e.deferred = false
			e.confirmDeadlineMS = 0
			return
		}
		l4 := ev.Pointer.Scope.L4
		atScopeCap := o.maxEntriesPerScope > 0 && o.scopeCount(l4) >= o.maxEntriesPerScope
		atGlobalCap := o.maxEntries > 0 && len(o.entries) >= o.maxEntries

		if ev.AwaitingConfirm {
			if atScopeCap {
				v := o.maxDeferred(true, l4)
				if v != nil && v.confirmDeadlineMS > ev.ProvisionalLeaseUntilMS {
					o.deleteEntry(v.ptr)
				} else {
					return
				}
			} else if atGlobalCap {
				v := o.maxDeferred(false, l4)
				if v != nil && v.confirmDeadlineMS > ev.ProvisionalLeaseUntilMS {
					o.deleteEntry(v.ptr)
				} else {
					return
				}
			}
			o.entries[ev.Pointer] = &oracleEntry{
				ptr:               ev.Pointer,
				routeHash:         ev.Pointer.RouteHash(),
				minAtMS:           ev.MinAtMS,
				count:             ev.Count,
				priority:          prio,
				awaitingConfirm:   true,
				deferred:          true,
				confirmDeadlineMS: ev.ProvisionalLeaseUntilMS,
			}
			return
		}

		if atScopeCap {
			if v := o.maxDeferred(true, l4); v != nil {
				o.deleteEntry(v.ptr)
			} else if v := o.pickSelectableVictim(l4, ev.MinAtMS, false, 0, true); v != nil {
				o.deleteEntry(v.ptr)
			} else {
				return
			}
		} else if atGlobalCap {
			if v := o.maxDeferred(false, l4); v != nil {
				o.deleteEntry(v.ptr)
			} else if v := o.pickSelectableVictim(l4, ev.MinAtMS, false, 0, false); v != nil {
				o.deleteEntry(v.ptr)
			} else {
				return
			}
		}
		o.entries[ev.Pointer] = &oracleEntry{
			ptr:       ev.Pointer,
			routeHash: ev.Pointer.RouteHash(),
			minAtMS:   ev.MinAtMS,
			count:     ev.Count,
			priority:  prio,
		}

	case queue.ReadyEventEmpty, queue.ReadyEventParked:
		o.deleteEntry(ev.Pointer)
	}
}

func (o *readyHubOracle) deferTransient(ptr queue.PointerKey, deadlineMS int64) {
	e, ok := o.entries[ptr]
	if !ok {
		return
	}
	if e.deferred && e.awaitingConfirm {
		if deadlineMS > e.confirmDeadlineMS {
			e.confirmDeadlineMS = deadlineMS
		}
		return
	}
	o.removeFromRot(ptr)
	e.deferred = true
	e.confirmDeadlineMS = deadlineMS
}

func (o *readyHubOracle) releaseExpiredDeferrals(nowMS int64) int64 {
	var earliest int64
	for _, e := range o.entries {
		if !e.deferred {
			continue
		}
		if e.confirmDeadlineMS <= nowMS {
			e.deferred = false
			e.awaitingConfirm = false
			e.confirmDeadlineMS = 0
		} else if earliest == 0 || e.confirmDeadlineMS < earliest {
			earliest = e.confirmDeadlineMS
		}
	}
	return earliest
}

func (o *readyHubOracle) setLimits(maxEntries, maxPerScope int) {
	o.maxEntries = maxEntries
	o.maxEntriesPerScope = maxPerScope
	if maxPerScope > 0 {
		l4s := make(map[[16]byte]struct{})
		for _, e := range o.entries {
			l4s[e.ptr.Scope.L4] = struct{}{}
		}
		for l4 := range l4s {
			for o.scopeCount(l4) > maxPerScope {
				if v := o.maxDeferred(true, l4); v != nil {
					o.deleteEntry(v.ptr)
				} else if desc := o.sortedSelectableDesc(true, l4); len(desc) > 0 {
					o.deleteEntry(desc[0].ptr)
				} else {
					break
				}
			}
		}
	}
	if maxEntries > 0 {
		for len(o.entries) > maxEntries {
			if v := o.maxDeferred(false, [16]byte{}); v != nil {
				o.deleteEntry(v.ptr)
			} else if desc := o.sortedSelectableDesc(false, [16]byte{}); len(desc) > 0 {
				o.deleteEntry(desc[0].ptr)
			} else {
				break
			}
		}
	}
	for rc := o.rotCap(); len(o.rotFIFO) > rc; {
		tail := o.rotFIFO[len(o.rotFIFO)-1]
		o.removeFromRot(tail)
	}
}

type oracleDueSnapshot struct {
	dueGroups    map[[16]byte]uint64
	dueEntries   map[[16]byte]map[queue.PointerKey]uint16
	earliestPtr  queue.PointerKey
	earliestPrio uint16
	hasEarliest  bool
	nextWakeMS   int64
}

func (o *readyHubOracle) computeDueSnapshot(nowMS, lookaheadMS int64, earliestDeferralMS int64) oracleDueSnapshot {
	cutoffMS := nowMS + lookaheadMS
	byL4 := make(map[[16]byte][]*oracleEntry)
	for _, e := range o.entries {
		if !e.deferred {
			byL4[e.ptr.Scope.L4] = append(byL4[e.ptr.Scope.L4], e)
		}
	}
	snap := oracleDueSnapshot{
		dueGroups:  make(map[[16]byte]uint64),
		dueEntries: make(map[[16]byte]map[queue.PointerKey]uint16),
	}
	var bestGroupMin int64
	var bestGroupL4 [16]byte
	var bestGroupEarliest *oracleEntry
	var globalMinAt int64
	hasGlobalMin := false

	for l4, list := range byL4 {
		earliest := list[0]
		for _, e := range list[1:] {
			if oracleEntryLessMin(e, earliest) {
				earliest = e
			}
		}
		if !hasGlobalMin || earliest.minAtMS < globalMinAt {
			globalMinAt = earliest.minAtMS
			hasGlobalMin = true
		}
		if earliest.minAtMS <= cutoffMS {
			w := uint64(o.entryWeight(earliest)) * uint64(min(len(list), o.scopeCap))
			snap.dueGroups[l4] = w
			dm := make(map[queue.PointerKey]uint16)
			for _, e := range list {
				if e.minAtMS <= cutoffMS {
					dm[e.ptr] = o.entryWeight(e)
				}
			}
			snap.dueEntries[l4] = dm

			if !snap.hasEarliest ||
				earliest.minAtMS < bestGroupMin ||
				(earliest.minAtMS == bestGroupMin && bytes.Compare(l4[:], bestGroupL4[:]) < 0) {
				snap.hasEarliest = true
				bestGroupMin = earliest.minAtMS
				bestGroupL4 = l4
				bestGroupEarliest = earliest
			}
		}
	}
	if snap.hasEarliest {
		snap.earliestPtr = bestGroupEarliest.ptr
		snap.earliestPrio = o.entryWeight(bestGroupEarliest)
	} else {
		var nextWake int64
		if hasGlobalMin {
			nextWake = globalMinAt - lookaheadMS
			if nextWake <= 0 {
				nextWake = 1
			}
		}
		if earliestDeferralMS > 0 && (nextWake == 0 || earliestDeferralMS < nextWake) {
			nextWake = earliestDeferralMS
		}
		snap.nextWakeMS = nextWake
	}
	return snap
}

// hubInspectDueSnapshot extracts the exact due-group weights and per-L4 due-entry
// weights currently indexed in ReadyHub at cutoffMS.
func hubInspectDueSnapshot(h *ReadyHub, cutoffMS int64) (map[[16]byte]uint64, map[[16]byte]map[queue.PointerKey]uint16) {
	h.mu.Lock()
	defer h.mu.Unlock()

	dueGroups := make(map[[16]byte]uint64)
	dueEntries := make(map[[16]byte]map[queue.PointerKey]uint16)
	h.groupTree.forEachDue(cutoffMS, func(g *l4ReadyGroup, w uint64) bool {
		dueGroups[g.l4] = w
		em := make(map[queue.PointerKey]uint16)
		if g.solo != nil {
			if g.solo.minAtMS <= cutoffMS {
				em[g.solo.ptr] = h.entryWeightLocked(g.solo)
			}
		} else if g.ptrs != nil {
			g.ptrs.forEachDue(cutoffMS, func(e *readyEntry, pw uint64) bool {
				em[e.ptr] = uint16(pw)
				return true
			})
		}
		dueEntries[g.l4] = em
		return true
	})
	return dueGroups, dueEntries
}

func makeDiffPtr(l1ID, l4ID uint32, bucketID uint64) queue.PointerKey {
	var l1, l2, l4 [16]byte
	binary.BigEndian.PutUint32(l1[12:], l1ID)
	l2[0] = 2
	if l4ID != 0 {
		binary.BigEndian.PutUint32(l4[12:], l4ID)
	}
	return queue.PointerKey{
		Scope:    queue.ScopePath{L1: l1, L2: l2, L4: l4},
		BucketID: bucketID,
	}
}

func TestReadyHub_DifferentialOracleRandomized(t *testing.T) {
	configs := []struct {
		name        string
		maxEntries  int
		maxPerScope int
		scopeCap    int
		steps       int
	}{
		{name: "unbounded_mixed_ancestors", maxEntries: 0, maxPerScope: 0, scopeCap: 4, steps: 2500},
		{name: "bounded_caps_and_eviction", maxEntries: 40, maxPerScope: 6, scopeCap: 4, steps: 2500},
	}

	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			baseTime := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
			clk := sim.NewSimClock(baseTime)
			nowMS := clk.NowMS()

			sc := newScopeControl()
			hub := NewReadyHubWithOptions(ReadyHubOptions{
				Clock:              clk,
				ScopeCap:           cfg.scopeCap,
				MaxEntries:         cfg.maxEntries,
				MaxEntriesPerScope: cfg.maxPerScope,
			})
			defer hub.Close()
			hub.SetPriorityResolver(sc.ResolvePriority)

			oracle := newReadyHubOracle(cfg.scopeCap, cfg.maxEntries, cfg.maxPerScope, sc.ResolvePriority)
			rng := rand.New(rand.NewPCG(0xD1FF0001, uint64(cfg.maxEntries+17)))

			// Build a pool of pointers including L4 == 0 (mixed L1 ancestors) and multi-L5 scopes.
			var pool []queue.PointerKey
			for l4 := uint32(0); l4 < 16; l4++ {
				for b := uint64(1); b <= 8; b++ {
					l1 := uint32(1 + (l4 % 3))
					if l4 == 0 {
						l1 = uint32(1 + (b % 3))
					}
					pool = append(pool, makeDiffPtr(l1, l4, b))
				}
			}

			prioVer := uint64(1)
			for step := range cfg.steps {
				op := rng.IntN(100)
				ptr := pool[rng.IntN(len(pool))]

				switch {
				case op < 36:
					// Ready upsert (selectable or awaitingConfirm), including same-ms ties.
					minAt := nowMS + int64((rng.IntN(21)-10)*20)
					prio := uint16(50 + rng.IntN(5)*50)
					awaiting := rng.IntN(10) == 0
					var confDL int64
					if awaiting {
						confDL = nowMS + int64(rng.IntN(200)+10)
					}
					ev := queue.ReadyEvent{
						Kind:                    queue.ReadyEventReady,
						Pointer:                 ptr,
						MinAtMS:                 minAt,
						Count:                   int64(rng.IntN(5) + 1),
						Priority:                prio,
						AwaitingConfirm:         awaiting,
						ProvisionalLeaseUntilMS: confDL,
					}
					hub.OnReadyEvent(ev)
					oracle.onReadyEvent(ev)

				case op < 54:
					ev := queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: ptr}
					hub.OnReadyEvent(ev)
					oracle.onReadyEvent(ev)

				case op < 62:
					dl := nowMS + int64(rng.IntN(180)+1)
					hub.DeferTransient(ptr, dl)
					oracle.deferTransient(ptr, dl)

				case op < 69:
					relNow := nowMS + int64(rng.IntN(220)-40)
					hub.ReleaseExpiredDeferrals(relNow)
					oracle.releaseExpiredDeferrals(relNow)

				case op < 78:
					// Live priority mutation at L1, L4, or Pointer level.
					prioVer++
					newPrio := uint16(50 + rng.IntN(10)*50)
					if rng.IntN(5) == 0 {
						newPrio = 0 // clear override
					}
					switch rng.IntN(3) {
					case 0:
						sc.ApplySetPriority(queue.ScopeLevelL1, ptr.Scope.L1, queue.PointerKey{}, newPrio, prioVer, true)
						hub.OnScopePriorityChanged(queue.ScopeLevelL1, ptr.Scope.L1, queue.PointerKey{})
					case 1:
						sc.ApplySetPriority(queue.ScopeLevelL4, ptr.Scope.L4, queue.PointerKey{}, newPrio, prioVer, true)
						hub.OnScopePriorityChanged(queue.ScopeLevelL4, ptr.Scope.L4, queue.PointerKey{})
					default:
						sc.ApplySetPriority(queue.ScopeLevelPointer, [16]byte{}, ptr, newPrio, prioVer, true)
						hub.OnScopePriorityChanged(queue.ScopeLevelPointer, [16]byte{}, ptr)
					}

				case op < 82 && cfg.maxEntries > 0:
					// Dynamically tighten / relax caps.
					newG := 15 + rng.IntN(40)
					newS := 3 + rng.IntN(6)
					hub.SetLimits(newG, newS)
					oracle.setLimits(newG, newS)

				default:
					// SelectNext with varying nowMS and lookaheadMS (advancing AND retreating!).
					callNow := nowMS + int64(rng.IntN(300)-150)
					lookahead := int64(rng.IntN(120))
					earliestDef := oracle.releaseExpiredDeferrals(callNow)
					want := oracle.computeDueSnapshot(callNow, lookahead, earliestDef)

					seqBefore := hub.SelectSeq()
					gotPtr, gotPrio, gotWake, _, gotOK := hub.SelectNext(callNow, lookahead)

					if gotOK != want.hasEarliest {
						t.Fatalf("step %d: SelectNext ok=%v, want %v (callNow=%d lookahead=%d)",
							step, gotOK, want.hasEarliest, callNow, lookahead)
					}
					if !gotOK {
						if gotWake != want.nextWakeMS {
							t.Fatalf("step %d: nextWakeMS=%d, want %d", step, gotWake, want.nextWakeMS)
						}
					} else {
						// Verify chosen pointer is genuinely due and has exact resolved weight.
						oe, exists := oracle.entries[gotPtr]
						if !exists || oe.deferred {
							t.Fatalf("step %d: SelectNext returned non-selectable pointer %+v", step, gotPtr)
						}
						if oe.minAtMS > callNow+lookahead {
							t.Fatalf("step %d: SelectNext returned future pointer minAt=%d > cutoff=%d",
								step, oe.minAtMS, callNow+lookahead)
						}
						if gotPrio != oracle.entryWeight(oe) {
							t.Fatalf("step %d: SelectNext prio=%d, want %d", step, gotPrio, oracle.entryWeight(oe))
						}
						// On earliest-due lane, exact pointer must match!
						if seqBefore%queue.EarliestDuePickInterval == 0 {
							if gotPtr != want.earliestPtr {
								t.Fatalf("step %d (earliest lane): got %+v (minAt=%d), want %+v (minAt=%d)",
									step, gotPtr, oe.minAtMS, want.earliestPtr, oracle.entries[want.earliestPtr].minAtMS)
							}
						}
					}
				}

				// Compare exact resident set (proves eviction victims match!) and due sets/weights periodically.
				if step%10 == 0 || step == cfg.steps-1 {
					// 1. Exact resident pointer set & selectable/deferred state.
					hub.mu.Lock()
					if len(hub.ready) != len(oracle.entries) {
						gotLen := len(hub.ready)
						hub.mu.Unlock()
						t.Fatalf("step %d: len(hub.ready)=%d, oracle=%d", step, gotLen, len(oracle.entries))
					}
					for p, oe := range oracle.entries {
						he, ok := hub.ready[p]
						if !ok {
							hub.mu.Unlock()
							t.Fatalf("step %d: oracle pointer %+v missing from hub.ready (eviction mismatch)", step, p)
						}
						if he.minAtMS != oe.minAtMS {
							gotMin := he.minAtMS
							hub.mu.Unlock()
							t.Fatalf("step %d: ptr %+v minAtMS=%d, oracle=%d", step, p, gotMin, oe.minAtMS)
						}
						_, isDef := hub.deferred[p]
						if isDef != oe.deferred {
							hub.mu.Unlock()
							t.Fatalf("step %d: ptr %+v deferred=%v, oracle=%v", step, p, isDef, oe.deferred)
						}
					}
					hub.mu.Unlock()

					// 2. Compare HasDueWork + exact due groups & weights + due entries & weights at multiple cutoffs!
					for _, delta := range []int64{-80, 0, 80} {
						probeNow := nowMS + delta
						probeLA := int64(rng.IntN(60))
						probeCut := probeNow + probeLA

						wantSnap := oracle.computeDueSnapshot(probeNow, probeLA, 0)
						gotHasDue := hub.HasDueWork(probeNow, probeLA)
						if gotHasDue != wantSnap.hasEarliest {
							t.Fatalf("step %d: HasDueWork(%d,%d)=%v, want %v", step, probeNow, probeLA, gotHasDue, wantSnap.hasEarliest)
						}

						gotGroups, gotEntries := hubInspectDueSnapshot(hub, probeCut)
						if len(gotGroups) != len(wantSnap.dueGroups) {
							t.Fatalf("step %d: dueGroups len=%d, want %d at cutoff=%d", step, len(gotGroups), len(wantSnap.dueGroups), probeCut)
						}
						for l4, wantW := range wantSnap.dueGroups {
							gotW, ok := gotGroups[l4]
							if !ok || gotW != wantW {
								t.Fatalf("step %d: dueGroup %x weight=%d (ok=%v), want %d", step, l4, gotW, ok, wantW)
							}
							wantEM := wantSnap.dueEntries[l4]
							gotEM := gotEntries[l4]
							if len(gotEM) != len(wantEM) {
								t.Fatalf("step %d: dueEntries[%x] len=%d, want %d", step, l4, len(gotEM), len(wantEM))
							}
							for p, wantPW := range wantEM {
								if gotPW, ok := gotEM[p]; !ok || gotPW != wantPW {
									t.Fatalf("step %d: dueEntry %+v weight=%d (ok=%v), want %d", step, p, gotPW, ok, wantPW)
								}
							}
						}
					}

					if err := hub.VerifyInvariants(); err != nil {
						t.Fatalf("step %d: VerifyInvariants: %v", step, err)
					}
				}
			}
		})
	}
}

func TestReadyHub_DifferentialStatisticalWeightedDistribution(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	sc := newScopeControl()
	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()
	hub.SetPriorityResolver(sc.ResolvePriority)
	oracle := newReadyHubOracle(4, 0, 0, sc.ResolvePriority)

	// Construct 6 L4 scopes with varied due/future mixes, bucket counts across scopeCap=4,
	// and heterogeneous L4 + per-pointer priorities:
	// - Scope 1: 1 due pointer (prio 100) -> outer weight = 100 * 1 = 100
	// - Scope 2: 2 due + 3 future pointers (earliest prio 100; total len=5 -> capped at 4) -> outer weight = 400
	// - Scope 3: 4 due pointers (L4 prio 300; ptr[0] override 900, others 300; earliest is ptr[1]@300) -> outer weight = 300 * 4 = 1200
	// - Scope 4: 3 due pointers (L4 prio 200) -> outer weight = 200 * 3 = 600
	// - Scope 5: 2 future pointers only -> not due (weight 0)
	// - Scope 6: 1 due pointer (L4 prio 500) -> outer weight = 500 * 1 = 500
	// Total due outer weight = 100 + 400 + 1200 + 600 + 500 = 2800.
	add := func(l4 uint32, b uint64, offsetMS int64) queue.PointerKey {
		p := makeDiffPtr(1, l4, b)
		ev := queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: p, MinAtMS: nowMS + offsetMS, Count: 1, Priority: 100}
		hub.OnReadyEvent(ev)
		oracle.onReadyEvent(ev)
		return p
	}

	p1_1 := add(1, 1, -50)

	p2_1 := add(2, 1, -40)
	p2_2 := add(2, 2, 0)
	add(2, 3, +500)
	add(2, 4, +600)
	add(2, 5, +700)

	p3_0 := add(3, 1, -10) // overridden to 900
	p3_1 := add(3, 2, -60) // earliest in scope 3 (inherits L4=300)
	p3_2 := add(3, 3, -20)
	p3_3 := add(3, 4, 0)

	add(4, 1, -30)
	add(4, 2, -25)
	add(4, 3, -15)

	add(5, 1, +200)
	add(5, 2, +300)

	add(6, 1, -100) // global earliest

	sc.ApplySetPriority(queue.ScopeLevelL4, p3_1.Scope.L4, queue.PointerKey{}, 300, 1, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelL4, p3_1.Scope.L4, queue.PointerKey{})
	sc.ApplySetPriority(queue.ScopeLevelPointer, [16]byte{}, p3_0, 900, 2, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelPointer, [16]byte{}, p3_0)
	sc.ApplySetPriority(queue.ScopeLevelL4, makeDiffPtr(1, 4, 1).Scope.L4, queue.PointerKey{}, 200, 3, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelL4, makeDiffPtr(1, 4, 1).Scope.L4, queue.PointerKey{})
	sc.ApplySetPriority(queue.ScopeLevelL4, makeDiffPtr(1, 6, 1).Scope.L4, queue.PointerKey{}, 500, 4, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelL4, makeDiffPtr(1, 6, 1).Scope.L4, queue.PointerKey{})

	// Exercise a lookahead jump up then back down before sampling to verify zero stale state.
	hub.SelectNext(nowMS, 1000)
	hub.SelectNext(nowMS, 0)

	want := oracle.computeDueSnapshot(nowMS, 0, 0)
	var totalOuterW uint64
	for _, w := range want.dueGroups {
		totalOuterW += w
	}

	const totalCalls = 80_000
	groupHits := make(map[[16]byte]int)
	ptrHits := make(map[queue.PointerKey]int)
	weightedCalls := 0
	for range totalCalls {
		seq := hub.SelectSeq()
		ptr, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok {
			t.Fatal("SelectNext returned ok=false")
		}
		if seq%queue.EarliestDuePickInterval == 0 {
			if ptr != want.earliestPtr {
				t.Fatalf("earliest lane got %+v, want %+v", ptr, want.earliestPtr)
			}
			continue
		}
		weightedCalls++
		groupHits[ptr.Scope.L4]++
		ptrHits[ptr]++
	}

	// Verify every L4 scope's empirical share matches exact oracle weight / totalOuterW.
	for l4, w := range want.dueGroups {
		expected := float64(w) / float64(totalOuterW)
		got := float64(groupHits[l4]) / float64(weightedCalls)
		if math.Abs(got-expected) > 0.01 {
			t.Fatalf("scope %x share = %.4f, want %.4f (±0.01)", l4, got, expected)
		}
	}
	// Scope 5 (future only) must never be selected.
	if groupHits[makeDiffPtr(1, 5, 1).Scope.L4] != 0 {
		t.Fatalf("future-only scope 5 received %d picks", groupHits[makeDiffPtr(1, 5, 1).Scope.L4])
	}

	// Verify intra-L4 weighted share inside Scope 3 (p3_0=900 vs p3_1,p3_2,p3_3=300 each -> 900/1800 = 50% of scope 3!).
	scope3Total := groupHits[p3_0.Scope.L4]
	gotP3_0 := float64(ptrHits[p3_0]) / float64(scope3Total)
	if math.Abs(gotP3_0-0.50) > 0.015 {
		t.Fatalf("scope 3 p3_0 intra-L4 share = %.4f, want 0.50 (±0.015)", gotP3_0)
	}
	// Verify intra-L4 share inside Scope 2 (only p2_1 & p2_2 are due -> 50/50, future buckets 0).
	scope2Total := groupHits[p2_1.Scope.L4]
	gotP2_1 := float64(ptrHits[p2_1]) / float64(scope2Total)
	gotP2_2 := float64(ptrHits[p2_2]) / float64(scope2Total)
	if math.Abs(gotP2_1-0.50) > 0.02 || math.Abs(gotP2_2-0.50) > 0.02 {
		t.Fatalf("scope 2 due split = %.4f / %.4f, want 0.50 / 0.50", gotP2_1, gotP2_2)
	}
	if ptrHits[p1_1] == 0 || ptrHits[p3_2] == 0 || ptrHits[p3_3] == 0 {
		t.Fatalf("unexpected zero picks on due pointers")
	}
}
