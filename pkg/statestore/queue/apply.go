package queue

import (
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
		seenUnclaim := make(map[uint64]struct{}, len(muts))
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
				if ref, _, ok := t.tracker.GetByItem(m.ItemIDHash); ok &&
					ref.StateFlags&jobFlagInCold != 0 &&
					ref.PointerHash == m.Pointer.PointerHash() &&
					(m.ExpectedMutLSN == 0 || ref.mutLSN() == m.ExpectedMutLSN) &&
					ref.AtMS <= cutoffMS {
					needColdAlloc = true
				}
				t.trackerMu.Unlock()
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
			t.applyExtendLeaseLocked(lsn, m, out)
		case OpAckLease:
			acked, _ := t.applyAckLeaseLocked(m, false)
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
			t.applyBulkCancelLocked(lsn, m)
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
		}
	}
	return out, nil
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
	if _, ok := t.inProg.Validate(ackMut.ItemIDHash, ackMut.LeaseToken); !ok {
		if out != nil {
			out.err = ErrInvalidLease
		}
		return nil
	}

	// 2. Validate ALL successors before mutating any state.
	seen := make(map[uint64]struct{}, len(succs))
	for i := range succs {
		s := &succs[i]
		if s.Op != OpEnqueue {
			if out != nil {
				out.err = ErrInvalidArg
			}
			return nil
		}
		if s.ItemIDHash == ackMut.ItemIDHash {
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

		if _, leased := t.inProg.Get(s.ItemIDHash); leased {
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		if t.l0.Has(s.ItemIDHash) {
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		st := t.stripeOf(s.Pointer)
		st.mu.Lock()
		dupHot := false
		if ps := st.ptrs[s.Pointer]; ps != nil && ps.hw.HasID(s.ItemIDHash) {
			dupHot = true
		}
		st.mu.Unlock()
		if dupHot {
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
	}

	t.trackerMu.Lock()
	var logicalErr error
	var trackerGrowErr error
	for i := range succs {
		s := &succs[i]
		if _, _, tracked := t.tracker.GetByItem(s.ItemIDHash); tracked {
			logicalErr = ErrDuplicateItem
			break
		}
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
	if logicalErr == nil {
		trackerGrowErr = t.tracker.EnsureCapacity(len(succs))
	}
	t.trackerMu.Unlock()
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
	acked, ackedPtr := t.applyAckLeaseLocked(ackMut, true)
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
	ackSt := t.stripeOf(ackedPtr)
	ackSt.mu.Lock()
	if ps := ackSt.ptrs[ackedPtr]; ps != nil {
		t.maybePrunePointerLocked(ackSt, ps)
	}
	ackSt.mu.Unlock()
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
		t.tracker.RegisterPointer(m.Pointer)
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
		t.tracker.RegisterPointer(m.Pointer)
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
	if ps := st.ptrs[m.Pointer]; ps != nil {
		if existing, dup := ps.hw.GetByID(m.ItemIDHash); dup {
			st.mu.Unlock()
			if out != nil {
				out.err = ErrDuplicateItem
				out.existingGroupID = existing.GroupID
			}
			return nil
		}
	}
	if ip, leased := t.inProg.Get(m.ItemIDHash); leased {
		st.mu.Unlock()
		if out != nil {
			out.err = ErrDuplicateItem
			out.existingGroupID = ip.GroupID
		}
		return nil
	}
	t.trackerMu.Lock()
	_, existingGID, tracked := t.tracker.GetByItem(m.ItemIDHash)
	if tracked {
		t.trackerMu.Unlock()
		st.mu.Unlock()
		if out != nil {
			out.err = ErrDuplicateItem
			out.existingGroupID = existingGID
		}
		return nil
	}
	t.seenRing.Prune(msToSec(m.NowMS))
	if t.seenRing.Contains(m.ItemIDHash, msToSec(m.NowMS)) {
		t.trackerMu.Unlock()
		st.mu.Unlock()
		if out != nil {
			out.err = ErrIdempotentDuplicate
		}
		return nil
	}
	if t.tombstones.HasAny() {
		if _, ok := t.tombstones.IsGroupCanceled(m.GroupID); ok {
			t.trackerMu.Unlock()
			st.mu.Unlock()
			if out != nil {
				out.err = ErrCanceled
			}
			return nil
		}
		if _, ok := t.tombstones.IsItemCanceled(m.ItemIDHash); ok {
			t.trackerMu.Unlock()
			st.mu.Unlock()
			if out != nil {
				out.err = ErrCanceled
			}
			return nil
		}
		if _, ok := t.tombstones.IsPointerCanceled(m.Pointer.PointerHash()); ok {
			t.trackerMu.Unlock()
			st.mu.Unlock()
			if out != nil {
				out.err = ErrCanceled
			}
			return nil
		}
	}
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
		t.tracker.RegisterPointer(m.Pointer)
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
		t.tracker.RegisterPointer(m.Pointer)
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
	newDepth := ps.backlog()
	st.mu.Unlock()

	t.bufferTelemetryLocked(m.Pointer.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
	t.emitEvents(events)
	return nil
}
