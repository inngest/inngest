package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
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

// GetSingletonRunID returns the GroupID that owns the singleton lock
// (scopeL4, keyHash) across resident t.runs and ColdIndex ('l'), or (zero, false, nil)
// if not held. ColdIndex read errors are surfaced directly.
func (t *Table) GetSingletonRunID(scopeL4, keyHash [16]byte) ([16]byte, bool, error) {
	if t.closed.Load() {
		return [16]byte{}, false, queue.ErrClosed
	}
	return t.readColdSingletonWithSeqlock(scopeL4, keyHash)
}

// InspectRunErr returns the exact WAL-tracked run membership state for groupID
// across resident t.runs and ColdIndex ('t'), surfacing ColdIndex read errors.
func (t *Table) InspectRunErr(scopeL4, groupID [16]byte) (queue.InspectRunResp, error) {
	if t.closed.Load() {
		return queue.InspectRunResp{}, queue.ErrClosed
	}
	resp, _, _, err := t.inspectRunWithSeqlock(scopeL4, groupID)
	return resp, err
}

// InspectRun returns the exact WAL-tracked run membership state for groupID
// (optionally filtered by non-zero scopeL4).  it returns a zero response with
// Tracked false for a run it cannot see.  RPC handlers and finalize callers use
// InspectTrackedRun.
func (t *Table) InspectRun(scopeL4, groupID [16]byte) queue.InspectRunResp {
	resp, _ := t.InspectRunErr(scopeL4, groupID)
	return resp
}

// InspectTrackedRun returns the tracked state of groupID across resident t.runs
// and ColdIndex ('t').  it returns ErrRunNotTracked when groupID is not tracked,
// or is tracked under an L4 other than a non-zero scopeL4.  for a
// FinalizeOnEmpty run it also lists the run's live jobs in every tier, cold
// storage included.  when the run tracker does not count one of them it returns
// ErrRunTrackerUndercount and queues the run for the reconcile pass, so the
// finalize job retries and never finalizes a run that still has jobs.  a cold
// index read error is returned.
func (t *Table) InspectTrackedRun(scopeL4, groupID [16]byte) (queue.InspectRunResp, error) {
	if t.closed.Load() {
		return queue.InspectRunResp{}, queue.ErrClosed
	}
	resp, checkFOE, runScope, err := t.inspectRunWithSeqlock(scopeL4, groupID)
	if err != nil {
		return queue.InspectRunResp{}, err
	}
	if !resp.Tracked {
		return queue.InspectRunResp{}, queue.ErrRunNotTracked
	}
	if checkFOE {
		missing, uErr := t.uncountedRunJobs(groupID, runScope.L4)
		if uErr != nil {
			return queue.InspectRunResp{}, fmt.Errorf("statestore/queue: list live jobs of run %x: %w", groupID, uErr)
		}
		if len(missing) > 0 {
			t.recon.undercounts.Add(1)
			t.noteUndercountSuspect(groupID, runScope.L4)
			return queue.InspectRunResp{}, fmt.Errorf("%w: run %x has %d live jobs that the run tracker does not count", ErrRunTrackerUndercount, groupID, len(missing))
		}
	}
	resp, _, _, err = t.inspectRunWithSeqlock(scopeL4, groupID)
	if err != nil {
		return queue.InspectRunResp{}, err
	}
	if !resp.Tracked {
		return queue.InspectRunResp{}, queue.ErrRunNotTracked
	}
	return resp, nil
}

// ColdRunCounts returns the current count of evicted runs ('t') and spilled
// pending finalizes ('f'/'k') stored in ColdIndex. Uses odd/even runOwnerSeq
// retries (falling back to cmu) so concurrent eviction, hydration, or restore
// transitions never expose torn counts.
func (t *Table) ColdRunCounts() (evictedRuns, evictedPendingFinalizes int64) {
	for attempt := 0; attempt < maxRunOwnerSeqlockRetries; attempt++ {
		seq1 := t.runOwnerSeq.Load()
		if seq1&1 != 0 {
			runtime.Gosched()
			continue
		}
		er := t.evictedRunCount.Load()
		ef := t.evictedPendingFinCount.Load()
		if t.runOwnerSeq.Load() == seq1 {
			return er, ef
		}
	}
	t.cmu.Lock()
	er := t.evictedRunCount.Load()
	ef := t.evictedPendingFinCount.Load()
	t.cmu.Unlock()
	return er, ef
}

// ColdIndex returns the Table's ColdIndex backend, if configured.
func (t *Table) ColdIndex() ColdIndex {
	return t.coldIdx
}

// SingletonSnapshot returns a deterministically sorted snapshot of all active
// singleton locks and their tracked items across resident t.runs and ColdIndex
// ('t') (for tests and parity verification).
func (t *Table) SingletonSnapshot() []SingletonSnapshotEntry {
	out, _ := t.SingletonSnapshotErr()
	return out
}

// SingletonSnapshotErr returns a deterministically sorted snapshot of all
// active singleton locks across resident t.runs and ColdIndex ('t'), returning
// any ColdIndex read error instead of a partial result.
func (t *Table) SingletonSnapshotErr() ([]SingletonSnapshotEntry, error) {
	if t.coldIdx == nil {
		return t.runs.SingletonSnapshot(), nil
	}
	for attempt := 0; attempt < maxRunOwnerSeqlockRetries; attempt++ {
		seq1 := t.runOwnerSeq.Load()
		if seq1&1 != 0 {
			runtime.Gosched()
			continue
		}
		res := t.runs.SingletonSnapshot()
		if t.evictedRunCount.Load() == 0 {
			if t.runOwnerSeq.Load() == seq1 {
				return res, nil
			}
			continue
		}
		maxValid, aborted := t.coldIdxReadState()
		evicted, err := t.listAllColdRuns(maxValid, aborted)
		if err != nil {
			if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
				return nil, queue.ErrClosed
			}
			return nil, err
		}
		if t.runOwnerSeq.Load() == seq1 {
			return mergeSingletonSnapshots(res, evicted), nil
		}
	}
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	res := t.runs.SingletonSnapshot()
	if t.evictedRunCount.Load() == 0 {
		return res, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	evicted, err := t.listAllColdRuns(maxValid, aborted)
	if err != nil {
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return nil, queue.ErrClosed
		}
		return nil, err
	}
	return mergeSingletonSnapshots(res, evicted), nil
}

// RunTrackerSnapshot returns a deterministically sorted lossless snapshot of
// all tracked runs (FinalizeOnEmpty, Finalizing, and singleton locks) across
// resident t.runs and ColdIndex ('t').
func (t *Table) RunTrackerSnapshot() []RunTrackerSnapshotEntry {
	out, _ := t.RunTrackerSnapshotErr()
	return out
}

// RunTrackerSnapshotErr returns a deterministically sorted lossless snapshot of
// all tracked runs across resident t.runs and ColdIndex ('t'), returning any
// ColdIndex read error instead of a partial result.
func (t *Table) RunTrackerSnapshotErr() ([]RunTrackerSnapshotEntry, error) {
	if t.coldIdx == nil {
		return t.runs.Snapshot(), nil
	}
	for attempt := 0; attempt < maxRunOwnerSeqlockRetries; attempt++ {
		seq1 := t.runOwnerSeq.Load()
		if seq1&1 != 0 {
			runtime.Gosched()
			continue
		}
		res := t.runs.Snapshot()
		if t.evictedRunCount.Load() == 0 {
			if t.runOwnerSeq.Load() == seq1 {
				return res, nil
			}
			continue
		}
		maxValid, aborted := t.coldIdxReadState()
		evicted, err := t.listAllColdRuns(maxValid, aborted)
		if err != nil {
			if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
				return nil, queue.ErrClosed
			}
			return nil, err
		}
		if t.runOwnerSeq.Load() == seq1 {
			return mergeRunTrackerSnapshots(res, evicted), nil
		}
	}
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	res := t.runs.Snapshot()
	if t.evictedRunCount.Load() == 0 {
		return res, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	evicted, err := t.listAllColdRuns(maxValid, aborted)
	if err != nil {
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return nil, queue.ErrClosed
		}
		return nil, err
	}
	return mergeRunTrackerSnapshots(res, evicted), nil
}

// VerifySingletonInvariants verifies the run tracker's bijection, DLL,
// singleton, and reservedFinalizeBytes invariants.
func (t *Table) VerifySingletonInvariants() error {
	return t.VerifyRunTrackerInvariants()
}

