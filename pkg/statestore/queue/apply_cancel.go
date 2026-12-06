package queue

import (
	"github.com/inngest/inngest/pkg/statestore/coldqueue"
)

type coldBlockDec struct {
	id    uint32
	epoch uint64
}

func (t *Table) applyCancelGroupLocked(lsn uint64, m *Mutation) error {
	// 1. Install tombstone and detach all JobRefs atomically under QueueTracker.
	type resolvedRef struct {
		ptr PointerKey
		has bool
		ref JobRef
	}
	t.trackerMu.Lock()
	if err := t.tombstones.AddGroup(m.GroupID, lsn); err != nil {
		t.trackerMu.Unlock()
		return err
	}
	// Resolve pointer mappings BEFORE RemoveGroup because RemoveGroup prunes
	// zero-reference pointers from ptrByHash.
	preRefs := t.tracker.GetGroup(m.GroupID)
	resolved := make([]resolvedRef, 0, len(preRefs))
	for _, r := range preRefs {
		delete(t.inTransitCold, r.ItemIDHash)
		ptr, ok := t.tracker.LookupPointer(r.PointerHash)
		resolved = append(resolved, resolvedRef{ptr: ptr, has: ok, ref: r})
	}
	_ = t.tracker.RemoveGroup(m.GroupID)
	t.trackerMu.Unlock()

	// 2. Cancel each live item locking ONE QueueStripe at a time, collecting cold
	//    block decrements to execute OFF QueueStripe.
	type groupColdBlockDec struct {
		id         uint32
		epoch      uint64
		itemIDHash ItemKey
		enqueueLSN uint64
		mutLSN     uint64
	}
	var coldDecBlocks []groupColdBlockDec
	for _, rr := range resolved {
		if !rr.has {
			continue
		}
		if blkID, blkEpoch, ok := t.cancelSingleRef(rr.ptr, rr.ref); ok {
			coldDecBlocks = append(coldDecBlocks, groupColdBlockDec{
				id:         blkID,
				epoch:      blkEpoch,
				itemIDHash: rr.ref.ItemIDHash,
				enqueueLSN: rr.ref.EnqueueLSN,
				mutLSN:     rr.ref.mutLSN(),
			})
		}
	}
	if t.cold != nil {
		for _, dec := range coldDecBlocks {
			t.enqueuePendingColdOpLocked(pendingColdOp{
				lsn:        lsn,
				kind:       coldOpDecLive,
				itemIDHash: dec.itemIDHash,
				enqueueLSN: dec.enqueueLSN,
				mutLSN:     dec.mutLSN,
				blockID:    dec.id,
				blockEpoch: dec.epoch,
				count:      1,
			})
		}
	}
	return nil
}

func (t *Table) applyCancelItemLocked(lsn uint64, m *Mutation) error {
	t.trackerMu.Lock()
	if err := t.tombstones.AddItem(m.ItemIDHash, lsn); err != nil {
		t.trackerMu.Unlock()
		return err
	}
	delete(t.inTransitCold, m.ItemIDHash)
	ptr := m.Pointer
	if preRef, _, ok := t.tracker.GetByItem(m.ItemIDHash); ok {
		if p, pok := t.tracker.LookupPointer(preRef.PointerHash); pok {
			ptr = p
		}
	}
	ref, _, found := t.tracker.RemoveItem(m.ItemIDHash)
	t.trackerMu.Unlock()

	if !found {
		return nil
	}
	if blkID, blkEpoch, ok := t.cancelSingleRef(ptr, ref); ok && t.cold != nil {
		t.enqueuePendingColdOpLocked(pendingColdOp{
			lsn:        lsn,
			kind:       coldOpDecLive,
			itemIDHash: ref.ItemIDHash,
			enqueueLSN: ref.EnqueueLSN,
			mutLSN:     ref.mutLSN(),
			blockID:    blkID,
			blockEpoch: blkEpoch,
			count:      1,
		})
	}
	return nil
}

