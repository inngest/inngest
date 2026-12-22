package shard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// AppendReplicated checks the batch against the engine budget before writing
// it to the WAL.  the caller advances commit separately because only the
// follower knows which prefix the leader verified.
func (r *Runtime) AppendReplicated(recs []wal.Record) error {
	enteredBlocked := r.replicaOnly.Load() || r.fenced.Load() || r.followerStageBarrierActive.Load() > 0
	// a reset can reuse an LSN in the same batch.  exclude checkpoints
	// until the WAL and runtime agree or the old commit point can commit
	// a replacement record on recovery.
	var hasReset, hasTrunc bool
	for i := range recs {
		if recs[i].ShardID != r.shardID {
			continue
		}
		if recs[i].Type == wal.RecShardReset {
			hasReset = true
		} else if recs[i].Type == wal.RecShardTruncate {
			hasTrunc = true
		}
	}

	var (
		reclaimHeld  bool
		releaseDrain func()
		applyHeld    bool
	)
	unlockEntry := func() {
		if applyHeld {
			applyHeld = false
			r.applyMu.Unlock()
		}
		if releaseDrain != nil {
			fn := releaseDrain
			releaseDrain = nil
			fn()
		}
		if reclaimHeld {
			reclaimHeld = false
			r.reclaimMu.Unlock()
		}
	}
	defer unlockEntry()

	stageGuardActive := false
	walAppended := false
	stageCompleted := false
	clearStageGuard := func() {
		if !stageGuardActive {
			return
		}
		stageGuardActive = false
		if stageCompleted || !walAppended {
			r.followerStageFloorLSN.Store(math.MaxUint64)
		}
		r.applyStateMu.Lock()
		r.followerStageActive = false
		r.followerStageActiveAtomic.Store(false)
		r.applyCond.Broadcast()
		r.applyStateMu.Unlock()
	}
	defer clearStageGuard()

	var (
		hasShardReset          bool
		hasControlResetOrTrunc bool
		staging                Staging
	)

retry:
	r.waitFollowerEntryCleared(!(hasReset || hasTrunc))
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if enteredBlocked && !r.replicaOnly.Load() && !r.fenced.Load() {
		return ErrFenced
	}
	if hasReset {
		r.reclaimMu.Lock()
		reclaimHeld = true
		if r.followerStageBarrierActive.Load() > 0 {
			unlockEntry()
			goto retry
		}
	}
	if hasReset || hasTrunc {
		releaseDrain = r.beginStagedDrain()
	}
	r.applyMu.Lock()
	applyHeld = true
	if r.followerStageBarrierActive.Load() > 0 || (!(hasReset || hasTrunc) && r.stagedDrainActive.Load() > 0) {
		unlockEntry()
		goto retry
	}

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if err := r.UnhealthyError(); err != nil {
		return err
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		return ErrNeedsCatchup
	}
	if enteredBlocked && !r.replicaOnly.Load() && !r.fenced.Load() {
		return ErrFenced
	}
	if len(recs) == 0 {
		return nil
	}

	hasShardReset = false
	hasControlResetOrTrunc = false
	var (
		itemsBuf      [32]AdmitItem
		items         = itemsBuf[:0]
		minTruncFloor uint64
		firstPositive uint64
		hasZeroReset  bool
	)
	for i := range recs {
		rec := &recs[i]
		if rec.ShardID != r.shardID {
			continue
		}
		if rec.LSN > 0 && (firstPositive == 0 || rec.LSN < firstPositive) {
			firstPositive = rec.LSN
		}
		switch rec.Type {
		case wal.RecShardReset:
			// a replicated reset cannot replace the engine checkpoint on
			// disk.  recovery would trust the old files for the new records.
			if k := r.checkpointLSN.Load(); r.wal != nil && rec.LSN < k {
				return fmt.Errorf("%w: replicated reset lsn %d below checkpoint %d", ErrNeedsCatchup, rec.LSN, k)
			}
			if !hasControlResetOrTrunc {
				minTruncFloor = r.minNonTruncatableLSN()
			}
			if rec.LSN == 0 {
				hasZeroReset = true
			}
			hasShardReset = true
			hasControlResetOrTrunc = true
			minTruncFloor = min(minTruncFloor, rec.LSN)
			items = append(items, AdmitItem{
				Kind:      AdmitShardReset,
				LSN:       rec.LSN,
				AnchorLSN: rec.LSN,
			})
		case wal.RecShardTruncate:
			if !hasControlResetOrTrunc {
				minTruncFloor = r.minNonTruncatableLSN()
			}
			if rec.LSN < minTruncFloor {
				return fmt.Errorf("%w: shard %d replicated truncate lsn %d < floor %d",
					wal.ErrTruncateBelowCommitted, r.shardID, rec.LSN, minTruncFloor)
			}
			hasControlResetOrTrunc = true
			items = append(items, AdmitItem{
				Kind:      AdmitShardTruncate,
				LSN:       rec.LSN,
				AnchorLSN: rec.LSN,
			})
		case wal.RecTermBarrier:
			if len(rec.Payload) > 0 {
				if _, err := wal.DecodeTermBarrier(rec.Payload); err != nil {
					return err
				}
			}
			items = append(items, AdmitItem{
				Kind:    AdmitTermBarrier,
				LSN:     rec.LSN,
				Payload: rec.Payload,
			})
		case r.recordType:
			if rec.LSN > 0 && rec.PrefixHash == 0 {
				return fmt.Errorf("statestore/shard: shard %d replicated record lsn %d missing PrefixHash: %w",
					r.shardID, rec.LSN, wal.ErrPrefixHashMismatch)
			}
			items = append(items, AdmitItem{
				Kind:    AdmitEngineRecord,
				LSN:     rec.LSN,
				Payload: rec.Payload,
			})
		default:
			return fmt.Errorf("%w: shard %d unexpected replicated WAL record type %s (expected %s) at lsn %d",
				wal.ErrInvalidRecord, r.shardID, rec.Type, r.recordType, rec.LSN)
		}
	}

	if len(items) == 0 {
		return nil
	}

	sim.BuggifyYield("shard.follower.before_admit")

	staging = r.engine.Staging()
	admitted, err := staging.Admit(items)
	if err != nil {
		return err
	}
	if !admitted {
		// a rejected batch must leave the WAL intact so the leader can retry
		// it.
		r.emitTrace("shard.follower.budget_reject", "FollowerBudgetReject", RecordID{Term: r.term.Load(), StageGen: r.stageGen.Load()}, nil)
		if r.onStagingPressure != nil {
			r.onStagingPressure()
		}
		if !r.externalCommitPersist {
			r.WakeApplier()
		}
		return &OverloadError{
			Reason: OverloadOverlayBudget,
			Detail: fmt.Sprintf("shard %d staging budget exceeded", r.shardID),
		}
	}

	var stageFloor uint64
	if !hasZeroReset && firstPositive > 0 {
		stageFloor = firstPositive - 1
	}

	// Publish followerStageFloorLSN and followerStageActive under
	// stageMu.RLock + applyStateMu BEFORE appending to the WAL so
	// concurrent AdvanceCommit cannot publish past records that have not
	// yet entered engine staging, and Fence / Unfence / AppendTermBarrier
	// cannot race the WAL-to-staging window.
	r.stageMu.RLock()
	if r.closed.Load() || r.closing.Load() {
		r.stageMu.RUnlock()
		return ErrClosed
	}
	if enteredBlocked && !r.replicaOnly.Load() && !r.fenced.Load() {
		r.stageMu.RUnlock()
		return ErrFenced
	}
	r.applyStateMu.Lock()
	if r.followerStageBarrierWaiters > 0 {
		r.applyStateMu.Unlock()
		r.stageMu.RUnlock()
		unlockEntry()
		goto retry
	}
	r.followerStageFloorLSN.Store(stageFloor)
	r.followerStageActive = true
	r.followerStageActiveAtomic.Store(true)
	r.applyStateMu.Unlock()
	stageGuardActive = true
	r.stageMu.RUnlock()

	if hasShardReset {
		// exclude commit sync and checkpoints while a replicated reset is in
		// progress so old commit watermarks cannot commit post-reset records.
		r.resetting.Store(true)
		defer r.resetting.Store(false)
	}
	if hasControlResetOrTrunc {
		r.PauseAndDrainApply()
		defer r.ResumeApply()
	}

	sim.BuggifyYield("shard.follower.before_wal")

	if err := r.appendReplicatedToWALLocked(recs, &walAppended); err != nil {
		if Classify(err) == ClassFatalStorage {
			r.latchHealthErr(err)
		}
		return err
	}
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	var (
		lastRec     wal.Record
		termUpdated bool
	)
	startIdx := 0
	if r.wal != nil {
		// appendReplicatedToWALLocked already applied every RecShardReset to
		// runtime watermarks and staging before flushing subsequent chunks, so
		// records prior to the last reset are already superseded.
		for i := len(recs) - 1; i >= 0; i-- {
			if recs[i].ShardID == r.shardID && recs[i].Type == wal.RecShardReset {
				startIdx = i
				break
			}
		}
	}
	for i := startIdx; i < len(recs); i++ {
		rec := recs[i]
		if rec.ShardID != r.shardID {
			continue
		}
		lastRec = rec
		if rec.Term > r.term.Load() {
			r.term.Store(rec.Term)
			termUpdated = true
		}
		switch rec.Type {
		case wal.RecShardReset:
			sim.BuggifyYield("shard.follower.before_apply_reset")
			if r.wal != nil {
				// Watermarks, staging, and waiters were already reset atomically
				// with AppendShardReset in appendReplicatedToWALLocked.
				continue
			}
			r.stageMu.Lock()
			r.resetGen.Add(1)
			r.stageGen.Add(1)
			r.historyResetGen.Add(1)
			r.term.Store(rec.Term)
			prevA := r.appliedLSN.Load()
			prevP := r.PersistedCommittedLSN()
			newK := min(r.checkpointLSN.Load(), rec.LSN)
			newA := min(prevA, rec.LSN)
			newC := min(r.committedLSN.Load(), rec.LSN)
			newP := min(prevP, rec.LSN)
			r.checkpointLSN.Store(newK)
			r.appliedLSN.Store(newA)
			r.committedLSN.Store(newC)
			r.quorumLSN.Store(newC)
			r.persistedLSN.Store(newP)
			if r.walRegistered.Load() {
				var floor uint64
				if rec.LSN > 0 {
					floor = nextFloorLSN(newK)
				}
				r.storeReclaimFloorPinned(floor)
			}
			r.walLastLSN.Store(rec.LSN)
			r.stagedLSN.Store(rec.LSN)
			if r.unfenceFloor.Load() > rec.LSN {
				r.unfenceFloor.Store(rec.LSN)
			}
			r.stageMu.Unlock()
			if resetter, ok := staging.(StagingResetter); ok && (rec.LSN == 0 || rec.LSN < prevA || rec.LSN < prevP) {
				resetter.Reset(rec.LSN)
			} else {
				staging.Truncate(rec.LSN)
			}
			staging.SetLastLSN(rec.LSN)
			staging.SetPersistedCommitLSN(newP)
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
		case wal.RecShardTruncate:
			r.stageMu.Lock()
			r.resetGen.Add(1)
			r.stageGen.Add(1)
			if r.walLastLSN.Load() > rec.LSN {
				r.walLastLSN.Store(rec.LSN)
			}
			if r.stagedLSN.Load() > rec.LSN {
				r.stagedLSN.Store(rec.LSN)
			}
			if r.quorumLSN.Load() > rec.LSN {
				r.quorumLSN.Store(rec.LSN)
			}
			if r.unfenceFloor.Load() > rec.LSN {
				r.unfenceFloor.Store(rec.LSN)
			}
			if curF := r.reclaimFloor.Load(); curF > nextFloorLSN(rec.LSN) {
				r.reclaimFloor.Store(nextFloorLSN(rec.LSN))
			}
			if r.wal != nil {
				r.replayStart.Store(r.wal.Checkpoint(r.shardID))
			}
			r.stageMu.Unlock()
			staging.Truncate(rec.LSN)
			r.applyStateMu.Lock()
			r.clearApplyTransientStateLocked()
			r.applyStateMu.Unlock()
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
		case wal.RecTermBarrier:
			if len(rec.Payload) > 0 {
				tb, decErr := wal.DecodeTermBarrier(rec.Payload)
				if decErr != nil {
					return decErr
				}
				if tb.Term > r.term.Load() {
					r.term.Store(tb.Term)
					termUpdated = true
				}
			}
			staging.SetLastLSN(rec.LSN)
			r.advanceWALLastLSN(rec.LSN)
		case r.recordType:
			if err := staging.Add(rec.LSN, rec.Payload); err != nil {
				if walAppended && !errors.Is(err, ErrClosed) {
					// Records are already appended to the WAL; any non-closed
					// failure to insert them into staging leaves WAL ahead of
					// staging and requires full catchup. followerStageFloorLSN
					// stays latched at stageFloor.
					r.latchHealthErr(err)
					r.unfenceMu.Lock()
					r.latchNeedsCatchupAndFenceLocked()
					r.unfenceMu.Unlock()
					r.broadcastCommitWaiters()
					r.broadcastApplyWaiters()
				} else if ClassifyEngineOp(r.engine, err) == ClassFatalStorage {
					r.latchHealthErr(err)
				}
				return err
			}
			r.advanceWALLastLSN(rec.LSN)
		default:
			staging.SetLastLSN(rec.LSN)
			r.advanceWALLastLSN(rec.LSN)
		}
	}

	stageCompleted = true
	clearStageGuard()

	if termUpdated {
		r.broadcastCommitWaiters()
		r.broadcastApplyWaiters()
	}

	r.emitTrace("shard.follower.after_wal", "FollowerAppendReplicated", RecordID{
		Term:     lastRec.Term,
		LSN:      lastRec.LSN,
		StageGen: r.stageGen.Load(),
	}, nil)
	if !r.applyNeedsPersistedCommit {
		r.syncPersistedCommitFromWAL(r.resetGen.Load(), r.committedLSN.Load(), staging, true)
	}
	r.markDirty()
	r.assertLSNOrder()
	r.maybeNotifyStagingPressure()
	return nil
}

