package shard

import (
	"context"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// WakeApplier non-blockingly notifies the background applier goroutine that
// committed records or persisted commit watermarks are ready to drain.
func (r *Runtime) WakeApplier() {
	if r.closed.Load() || r.closing.Load() || r.applyWakeCh == nil {
		return
	}
	select {
	case r.applyWakeCh <- struct{}{}:
	default:
	}
}

// NotifyPersistedCommit pushes the latest WAL-persisted commit watermark into
// Staging and wakes the background applier.
func (r *Runtime) NotifyPersistedCommit() {
	r.stageMu.RLock()
	if r.closed.Load() || r.closing.Load() || r.needsCatchup.Load() || r.installing.Load() {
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
	if p > 0 && !r.closed.Load() && !r.closing.Load() && !r.needsCatchup.Load() && !r.installing.Load() &&
		r.stageGen.Load() == snapStageGen && r.resetGen.Load() == snapResetGen {
		r.engine.Staging().SetPersistedCommitLSN(p)
		r.assertLSNOrder()
	}
	r.WakeApplier()
}

// PauseAndDrainApply blocks new apply steps from starting and waits until any
// in-flight apply step finishes. NEVER acquires applyMu or reclaimMu, so
// callers holding Band 1 locks (Truncate, WipeForInstall, ResetFromSnapshot,
// Close) cannot deadlock with an active Apply or headroom retry.
func (r *Runtime) PauseAndDrainApply() {
	r.applyPaused.Add(1)
	r.applyStateMu.Lock()
	r.applyPauseCount++
	for r.applyInFlight > 0 {
		r.applyCond.Wait()
	}
	r.applyStateMu.Unlock()
}

// ResumeApply releases one PauseAndDrainApply hold and wakes the background
// applier if committed records remain unapplied.
func (r *Runtime) ResumeApply() {
	r.applyStateMu.Lock()
	if r.applyPauseCount > 0 {
		r.applyPauseCount--
	}
	shouldWake := r.applyPauseCount == 0 &&
		!r.closed.Load() &&
		!r.closing.Load() &&
		!r.installing.Load() &&
		!r.needsCatchup.Load() &&
		r.healthErr == nil
	r.applyCond.Broadcast()
	r.applyStateMu.Unlock()
	r.applyPaused.Add(-1)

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

		if r.beforeBackgroundApply != nil {
			r.beforeBackgroundApply()
		}
		_, needRetry, _, _ := r.runApplyLoop(context.Background(), 0, 0, false, &transientRetries)
		if r.afterBackgroundApply != nil {
			r.afterBackgroundApply()
		}
		if !needRetry {
			backoff = r.applierMinBackoff
			transientRetries = 0
			r.applyStalled.Store(false)
			stopTimer()
			continue
		}

		if transientRetries >= r.stalledThreshold {
			r.applyStalled.Store(true)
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

// StepApply runs one bounded apply pass without holding applyMu or reclaimMu.
// Useful for deterministic tests when DisableBackgroundApplier is true.
func (r *Runtime) StepApply(ctx context.Context) (progressed bool, needRetry bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	transientRetries := 0
	progressed, needRetry, _, err = r.runApplyLoop(ctx, 0, 0, false, &transientRetries)
	if !needRetry {
		if progressed || r.appliedLSN.Load() >= r.committedLSN.Load() {
			r.applyStalled.Store(false)
		}
	} else if transientRetries >= r.stalledThreshold {
		r.applyStalled.Store(true)
	}
	return progressed, needRetry, err
}

// StepApplyUpTo runs one bounded apply pass up to at most maxLSN (or all
// committed records when maxLSN == 0), returning any engine error (fatal,
// transient, or caller validation) directly while still enforcing the runtime's
// single error classification and sticky fatal health latch.
func (r *Runtime) StepApplyUpTo(ctx context.Context, maxLSN uint64) (progressed bool, needRetry bool, err error) {
	return r.stepApplyUpTo(ctx, maxLSN, 0, false)
}

// StepApplyUpToWithGen behaves like StepApplyUpTo while aborting cleanly as a
// no-op if the runtime's reset generation no longer matches expectedGen.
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
		if progressed || r.appliedLSN.Load() >= r.committedLSN.Load() {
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

// DrainApply applies committed records until A covers C (or until fatal error,
// stall/ctx cancellation, pause, or close). Never holds applyMu across apply or
// backoff retries.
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
		if !needRetry {
			if lastErr != nil {
				return lastErr
			}
			r.applyStalled.Store(false)
			if r.appliedLSN.Load() >= r.committedLSN.Load() {
				return nil
			}
			// Stop cleanly if paused, waiting on external persist commit, or no
			// further progress is possible so DrainApply never spins at 100% CPU.
			if r.applyPaused.Load() > 0 || !progressed {
				return nil
			}
			continue
		}
		if progressed {
			backoff = r.applierMinBackoff
			continue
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
		}
	}
}

func (r *Runtime) runApplyLoop(ctx context.Context, maxLSN, expectedGen uint64, checkGen bool, transientRetries *int) (progressed bool, needRetry bool, lastErr error, fatalErr error) {
	if r.closed.Load() || r.closing.Load() {
		return false, false, nil, nil
	}
	if err := r.UnhealthyError(); err != nil {
		// FatalStopsApply: once fatal storage health is latched, never invoke Apply again.
		return false, false, err, err
	}

	gen := r.resetGen.Load()
	if checkGen {
		gen = expectedGen
		if r.resetGen.Load() != gen {
			return false, false, nil, nil
		}
	}

	// Acquire the non-blocking apply execution slot under RuntimeApplyState
	// (strict leaf) without ever acquiring Band 1 locks.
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
	// Avoid retrying the exact same committed record as transient after a
	// ClassCallerValidation error, while clearing the latch automatically once
	// newer commits arrive, applied advances, or resetGen changes so subsequent
	// valid writes are never permanently wedged.
	if r.applyLastErr != nil && r.applyLastIsValidation {
		if r.committedLSN.Load() == r.applyValidationCommittedLSN &&
			r.appliedLSN.Load() == r.applyValidationAppliedLSN &&
			gen == r.applyValidationResetGen {
			vErr := r.applyLastErr
			r.applyStateMu.Unlock()
			return false, false, vErr, nil
		}
		r.applyLastErr = nil
		r.applyLastIsValidation = false
		r.applyValidationCommittedLSN = 0
		r.applyValidationAppliedLSN = 0
		r.applyValidationResetGen = 0
	}
	r.applyRunning = true
	r.applyInFlight++
	r.applyStateMu.Unlock()

	var lastStalled bool
	defer func() {
		isValidation := lastErr != nil && ClassifyEngineOp(r.engine, lastErr) == ClassCallerValidation
		r.applyStateMu.Lock()
		r.applyRunning = false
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
			r.applyLastErr = nil
			r.applyLastStalled = false
			r.applyLastIsValidation = false
			r.applyValidationCommittedLSN = 0
			r.applyValidationAppliedLSN = 0
			r.applyValidationResetGen = 0
		}
		r.applyCond.Broadcast()
		r.applyStateMu.Unlock()
		if lastErr != nil || (!needRetry && r.appliedLSN.Load() < r.committedLSN.Load()) {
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
		}

		sim.BuggifyYield("shard.apply.before_step")

		prevApplied := r.appliedLSN.Load()
		res := staging.Apply(upTo)

		// Advance A only up to AppliedThrough (never past a partially applied record).
		if res.AppliedThrough > prevApplied {
			bounded := min(res.AppliedThrough, upTo)
			if r.advanceAppliedLSN(bounded) {
				progressed = true
				r.broadcastApplyWaiters()
				r.markDirty()
			}
		}

		// Handle headroom recovery (NeedPersistedCommit > 0, e.g. ErrArenaFull).
		if res.NeedPersistedCommit > 0 {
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
					r.latchHealthErr(sErr)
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

			// Retry Apply immediately without popping head; if retry makes no progress
			// and still needs headroom, back off cleanly (and unblock foreground
			// waitVisible callers when retryRes.Err is non-nil).
			sim.BuggifyYield("shard.apply.before_retry_step")
			if stop, lErr, fErr := stopApply(); stop {
				return progressed, false, lErr, fErr
			}
			beforeRetry := r.appliedLSN.Load()
			retryRes := staging.Apply(upTo)
			if retryRes.AppliedThrough > beforeRetry {
				bounded := min(retryRes.AppliedThrough, upTo)
				if r.advanceAppliedLSN(bounded) {
					progressed = true
					r.broadcastApplyWaiters()
					r.markDirty()
				}
			}
			if retryRes.Err == nil && !retryRes.Stalled && retryRes.NeedPersistedCommit == 0 {
				if transientRetries != nil {
					*transientRetries = 0
				}
				r.emitTrace("shard.apply.complete", "ApplyCompleteHead", RecordID{
					Term:     r.term.Load(),
					LSN:      r.appliedLSN.Load(),
					StageGen: r.stageGen.Load(),
				}, map[string]any{"partial": retryRes.Partial})
				r.assertLSNOrder()
				if (r.appliedLSN.Load() >= upTo || r.appliedLSN.Load() <= beforeRetry) && !retryRes.Partial {
					return progressed, false, nil, nil
				}
				continue
			}
			if retryRes.NeedPersistedCommit > 0 {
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
				r.latchHealthErr(res.Err)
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
			case ClassCallerValidation, ClassRuntimeControl:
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
			// Continue draining the partial record in the next iteration unless paused.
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
