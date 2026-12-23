package shard

import (
	"context"
	"errors"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// WakeApplier signals pending work without blocking the replicator.  one wake
// covers all commits the worker finds.
func (r *Runtime) WakeApplier() {
	if r.closed.Load() || r.closing.Load() || r.applyWakeCh == nil {
		return
	}
	select {
	case r.applyWakeCh <- struct{}{}:
	default:
	}
}

// NotifyPersistedCommit gives the engine the latest commit saved in the
// WAL.  pending writes outside the WAL can then resume.
func (r *Runtime) NotifyPersistedCommit() {
	r.stageMu.RLock()
	if r.closed.Load() || r.closing.Load() || r.needsCatchup.Load() || r.installing.Load() || r.resetting.Load() {
		r.stageMu.RUnlock()
		return
	}
	snapStageGen := r.stageGen.Load()
	snapResetGen := r.resetGen.Load()
	var p uint64
	if r.wal != nil {
		durable := r.DurableLSN()
		committed := r.committedLSN.Load()
		if recTarget := min(committed, durable); recTarget > 0 {
			r.wal.RecordCommittedLSN(r.shardID, recTarget)
		}
		p = min(r.wal.PersistedCommittedLSN(r.shardID), committed, durable)
		if p > 0 {
			r.advancePersistedLSN(p)
		}
	}
	r.stageMu.RUnlock()
	if r.setPersistedCommitLSNPinned(p, snapStageGen, snapResetGen) {
		r.assertLSNOrder()
	}
	r.WakeApplier()
}

// syncPersistedCommitFromWAL propagates WAL-piggybacked persisted commit
// watermarks into engine staging and runtime with zero disk I/O so engines
// with ApplyNeedsPersistedCommit=false (e.g. queue followers with background
// async cold spilling) keep their persistedCommitLSN barrier fresh between
// periodic commit-persister ticks.
//
// When noDrain is true (used on the follower AppendReplicated ACK path), only
// Staging implementations providing StagingPersistedCommitNoDrainer are updated
// so latency-critical replication ACKs never block on synchronous cold I/O.
//
// Caller precondition: must hold Runtime.applyMu (e.g. AppendReplicated) OR
// run while Runtime.applyInFlight > 0 (e.g. runApplyLoop) so concurrent
// WipeForInstall / ResetFromSnapshot cannot swap out the engine mid-call.
func (r *Runtime) syncPersistedCommitFromWAL(gen, committed uint64, staging Staging, noDrain bool) {
	if r.wal == nil || committed == 0 || r.installing.Load() || r.wipedForInstall.Load() || r.resetting.Load() {
		return
	}
	var noDrainer StagingPersistedCommitNoDrainer
	if noDrain {
		var ok bool
		noDrainer, ok = staging.(StagingPersistedCommitNoDrainer)
		if !ok {
			return
		}
	}
	walP := min(r.wal.PersistedCommittedLSN(r.shardID), committed)
	if walP <= r.persistedLSN.Load() {
		return
	}
	r.stageMu.RLock()
	if r.closed.Load() || r.closing.Load() || r.needsCatchup.Load() ||
		r.installing.Load() || r.wipedForInstall.Load() || r.resetting.Load() ||
		r.resetGen.Load() != gen {
		r.stageMu.RUnlock()
		return
	}
	snapHistoryResetGen := r.historyResetGen.Load()
	p := min(r.wal.PersistedCommittedLSN(r.shardID), r.committedLSN.Load(), r.DurableLSN())
	if p <= r.persistedLSN.Load() {
		p = 0
	}
	r.stageMu.RUnlock()
	if p == 0 || r.closed.Load() || r.closing.Load() || r.needsCatchup.Load() ||
		r.installing.Load() || r.wipedForInstall.Load() || r.resetting.Load() ||
		r.resetGen.Load() != gen || r.historyResetGen.Load() != snapHistoryResetGen {
		return
	}
	if noDrain {
		noDrainer.SetPersistedCommitLSNNoDrain(p)
	} else {
		staging.SetPersistedCommitLSN(p)
	}
	// Advance r.persistedLSN strictly AFTER staging receives p so a skipped
	// call never poisons the walP <= r.persistedLSN fast path, and re-verify
	// resetGen under stageMu.RLock so a concurrent RecShardReset is preserved.
	r.stageMu.RLock()
	if !r.closed.Load() && !r.closing.Load() && !r.needsCatchup.Load() &&
		!r.installing.Load() && !r.wipedForInstall.Load() && !r.resetting.Load() &&
		r.resetGen.Load() == gen && r.historyResetGen.Load() == snapHistoryResetGen {
		p = min(p, r.committedLSN.Load(), r.DurableLSN())
		if p > r.persistedLSN.Load() {
			r.advancePersistedLSN(p)
		}
	}
	r.stageMu.RUnlock()
}

// PauseAndDrainApply stops new apply calls and waits for active calls to
// finish.  the worker must be able to finish without reclaimMu or applyMu
// because the caller can own either lock.
func (r *Runtime) PauseAndDrainApply() {
	r.applyPaused.Add(1)
	r.applyStateMu.Lock()
	r.applyPauseCount++
	r.applyPauseSeq++
	for r.applyInFlight > 0 {
		r.applyCond.Wait()
	}
	r.applyStateMu.Unlock()
}

// ResumeApply restarts pending work after the last pause ends.
func (r *Runtime) ResumeApply() {
	r.applyStateMu.Lock()
	if r.applyPauseCount > 0 {
		r.applyPauseCount--
		// a caller that sees no pause under applyStateMu must not find applyPaused
		// set by a pause that already ended.
		r.applyPaused.Add(-1)
	}
	shouldWake := r.applyPauseCount == 0 &&
		!r.closed.Load() &&
		!r.closing.Load() &&
		!r.installing.Load() &&
		!r.needsCatchup.Load() &&
		r.healthErr == nil
	r.applyCond.Broadcast()
	r.applyStateMu.Unlock()

	if shouldWake && r.appliedLSN.Load() < r.committedLSN.Load() {
		r.WakeApplier()
	}
}

func (r *Runtime) runApplier() {
	defer close(r.applyDoneCh)
	defer r.applyStalled.Store(false)

	backoff := r.applierMinBackoff
	transientRetries := 0
	retryCh := make(chan struct{}, 1)
	var retryTimer sys.Timer
	stopTimer := func() {
		if retryTimer != nil {
			retryTimer.Stop()
			retryTimer = nil
		}
	}
	defer stopTimer()

	for {
		select {
		case <-r.applyStopCh:
			return
		default:
		}

		select {
		case <-r.applyStopCh:
			return
		case <-r.applyWakeCh:
			stopTimer()
		case <-retryCh:
			retryTimer = nil
		}

		select {
		case <-r.applyStopCh:
			return
		default:
		}

		if fn := r.beforeBackgroundApply.Load(); fn != nil && *fn != nil {
			(*fn)()
		}
		_, needRetry, lastErr, _ := r.runApplyLoop(context.Background(), 0, 0, false, &transientRetries)
		if fn := r.afterBackgroundApply.Load(); fn != nil && *fn != nil {
			(*fn)()
		}
		if !needRetry {
			backoff = r.applierMinBackoff
			transientRetries = 0
			if lastErr == nil || ClassifyEngineOp(r.engine, lastErr) != ClassCallerValidation {
				r.applyStalled.Store(false)
			}
			stopTimer()
			continue
		}

		if r.closed.Load() || r.closing.Load() {
			return
		}
		if transientRetries >= r.stalledThreshold {
			r.applyStalled.Store(true)
		}

		// Discard any wake token buffered before or during the failed pass so
		// it does not immediately cancel the backoff timer.
		select {
		case <-r.applyWakeCh:
		default:
		}
		stopTimer()
		delay := backoff
		backoff = min(backoff*2, r.applierMaxBackoff)
		retryTimer = r.clock.AfterFunc(delay, func() {
			select {
			case retryCh <- struct{}{}:
			default:
			}
		})
	}
}

// StepApply runs one pass and reports whether a transient failure needs a
// retry.
func (r *Runtime) StepApply(ctx context.Context) (progressed bool, needRetry bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	transientRetries := 0
	var lastErr error
	progressed, needRetry, lastErr, err = r.runApplyLoop(ctx, 0, 0, false, &transientRetries)
	if !needRetry {
		if lastErr == nil && (progressed || r.appliedLSN.Load() >= r.committedLSN.Load()) {
			r.applyStalled.Store(false)
		}
	} else if transientRetries >= r.stalledThreshold {
		r.applyStalled.Store(true)
	}
	return progressed, needRetry, err
}

// StepApplyUpTo limits apply to maxLSN.  zero lets the pass reach the current
// commit point.
func (r *Runtime) StepApplyUpTo(ctx context.Context, maxLSN uint64) (progressed bool, needRetry bool, err error) {
	return r.stepApplyUpTo(ctx, maxLSN, 0, false)
}

// StepApplyUpToWithGen skips work from before a reset or truncation.  the same
// LSN can now name a different record.
func (r *Runtime) StepApplyUpToWithGen(ctx context.Context, maxLSN, expectedGen uint64) (progressed bool, needRetry bool, err error) {
	return r.stepApplyUpTo(ctx, maxLSN, expectedGen, true)
}

func (r *Runtime) stepApplyUpTo(ctx context.Context, maxLSN, expectedGen uint64, checkGen bool) (progressed bool, needRetry bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	transientRetries := 0
	var lastErr, fatalErr error
	progressed, needRetry, lastErr, fatalErr = r.runApplyLoop(ctx, maxLSN, expectedGen, checkGen, &transientRetries)
	if !needRetry {
		if lastErr == nil && (progressed || r.appliedLSN.Load() >= r.committedLSN.Load()) {
			r.applyStalled.Store(false)
		}
	} else if transientRetries >= r.stalledThreshold {
		r.applyStalled.Store(true)
	}
	if fatalErr != nil {
		return progressed, needRetry, fatalErr
	}
	return progressed, needRetry, lastErr
}

// DrainApply waits for committed records to reach the engine while apply can
// make progress.  a pause or a pending WAL sync can leave records staged.
func (r *Runtime) DrainApply(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	backoff := r.applierMinBackoff
	transientRetries := 0

	for {
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		if r.closed.Load() || r.closing.Load() {
			return ErrClosed
		}
		if r.needsCatchup.Load() || r.installing.Load() {
			return ErrNeedsCatchup
		}
		if err := r.UnhealthyError(); err != nil {
			return err
		}
		if r.appliedLSN.Load() >= r.committedLSN.Load() && !r.applyStalled.Load() {
			return nil
		}

		progressed, needRetry, lastErr, err := r.runApplyLoop(ctx, 0, 0, false, &transientRetries)
		if err != nil {
			return err
		}
		if r.closed.Load() || r.closing.Load() {
			return ErrClosed
		}
		if !needRetry {
			if lastErr != nil {
				return lastErr
			}
			r.applyStalled.Store(false)
			if r.appliedLSN.Load() >= r.committedLSN.Load() {
				return nil
			}
			// another pass must release the pause or persist the
			// commit.  retrying here would spin.
			if r.applyPaused.Load() > 0 || !progressed {
				return nil
			}
			continue
		}
		if progressed {
			backoff = r.applierMinBackoff
			continue
		}
		if r.closed.Load() || r.closing.Load() {
			return ErrClosed
		}
		if transientRetries >= r.stalledThreshold {
			r.applyStalled.Store(true)
		}

		ch := make(chan struct{})
		timer := r.clock.AfterFunc(backoff, func() { close(ch) })
		backoff = min(backoff*2, r.applierMaxBackoff)
		select {
		case <-ch:
		case <-ctx.Done():
			timer.Stop()
			return contextCauseOrErr(ctx)
		case <-r.applyStopCh:
			timer.Stop()
			return ErrClosed
		case <-r.HealthCh():
			timer.Stop()
			if r.closed.Load() || r.closing.Load() {
				return ErrClosed
			}
			if err := r.UnhealthyError(); err != nil {
				return err
			}
		}
	}
}

// clearApplyTransientStateLocked resets transient apply error, retry, and
// caller-validation caching fields while leaving fatal storage errors
// (r.healthErr) untouched.  Caller must hold r.applyStateMu.
func (r *Runtime) clearApplyTransientStateLocked() {
	r.applyLastErr = nil
	r.applyLastIsValidation = false
	r.applyValidationCommittedLSN = 0
	r.applyValidationAppliedLSN = 0
	r.applyValidationResetGen = 0
	r.applyNeedRetry = false
	r.applyLastStalled = false
	r.applyWaitingOnStage = false
}

func (r *Runtime) latchFatalApplyErr(err error) {
	r.latchHealthErr(err)
	if errors.Is(err, ErrNeedsCatchup) {
		r.unfenceMu.Lock()
		r.latchNeedsCatchupAndFenceLocked()
		r.unfenceMu.Unlock()
		r.broadcastCommitWaiters()
		r.broadcastApplyWaiters()
	}
}

func (r *Runtime) runApplyLoop(ctx context.Context, maxLSN, expectedGen uint64, checkGen bool, transientRetries *int) (progressed bool, needRetry bool, lastErr error, fatalErr error) {
	if r.closed.Load() || r.closing.Load() {
		return false, false, nil, nil
	}
	if err := r.UnhealthyError(); err != nil {
		return false, false, err, err
	}

	gen := r.resetGen.Load()
	if checkGen {
		gen = expectedGen
		if r.resetGen.Load() != gen {
			return false, false, nil, nil
		}
	}

	r.applyStateMu.Lock()
	for r.applyRunning && !r.closed.Load() && !r.closing.Load() && r.applyPauseCount == 0 && r.healthErr == nil {
		r.applyCond.Wait()
	}
	if r.closed.Load() || r.closing.Load() || r.installing.Load() || r.needsCatchup.Load() ||
		r.applyPauseCount > 0 || r.healthErr != nil || r.resetGen.Load() != gen {
		hErr := r.healthErr
		r.applyStateMu.Unlock()
		return false, false, hErr, hErr
	}
	// retrying the same invalid record cannot change its result.  a new
	// commit, apply or reset invalidates the saved error.
	if r.applyLastErr != nil && r.applyLastIsValidation {
		if r.committedLSN.Load() == r.applyValidationCommittedLSN &&
			r.appliedLSN.Load() == r.applyValidationAppliedLSN &&
			gen == r.applyValidationResetGen {
			if r.appliedLSN.Load() < r.committedLSN.Load() {
				r.applyStalled.Store(true)
			}
			vErr := r.applyLastErr
			r.applyStateMu.Unlock()
			return false, false, vErr, nil
		}
		r.clearApplyTransientStateLocked()
	}
	r.applyRunning = true
	r.applyRunningAtomic.Store(true)
	r.applyInFlight++
	r.applyStateMu.Unlock()

	var lastStalled bool
	var waitingOnStage bool
	defer func() {
		isValidation := lastErr != nil && ClassifyEngineOp(r.engine, lastErr) == ClassCallerValidation
		waitingOnStage = waitingOnStage && lastErr == nil && !needRetry
		r.applyStateMu.Lock()
		r.applyRunning = false
		r.applyRunningAtomic.Store(false)
		r.applyInFlight--
		r.applyNeedRetry = needRetry
		if lastErr != nil {
			r.applyLastErr = lastErr
			r.applyLastStalled = lastStalled
			r.applyLastIsValidation = isValidation
			if isValidation {
				r.applyValidationCommittedLSN = r.committedLSN.Load()
				r.applyValidationAppliedLSN = r.appliedLSN.Load()
				r.applyValidationResetGen = gen
			} else {
				r.applyValidationCommittedLSN = 0
				r.applyValidationAppliedLSN = 0
				r.applyValidationResetGen = 0
			}
		} else if !needRetry {
			r.clearApplyTransientStateLocked()
		}
		r.applyWaitingOnStage = waitingOnStage
		r.applyCond.Broadcast()
		r.applyStateMu.Unlock()
		// a pass that stopped at a stage in flight wakes no waiter.  the stage
		// wakes the applier when it finishes.  without this, waiters and the
		// applier wake each other in a loop until the stage finishes.
		if lastErr != nil || (!needRetry && !waitingOnStage && r.appliedLSN.Load() < r.committedLSN.Load()) {
			r.broadcastApplyWaiters()
		}
	}()

	staging := r.engine.Staging()
	stopApply := func() (stop bool, lErr, fErr error) {
		if r.closed.Load() || r.closing.Load() || r.resetGen.Load() != gen || r.applyPaused.Load() > 0 ||
			r.needsCatchup.Load() || r.installing.Load() || !r.walRegistered.Load() {
			return true, nil, nil
		}
		if err := r.UnhealthyError(); err != nil {
			return true, err, err
		}
		return false, nil, nil
	}

	for {
		if stop, lErr, fErr := stopApply(); stop {
			return progressed, false, lErr, fErr
		}

		committed := r.committedLSN.Load()
		if committed == 0 || r.appliedLSN.Load() >= committed {
			return progressed, false, nil, nil
		}

		upTo := committed
		if maxLSN > 0 && upTo > maxLSN {
			upTo = maxLSN
		}
		if r.applyNeedsPersistedCommit {
			persisted := r.PersistedCommittedLSN()
			if !r.externalCommitPersist && persisted < upTo {
				persistTarget := min(upTo, r.DurableLSN())
				if persistTarget > persisted {
					sim.BuggifyYield("shard.apply.before_persist")
					if r.wal != nil {
						if pErr := r.wal.PersistCommittedLSN(r.shardID, persistTarget); pErr != nil {
							class := ClassifyEngineOp(r.engine, pErr)
							if class == ClassFatalStorage {
								r.latchHealthErr(pErr)
								return progressed, false, pErr, pErr
							}
							if class == ClassRuntimeControl {
								return progressed, false, pErr, nil
							}
							if transientRetries != nil {
								*transientRetries++
							}
							return progressed, true, pErr, nil
						}
						persisted = min(r.wal.PersistedCommittedLSN(r.shardID), r.committedLSN.Load(), r.DurableLSN())
					} else {
						persisted = persistTarget
					}
					r.advancePersistedLSN(persisted)
					staging.SetPersistedCommitLSN(persisted)
					r.emitTrace("shard.apply.persisted_commit", "PersistCommit", RecordID{Term: r.term.Load(), LSN: persisted, StageGen: r.stageGen.Load()}, nil)
				}
			}
			if persisted < upTo {
				upTo = persisted
			}
			if upTo <= r.appliedLSN.Load() {
				return progressed, false, nil, nil
			}
		} else {
			r.syncPersistedCommitFromWAL(gen, committed, staging, false)
		}

		sim.BuggifyYield("shard.apply.before_step")

		prevApplied := r.appliedLSN.Load()
		res := staging.Apply(upTo)
		waitingOnStage = res.WaitingOnStage

		// Emit shard.apply.complete strictly before advanceAppliedLSN wakes
		// Finish waiters so shard.apply.complete happens-before shard.finish.ack.
		completeNow := res.Err == nil && !res.Stalled && res.NeedPersistedCommit == 0 && !res.Partial
		if completeNow {
			bounded := prevApplied
			if res.AppliedThrough > prevApplied {
				bounded = min(res.AppliedThrough, upTo)
			}
			if transientRetries != nil {
				*transientRetries = 0
			}
			if bounded > prevApplied || !res.WaitingOnStage {
				sim.BuggifyYield("shard.apply.complete")
				r.emitTraceWithAppliedLSN("ApplyCompleteHead", RecordID{
					Term:     r.term.Load(),
					LSN:      bounded,
					StageGen: r.stageGen.Load(),
				}, bounded, nil)
			}
			if bounded > prevApplied {
				if r.advanceAppliedLSN(bounded) {
					progressed = true
					r.notifyApplyWaiters(bounded)
					r.markDirty()
				}
			}
			r.assertLSNOrder()
			if r.appliedLSN.Load() >= upTo || r.appliedLSN.Load() <= prevApplied {
				return progressed, false, nil, nil
			}
			if r.disableBackgroundApplier {
				return progressed, false, nil, nil
			}
			continue
		}

		// a partial record still needs its place in the WAL for replay.
		if res.AppliedThrough > prevApplied {
			bounded := min(res.AppliedThrough, upTo)
			if r.advanceAppliedLSN(bounded) {
				progressed = true
				r.notifyApplyWaiters(bounded)
				r.markDirty()
			}
		}

		if res.NeedPersistedCommit > 0 && (res.Err == nil || ClassifyEngineOp(r.engine, res.Err) != ClassFatalStorage) {
			r.emitTrace("shard.apply.need_persisted_commit", "ApplyNeedPersistedCommit", RecordID{
				Term:     r.term.Load(),
				LSN:      res.NeedPersistedCommit,
				StageGen: r.stageGen.Load(),
			}, nil)

			sim.BuggifyYield("shard.apply.before_headroom_persist")
			if stop, lErr, fErr := stopApply(); stop {
				return progressed, false, lErr, fErr
			}

			persistTarget := min(res.NeedPersistedCommit, r.committedLSN.Load(), r.DurableLSN())
			persisted := persistTarget
			if r.wal != nil && persistTarget > 0 {
				if pErr := r.wal.PersistCommittedLSN(r.shardID, persistTarget); pErr != nil {
					class := ClassifyEngineOp(r.engine, pErr)
					if class == ClassFatalStorage {
						r.latchHealthErr(pErr)
						r.emitTrace("shard.apply.fatal", "ApplyFatalError", RecordID{}, map[string]any{"err": pErr.Error()})
						return progressed, false, pErr, pErr
					}
					if class == ClassRuntimeControl {
						return progressed, false, pErr, nil
					}
					if transientRetries != nil {
						*transientRetries++
					}
					return progressed, true, pErr, nil
				}
				persisted = min(r.wal.PersistedCommittedLSN(r.shardID), r.committedLSN.Load(), r.DurableLSN())
			}
			if persisted > 0 {
				r.advancePersistedLSN(persisted)
				staging.SetPersistedCommitLSN(persisted)
			}

			sim.BuggifyYield("shard.apply.before_spill")
			if stop, lErr, fErr := stopApply(); stop {
				return progressed, false, lErr, fErr
			}
			if sErr := r.engine.SpillForHeadroom(ctx, persisted); sErr != nil {
				class := ClassifyEngineOp(r.engine, sErr)
				if class == ClassFatalStorage {
					r.latchFatalApplyErr(sErr)
					r.emitTrace("shard.apply.fatal", "ApplyFatalError", RecordID{}, map[string]any{"err": sErr.Error()})
					return progressed, false, sErr, sErr
				}
				if class == ClassRuntimeControl {
					return progressed, false, sErr, nil
				}
				if transientRetries != nil {
					*transientRetries++
				}
				return progressed, true, sErr, nil
			}

			r.emitTrace("shard.apply.persist_and_spill", "RuntimePersistAndSpill", RecordID{
				Term:     r.term.Load(),
				LSN:      persisted,
				StageGen: r.stageGen.Load(),
			}, nil)

			// retry the same record after the spill.  a second failure
			// without progress needs a delay to avoid a tight retry loop.
			sim.BuggifyYield("shard.apply.before_retry_step")
			if stop, lErr, fErr := stopApply(); stop {
				return progressed, false, lErr, fErr
			}
			beforeRetry := r.appliedLSN.Load()
			retryRes := staging.Apply(upTo)
			waitingOnStage = retryRes.WaitingOnStage
			retryComplete := retryRes.Err == nil && !retryRes.Stalled && retryRes.NeedPersistedCommit == 0
			retryBounded := beforeRetry
			if retryRes.AppliedThrough > beforeRetry {
				retryBounded = min(retryRes.AppliedThrough, upTo)
			}
			if retryComplete {
				if transientRetries != nil {
					*transientRetries = 0
				}
				if retryBounded > beforeRetry || !retryRes.WaitingOnStage {
					sim.BuggifyYield("shard.apply.complete")
					r.emitTraceWithAppliedLSN("ApplyCompleteHead", RecordID{
						Term:     r.term.Load(),
						LSN:      retryBounded,
						StageGen: r.stageGen.Load(),
					}, retryBounded, map[string]any{"partial": retryRes.Partial})
				}
			}
			if retryBounded > beforeRetry {
				if r.advanceAppliedLSN(retryBounded) {
					progressed = true
					r.notifyApplyWaiters(retryBounded)
					r.markDirty()
				}
			}
			if retryComplete {
				r.assertLSNOrder()
				if (r.appliedLSN.Load() >= upTo || r.appliedLSN.Load() <= beforeRetry) && !retryRes.Partial {
					return progressed, false, nil, nil
				}
				continue
			}
			if retryRes.NeedPersistedCommit > 0 && (retryRes.Err == nil || ClassifyEngineOp(r.engine, retryRes.Err) != ClassFatalStorage) {
				if r.appliedLSN.Load() > beforeRetry {
					continue
				}
				if retryRes.Err != nil {
					lastStalled = true
				}
				if transientRetries != nil {
					*transientRetries++
				}
				return progressed, true, retryRes.Err, nil
			}
			res = retryRes
		}

		if res.Err != nil {
			class := ClassifyEngineOp(r.engine, res.Err)
			switch class {
			case ClassFatalStorage:
				r.latchFatalApplyErr(res.Err)
				r.emitTrace("shard.apply.fatal", "ApplyFatalError", RecordID{
					Term:     r.term.Load(),
					LSN:      r.appliedLSN.Load(),
					StageGen: r.stageGen.Load(),
				}, map[string]any{"err": res.Err.Error()})
				return progressed, false, res.Err, res.Err
			case ClassTransient:
				lastStalled = res.Stalled
				if r.appliedLSN.Load() > prevApplied && transientRetries != nil {
					*transientRetries = 0
				}
				if transientRetries != nil {
					*transientRetries++
				}
				r.emitTrace("shard.apply.transient", "ApplyRetryTransient", RecordID{
					Term:     r.term.Load(),
					LSN:      r.appliedLSN.Load(),
					StageGen: r.stageGen.Load(),
				}, map[string]any{"err": res.Err.Error()})
				return progressed, true, res.Err, nil
			case ClassCallerValidation:
				if r.appliedLSN.Load() < upTo {
					r.applyStalled.Store(true)
				}
				return progressed, false, res.Err, nil
			case ClassRuntimeControl:
				return progressed, false, res.Err, nil
			}
		}

		if res.Stalled {
			if r.appliedLSN.Load() > prevApplied && transientRetries != nil {
				*transientRetries = 0
			}
			if transientRetries != nil {
				*transientRetries++
			}
			r.emitTrace("shard.apply.stalled", "ApplyRetryTransient", RecordID{
				Term:     r.term.Load(),
				LSN:      r.appliedLSN.Load(),
				StageGen: r.stageGen.Load(),
			}, nil)
			return progressed, true, nil, nil
		}

		if transientRetries != nil {
			*transientRetries = 0
		}

		if res.Partial {
			r.emitTrace("shard.apply.partial", "ApplyStartPartial", RecordID{
				Term:     r.term.Load(),
				LSN:      r.appliedLSN.Load(),
				StageGen: r.stageGen.Load(),
			}, nil)
			r.assertLSNOrder()
			if r.disableBackgroundApplier {
				return progressed, false, nil, nil
			}
			continue
		}

		r.emitTrace("shard.apply.complete", "ApplyCompleteHead", RecordID{
			Term:     r.term.Load(),
			LSN:      r.appliedLSN.Load(),
			StageGen: r.stageGen.Load(),
		}, nil)
		r.assertLSNOrder()

		if r.appliedLSN.Load() >= upTo || r.appliedLSN.Load() <= prevApplied {
			return progressed, false, nil, nil
		}
		if r.disableBackgroundApplier {
			return progressed, false, nil, nil
		}
	}
}
