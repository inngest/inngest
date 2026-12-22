package queuev2

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

var (
	hasAfterRestorePurgeHook atomic.Bool
	afterRestorePurgeHooksMu sync.Mutex
	afterRestorePurgeHooks   map[*coldstore.Store]func() error
)

// setAfterRestorePurgeHookForTest registers a per-coldstore hook invoked
// strictly after PurgeAboveSeq and before CommitCheckpointCut inside
// RestoreFromCheckpoint. Safe for parallel tests under -race.
func setAfterRestorePurgeHookForTest(cs *coldstore.Store, fn func() error) {
	afterRestorePurgeHooksMu.Lock()
	defer afterRestorePurgeHooksMu.Unlock()
	if fn == nil {
		delete(afterRestorePurgeHooks, cs)
		hasAfterRestorePurgeHook.Store(len(afterRestorePurgeHooks) > 0)
		return
	}
	if afterRestorePurgeHooks == nil {
		afterRestorePurgeHooks = make(map[*coldstore.Store]func() error)
	}
	afterRestorePurgeHooks[cs] = fn
	hasAfterRestorePurgeHook.Store(true)
}

func getAfterRestorePurgeHookForTest(cs *coldstore.Store) func() error {
	if !hasAfterRestorePurgeHook.Load() {
		return nil
	}
	afterRestorePurgeHooksMu.Lock()
	defer afterRestorePurgeHooksMu.Unlock()
	return afterRestorePurgeHooks[cs]
}

