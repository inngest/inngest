package shard

import (
	"bytes"
	"context"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// Stage appends payload into the shard WAL under RuntimeStage (Band 2) without
// waiting for disk fsync. Callers hold their engine ordering lock across Stage
// so WAL LSN order matches staged overlay order without gaps.
func (r *Runtime) Stage(payload []byte) (Staged, error) {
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
	if r.fenced.Load() {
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
	if err := r.UnhealthyError(); err != nil {
		r.stageMu.RUnlock()
		return Staged{}, err
	}

	gen := r.stageGen.Load()
	resetGen := r.resetGen.Load()
	term := r.term.Load()

	if r.wal == nil {
		lsn := r.walLastLSN.Add(1)
		r.stageMu.RUnlock()
		rec := wal.Record{
			Type:    r.recordType,
			ShardID: r.shardID,
			Term:    term,
			LSN:     lsn,
			Payload: bytes.Clone(payload),
		}
		id := RecordID{Term: term, LSN: lsn, StageGen: gen}
		r.markDirty()
		r.emitTrace("shard.stage.after_wal", "PrimaryFinishStage", id, nil)
		return Staged{
			ID:       id,
			ResetGen: resetGen,
			Record:   rec,
		}, nil
	}

	forceSync := r.walCoord == nil || r.walCoord.IsAutoSync(r.shardID) || !r.hasHook.Load() || r.hookDetaching.Load()
	// WAL.AppendStaged* synchronously copies Payload into the WAL buffer before
	// returning, and Finish clones Payload before handing rec to ReplicationHook
	// or TailPublisher, so avoid an extra full-payload copy on the staging hot path.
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
	if r.autoPersistInWAL && !r.commitTracking.Load() && !r.hasHook.Load() && !r.hookDetaching.Load() {
		sa, err = r.wal.AppendStagedAutoCommit(rec, forceSync)
	} else {
		sa, err = r.wal.AppendStagedSync(rec, forceSync)
	}
	r.stageMu.RUnlock()
	if err != nil {
		if Classify(err) == ClassFatalStorage {
			r.latchHealthErr(err)
		}
		return Staged{}, err
	}

	rec.LSN = sa.LSN
	rec.Term = sa.Term
	rec.PrefixHash = sa.PrefixHash
	r.advanceWALLastLSN(sa.LSN)

	id := RecordID{
		Term:     rec.Term,
		LSN:      sa.LSN,
		StageGen: gen,
	}
	r.markDirty()
	r.emitTrace("shard.stage.after_wal", "PrimaryFinishStage", id, nil)
	return Staged{
		ID:       id,
		ResetGen: resetGen,
		Append:   sa,
		Record:   rec,
	}, nil
}

// Finish waits for local WAL durability, runs any installed ReplicationHook,
// waits for commit and visibility according to VisibilityMode, and verifies
// definitive per-RecordID outcome delivery. Every error after staging is
// wrapped in ErrMutationOutcomeUnknown unless the record is already committed
// and visible in the same term and reset generation.
func (r *Runtime) Finish(ctx context.Context, s Staged) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.ID.Valid() {
		return nil
	}

	startResetGen := s.ResetGen
	stale := func() bool {
		return r.stageGen.Load() != s.ID.StageGen || r.term.Load() != s.ID.Term
	}

	outcomeKnown := func() (bool, error) {
		if r.closed.Load() || r.closing.Load() || r.needsCatchup.Load() || r.installing.Load() {
			return false, nil
		}
		if r.resetGen.Load() != startResetGen || r.term.Load() != s.ID.Term {
			return false, nil
		}
		if r.committedLSN.Load() < s.ID.LSN || r.visibleLSN() < s.ID.LSN {
			return false, nil
		}
		if op, ok := r.engine.Staging().(OutcomeProvider); ok {
			delivered, outErr := op.OutcomeFor(s.ID)
			if !delivered {
				return false, nil
			}
			return true, outErr
		}
		return true, nil
	}

	if r.closed.Load() || r.closing.Load() {
		return wrapOutcomeUnknown(ErrClosed)
	}
	if r.fenced.Load() || stale() {
		if known, outErr := outcomeKnown(); known {
			return outErr
		}
		return wrapOutcomeUnknown(ErrFenced)
	}
	if err := ctx.Err(); err != nil {
		return wrapOutcomeUnknown(contextCauseOrErr(ctx))
	}

	waitLocal := func() error {
		if r.wal == nil {
			return nil
		}
		sim.BuggifyYield("shard.finish.before_durability")
		beforeD := r.DurableLSN()
		err := r.wal.WaitDurable(s.Append)
		if err != nil {
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			return err
		}
		if r.DurableLSN() > beforeD {
			r.emitTrace("shard.finish.after_local_fsync", "PrimaryLocalFsync", s.ID, nil)
		}
		return nil
	}

	hook := r.getReplicationHook()
	if hook != nil {
		rec := s.Record
		rec.Payload = bytes.Clone(rec.Payload)
		if lsh, ok := hook.(LocalSyncReplicationHook); ok {
			if err := lsh.OnMutationWithLocalSync(ctx, rec, waitLocal); err != nil {
				if known, outErr := outcomeKnown(); known {
					return outErr
				}
				return wrapOutcomeUnknown(err)
			}
		} else {
			if err := waitLocal(); err != nil {
				if known, outErr := outcomeKnown(); known {
					return outErr
				}
				return wrapOutcomeUnknown(err)
			}
			if err := hook.OnMutation(ctx, rec); err != nil {
				if known, outErr := outcomeKnown(); known {
					return outErr
				}
				return wrapOutcomeUnknown(err)
			}
		}
	} else {
		if err := waitLocal(); err != nil {
			if known, outErr := outcomeKnown(); known {
				return outErr
			}
			return wrapOutcomeUnknown(err)
		}
	}

	if tail := r.getTail(); tail != nil {
		rec := s.Record
		rec.Payload = bytes.Clone(rec.Payload)
		tail.Publish(rec)
	}

	if r.closed.Load() || r.closing.Load() {
		return wrapOutcomeUnknown(ErrClosed)
	}
	if stale() {
		if known, outErr := outcomeKnown(); known {
			return outErr
		}
		return wrapOutcomeUnknown(ErrFenced)
	}

	if !r.commitTracking.Load() {
		if err := r.finishCommitPrimary(s); err != nil {
			if known, outErr := outcomeKnown(); known {
				return outErr
			}
			return wrapOutcomeUnknown(err)
		}
	} else {
		if err := r.waitCommittedWithGen(ctx, s.ID.LSN, true, s.ID.StageGen, s.ID.Term); err != nil {
			if known, outErr := outcomeKnown(); known {
				return outErr
			}
			return wrapOutcomeUnknown(err)
		}
	}

	// Ensure visibility according to the engine's VisibilityMode before ack.
	if err := r.waitVisible(ctx, s.ID, startResetGen); err != nil {
		if known, outErr := outcomeKnown(); known {
			return outErr
		}
		return wrapOutcomeUnknown(err)
	}

	if stale() {
		if known, outErr := outcomeKnown(); known {
			return outErr
		}
		return wrapOutcomeUnknown(ErrFenced)
	}

	var deterministicErr error
	if op, ok := r.engine.Staging().(OutcomeProvider); ok {
		delivered, outErr := op.OutcomeFor(s.ID)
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

	// Atomically validate fencing/stageGen/term AND publish C under a single
	// stageMu.RLock() so a stale Finish interrupted by Fence + Truncate +
	// replacement Stage at the same LSN can never commit the replacement record.
	if err := r.advanceCommitGuarded(s.ID.LSN, true, true, s.ID.StageGen, s.ID.Term); err != nil {
		return err
	}

	needPersist := !r.externalCommitPersist && (r.autoPersist.Load() || r.applyNeedsPersistedCommit)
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

	if persisted > 0 && !r.closed.Load() && !r.closing.Load() && !r.needsCatchup.Load() && !r.installing.Load() &&
		r.stageGen.Load() == s.ID.StageGen && r.resetGen.Load() == s.ResetGen {
		r.engine.Staging().SetPersistedCommitLSN(persisted)
		r.emitTrace("shard.finish.persisted", "PersistCommit", s.ID, map[string]any{"persistedLSN": persisted})
		if r.applyNeedsPersistedCommit && r.canBackgroundApply() {
			r.WakeApplier()
		}
	}

	return nil
}

func (r *Runtime) waitVisible(ctx context.Context, id RecordID, startResetGen uint64) error {
	if r.visibilityMode == VisibilityCommitOverlay {
		return nil
	}
	// VisibilityApplied: drive apply directly when background applier is
	// disabled, otherwise wake the background applier and wait until A covers
	// id.LSN (or an apply pass reports a non-nil error / health latch).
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
			r.applyStateMu.Unlock()
			progressed, needRetry, err := r.StepApplyUpToWithGen(ctx, id.LSN, startResetGen)
			if err != nil {
				return err
			}
			if r.appliedLSN.Load() >= id.LSN {
				return nil
			}
			if needRetry || !progressed {
				return ErrMutationOutcomeUnknown
			}
		}
		return nil
	}

	r.applyStateMu.Lock()
	idleNoRetry := !r.applyRunning && !r.applyNeedRetry
	initialErr := r.applyLastErr
	r.applyStateMu.Unlock()
	if idleNoRetry && (initialErr == nil || ClassifyEngineOp(r.engine, initialErr) == ClassTransient) {
		r.WakeApplier()
	}

	for {
		// Capture the wait channel BEFORE checking exit/error latches so any
		// concurrent latchHealthErr, WipeForInstall, EscalateStuckFenced,
		// Close, Truncate, ResetFromSnapshot, or apply failure that broadcasts
		// applyWaitCh after updating state can never cause a missed wakeup.
		r.commitWaitMu.Lock()
		ch := r.applyWaitCh
		r.commitWaitMu.Unlock()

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

		r.applyStateMu.Lock()
		applyRunning := r.applyRunning
		lastApplyErr := r.applyLastErr
		lastApplyStalled := r.applyLastStalled
		applyNeedRetry := r.applyNeedRetry
		r.applyStateMu.Unlock()
		if !applyRunning && lastApplyErr != nil && r.appliedLSN.Load() < id.LSN {
			if lastApplyStalled || ClassifyEngineOp(r.engine, lastApplyErr) != ClassTransient {
				return lastApplyErr
			}
		}

		// In case the applier went idle right before we registered, poke it again,
		// but never queue a redundant wake while apply is running or backing off
		// on a transient error (which would cancel runApplier's retry timer).
		if !applyRunning && !applyNeedRetry && (lastApplyErr == nil || ClassifyEngineOp(r.engine, lastApplyErr) == ClassTransient) {
			r.WakeApplier()
		}

		select {
		case <-ch:
		case <-ctx.Done():
			return contextCauseOrErr(ctx)
		}
	}
}

