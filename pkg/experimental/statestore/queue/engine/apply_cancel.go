package engine

import (
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

func (t *Table) applyCancelGroupLocked(lsn uint64, m *Mutation) error {
	// pre-allocate F before mutating tombstones, tracker, or runTracker.
	var preFin []preallocFinalize
	if spec, need := t.runs.PeekFinalizeOnCancelGroup(m.GroupID); need {
		var preErr error
		preFin, preErr = t.preallocFinalizeSpecs([]FinalizeSpec{spec})
		if preErr != nil {
			return preErr
		}
		defer t.freePreallocFinalize(preFin)
	}
	// 1. Install group tombstone (leaf-locked) and detach live Hot/L0/InProg
	//    JobRefs + popped inTransitCold entries under QueueTracker (skipping F).
	if err := t.tombstones.AddGroup(m.GroupID, lsn); err != nil {
		return err
	}
	toFinalize := t.runs.OnCancelGroup(m.GroupID)
	fKey := queue.FinalizeItemKey(m.GroupID)

	t.trackerMu.Lock()
	preRefs := t.tracker.RemoveGroup(m.GroupID)
	writeIdx := 0
	for i := range preRefs {
		if preRefs[i].ItemIDHash == fKey {
			_ = t.tracker.Upsert(m.GroupID, preRefs[i])
			continue
		}
		preRefs[writeIdx] = preRefs[i]
		writeIdx++
	}
	preRefs = preRefs[:writeIdx]
	var inTransitDec map[queue.PointerKey]int64
	if len(t.inTransitCold) > 0 {
		for id, it := range t.inTransitCold {
			if !it.FromSpill && it.Item.GroupID == m.GroupID {
				if isFinalizeJob(it.Item.Flags, it.Pointer, it.Item.GroupID, id) {
					continue
				}
				delete(t.inTransitCold, id)
				if inTransitDec == nil {
					inTransitDec = make(map[queue.PointerKey]int64)
				}
				inTransitDec[it.Pointer]++
			}
		}
	}
	t.trackerMu.Unlock()

	// 2. Cancel each live Hot/L0/InProg item locking ONE QueueStripe at a time.
	for _, r := range preRefs {
		ptr, ok := t.ptrReg.Lookup(r.PointerHash)
		if !ok {
			continue
		}
		t.cancelSingleRef(ptr, r)
	}

	// 3. Reconcile popped (!FromSpill) inTransitCold counts per pointer.
	for ptr, dec := range inTransitDec {
		var events []queue.ReadyEvent
		st := t.stripeOf(ptr)
		st.mu.Lock()
		ps := st.ptrs[ptr]
		if ps != nil {
			oldDepth := ps.backlog()
			actual := min(ps.inTransitCount, dec)
			if actual > 0 {
				ps.inTransitCount -= actual
				t.inTransitCount.Add(-actual)
				t.backlogSize.Add(-actual)
			}
			newDepth := ps.backlog()
			t.updatePointerReadinessLocked(ps, &events)
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
			t.bufferTelemetryLocked(ptr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
			t.emitEvents(events)
		} else {
			st.mu.Unlock()
		}
	}

	// 4. Defer ColdIndex group dirty-mark scan off QueueCommit until persisted
	//    and under coldGateMu without decrementing ps.coldCount
	//    (single-accounting-point invariant: cold pops/scrubs account for them).
	if t.cold != nil && t.coldItemCount.Load() > 0 && t.coldIdx != nil {
		t.enqueuePendingColdOpLocked(pendingColdOp{
			lsn:     lsn,
			kind:    coldOpMarkGroupDirty,
			groupID: m.GroupID,
		})
	}
	t.commitPreallocFinalizeSpecsLocked(lsn, 0, toFinalize, preFin)
	return nil
}

func (t *Table) applyCancelItemLocked(lsn uint64, m *Mutation) error {
	// finalize jobs F are immune to CancelItem.  F never spills, so it is
	// always in the group job tracker, and the decision needs no cold index
	// read.  every replica installs the same item tombstone.
	if isFinalizeJob(0, m.Pointer, m.GroupID, m.ItemIDHash) {
		return nil
	}
	t.trackerMu.Lock()
	if ref, gid, exists := t.tracker.GetByItem(m.ItemIDHash); exists {
		p, _ := t.ptrReg.Lookup(ref.PointerHash)
		if isFinalizeJob(0, p, gid, m.ItemIDHash) {
			t.trackerMu.Unlock()
			return nil
		}
	}
	if it, inTransit := t.inTransitCold[m.ItemIDHash]; inTransit {
		if isFinalizeJob(it.Item.Flags, it.Pointer, it.Item.GroupID, m.ItemIDHash) {
			t.trackerMu.Unlock()
			return nil
		}
	}
	t.trackerMu.Unlock()

	// pre-allocate F before mutating tombstones, tracker, or runTracker.
	var preFin []preallocFinalize
	if spec, need := t.runs.PeekFinalizeOnItemRemoved(m.ItemIDHash); need {
		var preErr error
		preFin, preErr = t.preallocFinalizeSpecs([]FinalizeSpec{spec})
		if preErr != nil {
			return preErr
		}
		defer t.freePreallocFinalize(preFin)
	}

	if err := t.tombstones.AddItem(m.ItemIDHash, lsn); err != nil {
		return err
	}
	toFinalize := t.runs.OnItemRemoved(m.ItemIDHash)
	t.trackerMu.Lock()
	it, inTransit := t.inTransitCold[m.ItemIDHash]
	removedInTransit := inTransit && !it.FromSpill
	if removedInTransit {
		delete(t.inTransitCold, m.ItemIDHash)
	}
	ref, _, found := t.tracker.RemoveItem(m.ItemIDHash)
	t.trackerMu.Unlock()

	if found {
		ptr := m.Pointer
		if p, ok := t.ptrReg.Lookup(ref.PointerHash); ok {
			ptr = p
		}
		t.cancelSingleRef(ptr, ref)
	} else if removedInTransit {
		var events []queue.ReadyEvent
		st := t.stripeOf(it.Pointer)
		st.mu.Lock()
		ps := st.ptrs[it.Pointer]
		if ps != nil {
			oldDepth := ps.backlog()
			if ps.inTransitCount > 0 {
				ps.inTransitCount--
				t.inTransitCount.Add(-1)
				t.backlogSize.Add(-1)
			}
			newDepth := ps.backlog()
			t.updatePointerReadinessLocked(ps, &events)
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
			t.bufferTelemetryLocked(it.Pointer.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
			t.emitEvents(events)
		} else {
			st.mu.Unlock()
		}
	} else if t.coldItemCount.Load() > 0 {
		// the item tombstone already hides a cold copy.  marking its pointer
		// dirty only lets a refill drop it sooner.  with no pointer in the
		// request, the group scan runs after apply, off cmu.
		var zeroPtr queue.PointerKey
		var zeroGID [16]byte
		if m.Pointer != zeroPtr {
			st := t.stripeOf(m.Pointer)
			st.mu.Lock()
			st.markColdDirtyLocked(m.Pointer.PointerHash())
			st.mu.Unlock()
		} else if m.GroupID != zeroGID && t.cold != nil && t.coldIdx != nil {
			t.enqueuePendingColdOpLocked(pendingColdOp{
				lsn:     lsn,
				kind:    coldOpMarkGroupDirty,
				groupID: m.GroupID,
			})
		}
	}
	t.commitPreallocFinalizeSpecsLocked(lsn, 0, toFinalize, preFin)
	return nil
}

func (t *Table) cancelSingleRef(ptr queue.PointerKey, ref JobRef) {
	var events []queue.ReadyEvent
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
}

func (t *Table) applyCancelPointerLocked(lsn uint64, m *Mutation) error {
	// dedicated finalize pointers are immune to CancelPointer.
	if queue.IsFinalizePointer(m.Pointer) {
		return nil
	}
	ptrHash := m.Pointer.PointerHash()
	// pre-allocate all F chunks before mutating tombstones, queue, or runTracker.
	var preFin []preallocFinalize
	if specs := t.runs.PeekFinalizeOnCancelPointer(ptrHash); len(specs) > 0 {
		var preErr error
		preFin, preErr = t.preallocFinalizeSpecs(specs)
		if preErr != nil {
			return preErr
		}
		defer t.freePreallocFinalize(preFin)
	}
	if err := t.tombstones.AddPointer(ptrHash, lsn); err != nil {
		return err
	}
	toFinalize := t.runs.OnCancelPointer(ptrHash)

	var events []queue.ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	// Clear popped (!FromSpill) inTransitCold items under st.mu -> trackerMu so
	// no concurrent refill can race between deleting them and zeroing inTransitCount.
	t.trackerMu.Lock()
	if len(t.inTransitCold) > 0 {
		for id, it := range t.inTransitCold {
			if it.Pointer == m.Pointer && !it.FromSpill {
				delete(t.inTransitCold, id)
			}
		}
	}
	t.trackerMu.Unlock()

	ps := st.ptrs[m.Pointer]
	if ps == nil || !ps.coldMetaLoaded {
		// Pointer is evicted in Pebble 'p' (or an unhydrated delta whose cold
		// base still lives in Pebble 'p'): record pending cancel under st.mu so
		// whichever runs first under coldGateMu (coldOpDropPtr or hydrate)
		// retires 'p' and subtracts the pre-cancel count exactly once.
		if t.cold != nil && t.coldEvictedPtrCount.Load() > 0 {
			t.markEvictedPtrCancelPending(ptrHash, lsn)
			t.readyGen.Add(1)
		}
	}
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
		// Zero popped inTransitCold count in O(1).
		if ps.inTransitCount > 0 {
			t.inTransitCount.Add(-ps.inTransitCount)
			t.backlogSize.Add(-ps.inTransitCount)
			ps.inTransitCount = 0
		}
		// Zero coldCount in O(1) (paired with coldOpDropPtr below).
		if ps.coldCount > 0 {
			oldCold := ps.coldCount
			ps.coldCount = 0
			ps.coldWheelCount = 0
			ps.coldWheelMinAtMS = coldqueue.EmptyWatermarkMS
			ps.setColdStorageTierLocked(t, ColdStorageTierNone)
			ps.shallowFIFOBytes = 0
			ps.shallowTombSafeLSN = 0
			ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
			ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
			ps.normPoppedMaxAtMS = emptyColdTailMaxMS
			t.coldItemCount.Add(-oldCold)
			t.backlogSize.Add(-oldCold)
			st.markColdDirtyLocked(ptrHash)
		}
		ps.stateRev++
		if ps.parked {
			ps.parked = false
			ps.wakeAtMS = 0
			t.l0.ClearParked(m.Pointer)
		}
		wasReady := ps.isReady
		wasUnhydrated := !ps.coldMetaLoaded
		t.updatePointerReadinessLocked(ps, &events)
		// CancelPointer cancels both hot and evicted cold base, so emit
		// ReadyEventEmpty even when ps was an unhydrated delta whose hot items
		// were just drained.
		if t.observer != nil && wasUnhydrated && (wasReady || t.evictedReadyPtrCount.Load() > 0) {
			events = append(events, queue.ReadyEvent{
				Kind:    queue.ReadyEventEmpty,
				Pointer: m.Pointer,
			})
		}
		t.maybePrunePointerLocked(st, ps)
	} else if t.observer != nil && t.evictedReadyPtrCount.Load() > 0 {
		events = append(events, queue.ReadyEvent{
			Kind:    queue.ReadyEventEmpty,
			Pointer: m.Pointer,
		})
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
			ptr:     m.Pointer,
			ptrHash: ptrHash,
		})
	}
	t.commitPreallocFinalizeSpecsLocked(lsn, 0, toFinalize, preFin)
	return nil
}

