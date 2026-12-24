package shard

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// BeginEngineOp keeps the engine open until EndEngineOp.  call EndEngineOp
// once after each successful call or a snapshot install cannot finish.
func (r *Runtime) BeginEngineOp() error {
	// skip retries during a pause so the active count can reach zero.
	// check again after counting the caller in case PauseAndDrainOps
	// already saw zero and started to replace the table.
	counted := r.opPauseCount.Load() == 0
	if counted {
		sim.BuggifyYield("shard.op.before_pin")
		r.opActive.Add(1)
	}
	paused := !counted || r.opPauseCount.Load() > 0
	var err error
	switch {
	case r.closed.Load() || r.closing.Load():
		err = ErrClosed
	case r.needsCatchup.Load() || r.installing.Load():
		err = ErrNeedsCatchup
	case paused || r.wiping.Load():
		err = ErrFenced
	case !r.fenced.Load() && !r.replicaOnly.Load() && r.visibleLSN() < r.unfenceFloor.Load():
		err = ErrFenced
	default:
		return nil
	}
	if counted {
		r.EndEngineOp()
	}
	return err
}

// EndEngineOp releases an engine pin.  the last caller takes applyStateMu
// so PauseAndDrainOps cannot miss the signal between its check and wait.
func (r *Runtime) EndEngineOp() {
	if r.opActive.Add(-1) == 0 && r.opPauseCount.Load() > 0 {
		r.applyStateMu.Lock()
		r.applyCond.Broadcast()
		r.applyStateMu.Unlock()
	}
}

// CheckWriteAdmission performs a lock-free, zero-allocation admission check
// for primary client writes against node disk-full and WAL-pending limits.
// Reads, follower replication, barriers, truncation, snapshot installs,
// checkpoints, and WAL reclamation must never call CheckWriteAdmission.
func (r *Runtime) CheckWriteAdmission() error {
	if (r.diskFull != nil && r.diskFull.Load()) || (r.admissionSrc != nil && r.admissionSrc.DiskFull()) {
		r.admissionRejectedDiskFull.Add(1)
		return errOverloadDiskFull
	}
	maxPending := r.maxWALPendingBytes
	if maxPending <= 0 && r.admissionSrc != nil {
		maxPending = r.admissionSrc.MaxWALPendingBytes()
	}
	if maxPending > 0 {
		var pending int64
		if r.admissionWALPendingFn != nil {
			pending = r.admissionWALPendingFn()
		} else if r.admissionSrc != nil {
			pending = r.admissionSrc.WALPendingBytes()
		} else if r.walPendingSrc != nil {
			pending = r.walPendingSrc.PendingBytes()
		}
		if pending >= maxPending {
			r.admissionRejectedWALPending.Add(1)
			return errOverloadWALPending
		}
	}
	return nil
}

// Stage assigns the WAL record an LSN before the caller adds it to the
// overlay.  the caller owns the engine ordering lock across both operations
// so replay sees the same order.
func (r *Runtime) Stage(payload []byte) (Staged, error) {
	return r.stageWithHook(payload, nil, nil, true)
}

// StageBypassAdmission is like Stage but skips CheckWriteAdmission. It is
// reserved for internal maintenance or cleanup writes that must proceed even
// when client write admission is shedding load.
func (r *Runtime) StageBypassAdmission(payload []byte) (Staged, error) {
	return r.stageWithHook(payload, nil, nil, false)
}

// StageWithHook assigns the WAL record an LSN and invokes onStaged(id) while
// with stageMu still read-locked.  Because Fence, AppendTermBarrier, Truncate,
// AppendShardReset, and RollbackOverlayOrCatchup all acquire stageMu.Lock(),
// none of them can observe or advance past the newly appended LSN until
// onStaged has registered it in engine staging and per-key serialization state.
// a caller that passes onStaged gives payload to the runtime and must not
// change it after the call.  Finish sends that buffer to replication without a
// copy.
func (r *Runtime) StageWithHook(payload []byte, onStaged func(id RecordID) error) (Staged, error) {
	return r.stageWithHook(payload, nil, onStaged, true)
}

// StageWithHookBypassAdmission is like StageWithHook but skips
// CheckWriteAdmission for internal maintenance or cleanup writes that must
// proceed even when client write admission is shedding load.
func (r *Runtime) StageWithHookBypassAdmission(payload []byte, onStaged func(id RecordID) error) (Staged, error) {
	return r.stageWithHook(payload, nil, onStaged, false)
}

// StageWithLSNHook is StageWithHook, or StageWithHookBypassAdmission when
// bypassAdmission is true, that also calls onLSN with a lower bound of the
// LSN before any later LSN exists.  with a WAL onLSN gets the LSN itself under
// the WAL lock.  with no WAL it gets the next LSN before stagedLSN.Add, and a
// concurrent stage can take that LSN first.  onLSN must not block.
func (r *Runtime) StageWithLSNHook(payload []byte, bypassAdmission bool, onLSN func(lsn uint64), onStaged func(id RecordID) error) (Staged, error) {
	return r.stageWithHook(payload, onLSN, onStaged, !bypassAdmission)
}

