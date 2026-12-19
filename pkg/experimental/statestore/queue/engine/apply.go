package engine

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

func (t *Table) applyAllocPackedItemLocked(itemID, constraintKeys, payload []byte) (ArenaHandle, uint32, error) {
	if t.applyForceArena {
		return t.arena.AllocPackedItemForce(itemID, constraintKeys, payload)
	}
	h, n, err := t.arena.AllocPackedItem(itemID, constraintKeys, payload)
	if err == queue.ErrArenaFull {
		t.applyArenaNeeded.Store(arenaChunkBytes(packedItemSize(itemID, constraintKeys, payload)))
	}
	return h, n, err
}

func (t *Table) applyReallocPackedItemLocked(oldHandle ArenaHandle, oldEncodedLen uint32, itemID, constraintKeys, payload []byte) (ArenaHandle, uint32, error) {
	if t.applyForceArena {
		return t.arena.ReallocPackedItemForce(oldHandle, oldEncodedLen, itemID, constraintKeys, payload)
	}
	h, n, err := t.arena.ReallocPackedItem(oldHandle, oldEncodedLen, itemID, constraintKeys, payload)
	if err == queue.ErrArenaFull {
		// replacement can reuse the bytes of the old item when oldHandle is valid.
		needed := arenaChunkBytes(packedItemSize(itemID, constraintKeys, payload))
		if oldHandle != InvalidArenaHandle {
			needed = max(0, needed-arenaChunkBytes(int(oldEncodedLen)))
		}
		t.applyArenaNeeded.Store(needed)
	}
	return h, n, err
}

// applyRecordLocked deterministically applies all mutations in one committed
// WAL record without reading any clock or RNG. Caller locks cmu (QueueCommit).
//
// Returns (outcome, infraErr). Deterministic logical rejections (e.g.
// ErrInvalidLease, ErrDuplicateItem, ErrCanceled) are recorded in outcome.err
// with infraErr == nil so appliedLSN advances identically across all replicas.
// Local capacity failures (ErrArenaFull) return non-nil infraErr without
// mutating state so drainCommittedLocked retains the record and does NOT
// advance appliedLSN.
func (t *Table) applyRecordLocked(lsn uint64, muts []Mutation, wantOutcome bool, rec *overlayRec, coldCache *applyColdCache) (*applyOutcome, error) {
	out, _, err := t.applyRecordLockedFrom(lsn, muts, 0, nil, wantOutcome, rec, coldCache)
	return out, err
}

func (t *Table) applyRecordLockedFrom(lsn uint64, muts []Mutation, startIdx int, out *applyOutcome, wantOutcome bool, rec *overlayRec, coldCache *applyColdCache) (*applyOutcome, int, error) {
	out, resumeIdx, infraErr := t.applyRecordLockedBody(lsn, muts, startIdx, out, wantOutcome, rec, coldCache)
	if infraErr == queue.ErrArenaFull {
		t.applyArenaIndex.Store(int64(resumeIdx))
	}
	if infraErr == nil {
		for i := range muts {
			if muts[i].NowMS > 0 {
				t.advanceLastAppliedNowMS(muts[i].NowMS)
			}
		}
	}
	return out, resumeIdx, infraErr
}

