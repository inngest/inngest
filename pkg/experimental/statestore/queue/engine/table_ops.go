package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// ============================================================================
// Primary QueueStore API
// ============================================================================

// isFinalizeJob reports whether a job is the finalize job F of its run.  every
// cancel, delete and drop path asks this one function.  staging rejects a
// customer ItemID of the finalize form, so the flag, the pointer and the key
// give the same answer for every stored job.
func isFinalizeJob(flags uint16, ptr queue.PointerKey, groupID [16]byte, itemKey queue.ItemKey) bool {
	return flags&queue.ItemFlagFinalize != 0 || queue.IsFinalizePointer(ptr) || queue.IsFinalizeItemKey(groupID, itemKey)
}

// runTrackerCountsItem reports whether the run tracker counts itemKey as a
// job of a tracked run.  the run tracker changes only in WAL apply, so every
// replica gives the same answer at the same LSN.
func (t *Table) runTrackerCountsItem(itemKey queue.ItemKey) bool {
	t.runs.mu.RLock()
	_, ok := t.runs.itemToIdx[itemKey]
	t.runs.mu.RUnlock()
	return ok
}

func (t *Table) validateEnqueueReq(req *queue.EnqueueReq) (queue.ItemKey, error) {
	if len(req.ItemID) == 0 || len(req.ItemID) > queue.MaxItemIDBytes {
		return queue.ItemKey{}, fmt.Errorf("statestore/queue: invalid ItemID length %d: %w", len(req.ItemID), queue.ErrInvalidArg)
	}
	if queue.IsFinalizeItemID(req.ItemID) {
		return queue.ItemKey{}, fmt.Errorf("statestore/queue: ItemID has the finalize job form: %w", queue.ErrInvalidArg)
	}
	if queue.IsFinalizePointer(req.Pointer) {
		return queue.ItemKey{}, fmt.Errorf("statestore/queue: cannot enqueue directly onto finalize pointer: %w", queue.ErrInvalidArg)
	}
	if len(req.ConstraintKeys) > queue.MaxConstraintKeysBytes {
		return queue.ItemKey{}, fmt.Errorf("statestore/queue: ConstraintKeys too large: %w", queue.ErrInvalidArg)
	}
	if len(req.Payload) > queue.MaxItemPayloadBytes {
		return queue.ItemKey{}, fmt.Errorf("statestore/queue: Payload too large: %w", queue.ErrInvalidArg)
	}
	if req.HasSingletonKey || req.FinalizeOnEmpty || (req.Flags&queue.ItemFlagFinalizeOnEmpty != 0) {
		var zero [16]byte
		if req.GroupID == zero {
			return queue.ItemKey{}, fmt.Errorf("statestore/queue: FinalizeOnEmpty/HasSingletonKey requires non-zero GroupID: %w", queue.ErrInvalidArg)
		}
	}
	return queue.HashItemID(req.ItemID), nil
}

// Enqueue stages and commits one item onto req.Pointer.  when another enqueue
// of the same ItemID is staged and not committed, Enqueue waits for that WAL
// record to commit or to be dropped, then runs all checks again.  a duplicate
// answer before that record commits names an item that a read does not find.
func (t *Table) Enqueue(ctx context.Context, req queue.EnqueueReq) (queue.EnqueueResp, error) {
	// waitErr is the error of the last wait for a staged enqueue of this ItemID.
	// when the ItemID is still staged after that wait failed, Enqueue returns
	// waitErr, because a second wait ends the same way.
	var waitErr error
retry:
	if t.closed.Load() {
		return queue.EnqueueResp{}, queue.ErrClosed
	}
	itemHash, err := t.validateEnqueueReq(&req)
	if err != nil {
		return queue.EnqueueResp{}, err
	}
	if gate, ok := t.log.(runtimeWriteGate); ok {
		if err := gate.checkPrimaryWrite(); err != nil {
			return queue.EnqueueResp{}, err
		}
	}
	var prioMut Mutation
	hasPrioMut := false
	if req.PriorityHint > 0 {
		level := req.PriorityScopeLevel
		if level == 0 {
			level = queue.ScopeLevelL4
		}
		// Enqueue only routes to a single shard (hashed by L4), so piggybacked
		// hints may only target shard-local levels (L4 or Pointer). Shard-global
		// L1..L3 tiers must use SetScopePriority fanout to avoid cross-shard drift
		// and prevent enqueue hints from overwriting explicit billing tiers.
		if level != queue.ScopeLevelL4 && level != queue.ScopeLevelPointer {
			return queue.EnqueueResp{}, queue.ErrInvalidArg
		}
		sid := scopeIDForLevel(req.Pointer, level)
		var zeroScope [16]byte
		if (level == queue.ScopeLevelPointer || sid != zeroScope) &&
			t.scopeCtrl.NeedsPriorityMutation(level, sid, req.Pointer, req.PriorityHint, req.PriorityVersion, false) {
			prioMut = Mutation{
				Op:              OpSetScopePriority,
				ScopeLevel:      level,
				ScopeID:         sid,
				Pointer:         req.Pointer,
				Priority:        req.PriorityHint,
				PriorityVersion: req.PriorityVersion,
				Explicit:        false,
			}
			hasPrioMut = true
		}
	}

	reservedArena, err := t.reserveArenaCapacity(packedItemSize(req.ItemID, req.ConstraintKeys, req.Payload))
	if err != nil {
		return queue.EnqueueResp{}, err
	}

	nowMS := t.stampedNowMS()
	itemFlags := req.Flags &^ queue.ItemFlagFinalize
	if req.FinalizeOnEmpty {
		itemFlags |= queue.ItemFlagFinalizeOnEmpty
	}
	mut := Mutation{
		Op:               OpEnqueue,
		Pointer:          req.Pointer,
		GroupID:          req.GroupID,
		ItemIDHash:       itemHash,
		ItemID:           req.ItemID,
		ConstraintKeys:   req.ConstraintKeys,
		Payload:          req.Payload,
		AtMS:             req.AtMS,
		NowMS:            nowMS,
		Flags:            itemFlags,
		Attempt:          req.Attempt,
		Sequential:       req.Sequential || (req.PointerFlags&queue.PointerFlagSequential != 0),
		SingletonKeyHash: req.SingletonKeyHash,
		HasSingletonKey:  req.HasSingletonKey,
		TrackSingleton:   req.TrackSingleton,
	}

	var muts []Mutation
	enqOff := 0
	if hasPrioMut {
		muts = []Mutation{prioMut, mut}
		enqOff = mutationWireLen(&prioMut)
	} else {
		muts = []Mutation{mut}
	}

	// Compute observability key hash before preparing the overlay record so
	// applyEnqueueLocked can fold ps.observeRawKeyLocked under st.mu.
	keyHash := observabilityKeyHash(req)

	// Encode mutation BEFORE acquiring stripe or qmu (QueueOrder).
	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		t.arena.ReleaseReserved(reservedArena)
		return queue.EnqueueResp{}, err
	}
	rec.reservedArenaBytes.Store(reservedArena)
	rec.setSingleEnqueueObs(keyHash, req.KeySample)

	sim.BuggifyYield("queue.enqueue.before_stripe")
	st := t.stripeOf(req.Pointer)
	st.mu.Lock()
	// Check committed live state (hot, in-prog, L0, tracker/Cold) BEFORE
	// speculative pendingEnqueues so ExistingGroupID always reflects the
	// committed owning group when present. Verify exact ItemID bytes when an
	// ItemKey matches a resident item.
	var residentMismatch bool
	if ps, ok := st.ptrs[req.Pointer]; ok {
		if existing, dup := ps.hw.GetByID(itemHash); dup {
			if t.arena.PackedItemIDMatches(existing.ArenaHandle, existing.EncodedLen, req.ItemID) {
				st.mu.Unlock()
				rec.refs = 1
				t.releaseOverlayRec(rec)
				return queue.EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: existing.GroupID}, queue.ErrDuplicateItem
			}
			residentMismatch = true
		}
	}
	var dupInProg bool
	var dupInProgGID [16]byte
	t.inProg.WithEntry(itemHash, func(ip InProgEntry) {
		if t.arena.PackedItemIDMatches(ip.ArenaHandle, ip.EncodedLen, req.ItemID) {
			dupInProg = true
			dupInProgGID = ip.GroupID
		} else {
			residentMismatch = true
		}
	})
	if dupInProg {
		st.mu.Unlock()
		rec.refs = 1
		t.releaseOverlayRec(rec)
		return queue.EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: dupInProgGID}, queue.ErrDuplicateItem
	}
	var dupL0 bool
	var dupL0GID [16]byte
	if t.l0ItemCount.Load() > 0 {
		t.l0.WithEntry(itemHash, func(ent l0Entry) {
			if t.arena.PackedItemIDMatches(ent.Entry.ArenaHandle, ent.Entry.EncodedLen, req.ItemID) {
				dupL0 = true
				dupL0GID = ent.Entry.GroupID
			} else {
				residentMismatch = true
			}
		})
		if dupL0 {
			st.mu.Unlock()
			rec.refs = 1
			t.releaseOverlayRec(rec)
			return queue.EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: dupL0GID}, queue.ErrDuplicateItem
		}
	}
	t.trackerMu.Lock()
	existingRef, existingGID, tracked := t.tracker.GetByItem(itemHash)
	var otherHotPtr queue.PointerKey
	var checkOtherHot bool
	if tracked && !residentMismatch && existingRef.StateFlags&jobFlagInHot != 0 && existingRef.PointerHash != req.Pointer.PointerHash() {
		if p, ok := t.ptrReg.Lookup(existingRef.PointerHash); ok && p != req.Pointer {
			otherHotPtr = p
			checkOtherHot = true
		}
	}
	var dupInTransit bool
	var dupInTransitGID [16]byte
	if !tracked || residentMismatch || checkOtherHot {
		if it, inTransit := t.inTransitCold[itemHash]; inTransit &&
			!t.tombstones.IsColdItemDead(it.Pointer.Scope.L4, it.Pointer.PointerHash(), it.Item.GroupID, it.Item.ItemIDHash, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item)) &&
			bytes.Equal(it.Item.ItemID, req.ItemID) {
			dupInTransit = true
			dupInTransitGID = it.Item.GroupID
		}
	}
	t.trackerMu.Unlock()
	if dupInTransit {
		st.mu.Unlock()
		rec.refs = 1
		t.releaseOverlayRec(rec)
		return queue.EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: dupInTransitGID}, queue.ErrDuplicateItem
	}
	if checkOtherHot {
		st.mu.Unlock()
		otherSt := t.stripeOf(otherHotPtr)
		otherSt.mu.Lock()
		dupOther := false
		if ops := otherSt.ptrs[otherHotPtr]; ops != nil {
			if existing, ok := ops.hw.GetByID(itemHash); ok {
				dupOther = t.arena.PackedItemIDMatches(existing.ArenaHandle, existing.EncodedLen, req.ItemID)
			}
		}
		otherSt.mu.Unlock()
		if dupOther {
			rec.refs = 1
			t.releaseOverlayRec(rec)
			return queue.EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: existingGID}, queue.ErrDuplicateItem
		}
		st.mu.Lock()
		tracked = false
	}
	if tracked && !residentMismatch {
		st.mu.Unlock()
		rec.refs = 1
		t.releaseOverlayRec(rec)
		return queue.EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: existingGID}, queue.ErrDuplicateItem
	}
	// Skip pre-stage ColdIndex lookup on the Enqueue hot path: cold duplicates
	// are rare (idempotency retries almost always hit hot HeadWindow, L0,
	// inProg, or seenRing above), and applyEnqueueLocked authoritatively checks
	// coldCache before mutating any state, rejecting true cold duplicates with
	// ErrDuplicateItem + ExistingGroupID (paying only a no-op WAL record on
	// that rare path). This halves Pebble lookups on every unique Enqueue when
	// coldItemCount > 0 and keeps st.mu locked continuously into staging.
	// Still fast-fail immediately (atomic load, zero Pebble I/O) if ColdIndex
	// already latched a fatal storage error so we never append wasted WAL records.
	if t.coldIdx != nil && t.coldItemCount.Load() > 0 {
		if err := t.lastColdIdxFatalError(); err != nil {
			st.mu.Unlock()
			rec.refs = 1
			t.releaseOverlayRec(rec)
			return queue.EnqueueResp{}, err
		}
	}
	if pe, dup := st.pendingEnqueues[itemHash]; dup {
		cleared, nextWaitErr, retErr := t.waitDuplicatePendingEnqueue(ctx, st, itemHash, pe, rec, waitErr)
		if retErr != nil {
			return queue.EnqueueResp{}, retErr
		}
		if !cleared {
			waitErr = nextWaitErr
			goto retry
		}
	}
	// Check post-ack idempotency ring (fast-fail without writing WAL).
	if t.seenRing.Contains(itemHash, msToSec(nowMS)) {
		st.mu.Unlock()
		rec.refs = 1
		t.releaseOverlayRec(rec)
		return queue.EnqueueResp{ItemIDHash: itemHash}, queue.ErrIdempotentDuplicate
	}
	// Sample CancelEpoch BEFORE checking tombstones so any concurrent cancel
	// bumps cancelEpoch and forces stageEnqueues to re-check under qmu.
	tombEpoch := t.tombstones.CancelEpoch()
	if t.tombstones.blocksEnqueue(&mut) {
		st.mu.Unlock()
		rec.refs = 1
		t.releaseOverlayRec(rec)
		// Preserve hot/cold tier transparency: a live cold duplicate (e.g. under
		// a different non-canceled GroupID) takes precedence over ErrCanceled,
		// matching hot HeadWindow / L0 / inProg checks above at zero cost on the
		// non-canceled hot path.
		if t.coldIdx != nil && t.coldItemCount.Load() > 0 {
			ent, _, ok, coldErr := t.lookupLiveColdItemErr(itemHash)
			if coldErr != nil {
				return queue.EnqueueResp{}, coldErr
			}
			if ok && bytes.Equal(ent.ItemID, req.ItemID) {
				return queue.EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: ent.GroupID}, queue.ErrDuplicateItem
			}
		}
		return queue.EnqueueResp{}, queue.ErrCanceled
	}
	// Fast-fail singleton lock conflict AFTER duplicate, seenRing, and tombstone
	// checks (authoritatively re-checked inside applyEnqueueLocked under cmu).
	if req.HasSingletonKey {
		checkColdDupOnSingletonConflict := func(conflictErr error) (queue.EnqueueResp, error) {
			if t.coldIdx != nil && t.coldItemCount.Load() > 0 {
				ent, _, ok, coldErr := t.lookupLiveColdItemErr(itemHash)
				if coldErr != nil {
					return queue.EnqueueResp{}, coldErr
				}
				if ok && bytes.Equal(ent.ItemID, req.ItemID) {
					return queue.EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: ent.GroupID}, queue.ErrDuplicateItem
				}
			}
			return queue.EnqueueResp{ItemIDHash: itemHash}, conflictErr
		}
		lk := singletonLockKey{ScopeL4: req.Pointer.Scope.L4, KeyHash: req.SingletonKeyHash}
		needColdCheck := false
		if t.coldIdx == nil {
			if err := t.runs.CheckCanAcquire(lk, req.GroupID); err != nil {
				st.mu.Unlock()
				rec.refs = 1
				t.releaseOverlayRec(rec)
				return queue.EnqueueResp{ItemIDHash: itemHash}, err
			}
		} else {
			seq1 := t.runOwnerSeq.Load()
			if seq1&1 != 0 {
				needColdCheck = true
			} else if err := t.runs.CheckCanAcquire(lk, req.GroupID); err != nil {
				if t.runOwnerSeq.Load() == seq1 {
					st.mu.Unlock()
					rec.refs = 1
					t.releaseOverlayRec(rec)
					return checkColdDupOnSingletonConflict(err)
				}
				needColdCheck = true
			} else if t.evictedRunCount.Load() > 0 {
				if t.coldLockBloomMayContain(ColdSingletonLockKey{ScopeL4: lk.ScopeL4, KeyHash: lk.KeyHash}) ||
					(!t.runs.isTracked(req.GroupID) && t.coldRunBloomMayContain(req.GroupID)) ||
					t.runOwnerSeq.Load() != seq1 {
					needColdCheck = true
				}
			} else if t.runOwnerSeq.Load() != seq1 {
				needColdCheck = true
			}
		}
		if needColdCheck {
			st.mu.Unlock()
			if err := t.checkCanAcquireWithCold(lk, req.GroupID); err != nil {
				rec.refs = 1
				t.releaseOverlayRec(rec)
				return checkColdDupOnSingletonConflict(err)
			}
			st.mu.Lock()
			if pe, dup := st.pendingEnqueues[itemHash]; dup {
				cleared, nextWaitErr, retErr := t.waitDuplicatePendingEnqueue(ctx, st, itemHash, pe, rec, waitErr)
				if retErr != nil {
					return queue.EnqueueResp{}, retErr
				}
				if !cleared {
					waitErr = nextWaitErr
					goto retry
				}
			}
			if ps, ok := st.ptrs[req.Pointer]; ok {
				if existing, dup := ps.hw.GetByID(itemHash); dup && t.arena.PackedItemIDMatches(existing.ArenaHandle, existing.EncodedLen, req.ItemID) {
					st.mu.Unlock()
					rec.refs = 1
					t.releaseOverlayRec(rec)
					return queue.EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: existing.GroupID}, queue.ErrDuplicateItem
				}
			}
		}
	}

	pe := newPendingEnqueueRef(req.GroupID)
	st.pendingEnqueues[itemHash] = pe
	rec.pendingEnq = pe
	st.mu.Unlock()

	s, err := t.stageEnqueues(rec, muts[len(muts)-1:], enqOff, tombEpoch)
	if err != nil {
		st.mu.Lock()
		if cur, ok := st.pendingEnqueues[itemHash]; ok && cur == pe {
			delete(st.pendingEnqueues, itemHash)
		}
		st.mu.Unlock()
		return queue.EnqueueResp{}, err
	}

	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		st.mu.Lock()
		if cur, ok := st.pendingEnqueues[itemHash]; ok && cur == pe {
			delete(st.pendingEnqueues, itemHash)
		}
		st.mu.Unlock()
		t.releaseOverlayRec(rec)
		return queue.EnqueueResp{}, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return queue.EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: out.existingGroupID}, out.err
	}

	// Update non-replicated DRAM observability sketches & rolling telemetry
	// under the single telemetry leaf mutex (per-bucket observeRawKeyLocked
	// already ran under st.mu inside applyEnqueueLocked).
	t.telemetry.RecordEnqueue(nowMS, req.Pointer, keyHash, req.KeySample)

	// Schedule deduplicated async cold spill if HeadWindow exceeded Priority
	// Flood Guard / K_hot and persistedCommitLSN covers older items so
	// foreground Enqueue never blocks on cold I/O or checkpoint coldGateMu.
	if t.cold != nil {
		t.scheduleAsyncSpill(req.Pointer)
	}

	return queue.EnqueueResp{LSN: s.LSN, ItemIDHash: itemHash}, nil
}