func (r *Runtime) stageWithHook(payload []byte, onLSN func(lsn uint64), onStaged func(id RecordID) error, checkAdmission bool) (Staged, error) {
	if r.closed.Load() || r.closing.Load() {
		return Staged{}, ErrClosed
	}
	if err := r.UnhealthyError(); err != nil {
		return Staged{}, err
	}

	sim.BuggifyYield("shard.stage.before_wal")

	r.stageMu.RLock()
	if r.closed.Load() || r.closing.Load() {
		r.stageMu.RUnlock()
		return Staged{}, ErrClosed
	}
	if r.fenced.Load() || r.rebuildingFlag.Load() {
		r.stageMu.RUnlock()
		return Staged{}, ErrFenced
	}
	if r.replicaOnly.Load() {
		r.stageMu.RUnlock()
		return Staged{}, ErrNotPrimary
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		r.stageMu.RUnlock()
		return Staged{}, ErrNeedsCatchup
	}
	if r.visibleLSN() < r.unfenceFloor.Load() {
		r.stageMu.RUnlock()
		return Staged{}, ErrFenced
	}
	stageLocked := true
	defer func() {
		if stageLocked {
			r.stageMu.RUnlock()
		}
	}()
	if err := r.UnhealthyError(); err != nil {
		stageLocked = false
		r.stageMu.RUnlock()
		return Staged{}, err
	}
	// Check write admission only after confirming primary ownership, fence
	// state, and health under stageMu.RLock so demoted or fenced shards never
	// mask ErrNotPrimary/ErrFenced behind OverloadDiskFull.
	if checkAdmission {
		if err := r.CheckWriteAdmission(); err != nil {
			stageLocked = false
			r.stageMu.RUnlock()
			return Staged{}, err
		}
	}

	gen := r.stageGen.Load()
	resetGen := r.resetGen.Load()
	term := r.term.Load()

	if r.wal == nil {
		if onLSN != nil {
			onLSN(r.stagedLSN.Load() + 1)
		}
		lsn := r.stagedLSN.Add(1)
		id := RecordID{Term: term, LSN: lsn, StageGen: gen}
		if onStaged != nil {
			sim.BuggifyYield("shard.stage.before_hook")
			if hookErr := onStaged(id); hookErr != nil {
				stageLocked = false
				r.stageMu.RUnlock()
				return Staged{}, hookErr
			}
		}
		// without a WAL, D is the last LSN with a record.  a failed hook
		// leaves no record, so D stays below its LSN and Fence does not
		// report an LSN that no peer can receive.
		r.advanceWALLastLSN(lsn)
		stageLocked = false
		r.stageMu.RUnlock()
		recPayload := payload
		if onStaged == nil {
			recPayload = bytes.Clone(payload)
		}
		rec := wal.Record{
			Type:    r.recordType,
			ShardID: r.shardID,
			Term:    term,
			LSN:     lsn,
			Payload: recPayload,
		}
		r.markDirty()
		r.emitTrace("shard.stage.after_wal", "PrimaryFinishStage", id, nil)
		return Staged{
			ID:          id,
			ResetGen:    resetGen,
			Record:      rec,
			ownsPayload: true,
		}, nil
	}

	forceSync := r.walCoord == nil || r.walCoord.IsAutoSync(r.shardID) || !r.hasHook.Load() || r.hookDetaching.Load()
	// a replication hook calls waitLocal and then publishes the commit.  a
	// buffered append makes waitLocal return before the record is in the WAL
	// file, the commit stays below the record, and Finish does not return.
	if r.walCoord == nil && r.wal.WALDelay() > 0 && !r.autoPersistInWAL && !r.hasHook.Load() && !r.hookDetaching.Load() {
		forceSync = false
	}
	// the WAL copies the payload during append.  a caller of Stage keeps its
	// buffer until Finish copies the record for replication.
	rec := wal.Record{
		Type:    r.recordType,
		ShardID: r.shardID,
		Term:    term,
		Payload: payload,
	}
	var (
		sa  wal.StagedAppend
		err error
	)
	autoCommit := r.autoPersistInWAL && !r.commitTracking.Load() && !r.hasHook.Load() && !r.hookDetaching.Load()
	sa, err = r.wal.AppendStagedWithLSNHook(rec, forceSync, autoCommit, onLSN)
	if err != nil {
		stageLocked = false
		r.stageMu.RUnlock()
		if Classify(err) == ClassFatalStorage {
			r.latchHealthErr(err)
		}
		return Staged{}, err
	}

	rec.LSN = sa.LSN
	rec.Term = sa.Term
	rec.PrefixHash = sa.PrefixHash
	id := RecordID{
		Term:     rec.Term,
		LSN:      sa.LSN,
		StageGen: gen,
	}
	r.advanceWALLastLSN(sa.LSN)
	if onStaged != nil {
		sim.BuggifyYield("shard.stage.before_hook")
		if hookErr := onStaged(id); hookErr != nil {
			stageLocked = false
			r.stageMu.RUnlock()
			if !errors.Is(hookErr, ErrClosed) {
				// Record is already appended to the WAL; failing to register it
				// in engine staging leaves WAL ahead of staging and requires
				// fail-closed catchup.
				r.latchHealthErr(hookErr)
				r.unfenceMu.Lock()
				r.latchNeedsCatchupAndFenceLocked()
				r.unfenceMu.Unlock()
				r.broadcastCommitWaiters()
				r.broadcastApplyWaiters()
			}
			return Staged{}, hookErr
		}
	}
	stageLocked = false
	r.stageMu.RUnlock()

	r.markDirty()
	r.emitTrace("shard.stage.after_wal", "PrimaryFinishStage", id, nil)
	return Staged{
		ID:          id,
		ResetGen:    resetGen,
		Append:      sa,
		Record:      rec,
		ownsPayload: onStaged != nil,
	}, nil
}

