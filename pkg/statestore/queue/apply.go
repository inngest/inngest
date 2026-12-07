package queue

import (
	"bytes"
	"errors"
)

// applyRecordLocked deterministically applies all mutations in one committed
// WAL record without reading any clock or RNG. Caller locks cmu (QueueCommit).
//
// Returns (outcome, infraErr). Deterministic logical rejections (e.g.
// ErrInvalidLease, ErrDuplicateItem, ErrCanceled) are recorded in outcome.err
// with infraErr == nil so appliedLSN advances identically across all replicas.
// Local capacity failures (ErrArenaFull) return non-nil infraErr without
// mutating state so drainCommittedLocked retains the record and does NOT
// advance appliedLSN.
func (t *Table) applyRecordLocked(lsn uint64, muts []Mutation, wantOutcome bool, rec *overlayRec) (*applyOutcome, error) {
	out, infraErr := t.applyRecordLockedBody(lsn, muts, wantOutcome, rec)
	if infraErr == nil {
		for i := range muts {
			if muts[i].NowMS > 0 {
				t.advanceLastAppliedNowMS(muts[i].NowMS)
			}
		}
	}
	return out, infraErr
}

func (t *Table) applyRecordLockedBody(lsn uint64, muts []Mutation, wantOutcome bool, rec *overlayRec) (*applyOutcome, error) {
	var out *applyOutcome
	if wantOutcome {
		out = &applyOutcome{}
	}
	if len(muts) == 0 {
		return out, nil
	}

	// Atomic all-or-nothing CommitLease ([OpAckLease, OpEnqueue...]).
	if len(muts) > 1 && muts[0].Op == OpAckLease && muts[1].Op == OpEnqueue {
		err := t.applyCommitLeaseLocked(lsn, muts, out, rec)
		return out, err
	}

	// Atomic Enqueue with piggybacked priority hint ([OpSetScopePriority, OpEnqueue]
	// or [OpEnqueue, OpSetScopePriority]): OpSetScopePriority must ONLY take effect
	// if OpEnqueue passes all validation (duplicate/idempotent/canceled) and arena
	// allocation succeeds!
	if len(muts) == 2 {
		obsHash, obsSample := rec.enqueueObsAt(0)
		if muts[0].Op == OpSetScopePriority && muts[1].Op == OpEnqueue {
			err := t.applyEnqueueLocked(lsn, &muts[1], &muts[0], out, obsHash, obsSample)
			return out, err
		}
		if muts[0].Op == OpEnqueue && muts[1].Op == OpSetScopePriority {
			err := t.applyEnqueueLocked(lsn, &muts[0], &muts[1], out, obsHash, obsSample)
			return out, err
		}
	}

	// Atomic UnclaimAndPark ([OpUnclaim..., OpParkBucket?]): validate all
	// LeaseTokens, pointer ownership, and uniqueness before mutating any lease
	// or parking the pointer.
	if muts[0].Op == OpUnclaim {
		seenUnclaim := make(map[ItemKey]struct{}, len(muts))
		for i := range muts {
			if muts[i].Op != OpUnclaim {
				continue
			}
			if _, dup := seenUnclaim[muts[i].ItemIDHash]; dup {
				if out != nil {
					out.err = ErrInvalidArg
				}
				return out, nil
			}
			seenUnclaim[muts[i].ItemIDHash] = struct{}{}
			cur, ok := t.inProg.Validate(muts[i].ItemIDHash, muts[i].LeaseToken)
			if !ok {
				if out != nil {
					out.err = ErrInvalidLease
				}
				return out, nil
			}
			if cur.Pointer != muts[i].Pointer {
				if out != nil {
					out.err = ErrInvalidArg
				}
				return out, nil
			}
		}
	}

	// Pre-allocate arena handles for all fromCold OpClaims in a ClaimBatch
	// BEFORE mutating OpUnparkBucket or any earlier OpClaim so ErrArenaFull
	// never leaves partial mutations before returning.
	type preAllocClaim struct {
		handle ArenaHandle
		encLen uint32
	}
	var preClaimHandles map[int]preAllocClaim
	hasClaimOp := false
	for i := range muts {
		if muts[i].Op == OpClaim {
			hasClaimOp = true
			break
		}
	}
	if hasClaimOp {
		for i := range muts {
			m := &muts[i]
			if m.Op != OpClaim {
				continue
			}
			if t.scopeCtrl.IsPointerPaused(m.Pointer) {
				continue
			}
			st := t.stripeOf(m.Pointer)
			st.mu.Lock()
			ps := st.ptrs[m.Pointer]
			needColdAlloc := false
			if ps != nil && !ps.hw.HasID(m.ItemIDHash) && !t.l0.Has(m.ItemIDHash) {
				cutoffMS := claimCutoffMS(m.NowMS, m.LookaheadMS)
				t.trackerMu.Lock()
				alreadyTracked := t.tracker.HasItem(m.ItemIDHash)
				var it inTransitColdItem
				var inTransit bool
				if !alreadyTracked {
					it, inTransit = t.inTransitCold[m.ItemIDHash]
				}
				t.trackerMu.Unlock()
				if !alreadyTracked {
					if inTransit {
						itMutLSN := coldItemMutLSN(&it.Item)
						if it.Pointer == m.Pointer &&
							!t.tombstones.IsColdItemDead(m.Pointer.Scope.L4, m.Pointer.PointerHash(), it.Item.GroupID, m.ItemIDHash, it.Item.EnqueueLSN, itMutLSN) &&
							(m.ExpectedMutLSN == 0 || itMutLSN == m.ExpectedMutLSN) &&
							it.Item.AtMS <= cutoffMS {
							needColdAlloc = true
						}
					} else {
						ent, ptr, ok, coldErr := t.lookupLiveColdItemErr(m.ItemIDHash)
						if coldErr != nil {
							st.mu.Unlock()
							for _, pa := range preClaimHandles {
								_ = t.arena.Free(pa.handle)
							}
							if out != nil {
								out.err = coldErr
							}
							return out, coldErr
						}
						if ok &&
							ptr == m.Pointer &&
							(m.ExpectedMutLSN == 0 || ent.MutLSN == m.ExpectedMutLSN) &&
							ent.AtMS <= cutoffMS {
							needColdAlloc = true
						}
					}
				}
			}
			st.mu.Unlock()
			if needColdAlloc {
				h, encLen, err := t.arena.AllocPackedItem(m.ItemID, m.ConstraintKeys, m.Payload)
				if err != nil {
					for _, pa := range preClaimHandles {
						_ = t.arena.Free(pa.handle)
					}
					if errors.Is(err, errArenaOutOfMemory) {
						err = ErrArenaFull
					}
					if out != nil {
						out.err = err
					}
					return out, err
				}
				if preClaimHandles == nil {
					preClaimHandles = make(map[int]preAllocClaim)
				}
				preClaimHandles[i] = preAllocClaim{handle: h, encLen: encLen}
			}
		}
		if len(preClaimHandles) > 0 {
			defer func() {
				for _, pa := range preClaimHandles {
					if pa.handle != InvalidArenaHandle {
						_ = t.arena.Free(pa.handle)
					}
				}
			}()
		}
	}

	// Detect scavenge batch so OpAckLease inside a Scavenge batch updates
	// droppedCanceled/scavenged rather than setting out.err = ErrInvalidLease on
	// an already-acked or already-canceled item.
	isScavengeBatch := false
	for i := range muts {
		if (muts[i].Op == OpRequeue || muts[i].Op == OpAckLease) && muts[i].IsScavenge {
			isScavengeBatch = true
			break
		}
	}

	enqIdx := 0
	for i := range muts {
		m := &muts[i]
		switch m.Op {
		case OpEnqueue:
			obsHash, obsSample := rec.enqueueObsAt(enqIdx)
			enqIdx++
			if err := t.applyEnqueueLocked(lsn, m, nil, out, obsHash, obsSample); err != nil {
				return out, err
			}
		case OpClaim:
			var paHandle ArenaHandle
			var paLen uint32
			if pa, ok := preClaimHandles[i]; ok {
				paHandle = pa.handle
				paLen = pa.encLen
				delete(preClaimHandles, i)
			}
			if err := t.applyClaimLocked(lsn, m, out, paHandle, paLen); err != nil {
				return out, err
			}
		case OpExtendLease:
			if err := t.applyExtendLeaseLocked(lsn, m, out); err != nil {
				return out, err
			}
		case OpAckLease:
			acked, _, err := t.applyAckLeaseLocked(lsn, m, false, false)
			if err != nil {
				if out != nil {
					out.err = err
				}
				return out, err
			}
			if out != nil {
				if acked {
					out.acked = true
					out.droppedCanceled++
					out.scavenged++
				} else if !isScavengeBatch && len(muts) == 1 {
					out.err = ErrInvalidLease
				}
			}
		case OpUnclaim:
			if err := t.applyUnclaimLocked(lsn, m); err != nil {
				if out != nil {
					out.err = err
				}
				return out, err
			}
		case OpRequeue:
			if err := t.applyRequeueLocked(lsn, m, out); err != nil {
				return out, err
			}
		case OpCancelGroup:
			if err := t.applyCancelGroupLocked(lsn, m); err != nil {
				if out != nil {
					out.err = err
				}
				return out, err
			}
		case OpCancelItem:
			if err := t.applyCancelItemLocked(lsn, m); err != nil {
				if out != nil {
					out.err = err
				}
				return out, err
			}
		case OpCancelPointer:
			if err := t.applyCancelPointerLocked(lsn, m); err != nil {
				if out != nil {
					out.err = err
				}
				return out, err
			}
		case OpBulkCancel:
			if err := t.applyBulkCancelLocked(lsn, m); err != nil {
				if out != nil {
					out.err = err
				}
				return out, err
			}
		case OpParkBucket:
			t.applyParkBucketLocked(m)
		case OpUnparkBucket:
			t.applyUnparkBucketLocked(m)
		case OpSetScopePriority:
			t.applySetScopePriorityLocked(m)
		case OpPauseScope:
			t.applyPauseScopeLocked(m)
		case OpUnpauseScope:
			t.applyUnpauseScopeLocked(m)
		case OpMutateItemByID:
			if err := t.applyMutateItemByIDLocked(lsn, m, out); err != nil {
				return out, err
			}
		case OpReleaseSingleton:
			t.applyReleaseSingletonLocked(m, out)
		}
	}
	return out, nil
}

