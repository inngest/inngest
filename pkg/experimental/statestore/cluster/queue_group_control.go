package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	// queuePartControlTag distinguishes replicated partition control ops from
	// queuev2 WALOp batches (0x01) and outbox batches (0xF1) inside
	// wal.RecPartitionBatch envelopes.
	queuePartControlTag byte = 0xF0

	qPartOpInit        byte = 1 // [tag:1][op:1][epoch:8] = 10B
	qPartOpSnapInstall byte = 2 // [tag:1][op:1][snapSeq:8][snapEpoch:8][incarnation:8][targetGen:8][snapDigest:8][coldLogDigest:8] = 50B
	qPartOpFreeze      byte = 3 // [tag:1][op:1][frozenEpoch:8][frozenAtSeq:8] = 18B
	qPartOpUnfreeze    byte = 4 // [tag:1][op:1][expectedEpoch:8][newEpoch:8] = 18B
	qPartOpActivate    byte = 5 // [tag:1][op:1][epoch:8][expectedSeq:8] = 18B
	qPartOpReclaim     byte = 6 // [tag:1][op:1][reclaimBelowEpoch:8] = 10B
)

// qGroupReclaimBeforeHideHook is a test-only hook invoked immediately before
// HideAndScheduleReclaimWithMeta in qPartOpReclaim. Nil in production.
var qGroupReclaimBeforeHideHook atomic.Pointer[func(partition.PartitionID)]

type qPartControlOp struct {
	op                byte
	epoch             partition.OwnershipEpoch
	expectedEpoch     partition.OwnershipEpoch
	newEpoch          partition.OwnershipEpoch
	frozenEpoch       partition.OwnershipEpoch
	frozenAtSeq       partition.PartitionSeq
	snapSeq           partition.PartitionSeq
	snapEpoch         partition.OwnershipEpoch
	incarnation       uint64
	targetGen         uint64
	snapDigest        uint64
	coldLogDigest     uint64
	expectedSeq       partition.PartitionSeq
	reclaimBelowEpoch partition.OwnershipEpoch
}

func isQueuePartControlPayload(payload []byte) bool {
	return len(payload) > 0 && payload[0] == queuePartControlTag
}

func encodeQueuePartControlPayload(op qPartControlOp) ([]byte, error) {
	switch op.op {
	case qPartOpInit:
		if !op.epoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 10)
		buf[0] = queuePartControlTag
		buf[1] = qPartOpInit
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.epoch))
		return buf, nil

	case qPartOpSnapInstall:
		if !op.snapEpoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 50)
		buf[0] = queuePartControlTag
		buf[1] = qPartOpSnapInstall
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.snapSeq))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.snapEpoch))
		binary.BigEndian.PutUint64(buf[18:26], op.incarnation)
		binary.BigEndian.PutUint64(buf[26:34], op.targetGen)
		binary.BigEndian.PutUint64(buf[34:42], op.snapDigest)
		binary.BigEndian.PutUint64(buf[42:50], op.coldLogDigest)
		return buf, nil

	case qPartOpFreeze:
		if !op.frozenEpoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 18)
		buf[0] = queuePartControlTag
		buf[1] = qPartOpFreeze
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.frozenEpoch))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.frozenAtSeq))
		return buf, nil

	case qPartOpUnfreeze:
		if !op.expectedEpoch.Valid() || !op.newEpoch.Valid() || op.newEpoch <= op.expectedEpoch {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 18)
		buf[0] = queuePartControlTag
		buf[1] = qPartOpUnfreeze
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.expectedEpoch))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.newEpoch))
		return buf, nil

	case qPartOpActivate:
		if !op.epoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 18)
		buf[0] = queuePartControlTag
		buf[1] = qPartOpActivate
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.epoch))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.expectedSeq))
		return buf, nil

	case qPartOpReclaim:
		if !op.reclaimBelowEpoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 10)
		buf[0] = queuePartControlTag
		buf[1] = qPartOpReclaim
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.reclaimBelowEpoch))
		return buf, nil

	default:
		return nil, fmt.Errorf("%w: unknown queue partition control op %d", ErrInvalidMessage, op.op)
	}
}