func (r *Runtime) isStagedStale(id RecordID) bool {
	return r.stageGen.Load() != id.StageGen || r.term.Load() != id.Term
}

func (r *Runtime) finishOutcomeKnown(s Staged) (bool, error) {
	known, outErr := r.finishOutcomeKnownUnchecked(s)
	if !known {
		return false, nil
	}
	if r.closed.Load() || r.closing.Load() || r.needsCatchup.Load() || r.installing.Load() {
		return false, nil
	}
	if r.resetGen.Load() != s.ResetGen || r.term.Load() != s.ID.Term {
		return false, nil
	}
	return true, outErr
}

func (r *Runtime) finishOutcomeKnownUnchecked(s Staged) (bool, error) {
	if r.closed.Load() || r.closing.Load() || r.needsCatchup.Load() || r.installing.Load() {
		return false, nil
	}
	if r.resetGen.Load() != s.ResetGen || r.term.Load() != s.ID.Term {
		return false, nil
	}
	if r.visibilityMode == VisibilityPrimaryPreCommit {
		if r.UnhealthyError() != nil {
			return false, nil
		}
		if r.committedLSN.Load() < s.ID.LSN {
			return false, nil
		}
		return true, nil
	}
	if r.committedLSN.Load() < s.ID.LSN || r.visibleLSN() < s.ID.LSN {
		return false, nil
	}
	delivered, outErr, pinned := r.outcomeForPinned(s)
	if !pinned || !delivered {
		return false, nil
	}
	return true, outErr
}

func (r *Runtime) finishWaitLocal(s Staged) error {
	if r.wal == nil {
		return nil
	}
	sim.BuggifyYield("shard.finish.before_durability")
	// DurableLSN takes the WAL lock, and only the trace and the crash point use
	// it here.  a buffered primary reads it only with a trace sink, so its
	// writes to different runs do not wait for each other behind WAL appends.
	observed := r.getTraceSink() != nil || sim.BuggifyEnabled() || !r.isBufferedPrimaryWAL()
	var beforeD uint64
	if observed {
		beforeD = r.DurableLSN()
	}
	err := r.wal.WaitDurable(s.Append)
	if err != nil {
		if Classify(err) == ClassFatalStorage {
			r.latchHealthErr(err)
		}
		return err
	}
	if observed && r.DurableLSN() > beforeD {
		r.emitTrace("shard.finish.after_local_fsync", "PrimaryLocalFsync", s.ID, nil)
	}
	return nil
}

