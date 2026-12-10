package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// IsScopePaused reports whether (level, scopeID) is currently paused.
func (t *Table) IsScopePaused(level uint8, scopeID [16]byte) bool {
	return t.scopeCtrl.IsScopePaused(level, scopeID)
}

// ResolvePriority returns the resolved hierarchical dispatch priority for ptr:
// Pointer -> L4 -> L3 -> L2 -> L1 -> DefaultScopePriority (100).
func (t *Table) ResolvePriority(ptr queue.PointerKey) uint16 {
	return t.scopeCtrl.ResolvePriority(ptr)
}

// GetSingletonRunID returns the GroupID currently holding the singleton lock
// (scopeL4, keyHash), or (zero, false) if not held.
func (t *Table) GetSingletonRunID(scopeL4, keyHash [16]byte) ([16]byte, bool) {
	return t.runs.GetRunID(singletonLockKey{ScopeL4: scopeL4, KeyHash: keyHash})
}

// InspectRun returns the exact WAL-tracked run membership state for groupID
// (optionally filtered by non-zero scopeL4).  it returns a zero response with
// Tracked false for a run it cannot see.  RPC handlers and finalize callers use
// InspectTrackedRun.
func (t *Table) InspectRun(scopeL4, groupID [16]byte) queue.InspectRunResp {
	return t.runs.InspectRun(scopeL4, groupID)
}

// InspectTrackedRun returns the tracked state of groupID.  it returns
// ErrRunNotTracked when groupID is not tracked, or is tracked under an L4 other
// than a non-zero scopeL4.  for a FinalizeOnEmpty run it also lists the run's
// live jobs in every tier, cold storage included.  when the run tracker does
// not count one of them it returns ErrRunTrackerUndercount and queues the run
// for the reconcile pass, so the finalize job retries and never finalizes a
// run that still has jobs.  a cold index read error is returned.
func (t *Table) InspectTrackedRun(scopeL4, groupID [16]byte) (queue.InspectRunResp, error) {
	if !t.runs.InspectRun(scopeL4, groupID).Tracked {
		return queue.InspectRunResp{}, queue.ErrRunNotTracked
	}
	if v, ok := t.runs.reconcileRunState(groupID); ok && v.FinalizeOnEmpty {
		missing, err := t.uncountedRunJobs(groupID, v.Scope.L4)
		if err != nil {
			return queue.InspectRunResp{}, fmt.Errorf("statestore/queue: list live jobs of run %x: %w", groupID, err)
		}
		if len(missing) > 0 {
			t.recon.undercounts.Add(1)
			t.noteUndercountSuspect(groupID, v.Scope.L4)
			return queue.InspectRunResp{}, fmt.Errorf("%w: run %x has %d live jobs that the run tracker does not count", ErrRunTrackerUndercount, groupID, len(missing))
		}
	}
	resp := t.runs.InspectRun(scopeL4, groupID)
	if !resp.Tracked {
		return queue.InspectRunResp{}, queue.ErrRunNotTracked
	}
	return resp, nil
}

// SingletonSnapshot returns a deterministically sorted snapshot of all active
// singleton locks and their tracked items (for tests and parity verification).
func (t *Table) SingletonSnapshot() []SingletonSnapshotEntry {
	return t.runs.SingletonSnapshot()
}

// RunTrackerSnapshot returns a deterministically sorted lossless snapshot of
// all tracked runs (FinalizeOnEmpty, Finalizing, and singleton locks).
func (t *Table) RunTrackerSnapshot() []RunTrackerSnapshotEntry {
	return t.runs.Snapshot()
}

// VerifySingletonInvariants verifies the run tracker's bijection, DLL,
// singleton, and reservedFinalizeBytes invariants.
func (t *Table) VerifySingletonInvariants() error {
	return t.VerifyRunTrackerInvariants()
}

// VerifyRunTrackerInvariants verifies the runTracker slab/DLL/lock invariants
// AND exact conservation of ReservedFinalizeBytes.
func (t *Table) VerifyRunTrackerInvariants() error {
	if err := t.runs.VerifyInvariants(); err != nil {
		return err
	}
	wantBytes := int64(t.runs.UnfinalizedCount()) * finalizeArenaAllocBytes()
	if got := t.ReservedFinalizeBytes(); got != wantBytes {
		return fmt.Errorf("reservedFinalizeBytes=%d != want=%d (unfinalized=%d)", got, wantBytes, t.runs.UnfinalizedCount())
	}
	return nil
}

func storedItemFromCold(ptr queue.PointerKey, ci *coldqueue.ColdItem) queue.StoredItem {
	return queue.StoredItem{
		Pointer:             ptr,
		ItemID:              cloneBytes(ci.ItemID),
		ItemIDHash:          ci.ItemIDHash,
		GroupID:             ci.GroupID,
		AtMS:                ci.AtMS,
		EnqueueLSN:          ci.EnqueueLSN,
		Flags:               ci.Flags,
		ConstraintKeys:      cloneBytes(ci.ConstraintKeys),
		Payload:             cloneBytes(ci.Payload),
		Attempt:             ci.Attempt,
		ScavengeCount:       ci.ScavengeCount,
		ProvisionalExpiries: ci.ProvisionalExpiries,
		Location:            queue.ItemLocCold,
	}
}

// GetItem returns a complete point-in-time snapshot of the live item identified
// by itemIDHash across InProg, HeadWindow, L0 wheel, and ColdQueueStore.
// Returns ErrNotFound when missing or tombstoned.
func (t *Table) GetItem(ctx context.Context, itemIDHash queue.ItemKey) (queue.StoredItem, error) {
	return t.GetItemByReq(ctx, queue.GetItemReq{ItemIDHash: itemIDHash})
}

// GetItemByReq returns a complete point-in-time snapshot of the live item
// identified by req.ItemIDHash across InProg, HeadWindow, L0 wheel, and
// ColdQueueStore. Returns ErrNotFound when missing or tombstoned.
func (t *Table) GetItemByReq(ctx context.Context, req queue.GetItemReq) (queue.StoredItem, error) {
	item, _, err := t.getItemWithMutLSN(ctx, req.ItemIDHash)
	return item, err
}

