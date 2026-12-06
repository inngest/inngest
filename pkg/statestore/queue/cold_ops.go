package queue

import (
	"context"
	"errors"
	"sort"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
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
	t.drainPendingColdOpsUpToUnderGateLocked(0)
}

// drainPendingColdOpsUpToUnderGateLocked executes all deferred cold ops whose
// LSN is <= min(persistedCommitLSN, maxLSN) (when maxLSN > 0).
// Caller MUST lock coldGateMu and MUST NOT lock cmu.
func (t *Table) drainPendingColdOpsUpToUnderGateLocked(maxLSN uint64) {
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
				blocksFreed, _ := t.cold.DropPointerFIFO(t.vshard, op.ptrHash, op.lsn)
				if blocksFreed > 0 {
					t.raiseUnscrubbedDropLSN(op.lsn)
				}
			case coldOpDropGroupTS:
				blocksFreed, itemsDropped, _ := t.cold.DropBlocksInGroupTSRange(t.vshard, op.ptrHash, op.startMS, op.endMS)
				if blocksFreed > 0 {
					t.raiseUnscrubbedDropLSN(op.lsn)
				}
				if itemsDropped > 0 {
					if ptr, ok := t.ptrReg.Lookup(op.ptrHash); ok {
						var events []ReadyEvent
						st := t.stripeOf(ptr)
						st.mu.Lock()
						if ps := st.ptrs[ptr]; ps != nil {
							t.decPointerColdCountLocked(ps, itemsDropped, 0, true)
							t.updatePointerReadinessLocked(ps, &events)
							t.maybePrunePointerLocked(st, ps)
						}
						st.mu.Unlock()
						t.emitEvents(events)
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
	t.drainPendingColdOpsUnderGateLocked()
	t.coldGateMu.Unlock()
}

// ============================================================================
// L0 Promotion, Cold Spill/Refill & Checkpoint/Restore
// ============================================================================

// PromoteDue promotes all due L0 items (AtMS <= nowMS + 5s) into their pointer
// HeadWindows and advances ColdQueueStore's disk timing wheel when configured.
func (t *Table) PromoteDue(ctx context.Context, nowMS int64) (int, error) {
	if t.closed.Load() {
		return 0, ErrClosed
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
		var coldEvents []ReadyEvent
		var promotedDelKeys []ColdIndexDeleteKey
		t.coldGateMu.Lock()
		t.drainPendingColdOpsUnderGateLocked()
		t.cmu.Lock()
		tombCheck := t.makeWheelCopyCheck()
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
		t.cmu.Unlock()
		t.queuePendingIdxDeletesLocked(promotedDelKeys)
		t.coldGateMu.Unlock()
		t.emitEvents(coldEvents)
		if err != nil {
			return promoted, err
		}
	}
	return promoted, nil
}

func (t *Table) promoteDueForPointer(ptr PointerKey, horizonMS int64) int {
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
	var events []ReadyEvent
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
		t.cmu.Unlock()
		t.emitEvents(events)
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
	t.cmu.Unlock()
	t.emitEvents(events)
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
func (t *Table) insertPromotedColdBatchLocked(batch []coldqueue.ColdItem, stormMode bool, events *[]ReadyEvent, delKeys *[]ColdIndexDeleteKey) (int, error) {
	type livePromo struct {
		ptr    PointerKey
		ci     *coldqueue.ColdItem
		handle ArenaHandle
		encLen uint32
	}
	type deadPromo struct {
		ptr PointerKey
		ci  *coldqueue.ColdItem
	}
	live := make([]livePromo, 0, len(batch))
	var deadItems []deadPromo
	t.trackerMu.Lock()
	for i := range batch {
		ci := &batch[i]
		ptr, ok := t.ptrReg.Lookup(ci.PointerHash)
		if !ok {
			continue
		}
		if t.tombstones.IsColdItemDead(ptr.Scope.L4, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci)) {
			deadItems = append(deadItems, deadPromo{ptr: ptr, ci: ci})
			continue
		}
		if t.tracker.HasItem(ci.ItemIDHash) {
			// Already promoted to Hot/L0/InProg (e.g. from an earlier storm-mode
			// retry after a partial AppendFIFO error); skip without double-decrementing.
			continue
		}
		if ent, _, ok := t.lookupLiveColdItem(ci.ItemIDHash); ok && !ent.IsWheel {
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
		byPtr := make(map[PointerKey][]livePromo)
		ptrOrder := make([]PointerKey, 0, 8)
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
		promoted := 0
		for _, ptr := range ptrOrder {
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
			hotAllocated := 0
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
					for j := 0; j < hotAllocated; j++ {
						_ = t.arena.Free(hotSlice[j].handle)
					}
					return promoted, err
				}
				hotSlice[i].handle = h
				hotSlice[i].encLen = encLen
				hotAllocated++
			}

			if len(hotSlice) > 0 {
				t.trackerMu.Lock()
				capErr := t.tracker.EnsureCapacity(len(hotSlice))
				t.trackerMu.Unlock()
				if capErr != nil {
					for j := 0; j < hotAllocated; j++ {
						_ = t.arena.Free(hotSlice[j].handle)
					}
					return promoted, capErr
				}
			}

			// Route excess storm items straight into ColdFIFO OFF QueueStripe.
			var prioItems, normItems []coldqueue.ColdItem
			var prioHints, normHints []coldqueue.ColdLocHint
			minColdAtMS := coldqueue.EmptyWatermarkMS
			maxNormAtMS := emptyColdTailMaxMS
			if len(coldSlice) > 0 {
				for i := range coldSlice {
					ci := *coldSlice[i].ci
					routePriority := (coldFloor != coldqueue.EmptyWatermarkMS && ci.AtMS < coldFloor) ||
						(coldTailMax != emptyColdTailMaxMS && ci.AtMS < coldTailMax) ||
						(normPoppedMax != emptyColdTailMaxMS && ci.AtMS < normPoppedMax)
					if routePriority {
						prioItems = append(prioItems, ci)
					} else {
						normItems = append(normItems, ci)
						if ci.AtMS > coldTailMax {
							coldTailMax = ci.AtMS
						}
						if ci.AtMS > maxNormAtMS {
							maxNormAtMS = ci.AtMS
						}
					}
					if ci.AtMS < minColdAtMS {
						minColdAtMS = ci.AtMS
					}
					if ci.AtMS < coldFloor {
						coldFloor = ci.AtMS
					}
				}
				ptrHash := ptr.PointerHash()
				if len(prioItems) > 0 {
					var err error
					prioHints, err = t.cold.AppendFIFO(t.vshard, ptrHash, coldqueue.LanePriority, parked, prioItems)
					if err != nil {
						for j := 0; j < hotAllocated; j++ {
							_ = t.arena.Free(hotSlice[j].handle)
						}
						return promoted, err
					}
				}
				if len(normItems) > 0 {
					var err error
					normHints, err = t.cold.AppendFIFO(t.vshard, ptrHash, coldqueue.LaneNormal, parked, normItems)
					if err != nil {
						// Commit any LanePriority items that already landed in
						// ColdFIFO into ColdIndex and wheel accounting so retry
						// skips them (zero duplicates, exact coldCount), and mark
						// pointer dirty for maintenance.
						if len(prioItems) > 0 {
							if t.coldIdx != nil {
								entries := make([]ColdIndexEntry, 0, len(prioItems))
								for i := range prioItems {
									ci := &prioItems[i]
									var hint coldqueue.ColdLocHint
									if i < len(prioHints) {
										hint = prioHints[i]
									}
									entries = append(entries, ColdIndexEntry{
										ItemIDHash:  ci.ItemIDHash,
										GroupID:     ci.GroupID,
										PointerHash: ptrHash,
										AtMS:        ci.AtMS,
										EnqueueLSN:  ci.EnqueueLSN,
										MutLSN:      coldItemMutLSN(ci),
										ColdLoc:     hint,
										IsWheel:     false,
										ItemID:      ci.ItemID,
									})
								}
								_ = t.coldIdx.PutBatch(t.currentSpillEpoch.Load(), entries)
							}
							minPrioAt := prioItems[0].AtMS
							for i := 1; i < len(prioItems); i++ {
								if prioItems[i].AtMS < minPrioAt {
									minPrioAt = prioItems[i].AtMS
								}
							}
							st.mu.Lock()
							if psCur := st.ptrs[ptr]; psCur != nil {
								moved := int64(len(prioItems))
								if psCur.coldWheelCount >= moved {
									psCur.coldWheelCount -= moved
								} else {
									psCur.coldWheelCount = 0
								}
								if psCur.coldWheelCount == 0 {
									psCur.coldWheelMinAtMS = coldqueue.EmptyWatermarkMS
								}
								if minPrioAt < psCur.hw.coldFloorMS {
									psCur.hw.coldFloorMS = minPrioAt
								}
								t.updatePointerReadinessLocked(psCur, events)
							}
							st.markColdDirtyLocked(ptrHash)
							st.mu.Unlock()
						}
						for j := 0; j < hotAllocated; j++ {
							_ = t.arena.Free(hotSlice[j].handle)
						}
						return promoted, err
					}
				}
				if t.coldIdx != nil {
					entries := make([]ColdIndexEntry, 0, len(prioItems)+len(normItems))
					appendIdxEntries := func(cis []coldqueue.ColdItem, hints []coldqueue.ColdLocHint) {
						for i := range cis {
							ci := &cis[i]
							var hint coldqueue.ColdLocHint
							if i < len(hints) {
								hint = hints[i]
							}
							entries = append(entries, ColdIndexEntry{
								ItemIDHash:  ci.ItemIDHash,
								GroupID:     ci.GroupID,
								PointerHash: ptrHash,
								AtMS:        ci.AtMS,
								EnqueueLSN:  ci.EnqueueLSN,
								MutLSN:      coldItemMutLSN(ci),
								ColdLoc:     hint,
								IsWheel:     false,
								ItemID:      ci.ItemID,
							})
						}
					}
					appendIdxEntries(prioItems, prioHints)
					appendIdxEntries(normItems, normHints)
					if len(entries) > 0 {
						_ = t.coldIdx.PutBatch(t.currentSpillEpoch.Load(), entries)
					}
				}
			}

			st.mu.Lock()
			ps = t.getOrCreatePointerLocked(st, ptr)

			// Commit hotSlice items into HeadWindow.
			for i := range hotSlice {
				p := &hotSlice[i]
				ci := p.ci
				mutLSN := coldItemMutLSN(ci)
				t.trackerMu.Lock()
				if t.tracker.HasItem(ci.ItemIDHash) ||
					t.tombstones.IsColdItemDead(ptr.Scope.L4, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN) {
					t.trackerMu.Unlock()
					_ = t.arena.Free(p.handle)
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
					ArenaHandle:         p.handle,
					EncodedLen:          p.encLen,
				}) {
					t.trackerMu.Unlock()
					_ = t.arena.Free(p.handle)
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

			// Update wheel count and FIFO watermarks for coldSlice items
			// streamed directly into ColdFIFO (coldCount & backlogSize stay
			// unchanged because they moved Cold Wheel -> Cold FIFO).
			if len(coldSlice) > 0 {
				moved := int64(len(coldSlice))
				if ps.coldWheelCount >= moved {
					ps.coldWheelCount -= moved
				} else {
					ps.coldWheelCount = 0
				}
				if ps.coldWheelCount == 0 {
					ps.coldWheelMinAtMS = coldqueue.EmptyWatermarkMS
				}
				if minColdAtMS < ps.hw.coldFloorMS {
					ps.hw.coldFloorMS = minColdAtMS
				}
				if maxNormAtMS > ps.hw.coldTailMaxAtMS {
					ps.hw.coldTailMaxAtMS = maxNormAtMS
				}
				promoted += len(coldSlice)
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
				err = ErrArenaFull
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

// makePointerCopyCheck returns the leaf-locked tombstone/superseded check used
// by PopFIFO and TrimDeadHead for ptr's cold FIFO.
func (t *Table) makePointerCopyCheck(ptr PointerKey) coldqueue.ItemTombstoneCheck {
	ptrHash := ptr.PointerHash()
	scope := ptr.Scope.L4
	return func(ci *coldqueue.ColdItem) bool {
		return t.tombstones.IsColdItemDead(scope, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci))
	}
}
