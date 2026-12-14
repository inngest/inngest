package shard

import (
	"fmt"
	"log/slog"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// AppendReplicated checks the batch against the engine budget before writing
// it to the WAL.  the caller advances commit separately because only the
// follower knows which prefix the leader verified.
func (r *Runtime) AppendReplicated(recs []wal.Record) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if err := r.UnhealthyError(); err != nil {
		return err
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		return ErrNeedsCatchup
	}
	if len(recs) == 0 {
		return nil
	}

	var (
		hasControlResetOrTrunc bool
		itemsBuf               [32]AdmitItem
		items                  = itemsBuf[:0]
		minTruncFloor          = r.minNonTruncatableLSN()
	)
	for i := range recs {
		rec := &recs[i]
		if rec.ShardID != r.shardID {
			continue
		}
		switch rec.Type {
		case wal.RecShardReset:
			hasControlResetOrTrunc = true
			minTruncFloor = min(minTruncFloor, rec.LSN)
			items = append(items, AdmitItem{
				Kind:      AdmitShardReset,
				LSN:       rec.LSN,
				AnchorLSN: rec.LSN,
			})
		case wal.RecShardTruncate:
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
		}
	}

	if len(items) == 0 {
		return nil
	}

	sim.BuggifyYield("shard.follower.before_admit")

	staging := r.engine.Staging()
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

	if hasControlResetOrTrunc {
		r.PauseAndDrainApply()
		defer r.ResumeApply()
	}

	sim.BuggifyYield("shard.follower.before_wal")

	if err := r.appendReplicatedToWALLocked(recs); err != nil {
		if Classify(err) == ClassFatalStorage {
			r.latchHealthErr(err)
		}
		return err
	}
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	var lastRec wal.Record
	for i := range recs {
		rec := recs[i]
		if rec.ShardID != r.shardID {
			continue
		}
		lastRec = rec
		if rec.Term > r.term.Load() {
			r.term.Store(rec.Term)
		}
		switch rec.Type {
		case wal.RecShardReset:
			// the WAL reset already changed both counters when a WAL is
			// present.
			if r.wal == nil {
				r.resetGen.Add(1)
				r.stageGen.Add(1)
			}
			r.term.Store(rec.Term)
			newK := min(r.checkpointLSN.Load(), rec.LSN)
			newA := min(r.appliedLSN.Load(), rec.LSN)
			newC := min(r.committedLSN.Load(), rec.LSN)
			newP := min(r.PersistedCommittedLSN(), rec.LSN)
			if resetter, ok := staging.(StagingResetter); ok && (rec.LSN == 0 || rec.LSN < r.appliedLSN.Load() || rec.LSN < r.PersistedCommittedLSN()) {
				resetter.Reset(rec.LSN)
			} else {
				staging.Truncate(rec.LSN)
			}
			staging.SetLastLSN(rec.LSN)
			staging.SetPersistedCommitLSN(newP)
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
				r.reclaimFloor.Store(floor)
			}
			r.walLastLSN.Store(rec.LSN)
			r.stagedLSN.Store(rec.LSN)
			if r.unfenceFloor.Load() > rec.LSN {
				r.unfenceFloor.Store(rec.LSN)
			}
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
		case wal.RecShardTruncate:
			r.resetGen.Add(1)
			r.stageGen.Add(1)
			staging.Truncate(rec.LSN)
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
			r.applyStateMu.Lock()
			r.applyLastErr = nil
			r.applyLastIsValidation = false
			r.applyValidationCommittedLSN = 0
			r.applyValidationAppliedLSN = 0
			r.applyValidationResetGen = 0
			r.applyNeedRetry = false
			r.applyLastStalled = false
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
				}
			}
			staging.SetLastLSN(rec.LSN)
			r.advanceWALLastLSN(rec.LSN)
		case r.recordType:
			if err := staging.Add(rec.LSN, rec.Payload); err != nil {
				if ClassifyEngineOp(r.engine, err) == ClassFatalStorage {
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

	r.emitTrace("shard.follower.after_wal", "FollowerAppendReplicated", RecordID{
		Term:     lastRec.Term,
		LSN:      lastRec.LSN,
		StageGen: r.stageGen.Load(),
	}, nil)
	r.markDirty()
	r.assertLSNOrder()
	r.maybeNotifyStagingPressure()
	return nil
}

func (r *Runtime) appendReplicatedToWALLocked(recs []wal.Record) error {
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
			err := r.wal.AppendShardReset(rec.ShardID, rec.Term, rec.LSN, rec.PrefixHash)
			if err == nil {
				newK := min(r.checkpointLSN.Load(), rec.LSN)
				var floor uint64
				if rec.LSN > 0 {
					floor = nextFloorLSN(newK)
				}
				if r.walCoord != nil {
					r.walCoord.ResetShardCheckpoint(r.shardID, floor)
				}
				if r.walRegistered.Load() {
					r.reclaimFloor.Store(floor)
				}
				r.replayStart.Store(r.wal.Checkpoint(r.shardID))
			}
			r.stageMu.Unlock()
			r.broadcastCommitWaiters()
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
	minAllowed := max(
		r.committedLSN.Load(),
		r.PersistedCommittedLSN(),
		r.appliedLSN.Load(),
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

// Truncate discards the uncommitted suffix above anchorLSN while primary
// writes are blocked.  the anchor must cover every change the engine cannot
// undo.  both stageGen and resetGen change because a new record can reuse a
// discarded LSN.
func (r *Runtime) Truncate(anchorTerm, anchorLSN, anchorHash uint64) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	r.PauseAndDrainApply()
	defer r.ResumeApply()

	sim.BuggifyYield("shard.truncate.before_wal")

	r.stageMu.Lock()
	if r.closed.Load() || r.closing.Load() {
		r.stageMu.Unlock()
		return ErrClosed
	}
	if !r.clientWritesBlocked() {
		r.stageMu.Unlock()
		return fmt.Errorf("statestore/shard: shard %d must be fenced or follower before truncate: %w", r.shardID, ErrFenced)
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
	r.stageMu.Unlock()

	r.engine.Staging().Truncate(anchorLSN)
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
	r.applyStateMu.Lock()
	r.applyLastErr = nil
	r.applyLastIsValidation = false
	r.applyValidationCommittedLSN = 0
	r.applyValidationAppliedLSN = 0
	r.applyValidationResetGen = 0
	r.applyNeedRetry = false
	r.applyLastStalled = false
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
		if r.escalating {
			done := r.escalateDone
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
		r.stageGen.Add(1)
		r.stageMu.Unlock()

		r.engine.Staging().SetLastLSN(lsn)
		r.advanceWALLastLSN(lsn)
		r.broadcastCommitWaiters()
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
	for _, rec := range recs {
		if rec.ShardID != r.shardID {
			continue
		}
		if rec.Term > r.term.Load() {
			r.term.Store(rec.Term)
		}
		switch rec.Type {
		case wal.RecShardReset:
			r.resetGen.Add(1)
			r.stageGen.Add(1)
			r.term.Store(rec.Term)
			if resetter, ok := staging.(StagingResetter); ok {
				resetter.Reset(rec.LSN)
			} else {
				staging.Truncate(rec.LSN)
			}
			staging.SetLastLSN(rec.LSN)
			if rec.LSN > 0 {
				staging.AdvanceCommit(rec.LSN)
			}
			r.appliedLSN.Store(rec.LSN)
			r.committedLSN.Store(rec.LSN)
			r.quorumLSN.Store(rec.LSN)
			r.walLastLSN.Store(rec.LSN)
			r.stagedLSN.Store(rec.LSN)
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
		case wal.RecShardTruncate:
			r.resetGen.Add(1)
			r.stageGen.Add(1)
			staging.Truncate(rec.LSN)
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
	return nil
}

// AppendShardReset sets the WAL and engine watermarks to the same snapshot LSN
// so replay starts after the installed records.
func (r *Runtime) AppendShardReset(term, lsn, prefixHash uint64) error {
	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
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
	r.stagedLSN.Store(lsn)
	r.walLastLSN.Store(lsn)
	r.quorumLSN.Store(lsn)
	r.committedLSN.Store(lsn)
	r.persistedLSN.Store(lsn)
	r.appliedLSN.Store(lsn)
	r.checkpointLSN.Store(newK)
	if r.walRegistered.Load() {
		r.reclaimFloor.Store(resetCkpt)
	}
	r.unfenceFloor.Store(lsn)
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
				slog.Warn("shard: write install marker failed during rollback escalation", "shard_id", r.shardID, "err", mErr)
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
	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
	r.assertLSNOrder()
	return nil
}
