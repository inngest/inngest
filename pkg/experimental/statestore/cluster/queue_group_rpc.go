package cluster

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/latency"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	queueGroupClaimTransientDeferMS = 10
	queueGroupClaimBusyBackoff      = 5 * time.Millisecond
	queueGroupClaimMaxPruneSpins    = 16
	promoteDueColdBatchLimit        = 256
)

// queueGroupReadySink bridges a mounted queuev2.Partition's readiness
// notifications to the QueueGroup's ReadyHub strictly outside ReadyHub.mu so
// lockrank ordering (QueueTracker [16] then QueueReady [35]) is always preserved
// and follower replays never pollute the ReadyHub.
type queueGroupReadySink struct {
	group *QueueGroup
	part  *queueGroupPartition
	hub   *queueengine.ReadyHub
}

func (s queueGroupReadySink) OnPointerReady(ptr stqueue.PointerKey, minAtMS int64, count int64) {
	if s.hub == nil || s.group == nil || s.part == nil {
		return
	}
	if s.group.Role() != queuev2.RolePrimary || s.part.retired.Load() || s.part.qv2 == nil {
		return
	}
	if !s.part.isActiveForReady() {
		return
	}
	if isQueueV2PointerPaused(s.part.qv2, ptr) {
		return
	}
	prio := s.part.qv2.ResolvePriority(ptr)
	if qid, ok := s.part.qv2.LookupQueueID(ptr); ok {
		s.part.noteQueueIDPointer(qid, ptr)
	}
	s.group.notePointerPartition(ptr, s.part.partID)
	s.group.readyNotifyGen.Add(1)
	s.hub.OnReadyEvent(stqueue.ReadyEvent{
		Kind:     stqueue.ReadyEventReady,
		Pointer:  ptr,
		MinAtMS:  minAtMS,
		Count:    count,
		Priority: prio,
	})
	s.part.signalWake()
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
		if p.retired.Load() {
			continue
		}
		p.qidPtrMu.RLock()
		total += len(p.qidToPtr)
		p.qidPtrMu.RUnlock()
	}
	return total
}

func (s queueGroupReadySink) OnPointerEmpty(ptr stqueue.PointerKey) {
	if s.part != nil {
		s.part.deleteQueueIDPointer(ptr)
	}
	if s.hub == nil || s.group == nil || s.part == nil {
		return
	}
	if s.group.Role() != queuev2.RolePrimary || s.part.retired.Load() || !s.part.isActiveForReady() {
		return
	}
	s.group.deletePointerPartition(ptr, s.part.partID)
	s.hub.OnPointerEmpty(ptr)
}

func (s queueGroupReadySink) OnPointerParked(ptr stqueue.PointerKey, wakeAtMS int64) {
	if s.hub == nil || s.group == nil || s.part == nil {
		return
	}
	if s.group.Role() != queuev2.RolePrimary || s.part.retired.Load() || !s.part.isActiveForReady() {
		return
	}
	s.hub.OnPointerParked(ptr, wakeAtMS)
}

func (s queueGroupReadySink) OnPointerUnparked(ptr stqueue.PointerKey, minAtMS int64, count int64) {
	s.OnPointerReady(ptr, minAtMS, count)
}

func isQueueV2PointerPaused(qv2 *queuev2.Partition, ptr stqueue.PointerKey) bool {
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
	if p == nil || p.retired.Load() {
		return false
	}
	p.mu.RLock()
	ok := !p.reclaimed && !p.reclaimFencing &&
		!p.frozen && !p.freezeFencing &&
		p.active && p.localEpoch.Valid() &&
		p.cpActivatedEpoch >= p.localEpoch
	p.mu.RUnlock()
	return ok
}

func (p *queueGroupPartition) activePrimaryEpoch() (partition.OwnershipEpoch, bool) {
	if p == nil || p.retired.Load() {
		return 0, false
	}
	p.mu.RLock()
	ok := !p.reclaimed && !p.reclaimFencing &&
		!p.frozen && !p.freezeFencing &&
		p.active && p.localEpoch.Valid() &&
		p.cpActivatedEpoch >= p.localEpoch
	ep := p.localEpoch
	p.mu.RUnlock()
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

func (p *queueGroupPartition) ensureClaimReplay() *queueengine.ClaimWorkReplayCache {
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
	}
	cr = p.claimReplay
	p.claimReplayMu.Unlock()
	return cr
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
	p.claimReplayMu.Lock()
	clear(p.claimReplayEpoch)
	p.claimReplayMu.Unlock()
}

func (p *queueGroupPartition) recordClaimReplayEpoch(
	key queueengine.ClaimWorkNonceKey,
	epoch partition.OwnershipEpoch,
	gen uint64,
) {
	if p == nil {
		return
	}
	p.claimReplayMu.Lock()
	if p.claimReplayEpoch == nil {
		p.claimReplayEpoch = make(map[queueengine.ClaimWorkNonceKey]claimReplayEpochEntry)
	}
	p.claimReplayEpoch[key] = claimReplayEpochEntry{epoch: epoch, gen: gen}
	p.claimReplayMu.Unlock()
}

func (p *queueGroupPartition) deleteClaimReplayEpochIfMatch(
	key queueengine.ClaimWorkNonceKey,
	epoch partition.OwnershipEpoch,
	gen uint64,
) {
	if p == nil {
		return
	}
	p.claimReplayMu.Lock()
	if cur, ok := p.claimReplayEpoch[key]; ok && cur.epoch == epoch && cur.gen == gen {
		delete(p.claimReplayEpoch, key)
	}
	p.claimReplayMu.Unlock()
}

