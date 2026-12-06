package queue

import (
	"context"
	"sort"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
)

func (t *Table) spillForArenaHeadroom() {
	persistedLSN := t.persistedCommitLSN.Load()
	if t.cold == nil || persistedLSN == 0 {
		return
	}
	kHot := t.minKHot
	if kHot < 1 {
		kHot = 1
	}
	var activePtrs []PointerKey
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if ps.hw.Len() > kHot {
				activePtrs = append(activePtrs, ptr)
			}
		}
		st.mu.Unlock()
	}
	for _, ptr := range activePtrs {
		t.spillPointerUpTo(ptr, kHot, persistedLSN)
	}
	_ = t.spillFutureUpTo(persistedLSN)
}

// maybeSpillPointer spills excess HeadWindow items (with EnqueueLSN <=
// persistedCommitLSN) into ColdQueueStore, enforcing both adaptive K_hot and
// the Priority Flood Guard (evicting tail > 2*K_hot to LanePriority when ahead
// of coldFloorMS, else LaneNormal). Cold I/O executes strictly OFF QueueStripe!
func (t *Table) maybeSpillPointer(ptr PointerKey) {
	if t.cold == nil {
		return
	}
	persistedLSN := t.persistedCommitLSN.Load()
	if persistedLSN == 0 {
		return
	}
	kHot := t.AdaptiveKHot()
	// Fast path: skip coldGateMu/cmu entirely when HeadWindow is within K_hot.
	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	needSpill := ps != nil && ps.hw.Len() > kHot
	st.mu.Unlock()
	if !needSpill {
		return
	}
	// Opportunistic spill must never block foreground Enqueue/CommitLease on a
	// background checkpoint WriteCheckpoint fsync.
	if !t.coldGateMu.TryLock() {
		return
	}
	defer t.coldGateMu.Unlock()
	t.drainPendingColdOpsUnderGateLocked()
	t.spillPointerUpToLocked(ptr, kHot, persistedLSN)
}

func (t *Table) spillPointerUpTo(ptr PointerKey, kHot int, persistedLSN uint64) {
	if t.cold == nil || persistedLSN == 0 {
		return
	}
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	t.drainPendingColdOpsUpToUnderGateLocked(persistedLSN)
	t.spillPointerUpToLocked(ptr, kHot, persistedLSN)
}