func (t *Table) getItemWithMutLSN(ctx context.Context, itemIDHash queue.ItemKey) (queue.StoredItem, uint64, error) {
	if t.closed.Load() {
		return queue.StoredItem{}, 0, queue.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return queue.StoredItem{}, 0, err
	}

	cmuHeld := false
	coldGateHeld := false
	unlockCMU := func() {
		if cmuHeld {
			cmuHeld = false
			t.cmu.Unlock()
		}
	}
	unlockAll := func() {
		unlockCMU()
		if coldGateHeld {
			coldGateHeld = false
			t.coldGateMu.Unlock()
		}
	}
	defer unlockAll()

	for attempt := 0; attempt < 6; attempt++ {
		if attempt == 4 {
			// Fallback 1 (only on concurrent state-transition miss): serialize
			// with applyRecordLocked (Requeue/Claim/Ack/Mutate/Enqueue) under
			// cmu [18] with zero hot-path overhead.
			t.cmu.Lock()
			cmuHeld = true
		} else if attempt == 5 {
			// Fallback 2 (only if a concurrent cold spill/refill raced across
			// attempt 4): acquire QueueColdGate [17] -> QueueCommit [18] so
			// both cold transitions and WAL mutations are fully serialized.
			t.coldGateMu.Lock()
			coldGateHeld = true
			t.cmu.Lock()
			cmuHeld = true
		}

		// 1. Fast check in InProg first (read arena bytes under QueueInProg so
		// concurrent AckLease/Cancel/Requeue cannot free or unmap the handle).
		var ip InProgEntry
		var idB, ckB, plB []byte
		var ipReadErr error
		if t.inProg.WithEntry(itemIDHash, func(e InProgEntry) {
			ip = e
			idB, ckB, plB, ipReadErr = t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
		}) && ipReadErr == nil {
			mutLSN := ip.LastMutLSN
			if mutLSN < ip.EnqueueLSN {
				mutLSN = ip.EnqueueLSN
			}
			return queue.StoredItem{
				Pointer:             ip.Pointer,
				ItemID:              idB,
				ItemIDHash:          ip.ItemIDHash,
				GroupID:             ip.GroupID,
				AtMS:                ip.AtMS,
				EnqueueLSN:          ip.EnqueueLSN,
				Flags:               ip.Flags,
				ConstraintKeys:      ckB,
				Payload:             plB,
				Attempt:             ip.Attempt,
				ScavengeCount:       ip.ScavengeCount,
				ProvisionalExpiries: ip.ProvisionalExpiries,
				InProgress:          true,
				LeaseToken:          ip.LeaseToken,
				LeaseExpiresAtMS:    ip.LeaseExpiresAtMS,
				ClientID:            ip.clientIDString(),
				Provisional:         ip.Provisional,
				Location:            queue.ItemLocInProg,
			}, mutLSN, nil
		}

		// 2. Look up live Hot/L0/InProg JobRef in GroupJobTracker (and any
		// inTransitCold item currently moving between ColdQueueStore and HeadWindow).
		t.trackerMu.Lock()
		ref, gid, tracked := t.tracker.GetByItem(itemIDHash)
		var inTransit inTransitColdItem
		var hasInTransit bool
		if !tracked {
			inTransit, hasInTransit = t.inTransitCold[itemIDHash]
		}
		t.trackerMu.Unlock()

		if tracked {
			ptr, hasPtr := t.ptrReg.Lookup(ref.PointerHash)
			if !hasPtr {
				// A cross-pointer Requeue may prune oldPtr from ptrReg before
				// updating tracker to newPtr; retry under cmu before concluding
				// ErrNotFound.
				if !cmuHeld {
					runtime.Gosched()
					continue
				}
				return queue.StoredItem{}, 0, queue.ErrNotFound
			}
			if t.tombstones.HasAny() && t.tombstones.IsColdItemCanceled(ptr.Scope.L4, ref.PointerHash, gid, itemIDHash, ref.EnqueueLSN) {
				return queue.StoredItem{}, 0, queue.ErrNotFound
			}

			switch {
			case ref.StateFlags&jobFlagInProg != 0:
				// Item is mid-transition between InProg and Hot/L0; yield and
				// retry (escalating to cmu on attempt 4).
				if attempt < 5 {
					unlockAll()
					runtime.Gosched()
					continue
				}
				return queue.StoredItem{}, 0, queue.ErrNotFound

			case ref.StateFlags&jobFlagInHot != 0:
				st := t.stripeOf(ptr)
				st.mu.Lock()
				ps := st.ptrs[ptr]
				var entry hotEntry
				var found bool
				var idB, ckB, plB []byte
				var readErr error
				if ps != nil {
					entry, found = ps.hw.GetByID(itemIDHash)
					if found {
						idB, ckB, plB, readErr = t.arena.ReadPackedItemCopy(entry.ArenaHandle, entry.EncodedLen)
					}
				}
				st.mu.Unlock()
				if found && readErr == nil {
					return queue.StoredItem{
						Pointer:             ptr,
						ItemID:              idB,
						ItemIDHash:          entry.ItemIDHash,
						GroupID:             entry.GroupID,
						AtMS:                entry.AtMS,
						EnqueueLSN:          entry.EnqueueLSN,
						Flags:               entry.Flags,
						ConstraintKeys:      ckB,
						Payload:             plB,
						Attempt:             entry.Attempt,
						ScavengeCount:       entry.ScavengeCount,
						ProvisionalExpiries: entry.ProvisionalExpiries,
						Location:            queue.ItemLocHot,
					}, entry.mutLSN(), nil
				}
				if attempt < 5 {
					unlockAll()
					runtime.Gosched()
					continue
				}
				return queue.StoredItem{}, 0, queue.ErrNotFound

			case ref.StateFlags&jobFlagInL0 != 0:
				st := t.stripeOf(ptr)
				st.mu.Lock()
				l0Ent, found := t.l0.Get(itemIDHash)
				var idB, ckB, plB []byte
				var readErr error
				if found {
					idB, ckB, plB, readErr = t.arena.ReadPackedItemCopy(l0Ent.Entry.ArenaHandle, l0Ent.Entry.EncodedLen)
				}
				st.mu.Unlock()
				if found && readErr == nil {
					return queue.StoredItem{
						Pointer:             l0Ent.Pointer,
						ItemID:              idB,
						ItemIDHash:          l0Ent.Entry.ItemIDHash,
						GroupID:             l0Ent.Entry.GroupID,
						AtMS:                l0Ent.Entry.AtMS,
						EnqueueLSN:          l0Ent.Entry.EnqueueLSN,
						Flags:               l0Ent.Entry.Flags,
						ConstraintKeys:      ckB,
						Payload:             plB,
						Attempt:             l0Ent.Entry.Attempt,
						ScavengeCount:       l0Ent.Entry.ScavengeCount,
						ProvisionalExpiries: l0Ent.Entry.ProvisionalExpiries,
						Location:            queue.ItemLocL0,
					}, l0Ent.Entry.mutLSN(), nil
				}
				if attempt < 5 {
					unlockAll()
					runtime.Gosched()
					continue
				}
				return queue.StoredItem{}, 0, queue.ErrNotFound

			default:
				return queue.StoredItem{}, 0, queue.ErrNotFound
			}
		}

		// 3. Not tracked in Hot/L0/InProg: check inTransitCold, then ColdIndex + ColdQueueStore.
		if hasInTransit {
			mutLSN := coldItemMutLSN(&inTransit.Item)
			if !t.tombstones.IsColdItemDead(
				inTransit.Pointer.Scope.L4,
				inTransit.Pointer.PointerHash(),
				inTransit.Item.GroupID,
				itemIDHash,
				inTransit.Item.EnqueueLSN,
				mutLSN,
			) {
				return storedItemFromCold(inTransit.Pointer, &inTransit.Item), mutLSN, nil
			}
		}

		// Release cmu [18] strictly BEFORE acquiring coldGateMu [17] to obey
		// lockrank (QueueColdGate [17] < QueueCommit [18]).
		unlockCMU()

		ent, ptr, ok, coldErr := t.lookupLiveColdItemErr(itemIDHash)
		if coldErr != nil {
			return queue.StoredItem{}, 0, coldErr
		}
		if !ok {
			// If a concurrent refill moved the item out of ColdIndex into
			// inTransitCold/HeadWindow between the tracker check above and
			// lookupLiveColdItemErr, it is now present in tracker/inTransitCold.
			if attempt < 5 && t.hasEverSpilled.Load() {
				t.trackerMu.Lock()
				moved := t.tracker.HasItem(itemIDHash)
				if !moved {
					_, moved = t.inTransitCold[itemIDHash]
				}
				t.trackerMu.Unlock()
				if moved {
					unlockAll()
					runtime.Gosched()
					continue
				}
			}
			return queue.StoredItem{}, 0, queue.ErrNotFound
		}
		if t.cold == nil {
			return queue.StoredItem{}, 0, queue.ErrNotFound
		}
		ciStore, hasCIStore := t.cold.(coldInspectionStore)
		if !hasCIStore && (!ent.IsShallow || t.coldIdx == nil) {
			return queue.StoredItem{}, 0, queue.ErrNotFound
		}

		if !coldGateHeld {
			t.coldGateMu.Lock()
			coldGateHeld = true
		}
		// Re-check if item transitioned into Hot/L0/InProg or inTransitCold
		// while waiting for coldGateMu.
		t.trackerMu.Lock()
		if t.tracker.HasItem(itemIDHash) {
			t.trackerMu.Unlock()
			unlockAll()
			if attempt < 5 {
				runtime.Gosched()
				continue
			}
			return queue.StoredItem{}, 0, queue.ErrNotFound
		}
		curInTransit, curHasInTransit := t.inTransitCold[itemIDHash]
		t.trackerMu.Unlock()
		if curHasInTransit {
			unlockAll()
			mutLSN := coldItemMutLSN(&curInTransit.Item)
			if !t.tombstones.IsColdItemDead(
				curInTransit.Pointer.Scope.L4,
				curInTransit.Pointer.PointerHash(),
				curInTransit.Item.GroupID,
				itemIDHash,
				curInTransit.Item.EnqueueLSN,
				mutLSN,
			) {
				return storedItemFromCold(curInTransit.Pointer, &curInTransit.Item), mutLSN, nil
			}
			return queue.StoredItem{}, 0, queue.ErrNotFound
		}
		if t.tombstones.IsColdItemDead(ptr.Scope.L4, ent.PointerHash, ent.GroupID, itemIDHash, ent.EnqueueLSN, ent.MutLSN) {
			return queue.StoredItem{}, 0, queue.ErrNotFound
		}
		// Refresh ColdIndex entry under coldGateMu in case a concurrent spill/relocation
		// updated ColdLoc or MutLSN while waiting for coldGateMu.
		ent2, ptr2, ok2, coldErr2 := t.lookupLiveColdItemErr(itemIDHash)
		if coldErr2 != nil {
			return queue.StoredItem{}, 0, coldErr2
		}
		if ok2 {
			ent = ent2
			ptr = ptr2
		}
		var coldItem coldqueue.ColdItem
		var found bool
		var err error
		if ent.IsShallow && t.coldIdx != nil {
			coldItem, found, err = t.readShallowFIFOItemUnderColdGateLocked(ent.PointerHash, itemIDHash, ent.EnqueueLSN, ent.MutLSN, ent.AtMS)
		}
		if err == nil && !found && hasCIStore {
			coldItem, found, err = ciStore.ReadItemAt(ctx, t.vshard, ent.PointerHash, itemIDHash, ent.EnqueueLSN, ent.MutLSN, ent.AtMS, ent.ColdLoc)
		}
		unlockAll()
		if err != nil {
			return queue.StoredItem{}, 0, err
		}
		if !found {
			if attempt < 5 {
				runtime.Gosched()
				continue
			}
			return queue.StoredItem{}, 0, queue.ErrNotFound
		}
		mutLSN := max(ent.MutLSN, coldItemMutLSN(&coldItem))
		return storedItemFromCold(ptr, &coldItem), mutLSN, nil
	}
	return queue.StoredItem{}, 0, queue.ErrNotFound
}

