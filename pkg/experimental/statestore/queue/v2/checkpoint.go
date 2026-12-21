package queuev2

import (
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"slices"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	checkpointMagic   uint32 = 0x51563243 // "QV2C"
	checkpointVersion uint16 = 3
	maxPreallocCap           = 256
)

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

type ckptHotItemSpan struct {
	item   desc.HotItem
	handle ArenaHandle
	rawOff int
	rawLen int
}

type ckptDescSnap struct {
	ptr         queue.PointerKey
	qid         uint64
	flags       uint16
	coldCount   uint32
	coldMinAtMS int64
	coldHeadSeq uint64
	parked      bool
	parkWakeAt  int64
	hotItems    []ckptHotItemSpan
}

type ckptInProgSnap struct {
	entry  InProgEntry
	handle ArenaHandle
	rawOff int
	rawLen int
}

type ckptItemCancel struct {
	key        queue.ItemKey
	seq        uint64
	shadowOnly bool
}

type ckptGroupCancel struct {
	gid [16]byte
	ent scopeCancelEntry
}

type ckptPtrCancel struct {
	ptr queue.PointerKey
	ent scopeCancelEntry
}

type ckptScopePrio struct {
	k scopeKey
	v scopePriorityEntry
}

type ckptPtrPrio struct {
	ptr queue.PointerKey
	v   scopePriorityEntry
}

type ckptScopePause struct {
	k scopeKey
	v scopePauseEntry
}

type ckptGroupPtrCount struct {
	ptr   queue.PointerKey
	count uint32
}

type ckptGroupPtrEntry struct {
	gid  [16]byte
	ptrs []ckptGroupPtrCount
}

type checkpointSnapshot struct {
	partID           partition.PartitionID
	epoch            partition.OwnershipEpoch
	appliedPartSeq   partition.PartitionSeq
	appliedWALSeq    uint64
	nextQID          uint64
	lastAppliedNowMS int64

	totalColdDescs  uint64
	totalColdInProg uint64
	minInProgEnqSeq uint64

	rawBuf []byte
	descs  []ckptDescSnap
	ips    []ckptInProgSnap

	itemCancels       []ckptItemCancel
	groupCancels      []ckptGroupCancel
	bulkCancels       []bulkCancelRule
	pointerCancels    []ckptPtrCancel
	scopePriorities   []ckptScopePrio
	pointerPriorities []ckptPtrPrio
	scopePauses       []ckptScopePause
	groupPtrs         []ckptGroupPtrEntry

	seenEntries []seenRingEntry
	seenMaxSec  uint32
	runSnaps    []trackedRunSnapshot
}