func (t *Table) applyRecordLockedBody(lsn uint64, muts []Mutation, startIdx int, out *applyOutcome, wantOutcome bool, rec *overlayRec, coldCache *applyColdCache) (*applyOutcome, int, error) {
	if wantOutcome && out == nil {
		out = &applyOutcome{}
	}
	if len(muts) == 0 || startIdx >= len(muts) {
		return out, len(muts), nil
	}

	if startIdx == 0 {
		// Atomic all-or-nothing CommitLease ([OpAckLease, OpEnqueue...]).
		if len(muts) > 1 && muts[0].Op == OpAckLease && muts[1].Op == OpEnqueue {
			err := t.applyCommitLeaseLocked(lsn, muts, out, rec, coldCache)
			return out, 0, err
		}

		// Atomic Enqueue with piggybacked priority hint ([OpSetScopePriority, OpEnqueue]
		// or [OpEnqueue, OpSetScopePriority]): OpSetScopePriority must ONLY take effect
		// if OpEnqueue passes all validation (duplicate/idempotent/canceled) and arena
		// allocation succeeds!
		if len(muts) == 2 {
			obsHash, obsSample := rec.enqueueObsAt(0)
			if muts[0].Op == OpSetScopePriority && muts[1].Op == OpEnqueue {
				err := t.applyEnqueueLocked(lsn, &muts[1], &muts[0], out, obsHash, obsSample, coldCache)
				return out, 0, err
			}
			if muts[0].Op == OpEnqueue && muts[1].Op == OpSetScopePriority {
				err := t.applyEnqueueLocked(lsn, &muts[0], &muts[1], out, obsHash, obsSample, coldCache)
				return out, 0, err
			}
		}

		// Atomic UnclaimAndPark ([OpUnclaim..., OpParkBucket?]): validate all
		// LeaseTokens, pointer ownership, and uniqueness before mutating any lease
		// or parking the pointer.
		if muts[0].Op == OpUnclaim {
			seenUnclaim := make(map[queue.ItemKey]struct{}, len(muts))
			for i := range muts {
				if muts[i].Op != OpUnclaim {
					continue
				}
				if _, dup := seenUnclaim[muts[i].ItemIDHash]; dup {
					if out != nil {
						out.err = queue.ErrInvalidArg
					}
					return out, 0, nil
				}
				seenUnclaim[muts[i].ItemIDHash] = struct{}{}
				cur, ok := t.inProg.Validate(muts[i].ItemIDHash, muts[i].LeaseToken)
				if !ok {
					if out != nil {
						out.err = queue.ErrInvalidLease
					}
					return out, 0, nil
				}
				if cur.Pointer != muts[i].Pointer {
					if out != nil {
						out.err = queue.ErrInvalidArg
					}
					return out, 0, nil
				}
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
	for i := startIdx; i < len(muts); i++ {
		if muts[i].Op == OpClaim {
			hasClaimOp = true
			break
		}
	}
	if hasClaimOp {
		var claimBytes int64
		for i := startIdx; i < len(muts); i++ {
			m := &muts[i]
			if m.Op != OpClaim {
				continue
			}
			if queue.IsFinalizePointer(m.Pointer) || m.Flags&queue.ItemFlagFinalize != 0 {
				continue
			}
			if t.scopeCtrl.IsPointerPaused(m.Pointer) {
				continue
			}
			st := t.stripeOf(m.Pointer)
			st.mu.Lock()
			ps := st.ptrs[m.Pointer]
			needColdAlloc := false
			var allocItemID, allocCK, allocPayload []byte
			// If a leading OpUnparkBucket targets this pointer or m.Confirm is set,
			// OpClaim skips ps.parked; pre-allocate cold items so ErrArenaFull still
			// aborts before earlier mutations mutate state.
			priorUnpark := startIdx == 0 && muts[0].Op == OpUnparkBucket && muts[0].HasPointer && muts[0].Pointer == m.Pointer
			if (ps == nil || ((!ps.parked || priorUnpark || m.Confirm) && !ps.hw.HasID(m.ItemIDHash))) && !t.l0.Has(m.ItemIDHash) {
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
						if ps != nil && it.Pointer == m.Pointer &&
							!t.tombstones.IsColdItemDead(m.Pointer.Scope.L4, m.Pointer.PointerHash(), it.Item.GroupID, m.ItemIDHash, it.Item.EnqueueLSN, itMutLSN) &&
							(m.ExpectedMutLSN == 0 || itMutLSN == m.ExpectedMutLSN) &&
							it.Item.AtMS <= cutoffMS {
							needColdAlloc = true
							allocItemID = it.Item.ItemID
							allocCK = it.Item.ConstraintKeys
							allocPayload = it.Item.Payload
						}
					} else {
						cv, ok := coldCache.lookupLiveItemView(t, m.ItemIDHash)
						if coldCache != nil && (t.coldSpillSeq.Load() != coldCache.spillSeq || (ps == nil && t.ptrOwnerSeq.Load() != coldCache.ownerSeq)) {
							st.mu.Unlock()
							for _, pa := range preClaimHandles {
								_ = t.arena.Free(pa.handle)
							}
							return out, startIdx, errApplyColdCacheStale
						}
						evictedParked := false
						if ps == nil && !m.Confirm {
							if meta, hasMeta := coldCache.lookupEvictedPtr(m.Pointer.PointerHash()); hasMeta && meta.Parked {
								evictedParked = true
							}
						}
						if ok &&
							!evictedParked &&
							cv.ptr == m.Pointer &&
							(m.ExpectedMutLSN == 0 || cv.entry.MutLSN == m.ExpectedMutLSN) &&
							cv.entry.AtMS <= cutoffMS {
							if !cv.hasPayload {
								st.mu.Unlock()
								for _, pa := range preClaimHandles {
									_ = t.arena.Free(pa.handle)
								}
								if coldCache != nil && (!coldCache.underColdGate || t.coldSpillSeq.Load() != coldCache.spillSeq) {
									return out, startIdx, errApplyColdCacheStale
								}
								if out != nil {
									out.err = errColdClaimPayloadMissing
								}
								return out, startIdx, errColdClaimPayloadMissing
							}
							needColdAlloc = true
							allocItemID = cv.itemID
							allocCK = cv.constraintKeys
							allocPayload = cv.payload
						}
					}
				}
			}
			st.mu.Unlock()
			if needColdAlloc {
				// after a failed allocation, count the rest of the cold
				// claims without allocating.  all must fit on the retry.
				if claimBytes > 0 {
					claimBytes += arenaChunkBytes(packedItemSize(allocItemID, allocCK, allocPayload))
					continue
				}
				h, encLen, err := t.applyAllocPackedItemLocked(allocItemID, allocCK, allocPayload)
				if err != nil {
					for _, pa := range preClaimHandles {
						claimBytes += arenaChunkBytes(int(pa.encLen))
						_ = t.arena.Free(pa.handle)
					}
					if errors.Is(err, errArenaOutOfMemory) {
						preClaimHandles = nil
						claimBytes += arenaChunkBytes(packedItemSize(allocItemID, allocCK, allocPayload))
						continue
					}
					if out != nil {
						out.err = err
					}
					return out, startIdx, err
				}
				if preClaimHandles == nil {
					preClaimHandles = make(map[int]preAllocClaim)
				}
				preClaimHandles[i] = preAllocClaim{handle: h, encLen: encLen}
			}
		}
		if claimBytes > 0 {
			t.applyArenaNeeded.Store(claimBytes)
			if out != nil {
				out.err = queue.ErrArenaFull
			}
			return out, startIdx, queue.ErrArenaFull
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
	for i := 0; i < startIdx; i++ {
		if muts[i].Op == OpEnqueue {
			enqIdx++
		}
	}
	for i := startIdx; i < len(muts); i++ {
		m := &muts[i]
		switch m.Op {
		case OpEnqueue:
			obsHash, obsSample := rec.enqueueObsAt(enqIdx)
			enqIdx++
			if err := t.applyEnqueueLocked(lsn, m, nil, out, obsHash, obsSample, coldCache); err != nil {
				return out, i, err
			}
		case OpClaim:
			var paHandle ArenaHandle
			var paLen uint32
			if pa, ok := preClaimHandles[i]; ok {
				paHandle = pa.handle
				paLen = pa.encLen
				delete(preClaimHandles, i)
			}
			if err := t.applyClaimLocked(lsn, m, out, len(muts), i, paHandle, paLen, coldCache); err != nil {
				return out, i, err
			}
		case OpExtendLease:
			if opErr := t.applyExtendLeaseLocked(lsn, m); opErr != nil {
				out.setMutErr(len(muts), i, opErr)
			}
		case OpAckLease:
			acked, _, _, _, err := t.applyAckLeaseLocked(lsn, m, false, false)
			if err != nil {
				if out != nil {
					out.err = err
				}
				return out, i, err
			}
			if out != nil {
				if acked {
					out.acked = true
					out.droppedCanceled++
					out.scavenged++
				} else if !isScavengeBatch {
					out.setMutErr(len(muts), i, queue.ErrInvalidLease)
				}
			}
		case OpUnclaim:
			if err := t.applyUnclaimLocked(lsn, m); err != nil {
				if out != nil {
					out.err = err
				}
				return out, i, err
			}
		case OpRequeue:
			if err := t.applyRequeueWithCacheLocked(lsn, m, out, coldCache); err != nil {
				return out, i, err
			}
		case OpCancelGroup:
			if err := t.applyCancelGroupLocked(lsn, m); err != nil {
				if out != nil {
					out.err = err
				}
				return out, i, err
			}
		case OpCancelItem:
			if err := t.applyCancelItemLocked(lsn, m, coldCache); err != nil {
				if out != nil {
					out.err = err
				}
				return out, i, err
			}
		case OpCancelPointer:
			if err := t.applyCancelPointerLocked(lsn, m); err != nil {
				if out != nil {
					out.err = err
				}
				return out, i, err
			}
		case OpBulkCancel:
			if err := t.applyBulkCancelLocked(lsn, m); err != nil {
				if out != nil {
					out.err = err
				}
				return out, i, err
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
			if err := t.applyMutateItemByIDLocked(lsn, m, out, coldCache); err != nil {
				return out, i, err
			}
		case OpReleaseSingleton:
			t.applyReleaseSingletonLocked(m, out)
		case OpReconcileRun:
			if err := t.applyReconcileRunLocked(lsn, m, coldCache); err != nil {
				if out != nil && !errors.Is(err, errApplyColdCacheStale) {
					out.err = err
				}
				return out, i, err
			}
		case OpTrackerDigest:
			t.applyTrackerDigestLocked(lsn, m)
		}
	}
	return out, len(muts), nil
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

// ErrRunTrackerCorrupt marks an apply step that found the run tracker and the
// queue out of agreement after the op had already changed state.
var ErrRunTrackerCorrupt = errors.New("statestore/queue: run tracker corrupt")

// recordRunTrackerFatal counts a replica-local infrastructure failure (mmap,
// closed arena) that left the run tracker and the queue out of agreement, and
// latches it in the cold index fatal error slot.  Shard.UnhealthyError then
// reports the shard, and 0x13 checkpoints stop until state is restored, so the
// state is never written to a checkpoint.
func (t *Table) recordRunTrackerFatal(err error) {
	t.runTrackerFatals.Add(1)
	t.recordColdIdxFatalErr(fmt.Errorf("%w: %v", ErrRunTrackerCorrupt, err))
}

// recordRunTrackerAnomaly counts a run tracker anomaly that every replica
// finds at the same LSN.  it does not mark the shard unhealthy or stop
// checkpoints, because that would stop the shard on every replica and let the
// WAL grow.  the reconcile pass on the primary repairs the run.
func (t *Table) recordRunTrackerAnomaly(kind uint8, groupID [16]byte, err error) {
	if int(kind) >= len(t.recon.anomalies) {
		kind = 0
	}
	n := t.recon.anomalies[kind].Add(1)
	if n&(n-1) == 0 {
		t.slogger().Warn("statestore/queue: run tracker anomaly",
			"vshard", t.vshard,
			"kind", runTrackerAnomalyName(kind),
			"group_id", fmt.Sprintf("%x", groupID),
			"count", n,
			"err", err,
		)
	}
}

// commitFinalizeSpecsLocked materializes queue-generated finalize jobs F into
// FinalizePointer.hw whenever the dedicated 64-byte finalize pool has headroom,
// and durably stages any overflow into t.pendingFinalizes so apply never stalls
// with ErrArenaFull even when a wide cancel exceeds FinalizePoolMaxBytes.
// the caller locks cmu and must not own any QueueStripe or QueueTracker.
func (t *Table) commitFinalizeSpecsLocked(lsn uint64, nowMS int64, specs []FinalizeSpec) {
	if len(specs) == 0 {
		return
	}
	if nowMS <= 0 {
		nowMS = t.lastAppliedNowMS.Load()
	}
	slotBytes := finalizeArenaAllocBytes()
	reservedForCold := false
	for i := range specs {
		spec := specs[i]
		if t.pendingFinalizes.Has(spec.GroupID) || t.finalizeMaterializedInMemory(spec.GroupID) {
			t.recordRunTrackerAnomaly(RunTrackerAnomalyDuplicateFinalize, spec.GroupID, fmt.Errorf("finalize job of run %x is already live", spec.GroupID))
			continue
		}
		canDirectInsert := t.pendingFinalizes.Len() == 0
		if canDirectInsert && t.shouldReserveFinalizeSlotForCold() && slotBytes > 0 &&
			t.arena.FinalizeAvailableBytes() < 2*slotBytes {
			canDirectInsert = false
			reservedForCold = true
		}
		if canDirectInsert {
			idBuf := queue.FinalizeItemIDBuf(spec.GroupID)
			h, encLen, err := t.arena.AllocPackedFinalizeItem(idBuf[:])
			if err == nil {
				t.trackerMu.Lock()
				growErr := t.tracker.EnsureCapacity(1)
				t.trackerMu.Unlock()
				if growErr == nil {
					inserted, dup, insErr := t.insertFinalizeItemLocked(lsn, nowMS, spec, h, encLen)
					if insErr == nil && inserted && !dup {
						t.noteDRAMFinalizeMaterialized(1)
					}
					continue
				}
				_ = t.arena.Free(h)
			}
		}
		pe := PendingFinalizeEntry{
			GroupID:    spec.GroupID,
			Scope:      spec.Scope,
			EnqueueLSN: lsn,
			AtMS:       nowMS,
		}
		if t.pendingFinalizes.PushBack(pe) {
			t.runs.SetPendingFinalize(spec.GroupID, true)
		}
	}
	if t.pendingFinalizes.Len() > 0 && slotBytes > 0 && t.arena.FinalizeAvailableBytes() >= slotBytes {
		_, _ = t.materializePendingFinalizesLocked(len(specs), true)
	} else if reservedForCold {
		t.notifyExternalReady()
	}
}

// afterFinalizeSlotFreedLocked refills DRAM pending finalizes after a 64-byte
// finalize slot is freed while reserving at least one slot for cold pending
// finalizes whenever resident arrivals have reached the fairness streak cap.
// caller locks cmu and must not own any QueueStripe or QueueTracker.
func (t *Table) afterFinalizeSlotFreedLocked(maxInline int) {
	slotBytes := finalizeArenaAllocBytes()
	hasCold := t.evictedPendingFinCount.Load() > 0 &&
		t.stagedRunCancelEpochLoad() == 0
	if t.pendingFinalizes.Len() > 0 {
		_, _ = t.materializePendingFinalizesLocked(maxInline, true)
	}
	if hasCold && slotBytes > 0 && t.arena.FinalizeAvailableBytes() >= slotBytes {
		t.notifyExternalReady()
	}
}

// MaterializePendingFinalizes drains up to maxBatch pending finalize entries
// from t.pendingFinalizes and ColdIndex ('f'/'k') into FinalizePointer.hw as
// 64-byte finalize pool slots become available, emitting ReadyEventReady
// transitions for ClaimWork.
// When the entire finalize pool is pinned by sleeping future retries (zero
// in-progress F and zero due hot F) while a pending finalize is due,
// it allows one anti-starvation progress slot so pending finalizes never starve.
func (t *Table) MaterializePendingFinalizes(maxBatch int) (int, error) {
	if t.closed.Load() {
		return 0, queue.ErrClosed
	}
	if !t.HasMaterializablePendingFinalizes() {
		return 0, nil
	}
	if maxBatch <= 0 {
		maxBatch = 256
	}
	nowMS := t.EffectiveNowMS(t.clock.NowMS())
	total := 0

	// Give spilled ColdIndex ('f'/'k') entries first turn when cold pending
	// finalizes are present (splitting multi-slot batches fairly with DRAM so
	// neither tier starves; falling through immediately to DRAM if cold yields 0).
	slotBytes := finalizeArenaAllocBytes()
	coldAvail := t.evictedPendingFinCount.Load() > 0 &&
		t.partialApplyLSNAtomic.Load() == 0 &&
		t.stagedRunCancelEpochLoad() == 0
	if coldAvail && slotBytes > 0 && t.arena.FinalizeAvailableBytes() >= slotBytes {
		availSlots := int(t.arena.FinalizeAvailableBytes() / slotBytes)
		coldBudget := min(maxBatch, availSlots)
		if t.pendingFinalizes.Len() > 0 && coldBudget > 1 {
			coldBudget = max(1, coldBudget/2)
		}
		cn, cerr := t.materializeColdPendingFinalizes(coldBudget, nowMS, false)
		total += cn
		if cn > 0 {
			t.dramFinMaterializeStreak.Store(0)
		}
		if cerr != nil {
			return total, cerr
		}
	}

	rem := maxBatch - total
	t.cmu.Lock()
	if t.closed.Load() {
		t.cmu.Unlock()
		return total, queue.ErrClosed
	}
	if rem > 0 {
		n, err := t.materializePendingFinalizesLocked(rem, false)
		total += n
		if err != nil {
			t.unlockCommit()
			return total, err
		}
	}
	tryColdAntiStarve := false
	if t.arena.FinalizeAvailableBytes() < slotBytes &&
		t.inProgFinCount.Load() == 0 &&
		((t.hotFinCount.Load() == 0 && t.l0FinCount.Load() > 0) || (t.hotFinCount.Load() > 0 && t.hotFinMinAtMS.Load() > nowMS)) {
		if t.evictedPendingFinCount.Load() > 0 && t.partialApplyLSNAtomic.Load() == 0 && t.stagedRunCancelEpochLoad() == 0 {
			tryColdAntiStarve = true
		} else if t.pendingFinalizes.Len() > 0 {
			pe, ok := t.pendingFinalizes.PeekFront()
			if ok && pe.AtMS <= nowMS {
				fn, ferr := t.materializeOnePendingFinalizeForceLocked()
				total += fn
				t.unlockCommit()
				return total, ferr
			}
		}
	}
	t.unlockCommit()

	if tryColdAntiStarve {
		cn, cerr := t.materializeColdPendingFinalizes(1, nowMS, true)
		total += cn
		if cn > 0 {
			t.dramFinMaterializeStreak.Store(0)
		}
		if cerr != nil || cn > 0 {
			return total, cerr
		}
		t.cmu.Lock()
		defer t.unlockCommit()
		if t.closed.Load() {
			return total, queue.ErrClosed
		}
		if t.pendingFinalizes.Len() > 0 &&
			t.arena.FinalizeAvailableBytes() < slotBytes &&
			t.inProgFinCount.Load() == 0 &&
			((t.hotFinCount.Load() == 0 && t.l0FinCount.Load() > 0) || (t.hotFinCount.Load() > 0 && t.hotFinMinAtMS.Load() > nowMS)) {
			pe, ok := t.pendingFinalizes.PeekFront()
			if ok && pe.AtMS <= nowMS {
				dn, derr := t.materializeOnePendingFinalizeForceLocked()
				total += dn
				return total, derr
			}
		}
	}
	return total, nil
}

// materializePendingFinalizesLocked streams up to maxBatch pending finalize
// entries into FinalizePointer.hw while finalize pool headroom is available.
// When reserveForCold is true (inline WAL apply paths), leaves at least one
// finalize pool slot free and notifies external ready waiters once resident
// materializations reach maxDRAMFinStreakWhenColdPending while cold pending
// finalizes are waiting on disk.
// errArenaOutOfMemory cleanly stops the batch and returns (materialized, nil);
// infrastructure errors (e.g. closed arena or tracker capacity failure) are
// surfaced to the caller.
// caller locks cmu and must not own any QueueStripe or QueueTracker.
func (t *Table) materializePendingFinalizesLocked(maxBatch int, reserveForCold bool) (int, error) {
	if maxBatch <= 0 {
		maxBatch = 256
	}
	slotBytes := finalizeArenaAllocBytes()
	materialized := 0
	for materialized < maxBatch {
		if reserveForCold && t.shouldReserveFinalizeSlotForCold() && slotBytes > 0 &&
			t.arena.FinalizeAvailableBytes() < 2*slotBytes {
			t.notifyExternalReady()
			break
		}
		pe, ok := t.pendingFinalizes.PeekFront()
		if !ok {
			break
		}
		idBuf := queue.FinalizeItemIDBuf(pe.GroupID)
		h, encLen, err := t.arena.AllocPackedFinalizeItem(idBuf[:])
		if err != nil {
			if errors.Is(err, errArenaOutOfMemory) {
				break
			}
			return materialized, err
		}
		t.trackerMu.Lock()
		growErr := t.tracker.EnsureCapacity(1)
		t.trackerMu.Unlock()
		if growErr != nil {
			_ = t.arena.Free(h)
			return materialized, growErr
		}
		runSeqEntered := t.beginRunOwnerSeqLocked()
		inserted, dup, insErr := t.insertFinalizeItemLocked(pe.EnqueueLSN, pe.AtMS, FinalizeSpec{
			GroupID: pe.GroupID,
			Scope:   pe.Scope,
		}, h, encLen)
		if insErr == nil {
			if _, popped := t.pendingFinalizes.PopByGroupID(pe.GroupID); popped {
				t.runs.SetPendingFinalize(pe.GroupID, false)
			}
		}
		t.endRunOwnerSeqLocked(runSeqEntered)
		if insErr != nil {
			return materialized, insErr
		}
		if inserted && !dup {
			materialized++
			t.noteDRAMFinalizeMaterialized(1)
		}
	}
	return materialized, nil
}

// materializeOnePendingFinalizeForceLocked materializes the front pending
// finalize entry via AllocPackedFinalizeItemForce for the anti-starvation
// progress slot when all finalize pool slots are pinned by sleeping retries.
// caller locks cmu and must not own any QueueStripe or QueueTracker.
func (t *Table) materializeOnePendingFinalizeForceLocked() (int, error) {
	pe, ok := t.pendingFinalizes.PeekFront()
	if !ok {
		return 0, nil
	}
	idBuf := queue.FinalizeItemIDBuf(pe.GroupID)
	h, encLen, err := t.arena.AllocPackedFinalizeItemForce(idBuf[:])
	if err != nil {
		return 0, err
	}
	t.trackerMu.Lock()
	growErr := t.tracker.EnsureCapacity(1)
	t.trackerMu.Unlock()
	if growErr != nil {
		_ = t.arena.Free(h)
		return 0, growErr
	}
	runSeqEntered := t.beginRunOwnerSeqLocked()
	inserted, dup, insErr := t.insertFinalizeItemLocked(pe.EnqueueLSN, pe.AtMS, FinalizeSpec{
		GroupID: pe.GroupID,
		Scope:   pe.Scope,
	}, h, encLen)
	if insErr == nil {
		if _, popped := t.pendingFinalizes.PopByGroupID(pe.GroupID); popped {
			t.runs.SetPendingFinalize(pe.GroupID, false)
		}
	}
	t.endRunOwnerSeqLocked(runSeqEntered)
	if insErr != nil {
		return 0, insErr
	}
	if inserted && !dup {
		return 1, nil
	}
	return 0, nil
}

const maxSpillHotFinalizeProbes = 64

// spillOneHotFinalizeLocked evicts one unleased, unmodified hot finalize job F
// from FinalizePointer.hw back to the front of t.pendingFinalizes to free one
// 64-byte finalize pool slot for a committed follower OpClaim(F). Probes are
// capped at maxSpillHotFinalizeProbes total entries examined across stripes; on
// exhaustion callers fall back immediately to AllocPackedFinalizeItemForce.
// caller locks cmu and must not own any QueueStripe or QueueTracker.
func (t *Table) spillOneHotFinalizeLocked(preferredPtr queue.PointerKey, excludeGID [16]byte) bool {
	probes := 0
	spillFromPSLocked := func(st *stripe, ptr queue.PointerKey, ps *pointerState) bool {
		var cand hotEntry
		var found bool
		ps.hw.ForEachReverse(func(e hotEntry) bool {
			probes++
			if e.Flags&queue.ItemFlagFinalize == 0 || e.GroupID == excludeGID {
				return probes < maxSpillHotFinalizeProbes
			}
			if e.Attempt != 0 || e.ScavengeCount != 0 || e.ProvisionalExpiries != 0 || e.LastMutLSN > e.EnqueueLSN {
				return probes < maxSpillHotFinalizeProbes
			}
			if _, pending := st.pendingClaims[e.ItemIDHash]; pending || t.prov.Has(e.ItemIDHash) {
				return probes < maxSpillHotFinalizeProbes
			}
			cand = e
			found = true
			return false
		})
		if !found {
			return false
		}
		oldDepth := ps.backlog()
		runSeqEntered := t.beginRunOwnerSeqLocked()
		deleted, ok := ps.hw.DeleteByID(cand.ItemIDHash)
		if !ok {
			t.endRunOwnerSeqLocked(runSeqEntered)
			return false
		}
		t.hotItemCount.Add(-1)
		t.hotFinCount.Add(-1)
		t.backlogSize.Add(-1)
		t.syncHotFinPointerLocked(ps)
		// Publish into pendingFinalizes BEFORE removing from tracker so
		// lock-free readers never observe a zero-visibility window.
		pe := PendingFinalizeEntry{
			GroupID:    deleted.GroupID,
			Scope:      ptr.Scope,
			EnqueueLSN: deleted.EnqueueLSN,
			AtMS:       deleted.AtMS,
		}
		if t.pendingFinalizes.PushFront(pe) {
			t.runs.SetPendingFinalize(deleted.GroupID, true)
		}
		t.endRunOwnerSeqLocked(runSeqEntered)
		t.trackerMu.Lock()
		t.tracker.RemoveItem(deleted.ItemIDHash)
		t.trackerMu.Unlock()
		_ = t.arena.Free(deleted.ArenaHandle)
		var events []queue.ReadyEvent
		newDepth := ps.backlog()
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
		st.mu.Unlock()
		t.bufferTelemetryLocked(ptr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
		t.emitEvents(events)
		return true
	}

	if queue.IsFinalizePointer(preferredPtr) {
		st := t.stripeOf(preferredPtr)
		st.mu.Lock()
		if ps := st.ptrs[preferredPtr]; ps != nil && ps.hw.Len() > 0 {
			if spillFromPSLocked(st, preferredPtr, ps) {
				return true
			}
		}
		st.mu.Unlock()
	}

	tryStripe := func(idx int) bool {
		if probes >= maxSpillHotFinalizeProbes {
			return false
		}
		st := &t.stripes[idx]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if probes >= maxSpillHotFinalizeProbes {
				break
			}
			if ptr == preferredPtr {
				continue
			}
			if !queue.IsFinalizePointer(ptr) || ps.hw.Len() == 0 {
				probes++
				continue
			}
			if spillFromPSLocked(st, ptr, ps) {
				return true
			}
		}
		st.mu.Unlock()
		return false
	}

	prefIdx := -1
	if queue.IsFinalizePointer(preferredPtr) {
		prefIdx = int(preferredPtr.StripeIndex())
		if tryStripe(prefIdx) {
			return true
		}
	}
	for i := 0; i < queue.StripeCount && probes < maxSpillHotFinalizeProbes; i++ {
		if i == prefIdx {
			continue
		}
		if tryStripe(i) {
			return true
		}
	}
	return false
}

// insertFinalizeItemLocked inserts a finalize job F into its dedicated
// FinalizePointer using an already-allocated (or reused from F_1) arena handle.
// it never allocates arena bytes and preserves atMS verbatim (creation sites
// resolve nowMS <= 0 beforehand so materialization from pendingFinalizes keeps
// the original AtMS).  the caller has already set Finalizing on the run.  a
// GroupJobTracker failure records a fatal shard error and frees h.  an F that
// is already in the hot window is an anomaly, and h is freed.
func (t *Table) insertFinalizeItemLocked(lsn uint64, atMS int64, spec FinalizeSpec, h ArenaHandle, encLen uint32) (inserted bool, dup bool, err error) {
	ptr := queue.FinalizePointer(spec.Scope)
	itemKey := queue.FinalizeItemKey(spec.GroupID)

	t.trackerMu.Lock()
	growErr := t.tracker.EnsureCapacity(1)
	t.trackerMu.Unlock()
	if growErr != nil {
		_ = t.arena.Free(h)
		t.recordRunTrackerFatal(fmt.Errorf("group job tracker capacity for the finalize job of run %x: %v", spec.GroupID, growErr))
		return false, false, growErr
	}

	var events []queue.ReadyEvent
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
		Flags:       queue.ItemFlagFinalize,
		ArenaHandle: h,
		EncodedLen:  encLen,
	}
	if !ps.hw.Insert(entry) {
		_ = t.arena.Free(h)
		t.maybePrunePointerLocked(st, ps)
		st.mu.Unlock()
		t.recordRunTrackerAnomaly(RunTrackerAnomalyDuplicateFinalize, spec.GroupID, fmt.Errorf("finalize job of run %x is already in the hot window", spec.GroupID))
		return false, true, nil
	}
	t.hotItemCount.Add(1)
	t.hotFinCount.Add(1)
	t.backlogSize.Add(1)
	t.syncHotFinPointerLocked(ps)
	t.trackerMu.Lock()
	upErr := t.tracker.Upsert(spec.GroupID, JobRef{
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

	if upErr != nil {
		t.recordRunTrackerFatal(fmt.Errorf("group job tracker upsert for the finalize job of run %x: %v", spec.GroupID, upErr))
	}
	t.bufferTelemetryLocked(ptr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
	t.emitEvents(events)
	return true, false, upErr
}

// applyCommitLeaseLocked applies CommitLease(P, [S1..Sn]) all-or-nothing:
//  1. Validate P's LeaseToken under QueueInProg.
//  2. Validate ALL successors S1..Sn (duplicates, canceled, intra-batch dups).
//  3. Pre-allocate ALL arena handles before mutating ANY state.
//     If arena allocation fails, free all pre-allocated handles and return
//     ErrArenaFull WITHOUT mutating P or advancing appliedLSN.
//  4. Only when all validations and allocations succeed, commit Ack(P) + Enqueue(S1..Sn).
func (t *Table) applyCommitLeaseLocked(lsn uint64, muts []Mutation, out *applyOutcome, rec *overlayRec, coldCache *applyColdCache) error {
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
				out.err = queue.ErrInvalidArg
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
			out.err = queue.ErrInvalidLease
		}
		return nil
	}

	// 2. Validate ALL successors before mutating any state.
	seen := make(map[queue.ItemKey]struct{}, len(succs))
	residentMismatch := make([]bool, len(succs))
	for i := range succs {
		s := &succs[i]
		if s.Op != OpEnqueue || queue.IsFinalizeItemID(s.ItemID) {
			if out != nil {
				out.err = queue.ErrInvalidArg
			}
			return nil
		}
		// staging rejects FinalizeOnEmpty on a successor.  a record that has it
		// commits without it on every replica.
		s.Flags &^= queue.ItemFlagFinalize | queue.ItemFlagFinalizeOnEmpty
		if s.ItemIDHash == ackMut.ItemIDHash && t.arena.PackedItemIDMatches(ackEntry.ArenaHandle, ackEntry.EncodedLen, s.ItemID) {
			if out != nil {
				out.err = queue.ErrDuplicateItem
			}
			return nil
		}
		if _, dup := seen[s.ItemIDHash]; dup {
			if out != nil {
				out.err = queue.ErrDuplicateItem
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
				out.err = queue.ErrDuplicateItem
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
				out.err = queue.ErrDuplicateItem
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
				out.err = queue.ErrDuplicateItem
			}
			return nil
		}
	}

	type crossPtrCheck struct {
		ptr    queue.PointerKey
		key    queue.ItemKey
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
					logicalErr = queue.ErrDuplicateItem
					break
				}
			} else {
				logicalErr = queue.ErrDuplicateItem
				break
			}
		}
		if it, inTransit := t.inTransitCold[s.ItemIDHash]; inTransit &&
			!t.tombstones.IsColdItemDead(it.Pointer.Scope.L4, it.Pointer.PointerHash(), it.Item.GroupID, it.Item.ItemIDHash, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item)) &&
			bytes.Equal(it.Item.ItemID, s.ItemID) {
			logicalErr = queue.ErrDuplicateItem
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
					logicalErr = queue.ErrDuplicateItem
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
			ent, _, ok := coldCache.lookupLiveItem(t, s.ItemIDHash)
			if ok && bytes.Equal(ent.ItemID, s.ItemID) {
				logicalErr = queue.ErrDuplicateItem
				break
			}
			if !ok && coldCache != nil && t.coldSpillSeq.Load() != coldCache.spillSeq {
				return errApplyColdCacheStale
			}
			if !s.Sequential {
				st := t.stripeOf(s.Pointer)
				st.mu.Lock()
				ps := st.ptrs[s.Pointer]
				_, seqOK := t.checkSeqCacheForNonSeqInsertLocked(s.Pointer, ps, coldCache)
				needCommitSeqCheck := t.coldIdx != nil && !queue.IsFinalizePointer(s.Pointer) &&
					ps != nil && ps.sequential &&
					s.Pointer == ackEntry.Pointer && ps.hw.Len() == 0 && ps.l0Count == 0 && ps.inProgCount == 1 && ps.inTransitCount == 0 &&
					(!ps.coldMetaLoaded || (ps.coldCount > 0 && t.tombstones.HasAny()))
				if seqOK && needCommitSeqCheck && coldCache != nil {
					if t.coldSpillSeq.Load() != coldCache.spillSeq || t.ptrOwnerSeq.Load() != coldCache.ownerSeq {
						seqOK = false
					} else if sv, has := coldCache.seqChecks[s.Pointer.PointerHash()]; !has || !sv.checked {
						seqOK = false
					}
				}
				st.mu.Unlock()
				if !seqOK {
					return errApplyColdCacheStale
				}
			}
		}
	}
	var supersededItemIndices []int
	if logicalErr == nil {
		for i := range succs {
			s := &succs[i]
			t.seenRing.Prune(msToSec(s.NowMS))
			if t.seenRing.Contains(s.ItemIDHash, msToSec(s.NowMS)) {
				logicalErr = queue.ErrIdempotentDuplicate
				break
			}
			if s.DropCanceled {
				logicalErr = queue.ErrCanceled
				break
			}
			if t.tombstones.HasAny() {
				if cLSN, ok := t.tombstones.IsGroupCanceled(s.GroupID); ok && cLSN > s.SupersedeTombstoneLSN {
					logicalErr = queue.ErrCanceled
					break
				}
				if cLSN, ok := t.tombstones.IsItemCanceled(s.ItemIDHash); ok {
					if cLSN > s.SupersedeTombstoneLSN {
						logicalErr = queue.ErrCanceled
						break
					}
					supersededItemIndices = append(supersededItemIndices, i)
				}
				if cLSN, ok := t.tombstones.IsPointerCanceled(s.Pointer.PointerHash()); ok && cLSN > s.SupersedeTombstoneLSN {
					logicalErr = queue.ErrCanceled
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
		growBy := len(succs)
		if ackEntry.Flags&queue.ItemFlagFinalize != 0 {
			// an ack of F can enqueue the next F after the successors.
			growBy++
		}
		t.trackerMu.Lock()
		trackerGrowErr = t.tracker.EnsureCapacity(growBy)
		t.trackerMu.Unlock()
		if trackerGrowErr == nil && len(supersededItemIndices) > 0 {
			trackerGrowErr = t.tombstones.EnsureSupersededCapacity(len(supersededItemIndices))
		}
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
		h, encLen, err := t.applyAllocPackedItemLocked(s.ItemID, s.ConstraintKeys, s.Payload)
		if err != nil {
			for j := 0; j < i; j++ {
				_ = t.arena.Free(handles[j])
			}
			if errors.Is(err, errArenaOutOfMemory) {
				// the parent stays leased until every successor has a chunk.
				var needed int64
				for j := range succs {
					m := &succs[j]
					needed += arenaChunkBytes(packedItemSize(m.ItemID, m.ConstraintKeys, m.Payload))
				}
				t.applyArenaNeeded.Store(needed)
				err = queue.ErrArenaFull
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
	// if any successor keeps ackEntry's tracked run alive (using the exact same
	// predicate as ValidateCommitLease), or if ackEntry itself is F, defer
	// runTracker removal until AFTER successors are recorded so NormalJobs never
	// passes through 0 and singleton locks are never transiently dropped.
	deferRunRemove := ackEntry.Flags&queue.ItemFlagFinalize != 0 ||
		t.runs.CommitLeaseKeepsRunAlive(ackMut.ItemIDHash, succs)
	acked, ackedPtr, keptFinHandle, keptFinLen, ackErr := t.applyAckLeaseLocked(lsn, ackMut, true, deferRunRemove)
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
			out.err = queue.ErrInvalidLease
		}
		return nil
	}
	if out != nil {
		out.acked = true
	}
	for i := range prioMuts {
		t.applySetScopePriorityLocked(&prioMuts[i])
	}
	for _, idx := range supersededItemIndices {
		s := &succs[idx]
		t.supersedeItemTombLocked(s.ItemIDHash, s.SupersedeTombstoneLSN)
	}
	for i := range succs {
		obsHash, obsSample := rec.enqueueObsAt(i)
		t.commitPreallocatedEnqueueLocked(lsn, &succs[i], handles[i], encLens[i], obsHash, obsSample, coldCache)
	}
	if deferRunRemove {
		if ackEntry.Flags&queue.ItemFlagFinalize != 0 {
			rearmed, reEnqueue := t.runs.OnFinalizeAcked(ackEntry.GroupID)
			if reEnqueue != nil {
				t.finalizeRearms.Add(1)
				reAtMS := ackMut.NowMS
				if reAtMS <= 0 {
					reAtMS = t.lastAppliedNowMS.Load()
				}
				t.insertFinalizeItemLocked(lsn, reAtMS, *reEnqueue, keptFinHandle, keptFinLen)
			} else {
				if keptFinHandle != InvalidArenaHandle {
					_ = t.arena.Free(keptFinHandle)
				}
				if rearmed {
					t.finalizeRearms.Add(1)
				}
				t.afterFinalizeSlotFreedLocked(16)
			}
		} else {
			toFin := t.runs.OnItemRemoved(ackMut.ItemIDHash)
			t.commitFinalizeSpecsLocked(lsn, ackMut.NowMS, toFin)
		}
	}
	ackSt := t.stripeOf(ackedPtr)
	ackSt.mu.Lock()
	if ps := ackSt.ptrs[ackedPtr]; ps != nil {
		t.maybePrunePointerLocked(ackSt, ps)
	}
	ackSt.mu.Unlock()
	return nil
}

// supersedeItemTombLocked replaces the item tombstone of an accepted enqueue.
// the caller reserved the superseded table capacity, so only a closed table
// fails here.  a failure keeps a tombstone that other replicas removed, so it
// marks the shard unhealthy and stops 0x13 checkpoints.
func (t *Table) supersedeItemTombLocked(key queue.ItemKey, through uint64) {
	if err := t.tombstones.SupersedeItem(key, through); err != nil {
		t.recordColdIdxFatalErr(fmt.Errorf("statestore/queue: replace item tombstone %x at LSN %d: %w", key, through, err))
	}
}

func (t *Table) commitPreallocatedEnqueueLocked(lsn uint64, m *Mutation, h ArenaHandle, encLen uint32, obsRawKeyHash uint64, obsKeySample []byte, coldCache *applyColdCache) {
	var events []queue.ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	if pe, ok := st.pendingEnqueues[m.ItemIDHash]; ok && pe.lsn.Load() <= lsn {
		delete(st.pendingEnqueues, m.ItemIDHash)
	}
	var seqView applyColdSeqView
	if !m.Sequential && coldCache != nil {
		seqView = coldCache.seqChecks[m.Pointer.PointerHash()]
	}
	ps := t.getOrCreatePointerLocked(st, m.Pointer)
	st.touchPointerLRULocked(ps, t.lruAccessSeq.Add(1))
	applySeqModeOnInsertLocked(ps, m.Sequential, seqView)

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
		ps.stateRev++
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
		ps.stateRev++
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
		if t.applyTrackAsyncSpill && t.persistedCommitLSN.Load() > 0 && t.needsAsyncSpillLocked(ps, t.AdaptiveKHot()) {
			t.recordApplyAsyncSpillPtrLocked(m.Pointer)
		}
	}
	t.tombstones.reopen(&m.GroupID, m.Pointer.PointerHash(), m.SupersedeTombstoneLSN)
	if obsRawKeyHash != 0 {
		ps.observeRawKeyLocked(obsRawKeyHash, obsKeySample)
	}
	if m.Flags&queue.ItemFlagFinalize == 0 {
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

func (t *Table) applyEnqueueLocked(lsn uint64, m *Mutation, prioMut *Mutation, out *applyOutcome, obsRawKeyHash uint64, obsKeySample []byte, coldCache *applyColdCache) error {
	if queue.IsFinalizeItemID(m.ItemID) || queue.IsFinalizePointer(m.Pointer) {
		// staging rejects these.  only apply enqueues F, through
		// insertFinalizeItemLocked.
		if out != nil {
			out.err = queue.ErrInvalidArg
		}
		return nil
	}
	ptrHash := m.Pointer.PointerHash()
	// Pre-allocate the packed arena chunk off st.mu so arena.mu and payload
	// memcpy do not extend stripe lock hold time.  allocErr is deferred until
	// after all deterministic reject checks so replica reject precedence is
	// unchanged; unused handles are freed after st.mu.Unlock().
	h, encLen, allocErr := t.applyAllocPackedItemLocked(m.ItemID, m.ConstraintKeys, m.Payload)
	allocConsumed := false
	defer func() {
		if allocErr == nil && !allocConsumed {
			_ = t.arena.Free(h)
		}
	}()
	var events []queue.ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	if pe, ok := st.pendingEnqueues[m.ItemIDHash]; ok && pe.lsn.Load() <= lsn {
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
					out.err = queue.ErrDuplicateItem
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
			out.err = queue.ErrDuplicateItem
			out.existingGroupID = dupInProgGID
		}
		return nil
	}
	var dupL0 bool
	var dupL0GID [16]byte
	if t.l0ItemCount.Load() > 0 {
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
				out.err = queue.ErrDuplicateItem
				out.existingGroupID = dupL0GID
			}
			return nil
		}
	}
	var trackerCapErr error
	var trackerCapChecked bool
	t.trackerMu.Lock()
	existingRef, existingGID, tracked := t.tracker.GetByItem(m.ItemIDHash)
	var otherHotPtr queue.PointerKey
	var checkOtherHot bool
	if tracked && !residentMismatch {
		if existingRef.StateFlags&jobFlagInHot != 0 && existingRef.PointerHash != ptrHash {
			if p, ok := t.ptrReg.Lookup(existingRef.PointerHash); ok && p != m.Pointer {
				otherHotPtr = p
				checkOtherHot = true
			}
		}
		if !checkOtherHot {
			t.trackerMu.Unlock()
			st.mu.Unlock()
			if out != nil {
				out.err = queue.ErrDuplicateItem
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
				out.err = queue.ErrDuplicateItem
				out.existingGroupID = it.Item.GroupID
			}
			return nil
		}
		if !tracked {
			trackerCapErr = t.tracker.EnsureCapacity(1)
			trackerCapChecked = true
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
				out.err = queue.ErrDuplicateItem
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
				out.err = queue.ErrDuplicateItem
				out.existingGroupID = it.Item.GroupID
			}
			return nil
		}
		t.trackerMu.Unlock()
	}
	ent, _, ok := coldCache.lookupLiveItem(t, m.ItemIDHash)
	if ok && bytes.Equal(ent.ItemID, m.ItemID) {
		st.mu.Unlock()
		if out != nil {
			out.err = queue.ErrDuplicateItem
			out.existingGroupID = ent.GroupID
		}
		return nil
	}
	if !ok && coldCache != nil && t.coldSpillSeq.Load() != coldCache.spillSeq {
		st.mu.Unlock()
		return errApplyColdCacheStale
	}
	t.seenRing.Prune(msToSec(m.NowMS))
	if t.seenRing.Contains(m.ItemIDHash, msToSec(m.NowMS)) {
		st.mu.Unlock()
		if out != nil {
			out.err = queue.ErrIdempotentDuplicate
		}
		return nil
	}
	if m.DropCanceled {
		st.mu.Unlock()
		if out != nil {
			out.err = queue.ErrCanceled
		}
		return nil
	}
	supersedeItemTomb := false
	if t.tombstones.HasAny() {
		if cLSN, ok := t.tombstones.IsGroupCanceled(m.GroupID); ok && cLSN > m.SupersedeTombstoneLSN {
			st.mu.Unlock()
			if out != nil {
				out.err = queue.ErrCanceled
			}
			return nil
		}
		if cLSN, ok := t.tombstones.IsItemCanceled(m.ItemIDHash); ok {
			if cLSN > m.SupersedeTombstoneLSN {
				st.mu.Unlock()
				if out != nil {
					out.err = queue.ErrCanceled
				}
				return nil
			}
			supersedeItemTomb = true
		}
		if cLSN, ok := t.tombstones.IsPointerCanceled(ptrHash); ok && cLSN > m.SupersedeTombstoneLSN {
			st.mu.Unlock()
			if out != nil {
				out.err = queue.ErrCanceled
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
	var seqView applyColdSeqView
	if !m.Sequential {
		var seqOK bool
		seqView, seqOK = t.checkSeqCacheForNonSeqInsertLocked(m.Pointer, st.ptrs[m.Pointer], coldCache)
		if !seqOK {
			st.mu.Unlock()
			return errApplyColdCacheStale
		}
	}
	if !trackerCapChecked {
		t.trackerMu.Lock()
		trackerCapErr = t.tracker.EnsureCapacity(1)
		t.trackerMu.Unlock()
	}
	if trackerCapErr != nil {
		st.mu.Unlock()
		if out != nil {
			out.err = trackerCapErr
		}
		return trackerCapErr
	}
	if supersedeItemTomb {
		if err := t.tombstones.EnsureSupersededCapacity(1); err != nil {
			st.mu.Unlock()
			if out != nil {
				out.err = err
			}
			return err
		}
	}

	if allocErr != nil {
		st.mu.Unlock()
		err := allocErr
		if errors.Is(err, errArenaOutOfMemory) {
			err = queue.ErrArenaFull
		}
		if out != nil {
			out.err = err
		}
		return err
	}

	ps := t.getOrCreatePointerLocked(st, m.Pointer)
	st.touchPointerLRULocked(ps, t.lruAccessSeq.Add(1))
	applySeqModeOnInsertLocked(ps, m.Sequential, seqView)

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
	var prioChanged bool
	if toL0 {
		farFuture := m.AtMS > m.NowMS+L0MaxHorizonMS
		added, _ := t.l0.Add(m.Pointer, entry, farFuture)
		if !added {
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
			if out != nil {
				out.err = queue.ErrDuplicateItem
			}
			return nil
		}
		allocConsumed = true
		ps.l0Count++
		ps.stateRev++
		t.l0ItemCount.Add(1)
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		_ = t.tracker.Upsert(m.GroupID, JobRef{
			ItemIDHash:  m.ItemIDHash,
			PointerHash: ptrHash,
			AtMS:        m.AtMS,
			EnqueueLSN:  lsn,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInL0,
		})
		t.trackerMu.Unlock()
		if prioMut != nil {
			prioChanged = t.scopeCtrl.ApplySetPriority(prioMut.ScopeLevel, prioMut.ScopeID, prioMut.Pointer, prioMut.Priority, prioMut.PriorityVersion, prioMut.Explicit)
		}
	} else {
		if !ps.hw.Insert(entry) {
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
			if out != nil {
				out.err = queue.ErrDuplicateItem
			}
			return nil
		}
		allocConsumed = true
		ps.stateRev++
		t.hotItemCount.Add(1)
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		_ = t.tracker.Upsert(m.GroupID, JobRef{
			ItemIDHash:  m.ItemIDHash,
			PointerHash: ptrHash,
			AtMS:        m.AtMS,
			EnqueueLSN:  lsn,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInHot,
		})
		t.trackerMu.Unlock()
		if prioMut != nil {
			prioChanged = t.scopeCtrl.ApplySetPriority(prioMut.ScopeLevel, prioMut.ScopeID, prioMut.Pointer, prioMut.Priority, prioMut.PriorityVersion, prioMut.Explicit)
		}
		t.updatePointerReadinessLocked(ps, &events)
		if t.applyTrackAsyncSpill && t.persistedCommitLSN.Load() > 0 && t.needsAsyncSpillLocked(ps, t.AdaptiveKHot()) {
			t.recordApplyAsyncSpillPtrLocked(m.Pointer)
		}
	}
	t.tombstones.reopen(&m.GroupID, ptrHash, m.SupersedeTombstoneLSN)
	if supersedeItemTomb {
		t.supersedeItemTombLocked(m.ItemIDHash, m.SupersedeTombstoneLSN)
	}
	if obsRawKeyHash != 0 {
		ps.observeRawKeyLocked(obsRawKeyHash, obsKeySample)
	}
	if m.Flags&queue.ItemFlagFinalize == 0 {
		t.runs.OnEnqueue(
			singletonLockKey{ScopeL4: m.Pointer.Scope.L4, KeyHash: m.SingletonKeyHash},
			m.HasSingletonKey, m.TrackSingleton,
			m.GroupID, m.ItemIDHash, m.Pointer.Scope, ptrHash,
		)
	}
	newDepth := ps.backlog()
	st.mu.Unlock()

	if prioChanged {
		t.notifyScopePriorityChanged(prioMut.ScopeLevel, prioMut.ScopeID, prioMut.Pointer)
	}
	t.bufferTelemetryLocked(m.Pointer.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
	t.emitEvents(events)
	return nil
}