// PeekPointer non-destructively collects up to req.MaxItems queued items for
// req.Pointer across HeadWindow, L0 wheel, inTransitCold, and ColdQueueStore
// (both LanePriority and LaneNormal via coldInspectionStore), filtered to
// [FromMS, UntilMS] (0 = unbounded) and sorted by (AtMS, ItemIDHash).
func (t *Table) PeekPointer(ctx context.Context, req queue.PeekPointerReq) ([]queue.StoredItem, error) {
	if t.closed.Load() {
		return nil, queue.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.MaxItems < 0 {
		return nil, queue.ErrInvalidArg
	}
	maxItems := req.MaxItems
	if maxItems == 0 {
		maxItems = 256
	}
	if req.FromMS != 0 && req.UntilMS != 0 && req.UntilMS < req.FromMS {
		return nil, nil
	}
	if req.HasAfterCursor && req.UntilMS != 0 && req.AfterAtMS > req.UntilMS {
		return nil, nil
	}

	inRange := func(atMS int64) bool {
		if req.FromMS != 0 && atMS < req.FromMS {
			return false
		}
		if req.UntilMS != 0 && atMS > req.UntilMS {
			return false
		}
		return true
	}
	afterCursor := func(atMS int64, id queue.ItemKey) bool {
		if !req.HasAfterCursor {
			return true
		}
		if atMS != req.AfterAtMS {
			return atMS > req.AfterAtMS
		}
		return bytes.Compare(id[:], req.AfterItemIDHash[:]) > 0
	}

	coldFromMS := req.FromMS
	if req.HasAfterCursor && req.AfterAtMS > 0 && (coldFromMS == 0 || req.AfterAtMS > coldFromMS) {
		coldFromMS = req.AfterAtMS
	}

	// 1. Collect from HeadWindow and L0 under QueueStripe so ArenaHandles stay pinned,
	//    retrying if pointer ownership moves between DRAM and Pebble mid-read.
	st := t.stripeOf(req.Pointer)
	ptrHash := req.Pointer.PointerHash()
	var seen map[queue.ItemKey]struct{}
	var out []queue.StoredItem
	var hasCold, hasColdWheel bool
	const maxOwnerRetries = 4
	for attempt := 0; attempt < maxOwnerRetries; attempt++ {
		verBefore := t.ptrOwnerSeq.Load()
		seen = make(map[queue.ItemKey]struct{})
		out = out[:0]
		st.mu.Lock()
		ps := st.ptrs[req.Pointer]
		hasCold = ps != nil && ps.coldCount > 0
		hasColdWheel = ps != nil && ps.coldWheelCount > 0
		needColdBase := (ps == nil || !ps.coldMetaLoaded) && t.coldIdx != nil && t.coldEvictedPtrCount.Load() > 0
		var arenaReadErr error
		if ps != nil {
			hwCollected := 0
			ps.hw.ForEach(func(e hotEntry) bool {
				if req.UntilMS != 0 && e.AtMS > req.UntilMS {
					return false
				}
				if !inRange(e.AtMS) || !afterCursor(e.AtMS, e.ItemIDHash) {
					return true
				}
				idB, ckB, plB, err := t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
				if err != nil {
					arenaReadErr = err
					return false
				}
				seen[e.ItemIDHash] = struct{}{}
				out = append(out, queue.StoredItem{
					Pointer:             req.Pointer,
					ItemID:              idB,
					ItemIDHash:          e.ItemIDHash,
					GroupID:             e.GroupID,
					AtMS:                e.AtMS,
					EnqueueLSN:          e.EnqueueLSN,
					Flags:               e.Flags,
					ConstraintKeys:      ckB,
					Payload:             plB,
					Attempt:             e.Attempt,
					ScavengeCount:       e.ScavengeCount,
					ProvisionalExpiries: e.ProvisionalExpiries,
					Location:            queue.ItemLocHot,
				})
				hwCollected++
				return hwCollected < maxItems
			})
		}
		if arenaReadErr == nil {
			l0Ents := t.l0.PeekForPointer(req.Pointer, coldFromMS, req.UntilMS)
			for _, ent := range l0Ents {
				if _, dup := seen[ent.Entry.ItemIDHash]; dup {
					continue
				}
				if !inRange(ent.Entry.AtMS) || !afterCursor(ent.Entry.AtMS, ent.Entry.ItemIDHash) {
					continue
				}
				idB, ckB, plB, err := t.arena.ReadPackedItemCopy(ent.Entry.ArenaHandle, ent.Entry.EncodedLen)
				if err != nil {
					arenaReadErr = err
					break
				}
				seen[ent.Entry.ItemIDHash] = struct{}{}
				out = append(out, queue.StoredItem{
					Pointer:             req.Pointer,
					ItemID:              idB,
					ItemIDHash:          ent.Entry.ItemIDHash,
					GroupID:             ent.Entry.GroupID,
					AtMS:                ent.Entry.AtMS,
					EnqueueLSN:          ent.Entry.EnqueueLSN,
					Flags:               ent.Entry.Flags,
					ConstraintKeys:      ckB,
					Payload:             plB,
					Attempt:             ent.Entry.Attempt,
					ScavengeCount:       ent.Entry.ScavengeCount,
					ProvisionalExpiries: ent.Entry.ProvisionalExpiries,
					Location:            queue.ItemLocL0,
				})
			}
		}
		st.mu.Unlock()
		if arenaReadErr != nil {
			return nil, arenaReadErr
		}

		if needColdBase {
			maxValid, aborted := t.coldIdxReadState()
			meta, found, mErr := t.coldIdx.GetPointerMeta(req.Pointer.Scope.L4, ptrHash, maxValid, aborted)
			if mErr != nil {
				if t.closed.Load() && errors.Is(mErr, ErrColdIndexClosed) {
					return nil, queue.ErrClosed
				}
				return nil, mErr
			}
			if found {
				if meta.ColdCount > 0 {
					hasCold = true
				}
				if meta.ColdWheelCount > 0 {
					hasColdWheel = true
				}
			}
		}
		if t.ptrOwnerSeq.Load() == verBefore {
			break
		}
	}

	// 2. Collect any live inTransitCold items for req.Pointer.
	t.trackerMu.Lock()
	for id, it := range t.inTransitCold {
		if it.Pointer != req.Pointer {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if !inRange(it.Item.AtMS) || !afterCursor(it.Item.AtMS, id) {
			continue
		}
		if t.tombstones.IsColdItemDead(req.Pointer.Scope.L4, ptrHash, it.Item.GroupID, id, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item)) {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, storedItemFromCold(req.Pointer, &it.Item))
	}
	t.trackerMu.Unlock()

	// 3. Collect from Cold FIFO (Pebble 'q' or ODirect LanePriority+LaneNormal)
	//    and Cold Wheel under coldGateMu.
	if hasCold && t.cold != nil {
		// isStale drops canceled, superseded, and pre-cursor copies inside
		// PeekFIFO/PeekWheel so they do not consume maxItems and the returned
		// page stays full.
		isStale := func(ci coldqueue.ColdItem) bool {
			if !afterCursor(ci.AtMS, ci.ItemIDHash) {
				return true
			}
			return t.tombstones.IsColdItemDead(req.Pointer.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(&ci))
		}
		var shallowItems, prioItems, normItems, wheelItems []coldqueue.ColdItem
		var err error
		normLimit := maxItems
		if normLimit < math.MaxInt {
			normLimit++
		}
		t.coldGateMu.Lock()
		st.mu.Lock()
		var curTier ColdStorageTier
		psCur := st.ptrs[req.Pointer]
		needMetaTier := (psCur == nil || !psCur.coldMetaLoaded) && t.coldIdx != nil && t.coldEvictedPtrCount.Load() > 0
		if psCur != nil {
			curTier = psCur.coldStorageTier
		}
		st.mu.Unlock()
		if needMetaTier {
			maxValid, aborted := t.coldIdxReadState()
			meta, found, mErr := t.coldIdx.GetPointerMeta(req.Pointer.Scope.L4, ptrHash, maxValid, aborted)
			if mErr != nil {
				if t.closed.Load() && errors.Is(mErr, ErrColdIndexClosed) {
					err = queue.ErrClosed
				} else {
					err = mErr
				}
			} else if found {
				if curTier == ColdStorageTierNone {
					curTier = meta.StorageTier
				}
				if meta.ColdWheelCount > 0 {
					hasColdWheel = true
				}
			}
		}
		if err == nil {
			if curTier == ColdStorageTierPebble && t.coldIdx != nil {
				shallowItems, err = t.peekShallowFIFOUnderColdGateLocked(ptrHash, coldFromMS, req.UntilMS)
			} else if ciStore, ok := t.cold.(coldInspectionStore); ok {
				prioItems, err = ciStore.PeekFIFO(ctx, t.vshard, ptrHash, coldqueue.LanePriority, coldFromMS, req.UntilMS, maxItems, isStale)
				if err == nil {
					normItems, err = ciStore.PeekFIFO(ctx, t.vshard, ptrHash, coldqueue.LaneNormal, coldFromMS, req.UntilMS, normLimit, isStale)
				}
				// LaneNormal is non-decreasing in AtMS, but separate spill batches
				// sharing the exact same AtMS can be ordered arbitrarily by
				// ItemIDHash. When a timestamp tie straddles the page boundary,
				// fetch all live post-cursor items at that tied timestamp so
				// (AtMS, ItemIDHash) keyset pagination never skips tied items.
				if err == nil && maxItems < math.MaxInt && len(normItems) > maxItems && normItems[maxItems].AtMS == normItems[maxItems-1].AtMS {
					tieAtMS := normItems[maxItems-1].AtMS
					tied, tErr := ciStore.PeekFIFO(ctx, t.vshard, ptrHash, coldqueue.LaneNormal, tieAtMS, tieAtMS, math.MaxInt, isStale)
					if tErr != nil {
						err = tErr
					} else if len(tied) > 0 {
						normItems = append(normItems, tied...)
					}
				}
			}
		}
		if err == nil && hasColdWheel {
			if wStore, ok := t.cold.(coldqueue.ColdWheelInspectionStore); ok {
				wheelItems, err = wStore.PeekWheel(ctx, t.vshard, ptrHash, coldFromMS, req.UntilMS, maxItems, isStale)
			}
		}
		t.coldGateMu.Unlock()
		if err != nil {
			return nil, err
		}

		appendCold := func(items []coldqueue.ColdItem) {
			if len(items) == 0 {
				return
			}
			t.trackerMu.Lock()
			for i := range items {
				ci := &items[i]
				if _, dup := seen[ci.ItemIDHash]; dup {
					continue
				}
				if !inRange(ci.AtMS) || !afterCursor(ci.AtMS, ci.ItemIDHash) {
					continue
				}
				if isStale(*ci) {
					continue
				}
				if t.tracker.HasItem(ci.ItemIDHash) {
					continue
				}
				seen[ci.ItemIDHash] = struct{}{}
				out = append(out, storedItemFromCold(req.Pointer, ci))
			}
			t.trackerMu.Unlock()
		}
		appendCold(shallowItems)
		appendCold(prioItems)
		appendCold(normItems)
		appendCold(wheelItems)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].AtMS != out[j].AtMS {
			return out[i].AtMS < out[j].AtMS
		}
		return out[i].ItemIDHash.Less(out[j].ItemIDHash)
	})
	if len(out) > maxItems {
		out = out[:maxItems]
	}
	return out, nil
}

// InspectBucket returns a point-in-time diagnostic snapshot for ptr including
// depth, cardinality, heavy-hitter keys, burndown, resolved priority, and
// pause state. Combines an unhydrated DRAM delta with its evicted Pebble 'p'
// base (retrying on concurrent ownership moves). Returns (zero, false) when
// ptr is empty/pruned or table closed.
func (t *Table) InspectBucket(ptr queue.PointerKey) (queue.BucketInspection, bool) {
	if t.closed.Load() {
		return queue.BucketInspection{}, false
	}
	nowMS := t.EffectiveNowMS(t.clock.NowMS())
	funcMeanExecMS, funcCompRate := t.telemetry.FunctionRates(nowMS, ptr.Scope)
	prio := t.scopeCtrl.ResolvePriority(ptr)
	paused := t.scopeCtrl.IsPointerPaused(ptr)
	ptrHash := ptr.PointerHash()
	st := t.stripeOf(ptr)

	const maxOwnerRetries = 4
	var lastResp queue.BucketInspection
	var lastOK bool
	for attempt := 0; attempt < maxOwnerRetries; attempt++ {
		verBefore := t.ptrOwnerSeq.Load()
		st.mu.Lock()
		ps := st.ptrs[ptr]
		hasHot := ps != nil
		needColdBase := (ps == nil || !ps.coldMetaLoaded) && t.coldIdx != nil && t.coldEvictedPtrCount.Load() > 0
		var entry queue.BucketRankingEntry
		if ps != nil {
			entry = ps.bucketRankingEntryLocked(nowMS, funcMeanExecMS, funcCompRate, bucketTopKCap)
		}
		st.mu.Unlock()

		var hasColdBase bool
		var coldMeta ColdPointerMeta
		if needColdBase && !t.hasEvictedPtrCancelPending(ptrHash) {
			maxValid, aborted := t.coldIdxReadState()
			if meta, found, err := t.coldIdx.GetPointerMeta(ptr.Scope.L4, ptrHash, maxValid, aborted); err == nil && found && (meta.ColdCount > 0 || meta.Parked) {
				hasColdBase = true
				coldMeta = meta
			}
		}

		if !hasHot && !hasColdBase {
			lastResp = queue.BucketInspection{}
			lastOK = false
		} else if !hasHot && hasColdBase {
			bSec, bKnown, bSrc := computeBurndown(coldMeta.ColdCount, 0, 0, 0, funcMeanExecMS, funcCompRate)
			entry = queue.BucketRankingEntry{
				Pointer:        ptr,
				Depth:          coldMeta.ColdCount,
				ColdCount:      coldMeta.ColdCount,
				Parked:         coldMeta.Parked,
				EstBurndownSec: bSec,
				BurndownKnown:  bKnown,
				BurndownSource: bSrc,
			}
			if coldMeta.Parked {
				entry.ParkWakeAtMS = coldMeta.WakeAtMS
			}
			lastResp = queue.BucketInspection{
				BucketRankingEntry: entry,
				Priority:           prio,
				Paused:             paused,
			}
			lastOK = true
		} else {
			if hasColdBase {
				entry.ColdCount += coldMeta.ColdCount
				entry.Depth += coldMeta.ColdCount
				if coldMeta.Parked && !entry.Parked {
					entry.Parked = true
					entry.ParkWakeAtMS = coldMeta.WakeAtMS
				}
				entry.EstBurndownSec, entry.BurndownKnown, entry.BurndownSource = computeBurndown(
					entry.Depth, entry.InProgCount, entry.CompletionRate, entry.MeanExecTimeMS, funcMeanExecMS, funcCompRate,
				)
			}
			if needColdBase && !hasColdBase && entry.Depth == 0 && entry.InProgCount == 0 && !entry.Parked {
				lastResp = queue.BucketInspection{}
				lastOK = false
			} else {
				lastResp = queue.BucketInspection{
					BucketRankingEntry: entry,
					Priority:           prio,
					Paused:             paused,
				}
				lastOK = true
			}
		}
		if t.ptrOwnerSeq.Load() == verBefore {
			return lastResp, lastOK
		}
	}
	return lastResp, lastOK
}

