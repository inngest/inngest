package shard

import (
	"context"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// ReclaimWAL runs one bounded checkpoint-and-reclaim pass under RuntimeReclaim:
//   - refuses to run when closed, fenced, installing, needsCatchup, or unhealthy
//   - captures (stageGen, resetGen, walResetGen, coordResetGen)
//   - persists commit when needed and invokes Engine.Checkpoint with a runtime
//     persistCommit callback so engines never touch the WAL directly
//   - treats CheckpointResult.Deferred as a clean control result (no error,
//     no health latch, no floor advance)
//   - re-validates fencing/generations/health before advancing K and F <= K+1
//   - never clears healthErr.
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

	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	// Release the shared WAL floor for a NeedsCatchup shard BEFORE checking
	// UnhealthyError so a fatal-latched catchup shard never pins healthy shards.
	if r.needsCatchup.Load() {
		r.applyMu.Lock()
		r.releaseWALForNeedsCatchupLocked()
		r.applyMu.Unlock()
		return nil
	}
	if err := r.UnhealthyError(); err != nil {
		return err
	}
	if r.fenced.Load() || r.installing.Load() {
		return nil
	}

	snapStageGen := r.stageGen.Load()
	snapResetGen := r.resetGen.Load()
	var walResetGen, coordResetGen uint64
	if r.wal != nil {
		walResetGen = r.wal.ShardResetGen(r.shardID)
	}
	if r.walCoord != nil {
		coordResetGen = r.walCoord.ShardResetGen(r.shardID)
	}

	sim.BuggifyYield("shard.reclaim.before_start")
	r.emitTrace("shard.reclaim.start", "ReclaimStart", RecordID{
		Term:     r.term.Load(),
		LSN:      r.checkpointLSN.Load(),
		StageGen: snapStageGen,
	}, nil)

	// Persist committed watermark up to min(A, C, D) before checkpointing so
	// nothing written outside the WAL exceeds persisted commit P.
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
		// CheckpointResult.Deferred is a normal control result, NEVER an error
		// and NEVER latches health.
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

	// Clamp covered checkpoint LSN to durable, persisted, and applied bounds.
	prevK := r.checkpointLSN.Load()
	covered := min(res.CoveredLSN, r.appliedLSN.Load(), r.PersistedCommittedLSN(), r.DurableLSN())
	if covered > prevK {
		r.advanceCheckpointLSN(covered)
		r.assertLSNOrder()
	}

	r.emitTrace("shard.reclaim.after_checkpoint", "ReclaimCheckpointComplete", RecordID{
		Term:     r.term.Load(),
		LSN:      r.checkpointLSN.Load(),
		StageGen: snapStageGen,
	}, nil)
	sim.BuggifyYield("shard.reclaim.after_checkpoint")

	// Re-check fencing, close, catchup, health, and generations BEFORE
	// advancing coordinator floor F so a stale pass never moves F past K+1.
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if r.fenced.Load() ||
		r.needsCatchup.Load() ||
		r.installing.Load() ||
		r.UnhealthyError() != nil ||
		!r.walRegistered.Load() ||
		r.stageGen.Load() != snapStageGen ||
		r.resetGen.Load() != snapResetGen ||
		(r.wal != nil && r.wal.ShardResetGen(r.shardID) != walResetGen) ||
		(r.walCoord != nil && r.walCoord.ShardResetGen(r.shardID) != coordResetGen) {
		r.emitTrace("shard.reclaim.abort_stale", "ReclaimAbortStale", RecordID{
			Term:     r.term.Load(),
			LSN:      r.checkpointLSN.Load(),
			StageGen: r.stageGen.Load(),
		}, nil)
		return nil
	}

	// Effective reclaim floor F <= K + 1, bounded by any live snapshot pin.
	rawFloor := nextFloorLSN(r.checkpointLSN.Load())
	effFloor := rawFloor
	if minPin := r.MinActivePinLSN(); minPin > 0 && minPin < effFloor {
		effFloor = minPin
	}

	if r.walCoord != nil {
		if !r.walCoord.UpdateCheckpointGuarded(r.shardID, effFloor, coordResetGen) {
			r.emitTrace("shard.reclaim.abort_stale", "ReclaimAbortStale", RecordID{
				Term:     r.term.Load(),
				LSN:      r.checkpointLSN.Load(),
				StageGen: r.stageGen.Load(),
			}, nil)
			return nil
		}
		if r.wal != nil {
			r.advanceReplayStartLSN(r.wal.Checkpoint(r.shardID))
		}
	} else if r.wal != nil {
		if err := r.wal.WriteCheckpointsGuarded(
			map[uint32]uint64{r.shardID: effFloor},
			map[uint32]uint64{r.shardID: walResetGen},
			func(_ uint32, lsn uint64) (uint64, bool) {
				if r.closed.Load() || r.fenced.Load() || r.needsCatchup.Load() ||
					r.stageGen.Load() != snapStageGen || r.resetGen.Load() != snapResetGen {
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
		r.advanceReplayStartLSN(r.wal.Checkpoint(r.shardID))
	} else {
		r.advanceReplayStartLSN(effFloor)
	}

	// Re-clamp and store reclaimFloor under snapPinsMu so a concurrent PinWAL
	// lowering reclaimFloor can never be overwritten by a higher effFloor.
	r.snapPinsMu.Lock()
	if minPin := r.minPinLSN.Load(); minPin > 0 && minPin < effFloor {
		effFloor = minPin
	}
	prevFloor := r.reclaimFloor.Swap(effFloor)
	r.snapPinsMu.Unlock()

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

// Checkpoint runs one bounded engine checkpoint pass under RuntimeReclaim
// without advancing the WAL reclaim floor F. When persistPending is false, it
// checkpoints only records already covered by persisted commit P (never
// checkpointing unpersisted commits); when persistPending is true, it persists
// applied commits and provides the runtime's persistCommit callback to
// Engine.Checkpoint.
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

	r.reclaimMu.Lock()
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

	snapResetGen := r.resetGen.Load()
	var walResetGen uint64
	if r.wal != nil {
		walResetGen = r.wal.ShardResetGen(r.shardID)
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

	if r.closed.Load() || r.closing.Load() {
		return 0, ErrClosed
	}
	if r.fenced.Load() ||
		r.needsCatchup.Load() ||
		r.installing.Load() ||
		r.UnhealthyError() != nil ||
		r.resetGen.Load() != snapResetGen ||
		(r.wal != nil && r.wal.ShardResetGen(r.shardID) != walResetGen) {
		return 0, nil
	}

	covered := min(res.CoveredLSN, r.appliedLSN.Load(), r.PersistedCommittedLSN(), r.DurableLSN())
	if covered > r.checkpointLSN.Load() {
		r.advanceCheckpointLSN(covered)
	}
	return r.checkpointLSN.Load(), nil
}
