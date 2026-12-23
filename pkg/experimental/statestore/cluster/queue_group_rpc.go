package cluster

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	queueGroupClaimTransientDeferMS     = 10
	queueGroupClaimMissingSegDeferMS    = 1000
	queueGroupClaimBusyBackoff          = 5 * time.Millisecond
	queueGroupClaimMaxPruneSpins        = 16
	promoteDueColdBatchLimit            = 256
	promoteDueColdMaxRawScan            = promoteDueColdBatchLimit * 4
	queueGroupRotateProbeMaxCandidates  = 128
	queueGroupRotateProbeColdLimit      = 64
	queueGroupRotateProbeHotLimit       = 64
	queueGroupRotateProbeHotMaxExamined = 512
	queueGroupRotateProbeHotMaxOut      = 256
	queueGroupRotateProbePerL4Cap       = 4
)

type rotateProbePartCursor struct {
	coldHasCursor bool
	coldAt        int64
	coldQID       uint64
	hotNextStripe uint32
}

func (p *queueGroupPartition) loadRotateProbeCursor() rotateProbePartCursor {
	if p == nil {
		return rotateProbePartCursor{}
	}
	p.qidPtrMu.RLock()
	cur := rotateProbePartCursor{
		coldHasCursor: p.rotateColdHasCursor,
		coldAt:        p.rotateColdCursorAt,
		coldQID:       p.rotateColdCursorQID,
		hotNextStripe: p.rotateHotNextStripe,
	}
	p.qidPtrMu.RUnlock()
	return cur
}

func (p *queueGroupPartition) storeRotateProbeCursor(cur rotateProbePartCursor) {
	if p == nil {
		return
	}
	p.qidPtrMu.Lock()
	p.rotateColdHasCursor = cur.coldHasCursor
	p.rotateColdCursorAt = cur.coldAt
	p.rotateColdCursorQID = cur.coldQID
	p.rotateHotNextStripe = cur.hotNextStripe
	p.qidPtrMu.Unlock()
}

// queueGroupReadySink bridges a mounted queueengine.Partition's readiness
// notifications to the QueueGroup's ReadyHub strictly outside ReadyHub.mu so
// lockrank ordering (QueueTracker [16] then QueueReady [35]) is always preserved
// and follower replays never pollute the ReadyHub.
type queueGroupReadySink struct {
	group *QueueGroup
	part  *queueGroupPartition
	hub   *queueengine.ReadyHub
}

var _ queueengine.ReadyScopeControlSink = queueGroupReadySink{}

func (s queueGroupReadySink) OnScopePriorityChanged(level uint8, scopeID [16]byte, ptr stqueue.PointerKey) {
	if s.hub == nil || s.group == nil || s.part == nil {
		return
	}
	s.group.readyPublishMu.Lock()
	defer s.group.readyPublishMu.Unlock()
	if s.group.rt == nil || s.group.rt.Closed() || s.group.rt.Fenced() || s.group.rt.Wiping() ||
		s.group.Role() != queueengine.RolePrimary || s.part.Retired.Load() || !s.part.isActiveForReady() {
		return
	}
	s.hub.OnScopePriorityChanged(level, scopeID, ptr)
}

func (s queueGroupReadySink) OnPointerReady(ptr stqueue.PointerKey, minAtMS int64, count int64) {
	if s.hub == nil || s.group == nil || s.part == nil {
		return
	}
	if s.group.rt == nil || s.group.rt.Closed() || s.group.rt.Fenced() || s.group.rt.Wiping() ||
		s.group.Role() != queueengine.RolePrimary || s.part.Retired.Load() || s.part.qv2 == nil {
		return
	}
	if !s.part.isActiveForReady() {
		return
	}
	if isQueuePointerPaused(s.part.qv2, ptr) {
		return
	}
	prio := s.part.qv2.ResolvePriority(ptr)
	qid, hasQID := s.part.qv2.LookupQueueID(ptr)
	ev := stqueue.ReadyEvent{
		Kind:     stqueue.ReadyEventReady,
		Pointer:  ptr,
		MinAtMS:  minAtMS,
		Count:    count,
		Priority: prio,
	}
	published := func() bool {
		s.group.readyPublishMu.Lock()
		defer s.group.readyPublishMu.Unlock()
		if s.group.rt.Closed() || s.group.rt.Fenced() || s.group.rt.Wiping() ||
			s.group.Role() != queueengine.RolePrimary || s.part.Retired.Load() || !s.part.isActiveForReady() {
			return false
		}
		if hasQID {
			s.part.noteQueueIDPointer(qid, ev.Pointer)
		}
		s.group.readyNotifyGen.Add(1)
		if s.hub.OnReadyEventApplied(ev) {
			s.group.notePointerPartition(ev.Pointer, s.part.PartID)
		}
		return true
	}()
	if published {
		s.part.signalWake()
	}
}

func (p *queueGroupPartition) noteQueueIDPointer(qid uint64, ptr stqueue.PointerKey) {
	if p == nil || qid == 0 {
		return
	}
	p.qidPtrMu.RLock()
	existingPtr, okPtr := p.qidToPtr[qid]
	existingQID, okQID := p.ptrToQID[ptr]
	p.qidPtrMu.RUnlock()
	if okPtr && existingPtr == ptr && okQID && existingQID == qid {
		return
	}
	p.qidPtrMu.Lock()
	if p.qidToPtr == nil {
		p.qidToPtr = make(map[uint64]stqueue.PointerKey)
	}
	if p.ptrToQID == nil {
		p.ptrToQID = make(map[stqueue.PointerKey]uint64)
	}
	if prevPtr, existed := p.qidToPtr[qid]; existed && prevPtr != ptr {
		if cur, ok := p.ptrToQID[prevPtr]; ok && cur == qid {
			delete(p.ptrToQID, prevPtr)
		}
	}
	if prevQID, existed := p.ptrToQID[ptr]; existed && prevQID != qid {
		if cur, ok := p.qidToPtr[prevQID]; ok && cur == ptr {
			delete(p.qidToPtr, prevQID)
		}
	}
	p.qidToPtr[qid] = ptr
	p.ptrToQID[ptr] = qid
	p.qidPtrMu.Unlock()
}

func (p *queueGroupPartition) noteMissingQueueIDPointers(events []stqueue.ReadyEvent) {
	if p == nil || p.qv2 == nil || len(events) == 0 {
		return
	}
	var missing []stqueue.PointerKey
	p.qidPtrMu.RLock()
	for i := range events {
		ptr := events[i].Pointer
		if _, ok := p.ptrToQID[ptr]; !ok {
			missing = append(missing, ptr)
		}
	}
	p.qidPtrMu.RUnlock()
	if len(missing) == 0 {
		return
	}
	type qidPair struct {
		qid uint64
		ptr stqueue.PointerKey
	}
	resolved := make([]qidPair, 0, len(missing))
	for _, ptr := range missing {
		if qid, ok := p.qv2.LookupQueueID(ptr); ok && qid != 0 {
			resolved = append(resolved, qidPair{qid: qid, ptr: ptr})
		}
	}
	if len(resolved) == 0 {
		return
	}
	p.qidPtrMu.Lock()
	if p.qidToPtr == nil {
		p.qidToPtr = make(map[uint64]stqueue.PointerKey, len(resolved))
	}
	if p.ptrToQID == nil {
		p.ptrToQID = make(map[stqueue.PointerKey]uint64, len(resolved))
	}
	for _, pair := range resolved {
		if prevPtr, existed := p.qidToPtr[pair.qid]; existed && prevPtr != pair.ptr {
			if cur, ok := p.ptrToQID[prevPtr]; ok && cur == pair.qid {
				delete(p.ptrToQID, prevPtr)
			}
		}
		if prevQID, existed := p.ptrToQID[pair.ptr]; existed && prevQID != pair.qid {
			if cur, ok := p.qidToPtr[prevQID]; ok && cur == pair.ptr {
				delete(p.qidToPtr, prevQID)
			}
		}
		p.qidToPtr[pair.qid] = pair.ptr
		p.ptrToQID[pair.ptr] = pair.qid
	}
	p.qidPtrMu.Unlock()
}

func (p *queueGroupPartition) deleteQueueIDPointer(ptr stqueue.PointerKey) {
	if p == nil {
		return
	}
	p.qidPtrMu.Lock()
	if qid, ok := p.ptrToQID[ptr]; ok {
		delete(p.ptrToQID, ptr)
		if cur, exists := p.qidToPtr[qid]; exists && cur == ptr {
			delete(p.qidToPtr, qid)
		}
	}
	p.qidPtrMu.Unlock()
}

func (p *queueGroupPartition) resetQueueIDPointerCache() {
	if p == nil {
		return
	}
	p.qidPtrMu.Lock()
	clear(p.qidToPtr)
	clear(p.ptrToQID)
	p.coldPromoteHasCursor = false
	p.coldPromoteCursorAt = 0
	p.coldPromoteCursorQID = 0
	p.rotateColdHasCursor = false
	p.rotateColdCursorAt = 0
	p.rotateColdCursorQID = 0
	p.rotateHotNextStripe = 0
	p.qidPtrMu.Unlock()
}

func (p *queueGroupPartition) lookupPointerByQueueID(qid uint64) (stqueue.PointerKey, bool) {
	if p == nil || qid == 0 {
		return stqueue.PointerKey{}, false
	}
	p.qidPtrMu.RLock()
	ptr, ok := p.qidToPtr[qid]
	p.qidPtrMu.RUnlock()
	return ptr, ok
}

// QueueIDPointerCacheLen returns the total number of cached QueueID->PointerKey
// entries across all live partitions in this QueueGroup (for leak testing).
func (g *QueueGroup) QueueIDPointerCacheLen() int {
	if g == nil {
		return 0
	}
	total := 0
	for _, p := range g.sortedPartitionsSnapshot() {
		if p.Retired.Load() {
			continue
		}
		p.qidPtrMu.RLock()
		total += len(p.qidToPtr)
		p.qidPtrMu.RUnlock()
	}
	return total
}

func (s queueGroupReadySink) OnPointerEmpty(ptr stqueue.PointerKey) {
	if s.group == nil || s.part == nil {
		return
	}
	if s.hub == nil {
		s.part.deleteQueueIDPointer(ptr)
		s.group.deletePointerPartition(ptr, s.part.PartID)
		return
	}
	s.group.readyPublishMu.Lock()
	defer s.group.readyPublishMu.Unlock()
	if s.group.rt != nil && !s.group.rt.Closed() && !s.group.rt.Fenced() && !s.group.rt.Wiping() &&
		s.group.Role() == queueengine.RolePrimary && !s.part.Retired.Load() && s.part.isActiveForReady() {
		if s.hub.OnReadyEventApplied(stqueue.ReadyEvent{Kind: stqueue.ReadyEventEmpty, Pointer: ptr}) {
			s.part.deleteQueueIDPointer(ptr)
			s.group.deletePointerPartition(ptr, s.part.PartID)
		}
	} else {
		// Never remove ptr from ptrToPart while it may still be resident in a
		// shared ReadyHub (e.g., racing SetRole(RoleFollower) or FreezePartition):
		// if this partition currently owns ptr in ptrToPart, evict it from the hub
		// under readyPublishMu before deleting ptrToPart.
		if s.group.deletePointerPartitionIfOwned(ptr, s.part.PartID) {
			s.hub.EvictPointers([]stqueue.PointerKey{ptr})
		}
		s.part.deleteQueueIDPointer(ptr)
	}
}

func (s queueGroupReadySink) OnPointerParked(ptr stqueue.PointerKey, wakeAtMS int64) {
	if s.group == nil || s.part == nil {
		return
	}
	if s.hub == nil {
		s.group.deletePointerPartition(ptr, s.part.PartID)
		return
	}
	s.group.readyPublishMu.Lock()
	defer s.group.readyPublishMu.Unlock()
	if s.group.rt != nil && !s.group.rt.Closed() && !s.group.rt.Fenced() && !s.group.rt.Wiping() &&
		s.group.Role() == queueengine.RolePrimary && !s.part.Retired.Load() && s.part.isActiveForReady() {
		if s.hub.OnReadyEventApplied(stqueue.ReadyEvent{Kind: stqueue.ReadyEventParked, Pointer: ptr, WakeAtMS: wakeAtMS}) {
			s.group.deletePointerPartition(ptr, s.part.PartID)
		}
	} else {
		if s.group.deletePointerPartitionIfOwned(ptr, s.part.PartID) {
			s.hub.EvictPointers([]stqueue.PointerKey{ptr})
		}
	}
}

func (s queueGroupReadySink) OnPointerUnparked(ptr stqueue.PointerKey, minAtMS int64, count int64) {
	if count <= 0 {
		return
	}
	s.OnPointerReady(ptr, minAtMS, count)
}

func (s queueGroupReadySink) OnPointerEvent(ev stqueue.ReadyEvent) {
	switch ev.Kind {
	case stqueue.ReadyEventEmpty:
		if s.group == nil || s.part == nil {
			return
		}
		if s.hub == nil {
			s.part.deleteQueueIDPointer(ev.Pointer)
			s.group.deletePointerPartition(ev.Pointer, s.part.PartID)
			return
		}
		s.group.readyPublishMu.Lock()
		defer s.group.readyPublishMu.Unlock()
		if s.group.rt != nil && !s.group.rt.Closed() && !s.group.rt.Fenced() && !s.group.rt.Wiping() &&
			s.group.Role() == queueengine.RolePrimary && !s.part.Retired.Load() && s.part.isActiveForReady() {
			if s.hub.OnReadyEventApplied(ev) {
				s.part.deleteQueueIDPointer(ev.Pointer)
				s.group.deletePointerPartition(ev.Pointer, s.part.PartID)
			}
		} else {
			if s.group.deletePointerPartitionIfOwned(ev.Pointer, s.part.PartID) {
				s.hub.EvictPointers([]stqueue.PointerKey{ev.Pointer})
			}
			s.part.deleteQueueIDPointer(ev.Pointer)
		}
		return
	case stqueue.ReadyEventParked:
		if s.group == nil || s.part == nil {
			return
		}
		if s.hub == nil {
			s.group.deletePointerPartition(ev.Pointer, s.part.PartID)
			return
		}
		s.group.readyPublishMu.Lock()
		defer s.group.readyPublishMu.Unlock()
		if s.group.rt != nil && !s.group.rt.Closed() && !s.group.rt.Fenced() && !s.group.rt.Wiping() &&
			s.group.Role() == queueengine.RolePrimary && !s.part.Retired.Load() && s.part.isActiveForReady() {
			if s.hub.OnReadyEventApplied(ev) {
				s.group.deletePointerPartition(ev.Pointer, s.part.PartID)
			}
		} else {
			if s.group.deletePointerPartitionIfOwned(ev.Pointer, s.part.PartID) {
				s.hub.EvictPointers([]stqueue.PointerKey{ev.Pointer})
			}
		}
		return
	case stqueue.ReadyEventScopePaused, stqueue.ReadyEventScopeUnpaused:
		if s.hub == nil || s.group == nil || s.part == nil {
			return
		}
		applied := func() bool {
			s.group.readyPublishMu.Lock()
			defer s.group.readyPublishMu.Unlock()
			if s.group.rt != nil && !s.group.rt.Closed() && !s.group.rt.Fenced() && !s.group.rt.Wiping() &&
				s.group.Role() == queueengine.RolePrimary && !s.part.Retired.Load() && s.part.isActiveForReady() {
				ok := s.hub.OnReadyEventApplied(ev)
				if ok && ev.Kind == stqueue.ReadyEventScopeUnpaused {
					s.group.readyNotifyGen.Add(1)
				}
				return ok
			}
			return false
		}()
		if applied && ev.Kind == stqueue.ReadyEventScopeUnpaused {
			s.part.signalWake()
		}
		return
	}

	if ev.Kind != stqueue.ReadyEventReady {
		return
	}
	if s.hub == nil || s.group == nil || s.part == nil {
		return
	}
	if s.group.rt == nil || s.group.rt.Closed() || s.group.rt.Fenced() || s.group.rt.Wiping() ||
		s.group.Role() != queueengine.RolePrimary || s.part.Retired.Load() || s.part.qv2 == nil {
		return
	}
	if !s.part.isActiveForReady() {
		return
	}
	if isQueuePointerPaused(s.part.qv2, ev.Pointer) {
		return
	}
	if ev.Count <= 0 && !ev.AwaitingConfirm {
		return
	}
	if ev.Priority == 0 {
		ev.Priority = s.part.qv2.ResolvePriority(ev.Pointer)
	}
	qid, hasQID := s.part.qv2.LookupQueueID(ev.Pointer)

	published := func() bool {
		s.group.readyPublishMu.Lock()
		defer s.group.readyPublishMu.Unlock()
		if s.group.rt.Closed() || s.group.rt.Fenced() || s.group.rt.Wiping() ||
			s.group.Role() != queueengine.RolePrimary || s.part.Retired.Load() || !s.part.isActiveForReady() {
			return false
		}
		if hasQID {
			s.part.noteQueueIDPointer(qid, ev.Pointer)
		}
		s.group.readyNotifyGen.Add(1)
		if s.hub.OnReadyEventApplied(ev) {
			s.group.notePointerPartition(ev.Pointer, s.part.PartID)
		}
		return true
	}()
	if published && !ev.AwaitingConfirm {
		s.part.signalWake()
	}
}

func isQueuePointerPaused(qv2 *queueengine.Partition, ptr stqueue.PointerKey) bool {
	if qv2 == nil || stqueue.IsFinalizePointer(ptr) {
		return false
	}
	var zero [16]byte
	if ptr.Scope.L1 != zero && qv2.IsScopePaused(stqueue.ScopeLevelL1, ptr.Scope.L1) {
		return true
	}
	if ptr.Scope.L2 != zero && qv2.IsScopePaused(stqueue.ScopeLevelL2, ptr.Scope.L2) {
		return true
	}
	if ptr.Scope.L3 != zero && qv2.IsScopePaused(stqueue.ScopeLevelL3, ptr.Scope.L3) {
		return true
	}
	return qv2.IsScopePaused(stqueue.ScopeLevelL4, ptr.Scope.L4)
}

func (p *queueGroupPartition) isActiveForReady() bool {
	if p == nil || p.Retired.Load() {
		return false
	}
	p.Mu.RLock()
	ok := !p.Reclaimed && !p.ReclaimFencing &&
		!p.Frozen && !p.FreezeFencing &&
		p.Active && p.LocalEpoch.Valid() &&
		p.CPActivatedEpoch >= p.LocalEpoch
	p.Mu.RUnlock()
	return ok
}

func (p *queueGroupPartition) activePrimaryEpoch() (partition.OwnershipEpoch, bool) {
	if p == nil || p.Retired.Load() {
		return 0, false
	}
	p.Mu.RLock()
	ok := !p.Reclaimed && !p.ReclaimFencing &&
		!p.Frozen && !p.FreezeFencing &&
		p.Active && p.LocalEpoch.Valid() &&
		p.CPActivatedEpoch >= p.LocalEpoch
	ep := p.LocalEpoch
	p.Mu.RUnlock()
	return ep, ok
}

func (g *QueueGroup) primaryAbortCh() <-chan struct{} {
	g.primaryChMu.Lock()
	ch := g.primaryCh
	g.primaryChMu.Unlock()
	return ch
}