// Checkpoint flushes and syncs coldstore, prunes superseded tombstones,
// persists StoreMeta (AppliedWALSeq in GroupLSN space, NextQueueID), encodes
// hot descriptors, Arena payloads, active logical InProg leases, tombstones,
// groupPtrs, and scope/pointer settings into a CRC32C-verified v3 snapshot,
// and atomically writes it to cfg.FS when configured.
//
// When nothing changed since the previous durable checkpoint and coldstore has
// no uncheckpointed WAL floor, Checkpoint skips all I/O and returns immediately.
// All coldstore flushes, binary encoding, CRC32C, and file fsyncs execute
// strictly off commitMu and coldGateMu.
//
// When cfg.FS is nil, callers managing external persistence should call
// AckCheckpointPersisted(info.CheckpointSeq, info.CheckpointWALSeq) after
// durably storing info.Data so WALReclaimFloor can advance safely.
func (p *Partition) Checkpoint(ctx context.Context) (CheckpointInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return CheckpointInfo{}, err
	}

	p.checkpointMu.Lock()
	defer p.checkpointMu.Unlock()

	// Phase 1: Reconcile ghost ColdCount left by CancelGroup/BulkCancel once
	// RunMaintenanceGC has swept all cold segments empty, then run clean-skip
	// check and fast in-memory snapshot under commitMu.
	p.commitMu.Lock()
	if p.closed {
		p.commitMu.Unlock()
		return CheckpointInfo{}, queue.ErrClosed
	}
	var reconcileNotifs []readyNotification
	if p.reconcileDirtyColdCancelQIDsLocked(ctx, &reconcileNotifs) || p.tracker.hasDirtyColdCancelQIDs() {
		p.dirtyCheckpoint = true
	}
	if (p.liveColdItems.Load() > 0 || p.dirtyCheckpoint) && p.reconcileEmptyColdStoreLocked(&reconcileNotifs) {
		p.dirtyCheckpoint = true
	}
	if p.dirtyCheckpoint && p.releaseStrandedEmptyPointersLocked(&reconcileNotifs) {
		p.dirtyCheckpoint = true
	}
	if p.reconcileCanceledRunsLocked() {
		p.dirtyCheckpoint = true
	}
	if p.cfg.FS != nil && p.hasCheckpointed &&
		p.appliedSeq == p.checkpointSeq &&
		p.minUncheckpointedWALSeq == 0 &&
		!p.dirtyCheckpoint &&
		p.cold.WALReclaimFloor() == 0 {
		info := CheckpointInfo{
			CheckpointSeq:    p.checkpointSeq,
			CheckpointWALSeq: p.checkpointWALSeq,
			NextQueueID:      p.qidSeq.HighWater(),
			OwnershipEpoch:   p.ownershipEpoch,
		}
		p.commitMu.Unlock()
		p.dispatchReadyNotifications(reconcileNotifs)
		return info, nil
	}

	appliedPartSeq := p.appliedSeq
	appliedWALSeq := p.lastAppliedWALSeq
	if appliedWALSeq == 0 {
		appliedWALSeq = uint64(appliedPartSeq)
	}
	nextQID := p.qidSeq.HighWater()
	epoch := p.ownershipEpoch

	p.ckptInFlight = true
	p.ckptInFlightMinWALSeq = 0
	p.ckptInFlightDirty = false

	p.arena.BeginSnapshotPin()
	arenaPinned := true
	defer func() {
		if arenaPinned {
			p.arena.EndSnapshotPin()
		}
	}()

	snap := p.captureCheckpointSnapshotLocked(appliedPartSeq, appliedWALSeq, nextQID, epoch)
	p.commitMu.Unlock()
	p.dispatchReadyNotifications(reconcileNotifs)

	clearInFlight := true
	defer func() {
		if clearInFlight {
			p.commitMu.Lock()
			p.ckptInFlight = false
			p.dirtyCheckpoint = true
			p.commitMu.Unlock()
		}
	}()

	// Phase 2: Copy pinned Arena payloads off commitMu, release the snapshot
	// pin immediately, flush coldstore, persist monotonic StoreMeta, flush
	// Pebble index, filter prunable tombstones, encode snapshot, and persist
	// checkpoint file strictly off commitMu and coldGateMu.
	materializeCheckpointArenaPayloads(p.arena, &snap)
	p.arena.EndSnapshotPin()
	arenaPinned = false

	if err := p.cold.FlushAndSync(ctx); err != nil {
		return CheckpointInfo{}, err
	}
	if _, err := p.cold.FlushPendingSST(ctx); err != nil {
		return CheckpointInfo{}, err
	}
	curMeta := p.cold.StoreMeta()
	if err := p.cold.SetStoreMeta(ctx, coldstore.StoreMeta{
		AppliedWALSeq: max(curMeta.AppliedWALSeq, appliedWALSeq),
		NextQueueID:   max(curMeta.NextQueueID, nextQID),
	}); err != nil {
		return CheckpointInfo{}, err
	}
	if err := p.cold.FlushIndex(ctx); err != nil {
		return CheckpointInfo{}, err
	}

	// Only treat noLiveCold as true when no live cold items/segments exist AND
	// Pebble has no unflushed cold deletes (WALReclaimFloor == 0) so concurrent
	// Apply deletes cannot cause premature cancel tombstone pruning ahead of
	// Pebble durability.
	_, anyLiveManifest := p.minLiveColdSegmentWALSeq()
	noLiveCold := snap.totalColdDescs == 0 && snap.totalColdInProg == 0 && !anyLiveManifest && p.cold.WALReclaimFloor() == 0
	filterSnapshotCancels(&snap, uint64(appliedPartSeq), snap.minInProgEnqSeq, noLiveCold)

	data, err := encodeCheckpointSnapshot(&snap)
	if err != nil {
		return CheckpointInfo{}, err
	}

	if p.cfg.FS != nil {
		if err := writeCheckpointFileAtomic(p.cfg.FS, p.cfg.CheckpointPath, data); err != nil {
			return CheckpointInfo{}, err
		}
	}

	// Phase 3: Under commitMu, reconcile any ghost ColdCount now that Phase 2
	// flushed Pebble (WALReclaimFloor == 0), then atomically prune superseded
	// tombstones (and delete their Pebble keys before unlocking so concurrent
	// re-cancels/acks at newer seqs can never be clobbered). Watermarks only
	// advance after all Pebble flushes succeed.
	needPostMetaFlush := false
	snapshotChangedInPhase3 := false
	var phase3ReconcileNotifs []readyNotification
	p.commitMu.Lock()
	if p.closed {
		clearInFlight = false
		p.ckptInFlight = false
		p.commitMu.Unlock()
		return CheckpointInfo{}, queue.ErrClosed
	}
	if p.cfg.FS != nil {
		reconciledDirty := p.reconcileDirtyColdCancelQIDsLocked(ctx, &phase3ReconcileNotifs)
		reconciledEmptyCold := p.reconcileEmptyColdStoreLocked(&phase3ReconcileNotifs)
		reconciledStranded := p.releaseStrandedEmptyPointersLocked(&phase3ReconcileNotifs)
		reconciledRuns := p.reconcileCanceledRunsLocked()
		liveNoLiveCold := p.hasNoLiveColdLocked()
		liveMinInProg := p.inProg.MinEnqueueSeq()
		prunedAckKeys := p.tracker.collectPrunableColdAcksUpTo(uint64(appliedPartSeq))
		prunedCancelKeys, prunedShadow := p.tracker.collectPrunableItemCancelsUpTo(uint64(appliedPartSeq), liveNoLiveCold)
		prunedRewriteKeys := p.tracker.collectPrunableColdRewritesUpTo(uint64(appliedPartSeq))
		if p.index != nil && (len(prunedAckKeys) > 0 || len(prunedCancelKeys) > 0 || len(prunedRewriteKeys) > 0) {
			if err := p.cold.ApplyMetaBatch(ctx, appliedWALSeq, func(w coldstore.IndexWriter) error {
				var kBuf [itemDeleteKeyLen]byte
				for _, k := range prunedAckKeys {
					if err := w.Delete(encodeColdAckKey(&kBuf, k)); err != nil {
						return err
					}
				}
				for _, k := range prunedCancelKeys {
					if err := w.Delete(encodeItemDeleteKey(&kBuf, k)); err != nil {
						return err
					}
				}
				for _, k := range prunedRewriteKeys {
					if err := w.Delete(encodeColdRewriteKey(&kBuf, k)); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				p.commitMu.Unlock()
				p.dispatchReadyNotifications(phase3ReconcileNotifs)
				return CheckpointInfo{}, err
			}
			needPostMetaFlush = true
		}
		p.tracker.deletePrunedColdAcks(prunedAckKeys, uint64(appliedPartSeq))
		p.tracker.deletePrunedItemCancels(prunedCancelKeys, uint64(appliedPartSeq), liveNoLiveCold)
		p.tracker.deletePrunedColdRewrites(prunedRewriteKeys, uint64(appliedPartSeq))
		prunedScope := p.tracker.pruneScopeCancelsUpTo(uint64(appliedPartSeq), liveMinInProg, liveNoLiveCold)
		// Only mark the checkpoint dirty if Phase 3 reconciled descriptors,
		// left remaining dirty cold-cancel QIDs, or pruned shadow/scope cancels
		// still encoded into the Phase 2 snapshot.
		snapshotChangedInPhase3 = reconciledDirty || reconciledEmptyCold || reconciledStranded || reconciledRuns || p.tracker.hasDirtyColdCancelQIDs() ||
			(liveNoLiveCold && !noLiveCold && (prunedScope || prunedShadow))

		if !needPostMetaFlush {
			if appliedPartSeq > p.checkpointSeq {
				p.checkpointSeq = appliedPartSeq
			}
			if appliedWALSeq > p.checkpointWALSeq {
				p.checkpointWALSeq = appliedWALSeq
			}
			p.hasCheckpointed = true
			p.minUncheckpointedWALSeq = p.ckptInFlightMinWALSeq
			p.dirtyCheckpoint = p.ckptInFlightDirty || snapshotChangedInPhase3
			clear(p.reconciledColdQIDs)
			clear(p.unreconciledColdQIDs)
			p.pendingRewriteDeletes = nil
			p.pruneRecoveredColdPostCkptLocked(uint64(appliedPartSeq))
			clearInFlight = false
			p.ckptInFlight = false
		}
	} else {
		if p.reconcileDirtyColdCancelQIDsLocked(ctx, &phase3ReconcileNotifs) ||
			p.reconcileEmptyColdStoreLocked(&phase3ReconcileNotifs) ||
			p.releaseStrandedEmptyPointersLocked(&phase3ReconcileNotifs) ||
			p.reconcileCanceledRunsLocked() ||
			p.tracker.hasDirtyColdCancelQIDs() {
			p.dirtyCheckpoint = true
		}
		clearInFlight = false
		p.ckptInFlight = false
	}
	p.commitMu.Unlock()
	p.dispatchReadyNotifications(phase3ReconcileNotifs)

	// Phase 4: When Phase 3 deleted Pebble tombstone keys, flush Pebble off
	// commitMu before advancing checkpoint watermarks and clearing dirty flags.
	if needPostMetaFlush {
		if err := p.cold.FlushIndex(ctx); err != nil {
			return CheckpointInfo{}, err
		}
		p.commitMu.Lock()
		clearInFlight = false
		p.ckptInFlight = false
		if p.closed {
			p.commitMu.Unlock()
			return CheckpointInfo{}, queue.ErrClosed
		}
		if appliedPartSeq > p.checkpointSeq {
			p.checkpointSeq = appliedPartSeq
		}
		if appliedWALSeq > p.checkpointWALSeq {
			p.checkpointWALSeq = appliedWALSeq
		}
		p.hasCheckpointed = true
		p.minUncheckpointedWALSeq = p.ckptInFlightMinWALSeq
		p.dirtyCheckpoint = p.ckptInFlightDirty || snapshotChangedInPhase3
		clear(p.reconciledColdQIDs)
		clear(p.unreconciledColdQIDs)
		p.pendingRewriteDeletes = nil
		p.pruneRecoveredColdPostCkptLocked(uint64(appliedPartSeq))
		p.commitMu.Unlock()
	}

	return CheckpointInfo{
		CheckpointSeq:    appliedPartSeq,
		CheckpointWALSeq: appliedWALSeq,
		NextQueueID:      nextQID,
		OwnershipEpoch:   epoch,
		Data:             data,
	}, nil
}

const maxDirtyColdReconcilePerTick = 256

// reconcileDirtyColdCancelQIDsLocked reconciles exact unclaimed live ColdCount
// and ColdMinAtMS on up to 256 cold pointers touched by CancelGroup, BulkCancel,
// or shadow CancelItem, regardless of whether unrelated live cold jobs remain
// in the same partition. Caller holds p.commitMu; stripe locks are always
// released before calling p.cold to preserve strict lockrank ordering.
func (p *Partition) reconcileDirtyColdCancelQIDsLocked(ctx context.Context, notifications *[]readyNotification) bool {
	if p.cold.WALReclaimFloor() != 0 {
		return false
	}
	batch := p.tracker.peekDirtyColdCancelBatch(maxDirtyColdReconcilePerTick)
	if len(batch) == 0 {
		return false
	}

	reconciledAny := false
	var unclaimedBuf []coldstore.ColdItem
	var metaFilteredBuf []coldstore.ColdItem

	for _, packed := range batch {
		stripeIdx, qid := unpackQID(packed)
		st := &p.stripes[stripeIdx]

		st.mu.Lock()
		h, d, ok := st.store.LookupByID(qid)
		if !ok {
			st.mu.Unlock()
			p.tracker.clearDirtyColdCancelQID(packed)
			continue
		}
		ptr, hasPtr := st.store.PointerKeyFor(d)
		curCold := d.ColdCount()
		curMinAt, curHeadSeq, hasCurCold := st.store.ColdMeta(h)
		if curCold == 0 && d.CanRelease() && !d.HasFlag(desc.FlagParked) {
			if p.maybeReleaseEmptyPointerLocked(st, h, d) {
				if hasPtr {
					p.recordPointerReadyNotificationLocked(st, h, d, ptr, notifications)
				}
				reconciledAny = true
			}
			st.mu.Unlock()
			p.tracker.clearDirtyColdCancelQID(packed)
			continue
		}
		st.mu.Unlock()

		if !hasPtr || curCold == 0 || queue.IsFinalizePointer(ptr) {
			p.tracker.clearDirtyColdCancelQID(packed)
			continue
		}

		inProgOnPtr := p.inProg.CountByPointer(ptr)
		scanLimit := int(curCold) + inProgOnPtr + 64
		maxScanLimit := max(scanLimit*4, 1<<20)
		var coldItems []coldstore.ColdItem
		saturated := false
		for {
			var err error
			coldItems, err = p.cold.ScanDueOrder(ctx, qid, math.MaxInt64, scanLimit)
			if err != nil {
				saturated = true
				break
			}
			if len(coldItems) < scanLimit {
				break
			}
			if scanLimit >= maxScanLimit {
				saturated = true
				break
			}
			nextLimit := scanLimit * 2
			if nextLimit > maxScanLimit {
				nextLimit = maxScanLimit
			}
			scanLimit = nextLimit
		}
		if saturated {
			continue
		}

		// Exclude confirmed inProg leases on this pointer (provisional cold
		// reservations remain part of ColdCount until ConfirmLease/Cancel).
		unclaimedBuf = unclaimedBuf[:0]
		for _, ci := range coldItems {
			if ip, inIP := p.inProg.Get(ci.ItemKey); inIP && ip.IsCold && ip.QueueID == qid && ip.EnqueueSeq == ci.EnqueueSeq {
				continue
			}
			unclaimedBuf = append(unclaimedBuf, ci)
		}

		metaFilteredBuf = metaFilteredBuf[:0]
		filtered, needPayloadCheck := p.tracker.filterColdCandidatesMeta(ptr, unclaimedBuf, metaFilteredBuf)

		var exactLiveCount uint32
		exactMinAtMS := desc.EmptyWatermarkMS
		var exactMinSeq uint64
		skipApply := false

		if !needPayloadCheck || len(filtered) == 0 {
			for _, ci := range filtered {
				if exactLiveCount == 0 {
					exactMinAtMS = ci.AtMS
					exactMinSeq = ci.EnqueueSeq
				}
				exactLiveCount++
			}
		} else if p.Role() == RoleFollower {
			// Followers never read coldlog payloads. Resolve windowed BulkCancel
			// candidates in RAM using ptrGroups[packed], which tracks the exact
			// 16-byte GroupIDs still live on this pointer (with bulk-canceled
			// groups already removed by removeGroupsMatchingBulkCancel).
			liveGroups := p.liveGroupIDsForPointer(packed)
			for _, ci := range filtered {
				isFin := ci.Flags&queue.ItemFlagFinalize != 0
				if !isFin && ci.GroupIDHash != 0 && p.tracker.hasWindowedBulkCancelForScopeAt(ptr.Scope.L4, ci.EnqueueSeq) {
					alive := false
					for _, gid := range liveGroups {
						if groupIDHash64(gid) == ci.GroupIDHash &&
							!p.tracker.isCanceled(ci.ItemKey, gid, ptr.Scope.L4, ci.EnqueueSeq) {
							alive = true
							break
						}
					}
					if !alive {
						continue
					}
				}
				if exactLiveCount == 0 {
					exactMinAtMS = ci.AtMS
					exactMinSeq = ci.EnqueueSeq
				}
				exactLiveCount++
			}
		} else {
			var needRefs []coldlog.PayloadRef
			var needPos []int
			for idx, ci := range filtered {
				isFin := ci.Flags&queue.ItemFlagFinalize != 0
				if !isFin && (ci.GroupIDHash == 0 || p.tracker.hasWindowedBulkCancelForScopeAt(ptr.Scope.L4, ci.EnqueueSeq)) {
					needRefs = append(needRefs, ci.Ref)
					needPos = append(needPos, idx)
				}
			}
			canceledIdx := make(map[int]struct{}, len(needPos))
			if len(needRefs) > 0 {
				if err := func() error {
					lease, rerr := p.readColdPayloadBatch(ctx, tenantIDFromL1(ptr.Scope.L1), needRefs)
					if rerr != nil {
						return rerr
					}
					defer lease.Release()
					for i, pos := range needPos {
						body, derr := decodeItemBody(lease.Payload(i))
						if derr != nil {
							return derr
						}
						ci := filtered[pos]
						if !isFinalizeItem(body.Flags, ptr, body.GroupID, ci.ItemKey) &&
							p.tracker.isCanceled(ci.ItemKey, body.GroupID, ptr.Scope.L4, ci.EnqueueSeq) {
							canceledIdx[pos] = struct{}{}
						}
					}
					return nil
				}(); err != nil {
					skipApply = true
				}
			}
			if !skipApply {
				for idx, ci := range filtered {
					if _, canceled := canceledIdx[idx]; canceled {
						continue
					}
					if exactLiveCount == 0 {
						exactMinAtMS = ci.AtMS
						exactMinSeq = ci.EnqueueSeq
					}
					exactLiveCount++
				}
			}
		}

		if skipApply {
			continue
		}

		st.mu.Lock()
		if h2, d2, ok2 := st.store.LookupByID(qid); ok2 {
			newMinAt := desc.EmptyWatermarkMS
			var newHeadSeq uint64
			if exactLiveCount > 0 {
				newMinAt = exactMinAtMS
				newHeadSeq = exactMinSeq
			}
			if exactLiveCount != curCold || (exactLiveCount > 0 && (!hasCurCold || newMinAt != curMinAt || newHeadSeq != curHeadSeq)) {
				_ = p.setColdStateLocked(st, h2, d2, exactLiveCount, newMinAt, newHeadSeq)
				p.recordPointerReadyNotificationLocked(st, h2, d2, ptr, notifications)
				p.maybeReleaseEmptyPointerLocked(st, h2, d2)
				reconciledAny = true
			}
		}
		st.mu.Unlock()
		p.tracker.clearDirtyColdCancelQID(packed)
	}

	return reconciledAny
}

func (p *Partition) liveGroupIDsForPointer(packed uint64) [][16]byte {
	if packed == 0 {
		return nil
	}
	p.tracker.mu.Lock()
	e, ok := p.tracker.ptrGroups[packed]
	if !ok || !e.hasFirst {
		p.tracker.mu.Unlock()
		return nil
	}
	out := make([][16]byte, 0, 1+len(e.overflow))
	out = append(out, e.firstGroup)
	for gid := range e.overflow {
		out = append(out, gid)
	}
	p.tracker.mu.Unlock()
	return out
}

// reconcileEmptyColdStoreLocked zeroes stale ColdCount on descriptors and
// releases now-empty pointers when coldstore has zero live items across all
// segments, pending delta, and spill buffers (for example after CancelGroup or
// BulkCancel masked cold items and RunMaintenanceGC swept the dead segments).
// Caller holds p.commitMu.
func (p *Partition) reconcileEmptyColdStoreLocked(notifications *[]readyNotification) bool {
	if p.cold.WALReclaimFloor() != 0 {
		return false
	}
	if _, anyLiveManifest := p.minLiveColdSegmentWALSeq(); anyLiveManifest {
		return false
	}
	cs := p.cold.Stats()
	if cs.PendingDeltaEntries != 0 || cs.SpillPoolInUseBytes != 0 {
		return false
	}
	if _, coldProv := p.prov.TotalHotColdCounts(); coldProv != 0 {
		return false
	}
	for _, ip := range p.inProg.SnapshotAll() {
		if ip.IsCold {
			return false
		}
	}

	reconciledAny := false
	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		var toRelease []uint64
		for qid := range st.liveQIDs {
			if _, d, ok := st.store.LookupByID(qid); ok && (d.ColdCount() > 0 || (d.CanRelease() && !d.HasFlag(desc.FlagParked))) {
				toRelease = append(toRelease, qid)
			}
		}
		for _, qid := range toRelease {
			if h, d, ok := st.store.LookupByID(qid); ok {
				changed := false
				if d.ColdCount() > 0 {
					ptr, hasPtr := st.store.PointerKeyFor(d)
					_ = p.setColdStateLocked(st, h, d, 0, desc.EmptyWatermarkMS, 0)
					if hasPtr {
						p.recordPointerReadyNotificationLocked(st, h, d, ptr, notifications)
					}
					changed = true
				}
				if p.maybeReleaseEmptyPointerLocked(st, h, d) {
					changed = true
				}
				if changed {
					reconciledAny = true
				}
			}
		}
		st.mu.Unlock()
	}
	return reconciledAny
}

