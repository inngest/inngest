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
// scheduling, priority, deferral, rotation, pause, and cap-eviction semantics.
// It stores all entries in plain maps and computes every query by scanning,
// providing an implementation-independent specification to test ReadyHub
// against across data-structure refactors.
type readyHubOracle struct {
	scopeCap                 int
	l1Cap                    int
	l2Cap                    int
	l3Cap                    int
	maxEntries               int
	maxEntriesPerScope       int
	rotationDispatchInterval uint64
	resolvePriority          func(queue.PointerKey) uint16
	resolveScopePriority     func(level uint8, scope queue.ScopePath) uint16

	entries               map[queue.PointerKey]*oracleEntry
	pausedScopes          map[readyHubScopeKey]uint64
	rotFIFO               []queue.PointerKey
	selectSeq             uint64
	dispatchesSinceRotate uint64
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
		scopeCap:                 scopeCap,
		l1Cap:                    queue.DefaultReadySelectorL1Cap,
		l2Cap:                    queue.DefaultReadySelectorL2Cap,
		l3Cap:                    queue.DefaultReadySelectorL3Cap,
		maxEntries:               maxEntries,
		maxEntriesPerScope:       maxPerScope,
		rotationDispatchInterval: DefaultReadyHubRotationDispatchInterval,
		resolvePriority:          resolve,
		entries:                  make(map[queue.PointerKey]*oracleEntry),
		pausedScopes:             make(map[readyHubScopeKey]uint64),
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

func (o *readyHubOracle) isPointerPaused(ptr queue.PointerKey) bool {
	if len(o.pausedScopes) == 0 || queue.IsFinalizePointer(ptr) {
		return false
	}
	if _, ok := o.pausedScopes[readyHubScopeKey{level: queue.ScopeLevelL4, id: ptr.Scope.L4}]; ok {
		return true
	}
	if _, ok := o.pausedScopes[readyHubScopeKey{level: queue.ScopeLevelL3, id: ptr.Scope.L3}]; ok {
		return true
	}
	if _, ok := o.pausedScopes[readyHubScopeKey{level: queue.ScopeLevelL2, id: ptr.Scope.L2}]; ok {
		return true
	}
	if _, ok := o.pausedScopes[readyHubScopeKey{level: queue.ScopeLevelL1, id: ptr.Scope.L1}]; ok {
		return true
	}
	return false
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

func (o *readyHubOracle) scopeWeight(level uint8, scope queue.ScopePath, fallback *oracleEntry) uint16 {
	if o.resolveScopePriority != nil {
		if p := o.resolveScopePriority(level, scope); p > 0 {
			return p
		}
		return 1
	}
	if o.resolvePriority != nil {
		var masked queue.ScopePath
		switch level {
		case queue.ScopeLevelL1:
			masked = queue.ScopePath{L1: scope.L1}
		case queue.ScopeLevelL2:
			masked = queue.ScopePath{L2: scope.L2}
		case queue.ScopeLevelL3:
			masked = queue.ScopePath{L3: scope.L3}
		case queue.ScopeLevelL4:
			masked = queue.ScopePath{L4: scope.L4}
		default:
			return queue.DefaultScopePriority
		}
		if p := o.resolvePriority(queue.PointerKey{
			Scope:     masked,
			BucketVer: math.MaxUint32,
			BucketID:  math.MaxUint64,
			KeyHash:   math.MaxUint64,
		}); p > 0 {
			return p
		}
		return 1
	}
	return o.entryWeight(fallback)
}

func (o *readyHubOracle) enqueueRot(ptr queue.PointerKey) {
	e, ok := o.entries[ptr]
	if !ok || e.deferred || e.inRot {
		return
	}
	e.inRot = true
	o.rotFIFO = append(o.rotFIFO, ptr)
}

func (o *readyHubOracle) insertRotAt(idx int, ptr queue.PointerKey) {
	e, ok := o.entries[ptr]
	if !ok || e.deferred || e.inRot {
		return
	}
	e.inRot = true
	if idx < 0 {
		idx = 0
	}
	if idx > len(o.rotFIFO) {
		idx = len(o.rotFIFO)
	}
	o.rotFIFO = append(o.rotFIFO, queue.PointerKey{})
	copy(o.rotFIFO[idx+1:], o.rotFIFO[idx:])
	o.rotFIFO[idx] = ptr
}

func (o *readyHubOracle) rotIndexOf(ptr queue.PointerKey) int {
	for i, p := range o.rotFIFO {
		if p == ptr {
			return i
		}
	}
	return -1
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

func (o *readyHubOracle) admitNew(ev queue.ReadyEvent, prio uint16, rotateAdmit bool, cutoffMS int64) (*oracleEntry, bool) {
	l4 := ev.Pointer.Scope.L4
	atScopeCap := o.maxEntriesPerScope > 0 && o.scopeCount(l4) >= o.maxEntriesPerScope
	atGlobalCap := o.maxEntries > 0 && len(o.entries) >= o.maxEntries

	if ev.AwaitingConfirm {
		if atScopeCap {
			v := o.maxDeferred(true, l4)
			if v != nil && v.confirmDeadlineMS > ev.ProvisionalLeaseUntilMS {
				o.deleteEntry(v.ptr)
			} else {
				return nil, false
			}
		} else if atGlobalCap {
			v := o.maxDeferred(false, l4)
			if v != nil && v.confirmDeadlineMS > ev.ProvisionalLeaseUntilMS {
				o.deleteEntry(v.ptr)
			} else {
				return nil, false
			}
		}
		e := &oracleEntry{
			ptr:               ev.Pointer,
			routeHash:         ev.Pointer.RouteHash(),
			minAtMS:           ev.MinAtMS,
			count:             ev.Count,
			priority:          prio,
			awaitingConfirm:   true,
			deferred:          true,
			confirmDeadlineMS: ev.ProvisionalLeaseUntilMS,
		}
		o.entries[ev.Pointer] = e
		return e, true
	}

	transferRot := false
	rotIdx := -1
	if atScopeCap {
		if v := o.maxDeferred(true, l4); v != nil {
			o.deleteEntry(v.ptr)
		} else if v := o.pickSelectableVictim(l4, ev.MinAtMS, rotateAdmit, cutoffMS, true); v != nil {
			if v.inRot {
				transferRot = true
				rotIdx = o.rotIndexOf(v.ptr)
			}
			o.deleteEntry(v.ptr)
		} else {
			return nil, false
		}
	} else if atGlobalCap {
		if v := o.maxDeferred(false, l4); v != nil {
			o.deleteEntry(v.ptr)
		} else if v := o.pickSelectableVictim(l4, ev.MinAtMS, rotateAdmit, cutoffMS, false); v != nil {
			o.deleteEntry(v.ptr)
		} else {
			return nil, false
		}
	}

	e := &oracleEntry{
		ptr:       ev.Pointer,
		routeHash: ev.Pointer.RouteHash(),
		minAtMS:   ev.MinAtMS,
		count:     ev.Count,
		priority:  prio,
	}
	o.entries[ev.Pointer] = e
	if transferRot {
		o.insertRotAt(rotIdx, e.ptr)
	}
	return e, true
}

func (o *readyHubOracle) onReadyEvent(ev queue.ReadyEvent) {
	switch ev.Kind {
	case queue.ReadyEventReady:
		if o.isPointerPaused(ev.Pointer) {
			return
		}
		prio := ev.Priority
		if prio == 0 {
			prio = queue.DefaultScopePriority
		}
		if e, ok := o.entries[ev.Pointer]; ok {
			if ev.IsDelta {
				if ev.MinAtMS < e.minAtMS {
					e.minAtMS = ev.MinAtMS
				}
				if ev.Count > e.count {
					e.count = ev.Count
				}
			} else {
				e.minAtMS = ev.MinAtMS
				e.count = ev.Count
			}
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
		if ev.IsDelta && ev.MinAtMS == math.MaxInt64 {
			return
		}
		o.admitNew(ev, prio, false, 0)

	case queue.ReadyEventEmpty, queue.ReadyEventParked:
		o.deleteEntry(ev.Pointer)

	case queue.ReadyEventScopePaused:
		o.pausedScopes[readyHubScopeKey{level: ev.ScopeLevel, id: ev.ScopeID}] = ev.EventSeq
		var victims []queue.PointerKey
		for p := range o.entries {
			if !queue.IsFinalizePointer(p) && pointerMatchesScope(p, ev.ScopeLevel, ev.ScopeID) {
				victims = append(victims, p)
			}
		}
		for _, v := range victims {
			o.deleteEntry(v)
		}

	case queue.ReadyEventScopeUnpaused:
		delete(o.pausedScopes, readyHubScopeKey{level: ev.ScopeLevel, id: ev.ScopeID})
	}
}

func (o *readyHubOracle) seedOverflowReady(events []queue.ReadyEvent, rotateAdmit bool, cutoffMS int64) {
	rotCap := o.rotCap()
	rotAdded := 0
	for _, ev := range events {
		if ev.Kind != queue.ReadyEventReady || o.isPointerPaused(ev.Pointer) {
			continue
		}
		prio := ev.Priority
		if prio == 0 {
			prio = queue.DefaultScopePriority
		}
		if e, ok := o.entries[ev.Pointer]; ok {
			if ev.AwaitingConfirm {
				if !e.deferred {
					continue
				}
				if ev.MinAtMS < e.minAtMS {
					e.minAtMS = ev.MinAtMS
				}
				if ev.Count > e.count {
					e.count = ev.Count
				}
				e.awaitingConfirm = true
				if ev.ProvisionalLeaseUntilMS > e.confirmDeadlineMS {
					e.confirmDeadlineMS = ev.ProvisionalLeaseUntilMS
				}
				continue
			}
			if e.deferred {
				if ev.MinAtMS < e.minAtMS {
					e.minAtMS = ev.MinAtMS
				}
				if ev.Count > e.count {
					e.count = ev.Count
				}
				continue
			}
			if ev.MinAtMS < e.minAtMS {
				e.minAtMS = ev.MinAtMS
			}
			if ev.Count > e.count {
				e.count = ev.Count
			}
			e.priority = prio
			continue
		}
		canRotate := rotateAdmit && !ev.AwaitingConfirm && ev.MinAtMS <= cutoffMS && len(o.rotFIFO) < rotCap && rotAdded < rotCap
		e, admitted := o.admitNew(ev, prio, canRotate, cutoffMS)
		if !admitted {
			continue
		}
		if !e.awaitingConfirm && canRotate && !e.inRot {
			o.enqueueRot(e.ptr)
			rotAdded++
		}
	}
}

func (o *readyHubOracle) syncReady(events []queue.ReadyEvent) {
	clear(o.entries)
	clear(o.pausedScopes)
	o.rotFIFO = o.rotFIFO[:0]
	o.dispatchesSinceRotate = 0
	for _, ev := range events {
		if ev.Kind != queue.ReadyEventReady {
			continue
		}
		prio := ev.Priority
		if prio == 0 {
			prio = queue.DefaultScopePriority
		}
		if e, exists := o.entries[ev.Pointer]; exists {
			e.minAtMS = ev.MinAtMS
			e.count = ev.Count
			e.priority = prio
			if ev.AwaitingConfirm {
				o.removeFromRot(e.ptr)
				e.awaitingConfirm = true
				e.deferred = true
				e.confirmDeadlineMS = ev.ProvisionalLeaseUntilMS
			} else {
				e.awaitingConfirm = false
				e.deferred = false
				e.confirmDeadlineMS = 0
			}
			continue
		}
		o.admitNew(ev, prio, false, 0)
	}
}

func (o *readyHubOracle) updateMinAt(ptr queue.PointerKey, minAtMS, count int64) {
	if e, ok := o.entries[ptr]; ok {
		e.minAtMS = minAtMS
		e.count = count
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
	dueL1         map[l1GroupKey]uint64
	dueL2         map[l2GroupKey]uint64
	dueL3         map[l3GroupKey]uint64
	dueGroups     map[l4GroupKey]uint64
	dueEntries    map[l4GroupKey]map[queue.PointerKey]uint16
	earliestPtr   queue.PointerKey
	earliestMinAt int64
	earliestPrio  uint16
	earliestTied  bool
	hasEarliest   bool
	nextWakeMS    int64
}

func (o *readyHubOracle) computeDueSnapshot(nowMS, lookaheadMS int64, earliestDeferralMS int64) oracleDueSnapshot {
	cutoffMS := claimCutoffMS(nowMS, lookaheadMS)
	byL4 := make(map[l4GroupKey][]*oracleEntry)
	byL3 := make(map[l3GroupKey]map[l4GroupKey]struct{})
	byL2 := make(map[l2GroupKey]map[l3GroupKey]struct{})
	byL1 := make(map[l1GroupKey]map[l2GroupKey]struct{})
	for _, e := range o.entries {
		if e.deferred {
			continue
		}
		k1, k2, k3, k4 := scopePathKeys(e.ptr.Scope)
		byL4[k4] = append(byL4[k4], e)
		if byL3[k3] == nil {
			byL3[k3] = make(map[l4GroupKey]struct{})
		}
		byL3[k3][k4] = struct{}{}
		if byL2[k2] == nil {
			byL2[k2] = make(map[l3GroupKey]struct{})
		}
		byL2[k2][k3] = struct{}{}
		if byL1[k1] == nil {
			byL1[k1] = make(map[l2GroupKey]struct{})
		}
		byL1[k1][k2] = struct{}{}
	}
	snap := oracleDueSnapshot{
		dueL1:      make(map[l1GroupKey]uint64),
		dueL2:      make(map[l2GroupKey]uint64),
		dueL3:      make(map[l3GroupKey]uint64),
		dueGroups:  make(map[l4GroupKey]uint64),
		dueEntries: make(map[l4GroupKey]map[queue.PointerKey]uint16),
	}

	l4Earliest := make(map[l4GroupKey]*oracleEntry, len(byL4))
	var globalMinAt int64
	hasGlobalMin := false

	for k4, list := range byL4 {
		earliest := list[0]
		for _, e := range list[1:] {
			if oracleEntryLessMin(e, earliest) {
				earliest = e
			}
		}
		l4Earliest[k4] = earliest
		if !hasGlobalMin || earliest.minAtMS < globalMinAt {
			globalMinAt = earliest.minAtMS
			hasGlobalMin = true
		}
		if earliest.minAtMS <= cutoffMS {
			snap.dueGroups[k4] = uint64(o.scopeWeight(queue.ScopeLevelL4, earliest.ptr.Scope, earliest)) * uint64(min(len(list), o.scopeCap))
			dm := make(map[queue.PointerKey]uint16)
			for _, e := range list {
				if e.minAtMS <= cutoffMS {
					dm[e.ptr] = o.entryWeight(e)
				}
			}
			snap.dueEntries[k4] = dm
		}
	}

	l3Earliest := make(map[l3GroupKey]*oracleEntry, len(byL3))
	for k3, l4Set := range byL3 {
		var best *oracleEntry
		var bestL4 [16]byte
		for k4 := range l4Set {
			e := l4Earliest[k4]
			if best == nil || e.minAtMS < best.minAtMS || (e.minAtMS == best.minAtMS && bytes.Compare(k4.l4[:], bestL4[:]) < 0) {
				best = e
				bestL4 = k4.l4
			}
		}
		l3Earliest[k3] = best
		if best.minAtMS <= cutoffMS {
			snap.dueL3[k3] = uint64(o.scopeWeight(queue.ScopeLevelL3, best.ptr.Scope, best)) * uint64(min(len(l4Set), o.l3Cap))
		}
	}

	l2Earliest := make(map[l2GroupKey]*oracleEntry, len(byL2))
	for k2, l3Set := range byL2 {
		var best *oracleEntry
		var bestL3 [16]byte
		for k3 := range l3Set {
			e := l3Earliest[k3]
			if best == nil || e.minAtMS < best.minAtMS || (e.minAtMS == best.minAtMS && bytes.Compare(k3.l3[:], bestL3[:]) < 0) {
				best = e
				bestL3 = k3.l3
			}
		}
		l2Earliest[k2] = best
		if best.minAtMS <= cutoffMS {
			snap.dueL2[k2] = uint64(o.scopeWeight(queue.ScopeLevelL2, best.ptr.Scope, best)) * uint64(min(len(l3Set), o.l2Cap))
		}
	}

	var bestL1Entry *oracleEntry
	var bestL1Min int64
	minL1Matches := 0
	for k1, l2Set := range byL1 {
		var best *oracleEntry
		var bestL2 [16]byte
		for k2 := range l2Set {
			e := l2Earliest[k2]
			if best == nil || e.minAtMS < best.minAtMS || (e.minAtMS == best.minAtMS && bytes.Compare(k2.l2[:], bestL2[:]) < 0) {
				best = e
				bestL2 = k2.l2
			}
		}
		if best.minAtMS <= cutoffMS {
			l1Level := queue.ScopeLevelL1
			if k1.synthetic {
				l1Level = queue.ScopeLevelL4
			}
			snap.dueL1[k1] = uint64(o.scopeWeight(l1Level, best.ptr.Scope, best)) * uint64(min(len(l2Set), o.l1Cap))
			if !snap.hasEarliest || best.minAtMS < bestL1Min {
				snap.hasEarliest = true
				bestL1Min = best.minAtMS
				bestL1Entry = best
				minL1Matches = 1
			} else if best.minAtMS == bestL1Min {
				minL1Matches++
			}
		}
	}

	if snap.hasEarliest {
		snap.earliestPtr = bestL1Entry.ptr
		snap.earliestMinAt = bestL1Min
		snap.earliestPrio = o.entryWeight(bestL1Entry)
		snap.earliestTied = minL1Matches > 1
	} else {
		var nextWake int64
		if hasGlobalMin {
			nextWake = wakeAtFromMinMS(globalMinAt, lookaheadMS)
		}
		if earliestDeferralMS > 0 && (nextWake == 0 || earliestDeferralMS < nextWake) {
			nextWake = earliestDeferralMS
		}
		snap.nextWakeMS = nextWake
	}
	return snap
}

type hubDueSnapshot struct {
	dueL1      map[l1GroupKey]uint64
	dueL2      map[l2GroupKey]uint64
	dueL3      map[l3GroupKey]uint64
	dueGroups  map[l4GroupKey]uint64
	dueEntries map[l4GroupKey]map[queue.PointerKey]uint16
}

// hubInspectDueSnapshot extracts the exact hierarchical due-group weights and
// per-L4 due-entry weights currently indexed in ReadyHub at cutoffMS.
func hubInspectDueSnapshot(h *ReadyHub, cutoffMS int64) hubDueSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()

	out := hubDueSnapshot{
		dueL1:      make(map[l1GroupKey]uint64),
		dueL2:      make(map[l2GroupKey]uint64),
		dueL3:      make(map[l3GroupKey]uint64),
		dueGroups:  make(map[l4GroupKey]uint64),
		dueEntries: make(map[l4GroupKey]map[queue.PointerKey]uint16),
	}
	h.l1Tree.forEachDue(cutoffMS, func(l1g *l1ReadyGroup, w1 uint64) bool {
		out.dueL1[l1g.key] = w1
		l1g.forEachChild(func(l2g *l2ReadyGroup) bool {
			if l2g.minAtMS > cutoffMS {
				return false
			}
			out.dueL2[l2g.key] = l2g.treeWeight
			l2g.forEachChild(func(l3g *l3ReadyGroup) bool {
				if l3g.minAtMS > cutoffMS {
					return false
				}
				out.dueL3[l3g.key] = l3g.treeWeight
				l3g.forEachChild(func(g *l4ReadyGroup) bool {
					if g.minAtMS > cutoffMS {
						return false
					}
					out.dueGroups[g.key] = g.treeWeight
					em := make(map[queue.PointerKey]uint16)
					if g.solo != nil {
						if g.solo.minAtMS <= cutoffMS {
							em[g.solo.ptr] = h.entryWeightLocked(g.solo)
						}
					} else if g.small != nil {
						for _, e := range g.small {
							if e.minAtMS > cutoffMS {
								break
							}
							em[e.ptr] = e.treeWeight
						}
					} else if g.ptrs != nil {
						g.ptrs.forEachDue(cutoffMS, func(e *readyEntry, pw uint64) bool {
							em[e.ptr] = uint16(pw)
							return true
						})
					}
					out.dueEntries[g.key] = em
					return true
				})
				return true
			})
			return true
		})
		return true
	})
	return out
}

func makeDiffPtr(l1ID, l2ID, l3ID, l4ID uint32, bucketID uint64) queue.PointerKey {
	var l1, l2, l3, l4 [16]byte
	binary.BigEndian.PutUint32(l1[12:], l1ID)
	binary.BigEndian.PutUint32(l2[12:], l2ID)
	binary.BigEndian.PutUint32(l3[12:], l3ID)
	if l4ID != 0 {
		binary.BigEndian.PutUint32(l4[12:], l4ID)
	}
	return queue.PointerKey{
		Scope:    queue.ScopePath{L1: l1, L2: l2, L3: l3, L4: l4},
		BucketID: bucketID,
	}
}

func TestReadyHub_DifferentialOracleRandomized(t *testing.T) {
	configs := []struct {
		name             string
		numL4            int
		hotBuckets       int
		coldBuckets      int
		maxEntries       int
		maxPerScope      int
		scopeCap         int
		steps            int
		requireMultiLeaf bool
		enableRotation   bool
	}{
		{name: "unbounded_mixed_ancestors", numL4: 16, hotBuckets: 12, coldBuckets: 6, maxEntries: 0, maxPerScope: 0, scopeCap: 4, steps: 2000},
		{name: "multi_leaf_unbounded", numL4: 96, hotBuckets: 48, coldBuckets: 4, maxEntries: 0, maxPerScope: 0, scopeCap: 4, steps: 3000, requireMultiLeaf: true},
		{name: "multi_leaf_bounded_with_rotation", numL4: 96, hotBuckets: 48, coldBuckets: 4, maxEntries: 140, maxPerScope: 48, scopeCap: 4, steps: 3000, requireMultiLeaf: true, enableRotation: true},
		{name: "edge_caps_1_1_1", numL4: 8, hotBuckets: 4, coldBuckets: 2, maxEntries: 1, maxPerScope: 1, scopeCap: 1, steps: 800, enableRotation: true},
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
			rng := rand.New(rand.NewPCG(0xD1FF0002, uint64(cfg.numL4*31+cfg.maxEntries+17)))

			// Build pointer pool: L4=0 (mixed ancestors), L4=1..2 (hot scopes with hotBuckets > 32
			// to force multi-leaf inner B+Tree), plus cold scopes and finalize pointers.
			var pool []queue.PointerKey
			for l4 := range cfg.numL4 {
				buckets := cfg.coldBuckets
				if l4 <= 2 {
					buckets = cfg.hotBuckets
				}
				for b := uint64(1); b <= uint64(buckets); b++ {
					l1 := uint32(1 + (l4 % 3))
					l2 := uint32(1 + (l4 % 4))
					l3 := uint32(1 + (l4 % 5))
					if l4 == 0 {
						l1 = uint32(1 + (b % 3))
						l2 = uint32(1 + (b % 4))
						l3 = uint32(1 + (b % 5))
					}
					pool = append(pool, makeDiffPtr(l1, l2, l3, uint32(l4), b))
				}
				if l4 > 0 && l4 <= 4 {
					// Add zero-BucketID pointers (both hierarchical and synthetic-L1) so
					// ScopeLevelPointer overrides on BucketID==0 are fuzzed continuously.
					pool = append(pool, makeDiffPtr(uint32(1+(l4%3)), uint32(1+(l4%4)), uint32(1+(l4%5)), uint32(l4), 0))
					pool = append(pool, makeDiffPtr(0, 0, 0, uint32(l4), 0))
					// Add a finalize pointer (must survive ScopePaused eviction).
					pool = append(pool, makeDiffPtr(uint32(1+(l4%3)), uint32(1+(l4%4)), uint32(1+(l4%5)), uint32(l4), queue.FinalizeBucketID))
				}
			}

			// Pre-seed multi-leaf configs so both outer l1Tree and inner g.ptrs immediately
			// cross readyBTMaxLeaf (32) and stay multi-leaf throughout fuzzing.
			if cfg.requireMultiLeaf {
				for l1 := 1; l1 <= 40; l1++ {
					ev := queue.ReadyEvent{
						Kind:     queue.ReadyEventReady,
						Pointer:  makeDiffPtr(uint32(l1), 1, 1, uint32(100+l1), 1),
						MinAtMS:  nowMS + int64((l1%10-5)*15),
						Count:    1,
						Priority: uint16(50 + (l1%5)*50),
					}
					hub.OnReadyEvent(ev)
					oracle.onReadyEvent(ev)
				}
				for l4 := 1; l4 <= 60; l4++ {
					ev := queue.ReadyEvent{
						Kind:     queue.ReadyEventReady,
						Pointer:  makeDiffPtr(uint32(1+(l4%3)), uint32(1+(l4%4)), uint32(1+(l4%5)), uint32(l4), 1),
						MinAtMS:  nowMS + int64((l4%10-5)*15),
						Count:    1,
						Priority: uint16(50 + (l4%5)*50),
					}
					hub.OnReadyEvent(ev)
					oracle.onReadyEvent(ev)
				}
				for b := uint64(1); b <= uint64(cfg.hotBuckets); b++ {
					ev := queue.ReadyEvent{
						Kind:     queue.ReadyEventReady,
						Pointer:  makeDiffPtr(2, 2, 2, 1, b),
						MinAtMS:  nowMS + int64((int(b)%12-6)*15),
						Count:    1,
						Priority: uint16(50 + (b%5)*50),
					}
					hub.OnReadyEvent(ev)
					oracle.onReadyEvent(ev)
				}
			}

			sawOuterMultiLeaf := false
			sawInnerMultiLeaf := false
			sawSmallTier := false
			sawSoloTier := false

			prioVer := uint64(1)
			resolverAttached := true

			for step := range cfg.steps {
				op := rng.IntN(100)
				ptr := pool[rng.IntN(len(pool))]

				switch {
				case op < 30:
					// Ready upsert (selectable, awaitingConfirm, or IsDelta incl. MaxInt64).
					minAt := nowMS + int64((rng.IntN(21)-10)*20)
					prio := uint16(50 + rng.IntN(5)*50)
					isDelta := rng.IntN(8) == 0
					if isDelta && rng.IntN(5) == 0 {
						minAt = math.MaxInt64
					}
					awaiting := !isDelta && rng.IntN(10) == 0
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
						IsDelta:                 isDelta,
						AwaitingConfirm:         awaiting,
						ProvisionalLeaseUntilMS: confDL,
					}
					hub.OnReadyEvent(ev)
					oracle.onReadyEvent(ev)

				case op < 42:
					ev := queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: ptr}
					hub.OnReadyEvent(ev)
					oracle.onReadyEvent(ev)

				case op < 48 && cfg.enableRotation:
					// SeedOverflowReady with rotateAdmit=true (exercises rotation FIFO + reverse-B+Tree scope eviction!).
					seedCut := nowMS + int64(rng.IntN(100)-20)
					evs := make([]queue.ReadyEvent, 1+rng.IntN(4))
					for i := range evs {
						p := pool[rng.IntN(len(pool))]
						evs[i] = queue.ReadyEvent{
							Kind:     queue.ReadyEventReady,
							Pointer:  p,
							MinAtMS:  seedCut - int64(rng.IntN(60)),
							Count:    1,
							Priority: uint16(50 + rng.IntN(5)*50),
						}
					}
					hub.SeedOverflowReady(evs, true, seedCut)
					oracle.seedOverflowReady(evs, true, seedCut)

				case op < 54:
					// UpdateMinAtIfVersion / EvictIfVersion / DeferTransientIfVersion via current version.
					hub.mu.Lock()
					e, ok := hub.ready[ptr]
					var ver uint64
					if ok {
						ver = e.ver
					}
					hub.mu.Unlock()
					if ok {
						switch rng.IntN(3) {
						case 0:
							newMin := nowMS + int64((rng.IntN(21)-10)*20)
							if hub.UpdateMinAtIfVersion(ptr, newMin, 2, ver) {
								oracle.updateMinAt(ptr, newMin, 2)
							}
						case 1:
							if hub.EvictIfVersion(ptr, ver) {
								oracle.deleteEntry(ptr)
							}
						default:
							dl := nowMS + int64(rng.IntN(150)+1)
							if hub.DeferTransientIfVersion(ptr, dl, ver) {
								oracle.deferTransient(ptr, dl)
							}
						}
					}

				case op < 60:
					dl := nowMS + int64(rng.IntN(180)+1)
					hub.DeferTransient(ptr, dl)
					oracle.deferTransient(ptr, dl)

				case op < 65:
					relNow := nowMS + int64(rng.IntN(220)-40)
					hub.ReleaseExpiredDeferrals(relNow)
					oracle.releaseExpiredDeferrals(relNow)

				case op < 74:
					// Live priority mutation at ALL 5 scope levels (L1, L2, L3, L4, Pointer) or toggle resolver.
					if rng.IntN(15) == 0 {
						resolverAttached = !resolverAttached
						if resolverAttached {
							hub.SetPriorityResolver(sc.ResolvePriority)
							oracle.resolvePriority = sc.ResolvePriority
							if rng.IntN(2) == 0 {
								hub.SetScopePriorityResolver(sc.ResolveScopePriority)
								oracle.resolveScopePriority = sc.ResolveScopePriority
							} else {
								hub.SetScopePriorityResolver(nil)
								oracle.resolveScopePriority = nil
							}
						} else {
							hub.SetPriorityResolver(nil)
							hub.SetScopePriorityResolver(nil)
							oracle.resolvePriority = nil
							oracle.resolveScopePriority = nil
						}
						break
					}
					prioVer++
					newPrio := uint16(50 + rng.IntN(10)*50)
					if rng.IntN(5) == 0 {
						newPrio = 0
					}
					switch rng.IntN(5) {
					case 0:
						sc.ApplySetPriority(queue.ScopeLevelL1, ptr.Scope.L1, queue.PointerKey{}, newPrio, prioVer, true)
						hub.OnScopePriorityChanged(queue.ScopeLevelL1, ptr.Scope.L1, queue.PointerKey{})
					case 1:
						sc.ApplySetPriority(queue.ScopeLevelL2, ptr.Scope.L2, queue.PointerKey{}, newPrio, prioVer, true)
						hub.OnScopePriorityChanged(queue.ScopeLevelL2, ptr.Scope.L2, queue.PointerKey{})
					case 2:
						sc.ApplySetPriority(queue.ScopeLevelL3, ptr.Scope.L3, queue.PointerKey{}, newPrio, prioVer, true)
						hub.OnScopePriorityChanged(queue.ScopeLevelL3, ptr.Scope.L3, queue.PointerKey{})
					case 3:
						sc.ApplySetPriority(queue.ScopeLevelL4, ptr.Scope.L4, queue.PointerKey{}, newPrio, prioVer, true)
						hub.OnScopePriorityChanged(queue.ScopeLevelL4, ptr.Scope.L4, queue.PointerKey{})
					default:
						sc.ApplySetPriority(queue.ScopeLevelPointer, [16]byte{}, ptr, newPrio, prioVer, true)
						hub.OnScopePriorityChanged(queue.ScopeLevelPointer, [16]byte{}, ptr)
					}

				case op < 78:
					// ScopePaused / ScopeUnpaused (skip L4==0 so we don't wipe mixed-ancestor scope every step).
					if ptr.Scope.L4 != ([16]byte{}) {
						lvl := queue.ScopeLevelL4
						id := ptr.Scope.L4
						if rng.IntN(3) == 0 && ptr.Scope.L3 != ([16]byte{}) {
							lvl = queue.ScopeLevelL3
							id = ptr.Scope.L3
						}
						kind := queue.ReadyEventScopePaused
						if _, already := oracle.pausedScopes[readyHubScopeKey{level: lvl, id: id}]; already {
							kind = queue.ReadyEventScopeUnpaused
						}
						ev := queue.ReadyEvent{Kind: kind, ScopeLevel: lvl, ScopeID: id}
						hub.OnReadyEvent(ev)
						oracle.onReadyEvent(ev)
					}

				case op < 80 && !cfg.requireMultiLeaf:
					// SyncReady reset with a mix of selectable, deferred, and duplicate pointers.
					evs := make([]queue.ReadyEvent, rng.IntN(10))
					for i := range evs {
						p := pool[rng.IntN(len(pool))]
						awaiting := rng.IntN(4) == 0
						var dl int64
						if awaiting {
							dl = nowMS + int64(rng.IntN(100)+10)
						}
						evs[i] = queue.ReadyEvent{
							Kind:                    queue.ReadyEventReady,
							Pointer:                 p,
							MinAtMS:                 nowMS + int64((rng.IntN(10)-5)*20),
							Count:                   1,
							Priority:                uint16(50 + rng.IntN(5)*50),
							AwaitingConfirm:         awaiting,
							ProvisionalLeaseUntilMS: dl,
						}
					}
					hub.SyncReady(evs)
					oracle.syncReady(evs)

				case op < 83 && cfg.maxEntries > 1:
					// Dynamically tighten / relax caps while keeping multi-leaf configs capable of splitting.
					minG := 15
					minS := 3
					if cfg.requireMultiLeaf {
						minG = 110
						minS = 40
					}
					newG := minG + rng.IntN(45)
					newS := minS + rng.IntN(15)
					hub.SetLimits(newG, newS)
					oracle.setLimits(newG, newS)

				default:
					// SelectNext with varying nowMS and lookaheadMS (advancing AND retreating!).
					callNow := nowMS + int64(rng.IntN(300)-150)
					lookahead := int64(rng.IntN(120))
					cutoff := claimCutoffMS(callNow, lookahead)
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
						// Mirror ReadyHub's selectSeq, dispatchesSinceRotate, and rotation dequeue.
						oracle.selectSeq++
						oracle.dispatchesSinceRotate++
						if seqBefore%queue.EarliestDuePickInterval == 0 {
							if !want.earliestTied && gotPtr != want.earliestPtr {
								t.Fatalf("step %d (earliest lane): got %+v, want %+v", step, gotPtr, want.earliestPtr)
							}
							if gotE, ok := oracle.entries[gotPtr]; !ok || gotE.minAtMS != want.earliestMinAt {
								t.Fatalf("step %d (earliest lane): got %+v (minAt=%v), want minAt=%d", step, gotPtr, gotE, want.earliestMinAt)
							}
							oracle.removeFromRot(gotPtr)
						} else if len(oracle.rotFIFO) > 0 && oracle.rotationDispatchInterval > 0 && oracle.dispatchesSinceRotate >= oracle.rotationDispatchInterval {
							var wantRot queue.PointerKey
							hasRot := false
							for len(oracle.rotFIFO) > 0 {
								head := oracle.rotFIFO[0]
								oracle.removeFromRot(head)
								if e, ok := oracle.entries[head]; ok && !e.deferred && e.minAtMS <= cutoff {
									oracle.dispatchesSinceRotate = 0
									wantRot = head
									hasRot = true
									break
								}
							}
							if hasRot && gotPtr != wantRot {
								t.Fatalf("step %d (rotation lane): got %+v, want %+v", step, gotPtr, wantRot)
							}
							if !hasRot {
								oracle.removeFromRot(gotPtr)
							}
						} else {
							oracle.removeFromRot(gotPtr)
						}

						oe, exists := oracle.entries[gotPtr]
						if !exists || oe.deferred {
							t.Fatalf("step %d: SelectNext returned non-selectable pointer %+v", step, gotPtr)
						}
						if oe.minAtMS > cutoff {
							t.Fatalf("step %d: SelectNext returned future pointer minAt=%d > cutoff=%d",
								step, oe.minAtMS, cutoff)
						}
						if gotPrio != oracle.entryWeight(oe) {
							t.Fatalf("step %d: SelectNext prio=%d, want %d", step, gotPrio, oracle.entryWeight(oe))
						}
					}
				}

				// Compare exact resident set, rotation FIFO, due groups/weights, and due entries/weights.
				if step%15 == 0 || step == cfg.steps-1 {
					hub.mu.Lock()
					if hub.l1Tree.rootInternal != nil {
						sawOuterMultiLeaf = true
					}
					for _, g := range hub.l4Groups {
						if g.solo != nil {
							sawSoloTier = true
						}
						if g.small != nil {
							sawSmallTier = true
						}
						if g.ptrs != nil && g.ptrs.rootInternal != nil {
							sawInnerMultiLeaf = true
						}
					}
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
						if he.inRotationQueue != oe.inRot {
							gotRot := he.inRotationQueue
							hub.mu.Unlock()
							t.Fatalf("step %d: ptr %+v inRotationQueue=%v, oracle=%v", step, p, gotRot, oe.inRot)
						}
					}
					// Verify exact rotation FIFO order matches oracle.
					if hub.rotLen != len(oracle.rotFIFO) {
						gotRL := hub.rotLen
						hub.mu.Unlock()
						t.Fatalf("step %d: rotLen=%d, oracle=%d", step, gotRL, len(oracle.rotFIFO))
					}
					ri := 0
					for cur := hub.rotHead; cur != nil; cur = cur.rotNext {
						if cur.ptr != oracle.rotFIFO[ri] {
							gotP := cur.ptr
							hub.mu.Unlock()
							t.Fatalf("step %d: rotFIFO[%d]=%+v, oracle=%+v", step, ri, gotP, oracle.rotFIFO[ri])
						}
						ri++
					}
					hub.mu.Unlock()

					for _, delta := range []int64{-80, 0, 80} {
						probeNow := nowMS + delta
						probeLA := int64(rng.IntN(60))
						probeCut := claimCutoffMS(probeNow, probeLA)

						wantSnap := oracle.computeDueSnapshot(probeNow, probeLA, 0)
						if gotHasDue := hub.HasDueWork(probeNow, probeLA); gotHasDue != wantSnap.hasEarliest {
							t.Fatalf("step %d: HasDueWork(%d,%d)=%v, want %v", step, probeNow, probeLA, gotHasDue, wantSnap.hasEarliest)
						}

						gotSnap := hubInspectDueSnapshot(hub, probeCut)
						if len(gotSnap.dueL1) != len(wantSnap.dueL1) {
							t.Fatalf("step %d: dueL1 len=%d, want %d at cutoff=%d", step, len(gotSnap.dueL1), len(wantSnap.dueL1), probeCut)
						}
						for k1, wantW := range wantSnap.dueL1 {
							if gotW, ok := gotSnap.dueL1[k1]; !ok || gotW != wantW {
								t.Fatalf("step %d: dueL1 %x weight=%d (ok=%v), want %d", step, k1.id, gotW, ok, wantW)
							}
						}
						if len(gotSnap.dueL2) != len(wantSnap.dueL2) {
							t.Fatalf("step %d: dueL2 len=%d, want %d at cutoff=%d", step, len(gotSnap.dueL2), len(wantSnap.dueL2), probeCut)
						}
						for k2, wantW := range wantSnap.dueL2 {
							if gotW, ok := gotSnap.dueL2[k2]; !ok || gotW != wantW {
								t.Fatalf("step %d: dueL2 %x weight=%d (ok=%v), want %d", step, k2.l2, gotW, ok, wantW)
							}
						}
						if len(gotSnap.dueL3) != len(wantSnap.dueL3) {
							t.Fatalf("step %d: dueL3 len=%d, want %d at cutoff=%d", step, len(gotSnap.dueL3), len(wantSnap.dueL3), probeCut)
						}
						for k3, wantW := range wantSnap.dueL3 {
							if gotW, ok := gotSnap.dueL3[k3]; !ok || gotW != wantW {
								t.Fatalf("step %d: dueL3 %x weight=%d (ok=%v), want %d", step, k3.l3, gotW, ok, wantW)
							}
						}
						if len(gotSnap.dueGroups) != len(wantSnap.dueGroups) {
							t.Fatalf("step %d: dueGroups len=%d, want %d at cutoff=%d", step, len(gotSnap.dueGroups), len(wantSnap.dueGroups), probeCut)
						}
						for k4, wantW := range wantSnap.dueGroups {
							gotW, ok := gotSnap.dueGroups[k4]
							if !ok || gotW != wantW {
								t.Fatalf("step %d: dueGroup %x weight=%d (ok=%v), want %d", step, k4.l4, gotW, ok, wantW)
							}
							wantEM := wantSnap.dueEntries[k4]
							gotEM := gotSnap.dueEntries[k4]
							if len(gotEM) != len(wantEM) {
								t.Fatalf("step %d: dueEntries[%x] len=%d, want %d", step, k4.l4, len(gotEM), len(wantEM))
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

			if cfg.requireMultiLeaf {
				if !sawOuterMultiLeaf {
					t.Fatal("multi-leaf differential test never split outer groupTree")
				}
				if !sawInnerMultiLeaf {
					t.Fatal("multi-leaf differential test never split inner g.ptrs B+Tree")
				}
				if !sawSoloTier || !sawSmallTier {
					t.Fatalf("expected all inner tiers exercised: solo=%v small=%v", sawSoloTier, sawSmallTier)
				}
			}
		})
	}
}

func TestReadyHub_DifferentialBurstDrainReclaimRefill(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 12, 30, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()
	oracle := newReadyHubOracle(4, 0, 0, nil)

	const burstN = readyHubReclaimThreshold + 500
	dueAt := nowMS + 10_000
	for i := range burstN {
		ev := queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  makeDiffPtr(1, 1, 1, uint32(i+1), 1),
			MinAtMS:  dueAt + int64((i%5)*10),
			Count:    1,
			Priority: uint16(100 + (i%4)*50),
		}
		hub.OnReadyEvent(ev)
		oracle.onReadyEvent(ev)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("after burst fill: %v", err)
	}

	// Verify exact due set at partial cutoff before draining.
	gotSnap := hubInspectDueSnapshot(hub, dueAt+10)
	wantSnap := oracle.computeDueSnapshot(dueAt+10, 0, 0)
	if len(gotSnap.dueGroups) != len(wantSnap.dueGroups) {
		t.Fatalf("burst dueGroups len=%d, want %d", len(gotSnap.dueGroups), len(wantSnap.dueGroups))
	}

	// Drain completely to trigger empty-state reclamation (>4096 -> 0).
	for i := range burstN {
		ev := queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: makeDiffPtr(1, 1, 1, uint32(i+1), 1)}
		hub.OnReadyEvent(ev)
		oracle.onReadyEvent(ev)
	}
	hub.mu.Lock()
	if hub.peakReadyLen != 0 || hub.l1Tree.len() != 0 {
		peak, gLen := hub.peakReadyLen, hub.l1Tree.len()
		hub.mu.Unlock()
		t.Fatalf("expected reclamation after drain: peak=%d l1TreeLen=%d", peak, gLen)
	}
	hub.mu.Unlock()

	// Refill a fresh mixed set and verify full oracle match post-reclamation.
	for i := range 80 {
		ev := queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  makeDiffPtr(1, 1, 1, uint32(1+(i%40)), uint64(1+(i/40))),
			MinAtMS:  dueAt + int64((i%4)*10),
			Count:    1,
			Priority: uint16(50 + (i%5)*50),
		}
		hub.OnReadyEvent(ev)
		oracle.onReadyEvent(ev)
	}
	wantRefill := oracle.computeDueSnapshot(dueAt+20, 0, 0)
	gotRefill := hubInspectDueSnapshot(hub, dueAt+20)
	if len(gotRefill.dueGroups) != len(wantRefill.dueGroups) {
		t.Fatalf("post-reclaim dueGroups=%d, want %d", len(gotRefill.dueGroups), len(wantRefill.dueGroups))
	}
	for k4, wantW := range wantRefill.dueGroups {
		if gotRefill.dueGroups[k4] != wantW {
			t.Fatalf("post-reclaim group %x weight=%d, want %d", k4.l4, gotRefill.dueGroups[k4], wantW)
		}
		if len(gotRefill.dueEntries[k4]) != len(wantRefill.dueEntries[k4]) {
			t.Fatalf("post-reclaim group %x entries=%d, want %d", k4.l4, len(gotRefill.dueEntries[k4]), len(wantRefill.dueEntries[k4]))
		}
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("post-reclaim VerifyInvariants: %v", err)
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

	// Construct 6 L4 scopes spanning all 3 inner storage tiers (solo, small, ptrs B+Tree):
	// - Scope 1: 1 due pointer (solo tier, prio 100) -> outer weight = 100
	// - Scope 2: 2 due + 3 future pointers (small tier, total=5 capped at 4) -> outer weight = 400
	// - Scope 3: 10 due pointers (ptrs B+Tree tier, L4=300; ptr[0]=900, others=300; earliest=ptr[1]@300) -> outer weight = 1200
	// - Scope 4: 3 due pointers (small tier, L4=200) -> outer weight = 600
	// - Scope 5: 2 future pointers only -> not due
	// - Scope 6: 1 due pointer (solo tier, L4=500, global earliest) -> outer weight = 500
	add := func(l4 uint32, b uint64, offsetMS int64) queue.PointerKey {
		p := makeDiffPtr(1, 1, 1, l4, b)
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
	for b := uint64(3); b <= 10; b++ {
		add(3, b, -int64(20-b))
	}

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
	sc.ApplySetPriority(queue.ScopeLevelL4, makeDiffPtr(1, 1, 1, 4, 1).Scope.L4, queue.PointerKey{}, 200, 3, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelL4, makeDiffPtr(1, 1, 1, 4, 1).Scope.L4, queue.PointerKey{})
	sc.ApplySetPriority(queue.ScopeLevelL4, makeDiffPtr(1, 1, 1, 6, 1).Scope.L4, queue.PointerKey{}, 500, 4, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelL4, makeDiffPtr(1, 1, 1, 6, 1).Scope.L4, queue.PointerKey{})

	// Exercise a lookahead jump up then back down before sampling.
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

	for k4, w := range want.dueGroups {
		expected := float64(w) / float64(totalOuterW)
		got := float64(groupHits[k4.l4]) / float64(weightedCalls)
		if math.Abs(got-expected) > 0.01 {
			t.Fatalf("scope %x share = %.4f, want %.4f (±0.01)", k4.l4, got, expected)
		}
	}
	if groupHits[makeDiffPtr(1, 1, 1, 5, 1).Scope.L4] != 0 {
		t.Fatalf("future-only scope 5 received %d picks", groupHits[makeDiffPtr(1, 1, 1, 5, 1).Scope.L4])
	}

	// Scope 3 (ptrs B+Tree tier): p3_0=900 vs 9*300=2700 -> 900/3600 = 25% of Scope 3!
	scope3Total := groupHits[p3_0.Scope.L4]
	gotP3_0 := float64(ptrHits[p3_0]) / float64(scope3Total)
	if math.Abs(gotP3_0-0.25) > 0.015 {
		t.Fatalf("scope 3 p3_0 intra-L4 share = %.4f, want 0.25 (±0.015)", gotP3_0)
	}
	// Scope 2 (small tier): only p2_1 & p2_2 are due -> 50/50.
	scope2Total := groupHits[p2_1.Scope.L4]
	gotP2_1 := float64(ptrHits[p2_1]) / float64(scope2Total)
	gotP2_2 := float64(ptrHits[p2_2]) / float64(scope2Total)
	if math.Abs(gotP2_1-0.50) > 0.02 || math.Abs(gotP2_2-0.50) > 0.02 {
		t.Fatalf("scope 2 due split = %.4f / %.4f, want 0.50 / 0.50", gotP2_1, gotP2_2)
	}
	if ptrHits[p1_1] == 0 {
		t.Fatal("unexpected zero picks on solo scope 1")
	}
}
