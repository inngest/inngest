package shard

import (
	"context"
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// recoverOnOpen executes the three-step recovery contract defined in
// shard/doc.go and ShardInstall.tla:
//  0. Marker check (quarantine marker / install marker -> finish quarantine or
//     wipe, reset empty, latch needsCatchup).
//  1. Coverage check using durable evidence only (K > D -> quarantine;
//     D == 0 with local data -> quarantine; R > K+1 or resetAnchor > K or
//     firstReplayedLSN > K+1 -> missing prefix wipe + reset + needsCatchup).
//  2. Initial commit: C = InitialCommit(walCommit, P, K, R, D).
//  3. Replay (K, C] into Engine via Staging.Apply, stage uncommitted (C, D]
//     without applying (A <= C), and register with WAL coordinator at initial
//     reclaim floor F = InitialFloor(K, R) (R when R > 0, K + 1 when R == 0).
func (r *Runtime) recoverOnOpen(ctx context.Context) error {
	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	sim.BuggifyYield("shard.recover.start")

	// Step 0: Check leftover durable quarantine / install markers.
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
			if err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, false); err != nil {
				return err
			}
			r.emitTrace("shard.recover.install_marker", "RecoverInstallMarker", RecordID{}, nil)
			return nil
		}
	}

	// Step 1: Open/recover engine durable state to obtain durable checkpoint K.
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
			if eErr := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true); eErr != nil {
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
		r.checkpointLSN.Store(k)
		r.appliedLSN.Store(k)
		r.committedLSN.Store(k)
		r.persistedLSN.Store(k)
		r.walLastLSN.Store(k)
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

	// Step 1a: K > D (or maxPersisted > D) -> WAL behind engine -> quarantine.
	if k > d || maxPersisted > d {
		highLSN := max(k, maxPersisted)
		if err := r.quarantineAndResetLocked(quarStore, hasQuarStore, markerStore, hasMarkerStore, highLSN, d, "RecoverQuarantineKAheadOfD"); err != nil {
			return err
		}
		return nil
	}

	// Step 1b: D == 0 while engine has local data -> WAL lost -> quarantine.
	if d == 0 && hasLocalData {
		if err := r.quarantineAndResetLocked(quarStore, hasQuarStore, markerStore, hasMarkerStore, maxPersisted, d, "RecoverQuarantineWALEmptyWithData"); err != nil {
			return err
		}
		return nil
	}

	// Step 1c: Missing WAL prefix checks (R > K+1, resetAnchor > K, or walMinLSN > K+1 when K < D).
	sim.BuggifyYield("shard.recover.before_coverage")
	if rLSN > 0 && rLSN-1 > k {
		if err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true); err != nil {
			return err
		}
		r.emitTrace("shard.recover.missing_prefix_r", "RecoverMissingPrefixReplayStartGap", RecordID{}, nil)
		return nil
	}
	if hasReset && resetAnc.LSN > k {
		if err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true); err != nil {
			return err
		}
		r.emitTrace("shard.recover.missing_prefix_reset", "RecoverMissingPrefixResetAnchorAhead", RecordID{}, nil)
		return nil
	}
	if k < d && r.wal.PerShardLSN() && walMinLSN > 0 && walMinLSN-1 > k {
		if err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true); err != nil {
			return err
		}
		r.emitTrace("shard.recover.missing_prefix_wal", "RecoverMissingPrefixFirstWALPastK", RecordID{}, nil)
		return nil
	}

	// Step 2: Compute initial commit point via the single canonical formula.
	initC := InitialCommit(walCommit, p, k, rLSN, d)
	if !r.commitTracking.Load() {
		initC = d
	}

	// Coverage checks succeeded; allow the engine to prune post-checkpoint
	// durable writes to K before replay begins.
	if prep, ok := r.engine.(ReplayPreparer); ok {
		if err := prep.PrepareForReplay(ctx); err != nil {
			return err
		}
	}

	// Step 3: Replay records strictly above K up to D.
	// Verify first replayed record LSN <= K + 1 so any missing prefix gap is
	// caught even if WAL segment metadata didn't surface walMinLSN.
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
				// Drain committed records incrementally during startup replay so
				// large WALs stay within the overlay memory budget while keeping
				// wal.ckpt persisted before every engine apply.
				if rec.LSN <= initC && r.replayDrainBytes > 0 && staging.Bytes() >= r.replayDrainBytes {
					staging.AdvanceCommit(rec.LSN)
					r.advanceCommittedLSN(rec.LSN)
					if err := r.applyReplayCommittedLocked(ctx, rec.LSN); err != nil {
						return err
					}
				}
			default:
				staging.SetLastLSN(rec.LSN)
			}
			return nil
		}); err != nil {
			return err
		}
		if missingPrefix || !firstChecked {
			staging.Truncate(0)
			if err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true); err != nil {
				return err
			}
			r.emitTrace("shard.recover.missing_prefix_first_lsn", "RecoverMissingPrefixFirstWALPastK", RecordID{}, nil)
			return nil
		}
	}

	r.walLastLSN.Store(maxSeen)

	// Publish initial commit C and apply ONLY committed records (K, C].
	// Uncommitted suffix (C, D] remains in Staging without being applied (A <= C).
	if initC > 0 {
		staging.AdvanceCommit(initC)
		r.wal.RecordCommittedLSN(r.shardID, initC)
		r.committedLSN.Store(initC)
	}
	if initC > k {
		if err := r.applyReplayCommittedLocked(ctx, initC); err != nil {
			return err
		}
	}
	if !r.commitTracking.Load() && r.autoPersist.Load() && initC > r.PersistedCommittedLSN() {
		if err := r.wal.PersistCommittedLSN(r.shardID, initC); err != nil {
			return err
		}
		persisted := min(r.wal.PersistedCommittedLSN(r.shardID), initC, d)
		r.advancePersistedLSN(persisted)
		staging.SetPersistedCommitLSN(persisted)
	}

	// Compute initial reclaim floor F = InitialFloor(K, R) and register with coordinator.
	initF, err := InitialFloor(k, rLSN)
	if err != nil {
		staging.Truncate(0)
		if eErr := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true); eErr != nil {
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
				return res.Err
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
			// No remaining engine records up to targetC (e.g., term barrier at targetC).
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
	// Write durable quarantine/install markers STRICTLY BEFORE moving/wiping
	// local files so a crash mid-quarantine always finishes quarantine on reopen.
	sim.BuggifyYield("shard.recover.before_quarantine")
	if hasQuarStore {
		if err := quarStore.WriteQuarantineMarker(); err != nil {
			return err
		}
	}
	if hasMarkerStore {
		if err := markerStore.WriteInstallMarker(); err != nil {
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
	if quarStore != nil {
		if err := quarStore.QuarantineLocal(markerLSN, walLSN); err != nil {
			return err
		}
		// Complete enterCatchupEmptyLocked (which writes the durable install
		// marker when supported, wipes local state, appends RecShardReset, and
		// forgets the shard) STRICTLY BEFORE removing the quarantine marker so
		// at least one durable recovery marker remains on disk across every
		// possible crash or error point.
		if err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true); err != nil {
			return err
		}
		sim.BuggifyYield("shard.recover.before_remove_quarantine_marker")
		if err := quarStore.RemoveQuarantineMarker(); err != nil {
			return err
		}
		return nil
	}
	return r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true)
}

func (r *Runtime) enterCatchupEmptyLocked(markerStore InstallMarkerStore, hasMarkerStore bool, writeMarker bool) error {
	if writeMarker && hasMarkerStore {
		if err := markerStore.WriteInstallMarker(); err != nil {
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

	if err := r.engine.WipeLocal(); err != nil {
		return fmt.Errorf("statestore/shard: wipe local state during recovery: %w", err)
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
	r.persistedLSN.Store(0)
	r.walLastLSN.Store(0)
	r.unfenceFloor.Store(0)
	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
	r.assertLSNOrder()
	return nil
}