func (g *QueueGroup) closePrimaryAbortCh() {
	g.primaryChMu.Lock()
	if g.primaryCh != nil {
		select {
		case <-g.primaryCh:
		default:
			close(g.primaryCh)
		}
	}
	g.primaryChMu.Unlock()
}

func (g *QueueGroup) reopenPrimaryAbortCh() {
	g.primaryChMu.Lock()
	if g.primaryCh == nil {
		g.primaryCh = make(chan struct{})
	} else {
		select {
		case <-g.primaryCh:
			g.primaryCh = make(chan struct{})
		default:
		}
	}
	g.primaryChMu.Unlock()
}

func (p *queueGroupPartition) wakeCh() <-chan struct{} {
	if p == nil {
		return nil
	}
	p.partWakeMu.Lock()
	if p.partWakeCh == nil {
		p.partWakeCh = make(chan struct{})
	}
	ch := p.partWakeCh
	p.partWakeMu.Unlock()
	return ch
}

func (p *queueGroupPartition) signalWake() {
	if p == nil {
		return
	}
	p.partWakeMu.Lock()
	if p.partWakeCh != nil {
		close(p.partWakeCh)
		p.partWakeCh = nil
	}
	p.partWakeMu.Unlock()
}

func (p *queueGroupPartition) ensureClaimReplay(onNonEmpty func()) *queueengine.ClaimWorkReplayCache {
	if p == nil {
		return nil
	}
	p.claimReplayMu.RLock()
	cr := p.claimReplay
	p.claimReplayMu.RUnlock()
	if cr != nil {
		return cr
	}
	p.claimReplayMu.Lock()
	if p.claimReplay == nil {
		p.claimReplay = queueengine.NewClaimWorkReplayCache(0)
		if onNonEmpty != nil {
			p.claimReplay.SetOnNonEmpty(onNonEmpty)
		}
	}
	cr = p.claimReplay
	p.claimReplayMu.Unlock()
	return cr
}

func (p *queueGroupPartition) hasClaimReplayEntries() bool {
	if p == nil {
		return false
	}
	p.claimReplayMu.RLock()
	cr := p.claimReplay
	p.claimReplayMu.RUnlock()
	return cr != nil && cr.Len() > 0
}

func (p *queueGroupPartition) clearClaimReplay() {
	if p == nil {
		return
	}
	p.claimReplayMu.RLock()
	cr := p.claimReplay
	p.claimReplayMu.RUnlock()
	if cr != nil {
		cr.Clear()
	}
}

// claimReplayMatchesEpoch reports whether the leases in a cached claim belong
// to epoch.  a claim from an older epoch must not be returned, because its
// leases are fenced and the worker cannot confirm them.
func claimReplayMatchesEpoch(cached stqueue.ClaimWorkResp, epoch partition.OwnershipEpoch) bool {
	return len(cached.Items) > 0 && cached.Items[0].LogicalToken.OwnershipEpoch == epoch
}

func (g *QueueGroup) notePointerPartition(ptr stqueue.PointerKey, partID partition.PartitionID) {
	if !partID.Valid() {
		return
	}
	g.ptrPartMu.RLock()
	cur, ok := g.ptrToPart[ptr]
	g.ptrPartMu.RUnlock()
	if ok && cur == partID {
		return
	}
	g.ptrPartMu.Lock()
	if g.ptrToPart == nil {
		g.ptrToPart = make(map[stqueue.PointerKey]partition.PartitionID)
	}
	g.ptrToPart[ptr] = partID
	g.ptrPartMu.Unlock()
}

func (g *QueueGroup) notePointerPartitionsBatch(partID partition.PartitionID, events []stqueue.ReadyEvent) {
	if !partID.Valid() || len(events) == 0 {
		return
	}
	g.ptrPartMu.RLock()
	allMatch := len(g.ptrToPart) >= len(events)
	if allMatch {
		for i := range events {
			if cur, ok := g.ptrToPart[events[i].Pointer]; !ok || cur != partID {
				allMatch = false
				break
			}
		}
	}
	g.ptrPartMu.RUnlock()
	if allMatch {
		return
	}
	g.ptrPartMu.Lock()
	if g.ptrToPart == nil {
		g.ptrToPart = make(map[stqueue.PointerKey]partition.PartitionID, len(events))
	}
	for i := range events {
		g.ptrToPart[events[i].Pointer] = partID
	}
	g.ptrPartMu.Unlock()
}

func (g *QueueGroup) notePointerPartitionsIfPresent(
	partID partition.PartitionID,
	events []stqueue.ReadyEvent,
	present map[stqueue.PointerKey]struct{},
) {
	if !partID.Valid() || len(events) == 0 || len(present) == 0 {
		return
	}
	g.ptrPartMu.Lock()
	if g.ptrToPart == nil {
		g.ptrToPart = make(map[stqueue.PointerKey]partition.PartitionID, min(len(events), len(present)))
	}
	for i := range events {
		if _, ok := present[events[i].Pointer]; ok {
			g.ptrToPart[events[i].Pointer] = partID
		}
	}
	g.ptrPartMu.Unlock()
}

func (g *QueueGroup) deletePointerPartition(ptr stqueue.PointerKey, partID partition.PartitionID) {
	g.deletePointerPartitionIfOwned(ptr, partID)
}

func (g *QueueGroup) deletePointerPartitionIfOwned(ptr stqueue.PointerKey, partID partition.PartitionID) bool {
	g.ptrPartMu.Lock()
	var deleted bool
	if cur, ok := g.ptrToPart[ptr]; ok && cur == partID {
		delete(g.ptrToPart, ptr)
		deleted = true
		if len(g.ptrToPart) == 0 {
			g.ptrToPart = make(map[stqueue.PointerKey]partition.PartitionID)
		}
	}
	g.ptrPartMu.Unlock()
	return deleted
}

func (g *QueueGroup) purgePointerPartitionsFor(partID partition.PartitionID) []stqueue.PointerKey {
	g.ptrPartMu.Lock()
	var evicted []stqueue.PointerKey
	for ptr, pid := range g.ptrToPart {
		if pid == partID {
			evicted = append(evicted, ptr)
			delete(g.ptrToPart, ptr)
		}
	}
	if len(g.ptrToPart) == 0 && len(evicted) > 0 {
		g.ptrToPart = make(map[stqueue.PointerKey]partition.PartitionID)
	}
	g.ptrPartMu.Unlock()
	return evicted
}

func (g *QueueGroup) clearPtrToPart() {
	g.ptrPartMu.Lock()
	if len(g.ptrToPart) > 0 {
		g.ptrToPart = make(map[stqueue.PointerKey]partition.PartitionID)
	}
	g.ptrPartMu.Unlock()
}

func (g *QueueGroup) evictPartitionFromReadyHub(partID partition.PartitionID, part *queueGroupPartition) {
	if g == nil {
		return
	}
	var evicted []stqueue.PointerKey
	if part != nil && g.rt != nil && !g.rt.Closed() {
		_ = g.rt.WithEngine(func(shard.Engine) error {
			if !part.Retired.Load() && part.qv2 != nil {
				for _, ps := range part.qv2.ListPointers(stqueue.ScopePath{}, 0) {
					evicted = append(evicted, ps.Pointer)
				}
			}
			return nil
		})
	}
	g.evictPartitionPointersAndWakeHub(partID, evicted, part)
}

// evictPartitionFromReadyHubDirect is used from applyControlEntryToEngine
// (already executing inside applyUpTo under RuntimeApply) so it does not
// re-enter g.rt.WithEngine.
func (g *QueueGroup) evictPartitionFromReadyHubDirect(partID partition.PartitionID, part *queueGroupPartition) {
	if g == nil {
		return
	}
	var evicted []stqueue.PointerKey
	if part != nil && !part.Retired.Load() && part.qv2 != nil {
		for _, ps := range part.qv2.ListPointers(stqueue.ScopePath{}, 0) {
			evicted = append(evicted, ps.Pointer)
		}
	}
	g.evictPartitionPointersAndWakeHub(partID, evicted, part)
}

func (g *QueueGroup) evictPartitionPointersAndWakeHub(partID partition.PartitionID, evicted []stqueue.PointerKey, part *queueGroupPartition) {
	// Serialize ptrToPart purge + ReadyHub.EvictPointers under readyPublishMu
	// so racing publishers that passed isActiveForReady() before freeze/reclaim/
	// deactivation either finish before we purge+evict or observe !isActiveForReady()
	// after we unlock. Always call EvictPointers (even if empty) so syncGen bumps.
	func() {
		g.readyPublishMu.Lock()
		defer g.readyPublishMu.Unlock()
		purged := g.purgePointerPartitionsFor(partID)
		if g.readyHub == nil {
			return
		}
		var unique []stqueue.PointerKey
		total := len(evicted) + len(purged)
		if total > 0 {
			seen := make(map[stqueue.PointerKey]struct{}, total)
			unique = make([]stqueue.PointerKey, 0, total)
			for _, ptr := range evicted {
				if _, dup := seen[ptr]; !dup {
					seen[ptr] = struct{}{}
					unique = append(unique, ptr)
				}
			}
			for _, ptr := range purged {
				if _, dup := seen[ptr]; !dup {
					seen[ptr] = struct{}{}
					unique = append(unique, ptr)
				}
			}
		}
		g.readyHub.EvictPointers(unique)
	}()
	if g.readyHub != nil {
		g.readyHub.WakeAll()
	}
	if part != nil {
		part.signalWake()
	}
}

func (g *QueueGroup) lookupPointerPartition(ptr stqueue.PointerKey) (partition.PartitionID, bool) {
	g.ptrPartMu.RLock()
	pid, ok := g.ptrToPart[ptr]
	g.ptrPartMu.RUnlock()
	return pid, ok
}

func (g *QueueGroup) beginNonceFlight(key queueengine.ClaimWorkNonceKey) (<-chan struct{}, bool) {
	g.nonceFlightMu.Lock()
	defer g.nonceFlightMu.Unlock()
	if ch, busy := g.nonceFlight[key]; busy {
		return ch, false
	}
	if g.nonceFlight == nil {
		g.nonceFlight = make(map[queueengine.ClaimWorkNonceKey]chan struct{})
	}
	g.nonceFlight[key] = make(chan struct{})
	return nil, true
}

func (g *QueueGroup) finishNonceFlight(key queueengine.ClaimWorkNonceKey) {
	g.nonceFlightMu.Lock()
	ch, ok := g.nonceFlight[key]
	if ok {
		delete(g.nonceFlight, key)
	}
	g.nonceFlightMu.Unlock()
	if ok {
		close(ch)
	}
}

func (g *QueueGroup) lookupClaimReplayAcrossActivePartitions(
	key queueengine.ClaimWorkNonceKey,
	nowMS int64,
) (partition.PartitionID, stqueue.ClaimWorkResp, bool) {
	if g == nil || g.rt == nil || g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
		return 0, stqueue.ClaimWorkResp{}, false
	}
	for _, p := range g.sortedPartitionsSnapshot() {
		ep, active := p.activePrimaryEpoch()
		if !active {
			continue
		}
		part, tok, err := g.PartitionForAccess(p.PartID, ep, true)
		if err != nil {
			continue
		}
		part.claimReplayMu.RLock()
		cr := part.claimReplay
		part.claimReplayMu.RUnlock()
		if cr == nil {
			continue
		}
		// a clear changes gen, so a response read before the clear is refused.
		gen := cr.Gen()
		cached, hit := cr.Lookup(key, nowMS)
		if !hit || cr.Gen() != gen || !claimReplayMatchesEpoch(cached, ep) {
			continue
		}
		if part.CheckReadStillValid(tok) != nil || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
			continue
		}
		return p.PartID, cached, true
	}
	return 0, stqueue.ClaimWorkResp{}, false
}

// FenceCh returns a channel closed while this QueueGroup's runtime is fenced or closed.
func (g *QueueGroup) FenceCh() <-chan struct{} {
	if g == nil || g.rt == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return g.rt.FenceCh()
}

// ClaimWorkReplayForPartition returns the primary-local ClaimWork nonce replay
// cache scoped to partID (or nil if partID is not mounted).
func (g *QueueGroup) ClaimWorkReplayForPartition(partID partition.PartitionID) *queueengine.ClaimWorkReplayCache {
	if g == nil || !partID.Valid() {
		return nil
	}
	p := g.partition(partID)
	if p == nil {
		return nil
	}
	return p.ensureClaimReplay(g.markDirty)
}

// ClaimWorkReplay returns the primary-local ClaimWork nonce replay cache for
// the group's primary active partition, if any.
func (g *QueueGroup) ClaimWorkReplay() *queueengine.ClaimWorkReplayCache {
	if g == nil {
		return nil
	}
	if pid, _, ok := g.PrimaryPartitionIDForGroup(); ok {
		return g.ClaimWorkReplayForPartition(pid)
	}
	return nil
}

// PrimaryPartitionIDs returns sorted IDs of all active, CP-activated,
// non-frozen, non-reclaimed partitions when this QueueGroup is an unfenced primary.
func (g *QueueGroup) PrimaryPartitionIDs() []partition.PartitionID {
	if g == nil || g.rt == nil || g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
		return nil
	}
	parts := g.sortedPartitionsSnapshot()
	out := make([]partition.PartitionID, 0, len(parts))
	for _, p := range parts {
		if _, ok := p.activePrimaryEpoch(); ok {
			out = append(out, p.PartID)
		}
	}
	return out
}

// PrimaryPartitionIDForGroup returns the primary active partition and its
// OwnershipEpoch for this QueueGroup (preferring PartitionID(GroupID) when
// active, otherwise the lowest active PartitionID).
func (g *QueueGroup) PrimaryPartitionIDForGroup() (partition.PartitionID, partition.OwnershipEpoch, bool) {
	if g == nil || g.rt == nil || g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
		return 0, 0, false
	}
	prefID := partition.PartitionID(g.groupID)
	if prefID.Valid() {
		if p := g.partition(prefID); p != nil {
			if ep, ok := p.activePrimaryEpoch(); ok {
				return p.PartID, ep, true
			}
		}
	}
	for _, p := range g.sortedPartitionsSnapshot() {
		if ep, ok := p.activePrimaryEpoch(); ok {
			return p.PartID, ep, true
		}
	}
	return 0, 0, false
}

// SyncReadyHub populates the group's ReadyHub from all active primary
// partitions' ReadyPointers() snapshots, flushing deferred applies first if needed.
// Safe to call after primary promotion, recovery, or partition activation.
func (g *QueueGroup) SyncReadyHub(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if g == nil || g.rt == nil || g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if g.readyHub == nil {
		return nil
	}
	if g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
		return nil
	}
	if g.deferEngineApply && g.rt.AppliedLSN() < g.rt.CommittedLSN() {
		if err := g.FlushPendingReplicatedContext(ctx); err != nil {
			return err
		}
	}

	g.syncHubMu.Lock()
	defer g.syncHubMu.Unlock()
	g.syncReadyHubCalls.Add(1)

	if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
		return nil
	}

	type partReadyBatch struct {
		partID partition.PartitionID
		part   *queueGroupPartition
		events []stqueue.ReadyEvent
	}
	collectActive := func(noteQIDs bool) ([]partReadyBatch, int, bool, bool, error) {
		var (
			batches         []partReadyBatch
			total           int
			still           bool
			hasFutureParked bool
		)
		var nowMS int64
		if g.clock != nil {
			nowMS = g.clock.NowMS()
		}
		err := g.rt.WithEngine(func(shard.Engine) error {
			if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
				return nil
			}
			still = true
			parts := g.sortedPartitionsSnapshot()
			batches = make([]partReadyBatch, 0, len(parts))
			for _, p := range parts {
				if !p.isActiveForReady() || p.qv2 == nil {
					continue
				}
				evs := p.qv2.ReadyPointers()
				if g.clock != nil {
					expParked, futureParked := p.qv2.ExpiredParkedReadyEvents(nowMS)
					if len(expParked) > 0 {
						evs = append(evs, expParked...)
					}
					if futureParked {
						hasFutureParked = true
					}
				}
				if len(evs) == 0 {
					continue
				}
				if noteQIDs {
					p.noteMissingQueueIDPointers(evs)
				}
				batches = append(batches, partReadyBatch{partID: p.PartID, part: p, events: evs})
				total += len(evs)
			}
			return nil
		})
		return batches, total, still, hasFutureParked, err
	}

	flattenBatches := func(batches []partReadyBatch, total int) []stqueue.ReadyEvent {
		if len(batches) == 0 || total == 0 {
			return nil
		}
		if len(batches) == 1 {
			return batches[0].events
		}
		all := make([]stqueue.ReadyEvent, 0, total)
		for _, b := range batches {
			all = append(all, b.events...)
		}
		return all
	}

	genBefore := g.readyNotifyGen.Load()
	batches, _, stillPrimary, hasFutureParked, err := collectActive(true)
	if err != nil {
		return mapQueueGroupErr(err)
	}
	if !stillPrimary {
		return nil
	}

	done := func() bool {
		g.readyPublishMu.Lock()
		defer g.readyPublishMu.Unlock()
		if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
			return true
		}
		activeBatches := make([]partReadyBatch, 0, len(batches))
		activeTotal := 0
		for _, b := range batches {
			if !b.part.isActiveForReady() {
				continue
			}
			activeBatches = append(activeBatches, b)
			activeTotal += len(b.events)
		}

		if !g.ownsReadyHub {
			// Shared ReadyHub: merge non-destructively so sibling groups sharing
			// the hub never have their ready pointers wiped.
			for _, b := range activeBatches {
				for _, ev := range b.events {
					if g.readyHub.OnReadyEventApplied(ev) {
						g.notePointerPartition(ev.Pointer, b.partID)
					}
				}
			}
			if hasFutureParked {
				g.readyHub.NotifyExternalReady()
			}
			return true
		}

		allEvents := flattenBatches(activeBatches, activeTotal)
		var present map[stqueue.PointerKey]struct{}
		func() {
			g.readyHub.SetResyncing(true)
			defer g.readyHub.SetResyncing(false)
			present = g.readyHub.SyncReadyReturningPresent(allEvents)
		}()
		g.clearPtrToPart()
		if len(present) > 0 {
			for _, b := range activeBatches {
				g.notePointerPartitionsIfPresent(b.partID, b.events, present)
			}
		}
		if hasFutureParked {
			g.readyHub.NotifyExternalReady()
		}
		return false
	}()
	if done {
		return nil
	}

	// Re-merge if any live OnPointerReady raced with the snapshot pass so
	// concurrent enqueues are never dropped by SyncReady. When the hub is
	// already saturated, avoid a second full O(N) replay and notify external
	// overflow probes instead.
	if g.readyNotifyGen.Load() != genBefore {
		if g.readyHub.IsOverflowed() {
			g.readyHub.NotifyExternalReady()
			if g.readyHub.NeedsRotateProbe() {
				g.ProbeOverflowIntoHub(ctx, g.clock.NowMS(), 0, true)
			}
			return nil
		}
		deltaBatches, _, stillDelta, _, derr := collectActive(false)
		if derr != nil {
			return mapQueueGroupErr(derr)
		}
		if stillDelta {
			func() {
				g.readyPublishMu.Lock()
				defer g.readyPublishMu.Unlock()
				if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
					return
				}
				for _, b := range deltaBatches {
					if !b.part.isActiveForReady() {
						continue
					}
					for _, ev := range b.events {
						if g.readyHub.IsOverflowed() {
							g.readyHub.NotifyExternalReady()
							return
						}
						if g.readyHub.OnReadyEventApplied(ev) {
							g.notePointerPartition(ev.Pointer, b.partID)
						}
					}
				}
			}()
		}
	}
	return nil
}