// InspectItem returns a point-in-time diagnostic snapshot of the live item
// identified by itemIDHash, including its bucket telemetry, 0-based position
// ahead in its bucket (across Hot, Cold FIFO, L0, or InProg), and estimated
// start and finish ETAs.
func (t *Table) InspectItem(ctx context.Context, itemIDHash queue.ItemKey) (queue.ItemInspection, error) {
	return t.InspectItemByReq(ctx, queue.InspectItemReq{ItemIDHash: itemIDHash})
}

// InspectItemByReq returns a point-in-time diagnostic snapshot of the live item
// identified by req.ItemIDHash, including its bucket telemetry, 0-based position
// ahead in its bucket (across Hot, Cold FIFO, L0, or InProg), and estimated
// start and finish ETAs.
func (t *Table) InspectItemByReq(ctx context.Context, req queue.InspectItemReq) (queue.ItemInspection, error) {
	itemIDHash := req.ItemIDHash
	if t.closed.Load() {
		return queue.ItemInspection{}, queue.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return queue.ItemInspection{}, err
	}

	item, err := t.GetItem(ctx, itemIDHash)
	if err != nil {
		return queue.ItemInspection{}, err
	}

	nowMS := t.EffectiveNowMS(t.clock.NowMS())
	bucket, bucketOK := t.InspectBucket(item.Pointer)
	if !bucketOK {
		bucket.Pointer = item.Pointer
	}
	funcMeanExecMS, funcCompRate := t.telemetry.FunctionRates(nowMS, item.Pointer.Scope)
	scheduledWaitMS := max(int64(0), item.AtMS-nowMS)

	resp := queue.ItemInspection{
		Item:            item,
		Bucket:          bucket,
		ScheduledWaitMS: scheduledWaitMS,
	}

	switch item.Location {
	case queue.ItemLocInProg:
		resp.Position = 0
		resp.PositionExact = true
		resp.EstQueueWaitSec = 0
		resp.EstStartETASec = 0

		var elapsedMS int64
		if ip, ok := t.inProg.Get(itemIDHash); ok {
			elapsedMS = max(int64(0), nowMS-ip.ClaimedAtMS)
		}
		conc := float64(max(int64(1), bucket.InProgCount))
		var estExecMS float64
		switch {
		case bucket.MeanExecTimeMS > 0:
			estExecMS = bucket.MeanExecTimeMS
			resp.ETAKnown = true
			resp.ETASource = "bucket_exec_time"
		case funcMeanExecMS > 0:
			estExecMS = funcMeanExecMS
			resp.ETAKnown = true
			resp.ETASource = "function_exec_time"
		case bucket.CompletionRate > 0:
			estExecMS = (conc / bucket.CompletionRate) * 1000.0
			resp.ETAKnown = true
			resp.ETASource = "bucket_rate"
		case funcCompRate > 0:
			estExecMS = (conc / funcCompRate) * 1000.0
			resp.ETAKnown = true
			resp.ETASource = "function_rate"
		default:
			resp.ETAKnown = false
			resp.ETASource = "unknown"
		}
		if resp.ETAKnown {
			remMS := estExecMS - float64(elapsedMS)
			if remMS < 0 {
				remMS = 0
			}
			resp.EstFinishETASec = remMS / 1000.0
		}
		return resp, nil

	case queue.ItemLocHot:
		st := t.stripeOf(item.Pointer)
		st.mu.Lock()
		var ahead int64
		exact := true
		if ps := st.ptrs[item.Pointer]; ps != nil {
			if !ps.coldMetaLoaded {
				exact = false
			} else if ps.coldCount > 0 && ps.hw.coldFloorMS != coldqueue.EmptyWatermarkMS && ps.hw.coldFloorMS < item.AtMS {
				exact = false
			}
			ps.hw.ForEach(func(e hotEntry) bool {
				if hotEntryCompareKey(e, item.AtMS, item.ItemIDHash) < 0 {
					ahead++
					return true
				}
				return false
			})
		}
		st.mu.Unlock()
		resp.Position = ahead
		resp.PositionExact = exact

	case queue.ItemLocCold:
		st := t.stripeOf(item.Pointer)
		ptrHash := item.Pointer.PointerHash()
		var hotAhead, coldCount int64
		var coldDirty bool
		for attempt := 0; attempt < 4; attempt++ {
			verBefore := t.ptrOwnerSeq.Load()
			hotAhead, coldCount = 0, 0
			st.mu.Lock()
			_, coldDirty = st.coldDirtyPtrs[ptrHash]
			ps := st.ptrs[item.Pointer]
			needColdBase := (ps == nil || !ps.coldMetaLoaded) && t.coldIdx != nil && t.coldEvictedPtrCount.Load() > 0
			if ps != nil {
				coldCount = ps.coldCount
				ps.hw.ForEach(func(e hotEntry) bool {
					if hotEntryCompareKey(e, item.AtMS, item.ItemIDHash) < 0 {
						hotAhead++
						return true
					}
					return false
				})
			}
			st.mu.Unlock()
			if needColdBase {
				maxValid, aborted := t.coldIdxReadState()
				if meta, found, mErr := t.coldIdx.GetPointerMeta(item.Pointer.Scope.L4, ptrHash, maxValid, aborted); mErr == nil && found {
					coldCount += meta.ColdCount
				}
			}
			if t.ptrOwnerSeq.Load() == verBefore {
				break
			}
		}

		// Account for any inTransitCold items belonging to item.Pointer (already
		// popped from Cold FIFO and landing into HeadWindow).
		var inTransitSelf bool
		var inTransitAhead int64
		t.trackerMu.Lock()
		if _, ok := t.inTransitCold[itemIDHash]; ok {
			inTransitSelf = true
		}
		for id, it := range t.inTransitCold {
			if it.Pointer != item.Pointer || id == itemIDHash {
				continue
			}
			if t.tombstones.IsColdItemDead(item.Pointer.Scope.L4, ptrHash, it.Item.GroupID, id, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item)) {
				continue
			}
			if it.Item.AtMS < item.AtMS || (it.Item.AtMS == item.AtMS && id.Less(item.ItemIDHash)) {
				inTransitAhead++
			}
		}
		t.trackerMu.Unlock()

		if inTransitSelf {
			resp.Position = hotAhead + inTransitAhead
			resp.PositionExact = true
		} else {
			var coldAhead int64
			var coldExact, found bool
			var estErr error
			if t.cold != nil {
				ciStore, hasCIStore := t.cold.(coldInspectionStore)
				if hasCIStore || t.coldIdx != nil {
					t.coldGateMu.Lock()
					var hint coldqueue.ColdLocHint
					ent, _, ok, coldErr := t.lookupLiveColdItemErr(itemIDHash)
					if coldErr != nil {
						estErr = coldErr
					} else {
						// Filter against leaf-locked tombstones + coldSuperseded
						// whenever this pointer may contain unpopped dead/mutated/canceled
						// cold copies. When clean, pass nil so EstimatePositionFIFO stays O(1) exact.
						var isCanceledFn func(coldqueue.ColdItem) bool
						if coldDirty || t.tombstones.HasAny() {
							scope := item.Pointer.Scope.L4
							isCanceledFn = func(ci coldqueue.ColdItem) bool {
								return t.tombstones.IsColdItemDead(scope, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(&ci))
							}
						}
						if ok && ent.IsShallow && t.coldIdx != nil {
							coldAhead, found, estErr = t.estimateShallowFIFOPositionUnderColdGateLocked(
								ptrHash, item.ItemIDHash, item.EnqueueLSN, item.AtMS, isCanceledFn,
							)
							if found {
								coldExact = true
							}
						}
						if estErr == nil && !found && hasCIStore {
							if ok && ent.ColdLoc.Valid {
								hint = ent.ColdLoc
							}
							coldAhead, coldExact, found, estErr = ciStore.EstimatePositionFIFO(
								ctx, t.vshard, ptrHash, item.ItemIDHash, item.EnqueueLSN, hint, isCanceledFn,
							)
						}
					}
					t.coldGateMu.Unlock()
				}
			}
			if estErr != nil {
				return queue.ItemInspection{}, estErr
			}
			if found {
				resp.Position = hotAhead + inTransitAhead + coldAhead
				resp.PositionExact = coldExact
			} else {
				// Item is in cold wheel or not matched in cold FIFO: estimate behind
				// hot items and remaining cold items.
				resp.Position = hotAhead + inTransitAhead + max(int64(0), coldCount-1-inTransitAhead)
				resp.PositionExact = false
			}
		}

	case queue.ItemLocL0:
		st := t.stripeOf(item.Pointer)
		var hotAhead, coldFIFOCount, l0Ahead int64
		for attempt := 0; attempt < 4; attempt++ {
			verBefore := t.ptrOwnerSeq.Load()
			hotAhead, coldFIFOCount, l0Ahead = 0, 0, 0
			st.mu.Lock()
			ps := st.ptrs[item.Pointer]
			needColdBase := (ps == nil || !ps.coldMetaLoaded) && t.coldIdx != nil && t.coldEvictedPtrCount.Load() > 0
			if ps != nil {
				coldFIFOCount = max(int64(0), ps.coldCount-ps.coldWheelCount)
				ps.hw.ForEach(func(e hotEntry) bool {
					if hotEntryCompareKey(e, item.AtMS, item.ItemIDHash) < 0 {
						hotAhead++
						return true
					}
					return false
				})
			}
			l0Ents := t.l0.PeekForPointer(item.Pointer, 0, item.AtMS)
			for _, ent := range l0Ents {
				if ent.Entry.ItemIDHash == item.ItemIDHash {
					continue
				}
				if ent.Entry.AtMS < item.AtMS ||
					(ent.Entry.AtMS == item.AtMS && (ent.Entry.EnqueueLSN < item.EnqueueLSN ||
						(ent.Entry.EnqueueLSN == item.EnqueueLSN && ent.Entry.ItemIDHash.Less(item.ItemIDHash)))) {
					l0Ahead++
				}
			}
			st.mu.Unlock()
			if needColdBase {
				maxValid, aborted := t.coldIdxReadState()
				if meta, found, mErr := t.coldIdx.GetPointerMeta(item.Pointer.Scope.L4, item.Pointer.PointerHash(), maxValid, aborted); mErr == nil && found {
					coldFIFOCount += max(int64(0), meta.ColdCount-meta.ColdWheelCount)
				}
			}
			if t.ptrOwnerSeq.Load() == verBefore {
				break
			}
		}
		resp.Position = hotAhead + coldFIFOCount + l0Ahead
		resp.PositionExact = (coldFIFOCount == 0)
	}

	// Compute queue wait & start/finish ETA using the same rate/exec hierarchy
	// as computeBurndownLocked.
	conc := float64(max(int64(1), bucket.InProgCount))
	var execSec float64
	switch {
	case bucket.CompletionRate > 0:
		resp.EstQueueWaitSec = float64(resp.Position) / bucket.CompletionRate
		resp.ETAKnown = true
		resp.ETASource = "bucket_rate"
		switch {
		case bucket.MeanExecTimeMS > 0:
			execSec = bucket.MeanExecTimeMS / 1000.0
		case funcMeanExecMS > 0:
			execSec = funcMeanExecMS / 1000.0
		default:
			execSec = conc / bucket.CompletionRate
		}
	case bucket.MeanExecTimeMS > 0:
		execSec = bucket.MeanExecTimeMS / 1000.0
		resp.EstQueueWaitSec = (float64(resp.Position) * execSec) / conc
		resp.ETAKnown = true
		resp.ETASource = "bucket_exec_time"
	case funcCompRate > 0:
		resp.EstQueueWaitSec = float64(resp.Position) / funcCompRate
		resp.ETAKnown = true
		resp.ETASource = "function_rate"
		if funcMeanExecMS > 0 {
			execSec = funcMeanExecMS / 1000.0
		} else {
			execSec = conc / funcCompRate
		}
	case funcMeanExecMS > 0:
		execSec = funcMeanExecMS / 1000.0
		resp.EstQueueWaitSec = (float64(resp.Position) * execSec) / conc
		resp.ETAKnown = true
		resp.ETASource = "function_exec_time"
	default:
		resp.ETAKnown = false
		resp.ETASource = "unknown"
	}

	schedSec := float64(scheduledWaitMS) / 1000.0
	resp.EstStartETASec = max(schedSec, resp.EstQueueWaitSec)
	if resp.ETAKnown {
		resp.EstFinishETASec = resp.EstStartETASec + execSec
	}
	return resp, nil
}

