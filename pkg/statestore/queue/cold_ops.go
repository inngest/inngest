package queue

import (
	"context"
	"errors"
	"sort"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
)

type coldFlushLocKey struct {
	itemIDHash ItemKey
	enqueueLSN uint64
	mutLSN     uint64
	isFIFO     bool
}

// applyColdLocUpdates updates tracker ColdLocHints when ColdQueueStore flushes
// RAM staging slabs to 0x11 shared blocks or relocates items across physical
// blocks (wheel cascade/reinsert or defrag compaction). Invoked strictly
// outside QueueCold (s.mu).
func (t *Table) applyColdLocUpdates(updates []coldqueue.ColdLocUpdate) {
	if len(updates) == 0 || t.closed.Load() {
		return
	}
	t.trackerMu.Lock()
	defer t.trackerMu.Unlock()
	if t.closed.Load() {
		return
	}
	for _, u := range updates {
		if u.VShard != t.vshard {
			continue
		}
		isFIFO := u.OwnerKind == coldqueue.SlotOwnerFIFO
		if t.ckptFlushLocs != nil && u.OldBlockID == 0 && u.Hint.Valid {
			t.ckptFlushLocs[coldFlushLocKey{
				itemIDHash: u.ItemIDHash,
				enqueueLSN: u.EnqueueLSN,
				mutLSN:     u.MutLSN,
				isFIFO:     isFIFO,
			}] = u.Hint
		}
		if _, inTransit := t.inTransitCold[u.ItemIDHash]; inTransit {
			continue
		}
		t.tracker.UpdateItem(u.ItemIDHash, func(r *JobRef) {
			if r.StateFlags&jobFlagInCold == 0 || r.StateFlags&jobFlagCanceled != 0 {
				return
			}
			if r.EnqueueLSN != u.EnqueueLSN || r.mutLSN() != u.MutLSN {
				return
			}
			if (r.StateFlags&jobFlagInColdFIFO != 0) != isFIFO {
				return
			}
			if u.OldBlockID != 0 {
				// Relocation from a physical block (wheel cascade or defrag).
				if r.StateFlags&jobFlagHasColdLoc != 0 {
					if r.ColdBlockID != u.OldBlockID || r.ColdBlockEpoch != u.OldBlockEpoch {
						return
					}
				} else if !u.Hint.Valid {
					return
				}
			} else {
				// Flush from RAM staging slab or deferred L0 reinsert: only
				// backfill when the tracker has no block hint yet so a delayed
				// flush notification never overwrites a newer relocation.
				if !u.Hint.Valid || r.StateFlags&jobFlagHasColdLoc != 0 {
					return
				}
			}
			if u.Hint.Valid {
				r.StateFlags |= jobFlagHasColdLoc
				r.ColdBlockID = u.Hint.BlockID
				r.ColdBlockEpoch = u.Hint.BlockEpoch
				r.ColdSlot = u.Hint.SlotOrPage
				r.ColdBlkType = u.Hint.BlockType
			} else {
				r.StateFlags &^= jobFlagHasColdLoc
				r.ColdBlockID = 0
				r.ColdBlockEpoch = 0
				r.ColdSlot = 0
				r.ColdBlkType = 0
			}
		})
	}
}

// ============================================================================
// Deferred Cold Block Drops / Live-Item Decrements (QueueColdGate)
// ============================================================================

