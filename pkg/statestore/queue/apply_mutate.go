package queue

import (
	"errors"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
)

func (t *Table) applyMutateItemByIDLocked(lsn uint64, m *Mutation, out *applyOutcome) error {
	if m.MutateDelete {
		t.trackerMu.Lock()
		curRef, _, curTracked := t.tracker.GetByItem(m.ItemIDHash)
		if !curTracked {
			t.trackerMu.Unlock()
			if out != nil {
				out.err = ErrNotFound
			}
			return nil
		}
		if m.MutateUnleasedOnly && curRef.StateFlags&jobFlagInProg != 0 {
			t.trackerMu.Unlock()
			if out != nil {
				out.err = ErrItemLeased
			}
			return nil
		}
		ptr, hasPtr := t.tracker.LookupPointer(curRef.PointerHash)
		if !hasPtr {
			t.trackerMu.Unlock()
			if out != nil {
				out.err = ErrNotFound
			}
			return nil
		}
		if curRef.StateFlags&jobFlagInCold != 0 {
			// Do NOT add a cold-only item tombstone here: removing from tracker
			// already deletes the item from tracker.coldLive so IsLiveColdItem
			// skips any stale cold copy deterministically without causing Hot
			// Leader vs Cold Follower tombstone divergence!
			delete(t.inTransitCold, m.ItemIDHash)
		}
		removedRef, _, found := t.tracker.RemoveItem(m.ItemIDHash)
		if found {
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
				out.err = ErrNotFound
			}
			return nil
		}
		if blkID, blkEpoch, ok := t.cancelSingleRef(ptr, removedRef); ok && t.cold != nil {
			t.enqueuePendingColdOpLocked(pendingColdOp{
				lsn:        lsn,
				kind:       coldOpDecLive,
				itemIDHash: removedRef.ItemIDHash,
				enqueueLSN: removedRef.EnqueueLSN,
				mutLSN:     removedRef.mutLSN(),
				blockID:    blkID,
				blockEpoch: blkEpoch,
				count:      1,
			})
		}
		return nil
	}

	// Non-delete metadata mutation: bounded re-dispatch loop handles concurrent
	// off-cmu Cold -> Hot refill transitions cleanly without returning false
	// ErrNotFound, while ExpectedMutLSN fencing guarantees Hot Leader and Cold
	// Follower accept/reject identically.
	t.seenRing.Prune(msToSec(m.NowMS))
	for retry := 0; retry < 4; retry++ {
		t.trackerMu.Lock()
		ref, _, tracked := t.tracker.GetByItem(m.ItemIDHash)
		var ptr PointerKey
		var hasPtr bool
		if tracked {
			ptr, hasPtr = t.tracker.LookupPointer(ref.PointerHash)
		}
		t.trackerMu.Unlock()
		if !tracked || !hasPtr {
			if out != nil {
				out.err = ErrNotFound
			}
			return nil
		}
		if m.MutateUnleasedOnly && ref.StateFlags&jobFlagInProg != 0 {
			if out != nil {
				out.err = ErrItemLeased
			}
			return nil
		}
		if m.ExpectedMutLSN != 0 && ref.mutLSN() != m.ExpectedMutLSN {
			if out != nil {
				out.err = errMutateStaleSnapshot
			}
			return nil
		}

		var events []ReadyEvent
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
			if m.MutateHasAtMS {
				e.AtMS = m.AtMS
			}
			if m.MutateResetAttempt {
				e.Attempt = 0
			}
			e.LastMutLSN = lsn

			if e.AtMS > m.NowMS+L0ImmediateHorizonMS {
				farFuture := e.AtMS > m.NowMS+L0MaxHorizonMS
				t.l0.Add(ptr, e, farFuture)
				ps.l0Count++
				t.hotItemCount.Add(-1)
				t.l0ItemCount.Add(1)
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = e.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInL0
					r.ColdBlockID = 0
					r.ColdBlockEpoch = 0
					r.ColdSlot = 0
					r.ColdBlkType = 0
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
			t.updatePointerReadinessLocked(ps, &events)
			st.mu.Unlock()
			t.emitEvents(events)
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
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = e.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInHot
				})
				t.trackerMu.Unlock()
				t.updatePointerReadinessLocked(ps, &events)
			}
			st.mu.Unlock()
			t.emitEvents(events)
			return nil

		case ref.StateFlags&jobFlagInProg != 0:
			if m.MutateUnleasedOnly {
				if out != nil {
					out.err = ErrItemLeased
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
			if entry.AtMS > m.NowMS+L0ImmediateHorizonMS {
				farFuture := entry.AtMS > m.NowMS+L0MaxHorizonMS
				t.l0.Add(cur.Pointer, entry, farFuture)
				ps.l0Count++
				t.l0ItemCount.Add(1)
				t.backlogSize.Add(1)
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = entry.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInL0
					r.ColdBlockID = 0
					r.ColdBlockEpoch = 0
					r.ColdSlot = 0
					r.ColdBlkType = 0
				})
				t.trackerMu.Unlock()
			} else {
				ps.hw.Insert(entry)
				t.hotItemCount.Add(1)
				t.backlogSize.Add(1)
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = entry.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInHot
					r.ColdBlockID = 0
					r.ColdBlockEpoch = 0
					r.ColdSlot = 0
					r.ColdBlkType = 0
				})
				t.trackerMu.Unlock()
			}
			newDepth := ps.backlog()
			t.updatePointerReadinessLocked(ps, &events)
			st.mu.Unlock()
			t.bufferTelemetryLocked(cur.Pointer.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
			t.emitEvents(events)
			return nil

		case ref.StateFlags&jobFlagInCold != 0:
			if !m.MutateHasSnapshot {
				if out != nil {
					out.err = ErrNotFound
				}
				return nil
			}
			// Pre-allocate arena chunk BEFORE mutating any state so ErrArenaFull
			// aborts cleanly without partial mutations.
			h, encLen, aErr := t.arena.AllocPackedItem(m.ItemID, m.ConstraintKeys, m.Payload)
			if aErr != nil {
				if errors.Is(aErr, errArenaOutOfMemory) {
					aErr = ErrArenaFull
				}
				if out != nil {
					out.err = aErr
				}
				return aErr
			}

			st := t.stripeOf(ptr)
			st.mu.Lock()
			t.trackerMu.Lock()
			curRef, curGID, stillTracked := t.tracker.GetByItem(m.ItemIDHash)
			if !stillTracked {
				t.trackerMu.Unlock()
				st.mu.Unlock()
				_ = t.arena.Free(h)
				if out != nil {
					out.err = ErrNotFound
				}
				return nil
			}
			if m.ExpectedMutLSN != 0 && curRef.mutLSN() != m.ExpectedMutLSN {
				t.trackerMu.Unlock()
				st.mu.Unlock()
				_ = t.arena.Free(h)
				if out != nil {
					out.err = errMutateStaleSnapshot
				}
				return nil
			}
			if curRef.StateFlags&jobFlagInCold == 0 {
				// Concurrent refillPointerFromCold transitioned Cold -> Hot
				// before we acquired st.mu: free pre-alloc handle and
				// re-dispatch to the item's new tier!
				t.trackerMu.Unlock()
				st.mu.Unlock()
				_ = t.arena.Free(h)
				continue
			}
			hasColdDec := curRef.StateFlags&jobFlagHasColdLoc != 0
			fromColdWheel := curRef.StateFlags&jobFlagInColdFIFO == 0
			coldDecBlock := curRef.ColdBlockID
			coldDecEpoch := curRef.ColdBlockEpoch
			coldDecEnqLSN := curRef.EnqueueLSN
			coldDecMutLSN := curRef.mutLSN()
			delete(t.inTransitCold, m.ItemIDHash)

			newAtMS := curRef.AtMS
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
				EnqueueLSN:          curRef.EnqueueLSN,
				LastMutLSN:          lsn,
				Flags:               m.Flags,
				Attempt:             newAttempt,
				ScavengeCount:       m.ScavengeCount,
				ProvisionalExpiries: m.ProvisionalExpiries,
				ArenaHandle:         h,
				EncodedLen:          encLen,
			}

			ps := t.getOrCreatePointerLocked(st, ptr)
			st.markColdDirtyLocked(ptr.PointerHash())
			oldDepth := ps.backlog()
			if ps.coldCount > 0 {
				ps.coldCount--
				if fromColdWheel && ps.coldWheelCount > 0 {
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

			if entry.AtMS > m.NowMS+L0ImmediateHorizonMS {
				farFuture := entry.AtMS > m.NowMS+L0MaxHorizonMS
				t.l0.Add(ptr, entry, farFuture)
				ps.l0Count++
				t.l0ItemCount.Add(1)
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = entry.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInL0
					r.ColdBlockID = 0
					r.ColdBlockEpoch = 0
					r.ColdSlot = 0
					r.ColdBlkType = 0
				})
			} else {
				ps.hw.Insert(entry)
				t.hotItemCount.Add(1)
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = entry.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInHot
					r.ColdBlockID = 0
					r.ColdBlockEpoch = 0
					r.ColdSlot = 0
					r.ColdBlkType = 0
				})
			}
			t.trackerMu.Unlock()
			newDepth := ps.backlog()
			t.updatePointerReadinessLocked(ps, &events)
			st.mu.Unlock()

			if hasColdDec && t.cold != nil {
				t.enqueuePendingColdOpLocked(pendingColdOp{
					lsn:        lsn,
					kind:       coldOpDecLive,
					itemIDHash: m.ItemIDHash,
					enqueueLSN: coldDecEnqLSN,
					mutLSN:     coldDecMutLSN,
					blockID:    coldDecBlock,
					blockEpoch: coldDecEpoch,
					count:      1,
				})
			}
			t.bufferTelemetryLocked(ptr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
			t.emitEvents(events)
			return nil

		default:
			if out != nil {
				out.err = ErrNotFound
			}
			return nil
		}
	}
	if out != nil {
		out.err = ErrNotFound
	}
	return nil
}