// VerifyRunTrackerInvariants verifies runTracker slab/DLL/lock invariants,
// pendingFinalizeQueue bijection, evicted ColdIndex ('t'/'f'/'k') conservation
// and digest parity, finalizing-run conservation
// (finalizingRuns == hotF + l0F + inProgF + dramPendingF + coldPendingF),
// disjointness between materialized F jobs and pendingFinalizes, and exact
// finalize pool byte accounting.
func (t *Table) VerifyRunTrackerInvariants() error {
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()

	var (
		coldRuns    []ColdRunMeta
		coldPending []ColdPendingFinalize
	)
	if t.coldIdx != nil && (t.evictedRunCount.Load() > 0 || t.evictedPendingFinCount.Load() > 0) {
		maxValid, aborted := t.coldIdxReadState()
		var err error
		coldRuns, err = t.listAllColdRuns(maxValid, aborted)
		if err != nil {
			return fmt.Errorf("list cold runs: %w", err)
		}
		coldPending, err = t.listAllColdPendingFinalizes(maxValid, aborted)
		if err != nil {
			return fmt.Errorf("list cold pending finalizes: %w", err)
		}
	}

	t.cmu.Lock()
	defer t.cmu.Unlock()

	if err := t.runs.VerifyInvariants(); err != nil {
		return err
	}
	if err := t.pendingFinalizes.VerifyInvariants(); err != nil {
		return err
	}
	if got := t.ReservedFinalizeBytes(); got != 0 {
		return fmt.Errorf("reservedFinalizeBytes=%d != 0", got)
	}

	pendingList := t.pendingFinalizes.Snapshot()
	pendingSet := make(map[[16]byte]struct{}, len(pendingList))
	for _, pe := range pendingList {
		if _, dup := pendingSet[pe.GroupID]; dup {
			return fmt.Errorf("pendingFinalizes contains duplicate groupID %x", pe.GroupID)
		}
		pendingSet[pe.GroupID] = struct{}{}
	}

	var hotF, l0F, inProgF int
	minHotFinAtMS := int64(math.MaxInt64)
	matSet := make(map[[16]byte]struct{})
	for i := range t.stripes {
		st := &t.stripes[i]
		var fPtrs []queue.PointerKey
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if !queue.IsFinalizePointer(ptr) {
				continue
			}
			fPtrs = append(fPtrs, ptr)
			ps.hw.ForEach(func(e hotEntry) bool {
				if e.Flags&queue.ItemFlagFinalize != 0 {
					hotF++
					if e.AtMS < minHotFinAtMS {
						minHotFinAtMS = e.AtMS
					}
					matSet[e.GroupID] = struct{}{}
				}
				return true
			})
		}
		st.mu.Unlock()
		for _, ptr := range fPtrs {
			for _, ent := range t.l0.PeekForPointer(ptr, 0, 0) {
				if ent.Entry.Flags&queue.ItemFlagFinalize != 0 {
					l0F++
					matSet[ent.Entry.GroupID] = struct{}{}
				}
			}
		}
	}
	for _, ip := range t.inProg.Snapshot() {
		if ip.Flags&queue.ItemFlagFinalize != 0 {
			inProgF++
			matSet[ip.GroupID] = struct{}{}
		}
	}

	finRuns := make(map[[16]byte]bool) // GroupID -> PendingFinalize
	t.runs.mu.RLock()
	for gid, rIdx := range t.runs.runIdx {
		run := t.runs.runAt(rIdx)
		if run.Finalizing {
			finRuns[gid] = run.PendingFinalize
		}
	}
	t.runs.mu.RUnlock()

	for _, pe := range pendingList {
		isPend, ok := finRuns[pe.GroupID]
		if !ok {
			return fmt.Errorf("pendingFinalize entry %x does not belong to a Finalizing tracked run", pe.GroupID)
		}
		if !isPend {
			return fmt.Errorf("pendingFinalize entry %x has run.PendingFinalize=false", pe.GroupID)
		}
		if _, dup := matSet[pe.GroupID]; dup {
			return fmt.Errorf("group %x is in both materialized queue and pendingFinalizes", pe.GroupID)
		}
	}
	for gid := range matSet {
		isPend, ok := finRuns[gid]
		if !ok {
			return fmt.Errorf("materialized finalize job %x does not belong to a Finalizing tracked run", gid)
		}
		if isPend {
			return fmt.Errorf("materialized finalize job %x has run.PendingFinalize=true", gid)
		}
		if _, dup := pendingSet[gid]; dup {
			return fmt.Errorf("group %x is in both materialized queue and pendingFinalizes", gid)
		}
	}
	for gid, isPend := range finRuns {
		_, inPend := pendingSet[gid]
		_, inMat := matSet[gid]
		if isPend && !inPend {
			return fmt.Errorf("finalizing run %x has PendingFinalize=true but is missing from pendingFinalizes", gid)
		}
		if !isPend && inPend {
			return fmt.Errorf("finalizing run %x is in pendingFinalizes but has PendingFinalize=false", gid)
		}
		if !inPend && !inMat {
			return fmt.Errorf("finalizing run %x has no finalize job in hw/l0/inProg or pendingFinalizes", gid)
		}
	}

	totalF := hotF + l0F + inProgF + len(pendingList)
	if len(finRuns) != totalF {
		return fmt.Errorf("finalizingRuns=%d != hotF(%d)+l0F(%d)+inProgF(%d)+pendingF(%d)=%d",
			len(finRuns), hotF, l0F, inProgF, len(pendingList), totalF)
	}
	wantFinBytes := int64(hotF+l0F+inProgF) * finalizeArenaAllocBytes()
	if got := t.arena.FinalizeAllocatedBytes(); got != wantFinBytes {
		return fmt.Errorf("finalizePoolAllocatedBytes=%d != want=%d (hotF=%d l0F=%d inProgF=%d)",
			got, wantFinBytes, hotF, l0F, inProgF)
	}
	if got := t.hotFinCount.Load(); got != int64(hotF) {
		return fmt.Errorf("hotFinCount=%d != actual=%d", got, hotF)
	}
	if got := t.l0FinCount.Load(); got != int64(l0F) {
		return fmt.Errorf("l0FinCount=%d != actual=%d", got, l0F)
	}
	if got := t.inProgFinCount.Load(); got != int64(inProgF) {
		return fmt.Errorf("inProgFinCount=%d != actual=%d", got, inProgF)
	}
	if got := t.hotFinMinAtMS.Load(); got != minHotFinAtMS {
		return fmt.Errorf("hotFinMinAtMS=%d != actual=%d", got, minHotFinAtMS)
	}

	// Verify evicted ColdIndex ('t'/'f'/'k') conservation, disjointness, and digest parity.
	evSt := t.runs.evictedState()
	if got := t.evictedRunCount.Load(); got != evSt.RunCount {
		return fmt.Errorf("table.evictedRunCount=%d != runs.evictedRunCount=%d", got, evSt.RunCount)
	}
	if t.coldIdx != nil && (evSt.RunCount > 0 || t.evictedPendingFinCount.Load() > 0) {
		var (
			actualRuns, actualItems, actualFOE, actualUnfin, actualLocks int64
			actualDigest                                                 trackerDigest
		)
		evFinRuns := make(map[[16]byte]bool)
		evLocks := make(map[singletonLockKey][16]byte)
		for i := range coldRuns {
			m := &coldRuns[i]
			if t.runs.isTracked(m.GroupID) {
				return fmt.Errorf("run %x exists in both resident runTracker and ColdIndex", m.GroupID)
			}
			actualRuns++
			actualItems += int64(len(m.Items))
			if m.FinalizeOnEmpty {
				actualFOE++
				if !m.Finalizing {
					actualUnfin++
				} else {
					evFinRuns[m.GroupID] = m.PendingFinalize
				}
			}
			if m.HasSingleton {
				actualLocks++
				lk := singletonLockKey{ScopeL4: m.Scope.L4, KeyHash: m.SingletonKey}
				if t.runs.hasResidentLock(lk) {
					return fmt.Errorf("singleton lock (%x,%x) held in both resident and evicted runs", lk.ScopeL4, lk.KeyHash)
				}
				if prev, dup := evLocks[lk]; dup {
					return fmt.Errorf("singleton lock (%x,%x) held by two evicted runs %x and %x", lk.ScopeL4, lk.KeyHash, prev, m.GroupID)
				}
				evLocks[lk] = m.GroupID
			}
			actualDigest.add(coldRunDigest(m))
		}
		if actualRuns != evSt.RunCount ||
			actualItems != evSt.RunItemCount ||
			actualFOE != evSt.RunFOECount ||
			actualUnfin != evSt.RunUnfinalizedCount ||
			actualLocks != evSt.SingletonLockCount ||
			actualDigest.bytes() != evSt.Digest {
			return fmt.Errorf("evicted run accounting mismatch: actual(runs=%d items=%d foe=%d unfin=%d locks=%d digest=%x) != tracked(runs=%d items=%d foe=%d unfin=%d locks=%d digest=%x)",
				actualRuns, actualItems, actualFOE, actualUnfin, actualLocks, actualDigest.bytes(),
				evSt.RunCount, evSt.RunItemCount, evSt.RunFOECount, evSt.RunUnfinalizedCount, evSt.SingletonLockCount, evSt.Digest)
		}
		if int64(len(coldPending)) != t.evictedPendingFinCount.Load() {
			return fmt.Errorf("evictedPendingFinCount=%d != actual ColdIndex 'f' count=%d",
				t.evictedPendingFinCount.Load(), len(coldPending))
		}
		evPendSet := make(map[[16]byte]struct{}, len(coldPending))
		for _, pf := range coldPending {
			if _, dup := evPendSet[pf.GroupID]; dup {
				return fmt.Errorf("ColdIndex pending finalize contains duplicate groupID %x", pf.GroupID)
			}
			evPendSet[pf.GroupID] = struct{}{}
			if _, inMat := matSet[pf.GroupID]; inMat {
				return fmt.Errorf("group %x is in both materialized queue and ColdIndex pending finalize", pf.GroupID)
			}
			if _, inDRAM := pendingSet[pf.GroupID]; inDRAM {
				return fmt.Errorf("group %x is in both DRAM pendingFinalizes and ColdIndex pending finalize", pf.GroupID)
			}
			isPend, ok := evFinRuns[pf.GroupID]
			if !ok || !isPend {
				return fmt.Errorf("ColdIndex pending finalize %x lacks matching evicted Finalizing run", pf.GroupID)
			}
		}
		for gid, isPend := range evFinRuns {
			if _, ok := evPendSet[gid]; !ok || !isPend {
				return fmt.Errorf("evicted Finalizing run %x lacks matching ColdIndex pending finalize", gid)
			}
		}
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
	// a claim or a refill can move a cold item while this reader probes cold
	// storage.  the old cold copy is dead, but the item is still live.
	movedFromCold := func() bool {
		t.trackerMu.Lock()
		moved := t.tracker.HasItem(itemIDHash)
		if !moved {
			_, moved = t.inTransitCold[itemIDHash]
		}
		t.trackerMu.Unlock()
		return moved || t.inProg.WithEntry(itemIDHash, func(InProgEntry) {}) || t.pendingFinalizes.HasItemKey(itemIDHash)
	}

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
				Provisional:         false,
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
			if t.tombstones.HasAny() && t.tombstones.IsColdItemCanceled(ptr.Scope.L4, ref.PointerHash, gid, itemIDHash, ref.EnqueueLSN, ref.mutLSN()) {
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
				var pe provEntry
				var isProv bool
				if ps != nil {
					entry, found = ps.hw.GetByID(itemIDHash)
					if found {
						pe, isProv = t.prov.Get(itemIDHash)
						idB, ckB, plB, readErr = t.arena.ReadPackedItemCopy(entry.ArenaHandle, entry.EncodedLen)
					}
				}
				st.mu.Unlock()
				if found && readErr == nil {
					stored := queue.StoredItem{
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
					}
					if isProv {
						stored.InProgress = true
						stored.Location = queue.ItemLocInProg
						stored.LeaseToken = pe.LeaseToken
						stored.LeaseExpiresAtMS = pe.LeaseExpiresAtMS
						stored.ClientID = pe.clientIDString()
						stored.Provisional = true
					}
					return stored, entry.mutLSN(), nil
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

		// 3. Not tracked in Hot/L0/InProg: check inTransitCold, pendingFinalizes
		//    (while cmu is still held on escalated attempts), then ColdIndex + ColdQueueStore.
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
		if pe, ok := t.pendingFinalizes.PeekByItemKey(itemIDHash); ok {
			return queue.StoredItem{
				Pointer:    queue.FinalizePointer(pe.Scope),
				ItemID:     queue.FinalizeItemID(pe.GroupID),
				ItemIDHash: itemIDHash,
				GroupID:    pe.GroupID,
				AtMS:       pe.AtMS,
				EnqueueLSN: pe.EnqueueLSN,
				Flags:      queue.ItemFlagFinalize,
				Location:   queue.ItemLocHot,
			}, pe.EnqueueLSN, nil
		}

		// Release cmu [18] strictly BEFORE acquiring coldGateMu [17] to obey
		// lockrank (QueueColdGate [17] < QueueCommit [18]).
		unlockCMU()

		if t.coldIdx != nil {
			var (
				coldPE PendingFinalizeEntry
				coldOK bool
				pErr   error
			)
			if coldGateHeld {
				if t.evictedPendingFinCount.Load() > 0 {
					maxValid, aborted := t.coldIdxReadState()
					pf, ok, err := t.coldIdx.GetColdPendingFinalizeByItemKey(itemIDHash, maxValid, aborted)
					if err != nil {
						if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
							pErr = queue.ErrClosed
						} else {
							t.recordColdIdxErr(err)
							pErr = err
						}
					} else if ok {
						coldPE = PendingFinalizeEntry{
							GroupID:    pf.GroupID,
							Scope:      pf.Scope,
							EnqueueLSN: pf.EnqueueLSN,
							AtMS:       pf.AtMS,
						}
						coldOK = true
					}
				}
			} else {
				coldPE, coldOK, pErr = t.lookupColdPendingFinalizeByItemKeyWithSeqlock(itemIDHash)
			}
			if pErr != nil {
				return queue.StoredItem{}, 0, pErr
			}
			if coldOK {
				return queue.StoredItem{
					Pointer:    queue.FinalizePointer(coldPE.Scope),
					ItemID:     queue.FinalizeItemID(coldPE.GroupID),
					ItemIDHash: itemIDHash,
					GroupID:    coldPE.GroupID,
					AtMS:       coldPE.AtMS,
					EnqueueLSN: coldPE.EnqueueLSN,
					Flags:      queue.ItemFlagFinalize,
					Location:   queue.ItemLocHot,
				}, coldPE.EnqueueLSN, nil
			}
		}

		ent, ptr, ok, coldErr := t.lookupLiveColdItemErr(itemIDHash)
		if coldErr != nil {
			return queue.StoredItem{}, 0, coldErr
		}
		if !ok {
			// If a concurrent refill or finalize materialization/spill moved
			// the item between tiers while we probed unlocked, retry before
			// concluding ErrNotFound (attempt 4 serializes under cmu).
			if attempt < 5 && (t.hasEverSpilled.Load() || t.pendingFinalizes.Len() > 0 || t.evictedPendingFinCount.Load() > 0 || t.hotFinCount.Load() > 0 || t.inProgFinCount.Load() > 0) {
				if movedFromCold() {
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
			if attempt < 5 && movedFromCold() {
				runtime.Gosched()
				continue
			}
			return queue.StoredItem{}, 0, queue.ErrNotFound
		}
		sim.BuggifyYield("queue.get_item.before_dead_check")
		if t.tombstones.IsColdItemDead(ptr.Scope.L4, ent.PointerHash, ent.GroupID, itemIDHash, ent.EnqueueLSN, ent.MutLSN) {
			if attempt < 5 && movedFromCold() {
				unlockAll()
				runtime.Gosched()
				continue
			}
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
	//    and for FinalizePointer also collect DRAM pendingFinalizes + ColdIndex 'f'
	//    within the same odd/even runOwnerSeq + ptrOwnerSeq seqlock loop so concurrent
	//    materialization or pending-finalize spill never causes a false miss.
	st := t.stripeOf(req.Pointer)
	ptrHash := req.Pointer.PointerHash()
	isFinPtr := queue.IsFinalizePointer(req.Pointer)
	var seen map[queue.ItemKey]struct{}
	var out []queue.StoredItem
	var hasCold, hasColdWheel bool

	const pendingPageSize = 256
	trimPendingWithSeen := func(list []PendingFinalizeEntry, pendingSeen map[queue.ItemKey]struct{}, limit int) []PendingFinalizeEntry {
		if len(list) <= limit {
			return list
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].AtMS != list[j].AtMS {
				return list[i].AtMS < list[j].AtMS
			}
			ki := queue.FinalizeItemKey(list[i].GroupID)
			kj := queue.FinalizeItemKey(list[j].GroupID)
			return ki.Less(kj)
		})
		for i := limit; i < len(list); i++ {
			delete(pendingSeen, queue.FinalizeItemKey(list[i].GroupID))
		}
		clear(list[limit:])
		return list[:limit]
	}
	readHotAndL0 := func() (needColdBase bool, err error) {
		st.mu.Lock()
		ps := st.ptrs[req.Pointer]
		hasCold = ps != nil && ps.coldCount > 0
		hasColdWheel = ps != nil && ps.coldWheelCount > 0
		needColdBase = (ps == nil || !ps.coldMetaLoaded) && t.coldIdx != nil && t.coldEvictedPtrCount.Load() > 0
		var arenaReadErr error
		if ps != nil {
			hwCollected := 0
			ps.hw.ForEach(func(e hotEntry) bool {
				if req.UntilMS != 0 && e.AtMS > req.UntilMS {
					return false
				}
				if t.prov.Has(e.ItemIDHash) {
					return true
				}
				if !inRange(e.AtMS) || !afterCursor(e.AtMS, e.ItemIDHash) {
					return true
				}
				idB, ckB, plB, rErr := t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
				if rErr != nil {
					arenaReadErr = rErr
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
				idB, ckB, plB, rErr := t.arena.ReadPackedItemCopy(ent.Entry.ArenaHandle, ent.Entry.EncodedLen)
				if rErr != nil {
					arenaReadErr = rErr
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
		return needColdBase, arenaReadErr
	}
	collectDRAMPending := func(pendingOut []PendingFinalizeEntry, pendingSeen map[queue.ItemKey]struct{}) []PendingFinalizeEntry {
		if t.pendingFinalizes.Len() == 0 {
			return pendingOut
		}
		maxPages := t.pendingFinalizes.Len()/pendingPageSize + 4
		var (
			cursorGID [16]byte
			hasCursor bool
		)
		for page := 0; page < maxPages; page++ {
			entries, nextGID, hasMore := t.pendingFinalizes.SnapshotPointerPage(req.Pointer, cursorGID, hasCursor, pendingPageSize)
			for _, pe := range entries {
				if queue.FinalizePointer(pe.Scope) != req.Pointer {
					continue
				}
				fKey := queue.FinalizeItemKey(pe.GroupID)
				if _, dup := seen[fKey]; dup {
					continue
				}
				if _, dup := pendingSeen[fKey]; dup {
					continue
				}
				if !inRange(pe.AtMS) || !afterCursor(pe.AtMS, fKey) {
					continue
				}
				pendingSeen[fKey] = struct{}{}
				pendingOut = append(pendingOut, pe)
			}
			if len(pendingOut) > maxItems {
				pendingOut = trimPendingWithSeen(pendingOut, pendingSeen, maxItems)
			}
			if !hasMore {
				break
			}
			cursorGID = nextGID
			hasCursor = true
		}
		return pendingOut
	}
	collectColdPending := func(pendingOut []PendingFinalizeEntry, pendingSeen map[queue.ItemKey]struct{}, maxPhysTotal int) ([]PendingFinalizeEntry, error) {
		var zeroL4 [16]byte
		// Zero-L4 pending finalizes are never spilled to ColdIndex (they stay
		// resident in DRAM), so skip ColdIndex scope scans for zero-L4 scopes.
		if t.coldIdx == nil || t.evictedPendingFinCount.Load() == 0 || req.Pointer.Scope.L4 == zeroL4 {
			return pendingOut, nil
		}
		type peekOrderKey struct {
			atMS int64
			id   queue.ItemKey
		}
		var (
			hasCutoff    bool
			cutoffAtMS   int64
			cutoffItemID queue.ItemKey
		)
		updateCutoff := func() {
			totalCand := len(out) + len(pendingOut)
			if totalCand < maxItems {
				return
			}
			if len(out) == 0 {
				if len(pendingOut) > maxItems {
					pendingOut = trimPendingWithSeen(pendingOut, pendingSeen, maxItems)
				} else {
					sort.Slice(pendingOut, func(i, j int) bool {
						if pendingOut[i].AtMS != pendingOut[j].AtMS {
							return pendingOut[i].AtMS < pendingOut[j].AtMS
						}
						ki := queue.FinalizeItemKey(pendingOut[i].GroupID)
						kj := queue.FinalizeItemKey(pendingOut[j].GroupID)
						return ki.Less(kj)
					})
				}
				last := pendingOut[maxItems-1]
				hasCutoff = true
				cutoffAtMS = last.AtMS
				cutoffItemID = queue.FinalizeItemKey(last.GroupID)
				return
			}
			keys := make([]peekOrderKey, 0, totalCand)
			for i := range out {
				keys = append(keys, peekOrderKey{atMS: out[i].AtMS, id: out[i].ItemIDHash})
			}
			for i := range pendingOut {
				keys = append(keys, peekOrderKey{atMS: pendingOut[i].AtMS, id: queue.FinalizeItemKey(pendingOut[i].GroupID)})
			}
			sort.Slice(keys, func(i, j int) bool {
				if keys[i].atMS != keys[j].atMS {
					return keys[i].atMS < keys[j].atMS
				}
				return keys[i].id.Less(keys[j].id)
			})
			last := keys[maxItems-1]
			hasCutoff = true
			cutoffAtMS = last.atMS
			cutoffItemID = last.id
		}
		updateCutoff()

		maxValid, aborted := t.coldIdxReadState()
		var (
			hasCursor      bool
			hasAfterAtMS   bool
			afterAtMS      int64
			afterItemID    queue.ItemKey
			afterLSN       uint64
			afterGID       [16]byte
			hasEpochCursor bool
			beforeEpoch    uint64
			hasFromMS      = req.FromMS != 0
			fromMS         = req.FromMS
			hasUntilMS     = req.UntilMS != 0
			untilMS        = req.UntilMS
			coldAccepted   int
			physTotal      int
		)
		if req.HasAfterCursor {
			if !hasFromMS || req.AfterAtMS >= fromMS {
				hasCursor = true
				hasAfterAtMS = true
				afterAtMS = req.AfterAtMS
				afterItemID = req.AfterItemIDHash
				afterLSN = math.MaxUint64
				hasFromMS = false
			}
		}
		for coldAccepted < maxItems {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			pageLimit := min(pendingPageSize, (maxItems-coldAccepted)+min(len(seen), pendingPageSize))
			pagePhys := MaxColdCancelPhysicalKeys
			if maxPhysTotal > 0 {
				remPhys := maxPhysTotal - physTotal
				if remPhys <= 0 {
					break
				}
				pagePhys = min(pagePhys, remPhys)
			}
			pageHasUntil := hasUntilMS
			pageUntil := untilMS
			if hasCutoff && (!pageHasUntil || cutoffAtMS < pageUntil) {
				pageHasUntil = true
				pageUntil = cutoffAtMS
			}
			res, readErr := t.coldIdx.ListColdPendingFinalizesByScope(ColdPendingFinalizeScopeListOptions{
				Scope:           req.Pointer.Scope,
				HasCursor:       hasCursor,
				HasAfterAtMS:    hasAfterAtMS,
				AfterAtMS:       afterAtMS,
				AfterItemIDHash: afterItemID,
				AfterEnqueueLSN: afterLSN,
				AfterGroupID:    afterGID,
				HasEpochCursor:  hasEpochCursor,
				BeforeEpoch:     beforeEpoch,
				HasFromMS:       hasFromMS,
				FromMS:          fromMS,
				HasUntilMS:      pageHasUntil,
				UntilMS:         pageUntil,
				Limit:           pageLimit,
				MaxPhysicalKeys: pagePhys,
			}, maxValid, aborted)
			if readErr != nil {
				if t.closed.Load() && errors.Is(readErr, ErrColdIndexClosed) {
					return nil, queue.ErrClosed
				}
				t.recordColdIdxErr(readErr)
				return nil, readErr
			}
			physTotal += res.PhysicalKeysExamined
			exceededCutoff := false
			for _, pf := range res.Entries {
				if queue.FinalizePointer(pf.Scope) != req.Pointer {
					continue
				}
				fKey := queue.FinalizeItemKey(pf.GroupID)
				if hasCutoff && (pf.AtMS > cutoffAtMS || (pf.AtMS == cutoffAtMS && bytes.Compare(fKey[:], cutoffItemID[:]) >= 0)) {
					exceededCutoff = true
					break
				}
				if _, dup := seen[fKey]; dup {
					continue
				}
				if _, dup := pendingSeen[fKey]; dup {
					continue
				}
				if !inRange(pf.AtMS) || !afterCursor(pf.AtMS, fKey) {
					continue
				}
				pendingSeen[fKey] = struct{}{}
				pendingOut = append(pendingOut, PendingFinalizeEntry{
					GroupID:    pf.GroupID,
					Scope:      pf.Scope,
					EnqueueLSN: pf.EnqueueLSN,
					AtMS:       pf.AtMS,
				})
				coldAccepted++
			}
			if len(pendingOut) > maxItems {
				pendingOut = trimPendingWithSeen(pendingOut, pendingSeen, maxItems)
				updateCutoff()
			} else if len(out)+len(pendingOut) >= maxItems {
				updateCutoff()
			}
			if exceededCutoff || coldAccepted >= maxItems || !res.HasMore {
				break
			}
			if res.PhysicalKeysExamined == 0 && len(res.Entries) == 0 {
				break
			}
			hasCursor = res.HasNextCursor
			hasAfterAtMS = res.HasNextCursor
			afterAtMS = res.NextAfterAtMS
			afterItemID = res.NextAfterItemIDHash
			afterLSN = res.NextAfterEnqueueLSN
			afterGID = res.NextAfterGroupID
			hasEpochCursor = res.HasNextEpochCursor
			beforeEpoch = res.NextBeforeEpoch
		}
		return pendingOut, nil
	}
	appendPendingToOut := func(pendingOut []PendingFinalizeEntry, pendingSeen map[queue.ItemKey]struct{}) {
		if len(pendingOut) == 0 {
			return
		}
		if len(pendingOut) > maxItems {
			pendingOut = trimPendingWithSeen(pendingOut, pendingSeen, maxItems)
		}
		for _, pe := range pendingOut {
			fKey := queue.FinalizeItemKey(pe.GroupID)
			seen[fKey] = struct{}{}
			out = append(out, queue.StoredItem{
				Pointer:    req.Pointer,
				ItemID:     queue.FinalizeItemID(pe.GroupID),
				ItemIDHash: fKey,
				GroupID:    pe.GroupID,
				AtMS:       pe.AtMS,
				EnqueueLSN: pe.EnqueueLSN,
				Flags:      queue.ItemFlagFinalize,
				Location:   queue.ItemLocHot,
			})
		}
	}

	maxOwnerRetries := 4
	if isFinPtr {
		maxOwnerRetries = maxRunOwnerSeqlockRetries
	}
	consistent := false
	for attempt := 0; attempt < maxOwnerRetries; attempt++ {
		var runSeqBefore uint64
		if isFinPtr {
			runSeqBefore = t.runOwnerSeq.Load()
			if runSeqBefore&1 != 0 {
				runtime.Gosched()
				continue
			}
		}
		verBefore := t.ptrOwnerSeq.Load()
		if verBefore&1 != 0 {
			runtime.Gosched()
			continue
		}
		seen = make(map[queue.ItemKey]struct{})
		out = out[:0]

		needColdBase, arenaReadErr := readHotAndL0()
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
				t.recordColdIdxErr(mErr)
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
		var (
			pendingOut  []PendingFinalizeEntry
			pendingSeen map[queue.ItemKey]struct{}
		)
		if isFinPtr && (t.pendingFinalizes.Len() > 0 || t.evictedPendingFinCount.Load() > 0) {
			pendingSeen = make(map[queue.ItemKey]struct{}, min(maxItems, 64))
			pendingOut = collectDRAMPending(pendingOut, pendingSeen)
			var cErr error
			pendingOut, cErr = collectColdPending(pendingOut, pendingSeen, 0)
			if cErr != nil {
				return nil, cErr
			}
		}
		if t.ptrOwnerSeq.Load() == verBefore && (!isFinPtr || t.runOwnerSeq.Load() == runSeqBefore) {
			appendPendingToOut(pendingOut, pendingSeen)
			consistent = true
			break
		}
	}
	if !consistent && isFinPtr {
		// escalate on sustained finalize ownership contention: lock coldGateMu
		// for bounded scope-indexed ColdIndex reads (strictly OFF cmu), then
		// acquire cmu briefly for DRAM hot/L0/pendingFinalizes so no concurrent
		// materialization or spill can split the combined read.
		t.coldGateMu.Lock()
		seen = make(map[queue.ItemKey]struct{})
		out = out[:0]
		coldSeen := make(map[queue.ItemKey]struct{}, min(maxItems, 64))
		coldPending, cErr := collectColdPending(nil, coldSeen, 0)
		if cErr != nil {
			t.coldGateMu.Unlock()
			return nil, cErr
		}
		// Reset seen so DRAM hot/L0/pending entries take precedence and dedup against coldPending.
		seen = make(map[queue.ItemKey]struct{})
		pendingSeen := make(map[queue.ItemKey]struct{}, min(maxItems, 64))
		t.cmu.Lock()
		needColdBase, arenaReadErr := readHotAndL0()
		pendingOut := collectDRAMPending(nil, pendingSeen)
		t.cmu.Unlock()
		if arenaReadErr != nil {
			t.coldGateMu.Unlock()
			return nil, arenaReadErr
		}
		if needColdBase {
			maxValid, aborted := t.coldIdxReadState()
			meta, found, mErr := t.coldIdx.GetPointerMeta(req.Pointer.Scope.L4, ptrHash, maxValid, aborted)
			if mErr != nil {
				t.coldGateMu.Unlock()
				if t.closed.Load() && errors.Is(mErr, ErrColdIndexClosed) {
					return nil, queue.ErrClosed
				}
				t.recordColdIdxErr(mErr)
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
		t.coldGateMu.Unlock()
		for _, pe := range coldPending {
			fKey := queue.FinalizeItemKey(pe.GroupID)
			if _, dup := seen[fKey]; dup {
				continue
			}
			if _, dup := pendingSeen[fKey]; dup {
				continue
			}
			pendingSeen[fKey] = struct{}{}
			pendingOut = append(pendingOut, pe)
		}
		if len(pendingOut) > maxItems {
			pendingOut = trimPendingWithSeen(pendingOut, pendingSeen, maxItems)
		}
		appendPendingToOut(pendingOut, pendingSeen)
	} else if !consistent {
		// Escalate on sustained pointer ownership contention or mid-restore
		// seqlock contention.  coldGateMu serializes with RestoreFromCheckpoint and
		// cold pointer eviction/hydration strictly off cmu.
		t.coldGateMu.Lock()
		seen = make(map[queue.ItemKey]struct{})
		out = out[:0]
		needColdBase, arenaReadErr := readHotAndL0()
		if arenaReadErr != nil {
			t.coldGateMu.Unlock()
			return nil, arenaReadErr
		}
		if needColdBase {
			maxValid, aborted := t.coldIdxReadState()
			meta, found, mErr := t.coldIdx.GetPointerMeta(req.Pointer.Scope.L4, ptrHash, maxValid, aborted)
			if mErr != nil {
				t.coldGateMu.Unlock()
				if t.closed.Load() && errors.Is(mErr, ErrColdIndexClosed) {
					return nil, queue.ErrClosed
				}
				t.recordColdIdxErr(mErr)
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
		t.coldGateMu.Unlock()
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
					t.recordColdIdxErr(mErr)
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
				if err != nil {
					t.recordColdIdxErr(err)
				}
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
// ptr is empty/pruned or table closed. Callers that can handle ColdIndex read
// errors should prefer InspectBucketErr.
func (t *Table) InspectBucket(ptr queue.PointerKey) (queue.BucketInspection, bool) {
	resp, ok, err := t.InspectBucketErr(ptr)
	if err != nil {
		return queue.BucketInspection{}, false
	}
	return resp, ok
}

// InspectBucketErr returns a point-in-time diagnostic snapshot for ptr,
// surfacing any ColdIndex storage error instead of returning (zero, false).
func (t *Table) InspectBucketErr(ptr queue.PointerKey) (queue.BucketInspection, bool, error) {
	if t.closed.Load() {
		return queue.BucketInspection{}, false, nil
	}
	nowMS := t.EffectiveNowMS(t.clock.NowMS())
	funcMeanExecMS, funcCompRate := t.telemetry.FunctionRates(nowMS, ptr.Scope)
	prio := t.scopeCtrl.ResolvePriority(ptr)
	paused := t.scopeCtrl.IsPointerPaused(ptr)
	ptrHash := ptr.PointerHash()
	st := t.stripeOf(ptr)

	readOnce := func() (queue.BucketInspection, bool, error) {
		if t.closed.Load() {
			return queue.BucketInspection{}, false, nil
		}
		st.mu.Lock()
		ps := st.ptrs[ptr]
		hasHot := ps != nil
		needColdBase := (ps == nil || !ps.coldMetaLoaded) && t.coldIdx != nil && t.coldEvictedPtrCount.Load() > 0
		var entry queue.BucketRankingEntry
		if ps != nil {
			entry = t.bucketRankingEntryLocked(ps, nowMS, funcMeanExecMS, funcCompRate, bucketTopKCap)
		}
		st.mu.Unlock()

		var hasColdBase bool
		var coldMeta ColdPointerMeta
		if needColdBase && !t.hasEvictedPtrCancelPending(ptrHash) {
			maxValid, aborted := t.coldIdxReadState()
			meta, found, err := t.coldIdx.GetPointerMeta(ptr.Scope.L4, ptrHash, maxValid, aborted)
			if err != nil {
				if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
					return queue.BucketInspection{}, false, queue.ErrClosed
				}
				t.recordColdIdxErr(err)
				return queue.BucketInspection{}, false, err
			}
			if found && (meta.ColdCount > 0 || meta.Parked) {
				hasColdBase = true
				coldMeta = meta
			}
		}

		if !hasHot && !hasColdBase {
			return queue.BucketInspection{}, false, nil
		}
		if !hasHot && hasColdBase {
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
			return queue.BucketInspection{
				BucketRankingEntry: entry,
				Priority:           prio,
				Paused:             paused,
			}, true, nil
		}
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
			return queue.BucketInspection{}, false, nil
		}
		return queue.BucketInspection{
			BucketRankingEntry: entry,
			Priority:           prio,
			Paused:             paused,
		}, true, nil
	}

	const maxOwnerRetries = 4
	for attempt := 0; attempt < maxOwnerRetries; attempt++ {
		verBefore := t.ptrOwnerSeq.Load()
		if verBefore&1 != 0 {
			runtime.Gosched()
			continue
		}
		resp, ok, err := readOnce()
		if err != nil {
			return queue.BucketInspection{}, false, err
		}
		if t.ptrOwnerSeq.Load() == verBefore {
			return resp, ok, nil
		}
	}
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	return readOnce()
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
	bucket, bucketOK, bErr := t.InspectBucketErr(item.Pointer)
	if bErr != nil {
		return queue.ItemInspection{}, bErr
	}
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
					if !t.prov.Has(e.ItemIDHash) {
						ahead++
					}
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
			if verBefore&1 != 0 {
				runtime.Gosched()
				continue
			}
			hotAhead, coldCount = 0, 0
			st.mu.Lock()
			_, coldDirty = st.coldDirtyPtrs[ptrHash]
			ps := st.ptrs[item.Pointer]
			needColdBase := (ps == nil || !ps.coldMetaLoaded) && t.coldIdx != nil && t.coldEvictedPtrCount.Load() > 0
			if ps != nil {
				coldCount = ps.coldCount
				ps.hw.ForEach(func(e hotEntry) bool {
					if hotEntryCompareKey(e, item.AtMS, item.ItemIDHash) < 0 {
						if !t.prov.Has(e.ItemIDHash) {
							hotAhead++
						}
						return true
					}
					return false
				})
			}
			st.mu.Unlock()
			if needColdBase {
				maxValid, aborted := t.coldIdxReadState()
				meta, found, mErr := t.coldIdx.GetPointerMeta(item.Pointer.Scope.L4, ptrHash, maxValid, aborted)
				if mErr != nil {
					if t.closed.Load() && errors.Is(mErr, ErrColdIndexClosed) {
						return queue.ItemInspection{}, queue.ErrClosed
					}
					t.recordColdIdxErr(mErr)
					return queue.ItemInspection{}, mErr
				}
				if found {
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
			if verBefore&1 != 0 {
				runtime.Gosched()
				continue
			}
			hotAhead, coldFIFOCount, l0Ahead = 0, 0, 0
			st.mu.Lock()
			ps := st.ptrs[item.Pointer]
			needColdBase := (ps == nil || !ps.coldMetaLoaded) && t.coldIdx != nil && t.coldEvictedPtrCount.Load() > 0
			if ps != nil {
				coldFIFOCount = max(int64(0), ps.coldCount-ps.coldWheelCount)
				ps.hw.ForEach(func(e hotEntry) bool {
					if hotEntryCompareKey(e, item.AtMS, item.ItemIDHash) < 0 {
						if !t.prov.Has(e.ItemIDHash) {
							hotAhead++
						}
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
				meta, found, mErr := t.coldIdx.GetPointerMeta(item.Pointer.Scope.L4, item.Pointer.PointerHash(), maxValid, aborted)
				if mErr != nil {
					if t.closed.Load() && errors.Is(mErr, ErrColdIndexClosed) {
						return queue.ItemInspection{}, queue.ErrClosed
					}
					t.recordColdIdxErr(mErr)
					return queue.ItemInspection{}, mErr
				}
				if found {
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
		t.recordColdIdxErr(err)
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
	// Sample ptrOwnerSeq BEFORE checking evicted/delta counts so a concurrent
	// eviction or RestoreFromCheckpoint cannot slip past fastVerBefore.
	fastVerBefore := t.ptrOwnerSeq.Load()
	if fastVerBefore&1 == 0 && (t.coldIdx == nil || (t.coldEvictedPtrCount.Load() == 0 && t.unhydratedDeltaCount.Load() == 0)) {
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
				resp.InProgCount += ps.inProgCount + t.volatileProvCountLocked(ps)
				resp.ColdCount += ps.coldCount
				resp.FutureCount += ps.l0Count
				if ps.parked {
					resp.ParkedCount++
				}
				if ps.hw.Len() > 0 {
					var hwReady, hwFuture int64
					ps.hw.ForEach(func(e hotEntry) bool {
						if t.prov.Has(e.ItemIDHash) {
							return true
						}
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
		if t.ptrOwnerSeq.Load() == fastVerBefore {
			return resp, nil
		}
	}

	readOnce := func() (queue.ScopeStatsResp, error) {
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
				resp.InProgCount += ps.inProgCount + t.volatileProvCountLocked(ps)
				resp.ColdCount += ps.coldCount
				resp.FutureCount += ps.l0Count
				if ps.parked {
					resp.ParkedCount++
				}
				if ps.hw.Len() > 0 {
					var hwReady, hwFuture int64
					ps.hw.ForEach(func(e hotEntry) bool {
						if t.prov.Has(e.ItemIDHash) {
							return true
						}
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
		return resp, nil
	}

	const maxOwnerRetries = 4
	for attempt := 0; attempt < maxOwnerRetries; attempt++ {
		verBefore := t.ptrOwnerSeq.Load()
		if verBefore&1 != 0 {
			runtime.Gosched()
			continue
		}
		resp, err := readOnce()
		if err != nil {
			return queue.ScopeStatsResp{}, err
		}
		if t.ptrOwnerSeq.Load() == verBefore {
			return resp, nil
		}
	}
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	return readOnce()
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
	// Sample ptrOwnerSeq BEFORE checking evicted/delta counts so a concurrent
	// eviction or RestoreFromCheckpoint cannot slip past fastVerBefore.
	fastVerBefore := t.ptrOwnerSeq.Load()
	if fastVerBefore&1 == 0 && (t.coldIdx == nil || (t.coldEvictedPtrCount.Load() == 0 && t.unhydratedDeltaCount.Load() == 0)) {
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
				minAt, hasMin := t.minUnreservedHotOrColdAtMSLocked(ps)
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
				volProv := t.volatileProvCountLocked(ps)
				out = append(out, queue.PointerSummary{
					Pointer:                 ptr,
					MinAtMS:                 minAt,
					HotCount:                t.unreservedHotLenLocked(ps),
					L0Count:                 ps.l0Count,
					ColdCount:               ps.coldCount,
					ColdWheelCount:          ps.coldWheelCount,
					InProgCount:             ps.inProgCount + volProv,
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
		if t.ptrOwnerSeq.Load() == fastVerBefore {
			return out, nil
		}
	}

	readOnce := func() ([]queue.PointerSummary, error) {
		type hotEntryRec struct {
			idx              int // -1 if not yet appended to out
			coldMetaLoaded   bool
			cancelClearedSeq bool
			hasMin           bool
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
					hotIdx[ptr] = hotEntryRec{idx: -1, coldMetaLoaded: ps.coldMetaLoaded, cancelClearedSeq: ps.cancelClearedSeq}
					continue
				}
				minAt, hasMin := t.minUnreservedHotOrColdAtMSLocked(ps)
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
				volProv := t.volatileProvCountLocked(ps)
				hotIdx[ptr] = hotEntryRec{idx: len(out), coldMetaLoaded: ps.coldMetaLoaded, cancelClearedSeq: ps.cancelClearedSeq, hasMin: hasMin}
				out = append(out, queue.PointerSummary{
					Pointer:                 ptr,
					MinAtMS:                 minAt,
					HotCount:                t.unreservedHotLenLocked(ps),
					L0Count:                 ps.l0Count,
					ColdCount:               ps.coldCount,
					ColdWheelCount:          ps.coldWheelCount,
					InProgCount:             ps.inProgCount + volProv,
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
			seq := pm.Sequential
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
					if pm.Sequential && !rec.cancelClearedSeq {
						s.Sequential = true
					}
					continue
				}
				if rec.cancelClearedSeq {
					seq = false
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
				Sequential:     seq,
			})
		}
		return out, nil
	}

	const maxOwnerRetries = 4
	for attempt := 0; attempt < maxOwnerRetries; attempt++ {
		verBefore := t.ptrOwnerSeq.Load()
		if verBefore&1 != 0 {
			runtime.Gosched()
			continue
		}
		out, err := readOnce()
		if err != nil {
			return nil, err
		}
		if t.ptrOwnerSeq.Load() == verBefore {
			return out, nil
		}
	}
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	return readOnce()
}

// scanAllEvictedReadyCandidates paginates ColdIndex.ScanReadyCandidates across
// all evicted ready scopes/pointers under a consistent (maxValid, aborted) read
// view, retrying briefly on transient ErrColdIndexDraining before surfacing
// persistent errors.  the caller must not own cmu, st.mu, or trackerMu.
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
		t.recordColdIdxErr(err)
		return nil, err
	}
}

type readyHotEntryRec struct {
	idx                     int // -1 if not appended to out
	coldMetaLoaded          bool
	suppressed              bool // parked, paused, or sequential-busy in DRAM
	deltaBacklog            int64
	provisionalCount        int64
	awaitingConfirm         bool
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
			seqBusy := ps.sequential && (ps.inProgCount > 0 || t.volatileProvCountLocked(ps) > 0)
			suppressed := ps.parked || paused || seqBusy
			awaiting := ps.awaitingConfirmLocked()
			var leaseUntil int64
			if awaiting {
				leaseUntil = ps.provisionalLeaseUntilMS
			}
			unresBacklog := t.unreservedBacklogLocked(ps)
			if ps.isReady && !suppressed && t.canBeReadyLocked(ps) {
				if minAt, hasMin := t.minUnreservedHotOrColdAtMSLocked(ps); hasMin {
					idx := len(out)
					out = append(out, queue.ReadyEvent{
						Kind:                    queue.ReadyEventReady,
						Pointer:                 ptr,
						MinAtMS:                 minAt,
						Count:                   unresBacklog,
						Priority:                t.scopeCtrl.ResolvePriority(ptr),
						ProvisionalCount:        ps.provisionalCount,
						AwaitingConfirm:         awaiting,
						ProvisionalLeaseUntilMS: leaseUntil,
					})
					hotIdx[ptr] = readyHotEntryRec{
						idx:                     idx,
						coldMetaLoaded:          ps.coldMetaLoaded,
						deltaBacklog:            unresBacklog,
						provisionalCount:        ps.provisionalCount,
						awaitingConfirm:         awaiting,
						provisionalLeaseUntilMS: leaseUntil,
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
				deltaBacklog:            unresBacklog,
				provisionalCount:        ps.provisionalCount,
				awaitingConfirm:         awaiting,
				provisionalLeaseUntilMS: leaseUntil,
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
				AwaitingConfirm:         rec.awaitingConfirm,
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
	// concurrent eviction or RestoreFromCheckpoint cannot slip past fastVerBefore.
	fastVerBefore := t.ptrOwnerSeq.Load()
	if fastVerBefore&1 == 0 && (t.coldIdx == nil || (t.evictedReadyPtrCount.Load() == 0 && t.unhydratedDeltaCount.Load() == 0)) {
		var out []queue.ReadyEvent
		for i := range t.stripes {
			st := &t.stripes[i]
			st.mu.Lock()
			for _, ptr := range st.readyList {
				ps := st.ptrs[ptr]
				if ps == nil || !ps.isReady || ps.parked || t.scopeCtrl.IsPointerPaused(ptr) || !t.canBeReadyLocked(ps) {
					continue
				}
				minAt, hasMin := t.minUnreservedHotOrColdAtMSLocked(ps)
				if !hasMin {
					continue
				}
				awaiting := ps.awaitingConfirmLocked()
				var leaseUntil int64
				if awaiting {
					leaseUntil = ps.provisionalLeaseUntilMS
				}
				out = append(out, queue.ReadyEvent{
					Kind:                    queue.ReadyEventReady,
					Pointer:                 ptr,
					MinAtMS:                 minAt,
					Count:                   t.unreservedBacklogLocked(ps),
					Priority:                t.scopeCtrl.ResolvePriority(ptr),
					ProvisionalCount:        ps.provisionalCount,
					AwaitingConfirm:         awaiting,
					ProvisionalLeaseUntilMS: leaseUntil,
				})
			}
			st.mu.Unlock()
		}
		if t.ptrOwnerSeq.Load() == fastVerBefore {
			return out, nil
		}
	}

	readOnce := func() ([]queue.ReadyEvent, error) {
		out, hotIdx := t.collectDRAMReadyAndDeltas()
		evicted, err := t.scanAllEvictedReadyCandidates(true)
		if err != nil {
			return nil, err
		}
		return t.mergeEvictedReadyCandidates(out, hotIdx, evicted), nil
	}

	const maxOwnerRetries = 4
	for attempt := 0; attempt < maxOwnerRetries; attempt++ {
		verBefore := t.ptrOwnerSeq.Load()
		if verBefore&1 != 0 {
			runtime.Gosched()
			continue
		}
		out, err := readOnce()
		if err != nil {
			return nil, err
		}
		if t.ptrOwnerSeq.Load() == verBefore {
			return out, nil
		}
	}
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	return readOnce()
}

// HasEvictedReadyPointers reports whether any ready cold-FIFO pointers are
// currently evicted to ColdIndex ('s'/'r').
func (t *Table) HasEvictedReadyPointers() bool {
	return t.coldIdx != nil && t.evictedReadyPtrCount.Load() > 0
}

// EvictedReadyPointerCount returns the number of ready cold-FIFO pointers
// currently evicted to ColdIndex ('s'/'r').
func (t *Table) EvictedReadyPointerCount() int64 {
	return t.evictedReadyPtrCount.Load()
}

// EvictedShallowPointerCount returns the number of evicted ready pointers
// backed by ShallowFIFO ('q') rather than ODirect lanes.
func (t *Table) EvictedShallowPointerCount() int64 {
	return t.evictedShallowPtrCount.Load()
}

// OverflowProbeResult summarizes one bounded DRAM and/or ColdIndex overflow
// discovery pass into ReadyHub. Item wake hints (NextItemWakeAtMS) are subject
// to ClaimWork lookahead, whereas confirmation deadlines (NextConfirmWakeAtMS)
// are exact wall/SimClock timestamps that must never have lookahead subtracted.
type OverflowProbeResult struct {
	FoundDue            int
	Seeded              int
	NextItemWakeAtMS    int64
	HasNextItemWake     bool
	NextConfirmWakeAtMS int64
	HasNextConfirmWake  bool
	NeedsRetry          bool
	Complete            bool // the pass examined every overflowed pointer
}

func (r *OverflowProbeResult) foldItemWake(atMS int64) {
	if atMS > 0 && (!r.HasNextItemWake || atMS < r.NextItemWakeAtMS) {
		r.NextItemWakeAtMS = atMS
		r.HasNextItemWake = true
	}
}

func (r *OverflowProbeResult) foldConfirmWake(atMS int64) {
	if atMS > 0 && (!r.HasNextConfirmWake || atMS < r.NextConfirmWakeAtMS) {
		r.NextConfirmWakeAtMS = atMS
		r.HasNextConfirmWake = true
	}
}

func applyColdProbeCursorToScanOpts(opts *ColdReadyScanOptions, cur coldProbeCursor, maxValid uint64, aborted []EpochRange) {
	if !cur.hasCursor {
		return
	}
	opts.HasCursor = true
	opts.AfterMinAtMS = cur.afterMinAtMS
	opts.AfterScopeL4 = cur.afterScopeL4
	opts.HasPtrCursor = cur.hasPtrCursor
	opts.AfterPtrMinAtMS = cur.afterPtrMinAtMS
	opts.AfterPointerHash = cur.afterPointerHash

	sameView := cur.snapshotMaxValid == maxValid && slices.Equal(cur.snapshotAborted, aborted)
	if sameView {
		opts.ResumeStage = cur.resumeStage
		opts.BeforeEpoch = cur.beforeEpoch
		opts.ResumeColdCount = cur.resumeColdCount
		opts.ResumeSpillEpoch = cur.resumeSpillEpoch
		return
	}

	// MVCC view advanced since this cursor was captured: discard cached
	// intra-slot ColdCount/SpillEpoch/BeforeEpoch and re-read any unresolved
	// 'r' or 's' slot at the fresh (maxValid, aborted) view so stale partially
	// decoded records are never emitted while preserving logical rotation.
	freshBefore := maxValid + 1
	if maxValid == math.MaxUint64 {
		freshBefore = math.MaxUint64
	}
	opts.ResumeColdCount = 0
	opts.ResumeSpillEpoch = 0
	switch cur.resumeStage {
	case ColdReadyScanStageNone:
		opts.ResumeStage = ColdReadyScanStageNone
		opts.BeforeEpoch = 0
	case ColdReadyScanStageReadyScope:
		opts.HasPtrCursor = false
		opts.AfterPtrMinAtMS = 0
		opts.AfterPointerHash = coldqueue.PointerHash{}
		opts.ResumeStage = ColdReadyScanStageReadyScope
		opts.BeforeEpoch = freshBefore
	case ColdReadyScanStageReadyPtr, ColdReadyScanStagePtrHash:
		opts.HasPtrCursor = true
		opts.ResumeStage = ColdReadyScanStageReadyPtr
		opts.BeforeEpoch = freshBefore
	default:
		opts.ResumeStage = ColdReadyScanStageNone
		opts.BeforeEpoch = 0
	}
}

func coldProbeCursorFromResult(res ColdReadyScanResult, maxValid uint64, aborted []EpochRange) coldProbeCursor {
	if res.Exhausted || !res.HasNextCursor {
		return coldProbeCursor{}
	}
	return coldProbeCursor{
		hasCursor:        true,
		afterMinAtMS:     res.NextAfterMinAtMS,
		afterScopeL4:     res.NextAfterScopeL4,
		hasPtrCursor:     res.HasNextPtrCursor,
		afterPtrMinAtMS:  res.NextAfterPtrMinAtMS,
		afterPointerHash: res.NextAfterPointerHash,
		resumeStage:      res.NextResumeStage,
		beforeEpoch:      res.NextBeforeEpoch,
		resumeColdCount:  res.NextResumeColdCount,
		resumeSpillEpoch: res.NextResumeSpillEpoch,
		snapshotMaxValid: maxValid,
		snapshotAborted:  slices.Clone(aborted),
	}
}

type coldOverflowPassResult struct {
	foundDue       int
	seeded         int
	nextItemWakeAt int64
	hasItemWake    bool
	nextConfirmAt  int64
	hasConfirmWake bool
	nextCursor     coldProbeCursor
	exhausted      bool
	hitBudget      bool
	keysConsumed   int
}

func (t *Table) scanColdOverflowPass(
	hub *ReadyHub,
	nowMS int64,
	lookaheadMS int64,
	startCursor coldProbeCursor,
	targetDue int,
	perScopeQuota int,
	totalKeyBudget int,
	pageKeyBudget int,
	rotateAdmit bool,
	wakeOnFirst bool,
	maxRotAdd int,
	startSyncGen uint64,
) (coldOverflowPassResult, error) {
	var out coldOverflowPassResult
	if t.coldIdx == nil || t.evictedReadyPtrCount.Load() == 0 || targetDue <= 0 || totalKeyBudget <= 0 {
		out.exhausted = true
		return out, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	if maxValid == 0 {
		out.exhausted = true
		return out, nil
	}

	cutoffMS := nowMS + lookaheadMS
	passEvictGen := hub.OverflowEvictGen()
	passPauseGen := hub.ScopePauseGen()
	skipScope := func(sc queue.ScopePath) bool {
		return t.scopeCtrl.IsPointerPaused(queue.PointerKey{Scope: sc})
	}
	opts := ColdReadyScanOptions{
		HasCutoffMS:         true,
		CutoffMS:            cutoffMS,
		MaxPointersPerScope: math.MaxInt,
		SkipScope:           skipScope,
	}
	applyColdProbeCursorToScanOpts(&opts, startCursor, maxValid, aborted)

	var (
		discovered       []queue.ReadyEvent
		deferredEvents   []queue.ReadyEvent
		eligiblePerScope map[[16]byte]int
		eligiblePerL1    map[l1GroupKey]int
		skippedForQuota  bool
	)
	if perScopeQuota > 0 {
		eligiblePerScope = make(map[[16]byte]int)
	}
	perL1Quota := hub.MaxEntriesPerL1()
	if rotateAdmit && perL1Quota > 4 {
		perL1Quota = 4
	}
	if perL1Quota > 0 {
		eligiblePerL1 = make(map[l1GroupKey]int)
	}

	remainingKeys := totalKeyBudget
	curCursor := startCursor
	for len(discovered) < targetDue && remainingKeys > 0 {
		need := targetDue - len(discovered)
		if need > 16 {
			need = 16
		}
		opts.MaxTotalPointers = need
		opts.MaxScopes = max(need, 16)
		opts.MaxPhysicalKeys = min(pageKeyBudget, remainingKeys)

		res, scanErr := t.coldIdx.ScanReadyCandidates(opts, maxValid, aborted)
		if scanErr != nil {
			if t.closed.Load() && errors.Is(scanErr, ErrColdIndexClosed) {
				return out, queue.ErrClosed
			}
			return out, scanErr
		}

		consumed := res.PhysicalKeysExamined
		if consumed <= 0 {
			consumed = 1
		}
		remainingKeys -= consumed
		out.keysConsumed += consumed

		if res.HasNextWakeAtMS && (!out.hasItemWake || res.NextWakeAtMS < out.nextItemWakeAt) {
			out.nextItemWakeAt = res.NextWakeAtMS
			out.hasItemWake = true
		}

		for _, cand := range res.Candidates {
			if cand.ColdCount <= 0 || t.scopeCtrl.IsPointerPaused(cand.Pointer) || t.hasEvictedPtrCancelPending(cand.Pointer.PointerHash()) {
				continue
			}
			minAt := cand.MinAtMS
			count := cand.ColdCount
			suppressed := false
			alreadyLoaded := false
			var provCount int64
			var provAwaiting bool
			var provUntilMS int64
			var eventSeq uint64

			st := t.stripeOf(cand.Pointer)
			st.mu.Lock()
			if ps := st.ptrs[cand.Pointer]; ps != nil {
				if ps.parked || (ps.sequential && (ps.inProgCount > 0 || t.volatileProvCountLocked(ps) > 0)) {
					suppressed = true
				} else if ps.coldMetaLoaded {
					alreadyLoaded = true
				} else {
					count += t.unreservedBacklogLocked(ps)
					if hotMin, hasHot := t.minUnreservedHotOrColdAtMSLocked(ps); hasHot && hotMin < minAt {
						minAt = hotMin
					}
					provCount = ps.provisionalCount
					provAwaiting = ps.awaitingConfirmLocked()
					provUntilMS = ps.provisionalLeaseUntilMS
					eventSeq = ps.readyEventSeq
				}
			} else {
				eventSeq = t.readyGen.Load()
			}
			st.mu.Unlock()
			if suppressed || alreadyLoaded {
				continue
			}
			if provAwaiting && provUntilMS > nowMS {
				if !out.hasConfirmWake || provUntilMS < out.nextConfirmAt {
					out.nextConfirmAt = provUntilMS
					out.hasConfirmWake = true
				}
				deferredEvents = append(deferredEvents, queue.ReadyEvent{
					Kind:                    queue.ReadyEventReady,
					Pointer:                 cand.Pointer,
					MinAtMS:                 minAt,
					Count:                   count,
					Priority:                t.scopeCtrl.ResolvePriority(cand.Pointer),
					ProvisionalCount:        provCount,
					AwaitingConfirm:         true,
					ProvisionalLeaseUntilMS: provUntilMS,
					IsDelta:                 true,
					EventSeq:                eventSeq,
				})
				continue
			}
			if minAt > cutoffMS {
				if !out.hasItemWake || minAt < out.nextItemWakeAt {
					out.nextItemWakeAt = minAt
					out.hasItemWake = true
				}
				continue
			}
			l4 := cand.Pointer.Scope.L4
			if perScopeQuota > 0 && eligiblePerScope[l4] >= perScopeQuota {
				skippedForQuota = true
				continue
			}
			var k1 l1GroupKey
			if perL1Quota > 0 {
				k1 = effectiveL1Key(cand.Pointer.Scope)
				if eligiblePerL1[k1] >= perL1Quota {
					skippedForQuota = true
					continue
				}
			}
			if perScopeQuota > 0 {
				eligiblePerScope[l4]++
			}
			if perL1Quota > 0 {
				eligiblePerL1[k1]++
			}
			discovered = append(discovered, queue.ReadyEvent{
				Kind:     queue.ReadyEventReady,
				Pointer:  cand.Pointer,
				MinAtMS:  minAt,
				Count:    count,
				Priority: t.scopeCtrl.ResolvePriority(cand.Pointer),
				IsDelta:  true,
				EventSeq: eventSeq,
			})
		}

		if res.Exhausted || !res.HasNextCursor {
			out.exhausted = !skippedForQuota
			curCursor = coldProbeCursor{}
			break
		}

		curCursor = coldProbeCursorFromResult(res, maxValid, aborted)
		if perScopeQuota > 0 && curCursor.hasPtrCursor && eligiblePerScope[curCursor.afterScopeL4] >= perScopeQuota {
			// Advance past the remainder of this scope once perScopeQuota
			// eligible pointers have been accepted from it.
			skippedForQuota = true
			curCursor.hasPtrCursor = false
			curCursor.afterPtrMinAtMS = 0
			curCursor.afterPointerHash = coldqueue.PointerHash{}
			curCursor.resumeStage = ColdReadyScanStageNone
			curCursor.beforeEpoch = 0
			curCursor.resumeColdCount = 0
			curCursor.resumeSpillEpoch = 0
		}

		if len(discovered) >= targetDue {
			break
		}
		if remainingKeys <= 0 {
			out.hitBudget = true
			break
		}

		opts.HasCursor = curCursor.hasCursor
		opts.AfterMinAtMS = curCursor.afterMinAtMS
		opts.AfterScopeL4 = curCursor.afterScopeL4
		opts.HasPtrCursor = curCursor.hasPtrCursor
		opts.AfterPtrMinAtMS = curCursor.afterPtrMinAtMS
		opts.AfterPointerHash = curCursor.afterPointerHash
		opts.ResumeStage = curCursor.resumeStage
		opts.BeforeEpoch = curCursor.beforeEpoch
		opts.ResumeColdCount = curCursor.resumeColdCount
		opts.ResumeSpillEpoch = curCursor.resumeSpillEpoch
	}

	out.nextCursor = curCursor
	if len(deferredEvents) > 0 {
		hub.seedOverflowReadyGuarded(deferredEvents, seedOverflowGuard{
			cutoffMS:      cutoffMS,
			checkEvictGen: true,
			startEvictGen: passEvictGen,
			checkPauseGen: true,
			startPauseGen: passPauseGen,
			checkSyncGen:  true,
			startSyncGen:  startSyncGen,
		})
	}
	if len(discovered) > 0 {
		seeded := hub.seedOverflowReadyGuarded(discovered, seedOverflowGuard{
			rotateAdmit:   rotateAdmit,
			wakeOnFirst:   wakeOnFirst,
			cutoffMS:      cutoffMS,
			maxRotAdd:     maxRotAdd,
			checkPauseGen: true,
			startPauseGen: passPauseGen,
			checkSyncGen:  true,
			startSyncGen:  startSyncGen,
		})
		if hub.ScopePauseGen() == passPauseGen && hub.SyncGen() == startSyncGen {
			out.foundDue = len(discovered)
			out.seeded = seeded
		} else {
			out.exhausted = false
			out.hitBudget = true
		}
	} else if hub.ScopePauseGen() != passPauseGen || hub.SyncGen() != startSyncGen {
		out.exhausted = false
		out.hitBudget = true
	}
	return out, nil
}

// ProbeOverflowIntoHub performs a bounded, resumable discovery pass over
// overflowed resident DRAM ready lists (st.readyList) and evicted ColdIndex
// ready entries ('r'/'s'), recovering authoritative AwaitingConfirm and
// ProvisionalLeaseUntilMS state from Table and seeding due candidates into hub.
//
// Item eligibility uses cutoffMS = nowMS + lookaheadMS, while provisional
// lease deferral compares provisionalLeaseUntilMS strictly against nowMS so
// expired-but-unscavenged provisional leases are rediscovered as claimable.
//
// When rotate is true (active-claim probing), runs a small anchor pass from
// the earliest cold scopes followed by rotating cold and DRAM passes that split
// the bounded rotation queue fairly between DRAM overflow and evicted cold
// scopes. When rotate is false (pre-park / external probing), scans for
// earliest due work and reports exact item vs. confirmation wake hints plus
// NeedsRetry when budgets ran out before finding due items or a transient
// ColdIndex read error occurred.
//
// the caller must not own cmu, st.mu, trackerMu, or hub.mu.
func (t *Table) ProbeOverflowIntoHub(hub *ReadyHub, nowMS, lookaheadMS int64, rotate bool) (OverflowProbeResult, error) {
	var out OverflowProbeResult
	if hub == nil || t.closed.Load() || hub.IsClosed() || hub.IsResyncing() {
		return out, nil
	}

	cutoffMS := nowMS + lookaheadMS
	maxEntries := hub.MaxEntries()
	maxPerScope := hub.MaxEntriesPerScope()
	maxPerL1 := hub.MaxEntriesPerL1()
	perScopeQuota := 4
	if maxPerScope > 0 && maxPerScope < perScopeQuota {
		perScopeQuota = maxPerScope
	}
	perL1Quota := 0
	if maxPerL1 > 0 {
		perL1Quota = maxPerL1
		if rotate && perL1Quota > 4 {
			perL1Quota = 4
		}
	}
	targetDue := 64
	if maxEntries > 0 {
		if rotate {
			targetDue = min(max(maxEntries/2, 1), 16)
		} else {
			targetDue = min(max(maxEntries, 8), 64)
		}
	} else if rotate {
		targetDue = 16
	}

	cursorSnap := hub.takeProbeCursorSnapshot()
	dramCur, coldCur, startEvictGen := cursorSnap.dramCursor, cursorSnap.coldCursor, cursorSnap.evictGen
	startSyncGen, startCursorGen := cursorSnap.syncGen, cursorSnap.cursorGen
	var (
		dramScanned    bool
		dramExhausted  bool
		dramComplete   = true
		dramNeedsRetry bool
		nextDRAMCur    = dramCur

		coldScanned    bool
		coldExhausted  bool
		coldNeedsRetry bool
		nextColdCur    = coldCur
		coldReadErr    error
	)

	runDRAMScan := func(maxRot int) {
		if !hub.IsDRAMOverflowed() {
			return
		}
		dramScanned = true
		startRemoveGen := t.readyRemoveGen.Load()
		dramPassEvictGen := hub.OverflowEvictGen()
		dramPassPauseGen := hub.ScopePauseGen()
		const perStripeSlice = 64
		maxDRAMExamined := 256
		if maxEntries > 0 {
			maxDRAMExamined = max(maxEntries*4, 128)
		}
		startS := dramCur.stripe
		startOff := dramCur.offset
		if startS < 0 || startS >= len(t.stripes) {
			startS = 0
			startOff = 0
		}
		startedFromZero := startS == 0 && startOff == 0
		curS := startS
		curOff := startOff
		examined := 0
		stripesCompleted := 0
		wrappingTail := startOff > 0
		dramSkippedAny := false
		dramSkippedForQuota := false
		finishedAllStripes := false
		var dramDue []queue.ReadyEvent
		var dramDeferred []queue.ReadyEvent
		var dramScopeCount map[[16]byte]int
		if rotate {
			dramScopeCount = make(map[[16]byte]int)
		}
		var dramL1Count map[l1GroupKey]int
		if perL1Quota > 0 {
			dramL1Count = make(map[l1GroupKey]int)
		}

		for examined < maxDRAMExamined && len(dramDue) < targetDue {
			st := &t.stripes[curS]
			st.mu.Lock()
			limit := len(st.readyList)
			if wrappingTail && stripesCompleted == len(t.stripes) && startOff < limit {
				limit = startOff
			}
			if curOff >= limit {
				st.mu.Unlock()
				curOff = 0
				stripesCompleted++
				if (!wrappingTail && stripesCompleted >= len(t.stripes)) || (wrappingTail && stripesCompleted > len(t.stripes)) {
					finishedAllStripes = true
					curS = 0
					curOff = 0
					break
				}
				curS = (curS + 1) % len(t.stripes)
				continue
			}

			end := min(limit, curOff+perStripeSlice)
			if remain := maxDRAMExamined - examined; end-curOff > remain {
				end = curOff + remain
			}
			brokeForTarget := false
			for i := curOff; i < end; i++ {
				ptr := st.readyList[i]
				examined++
				ps := st.ptrs[ptr]
				if ps == nil || !ps.isReady || ps.parked || t.scopeCtrl.IsPointerPaused(ptr) || !t.canBeReadyLocked(ps) {
					continue
				}
				minAt, hasMin := t.minUnreservedHotOrColdAtMSLocked(ps)
				if !hasMin {
					continue
				}
				if ps.awaitingConfirmLocked() && ps.provisionalLeaseUntilMS > nowMS {
					dramSkippedAny = true
					out.foldConfirmWake(ps.provisionalLeaseUntilMS)
					dramDeferred = append(dramDeferred, queue.ReadyEvent{
						Kind:                    queue.ReadyEventReady,
						Pointer:                 ptr,
						MinAtMS:                 minAt,
						Count:                   t.unreservedBacklogLocked(ps),
						Priority:                t.scopeCtrl.ResolvePriority(ptr),
						ProvisionalCount:        ps.provisionalCount,
						AwaitingConfirm:         true,
						ProvisionalLeaseUntilMS: ps.provisionalLeaseUntilMS,
						EventSeq:                ps.readyEventSeq,
					})
					continue
				}
				if minAt > cutoffMS {
					dramSkippedAny = true
					out.foldItemWake(minAt)
					continue
				}
				if rotate {
					l4 := ptr.Scope.L4
					if dramScopeCount[l4] >= perScopeQuota {
						dramSkippedAny = true
						dramSkippedForQuota = true
						continue
					}
				}
				if perL1Quota > 0 {
					k1 := effectiveL1Key(ptr.Scope)
					if dramL1Count[k1] >= perL1Quota {
						dramSkippedAny = true
						dramSkippedForQuota = true
						continue
					}
					dramL1Count[k1]++
				}
				if rotate {
					dramScopeCount[ptr.Scope.L4]++
				}
				dramDue = append(dramDue, queue.ReadyEvent{
					Kind:     queue.ReadyEventReady,
					Pointer:  ptr,
					MinAtMS:  minAt,
					Count:    t.unreservedBacklogLocked(ps),
					Priority: t.scopeCtrl.ResolvePriority(ptr),
					EventSeq: ps.readyEventSeq,
				})
				if len(dramDue) >= targetDue {
					curOff = i + 1
					brokeForTarget = true
					if curOff < limit {
						dramSkippedAny = true
					}
					break
				}
			}
			if !brokeForTarget {
				curOff = end
			}
			finishedSlice := curOff >= limit
			st.mu.Unlock()

			if finishedSlice {
				curOff = 0
				stripesCompleted++
				if (!wrappingTail && stripesCompleted >= len(t.stripes)) || (wrappingTail && stripesCompleted > len(t.stripes)) {
					finishedAllStripes = true
					curS = 0
					curOff = 0
					break
				}
				curS = (curS + 1) % len(t.stripes)
			}
			if brokeForTarget {
				break
			}
		}
		dramComplete = finishedAllStripes && !dramSkippedForQuota
		if !finishedAllStripes {
			dramSkippedAny = true
			if len(dramDue) == 0 && examined >= maxDRAMExamined {
				dramNeedsRetry = true
			}
		}
		nextDRAMCur = dramProbeCursor{stripe: curS, offset: curOff}

		if len(dramDeferred) > 0 {
			hub.seedOverflowReadyGuarded(dramDeferred, seedOverflowGuard{
				cutoffMS:      cutoffMS,
				checkEvictGen: true,
				startEvictGen: dramPassEvictGen,
				checkPauseGen: true,
				startPauseGen: dramPassPauseGen,
				checkSyncGen:  true,
				startSyncGen:  startSyncGen,
			})
		}
		if len(dramDue) > 0 {
			seeded := hub.seedOverflowReadyGuarded(dramDue, seedOverflowGuard{
				rotateAdmit:   rotate,
				wakeOnFirst:   rotate,
				cutoffMS:      cutoffMS,
				maxRotAdd:     maxRot,
				checkPauseGen: true,
				startPauseGen: dramPassPauseGen,
				checkSyncGen:  true,
				startSyncGen:  startSyncGen,
			})
			if hub.ScopePauseGen() == dramPassPauseGen && hub.SyncGen() == startSyncGen {
				out.FoundDue += len(dramDue)
				out.Seeded += seeded
				if !finishedAllStripes && seeded == 0 {
					dramNeedsRetry = true
				}
			} else {
				dramNeedsRetry = true
			}
		}
		pauseClean := hub.ScopePauseGen() == dramPassPauseGen && hub.SyncGen() == startSyncGen
		if !pauseClean {
			dramNeedsRetry = true
		}
		dramExhausted = startedFromZero && finishedAllStripes && !dramSkippedAny && t.readyRemoveGen.Load() == startRemoveGen && pauseClean
	}

	runColdScan := func(maxRot int) {
		if !t.HasEvictedReadyPointers() {
			return
		}
		coldScanned = true
		totalKeyBudget := 65536
		pageKeyBudget := 4096
		if override := int(t.coldProbePhysicalKeyBudget.Load()); override > 0 {
			totalKeyBudget = override
			pageKeyBudget = min(pageKeyBudget, override)
		}

		if rotate {
			// Anchor pass: admit earliest-due evicted work by timestamp order.
			anchorKeys := min(totalKeyBudget/4, 4096)
			if anchorKeys < 1 {
				anchorKeys = 1
			}
			anchorRes, aErr := t.scanColdOverflowPass(
				hub, nowMS, lookaheadMS, coldProbeCursor{}, min(4, targetDue), min(2, perScopeQuota),
				anchorKeys, min(pageKeyBudget, anchorKeys), false, true, 0, startSyncGen,
			)
			if aErr != nil {
				coldReadErr = aErr
				return
			}
			out.FoundDue += anchorRes.foundDue
			out.Seeded += anchorRes.seeded
			if anchorRes.hasItemWake {
				out.foldItemWake(anchorRes.nextItemWakeAt)
			}
			if anchorRes.hasConfirmWake {
				out.foldConfirmWake(anchorRes.nextConfirmAt)
			}
			remKeys := totalKeyBudget - anchorRes.keysConsumed
			if remKeys < 1 {
				remKeys = 1
			}
			// Rotating pass: resume from persistent coldCursor and give
			// discovered due pointers rotation dispatch turns.
			rotRes, rErr := t.scanColdOverflowPass(
				hub, nowMS, lookaheadMS, coldCur, targetDue, perScopeQuota,
				remKeys, min(pageKeyBudget, remKeys), true, true, maxRot, startSyncGen,
			)
			if rErr != nil {
				coldReadErr = rErr
				return
			}
			out.FoundDue += rotRes.foundDue
			out.Seeded += rotRes.seeded
			if rotRes.hasItemWake {
				out.foldItemWake(rotRes.nextItemWakeAt)
			}
			if rotRes.hasConfirmWake {
				out.foldConfirmWake(rotRes.nextConfirmAt)
			}
			nextColdCur = rotRes.nextCursor
			coldExhausted = rotRes.exhausted && !coldCur.hasCursor
			return
		}

		// Pre-park / external probe: resume saved cursor (to make forward
		// progress past budget-exhausting tombstones) and wrap to the
		// beginning of 'r' if we started mid-way and reached exhaustion
		// with zero due pointers found.
		startedMidway := coldCur.hasCursor
		pass1, pErr := t.scanColdOverflowPass(
			hub, nowMS, lookaheadMS, coldCur, targetDue, 0,
			totalKeyBudget, pageKeyBudget, false, false, 0, startSyncGen,
		)
		if pErr != nil {
			coldReadErr = pErr
			return
		}
		out.FoundDue += pass1.foundDue
		out.Seeded += pass1.seeded
		if pass1.hasItemWake {
			out.foldItemWake(pass1.nextItemWakeAt)
		}
		if pass1.hasConfirmWake {
			out.foldConfirmWake(pass1.nextConfirmAt)
		}
		nextColdCur = pass1.nextCursor
		coldExhausted = pass1.exhausted && !startedMidway
		if (pass1.hitBudget || (!pass1.exhausted && pass1.nextCursor.hasCursor)) && pass1.seeded == 0 {
			coldNeedsRetry = true
		} else if startedMidway && !pass1.nextCursor.hasCursor && pass1.seeded == 0 {
			remKeys := totalKeyBudget - pass1.keysConsumed
			if remKeys <= 0 {
				nextColdCur = coldProbeCursor{}
				coldNeedsRetry = true
			} else {
				pass2, p2Err := t.scanColdOverflowPass(
					hub, nowMS, lookaheadMS, coldProbeCursor{}, targetDue, 0,
					remKeys, min(pageKeyBudget, remKeys), false, false, 0, startSyncGen,
				)
				if p2Err != nil {
					coldReadErr = p2Err
					return
				}
				out.FoundDue += pass2.foundDue
				out.Seeded += pass2.seeded
				if pass2.hasItemWake {
					out.foldItemWake(pass2.nextItemWakeAt)
				}
				if pass2.hasConfirmWake {
					out.foldConfirmWake(pass2.nextConfirmAt)
				}
				nextColdCur = pass2.nextCursor
				coldExhausted = pass2.exhausted
				if (pass2.hitBudget || !pass2.exhausted) && pass2.seeded == 0 {
					coldNeedsRetry = true
				}
			}
		} else if !pass1.exhausted && pass1.seeded == 0 {
			coldNeedsRetry = true
		}
	}

	rotCap := hub.RotationQueueCap()
	hasDRAM := hub.IsDRAMOverflowed()
	hasCold := t.HasEvictedReadyPointers()
	if rotate && hasDRAM && hasCold {
		// Split the bounded rotation queue fairly between DRAM overflow and
		// evicted cold scopes, alternating which side gets first turn so
		// neither hot DRAM nor cold scopes can saturate the rotation queue.
		half := max(1, rotCap/2)
		if hub.nextRotationProbeTurn()%2 == 0 {
			runColdScan(half)
			if coldReadErr != nil && isTerminalPromoteError(coldReadErr) {
				return out, coldReadErr
			}
			runDRAMScan(rotCap)
		} else {
			runDRAMScan(half)
			runColdScan(rotCap)
		}
	} else {
		runDRAMScan(rotCap)
		runColdScan(rotCap)
	}

	residentReadyCount := t.readyPointerCount.Load()
	if coldReadErr != nil {
		if isTerminalPromoteError(coldReadErr) {
			return out, coldReadErr
		}
		// Persist any DRAM cursor progress without clobbering coldCursor.
		hub.commitProbeCursors(nextDRAMCur, dramScanned, dramExhausted, residentReadyCount, coldCur, false, false, startEvictGen, true, startSyncGen, true, startCursorGen)
		out.NeedsRetry = out.Seeded == 0
		return out, coldReadErr
	}

	hub.commitProbeCursors(nextDRAMCur, dramScanned, dramExhausted, residentReadyCount, nextColdCur, coldScanned, coldExhausted, startEvictGen, true, startSyncGen, true, startCursorGen)
	out.NeedsRetry = out.Seeded == 0 && (dramNeedsRetry || coldNeedsRetry)
	out.Complete = dramComplete && !dramNeedsRetry && (!coldScanned || coldExhausted)
	return out, nil
}

// SeedEvictedReadyIntoHub probes ColdIndex ('r'/'s') for evicted ready pointers
// due at or before cutoffMS (skipping paused scopes, parked/busy DRAM deltas,
// and pending pointer cancellations) and seeds discovered entries into hub
// without overwriting earlier hot entries. Returns the number of due evicted
// candidates observed (foundDue), the number newly inserted or moved earlier
// in hub (seeded), and the earliest future evicted wake timestamp when seen.
//
// the caller must not own cmu, st.mu, trackerMu, or hub.mu.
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

	nowMS := t.EffectiveNowMS(t.clock.NowMS())
	for drainAttempt := 0; ; drainAttempt++ {
		passEvictGen := hub.OverflowEvictGen()
		passPauseGen := hub.ScopePauseGen()
		passSyncGen := hub.SyncGen()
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
			discovered     []queue.ReadyEvent
			deferredEvents []queue.ReadyEvent
			scanErr        error
			wakeAt         int64
			hasWake        bool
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
				var provCount int64
				var provAwaiting bool
				var provUntilMS int64
				var eventSeq uint64
				st := t.stripeOf(cand.Pointer)
				st.mu.Lock()
				if ps := st.ptrs[cand.Pointer]; ps != nil {
					if ps.parked || (ps.sequential && (ps.inProgCount > 0 || t.volatileProvCountLocked(ps) > 0)) {
						suppressed = true
					} else if ps.coldMetaLoaded {
						alreadyLoaded = true
					} else {
						count += t.unreservedBacklogLocked(ps)
						if hotMin, hasHot := t.minUnreservedHotOrColdAtMSLocked(ps); hasHot && hotMin < minAt {
							minAt = hotMin
						}
						provCount = ps.provisionalCount
						provAwaiting = ps.awaitingConfirmLocked()
						provUntilMS = ps.provisionalLeaseUntilMS
						eventSeq = ps.readyEventSeq
					}
				} else {
					eventSeq = t.readyGen.Load()
				}
				st.mu.Unlock()
				if suppressed || alreadyLoaded {
					continue
				}
				if provAwaiting && provUntilMS > nowMS {
					deferredEvents = append(deferredEvents, queue.ReadyEvent{
						Kind:                    queue.ReadyEventReady,
						Pointer:                 cand.Pointer,
						MinAtMS:                 minAt,
						Count:                   count,
						Priority:                t.scopeCtrl.ResolvePriority(cand.Pointer),
						ProvisionalCount:        provCount,
						AwaitingConfirm:         true,
						ProvisionalLeaseUntilMS: provUntilMS,
						IsDelta:                 true,
						EventSeq:                eventSeq,
					})
					continue
				}
				discovered = append(discovered, queue.ReadyEvent{
					Kind:     queue.ReadyEventReady,
					Pointer:  cand.Pointer,
					MinAtMS:  minAt,
					Count:    count,
					Priority: t.scopeCtrl.ResolvePriority(cand.Pointer),
					IsDelta:  true,
					EventSeq: eventSeq,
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
			if len(deferredEvents) > 0 {
				hub.seedOverflowReadyGuarded(deferredEvents, seedOverflowGuard{
					cutoffMS:      cutoffMS,
					checkEvictGen: true,
					startEvictGen: passEvictGen,
					checkPauseGen: true,
					startPauseGen: passPauseGen,
					checkSyncGen:  true,
					startSyncGen:  passSyncGen,
				})
			}
			n := hub.seedOverflowReadyGuarded(discovered, seedOverflowGuard{
				checkPauseGen: true,
				startPauseGen: passPauseGen,
				checkSyncGen:  true,
				startSyncGen:  passSyncGen,
			})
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

// scanBoundedEvictedReadyCandidates scans up to maxCandidates evicted ready
// pointers within maxPhysicalKeys off cmu, returning the candidates, whether
// more cold entries remain (coldOverflowed), and the exact MVCC-tagged resume
// cursor to hand off to ReadyHub.
func (t *Table) scanBoundedEvictedReadyCandidates(maxCandidates, maxPhysicalKeys int) ([]ColdReadyCandidate, bool, coldProbeCursor, int64, error) {
	if t.coldIdx == nil || maxCandidates <= 0 || maxPhysicalKeys <= 0 {
		return nil, false, coldProbeCursor{}, 0, nil
	}
	const maxDrainRetries = 4
	skipScope := func(sc queue.ScopePath) bool {
		return t.scopeCtrl.IsPointerPaused(queue.PointerKey{Scope: sc})
	}
	for drainAttempt := 0; ; drainAttempt++ {
		maxValid, aborted := t.coldIdxReadState()
		if maxValid == 0 {
			return nil, false, coldProbeCursor{}, 0, nil
		}
		var (
			out           []ColdReadyCandidate
			err           error
			nextCursor    coldProbeCursor
			overflowed    bool
			nextWakeAtMS  int64
			remainingKeys = maxPhysicalKeys
		)
		opts := ColdReadyScanOptions{
			MaxScopes:           min(maxCandidates, 256),
			MaxPointersPerScope: math.MaxInt,
			MaxTotalPointers:    min(maxCandidates, 256),
			MaxPhysicalKeys:     min(4096, remainingKeys),
			SkipScope:           skipScope,
		}
		for len(out) < maxCandidates && remainingKeys > 0 {
			need := maxCandidates - len(out)
			if need > 256 {
				need = 256
			}
			opts.MaxTotalPointers = need
			opts.MaxScopes = need
			opts.MaxPhysicalKeys = min(4096, remainingKeys)
			var res ColdReadyScanResult
			res, err = t.coldIdx.ScanReadyCandidates(opts, maxValid, aborted)
			if err != nil {
				break
			}
			consumed := res.PhysicalKeysExamined
			if consumed <= 0 {
				consumed = 1
			}
			remainingKeys -= consumed
			out = append(out, res.Candidates...)
			if res.HasNextWakeAtMS && (nextWakeAtMS == 0 || res.NextWakeAtMS < nextWakeAtMS) {
				nextWakeAtMS = res.NextWakeAtMS
			}
			if res.Exhausted || !res.HasNextCursor {
				overflowed = false
				nextCursor = coldProbeCursor{}
				break
			}
			overflowed = true
			nextCursor = coldProbeCursorFromResult(res, maxValid, aborted)
			if len(out) >= maxCandidates || remainingKeys <= 0 {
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
			return out, overflowed, nextCursor, nextWakeAtMS, nil
		}
		if errors.Is(err, ErrColdIndexDraining) && drainAttempt+1 < maxDrainRetries {
			runtime.Gosched()
			continue
		}
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return nil, false, coldProbeCursor{}, 0, queue.ErrClosed
		}
		return nil, false, coldProbeCursor{}, 0, err
	}
}

// SyncReadyHub atomically snapshots ready pointers (DRAM + evicted ready
// pointers) and seeds hub. Callers that need transient ColdIndex read errors
// surfaced so they can retry without clearing resync state should call
// SyncReadyHubErr.
func (t *Table) SyncReadyHub(hub *ReadyHub) {
	_ = t.SyncReadyHubErr(hub)
}

// SyncReadyHubErr atomically snapshots ready pointers (DRAM + evicted ready
// pointers) and seeds hub with coldGateMu locked [17] -> cmu [18] so no
// concurrent Table ready-event emission can race with SyncReady clearing hub's
// ready set. When hub.MaxEntries() > 0, both the off-cmu ColdIndex scan and
// the resident st.readyList scan execute under independent hard budgets and
// hand off exact resumable cursors and overflow flags to hub, using direct
// O(1) st.ptrs lookups to revalidate/merge every cold candidate against
// resident deltas (including parked deltas absent from st.readyList).
//
// Lock order: QueueColdGate (17) -> QueueColdIndex (27) [off cmu], then
// QueueColdGate (17) -> QueueCommit (18) -> QueueStripe (19, released per
// stripe) and QueueColdGate (17) -> QueueCommit (18) -> QueueReady (36).
func (t *Table) SyncReadyHubErr(hub *ReadyHub) error {
	if hub == nil || t.closed.Load() {
		return nil
	}
	maxEntries := hub.MaxEntries()
	t.coldGateMu.Lock()

	var (
		evicted        []ColdReadyCandidate
		coldOverflowed bool
		coldCursor     coldProbeCursor
		coldNextWakeMS int64
	)
	if !t.closed.Load() && t.coldIdx != nil && t.evictedReadyPtrCount.Load() > 0 {
		// Scan evicted ready pointers strictly OFF t.cmu (coldGateMu prevents
		// any eviction/hydration/ready-index mutation until after cmu.Lock).
		var err error
		if maxEntries > 0 {
			maxColdKeys := max(4096, maxEntries*16)
			evicted, coldOverflowed, coldCursor, coldNextWakeMS, err = t.scanBoundedEvictedReadyCandidates(maxEntries, maxColdKeys)
		} else {
			evicted, err = t.scanAllEvictedReadyCandidates(false)
		}
		if err != nil {
			t.coldGateMu.Unlock()
			return err
		}
	}

	t.cmu.Lock()
	if !t.closed.Load() {
		nowMS := t.EffectiveNowMS(t.clock.NowMS())
		if maxEntries > 0 {
			perL1Quota := hub.MaxEntriesPerL1()
			maxResidentExamined := max(maxEntries*4, 1024)
			perStripeCap := max(maxResidentExamined/len(t.stripes), 4)
			var (
				events             []queue.ReadyEvent
				dramEventIdx       = make(map[queue.PointerKey]int, min(maxResidentExamined, 256))
				dramL1Count        map[l1GroupKey]int
				examined           int
				dramOverflowed     bool
				hasFirstUnfinished bool
				dramCursor         dramProbeCursor
				nextConfirmWake    int64
			)
			if perL1Quota > 0 {
				dramL1Count = make(map[l1GroupKey]int)
			}
			for sIdx := range t.stripes {
				st := &t.stripes[sIdx]
				st.mu.Lock()
				limit := min(len(st.readyList), perStripeCap)
				if remain := maxResidentExamined - examined; limit > remain {
					limit = remain
				}
				for off := 0; off < limit; off++ {
					ptr := st.readyList[off]
					examined++
					ps := st.ptrs[ptr]
					if ps == nil || !ps.isReady || ps.parked || t.scopeCtrl.IsPointerPaused(ptr) || !t.canBeReadyLocked(ps) {
						continue
					}
					minAt, hasMin := t.minUnreservedHotOrColdAtMSLocked(ps)
					if !hasMin {
						continue
					}
					awaiting := ps.awaitingConfirmLocked() && ps.provisionalLeaseUntilMS > nowMS
					var leaseUntil int64
					if awaiting {
						leaseUntil = ps.provisionalLeaseUntilMS
						if nextConfirmWake == 0 || leaseUntil < nextConfirmWake {
							nextConfirmWake = leaseUntil
						}
					}
					if perL1Quota > 0 {
						k1 := effectiveL1Key(ptr.Scope)
						if dramL1Count[k1] >= perL1Quota {
							dramOverflowed = true
							if !hasFirstUnfinished {
								hasFirstUnfinished = true
								dramCursor = dramProbeCursor{stripe: sIdx, offset: off}
							}
							continue
						}
						dramL1Count[k1]++
					}
					dramEventIdx[ptr] = len(events)
					events = append(events, queue.ReadyEvent{
						Kind:                    queue.ReadyEventReady,
						Pointer:                 ptr,
						MinAtMS:                 minAt,
						Count:                   t.unreservedBacklogLocked(ps),
						Priority:                t.scopeCtrl.ResolvePriority(ptr),
						ProvisionalCount:        ps.provisionalCount,
						AwaitingConfirm:         awaiting,
						ProvisionalLeaseUntilMS: leaseUntil,
						EventSeq:                ps.readyEventSeq,
					})
				}
				if limit < len(st.readyList) {
					dramOverflowed = true
					if !hasFirstUnfinished {
						hasFirstUnfinished = true
						dramCursor = dramProbeCursor{stripe: sIdx, offset: limit}
					}
				}
				st.mu.Unlock()
			}

			// Direct O(1) resident-delta revalidation for every cold candidate
			// so parked, paused, sequential-busy, or hydrated pointers suppress
			// or merge accurately even when absent from st.readyList.
			for _, cand := range evicted {
				if cand.ColdCount <= 0 || t.scopeCtrl.IsPointerPaused(cand.Pointer) || t.hasEvictedPtrCancelPending(cand.Pointer.PointerHash()) {
					continue
				}
				var (
					hasPS          bool
					coldMetaLoaded bool
					suppressed     bool
					deltaBacklog   int64
					hotMinAt       int64
					hasHotMin      bool
					provCount      int64
					provAwaiting   bool
					provUntilMS    int64
					eventSeq       uint64
				)
				st := t.stripeOf(cand.Pointer)
				st.mu.Lock()
				if ps := st.ptrs[cand.Pointer]; ps != nil {
					hasPS = true
					coldMetaLoaded = ps.coldMetaLoaded
					suppressed = ps.parked || (ps.sequential && (ps.inProgCount > 0 || t.volatileProvCountLocked(ps) > 0))
					deltaBacklog = t.unreservedBacklogLocked(ps)
					hotMinAt, hasHotMin = t.minUnreservedHotOrColdAtMSLocked(ps)
					provCount = ps.provisionalCount
					provAwaiting = ps.awaitingConfirmLocked()
					provUntilMS = ps.provisionalLeaseUntilMS
					eventSeq = ps.readyEventSeq
				} else {
					eventSeq = t.readyGen.Load()
				}
				st.mu.Unlock()

				if hasPS {
					if coldMetaLoaded || suppressed {
						continue
					}
					awaiting := provAwaiting && provUntilMS > nowMS
					var leaseUntil int64
					if awaiting {
						leaseUntil = provUntilMS
					}
					if idx, inDram := dramEventIdx[cand.Pointer]; inDram {
						ev := &events[idx]
						if cand.MinAtMS < ev.MinAtMS {
							ev.MinAtMS = cand.MinAtMS
						}
						ev.Count += cand.ColdCount
						if awaiting {
							ev.ProvisionalCount = provCount
							ev.AwaitingConfirm = true
							ev.ProvisionalLeaseUntilMS = leaseUntil
						}
						if eventSeq > ev.EventSeq {
							ev.EventSeq = eventSeq
						}
						continue
					}
					minAt := cand.MinAtMS
					if hasHotMin && hotMinAt < minAt {
						minAt = hotMinAt
					}
					if awaiting && (nextConfirmWake == 0 || leaseUntil < nextConfirmWake) {
						nextConfirmWake = leaseUntil
					}
					if perL1Quota > 0 {
						k1 := effectiveL1Key(cand.Pointer.Scope)
						if dramL1Count[k1] >= perL1Quota {
							coldOverflowed = true
							continue
						}
						dramL1Count[k1]++
					}
					events = append(events, queue.ReadyEvent{
						Kind:                    queue.ReadyEventReady,
						Pointer:                 cand.Pointer,
						MinAtMS:                 minAt,
						Count:                   deltaBacklog + cand.ColdCount,
						Priority:                t.scopeCtrl.ResolvePriority(cand.Pointer),
						ProvisionalCount:        provCount,
						AwaitingConfirm:         awaiting,
						ProvisionalLeaseUntilMS: leaseUntil,
						EventSeq:                eventSeq,
					})
					continue
				}

				if perL1Quota > 0 {
					k1 := effectiveL1Key(cand.Pointer.Scope)
					if dramL1Count[k1] >= perL1Quota {
						coldOverflowed = true
						continue
					}
					dramL1Count[k1]++
				}
				events = append(events, queue.ReadyEvent{
					Kind:     queue.ReadyEventReady,
					Pointer:  cand.Pointer,
					MinAtMS:  cand.MinAtMS,
					Count:    cand.ColdCount,
					Priority: t.scopeCtrl.ResolvePriority(cand.Pointer),
					EventSeq: eventSeq,
				})
			}

			hub.SyncReadyBoundedWithResolvers(events, dramOverflowed, dramCursor, coldOverflowed, coldCursor, coldNextWakeMS, nextConfirmWake, t.ResolvePriority, t.ResolveScopePriority)
		} else {
			var events []queue.ReadyEvent
			if len(evicted) == 0 && t.unhydratedDeltaCount.Load() == 0 {
				for i := range t.stripes {
					st := &t.stripes[i]
					st.mu.Lock()
					for _, ptr := range st.readyList {
						ps := st.ptrs[ptr]
						if ps == nil || !ps.isReady || ps.parked || t.scopeCtrl.IsPointerPaused(ptr) || !t.canBeReadyLocked(ps) {
							continue
						}
						minAt, hasMin := t.minUnreservedHotOrColdAtMSLocked(ps)
						if !hasMin {
							continue
						}
						awaiting := ps.awaitingConfirmLocked() && ps.provisionalLeaseUntilMS > nowMS
						var leaseUntil int64
						if awaiting {
							leaseUntil = ps.provisionalLeaseUntilMS
						}
						events = append(events, queue.ReadyEvent{
							Kind:                    queue.ReadyEventReady,
							Pointer:                 ptr,
							MinAtMS:                 minAt,
							Count:                   t.unreservedBacklogLocked(ps),
							Priority:                t.scopeCtrl.ResolvePriority(ptr),
							ProvisionalCount:        ps.provisionalCount,
							AwaitingConfirm:         awaiting,
							ProvisionalLeaseUntilMS: leaseUntil,
							EventSeq:                ps.readyEventSeq,
						})
					}
					st.mu.Unlock()
				}
			} else {
				out, hotIdx := t.collectDRAMReadyAndDeltas()
				events = t.mergeEvictedReadyCandidates(out, hotIdx, evicted)
			}
			hub.SyncReadyBoundedWithResolvers(events, false, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0, t.ResolvePriority, t.ResolveScopePriority)
		}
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

	trackedSummary := func(r JobRef) queue.GroupJobSummary {
		ptr, _ := t.ptrReg.Lookup(r.PointerHash)
		return queue.GroupJobSummary{
			ItemIDHash:  r.ItemIDHash,
			PointerHash: r.PointerHash,
			Pointer:     ptr,
			AtMS:        r.AtMS,
			EnqueueLSN:  r.EnqueueLSN,
			InProg:      r.StateFlags&jobFlagInProg != 0 || t.prov.Has(r.ItemIDHash),
			InL0:        r.StateFlags&jobFlagInL0 != 0,
			InCold:      false,
			ColdLoc:     coldqueue.ColdLocHint{},
		}
	}
	collectTrackerAndInTransit := func() ([]queue.GroupJobSummary, map[queue.ItemKey]struct{}) {
		var seen map[queue.ItemKey]struct{}
		var items []queue.GroupJobSummary
		appendPendingFin := func(pe PendingFinalizeEntry) {
			fKey := queue.FinalizeItemKey(pe.GroupID)
			if seen != nil {
				if _, dup := seen[fKey]; dup {
					return
				}
			} else {
				seen = make(map[queue.ItemKey]struct{}, 1)
			}
			seen[fKey] = struct{}{}
			ptr := queue.FinalizePointer(pe.Scope)
			items = append(items, queue.GroupJobSummary{
				ItemIDHash:  fKey,
				PointerHash: ptr.PointerHash(),
				Pointer:     ptr,
				AtMS:        pe.AtMS,
				EnqueueLSN:  pe.EnqueueLSN,
			})
		}

		// Check pendingFinalizes before AND after trackerMu so concurrent
		// pending <-> hw moves (both overlap-ordered) never produce a miss.
		prePE, hasPrePE := t.pendingFinalizes.PeekByGroupID(groupID)

		t.trackerMu.Lock()
		refs := t.tracker.GetGroup(groupID)
		if len(refs) > 0 {
			items = make([]queue.GroupJobSummary, 0, len(refs))
			seen = make(map[queue.ItemKey]struct{}, len(refs))
			for _, r := range refs {
				seen[r.ItemIDHash] = struct{}{}
				items = append(items, trackedSummary(r))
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

		if hasPrePE {
			appendPendingFin(prePE)
		} else if postPE, ok := t.pendingFinalizes.PeekByGroupID(groupID); ok {
			appendPendingFin(postPE)
		}
		return items, seen
	}

	// Fast path for pure-DRAM tables (or tables that have never spilled to cold):
	// avoid coldGateMu contention when no cold/in-transit items exist.
	if t.coldIdx == nil {
		items, _ := collectTrackerAndInTransit()
		return queue.ItemsByGroupResp{GroupID: groupID, Items: items}, nil
	}
	seq1 := t.runOwnerSeq.Load()
	if seq1&1 == 0 && !t.hasEverSpilled.Load() && t.coldItemCount.Load() == 0 && t.inTransitCount.Load() == 0 && t.evictedPendingFinCount.Load() == 0 {
		items, _ := collectTrackerAndInTransit()
		if t.runOwnerSeq.Load() == seq1 && !t.hasEverSpilled.Load() && t.coldItemCount.Load() == 0 && t.inTransitCount.Load() == 0 && t.evictedPendingFinCount.Load() == 0 {
			return queue.ItemsByGroupResp{GroupID: groupID, Items: items}, nil
		}
	}

	// lock QueueColdGate [17] across BOTH (tracker + inTransitCold) and ColdIndex
	// scans so concurrent refillPointerFromCold (PopFIFO -> inTransitCold ->
	// pendingIdxRetired) or spillPointerUpToLocked/spillFutureUpTo can NEVER move
	// items across the tier boundary mid-scan and under-count the group.
	// Lock order: QueueColdGate [17] -> QueueTracker [21] -> QueueColdIndex [27]
	// -> QueuePtrRegistry [28] -> QueueTombLeaf [29].
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()

	items, seen := collectTrackerAndInTransit()
	sim.BuggifyYield("queue.items_by_group.before_cold_scan")

	// 2. Union with live cold items from ColdIndex (only when coldItemCount > 0).
	if t.coldItemCount.Load() > 0 {
		maxValid, aborted := t.coldIdxReadState()
		coldEnts, err := t.coldIdx.ItemsByGroup(groupID, maxValid, aborted)
		if err != nil {
			if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
				return queue.ItemsByGroupResp{}, queue.ErrClosed
			}
			t.recordColdIdxErr(err)
			return queue.ItemsByGroupResp{}, err
		}
		foundDead := false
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
				if t.closed.Load() && errors.Is(pErr, ErrColdIndexClosed) {
					return queue.ItemsByGroupResp{}, queue.ErrClosed
				}
				return queue.ItemsByGroupResp{}, pErr
			}
			if !hasPtr {
				continue
			}
			if t.tombstones.IsColdItemDead(ptr.Scope.L4, ent.PointerHash, groupID, ent.ItemIDHash, ent.EnqueueLSN, ent.MutLSN) {
				foundDead = true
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
		// a claim does not lock coldGateMu.  it can take a cold item after the
		// tracker scan and before the cold scan, so neither scan reports it.
		if foundDead {
			t.trackerMu.Lock()
			for _, r := range t.tracker.GetGroup(groupID) {
				if _, dup := seen[r.ItemIDHash]; !dup {
					if seen == nil {
						seen = make(map[queue.ItemKey]struct{})
					}
					seen[r.ItemIDHash] = struct{}{}
					items = append(items, trackedSummary(r))
				}
			}
			t.trackerMu.Unlock()
		}
	}

	if t.evictedPendingFinCount.Load() > 0 {
		fKey := queue.FinalizeItemKey(groupID)
		_, already := seen[fKey]
		if !already {
			maxValid, aborted := t.coldIdxReadState()
			pf, ok, err := t.coldIdx.GetColdPendingFinalizeByItemKey(fKey, maxValid, aborted)
			if err != nil {
				if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
					return queue.ItemsByGroupResp{}, queue.ErrClosed
				}
				t.recordColdIdxErr(err)
				return queue.ItemsByGroupResp{}, err
			}
			if ok {
				ptr := queue.FinalizePointer(pf.Scope)
				items = append(items, queue.GroupJobSummary{
					ItemIDHash:  fKey,
					PointerHash: ptr.PointerHash(),
					Pointer:     ptr,
					AtMS:        pf.AtMS,
					EnqueueLSN:  pf.EnqueueLSN,
				})
			}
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

func (t *Table) countUnpausedResidentReady() int64 {
	var count int64
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for _, ptr := range st.readyList {
			ps := st.ptrs[ptr]
			if ps != nil && ps.isReady && !ps.parked && !t.scopeCtrl.IsPointerPaused(ptr) && t.canBeReadyLocked(ps) {
				count++
			}
		}
		st.mu.Unlock()
	}
	return count
}

// CommittedLSN includes records still waiting for the table to apply them.
func (t *Table) CommittedLSN() uint64 {
	return t.committed.Load()
}

// DepthStats counts pending finalize jobs in the backlog because they
// have no storage slot until the finalize pool has space.
type DepthStats struct {
	Backlog         int64 `json:"backlog"`
	InProgress      int64 `json:"in_progress"`
	ParkedPointers  int64 `json:"parked_pointers"`
	Hot             int64 `json:"hot"`
	L0              int64 `json:"l0"`
	Cold            int64 `json:"cold"`
	PendingFinalize int64 `json:"pending_finalize"`
}

// DepthStats skips the ready pointer count.  paused scopes can make
// that count read the cold index on each dashboard refresh.
func (t *Table) DepthStats() DepthStats {
	pendingFin := int64(t.PendingFinalizeCount())
	volProv := t.prov.Len()
	backlog := t.backlogSize.Load() - volProv
	if backlog < 0 {
		backlog = 0
	}
	hot := t.hotItemCount.Load() - volProv
	if hot < 0 {
		hot = 0
	}
	return DepthStats{
		Backlog:         backlog + pendingFin,
		InProgress:      t.inProgCount.Load() + volProv,
		ParkedPointers:  t.l0.ParkedCount(),
		Hot:             hot,
		L0:              t.l0ItemCount.Load(),
		Cold:            t.coldItemCount.Load(),
		PendingFinalize: pendingFin,
	}
}

// PersistedCommitLSN returns the highest persisted WAL commit watermark known
// to the table without calling Stats().
func (t *Table) PersistedCommitLSN() uint64 {
	if t == nil {
		return 0
	}
	return t.persistedCommitLSN.Load()
}

// HasLeaderWork reports whether the table holds any queued, delayed, leased,
// parked, pending-finalize, overlay, or tracked-run work requiring periodic
// leader passes.  It reads only cheap in-memory counts and never calls Stats()
// or reads cold storage.
func (t *Table) HasLeaderWork() bool {
	if t == nil {
		return false
	}
	if t.overlayUsed.Load() > 0 ||
		t.backlogSize.Load() > 0 ||
		t.inProgCount.Load() > 0 ||
		t.hotItemCount.Load() > 0 ||
		t.l0ItemCount.Load() > 0 ||
		t.coldItemCount.Load() > 0 ||
		t.PendingFinalizeCount() > 0 ||
		t.prov.Len() > 0 ||
		t.l0.ParkedCount() > 0 {
		return true
	}
	t.runs.mu.RLock()
	tracked := int64(t.runs.runActive) + t.runs.evictedRunCount
	t.runs.mu.RUnlock()
	return tracked > 0
}

// HasMaintenanceWork reports whether the table or its attached cold storage has
// cold items, tombstones, bulk cancel rules, materializable pending finalizes,
// deferred cold operations, pending index deletes, aborted epochs, or cold
// blocks/staging slabs requiring maintenance passes.  It never calls
// Table.Stats() or cold.Stats().
func (t *Table) HasMaintenanceWork() bool {
	if t == nil {
		return false
	}
	if t.coldItemCount.Load() > 0 || t.HasMaterializablePendingFinalizes() {
		return true
	}
	cg, ci, cp, br, superseded := t.tombstones.Counts()
	if cg > 0 || ci > 0 || cp > 0 || br > 0 || superseded > 0 {
		return true
	}
	if t.hasPendingColdMaintWork(false) {
		return true
	}
	if t.cold != nil && t.cold.HasPendingBlockWork() {
		return true
	}
	return false
}

// Stats returns exact queue accounting and resource conservation metrics.
func (t *Table) Stats() queue.QueueStats {
	cg, ci, cp, br, _ := t.tombstones.Counts()
	var readyCount int64
	if t.scopeCtrl.PausedCount() == 0 {
		readyCount = t.readyPointerCount.Load() + t.evictedReadyPtrCount.Load()
	} else if t.evictedReadyPtrCount.Load() > 0 {
		if readyEvs, err := t.ReadyPointersErr(); err == nil {
			readyCount = int64(len(readyEvs))
		} else {
			readyCount = t.countUnpausedResidentReady()
		}
	} else {
		readyCount = t.countUnpausedResidentReady()
	}

	depth := t.DepthStats()
	return queue.QueueStats{
		BacklogSize:          depth.Backlog,
		InProgCount:          depth.InProgress,
		ReadyPointerCount:    readyCount,
		ParkedPointerCount:   depth.ParkedPointers,
		HotItemCount:         depth.Hot,
		L0ItemCount:          depth.L0,
		ColdItemCount:        depth.Cold,
		PendingFinalizeCount: depth.PendingFinalize,
		AllocatedHotChunks:   t.arena.AllocatedChunks(),
		AllocatedHotBytes:    t.arena.AllocatedBytes(),
		AdaptiveKHot:         t.AdaptiveKHot(),
		OverlayBytes:         t.overlayUsed.Load(),
		CommittedLSN:         t.committed.Load(),
		PersistedCommitLSN:   t.persistedCommitLSN.Load(),
		AppliedLSN:           t.appliedLSN.Load(),
		CheckpointLSN:        t.checkpointLSN.Load(),
		CanceledGroups:       cg,
		CanceledItems:        ci,
		CanceledPointers:     cp,
		BulkCancelRules:      br,
		ScavengeDropped:      t.scavengeDropped.Load(),
	}
}