// releaseStrandedEmptyPointersLocked releases any unparked descriptors left
// empty (for example after reconcileColdCounts zeroed ColdCount during crash
// recovery ahead of checkpoint.bin). Caller holds p.commitMu.
func (p *Partition) releaseStrandedEmptyPointersLocked(notifications *[]readyNotification) bool {
	releasedAny := false
	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		var toRelease []uint64
		for qid := range st.liveQIDs {
			if _, d, ok := st.store.LookupByID(qid); ok && d.CanRelease() && !d.HasFlag(desc.FlagParked) {
				toRelease = append(toRelease, qid)
			}
		}
		for _, qid := range toRelease {
			if h, d, ok := st.store.LookupByID(qid); ok && d.CanRelease() && !d.HasFlag(desc.FlagParked) {
				ptr, hasPtr := st.store.PointerKeyFor(d)
				if p.maybeReleaseEmptyPointerLocked(st, h, d) {
					if hasPtr {
						*notifications = append(*notifications, readyNotification{kind: notifyEmpty, ptr: ptr})
					}
					releasedAny = true
				}
			}
		}
		st.mu.Unlock()
	}
	return releasedAny
}

func (p *Partition) pruneRecoveredColdPostCkptLocked(maxSeq uint64) {
	for k := range p.recoveredColdPostCkpt {
		if k.enqueueSeq <= maxSeq {
			delete(p.recoveredColdPostCkpt, k)
		}
	}
	p.tracker.pruneRecoveryMetaUpTo(maxSeq)
}

// reconcileCanceledRunsLocked removes stale non-finalizing tracked runs once
// the partition is drained without mutating logical queue state off-WAL.
// Caller holds commitMu.
func (p *Partition) reconcileCanceledRunsLocked() bool {
	if p.runs.TrackedRunCount() == 0 {
		return false
	}
	partitionEmpty := p.liveHotItems.Load() == 0 &&
		p.liveColdItems.Load() == 0 &&
		p.inProg.Len() == 0 &&
		p.hasNoLiveColdLocked()
	return p.runs.ReconcileDrainedRuns(partitionEmpty) > 0
}

func (p *Partition) hasNoLiveColdLocked() bool {
	if p.cold.WALReclaimFloor() != 0 {
		return false
	}
	if _, anyLiveManifest := p.minLiveColdSegmentWALSeq(); anyLiveManifest {
		return false
	}
	for _, ip := range p.inProg.SnapshotAll() {
		if ip.IsCold {
			return false
		}
	}
	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			if _, d, ok := st.store.LookupByID(qid); ok && d.ColdCount() > 0 {
				st.mu.Unlock()
				return false
			}
		}
		st.mu.Unlock()
	}
	return true
}

func (p *Partition) minLiveColdSegmentWALSeq() (minWALSeq uint64, anyLive bool) {
	for _, m := range p.cold.ListSegmentManifests() {
		if m.LiveCount == 0 {
			continue
		}
		anyLive = true
		if m.MinWALSeq > 0 && (minWALSeq == 0 || m.MinWALSeq < minWALSeq) {
			minWALSeq = m.MinWALSeq
		}
	}
	return minWALSeq, anyLive
}

func filterSnapshotCancels(snap *checkpointSnapshot, maxPartSeq, minInProgEnqSeq uint64, noLiveCold bool) {
	if maxPartSeq == 0 {
		return
	}
	if len(snap.itemCancels) > 0 {
		keep := snap.itemCancels[:0]
		for _, ic := range snap.itemCancels {
			if ic.seq > maxPartSeq || (ic.shadowOnly && !noLiveCold) {
				keep = append(keep, ic)
			}
		}
		snap.itemCancels = keep
	}
	if !noLiveCold {
		return
	}
	canPrune := func(cancelSeq uint64) bool {
		if cancelSeq > maxPartSeq {
			return false
		}
		return minInProgEnqSeq == 0 || cancelSeq < minInProgEnqSeq
	}
	if len(snap.groupCancels) > 0 {
		keep := snap.groupCancels[:0]
		for _, gc := range snap.groupCancels {
			if !canPrune(gc.ent.seq) {
				keep = append(keep, gc)
			}
		}
		snap.groupCancels = keep
	}
	if len(snap.pointerCancels) > 0 {
		keep := snap.pointerCancels[:0]
		for _, pc := range snap.pointerCancels {
			if !canPrune(pc.ent.seq) {
				keep = append(keep, pc)
			}
		}
		snap.pointerCancels = keep
	}
	if len(snap.bulkCancels) > 0 {
		keep := snap.bulkCancels[:0]
		for _, r := range snap.bulkCancels {
			if !canPrune(r.MaxSeq) {
				keep = append(keep, r)
			}
		}
		snap.bulkCancels = keep
	}
}