func (t *Table) cancelSingleRef(ptr PointerKey, ref JobRef) (coldBlockID uint32, coldBlockEpoch uint64, decColdBlock bool) {
	var events []ReadyEvent
	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	var oldDepth, newDepth int64
	if ps != nil {
		oldDepth = ps.backlog()
	}

	switch {
	case ref.StateFlags&jobFlagInHot != 0:
		if ps != nil {
			if e, ok := ps.hw.DeleteByID(ref.ItemIDHash); ok {
				_ = t.arena.Free(e.ArenaHandle)
				t.hotItemCount.Add(-1)
				t.backlogSize.Add(-1)
			}
		}
	case ref.StateFlags&jobFlagInL0 != 0:
		if ent, ok := t.l0.Remove(ref.ItemIDHash); ok {
			_ = t.arena.Free(ent.Entry.ArenaHandle)
			if ps != nil && ps.l0Count > 0 {
				ps.l0Count--
			}
			t.l0ItemCount.Add(-1)
			t.backlogSize.Add(-1)
		}
	case ref.StateFlags&jobFlagInProg != 0:
		if removed, found, _ := t.inProg.Remove(ref.ItemIDHash, 0, false); found {
			_ = t.arena.Free(removed.ArenaHandle)
			if ps != nil {
				ps.releaseInProgLocked(removed)
			}
			t.releaseInProgCountsLocked(removed)
		}
	case ref.StateFlags&jobFlagInCold != 0:
		st.markColdDirtyLocked(ptr.PointerHash())
		if ps != nil && ps.coldCount > 0 {
			ps.coldCount--
			if ref.StateFlags&jobFlagInColdFIFO == 0 && ps.coldWheelCount > 0 {
				ps.coldWheelCount--
			}
			if ps.coldCount == 0 {
				ps.coldWheelCount = 0
				ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
				ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
				ps.normPoppedMaxAtMS = emptyColdTailMaxMS
			}
		}
		t.coldItemCount.Add(-1)
		t.backlogSize.Add(-1)
		if ref.StateFlags&jobFlagHasColdLoc != 0 {
			coldBlockID = ref.ColdBlockID
			coldBlockEpoch = ref.ColdBlockEpoch
			decColdBlock = true
		}
	}

	if ps != nil {
		newDepth = ps.backlog()
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
	}
	st.mu.Unlock()

	if ps != nil {
		t.bufferTelemetryLocked(ptr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
	}
	t.emitEvents(events)
	return coldBlockID, coldBlockEpoch, decColdBlock
}

func (t *Table) applyCancelPointerLocked(lsn uint64, m *Mutation) error {
	ptrHash := m.Pointer.PointerHash()
	t.trackerMu.Lock()
	if err := t.tombstones.AddPointer(ptrHash, lsn); err != nil {
		t.trackerMu.Unlock()
		return err
	}
	coldRefs := t.tracker.RemoveMatchingCold(func(_ [16]byte, ref JobRef) bool {
		return ref.PointerHash == ptrHash
	})
	for _, cr := range coldRefs {
		delete(t.inTransitCold, cr.ItemIDHash)
	}
	t.trackerMu.Unlock()

	var events []ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	ps := st.ptrs[m.Pointer]
	var oldDepth int64
	if ps != nil {
		oldDepth = ps.backlog()
		// Drain hot HeadWindow
		for {
			e, ok := ps.hw.PopMin()
			if !ok {
				break
			}
			_ = t.arena.Free(e.ArenaHandle)
			t.hotItemCount.Add(-1)
			t.backlogSize.Add(-1)
			t.trackerMu.Lock()
			t.tracker.RemoveItem(e.ItemIDHash)
			t.trackerMu.Unlock()
		}
		// Drain L0 entries for pointer
		removedL0 := t.l0.RemoveByPointer(m.Pointer)
		for _, ent := range removedL0 {
			_ = t.arena.Free(ent.Entry.ArenaHandle)
			if ps.l0Count > 0 {
				ps.l0Count--
			}
			t.l0ItemCount.Add(-1)
			t.backlogSize.Add(-1)
			t.trackerMu.Lock()
			t.tracker.RemoveItem(ent.Entry.ItemIDHash)
			t.trackerMu.Unlock()
		}
		// Drain InProg entries for pointer
		removedIP := t.inProg.RemoveByPointer(m.Pointer)
		for _, ip := range removedIP {
			_ = t.arena.Free(ip.ArenaHandle)
			ps.releaseInProgLocked(ip)
			t.releaseInProgCountsLocked(ip)
			t.trackerMu.Lock()
			t.tracker.RemoveItem(ip.ItemIDHash)
			t.trackerMu.Unlock()
		}
		// Adjust cold count once for all removed cold refs
		if nCold := int64(len(coldRefs)); nCold > 0 {
			st.markColdDirtyLocked(ptrHash)
			var nColdWheel int64
			for _, cr := range coldRefs {
				if cr.StateFlags&jobFlagInColdFIFO == 0 {
					nColdWheel++
				}
			}
			if ps.coldCount >= nCold {
				ps.coldCount -= nCold
			} else {
				ps.coldCount = 0
			}
			if ps.coldWheelCount >= nColdWheel {
				ps.coldWheelCount -= nColdWheel
			} else {
				ps.coldWheelCount = 0
			}
			t.coldItemCount.Add(-nCold)
			t.backlogSize.Add(-nCold)
		}
		if ps.coldCount == 0 {
			ps.coldWheelCount = 0
			ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
			ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
			ps.normPoppedMaxAtMS = emptyColdTailMaxMS
		}
		if ps.parked {
			ps.parked = false
			ps.wakeAtMS = 0
			t.l0.ClearParked(m.Pointer)
		}
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
	}
	st.mu.Unlock()

	if oldDepth > 0 {
		t.bufferTelemetryLocked(m.Pointer.Scope.L4, oldDepth, 0, clientKey{}, 0)
	}
	t.emitEvents(events)

	if t.cold != nil {
		t.enqueuePendingColdOpLocked(pendingColdOp{
			lsn:     lsn,
			kind:    coldOpDropPtr,
			ptrHash: ptrHash,
		})
	}
	return nil
}

func (t *Table) applyBulkCancelLocked(lsn uint64, m *Mutation) {
	// 1. Install BulkCancelRule and collect matching pointers & cold refs under QueueTracker.
	t.trackerMu.Lock()
	t.tombstones.AddBulkRule(BulkCancelRule{
		GroupScope: m.GroupScope,
		StartMS:    m.StartMS,
		EndMS:      m.EndMS,
		CancelLSN:  lsn,
	})
	ptrs := t.tracker.PointersByGroupScope(m.GroupScope)
	ptrSet := make(map[coldqueue.PointerHash]PointerKey, len(ptrs))
	for _, p := range ptrs {
		ptrSet[p.PointerHash()] = p
	}
	coldRefs := t.tracker.RemoveMatchingCold(func(gid [16]byte, ref JobRef) bool {
		if _, ok := ptrSet[ref.PointerHash]; !ok {
			return false
		}
		if ref.EnqueueLSN > lsn {
			return false
		}
		ts := coldqueue.GroupTimestampMS(gid)
		return ts >= m.StartMS && ts <= m.EndMS
	})
	for _, cr := range coldRefs {
		delete(t.inTransitCold, cr.ItemIDHash)
	}
	t.trackerMu.Unlock()

	coldByPtr := make(map[coldqueue.PointerHash]int64)
	coldWheelByPtr := make(map[coldqueue.PointerHash]int64)
	for _, cr := range coldRefs {
		coldByPtr[cr.PointerHash]++
		if cr.StateFlags&jobFlagInColdFIFO == 0 {
			coldWheelByPtr[cr.PointerHash]++
		}
	}

	// 2. Visit each matching pointer locking ONE QueueStripe at a time.
	for _, ptr := range ptrs {
		var events []ReadyEvent
		st := t.stripeOf(ptr)
		st.mu.Lock()
		ps := st.ptrs[ptr]
		if ps == nil {
			st.mu.Unlock()
			continue
		}
		oldDepth := ps.backlog()

		// Scan HeadWindow for matching items.
		var toDelHot []ItemKey
		ps.hw.ForEach(func(e hotEntry) bool {
			if e.EnqueueLSN <= lsn {
				ts := coldqueue.GroupTimestampMS(e.GroupID)
				if ts >= m.StartMS && ts <= m.EndMS {
					toDelHot = append(toDelHot, e.ItemIDHash)
				}
			}
			return true
		})
		for _, id := range toDelHot {
			if e, ok := ps.hw.DeleteByID(id); ok {
				_ = t.arena.Free(e.ArenaHandle)
				t.hotItemCount.Add(-1)
				t.backlogSize.Add(-1)
				t.trackerMu.Lock()
				t.tracker.RemoveItem(id)
				t.trackerMu.Unlock()
			}
		}

		// Atomically remove matching L0 entries for this pointer in O(ptr's L0 items).
		l0Ents := t.l0.RemoveMatchingForPointer(ptr, func(ent l0Entry) bool {
			if ent.Entry.EnqueueLSN > lsn {
				return false
			}
			ts := coldqueue.GroupTimestampMS(ent.Entry.GroupID)
			return ts >= m.StartMS && ts <= m.EndMS
		})
		for _, ent := range l0Ents {
			_ = t.arena.Free(ent.Entry.ArenaHandle)
			if ps.l0Count > 0 {
				ps.l0Count--
			}
			t.l0ItemCount.Add(-1)
			t.backlogSize.Add(-1)
			t.trackerMu.Lock()
			t.tracker.RemoveItem(ent.Entry.ItemIDHash)
			t.trackerMu.Unlock()
		}

		// Atomically remove matching InProg entries for this pointer under a
		// single QueueInProg lock without ever removing unrelated live leases.
		ipList := t.inProg.RemoveMatching(func(ip *InProgEntry) bool {
			if ip.Pointer != ptr || ip.EnqueueLSN > lsn {
				return false
			}
			ts := coldqueue.GroupTimestampMS(ip.GroupID)
			return ts >= m.StartMS && ts <= m.EndMS
		})
		for _, ip := range ipList {
			_ = t.arena.Free(ip.ArenaHandle)
			ps.releaseInProgLocked(ip)
			t.releaseInProgCountsLocked(ip)
			t.trackerMu.Lock()
			t.tracker.RemoveItem(ip.ItemIDHash)
			t.trackerMu.Unlock()
		}

		// Decrement coldCount ONCE for matching cold refs.
		if nCold := coldByPtr[ptr.PointerHash()]; nCold > 0 {
			st.markColdDirtyLocked(ptr.PointerHash())
			if ps.coldCount >= nCold {
				ps.coldCount -= nCold
			} else {
				ps.coldCount = 0
			}
			if nWheel := coldWheelByPtr[ptr.PointerHash()]; nWheel > 0 {
				if ps.coldWheelCount >= nWheel {
					ps.coldWheelCount -= nWheel
				} else {
					ps.coldWheelCount = 0
				}
			}
			if ps.coldCount == 0 {
				ps.coldWheelCount = 0
				ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
				ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
				ps.normPoppedMaxAtMS = emptyColdTailMaxMS
			}
			t.coldItemCount.Add(-nCold)
			t.backlogSize.Add(-nCold)
		}

		newDepth := ps.backlog()
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
		st.mu.Unlock()

		t.bufferTelemetryLocked(ptr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
		t.emitEvents(events)
	}

	// 3. Defer O(1) cold block drops until persisted and under coldGateMu.
	if t.cold != nil {
		for _, ptr := range ptrs {
			t.enqueuePendingColdOpLocked(pendingColdOp{
				lsn:        lsn,
				kind:       coldOpDropGroupTS,
				ptrHash:    ptr.PointerHash(),
				groupScope: m.GroupScope,
				startMS:    m.StartMS,
				endMS:      m.EndMS,
			})
		}
	}
}

func (t *Table) applyParkBucketLocked(m *Mutation) {
	var events []ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	ps := t.getOrCreatePointerLocked(st, m.Pointer)
	if ps.isReady {
		ps.isReady = false
		ps.lastReadyAwaiting = false
		ps.lastReadyLeaseUntilMS = 0
		t.readyPointerCount.Add(-1)
	}
	ps.parked = true
	ps.wakeAtMS = m.WakeAtMS
	t.l0.SetParked(m.Pointer, m.WakeAtMS)
	if t.observer != nil {
		events = append(events, ReadyEvent{
			Kind:     ReadyEventParked,
			Pointer:  m.Pointer,
			WakeAtMS: m.WakeAtMS,
		})
	}
	st.mu.Unlock()

	if t.cold != nil {
		t.cold.SetPointerParked(t.vshard, m.Pointer.PointerHash(), true)
	}
	t.emitEvents(events)
}

func (t *Table) applyUnparkBucketLocked(m *Mutation) {
	var targets []PointerKey
	if m.HasPointer {
		targets = []PointerKey{m.Pointer}
	} else {
		targets = t.l0.ParkedByGroupScope(m.GroupScope)
	}

	for _, ptr := range targets {
		var events []ReadyEvent
		unparked := false
		st := t.stripeOf(ptr)
		st.mu.Lock()
		if ps := st.ptrs[ptr]; ps != nil && ps.parked {
			if m.ConditionalOnExpiry && ps.wakeAtMS > m.NowMS {
				// A fresh ParkBucket with a later wakeAtMS committed before
				// this expiry-triggered unpark: treat as a clean no-op.
				st.mu.Unlock()
				continue
			}
			ps.parked = false
			ps.wakeAtMS = 0
			ps.lastUnparkedAtMS = m.NowMS
			t.l0.ClearParked(ptr)
			t.updatePointerReadinessLocked(ps, &events)
			t.maybePrunePointerLocked(st, ps)
			unparked = true
		}
		st.mu.Unlock()
		if unparked && t.cold != nil {
			t.cold.SetPointerParked(t.vshard, ptr.PointerHash(), false)
		}
		t.emitEvents(events)
	}
}

func (t *Table) applySetScopePriorityLocked(m *Mutation) {
	t.scopeCtrl.ApplySetPriority(m.ScopeLevel, m.ScopeID, m.Pointer, m.Priority, m.PriorityVersion, m.Explicit)
}

func (t *Table) applyPauseScopeLocked(m *Mutation) {
	if !t.scopeCtrl.Pause(m.ScopeLevel, m.ScopeID) {
		return
	}
	var events []ReadyEvent
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if !pointerMatchesScope(ptr, m.ScopeLevel, m.ScopeID) {
				continue
			}
			if ps.isReady {
				ps.isReady = false
				ps.lastReadyAwaiting = false
				ps.lastReadyLeaseUntilMS = 0
				t.readyPointerCount.Add(-1)
				if t.observer != nil {
					events = append(events, ReadyEvent{
						Kind:     ReadyEventParked,
						Pointer:  ptr,
						WakeAtMS: 0,
					})
				}
			}
		}
		st.mu.Unlock()
	}
	t.emitEvents(events)
}

func (t *Table) applyUnpauseScopeLocked(m *Mutation) {
	if !t.scopeCtrl.Unpause(m.ScopeLevel, m.ScopeID) {
		return
	}
	var events []ReadyEvent
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if !pointerMatchesScope(ptr, m.ScopeLevel, m.ScopeID) {
				continue
			}
			t.updatePointerReadinessLocked(ps, &events)
		}
		st.mu.Unlock()
	}
	t.emitEvents(events)
}
