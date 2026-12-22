package shard

import (
	"context"
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// recoverOnOpen checks that the WAL covers the records missing from the engine
// checkpoint.  replay needs that prefix to reconstruct committed state before
// the shard can serve requests.
func (r *Runtime) recoverOnOpen(ctx context.Context) error {
	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	sim.BuggifyYield("shard.recover.start")

	// a marker takes precedence over the engine files.  a crash can leave
	// only part of a snapshot on disk.
	quarStore, hasQuarStore := r.engine.(QuarantineMarkerStore)
	markerStore, hasMarkerStore := r.engine.(InstallMarkerStore)

	if hasQuarStore {
		hasQM, err := quarStore.HasQuarantineMarker()
		if err != nil {
			return err
		}
		if hasQM {
			if err := r.finishQuarantineStartupLocked(quarStore, markerStore, hasMarkerStore, 0, 0); err != nil {
				return err
			}
			r.emitTrace("shard.recover.quarantine_marker", "RecoverQuarantineMarker", RecordID{}, nil)
			return nil
		}
	}
	if hasMarkerStore {
		hasIM, err := markerStore.HasInstallMarker()
		if err != nil {
			return err
		}
		if hasIM {
			if err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, false, 0, "install marker"); err != nil {
				return err
			}
			r.emitTrace("shard.recover.install_marker", "RecoverInstallMarker", RecordID{}, nil)
			return nil
		}
	}

	k, err := r.engine.Recover(ctx)
	if err != nil {
		if errors.Is(err, ErrNeedsCatchup) {
			if hasQuarStore {
				if hasQM, qErr := quarStore.HasQuarantineMarker(); qErr == nil && hasQM {
					if err := r.finishQuarantineStartupLocked(quarStore, markerStore, hasMarkerStore, 0, 0); err != nil {
						return err
					}
					r.emitTrace("shard.recover.quarantine_marker", "RecoverQuarantineMarker", RecordID{}, nil)
					return nil
				}
			}
			if eErr := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true, 0, err.Error()); eErr != nil {
				return eErr
			}
			r.emitTrace("shard.recover.install_marker", "RecoverInstallMarker", RecordID{}, nil)
			return nil
		}
		return err
	}

	hasLocalData := k > 0
	if ldc, ok := r.engine.(LocalDataChecker); ok {
		ld, ldErr := ldc.HasLocalData()
		if ldErr != nil {
			return ldErr
		}
		if ld {
			hasLocalData = true
		}
	}
	maxPersisted := k
	if mp, ok := r.engine.(MaxPersistedLSNProvider); ok {
		if m := mp.MaxPersistedLSN(); m > maxPersisted {
			maxPersisted = m
		}
	}

	if r.wal == nil {
		if prep, ok := r.engine.(ReplayPreparer); ok {
			if err := prep.PrepareForReplay(ctx); err != nil {
				return err
			}
		}
		r.stagedLSN.Store(k)
		r.walLastLSN.Store(k)
		r.quorumLSN.Store(k)
		r.committedLSN.Store(k)
		r.persistedLSN.Store(k)
		r.appliedLSN.Store(k)
		r.checkpointLSN.Store(k)
		initF := nextFloorLSN(k)
		r.reclaimFloor.Store(initF)
		r.walRegistered.Store(true)
		r.emitTrace("shard.recover.complete", "RecoverZeroEmpty", RecordID{LSN: k}, nil)
		r.assertLSNOrder()
		return nil
	}

	if err := r.wal.Flush(); err != nil {
		return err
	}

	walSt, _ := r.wal.ShardState(r.shardID)
	d := walSt.DurableLSN
	rLSN := r.wal.Checkpoint(r.shardID)
	p := r.wal.PersistedCommittedLSN(r.shardID)
	walCommit := r.wal.CommittedLSN(r.shardID)
	resetAnc, hasReset := r.wal.ShardResetAnchor(r.shardID)
	walMinLSN := r.wal.ShardMinRetainedLSN(r.shardID)

	if walSt.LastTerm > r.term.Load() {
		r.term.Store(walSt.LastTerm)
	}

	// cold files can contain records beyond the last checkpoint.  keep them
	// for inspection if the WAL ends before those records.
	if k > d || maxPersisted > d {
		highLSN := max(k, maxPersisted)
		if err := r.quarantineAndResetLocked(quarStore, hasQuarStore, markerStore, hasMarkerStore, highLSN, d, "RecoverQuarantineKAheadOfD"); err != nil {
			return err
		}
		return nil
	}

	// local data with no WAL history also requires quarantine, even at K = 0.
	if d == 0 && hasLocalData {
		if err := r.quarantineAndResetLocked(quarStore, hasQuarStore, markerStore, hasMarkerStore, maxPersisted, d, "RecoverQuarantineWALEmptyWithData"); err != nil {
			return err
		}
		return nil
	}

	// a gap after the checkpoint requires a snapshot.  replay cannot
	// reconstruct records that the WAL no longer contains.
	sim.BuggifyYield("shard.recover.before_coverage")
	if rLSN > 0 && rLSN-1 > k {
		if err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true, k, "records are missing before the WAL replay start"); err != nil {
			return err
		}
		r.emitTrace("shard.recover.missing_prefix_r", "RecoverMissingPrefixReplayStartGap", RecordID{}, nil)
		return nil
	}
	if hasReset && resetAnc.LSN > k {
		if err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true, k, "WAL reset is ahead of the checkpoint"); err != nil {
			return err
		}
		r.emitTrace("shard.recover.missing_prefix_reset", "RecoverMissingPrefixResetAnchorAhead", RecordID{}, nil)
		return nil
	}
	if k < d && r.wal.PerShardLSN() && walMinLSN > 0 && walMinLSN-1 > k {
		if err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true, k, "records are missing before the first WAL record"); err != nil {
			return err
		}
		r.emitTrace("shard.recover.missing_prefix_wal", "RecoverMissingPrefixFirstWALPastK", RecordID{}, nil)
		return nil
	}

	// a local shard without commit tracking treats every synced WAL record as
	// committed.
	initC := InitialCommit(walCommit, p, k, rLSN, d)
	if !r.commitTracking.Load() {
		initC = d
	}

	// pruning before the coverage check can hide evidence of a lost WAL.
	if prep, ok := r.engine.(ReplayPreparer); ok {
		if err := prep.PrepareForReplay(ctx); err != nil {
			return err
		}
	}

	// check the first record during replay as well.  segment metadata alone
	// does not prove that the WAL still contains it.
	sim.BuggifyYield("shard.recover.before_replay")
	staging := r.engine.Staging()
	initP := min(max(p, k), d)
	staging.SetPersistedCommitLSN(initP)
	if k > 0 {
		staging.SetLastLSN(k)
	}
	r.checkpointLSN.Store(k)
	r.appliedLSN.Store(k)
	r.persistedLSN.Store(initP)

	var (
		firstChecked  bool
		missingPrefix bool
		maxSeen       = max(d, k)
	)
	if k < d {
		fromLSN := k + 1
		if err := r.wal.ReplayShardRange(r.shardID, fromLSN, d, func(rec wal.Record) error {
			if !firstChecked {
				firstChecked = true
				if r.wal.PerShardLSN() && rec.LSN > fromLSN {
					missingPrefix = true
					return nil
				}
				if !r.wal.PerShardLSN() && rLSN < fromLSN && (!hasReset || resetAnc.LSN != k) && r.wal.OldestRetainedLSN() > fromLSN {
					missingPrefix = true
					return nil
				}
			}
			if missingPrefix {
				return nil
			}
			if rec.Term > r.term.Load() {
				r.term.Store(rec.Term)
			}
			if rec.LSN > maxSeen {
				maxSeen = rec.LSN
			}
			switch rec.Type {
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
			case r.recordType:
				if addErr := staging.Add(rec.LSN, rec.Payload); addErr != nil {
					return addErr
				}
				// apply committed records in batches so the overlay need
				// not prevent WAL reclamation.
				if rec.LSN <= initC && r.replayDrainBytes > 0 && staging.Bytes() >= r.replayDrainBytes {
					staging.AdvanceCommit(rec.LSN)
					r.advanceQuorumLSN(rec.LSN)
					r.advanceCommittedLSN(rec.LSN)
					if err := r.applyReplayCommittedLocked(ctx, rec.LSN); err != nil {
						return err
					}
				}
			case wal.RecShardReset, wal.RecShardTruncate, wal.RecCheckpoint:
				staging.SetLastLSN(rec.LSN)
			default:
				return fmt.Errorf("%w: shard %d unexpected WAL record type %s (expected %s) at lsn %d",
					wal.ErrInvalidRecord, r.shardID, rec.Type, r.recordType, rec.LSN)
			}
			return nil
		}); err != nil {
			return err
		}
		if missingPrefix || !firstChecked {
			staging.Truncate(0)
			if err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true, k, "records are missing before the first WAL record"); err != nil {
				return err
			}
			r.emitTrace("shard.recover.missing_prefix_first_lsn", "RecoverMissingPrefixFirstWALPastK", RecordID{}, nil)
			return nil
		}
	}

	r.stagedLSN.Store(maxSeen)
	r.walLastLSN.Store(maxSeen)

	// keep records above initC staged until replication commits or discards
	// them.
	if initC > 0 {
		staging.AdvanceCommit(initC)
		r.advanceQuorumLSN(initC)
		r.committedLSN.Store(initC)
		r.wal.RecordCommittedLSN(r.shardID, initC)
	}
	if initC > k {
		if err := r.applyReplayCommittedLocked(ctx, initC); err != nil {
			return err
		}
	}
	if !r.commitTracking.Load() && r.autoPersist && initC > r.PersistedCommittedLSN() {
		if err := r.wal.PersistCommittedLSN(r.shardID, initC); err != nil {
			return err
		}
		persisted := min(r.wal.PersistedCommittedLSN(r.shardID), initC, d)
		r.advancePersistedLSN(persisted)
		staging.SetPersistedCommitLSN(persisted)
	}

	initF, err := InitialFloor(k, rLSN)
	if err != nil {
		staging.Truncate(0)
		if eErr := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true, k, err.Error()); eErr != nil {
			return eErr
		}
		r.emitTrace("shard.recover.missing_prefix_r", "RecoverMissingPrefixReplayStartGap", RecordID{}, nil)
		return nil
	}

	if r.walCoord != nil {
		r.walCoord.RegisterShard(r.shardID)
		r.walCoord.ResetShardCheckpoint(r.shardID, initF)
	}
	r.replayStart.Store(rLSN)
	r.reclaimFloor.Store(initF)
	r.walRegistered.Store(true)
	r.wipedForInstall.Store(false)

	action := "RecoverReplayFromCheckpoint"
	switch {
	case k == 0 && !hasLocalData && d == 0:
		action = "RecoverZeroEmpty"
	case rLSN == 0 && d > 0:
		action = "RecoverZeroRNoCkpt"
	case rLSN == 1 && k == 0 && !hasLocalData && d > 0:
		action = "RecoverZeroKFromStart"
	case rLSN > 0 && k == d && d > 0:
		action = "RecoverCleanUpToDate"
	}
	r.emitTrace("shard.recover.complete", action, RecordID{
		Term: r.term.Load(),
		LSN:  r.appliedLSN.Load(),
	}, nil)
	if r.HasPendingReclaim() || r.committedLSN.Load() > r.PersistedCommittedLSN() || r.appliedLSN.Load() > 0 {
		r.markDirty()
	}
	r.assertLSNOrder()
	return nil
}