// waitPendingEnqueue waits until the WAL record at lsn commits and the table
// applies it, with no table lock taken.  it returns early with the log error
// when the shard is fenced or closed, or when a truncate drops the record from
// a LocalLog.  it returns ctx.Err() when ctx ends first.
func (t *Table) waitPendingEnqueue(ctx context.Context, lsn uint64) error {
	if err := t.log.WaitCommitted(ctx, lsn); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	if drv, ok := t.log.(runtimeApplyDriver); ok && drv.hasRuntime() {
		return drv.driveRuntimeApply(ctx, lsn)
	}
	t.waitStagesBelow(ctx, lsn)
	if t.committed.Load() < lsn {
		t.AdvanceCommit(lsn)
	}
	if t.appliedLSN.Load() < lsn {
		return t.Apply(lsn)
	}
	return nil
}

// waitDuplicatePendingEnqueue waits on an in-flight pendingEnqueueRef after
// releasing st.mu, or deletes a failed-stage entry in place under st.mu.
func (t *Table) waitDuplicatePendingEnqueue(ctx context.Context, st *stripe, itemHash queue.ItemKey, pe *pendingEnqueueRef, rec *overlayRec, prevWaitErr error) (clearedFailed bool, waitErr error, retErr error) {
	if pe.stagedDone.Load() && pe.lsn.Load() == unassignedPendingLSN {
		delete(st.pendingEnqueues, itemHash)
		return true, prevWaitErr, nil
	}
	st.mu.Unlock()
	rec.refs = 1
	t.releaseOverlayRec(rec)
	if prevWaitErr != nil {
		return false, prevWaitErr, prevWaitErr
	}
	stagedLSN, ok := pe.waitStaged(ctx)
	if err := ctx.Err(); err != nil {
		return false, nil, err
	}
	if ok {
		prevWaitErr = t.waitPendingEnqueue(ctx, stagedLSN)
		if err := ctx.Err(); err != nil {
			return false, prevWaitErr, err
		}
	}
	return false, prevWaitErr, nil
}