const (
	checkpointMagic   uint32 = 0x51563243 // "QV2C"
	checkpointVersion uint16 = 6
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

type ckptFIFOPointer struct {
	ptr         queue.PointerKey
	expireAtSec uint32
}

type ckptRemovedItem struct {
	key         queue.ItemKey
	enqSeq      uint64
	removeSeq   uint64
	removeAtSec uint32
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
	fifoPointers      []ckptFIFOPointer
	removedFloorSeq   uint64
	removedItems      []ckptRemovedItem

	seenEntries []seenRingEntry
	seenMaxSec  uint32
	runSnaps    []trackedRunSnapshot
	pendingCut  coldstore.CheckpointCut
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

	// P0-1 & P1-1: Before Phase 1, check closed/incomplete state, enforce
	// pending external checkpoint sequencing, purge any uncheckpointed cold
	// rows left by a crash between Phase 2a and 2b, and drain any prior
	// Phase 2b/2c InFlightCut whose CommitCheckpointCut or SyncDir failed.
	p.commitMu.Lock()
	if p.closed {
		p.commitMu.Unlock()
		return CheckpointInfo{}, queue.ErrClosed
	}
	if err := p.applyIncompleteLocked(); err != nil {
		p.commitMu.Unlock()
		return CheckpointInfo{}, err
	}
	needsPurge := !p.hasCheckpointed && p.needsUncheckpointedPurge
	hasPendingExt := p.hasPendingExternalCut
	pendingExtSeq := p.pendingExternalCut.CutSeq
	p.commitMu.Unlock()

	if p.cfg.FS == nil && hasPendingExt {
		return CheckpointInfo{}, fmt.Errorf("queue/v2: external checkpoint seq=%d awaiting AckCheckpointPersisted", pendingExtSeq)
	}
	if needsPurge && p.cold != nil {
		p.coldGateMu.Lock()
		p.commitMu.Lock()
		if p.closed {
			p.commitMu.Unlock()
			p.coldGateMu.Unlock()
			return CheckpointInfo{}, queue.ErrClosed
		}
		if err := p.applyIncompleteLocked(); err != nil {
			p.commitMu.Unlock()
			p.coldGateMu.Unlock()
			return CheckpointInfo{}, err
		}
		if !p.hasCheckpointed && p.needsUncheckpointedPurge {
			if err := p.cold.PurgeAboveSeq(ctx, 0); err != nil {
				p.commitMu.Unlock()
				p.coldGateMu.Unlock()
				return CheckpointInfo{}, err
			}
			p.needsUncheckpointedPurge = false
		}
		p.commitMu.Unlock()
		p.coldGateMu.Unlock()
	}
	if p.cfg.FS != nil && p.cold != nil {
		if pendingCut, hasPending := p.cold.InFlightCut(); hasPending {
			// Ensure the renamed checkpoint.bin directory entry is fsynced on
			// disk BEFORE committing pendingCut to Pebble, in case the prior
			// attempt failed in fs.SyncDir() right after fs.Rename succeeded.
			if err := p.cfg.FS.SyncDir(); err != nil {
				return CheckpointInfo{}, err
			}
			var retryFlushErr error
			if err := p.cold.CommitCheckpointCut(ctx, pendingCut); err != nil {
				if !errors.Is(err, coldstore.ErrCutAppliedFlushFailed) {
					return CheckpointInfo{}, err
				}
				retryFlushErr = err
			}
			if retryFlushErr == nil && p.cold.WALReclaimFloor() != 0 {
				if err := p.cold.FlushIndex(ctx); err != nil {
					retryFlushErr = err
				}
			}
			var retryNotifs []readyNotification
			p.commitMu.Lock()
			if !p.closed && p.applyErr == nil {
				retryWALSeq := p.inFlightCutWALSeq
				if retryWALSeq == 0 {
					retryWALSeq = pendingCut.CutSeq
				}
				_ = p.finishAppliedCutLocked(ctx, partition.PartitionSeq(pendingCut.CutSeq), retryWALSeq, false, &retryNotifs)
				p.hasPendingExternalCut = false
				p.pendingExternalCut = coldstore.CheckpointCut{}
				p.inFlightCutWALSeq = 0
				p.dirtyCheckpoint = true
			}
			p.commitMu.Unlock()
			p.dispatchReadyNotifications(retryNotifs)
			if retryFlushErr != nil {
				return CheckpointInfo{}, retryFlushErr
			}
		}
	}

	// Flush any buffered coldlog spill chunks before Phase 1 reconciliation when
	// dirty cold cancel QIDs are queued on the primary so ReadPayloadBatch has
	// durable PayloadRefs even when Single-Cut overlay pins WALReclaimFloor > 0.
	if p.cold != nil && p.Role() != RoleFollower && p.tracker.hasDirtyColdCancelQIDs() && p.cold.Stats().SpillPoolInUseBytes > 0 {
		if err := p.cold.FlushAndSync(ctx); err != nil {
			return CheckpointInfo{}, err
		}
	}

	// Phase 1: Reconcile ghost ColdCount left by CancelGroup/BulkCancel once
	// RunMaintenanceGC has swept all cold segments empty, then run clean-skip
	// check and fast in-memory snapshot under commitMu.
	p.commitMu.Lock()
	if p.closed {
		p.commitMu.Unlock()
		return CheckpointInfo{}, queue.ErrClosed
	}
	if err := p.applyIncompleteLocked(); err != nil {
		p.commitMu.Unlock()
		return CheckpointInfo{}, err
	}
	var reconcileNotifs []readyNotification
	if p.reconcileDirtyColdCancelQIDsWithOptionsLocked(ctx, &reconcileNotifs, true) || p.tracker.hasDirtyColdCancelQIDs() {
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
	if p.pruneIdleFIFOPointersLocked(msToSec(p.lastAppliedNowMS)) {
		p.dirtyCheckpoint = true
	}
	if p.tracker.pruneRemovedItems(uint64(p.appliedSeq), msToSec(p.lastAppliedNowMS)) {
		p.dirtyCheckpoint = true
	}
	if p.cfg.FS != nil && p.hasCheckpointed &&
		p.appliedSeq == p.checkpointSeq &&
		p.minUncheckpointedWALSeq == 0 &&
		!p.dirtyCheckpoint &&
		!p.needsUncheckpointedPurge &&
		p.cold.WALReclaimFloor() == 0 &&
		!p.cold.HasInFlightCut() &&
		p.cold.PendingCutSize() == 0 &&
		p.cold.AppliedCutSeq() >= uint64(p.checkpointSeq) {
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
	pendingCut, err := p.cold.BeginCheckpointCut(uint64(appliedPartSeq))
	if err != nil {
		p.ckptInFlight = false
		p.dirtyCheckpoint = true
		p.commitMu.Unlock()
		p.dispatchReadyNotifications(reconcileNotifs)
		return CheckpointInfo{}, err
	}
	snap.pendingCut = pendingCut
	p.inFlightCutWALSeq = appliedWALSeq
	cutActive := true
	defer func() {
		if cutActive {
			p.cold.AbortCheckpointCut()
			p.commitMu.Lock()
			p.inFlightCutWALSeq = 0
			p.commitMu.Unlock()
		}
	}()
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

	// Phase 2a: Copy pinned Arena payloads off commitMu, release the snapshot
	// pin immediately, flush non-colliding coldstore writes & StoreMeta, filter
	// prunable cancels, and encode the v4 snapshot (embedding pendingCut).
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
		CheckpointSeq: max(curMeta.CheckpointSeq, uint64(appliedPartSeq)),
	}); err != nil {
		return CheckpointInfo{}, err
	}
	if err := p.cold.FlushIndex(ctx); err != nil {
		return CheckpointInfo{}, err
	}
	p.forgetRemovedMissingColdRefs(ctx)

	_, anyLiveManifest := p.minLiveColdSegmentWALSeq()
	noLiveCold := snap.totalColdDescs == 0 && snap.totalColdInProg == 0 &&
		!anyLiveManifest && p.cold.WALReclaimFloor() == 0 && len(snap.pendingCut.Rewrites) == 0
	filterSnapshotCancels(&snap, uint64(appliedPartSeq), snap.minInProgEnqSeq, noLiveCold)

	data, err := encodeCheckpointSnapshot(&snap)
	if err != nil {
		return CheckpointInfo{}, err
	}

	// Phase 2b: Atomically replace checkpoint.bin with the v4 snapshot.
	// Once fs.Rename swaps checkpoint.bin on disk, NEVER call AbortCheckpointCut
	// even if fs.SyncDir or Phase 2c subsequently fails — keeping inFlightCut
	// pinned guarantees PreCkptImmutable until the next Checkpoint or reopen
	// drains it cleanly.
	var phase2cFlushErr error
	if p.cfg.FS != nil {
		renamed, err := writeCheckpointFileAtomic(p.cfg.FS, p.cfg.CheckpointPath, data)
		if renamed {
			cutActive = false
		}
		if err != nil {
			return CheckpointInfo{}, err
		}

		// Phase 2c: Strictly after checkpoint.bin is durable, invoke optional
		// test hook and commit pendingCut atomically to Pebble (advancing
		// 0x7C|0x08 AppliedCutSeq = appliedPartSeq).
		if p.beforeCommitCutHook != nil {
			if err := p.beforeCommitCutHook(); err != nil {
				return CheckpointInfo{}, err
			}
		}
		if err := p.cold.CommitCheckpointCut(ctx, snap.pendingCut); err != nil {
			if !errors.Is(err, coldstore.ErrCutAppliedFlushFailed) {
				return CheckpointInfo{}, err
			}
			// Cut is already committed to Pebble memtable (AppliedCutSeq == appliedPartSeq)
			// and checkpoint.bin is durable; finish Phase 3 watermark advancement so
			// AppliedCutSeq <= CheckpointSeq always holds while WALReclaimFloor stays
			// pinned until a subsequent FlushIndex succeeds.
			phase2cFlushErr = err
		}
		if phase2cFlushErr == nil && p.cold.WALReclaimFloor() != 0 {
			if err := p.cold.FlushIndex(ctx); err != nil {
				phase2cFlushErr = err
			}
		}
	}

	// Phase 3: Under commitMu, reconcile ghost ColdCount, advance watermarks,
	// and prune superseded in-memory cancel entries <= appliedPartSeq.
	var phase3ReconcileNotifs []readyNotification
	p.commitMu.Lock()
	if p.closed {
		clearInFlight = false
		p.ckptInFlight = false
		p.commitMu.Unlock()
		return CheckpointInfo{}, queue.ErrClosed
	}
	if err := p.applyIncompleteLocked(); err != nil {
		p.commitMu.Unlock()
		return CheckpointInfo{}, err
	}
	if p.cfg.FS != nil {
		snapshotChangedInPhase3 := p.finishAppliedCutLocked(ctx, appliedPartSeq, appliedWALSeq, noLiveCold, &phase3ReconcileNotifs)
		p.minUncheckpointedWALSeq = p.ckptInFlightMinWALSeq
		p.dirtyCheckpoint = p.ckptInFlightDirty || snapshotChangedInPhase3 || phase2cFlushErr != nil
		p.inFlightCutWALSeq = 0
		clearInFlight = false
		p.ckptInFlight = false
	} else {
		p.pendingExternalCut = snap.pendingCut
		p.hasPendingExternalCut = true
		p.inFlightCutWALSeq = appliedWALSeq
		cutActive = false
		if p.reconcileDirtyColdCancelQIDsWithOptionsLocked(ctx, &phase3ReconcileNotifs, false) ||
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
	if phase2cFlushErr != nil {
		return CheckpointInfo{}, phase2cFlushErr
	}

	return CheckpointInfo{
		CheckpointSeq:    appliedPartSeq,
		CheckpointWALSeq: appliedWALSeq,
		NextQueueID:      nextQID,
		OwnershipEpoch:   epoch,
		Data:             data,
	}, nil
}

// finishAppliedCutLocked advances Partition checkpoint watermarks and prunes
// superseded cancel entries up to appliedPartSeq after both checkpoint.bin
// (or external snapshot) and CommitCheckpointCut's Pebble Apply have succeeded.
// Caller holds p.commitMu.
func (p *Partition) finishAppliedCutLocked(
	ctx context.Context,
	appliedPartSeq partition.PartitionSeq,
	appliedWALSeq uint64,
	snapshotNoLiveCold bool,
	notifications *[]readyNotification,
) bool {
	reconciledDirty := p.reconcileDirtyColdCancelQIDsWithOptionsLocked(ctx, notifications, false)
	reconciledEmptyCold := p.reconcileEmptyColdStoreLocked(notifications)
	reconciledStranded := p.releaseStrandedEmptyPointersLocked(notifications)
	reconciledRuns := p.reconcileCanceledRunsLocked()
	liveNoLiveCold := p.hasNoLiveColdLocked()
	liveMinInProg := p.inProg.MinEnqueueSeq()
	var inProgGroupMinSeq map[[16]byte]uint64
	if p.inProg.Len() > 0 && p.tracker.hasAnyGroupOrBulkAtomic.Load() {
		for _, ip := range p.inProg.SnapshotAll() {
			if ip.GroupID == ([16]byte{}) {
				continue
			}
			if inProgGroupMinSeq == nil {
				inProgGroupMinSeq = make(map[[16]byte]uint64)
			}
			if cur, ok := inProgGroupMinSeq[ip.GroupID]; !ok || ip.EnqueueSeq < cur {
				inProgGroupMinSeq[ip.GroupID] = ip.EnqueueSeq
			}
		}
	}
	prunedCancelKeys, prunedShadow := p.tracker.collectPrunableItemCancelsUpTo(uint64(appliedPartSeq), liveNoLiveCold)
	// Bump coldMutateGen across all stripes before pruning in-memory cancel
	// records so any concurrent ClaimBatch that scanned before pruning re-verifies.
	p.incrementColdMutateGens()
	p.tracker.deletePrunedItemCancels(prunedCancelKeys, uint64(appliedPartSeq), liveNoLiveCold)
	prunedScope := p.tracker.pruneScopeCancelsUpTo(uint64(appliedPartSeq), liveMinInProg, liveNoLiveCold, inProgGroupMinSeq)
	// Deterministically prune expired removedItems and idle FIFO pointers on
	// the replicated WAL state (p.appliedSeq / lastAppliedNowMS) so Phase 3
	// never wipes post-capture removedItems and never diverges across Primary,
	// Follower, or Crash-Replay.
	prunedRemoved := p.tracker.pruneRemovedItems(uint64(p.appliedSeq), msToSec(p.lastAppliedNowMS))
	prunedFIFO := p.pruneIdleFIFOPointersLocked(msToSec(p.lastAppliedNowMS))
	snapshotChanged := reconciledDirty || reconciledEmptyCold || reconciledStranded || reconciledRuns || prunedRemoved || prunedFIFO || p.tracker.hasDirtyColdCancelQIDs() ||
		(liveNoLiveCold && !snapshotNoLiveCold && (prunedScope || prunedShadow))

	if appliedPartSeq > p.checkpointSeq {
		p.checkpointSeq = appliedPartSeq
	}
	if appliedWALSeq > p.checkpointWALSeq {
		p.checkpointWALSeq = appliedWALSeq
	}
	p.hasCheckpointed = true
	p.needsUncheckpointedPurge = false
	return snapshotChanged
}

const maxDirtyColdReconcilePerTick = 256

// reconcileDirtyColdCancelQIDsLocked reconciles exact unclaimed live ColdCount
// and ColdMinAtMS on up to 256 cold pointers touched by CancelGroup, BulkCancel,
// or shadow CancelItem, regardless of whether unrelated live cold jobs remain
// in the same partition. Caller holds p.commitMu; stripe locks are always
// released before calling p.cold to preserve strict lockrank ordering.
func (p *Partition) reconcileDirtyColdCancelQIDsLocked(ctx context.Context, notifications *[]readyNotification) bool {
	return p.reconcileDirtyColdCancelQIDsWithOptionsLocked(ctx, notifications, true)
}

func (p *Partition) reconcileDirtyColdCancelQIDsWithOptionsLocked(ctx context.Context, notifications *[]readyNotification, allowColdDelete bool) bool {
	batch := p.tracker.peekDirtyColdCancelBatch(maxDirtyColdReconcilePerTick)
	if len(batch) == 0 {
		return false
	}

	reconciledAny := false
	var unclaimedBuf []coldstore.ColdItem
	var metaFilteredBuf []coldstore.ColdItem

	for _, packed := range batch {
		if p.reconcileOneColdCancelQIDLocked(ctx, packed, allowColdDelete, 0, notifications, &unclaimedBuf, &metaFilteredBuf) {
			reconciledAny = true
		}
	}

	return reconciledAny
}

func (p *Partition) reconcileOneColdCancelQIDLocked(
	ctx context.Context,
	packed uint64,
	allowColdDelete bool,
	deleteWALSeq uint64,
	notifications *[]readyNotification,
	unclaimedBuf *[]coldstore.ColdItem,
	metaFilteredBuf *[]coldstore.ColdItem,
) bool {
	stripeIdx, qid := unpackQID(packed)
	st := &p.stripes[stripeIdx]

	st.mu.Lock()
	h, d, ok := st.store.LookupByID(qid)
	if !ok {
		st.mu.Unlock()
		p.tracker.clearDirtyColdCancelQID(packed)
		return false
	}
	ptr, hasPtr := st.store.PointerKeyFor(d)
	curCold := d.ColdCount()
	curMinAt, curHeadSeq, hasCurCold := st.store.ColdMeta(h)
	if curCold == 0 && d.CanRelease() && !d.HasFlag(desc.FlagParked) {
		released := false
		if p.maybeReleaseEmptyPointerLocked(st, h, d) {
			if hasPtr {
				p.recordPointerReadyNotificationLocked(st, h, d, ptr, notifications)
			}
			released = true
		}
		st.mu.Unlock()
		p.tracker.clearDirtyColdCancelQID(packed)
		return released
	}
	st.mu.Unlock()

	if !hasPtr || curCold == 0 || queue.IsFinalizePointer(ptr) {
		p.tracker.clearDirtyColdCancelQID(packed)
		return false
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
		return false
	}

	// Exclude confirmed inProg leases on this pointer (provisional cold
	// reservations remain part of ColdCount until ConfirmLease/Cancel).
	*unclaimedBuf = (*unclaimedBuf)[:0]
	for _, ci := range coldItems {
		if ip, inIP := p.inProg.Get(ci.ItemKey); inIP && ip.IsCold && ip.QueueID == qid && ip.EnqueueSeq == ci.EnqueueSeq {
			continue
		}
		*unclaimedBuf = append(*unclaimedBuf, ci)
	}

	*metaFilteredBuf = (*metaFilteredBuf)[:0]
	filtered, _ := p.tracker.filterColdCandidatesMeta(ptr, *unclaimedBuf, *metaFilteredBuf)

	// Collect cold rows canceled by rules that RunMaintenanceGC cannot sweep
	// on its own (shadow itemCancels and any unrecorded windowed BulkCancels)
	// directly from exact 16B GroupID metadata with ZERO coldlog payload reads.
	var toDelete []coldstore.ColdItem
	if len(filtered) < len(*unclaimedBuf) {
		for _, ci := range *unclaimedBuf {
			if ci.Flags&queue.ItemFlagFinalize != 0 {
				continue
			}
			if p.tracker.isItemCanceledAt(ci.ItemKey, ci.EnqueueSeq) ||
				p.tracker.isBulkCanceled(ptr.Scope.L4, ci.GroupID, ci.EnqueueSeq) {
				toDelete = append(toDelete, ci)
			}
		}
	}

	var exactLiveCount uint32
	exactMinAtMS := desc.EmptyWatermarkMS
	var exactMinSeq uint64
	for _, ci := range filtered {
		if exactLiveCount == 0 {
			exactMinAtMS = ci.AtMS
			exactMinSeq = ci.EnqueueSeq
		}
		exactLiveCount++
	}

	reconciledAny := false
	if len(toDelete) > 0 {
		if !allowColdDelete {
			// Leave dirtyColdCancelQID armed so the next Checkpoint's Phase 1
			// deletes these rows into activeCut BEFORE BeginCheckpointCut,
			// keeping post-checkpoint PendingCutSize() == 0.
			return false
		}
		deletedAny := false
		for _, ci := range toDelete {
			if derr := p.cold.DeleteItemWithWALSeq(ctx, qid, ci.AtMS, ci.ItemKey, ci.EnqueueSeq, deleteWALSeq); derr != nil {
				if deletedAny {
					st.coldMutateGen.Add(1)
				}
				return reconciledAny
			}
			deletedAny = true
		}
		// Bump coldMutateGen AFTER the cold delete loop finishes so a concurrent
		// ClaimBatch cannot snapshot the new generation before the deletes land.
		if deletedAny {
			st.coldMutateGen.Add(1)
		}
		reconciledAny = true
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
	// Under Single-Cut + 0x78 exact group index, CommitCheckpointCut eagerly
	// sweeps every pre-cut [0x78|GroupID] row, so groupCancels <= maxPartSeq
	// are pruned from the snapshot even while unrelated cold or leased jobs
	// remain (only pinned if a captured inProg entry for the SAME group has
	// EnqueueSeq <= ent.seq).
	if len(snap.groupCancels) > 0 {
		var inProgGroupMin map[[16]byte]uint64
		for _, ip := range snap.ips {
			if ip.entry.GroupID == ([16]byte{}) {
				continue
			}
			if inProgGroupMin == nil {
				inProgGroupMin = make(map[[16]byte]uint64)
			}
			if cur, ok := inProgGroupMin[ip.entry.GroupID]; !ok || ip.entry.EnqueueSeq < cur {
				inProgGroupMin[ip.entry.GroupID] = ip.entry.EnqueueSeq
			}
		}
		keep := snap.groupCancels[:0]
		for _, gc := range snap.groupCancels {
			if gc.ent.seq > maxPartSeq {
				keep = append(keep, gc)
				continue
			}
			if minSeq, hasIP := inProgGroupMin[gc.gid]; hasIP && minSeq <= gc.ent.seq {
				keep = append(keep, gc)
			}
		}
		snap.groupCancels = keep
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

// pruneIdleFIFOPointersLocked reclaims expired empty FIFO pointers on the
// replicated WAL clock while preserving A9 replica parity. Caller holds p.commitMu.
func (p *Partition) pruneIdleFIFOPointersLocked(nowSec uint32) bool {
	if !p.tracker.hasAnyFIFOAtomic.Load() {
		return false
	}
	return p.tracker.pruneIdleFIFOPointers(nowSec, func(ptr queue.PointerKey) bool {
		st := &p.stripes[ptr.StripeIndex()]
		st.mu.Lock()
		_, d, ok := st.store.LookupByPointer(ptr)
		liveFIFO := ok && d.HasFlag(desc.FlagSequential)
		st.mu.Unlock()
		return liveFIFO
	})
}

// AbortExternalCheckpoint cancels an unacknowledged external checkpoint (when
// cfg.FS is nil), merging coldstore's inFlightCut back into activeCut so a
// subsequent Checkpoint() can capture a fresh snapshot.
func (p *Partition) AbortExternalCheckpoint() {
	p.checkpointMu.Lock()
	defer p.checkpointMu.Unlock()

	p.commitMu.Lock()
	if !p.hasPendingExternalCut {
		p.commitMu.Unlock()
		return
	}
	p.hasPendingExternalCut = false
	p.pendingExternalCut = coldstore.CheckpointCut{}
	p.inFlightCutWALSeq = 0
	p.dirtyCheckpoint = true
	p.commitMu.Unlock()

	if p.cold != nil {
		p.cold.AbortCheckpointCut()
	}
}

// AckCheckpointPersisted marks an externally persisted checkpoint (when cfg.FS
// is nil) as durable so CheckpointSeq and WALReclaimFloor can advance safely
// and superseded tombstones can be pruned atomically. Coldstore I/O
// (CommitCheckpointCut / FlushIndex) runs off p.commitMu under p.checkpointMu
// only, matching Checkpoint().
func (p *Partition) AckCheckpointPersisted(ckptSeq partition.PartitionSeq, ckptWALSeq uint64) error {
	ctx := context.Background()
	p.checkpointMu.Lock()
	defer p.checkpointMu.Unlock()

	p.commitMu.Lock()
	if p.closed {
		p.commitMu.Unlock()
		return queue.ErrClosed
	}
	if err := p.applyIncompleteLocked(); err != nil {
		p.commitMu.Unlock()
		return err
	}
	needsPurge := !p.hasCheckpointed && p.needsUncheckpointedPurge
	hasPendingExt := p.hasPendingExternalCut
	pendingCut := p.pendingExternalCut
	if hasPendingExt && pendingCut.CutSeq != uint64(ckptSeq) {
		p.commitMu.Unlock()
		return fmt.Errorf("queue/v2: AckCheckpointPersisted seq=%d does not match pending external cut seq=%d", ckptSeq, pendingCut.CutSeq)
	}
	p.commitMu.Unlock()

	if needsPurge && p.cold != nil {
		p.coldGateMu.Lock()
		p.commitMu.Lock()
		if p.closed {
			p.commitMu.Unlock()
			p.coldGateMu.Unlock()
			return queue.ErrClosed
		}
		if err := p.applyIncompleteLocked(); err != nil {
			p.commitMu.Unlock()
			p.coldGateMu.Unlock()
			return err
		}
		if !p.hasCheckpointed && p.needsUncheckpointedPurge {
			if err := p.cold.PurgeAboveSeq(ctx, 0); err != nil {
				p.commitMu.Unlock()
				p.coldGateMu.Unlock()
				return err
			}
			p.needsUncheckpointedPurge = false
		}
		p.commitMu.Unlock()
		p.coldGateMu.Unlock()
	}

	var ackFlushErr error
	if hasPendingExt && p.cold != nil {
		if err := p.cold.CommitCheckpointCut(ctx, pendingCut); err != nil {
			if !errors.Is(err, coldstore.ErrCutAppliedFlushFailed) {
				// Cut did NOT commit to Pebble: preserve hasPendingExternalCut = true
				// and inFlightCut pinned, and do NOT advance checkpointSeq or prune cancels.
				return err
			}
			ackFlushErr = err
		}
		if ackFlushErr == nil && p.cold.WALReclaimFloor() != 0 {
			if err := p.cold.FlushIndex(ctx); err != nil {
				ackFlushErr = err
			}
		}
	}

	var ackNotifs []readyNotification
	p.commitMu.Lock()
	if p.closed {
		p.commitMu.Unlock()
		return queue.ErrClosed
	}
	if err := p.applyIncompleteLocked(); err != nil {
		p.commitMu.Unlock()
		return err
	}
	if hasPendingExt {
		p.hasPendingExternalCut = false
		p.pendingExternalCut = coldstore.CheckpointCut{}
		p.inFlightCutWALSeq = 0
	}
	snapshotChanged := p.finishAppliedCutLocked(ctx, ckptSeq, ckptWALSeq, false, &ackNotifs)
	if ackFlushErr != nil || snapshotChanged {
		p.dirtyCheckpoint = true
	}
	if p.minUncheckpointedWALSeq != 0 && p.minUncheckpointedWALSeq <= ckptWALSeq {
		if p.lastAppliedWALSeq <= ckptWALSeq {
			p.minUncheckpointedWALSeq = 0
		} else {
			p.minUncheckpointedWALSeq = ckptWALSeq + 1
		}
	}
	p.commitMu.Unlock()
	p.dispatchReadyNotifications(ackNotifs)
	return ackFlushErr
}

// RestoreFromCheckpoint verifies CRC32C and loads a serialized v4/v5 checkpoint
// into p, replacing all in-memory hot descriptors, Arena payloads, active
// leases, and tracker state so subsequent WAL replay resumes strictly from
// CheckpointSeq+1.
func (p *Partition) RestoreFromCheckpoint(ctx context.Context, data []byte) error {
	return p.restoreFromCheckpoint(ctx, data, false)
}

func (p *Partition) restoreFromCheckpoint(ctx context.Context, data []byte, fromDisk bool) error {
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
	if err != nil || (ver != 4 && ver != 5 && ver != checkpointVersion) {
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

	// Decode embedded Single-Cut pendingCut (v4).
	var pendingCut coldstore.CheckpointCut
	pendingCut.CutSeq, err = readU64()
	if err != nil {
		return err
	}
	pendingCut.CutGen, err = readU64()
	if err != nil {
		return err
	}
	delCnt, err := readU32()
	if err != nil {
		return err
	}
	if delCnt > 0 {
		pendingCut.Deletes = make([]coldstore.DeferredDelete, 0, min(int(delCnt), maxPreallocCap))
		for i := uint32(0); i < delCnt; i++ {
			qid, err := readU64()
			if err != nil {
				return err
			}
			atU, err := readU64()
			if err != nil {
				return err
			}
			if pos+16 > len(b) {
				return fmt.Errorf("%w: short pendingCut delete itemKey", ErrCorruptCheckpoint)
			}
			var ik queue.ItemKey
			copy(ik[:], b[pos:pos+16])
			pos += 16
			enqSeq, err := readU64()
			if err != nil {
				return err
			}
			pendingCut.Deletes = append(pendingCut.Deletes, coldstore.DeferredDelete{
				QueueID:    qid,
				AtMS:       int64(atU),
				ItemKey:    ik,
				EnqueueSeq: enqSeq,
			})
		}
	}
	rwCnt, err := readU32()
	if err != nil {
		return err
	}
	if rwCnt > 0 {
		pendingCut.Rewrites = make([]coldstore.ColdItem, 0, min(int(rwCnt), maxPreallocCap))
		for i := uint32(0); i < rwCnt; i++ {
			qid, err := readU64()
			if err != nil {
				return err
			}
			atU, err := readU64()
			if err != nil {
				return err
			}
			if pos+16 > len(b) {
				return fmt.Errorf("%w: short pendingCut rewrite itemKey", ErrCorruptCheckpoint)
			}
			var ik queue.ItemKey
			copy(ik[:], b[pos:pos+16])
			pos += 16
			enqSeq, err := readU64()
			if err != nil {
				return err
			}
			walSeq, err := readU64()
			if err != nil {
				return err
			}
			att, err := readU16()
			if err != nil {
				return err
			}
			fl, err := readU16()
			if err != nil {
				return err
			}
			encLen, err := readU32()
			if err != nil {
				return err
			}
			var gid [16]byte
			if ver >= 6 {
				if pos+16 > len(b) {
					return fmt.Errorf("%w: short pendingCut rewrite groupID", ErrCorruptCheckpoint)
				}
				copy(gid[:], b[pos:pos+16])
				pos += 16
			} else {
				if _, err := readU64(); err != nil {
					return err
				}
			}
			segID, err := readU64()
			if err != nil {
				return err
			}
			off, err := readU32()
			if err != nil {
				return err
			}
			length, err := readU32()
			if err != nil {
				return err
			}
			refCRC, err := readU32()
			if err != nil {
				return err
			}
			pendingCut.Rewrites = append(pendingCut.Rewrites, coldstore.ColdItem{
				QueueID:    qid,
				AtMS:       int64(atU),
				ItemKey:    ik,
				EnqueueSeq: enqSeq,
				WALSeq:     walSeq,
				Attempt:    att,
				Flags:      fl,
				EncodedLen: encLen,
				GroupID:    gid,
				Ref: coldlog.PayloadRef{
					SegmentID: segID,
					Offset:    off,
					Length:    length,
					CRC32C:    refCRC,
				},
			})
		}
	}
	gcCnt, err := readU32()
	if err != nil {
		return err
	}
	if gcCnt > 0 {
		if ver >= 6 {
			pendingCut.GroupCancels = make([]coldstore.DeferredGroupCancelEntry, 0, min(int(gcCnt), maxPreallocCap))
			for i := uint32(0); i < gcCnt; i++ {
				if pos+16 > len(b) {
					return fmt.Errorf("%w: short pendingCut groupCancel", ErrCorruptCheckpoint)
				}
				var gid [16]byte
				copy(gid[:], b[pos:pos+16])
				pos += 16
				cSeq, err := readU64()
				if err != nil {
					return err
				}
				pendingCut.GroupCancels = append(pendingCut.GroupCancels, coldstore.DeferredGroupCancelEntry{
					GroupID:   gid,
					CancelSeq: cSeq,
				})
			}
		} else {
			for i := uint32(0); i < gcCnt; i++ {
				if _, err := readU64(); err != nil {
					return err
				}
				if _, err := readU64(); err != nil {
					return err
				}
			}
		}
	}
	bcCnt, err := readU32()
	if err != nil {
		return err
	}
	if bcCnt > 0 {
		pendingCut.BulkCancels = make([]coldstore.DeferredCancelEntry, 0, min(int(bcCnt), maxPreallocCap))
		for i := uint32(0); i < bcCnt; i++ {
			id, err := readU64()
			if err != nil {
				return err
			}
			cSeq, err := readU64()
			if err != nil {
				return err
			}
			pendingCut.BulkCancels = append(pendingCut.BulkCancels, coldstore.DeferredCancelEntry{
				ID:        id,
				CancelSeq: cSeq,
			})
		}
	}

	// Decode v5 sections (FIFO pointers with idle expiry, removedFloorSeq, and
	// deterministic removedItems). v4 checkpoints omit these trailing sections
	// and recover FIFO membership from descriptor FlagSequential bits below.
	fifoPointers := make(map[queue.PointerKey]uint32)
	var removedFloorSeq uint64
	removedItems := make(map[queue.ItemKey]removedItemEntry)
	if ver >= 5 {
		fifoCnt, err := readU32()
		if err != nil {
			return err
		}
		fifoPointers = make(map[queue.PointerKey]uint32, min(int(fifoCnt), maxPreallocCap))
		for i := uint32(0); i < fifoCnt; i++ {
			if pos+queue.PointerKeyWireLen > len(b) {
				return fmt.Errorf("%w: short fifo pointer", ErrCorruptCheckpoint)
			}
			ptr := queue.DecodePointerKey(b[pos : pos+queue.PointerKeyWireLen])
			pos += queue.PointerKeyWireLen
			expSec, err := readU32()
			if err != nil {
				return err
			}
			fifoPointers[ptr] = expSec
		}

		removedFloorSeq, err = readU64()
		if err != nil {
			return err
		}
		remCnt, err := readU32()
		if err != nil {
			return err
		}
		removedItems = make(map[queue.ItemKey]removedItemEntry, min(int(remCnt), maxPreallocCap))
		for i := uint32(0); i < remCnt; i++ {
			if pos+16 > len(b) {
				return fmt.Errorf("%w: short removed item key", ErrCorruptCheckpoint)
			}
			var ik queue.ItemKey
			copy(ik[:], b[pos:pos+16])
			pos += 16
			enqSeq, err := readU64()
			if err != nil {
				return err
			}
			remSeq, err := readU64()
			if err != nil {
				return err
			}
			remAtSec, err := readU32()
			if err != nil {
				return err
			}
			removedItems[ik] = removedItemEntry{enqSeq: enqSeq, removeSeq: remSeq, removeAtSec: remAtSec}
		}
	}
	// Decode v6 trailing section (windowed BulkCancels in pendingCut).
	if ver >= 6 {
		wbcCnt, err := readU32()
		if err != nil {
			return err
		}
		if wbcCnt > 0 {
			pendingCut.WindowedBulkCancels = make([]coldstore.WindowedBulkCancel, 0, min(int(wbcCnt), maxPreallocCap))
			for i := uint32(0); i < wbcCnt; i++ {
				qID, err := readU64()
				if err != nil {
					return err
				}
				cSeq, err := readU64()
				if err != nil {
					return err
				}
				stU, err := readU64()
				if err != nil {
					return err
				}
				enU, err := readU64()
				if err != nil {
					return err
				}
				pendingCut.WindowedBulkCancels = append(pendingCut.WindowedBulkCancels, coldstore.WindowedBulkCancel{
					QueueID:   qID,
					CancelSeq: cSeq,
					StartMS:   int64(stU),
					EndMS:     int64(enU),
				})
			}
		}
	}

	if pos != len(b) {
		return fmt.Errorf("%w: trailing %d bytes in checkpoint", ErrCorruptCheckpoint, len(b)-pos)
	}
	for _, cd := range descs {
		if cd.qid == 0 || desc.QueueIDSeqNum(cd.qid) == 0 || desc.QueueIDStripe(cd.qid) != cd.ptr.StripeIndex() {
			return fmt.Errorf("%w: invalid descriptor queue id %d for stripe %d", ErrCorruptCheckpoint, cd.qid, cd.ptr.StripeIndex())
		}
	}
	for _, ip := range inProgs {
		if ip.entry.QueueID != 0 && (desc.QueueIDSeqNum(ip.entry.QueueID) == 0 || desc.QueueIDStripe(ip.entry.QueueID) != ip.entry.Pointer.StripeIndex()) {
			return fmt.Errorf("%w: invalid inprog queue id %d for stripe %d", ErrCorruptCheckpoint, ip.entry.QueueID, ip.entry.Pointer.StripeIndex())
		}
	}
	ckptSeq := partition.PartitionSeq(ckptPartSeqU)

	// Apply decoded state under checkpointMu -> coldGateMu -> commitMu.
	p.checkpointMu.Lock()
	defer p.checkpointMu.Unlock()
	p.coldGateMu.Lock()
	defer p.coldGateMu.Unlock()
	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	// the index can contain rows of the failed mutation, and only Open repairs
	// them.
	if err := p.applyIncompleteLocked(); err != nil {
		return err
	}

	// A18 Fix A: Fail closed with ErrCheckpointCutDiverged (wrapping
	// shard.ErrNeedsCatchup) if queue_v2_checkpoint.bin is ahead of Pebble's
	// durable cut (StoreMeta.CheckpointSeq / AppliedCutSeq / legacy
	// StoreMeta.AppliedWALSeq). Without this check, split-disk crashes or
	// skewed snapshot restores would reconcile ColdCount from stale Pebble and
	// skip WAL replay <= ckptSeq, silently dropping cold rows or resurrecting
	// canceled cold items.
	//
	// Direct (non-disk) RestoreFromCheckpoint of a hot-only snapshot into a
	// completely fresh empty coldstore remains permitted for standalone
	// in-memory/hot-only snapshot restore callers.
	if p.cold != nil && ckptSeq > 0 {
		sm := p.cold.StoreMeta()
		appliedCutSeq := p.cold.AppliedCutSeq()
		ckptHasColdState := len(pendingCut.Deletes) > 0 || len(pendingCut.Rewrites) > 0 ||
			len(pendingCut.GroupCancels) > 0 || len(pendingCut.BulkCancels) > 0 ||
			len(pendingCut.WindowedBulkCancels) > 0
		if !ckptHasColdState {
			for _, cd := range descs {
				if cd.coldCount > 0 {
					ckptHasColdState = true
					break
				}
			}
		}
		if !ckptHasColdState {
			for _, ip := range inProgs {
				if ip.entry.IsCold {
					ckptHasColdState = true
					break
				}
			}
		}
		pebHasAnyState := sm.CheckpointSeq > 0 || sm.AppliedWALSeq > 0 || appliedCutSeq > 0 ||
			p.hasAnyColdStoreData() || p.cold.MaxKnownQueueID() > 0

		if fromDisk || pebHasAnyState || ckptHasColdState {
			pebCutSeq := max(sm.CheckpointSeq, appliedCutSeq)
			cutOK := false
			if pebCutSeq >= uint64(ckptSeq) {
				cutOK = true
			} else if sm.CheckpointSeq == 0 && p.cold.IsLegacyStoreMeta() && ckptWALSeqU > 0 && sm.AppliedWALSeq >= ckptWALSeqU {
				// Legacy 32-byte StoreMeta without CheckpointSeq field: accept
				// when Phase 2a durably flushed AppliedWALSeq >= ckptWALSeq.
				cutOK = true
			}
			if !cutOK {
				return fmt.Errorf("%w: ckptSeq=%d ckptWALSeq=%d > coldstore (ckptSeq=%d appliedCutSeq=%d appliedWALSeq=%d legacy=%v)",
					ErrCheckpointCutDiverged, ckptSeq, ckptWALSeqU, sm.CheckpointSeq, appliedCutSeq, sm.AppliedWALSeq, p.cold.IsLegacyStoreMeta())
			}
		}
	}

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
	if p.hasPendingExternalCut {
		p.hasPendingExternalCut = false
		p.pendingExternalCut = coldstore.CheckpointCut{}
		p.inFlightCutWALSeq = 0
		if p.cold != nil {
			p.cold.AbortCheckpointCut()
		}
	}
	p.inFlightCutWALSeq = 0

	p.missingColdMu.Lock()
	clear(p.missingColdRefs)
	p.missingColdRefCount.Store(0)
	p.missingColdMu.Unlock()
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
	p.parkedDigest = logicalDigest{}
	p.digestSeq = 0
	p.digestSeqAtomic.Store(0)
	p.digestAt = logicalDigest{}
	p.lastVerifiedDigestSeq.Store(0)
	p.incrementColdMutateGens()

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
			p.parkedDigest = logicalDigest{}
			p.digestSeq = 0
			p.digestSeqAtomic.Store(0)
			p.digestAt = logicalDigest{}
			p.lastVerifiedDigestSeq.Store(0)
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
	p.tracker.removedFloorSeq = removedFloorSeq
	p.tracker.removedItems = removedItems
	p.tracker.rebuildRemovedQueueLocked()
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
	p.tracker.fifoPointers = fifoPointers
	for _, sp := range scopePrios {
		p.tracker.scopePriorities[sp.k] = sp.v
	}
	for _, pp := range ptrPrios {
		p.tracker.pointerPriorities[pp.ptr] = pp.v
	}
	for _, sp := range scopePauses {
		p.tracker.scopePauses[sp.k] = sp.v
	}
	defaultFIFOExp := fifoExpireSec(lastAppliedNowMS, 0, 0)
	for _, cd := range descs {
		if cd.flags&desc.FlagSequential != 0 {
			if cur, ok := p.tracker.fifoPointers[cd.ptr]; !ok || cur == 0 {
				p.tracker.fifoPointers[cd.ptr] = defaultFIFOExp
			}
		}
	}
	p.tracker.rebuildFIFOHeapLocked()
	p.tracker.recomputeDigestLocked()
	p.tracker.refreshAtomicFlagsLocked()
	p.tracker.mu.Unlock()

	// Single-Cut coldstore restore matching QueueV2SingleCut.tla:
	//   1. Pin durableCutSeq = ckptSeq.
	//   2. Purge any post-checkpoint Pebble rows (> ckptSeq).
	//   3. If AppliedCutSeq < ckptSeq (crash between checkpoint.bin rename and
	//      CommitCheckpointCut), atomically commit checkpoint.bin's pendingCut.
	coldFrozen := p.cold != nil && p.cold.IsFrozen()
	if p.cold != nil {
		p.cold.EnableSingleCut(uint64(ckptSeq))
		if err := p.cold.PurgeAboveSeq(ctx, uint64(ckptSeq)); err != nil {
			return err
		}
		if hook := getAfterRestorePurgeHookForTest(p.cold); hook != nil {
			if err := hook(); err != nil {
				return err
			}
		}
		appliedCutSeq := p.cold.AppliedCutSeq()
		if appliedCutSeq < uint64(ckptSeq) ||
			(appliedCutSeq == uint64(ckptSeq) && p.cold.AppliedCutGen() < pendingCut.CutGen) {
			if err := p.cold.CommitCheckpointCut(ctx, pendingCut); err != nil {
				return err
			}
		}
	}

	ptrToQID := make(map[queue.PointerKey]uint64, len(descs))
	spilledAny := false
	deletedDirect := false
	var maxRestoredQIDSeq uint64
	for _, cd := range descs {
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
		flags := cd.flags &^ desc.FlagParked
		if p.tracker.isFIFOAt(cd.ptr, msToSec(lastAppliedNowMS)) {
			flags |= desc.FlagSequential
		}
		if flags != 0 {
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
			var (
				ah   ArenaHandle
				aerr error
			)
			if coldFrozen {
				// Frozen partitions are read-only in pebblepool and coldlog:
				// bypass the Arena cap directly instead of spilling to coldstore
				// or drawing/hoarding shared ElasticArenaBudget credits.
				ah, aerr = p.arena.AllocBypassCap(cd.ptr.Scope.L1, hi.raw)
				if aerr != nil {
					st.mu.Unlock()
					return aerr
				}
			} else {
				ah, aerr = p.arena.Alloc(cd.ptr.Scope.L1, hi.raw)
				if aerr != nil {
					// If Arena cap shrank across restart, spill item cleanly to cold.
					spilled = append(spilled, spillOnRestore{item: hi.item, raw: hi.raw})
					continue
				}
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

		spilledToCold := false
		for _, sp := range spilled {
			spilledAny = true
			existing, found, lerr := p.cold.LookupExactItemUnfiltered(ctx, cd.qid, sp.item.ItemKey, sp.item.EnqueueSeq)
			if lerr != nil {
				return lerr
			}
			if found && existing.AtMS != sp.item.AtMS {
				if derr := p.cold.DeleteDirectForRestore(ctx, cd.qid, existing.AtMS, sp.item.ItemKey, sp.item.EnqueueSeq); derr != nil {
					return derr
				}
				deletedDirect = true
				found = false
			}
			if !found {
				body, derr := decodeItemBody(sp.raw)
				if derr != nil {
					return derr
				}
				if _, serr := p.cold.PutDirectCold(ctx, coldstore.SpillEntry{
					QueueID:    cd.qid,
					AtMS:       sp.item.AtMS,
					ItemKey:    sp.item.ItemKey,
					EnqueueSeq: sp.item.EnqueueSeq,
					MutSeq:     uint64(ckptSeq),
					WALSeq:     ckptWALSeqU,
					Attempt:    uint16(min(body.Attempt, math.MaxUint16)),
					Flags:      body.Flags,
					EncodedLen: uint32(len(sp.raw)),
					GroupID:    body.GroupID,
					Payload:    sp.raw,
				}); serr != nil {
					return serr
				}
			}
			spilledToCold = true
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
		if hasRestoredColdCancels && (cd.coldCount > 0 || spilledToCold) && !queue.IsFinalizePointer(cd.ptr) {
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
			if coldFrozen {
				ah, aerr := p.arena.AllocBypassCap(e.Pointer.Scope.L1, ip.raw)
				if aerr != nil {
					return aerr
				}
				allocHandles = append(allocHandles, ah)
				e.HotHandle = ah
			} else if ah, aerr := p.arena.Alloc(e.Pointer.Scope.L1, ip.raw); aerr == nil {
				allocHandles = append(allocHandles, ah)
				e.HotHandle = ah
			} else {
				spilledAny = true
				existing, found, lerr := p.cold.LookupExactItemUnfiltered(ctx, e.QueueID, e.ItemKey, e.EnqueueSeq)
				if lerr != nil {
					return lerr
				}
				if found && existing.AtMS != e.AtMS {
					if derr := p.cold.DeleteDirectForRestore(ctx, e.QueueID, existing.AtMS, e.ItemKey, e.EnqueueSeq); derr != nil {
						return derr
					}
					deletedDirect = true
					found = false
				}
				if !found {
					body, derr := decodeItemBody(ip.raw)
					if derr != nil {
						return derr
					}
					if _, serr := p.cold.PutDirectCold(ctx, coldstore.SpillEntry{
						QueueID:    e.QueueID,
						AtMS:       e.AtMS,
						ItemKey:    e.ItemKey,
						EnqueueSeq: e.EnqueueSeq,
						MutSeq:     uint64(ckptSeq),
						WALSeq:     ckptWALSeqU,
						Attempt:    uint16(min(body.Attempt, math.MaxUint16)),
						Flags:      body.Flags,
						EncodedLen: uint32(len(ip.raw)),
						GroupID:    body.GroupID,
						Payload:    ip.raw,
					}); serr != nil {
						return serr
					}
				}
				e.IsCold = true
				e.HotHandle = 0
			}
		}
		p.inProg.Put(e)
		if e.QueueID != 0 {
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
	p.lastAppliedNowMSAtomic.Store(lastAppliedNowMS)

	if partition.OwnershipEpoch(epochU) > p.ownershipEpoch {
		p.ownershipEpoch = partition.OwnershipEpoch(epochU)
		p.epochAtomic.Store(epochU)
	}
	p.checkpointSeq = ckptSeq
	p.checkpointWALSeq = ckptWALSeqU
	p.lastAppliedWALSeq = ckptWALSeqU
	p.setAppliedSeqLocked(ckptSeq)
	p.lastNonDigestSeqAtomic.Store(uint64(ckptSeq))
	p.committedSeq = ckptSeq
	p.setStagedSeqLocked(ckptSeq)
	p.seq.Reset(ckptSeq)
	restoreNextQID := nextQID
	if sm := p.cold.StoreMeta(); sm.NextQueueID > restoreNextQID {
		restoreNextQID = sm.NextQueueID
	}
	if maxKnownQIDSeq := desc.QueueIDSeqNum(p.cold.MaxKnownQueueID()); maxKnownQIDSeq > restoreNextQID {
		restoreNextQID = maxKnownQIDSeq
	}
	if maxRestoredQIDSeq > restoreNextQID {
		restoreNextQID = maxRestoredQIDSeq
	}
	p.qidSeq.Restore(restoreNextQID)
	if p.cold != nil {
		if spilledAny {
			if err := p.cold.FlushAndSync(ctx); err != nil {
				return err
			}
			if _, err := p.cold.FlushPendingSST(ctx); err != nil {
				return err
			}
			if err := p.cold.FlushIndex(ctx); err != nil {
				return err
			}
		} else if deletedDirect {
			if err := p.cold.FlushIndex(ctx); err != nil {
				return err
			}
		}
	}
	p.minUncheckpointedWALSeq = 0
	p.dirtyCheckpoint = spilledAny
	if err := p.reconcileColdCountsLocked(ctx, true); err != nil {
		return err
	}
	p.hasCheckpointed = true
	p.needsUncheckpointedPurge = false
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
	if len(p.tracker.fifoPointers) > 0 {
		snap.fifoPointers = make([]ckptFIFOPointer, 0, len(p.tracker.fifoPointers))
		for ptr, expSec := range p.tracker.fifoPointers {
			snap.fifoPointers = append(snap.fifoPointers, ckptFIFOPointer{ptr: ptr, expireAtSec: expSec})
		}
	}
	snap.removedFloorSeq = p.tracker.removedFloorSeq
	if len(p.tracker.removedItems) > 0 {
		snap.removedItems = make([]ckptRemovedItem, 0, len(p.tracker.removedItems))
		for k, ent := range p.tracker.removedItems {
			snap.removedItems = append(snap.removedItems, ckptRemovedItem{
				key:         k,
				enqSeq:      ent.enqSeq,
				removeSeq:   ent.removeSeq,
				removeAtSec: ent.removeAtSec,
			})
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
	if n := len(snap.seenEntries); n > 0 {
		need := n * 20
		base := len(out)
		out = slices.Grow(out, need)[:base+need]
		dst := out[base:]
		for i := range snap.seenEntries {
			ent := &snap.seenEntries[i]
			copy(dst[:16], ent.ItemKey[:])
			binary.BigEndian.PutUint32(dst[16:20], ent.ExpSec)
			dst = dst[20:]
		}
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

	// Encode Single-Cut pendingCut (v4) in deterministic canonical order.
	cut := snap.pendingCut
	dels := slices.Clone(cut.Deletes)
	slices.SortFunc(dels, func(a, b coldstore.DeferredDelete) int {
		if c := cmp.Compare(a.QueueID, b.QueueID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.AtMS, b.AtMS); c != 0 {
			return c
		}
		if c := a.ItemKey.Compare(b.ItemKey); c != 0 {
			return c
		}
		return cmp.Compare(a.EnqueueSeq, b.EnqueueSeq)
	})
	rws := slices.Clone(cut.Rewrites)
	slices.SortFunc(rws, func(a, b coldstore.ColdItem) int {
		if c := cmp.Compare(a.QueueID, b.QueueID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.AtMS, b.AtMS); c != 0 {
			return c
		}
		if c := a.ItemKey.Compare(b.ItemKey); c != 0 {
			return c
		}
		return cmp.Compare(a.EnqueueSeq, b.EnqueueSeq)
	})
	gcs := slices.Clone(cut.GroupCancels)
	slices.SortFunc(gcs, func(a, b coldstore.DeferredGroupCancelEntry) int {
		if c := bytes.Compare(a.GroupID[:], b.GroupID[:]); c != 0 {
			return c
		}
		return cmp.Compare(a.CancelSeq, b.CancelSeq)
	})
	bcs := slices.Clone(cut.BulkCancels)
	slices.SortFunc(bcs, func(a, b coldstore.DeferredCancelEntry) int {
		if c := cmp.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		return cmp.Compare(a.CancelSeq, b.CancelSeq)
	})
	wbcs := slices.Clone(cut.WindowedBulkCancels)
	slices.SortFunc(wbcs, func(a, b coldstore.WindowedBulkCancel) int {
		if c := cmp.Compare(a.QueueID, b.QueueID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.CancelSeq, b.CancelSeq); c != 0 {
			return c
		}
		if c := cmp.Compare(a.StartMS, b.StartMS); c != 0 {
			return c
		}
		return cmp.Compare(a.EndMS, b.EndMS)
	})

	out = binary.BigEndian.AppendUint64(out, cut.CutSeq)
	out = binary.BigEndian.AppendUint64(out, cut.CutGen)
	out = binary.BigEndian.AppendUint32(out, uint32(len(dels)))
	for _, d := range dels {
		out = binary.BigEndian.AppendUint64(out, d.QueueID)
		out = binary.BigEndian.AppendUint64(out, uint64(d.AtMS))
		out = append(out, d.ItemKey[:]...)
		out = binary.BigEndian.AppendUint64(out, d.EnqueueSeq)
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(rws)))
	for _, rw := range rws {
		out = binary.BigEndian.AppendUint64(out, rw.QueueID)
		out = binary.BigEndian.AppendUint64(out, uint64(rw.AtMS))
		out = append(out, rw.ItemKey[:]...)
		out = binary.BigEndian.AppendUint64(out, rw.EnqueueSeq)
		out = binary.BigEndian.AppendUint64(out, rw.WALSeq)
		out = binary.BigEndian.AppendUint16(out, rw.Attempt)
		out = binary.BigEndian.AppendUint16(out, rw.Flags)
		out = binary.BigEndian.AppendUint32(out, rw.EncodedLen)
		out = append(out, rw.GroupID[:]...)
		out = binary.BigEndian.AppendUint64(out, rw.Ref.SegmentID)
		out = binary.BigEndian.AppendUint32(out, rw.Ref.Offset)
		out = binary.BigEndian.AppendUint32(out, rw.Ref.Length)
		out = binary.BigEndian.AppendUint32(out, rw.Ref.CRC32C)
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(gcs)))
	for _, gc := range gcs {
		out = append(out, gc.GroupID[:]...)
		out = binary.BigEndian.AppendUint64(out, gc.CancelSeq)
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(bcs)))
	for _, bc := range bcs {
		out = binary.BigEndian.AppendUint64(out, bc.ID)
		out = binary.BigEndian.AppendUint64(out, bc.CancelSeq)
	}

	// Encode persisted FIFO pointers with idle expiry in deterministic canonical order (v5, A9).
	fifoPtrs := slices.Clone(snap.fifoPointers)
	slices.SortFunc(fifoPtrs, func(a, b ckptFIFOPointer) int {
		var ba, bb [queue.PointerKeyWireLen]byte
		a.ptr.EncodeCanonical(&ba)
		b.ptr.EncodeCanonical(&bb)
		return bytes.Compare(ba[:], bb[:])
	})
	out = binary.BigEndian.AppendUint32(out, uint32(len(fifoPtrs)))
	for _, fp := range fifoPtrs {
		fp.ptr.EncodeCanonical(&ptrBuf)
		out = append(out, ptrBuf[:]...)
		out = binary.BigEndian.AppendUint32(out, fp.expireAtSec)
	}

	// Encode deterministic removedFloorSeq and removedItems (v5, P1-2 parity).
	out = binary.BigEndian.AppendUint64(out, snap.removedFloorSeq)
	remItems := slices.Clone(snap.removedItems)
	slices.SortFunc(remItems, func(a, b ckptRemovedItem) int {
		if a.removeSeq != b.removeSeq {
			return cmp.Compare(a.removeSeq, b.removeSeq)
		}
		if a.enqSeq != b.enqSeq {
			return cmp.Compare(a.enqSeq, b.enqSeq)
		}
		return bytes.Compare(a.key[:], b.key[:])
	})
	out = binary.BigEndian.AppendUint32(out, uint32(len(remItems)))
	for _, ri := range remItems {
		out = append(out, ri.key[:]...)
		out = binary.BigEndian.AppendUint64(out, ri.enqSeq)
		out = binary.BigEndian.AppendUint64(out, ri.removeSeq)
		out = binary.BigEndian.AppendUint32(out, ri.removeAtSec)
	}

	// Encode v6 trailing section: WindowedBulkCancels in pendingCut.
	out = binary.BigEndian.AppendUint32(out, uint32(len(wbcs)))
	for _, wbc := range wbcs {
		out = binary.BigEndian.AppendUint64(out, wbc.QueueID)
		out = binary.BigEndian.AppendUint64(out, wbc.CancelSeq)
		out = binary.BigEndian.AppendUint64(out, uint64(wbc.StartMS))
		out = binary.BigEndian.AppendUint64(out, uint64(wbc.EndMS))
	}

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
	return p.reconcileColdCountsLocked(ctx, p.hasCheckpointed)
}

func (p *Partition) reconcileColdCountsLocked(ctx context.Context, hasCheckpointed bool) error {
	coldFrozen := p.cold != nil && p.cold.IsFrozen()

	// Deduplicate hot+cold overlaps (both hot inProg leases and hot queued
	// items left in coldstore by a prior low-memory restore or crash mid-spill)
	// directly in Pebble BEFORE scanning cold eligibility so ColdCount,
	// ColdMinAtMS, ColdHeadSeq are exact and PendingCutSize() remains 0.
	// Frozen partitions are read-only and were already cleanly checkpointed
	// before entering StateFrozen.
	deletedDirect := false
	inProgSnap := p.inProg.SnapshotAll()
	if !coldFrozen {
		for _, ip := range inProgSnap {
			if !ip.IsCold && ip.QueueID != 0 && ip.EnqueueSeq > 0 {
				ci, found, err := p.cold.LookupExactItemUnfiltered(ctx, ip.QueueID, ip.ItemKey, ip.EnqueueSeq)
				if err != nil {
					return err
				}
				if found {
					if derr := p.cold.DeleteDirectForRestore(ctx, ip.QueueID, ci.AtMS, ip.ItemKey, ip.EnqueueSeq); derr != nil {
						return derr
					}
					deletedDirect = true
				}
			}
		}
	}
	if !coldFrozen && (p.hasAnyColdStoreData() || p.cold.MaxKnownQueueID() > 0) {
		type dupCold struct {
			qid        uint64
			itemKey    queue.ItemKey
			enqueueSeq uint64
		}
		var hotDups []dupCold
		for i := range p.stripes {
			st := &p.stripes[i]
			st.mu.Lock()
			for qid := range st.liveQIDs {
				h, d, ok := st.store.LookupByID(qid)
				if !ok || d.HotLen() == 0 {
					continue
				}
				_ = st.store.ForEachHot(h, func(it desc.HotItem) bool {
					hotDups = append(hotDups, dupCold{
						qid:        qid,
						itemKey:    it.ItemKey,
						enqueueSeq: it.EnqueueSeq,
					})
					return true
				})
			}
			st.mu.Unlock()
		}
		for _, dup := range hotDups {
			ci, found, err := p.cold.LookupExactItemUnfiltered(ctx, dup.qid, dup.itemKey, dup.enqueueSeq)
			if err != nil {
				return err
			}
			if found {
				if derr := p.cold.DeleteDirectForRestore(ctx, dup.qid, ci.AtMS, ci.ItemKey, ci.EnqueueSeq); derr != nil {
					return derr
				}
				deletedDirect = true
			}
		}
	}
	if deletedDirect {
		if err := p.cold.FlushIndex(ctx); err != nil {
			return err
		}
	}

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

	// Subtract actively leased cold items per QueueID since leased cold items
	// stay in coldstore until Ack/Cancel. Verify physical backing 0x7B row
	// existence via LookupExactItemUnfiltered for EVERY IsCold inProg entry
	// (A18 Fix B) so a missing-row lease can never undercount a live sibling's
	// ColdCount (which would cause ConfirmLeaseBatch -> ErrNotFound).
	//
	// Only mark RecoveryPreDeleted = true when the missing-row lease is also
	// provably canceled; an uncanceled missing-row lease stays non-pre-deleted
	// so Scavenge fails closed with ErrMissingColdRow (shard.ErrNeedsCatchup)
	// rather than silently dropping a live job cluster-wide via OpScavenge.
	leasedColdByQID := make(map[uint64]uint32)
	for _, ip := range inProgSnap {
		if !ip.IsCold {
			continue
		}
		isFin := isFinalizeItem(ip.Flags, ip.Pointer, ip.GroupID, ip.ItemKey)
		isProvablyCanceled := !isFin && (p.tracker.isCanceled(ip.ItemKey, ip.GroupID, ip.Pointer.Scope.L4, ip.EnqueueSeq) ||
			p.tracker.isPointerCanceledAt(ip.Pointer, ip.EnqueueSeq) ||
			(ip.QueueID != 0 && p.cold.IsBulkCanceled(ip.QueueID, ip.EnqueueSeq)) ||
			p.tracker.isGroupCanceledAt(ip.GroupID, ip.EnqueueSeq))
		if ip.QueueID == 0 || ip.EnqueueSeq == 0 {
			if isProvablyCanceled {
				p.inProg.Mutate(ip.ItemKey, func(e *InProgEntry) {
					e.RecoveryPreDeleted = true
				})
			}
			continue
		}
		if p.cold.IsBulkCanceled(ip.QueueID, ip.EnqueueSeq) {
			// ScanDueEligibilityAfter already filtered out bulk-canceled rows.
			_, present, err := p.cold.LookupExactItemUnfiltered(ctx, ip.QueueID, ip.ItemKey, ip.EnqueueSeq)
			if err != nil {
				return err
			}
			if !present && isProvablyCanceled {
				p.inProg.Mutate(ip.ItemKey, func(e *InProgEntry) {
					e.RecoveryPreDeleted = true
				})
			}
			continue
		}
		_, present, err := p.cold.LookupExactItemUnfiltered(ctx, ip.QueueID, ip.ItemKey, ip.EnqueueSeq)
		if err != nil {
			return err
		}
		if !present {
			if isProvablyCanceled {
				p.inProg.Mutate(ip.ItemKey, func(e *InProgEntry) {
					e.RecoveryPreDeleted = true
				})
			}
			continue
		}
		leasedColdByQID[ip.QueueID]++
	}

	reconciled := make(map[uint64]struct{})

	// the index still contains canceled rows that GC has not swept, so the count
	// from the index can be too high.  the next checkpoint recounts these
	// pointers.  without the recount an empty pointer reports items forever.
	recount := p.tracker.hasAnyCancels()
	var recountQIDs []uint64

	// Walk all restored live descriptors: update live ColdCount/ColdMinAtMS,
	// and zero stale ColdCount for any pointer absent from coldstore.
	for i := range p.stripes {
		st := &p.stripes[i]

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

			reconciled[qid] = struct{}{}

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
			if recount && netCold > 0 {
				recountQIDs = append(recountQIDs, packQID(i, qid))
			}
			if netCold == 0 && d.CanRelease() && !d.HasFlag(desc.FlagParked) {
				p.dirtyCheckpoint = true
			}
		}
		st.mu.Unlock()
	}

	// Preserve MoveDst-safe deferred purge when no checkpoint has been restored
	// yet AND Pebble has committed/staged checkpoint metadata (AppliedCutSeq > 0
	// or AppliedWALSeq > 0): do NOT purge in Open (in case RestoreFromCheckpoint
	// follows for an imported partition), and instead arm needsUncheckpointedPurge
	// so the first WAL apply purges seq > 0 cleanly. When AppliedCutSeq == 0 and
	// AppliedWALSeq == 0, Open() already ran PurgeAboveSeq(0) immediately.
	if !hasCheckpointed {
		if p.cold.AppliedCutSeq() > 0 || p.cold.StoreMeta().AppliedWALSeq > 0 {
			p.needsUncheckpointedPurge = true
		}
	} else if !coldFrozen {
		purgedOrphans := false
		for qid, a := range byQID {
			if _, ok := reconciled[qid]; ok {
				continue
			}
			nPurged, err := p.purgeColdQIDLocked(ctx, qid, int(a.count)+64)
			if err != nil {
				return err
			}
			if nPurged > 0 {
				purgedOrphans = true
			}
		}
		if purgedOrphans {
			if err := p.cold.FlushIndex(ctx); err != nil {
				return err
			}
		}
	}
	if len(recountQIDs) > 0 {
		p.tracker.markDirtyColdCancelQIDs(recountQIDs)
		p.dirtyCheckpoint = true
	}
	return nil
}

func (p *Partition) purgeColdQIDLocked(ctx context.Context, qid uint64, initLimit int) (int, error) {
	limit := max(initLimit, 64)
	purged := 0
	for {
		items, err := p.cold.ScanDueOrder(ctx, qid, math.MaxInt64, limit)
		if err != nil {
			return purged, err
		}
		for _, ci := range items {
			if derr := p.cold.DeleteDirectForRestore(ctx, qid, ci.AtMS, ci.ItemKey, ci.EnqueueSeq); derr != nil {
				return purged, derr
			}
			purged++
		}
		if len(items) < limit {
			return purged, nil
		}
	}
}

func writeCheckpointFileAtomic(fs sys.FileStore, name string, data []byte) (renamed bool, err error) {
	total := 4 + len(data)
	padded := ((total + coldlog.PageSize - 1) / coldlog.PageSize) * coldlog.PageSize
	buf := make([]byte, padded)
	binary.BigEndian.PutUint32(buf[0:4], uint32(len(data)))
	copy(buf[4:total], data)

	tmp := name + ".tmp"
	f, err := fs.Open(tmp)
	if err != nil {
		return false, err
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return false, err
	}
	if _, err := f.Pwrite(buf, 0); err != nil {
		_ = f.Close()
		return false, err
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	if err := fs.Rename(tmp, name); err != nil {
		return false, err
	}
	return true, fs.SyncDir()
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

const (
	seenSortInsertionThreshold = 48
	seenSortRadixThreshold     = 128
)

var seenSortScratchTiers = [...]struct {
	maxCap int
	pool   sync.Pool
}{
	{maxCap: 4096},
	{maxCap: 16384},
	{maxCap: 65536},
	{maxCap: 262144},
}

func acquireSeenSortScratch(n int) (int, *[]seenRingEntry) {
	for i := range seenSortScratchTiers {
		if n <= seenSortScratchTiers[i].maxCap {
			if p, ok := seenSortScratchTiers[i].pool.Get().(*[]seenRingEntry); ok {
				return i, p
			}
			buf := make([]seenRingEntry, seenSortScratchTiers[i].maxCap)
			return i, &buf
		}
	}
	buf := make([]seenRingEntry, n)
	return -1, &buf
}

func releaseSeenSortScratch(tier int, p *[]seenRingEntry) {
	if tier < 0 || p == nil || cap(*p) < seenSortScratchTiers[tier].maxCap {
		return
	}
	seenSortScratchTiers[tier].pool.Put(p)
}

func compareSeenEntry(a, b seenRingEntry) int {
	if c := cmp.Compare(binary.BigEndian.Uint64(a.ItemKey[:8]), binary.BigEndian.Uint64(b.ItemKey[:8])); c != 0 {
		return c
	}
	return cmp.Compare(binary.BigEndian.Uint64(a.ItemKey[8:]), binary.BigEndian.Uint64(b.ItemKey[8:]))
}

func insertionSortSeenEntries(entries []seenRingEntry, depth int) {
	if len(entries) <= 1 {
		return
	}
	if depth >= 8 {
		prev := binary.BigEndian.Uint64(entries[0].ItemKey[8:])
		for i := 1; i < len(entries); i++ {
			cur := binary.BigEndian.Uint64(entries[i].ItemKey[8:])
			if cur >= prev {
				prev = cur
				continue
			}
			v := entries[i]
			entries[i] = entries[i-1]
			j := i - 2
			for j >= 0 && binary.BigEndian.Uint64(entries[j].ItemKey[8:]) > cur {
				entries[j+1] = entries[j]
				j--
			}
			entries[j+1] = v
		}
		return
	}
	prevHi := binary.BigEndian.Uint64(entries[0].ItemKey[:8])
	for i := 1; i < len(entries); i++ {
		curHi := binary.BigEndian.Uint64(entries[i].ItemKey[:8])
		if curHi > prevHi {
			prevHi = curHi
			continue
		}
		if curHi == prevHi && binary.BigEndian.Uint64(entries[i].ItemKey[8:]) >= binary.BigEndian.Uint64(entries[i-1].ItemKey[8:]) {
			continue
		}
		v := entries[i]
		entries[i] = entries[i-1]
		j := i - 2
		for j >= 0 {
			jh := binary.BigEndian.Uint64(entries[j].ItemKey[:8])
			if jh < curHi || (jh == curHi && binary.BigEndian.Uint64(entries[j].ItemKey[8:]) <= binary.BigEndian.Uint64(v.ItemKey[8:])) {
				break
			}
			entries[j+1] = entries[j]
			j--
		}
		entries[j+1] = v
	}
}

// sortSeenEntries preserves the canonical ascending ItemKey byte order across
// replicas. For slices >= seenSortRadixThreshold it uses an out-of-place
// ping-pong 8-bit MSD radix sort (256 sequential write streams fitting in L1)
// with shared-prefix skipping and inline insertion sort for small buckets.
func sortSeenEntries(entries []seenRingEntry, depth int) {
	if len(entries) <= 1 || depth >= len(queue.ItemKey{}) {
		return
	}
	if depth < 0 {
		depth = 0
	}
	if len(entries) <= seenSortInsertionThreshold {
		insertionSortSeenEntries(entries, depth)
		return
	}
	if len(entries) < seenSortRadixThreshold {
		slices.SortFunc(entries, compareSeenEntry)
		return
	}
	tier, scratchPtr := acquireSeenSortScratch(len(entries))
	defer releaseSeenSortScratch(tier, scratchPtr)
	sortSeenEntriesRadix(entries, (*scratchPtr)[:len(entries)], depth, false)
}

func sortSeenEntriesRadix(src, dst []seenRingEntry, depth int, writeToDst bool) {
	n := len(src)
	if n <= 1 || depth >= len(queue.ItemKey{}) {
		if writeToDst {
			copy(dst, src)
		}
		return
	}
	if n <= seenSortInsertionThreshold {
		if writeToDst {
			copy(dst, src)
			insertionSortSeenEntries(dst, depth)
		} else {
			insertionSortSeenEntries(src, depth)
		}
		return
	}
	if n < seenSortRadixThreshold {
		if writeToDst {
			copy(dst, src)
			slices.SortFunc(dst, compareSeenEntry)
		} else {
			slices.SortFunc(src, compareSeenEntry)
		}
		return
	}

	// Fast shared-prefix skip: avoid redundant scatter passes when all keys
	// share byte `depth`, advancing directly to the first differing byte.
	if src[0].ItemKey[depth] == src[1].ItemKey[depth] {
		firstHi := binary.BigEndian.Uint64(src[0].ItemKey[:8])
		firstLo := binary.BigEndian.Uint64(src[0].ItemKey[8:])
		var diffHi, diffLo uint64
		if depth < 8 {
			shift := uint(56 - depth*8)
			for i := 1; i < n; i++ {
				diffHi |= binary.BigEndian.Uint64(src[i].ItemKey[:8]) ^ firstHi
				if (diffHi >> shift) != 0 {
					break
				}
				diffLo |= binary.BigEndian.Uint64(src[i].ItemKey[8:]) ^ firstLo
			}
			if diffHi == 0 && diffLo == 0 {
				if writeToDst {
					copy(dst, src)
				}
				return
			}
			var firstDiff int
			if diffHi != 0 {
				firstDiff = bits.LeadingZeros64(diffHi) / 8
			} else {
				firstDiff = 8 + bits.LeadingZeros64(diffLo)/8
			}
			if firstDiff > depth {
				depth = firstDiff
			}
		} else {
			shift := uint(56 - (depth-8)*8)
			for i := 1; i < n; i++ {
				diffLo |= binary.BigEndian.Uint64(src[i].ItemKey[8:]) ^ firstLo
				if (diffLo >> shift) != 0 {
					break
				}
			}
			if diffLo == 0 {
				if writeToDst {
					copy(dst, src)
				}
				return
			}
			firstDiff := 8 + bits.LeadingZeros64(diffLo)/8
			if firstDiff > depth {
				depth = firstDiff
			}
		}
	}

	// For medium L1/L2-resident slices (e.g. depth=0 at 10k or depth=1 buckets
	// at 250k..1M), a 10-bit pass (1024 buckets, 2 KB uint16 histogram) reduces
	// average sub-bucket size by 4x so the trailing linear insertion sort runs
	// almost branch-free.
	if n >= 512 && n <= 16384 && depth <= len(queue.ItemKey{})-2 {
		sortSeenEntriesRadix10(src, dst, depth, writeToDst)
		return
	}

	var counts [256]int
	for i := range src {
		counts[src[i].ItemKey[depth]]++
	}
	var offsets [256]int
	sum := 0
	maxCount := 0
	for i, c := range counts {
		offsets[i] = sum
		sum += c
		if c > maxCount {
			maxCount = c
		}
	}
	for i := range src {
		b := src[i].ItemKey[depth]
		dst[offsets[b]] = src[i]
		offsets[b]++
	}

	nextDepth := depth + 1
	nextWriteToDst := !writeToDst
	if maxCount <= 1 || nextDepth >= len(queue.ItemKey{}) {
		if nextWriteToDst {
			copy(src, dst)
		}
		return
	}
	// When every bucket is small, one linear insertion-sort pass over the
	// already-partitioned slice stops naturally at every bucket boundary and
	// eliminates up to 256 per-bucket function calls and loop setups.
	if maxCount <= seenSortInsertionThreshold {
		if nextWriteToDst {
			copy(src, dst)
			insertionSortSeenEntries(src, depth)
		} else {
			insertionSortSeenEntries(dst, depth)
		}
		return
	}

	start := 0
	for _, c := range counts {
		if c == 0 {
			continue
		}
		end := start + c
		if c == 1 {
			if nextWriteToDst {
				src[start] = dst[start]
			}
		} else if c <= seenSortInsertionThreshold {
			if nextWriteToDst {
				copy(src[start:end], dst[start:end])
				insertionSortSeenEntries(src[start:end], nextDepth)
			} else {
				insertionSortSeenEntries(dst[start:end], nextDepth)
			}
		} else {
			sortSeenEntriesRadix(dst[start:end], src[start:end], nextDepth, nextWriteToDst)
		}
		start = end
	}
}

func sortSeenEntriesRadix10(src, dst []seenRingEntry, depth int, writeToDst bool) {
	var counts [1024]uint16
	d1 := depth + 1
	for i := range src {
		k := (uint16(src[i].ItemKey[depth]) << 2) | uint16(src[i].ItemKey[d1]>>6)
		counts[k]++
	}
	var offsets [1024]uint32
	var sum uint32
	var maxCount uint16
	for i, c := range counts {
		offsets[i] = sum
		sum += uint32(c)
		if c > maxCount {
			maxCount = c
		}
	}
	for i := range src {
		k := (uint16(src[i].ItemKey[depth]) << 2) | uint16(src[i].ItemKey[d1]>>6)
		dst[offsets[k]] = src[i]
		offsets[k]++
	}

	nextWriteToDst := !writeToDst
	if maxCount <= 1 {
		if nextWriteToDst {
			copy(src, dst)
		}
		return
	}
	if int(maxCount) <= seenSortInsertionThreshold {
		if nextWriteToDst {
			copy(src, dst)
			insertionSortSeenEntries(src, depth)
		} else {
			insertionSortSeenEntries(dst, depth)
		}
		return
	}

	start := 0
	for _, c16 := range counts {
		c := int(c16)
		if c == 0 {
			continue
		}
		end := start + c
		if c == 1 {
			if nextWriteToDst {
				src[start] = dst[start]
			}
		} else if c <= seenSortInsertionThreshold {
			if nextWriteToDst {
				copy(src[start:end], dst[start:end])
				insertionSortSeenEntries(src[start:end], d1)
			} else {
				insertionSortSeenEntries(dst[start:end], d1)
			}
		} else {
			sortSeenEntriesRadix(dst[start:end], src[start:end], d1, nextWriteToDst)
		}
		start = end
	}
}
