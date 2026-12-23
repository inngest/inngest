package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// qGroupReclaimBeforeHideHook is a test-only hook invoked immediately before
// HideAndScheduleReclaimWithMeta in partOpReclaim. Nil in production.
var qGroupReclaimBeforeHideHook atomic.Pointer[func(partition.PartitionID)]

// computeColdLogSegmentsDigest computes a deterministic digest over all sealed
// coldlog segments (sorted by SegmentID) so followers fail closed if any
// segment is missing or corrupt before acknowledging qPartOpSnapInstall.
func computeColdLogSegmentsDigest(segs []coldlog.SegmentInfo) uint64 {
	sealed := make([]coldlog.SegmentInfo, 0, len(segs))
	for _, s := range segs {
		if s.Sealed {
			sealed = append(sealed, s)
		}
	}
	slices.SortFunc(sealed, func(a, b coldlog.SegmentInfo) int {
		if a.SegmentID < b.SegmentID {
			return -1
		}
		if a.SegmentID > b.SegmentID {
			return 1
		}
		return 0
	})
	h := partgroup.SnapFNVOffset64
	h = partgroup.SnapFNVWriteUint64(h, uint64(len(sealed)))
	for _, s := range sealed {
		h = partgroup.SnapFNVWriteUint64(h, s.SegmentID)
		h = partgroup.SnapFNVWriteUint64(h, s.FileSize)
		h = partgroup.SnapFNVWriteUint32(h, s.FullFileCRC32C)
	}
	if h == 0 {
		h = 1
	}
	return h
}

func computeColdLogManifestDigest(segs []qPartSnapSegMeta) uint64 {
	sorted := make([]qPartSnapSegMeta, len(segs))
	copy(sorted, segs)
	slices.SortFunc(sorted, func(a, b qPartSnapSegMeta) int {
		if a.SegmentID < b.SegmentID {
			return -1
		}
		if a.SegmentID > b.SegmentID {
			return 1
		}
		return 0
	})
	h := partgroup.SnapFNVOffset64
	h = partgroup.SnapFNVWriteUint64(h, uint64(len(sorted)))
	for _, s := range sorted {
		h = partgroup.SnapFNVWriteUint64(h, s.SegmentID)
		h = partgroup.SnapFNVWriteUint64(h, s.FileSize)
		h = partgroup.SnapFNVWriteUint32(h, s.FullFileCRC32C)
	}
	if h == 0 {
		h = 1
	}
	return h
}

// isStaleDataRecord reports whether a WAL data record for (partID, envEpoch,
// lastSeq) is already superseded by durable reclaim tombstones, a higher
// durable epoch, or already-applied durable state in both Pebble and queueengine.
func (g *QueueGroup) isStaleDataRecord(partID partition.PartitionID, envEpoch partition.OwnershipEpoch, lastSeq partition.PartitionSeq) bool {
	rb := g.meta.ReclaimedBelowFor(partID)
	if envEpoch < rb {
		return true
	}
	p := g.partition(partID)
	if p == nil {
		return false
	}
	m := p.poolMeta()
	if m.State == pebblepool.StateDeleted {
		return envEpoch < partition.OwnershipEpoch(m.ReclaimedBelowEpoch)
	}
	if m.ReclaimedBelowEpoch > 0 && envEpoch < partition.OwnershipEpoch(m.ReclaimedBelowEpoch) {
		return true
	}
	engEpoch := partition.OwnershipEpoch(m.OwnershipEpoch)
	pebSeq := partition.PartitionSeq(m.AppliedPartitionSeq)
	// a new record cannot be covered by the index.  avoid waiting for
	// queue apply during follower admission unless replay needs both cuts.
	if lastSeq == 0 || lastSeq > pebSeq || envEpoch > engEpoch {
		return envEpoch < engEpoch
	}
	qv2Seq := p.durableAppliedSeq()
	if envEpoch < engEpoch {
		p.Mu.RLock()
		recovering := p.recovering
		p.Mu.RUnlock()
		// During recovery when Pebble flushed a later freeze/unfreeze epoch bump
		// ahead of queue_v2_checkpoint.bin, still replay uncheckpointed items
		// covered by Pebble so queuev2 restores them.
		if recovering && lastSeq > qv2Seq {
			return false
		}
		return true
	}
	return lastSeq <= qv2Seq
}

// isStaleControlRecord reports whether a WAL control record is already
// superseded by durable reclaim tombstones or a newer durable partition epoch.
func (g *QueueGroup) isStaleControlRecord(partID partition.PartitionID, ctrl partControlOp) bool {
	var meta pebblepool.PartitionMeta
	if p := g.partition(partID); p != nil {
		meta = p.poolMeta()
	}
	return partgroup.IsControlStale(ctrl, g.meta.ReclaimedBelowFor(partID), meta)
}

// validateSnapInstallLocalData checks that this replica holds the required
// durable Pebble snapshot AND coldlog segments matching (SnapEpoch, SnapSeq,
// SnapDigest, ColdLogDigest), failing closed with shard.ErrNeedsCatchup on
// any missing or mismatched local snapshot state.
func (g *QueueGroup) validateSnapInstallLocalData(partID partition.PartitionID, ctrl partControlOp) error {
	p := g.partition(partID)
	var (
		meta         pebblepool.PartitionMeta
		coldDigestFn func() uint64
	)
	hasPart := p != nil && (ctrl.SnapSeq == 0 || p.coldLog != nil)
	if p != nil {
		meta = p.poolMeta()
		if p.coldLog != nil {
			coldDigestFn = func() uint64 {
				p.Mu.RLock()
				got := p.ColdLogDigest
				p.Mu.RUnlock()
				if got == 0 {
					got = computeColdLogSegmentsDigest(p.coldLog.ListSegments())
				}
				return got
			}
		}
	}
	return partgroup.ValidateSnapInstallLocalData(partID, ctrl, hasPart, meta, coldDigestFn)
}

// applyCommittedControlUpTo applies in-memory state transitions for committed
// entries <= upTo so control ops and committedSeq become visible immediately
// on AdvanceCommit before deferred engine apply completes.
func (g *QueueGroup) applyCommittedControlUpTo(upTo uint64) {
	g.meta.ControlApplyMu.Lock()
	defer g.meta.ControlApplyMu.Unlock()

	toApply := g.applyQ.TakeUncommittedEntries(upTo, nil)

	for _, ent := range toApply {
		if ent.skip {
			continue
		}
		if ent.kind != qApplyKindControl {
			if p := g.partition(ent.partID); p != nil && ent.lastPartSeq > 0 {
				p.Mu.Lock()
				if ent.lastPartSeq > p.CommittedSeq {
					p.CommittedSeq = ent.lastPartSeq
				}
				p.Mu.Unlock()
			}
			continue
		}
		g.applyControlToMemory(ent)
	}
}