func (t *Table) spillPointerUpToLocked(ptr PointerKey, kHot int, persistedLSN uint64) {
	if t.cold == nil || persistedLSN == 0 {
		return
	}
	// Caller locks coldGateMu (QueueColdGate), which serializes with
	// SpillAndCheckpoint, RestoreFromCheckpoint, refillPointerFromCold, and
	// drainPendingColdOps. Run strictly OFF QueueCommit (t.cmu) and QueueStripe
	// during ColdQueueStore.AppendFIFO so foreground WAL commits never block on
	// cold disk I/O!

	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	if ps == nil {
		st.mu.Unlock()
		return
	}
	hwLen := ps.hw.Len()
	// Priority Flood Guard & strict NormalColdFIFO ordering: when cold already
	// has items (coldCount > 0), keep earlier items (AtMS < coldFloorMS or
	// AtMS < coldTailMaxAtMS) in HeadWindow up to 2*kHot before overflowing
	// them to LanePriority, so NormalColdFIFO remains strictly non-decreasing.
	limit := kHot
	if ps.coldCount > 0 && hwLen > kHot && hwLen <= 2*kHot {
		if maxEnt, ok := ps.hw.PeekMax(); ok &&
			(maxEnt.AtMS < ps.hw.coldFloorMS || (ps.hw.coldTailMaxAtMS != emptyColdTailMaxMS && maxEnt.AtMS < ps.hw.coldTailMaxAtMS)) {
			limit = 2 * kHot
		}
	}
	if hwLen <= limit {
		st.mu.Unlock()
		return
	}
	excess := hwLen - limit
	evicted := ps.hw.PopEvictableTail(excess, persistedLSN, nil)
	if len(evicted) == 0 {
		st.mu.Unlock()
		return
	}
	coldFloor := ps.hw.coldFloorMS
	hadCold := ps.coldCount > 0
	parked := ps.parked

	// PopEvictableTail returns entries in descending (AtMS, ItemIDHash) order;
	// reverse in place into ascending order so NormalColdFIFO receives strictly
	// non-decreasing AtMS without falsely routing monotonic batches to LanePriority.
	for i, j := 0, len(evicted)-1; i < j; i, j = i+1, j-1 {
		evicted[i], evicted[j] = evicted[j], evicted[i]
	}

	var prioItems, normItems []coldqueue.ColdItem
	var prioHandles, normHandles []ArenaHandle
	for _, e := range evicted {
		idB, ckB, plB, err := t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
		if err != nil {
			// Put back on error.
			ps.hw.Insert(e)
			continue
		}
		ci := coldqueue.ColdItem{
			ItemIDHash:          e.ItemIDHash,
			GroupID:             e.GroupID,
			PointerHash:         ptr.PointerHash(),
			AtMS:                e.AtMS,
			EnqueueLSN:          e.EnqueueLSN,
			LastMutLSN:          e.mutLSN(),
			Flags:               e.Flags,
			Attempt:             e.Attempt,
			ScavengeCount:       e.ScavengeCount,
			ProvisionalExpiries: e.ProvisionalExpiries,
			ItemID:              idB,
			ConstraintKeys:      ckB,
			Payload:             plB,
		}
		// Route to LanePriority whenever appending to NormalColdFIFO would
		// violate non-decreasing AtMS order (e.AtMS < coldFloor, < coldTailMaxAtMS,
		// or < normPoppedMaxAtMS).
		routePriority := (coldFloor != coldqueue.EmptyWatermarkMS && e.AtMS < coldFloor) ||
			(hadCold && ps.hw.coldTailMaxAtMS != emptyColdTailMaxMS && e.AtMS < ps.hw.coldTailMaxAtMS) ||
			(hadCold && ps.normPoppedMaxAtMS != emptyColdTailMaxMS && e.AtMS < ps.normPoppedMaxAtMS)
		if routePriority {
			prioItems = append(prioItems, ci)
			prioHandles = append(prioHandles, e.ArenaHandle)
		} else {
			normItems = append(normItems, ci)
			normHandles = append(normHandles, e.ArenaHandle)
			if e.AtMS > ps.hw.coldTailMaxAtMS {
				ps.hw.coldTailMaxAtMS = e.AtMS
			}
		}
		t.hotItemCount.Add(-1)
		ps.coldCount++
		hadCold = true
		t.coldItemCount.Add(1)
		if e.AtMS < ps.hw.coldFloorMS {
			ps.hw.coldFloorMS = e.AtMS
		}
	}
	// Mark spilled items as jobFlagInCold|jobFlagInColdFIFO under QueueStripe -> QueueTracker
	// before releasing QueueStripe so GroupJobTracker stays coherent with ps.coldCount.
	if len(prioItems) > 0 || len(normItems) > 0 {
		t.trackerMu.Lock()
		for i := range prioItems {
			t.tracker.UpdateItem(prioItems[i].ItemIDHash, func(ref *JobRef) {
				ref.StateFlags = jobFlagInCold | jobFlagInColdFIFO
				ref.ColdBlockID = 0
				ref.ColdBlockEpoch = 0
				ref.ColdSlot = 0
				ref.ColdBlkType = 0
			})
		}
		for i := range normItems {
			t.tracker.UpdateItem(normItems[i].ItemIDHash, func(ref *JobRef) {
				ref.StateFlags = jobFlagInCold | jobFlagInColdFIFO
				ref.ColdBlockID = 0
				ref.ColdBlockEpoch = 0
				ref.ColdSlot = 0
				ref.ColdBlkType = 0
			})
		}
		t.trackerMu.Unlock()
	}
	st.mu.Unlock()

	// Perform ColdQueueStore.AppendFIFO strictly OFF QueueStripe!
	ptrHash := ptr.PointerHash()
	appendLane := func(lane coldqueue.LaneID, items []coldqueue.ColdItem, handles []ArenaHandle) {
		if len(items) == 0 {
			return
		}
		hints, err := t.cold.AppendFIFO(t.vshard, ptrHash, lane, parked, items)
		if err != nil {
			// Re-insert ONLY still-live, non-tombstoned items into HeadWindow on
			// cold error (never resurrecting a canceled or pruned pointer/item).
			var events []ReadyEvent
			st.mu.Lock()
			var ps2 *pointerState
			t.trackerMu.Lock()
			for i, ci := range items {
				ref, _, tracked := t.tracker.GetByItem(ci.ItemIDHash)
				canceled := !tracked || ref.StateFlags&jobFlagInCold == 0 ||
					ref.EnqueueLSN != ci.EnqueueLSN || coldItemMutLSN(&ci) < ref.mutLSN() ||
					(t.tombstones.HasAny() && t.tombstones.IsColdItemCanceled(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN))
				if canceled {
					_ = t.arena.Free(handles[i])
					continue
				}
				if ps2 == nil {
					ps2 = t.getOrCreatePointerLocked(st, ptr)
				}
				ps2.hw.Insert(hotEntry{
					AtMS:                ci.AtMS,
					ItemIDHash:          ci.ItemIDHash,
					GroupID:             ci.GroupID,
					EnqueueLSN:          ci.EnqueueLSN,
					LastMutLSN:          coldItemMutLSN(&ci),
					Flags:               ci.Flags,
					Attempt:             ci.Attempt,
					ScavengeCount:       ci.ScavengeCount,
					ProvisionalExpiries: ci.ProvisionalExpiries,
					ArenaHandle:         handles[i],
					EncodedLen:          uint32(packedItemHeaderLen + len(ci.ItemID) + len(ci.ConstraintKeys) + len(ci.Payload)),
				})
				if ps2.coldCount > 0 {
					ps2.coldCount--
					if ps2.coldCount == 0 {
						ps2.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
						ps2.hw.coldTailMaxAtMS = emptyColdTailMaxMS
						ps2.normPoppedMaxAtMS = emptyColdTailMaxMS
					}
				}
				t.coldItemCount.Add(-1)
				t.hotItemCount.Add(1)
				t.tracker.UpdateItem(ci.ItemIDHash, func(ref *JobRef) {
					ref.StateFlags = jobFlagInHot
					ref.ColdBlockID = 0
					ref.ColdBlockEpoch = 0
					ref.ColdSlot = 0
					ref.ColdBlkType = 0
				})
			}
			t.trackerMu.Unlock()
			if ps2 != nil {
				t.updatePointerReadinessLocked(ps2, &events)
			}
			st.mu.Unlock()
			t.emitEvents(events)
			return
		}
		// Free off-heap ArenaHandles and update GroupJobTracker with ColdLocHint
		// (including BlockEpoch so recycled blocks are never decremented).
		// If a concurrent Cancel*/MutateItemByID/Claim removed or mutated an item
		// while AppendFIFO ran off-cmu, jobFlagHasColdLoc was 0 so apply did not
		// queue coldOpDecLive — decrement BlockTable[BlockID].liveItems directly
		// under coldGateMu so blocks are never leaked and never double-decremented.
		var staleDecs []coldBlockDec
		t.trackerMu.Lock()
		hadStale := false
		for i, ci := range items {
			var hint coldqueue.ColdLocHint
			if i < len(hints) {
				hint = hints[i]
			}
			updated := false
			t.tracker.UpdateItem(ci.ItemIDHash, func(ref *JobRef) {
				if ref.StateFlags&jobFlagInCold == 0 || ref.EnqueueLSN != ci.EnqueueLSN || coldItemMutLSN(&ci) < ref.mutLSN() {
					return
				}
				updated = true
				if hint.Valid {
					ref.StateFlags |= jobFlagHasColdLoc
					ref.ColdBlockID = hint.BlockID
					ref.ColdBlockEpoch = hint.BlockEpoch
					ref.ColdSlot = hint.SlotOrPage
					ref.ColdBlkType = hint.BlockType
				}
			})
			if !updated {
				hadStale = true
				if hint.Valid {
					staleDecs = append(staleDecs, coldBlockDec{id: hint.BlockID, epoch: hint.BlockEpoch})
				}
			}
		}
		t.trackerMu.Unlock()
		if hadStale {
			st.mu.Lock()
			st.markColdDirtyLocked(ptrHash)
			st.mu.Unlock()
		}
		for _, dec := range staleDecs {
			t.cold.DecrementBlockLiveItems(dec.id, dec.epoch, 1)
		}
		for _, h := range handles {
			_ = t.arena.Free(h)
		}
	}

	appendLane(coldqueue.LanePriority, prioItems, prioHandles)
	appendLane(coldqueue.LaneNormal, normItems, normHandles)
}

