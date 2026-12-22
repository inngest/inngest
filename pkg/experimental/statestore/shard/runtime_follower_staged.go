package shard

import (
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ReplicatedStage holds the WAL durability handle and metadata returned by
// Runtime.StageReplicated so callers can release outer locks across
// WaitReplicatedDurable before calling CompleteReplicated /
// CompleteReplicatedWithCommit.
type ReplicatedStage struct {
	append         wal.StagedAppend
	resetGen       uint64
	stageGen       uint64
	lastLSN        uint64
	lastTerm       uint64
	maxTerm        uint64
	wasFollower    bool
	alreadyDurable bool
}

// beginFollowerStageBarrier blocks new StageReplicated and AppendReplicated
// entrants and waits for any active follower WAL-append-to-staging.Add window
// (followerStageActive) to complete. Used by Fence, Unfence, and
// AppendTermBarrier so continuous follower replication cannot starve them and
// cannot race between CanUnfencePrimary and clearing replicaOnly/fenced.
// Caller must NOT hold reclaimMu, applyMu, stageMu, applyStateMu, or unfenceMu.
func (r *Runtime) beginFollowerStageBarrier() func() {
	r.applyStateMu.Lock()
	r.followerStageBarrierWaiters++
	r.followerStageBarrierActive.Add(1)
	for r.followerStageActive {
		r.applyCond.Wait()
	}
	r.applyStateMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.applyStateMu.Lock()
			r.followerStageBarrierWaiters--
			r.followerStageBarrierActive.Add(-1)
			r.applyCond.Broadcast()
			r.applyStateMu.Unlock()
		})
	}
}

// beginStagedDrain blocks new StageReplicated, AppendReplicated, and
// WaitReplicatedDurable calls and waits for any active off-mutex
// WaitReplicatedDurable or pinned staging-metadata calls to exit before a
// truncation, reset, install, close, or rebuild proceeds. Caller must NOT hold
// applyMu, stageMu, or applyStateMu.
func (r *Runtime) beginStagedDrain() func() {
	r.applyStateMu.Lock()
	r.stagedDrainWaiters++
	r.stagedDrainActive.Add(1)
	for r.inFlightWaitDurable > 0 || r.inFlightStagingOp.Load() > 0 {
		r.applyCond.Wait()
	}
	r.applyStateMu.Unlock()
	return func() {
		r.applyStateMu.Lock()
		r.stagedDrainWaiters--
		r.stagedDrainActive.Add(-1)
		r.applyCond.Broadcast()
		r.applyStateMu.Unlock()
	}
}

func (r *Runtime) waitFollowerEntryCleared(waitStagedDrain bool) {
	if (!waitStagedDrain || r.stagedDrainActive.Load() == 0) && r.followerStageBarrierActive.Load() == 0 {
		return
	}
	r.applyStateMu.Lock()
	for ((waitStagedDrain && r.stagedDrainWaiters > 0) || r.followerStageBarrierWaiters > 0) &&
		!r.closed.Load() && !r.closing.Load() {
		r.applyCond.Wait()
	}
	r.applyStateMu.Unlock()
}

// tryPinStagingOp acquires a non-blocking engine + staging drain pin so Close,
// WipeForInstall, ResetFromSnapshot, AbortSnapshotInstall, Truncate,
// TruncateWAL, AppendShardReset, RollbackOverlayOrCatchup, and RebuildFromWAL
// wait before closing, wiping, or truncating staging.
func (r *Runtime) tryPinStagingOp() bool {
	if r.opPauseCount.Load() > 0 || r.stagedDrainActive.Load() > 0 ||
		r.closed.Load() || r.closing.Load() || r.wiping.Load() {
		return false
	}
	r.opActive.Add(1)
	r.inFlightStagingOp.Add(1)
	if r.opPauseCount.Load() > 0 || r.stagedDrainActive.Load() > 0 ||
		r.closed.Load() || r.closing.Load() || r.wiping.Load() {
		r.unpinStagingOp()
		return false
	}
	return true
}