func (r *Runtime) applyReplayCommittedLocked(ctx context.Context, targetC uint64) error {
	staging := r.engine.Staging()
	stalledSpill := false
	for r.appliedLSN.Load() < targetC {
		upTo := targetC
		if r.applyNeedsPersistedCommit {
			persisted := r.PersistedCommittedLSN()
			if persisted < targetC {
				if r.wal != nil {
					if err := r.wal.PersistCommittedLSN(r.shardID, targetC); err != nil {
						return err
					}
					persisted = min(r.wal.PersistedCommittedLSN(r.shardID), targetC, r.DurableLSN())
				} else {
					persisted = targetC
				}
				r.advancePersistedLSN(persisted)
				staging.SetPersistedCommitLSN(persisted)
			}
			upTo = min(targetC, persisted)
		}

		prevA := r.appliedLSN.Load()
		res := staging.Apply(upTo)
		if res.AppliedThrough > prevA {
			r.advanceAppliedLSN(min(res.AppliedThrough, upTo))
			stalledSpill = false
		}
		if res.NeedPersistedCommit > 0 {
			if stalledSpill && r.appliedLSN.Load() <= prevA {
				if res.Err != nil {
					return res.Err
				}
				return fmt.Errorf("statestore/shard: replay headroom spill stalled at LSN %d (target %d)", r.appliedLSN.Load(), upTo)
			}
			pTarget := min(res.NeedPersistedCommit, targetC, r.DurableLSN())
			persisted := pTarget
			if r.wal != nil && pTarget > 0 {
				if err := r.wal.PersistCommittedLSN(r.shardID, pTarget); err != nil {
					return err
				}
				persisted = min(r.wal.PersistedCommittedLSN(r.shardID), targetC, r.DurableLSN())
			}
			if persisted > 0 {
				r.advancePersistedLSN(persisted)
				staging.SetPersistedCommitLSN(persisted)
			}
			if err := r.engine.SpillForHeadroom(ctx, persisted); err != nil {
				return err
			}
			stalledSpill = true
			continue
		}
		stalledSpill = false
		if res.Err != nil {
			return res.Err
		}
		if res.Stalled {
			return fmt.Errorf("statestore/shard: replay apply stalled at LSN %d (target %d)", r.appliedLSN.Load(), upTo)
		}
		if res.Partial {
			continue
		}
		if r.appliedLSN.Load() == prevA {
			// a term barrier takes an LSN without adding an engine record.
			r.advanceAppliedLSN(upTo)
			break
		}
	}
	return nil
}