func (p *queueGroupPartition) lookupClaimReplayEpoch(
	key queueengine.ClaimWorkNonceKey,
) (claimReplayEpochEntry, bool) {
	if p == nil {
		return claimReplayEpochEntry{}, false
	}
	p.claimReplayMu.RLock()
	ent, ok := p.claimReplayEpoch[key]
	p.claimReplayMu.RUnlock()
	return ent, ok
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

func (g *QueueGroup) deletePointerPartition(ptr stqueue.PointerKey, partID partition.PartitionID) {
	g.ptrPartMu.Lock()
	if cur, ok := g.ptrToPart[ptr]; ok && cur == partID {
		delete(g.ptrToPart, ptr)
	}
	g.ptrPartMu.Unlock()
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
	g.ptrPartMu.Unlock()
	return evicted
}

func (g *QueueGroup) clearPtrToPart() {
	g.ptrPartMu.Lock()
	clear(g.ptrToPart)
	g.ptrPartMu.Unlock()
}

func (g *QueueGroup) evictPartitionFromReadyHub(partID partition.PartitionID, part *queueGroupPartition) {
	if g == nil {
		return
	}
	evicted := g.purgePointerPartitionsFor(partID)
	if part != nil && g.rt != nil && !g.rt.Closed() {
		_ = g.rt.WithEngine(func(shard.Engine) error {
			if !part.retired.Load() && part.qv2 != nil {
				for _, ps := range part.qv2.ListPointers(stqueue.ScopePath{}, 0) {
					evicted = append(evicted, ps.Pointer)
				}
			}
			return nil
		})
	}
	g.evictPointersAndWakeHub(evicted, part)
}

// evictPartitionFromReadyHubDirect is used from applyControlEntryToEngine
// (already executing inside applyUpTo under RuntimeApply) so it does not
// re-enter g.rt.WithEngine.
func (g *QueueGroup) evictPartitionFromReadyHubDirect(partID partition.PartitionID, part *queueGroupPartition) {
	if g == nil {
		return
	}
	evicted := g.purgePointerPartitionsFor(partID)
	if part != nil && !part.retired.Load() && part.qv2 != nil {
		for _, ps := range part.qv2.ListPointers(stqueue.ScopePath{}, 0) {
			evicted = append(evicted, ps.Pointer)
		}
	}
	g.evictPointersAndWakeHub(evicted, part)
}

func (g *QueueGroup) evictPointersAndWakeHub(evicted []stqueue.PointerKey, part *queueGroupPartition) {
	if g.readyHub != nil {
		if len(evicted) > 0 {
			seen := make(map[stqueue.PointerKey]struct{}, len(evicted))
			for _, ptr := range evicted {
				if _, dup := seen[ptr]; dup {
					continue
				}
				seen[ptr] = struct{}{}
				g.readyHub.OnPointerEmpty(ptr)
			}
		}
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
	if g == nil || g.rt == nil || g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
		return 0, stqueue.ClaimWorkResp{}, false
	}
	for _, p := range g.sortedPartitionsSnapshot() {
		ep, active := p.activePrimaryEpoch()
		if !active {
			continue
		}
		part, tok, err := g.PartitionForAccess(p.partID, ep, true)
		if err != nil {
			continue
		}
		part.claimReplayMu.RLock()
		cr := part.claimReplay
		part.claimReplayMu.RUnlock()
		if cr == nil {
			continue
		}
		cached, hit := cr.Lookup(key, nowMS)
		if !hit {
			continue
		}
		curGen := cr.Gen()
		ent, hasEnt := part.lookupClaimReplayEpoch(key)
		if !hasEnt || ent.epoch != ep || ent.gen != curGen {
			continue
		}
		if part.CheckReadStillValid(tok) != nil || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
			continue
		}
		return p.partID, cached, true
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
	return p.ensureClaimReplay()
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
	if g == nil || g.rt == nil || g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
		return nil
	}
	parts := g.sortedPartitionsSnapshot()
	out := make([]partition.PartitionID, 0, len(parts))
	for _, p := range parts {
		if _, ok := p.activePrimaryEpoch(); ok {
			out = append(out, p.partID)
		}
	}
	return out
}