func decodeQueuePartControlPayload(payload []byte) (qPartControlOp, error) {
	if len(payload) < 2 || payload[0] != queuePartControlTag {
		return qPartControlOp{}, fmt.Errorf("%w: invalid queue partition control tag", ErrInvalidMessage)
	}
	var out qPartControlOp
	out.op = payload[1]
	switch out.op {
	case qPartOpInit:
		if len(payload) != 10 {
			return qPartControlOp{}, fmt.Errorf("%w: queue PartOpInit length %d != 10", ErrInvalidMessage, len(payload))
		}
		out.epoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		if !out.epoch.Valid() {
			return qPartControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case qPartOpSnapInstall:
		if len(payload) != 50 {
			return qPartControlOp{}, fmt.Errorf("%w: queue PartOpSnapInstall length %d != 50", ErrInvalidMessage, len(payload))
		}
		out.snapSeq = partition.PartitionSeq(binary.BigEndian.Uint64(payload[2:10]))
		out.snapEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[10:18]))
		out.incarnation = binary.BigEndian.Uint64(payload[18:26])
		out.targetGen = binary.BigEndian.Uint64(payload[26:34])
		out.snapDigest = binary.BigEndian.Uint64(payload[34:42])
		out.coldLogDigest = binary.BigEndian.Uint64(payload[42:50])
		if !out.snapEpoch.Valid() {
			return qPartControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case qPartOpFreeze:
		if len(payload) != 18 {
			return qPartControlOp{}, fmt.Errorf("%w: queue PartOpFreeze length %d != 18", ErrInvalidMessage, len(payload))
		}
		out.frozenEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		out.frozenAtSeq = partition.PartitionSeq(binary.BigEndian.Uint64(payload[10:18]))
		if !out.frozenEpoch.Valid() {
			return qPartControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case qPartOpUnfreeze:
		if len(payload) != 18 {
			return qPartControlOp{}, fmt.Errorf("%w: queue PartOpUnfreeze length %d != 18", ErrInvalidMessage, len(payload))
		}
		out.expectedEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		out.newEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[10:18]))
		if !out.expectedEpoch.Valid() || !out.newEpoch.Valid() || out.newEpoch <= out.expectedEpoch {
			return qPartControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case qPartOpActivate:
		if len(payload) != 18 {
			return qPartControlOp{}, fmt.Errorf("%w: queue PartOpActivate length %d != 18", ErrInvalidMessage, len(payload))
		}
		out.epoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		out.expectedSeq = partition.PartitionSeq(binary.BigEndian.Uint64(payload[10:18]))
		if !out.epoch.Valid() {
			return qPartControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case qPartOpReclaim:
		if len(payload) != 10 {
			return qPartControlOp{}, fmt.Errorf("%w: queue PartOpReclaim length %d != 10", ErrInvalidMessage, len(payload))
		}
		out.reclaimBelowEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		if !out.reclaimBelowEpoch.Valid() {
			return qPartControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	default:
		return qPartControlOp{}, fmt.Errorf("%w: unknown queue partition control op %d", ErrInvalidMessage, out.op)
	}
}

func encodeQueuePartControlEnvelope(
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	curPartSeq partition.PartitionSeq,
	op qPartControlOp,
) ([]byte, error) {
	inner, err := encodeQueuePartControlPayload(op)
	if err != nil {
		return nil, err
	}
	firstSeq := curPartSeq
	if firstSeq == 0 {
		firstSeq = 1
	}
	env := partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: epoch,
		FirstSeq:       firstSeq,
		BatchCount:     1,
		Payload:        inner,
	}
	return partition.EncodeEnvelope(env)
}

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
	h := partSnapFNVOffset64
	h = partSnapFNVWriteUint64(h, uint64(len(sealed)))
	for _, s := range sealed {
		h = partSnapFNVWriteUint64(h, s.SegmentID)
		h = partSnapFNVWriteUint64(h, s.FileSize)
		h = partSnapFNVWriteUint32(h, s.FullFileCRC32C)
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
	h := partSnapFNVOffset64
	h = partSnapFNVWriteUint64(h, uint64(len(sorted)))
	for _, s := range sorted {
		h = partSnapFNVWriteUint64(h, s.SegmentID)
		h = partSnapFNVWriteUint64(h, s.FileSize)
		h = partSnapFNVWriteUint32(h, s.FullFileCRC32C)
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
	rb := g.reclaimedBelowFor(partID)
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
		p.mu.RLock()
		recovering := p.recovering
		p.mu.RUnlock()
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
func (g *QueueGroup) isStaleControlRecord(partID partition.PartitionID, ctrl qPartControlOp) bool {
	rb := g.reclaimedBelowFor(partID)
	var (
		engEpoch     partition.OwnershipEpoch
		engState     pebblepool.PartitionState
		engSeq       partition.PartitionSeq
		engTargetGen uint64
	)
	if p := g.partition(partID); p != nil {
		m := p.poolMeta()
		if m.ReclaimedBelowEpoch > 0 && partition.OwnershipEpoch(m.ReclaimedBelowEpoch) > rb {
			rb = partition.OwnershipEpoch(m.ReclaimedBelowEpoch)
		}
		if m.State != pebblepool.StateDeleted {
			engEpoch = partition.OwnershipEpoch(m.OwnershipEpoch)
			engState = m.State
			engSeq = partition.PartitionSeq(m.AppliedPartitionSeq)
			engTargetGen = m.StagingTargetGen
		}
	}
	switch ctrl.op {
	case qPartOpInit:
		return ctrl.epoch < rb || engEpoch > ctrl.epoch ||
			(engEpoch == ctrl.epoch && (engState == pebblepool.StateActive || engState == pebblepool.StateFrozen))
	case qPartOpSnapInstall:
		return ctrl.snapEpoch < rb || engEpoch > ctrl.snapEpoch ||
			(engEpoch == ctrl.snapEpoch && (engState == pebblepool.StateActive || engState == pebblepool.StateFrozen ||
				engSeq > ctrl.snapSeq || (ctrl.targetGen > 0 && engTargetGen > ctrl.targetGen)))
	case qPartOpFreeze:
		return ctrl.frozenEpoch < rb || engEpoch > ctrl.frozenEpoch
	case qPartOpUnfreeze:
		return ctrl.newEpoch <= rb || engEpoch >= ctrl.newEpoch
	case qPartOpActivate:
		return ctrl.epoch < rb || engEpoch > ctrl.epoch ||
			(engEpoch == ctrl.epoch && (engState == pebblepool.StateActive || engState == pebblepool.StateFrozen))
	case qPartOpReclaim:
		return ctrl.reclaimBelowEpoch <= rb || (engEpoch > 0 && engEpoch >= ctrl.reclaimBelowEpoch)
	default:
		return false
	}
}

// validateSnapInstallLocalData checks that this replica holds the required
// durable Pebble snapshot AND coldlog segments matching (SnapEpoch, SnapSeq,
// SnapDigest, ColdLogDigest), failing closed with shard.ErrNeedsCatchup on
// any missing or mismatched local snapshot state.
func (g *QueueGroup) validateSnapInstallLocalData(partID partition.PartitionID, ctrl qPartControlOp) error {
	p := g.partition(partID)
	if ctrl.snapSeq > 0 {
		if p == nil || p.coldLog == nil {
			return fmt.Errorf("%w: follower missing imported snapshot for queue partition %d seq %d",
				shard.ErrNeedsCatchup, partID, ctrl.snapSeq)
		}
		curMeta := p.poolMeta()
		if curMeta.State == pebblepool.StateDeleted ||
			curMeta.OwnershipEpoch < uint64(ctrl.snapEpoch) ||
			curMeta.AppliedPartitionSeq < uint64(ctrl.snapSeq) {
			return fmt.Errorf("%w: follower snapshot incomplete for queue partition %d (have epoch=%d seq=%d, need epoch=%d seq=%d)",
				shard.ErrNeedsCatchup, partID, curMeta.OwnershipEpoch, curMeta.AppliedPartitionSeq, ctrl.snapEpoch, ctrl.snapSeq)
		}
		if ctrl.snapDigest != 0 && curMeta.SnapDigest != ctrl.snapDigest {
			return fmt.Errorf("%w: follower snapshot digest mismatch for queue partition %d (have 0x%x, need 0x%x)",
				shard.ErrNeedsCatchup, partID, curMeta.SnapDigest, ctrl.snapDigest)
		}
		if ctrl.coldLogDigest != 0 {
			p.mu.RLock()
			gotCLDigest := p.coldLogDigest
			p.mu.RUnlock()
			if gotCLDigest == 0 {
				gotCLDigest = computeColdLogSegmentsDigest(p.coldLog.ListSegments())
			}
			if gotCLDigest != ctrl.coldLogDigest {
				return fmt.Errorf("%w: follower coldlog digest mismatch for queue partition %d (have 0x%x, need 0x%x)",
					shard.ErrNeedsCatchup, partID, gotCLDigest, ctrl.coldLogDigest)
			}
		}
		return nil
	}
	// snapSeq == 0 (empty snapshot): fail closed if local partition holds stale
	// non-empty keys, earlier-epoch data, stale segments, or a mismatched digest.
	if p != nil {
		curMeta := p.poolMeta()
		if curMeta.State != pebblepool.StateDeleted &&
			(curMeta.AppliedPartitionSeq > 0 ||
				(curMeta.OwnershipEpoch > 0 && curMeta.OwnershipEpoch < uint64(ctrl.snapEpoch)) ||
				(ctrl.snapDigest != 0 && curMeta.SnapDigest != 0 && curMeta.SnapDigest != ctrl.snapDigest)) {
			return fmt.Errorf("%w: follower holds stale local data for empty snap install on queue partition %d (have epoch=%d seq=%d digest=0x%x, snap epoch=%d digest=0x%x)",
				shard.ErrNeedsCatchup, partID, curMeta.OwnershipEpoch, curMeta.AppliedPartitionSeq, curMeta.SnapDigest, ctrl.snapEpoch, ctrl.snapDigest)
		}
		if ctrl.coldLogDigest != 0 && p.coldLog != nil {
			p.mu.RLock()
			gotCLDigest := p.coldLogDigest
			p.mu.RUnlock()
			if gotCLDigest == 0 {
				gotCLDigest = computeColdLogSegmentsDigest(p.coldLog.ListSegments())
			}
			if gotCLDigest != ctrl.coldLogDigest {
				return fmt.Errorf("%w: follower holds stale coldlog segments for empty snap install on queue partition %d",
					shard.ErrNeedsCatchup, partID)
			}
		}
	}
	return nil
}

// applyCommittedControlUpTo applies in-memory state transitions for committed
// entries <= upTo so control ops and committedSeq become visible immediately
// on AdvanceCommit before deferred engine apply completes.
func (g *QueueGroup) applyCommittedControlUpTo(upTo uint64) {
	g.controlApplyMu.Lock()
	defer g.controlApplyMu.Unlock()

	var toApply []queueGroupApplyEntry
	g.applyQMu.Lock()
	for i := range g.applyQueue {
		if g.applyQueue[i].lsn > upTo {
			break
		}
		if !g.applyQueue[i].memCommitted {
			g.applyQueue[i].memCommitted = true
			toApply = append(toApply, g.applyQueue[i])
		}
	}
	g.applyQMu.Unlock()

	for _, ent := range toApply {
		if ent.skip {
			continue
		}
		if ent.kind != qApplyKindControl {
			if p := g.partition(ent.partID); p != nil && ent.lastPartSeq > 0 {
				p.mu.Lock()
				if ent.lastPartSeq > p.committedSeq {
					p.committedSeq = ent.lastPartSeq
				}
				p.mu.Unlock()
			}
			continue
		}
		g.applyControlToMemory(ent)
	}
}

func (g *QueueGroup) applyControlToMemory(ent queueGroupApplyEntry) {
	// Called from AdvanceCommit while shard.Runtime.stageMu (rank 24) and
	// QueueGroupControlApply (rank 26) are held. Must never acquire QueueCommit
	// (rank 13) or perform Pebble/coldlog/WAL I/O; only leaf unranked locks.
	c := ent.ctrl
	if c.op == qPartOpReclaim {
		g.recordReclaimedBelow(ent.partID, c.reclaimBelowEpoch)
	}
	p := g.partition(ent.partID)
	if p == nil {
		return
	}
	switch c.op {
	case qPartOpInit:
		if c.epoch < g.reclaimedBelowFor(ent.partID) {
			return
		}
		p.mu.Lock()
		if p.reclaimed || p.localEpoch > c.epoch {
			p.mu.Unlock()
			return
		}
		if p.localEpoch < c.epoch {
			p.localEpoch = c.epoch
		}
		if ent.lsn > p.epochControlLSN {
			p.epochControlLSN = ent.lsn
		}
		p.active = true
		if p.cpActivatedEpoch < c.epoch {
			p.cpActivatedEpoch = c.epoch
		}
		p.stateGen.Add(1)
		p.mu.Unlock()
		g.recordCPActivatedEpoch(ent.partID, c.epoch)
		g.refreshPriorityParts()

	case qPartOpSnapInstall:
		p.mu.Lock()
		if c.snapEpoch > p.localEpoch {
			p.localEpoch = c.snapEpoch
			if ent.lsn > p.epochControlLSN {
				p.epochControlLSN = ent.lsn
			}
			p.active = false
			p.reclaimed = false
			p.frozen = false
			p.freezeFencing = false
			p.frozenEpoch = 0
			p.frozenAtSeq = 0
		}
		if c.snapEpoch >= p.localEpoch {
			p.snapInstalled = true
			p.snapEpoch = c.snapEpoch
			p.snapSeq = c.snapSeq
			if c.targetGen > p.stagingTargetGen {
				p.stagingTargetGen = c.targetGen
			}
			if c.snapDigest != 0 {
				p.snapDigest = c.snapDigest
			}
			if c.coldLogDigest != 0 {
				p.coldLogDigest = c.coldLogDigest
			}
			if c.snapSeq > p.committedSeq {
				p.committedSeq = c.snapSeq
			}
			if c.snapSeq > p.lastStagedPartSeq {
				p.lastStagedPartSeq = c.snapSeq
			}
			p.stateGen.Add(1)
		}
		p.mu.Unlock()
		g.refreshPriorityParts()

	case qPartOpFreeze:
		p.mu.Lock()
		if p.localEpoch == c.frozenEpoch && !p.reclaimed {
			p.frozen = true
			p.freezeFencing = true
			p.frozenEpoch = c.frozenEpoch
			p.frozenAtSeq = c.frozenAtSeq
			if c.frozenAtSeq > p.committedSeq {
				p.committedSeq = c.frozenAtSeq
			}
			p.stateGen.Add(1)
		}
		p.mu.Unlock()
		g.refreshPriorityParts()

	case qPartOpUnfreeze:
		wasCPActivated := g.cpActivatedEpochFor(ent.partID) >= c.expectedEpoch
		if wasCPActivated {
			g.recordCPActivatedEpoch(ent.partID, c.newEpoch)
		}
		p.mu.Lock()
		if p.localEpoch <= c.newEpoch && !p.reclaimed {
			p.frozen = false
			p.freezeFencing = false
			p.frozenEpoch = 0
			p.frozenAtSeq = 0
			p.localEpoch = c.newEpoch
			if ent.lsn > p.epochControlLSN {
				p.epochControlLSN = ent.lsn
			}
			p.active = true
			if (wasCPActivated || p.cpActivatedEpoch >= c.expectedEpoch) && p.cpActivatedEpoch < c.newEpoch {
				p.cpActivatedEpoch = c.newEpoch
			}
			p.stateGen.Add(1)
		}
		p.mu.Unlock()
		g.refreshPriorityParts()

	case qPartOpActivate:
		cpEp := g.cpActivatedEpochFor(ent.partID)
		p.mu.Lock()
		if p.localEpoch <= c.epoch {
			p.localEpoch = c.epoch
			if ent.lsn > p.epochControlLSN {
				p.epochControlLSN = ent.lsn
			}
			p.active = true
			p.frozen = false
			p.freezeFencing = false
			p.frozenEpoch = 0
			p.frozenAtSeq = 0
			p.reclaimed = false
			if cpEp > p.cpActivatedEpoch {
				p.cpActivatedEpoch = cpEp
			}
			if c.expectedSeq > p.committedSeq {
				p.committedSeq = c.expectedSeq
			}
			if c.expectedSeq > p.lastStagedPartSeq {
				p.lastStagedPartSeq = c.expectedSeq
			}
			p.stateGen.Add(1)
		}
		p.mu.Unlock()
		g.refreshPriorityParts()

	case qPartOpReclaim:
		var didReclaim bool
		p.mu.Lock()
		if p.localEpoch < c.reclaimBelowEpoch {
			p.reclaimed = true
			p.active = false
			p.frozen = false
			p.frozenEpoch = 0
			p.frozenAtSeq = 0
			p.snapInstalled = false
			p.snapSeq = 0
			p.snapEpoch = 0
			p.cpActivatedEpoch = 0
			p.freezeFencing = true
			p.stateGen.Add(1)
			didReclaim = true
		}
		p.mu.Unlock()
		if didReclaim {
			p.resetQueueIDPointerCache()
			g.refreshPriorityParts()
		}
	}
}

func (g *QueueGroup) applyControlEntryToEngine(ent queueGroupApplyEntry) error {
	c := ent.ctrl
	if !ent.memCommitted {
		g.controlApplyMu.Lock()
		g.applyControlToMemory(ent)
		g.controlApplyMu.Unlock()
	}

	switch c.op {
	case qPartOpInit:
		p, err := g.ensurePartition(context.Background(), ent.partID, c.epoch, true, c.epoch)
		if errors.Is(err, ErrPartReclaimed) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		if err != nil {
			return err
		}
		meta := p.poolMeta()
		if meta.OwnershipEpoch > uint64(c.epoch) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta.State = pebblepool.StateActive
		if uint64(c.epoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.epoch)
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.applyPoolMeta(meta, ent.lsn); err != nil {
			return err
		}
		g.noteUnflushedControlLSN(ent.lsn)
		if p.qv2 != nil && c.epoch > p.qv2.OwnershipEpoch() {
			if err := p.qv2.SetOwnershipEpoch(c.epoch); err != nil {
				return err
			}
		}
		// Persist baseline checkpoint sidecar at ent.lsn so a newly initialized
		// partition created post-WAL-reclamation never clamps recovery LSN to 0.
		p.mu.RLock()
		needInitCkpt := p.partFS != nil && p.ckptGroupLSN == 0
		initColdDigest := p.coldLogDigest
		p.mu.RUnlock()
		if needInitCkpt {
			if _, err := p.writeCkptMeta(ent.lsn, partition.PartitionSeq(meta.AppliedPartitionSeq), initColdDigest, false, false); err != nil {
				return err
			}
			p.mu.Lock()
			if ent.lsn > p.ckptGroupLSN {
				p.ckptGroupLSN = ent.lsn
			}
			p.mu.Unlock()
		}
		return nil

	case qPartOpSnapInstall:
		if err := g.validateSnapInstallLocalData(ent.partID, c); err != nil {
			return err
		}
		var (
			p   *queueGroupPartition
			err error
		)
		if c.snapSeq > 0 {
			p = g.partition(ent.partID)
		} else {
			p, err = g.ensurePartition(context.Background(), ent.partID, c.snapEpoch, false, 0)
			if errors.Is(err, ErrPartReclaimed) {
				return g.setDBGroupAppliedLSN(ent.lsn)
			}
			if err != nil {
				return err
			}
		}
		meta := p.poolMeta()
		if meta.OwnershipEpoch > uint64(c.snapEpoch) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta.State = pebblepool.StateStaging
		if uint64(c.snapEpoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.snapEpoch)
		}
		if uint64(c.snapSeq) > meta.AppliedPartitionSeq {
			meta.AppliedPartitionSeq = uint64(c.snapSeq)
		}
		if c.targetGen > meta.StagingTargetGen {
			meta.StagingTargetGen = c.targetGen
		}
		if c.snapDigest != 0 {
			meta.SnapDigest = c.snapDigest
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.applyPoolMeta(meta, ent.lsn); err != nil {
			return err
		}
		g.noteUnflushedControlLSN(ent.lsn)
		if p.qv2 != nil && c.snapEpoch > p.qv2.OwnershipEpoch() {
			if err := p.qv2.SetOwnershipEpoch(c.snapEpoch); err != nil {
				return err
			}
		}
		p.mu.Lock()
		if c.snapSeq > p.appliedPartSeq {
			p.appliedPartSeq = c.snapSeq
		}
		if c.snapSeq > p.ckptPartSeq {
			p.ckptPartSeq = c.snapSeq
		}
		if ent.lsn > p.ckptGroupLSN {
			p.ckptGroupLSN = ent.lsn
		}
		if ent.lsn > p.lastAppliedGroupLSN {
			p.lastAppliedGroupLSN = ent.lsn
		}
		if c.coldLogDigest != 0 {
			p.coldLogDigest = c.coldLogDigest
		}
		clDigest := p.coldLogDigest
		p.mu.Unlock()
		if p.partFS != nil {
			if _, err := p.writeCkptMeta(ent.lsn, c.snapSeq, clDigest, false, true); err != nil {
				return err
			}
		}
		return nil

	case qPartOpFreeze:
		p := g.partition(ent.partID)
		if p == nil {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta := p.poolMeta()
		if meta.State == pebblepool.StateDeleted || meta.OwnershipEpoch != uint64(c.frozenEpoch) {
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
		meta.FrozenEpoch = uint64(c.frozenEpoch)
		meta.FrozenAtSeq = uint64(c.frozenAtSeq)
		meta.AppliedGroupLSN = ent.lsn
		if err := p.applyPoolMeta(meta, ent.lsn); err != nil {
			return err
		}
		g.noteUnflushedControlLSN(ent.lsn)
		p.clearClaimReplay()
		g.evictPartitionFromReadyHubDirect(ent.partID, p)
		return nil

	case qPartOpUnfreeze:
		p := g.partition(ent.partID)
		if p == nil {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta := p.poolMeta()
		if meta.State == pebblepool.StateDeleted || meta.OwnershipEpoch > uint64(c.newEpoch) {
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
		if uint64(c.newEpoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.newEpoch)
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.applyPoolMeta(meta, ent.lsn); err != nil {
			return err
		}
		g.noteUnflushedControlLSN(ent.lsn)
		if p.qv2 != nil && c.newEpoch > p.qv2.OwnershipEpoch() {
			if err := p.qv2.SetOwnershipEpoch(c.newEpoch); err != nil {
				return err
			}
		}
		return nil

	case qPartOpActivate:
		var (
			p   *queueGroupPartition
			err error
		)
		if c.expectedSeq > 0 {
			p = g.partition(ent.partID)
			if p == nil {
				return fmt.Errorf("%w: missing queue partition %d for activate expectedSeq=%d",
					shard.ErrNeedsCatchup, ent.partID, c.expectedSeq)
			}
		} else {
			p, err = g.ensurePartition(context.Background(), ent.partID, c.epoch, true, 0)
			if errors.Is(err, ErrPartReclaimed) {
				return g.setDBGroupAppliedLSN(ent.lsn)
			}
			if err != nil {
				return err
			}
		}
		meta := p.poolMeta()
		if meta.OwnershipEpoch > uint64(c.epoch) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		if c.expectedSeq > 0 && meta.AppliedPartitionSeq < uint64(c.expectedSeq) {
			return fmt.Errorf("%w: queue partition %d applied seq %d < activate expected seq %d",
				shard.ErrNeedsCatchup, ent.partID, meta.AppliedPartitionSeq, c.expectedSeq)
		}
		if p.qv2 != nil && p.qv2.AppliedSeq() > p.qv2.CheckpointSeq() {
			if _, err := p.qv2.Checkpoint(context.Background()); err != nil {
				return err
			}
		}
		meta.State = pebblepool.StateActive
		meta.FrozenEpoch = 0
		meta.FrozenAtSeq = 0
		if uint64(c.epoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.epoch)
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.applyPoolMeta(meta, ent.lsn); err != nil {
			return err
		}
		g.noteUnflushedControlLSN(ent.lsn)
		if p.qv2 != nil && c.epoch > p.qv2.OwnershipEpoch() {
			if err := p.qv2.SetOwnershipEpoch(c.epoch); err != nil {
				return err
			}
		}
		if c.expectedSeq == 0 {
			p.mu.RLock()
			needActCkpt := p.partFS != nil && p.ckptGroupLSN == 0
			actColdDigest := p.coldLogDigest
			p.mu.RUnlock()
			if needActCkpt {
				if _, err := p.writeCkptMeta(ent.lsn, 0, actColdDigest, false, false); err != nil {
					return err
				}
				p.mu.Lock()
				if ent.lsn > p.ckptGroupLSN {
					p.ckptGroupLSN = ent.lsn
				}
				p.mu.Unlock()
			}
		}
		return nil

	case qPartOpReclaim:
		g.recordReclaimedBelow(ent.partID, c.reclaimBelowEpoch)
		g.noteUnflushedControlLSN(ent.lsn)

		// Detach any active migration read/install sessions for ent.partID on
		// both Primary and Followers so movePins and staging handles never leak.
		g.partMigMu.Lock()
		detachedReads := g.detachPartSnapReadsForPartitionLocked(ent.partID)
		abortedInstalls := g.clearPartSnapInstallsBelowEpochLocked(ent.partID, c.reclaimBelowEpoch)
		g.partMigMu.Unlock()
		for _, rs := range detachedReads {
			rs.closeLocked()
		}
		abortQPartSnapInstallBuffers(abortedInstalls)

		p := g.partition(ent.partID)
		if p != nil {
			engEpoch := partition.OwnershipEpoch(p.poolMeta().OwnershipEpoch)
			p.mu.RLock()
			memEpoch := p.localEpoch
			p.mu.RUnlock()
			if engEpoch < c.reclaimBelowEpoch && memEpoch < c.reclaimBelowEpoch {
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
					hideErr = p.pebbleHandle.HideAndScheduleReclaimWithMeta(context.Background(), uint64(c.reclaimBelowEpoch), ent.lsn)
				} else if p.memHandle != nil {
					hideErr = p.memHandle.HideAndScheduleReclaimWithMeta(context.Background(), uint64(c.reclaimBelowEpoch), ent.lsn)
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
					g.mu.Lock()
					if g.partitions[ent.partID] == p {
						delete(g.partitions, ent.partID)
						g.refreshPriorityPartsLocked()
					}
					if g.partitions[ent.partID] == nil && g.openingParts[ent.partID] == 0 && g.removingPartDirs[ent.partID] == nil {
						reclaimDirDoneCh = make(chan struct{})
						if g.removingPartDirs == nil {
							g.removingPartDirs = make(map[partition.PartitionID]chan struct{})
						}
						g.removingPartDirs[ent.partID] = reclaimDirDoneCh
					}
					g.mu.Unlock()
					if reclaimDirDoneCh != nil {
						defer func() {
							g.mu.Lock()
							if g.removingPartDirs[ent.partID] == reclaimDirDoneCh {
								delete(g.removingPartDirs, ent.partID)
							}
							g.mu.Unlock()
							close(reclaimDirDoneCh)
						}()
					}

					// Never block applyUpTo on waitInFlightWrites(); ReclaimPartition
					// drains in-flight writers before staging qPartOpReclaim, and
					// p.retired + concurrency-safe Close() handle any stragglers.
					p.retired.Store(true)
					p.signalWake()

					// Drain any concurrent raiseCkptMeta / writeCkptMeta call before
					// closeOrDeferReclaimedColdLog removes the partition directory.
					p.ckptFileMu.Lock()
					p.ckptFileMu.Unlock()

					// Re-detach read sessions strictly after removing p from
					// g.partitions and setting p.retired so any concurrent Phase 3
					// registration racing ahead of retired is closed cleanly.
					g.partMigMu.Lock()
					lateReads := g.detachPartSnapReadsForPartitionLocked(ent.partID)
					g.partMigMu.Unlock()
					for _, rs := range lateReads {
						rs.closeLocked()
					}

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
			if err := g.pebbleDB.RecordPartitionTombstone(context.Background(), g.groupID, ent.partID, uint64(c.reclaimBelowEpoch)); err != nil {
				return err
			}
		} else if g.memDB != nil {
			if err := g.memDB.RecordPartitionTombstone(context.Background(), g.groupID, ent.partID, uint64(c.reclaimBelowEpoch)); err != nil {
				return err
			}
		}
		return g.setDBGroupAppliedLSN(ent.lsn)

	default:
		return fmt.Errorf("%w: unknown queue partition control op %d", ErrInvalidMessage, c.op)
	}
}

func (g *QueueGroup) stageAndCommitControlOp(
	ctx context.Context,
	partID partition.PartitionID,
	envEpoch partition.OwnershipEpoch,
	curPartSeq partition.PartitionSeq,
	op qPartControlOp,
) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, contextCauseOrErr(ctx)
	}
	if g.rt.Closed() {
		return 0, engine.ErrEngineClosed
	}
	if g.rt.Wiping() {
		return 0, fmt.Errorf("%w: %w", engine.ErrFenced, shard.ErrFenced)
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return 0, err
	}

	raw, err := encodeQueuePartControlEnvelope(partID, envEpoch, curPartSeq, op)
	if err != nil {
		return 0, err
	}

	var st shard.Staged
	err = g.rt.WithEngine(func(shard.Engine) error {
		g.stageOrderMu.Lock()
		defer g.stageOrderMu.Unlock()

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
		return 0, mapQueueGroupErr(err)
	}

	if err := g.rt.Finish(ctx, st); err != nil {
		return st.ID.LSN, mapQueueGroupErr(err)
	}
	g.applyCommittedControlUpTo(st.ID.LSN)

	// Epoch bumps on queueengine.Partition happen in strict GroupLSN order inside
	// applyControlEntryToEngine (never prematurely ahead of unapplied deferred
	// entries).
	if !g.deferEngineApply {
		if err := g.PersistAndApplyCommitted(); err != nil {
			return st.ID.LSN, fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
		}
	}
	return st.ID.LSN, nil
}

// InitPartition replicates and quorum-commits qPartOpInit for partID at epoch.
func (g *QueueGroup) InitPartition(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch) error {
	if !partID.Valid() {
		return partition.ErrInvalidPartitionID
	}
	if !epoch.Valid() {
		return partition.ErrInvalidOwnershipEpoch
	}
	migMu := g.migMuFor(partID)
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
	_, err := g.stageAndCommitControlOp(ctx, partID, epoch, curSeq, qPartControlOp{
		op:    qPartOpInit,
		epoch: epoch,
	})
	return err
}

// FreezePartition validates ExpectedEpoch == localEpoch, immediately blocks new
// client writes and linearizable reads, drains in-flight writes, flushes and
// checkpoints the partition so FrozenAtSeq is durable, and replicates and
// quorum-commits qPartOpFreeze.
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

	migMu := g.migMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartFreezeResp{}, ErrPartNotFound
	}

	part.mu.Lock()
	if part.reclaimed {
		part.mu.Unlock()
		return PartFreezeResp{}, ErrPartReclaimed
	}
	if err := mapPartEpochErr(partition.ValidateOwner(req.ExpectedEpoch, part.localEpoch)); err != nil {
		part.mu.Unlock()
		return PartFreezeResp{}, err
	}
	if part.frozen && part.frozenEpoch == req.ExpectedEpoch {
		seq := part.frozenAtSeq
		part.mu.Unlock()
		return PartFreezeResp{FrozenAtSeq: seq, Committed: true}, nil
	}
	part.freezeFencing = true
	part.freezeInProgress = true
	part.stateGen.Add(1)
	var drainCh chan struct{}
	if part.inFlightWrites > 0 {
		if part.writeDrainCh == nil {
			part.writeDrainCh = make(chan struct{})
		}
		drainCh = part.writeDrainCh
	}
	part.mu.Unlock()

	// Evict frozen partition's pointers from ReadyHub, clear its replay cache,
	// exclude it from lock-free priority resolution, and wake any parked
	// ClaimWork callers immediately so they observe ErrPartFrozen.
	g.refreshPriorityParts()
	part.clearClaimReplay()
	g.evictPartitionFromReadyHub(req.PartitionID, part)

	stagedOrCommitted := false
	defer func() {
		rolledBack := false
		part.mu.Lock()
		part.freezeInProgress = false
		if !stagedOrCommitted && !part.frozen && !part.reclaimed {
			part.freezeFencing = false
			part.stateGen.Add(1)
			rolledBack = true
		}
		part.mu.Unlock()
		if rolledBack {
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

	part.mu.RLock()
	if part.reclaimed {
		part.mu.RUnlock()
		return PartFreezeResp{}, ErrPartReclaimed
	}
	if part.frozen && part.frozenEpoch == req.ExpectedEpoch {
		seq := part.frozenAtSeq
		part.mu.RUnlock()
		stagedOrCommitted = true
		return PartFreezeResp{FrozenAtSeq: seq, Committed: true}, nil
	}
	if err := mapPartEpochErr(partition.ValidateOwner(req.ExpectedEpoch, part.localEpoch)); err != nil {
		part.mu.RUnlock()
		return PartFreezeResp{}, err
	}
	part.mu.RUnlock()

	// Drain any committed deferred applies and checkpoint partition durably
	// inside WithEngine so FrozenAtSeq and all coldlog/pebblepool state are
	// durable and fenced against concurrent Close or WipeForInstall.
	if err := g.FlushPendingReplicatedContext(ctx); err != nil {
		return PartFreezeResp{}, err
	}
	if err := g.rt.WithEngine(func(shard.Engine) error {
		if part.retired.Load() {
			return engine.ErrFenced
		}
		g.snapImportMu.RLock()
		defer g.snapImportMu.RUnlock()
		if part.retired.Load() {
			return engine.ErrFenced
		}
		if part.qv2 != nil {
			var cerr error
			func() {
				part.gcMu.Lock()
				defer part.gcMu.Unlock()
				if part.retired.Load() || part.qv2 == nil {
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
	stagedOrCommitted = true
	_, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ExpectedEpoch, frozenAtSeq, qPartControlOp{
		op:          qPartOpFreeze,
		frozenEpoch: req.ExpectedEpoch,
		frozenAtSeq: frozenAtSeq,
	})
	if err != nil {
		if !errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			stagedOrCommitted = false
		}
		return PartFreezeResp{}, err
	}

	return PartFreezeResp{
		FrozenAtSeq: frozenAtSeq,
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
		if g.reclaimedBelowFor(req.PartitionID).Valid() {
			return PartStatusResp{Reclaimed: true}, nil
		}
		return PartStatusResp{}, ErrPartNotFound
	}
	part.mu.RLock()
	resp := PartStatusResp{
		LocalEpoch:    part.localEpoch,
		Active:        part.active,
		Frozen:        part.frozen,
		FrozenAtSeq:   part.frozenAtSeq,
		Reclaimed:     part.reclaimed,
		SnapInstalled: part.snapInstalled,
		DurableSeq:    part.committedSeq,
	}
	if part.snapInstalled {
		resp.SnapEpoch = part.snapEpoch
	}
	if part.active || part.snapInstalled {
		if part.appliedPartSeq > resp.DurableSeq {
			resp.DurableSeq = part.appliedPartSeq
		}
		if part.snapInstalled && part.snapSeq > resp.DurableSeq {
			resp.DurableSeq = part.snapSeq
		}
	}
	part.mu.RUnlock()
	return resp, nil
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
	part.mu.RLock()
	if part.reclaimed {
		part.mu.RUnlock()
		return PartTailFetchResp{}, ErrPartReclaimed
	}
	localEpoch := part.localEpoch
	frozen := part.frozen
	frozenAtSeq := part.frozenAtSeq
	committedSeq := part.committedSeq
	part.mu.RUnlock()

	if err := mapPartEpochErr(partition.ValidateOwner(req.OwnershipEpoch, localEpoch)); err != nil {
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

	reclaimedBelow := g.reclaimedBelowFor(req.PartitionID)
	err := g.wal.ReplayShardRangeContext(ctx, g.groupID, fromLSN, committedLSN, wal.ReplayLimits{}, func(rec wal.Record) error {
		if rec.Type != wal.RecPartitionBatch || rec.LSN > committedLSN {
			return nil
		}
		env, decErr := partition.DecodeEnvelope(rec.Payload, true)
		if decErr != nil {
			return decErr
		}
		if env.PartitionID != req.PartitionID || isQueuePartControlPayload(env.Payload) {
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

	migMu := g.migMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartTailInstallResp{}, ErrPartNotFound
	}
	part.mu.RLock()
	if part.reclaimed {
		part.mu.RUnlock()
		return PartTailInstallResp{}, ErrPartReclaimed
	}
	if part.active ||
		part.frozen ||
		part.freezeFencing ||
		(part.localEpoch.Valid() && part.cpActivatedEpoch >= part.localEpoch) {
		part.mu.RUnlock()
		return PartTailInstallResp{}, ErrPartStaleEpoch
	}
	if !part.snapInstalled {
		part.mu.RUnlock()
		return PartTailInstallResp{}, ErrNeedCatchup
	}
	if part.snapEpoch != req.ExpectedEpoch {
		part.mu.RUnlock()
		return PartTailInstallResp{}, ErrPartStaleEpoch
	}
	localEpoch := part.localEpoch
	part.mu.RUnlock()
	if req.ExpectedEpoch < g.cpKnownEpochFor(req.PartitionID) {
		return PartTailInstallResp{}, ErrPartStaleEpoch
	}
	if g.cpActivatedEpochFor(req.PartitionID) >= req.ExpectedEpoch {
		return PartTailInstallResp{}, ErrPartStaleEpoch
	}
	if err := mapPartEpochErr(partition.ValidateOwner(req.ExpectedEpoch, localEpoch)); err != nil {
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
		if len(b.Payload) == 0 || isQueuePartControlPayload(b.Payload) {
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
			if part.retired.Load() {
				return engine.ErrFenced
			}
			g.stageOrderMu.Lock()
			defer g.stageOrderMu.Unlock()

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
					part.mu.Lock()
					if lastSeq > part.lastStagedPartSeq {
						part.lastStagedPartSeq = lastSeq
					}
					part.mu.Unlock()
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
	part.mu.RLock()
	snapInstalled := part.snapInstalled
	durableSeq := part.committedSeq
	if snapInstalled && part.snapSeq > durableSeq {
		durableSeq = part.snapSeq
	}
	if snapInstalled && part.appliedPartSeq > durableSeq {
		durableSeq = part.appliedPartSeq
	}
	part.mu.RUnlock()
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

	migMu := g.migMuFor(req.PartitionID)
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

	part.mu.RLock()
	localEpoch := part.localEpoch
	active := part.active
	frozen := part.frozen
	reclaimed := part.reclaimed
	part.mu.RUnlock()

	if reclaimed {
		return PartActivateResp{}, ErrPartReclaimed
	}
	if localEpoch > req.Epoch {
		return PartActivateResp{}, ErrPartStaleEpoch
	}
	if req.TargetGen > 0 {
		curGen := g.effectiveStagingGen(req.PartitionID, part)
		if curGen > 0 && req.TargetGen < curGen {
			return PartActivateResp{}, ErrPartStaleEpoch
		}
		if req.TargetGen > curGen {
			g.advanceStagingGen(req.PartitionID, part, req.TargetGen, true)
		}
	}
	if active && !frozen && localEpoch == req.Epoch {
		if err := g.ensureEngineEpochReady(ctx, part); err != nil {
			return PartActivateResp{}, err
		}
		return PartActivateResp{Activated: true}, nil
	}
	curSeq := part.currentLastSeq()
	if curSeq != req.ExpectedSeq {
		return PartActivateResp{}, fmt.Errorf("%w: activate expected seq %d, have %d", ErrPartSeqGap, req.ExpectedSeq, curSeq)
	}

	if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.Epoch, req.ExpectedSeq, qPartControlOp{
		op:          qPartOpActivate,
		epoch:       req.Epoch,
		expectedSeq: req.ExpectedSeq,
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
// quorum-commits qPartOpUnfreeze(ExpectedEpoch, NewEpoch).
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

	migMu := g.migMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartUnfreezeResp{}, ErrPartNotFound
	}

	part.mu.RLock()
	if part.reclaimed {
		part.mu.RUnlock()
		return PartUnfreezeResp{}, ErrPartReclaimed
	}
	if !part.frozen && !part.freezeFencing && part.active && part.localEpoch == req.NewEpoch {
		part.mu.RUnlock()
		if err := g.ensureEngineEpochReady(ctx, part); err != nil {
			return PartUnfreezeResp{}, err
		}
		return PartUnfreezeResp{Unfrozen: true}, nil
	}
	isFrozen := part.frozen || part.freezeFencing
	localEpoch := part.localEpoch
	part.mu.RUnlock()

	if err := mapPartEpochErr(partition.ValidateOwner(req.ExpectedEpoch, localEpoch)); err != nil {
		return PartUnfreezeResp{}, err
	}
	if !isFrozen {
		return PartUnfreezeResp{}, fmt.Errorf("%w: partition %d is not frozen", ErrInvalidMessage, req.PartitionID)
	}

	// Close any active move-snapshot read sessions on this partition now that
	// the move is being rolled back.
	g.partMigMu.Lock()
	detachedReads := g.detachPartSnapReadsForPartitionLocked(req.PartitionID)
	g.partMigMu.Unlock()
	for _, rs := range detachedReads {
		rs.closeLocked()
	}

	curSeq := part.currentLastSeq()
	part.clearClaimReplay()
	if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.NewEpoch, curSeq, qPartControlOp{
		op:            qPartOpUnfreeze,
		expectedEpoch: req.ExpectedEpoch,
		newEpoch:      req.NewEpoch,
	}); err != nil {
		return PartUnfreezeResp{}, err
	}
	// Re-detach read sessions strictly after localEpoch advanced to NewEpoch so
	// any concurrent Phase 3 registration that raced before the epoch bump is
	// closed cleanly and never leaks movePins.
	g.partMigMu.Lock()
	var lateReads []*qPartSnapReadSession
	for id, s := range g.partSnapReads {
		if s.partID == req.PartitionID && s.epoch < req.NewEpoch {
			delete(g.partSnapReads, id)
			lateReads = append(lateReads, s)
		}
	}
	g.partMigMu.Unlock()
	for _, rs := range lateReads {
		rs.closeLocked()
	}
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
// quorum-commits qPartOpReclaim, hides the Pebble partition, and closes and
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

	migMu := g.migMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	if part == nil {
		if req.TargetGen > 0 {
			if curGen := g.effectiveStagingGen(req.PartitionID, nil); curGen > 0 && req.TargetGen < curGen {
				return PartReclaimResp{}, ErrPartStaleEpoch
			}
		}
		g.partMigMu.Lock()
		aborted := g.clearPartSnapInstallsBelowEpochLocked(req.PartitionID, req.ReclaimBelowEpoch)
		detachedReads := g.detachPartSnapReadsForPartitionLocked(req.PartitionID)
		g.partMigMu.Unlock()
		abortQPartSnapInstallBuffers(aborted)
		for _, rs := range detachedReads {
			rs.closeLocked()
		}
		_ = g.removePartColdLogDir(req.PartitionID)
		if g.reclaimedBelowFor(req.PartitionID) < req.ReclaimBelowEpoch {
			if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ReclaimBelowEpoch, 0, qPartControlOp{
				op:                qPartOpReclaim,
				reclaimBelowEpoch: req.ReclaimBelowEpoch,
			}); err != nil {
				return PartReclaimResp{}, err
			}
		}
		return PartReclaimResp{Reclaimed: true}, nil
	}

	part.mu.RLock()
	if part.reclaimed {
		part.mu.RUnlock()
		return PartReclaimResp{Reclaimed: true}, nil
	}
	localEpoch := part.localEpoch
	snapInstalled := part.snapInstalled
	snapEpoch := part.snapEpoch
	part.mu.RUnlock()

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
	// staging qPartOpReclaim so applyUpTo never blocks on waitInFlightWrites.
	part.mu.Lock()
	if part.reclaimed {
		part.mu.Unlock()
		return PartReclaimResp{Reclaimed: true}, nil
	}
	part.reclaimFencing = true
	part.stateGen.Add(1)
	part.mu.Unlock()

	// Evict reclaimed partition's pointers from ReadyHub, clear its replay cache,
	// exclude it from lock-free priority resolution, and wake any parked
	// ClaimWork callers immediately so they observe ErrPartReclaimed.
	g.refreshPriorityParts()
	part.clearClaimReplay()
	g.evictPartitionFromReadyHub(req.PartitionID, part)

	reclaimStaged := false
	defer func() {
		if !reclaimStaged {
			rolledBack := false
			part.mu.Lock()
			if !part.reclaimed {
				part.reclaimFencing = false
				part.stateGen.Add(1)
				rolledBack = true
			}
			part.mu.Unlock()
			if rolledBack {
				g.refreshPriorityParts()
			}
		}
	}()

	if err := part.waitInFlightWritesContext(ctx); err != nil {
		return PartReclaimResp{}, err
	}

	// Detach any active read sessions on this partition before reclaiming.
	g.partMigMu.Lock()
	detachedReads := g.detachPartSnapReadsForPartitionLocked(req.PartitionID)
	g.partMigMu.Unlock()
	for _, rs := range detachedReads {
		rs.closeLocked()
	}

	curSeq := part.currentLastSeq()
	reclaimStaged = true
	if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ReclaimBelowEpoch, curSeq, qPartControlOp{
		op:                qPartOpReclaim,
		reclaimBelowEpoch: req.ReclaimBelowEpoch,
	}); err != nil {
		if !errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			reclaimStaged = false
		}
		return PartReclaimResp{}, err
	}
	g.partMigMu.Lock()
	aborted := g.clearPartSnapInstallsBelowEpochLocked(req.PartitionID, req.ReclaimBelowEpoch)
	g.partMigMu.Unlock()
	abortQPartSnapInstallBuffers(aborted)

	if cur := g.partition(req.PartitionID); cur != nil {
		cur.mu.RLock()
		reclaimed := cur.reclaimed
		ep := cur.localEpoch
		cur.mu.RUnlock()
		if !reclaimed && ep >= req.ReclaimBelowEpoch {
			return PartReclaimResp{}, ErrPartStaleEpoch
		}
	}
	return PartReclaimResp{Reclaimed: true}, nil
}
