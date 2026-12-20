package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func newCheckpointCutID(vshard coldqueue.VShardID, cutEpoch, applied uint64) [16]byte {
	var id [16]byte
	if _, err := rand.Read(id[:]); err == nil && id != ([16]byte{}) {
		return id
	}
	binary.LittleEndian.PutUint32(id[0:4], uint32(vshard))
	binary.LittleEndian.PutUint64(id[4:12], cutEpoch^uint64(time.Now().UnixNano()))
	binary.LittleEndian.PutUint32(id[12:16], uint32(applied)|1)
	return id
}

// SpillAndCheckpoint flushes cold-eligible items (LSN <= persistedCommitLSN),
// calls ColdQueueStore.FlushUpTo, and writes a consistent 0x13 checkpoint
// whenever appliedLSN <= persistedCommitLSN.
func (t *Table) SpillAndCheckpoint(ctx context.Context, persistedCommitLSN uint64) (coldqueue.CheckpointData, bool, error) {
	if t.closed.Load() {
		return coldqueue.CheckpointData{}, false, queue.ErrClosed
	}
	t.reclaimMu.Lock()
	defer t.reclaimMu.Unlock()

	if persistedCommitLSN > 0 {
		t.SetPersistedCommitLSN(persistedCommitLSN)
	}
	return t.spillAndCheckpointUnlocked(ctx, t.persistedCommitLSN.Load(), nil)
}

// spillAndCheckpointUnlocked performs cold spilling, captures a consistent
// in-memory checkpoint cut at applied <= effective persistedCommitLSN, flushes
// ColdQueueStore up to applied under coldGateMu (off QueueCommit), and writes
// the durable 0x13 checkpoint. When maxPersistedFn is non-nil, the effective
// persisted bound is clamped to min(t.persistedCommitLSN, maxPersistedFn()) so
// Shard.FlushAndCheckpoint never checkpoints above ShardDurableLSN or
// committedLSN while still advancing smoothly under continuous load.
// Caller must already lock QueueReclaim (Table.reclaimMu or Shard.reclaimMu).
func (t *Table) spillAndCheckpointUnlocked(ctx context.Context, persistedCommitLSN uint64, maxPersistedFn func() uint64) (coldqueue.CheckpointData, bool, error) {
	if t.closed.Load() {
		return coldqueue.CheckpointData{}, false, queue.ErrClosed
	}
	if persistedCommitLSN > 0 {
		t.SetPersistedCommitLSN(persistedCommitLSN)
	}
	effectivePersisted := func() uint64 {
		p := t.persistedCommitLSN.Load()
		if maxPersistedFn != nil {
			if bound := maxPersistedFn(); bound < p {
				p = bound
			}
		}
		return p
	}

	// 1. Spill eligible hot tail and far-future L0 items strictly <= current
	//    effective persistedCommitLSN. Re-read per pointer so spills never
	//    exceed the durable/persisted bound while remaining fresh under load.
	if t.cold != nil && effectivePersisted() > 0 {
		kHot := t.AdaptiveKHot()
		var activePtrs []queue.PointerKey
		for i := range t.stripes {
			st := &t.stripes[i]
			st.mu.Lock()
			for ptr, ps := range st.ptrs {
				if ps.hw.Len() > effectivePointerKHotLocked(ps, kHot) {
					activePtrs = append(activePtrs, ptr)
				}
			}
			st.mu.Unlock()
		}
		for _, ptr := range activePtrs {
			if p := effectivePersisted(); p > 0 {
				if err := t.spillPointerUpToContext(ctx, ptr, kHot, p); err != nil {
					return coldqueue.CheckpointData{}, false, err
				}
			}
		}
		if p := effectivePersisted(); p > 0 {
			if err := t.spillFutureUpToContext(ctx, p); err != nil {
				return coldqueue.CheckpointData{}, false, err
			}
		}
	}

	sim.BuggifyYield("queue.checkpoint.before_capture")

	// 2. Capture a consistent in-memory checkpoint cut under coldGateMu + cmu,
	//    draining persisted pendingColdOps BEFORE capturing snap so all ops
	//    <= applied are cleanly reflected in ColdQueueStore, then RELEASE cmu
	//    BEFORE FlushUpTo, payload encoding, and WriteCheckpoint so foreground
	//    commits never stall on cold disk I/O.
	//
	//    If applied > curPersisted (e.g. a concurrent LocalLog/BenchLog Finish
	//    between AdvanceCommit and SetPersistedCommitLSN, or consensus/quorum
	//    mode with autoPersist=false), release BOTH cmu and coldGateMu before
	//    yielding so foreground AdvanceCommit is never stalled!
	const maxPersistWaitYields = 16
	var applied, curPersisted uint64
	var lockedAt time.Duration
	for attempt := 0; ; attempt++ {
		waitAt := t.clock.MonoNow()
		if err := t.coldGateMu.LockContext(ctx); err != nil {
			return coldqueue.CheckpointData{}, false, err
		}
		lockedAt = t.observeColdGate(ColdGateWaitCheckpoint, waitAt)
		if t.closed.Load() {
			t.coldGateMu.Unlock()
			return coldqueue.CheckpointData{}, false, queue.ErrClosed
		}
		if attempt == 0 {
			if _, err := t.evictEligibleColdPointersUnderColdGateLocked(0); err != nil {
				t.coldGateMu.Unlock()
				return coldqueue.CheckpointData{}, false, err
			}
			if _, err := t.evictEligibleColdRunsUnderColdGateLocked(0); err != nil {
				t.coldGateMu.Unlock()
				return coldqueue.CheckpointData{}, false, err
			}
			if _, err := t.spillPendingFinalizesUnderColdGateLocked(0); err != nil {
				t.coldGateMu.Unlock()
				return coldqueue.CheckpointData{}, false, err
			}
		}
		if p := effectivePersisted(); p > 0 {
			t.drainPendingColdOpsUpToUnderGateLocked(p)
		}
		var wheelEvents []queue.ReadyEvent
		if err := t.drainPendingWheelDecsUnderColdGateLocked(&wheelEvents); err != nil {
			t.emitEvents(wheelEvents)
			t.coldGateMu.Unlock()
			return coldqueue.CheckpointData{}, false, err
		}
		if err := t.drainPendingFIFODecsUnderColdGateLocked(&wheelEvents); err != nil {
			t.emitEvents(wheelEvents)
			t.coldGateMu.Unlock()
			return coldqueue.CheckpointData{}, false, err
		}
		t.emitEvents(wheelEvents)
		hydrateAt := t.observeColdGate(ColdGatePrepare, lockedAt)
		if err := t.hydrateAllPendingDeltasUnderColdGateLocked(); err != nil {
			t.coldGateMu.Unlock()
			return coldqueue.CheckpointData{}, false, err
		}
		t.observeColdGate(ColdGateHydrate, hydrateAt)
		t.cmu.Lock()
		if t.closed.Load() {
			t.cmu.Unlock()
			t.coldGateMu.Unlock()
			return coldqueue.CheckpointData{}, false, queue.ErrClosed
		}
		applied = t.appliedLSN.Load()
		curPersisted = effectivePersisted()
		if applied <= curPersisted &&
			t.partialApplyLSN == 0 &&
			!t.hasPendingColdOpsUpToLocked(applied) &&
			t.unhydratedDeltaCount.Load() == 0 &&
			t.pendingEvictedColdDecCount() == 0 {
			break
		}
		t.cmu.Unlock()
		t.coldGateMu.Unlock()
		if attempt >= maxPersistWaitYields {
			return coldqueue.CheckpointData{}, false, nil
		}
		runtime.Gosched()
	}
	restoreGen := t.restoreGen.Load()
	cut, err := t.cutCheckpointUnderColdGateLocked(ctx, applied, curPersisted, restoreGen)
	t.observeColdGate(ColdGateCheckpoint, lockedAt)
	t.coldGateMu.Unlock()
	if err != nil {
		return coldqueue.CheckpointData{}, false, err
	}
	ckpt, wrote, err := t.writeAndCommitCheckpoint(ctx, cut)
	if wrote {
		// the checkpoint is on disk, so keys that remain do not fail it.
		t.drainPendingIdxDeletes(ctx, checkpointIdxDeleteLocked, checkpointIdxDeleteTotal)
	}
	return ckpt, wrote, err
}

func (t *Table) hasPendingColdOpsUpToLocked(lsn uint64) bool {
	if t.cold == nil || len(t.pendingColdOps) == 0 {
		return false
	}
	for i := range t.pendingColdOps {
		if t.pendingColdOps[i].lsn <= lsn {
			return true
		}
	}
	return false
}

// checkpointCutUnderColdGateLocked writes a single consistent 0x13 checkpoint
// at the current appliedLSN while the caller ALREADY owns reclaimMu (rank 15)
// and coldGateMu (rank 17), and keeps coldGateMu locked for the write.
// Leaves coldGateMu locked on return (and cmu unlocked).
func (t *Table) checkpointCutUnderColdGateLocked(ctx context.Context, persistFn func(lsn uint64) (uint64, error)) (coldqueue.CheckpointData, bool, error) {
	cut, err := t.checkpointCutUpToUnderColdGateLocked(ctx, math.MaxUint64, persistFn)
	if cut == nil || err != nil {
		return coldqueue.CheckpointData{}, false, err
	}
	ckpt, wrote, err := t.commitCheckpointUnderColdGateLocked(cut, cut.write(ctx))
	cut.recycle()
	return ckpt, wrote, err
}