// ClaimBatch leases up to req.MaxItems due items from req.Pointer.
// In sequential mode (PointerFlagSequential / req.Sequential), at most 1 item
// may be in-progress at a time for that pointer.
func (t *Table) ClaimBatch(ctx context.Context, req queue.ClaimBatchReq) (queue.ClaimBatchResp, error) {
	if t.closed.Load() {
		return queue.ClaimBatchResp{}, queue.ErrClosed
	}
	if req.MaxItems <= 0 {
		return queue.ClaimBatchResp{}, queue.ErrInvalidArg
	}
	if req.Sequential && queue.IsFinalizePointer(req.Pointer) {
		return queue.ClaimBatchResp{}, queue.ErrInvalidArg
	}
	if len(req.ClientID) > queue.MaxClientIDBytes {
		return queue.ClaimBatchResp{}, fmt.Errorf("statestore/queue: ClientID exceeds %d bytes: %w", queue.MaxClientIDBytes, queue.ErrInvalidArg)
	}
	if req.Provisional {
		if gate, ok := t.log.(runtimeWriteGate); ok {
			if err := gate.checkPrimaryWrite(); err != nil {
				return queue.ClaimBatchResp{}, err
			}
		}
	}

	nowMS := t.stampedNowMS()
	horizonMS := nowMS + max(L0ImmediateHorizonMS, req.LookaheadMS)
	claimCutoffMS := nowMS + req.LookaheadMS

	// Fast-fail if any ancestor scope is paused (before doing L0/Cold work).
	st := t.stripeOf(req.Pointer)
	if t.scopeCtrl.IsPointerPaused(req.Pointer) {
		st.mu.Lock()
		var resp queue.ClaimBatchResp
		if ps := st.ptrs[req.Pointer]; ps != nil {
			resp.RemainingCount = t.unreservedBacklogLocked(ps)
			if minAt, ok := t.minUnreservedHotOrColdAtMSLocked(ps); ok {
				resp.NextAtMS = minAt
			}
		}
		st.mu.Unlock()
		return resp, nil
	}

	// Materialize pending finalize jobs before inspecting an empty or sparse
	// FinalizePointer so explicit ClaimBatch(FinalizePointer) drains smoothly.
	var materializeTransientErr error
	if queue.IsFinalizePointer(req.Pointer) && t.HasMaterializablePendingFinalizes() {
		_, mErr := t.MaterializePendingFinalizes(max(req.MaxItems, 64))
		if mErr != nil {
			if isFatalColdStorageErr(mErr) ||
				errors.Is(mErr, queue.ErrClosed) ||
				errors.Is(mErr, context.Canceled) ||
				errors.Is(mErr, context.DeadlineExceeded) {
				return queue.ClaimBatchResp{}, mErr
			}
			if isRetryableColdIdxErr(mErr) {
				t.recordColdIdxRetryErr(mErr)
				materializeTransientErr = mErr
			}
		}
	}

	// 0. On-demand hydration and eviction pin for evicted or unhydrated-delta
	//    pointers (off cmu and st.mu) before L0 promotion and cold refill so
	//    concurrent eviction or spilling cannot race ptr mid-claim.
	if t.coldIdx != nil || t.cold != nil {
		restoreGen := t.restoreGen.Load()
		pinnedPS, unpin, pinErr := t.pinResidentPointer(req.Pointer, restoreGen)
		if pinErr != nil {
			return queue.ClaimBatchResp{}, pinErr
		}
		if unpin != nil {
			defer unpin()
		}
		// Re-check bucket parking after hydration before doing L0/cold refill work.
		if pinnedPS != nil {
			st.mu.Lock()
			if ps := st.ptrs[req.Pointer]; ps != nil && ps.parked && nowMS < ps.wakeAtMS {
				resp := queue.ClaimBatchResp{
					RemainingCount: t.unreservedBacklogLocked(ps),
					Parked:         true,
					WakeAtMS:       ps.wakeAtMS,
				}
				st.mu.Unlock()
				return resp, nil
			}
			st.mu.Unlock()
		}
	}

	// 1. Promote any due L0 items for this pointer (off QueueOrder).
	// Short-circuit immediately when shard or pointer has 0 L0 items without
	// even acquiring QueueWheel.
	if t.l0ItemCount.Load() > 0 {
		st.mu.Lock()
		hasL0 := false
		if ps := st.ptrs[req.Pointer]; ps != nil && ps.l0Count > 0 {
			hasL0 = true
		}
		st.mu.Unlock()
		if hasL0 {
			t.promoteDueForPointer(req.Pointer, horizonMS)
		}
	}

	// 2. Cold refill runs strictly OFF QueueStripe and QueueOrder locks!
	didRefill := false
	hasRefilledHead := false
	var refilledHeadID queue.ItemKey
	if t.cold != nil {
		kHot := t.AdaptiveKHot()
		needRefill := false
		refillStrict := req.Sequential
		needWatermarkCheck := false

		shouldRefillWithWMLocked := func(ps *pointerState, coldWM0, coldWM1 int64) bool {
			coldMinWM := min(coldWM0, ps.effectiveNormalWatermarkMS(coldWM1))
			floor := min(ps.hw.coldFloorMS, coldMinWM)
			head, hasHead := t.peekMinUnreservedLocked(ps)
			unresHWLen := int(t.unreservedHotLenLocked(ps))
			if unresHWLen < kHot/2 || unresHWLen < req.MaxItems {
				return true
			}
			if hasHead && coldMinWM < head.AtMS {
				return true
			}
			if refillStrict && (!hasHead || (floor != coldqueue.EmptyWatermarkMS && floor <= head.AtMS)) {
				return true
			}
			if floor <= claimCutoffMS {
				// Priority Flood Guard: if cold has items at or earlier than the
				// claim cutoff, ensure HeadWindow contains at least req.MaxItems
				// strictly earlier than floor before claiming without refill.
				beforeCold := 0
				ps.hw.ForEach(func(e hotEntry) bool {
					if e.AtMS >= floor {
						return false
					}
					if t.prov.Has(e.ItemIDHash) {
						return true
					}
					beforeCold++
					return beforeCold < req.MaxItems
				})
				if beforeCold < req.MaxItems {
					return true
				}
			}
			return false
		}

		// Cheap stripe pre-check before touching ODirectFIFOWheelStore.mu:
		// skip ColdWatermarkMS completely when the pointer has no ColdFIFO
		// items (hot-only or coldWheel-only), when inTransit / low-HW already
		// mandate a refill, or when ColdFIFO lives in ColdStorageTierPebble
		// (ODirect FIFO is empty on shallow-tier pointers, so coldFloorMS is exact).
		st.mu.Lock()
		ps := st.ptrs[req.Pointer]
		if ps != nil {
			refillStrict = refillStrict || ps.sequential
			if ps.inTransitCount > 0 {
				// Always drain pending inTransitCold items (e.g. preserved after
				// an earlier arena-full refill + failed re-append) into HeadWindow.
				needRefill = true
			} else if ps.coldCount > ps.coldWheelCount {
				// a refill pops only the cold FIFO.  PromoteDue moves cold wheel
				// items out of the wheel when they come due.
				unresHWLen := int(t.unreservedHotLenLocked(ps))
				if unresHWLen < kHot/2 || unresHWLen < req.MaxItems {
					needRefill = true
				} else if ps.coldStorageTier == ColdStorageTierPebble {
					needRefill = shouldRefillWithWMLocked(ps, coldqueue.EmptyWatermarkMS, coldqueue.EmptyWatermarkMS)
				} else {
					needWatermarkCheck = true
				}
			}
		}
		st.mu.Unlock()

		if needWatermarkCheck {
			ptrHash := req.Pointer.PointerHash()
			coldWM0 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority)
			coldWM1 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)

			st.mu.Lock()
			ps = st.ptrs[req.Pointer]
			if ps != nil {
				refillStrict = req.Sequential || ps.sequential
				if ps.inTransitCount > 0 {
					needRefill = true
				} else if ps.coldCount > ps.coldWheelCount {
					needRefill = shouldRefillWithWMLocked(ps, coldWM0, coldWM1)
				}
			}
			st.mu.Unlock()
		}
		if needRefill {
			if err := t.refillPointerFromColdOpts(ctx, req.Pointer, kHot, req.MaxItems, refillStrict); err != nil {
				return queue.ClaimBatchResp{}, err
			}
			didRefill = true
			if refillStrict {
				st.mu.Lock()
				if psCur := st.ptrs[req.Pointer]; psCur != nil {
					if h, ok := t.peekMinUnreservedLocked(psCur); ok {
						refilledHeadID = h.ItemIDHash
						hasRefilledHead = true
					}
				}
				st.mu.Unlock()
			}
		}
	}

	ttlMS := req.LeaseTTLMS
	if ttlMS <= 0 {
		if req.Provisional {
			ttlMS = t.defaultProvTTLMS
		} else {
			ttlMS = t.defaultLeaseTTL
		}
	}
	leaseExpMS := nowMS + ttlMS

	var (
		ps           *pointerState
		needUnpark   bool
		lastUnparked int64
		seqMode      bool
		due          []hotEntry
	)
	for eqRetry := 0; ; eqRetry++ {
		st.mu.Lock()
		ps = st.ptrs[req.Pointer]
		if ps == nil {
			st.mu.Unlock()
			if materializeTransientErr != nil && t.evictedPendingFinCount.Load() > 0 {
				return queue.ClaimBatchResp{}, materializeTransientErr
			}
			return queue.ClaimBatchResp{}, nil
		}

		// Re-check scope pause under stripe lock before claiming or staging.
		if t.scopeCtrl.IsPointerPaused(req.Pointer) {
			resp := queue.ClaimBatchResp{RemainingCount: t.unreservedBacklogLocked(ps)}
			if minAt, ok := t.minUnreservedHotOrColdAtMSLocked(ps); ok {
				resp.NextAtMS = minAt
			}
			st.mu.Unlock()
			return resp, nil
		}

		// Check bucket parking state.
		needUnpark = false
		lastUnparked = ps.lastUnparkedAtMS
		if ps.parked {
			if nowMS < ps.wakeAtMS {
				resp := queue.ClaimBatchResp{
					RemainingCount: t.unreservedBacklogLocked(ps),
					Parked:         true,
					WakeAtMS:       ps.wakeAtMS,
				}
				st.mu.Unlock()
				return resp, nil
			}
			needUnpark = true
			lastUnparked = nowMS
		}

		seqMode = ps.sequential || req.Sequential
		if seqMode {
			if ps.inProgCount > 0 || t.volatileProvCountLocked(ps) > 0 {
				resp := queue.ClaimBatchResp{RemainingCount: t.unreservedBacklogLocked(ps)}
				if minAt, ok := t.minUnreservedHotOrColdAtMSLocked(ps); ok {
					resp.NextAtMS = minAt
				}
				st.mu.Unlock()
				return resp, nil
			}
			if _, busy := st.pendingSeqClaim[req.Pointer]; busy {
				resp := queue.ClaimBatchResp{RemainingCount: t.unreservedBacklogLocked(ps)}
				if minAt, ok := t.minUnreservedHotOrColdAtMSLocked(ps); ok {
					resp.NextAtMS = minAt
				}
				st.mu.Unlock()
				return resp, nil
			}
		}

		maxTake := req.MaxItems
		if seqMode && maxTake > 1 {
			maxTake = 1
		}

		due = ps.hw.PeekDue(maxTake, claimCutoffMS, func(id queue.ItemKey) bool {
			if _, pending := st.pendingClaims[id]; pending {
				return true
			}
			return t.prov.Has(id)
		}, nil)

		if seqMode && len(due) > 0 {
			// Preserve strict sequential ordering under Arena pressure: never lease
			// a newer hot item while cold FIFO or in-transit cold items precede it.
			if ps.inTransitCount > 0 || (ps.coldCount > ps.coldWheelCount && ps.hw.coldFloorMS != coldqueue.EmptyWatermarkMS && ps.hw.coldFloorMS < due[0].AtMS) {
				st.mu.Unlock()
				return queue.ClaimBatchResp{}, queue.ErrArenaFull
			}
			// If a concurrent enqueue/cancel changed due[0] at the exact coldFloorMS
			// boundary without a refill validating equal-AtMS ItemIDHash order,
			// refill once before claiming.
			if t.cold != nil && ps.coldCount > ps.coldWheelCount && ps.hw.coldFloorMS != coldqueue.EmptyWatermarkMS && ps.hw.coldFloorMS == due[0].AtMS {
				if !didRefill || (hasRefilledHead && due[0].ItemIDHash != refilledHeadID) {
					st.mu.Unlock()
					if eqRetry >= 2 {
						return queue.ClaimBatchResp{}, queue.ErrArenaFull
					}
					if err := t.refillPointerFromColdOpts(ctx, req.Pointer, t.AdaptiveKHot(), req.MaxItems, true); err != nil {
						return queue.ClaimBatchResp{}, err
					}
					didRefill = true
					st.mu.Lock()
					hasRefilledHead = false
					if psCur := st.ptrs[req.Pointer]; psCur != nil {
						if h, ok := t.peekMinUnreservedLocked(psCur); ok {
							refilledHeadID = h.ItemIDHash
							hasRefilledHead = true
						}
					}
					st.mu.Unlock()
					continue
				}
			}
		}
			// If a direct caller hit an expired replicated park before UnparkExpired
			// ran on the volatile provisional path, clear the expired park via WAL
			// first, then loop back so all checks (pause, fresh park, sequential
			// coldFloorMS/inTransitCount, PeekDue) re-run under st.mu.
			if req.Provisional && needUnpark {
				st.mu.Unlock()
				unparkMut := Mutation{
					Op:                  OpUnparkBucket,
					GroupScope:          req.Pointer.Scope.L4,
					Pointer:             req.Pointer,
					HasPointer:          true,
					ConditionalOnExpiry: true,
					NowMS:               nowMS,
				}
				rec, err := t.prepareOverlayRec([]Mutation{unparkMut}, true)
				if err != nil {
					return queue.ClaimBatchResp{}, err
				}
				s, err := t.stagePreparedBypassLocked(rec)
				if err != nil {
					return queue.ClaimBatchResp{}, err
				}
				if finErr := t.log.Finish(ctx, s); finErr != nil {
					t.releaseOverlayRec(rec)
					return queue.ClaimBatchResp{}, finErr
				}
				out := t.waitOverlayOutcome(s.LSN, rec)
				t.releaseOverlayRec(rec)
				if out != nil && out.err != nil {
					return queue.ClaimBatchResp{}, out.err
				}
				continue
			}
			break
		}

		if len(due) == 0 {
			backlog := t.unreservedBacklogLocked(ps)
			resp := queue.ClaimBatchResp{RemainingCount: backlog}
			if minAt, ok := t.minUnreservedHotOrColdAtMSLocked(ps); ok {
				resp.NextAtMS = minAt
			}
			st.mu.Unlock()
			if materializeTransientErr != nil && t.evictedPendingFinCount.Load() > 0 {
				return queue.ClaimBatchResp{}, materializeTransientErr
			}
			return resp, nil
		}

		// Volatile provisional path: reserve items in primary-local DRAM with
		// zero WAL writes (ConfirmLease writes the single replicated OpClaim).
		if req.Provisional {
			// Re-verify primary write gate under st.mu before reserving in DRAM so
			// a concurrent Fence() cannot leave reservations on a fenced shard.
			if gate, ok := t.log.(runtimeWriteGate); ok {
				if err := gate.checkPrimaryWrite(); err != nil {
					st.mu.Unlock()
					return queue.ClaimBatchResp{}, err
				}
			}
			maxRespBytes := overlayMaxPayload / 2
			cidLen := min(len(req.ClientID), queue.MaxClientIDBytes)
			baseRespFixed := 1 + queue.PointerKeyWireLen + 16 + 8 + 8 + 16 + 8 + 1 + 1 + cidLen +
				16 + 8 + 8 + 2 + 4 + 4 + 4 + 16
			if req.LookaheadMS != 0 {
				baseRespFixed += 8
			}
			var respBytes int
			clientIDBytes := []byte(req.ClientID)
			claimed := make([]queue.ClaimedItem, 0, len(due))
			wasAwaiting := ps.awaitingConfirmLocked()
			for _, e := range due {
				itemRespBytes := baseRespFixed + int(e.EncodedLen)
				if len(claimed) > 0 && respBytes+itemRespBytes > maxRespBytes {
					break
				}
				idBytes, ckBytes, plBytes, readErr := t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
				if readErr != nil {
					for _, c := range claimed {
						if _, del := t.prov.DeleteIfToken(c.ItemIDHash, c.LeaseToken); del {
							ps.decProvisionalLocked()
						}
					}
					if ps.provisionalCount > 0 {
						ps.provisionalLeaseUntilMS = t.prov.MaxExpiryForPointer(req.Pointer)
					}
					st.mu.Unlock()
					return queue.ClaimBatchResp{}, readErr
				}
			pe := provEntry{
				Pointer:             req.Pointer,
				ItemIDHash:          e.ItemIDHash,
				GroupID:             e.GroupID,
				AtMS:                e.AtMS,
				EnqueueLSN:          e.EnqueueLSN,
				ExpectedMutLSN:      e.mutLSN(),
				Flags:               e.Flags,
				Attempt:             e.Attempt,
				ScavengeCount:       e.ScavengeCount,
				ProvisionalExpiries: e.ProvisionalExpiries,
				ClaimedAtMS:         nowMS,
				LeaseExpiresAtMS:    leaseExpMS,
				OwnerID:             req.OwnerID,
				Sequential:          seqMode,
				LookaheadMS:         req.LookaheadMS,
			}
			pe.ClientIDLen = setFixedClientID(&pe.ClientID, clientIDBytes)
			tok, reserved := t.prov.Reserve(pe)
			if !reserved {
				continue
			}
			ps.addProvisionalLocked(leaseExpMS)
			respBytes += itemRespBytes
			sysLat, sojLat := computeClaimLatency(nowMS, e.AtMS, lastUnparked)
			claimed = append(claimed, queue.ClaimedItem{
				Pointer:             req.Pointer,
				ItemID:              idBytes,
				ItemIDHash:          e.ItemIDHash,
				GroupID:             e.GroupID,
				AtMS:                e.AtMS,
				EnqueueLSN:          e.EnqueueLSN,
				Flags:               e.Flags,
				ConstraintKeys:      ckBytes,
				Payload:             plBytes,
				LeaseToken:          tok,
				LeaseExpiresAtMS:    leaseExpMS,
				ClientID:            pe.clientIDString(),
				Provisional:         true,
				Attempt:             e.Attempt,
				ScavengeCount:       e.ScavengeCount,
				ProvisionalExpiries: e.ProvisionalExpiries,
				SystemLatencyMS:     sysLat,
				SojournLatencyMS:    sojLat,
			})
		}
		var events []queue.ReadyEvent
		var notifyExternal bool
		if len(claimed) > 0 {
			st.touchPointerLRULocked(ps, t.lruAccessSeq.Add(1))
			if t.recordUnhydratedAwaitingTransitionLocked(ps, wasAwaiting, &events) {
				notifyExternal = true
			}
			t.updatePointerReadinessLocked(ps, &events)
		}
		rem := t.unreservedBacklogLocked(ps)
		var nextAt int64
		if m, ok := t.minUnreservedHotOrColdAtMSLocked(ps); ok {
			nextAt = m
		}
		st.mu.Unlock()
		t.emitEvents(events)
		if notifyExternal {
			t.notifyExternalReady()
		}
		t.telemetry.RecordClaimBatch(nowMS, req.Pointer, claimed)
		return queue.ClaimBatchResp{
			Items:          claimed,
			RemainingCount: rem,
			NextAtMS:       nextAt,
		}, nil
	}

	muts := make([]Mutation, 0, len(due)+1)
	maxBatchWire := overlayMaxPayload / 2
	// Even though Always-Lean OpClaim omits item payloads from the WAL record
	// (~200 B/claim), ClaimBatchResp / ClaimWorkResp still returns full item
	// payloads over RPC (MaxQueueBulkResponseBytes = 32 MiB, tcp.MaxBulkFrameBytes
	// = 40 MiB). Cap cumulative response payload bytes at overlayMaxPayload/2
	// (16 MiB) — always allowing at least 1 item — so committed leases can never
	// be stranded by a post-commit oversized RPC response.
	maxRespBytes := overlayMaxPayload / 2
	batchWire := 0
	respBytes := 0
	if needUnpark {
		unparkMut := Mutation{
			Op:                  OpUnparkBucket,
			GroupScope:          req.Pointer.Scope.L4,
			Pointer:             req.Pointer,
			HasPointer:          true,
			ConditionalOnExpiry: true,
			NowMS:               nowMS,
		}
		batchWire += mutationWireLen(&unparkMut)
		muts = append(muts, unparkMut)
	}

	// Exact fixed lean OpClaim wire overhead (excluding optional ExpectedMutLSN(8)).
	cidLen := min(len(req.ClientID), queue.MaxClientIDBytes)
	baseClaimFixed := 1 + queue.PointerKeyWireLen + 16 + 8 + 8 + 16 + 8 + 1 + 1 + cidLen +
		16 + 8 + 8 + 2 + 4 + 4 + 4
	if req.LookaheadMS != 0 {
		baseClaimFixed += 8
	}
	// Fixed ClaimedItem wire overhead in ClaimBatchResp / ClaimWorkResp
	// (excluding e.EncodedLen which equals idLen(2)+id+ckLen(4)+ck+plLen(4)+pl).
	baseRespFixed := baseClaimFixed + 16

	type stagedClaimRef struct {
		itemIDHash queue.ItemKey
		leaseToken uint64
	}
	stagedClaims := make([]stagedClaimRef, 0, len(due))
	clientIDBytes := []byte(req.ClientID)
	for _, e := range due {
		estLen := baseClaimFixed
		if e.mutLSN() != 0 {
			estLen += 8
		}
		itemRespBytes := baseRespFixed + int(e.EncodedLen)
		if len(stagedClaims) > 0 && (batchWire+estLen > maxBatchWire || respBytes+itemRespBytes > maxRespBytes) {
			break
		}
		tok := t.allocLeaseToken()
		candMut := Mutation{
			Op:                  OpClaim,
			Pointer:             req.Pointer,
			GroupID:             e.GroupID,
			ItemIDHash:          e.ItemIDHash,
			AtMS:                e.AtMS,
			EnqueueLSN:          e.EnqueueLSN,
			ExpectedMutLSN:      e.mutLSN(),
			LookaheadMS:         req.LookaheadMS,
			Flags:               e.Flags,
			Attempt:             e.Attempt,
			ScavengeCount:       e.ScavengeCount,
			ProvisionalExpiries: e.ProvisionalExpiries,
			LeaseToken:          tok,
			LeaseExpiresAt:      leaseExpMS,
			OwnerID:             req.OwnerID,
			ClientID:            clientIDBytes,
			Sequential:          seqMode,
			NowMS:               nowMS,
		}
		mLen := mutationWireLen(&candMut)
		if len(stagedClaims) > 0 && batchWire+mLen > maxBatchWire {
			break
		}
		batchWire += mLen
		respBytes += itemRespBytes
		muts = append(muts, candMut)
		stagedClaims = append(stagedClaims, stagedClaimRef{
			itemIDHash: e.ItemIDHash,
			leaseToken: tok,
		})
	}

	// Record in-flight pending claim refs BEFORE releasing st.mu so concurrent
	// ClaimBatch/eviction/prune observes them while WAL encoding + staging runs
	// off st.mu.
	claimRef := &pendingClaimRef{}
	claimRef.lsn.Store(unassignedPendingLSN)
	for _, c := range stagedClaims {
		st.pendingClaims[c.itemIDHash] = claimRef
	}
	if seqMode {
		st.pendingSeqClaim[req.Pointer] = claimRef
	}
	st.mu.Unlock()

	clearClaimRefs := func() {
		st.mu.Lock()
		for _, c := range stagedClaims {
			if cur, ok := st.pendingClaims[c.itemIDHash]; ok && cur == claimRef {
				delete(st.pendingClaims, c.itemIDHash)
			}
		}
		if seqMode {
			if cur, ok := st.pendingSeqClaim[req.Pointer]; ok && cur == claimRef {
				delete(st.pendingSeqClaim, req.Pointer)
			}
		}
		st.mu.Unlock()
	}

	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		clearClaimRefs()
		return queue.ClaimBatchResp{}, err
	}
	rec.pendingClaim = claimRef
	sim.BuggifyYield("queue.claim.before_stage")

	s, err := t.stagePreparedBypassLocked(rec)
	if err != nil {
		clearClaimRefs()
		return queue.ClaimBatchResp{}, err
	}

	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		clearClaimRefs()
		t.releaseOverlayRec(rec)
		return queue.ClaimBatchResp{}, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return queue.ClaimBatchResp{}, out.err
	}

	// Use authoritative committed outcome when available (guards against
	// concurrent ParkBucket, Cancel, or competing ClaimBatch committed before OpClaim).
	var liveClaimed []queue.ClaimedItem
	if out != nil {
		liveClaimed = out.claimed
	} else {
		liveClaimed = make([]queue.ClaimedItem, 0, len(stagedClaims))
		for _, c := range stagedClaims {
			if ip, ok := t.inProg.Validate(c.itemIDHash, c.leaseToken); ok {
				idBytes, ckBytes, plBytes, readErr := t.arena.ReadPackedItemCopy(ip.ArenaHandle, ip.EncodedLen)
				if readErr != nil {
					return queue.ClaimBatchResp{}, readErr
				}
				sysLat, sojLat := computeClaimLatency(nowMS, ip.AtMS, lastUnparked)
				liveClaimed = append(liveClaimed, queue.ClaimedItem{
					Pointer:             ip.Pointer,
					ItemID:              idBytes,
					ItemIDHash:          ip.ItemIDHash,
					GroupID:             ip.GroupID,
					AtMS:                ip.AtMS,
					EnqueueLSN:          ip.EnqueueLSN,
					Flags:               ip.Flags,
					ConstraintKeys:      ckBytes,
					Payload:             plBytes,
					LeaseToken:          ip.LeaseToken,
					LeaseExpiresAtMS:    ip.LeaseExpiresAtMS,
					ClientID:            ip.clientIDString(),
					Provisional:         false,
					Attempt:             ip.Attempt,
					ScavengeCount:       ip.ScavengeCount,
					ProvisionalExpiries: ip.ProvisionalExpiries,
					SystemLatencyMS:     sysLat,
					SojournLatencyMS:    sojLat,
				})
			}
		}
	}
	t.telemetry.RecordClaimBatch(nowMS, req.Pointer, liveClaimed)

	st.mu.Lock()
	var rem int64
	var nextAt int64
	var parked bool
	var wakeAt int64
	if ps := st.ptrs[req.Pointer]; ps != nil {
		rem = t.unreservedBacklogLocked(ps)
		if m, ok := t.minUnreservedHotOrColdAtMSLocked(ps); ok {
			nextAt = m
		}
		if len(liveClaimed) == 0 && ps.parked {
			parked = true
			wakeAt = ps.wakeAtMS
		}
	}
	st.mu.Unlock()

	return queue.ClaimBatchResp{
		Items:          liveClaimed,
		RemainingCount: rem,
		NextAtMS:       nextAt,
		Parked:         parked,
		WakeAtMS:       wakeAt,
	}, nil
}