// listEvictedPointerMetas collects all evicted Pebble 'p' records matching
// (scope, level) in canonical order using ListPointerMetaByScope (L4 fast path)
// or ListPointerMetaAll (L1..L3 and shard-wide level==0), retrying briefly on
// transient ErrColdIndexDraining before surfacing the error.
func (t *Table) listEvictedPointerMetas(scope queue.ScopePath, level uint8) ([]ColdPointerMeta, error) {
	if t.coldIdx == nil {
		return nil, nil
	}
	const maxDrainRetries = 4
	const pageLimit = 256
	for drainAttempt := 0; ; drainAttempt++ {
		maxValid, aborted := t.coldIdxReadState()
		var out []ColdPointerMeta
		var err error
		if level == queue.ScopeLevelL4 {
			var cursor coldqueue.PointerHash
			hasCursor := false
			for {
				var page []ColdPointerMeta
				var hasMore bool
				page, hasMore, err = t.coldIdx.ListPointerMetaByScope(ColdPointerListOptions{
					ScopeL4:     scope.L4,
					HasCursor:   hasCursor,
					CursorAfter: cursor,
					Limit:       pageLimit,
				}, maxValid, aborted)
				if err != nil {
					break
				}
				out = append(out, page...)
				if !hasMore || len(page) == 0 {
					break
				}
				cursor = page[len(page)-1].PointerHash
				hasCursor = true
			}
		} else {
			var cursorL4 [16]byte
			var cursorHash coldqueue.PointerHash
			hasCursor := false
			for {
				var page []ColdPointerMeta
				var hasMore bool
				page, hasMore, err = t.coldIdx.ListPointerMetaAll(ColdPointerListAllOptions{
					HasCursor:              hasCursor,
					CursorAfterScopeL4:     cursorL4,
					CursorAfterPointerHash: cursorHash,
					Limit:                  pageLimit,
					ScopeFilter:            scope,
					ScopeLevel:             level,
				}, maxValid, aborted)
				if err != nil {
					break
				}
				out = append(out, page...)
				if !hasMore || len(page) == 0 {
					break
				}
				last := page[len(page)-1]
				cursorL4 = last.Pointer.Scope.L4
				cursorHash = last.PointerHash
				hasCursor = true
			}
		}
		if err == nil {
			return out, nil
		}
		if errors.Is(err, ErrColdIndexDraining) && drainAttempt+1 < maxDrainRetries {
			runtime.Gosched()
			continue
		}
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return nil, queue.ErrClosed
		}
		return nil, err
	}
}

// ScopeStats walks the 256 stripes and merges evicted Pebble 'p' pointers.
// Callers that can handle transient ColdIndex read errors should prefer ScopeStatsErr.
func (t *Table) ScopeStats(scope queue.ScopePath, level uint8) queue.ScopeStatsResp {
	resp, _ := t.ScopeStatsErr(scope, level)
	return resp
}

// ScopeStatsErr walks the 256 stripes (locking one stripe at a time) and merges
// evicted Pebble 'p' pointers (retrying on ownership transitions) to sum queue
// accounting metrics for all active pointers matching scope at level (L1..L4).
// Returns an error instead of partial counts when evicted ColdIndex reads fail.
func (t *Table) ScopeStatsErr(scope queue.ScopePath, level uint8) (queue.ScopeStatsResp, error) {
	if !isValidScopeLevel(level) {
		return queue.ScopeStatsResp{}, nil
	}
	nowMS := t.EffectiveNowMS(t.clock.NowMS())
	// Sample ptrOwnerSeq BEFORE checking evicted/delta counts so an eviction
	// racing the fast-path decision cannot slip past verBefore.
	fastVerBefore := t.ptrOwnerSeq.Load()
	if t.coldIdx == nil || (t.coldEvictedPtrCount.Load() == 0 && t.unhydratedDeltaCount.Load() == 0) {
		var resp queue.ScopeStatsResp
		for i := range t.stripes {
			st := &t.stripes[i]
			st.mu.Lock()
			for ptr, ps := range st.ptrs {
				if !pointerMatchesScopePath(ptr, scope, level) {
					continue
				}
				if ps.backlog() == 0 && ps.inProgCount == 0 && !ps.parked {
					continue
				}
				resp.PointerCount++
				resp.InProgCount += ps.inProgCount
				resp.ColdCount += ps.coldCount
				resp.FutureCount += ps.l0Count
				if ps.parked {
					resp.ParkedCount++
				}
				if ps.hw.Len() > 0 {
					var hwReady, hwFuture int64
					ps.hw.ForEach(func(e hotEntry) bool {
						if e.AtMS <= nowMS {
							hwReady++
						} else {
							hwFuture++
						}
						return true
					})
					resp.ReadyCount += hwReady
					resp.FutureCount += hwFuture
				}
			}
			st.mu.Unlock()
		}
		if t.coldIdx == nil || t.ptrOwnerSeq.Load() == fastVerBefore {
			return resp, nil
		}
	}

	const maxOwnerRetries = 4
	var lastResp queue.ScopeStatsResp
	for attempt := 0; attempt < maxOwnerRetries; attempt++ {
		verBefore := t.ptrOwnerSeq.Load()
		type hotDelta struct {
			counted        bool
			coldMetaLoaded bool
		}
		hotSeen := make(map[queue.PointerKey]hotDelta)
		var resp queue.ScopeStatsResp
		for i := range t.stripes {
			st := &t.stripes[i]
			st.mu.Lock()
			for ptr, ps := range st.ptrs {
				if !pointerMatchesScopePath(ptr, scope, level) {
					continue
				}
				activeHot := ps.backlog() > 0 || ps.inProgCount > 0 || ps.parked
				hotSeen[ptr] = hotDelta{counted: activeHot, coldMetaLoaded: ps.coldMetaLoaded}
				if !activeHot {
					continue
				}
				resp.PointerCount++
				resp.InProgCount += ps.inProgCount
				resp.ColdCount += ps.coldCount
				resp.FutureCount += ps.l0Count
				if ps.parked {
					resp.ParkedCount++
				}
				if ps.hw.Len() > 0 {
					var hwReady, hwFuture int64
					ps.hw.ForEach(func(e hotEntry) bool {
						if e.AtMS <= nowMS {
							hwReady++
						} else {
							hwFuture++
						}
						return true
					})
					resp.ReadyCount += hwReady
					resp.FutureCount += hwFuture
				}
			}
			st.mu.Unlock()
		}

		evicted, err := t.listEvictedPointerMetas(scope, level)
		if err != nil {
			return queue.ScopeStatsResp{}, err
		}
		for _, pm := range evicted {
			if (pm.ColdCount <= 0 && !pm.Parked) || t.hasEvictedPtrCancelPending(pm.PointerHash) {
				continue
			}
			if hs, inHot := hotSeen[pm.Pointer]; inHot {
				if hs.coldMetaLoaded {
					// Already DRAM-owned.
					continue
				}
				// Combine cold base with its unhydrated DRAM delta,
				// counting the pointer ONCE.
				resp.ColdCount += pm.ColdCount
				if !hs.counted {
					resp.PointerCount++
				}
				continue
			}
			resp.PointerCount++
			resp.ColdCount += pm.ColdCount
			if pm.Parked {
				resp.ParkedCount++
			}
		}
		lastResp = resp
		if t.ptrOwnerSeq.Load() == verBefore {
			return resp, nil
		}
	}
	return lastResp, nil
}

// ListPointers walks all 256 stripes and merges evicted Pebble 'p' pointers.
// Callers that can handle transient ColdIndex read errors should prefer ListPointersErr.
func (t *Table) ListPointers(scope queue.ScopePath, level uint8) []queue.PointerSummary {
	out, _ := t.ListPointersErr(scope, level)
	return out
}

