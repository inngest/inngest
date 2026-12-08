package engine

import (
	"context"
	"errors"
	"sort"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func coldIndexDeleteKeysFromColdKeys(keys []coldqueue.ColdIndexKey) []ColdIndexDeleteKey {
	if len(keys) == 0 {
		return nil
	}
	out := make([]ColdIndexDeleteKey, len(keys))
	for i, k := range keys {
		mutLSN := k.LastMutLSN
		if mutLSN < k.EnqueueLSN {
			mutLSN = k.EnqueueLSN
		}
		out[i] = ColdIndexDeleteKey{ItemIDHash: k.ItemIDHash, GroupID: k.GroupID, MaxMutLSN: mutLSN}
	}
	return out
}

// ============================================================================
// Deferred Cold Block Drops (QueueColdGate)
// ============================================================================

// enqueuePendingColdOpLocked records a ColdQueueStore block drop produced
// under cmu so it executes strictly under coldGateMu and only after
// op.lsn <= persistedCommitLSN. Caller locks cmu.
func (t *Table) enqueuePendingColdOpLocked(op pendingColdOp) {
	t.pendingColdOps = append(t.pendingColdOps, op)
	t.hasPendingColdOps.Store(true)
}

// truncatePendingColdOpsLocked drops any deferred cold ops above keepLSN when
// uncommitted records are truncated. Caller locks cmu.
func (t *Table) truncatePendingColdOpsLocked(keepLSN uint64) {
	if len(t.pendingColdOps) == 0 {
		return
	}
	writeIdx := 0
	for _, op := range t.pendingColdOps {
		if op.lsn <= keepLSN {
			t.pendingColdOps[writeIdx] = op
			writeIdx++
		}
	}
	clear(t.pendingColdOps[writeIdx:])
	t.pendingColdOps = t.pendingColdOps[:writeIdx]
	t.hasPendingColdOps.Store(writeIdx > 0)
}

// drainPendingColdOpsUnderGateLocked executes all deferred cold ops whose LSN
// is <= persistedCommitLSN. Caller MUST lock coldGateMu and MUST NOT lock cmu.
func (t *Table) drainPendingColdOpsUnderGateLocked() {
	t.drainPendingColdOpsUpToImpl(0, t.refreshColdPointerWatermarks)
}

// drainPendingColdOpsUpToUnderGateLocked executes all deferred cold ops whose
// LSN is <= min(persistedCommitLSN, maxLSN) (when maxLSN > 0).
// Caller MUST lock coldGateMu and MUST NOT lock cmu.
func (t *Table) drainPendingColdOpsUpToUnderGateLocked(maxLSN uint64) {
	t.drainPendingColdOpsUpToImpl(maxLSN, t.refreshColdPointerWatermarks)
}

// refreshColdPointerWatermarks refreshes ps.hw.coldFloorMS, coldTailMaxAtMS,
// and normPoppedMaxAtMS from ColdQueueStore after a cold block drop.
// Called strictly from non-apply maintenance/spill/checkpoint paths so apply
// stays 100% pure (zero ColdWatermarkMS reads reachable from AdvanceCommit).
func (t *Table) refreshColdPointerWatermarks(ptr queue.PointerKey, ptrHash coldqueue.PointerHash) {
	if t.cold == nil {
		return
	}
	newWM0 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority)
	newWM1 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)
	var events []queue.ReadyEvent
	st := t.stripeOf(ptr)
	st.mu.Lock()
	if ps := st.ptrs[ptr]; ps != nil {
		if ps.coldCount > ps.coldWheelCount {
			if newWM1 == coldqueue.EmptyWatermarkMS {
				ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
				ps.normPoppedMaxAtMS = emptyColdTailMaxMS
			}
			ps.hw.coldFloorMS = min(newWM0, ps.effectiveNormalWatermarkMS(newWM1))
		}
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
	}
	st.mu.Unlock()
	t.emitEvents(events)
}