// checkpointCutUpToUnderColdGateLocked cuts a 0x13 checkpoint at the current
// appliedLSN.  When appliedLSN > persistedCommitLSN and persistFn is non-nil,
// persistFn is invoked while cmu (rank 18) is locked so appliedLSN cannot
// advance ahead of the persisted barrier before snapshot capture.  Pending
// cold ops and unhydrated deltas are always prepared strictly OFF cmu and
// re-verified under cmu before capture.  it returns a nil cut when the
// checkpoint must wait.  Leaves coldGateMu locked on return (and cmu unlocked).
func (t *Table) checkpointCutUpToUnderColdGateLocked(ctx context.Context, maxPersisted uint64, persistFn func(lsn uint64) (uint64, error)) (*checkpointCut, error) {
	if t.closed.Load() {
		return nil, queue.ErrClosed
	}
	const maxCutPrepRetries = 16
	var applied, curPersisted uint64
	for attempt := 0; ; attempt++ {
		prepareAt := t.clock.MonoNow()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if attempt == 0 {
			if _, err := t.evictEligibleColdPointersUnderColdGateLocked(0); err != nil {
				return nil, err
			}
			if _, err := t.evictEligibleColdRunsUnderColdGateLocked(0); err != nil {
				return nil, err
			}
			if _, err := t.spillPendingFinalizesUnderColdGateLocked(0); err != nil {
				return nil, err
			}
		}
		if p := min(t.persistedCommitLSN.Load(), maxPersisted); p > 0 {
			t.drainPendingColdOpsUpToUnderGateLocked(p)
		}
		var wheelEvents []queue.ReadyEvent
		if err := t.drainPendingWheelDecsUnderColdGateLocked(&wheelEvents); err != nil {
			t.emitEvents(wheelEvents)
			return nil, err
		}
		if err := t.drainPendingFIFODecsUnderColdGateLocked(&wheelEvents); err != nil {
			t.emitEvents(wheelEvents)
			return nil, err
		}
		t.emitEvents(wheelEvents)
		hydrateAt := t.observeColdGate(ColdGatePrepare, prepareAt)
		if err := t.hydrateAllPendingDeltasUnderColdGateLocked(); err != nil {
			return nil, err
		}
		t.observeColdGate(ColdGateHydrate, hydrateAt)

		t.cmu.Lock()
		if t.closed.Load() {
			t.cmu.Unlock()
			return nil, queue.ErrClosed
		}
		if t.partialApplyLSN != 0 {
			// A multi-mutation record has already mutated DRAM ahead of
			// appliedLSN.  Defer capture immediately (caller owns coldGateMu,
			// which apply retry may need to complete).
			t.cmu.Unlock()
			return nil, nil
		}
		applied = t.appliedLSN.Load()
		curPersisted = min(t.persistedCommitLSN.Load(), maxPersisted)
		if applied > curPersisted {
			if persistFn == nil {
				t.cmu.Unlock()
				return nil, nil
			}
			p, err := persistFn(applied)
			if err != nil {
				t.cmu.Unlock()
				return nil, err
			}
			for {
				cur := t.persistedCommitLSN.Load()
				if p <= cur || t.persistedCommitLSN.CompareAndSwap(cur, p) {
					break
				}
			}
			curPersisted = min(t.persistedCommitLSN.Load(), p)
			if applied > curPersisted {
				t.cmu.Unlock()
				return nil, nil
			}
			// the next attempt must drain cancels through the commit point
			// we just saved.  the old limit leaves those cancels pending.
			maxPersisted = max(maxPersisted, curPersisted)
		}

		// continuous cancels can leave another drop after every drain.
		// stop new apply work for one final drain of the persisted prefix.
		// never wait for active apply here because it can need coldGateMu.
		if attempt == maxCutPrepRetries && !t.applyDraining && t.hasPendingColdOpsUpToLocked(applied) {
			t.incApplyQuiesceWaitersLocked()
			t.cmu.Unlock()
			t.drainPendingColdOpsUpToUnderGateLocked(applied)
			t.cmu.Lock()
			t.decApplyQuiesceWaitersLocked()
			if t.closed.Load() {
				t.cmu.Unlock()
				return nil, queue.ErrClosed
			}
			if err := ctx.Err(); err != nil {
				t.cmu.Unlock()
				return nil, err
			}
		}
		if !t.hasPendingColdOpsUpToLocked(applied) &&
			t.unhydratedDeltaCount.Load() == 0 &&
			t.pendingEvictedColdDecCount() == 0 {
			break
		}
		// A new cancel op <= applied or an enqueue delta arrived between
		// off-lock prep and cmu.Lock() (or persistFn raised persistedCommitLSN
		// across queued ops). Release cmu and complete prep off-lock.
		t.cmu.Unlock()
		if attempt >= maxCutPrepRetries {
			return nil, nil
		}
		runtime.Gosched()
	}

	return t.cutCheckpointUnderColdGateLocked(ctx, applied, curPersisted, t.restoreGen.Load())
}

// checkpointCut is a checkpoint that has all of its state and is not on disk
// yet.  the commit uses only these values, because spills, refills and drops
// change the live values while the write runs with coldGateMu unlocked.
type checkpointCut struct {
	ckpt       coldqueue.CheckpointData
	writer     coldqueue.CheckpointWriter
	applied    uint64
	restoreGen uint64
	cutEpoch   uint64
	// tombSafeLSN is the lowest LSN of a cold record at the cut.  a record
	// spilled after the cut is not in this checkpoint.
	tombSafeLSN uint64
	// hintWrites is the count of relocation hints that this checkpoint
	// contains.  hints written after the cut need the next checkpoint.
	hintWrites    uint64
	retryErr      *error
	clearRetryErr bool

	liveColdPtrs           map[coldqueue.PointerHash]struct{}
	coldItemCount          int64
	evictedRunCount        int64
	evictedPendingFinCount int64
}

// write makes the checkpoint durable.  the caller can unlock coldGateMu, and
// must keep its reclaim mutex locked until the commit.
func (c *checkpointCut) write(ctx context.Context) error {
	if c.writer == nil {
		return nil
	}
	return c.writer.Write(ctx)
}

// commitCold makes the written checkpoint the latest one in the cold store.
// it writes nothing to disk.
func (c *checkpointCut) commitCold() error {
	if c.writer == nil {
		return nil
	}
	return c.writer.Commit()
}

// recycle removes the data of the cold blocks that the commit freed.  it needs
// no Table lock, because no spill, refill, read or drop uses a freed block.
func (c *checkpointCut) recycle() {
	if c.writer != nil {
		c.writer.Recycle()
	}
}

// writeAndCommitCheckpoint writes cut with coldGateMu unlocked, then locks
// coldGateMu to commit it, then recycles the freed cold blocks with coldGateMu
// unlocked.  the caller keeps its reclaim mutex locked from the cut to the
// end, so Close and a restore cannot run between the steps.
func (t *Table) writeAndCommitCheckpoint(ctx context.Context, cut *checkpointCut) (coldqueue.CheckpointData, bool, error) {
	writeAt := t.clock.MonoNow()
	writeErr := cut.write(ctx)
	waitAt := t.observeColdGate(ColdGateWrite, writeAt)
	t.coldGateMu.Lock()
	lockedAt := t.observeColdGate(ColdGateWaitCheckpoint, waitAt)
	ckpt, wrote, err := t.commitCheckpointUnderColdGateLocked(cut, writeErr)
	recycleAt := t.observeColdGate(ColdGateCommit, lockedAt)
	t.coldGateMu.Unlock()
	cut.recycle()
	t.observeColdGate(ColdGateRecycle, recycleAt)
	return ckpt, wrote, err
}