// AckCheckpointPersisted marks an externally persisted checkpoint (when cfg.FS
// is nil) as durable so CheckpointSeq and WALReclaimFloor can advance safely
// and superseded tombstones can be pruned atomically.
func (p *Partition) AckCheckpointPersisted(ckptSeq partition.PartitionSeq, ckptWALSeq uint64) {
	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	if p.closed {
		return
	}
	if ckptSeq > p.checkpointSeq {
		p.checkpointSeq = ckptSeq
	}
	if ckptWALSeq > p.checkpointWALSeq {
		p.checkpointWALSeq = ckptWALSeq
	}
	p.hasCheckpointed = true
	if p.minUncheckpointedWALSeq != 0 && p.minUncheckpointedWALSeq <= ckptWALSeq {
		if p.lastAppliedWALSeq <= ckptWALSeq {
			p.minUncheckpointedWALSeq = 0
		} else {
			p.minUncheckpointedWALSeq = ckptWALSeq + 1
		}
	}
	liveNoLiveCold := p.hasNoLiveColdLocked()
	liveMinInProg := p.inProg.MinEnqueueSeq()
	prunedAckKeys := p.tracker.collectPrunableColdAcksUpTo(uint64(ckptSeq))
	prunedCancelKeys, _ := p.tracker.collectPrunableItemCancelsUpTo(uint64(ckptSeq), liveNoLiveCold)
	prunedRewriteKeys := p.tracker.collectPrunableColdRewritesUpTo(uint64(ckptSeq))
	metaDeleted := true
	if p.index != nil && (len(prunedAckKeys) > 0 || len(prunedCancelKeys) > 0 || len(prunedRewriteKeys) > 0) {
		if err := p.cold.ApplyMetaBatch(context.Background(), ckptWALSeq, func(w coldstore.IndexWriter) error {
			var kBuf [itemDeleteKeyLen]byte
			for _, k := range prunedAckKeys {
				if err := w.Delete(encodeColdAckKey(&kBuf, k)); err != nil {
					return err
				}
			}
			for _, k := range prunedCancelKeys {
				if err := w.Delete(encodeItemDeleteKey(&kBuf, k)); err != nil {
					return err
				}
			}
			for _, k := range prunedRewriteKeys {
				if err := w.Delete(encodeColdRewriteKey(&kBuf, k)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			metaDeleted = false
		}
	}
	if metaDeleted {
		p.tracker.deletePrunedColdAcks(prunedAckKeys, uint64(ckptSeq))
		p.tracker.deletePrunedItemCancels(prunedCancelKeys, uint64(ckptSeq), liveNoLiveCold)
		p.tracker.deletePrunedColdRewrites(prunedRewriteKeys, uint64(ckptSeq))
	}
	p.tracker.pruneScopeCancelsUpTo(uint64(ckptSeq), liveMinInProg, liveNoLiveCold)
	clear(p.reconciledColdQIDs)
	clear(p.unreconciledColdQIDs)
	p.pendingRewriteDeletes = nil
	p.pruneRecoveredColdPostCkptLocked(uint64(ckptSeq))
}

// RestoreFromCheckpoint verifies CRC32C and loads a serialized v3 checkpoint
// into p, replacing all in-memory hot descriptors, Arena payloads, active
// leases, and tracker state so subsequent WAL replay resumes strictly from
// CheckpointSeq+1.
func (p *Partition) RestoreFromCheckpoint(ctx context.Context, data []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(data) < 4+2+8+8+8+8+8+4 {
		return fmt.Errorf("%w: truncated checkpoint header", ErrCorruptCheckpoint)
	}
	bodyLen := len(data) - 4
	wantCRC := binary.BigEndian.Uint32(data[bodyLen:])
	gotCRC := crc32.Checksum(data[:bodyLen], crc32cTable)
	if gotCRC != wantCRC {
		return fmt.Errorf("%w: crc mismatch got=0x%x want=0x%x", ErrCorruptCheckpoint, gotCRC, wantCRC)
	}

	b := data[:bodyLen]
	pos := 0
	readU8 := func() (uint8, error) {
		if pos+1 > len(b) {
			return 0, fmt.Errorf("%w: short u8", ErrCorruptCheckpoint)
		}
		v := b[pos]
		pos++
		return v, nil
	}
	readU16 := func() (uint16, error) {
		if pos+2 > len(b) {
			return 0, fmt.Errorf("%w: short u16", ErrCorruptCheckpoint)
		}
		v := binary.BigEndian.Uint16(b[pos : pos+2])
		pos += 2
		return v, nil
	}
	readU32 := func() (uint32, error) {
		if pos+4 > len(b) {
			return 0, fmt.Errorf("%w: short u32", ErrCorruptCheckpoint)
		}
		v := binary.BigEndian.Uint32(b[pos : pos+4])
		pos += 4
		return v, nil
	}
	readU64 := func() (uint64, error) {
		if pos+8 > len(b) {
			return 0, fmt.Errorf("%w: short u64", ErrCorruptCheckpoint)
		}
		v := binary.BigEndian.Uint64(b[pos : pos+8])
		pos += 8
		return v, nil
	}
	readBytes := func() ([]byte, error) {
		n, err := readU32()
		if err != nil {
			return nil, err
		}
		if int64(n) > int64(len(b)-pos) {
			return nil, fmt.Errorf("%w: short bytes len=%d", ErrCorruptCheckpoint, n)
		}
		if n == 0 {
			return nil, nil
		}
		cp := make([]byte, n)
		copy(cp, b[pos:pos+int(n)])
		pos += int(n)
		return cp, nil
	}

	magic, err := readU32()
	if err != nil || magic != checkpointMagic {
		return fmt.Errorf("%w: bad magic", ErrCorruptCheckpoint)
	}
	ver, err := readU16()
	if err != nil || ver != checkpointVersion {
		return fmt.Errorf("%w: unsupported version %d", ErrCorruptCheckpoint, ver)
	}
	partID, err := readU64()
	if err != nil {
		return err
	}
	if partition.PartitionID(partID) != p.partID {
		return partition.ErrWrongPartition
	}
	epochU, err := readU64()
	if err != nil {
		return err
	}
	ckptPartSeqU, err := readU64()
	if err != nil {
		return err
	}
	ckptWALSeqU, err := readU64()
	if err != nil {
		return err
	}
	nextQID, err := readU64()
	if err != nil {
		return err
	}

	type ckptHotItem struct {
		item desc.HotItem
		raw  []byte
	}
	type ckptDesc struct {
		ptr         queue.PointerKey
		qid         uint64
		flags       uint16
		coldCount   uint32
		coldMinAtMS int64
		coldHeadSeq uint64
		parked      bool
		parkWakeAt  int64
		hotItems    []ckptHotItem
	}

	descCount, err := readU32()
	if err != nil {
		return err
	}
	descs := make([]ckptDesc, 0, min(int(descCount), maxPreallocCap))
	for i := uint32(0); i < descCount; i++ {
		if pos+queue.PointerKeyWireLen > len(b) {
			return fmt.Errorf("%w: short pointer", ErrCorruptCheckpoint)
		}
		ptr := queue.DecodePointerKey(b[pos : pos+queue.PointerKeyWireLen])
		pos += queue.PointerKeyWireLen
		qid, err := readU64()
		if err != nil {
			return err
		}
		flags, err := readU16()
		if err != nil {
			return err
		}
		coldCnt, err := readU32()
		if err != nil {
			return err
		}
		coldMinU, err := readU64()
		if err != nil {
			return err
		}
		coldHeadSeq, err := readU64()
		if err != nil {
			return err
		}
		parkedB, err := readU8()
		if err != nil {
			return err
		}
		parkWakeU, err := readU64()
		if err != nil {
			return err
		}
		hotCnt, err := readU32()
		if err != nil {
			return err
		}
		hotItems := make([]ckptHotItem, 0, min(int(hotCnt), maxPreallocCap))
		for j := uint32(0); j < hotCnt; j++ {
			atU, err := readU64()
			if err != nil {
				return err
			}
			enqSeq, err := readU64()
			if err != nil {
				return err
			}
			mutSeq, err := readU64()
			if err != nil {
				return err
			}
			if pos+32 > len(b) {
				return fmt.Errorf("%w: short hot item keys", ErrCorruptCheckpoint)
			}
			var ik queue.ItemKey
			var gid [16]byte
			copy(ik[:], b[pos:pos+16])
			pos += 16
			copy(gid[:], b[pos:pos+16])
			pos += 16
			fl, err := readU8()
			if err != nil {
				return err
			}
			att, err := readU8()
			if err != nil {
				return err
			}
			scav, err := readU8()
			if err != nil {
				return err
			}
			pexp, err := readU8()
			if err != nil {
				return err
			}
			raw, err := readBytes()
			if err != nil {
				return err
			}
			hotItems = append(hotItems, ckptHotItem{
				item: desc.HotItem{
					AtMS:                int64(atU),
					EnqueueSeq:          enqSeq,
					LastMutSeq:          mutSeq,
					ItemKey:             ik,
					GroupID:             gid,
					Flags:               fl,
					Attempt:             att,
					ScavengeCount:       scav,
					ProvisionalExpiries: pexp,
				},
				raw: raw,
			})
		}
		descs = append(descs, ckptDesc{
			ptr:         ptr,
			qid:         qid,
			flags:       flags,
			coldCount:   coldCnt,
			coldMinAtMS: int64(coldMinU),
			coldHeadSeq: coldHeadSeq,
			parked:      parkedB != 0,
			parkWakeAt:  int64(parkWakeU),
			hotItems:    hotItems,
		})
	}

	type ckptInProg struct {
		entry InProgEntry
		raw   []byte
	}
	ipCount, err := readU32()
	if err != nil {
		return err
	}
	inProgs := make([]ckptInProg, 0, min(int(ipCount), maxPreallocCap))
	for i := uint32(0); i < ipCount; i++ {
		qid, err := readU64()
		if err != nil {
			return err
		}
		if pos+queue.PointerKeyWireLen+32 > len(b) {
			return fmt.Errorf("%w: short inprog", ErrCorruptCheckpoint)
		}
		ptr := queue.DecodePointerKey(b[pos : pos+queue.PointerKeyWireLen])
		pos += queue.PointerKeyWireLen
		var ik queue.ItemKey
		var gid [16]byte
		copy(ik[:], b[pos:pos+16])
		pos += 16
		copy(gid[:], b[pos:pos+16])
		pos += 16
		enqSeq, err := readU64()
		if err != nil {
			return err
		}
		mutSeq, err := readU64()
		if err != nil {
			return err
		}
		atU, err := readU64()
		if err != nil {
			return err
		}
		flags, err := readU16()
		if err != nil {
			return err
		}
		att, err := readU32()
		if err != nil {
			return err
		}
		scav, err := readU32()
		if err != nil {
			return err
		}
		pexp, err := readU32()
		if err != nil {
			return err
		}
		encLen, err := readU32()
		if err != nil {
			return err
		}
		if pos+queue.LogicalLeaseTokenWireSize > len(b) {
			return fmt.Errorf("%w: short inprog token", ErrCorruptCheckpoint)
		}
		tok, err := queue.DecodeLogicalLeaseToken(b[pos : pos+queue.LogicalLeaseTokenWireSize])
		if err != nil {
			return fmt.Errorf("%w: %w", ErrCorruptCheckpoint, err)
		}
		pos += queue.LogicalLeaseTokenWireSize
		provTok, err := readU64()
		if err != nil {
			return err
		}
		claimedU, err := readU64()
		if err != nil {
			return err
		}
		expU, err := readU64()
		if err != nil {
			return err
		}
		cidBytes, err := readBytes()
		if err != nil {
			return err
		}
		isColdB, err := readU8()
		if err != nil {
			return err
		}
		if isColdB&^0x03 != 0 {
			return fmt.Errorf("%w: unknown inprog flags 0x%x", ErrCorruptCheckpoint, isColdB)
		}
		raw, err := readBytes()
		if err != nil {
			return err
		}
		inProgs = append(inProgs, ckptInProg{
			entry: InProgEntry{
				QueueID:             qid,
				Pointer:             ptr,
				ItemKey:             ik,
				EnqueueSeq:          enqSeq,
				LastMutSeq:          mutSeq,
				GroupID:             gid,
				AtMS:                int64(atU),
				Flags:               flags,
				Attempt:             att,
				ScavengeCount:       scav,
				ProvisionalExpiries: pexp,
				EncodedLen:          encLen,
				Token:               tok,
				ProvToken:           provTok,
				ClaimedAtMS:         int64(claimedU),
				LeaseExpiresAtMS:    int64(expU),
				ClientID:            string(cidBytes),
				IsCold:              isColdB&0x01 != 0,
				BodyDirty:           isColdB&0x02 != 0,
			},
			raw: raw,
		})
	}

	itemCancelCnt, err := readU32()
	if err != nil {
		return err
	}
	itemCancels := make(map[queue.ItemKey]itemCancelEntry, min(int(itemCancelCnt), maxPreallocCap))
	for i := uint32(0); i < itemCancelCnt; i++ {
		if pos+16 > len(b) {
			return fmt.Errorf("%w: short item cancel", ErrCorruptCheckpoint)
		}
		var ik queue.ItemKey
		copy(ik[:], b[pos:pos+16])
		pos += 16
		seq, err := readU64()
		if err != nil {
			return err
		}
		shB, err := readU8()
		if err != nil {
			return err
		}
		itemCancels[ik] = itemCancelEntry{seq: seq, shadowOnly: shB != 0}
	}

	groupCancelCnt, err := readU32()
	if err != nil {
		return err
	}
	groupCancels := make(map[[16]byte]scopeCancelEntry, min(int(groupCancelCnt), maxPreallocCap))
	for i := uint32(0); i < groupCancelCnt; i++ {
		if pos+16 > len(b) {
			return fmt.Errorf("%w: short group cancel", ErrCorruptCheckpoint)
		}
		var gid [16]byte
		copy(gid[:], b[pos:pos+16])
		pos += 16
		seq, err := readU64()
		if err != nil {
			return err
		}
		walSeq, err := readU64()
		if err != nil {
			return err
		}
		groupCancels[gid] = scopeCancelEntry{seq: seq, walSeq: walSeq}
	}

	bulkCancelCnt, err := readU32()
	if err != nil {
		return err
	}
	bulkCancels := make([]bulkCancelRule, 0, min(int(bulkCancelCnt), maxPreallocCap))
	for i := uint32(0); i < bulkCancelCnt; i++ {
		if pos+16 > len(b) {
			return fmt.Errorf("%w: short bulk cancel", ErrCorruptCheckpoint)
		}
		var sid [16]byte
		copy(sid[:], b[pos:pos+16])
		pos += 16
		stU, err := readU64()
		if err != nil {
			return err
		}
		enU, err := readU64()
		if err != nil {
			return err
		}
		mseq, err := readU64()
		if err != nil {
			return err
		}
		walSeq, err := readU64()
		if err != nil {
			return err
		}
		bulkCancels = append(bulkCancels, bulkCancelRule{
			ScopeL4: sid,
			StartMS: int64(stU),
			EndMS:   int64(enU),
			MaxSeq:  mseq,
			WALSeq:  walSeq,
		})
	}

	prioCnt, err := readU32()
	if err != nil {
		return err
	}
	scopePrios := make([]ckptScopePrio, 0, min(int(prioCnt), maxPreallocCap))
	for i := uint32(0); i < prioCnt; i++ {
		lvl, err := readU8()
		if err != nil {
			return err
		}
		if pos+16 > len(b) {
			return fmt.Errorf("%w: short scope prio", ErrCorruptCheckpoint)
		}
		var sid [16]byte
		copy(sid[:], b[pos:pos+16])
		pos += 16
		pr, err := readU16()
		if err != nil {
			return err
		}
		vr, err := readU64()
		if err != nil {
			return err
		}
		ex, err := readU8()
		if err != nil {
			return err
		}
		scopePrios = append(scopePrios, ckptScopePrio{
			k: scopeKey{level: lvl, scopeID: sid},
			v: scopePriorityEntry{priority: pr, version: vr, explicit: ex != 0},
		})
	}

	ptrPrioCnt, err := readU32()
	if err != nil {
		return err
	}
	ptrPrios := make([]ckptPtrPrio, 0, min(int(ptrPrioCnt), maxPreallocCap))
	for i := uint32(0); i < ptrPrioCnt; i++ {
		if pos+queue.PointerKeyWireLen > len(b) {
			return fmt.Errorf("%w: short ptr prio", ErrCorruptCheckpoint)
		}
		ptr := queue.DecodePointerKey(b[pos : pos+queue.PointerKeyWireLen])
		pos += queue.PointerKeyWireLen
		pr, err := readU16()
		if err != nil {
			return err
		}
		vr, err := readU64()
		if err != nil {
			return err
		}
		ex, err := readU8()
		if err != nil {
			return err
		}
		ptrPrios = append(ptrPrios, ckptPtrPrio{
			ptr: ptr,
			v:   scopePriorityEntry{priority: pr, version: vr, explicit: ex != 0},
		})
	}

	pauseCnt, err := readU32()
	if err != nil {
		return err
	}
	scopePauses := make([]ckptScopePause, 0, min(int(pauseCnt), maxPreallocCap))
	for i := uint32(0); i < pauseCnt; i++ {
		lvl, err := readU8()
		if err != nil {
			return err
		}
		if pos+16 > len(b) {
			return fmt.Errorf("%w: short scope pause", ErrCorruptCheckpoint)
		}
		var sid [16]byte
		copy(sid[:], b[pos:pos+16])
		pos += 16
		pb, err := readU8()
		if err != nil {
			return err
		}
		vr, err := readU64()
		if err != nil {
			return err
		}
		scopePauses = append(scopePauses, ckptScopePause{
			k: scopeKey{level: lvl, scopeID: sid},
			v: scopePauseEntry{paused: pb != 0, version: vr},
		})
	}

	groupPtrsCnt, err := readU32()
	if err != nil {
		return err
	}
	decodedGroupPtrs := make([]ckptGroupPtrEntry, 0, min(int(groupPtrsCnt), maxPreallocCap))
	for i := uint32(0); i < groupPtrsCnt; i++ {
		if pos+16 > len(b) {
			return fmt.Errorf("%w: short groupPtrs key", ErrCorruptCheckpoint)
		}
		var gid [16]byte
		copy(gid[:], b[pos:pos+16])
		pos += 16
		pCnt, err := readU32()
		if err != nil {
			return err
		}
		ptrs := make([]ckptGroupPtrCount, 0, min(int(pCnt), maxPreallocCap))
		for j := uint32(0); j < pCnt; j++ {
			if pos+queue.PointerKeyWireLen > len(b) {
				return fmt.Errorf("%w: short groupPtrs ptr", ErrCorruptCheckpoint)
			}
			ptr := queue.DecodePointerKey(b[pos : pos+queue.PointerKeyWireLen])
			pos += queue.PointerKeyWireLen
			cnt, err := readU32()
			if err != nil {
				return err
			}
			if cnt == 0 {
				continue
			}
			ptrs = append(ptrs, ckptGroupPtrCount{ptr: ptr, count: cnt})
		}
		if len(ptrs) > 0 {
			decodedGroupPtrs = append(decodedGroupPtrs, ckptGroupPtrEntry{gid: gid, ptrs: ptrs})
		}
	}

	ptrCancelCnt, err := readU32()
	if err != nil {
		return err
	}
	pointerCancels := make(map[queue.PointerKey]scopeCancelEntry, min(int(ptrCancelCnt), maxPreallocCap))
	for i := uint32(0); i < ptrCancelCnt; i++ {
		if pos+queue.PointerKeyWireLen > len(b) {
			return fmt.Errorf("%w: short pointer cancel", ErrCorruptCheckpoint)
		}
		ptr := queue.DecodePointerKey(b[pos : pos+queue.PointerKeyWireLen])
		pos += queue.PointerKeyWireLen
		seq, err := readU64()
		if err != nil {
			return err
		}
		walSeq, err := readU64()
		if err != nil {
			return err
		}
		pointerCancels[ptr] = scopeCancelEntry{seq: seq, walSeq: walSeq}
	}

	seenMaxSec, err := readU32()
	if err != nil {
		return err
	}
	seenCnt, err := readU32()
	if err != nil {
		return err
	}
	seenEntries := make([]seenRingEntry, 0, min(int(seenCnt), maxPreallocCap))
	for i := uint32(0); i < seenCnt; i++ {
		if pos+16 > len(b) {
			return fmt.Errorf("%w: short seen ring entry", ErrCorruptCheckpoint)
		}
		var ik queue.ItemKey
		copy(ik[:], b[pos:pos+16])
		pos += 16
		expSec, err := readU32()
		if err != nil {
			return err
		}
		seenEntries = append(seenEntries, seenRingEntry{ItemKey: ik, ExpSec: expSec})
	}

	runCnt, err := readU32()
	if err != nil {
		return err
	}
	runSnaps := make([]trackedRunSnapshot, 0, min(int(runCnt), maxPreallocCap))
	for i := uint32(0); i < runCnt; i++ {
		if pos+16+64 > len(b) {
			return fmt.Errorf("%w: short tracked run header", ErrCorruptCheckpoint)
		}
		var rs trackedRunSnapshot
		copy(rs.GroupID[:], b[pos:pos+16])
		pos += 16
		copy(rs.Scope.L1[:], b[pos:pos+16])
		pos += 16
		copy(rs.Scope.L2[:], b[pos:pos+16])
		pos += 16
		copy(rs.Scope.L3[:], b[pos:pos+16])
		pos += 16
		copy(rs.Scope.L4[:], b[pos:pos+16])
		pos += 16
		rFlags, err := readU8()
		if err != nil {
			return err
		}
		if rFlags&^0x0F != 0 {
			return fmt.Errorf("%w: unknown run flags 0x%x", ErrCorruptCheckpoint, rFlags)
		}
		rs.FinalizeOnEmpty = rFlags&1 != 0
		rs.Finalizing = rFlags&2 != 0
		rs.SawEnqueueWhileFinalizing = rFlags&4 != 0
		rs.HasSingleton = rFlags&8 != 0
		if rs.HasSingleton {
			if pos+16 > len(b) {
				return fmt.Errorf("%w: short tracked run singleton key", ErrCorruptCheckpoint)
			}
			copy(rs.SingletonKey[:], b[pos:pos+16])
			pos += 16
		}
		itemCnt, err := readU32()
		if err != nil {
			return err
		}
		rs.Items = make([]trackedRunSnapshotItem, 0, min(int(itemCnt), maxPreallocCap))
		for j := uint32(0); j < itemCnt; j++ {
			if pos+32 > len(b) {
				return fmt.Errorf("%w: short tracked run item", ErrCorruptCheckpoint)
			}
			var it trackedRunSnapshotItem
			copy(it.ItemKey[:], b[pos:pos+16])
			pos += 16
			copy(it.PointerHash[:], b[pos:pos+16])
			pos += 16
			rs.Items = append(rs.Items, it)
		}
		runSnaps = append(runSnaps, rs)
	}

	lastNowU, err := readU64()
	if err != nil {
		return err
	}
	lastAppliedNowMS := int64(lastNowU)

	if pos != len(b) {
		return fmt.Errorf("%w: trailing %d bytes in checkpoint", ErrCorruptCheckpoint, len(b)-pos)
	}

	// Apply decoded state under checkpointMu -> coldGateMu -> commitMu.
	p.checkpointMu.Lock()
	defer p.checkpointMu.Unlock()
	p.coldGateMu.Lock()
	defer p.coldGateMu.Unlock()
	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	p.beginTierTransitionLocked()
	defer p.endTierTransitionLocked()

	for _, q := range p.pendingQueue {
		if !q.aborted {
			q.aborted = true
			q.err = queue.ErrFenced
			q.closeDoneLocked()
		}
	}
	p.pendingQueue = nil
	p.pendingEnqueueCount.Store(0)

	p.clearAllProvisionalsLocked()
	p.itemPtrHint.Clear()
	for _, oldIP := range p.inProg.Clear() {
		if oldIP.HotHandle != 0 {
			p.arena.Free(oldIP.HotHandle)
		}
	}
	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			if h, _, ok := st.store.LookupByID(qid); ok {
				_ = st.store.ForEachHot(h, func(it desc.HotItem) bool {
					if it.PayloadRef != 0 {
						p.arena.Free(ArenaHandle(it.PayloadRef))
					}
					return true
				})
			}
		}
		st.store = desc.NewStore()
		st.liveQIDs = make(map[uint64]struct{})
		st.mu.Unlock()
	}
	p.liveHotItems.Store(0)
	p.liveColdItems.Store(0)
	p.liveParkedPtrs.Store(0)

	var allocHandles []ArenaHandle
	restoreOK := false
	defer func() {
		if !restoreOK {
			p.inProg.Clear()
			p.itemPtrHint.Clear()
			for i := range p.stripes {
				st := &p.stripes[i]
				st.mu.Lock()
				st.store = desc.NewStore()
				st.liveQIDs = make(map[uint64]struct{})
				st.mu.Unlock()
			}
			p.liveHotItems.Store(0)
			p.liveColdItems.Store(0)
			p.liveParkedPtrs.Store(0)
			for _, h := range allocHandles {
				p.arena.Free(h)
			}
		}
	}()

	hasShadowItemCancels := false
	for _, ic := range itemCancels {
		if ic.shadowOnly {
			hasShadowItemCancels = true
			break
		}
	}
	hasRestoredColdCancels := len(groupCancels) > 0 || len(bulkCancels) > 0 || len(pointerCancels) > 0 || hasShadowItemCancels

	p.tracker.mu.Lock()
	p.tracker.itemCancels = itemCancels
	clear(p.tracker.coldAckTombstones)
	clear(p.tracker.coldRewriteMarkers)
	clear(p.tracker.recoveryMaterializedCold)
	clear(p.tracker.futureGroupHashCancels)
	clear(p.tracker.futureQIDCancels)
	p.tracker.groupCancels = groupCancels
	p.tracker.bulkCancels = bulkCancels
	p.tracker.pointerCancels = pointerCancels
	clear(p.tracker.groupPtrs)
	clear(p.tracker.ptrGroups)
	clear(p.tracker.scopePtrs)
	clear(p.tracker.dirtyColdCancelQIDs)
	clear(p.tracker.scopePriorities)
	clear(p.tracker.pointerPriorities)
	clear(p.tracker.scopePauses)
	for _, sp := range scopePrios {
		p.tracker.scopePriorities[sp.k] = sp.v
	}
	for _, pp := range ptrPrios {
		p.tracker.pointerPriorities[pp.ptr] = pp.v
	}
	for _, sp := range scopePauses {
		p.tracker.scopePauses[sp.k] = sp.v
	}
	p.tracker.refreshAtomicFlagsLocked()
	p.tracker.mu.Unlock()

	ptrToQID := make(map[queue.PointerKey]uint64, len(descs))
	spilledAny := false
	var maxRestoredQIDSeq uint64
	for _, cd := range descs {
		if cd.qid == 0 || desc.QueueIDSeqNum(cd.qid) == 0 || desc.QueueIDStripe(cd.qid) != cd.ptr.StripeIndex() {
			return fmt.Errorf("%w: invalid descriptor queue id %d for stripe %d", ErrCorruptCheckpoint, cd.qid, cd.ptr.StripeIndex())
		}
		if seqNum := desc.QueueIDSeqNum(cd.qid); seqNum > maxRestoredQIDSeq {
			maxRestoredQIDSeq = seqNum
		}
		packedQID := packQID(int(cd.ptr.StripeIndex()), cd.qid)
		ptrToQID[cd.ptr] = packedQID
		st := &p.stripes[cd.ptr.StripeIndex()]
		st.mu.Lock()
		h, d, err := st.store.Create(cd.ptr, cd.qid)
		if err != nil {
			st.mu.Unlock()
			return err
		}
		st.liveQIDs[cd.qid] = struct{}{}
		if flags := cd.flags &^ desc.FlagParked; flags != 0 {
			_ = st.store.SetFlag(h, flags)
		}
		if cd.parked || cd.flags&desc.FlagParked != 0 {
			p.setParkedLocked(st, h, d, cd.parkWakeAt)
		}
		if cd.coldCount > 0 {
			_ = p.setColdStateLocked(st, h, d, cd.coldCount, cd.coldMinAtMS, cd.coldHeadSeq)
		}

		type spillOnRestore struct {
			item desc.HotItem
			raw  []byte
		}
		var spilled []spillOnRestore

		for _, hi := range cd.hotItems {
			ah, aerr := p.arena.Alloc(cd.ptr.Scope.L1, hi.raw)
			if aerr != nil {
				// If Arena cap shrank across restart, spill item cleanly to cold.
				spilled = append(spilled, spillOnRestore{item: hi.item, raw: hi.raw})
				continue
			}
			allocHandles = append(allocHandles, ah)
			item := hi.item
			item.PayloadRef = uint64(ah)
			if perr := p.pushHotLocked(st, h, item); perr != nil {
				st.mu.Unlock()
				return perr
			}
			p.itemPtrHint.Set(item.ItemKey, packedQID)
		}
		st.store.TouchLRU(h)
		st.mu.Unlock()

		for _, sp := range spilled {
			spilledAny = true
			body, derr := decodeItemBody(sp.raw)
			if derr != nil {
				return derr
			}
			if _, serr := p.cold.PutDirectCold(ctx, coldstore.SpillEntry{
				QueueID:     cd.qid,
				AtMS:        sp.item.AtMS,
				ItemKey:     sp.item.ItemKey,
				EnqueueSeq:  sp.item.EnqueueSeq,
				WALSeq:      ckptWALSeqU,
				Attempt:     uint16(min(body.Attempt, math.MaxUint16)),
				Flags:       body.Flags,
				EncodedLen:  uint32(len(sp.raw)),
				GroupIDHash: groupIDHash64(body.GroupID),
				Payload:     sp.raw,
			}); serr != nil {
				return serr
			}
			st.mu.Lock()
			if h2, d2, ok := st.store.LookupByID(cd.qid); ok {
				coldCnt := d2.ColdCount() + 1
				coldMin, coldHeadSeq, hasCold := st.store.ColdMeta(h2)
				coldMin, coldHeadSeq = updateColdMin(coldMin, coldHeadSeq, hasCold, sp.item.AtMS, sp.item.EnqueueSeq)
				_ = p.setColdStateLocked(st, h2, d2, coldCnt, coldMin, coldHeadSeq)
			}
			st.mu.Unlock()
		}
		_ = d
		p.tracker.noteScopePointer(packedQID, cd.ptr.Scope.L4)
		if hasRestoredColdCancels && (cd.coldCount > 0 || len(spilled) > 0) && !queue.IsFinalizePointer(cd.ptr) {
			p.tracker.markDirtyColdCancelQID(packedQID)
		}
	}

	if len(decodedGroupPtrs) > 0 {
		p.tracker.mu.Lock()
		for _, gp := range decodedGroupPtrs {
			for _, pc := range gp.ptrs {
				if packedQID, ok := ptrToQID[pc.ptr]; ok {
					p.tracker.setGroupPtrCountLocked(gp.gid, packedQID, pc.count)
				}
			}
		}
		p.tracker.mu.Unlock()
	}

	for _, ip := range inProgs {
		e := ip.entry
		if !e.IsCold && len(ip.raw) > 0 {
			ah, aerr := p.arena.Alloc(e.Pointer.Scope.L1, ip.raw)
			if aerr != nil {
				spilledAny = true
				body, derr := decodeItemBody(ip.raw)
				if derr != nil {
					return derr
				}
				if _, serr := p.cold.PutDirectCold(ctx, coldstore.SpillEntry{
					QueueID:     e.QueueID,
					AtMS:        e.AtMS,
					ItemKey:     e.ItemKey,
					EnqueueSeq:  e.EnqueueSeq,
					WALSeq:      ckptWALSeqU,
					Attempt:     uint16(min(body.Attempt, math.MaxUint16)),
					Flags:       body.Flags,
					EncodedLen:  uint32(len(ip.raw)),
					GroupIDHash: groupIDHash64(body.GroupID),
					Payload:     ip.raw,
				}); serr != nil {
					return serr
				}
				e.IsCold = true
				e.HotHandle = 0
			} else {
				allocHandles = append(allocHandles, ah)
				e.HotHandle = ah
			}
		}
		p.inProg.Put(e)
		if e.QueueID != 0 {
			if desc.QueueIDSeqNum(e.QueueID) == 0 || desc.QueueIDStripe(e.QueueID) != e.Pointer.StripeIndex() {
				return fmt.Errorf("%w: invalid inprog queue id %d for stripe %d", ErrCorruptCheckpoint, e.QueueID, e.Pointer.StripeIndex())
			}
			if seqNum := desc.QueueIDSeqNum(e.QueueID); seqNum > maxRestoredQIDSeq {
				maxRestoredQIDSeq = seqNum
			}
			p.tracker.noteScopePointer(packQID(int(e.Pointer.StripeIndex()), e.QueueID), e.Pointer.Scope.L4)
		}

		st := &p.stripes[e.Pointer.StripeIndex()]
		st.mu.Lock()
		if h, _, ok := st.store.LookupByPointer(e.Pointer); ok {
			_, _ = st.store.AddInProg(h, 1)
		}
		st.mu.Unlock()
	}

	p.seen.Restore(seenEntries, seenMaxSec)
	p.runs.Restore(runSnaps)
	p.lastAppliedNowMS = lastAppliedNowMS

	if partition.OwnershipEpoch(epochU) > p.ownershipEpoch {
		p.ownershipEpoch = partition.OwnershipEpoch(epochU)
		p.epochAtomic.Store(epochU)
	}
	ckptSeq := partition.PartitionSeq(ckptPartSeqU)
	p.checkpointSeq = ckptSeq
	p.checkpointWALSeq = ckptWALSeqU
	p.lastAppliedWALSeq = ckptWALSeqU
	p.setAppliedSeqLocked(ckptSeq)
	p.committedSeq = ckptSeq
	p.setStagedSeqLocked(ckptSeq)
	p.seq.Reset(ckptSeq)
	restoreNextQID := nextQID
	if sm := p.cold.StoreMeta(); sm.NextQueueID > restoreNextQID {
		restoreNextQID = sm.NextQueueID
	}
	if maxRestoredQIDSeq > restoreNextQID {
		restoreNextQID = maxRestoredQIDSeq
	}
	p.qidSeq.Restore(restoreNextQID)
	p.minUncheckpointedWALSeq = 0
	p.hasCheckpointed = true
	p.dirtyCheckpoint = spilledAny
	clear(p.reconciledColdQIDs)
	clear(p.unreconciledColdQIDs)
	clear(p.recoveredColdPostCkpt)
	p.pendingRewriteDeletes = nil
	restoreOK = true
	return nil
}

// captureCheckpointSnapshotLocked captures descriptor metadata, Arena handles,
// inProg entries, tracker, seenRing, and runLifecycle state under commitMu.
// Arena payload bytes are copied off commitMu while the snapshot pin is active.
func (p *Partition) captureCheckpointSnapshotLocked(
	appliedPartSeq partition.PartitionSeq,
	appliedWALSeq uint64,
	nextQID uint64,
	epoch partition.OwnershipEpoch,
) checkpointSnapshot {
	snap := checkpointSnapshot{
		partID:           p.partID,
		epoch:            epoch,
		appliedPartSeq:   appliedPartSeq,
		appliedWALSeq:    appliedWALSeq,
		nextQID:          nextQID,
		lastAppliedNowMS: p.lastAppliedNowMS,
	}

	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		if len(st.liveQIDs) == 0 {
			st.mu.Unlock()
			continue
		}
		for qid := range st.liveQIDs {
			h, d, ok := st.store.LookupByID(qid)
			if !ok {
				continue
			}
			ptr, ok := st.store.PointerKeyFor(d)
			if !ok {
				continue
			}
			coldMin, coldHeadSeq, hasCold := st.store.ColdMeta(h)
			if !hasCold {
				coldMin = desc.EmptyWatermarkMS
			}
			parked := d.HasFlag(desc.FlagParked)
			var wakeAt int64
			if parked {
				if ps, has := st.store.GetParkSide(h); has {
					wakeAt = ps.WakeAtMS
				}
			}
			cc := d.ColdCount()
			snap.totalColdDescs += uint64(cc)

			ds := ckptDescSnap{
				ptr:         ptr,
				qid:         qid,
				flags:       d.Flags(),
				coldCount:   cc,
				coldMinAtMS: coldMin,
				coldHeadSeq: coldHeadSeq,
				parked:      parked,
				parkWakeAt:  wakeAt,
			}

			hotLen := int(d.HotLen())
			if hotLen > 0 {
				ds.hotItems = make([]ckptHotItemSpan, 0, hotLen)
				_ = st.store.ForEachHot(h, func(it desc.HotItem) bool {
					ds.hotItems = append(ds.hotItems, ckptHotItemSpan{
						item:   it,
						handle: ArenaHandle(it.PayloadRef),
					})
					return true
				})
			}
			snap.descs = append(snap.descs, ds)
		}
		st.mu.Unlock()
	}

	ips := p.inProg.SnapshotAll()
	if len(ips) > 0 {
		snap.ips = make([]ckptInProgSnap, len(ips))
		for i, e := range ips {
			snap.ips[i].entry = e
			if e.EnqueueSeq > 0 && (snap.minInProgEnqSeq == 0 || e.EnqueueSeq < snap.minInProgEnqSeq) {
				snap.minInProgEnqSeq = e.EnqueueSeq
			}
			if e.IsCold {
				snap.totalColdInProg++
			} else if e.HotHandle != 0 {
				snap.ips[i].handle = e.HotHandle
			}
		}
	}

	partSeqU := uint64(appliedPartSeq)
	p.tracker.mu.Lock()
	for k, ent := range p.tracker.itemCancels {
		if ent.seq > partSeqU || ent.shadowOnly {
			snap.itemCancels = append(snap.itemCancels, ckptItemCancel{key: k, seq: ent.seq, shadowOnly: ent.shadowOnly})
		}
	}
	if len(p.tracker.groupCancels) > 0 {
		snap.groupCancels = make([]ckptGroupCancel, 0, len(p.tracker.groupCancels))
		for gid, ent := range p.tracker.groupCancels {
			snap.groupCancels = append(snap.groupCancels, ckptGroupCancel{gid: gid, ent: ent})
		}
	}
	if len(p.tracker.bulkCancels) > 0 {
		snap.bulkCancels = append([]bulkCancelRule(nil), p.tracker.bulkCancels...)
	}
	if len(p.tracker.scopePriorities) > 0 {
		snap.scopePriorities = make([]ckptScopePrio, 0, len(p.tracker.scopePriorities))
		for k, v := range p.tracker.scopePriorities {
			snap.scopePriorities = append(snap.scopePriorities, ckptScopePrio{k: k, v: v})
		}
	}
	if len(p.tracker.pointerPriorities) > 0 {
		snap.pointerPriorities = make([]ckptPtrPrio, 0, len(p.tracker.pointerPriorities))
		for ptr, v := range p.tracker.pointerPriorities {
			snap.pointerPriorities = append(snap.pointerPriorities, ckptPtrPrio{ptr: ptr, v: v})
		}
	}
	if len(p.tracker.scopePauses) > 0 {
		snap.scopePauses = make([]ckptScopePause, 0, len(p.tracker.scopePauses))
		for k, v := range p.tracker.scopePauses {
			snap.scopePauses = append(snap.scopePauses, ckptScopePause{k: k, v: v})
		}
	}
	if len(p.tracker.groupPtrs) > 0 {
		qidToPtr := make(map[uint64]queue.PointerKey, len(snap.descs))
		for i := range snap.descs {
			ds := &snap.descs[i]
			qidToPtr[ds.qid] = ds.ptr
		}
		snap.groupPtrs = make([]ckptGroupPtrEntry, 0, len(p.tracker.groupPtrs))
		for gid, ent := range p.tracker.groupPtrs {
			if ent.firstCount == 0 {
				continue
			}
			ptrs := make([]ckptGroupPtrCount, 0, 1+len(ent.overflow))
			if ptr, ok := qidToPtr[ent.firstQID]; ok {
				ptrs = append(ptrs, ckptGroupPtrCount{ptr: ptr, count: ent.firstCount})
			}
			for qid, cnt := range ent.overflow {
				if cnt == 0 {
					continue
				}
				if ptr, ok := qidToPtr[qid]; ok {
					ptrs = append(ptrs, ckptGroupPtrCount{ptr: ptr, count: cnt})
				}
			}
			if len(ptrs) > 0 {
				snap.groupPtrs = append(snap.groupPtrs, ckptGroupPtrEntry{gid: gid, ptrs: ptrs})
			}
		}
	}
	if len(p.tracker.pointerCancels) > 0 {
		snap.pointerCancels = make([]ckptPtrCancel, 0, len(p.tracker.pointerCancels))
		for ptr, ent := range p.tracker.pointerCancels {
			snap.pointerCancels = append(snap.pointerCancels, ckptPtrCancel{ptr: ptr, ent: ent})
		}
	}
	p.tracker.mu.Unlock()

	snap.seenEntries, snap.seenMaxSec = p.seen.Snapshot()
	snap.runSnaps = p.runs.Snapshot()
	return snap
}