func (r *Runtime) quarantineAndResetLocked(
	quarStore QuarantineMarkerStore,
	hasQuarStore bool,
	markerStore InstallMarkerStore,
	hasMarkerStore bool,
	markerLSN, walLSN uint64,
	detectAction string,
) error {
	// a crash while moving files must leave a marker that tells the next
	// process to finish quarantine.
	sim.BuggifyYield("shard.recover.before_quarantine")
	if hasQuarStore {
		if err := quarStore.WriteQuarantineMarker(); err != nil {
			return err
		}
	}
	if hasMarkerStore {
		if err := markerStore.WriteInstallMarker(); err != nil {
			r.log().Warn("shard: write install marker failed during quarantine", "shard_id", r.shardID, "err", err)
			return err
		}
	}
	r.emitTrace("shard.recover.quarantine_detect", detectAction, RecordID{}, map[string]any{
		"markerLSN": markerLSN,
		"walLSN":    walLSN,
	})
	sim.BuggifyYield("shard.recover.before_quarantine_finish")
	if err := r.finishQuarantineStartupLocked(quarStore, markerStore, hasMarkerStore, markerLSN, walLSN); err != nil {
		return err
	}
	r.emitTrace("shard.recover.quarantine_done", "QuarantineMoveFilesAndFinish", RecordID{}, nil)
	return nil
}