func (g *QueueGroup) applyControlToMemory(ent queueGroupApplyEntry) {
	// Called from AdvanceCommit while shard.Runtime.stageMu and
	// PartGroupControlApply are held. Must never acquire QueueCommit or
	// perform Pebble/coldlog/WAL I/O; only leaf partition-group locks.
	c := ent.ctrl
	if c.Op == partOpReclaim {
		g.meta.RecordReclaimedBelow(ent.partID, c.ReclaimBelowEpoch)
	}
	p := g.partition(ent.partID)
	if p == nil {
		return
	}
	rb := g.meta.ReclaimedBelowFor(ent.partID)
	cpEp := g.meta.CPActivatedEpochFor(ent.partID)
	changed, didReclaim := p.ApplyControlToMemory(c, ent.lsn, rb, cpEp)
	if !changed {
		return
	}
	switch c.Op {
	case partOpInit:
		g.meta.RecordCPActivatedEpoch(ent.partID, c.Epoch)
	case partOpSnapInstall:
		p.Mu.Lock()
		if c.SnapSeq > p.lastStagedPartSeq {
			p.lastStagedPartSeq = c.SnapSeq
		}
		p.Mu.Unlock()
	case partOpUnfreeze:
		if cpEp >= c.ExpectedEpoch {
			g.meta.RecordCPActivatedEpoch(ent.partID, c.NewEpoch)
		}
	case partOpActivate:
		p.Mu.Lock()
		if c.ExpectedSeq > p.lastStagedPartSeq {
			p.lastStagedPartSeq = c.ExpectedSeq
		}
		p.Mu.Unlock()
	case partOpReclaim:
		if didReclaim {
			p.resetQueueIDPointerCache()
		}
	}
	g.refreshPriorityParts()
}