// materializeCheckpointArenaPayloads copies all pinned hot descriptor and
// inProg Arena payloads into snap.rawBuf off commitMu and stripe locks.
func materializeCheckpointArenaPayloads(arena *Arena, snap *checkpointSnapshot) {
	arenaLiveBytes := arena.Stats().LiveBytes
	if arenaLiveBytes < 0 {
		arenaLiveBytes = 0
	}
	if arenaLiveBytes > 0 {
		snap.rawBuf = make([]byte, 0, int(arenaLiveBytes))
	}
	var handles []ArenaHandle
	var lens []int
	for di := range snap.descs {
		ds := &snap.descs[di]
		if len(ds.hotItems) == 0 {
			continue
		}
		handles = handles[:0]
		for _, hi := range ds.hotItems {
			handles = append(handles, hi.handle)
		}
		baseOff := len(snap.rawBuf)
		lens = lens[:0]
		snap.rawBuf, lens = arena.AppendSnapshotBytesBatch(handles, snap.rawBuf, lens)
		kept := ds.hotItems[:0]
		off := baseOff
		for idx, hi := range ds.hotItems {
			n := lens[idx]
			if n < 0 {
				continue
			}
			hi.rawOff = off
			hi.rawLen = n
			kept = append(kept, hi)
			off += n
		}
		ds.hotItems = kept
	}
	if len(snap.ips) > 0 {
		handles = handles[:0]
		ipIdx := make([]int, 0, len(snap.ips))
		for i := range snap.ips {
			if snap.ips[i].handle != 0 {
				handles = append(handles, snap.ips[i].handle)
				ipIdx = append(ipIdx, i)
			}
		}
		if len(handles) > 0 {
			baseOff := len(snap.rawBuf)
			lens = lens[:0]
			snap.rawBuf, lens = arena.AppendSnapshotBytesBatch(handles, snap.rawBuf, lens)
			off := baseOff
			for j, idx := range ipIdx {
				n := lens[j]
				if n < 0 {
					continue
				}
				snap.ips[idx].rawOff = off
				snap.ips[idx].rawLen = n
				off += n
			}
		}
	}
}