// ConfirmLease transitions a provisional lease (Provisional: true -> false)
// and extends its expiry by req.LeaseTTLMS (defaults to DefaultLeaseTTLMS).
func (t *Table) ConfirmLease(ctx context.Context, req queue.ConfirmLeaseReq) error {
	_, err := t.ConfirmLeaseWithExpiry(ctx, req)
	return err
}

// ConfirmLeaseWithExpiry transitions a provisional lease (Provisional: true -> false)
// and extends its expiry by req.LeaseTTLMS (defaults to DefaultLeaseTTLMS),
// returning the committed server LeaseExpiresAtMS.
func (t *Table) ConfirmLeaseWithExpiry(ctx context.Context, req queue.ConfirmLeaseReq) (int64, error) {
	return t.confirmLeaseWithExpiry(ctx, req, nil)
}

func (t *Table) confirmLeaseWithExpiry(ctx context.Context, req queue.ConfirmLeaseReq, scopeOut *queue.ScopePath) (int64, error) {
	if t.closed.Load() {
		return 0, queue.ErrClosed
	}
	if req.LeaseToken == 0 {
		return 0, queue.ErrInvalidArg
	}
	if scopeOut != nil {
		if cur, ok := t.inProg.Validate(req.ItemIDHash, req.LeaseToken); ok {
			*scopeOut = cur.Pointer.Scope
		} else if pe, ok := t.prov.Validate(req.ItemIDHash, req.LeaseToken); ok {
			*scopeOut = pe.Pointer.Scope
		}
	}
	resp, err := t.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{req},
	})
	if err != nil {
		return 0, err
	}
	if len(resp.Results) == 0 {
		return 0, queue.ErrInvalidLease
	}
	if resp.Results[0].Err != nil {
		return 0, resp.Results[0].Err
	}
	return resp.Results[0].LeaseExpiresAtMS, nil
}