// PrimaryPartitionIDForGroup returns the primary active partition and its
// OwnershipEpoch for this QueueGroup (preferring PartitionID(GroupID) when
// active, otherwise the lowest active PartitionID).
func (g *QueueGroup) PrimaryPartitionIDForGroup() (partition.PartitionID, partition.OwnershipEpoch, bool) {
	if g == nil || g.rt == nil || g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
		return 0, 0, false
	}
	prefID := partition.PartitionID(g.groupID)
	if prefID.Valid() {
		if p := g.partition(prefID); p != nil {
			if ep, ok := p.activePrimaryEpoch(); ok {
				return p.partID, ep, true
			}
		}
	}
	for _, p := range g.sortedPartitionsSnapshot() {
		if ep, ok := p.activePrimaryEpoch(); ok {
			return p.partID, ep, true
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
	if g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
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

	if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
		return nil
	}

	type ptrOwner struct {
		ptr    stqueue.PointerKey
		partID partition.PartitionID
	}
	collectActive := func() ([]stqueue.ReadyEvent, []ptrOwner, bool, error) {
		var (
			events []stqueue.ReadyEvent
			owners []ptrOwner
			still  bool
		)
		err := g.rt.WithEngine(func(shard.Engine) error {
			if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
				return nil
			}
			still = true
			for _, p := range g.sortedPartitionsSnapshot() {
				if !p.isActiveForReady() || p.qv2 == nil {
					continue
				}
				evs := p.qv2.ReadyPointers()
				for _, ev := range evs {
					if qid, ok := p.qv2.LookupQueueID(ev.Pointer); ok {
						p.noteQueueIDPointer(qid, ev.Pointer)
					}
					events = append(events, ev)
					owners = append(owners, ptrOwner{ptr: ev.Pointer, partID: p.partID})
				}
			}
			return nil
		})
		return events, owners, still, err
	}

	genBefore := g.readyNotifyGen.Load()
	allEvents, owners, stillPrimary, err := collectActive()
	if err != nil {
		return mapQueueGroupErr(err)
	}
	if !stillPrimary || g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
		return nil
	}

	if !g.ownsReadyHub {
		// Shared ReadyHub: merge non-destructively so sibling groups sharing
		// the hub never have their ready pointers wiped.
		for _, o := range owners {
			g.notePointerPartition(o.ptr, o.partID)
		}
		for _, ev := range allEvents {
			if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
				return nil
			}
			g.readyHub.OnReadyEvent(ev)
		}
		return nil
	}

	for _, o := range owners {
		g.notePointerPartition(o.ptr, o.partID)
	}
	g.readyHub.SetResyncing(true)
	resyncEnded := false
	defer func() {
		if !resyncEnded {
			g.readyHub.SetResyncing(false)
		}
	}()
	if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
		return nil
	}
	g.readyHub.SyncReady(allEvents)
	g.readyHub.SetResyncing(false)
	resyncEnded = true

	// Re-merge if any live OnPointerReady raced with the snapshot pass so
	// concurrent enqueues are never dropped by SyncReady.
	if g.readyNotifyGen.Load() != genBefore {
		deltaEvents, deltaOwners, stillDelta, derr := collectActive()
		if derr != nil {
			return mapQueueGroupErr(derr)
		}
		if stillDelta && !g.rt.Closed() && !g.rt.Fenced() && !g.rt.Wiping() && g.Role() == queuev2.RolePrimary {
			for _, o := range deltaOwners {
				g.notePointerPartition(o.ptr, o.partID)
			}
			for _, ev := range deltaEvents {
				if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
					return nil
				}
				g.readyHub.OnReadyEvent(ev)
			}
		}
	}
	return nil
}

func (g *QueueGroup) syncPartitionReadyIntoHub(part *queueGroupPartition) {
	if g == nil || g.readyHub == nil || part == nil || g.rt == nil || g.rt.Closed() {
		return
	}
	if g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
		return
	}
	var events []stqueue.ReadyEvent
	err := g.rt.WithEngine(func(shard.Engine) error {
		if !part.isActiveForReady() || part.qv2 == nil {
			return nil
		}
		events = part.qv2.ReadyPointers()
		return nil
	})
	if err != nil {
		return
	}
	if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary || !part.isActiveForReady() {
		return
	}
	for _, ev := range events {
		if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary || !part.isActiveForReady() {
			return
		}
		g.notePointerPartition(ev.Pointer, part.partID)
		g.readyHub.OnReadyEvent(ev)
	}
}