func (r *Runtime) appendReplicatedToWALLocked(recs []wal.Record, walAppended *bool) error {
	if r.wal == nil {
		return nil
	}

	flushChunk := func(chunk []wal.Record) error {
		if len(chunk) == 0 {
			return nil
		}
		r.stageMu.RLock()
		if r.closed.Load() || r.closing.Load() {
			r.stageMu.RUnlock()
			return ErrClosed
		}
		if r.walCoord != nil {
			for i := range chunk {
				if chunk[i].ShardID == r.shardID && chunk[i].Type == wal.RecShardTruncate {
					r.walCoord.ClampShardCheckpoint(r.shardID, nextFloorLSN(chunk[i].LSN))
				}
			}
		}
		sa, err := r.wal.AppendBatchStaged(chunk, true)
		// release stageMu before the sync so Fence and Close can drain
		// writers.
		r.stageMu.RUnlock()
		if err != nil {
			return err
		}
		if walAppended != nil {
			*walAppended = true
		}
		return r.wal.WaitDurable(sa)
	}

	fast := true
	for i := range recs {
		if recs[i].ShardID != r.shardID || recs[i].Type == wal.RecShardReset {
			fast = false
			break
		}
	}
	if fast {
		return flushChunk(recs)
	}

	var batch []wal.Record
	for _, rec := range recs {
		if rec.ShardID != r.shardID {
			continue
		}
		if rec.Type == wal.RecShardReset {
			if err := flushChunk(batch); err != nil {
				return err
			}
			batch = batch[:0]

			r.stageMu.Lock()
			if r.closed.Load() || r.closing.Load() {
				r.stageMu.Unlock()
				return ErrClosed
			}
			r.resetGen.Add(1)
			r.stageGen.Add(1)
			r.historyResetGen.Add(1)
			prevP := r.PersistedCommittedLSN()
			err := r.wal.AppendShardReset(rec.ShardID, rec.Term, rec.LSN, rec.PrefixHash)
			var (
				prevA uint64
				newP  uint64
			)
			if err == nil {
				if walAppended != nil {
					*walAppended = true
				}
				// Lower all runtime watermarks atomically with the WAL reset
				// before releasing stageMu or flushing any post-reset records.
				prevA = r.appliedLSN.Load()
				newK := min(r.checkpointLSN.Load(), rec.LSN)
				newA := min(prevA, rec.LSN)
				newC := min(r.committedLSN.Load(), rec.LSN)
				newP = min(prevP, rec.LSN)
				r.term.Store(rec.Term)
				r.checkpointLSN.Store(newK)
				r.appliedLSN.Store(newA)
				r.committedLSN.Store(newC)
				r.quorumLSN.Store(newC)
				r.persistedLSN.Store(newP)
				var floor uint64
				if rec.LSN > 0 {
					floor = nextFloorLSN(newK)
				}
				if r.walCoord != nil {
					r.walCoord.ResetShardCheckpoint(r.shardID, floor)
				}
				if r.walRegistered.Load() {
					r.storeReclaimFloorPinned(floor)
				}
				r.replayStart.Store(r.wal.Checkpoint(r.shardID))
				r.walLastLSN.Store(rec.LSN)
				r.stagedLSN.Store(rec.LSN)
				if r.unfenceFloor.Load() > rec.LSN {
					r.unfenceFloor.Store(rec.LSN)
				}
			}
			r.stageMu.Unlock()
			if err == nil {
				staging := r.engine.Staging()
				if resetter, ok := staging.(StagingResetter); ok && (rec.LSN == 0 || rec.LSN < prevA || rec.LSN < prevP) {
					resetter.Reset(rec.LSN)
				} else {
					staging.Truncate(rec.LSN)
				}
				staging.SetLastLSN(rec.LSN)
				staging.SetPersistedCommitLSN(newP)
			}
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
			if err != nil {
				return err
			}
			continue
		}
		batch = append(batch, rec)
	}
	return flushChunk(batch)
}