func (g *QueueGroup) syncPartitionReadyIntoHub(part *queueGroupPartition) {
	if g == nil || g.readyHub == nil || part == nil || g.rt == nil || g.rt.Closed() {
		return
	}
	if g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
		return
	}
	var nowMS int64
	if g.clock != nil {
		nowMS = g.clock.NowMS()
	}
	var events []stqueue.ReadyEvent
	var hasFutureParked bool
	err := g.rt.WithEngine(func(shard.Engine) error {
		if !part.isActiveForReady() || part.qv2 == nil {
			return nil
		}
		events = part.qv2.ReadyPointers()
		if g.clock != nil {
			expParked, futureParked := part.qv2.ExpiredParkedReadyEvents(nowMS)
			if len(expParked) > 0 {
				events = append(events, expParked...)
			}
			hasFutureParked = futureParked
		}
		return nil
	})
	if err != nil {
		return
	}
	if len(events) == 0 && !hasFutureParked {
		return
	}
	published := func() bool {
		g.readyPublishMu.Lock()
		defer g.readyPublishMu.Unlock()
		if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary || !part.isActiveForReady() {
			return false
		}
		// Always bump readyNotifyGen when events exist (even if currently
		// cap-rejected into overflow) so a concurrent SyncReadyHub never skips
		// its delta merge after resetting overflowed.
		if len(events) > 0 {
			g.readyNotifyGen.Add(1)
		}
		for _, ev := range events {
			if g.readyHub.OnReadyEventApplied(ev) {
				g.notePointerPartition(ev.Pointer, part.PartID)
			}
		}
		if hasFutureParked {
			g.readyHub.NotifyExternalReady()
		}
		return true
	}()
	if published {
		part.signalWake()
	}
}

func (g *QueueGroup) evictPausedPointersFromHub(part *queueGroupPartition) {
	if g == nil || g.readyHub == nil || part == nil || g.rt == nil || g.rt.Closed() {
		return
	}
	var pausedPtrs []stqueue.PointerKey
	err := g.rt.WithEngine(func(shard.Engine) error {
		if part.Retired.Load() || part.qv2 == nil {
			return nil
		}
		for _, ps := range part.qv2.ListPointers(stqueue.ScopePath{}, 0) {
			if ps.Paused {
				pausedPtrs = append(pausedPtrs, ps.Pointer)
			}
		}
		return nil
	})
	if err != nil {
		return
	}
	for _, ptr := range pausedPtrs {
		g.reconcileDirectPointerAuthoritative(part, ptr)
	}
}

// -----------------------------------------------------------------------------
// Epoch-Fenced Primary Mutating RPCs
// -----------------------------------------------------------------------------

type queueLocalPartitionState uint8

const (
	queueLocalPartUnknown queueLocalPartitionState = iota
	queueLocalPartActive
	queueLocalPartFrozen
	queueLocalPartReclaimed
	queueLocalPartInactive
)

type queueLocalPartitionInfo struct {
	state          queueLocalPartitionState
	localEpoch     partition.OwnershipEpoch
	reclaimedBelow partition.OwnershipEpoch
}

func (g *QueueGroup) localPartitionInfo(partID partition.PartitionID) queueLocalPartitionInfo {
	if g == nil || !partID.Valid() {
		return queueLocalPartitionInfo{state: queueLocalPartUnknown}
	}
	reclaimedBelow := g.meta.ReclaimedBelowFor(partID)
	part := g.partition(partID)
	if part == nil {
		if reclaimedBelow.Valid() {
			return queueLocalPartitionInfo{
				state:          queueLocalPartReclaimed,
				reclaimedBelow: reclaimedBelow,
			}
		}
		return queueLocalPartitionInfo{state: queueLocalPartUnknown}
	}
	part.Mu.RLock()
	defer part.Mu.RUnlock()
	if part.Retired.Load() || part.Reclaimed || part.ReclaimFencing {
		return queueLocalPartitionInfo{
			state:          queueLocalPartReclaimed,
			localEpoch:     part.LocalEpoch,
			reclaimedBelow: reclaimedBelow,
		}
	}
	if part.FreezeFencing || part.Frozen {
		return queueLocalPartitionInfo{
			state:          queueLocalPartFrozen,
			localEpoch:     part.LocalEpoch,
			reclaimedBelow: reclaimedBelow,
		}
	}
	if part.Active && part.LocalEpoch.Valid() && part.CPActivatedEpoch >= part.LocalEpoch {
		return queueLocalPartitionInfo{
			state:          queueLocalPartActive,
			localEpoch:     part.LocalEpoch,
			reclaimedBelow: reclaimedBelow,
		}
	}
	return queueLocalPartitionInfo{
		state:          queueLocalPartInactive,
		localEpoch:     part.LocalEpoch,
		reclaimedBelow: reclaimedBelow,
	}
}

// ConfirmLeaseBatch confirms multiple primary-local provisional reservations
// (and optionally parks one pointer) in a single replicated WAL batch.
func (g *QueueGroup) ConfirmLeaseBatch(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	req stqueue.ConfirmLeaseBatchReq,
) (stqueue.ConfirmLeaseBatchResp, error) {
	part, err := g.preparePrimaryWrite(ctx, partID, reqEpoch)
	if err != nil {
		return stqueue.ConfirmLeaseBatchResp{}, err
	}
	defer part.EndWrite()

	curEpoch := part.qv2.OwnershipEpoch()
	hasLogical := false
	for i := range req.Items {
		if hasLogicalLeaseToken(req.Items[i].LogicalToken) {
			hasLogical = true
			if verr := req.Items[i].LogicalToken.ValidateForPartition(partID, curEpoch); verr != nil {
				if errors.Is(verr, partition.ErrFutureOwnershipEpoch) {
					return stqueue.ConfirmLeaseBatchResp{}, partgroup.MapEpochErr(verr)
				}
			}
		}
	}

	if g.deferEngineApply && g.needsFlushForPartition(part.PartID) {
		for i := range req.Items {
			rawTok := req.Items[i].LeaseToken
			if hasLogicalLeaseToken(req.Items[i].LogicalToken) {
				rawTok = req.Items[i].LogicalToken.Token
			}
			if _, _, _, _, ok := part.qv2.ResolveLeaseToken(req.Items[i].ItemIDHash, rawTok); !ok {
				if ferr := g.FlushPendingReplicatedContext(ctx); ferr != nil {
					return stqueue.ConfirmLeaseBatchResp{}, ferr
				}
				break
			}
		}
	}

	if !hasLogical {
		return part.qv2.ConfirmLeaseBatch(ctx, req)
	}

	results := make([]stqueue.ConfirmLeaseItemResult, len(req.Items))
	validItems := make([]stqueue.ConfirmLeaseReq, 0, len(req.Items))
	validIdx := make([]int, 0, len(req.Items))
	for i := range req.Items {
		it := req.Items[i]
		if hasLogicalLeaseToken(it.LogicalToken) {
			if verr := it.LogicalToken.ValidateForPartition(partID, curEpoch); verr != nil {
				if errors.Is(verr, partition.ErrFutureOwnershipEpoch) {
					return stqueue.ConfirmLeaseBatchResp{}, partgroup.MapEpochErr(verr)
				}
				results[i].Err = verr
				continue
			}
			if resolved, _, _, _, ok := part.qv2.ResolveLeaseToken(it.ItemIDHash, it.LogicalToken.Token); ok {
				if resolved.PartitionID != it.LogicalToken.PartitionID || resolved.OwnershipEpoch != it.LogicalToken.OwnershipEpoch {
					results[i].Err = stqueue.ErrInvalidLease
					continue
				}
			}
			it.LeaseToken = it.LogicalToken.Token
		}
		validIdx = append(validIdx, i)
		validItems = append(validItems, it)
	}
	if len(validItems) == 0 && req.Park == nil {
		return stqueue.ConfirmLeaseBatchResp{Results: results}, nil
	}
	subResp, err := part.qv2.ConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{
		Items: validItems,
		Park:  req.Park,
	})
	if err != nil {
		return stqueue.ConfirmLeaseBatchResp{}, err
	}
	for j, origIdx := range validIdx {
		if j < len(subResp.Results) {
			results[origIdx] = subResp.Results[j]
		}
	}
	return stqueue.ConfirmLeaseBatchResp{Results: results}, nil
}

// AckLeaseBatch permanently acknowledges and removes multiple active confirmed
// leases in a single replicated WAL batch on partID.
func (g *QueueGroup) AckLeaseBatch(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	req stqueue.AckLeaseBatchReq,
) (stqueue.AckLeaseBatchResp, error) {
	part, err := g.preparePrimaryWrite(ctx, partID, reqEpoch)
	if err != nil {
		return stqueue.AckLeaseBatchResp{}, err
	}
	defer part.EndWrite()

	curEpoch := part.qv2.OwnershipEpoch()
	hasLogical := false
	for i := range req.Items {
		if hasLogicalLeaseToken(req.Items[i].LogicalToken) {
			hasLogical = true
			if verr := req.Items[i].LogicalToken.ValidateForPartition(partID, curEpoch); verr != nil {
				if errors.Is(verr, partition.ErrFutureOwnershipEpoch) {
					return stqueue.AckLeaseBatchResp{}, partgroup.MapEpochErr(verr)
				}
			}
		}
	}

	if g.deferEngineApply && g.needsFlushForPartition(part.PartID) {
		for i := range req.Items {
			rawTok := req.Items[i].LeaseToken
			if hasLogicalLeaseToken(req.Items[i].LogicalToken) {
				rawTok = req.Items[i].LogicalToken.Token
			}
			if _, _, _, _, ok := part.qv2.ResolveLeaseToken(req.Items[i].ItemIDHash, rawTok); !ok {
				if ferr := g.FlushPendingReplicatedContext(ctx); ferr != nil {
					return stqueue.AckLeaseBatchResp{}, ferr
				}
				break
			}
		}
	}

	if !hasLogical {
		return part.qv2.AckLeaseBatch(ctx, req)
	}

	results := make([]stqueue.AckLeaseItemResult, len(req.Items))
	validItems := make([]stqueue.AckLeaseReq, 0, len(req.Items))
	validIdx := make([]int, 0, len(req.Items))
	for i := range req.Items {
		it := req.Items[i]
		if hasLogicalLeaseToken(it.LogicalToken) {
			if verr := it.LogicalToken.ValidateForPartition(partID, curEpoch); verr != nil {
				if errors.Is(verr, partition.ErrFutureOwnershipEpoch) {
					return stqueue.AckLeaseBatchResp{}, partgroup.MapEpochErr(verr)
				}
				results[i].Err = verr
				continue
			}
			if resolved, _, _, _, ok := part.qv2.ResolveLeaseToken(it.ItemIDHash, it.LogicalToken.Token); ok {
				if resolved.PartitionID != it.LogicalToken.PartitionID || resolved.OwnershipEpoch != it.LogicalToken.OwnershipEpoch {
					results[i].Err = stqueue.ErrInvalidLease
					continue
				}
			}
			it.LeaseToken = it.LogicalToken.Token
		}
		validIdx = append(validIdx, i)
		validItems = append(validItems, it)
	}
	if len(validItems) == 0 {
		return stqueue.AckLeaseBatchResp{Results: results}, nil
	}
	subResp, err := part.qv2.AckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{Items: validItems})
	if err != nil {
		return stqueue.AckLeaseBatchResp{}, err
	}
	for j, origIdx := range validIdx {
		if j < len(subResp.Results) {
			results[origIdx] = subResp.Results[j]
		}
	}
	return stqueue.AckLeaseBatchResp{Results: results}, nil
}

// UnclaimAndPark atomically releases provisional reservations and/or unclaims
// confirmed leases back to req.Pointer and optionally parks req.Pointer.
func (g *QueueGroup) UnclaimAndPark(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	req stqueue.UnclaimAndParkReq,
) error {
	part, err := g.preparePrimaryWrite(ctx, partID, reqEpoch)
	if err != nil {
		return err
	}
	defer part.EndWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return err
	}
	curEpoch := part.qv2.OwnershipEpoch()
	hasLogical := false
	for i := range req.Items {
		if hasLogicalLeaseToken(req.Items[i].LogicalToken) {
			hasLogical = true
			break
		}
	}
	if hasLogical {
		itemsCopy := make([]stqueue.AckLeaseReq, len(req.Items))
		for i := range req.Items {
			it := req.Items[i]
			if hasLogicalLeaseToken(it.LogicalToken) {
				if verr := it.LogicalToken.ValidateForPartition(partID, curEpoch); verr != nil {
					return partgroup.MapEpochErr(verr)
				}
				if resolved, _, _, _, ok := part.qv2.ResolveLeaseToken(it.ItemIDHash, it.LogicalToken.Token); ok {
					if resolved.PartitionID != it.LogicalToken.PartitionID || resolved.OwnershipEpoch != it.LogicalToken.OwnershipEpoch {
						return stqueue.ErrInvalidLease
					}
				}
				it.LeaseToken = it.LogicalToken.Token
			}
			itemsCopy[i] = it
		}
		req.Items = itemsCopy
	}
	return part.qv2.UnclaimAndPark(ctx, req)
}

// CancelPointer cancels all hot, cold, provisional, and in-progress items on
// ptr and records a replicated pointer cancel tombstone on partID.
func (g *QueueGroup) CancelPointer(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	ptr stqueue.PointerKey,
) error {
	part, err := g.preparePrimaryWrite(ctx, partID, reqEpoch)
	if err != nil {
		return err
	}
	defer part.EndWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return err
	}
	return part.qv2.CancelPointer(ctx, ptr)
}

// MutateItemByID deletes or updates (NewAtMS, ResetAttempt) an item by
// ItemIDHash across hot, cold, and in-progress tiers on partID.
func (g *QueueGroup) MutateItemByID(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	req stqueue.MutateItemByIDReq,
) error {
	part, err := g.preparePrimaryWrite(ctx, partID, reqEpoch)
	if err != nil {
		return err
	}
	defer part.EndWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return err
	}
	return part.qv2.MutateItemByID(ctx, req)
}

// ReleaseSingleton atomically releases a scoped singleton lock on partID.
func (g *QueueGroup) ReleaseSingleton(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	req stqueue.ReleaseSingletonReq,
) ([16]byte, bool, error) {
	part, err := g.preparePrimaryWrite(ctx, partID, reqEpoch)
	if err != nil {
		return [16]byte{}, false, err
	}
	defer part.EndWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return [16]byte{}, false, err
	}
	return part.qv2.ReleaseSingleton(ctx, req)
}

// -----------------------------------------------------------------------------
// Epoch-Fenced Linearizable Read, Inspection & Stats RPCs
// -----------------------------------------------------------------------------

func (g *QueueGroup) withLinearizableRead(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	fn func(part *queueGroupPartition) error,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	part, tok, err := g.preparePrimaryRead(ctx, partID, reqEpoch)
	if err != nil {
		return err
	}
	if g.deferEngineApply {
		if err := g.FlushPendingReplicatedContext(ctx); err != nil {
			return err
		}
	}
	fnErr := g.rt.WithEngine(func(shard.Engine) error {
		if part.Retired.Load() || part.qv2 == nil {
			return engine.ErrFenced
		}
		return fn(part)
	})
	if fnErr != nil && ctx.Err() != nil && (errors.Is(fnErr, context.Canceled) || errors.Is(fnErr, context.DeadlineExceeded)) {
		return contextCauseOrErr(ctx)
	}
	// Evaluate fencing, step-down, and partition lifecycle validity before
	// surfacing non-ctx fnErr so reads racing with freeze/reclaim/step-down
	// never misreport ErrNotFound or ErrClosed.
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if g.rt.Fenced() || g.rt.Wiping() {
		return engine.ErrFenced
	}
	if g.Role() != queueengine.RolePrimary {
		return queueengine.ErrNotPrimary
	}
	if verr := part.CheckReadStillValid(tok); verr != nil {
		return verr
	}
	if fnErr != nil {
		return mapQueueGroupErr(g.observeColdErr(fnErr))
	}
	return nil
}