// ConfirmLeaseBatch promotes multiple volatile provisional reservations into
// replicated confirmed leases in a single WAL record ([OpClaim(Confirm: true)×k],
// optionally followed by OpParkBucket when req.Park is set), preserving input
// order in resp.Results. Already-confirmed matching tokens succeed idempotently
// without writing a WAL record. Invalid, expired, missing, canceled, or
// duplicate items within the batch fail per-item without aborting valid items;
// if no mutations need writing (and no park is requested), no WAL record is
// written.
func (t *Table) ConfirmLeaseBatch(ctx context.Context, req queue.ConfirmLeaseBatchReq) (queue.ConfirmLeaseBatchResp, error) {
	if t.closed.Load() {
		return queue.ConfirmLeaseBatchResp{}, queue.ErrClosed
	}
	if gate, ok := t.log.(runtimeWriteGate); ok {
		if err := gate.checkPrimaryWrite(); err != nil {
			return queue.ConfirmLeaseBatchResp{}, err
		}
	}
	n := len(req.Items)
	hasPark := req.Park != nil && (req.Park.WakeAtMS > 0 || req.Park.TTLMS > 0) && !queue.IsFinalizePointer(req.Park.Pointer)
	if n == 0 && !hasPark {
		return queue.ConfirmLeaseBatchResp{}, nil
	}
	if n > queue.MaxLeaseBatchItems {
		return queue.ConfirmLeaseBatchResp{}, queue.ErrInvalidArg
	}

	type stagedConfirm struct {
		inputIdx       int
		leaseExpiresAt int64
		itemIDHash     queue.ItemKey
		leaseToken     uint64
		clientID       string
		curClientID    string
	}

	nowMS := t.stampedNowMS()
	results := make([]queue.ConfirmLeaseItemResult, n)
	mutCap := n
	if hasPark {
		mutCap++
	}
	muts := make([]Mutation, 0, mutCap)
	staged := make([]stagedConfirm, 0, n)
	seen := make(map[queue.ItemKey]struct{}, n)
	hasTombstones := t.tombstones.HasAny()

	for i := range req.Items {
		item := &req.Items[i]
		if _, dup := seen[item.ItemIDHash]; dup {
			results[i].Err = queue.ErrInvalidArg
			continue
		}
		seen[item.ItemIDHash] = struct{}{}
		if item.LeaseToken == 0 {
			results[i].Err = queue.ErrInvalidArg
			continue
		}

		// 1. Idempotent retry: token already confirmed into replicated inProg.
		var cur InProgEntry
		var inInProg bool
		t.inProg.WithEntry(item.ItemIDHash, func(e InProgEntry) {
			cur = e
			inInProg = true
		})
		if inInProg {
			if cur.LeaseToken != item.LeaseToken {
				cid := item.ClientID
				if cid == "" {
					cid = cur.clientIDString()
				}
				t.telemetry.RecordStaleTokenReject(nowMS, cid)
				results[i].Err = queue.ErrInvalidLease
				continue
			}
			if cur.Flags&queue.ItemFlagFinalize == 0 && hasTombstones {
				gLSN, gc := t.tombstones.IsGroupCanceled(cur.GroupID)
				iLSN, ic := t.tombstones.IsItemCanceled(item.ItemIDHash)
				if (gc && cur.EnqueueLSN <= gLSN) || (ic && cur.EnqueueLSN <= iLSN) {
					results[i].Err = queue.ErrCanceled
					continue
				}
			}
			results[i].LeaseExpiresAtMS = cur.LeaseExpiresAtMS
			continue
		}

		// 2. Active primary-local volatile provisional reservation.
		pe, ok := t.prov.Validate(item.ItemIDHash, item.LeaseToken)
		if !ok {
			if hasTombstones {
				if _, itemCanceled := t.tombstones.IsItemCanceled(item.ItemIDHash); itemCanceled {
					results[i].Err = queue.ErrCanceled
					continue
				}
			}
			cid := item.ClientID
			if cid == "" {
				if existing, exists := t.prov.Get(item.ItemIDHash); exists {
					cid = existing.clientIDString()
				}
			}
			t.telemetry.RecordStaleTokenReject(nowMS, cid)
			results[i].Err = queue.ErrInvalidLease
			continue
		}
		if pe.Flags&queue.ItemFlagFinalize == 0 && hasTombstones {
			gLSN, gc := t.tombstones.IsGroupCanceled(pe.GroupID)
			iLSN, ic := t.tombstones.IsItemCanceled(item.ItemIDHash)
			if (gc && pe.EnqueueLSN <= gLSN) || (ic && pe.EnqueueLSN <= iLSN) {
				results[i].Err = queue.ErrCanceled
				continue
			}
		}

		ttl := item.LeaseTTLMS
		if ttl <= 0 {
			ttl = t.defaultLeaseTTL
		}
		leaseExpiresAt := nowMS + ttl
		cidStr := item.ClientID
		if cidStr == "" {
			cidStr = pe.clientIDString()
		}
		muts = append(muts, Mutation{
			Op:                  OpClaim,
			Confirm:             true,
			Pointer:             pe.Pointer,
			GroupID:             pe.GroupID,
			ItemIDHash:          pe.ItemIDHash,
			AtMS:                pe.AtMS,
			EnqueueLSN:          pe.EnqueueLSN,
			ExpectedMutLSN:      pe.ExpectedMutLSN,
			LookaheadMS:         pe.LookaheadMS,
			Flags:               pe.Flags,
			Attempt:             pe.Attempt,
			ScavengeCount:       pe.ScavengeCount,
			ProvisionalExpiries: pe.ProvisionalExpiries,
			LeaseToken:          pe.LeaseToken,
			LeaseExpiresAt:      leaseExpiresAt,
			OwnerID:             pe.OwnerID,
			ClientID:            []byte(cidStr),
			Sequential:          pe.Sequential,
			NowMS:               nowMS,
		})
		staged = append(staged, stagedConfirm{
			inputIdx:       i,
			leaseExpiresAt: leaseExpiresAt,
			itemIDHash:     item.ItemIDHash,
			leaseToken:     item.LeaseToken,
			clientID:       item.ClientID,
			curClientID:    pe.clientIDString(),
		})
	}

	parkPending := false
	if hasPark {
		wake := clampParkWakeAtMS(nowMS, req.Park.WakeAtMS, req.Park.TTLMS, t.maxParkTTLMS)
		muts = append(muts, Mutation{
			Op:       OpParkBucket,
			Pointer:  req.Park.Pointer,
			WakeAtMS: wake,
			NowMS:    nowMS,
		})
		t.pendingParkCount.Add(1)
		parkPending = true
		defer func() {
			if parkPending {
				t.pendingParkCount.Add(-1)
			}
		}()
	}

	if len(muts) == 0 {
		// Re-check write gate before returning a zero-WAL idempotent or
		// pre-rejected response so a fenced primary never answers from stale DRAM.
		if gate, ok := t.log.(runtimeWriteGate); ok {
			if err := gate.checkPrimaryWrite(); err != nil {
				return queue.ConfirmLeaseBatchResp{}, err
			}
		}
		return queue.ConfirmLeaseBatchResp{Results: results}, nil
	}

	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		return queue.ConfirmLeaseBatchResp{}, err
	}
	s, err := t.stagePreparedBypassLocked(rec)
	if parkPending {
		parkPending = false
		t.pendingParkCount.Add(-1)
	}
	if err != nil {
		return queue.ConfirmLeaseBatchResp{}, err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return queue.ConfirmLeaseBatchResp{}, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return queue.ConfirmLeaseBatchResp{}, out.err
	}

	for mutIdx, st := range staged {
		var opErr error
		if out != nil {
			opErr = out.mutErrAt(len(muts), mutIdx)
		} else if _, ok := t.inProg.Validate(st.itemIDHash, st.leaseToken); !ok {
			opErr = queue.ErrInvalidLease
		}
		if opErr != nil {
			if errors.Is(opErr, queue.ErrInvalidLease) {
				cid := st.clientID
				if cid == "" {
					cid = st.curClientID
				}
				t.telemetry.RecordStaleTokenReject(nowMS, cid)
			}
			results[st.inputIdx].Err = opErr
			continue
		}
		results[st.inputIdx].LeaseExpiresAtMS = st.leaseExpiresAt
	}
	if hasPark {
		t.telemetry.RecordPark(nowMS, req.Park.Pointer)
		if t.cold != nil {
			t.maybeSpillPointer(req.Park.Pointer)
		}
	}
	return queue.ConfirmLeaseBatchResp{Results: results}, nil
}

// ExtendLease extends (and optionally confirms) an active lease.
func (t *Table) ExtendLease(ctx context.Context, req queue.ExtendLeaseReq) error {
	_, err := t.ExtendLeaseWithExpiry(ctx, req)
	return err
}

// ExtendLeaseWithExpiry extends (and optionally confirms) an active lease and
// returns the committed server LeaseExpiresAtMS.
func (t *Table) ExtendLeaseWithExpiry(ctx context.Context, req queue.ExtendLeaseReq) (int64, error) {
	return t.extendLeaseWithExpiry(ctx, req, nil)
}