func (r *Runtime) minNonTruncatableLSN() uint64 {
	return max(r.appliedLSN.Load(), r.minNonTruncatableExceptAppliedLSN())
}

func (r *Runtime) minNonTruncatableExceptAppliedLSN() uint64 {
	minAllowed := max(
		r.committedLSN.Load(),
		r.PersistedCommittedLSN(),
		r.checkpointLSN.Load(),
		r.engine.Staging().MinNonTruncatableLSN(),
	)
	if r.wal != nil {
		minAllowed = max(minAllowed, r.wal.CommittedLSN(r.shardID), r.wal.PersistedCommittedLSN(r.shardID))
	}
	if mp, ok := r.engine.(MaxPersistedLSNProvider); ok {
		minAllowed = max(minAllowed, mp.MaxPersistedLSN())
	}
	return minAllowed
}

func (r *Runtime) checkTruncatePreconditions(op string) error {
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if !r.clientWritesBlocked() {
		return fmt.Errorf("statestore/shard: shard %d must be fenced or follower before %s: %w", r.shardID, op, ErrFenced)
	}
	return nil
}

// Truncate discards the uncommitted suffix above anchorLSN while primary
// writes are blocked.  the anchor must cover every change the engine cannot
// undo.  both stageGen and resetGen change because a new record can reuse a
// discarded LSN.
func (r *Runtime) Truncate(anchorTerm, anchorLSN, anchorHash uint64) error {
	if err := r.checkTruncatePreconditions("truncate"); err != nil {
		return err
	}
	releaseDrain := r.beginStagedDrain()
	defer releaseDrain()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	r.PauseAndDrainApply()
	defer r.ResumeApply()

	sim.BuggifyYield("shard.truncate.before_wal")

	r.stageMu.Lock()
	if err := r.checkTruncatePreconditions("truncate"); err != nil {
		r.stageMu.Unlock()
		return err
	}
	if r.allowPrimaryApplyBeforeCommit {
		if applied := r.appliedLSN.Load(); anchorLSN < applied {
			if minExceptApplied := r.minNonTruncatableExceptAppliedLSN(); anchorLSN >= minExceptApplied {
				r.stageMu.Unlock()
				return fmt.Errorf("%w: shard %d anchor lsn %d < applied lsn %d", ErrSuffixAlreadyApplied, r.shardID, anchorLSN, applied)
			}
		}
	}
	if minAllowed := r.minNonTruncatableLSN(); anchorLSN < minAllowed {
		r.stageMu.Unlock()
		return fmt.Errorf("%w: shard %d anchor lsn %d < floor %d", wal.ErrTruncateBelowCommitted, r.shardID, anchorLSN, minAllowed)
	}

	r.stageGen.Add(1)
	r.resetGen.Add(1)

	if r.wal != nil {
		if r.walCoord != nil {
			r.walCoord.ClampShardCheckpoint(r.shardID, nextFloorLSN(anchorLSN))
		}
		if err := r.wal.AppendShardTruncate(r.shardID, anchorTerm, anchorLSN, anchorHash); err != nil {
			r.stageMu.Unlock()
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
			return err
		}
	}
	r.term.Store(anchorTerm)
	if r.walLastLSN.Load() > anchorLSN {
		r.walLastLSN.Store(anchorLSN)
	}
	if r.stagedLSN.Load() > anchorLSN {
		r.stagedLSN.Store(anchorLSN)
	}
	if r.quorumLSN.Load() > anchorLSN {
		r.quorumLSN.Store(anchorLSN)
	}
	if r.unfenceFloor.Load() > anchorLSN {
		r.unfenceFloor.Store(anchorLSN)
	}
	if curF := r.reclaimFloor.Load(); curF > nextFloorLSN(anchorLSN) {
		r.reclaimFloor.Store(nextFloorLSN(anchorLSN))
	}
	r.stageMu.Unlock()

	r.engine.Staging().Truncate(anchorLSN)
	r.followerStageFloorLSN.Store(math.MaxUint64)
	r.lastTracedFollowerDurableLSN.Store(min(r.lastTracedFollowerDurableLSN.Load(), anchorLSN))
	r.applyStateMu.Lock()
	r.clearApplyTransientStateLocked()
	r.applyStateMu.Unlock()

	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
	r.markDirty()
	r.emitTrace("shard.truncate.after_wal", "FinishTruncate", RecordID{
		Term:     anchorTerm,
		LSN:      anchorLSN,
		StageGen: r.stageGen.Load(),
	}, nil)
	r.assertLSNOrder()
	return nil
}