// PromoteDueColdPointers incrementally scans ONLY cold eligibility entries with
// AtMS <= nowMS across active primary partitions and pushes newly due pointers
// into ReadyHub. When zero cold entries are due, it performs an O(1) seek with
// zero full-queue walks and zero ReadyHub resets.
func (g *QueueGroup) PromoteDueColdPointers(ctx context.Context, nowMS int64) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, contextCauseOrErr(ctx)
	}
	if g == nil || g.rt == nil || g.rt.Closed() {
		return 0, engine.ErrEngineClosed
	}
	if g.readyHub == nil || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
		return 0, nil
	}
	if nowMS <= 0 {
		nowMS = g.clock.NowMS()
	}

	startSyncGen := g.readyHub.SyncGen()

	type duePush struct {
		partID partition.PartitionID
		part   *queueGroupPartition
		ev     stqueue.ReadyEvent
	}
	var (
		pushes   []duePush
		firstErr error
	)
	err := g.rt.WithEngine(func(shard.Engine) error {
		if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
			return nil
		}
		for _, p := range g.sortedPartitionsSnapshot() {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !p.isActiveForReady() || p.qv2 == nil || p.coldStore == nil {
				continue
			}
			p.qidPtrMu.RLock()
			hasCursor := p.coldPromoteHasCursor
			curAt := p.coldPromoteCursorAt
			curQID := p.coldPromoteCursorQID
			p.qidPtrMu.RUnlock()

			seenQID := make(map[uint64]struct{})
			rawScanned := 0
			partUnique := 0
			wrapped := false
			cursorDirty := false

			for rawScanned < promoteDueColdMaxRawScan && partUnique < promoteDueColdBatchLimit {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				remRaw := min(promoteDueColdBatchLimit, promoteDueColdMaxRawScan-rawScanned)
				eligs, serr := p.coldStore.ScanDueEligibilityAfter(ctx, curAt, curQID, hasCursor, nowMS, remRaw)
				if serr == nil && hasCursor && len(eligs) == 0 && !wrapped {
					// Reached the end of the due range on the previous tick; wrap around
					// immediately so earlier due pointers are not delayed an extra tick.
					wrapped = true
					hasCursor = false
					curAt = 0
					curQID = 0
					cursorDirty = true
					eligs, serr = p.coldStore.ScanDueEligibilityAfter(ctx, 0, 0, false, nowMS, remRaw)
				}
				if serr != nil {
					if !errors.Is(serr, coldlog.ErrClosed) {
						g.observeColdErr(serr)
						if firstErr == nil {
							firstErr = serr
						}
					}
					break
				}
				if len(eligs) == 0 {
					hasCursor = false
					curAt = 0
					curQID = 0
					cursorDirty = true
					break
				}
				rawScanned += len(eligs)
				cursorDirty = true
				hitUniqueCap := false
				for _, e := range eligs {
					curAt = e.AtMS
					curQID = e.QueueID
					hasCursor = true
					if _, dup := seenQID[e.QueueID]; dup {
						continue
					}
					seenQID[e.QueueID] = struct{}{}

					ptr, ok := p.lookupPointerByQueueID(e.QueueID)
					lookedUpFresh := false
					if !ok {
						if lookedUp, lok := p.qv2.LookupPointerByQueueID(e.QueueID); lok {
							ptr, ok = lookedUp, true
							lookedUpFresh = true
						}
					}
					if !ok {
						continue
					}
					ev, okEv := p.qv2.PointerReadinessEvent(ptr)
					if !okEv {
						continue
					}
					if ev.Kind == stqueue.ReadyEventEmpty {
						if _, exists := p.qv2.LookupQueueID(ptr); !exists {
							p.deleteQueueIDPointer(ptr)
							continue
						}
						if lookedUpFresh {
							p.noteQueueIDPointer(e.QueueID, ptr)
						}
						continue
					}
					if lookedUpFresh {
						p.noteQueueIDPointer(e.QueueID, ptr)
					}
					if ev.Kind != stqueue.ReadyEventReady || ev.AwaitingConfirm || ev.Count <= 0 {
						continue
					}
					if ev.MinAtMS == 0 && e.AtMS > 0 {
						ev.MinAtMS = e.AtMS
					}
					pushes = append(pushes, duePush{
						partID: p.PartID,
						part:   p,
						ev:     ev,
					})
					partUnique++
					if partUnique >= promoteDueColdBatchLimit {
						hitUniqueCap = true
						break
					}
				}
				if hitUniqueCap {
					break
				}
				if len(eligs) < remRaw {
					hasCursor = false
					curAt = 0
					curQID = 0
					break
				}
			}
			if cursorDirty {
				p.qidPtrMu.Lock()
				p.coldPromoteHasCursor = hasCursor
				p.coldPromoteCursorAt = curAt
				p.coldPromoteCursorQID = curQID
				p.qidPtrMu.Unlock()
			}
		}
		return nil
	})
	if err != nil {
		return 0, mapQueueGroupErr(g.observeColdErr(err))
	}
	if len(pushes) == 0 {
		return 0, firstErr
	}

	var promoted int
	var wokenParts map[*queueGroupPartition]struct{}
	func() {
		g.readyPublishMu.Lock()
		defer g.readyPublishMu.Unlock()
		if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary ||
			g.readyHub.SyncGen() != startSyncGen {
			return
		}
		partActive := make(map[*queueGroupPartition]bool, 4)
		activePushes := make([]duePush, 0, len(pushes))
		pushByPtr := make(map[stqueue.PointerKey]duePush, len(pushes))
		for _, push := range pushes {
			ok, seen := partActive[push.part]
			if !seen {
				ok = push.part.isActiveForReady()
				partActive[push.part] = ok
			}
			if !ok {
				continue
			}
			activePushes = append(activePushes, push)
			pushByPtr[push.ev.Pointer] = push
		}
		if len(activePushes) == 0 {
			return
		}

		wokenParts = make(map[*queueGroupPartition]struct{}, len(partActive))
		if g.readyHub.IsOverflowed() {
			events := make([]stqueue.ReadyEvent, len(activePushes))
			for i, push := range activePushes {
				events[i] = push.ev
			}
			seeded, accepted := g.readyHub.SeedOverflowReadyAtSyncGen(events, true, nowMS, startSyncGen)
			if len(accepted) > 0 {
				g.readyNotifyGen.Add(1)
				for _, ptr := range accepted {
					if push, ok := pushByPtr[ptr]; ok {
						g.notePointerPartition(ptr, push.partID)
						wokenParts[push.part] = struct{}{}
					}
				}
			}
			promoted = seeded
			return
		}
		var single [1]stqueue.ReadyEvent
		for i, push := range activePushes {
			if g.readyHub.SyncGen() != startSyncGen {
				break
			}
			if g.readyHub.IsOverflowed() {
				rem := make([]stqueue.ReadyEvent, len(activePushes)-i)
				for j, rp := range activePushes[i:] {
					rem[j] = rp.ev
				}
				seeded, accepted := g.readyHub.SeedOverflowReadyAtSyncGen(rem, true, nowMS, startSyncGen)
				if len(accepted) > 0 {
					g.readyNotifyGen.Add(1)
					for _, ptr := range accepted {
						if rp, ok := pushByPtr[ptr]; ok {
							g.notePointerPartition(ptr, rp.partID)
							wokenParts[rp.part] = struct{}{}
						}
					}
				}
				promoted += seeded
				break
			}
			// Use SeedColdReadyAtSyncGen instead of unconditional OnReadyEvent so a
			// cold eligibility scan never raises an earlier hot minAtMS, never
			// clears AwaitingConfirm / transient deferrals set by a concurrent
			// claim, and never seeds across a SyncReady/step-down boundary.
			single[0] = push.ev
			seeded, accepted := g.readyHub.SeedColdReadyAtSyncGen(single[:], startSyncGen)
			if len(accepted) > 0 {
				g.readyNotifyGen.Add(1)
				for _, ptr := range accepted {
					g.notePointerPartition(ptr, push.partID)
				}
			}
			if seeded > 0 {
				g.readyHub.WakeOneIfDue(nowMS, 0, true)
			}
			wokenParts[push.part] = struct{}{}
			promoted++
		}
	}()
	for p := range wokenParts {
		p.signalWake()
	}
	return promoted, firstErr
}

// QueueLatencySnapshot aggregates rolling job wait and execution latency
// histograms across all active primary partitions in this QueueGroup.
func (g *QueueGroup) QueueLatencySnapshot(nowMS int64, scope stqueue.ScopePath, level uint8) (QueueLatency, error) {
	if g == nil || g.rt == nil || g.rt.Closed() {
		return QueueLatency{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
		return QueueLatency{}, queueengine.ErrNotPrimary
	}
	if nowMS <= 0 {
		nowMS = g.clock.NowMS()
	}
	useScoped := level != 0
	if !useScoped && scope != (stqueue.ScopePath{}) {
		var zero16 [16]byte
		switch {
		case scope.L4 != zero16:
			level = stqueue.ScopeLevelL4
			useScoped = true
		case scope.L3 != zero16:
			level = stqueue.ScopeLevelL3
			useScoped = true
		case scope.L2 != zero16:
			level = stqueue.ScopeLevelL2
			useScoped = true
		case scope.L1 != zero16:
			level = stqueue.ScopeLevelL1
			useScoped = true
		}
	}
	var out QueueLatency
	err := g.rt.WithEngine(func(shard.Engine) error {
		for _, p := range g.sortedPartitionsSnapshot() {
			if !p.isActiveForReady() || p.qv2 == nil {
				continue
			}
			var (
				row     stqueue.ScopeLatency
				winSec  float64
				partial bool
			)
			if useScoped {
				row, winSec, partial = p.qv2.ScopeLatencySnapshot(nowMS, scope, level)
			} else {
				row, winSec, partial = p.qv2.QueueLatencySnapshot(nowMS)
			}
			out.Merge(QueueLatency{
				WindowSeconds:       winSec,
				Partial:             partial,
				SystemWait:          row.SystemWait,
				SojournWait:         row.SojournWait,
				QueueWait:           row.QueueWait,
				Execution:           row.Execution,
				OldestEligibleAgeMS: row.OldestEligibleAgeMS,
			})
		}
		return nil
	})
	if err != nil {
		return QueueLatency{}, mapQueueGroupErr(err)
	}
	if out.WindowSeconds <= 0 {
		out.WindowSeconds = 60.0
	}
	return out, nil
}

// Stats returns exact queue accounting and resource metrics for partID.
func (g *QueueGroup) Stats(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
) (stqueue.QueueStats, error) {
	var resp stqueue.QueueStats
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		resp = part.qv2.QueueStats()
		return nil
	})
	if err != nil {
		return stqueue.QueueStats{}, err
	}
	resp.OverlayBytes = g.OverlayBytes()
	return resp, nil
}

// IsScopePaused reports whether (level, scopeID) is currently paused on partID.
func (g *QueueGroup) IsScopePaused(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	level uint8,
	scopeID [16]byte,
) (bool, error) {
	var paused bool
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		paused = part.qv2.IsScopePaused(level, scopeID)
		return nil
	})
	if err != nil {
		return false, err
	}
	return paused, nil
}

// normalizeStoredItemClientLeaseToken reports the client-issued provisional
// lease token for confirmed in-progress leases that originated from a
// provisional claim. Wire callers (including ssqueue confirm-ambiguity
// recovery and LoadQueueItem) retain the ClaimBatch-issued token after
// ConfirmLease and match StoredItem.LeaseToken against it.
func normalizeStoredItemClientLeaseToken(qv2 *queueengine.Partition, item *stqueue.StoredItem) {
	if qv2 == nil || item == nil || !item.InProgress {
		return
	}
	if item.Provisional {
		if tok, _, _, _, ok := qv2.ResolveLeaseToken(item.ItemIDHash, item.LeaseToken); ok {
			item.LogicalToken = tok
		}
		return
	}
	if entry, ok := qv2.GetInProg(item.ItemIDHash); ok {
		item.LogicalToken = entry.Token
		if entry.ProvToken != 0 && entry.Token.Token == item.LeaseToken {
			item.LeaseToken = entry.ProvToken
			item.LogicalToken.Token = entry.ProvToken
		}
	}
}

// GetItem returns a point-in-time snapshot of one live item by itemIDHash on partID.
func (g *QueueGroup) GetItem(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	itemIDHash stqueue.ItemKey,
) (stqueue.StoredItem, error) {
	var item stqueue.StoredItem
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		var rerr error
		item, rerr = part.qv2.GetItem(ctx, itemIDHash)
		if rerr == nil {
			normalizeStoredItemClientLeaseToken(part.qv2, &item)
		}
		return rerr
	})
	if err != nil {
		return stqueue.StoredItem{}, err
	}
	return item, nil
}

// PeekPointer returns a non-destructive sorted slice of queued items for req.Pointer on partID.
func (g *QueueGroup) PeekPointer(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	req stqueue.PeekPointerReq,
) ([]stqueue.StoredItem, error) {
	var items []stqueue.StoredItem
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		var rerr error
		items, rerr = part.qv2.PeekPointer(ctx, req)
		if rerr == nil {
			for i := range items {
				normalizeStoredItemClientLeaseToken(part.qv2, &items[i])
			}
		}
		return rerr
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// ScopeStats aggregates per-scope queue counts on partID.
func (g *QueueGroup) ScopeStats(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	scope stqueue.ScopePath,
	level uint8,
) (stqueue.ScopeStatsResp, error) {
	var resp stqueue.ScopeStatsResp
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		resp = part.qv2.ScopeStats(scope, level)
		return nil
	})
	if err != nil {
		return stqueue.ScopeStatsResp{}, err
	}
	return resp, nil
}

// ListPointers returns summaries of active pointers matching (scope, level) on partID.
func (g *QueueGroup) ListPointers(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	scope stqueue.ScopePath,
	level uint8,
) ([]stqueue.PointerSummary, error) {
	var out []stqueue.PointerSummary
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		out = part.qv2.ListPointers(scope, level)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReadyPointers returns a snapshot of all ready, non-parked, non-paused pointers on partID.
func (g *QueueGroup) ReadyPointers(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
) ([]stqueue.ReadyEvent, error) {
	var out []stqueue.ReadyEvent
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		out = part.qv2.ReadyPointers()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ItemsByGroup returns all live tracked jobs for groupID on partID.
func (g *QueueGroup) ItemsByGroup(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	groupID [16]byte,
) (stqueue.ItemsByGroupResp, error) {
	var resp stqueue.ItemsByGroupResp
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		var rerr error
		resp, rerr = part.qv2.ItemsByGroup(ctx, groupID)
		return rerr
	})
	if err != nil {
		return stqueue.ItemsByGroupResp{}, err
	}
	return resp, nil
}

// InspectBucket returns a diagnostic snapshot of one active queue bucket on partID.
func (g *QueueGroup) InspectBucket(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	ptr stqueue.PointerKey,
) (stqueue.BucketInspection, bool, error) {
	var (
		resp  stqueue.BucketInspection
		found bool
	)
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		resp, found = part.qv2.InspectBucket(ptr)
		return nil
	})
	if err != nil {
		return stqueue.BucketInspection{}, false, err
	}
	return resp, found, nil
}

// InspectItem returns a diagnostic snapshot of one live item on partID.
func (g *QueueGroup) InspectItem(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	itemIDHash stqueue.ItemKey,
) (stqueue.ItemInspection, error) {
	var resp stqueue.ItemInspection
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		var rerr error
		resp, rerr = part.qv2.InspectItem(ctx, itemIDHash)
		if rerr == nil {
			normalizeStoredItemClientLeaseToken(part.qv2, &resp.Item)
		}
		return rerr
	})
	if err != nil {
		return stqueue.ItemInspection{}, err
	}
	return resp, nil
}

// GroupSketches returns a mergeable snapshot of DRAM observability sketches for groupScope on partID.
func (g *QueueGroup) GroupSketches(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	groupScope [16]byte,
) (stqueue.GroupSketchesSnapshot, bool, error) {
	var (
		snap  stqueue.GroupSketchesSnapshot
		found bool
	)
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		snap, found = part.qv2.GroupSketches(groupScope)
		return nil
	})
	if err != nil {
		return stqueue.GroupSketchesSnapshot{}, false, err
	}
	return snap, found, nil
}

// TelemetrySnapshot returns a mergeable Top-K, bucket ranking, and Little's Law snapshot on partID.
func (g *QueueGroup) TelemetrySnapshot(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	nowMS int64,
	opts stqueue.TopKOptions,
) (stqueue.TopKSnapshot, error) {
	var snap stqueue.TopKSnapshot
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		snap = part.qv2.TelemetrySnapshot(nowMS, opts)
		return nil
	})
	if err != nil {
		return stqueue.TopKSnapshot{}, err
	}
	return snap, nil
}

// ClientDeathStats returns a mergeable snapshot of per-client lease-expiry telemetry on partID.
func (g *QueueGroup) ClientDeathStats(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
) (stqueue.ClientDeathSnapshot, error) {
	var snap stqueue.ClientDeathSnapshot
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		snap = part.qv2.ClientDeathStats()
		return nil
	})
	if err != nil {
		return stqueue.ClientDeathSnapshot{}, err
	}
	return snap, nil
}

// GetSingletonRunID returns the GroupID that currently owns the singleton lock
// (scopeL4, keyHash) on partID, or (zero, false, nil) if not held.
func (g *QueueGroup) GetSingletonRunID(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	scopeL4, keyHash [16]byte,
) ([16]byte, bool, error) {
	var (
		gid   [16]byte
		found bool
	)
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		var rerr error
		gid, found, rerr = part.qv2.GetSingletonRunID(scopeL4, keyHash)
		return rerr
	})
	if err != nil {
		return [16]byte{}, false, err
	}
	return gid, found, nil
}

// InspectRun returns the exact WAL-tracked FinalizeOnEmpty / Singleton state of
// groupID under scopeL4 on partID.
func (g *QueueGroup) InspectRun(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	scopeL4, groupID [16]byte,
) (stqueue.InspectRunResp, error) {
	var resp stqueue.InspectRunResp
	err := g.withLinearizableRead(ctx, partID, reqEpoch, func(part *queueGroupPartition) error {
		resp = part.qv2.InspectRun(scopeL4, groupID)
		return nil
	})
	if err != nil {
		return stqueue.InspectRunResp{}, err
	}
	return resp, nil
}

// -----------------------------------------------------------------------------
// Observability & Resource Gate Helpers
// -----------------------------------------------------------------------------

// GroupStats aggregates queue accounting and resource metrics across all
// non-reclaimed active partitions hosted in this QueueGroup.
func (g *QueueGroup) GroupStats() stqueue.QueueStats {
	if g == nil || g.rt == nil || g.rt.Closed() {
		return stqueue.QueueStats{}
	}
	var agg stqueue.QueueStats
	_ = g.rt.WithEngine(func(shard.Engine) error {
		for _, p := range g.sortedPartitionsSnapshot() {
			if p.Retired.Load() || p.qv2 == nil {
				continue
			}
			p.Mu.RLock()
			active := !p.Reclaimed && !p.ReclaimFencing && p.Active && p.LocalEpoch.Valid() && p.CPActivatedEpoch >= p.LocalEpoch
			p.Mu.RUnlock()
			if !active {
				continue
			}
			st := p.qv2.QueueStats()
			agg.BacklogSize += st.BacklogSize
			agg.InProgCount += st.InProgCount
			agg.ReadyPointerCount += st.ReadyPointerCount
			agg.ParkedPointerCount += st.ParkedPointerCount
			agg.HotItemCount += st.HotItemCount
			agg.L0ItemCount += st.L0ItemCount
			agg.ColdItemCount += st.ColdItemCount
			agg.PendingFinalizeCount += st.PendingFinalizeCount
			agg.AllocatedHotChunks += st.AllocatedHotChunks
			agg.AllocatedHotBytes += st.AllocatedHotBytes
			agg.CanceledGroups += st.CanceledGroups
			agg.CanceledItems += st.CanceledItems
			agg.CanceledPointers += st.CanceledPointers
			agg.BulkCancelRules += st.BulkCancelRules
			agg.ScavengeDropped += st.ScavengeDropped
			if st.AdaptiveKHot > agg.AdaptiveKHot {
				agg.AdaptiveKHot = st.AdaptiveKHot
			}
		}
		return nil
	})
	if agg.AdaptiveKHot == 0 {
		if g.cfg.HotHeadMaxItems > 0 {
			agg.AdaptiveKHot = g.cfg.HotHeadMaxItems
		} else {
			agg.AdaptiveKHot = queueengine.DefaultHotHeadMaxItems
		}
	}
	agg.OverlayBytes = g.OverlayBytes()
	agg.CommittedLSN = g.CommittedLSN()
	agg.PersistedCommitLSN = g.PersistedCommitLSN()
	agg.AppliedLSN = g.AppliedLSN()
	if floor := g.WALReclaimFloor(); floor > 0 && floor-1 < agg.AppliedLSN {
		agg.CheckpointLSN = floor - 1
	} else {
		agg.CheckpointLSN = agg.AppliedLSN
	}
	return agg
}

// WALReclaimLag returns currentWALSeq - WALReclaimFloor(), or 0 when nothing is
// pinned in the WAL for crash recovery.
func (g *QueueGroup) WALReclaimLag(currentWALSeq uint64) uint64 {
	if g == nil {
		return 0
	}
	floor := g.WALReclaimFloor()
	if floor == 0 || currentWALSeq <= floor {
		return 0
	}
	return currentWALSeq - floor
}

// ReadBufferPoolInUseBytes returns the bytes currently leased in the group's
// shared coldlog.ReadBufferPool, or 0 if no pool is configured.
func (g *QueueGroup) ReadBufferPoolInUseBytes() int64 {
	if g == nil || g.readPool == nil {
		return 0
	}
	return g.readPool.InUseBytes()
}

// -----------------------------------------------------------------------------
// ReadyHub-Backed ClaimWork & ClaimWorkAnyPartition
// -----------------------------------------------------------------------------

// ClaimWork long-polls partID using the group's ReadyHub to claim up to
// req.MaxItems due items from the selected ready pointer. Cold items are read
// directly from coldstore with zero hot Arena bytes allocated. Parks cleanly
// until ready notification, ctx cancellation, MaxWait expiry, or step-down /
// fence / freeze / reclaim.
func (g *QueueGroup) ClaimWork(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	req stqueue.ClaimWorkReq,
) (stqueue.ClaimWorkResp, error) {
	_, resp, err := g.claimWorkLoop(ctx, partID, reqEpoch, stqueue.ScopeFilter{}, req, nil, false)
	return resp, err
}

