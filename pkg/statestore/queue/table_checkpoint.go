package queue

import (
	"context"
	"errors"
	"math"
	"runtime"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
)

// SpillAndCheckpoint flushes cold-eligible items (LSN <= persistedCommitLSN),
// calls ColdQueueStore.FlushUpTo, and writes a consistent 0x13 checkpoint
// whenever appliedLSN <= persistedCommitLSN.
func (t *Table) SpillAndCheckpoint(ctx context.Context, persistedCommitLSN uint64) (coldqueue.CheckpointData, bool, error) {
	if t.closed.Load() {
		return coldqueue.CheckpointData{}, false, ErrClosed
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
		return coldqueue.CheckpointData{}, false, ErrClosed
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
		var activePtrs []PointerKey
		for i := range t.stripes {
			st := &t.stripes[i]
			st.mu.Lock()
			for ptr, ps := range st.ptrs {
				if ps.hw.Len() > kHot {
					activePtrs = append(activePtrs, ptr)
				}
			}
			st.mu.Unlock()
		}
		for _, ptr := range activePtrs {
			if p := effectivePersisted(); p > 0 {
				t.spillPointerUpTo(ptr, kHot, p)
			}
		}
		if p := effectivePersisted(); p > 0 {
			if err := t.spillFutureUpTo(p); err != nil {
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
	for attempt := 0; ; attempt++ {
		t.coldGateMu.Lock()
		if p := effectivePersisted(); p > 0 {
			t.drainPendingColdOpsUpToUnderGateLocked(p)
		}
		t.cmu.Lock()
		applied = t.appliedLSN.Load()
		curPersisted = effectivePersisted()
		if applied <= curPersisted {
			break
		}
		t.cmu.Unlock()
		t.coldGateMu.Unlock()
		if attempt >= maxPersistWaitYields {
			return coldqueue.CheckpointData{}, false, nil
		}
		runtime.Gosched()
	}
	defer t.coldGateMu.Unlock()
	restoreGen := t.restoreGen.Load()

	seenEntries, seenMaxSec := t.seenRing.Snapshot()
	snap := ckptSnapshot{
		NextLeaseToken: t.nextLeaseToken.Load(),
		SeenMaxSec:     seenMaxSec,
		SeenEntries:    seenEntries,
	}
	snap.ScopePriorities, snap.PausedScopes = t.scopeCtrl.Snapshot()

	// Snapshot L0 (including inTransit L0 promotions) BEFORE scanning stripes
	// so any item promoted L0 -> HeadWindow during the scan is deduplicated
	// rather than lost.
	l0Snap := t.l0.SnapshotEntries()

	t.trackerMu.Lock()
	snap.TombEpochSeq = t.tombstones.epochSeq
	snap.GroupTombs = t.tombstones.groups.Snapshot()
	snap.ItemTombs = t.tombstones.items.Snapshot()
	snap.PointerTombs = t.tombstones.pointers.Snapshot()
	snap.BulkRules = append(snap.BulkRules, t.tombstones.rules...)
	rawColdRefs := t.tracker.collectColdRefsLocked()
	var inTransitSnap []inTransitColdItem
	if len(t.inTransitCold) > 0 {
		inTransitSnap = make([]inTransitColdItem, 0, len(t.inTransitCold))
		for _, it := range t.inTransitCold {
			inTransitSnap = append(inTransitSnap, it)
		}
	}
	t.trackerMu.Unlock()

	seenHot := make(map[ItemKey]struct{})
	ptrIdx := make(map[PointerKey]int)
	type deadColdPtr struct {
		stripeIdx int
		ptrHash   coldqueue.PointerHash
	}
	var deadColdPtrs []deadColdPtr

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
			if ps.backlog() == 0 && ps.inProgCount == 0 && !ps.parked && ps.lastUnparkedAtMS == 0 && !ps.sequential {
				continue
			}
			ptrIdx[ptr] = len(snap.Pointers)
			snap.Pointers = append(snap.Pointers, ckptPointerMeta{
				Pointer:          ptr,
				ColdCount:        ps.coldCount,
				ColdFloorMS:      ps.hw.coldFloorMS,
				ColdTailMaxAtMS:  ps.hw.coldTailMaxAtMS,
				Parked:           ps.parked,
				WakeAtMS:         ps.wakeAtMS,
				LastUnparkedAtMS: ps.lastUnparkedAtMS,
				Sequential:       ps.sequential,
			})
			ps.hw.ForEach(func(e hotEntry) bool {
				idB, ckB, plB, err := t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
				if err != nil {
					return true
				}
				seenHot[e.ItemIDHash] = struct{}{}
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
		}
		for ptrHash := range st.coldDirtyPtrs {
			if _, hasLive := liveColdPtrs[ptrHash]; !hasLive {
				deadColdPtrs = append(deadColdPtrs, deadColdPtr{stripeIdx: i, ptrHash: ptrHash})
			}
		}
		st.mu.Unlock()
	}

	// Include any popped in-transit cold items that haven't landed in HeadWindow
	// yet: ColdQueueStore's PopOffsets already advanced past them, so storing
	// them in HeadItems (and adjusting ColdCount / ColdRefs) guarantees zero
	// crash loss across queue.pop.after_detach!
	inTransitIncluded := make(map[ItemKey]struct{}, len(inTransitSnap))
	for _, it := range inTransitSnap {
		ci := &it.Item
		if _, alreadyHot := seenHot[ci.ItemIDHash]; alreadyHot {
			continue
		}
		inTransitIncluded[ci.ItemIDHash] = struct{}{}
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
		if idx, ok := ptrIdx[it.Pointer]; ok && snap.Pointers[idx].ColdCount > 0 {
			snap.Pointers[idx].ColdCount--
		}
	}

	// Exclude items already materialized in HeadItems from ColdRefs.
	for _, cr := range rawColdRefs {
		if _, inHot := seenHot[cr.Ref.ItemIDHash]; inHot {
			continue
		}
		if _, inT := inTransitIncluded[cr.Ref.ItemIDHash]; inT {
			continue
		}
		snap.ColdRefs = append(snap.ColdRefs, cr)
	}

	for _, ent := range l0Snap {
		if _, alreadyHot := seenHot[ent.Entry.ItemIDHash]; alreadyHot {
			continue
		}
		idB, ckB, plB, err := t.arena.ReadPackedItemCopy(ent.Entry.ArenaHandle, ent.Entry.EncodedLen)
		if err != nil {
			continue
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

	for _, ip := range t.inProg.Snapshot() {
		idB, ckB, plB, err := t.arena.ReadPackedItemCopy(ip.ArenaHandle, ip.EncodedLen)
		if err != nil {
			continue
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
			Provisional:         ip.Provisional,
			ItemID:              idB,
			ConstraintKeys:      ckB,
			Payload:             plB,
		})
	}

	// All mutable DRAM state has been deep-copied into snap: release QueueCommit
	// now so foreground commits proceed immediately during cold flush, encoding,
	// and checkpoint disk sync.
	t.cmu.Unlock()

	sim.BuggifyYield("queue.checkpoint.after_capture")

	// 3. While coldGateMu is still locked (preventing any concurrent spill,
	//    refill, promotion, or deferred cold block drop from mutating
	//    ColdQueueStore between snapshot capture and WriteCheckpoint) and OFF
	//    cmu, drop any dead cold FIFO copies for pointers whose coldCount is 0
	//    at the snapshot cut (reclaiming dead staging slabs and unsealed 0x11
	//    slots before FlushUpTo), then durably flush all cold blocks up to
	//    applied (<= curPersisted) BEFORE committing 0x13.
	if t.cold != nil && len(deadColdPtrs) > 0 {
		for _, dp := range deadColdPtrs {
			if _, err := t.cold.DropPointerFIFO(t.vshard, dp.ptrHash, math.MaxUint64); err == nil {
				st := &t.stripes[dp.stripeIdx]
				st.mu.Lock()
				delete(st.coldDirtyPtrs, dp.ptrHash)
				st.mu.Unlock()
			}
		}
	}
	if t.cold != nil && applied > 0 {
		needFlushLocs := false
		for i := range snap.ColdRefs {
			if snap.ColdRefs[i].Ref.StateFlags&jobFlagHasColdLoc == 0 {
				needFlushLocs = true
				break
			}
		}
		if needFlushLocs {
			t.trackerMu.Lock()
			t.ckptFlushLocs = make(map[coldFlushLocKey]coldqueue.ColdLocHint)
			t.trackerMu.Unlock()
		}
		flushErr := t.cold.FlushUpTo(ctx, t.vshard, applied)
		var flushedLocs map[coldFlushLocKey]coldqueue.ColdLocHint
		if needFlushLocs {
			t.trackerMu.Lock()
			flushedLocs = t.ckptFlushLocs
			t.ckptFlushLocs = nil
			t.trackerMu.Unlock()
		}
		if flushErr != nil {
			return coldqueue.CheckpointData{}, false, flushErr
		}
		if len(flushedLocs) > 0 {
			for i := range snap.ColdRefs {
				r := &snap.ColdRefs[i].Ref
				if r.StateFlags&jobFlagHasColdLoc != 0 {
					continue
				}
				k := coldFlushLocKey{
					itemIDHash: r.ItemIDHash,
					enqueueLSN: r.EnqueueLSN,
					mutLSN:     r.mutLSN(),
					isFIFO:     r.StateFlags&jobFlagInColdFIFO != 0,
				}
				if hint, ok := flushedLocs[k]; ok && hint.Valid {
					r.StateFlags |= jobFlagHasColdLoc
					r.ColdBlockID = hint.BlockID
					r.ColdBlockEpoch = hint.BlockEpoch
					r.ColdSlot = hint.SlotOrPage
					r.ColdBlkType = hint.BlockType
				}
			}
		}
	}

	payload := encodeCheckpointPayload(&snap)
	ckpt := coldqueue.CheckpointData{
		CheckpointLSN:      applied,
		PersistedCommitLSN: curPersisted,
		Payload:            payload,
	}
	if t.cold != nil {
		if err := t.cold.WriteCheckpoint(ctx, t.vshard, ckpt); err != nil {
			return coldqueue.CheckpointData{}, false, err
		}
	}

	t.cmu.Lock()
	if !t.closed.Load() && t.restoreGen.Load() == restoreGen && applied > t.checkpointLSN.Load() {
		t.checkpointLSN.Store(applied)
	}
	t.cmu.Unlock()

	// 4. Drain any persisted pendingColdOps queued while FlushUpTo and
	//    WriteCheckpoint ran, now that WriteCheckpoint has published seq so
	//    any freed blocks get RecycleAfterCkptSeq = seq + 1 and never corrupt
	//    the just-written checkpoint.
	t.drainPendingColdOpsUnderGateLocked()
	return ckpt, true, nil
}

// RestoreFromCheckpoint deterministically restores Table DRAM state from a
// 0x13 checkpoint cut (100% pure: no clock, no RNG, no disk I/O).
func (t *Table) RestoreFromCheckpoint(ckpt coldqueue.CheckpointData) error {
	t.reclaimMu.Lock()
	defer t.reclaimMu.Unlock()
	return t.restoreFromCheckpointUnlocked(ckpt)
}

func (t *Table) restoreFromCheckpointUnlocked(ckpt coldqueue.CheckpointData) error {
	// Acquire coldGateMu (rank 17) before cmu (rank 18) so any in-flight
	// off-cmu cold spill/refill completes before DRAM state is wiped.
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	t.cmu.Lock()
	defer t.cmu.Unlock()
	t.restoreGen.Add(1)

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

	// Pre-validate item bounds and arena capacity BEFORE clearing existing
	// state or advancing ANY LSN watermark!
	var totalArenaNeeded int64
	validateAndCount := func(itemID, ck, pl []byte) error {
		if len(itemID) > MaxItemIDBytes || len(ck) > MaxConstraintKeysBytes || len(pl) > MaxItemPayloadBytes {
			return errBadCheckpoint
		}
		totalArenaNeeded += arenaChunkBytes(packedItemSize(itemID, ck, pl))
		return nil
	}
	for i := range snap.HeadItems {
		it := &snap.HeadItems[i]
		if err := validateAndCount(it.ItemID, it.ConstraintKeys, it.Payload); err != nil {
			return err
		}
	}
	for i := range snap.L0Items {
		it := &snap.L0Items[i]
		if err := validateAndCount(it.ItemID, it.ConstraintKeys, it.Payload); err != nil {
			return err
		}
	}
	for i := range snap.InProgItems {
		ip := &snap.InProgItems[i]
		if err := validateAndCount(ip.ItemID, ip.ConstraintKeys, ip.Payload); err != nil {
			return err
		}
	}
	if t.arena.maxBytes > 0 && totalArenaNeeded > t.arena.maxBytes {
		return ErrArenaFull
	}

	// 1. Clear all existing volatile DRAM state & free off-heap ArenaHandles.
	t.qmu.Lock()
	r := t.overlayHead
	t.overlayHead = nil
	t.overlayTail = nil
	t.qmu.Unlock()
	for r != nil {
		next := r.next
		r.next = nil
		t.releaseOverlayReserved(r)
		t.releaseOverlayRec(r)
		r = next
	}
	t.lastApplyErr.Store(nil)
	t.pendingColdOps = nil
	t.hasPendingColdOps.Store(false)
	t.poppedByRefillDedup = nil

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
		clear(st.ptrs)
		clear(st.pendingEnqueues)
		clear(st.pendingClaims)
		clear(st.pendingSeqClaim)
		clear(st.coldDirtyPtrs)
		st.mu.Unlock()
	}
	for _, ent := range t.l0.Clear() {
		_ = t.arena.Free(ent.Entry.ArenaHandle)
	}
	for _, ip := range t.inProg.Clear() {
		_ = t.arena.Free(ip.ArenaHandle)
	}
	t.trackerMu.Lock()
	t.tracker.Clear()
	t.tombstones.Clear()
	clear(t.inTransitCold)
	t.trackerMu.Unlock()
	t.telemetry.Clear()
	t.seenRing.Clear()
	t.scopeCtrl.Clear()

	t.backlogSize.Store(0)
	t.hotItemCount.Store(0)
	t.l0ItemCount.Store(0)
	t.coldItemCount.Store(0)
	t.inProgCount.Store(0)
	t.readyPointerCount.Store(0)
	t.checkpointLSN.Store(0)
	t.appliedLSN.Store(0)
	t.committed.Store(0)
	t.lastLSN.Store(0)
	t.persistedCommitLSN.Store(0)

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
	for i := range snap.HeadItems {
		it := &snap.HeadItems[i]
		h, encLen, err := t.arena.AllocPackedItem(it.ItemID, it.ConstraintKeys, it.Payload)
		if err != nil {
			freeAllPreAlloc()
			if errors.Is(err, errArenaOutOfMemory) {
				return ErrArenaFull
			}
			return err
		}
		headHandles[i] = allocSlot{h: h, encLen: encLen}
	}
	for i := range snap.L0Items {
		it := &snap.L0Items[i]
		h, encLen, err := t.arena.AllocPackedItem(it.ItemID, it.ConstraintKeys, it.Payload)
		if err != nil {
			freeAllPreAlloc()
			if errors.Is(err, errArenaOutOfMemory) {
				return ErrArenaFull
			}
			return err
		}
		l0Handles[i] = allocSlot{h: h, encLen: encLen}
	}
	for i := range snap.InProgItems {
		ip := &snap.InProgItems[i]
		h, encLen, err := t.arena.AllocPackedItem(ip.ItemID, ip.ConstraintKeys, ip.Payload)
		if err != nil {
			freeAllPreAlloc()
			if errors.Is(err, errArenaOutOfMemory) {
				return ErrArenaFull
			}
			return err
		}
		inProgHandles[i] = allocSlot{h: h, encLen: encLen}
	}

	// 3. Pre-ensure tracker capacity and restore tombstones & ColdRefs.
	t.trackerMu.Lock()
	if err := t.tracker.EnsureCapacity(len(snap.ColdRefs) + len(snap.HeadItems) + len(snap.L0Items) + len(snap.InProgItems)); err != nil {
		t.trackerMu.Unlock()
		freeAllPreAlloc()
		return err
	}
	for _, gt := range snap.GroupTombs {
		if _, err := t.tombstones.groups.Put(gt.GroupID, gt.CancelLSN, gt.Epoch); err != nil {
			t.trackerMu.Unlock()
			freeAllPreAlloc()
			return err
		}
	}
	for _, it := range snap.ItemTombs {
		if _, err := t.tombstones.items.Put(it.Key, it.CancelLSN, it.Epoch); err != nil {
			t.trackerMu.Unlock()
			freeAllPreAlloc()
			return err
		}
	}
	for _, pt := range snap.PointerTombs {
		if _, err := t.tombstones.pointers.Put(pt.Key, pt.CancelLSN, pt.Epoch); err != nil {
			t.trackerMu.Unlock()
			freeAllPreAlloc()
			return err
		}
	}
	t.tombstones.rules = append(t.tombstones.rules[:0], snap.BulkRules...)
	t.tombstones.epochSeq = snap.TombEpochSeq
	t.tombstones.recomputeCount()

	// Restore tracked cold JobRefs and tally per-pointer Cold Wheel counts.
	coldWheelByPtr := make(map[coldqueue.PointerHash]int64)
	for _, cr := range snap.ColdRefs {
		if err := t.tracker.Upsert(cr.GroupID, cr.Ref); err != nil {
			t.trackerMu.Unlock()
			freeAllPreAlloc()
			return err
		}
		if isColdWheelRef(cr.Ref) {
			coldWheelByPtr[cr.Ref.PointerHash]++
		}
	}
	t.trackerMu.Unlock()

	// 4. Restore pointer metadata.
	for _, pm := range snap.Pointers {
		st := t.stripeOf(pm.Pointer)
		st.mu.Lock()
		ps := t.getOrCreatePointerLocked(st, pm.Pointer)
		ps.coldCount = pm.ColdCount
		ps.coldWheelCount = min(pm.ColdCount, coldWheelByPtr[pm.Pointer.PointerHash()])
		ps.hw.coldFloorMS = pm.ColdFloorMS
		ps.hw.coldTailMaxAtMS = pm.ColdTailMaxAtMS
		ps.parked = pm.Parked
		ps.wakeAtMS = pm.WakeAtMS
		ps.lastUnparkedAtMS = pm.LastUnparkedAtMS
		ps.sequential = pm.Sequential
		if pm.Parked {
			t.l0.SetParked(pm.Pointer, pm.WakeAtMS)
		}
		if pm.ColdCount > 0 {
			st.markColdDirtyLocked(pm.Pointer.PointerHash())
			t.coldItemCount.Add(pm.ColdCount)
			t.backlogSize.Add(pm.ColdCount)
			t.trackerMu.Lock()
			t.tracker.RegisterPointer(pm.Pointer)
			t.trackerMu.Unlock()
		}
		st.mu.Unlock()
	}

	// 5. Restore hot HeadWindow items.
	for i, it := range snap.HeadItems {
		h, encLen := headHandles[i].h, headHandles[i].encLen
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
			t.backlogSize.Add(1)
			t.trackerMu.Lock()
			t.tracker.RegisterPointer(it.Pointer)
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
			t.backlogSize.Add(1)
			t.trackerMu.Lock()
			t.tracker.RegisterPointer(it.Pointer)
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
		if ip.Provisional {
			ps.addProvisionalLocked(ip.LeaseExpiresAtMS)
		}
		t.inProgCount.Add(1)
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
			Provisional:         ip.Provisional,
		}
		restoredIP.ClientIDLen = setFixedClientID(&restoredIP.ClientID, ip.ClientID)
		t.inProg.Put(restoredIP)
		if restoredIP.ClientIDLen > 0 {
			t.telemetry.AdjustClientActiveKey(restoredIP.clientKey(), 1)
		}
		t.trackerMu.Lock()
		t.tracker.RegisterPointer(ip.Pointer)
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

	// 8. Only after all items, tombstones, and leases are cleanly restored,
	//    restore seenRing, scopeControl, LSN watermarks, and lease counter.
	t.seenRing.Restore(snap.SeenEntries, snap.SeenMaxSec)
	t.scopeCtrl.Restore(snap.ScopePriorities, snap.PausedScopes)
	t.checkpointLSN.Store(ckpt.CheckpointLSN)
	t.appliedLSN.Store(ckpt.CheckpointLSN)
	t.committed.Store(ckpt.CheckpointLSN)
	t.lastLSN.Store(ckpt.CheckpointLSN)
	t.persistedCommitLSN.Store(max(ckpt.PersistedCommitLSN, ckpt.CheckpointLSN))
	t.nextLeaseToken.Store(snap.NextLeaseToken)

	// 9. Recompute readiness & sketches for all restored pointers.
	var events []ReadyEvent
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
	t.emitEvents(events)
	return nil
}