// ListPointersErr walks all 256 stripes (locking one stripe at a time, zero lock
// nesting) and merges evicted Pebble 'p' pointers (retrying on ownership
// transitions) to return summaries of ALL active live pointers matching scope
// at level (level == 0 returns all active pointers on the shard).
// Returns an error instead of partial/empty results when evicted ColdIndex reads fail.
func (t *Table) ListPointersErr(scope queue.ScopePath, level uint8) ([]queue.PointerSummary, error) {
	if level != 0 && !isValidScopeLevel(level) {
		return nil, nil
	}
	// Sample ptrOwnerSeq BEFORE checking evicted/delta counts so an eviction
	// racing the fast-path decision cannot slip past verBefore.
	fastVerBefore := t.ptrOwnerSeq.Load()
	if t.coldIdx == nil || (t.coldEvictedPtrCount.Load() == 0 && t.unhydratedDeltaCount.Load() == 0) {
		var out []queue.PointerSummary
		for i := range t.stripes {
			st := &t.stripes[i]
			st.mu.Lock()
			for ptr, ps := range st.ptrs {
				if level != 0 && !pointerMatchesScopePath(ptr, scope, level) {
					continue
				}
				if ps.backlog() == 0 && ps.inProgCount == 0 && !ps.parked {
					continue
				}
				minAt, hasMin := ps.minHotOrColdAtMS()
				if ps.l0Count > 0 {
					for _, ent := range t.l0.PeekForPointer(ptr, 0, 0) {
						if !hasMin || ent.Entry.AtMS < minAt {
							minAt = ent.Entry.AtMS
							hasMin = true
						}
					}
				}
				if ps.coldWheelCount > 0 && ps.coldWheelMinAtMS != coldqueue.EmptyWatermarkMS {
					if !hasMin || ps.coldWheelMinAtMS < minAt {
						minAt = ps.coldWheelMinAtMS
						hasMin = true
					}
				}
				var parkWake int64
				if ps.parked {
					parkWake = ps.wakeAtMS
				}
				out = append(out, queue.PointerSummary{
					Pointer:                 ptr,
					MinAtMS:                 minAt,
					HotCount:                int64(ps.hw.Len()),
					L0Count:                 ps.l0Count,
					ColdCount:               ps.coldCount,
					ColdWheelCount:          ps.coldWheelCount,
					InProgCount:             ps.inProgCount,
					ProvisionalCount:        ps.provisionalCount,
					AwaitingConfirm:         ps.provisionalCount > 0,
					ProvisionalLeaseUntilMS: ps.provisionalLeaseUntilMS,
					Parked:                  ps.parked,
					ParkWakeAtMS:            parkWake,
					Paused:                  t.scopeCtrl.IsPointerPaused(ptr),
					Sequential:              ps.sequential,
				})
			}
			st.mu.Unlock()
		}
		if t.coldIdx == nil || t.ptrOwnerSeq.Load() == fastVerBefore {
			return out, nil
		}
	}

	const maxOwnerRetries = 4
	var lastOut []queue.PointerSummary
	for attempt := 0; attempt < maxOwnerRetries; attempt++ {
		verBefore := t.ptrOwnerSeq.Load()
		type hotEntryRec struct {
			idx            int // -1 if not yet appended to out
			coldMetaLoaded bool
			hasMin         bool
		}
		var out []queue.PointerSummary
		hotIdx := make(map[queue.PointerKey]hotEntryRec)
		for i := range t.stripes {
			st := &t.stripes[i]
			st.mu.Lock()
			for ptr, ps := range st.ptrs {
				if level != 0 && !pointerMatchesScopePath(ptr, scope, level) {
					continue
				}
				activeHot := ps.backlog() > 0 || ps.inProgCount > 0 || ps.parked
				if !activeHot {
					hotIdx[ptr] = hotEntryRec{idx: -1, coldMetaLoaded: ps.coldMetaLoaded}
					continue
				}
				minAt, hasMin := ps.minHotOrColdAtMS()
				if ps.l0Count > 0 {
					for _, ent := range t.l0.PeekForPointer(ptr, 0, 0) {
						if !hasMin || ent.Entry.AtMS < minAt {
							minAt = ent.Entry.AtMS
							hasMin = true
						}
					}
				}
				if ps.coldWheelCount > 0 && ps.coldWheelMinAtMS != coldqueue.EmptyWatermarkMS {
					if !hasMin || ps.coldWheelMinAtMS < minAt {
						minAt = ps.coldWheelMinAtMS
						hasMin = true
					}
				}
				var parkWake int64
				if ps.parked {
					parkWake = ps.wakeAtMS
				}
				hotIdx[ptr] = hotEntryRec{idx: len(out), coldMetaLoaded: ps.coldMetaLoaded, hasMin: hasMin}
				out = append(out, queue.PointerSummary{
					Pointer:                 ptr,
					MinAtMS:                 minAt,
					HotCount:                int64(ps.hw.Len()),
					L0Count:                 ps.l0Count,
					ColdCount:               ps.coldCount,
					ColdWheelCount:          ps.coldWheelCount,
					InProgCount:             ps.inProgCount,
					ProvisionalCount:        ps.provisionalCount,
					AwaitingConfirm:         ps.provisionalCount > 0,
					ProvisionalLeaseUntilMS: ps.provisionalLeaseUntilMS,
					Parked:                  ps.parked,
					ParkWakeAtMS:            parkWake,
					Paused:                  t.scopeCtrl.IsPointerPaused(ptr),
					Sequential:              ps.sequential,
				})
			}
			st.mu.Unlock()
		}

		evicted, err := t.listEvictedPointerMetas(scope, level)
		if err != nil {
			return nil, err
		}
		for _, pm := range evicted {
			if (pm.ColdCount <= 0 && !pm.Parked) || t.hasEvictedPtrCancelPending(pm.PointerHash) {
				continue
			}
			coldMinAt := int64(0)
			hasColdMin := false
			if pm.ColdCount > pm.ColdWheelCount && pm.ColdFloorMS != coldqueue.EmptyWatermarkMS {
				coldMinAt = pm.ColdFloorMS
				hasColdMin = true
			}
			if pm.ColdWheelCount > 0 && pm.ColdWheelMinAtMS != coldqueue.EmptyWatermarkMS {
				if !hasColdMin || pm.ColdWheelMinAtMS < coldMinAt {
					coldMinAt = pm.ColdWheelMinAtMS
					hasColdMin = true
				}
			}
			if rec, inHot := hotIdx[pm.Pointer]; inHot {
				if rec.coldMetaLoaded {
					continue
				}
				if rec.idx >= 0 {
					s := &out[rec.idx]
					s.ColdCount += pm.ColdCount
					s.ColdWheelCount += pm.ColdWheelCount
					if hasColdMin && (!rec.hasMin || coldMinAt < s.MinAtMS) {
						s.MinAtMS = coldMinAt
					}
					if pm.Sequential {
						s.Sequential = true
					}
					continue
				}
			}
			var parkWake int64
			if pm.Parked {
				parkWake = pm.WakeAtMS
			}
			out = append(out, queue.PointerSummary{
				Pointer:        pm.Pointer,
				MinAtMS:        coldMinAt,
				ColdCount:      pm.ColdCount,
				ColdWheelCount: pm.ColdWheelCount,
				Parked:         pm.Parked,
				ParkWakeAtMS:   parkWake,
				Paused:         t.scopeCtrl.IsPointerPaused(pm.Pointer),
				Sequential:     pm.Sequential,
			})
		}
		lastOut = out
		if t.ptrOwnerSeq.Load() == verBefore {
			return out, nil
		}
	}
	return lastOut, nil
}

// scanAllEvictedReadyCandidates paginates ColdIndex.ScanReadyCandidates across
// all evicted ready scopes/pointers under a consistent (maxValid, aborted) read
// view, retrying briefly on transient ErrColdIndexDraining before surfacing
// persistent errors. Caller MUST NOT hold cmu, st.mu, or trackerMu.
func (t *Table) scanAllEvictedReadyCandidates(applyPauseFilter bool) ([]ColdReadyCandidate, error) {
	if t.coldIdx == nil {
		return nil, nil
	}
	const maxDrainRetries = 4
	var skipScope func(queue.ScopePath) bool
	if applyPauseFilter {
		skipScope = func(sc queue.ScopePath) bool {
			return t.scopeCtrl.IsPointerPaused(queue.PointerKey{Scope: sc})
		}
	}
	for drainAttempt := 0; ; drainAttempt++ {
		maxValid, aborted := t.coldIdxReadState()
		var out []ColdReadyCandidate
		opts := ColdReadyScanOptions{
			MaxScopes:           256,
			MaxPointersPerScope: math.MaxInt,
			MaxTotalPointers:    256,
			MaxPhysicalKeys:     4096,
			SkipScope:           skipScope,
		}
		var err error
		for {
			var res ColdReadyScanResult
			res, err = t.coldIdx.ScanReadyCandidates(opts, maxValid, aborted)
			if err != nil {
				break
			}
			out = append(out, res.Candidates...)
			if res.Exhausted || !res.HasNextCursor {
				break
			}
			opts.HasCursor = true
			opts.AfterMinAtMS = res.NextAfterMinAtMS
			opts.AfterScopeL4 = res.NextAfterScopeL4
			opts.HasPtrCursor = res.HasNextPtrCursor
			opts.AfterPtrMinAtMS = res.NextAfterPtrMinAtMS
			opts.AfterPointerHash = res.NextAfterPointerHash
			opts.ResumeStage = res.NextResumeStage
			opts.BeforeEpoch = res.NextBeforeEpoch
			opts.ResumeColdCount = res.NextResumeColdCount
			opts.ResumeSpillEpoch = res.NextResumeSpillEpoch
		}
		if err == nil {
			return out, nil
		}
		if errors.Is(err, ErrColdIndexDraining) && drainAttempt+1 < maxDrainRetries {
			runtime.Gosched()
			continue
		}
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return nil, queue.ErrClosed
		}
		return nil, err
	}
}

type readyHotEntryRec struct {
	idx                     int // -1 if not appended to out
	coldMetaLoaded          bool
	suppressed              bool // parked, paused, or sequential-busy in DRAM
	deltaBacklog            int64
	provisionalCount        int64
	provisionalLeaseUntilMS int64
}

func (t *Table) collectDRAMReadyAndDeltas() ([]queue.ReadyEvent, map[queue.PointerKey]readyHotEntryRec) {
	var out []queue.ReadyEvent
	hotIdx := make(map[queue.PointerKey]readyHotEntryRec)
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			paused := t.scopeCtrl.IsPointerPaused(ptr)
			seqBusy := ps.sequential && ps.inProgCount > 0
			suppressed := ps.parked || paused || seqBusy
			if ps.isReady && !suppressed && ps.canBeReady() {
				if minAt, hasMin := ps.minHotOrColdAtMS(); hasMin {
					idx := len(out)
					out = append(out, queue.ReadyEvent{
						Kind:                    queue.ReadyEventReady,
						Pointer:                 ptr,
						MinAtMS:                 minAt,
						Count:                   ps.backlog(),
						Priority:                t.scopeCtrl.ResolvePriority(ptr),
						ProvisionalCount:        ps.provisionalCount,
						AwaitingConfirm:         ps.provisionalCount > 0,
						ProvisionalLeaseUntilMS: ps.provisionalLeaseUntilMS,
					})
					hotIdx[ptr] = readyHotEntryRec{
						idx:                     idx,
						coldMetaLoaded:          ps.coldMetaLoaded,
						deltaBacklog:            ps.backlog(),
						provisionalCount:        ps.provisionalCount,
						provisionalLeaseUntilMS: ps.provisionalLeaseUntilMS,
					}
					continue
				}
			}
			// Record every DRAM-owned pointer (so evicted scan deduplicates
			// against freshly hydrated pointers) AND every unhydrated delta
			// (including parked/paused/empty-hw deltas so cold candidates merge
			// or suppress accurately).
			hotIdx[ptr] = readyHotEntryRec{
				idx:                     -1,
				coldMetaLoaded:          ps.coldMetaLoaded,
				suppressed:              suppressed,
				deltaBacklog:            ps.backlog(),
				provisionalCount:        ps.provisionalCount,
				provisionalLeaseUntilMS: ps.provisionalLeaseUntilMS,
			}
		}
		st.mu.Unlock()
	}
	return out, hotIdx
}