// ClaimWorkVerified is like ClaimWork but runs verifyBeforeRecord after a
// fresh ClaimBatch and strictly before recording into the per-partition replay
// cache (or before returning a replay hit), releasing only fresh volatile
// tokens on verification failure.
func (g *QueueGroup) ClaimWorkVerified(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	req stqueue.ClaimWorkReq,
	verifyBeforeRecord func() error,
) (stqueue.ClaimWorkResp, error) {
	_, resp, err := g.claimWorkLoop(ctx, partID, reqEpoch, stqueue.ScopeFilter{}, req, verifyBeforeRecord, false)
	return resp, err
}

// ClaimWorkScoped is like ClaimWork but restricts ReadyHub selection and waits
// to pointers matching filter.
func (g *QueueGroup) ClaimWorkScoped(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	filter stqueue.ScopeFilter,
	req stqueue.ClaimWorkReq,
) (stqueue.ClaimWorkResp, error) {
	if !filter.IsZero() && !filter.Valid() {
		return stqueue.ClaimWorkResp{}, stqueue.ErrInvalidArg
	}
	_, resp, err := g.claimWorkLoop(ctx, partID, reqEpoch, filter, req, nil, false)
	return resp, err
}

// ClaimWorkAnyPartition long-polls across all active primary partitions hosted
// by this QueueGroup using the shared ReadyHub, returning the winning
// PartitionID and claimed batch.
func (g *QueueGroup) ClaimWorkAnyPartition(
	ctx context.Context,
	req stqueue.ClaimWorkReq,
) (partition.PartitionID, stqueue.ClaimWorkResp, error) {
	return g.claimWorkLoop(ctx, 0, 0, stqueue.ScopeFilter{}, req, nil, false)
}

// ClaimWorkAnyPartitionVerified is like ClaimWorkAnyPartition but runs
// verifyBeforeRecord before recording fresh claims into the replay cache or
// returning replay hits.
func (g *QueueGroup) ClaimWorkAnyPartitionVerified(
	ctx context.Context,
	req stqueue.ClaimWorkReq,
	verifyBeforeRecord func() error,
) (partition.PartitionID, stqueue.ClaimWorkResp, error) {
	return g.claimWorkLoop(ctx, 0, 0, stqueue.ScopeFilter{}, req, verifyBeforeRecord, false)
}

func (g *QueueGroup) claimWorkAnyPartitionForNode(
	ctx context.Context,
	req stqueue.ClaimWorkReq,
	verifyBeforeRecord func() error,
) (partition.PartitionID, stqueue.ClaimWorkResp, error) {
	return g.claimWorkLoop(ctx, 0, 0, stqueue.ScopeFilter{}, req, verifyBeforeRecord, true)
}

func (g *QueueGroup) checkClaimWorkPrimary(
	ctx context.Context,
	targetPartID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
) (*queueGroupPartition, qPartReadToken, error) {
	if err := ctx.Err(); err != nil {
		return nil, qPartReadToken{}, contextCauseOrErr(ctx)
	}
	if g == nil || g.rt == nil || g.rt.Closed() {
		return nil, qPartReadToken{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() || g.rt.Wiping() {
		return nil, qPartReadToken{}, fmt.Errorf("%w: %w", engine.ErrFenced, stqueue.ErrFenced)
	}
	if g.Role() != queueengine.RolePrimary {
		return nil, qPartReadToken{}, fmt.Errorf("%w: %w", ErrNotPrimary, queueengine.ErrNotPrimary)
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return nil, qPartReadToken{}, err
	}
	if targetPartID.Valid() {
		return g.partitionForAccessContext(ctx, targetPartID, reqEpoch, true)
	}
	return nil, qPartReadToken{}, nil
}

func (g *QueueGroup) computeClaimWorkWait(ctx context.Context, req stqueue.ClaimWorkReq) time.Duration {
	wait := req.MaxWait
	if wait <= 0 {
		return 0
	}
	if wait > stqueue.MaxClaimWorkParkSlice {
		wait = stqueue.MaxClaimWorkParkSlice
	}
	margin := stqueue.DefaultClaimWorkMargin
	if wait > margin {
		wait -= margin
	} else {
		wait = 0
	}
	if wait <= 0 {
		return 0
	}
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl) - margin
		if rem <= 0 {
			return 0
		}
		if rem < wait {
			wait = rem
		}
	}
	return wait
}

func (g *QueueGroup) claimWorkLoop(
	ctx context.Context,
	targetPartID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	filter stqueue.ScopeFilter,
	req stqueue.ClaimWorkReq,
	verifyBeforeRecord func() error,
	skipReplayLookup bool,
) (partition.PartitionID, stqueue.ClaimWorkResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if g == nil || g.readyHub == nil {
		return 0, stqueue.ClaimWorkResp{}, stqueue.ErrInvalidArg
	}
	initTargetPart, initTargetTok, err := g.checkClaimWorkPrimary(ctx, targetPartID, reqEpoch)
	if err != nil {
		return 0, stqueue.ClaimWorkResp{}, err
	}
	if g.readyHub.IsClosed() {
		return 0, stqueue.ClaimWorkResp{}, stqueue.ErrClosed
	}

	clk := g.clock
	if clk == nil {
		clk = g.readyHub.Clock()
	}
	if clk == nil {
		clk = sys.NewRealClock()
	}

	if req.MaxItems <= 0 {
		req.MaxItems = 1
	}

	var zeroOwner [16]byte
	hasNonce := req.Seq != 0 && req.OwnerID != zeroOwner
	nonceKey := queueengine.ClaimWorkNonceKey{OwnerID: req.OwnerID, Seq: req.Seq}
	var (
		ownsTargetNonce  bool
		targetPartReplay *queueengine.ClaimWorkReplayCache
		ownsGroupNonce   bool
	)
	if hasNonce && !skipReplayLookup {
		if targetPartID.Valid() {
			targetPartReplay = initTargetPart.ensureClaimReplay(g.markDirty)
			for {
				partWakeCh := initTargetPart.wakeCh()
				// a clear changes gen, so a response read before the clear is refused.
				gen := targetPartReplay.Gen()
				cached, hit, waitCh, owned := targetPartReplay.BeginOrLookup(nonceKey, clk.NowMS())
				if hit {
					if targetPartReplay.Gen() == gen && claimReplayMatchesEpoch(cached, reqEpoch) &&
						initTargetPart.CheckReadStillValid(initTargetTok) == nil &&
						!g.rt.Fenced() && !g.rt.Wiping() && g.Role() == queueengine.RolePrimary {
						if verifyBeforeRecord != nil {
							if verr := verifyBeforeRecord(); verr != nil {
								return 0, stqueue.ClaimWorkResp{}, verr
							}
						}
						return targetPartID, cached, nil
					}
					if _, _, perr := g.checkClaimWorkPrimary(ctx, targetPartID, reqEpoch); perr != nil {
						return 0, stqueue.ClaimWorkResp{}, perr
					}
					// Stale epoch/gen entry race: do not return stale hit; proceed with live claim.
					break
				}
				if owned {
					ownsTargetNonce = true
					break
				}
				abortCh, stopAbort := g.mergedPrimaryAbortCh(partWakeCh)
				select {
				case <-waitCh:
					stopAbort()
					initTargetPart, initTargetTok, err = g.checkClaimWorkPrimary(ctx, targetPartID, reqEpoch)
					if err != nil {
						return 0, stqueue.ClaimWorkResp{}, err
					}
					if g.readyHub.IsClosed() {
						return 0, stqueue.ClaimWorkResp{}, stqueue.ErrClosed
					}
				case <-ctx.Done():
					stopAbort()
					return 0, stqueue.ClaimWorkResp{}, contextCauseOrErr(ctx)
				case <-abortCh:
					stopAbort()
					initTargetPart, initTargetTok, err = g.checkClaimWorkPrimary(ctx, targetPartID, reqEpoch)
					if err != nil {
						return 0, stqueue.ClaimWorkResp{}, err
					}
					if isChanClosed(partWakeCh) {
						continue
					}
					return 0, stqueue.ClaimWorkResp{}, fmt.Errorf("%w: %w", engine.ErrFenced, stqueue.ErrFenced)
				}
			}
		} else {
			for {
				if pid, cached, hit := g.lookupClaimReplayAcrossActivePartitions(nonceKey, clk.NowMS()); hit {
					if verifyBeforeRecord != nil {
						if verr := verifyBeforeRecord(); verr != nil {
							return 0, stqueue.ClaimWorkResp{}, verr
						}
					}
					return pid, cached, nil
				}
				waitCh, owned := g.beginNonceFlight(nonceKey)
				if owned {
					// Re-check after winning singleflight in case previous holder just recorded.
					if pid, cached, hit := g.lookupClaimReplayAcrossActivePartitions(nonceKey, clk.NowMS()); hit {
						g.finishNonceFlight(nonceKey)
						if verifyBeforeRecord != nil {
							if verr := verifyBeforeRecord(); verr != nil {
								return 0, stqueue.ClaimWorkResp{}, verr
							}
						}
						return pid, cached, nil
					}
					ownsGroupNonce = true
					break
				}
				abortCh, stopAbort := g.mergedPrimaryAbortCh(nil)
				select {
				case <-waitCh:
					stopAbort()
					if _, _, perr := g.checkClaimWorkPrimary(ctx, targetPartID, reqEpoch); perr != nil {
						return 0, stqueue.ClaimWorkResp{}, perr
					}
					if g.readyHub.IsClosed() {
						return 0, stqueue.ClaimWorkResp{}, stqueue.ErrClosed
					}
				case <-ctx.Done():
					stopAbort()
					return 0, stqueue.ClaimWorkResp{}, contextCauseOrErr(ctx)
				case <-abortCh:
					stopAbort()
					if _, _, perr := g.checkClaimWorkPrimary(ctx, targetPartID, reqEpoch); perr != nil {
						return 0, stqueue.ClaimWorkResp{}, perr
					}
					return 0, stqueue.ClaimWorkResp{}, fmt.Errorf("%w: %w", engine.ErrFenced, stqueue.ErrFenced)
				}
			}
		}
	}
	if ownsTargetNonce {
		defer targetPartReplay.Finish(nonceKey)
	}
	if ownsGroupNonce {
		defer g.finishNonceFlight(nonceKey)
	}

	wait := g.computeClaimWorkWait(ctx, req)
	noPark := wait <= 0
	parkDeadlineMono := clk.MonoNow() + wait
	finalCheck := noPark
	stalePruneSpins := 0
	var (
		skipEmpty          map[stqueue.PointerKey]struct{}
		skipStartNotifyGen uint64
		skipStartExtGen    uint64
	)
	markSkipped := func(p stqueue.PointerKey, notifyGen, extGen uint64) {
		if len(skipEmpty) == 0 {
			skipStartNotifyGen = notifyGen
			skipStartExtGen = extGen
		}
		if skipEmpty == nil {
			skipEmpty = make(map[stqueue.PointerKey]struct{}, 4)
		}
		skipEmpty[p] = struct{}{}
	}

	for {
		// Capture partition wake channel before checkClaimWorkPrimary so any
		// Freeze/Reclaim/Enqueue/Activate racing after validation still closes
		// partWakeCh and prevents a missed wakeup.
		var partWakeCh <-chan struct{}
		if targetPartID.Valid() {
			if p := g.partition(targetPartID); p != nil {
				partWakeCh = p.wakeCh()
			}
		}
		targetPart, targetTok, err := g.checkClaimWorkPrimary(ctx, targetPartID, reqEpoch)
		if err != nil {
			return 0, stqueue.ClaimWorkResp{}, err
		}
		if g.readyHub.IsClosed() {
			return 0, stqueue.ClaimWorkResp{}, stqueue.ErrClosed
		}

		if targetPartID.Valid() && g.deferEngineApply && g.needsFlushForPartition(targetPartID) {
			if ferr := g.FlushPendingReplicatedContext(ctx); ferr != nil {
				return 0, stqueue.ClaimWorkResp{}, ferr
			}
		}

		nowMS := clk.NowMS()
		cutoffMS := claimWorkCutoffMS(nowMS, req.LookaheadMS)
		iterNotifyGen := g.readyNotifyGen.Load()
		extGen := g.readyHub.ExternalGen()
		var scanLSN uint64
		if !noPark && !targetPartID.Valid() && g.deferEngineApply {
			// Record AppliedLSN (what this scan can actually observe), not
			// CommittedLSN, so unapplied commits skipped via emptySpinBreak
			// are never slept over.
			scanLSN = g.rt.AppliedLSN()
		}

		ptr, prio, nextWakeMS, snapVer, ok := g.selectNextFromHub(filter, nowMS, req.LookaheadMS)
		if !ok && !targetPartID.Valid() && g.deferEngineApply && g.rt.AppliedLSN() < g.rt.CommittedLSN() {
			if ferr := g.FlushPendingReplicatedContext(ctx); ferr != nil {
				return 0, stqueue.ClaimWorkResp{}, ferr
			}
			nowMS = clk.NowMS()
			cutoffMS = claimWorkCutoffMS(nowMS, req.LookaheadMS)
			iterNotifyGen = g.readyNotifyGen.Load()
			extGen = g.readyHub.ExternalGen()
			if !noPark {
				scanLSN = g.rt.AppliedLSN()
			}
			ptr, prio, nextWakeMS, snapVer, ok = g.selectNextFromHub(filter, nowMS, req.LookaheadMS)
		}

		var (
			winPartID      partition.PartitionID
			winEpoch       partition.OwnershipEpoch
			winPart        *queueGroupPartition
			directPick     bool
			siblingBusy    bool
			retrySelection bool
			staleCapHit    bool
			emptySpinBreak bool
		)

		if ok {
			if targetPartID.Valid() {
				if g.partitionHasPointerPinned(targetPart, ptr) {
					winPartID = targetPartID
					winEpoch = reqEpoch
					winPart = targetPart
				} else {
					// Pointer belongs to a sibling partition or was removed from targetPart.
					ownerPID, _, hasOwner := g.findActivePartitionForPointer(ptr)
					if !hasOwner {
						// Stale pointer not owned by any active partition: prune it and retry.
						if snapVer > 0 {
							g.readyHub.EvictIfVersion(ptr, snapVer)
						}
						stalePruneSpins++
						if stalePruneSpins < queueGroupClaimMaxPruneSpins {
							continue
						}
						// Hit stale prune cap: fall through to probeReadyIntoHub so
						// live work on active partitions is never starved by stale entries.
						staleCapHit = true
						ok = false
					} else if ownerPID != targetPartID {
						// Leave sibling partition's ReadyHub entry intact and check targetPart directly.
						siblingBusy = true
						ok = false
					}
				}
			} else {
				pid, ep, found := g.findActivePartitionForPointer(ptr)
				if !found {
					if snapVer > 0 {
						g.readyHub.EvictIfVersion(ptr, snapVer)
					}
					stalePruneSpins++
					if stalePruneSpins < queueGroupClaimMaxPruneSpins {
						continue
					}
					staleCapHit = true
					ok = false
				} else {
					winPartID = pid
					winEpoch = ep
					winPart = g.partition(pid)
				}
			}
		}

		if !ok {
			// Re-check ReadyPointers() / expired parked buckets / cold eligibility
			// (handles ReadyHub overflow, expired parked pointers, stale bursts, or sibling contention).
			probe := g.probeReadyIntoHub(ctx, targetPart, nowMS, req.LookaheadMS, cutoffMS, filter, skipEmpty)
			if probe.nextWakeMS > 0 && (nextWakeMS == 0 || probe.nextWakeMS < nextWakeMS) {
				nextWakeMS = probe.nextWakeMS
			}
			if probe.seeded > 0 && !siblingBusy && !staleCapHit {
				var wake2 int64
				ptr, prio, wake2, snapVer, ok = g.selectNextFromHub(filter, nowMS, req.LookaheadMS)
				if wake2 > 0 && (nextWakeMS == 0 || wake2 < nextWakeMS) {
					nextWakeMS = wake2
				}
				if ok {
					if targetPartID.Valid() {
						if g.partitionHasPointerPinned(targetPart, ptr) {
							winPartID = targetPartID
							winEpoch = reqEpoch
							winPart = targetPart
						} else {
							ok = false
						}
					} else {
						pid, ep, found := g.findActivePartitionForPointer(ptr)
						if found {
							winPartID = pid
							winEpoch = ep
							winPart = g.partition(pid)
						} else {
							ok = false
						}
					}
				}
			}
			if !ok && probe.hasDirect {
				ptr = probe.directEv.Pointer
				prio = probe.directEv.Priority
				winPartID = probe.directPartID
				winEpoch = probe.directEpoch
				winPart = g.partition(winPartID)
				snapVer = 0
				directPick = true
				ok = winPart != nil
			}
		}

		if ok {
			var (
				winTok    qPartReadToken
				winReplay *queueengine.ClaimWorkReplayCache
				replayGen uint64
			)
			if targetPartID.Valid() {
				winPart = targetPart
				winTok = targetTok
			} else {
				var perr error
				winPart, winTok, perr = g.partitionForAccessContext(ctx, winPartID, winEpoch, true)
				if perr != nil {
					if isPartitionUnavailableErr(perr) {
						if !directPick && snapVer > 0 {
							g.readyHub.EvictIfVersion(ptr, snapVer)
						}
						stalePruneSpins++
						if stalePruneSpins < queueGroupClaimMaxPruneSpins {
							continue
						}
						emptySpinBreak = true
					} else {
						return 0, stqueue.ClaimWorkResp{}, perr
					}
				}
			}
			if !emptySpinBreak {
				if hasNonce && winPart != nil {
					winReplay = winPart.ensureClaimReplay(g.markDirty)
					replayGen = winReplay.Gen()
				}
				batchResp, cerr := g.ClaimBatch(ctx, winPartID, winEpoch, queueengine.ClaimBatchReq{
					Pointer:     ptr,
					MaxItems:    req.MaxItems,
					LookaheadMS: req.LookaheadMS,
					LeaseTTLMS:  req.LeaseTTLMS,
					Provisional: req.Provisional,
					ClientID:    req.ClientID,
				})
				if cerr != nil {
					if !targetPartID.Valid() && isPartitionUnavailableErr(cerr) {
						if !directPick && snapVer > 0 {
							g.readyHub.EvictIfVersion(ptr, snapVer)
						}
						stalePruneSpins++
						if stalePruneSpins < queueGroupClaimMaxPruneSpins {
							continue
						}
						emptySpinBreak = true
					} else if errors.Is(cerr, queueengine.ErrColdSegmentMissing) {
						// no due job of this pointer has its payload on this replica.
						// an error here would also fail claims for healthy pointers.
						if !directPick && snapVer > 0 {
							g.readyHub.DeferTransientIfVersion(ptr, nowMS+queueGroupClaimMissingSegDeferMS, snapVer)
						}
						markSkipped(ptr, iterNotifyGen, extGen)
						stalePruneSpins++
						if stalePruneSpins < queueGroupClaimMaxPruneSpins {
							continue
						}
						emptySpinBreak = true
					} else {
						return 0, stqueue.ClaimWorkResp{}, g.observeColdErr(cerr)
					}
				} else if len(batchResp.Items) > 0 {
					claimNow := clk.NowMS()
					outItems := convertClaimedItems(batchResp.Items, claimNow)
					if verr := winPart.CheckReadStillValid(winTok); verr != nil {
						winPart.qv2.ReleaseVolatileTokens(outItems)
						return 0, stqueue.ClaimWorkResp{}, verr
					}
					if g.rt.Fenced() || g.rt.Wiping() {
						winPart.qv2.ReleaseVolatileTokens(outItems)
						return 0, stqueue.ClaimWorkResp{}, fmt.Errorf("%w: %w", engine.ErrFenced, stqueue.ErrFenced)
					}
					if g.Role() != queueengine.RolePrimary {
						winPart.qv2.ReleaseVolatileTokens(outItems)
						return 0, stqueue.ClaimWorkResp{}, fmt.Errorf("%w: %w", ErrNotPrimary, queueengine.ErrNotPrimary)
					}
					if verifyBeforeRecord != nil {
						if verr := verifyBeforeRecord(); verr != nil {
							winPart.qv2.ReleaseVolatileTokens(outItems)
							return 0, stqueue.ClaimWorkResp{}, verr
						}
					}
					if prio == 0 {
						prio = g.resolvePointerPriorityPinned(winPart, ptr)
					}
					out := stqueue.ClaimWorkResp{
						Pointer:        ptr,
						Items:          outItems,
						RemainingCount: batchResp.RemainingCount,
						NextAtMS:       batchResp.NextAtMS,
						Priority:       prio,
					}
					g.reconcileHubAfterClaim(winPart, ptr, prio, snapVer, req, batchResp, claimNow)
					if hasNonce && winReplay != nil {
						expAt := claimWorkMinLeaseExpiry(outItems, req, claimNow)
						winReplay.RecordIfGen(replayGen, nonceKey, out, expAt, claimNow)
					}
					g.maybeTriggerRotateProbe(ctx, claimNow, req.LookaheadMS)
					return winPartID, out, nil
				} else if batchResp.RetrySelection {
					// Briefly defer the read-busy pointer in ReadyHub without evicting
					// it so healthy sibling pointers can be claimed immediately on this
					// pass while the busy pointer returns once the deferral expires.
					if !directPick && snapVer > 0 {
						g.readyHub.DeferTransientIfVersion(ptr, nowMS+queueGroupClaimTransientDeferMS, snapVer)
					}
					markSkipped(ptr, iterNotifyGen, extGen)
					if !directPick {
						stalePruneSpins++
						if stalePruneSpins < queueGroupClaimMaxPruneSpins {
							continue
						}
					}
					retrySelection = true
				} else {
					// Stale/empty pointer cleanup in ReadyHub, then retry up to bounded cap
					// even on non-blocking calls so one stale entry never hides live work.
					g.reconcileHubAfterEmptyClaim(winPart, ptr, snapVer, nowMS, req.LookaheadMS, batchResp)
					markSkipped(ptr, iterNotifyGen, extGen)
					if batchResp.Parked && batchResp.WakeAtMS > 0 && (nextWakeMS == 0 || batchResp.WakeAtMS < nextWakeMS) {
						nextWakeMS = batchResp.WakeAtMS
					}
					stalePruneSpins++
					if stalePruneSpins < queueGroupClaimMaxPruneSpins {
						continue
					}
					emptySpinBreak = true
				}
			}
		}

		if finalCheck {
			return 0, stqueue.ClaimWorkResp{}, nil
		}
		if len(skipEmpty) > 0 && (g.readyNotifyGen.Load() != skipStartNotifyGen || g.readyHub.ExternalGen() != skipStartExtGen) {
			clear(skipEmpty)
			stalePruneSpins = 0
			if clk.MonoNow() >= parkDeadlineMono {
				finalCheck = true
			}
			continue
		}
		stalePruneSpins = 0
		clear(skipEmpty)
		rem := parkDeadlineMono - clk.MonoNow()
		if rem <= 0 {
			return 0, stqueue.ClaimWorkResp{}, nil
		}
		if emptySpinBreak && noPark {
			return 0, stqueue.ClaimWorkResp{}, nil
		}

		abortCh, stopAbort := g.mergedPrimaryAbortCh(partWakeCh)
		var werr error
		if retrySelection || (siblingBusy && g.readyHub.HasDueWork(nowMS, req.LookaheadMS)) {
			// the hub still has due work.  a normal wait would return
			// immediately and spin until the other reader finishes.
			sleepDur := min(rem, queueGroupClaimBusyBackoff)
			werr = waitClockWithAbortAndWake(ctx, clk, abortCh, partWakeCh, sleepDur)
		} else if !filter.IsZero() {
			var walChanged func() bool
			if !targetPartID.Valid() && g.deferEngineApply {
				walChanged = func() bool {
					return g.rt.CommittedLSN() != scanLSN
				}
			}
			werr = g.readyHub.WaitForReadyForScopeAtGenCheck(ctx, filter, abortCh, nowMS, req.LookaheadMS, nextWakeMS, rem, extGen, walChanged)
		} else if !targetPartID.Valid() && g.deferEngineApply {
			// a group waiter has no partition wake channel.  check the WAL
			// under the hub lock so a commit during the scan cannot miss it.
			werr = g.readyHub.WaitForReadyWithAbortAtGenCheck(ctx, abortCh, nowMS, req.LookaheadMS, nextWakeMS, rem, extGen, func() bool {
				return g.rt.CommittedLSN() != scanLSN
			})
		} else {
			werr = g.readyHub.WaitForReadyWithAbortAtGen(ctx, abortCh, nowMS, req.LookaheadMS, nextWakeMS, rem, extGen)
		}
		stopAbort()

		if werr != nil {
			if errors.Is(werr, queueengine.ErrWaitAborted) {
				if _, _, perr := g.checkClaimWorkPrimary(ctx, targetPartID, reqEpoch); perr != nil {
					return 0, stqueue.ClaimWorkResp{}, perr
				}
				if isChanClosed(partWakeCh) {
					continue
				}
				return 0, stqueue.ClaimWorkResp{}, fmt.Errorf("%w: %w", engine.ErrFenced, stqueue.ErrFenced)
			}
			if errors.Is(werr, queueengine.ErrWaitTimeout) {
				if clk.MonoNow() >= parkDeadlineMono {
					finalCheck = true
				}
				continue
			}
			return 0, stqueue.ClaimWorkResp{}, mapQueueGroupErr(werr)
		}
	}
}