// Finish waits for a committed result that later reads can see.  a failure
// after Stage can leave the record in the WAL, so ErrMutationOutcomeUnknown
// does not mean the write was discarded.
func (r *Runtime) Finish(ctx context.Context, s Staged) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.ID.Valid() {
		return nil
	}

	if r.closed.Load() || r.closing.Load() {
		return wrapOutcomeUnknown(ErrClosed)
	}
	if r.fenced.Load() || r.isStagedStale(s.ID) {
		if known, outErr := r.finishOutcomeKnown(s); known {
			return outErr
		}
		return wrapOutcomeUnknown(ErrFenced)
	}
	// Do not bail out on ctx.Err() before handing the staged record to the
	// replication hook or tail publisher.  the record already occupies s.ID.LSN
	// in the WAL; skipping handoff leaves a gap in Tail and stalls unrelated
	// writes buffered behind it.

	var (
		clonedRec wal.Record
		cloned    bool
	)

	hook := r.getReplicationHook()
	if hook != nil {
		clonedRec = s.Record
		if !s.ownsPayload {
			clonedRec.Payload = bytes.Clone(s.Record.Payload)
		}
		cloned = true
		if lsh, ok := hook.(LocalSyncReplicationHook); ok {
			// the wait closure copies only s.ID and s.Append.  a closure over
			// all of s moves s to the heap on every Finish call.
			id, sa := s.ID, s.Append
			if err := lsh.OnMutationWithLocalSync(ctx, clonedRec, func() error {
				return r.finishWaitLocal(Staged{
					ID:     id,
					Append: sa,
				})
			}); err != nil {
				if known, outErr := r.finishOutcomeKnown(s); known {
					return outErr
				}
				return wrapOutcomeUnknown(err)
			}
		} else {
			if err := r.finishWaitLocal(s); err != nil {
				if known, outErr := r.finishOutcomeKnown(s); known {
					return outErr
				}
				return wrapOutcomeUnknown(err)
			}
			if err := hook.OnMutation(ctx, clonedRec); err != nil {
				if known, outErr := r.finishOutcomeKnown(s); known {
					return outErr
				}
				return wrapOutcomeUnknown(err)
			}
		}
	} else {
		if err := r.finishWaitLocal(s); err != nil {
			if known, outErr := r.finishOutcomeKnown(s); known {
				return outErr
			}
			return wrapOutcomeUnknown(err)
		}
	}

	if tail := r.getTail(); tail != nil {
		if !cloned {
			clonedRec = s.Record
			if !s.ownsPayload {
				clonedRec.Payload = bytes.Clone(s.Record.Payload)
			}
		}
		tail.Publish(clonedRec)
	}

	if r.closed.Load() || r.closing.Load() {
		return wrapOutcomeUnknown(ErrClosed)
	}
	if r.isStagedStale(s.ID) {
		if known, outErr := r.finishOutcomeKnown(s); known {
			return outErr
		}
		return wrapOutcomeUnknown(ErrFenced)
	}
	if err := ctx.Err(); err != nil {
		if known, outErr := r.finishOutcomeKnown(s); known {
			return outErr
		}
		if !r.commitTracking.Load() {
			// The record is already durable in the local WAL for this standalone
			// shard. Advance the commit watermark and wake the applier before
			// returning so the record cannot remain stranded uncommitted forever.
			_ = r.finishCommitPrimary(s)
		}
		return wrapOutcomeUnknown(contextCauseOrErr(ctx))
	}

	if !r.commitTracking.Load() {
		if err := r.finishCommitPrimary(s); err != nil {
			if known, outErr := r.finishOutcomeKnown(s); known {
				return outErr
			}
			return wrapOutcomeUnknown(err)
		}
	} else {
		needWaitCommit := r.visibilityMode != VisibilityPrimaryPreCommit ||
			hook == nil ||
			r.hookDetaching.Load() ||
			!r.hasHook.Load() ||
			r.getReplicationHook() == nil ||
			r.getReadCommitWaiter() != nil ||
			r.walCoord != nil ||
			(r.wal != nil && r.DurableLSN() < s.ID.LSN)
		if needWaitCommit {
			if r.visibilityMode == VisibilityPrimaryPreCommit && r.committedLSN.Load() < s.ID.LSN &&
				(r.hookDetaching.Load() || !r.hasHook.Load() || r.getReplicationHook() == nil) {
				if known, outErr := r.finishOutcomeKnown(s); known {
					return outErr
				}
				return wrapOutcomeUnknown(ErrFenced)
			}
			if err := r.waitCommittedWithResetGen(ctx, s.ID.LSN, true, s.ID.StageGen, s.ID.Term, true, s.ResetGen); err != nil {
				if known, outErr := r.finishOutcomeKnown(s); known {
					return outErr
				}
				return wrapOutcomeUnknown(err)
			}
		} else if c := r.committedLSN.Load(); c < s.ID.LSN {
			// the replication hook must publish the commit before it returns
			// nil.  an ack here reports a write that a new primary can discard.
			if known, outErr := r.finishOutcomeKnown(s); known {
				return outErr
			}
			return wrapOutcomeUnknown(fmt.Errorf("statestore/shard: shard %d replication hook returned before commit of lsn %d (commit %d)", r.shardID, s.ID.LSN, c))
		}
	}

	if err := r.waitVisible(ctx, s.ID, s.ResetGen); err != nil {
		if known, outErr := r.finishOutcomeKnown(s); known {
			return outErr
		}
		return wrapOutcomeUnknown(err)
	}

	if r.isStagedStale(s.ID) {
		if known, outErr := r.finishOutcomeKnown(s); known {
			return outErr
		}
		return wrapOutcomeUnknown(ErrFenced)
	}

	var deterministicErr error
	if r.visibilityMode != VisibilityPrimaryPreCommit {
		delivered, outErr, pinned := r.outcomeForPinned(s)
		if !pinned {
			if r.closed.Load() || r.closing.Load() {
				return wrapOutcomeUnknown(ErrClosed)
			}
			if r.needsCatchup.Load() || r.installing.Load() {
				return wrapOutcomeUnknown(ErrNeedsCatchup)
			}
			return wrapOutcomeUnknown(ErrFenced)
		}
		if !delivered {
			return wrapOutcomeUnknown(fmt.Errorf("statestore/shard: outcome not delivered for %s", s.ID))
		}
		deterministicErr = outErr
	}

	sim.BuggifyYield("shard.finish.before_ack")
	r.emitTrace("shard.finish.ack", "PrimaryAckWrite", s.ID, nil)
	r.maybeNotifyStagingPressure()
	return deterministicErr
}

func (r *Runtime) finishCommitPrimary(s Staged) error {
	sim.BuggifyYield("shard.finish.before_commit")

	// lock stageMu across the check and commit.  otherwise an old Finish can
	// commit a replacement record at the same LSN after truncation.
	if err := r.advanceCommitGuarded(s.ID.LSN, true, true, s.ID.StageGen, s.ID.Term); err != nil {
		return err
	}

	needPersist := !r.externalCommitPersist && (r.autoPersist || r.applyNeedsPersistedCommit)
	if !needPersist {
		return nil
	}

	r.stageMu.RLock()
	if r.closed.Load() || r.closing.Load() {
		r.stageMu.RUnlock()
		return ErrClosed
	}
	if r.fenced.Load() || r.replicaOnly.Load() || r.stageGen.Load() != s.ID.StageGen || r.term.Load() != s.ID.Term {
		r.stageMu.RUnlock()
		return ErrFenced
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		r.stageMu.RUnlock()
		return ErrNeedsCatchup
	}

	persistTarget := min(s.ID.LSN, r.committedLSN.Load(), r.DurableLSN())
	if persistTarget == 0 {
		r.stageMu.RUnlock()
		return nil
	}
	var persisted uint64
	if r.wal != nil {
		if err := r.wal.PersistCommittedLSN(r.shardID, persistTarget); err != nil {
			r.stageMu.RUnlock()
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			return err
		}
		persisted = min(r.wal.PersistedCommittedLSN(r.shardID), r.committedLSN.Load(), r.DurableLSN())
	} else {
		persisted = persistTarget
	}
	if persisted > 0 {
		r.advancePersistedLSN(persisted)
	}
	r.stageMu.RUnlock()

	if r.setPersistedCommitLSNPinned(persisted, s.ID.StageGen, s.ResetGen) {
		r.emitTrace("shard.finish.persisted", "PersistCommit", s.ID, map[string]any{"persistedLSN": persisted})
		if r.applyNeedsPersistedCommit && r.canBackgroundApply() {
			r.WakeApplier()
		}
	}

	return nil
}

