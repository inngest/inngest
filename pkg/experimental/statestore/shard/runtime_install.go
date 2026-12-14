package shard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// WipeForInstall prepares local engine state for a full snapshot install:
//   - drains active ops and pauses/drains apply
//   - gates concurrent Unfence/UnfenceFollower/AppendTermBarrier across
//     WriteInstallMarker using the escalating/escalateDone latch (off unfenceMu)
//   - writes durable install marker FIRST
//   - calls latchNeedsCatchupAndFenceLocked under unfenceMu unconditionally on
//     BOTH marker-write success AND ErrInstallMarkerIndeterminate
//   - bumps stageGen and drains in-flight stagers via stageMu.Lock()/Unlock()
//     BEFORE wiping local engine files and Staging (preserving resetGen until
//     ResetFromSnapshot appends RecShardReset, matching ShardInstall.tla)
//   - releases WAL floor via ForgetShard if F > 1 so Watermarks().CheckLSNOrder()
//     stays valid immediately after WipeForInstall
//   - NEVER clears healthErr (health clears only on completed install).
func (r *Runtime) WipeForInstall() error {
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	// Gate concurrent Unfence / UnfenceFollower / AppendTermBarrier across
	// WriteInstallMarker without holding RuntimeUnfence across disk I/O, and
	// latch needsCatchup + fence + wake commit/apply waiters BEFORE
	// PauseAndDrainOps so a direct WipeForInstall never deadlocks waiting on an
	// active WithEngine op blocked in Finish (WaitCommitted / waitVisible / FenceCh).
	r.unfenceMu.Lock()
	r.waitEscalationLocked()
	if r.closed.Load() || r.closing.Load() {
		r.unfenceMu.Unlock()
		return ErrClosed
	}
	done := make(chan struct{})
	r.escalating = true
	r.escalateDone = done
	r.wiping.Store(true)
	r.unfenceMu.Unlock()
	defer r.wiping.Store(false)

	cleared := false
	defer func() {
		if !cleared {
			r.unfenceMu.Lock()
			r.escalating = false
			if r.escalateDone == done {
				r.escalateDone = nil
			}
			r.unfenceMu.Unlock()
			close(done)
		}
	}()

	sim.BuggifyYield("shard.install.before_marker")

	var markerErr error
	if markerStore, ok := r.engine.(InstallMarkerStore); ok {
		markerErr = markerStore.WriteInstallMarker()
		if markerErr != nil {
			slog.Warn("shard: write install marker failed during wipe", "shard_id", r.shardID, "err", markerErr)
		}
	}

	r.unfenceMu.Lock()
	r.escalating = false
	if r.escalateDone == done {
		r.escalateDone = nil
	}
	cleared = true
	if markerErr != nil && !errors.Is(markerErr, ErrInstallMarkerIndeterminate) {
		r.unfenceMu.Unlock()
		close(done)
		return markerErr
	}
	// Latch needsCatchup and fenced unconditionally on BOTH marker-write
	// success and ErrInstallMarkerIndeterminate before releasing waiters.
	r.latchNeedsCatchupAndFenceLocked()
	r.unfenceMu.Unlock()
	close(done)

	r.applyStateMu.Lock()
	r.applyCond.Broadcast()
	r.applyStateMu.Unlock()
	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()

	if markerErr != nil {
		return markerErr
	}

	r.PauseAndDrainOps()
	defer r.ResumeOps()

	r.PauseAndDrainApply()
	defer r.ResumeApply()

	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	r.installing.Store(true)

	// Drain in-flight WAL stagers and PersistCommit calls and unconditionally
	// bump stageGen BEFORE wiping local state.
	r.stageMu.Lock()
	r.stageGen.Add(1)
	r.stageMu.Unlock()

	if err := r.engine.WipeLocal(); err != nil {
		r.installing.Store(false)
		return err
	}
	r.wipedForInstall.Store(true)
	r.engine.Staging().Truncate(0)

	r.checkpointLSN.Store(0)
	r.appliedLSN.Store(0)
	r.committedLSN.Store(0)
	r.persistedLSN.Store(0)
	r.replayStart.Store(0)
	r.walLastLSN.Store(0)
	r.unfenceFloor.Store(0)
	// If the shard previously checkpointed past LSN 0 (F > 1), forget it from
	// the shared WAL coordinator now that the install marker is durable so
	// F <= K + 1 holds and healthy shards are not pinned during install.
	if r.walRegistered.Load() && r.reclaimFloor.Load() > 1 {
		if r.walRegistered.Swap(false) {
			r.reclaimFloor.Store(0)
			if r.walCoord != nil {
				r.walCoord.ForgetShard(r.shardID)
			} else if r.wal != nil {
				_ = r.wal.ForgetShard(r.shardID)
			}
		}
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

	r.emitTrace("shard.install.wiped", "InstallStart", RecordID{}, nil)
	r.assertLSNOrder()

	if obs := r.getLifecycleObserver(); obs != nil {
		obs.OnWipeForInstall()
	}
	return nil
}

// ResetFromSnapshot completes a phased snapshot install started by
// WipeForInstall in strict crash-safe order (matching ShardInstall.tla):
//  1. Verify installed snapshot cut consistency AND coveredLSN == snapLSN
//     BEFORE WAL reset or marker removal.
//  2. Append durable RecShardReset(term, snapLSN, prefixHash) and persist
//     snapLSN as committed in WAL; bump resetGen and stageGen.
//  3. Reset coordinator checkpoint and re-register shard AFTER WAL reset.
//  4. Remove durable install marker ONLY AFTER steps 1–3 succeed.
//  5. Set watermarks K=A=C=P=snapLSN, F=snapLSN+1, walRegistered=true.
//  6. Clear installing, needsCatchup, and shard-local healthErr ONLY HERE
//     (never clearing a shared-WAL halt).
func (r *Runtime) ResetFromSnapshot(ctx context.Context, term, snapLSN, prefixHash uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}

	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()

	r.PauseAndDrainOps()
	defer r.ResumeOps()

	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if !r.installing.Load() {
		return fmt.Errorf("statestore/shard: reset from snapshot without active install")
	}

	r.PauseAndDrainApply()
	defer r.ResumeApply()

	sim.BuggifyYield("shard.install.before_verify")

	// Step 1: Verify multi-family cut consistency and exact snapshot LSN match
	// BEFORE touching the WAL or removing the install marker.
	var (
		coveredLSN uint64
		err        error
	)
	if verifier, ok := r.engine.(SnapshotInstallVerifier); ok {
		coveredLSN, err = verifier.VerifyInstalledSnapshot(ctx, snapLSN)
	} else {
		coveredLSN, err = r.engine.Recover(ctx)
	}
	if err != nil {
		return err
	}
	if coveredLSN != snapLSN {
		return fmt.Errorf("statestore/shard: installed snapshot covered LSN %d != expected snapLSN %d", coveredLSN, snapLSN)
	}
	r.emitTrace("shard.install.verified", "InstallVerifyCutAndLSN", RecordID{Term: term, LSN: snapLSN}, nil)

	// Step 2: Unforget in WAL coordinator BEFORE appending RecShardReset so
	// concurrent coordinator Reclaim cannot delete the freshly appended reset
	// segment across Steps 2–5, then append durable RecShardReset +
	// PersistCommittedLSN BEFORE resetting coordinator checkpoint or removing
	// the install marker.
	rollbackInstall := func() {
		r.walRegistered.Store(false)
		r.reclaimFloor.Store(0)
		if r.walCoord != nil {
			r.walCoord.ForgetShard(r.shardID)
		} else if r.wal != nil {
			_ = r.wal.ForgetShard(r.shardID)
		}
		r.replayStart.Store(0)
		r.persistedLSN.Store(0)
		r.committedLSN.Store(0)
		r.broadcastCommitWaiters()
		r.broadcastApplyWaiters()
		r.assertLSNOrder()
	}

	sim.BuggifyYield("shard.install.before_wal_reset")
	if r.walCoord != nil {
		r.walCoord.UnforgetShard(r.shardID)
	}
	r.stageMu.Lock()
	r.stageGen.Add(1)
	r.resetGen.Add(1)
	if r.wal != nil {
		if err := r.wal.AppendShardReset(r.shardID, term, snapLSN, prefixHash); err != nil {
			r.stageMu.Unlock()
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			rollbackInstall()
			return err
		}
		if snapLSN > 0 {
			if err := r.wal.PersistCommittedLSN(r.shardID, snapLSN); err != nil {
				r.stageMu.Unlock()
				if Classify(err) == ClassFatalStorage {
					r.latchHealthErr(err)
				}
				rollbackInstall()
				return err
			}
		}
	}
	r.stageMu.Unlock()
	r.emitTrace("shard.install.wal_reset", "InstallAppendWALReset", RecordID{Term: term, LSN: snapLSN, StageGen: r.stageGen.Load()}, nil)

	// Step 3: Reset WAL coordinator checkpoint STRICTLY AFTER WAL reset
	// succeeded, deferring RegisterShard and publishing reclaimFloor until
	// Step 6 after RemoveInstallMarker succeeds (matching ShardInstall.tla and
	// keeping F <= K + 1 throughout).
	sim.BuggifyYield("shard.install.before_coord_reset")
	var newFloor uint64
	if snapLSN > 0 {
		newFloor = nextFloorLSN(snapLSN)
	}
	if r.walCoord != nil {
		r.walCoord.ResetShardCheckpoint(r.shardID, newFloor)
	} else if r.wal != nil {
		if err := r.wal.SetCheckpoint(r.shardID, newFloor); err != nil {
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			rollbackInstall()
			return err
		}
	}
	r.replayStart.Store(newFloor)
	r.persistedLSN.Store(snapLSN)
	r.committedLSN.Store(snapLSN)
	r.emitTrace("shard.install.coord_reset", "InstallResetCoordinator", RecordID{Term: term, LSN: snapLSN, StageGen: r.stageGen.Load()}, nil)

	// Step 4: Remove durable install marker ONLY AFTER cut verification, WAL
	// reset, and coordinator reset have all succeeded.
	sim.BuggifyYield("shard.install.before_remove_marker")
	if markerStore, ok := r.engine.(InstallMarkerStore); ok {
		if err := markerStore.RemoveInstallMarker(); err != nil {
			// Roll back coordinator registration/watermarks so CheckLSNOrder
			// stays valid and the failed install never pins the shared WAL.
			rollbackInstall()
			return err
		}
	}
	r.emitTrace("shard.install.marker_removed", "InstallRemoveMarker", RecordID{Term: term, LSN: snapLSN, StageGen: r.stageGen.Load()}, nil)

	// Step 5: Publish restored watermarks and Staging state.
	sim.BuggifyYield("shard.install.before_watermarks")
	staging := r.engine.Staging()
	staging.Truncate(snapLSN)
	staging.SetLastLSN(snapLSN)
	staging.SetPersistedCommitLSN(snapLSN)
	if snapLSN > 0 {
		staging.AdvanceCommit(snapLSN)
	}
	if term > 0 {
		r.term.Store(term)
	}
	r.checkpointLSN.Store(snapLSN)
	r.appliedLSN.Store(snapLSN)
	r.committedLSN.Store(snapLSN)
	r.persistedLSN.Store(snapLSN)
	r.replayStart.Store(newFloor)
	r.walLastLSN.Store(snapLSN)
	r.unfenceFloor.Store(snapLSN)
	r.emitTrace("shard.install.watermarks_set", "InstallSetWatermarks", RecordID{Term: r.term.Load(), LSN: snapLSN, StageGen: r.stageGen.Load()}, nil)

	// Step 6: Register shard with WAL coordinator AFTER marker removal and
	// complete install — clear installing, needsCatchup, and ONLY HERE clear
	// shard-local healthErr (shared-WAL halt is never cleared).
	sim.BuggifyYield("shard.install.before_complete")
	if r.walCoord != nil {
		r.walCoord.RegisterShard(r.shardID)
		r.walCoord.ResetShardCheckpoint(r.shardID, newFloor)
	} else if r.wal != nil {
		// Step 3 already unforgot the shard and durably persisted newFloor in
		// wal.ckpt strictly before RemoveInstallMarker; avoid a redundant
		// post-marker SetCheckpoint write here.
		_ = r.wal.UnforgetShard(r.shardID)
	}
	r.reclaimFloor.Store(newFloor)
	r.walRegistered.Store(true)
	r.wipedForInstall.Store(false)
	r.installing.Store(false)
	r.needsCatchup.Store(false)
	r.applyStalled.Store(false)
	r.applyStateMu.Lock()
	r.applyLastErr = nil
	r.applyLastIsValidation = false
	r.applyValidationCommittedLSN = 0
	r.applyValidationAppliedLSN = 0
	r.applyValidationResetGen = 0
	r.applyNeedRetry = false
	r.applyLastStalled = false
	r.applyStateMu.Unlock()
	r.clearHealthErrOnInstallComplete()

	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
	r.markDirty()
	r.emitTrace("shard.install.complete", "InstallComplete", RecordID{Term: r.term.Load(), LSN: snapLSN, StageGen: r.stageGen.Load()}, nil)
	r.assertLSNOrder()

	if obs := r.getLifecycleObserver(); obs != nil {
		obs.OnResetFromSnapshot(snapLSN)
	}
	return nil
}

