package shard

import (
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// FenceCh closes when the shard is fenced.  callers must get a new channel
// after the shard reopens.
func (r *Runtime) FenceCh() <-chan struct{} {
	r.unfenceMu.Lock()
	ch := r.fenceCh
	r.unfenceMu.Unlock()
	return ch
}

// latchNeedsCatchupAndFenceLocked blocks writes until a snapshot restores the
// shard.  the caller owns unfenceMu so a concurrent Unfence cannot reopen it.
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

// waitEscalationLocked releases unfenceMu while it waits.  the writer needs
// that lock to publish the result of the marker write or WAL rebuild.
func (r *Runtime) waitEscalationLocked() {
	for r.escalating || r.rebuilding {
		done := r.escalateDone
		if r.rebuilding {
			done = r.rebuildDone
		}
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
	r.storeReclaimFloorPinned(initF)
	r.walRegistered.Store(true)
}

// Fence stops primary writes and flushes the WAL so the next primary can
// verify the durable prefix.  it changes stageGen and keeps staged records
// until commit or truncation.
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

	// Block new follower replication entrants and wait for any active follower
	// WAL-to-staging window to finish before draining primary stages and
	// flushing the WAL (prevents starvation under continuous follower traffic).
	releaseBarrier := r.beginFollowerStageBarrier()
	defer releaseBarrier()

	// include writes that passed the fence check before the flush.
	r.stageMu.Lock()
	r.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging

	if r.wal != nil {
		if flushErr := r.wal.Flush(); flushErr != nil {
			if Classify(flushErr) == ClassFatalStorage {
				r.latchHealthErr(flushErr)
			}
			if r.fenced.Load() {
				if obs := r.getLifecycleObserver(); obs != nil {
					obs.OnFenced()
				}
			}
			t, d, _, ph := r.WALState()
			return t, d, ph, flushErr
		}
		r.stageMu.RLock()
		r.recordDurableCommitInWAL()
		if st, ok := r.wal.ShardState(r.shardID); ok && st.LastTerm > 0 {
			for {
				cur := r.term.Load()
				if st.LastTerm <= cur || r.term.CompareAndSwap(cur, st.LastTerm) {
					break
				}
			}
		}
		r.stageMu.RUnlock()
	}

	r.markDirty()
	r.emitTrace("shard.fence.complete", "CompleteFence", RecordID{
		Term:     r.term.Load(),
		LSN:      r.DurableLSN(),
		StageGen: r.stageGen.Load(),
	}, nil)

	if r.fenced.Load() {
		if obs := r.getLifecycleObserver(); obs != nil {
			obs.OnFenced()
		}
	}

	t, d, _, ph := r.WALState()
	return t, d, ph, nil
}

// SetFenced changes the write fence without forcing a WAL sync.  use Fence
// when the caller needs the durable prefix.
func (r *Runtime) SetFenced(fenced bool) {
	if fenced {
		r.unfenceMu.Lock()
		// a reclaim pass compares stageGen to see a fence that started during
		// the pass.  without the change it publishes a floor for the old state.
		if !r.fenced.Swap(true) {
			r.stageGen.Add(1)
		}
		if !r.fenceChClosed {
			close(r.fenceCh)
			r.fenceChClosed = true
		}
		r.unfenceMu.Unlock()
		r.markDirty()
		r.broadcastCommitWaiters()
		r.broadcastApplyWaiters()
		if r.fenced.Load() {
			if obs := r.getLifecycleObserver(); obs != nil {
				obs.OnFenced()
			}
		}
		return
	}
	_ = r.Unfence(0)
}

// primaryUnfenceGuard is an optional lock-free engine check invoked under
// unfenceMu before Unfence opens a shard as primary.
type primaryUnfenceGuard interface {
	CanUnfencePrimary(walLastLSN uint64) error
}

// Unfence opens the shard as primary.  new writes must wait for the engine to
// expose the records committed before promotion.
func (r *Runtime) Unfence(newTerm uint64) error {
	if err := r.UnhealthyError(); err != nil {
		return err
	}
	// Block new follower replication entrants and wait for any active follower
	// WAL-to-staging window to complete across CanUnfencePrimary and role
	// publication so promotion cannot race StageReplicated/AppendReplicated or
	// starve under continuous follower traffic.
	releaseBarrier := r.beginFollowerStageBarrier()
	defer releaseBarrier()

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
		if r.hasHealthErr.Load() {
			r.unfenceMu.Unlock()
			if err := r.UnhealthyError(); err != nil {
				return err
			}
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
		if guard, ok := r.engine.(primaryUnfenceGuard); ok {
			if err := guard.CanUnfencePrimary(r.walLastLSN.Load()); err != nil {
				r.unfenceMu.Unlock()
				return err
			}
		}
		// When StageReplicated has advanced walLastLSN ahead of local WAL
		// fsync durability, CanUnfencePrimary must verify the durable LSN so
		// promotion never opens a primary whose durable WAL lags cold state.
		if d := r.DurableLSN(); d < r.walLastLSN.Load() {
			if guard, ok := r.engine.(primaryUnfenceGuard); ok {
				if err := guard.CanUnfencePrimary(d); err != nil {
					r.unfenceMu.Unlock()
					return err
				}
			}
		}

		prevTerm := r.term.Load()
		wasFollower := r.replicaOnly.Load()
		wasOpenPrimary := !wasFollower && !r.fenced.Load()
		floor := r.committedLSN.Load()
		if r.allowPrimaryApplyBeforeCommit && (r.fenced.Load() || wasFollower) {
			// a pre-commit write moves A to its own LSN.  a record above C from
			// replication or recovery is only in staging, so new writes wait
			// until the applier puts it in memory.  without this, A passes the
			// record and the applier never applies it.
			floor = max(floor, r.walLastLSN.Load(), r.DurableLSN())
		}
		if wasOpenPrimary {
			// a second Unfence must keep the floor that the first one set.
			// a lower floor lets new writes move A past staged records.
			floor = max(floor, r.unfenceFloor.Load())
		}
		// Publish term and unfenceFloor before clearing replicaOnly/fenced so a
		// concurrent writer/reader cannot observe an open primary with stale
		// term or floor.
		if newTerm > 0 {
			r.term.Store(newTerm)
		}
		r.unfenceFloor.Store(floor)
		sim.BuggifyYield("shard.unfence.primary_before_clear_role")
		r.replicaOnly.Store(false)
		if r.fenceChClosed {
			r.fenceCh = make(chan struct{})
			r.fenceChClosed = false
		}
		r.fenced.Store(false)
		term := r.term.Load()
		r.unfenceMu.Unlock()

		if newTerm > 0 && newTerm != prevTerm {
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
		}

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

// UnfenceFollower resumes replication while keeping client writes blocked.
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
		if r.allowPrimaryApplyBeforeCommit {
			if applied, committed := r.appliedLSN.Load(), r.committedLSN.Load(); applied > committed {
				r.unfenceMu.Unlock()
				return fmt.Errorf("%w: shard %d cannot unfence follower with applied lsn %d > committed lsn %d",
					ErrSuffixAlreadyApplied, r.shardID, applied, committed)
			}
		}
		if r.wal != nil && !r.replicaOnly.Load() && r.committedLSN.Load() > r.DurableLSN() {
			r.unfenceMu.Unlock()
			if flushErr := r.wal.Flush(); flushErr != nil {
				if Classify(flushErr) == ClassFatalStorage {
					r.latchHealthErr(flushErr)
				}
				return flushErr
			}
			r.stageMu.RLock()
			r.recordDurableCommitInWAL()
			r.stageMu.RUnlock()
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

		prevTerm := r.term.Load()
		// Stage checks fenced first.  set replicaOnly before clearing fenced
		// so a follower cannot accept a primary write.
		r.replicaOnly.Store(true)
		if newTerm > 0 {
			r.term.Store(newTerm)
		}
		sim.BuggifyYield("shard.unfence.follower_before_clear_fence")
		r.fenced.Store(false)
		term := r.term.Load()
		r.unfenceMu.Unlock()

		if newTerm > 0 && newTerm != prevTerm {
			r.broadcastCommitWaiters()
			r.broadcastApplyWaiters()
		}

		r.assertLSNOrder()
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

// EscalateStuckFenced releases WAL segments held by a fenced shard that needs
// a snapshot.  the install marker must reach disk first so a restart cannot
// use files that need those segments.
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

	// unfence waits on escalateDone so the marker write can run without
	// unfenceMu.
	err := markerStore.WriteInstallMarker()
	if err != nil {
		r.log().Warn("shard: write install marker failed during stuck-fenced escalation", "shard_id", r.shardID, "err", err)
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
			// the marker can exist on disk even though the write
			// failed.  keep both the fence and the WAL records.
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

	r.releaseWALAfterDurableMarkerLocked("shard stayed fenced for too long")

	return true, nil
}

// releaseWALAfterDurableMarkerLocked releases WAL floor F while preserving
// persisted commit P and replay start R so a subsequent crash or install never
// loses watermark monotonicity.  Caller must hold reclaimMu and applyMu and
// must have durably written the install marker beforehand.
func (r *Runtime) releaseWALAfterDurableMarkerLocked(reason string) {
	if !r.walRegistered.Load() {
		return
	}
	r.keepBeforeReleaseLocked(reason)
	if !r.walRegistered.Swap(false) {
		return
	}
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

// releaseWALForNeedsCatchupLocked keeps the WAL records until the install
// marker is durable.  the caller owns reclaimMu and applyMu to exclude
// snapshot installation.
func (r *Runtime) releaseWALForNeedsCatchupLocked() {
	if r.closed.Load() || r.closing.Load() || !r.needsCatchup.Load() || !r.walRegistered.Load() {
		return
	}
	markerStore, hasMarker := r.engine.(InstallMarkerStore)
	if !hasMarker {
		return
	}
	if err := markerStore.WriteInstallMarker(); err != nil {
		r.log().Warn("shard: write install marker failed during catchup WAL release", "shard_id", r.shardID, "err", err)
		return
	}
	r.releaseWALAfterDurableMarkerLocked("shard diverged or failed while it ran")
}
