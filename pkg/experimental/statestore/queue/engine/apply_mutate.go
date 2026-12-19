package engine

import (
	"errors"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// mutateDeleteLocateRounds bounds the tier lookups of one MutateItemByID
// delete.  under cmu a job only moves forward, from hot to a spill to cold to
// a refill, so a few rounds always find it.
const mutateDeleteLocateRounds = 8

// mutateDeleteBeforeColdLookupHook runs between the in-memory lookups and the
// cold index lookup of a MutateItemByID delete.  tests set it to move a job
// at that point.  it is nil in production.
var mutateDeleteBeforeColdLookupHook func()

// finishMutateDeleteNotLocated ends a MutateItemByID delete that found the job
// in no tier.  exhausted is true when every round saw the job move before it
// could be deleted.  the run tracker and the WAL decide the result, not this
// replica's spill timing.  a job that the run tracker counts, or that kept
// moving, is removed from the run tracker and every copy at or below lsn is
// marked dead, so every replica keeps the same jobs and the same tracker.
func (t *Table) finishMutateDeleteNotLocated(lsn uint64, m *Mutation, out *applyOutcome, exhausted bool) error {
	counted := t.runTrackerCountsItem(m.ItemIDHash)
	if !exhausted && !counted {
		if out != nil {
			out.err = queue.ErrNotFound
		}
		return nil
	}
	if err := t.tombstones.AddSupersededAt(m.ItemIDHash, lsn, lsn); err != nil {
		if out != nil {
			out.err = err
		}
		return err
	}
	t.trackerMu.Lock()
	toFinalize := t.runs.OnItemRemoved(m.ItemIDHash)
	if exhausted {
		if expSec, ok := seenExpirySec(m.NowMS, m.IdempotencyTTLMS); ok {
			t.seenRing.Add(m.ItemIDHash, expSec, msToSec(m.NowMS))
		} else {
			t.seenRing.Prune(msToSec(m.NowMS))
		}
	}
	t.trackerMu.Unlock()
	t.commitFinalizeSpecsLocked(lsn, m.NowMS, toFinalize)
	if !exhausted && out != nil {
		out.err = queue.ErrNotFound
	}
	return nil
}

func (t *Table) applyMutateItemByIDLocked(lsn uint64, m *Mutation, out *applyOutcome, coldCache *applyColdCache) error {
	if m.MutateDelete {
		// Finalize jobs F are immune to delete mutations, whether materialized
		// or staged in pendingFinalizes.
		if isFinalizeJob(m.Flags, m.Pointer, m.GroupID, m.ItemIDHash) || t.pendingFinalizes.HasItemKey(m.ItemIDHash) || coldCache.hasPendingFinalizeItemKey(m.ItemIDHash) {
			if out != nil {
				out.err = queue.ErrNotFound
			}
			return nil
		}
		absent := false
		for round := 0; round < mutateDeleteLocateRounds; round++ {
			t.trackerMu.Lock()
			curRef, curGID, curTracked := t.tracker.GetByItem(m.ItemIDHash)
			if curTracked {
				ptr, hasPtr := t.ptrReg.Lookup(curRef.PointerHash)
				if isFinalizeJob(0, ptr, curGID, m.ItemIDHash) {
					// finalize jobs F are immune to MutateItemByID(Delete).
					t.trackerMu.Unlock()
					if out != nil {
						out.err = queue.ErrNotFound
					}
					return nil
				}
				if m.MutateUnleasedOnly && curRef.StateFlags&jobFlagInProg != 0 {
					t.trackerMu.Unlock()
					if out != nil {
						out.err = queue.ErrItemLeased
					}
					return nil
				}
				if !hasPtr {
					t.trackerMu.Unlock()
					if out != nil {
						out.err = queue.ErrNotFound
					}
					return nil
				}
				if curRef.StateFlags&jobFlagInHot != 0 {
					// Lock QueueStripe (19) BEFORE QueueTracker (21) so removal
					// from HeadWindow and GroupJobTracker is atomic with
					// spillPointerUpToLocked (preventing TOCTOU cold resurrection).
					t.trackerMu.Unlock()
					var events []queue.ReadyEvent
					st := t.stripeOf(ptr)
					st.mu.Lock()
					t.trackerMu.Lock()
					ref2, _, tracked2 := t.tracker.GetByItem(m.ItemIDHash)
					if !tracked2 || ref2.StateFlags&jobFlagInHot == 0 || ref2.PointerHash != curRef.PointerHash {
						t.trackerMu.Unlock()
						st.mu.Unlock()
						continue
					}
					ps := st.ptrs[ptr]
					var oldDepth, newDepth int64
					if ps != nil {
						oldDepth = ps.backlog()
					}
					var deletedEntry hotEntry
					var hwDeleted bool
					var notifyExt bool
					if ps != nil {
						deletedEntry, hwDeleted = ps.hw.DeleteByID(m.ItemIDHash)
						if hwDeleted {
							wasAwaiting := ps.awaitingConfirmLocked()
							if t.deleteProvisionalForItemLocked(ps, m.ItemIDHash) {
								if t.recordUnhydratedAwaitingTransitionLocked(ps, wasAwaiting, &events) {
									notifyExt = true
								} else if wasAwaiting && !ps.coldMetaLoaded && !ps.awaitingConfirmLocked() {
									ps.readyEventSeq = t.readyGen.Add(1)
									notifyExt = true
								}
							}
						}
					}
					t.tracker.RemoveItem(m.ItemIDHash)
					toFinalize := t.runs.OnItemRemoved(m.ItemIDHash)
					if expSec, ok := seenExpirySec(m.NowMS, m.IdempotencyTTLMS); ok {
						t.seenRing.Add(m.ItemIDHash, expSec, msToSec(m.NowMS))
					} else {
						t.seenRing.Prune(msToSec(m.NowMS))
					}
					t.trackerMu.Unlock()
					if hwDeleted {
						_ = t.arena.Free(deletedEntry.ArenaHandle)
						t.hotItemCount.Add(-1)
						t.backlogSize.Add(-1)
					}
					if ps != nil {
						if t.cold != nil && ps.coldCount > 0 {
							st.markColdDirtyLocked(ptr.PointerHash())
						}
						newDepth = ps.backlog()
						t.updatePointerReadinessLocked(ps, &events)
						t.maybePrunePointerLocked(st, ps)
					}
					st.mu.Unlock()
					if ps != nil {
						t.bufferTelemetryLocked(ptr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
					}
					t.emitEvents(events)
					if notifyExt {
						t.notifyExternalReady()
					}
					t.commitFinalizeSpecsLocked(lsn, m.NowMS, toFinalize)
					return nil
				}
				if t.cold != nil && t.hasEverSpilled.Load() {
					if err := t.tombstones.AddSupersededAt(m.ItemIDHash, lsn, lsn); err != nil {
						t.trackerMu.Unlock()
						if out != nil {
							out.err = err
						}
						return err
					}
				}
				removedRef, _, found := t.tracker.RemoveItem(m.ItemIDHash)
				var toFinalize []FinalizeSpec
				if found {
					toFinalize = t.runs.OnItemRemoved(m.ItemIDHash)
					// Record post-delete idempotency atomically right after RemoveItem
					// while trackerMu is locked (seenRing.mu is a strict leaf lock) ONLY
					// when the item actually existed and was deleted.
					if expSec, ok := seenExpirySec(m.NowMS, m.IdempotencyTTLMS); ok {
						t.seenRing.Add(m.ItemIDHash, expSec, msToSec(m.NowMS))
					} else {
						t.seenRing.Prune(msToSec(m.NowMS))
					}
				}
				t.trackerMu.Unlock()
				if !found {
					if out != nil {
						out.err = queue.ErrNotFound
					}
					return nil
				}
				t.cancelSingleRef(ptr, removedRef)
				t.commitFinalizeSpecsLocked(lsn, m.NowMS, toFinalize)
				return nil
			}
			if it, inTransit := t.inTransitCold[m.ItemIDHash]; inTransit &&
				!t.tombstones.IsColdItemDead(it.Pointer.Scope.L4, it.Pointer.PointerHash(), it.Item.GroupID, m.ItemIDHash, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item)) {
				if isFinalizeJob(it.Item.Flags, it.Pointer, it.Item.GroupID, m.ItemIDHash) {
					t.trackerMu.Unlock()
					if out != nil {
						out.err = queue.ErrNotFound
					}
					return nil
				}
				if err := t.tombstones.AddSupersededAt(m.ItemIDHash, lsn, lsn); err != nil {
					t.trackerMu.Unlock()
					if out != nil {
						out.err = err
					}
					return err
				}
				if !it.FromSpill {
					t.deleteInTransitColdLocked(m.ItemIDHash)
				}
				toFinalize := t.runs.OnItemRemoved(m.ItemIDHash)
				if expSec, ok := seenExpirySec(m.NowMS, m.IdempotencyTTLMS); ok {
					t.seenRing.Add(m.ItemIDHash, expSec, msToSec(m.NowMS))
				} else {
					t.seenRing.Prune(msToSec(m.NowMS))
				}
				t.trackerMu.Unlock()

				st := t.stripeOf(it.Pointer)
				st.mu.Lock()
				if !it.FromSpill {
					var events []queue.ReadyEvent
					ps := st.ptrs[it.Pointer]
					if ps != nil {
						oldDepth := ps.backlog()
						if ps.inTransitCount > 0 {
							ps.inTransitCount--
							t.inTransitCount.Add(-1)
							t.backlogSize.Add(-1)
						}
						newDepth := ps.backlog()
						t.updatePointerReadinessLocked(ps, &events)
						t.maybePrunePointerLocked(st, ps)
						st.mu.Unlock()
						t.bufferTelemetryLocked(it.Pointer.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
						t.emitEvents(events)
					} else {
						st.mu.Unlock()
					}
				} else {
					st.markColdDirtyLocked(it.Pointer.PointerHash())
					st.mu.Unlock()
				}
				t.commitFinalizeSpecsLocked(lsn, m.NowMS, toFinalize)
				return nil
			}
			t.trackerMu.Unlock()

			if mutateDeleteBeforeColdLookupHook != nil {
				mutateDeleteBeforeColdLookupHook()
				// Re-check inTransitCold in case the test hook raced a refill
				// that detached the item from cold into inTransitCold.
				t.trackerMu.Lock()
				if it, inTransit := t.inTransitCold[m.ItemIDHash]; inTransit {
					t.trackerMu.Unlock()
					if isFinalizeJob(it.Item.Flags, it.Pointer, it.Item.GroupID, m.ItemIDHash) {
						if out != nil {
							out.err = queue.ErrNotFound
						}
						return nil
					}
					if err := t.tombstones.AddSupersededAt(m.ItemIDHash, lsn, lsn); err != nil {
						if out != nil {
							out.err = err
						}
						return err
					}
					t.trackerMu.Lock()
					t.deleteInTransitColdLocked(m.ItemIDHash)
					toFinalize := t.runs.OnItemRemoved(m.ItemIDHash)
					if expSec, ok := seenExpirySec(m.NowMS, m.IdempotencyTTLMS); ok {
						t.seenRing.Add(m.ItemIDHash, expSec, msToSec(m.NowMS))
					} else {
						t.seenRing.Prune(msToSec(m.NowMS))
					}
					t.trackerMu.Unlock()
					st := t.stripeOf(it.Pointer)
					st.mu.Lock()
					if !it.FromSpill {
						if ps := st.ptrs[it.Pointer]; ps != nil {
							var events []queue.ReadyEvent
							if ps.inTransitCount > 0 {
								ps.inTransitCount--
								ps.stateRev++
								t.inTransitCount.Add(-1)
								t.backlogSize.Add(-1)
							}
							t.updatePointerReadinessLocked(ps, &events)
							t.maybePrunePointerLocked(st, ps)
							st.mu.Unlock()
							t.emitEvents(events)
						} else {
							st.mu.Unlock()
						}
					} else {
						st.markColdDirtyLocked(it.Pointer.PointerHash())
						st.mu.Unlock()
					}
					t.commitFinalizeSpecsLocked(lsn, m.NowMS, toFinalize)
					return nil
				}
				t.trackerMu.Unlock()
			}
			ent, ptr, ok := coldCache.lookupLiveItem(t, m.ItemIDHash)
			if ok {
				if isFinalizeJob(0, ptr, ent.GroupID, m.ItemIDHash) {
					if out != nil {
						out.err = queue.ErrNotFound
					}
					return nil
				}
				if err := t.tombstones.AddSupersededAt(m.ItemIDHash, lsn, lsn); err != nil {
					if out != nil {
						out.err = err
					}
					return err
				}
				toFinalize := t.runs.OnItemRemoved(m.ItemIDHash)
				if expSec, ok := seenExpirySec(m.NowMS, m.IdempotencyTTLMS); ok {
					t.seenRing.Add(m.ItemIDHash, expSec, msToSec(m.NowMS))
				} else {
					t.seenRing.Prune(msToSec(m.NowMS))
				}
				st := t.stripeOf(ptr)
				st.mu.Lock()
				st.markColdDirtyLocked(ent.PointerHash)
				st.mu.Unlock()
				t.commitFinalizeSpecsLocked(lsn, m.NowMS, toFinalize)
				return nil
			}
			// a refill registers a job in inTransitCold before it retires the
			// cold index entry, so a job that left the index between the two
			// lookups above is in inTransitCold now.  look again.
			t.trackerMu.Lock()
			_, moved := t.inTransitCold[m.ItemIDHash]
			t.trackerMu.Unlock()
			if moved {
				continue
			}
			if coldCache != nil && t.coldSpillSeq.Load() != coldCache.spillSeq {
				return errApplyColdCacheStale
			}
			absent = true
			break
		}
		return t.finishMutateDeleteNotLocated(lsn, m, out, !absent)
	}

	// Non-delete metadata mutation: bounded re-dispatch loop handles concurrent
	// off-cmu Cold -> Hot refill transitions cleanly without returning false
	// ErrNotFound, while ExpectedMutLSN fencing guarantees Hot Leader and Cold
	// Follower accept/reject identically.
	t.seenRing.Prune(msToSec(m.NowMS))
	for retry := 0; retry < 4; retry++ {
		t.trackerMu.Lock()
		ref, _, tracked := t.tracker.GetByItem(m.ItemIDHash)
		var ptr queue.PointerKey
		var hasPtr bool
		var inTransitItem inTransitColdItem
		var hasInTransit bool
		if tracked {
			ptr, hasPtr = t.ptrReg.Lookup(ref.PointerHash)
		} else {
			inTransitItem, hasInTransit = t.inTransitCold[m.ItemIDHash]
		}
		t.trackerMu.Unlock()

		if !tracked {
			if pe, inPendingFin := t.pendingFinalizes.PeekByItemKey(m.ItemIDHash); inPendingFin {
				if m.ExpectedMutLSN != 0 && pe.EnqueueLSN != m.ExpectedMutLSN {
					if out != nil {
						out.err = errMutateStaleSnapshot
					}
					return nil
				}
				t.trackerMu.Lock()
				growErr := t.tracker.EnsureCapacity(1)
				t.trackerMu.Unlock()
				if growErr != nil {
					if out != nil {
						out.err = growErr
					}
					return growErr
				}
				idBuf := queue.FinalizeItemIDBuf(pe.GroupID)
				finPtr := queue.FinalizePointer(pe.Scope)
				var h ArenaHandle
				var encLen uint32
				var aErr error
				if t.applyForceArena {
					h, encLen, aErr = t.arena.AllocPackedFinalizeItemForce(idBuf[:])
				} else {
					h, encLen, aErr = t.arena.AllocPackedFinalizeItem(idBuf[:])
					if errors.Is(aErr, errArenaOutOfMemory) {
						if t.spillOneHotFinalizeLocked(finPtr, pe.GroupID) {
							h, encLen, aErr = t.arena.AllocPackedFinalizeItem(idBuf[:])
						}
						if errors.Is(aErr, errArenaOutOfMemory) {
							h, encLen, aErr = t.arena.AllocPackedFinalizeItemForce(idBuf[:])
						}
					}
				}
				if aErr != nil {
					if out != nil {
						out.err = aErr
					}
					return aErr
				}
				newAtMS := pe.AtMS
				if m.MutateHasAtMS {
					newAtMS = m.AtMS
				}
				entry := hotEntry{
					AtMS:        newAtMS,
					ItemIDHash:  m.ItemIDHash,
					GroupID:     pe.GroupID,
					EnqueueLSN:  pe.EnqueueLSN,
					LastMutLSN:  lsn,
					Flags:       queue.ItemFlagFinalize,
					ArenaHandle: h,
					EncodedLen:  encLen,
				}
				var events []queue.ReadyEvent
				runSeqEntered := t.beginRunOwnerSeqLocked()
				st := t.stripeOf(finPtr)
				st.mu.Lock()
				ps := t.getOrCreatePointerLocked(st, finPtr)
				oldDepth := ps.backlog()
				if entry.AtMS > m.NowMS+L0ImmediateHorizonMS {
					farFuture := entry.AtMS > m.NowMS+L0MaxHorizonMS
					t.l0.Add(finPtr, entry, farFuture)
					ps.l0Count++
					t.l0ItemCount.Add(1)
					t.l0FinCount.Add(1)
					t.backlogSize.Add(1)
					t.trackerMu.Lock()
					_ = t.tracker.Upsert(pe.GroupID, JobRef{
						ItemIDHash:  m.ItemIDHash,
						PointerHash: finPtr.PointerHash(),
						AtMS:        entry.AtMS,
						EnqueueLSN:  pe.EnqueueLSN,
						LastMutLSN:  lsn,
						StateFlags:  jobFlagInL0,
					})
					t.trackerMu.Unlock()
				} else {
					ps.hw.Insert(entry)
					t.hotItemCount.Add(1)
					t.hotFinCount.Add(1)
					t.backlogSize.Add(1)
					t.syncHotFinPointerLocked(ps)
					t.trackerMu.Lock()
					_ = t.tracker.Upsert(pe.GroupID, JobRef{
						ItemIDHash:  m.ItemIDHash,
						PointerHash: finPtr.PointerHash(),
						AtMS:        entry.AtMS,
						EnqueueLSN:  pe.EnqueueLSN,
						LastMutLSN:  lsn,
						StateFlags:  jobFlagInHot,
					})
					t.trackerMu.Unlock()
				}
				// Remove from pendingFinalizes AFTER tracker upsert so lock-free
				// readers never observe a zero-visibility window.
				_, _ = t.pendingFinalizes.PopByGroupID(pe.GroupID)
				t.runs.SetPendingFinalize(pe.GroupID, false)
				newDepth := ps.backlog()
				t.updatePointerReadinessLocked(ps, &events)
				st.mu.Unlock()
				t.endRunOwnerSeqLocked(runSeqEntered)
				t.bufferTelemetryLocked(finPtr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
				t.emitEvents(events)
				return nil
			}
			if !m.MutateHasSnapshot {
				if out != nil {
					out.err = queue.ErrNotFound
				}
				return nil
			}
			var curPtr queue.PointerKey
			var curGID [16]byte
			var curAtMS int64
			var curEnqLSN uint64
			var curMutLSN uint64
			var curFlags uint16
			var foundCold bool
			if hasInTransit {
				itMut := coldItemMutLSN(&inTransitItem.Item)
				if !t.tombstones.IsColdItemDead(inTransitItem.Pointer.Scope.L4, inTransitItem.Pointer.PointerHash(), inTransitItem.Item.GroupID, m.ItemIDHash, inTransitItem.Item.EnqueueLSN, itMut) {
					curPtr = inTransitItem.Pointer
					curGID = inTransitItem.Item.GroupID
					curAtMS = inTransitItem.Item.AtMS
					curEnqLSN = inTransitItem.Item.EnqueueLSN
					curMutLSN = itMut
					curFlags = inTransitItem.Item.Flags
					foundCold = true
				}
			}
			if !foundCold {
				ent, p, ok := coldCache.lookupLiveItem(t, m.ItemIDHash)
				if ok {
					curPtr = p
					curGID = ent.GroupID
					curAtMS = ent.AtMS
					curEnqLSN = ent.EnqueueLSN
					curMutLSN = ent.MutLSN
					foundCold = true
				}
			}
			if !foundCold {
				if coldCache != nil && t.coldSpillSeq.Load() != coldCache.spillSeq {
					return errApplyColdCacheStale
				}
				if out != nil {
					out.err = queue.ErrNotFound
				}
				return nil
			}
			if isFinalizeJob(curFlags, curPtr, curGID, m.ItemIDHash) {
				if out != nil {
					out.err = queue.ErrNotFound
				}
				return nil
			}
			if m.ExpectedMutLSN != 0 && curMutLSN != m.ExpectedMutLSN {
				if out != nil {
					out.err = errMutateStaleSnapshot
				}
				return nil
			}

			// Pre-allocate arena chunk BEFORE mutating any state so ErrArenaFull
			// aborts cleanly without partial mutations.
			h, encLen, aErr := t.applyAllocPackedItemLocked(m.ItemID, m.ConstraintKeys, m.Payload)
			if aErr != nil {
				if errors.Is(aErr, errArenaOutOfMemory) {
					aErr = queue.ErrArenaFull
				}
				if out != nil {
					out.err = aErr
				}
				return aErr
			}

			var events []queue.ReadyEvent
			st := t.stripeOf(curPtr)
			st.mu.Lock()
			t.trackerMu.Lock()
			if t.tracker.HasItem(m.ItemIDHash) {
				// Concurrent refillPointerFromCold transitioned Cold -> Hot
				// before we acquired st.mu: free pre-alloc handle and
				// re-dispatch to the item's new tier!
				t.trackerMu.Unlock()
				st.mu.Unlock()
				_ = t.arena.Free(h)
				continue
			}
			if t.tombstones.IsColdItemDead(curPtr.Scope.L4, curPtr.PointerHash(), curGID, m.ItemIDHash, curEnqLSN, curMutLSN) {
				t.trackerMu.Unlock()
				st.mu.Unlock()
				_ = t.arena.Free(h)
				if out != nil {
					out.err = queue.ErrNotFound
				}
				return nil
			}
			existingPS := st.ptrs[curPtr]
			var inheritEvictedSeq bool
			if coldCache != nil && t.coldIdx != nil && t.coldItemCount.Load() > 0 &&
				!queue.IsFinalizePointer(curPtr) && t.hasPossibleEvictedSequential() &&
				(existingPS == nil || (!existingPS.coldMetaLoaded && !existingPS.sequential && !existingPS.cancelClearedSeq)) {
				if t.coldSpillSeq.Load() != coldCache.spillSeq || t.ptrOwnerSeq.Load() != coldCache.ownerSeq {
					t.trackerMu.Unlock()
					st.mu.Unlock()
					_ = t.arena.Free(h)
					return errApplyColdCacheStale
				}
				pv, hasEntry := coldCache.evictedPtrs[curPtr.PointerHash()]
				if !hasEntry {
					t.trackerMu.Unlock()
					st.mu.Unlock()
					_ = t.arena.Free(h)
					return errApplyColdCacheStale
				}
				if pv.found && pv.meta.Sequential {
					inheritEvictedSeq = true
				}
			}
			if growErr := t.tracker.EnsureCapacity(1); growErr != nil {
				t.trackerMu.Unlock()
				st.mu.Unlock()
				_ = t.arena.Free(h)
				if out != nil {
					out.err = growErr
				}
				return growErr
			}
			if lsn > 1 {
				if supErr := t.tombstones.AddSupersededAt(m.ItemIDHash, lsn-1, lsn); supErr != nil {
					t.trackerMu.Unlock()
					st.mu.Unlock()
					_ = t.arena.Free(h)
					if out != nil {
						out.err = supErr
					}
					return supErr
				}
			}

			ps := t.getOrCreatePointerLocked(st, curPtr)
			if inheritEvictedSeq {
				if !ps.sequential {
					ps.resetProvisionalWindowLocked()
				}
				ps.sequential = true
				ps.cancelClearedSeq = false
			}
			oldDepth := ps.backlog()
			if curIT, ok := t.inTransitCold[m.ItemIDHash]; ok && !curIT.FromSpill && curIT.Pointer == curPtr {
				t.deleteInTransitColdLocked(m.ItemIDHash)
				if ps.inTransitCount > 0 {
					ps.inTransitCount--
					t.inTransitCount.Add(-1)
					t.backlogSize.Add(-1)
				}
			}
			// Mark cold dirty without decrementing ps.coldCount
			// (single-accounting-point invariant).
			st.markColdDirtyLocked(curPtr.PointerHash())

			newAtMS := curAtMS
			if m.MutateHasAtMS {
				newAtMS = m.AtMS
			}
			newAttempt := m.Attempt
			if m.MutateResetAttempt {
				newAttempt = 0
			}
			entry := hotEntry{
				AtMS:                newAtMS,
				ItemIDHash:          m.ItemIDHash,
				GroupID:             curGID,
				EnqueueLSN:          curEnqLSN,
				LastMutLSN:          lsn,
				Flags:               m.Flags,
				Attempt:             newAttempt,
				ScavengeCount:       m.ScavengeCount,
				ProvisionalExpiries: m.ProvisionalExpiries,
				ArenaHandle:         h,
				EncodedLen:          encLen,
			}

			if entry.AtMS > m.NowMS+L0ImmediateHorizonMS {
				farFuture := entry.AtMS > m.NowMS+L0MaxHorizonMS
				t.l0.Add(curPtr, entry, farFuture)
				ps.l0Count++
				t.l0ItemCount.Add(1)
				t.backlogSize.Add(1)
				_ = t.tracker.Upsert(curGID, JobRef{
					ItemIDHash:  m.ItemIDHash,
					PointerHash: curPtr.PointerHash(),
					AtMS:        entry.AtMS,
					EnqueueLSN:  curEnqLSN,
					LastMutLSN:  lsn,
					StateFlags:  jobFlagInL0,
				})
			} else {
				ps.hw.Insert(entry)
				t.hotItemCount.Add(1)
				t.backlogSize.Add(1)
				_ = t.tracker.Upsert(curGID, JobRef{
					ItemIDHash:  m.ItemIDHash,
					PointerHash: curPtr.PointerHash(),
					AtMS:        entry.AtMS,
					EnqueueLSN:  curEnqLSN,
					LastMutLSN:  lsn,
					StateFlags:  jobFlagInHot,
				})
			}
			t.trackerMu.Unlock()
			st.touchPointerLRULocked(ps, t.lruAccessSeq.Add(1))
			newDepth := ps.backlog()
			t.updatePointerReadinessLocked(ps, &events)
			st.mu.Unlock()

			t.bufferTelemetryLocked(curPtr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
			t.emitEvents(events)
			return nil
		}

		if !hasPtr {
			if out != nil {
				out.err = queue.ErrNotFound
			}
			return nil
		}
		if m.MutateUnleasedOnly && ref.StateFlags&jobFlagInProg != 0 {
			if out != nil {
				out.err = queue.ErrItemLeased
			}
			return nil
		}
		if m.ExpectedMutLSN != 0 && ref.mutLSN() != m.ExpectedMutLSN {
			if out != nil {
				out.err = errMutateStaleSnapshot
			}
			return nil
		}

		var events []queue.ReadyEvent
		switch {
		case ref.StateFlags&jobFlagInHot != 0:
			st := t.stripeOf(ptr)
			st.mu.Lock()
			ps := st.ptrs[ptr]
			if ps == nil {
				st.mu.Unlock()
				continue
			}
			e, ok := ps.hw.GetByID(m.ItemIDHash)
			if !ok {
				st.mu.Unlock()
				continue
			}
			if m.ExpectedMutLSN != 0 && e.mutLSN() != m.ExpectedMutLSN {
				st.mu.Unlock()
				if out != nil {
					out.err = errMutateStaleSnapshot
				}
				return nil
			}
			_, _ = ps.hw.DeleteByID(m.ItemIDHash)
			wasAwaiting := ps.awaitingConfirmLocked()
			var notifyExt bool
			if t.deleteProvisionalForItemLocked(ps, m.ItemIDHash) {
				if t.recordUnhydratedAwaitingTransitionLocked(ps, wasAwaiting, &events) {
					notifyExt = true
				} else if wasAwaiting && !ps.coldMetaLoaded && !ps.awaitingConfirmLocked() {
					ps.readyEventSeq = t.readyGen.Add(1)
					notifyExt = true
				}
			}
			isFin := e.Flags&queue.ItemFlagFinalize != 0
			if m.MutateHasAtMS {
				e.AtMS = m.AtMS
			}
			if m.MutateResetAttempt {
				e.Attempt = 0
			}
			e.LastMutLSN = lsn
			if t.cold != nil && !isFin && lsn > 1 {
				_ = t.tombstones.AddSupersededAt(m.ItemIDHash, lsn-1, lsn)
			}

			if e.AtMS > m.NowMS+L0ImmediateHorizonMS {
				farFuture := e.AtMS > m.NowMS+L0MaxHorizonMS
				t.l0.Add(ptr, e, farFuture)
				ps.l0Count++
				t.hotItemCount.Add(-1)
				t.l0ItemCount.Add(1)
				if isFin {
					t.hotFinCount.Add(-1)
					t.l0FinCount.Add(1)
				}
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = e.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInL0
				})
				t.trackerMu.Unlock()
			} else {
				ps.hw.Insert(e)
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = e.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInHot
				})
				t.trackerMu.Unlock()
			}
			if isFin {
				t.syncHotFinPointerLocked(ps)
			}
			st.touchPointerLRULocked(ps, t.lruAccessSeq.Add(1))
			t.updatePointerReadinessLocked(ps, &events)
			st.mu.Unlock()
			t.emitEvents(events)
			if notifyExt {
				t.notifyExternalReady()
			}
			return nil

		case ref.StateFlags&jobFlagInL0 != 0:
			st := t.stripeOf(ptr)
			st.mu.Lock()
			l0Ent, ok := t.l0.Get(m.ItemIDHash)
			if !ok {
				st.mu.Unlock()
				continue
			}
			e := l0Ent.Entry
			isFin := e.Flags&queue.ItemFlagFinalize != 0
			if m.ExpectedMutLSN != 0 && e.mutLSN() != m.ExpectedMutLSN {
				st.mu.Unlock()
				if out != nil {
					out.err = errMutateStaleSnapshot
				}
				return nil
			}
			if _, removed := t.l0.Remove(m.ItemIDHash); !removed {
				st.mu.Unlock()
				continue
			}
			if m.MutateHasAtMS {
				e.AtMS = m.AtMS
			}
			if m.MutateResetAttempt {
				e.Attempt = 0
			}
			e.LastMutLSN = lsn
			if t.cold != nil && !isFin && lsn > 1 {
				_ = t.tombstones.AddSupersededAt(m.ItemIDHash, lsn-1, lsn)
			}
			ps := t.getOrCreatePointerLocked(st, ptr)
			if e.AtMS > m.NowMS+L0ImmediateHorizonMS {
				farFuture := e.AtMS > m.NowMS+L0MaxHorizonMS
				t.l0.Add(ptr, e, farFuture)
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = e.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInL0
				})
				t.trackerMu.Unlock()
			} else {
				ps.hw.Insert(e)
				if ps.l0Count > 0 {
					ps.l0Count--
				}
				t.l0ItemCount.Add(-1)
				t.hotItemCount.Add(1)
				if isFin {
					t.l0FinCount.Add(-1)
					t.hotFinCount.Add(1)
					t.syncHotFinPointerLocked(ps)
				}
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = e.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInHot
				})
				t.trackerMu.Unlock()
				t.updatePointerReadinessLocked(ps, &events)
			}
			st.touchPointerLRULocked(ps, t.lruAccessSeq.Add(1))
			st.mu.Unlock()
			t.emitEvents(events)
			return nil

		case ref.StateFlags&jobFlagInProg != 0:
			if m.MutateUnleasedOnly {
				if out != nil {
					out.err = queue.ErrItemLeased
				}
				return nil
			}
			cur, ok := t.inProg.Get(m.ItemIDHash)
			if !ok {
				continue
			}
			curMutLSN := cur.LastMutLSN
			if curMutLSN < cur.EnqueueLSN {
				curMutLSN = cur.EnqueueLSN
			}
			if m.ExpectedMutLSN != 0 && curMutLSN != m.ExpectedMutLSN {
				if out != nil {
					out.err = errMutateStaleSnapshot
				}
				return nil
			}
			if !m.MutateHasAtMS {
				if !t.inProg.Mutate(m.ItemIDHash, func(e *InProgEntry) {
					if m.MutateResetAttempt {
						e.Attempt = 0
					}
					e.LastMutLSN = lsn
				}) {
					continue
				}
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.LastMutLSN = lsn
				})
				t.trackerMu.Unlock()
				return nil
			}

			// Reschedule InProg item out of lease back into HeadWindow / L0 at m.AtMS.
			st := t.stripeOf(cur.Pointer)
			st.mu.Lock()
			removed, found, _ := t.inProg.Remove(m.ItemIDHash, 0, false)
			if !found {
				st.mu.Unlock()
				continue
			}
			t.releaseInProgCountsLocked(removed)
			ps := t.getOrCreatePointerLocked(st, cur.Pointer)
			ps.releaseInProgLocked(removed)
			oldDepth := ps.backlog()
			attempt := removed.Attempt
			if m.MutateResetAttempt {
				attempt = 0
			}
			entry := hotEntry{
				AtMS:                m.AtMS,
				ItemIDHash:          removed.ItemIDHash,
				GroupID:             removed.GroupID,
				EnqueueLSN:          removed.EnqueueLSN,
				LastMutLSN:          lsn,
				Flags:               removed.Flags,
				Attempt:             attempt,
				ScavengeCount:       removed.ScavengeCount,
				ProvisionalExpiries: removed.ProvisionalExpiries,
				ArenaHandle:         removed.ArenaHandle,
				EncodedLen:          removed.EncodedLen,
			}
			isFin := removed.Flags&queue.ItemFlagFinalize != 0
			if entry.AtMS > m.NowMS+L0ImmediateHorizonMS {
				farFuture := entry.AtMS > m.NowMS+L0MaxHorizonMS
				t.l0.Add(cur.Pointer, entry, farFuture)
				ps.l0Count++
				t.l0ItemCount.Add(1)
				if isFin {
					t.l0FinCount.Add(1)
				}
				t.backlogSize.Add(1)
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = entry.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInL0
				})
				t.trackerMu.Unlock()
			} else {
				ps.hw.Insert(entry)
				t.hotItemCount.Add(1)
				if isFin {
					t.hotFinCount.Add(1)
					t.syncHotFinPointerLocked(ps)
				}
				t.backlogSize.Add(1)
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = entry.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInHot
				})
				t.trackerMu.Unlock()
			}
			st.touchPointerLRULocked(ps, t.lruAccessSeq.Add(1))
			newDepth := ps.backlog()
			t.updatePointerReadinessLocked(ps, &events)
			st.mu.Unlock()
			t.bufferTelemetryLocked(cur.Pointer.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
			t.emitEvents(events)
			return nil

		default:
			if out != nil {
				out.err = queue.ErrNotFound
			}
			return nil
		}
	}
	if out != nil {
		out.err = queue.ErrNotFound
	}
	return nil
}