func (t *Table) extendLeaseWithExpiry(ctx context.Context, req queue.ExtendLeaseReq, scopeOut *queue.ScopePath) (int64, error) {
	if t.closed.Load() {
		return 0, queue.ErrClosed
	}
	if req.LeaseToken == 0 || req.NewLeaseTTLMS <= 0 {
		return 0, queue.ErrInvalidArg
	}
	if req.Confirm {
		// If the lease is not yet confirmed in t.inProg, route to ConfirmLease
		// (commits OpClaim{Confirm: true} from t.prov). If it is already in
		// t.inProg, fall through so ExtendLease(Confirm: true) still extends
		// the confirmed lease's TTL.
		if _, alreadyConfirmed := t.inProg.Get(req.ItemIDHash); !alreadyConfirmed {
			return t.confirmLeaseWithExpiry(ctx, queue.ConfirmLeaseReq{
				ItemIDHash: req.ItemIDHash,
				LeaseToken: req.LeaseToken,
				LeaseTTLMS: req.NewLeaseTTLMS,
				ClientID:   req.ClientID,
			}, scopeOut)
		}
	}
	nowMS := t.stampedNowMS()
	cur, ok := t.inProg.Get(req.ItemIDHash)
	if !ok {
		if t.tombstones.HasAny() {
			if _, itemCanceled := t.tombstones.IsItemCanceled(req.ItemIDHash); itemCanceled {
				return 0, queue.ErrCanceled
			}
		}
		t.telemetry.RecordStaleTokenReject(nowMS, req.ClientID)
		return 0, queue.ErrInvalidLease
	}
	if cur.LeaseToken != req.LeaseToken {
		cid := req.ClientID
		if cid == "" {
			cid = cur.clientIDString()
		}
		t.telemetry.RecordStaleTokenReject(nowMS, cid)
		return 0, queue.ErrInvalidLease
	}
	if scopeOut != nil {
		*scopeOut = cur.Pointer.Scope
	}
	if cur.Flags&queue.ItemFlagFinalize == 0 && t.tombstones.HasAny() {
		gLSN, gc := t.tombstones.IsGroupCanceled(cur.GroupID)
		iLSN, ic := t.tombstones.IsItemCanceled(req.ItemIDHash)
		if (gc && cur.EnqueueLSN <= gLSN) || (ic && cur.EnqueueLSN <= iLSN) {
			return 0, queue.ErrCanceled
		}
	}

	leaseExpiresAt := nowMS + req.NewLeaseTTLMS
	mut := Mutation{
		Op:             OpExtendLease,
		ItemIDHash:     req.ItemIDHash,
		LeaseToken:     req.LeaseToken,
		LeaseExpiresAt: leaseExpiresAt,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return 0, err
	}
	s, err := t.stagePreparedBypassLocked(rec)
	if err != nil {
		return 0, err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return 0, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil {
		if out.err != nil {
			return 0, out.err
		}
		if opErr := out.mutErrAt(1, 0); opErr != nil {
			if errors.Is(opErr, queue.ErrInvalidLease) {
				cid := req.ClientID
				if cid == "" {
					cid = cur.clientIDString()
				}
				t.telemetry.RecordStaleTokenReject(nowMS, cid)
			}
			return 0, opErr
		}
	}
	return leaseExpiresAt, nil
}

// AckLease permanently acknowledges and removes an active lease.
func (t *Table) AckLease(ctx context.Context, req queue.AckLeaseReq) error {
	return t.ackLease(ctx, req, nil)
}

func (t *Table) ackLease(ctx context.Context, req queue.AckLeaseReq, scopeOut *queue.ScopePath) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	if req.LeaseToken == 0 || req.IdempotencyTTLMS < 0 {
		return queue.ErrInvalidArg
	}
	nowMS := t.stampedNowMS()
	cur, ok := t.inProg.Validate(req.ItemIDHash, req.LeaseToken)
	if !ok {
		cid := req.ClientID
		if cid == "" {
			if existing, exists := t.inProg.Get(req.ItemIDHash); exists {
				cid = existing.clientIDString()
			}
		}
		t.telemetry.RecordStaleTokenReject(nowMS, cid)
		return queue.ErrInvalidLease
	}
	if scopeOut != nil {
		*scopeOut = cur.Pointer.Scope
	}

	mut := Mutation{
		Op:               OpAckLease,
		ItemIDHash:       req.ItemIDHash,
		LeaseToken:       req.LeaseToken,
		NowMS:            nowMS,
		IdempotencyTTLMS: req.IdempotencyTTLMS,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedBypassLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil {
		if out.err != nil {
			return out.err
		}
		if opErr := out.mutErrAt(1, 0); opErr != nil {
			if errors.Is(opErr, queue.ErrInvalidLease) {
				cid := req.ClientID
				if cid == "" {
					cid = cur.clientIDString()
				}
				t.telemetry.RecordStaleTokenReject(nowMS, cid)
			}
			return opErr
		}
	}
	if out == nil || out.acked {
		execMS := nowMS - cur.ClaimedAtMS
		t.telemetry.RecordAck(nowMS, cur.Pointer, execMS)
	}
	return nil
}

// AckLeaseBatch permanently acknowledges and removes multiple active leases in
// a single WAL record, preserving input order in resp.Results. Invalid,
// expired, missing, or duplicate items within the batch fail per-item without
// aborting valid items; if no items are valid, no WAL record is written.
func (t *Table) AckLeaseBatch(ctx context.Context, req queue.AckLeaseBatchReq) (queue.AckLeaseBatchResp, error) {
	if t.closed.Load() {
		return queue.AckLeaseBatchResp{}, queue.ErrClosed
	}
	n := len(req.Items)
	if n == 0 {
		return queue.AckLeaseBatchResp{}, nil
	}
	if n > queue.MaxLeaseBatchItems {
		return queue.AckLeaseBatchResp{}, queue.ErrInvalidArg
	}

	type stagedAck struct {
		inputIdx    int
		pointer     queue.PointerKey
		claimedAtMS int64
		clientID    string
		curClientID string
	}

	nowMS := t.stampedNowMS()
	results := make([]queue.AckLeaseItemResult, n)
	muts := make([]Mutation, 0, n)
	staged := make([]stagedAck, 0, n)
	seen := make(map[queue.ItemKey]struct{}, n)

	for i := range req.Items {
		item := &req.Items[i]
		if _, dup := seen[item.ItemIDHash]; dup {
			results[i].Err = queue.ErrInvalidArg
			continue
		}
		seen[item.ItemIDHash] = struct{}{}
		if item.LeaseToken == 0 || item.IdempotencyTTLMS < 0 {
			results[i].Err = queue.ErrInvalidArg
			continue
		}
		cur, ok := t.inProg.Validate(item.ItemIDHash, item.LeaseToken)
		if !ok {
			cid := item.ClientID
			if cid == "" {
				if existing, exists := t.inProg.Get(item.ItemIDHash); exists {
					cid = existing.clientIDString()
				}
			}
			t.telemetry.RecordStaleTokenReject(nowMS, cid)
			results[i].Err = queue.ErrInvalidLease
			continue
		}
		muts = append(muts, Mutation{
			Op:               OpAckLease,
			ItemIDHash:       item.ItemIDHash,
			LeaseToken:       item.LeaseToken,
			NowMS:            nowMS,
			IdempotencyTTLMS: item.IdempotencyTTLMS,
		})
		staged = append(staged, stagedAck{
			inputIdx:    i,
			pointer:     cur.Pointer,
			claimedAtMS: cur.ClaimedAtMS,
			clientID:    item.ClientID,
			curClientID: cur.clientIDString(),
		})
	}

	if len(muts) == 0 {
		return queue.AckLeaseBatchResp{Results: results}, nil
	}

	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		return queue.AckLeaseBatchResp{}, err
	}
	s, err := t.stagePreparedBypassLocked(rec)
	if err != nil {
		return queue.AckLeaseBatchResp{}, err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return queue.AckLeaseBatchResp{}, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return queue.AckLeaseBatchResp{}, out.err
	}

	for mutIdx, st := range staged {
		var opErr error
		if out != nil {
			opErr = out.mutErrAt(len(muts), mutIdx)
		}
		if opErr != nil {
			if errors.Is(opErr, queue.ErrInvalidLease) {
				cid := st.clientID
				if cid == "" {
					cid = st.curClientID
				}
				t.telemetry.RecordStaleTokenReject(nowMS, cid)
			}
			results[st.inputIdx].Err = opErr
			continue
		}
		execMS := nowMS - st.claimedAtMS
		t.telemetry.RecordAck(nowMS, st.pointer, execMS)
	}
	return queue.AckLeaseBatchResp{Results: results}, nil
}

// CommitLease atomically acknowledges req.Ack and enqueues all req.Next items
// in a single WAL record (zero crash window between ack and enqueue-next).
func (t *Table) CommitLease(ctx context.Context, req queue.CommitLeaseReq) ([]queue.EnqueueResp, error) {
	return t.commitLease(ctx, req, nil)
}

func (t *Table) commitLease(ctx context.Context, req queue.CommitLeaseReq, scopeOut *queue.ScopePath) ([]queue.EnqueueResp, error) {
	if t.closed.Load() {
		return nil, queue.ErrClosed
	}
	if req.Ack.LeaseToken == 0 || req.Ack.IdempotencyTTLMS < 0 {
		return nil, queue.ErrInvalidArg
	}
	nowMS := t.stampedNowMS()
	ackedCur, ok := t.inProg.Validate(req.Ack.ItemIDHash, req.Ack.LeaseToken)
	if !ok {
		cid := req.Ack.ClientID
		if cid == "" {
			if existing, exists := t.inProg.Get(req.Ack.ItemIDHash); exists {
				cid = existing.clientIDString()
			}
		}
		t.telemetry.RecordStaleTokenReject(nowMS, cid)
		return nil, queue.ErrInvalidLease
	}
	if scopeOut != nil {
		*scopeOut = ackedCur.Pointer.Scope
	}
	muts := make([]Mutation, 0, 1+len(req.Next))
	muts = append(muts, Mutation{
		Op:               OpAckLease,
		ItemIDHash:       req.Ack.ItemIDHash,
		LeaseToken:       req.Ack.LeaseToken,
		NowMS:            nowMS,
		IdempotencyTTLMS: req.Ack.IdempotencyTTLMS,
	})

	var prioMuts []Mutation
	hashes := make([]queue.ItemKey, len(req.Next))
	obsHashes := make([]uint64, len(req.Next))
	sizes := make([]int, len(req.Next))
	seenNext := make(map[queue.ItemKey]struct{}, len(req.Next))
	for i := range req.Next {
		h, err := t.validateEnqueueReq(&req.Next[i])
		if err != nil {
			return nil, err
		}
		// a run opts in to FinalizeOnEmpty only through the first enqueue of its
		// Start job.  a successor that opted in at confirm would track the run
		// with only that job, and F would run while older jobs still exist.
		if req.Next[i].FinalizeOnEmpty || req.Next[i].Flags&queue.ItemFlagFinalizeOnEmpty != 0 {
			return nil, fmt.Errorf("statestore/queue: FinalizeOnEmpty is not allowed on a CommitLease successor: %w", queue.ErrInvalidArg)
		}
		if h == req.Ack.ItemIDHash && t.arena.PackedItemIDMatches(ackedCur.ArenaHandle, ackedCur.EncodedLen, req.Next[i].ItemID) {
			return nil, queue.ErrDuplicateItem
		}
		if _, dup := seenNext[h]; dup {
			return nil, queue.ErrDuplicateItem
		}
		seenNext[h] = struct{}{}
		hashes[i] = h
		obsHashes[i] = observabilityKeyHash(req.Next[i])
		sizes[i] = packedItemSize(req.Next[i].ItemID, req.Next[i].ConstraintKeys, req.Next[i].Payload)
		if req.Next[i].PriorityHint > 0 {
			level := req.Next[i].PriorityScopeLevel
			if level == 0 {
				level = queue.ScopeLevelL4
			}
			// Enqueue/CommitLease hints are restricted to shard-local levels (L4/Pointer).
			if level != queue.ScopeLevelL4 && level != queue.ScopeLevelPointer {
				return nil, queue.ErrInvalidArg
			}
			sid := scopeIDForLevel(req.Next[i].Pointer, level)
			var zeroScope [16]byte
			if (level == queue.ScopeLevelPointer || sid != zeroScope) &&
				t.scopeCtrl.NeedsPriorityMutation(level, sid, req.Next[i].Pointer, req.Next[i].PriorityHint, req.Next[i].PriorityVersion, false) {
				prioMuts = append(prioMuts, Mutation{
					Op:              OpSetScopePriority,
					ScopeLevel:      level,
					ScopeID:         sid,
					Pointer:         req.Next[i].Pointer,
					Priority:        req.Next[i].PriorityHint,
					PriorityVersion: req.Next[i].PriorityVersion,
					Explicit:        false,
				})
			}
		}
		// Check resident live duplicates with exact ItemID verification across
		// InProg, L0, and HeadWindow before falling back to tracker/tombstones.
		var residentMismatch bool
		var dupInProg bool
		t.inProg.WithEntry(h, func(ip InProgEntry) {
			if t.arena.PackedItemIDMatches(ip.ArenaHandle, ip.EncodedLen, req.Next[i].ItemID) {
				dupInProg = true
			} else {
				residentMismatch = true
			}
		})
		if dupInProg {
			return nil, queue.ErrDuplicateItem
		}
		var dupL0 bool
		t.l0.WithEntry(h, func(ent l0Entry) {
			if t.arena.PackedItemIDMatches(ent.Entry.ArenaHandle, ent.Entry.EncodedLen, req.Next[i].ItemID) {
				dupL0 = true
			} else {
				residentMismatch = true
			}
		})
		if dupL0 {
			return nil, queue.ErrDuplicateItem
		}
		stNext := t.stripeOf(req.Next[i].Pointer)
		stNext.mu.Lock()
		dupHot := false
		if ps := stNext.ptrs[req.Next[i].Pointer]; ps != nil {
			if existing, ok := ps.hw.GetByID(h); ok {
				if t.arena.PackedItemIDMatches(existing.ArenaHandle, existing.EncodedLen, req.Next[i].ItemID) {
					dupHot = true
				} else {
					residentMismatch = true
				}
			}
		}
		stNext.mu.Unlock()
		if dupHot {
			return nil, queue.ErrDuplicateItem
		}
		// Check canceled/duplicate for next items under QueueTracker and ColdIndex.
		t.trackerMu.Lock()
		existingRef, _, tracked := t.tracker.GetByItem(h)
		var otherHotPtr queue.PointerKey
		var checkOtherHot bool
		if tracked && !residentMismatch && existingRef.StateFlags&jobFlagInHot != 0 && existingRef.PointerHash != req.Next[i].Pointer.PointerHash() {
			if p, ok := t.ptrReg.Lookup(existingRef.PointerHash); ok && p != req.Next[i].Pointer {
				otherHotPtr = p
				checkOtherHot = true
			}
		}
		var dupInTransit bool
		if !tracked || residentMismatch || checkOtherHot {
			if it, inTransit := t.inTransitCold[h]; inTransit &&
				!t.tombstones.IsColdItemDead(it.Pointer.Scope.L4, it.Pointer.PointerHash(), it.Item.GroupID, it.Item.ItemIDHash, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item)) &&
				bytes.Equal(it.Item.ItemID, req.Next[i].ItemID) {
				dupInTransit = true
			}
		}
		t.trackerMu.Unlock()
		if dupInTransit {
			return nil, queue.ErrDuplicateItem
		}
		if checkOtherHot {
			ost := t.stripeOf(otherHotPtr)
			ost.mu.Lock()
			dupOther := false
			if ops := ost.ptrs[otherHotPtr]; ops != nil {
				if existing, ok := ops.hw.GetByID(h); ok {
					dupOther = t.arena.PackedItemIDMatches(existing.ArenaHandle, existing.EncodedLen, req.Next[i].ItemID)
				}
			}
			ost.mu.Unlock()
			if dupOther {
				return nil, queue.ErrDuplicateItem
			}
			tracked = false
		}
		if tracked && !residentMismatch {
			return nil, queue.ErrDuplicateItem
		}
		ent, _, ok, coldErr := t.lookupLiveColdItemErr(h)
		if coldErr != nil {
			return nil, coldErr
		}
		if ok && bytes.Equal(ent.ItemID, req.Next[i].ItemID) {
			return nil, queue.ErrDuplicateItem
		}
		if t.seenRing.Contains(h, msToSec(nowMS)) {
			return nil, queue.ErrIdempotentDuplicate
		}
		nextFlags := req.Next[i].Flags &^ (queue.ItemFlagFinalize | queue.ItemFlagFinalizeOnEmpty)
		muts = append(muts, Mutation{
			Op:               OpEnqueue,
			Pointer:          req.Next[i].Pointer,
			GroupID:          req.Next[i].GroupID,
			ItemIDHash:       h,
			ItemID:           req.Next[i].ItemID,
			ConstraintKeys:   req.Next[i].ConstraintKeys,
			Payload:          req.Next[i].Payload,
			AtMS:             req.Next[i].AtMS,
			NowMS:            nowMS,
			Flags:            nextFlags,
			Attempt:          req.Next[i].Attempt,
			Sequential:       req.Next[i].Sequential || (req.Next[i].PointerFlags&queue.PointerFlagSequential != 0),
			SingletonKeyHash: req.Next[i].SingletonKeyHash,
			HasSingletonKey:  req.Next[i].HasSingletonKey,
			TrackSingleton:   req.Next[i].TrackSingleton,
		})
	}
	if err := t.validateCommitLeaseWithCold(req.Ack.ItemIDHash, ackedCur.GroupID, muts[1:]); err != nil {
		return nil, err
	}
	var tombEpoch uint64
	if len(req.Next) > 0 {
		tombEpoch = t.tombstones.CancelEpoch()
		for i := 1; i < 1+len(req.Next); i++ {
			if t.tombstones.blocksEnqueue(&muts[i]) {
				return nil, queue.ErrCanceled
			}
		}
	}
	muts = append(muts, prioMuts...)
	var reservedArena int64
	if len(sizes) > 0 {
		var err error
		reservedArena, err = t.reserveArenaCapacity(sizes...)
		if err != nil {
			return nil, err
		}
	}
	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		t.arena.ReleaseReserved(reservedArena)
		return nil, err
	}
	rec.reservedArenaBytes.Store(reservedArena)
	if len(req.Next) == 1 {
		rec.setSingleEnqueueObs(obsHashes[0], req.Next[0].KeySample)
	} else if len(req.Next) > 1 {
		obsMulti := make([]enqueueObs, len(req.Next))
		for i := range req.Next {
			obsMulti[i] = enqueueObs{
				rawKeyHash: obsHashes[i],
				keySample:  cloneCappedKeySample(req.Next[i].KeySample),
			}
		}
		rec.obsMulti = obsMulti
	}
	var s Staged
	if len(req.Next) == 0 {
		// Pure ack with 0 successors has no enqueue/cancel checks and bypasses admission.
		s, err = t.stagePreparedBypassLocked(rec)
	} else {
		s, err = t.stageEnqueues(rec, muts[1:1+len(req.Next)], mutationWireLen(&muts[0]), tombEpoch)
	}
	if err != nil {
		return nil, err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return nil, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		if errors.Is(out.err, queue.ErrInvalidLease) {
			cid := req.Ack.ClientID
			if cid == "" {
				cid = ackedCur.clientIDString()
			}
			t.telemetry.RecordStaleTokenReject(nowMS, cid)
		}
		return nil, out.err
	}

	ackExecMS := nowMS - ackedCur.ClaimedAtMS
	t.telemetry.RecordCommitLease(nowMS, ackedCur.Pointer, ackExecMS, req.Next, obsHashes)

	resps := make([]queue.EnqueueResp, len(req.Next))
	for i := range req.Next {
		resps[i] = queue.EnqueueResp{LSN: s.LSN, ItemIDHash: hashes[i]}
		if t.cold != nil {
			t.scheduleAsyncSpill(req.Next[i].Pointer)
		}
	}
	return resps, nil
}