func (t *Table) applyReleaseSingletonLocked(m *Mutation, out *applyOutcome) {
	prevGID, released := t.runs.ReleaseRunID(
		singletonLockKey{ScopeL4: m.GroupScope, KeyHash: m.SingletonKeyHash},
		m.GroupID,
	)
	if out != nil {
		out.singletonPrevGroupID = prevGID
		out.singletonReleased = released
	}
}

// enqueueFinalizeSpecsLocked enqueues queue-generated finalize jobs F for every
// run whose NormalJobs reached 0 in this WAL apply. Caller locks cmu and MUST
// NOT hold any QueueStripe or QueueTracker lock.
func (t *Table) enqueueFinalizeSpecsLocked(lsn uint64, nowMS int64, specs []FinalizeSpec) error {
	if len(specs) == 0 {
		return nil
	}
	if nowMS <= 0 {
		nowMS = t.lastAppliedNowMS.Load()
	}
	for i := range specs {
		if err := t.enqueueFinalizeItemLocked(lsn, nowMS, specs[i]); err != nil {
			for j := i; j < len(specs); j++ {
				t.runs.RollbackFinalizeEnqueue(specs[j].GroupID)
			}
			return err
		}
	}
	return nil
}

func (t *Table) enqueueFinalizeItemLocked(lsn uint64, atMS int64, spec FinalizeSpec) error {
	ptr := FinalizePointer(spec.Scope)
	idBuf := finalizeItemIDBuf(spec.GroupID)
	itemKey := HashItemID(idBuf[:])

	h, encLen, err := t.arena.AllocPackedFinalizeItem(idBuf[:])
	if err != nil {
		if errors.Is(err, errArenaOutOfMemory) {
			return ErrArenaFull
		}
		return err
	}

	var events []ReadyEvent
	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := t.getOrCreatePointerLocked(st, ptr)
	oldDepth := ps.backlog()
	entry := hotEntry{
		AtMS:        atMS,
		ItemIDHash:  itemKey,
		GroupID:     spec.GroupID,
		EnqueueLSN:  lsn,
		LastMutLSN:  lsn,
		Flags:       ItemFlagFinalize,
		ArenaHandle: h,
		EncodedLen:  encLen,
	}
	if !ps.hw.Insert(entry) {
		_ = t.arena.Free(h)
		t.maybePrunePointerLocked(st, ps)
		st.mu.Unlock()
		return nil
	}
	t.hotItemCount.Add(1)
	t.backlogSize.Add(1)
	t.trackerMu.Lock()
	_ = t.tracker.EnsureCapacity(1)
	_ = t.tracker.Upsert(spec.GroupID, JobRef{
		ItemIDHash:  itemKey,
		PointerHash: ptr.PointerHash(),
		AtMS:        atMS,
		EnqueueLSN:  lsn,
		LastMutLSN:  lsn,
		StateFlags:  jobFlagInHot,
	})
	t.trackerMu.Unlock()
	t.updatePointerReadinessLocked(ps, &events)
	newDepth := ps.backlog()
	st.mu.Unlock()

	t.bufferTelemetryLocked(ptr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
	t.emitEvents(events)
	return nil
}

// applyCommitLeaseLocked applies CommitLease(P, [S1..Sn]) all-or-nothing:
//  1. Validate P's LeaseToken under QueueInProg.
//  2. Validate ALL successors S1..Sn (duplicates, canceled, intra-batch dups).
//  3. Pre-allocate ALL arena handles before mutating ANY state.
//     If arena allocation fails, free all pre-allocated handles and return
//     ErrArenaFull WITHOUT mutating P or advancing appliedLSN.
//  4. Only when all validations and allocations succeed, commit Ack(P) + Enqueue(S1..Sn).
func (t *Table) applyCommitLeaseLocked(lsn uint64, muts []Mutation, out *applyOutcome, rec *overlayRec) error {
	ackMut := &muts[0]
	rest := muts[1:]
	splitIdx := 0
	for splitIdx < len(rest) && rest[splitIdx].Op == OpEnqueue {
		splitIdx++
	}
	succs := rest[:splitIdx]
	prioMuts := rest[splitIdx:]
	for i := range prioMuts {
		if prioMuts[i].Op != OpSetScopePriority {
			if out != nil {
				out.err = ErrInvalidArg
			}
			return nil
		}
	}

	// 1. Validate P's LeaseToken first.
	var ackEntry InProgEntry
	if !t.inProg.WithValidatedEntry(ackMut.ItemIDHash, ackMut.LeaseToken, func(e InProgEntry) {
		ackEntry = e
	}) {
		if out != nil {
			out.err = ErrInvalidLease
		}
		return nil
	}

	// 2. Validate ALL successors before mutating any state.
	seen := make(map[ItemKey]struct{}, len(succs))
	residentMismatch := make([]bool, len(succs))
	for i := range succs {
		s := &succs[i]
		if s.Op != OpEnqueue {
			if out != nil {
				out.err = ErrInvalidArg
			}
			return nil
		}
		if s.ItemIDHash == ackMut.ItemIDHash && t.arena.PackedItemIDMatches(ackEntry.ArenaHandle, ackEntry.EncodedLen, s.ItemID) {
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		if _, dup := seen[s.ItemIDHash]; dup {
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		seen[s.ItemIDHash] = struct{}{}

		var dupInProg bool
		t.inProg.WithEntry(s.ItemIDHash, func(ip InProgEntry) {
			if t.arena.PackedItemIDMatches(ip.ArenaHandle, ip.EncodedLen, s.ItemID) {
				dupInProg = true
			} else {
				residentMismatch[i] = true
			}
		})
		if dupInProg {
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		var dupL0 bool
		t.l0.WithEntry(s.ItemIDHash, func(ent l0Entry) {
			if t.arena.PackedItemIDMatches(ent.Entry.ArenaHandle, ent.Entry.EncodedLen, s.ItemID) {
				dupL0 = true
			} else {
				residentMismatch[i] = true
			}
		})
		if dupL0 {
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		st := t.stripeOf(s.Pointer)
		st.mu.Lock()
		dupHot := false
		if ps := st.ptrs[s.Pointer]; ps != nil {
			if existing, ok := ps.hw.GetByID(s.ItemIDHash); ok {
				if t.arena.PackedItemIDMatches(existing.ArenaHandle, existing.EncodedLen, s.ItemID) {
					dupHot = true
				} else {
					residentMismatch[i] = true
				}
			}
		}
		st.mu.Unlock()
		if dupHot {
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
	}

	type crossPtrCheck struct {
		ptr    PointerKey
		key    ItemKey
		itemID []byte
	}
	var crossChecks []crossPtrCheck

	t.trackerMu.Lock()
	var logicalErr error
	var trackerGrowErr error
	for i := range succs {
		s := &succs[i]
		if ref, _, tracked := t.tracker.GetByItem(s.ItemIDHash); tracked && !residentMismatch[i] {
			if ref.StateFlags&jobFlagInHot != 0 && ref.PointerHash != s.Pointer.PointerHash() {
				if otherPtr, ok := t.ptrReg.Lookup(ref.PointerHash); ok && otherPtr != s.Pointer {
					crossChecks = append(crossChecks, crossPtrCheck{ptr: otherPtr, key: s.ItemIDHash, itemID: s.ItemID})
				} else {
					logicalErr = ErrDuplicateItem
					break
				}
			} else {
				logicalErr = ErrDuplicateItem
				break
			}
		}
		if it, inTransit := t.inTransitCold[s.ItemIDHash]; inTransit &&
			!t.tombstones.IsColdItemDead(it.Pointer.Scope.L4, it.Pointer.PointerHash(), it.Item.GroupID, it.Item.ItemIDHash, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item)) &&
			bytes.Equal(it.Item.ItemID, s.ItemID) {
			logicalErr = ErrDuplicateItem
			break
		}
	}
	t.trackerMu.Unlock()
	if logicalErr == nil {
		for _, cc := range crossChecks {
			ost := t.stripeOf(cc.ptr)
			ost.mu.Lock()
			if ops := ost.ptrs[cc.ptr]; ops != nil {
				if existing, ok := ops.hw.GetByID(cc.key); ok && t.arena.PackedItemIDMatches(existing.ArenaHandle, existing.EncodedLen, cc.itemID) {
					logicalErr = ErrDuplicateItem
				}
			}
			ost.mu.Unlock()
			if logicalErr != nil {
				break
			}
		}
	}
	if logicalErr == nil && t.coldItemCount.Load() > 0 {
		for i := range succs {
			s := &succs[i]
			ent, _, ok, coldErr := t.lookupLiveColdItemErr(s.ItemIDHash)
			if coldErr != nil {
				if out != nil {
					out.err = coldErr
				}
				return coldErr
			}
			if ok && bytes.Equal(ent.ItemID, s.ItemID) {
				logicalErr = ErrDuplicateItem
				break
			}
		}
	}
	if logicalErr == nil {
		for i := range succs {
			s := &succs[i]
			t.seenRing.Prune(msToSec(s.NowMS))
			if t.seenRing.Contains(s.ItemIDHash, msToSec(s.NowMS)) {
				logicalErr = ErrIdempotentDuplicate
				break
			}
			if t.tombstones.HasAny() {
				if _, ok := t.tombstones.IsGroupCanceled(s.GroupID); ok {
					logicalErr = ErrCanceled
					break
				}
				if _, ok := t.tombstones.IsItemCanceled(s.ItemIDHash); ok {
					logicalErr = ErrCanceled
					break
				}
				if _, ok := t.tombstones.IsPointerCanceled(s.Pointer.PointerHash()); ok {
					logicalErr = ErrCanceled
					break
				}
			}
		}
	}
	if logicalErr == nil {
		if err := t.runs.ValidateCommitLease(ackMut.ItemIDHash, ackEntry.GroupID, succs); err != nil {
			logicalErr = err
		}
	}
	if logicalErr == nil {
		t.trackerMu.Lock()
		trackerGrowErr = t.tracker.EnsureCapacity(len(succs))
		t.trackerMu.Unlock()
	}
	if logicalErr != nil {
		if out != nil {
			out.err = logicalErr
		}
		return nil
	}
	if trackerGrowErr != nil {
		if out != nil {
			out.err = trackerGrowErr
		}
		return trackerGrowErr
	}

	// 3. Pre-allocate ALL arena handles before mutating ANY state.
	handles := make([]ArenaHandle, len(succs))
	encLens := make([]uint32, len(succs))
	for i := range succs {
		s := &succs[i]
		h, encLen, err := t.arena.AllocPackedItem(s.ItemID, s.ConstraintKeys, s.Payload)
		if err != nil {
			for j := 0; j < i; j++ {
				_ = t.arena.Free(handles[j])
			}
			if errors.Is(err, errArenaOutOfMemory) {
				err = ErrArenaFull
			}
			if out != nil {
				out.err = err
			}
			return err
		}
		handles[i] = h
		encLens[i] = encLen
	}

	// 4. All validations and allocations succeeded: commit Ack(P) + PriorityHints + Enqueue(S1..Sn).
	// Defer pruning ackedPtr until after all successor items are inserted so
	// same-pointer CommitLease preserves per-bucket telemetry (EWMA, sketches).
	// If any successor keeps ackEntry's tracked run alive (using the exact same
	// predicate as ValidateCommitLease), or if ackEntry itself is F, defer
	// runTracker removal until AFTER successors are recorded so NormalJobs never
	// passes through 0 and singleton locks are never transiently dropped.
	deferRunRemove := ackEntry.Flags&ItemFlagFinalize != 0 ||
		t.runs.CommitLeaseKeepsRunAlive(ackMut.ItemIDHash, succs)
	acked, ackedPtr, ackErr := t.applyAckLeaseLocked(lsn, ackMut, true, deferRunRemove)
	if ackErr != nil {
		for _, h := range handles {
			_ = t.arena.Free(h)
		}
		if out != nil {
			out.err = ackErr
		}
		return ackErr
	}
	if !acked {
		for _, h := range handles {
			_ = t.arena.Free(h)
		}
		if out != nil {
			out.err = ErrInvalidLease
		}
		return nil
	}
	if out != nil {
		out.acked = true
	}
	for i := range prioMuts {
		t.applySetScopePriorityLocked(&prioMuts[i])
	}
	for i := range succs {
		obsHash, obsSample := rec.enqueueObsAt(i)
		t.commitPreallocatedEnqueueLocked(lsn, &succs[i], handles[i], encLens[i], obsHash, obsSample)
	}
	var finErr error
	if deferRunRemove {
		if ackEntry.Flags&ItemFlagFinalize != 0 {
			if t.runs.OnFinalizeAcked(ackEntry.GroupID) {
				t.finalizeRearms.Add(1)
				t.arena.AddFinalizeReserved(finalizeArenaAllocBytes())
			}
		} else {
			toFin := t.runs.OnItemRemoved(ackMut.ItemIDHash)
			finErr = t.enqueueFinalizeSpecsLocked(lsn, ackMut.NowMS, toFin)
		}
	}
	ackSt := t.stripeOf(ackedPtr)
	ackSt.mu.Lock()
	if ps := ackSt.ptrs[ackedPtr]; ps != nil {
		t.maybePrunePointerLocked(ackSt, ps)
	}
	ackSt.mu.Unlock()
	if finErr != nil {
		if out != nil {
			out.err = finErr
		}
		return finErr
	}
	return nil
}

func (t *Table) commitPreallocatedEnqueueLocked(lsn uint64, m *Mutation, h ArenaHandle, encLen uint32, obsRawKeyHash uint64, obsKeySample []byte) {
	var events []ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	if pe, ok := st.pendingEnqueues[m.ItemIDHash]; ok && pe.lsn <= lsn {
		delete(st.pendingEnqueues, m.ItemIDHash)
	}
	ps := t.getOrCreatePointerLocked(st, m.Pointer)
	if m.Sequential {
		ps.sequential = true
	}

	entry := hotEntry{
		AtMS:        m.AtMS,
		ItemIDHash:  m.ItemIDHash,
		GroupID:     m.GroupID,
		EnqueueLSN:  lsn,
		LastMutLSN:  lsn,
		Flags:       m.Flags,
		Attempt:     m.Attempt,
		ArenaHandle: h,
		EncodedLen:  encLen,
	}

	oldDepth := ps.backlog()
	toL0 := m.AtMS > m.NowMS+L0ImmediateHorizonMS
	if toL0 {
		farFuture := m.AtMS > m.NowMS+L0MaxHorizonMS
		added, _ := t.l0.Add(m.Pointer, entry, farFuture)
		if !added {
			_ = t.arena.Free(h)
			st.mu.Unlock()
			return
		}
		ps.l0Count++
		t.l0ItemCount.Add(1)
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		_ = t.tracker.Upsert(m.GroupID, JobRef{
			ItemIDHash:  m.ItemIDHash,
			PointerHash: m.Pointer.PointerHash(),
			AtMS:        m.AtMS,
			EnqueueLSN:  lsn,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInL0,
		})
		t.trackerMu.Unlock()
	} else {
		if !ps.hw.Insert(entry) {
			_ = t.arena.Free(h)
			st.mu.Unlock()
			return
		}
		t.hotItemCount.Add(1)
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		_ = t.tracker.Upsert(m.GroupID, JobRef{
			ItemIDHash:  m.ItemIDHash,
			PointerHash: m.Pointer.PointerHash(),
			AtMS:        m.AtMS,
			EnqueueLSN:  lsn,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInHot,
		})
		t.trackerMu.Unlock()
		t.updatePointerReadinessLocked(ps, &events)
	}
	if obsRawKeyHash != 0 {
		ps.observeRawKeyLocked(obsRawKeyHash, obsKeySample)
	}
	if m.Flags&ItemFlagFinalize == 0 {
		t.runs.OnEnqueue(
			singletonLockKey{ScopeL4: m.Pointer.Scope.L4, KeyHash: m.SingletonKeyHash},
			m.HasSingletonKey, m.TrackSingleton,
			m.GroupID, m.ItemIDHash, m.Pointer.Scope, m.Pointer.PointerHash(),
		)
	}
	newDepth := ps.backlog()
	st.mu.Unlock()

	t.bufferTelemetryLocked(m.Pointer.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
	t.emitEvents(events)
}

func (t *Table) applyEnqueueLocked(lsn uint64, m *Mutation, prioMut *Mutation, out *applyOutcome, obsRawKeyHash uint64, obsKeySample []byte) error {
	var events []ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	if pe, ok := st.pendingEnqueues[m.ItemIDHash]; ok && pe.lsn <= lsn {
		delete(st.pendingEnqueues, m.ItemIDHash)
	}
	// Skip live duplicates (returning ExistingGroupID), post-ack idempotent
	// duplicates, or already-canceled entries deterministically before allocating.
	// Verify exact ItemID bytes when an ItemKey matches a resident item.
	var residentMismatch bool
	if ps := st.ptrs[m.Pointer]; ps != nil {
		if existing, dup := ps.hw.GetByID(m.ItemIDHash); dup {
			if t.arena.PackedItemIDMatches(existing.ArenaHandle, existing.EncodedLen, m.ItemID) {
				st.mu.Unlock()
				if out != nil {
					out.err = ErrDuplicateItem
					out.existingGroupID = existing.GroupID
				}
				return nil
			}
			residentMismatch = true
		}
	}
	var dupInProg bool
	var dupInProgGID [16]byte
	t.inProg.WithEntry(m.ItemIDHash, func(ip InProgEntry) {
		if t.arena.PackedItemIDMatches(ip.ArenaHandle, ip.EncodedLen, m.ItemID) {
			dupInProg = true
			dupInProgGID = ip.GroupID
		} else {
			residentMismatch = true
		}
	})
	if dupInProg {
		st.mu.Unlock()
		if out != nil {
			out.err = ErrDuplicateItem
			out.existingGroupID = dupInProgGID
		}
		return nil
	}
	var dupL0 bool
	var dupL0GID [16]byte
	t.l0.WithEntry(m.ItemIDHash, func(ent l0Entry) {
		if t.arena.PackedItemIDMatches(ent.Entry.ArenaHandle, ent.Entry.EncodedLen, m.ItemID) {
			dupL0 = true
			dupL0GID = ent.Entry.GroupID
		} else {
			residentMismatch = true
		}
	})
	if dupL0 {
		st.mu.Unlock()
		if out != nil {
			out.err = ErrDuplicateItem
			out.existingGroupID = dupL0GID
		}
		return nil
	}
	t.trackerMu.Lock()
	existingRef, existingGID, tracked := t.tracker.GetByItem(m.ItemIDHash)
	var otherHotPtr PointerKey
	var checkOtherHot bool
	if tracked && !residentMismatch {
		if existingRef.StateFlags&jobFlagInHot != 0 && existingRef.PointerHash != m.Pointer.PointerHash() {
			if p, ok := t.ptrReg.Lookup(existingRef.PointerHash); ok && p != m.Pointer {
				otherHotPtr = p
				checkOtherHot = true
			}
		}
		if !checkOtherHot {
			t.trackerMu.Unlock()
			st.mu.Unlock()
			if out != nil {
				out.err = ErrDuplicateItem
				out.existingGroupID = existingGID
			}
			return nil
		}
	}
	if !checkOtherHot {
		if it, inTransit := t.inTransitCold[m.ItemIDHash]; inTransit &&
			!t.tombstones.IsColdItemDead(it.Pointer.Scope.L4, it.Pointer.PointerHash(), it.Item.GroupID, it.Item.ItemIDHash, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item)) &&
			bytes.Equal(it.Item.ItemID, m.ItemID) {
			t.trackerMu.Unlock()
			st.mu.Unlock()
			if out != nil {
				out.err = ErrDuplicateItem
				out.existingGroupID = it.Item.GroupID
			}
			return nil
		}
	}
	t.trackerMu.Unlock()
	if checkOtherHot {
		st.mu.Unlock()
		otherSt := t.stripeOf(otherHotPtr)
		otherSt.mu.Lock()
		dupOther := false
		if ops := otherSt.ptrs[otherHotPtr]; ops != nil {
			if existing, ok := ops.hw.GetByID(m.ItemIDHash); ok {
				dupOther = t.arena.PackedItemIDMatches(existing.ArenaHandle, existing.EncodedLen, m.ItemID)
			}
		}
		otherSt.mu.Unlock()
		if dupOther {
			if out != nil {
				out.err = ErrDuplicateItem
				out.existingGroupID = existingGID
			}
			return nil
		}
		st.mu.Lock()
		t.trackerMu.Lock()
		if it, inTransit := t.inTransitCold[m.ItemIDHash]; inTransit &&
			!t.tombstones.IsColdItemDead(it.Pointer.Scope.L4, it.Pointer.PointerHash(), it.Item.GroupID, it.Item.ItemIDHash, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item)) &&
			bytes.Equal(it.Item.ItemID, m.ItemID) {
			t.trackerMu.Unlock()
			st.mu.Unlock()
			if out != nil {
				out.err = ErrDuplicateItem
				out.existingGroupID = it.Item.GroupID
			}
			return nil
		}
		t.trackerMu.Unlock()
	}
	ent, _, ok, coldErr := t.lookupLiveColdItemErr(m.ItemIDHash)
	if coldErr != nil {
		st.mu.Unlock()
		if out != nil {
			out.err = coldErr
		}
		return coldErr
	}
	if ok && bytes.Equal(ent.ItemID, m.ItemID) {
		st.mu.Unlock()
		if out != nil {
			out.err = ErrDuplicateItem
			out.existingGroupID = ent.GroupID
		}
		return nil
	}
	t.seenRing.Prune(msToSec(m.NowMS))
	if t.seenRing.Contains(m.ItemIDHash, msToSec(m.NowMS)) {
		st.mu.Unlock()
		if out != nil {
			out.err = ErrIdempotentDuplicate
		}
		return nil
	}
	if t.tombstones.HasAny() {
		if _, ok := t.tombstones.IsGroupCanceled(m.GroupID); ok {
			st.mu.Unlock()
			if out != nil {
				out.err = ErrCanceled
			}
			return nil
		}
		if _, ok := t.tombstones.IsItemCanceled(m.ItemIDHash); ok {
			st.mu.Unlock()
			if out != nil {
				out.err = ErrCanceled
			}
			return nil
		}
		if _, ok := t.tombstones.IsPointerCanceled(m.Pointer.PointerHash()); ok {
			st.mu.Unlock()
			if out != nil {
				out.err = ErrCanceled
			}
			return nil
		}
	}
	// Check singleton lock AFTER duplicate, seenRing, and tombstone checks so
	// duplicate/idempotent/canceled retries never acquire or leak a lock.
	if m.HasSingletonKey {
		lk := singletonLockKey{ScopeL4: m.Pointer.Scope.L4, KeyHash: m.SingletonKeyHash}
		if err := t.runs.CheckCanAcquire(lk, m.GroupID); err != nil {
			st.mu.Unlock()
			if out != nil {
				out.err = err
			}
			return nil
		}
	}
	t.trackerMu.Lock()
	if err := t.tracker.EnsureCapacity(1); err != nil {
		t.trackerMu.Unlock()
		st.mu.Unlock()
		if out != nil {
			out.err = err
		}
		return err
	}
	t.trackerMu.Unlock()

	h, encLen, err := t.arena.AllocPackedItem(m.ItemID, m.ConstraintKeys, m.Payload)
	if err != nil {
		st.mu.Unlock()
		if errors.Is(err, errArenaOutOfMemory) {
			err = ErrArenaFull
		}
		if out != nil {
			out.err = err
		}
		return err
	}

	ps := t.getOrCreatePointerLocked(st, m.Pointer)
	if m.Sequential {
		ps.sequential = true
	}

	entry := hotEntry{
		AtMS:        m.AtMS,
		ItemIDHash:  m.ItemIDHash,
		GroupID:     m.GroupID,
		EnqueueLSN:  lsn,
		LastMutLSN:  lsn,
		Flags:       m.Flags,
		Attempt:     m.Attempt,
		ArenaHandle: h,
		EncodedLen:  encLen,
	}

	oldDepth := ps.backlog()
	toL0 := m.AtMS > m.NowMS+L0ImmediateHorizonMS
	if toL0 {
		farFuture := m.AtMS > m.NowMS+L0MaxHorizonMS
		added, _ := t.l0.Add(m.Pointer, entry, farFuture)
		if !added {
			_ = t.arena.Free(h)
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		ps.l0Count++
		t.l0ItemCount.Add(1)
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		_ = t.tracker.Upsert(m.GroupID, JobRef{
			ItemIDHash:  m.ItemIDHash,
			PointerHash: m.Pointer.PointerHash(),
			AtMS:        m.AtMS,
			EnqueueLSN:  lsn,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInL0,
		})
		t.trackerMu.Unlock()
		if prioMut != nil {
			t.applySetScopePriorityLocked(prioMut)
		}
	} else {
		if !ps.hw.Insert(entry) {
			_ = t.arena.Free(h)
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		t.hotItemCount.Add(1)
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		_ = t.tracker.Upsert(m.GroupID, JobRef{
			ItemIDHash:  m.ItemIDHash,
			PointerHash: m.Pointer.PointerHash(),
			AtMS:        m.AtMS,
			EnqueueLSN:  lsn,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInHot,
		})
		t.trackerMu.Unlock()
		if prioMut != nil {
			t.applySetScopePriorityLocked(prioMut)
		}
		t.updatePointerReadinessLocked(ps, &events)
	}
	if obsRawKeyHash != 0 {
		ps.observeRawKeyLocked(obsRawKeyHash, obsKeySample)
	}
	if m.Flags&ItemFlagFinalize == 0 {
		t.runs.OnEnqueue(
			singletonLockKey{ScopeL4: m.Pointer.Scope.L4, KeyHash: m.SingletonKeyHash},
			m.HasSingletonKey, m.TrackSingleton,
			m.GroupID, m.ItemIDHash, m.Pointer.Scope, m.Pointer.PointerHash(),
		)
	}
	newDepth := ps.backlog()
	st.mu.Unlock()

	t.bufferTelemetryLocked(m.Pointer.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
	t.emitEvents(events)
	return nil
}