func (g *QueueGroup) applyControlEntryToEngine(ent queueGroupApplyEntry) error {
	c := ent.ctrl
	if !ent.memCommitted {
		g.meta.ControlApplyMu.Lock()
		g.applyControlToMemory(ent)
		g.meta.ControlApplyMu.Unlock()
	}

	switch c.Op {
	case partOpInit:
		p, err := g.ensurePartition(context.Background(), ent.partID, c.Epoch, true, c.Epoch)
		if errors.Is(err, ErrPartReclaimed) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		if err != nil {
			return err
		}
		meta := p.poolMeta()
		if meta.State == pebblepool.StateDeleted ||
			meta.OwnershipEpoch > uint64(c.Epoch) ||
			(meta.OwnershipEpoch == uint64(c.Epoch) && meta.State == pebblepool.StateFrozen) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta.State = pebblepool.StateActive
		meta.FrozenEpoch = 0
		meta.FrozenAtSeq = 0
		if uint64(c.Epoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.Epoch)
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.applyPoolMeta(meta, ent.lsn); err != nil {
			return err
		}
		g.noteUnflushedControlLSN(ent.lsn)
		if p.qv2 != nil && c.Epoch > p.qv2.OwnershipEpoch() {
			if err := p.qv2.SetOwnershipEpoch(c.Epoch); err != nil {
				return err
			}
		}
		// Persist baseline checkpoint sidecar at ent.lsn so a newly initialized
		// partition created post-WAL-reclamation never clamps recovery LSN to 0.
		p.Mu.RLock()
		needInitCkpt := p.partFS != nil && p.ckptGroupLSN == 0
		initColdDigest := p.ColdLogDigest
		p.Mu.RUnlock()
		if needInitCkpt {
			if _, err := p.writeCkptMeta(ent.lsn, partition.PartitionSeq(meta.AppliedPartitionSeq), initColdDigest, false, false); err != nil {
				return err
			}
			p.Mu.Lock()
			if ent.lsn > p.ckptGroupLSN {
				p.ckptGroupLSN = ent.lsn
			}
			p.Mu.Unlock()
		}
		return nil

	case partOpSnapInstall:
		if g.isStaleControlRecord(ent.partID, c) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		if err := g.validateSnapInstallLocalData(ent.partID, c); err != nil {
			return err
		}
		var (
			p   *queueGroupPartition
			err error
		)
		if c.SnapSeq > 0 {
			p = g.partition(ent.partID)
		} else {
			p, err = g.ensurePartition(context.Background(), ent.partID, c.SnapEpoch, false, 0)
			if errors.Is(err, ErrPartReclaimed) {
				return g.setDBGroupAppliedLSN(ent.lsn)
			}
			if err != nil {
				return err
			}
		}
		meta := p.poolMeta()
		if partgroup.IsControlStale(c, g.meta.ReclaimedBelowFor(ent.partID), meta) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta.State = pebblepool.StateStaging
		if uint64(c.SnapEpoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.SnapEpoch)
		}
		if uint64(c.SnapSeq) > meta.AppliedPartitionSeq {
			meta.AppliedPartitionSeq = uint64(c.SnapSeq)
		}
		if c.TargetGen > meta.StagingTargetGen {
			meta.StagingTargetGen = c.TargetGen
		}
		if c.SnapDigest != 0 {
			meta.SnapDigest = c.SnapDigest
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.applyPoolMeta(meta, ent.lsn); err != nil {
			return err
		}
		g.noteUnflushedControlLSN(ent.lsn)
		if p.qv2 != nil && c.SnapEpoch > p.qv2.OwnershipEpoch() {
			if err := p.qv2.SetOwnershipEpoch(c.SnapEpoch); err != nil {
				return err
			}
		}
		p.Mu.Lock()
		if c.SnapSeq > p.appliedPartSeq {
			p.appliedPartSeq = c.SnapSeq
		}
		if c.SnapSeq > p.ckptPartSeq {
			p.ckptPartSeq = c.SnapSeq
		}
		if ent.lsn > p.ckptGroupLSN {
			p.ckptGroupLSN = ent.lsn
		}
		if ent.lsn > p.lastAppliedGroupLSN {
			p.lastAppliedGroupLSN = ent.lsn
		}
		if c.ColdLogDigest != 0 {
			p.ColdLogDigest = c.ColdLogDigest
		}
		clDigest := p.ColdLogDigest
		p.Mu.Unlock()
		if p.partFS != nil {
			if _, err := p.writeCkptMeta(ent.lsn, c.SnapSeq, clDigest, false, true); err != nil {
				return err
			}
		}
		return nil

	case partOpFreeze:
		p := g.partition(ent.partID)
		if p == nil {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta := p.poolMeta()
		if meta.State == pebblepool.StateDeleted || meta.OwnershipEpoch != uint64(c.FrozenEpoch) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		if p.qv2 != nil && meta.State != pebblepool.StateFrozen {
			p.qv2.PauseReclaim()
			defer p.qv2.ResumeReclaim()
			if _, err := p.qv2.Checkpoint(context.Background()); err != nil {
				return err
			}
		}
		meta.State = pebblepool.StateFrozen
		meta.FrozenEpoch = uint64(c.FrozenEpoch)
		meta.FrozenAtSeq = uint64(c.FrozenAtSeq)
		meta.AppliedGroupLSN = ent.lsn
		if err := p.applyPoolMeta(meta, ent.lsn); err != nil {
			return err
		}
		g.noteUnflushedControlLSN(ent.lsn)
		p.clearClaimReplay()
		g.evictPartitionFromReadyHubDirect(ent.partID, p)
		return nil

	case partOpUnfreeze:
		p := g.partition(ent.partID)
		if p == nil {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta := p.poolMeta()
		if meta.State == pebblepool.StateDeleted || meta.OwnershipEpoch >= uint64(c.NewEpoch) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		if p.qv2 != nil && p.qv2.AppliedSeq() > p.qv2.CheckpointSeq() {
			if _, err := p.qv2.Checkpoint(context.Background()); err != nil {
				return err
			}
		}
		meta.State = pebblepool.StateActive
		meta.FrozenEpoch = 0
		meta.FrozenAtSeq = 0
		if uint64(c.NewEpoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.NewEpoch)
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.applyPoolMeta(meta, ent.lsn); err != nil {
			return err
		}
		g.noteUnflushedControlLSN(ent.lsn)
		if p.qv2 != nil && c.NewEpoch > p.qv2.OwnershipEpoch() {
			if err := p.qv2.SetOwnershipEpoch(c.NewEpoch); err != nil {
				return err
			}
		}
		return nil

	case partOpActivate:
		if g.isStaleControlRecord(ent.partID, c) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		var (
			p   *queueGroupPartition
			err error
		)
		if c.ExpectedSeq > 0 {
			p = g.partition(ent.partID)
			if p == nil {
				return fmt.Errorf("%w: missing queue partition %d for activate expectedSeq=%d",
					shard.ErrNeedsCatchup, ent.partID, c.ExpectedSeq)
			}
		} else {
			p, err = g.ensurePartition(context.Background(), ent.partID, c.Epoch, true, 0)
			if errors.Is(err, ErrPartReclaimed) {
				return g.setDBGroupAppliedLSN(ent.lsn)
			}
			if err != nil {
				return err
			}
		}
		meta := p.poolMeta()
		if meta.State == pebblepool.StateDeleted ||
			meta.OwnershipEpoch > uint64(c.Epoch) ||
			(meta.OwnershipEpoch == uint64(c.Epoch) && meta.State == pebblepool.StateFrozen) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		if c.ExpectedSeq > 0 && meta.AppliedPartitionSeq < uint64(c.ExpectedSeq) {
			return fmt.Errorf("%w: queue partition %d applied seq %d < activate expected seq %d",
				shard.ErrNeedsCatchup, ent.partID, meta.AppliedPartitionSeq, c.ExpectedSeq)
		}
		if p.qv2 != nil && p.qv2.AppliedSeq() > p.qv2.CheckpointSeq() {
			if _, err := p.qv2.Checkpoint(context.Background()); err != nil {
				return err
			}
		}
		meta.State = pebblepool.StateActive
		meta.FrozenEpoch = 0
		meta.FrozenAtSeq = 0
		if uint64(c.Epoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.Epoch)
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.applyPoolMeta(meta, ent.lsn); err != nil {
			return err
		}
		g.noteUnflushedControlLSN(ent.lsn)
		if p.qv2 != nil && c.Epoch > p.qv2.OwnershipEpoch() {
			if err := p.qv2.SetOwnershipEpoch(c.Epoch); err != nil {
				return err
			}
		}
		if c.ExpectedSeq == 0 {
			p.Mu.RLock()
			needActCkpt := p.partFS != nil && p.ckptGroupLSN == 0
			actColdDigest := p.ColdLogDigest
			p.Mu.RUnlock()
			if needActCkpt {
				if _, err := p.writeCkptMeta(ent.lsn, 0, actColdDigest, false, false); err != nil {
					return err
				}
				p.Mu.Lock()
				if ent.lsn > p.ckptGroupLSN {
					p.ckptGroupLSN = ent.lsn
				}
				p.Mu.Unlock()
			}
		}
		return nil

	case partOpReclaim:
		g.meta.RecordReclaimedBelow(ent.partID, c.ReclaimBelowEpoch)
		g.noteUnflushedControlLSN(ent.lsn)

		// Detach any active migration read/install sessions for ent.partID on
		// both Primary and Followers so movePins and staging handles never leak.
		g.partMig.CloseReadsBelowEpoch(ent.partID, c.ReclaimBelowEpoch)
		g.partMig.ClearInstallsBelowEpoch(ent.partID, c.ReclaimBelowEpoch)

		p := g.partition(ent.partID)
		if p != nil {
			engEpoch := partition.OwnershipEpoch(p.poolMeta().OwnershipEpoch)
			p.Mu.RLock()
			memEpoch := p.LocalEpoch
			p.Mu.RUnlock()
			if engEpoch < c.ReclaimBelowEpoch && memEpoch < c.ReclaimBelowEpoch {
				// Evict all ReadyHub entries and clear replay cache for this
				// reclaimed partition before closing p.qv2 (off p.mu/g.mu).
				p.clearClaimReplay()
				g.evictPartitionFromReadyHubDirect(ent.partID, p)
				p.signalWake()

				p.outboxMu.Lock()
				p.outboxStaging = nil
				p.outboxMu.Unlock()
				p.clearStagedItemKeys()

				// Close p.qv2 and p.coldStore without nil-ing shared struct
				// pointers so no background ingest/checkpoint mutates the pool
				// handle while HideAndScheduleReclaimWithMeta persists
				// StateDeleted. Keep p in g.partitions with p.retired==false
				// until StateDeleted is durable on disk: an overlapping
				// checkpointAllPartitions pass that flushed Pebble before
				// HideAndScheduleReclaimWithMeta will still raise p's
				// qgroup_ckpt.bin via raiseCkptMeta, preventing a false WAL
				// gap if power fails before StateDeleted reaches disk.
				if p.qv2 != nil {
					_ = p.qv2.Close()
				}
				if p.coldStore != nil {
					_ = p.coldStore.Close()
				}

				if hook := qGroupReclaimBeforeHideHook.Load(); hook != nil && *hook != nil {
					(*hook)(ent.partID)
				}

				var hideErr error
				if p.pebbleHandle != nil {
					hideErr = p.pebbleHandle.HideAndScheduleReclaimWithMeta(context.Background(), uint64(c.ReclaimBelowEpoch), ent.lsn)
				} else if p.memHandle != nil {
					hideErr = p.memHandle.HideAndScheduleReclaimWithMeta(context.Background(), uint64(c.ReclaimBelowEpoch), ent.lsn)
					if hideErr == nil && g.metaFS != nil {
						hideErr = g.persistMemGroupSnap(context.Background(), ent.lsn)
					}
				}
				if hideErr != nil && !errors.Is(hideErr, pebblepool.ErrPartitionDeleted) {
					return hideErr
				}

				// StateDeleted is now durable on disk; atomically detach p from
				// g.partitions and register removingPartDirs[ent.partID] so no
				// concurrent ensurePartition can open part-<id>/ between detaching
				// p and closeOrDeferReclaimedColdLog finishing cleanup.
				func() {
					var reclaimDirDoneCh chan struct{}
					g.meta.Mu.Lock()
					if g.meta.Partitions[ent.partID] == p {
						delete(g.meta.Partitions, ent.partID)
						g.refreshPriorityPartsLocked()
					}
					if g.meta.Partitions[ent.partID] == nil && g.openingParts[ent.partID] == 0 && g.removingPartDirs[ent.partID] == nil {
						reclaimDirDoneCh = make(chan struct{})
						if g.removingPartDirs == nil {
							g.removingPartDirs = make(map[partition.PartitionID]chan struct{})
						}
						g.removingPartDirs[ent.partID] = reclaimDirDoneCh
					}
					g.meta.Mu.Unlock()
					if reclaimDirDoneCh != nil {
						defer func() {
							g.meta.Mu.Lock()
							if g.removingPartDirs[ent.partID] == reclaimDirDoneCh {
								delete(g.removingPartDirs, ent.partID)
							}
							g.meta.Mu.Unlock()
							close(reclaimDirDoneCh)
						}()
					}

					// Never block applyUpTo on waitInFlightWrites(); ReclaimPartition
					// drains in-flight writers before staging qPartOpReclaim, and
					// p.retired + concurrency-safe Close() handle any stragglers.
					p.Retired.Store(true)
					p.signalWake()

					// Drain any concurrent raiseCkptMeta / writeCkptMeta call before
					// closeOrDeferReclaimedColdLog removes the partition directory.
					p.ckptFileMu.Lock()
					p.ckptFileMu.Unlock()

					// Re-detach read sessions strictly after removing p from
					// g.partitions and setting p.retired so any concurrent Phase 3
					// registration racing ahead of retired is closed cleanly.
					g.partMig.CloseReadsBelowEpoch(ent.partID, c.ReclaimBelowEpoch)

					if p.pebbleHandle != nil {
						_ = p.pebbleHandle.Close()
					} else if p.memHandle != nil {
						_ = p.memHandle.Close()
					}
					// Defer closing p.coldLog and removing its directory if any group
					// catchup snapshot pin still references p.coldLog.
					g.closeOrDeferReclaimedColdLog(ent.partID, p.coldLog, reclaimDirDoneCh != nil)
				}()
				return nil
			}
		}
		// Record durable tombstone even if partition was already absent.
		if g.pebbleDB != nil {
			if err := g.pebbleDB.RecordPartitionTombstone(context.Background(), g.groupID, ent.partID, uint64(c.ReclaimBelowEpoch)); err != nil {
				return err
			}
		} else if g.memDB != nil {
			if err := g.memDB.RecordPartitionTombstone(context.Background(), g.groupID, ent.partID, uint64(c.ReclaimBelowEpoch)); err != nil {
				return err
			}
		}
		return g.setDBGroupAppliedLSN(ent.lsn)

	default:
		return fmt.Errorf("%w: unknown queue partition control op %d", ErrInvalidMessage, c.Op)
	}
}

func (g *QueueGroup) stageAndCommitControlOp(
	ctx context.Context,
	partID partition.PartitionID,
	envEpoch partition.OwnershipEpoch,
	curPartSeq partition.PartitionSeq,
	op partControlOp,
) (uint64, uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, contextCauseOrErr(ctx)
	}
	if g.rt.Closed() {
		return 0, 0, engine.ErrEngineClosed
	}
	if g.rt.Wiping() {
		return 0, 0, fmt.Errorf("%w: %w", engine.ErrFenced, shard.ErrFenced)
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return 0, 0, err
	}

	raw, err := partgroup.EncodeControlEnvelope(partID, envEpoch, curPartSeq, op, true)
	if err != nil {
		return 0, 0, err
	}

	var st shard.Staged
	err = g.rt.WithEngine(func(shard.Engine) error {
		g.meta.StageOrderMu.Lock()
		defer g.meta.StageOrderMu.Unlock()

		var stageErr error
		st, stageErr = g.stageWithApplyHook(raw, true, func(id shard.RecordID, _ uint64) error {
			g.enqueueApplyEntry(queueGroupApplyEntry{
				lsn:    id.LSN,
				partID: partID,
				kind:   qApplyKindControl,
				ctrl:   op,
			})
			return nil
		})
		return stageErr
	})
	if err != nil {
		return 0, 0, mapQueueGroupErr(err)
	}

	if err := g.rt.Finish(ctx, st); err != nil {
		return st.ID.LSN, st.ResetGen, mapQueueGroupErr(err)
	}
	g.applyCommittedControlUpTo(st.ID.LSN)

	// Epoch bumps on queueengine.Partition happen in strict GroupLSN order inside
	// applyControlEntryToEngine (never prematurely ahead of unapplied deferred
	// entries).
	if !g.deferEngineApply {
		if err := g.PersistAndApplyCommitted(); err != nil {
			return st.ID.LSN, st.ResetGen, fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
		}
	}
	return st.ID.LSN, st.ResetGen, nil
}

// InitPartition replicates and quorum-commits partOpInit for partID at epoch.
func (g *QueueGroup) InitPartition(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch) error {
	if !partID.Valid() {
		return partition.ErrInvalidPartitionID
	}
	if !epoch.Valid() {
		return partition.ErrInvalidOwnershipEpoch
	}
	migMu := g.meta.MigMuFor(partID)
	migMu.Lock()
	defer migMu.Unlock()

	var curSeq partition.PartitionSeq
	if err := g.rt.WithEnginePinned(false, func(shard.Engine) error {
		p, err := g.ensurePartition(ctx, partID, epoch, false, 0)
		if err != nil {
			return err
		}
		curSeq = p.currentLastSeq()
		return nil
	}); err != nil {
		return err
	}
	_, _, err := g.stageAndCommitControlOp(ctx, partID, epoch, curSeq, partControlOp{
		Op:    partOpInit,
		Epoch: epoch,
	})
	return err
}

// FreezePartition validates ExpectedEpoch == localEpoch, immediately blocks new
// client writes and linearizable reads, drains in-flight writes, flushes and
// checkpoints the partition so FrozenAtSeq is durable, and replicates and
// quorum-commits partOpFreeze.
func (g *QueueGroup) FreezePartition(ctx context.Context, req PartFreezeReq) (PartFreezeResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartFreezeResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartFreezeResp{}, partition.ErrInvalidPartitionID
	}
	if !req.ExpectedEpoch.Valid() {
		return PartFreezeResp{}, partition.ErrInvalidOwnershipEpoch
	}
	if g.rt.Closed() {
		return PartFreezeResp{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() {
		return PartFreezeResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartFreezeResp{}, err
	}

	migMu := g.meta.MigMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartFreezeResp{}, ErrPartNotFound
	}

	alreadyFrozen, seq, drainCh, err := part.BeginFreeze(req.ExpectedEpoch)
	if err != nil {
		return PartFreezeResp{}, err
	}
	if alreadyFrozen {
		return PartFreezeResp{FrozenAtSeq: seq, Committed: true}, nil
	}

	// Evict frozen partition's pointers from ReadyHub, clear its replay cache,
	// exclude it from lock-free priority resolution, and wake any parked
	// ClaimWork callers immediately so they observe ErrPartFrozen.
	g.refreshPriorityParts()
	part.clearClaimReplay()
	g.evictPartitionFromReadyHub(req.PartitionID, part)

	keepFenced := false
	var stagedLSN, stageResetGen uint64
	defer func() {
		var cleared bool
		if stagedLSN > 0 && keepFenced {
			if hook := g.beforeControlRollbackHook.Load(); hook != nil {
				(*hook)()
			}
			// Lock order: PartGroupApplyQ [26] -> PartGroupPartMu [29].
			g.applyQ.Lock()
			if g.rt.ResetGen() != stageResetGen && !g.applyQ.HasPendingControlOpLocked(req.PartitionID, partOpFreeze) {
				keepFenced = false
			}
			cleared = part.RollbackFreeze(keepFenced, req.ExpectedEpoch)
			g.applyQ.Unlock()
		} else {
			cleared = part.RollbackFreeze(keepFenced, req.ExpectedEpoch)
		}
		if cleared {
			g.refreshPriorityParts()
		}
	}()

	if drainCh != nil {
		select {
		case <-drainCh:
		case <-ctx.Done():
			return PartFreezeResp{}, contextCauseOrErr(ctx)
		}
	}

	alreadyFrozen, seq, err = part.RecheckAfterFreezeDrain(req.ExpectedEpoch)
	if err != nil {
		return PartFreezeResp{}, err
	}
	if alreadyFrozen {
		return PartFreezeResp{FrozenAtSeq: seq, Committed: true}, nil
	}

	// Drain any committed deferred applies and checkpoint partition durably
	// inside WithEngine so FrozenAtSeq and all coldlog/pebblepool state are
	// durable and fenced against concurrent Close or WipeForInstall.
	if err := g.FlushPendingReplicatedContext(ctx); err != nil {
		return PartFreezeResp{}, err
	}
	if err := g.rt.WithEngine(func(shard.Engine) error {
		if part.Retired.Load() {
			return engine.ErrFenced
		}
		g.meta.SnapImportMu.RLock()
		defer g.meta.SnapImportMu.RUnlock()
		if part.Retired.Load() {
			return engine.ErrFenced
		}
		if part.qv2 != nil {
			var cerr error
			func() {
				part.gcMu.Lock()
				defer part.gcMu.Unlock()
				if part.Retired.Load() || part.qv2 == nil {
					cerr = engine.ErrFenced
					return
				}
				_, cerr = part.qv2.Checkpoint(ctx)
			}()
			if cerr != nil {
				return cerr
			}
		}
		if _, ferr := g.flushDBContext(ctx); ferr != nil {
			return ferr
		}
		return nil
	}); err != nil {
		return PartFreezeResp{}, mapQueueGroupErr(err)
	}

	frozenAtSeq := part.currentLastSeq()
	keepFenced = true
	stagedLSN, stageResetGen, err = g.stageAndCommitControlOp(ctx, req.PartitionID, req.ExpectedEpoch, frozenAtSeq, partControlOp{
		Op:          partOpFreeze,
		FrozenEpoch: req.ExpectedEpoch,
		FrozenAtSeq: frozenAtSeq,
	})
	if err != nil {
		if stagedLSN == 0 && !errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			keepFenced = false
		}
		return PartFreezeResp{}, err
	}
	keepFenced = false

	part.Mu.RLock()
	reclaimed := part.Reclaimed
	frozen := part.Frozen
	frozenEp := part.FrozenEpoch
	committedSeq := part.FrozenAtSeq
	part.Mu.RUnlock()
	if reclaimed {
		return PartFreezeResp{}, ErrPartReclaimed
	}
	if !frozen || frozenEp != req.ExpectedEpoch {
		return PartFreezeResp{}, ErrPartStaleEpoch
	}

	return PartFreezeResp{
		FrozenAtSeq: committedSeq,
		Committed:   true,
	}, nil
}