// refillPointerFromCold pops from ColdQueueStore (merge-popping min(Lane0, Lane1))
// strictly OFF QueueStripe and QueueOrder locks, tracking detached items in
// inTransitCold across queue.pop.after_detach so concurrent Cancel and
// SpillAndCheckpoint never lose items or double-decrement BacklogSize.
//
// If a popped batch is 100% canceled/skipped by tombstones, refill loops
// (bounded) until valid items are loaded or ColdEmpty == true. If the arena
// fills during refill, uninserted items are cleanly preserved (re-appended to
// LanePriority or retained in inTransitCold) with zero item loss.
func (t *Table) refillPointerFromCold(ctx context.Context, ptr PointerKey, kHot, minNeed int) error {
	if t.cold == nil {
		return nil
	}
	ptrHash := ptr.PointerHash()

	// Determine how many items to refill.
	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	if ps == nil || ps.coldCount <= 0 {
		st.mu.Unlock()
		return nil
	}
	need := kHot - ps.hw.Len()
	if need < minNeed {
		need = minNeed
	}
	if need <= 0 {
		need = 1
	}
	parked := ps.parked
	st.mu.Unlock()

	insertedTotal := 0

	// Helper that inserts items registered in inTransitCold into HeadWindow.
	// Watermarks (coldFloorMS, normPoppedMaxAtMS, coldTailMaxAtMS) are updated
	// strictly under coldGateMu + cmu right after PopFIFO so an unlocked yield
	// at queue.pop.after_detach can NEVER overwrite newer watermarks with stale
	// pre-yield values.
	// Returns (insertedCount, arenaFull, coldEarlierThanTarget, uninserted).
	insertBatch := func(batch []coldqueue.ColdItem, checkColdEarlier bool) (int, bool, bool, []coldqueue.ColdItem) {
		var events []ReadyEvent
		inserted := 0
		var uninserted []coldqueue.ColdItem
		arenaFull := false
		coldEarlier := false

		st.mu.Lock()
		ps = st.ptrs[ptr]
		if ps == nil {
			st.mu.Unlock()
			return 0, false, false, nil
		}
		for i := range batch {
			ci := &batch[i]
			t.trackerMu.Lock()
			_, inTransit := t.inTransitCold[ci.ItemIDHash]
			ref, _, stillTracked := t.tracker.GetByItem(ci.ItemIDHash)
			stillLiveCold := inTransit && stillTracked && ref.StateFlags&jobFlagInCold != 0 &&
				ref.EnqueueLSN == ci.EnqueueLSN && coldItemMutLSN(ci) >= ref.mutLSN()
			if !stillLiveCold {
				delete(t.inTransitCold, ci.ItemIDHash)
				t.trackerMu.Unlock()
				continue
			}
			t.trackerMu.Unlock()

			h, encLen, err := t.arena.AllocPackedItemRespectingReserved(ci.ItemID, ci.ConstraintKeys, ci.Payload)
			if err != nil {
				// Arena exhausted (or remaining capacity reserved for staged writes):
				// stop cleanly and preserve remaining uninserted items.
				arenaFull = true
				for j := i; j < len(batch); j++ {
					uninserted = append(uninserted, batch[j])
				}
				break
			}
			// Re-verify under BOTH st.mu and trackerMu AFTER allocation so a
			// concurrent MutateItemByID(Delete/Reschedule) or Cancel* that ran
			// while AllocPackedItemRespectingReserved was in progress can NEVER
			// resurrect a deleted item, double-decrement coldCount, or overwrite
			// a newer mutation!
			mutLSN := coldItemMutLSN(ci)
			t.trackerMu.Lock()
			_, stillInTransit := t.inTransitCold[ci.ItemIDHash]
			curRef, _, stillTracked2 := t.tracker.GetByItem(ci.ItemIDHash)
			stillLiveCold2 := stillInTransit && stillTracked2 && curRef.StateFlags&jobFlagInCold != 0 &&
				curRef.EnqueueLSN == ci.EnqueueLSN && mutLSN >= curRef.mutLSN()
			if !stillLiveCold2 {
				delete(t.inTransitCold, ci.ItemIDHash)
				t.trackerMu.Unlock()
				_ = t.arena.Free(h)
				continue
			}
			if ps.hw.Insert(hotEntry{
				AtMS:                ci.AtMS,
				ItemIDHash:          ci.ItemIDHash,
				GroupID:             ci.GroupID,
				EnqueueLSN:          ci.EnqueueLSN,
				LastMutLSN:          mutLSN,
				Flags:               ci.Flags,
				Attempt:             ci.Attempt,
				ScavengeCount:       ci.ScavengeCount,
				ProvisionalExpiries: ci.ProvisionalExpiries,
				ArenaHandle:         h,
				EncodedLen:          encLen,
			}) {
				if ps.coldCount > 0 {
					ps.coldCount--
					if isColdWheelRef(curRef) && ps.coldWheelCount > 0 {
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
				t.hotItemCount.Add(1)
				delete(t.inTransitCold, ci.ItemIDHash)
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
				t.trackerMu.Unlock()
				inserted++
			} else {
				delete(t.inTransitCold, ci.ItemIDHash)
				t.trackerMu.Unlock()
				_ = t.arena.Free(h)
			}
		}
		if checkColdEarlier && !arenaFull && ps.hw.coldFloorMS != coldqueue.EmptyWatermarkMS && ps.coldCount > 0 && ps.hw.Len() > 0 {
			targetK := minNeed
			if targetK <= 0 {
				targetK = 1
			}
			seen := 0
			var kthAtMS int64
			ps.hw.ForEach(func(e hotEntry) bool {
				seen++
				kthAtMS = e.AtMS
				return seen < targetK
			})
			if seen > 0 && ps.hw.coldFloorMS <= kthAtMS {
				coldEarlier = true
			}
		}
		t.updatePointerReadinessLocked(ps, &events)
		st.mu.Unlock()
		t.emitEvents(events)
		return inserted, arenaFull, coldEarlier, uninserted
	}

	coldEarlierThanTarget := false

	// Step 0: drain any previously uninserted inTransitCold items for ptr first.
	var pendingInTransit []coldqueue.ColdItem
	t.trackerMu.Lock()
	for _, it := range t.inTransitCold {
		if it.Pointer == ptr {
			pendingInTransit = append(pendingInTransit, it.Item)
		}
	}
	t.trackerMu.Unlock()
	if len(pendingInTransit) > 0 {
		sort.Slice(pendingInTransit, func(i, j int) bool {
			if pendingInTransit[i].AtMS != pendingInTransit[j].AtMS {
				return pendingInTransit[i].AtMS < pendingInTransit[j].AtMS
			}
			return pendingInTransit[i].ItemIDHash.Less(pendingInTransit[j].ItemIDHash)
		})
		n, full, earlier, _ := insertBatch(pendingInTransit, true)
		insertedTotal += n
		coldEarlierThanTarget = earlier
		if full || (insertedTotal >= need && !coldEarlierThanTarget) {
			return nil
		}
	}

	const maxRefillBytes int64 = 16 << 20
	maxRounds := max(256, need+64)
	var refillBytes int64
	zeroInsertRounds := 0

	for round := 0; round < maxRounds && (insertedTotal < need || coldEarlierThanTarget); round++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if insertedTotal > 0 && refillBytes >= maxRefillBytes {
			break
		}
		tombCheck := t.makePointerCopyCheck(ptr)
		rem := need - insertedTotal
		if rem <= 0 {
			rem = 1
		}
		var roundPopped []coldqueue.ColdItem
		var newWM0, newWM1 int64

		// Serialize (single-lane PopFIFO + watermark update + inTransitCold
		// registration) with SpillAndCheckpoint / RestoreFromCheckpoint /
		// spillPointerUpToLocked / drainPendingColdOps strictly via coldGateMu
		// (QueueColdGate) WITHOUT locking QueueCommit (t.cmu), so foreground WAL
		// commits never stall on cold PopFIFO disk I/O!
		t.coldGateMu.Lock()
		wm0 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority)
		wm1 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)
		if wm0 == coldqueue.EmptyWatermarkMS && wm1 == coldqueue.EmptyWatermarkMS {
			st.mu.Lock()
			if psCur := st.ptrs[ptr]; psCur != nil {
				psCur.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
				psCur.hw.coldTailMaxAtMS = emptyColdTailMaxMS
				psCur.normPoppedMaxAtMS = emptyColdTailMaxMS
			}
			st.mu.Unlock()
			t.coldGateMu.Unlock()
			return nil
		}

		// Read normPoppedMaxAtMS and parked fresh on every round inside
		// coldGateMu + st.mu (never cache across unlocked windows).
		st.mu.Lock()
		psCur := st.ptrs[ptr]
		if psCur == nil || psCur.coldCount <= 0 {
			st.mu.Unlock()
			t.coldGateMu.Unlock()
			return nil
		}
		normPoppedMax := psCur.normPoppedMaxAtMS
		parked = psCur.parked
		st.mu.Unlock()

		effWM1 := wm1
		if effWM1 != coldqueue.EmptyWatermarkMS && normPoppedMax != emptyColdTailMaxMS && normPoppedMax > effWM1 {
			effWM1 = normPoppedMax
		}

		// Pick strictly ONE lane per iteration so already-popped items from
		// Lane 0 are always registered and inserted before attempting Lane 1.
		// When BOTH lanes are non-empty, pop 1 item per iteration and re-check
		// wm0 vs effWM1 after each pop so skipping a canceled head item in
		// LaneNormal never jumps past an earlier item in LanePriority.
		var lane coldqueue.LaneID
		batchSize := rem
		if wm0 != coldqueue.EmptyWatermarkMS && wm1 != coldqueue.EmptyWatermarkMS {
			batchSize = 1
			if wm0 <= effWM1 {
				lane = coldqueue.LanePriority
			} else {
				lane = coldqueue.LaneNormal
			}
		} else if wm0 != coldqueue.EmptyWatermarkMS {
			lane = coldqueue.LanePriority
		} else {
			lane = coldqueue.LaneNormal
		}

		remBytes := maxRefillBytes - refillBytes
		if remBytes <= 0 {
			remBytes = maxRefillBytes
		}

		stats, popErr := t.cold.PopFIFO(ctx, t.vshard, ptrHash, lane, batchSize, remBytes, tombCheck, &roundPopped)
		if popErr != nil && len(roundPopped) == 0 {
			t.coldGateMu.Unlock()
			return popErr
		}

		newWM0 = t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority)
		newWM1 = t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)

		// Update coldFloorMS, normPoppedMaxAtMS, and coldTailMaxAtMS atomically
		// while coldGateMu is still locked (BEFORE queue.pop.after_detach). Guard on
		// psCur.coldCount > 0 so a concurrent applyCancelPointerLocked cannot have
		// its empty watermarks overwritten by un-drained cold blocks.
		st.mu.Lock()
		if psCur := st.ptrs[ptr]; psCur != nil && psCur.coldCount > 0 {
			updatedNormPoppedMax := psCur.normPoppedMaxAtMS
			if newWM1 == coldqueue.EmptyWatermarkMS {
				updatedNormPoppedMax = emptyColdTailMaxMS
				psCur.hw.coldTailMaxAtMS = emptyColdTailMaxMS
				psCur.normPoppedMaxAtMS = emptyColdTailMaxMS
			} else if lane == coldqueue.LaneNormal && len(roundPopped) > 0 {
				for i := range roundPopped {
					if roundPopped[i].AtMS > updatedNormPoppedMax {
						updatedNormPoppedMax = roundPopped[i].AtMS
					}
				}
				if updatedNormPoppedMax > psCur.normPoppedMaxAtMS {
					psCur.normPoppedMaxAtMS = updatedNormPoppedMax
				}
			}
			effNewWM1 := newWM1
			if effNewWM1 != coldqueue.EmptyWatermarkMS && updatedNormPoppedMax != emptyColdTailMaxMS && updatedNormPoppedMax > effNewWM1 {
				effNewWM1 = updatedNormPoppedMax
			}
			psCur.hw.coldFloorMS = min(newWM0, effNewWM1)
		}
		if newWM0 == coldqueue.EmptyWatermarkMS && newWM1 == coldqueue.EmptyWatermarkMS && st.coldDirtyPtrs != nil {
			delete(st.coldDirtyPtrs, ptrHash)
		}
		st.mu.Unlock()

		var validPopped []coldqueue.ColdItem
		staleSkipped := 0
		if len(roundPopped) > 0 {
			validPopped = make([]coldqueue.ColdItem, 0, len(roundPopped))
			t.trackerMu.Lock()
			for i := range roundPopped {
				ci := roundPopped[i]
				refillBytes += int64(coldqueue.ItemRecordOverhead + len(ci.ItemID) + len(ci.ConstraintKeys) + len(ci.Payload))
				if _, alreadyInTransit := t.inTransitCold[ci.ItemIDHash]; alreadyInTransit {
					staleSkipped++
					continue
				}
				ref, _, ok := t.tracker.GetByItem(ci.ItemIDHash)
				if !ok || ref.StateFlags&jobFlagInCold == 0 || ref.EnqueueLSN != ci.EnqueueLSN || coldItemMutLSN(&ci) < ref.mutLSN() {
					// Discard stale cold copy (e.g. concurrent Cancel/Claim/Mutate
					// while PopFIFO ran off-cmu, or pre-Requeue/ReplacePayload copy)
					// without touching the live JobRef's ColdLocHint. Record in
					// poppedByRefillDedup (under coldGateMu) so any concurrently
					// queued coldOpDecLive for this exact copy is skipped instead of
					// double-decrementing BlockTable[BlockID].liveItems.
					if t.poppedByRefillDedup == nil {
						t.poppedByRefillDedup = make(map[poppedDedupKey]int)
					}
					t.poppedByRefillDedup[poppedDedupKey{
						itemIDHash: ci.ItemIDHash,
						enqueueLSN: ci.EnqueueLSN,
						mutLSN:     coldItemMutLSN(&ci),
					}]++
					staleSkipped++
					continue
				}
				validPopped = append(validPopped, ci)
				t.inTransitCold[ci.ItemIDHash] = inTransitColdItem{
					Pointer: ptr,
					Item:    ci,
				}
				// PopFIFO already decremented BlockTable[BlockID].liveItems;
				// clear jobFlagHasColdLoc immediately so a Cancel during
				// queue.pop.after_detach NEVER double-decrements liveItems!
				t.tracker.UpdateItem(ci.ItemIDHash, func(r *JobRef) {
					r.StateFlags &^= jobFlagHasColdLoc
					r.ColdBlockID = 0
					r.ColdBlockEpoch = 0
					r.ColdSlot = 0
					r.ColdBlkType = 0
				})
			}
			t.trackerMu.Unlock()
		}
		t.coldGateMu.Unlock()

		// Yield OFF all locks so concurrent Cancel or SpillAndCheckpoint can
		// interleave cleanly across the in-transit window.
		if len(validPopped) > 0 && popErr == nil {
			sim.BuggifyYield("queue.pop.after_detach")
		}

		n, full, earlier, uninserted := insertBatch(validPopped, true)
		insertedTotal += n
		coldEarlierThanTarget = earlier

		if popErr != nil {
			// Every popped item from this interrupted PopFIFO has been registered
			// in inTransitCold and inserted into HeadWindow (or preserved safely in
			// inTransitCold if arena was full). Surface the error now.
			return popErr
		}

		if full {
			// Re-append uninserted items back to LanePriority (preserving order
			// and keeping them in inTransitCold if cold append fails).
			if len(uninserted) > 0 {
				var stillLive []coldqueue.ColdItem
				t.trackerMu.Lock()
				for _, ci := range uninserted {
					if _, inT := t.inTransitCold[ci.ItemIDHash]; inT {
						stillLive = append(stillLive, ci)
					}
				}
				t.trackerMu.Unlock()
				if len(stillLive) > 0 {
					t.coldGateMu.Lock()
					if hints, err := t.cold.AppendFIFO(t.vshard, ptrHash, coldqueue.LanePriority, parked, stillLive); err == nil {
						minAt := stillLive[0].AtMS
						for _, ci := range stillLive[1:] {
							if ci.AtMS < minAt {
								minAt = ci.AtMS
							}
						}
						st.mu.Lock()
						if ps2 := st.ptrs[ptr]; ps2 != nil && minAt < ps2.hw.coldFloorMS {
							ps2.hw.coldFloorMS = minAt
						}
						st.mu.Unlock()
						var canceledDecs []coldBlockDec
						t.trackerMu.Lock()
						for i, ci := range stillLive {
							delete(t.inTransitCold, ci.ItemIDHash)
							var hint coldqueue.ColdLocHint
							if i < len(hints) {
								hint = hints[i]
							}
							updated := false
							t.tracker.UpdateItem(ci.ItemIDHash, func(r *JobRef) {
								if r.StateFlags&jobFlagInCold == 0 || r.EnqueueLSN != ci.EnqueueLSN || coldItemMutLSN(&ci) < r.mutLSN() {
									return
								}
								updated = true
								r.StateFlags |= jobFlagInColdFIFO
								if hint.Valid {
									r.StateFlags |= jobFlagHasColdLoc
									r.ColdBlockID = hint.BlockID
									r.ColdBlockEpoch = hint.BlockEpoch
									r.ColdSlot = hint.SlotOrPage
									r.ColdBlkType = hint.BlockType
								}
							})
							if !updated && hint.Valid {
								canceledDecs = append(canceledDecs, coldBlockDec{id: hint.BlockID, epoch: hint.BlockEpoch})
							}
						}
						t.trackerMu.Unlock()
						if len(canceledDecs) > 0 {
							st.mu.Lock()
							st.markColdDirtyLocked(ptrHash)
							st.mu.Unlock()
						}
						for _, dec := range canceledDecs {
							t.cold.DecrementBlockLiveItems(dec.id, dec.epoch, 1)
						}
					}
					t.coldGateMu.Unlock()
				}
			}
			return nil
		}

		if n == 0 {
			zeroInsertRounds++
			if zeroInsertRounds >= 64 {
				break
			}
		} else {
			zeroInsertRounds = 0
		}

		coldEmpty := newWM0 == coldqueue.EmptyWatermarkMS && newWM1 == coldqueue.EmptyWatermarkMS
		zeroProgress := stats.ItemsPopped == 0 && stats.ItemsSkipped == 0
		stoppedByByteBudget := insertedTotal > 0 && (refillBytes >= maxRefillBytes || (stats.ItemsPopped > 0 && stats.ItemsPopped < batchSize && !stats.ColdEmpty))
		if (coldEmpty && !coldEarlierThanTarget) || zeroProgress || stoppedByByteBudget || (len(validPopped) == 0 && stats.ItemsSkipped == 0 && staleSkipped == 0 && !coldEarlierThanTarget) {
			break
		}
	}
	return nil
}