// AppendTermBarrier starts a term after the durable WAL prefix.  it waits for
// any install marker write because a shard that needs a snapshot cannot start
// a term.
func (r *Runtime) AppendTermBarrier(term uint64) (uint64, error) {
	releaseBarrier := r.beginFollowerStageBarrier()
	defer releaseBarrier()

	for {
		r.unfenceMu.Lock()
		r.waitEscalationLocked()
		if r.closed.Load() || r.closing.Load() {
			r.unfenceMu.Unlock()
			return 0, ErrClosed
		}
		if r.needsCatchup.Load() || r.installing.Load() {
			r.unfenceMu.Unlock()
			return 0, ErrNeedsCatchup
		}
		r.unfenceMu.Unlock()

		if r.wal != nil && r.walCoord != nil && !r.walRegistered.Load() {
			r.reclaimMu.Lock()
			r.applyMu.Lock()
			if r.closed.Load() || r.closing.Load() {
				r.applyMu.Unlock()
				r.reclaimMu.Unlock()
				return 0, ErrClosed
			}
			if r.needsCatchup.Load() || r.installing.Load() {
				r.applyMu.Unlock()
				r.reclaimMu.Unlock()
				return 0, ErrNeedsCatchup
			}
			r.ensureWALRegisteredLocked()
			r.applyMu.Unlock()
			r.reclaimMu.Unlock()
			continue
		}

		sim.BuggifyYield("shard.barrier.before_flush")

		r.stageMu.Lock()
		if r.closed.Load() || r.closing.Load() {
			r.stageMu.Unlock()
			return 0, ErrClosed
		}
		r.unfenceMu.Lock()
		if r.escalating || r.rebuilding {
			done := r.escalateDone
			if r.rebuilding {
				done = r.rebuildDone
			}
			r.unfenceMu.Unlock()
			r.stageMu.Unlock()
			if done != nil {
				<-done
			}
			continue
		}
		if r.needsCatchup.Load() || r.installing.Load() {
			r.unfenceMu.Unlock()
			r.stageMu.Unlock()
			return 0, ErrNeedsCatchup
		}
		r.unfenceMu.Unlock()

		if r.wal == nil {
			r.term.Store(term)
			r.stageGen.Add(1)
			r.stageMu.Unlock()
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
			r.emitTrace("shard.barrier.after_append", "AppendTermBarrier", RecordID{Term: term, StageGen: r.stageGen.Load()}, nil)
			return 0, nil
		}
		if r.walCoord != nil && !r.walRegistered.Load() {
			r.stageMu.Unlock()
			continue
		}

		// the term barrier must follow all buffered records from the prior
		// term.
		if err := r.wal.Flush(); err != nil {
			r.stageMu.Unlock()
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			return 0, err
		}
		prev, _ := r.wal.ShardState(r.shardID)
		lsn, err := r.wal.AppendTermBarrier(r.shardID, term, prev.LastTerm, prev.DurableLSN)
		if err != nil {
			r.stageMu.Unlock()
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			return 0, err
		}
		r.term.Store(term)
		snapStageGen := r.stageGen.Add(1)
		snapResetGen := r.resetGen.Load()
		r.advanceWALLastLSN(lsn)
		r.broadcastCommitWaiters()
		r.broadcastApplyWaiters()
		r.stageMu.Unlock()

		r.setLastLSNPinned(lsn, snapStageGen, snapResetGen)
		r.markDirty()
		r.emitTrace("shard.barrier.after_append", "AppendTermBarrier", RecordID{Term: term, LSN: lsn, StageGen: r.stageGen.Load()}, nil)
		return lsn, nil
	}
}