// applyPausedSince reports whether a pause could have stopped an apply step
// that began after the caller read seq.  the record is committed, so the caller
// must try again when the pause ends.
func (r *Runtime) applyPausedSince(seq uint64) bool {
	// PauseAndDrainApply sets applyPaused before it changes applyPauseSeq, so
	// the reads must be in this order.
	if r.applyPaused.Load() > 0 {
		return true
	}
	r.applyStateMu.Lock()
	defer r.applyStateMu.Unlock()
	return r.applyPauseSeq != seq
}

func (r *Runtime) waitVisible(ctx context.Context, id RecordID, startResetGen uint64) error {
	if r.visibilityMode == VisibilityCommitOverlay {
		return nil
	}
	if r.visibilityMode == VisibilityPrimaryPreCommit {
		if r.closed.Load() || r.closing.Load() {
			return ErrClosed
		}
		if err := r.UnhealthyError(); err != nil {
			return err
		}
		if r.needsCatchup.Load() || r.installing.Load() {
			return ErrNeedsCatchup
		}
		if r.fenced.Load() || r.resetGen.Load() != startResetGen || r.term.Load() != id.Term {
			return ErrFenced
		}
		return nil
	}
	// without a worker, the caller must apply the record before it can return
	// a visible result.
	if r.disableBackgroundApplier {
		for r.appliedLSN.Load() < id.LSN {
			if err := r.UnhealthyError(); err != nil {
				return err
			}
			if r.closed.Load() || r.closing.Load() {
				return ErrClosed
			}
			if r.needsCatchup.Load() || r.installing.Load() {
				return ErrNeedsCatchup
			}
			if r.resetGen.Load() != startResetGen || r.term.Load() != id.Term {
				return ErrFenced
			}
			if err := ctx.Err(); err != nil {
				return contextCauseOrErr(ctx)
			}
			r.applyStateMu.Lock()
			for r.applyPauseCount > 0 && !r.closed.Load() && !r.closing.Load() && !r.needsCatchup.Load() && !r.installing.Load() {
				r.applyCond.Wait()
			}
			pauseSeq := r.applyPauseSeq
			r.applyStateMu.Unlock()
			if r.appliedLSN.Load() >= id.LSN {
				return nil
			}
			if err := r.UnhealthyError(); err != nil {
				return err
			}
			if r.closed.Load() || r.closing.Load() {
				return ErrClosed
			}
			if r.needsCatchup.Load() || r.installing.Load() {
				return ErrNeedsCatchup
			}
			if r.resetGen.Load() != startResetGen || r.term.Load() != id.Term {
				return ErrFenced
			}
			progressed, needRetry, err := r.StepApplyUpToWithGen(ctx, id.LSN, startResetGen)
			if err != nil {
				return err
			}
			if r.appliedLSN.Load() >= id.LSN {
				return nil
			}
			if !needRetry && !progressed && r.applyPausedSince(pauseSeq) {
				continue
			}
			if needRetry || !progressed {
				return ErrMutationOutcomeUnknown
			}
		}
		return nil
	}

	for {
		if r.appliedLSN.Load() >= id.LSN {
			return nil
		}
		// register before re-checking appliedLSN and runtime state so
		// notifyApplyWaiters / broadcastApplyWaiters cannot miss this waiter.
		w := r.registerApplyWaiter(id.LSN)

		if r.appliedLSN.Load() >= id.LSN {
			r.unregisterApplyWaiter(w, false)
			return nil
		}
		if err := r.UnhealthyError(); err != nil {
			r.unregisterApplyWaiter(w, false)
			return err
		}
		if r.closed.Load() || r.closing.Load() {
			r.unregisterApplyWaiter(w, false)
			return ErrClosed
		}
		if r.needsCatchup.Load() || r.installing.Load() {
			r.unregisterApplyWaiter(w, false)
			return ErrNeedsCatchup
		}
		if r.resetGen.Load() != startResetGen || r.term.Load() != id.Term {
			r.unregisterApplyWaiter(w, false)
			return ErrFenced
		}

		if !r.applyRunningAtomic.Load() {
			r.applyStateMu.Lock()
			applyRunning := r.applyRunning
			lastApplyErr := r.applyLastErr
			lastApplyStalled := r.applyLastStalled
			applyNeedRetry := r.applyNeedRetry
			applyWaitingOnStage := r.applyWaitingOnStage
			r.applyStateMu.Unlock()
			if !applyRunning && lastApplyErr != nil && r.appliedLSN.Load() < id.LSN {
				if lastApplyStalled || ClassifyEngineOp(r.engine, lastApplyErr) != ClassTransient {
					r.unregisterApplyWaiter(w, false)
					return lastApplyErr
				}
			}

			// a wake cancels the retry timer.  wake only an idle worker so
			// waiting callers cannot bypass the retry delay.
			if !applyRunning && !applyNeedRetry && !applyWaitingOnStage && (lastApplyErr == nil || ClassifyEngineOp(r.engine, lastApplyErr) == ClassTransient) {
				r.WakeApplier()
			}
		}

		select {
		case <-w.ch:
			r.unregisterApplyWaiter(w, true)
		case <-ctx.Done():
			r.unregisterApplyWaiter(w, false)
			return contextCauseOrErr(ctx)
		}
	}
}

