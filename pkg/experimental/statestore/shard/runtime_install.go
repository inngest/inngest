package shard

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// installRollbackObserver is optionally implemented by engines that must clear
// tentative verified-snapshot state when ResetFromSnapshot rolls back after
// verification (for example, on WAL reset, checkpoint, or marker removal error).
type installRollbackObserver interface {
	OnInstallRollback()
}

// Wiping reports whether WipeForInstall is currently running.  Read entry
// points check Wiping (directly or through WithEngine) to fail fast with a
// transient error without waiting for the wipe to finish.
func (r *Runtime) Wiping() bool {
	return r.wiping.Load()
}

// WipeForInstall fences the shard before it removes the engine files.  the
// install marker tells the next process to request a snapshot if the transfer
// stops.
func (r *Runtime) WipeForInstall() error {
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	// unfence and term changes must wait for the marker write.  wake callers
	// in Finish before waiting for their engine operations to end.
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
			r.log().Warn("shard: write install marker failed during wipe", "shard_id", r.shardID, "err", markerErr)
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
	// if the marker's state is unknown, a restart can discard these
	// files.  keep the shard fenced until the next install.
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
	if r.keepFS() != nil {
		r.emitTrace("shard.install.marker_written", "InstallWriteMarker", RecordID{}, nil)
	}

	r.PauseAndDrainOps()
	defer r.ResumeOps()

	r.PauseAndDrainApply()
	defer r.ResumeApply()

	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	releaseDrain := r.beginStagedDrain()
	defer releaseDrain()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}

	if err := r.beginWipe(true); err != nil {
		return err
	}
	r.installing.Store(true)

	// wait for writes to the old table before removing its files.
	r.stageMu.Lock()
	r.stageGen.Add(1)
	r.historyResetGen.Add(1)
	r.stageMu.Unlock()

	sim.BuggifyYield("shard.install.before_wipe_local")
	if err := r.engine.WipeLocal(); err != nil {
		r.installing.Store(false)
		r.markDirty()
		return err
	}
	r.wipedForInstall.Store(true)
	r.engine.Staging().Truncate(0)
	r.followerStageFloorLSN.Store(math.MaxUint64)
	r.lastTracedFollowerDurableLSN.Store(0)

	r.checkpointLSN.Store(0)
	r.appliedLSN.Store(0)
	r.committedLSN.Store(0)
	r.quorumLSN.Store(0)
	r.persistedLSN.Store(0)
	r.replayStart.Store(0)
	r.walLastLSN.Store(0)
	r.stagedLSN.Store(0)
	r.unfenceFloor.Store(0)
	r.applyStalled.Store(false)
	// the install marker now protects recovery.  keeping the old floor can
	// prevent other shards from reclaiming WAL segments.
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
	r.clearApplyTransientStateLocked()
	r.applyStateMu.Unlock()

	r.emitTrace("shard.install.wiped", "InstallStart", RecordID{}, nil)
	r.assertLSNOrder()

	if obs := r.getLifecycleObserver(); obs != nil {
		obs.OnWipeForInstall()
	}
	return nil
}