func (t *Table) drainPendingColdOpsUpToImpl(maxLSN uint64, refreshFn func(queue.PointerKey, coldqueue.PointerHash)) {
	if t.cold == nil || !t.hasPendingColdOps.Load() {
		return
	}
	for {
		t.cmu.Lock()
		if len(t.pendingColdOps) == 0 {
			t.hasPendingColdOps.Store(false)
			t.cmu.Unlock()
			return
		}
		pLSN := t.persistedCommitLSN.Load()
		limit := pLSN
		if maxLSN > 0 && maxLSN < limit {
			limit = maxLSN
		}
		var ready []pendingColdOp
		writeIdx := 0
		for _, op := range t.pendingColdOps {
			if op.lsn <= limit {
				ready = append(ready, op)
			} else {
				t.pendingColdOps[writeIdx] = op
				writeIdx++
			}
		}
		clear(t.pendingColdOps[writeIdx:])
		if writeIdx == 0 && cap(t.pendingColdOps) > 1024 {
			t.pendingColdOps = nil
		} else {
			t.pendingColdOps = t.pendingColdOps[:writeIdx]
		}
		t.hasPendingColdOps.Store(writeIdx > 0)
		t.cmu.Unlock()

		for _, op := range ready {
			switch op.kind {
			case coldOpDropPtr:
				if _, err := t.cold.DropPointerFIFO(t.vshard, op.ptrHash, op.lsn); err == nil {
					t.raiseUnscrubbedDropLSN(max(uint64(1), op.lsn))
				} else {
					t.recordColdFatalErr(err)
				}
			case coldOpDropGroupTS:
				_, itemsDropped, err := t.cold.DropBlocksInGroupTSRange(t.vshard, op.ptrHash, op.startMS, op.endMS, op.lsn)
				if err == nil {
					t.raiseUnscrubbedDropLSN(max(uint64(1), op.lsn))
				} else {
					t.recordColdFatalErr(err)
				}
				if itemsDropped > 0 {
					if ptr, ok := t.ptrReg.Lookup(op.ptrHash); ok {
						var events []queue.ReadyEvent
						needRefresh := false
						st := t.stripeOf(ptr)
						st.mu.Lock()
						if ps := st.ptrs[ptr]; ps != nil {
							t.decPointerColdCountLocked(ps, itemsDropped, 0, true)
							if ps.coldCount > ps.coldWheelCount {
								if refreshFn != nil {
									needRefresh = true
								} else {
									st.markColdDirtyLocked(op.ptrHash)
								}
							}
							t.updatePointerReadinessLocked(ps, &events)
							t.maybePrunePointerLocked(st, ps)
						}
						st.mu.Unlock()
						t.emitEvents(events)
						if needRefresh {
							refreshFn(ptr, op.ptrHash)
						}
					}
				}
			case coldOpMarkGroupDirty:
				if t.coldItemCount.Load() > 0 && t.coldIdx != nil {
					maxValid, aborted := t.coldIdxReadState()
					ents, err := t.coldIdx.ItemsByGroup(op.groupID, maxValid, aborted)
					if err != nil {
						if !(t.closed.Load() && errors.Is(err, ErrColdIndexClosed)) {
							t.recordColdIdxRetryErr(err)
						}
					} else if len(ents) > 0 {
						seenPtrs := make(map[coldqueue.PointerHash]struct{})
						for i := range ents {
							ph := ents[i].PointerHash
							if _, dup := seenPtrs[ph]; dup {
								continue
							}
							seenPtrs[ph] = struct{}{}
							if ptr, ok := t.ptrReg.Lookup(ph); ok {
								st := t.stripeOf(ptr)
								st.mu.Lock()
								st.markColdDirtyLocked(ph)
								st.mu.Unlock()
							}
						}
					}
				}
			}
		}

		// Re-check once if persistedCommitLSN advanced concurrently while we
		// locked coldGateMu so a racing SetPersistedCommitLSN whose TryLock
		// failed never leaves newly-persisted ops stranded.
		if writeIdx == 0 || (maxLSN > 0 && pLSN >= maxLSN) || t.persistedCommitLSN.Load() <= pLSN {
			return
		}
	}
}

// tryDrainPendingColdOps attempts a non-blocking drain of persisted pending
// cold ops. If a checkpoint currently has coldGateMu locked, it returns immediately
// without blocking foreground commits; the checkpoint drains them after
// WriteCheckpoint finishes. Caller MUST NOT lock cmu or coldGateMu.
func (t *Table) tryDrainPendingColdOps() {
	if t.cold == nil || !t.hasPendingColdOps.Load() || t.closed.Load() {
		return
	}
	if !t.coldGateMu.TryLock() {
		return
	}
	t.drainPendingColdOpsUpToImpl(0, nil)
	t.coldGateMu.Unlock()
}

// ============================================================================
// L0 Promotion, Cold Spill/Refill & Checkpoint/Restore
// ============================================================================

// PromoteDue promotes all due L0 items (AtMS <= nowMS + 5s) into their pointer
// HeadWindows and advances ColdQueueStore's disk timing wheel when configured.
func (t *Table) PromoteDue(ctx context.Context, nowMS int64) (int, error) {
	if t.closed.Load() {
		return 0, queue.ErrClosed
	}
	if floor := t.lastAppliedNowMS.Load(); floor > nowMS {
		nowMS = floor
	}
	horizonMS := nowMS + L0ImmediateHorizonMS
	due := t.l0.CollectDueL0(horizonMS)
	if len(due) > 0 {
		sim.BuggifyYield("queue.l0.after_detach")
	}
	promoted := 0
	for _, ent := range due {
		if t.insertPromotedL0Entry(ent) {
			promoted++
		}
	}

	if t.cold != nil {
		var coldEvents []queue.ReadyEvent
		var promotedDelKeys []ColdIndexDeleteKey
		t.coldGateMu.Lock()
		t.drainPendingColdOpsUnderGateLocked()
		t.cmu.Lock()
		tombCheck := t.makeWheelCopyCheck()
		if len(t.stormPromotedInFlight) > 0 {
			baseCheck := tombCheck
			tombCheck = func(ci *coldqueue.ColdItem) bool {
				if prevMut, inFlight := t.stormPromotedInFlight[ci.ItemIDHash]; inFlight && prevMut >= coldItemMutLSN(ci) {
					// Already moved to ColdFIFO on a prior failed storm attempt;
					// let insertPromotedColdBatchLocked skip it cleanly without
					// double-decrementing coldWheelCount/coldCount/backlogSize.
					return false
				}
				return baseCheck(ci)
			}
		}
		budget := coldqueue.CascadeBudget{
			MaxItems:          4096,
			MaxBytes:          16 << 20,
			PromoteDeadlineMS: horizonMS,
		}
		onDue := func(batch []coldqueue.ColdItem, stormMode bool) error {
			n, bErr := t.insertPromotedColdBatchLocked(batch, stormMode, &coldEvents, &promotedDelKeys)
			promoted += n
			return bErr
		}
		var err error
		if ms, ok := t.cold.(coldqueue.ColdMaintenanceStore); ok {
			awStats, awErr := ms.AdvanceWheelWithStats(ctx, t.vshard, nowMS, budget, tombCheck, onDue)
			err = awErr
			for ptrHash, skippedN := range awStats.SkippedByPtr {
				if skippedN <= 0 {
					continue
				}
				if ptr, hasPtr := t.ptrReg.Lookup(ptrHash); hasPtr {
					st := t.stripeOf(ptr)
					st.mu.Lock()
					if ps := st.ptrs[ptr]; ps != nil {
						t.decPointerColdCountLocked(ps, 0, skippedN, true)
						t.updatePointerReadinessLocked(ps, &coldEvents)
						t.maybePrunePointerLocked(st, ps)
					}
					st.mu.Unlock()
				}
			}
			if len(awStats.SkippedKeys) > 0 {
				promotedDelKeys = append(promotedDelKeys, coldIndexDeleteKeysFromColdKeys(awStats.SkippedKeys)...)
			}
		} else {
			_, _, err = t.cold.AdvanceWheel(ctx, t.vshard, nowMS, budget, tombCheck, onDue)
		}
		if err == nil && len(t.stormPromotedInFlight) > 0 {
			clear(t.stormPromotedInFlight)
		}
		t.cmu.Unlock()
		t.queuePendingIdxDeletesLocked(promotedDelKeys)
		t.emitEvents(coldEvents)
		t.coldGateMu.Unlock()
		if err != nil {
			t.recordColdFatalErr(err)
			return promoted, err
		}
	}
	return promoted, nil
}