// cutCheckpointUnderColdGateLocked captures a deep copy of DRAM state, unlocks
// cmu (rank 18), flushes ColdQueueStore and ColdIndex, encodes the 0x13
// checkpoint and cuts it in the cold store.  the caller locks reclaimMu (15),
// coldGateMu (17), and cmu (18) on entry.  on return cmu is unlocked and
// coldGateMu remains locked.
func (t *Table) cutCheckpointUnderColdGateLocked(ctx context.Context, applied, curPersisted, restoreGen uint64) (*checkpointCut, error) {
	phaseAt := t.clock.MonoNow()
	retryErr := t.lastColdIdxRetryErr.Load()
	cutEpoch := t.currentSpillEpoch.Load()
	nextEp := t.allocStagedEpochLocked()
	t.setCurrentSpillEpoch(nextEp)
	abortedEpochs := t.coldIdxRawAbortedState()

	evRunSt := t.runs.evictedState()
	seenEntries, seenMaxSec := t.seenRing.SnapshotUnsorted()
	snap := ckptSnapshot{
		NextLeaseToken:             t.nextLeaseToken.Load(),
		LastAppliedNowMS:           t.lastAppliedNowMS.Load(),
		ColdIdxCommittedEpoch:      cutEpoch,
		ColdIdxAbortedEpochs:       append([]EpochRange(nil), abortedEpochs...),
		UnscrubbedDropLSN:          t.unscrubbedDropLSN.Load(),
		SeenMaxSec:                 seenMaxSec,
		SeenEntries:                seenEntries,
		EvictedColdItemCount:       t.evictedColdItemCount.Load(),
		EvictedColdWheelCount:      t.evictedColdWheelCount.Load(),
		EvictedColdPtrCount:        t.coldEvictedPtrCount.Load(),
		EvictedReadyPtrCount:       t.evictedReadyPtrCount.Load(),
		EvictedShallowPtrCount:     t.evictedShallowPtrCount.Load(),
		EvictedShallowItemCount:    t.evictedShallowItemCount.Load(),
		EvictedShallowTombSafeLSN:  t.evictedShallowTombSafeLSN,
		EvictedRunCount:            evRunSt.RunCount,
		EvictedRunItemCount:        evRunSt.RunItemCount,
		EvictedRunFOECount:         evRunSt.RunFOECount,
		EvictedRunUnfinalizedCount: evRunSt.RunUnfinalizedCount,
		EvictedSingletonLockCount:  evRunSt.SingletonLockCount,
		EvictedPendingFinCount:     t.evictedPendingFinCount.Load(),
		EvictedRunDigest:           evRunSt.Digest,
	}
	snap.ScopePriorities, snap.PausedScopes = t.scopeCtrl.SnapshotUnsorted()
	snap.TrackedRuns = t.runs.SnapshotUnsorted()
	snap.PendingFinalizes = t.pendingFinalizes.Snapshot()

	// Snapshot L0 (including inTransit L0 promotions) BEFORE scanning stripes
	// so any item promoted L0 -> HeadWindow during the scan is deduplicated
	// rather than lost.
	l0Snap := t.l0.SnapshotEntries()

	tSnap := t.tombstones.Snapshot()
	snap.TombEpochSeq = tSnap.EpochSeq
	snap.GroupTombs = tSnap.Groups
	snap.ItemTombs = tSnap.Items
	snap.PointerTombs = tSnap.Pointers
	snap.BulkRules = tSnap.Rules
	snap.ColdSuperseded = tSnap.Superseded

	var inTransitSnap []inTransitColdItem
	t.trackerMu.Lock()
	if len(t.inTransitCold) > 0 {
		inTransitSnap = make([]inTransitColdItem, 0, len(t.inTransitCold))
		for _, it := range t.inTransitCold {
			if !it.FromSpill {
				inTransitSnap = append(inTransitSnap, it)
			}
		}
	}
	t.trackerMu.Unlock()

	hotCount := max(0, int(t.hotItemCount.Load()))
	snap.HeadItems = make([]ckptHotItem, 0, hotCount+len(inTransitSnap))
	snap.L0Items = make([]ckptHotItem, 0, len(l0Snap))
	snap.Pointers = make([]ckptPointerMeta, 0, max(0, t.readyPointerCount.Load()))

	// a promotion or refill can put an item from l0Snap or inTransitSnap
	// in a head window.  the checkpoint must include each item only once.
	var seenHot map[queue.ItemKey]struct{}
	if len(l0Snap) > 0 || len(inTransitSnap) > 0 {
		seenHot = make(map[queue.ItemKey]struct{}, hotCount)
	}
	type deadColdPtr struct {
		stripeIdx int
		ptrHash   coldqueue.PointerHash
		dirtyGen  uint64
	}
	var deadColdPtrs []deadColdPtr

	var arenaReadErr error
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		var liveColdPtrs map[coldqueue.PointerHash]struct{}
		if len(st.coldDirtyPtrs) > 0 {
			liveColdPtrs = make(map[coldqueue.PointerHash]struct{}, len(st.ptrs))
		}
		for ptr, ps := range st.ptrs {
			if liveColdPtrs != nil && ps.coldCount > 0 {
				liveColdPtrs[ptr.PointerHash()] = struct{}{}
			}
			if ps.backlog() == 0 && ps.inProgCount == 0 && !ps.parked && ps.lastUnparkedAtMS == 0 {
				continue
			}
			snap.Pointers = append(snap.Pointers, ckptPointerMeta{
				Pointer:          ptr,
				ColdCount:        ps.coldCount,
				ColdFloorMS:      ps.hw.coldFloorMS,
				ColdTailMaxAtMS:  ps.hw.coldTailMaxAtMS,
				ColdWheelCount:   ps.coldWheelCount,
				ColdWheelMinAtMS: ps.coldWheelMinAtMS,
				Parked:           ps.parked,
				WakeAtMS:         ps.wakeAtMS,
				LastUnparkedAtMS: ps.lastUnparkedAtMS,
				Sequential:       ps.sequential && (ps.backlog() > 0 || ps.inProgCount > 0),
				StorageTier:      ps.coldStorageTier,
				ShallowFIFOBytes: ps.shallowFIFOBytes,
			})
			ps.hw.ForEach(func(e hotEntry) bool {
				idB, ckB, plB, err := t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
				if err != nil {
					arenaReadErr = fmt.Errorf("statestore/queue: checkpoint head item %x arena read: %w", e.ItemIDHash, err)
					return false
				}
				if seenHot != nil {
					seenHot[e.ItemIDHash] = struct{}{}
				}
				snap.HeadItems = append(snap.HeadItems, ckptHotItem{
					Pointer:             ptr,
					AtMS:                e.AtMS,
					ItemIDHash:          e.ItemIDHash,
					GroupID:             e.GroupID,
					EnqueueLSN:          e.EnqueueLSN,
					LastMutLSN:          e.mutLSN(),
					Flags:               e.Flags,
					Attempt:             e.Attempt,
					ScavengeCount:       e.ScavengeCount,
					ProvisionalExpiries: e.ProvisionalExpiries,
					ItemID:              idB,
					ConstraintKeys:      ckB,
					Payload:             plB,
				})
				return true
			})
			if arenaReadErr != nil {
				break
			}
		}
		if arenaReadErr != nil {
			st.mu.Unlock()
			t.cmu.Unlock()
			return nil, arenaReadErr
		}
		for ptrHash := range st.coldDirtyPtrs {
			if _, hasLive := liveColdPtrs[ptrHash]; !hasLive {
				deadColdPtrs = append(deadColdPtrs, deadColdPtr{stripeIdx: i, ptrHash: ptrHash, dirtyGen: st.coldDirtyGen})
			}
		}
		st.mu.Unlock()
	}

	// Include any popped in-transit cold items that haven't landed in HeadWindow
	// yet: ColdQueueStore's PopOffsets already advanced past them and ps.coldCount
	// was already decremented at PopFIFO time, so storing them in HeadItems
	// guarantees zero crash loss across queue.pop.after_detach.
	for _, it := range inTransitSnap {
		ci := &it.Item
		if _, alreadyHot := seenHot[ci.ItemIDHash]; alreadyHot {
			continue
		}
		seenHot[ci.ItemIDHash] = struct{}{}
		snap.HeadItems = append(snap.HeadItems, ckptHotItem{
			Pointer:             it.Pointer,
			AtMS:                ci.AtMS,
			ItemIDHash:          ci.ItemIDHash,
			GroupID:             ci.GroupID,
			EnqueueLSN:          ci.EnqueueLSN,
			LastMutLSN:          coldItemMutLSN(ci),
			Flags:               ci.Flags,
			Attempt:             ci.Attempt,
			ScavengeCount:       ci.ScavengeCount,
			ProvisionalExpiries: ci.ProvisionalExpiries,
			ItemID:              cloneBytes(ci.ItemID),
			ConstraintKeys:      cloneBytes(ci.ConstraintKeys),
			Payload:             cloneBytes(ci.Payload),
		})
	}

	for _, ent := range l0Snap {
		if _, alreadyHot := seenHot[ent.Entry.ItemIDHash]; alreadyHot {
			continue
		}
		idB, ckB, plB, err := t.arena.ReadPackedItemCopy(ent.Entry.ArenaHandle, ent.Entry.EncodedLen)
		if err != nil {
			t.cmu.Unlock()
			return nil, fmt.Errorf("statestore/queue: checkpoint l0 item %x arena read: %w", ent.Entry.ItemIDHash, err)
		}
		snap.L0Items = append(snap.L0Items, ckptHotItem{
			Pointer:             ent.Pointer,
			AtMS:                ent.Entry.AtMS,
			ItemIDHash:          ent.Entry.ItemIDHash,
			GroupID:             ent.Entry.GroupID,
			EnqueueLSN:          ent.Entry.EnqueueLSN,
			LastMutLSN:          ent.Entry.mutLSN(),
			Flags:               ent.Entry.Flags,
			Attempt:             ent.Entry.Attempt,
			ScavengeCount:       ent.Entry.ScavengeCount,
			ProvisionalExpiries: ent.Entry.ProvisionalExpiries,
			FarFuture:           ent.farFuture,
			ItemID:              idB,
			ConstraintKeys:      ckB,
			Payload:             plB,
		})
	}

	leases := t.inProg.Snapshot()
	snap.InProgItems = make([]ckptInProgItem, 0, len(leases))
	for _, ip := range leases {
		idB, ckB, plB, err := t.arena.ReadPackedItemCopy(ip.ArenaHandle, ip.EncodedLen)
		if err != nil {
			t.cmu.Unlock()
			return nil, fmt.Errorf("statestore/queue: checkpoint inprog item %x arena read: %w", ip.ItemIDHash, err)
		}
		var cid []byte
		if ip.ClientIDLen > 0 {
			cid = append([]byte(nil), ip.ClientID[:ip.ClientIDLen]...)
		}
		ipMutLSN := ip.LastMutLSN
		if ipMutLSN < ip.EnqueueLSN {
			ipMutLSN = ip.EnqueueLSN
		}
		snap.InProgItems = append(snap.InProgItems, ckptInProgItem{
			Pointer:             ip.Pointer,
			AtMS:                ip.AtMS,
			ItemIDHash:          ip.ItemIDHash,
			GroupID:             ip.GroupID,
			EnqueueLSN:          ip.EnqueueLSN,
			LastMutLSN:          ipMutLSN,
			Flags:               ip.Flags,
			Attempt:             ip.Attempt,
			ScavengeCount:       ip.ScavengeCount,
			ProvisionalExpiries: ip.ProvisionalExpiries,
			LeaseToken:          ip.LeaseToken,
			LeaseVersion:        ip.LeaseVersion,
			ClaimedAtMS:         ip.ClaimedAtMS,
			LeaseExpiresAtMS:    ip.LeaseExpiresAtMS,
			OwnerID:             ip.OwnerID,
			ClientID:            cid,
			ItemID:              idB,
			ConstraintKeys:      ckB,
			Payload:             plB,
		})
	}

	// All mutable DRAM state has been deep-copied into snap: release QueueCommit
	// now so foreground commits proceed immediately during sorting, cold flush,
	// encoding, and checkpoint disk sync.
	t.cmu.Unlock()
	phaseAt = t.observeColdGate(ColdGateCapture, phaseAt)

	sortScopeControlSnapshot(snap.ScopePriorities, snap.PausedScopes)
	sortRunTrackerSnapshot(snap.TrackedRuns)

	sim.BuggifyYield("queue.checkpoint.after_capture")

	// 3. While coldGateMu is still locked (preventing any concurrent spill,
	//    refill, promotion, or deferred cold block drop from mutating
	//    ColdQueueStore between snapshot capture and WriteCheckpoint) and OFF
	//    cmu, drop any dead cold FIFO copies for pointers whose coldCount is 0
	//    at the snapshot cut (reclaiming dead staging slabs and unsealed 0x11
	//    slots before FlushUpTo), then durably flush all cold blocks up to
	//    applied (<= curPersisted) BEFORE committing 0x13.
	if t.cold != nil && len(deadColdPtrs) > 0 {
		hasEvicted := t.coldEvictedPtrCount.Load() > 0 && t.coldIdx != nil
		var maxValid uint64
		var aborted []EpochRange
		if hasEvicted {
			maxValid, aborted = t.coldIdxReadState()
		}
		for _, dp := range deadColdPtrs {
			if hasEvicted {
				if ptr, ok, rErr := t.resolvePointerKeyAt(dp.ptrHash, maxValid, aborted); rErr != nil {
					// Transient error: skip dropping conservatively.
					continue
				} else if ok {
					if meta, hasMeta, mErr := t.coldIdx.GetPointerMeta(ptr.Scope.L4, dp.ptrHash, maxValid, aborted); mErr != nil || (hasMeta && meta.ColdCount > 0) {
						// Live evicted pointer (or transient error): do NOT drop!
						continue
					}
				}
			}
			if _, err := t.cold.DropPointerFIFO(t.vshard, dp.ptrHash, math.MaxUint64); err == nil {
				retEp, sErr := t.dropShallowFIFOPointerUnderColdGateLocked(dp.ptrHash, math.MaxUint64)
				if sErr != nil {
					t.recordColdIdxRetryErr(sErr)
				} else if retEp > cutEpoch {
					// Include the dead-pointer shallow retirement inside this
					// 0x13 cut (coldGateMu is held exclusively so no other cold
					// writes occurred) so crash recovery preserves the retirement
					// and post-checkpoint Drain deletes it immediately.
					cutEpoch = retEp
					snap.ColdIdxCommittedEpoch = cutEpoch
				}
				t.raiseUnscrubbedDropLSN(max(uint64(1), applied))
				if sErr == nil {
					st := &t.stripes[dp.stripeIdx]
					st.mu.Lock()
					if st.coldDirtyGen == dp.dirtyGen {
						delete(st.coldDirtyPtrs, dp.ptrHash)
					}
					st.mu.Unlock()
				}
			} else {
				t.recordColdFatalErr(err)
			}
		}
		if curDrop := t.unscrubbedDropLSN.Load(); curDrop > snap.UnscrubbedDropLSN {
			snap.UnscrubbedDropLSN = curDrop
		}
	}
	if err := t.lastColdIdxFatalError(); err != nil {
		return nil, err
	}
	if t.cold != nil && applied > 0 {
		if err := t.cold.FlushUpTo(ctx, t.vshard, applied); err != nil {
			t.recordColdFatalErr(err)
			return nil, err
		}
	}
	phaseAt = t.observeColdGate(ColdGateColdFlush, phaseAt)
	if t.coldIdx != nil {
		var shallowPtrCount, shallowItemCount, totalColdItems int64
		for i := range snap.Pointers {
			pm := &snap.Pointers[i]
			totalColdItems += pm.ColdCount
			if pm.StorageTier == ColdStorageTierPebble && pm.ColdCount > pm.ColdWheelCount {
				shallowPtrCount++
				shallowItemCount += pm.ColdCount - pm.ColdWheelCount
			}
		}
		totalColdItems += snap.EvictedColdItemCount
		cutID := newCheckpointCutID(t.vshard, cutEpoch, applied)
		// Stamp shared 128-bit CutID for all checkpoints backed by an external
		// ColdIndex with any live cold items (evicted, shallow FIFO, or ODirect
		// FIFO/wheel), and for any evicted/shallow checkpoint.
		if snap.EvictedColdPtrCount > 0 || snap.EvictedColdItemCount > 0 || snap.EvictedColdWheelCount > 0 ||
			snap.EvictedReadyPtrCount > 0 || snap.EvictedShallowPtrCount > 0 || snap.EvictedShallowItemCount > 0 ||
			snap.EvictedRunCount > 0 || snap.EvictedPendingFinCount > 0 ||
			shallowPtrCount > 0 || shallowItemCount > 0 ||
			(!t.ownsColdIdx && totalColdItems > 0) {
			snap.ColdIdxCutID = cutID
		}
		cutBinding := ColdCheckpointCutBinding{
			CutEpoch:                   cutEpoch,
			CheckpointLSN:              applied,
			EvictedPtrCount:            snap.EvictedColdPtrCount,
			EvictedItemCount:           snap.EvictedColdItemCount,
			EvictedWheelCount:          snap.EvictedColdWheelCount,
			ShallowFIFOPtrCount:        shallowPtrCount,
			ShallowFIFOItemCount:       shallowItemCount,
			CutID:                      cutID,
			EvictedReadyPtrCount:       snap.EvictedReadyPtrCount,
			EvictedShallowPtrCount:     snap.EvictedShallowPtrCount,
			EvictedShallowItemCount:    snap.EvictedShallowItemCount,
			EvictedRunCount:            snap.EvictedRunCount,
			EvictedRunItemCount:        snap.EvictedRunItemCount,
			EvictedRunFOECount:         snap.EvictedRunFOECount,
			EvictedRunUnfinalizedCount: snap.EvictedRunUnfinalizedCount,
			EvictedSingletonLockCount:  snap.EvictedSingletonLockCount,
			EvictedPendingFinCount:     snap.EvictedPendingFinCount,
			EvictedRunDigest:           snap.EvictedRunDigest,
		}
		if err := t.coldIdx.RecordCheckpointCut(cutBinding); err != nil {
			t.recordColdIdxRetryErr(err)
			return nil, err
		}
		if err := t.coldIdx.Flush(ctx); err != nil {
			return nil, err
		}
	}

	phaseAt = t.observeColdGate(ColdGateIndexFlush, phaseAt)
	payload := encodeCheckpointPayload(&snap)
	cut := &checkpointCut{
		ckpt: coldqueue.CheckpointData{
			CheckpointLSN:      applied,
			PersistedCommitLSN: curPersisted,
			Payload:            payload,
		},
		applied:                applied,
		restoreGen:             restoreGen,
		cutEpoch:               cutEpoch,
		tombSafeLSN:            t.liveColdTombSafeLSNLocked(),
		hintWrites:             t.pendingHintWrites,
		retryErr:               retryErr,
		clearRetryErr:          t.pendingEvictedColdDecCount() == 0,
		evictedRunCount:        snap.EvictedRunCount,
		evictedPendingFinCount: snap.EvictedPendingFinCount,
	}
	for i := range snap.Pointers {
		if snap.Pointers[i].ColdCount > 0 {
			if cut.liveColdPtrs == nil {
				cut.liveColdPtrs = make(map[coldqueue.PointerHash]struct{})
			}
			cut.liveColdPtrs[snap.Pointers[i].Pointer.PointerHash()] = struct{}{}
			cut.coldItemCount += snap.Pointers[i].ColdCount
		}
	}
	cut.coldItemCount += snap.EvictedColdItemCount
	if t.cold != nil {
		w, err := t.cold.CutCheckpoint(t.vshard, cut.ckpt)
		if err != nil {
			t.recordColdFatalErr(err)
			return nil, err
		}
		cut.writer = w
	}
	t.ckptCutPending++
	t.observeColdGate(ColdGateEncode, phaseAt)
	return cut, nil
}