func encodeCheckpointSnapshot(snap *checkpointSnapshot) ([]byte, error) {
	est := 128 + len(snap.rawBuf) + len(snap.descs)*128 + len(snap.ips)*192 + len(snap.seenEntries)*20
	out := make([]byte, 0, est)
	out = binary.BigEndian.AppendUint32(out, checkpointMagic)
	out = binary.BigEndian.AppendUint16(out, checkpointVersion)
	out = binary.BigEndian.AppendUint64(out, uint64(snap.partID))
	out = binary.BigEndian.AppendUint64(out, uint64(snap.epoch))
	out = binary.BigEndian.AppendUint64(out, uint64(snap.appliedPartSeq))
	out = binary.BigEndian.AppendUint64(out, snap.appliedWALSeq)
	out = binary.BigEndian.AppendUint64(out, snap.nextQID)

	out = binary.BigEndian.AppendUint32(out, uint32(len(snap.descs)))
	var ptrBuf [queue.PointerKeyWireLen]byte
	for _, ds := range snap.descs {
		ds.ptr.EncodeCanonical(&ptrBuf)
		out = append(out, ptrBuf[:]...)
		out = binary.BigEndian.AppendUint64(out, ds.qid)
		out = binary.BigEndian.AppendUint16(out, ds.flags)
		out = binary.BigEndian.AppendUint32(out, ds.coldCount)
		out = binary.BigEndian.AppendUint64(out, uint64(ds.coldMinAtMS))
		out = binary.BigEndian.AppendUint64(out, ds.coldHeadSeq)
		if ds.parked {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
		out = binary.BigEndian.AppendUint64(out, uint64(ds.parkWakeAt))
		out = binary.BigEndian.AppendUint32(out, uint32(len(ds.hotItems)))
		for _, hi := range ds.hotItems {
			out = binary.BigEndian.AppendUint64(out, uint64(hi.item.AtMS))
			out = binary.BigEndian.AppendUint64(out, hi.item.EnqueueSeq)
			out = binary.BigEndian.AppendUint64(out, hi.item.LastMutSeq)
			out = append(out, hi.item.ItemKey[:]...)
			out = append(out, hi.item.GroupID[:]...)
			out = append(out, hi.item.Flags, hi.item.Attempt, hi.item.ScavengeCount, hi.item.ProvisionalExpiries)
			out = appendBytes32(out, snap.rawBuf[hi.rawOff:hi.rawOff+hi.rawLen])
		}
	}

	out = binary.BigEndian.AppendUint32(out, uint32(len(snap.ips)))
	for _, ip := range snap.ips {
		e := ip.entry
		out = binary.BigEndian.AppendUint64(out, e.QueueID)
		e.Pointer.EncodeCanonical(&ptrBuf)
		out = append(out, ptrBuf[:]...)
		out = append(out, e.ItemKey[:]...)
		out = append(out, e.GroupID[:]...)
		out = binary.BigEndian.AppendUint64(out, e.EnqueueSeq)
		out = binary.BigEndian.AppendUint64(out, e.LastMutSeq)
		out = binary.BigEndian.AppendUint64(out, uint64(e.AtMS))
		out = binary.BigEndian.AppendUint16(out, e.Flags)
		out = binary.BigEndian.AppendUint32(out, e.Attempt)
		out = binary.BigEndian.AppendUint32(out, e.ScavengeCount)
		out = binary.BigEndian.AppendUint32(out, e.ProvisionalExpiries)
		out = binary.BigEndian.AppendUint32(out, e.EncodedLen)
		var err error
		out, err = queue.AppendLogicalLeaseToken(out, e.Token)
		if err != nil {
			return nil, err
		}
		out = binary.BigEndian.AppendUint64(out, e.ProvToken)
		out = binary.BigEndian.AppendUint64(out, uint64(e.ClaimedAtMS))
		out = binary.BigEndian.AppendUint64(out, uint64(e.LeaseExpiresAtMS))
		out = appendBytes32(out, []byte(e.ClientID))
		var ipFlags uint8
		if e.IsCold {
			ipFlags |= 0x01
		}
		if e.BodyDirty {
			ipFlags |= 0x02
		}
		out = append(out, ipFlags)
		if e.IsCold || ip.rawLen == 0 {
			out = appendBytes32(out, nil)
		} else {
			out = appendBytes32(out, snap.rawBuf[ip.rawOff:ip.rawOff+ip.rawLen])
		}
	}

	out = binary.BigEndian.AppendUint32(out, uint32(len(snap.itemCancels)))
	for _, ic := range snap.itemCancels {
		out = append(out, ic.key[:]...)
		out = binary.BigEndian.AppendUint64(out, ic.seq)
		if ic.shadowOnly {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(snap.groupCancels)))
	for _, gc := range snap.groupCancels {
		out = append(out, gc.gid[:]...)
		out = binary.BigEndian.AppendUint64(out, gc.ent.seq)
		out = binary.BigEndian.AppendUint64(out, gc.ent.walSeq)
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(snap.bulkCancels)))
	for _, r := range snap.bulkCancels {
		out = append(out, r.ScopeL4[:]...)
		out = binary.BigEndian.AppendUint64(out, uint64(r.StartMS))
		out = binary.BigEndian.AppendUint64(out, uint64(r.EndMS))
		out = binary.BigEndian.AppendUint64(out, r.MaxSeq)
		out = binary.BigEndian.AppendUint64(out, r.WALSeq)
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(snap.scopePriorities)))
	for _, sp := range snap.scopePriorities {
		out = append(out, sp.k.level)
		out = append(out, sp.k.scopeID[:]...)
		out = binary.BigEndian.AppendUint16(out, sp.v.priority)
		out = binary.BigEndian.AppendUint64(out, sp.v.version)
		if sp.v.explicit {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(snap.pointerPriorities)))
	for _, pp := range snap.pointerPriorities {
		pp.ptr.EncodeCanonical(&ptrBuf)
		out = append(out, ptrBuf[:]...)
		out = binary.BigEndian.AppendUint16(out, pp.v.priority)
		out = binary.BigEndian.AppendUint64(out, pp.v.version)
		if pp.v.explicit {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(snap.scopePauses)))
	for _, sp := range snap.scopePauses {
		out = append(out, sp.k.level)
		out = append(out, sp.k.scopeID[:]...)
		if sp.v.paused {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
		out = binary.BigEndian.AppendUint64(out, sp.v.version)
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(snap.groupPtrs)))
	for _, gp := range snap.groupPtrs {
		out = append(out, gp.gid[:]...)
		out = binary.BigEndian.AppendUint32(out, uint32(len(gp.ptrs)))
		for _, pc := range gp.ptrs {
			pc.ptr.EncodeCanonical(&ptrBuf)
			out = append(out, ptrBuf[:]...)
			out = binary.BigEndian.AppendUint32(out, pc.count)
		}
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(snap.pointerCancels)))
	for _, pc := range snap.pointerCancels {
		pc.ptr.EncodeCanonical(&ptrBuf)
		out = append(out, ptrBuf[:]...)
		out = binary.BigEndian.AppendUint64(out, pc.ent.seq)
		out = binary.BigEndian.AppendUint64(out, pc.ent.walSeq)
	}

	sortSeenEntries(snap.seenEntries, 0)

	out = binary.BigEndian.AppendUint32(out, snap.seenMaxSec)
	out = binary.BigEndian.AppendUint32(out, uint32(len(snap.seenEntries)))
	for _, ent := range snap.seenEntries {
		out = append(out, ent.ItemKey[:]...)
		out = binary.BigEndian.AppendUint32(out, ent.ExpSec)
	}

	out = binary.BigEndian.AppendUint32(out, uint32(len(snap.runSnaps)))
	for _, rs := range snap.runSnaps {
		out = append(out, rs.GroupID[:]...)
		out = append(out, rs.Scope.L1[:]...)
		out = append(out, rs.Scope.L2[:]...)
		out = append(out, rs.Scope.L3[:]...)
		out = append(out, rs.Scope.L4[:]...)
		var rFlags uint8
		if rs.FinalizeOnEmpty {
			rFlags |= 1
		}
		if rs.Finalizing {
			rFlags |= 2
		}
		if rs.SawEnqueueWhileFinalizing {
			rFlags |= 4
		}
		if rs.HasSingleton {
			rFlags |= 8
		}
		out = append(out, rFlags)
		if rs.HasSingleton {
			out = append(out, rs.SingletonKey[:]...)
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(rs.Items)))
		for _, it := range rs.Items {
			out = append(out, it.ItemKey[:]...)
			out = append(out, it.PointerHash[:]...)
		}
	}
	out = binary.BigEndian.AppendUint64(out, uint64(snap.lastAppliedNowMS))

	crc := crc32.Checksum(out, crc32cTable)
	out = binary.BigEndian.AppendUint32(out, crc)
	return out, nil
}