// ResetFromSnapshot accepts the installed files only if they cover
// snapLSN.  the install marker must stay on disk until the WAL and checkpoint
// match those files.  the shard rejoins the shared WAL after marker removal.
func (r *Runtime) ResetFromSnapshot(ctx context.Context, term, snapLSN, prefixHash uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if !r.installing.Load() {
		return fmt.Errorf("statestore/shard: reset from snapshot without active install")
	}

	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()

	r.PauseAndDrainOps()
	defer r.ResumeOps()

	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	releaseDrain := r.beginStagedDrain()
	defer releaseDrain()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if !r.installing.Load() {
		return fmt.Errorf("statestore/shard: reset from snapshot without active install")
	}
	if snapLSN > 0 && prefixHash == 0 {
		return fmt.Errorf("statestore/shard: shard %d snapshot reset at lsn %d missing PrefixHash: %w",
			r.shardID, snapLSN, wal.ErrPrefixHashMismatch)
	}

	r.PauseAndDrainApply()
	defer r.ResumeApply()

	sim.BuggifyYield("shard.install.before_verify")

	manifest := SnapshotCutManifest{
		Term:       term,
		SnapLSN:    snapLSN,
		PrefixHash: prefixHash,
	}

	// Open installed file families, then verify cross-family cut consistency
	// and snapshot LSN strictly before appending RecShardReset or removing the
	// install marker.  a different LSN would cause replay to skip records or
	// apply them twice.
	var (
		coveredLSN uint64
		err        error
	)
	switch v := r.engine.(type) {
	case SnapshotCutVerifier:
		var opened any
		opened, err = v.OpenInstalledSnapshot(ctx, manifest)
		if err != nil {
			return err
		}
		sim.BuggifyYield("shard.install.before_verify_cut")
		coveredLSN, err = v.VerifyCut(ctx, manifest, opened)
	case SnapshotInstallVerifier:
		sim.BuggifyYield("shard.install.before_verify_cut")
		coveredLSN, err = v.VerifyInstalledSnapshot(ctx, snapLSN)
	default:
		sim.BuggifyYield("shard.install.before_verify_cut")
		coveredLSN, err = r.engine.Recover(ctx)
	}
	if err != nil {
		return err
	}
	if coveredLSN != snapLSN {
		return fmt.Errorf("statestore/shard: installed snapshot covered LSN %d != expected snapLSN %d", coveredLSN, snapLSN)
	}
	r.emitTrace("shard.install.verified", "InstallVerifyCutAndLSN", RecordID{Term: term, LSN: snapLSN}, nil)

	// protect the segment that contains RecShardReset from reclamation during
	// installation.  a failed install leaves the marker in place so the shard
	// can release the segment again.
	rollbackInstall := func() {
		r.walRegistered.Store(false)
		r.reclaimFloor.Store(0)
		if r.walCoord != nil {
			r.walCoord.ForgetShard(r.shardID)
		} else if r.wal != nil {
			_ = r.wal.ForgetShard(r.shardID)
		}
		r.replayStart.Store(0)
		r.checkpointLSN.Store(0)
		r.appliedLSN.Store(0)
		r.persistedLSN.Store(0)
		r.committedLSN.Store(0)
		r.quorumLSN.Store(0)
		if obs, ok := r.engine.(installRollbackObserver); ok {
			obs.OnInstallRollback()
		}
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
	r.historyResetGen.Add(1)
	if r.wal != nil {
		if err := r.wal.AppendShardReset(r.shardID, term, snapLSN, prefixHash); err != nil {
			r.stageMu.Unlock()
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			rollbackInstall()
			return err
		}
	}
	r.stageMu.Unlock()
	r.emitTrace("shard.install.wal_reset", "InstallAppendWALReset", RecordID{Term: term, LSN: snapLSN, StageGen: r.stageGen.Load()}, nil)

	// the new replay position is safe only after the WAL has the reset
	// record.  order per N13: coordinator reset first, then persist commit.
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
	if r.wal != nil && snapLSN > 0 {
		if err := r.wal.PersistCommittedLSN(r.shardID, snapLSN); err != nil {
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			rollbackInstall()
			return err
		}
	}
	// raise K/C/P before publishing R so R <= K+1 is true at every intermediate
	// instant and in every emitted install trace event.
	r.quorumLSN.Store(snapLSN)
	r.committedLSN.Store(snapLSN)
	r.persistedLSN.Store(snapLSN)
	r.checkpointLSN.Store(snapLSN)
	r.replayStart.Store(newFloor)
	r.emitTrace("shard.install.coord_reset", "InstallResetCoordinator", RecordID{Term: term, LSN: snapLSN, StageGen: r.stageGen.Load()}, nil)

	// after marker removal the next process uses these files for recovery.
	sim.BuggifyYield("shard.install.before_remove_marker")
	if markerStore, ok := r.engine.(InstallMarkerStore); ok {
		if err := r.endWipe(); err != nil {
			r.log().Warn("shard: remove wipe marker failed during snapshot reset", "shard_id", r.shardID, "err", err)
			// install.inprogress was never touched and remains durable on disk,
			// so rolling back and releasing WAL segments is safe.
			rollbackInstall()
			return err
		}
		if r.keepFS() != nil {
			r.emitTrace("shard.install.end_wipe", "InstallEndWipe", RecordID{Term: term, LSN: snapLSN, StageGen: r.stageGen.Load()}, nil)
		}
		sim.BuggifyYield("shard.install.after_end_wipe")
		if err := markerStore.RemoveInstallMarker(); err != nil {
			r.log().Warn("shard: remove install marker failed during snapshot reset", "shard_id", r.shardID, "err", err)
			// RemoveInstallMarker may have unlinked install.inprogress before
			// SyncDir failed, while the WAL already contains RecShardReset(snapLSN).
			// Best-effort re-write the marker now so recovery and any subsequent
			// AbortSnapshotInstall see a durable marker on disk.
			if reWriteErr := markerStore.WriteInstallMarker(); reWriteErr != nil {
				r.log().Warn("shard: re-write install marker failed after remove error during snapshot reset",
					"shard_id", r.shardID, "err", reWriteErr)
				// Without a durable install marker on disk, forgetting the shard
				// would allow another shard to reclaim the WAL segment containing
				// RecShardReset(snapLSN) while the verified snapshot remains on
				// disk. Keep the shard registered at newFloor (matching
				// ShardInstall.tla InstallAbortMarkerUnavailable) so crash
				// recovery can reopen cleanly at snapLSN or a later reclaim pass
				// can write the marker and release the floor.
				if r.walCoord != nil {
					r.walCoord.RegisterShard(r.shardID)
					r.walCoord.ResetShardCheckpoint(r.shardID, newFloor)
				} else if r.wal != nil {
					_ = r.wal.UnforgetShard(r.shardID)
				}
				r.appliedLSN.Store(snapLSN)
				r.stagedLSN.Store(snapLSN)
				r.walLastLSN.Store(snapLSN)
				r.storeReclaimFloorPinned(newFloor)
				r.wipedForInstall.Store(false)
				r.walRegistered.Store(true)
				r.broadcastCommitWaiters()
				r.broadcastApplyWaiters()
				r.markDirty()
				r.assertLSNOrder()
				return err
			}
			// the marker is durably restored; the shard still needs a snapshot
			// and can safely release its WAL segments.
			rollbackInstall()
			return err
		}
	}
	r.emitTrace("shard.install.marker_removed", "InstallRemoveMarker", RecordID{Term: term, LSN: snapLSN, StageGen: r.stageGen.Load()}, nil)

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
	r.stagedLSN.Store(snapLSN)
	r.walLastLSN.Store(snapLSN)
	r.quorumLSN.Store(snapLSN)
	r.committedLSN.Store(snapLSN)
	r.persistedLSN.Store(snapLSN)
	r.appliedLSN.Store(snapLSN)
	r.checkpointLSN.Store(snapLSN)
	r.replayStart.Store(newFloor)
	r.unfenceFloor.Store(snapLSN)
	r.followerStageFloorLSN.Store(math.MaxUint64)
	r.lastTracedFollowerDurableLSN.Store(snapLSN)
	r.emitTrace("shard.install.watermarks_set", "InstallSetWatermarks", RecordID{Term: r.term.Load(), LSN: snapLSN, StageGen: r.stageGen.Load()}, nil)

	// a completed install clears only this shard's error.  a halted WAL still
	// blocks every shard that uses it.
	sim.BuggifyYield("shard.install.before_complete")
	if r.walCoord != nil {
		r.walCoord.RegisterShard(r.shardID)
		r.walCoord.ResetShardCheckpoint(r.shardID, newFloor)
	} else if r.wal != nil {
		// wal.ckpt already contains newFloor.  a second write here can fail
		// after the install marker is gone.
		_ = r.wal.UnforgetShard(r.shardID)
	}
	r.storeReclaimFloorPinned(newFloor)
	r.walRegistered.Store(true)
	r.wipedForInstall.Store(false)
	r.installing.Store(false)
	r.needsCatchup.Store(false)
	r.applyStalled.Store(false)
	r.applyStateMu.Lock()
	r.clearApplyTransientStateLocked()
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

// AbortSnapshotInstall keeps the install marker and the shard error.  the next
// process must reject the incomplete files.
func (r *Runtime) AbortSnapshotInstall() error {
	r.stageGen.Add(1)
	r.resetGen.Add(1)
	r.historyResetGen.Add(1)
	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()

	r.PauseAndDrainOps()
	defer r.ResumeOps()

	r.PauseAndDrainApply()
	defer r.ResumeApply()

	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	releaseDrain := r.beginStagedDrain()
	defer releaseDrain()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	r.unfenceMu.Lock()
	r.latchNeedsCatchupAndFenceLocked()
	r.unfenceMu.Unlock()
	r.applyStateMu.Lock()
	r.clearApplyTransientStateLocked()
	r.applyStateMu.Unlock()
	var abortErr error
	// Never delete installed snapshot files unless install.inprogress is
	// guaranteed durable on disk. If RemoveInstallMarker unlinked the marker
	// and failed after RecShardReset(snapLSN) was appended, wiping snapshot
	// files without restoring the marker would make recovery reopen an empty
	// shard at snapLSN with NeedsCatchup == false.
	hasMarkerStore := false
	markerOK := true
	if markerStore, ok := r.engine.(InstallMarkerStore); ok {
		hasMarkerStore = true
		if markerErr := markerStore.WriteInstallMarker(); markerErr != nil {
			r.log().Warn("shard: write install marker failed during abort; preserving installed snapshot data",
				"shard_id", r.shardID, "err", markerErr)
			abortErr = markerErr
			markerOK = false
		} else if wipeErr := r.beginWipe(false); wipeErr != nil {
			abortErr = wipeErr
			markerOK = false
		}
	}
	if markerOK {
		if aborter, ok := r.engine.(SnapshotInstallAborter); ok {
			abortErr = aborter.AbortSnapshotInstall()
		}
		if obs, ok := r.engine.(installRollbackObserver); ok {
			obs.OnInstallRollback()
		}
		// Now that the durable install marker is confirmed on disk and any
		// staged snapshot files have been removed, release any WAL floor (> 1)
		// pinned during an earlier ResetFromSnapshot marker-restore failure
		// (matching WipeForInstall and ShardInstall.tla InstallAbortRestoreMarkerAndWipe).
		// WAL-only engines without an InstallMarkerStore must never ForgetShard.
		if hasMarkerStore && markerOK && r.walRegistered.Load() && r.reclaimFloor.Load() > 1 {
			if r.walRegistered.Swap(false) {
				r.reclaimFloor.Store(0)
				if r.walCoord != nil {
					r.walCoord.ForgetShard(r.shardID)
				} else if r.wal != nil {
					_ = r.wal.ForgetShard(r.shardID)
				}
				r.wipedForInstall.Store(true)
				r.replayStart.Store(0)
				r.checkpointLSN.Store(0)
				r.appliedLSN.Store(0)
				r.persistedLSN.Store(0)
				r.committedLSN.Store(0)
				r.quorumLSN.Store(0)
				r.walLastLSN.Store(0)
				r.stagedLSN.Store(0)
				r.unfenceFloor.Store(0)
			}
		}
	}
	r.installing.Store(false)
	sim.BuggifyYield("shard.install.before_abort")
	r.emitTrace("shard.install.aborted", "InstallAbort", RecordID{}, nil)
	r.assertLSNOrder()
	return abortErr
}