func (t *Table) mergeEvictedReadyCandidates(out []queue.ReadyEvent, hotIdx map[queue.PointerKey]readyHotEntryRec, evicted []ColdReadyCandidate) []queue.ReadyEvent {
	for _, cand := range evicted {
		if cand.ColdCount <= 0 || t.scopeCtrl.IsPointerPaused(cand.Pointer) || t.hasEvictedPtrCancelPending(cand.Pointer.PointerHash()) {
			continue
		}
		if rec, inHot := hotIdx[cand.Pointer]; inHot {
			if rec.coldMetaLoaded || rec.suppressed {
				continue
			}
			if rec.idx >= 0 {
				ev := &out[rec.idx]
				if cand.MinAtMS < ev.MinAtMS {
					ev.MinAtMS = cand.MinAtMS
				}
				ev.Count += cand.ColdCount
				continue
			}
			out = append(out, queue.ReadyEvent{
				Kind:                    queue.ReadyEventReady,
				Pointer:                 cand.Pointer,
				MinAtMS:                 cand.MinAtMS,
				Count:                   rec.deltaBacklog + cand.ColdCount,
				Priority:                t.scopeCtrl.ResolvePriority(cand.Pointer),
				ProvisionalCount:        rec.provisionalCount,
				AwaitingConfirm:         rec.provisionalCount > 0,
				ProvisionalLeaseUntilMS: rec.provisionalLeaseUntilMS,
			})
			continue
		}
		out = append(out, queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  cand.Pointer,
			MinAtMS:  cand.MinAtMS,
			Count:    cand.ColdCount,
			Priority: t.scopeCtrl.ResolvePriority(cand.Pointer),
		})
	}
	return out
}

// ReadyPointers returns a snapshot of all currently ready, non-parked,
// non-paused pointers across DRAM and evicted ColdIndex ready entries.
// Callers that can handle transient ColdIndex read errors should prefer ReadyPointersErr.
func (t *Table) ReadyPointers() []queue.ReadyEvent {
	out, _ := t.ReadyPointersErr()
	return out
}

// ReadyPointersErr returns a complete snapshot of all currently ready,
// non-parked, non-paused pointers merging DRAM resident pointers, unhydrated
// deltas, and evicted ColdIndex 's'/'r' ready entries under ptrOwnerSeq retry.
// Surfaces ColdIndex read errors (e.g. persistent ErrColdIndexDraining).
func (t *Table) ReadyPointersErr() ([]queue.ReadyEvent, error) {
	// Fast path: sample ptrOwnerSeq BEFORE checking evicted/delta counts so a
	// concurrent eviction racing the fast-path check cannot slip past verBefore.
	fastVerBefore := t.ptrOwnerSeq.Load()
	if t.coldIdx == nil || (t.evictedReadyPtrCount.Load() == 0 && t.unhydratedDeltaCount.Load() == 0) {
		var out []queue.ReadyEvent
		for i := range t.stripes {
			st := &t.stripes[i]
			st.mu.Lock()
			for ptr := range st.readyPtrs {
				ps := st.ptrs[ptr]
				if ps == nil || !ps.isReady || ps.parked || t.scopeCtrl.IsPointerPaused(ptr) || !ps.canBeReady() {
					continue
				}
				minAt, hasMin := ps.minHotOrColdAtMS()
				if !hasMin {
					continue
				}
				out = append(out, queue.ReadyEvent{
					Kind:                    queue.ReadyEventReady,
					Pointer:                 ptr,
					MinAtMS:                 minAt,
					Count:                   ps.backlog(),
					Priority:                t.scopeCtrl.ResolvePriority(ptr),
					ProvisionalCount:        ps.provisionalCount,
					AwaitingConfirm:         ps.provisionalCount > 0,
					ProvisionalLeaseUntilMS: ps.provisionalLeaseUntilMS,
				})
			}
			st.mu.Unlock()
		}
		if t.coldIdx == nil || t.ptrOwnerSeq.Load() == fastVerBefore {
			return out, nil
		}
	}

	const maxOwnerRetries = 4
	var lastOut []queue.ReadyEvent
	for attempt := 0; attempt < maxOwnerRetries; attempt++ {
		verBefore := t.ptrOwnerSeq.Load()
		out, hotIdx := t.collectDRAMReadyAndDeltas()
		evicted, err := t.scanAllEvictedReadyCandidates(true)
		if err != nil {
			return nil, err
		}
		out = t.mergeEvictedReadyCandidates(out, hotIdx, evicted)
		lastOut = out
		if t.ptrOwnerSeq.Load() == verBefore {
			return out, nil
		}
	}
	return lastOut, nil
}

// HasEvictedReadyPointers reports whether any ready cold-FIFO pointers are
// currently evicted to ColdIndex ('s'/'r').
func (t *Table) HasEvictedReadyPointers() bool {
	return t.coldIdx != nil && t.evictedReadyPtrCount.Load() > 0
}

// SeedEvictedReadyIntoHub probes ColdIndex ('r'/'s') for evicted ready pointers
// due at or before cutoffMS (skipping paused scopes, parked/busy DRAM deltas,
// and pending pointer cancellations) and seeds discovered entries into hub
// without overwriting earlier hot entries. Returns the number of due evicted
// candidates observed (foundDue), the number newly inserted or moved earlier
// in hub (seeded), and the earliest future evicted wake timestamp when seen.
//
// Caller MUST NOT hold cmu, st.mu, trackerMu, or hub.mu.
func (t *Table) SeedEvictedReadyIntoHub(hub *ReadyHub, cutoffMS int64, limit int) (foundDue int, seeded int, nextWakeAtMS int64, hasNextWake bool, err error) {
	if hub == nil || t.closed.Load() || t.coldIdx == nil || t.evictedReadyPtrCount.Load() == 0 {
		return 0, 0, 0, false, nil
	}
	if limit <= 0 {
		limit = 64
	}

	const maxDrainRetries = 4
	const maxProbePages = 16
	const totalPhysicalKeyBudget = 65536
	skipScope := func(sc queue.ScopePath) bool {
		return t.scopeCtrl.IsPointerPaused(queue.PointerKey{Scope: sc})
	}

	for drainAttempt := 0; ; drainAttempt++ {
		maxValid, aborted := t.coldIdxReadState()
		opts := ColdReadyScanOptions{
			HasCutoffMS:         true,
			CutoffMS:            cutoffMS,
			MaxScopes:           limit,
			MaxPointersPerScope: math.MaxInt,
			MaxTotalPointers:    limit,
			MaxPhysicalKeys:     4096,
			SkipScope:           skipScope,
		}
		var (
			discovered []queue.ReadyEvent
			scanErr    error
			wakeAt     int64
			hasWake    bool
		)
		remainingKeys := totalPhysicalKeyBudget
		for page := 0; len(discovered) < limit && remainingKeys > 0; page++ {
			if page >= maxProbePages && len(discovered) > 0 {
				break
			}
			opts.MaxPhysicalKeys = min(4096, remainingKeys)
			var res ColdReadyScanResult
			res, scanErr = t.coldIdx.ScanReadyCandidates(opts, maxValid, aborted)
			if scanErr != nil {
				break
			}
			if res.PhysicalKeysExamined > 0 {
				remainingKeys -= res.PhysicalKeysExamined
			} else {
				remainingKeys--
			}
			if res.HasNextWakeAtMS && (!hasWake || res.NextWakeAtMS < wakeAt) {
				wakeAt = res.NextWakeAtMS
				hasWake = true
			}
			for _, cand := range res.Candidates {
				if cand.ColdCount <= 0 || t.scopeCtrl.IsPointerPaused(cand.Pointer) || t.hasEvictedPtrCancelPending(cand.Pointer.PointerHash()) {
					continue
				}
				minAt := cand.MinAtMS
				count := cand.ColdCount
				suppressed := false
				alreadyLoaded := false
				st := t.stripeOf(cand.Pointer)
				st.mu.Lock()
				if ps := st.ptrs[cand.Pointer]; ps != nil {
					if ps.parked || (ps.sequential && ps.inProgCount > 0) {
						suppressed = true
					} else if ps.coldMetaLoaded {
						alreadyLoaded = true
					} else {
						count += ps.backlog()
						if hotMin, hasHot := ps.minHotOrColdAtMS(); hasHot && hotMin < minAt {
							minAt = hotMin
						}
					}
				}
				st.mu.Unlock()
				if suppressed || alreadyLoaded {
					continue
				}
				discovered = append(discovered, queue.ReadyEvent{
					Kind:     queue.ReadyEventReady,
					Pointer:  cand.Pointer,
					MinAtMS:  minAt,
					Count:    count,
					Priority: t.scopeCtrl.ResolvePriority(cand.Pointer),
					IsDelta:  true,
				})
				if len(discovered) >= limit {
					break
				}
			}
			if res.Exhausted || !res.HasNextCursor {
				break
			}
			opts.HasCursor = true
			opts.AfterMinAtMS = res.NextAfterMinAtMS
			opts.AfterScopeL4 = res.NextAfterScopeL4
			opts.HasPtrCursor = res.HasNextPtrCursor
			opts.AfterPtrMinAtMS = res.NextAfterPtrMinAtMS
			opts.AfterPointerHash = res.NextAfterPointerHash
			opts.ResumeStage = res.NextResumeStage
			opts.BeforeEpoch = res.NextBeforeEpoch
			opts.ResumeColdCount = res.NextResumeColdCount
			opts.ResumeSpillEpoch = res.NextResumeSpillEpoch
		}
		if scanErr == nil {
			n := hub.SeedColdReady(discovered)
			return len(discovered), n, wakeAt, hasWake, nil
		}
		if errors.Is(scanErr, ErrColdIndexDraining) && drainAttempt+1 < maxDrainRetries {
			runtime.Gosched()
			continue
		}
		if t.closed.Load() && errors.Is(scanErr, ErrColdIndexClosed) {
			return 0, 0, 0, false, queue.ErrClosed
		}
		return 0, 0, 0, false, scanErr
	}
}