func (g *QueueGroup) selectNextFromHub(
	filter stqueue.ScopeFilter,
	nowMS, lookaheadMS int64,
) (stqueue.PointerKey, uint16, int64, uint64, bool) {
	if !filter.IsZero() {
		return g.readyHub.SelectNextForScope(filter, nowMS, lookaheadMS)
	}
	return g.readyHub.SelectNext(nowMS, lookaheadMS)
}

func (g *QueueGroup) snapshotDirectPointerReadiness(
	part *queueGroupPartition,
	ptr stqueue.PointerKey,
) (stqueue.ReadyEvent, bool) {
	if g == nil || g.readyHub == nil || g.rt == nil || part == nil {
		return stqueue.ReadyEvent{}, false
	}
	if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary || part.Retired.Load() || !part.isActiveForReady() {
		return stqueue.ReadyEvent{}, false
	}
	var (
		ev stqueue.ReadyEvent
		ok bool
	)
	if err := g.rt.WithEngine(func(shard.Engine) error {
		if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary || part.Retired.Load() || !part.isActiveForReady() || part.qv2 == nil {
			return nil
		}
		ev, ok = part.qv2.PointerReadinessEvent(ptr)
		return nil
	}); err != nil || !ok {
		return stqueue.ReadyEvent{}, false
	}
	if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary || part.Retired.Load() || !part.isActiveForReady() {
		return stqueue.ReadyEvent{}, false
	}
	return ev, true
}

// reconcileDirectPointerAuthoritative reconciles ptr in ReadyHub when
// ClaimWork selected ptr directly (snapVer == 0) or pause eviction runs off-lock.
// It snapshots ptr's authoritative live 3-way readiness under st.mu pinned via
// WithEngine and stamped with process-monotonic EventSeq so concurrent Enqueue,
// Park, Wake, Pause, Unpause, or Cancel transitions are never overwritten,
// evicted, resurrected, or pushed into the future by stale responses.
func (g *QueueGroup) reconcileDirectPointerAuthoritative(
	part *queueGroupPartition,
	ptr stqueue.PointerKey,
) (stqueue.ReadyEvent, bool) {
	ev, ok := g.snapshotDirectPointerReadiness(part, ptr)
	if !ok {
		return stqueue.ReadyEvent{}, false
	}
	g.readyPublishMu.Lock()
	defer g.readyPublishMu.Unlock()
	if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary || part.Retired.Load() || !part.isActiveForReady() {
		return stqueue.ReadyEvent{}, false
	}
	applied := g.readyHub.OnReadyEventApplied(ev)
	if applied && ev.Kind == stqueue.ReadyEventReady {
		g.notePointerPartition(ptr, part.PartID)
	}
	return ev, applied
}

func (g *QueueGroup) reconcileHubAfterClaim(
	part *queueGroupPartition,
	ptr stqueue.PointerKey,
	prio uint16,
	snapVer uint64,
	req stqueue.ClaimWorkReq,
	batchResp queueengine.ClaimBatchResp,
	nowMS int64,
) {
	if g.isPointerPausedPinned(part, ptr) {
		if snapVer > 0 {
			g.readyHub.EvictIfVersionWithSeq(ptr, snapVer, batchResp.ReadinessSeq)
		} else {
			g.reconcileDirectPointerAuthoritative(part, ptr)
		}
		g.readyHub.WakeOneIfDue(nowMS, req.LookaheadMS, false)
		return
	}
	cutoffMS := claimWorkCutoffMS(nowMS, req.LookaheadMS)
	if batchResp.RemainingCount == 0 {
		if req.Provisional || batchResp.AwaitingConfirm {
			var maxExp int64
			for i := range batchResp.Items {
				if batchResp.Items[i].LeaseExpiresAtMS > maxExp {
					maxExp = batchResp.Items[i].LeaseExpiresAtMS
				}
			}
			if batchResp.ProvisionalLeaseUntilMS > maxExp {
				maxExp = batchResp.ProvisionalLeaseUntilMS
			}
			minAt := batchResp.NextAtMS
			if minAt == 0 {
				minAt = nowMS
			}
			if snapVer > 0 {
				g.readyHub.AwaitingConfirmIfVersionWithSeq(ptr, minAt, maxExp, snapVer, batchResp.ReadinessSeq)
			} else {
				g.reconcileDirectPointerAuthoritative(part, ptr)
			}
		} else {
			if snapVer > 0 {
				g.readyHub.EvictIfVersionWithSeq(ptr, snapVer, batchResp.ReadinessSeq)
			} else {
				g.reconcileDirectPointerAuthoritative(part, ptr)
			}
		}
		g.readyHub.WakeOneIfDue(nowMS, req.LookaheadMS, false)
		return
	}

	if batchResp.NextAtMS > cutoffMS {
		if snapVer > 0 {
			g.readyHub.UpdateMinAtIfVersionWithSeq(ptr, batchResp.NextAtMS, batchResp.RemainingCount, snapVer, batchResp.ReadinessSeq)
		} else {
			g.reconcileDirectPointerAuthoritative(part, ptr)
		}
		g.readyHub.WakeOneIfDue(nowMS, req.LookaheadMS, false)
		return
	}

	hasRemainingDue := batchResp.RemainingCount > 0 && !batchResp.Parked &&
		(batchResp.NextAtMS == 0 || batchResp.NextAtMS <= cutoffMS)
	g.readyHub.WakeOneIfDue(nowMS, req.LookaheadMS, hasRemainingDue)
}

func (g *QueueGroup) reconcileHubAfterEmptyClaim(
	part *queueGroupPartition,
	ptr stqueue.PointerKey,
	snapVer uint64,
	nowMS, lookaheadMS int64,
	batchResp queueengine.ClaimBatchResp,
) {
	cutoffMS := claimWorkCutoffMS(nowMS, lookaheadMS)
	if snapVer == 0 {
		ev, ok := g.snapshotDirectPointerReadiness(part, ptr)
		if !ok {
			return
		}
		applied := func() bool {
			g.readyPublishMu.Lock()
			defer g.readyPublishMu.Unlock()
			if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary || part.Retired.Load() || !part.isActiveForReady() {
				return false
			}
			ok := g.readyHub.OnReadyEventAndDeferIfDue(ev, cutoffMS, nowMS+queueGroupClaimTransientDeferMS)
			if ok && ev.Kind == stqueue.ReadyEventReady {
				g.notePointerPartition(ptr, part.PartID)
			}
			return ok
		}()
		if applied && ev.Kind == stqueue.ReadyEventEmpty {
			g.pruneEmptyPointerCachesPinned(part, ptr)
		}
		return
	}
	if batchResp.Parked {
		g.readyHub.ParkIfVersionWithSeq(ptr, batchResp.WakeAtMS, snapVer, batchResp.ReadinessSeq)
		return
	}
	if batchResp.AwaitingConfirm {
		minAt := batchResp.NextAtMS
		if minAt == 0 {
			minAt = nowMS
		}
		g.readyHub.AwaitingConfirmIfVersionWithSeq(ptr, minAt, batchResp.ProvisionalLeaseUntilMS, snapVer, batchResp.ReadinessSeq)
		return
	}
	if batchResp.RemainingCount == 0 || batchResp.NextAtMS == 0 {
		if g.readyHub.EvictIfVersionWithSeq(ptr, snapVer, batchResp.ReadinessSeq) {
			g.pruneEmptyPointerCachesPinned(part, ptr)
		}
		return
	}
	if batchResp.NextAtMS > cutoffMS {
		g.readyHub.UpdateMinAtIfVersionWithSeq(ptr, batchResp.NextAtMS, batchResp.RemainingCount, snapVer, batchResp.ReadinessSeq)
		return
	}
	if g.isPointerPausedPinned(part, ptr) {
		g.readyHub.ParkIfVersionWithSeq(ptr, 0, snapVer, batchResp.ReadinessSeq)
		return
	}
	g.readyHub.DeferTransientIfVersion(ptr, nowMS+queueGroupClaimTransientDeferMS, snapVer)
}

type readyProbeResult struct {
	seeded       int
	nextWakeMS   int64
	hasDirect    bool
	directEv     stqueue.ReadyEvent
	directPartID partition.PartitionID
	directEpoch  partition.OwnershipEpoch
}

type diverseProbeCandidate struct {
	partID partition.PartitionID
	part   *queueGroupPartition
	ev     stqueue.ReadyEvent
}

// diverseProbeBucket collects bounded due ready candidates stratified by scope
// diversity so noisy L1 tenants or noisy L4 functions cannot monopolize a
// rotating overflow probe pass, while single-tenant or single-L4 workloads
// still receive full candidate rotation via lower tiers.
type diverseProbeBucket struct {
	budget   int
	l1Counts map[[16]byte]int
	l4Counts map[[16]byte]int
	tier1    []diverseProbeCandidate // first pointer seen per L1 tenant
	tier2    []diverseProbeCandidate // first pointer seen per L4 function
	tier3    []diverseProbeCandidate // additional pointers up to per-L4 cap
	tier4    []diverseProbeCandidate // fallback rotated pointers
}

func newDiverseProbeBucket(budget int) diverseProbeBucket {
	return diverseProbeBucket{
		budget:   budget,
		l1Counts: make(map[[16]byte]int),
		l4Counts: make(map[[16]byte]int),
		tier1:    make([]diverseProbeCandidate, 0, budget),
		tier2:    make([]diverseProbeCandidate, 0, budget),
	}
}

func (b *diverseProbeBucket) add(part *queueGroupPartition, ev stqueue.ReadyEvent) {
	l1 := ev.Pointer.Scope.L1
	l4 := ev.Pointer.Scope.L4
	c1 := b.l1Counts[l1]
	c4 := b.l4Counts[l4]
	cand := diverseProbeCandidate{partID: part.PartID, part: part, ev: ev}
	if c1 == 0 {
		if len(b.tier1) < b.budget {
			b.tier1 = append(b.tier1, cand)
		}
		b.l1Counts[l1] = 1
		b.l4Counts[l4] = c4 + 1
		return
	}
	if c4 == 0 {
		if len(b.tier2) < b.budget {
			b.tier2 = append(b.tier2, cand)
		}
		b.l1Counts[l1] = c1 + 1
		b.l4Counts[l4] = 1
		return
	}
	if c4 < queueGroupRotateProbePerL4Cap {
		if len(b.tier3) < b.budget {
			b.tier3 = append(b.tier3, cand)
		}
		b.l1Counts[l1] = c1 + 1
		b.l4Counts[l4] = c4 + 1
		return
	}
	if len(b.tier4) < b.budget {
		b.tier4 = append(b.tier4, cand)
	}
}

func (b *diverseProbeBucket) full() bool {
	return len(b.tier1) >= b.budget
}

func (b *diverseProbeBucket) collect(limit int) []diverseProbeCandidate {
	if limit <= 0 {
		return nil
	}
	total := min(limit, len(b.tier1)+len(b.tier2)+len(b.tier3)+len(b.tier4))
	out := make([]diverseProbeCandidate, 0, total)
	for _, tier := range [][]diverseProbeCandidate{b.tier1, b.tier2, b.tier3, b.tier4} {
		if len(out) >= limit {
			break
		}
		need := limit - len(out)
		if len(tier) > need {
			tier = tier[:need]
		}
		out = append(out, tier...)
	}
	return out
}

func (g *QueueGroup) maybeTriggerRotateProbe(ctx context.Context, nowMS, lookaheadMS int64) {
	if g == nil || g.readyHub == nil || g.rt == nil {
		return
	}
	if !g.readyHub.IsOverflowed() ||
		!g.readyHub.NeedsRotateProbe() ||
		!g.readyHub.ShouldActiveClaimProbe() {
		return
	}
	if g.triggerRotateProbe(nowMS, lookaheadMS) {
		return
	}
	if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary || g.NeedsCatchup() {
		return
	}
	if g.readyHub.IsClosed() || g.readyHub.IsResyncing() {
		return
	}
	if !g.readyHub.TryBeginInlineRotateProbe() {
		return
	}
	defer g.readyHub.EndInlineRotateProbe()
	if g.readyHub.IsClosed() || g.readyHub.IsResyncing() || !g.readyHub.NeedsRotateProbe() || !g.readyHub.IsOverflowed() {
		return
	}
	g.ProbeOverflowIntoHub(ctx, nowMS, lookaheadMS, true)
}