// commitCheckpointUnderColdGateLocked commits a written checkpoint in the cold
// store and applies it to the Table.  it changes nothing in the Table if the
// write failed, or if Close or a restore ran after the cut, because the cut
// values do not describe that Table.  the caller locks coldGateMu.
func (t *Table) commitCheckpointUnderColdGateLocked(cut *checkpointCut, writeErr error) (coldqueue.CheckpointData, bool, error) {
	t.ckptCutPending--
	if writeErr == nil {
		writeErr = cut.commitCold()
	}
	if errors.Is(writeErr, coldqueue.ErrCheckpointSuperseded) {
		// the values of this cut are older than the checkpoint on disk.
		return coldqueue.CheckpointData{}, false, nil
	}
	if writeErr != nil {
		t.recordColdFatalErr(writeErr)
		return coldqueue.CheckpointData{}, false, writeErr
	}
	if t.closed.Load() {
		return coldqueue.CheckpointData{}, false, queue.ErrClosed
	}
	if t.restoreGen.Load() != cut.restoreGen {
		return coldqueue.CheckpointData{}, false, nil
	}
	// this checkpoint hydrated all pending work.  an error recorded after it
	// started is a new pointer and stays.
	if cut.clearRetryErr {
		t.lastColdIdxRetryErr.CompareAndSwap(cut.retryErr, nil)
	}
	if cut.cutEpoch > t.committedSpillEpoch.Load() {
		t.committedSpillEpoch.Store(cut.cutEpoch)
		t.ckptTombSafeLSN.Store(cut.tombSafeLSN)
		// the previous item and group records must survive until the
		// checkpoint includes the new locations.  only then request a scrub.
		if cut.hintWrites >= maxColdRelocations {
			t.coldPtrVersionWriteSeq.Add(coldPtrVersionScrubThreshold)
			t.pendingHintWrites -= min(cut.hintWrites, t.pendingHintWrites)
		}
	}
	t.ckptLiveColdPtrs = cut.liveColdPtrs
	t.ckptColdItemCount = cut.coldItemCount
	t.ckptEvictedRunCount = cut.evictedRunCount
	t.ckptEvictedPendingFinCount = cut.evictedPendingFinCount

	t.cmu.Lock()
	if !t.closed.Load() && t.restoreGen.Load() == cut.restoreGen && cut.applied > t.checkpointLSN.Load() {
		t.checkpointLSN.Store(cut.applied)
	}
	t.cmu.Unlock()

	// 4. Delete deferred run index keys retired <= cutEpoch now that the 0x13
	//    checkpoint cut is durable, and drain any persisted pendingColdOps
	//    queued while the flush and the write ran.  the caller deletes
	//    pendingIdxDeletes after it unlocks coldGateMu.
	t.drainPendingRunIdxDeletesUpToLocked(cut.cutEpoch)
	t.drainPendingColdOpsUnderGateLocked()
	return cut.ckpt, true, nil
}

// RestoreFromCheckpoint deterministically restores Table DRAM state from a
// 0x13 checkpoint cut (100% pure: no clock, no RNG, no disk I/O).
func (t *Table) RestoreFromCheckpoint(ckpt coldqueue.CheckpointData) error {
	t.reclaimMu.Lock()
	defer t.reclaimMu.Unlock()
	return t.restoreFromCheckpointUnlocked(ckpt)
}