// PartitionStatus reports this group's local durable migration and ownership
// status for req.PartitionID.
func (g *QueueGroup) PartitionStatus(_ context.Context, req PartStatusReq) (PartStatusResp, error) {
	if !req.PartitionID.Valid() {
		return PartStatusResp{}, partition.ErrInvalidPartitionID
	}
	if g.rt.Closed() {
		return PartStatusResp{}, engine.ErrEngineClosed
	}

	part := g.partition(req.PartitionID)
	if part == nil {
		if g.meta.ReclaimedBelowFor(req.PartitionID).Valid() {
			return PartStatusResp{Reclaimed: true}, nil
		}
		return PartStatusResp{}, ErrPartNotFound
	}
	part.Mu.RLock()
	appliedSeq := part.appliedPartSeq
	part.Mu.RUnlock()
	return part.Status(appliedSeq), nil
}

// FetchPartitionTail reads strictly committed (<= rt.CommittedLSN())
// RecPartitionBatch data records (queue ops and outbox ops) for req.PartitionID
// with FirstSeq > req.AfterSeq from the group WAL.
func (g *QueueGroup) FetchPartitionTail(ctx context.Context, req PartTailFetchReq) (PartTailFetchResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartTailFetchResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartTailFetchResp{}, partition.ErrInvalidPartitionID
	}
	if !req.OwnershipEpoch.Valid() {
		return PartTailFetchResp{}, partition.ErrInvalidOwnershipEpoch
	}
	if g.rt.Closed() {
		return PartTailFetchResp{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() {
		return PartTailFetchResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartTailFetchResp{}, err
	}

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartTailFetchResp{}, ErrPartNotFound
	}
	part.Mu.RLock()
	if part.Reclaimed || part.ReclaimFencing {
		part.Mu.RUnlock()
		return PartTailFetchResp{}, ErrPartReclaimed
	}
	localEpoch := part.LocalEpoch
	frozen := part.Frozen
	frozenAtSeq := part.FrozenAtSeq
	committedSeq := part.CommittedSeq
	part.Mu.RUnlock()

	if err := partgroup.MapEpochErr(partition.ValidateOwner(req.OwnershipEpoch, localEpoch)); err != nil {
		return PartTailFetchResp{}, err
	}

	if req.AfterSeq >= committedSeq {
		return PartTailFetchResp{
			CommittedSeq: committedSeq,
			Frozen:       frozen,
			FrozenAtSeq:  frozenAtSeq,
		}, nil
	}

	committedLSN := g.rt.CommittedLSN()
	if g.wal == nil || committedLSN == 0 {
		return PartTailFetchResp{}, ErrNeedCatchup
	}

	fromLSN := g.wal.ShardMinRetainedLSN(g.groupID)
	if fromLSN == 0 {
		fromLSN = 1
	}
	if fromLSN > committedLSN {
		return PartTailFetchResp{}, ErrNeedCatchup
	}

	maxBytes := int(req.MaxBytes)
	if maxBytes <= 0 {
		maxBytes = defaultPartTailFetchBytes
	}

	var (
		batches      []PartTailBatch
		usedBytes    int
		expectedSeq  = req.AfterSeq + 1
		lastBatchSeq partition.PartitionSeq
	)

	reclaimedBelow := g.meta.ReclaimedBelowFor(req.PartitionID)
	err := g.wal.ReplayShardRangeContext(ctx, g.groupID, fromLSN, committedLSN, wal.ReplayLimits{}, func(rec wal.Record) error {
		if rec.Type != wal.RecPartitionBatch || rec.LSN > committedLSN {
			return nil
		}
		env, decErr := partition.DecodeEnvelope(rec.Payload, true)
		if decErr != nil {
			return decErr
		}
		if env.PartitionID != req.PartitionID || partgroup.IsControlPayload(env.Payload) {
			return nil
		}
		if env.OwnershipEpoch < reclaimedBelow || env.OwnershipEpoch > req.OwnershipEpoch {
			return nil
		}
		lastSeq, seqErr := env.LastSeq()
		if seqErr != nil {
			return seqErr
		}
		if lastSeq <= req.AfterSeq {
			return nil
		}
		if env.FirstSeq > expectedSeq {
			return errTailGapNeedCatchup
		}
		if env.FirstSeq < expectedSeq {
			return fmt.Errorf("%w: overlapping batch first=%d want=%d", ErrPartSeqGap, env.FirstSeq, expectedSeq)
		}
		if len(batches) > 0 && usedBytes+len(env.Payload) > maxBytes {
			return errTailBudgetReached
		}
		batches = append(batches, PartTailBatch{
			FirstSeq:   env.FirstSeq,
			BatchCount: env.BatchCount,
			Payload:    bytes.Clone(env.Payload),
		})
		usedBytes += len(env.Payload)
		expectedSeq = lastSeq + 1
		if lastSeq > lastBatchSeq {
			lastBatchSeq = lastSeq
		}
		return nil
	})
	if errors.Is(err, errTailBudgetReached) {
		err = nil
	}
	if errors.Is(err, errTailGapNeedCatchup) {
		return PartTailFetchResp{}, ErrNeedCatchup
	}
	if err != nil {
		return PartTailFetchResp{}, err
	}
	if len(batches) == 0 && req.AfterSeq < committedSeq {
		return PartTailFetchResp{}, ErrNeedCatchup
	}
	if lastBatchSeq > committedSeq {
		committedSeq = lastBatchSeq
	}

	return PartTailFetchResp{
		Batches:      batches,
		CommittedSeq: committedSeq,
		Frozen:       frozen,
		FrozenAtSeq:  frozenAtSeq,
	}, nil
}