// SyncReadyHub atomically snapshots all ready pointers (DRAM + evicted ready
// pointers) and seeds hub. Callers that need transient ColdIndex read errors
// surfaced so they can retry without clearing resync state should call
// SyncReadyHubErr.
func (t *Table) SyncReadyHub(hub *ReadyHub) {
	_ = t.SyncReadyHubErr(hub)
}

// SyncReadyHubErr atomically snapshots all ready pointers (DRAM + evicted ready
// pointers) and seeds hub while holding coldGateMu [17] -> cmu [18] so no
// concurrent Table ready-event emission can race with SyncReady clearing hub's
// ready set. ColdIndex scans execute strictly OFF QueueCommit (t.cmu). If
// scanning evicted ready pointers returns an error, SyncReadyHubErr returns
// that error without calling hub.SyncReady so existing hub entries remain intact.
//
// Lock order: QueueColdGate (17) -> QueueColdIndex (27) [off cmu], then
// QueueColdGate (17) -> QueueCommit (18) -> QueueStripe (19, released per
// stripe) and QueueColdGate (17) -> QueueCommit (18) -> QueueReady (36).
func (t *Table) SyncReadyHubErr(hub *ReadyHub) error {
	if hub == nil || t.closed.Load() {
		return nil
	}
	t.coldGateMu.Lock()
	var evicted []ColdReadyCandidate
	if !t.closed.Load() && t.coldIdx != nil && t.evictedReadyPtrCount.Load() > 0 {
		// Scan evicted ready pointers strictly OFF t.cmu (coldGateMu prevents
		// any eviction/hydration/ready-index mutation until after cmu.Lock).
		// Leave pause filtering for under t.cmu so scopeCtrl is exact.
		var err error
		evicted, err = t.scanAllEvictedReadyCandidates(false)
		if err != nil {
			t.coldGateMu.Unlock()
			return err
		}
	}
	t.cmu.Lock()
	if !t.closed.Load() {
		var events []queue.ReadyEvent
		if len(evicted) == 0 && t.unhydratedDeltaCount.Load() == 0 {
			for i := range t.stripes {
				st := &t.stripes[i]
				st.mu.Lock()
				for ptr := range st.readyPtrs {
					ps := st.ptrs[ptr]
					if ps == nil || !ps.isReady || ps.parked || t.scopeCtrl.IsPointerPaused(ptr) || !ps.canBeReady() {
						continue
					}
					minAt, hasMin := ps.minHotOrColdAtMS()
					if !hasMin {
						continue
					}
					events = append(events, queue.ReadyEvent{
						Kind:                    queue.ReadyEventReady,
						Pointer:                 ptr,
						MinAtMS:                 minAt,
						Count:                   ps.backlog(),
						Priority:                t.scopeCtrl.ResolvePriority(ptr),
						ProvisionalCount:        ps.provisionalCount,
						AwaitingConfirm:         ps.provisionalCount > 0,
						ProvisionalLeaseUntilMS: ps.provisionalLeaseUntilMS,
					})
				}
				st.mu.Unlock()
			}
		} else {
			out, hotIdx := t.collectDRAMReadyAndDeltas()
			events = t.mergeEvictedReadyCandidates(out, hotIdx, evicted)
		}
		hub.SetPriorityResolver(t.ResolvePriority)
		hub.SyncReady(events)
	}
	t.cmu.Unlock()
	t.coldGateMu.Unlock()
	return nil
}

// ItemsByGroup returns all live tracked jobs for groupID across Hot, L0,
// InProg, inTransitCold, and ColdIndex.
func (t *Table) ItemsByGroup(_ context.Context, groupID [16]byte) (queue.ItemsByGroupResp, error) {
	if t.closed.Load() {
		return queue.ItemsByGroupResp{}, queue.ErrClosed
	}

	collectTrackerAndInTransit := func() ([]queue.GroupJobSummary, map[queue.ItemKey]struct{}) {
		var seen map[queue.ItemKey]struct{}
		var items []queue.GroupJobSummary

		t.trackerMu.Lock()
		refs := t.tracker.GetGroup(groupID)
		if len(refs) > 0 {
			items = make([]queue.GroupJobSummary, 0, len(refs))
			seen = make(map[queue.ItemKey]struct{}, len(refs))
			for _, r := range refs {
				ptr, _ := t.ptrReg.Lookup(r.PointerHash)
				seen[r.ItemIDHash] = struct{}{}
				items = append(items, queue.GroupJobSummary{
					ItemIDHash:  r.ItemIDHash,
					PointerHash: r.PointerHash,
					Pointer:     ptr,
					AtMS:        r.AtMS,
					EnqueueLSN:  r.EnqueueLSN,
					InProg:      r.StateFlags&jobFlagInProg != 0,
					InL0:        r.StateFlags&jobFlagInL0 != 0,
					InCold:      false,
					ColdLoc:     coldqueue.ColdLocHint{},
				})
			}
		}
		if len(t.inTransitCold) > 0 {
			for id, it := range t.inTransitCold {
				if it.Item.GroupID != groupID {
					continue
				}
				if seen != nil {
					if _, dup := seen[id]; dup {
						continue
					}
				}
				ptrHash := it.Pointer.PointerHash()
				if t.tombstones.IsColdItemDead(it.Pointer.Scope.L4, ptrHash, groupID, id, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item)) {
					continue
				}
				if seen == nil {
					seen = make(map[queue.ItemKey]struct{})
				}
				seen[id] = struct{}{}
				items = append(items, queue.GroupJobSummary{
					ItemIDHash:  id,
					PointerHash: ptrHash,
					Pointer:     it.Pointer,
					AtMS:        it.Item.AtMS,
					EnqueueLSN:  it.Item.EnqueueLSN,
					InCold:      true,
				})
			}
		}
		t.trackerMu.Unlock()
		return items, seen
	}

	// Fast path for pure-DRAM tables (or tables that have never spilled to cold):
	// avoid coldGateMu contention when no cold/in-transit items exist.
	if t.coldIdx == nil {
		items, _ := collectTrackerAndInTransit()
		return queue.ItemsByGroupResp{GroupID: groupID, Items: items}, nil
	}
	if !t.hasEverSpilled.Load() && t.coldItemCount.Load() == 0 && t.inTransitCount.Load() == 0 {
		items, _ := collectTrackerAndInTransit()
		if !t.hasEverSpilled.Load() && t.coldItemCount.Load() == 0 && t.inTransitCount.Load() == 0 {
			return queue.ItemsByGroupResp{GroupID: groupID, Items: items}, nil
		}
	}

	// Hold QueueColdGate [17] across BOTH (tracker + inTransitCold) and ColdIndex
	// scans so concurrent refillPointerFromCold (PopFIFO -> inTransitCold ->
	// pendingIdxRetired) or spillPointerUpToLocked/spillFutureUpTo can NEVER move
	// items across the tier boundary mid-scan and under-count the group.
	// Lock order: QueueColdGate [17] -> QueueTracker [21] -> QueueColdIndex [27]
	// -> QueuePtrRegistry [28] -> QueueTombLeaf [29].
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()

	items, seen := collectTrackerAndInTransit()

	// 2. Union with live cold items from ColdIndex (only when coldItemCount > 0).
	if t.coldItemCount.Load() > 0 {
		maxValid, aborted := t.coldIdxReadState()
		coldEnts, err := t.coldIdx.ItemsByGroup(groupID, maxValid, aborted)
		if err != nil {
			return queue.ItemsByGroupResp{}, err
		}
		for _, ent := range coldEnts {
			if seen != nil {
				if _, dup := seen[ent.ItemIDHash]; dup {
					continue
				}
			}
			if t.isColdIdxEntryRetired(ent.ItemIDHash, ent.SpillEpoch, ent.MutLSN) {
				continue
			}
			ptr, hasPtr, pErr := t.resolvePointerKeyAt(ent.PointerHash, maxValid, aborted)
			if pErr != nil {
				return queue.ItemsByGroupResp{}, pErr
			}
			if !hasPtr {
				continue
			}
			if t.tombstones.IsColdItemDead(ptr.Scope.L4, ent.PointerHash, groupID, ent.ItemIDHash, ent.EnqueueLSN, ent.MutLSN) {
				continue
			}
			if seen == nil {
				seen = make(map[queue.ItemKey]struct{}, len(coldEnts))
			}
			seen[ent.ItemIDHash] = struct{}{}
			items = append(items, queue.GroupJobSummary{
				ItemIDHash:  ent.ItemIDHash,
				PointerHash: ent.PointerHash,
				Pointer:     ptr,
				AtMS:        ent.AtMS,
				EnqueueLSN:  ent.EnqueueLSN,
				InCold:      true,
				ColdLoc:     ent.ColdLoc,
			})
		}
	}

	return queue.ItemsByGroupResp{GroupID: groupID, Items: items}, nil
}

// GroupSketches returns a snapshot of the DRAM observability sketches for groupScope.
func (t *Table) GroupSketches(groupScope [16]byte) (queue.GroupSketchesSnapshot, bool) {
	return t.telemetry.GroupSketches(groupScope)
}

// ClientDeathStats returns a mergeable snapshot of per-client death metrics and
// bounded Top-K death/zombie sketches (pure DRAM, 0 NVMe/WAL).
func (t *Table) ClientDeathStats() queue.ClientDeathSnapshot {
	return t.telemetry.ClientDeathSnapshot()
}

// Stats returns exact queue accounting and resource conservation metrics.
func (t *Table) Stats() queue.QueueStats {
	cg, ci, cp, br, _ := t.tombstones.Counts()

	return queue.QueueStats{
		BacklogSize:        t.backlogSize.Load(),
		InProgCount:        t.inProgCount.Load(),
		ReadyPointerCount:  t.readyPointerCount.Load() + t.evictedReadyPtrCount.Load(),
		ParkedPointerCount: t.l0.ParkedCount(),
		HotItemCount:       t.hotItemCount.Load(),
		L0ItemCount:        t.l0ItemCount.Load(),
		ColdItemCount:      t.coldItemCount.Load(),
		AllocatedHotChunks: t.arena.AllocatedChunks(),
		AllocatedHotBytes:  t.arena.AllocatedBytes(),
		AdaptiveKHot:       t.AdaptiveKHot(),
		OverlayBytes:       t.overlayUsed.Load(),
		CommittedLSN:       t.committed.Load(),
		PersistedCommitLSN: t.persistedCommitLSN.Load(),
		AppliedLSN:         t.appliedLSN.Load(),
		CheckpointLSN:      t.checkpointLSN.Load(),
		CanceledGroups:     cg,
		CanceledItems:      ci,
		CanceledPointers:   cp,
		BulkCancelRules:    br,
		ScavengeDropped:    t.scavengeDropped.Load(),
	}
}