// WaitCommitted waits for a commit or returns an error if the shard closes,
// fences, truncates/resets, or the context ends. Unlike primary Finish/read
// waiters, WaitCommitted tracks resetGen rather than term so follower term
// advances without truncation do not spuriously fail with ErrFenced.
func (r *Runtime) WaitCommitted(ctx context.Context, lsn uint64) error {
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if lsn == 0 || r.committedLSN.Load() >= lsn {
		return nil
	}
	return r.waitCommittedWithResetGen(ctx, lsn, false, 0, 0, true, r.resetGen.Load())
}

// WaitCommittedSinceReset waits like WaitCommitted with a resetGen that the
// caller read before it chose lsn.  a truncate or reset after that read returns
// ErrFenced, because lsn can name a record that the truncate removed.
func (r *Runtime) WaitCommittedSinceReset(ctx context.Context, lsn, resetGen uint64) error {
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	return r.waitCommittedWithResetGen(ctx, lsn, false, 0, 0, true, resetGen)
}

// WaitReadVisible confirms a read-only fast path against the installed
// ReadCommitWaiter and runtime role/term state. Even when lsn is already
// committed locally, an installed ReadCommitWaiter is consulted so a
// partitioned old primary cannot serve stale committed data after leadership
// loss.
func (r *Runtime) WaitReadVisible(ctx context.Context, lsn uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if err := r.UnhealthyError(); err != nil {
		return err
	}
	if r.fenced.Load() || r.replicaOnly.Load() || r.wiping.Load() {
		return ErrFenced
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		return ErrNeedsCatchup
	}
	startTerm := r.term.Load()
	startStageGen := r.stageGen.Load()
	if waiter := r.getReadCommitWaiter(); waiter != nil {
		if err := waiter.WaitCommitted(ctx, lsn); err != nil {
			if r.closed.Load() || r.closing.Load() {
				return ErrClosed
			}
			if r.fenced.Load() || r.replicaOnly.Load() || r.wiping.Load() ||
				r.term.Load() != startTerm || r.stageGen.Load() != startStageGen {
				return ErrFenced
			}
			return err
		}
	}
	if lsn > r.committedLSN.Load() {
		if err := r.waitCommittedWithGen(ctx, lsn, true, startStageGen, startTerm); err != nil {
			return err
		}
	}
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if err := r.UnhealthyError(); err != nil {
		return err
	}
	if r.fenced.Load() || r.replicaOnly.Load() || r.wiping.Load() ||
		r.term.Load() != startTerm || r.stageGen.Load() != startStageGen {
		return ErrFenced
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		return ErrNeedsCatchup
	}
	return nil
}

func (r *Runtime) waitCommittedWithGen(ctx context.Context, lsn uint64, checkGen bool, expectedGen, expectedTerm uint64) error {
	return r.waitCommittedWithResetGen(ctx, lsn, checkGen, expectedGen, expectedTerm, true, r.resetGen.Load())
}

func (r *Runtime) waitCommittedWithResetGen(ctx context.Context, lsn uint64, checkGen bool, expectedGen, expectedTerm uint64, checkResetGen bool, expectedResetGen uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	resetStale := func() bool {
		return checkResetGen && r.resetGen.Load() != expectedResetGen
	}
	genStale := func() bool {
		return checkGen && (r.stageGen.Load() != expectedGen || r.term.Load() != expectedTerm)
	}
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if resetStale() {
		return ErrFenced
	}
	if lsn == 0 || r.committedLSN.Load() >= lsn {
		if resetStale() || genStale() {
			return ErrFenced
		}
		return nil
	}
	if genStale() || r.fenced.Load() {
		return ErrFenced
	}
	if waiter := r.getReadCommitWaiter(); waiter != nil {
		if err := r.UnhealthyError(); err != nil {
			return err
		}
		if err := waiter.WaitCommitted(ctx, lsn); err != nil {
			if !resetStale() && !genStale() && r.committedLSN.Load() >= lsn {
				return nil
			}
			if resetStale() || genStale() {
				return ErrFenced
			}
			return err
		}
		if resetStale() || genStale() {
			return ErrFenced
		}
		if r.committedLSN.Load() < lsn {
			if err := r.advanceCommitGuardedFull(lsn, false, checkGen, expectedGen, expectedTerm, checkResetGen, expectedResetGen, false); err != nil {
				return err
			}
		}
		if resetStale() || genStale() {
			return ErrFenced
		}
		if r.committedLSN.Load() < lsn {
			if r.closed.Load() || r.closing.Load() {
				return ErrClosed
			}
			if r.needsCatchup.Load() || r.installing.Load() {
				return ErrNeedsCatchup
			}
			return ErrFenced
		}
		return nil
	}

	for {
		healthCh := r.HealthCh()
		r.commitWaitMu.Lock()
		if r.closed.Load() || r.closing.Load() {
			r.commitWaitMu.Unlock()
			return ErrClosed
		}
		if resetStale() {
			r.commitWaitMu.Unlock()
			return ErrFenced
		}
		if r.committedLSN.Load() >= lsn && !genStale() {
			r.commitWaitMu.Unlock()
			return nil
		}
		if genStale() || r.fenced.Load() {
			r.commitWaitMu.Unlock()
			return ErrFenced
		}
		ch := r.commitWaitCh
		r.commitWaitTaken.Store(true)
		r.commitWaitMu.Unlock()

		// Re-check after setting commitWaitTaken so broadcastCommitWaiters'
		// lock-free fast path cannot miss this waiter (Dekker ordering).
		if r.closed.Load() || r.closing.Load() {
			return ErrClosed
		}
		if resetStale() {
			return ErrFenced
		}
		if r.committedLSN.Load() >= lsn && !genStale() {
			return nil
		}
		if genStale() || r.fenced.Load() {
			return ErrFenced
		}

		if healthErr := r.UnhealthyError(); healthErr != nil {
			return healthErr
		}

		select {
		case <-ch:
		case <-healthCh:
		case <-ctx.Done():
			return contextCauseOrErr(ctx)
		}
	}
}