// InstallPartitionTail validates contiguous FirstSeq on req.Batches, re-wraps
// each payload into a fresh RecPartitionBatch for the destination group WAL
// preserving original PartitionSeq, and waits for PacificA quorum commit.
func (g *QueueGroup) InstallPartitionTail(ctx context.Context, req PartTailInstallReq) (PartTailInstallResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartTailInstallResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartTailInstallResp{}, partition.ErrInvalidPartitionID
	}
	if !req.ExpectedEpoch.Valid() {
		return PartTailInstallResp{}, partition.ErrInvalidOwnershipEpoch
	}
	if g.rt.Closed() {
		return PartTailInstallResp{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() {
		return PartTailInstallResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartTailInstallResp{}, err
	}

	migMu := g.meta.MigMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartTailInstallResp{}, ErrPartNotFound
	}
	part.Mu.RLock()
	if part.Reclaimed || part.ReclaimFencing {
		part.Mu.RUnlock()
		return PartTailInstallResp{}, ErrPartReclaimed
	}
	if part.Active ||
		part.Frozen ||
		part.FreezeFencing ||
		(part.LocalEpoch.Valid() && part.CPActivatedEpoch >= part.LocalEpoch) {
		part.Mu.RUnlock()
		return PartTailInstallResp{}, ErrPartStaleEpoch
	}
	if !part.SnapInstalled {
		part.Mu.RUnlock()
		return PartTailInstallResp{}, ErrNeedCatchup
	}
	if part.SnapEpoch != req.ExpectedEpoch {
		part.Mu.RUnlock()
		return PartTailInstallResp{}, ErrPartStaleEpoch
	}
	localEpoch := part.LocalEpoch
	part.Mu.RUnlock()
	if req.ExpectedEpoch < g.meta.CPKnownEpochFor(req.PartitionID) {
		return PartTailInstallResp{}, ErrPartStaleEpoch
	}
	if g.meta.CPActivatedEpochFor(req.PartitionID) >= req.ExpectedEpoch {
		return PartTailInstallResp{}, ErrPartStaleEpoch
	}
	if err := partgroup.MapEpochErr(partition.ValidateOwner(req.ExpectedEpoch, localEpoch)); err != nil {
		return PartTailInstallResp{}, err
	}
	if req.TargetGen > 0 {
		curGen := g.effectiveStagingGen(req.PartitionID, part)
		if curGen > 0 && req.TargetGen < curGen {
			return PartTailInstallResp{}, ErrPartStaleEpoch
		}
		if req.TargetGen > curGen {
			g.advanceStagingGen(req.PartitionID, part, req.TargetGen, true)
		}
	}

	const tailInstallPipelineWindow = 128

	finishWindow := func(window []shard.Staged) error {
		if len(window) == 0 {
			return nil
		}
		var (
			firstErr error
			maxLSN   uint64
		)
		if len(window) == 1 {
			if err := g.rt.Finish(ctx, window[0]); err != nil {
				return mapQueueGroupErr(err)
			}
			maxLSN = window[0].ID.LSN
		} else {
			var (
				wg    sync.WaitGroup
				errMu sync.Mutex
			)
			wg.Add(len(window))
			for _, st := range window {
				s := st
				go func() {
					defer wg.Done()
					if fErr := g.rt.Finish(ctx, s); fErr != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = mapQueueGroupErr(fErr)
						}
						errMu.Unlock()
					}
				}()
			}
			wg.Wait()
			if firstErr != nil {
				return firstErr
			}
			maxLSN = window[len(window)-1].ID.LSN
		}
		g.applyCommittedControlUpTo(maxLSN)
		if !g.deferEngineApply {
			if err := g.PersistAndApplyCommitted(); err != nil {
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
			}
		}
		return nil
	}

	window := make([]shard.Staged, 0, min(len(req.Batches), tailInstallPipelineWindow))
	defer func() {
		if len(window) > 0 {
			_ = finishWindow(window)
		}
	}()

	var maxWantSeq partition.PartitionSeq
	for _, b := range req.Batches {
		if err := ctx.Err(); err != nil {
			return PartTailInstallResp{}, contextCauseOrErr(ctx)
		}
		if len(b.Payload) == 0 || partgroup.IsControlPayload(b.Payload) {
			return PartTailInstallResp{}, fmt.Errorf("%w: invalid tail batch payload", ErrInvalidMessage)
		}
		lastSeq, err := b.LastSeq()
		if err != nil {
			return PartTailInstallResp{}, err
		}
		if lastSeq > maxWantSeq {
			maxWantSeq = lastSeq
		}
		curSeq := part.currentLastSeq()
		if lastSeq <= curSeq {
			continue
		}
		if err := partition.ValidateContiguousNextSeq(curSeq, b.FirstSeq); err != nil {
			return PartTailInstallResp{}, fmt.Errorf("%w: tail batch first=%d after %d", ErrPartSeqGap, b.FirstSeq, curSeq)
		}

		env := partition.MutationEnvelope{
			PartitionID:    req.PartitionID,
			OwnershipEpoch: req.ExpectedEpoch,
			FirstSeq:       b.FirstSeq,
			BatchCount:     b.BatchCount,
			Payload:        b.Payload,
		}
		kind := qApplyKindQueue
		var obBatch outboxBatchPayload
		if isQueuePartOutboxPayload(b.Payload) {
			kind = qApplyKindOutbox
			obBatch, err = decodeOutboxBatchPayload(b.Payload)
			if err != nil {
				return PartTailInstallResp{}, err
			}
			if len(obBatch.queueBytes) > 0 {
				qCheck := env
				qCheck.Payload = obBatch.queueBytes
				if _, derr := queueengine.DecodeEnvelopeOps(qCheck); derr != nil {
					return PartTailInstallResp{}, fmt.Errorf("%w: %w", ErrInvalidMessage, derr)
				}
			}
		} else {
			if _, derr := queueengine.DecodeEnvelopeOps(env); derr != nil {
				return PartTailInstallResp{}, fmt.Errorf("%w: %w", ErrInvalidMessage, derr)
			}
		}
		encoded, err := partition.EncodeEnvelope(env)
		if err != nil {
			return PartTailInstallResp{}, err
		}

		var st shard.Staged
		err = g.rt.WithEngine(func(shard.Engine) error {
			if part.Retired.Load() {
				return engine.ErrFenced
			}
			g.meta.StageOrderMu.Lock()
			defer g.meta.StageOrderMu.Unlock()

			var (
				stageErr error
				flushErr error
			)
			st, stageErr = g.stageWithApplyHook(encoded, false, func(id shard.RecordID, resetGen uint64) error {
				envCopy := env
				envCopy.GroupLSN = partition.GroupLSN(id.LSN)

				if kind == qApplyKindOutbox && len(obBatch.pebbleOps) > 0 {
					part.outboxMu.Lock()
					if part.outboxStaging != nil {
						ov := part.outboxStaging.BeginRecord(id.LSN, nil)
						if rerr := applyOutboxPebbleOpsToWriter(ov, obBatch.pebbleOps); rerr == nil {
							flushErr = ov.Flush()
						} else {
							ov.Discard()
							flushErr = rerr
						}
						if flushErr == nil {
							part.outboxStagedResetGen = resetGen
						}
					}
					part.outboxMu.Unlock()
				}
				if flushErr == nil {
					part.Mu.Lock()
					if lastSeq > part.lastStagedPartSeq {
						part.lastStagedPartSeq = lastSeq
					}
					part.Mu.Unlock()
				}

				// Always enqueue into applyQueue once WAL Stage has succeeded so
				// applyQueue stays contiguous with WAL LSNs.
				g.enqueueApplyEntry(queueGroupApplyEntry{
					lsn:          id.LSN,
					partID:       req.PartitionID,
					kind:         kind,
					env:          envCopy,
					lastPartSeq:  lastSeq,
					payloadBytes: int32(min(len(encoded), math.MaxInt32)),
				})
				return nil
			})
			if stageErr != nil {
				return stageErr
			}
			if flushErr != nil {
				return fmt.Errorf("%w: %w", ErrNeedCatchup, flushErr)
			}
			return nil
		})
		if err != nil {
			return PartTailInstallResp{}, mapQueueGroupErr(err)
		}
		window = append(window, st)
		if len(window) >= tailInstallPipelineWindow {
			batch := window
			window = window[:0]
			if err := finishWindow(batch); err != nil {
				return PartTailInstallResp{}, err
			}
		}
	}
	if len(window) > 0 {
		batch := window
		window = window[:0]
		if err := finishWindow(batch); err != nil {
			return PartTailInstallResp{}, err
		}
	}

	g.applyCommittedControlUpTo(g.rt.CommittedLSN())
	part.Mu.RLock()
	snapInstalled := part.SnapInstalled
	durableSeq := part.CommittedSeq
	if snapInstalled && part.SnapSeq > durableSeq {
		durableSeq = part.SnapSeq
	}
	if snapInstalled && part.appliedPartSeq > durableSeq {
		durableSeq = part.appliedPartSeq
	}
	part.Mu.RUnlock()
	if maxWantSeq > 0 && durableSeq < maxWantSeq {
		return PartTailInstallResp{}, fmt.Errorf("%w: tail seq %d staged but not yet quorum committed (durable=%d)",
			engine.ErrMutationOutcomeUnknown, maxWantSeq, durableSeq)
	}

	return PartTailInstallResp{DurableSeq: durableSeq}, nil
}