// UnclaimAndPark releases volatile provisional reservations in DRAM (0 WAL)
// and/or returns confirmed leases back to HeadWindow (or L0), optionally
// parking the pointer in L0 up to MaxParkTTLMS.
func (t *Table) UnclaimAndPark(ctx context.Context, req queue.UnclaimAndParkReq) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	if gate, ok := t.log.(runtimeWriteGate); ok {
		if err := gate.checkPrimaryWrite(); err != nil {
			return err
		}
	}
	if len(req.Items) == 0 && req.ParkWakeAtMS <= 0 && req.ParkTTLMS <= 0 {
		return queue.ErrInvalidArg
	}
	nowMS := t.stampedNowMS()
	muts := make([]Mutation, 0, len(req.Items)+1)
	var volItems []queue.AckLeaseReq
	seen := make(map[queue.ItemKey]struct{}, len(req.Items))
	for _, it := range req.Items {
		if it.LeaseToken == 0 {
			return queue.ErrInvalidArg
		}
		if _, dup := seen[it.ItemIDHash]; dup {
			return queue.ErrInvalidArg
		}
		seen[it.ItemIDHash] = struct{}{}
		if pe, ok := t.prov.Validate(it.ItemIDHash, it.LeaseToken); ok {
			if pe.Pointer != req.Pointer {
				return queue.ErrInvalidArg
			}
			volItems = append(volItems, it)
			continue
		}
		cur, ok := t.inProg.Validate(it.ItemIDHash, it.LeaseToken)
		if !ok {
			cid := it.ClientID
			if cid == "" {
				cid = req.ClientID
			}
			t.telemetry.RecordStaleTokenReject(nowMS, cid)
			return queue.ErrInvalidLease
		}
		if cur.Pointer != req.Pointer {
			return queue.ErrInvalidArg
		}
		muts = append(muts, Mutation{
			Op:         OpUnclaim,
			Pointer:    req.Pointer,
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			AtMS:       req.RequeueAtMS,
			NowMS:      nowMS,
		})
	}
	isParking := req.ParkWakeAtMS > 0 || req.ParkTTLMS > 0
	parkPending := false
	if isParking {
		wake := clampParkWakeAtMS(nowMS, req.ParkWakeAtMS, req.ParkTTLMS, t.maxParkTTLMS)
		muts = append(muts, Mutation{
			Op:       OpParkBucket,
			Pointer:  req.Pointer,
			WakeAtMS: wake,
			NowMS:    nowMS,
		})
		t.pendingParkCount.Add(1)
		parkPending = true
		defer func() {
			if parkPending {
				t.pendingParkCount.Add(-1)
			}
		}()
	}

	releaseVolItems := func() {
		if len(volItems) == 0 {
			return
		}
		var events []queue.ReadyEvent
		var notifyExternal bool
		st := t.stripeOf(req.Pointer)
		st.mu.Lock()
		ps := st.ptrs[req.Pointer]
		var wasAwaiting bool
		if ps != nil {
			wasAwaiting = ps.awaitingConfirmLocked()
		}
		releasedAny := false
		for _, it := range volItems {
			if _, deleted := t.prov.DeleteIfToken(it.ItemIDHash, it.LeaseToken); deleted {
				releasedAny = true
				if ps != nil {
					ps.decProvisionalLocked()
				}
			}
		}
		if releasedAny && ps != nil {
			if ps.provisionalCount > 0 {
				ps.provisionalLeaseUntilMS = t.prov.MaxExpiryForPointer(req.Pointer)
			}
			ps.resetProvisionalWindowLocked()
			if t.recordUnhydratedAwaitingTransitionLocked(ps, wasAwaiting, &events) {
				notifyExternal = true
			} else if !ps.coldMetaLoaded && wasAwaiting && !ps.awaitingConfirmLocked() {
				ps.readyEventSeq = t.readyGen.Add(1)
				notifyExternal = true
			}
			t.updatePointerReadinessLocked(ps, &events)
			t.maybePrunePointerLocked(st, ps)
		}
		st.mu.Unlock()
		t.emitEvents(events)
		if notifyExternal {
			t.notifyExternalReady()
		}
	}

	// Pure volatile unclaim without parking: release in DRAM with zero WAL writes.
	if len(muts) == 0 {
		releaseVolItems()
		return nil
	}

	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedBypassLocked(rec)
	if parkPending {
		parkPending = false
		t.pendingParkCount.Add(-1)
	}
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		if errors.Is(out.err, queue.ErrInvalidLease) {
			t.telemetry.RecordStaleTokenReject(nowMS, req.ClientID)
		}
		return out.err
	}
	// Release volatile items AFTER OpParkBucket commits so another worker cannot
	// claim them before the park is visible.
	releaseVolItems()
	if (req.ParkWakeAtMS > 0 || req.ParkTTLMS > 0) && !queue.IsFinalizePointer(req.Pointer) {
		t.telemetry.RecordPark(nowMS, req.Pointer)
		if t.cold != nil {
			t.maybeSpillPointer(req.Pointer)
		}
	}
	return nil
}

// Requeue returns a leased item back into the queue at req.NewAtMS.
func (t *Table) Requeue(ctx context.Context, req queue.RequeueReq) error {
	return t.requeue(ctx, req, nil)
}

func (t *Table) requeue(ctx context.Context, req queue.RequeueReq, scopeOut *queue.ScopePath) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	if req.LeaseToken == 0 {
		return queue.ErrInvalidArg
	}
	if req.ReplacePayload && len(req.Payload) > queue.MaxItemPayloadBytes {
		return queue.ErrInvalidArg
	}
	nowMS := t.stampedNowMS()
	var cur InProgEntry
	var ok bool
	var extraArena int64
	if req.ReplacePayload {
		ok = t.inProg.WithValidatedEntry(req.ItemIDHash, req.LeaseToken, func(e InProgEntry) {
			cur = e
			if e.Flags&queue.ItemFlagFinalize != 0 {
				return
			}
			if idB, ckB, _, rErr := t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen); rErr == nil {
				newPacked := packedItemSize(idB, ckB, req.Payload)
				extraArena = arenaChunkBytes(newPacked) - arenaChunkBytes(int(e.EncodedLen))
			}
		})
	} else {
		cur, ok = t.inProg.Validate(req.ItemIDHash, req.LeaseToken)
	}
	if !ok {
		t.telemetry.RecordStaleTokenReject(nowMS, req.ClientID)
		return queue.ErrInvalidLease
	}
	if scopeOut != nil {
		*scopeOut = cur.Pointer.Scope
	}
	if req.ReplacePayload && cur.Flags&queue.ItemFlagFinalize != 0 {
		return fmt.Errorf("statestore/queue: Requeue cannot replace payload of finalize job: %w", queue.ErrInvalidArg)
	}
	if req.NewPointer != nil {
		if cur.Flags&queue.ItemFlagFinalize != 0 {
			if *req.NewPointer != cur.Pointer {
				return queue.ErrInvalidArg
			}
		} else if queue.IsFinalizePointer(*req.NewPointer) {
			return queue.ErrInvalidArg
		} else if req.NewPointer.Scope.L4 != cur.Pointer.Scope.L4 && t.runTrackerCountsItem(req.ItemIDHash) {
			// the run tracker counts the job under its run's L4.  on another
			// L4, a BulkCancel of the new function cancels the job but leaves
			// it counted, so the run never reaches 0 jobs.
			return fmt.Errorf("statestore/queue: cannot move a job of a tracked run to another L4: %w", queue.ErrInvalidArg)
		}
	}
	if req.Flags != nil && (*req.Flags^cur.Flags)&queue.ItemFlagFinalizeOnEmpty != 0 {
		return fmt.Errorf("statestore/queue: Requeue cannot change FinalizeOnEmpty: %w", queue.ErrInvalidArg)
	}

	var reservedArena int64
	if extraArena > 0 {
		var err error
		reservedArena, err = t.reserveArenaBytes(extraArena)
		if err != nil {
			return err
		}
	}

	mut := Mutation{
		Op:             OpRequeue,
		ItemIDHash:     req.ItemIDHash,
		LeaseToken:     req.LeaseToken,
		AtMS:           req.NewAtMS,
		NowMS:          nowMS,
		ReplacePayload: req.ReplacePayload,
		Payload:        req.Payload,
	}
	if req.NewPointer != nil {
		mut.HasPointer = true
		mut.Pointer = *req.NewPointer
	}
	if req.Flags != nil {
		f := *req.Flags &^ queue.ItemFlagFinalize
		var zero [16]byte
		if cur.GroupID == zero {
			f &^= queue.ItemFlagFinalizeOnEmpty
		}
		mut.HasFlags = true
		mut.Flags = f
	}
	if req.Attempt != nil {
		mut.HasAttempt = true
		mut.Attempt = *req.Attempt
	}

	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		t.arena.ReleaseReserved(reservedArena)
		return err
	}
	rec.reservedArenaBytes.Store(reservedArena)
	bypassAdmission := !req.ReplacePayload
	var s Staged
	if mut.HasPointer && mut.Pointer != cur.Pointer {
		s, err = t.stageMove(rec, &mut, &cur, bypassAdmission)
	} else {
		s, err = t.stagePreparedWithAdmissionLocked(rec, bypassAdmission)
	}
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		if errors.Is(out.err, queue.ErrInvalidLease) {
			t.telemetry.RecordStaleTokenReject(nowMS, req.ClientID)
		}
		return out.err
	}
	return nil
}