// ApplyLocalWALRecords stages records that are already in the WAL.  replay
// must keep uncommitted records out of the visible state.
func (r *Runtime) ApplyLocalWALRecords(recs []wal.Record) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	hasResetOrTrunc := false
	for i := range recs {
		if recs[i].ShardID == r.shardID && (recs[i].Type == wal.RecShardReset || recs[i].Type == wal.RecShardTruncate) {
			hasResetOrTrunc = true
			break
		}
	}
	if hasResetOrTrunc {
		r.PauseAndDrainApply()
		defer r.ResumeApply()
	}

	staging := r.engine.Staging()
	termUpdated := false
	for _, rec := range recs {
		if rec.ShardID != r.shardID {
			continue
		}
		if rec.Term > r.term.Load() {
			r.term.Store(rec.Term)
			termUpdated = true
		}
		switch rec.Type {
		case wal.RecShardReset:
			r.stageMu.Lock()
			r.resetGen.Add(1)
			r.stageGen.Add(1)
			r.historyResetGen.Add(1)
			r.term.Store(rec.Term)
			r.appliedLSN.Store(rec.LSN)
			r.committedLSN.Store(rec.LSN)
			r.quorumLSN.Store(rec.LSN)
			r.walLastLSN.Store(rec.LSN)
			r.stagedLSN.Store(rec.LSN)
			r.stageMu.Unlock()
			if resetter, ok := staging.(StagingResetter); ok {
				resetter.Reset(rec.LSN)
			} else {
				staging.Truncate(rec.LSN)
			}
			staging.SetLastLSN(rec.LSN)
			if rec.LSN > 0 {
				staging.AdvanceCommit(rec.LSN)
			}
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
		case wal.RecShardTruncate:
			r.stageMu.Lock()
			r.resetGen.Add(1)
			r.stageGen.Add(1)
			if r.committedLSN.Load() > rec.LSN {
				r.committedLSN.Store(rec.LSN)
			}
			if r.quorumLSN.Load() > rec.LSN {
				r.quorumLSN.Store(rec.LSN)
			}
			if r.walLastLSN.Load() > rec.LSN {
				r.walLastLSN.Store(rec.LSN)
			}
			if r.stagedLSN.Load() > rec.LSN {
				r.stagedLSN.Store(rec.LSN)
			}
			if r.unfenceFloor.Load() > rec.LSN {
				r.unfenceFloor.Store(rec.LSN)
			}
			r.stageMu.Unlock()
			staging.Truncate(rec.LSN)
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
		case wal.RecTermBarrier:
			if len(rec.Payload) > 0 {
				tb, err := wal.DecodeTermBarrier(rec.Payload)
				if err != nil {
					return err
				}
				if tb.Term > r.term.Load() {
					r.term.Store(tb.Term)
					termUpdated = true
				}
			}
			staging.SetLastLSN(rec.LSN)
			r.advanceWALLastLSN(rec.LSN)
		case r.recordType:
			if err := staging.Add(rec.LSN, rec.Payload); err != nil {
				return err
			}
			r.advanceWALLastLSN(rec.LSN)
		default:
			staging.SetLastLSN(rec.LSN)
			r.advanceWALLastLSN(rec.LSN)
		}
	}
	if termUpdated {
		r.broadcastCommitWaiters()
		r.broadcastApplyWaiters()
	}
	return nil
}

// AppendShardReset sets the WAL and engine watermarks to the same snapshot LSN
// so replay starts after the installed records.
func (r *Runtime) AppendShardReset(term, lsn, prefixHash uint64) error {
	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	releaseDrain := r.beginStagedDrain()
	defer releaseDrain()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	r.PauseAndDrainApply()
	defer r.ResumeApply()

	r.stageMu.Lock()
	if r.closed.Load() || r.closing.Load() {
		r.stageMu.Unlock()
		return ErrClosed
	}
	r.resetGen.Add(1)
	r.stageGen.Add(1)
	r.historyResetGen.Add(1)
	if r.wal != nil {
		if err := r.wal.AppendShardReset(r.shardID, term, lsn, prefixHash); err != nil {
			r.stageMu.Unlock()
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
			return err
		}
	}
	newK := min(r.checkpointLSN.Load(), lsn)
	var resetCkpt uint64
	if lsn > 0 {
		resetCkpt = nextFloorLSN(newK)
	}
	if r.walCoord != nil {
		r.walCoord.ResetShardCheckpoint(r.shardID, resetCkpt)
	}
	if r.wal != nil {
		r.replayStart.Store(r.wal.Checkpoint(r.shardID))
	}
	r.term.Store(term)
	r.stagedLSN.Store(lsn)
	r.walLastLSN.Store(lsn)
	r.quorumLSN.Store(lsn)
	r.committedLSN.Store(lsn)
	r.persistedLSN.Store(lsn)
	r.appliedLSN.Store(lsn)
	r.checkpointLSN.Store(newK)
	if r.walRegistered.Load() {
		r.storeReclaimFloorPinned(resetCkpt)
	}
	r.unfenceFloor.Store(lsn)
	r.stageMu.Unlock()

	staging := r.engine.Staging()
	if resetter, ok := staging.(StagingResetter); ok {
		resetter.Reset(lsn)
	} else {
		staging.Truncate(lsn)
	}
	staging.SetLastLSN(lsn)
	staging.SetPersistedCommitLSN(lsn)
	if lsn > 0 {
		staging.AdvanceCommit(lsn)
	}
	r.followerStageFloorLSN.Store(math.MaxUint64)
	r.lastTracedFollowerDurableLSN.Store(lsn)
	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
	r.assertLSNOrder()
	return nil
}

// RollbackOverlayOrCatchup drops staged records above maxLSN.  the shard needs
// a snapshot if the engine has already applied or persisted a change beyond
// that point.
func (r *Runtime) RollbackOverlayOrCatchup(maxLSN uint64) error {
	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	releaseDrain := r.beginStagedDrain()
	defer releaseDrain()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	r.PauseAndDrainApply()
	defer r.ResumeApply()

	latchCatchup := func(floor uint64) error {
		r.unfenceMu.Lock()
		r.latchNeedsCatchupAndFenceLocked()
		r.unfenceMu.Unlock()
		r.broadcastCommitWaiters()
		r.broadcastApplyWaiters()
		if ms, ok := r.engine.(InstallMarkerStore); ok {
			if mErr := ms.WriteInstallMarker(); mErr != nil {
				r.log().Warn("shard: write install marker failed during rollback escalation", "shard_id", r.shardID, "err", mErr)
				return fmt.Errorf("%w (floor=%d > maxLSN=%d): %w", ErrNeedsCatchup, floor, maxLSN, mErr)
			}
		}
		return fmt.Errorf("%w: non-rollbackable lsn %d exceeds rollback lsn %d", ErrNeedsCatchup, floor, maxLSN)
	}

	nonRollbackable := max(
		r.appliedLSN.Load(),
		r.checkpointLSN.Load(),
		r.PersistedCommittedLSN(),
		r.engine.Staging().MinNonTruncatableLSN(),
	)
	if mp, ok := r.engine.(MaxPersistedLSNProvider); ok {
		nonRollbackable = max(nonRollbackable, mp.MaxPersistedLSN())
	}
	if nonRollbackable > maxLSN {
		return latchCatchup(nonRollbackable)
	}

	// exclude commit and persistence while checking the rollback
	// limit.  otherwise the WAL can commit a record that rollback discards.
	r.stageMu.Lock()
	if r.closed.Load() || r.closing.Load() {
		r.stageMu.Unlock()
		return ErrClosed
	}
	if p := r.PersistedCommittedLSN(); p > maxLSN {
		r.stageMu.Unlock()
		return latchCatchup(p)
	}
	r.stageGen.Add(1)
	r.resetGen.Add(1)
	if r.committedLSN.Load() > maxLSN {
		r.committedLSN.Store(maxLSN)
	}
	if r.quorumLSN.Load() > maxLSN {
		r.quorumLSN.Store(maxLSN)
	}
	if r.walLastLSN.Load() > maxLSN {
		r.walLastLSN.Store(maxLSN)
	}
	if r.stagedLSN.Load() > maxLSN {
		r.stagedLSN.Store(maxLSN)
	}
	if r.unfenceFloor.Load() > maxLSN {
		r.unfenceFloor.Store(maxLSN)
	}
	r.stageMu.Unlock()

	r.engine.Staging().Truncate(maxLSN)
	r.followerStageFloorLSN.Store(math.MaxUint64)
	r.lastTracedFollowerDurableLSN.Store(min(r.lastTracedFollowerDurableLSN.Load(), maxLSN))
	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
	r.assertLSNOrder()
	return nil
}