// reconcileColdCounts refreshes ColdCount and ColdMinAtMS on restored pointers
// from durable coldstore eligibility records (paginated with no hard limit),
// zeroes stale ColdCount on pointers absent from coldstore, records reconciled
// and unreconciled cold QueueIDs for crash-recovery WAL replay, deduplicates
// any hot+cold overlap left by a crash during arena spill, and advances p.seq's
// floor past maxColdEnqueueSeq so PartitionSeq never rewinds across restart.
func (p *Partition) reconcileColdCounts(ctx context.Context) error {
	p.coldGateMu.Lock()
	defer p.coldGateMu.Unlock()
	p.commitMu.Lock()
	defer p.commitMu.Unlock()

	type agg struct {
		count         uint32
		minAtMS       int64
		headSeq       uint64
		maxEnqueueSeq uint64
	}
	byQID := make(map[uint64]agg)
	var maxColdSeq uint64
	var maxColdQIDSeq uint64

	const pageSize = 4096
	var afterAtMS int64
	var afterQID uint64
	hasCursor := false
	for {
		eligs, err := p.cold.ScanDueEligibilityAfter(ctx, afterAtMS, afterQID, hasCursor, math.MaxInt64, pageSize)
		if err != nil {
			return err
		}
		if len(eligs) == 0 {
			break
		}
		for _, el := range eligs {
			if el.MaxEnqueueSeq > maxColdSeq {
				maxColdSeq = el.MaxEnqueueSeq
			}
			if qSeq := desc.QueueIDSeqNum(el.QueueID); qSeq > maxColdQIDSeq {
				maxColdQIDSeq = qSeq
			}
			cur, exists := byQID[el.QueueID]
			if !exists {
				cur = agg{
					count:         el.Count,
					minAtMS:       el.AtMS,
					headSeq:       el.MinEnqueueSeq,
					maxEnqueueSeq: el.MaxEnqueueSeq,
				}
			} else {
				cur.count += el.Count
				if el.AtMS < cur.minAtMS ||
					(el.AtMS == cur.minAtMS && el.MinEnqueueSeq > 0 && (cur.headSeq == 0 || el.MinEnqueueSeq < cur.headSeq)) {
					cur.minAtMS = el.AtMS
					cur.headSeq = el.MinEnqueueSeq
				}
				if el.MaxEnqueueSeq > cur.maxEnqueueSeq {
					cur.maxEnqueueSeq = el.MaxEnqueueSeq
				}
			}
			byQID[el.QueueID] = cur
		}
		last := eligs[len(eligs)-1]
		afterAtMS = last.AtMS
		afterQID = last.QueueID
		hasCursor = true
		if len(eligs) < pageSize {
			break
		}
	}

	if maxColdSeq > 0 {
		p.seq.AdvanceFloor(partition.PartitionSeq(maxColdSeq))
	}
	if maxColdQIDSeq > p.qidSeq.HighWater() {
		p.qidSeq.Restore(maxColdQIDSeq)
	}

	clear(p.reconciledColdQIDs)
	clear(p.unreconciledColdQIDs)
	clear(p.recoveredColdPostCkpt)

	// Subtract actively leased cold items per QueueID since leased cold items
	// stay in coldstore until Ack/Cancel.
	leasedColdByQID := make(map[uint64]uint32)
	for _, ip := range p.inProg.SnapshotAll() {
		if ip.IsCold {
			// The index can contain an ACK, rewrite, or scope cancel newer than
			// the checkpoint. Subtracting an already-deleted leased item would
			// under-count a live sibling after replay.
			if p.tracker.isFutureRecoveryTombstoned(ip.ItemKey, ip.EnqueueSeq, uint64(p.checkpointSeq)) ||
				p.tracker.isFutureColdRewritten(ip.ItemKey, ip.EnqueueSeq, uint64(p.checkpointSeq)) ||
				p.tracker.isFutureScopeCanceled(ip.QueueID, ip.GroupID, ip.EnqueueSeq, uint64(p.checkpointSeq)) {
				_, present, err := p.cold.LookupExactItem(ctx, ip.QueueID, ip.ItemKey, ip.EnqueueSeq)
				if err != nil {
					return err
				}
				if !present {
					continue
				}
			}
			leasedColdByQID[ip.QueueID]++
		}
	}

	var postCkptReconciledQIDs []uint64

	// Walk all restored live descriptors: deduplicate any hot+cold overlap left
	// by a crash mid-spill, update live ColdCount/ColdMinAtMS, and zero stale
	// ColdCount for any pointer absent from coldstore.
	for i := range p.stripes {
		st := &p.stripes[i]
		type dupCold struct {
			qid        uint64
			atMS       int64
			itemKey    queue.ItemKey
			enqueueSeq uint64
		}
		var dups []dupCold

		st.mu.Lock()
		for qid := range st.liveQIDs {
			h, d, ok := st.store.LookupByID(qid)
			if !ok {
				continue
			}
			a, hasCold := byQID[qid]
			if !hasCold {
				if d.ColdCount() > 0 {
					_ = p.setColdStateLocked(st, h, d, 0, desc.EmptyWatermarkMS, 0)
					if d.CanRelease() && !d.HasFlag(desc.FlagParked) {
						p.dirtyCheckpoint = true
					}
				}
				continue
			}

			p.reconciledColdQIDs[qid] = a.maxEnqueueSeq
			if a.maxEnqueueSeq > uint64(p.checkpointSeq) {
				postCkptReconciledQIDs = append(postCkptReconciledQIDs, qid)
			}

			if d.HotLen() > 0 {
				_ = st.store.ForEachHot(h, func(it desc.HotItem) bool {
					if p.cold.HasItem(qid, it.ItemKey) {
						dups = append(dups, dupCold{
							qid:        qid,
							atMS:       it.AtMS,
							itemKey:    it.ItemKey,
							enqueueSeq: it.EnqueueSeq,
						})
					}
					return true
				})
			}

			netCold := a.count
			if leased := leasedColdByQID[qid]; netCold > leased {
				netCold -= leased
			} else {
				netCold = 0
			}
			minAt := a.minAtMS
			headSeq := a.headSeq
			if netCold == 0 {
				minAt = desc.EmptyWatermarkMS
				headSeq = 0
			}
			_ = p.setColdStateLocked(st, h, d, netCold, minAt, headSeq)
			if netCold == 0 && d.CanRelease() && !d.HasFlag(desc.FlagParked) {
				p.dirtyCheckpoint = true
			}
		}
		st.mu.Unlock()

		for _, dup := range dups {
			if ci, found, err := p.cold.LookupExactItem(ctx, dup.qid, dup.itemKey, dup.enqueueSeq); err == nil && found {
				_ = p.cold.DeleteItemWithWALSeq(ctx, dup.qid, ci.AtMS, ci.ItemKey, ci.EnqueueSeq, 0)
				st.mu.Lock()
				if h, d, ok := st.store.LookupByID(dup.qid); ok && d.ColdCount() > 0 {
					cm, chs, has := st.store.ColdMeta(h)
					if !has {
						cm = desc.EmptyWatermarkMS
					}
					nc := d.ColdCount() - 1
					if nc == 0 {
						cm = desc.EmptyWatermarkMS
						chs = 0
					}
					_ = p.setColdStateLocked(st, h, d, nc, cm, chs)
					if nc == 0 && d.CanRelease() && !d.HasFlag(desc.FlagParked) {
						p.dirtyCheckpoint = true
					}
				}
				st.mu.Unlock()
			}
		}
	}

	// Cache post-checkpoint cold items on reconciled descriptors in RAM so
	// recovery WAL replay deduplicates them with zero follower Pebble probes.
	for _, qid := range postCkptReconciledQIDs {
		a := byQID[qid]
		limit := int(a.count) + 64
		for {
			items, err := p.cold.ScanDueOrder(ctx, qid, math.MaxInt64, limit)
			if err != nil {
				return err
			}
			if len(items) < limit || limit >= 1<<20 {
				for _, ci := range items {
					if ci.EnqueueSeq > uint64(p.checkpointSeq) {
						p.recoveredColdPostCkpt[recoveredColdKey{
							qid:        qid,
							itemKey:    ci.ItemKey,
							enqueueSeq: ci.EnqueueSeq,
						}] = ci.AtMS
					}
				}
				break
			}
			limit *= 2
		}
	}

	// When a checkpoint was restored, purge cold entries for QueueIDs whose
	// descriptors did not yet exist in the checkpoint: p.qidSeq never rewinds
	// past existing cold QueueIDs, so WAL replay recreates those pointers with
	// fresh QueueIDs without leaving orphaned 0x79/0x7B entries in Pebble.
	// When no checkpoint exists yet (e.g., fresh partition move target opening
	// imported SSTs before RestoreFromCheckpoint), retain the QIDs in
	// p.unreconciledColdQIDs and purge them only if WAL recovery replays from
	// seq 1 without a prior RestoreFromCheckpoint.
	for qid, a := range byQID {
		if _, reconciled := p.reconciledColdQIDs[qid]; reconciled {
			continue
		}
		if !p.hasCheckpointed {
			p.unreconciledColdQIDs[qid] = a.maxEnqueueSeq
			continue
		}
		if err := p.purgeColdQIDLocked(ctx, qid, int(a.count)+64); err != nil {
			return err
		}
	}
	return nil
}

