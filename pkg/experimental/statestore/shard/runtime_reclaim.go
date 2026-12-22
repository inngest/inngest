package shard

import (
	"context"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// ReclaimWAL advances the WAL floor only for a complete checkpoint that still
// belongs to the shard.  a deferred checkpoint leaves the records available
// for replay.
func (r *Runtime) ReclaimWAL(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if !r.needsCatchup.Load() {
		if err := r.UnhealthyError(); err != nil {
			return err
		}
	}

	if err := r.reclaimMu.LockContext(ctx); err != nil {
		return err
	}
	defer r.reclaimMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	// a shard that needs a snapshot can release its WAL records even after a
	// storage failure.  otherwise it blocks reclamation for healthy shards.
	if r.needsCatchup.Load() {
		r.applyMu.Lock()
		defer r.applyMu.Unlock()
		r.releaseWALForNeedsCatchupLocked()
		return nil
	}
	if err := r.UnhealthyError(); err != nil {
		return err
	}
	if r.installing.Load() {
		return nil
	}
	// a fenced follower in catchup must move its WAL floor, else the shared
	// WAL keeps every segment from the fence on and the byte trigger forgets
	// the shard.  a fenced former primary can contain applied records that a
	// truncate removes, so it does not checkpoint them.
	if r.fenced.Load() && r.appliedLSN.Load() > r.committedLSN.Load() {
		return nil
	}

	snapStageGen := r.stageGen.Load()
	snapResetGen := r.resetGen.Load()
	snapHistoryResetGen := r.historyResetGen.Load()
	if r.resetting.Load() {
		r.markDirty()
		return nil
	}
	var walResetGen, coordResetGen, coordHardResetGen uint64
	if r.wal != nil {
		walResetGen = r.wal.ShardResetGen(r.shardID)
	}
	if r.walCoord != nil {
		coordResetGen = r.walCoord.ShardResetGen(r.shardID)
		coordHardResetGen = r.walCoord.ShardHardResetGen(r.shardID)
	}

	sim.BuggifyYield("shard.reclaim.before_start")
	r.emitTrace("shard.reclaim.start", "ReclaimStart", RecordID{
		Term:     r.term.Load(),
		LSN:      r.checkpointLSN.Load(),
		StageGen: snapStageGen,
	}, nil)

	// recovery trusts the checkpoint.  save its commit point before the
	// engine writes records outside the WAL.
	persistCommit := func(target uint64) (uint64, error) {
		if r.closed.Load() || r.closing.Load() {
			return 0, ErrClosed
		}
		if r.needsCatchup.Load() || r.installing.Load() {
			return 0, ErrNeedsCatchup
		}
		if err := r.UnhealthyError(); err != nil {
			return 0, err
		}
		bounded := min(target, r.committedLSN.Load(), r.DurableLSN())
		if bounded == 0 {
			return r.PersistedCommittedLSN(), nil
		}
		persisted := bounded
		if r.wal != nil {
			r.recordDurableCommitInWAL()
			if err := r.wal.PersistCommittedLSN(r.shardID, bounded); err != nil {
				if Classify(err) == ClassFatalStorage {
					r.latchHealthErr(err)
				}
				return 0, err
			}
			persisted = min(r.wal.PersistedCommittedLSN(r.shardID), r.committedLSN.Load(), r.DurableLSN())
		}
		r.advancePersistedLSN(persisted)
		r.engine.Staging().SetPersistedCommitLSN(persisted)
		return persisted, nil
	}

	r.recordDurableCommitInWAL()
	applied := r.appliedLSN.Load()
	if applied > r.PersistedCommittedLSN() {
		if _, err := persistCommit(applied); err != nil {
			return err
		}
	}

	upTo := min(r.appliedLSN.Load(), r.PersistedCommittedLSN(), r.committedLSN.Load(), r.DurableLSN())

	sim.BuggifyYield("shard.reclaim.before_checkpoint")

	res := r.engine.Checkpoint(ctx, upTo, persistCommit)
	if res.Deferred {
		r.emitTrace("shard.reclaim.deferred", "ReclaimCheckpointDeferred", RecordID{
			Term:     r.term.Load(),
			LSN:      r.checkpointLSN.Load(),
			StageGen: snapStageGen,
		}, nil)
		return nil
	}
	if res.Err != nil {
		class := ClassifyEngineOp(r.engine, res.Err)
		if class == ClassFatalStorage {
			r.latchHealthErr(res.Err)
		}
		return res.Err
	}

	abortStale := func(reason string) {
		r.markDirty()
		r.log().Debug("shard skipped stale WAL floor", "reason", reason,
			"shard_id", r.shardID, "checkpoint_lsn", r.checkpointLSN.Load(),
			"reclaim_floor", r.ReclaimFloor(), "fenced", r.fenced.Load(),
			"stage_gen", r.stageGen.Load(), "start_stage_gen", snapStageGen,
			"reset_gen", r.resetGen.Load(), "start_reset_gen", snapResetGen)
		sim.BuggifyYield("shard.reclaim.abort_stale")
		r.emitTrace("shard.reclaim.abort_stale", "ReclaimAbortStale", RecordID{
			Term:     r.term.Load(),
			LSN:      r.checkpointLSN.Load(),
			StageGen: r.stageGen.Load(),
		}, nil)
	}
	reset := func() bool {
		return r.resetting.Load() || r.resetGen.Load() != snapResetGen ||
			(r.wal != nil && r.wal.ShardResetGen(r.shardID) != walResetGen) ||
			(r.walCoord != nil && r.walCoord.ShardResetGen(r.shardID) != coordResetGen)
	}
	historyReset := func() bool {
		return r.resetting.Load() || r.historyResetGen.Load() != snapHistoryResetGen ||
			(r.walCoord != nil && r.walCoord.ShardHardResetGen(r.shardID) != coordHardResetGen)
	}
	// a fence or non-committed truncate leaves the completed checkpoint on
	// disk and preserves its covered prefix.  only a history-discarding reset
	// invalidates the records it covers.  hold stageMu so the reset cannot
	// lower the checkpoint between the check and the update.
	r.stageMu.RLock()
	if historyReset() {
		r.stageMu.RUnlock()
		abortStale("reset during checkpoint")
		return nil
	}
	prevK := r.checkpointLSN.Load()
	covered := min(res.CoveredLSN, r.appliedLSN.Load(), r.PersistedCommittedLSN(), r.DurableLSN())
	if covered > prevK {
		r.advanceCheckpointLSN(covered)
	}
	r.stageMu.RUnlock()

	r.emitTrace("shard.reclaim.after_checkpoint", "ReclaimCheckpointComplete", RecordID{
		Term:     r.term.Load(),
		LSN:      r.checkpointLSN.Load(),
		StageGen: snapStageGen,
	}, nil)
	sim.BuggifyYield("shard.reclaim.after_checkpoint")

	staleForPublish := func() bool {
		return r.needsCatchup.Load() ||
			r.installing.Load() ||
			(r.fenced.Load() && r.appliedLSN.Load() > r.committedLSN.Load()) ||
			r.UnhealthyError() != nil ||
			!r.walRegistered.Load() ||
			r.stageGen.Load() != snapStageGen ||
			reset()
	}

	// the checkpoint can finish after a fence that started during the pass or
	// after a reset.  publishing its floor would let the WAL discard records
	// needed by the new state.
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if staleForPublish() {
		abortStale("shard state changed")
		return nil
	}

	rawFloor := nextFloorLSN(r.checkpointLSN.Load())
	effFloor := rawFloor
	if minPin := r.MinActivePinLSN(); minPin > 0 && minPin < effFloor {
		effFloor = minPin
	}

	var replayStart uint64
	if r.walCoord != nil {
		r.stageMu.RLock()
		if r.closed.Load() || r.closing.Load() {
			r.stageMu.RUnlock()
			return ErrClosed
		}
		if staleForPublish() {
			r.stageMu.RUnlock()
			abortStale("shard state changed before coordinator update")
			return nil
		}
		r.snapPinsMu.Lock()
		if minPin := r.minPinLSN.Load(); minPin > 0 && minPin < effFloor {
			effFloor = minPin
		}
		r.snapPinsMu.Unlock()
		updated := r.walCoord.UpdateCheckpointGuarded(r.shardID, effFloor, coordResetGen)
		r.stageMu.RUnlock()
		if !updated {
			abortStale("coordinator reset")
			return nil
		}
		if r.wal != nil {
			replayStart = r.wal.Checkpoint(r.shardID)
		}
	} else if r.wal != nil {
		if err := r.wal.WriteCheckpointsGuarded(
			map[uint32]uint64{r.shardID: effFloor},
			map[uint32]uint64{r.shardID: walResetGen},
			func(_ uint32, lsn uint64) (uint64, bool) {
				if r.closed.Load() || r.closing.Load() || staleForPublish() {
					return 0, false
				}
				r.snapPinsMu.Lock()
				minPin := r.minPinLSN.Load()
				r.snapPinsMu.Unlock()
				if minPin > 0 && minPin < lsn {
					lsn = minPin
				}
				return lsn, true
			},
		); err != nil {
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			return err
		}
		replayStart = r.wal.Checkpoint(r.shardID)
	} else {
		replayStart = effFloor
	}

	// a follower reset or fence can occur after the coordinator accepts the
	// checkpoint.  re-check stageGen, catchup/install/health, and resets under
	// stageMu.RLock before publishing local reclaimFloor.
	sim.BuggifyYield("shard.reclaim.before_publish_floor")
	r.stageMu.RLock()
	if r.closed.Load() || r.closing.Load() {
		r.stageMu.RUnlock()
		return ErrClosed
	}
	if staleForPublish() {
		r.stageMu.RUnlock()
		abortStale("shard state changed before floor publication")
		return nil
	}
	r.advanceReplayStartLSN(replayStart)

	// a snapshot can pin an older record during the checkpoint write.  check
	// the pins again under the same lock as PinWAL.
	r.snapPinsMu.Lock()
	if minPin := r.minPinLSN.Load(); minPin > 0 && minPin < effFloor {
		effFloor = minPin
	}
	prevFloor := r.reclaimFloor.Swap(effFloor)
	r.snapPinsMu.Unlock()
	r.stageMu.RUnlock()

	if r.checkpointLSN.Load() > prevK || effFloor > prevFloor {
		r.markDirty()
	}

	r.emitTrace("shard.reclaim.publish_floor", "ReclaimPublishFloor", RecordID{
		Term:     r.term.Load(),
		LSN:      effFloor,
		StageGen: r.stageGen.Load(),
	}, nil)
	r.assertLSNOrder()
	return nil
}

// Checkpoint saves engine state without releasing WAL records.  a caller that
// sets persistPending allows the engine to save a newer commit point during
// the checkpoint.
func (r *Runtime) Checkpoint(ctx context.Context, persistPending bool) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, contextCauseOrErr(ctx)
	}
	if r.closed.Load() || r.closing.Load() {
		return 0, ErrClosed
	}
	if err := r.UnhealthyError(); err != nil {
		return 0, err
	}

	if err := r.reclaimMu.LockContext(ctx); err != nil {
		return 0, err
	}
	defer r.reclaimMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return 0, ErrClosed
	}
	if err := r.UnhealthyError(); err != nil {
		return 0, err
	}
	if r.fenced.Load() || r.needsCatchup.Load() || r.installing.Load() {
		return 0, nil
	}

	snapHistoryResetGen := r.historyResetGen.Load()
	if r.resetting.Load() {
		return 0, nil
	}
	var coordHardResetGen uint64
	if r.walCoord != nil {
		coordHardResetGen = r.walCoord.ShardHardResetGen(r.shardID)
	}

	var persistFn func(uint64) (uint64, error)
	if persistPending {
		persistFn = func(target uint64) (uint64, error) {
			if r.closed.Load() || r.closing.Load() {
				return 0, ErrClosed
			}
			if r.needsCatchup.Load() || r.installing.Load() {
				return 0, ErrNeedsCatchup
			}
			if err := r.UnhealthyError(); err != nil {
				return 0, err
			}
			bounded := min(target, r.committedLSN.Load(), r.DurableLSN())
			if bounded == 0 {
				return r.PersistedCommittedLSN(), nil
			}
			persisted := bounded
			if r.wal != nil {
				r.recordDurableCommitInWAL()
				if err := r.wal.PersistCommittedLSN(r.shardID, bounded); err != nil {
					if Classify(err) == ClassFatalStorage {
						r.latchHealthErr(err)
					}
					return 0, err
				}
				persisted = min(r.wal.PersistedCommittedLSN(r.shardID), r.committedLSN.Load(), r.DurableLSN())
			}
			r.advancePersistedLSN(persisted)
			r.engine.Staging().SetPersistedCommitLSN(persisted)
			return persisted, nil
		}
		if applied := r.appliedLSN.Load(); applied > r.PersistedCommittedLSN() {
			if _, err := persistFn(applied); err != nil {
				return 0, err
			}
		}
	}

	persisted := r.PersistedCommittedLSN()
	if persisted > 0 {
		r.advancePersistedLSN(persisted)
		r.engine.Staging().SetPersistedCommitLSN(persisted)
	}
	upTo := min(r.appliedLSN.Load(), persisted, r.committedLSN.Load(), r.DurableLSN())
	if upTo == 0 {
		return r.checkpointLSN.Load(), nil
	}

	res := r.engine.Checkpoint(ctx, upTo, persistFn)
	if res.Deferred {
		return r.checkpointLSN.Load(), nil
	}
	if res.Err != nil {
		class := ClassifyEngineOp(r.engine, res.Err)
		if class == ClassFatalStorage {
			r.latchHealthErr(res.Err)
		}
		return 0, res.Err
	}

	sim.BuggifyYield("shard.checkpoint.before_publish")

	r.stageMu.RLock()
	defer r.stageMu.RUnlock()
	if r.closed.Load() || r.closing.Load() {
		return 0, ErrClosed
	}
	if r.needsCatchup.Load() ||
		r.installing.Load() ||
		r.UnhealthyError() != nil ||
		r.resetting.Load() ||
		r.historyResetGen.Load() != snapHistoryResetGen ||
		(r.walCoord != nil && r.walCoord.ShardHardResetGen(r.shardID) != coordHardResetGen) {
		return 0, nil
	}

	covered := min(res.CoveredLSN, r.appliedLSN.Load(), r.PersistedCommittedLSN(), r.DurableLSN())
	if covered > r.checkpointLSN.Load() {
		r.advanceCheckpointLSN(covered)
	}
	return r.checkpointLSN.Load(), nil
}