func (r *Runtime) canBackgroundApply() bool {
	if r.externalCommitPersist {
		return false
	}
	return r.appliedLSN.Load() < r.committedLSN.Load() || r.applyStalled.Load()
}

// SetCommittedLSN publishes a commit without waiting for engine writes.  the
// replicator owns its lock until this call returns.
func (r *Runtime) SetCommittedLSN(lsn uint64) {
	if lsn == 0 || r.closed.Load() || r.closing.Load() {
		return
	}
	if lsn <= r.committedLSN.Load() {
		if r.canBackgroundApply() {
			r.WakeApplier()
		}
		return
	}
	r.AdvanceCommit(lsn)
}

// AdvanceCommit limits a follower to its verified durable prefix.  a buffered
// primary can commit through the staged LSN, but the local WAL can record only
// the part already synced.
func (r *Runtime) AdvanceCommit(verifiedCommitLSN uint64) {
	_ = r.advanceCommitGuarded(verifiedCommitLSN, false, false, 0, 0)
}

func (r *Runtime) advanceCommitGuarded(verifiedCommitLSN uint64, requireOpenPrimary, checkGen bool, expectedStageGen, expectedTerm uint64) error {
	return r.advanceCommitGuardedFull(verifiedCommitLSN, requireOpenPrimary, checkGen, expectedStageGen, expectedTerm, false, 0, false)
}

func (r *Runtime) advanceCommitGuardedFollower(verifiedCommitLSN, expectedResetGen, expectedStageGen uint64, wasFollower bool) error {
	return r.advanceCommitGuardedFull(verifiedCommitLSN, false, true, expectedStageGen, 0, true, expectedResetGen, wasFollower)
}

func (r *Runtime) advanceCommitGuardedFull(
	verifiedCommitLSN uint64,
	requireOpenPrimary, checkGen bool,
	expectedStageGen, expectedTerm uint64,
	checkResetGen bool,
	expectedResetGen uint64,
	requireNotPromoted bool,
) error {
	if verifiedCommitLSN == 0 {
		return nil
	}
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	sim.BuggifyYield("shard.commit.before_publish")

	r.stageMu.RLock()
	stageLocked := true
	defer func() {
		if stageLocked {
			r.stageMu.RUnlock()
		}
	}()
	if r.closed.Load() || r.closing.Load() {
		stageLocked = false
		r.stageMu.RUnlock()
		return ErrClosed
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		stageLocked = false
		r.stageMu.RUnlock()
		return ErrNeedsCatchup
	}
	if requireOpenPrimary && (r.fenced.Load() || r.replicaOnly.Load()) {
		stageLocked = false
		r.stageMu.RUnlock()
		return ErrFenced
	}
	if requireNotPromoted && !r.replicaOnly.Load() && !r.fenced.Load() {
		stageLocked = false
		r.stageMu.RUnlock()
		return ErrFenced
	}
	if checkGen && (r.stageGen.Load() != expectedStageGen || (expectedTerm > 0 && r.term.Load() != expectedTerm)) {
		stageLocked = false
		r.stageMu.RUnlock()
		return ErrFenced
	}
	if checkResetGen && r.resetGen.Load() != expectedResetGen {
		stageLocked = false
		r.stageMu.RUnlock()
		return ErrFenced
	}

	// DurableLSN and StagedLSN take the WAL lock.  a buffered primary commits
	// through its staged LSN, and r.stagedLSN gives that bound without the
	// lock.  a WAL lock read on every write makes writes to different runs
	// wait for each other behind WAL appends.
	target := verifiedCommitLSN
	var (
		durable     uint64
		durableRead bool
	)
	buffered := r.isBufferedPrimaryWAL() && !r.hookDetaching.Load() && !r.walDelayDropping.Load()
	if !buffered || target > r.stagedLSN.Load() {
		durable, durableRead = r.DurableLSN(), true
		capLSN := durable
		if buffered {
			capLSN = max(capLSN, r.StagedLSN())
		}
		target = min(target, capLSN)
	}
	// Never publish a commit watermark past records that StageReplicated has
	// appended to the WAL but not yet inserted into engine staging.
	if floor := r.followerStageFloorLSN.Load(); target > floor {
		target = floor
	}
	// Re-check shutdown/catchup after reading followerStageFloorLSN so a
	// post-WAL staging failure that latched needsCatchup concurrently is
	// always observed before publishing C.
	if r.closed.Load() || r.closing.Load() {
		stageLocked = false
		r.stageMu.RUnlock()
		return ErrClosed
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		stageLocked = false
		r.stageMu.RUnlock()
		return ErrNeedsCatchup
	}

	raised := false
	if target > r.committedLSN.Load() {
		r.engine.Staging().AdvanceCommit(target)
		r.advanceQuorumLSN(target)
		raised = r.advanceCommittedLSN(target)
		if r.wal != nil && (r.commitTracking.Load() || (r.autoPersist && !r.allowPrimaryApplyBeforeCommit)) {
			if !durableRead {
				durable = r.DurableLSN()
			}
			if recTarget := min(target, durable); recTarget > 0 {
				r.wal.RecordCommittedLSN(r.shardID, recTarget)
			}
		}
		if raised {
			r.markDirty()
		}
	}
	stageLocked = false
	r.stageMu.RUnlock()

	if raised {
		action := "PrimaryPublishStoreCommit"
		if r.replicaOnly.Load() {
			action = "FollowerAdvanceCommit"
		}
		r.emitTrace("shard.commit.after_publish", action, RecordID{Term: r.term.Load(), LSN: target, StageGen: r.stageGen.Load()}, nil)
		r.assertLSNOrder()
	}

	if r.canBackgroundApply() {
		r.WakeApplier()
	}
	if raised {
		r.broadcastCommitWaiters()
	}
	r.maybeNotifyStagingPressure()
	return nil
}