func (g *QueueGroup) evictPausedPointersFromHub(part *queueGroupPartition) {
	if g == nil || g.readyHub == nil || part == nil || g.rt == nil || g.rt.Closed() {
		return
	}
	var pausedPtrs []stqueue.PointerKey
	err := g.rt.WithEngine(func(shard.Engine) error {
		if part.retired.Load() || part.qv2 == nil {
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
		g.readyHub.OnPointerEmpty(ptr)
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
	reclaimedBelow := g.reclaimedBelowFor(partID)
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
	part.mu.RLock()
	defer part.mu.RUnlock()
	if part.retired.Load() || part.reclaimed || part.reclaimFencing {
		return queueLocalPartitionInfo{
			state:          queueLocalPartReclaimed,
			localEpoch:     part.localEpoch,
			reclaimedBelow: reclaimedBelow,
		}
	}
	if part.freezeFencing || part.frozen {
		return queueLocalPartitionInfo{
			state:          queueLocalPartFrozen,
			localEpoch:     part.localEpoch,
			reclaimedBelow: reclaimedBelow,
		}
	}
	if part.active && part.localEpoch.Valid() && part.cpActivatedEpoch >= part.localEpoch {
		return queueLocalPartitionInfo{
			state:          queueLocalPartActive,
			localEpoch:     part.localEpoch,
			reclaimedBelow: reclaimedBelow,
		}
	}
	return queueLocalPartitionInfo{
		state:          queueLocalPartInactive,
		localEpoch:     part.localEpoch,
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
	defer part.endWrite()

	curEpoch := part.qv2.OwnershipEpoch()
	hasLogical := false
	for i := range req.Items {
		if hasLogicalLeaseToken(req.Items[i].LogicalToken) {
			hasLogical = true
			if verr := req.Items[i].LogicalToken.ValidateForPartition(partID, curEpoch); verr != nil {
				if errors.Is(verr, partition.ErrFutureOwnershipEpoch) {
					return stqueue.ConfirmLeaseBatchResp{}, mapPartEpochErr(verr)
				}
			}
		}
	}

	if g.deferEngineApply && g.needsFlushForPartition(part.partID) {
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
					return stqueue.ConfirmLeaseBatchResp{}, mapPartEpochErr(verr)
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
	defer part.endWrite()

	curEpoch := part.qv2.OwnershipEpoch()
	hasLogical := false
	for i := range req.Items {
		if hasLogicalLeaseToken(req.Items[i].LogicalToken) {
			hasLogical = true
			if verr := req.Items[i].LogicalToken.ValidateForPartition(partID, curEpoch); verr != nil {
				if errors.Is(verr, partition.ErrFutureOwnershipEpoch) {
					return stqueue.AckLeaseBatchResp{}, mapPartEpochErr(verr)
				}
			}
		}
	}

	if g.deferEngineApply && g.needsFlushForPartition(part.partID) {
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
					return stqueue.AckLeaseBatchResp{}, mapPartEpochErr(verr)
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
	defer part.endWrite()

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
					return mapPartEpochErr(verr)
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
	defer part.endWrite()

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
	defer part.endWrite()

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
	defer part.endWrite()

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
		if part.retired.Load() || part.qv2 == nil {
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
	if g.Role() != queuev2.RolePrimary {
		return queuev2.ErrNotPrimary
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
	if g.readyHub == nil || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
		return 0, nil
	}
	if nowMS <= 0 {
		nowMS = g.clock.NowMS()
	}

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
		if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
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

			eligs, serr := p.coldStore.ScanDueEligibilityAfter(ctx, curAt, curQID, hasCursor, nowMS, promoteDueColdBatchLimit)
			if serr == nil && hasCursor && len(eligs) == 0 {
				// Reached the end of the due range on the previous tick; wrap around
				// immediately so earlier due pointers are not delayed an extra tick.
				hasCursor = false
				curAt = 0
				curQID = 0
				eligs, serr = p.coldStore.ScanDueEligibilityAfter(ctx, 0, 0, false, nowMS, promoteDueColdBatchLimit)
			}
			if serr != nil {
				if errors.Is(serr, coldlog.ErrClosed) {
					continue
				}
				g.observeColdErr(serr)
				if firstErr == nil {
					firstErr = serr
				}
				continue
			}
			p.qidPtrMu.Lock()
			if len(eligs) == promoteDueColdBatchLimit {
				last := eligs[len(eligs)-1]
				p.coldPromoteHasCursor = true
				p.coldPromoteCursorAt = last.AtMS
				p.coldPromoteCursorQID = last.QueueID
			} else {
				p.coldPromoteHasCursor = false
				p.coldPromoteCursorAt = 0
				p.coldPromoteCursorQID = 0
			}
			p.qidPtrMu.Unlock()
			if len(eligs) == 0 {
				continue
			}
			// Lazily backfill qidToPtr at most once per tick if a recovered or
			// imported partition had a cold QueueID not yet seen by ReadySink.
			backfilled := false
			for _, e := range eligs {
				ptr, ok := p.lookupPointerByQueueID(e.QueueID)
				if !ok && !backfilled {
					backfilled = true
					for _, ps := range p.qv2.ListPointers(stqueue.ScopePath{}, 0) {
						if qid, qok := p.qv2.LookupQueueID(ps.Pointer); qok {
							p.noteQueueIDPointer(qid, ps.Pointer)
						}
					}
					ptr, ok = p.lookupPointerByQueueID(e.QueueID)
				}
				if !ok {
					continue
				}
				hotLen, coldCount, _, provCnt, parked, exists := p.qv2.PointerCounts(ptr)
				if !exists || parked || isQueueV2PointerPaused(p.qv2, ptr) {
					continue
				}
				total := int64(hotLen) + int64(coldCount)
				if total <= 0 {
					continue
				}
				unreserved := max(int64(0), total-int64(provCnt))
				if unreserved <= 0 {
					continue
				}
				pushes = append(pushes, duePush{
					partID: p.partID,
					part:   p,
					ev: stqueue.ReadyEvent{
						Kind:             stqueue.ReadyEventReady,
						Pointer:          ptr,
						MinAtMS:          e.AtMS,
						Count:            unreserved,
						Priority:         p.qv2.ResolvePriority(ptr),
						ProvisionalCount: int64(provCnt),
					},
				})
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
	if g.rt.Closed() || g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
		return 0, firstErr
	}
	promoted := 0
	for _, push := range pushes {
		g.notePointerPartition(push.ev.Pointer, push.partID)
		g.readyNotifyGen.Add(1)
		g.readyHub.OnReadyEvent(push.ev)
		push.part.signalWake()
		promoted++
	}
	return promoted, firstErr
}

// QueueLatencySnapshot aggregates rolling job wait and execution latency
// histograms across all active primary partitions in this QueueGroup.
func (g *QueueGroup) QueueLatencySnapshot(nowMS int64, scope stqueue.ScopePath, level uint8) (QueueLatency, error) {
	if g == nil || g.rt == nil || g.rt.Closed() {
		return QueueLatency{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() || g.rt.Wiping() || g.Role() != queuev2.RolePrimary {
		return QueueLatency{}, queuev2.ErrNotPrimary
	}
	if nowMS <= 0 {
		nowMS = g.clock.NowMS()
	}
	opts := stqueue.TopKOptions{IncludeLatency: true}
	var zero16 [16]byte
	if level >= stqueue.ScopeLevelL1 && scope.L1 != zero16 {
		acc := scope.L1
		opts.FilterAccount = &acc
	}
	var out QueueLatency
	err := g.rt.WithEngine(func(shard.Engine) error {
		for _, p := range g.sortedPartitionsSnapshot() {
			if !p.isActiveForReady() || p.qv2 == nil {
				continue
			}
			snap := p.qv2.TelemetrySnapshot(nowMS, opts)
			if snap.WindowSeconds > out.WindowSeconds {
				out.WindowSeconds = snap.WindowSeconds
			}
			addLog2MSBinsToHistogram(&out.SystemWait, snap.SystemLatencyBinsMS)
			addLog2MSBinsToHistogram(&out.SojournWait, snap.SojournLatencyBinsMS)
			addLog2MSBinsToHistogram(&out.QueueWait, snap.SojournLatencyBinsMS)
			addLog2MSBinsToHistogram(&out.Execution, snap.ExecDurationBinsMS)
			for _, b := range snap.TopBucketsByDepth {
				if level != 0 && !queuePointerMatchesScope(b.Pointer, scope, level) {
					continue
				}
				if b.NextAtMS > 0 && nowMS > b.NextAtMS {
					if age := nowMS - b.NextAtMS; age > out.OldestEligibleAgeMS {
						out.OldestEligibleAgeMS = age
					}
				}
			}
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

func queuePointerMatchesScope(ptr stqueue.PointerKey, scope stqueue.ScopePath, level uint8) bool {
	switch level {
	case stqueue.ScopeLevelL1:
		return ptr.Scope.L1 == scope.L1
	case stqueue.ScopeLevelL2:
		return ptr.Scope.L1 == scope.L1 && ptr.Scope.L2 == scope.L2
	case stqueue.ScopeLevelL3:
		return ptr.Scope.L1 == scope.L1 && ptr.Scope.L3 == scope.L3
	case stqueue.ScopeLevelL4:
		return ptr.Scope.L4 == scope.L4
	default:
		return true
	}
}

func addLog2MSBinsToHistogram(dst *latency.Histogram, bins [16]int64) {
	for i, cnt := range bins {
		if cnt <= 0 {
			continue
		}
		var sampleUS uint64
		if i == 0 {
			sampleUS = 500
		} else {
			sampleUS = (uint64(1) << uint(i)) * 1000
		}
		var tmp latency.Histogram
		tmp.Observe(sampleUS)
		for bi, v := range tmp.Bins {
			if v > 0 {
				dst.Bins[bi] = uint32(min(math.MaxUint32, uint64(dst.Bins[bi])+uint64(cnt)))
				break
			}
		}
	}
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
func normalizeStoredItemClientLeaseToken(qv2 *queuev2.Partition, item *stqueue.StoredItem) {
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
			if p.retired.Load() || p.qv2 == nil {
				continue
			}
			p.mu.RLock()
			active := !p.reclaimed && p.active
			p.mu.RUnlock()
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
			agg.AdaptiveKHot = queuev2.DefaultHotHeadMaxItems
		}
	}
	agg.OverlayBytes = g.OverlayBytes()
	agg.CommittedLSN = g.CommittedLSN()
	agg.PersistedCommitLSN = g.persistedCommitLSN.Load()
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
	_, resp, err := g.claimWorkLoop(ctx, partID, reqEpoch, stqueue.ScopeFilter{}, req, nil)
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
	_, resp, err := g.claimWorkLoop(ctx, partID, reqEpoch, stqueue.ScopeFilter{}, req, verifyBeforeRecord)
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
	_, resp, err := g.claimWorkLoop(ctx, partID, reqEpoch, filter, req, nil)
	return resp, err
}

// ClaimWorkAnyPartition long-polls across all active primary partitions hosted
// by this QueueGroup using the shared ReadyHub, returning the winning
// PartitionID and claimed batch.
func (g *QueueGroup) ClaimWorkAnyPartition(
	ctx context.Context,
	req stqueue.ClaimWorkReq,
) (partition.PartitionID, stqueue.ClaimWorkResp, error) {
	return g.claimWorkLoop(ctx, 0, 0, stqueue.ScopeFilter{}, req, nil)
}

// ClaimWorkAnyPartitionVerified is like ClaimWorkAnyPartition but runs
// verifyBeforeRecord before recording fresh claims into the replay cache or
// returning replay hits.
func (g *QueueGroup) ClaimWorkAnyPartitionVerified(
	ctx context.Context,
	req stqueue.ClaimWorkReq,
	verifyBeforeRecord func() error,
) (partition.PartitionID, stqueue.ClaimWorkResp, error) {
	return g.claimWorkLoop(ctx, 0, 0, stqueue.ScopeFilter{}, req, verifyBeforeRecord)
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
	if g.Role() != queuev2.RolePrimary {
		return nil, qPartReadToken{}, fmt.Errorf("%w: %w", ErrNotPrimary, queuev2.ErrNotPrimary)
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return nil, qPartReadToken{}, err
	}
	if targetPartID.Valid() {
		return g.PartitionForAccess(targetPartID, reqEpoch, true)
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
	if hasNonce {
		if targetPartID.Valid() {
			targetPartReplay = initTargetPart.ensureClaimReplay()
			for {
				partWakeCh := initTargetPart.wakeCh()
				cached, hit, waitCh, owned := targetPartReplay.BeginOrLookup(nonceKey, clk.NowMS())
				if hit {
					curGen := targetPartReplay.Gen()
					ent, hasEnt := initTargetPart.lookupClaimReplayEpoch(nonceKey)
					if hasEnt && ent.epoch == reqEpoch && ent.gen == curGen &&
						initTargetPart.CheckReadStillValid(initTargetTok) == nil &&
						!g.rt.Fenced() && !g.rt.Wiping() && g.Role() == queuev2.RolePrimary {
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
		extGen := g.readyHub.ExternalGen()

		ptr, prio, nextWakeMS, snapVer, ok := g.selectNextFromHub(filter, nowMS, req.LookaheadMS)
		if !ok && !targetPartID.Valid() && g.deferEngineApply && g.rt.AppliedLSN() < g.rt.CommittedLSN() {
			if ferr := g.FlushPendingReplicatedContext(ctx); ferr != nil {
				return 0, stqueue.ClaimWorkResp{}, ferr
			}
			nowMS = clk.NowMS()
			cutoffMS = claimWorkCutoffMS(nowMS, req.LookaheadMS)
			extGen = g.readyHub.ExternalGen()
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
						} else {
							g.readyHub.OnPointerEmpty(ptr)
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
					} else {
						g.readyHub.OnPointerEmpty(ptr)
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
			probe := g.probeReadyIntoHub(ctx, targetPart, nowMS, req.LookaheadMS, cutoffMS, filter)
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
				winPart, winTok, perr = g.PartitionForAccess(winPartID, winEpoch, true)
				if perr != nil {
					if isPartitionUnavailableErr(perr) {
						if !directPick {
							if snapVer > 0 {
								g.readyHub.EvictIfVersion(ptr, snapVer)
							} else {
								g.readyHub.OnPointerEmpty(ptr)
							}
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
					winReplay = winPart.ensureClaimReplay()
					replayGen = winReplay.Gen()
				}
				batchResp, cerr := g.ClaimBatch(ctx, winPartID, winEpoch, queuev2.ClaimBatchReq{
					Pointer:     ptr,
					MaxItems:    req.MaxItems,
					LookaheadMS: req.LookaheadMS,
					LeaseTTLMS:  req.LeaseTTLMS,
					Provisional: req.Provisional,
					ClientID:    req.ClientID,
				})
				if cerr != nil {
					if !targetPartID.Valid() && isPartitionUnavailableErr(cerr) {
						if !directPick {
							if snapVer > 0 {
								g.readyHub.EvictIfVersion(ptr, snapVer)
							} else {
								g.readyHub.OnPointerEmpty(ptr)
							}
						}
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
					if g.Role() != queuev2.RolePrimary {
						winPart.qv2.ReleaseVolatileTokens(outItems)
						return 0, stqueue.ClaimWorkResp{}, fmt.Errorf("%w: %w", ErrNotPrimary, queuev2.ErrNotPrimary)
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
					g.reconcileHubAfterClaim(ptr, prio, snapVer, req, batchResp, claimNow)
					if hasNonce && winReplay != nil {
						expAt := claimWorkMinLeaseExpiry(outItems, req, claimNow)
						winPart.recordClaimReplayEpoch(nonceKey, winEpoch, replayGen)
						if !winReplay.RecordIfGen(replayGen, nonceKey, out, expAt, claimNow) {
							winPart.deleteClaimReplayEpochIfMatch(nonceKey, winEpoch, replayGen)
						}
					}
					return winPartID, out, nil
				} else if batchResp.RetrySelection {
					// Briefly defer the read-busy pointer in ReadyHub without evicting
					// it so healthy sibling pointers can be claimed immediately on this
					// pass while the busy pointer returns once the deferral expires.
					if !directPick {
						if snapVer > 0 {
							g.readyHub.DeferTransientIfVersion(ptr, nowMS+queueGroupClaimTransientDeferMS, snapVer)
						} else {
							g.readyHub.DeferTransient(ptr, nowMS+queueGroupClaimTransientDeferMS)
						}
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
		stalePruneSpins = 0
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
			werr = g.readyHub.WaitForReadyForScope(ctx, filter, abortCh, nowMS, req.LookaheadMS, nextWakeMS, rem)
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

func (g *QueueGroup) reconcileHubAfterClaim(
	ptr stqueue.PointerKey,
	prio uint16,
	snapVer uint64,
	req stqueue.ClaimWorkReq,
	batchResp queuev2.ClaimBatchResp,
	nowMS int64,
) {
	cutoffMS := claimWorkCutoffMS(nowMS, req.LookaheadMS)
	if batchResp.RemainingCount == 0 {
		if req.Provisional {
			var maxExp int64
			for i := range batchResp.Items {
				if batchResp.Items[i].LeaseExpiresAtMS > maxExp {
					maxExp = batchResp.Items[i].LeaseExpiresAtMS
				}
			}
			minAt := batchResp.NextAtMS
			if minAt == 0 {
				minAt = nowMS
			}
			g.readyHub.OnReadyEvent(stqueue.ReadyEvent{
				Kind:                    stqueue.ReadyEventReady,
				Pointer:                 ptr,
				MinAtMS:                 minAt,
				Count:                   0,
				Priority:                prio,
				ProvisionalCount:        int64(len(batchResp.Items)),
				AwaitingConfirm:         true,
				ProvisionalLeaseUntilMS: maxExp,
			})
		} else {
			if snapVer > 0 {
				g.readyHub.EvictIfVersion(ptr, snapVer)
			} else {
				g.readyHub.OnPointerEmpty(ptr)
			}
		}
		g.readyHub.WakeOneIfDue(nowMS, req.LookaheadMS, false)
		return
	}

	if batchResp.NextAtMS > cutoffMS {
		if snapVer > 0 {
			g.readyHub.UpdateMinAtIfVersion(ptr, batchResp.NextAtMS, batchResp.RemainingCount, snapVer)
		} else {
			g.readyHub.OnReadyEvent(stqueue.ReadyEvent{
				Kind:     stqueue.ReadyEventReady,
				Pointer:  ptr,
				MinAtMS:  batchResp.NextAtMS,
				Count:    batchResp.RemainingCount,
				Priority: prio,
			})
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
	batchResp queuev2.ClaimBatchResp,
) {
	cutoffMS := claimWorkCutoffMS(nowMS, lookaheadMS)
	if batchResp.Parked {
		if snapVer > 0 {
			g.readyHub.ParkIfVersion(ptr, batchResp.WakeAtMS, snapVer)
		} else {
			g.readyHub.OnPointerParked(ptr, batchResp.WakeAtMS)
		}
		return
	}
	if batchResp.RemainingCount == 0 || batchResp.NextAtMS == 0 {
		if snapVer > 0 {
			g.readyHub.EvictIfVersion(ptr, snapVer)
		} else {
			g.readyHub.OnPointerEmpty(ptr)
		}
		return
	}
	if batchResp.NextAtMS > cutoffMS {
		if snapVer > 0 {
			g.readyHub.UpdateMinAtIfVersion(ptr, batchResp.NextAtMS, batchResp.RemainingCount, snapVer)
		} else {
			prio := g.resolvePointerPriorityPinned(part, ptr)
			g.readyHub.OnReadyEvent(stqueue.ReadyEvent{
				Kind:     stqueue.ReadyEventReady,
				Pointer:  ptr,
				MinAtMS:  batchResp.NextAtMS,
				Count:    batchResp.RemainingCount,
				Priority: prio,
			})
		}
		return
	}
	if g.isPointerPausedPinned(part, ptr) {
		if snapVer > 0 {
			g.readyHub.ParkIfVersion(ptr, 0, snapVer)
		} else {
			g.readyHub.OnPointerEmpty(ptr)
		}
		return
	}
	if snapVer > 0 {
		g.readyHub.DeferTransientIfVersion(ptr, nowMS+queueGroupClaimTransientDeferMS, snapVer)
	} else {
		g.readyHub.DeferTransient(ptr, nowMS+queueGroupClaimTransientDeferMS)
	}
}

type readyProbeResult struct {
	seeded       int
	nextWakeMS   int64
	hasDirect    bool
	directEv     stqueue.ReadyEvent
	directPartID partition.PartitionID
	directEpoch  partition.OwnershipEpoch
}

func (g *QueueGroup) probeReadyIntoHub(
	_ context.Context,
	targetPart *queueGroupPartition,
	nowMS, lookaheadMS, cutoffMS int64,
	filter stqueue.ScopeFilter,
) readyProbeResult {
	var res readyProbeResult
	var seedEvents []stqueue.ReadyEvent

	type ptrOwner struct {
		ptr    stqueue.PointerKey
		partID partition.PartitionID
	}
	var owners []ptrOwner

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

			consider := func(ev stqueue.ReadyEvent) {
				if !pointerMatchesScopeFilter(ev.Pointer, filter) {
					return
				}
				owners = append(owners, ptrOwner{ptr: ev.Pointer, partID: p.partID})
				seedEvents = append(seedEvents, ev)
				if !ev.AwaitingConfirm && ev.Count > 0 && ev.MinAtMS <= cutoffMS {
					if !res.hasDirect || betterDirectCandidate(ev, res.directEv) {
						res.hasDirect = true
						res.directEv = ev
						res.directPartID = p.partID
						res.directEpoch = ep
					}
				} else if ev.AwaitingConfirm && ev.ProvisionalLeaseUntilMS > 0 {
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

			for _, ev := range p.qv2.ReadyPointers() {
				consider(ev)
			}

			// Also inspect parked pointers so expired parks re-enter ReadyHub
			// and future parks set an accurate nextWakeMS.
			for _, ps := range p.qv2.ListPointers(stqueue.ScopePath{}, 0) {
				if !ps.Parked || ps.Paused {
					continue
				}
				if !pointerMatchesScopeFilter(ps.Pointer, filter) {
					continue
				}
				unres := ps.HotCount + ps.ColdCount
				if unres <= 0 {
					continue
				}
				if ps.ParkWakeAtMS <= nowMS {
					minAt := ps.MinAtMS
					if ps.ParkWakeAtMS > minAt {
						minAt = ps.ParkWakeAtMS
					}
					consider(stqueue.ReadyEvent{
						Kind:     stqueue.ReadyEventReady,
						Pointer:  ps.Pointer,
						MinAtMS:  minAt,
						Count:    unres,
						Priority: p.qv2.ResolvePriority(ps.Pointer),
					})
				} else if ps.ParkWakeAtMS > 0 {
					if res.nextWakeMS == 0 || ps.ParkWakeAtMS < res.nextWakeMS {
						res.nextWakeMS = ps.ParkWakeAtMS
					}
				}
			}
		}
		return nil
	})

	for _, o := range owners {
		g.notePointerPartition(o.ptr, o.partID)
	}
	if len(seedEvents) > 0 {
		res.seeded = g.readyHub.SeedOverflowReady(seedEvents, true, cutoffMS)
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
		if !part.retired.Load() && part.qv2 != nil {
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
		if !part.retired.Load() && part.qv2 != nil {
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
		if !part.retired.Load() && part.qv2 != nil {
			paused = isQueueV2PointerPaused(part.qv2, ptr)
		}
		return nil
	})
	return paused
}

func (g *QueueGroup) findActivePartitionForPointer(ptr stqueue.PointerKey) (partition.PartitionID, partition.OwnershipEpoch, bool) {
	if pid, ok := g.lookupPointerPartition(ptr); ok {
		if p := g.partition(pid); p != nil {
			if ep, active := p.activePrimaryEpoch(); active && g.partitionHasPointerPinned(p, ptr) {
				return p.partID, ep, true
			}
		}
	}
	for _, p := range g.sortedPartitionsSnapshot() {
		if ep, active := p.activePrimaryEpoch(); active && g.partitionHasPointerPinned(p, ptr) {
			g.notePointerPartition(ptr, p.partID)
			return p.partID, ep, true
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

func convertClaimedItems(src []queuev2.ClaimedItem, nowMS int64) []stqueue.ClaimedItem {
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
	if !ok && g.deferEngineApply && g.needsFlushForPartition(part.partID) {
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
			return stqueue.LogicalLeaseToken{}, stqueue.ScopePath{}, 0, false, mapPartEpochErr(verr)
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
	defer part.endWrite()

	tok, scope, _, _, err := g.resolveAndValidateWireLeaseToken(ctx, part, partID, reqEpoch, itemKey, rawTok, logicalTok)
	if err != nil {
		return 0, scope, err
	}
	resp, err := part.qv2.ConfirmLease(ctx, queuev2.ConfirmLeaseReq{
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
	defer part.endWrite()

	tok, scope, _, isProv, err := g.resolveAndValidateWireLeaseToken(ctx, part, partID, reqEpoch, itemKey, rawTok, logicalTok)
	if err != nil {
		return 0, scope, err
	}
	if confirm && isProv {
		resp, err := part.qv2.ConfirmLease(ctx, queuev2.ConfirmLeaseReq{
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
	expMS, err := part.qv2.ExtendLeaseWithExpiry(ctx, queuev2.ExtendLeaseReq{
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
	defer part.endWrite()

	tok, scope, _, _, err := g.resolveAndValidateWireLeaseToken(ctx, part, partID, reqEpoch, itemKey, rawTok, logicalTok)
	if err != nil {
		return scope, err
	}
	err = part.qv2.AckLease(ctx, queuev2.AckLeaseReq{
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
	defer part.endWrite()

	tok, scope, _, _, err := g.resolveAndValidateWireLeaseToken(ctx, part, partID, reqEpoch, req.ItemIDHash, rawTok, logicalTok)
	if err != nil {
		return scope, err
	}
	err = part.qv2.Requeue(ctx, queuev2.RequeueReq{
		ItemKey:        req.ItemIDHash,
		Token:          tok,
		NewAtMS:        req.NewAtMS,
		NewPointer:     req.NewPointer,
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
	defer part.endWrite()

	tok, scope, _, _, err := g.resolveAndValidateWireLeaseToken(ctx, part, partID, reqEpoch, req.Ack.ItemIDHash, rawTok, logicalTok)
	if err != nil {
		return nil, scope, err
	}
	v2Resps, err := part.qv2.CommitLease(ctx, queuev2.CommitLeaseReq{
		Ack: queuev2.AckLeaseReq{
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
				if p.retired.Load() {
					continue
				}
				p.mu.RLock()
				rec := p.reclaimed
				ep := p.localEpoch
				qv2 := p.qv2
				p.mu.RUnlock()
				if rec || qv2 == nil || !ep.Valid() {
					continue
				}
				if _, _, _, _, ok := qv2.ResolveLeaseToken(itemKey, rawTok); ok {
					foundPID = p.partID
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
			if p := g.partition(partID); p != nil && !p.retired.Load() && p.qv2 != nil {
				p.qv2.ReleaseVolatileTokens(items)
			}
			return nil
		}
		for _, p := range g.sortedPartitionsSnapshot() {
			if !p.retired.Load() && p.qv2 != nil {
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
func (g *QueueGroup) NextReadyWakeMS(nowMS, lookaheadMS int64) int64 {
	if g == nil || g.rt == nil || g.rt.Closed() || g.rt.Fenced() || g.Role() != queuev2.RolePrimary {
		return 0
	}
	var earliest int64
	if g.readyHub != nil {
		_, _, hubNextMS, _, ok := g.readyHub.SelectNext(nowMS, lookaheadMS)
		if ok {
			return nowMS
		}
		if hubNextMS > 0 {
			earliest = hubNextMS
		}
	}
	cutoffMS := claimWorkCutoffMS(nowMS, lookaheadMS)
	probe := g.probeReadyIntoHub(context.Background(), nil, nowMS, lookaheadMS, cutoffMS, stqueue.ScopeFilter{})
	if probe.hasDirect {
		return nowMS
	}
	if probe.nextWakeMS > 0 && (earliest == 0 || probe.nextWakeMS < earliest) {
		earliest = probe.nextWakeMS
	}
	return earliest
}