// ReclaimWALWithKeepReplay runs ReclaimWAL to advance the shard checkpoint and
// WAL floor, and when the runtime opened its own WAL, deletes obsolete sealed
// WAL segments while retaining at least keepReplayBytes of
// newest sealed segments.
func (r *Runtime) ReclaimWALWithKeepReplay(ctx context.Context, keepReplayBytes int64) (int, error) {
	if err := r.ReclaimWAL(ctx); err != nil {
		return 0, err
	}
	// a WAL that the runtime did not open can contain other shards.  the
	// cutoff below covers only this shard, so deleting segments here drops
	// records that the other shards need for recovery.
	if !r.ownWAL || r.wal == nil {
		return 0, nil
	}
	if err := r.reclaimMu.LockContext(ctx); err != nil {
		return 0, err
	}
	defer r.reclaimMu.Unlock()
	if r.closed.Load() || r.closing.Load() {
		return 0, ErrClosed
	}
	if r.fenced.Load() || r.needsCatchup.Load() || r.installing.Load() || r.resetting.Load() || r.UnhealthyError() != nil || !r.walRegistered.Load() {
		return 0, nil
	}
	walResetGen := r.wal.ShardResetGen(r.shardID)
	effFloor := r.reclaimFloor.Load()
	if effFloor == 0 {
		return 0, nil
	}
	expectedGens := map[uint32]uint64{r.shardID: walResetGen}
	reclaimed, err := r.wal.ReclaimGuarded(func(shardID uint32) uint64 {
		if shardID == r.shardID {
			if r.closed.Load() || r.closing.Load() || r.fenced.Load() || r.needsCatchup.Load() || r.installing.Load() || r.resetting.Load() {
				return 0
			}
			cutoff := effFloor
			if minPin := r.MinActivePinLSN(); minPin > 0 && minPin < cutoff {
				cutoff = minPin
			}
			return cutoff
		}
		return math.MaxUint64
	}, keepReplayBytes, expectedGens)
	if err != nil && Classify(err) == ClassFatalStorage {
		r.latchHealthErr(err)
	}
	return reclaimed, err
}
