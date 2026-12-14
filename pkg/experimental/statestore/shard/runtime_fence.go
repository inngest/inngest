package shard

import (
	"errors"
	"log/slog"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// FenceCh returns a channel that is closed while the shard is fenced and
// replaced with a fresh open channel on Unfence.
func (r *Runtime) FenceCh() <-chan struct{} {
	r.unfenceMu.Lock()
	ch := r.fenceCh
	r.unfenceMu.Unlock()
	return ch
}

// latchNeedsCatchupAndFenceLocked latches needsCatchup and fenced, bumps
// stageGen if transitioning from unfenced to fenced, and closes fenceCh.
// Caller MUST hold unfenceMu.
func (r *Runtime) latchNeedsCatchupAndFenceLocked() {
	r.needsCatchup.Store(true)
	if !r.fenced.Swap(true) {
		r.stageGen.Add(1)
	}
	if !r.fenceChClosed {
		close(r.fenceCh)
		r.fenceChClosed = true
	}
	r.markDirty()
}

// waitEscalationLocked waits for any in-flight EscalateStuckFenced marker
// write to finish by releasing unfenceMu across <-done and re-locking it.
func (r *Runtime) waitEscalationLocked() {
	for r.escalating {
		done := r.escalateDone
		r.unfenceMu.Unlock()
		if done != nil {
			<-done
		}
		r.unfenceMu.Lock()
	}
}

func (r *Runtime) ensureWALRegisteredLocked() {
	if r.walRegistered.Load() {
		return
	}
	initF, err := InitialFloor(r.checkpointLSN.Load(), r.ReplayStartLSN())
	if err != nil {
		initF = nextFloorLSN(r.checkpointLSN.Load())
	}
	if r.walCoord != nil {
		r.walCoord.RegisterShard(r.shardID)
		r.walCoord.ResetShardCheckpoint(r.shardID, initF)
	}
	r.reclaimFloor.Store(initF)
	r.walRegistered.Store(true)
}

// Fence blocks new primary WAL staging, bumps stageGen (leaving resetGen and
// all staged records intact), closes FenceCh, wakes commit waiters, drains
// in-flight WAL stagers under RuntimeStage, flushes the WAL, and returns the
// durable (term, lastLSN, prefixHash).
func (r *Runtime) Fence() (term, lastLSN, prefixHash uint64, err error) {
	if r.closed.Load() || r.closing.Load() {
		return 0, 0, 0, ErrClosed
	}

	r.unfenceMu.Lock()
	r.fenced.Store(true)
	r.stageGen.Add(1)
	if !r.fenceChClosed {
		close(r.fenceCh)
		r.fenceChClosed = true
	}
	r.unfenceMu.Unlock()

	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()

	sim.BuggifyYield("shard.fence.before_drain")

	// Drain in-flight primary stagers without dropping any staged records.
	r.stageMu.Lock()
	r.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging

	if r.wal != nil {
		if flushErr := r.wal.Flush(); flushErr != nil {
			if Classify(flushErr) == ClassFatalStorage {
				r.latchHealthErr(flushErr)
			}
			if obs := r.getLifecycleObserver(); obs != nil {
				obs.OnFenced()
			}
			t, d, _, ph := r.WALState()
			return t, d, ph, flushErr
		}
		r.recordDurableCommitInWAL()
	}

	r.markDirty()
	r.emitTrace("shard.fence.complete", "CompleteFence", RecordID{
		Term:     r.term.Load(),
		LSN:      r.DurableLSN(),
		StageGen: r.stageGen.Load(),
	}, nil)

	if obs := r.getLifecycleObserver(); obs != nil {
		obs.OnFenced()
	}

	t, d, _, ph := r.WALState()
	return t, d, ph, nil
}

// SetFenced explicitly sets or clears the fenced flag without flushing the WAL.
// Clearing the fence delegates to Unfence(0) and is ignored while needsCatchup
// or installing is latched.
func (r *Runtime) SetFenced(fenced bool) {
	if fenced {
		r.unfenceMu.Lock()
		r.fenced.Store(true)
		if !r.fenceChClosed {
			close(r.fenceCh)
			r.fenceChClosed = true
		}
		r.unfenceMu.Unlock()
		r.markDirty()
		r.broadcastCommitWaiters()
		r.broadcastApplyWaiters()
		return
	}
	_ = r.Unfence(0)
}

// Unfence clears the fence so primary writes may resume, sets replicaOnly to
// false, updates term when newTerm > 0, sets unfenceFloor to the current
// committed watermark (gated on engine visibility), and reopens FenceCh.
// Waits for any in-flight EscalateStuckFenced off unfenceMu and rejects if
// closed, installing, or needsCatchup is latched.
func (r *Runtime) Unfence(newTerm uint64) error {
	r.unfenceMu.Lock()
	for {
		r.waitEscalationLocked()
		if r.closed.Load() || r.closing.Load() {
			r.unfenceMu.Unlock()
			return ErrClosed
		}
		if r.needsCatchup.Load() || r.installing.Load() {
			r.unfenceMu.Unlock()
			return ErrNeedsCatchup
		}
		if r.walCoord != nil && !r.walRegistered.Load() {
			r.unfenceMu.Unlock()
			r.reclaimMu.Lock()
			r.applyMu.Lock()
			if !r.closed.Load() && !r.closing.Load() && !r.needsCatchup.Load() && !r.installing.Load() {
				r.ensureWALRegisteredLocked()
			}
			r.applyMu.Unlock()
			r.reclaimMu.Unlock()
			r.unfenceMu.Lock()
			continue
		}

		r.replicaOnly.Store(false)
		if newTerm > 0 {
			r.term.Store(newTerm)
		}
		r.unfenceFloor.Store(r.committedLSN.Load())
		if r.fenceChClosed {
			r.fenceCh = make(chan struct{})
			r.fenceChClosed = false
		}
		r.fenced.Store(false)
		term := r.term.Load()
		r.unfenceMu.Unlock()

		sim.BuggifyYield("shard.unfence.before_primary")
		r.markDirty()
		r.emitTrace("shard.unfence.primary", "UnfencePrimary", RecordID{
			Term:     term,
			LSN:      r.committedLSN.Load(),
			StageGen: r.stageGen.Load(),
		}, nil)
		if obs := r.getLifecycleObserver(); obs != nil {
			obs.OnUnfenced(term, true)
		}
		return nil
	}
}

// UnfenceFollower clears the fenced flag for a follower while keeping primary
// writes blocked (setting replicaOnly=true strictly BEFORE clearing fenced).
// Waits for any in-flight EscalateStuckFenced off unfenceMu and rejects if
// closed, installing, or needsCatchup is latched.
func (r *Runtime) UnfenceFollower(newTerm uint64) error {
	r.unfenceMu.Lock()
	for {
		r.waitEscalationLocked()
		if r.closed.Load() || r.closing.Load() {
			r.unfenceMu.Unlock()
			return ErrClosed
		}
		if r.needsCatchup.Load() || r.installing.Load() {
			r.unfenceMu.Unlock()
			return ErrNeedsCatchup
		}
		if r.wal != nil && !r.replicaOnly.Load() && r.committedLSN.Load() > r.DurableLSN() {
			r.unfenceMu.Unlock()
			if flushErr := r.wal.Flush(); flushErr != nil {
				if Classify(flushErr) == ClassFatalStorage {
					r.latchHealthErr(flushErr)
				}
				return flushErr
			}
			r.recordDurableCommitInWAL()
			r.unfenceMu.Lock()
			continue
		}
		if r.walCoord != nil && !r.walRegistered.Load() {
			r.unfenceMu.Unlock()
			r.reclaimMu.Lock()
			r.applyMu.Lock()
			if !r.closed.Load() && !r.closing.Load() && !r.needsCatchup.Load() && !r.installing.Load() {
				r.ensureWALRegisteredLocked()
			}
			r.applyMu.Unlock()
			r.reclaimMu.Unlock()
			r.unfenceMu.Lock()
			continue
		}

		// Set replicaOnly strictly BEFORE clearing fenced so concurrent
		// primary stagers checking fenced || replicaOnly never slip through.
		r.replicaOnly.Store(true)
		if newTerm > 0 {
			r.term.Store(newTerm)
		}
		sim.BuggifyYield("shard.unfence.follower_before_clear_fence")
		r.fenced.Store(false)
		term := r.term.Load()
		r.unfenceMu.Unlock()

		sim.BuggifyYield("shard.unfence.before_follower")
		r.markDirty()
		r.emitTrace("shard.unfence.follower", "CompleteUnfenceFollower", RecordID{
			Term:     term,
			LSN:      r.committedLSN.Load(),
			StageGen: r.stageGen.Load(),
		}, nil)
		if obs := r.getLifecycleObserver(); obs != nil {
			obs.OnUnfenced(term, false)
		}
		return nil
	}
}

// EscalateStuckFenced transitions a fenced shard that pins the shared WAL into
// NeedsCatchup and forgets it from the WAL coordinator so healthy shards can
// reclaim sealed WAL segments.
//
// Strictly respects lockrank: WriteInstallMarker (disk fsync) NEVER runs under
// RuntimeUnfence. Concurrent Unfence / UnfenceFollower / AppendTermBarrier
// wait on escalateDone and re-check needsCatchup afterward.
//
// On BOTH marker-write success and ErrInstallMarkerIndeterminate,
// latchNeedsCatchupAndFenceLocked is invoked under unfenceMu. ForgetShard is
// called ONLY after WriteInstallMarker returns nil (never on indeterminate).
// ForgetShard clears ONLY F=0 and walRegistered=false while preserving on-disk
// P and R.
func (r *Runtime) EscalateStuckFenced() (bool, error) {
	if r.closed.Load() || r.closing.Load() {
		return false, ErrClosed
	}
	if !r.fenced.Load() || r.installing.Load() || r.needsCatchup.Load() {
		return false, nil
	}

	markerStore, hasMarker := r.engine.(InstallMarkerStore)
	if !hasMarker {
		return false, nil
	}

	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	r.unfenceMu.Lock()
	if r.closed.Load() || r.closing.Load() {
		r.unfenceMu.Unlock()
		return false, ErrClosed
	}
	if !r.fenced.Load() || r.installing.Load() || r.needsCatchup.Load() || r.escalating {
		r.unfenceMu.Unlock()
		return false, nil
	}
	done := make(chan struct{})
	r.escalating = true
	r.escalateDone = done
	r.unfenceMu.Unlock()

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

	sim.BuggifyYield("shard.escalate.before_marker")

	// Write durable install marker strictly BEFORE calling ForgetShard and OFF unfenceMu.
	err := markerStore.WriteInstallMarker()
	if err != nil {
		slog.Warn("shard: write install marker failed during stuck-fenced escalation", "shard_id", r.shardID, "err", err)
	} else {
		r.emitTrace("shard.escalate.after_marker", "ReleaseFloorWriteMarker", RecordID{}, nil)
	}

	sim.BuggifyYield("shard.escalate.before_latch")

	r.unfenceMu.Lock()
	r.escalating = false
	if r.escalateDone == done {
		r.escalateDone = nil
	}
	cleared = true
	if err != nil {
		if errors.Is(err, ErrInstallMarkerIndeterminate) && !r.closed.Load() && !r.closing.Load() {
			// Indeterminate marker state: latch needsCatchup + fence unconditionally,
			// but do NOT call ForgetShard so shared WAL retains this shard's records.
			r.latchNeedsCatchupAndFenceLocked()
		}
		r.unfenceMu.Unlock()
		close(done)
		r.broadcastCommitWaiters()
		r.broadcastApplyWaiters()
		return false, err
	}
	if r.closed.Load() || r.closing.Load() {
		r.unfenceMu.Unlock()
		close(done)
		return false, ErrClosed
	}
	r.latchNeedsCatchupAndFenceLocked()
	r.unfenceMu.Unlock()
	close(done)

	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
	r.emitTrace("shard.escalate.latched", "ReleaseFloorLatchNeedsCatchup", RecordID{}, nil)

	// ForgetShard: clear ONLY F=0 and walRegistered=false; preserve on-disk P and R.
	if r.walRegistered.Swap(false) {
		sim.BuggifyYield("shard.escalate.before_forget")
		r.advancePersistedLSN(r.PersistedCommittedLSN())
		r.advanceReplayStartLSN(r.ReplayStartLSN())
		r.reclaimFloor.Store(0)
		if r.walCoord != nil {
			r.walCoord.ForgetShard(r.shardID)
		} else if r.wal != nil {
			_ = r.wal.ForgetShard(r.shardID)
		}
		r.emitTrace("shard.escalate.forgotten", "ReleaseFloorForgetShard", RecordID{}, nil)
		r.assertLSNOrder()
	}

	return true, nil
}

// releaseWALForNeedsCatchupLocked ensures a shard already in NeedsCatchup has
// a durable install marker before forgetting it from the shared WAL.
// Caller holds reclaimMu and applyMu.
func (r *Runtime) releaseWALForNeedsCatchupLocked() {
	if r.closed.Load() || r.closing.Load() || !r.needsCatchup.Load() || !r.walRegistered.Load() {
		return
	}
	markerStore, hasMarker := r.engine.(InstallMarkerStore)
	if !hasMarker {
		return
	}
	if err := markerStore.WriteInstallMarker(); err != nil {
		return
	}
	if r.walRegistered.Swap(false) {
		sim.BuggifyYield("shard.escalate.before_forget")
		r.advancePersistedLSN(r.PersistedCommittedLSN())
		r.advanceReplayStartLSN(r.ReplayStartLSN())
		r.reclaimFloor.Store(0)
		if r.walCoord != nil {
			r.walCoord.ForgetShard(r.shardID)
		} else if r.wal != nil {
			_ = r.wal.ForgetShard(r.shardID)
		}
		r.emitTrace("shard.escalate.forgotten", "ReleaseFloorForgetShard", RecordID{}, nil)
		r.assertLSNOrder()
	}
}