func (t *Table) applyBulkCancelLocked(lsn uint64, m *Mutation) error {
	// pre-allocate all F chunks before mutating tombstones, queue, or runTracker.
	var preFin []preallocFinalize
	if specs := t.runs.PeekFinalizeOnBulkCancel(m.GroupScope, m.StartMS, m.EndMS); len(specs) > 0 {
		var preErr error
		preFin, preErr = t.preallocFinalizeSpecs(specs)
		if preErr != nil {
			return preErr
		}
		defer t.freePreallocFinalize(preFin)
	}
	// 1. Install BulkCancelRule (leaf-locked) and resolve affected pointers.
	t.tombstones.AddBulkRule(BulkCancelRule{
		GroupScope: m.GroupScope,
		StartMS:    m.StartMS,
		EndMS:      m.EndMS,
		CancelLSN:  lsn,
	})
	toFinalize := t.runs.OnBulkCancel(m.GroupScope, m.StartMS, m.EndMS)
	ptrs := t.ptrReg.PointersByGroupScope(m.GroupScope)

	var inTransitDec map[queue.PointerKey]int64
	t.trackerMu.Lock()
	if len(t.inTransitCold) > 0 {
		for id, it := range t.inTransitCold {
			if it.FromSpill || it.Pointer.Scope.L4 != m.GroupScope || it.Item.EnqueueLSN > lsn {
				continue
			}
			if isFinalizeJob(it.Item.Flags, it.Pointer, it.Item.GroupID, id) {
				continue
			}
			ts := coldqueue.GroupTimestampMS(it.Item.GroupID)
			if ts >= m.StartMS && ts <= m.EndMS {
				delete(t.inTransitCold, id)
				if inTransitDec == nil {
					inTransitDec = make(map[queue.PointerKey]int64)
				}
				inTransitDec[it.Pointer]++
			}
		}
	}
	t.trackerMu.Unlock()

	// Scan inProg ONCE for the entire GroupScope instead of O(|ptrs| * |inProg|).
	matchedIP := t.inProg.RemoveMatching(func(ip *InProgEntry) bool {
		if isFinalizeJob(ip.Flags, ip.Pointer, ip.GroupID, ip.ItemIDHash) {
			return false
		}
		if ip.Pointer.Scope.L4 != m.GroupScope || ip.EnqueueLSN > lsn {
			return false
		}
		ts := coldqueue.GroupTimestampMS(ip.GroupID)
		return ts >= m.StartMS && ts <= m.EndMS
	})
	var ipByPtr map[queue.PointerKey][]*InProgEntry
	if len(matchedIP) > 0 {
		ipByPtr = make(map[queue.PointerKey][]*InProgEntry)
		t.trackerMu.Lock()
		for _, ip := range matchedIP {
			t.tracker.RemoveItem(ip.ItemIDHash)
		}
		t.trackerMu.Unlock()
		for _, ip := range matchedIP {
			_ = t.arena.Free(ip.ArenaHandle)
			t.releaseInProgCountsLocked(ip)
			ipByPtr[ip.Pointer] = append(ipByPtr[ip.Pointer], ip)
		}
	}

	// 2. visit each matching pointer locking ONE QueueStripe at a time (skip finalize pointers).
	for _, ptr := range ptrs {
		if queue.IsFinalizePointer(ptr) {
			continue
		}
		var events []queue.ReadyEvent
		st := t.stripeOf(ptr)
		st.mu.Lock()
		ps := st.ptrs[ptr]
		if ps == nil {
			st.mu.Unlock()
			delete(ipByPtr, ptr)
			continue
		}
		oldDepth := ps.backlog()

		// Scan HeadWindow for matching items.
		var toDelHot []queue.ItemKey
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

		// Release per-pointer in-progress counts for leases removed in the
		// single-pass inProg scan above.
		if ipList := ipByPtr[ptr]; len(ipList) > 0 {
			for _, ip := range ipList {
				ps.releaseInProgLocked(ip)
			}
			delete(ipByPtr, ptr)
		}

		// Reconcile popped (!FromSpill) inTransitCold count for this pointer.
		if dec := inTransitDec[ptr]; dec > 0 {
			actual := min(ps.inTransitCount, dec)
			if actual > 0 {
				ps.inTransitCount -= actual
				t.inTransitCount.Add(-actual)
				t.backlogSize.Add(-actual)
			}
		}

		// Mark cold dirty without decrementing ps.coldCount here
		// (single-accounting-point invariant: coldOpDropGroupTS / pops account for them).
		if ps.coldCount > 0 {
			st.markColdDirtyLocked(ptr.PointerHash())
		}

		newDepth := ps.backlog()
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
		st.mu.Unlock()

		t.bufferTelemetryLocked(ptr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
		t.emitEvents(events)
	}

	// Defensive cleanup for any matched in-progress lease whose pointer was not
	// returned by ptrReg.PointersByGroupScope.
	for ptr, ipList := range ipByPtr {
		var events []queue.ReadyEvent
		st := t.stripeOf(ptr)
		st.mu.Lock()
		if ps := st.ptrs[ptr]; ps != nil {
			for _, ip := range ipList {
				ps.releaseInProgLocked(ip)
			}
			t.updatePointerReadinessLocked(ps, &events)
			t.maybePrunePointerLocked(st, ps)
		}
		st.mu.Unlock()
		t.emitEvents(events)
	}

	// 3. defer O(1) cold block drops until persisted and under coldGateMu
	//    (never drop finalize pointer blocks).  the drop runs outside apply
	//    and only on some replicas, so it keeps every block with a job
	//    enqueued after lsn.  those jobs are live and can be counted by the
	//    run tracker.
	if t.cold != nil {
		for _, ptr := range ptrs {
			if queue.IsFinalizePointer(ptr) {
				continue
			}
			t.enqueuePendingColdOpLocked(pendingColdOp{
				lsn:        lsn,
				kind:       coldOpDropGroupTS,
				ptr:        ptr,
				ptrHash:    ptr.PointerHash(),
				groupScope: m.GroupScope,
				startMS:    m.StartMS,
				endMS:      m.EndMS,
			})
		}
		// Always enqueue a scope-level drop op when eviction is enabled so
		// BulkCancel covers both already-evicted pointers and any pointer
		// evicted concurrently during hot fan-out.
		if t.coldPtrEvictionEnabled && t.coldIdx != nil {
			t.enqueuePendingColdOpLocked(pendingColdOp{
				lsn:        lsn,
				kind:       coldOpDropScopeGroupTS,
				groupScope: m.GroupScope,
				startMS:    m.StartMS,
				endMS:      m.EndMS,
			})
		}
	}
	t.commitPreallocFinalizeSpecsLocked(lsn, 0, toFinalize, preFin)
	return nil
}

func (t *Table) applyParkBucketLocked(m *Mutation) {
	// dedicated finalize pointers are immune to parking.
	if queue.IsFinalizePointer(m.Pointer) {
		return
	}
	var events []queue.ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	ps := t.getOrCreatePointerLocked(st, m.Pointer)
	if ps.isReady {
		ps.isReady = false
		ps.lastReadyAwaiting = false
		ps.lastReadyLeaseUntilMS = 0
		st.removeReadyLocked(m.Pointer)
		t.readyPointerCount.Add(-1)
	}
	seq := t.readyGen.Add(1)
	ps.readyEventSeq = seq
	ps.parked = true
	ps.wakeAtMS = m.WakeAtMS
	ps.stateRev++
	t.l0.SetParked(m.Pointer, m.WakeAtMS)
	if t.observer != nil {
		events = append(events, queue.ReadyEvent{
			Kind:     queue.ReadyEventParked,
			Pointer:  m.Pointer,
			WakeAtMS: m.WakeAtMS,
			EventSeq: seq,
		})
	}
	st.mu.Unlock()

	if t.cold != nil {
		t.cold.SetPointerParked(t.vshard, m.Pointer.PointerHash(), true)
	}
	t.emitEvents(events)
}

func (t *Table) applyUnparkBucketLocked(m *Mutation) {
	var targets []queue.PointerKey
	if m.HasPointer {
		targets = []queue.PointerKey{m.Pointer}
	} else {
		targets = t.l0.ParkedByGroupScope(m.GroupScope)
	}

	for _, ptr := range targets {
		var events []queue.ReadyEvent
		unparked := false
		unparkedUnhydrated := false
		st := t.stripeOf(ptr)
		st.mu.Lock()
		if ps := st.ptrs[ptr]; ps != nil && ps.parked {
			if m.ConditionalOnExpiry && ps.wakeAtMS > m.NowMS {
				// A fresh ParkBucket with a later wakeAtMS committed before
				// this expiry-triggered unpark: treat as a clean no-op.
				st.mu.Unlock()
				continue
			}
			unparkedUnhydrated = !ps.coldMetaLoaded
			ps.parked = false
			ps.wakeAtMS = 0
			ps.lastUnparkedAtMS = m.NowMS
			ps.stateRev++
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
		if unparkedUnhydrated {
			t.readyGen.Add(1)
			if t.evictedReadyPtrCount.Load() > 0 {
				t.notifyExternalReady()
			}
		}
	}
}

func (t *Table) applySetScopePriorityLocked(m *Mutation) {
	t.scopeCtrl.ApplySetPriority(m.ScopeLevel, m.ScopeID, m.Pointer, m.Priority, m.PriorityVersion, m.Explicit)
}

func (t *Table) applyPauseScopeLocked(m *Mutation) {
	if !t.scopeCtrl.Pause(m.ScopeLevel, m.ScopeID, m.PauseVersion) {
		return
	}
	var events []queue.ReadyEvent
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if queue.IsFinalizePointer(ptr) || !pointerMatchesScope(ptr, m.ScopeLevel, m.ScopeID) {
				continue
			}
			if ps.isReady {
				ps.isReady = false
				ps.lastReadyAwaiting = false
				ps.lastReadyLeaseUntilMS = 0
				st.removeReadyLocked(ptr)
				t.readyPointerCount.Add(-1)
				seq := t.readyGen.Add(1)
				ps.readyEventSeq = seq
				if t.observer != nil {
					events = append(events, queue.ReadyEvent{
						Kind:     queue.ReadyEventParked,
						Pointer:  ptr,
						WakeAtMS: 0,
						EventSeq: seq,
					})
				}
			}
		}
		st.mu.Unlock()
	}
	t.readyGen.Add(1)
	t.emitEvents(events)
}

func (t *Table) applyUnpauseScopeLocked(m *Mutation) {
	if !t.scopeCtrl.Unpause(m.ScopeLevel, m.ScopeID, m.PauseVersion) {
		return
	}
	var events []queue.ReadyEvent
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if queue.IsFinalizePointer(ptr) || !pointerMatchesScope(ptr, m.ScopeLevel, m.ScopeID) {
				continue
			}
			t.updatePointerReadinessLocked(ps, &events)
		}
		st.mu.Unlock()
	}
	t.readyGen.Add(1)
	t.emitEvents(events)
	if t.evictedReadyPtrCount.Load() > 0 {
		t.notifyExternalReady()
	}
}