func (r *Runtime) unpinStagingOp() {
	if r.inFlightStagingOp.Add(-1) == 0 && r.stagedDrainActive.Load() > 0 {
		r.applyStateMu.Lock()
		r.applyCond.Broadcast()
		r.applyStateMu.Unlock()
	}
	r.EndEngineOp()
}

func (r *Runtime) setPersistedCommitLSNPinned(persisted, expectedStageGen, expectedResetGen uint64) bool {
	if persisted == 0 || !r.tryPinStagingOp() {
		return false
	}
	defer r.unpinStagingOp()
	if r.closed.Load() || r.closing.Load() || r.needsCatchup.Load() || r.installing.Load() || r.resetting.Load() {
		return false
	}
	if r.stageGen.Load() != expectedStageGen || r.resetGen.Load() != expectedResetGen {
		return false
	}
	r.engine.Staging().SetPersistedCommitLSN(persisted)
	return true
}

func (r *Runtime) setLastLSNPinned(lsn, expectedStageGen, expectedResetGen uint64) bool {
	if !r.tryPinStagingOp() {
		return false
	}
	defer r.unpinStagingOp()
	if r.closed.Load() || r.closing.Load() || r.needsCatchup.Load() || r.installing.Load() || r.resetting.Load() {
		return false
	}
	if r.stageGen.Load() != expectedStageGen || r.resetGen.Load() != expectedResetGen {
		return false
	}
	r.engine.Staging().SetLastLSN(lsn)
	return true
}

func (r *Runtime) outcomeForPinned(s Staged) (delivered bool, outErr error, pinned bool) {
	if !r.tryPinStagingOp() {
		return false, nil, false
	}
	defer r.unpinStagingOp()
	if r.closed.Load() || r.closing.Load() || r.needsCatchup.Load() || r.installing.Load() {
		return false, nil, false
	}
	if r.resetGen.Load() != s.ResetGen || r.term.Load() != s.ID.Term {
		return false, nil, false
	}
	op, ok := r.engine.Staging().(OutcomeProvider)
	if !ok {
		return true, nil, true
	}
	delivered, outErr = op.OutcomeFor(s.ID)
	if !delivered {
		return false, nil, true
	}
	if r.closed.Load() || r.closing.Load() || r.needsCatchup.Load() || r.installing.Load() {
		return false, nil, false
	}
	if r.resetGen.Load() != s.ResetGen || r.term.Load() != s.ID.Term {
		return false, nil, false
	}
	return true, outErr, true
}