// AbortSnapshotInstall aborts an in-progress snapshot install while keeping
// the durable install marker, NeedsCatchup, and any latched healthErr intact.
func (r *Runtime) AbortSnapshotInstall() error {
	r.stageGen.Add(1)
	r.resetGen.Add(1)
	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()

	r.PauseAndDrainOps()
	defer r.ResumeOps()

	r.PauseAndDrainApply()
	defer r.ResumeApply()

	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	r.unfenceMu.Lock()
	r.latchNeedsCatchupAndFenceLocked()
	r.unfenceMu.Unlock()
	r.applyStateMu.Lock()
	r.applyLastErr = nil
	r.applyLastIsValidation = false
	r.applyValidationCommittedLSN = 0
	r.applyValidationAppliedLSN = 0
	r.applyValidationResetGen = 0
	r.applyNeedRetry = false
	r.applyLastStalled = false
	r.applyStateMu.Unlock()
	var abortErr error
	if aborter, ok := r.engine.(SnapshotInstallAborter); ok {
		abortErr = aborter.AbortSnapshotInstall()
	}
	r.installing.Store(false)
	sim.BuggifyYield("shard.install.before_abort")
	r.emitTrace("shard.install.aborted", "InstallAbort", RecordID{}, nil)
	r.assertLSNOrder()
	return abortErr
}