func (p *Partition) purgeColdQIDLocked(ctx context.Context, qid uint64, initLimit int) error {
	limit := max(initLimit, 64)
	for {
		items, err := p.cold.ScanDueOrder(ctx, qid, math.MaxInt64, limit)
		if err != nil {
			return err
		}
		for _, ci := range items {
			if derr := p.cold.DeleteItemWithWALSeq(ctx, qid, ci.AtMS, ci.ItemKey, ci.EnqueueSeq, 0); derr != nil {
				return derr
			}
		}
		if len(items) < limit {
			return nil
		}
	}
}

func (p *Partition) purgeUnreconciledColdQIDsLocked(ctx context.Context) error {
	if len(p.unreconciledColdQIDs) == 0 {
		return nil
	}
	for qid := range p.unreconciledColdQIDs {
		if err := p.purgeColdQIDLocked(ctx, qid, 256); err != nil {
			return err
		}
	}
	clear(p.unreconciledColdQIDs)
	return nil
}

func writeCheckpointFileAtomic(fs sys.FileStore, name string, data []byte) error {
	total := 4 + len(data)
	padded := ((total + coldlog.PageSize - 1) / coldlog.PageSize) * coldlog.PageSize
	buf := make([]byte, padded)
	binary.BigEndian.PutUint32(buf[0:4], uint32(len(data)))
	copy(buf[4:total], data)

	tmp := name + ".tmp"
	f, err := fs.Open(tmp)
	if err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Pwrite(buf, 0); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := fs.Rename(tmp, name); err != nil {
		return err
	}
	return fs.SyncDir()
}

func readCheckpointFile(fs sys.FileStore, name string) ([]byte, bool, error) {
	names, err := fs.List()
	if err != nil {
		return nil, false, err
	}
	found := false
	for _, n := range names {
		if n == name {
			found = true
			break
		}
	}
	if !found {
		return nil, false, nil
	}
	f, err := fs.Open(name)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	sz, err := f.Size()
	if err != nil {
		return nil, false, err
	}
	if sz < 4 {
		return nil, false, fmt.Errorf("%w: truncated checkpoint file size=%d", ErrCorruptCheckpoint, sz)
	}
	readLen := ((int(sz) + coldlog.PageSize - 1) / coldlog.PageSize) * coldlog.PageSize
	buf := make([]byte, readLen)
	n, err := f.Pread(buf, 0)
	if err != nil && int64(n) < sz {
		return nil, false, err
	}
	dataLen := int(binary.BigEndian.Uint32(buf[0:4]))
	if dataLen < 0 || 4+dataLen > int(sz) {
		return nil, false, fmt.Errorf("%w: invalid checkpoint length %d (file size %d)", ErrCorruptCheckpoint, dataLen, sz)
	}
	out := make([]byte, dataLen)
	copy(out, buf[4:4+dataLen])
	return out, true, nil
}

// sortSeenEntries preserves the checkpoint byte order across replicas.
// split large sets by key byte so most comparisons run on small slices.
func sortSeenEntries(entries []seenRingEntry, depth int) {
	if len(entries) <= 1 || depth == len(queue.ItemKey{}) {
		return
	}
	if len(entries) < 512 {
		slices.SortFunc(entries, func(a, b seenRingEntry) int {
			if c := cmp.Compare(binary.BigEndian.Uint64(a.ItemKey[:8]), binary.BigEndian.Uint64(b.ItemKey[:8])); c != 0 {
				return c
			}
			return cmp.Compare(binary.BigEndian.Uint64(a.ItemKey[8:]), binary.BigEndian.Uint64(b.ItemKey[8:]))
		})

		return
	}
	var counts, next [256]int
	for i := range entries {
		counts[entries[i].ItemKey[depth]]++
	}
	for i := 1; i < len(next); i++ {
		next[i] = next[i-1] + counts[i-1]
	}
	start := 0
	for i, n := range counts {
		end := start + n
		for next[i] < end {
			j := next[i]
			k := entries[j].ItemKey[depth]
			entries[j], entries[next[k]] = entries[next[k]], entries[j]
			next[k]++
		}
		if n > 1 {
			sortSeenEntries(entries[start:end], depth+1)
		}
		start = end
	}
}