func (r *Runtime) finishQuarantineStartupLocked(
	quarStore QuarantineMarkerStore,
	markerStore InstallMarkerStore,
	hasMarkerStore bool,
	markerLSN, walLSN uint64,
) error {
	const reason = "local data is ahead of the WAL"
	if quarStore != nil {
		keep, err := r.keepsLocalData()
		if err != nil {
			return err
		}
		if !keep {
			if err := quarStore.QuarantineLocal(markerLSN, walLSN); err != nil {
				return err
			}
		}
		// keep the quarantine marker until the install marker protects the
		// empty shard.  a crash between these writes must still require a
		// snapshot.
		if err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true, markerLSN, reason); err != nil {
			return err
		}
		sim.BuggifyYield("shard.recover.before_remove_quarantine_marker")
		if err := quarStore.RemoveQuarantineMarker(); err != nil {
			return err
		}
		return nil
	}
	return r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true, markerLSN, reason)
}

// enterCatchupEmptyLocked leaves the shard empty in memory and waits for a
// snapshot. It deletes local files only if an install had started
// (wipe.started is present) or the engine cannot keep them.
func (r *Runtime) enterCatchupEmptyLocked(markerStore InstallMarkerStore, hasMarkerStore bool, writeMarker bool, checkpointLSN uint64, reason string) error {
	if writeMarker && hasMarkerStore {
		if err := markerStore.WriteInstallMarker(); err != nil {
			r.log().Warn("shard: write install marker failed entering catchup", "shard_id", r.shardID, "err", err)
			return err
		}
	}

	r.unfenceMu.Lock()
	r.needsCatchup.Store(true)
	r.fenced.Store(true)
	if !r.fenceChClosed {
		close(r.fenceCh)
		r.fenceChClosed = true
	}
	r.unfenceMu.Unlock()

	keep, err := r.keepsLocalData()
	if err != nil {
		return err
	}
	if keep {
		// The reset below hides these records in the shared WAL.
		if err := r.saveKeptLocked(reason, checkpointLSN); err != nil {
			return err
		}
		if err := r.engine.(LocalDataKeeper).KeepLocal(); err != nil {
			return fmt.Errorf("statestore/shard: close local state during recovery: %w", err)
		}
	} else {
		if fs := r.keepFS(); fs != nil {
			r.kept.Store(nil)
			if err := removeKept(fs); err != nil {
				return fmt.Errorf("statestore/shard: remove kept state during recovery: %w", err)
			}
		}
		if err := r.engine.WipeLocal(); err != nil {
			return fmt.Errorf("statestore/shard: wipe local state during recovery: %w", err)
		}
	}
	r.engine.Staging().Truncate(0)

	if r.wal != nil {
		if err := r.wal.AppendShardReset(r.shardID, 0, 0, 0); err != nil {
			return err
		}
	}
	if r.walCoord != nil {
		r.walCoord.ForgetShard(r.shardID)
	} else if r.wal != nil {
		_ = r.wal.ForgetShard(r.shardID)
	}

	r.term.Store(0)
	r.stageGen.Add(1)
	r.resetGen.Add(1)
	r.wipedForInstall.Store(false)
	r.walRegistered.Store(false)
	r.reclaimFloor.Store(0)
	r.replayStart.Store(0)
	r.checkpointLSN.Store(0)
	r.appliedLSN.Store(0)
	r.committedLSN.Store(0)
	r.quorumLSN.Store(0)
	r.persistedLSN.Store(0)
	r.walLastLSN.Store(0)
	r.stagedLSN.Store(0)
	r.unfenceFloor.Store(0)
	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
	r.assertLSNOrder()
	return nil
}