// ProbeOverflowIntoHub executes a bounded, cursor-resumable scan across active
// primary partitions (rotating the start partition via rotateProbeCursor),
// sampling both due cold eligibility pointers and ready hot pointers with
// L1/L4 tenant diversity, and seeds them into ReadyHub via SeedOverflowReady.
func (g *QueueGroup) ProbeOverflowIntoHub(ctx context.Context, nowMS, lookaheadMS int64, rotate bool) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || g == nil || g.rt == nil || g.readyHub == nil {
		return 0
	}
	if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary || g.NeedsCatchup() {
		return 0
	}
	if g.readyHub.IsClosed() || g.readyHub.IsResyncing() {
		return 0
	}
	if nowMS <= 0 {
		nowMS = g.clock.NowMS()
	}
	cutoffMS := claimWorkCutoffMS(nowMS, lookaheadMS)

	startSyncGen := g.readyHub.SyncGen()

	step := g.rotateProbeCursor.Add(1) - 1
	g.rotateProbesTotal.Add(1)

	coldBucket := newDiverseProbeBucket(queueGroupRotateProbeColdLimit)
	hotBucket := newDiverseProbeBucket(queueGroupRotateProbeHotLimit)
	seenPtrs := make(map[stqueue.PointerKey]struct{}, queueGroupRotateProbeMaxCandidates)

	err := g.rt.WithEngine(func(shard.Engine) error {
		if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
			return nil
		}
		allParts := g.sortedPartitionsSnapshot()
		activeParts := make([]*queueGroupPartition, 0, len(allParts))
		for _, p := range allParts {
			if p.isActiveForReady() && p.qv2 != nil {
				activeParts = append(activeParts, p)
			}
		}
		if len(activeParts) == 0 {
			return nil
		}

		startIdx := int(step % uint64(len(activeParts)))
		hotExaminedLeft := queueGroupRotateProbeHotMaxExamined
		for i := range activeParts {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if coldBucket.full() && (hotBucket.full() || hotExaminedLeft <= 0) {
				break
			}
			p := activeParts[(startIdx+i)%len(activeParts)]
			partCur := p.loadRotateProbeCursor()
			partCurDirty := false

			// 1. Bounded cursor-resumable cold eligibility scan using a dedicated
			// rotate-probe cursor (independent of PromoteDueColdPointers).
			if p.coldStore != nil && !coldBucket.full() {
				hasCursor := partCur.coldHasCursor
				curAt := partCur.coldAt
				curQID := partCur.coldQID

				eligs, serr := p.coldStore.ScanDueEligibilityAfter(ctx, curAt, curQID, hasCursor, cutoffMS, queueGroupRotateProbeColdLimit)
				if serr == nil && hasCursor && len(eligs) == 0 {
					hasCursor = false
					curAt = 0
					curQID = 0
					eligs, serr = p.coldStore.ScanDueEligibilityAfter(ctx, 0, 0, false, cutoffMS, queueGroupRotateProbeColdLimit)
				}
				if serr != nil {
					if !errors.Is(serr, coldlog.ErrClosed) {
						g.observeColdErr(serr)
					}
				} else {
					seenQID := make(map[uint64]struct{}, len(eligs))
					hitColdCap := false
					processedAny := false
					var lastAt int64
					var lastQID uint64
					for _, e := range eligs {
						if coldBucket.full() {
							hitColdCap = true
							break
						}
						lastAt = e.AtMS
						lastQID = e.QueueID
						processedAny = true
						if _, dup := seenQID[e.QueueID]; dup {
							continue
						}
						seenQID[e.QueueID] = struct{}{}

						ptr, ok := p.lookupPointerByQueueID(e.QueueID)
						lookedUpFresh := false
						if !ok {
							if lookedUp, lok := p.qv2.LookupPointerByQueueID(e.QueueID); lok {
								ptr, ok = lookedUp, true
								lookedUpFresh = true
							}
						}
						if !ok {
							continue
						}
						if _, dupPtr := seenPtrs[ptr]; dupPtr {
							continue
						}
						ev, okEv := p.qv2.PointerReadinessEvent(ptr)
						if !okEv {
							continue
						}
						if ev.Kind == stqueue.ReadyEventEmpty {
							if _, exists := p.qv2.LookupQueueID(ptr); !exists {
								p.deleteQueueIDPointer(ptr)
								continue
							}
							if lookedUpFresh {
								p.noteQueueIDPointer(e.QueueID, ptr)
							}
							continue
						}
						if lookedUpFresh {
							p.noteQueueIDPointer(e.QueueID, ptr)
						}
						if ev.Kind != stqueue.ReadyEventReady || ev.AwaitingConfirm || ev.Count <= 0 {
							continue
						}
						if ev.MinAtMS == 0 && e.AtMS > 0 {
							ev.MinAtMS = e.AtMS
						}
						seenPtrs[ptr] = struct{}{}
						coldBucket.add(p, ev)
					}
					if (hitColdCap || len(eligs) == queueGroupRotateProbeColdLimit) && processedAny {
						partCur.coldHasCursor = true
						partCur.coldAt = lastAt
						partCur.coldQID = lastQID
					} else if !hitColdCap {
						partCur.coldHasCursor = false
						partCur.coldAt = 0
						partCur.coldQID = 0
					}
					partCurDirty = true
				}
			}

			// 2. Bounded stripe-cursor hot/ready pointer probe with L1/L4 diversity.
			if !hotBucket.full() && hotExaminedLeft > 0 {
				remParts := len(activeParts) - i
				partBudget := hotExaminedLeft
				if remParts > 1 {
					partBudget = max(64, hotExaminedLeft/remParts)
					partBudget = min(partBudget, hotExaminedLeft)
				}
				maxOut := min(partBudget, queueGroupRotateProbeHotMaxOut)
				evs, nextStripe, examined := p.qv2.ProbeReadyPointers(partCur.hotNextStripe, partBudget, maxOut)
				partCur.hotNextStripe = nextStripe
				partCurDirty = true
				hotExaminedLeft -= examined
				for _, ev := range evs {
					if hotBucket.full() {
						break
					}
					if rotate && (ev.AwaitingConfirm || ev.Count <= 0 || ev.MinAtMS > cutoffMS) {
						continue
					}
					if _, dupPtr := seenPtrs[ev.Pointer]; dupPtr {
						continue
					}
					seenPtrs[ev.Pointer] = struct{}{}
					hotBucket.add(p, ev)
				}
			}
			if partCurDirty {
				p.storeRotateProbeCursor(partCur)
			}
		}
		return nil
	})
	if err != nil {
		g.observeColdErr(err)
		return 0
	}

	coldCands := coldBucket.collect(queueGroupRotateProbeColdLimit)
	hotBudget := queueGroupRotateProbeMaxCandidates - len(coldCands)
	hotCands := hotBucket.collect(hotBudget)
	total := len(coldCands) + len(hotCands)
	if total == 0 {
		return 0
	}

	g.readyPublishMu.Lock()
	defer g.readyPublishMu.Unlock()
	if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
		return 0
	}

	partActive := make(map[*queueGroupPartition]bool, 4)
	isActive := func(p *queueGroupPartition) bool {
		if p == nil {
			return false
		}
		ok, seen := partActive[p]
		if !seen {
			ok = p.isActiveForReady()
			partActive[p] = ok
		}
		return ok
	}

	// Interleave cold and hot candidates so both newly-due cold pointers and
	// overflowed hot pointers share ReadyHub's bounded rotation queue.
	seedEvents := make([]stqueue.ReadyEvent, 0, total)
	ownerByPtr := make(map[stqueue.PointerKey]partition.PartitionID, total)
	ci, hi := 0, 0
	for ci < len(coldCands) || hi < len(hotCands) {
		if ci < len(coldCands) {
			c := coldCands[ci]
			ci++
			if isActive(c.part) {
				ownerByPtr[c.ev.Pointer] = c.partID
				seedEvents = append(seedEvents, c.ev)
			}
		}
		if hi < len(hotCands) {
			h := hotCands[hi]
			hi++
			if isActive(h.part) {
				ownerByPtr[h.ev.Pointer] = h.partID
				seedEvents = append(seedEvents, h.ev)
			}
		}
	}
	if len(seedEvents) == 0 {
		return 0
	}
	seeded, accepted := g.readyHub.SeedOverflowReadyAtSyncGen(seedEvents, rotate, cutoffMS, startSyncGen)
	for _, ptr := range accepted {
		if pid, ok := ownerByPtr[ptr]; ok {
			g.notePointerPartition(ptr, pid)
		}
	}
	return seeded
}

func (g *QueueGroup) probeReadyIntoHub(
	_ context.Context,
	targetPart *queueGroupPartition,
	nowMS, lookaheadMS, cutoffMS int64,
	filter stqueue.ScopeFilter,
	skipPtrs map[stqueue.PointerKey]struct{},
) readyProbeResult {
	var res readyProbeResult
	startSyncGen := g.readyHub.SyncGen()

	type probeCandidate struct {
		part  *queueGroupPartition
		epoch partition.OwnershipEpoch
		ev    stqueue.ReadyEvent
	}
	var candidates []probeCandidate

	_ = g.rt.WithEngine(func(shard.Engine) error {
		var parts []*queueGroupPartition
		if targetPart != nil {
			parts = []*queueGroupPartition{targetPart}
		} else {
			parts = g.sortedPartitionsSnapshot()
		}

		for _, p := range parts {
			ep, active := p.activePrimaryEpoch()
			if !active || p.qv2 == nil {
				continue
			}

			updateNextWake := func(ev stqueue.ReadyEvent) {
				if ev.AwaitingConfirm && ev.ProvisionalLeaseUntilMS > 0 {
					if res.nextWakeMS == 0 || ev.ProvisionalLeaseUntilMS < res.nextWakeMS {
						res.nextWakeMS = ev.ProvisionalLeaseUntilMS
					}
				} else if ev.MinAtMS > cutoffMS {
					wakeAt := ev.MinAtMS - lookaheadMS
					if wakeAt <= 0 {
						wakeAt = 1
					}
					if res.nextWakeMS == 0 || wakeAt < res.nextWakeMS {
						res.nextWakeMS = wakeAt
					}
				}
			}

			consider := func(ev stqueue.ReadyEvent) {
				if !pointerMatchesScopeFilter(ev.Pointer, filter) {
					return
				}
				if _, skipped := skipPtrs[ev.Pointer]; skipped {
					updateNextWake(ev)
					return
				}
				candidates = append(candidates, probeCandidate{
					part:  p,
					epoch: ep,
					ev:    ev,
				})
				if ev.AwaitingConfirm || ev.Count <= 0 || ev.MinAtMS > cutoffMS {
					updateNextWake(ev)
				}
			}

			for _, ev := range p.qv2.ReadyPointers() {
				consider(ev)
			}

			// Inspect parked pointers via authoritative ExpiredParkedReadyEvents
			// (which handles ProvisionalCount, Sequential, pause state, and
			// stamps EventSeq under st.mu) and use ParkedPointersSnapshot only
			// to compute nextWakeMS for non-paused future parks.
			expParked, hasFutureParked := p.qv2.ExpiredParkedReadyEvents(nowMS)
			for _, ev := range expParked {
				consider(ev)
			}
			if hasFutureParked {
				for _, info := range p.qv2.ParkedPointersSnapshot() {
					if info.WakeAtMS <= nowMS {
						continue
					}
					if !pointerMatchesScopeFilter(info.Pointer, filter) {
						continue
					}
					if isQueuePointerPaused(p.qv2, info.Pointer) {
						continue
					}
					if res.nextWakeMS == 0 || info.WakeAtMS < res.nextWakeMS {
						res.nextWakeMS = info.WakeAtMS
					}
				}
			}
		}
		return nil
	})

	g.readyPublishMu.Lock()
	defer g.readyPublishMu.Unlock()
	if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
		return readyProbeResult{}
	}
	if len(candidates) > 0 {
		partActive := make(map[*queueGroupPartition]bool, 4)
		validEvents := make([]stqueue.ReadyEvent, 0, len(candidates))
		ownerByPtr := make(map[stqueue.PointerKey]partition.PartitionID, len(candidates))
		for _, c := range candidates {
			ok, seen := partActive[c.part]
			if !seen {
				ok = c.part.isActiveForReady()
				partActive[c.part] = ok
			}
			if !ok {
				continue
			}
			validEvents = append(validEvents, c.ev)
			ownerByPtr[c.ev.Pointer] = c.part.PartID
			if !c.ev.AwaitingConfirm && c.ev.Count > 0 && c.ev.MinAtMS <= cutoffMS {
				if !res.hasDirect || betterDirectCandidate(c.ev, res.directEv) {
					res.hasDirect = true
					res.directEv = c.ev
					res.directPartID = c.part.PartID
					res.directEpoch = c.epoch
				}
			}
		}
		if len(validEvents) > 0 {
			var accepted []stqueue.PointerKey
			res.seeded, accepted = g.readyHub.SeedOverflowReadyAtSyncGen(validEvents, true, cutoffMS, startSyncGen)
			for _, ptr := range accepted {
				if pid, ok := ownerByPtr[ptr]; ok {
					g.notePointerPartition(ptr, pid)
				}
			}
		}
	}
	return res
}

func betterDirectCandidate(a, b stqueue.ReadyEvent) bool {
	if a.Priority != b.Priority {
		return a.Priority > b.Priority
	}
	return a.MinAtMS < b.MinAtMS
}

func pointerMatchesScopeFilter(ptr stqueue.PointerKey, filter stqueue.ScopeFilter) bool {
	if filter.IsZero() {
		return true
	}
	switch filter.Level {
	case stqueue.ScopeLevelL1:
		return ptr.Scope.L1 == filter.ScopeID
	case stqueue.ScopeLevelL2:
		return ptr.Scope.L2 == filter.ScopeID
	case stqueue.ScopeLevelL3:
		return ptr.Scope.L3 == filter.ScopeID
	case stqueue.ScopeLevelL4:
		return ptr.Scope.L4 == filter.ScopeID
	default:
		return false
	}
}

func (g *QueueGroup) partitionHasPointerPinned(part *queueGroupPartition, ptr stqueue.PointerKey) bool {
	if g == nil || g.rt == nil || part == nil {
		return false
	}
	var found bool
	_ = g.rt.WithEngine(func(shard.Engine) error {
		if !part.Retired.Load() && part.qv2 != nil {
			_, found = part.qv2.LookupQueueID(ptr)
		}
		return nil
	})
	return found
}

func (g *QueueGroup) resolvePointerPriorityPinned(part *queueGroupPartition, ptr stqueue.PointerKey) uint16 {
	prio := uint16(stqueue.DefaultScopePriority)
	if g == nil || g.rt == nil || part == nil {
		return prio
	}
	_ = g.rt.WithEngine(func(shard.Engine) error {
		if !part.Retired.Load() && part.qv2 != nil {
			prio = part.qv2.ResolvePriority(ptr)
		}
		return nil
	})
	return prio
}

func (g *QueueGroup) isPointerPausedPinned(part *queueGroupPartition, ptr stqueue.PointerKey) bool {
	if g == nil || g.rt == nil || part == nil {
		return false
	}
	var paused bool
	_ = g.rt.WithEngine(func(shard.Engine) error {
		if !part.Retired.Load() && part.qv2 != nil {
			paused = isQueuePointerPaused(part.qv2, ptr)
		}
		return nil
	})
	return paused
}

func (g *QueueGroup) pruneEmptyPointerCachesPinned(part *queueGroupPartition, ptr stqueue.PointerKey) {
	if g == nil || g.rt == nil || part == nil {
		return
	}
	var empty bool
	_ = g.rt.WithEngine(func(shard.Engine) error {
		if part.Retired.Load() || part.qv2 == nil {
			return nil
		}
		hotLen, coldCount, inProg, provCnt, parked, exists := part.qv2.PointerCounts(ptr)
		empty = !exists || (hotLen == 0 && coldCount == 0 && inProg == 0 && provCnt == 0 && !parked)
		return nil
	})
	if empty {
		g.readyPublishMu.Lock()
		defer g.readyPublishMu.Unlock()
		if g.readyHub == nil || !g.readyHub.HasPointer(ptr) {
			part.deleteQueueIDPointer(ptr)
			g.deletePointerPartition(ptr, part.PartID)
		}
	}
}

func (g *QueueGroup) findActivePartitionForPointer(ptr stqueue.PointerKey) (partition.PartitionID, partition.OwnershipEpoch, bool) {
	if pid, ok := g.lookupPointerPartition(ptr); ok {
		if p := g.partition(pid); p != nil {
			if ep, active := p.activePrimaryEpoch(); active && g.partitionHasPointerPinned(p, ptr) {
				return p.PartID, ep, true
			}
		}
	}
	for _, p := range g.sortedPartitionsSnapshot() {
		if ep, active := p.activePrimaryEpoch(); active && g.partitionHasPointerPinned(p, ptr) {
			func() {
				g.readyPublishMu.Lock()
				defer g.readyPublishMu.Unlock()
				if g.rt != nil && !g.rt.Closed() && !g.rt.Fenced() && !g.rt.Wiping() &&
					g.Role() == queueengine.RolePrimary && !p.Retired.Load() && p.isActiveForReady() {
					g.notePointerPartition(ptr, p.PartID)
				}
			}()
			return p.PartID, ep, true
		}
	}
	return 0, 0, false
}

func isChanClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (g *QueueGroup) mergedPrimaryAbortCh(extraWakeCh <-chan struct{}) (<-chan struct{}, func()) {
	pCh := g.primaryAbortCh()
	fCh := g.FenceCh()
	if isChanClosed(pCh) {
		return pCh, func() {}
	}
	if isChanClosed(fCh) {
		return fCh, func() {}
	}
	if isChanClosed(extraWakeCh) {
		return extraWakeCh, func() {}
	}
	if extraWakeCh == nil {
		if pCh == nil {
			return fCh, func() {}
		}
		if fCh == nil {
			return pCh, func() {}
		}
	}

	out := make(chan struct{})
	done := make(chan struct{})
	go func() {
		select {
		case <-pCh:
			close(out)
		case <-fCh:
			close(out)
		case <-extraWakeCh:
			close(out)
		case <-done:
		}
	}()
	var once sync.Once
	return out, func() {
		once.Do(func() { close(done) })
	}
}

func waitClockWithAbortAndWake(
	ctx context.Context,
	clk sys.Clock,
	abortCh <-chan struct{},
	wakeCh <-chan struct{},
	d time.Duration,
) error {
	if isChanClosed(wakeCh) {
		return nil
	}
	if d <= 0 {
		return queueengine.ErrWaitTimeout
	}
	timerCh := make(chan struct{})
	var once sync.Once
	tm := clk.AfterFunc(d, func() {
		once.Do(func() { close(timerCh) })
	})
	defer tm.Stop()

	select {
	case <-ctx.Done():
		return contextCauseOrErr(ctx)
	case <-wakeCh:
		return nil
	case <-abortCh:
		return queueengine.ErrWaitAborted
	case <-timerCh:
		return queueengine.ErrWaitTimeout
	}
}

func isPartitionUnavailableErr(err error) bool {
	return errors.Is(err, ErrPartNotFound) ||
		errors.Is(err, ErrPartFrozen) ||
		errors.Is(err, ErrPartReclaimed) ||
		errors.Is(err, ErrPartStaleEpoch) ||
		errors.Is(err, ErrPartFutureEpoch)
}

func claimWorkCutoffMS(nowMS, lookaheadMS int64) int64 {
	if lookaheadMS <= 0 {
		return nowMS
	}
	if nowMS > math.MaxInt64-lookaheadMS {
		return math.MaxInt64
	}
	return nowMS + lookaheadMS
}