func (t *Table) promoteDueForPointer(ptr queue.PointerKey, horizonMS int64) int {
	due := t.l0.CollectDueForPointer(ptr, horizonMS)
	if len(due) > 0 {
		sim.BuggifyYield("queue.l0.after_detach")
	}
	promoted := 0
	for _, ent := range due {
		if t.insertPromotedL0Entry(ent) {
			promoted++
		}
	}
	return promoted
}

func (t *Table) insertPromotedL0Entry(ent l0Entry) bool {
	var events []queue.ReadyEvent
	t.cmu.Lock()
	st := t.stripeOf(ent.Pointer)
	st.mu.Lock()

	// Atomically claim the in-transit L0 entry under QueueCommit -> QueueStripe -> QueueTracker -> QueueWheel.
	// If a concurrent Cancel or Claim already removed it during queue.l0.after_detach,
	// TakeInTransit returns false and we must NOT double-free or double-decrement.
	t.trackerMu.Lock()
	claimedEnt, stillInTransit := t.l0.TakeInTransit(ent.Entry.ItemIDHash)
	if !stillInTransit {
		t.trackerMu.Unlock()
		st.mu.Unlock()
		t.cmu.Unlock()
		return false
	}
	ps := t.getOrCreatePointerLocked(st, claimedEnt.Pointer)
	if ps.l0Count > 0 {
		ps.l0Count--
	}
	t.l0ItemCount.Add(-1)

	_, _, stillTracked := t.tracker.GetByItem(claimedEnt.Entry.ItemIDHash)
	canceled := !stillTracked
	if !canceled && t.tombstones.HasAny() {
		canceled = t.tombstones.IsColdItemCanceled(
			claimedEnt.Pointer.Scope.L4,
			claimedEnt.Pointer.PointerHash(),
			claimedEnt.Entry.GroupID,
			claimedEnt.Entry.ItemIDHash,
			claimedEnt.Entry.EnqueueLSN,
		)
	}
	if canceled {
		if stillTracked {
			t.tracker.RemoveItem(claimedEnt.Entry.ItemIDHash)
		}
		t.trackerMu.Unlock()
		_ = t.arena.Free(claimedEnt.Entry.ArenaHandle)
		t.backlogSize.Add(-1)
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
		st.mu.Unlock()
		t.emitEvents(events)
		t.cmu.Unlock()
		return false
	}

	if !ps.hw.Insert(claimedEnt.Entry) {
		t.trackerMu.Unlock()
		_ = t.arena.Free(claimedEnt.Entry.ArenaHandle)
		t.backlogSize.Add(-1)
		t.maybePrunePointerLocked(st, ps)
		st.mu.Unlock()
		t.cmu.Unlock()
		return false
	}
	t.hotItemCount.Add(1)
	t.tracker.UpdateItem(claimedEnt.Entry.ItemIDHash, func(ref *JobRef) {
		ref.StateFlags = jobFlagInHot
	})
	t.trackerMu.Unlock()

	t.updatePointerReadinessLocked(ps, &events)
	st.mu.Unlock()
	t.emitEvents(events)
	t.cmu.Unlock()
	return true
}