// PersistCommit saves the commit point through the last locally durable
// record.  the engine uses that limit for writes outside the WAL.
func (r *Runtime) PersistCommit(lsn uint64) error {
	return r.persistCommit(lsn, true)
}

// PersistCommitAndApply saves the commit point and applies records until it
// reaches that point or cannot make progress.  a caller that needs a specific
// LSN must check AppliedLSN.
func (r *Runtime) PersistCommitAndApply(ctx context.Context, lsn uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := r.persistCommit(lsn, false); err != nil {
		return err
	}
	target := min(lsn, r.committedLSN.Load(), r.PersistedCommittedLSN())
	if target == 0 {
		return nil
	}
	for r.appliedLSN.Load() < target {
		progressed, needRetry, err := r.StepApplyUpTo(ctx, target)
		if err != nil {
			return err
		}
		if needRetry || !progressed {
			return nil
		}
	}
	return nil
}

func (r *Runtime) persistCommit(lsn uint64, wakeApplier bool) error {
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		return ErrNeedsCatchup
	}
	if err := r.UnhealthyError(); err != nil {
		return err
	}
	if lsn == 0 || r.resetting.Load() {
		return nil
	}

	sim.BuggifyYield("shard.persist_commit.before_wal")

	r.stageMu.RLock()
	if r.closed.Load() || r.closing.Load() {
		r.stageMu.RUnlock()
		return ErrClosed
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		r.stageMu.RUnlock()
		return ErrNeedsCatchup
	}
	if err := r.UnhealthyError(); err != nil {
		r.stageMu.RUnlock()
		return err
	}
	if r.resetting.Load() {
		r.stageMu.RUnlock()
		return nil
	}
	snapStageGen := r.stageGen.Load()
	snapResetGen := r.resetGen.Load()
	target := min(lsn, r.committedLSN.Load(), r.DurableLSN())
	if target == 0 {
		r.stageMu.RUnlock()
		return nil
	}

	persisted := target
	if r.wal != nil {
		r.recordDurableCommitInWAL()
		if r.externalCommitPersist {
			// a batch on the same WAL can save this commit point.
			// wait for its sync to avoid a second sync of wal.ckpt.
			r.wal.WaitForCommitBatch(r.shardID, target)
		}
		if err := r.wal.PersistCommittedLSN(r.shardID, target); err != nil {
			r.stageMu.RUnlock()
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			return err
		}
		persisted = min(r.wal.PersistedCommittedLSN(r.shardID), r.committedLSN.Load(), r.DurableLSN())
	}
	r.advancePersistedLSN(persisted)
	r.stageMu.RUnlock()
	r.assertLSNOrder()

	// the queue can take cold storage locks in
	// SetPersistedCommitLSN.  release stageMu first, pin the engine/staging
	// against concurrent Close/Wipe/Reset/Truncate, and re-verify generations.
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		return ErrNeedsCatchup
	}
	if !r.setPersistedCommitLSNPinned(persisted, snapStageGen, snapResetGen) {
		if r.closed.Load() || r.closing.Load() {
			return ErrClosed
		}
		if r.needsCatchup.Load() || r.installing.Load() {
			return ErrNeedsCatchup
		}
		return nil
	}
	r.emitTrace("shard.persist_commit.after_wal", "PersistCommit", RecordID{Term: r.term.Load(), LSN: persisted, StageGen: snapStageGen}, nil)

	if wakeApplier && r.applyNeedsPersistedCommit && r.appliedLSN.Load() < persisted {
		r.WakeApplier()
	}
	return nil
}

// FlushWAL syncs buffered records so the shard can leave buffered mode.
func (r *Runtime) FlushWAL() error {
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if r.wal == nil {
		return nil
	}
	err := r.wal.Flush()
	if err != nil {
		if Classify(err) == ClassFatalStorage {
			r.latchHealthErr(err)
		}
		return err
	}
	r.stageMu.RLock()
	r.recordDurableCommitInWAL()
	r.stageMu.RUnlock()
	return nil
}