// spillFutureUpTo spills far-future / overflow L0 entries with
// max(EnqueueLSN, LastMutLSN) <= persistedLSN into ColdQueueStore.PutFuture.
// Serializes each batch with SpillAndCheckpoint and Cancel* via QueueCommit
// (rank 17) while keeping popped entries in l0.inTransit until PutFuture
// succeeds so nothing is ever invisible or double-counted.
func (t *Table) spillFutureUpTo(persistedLSN uint64) error {
	if t.cold == nil || persistedLSN == 0 {
		return nil
	}
	for {
		t.coldGateMu.Lock()
		t.cmu.Lock()
		batch := t.l0.CollectSpillableFuture(256, persistedLSN)
		if len(batch) == 0 {
			t.cmu.Unlock()
			t.coldGateMu.Unlock()
			return nil
		}
		coldItems := make([]coldqueue.ColdItem, 0, len(batch))
		kept := make([]l0Entry, 0, len(batch))
		for _, ent := range batch {
			idB, ckB, plB, err := t.arena.ReadPackedItemCopy(ent.Entry.ArenaHandle, ent.Entry.EncodedLen)
			if err != nil {
				t.l0.PutBackInTransit(ent)
				continue
			}
			coldItems = append(coldItems, coldqueue.ColdItem{
				ItemIDHash:          ent.Entry.ItemIDHash,
				GroupID:             ent.Entry.GroupID,
				PointerHash:         ent.Pointer.PointerHash(),
				AtMS:                ent.Entry.AtMS,
				EnqueueLSN:          ent.Entry.EnqueueLSN,
				LastMutLSN:          ent.Entry.mutLSN(),
				Flags:               ent.Entry.Flags,
				Attempt:             ent.Entry.Attempt,
				ScavengeCount:       ent.Entry.ScavengeCount,
				ProvisionalExpiries: ent.Entry.ProvisionalExpiries,
				ItemID:              idB,
				ConstraintKeys:      ckB,
				Payload:             plB,
			})
			kept = append(kept, ent)
		}
		if len(coldItems) == 0 {
			t.cmu.Unlock()
			t.coldGateMu.Unlock()
			return nil
		}
		hints, err := t.cold.PutFuture(t.vshard, coldItems)
		if err != nil {
			for _, ent := range kept {
				t.l0.PutBackInTransit(ent)
			}
			t.cmu.Unlock()
			t.coldGateMu.Unlock()
			return err
		}
		var canceledDecs []coldBlockDec
		for i, ent := range kept {
			var hint coldqueue.ColdLocHint
			if i < len(hints) {
				hint = hints[i]
			}
			st := t.stripeOf(ent.Pointer)
			st.mu.Lock()
			t.trackerMu.Lock()
			claimedEnt, stillInTransit := t.l0.TakeInTransit(ent.Entry.ItemIDHash)
			if !stillInTransit {
				t.trackerMu.Unlock()
				st.mu.Unlock()
				if hint.Valid {
					canceledDecs = append(canceledDecs, coldBlockDec{id: hint.BlockID, epoch: hint.BlockEpoch})
				}
				continue
			}
			_, _, stillTracked := t.tracker.GetByItem(claimedEnt.Entry.ItemIDHash)
			canceled := !stillTracked || (t.tombstones.HasAny() && t.tombstones.IsColdItemCanceled(
				claimedEnt.Pointer.Scope.L4,
				claimedEnt.Pointer.PointerHash(),
				claimedEnt.Entry.GroupID,
				claimedEnt.Entry.ItemIDHash,
				claimedEnt.Entry.EnqueueLSN,
			))
			ps := t.getOrCreatePointerLocked(st, claimedEnt.Pointer)
			if ps.l0Count > 0 {
				ps.l0Count--
			}
			t.l0ItemCount.Add(-1)
			if canceled {
				if stillTracked {
					t.tracker.RemoveItem(claimedEnt.Entry.ItemIDHash)
				}
				t.backlogSize.Add(-1)
				t.trackerMu.Unlock()
				st.mu.Unlock()
				_ = t.arena.Free(claimedEnt.Entry.ArenaHandle)
				if hint.Valid {
					canceledDecs = append(canceledDecs, coldBlockDec{id: hint.BlockID, epoch: hint.BlockEpoch})
				}
				continue
			}
			ps.coldCount++
			ps.coldWheelCount++
			t.coldItemCount.Add(1)
			mutLSN := claimedEnt.Entry.mutLSN()
			t.tracker.UpdateItem(claimedEnt.Entry.ItemIDHash, func(ref *JobRef) {
				ref.StateFlags = jobFlagInCold
				if mutLSN > ref.LastMutLSN {
					ref.LastMutLSN = mutLSN
				}
				if hint.Valid {
					ref.StateFlags |= jobFlagHasColdLoc
					ref.ColdBlockID = hint.BlockID
					ref.ColdBlockEpoch = hint.BlockEpoch
					ref.ColdSlot = hint.SlotOrPage
					ref.ColdBlkType = hint.BlockType
				}
			})
			t.trackerMu.Unlock()
			st.mu.Unlock()
			_ = t.arena.Free(claimedEnt.Entry.ArenaHandle)
		}
		for _, dec := range canceledDecs {
			t.cold.DecrementBlockLiveItems(dec.id, dec.epoch, 1)
		}
		t.cmu.Unlock()
		t.coldGateMu.Unlock()
	}
}