// ActivatePartition verifies the CP-epoch hard fence via cpVerify, replicates
// and quorum-commits qPartOpActivate(Epoch, ExpectedSeq), sets localEpoch =
// Epoch and active = true, and keeps client traffic fenced until
// SyncPartitionsFromTable or MarkCPActivated observes OwnerActivated == true.
func (g *QueueGroup) ActivatePartition(ctx context.Context, req PartActivateReq, cpVerify func() error) (PartActivateResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartActivateResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartActivateResp{}, partition.ErrInvalidPartitionID
	}
	if !req.Epoch.Valid() {
		return PartActivateResp{}, partition.ErrInvalidOwnershipEpoch
	}
	if g.rt.Closed() {
		return PartActivateResp{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() {
		return PartActivateResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartActivateResp{}, err
	}

	if cpVerify != nil {
		if err := cpVerify(); err != nil {
			return PartActivateResp{}, err
		}
	}

	migMu := g.meta.MigMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	if part == nil {
		if req.ExpectedSeq > 0 {
			return PartActivateResp{}, ErrPartNotFound
		}
		var err error
		part, err = g.ensurePartition(ctx, req.PartitionID, req.Epoch, false, 0)
		if err != nil {
			return PartActivateResp{}, err
		}
	}

	var curGen uint64
	if req.TargetGen > 0 {
		curGen = g.effectiveStagingGen(req.PartitionID, part)
	}
	alreadyActive, err := part.ValidateActivate(req.Epoch, req.TargetGen, curGen)
	if err != nil {
		return PartActivateResp{}, err
	}
	if req.TargetGen > 0 && req.TargetGen > curGen {
		g.advanceStagingGen(req.PartitionID, part, req.TargetGen, true)
	}
	if alreadyActive {
		if err := g.ensureEngineEpochReady(ctx, part); err != nil {
			return PartActivateResp{}, err
		}
		return PartActivateResp{Activated: true}, nil
	}
	curSeq := part.currentLastSeq()
	if curSeq != req.ExpectedSeq {
		return PartActivateResp{}, fmt.Errorf("%w: activate expected seq %d, have %d", ErrPartSeqGap, req.ExpectedSeq, curSeq)
	}

	if _, _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.Epoch, req.ExpectedSeq, partControlOp{
		Op:          partOpActivate,
		Epoch:       req.Epoch,
		ExpectedSeq: req.ExpectedSeq,
	}); err != nil {
		return PartActivateResp{}, err
	}
	if err := g.ensureEngineEpochReady(ctx, part); err != nil {
		return PartActivateResp{}, err
	}
	part.signalWake()
	if part.isActiveForReady() && g.Role() == queueengine.RolePrimary && !g.rt.Fenced() {
		g.syncPartitionReadyIntoHub(part)
	}
	return PartActivateResp{Activated: true}, nil
}