func convertClaimedItems(src []queueengine.ClaimedItem, nowMS int64) []stqueue.ClaimedItem {
	out := make([]stqueue.ClaimedItem, len(src))
	for i := range src {
		it := &src[i]
		waitMS := max(int64(0), nowMS-it.AtMS)
		out[i] = stqueue.ClaimedItem{
			Pointer:             it.Pointer,
			ItemID:              it.ItemID,
			ItemIDHash:          it.ItemKey,
			GroupID:             it.GroupID,
			AtMS:                it.AtMS,
			EnqueueLSN:          it.EnqueueSeq,
			Flags:               it.Flags,
			ConstraintKeys:      it.ConstraintKeys,
			Payload:             it.Payload,
			LeaseToken:          it.Token.Token,
			LogicalToken:        it.Token,
			LeaseExpiresAtMS:    it.LeaseExpiresAtMS,
			ClientID:            it.ClientID,
			Provisional:         it.Provisional,
			Attempt:             it.Attempt,
			ScavengeCount:       it.ScavengeCount,
			ProvisionalExpiries: it.ProvisionalExpiries,
			SystemLatencyMS:     waitMS,
			SojournLatencyMS:    waitMS,
		}
	}
	return out
}

func claimWorkMinLeaseExpiry(items []stqueue.ClaimedItem, req stqueue.ClaimWorkReq, nowMS int64) int64 {
	var minExp int64
	for i := range items {
		exp := items[i].LeaseExpiresAtMS
		if exp > 0 && (minExp == 0 || exp < minExp) {
			minExp = exp
		}
	}
	if minExp > 0 {
		return minExp
	}
	ttl := req.LeaseTTLMS
	if ttl <= 0 {
		if req.Provisional {
			ttl = stqueue.DefaultProvisionalTTLMS
		} else {
			ttl = stqueue.DefaultLeaseTTLMS
		}
	}
	return nowMS + ttl
}

// -----------------------------------------------------------------------------
// Wire-Protocol Lease Resolution & ClaimWorkNode Helpers
// -----------------------------------------------------------------------------

func (g *QueueGroup) resolveLeaseTokenMaybeFlush(
	ctx context.Context,
	part *queueGroupPartition,
	itemKey stqueue.ItemKey,
	rawTok uint64,
) (tok stqueue.LogicalLeaseToken, scope stqueue.ScopePath, expiresAtMS int64, isProvisional bool, ok bool, err error) {
	tok, scope, expiresAtMS, isProvisional, ok = part.qv2.ResolveLeaseToken(itemKey, rawTok)
	if !ok && g.deferEngineApply && g.needsFlushForPartition(part.PartID) {
		if ferr := g.FlushPendingReplicatedContext(ctx); ferr != nil {
			return tok, scope, expiresAtMS, isProvisional, false, ferr
		}
		tok, scope, expiresAtMS, isProvisional, ok = part.qv2.ResolveLeaseToken(itemKey, rawTok)
	}
	return tok, scope, expiresAtMS, isProvisional, ok, nil
}

func (g *QueueGroup) resolveAndValidateWireLeaseToken(
	ctx context.Context,
	part *queueGroupPartition,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	itemKey stqueue.ItemKey,
	rawTok uint64,
	logicalTok stqueue.LogicalLeaseToken,
) (tok stqueue.LogicalLeaseToken, scope stqueue.ScopePath, expiresAtMS int64, isProvisional bool, err error) {
	hasLogical := hasLogicalLeaseToken(logicalTok)
	if hasLogical {
		if verr := logicalTok.ValidateForPartition(partID, part.qv2.OwnershipEpoch()); verr != nil {
			return stqueue.LogicalLeaseToken{}, stqueue.ScopePath{}, 0, false, partgroup.MapEpochErr(verr)
		}
		rawTok = logicalTok.Token
	}
	resolved, scope, expiresAtMS, isProvisional, ok, err := g.resolveLeaseTokenMaybeFlush(ctx, part, itemKey, rawTok)
	if err != nil {
		return stqueue.LogicalLeaseToken{}, scope, 0, false, err
	}
	if !ok {
		if hasLogical {
			return logicalTok, scope, 0, false, nil
		}
		return stqueue.LogicalLeaseToken{
			PartitionID:    partID,
			OwnershipEpoch: reqEpoch,
			Token:          rawTok,
		}, scope, 0, false, nil
	}
	if hasLogical && (resolved.PartitionID != logicalTok.PartitionID || resolved.OwnershipEpoch != logicalTok.OwnershipEpoch) {
		return stqueue.LogicalLeaseToken{}, scope, 0, false, stqueue.ErrInvalidLease
	}
	return resolved, scope, expiresAtMS, isProvisional, nil
}

// ConfirmLeaseWire resolves rawTok (a v2 local volatile or confirmed token) on
// partID, promotes the provisional lease to a replicated confirmed lease, and
// returns its lease expiry and pointer scope.
func (g *QueueGroup) ConfirmLeaseWire(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	itemKey stqueue.ItemKey,
	rawTok uint64,
	leaseTTLMS int64,
	clientID string,
) (int64, stqueue.ScopePath, error) {
	return g.ConfirmLeaseLogicalWire(ctx, partID, reqEpoch, itemKey, rawTok, stqueue.LogicalLeaseToken{}, leaseTTLMS, clientID)
}

// ConfirmLeaseLogicalWire validates an optional LogicalLeaseToken, promotes the
// provisional lease to a replicated confirmed lease, and returns its expiry and scope.
func (g *QueueGroup) ConfirmLeaseLogicalWire(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	itemKey stqueue.ItemKey,
	rawTok uint64,
	logicalTok stqueue.LogicalLeaseToken,
	leaseTTLMS int64,
	clientID string,
) (int64, stqueue.ScopePath, error) {
	part, err := g.preparePrimaryWrite(ctx, partID, reqEpoch)
	if err != nil {
		return 0, stqueue.ScopePath{}, err
	}
	defer part.EndWrite()

	tok, scope, _, _, err := g.resolveAndValidateWireLeaseToken(ctx, part, partID, reqEpoch, itemKey, rawTok, logicalTok)
	if err != nil {
		return 0, scope, err
	}
	resp, err := part.qv2.ConfirmLease(ctx, queueengine.ConfirmLeaseReq{
		ItemKey:    itemKey,
		Token:      tok,
		LeaseTTLMS: leaseTTLMS,
		ClientID:   clientID,
	})
	if err != nil {
		return 0, scope, err
	}
	return resp.LeaseExpiresAtMS, scope, nil
}

// ExtendLeaseWire resolves rawTok (either replicated token, original ProvToken,
// or volatile provisional token when confirm==true) on partID, confirms or
// extends the lease, and returns the updated expiry and pointer scope.
func (g *QueueGroup) ExtendLeaseWire(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	itemKey stqueue.ItemKey,
	rawTok uint64,
	newTTLMS int64,
	clientID string,
	confirm bool,
) (int64, stqueue.ScopePath, error) {
	return g.ExtendLeaseLogicalWire(ctx, partID, reqEpoch, itemKey, rawTok, stqueue.LogicalLeaseToken{}, newTTLMS, clientID, confirm)
}

// ExtendLeaseLogicalWire validates an optional LogicalLeaseToken, confirms or
// extends the lease on partID, and returns the updated expiry and pointer scope.
func (g *QueueGroup) ExtendLeaseLogicalWire(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	itemKey stqueue.ItemKey,
	rawTok uint64,
	logicalTok stqueue.LogicalLeaseToken,
	newTTLMS int64,
	clientID string,
	confirm bool,
) (int64, stqueue.ScopePath, error) {
	part, err := g.preparePrimaryWrite(ctx, partID, reqEpoch)
	if err != nil {
		return 0, stqueue.ScopePath{}, err
	}
	defer part.EndWrite()

	tok, scope, _, isProv, err := g.resolveAndValidateWireLeaseToken(ctx, part, partID, reqEpoch, itemKey, rawTok, logicalTok)
	if err != nil {
		return 0, scope, err
	}
	if confirm && isProv {
		resp, err := part.qv2.ConfirmLease(ctx, queueengine.ConfirmLeaseReq{
			ItemKey:    itemKey,
			Token:      tok,
			LeaseTTLMS: newTTLMS,
			ClientID:   clientID,
		})
		if err != nil {
			return 0, scope, err
		}
		return resp.LeaseExpiresAtMS, scope, nil
	}
	expMS, err := part.qv2.ExtendLeaseWithExpiry(ctx, queueengine.ExtendLeaseReq{
		ItemKey:       itemKey,
		Token:         tok,
		NewLeaseTTLMS: newTTLMS,
		ClientID:      clientID,
	})
	if err != nil {
		return 0, scope, err
	}
	return expMS, scope, nil
}

// AckLeaseWire resolves rawTok (replicated token or confirmed lease's original
// ProvToken) on partID and acknowledges the lease.
func (g *QueueGroup) AckLeaseWire(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	itemKey stqueue.ItemKey,
	rawTok uint64,
	clientID string,
	idemTTLMS int64,
) (stqueue.ScopePath, error) {
	return g.AckLeaseLogicalWire(ctx, partID, reqEpoch, itemKey, rawTok, stqueue.LogicalLeaseToken{}, clientID, idemTTLMS)
}

// AckLeaseLogicalWire validates an optional LogicalLeaseToken and acknowledges
// the lease on partID.
func (g *QueueGroup) AckLeaseLogicalWire(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	itemKey stqueue.ItemKey,
	rawTok uint64,
	logicalTok stqueue.LogicalLeaseToken,
	clientID string,
	idemTTLMS int64,
) (stqueue.ScopePath, error) {
	part, err := g.preparePrimaryWrite(ctx, partID, reqEpoch)
	if err != nil {
		return stqueue.ScopePath{}, err
	}
	defer part.EndWrite()

	tok, scope, _, _, err := g.resolveAndValidateWireLeaseToken(ctx, part, partID, reqEpoch, itemKey, rawTok, logicalTok)
	if err != nil {
		return scope, err
	}
	err = part.qv2.AckLease(ctx, queueengine.AckLeaseReq{
		ItemKey:          itemKey,
		Token:            tok,
		ClientID:         clientID,
		IdempotencyTTLMS: idemTTLMS,
	})
	return scope, err
}

// RequeueWire resolves rawTok (replicated token or confirmed lease's original
// ProvToken) on partID and requeues the leased item.
func (g *QueueGroup) RequeueWire(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	req stqueue.RequeueReq,
	rawTok uint64,
) (stqueue.ScopePath, error) {
	return g.RequeueLogicalWire(ctx, partID, reqEpoch, req, rawTok, stqueue.LogicalLeaseToken{})
}

// RequeueLogicalWire validates an optional LogicalLeaseToken and requeues the
// leased item on partID.
func (g *QueueGroup) RequeueLogicalWire(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	req stqueue.RequeueReq,
	rawTok uint64,
	logicalTok stqueue.LogicalLeaseToken,
) (stqueue.ScopePath, error) {
	part, err := g.preparePrimaryWrite(ctx, partID, reqEpoch)
	if err != nil {
		return stqueue.ScopePath{}, err
	}
	defer part.EndWrite()

	if req.NewPointer != nil {
		return stqueue.ScopePath{}, fmt.Errorf("cluster: queue requeue does not support NewPointer: %w", stqueue.ErrInvalidArg)
	}
	tok, scope, _, _, err := g.resolveAndValidateWireLeaseToken(ctx, part, partID, reqEpoch, req.ItemIDHash, rawTok, logicalTok)
	if err != nil {
		return scope, err
	}
	err = part.qv2.Requeue(ctx, queueengine.RequeueReq{
		ItemKey:        req.ItemIDHash,
		Token:          tok,
		NewAtMS:        req.NewAtMS,
		Attempt:        req.Attempt,
		Flags:          req.Flags,
		ReplacePayload: req.ReplacePayload,
		Payload:        req.Payload,
		ClientID:       req.ClientID,
	})
	return scope, err
}

// CommitLeaseWire resolves rawTok (replicated token or confirmed lease's
// original ProvToken) on partID, atomically acknowledges req.Ack and enqueues
// req.Next, and returns the converted enqueue results and scope.
func (g *QueueGroup) CommitLeaseWire(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	req stqueue.CommitLeaseReq,
	rawTok uint64,
) ([]stqueue.EnqueueResp, stqueue.ScopePath, error) {
	return g.CommitLeaseLogicalWire(ctx, partID, reqEpoch, req, rawTok, stqueue.LogicalLeaseToken{})
}

// CommitLeaseLogicalWire validates an optional LogicalLeaseToken and atomically
// acknowledges req.Ack and enqueues req.Next on partID.
func (g *QueueGroup) CommitLeaseLogicalWire(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	req stqueue.CommitLeaseReq,
	rawTok uint64,
	logicalTok stqueue.LogicalLeaseToken,
) ([]stqueue.EnqueueResp, stqueue.ScopePath, error) {
	part, err := g.preparePrimaryWrite(ctx, partID, reqEpoch)
	if err != nil {
		return nil, stqueue.ScopePath{}, err
	}
	defer part.EndWrite()

	tok, scope, _, _, err := g.resolveAndValidateWireLeaseToken(ctx, part, partID, reqEpoch, req.Ack.ItemIDHash, rawTok, logicalTok)
	if err != nil {
		return nil, scope, err
	}
	v2Resps, err := part.qv2.CommitLease(ctx, queueengine.CommitLeaseReq{
		Ack: queueengine.AckLeaseReq{
			ItemKey:          req.Ack.ItemIDHash,
			Token:            tok,
			ClientID:         req.Ack.ClientID,
			IdempotencyTTLMS: req.Ack.IdempotencyTTLMS,
		},
		Next: req.Next,
	})
	if err != nil {
		return nil, scope, err
	}
	out := make([]stqueue.EnqueueResp, len(v2Resps))
	for i := range v2Resps {
		out[i] = stqueue.EnqueueResp{
			LSN:             uint64(v2Resps[i].Seq),
			ItemIDHash:      v2Resps[i].ItemKey,
			ExistingGroupID: v2Resps[i].ExistingGroupID,
		}
	}
	return out, scope, nil
}

// ResolvePartitionForLease locates the active primary partition hosting an
// active (confirmed or volatile provisional) lease for (itemKey, rawTok).
// Under DeferEngineApply=true, if the fast scan misses and committed records
// have not yet applied into engine state, it flushes pending replicated
// records first and re-scans before returning false.
func (g *QueueGroup) ResolvePartitionForLease(
	ctx context.Context,
	itemKey stqueue.ItemKey,
	rawTok uint64,
) (partition.PartitionID, partition.OwnershipEpoch, bool) {
	if g == nil || g.rt == nil || rawTok == 0 {
		return 0, 0, false
	}
	scan := func() (partition.PartitionID, partition.OwnershipEpoch, bool) {
		var (
			foundPID   partition.PartitionID
			foundEpoch partition.OwnershipEpoch
			found      bool
		)
		_ = g.rt.WithEngine(func(shard.Engine) error {
			for _, p := range g.sortedPartitionsSnapshot() {
				if p.Retired.Load() {
					continue
				}
				p.Mu.RLock()
				rec := p.Reclaimed
				ep := p.LocalEpoch
				qv2 := p.qv2
				p.Mu.RUnlock()
				if rec || qv2 == nil || !ep.Valid() {
					continue
				}
				if _, _, _, _, ok := qv2.ResolveLeaseToken(itemKey, rawTok); ok {
					foundPID = p.PartID
					foundEpoch = ep
					found = true
					return nil
				}
			}
			return nil
		})
		return foundPID, foundEpoch, found
	}
	if pid, ep, ok := scan(); ok {
		return pid, ep, true
	}
	if g.deferEngineApply && g.rt.AppliedLSN() < g.rt.CommittedLSN() {
		if ctx == nil {
			ctx = context.Background()
		}
		if err := g.FlushPendingReplicatedContext(ctx); err == nil {
			return scan()
		}
	}
	return 0, 0, false
}

// ReleaseVolatileTokens drops primary-local volatile provisional reservations
// for items on partID (or across all active partitions when !partID.Valid()).
func (g *QueueGroup) ReleaseVolatileTokens(partID partition.PartitionID, items []stqueue.ClaimedItem) {
	if g == nil || g.rt == nil || g.rt.Closed() || len(items) == 0 {
		return
	}
	_ = g.rt.WithEngine(func(shard.Engine) error {
		if partID.Valid() {
			if p := g.partition(partID); p != nil && !p.Retired.Load() && p.qv2 != nil {
				p.qv2.ReleaseVolatileTokens(items)
			}
			return nil
		}
		for _, p := range g.sortedPartitionsSnapshot() {
			if !p.Retired.Load() && p.qv2 != nil {
				p.qv2.ReleaseVolatileTokens(items)
			}
		}
		return nil
	})
}

// PruneClaimReplays prunes expired entries from all mounted partitions'
// ClaimWork replay caches.
func (g *QueueGroup) PruneClaimReplays(nowMS int64) {
	if g == nil {
		return
	}
	for _, p := range g.sortedPartitionsSnapshot() {
		p.claimReplayMu.RLock()
		cr := p.claimReplay
		p.claimReplayMu.RUnlock()
		if cr != nil {
			cr.PruneExpired(nowMS)
		}
	}
}

// NextReadyWakeMS returns the earliest upcoming due or unpark timestamp across
// ReadyHub and active primary partitions (used by node-wide ClaimWorkNode
// waiters to schedule exact wake timers for delayed cold and hot jobs).
// Strictly read-only: never mutates ReadyHub selectSeq, rotation state,
// deferred entries, or ptrToPart.
func (g *QueueGroup) NextReadyWakeMS(nowMS, lookaheadMS int64) int64 {
	if g == nil || g.rt == nil || g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
		return 0
	}
	var earliest int64
	if g.readyHub != nil {
		hubNextMS, hasDue := g.readyHub.PeekNextWakeMS(nowMS, lookaheadMS)
		if hasDue {
			return nowMS
		}
		if hubNextMS > 0 {
			earliest = hubNextMS
		}
	}
	cutoffMS := claimWorkCutoffMS(nowMS, lookaheadMS)
	var foundDue bool
	_ = g.rt.WithEngine(func(shard.Engine) error {
		if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queueengine.RolePrimary {
			return nil
		}
		foldEvent := func(ev stqueue.ReadyEvent) bool {
			if !ev.AwaitingConfirm && ev.Count > 0 && ev.MinAtMS <= cutoffMS {
				foundDue = true
				return true
			}
			if ev.AwaitingConfirm {
				if ev.ProvisionalLeaseUntilMS <= nowMS {
					foundDue = true
					return true
				}
				if earliest == 0 || ev.ProvisionalLeaseUntilMS < earliest {
					earliest = ev.ProvisionalLeaseUntilMS
				}
			} else if ev.MinAtMS > cutoffMS {
				wakeAt := ev.MinAtMS - lookaheadMS
				if wakeAt <= 0 {
					wakeAt = 1
				}
				if earliest == 0 || wakeAt < earliest {
					earliest = wakeAt
				}
			}
			return false
		}
		for _, p := range g.sortedPartitionsSnapshot() {
			if _, active := p.activePrimaryEpoch(); !active || p.qv2 == nil {
				continue
			}
			for _, ev := range p.qv2.ReadyPointers() {
				if foldEvent(ev) {
					return nil
				}
			}
			expParked, hasFutureParked := p.qv2.ExpiredParkedReadyEvents(nowMS)
			for _, ev := range expParked {
				if foldEvent(ev) {
					return nil
				}
			}
			if hasFutureParked {
				for _, info := range p.qv2.ParkedPointersSnapshot() {
					if info.WakeAtMS <= nowMS {
						continue
					}
					if isQueuePointerPaused(p.qv2, info.Pointer) {
						continue
					}
					if earliest == 0 || info.WakeAtMS < earliest {
						earliest = info.WakeAtMS
					}
				}
			}
		}
		return nil
	})
	if foundDue {
		return nowMS
	}
	return earliest
}