// enqueuePendingColdOpLocked records a ColdQueueStore block drop or live-item
// decrement produced under cmu so it executes strictly under coldGateMu and
// only after op.lsn <= persistedCommitLSN. Caller locks cmu.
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
	if t.cold == nil {
		return
	}
	if !t.hasPendingColdOps.Load() {
		if len(t.poppedByRefillDedup) > 0 {
			// Acquire cmu briefly so any concurrent apply*Locked that raced with
			// refillPointerFromCold has finished enqueuing into pendingColdOps.
			t.cmu.Lock()
			empty := len(t.pendingColdOps) == 0
			t.cmu.Unlock()
			if empty {
				clear(t.poppedByRefillDedup)
				return
			}
		} else {
			return
		}
	}
	for {
		t.cmu.Lock()
		if len(t.pendingColdOps) == 0 {
			t.hasPendingColdOps.Store(false)
			t.cmu.Unlock()
			if len(t.poppedByRefillDedup) > 0 {
				clear(t.poppedByRefillDedup)
			}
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
			case coldOpDecLive:
				if !op.itemIDHash.IsZero() && len(t.poppedByRefillDedup) > 0 {
					dk := poppedDedupKey{
						itemIDHash: op.itemIDHash,
						enqueueLSN: op.enqueueLSN,
						mutLSN:     op.mutLSN,
					}
					if cnt := t.poppedByRefillDedup[dk]; cnt > 0 {
						if cnt == 1 {
							delete(t.poppedByRefillDedup, dk)
						} else {
							t.poppedByRefillDedup[dk] = cnt - 1
						}
						continue
					}
				}
				t.cold.DecrementBlockLiveItems(op.blockID, op.blockEpoch, op.count)
			case coldOpDropPtr:
				_, _ = t.cold.DropPointerFIFO(t.vshard, op.ptrHash, op.lsn)
			case coldOpDropGroupTS:
				_, _, _ = t.cold.DropBlocksInGroupTSRange(t.vshard, op.ptrHash, op.startMS, op.endMS)
			}
		}

		// When all queued pendingColdOps have been drained after acquiring cmu,
		// no earlier racing apply*Locked can still emit a matching coldOpDecLive.
		if writeIdx == 0 && len(t.poppedByRefillDedup) > 0 {
			clear(t.poppedByRefillDedup)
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
		t.coldGateMu.Lock()
		t.drainPendingColdOpsUnderGateLocked()
		t.cmu.Lock()
		tombCheck := t.makeWheelCopyCheck()
		_, _, err := t.cold.AdvanceWheel(ctx, t.vshard, nowMS, coldqueue.CascadeBudget{
			MaxItems:          4096,
			MaxBytes:          16 << 20,
			PromoteDeadlineMS: horizonMS,
		}, tombCheck, func(batch []coldqueue.ColdItem, stormMode bool) error {
			n, bErr := t.insertPromotedColdBatchLocked(batch, stormMode, &coldEvents)
			promoted += n
			return bErr
		})
		t.cmu.Unlock()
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
		ref.ColdBlockID = 0
		ref.ColdBlockEpoch = 0
		ref.ColdSlot = 0
		ref.ColdBlkType = 0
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
func (t *Table) insertPromotedColdBatchLocked(batch []coldqueue.ColdItem, stormMode bool, events *[]ReadyEvent) (int, error) {
	type livePromo struct {
		ptr    PointerKey
		ci     *coldqueue.ColdItem
		handle ArenaHandle
		encLen uint32
	}
	live := make([]livePromo, 0, len(batch))
	t.trackerMu.Lock()
	for i := range batch {
		ci := &batch[i]
		ptr, ok := t.tracker.LookupPointer(ci.PointerHash)
		if !ok {
			continue
		}
		ref, _, stillTracked := t.tracker.GetByItem(ci.ItemIDHash)
		if !stillTracked || ref.StateFlags&jobFlagInCold == 0 ||
			ref.StateFlags&jobFlagInColdFIFO != 0 ||
			(ref.StateFlags&jobFlagHasColdLoc != 0 && ref.ColdBlkType == coldqueue.BlockTypeFIFODedicated) ||
			ref.EnqueueLSN != ci.EnqueueLSN {
			continue
		}
		if coldItemMutLSN(ci) < ref.mutLSN() {
			// Discard stale cold copy from before a later Requeue/Unclaim.
			continue
		}
		live = append(live, livePromo{ptr: ptr, ci: ci})
	}
	t.trackerMu.Unlock()

	if len(live) == 0 {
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
						// Roll back LanePriority live-item counts if LanePriority
						// already succeeded so BlockTable.LiveItems never leaks.
						if len(prioHints) > 0 {
							st.mu.Lock()
							st.markColdDirtyLocked(ptrHash)
							st.mu.Unlock()
						}
						for _, h := range prioHints {
							if h.Valid {
								t.cold.DecrementBlockLiveItems(h.BlockID, h.BlockEpoch, 1)
							}
						}
						for j := 0; j < hotAllocated; j++ {
							_ = t.arena.Free(hotSlice[j].handle)
						}
						return promoted, err
					}
				}
			}

			st.mu.Lock()
			ps = t.getOrCreatePointerLocked(st, ptr)

			// Commit hotSlice items into HeadWindow.
			for i := range hotSlice {
				p := &hotSlice[i]
				ci := p.ci
				t.trackerMu.Lock()
				ref, _, stillTracked := t.tracker.GetByItem(ci.ItemIDHash)
				stillLiveCold := stillTracked && ref.StateFlags&jobFlagInCold != 0 &&
					ref.StateFlags&jobFlagInColdFIFO == 0 &&
					(ref.StateFlags&jobFlagHasColdLoc == 0 || ref.ColdBlkType != coldqueue.BlockTypeFIFODedicated) &&
					ref.EnqueueLSN == ci.EnqueueLSN && coldItemMutLSN(ci) >= ref.mutLSN()
				if stillLiveCold {
					mutLSN := coldItemMutLSN(ci)
					t.tracker.UpdateItem(ci.ItemIDHash, func(r *JobRef) {
						r.StateFlags = jobFlagInHot
						if mutLSN > r.LastMutLSN {
							r.LastMutLSN = mutLSN
						}
						r.ColdBlockID = 0
						r.ColdBlockEpoch = 0
						r.ColdSlot = 0
						r.ColdBlkType = 0
					})
				}
				t.trackerMu.Unlock()
				if !stillLiveCold {
					_ = t.arena.Free(p.handle)
					continue
				}
				if ps.coldCount > 0 {
					ps.coldCount--
					if ps.coldWheelCount > 0 {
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
				if !ps.hw.Insert(hotEntry{
					AtMS:                ci.AtMS,
					ItemIDHash:          ci.ItemIDHash,
					GroupID:             ci.GroupID,
					EnqueueLSN:          ci.EnqueueLSN,
					LastMutLSN:          coldItemMutLSN(ci),
					Flags:               ci.Flags,
					Attempt:             ci.Attempt,
					ScavengeCount:       ci.ScavengeCount,
					ProvisionalExpiries: ci.ProvisionalExpiries,
					ArenaHandle:         p.handle,
					EncodedLen:          p.encLen,
				}) {
					_ = t.arena.Free(p.handle)
					t.backlogSize.Add(-1)
					continue
				}
				t.hotItemCount.Add(1)
				promoted++
			}

			// Update ColdLocHint and pointer watermarks for coldSlice items
			// streamed directly into ColdFIFO (coldCount & backlogSize stay
			// unchanged because they remain cold items).
			if len(coldSlice) > 0 {
				var movedFromWheel int64
				updateColdHints := func(cis []coldqueue.ColdItem, hints []coldqueue.ColdLocHint) {
					for i := range cis {
						ci := &cis[i]
						var hint coldqueue.ColdLocHint
						if i < len(hints) {
							hint = hints[i]
						}
						mutLSN := coldItemMutLSN(ci)
						t.tracker.UpdateItem(ci.ItemIDHash, func(r *JobRef) {
							if r.StateFlags&jobFlagInCold == 0 || r.StateFlags&jobFlagInColdFIFO != 0 {
								st.markColdDirtyLocked(ptr.PointerHash())
								return
							}
							movedFromWheel++
							if mutLSN > r.LastMutLSN {
								r.LastMutLSN = mutLSN
							}
							if hint.Valid {
								r.StateFlags = jobFlagInCold | jobFlagInColdFIFO | jobFlagHasColdLoc
								r.ColdBlockID = hint.BlockID
								r.ColdBlockEpoch = hint.BlockEpoch
								r.ColdSlot = hint.SlotOrPage
								r.ColdBlkType = hint.BlockType
							} else {
								r.StateFlags = jobFlagInCold | jobFlagInColdFIFO
								r.ColdBlockID = 0
								r.ColdBlockEpoch = 0
								r.ColdSlot = 0
								r.ColdBlkType = 0
							}
						})
					}
				}
				t.trackerMu.Lock()
				updateColdHints(prioItems, prioHints)
				updateColdHints(normItems, normHints)
				t.trackerMu.Unlock()

				if movedFromWheel > 0 {
					if ps.coldWheelCount >= movedFromWheel {
						ps.coldWheelCount -= movedFromWheel
					} else {
						ps.coldWheelCount = 0
					}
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
			st.mu.Unlock()
		}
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

	promoted := 0
	for i := range live {
		p := &live[i]
		ci := p.ci
		st := t.stripeOf(p.ptr)
		st.mu.Lock()
		ps := t.getOrCreatePointerLocked(st, p.ptr)

		t.trackerMu.Lock()
		ref, _, stillTracked := t.tracker.GetByItem(ci.ItemIDHash)
		stillLiveCold := stillTracked && ref.StateFlags&jobFlagInCold != 0 &&
			ref.StateFlags&jobFlagInColdFIFO == 0 &&
			(ref.StateFlags&jobFlagHasColdLoc == 0 || ref.ColdBlkType != coldqueue.BlockTypeFIFODedicated) &&
			ref.EnqueueLSN == ci.EnqueueLSN && coldItemMutLSN(ci) >= ref.mutLSN()
		if stillLiveCold {
			mutLSN := coldItemMutLSN(ci)
			t.tracker.UpdateItem(ci.ItemIDHash, func(r *JobRef) {
				r.StateFlags = jobFlagInHot
				if mutLSN > r.LastMutLSN {
					r.LastMutLSN = mutLSN
				}
				r.ColdBlockID = 0
				r.ColdBlockEpoch = 0
				r.ColdSlot = 0
				r.ColdBlkType = 0
			})
		}
		t.trackerMu.Unlock()
		if !stillLiveCold {
			_ = t.arena.Free(p.handle)
			st.mu.Unlock()
			continue
		}

		if ps.coldCount > 0 {
			ps.coldCount--
			if ps.coldWheelCount > 0 {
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

		inserted := ps.hw.Insert(hotEntry{
			AtMS:                ci.AtMS,
			ItemIDHash:          ci.ItemIDHash,
			GroupID:             ci.GroupID,
			EnqueueLSN:          ci.EnqueueLSN,
			LastMutLSN:          coldItemMutLSN(ci),
			Flags:               ci.Flags,
			Attempt:             ci.Attempt,
			ScavengeCount:       ci.ScavengeCount,
			ProvisionalExpiries: ci.ProvisionalExpiries,
			ArenaHandle:         p.handle,
			EncodedLen:          p.encLen,
		})
		if !inserted {
			_ = t.arena.Free(p.handle)
			t.backlogSize.Add(-1)
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
			continue
		}
		t.hotItemCount.Add(1)
		t.updatePointerReadinessLocked(ps, events)
		st.mu.Unlock()
		promoted++
	}
	return promoted, nil
}

// makeColdTombstoneCheck returns an O(1), zero-allocation TombstoneCheck backed
// by GroupJobTracker's leaf-locked coldLive index (zero full-shard scan and
// zero QueueCold -> QueueTracker lockrank inversions).
func (t *Table) makeColdTombstoneCheck() coldqueue.TombstoneCheck {
	return func(_ [16]byte, itemIDHash ItemKey, enqueueLSN uint64) bool {
		return !t.tracker.IsLiveColdItem(false, 0, itemIDHash, enqueueLSN)
	}
}

// makeWheelCopyCheck returns the check that AdvanceWheel uses.  It skips a
// copy that is canceled, that belongs to another pointer, or whose LastMutLSN
// is older than the tracker ref's mutLSN.  The mutate that made the copy stale
// decrements its block when the tracker ref has the block location, and a
// second decrement frees the block while another item in it is unread.
func (t *Table) makeWheelCopyCheck() coldqueue.ItemTombstoneCheck {
	return func(ci *coldqueue.ColdItem) bool {
		return !t.tracker.IsLiveColdItemMut(true, ci.PointerHash, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci))
	}
}

// makePointerCopyCheck returns the check that PopFIFO uses for ptr's cold FIFO.
// It skips stale copies for the same reason as makeWheelCopyCheck.
func (t *Table) makePointerCopyCheck(ptr PointerKey) coldqueue.ItemTombstoneCheck {
	ptrHash := ptr.PointerHash()
	return func(ci *coldqueue.ColdItem) bool {
		return !t.tracker.IsLiveColdItemMut(true, ptrHash, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci))
	}
}