// StageReplicated validates recs against the staging budget, appends them to
// the WAL without blocking on Fdatasync, and stages them into the engine's
// uncommitted overlay under applyMu. Callers must subsequently call
// WaitReplicatedDurable (with outer locks released so concurrent pipelined
// batches can coalesce into shared WAL fsyncs) and then CompleteReplicated or
// CompleteReplicatedWithCommit.
//
// Batches containing RecShardReset or RecShardTruncate, or runtimes without an
// attached WAL, fall back synchronously to AppendReplicated and return a
// ReplicatedStage with alreadyDurable set.
func (r *Runtime) StageReplicated(recs []wal.Record) (ReplicatedStage, error) {
	enteredBlocked := r.replicaOnly.Load() || r.fenced.Load() || r.followerStageBarrierActive.Load() > 0
	if r.wal == nil || len(recs) == 0 {
		if enteredBlocked && !r.replicaOnly.Load() && !r.fenced.Load() {
			return ReplicatedStage{}, ErrFenced
		}
		if err := r.AppendReplicated(recs); err != nil {
			return ReplicatedStage{}, err
		}
		return ReplicatedStage{
			resetGen:       r.resetGen.Load(),
			stageGen:       r.stageGen.Load(),
			wasFollower:    r.replicaOnly.Load() || enteredBlocked,
			alreadyDurable: true,
		}, nil
	}
	for i := range recs {
		if recs[i].ShardID == r.shardID && (recs[i].Type == wal.RecShardReset || recs[i].Type == wal.RecShardTruncate) {
			if enteredBlocked && !r.replicaOnly.Load() && !r.fenced.Load() {
				return ReplicatedStage{}, ErrFenced
			}
			if err := r.AppendReplicated(recs); err != nil {
				return ReplicatedStage{}, err
			}
			return ReplicatedStage{
				resetGen:       r.resetGen.Load(),
				stageGen:       r.stageGen.Load(),
				wasFollower:    r.replicaOnly.Load() || enteredBlocked,
				alreadyDurable: true,
			}, nil
		}
	}

	applyHeld := false
	unlockApply := func() {
		if applyHeld {
			applyHeld = false
			r.applyMu.Unlock()
		}
	}
	defer unlockApply()

	stageGuardActive := false
	walAppended := false
	stageCompleted := false
	clearStageGuard := func() {
		if !stageGuardActive {
			return
		}
		stageGuardActive = false
		if stageCompleted || !walAppended {
			r.followerStageFloorLSN.Store(math.MaxUint64)
		}
		r.applyStateMu.Lock()
		r.followerStageActive = false
		r.followerStageActiveAtomic.Store(false)
		r.applyCond.Broadcast()
		r.applyStateMu.Unlock()
	}
	defer clearStageGuard()

	stageRLocked := false
	defer func() {
		if stageRLocked {
			r.stageMu.RUnlock()
		}
	}()

	var (
		staging     Staging
		chunk       []wal.Record
		lastRec     wal.Record
		maxTerm     uint64
		sa          wal.StagedAppend
		resetGen    uint64
		stageGen    uint64
		wasFollower bool
	)

	// Acquire applyMu only when no staged drain or follower stage barrier is
	// active so Truncate, RebuildFromWAL, WipeForInstall, Close, Fence,
	// Unfence, and AppendTermBarrier never race or starve under continuous
	// follower replication.
retry:
	r.waitFollowerEntryCleared(true)
	if r.closed.Load() || r.closing.Load() {
		return ReplicatedStage{}, ErrClosed
	}
	if enteredBlocked && !r.replicaOnly.Load() && !r.fenced.Load() {
		return ReplicatedStage{}, ErrFenced
	}
	r.applyMu.Lock()
	applyHeld = true
	if r.stagedDrainActive.Load() > 0 || r.followerStageBarrierActive.Load() > 0 {
		unlockApply()
		goto retry
	}

	if r.closed.Load() || r.closing.Load() {
		return ReplicatedStage{}, ErrClosed
	}
	if err := r.UnhealthyError(); err != nil {
		return ReplicatedStage{}, err
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		return ReplicatedStage{}, ErrNeedsCatchup
	}
	if enteredBlocked && !r.replicaOnly.Load() && !r.fenced.Load() {
		return ReplicatedStage{}, ErrFenced
	}

	var (
		itemsBuf      [32]AdmitItem
		items         = itemsBuf[:0]
		allForShard   = true
		firstPositive uint64
	)
	lastRec = wal.Record{}
	maxTerm = 0
	for i := range recs {
		rec := &recs[i]
		if rec.ShardID != r.shardID {
			allForShard = false
			continue
		}
		if rec.LSN > 0 && (firstPositive == 0 || rec.LSN < firstPositive) {
			firstPositive = rec.LSN
		}
		lastRec = *rec
		if rec.Term > maxTerm {
			maxTerm = rec.Term
		}
		switch rec.Type {
		case wal.RecTermBarrier:
			if len(rec.Payload) > 0 {
				tb, err := wal.DecodeTermBarrier(rec.Payload)
				if err != nil {
					return ReplicatedStage{}, err
				}
				if tb.Term > maxTerm {
					maxTerm = tb.Term
				}
			}
			items = append(items, AdmitItem{
				Kind:    AdmitTermBarrier,
				LSN:     rec.LSN,
				Payload: rec.Payload,
			})
		case r.recordType:
			if rec.LSN > 0 && rec.PrefixHash == 0 {
				return ReplicatedStage{}, fmt.Errorf("statestore/shard: shard %d replicated record lsn %d missing PrefixHash: %w",
					r.shardID, rec.LSN, wal.ErrPrefixHashMismatch)
			}
			items = append(items, AdmitItem{
				Kind:    AdmitEngineRecord,
				LSN:     rec.LSN,
				Payload: rec.Payload,
			})
		default:
			return ReplicatedStage{}, fmt.Errorf("%w: shard %d unexpected replicated WAL record type %s (expected %s) at lsn %d",
				wal.ErrInvalidRecord, r.shardID, rec.Type, r.recordType, rec.LSN)
		}
	}
	if len(items) == 0 {
		return ReplicatedStage{
			resetGen:       r.resetGen.Load(),
			stageGen:       r.stageGen.Load(),
			wasFollower:    r.replicaOnly.Load() || enteredBlocked,
			alreadyDurable: true,
		}, nil
	}

	sim.BuggifyYield("shard.follower.before_admit")

	staging = r.engine.Staging()
	admitted, err := staging.Admit(items)
	if err != nil {
		return ReplicatedStage{}, err
	}
	if !admitted {
		// a rejected batch must leave the WAL intact so the leader can retry
		// it.
		r.emitTrace("shard.follower.budget_reject", "FollowerBudgetReject", RecordID{Term: r.term.Load(), StageGen: r.stageGen.Load()}, nil)
		if r.onStagingPressure != nil {
			r.onStagingPressure()
		}
		if !r.externalCommitPersist {
			r.WakeApplier()
		}
		return ReplicatedStage{}, &OverloadError{
			Reason: OverloadOverlayBudget,
			Detail: fmt.Sprintf("shard %d staging budget exceeded", r.shardID),
		}
	}

	sim.BuggifyYield("shard.follower.before_wal")

	chunk = recs
	if !allForShard {
		chunk = make([]wal.Record, 0, len(recs))
		for i := range recs {
			if recs[i].ShardID == r.shardID {
				chunk = append(chunk, recs[i])
			}
		}
	}

	var stageFloor uint64
	if firstPositive > 0 {
		stageFloor = firstPositive - 1
	}

	// Publish followerStageFloorLSN and followerStageActive under
	// stageMu.RLock + applyStateMu BEFORE appending to the WAL so
	// concurrent AdvanceCommit cannot publish past records that have not
	// yet entered engine staging, and Fence / Unfence / AppendTermBarrier
	// exclude new follower entrants and wait for staging.Add to finish.
	//
	// If AppendBatchStaged succeeds (walAppended == true) and staging.Add
	// subsequently fails or aborts mid-batch (stageCompleted == false),
	// followerStageFloorLSN stays latched at stageFloor until Truncate,
	// RebuildFromWAL, WipeForInstall, or ResetFromSnapshot resets it, so
	// AdvanceCommit can NEVER advance C past un-staged WAL records.
	r.stageMu.RLock()
	stageRLocked = true
	if r.closed.Load() || r.closing.Load() {
		stageRLocked = false
		r.stageMu.RUnlock()
		return ReplicatedStage{}, ErrClosed
	}
	if enteredBlocked && !r.replicaOnly.Load() && !r.fenced.Load() {
		stageRLocked = false
		r.stageMu.RUnlock()
		return ReplicatedStage{}, ErrFenced
	}
	r.applyStateMu.Lock()
	if r.followerStageBarrierWaiters > 0 {
		r.applyStateMu.Unlock()
		stageRLocked = false
		r.stageMu.RUnlock()
		unlockApply()
		goto retry
	}
	r.followerStageFloorLSN.Store(stageFloor)
	r.followerStageActive = true
	r.followerStageActiveAtomic.Store(true)
	r.applyStateMu.Unlock()
	stageGuardActive = true

	sa, err = r.wal.AppendBatchStaged(chunk, true)
	resetGen = r.resetGen.Load()
	stageGen = r.stageGen.Load()
	wasFollower = r.replicaOnly.Load() || enteredBlocked
	stageRLocked = false
	r.stageMu.RUnlock()
	if err != nil {
		if Classify(err) == ClassFatalStorage {
			r.latchHealthErr(err)
		}
		return ReplicatedStage{}, err
	}
	walAppended = true
	if r.closed.Load() || r.closing.Load() {
		return ReplicatedStage{}, ErrClosed
	}

	// Advance term monotonically upon WAL append (matching ShardCommit.tla
	// FollowerAppendReplicated) so term-bound waiters observe the new term
	// immediately and Fence sees the staged term.
	termUpdated := false
	if maxTerm > 0 {
		for {
			cur := r.term.Load()
			if maxTerm <= cur {
				break
			}
			if r.term.CompareAndSwap(cur, maxTerm) {
				termUpdated = true
				break
			}
		}
	}

	// Stage into the engine overlay in strict LSN order before releasing
	// applyMu so subsequent pipelined batches see accurate overlay budget
	// usage in Admit and never stage out of LSN order. Records remain above
	// CommittedLSN (which AdvanceCommit caps at min(DurableLSN, followerStageFloorLSN))
	// until staging.Add completes and WaitReplicatedDurable succeeds.
	for i := range chunk {
		rec := chunk[i]
		switch rec.Type {
		case wal.RecTermBarrier:
			staging.SetLastLSN(rec.LSN)
		case r.recordType:
			if err := staging.Add(rec.LSN, rec.Payload); err != nil {
				if !errors.Is(err, ErrClosed) {
					// Records are already appended to the WAL; any non-closed
					// failure to insert them into staging leaves WAL ahead of
					// staging and requires full catchup. followerStageFloorLSN
					// stays latched at stageFloor.
					r.latchHealthErr(err)
					r.unfenceMu.Lock()
					r.latchNeedsCatchupAndFenceLocked()
					r.unfenceMu.Unlock()
					r.broadcastCommitWaiters()
					r.broadcastApplyWaiters()
				}
				return ReplicatedStage{}, err
			}
		default:
			staging.SetLastLSN(rec.LSN)
		}
	}

	stageCompleted = true
	if lastRec.LSN > 0 {
		r.advanceWALLastLSN(lastRec.LSN)
	}
	clearStageGuard()
	if termUpdated {
		r.broadcastCommitWaiters()
		r.broadcastApplyWaiters()
	}

	// Emit FollowerAppendReplicated under applyMu in strict ascending S order
	// (matching ShardCommit.tla FollowerAppendReplicated).
	r.emitTrace("shard.follower.after_wal", "FollowerAppendReplicated", RecordID{
		Term:     lastRec.Term,
		LSN:      lastRec.LSN,
		StageGen: r.stageGen.Load(),
	}, nil)
	r.markDirty()
	r.assertLSNOrder()
	r.maybeNotifyStagingPressure()
	if r.canBackgroundApply() {
		r.WakeApplier()
	}

	return ReplicatedStage{
		append:      sa,
		resetGen:    resetGen,
		stageGen:    stageGen,
		lastLSN:     lastRec.LSN,
		lastTerm:    lastRec.Term,
		maxTerm:     maxTerm,
		wasFollower: wasFollower,
	}, nil
}