// WaitCommitted blocks until lsn is committed on this shard, the shard is
// fenced or closed, or ctx ends.
func (r *Runtime) WaitCommitted(ctx context.Context, lsn uint64) error {
	return r.waitCommittedWithGen(ctx, lsn, false, 0, 0)
}

func (r *Runtime) waitCommittedWithGen(ctx context.Context, lsn uint64, checkGen bool, expectedGen, expectedTerm uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	stale := func() bool {
		return checkGen && (r.stageGen.Load() != expectedGen || r.term.Load() != expectedTerm)
	}
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if stale() {
		return ErrFenced
	}
	if lsn == 0 || r.committedLSN.Load() >= lsn {
		if stale() {
			return ErrFenced
		}
		return nil
	}
	if r.fenced.Load() {
		return ErrFenced
	}
	if waiter := r.getReadCommitWaiter(); waiter != nil {
		if err := waiter.WaitCommitted(ctx, lsn); err != nil {
			if !stale() && r.committedLSN.Load() >= lsn {
				return nil
			}
			if stale() {
				return ErrFenced
			}
			return err
		}
		if stale() {
			return ErrFenced
		}
		if r.committedLSN.Load() < lsn {
			r.SetCommittedLSN(lsn)
		}
		if stale() {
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
		r.commitWaitMu.Lock()
		if r.closed.Load() || r.closing.Load() {
			r.commitWaitMu.Unlock()
			return ErrClosed
		}
		if stale() || r.fenced.Load() {
			r.commitWaitMu.Unlock()
			return ErrFenced
		}
		if r.committedLSN.Load() >= lsn {
			r.commitWaitMu.Unlock()
			return nil
		}
		ch := r.commitWaitCh
		r.commitWaitMu.Unlock()

		select {
		case <-ch:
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

// SetCommittedLSN monotonically advances the shard commit point up to
// min(lsn, DurableLSN) without performing disk I/O or synchronous apply.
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

// AdvanceCommit caps verifiedCommitLSN at DurableLSN (or StagedLSN on a
// buffered group-commit primary with T_wal > 0, RF >= 2, !IsAutoSync),
// publishes C into Staging, records min(C, D) in WAL memory so P <= D always
// holds, marks the shard dirty, wakes commit waiters, and wakes the background
// applier. Performs zero disk I/O and zero synchronous Apply work.
func (r *Runtime) AdvanceCommit(verifiedCommitLSN uint64) {
	_ = r.advanceCommitGuarded(verifiedCommitLSN, false, false, 0, 0)
}

func (r *Runtime) advanceCommitGuarded(verifiedCommitLSN uint64, requireOpenPrimary, checkGen bool, expectedStageGen, expectedTerm uint64) error {
	if verifiedCommitLSN == 0 {
		return nil
	}
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	sim.BuggifyYield("shard.commit.before_publish")

	r.stageMu.RLock()
	if r.closed.Load() || r.closing.Load() {
		r.stageMu.RUnlock()
		return ErrClosed
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		r.stageMu.RUnlock()
		return ErrNeedsCatchup
	}
	if requireOpenPrimary && (r.fenced.Load() || r.replicaOnly.Load()) {
		r.stageMu.RUnlock()
		return ErrFenced
	}
	if checkGen && (r.stageGen.Load() != expectedStageGen || r.term.Load() != expectedTerm) {
		r.stageMu.RUnlock()
		return ErrFenced
	}

	target := verifiedCommitLSN
	durable := r.DurableLSN()
	capLSN := durable
	if r.isBufferedPrimaryWAL() && !r.hookDetaching.Load() {
		capLSN = max(capLSN, r.StagedLSN())
	}
	if target > capLSN {
		target = capLSN
	}

	raised := false
	if target > r.committedLSN.Load() {
		r.engine.Staging().AdvanceCommit(target)
		if r.wal != nil {
			if recTarget := min(target, durable); recTarget > 0 {
				r.wal.RecordCommittedLSN(r.shardID, recTarget)
			}
		}
		raised = r.advanceCommittedLSN(target)
		if raised {
			r.markDirty()
		}
	}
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

// PersistCommit durably persists the WAL commit watermark up to
// min(lsn, C, D) and forwards the persisted watermark to Staging.
func (r *Runtime) PersistCommit(lsn uint64) error {
	return r.persistCommit(lsn, true)
}

// PersistCommitAndApply durably persists the WAL commit watermark up to
// min(lsn, C, D) without racing with the background applier, then synchronously
// drains committed records up to that persisted watermark.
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
	if lsn == 0 {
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

	// Forward persisted commit to Staging AFTER releasing RuntimeStage so
	// engines whose SetPersistedCommitLSN acquires higher-rank locks (e.g.
	// QueueColdGate) never violate lockrank, while guarding against concurrent
	// wipe/reset/close via generation and lifecycle checks.
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		return ErrNeedsCatchup
	}
	if r.resetGen.Load() != snapResetGen || r.stageGen.Load() != snapStageGen {
		return nil
	}
	r.engine.Staging().SetPersistedCommitLSN(persisted)
	r.emitTrace("shard.persist_commit.after_wal", "PersistCommit", RecordID{Term: r.term.Load(), LSN: persisted, StageGen: snapStageGen}, nil)

	if wakeApplier && r.applyNeedsPersistedCommit && r.appliedLSN.Load() < persisted {
		r.WakeApplier()
	}
	return nil
}

// FlushWAL forces an immediate Fdatasync of any buffered WAL records.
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
	r.recordDurableCommitInWAL()
	return nil
}