// insertPromotedColdBatchLocked promotes due wheel items into hot HeadWindows
// (and, when stormMode is true, caps per-pointer HeadWindow insertions at K_hot
// while streaming excess due items directly into ColdFIFO via AppendFIFO with
// zero hot Arena allocations).
//
// In non-storm mode, returning ErrArenaFull before any mutation ensures
// ColdQueueStore.AdvanceWheel does NOT consume or retire the wheel segment.
// Caller locks coldGateMu and cmu (QueueCommit).
func (t *Table) insertPromotedColdBatchLocked(batch []coldqueue.ColdItem, stormMode bool, events *[]queue.ReadyEvent, delKeys *[]ColdIndexDeleteKey) (int, error) {
	type livePromo struct {
		ptr    queue.PointerKey
		ci     *coldqueue.ColdItem
		handle ArenaHandle
		encLen uint32
	}
	type deadPromo struct {
		ptr queue.PointerKey
		ci  *coldqueue.ColdItem
	}
	live := make([]livePromo, 0, len(batch))
	var deadItems []deadPromo
	t.trackerMu.Lock()
	for i := range batch {
		ci := &batch[i]
		mutLSN := coldItemMutLSN(ci)
		if prevMut, inFlight := t.stormPromotedInFlight[ci.ItemIDHash]; inFlight && prevMut >= mutLSN {
			// Already physically written to ColdFIFO (with coldWheelCount
			// decremented) during an earlier failed storm-mode attempt; skip
			// without resurrecting acked items or double-decrementing counters.
			continue
		}
		ptr, ok := t.ptrReg.Lookup(ci.PointerHash)
		if !ok {
			continue
		}
		if t.tombstones.IsColdItemDead(ptr.Scope.L4, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN) {
			deadItems = append(deadItems, deadPromo{ptr: ptr, ci: ci})
			continue
		}
		if t.tracker.HasItem(ci.ItemIDHash) {
			// Already promoted to Hot/L0/InProg (e.g. from an earlier storm-mode
			// retry after a partial AppendFIFO error); skip without double-decrementing.
			continue
		}
		ent, _, ok, err := t.lookupLiveColdItemErr(ci.ItemIDHash)
		if err != nil {
			t.trackerMu.Unlock()
			return 0, err
		}
		if ok && !ent.IsWheel {
			// Already moved from Cold Wheel -> Cold FIFO on an earlier storm-mode retry.
			continue
		}
		live = append(live, livePromo{ptr: ptr, ci: ci})
	}
	t.trackerMu.Unlock()

	applyDead := func() {
		for _, dp := range deadItems {
			st := t.stripeOf(dp.ptr)
			st.mu.Lock()
			if ps := st.ptrs[dp.ptr]; ps != nil {
				t.decPointerColdCountLocked(ps, 0, 1, true)
				t.updatePointerReadinessLocked(ps, events)
				t.maybePrunePointerLocked(st, ps)
			}
			st.mu.Unlock()
			*delKeys = append(*delKeys, ColdIndexDeleteKey{
				ItemIDHash: dp.ci.ItemIDHash,
				GroupID:    dp.ci.GroupID,
				MaxMutLSN:  coldItemMutLSN(dp.ci),
			})
		}
	}

	if len(live) == 0 {
		applyDead()
		return 0, nil
	}

	if stormMode && t.cold != nil {
		// Group by pointer and sort each pointer's due items ascending so the
		// earliest items fill HeadWindow up to K_hot and excess items stream
		// directly into ColdFIFO without allocating hot arena pages.
		//
		// Two-phase commit: execute ALL ColdFIFO AppendFIFO calls across ALL
		// pointers BEFORE committing ANY item into ANY HeadWindow so a partial
		// AppendFIFO failure on pointer B can NEVER expose pointer A's
		// HeadWindow items to workers before AdvanceWheel retries the segment.
		byPtr := make(map[queue.PointerKey][]livePromo)
		ptrOrder := make([]queue.PointerKey, 0, 8)
		for _, lp := range live {
			if _, exists := byPtr[lp.ptr]; !exists {
				ptrOrder = append(ptrOrder, lp.ptr)
			}
			byPtr[lp.ptr] = append(byPtr[lp.ptr], lp)
		}

		kHot := t.AdaptiveKHot()
		if kHot < 1 {
			kHot = 1
		}

		type stormPtrPlan struct {
			ptr         queue.PointerKey
			ptrHash     coldqueue.PointerHash
			parked      bool
			hotSlice    []livePromo
			coldSlice   []livePromo
			prioItems   []coldqueue.ColdItem
			normItems   []coldqueue.ColdItem
			prioHints   []coldqueue.ColdLocHint
			normHints   []coldqueue.ColdLocHint
			minColdAtMS int64
			maxNormAtMS int64
			prioWritten bool
			normWritten bool
		}
		plans := make([]stormPtrPlan, len(ptrOrder))
		freeAllPlanHandles := func() {
			for i := range plans {
				for j := range plans[i].hotSlice {
					if plans[i].hotSlice[j].handle != InvalidArenaHandle {
						_ = t.arena.Free(plans[i].hotSlice[j].handle)
						plans[i].hotSlice[j].handle = InvalidArenaHandle
					}
				}
			}
		}

		totalHot := 0
		for pi, ptr := range ptrOrder {
			items := byPtr[ptr]
			sort.Slice(items, func(i, j int) bool {
				if items[i].ci.AtMS != items[j].ci.AtMS {
					return items[i].ci.AtMS < items[j].ci.AtMS
				}
				return items[i].ci.ItemIDHash.Less(items[j].ci.ItemIDHash)
			})

			st := t.stripeOf(ptr)
			st.mu.Lock()
			ps := t.getOrCreatePointerLocked(st, ptr)
			hwLen := ps.hw.Len()
			parked := ps.parked
			coldFloor := ps.hw.coldFloorMS
			coldTailMax := ps.hw.coldTailMaxAtMS
			normPoppedMax := ps.normPoppedMaxAtMS
			st.mu.Unlock()

			hotRoom := kHot - hwLen
			if hotRoom < 0 {
				hotRoom = 0
			}
			if hotRoom > len(items) {
				hotRoom = len(items)
			}

			hotSlice := items[:hotRoom]
			coldSlice := items[hotRoom:]

			// Allocate hot arena handles up to hotRoom; if arena headroom runs
			// out in storm mode, overflow the remainder directly to coldSlice.
			for i := range hotSlice {
				ci := hotSlice[i].ci
				h, encLen, err := t.arena.AllocPackedItemRespectingReserved(ci.ItemID, ci.ConstraintKeys, ci.Payload)
				if err != nil {
					if errors.Is(err, errArenaOutOfMemory) {
						rem := make([]livePromo, 0, len(hotSlice)-i+len(coldSlice))
						rem = append(rem, hotSlice[i:]...)
						rem = append(rem, coldSlice...)
						hotSlice = hotSlice[:i]
						coldSlice = rem
						break
					}
					plans[pi].hotSlice = hotSlice[:i]
					freeAllPlanHandles()
					return 0, err
				}
				hotSlice[i].handle = h
				hotSlice[i].encLen = encLen
			}
			totalHot += len(hotSlice)

			plan := stormPtrPlan{
				ptr:         ptr,
				ptrHash:     ptr.PointerHash(),
				parked:      parked,
				hotSlice:    hotSlice,
				coldSlice:   coldSlice,
				minColdAtMS: coldqueue.EmptyWatermarkMS,
				maxNormAtMS: emptyColdTailMaxMS,
			}
			for i := range coldSlice {
				ci := *coldSlice[i].ci
				routePriority := (coldFloor != coldqueue.EmptyWatermarkMS && ci.AtMS < coldFloor) ||
					(coldTailMax != emptyColdTailMaxMS && ci.AtMS < coldTailMax) ||
					(normPoppedMax != emptyColdTailMaxMS && ci.AtMS < normPoppedMax)
				if routePriority {
					plan.prioItems = append(plan.prioItems, ci)
				} else {
					plan.normItems = append(plan.normItems, ci)
					if ci.AtMS > coldTailMax {
						coldTailMax = ci.AtMS
					}
					if ci.AtMS > plan.maxNormAtMS {
						plan.maxNormAtMS = ci.AtMS
					}
				}
				if ci.AtMS < plan.minColdAtMS {
					plan.minColdAtMS = ci.AtMS
				}
				if ci.AtMS < coldFloor {
					coldFloor = ci.AtMS
				}
			}
			plans[pi] = plan
		}

		if totalHot > 0 {
			t.trackerMu.Lock()
			capErr := t.tracker.EnsureCapacity(totalHot)
			t.trackerMu.Unlock()
			if capErr != nil {
				freeAllPlanHandles()
				return 0, capErr
			}
		}

		recordStormInFlight := func(cis []coldqueue.ColdItem) {
			if len(cis) == 0 {
				return
			}
			if t.stormPromotedInFlight == nil {
				t.stormPromotedInFlight = make(map[queue.ItemKey]uint64, len(cis))
			}
			for i := range cis {
				ci := &cis[i]
				mut := coldItemMutLSN(ci)
				if prev, exists := t.stormPromotedInFlight[ci.ItemIDHash]; !exists || mut > prev {
					t.stormPromotedInFlight[ci.ItemIDHash] = mut
				}
			}
		}

		commitWrittenColdPlan := func(p *stormPtrPlan, markDirty bool) error {
			var idxEntries []ColdIndexEntry
			var moved int64
			minAt := coldqueue.EmptyWatermarkMS
			maxNorm := emptyColdTailMaxMS
			appendWritten := func(cis []coldqueue.ColdItem, hints []coldqueue.ColdLocHint, isNorm bool) {
				recordStormInFlight(cis)
				for i := range cis {
					ci := &cis[i]
					moved++
					if ci.AtMS < minAt {
						minAt = ci.AtMS
					}
					if isNorm && ci.AtMS > maxNorm {
						maxNorm = ci.AtMS
					}
					if t.coldIdx != nil {
						var hint coldqueue.ColdLocHint
						if i < len(hints) {
							hint = hints[i]
						}
						idxEntries = append(idxEntries, ColdIndexEntry{
							ItemIDHash:  ci.ItemIDHash,
							GroupID:     ci.GroupID,
							PointerHash: p.ptrHash,
							AtMS:        ci.AtMS,
							EnqueueLSN:  ci.EnqueueLSN,
							MutLSN:      coldItemMutLSN(ci),
							ColdLoc:     hint,
							IsWheel:     false,
							ItemID:      ci.ItemID,
						})
					}
				}
			}
			if p.prioWritten {
				appendWritten(p.prioItems, p.prioHints, false)
			}
			if p.normWritten {
				appendWritten(p.normItems, p.normHints, true)
			}
			if moved == 0 {
				return nil
			}
			var putErr error
			if t.coldIdx != nil && len(idxEntries) > 0 {
				putErr = t.coldIdx.PutBatch(t.currentSpillEpoch.Load(), idxEntries)
				if putErr != nil {
					t.recordColdIdxFatalErr(putErr)
				}
			}
			st := t.stripeOf(p.ptr)
			st.mu.Lock()
			if psCur := st.ptrs[p.ptr]; psCur != nil {
				if psCur.coldWheelCount >= moved {
					psCur.coldWheelCount -= moved
				} else {
					psCur.coldWheelCount = 0
				}
				if psCur.coldWheelCount == 0 {
					psCur.coldWheelMinAtMS = coldqueue.EmptyWatermarkMS
				}
				if minAt < psCur.hw.coldFloorMS {
					psCur.hw.coldFloorMS = minAt
				}
				if maxNorm > psCur.hw.coldTailMaxAtMS {
					psCur.hw.coldTailMaxAtMS = maxNorm
				}
				t.updatePointerReadinessLocked(psCur, events)
			}
			if markDirty {
				st.markColdDirtyLocked(p.ptrHash)
			}
			st.mu.Unlock()
			return putErr
		}

		// Phase 1: execute ALL ColdFIFO AppendFIFO writes across ALL pointers.
		for pi := range plans {
			p := &plans[pi]
			if len(p.prioItems) > 0 {
				hints, err := t.cold.AppendFIFO(t.vshard, p.ptrHash, coldqueue.LanePriority, p.parked, p.prioItems)
				if err != nil {
					t.recordColdFatalErr(err)
					freeAllPlanHandles()
					for pj := 0; pj < pi; pj++ {
						_ = commitWrittenColdPlan(&plans[pj], true)
					}
					return 0, err
				}
				p.prioHints = hints
				p.prioWritten = true
				t.hasEverSpilled.Store(true)
			}
			if len(p.normItems) > 0 {
				hints, err := t.cold.AppendFIFO(t.vshard, p.ptrHash, coldqueue.LaneNormal, p.parked, p.normItems)
				if err != nil {
					t.recordColdFatalErr(err)
					freeAllPlanHandles()
					for pj := 0; pj <= pi; pj++ {
						_ = commitWrittenColdPlan(&plans[pj], true)
					}
					return 0, err
				}
				p.normHints = hints
				p.normWritten = true
				t.hasEverSpilled.Store(true)
			}
		}

		// Write ColdIndex entries for all ColdFIFO-appended items BEFORE
		// committing any HeadWindow items.
		if t.coldIdx != nil {
			var allEntries []ColdIndexEntry
			for pi := range plans {
				p := &plans[pi]
				appendIdxEntries := func(cis []coldqueue.ColdItem, hints []coldqueue.ColdLocHint) {
					for i := range cis {
						ci := &cis[i]
						var hint coldqueue.ColdLocHint
						if i < len(hints) {
							hint = hints[i]
						}
						allEntries = append(allEntries, ColdIndexEntry{
							ItemIDHash:  ci.ItemIDHash,
							GroupID:     ci.GroupID,
							PointerHash: p.ptrHash,
							AtMS:        ci.AtMS,
							EnqueueLSN:  ci.EnqueueLSN,
							MutLSN:      coldItemMutLSN(ci),
							ColdLoc:     hint,
							IsWheel:     false,
							ItemID:      ci.ItemID,
						})
					}
				}
				if p.prioWritten {
					appendIdxEntries(p.prioItems, p.prioHints)
				}
				if p.normWritten {
					appendIdxEntries(p.normItems, p.normHints)
				}
			}
			if len(allEntries) > 0 {
				if putErr := t.coldIdx.PutBatch(t.currentSpillEpoch.Load(), allEntries); putErr != nil {
					t.recordColdIdxFatalErr(putErr)
					freeAllPlanHandles()
					for pi := range plans {
						p := &plans[pi]
						if !p.prioWritten && !p.normWritten {
							continue
						}
						var moved int64
						if p.prioWritten {
							recordStormInFlight(p.prioItems)
							moved += int64(len(p.prioItems))
						}
						if p.normWritten {
							recordStormInFlight(p.normItems)
							moved += int64(len(p.normItems))
						}
						st := t.stripeOf(p.ptr)
						st.mu.Lock()
						if psCur := st.ptrs[p.ptr]; psCur != nil {
							if psCur.coldWheelCount >= moved {
								psCur.coldWheelCount -= moved
							} else {
								psCur.coldWheelCount = 0
							}
							if psCur.coldWheelCount == 0 {
								psCur.coldWheelMinAtMS = coldqueue.EmptyWatermarkMS
							}
							if p.minColdAtMS < psCur.hw.coldFloorMS {
								psCur.hw.coldFloorMS = p.minColdAtMS
							}
							if p.maxNormAtMS > psCur.hw.coldTailMaxAtMS {
								psCur.hw.coldTailMaxAtMS = p.maxNormAtMS
							}
							t.updatePointerReadinessLocked(psCur, events)
						}
						st.markColdDirtyLocked(p.ptrHash)
						st.mu.Unlock()
					}
					return 0, putErr
				}
			}
		}

		// Phase 2: all ColdFIFO and ColdIndex writes succeeded — commit
		// HeadWindow insertions and wheel->FIFO accounting across all pointers.
		promoted := 0
		for pi := range plans {
			p := &plans[pi]
			st := t.stripeOf(p.ptr)
			st.mu.Lock()
			ps := t.getOrCreatePointerLocked(st, p.ptr)

			for i := range p.hotSlice {
				hp := &p.hotSlice[i]
				ci := hp.ci
				mutLSN := coldItemMutLSN(ci)
				t.trackerMu.Lock()
				if t.tracker.HasItem(ci.ItemIDHash) ||
					t.tombstones.IsColdItemDead(p.ptr.Scope.L4, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN) {
					t.trackerMu.Unlock()
					_ = t.arena.Free(hp.handle)
					t.decPointerColdCountLocked(ps, 0, 1, true)
					*delKeys = append(*delKeys, ColdIndexDeleteKey{ItemIDHash: ci.ItemIDHash, GroupID: ci.GroupID, MaxMutLSN: mutLSN})
					continue
				}
				if !ps.hw.Insert(hotEntry{
					AtMS:                ci.AtMS,
					ItemIDHash:          ci.ItemIDHash,
					GroupID:             ci.GroupID,
					EnqueueLSN:          ci.EnqueueLSN,
					LastMutLSN:          mutLSN,
					Flags:               ci.Flags,
					Attempt:             ci.Attempt,
					ScavengeCount:       ci.ScavengeCount,
					ProvisionalExpiries: ci.ProvisionalExpiries,
					ArenaHandle:         hp.handle,
					EncodedLen:          hp.encLen,
				}) {
					t.trackerMu.Unlock()
					_ = t.arena.Free(hp.handle)
					t.decPointerColdCountLocked(ps, 0, 1, true)
					*delKeys = append(*delKeys, ColdIndexDeleteKey{ItemIDHash: ci.ItemIDHash, GroupID: ci.GroupID, MaxMutLSN: mutLSN})
					continue
				}
				t.decPointerColdCountLocked(ps, 0, 1, false)
				t.hotItemCount.Add(1)
				_ = t.tracker.Upsert(ci.GroupID, JobRef{
					ItemIDHash:  ci.ItemIDHash,
					PointerHash: ci.PointerHash,
					AtMS:        ci.AtMS,
					EnqueueLSN:  ci.EnqueueLSN,
					LastMutLSN:  mutLSN,
					StateFlags:  jobFlagInHot,
				})
				t.trackerMu.Unlock()
				*delKeys = append(*delKeys, ColdIndexDeleteKey{ItemIDHash: ci.ItemIDHash, GroupID: ci.GroupID, MaxMutLSN: mutLSN})
				promoted++
			}

			if len(p.coldSlice) > 0 {
				moved := int64(len(p.coldSlice))
				if ps.coldWheelCount >= moved {
					ps.coldWheelCount -= moved
				} else {
					ps.coldWheelCount = 0
				}
				if ps.coldWheelCount == 0 {
					ps.coldWheelMinAtMS = coldqueue.EmptyWatermarkMS
				}
				if p.minColdAtMS < ps.hw.coldFloorMS {
					ps.hw.coldFloorMS = p.minColdAtMS
				}
				if p.maxNormAtMS > ps.hw.coldTailMaxAtMS {
					ps.hw.coldTailMaxAtMS = p.maxNormAtMS
				}
				promoted += len(p.coldSlice)
			}

			t.updatePointerReadinessLocked(ps, events)
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
		}
		applyDead()
		return promoted, nil
	}

	// Pre-allocate ALL arena handles before mutating ANY item, honoring bytes
	// pre-reserved for staged primary Enqueue/CommitLease/Requeue mutations.
	for i := range live {
		ci := live[i].ci
		h, encLen, err := t.arena.AllocPackedItemRespectingReserved(ci.ItemID, ci.ConstraintKeys, ci.Payload)
		if err != nil {
			for j := 0; j < i; j++ {
				_ = t.arena.Free(live[j].handle)
			}
			if errors.Is(err, errArenaOutOfMemory) {
				err = queue.ErrArenaFull
			}
			return 0, err
		}
		live[i].handle = h
		live[i].encLen = encLen
	}

	t.trackerMu.Lock()
	capErr := t.tracker.EnsureCapacity(len(live))
	t.trackerMu.Unlock()
	if capErr != nil {
		for j := range live {
			_ = t.arena.Free(live[j].handle)
		}
		return 0, capErr
	}

	applyDead()

	promoted := 0
	for i := range live {
		p := &live[i]
		ci := p.ci
		mutLSN := coldItemMutLSN(ci)
		st := t.stripeOf(p.ptr)
		st.mu.Lock()
		ps := t.getOrCreatePointerLocked(st, p.ptr)

		t.trackerMu.Lock()
		if t.tracker.HasItem(ci.ItemIDHash) ||
			t.tombstones.IsColdItemDead(p.ptr.Scope.L4, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN) {
			t.trackerMu.Unlock()
			_ = t.arena.Free(p.handle)
			t.decPointerColdCountLocked(ps, 0, 1, true)
			*delKeys = append(*delKeys, ColdIndexDeleteKey{ItemIDHash: ci.ItemIDHash, GroupID: ci.GroupID, MaxMutLSN: mutLSN})
			t.updatePointerReadinessLocked(ps, events)
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
			continue
		}

		inserted := ps.hw.Insert(hotEntry{
			AtMS:                ci.AtMS,
			ItemIDHash:          ci.ItemIDHash,
			GroupID:             ci.GroupID,
			EnqueueLSN:          ci.EnqueueLSN,
			LastMutLSN:          mutLSN,
			Flags:               ci.Flags,
			Attempt:             ci.Attempt,
			ScavengeCount:       ci.ScavengeCount,
			ProvisionalExpiries: ci.ProvisionalExpiries,
			ArenaHandle:         p.handle,
			EncodedLen:          p.encLen,
		})
		if !inserted {
			t.trackerMu.Unlock()
			_ = t.arena.Free(p.handle)
			t.decPointerColdCountLocked(ps, 0, 1, true)
			*delKeys = append(*delKeys, ColdIndexDeleteKey{ItemIDHash: ci.ItemIDHash, GroupID: ci.GroupID, MaxMutLSN: mutLSN})
			t.updatePointerReadinessLocked(ps, events)
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
			continue
		}
		t.decPointerColdCountLocked(ps, 0, 1, false)
		t.hotItemCount.Add(1)
		_ = t.tracker.Upsert(ci.GroupID, JobRef{
			ItemIDHash:  ci.ItemIDHash,
			PointerHash: ci.PointerHash,
			AtMS:        ci.AtMS,
			EnqueueLSN:  ci.EnqueueLSN,
			LastMutLSN:  mutLSN,
			StateFlags:  jobFlagInHot,
		})
		t.trackerMu.Unlock()
		*delKeys = append(*delKeys, ColdIndexDeleteKey{ItemIDHash: ci.ItemIDHash, GroupID: ci.GroupID, MaxMutLSN: mutLSN})
		t.updatePointerReadinessLocked(ps, events)
		st.mu.Unlock()
		promoted++
	}
	return promoted, nil
}