// WaitReplicatedDurable waits for the WAL batch returned by StageReplicated to
// become fsync-durable without holding Runtime.applyMu or Runtime.stageMu.
func (r *Runtime) WaitReplicatedDurable(st ReplicatedStage) error {
	if st.alreadyDurable || r.wal == nil {
		return nil
	}
	r.applyStateMu.Lock()
	for r.stagedDrainWaiters > 0 {
		r.applyCond.Wait()
	}
	if r.closed.Load() || r.closing.Load() {
		r.applyStateMu.Unlock()
		return ErrClosed
	}
	if r.healthErr != nil {
		hErr := r.healthErr
		r.applyStateMu.Unlock()
		return hErr
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		r.applyStateMu.Unlock()
		return ErrNeedsCatchup
	}
	if r.resetGen.Load() != st.resetGen || r.stageGen.Load() != st.stageGen {
		r.applyStateMu.Unlock()
		return ErrFenced
	}
	r.inFlightWaitDurable++
	r.applyStateMu.Unlock()
	defer func() {
		r.applyStateMu.Lock()
		r.inFlightWaitDurable--
		if r.inFlightWaitDurable == 0 && r.stagedDrainWaiters > 0 {
			r.applyCond.Broadcast()
		}
		r.applyStateMu.Unlock()
	}()

	if err := r.wal.WaitDurable(st.append); err != nil {
		if Classify(err) == ClassFatalStorage {
			r.latchHealthErr(err)
		}
		return err
	}
	return nil
}