// TruncateWAL durably appends RecShardTruncate to discard records above
// targetLSN while primary writes are blocked.  with AllowPrimaryApplyBeforeCommit,
// targetLSN can be below AppliedLSN because the primary already changed hot slabs.
// call RebuildFromWAL after truncation to undo those changes in memory.
func (r *Runtime) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	if err := r.checkTruncatePreconditions("WAL truncate"); err != nil {
		return err
	}
	releaseDrain := r.beginStagedDrain()
	defer releaseDrain()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	r.PauseAndDrainApply()
	defer r.ResumeApply()

	sim.BuggifyYield("shard.truncate_wal.before_wal")

	r.stageMu.Lock()
	if err := r.checkTruncatePreconditions("WAL truncate"); err != nil {
		r.stageMu.Unlock()
		return err
	}
	var floor uint64
	if r.allowPrimaryApplyBeforeCommit {
		floor = r.minNonTruncatableExceptAppliedLSN()
	} else {
		floor = r.minNonTruncatableLSN()
	}
	if targetLSN < floor {
		r.stageMu.Unlock()
		return fmt.Errorf("%w: shard %d truncate target lsn %d < floor %d", wal.ErrTruncateBelowCommitted, r.shardID, targetLSN, floor)
	}

	r.resetGen.Add(1)
	r.stageGen.Add(1)
	if r.wal != nil {
		if r.walCoord != nil {
			r.walCoord.ClampShardCheckpoint(r.shardID, nextFloorLSN(targetLSN))
		}
		if err := r.wal.AppendShardTruncate(r.shardID, targetTerm, targetLSN, targetHash); err != nil {
			r.stageMu.Unlock()
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
			return err
		}
	}
	r.term.Store(targetTerm)
	if r.walLastLSN.Load() > targetLSN {
		r.walLastLSN.Store(targetLSN)
	}
	if r.stagedLSN.Load() > targetLSN {
		r.stagedLSN.Store(targetLSN)
	}
	if r.quorumLSN.Load() > targetLSN {
		r.quorumLSN.Store(targetLSN)
	}
	if r.unfenceFloor.Load() > targetLSN {
		r.unfenceFloor.Store(targetLSN)
	}
	if curF := r.reclaimFloor.Load(); curF > nextFloorLSN(targetLSN) {
		r.reclaimFloor.Store(nextFloorLSN(targetLSN))
	}
	if r.wal != nil {
		r.replayStart.Store(r.wal.Checkpoint(r.shardID))
	}
	r.stageMu.Unlock()

	r.engine.Staging().Truncate(targetLSN)
	r.followerStageFloorLSN.Store(math.MaxUint64)
	r.lastTracedFollowerDurableLSN.Store(min(r.lastTracedFollowerDurableLSN.Load(), targetLSN))
	r.applyStateMu.Lock()
	r.clearApplyTransientStateLocked()
	r.applyStateMu.Unlock()

	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
	r.markDirty()
	r.emitTrace("shard.truncate_wal.after_wal", "TruncateWAL", RecordID{
		Term:     targetTerm,
		LSN:      targetLSN,
		StageGen: r.stageGen.Load(),
	}, nil)
	// on a demoted run primary, AppliedLSN may temporarily exceed targetLSN
	// between WAL-first TruncateWAL and the immediately following RebuildFromWAL.
	if !r.allowPrimaryApplyBeforeCommit || r.appliedLSN.Load() <= targetLSN {
		r.assertLSNOrder()
	}
	return nil
}

// RebuildFromWAL calls replayFn with retained records through maxLSN, removes
// the WAL suffix, and advances stageGen and resetGen to invalidate pending writes.
// maxLSN must cover PersistedCommittedLSN, CheckpointLSN, and the engine's
// MaxPersistedLSN because replay cannot undo data on disk.  below this limit
// the runtime fences the shard and requires catchup.
func (r *Runtime) RebuildFromWAL(ctx context.Context, maxLSN uint64, replayFn func(recs []wal.Record, targetLSN uint64) error) error {
	return r.rebuildFromWAL(ctx, maxLSN, true, replayFn)
}

// RebuildFromWALAll reads all retained WAL records from the shard checkpoint
// without an upper LSN cap, invokes replayFn, and reconciles runtime watermarks.
func (r *Runtime) RebuildFromWALAll(ctx context.Context, replayFn func(recs []wal.Record, targetLSN uint64) error) error {
	return r.rebuildFromWAL(ctx, 0, false, replayFn)
}

