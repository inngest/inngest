package engine

import (
	"errors"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func claimCutoffMS(nowMS, lookaheadMS int64) int64 {
	if lookaheadMS > 0 && nowMS > math.MaxInt64-lookaheadMS {
		return math.MaxInt64
	}
	if lookaheadMS < 0 && nowMS < math.MinInt64-lookaheadMS {
		return math.MinInt64
	}
	return nowMS + lookaheadMS
}

func (t *Table) applyClaimLocked(lsn uint64, m *Mutation, out *applyOutcome, preAllocHandle ArenaHandle, preAllocLen uint32, coldCache *applyColdCache) error {
	freePreAlloc := func() {
		if preAllocHandle != InvalidArenaHandle {
			_ = t.arena.Free(preAllocHandle)
			preAllocHandle = InvalidArenaHandle
		}
	}
	var events []queue.ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	if ref, ok := st.pendingClaims[m.ItemIDHash]; ok && ref.lsn.Load() <= lsn {
		delete(st.pendingClaims, m.ItemIDHash)
	}
	if ref, ok := st.pendingSeqClaim[m.Pointer]; ok && ref.lsn.Load() <= lsn {
		delete(st.pendingSeqClaim, m.Pointer)
	}
	cutoffMS := claimCutoffMS(m.NowMS, m.LookaheadMS)

	ps := st.ptrs[m.Pointer]
	var evictedMeta ColdPointerMeta
	hasEvictedMeta := false
	isFinalizeClaim := queue.IsFinalizePointer(m.Pointer) || m.Flags&queue.ItemFlagFinalize != 0
	isSequential := m.Sequential && !isFinalizeClaim
	if ps == nil && !isFinalizeClaim {
		// Follower/WAL replay path: the leader may have promoted an item from
		// an evicted Cold Wheel pointer and claimed it while this follower still
		// has only 'p' and the wheel record. Validate against pre-resolved
		// coldCache BEFORE creating a delta pointerState so rejected/failed
		// claims never leave a stray unhydrated delta in st.ptrs.
		if t.scopeCtrl.IsPointerPaused(m.Pointer) {
			st.mu.Unlock()
			freePreAlloc()
			return nil
		}
		if coldCache != nil && (t.coldSpillSeq.Load() != coldCache.spillSeq || t.ptrOwnerSeq.Load() != coldCache.ownerSeq) {
			st.mu.Unlock()
			freePreAlloc()
			return errApplyColdCacheStale
		}
		ent, ptr, ok := coldCache.lookupLiveItem(t, m.ItemIDHash)
		if !ok || ptr != m.Pointer ||
			(m.ExpectedMutLSN != 0 && ent.MutLSN != m.ExpectedMutLSN) ||
			ent.AtMS > cutoffMS {
			st.mu.Unlock()
			freePreAlloc()
			return nil
		}
		if meta, hasMeta := coldCache.lookupEvictedPtr(m.Pointer.PointerHash()); hasMeta {
			if meta.Parked {
				st.mu.Unlock()
				freePreAlloc()
				return nil
			}
			evictedMeta = meta
			hasEvictedMeta = true
			if meta.Sequential {
				isSequential = true
			}
		}
	} else if ps != nil {
		// Re-check parking and scope pause before any coldCache staleness check
		// so paused/parked claims return immediately without retrying.
		if ps.parked || t.scopeCtrl.IsPointerPaused(m.Pointer) {
			st.mu.Unlock()
			freePreAlloc()
			return nil
		}
		if !isFinalizeClaim {
			isSequential = ps.sequential || m.Sequential
			if !ps.coldMetaLoaded && !isSequential && !ps.cancelClearedSeq && t.hasPossibleEvictedSequential() {
				if coldCache != nil {
					if t.coldSpillSeq.Load() != coldCache.spillSeq || t.ptrOwnerSeq.Load() != coldCache.ownerSeq {
						st.mu.Unlock()
						freePreAlloc()
						return errApplyColdCacheStale
					}
					pv, hasEntry := coldCache.evictedPtrs[m.Pointer.PointerHash()]
					if !hasEntry && t.coldIdx != nil && t.coldItemCount.Load() > 0 {
						st.mu.Unlock()
						freePreAlloc()
						return errApplyColdCacheStale
					}
					if hasEntry && pv.found {
						evictedMeta = pv.meta
						hasEvictedMeta = true
						if pv.meta.Sequential {
							isSequential = true
						}
					}
				}
			}
		}
		// Re-check evicted parking and sequential exclusivity at commit/apply
		// time (guards against racing ParkBucket or competing ClaimBatch).
		if hasEvictedMeta && evictedMeta.Parked {
			st.mu.Unlock()
			freePreAlloc()
			return nil
		}
		if isSequential && ps.inProgCount > 0 {
			st.mu.Unlock()
			freePreAlloc()
			return nil
		}
	}

	// Validate item strictly inside ps.hw of m.Pointer (or matching pointer/
	// revision/schedule/sequential-head in L0/Cold/pendingFinalizes strictly for
	// deterministic follower/WAL replay where volatile L0 promotion, cold
	// refill, or finalize materialization did not run).
	var entry hotEntry
	var fromL0, fromCold, fromInTransit, fromPendingFin bool
	var hwCand hotEntry
	var inHW bool
	if ps != nil {
		hwCand, inHW = ps.hw.GetByID(m.ItemIDHash)
	}
	if inHW {
		cand := hwCand
		if m.ExpectedMutLSN != 0 && cand.mutLSN() != m.ExpectedMutLSN {
			st.mu.Unlock()
			freePreAlloc()
			return nil
		}
		if cand.AtMS > cutoffMS {
			st.mu.Unlock()
			freePreAlloc()
			return nil
		}
		if isSequential {
			minEntry, hasMin := ps.hw.PeekMin()
			if !hasMin || minEntry.ItemIDHash != m.ItemIDHash {
				st.mu.Unlock()
				freePreAlloc()
				return nil
			}
			if ps.l0Count > 0 && t.l0.HasEarlierForPointer(m.Pointer, cand.AtMS, cand.ItemIDHash) {
				st.mu.Unlock()
				freePreAlloc()
				return nil
			}
		}
		deleted, delOK := ps.hw.DeleteByID(m.ItemIDHash)
		if !delOK {
			st.mu.Unlock()
			freePreAlloc()
			return nil
		}
		t.syncHotFinPointerLocked(ps)
		entry = deleted
		freePreAlloc()
	} else {
		var l0Ent l0Entry
		var gotL0 bool
		if ps != nil && ps.l0Count > 0 {
			hwMin, hasHWMin := ps.hw.PeekMin()
			l0Ent, gotL0 = t.l0.RemoveIf(m.ItemIDHash, isSequential, func(ent l0Entry) bool {
				if ent.Pointer != m.Pointer {
					return false
				}
				if m.ExpectedMutLSN != 0 && ent.Entry.mutLSN() != m.ExpectedMutLSN {
					return false
				}
				if ent.Entry.AtMS > cutoffMS {
					return false
				}
				if isSequential && hasHWMin && hotEntryLess(hwMin, ent.Entry) {
					return false
				}
				return true
			})
		}
		if gotL0 {
			entry = l0Ent.Entry
			fromL0 = true
			freePreAlloc()
		} else if isFinalizeClaim {
			// Follower OpClaim(F) replay while F is still staged in
			// t.pendingFinalizes: release st.mu (owning cmu) so we can safely
			// spill an unleased hot F from any stripe if the finalize pool is
			// at cap, falling back to AllocPackedFinalizeItemForce when every
			// finalize pool slot is already leased inProg.
			gid := m.GroupID
			if gid == ([16]byte{}) && len(m.ItemID) > 0 {
				if parsed, ok := queue.FinalizeGroupIDFromItemID(m.ItemID); ok {
					gid = parsed
				}
			}
			pe, hasPending := t.pendingFinalizes.PeekByGroupID(gid)
			if !hasPending ||
				queue.FinalizeItemKey(pe.GroupID) != m.ItemIDHash ||
				queue.FinalizePointer(pe.Scope) != m.Pointer ||
				(m.ExpectedMutLSN != 0 && pe.EnqueueLSN != m.ExpectedMutLSN) ||
				pe.AtMS > cutoffMS {
				st.mu.Unlock()
				freePreAlloc()
				return nil
			}
			st.mu.Unlock()
			freePreAlloc()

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
			var h ArenaHandle
			var encLen uint32
			var err error
			if t.applyForceArena {
				h, encLen, err = t.arena.AllocPackedFinalizeItemForce(idBuf[:])
			} else {
				h, encLen, err = t.arena.AllocPackedFinalizeItem(idBuf[:])
				if errors.Is(err, errArenaOutOfMemory) {
					if t.spillOneHotFinalizeLocked(m.Pointer, pe.GroupID) {
						h, encLen, err = t.arena.AllocPackedFinalizeItem(idBuf[:])
					}
					if errors.Is(err, errArenaOutOfMemory) {
						h, encLen, err = t.arena.AllocPackedFinalizeItemForce(idBuf[:])
					}
				}
			}
			if err != nil {
				if out != nil {
					out.err = err
				}
				return err
			}

			st.mu.Lock()
			ps = t.getOrCreatePointerLocked(st, m.Pointer)
			entry = hotEntry{
				AtMS:                pe.AtMS,
				ItemIDHash:          m.ItemIDHash,
				GroupID:             pe.GroupID,
				EnqueueLSN:          pe.EnqueueLSN,
				LastMutLSN:          lsn,
				Flags:               queue.ItemFlagFinalize,
				Attempt:             m.Attempt,
				ScavengeCount:       m.ScavengeCount,
				ProvisionalExpiries: m.ProvisionalExpiries,
				ArenaHandle:         h,
				EncodedLen:          encLen,
			}
			fromPendingFin = true
		} else {
			// Check if live in inTransitCold or ColdIndex on m.Pointer (e.g.,
			// follower independently spilled or replay after checkpoint where
			// item was in ColdQueueStore).
			t.trackerMu.Lock()
			alreadyTracked := t.tracker.HasItem(m.ItemIDHash)
			var it inTransitColdItem
			var inTransit bool
			if !alreadyTracked {
				it, inTransit = t.inTransitCold[m.ItemIDHash]
			}
			t.trackerMu.Unlock()
			if alreadyTracked {
				st.mu.Unlock()
				freePreAlloc()
				return nil
			}
			var coldView applyColdItemView
			if inTransit {
				itMutLSN := coldItemMutLSN(&it.Item)
				if it.Pointer != m.Pointer ||
					t.tombstones.IsColdItemDead(m.Pointer.Scope.L4, m.Pointer.PointerHash(), it.Item.GroupID, m.ItemIDHash, it.Item.EnqueueLSN, itMutLSN) ||
					(m.ExpectedMutLSN != 0 && itMutLSN != m.ExpectedMutLSN) ||
					it.Item.AtMS > cutoffMS {
					st.mu.Unlock()
					freePreAlloc()
					return nil
				}
			} else {
				var ok bool
				coldView, ok = coldCache.lookupLiveItemView(t, m.ItemIDHash)
				if !ok {
					if coldCache != nil && t.coldSpillSeq.Load() != coldCache.spillSeq {
						st.mu.Unlock()
						freePreAlloc()
						return errApplyColdCacheStale
					}
					st.mu.Unlock()
					freePreAlloc()
					return nil
				}
				if coldView.ptr != m.Pointer ||
					(m.ExpectedMutLSN != 0 && coldView.entry.MutLSN != m.ExpectedMutLSN) ||
					coldView.entry.AtMS > cutoffMS {
					st.mu.Unlock()
					freePreAlloc()
					return nil
				}
			}
			if ps != nil && ps.sequential {
				if minEntry, hasMin := ps.hw.PeekMin(); hasMin && hotEntryCompareKey(minEntry, m.AtMS, m.ItemIDHash) < 0 {
					st.mu.Unlock()
					freePreAlloc()
					return nil
				}
				if ps.l0Count > 0 && t.l0.HasEarlierForPointer(m.Pointer, m.AtMS, m.ItemIDHash) {
					st.mu.Unlock()
					freePreAlloc()
					return nil
				}
			}
			t.trackerMu.Lock()
			growErr := t.tracker.EnsureCapacity(1)
			t.trackerMu.Unlock()
			if growErr != nil {
				st.mu.Unlock()
				freePreAlloc()
				if out != nil {
					out.err = growErr
				}
				return growErr
			}
			h := preAllocHandle
			encLen := preAllocLen
			preAllocHandle = InvalidArenaHandle
			if h == InvalidArenaHandle {
				var allocItemID, allocCK, allocPayload []byte
				if inTransit {
					allocItemID = it.Item.ItemID
					allocCK = it.Item.ConstraintKeys
					allocPayload = it.Item.Payload
				} else {
					if !coldView.hasPayload {
						st.mu.Unlock()
						if coldCache != nil && (!coldCache.underColdGate || t.coldSpillSeq.Load() != coldCache.spillSeq) {
							return errApplyColdCacheStale
						}
						if out != nil {
							out.err = errColdClaimPayloadMissing
						}
						return errColdClaimPayloadMissing
					}
					allocItemID = coldView.itemID
					allocCK = coldView.constraintKeys
					allocPayload = coldView.payload
				}
				var err error
				h, encLen, err = t.applyAllocPackedItemLocked(allocItemID, allocCK, allocPayload)
				if err != nil {
					st.mu.Unlock()
					if errors.Is(err, errArenaOutOfMemory) {
						err = queue.ErrArenaFull
					}
					if out != nil {
						out.err = err
					}
					return err
				}
			}
			if lsn > 1 {
				if err := t.tombstones.EnsureSupersededCapacity(1); err != nil {
					st.mu.Unlock()
					_ = t.arena.Free(h)
					if out != nil {
						out.err = err
					}
					return err
				}
			}
			if ps == nil {
				ps = t.getOrCreatePointerLocked(st, m.Pointer)
				if isSequential {
					ps.sequential = true
				}
				if hasEvictedMeta && evictedMeta.LastUnparkedAtMS > ps.lastUnparkedAtMS {
					ps.lastUnparkedAtMS = evictedMeta.LastUnparkedAtMS
				}
			}
			entry = hotEntry{
				AtMS:                m.AtMS,
				ItemIDHash:          m.ItemIDHash,
				GroupID:             m.GroupID,
				EnqueueLSN:          m.EnqueueLSN,
				LastMutLSN:          lsn,
				Flags:               m.Flags,
				Attempt:             m.Attempt,
				ScavengeCount:       m.ScavengeCount,
				ProvisionalExpiries: m.ProvisionalExpiries,
				ArenaHandle:         h,
				EncodedLen:          encLen,
			}
			fromCold = true
			fromInTransit = inTransit && !it.FromSpill
		}
	}

	t.seenRing.Prune(msToSec(m.NowMS))
	oldDepth := ps.backlog()
	switch {
	case fromL0:
		if ps.l0Count > 0 {
			ps.l0Count--
		}
		t.l0ItemCount.Add(-1)
		if entry.Flags&queue.ItemFlagFinalize != 0 {
			t.l0FinCount.Add(-1)
		}
		t.backlogSize.Add(-1)
	case fromPendingFin:
		// Pending finalize entries are not counted in hotItemCount or backlogSize.
	case fromCold:
		if fromInTransit {
			if ps.inTransitCount > 0 {
				ps.inTransitCount--
				t.inTransitCount.Add(-1)
				t.backlogSize.Add(-1)
			}
		} else {
			// Single-accounting-point invariant: do not decrement ps.coldCount,
			// ps.coldWheelCount, t.coldItemCount, or t.backlogSize for items
			// still physically in coldqueue (or FromSpill).
			st.markColdDirtyLocked(m.Pointer.PointerHash())
		}
	default:
		oldDepth++ // restore pre-delete backlog for sketch delta
		t.hotItemCount.Add(-1)
		if entry.Flags&queue.ItemFlagFinalize != 0 {
			t.hotFinCount.Add(-1)
		}
		t.backlogSize.Add(-1)
	}
	if !isFinalizeClaim && isSequential {
		if !ps.sequential {
			ps.resetProvisionalWindowLocked()
		}
		ps.sequential = true
		ps.cancelClearedSeq = false
	}
	st.touchPointerLRULocked(ps, t.lruAccessSeq.Add(1))
	ps.inProgCount++
	ps.stateRev++
	if m.Provisional {
		ps.addProvisionalLocked(m.LeaseExpiresAt)
	}
	t.inProgCount.Add(1)
	if entry.Flags&queue.ItemFlagFinalize != 0 {
		t.inProgFinCount.Add(1)
	}

	// Keep nextLeaseToken >= observed replicated LeaseToken for post-recovery
	// monotonicity within this shard's 43-bit replicated sequence space
	// (strictly ignoring volatile provisional tokens with bit 43 set).
	if (m.LeaseToken&queue.LeaseTokenShardMask) == t.leaseTokenPrefix && !queue.IsVolatileLeaseToken(m.LeaseToken) {
		for {
			cur := t.nextLeaseToken.Load()
			if m.LeaseToken <= cur || t.nextLeaseToken.CompareAndSwap(cur, m.LeaseToken) {
				break
			}
		}
	}

	ipEntry := &InProgEntry{
		Pointer:             m.Pointer,
		ItemIDHash:          entry.ItemIDHash,
		GroupID:             entry.GroupID,
		AtMS:                entry.AtMS,
		EnqueueLSN:          entry.EnqueueLSN,
		LastMutLSN:          lsn,
		Flags:               entry.Flags,
		Attempt:             entry.Attempt,
		ScavengeCount:       entry.ScavengeCount,
		ProvisionalExpiries: entry.ProvisionalExpiries,
		ArenaHandle:         entry.ArenaHandle,
		EncodedLen:          entry.EncodedLen,
		LeaseToken:          m.LeaseToken,
		ClaimedAtMS:         m.NowMS,
		LeaseExpiresAtMS:    m.LeaseExpiresAt,
		OwnerID:             m.OwnerID,
		Provisional:         m.Provisional,
	}
	ipEntry.ClientIDLen = setFixedClientID(&ipEntry.ClientID, m.ClientID)
	if fromCold {
		sim.BuggifyYield("queue.claim.before_cold_in_progress")
	}
	t.inProg.Put(ipEntry)
	var claimClientKey clientKey
	if ipEntry.ClientIDLen > 0 {
		claimClientKey = ipEntry.clientKey()
	}

	t.trackerMu.Lock()
	if fromCold || fromPendingFin {
		if fromInTransit {
			t.deleteInTransitColdLocked(entry.ItemIDHash)
		}
		_ = t.tracker.Upsert(entry.GroupID, JobRef{
			ItemIDHash:  entry.ItemIDHash,
			PointerHash: m.Pointer.PointerHash(),
			AtMS:        entry.AtMS,
			EnqueueLSN:  entry.EnqueueLSN,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInProg,
		})
		// mark the cold copy dead only after inProg and the tracker contain the
		// item.  a reader that finds the cold copy dead checks the tracker again,
		// and reports a live item as missing if the tracker does not have it.
		if fromCold && lsn > 1 {
			_ = t.tombstones.AddSupersededAt(entry.ItemIDHash, lsn-1, lsn)
		}
	} else {
		t.tracker.UpdateItem(entry.ItemIDHash, func(ref *JobRef) {
			ref.StateFlags = jobFlagInProg
			ref.LastMutLSN = lsn
		})
	}
	t.trackerMu.Unlock()
	if fromPendingFin {
		if _, popped := t.pendingFinalizes.PopByGroupID(entry.GroupID); popped {
			t.runs.SetPendingFinalize(entry.GroupID, false)
		}
	}

	// a claim that is not provisional confirms the lease at once, and no
	// ConfirmLease follows.  the run is tracked here, so a worker that takes a
	// concurrency slot for this Start job always gets F later.
	if !m.Provisional && entry.Flags&queue.ItemFlagFinalizeOnEmpty != 0 && entry.Flags&queue.ItemFlagFinalize == 0 {
		t.runs.OnConfirmFinalizeOnEmpty(entry.GroupID, m.Pointer.Scope, m.Pointer.PointerHash(), entry.ItemIDHash)
	}

	if out != nil {
		idBytes, ckBytes, plBytes, readErr := t.arena.ReadPackedItemCopy(entry.ArenaHandle, entry.EncodedLen)
		if readErr != nil {
			st.mu.Unlock()
			out.err = readErr
			return readErr
		}
		sysLat, sojLat := computeClaimLatency(m.NowMS, entry.AtMS, ps.lastUnparkedAtMS)
		out.claimed = append(out.claimed, queue.ClaimedItem{
			Pointer:             m.Pointer,
			ItemID:              idBytes,
			ItemIDHash:          entry.ItemIDHash,
			GroupID:             entry.GroupID,
			AtMS:                entry.AtMS,
			EnqueueLSN:          entry.EnqueueLSN,
			Flags:               entry.Flags,
			ConstraintKeys:      ckBytes,
			Payload:             plBytes,
			LeaseToken:          m.LeaseToken,
			LeaseExpiresAtMS:    m.LeaseExpiresAt,
			ClientID:            ipEntry.clientIDString(),
			Provisional:         m.Provisional,
			Attempt:             entry.Attempt,
			ScavengeCount:       entry.ScavengeCount,
			ProvisionalExpiries: entry.ProvisionalExpiries,
			SystemLatencyMS:     sysLat,
			SojournLatencyMS:    sojLat,
		})
	}

	newDepth := ps.backlog()
	t.updatePointerReadinessLocked(ps, &events)
	st.mu.Unlock()

	t.bufferTelemetryLocked(m.Pointer.Scope.L4, oldDepth, newDepth, claimClientKey, 1)
	t.emitEvents(events)
	return nil
}

func (t *Table) applyExtendLeaseLocked(lsn uint64, m *Mutation) error {
	var cur InProgEntry
	var hasCur bool
	var curMatched bool
	t.inProg.WithEntry(m.ItemIDHash, func(e InProgEntry) {
		cur = e
		hasCur = true
		curMatched = e.LeaseToken == m.LeaseToken
	})
	if !hasCur || !curMatched {
		if !hasCur && t.tombstones.HasAny() {
			if _, itemCanceled := t.tombstones.IsItemCanceled(m.ItemIDHash); itemCanceled {
				return queue.ErrCanceled
			}
		}
		return queue.ErrInvalidLease
	}

	needFinalizeOptIn := m.Confirm &&
		(cur.Flags&queue.ItemFlagFinalizeOnEmpty != 0) &&
		(cur.Flags&queue.ItemFlagFinalize == 0) &&
		!t.runs.HasFinalizeOnEmpty(cur.GroupID)

	found, matched, ptr, wasProvisional, stillProvisional := t.inProg.Extend(m.ItemIDHash, m.LeaseToken, m.LeaseExpiresAt, m.Confirm, lsn)
	if found && matched {
		if needFinalizeOptIn {
			t.runs.OnConfirmFinalizeOnEmpty(cur.GroupID, cur.Pointer.Scope, cur.Pointer.PointerHash(), cur.ItemIDHash)
		}
		t.trackerMu.Lock()
		t.tracker.UpdateItem(m.ItemIDHash, func(ref *JobRef) {
			if lsn > ref.LastMutLSN {
				ref.LastMutLSN = lsn
			}
		})
		t.trackerMu.Unlock()
		if wasProvisional {
			var events []queue.ReadyEvent
			var notifyExternal bool
			st := t.stripeOf(ptr)
			st.mu.Lock()
			if ps := st.ptrs[ptr]; ps != nil {
				if !stillProvisional {
					wasAwaiting := ps.awaitingConfirmLocked()
					ps.decProvisionalLocked()
					ps.onProvisionalConfirmedLocked()
					if t.recordUnhydratedAwaitingTransitionLocked(ps, wasAwaiting, &events) {
						notifyExternal = true
					} else if wasAwaiting && !ps.coldMetaLoaded && !ps.awaitingConfirmLocked() {
						ps.readyEventSeq = t.readyGen.Add(1)
						notifyExternal = true
					}
				} else if m.LeaseExpiresAt > ps.provisionalLeaseUntilMS {
					ps.provisionalLeaseUntilMS = m.LeaseExpiresAt
					if !ps.coldMetaLoaded {
						ps.readyEventSeq = t.readyGen.Add(1)
					}
				} else if m.LeaseExpiresAt < ps.provisionalLeaseUntilMS && ps.provisionalCount <= 1 {
					ps.provisionalLeaseUntilMS = m.LeaseExpiresAt
					if !ps.coldMetaLoaded {
						ps.readyEventSeq = t.readyGen.Add(1)
					}
				}
				t.updatePointerReadinessLocked(ps, &events)
			}
			st.mu.Unlock()
			t.emitEvents(events)
			if notifyExternal {
				t.notifyExternalReady()
			}
		}
		return nil
	}
	if !found && t.tombstones.HasAny() {
		if _, itemCanceled := t.tombstones.IsItemCanceled(m.ItemIDHash); itemCanceled {
			return queue.ErrCanceled
		}
	}
	return queue.ErrInvalidLease
}

func (t *Table) applyAckLeaseLocked(lsn uint64, m *Mutation, deferPrune bool, deferRunRemove bool) (bool, queue.PointerKey, ArenaHandle, uint32, error) {
	cur, ok := t.inProg.Validate(m.ItemIDHash, m.LeaseToken)
	if !ok {
		return false, queue.PointerKey{}, InvalidArenaHandle, 0, nil
	}
	isFinalize := cur.Flags&queue.ItemFlagFinalize != 0
	if isFinalize {
		// an ack of F can enqueue the next F, which needs a GroupJobTracker
		// slot.  growing the tracker here keeps a failure before any state change.
		t.trackerMu.Lock()
		growErr := t.tracker.EnsureCapacity(1)
		t.trackerMu.Unlock()
		if growErr != nil {
			return false, queue.PointerKey{}, InvalidArenaHandle, 0, growErr
		}
	}

	var events []queue.ReadyEvent
	var unparkCold bool
	ptr := cur.Pointer

	st := t.stripeOf(ptr)
	st.mu.Lock()
	removed, found, matched := t.inProg.Remove(m.ItemIDHash, m.LeaseToken, true)
	if !found || !matched {
		st.mu.Unlock()
		return false, queue.PointerKey{}, InvalidArenaHandle, 0, nil
	}
	t.releaseInProgCountsLocked(removed)

	t.trackerMu.Lock()
	t.tracker.RemoveItem(m.ItemIDHash)
	t.trackerMu.Unlock()

	isFinalize = removed.Flags&queue.ItemFlagFinalize != 0
	var toFinalize []FinalizeSpec
	var reEnqueue *FinalizeSpec
	var keptHandle = InvalidArenaHandle
	var keptEncLen uint32
	freedFinalizeSlot := false

	if isFinalize {
		if deferRunRemove {
			// CommitLease on F: keep F_1's arena handle alive until
			// OnFinalizeAcked runs after successors are committed so the next F
			// (F_2) can reuse it directly without allocation.
			keptHandle = removed.ArenaHandle
			keptEncLen = removed.EncodedLen
		} else {
			var rearmed bool
			rearmed, reEnqueue = t.runs.OnFinalizeAcked(removed.GroupID)
			if reEnqueue != nil {
				keptHandle = removed.ArenaHandle
				keptEncLen = removed.EncodedLen
				t.finalizeRearms.Add(1)
			} else {
				_ = t.arena.Free(removed.ArenaHandle)
				freedFinalizeSlot = true
				if rearmed {
					t.finalizeRearms.Add(1)
				}
			}
		}
	} else {
		_ = t.arena.Free(removed.ArenaHandle)
		if !deferRunRemove {
			toFinalize = t.runs.OnItemRemoved(m.ItemIDHash)
		}
	}

	// Record post-ack idempotency atomically while QueueStripe is locked so there
	// is zero window between lease removal and seenRing visibility.
	// finalize jobs F are NEVER added to seenRing.  after a re-arm, the next F
	// with the same FinalizeID is never rejected as an idempotent duplicate.
	if !isFinalize {
		if expSec, ok := seenExpirySec(m.NowMS, m.IdempotencyTTLMS); ok {
			t.seenRing.Add(m.ItemIDHash, expSec, msToSec(m.NowMS))
		} else {
			t.seenRing.Prune(msToSec(m.NowMS))
		}
	} else {
		t.seenRing.Prune(msToSec(m.NowMS))
	}

	var notifyExternal bool
	if ps := st.ptrs[ptr]; ps != nil {
		wasProv := removed.Provisional
		wasAwaiting := ps.awaitingConfirmLocked()
		ps.releaseInProgLocked(removed)
		if wasProv && m.IsScavenge {
			ps.resetProvisionalWindowLocked()
		}
		if !m.IsScavenge {
			ps.recordAckLocked(m.NowMS, m.NowMS-removed.ClaimedAtMS)
		}
		// automatic unpark on AckLease when pointer is parked.
		if ps.parked {
			ps.parked = false
			ps.wakeAtMS = 0
			ps.lastUnparkedAtMS = m.NowMS
			t.l0.ClearParked(ptr)
			unparkCold = true
		}
		if wasProv {
			if t.recordUnhydratedAwaitingTransitionLocked(ps, wasAwaiting, &events) {
				notifyExternal = true
			} else if !ps.coldMetaLoaded && wasAwaiting && !ps.awaitingConfirmLocked() {
				ps.readyEventSeq = t.readyGen.Add(1)
				notifyExternal = true
			}
		}
		t.updatePointerReadinessLocked(ps, &events)
		if !deferPrune {
			t.maybePrunePointerLocked(st, ps)
		}
	}
	st.mu.Unlock()

	if unparkCold && t.cold != nil {
		t.cold.SetPointerParked(t.vshard, ptr.PointerHash(), false)
	}
	t.emitEvents(events)
	if notifyExternal {
		t.notifyExternalReady()
	}
	if reEnqueue != nil {
		reAtMS := m.NowMS
		if reAtMS <= 0 {
			reAtMS = t.lastAppliedNowMS.Load()
		}
		t.insertFinalizeItemLocked(lsn, reAtMS, *reEnqueue, keptHandle, keptEncLen)
		keptHandle = InvalidArenaHandle
		keptEncLen = 0
	} else if len(toFinalize) > 0 {
		t.commitFinalizeSpecsLocked(lsn, m.NowMS, toFinalize)
	}
	if freedFinalizeSlot {
		t.afterFinalizeSlotFreedLocked(16)
	}
	return true, ptr, keptHandle, keptEncLen, nil
}

func (t *Table) applyUnclaimLocked(lsn uint64, m *Mutation) error {
	cur, ok := t.inProg.Validate(m.ItemIDHash, m.LeaseToken)
	if !ok {
		return nil
	}
	_, _, err := t.reinsertFromInProgLocked(lsn, cur.Pointer, m.ItemIDHash, m.LeaseToken, m.AtMS, m.NowMS, false, queue.PointerKey{}, false, 0, false, 0, false, nil, false, false, false, 0, false, nil)
	return err
}

func (t *Table) applyRequeueLocked(lsn uint64, m *Mutation, out *applyOutcome) error {
	return t.applyRequeueWithCacheLocked(lsn, m, out, nil)
}

func (t *Table) applyRequeueWithCacheLocked(lsn uint64, m *Mutation, out *applyOutcome, coldCache *applyColdCache) error {
	cur, ok := t.inProg.Validate(m.ItemIDHash, m.LeaseToken)
	if !ok {
		if !m.IsScavenge && out != nil {
			out.err = queue.ErrInvalidLease
		}
		return nil
	}
	// ExtendLease / ConfirmLease vs. Scavenge race guard: if a racing renewal
	// or confirmation committed first (extending expiry, confirming provisional
	// -> confirmed, or incrementing LeaseVersion even with the same expiry),
	// treat this stale scavenge as a clean no-op!
	if m.IsScavenge {
		if cur.LeaseExpiresAtMS > m.NowMS {
			return nil
		}
		if m.ExpectedExpiresAtMS != 0 && cur.LeaseExpiresAtMS != m.ExpectedExpiresAtMS {
			return nil
		}
		if m.ProvisionalExpiry && !cur.Provisional {
			return nil
		}
		if m.HasExpectedLeaseVersion && cur.LeaseVersion != m.ExpectedLeaseVersion {
			return nil
		}
	}
	if m.ConfirmedScavenge && cur.ScavengeCount+1 >= ScavengeDropLimit && cur.Flags&queue.ItemFlagFinalize == 0 {
		drop := Mutation{
			Op:               OpAckLease,
			ItemIDHash:       m.ItemIDHash,
			LeaseToken:       m.LeaseToken,
			NowMS:            m.NowMS,
			IsScavenge:       true,
			IdempotencyTTLMS: MaxSeenRingTTLMS,
		}
		acked, _, _, _, err := t.applyAckLeaseLocked(lsn, &drop, false, false)
		if err != nil {
			if out != nil {
				out.err = err
			}
			return err
		}
		if acked {
			t.scavengeDropped.Add(1)
			if out != nil {
				out.scavenged++
				out.scavengeDropped++
				out.scavengedIDs = append(out.scavengedIDs, m.ItemIDHash)
			}
		}
		return nil
	}
	targetPtr := cur.Pointer
	if m.HasPointer {
		if cur.Flags&queue.ItemFlagFinalize != 0 || queue.IsFinalizePointer(m.Pointer) {
			targetPtr = cur.Pointer
		} else {
			targetPtr = m.Pointer
		}
	}
	if targetPtr.Scope.L4 != cur.Pointer.Scope.L4 && t.runTrackerCountsItem(m.ItemIDHash) {
		// staging rejects this move.  a job counted under its run's L4 stays
		// on that L4 on every replica.
		if out != nil {
			out.err = queue.ErrInvalidArg
		}
		return nil
	}
	// a lease that ends by scavenge is a lost worker, not a run of the job, so
	// only the worker's own requeue raises Attempt.  the WAL record carries both
	// flags, so the leader, followers and replay give the same Attempt.
	bumpAttempt := !m.ProvisionalExpiry && !m.ConfirmedScavenge
	requeued, droppedCanceled, err := t.reinsertFromInProgLocked(lsn, cur.Pointer, m.ItemIDHash, m.LeaseToken, m.AtMS, m.NowMS,
		m.HasPointer && targetPtr != cur.Pointer, targetPtr, m.HasFlags, m.Flags, m.HasAttempt, m.Attempt, m.ReplacePayload, m.Payload,
		bumpAttempt, m.ProvisionalExpiry, m.ConfirmedScavenge, m.SupersedeTombstoneLSN, m.DropCanceled, coldCache)
	if err != nil {
		if out != nil {
			out.err = err
		}
		return err
	}
	if out != nil && m.IsScavenge {
		if droppedCanceled {
			out.droppedCanceled++
			out.scavenged++
		} else if requeued {
			out.scavenged++
			out.scavengedIDs = append(out.scavengedIDs, m.ItemIDHash)
			if m.ProvisionalExpiry {
				out.provisionalRequeued++
			} else {
				out.confirmedRequeued++
			}
		}
	}
	return nil
}

// inFlightCanceledLocked reports whether a job that leaves InProg through
// requeue or unclaim is cancelled and must be dropped.  F is never cancelled,
// and a move to a finalize pointer is ignored.
func (t *Table) inFlightCanceledLocked(e *InProgEntry, oldPtr queue.PointerKey, movePtr bool, newPtr queue.PointerKey, supersedeTombstoneLSN uint64) bool {
	if e.Flags&queue.ItemFlagFinalize != 0 || !t.tombstones.HasAny() {
		return false
	}
	if t.tombstones.IsColdItemCanceled(oldPtr.Scope.L4, oldPtr.PointerHash(), e.GroupID, e.ItemIDHash, e.EnqueueLSN, e.LastMutLSN) {
		return true
	}
	if !movePtr || queue.IsFinalizePointer(newPtr) {
		return false
	}
	if ptrCancelLSN, ptrCanceled := t.tombstones.IsPointerCanceled(newPtr.PointerHash()); ptrCanceled && ptrCancelLSN > supersedeTombstoneLSN {
		return true
	}
	if newPtr.Scope.L4 != oldPtr.Scope.L4 &&
		t.tombstones.IsBulkRuleCanceledAfter(newPtr.Scope.L4, e.GroupID, e.EnqueueLSN, supersedeTombstoneLSN) {
		return true
	}
	return false
}

func (t *Table) reinsertFromInProgLocked(
	lsn uint64,
	oldPtr queue.PointerKey,
	itemIDHash queue.ItemKey,
	leaseToken uint64,
	newAtMS, nowMS int64,
	movePtr bool,
	newPtr queue.PointerKey,
	hasFlags bool,
	flags uint16,
	hasAttempt bool,
	explicitAttempt uint32,
	replacePayload bool,
	newPayload []byte,
	bumpAttempt bool,
	provisionalExpiry bool,
	confirmedScavenge bool,
	supersedeTombstoneLSN uint64,
	dropCanceled bool,
	coldCache *applyColdCache,
) (requeued bool, droppedCanceled bool, err error) {
	if movePtr && !queue.IsFinalizePointer(newPtr) {
		stChk := t.stripeOf(newPtr)
		stChk.mu.Lock()
		_, seqOK := t.checkSeqCacheForNonSeqInsertLocked(newPtr, stChk.ptrs[newPtr], coldCache)
		stChk.mu.Unlock()
		if !seqOK {
			return false, false, errApplyColdCacheStale
		}
	}
	// pre-ensure tracker capacity before removing the item from inProg.
	t.trackerMu.Lock()
	growErr := t.tracker.EnsureCapacity(1)
	t.trackerMu.Unlock()
	if growErr != nil {
		return false, false, growErr
	}

	// Step 1: remove from old pointer's stripe (never lock two QueueStripe mutexes at once!).
	var events []queue.ReadyEvent
	stOld := t.stripeOf(oldPtr)
	stOld.mu.Lock()
	removed, found, matched := t.inProg.Remove(itemIDHash, leaseToken, true)
	if !found || !matched {
		stOld.mu.Unlock()
		return false, false, nil
	}
	t.releaseInProgCountsLocked(removed)
	var prevProvLimit int64
	var wasAwaitingOld bool
	if psOld := stOld.ptrs[oldPtr]; psOld != nil {
		prevProvLimit = psOld.provLimit
		wasAwaitingOld = psOld.awaitingConfirmLocked()
		psOld.releaseInProgLocked(removed)
		if removed.Provisional {
			// Returning any provisional lease without confirming (OpUnclaim,
			// provisional requeue, or provisional scavenge expiry) snaps the
			// AIMD provisional window back to 1 (strict single-probe).
			psOld.resetProvisionalWindowLocked()
		}
	}
	if movePtr {
		if removed.Flags&queue.ItemFlagFinalize != 0 || queue.IsFinalizePointer(newPtr) {
			movePtr = false
			newPtr = removed.Pointer
		}
	}

	// Guard: if the item (or its target NewPointer when moving pointers) was
	// canceled while in-flight, NEVER re-enqueue or resurrect it!
	// finalize jobs F are immune to all cancellations.
	if (dropCanceled && removed.Flags&queue.ItemFlagFinalize == 0) || t.inFlightCanceledLocked(removed, oldPtr, movePtr, newPtr, supersedeTombstoneLSN) {
		t.trackerMu.Lock()
		t.tracker.RemoveItem(removed.ItemIDHash)
		t.trackerMu.Unlock()
		toFinalize := t.runs.OnItemRemoved(removed.ItemIDHash)
		_ = t.arena.Free(removed.ArenaHandle)
		var notifyExternalOld bool
		if psOld := stOld.ptrs[oldPtr]; psOld != nil {
			if removed.Provisional {
				notifyExternalOld = t.recordUnhydratedAwaitingTransitionLocked(psOld, wasAwaitingOld, &events)
			}
			t.updatePointerReadinessLocked(psOld, &events)
			t.maybePrunePointerLocked(stOld, psOld)
		}
		stOld.mu.Unlock()
		t.emitEvents(events)
		if notifyExternalOld {
			t.notifyExternalReady()
		}
		if len(toFinalize) > 0 {
			t.commitFinalizeSpecsLocked(lsn, nowMS, toFinalize)
		}
		return false, true, nil
	}

	handle := removed.ArenaHandle
	encLen := removed.EncodedLen
	// Finalize jobs are payload-free and live strictly in arenaFinalizeClass;
	// never reallocate a finalize chunk into user-data classes during replay.
	if replacePayload && removed.Flags&queue.ItemFlagFinalize == 0 {
		idBytes, ckBytes, _, rErr := t.arena.ReadPackedItemCopy(handle, encLen)
		if rErr != nil {
			// Restore original lease untouched on unexpected read failure.
			t.inProg.Put(removed)
			t.inProgCount.Add(1)
			if removed.ClientIDLen > 0 {
				t.bufferTelemetryLocked([16]byte{}, 0, 0, removed.clientKey(), 1)
			}
			if psOld := stOld.ptrs[oldPtr]; psOld != nil {
				psOld.inProgCount++
				if removed.Provisional {
					psOld.addProvisionalLocked(removed.LeaseExpiresAtMS)
					psOld.provLimit = prevProvLimit
				}
			}
			stOld.mu.Unlock()
			return false, false, rErr
		}
		// Atomic arena payload swap: keeps Arena.mu locked continuously so concurrent
		// refills cannot steal the freed chunk, and if capacity is insufficient
		// removed.ArenaHandle is NEVER freed and remains 100% valid!
		nh, nl, aErr := t.applyReallocPackedItemLocked(handle, encLen, idBytes, ckBytes, newPayload)
		if aErr != nil {
			t.inProg.Put(removed)
			t.inProgCount.Add(1)
			if removed.ClientIDLen > 0 {
				t.bufferTelemetryLocked([16]byte{}, 0, 0, removed.clientKey(), 1)
			}
			if psOld := stOld.ptrs[oldPtr]; psOld != nil {
				psOld.inProgCount++
				if removed.Provisional {
					psOld.addProvisionalLocked(removed.LeaseExpiresAtMS)
					psOld.provLimit = prevProvLimit
				}
			}
			stOld.mu.Unlock()
			if errors.Is(aErr, errArenaOutOfMemory) {
				aErr = queue.ErrArenaFull
			}
			return false, false, aErr
		}
		handle = nh
		encLen = nl
	}

	if movePtr {
		var notifyExternalOld bool
		if psOld := stOld.ptrs[oldPtr]; psOld != nil {
			if removed.Provisional {
				notifyExternalOld = t.recordUnhydratedAwaitingTransitionLocked(psOld, wasAwaitingOld, &events)
			}
			t.updatePointerReadinessLocked(psOld, &events)
			t.maybePrunePointerLocked(stOld, psOld)
		}
		stOld.mu.Unlock()
		t.emitEvents(events)
		if notifyExternalOld {
			t.notifyExternalReady()
		}
		events = events[:0]
	}

	// Mask any older stale cold copies (< lsn) of this item deterministically
	// across Leader and Follower whenever cold storage is enabled.
	if t.cold != nil && lsn > 1 {
		_ = t.tombstones.AddSupersededAt(itemIDHash, lsn-1, lsn)
	}

	targetPtr := oldPtr
	if movePtr {
		targetPtr = newPtr
	}

	atMS := removed.AtMS
	if newAtMS > 0 {
		atMS = newAtMS
	}
	itemFlags := removed.Flags
	if hasFlags {
		// staging rejects a change of FinalizeOnEmpty.  apply keeps the job's
		// own bit, so a record that has the change applies the same on every
		// replica.
		keep := queue.ItemFlagFinalize | queue.ItemFlagFinalizeOnEmpty
		itemFlags = (flags &^ keep) | (removed.Flags & keep)
	}

	attempt := removed.Attempt
	if hasAttempt {
		attempt = explicitAttempt
	} else if bumpAttempt {
		attempt++
	}
	scavCount := removed.ScavengeCount
	if confirmedScavenge {
		scavCount++
	}
	provExp := removed.ProvisionalExpiries
	if provisionalExpiry {
		provExp++
	}

	entry := hotEntry{
		AtMS:                atMS,
		ItemIDHash:          removed.ItemIDHash,
		GroupID:             removed.GroupID,
		EnqueueLSN:          removed.EnqueueLSN,
		LastMutLSN:          lsn,
		Flags:               itemFlags,
		Attempt:             attempt,
		ScavengeCount:       scavCount,
		ProvisionalExpiries: provExp,
		ArenaHandle:         handle,
		EncodedLen:          encLen,
	}

	// Step 2: insert into targetPtr (reuse stOld if same pointer).
	stDst := stOld
	if movePtr {
		stDst = t.stripeOf(targetPtr)
		stDst.mu.Lock()
	}
	ps := t.getOrCreatePointerLocked(stDst, targetPtr)
	stDst.touchPointerLRULocked(ps, t.lruAccessSeq.Add(1))
	if movePtr && !queue.IsFinalizePointer(targetPtr) {
		var seqView applyColdSeqView
		if coldCache != nil {
			seqView = coldCache.seqChecks[targetPtr.PointerHash()]
		}
		applySeqModeOnInsertLocked(ps, false, seqView)
	}
	oldDepth := ps.backlog()
	toL0 := atMS > nowMS+L0ImmediateHorizonMS
	if toL0 {
		farFuture := atMS > nowMS+L0MaxHorizonMS
		t.l0.Add(targetPtr, entry, farFuture)
		ps.l0Count++
		t.l0ItemCount.Add(1)
		if entry.Flags&queue.ItemFlagFinalize != 0 {
			t.l0FinCount.Add(1)
		}
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		_ = t.tracker.Upsert(entry.GroupID, JobRef{
			ItemIDHash:  entry.ItemIDHash,
			PointerHash: targetPtr.PointerHash(),
			AtMS:        atMS,
			EnqueueLSN:  entry.EnqueueLSN,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInL0,
		})
		t.trackerMu.Unlock()
	} else {
		ps.hw.Insert(entry)
		t.hotItemCount.Add(1)
		if entry.Flags&queue.ItemFlagFinalize != 0 {
			t.hotFinCount.Add(1)
			t.syncHotFinPointerLocked(ps)
		}
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		_ = t.tracker.Upsert(entry.GroupID, JobRef{
			ItemIDHash:  entry.ItemIDHash,
			PointerHash: targetPtr.PointerHash(),
			AtMS:        atMS,
			EnqueueLSN:  entry.EnqueueLSN,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInHot,
		})
		t.trackerMu.Unlock()
	}
	// Requeue/unclaim is a move, NOT a removal: preserve run membership and
	// relink PtrIdx DLL in O(1) if the item moved to another pointer.
	if movePtr {
		t.runs.OnItemMoved(entry.ItemIDHash, targetPtr.PointerHash())
		t.tombstones.reopen(nil, targetPtr.PointerHash(), supersedeTombstoneLSN)
	}
	newDepth := ps.backlog()
	var notifyExternal bool
	if !movePtr && toL0 && removed.Provisional {
		notifyExternal = t.recordUnhydratedAwaitingTransitionLocked(ps, wasAwaitingOld, &events)
	}
	t.updatePointerReadinessLocked(ps, &events)
	stDst.mu.Unlock()

	t.bufferTelemetryLocked(targetPtr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
	t.emitEvents(events)
	if notifyExternal {
		t.notifyExternalReady()
	}
	return true, false, nil
}