// UnfreezePartition CAS-checks ExpectedEpoch == localEpoch and replicates and
// quorum-commits partOpUnfreeze(ExpectedEpoch, NewEpoch).
func (g *QueueGroup) UnfreezePartition(ctx context.Context, req PartUnfreezeReq) (PartUnfreezeResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartUnfreezeResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartUnfreezeResp{}, partition.ErrInvalidPartitionID
	}
	if !req.ExpectedEpoch.Valid() || !req.NewEpoch.Valid() || req.NewEpoch <= req.ExpectedEpoch {
		return PartUnfreezeResp{}, partition.ErrInvalidOwnershipEpoch
	}
	if g.rt.Closed() {
		return PartUnfreezeResp{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() {
		return PartUnfreezeResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartUnfreezeResp{}, err
	}

	migMu := g.meta.MigMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartUnfreezeResp{}, ErrPartNotFound
	}

	alreadyUnfrozen, err := part.ValidateUnfreeze(req.ExpectedEpoch, req.NewEpoch)
	if err != nil {
		return PartUnfreezeResp{}, err
	}
	if alreadyUnfrozen {
		if err := g.ensureEngineEpochReady(ctx, part); err != nil {
			return PartUnfreezeResp{}, err
		}
		return PartUnfreezeResp{Unfrozen: true}, nil
	}

	// Close any active move-snapshot read sessions on this partition now that
	// the move is being rolled back.
	g.partMig.CloseReadsForPartition(req.PartitionID)

	curSeq := part.currentLastSeq()
	part.clearClaimReplay()
	if _, _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.NewEpoch, curSeq, partControlOp{
		Op:            partOpUnfreeze,
		ExpectedEpoch: req.ExpectedEpoch,
		NewEpoch:      req.NewEpoch,
	}); err != nil {
		return PartUnfreezeResp{}, err
	}
	// Re-detach read sessions strictly after localEpoch advanced to NewEpoch so
	// any concurrent Phase 3 registration that raced before the epoch bump is
	// closed cleanly and never leaks movePins.
	g.partMig.CloseReadsBelowEpoch(req.PartitionID, req.NewEpoch)
	part.clearClaimReplay()
	if err := g.ensureEngineEpochReady(ctx, part); err != nil {
		return PartUnfreezeResp{}, err
	}
	part.signalWake()
	if part.isActiveForReady() && g.Role() == queueengine.RolePrimary && !g.rt.Fenced() {
		g.syncPartitionReadyIntoHub(part)
	}
	return PartUnfreezeResp{Unfrozen: true}, nil
}