func (t *Table) restoreFromCheckpointUnlocked(ckpt coldqueue.CheckpointData) error {
	var snap *ckptSnapshot
	if len(ckpt.Payload) > 0 {
		var err error
		snap, err = decodeCheckpointPayload(ckpt.Payload)
		if err != nil {
			return err
		}
	} else {
		snap = &ckptSnapshot{}
	}

	// Quiesce any in-flight drainCommittedLocked strictly OFF coldGateMu so an
	// apply retry waiting on coldGateMu can finish without deadlocking, while
	// applyQuiesceWaiters prevents new drains from starting during restore.
	t.cmu.Lock()
	if t.closed.Load() {
		t.cmu.Unlock()
		return queue.ErrClosed
	}
	t.incApplyQuiesceWaitersLocked()
	for t.applyDraining {
		t.applyCond.Wait()
	}
	t.cmu.Unlock()
	defer func() {
		t.cmu.Lock()
		t.decApplyQuiesceWaitersLocked()
		t.cmu.Unlock()
	}()

	// Acquire coldGateMu (rank 17) before cmu (rank 18) so any in-flight
	// off-cmu cold spill/refill completes before DRAM state is wiped, and so
	// Aux ColdIndex cut validation runs strictly OFF cmu. Wait for any in-flight
	// off-gate cold index deletes to finish before wiping or restoring epochs.
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	t.idxDeleteDraining++
	defer func() {
		t.idxDeleteDraining--
		t.idxDeleteCond.Broadcast()
	}()
	t.waitIdxDeletesQuiescedLocked()

	// Pre-validate Aux ColdIndex compatibility when restoring a checkpoint
	// containing evicted cold pointers or Pebble-backed shallow cold FIFO
	// pointers BEFORE locking cmu or mutating DRAM state:
	//  1. Verify a durable ColdCheckpointCutBinding exists for cutEpoch and
	//     matches CheckpointLSN, evicted totals, shallow FIFO totals, and the
	//     shared 128-bit CutID persisted in both snapshot families.
	//  2. Verify at least one live 'p'+'h' record exists when
	//     EvictedColdPtrCount > 0, and at least one live 'q' record exists when
	//     ShallowFIFOItemCount > 0 (rejects empty/mismatched Aux indices).
	var shallowPtrCount, shallowItemCount int64
	var sampleShallowPtr coldqueue.PointerHash
	hasSampleShallow := false
	for i := range snap.Pointers {
		pm := &snap.Pointers[i]
		if pm.StorageTier == ColdStorageTierPebble && pm.ColdCount > pm.ColdWheelCount {
			shallowPtrCount++
			shallowItemCount += pm.ColdCount - pm.ColdWheelCount
			if !hasSampleShallow {
				sampleShallowPtr = pm.Pointer.PointerHash()
				hasSampleShallow = true
			}
		}
	}
	if snap.EvictedColdPtrCount > 0 || snap.EvictedColdItemCount > 0 || snap.EvictedColdWheelCount > 0 ||
		snap.EvictedReadyPtrCount > 0 || snap.EvictedShallowPtrCount > 0 || snap.EvictedShallowItemCount > 0 ||
		snap.EvictedRunCount > 0 || snap.EvictedPendingFinCount > 0 ||
		shallowPtrCount > 0 || shallowItemCount > 0 || snap.ColdIdxCutID != ([16]byte{}) {
		if t.coldIdx == nil {
			return fmt.Errorf("statestore/queue: checkpoint requires ColdIndex (evicted=%d shallow=%d evRuns=%d evPendFin=%d cutID=%x): %w", snap.EvictedColdPtrCount, shallowPtrCount, snap.EvictedRunCount, snap.EvictedPendingFinCount, snap.ColdIdxCutID, errBadCheckpoint)
		}
		if snap.ColdIdxCommittedEpoch == 0 {
			return fmt.Errorf("statestore/queue: Aux-backed checkpoint has zero ColdIdxCommittedEpoch: %w", errBadCheckpoint)
		}
		binding, found, err := t.coldIdx.GetCheckpointCut(snap.ColdIdxCommittedEpoch)
		if err != nil {
			return fmt.Errorf("statestore/queue: read ColdIndex cut binding for epoch %d: %w", snap.ColdIdxCommittedEpoch, err)
		}
		if !found {
			return fmt.Errorf("statestore/queue: ColdIndex missing durable cut binding for checkpoint epoch %d: %w",
				snap.ColdIdxCommittedEpoch, errBadCheckpoint)
		}
		if binding.CheckpointLSN != ckpt.CheckpointLSN ||
			binding.EvictedPtrCount != snap.EvictedColdPtrCount ||
			binding.EvictedItemCount != snap.EvictedColdItemCount ||
			binding.EvictedWheelCount != snap.EvictedColdWheelCount ||
			binding.ShallowFIFOPtrCount != shallowPtrCount ||
			binding.ShallowFIFOItemCount != shallowItemCount ||
			binding.CutID != snap.ColdIdxCutID ||
			binding.EvictedReadyPtrCount != snap.EvictedReadyPtrCount ||
			binding.EvictedShallowPtrCount != snap.EvictedShallowPtrCount ||
			binding.EvictedShallowItemCount != snap.EvictedShallowItemCount ||
			binding.EvictedRunCount != snap.EvictedRunCount ||
			binding.EvictedRunItemCount != snap.EvictedRunItemCount ||
			binding.EvictedRunFOECount != snap.EvictedRunFOECount ||
			binding.EvictedRunUnfinalizedCount != snap.EvictedRunUnfinalizedCount ||
			binding.EvictedSingletonLockCount != snap.EvictedSingletonLockCount ||
			binding.EvictedPendingFinCount != snap.EvictedPendingFinCount ||
			binding.EvictedRunDigest != snap.EvictedRunDigest {
			return fmt.Errorf("statestore/queue: ColdIndex cut binding mismatch for epoch %d (aux=%+v, ckpt lsn=%d ptrs=%d items=%d wheel=%d ready=%d evShallowPtrs=%d evShallowItems=%d shallowPtrs=%d shallowItems=%d evRuns=%d evRunItems=%d evFOE=%d evUnfin=%d evLocks=%d evPendFin=%d evDigest=%x cutID=%x): %w",
				snap.ColdIdxCommittedEpoch, binding, ckpt.CheckpointLSN, snap.EvictedColdPtrCount, snap.EvictedColdItemCount, snap.EvictedColdWheelCount, snap.EvictedReadyPtrCount, snap.EvictedShallowPtrCount, snap.EvictedShallowItemCount, shallowPtrCount, shallowItemCount, snap.EvictedRunCount, snap.EvictedRunItemCount, snap.EvictedRunFOECount, snap.EvictedRunUnfinalizedCount, snap.EvictedSingletonLockCount, snap.EvictedPendingFinCount, snap.EvictedRunDigest, snap.ColdIdxCutID, errBadCheckpoint)
		}
		if snap.EvictedRunCount > 0 {
			rRes, rErr := t.coldIdx.ListColdRunsAll(ColdRunListAllOptions{
				Limit:           1,
				MaxPhysicalKeys: 0,
			}, snap.ColdIdxCommittedEpoch, snap.ColdIdxAbortedEpochs)
			if rErr != nil {
				return fmt.Errorf("statestore/queue: verify ColdIndex evicted run records for epoch %d: %w", snap.ColdIdxCommittedEpoch, rErr)
			}
			if len(rRes.Runs) == 0 {
				return fmt.Errorf("statestore/queue: ColdIndex has zero live evicted run records for checkpoint epoch %d (want %d): %w",
					snap.ColdIdxCommittedEpoch, snap.EvictedRunCount, errBadCheckpoint)
			}
		}
		if snap.EvictedPendingFinCount > 0 {
			fRes, fErr := t.coldIdx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{
				Limit:           1,
				MaxPhysicalKeys: 0,
			}, snap.ColdIdxCommittedEpoch, snap.ColdIdxAbortedEpochs)
			if fErr != nil {
				return fmt.Errorf("statestore/queue: verify ColdIndex evicted pending finalize records for epoch %d: %w", snap.ColdIdxCommittedEpoch, fErr)
			}
			if len(fRes.Entries) == 0 {
				return fmt.Errorf("statestore/queue: ColdIndex has zero live evicted pending finalize records for checkpoint epoch %d (want %d): %w",
					snap.ColdIdxCommittedEpoch, snap.EvictedPendingFinCount, errBadCheckpoint)
			}
		}
		if snap.EvictedColdPtrCount > 0 {
			page, _, lErr := t.coldIdx.ListPointerMetaAll(ColdPointerListAllOptions{Limit: 1}, snap.ColdIdxCommittedEpoch, snap.ColdIdxAbortedEpochs)
			if lErr != nil {
				return fmt.Errorf("statestore/queue: verify ColdIndex evicted pointer records for epoch %d: %w", snap.ColdIdxCommittedEpoch, lErr)
			}
			if len(page) == 0 {
				return fmt.Errorf("statestore/queue: ColdIndex has zero live evicted pointer records for checkpoint epoch %d (want %d): %w",
					snap.ColdIdxCommittedEpoch, snap.EvictedColdPtrCount, errBadCheckpoint)
			}
		}
		if snap.EvictedReadyPtrCount > 0 {
			rRes, rErr := t.coldIdx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes:           1,
				MaxPointersPerScope: 1,
				MaxTotalPointers:    1,
				MaxPhysicalKeys:     math.MaxInt,
			}, snap.ColdIdxCommittedEpoch, snap.ColdIdxAbortedEpochs)
			if rErr != nil {
				return fmt.Errorf("statestore/queue: verify ColdIndex evicted ready records for epoch %d: %w", snap.ColdIdxCommittedEpoch, rErr)
			}
			if len(rRes.Candidates) == 0 {
				return fmt.Errorf("statestore/queue: ColdIndex has zero live ready records for checkpoint epoch %d (want %d): %w",
					snap.ColdIdxCommittedEpoch, snap.EvictedReadyPtrCount, errBadCheckpoint)
			}
		}
		if snap.EvictedShallowPtrCount > 0 && !hasSampleShallow {
			var cursorL4 [16]byte
			var cursorHash coldqueue.PointerHash
			hasCursor := false
			for !hasSampleShallow {
				page, hasMore, lErr := t.coldIdx.ListPointerMetaAll(ColdPointerListAllOptions{
					HasCursor:              hasCursor,
					CursorAfterScopeL4:     cursorL4,
					CursorAfterPointerHash: cursorHash,
					Limit:                  256,
				}, snap.ColdIdxCommittedEpoch, snap.ColdIdxAbortedEpochs)
				if lErr != nil {
					return fmt.Errorf("statestore/queue: sample evicted shallow pointer for epoch %d: %w", snap.ColdIdxCommittedEpoch, lErr)
				}
				for _, pm := range page {
					if isColdMetaShallow(pm) {
						sampleShallowPtr = pm.PointerHash
						hasSampleShallow = true
						break
					}
				}
				if hasSampleShallow || !hasMore || len(page) == 0 {
					break
				}
				last := page[len(page)-1]
				cursorL4 = last.Pointer.Scope.L4
				cursorHash = last.PointerHash
				hasCursor = true
			}
			if !hasSampleShallow {
				return fmt.Errorf("statestore/queue: ColdIndex has zero live evicted shallow pointer records for checkpoint epoch %d (want %d): %w",
					snap.ColdIdxCommittedEpoch, snap.EvictedShallowPtrCount, errBadCheckpoint)
			}
		}
		if hasSampleShallow {
			qItems, qErr := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: sampleShallowPtr,
				Lane:        coldqueue.LaneNormal,
				Limit:       1,
			}, snap.ColdIdxCommittedEpoch, snap.ColdIdxAbortedEpochs)
			if qErr != nil {
				return fmt.Errorf("statestore/queue: verify ColdIndex shallow FIFO records for epoch %d: %w", snap.ColdIdxCommittedEpoch, qErr)
			}
			if len(qItems) == 0 {
				return fmt.Errorf("statestore/queue: ColdIndex has zero live shallow FIFO records for checkpoint epoch %d (want %d): %w",
					snap.ColdIdxCommittedEpoch, shallowItemCount+snap.EvictedShallowItemCount, errBadCheckpoint)
			}
		}
	}

	t.cmu.Lock()
	defer t.cmu.Unlock()
	if t.closed.Load() {
		return queue.ErrClosed
	}

	// Pre-validate lease token shard prefix BEFORE mutating DRAM state.
	// Allow NextLeaseToken == 0 for fresh/empty snapshots.
	if snap.NextLeaseToken != 0 && (snap.NextLeaseToken&queue.LeaseTokenShardMask) != t.leaseTokenPrefix {
		return fmt.Errorf("statestore/queue: checkpoint lease token prefix %#x != table prefix %#x: %w",
			snap.NextLeaseToken&queue.LeaseTokenShardMask, t.leaseTokenPrefix, errBadCheckpoint)
	}

	// Pre-validate item bounds and runTracker/pendingFinalizes invariants
	// BEFORE clearing existing state or advancing ANY LSN watermark. User-data
	// items allocate via AllocPackedItemForce during restore so dynamically
	// shrinking ArenaMaxBytes below a checkpoint's hot footprint never blocks
	// crash recovery or follower snapshot install; excess live bytes drain
	// naturally via spill/ack. Finalize items (ItemFlagFinalize) allocate from
	// the dedicated decoupled 64-byte finalize pool.
	var matFinGIDs map[[16]byte]struct{}
	validateItem := func(ptr queue.PointerKey, flags uint16, gid [16]byte, itemIDHash queue.ItemKey, itemID, ck, pl []byte) error {
		if len(itemID) > queue.MaxItemIDBytes || len(ck) > queue.MaxConstraintKeysBytes || len(pl) > queue.MaxItemPayloadBytes {
			return errBadCheckpoint
		}
		if flags&queue.ItemFlagFinalize != 0 {
			if len(ck) != 0 || len(pl) != 0 || packedItemSize(itemID, ck, pl) > arenaFinalizeChunkSize {
				return errBadCheckpoint
			}
			if !queue.IsFinalizePointer(ptr) {
				return fmt.Errorf("statestore/queue: finalize item on non-finalize pointer: %w", errBadCheckpoint)
			}
			wantID := queue.FinalizeItemIDBuf(gid)
			if !bytes.Equal(itemID, wantID[:]) || itemIDHash != queue.FinalizeItemKey(gid) {
				return fmt.Errorf("statestore/queue: finalize item ID mismatch for groupID %x: %w", gid, errBadCheckpoint)
			}
			if matFinGIDs == nil {
				matFinGIDs = make(map[[16]byte]struct{})
			}
			if _, dup := matFinGIDs[gid]; dup {
				return fmt.Errorf("statestore/queue: duplicate materialized finalize item for groupID %x: %w", gid, errBadCheckpoint)
			}
			matFinGIDs[gid] = struct{}{}
			return nil
		}
		if queue.IsFinalizePointer(ptr) || queue.IsFinalizeItemID(itemID) || queue.IsFinalizeItemKey(gid, itemIDHash) {
			return fmt.Errorf("statestore/queue: non-finalize item uses finalize pointer or item ID: %w", errBadCheckpoint)
		}
		return nil
	}
	for i := range snap.HeadItems {
		it := &snap.HeadItems[i]
		if err := validateItem(it.Pointer, it.Flags, it.GroupID, it.ItemIDHash, it.ItemID, it.ConstraintKeys, it.Payload); err != nil {
			return err
		}
	}
	for i := range snap.L0Items {
		it := &snap.L0Items[i]
		if err := validateItem(it.Pointer, it.Flags, it.GroupID, it.ItemIDHash, it.ItemID, it.ConstraintKeys, it.Payload); err != nil {
			return err
		}
	}
	for i := range snap.InProgItems {
		ip := &snap.InProgItems[i]
		if err := validateItem(ip.Pointer, ip.Flags, ip.GroupID, ip.ItemIDHash, ip.ItemID, ip.ConstraintKeys, ip.Payload); err != nil {
			return err
		}
	}
	if len(snap.TrackedRuns) > 0 || len(snap.PendingFinalizes) > 0 {
		probe := newRunTracker()
		if err := probe.Restore(snap.TrackedRuns); err != nil {
			return err
		}
		if len(snap.PendingFinalizes) > 0 {
			seenPF := make(map[[16]byte]struct{}, len(snap.PendingFinalizes))
			var zero [16]byte
			for i := range snap.PendingFinalizes {
				pe := &snap.PendingFinalizes[i]
				gid := pe.GroupID
				if _, dup := seenPF[gid]; dup {
					return fmt.Errorf("statestore/queue: duplicate pendingFinalize groupID in checkpoint: %w", errBadCheckpoint)
				}
				seenPF[gid] = struct{}{}
				if _, dupMat := matFinGIDs[gid]; dupMat {
					return fmt.Errorf("statestore/queue: groupID in both materialized finalize item and pendingFinalizes: %w", errBadCheckpoint)
				}
				rIdx, ok := probe.runIdx[gid]
				if !ok || !probe.runAt(rIdx).Finalizing {
					return fmt.Errorf("statestore/queue: pendingFinalize groupID %x is not a Finalizing tracked run: %w", gid, errBadCheckpoint)
				}
				run := probe.runAt(rIdx)
				runScope := probe.scopeAt(run.ScopeIdx).Scope
				if runScope.L4 != pe.Scope.L4 ||
					(pe.Scope.L1 != zero && runScope.L1 != zero && pe.Scope.L1 != runScope.L1) ||
					(pe.Scope.L2 != zero && runScope.L2 != zero && pe.Scope.L2 != runScope.L2) ||
					(pe.Scope.L3 != zero && runScope.L3 != zero && pe.Scope.L3 != runScope.L3) {
					return fmt.Errorf("statestore/queue: pendingFinalize groupID %x scope mismatch: %w", gid, errBadCheckpoint)
				}
			}
		}
	}

	t.restoreGen.Add(1)
	t.maxReplicatedClaimLSN.Store(0)
	t.coldPrefetchGen.Add(1)
	t.applyTrackAsyncSpill = false
	t.applyAsyncSpillPtrs = nil
	if t.asyncSpill != nil {
		t.asyncSpill.resetHeadroomBackoff()
	}
	if t.followerPrefetch != nil {
		t.followerPrefetch.clear()
	}
	// Keep runOwnerSeq and ptrOwnerSeq odd across the entire in-place
	// replacement (including early error returns) so lock-free readers never
	// observe cleared DRAM state or counts before restored state is installed.
	runSeqEntered := t.beginRunOwnerSeqLocked()
	defer func() {
		// Re-bump restoreGen & coldPrefetchGen and clear followerPrefetch
		// AFTER all overlay/tombstone/ColdIndex restore mutations complete
		// (including any early error exit) while cmu + coldGateMu are still
		// held and ptrOwnerSeq is still odd, so no racing runPass() can admit
		// pre-restore entries or poison lastScannedLSN under post-restore gens.
		t.restoreGen.Add(1)
		t.coldPrefetchGen.Add(1)
		if t.followerPrefetch != nil {
			t.followerPrefetch.clear()
		}
		t.endRunOwnerSeqLocked(runSeqEntered)
		t.ptrOwnerSeq.Add(1)
	}()
	t.ptrOwnerSeq.Add(1)

	// 1. Clear all existing volatile DRAM state & free off-heap ArenaHandles.
	t.qmu.Lock()
	t.omu.Lock()
	r := t.overlayHead
	t.overlayHead = nil
	t.overlayTail = nil
	t.pendingCancels = nil
	t.pendingCancelN.Store(0)
	t.maxStagedParkLSN.Store(0)
	t.omu.Unlock()
	t.qmu.Unlock()
	for r != nil {
		next := r.next
		r.next = nil
		t.releaseOverlayReserved(r)
		t.releaseOverlayRec(r)
		r = next
	}
	t.setPartialApplyLSNLocked(0)
	t.lastApplyErr.Store(nil)
	t.lastColdFatalErr.Store(nil)
	t.lastColdMaintErr.Store(nil)
	t.lastColdIdxFatalErr.Store(nil)
	t.lastColdIdxRetryErr.Store(nil)
	clear(t.stormPromotedInFlight)
	t.hasEverSpilled.Store(false)
	t.pendingColdOps = nil
	t.hasPendingColdOps.Store(false)
	t.coldNextPromoteMS.Store(0)
	t.resetPendingIdxDeletesLocked()
	t.committedSpillEpoch.Store(0)
	t.ckptLiveColdPtrs = nil
	t.ckptColdItemCount = 0
	t.ckptEvictedRunCount = 0
	t.ckptEvictedPendingFinCount = 0
	t.evictedRunCount.Store(0)
	t.evictedPendingFinCount.Store(0)
	// Switch all cold Blooms to unseeded bypass and cancel any in-flight off-gate
	// rebuild immediately during wipe so mid-restore errors or incremental count
	// restoration never expose stale pre-restore bitsets.
	t.resetAllColdBloomsUnseededLocked()
	t.coldRunVersionWriteSeq.Store(0)
	t.coldRunVersionScrubbedSeq.Store(0)
	t.coldPendingFinCursor = coldPendingFinalizeScanCursor{}
	t.pendingFinSpillCursorGID = [16]byte{}
	t.pendingFinSpillHasCursor = false
	t.evictedCancelMu.Lock()
	t.evictedCancelPending = nil
	t.evictedCancelMu.Unlock()
	t.pendingEvictedWheelDecs = nil
	t.pendingWheelDecCount.Store(0)
	t.pendingEvictedFIFODecs = nil
	t.pendingFIFODecCount.Store(0)
	t.coldEvictedPtrCount.Store(0)
	t.evictedColdItemCount.Store(0)
	t.evictedColdWheelCount.Store(0)
	t.evictedReadyPtrCount.Store(0)
	t.evictedSeqPtrCount.Store(0)
	t.evictedSeqMayExist.Store(false)
	t.evictedShallowPtrCount.Store(0)
	t.evictedShallowItemCount.Store(0)
	t.setEvictedShallowTombSafeLSNLocked(0)
	t.resetEvictedShallowSweepLocked()
	t.unhydratedDeltaCount.Store(0)
	t.shallowColdPtrCount.Store(0)
	t.hasEverUsedShallowCold.Store(false)
	t.pendingHintWrites = 0
	t.coldPtrVersionWriteSeq.Store(0)
	t.coldPtrVersionScrubbedSeq.Store(0)
	t.resetColdScrubLocked()
	t.unscrubbedDropLSN.Store(0)

	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for _, ps := range st.ptrs {
			for {
				e, ok := ps.hw.PopMin()
				if !ok {
					break
				}
				_ = t.arena.Free(e.ArenaHandle)
			}
		}
		st.ptrs = make(map[queue.PointerKey]*pointerState)
		st.ptrPeak = 0
		st.clearLRULocked()
		st.clearReadyLocked()
		clear(st.pendingEnqueues)
		clear(st.pendingClaims)
		clear(st.pendingSeqClaim)
		clear(st.coldDirtyPtrs)
		st.mu.Unlock()
	}
	t.ptrReg.Clear()
	for _, ent := range t.l0.Clear() {
		_ = t.arena.Free(ent.Entry.ArenaHandle)
	}
	for _, ip := range t.inProg.Clear() {
		_ = t.arena.Free(ip.ArenaHandle)
	}
	t.prov.Clear()
	t.prov.SetTerm(0)
	t.trackerMu.Lock()
	t.tracker.Clear()
	t.clearInTransitColdLocked()
	t.trackerMu.Unlock()
	t.tombstones.Clear()
	t.telemetry.Clear()
	t.seenRing.Clear()
	t.runs.Clear()
	t.pendingFinalizes.Clear()
	t.finalizeRearms.Store(0)
	t.scopeCtrl.Clear()

	t.backlogSize.Store(0)
	t.hotItemCount.Store(0)
	t.l0ItemCount.Store(0)
	t.coldItemCount.Store(0)
	t.inTransitCount.Store(0)
	t.inProgCount.Store(0)
	t.hotFinCount.Store(0)
	t.l0FinCount.Store(0)
	t.inProgFinCount.Store(0)
	t.hotFinHeap.Clear()
	t.hotFinMinAtMS.Store(math.MaxInt64)
	t.scavengeDropped.Store(0)
	t.readyPointerCount.Store(0)
	t.checkpointLSN.Store(0)
	t.appliedLSN.Store(0)
	t.committed.Store(0)
	t.lastLSN.Store(0)
	t.persistedCommitLSN.Store(0)
	t.lastAppliedNowMS.Store(0)

	// 2. Pre-allocate ALL arena handles before installing state or advancing watermarks.
	type allocSlot struct {
		h      ArenaHandle
		encLen uint32
	}
	headHandles := make([]allocSlot, len(snap.HeadItems))
	l0Handles := make([]allocSlot, len(snap.L0Items))
	inProgHandles := make([]allocSlot, len(snap.InProgItems))
	freeAllPreAlloc := func() {
		for _, s := range headHandles {
			if s.h != InvalidArenaHandle {
				_ = t.arena.Free(s.h)
			}
		}
		for _, s := range l0Handles {
			if s.h != InvalidArenaHandle {
				_ = t.arena.Free(s.h)
			}
		}
		for _, s := range inProgHandles {
			if s.h != InvalidArenaHandle {
				_ = t.arena.Free(s.h)
			}
		}
	}
	allocRestoreForceItem := func(flags uint16, itemID, ck, pl []byte) (ArenaHandle, uint32, error) {
		if flags&queue.ItemFlagFinalize != 0 {
			return t.arena.AllocPackedFinalizeItemForce(itemID)
		}
		return t.arena.AllocPackedItemForce(itemID, ck, pl)
	}
	// Allocate active InProg leases FIRST, then L0 items (requeued/future with
	// retry metadata), then HeadItems. Unmodified unleased HeadItems finalize
	// jobs strictly respect FinalizePoolMaxBytes and overflow into
	// t.pendingFinalizes when the finalize pool is full.
	for i := range snap.InProgItems {
		ip := &snap.InProgItems[i]
		h, encLen, err := allocRestoreForceItem(ip.Flags, ip.ItemID, ip.ConstraintKeys, ip.Payload)
		if err != nil {
			freeAllPreAlloc()
			if errors.Is(err, errArenaOutOfMemory) {
				return queue.ErrArenaFull
			}
			return err
		}
		inProgHandles[i] = allocSlot{h: h, encLen: encLen}
	}
	for i := range snap.L0Items {
		it := &snap.L0Items[i]
		h, encLen, err := allocRestoreForceItem(it.Flags, it.ItemID, it.ConstraintKeys, it.Payload)
		if err != nil {
			freeAllPreAlloc()
			if errors.Is(err, errArenaOutOfMemory) {
				return queue.ErrArenaFull
			}
			return err
		}
		l0Handles[i] = allocSlot{h: h, encLen: encLen}
	}
	var overflowedHeadFin []PendingFinalizeEntry
	materializedHeadCount := 0
	for i := range snap.HeadItems {
		it := &snap.HeadItems[i]
		var (
			h      ArenaHandle
			encLen uint32
			err    error
		)
		if it.Flags&queue.ItemFlagFinalize != 0 {
			modified := it.Attempt > 0 || it.ScavengeCount > 0 || it.ProvisionalExpiries > 0 || it.LastMutLSN > it.EnqueueLSN
			if modified {
				h, encLen, err = t.arena.AllocPackedFinalizeItemForce(it.ItemID)
			} else {
				h, encLen, err = t.arena.AllocPackedFinalizeItem(it.ItemID)
				if errors.Is(err, errArenaOutOfMemory) {
					overflowedHeadFin = append(overflowedHeadFin, PendingFinalizeEntry{
						GroupID:    it.GroupID,
						Scope:      it.Pointer.Scope,
						EnqueueLSN: it.EnqueueLSN,
						AtMS:       it.AtMS,
					})
					continue
				}
			}
		} else {
			h, encLen, err = t.arena.AllocPackedItemForce(it.ItemID, it.ConstraintKeys, it.Payload)
		}
		if err != nil {
			freeAllPreAlloc()
			if errors.Is(err, errArenaOutOfMemory) {
				return queue.ErrArenaFull
			}
			return err
		}
		headHandles[i] = allocSlot{h: h, encLen: encLen}
		materializedHeadCount++
	}

	// 3. Pre-ensure tracker capacity (materialized Hot + L0 + InProg only),
	//    restore tombstones + coldSuperseded, and reconcile ColdIndex epoch state.
	t.trackerMu.Lock()
	if err := t.tracker.EnsureCapacity(materializedHeadCount + len(snap.L0Items) + len(snap.InProgItems)); err != nil {
		t.trackerMu.Unlock()
		freeAllPreAlloc()
		return err
	}
	t.trackerMu.Unlock()

	if err := t.tombstones.Restore(tombstoneSnapshot{
		EpochSeq:   snap.TombEpochSeq,
		Groups:     snap.GroupTombs,
		Items:      snap.ItemTombs,
		Pointers:   snap.PointerTombs,
		Rules:      snap.BulkRules,
		Superseded: snap.ColdSuperseded,
	}); err != nil {
		freeAllPreAlloc()
		return err
	}
	t.reconcileColdIndexOnOpenLocked(snap.ColdIdxCommittedEpoch, snap.ColdIdxAbortedEpochs)
	t.unscrubbedDropLSN.Store(snap.UnscrubbedDropLSN)
	if snap.UnscrubbedDropLSN > 0 {
		t.hasEverSpilled.Store(true)
	}

	// 4. Restore pointer metadata (using pure in-memory ColdQueueStore FIFO
	//    summaries when available to reconcile unconsumed cold counts & bounds).
	var fifoByPtr map[coldqueue.PointerHash]coldqueue.FIFOPointerSummary
	hasFIFOSummaries := false
	if ms, ok := t.cold.(coldqueue.ColdMaintenanceStore); ok {
		hasFIFOSummaries = true
		summaries := ms.FIFOPointerSummaries(t.vshard)
		if len(summaries) > 0 {
			fifoByPtr = make(map[coldqueue.PointerHash]coldqueue.FIFOPointerSummary, len(summaries))
			for _, sum := range summaries {
				fifoByPtr[sum.PointerHash] = sum
			}
		}
	}
	for _, pm := range snap.Pointers {
		st := t.stripeOf(pm.Pointer)
		st.mu.Lock()
		ps := t.getOrCreatePointerLocked(st, pm.Pointer)
		ps.coldWheelCount = pm.ColdWheelCount
		ps.coldWheelMinAtMS = pm.ColdWheelMinAtMS
		if ps.coldWheelCount <= 0 || ps.coldWheelMinAtMS == coldqueue.EmptyWatermarkMS {
			if ps.coldWheelCount < 0 {
				ps.coldWheelCount = 0
			}
			ps.coldWheelMinAtMS = coldqueue.EmptyWatermarkMS
		}
		if pm.StorageTier == ColdStorageTierPebble && pm.ColdCount > pm.ColdWheelCount {
			ps.setColdStorageTierLocked(t, ColdStorageTierPebble)
			ps.shallowFIFOBytes = pm.ShallowFIFOBytes
			ps.shallowTombSafeLSN = 1
			ps.coldCount = pm.ColdCount
			ps.hw.coldFloorMS = pm.ColdFloorMS
			ps.hw.coldTailMaxAtMS = pm.ColdTailMaxAtMS
		} else if hasFIFOSummaries {
			sum, hasFIFO := fifoByPtr[pm.Pointer.PointerHash()]
			ps.coldCount = sum.UnconsumedCount + ps.coldWheelCount
			if hasFIFO && sum.UnconsumedCount > 0 {
				ps.setColdStorageTierLocked(t, ColdStorageTierODirect)
				ps.shallowFIFOBytes = 0
				ps.shallowTombSafeLSN = 0
				ps.hw.coldFloorMS = sum.MinAtMS
				if sum.LaneNormalMaxAtMS != math.MinInt64 {
					ps.hw.coldTailMaxAtMS = sum.LaneNormalMaxAtMS
				} else {
					ps.hw.coldTailMaxAtMS = pm.ColdTailMaxAtMS
				}
			} else {
				ps.setColdStorageTierLocked(t, ColdStorageTierNone)
				ps.shallowFIFOBytes = 0
				ps.shallowTombSafeLSN = 0
				ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
				ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
			}
		} else {
			ps.coldCount = pm.ColdCount
			ps.hw.coldFloorMS = pm.ColdFloorMS
			ps.hw.coldTailMaxAtMS = pm.ColdTailMaxAtMS
			if ps.coldCount > ps.coldWheelCount {
				if pm.StorageTier != ColdStorageTierNone {
					ps.setColdStorageTierLocked(t, pm.StorageTier)
				} else {
					ps.setColdStorageTierLocked(t, ColdStorageTierODirect)
				}
				ps.shallowFIFOBytes = pm.ShallowFIFOBytes
				if ps.coldStorageTier == ColdStorageTierPebble {
					ps.shallowTombSafeLSN = 1
				} else {
					ps.shallowTombSafeLSN = 0
				}
			} else {
				ps.setColdStorageTierLocked(t, ColdStorageTierNone)
				ps.shallowFIFOBytes = 0
				ps.shallowTombSafeLSN = 0
			}
		}
		ps.parked = pm.Parked
		ps.wakeAtMS = pm.WakeAtMS
		ps.lastUnparkedAtMS = pm.LastUnparkedAtMS
		if !queue.IsFinalizePointer(pm.Pointer) {
			ps.sequential = pm.Sequential
		}
		if pm.Parked {
			t.l0.SetParked(pm.Pointer, pm.WakeAtMS)
		}
		if ps.coldCount > 0 {
			if t.ckptLiveColdPtrs == nil {
				t.ckptLiveColdPtrs = make(map[coldqueue.PointerHash]struct{})
			}
			t.ckptLiveColdPtrs[pm.Pointer.PointerHash()] = struct{}{}
			t.ckptColdItemCount += ps.coldCount
			st.markColdDirtyLocked(pm.Pointer.PointerHash())
			t.coldItemCount.Add(ps.coldCount)
			t.backlogSize.Add(ps.coldCount)
			t.hasEverSpilled.Store(true)
		}
		st.mu.Unlock()
	}

	// 5. Restore hot HeadWindow items.
	for i, it := range snap.HeadItems {
		h, encLen := headHandles[i].h, headHandles[i].encLen
		if h == InvalidArenaHandle {
			continue
		}
		headHandles[i].h = InvalidArenaHandle
		mutLSN := it.LastMutLSN
		if mutLSN < it.EnqueueLSN {
			mutLSN = it.EnqueueLSN
		}
		st := t.stripeOf(it.Pointer)
		st.mu.Lock()
		ps := t.getOrCreatePointerLocked(st, it.Pointer)
		if ps.hw.Insert(hotEntry{
			AtMS:                it.AtMS,
			ItemIDHash:          it.ItemIDHash,
			GroupID:             it.GroupID,
			EnqueueLSN:          it.EnqueueLSN,
			LastMutLSN:          mutLSN,
			Flags:               it.Flags,
			Attempt:             it.Attempt,
			ScavengeCount:       it.ScavengeCount,
			ProvisionalExpiries: it.ProvisionalExpiries,
			ArenaHandle:         h,
			EncodedLen:          encLen,
		}) {
			t.hotItemCount.Add(1)
			if it.Flags&queue.ItemFlagFinalize != 0 {
				t.hotFinCount.Add(1)
				t.syncHotFinPointerLocked(ps)
			}
			t.backlogSize.Add(1)
			t.trackerMu.Lock()
			_ = t.tracker.Upsert(it.GroupID, JobRef{
				ItemIDHash:  it.ItemIDHash,
				PointerHash: it.Pointer.PointerHash(),
				AtMS:        it.AtMS,
				EnqueueLSN:  it.EnqueueLSN,
				LastMutLSN:  mutLSN,
				StateFlags:  jobFlagInHot,
			})
			t.trackerMu.Unlock()
		} else {
			_ = t.arena.Free(h)
		}
		st.mu.Unlock()
	}

	// 6. Restore L0 wheel items.
	for i, it := range snap.L0Items {
		h, encLen := l0Handles[i].h, l0Handles[i].encLen
		l0Handles[i].h = InvalidArenaHandle
		mutLSN := it.LastMutLSN
		if mutLSN < it.EnqueueLSN {
			mutLSN = it.EnqueueLSN
		}
		st := t.stripeOf(it.Pointer)
		st.mu.Lock()
		ps := t.getOrCreatePointerLocked(st, it.Pointer)
		added, _ := t.l0.Add(it.Pointer, hotEntry{
			AtMS:                it.AtMS,
			ItemIDHash:          it.ItemIDHash,
			GroupID:             it.GroupID,
			EnqueueLSN:          it.EnqueueLSN,
			LastMutLSN:          mutLSN,
			Flags:               it.Flags,
			Attempt:             it.Attempt,
			ScavengeCount:       it.ScavengeCount,
			ProvisionalExpiries: it.ProvisionalExpiries,
			ArenaHandle:         h,
			EncodedLen:          encLen,
		}, it.FarFuture)
		if added {
			ps.l0Count++
			t.l0ItemCount.Add(1)
			if it.Flags&queue.ItemFlagFinalize != 0 {
				t.l0FinCount.Add(1)
			}
			t.backlogSize.Add(1)
			t.trackerMu.Lock()
			_ = t.tracker.Upsert(it.GroupID, JobRef{
				ItemIDHash:  it.ItemIDHash,
				PointerHash: it.Pointer.PointerHash(),
				AtMS:        it.AtMS,
				EnqueueLSN:  it.EnqueueLSN,
				LastMutLSN:  mutLSN,
				StateFlags:  jobFlagInL0,
			})
			t.trackerMu.Unlock()
		} else {
			_ = t.arena.Free(h)
		}
		st.mu.Unlock()
	}

	// 7. Restore active InProg leases.
	for i, ip := range snap.InProgItems {
		h, encLen := inProgHandles[i].h, inProgHandles[i].encLen
		inProgHandles[i].h = InvalidArenaHandle
		mutLSN := ip.LastMutLSN
		if mutLSN < ip.EnqueueLSN {
			mutLSN = ip.EnqueueLSN
		}
		st := t.stripeOf(ip.Pointer)
		st.mu.Lock()
		ps := t.getOrCreatePointerLocked(st, ip.Pointer)
		ps.inProgCount++
		t.inProgCount.Add(1)
		if ip.Flags&queue.ItemFlagFinalize != 0 {
			t.inProgFinCount.Add(1)
		}
		restoredIP := &InProgEntry{
			Pointer:             ip.Pointer,
			ItemIDHash:          ip.ItemIDHash,
			GroupID:             ip.GroupID,
			AtMS:                ip.AtMS,
			EnqueueLSN:          ip.EnqueueLSN,
			LastMutLSN:          mutLSN,
			Flags:               ip.Flags,
			Attempt:             ip.Attempt,
			ScavengeCount:       ip.ScavengeCount,
			ProvisionalExpiries: ip.ProvisionalExpiries,
			ArenaHandle:         h,
			EncodedLen:          encLen,
			LeaseToken:          ip.LeaseToken,
			LeaseVersion:        ip.LeaseVersion,
			ClaimedAtMS:         ip.ClaimedAtMS,
			LeaseExpiresAtMS:    ip.LeaseExpiresAtMS,
			OwnerID:             ip.OwnerID,
		}
		restoredIP.ClientIDLen = setFixedClientID(&restoredIP.ClientID, ip.ClientID)
		t.inProg.Put(restoredIP)
		if restoredIP.ClientIDLen > 0 {
			t.telemetry.AdjustClientActiveKey(restoredIP.clientKey(), 1)
		}
		t.trackerMu.Lock()
		_ = t.tracker.Upsert(ip.GroupID, JobRef{
			ItemIDHash:  ip.ItemIDHash,
			PointerHash: ip.Pointer.PointerHash(),
			AtMS:        ip.AtMS,
			EnqueueLSN:  ip.EnqueueLSN,
			LastMutLSN:  mutLSN,
			StateFlags:  jobFlagInProg,
		})
		t.trackerMu.Unlock()
		st.mu.Unlock()
	}

	// 7b. Restore evicted cold pointer totals AFTER all hot/L0/InProg pointers
	//     have been created in st.ptrs so restored DRAM pointers keep coldMetaLoaded=true.
	if snap.EvictedColdPtrCount > 0 || snap.EvictedColdItemCount > 0 || snap.EvictedColdWheelCount > 0 ||
		snap.EvictedReadyPtrCount > 0 || snap.EvictedShallowPtrCount > 0 || snap.EvictedShallowItemCount > 0 ||
		snap.EvictedShallowTombSafeLSN > 0 {
		t.coldEvictedPtrCount.Store(snap.EvictedColdPtrCount)
		t.evictedSeqMayExist.Store(snap.EvictedColdPtrCount > 0)
		t.evictedColdItemCount.Store(snap.EvictedColdItemCount)
		t.evictedColdWheelCount.Store(snap.EvictedColdWheelCount)
		t.evictedReadyPtrCount.Store(snap.EvictedReadyPtrCount)
		t.evictedShallowPtrCount.Store(snap.EvictedShallowPtrCount)
		t.evictedShallowItemCount.Store(snap.EvictedShallowItemCount)
		evSafe := snap.EvictedShallowTombSafeLSN
		if snap.EvictedShallowPtrCount > 0 && evSafe == 0 {
			evSafe = 1
		}
		t.setEvictedShallowTombSafeLSNLocked(evSafe)
		if snap.EvictedShallowPtrCount > 0 || snap.EvictedShallowItemCount > 0 {
			t.hasEverUsedShallowCold.Store(true)
		}
		if snap.EvictedColdItemCount > 0 {
			t.coldItemCount.Add(snap.EvictedColdItemCount)
			t.backlogSize.Add(snap.EvictedColdItemCount)
			t.ckptColdItemCount += snap.EvictedColdItemCount
		}
		if snap.EvictedColdPtrCount > 0 || snap.EvictedColdItemCount > 0 {
			t.hasEverSpilled.Store(true)
		}
	}

	// 8. Only after all items, tombstones, and leases are cleanly restored,
	//    restore seenRing, runTracker (+ pendingFinalizes), scopeControl, LSN watermarks, and lease counter.
	if err := t.runs.Restore(snap.TrackedRuns); err != nil {
		return err
	}
	t.runs.restoreEvictedState(runTrackerEvictedState{
		RunCount:            snap.EvictedRunCount,
		RunItemCount:        snap.EvictedRunItemCount,
		RunFOECount:         snap.EvictedRunFOECount,
		RunUnfinalizedCount: snap.EvictedRunUnfinalizedCount,
		SingletonLockCount:  snap.EvictedSingletonLockCount,
		Digest:              snap.EvictedRunDigest,
	})
	t.evictedRunCount.Store(snap.EvictedRunCount)
	t.evictedPendingFinCount.Store(snap.EvictedPendingFinCount)
	t.ckptEvictedRunCount = snap.EvictedRunCount
	t.ckptEvictedPendingFinCount = snap.EvictedPendingFinCount
	// Sync Bloom filters purely from restored cold counts (zero disk I/O):
	// non-empty cold families enter conservative bypass until MaintainCold seeds them.
	t.syncColdBloomsAfterRestoreLocked()
	for _, pe := range overflowedHeadFin {
		if t.pendingFinalizes.PushBack(pe) {
			t.runs.SetPendingFinalize(pe.GroupID, true)
		}
	}
	for _, pe := range snap.PendingFinalizes {
		if t.pendingFinalizes.PushBack(pe) {
			t.runs.SetPendingFinalize(pe.GroupID, true)
		}
	}
	t.seenRing.Restore(snap.SeenEntries, snap.SeenMaxSec)
	t.scopeCtrl.Restore(snap.ScopePriorities, snap.PausedScopes)
	t.checkpointLSN.Store(ckpt.CheckpointLSN)
	t.appliedLSN.Store(ckpt.CheckpointLSN)
	t.committed.Store(ckpt.CheckpointLSN)
	t.lastLSN.Store(ckpt.CheckpointLSN)
	t.persistedCommitLSN.Store(max(ckpt.PersistedCommitLSN, ckpt.CheckpointLSN))
	t.nextLeaseToken.Store(max(t.leaseTokenPrefix, snap.NextLeaseToken))
	t.lastAppliedNowMS.Store(snap.LastAppliedNowMS)

	// 9. Recompute readiness & sketches for all restored pointers.
	var events []queue.ReadyEvent
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for _, ps := range st.ptrs {
			if d := ps.backlog(); d > 0 {
				t.telemetry.UpdateBucketDepth(ps.ptr.Scope.L4, 0, d)
			}
			t.updatePointerReadinessLocked(ps, &events)
		}
		st.mu.Unlock()
	}
	t.readyGen.Add(1)
	t.emitEvents(events)
	t.notifyScopePriorityChanged(0, [16]byte{}, queue.PointerKey{})
	return nil
}