// CancelGroup cancels all live items belonging to req.GroupID and installs an
// off-heap tombstone for lazy cold skipping.
func (t *Table) CancelGroup(ctx context.Context, req queue.CancelGroupReq) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	mut := Mutation{
		Op:      OpCancelGroup,
		GroupID: req.GroupID,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stageCancel(rec, &mut)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// CancelItem cancels one item by req.ItemIDHash and installs an off-heap
// tombstone for lazy cold skipping.
func (t *Table) CancelItem(ctx context.Context, req queue.CancelItemReq) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	mut := Mutation{
		Op:         OpCancelItem,
		Pointer:    req.Pointer,
		ItemIDHash: req.ItemIDHash,
		GroupID:    req.GroupID,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stageCancel(rec, &mut)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// CancelPointer cancels an entire pointer and drops its cold FIFO chain.
func (t *Table) CancelPointer(ctx context.Context, ptr queue.PointerKey) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	mut := Mutation{
		Op:      OpCancelPointer,
		Pointer: ptr,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stageCancel(rec, &mut)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// BulkCancel installs a BulkCancelRule for req.GroupScope and [StartMS, EndMS],
// canceling matching hot/L0/in-prog items and dropping matching cold blocks in O(1).
func (t *Table) BulkCancel(ctx context.Context, req queue.BulkCancelReq) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	if req.EndMS < req.StartMS {
		return queue.ErrInvalidArg
	}
	mut := Mutation{
		Op:         OpBulkCancel,
		GroupScope: req.GroupScope,
		StartMS:    req.StartMS,
		EndMS:      req.EndMS,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stageCancel(rec, &mut)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// ParkBucket parks req.Pointer out of ready dispatch until wakeAtMS (clamped to MaxParkTTLMS).
func (t *Table) ParkBucket(ctx context.Context, req queue.ParkBucketReq) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	if queue.IsFinalizePointer(req.Pointer) {
		return nil
	}
	t.pendingParkCount.Add(1)
	parkPending := true
	defer func() {
		if parkPending {
			t.pendingParkCount.Add(-1)
		}
	}()
	nowMS := t.stampedNowMS()
	wake := clampParkWakeAtMS(nowMS, req.WakeAtMS, req.TTLMS, t.maxParkTTLMS)
	mut := Mutation{
		Op:       OpParkBucket,
		Pointer:  req.Pointer,
		WakeAtMS: wake,
		NowMS:    nowMS,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedBypassLocked(rec)
	parkPending = false
	t.pendingParkCount.Add(-1)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	t.telemetry.RecordPark(nowMS, req.Pointer)
	if t.cold != nil {
		t.maybeSpillPointer(req.Pointer)
	}
	return nil
}

// WakeGroup wakes either req.Pointer (when non-nil) or all parked pointers in req.GroupScope.
func (t *Table) WakeGroup(ctx context.Context, req queue.WakeGroupReq) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	if gate, ok := t.log.(runtimeWriteGate); ok {
		if err := gate.checkPrimaryWrite(); err != nil {
			return err
		}
	}
	// Zero-WAL fast path: parked pointers are never cold-evicted, so DRAM
	// (st.ptrs + l0) is authoritative once no park is in flight, every staged
	// OpParkBucket has applied, and no RestoreFromCheckpoint is in progress
	// (ptrOwnerSeq even and unchanged across the DRAM check). Load
	// pendingParkCount before maxStagedParkLSN so a concurrent park that raises
	// maxStagedParkLSN and decrements pendingParkCount cannot slip past both.
	if ownerSeq := t.ptrOwnerSeq.Load(); ownerSeq&1 == 0 && t.pendingParkCount.Load() == 0 {
		maxPark := t.maxStagedParkLSN.Load()
		if t.AppliedLSN() >= maxPark {
			parked := false
			if req.Pointer != nil {
				st := t.stripeOf(*req.Pointer)
				st.mu.Lock()
				ps := st.ptrs[*req.Pointer]
				parked = ps != nil && ps.parked
				st.mu.Unlock()
			} else {
				parked = t.l0.HasParkedByGroupScope(req.GroupScope)
			}
			if !parked && t.ptrOwnerSeq.Load() == ownerSeq {
				return nil
			}
		}
	}
	mut := Mutation{
		Op:         OpUnparkBucket,
		GroupScope: req.GroupScope,
		NowMS:      t.stampedNowMS(),
	}
	if req.Pointer != nil {
		mut.HasPointer = true
		mut.Pointer = *req.Pointer
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedBypassLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// SetScopePriority sets or clears a replicated dispatch priority for a scope
// (ScopeLevelL1..ScopeLevelL4 via req.ScopeID) or pointer (ScopeLevelPointer via req.Pointer).
func (t *Table) SetScopePriority(ctx context.Context, req queue.SetScopePriorityReq) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	var zeroScope [16]byte
	if !isValidPriorityLevel(req.Level) || (req.Level != queue.ScopeLevelPointer && req.ScopeID == zeroScope) {
		return queue.ErrInvalidArg
	}
	mut := Mutation{
		Op:              OpSetScopePriority,
		ScopeLevel:      req.Level,
		ScopeID:         req.ScopeID,
		Pointer:         req.Pointer,
		Priority:        req.Priority,
		PriorityVersion: req.Version,
		Explicit:        req.Explicit,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// PauseScope pauses readiness dispatch for all pointers under (req.Level, req.ScopeID).
func (t *Table) PauseScope(ctx context.Context, req queue.PauseScopeReq) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	var zeroScope [16]byte
	if !isValidScopeLevel(req.Level) || req.ScopeID == zeroScope {
		return queue.ErrInvalidArg
	}
	mut := Mutation{
		Op:           OpPauseScope,
		ScopeLevel:   req.Level,
		ScopeID:      req.ScopeID,
		PauseVersion: req.Version,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// UnpauseScope resumes readiness dispatch for pointers under (req.Level, req.ScopeID)
// whose remaining ancestor scopes are also unpaused.
func (t *Table) UnpauseScope(ctx context.Context, req queue.PauseScopeReq) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	var zeroScope [16]byte
	if !isValidScopeLevel(req.Level) || req.ScopeID == zeroScope {
		return queue.ErrInvalidArg
	}
	mut := Mutation{
		Op:           OpUnpauseScope,
		ScopeLevel:   req.Level,
		ScopeID:      req.ScopeID,
		PauseVersion: req.Version,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// MutateItemByID mutates or deletes an item by ItemIDHash without requiring a
// LeaseToken or PointerKey, across HeadWindow, L0 wheel, ColdQueueStore, and InProg.
func (t *Table) MutateItemByID(ctx context.Context, req queue.MutateItemByIDReq) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	if req.ItemIDHash.IsZero() || req.IdempotencyTTLMS < 0 {
		return queue.ErrInvalidArg
	}
	if !req.Delete && !req.HasAtMS && !req.ResetAttempt {
		return queue.ErrInvalidArg
	}
	if req.Delete && t.pendingFinalizes.HasItemKey(req.ItemIDHash) {
		return queue.ErrNotFound
	}

	const maxMutateRetries = 16
	for attempt := 0; attempt < maxMutateRetries; attempt++ {
		cur, curMutLSN, err := t.getItemWithMutLSN(ctx, req.ItemIDHash)
		if err != nil {
			return err
		}
		if req.Delete && (cur.Flags&queue.ItemFlagFinalize != 0 || queue.IsFinalizePointer(cur.Pointer)) {
			return queue.ErrNotFound
		}
		if req.UnleasedOnly && (cur.InProgress || cur.Location == queue.ItemLocInProg) {
			return queue.ErrItemLeased
		}

		nowMS := t.stampedNowMS()
		mut := Mutation{
			Op:                 OpMutateItemByID,
			ItemIDHash:         req.ItemIDHash,
			NowMS:              nowMS,
			MutateDelete:       req.Delete,
			IdempotencyTTLMS:   req.IdempotencyTTLMS,
			MutateHasAtMS:      req.HasAtMS,
			AtMS:               req.NewAtMS,
			MutateResetAttempt: req.ResetAttempt,
			MutateUnleasedOnly: req.UnleasedOnly,
		}

		var reservedArena int64
		if !req.Delete {
			finalAttempt := cur.Attempt
			if req.ResetAttempt {
				finalAttempt = 0
			}
			mut.ExpectedMutLSN = curMutLSN
			mut.MutateHasSnapshot = true
			mut.Pointer = cur.Pointer
			mut.GroupID = cur.GroupID
			mut.EnqueueLSN = cur.EnqueueLSN
			mut.Flags = cur.Flags
			mut.Attempt = finalAttempt
			mut.ScavengeCount = cur.ScavengeCount
			mut.ProvisionalExpiries = cur.ProvisionalExpiries
			mut.ItemID = cur.ItemID
			mut.ConstraintKeys = cur.ConstraintKeys
			mut.Payload = cur.Payload

			// When ColdQueueStore is configured, pre-reserve full packed item
			// bytes even if the item is currently Hot/L0 so that if it spills
			// to Cold before commit/apply, Cold->Hot promotion never fails with
			// unreserved ErrArenaFull.
			if cur.Flags&queue.ItemFlagFinalize == 0 && (cur.Location == queue.ItemLocCold || t.cold != nil) {
				newPacked := packedItemSize(cur.ItemID, cur.ConstraintKeys, cur.Payload)
				reservedArena, err = t.reserveArenaCapacity(newPacked)
				if err != nil {
					return err
				}
			}
		}

		rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
		if err != nil {
			t.arena.ReleaseReserved(reservedArena)
			return err
		}
		rec.reservedArenaBytes.Store(reservedArena)
		s, err := t.stagePreparedWithAdmissionLocked(rec, req.Delete)
		if err != nil {
			return err
		}
		finErr := t.log.Finish(ctx, s)
		if finErr != nil {
			t.releaseOverlayRec(rec)
			return finErr
		}
		out := t.waitOverlayOutcome(s.LSN, rec)
		t.releaseOverlayRec(rec)
		if out != nil && out.err != nil {
			if errors.Is(out.err, errMutateStaleSnapshot) && !req.Delete {
				continue
			}
			return out.err
		}
		return nil
	}
	return errMutateStaleSnapshot
}

// ReleaseSingleton atomically releases the singleton lock (req.ScopeL4, req.KeyHash)
// via a replicated WAL mutation. When req.ExpectedGroupID is non-zero, release
// performs a CAS check against the current owner. Returns the released owner's
// GroupID and true if a lock was released, or (zero, false, nil) if not held
// or CAS mismatched.
func (t *Table) ReleaseSingleton(ctx context.Context, req queue.ReleaseSingletonReq) ([16]byte, bool, error) {
	if t.closed.Load() {
		return [16]byte{}, false, queue.ErrClosed
	}
	mut := Mutation{
		Op:               OpReleaseSingleton,
		GroupScope:       req.ScopeL4,
		SingletonKeyHash: req.KeyHash,
		GroupID:          req.ExpectedGroupID,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return [16]byte{}, false, err
	}
	s, err := t.stagePreparedBypassLocked(rec)
	if err != nil {
		return [16]byte{}, false, err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return [16]byte{}, false, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil {
		if out.err != nil {
			return [16]byte{}, false, out.err
		}
		return out.singletonPrevGroupID, out.singletonReleased, nil
	}
	return [16]byte{}, false, nil
}