// makeWheelCopyCheck returns the leaf-locked tombstone/superseded check used
// by AdvanceWheel, TrimDeadWheel, and DefragStepItems.
func (t *Table) makeWheelCopyCheck() coldqueue.ItemTombstoneCheck {
	return func(ci *coldqueue.ColdItem) bool {
		ptr, ok := t.ptrReg.Lookup(ci.PointerHash)
		if !ok {
			return true
		}
		return t.tombstones.IsColdItemDead(ptr.Scope.L4, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci))
	}
}

// makeWheelCopyCheckUpTo returns a tombstone/superseded check for cold
// maintenance (TrimDeadWheel, DefragStepItems) that ignores unpersisted
// tombstones/rules/superseded entries committed above maxTombLSN.
func (t *Table) makeWheelCopyCheckUpTo(maxTombLSN uint64) coldqueue.ItemTombstoneCheck {
	return t.makeWheelCopyCheckUpToTracked(maxTombLSN, nil)
}

// makeWheelCopyCheckUpToTracked is like makeWheelCopyCheckUpTo, but sets
// inconclusive when an unregistered pointer cannot be proven dead at
// maxTombLSN (e.g. a BulkCancelRule requires Scope.L4 while newer unpersisted
// commits are still in flight). Callers such as DefragStepItems MUST NOT stamp
// ScrubBarrierLSN when inconclusive is set, preventing dead items from being
// copied forward under a higher barrier and resurrected after tombstone GC.
func (t *Table) makeWheelCopyCheckUpToTracked(maxTombLSN uint64, inconclusive *atomic.Bool) coldqueue.ItemTombstoneCheck {
	if maxTombLSN == 0 {
		return func(_ *coldqueue.ColdItem) bool {
			if inconclusive != nil {
				inconclusive.Store(true)
			}
			return false
		}
	}
	return func(ci *coldqueue.ColdItem) bool {
		mutLSN := coldItemMutLSN(ci)
		ptr, ok := t.ptrReg.Lookup(ci.PointerHash)
		if !ok {
			if t.tombstones.IsColdItemDeadUpTo([16]byte{}, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN, maxTombLSN) {
				return true
			}
			// Only treat an unregistered pointer as dead once all committed and
			// applied mutations (including any in-flight CancelPointer) are
			// durably persisted.
			if t.committed.Load() <= maxTombLSN && t.appliedLSN.Load() <= maxTombLSN {
				return true
			}
			if inconclusive != nil {
				inconclusive.Store(true)
			}
			return false
		}
		return t.tombstones.IsColdItemDeadUpTo(ptr.Scope.L4, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN, maxTombLSN)
	}
}

// makePointerCopyCheck returns the leaf-locked tombstone/superseded check used
// by PopFIFO for ptr's cold FIFO.
func (t *Table) makePointerCopyCheck(ptr queue.PointerKey) coldqueue.ItemTombstoneCheck {
	ptrHash := ptr.PointerHash()
	scope := ptr.Scope.L4
	return func(ci *coldqueue.ColdItem) bool {
		return t.tombstones.IsColdItemDead(scope, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci))
	}
}

// makePointerCopyCheckUpTo returns a persisted-LSN-gated tombstone/superseded
// check for TrimDeadHead on ptr's cold FIFO.
func (t *Table) makePointerCopyCheckUpTo(ptr queue.PointerKey, maxTombLSN uint64) coldqueue.ItemTombstoneCheck {
	if maxTombLSN == 0 {
		return func(_ *coldqueue.ColdItem) bool { return false }
	}
	ptrHash := ptr.PointerHash()
	scope := ptr.Scope.L4
	return func(ci *coldqueue.ColdItem) bool {
		return t.tombstones.IsColdItemDeadUpTo(scope, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci), maxTombLSN)
	}
}