// ReclaimPartition validates localEpoch < ReclaimBelowEpoch and optional
// (ExpectedLocalEpoch, ExpectedSnapEpoch, TargetGen) fences, replicates and
// quorum-commits partOpReclaim, hides the Pebble partition, and closes and
// removes the per-partition coldlog directory.
func (g *QueueGroup) ReclaimPartition(ctx context.Context, req PartReclaimReq) (PartReclaimResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartReclaimResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartReclaimResp{}, partition.ErrInvalidPartitionID
	}
	if !req.ReclaimBelowEpoch.Valid() {
		return PartReclaimResp{}, partition.ErrInvalidOwnershipEpoch
	}
	if g.rt.Closed() {
		return PartReclaimResp{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() {
		return PartReclaimResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartReclaimResp{}, err
	}

	migMu := g.meta.MigMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	var (
		reclaimed     bool
		localEpoch    partition.OwnershipEpoch
		snapInstalled bool
		snapEpoch     partition.OwnershipEpoch
	)
	if part != nil {
		part.Mu.RLock()
		reclaimed = part.Reclaimed
		localEpoch = part.LocalEpoch
		snapInstalled = part.SnapInstalled
		snapEpoch = part.SnapEpoch
		part.Mu.RUnlock()
	}
	reclaimAbsentOrReclaimed := func() (PartReclaimResp, error) {
		if req.TargetGen > 0 {
			if curGen := g.effectiveStagingGen(req.PartitionID, part); curGen > 0 && req.TargetGen < curGen {
				return PartReclaimResp{}, ErrPartStaleEpoch
			}
		}
		g.partMig.ClearInstallsBelowEpoch(req.PartitionID, req.ReclaimBelowEpoch)
		g.partMig.CloseReadsBelowEpoch(req.PartitionID, req.ReclaimBelowEpoch)
		if part == nil {
			_ = g.removePartColdLogDir(req.PartitionID)
		}
		if g.meta.ReclaimedBelowFor(req.PartitionID) < req.ReclaimBelowEpoch {
			var curSeq partition.PartitionSeq
			if part != nil {
				curSeq = part.currentLastSeq()
			}
			if _, _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ReclaimBelowEpoch, curSeq, partControlOp{
				Op:                partOpReclaim,
				ReclaimBelowEpoch: req.ReclaimBelowEpoch,
			}); err != nil {
				return PartReclaimResp{}, err
			}
		}
		return PartReclaimResp{Reclaimed: true}, nil
	}

	if part == nil || reclaimed {
		return reclaimAbsentOrReclaimed()
	}

	if localEpoch >= req.ReclaimBelowEpoch {
		return PartReclaimResp{}, ErrPartStaleEpoch
	}
	if req.ExpectedLocalEpoch > 0 && localEpoch != req.ExpectedLocalEpoch {
		return PartReclaimResp{}, ErrPartStaleEpoch
	}
	if req.ExpectedSnapEpoch > 0 && (!snapInstalled || snapEpoch != req.ExpectedSnapEpoch) {
		return PartReclaimResp{}, ErrPartStaleEpoch
	}
	if req.TargetGen > 0 {
		if curGen := g.effectiveStagingGen(req.PartitionID, part); curGen > 0 && req.TargetGen < curGen {
			return PartReclaimResp{}, ErrPartStaleEpoch
		}
	}

	// Fence new writers and drain any in-flight primary writers strictly before
	// staging partOpReclaim so applyUpTo never blocks on waitInFlightWrites.
	if part.BeginReclaim() {
		return reclaimAbsentOrReclaimed()
	}

	// Evict reclaimed partition's pointers from ReadyHub, clear its replay cache,
	// exclude it from lock-free priority resolution, and wake any parked
	// ClaimWork callers immediately so they observe ErrPartReclaimed.
	g.refreshPriorityParts()
	part.clearClaimReplay()
	g.evictPartitionFromReadyHub(req.PartitionID, part)

	keepFenced := false
	var stagedLSN, stageResetGen uint64
	defer func() {
		var cleared bool
		if stagedLSN > 0 && keepFenced {
			if hook := g.beforeControlRollbackHook.Load(); hook != nil {
				(*hook)()
			}
			// Lock order: PartGroupApplyQ [26] -> PartGroupPartMu [29].
			g.applyQ.Lock()
			if g.rt.ResetGen() != stageResetGen && !g.applyQ.HasPendingControlOpLocked(req.PartitionID, partOpReclaim) {
				keepFenced = false
			}
			cleared = part.RollbackReclaim(keepFenced, req.ReclaimBelowEpoch)
			g.applyQ.Unlock()
		} else {
			cleared = part.RollbackReclaim(keepFenced, req.ReclaimBelowEpoch)
		}
		if cleared {
			g.refreshPriorityParts()
		}
	}()

	if err := part.WaitInFlightWrites(ctx); err != nil {
		return PartReclaimResp{}, err
	}

	// Detach any active read sessions below ReclaimBelowEpoch on this partition.
	g.partMig.CloseReadsBelowEpoch(req.PartitionID, req.ReclaimBelowEpoch)

	curSeq := part.currentLastSeq()
	keepFenced = true
	var err error
	stagedLSN, stageResetGen, err = g.stageAndCommitControlOp(ctx, req.PartitionID, req.ReclaimBelowEpoch, curSeq, partControlOp{
		Op:                partOpReclaim,
		ReclaimBelowEpoch: req.ReclaimBelowEpoch,
	})
	if err != nil {
		if stagedLSN == 0 && !errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			keepFenced = false
		}
		return PartReclaimResp{}, err
	}
	keepFenced = false
	g.partMig.ClearInstallsBelowEpoch(req.PartitionID, req.ReclaimBelowEpoch)

	if cur := g.partition(req.PartitionID); cur != nil {
		cur.Mu.RLock()
		reclaimed := cur.Reclaimed
		ep := cur.LocalEpoch
		cur.Mu.RUnlock()
		if !reclaimed && ep >= req.ReclaimBelowEpoch {
			return PartReclaimResp{}, ErrPartStaleEpoch
		}
	}
	return PartReclaimResp{Reclaimed: true}, nil
}