func (r *Runtime) rebuildFromWAL(ctx context.Context, maxLSN uint64, bounded bool, replayFn func(recs []wal.Record, targetLSN uint64) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}

	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	releaseDrain := r.beginStagedDrain()
	defer releaseDrain()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	// Block concurrent Unfence, UnfenceFollower, AppendTermBarrier, and Stage
	// across the entire rebuild window (including WAL read, replay, and staging
	// reconciliation) so no write or role change can interleave with replay.
	r.unfenceMu.Lock()
	r.waitEscalationLocked()
	if r.closed.Load() || r.closing.Load() {
		r.unfenceMu.Unlock()
		return ErrClosed
	}
	rebuildDone := make(chan struct{})
	r.rebuilding = true
	r.rebuildDone = rebuildDone
	r.rebuildingFlag.Store(true)
	r.unfenceMu.Unlock()
	defer func() {
		r.unfenceMu.Lock()
		r.rebuilding = false
		if r.rebuildDone == rebuildDone {
			r.rebuildDone = nil
		}
		r.rebuildingFlag.Store(false)
		r.unfenceMu.Unlock()
		close(rebuildDone)
	}()

	// Drain any StageWithHook that passed the fence/rebuild check before
	// rebuildingFlag was published.
	r.stageMu.Lock()
	r.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging

	r.PauseAndDrainApply()
	defer r.ResumeApply()

	refuseRollbackLocked := func(detail string) error {
		r.unfenceMu.Lock()
		r.latchNeedsCatchupAndFenceLocked()
		r.unfenceMu.Unlock()
		r.broadcastCommitWaiters()
		r.broadcastApplyWaiters()

		var markerErr error
		if ms, ok := r.engine.(InstallMarkerStore); ok {
			if mErr := ms.WriteInstallMarker(); mErr != nil {
				r.log().Warn("shard: write install marker failed during rebuild rollback refusal", "shard_id", r.shardID, "err", mErr)
				markerErr = mErr
			}
		}
		// Never forget the shard if writing the install marker failed or was
		// indeterminate: WAL segments must remain pinned until a marker is durable.
		if markerErr == nil && r.walRegistered.Load() {
			r.keepBeforeReleaseLocked(detail)
			if r.walRegistered.Swap(false) {
				r.advancePersistedLSN(r.PersistedCommittedLSN())
				r.advanceReplayStartLSN(r.ReplayStartLSN())
				r.reclaimFloor.Store(0)
				if r.walCoord != nil {
					r.walCoord.ForgetShard(r.shardID)
				} else if r.wal != nil {
					_ = r.wal.ForgetShard(r.shardID)
				}
				r.assertLSNOrder()
			}
		}
		if markerErr != nil {
			return fmt.Errorf("%w (%s): %w", ErrNeedsCatchup, detail, markerErr)
		}
		return fmt.Errorf("%w: %s", ErrNeedsCatchup, detail)
	}

	if bounded {
		floor := max(r.PersistedCommittedLSN(), r.checkpointLSN.Load())
		if r.commitTracking.Load() {
			floor = max(floor, r.committedLSN.Load())
		}
		if r.wal != nil {
			floor = max(floor, r.wal.CommittedLSN(r.shardID))
		}
		if mp, ok := r.engine.(MaxPersistedLSNProvider); ok {
			floor = max(floor, mp.MaxPersistedLSN())
		}
		if floor > maxLSN {
			return refuseRollbackLocked(fmt.Sprintf("non-rollbackable lsn %d exceeds rollback lsn %d", floor, maxLSN))
		}
	}

	var (
		recs            []wal.Record
		lastReplayedLSN uint64
		targetLSN       uint64
		anchorTerm      uint64
		anchorHash      uint64
		haveAnchor      bool
		needWALTruncate bool
		preCap          uint64
	)

	if r.wal != nil {
		if err := r.wal.Flush(); err != nil {
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			return err
		}
		walSt, _ := r.wal.ShardState(r.shardID)
		d := walSt.DurableLSN
		fromLSN := r.wal.Checkpoint(r.shardID)
		if fromLSN == 0 {
			fromLSN = nextFloorLSN(r.checkpointLSN.Load())
		}

		if bounded {
			targetLSN = maxLSN
			preCap = min(maxLSN, d)
			needWALTruncate = d > maxLSN
			if maxLSN == 0 {
				haveAnchor = true
			} else {
				if fromLSN <= maxLSN {
					if err := r.wal.ReplayShardRange(r.shardID, fromLSN, maxLSN, func(rec wal.Record) error {
						if rec.ShardID != r.shardID {
							return nil
						}
						cloned := rec
						cloned.Payload = bytes.Clone(rec.Payload)
						recs = append(recs, cloned)
						if rec.LSN > lastReplayedLSN {
							lastReplayedLSN = rec.LSN
						}
						if rec.LSN == maxLSN {
							anchorTerm = rec.Term
							anchorHash = rec.PrefixHash
							haveAnchor = true
						}
						return nil
					}); err != nil {
						if Classify(err) == ClassFatalStorage {
							r.latchHealthErr(err)
						}
						return err
					}
				}
				if needWALTruncate && !haveAnchor {
					if resetAnc, hasReset := r.wal.ShardResetAnchor(r.shardID); hasReset && resetAnc.LSN == maxLSN {
						anchorTerm = resetAnc.Term
						anchorHash = resetAnc.PrefixHash
						haveAnchor = true
					} else if fromLSN > maxLSN {
						_ = r.wal.ReplayShardRange(r.shardID, maxLSN, maxLSN, func(rec wal.Record) error {
							if rec.ShardID == r.shardID && rec.LSN == maxLSN {
								anchorTerm = rec.Term
								anchorHash = rec.PrefixHash
								haveAnchor = true
							}
							return nil
						})
					}
				}
				if needWALTruncate && !haveAnchor {
					return refuseRollbackLocked(fmt.Sprintf("cannot locate WAL anchor at rollback lsn %d", maxLSN))
				}
			}
		} else {
			if err := r.wal.ReplayShardRange(r.shardID, fromLSN, 0, func(rec wal.Record) error {
				if rec.ShardID != r.shardID {
					return nil
				}
				cloned := rec
				cloned.Payload = bytes.Clone(rec.Payload)
				recs = append(recs, cloned)
				if rec.LSN > lastReplayedLSN {
					lastReplayedLSN = rec.LSN
				}
				return nil
			}); err != nil {
				if Classify(err) == ClassFatalStorage {
					r.latchHealthErr(err)
				}
				return err
			}
			targetLSN = max(lastReplayedLSN, d)
			preCap = targetLSN
		}
	} else {
		if bounded {
			targetLSN = maxLSN
			preCap = maxLSN
		} else {
			targetLSN = r.walLastLSN.Load()
			preCap = targetLSN
		}
	}

	// Determine target commit/apply bounds BEFORE invoking replayFn so follower
	// and demotion rebuilds never apply uncommitted records (> C) into DRAM.
	followerMode := r.replicaOnly.Load() || r.followerRebuildDepth.Load() > 0 || !r.allowPrimaryApplyBeforeCommit
	var preNewC uint64
	if bounded {
		preNewC = min(r.committedLSN.Load(), preCap)
	} else {
		preNewC = preCap
		if r.commitTracking.Load() {
			preNewC = min(r.committedLSN.Load(), preCap)
		}
	}
	replayTarget := preCap
	if followerMode {
		replayTarget = preNewC
	}
	if r.applyNeedsPersistedCommit {
		replayTarget = min(replayTarget, r.PersistedCommittedLSN())
	}

	replayRecs := recs
	var uncommittedRecs []wal.Record
	if followerMode {
		replayRecs = make([]wal.Record, 0, len(recs))
		for i := range recs {
			if recs[i].LSN <= replayTarget {
				replayRecs = append(replayRecs, recs[i])
			} else if recs[i].LSN <= preCap {
				uncommittedRecs = append(uncommittedRecs, recs[i])
			}
		}
	}

	sim.BuggifyYield("shard.rebuild.before_replay")
	if replayFn != nil {
		if err := replayFn(replayRecs, replayTarget); err != nil {
			if ClassifyEngineOp(r.engine, err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			if errors.Is(err, ErrNeedsCatchup) {
				_ = refuseRollbackLocked(err.Error())
				return err
			}
			r.unfenceMu.Lock()
			r.latchNeedsCatchupAndFenceLocked()
			r.unfenceMu.Unlock()
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
			if ms, ok := r.engine.(InstallMarkerStore); ok {
				if mErr := ms.WriteInstallMarker(); mErr != nil {
					r.log().Warn("shard: write install marker failed after rebuild callback error", "shard_id", r.shardID, "err", mErr)
				}
			}
			return err
		}
	}

	if bounded {
		if mp, ok := r.engine.(MaxPersistedLSNProvider); ok {
			if m := mp.MaxPersistedLSN(); m > maxLSN {
				return refuseRollbackLocked(fmt.Sprintf("recovered cold lsn %d exceeds rollback lsn %d", m, maxLSN))
			}
		}
	}

	// the engine memory now contains the replayed records, but the WAL suffix
	// and the watermarks are not yet reset.  a crash here loses only engine
	// memory, because the WAL on disk has not changed.
	sim.BuggifyYield("shard.rebuild.before_reset")

	r.stageMu.Lock()
	if r.closed.Load() || r.closing.Load() {
		r.stageMu.Unlock()
		return ErrClosed
	}
	if !r.clientWritesBlocked() {
		r.stageMu.Unlock()
		return fmt.Errorf("statestore/shard: shard %d client writes unblocked during rebuild: %w", r.shardID, ErrFenced)
	}
	if bounded {
		p := r.PersistedCommittedLSN()
		if r.commitTracking.Load() {
			p = max(p, r.committedLSN.Load())
		}
		if r.wal != nil {
			p = max(p, r.wal.CommittedLSN(r.shardID))
		}
		if p > maxLSN {
			r.stageMu.Unlock()
			return refuseRollbackLocked(fmt.Sprintf("persisted commit lsn %d exceeds rollback lsn %d", p, maxLSN))
		}
	}

	// Recompute live WAL truncation requirement from current watermarks under
	// stageMu rather than relying on pre-replay DurableLSN.
	if bounded && r.wal != nil {
		curD := r.DurableLSN()
		curS := r.StagedLSN()
		needWALTruncate = curD > maxLSN || curS > maxLSN
		if needWALTruncate && !haveAnchor {
			if resetAnc, hasReset := r.wal.ShardResetAnchor(r.shardID); hasReset && resetAnc.LSN == maxLSN {
				anchorTerm = resetAnc.Term
				anchorHash = resetAnc.PrefixHash
				haveAnchor = true
			}
		}
		if needWALTruncate && !haveAnchor {
			r.stageMu.Unlock()
			return refuseRollbackLocked(fmt.Sprintf("cannot locate WAL anchor at rollback lsn %d", maxLSN))
		}
	}

	r.resetGen.Add(1)
	r.stageGen.Add(1)
	if bounded && r.wal != nil && needWALTruncate {
		if r.walCoord != nil {
			r.walCoord.ClampShardCheckpoint(r.shardID, nextFloorLSN(maxLSN))
		}
		if err := r.wal.AppendShardTruncate(r.shardID, anchorTerm, maxLSN, anchorHash); err != nil {
			r.stageMu.Unlock()
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
			return err
		}
		if anchorTerm > 0 {
			r.term.Store(anchorTerm)
		}
	}

	effectiveCap := targetLSN
	if r.wal != nil {
		if bounded {
			effectiveCap = min(maxLSN, r.DurableLSN())
		} else {
			effectiveCap = max(targetLSN, r.DurableLSN())
		}
	}

	var newC, newQ, newA uint64
	if bounded {
		newC = min(r.committedLSN.Load(), effectiveCap)
		newQ = max(newC, min(r.quorumLSN.Load(), effectiveCap))
	} else {
		newC = effectiveCap
		if r.commitTracking.Load() {
			newC = min(r.committedLSN.Load(), effectiveCap)
		}
		newQ = max(newC, min(r.quorumLSN.Load(), effectiveCap))
		if r.wal != nil && r.commitTracking.Load() && newC > 0 {
			r.wal.RecordCommittedLSN(r.shardID, newC)
		}
	}
	if followerMode {
		// replayFn applied records only through replayTarget.  an AdvanceCommit
		// during replay raises newC, and newA above replayTarget skips the
		// re-staging below, so those committed records are lost from memory.
		newA = min(newC, replayTarget)
	} else {
		newA = effectiveCap
	}
	if r.applyNeedsPersistedCommit {
		newA = min(newA, r.PersistedCommittedLSN())
	}

	r.committedLSN.Store(newC)
	r.quorumLSN.Store(newQ)
	r.appliedLSN.Store(newA)
	r.walLastLSN.Store(effectiveCap)
	r.stagedLSN.Store(effectiveCap)
	if r.unfenceFloor.Load() > effectiveCap {
		r.unfenceFloor.Store(effectiveCap)
	}
	if bounded {
		if curF := r.reclaimFloor.Load(); curF > nextFloorLSN(effectiveCap) {
			r.reclaimFloor.Store(nextFloorLSN(effectiveCap))
		}
	}
	if r.wal != nil {
		r.replayStart.Store(r.wal.Checkpoint(r.shardID))
	}
	r.stageMu.Unlock()

	staging := r.engine.Staging()
	if resetter, ok := staging.(StagingResetter); ok {
		// Reset sets the staging commit and persisted floors to its LSN.  on a
		// run primary newA is above newC, and a reset at newA makes the
		// next TruncateWAL refuse to roll back the uncommitted records.
		resetter.Reset(min(newA, newC))
		staging.SetPersistedCommitLSN(r.PersistedCommittedLSN())
	} else if bounded || followerMode {
		staging.Truncate(newA)
	}
	if followerMode {
		for i := range uncommittedRecs {
			rec := uncommittedRecs[i]
			if rec.LSN <= newA || rec.LSN > effectiveCap {
				continue
			}
			switch rec.Type {
			case r.recordType:
				if addErr := staging.Add(rec.LSN, rec.Payload); addErr != nil {
					return refuseRollbackLocked(fmt.Sprintf("re-stage uncommitted lsn %d: %v", rec.LSN, addErr))
				}
			default:
				staging.SetLastLSN(rec.LSN)
			}
		}
	}
	staging.SetLastLSN(effectiveCap)
	r.followerStageFloorLSN.Store(math.MaxUint64)
	r.lastTracedFollowerDurableLSN.Store(min(r.lastTracedFollowerDurableLSN.Load(), effectiveCap))
	// an AdvanceCommit after the stageMu.Unlock above can publish to staging
	// before Reset, and Reset then lowers the staging commit point.  the
	// exclusive lock waits for that AdvanceCommit to finish, so the commit
	// point read here includes it.  without this the applier stops below C.
	r.stageMu.Lock()
	stageLocked := true
	defer func() {
		if stageLocked {
			r.stageMu.Unlock()
		}
	}()
	if c := r.committedLSN.Load(); c > min(newA, newC) {
		staging.AdvanceCommit(c)
	}
	stageLocked = false
	r.stageMu.Unlock()

	r.applyStateMu.Lock()
	r.clearApplyTransientStateLocked()
	r.applyStateMu.Unlock()

	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
	r.markDirty()
	r.emitTrace("shard.rebuild.after_reset", "RebuildFromWAL", RecordID{
		Term:     r.term.Load(),
		LSN:      effectiveCap,
		StageGen: r.stageGen.Load(),
	}, map[string]any{
		"bounded":      bounded,
		"followerMode": followerMode,
	})
	r.assertLSNOrder()
	return nil
}