// CompleteReplicated finalizes runtime watermarks and WAL-piggybacked commit
// persistence after WaitReplicatedDurable has succeeded. Operations are
// monotonic so pipelined batches that finish WaitReplicatedDurable concurrently
// can complete in any order.
func (r *Runtime) CompleteReplicated(st ReplicatedStage) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if err := r.UnhealthyError(); err != nil {
		return err
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		return ErrNeedsCatchup
	}
	if r.resetGen.Load() != st.resetGen || r.stageGen.Load() != st.stageGen {
		return ErrFenced
	}
	if st.wasFollower && !r.replicaOnly.Load() && !r.fenced.Load() {
		return ErrFenced
	}
	if st.alreadyDurable {
		return nil
	}

	termUpdated := false
	if st.maxTerm > 0 {
		for {
			cur := r.term.Load()
			if st.maxTerm <= cur {
				break
			}
			if r.term.CompareAndSwap(cur, st.maxTerm) {
				termUpdated = true
				break
			}
		}
	}
	if st.lastLSN > 0 {
		r.advanceWALLastLSN(st.lastLSN)
	}
	if termUpdated {
		r.broadcastCommitWaiters()
		r.broadcastApplyWaiters()
	}

	// Emit FollowerFsync strictly when D advances monotonically (matching
	// ShardCommit.tla FollowerFsync and PrimaryLocalFsync), preventing
	// stuttering or backwards LSNs when coalesced batches complete out of order.
	if d := r.DurableLSN(); d > 0 {
		for {
			prevD := r.lastTracedFollowerDurableLSN.Load()
			if d <= prevD {
				break
			}
			if r.lastTracedFollowerDurableLSN.CompareAndSwap(prevD, d) {
				sim.BuggifyYield("shard.follower.before_complete")
				r.emitTrace("shard.follower.after_fsync", "FollowerFsync", RecordID{
					Term:     st.lastTerm,
					LSN:      d,
					StageGen: r.stageGen.Load(),
				}, nil)
				break
			}
		}
	}

	if !r.applyNeedsPersistedCommit {
		r.syncPersistedCommitFromWAL(r.resetGen.Load(), r.committedLSN.Load(), r.engine.Staging(), true)
	}
	r.markDirty()
	r.assertLSNOrder()
	r.maybeNotifyStagingPressure()
	if r.canBackgroundApply() {
		r.WakeApplier()
	}
	return nil
}

// CompleteReplicatedWithCommit finalizes runtime watermarks after
// WaitReplicatedDurable succeeds and atomically advances the follower commit
// watermark up to min(verifiedCommitLSN, DurableLSN) under the same
// resetGen/stageGen/role guard so a stale follower completion can never
// advance commit on a newly promoted primary or post-truncation term.
func (r *Runtime) CompleteReplicatedWithCommit(st ReplicatedStage, verifiedCommitLSN uint64) error {
	if err := r.CompleteReplicated(st); err != nil {
		return err
	}
	if verifiedCommitLSN == 0 {
		return nil
	}
	return r.advanceCommitGuardedFollower(verifiedCommitLSN, st.resetGen, st.stageGen, st.wasFollower)
}
