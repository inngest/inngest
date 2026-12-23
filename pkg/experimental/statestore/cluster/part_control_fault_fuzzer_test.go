package cluster

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// partControlFuzzAdapter is a generic real-runtime test adapter shared across
// KVGroup, QueueGroup, and future RunGroup (Phase 6.1). Every method drives the
// exact production runtime, WAL, pebblepool/memDB, and partition control RPCs
// (zero mocked state machines).
type partControlFuzzAdapter interface {
	Name() string
	GroupID() uint32
	Kind() ShardKind
	DeferApply() bool

	// Control RPCs (production entry points)
	InitPartition(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch) error
	FreezePartition(ctx context.Context, req PartFreezeReq) (PartFreezeResp, error)
	UnfreezePartition(ctx context.Context, req PartUnfreezeReq) (PartUnfreezeResp, error)
	ActivatePartition(ctx context.Context, req PartActivateReq) (PartActivateResp, error)
	ReclaimPartition(ctx context.Context, req PartReclaimReq) (PartReclaimResp, error)
	InstallEmptySnap(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, snapID uint64) error
	SyncPartitionsFromTable(tbl *Table) error
	MarkCPActivated(partID partition.PartitionID, epoch partition.OwnershipEpoch)

	// Data & migration probes (production entry points)
	AccessWriteCheck(partID partition.PartitionID, epoch partition.OwnershipEpoch) error
	WriteProbe(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, seq int) error
	FetchAndSnapProbe(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch) (tailFetchErr, snapReadErr error)
	InstallTailProbe(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch) error

	// Runtime / WAL / failover / truncate / reset controls
	SetReplicationHook(hook engine.ReplicationHook)
	SetBeforeControlRollbackHook(fn func())
	EnableCommitTracking(enabled bool)
	AnchorCommitted(ctx context.Context) (term, anchorLSN, anchorHash uint64, err error)
	Fence() (term, lastLSN, prefixHash uint64, err error)
	TruncateWAL(targetTerm, targetLSN, targetHash uint64) error
	StagingReset(baseLSN uint64) (supported bool)
	UnfenceAndAdvanceTerm(newTerm uint64) error
	PauseApply()
	ResumeApply()
	FlushPending(ctx context.Context) error
	DurableLSN() uint64

	// Direct stale-replay & racing epoch-bump probes
	InjectStaleControlToEngine(ctx context.Context, partID partition.PartitionID, op partControlOp) error
	BumpEpochDirectly(partID partition.PartitionID, newEpoch partition.OwnershipEpoch)

	// Raw state inspection for strict per-step & post-quiesce invariants
	InspectPartition(partID partition.PartitionID) (partFuzzSnapshot, bool)
	ReclaimedBelow(partID partition.PartitionID) partition.OwnershipEpoch
	ApplyQueueSnapshot() []applyQSnapEntry
	Close()
}

type partFuzzSnapshot struct {
	localEpoch          partition.OwnershipEpoch
	active              bool
	cpActivatedEpoch    partition.OwnershipEpoch
	frozen              bool
	frozenEpoch         partition.OwnershipEpoch
	freezeFencing       bool
	freezeFenceLatched  bool
	freezeInProgress    bool
	reclaimed           bool
	reclaimFencing      bool
	reclaimFenceLatched bool
	reclaimInProgress   bool
	inFlightWrites      int
	durableMeta         pebblepool.PartitionMeta
	hasDurableMeta      bool
}

type applyQSnapEntry struct {
	lsn       uint64
	partID    partition.PartitionID
	isControl bool
	skip      bool
	ctrlOp    byte
}

// -----------------------------------------------------------------------------
// KVGroup Adapter
// -----------------------------------------------------------------------------

type kvPartControlFuzzAdapter struct {
	t          *testing.T
	groupID    uint32
	deferApply bool
	g          *KVGroup
	w          *wal.WAL
	clk        *sim.SimClock
}

func newKVPartControlFuzzAdapter(t *testing.T, groupID uint32, deferApply bool) partControlFuzzAdapter {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
	g, w, _ := openTestKVGroupPair(t, groupID, false, deferApply, clk)
	_, err := g.AppendTermBarrier(1)
	require.NoError(t, err)
	return &kvPartControlFuzzAdapter{
		t:          t,
		groupID:    groupID,
		deferApply: deferApply,
		g:          g,
		w:          w,
		clk:        clk,
	}
}

func (a *kvPartControlFuzzAdapter) Name() string {
	if a.deferApply {
		return "KVGroup/deferApply"
	}
	return "KVGroup/syncApply"
}
func (a *kvPartControlFuzzAdapter) GroupID() uint32   { return a.groupID }
func (a *kvPartControlFuzzAdapter) Kind() ShardKind   { return ShardKindKV }
func (a *kvPartControlFuzzAdapter) DeferApply() bool  { return a.deferApply }
func (a *kvPartControlFuzzAdapter) Close()            {} // closed by openTestKVGroupPair t.Cleanup
func (a *kvPartControlFuzzAdapter) PauseApply()       { a.g.rt.PauseAndDrainApply() }
func (a *kvPartControlFuzzAdapter) ResumeApply()      { a.g.rt.ResumeApply() }
func (a *kvPartControlFuzzAdapter) DurableLSN() uint64 { return a.g.DurableLSN() }
func (a *kvPartControlFuzzAdapter) FlushPending(ctx context.Context) error {
	return a.g.FlushPendingReplicatedContext(ctx)
}

func (a *kvPartControlFuzzAdapter) InitPartition(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch) error {
	return a.g.InitPartition(ctx, partID, epoch)
}
func (a *kvPartControlFuzzAdapter) FreezePartition(ctx context.Context, req PartFreezeReq) (PartFreezeResp, error) {
	return a.g.FreezePartition(ctx, req)
}
func (a *kvPartControlFuzzAdapter) UnfreezePartition(ctx context.Context, req PartUnfreezeReq) (PartUnfreezeResp, error) {
	return a.g.UnfreezePartition(ctx, req)
}
func (a *kvPartControlFuzzAdapter) ActivatePartition(ctx context.Context, req PartActivateReq) (PartActivateResp, error) {
	return a.g.ActivatePartition(ctx, req, nil)
}
func (a *kvPartControlFuzzAdapter) ReclaimPartition(ctx context.Context, req PartReclaimReq) (PartReclaimResp, error) {
	return a.g.ReclaimPartition(ctx, req)
}
func (a *kvPartControlFuzzAdapter) InstallEmptySnap(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, snapID uint64) error {
	_, err := a.g.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: epoch,
		SnapID:        snapID,
		SnapSeq:       0,
		Final:         true,
	})
	return err
}
func (a *kvPartControlFuzzAdapter) SyncPartitionsFromTable(tbl *Table) error {
	return a.g.SyncPartitionsFromTable(tbl)
}
func (a *kvPartControlFuzzAdapter) MarkCPActivated(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	a.g.MarkCPActivated(partID, epoch)
}
func (a *kvPartControlFuzzAdapter) AccessWriteCheck(partID partition.PartitionID, epoch partition.OwnershipEpoch) error {
	_, _, err := a.g.PartitionForAccess(partID, epoch, true)
	return err
}
func (a *kvPartControlFuzzAdapter) WriteProbe(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, seq int) error {
	p, _, err := a.g.PartitionForAccess(partID, epoch, true)
	if err != nil {
		return err
	}
	if err := p.BeginWrite(epoch); err != nil {
		return err
	}
	defer p.EndWrite()
	_, err = p.tbl.Set(ctx, kvstore.SetReq{
		Key:   makeDirKey(a.t, byte(partID), kvstore.KindValue, "cfuzz", "d", fmt.Sprintf("k-%d", seq)),
		Value: []byte("val"),
		TTL:   time.Hour,
	})
	return err
}
func (a *kvPartControlFuzzAdapter) FetchAndSnapProbe(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch) (error, error) {
	_, tfErr := a.g.FetchPartitionTail(ctx, PartTailFetchReq{PartitionID: partID, OwnershipEpoch: epoch, AfterSeq: 0})
	_, srErr := a.g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{PartitionID: partID, OwnershipEpoch: epoch})
	return tfErr, srErr
}
func (a *kvPartControlFuzzAdapter) InstallTailProbe(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch) error {
	_, tiErr := a.g.InstallPartitionTail(ctx, PartTailInstallReq{PartitionID: partID, ExpectedEpoch: epoch})
	return tiErr
}
func (a *kvPartControlFuzzAdapter) SetReplicationHook(hook engine.ReplicationHook) {
	a.g.SetReplicationHook(hook)
}
func (a *kvPartControlFuzzAdapter) SetBeforeControlRollbackHook(fn func()) {
	if fn == nil {
		a.g.beforeControlRollbackHook.Store(nil)
		return
	}
	a.g.beforeControlRollbackHook.Store(&fn)
}
func (a *kvPartControlFuzzAdapter) EnableCommitTracking(enabled bool) {
	a.g.EnableCommitTracking(enabled)
}
func (a *kvPartControlFuzzAdapter) AnchorCommitted(ctx context.Context) (uint64, uint64, uint64, error) {
	if err := a.g.FlushPendingReplicatedContext(ctx); err != nil {
		return 0, 0, 0, err
	}
	a.g.EnableCommitTracking(true)
	anchorLSN := a.g.DurableLSN()
	a.g.SetCommittedLSN(anchorLSN)
	if err := a.w.PersistCommittedLSN(a.groupID, anchorLSN); err != nil {
		return 0, 0, 0, err
	}
	a.g.OnCommitPersisted(anchorLSN)
	if err := a.g.FlushPendingReplicatedContext(ctx); err != nil {
		return 0, 0, 0, err
	}
	term, _, _, anchorHash := a.g.WALState()
	return term, anchorLSN, anchorHash, nil
}
func (a *kvPartControlFuzzAdapter) Fence() (uint64, uint64, uint64, error) {
	return a.g.Fence()
}
func (a *kvPartControlFuzzAdapter) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	return a.g.TruncateWAL(targetTerm, targetLSN, targetHash)
}
func (a *kvPartControlFuzzAdapter) StagingReset(baseLSN uint64) bool {
	(&kvGroupStaging{group: a.g}).Reset(baseLSN)
	return true
}
func (a *kvPartControlFuzzAdapter) UnfenceAndAdvanceTerm(newTerm uint64) error {
	a.g.SetReplicationHook(nil)
	a.g.EnableCommitTracking(false)
	a.g.Unfence(newTerm)
	_, err := a.g.AppendTermBarrier(newTerm)
	return err
}
func (a *kvPartControlFuzzAdapter) InjectStaleControlToEngine(ctx context.Context, partID partition.PartitionID, op partControlOp) error {
	if err := a.g.FlushPendingReplicatedContext(ctx); err != nil {
		return err
	}
	a.g.rt.PauseAndDrainApply()
	defer a.g.rt.ResumeApply()
	lsn := a.g.AppliedGroupLSN.Load() + 1
	return a.g.applyControlEntryToEngine(kvGroupApplyEntry{
		lsn:       lsn,
		partID:    partID,
		isControl: true,
		ctrl:      op,
	})
}
func (a *kvPartControlFuzzAdapter) BumpEpochDirectly(partID partition.PartitionID, newEpoch partition.OwnershipEpoch) {
	p := a.g.partition(partID)
	if p == nil {
		return
	}
	appliedLSN := a.g.AppliedGroupLSN.Load()
	p.ApplyControlToMemory(partControlOp{Op: partOpInit, Epoch: newEpoch}, appliedLSN, a.g.meta.ReclaimedBelowFor(partID), newEpoch)
	if p.rawEng != nil {
		meta := p.rawEng.Meta()
		meta.OwnershipEpoch = uint64(newEpoch)
		meta.State = pebblepool.StateActive
		meta.FrozenEpoch = 0
		meta.FrozenAtSeq = 0
		meta.AppliedGroupLSN = appliedLSN
		require.NoError(a.t, p.rawEng.ApplyControlMeta(meta, appliedLSN))
	}
	if p.tbl != nil {
		p.tbl.SetOwnershipEpoch(newEpoch)
	}
	a.g.MarkCPActivated(partID, newEpoch)
}
func (a *kvPartControlFuzzAdapter) InspectPartition(partID partition.PartitionID) (partFuzzSnapshot, bool) {
	p := a.g.partition(partID)
	if p == nil {
		return partFuzzSnapshot{}, false
	}
	p.Mu.RLock()
	snap := partFuzzSnapshot{
		localEpoch:          p.LocalEpoch,
		active:              p.Active,
		cpActivatedEpoch:    p.CPActivatedEpoch,
		frozen:              p.Frozen,
		frozenEpoch:         p.FrozenEpoch,
		freezeFencing:       p.FreezeFencing,
		freezeFenceLatched:  p.FreezeFenceLatched,
		freezeInProgress:    p.FreezeInProgress,
		reclaimed:           p.Reclaimed,
		reclaimFencing:      p.ReclaimFencing,
		reclaimFenceLatched: p.ReclaimFenceLatched,
		reclaimInProgress:   p.ReclaimInProgress,
		inFlightWrites:      p.InFlightWrites,
	}
	p.Mu.RUnlock()
	if p.rawEng != nil {
		snap.durableMeta = p.rawEng.Meta()
		snap.hasDurableMeta = true
	}
	return snap, true
}
func (a *kvPartControlFuzzAdapter) ReclaimedBelow(partID partition.PartitionID) partition.OwnershipEpoch {
	return a.g.meta.ReclaimedBelowFor(partID)
}
func (a *kvPartControlFuzzAdapter) ApplyQueueSnapshot() []applyQSnapEntry {
	a.g.applyQ.Lock()
	defer a.g.applyQ.Unlock()
	entries := a.g.applyQ.EntriesLocked()
	out := make([]applyQSnapEntry, 0, len(entries))
	for i := range entries {
		ent := &entries[i]
		out = append(out, applyQSnapEntry{
			lsn:       ent.lsn,
			partID:    ent.partID,
			isControl: ent.isControl,
			skip:      ent.skip,
			ctrlOp:    ent.ctrl.Op,
		})
	}
	return out
}

// -----------------------------------------------------------------------------
// QueueGroup Adapter
// -----------------------------------------------------------------------------

type queuePartControlFuzzAdapter struct {
	t          *testing.T
	groupID    uint32
	deferApply bool
	node       *testQGroupNode
	g          *QueueGroup
	clk        *sim.SimClock
}

func newQueuePartControlFuzzAdapter(t *testing.T, groupID uint32, deferApply bool) partControlFuzzAdapter {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
	node := openTestQGroupNode(t, groupID, "n1", clk, nil, testQGroupOpts{
		usePebble:        false,
		deferEngineApply: deferApply,
		initialRole:      queueengine.RolePrimary,
	})
	_, err := node.group.AppendTermBarrier(1)
	require.NoError(t, err)
	return &queuePartControlFuzzAdapter{
		t:          t,
		groupID:    groupID,
		deferApply: deferApply,
		node:       node,
		g:          node.group,
		clk:        clk,
	}
}

func (a *queuePartControlFuzzAdapter) Name() string {
	if a.deferApply {
		return "QueueGroup/deferApply"
	}
	return "QueueGroup/syncApply"
}
func (a *queuePartControlFuzzAdapter) GroupID() uint32    { return a.groupID }
func (a *queuePartControlFuzzAdapter) Kind() ShardKind    { return ShardKindQueue }
func (a *queuePartControlFuzzAdapter) DeferApply() bool   { return a.deferApply }
func (a *queuePartControlFuzzAdapter) Close()             { a.node.close() }
func (a *queuePartControlFuzzAdapter) PauseApply()        { a.g.rt.PauseAndDrainApply() }
func (a *queuePartControlFuzzAdapter) ResumeApply()       { a.g.rt.ResumeApply() }
func (a *queuePartControlFuzzAdapter) DurableLSN() uint64 { return a.g.DurableLSN() }
func (a *queuePartControlFuzzAdapter) FlushPending(ctx context.Context) error {
	return a.g.FlushPendingReplicatedContext(ctx)
}

func (a *queuePartControlFuzzAdapter) InitPartition(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch) error {
	return a.g.InitPartition(ctx, partID, epoch)
}
func (a *queuePartControlFuzzAdapter) FreezePartition(ctx context.Context, req PartFreezeReq) (PartFreezeResp, error) {
	return a.g.FreezePartition(ctx, req)
}
func (a *queuePartControlFuzzAdapter) UnfreezePartition(ctx context.Context, req PartUnfreezeReq) (PartUnfreezeResp, error) {
	return a.g.UnfreezePartition(ctx, req)
}
func (a *queuePartControlFuzzAdapter) ActivatePartition(ctx context.Context, req PartActivateReq) (PartActivateResp, error) {
	return a.g.ActivatePartition(ctx, req, nil)
}
func (a *queuePartControlFuzzAdapter) ReclaimPartition(ctx context.Context, req PartReclaimReq) (PartReclaimResp, error) {
	return a.g.ReclaimPartition(ctx, req)
}
func (a *queuePartControlFuzzAdapter) InstallEmptySnap(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, snapID uint64) error {
	manBytes := encodeQPartSnapManifest(qPartSnapManifest{
		PartitionID: partID,
		Epoch:       epoch,
		SnapSeq:     0,
	})
	_, err := a.g.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: epoch,
		SnapID:        snapID,
		SnapSeq:       0,
		Entries: []PartSnapEntry{
			{Key: []byte{qSnapSecManifest}, Value: manBytes},
		},
		Final: true,
	})
	return err
}
func (a *queuePartControlFuzzAdapter) SyncPartitionsFromTable(tbl *Table) error {
	return a.g.SyncPartitionsFromTable(tbl)
}
func (a *queuePartControlFuzzAdapter) MarkCPActivated(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	a.g.MarkCPActivated(partID, epoch)
}
func (a *queuePartControlFuzzAdapter) AccessWriteCheck(partID partition.PartitionID, epoch partition.OwnershipEpoch) error {
	_, _, err := a.g.PartitionForAccess(partID, epoch, true)
	return err
}
func (a *queuePartControlFuzzAdapter) WriteProbe(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, seq int) error {
	var ptr stqueue.PointerKey
	ptr.BucketID = uint64(partID)
	ptr.KeyHash = uint64(seq + 1)
	_, err := a.g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte(fmt.Sprintf("item-%d-%d", partID, seq)),
		AtMS:    a.clk.Now().UnixMilli() + 60_000,
		Payload: []byte("fuzz-payload"),
	})
	return err
}
func (a *queuePartControlFuzzAdapter) FetchAndSnapProbe(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch) (error, error) {
	_, tfErr := a.g.FetchPartitionTail(ctx, PartTailFetchReq{PartitionID: partID, OwnershipEpoch: epoch, AfterSeq: 0})
	_, srErr := a.g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{PartitionID: partID, OwnershipEpoch: epoch})
	return tfErr, srErr
}
func (a *queuePartControlFuzzAdapter) InstallTailProbe(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch) error {
	_, tiErr := a.g.InstallPartitionTail(ctx, PartTailInstallReq{PartitionID: partID, ExpectedEpoch: epoch})
	return tiErr
}
func (a *queuePartControlFuzzAdapter) SetReplicationHook(hook engine.ReplicationHook) {
	a.g.SetReplicationHook(hook)
}
func (a *queuePartControlFuzzAdapter) SetBeforeControlRollbackHook(fn func()) {
	if fn == nil {
		a.g.beforeControlRollbackHook.Store(nil)
		return
	}
	a.g.beforeControlRollbackHook.Store(&fn)
}
func (a *queuePartControlFuzzAdapter) EnableCommitTracking(enabled bool) {
	a.g.EnableCommitTracking(enabled)
}
func (a *queuePartControlFuzzAdapter) AnchorCommitted(ctx context.Context) (uint64, uint64, uint64, error) {
	if err := a.g.FlushPendingReplicatedContext(ctx); err != nil {
		return 0, 0, 0, err
	}
	a.g.EnableCommitTracking(true)
	anchorLSN := a.g.DurableLSN()
	a.g.SetCommittedLSN(anchorLSN)
	if err := a.node.wal.PersistCommittedLSN(a.groupID, anchorLSN); err != nil {
		return 0, 0, 0, err
	}
	a.g.OnCommitPersisted(anchorLSN)
	if err := a.g.FlushPendingReplicatedContext(ctx); err != nil {
		return 0, 0, 0, err
	}
	term, _, _, anchorHash := a.g.WALState()
	return term, anchorLSN, anchorHash, nil
}
func (a *queuePartControlFuzzAdapter) Fence() (uint64, uint64, uint64, error) {
	return a.g.Fence()
}
func (a *queuePartControlFuzzAdapter) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	return a.g.TruncateWAL(targetTerm, targetLSN, targetHash)
}
func (a *queuePartControlFuzzAdapter) StagingReset(baseLSN uint64) bool {
	(&queueGroupStaging{group: a.g}).Reset(baseLSN)
	return true
}
func (a *queuePartControlFuzzAdapter) UnfenceAndAdvanceTerm(newTerm uint64) error {
	a.g.SetReplicationHook(nil)
	a.g.EnableCommitTracking(false)
	a.g.Unfence(newTerm)
	_, err := a.g.AppendTermBarrier(newTerm)
	return err
}
func (a *queuePartControlFuzzAdapter) InjectStaleControlToEngine(ctx context.Context, partID partition.PartitionID, op partControlOp) error {
	if err := a.g.FlushPendingReplicatedContext(ctx); err != nil {
		return err
	}
	a.g.rt.PauseAndDrainApply()
	defer a.g.rt.ResumeApply()
	lsn := a.g.AppliedGroupLSN.Load() + 1
	return a.g.applyControlEntryToEngine(queueGroupApplyEntry{
		lsn:    lsn,
		partID: partID,
		kind:   qApplyKindControl,
		ctrl:   op,
	})
}
func (a *queuePartControlFuzzAdapter) BumpEpochDirectly(partID partition.PartitionID, newEpoch partition.OwnershipEpoch) {
	p := a.g.partition(partID)
	if p == nil {
		return
	}
	appliedLSN := a.g.AppliedGroupLSN.Load()
	p.ApplyControlToMemory(partControlOp{Op: partOpInit, Epoch: newEpoch}, appliedLSN, a.g.meta.ReclaimedBelowFor(partID), newEpoch)
	meta := p.poolMeta()
	meta.OwnershipEpoch = uint64(newEpoch)
	meta.State = pebblepool.StateActive
	meta.FrozenEpoch = 0
	meta.FrozenAtSeq = 0
	meta.AppliedGroupLSN = appliedLSN
	require.NoError(a.t, p.applyPoolMeta(meta, appliedLSN))
	if p.qv2 != nil {
		_ = p.qv2.SetOwnershipEpoch(newEpoch)
	}
	a.g.MarkCPActivated(partID, newEpoch)
}
func (a *queuePartControlFuzzAdapter) InspectPartition(partID partition.PartitionID) (partFuzzSnapshot, bool) {
	p := a.g.partition(partID)
	if p == nil {
		return partFuzzSnapshot{}, false
	}
	p.Mu.RLock()
	snap := partFuzzSnapshot{
		localEpoch:          p.LocalEpoch,
		active:              p.Active,
		cpActivatedEpoch:    p.CPActivatedEpoch,
		frozen:              p.Frozen,
		frozenEpoch:         p.FrozenEpoch,
		freezeFencing:       p.FreezeFencing,
		freezeFenceLatched:  p.FreezeFenceLatched,
		freezeInProgress:    p.FreezeInProgress,
		reclaimed:           p.Reclaimed,
		reclaimFencing:      p.ReclaimFencing,
		reclaimFenceLatched: p.ReclaimFenceLatched,
		reclaimInProgress:   p.ReclaimInProgress,
		inFlightWrites:      p.InFlightWrites,
	}
	p.Mu.RUnlock()
	snap.durableMeta = p.poolMeta()
	snap.hasDurableMeta = true
	return snap, true
}
func (a *queuePartControlFuzzAdapter) ReclaimedBelow(partID partition.PartitionID) partition.OwnershipEpoch {
	return a.g.meta.ReclaimedBelowFor(partID)
}
func (a *queuePartControlFuzzAdapter) ApplyQueueSnapshot() []applyQSnapEntry {
	a.g.applyQ.Lock()
	defer a.g.applyQ.Unlock()
	entries := a.g.applyQ.EntriesLocked()
	out := make([]applyQSnapEntry, 0, len(entries))
	for i := range entries {
		ent := &entries[i]
		out = append(out, applyQSnapEntry{
			lsn:       ent.lsn,
			partID:    ent.partID,
			isControl: ent.kind == qApplyKindControl,
			skip:      ent.skip,
			ctrlOp:    ent.ctrl.Op,
		})
	}
	return out
}

// -----------------------------------------------------------------------------
// Generic Invariant Tracker & Checker
// -----------------------------------------------------------------------------

type partControlFuzzOracle struct {
	maxRB          map[partition.PartitionID]partition.OwnershipEpoch
	maxDurableEp   map[partition.PartitionID]partition.OwnershipEpoch
	frozenAtEpochs map[partition.PartitionID]map[partition.OwnershipEpoch]bool
}

func newPartControlFuzzOracle() *partControlFuzzOracle {
	return &partControlFuzzOracle{
		maxRB:          make(map[partition.PartitionID]partition.OwnershipEpoch),
		maxDurableEp:   make(map[partition.PartitionID]partition.OwnershipEpoch),
		frozenAtEpochs: make(map[partition.PartitionID]map[partition.OwnershipEpoch]bool),
	}
}

func (o *partControlFuzzOracle) checkQuiescedInvariants(
	t *testing.T,
	adapter partControlFuzzAdapter,
	partIDs []partition.PartitionID,
	stepDesc string,
	checkWriteAccess bool,
) error {
	t.Helper()

	// 1. P0-1b invariant: zero orphaned applyQueue entries above DurableLSN!
	durableLSN := adapter.DurableLSN()
	qSnap := adapter.ApplyQueueSnapshot()
	pendingFreeze := make(map[partition.PartitionID]bool)
	pendingReclaim := make(map[partition.PartitionID]bool)
	for _, ent := range qSnap {
		if ent.lsn > durableLSN {
			return fmt.Errorf("%s: orphaned applyQueue entry lsn=%d > durableLSN=%d (part=%d isCtrl=%v op=%d)",
				stepDesc, ent.lsn, durableLSN, ent.partID, ent.isControl, ent.ctrlOp)
		}
		if ent.isControl && !ent.skip {
			if ent.ctrlOp == partOpFreeze {
				pendingFreeze[ent.partID] = true
			} else if ent.ctrlOp == partOpReclaim {
				pendingReclaim[ent.partID] = true
			}
		}
	}

	for _, pid := range partIDs {
		rb := adapter.ReclaimedBelow(pid)
		if rb < o.maxRB[pid] {
			return fmt.Errorf("%s: part %d ReclaimedBelow regressed (%d < %d)", stepDesc, pid, rb, o.maxRB[pid])
		}
		o.maxRB[pid] = rb

		snap, ok := adapter.InspectPartition(pid)
		if !ok {
			continue
		}

		// 2. Safety invariants on durable meta & volatile flags.
		if snap.hasDurableMeta && snap.durableMeta.State.Valid() && snap.durableMeta.State != pebblepool.StateDeleted {
			durEp := partition.OwnershipEpoch(snap.durableMeta.OwnershipEpoch)
			if durEp < o.maxDurableEp[pid] {
				return fmt.Errorf("%s: part %d durable OwnershipEpoch regressed (%d < %d)", stepDesc, pid, durEp, o.maxDurableEp[pid])
			}
			o.maxDurableEp[pid] = durEp
			if snap.durableMeta.ReclaimedBelowEpoch > 0 && durEp < partition.OwnershipEpoch(snap.durableMeta.ReclaimedBelowEpoch) {
				return fmt.Errorf("%s: part %d durable live epoch %d < durable ReclaimedBelowEpoch %d",
					stepDesc, pid, durEp, snap.durableMeta.ReclaimedBelowEpoch)
			}
			if snap.durableMeta.State == pebblepool.StateFrozen {
				if o.frozenAtEpochs[pid] == nil {
					o.frozenAtEpochs[pid] = make(map[partition.OwnershipEpoch]bool)
				}
				o.frozenAtEpochs[pid][durEp] = true
			} else if o.frozenAtEpochs[pid][durEp] {
				return fmt.Errorf("%s: part %d durable StateFrozen at epoch %d silently downgraded to state=%d",
					stepDesc, pid, durEp, snap.durableMeta.State)
			}
		}
		if snap.frozen && !snap.freezeFencing {
			return fmt.Errorf("%s: part %d frozen without freezeFencing", stepDesc, pid)
		}
		if snap.reclaimed && !snap.reclaimFencing {
			return fmt.Errorf("%s: part %d reclaimed without reclaimFencing", stepDesc, pid)
		}
		if snap.inFlightWrites != 0 {
			return fmt.Errorf("%s: part %d leaked inFlightWrites=%d at quiesce", stepDesc, pid, snap.inFlightWrites)
		}
		if snap.freezeInProgress || snap.reclaimInProgress {
			return fmt.Errorf("%s: part %d leaked inProgress flags at quiesce (freeze=%v reclaim=%v)",
				stepDesc, pid, snap.freezeInProgress, snap.reclaimInProgress)
		}

		// 3. Liveness converse invariant (catches P0-1a, P0-2, P0-3!):
		// After quiesce/truncate/reset with zero pending Freeze/Reclaim in
		// applyQueue, a non-frozen non-reclaimed partition MUST NEVER retain
		// stuck freezeFencing, freezeFenceLatched, reclaimFencing, or
		// reclaimFenceLatched, and MUST accept writes when active & CP-activated!
		if !snap.frozen && !snap.reclaimed && !pendingFreeze[pid] {
			if snap.freezeFencing || snap.freezeFenceLatched {
				return fmt.Errorf("%s: part %d BRICKED at quiesce: freezeFencing=%v freezeFenceLatched=%v (epoch=%d)",
					stepDesc, pid, snap.freezeFencing, snap.freezeFenceLatched, snap.localEpoch)
			}
		}
		if !snap.reclaimed && !pendingReclaim[pid] {
			if snap.reclaimFencing || snap.reclaimFenceLatched {
				return fmt.Errorf("%s: part %d BRICKED at quiesce: reclaimFencing=%v reclaimFenceLatched=%v (epoch=%d)",
					stepDesc, pid, snap.reclaimFencing, snap.reclaimFenceLatched, snap.localEpoch)
			}
		}

		// 4. Access-check parity: frozen/reclaimed MUST reject; live active
		// CP-activated MUST succeed!
		if checkWriteAccess && snap.localEpoch.Valid() {
			accErr := adapter.AccessWriteCheck(pid, snap.localEpoch)
			if snap.reclaimed {
				if !errors.Is(accErr, ErrPartReclaimed) {
					return fmt.Errorf("%s: reclaimed part %d AccessWriteCheck returned %v, want ErrPartReclaimed", stepDesc, pid, accErr)
				}
			} else if snap.frozen {
				if !errors.Is(accErr, ErrPartFrozen) {
					return fmt.Errorf("%s: frozen part %d AccessWriteCheck returned %v, want ErrPartFrozen", stepDesc, pid, accErr)
				}
			} else if snap.active && snap.cpActivatedEpoch >= snap.localEpoch {
				if accErr != nil {
					return fmt.Errorf("%s: live active part %d (ep=%d) AccessWriteCheck unexpectedly failed: %v",
						stepDesc, pid, snap.localEpoch, accErr)
				}
			}
		}
	}
	return nil
}

// -----------------------------------------------------------------------------
// Split-Boundary Race Driver (P0-1a, P0-1b, P0-3, P1-1)
// -----------------------------------------------------------------------------

// runSplitBoundaryRace exercises real concurrent FreezePartition or
// ReclaimPartition vs Fence + TruncateWAL / StagingReset across 4 interleavings:
//   - mode 0 (T2 < T3 < F2 < F3): TruncateWAL finishes while hook is still blocked (*InProgress==true), then hook fails.
//   - mode 1 (F2 < T2 < T3 < F3, exact P0-1a): Fence wakes Finish before TruncateWAL, defer pauses before applyQMu, TruncateWAL finishes, then defer resumes.
//   - mode 2 (F2 < F3 < T2 < T3): Fence wakes Finish and defer latches *FenceLatched BEFORE TruncateWAL, then TruncateWAL clears the latch.
//   - mode 3 (Compound 2-call retry after ErrMutationOutcomeUnknown): hook returns DeadlineExceeded without truncate (latching fence), second call fails pre-WAL (must NOT wipe latch!), then Fence + TruncateWAL clears latch.
func runSplitBoundaryRace(
	t *testing.T,
	ctx context.Context,
	adapter partControlFuzzAdapter,
	pid partition.PartitionID,
	ep partition.OwnershipEpoch,
	isFreeze bool,
	mode int,
	useStagingReset bool,
	stepDesc string,
) {
	t.Helper()

	term, anchorLSN, anchorHash, err := adapter.AnchorCommitted(ctx)
	require.NoError(t, err, "%s: AnchorCommitted", stepDesc)

	enteredHook := make(chan struct{})
	releaseHook := make(chan struct{})
	var hookOnce sync.Once
	targetOp := byte(partOpReclaim)
	if isFreeze {
		targetOp = partOpFreeze
	}

	adapter.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		if rec.Type == wal.RecPartitionBatch {
			if env, derr := partition.DecodeEnvelope(rec.Payload, true); derr == nil && env.PartitionID == pid && partgroup.IsControlPayload(env.Payload) {
				if ctrl, cerr := partgroup.DecodeControlPayload(env.Payload); cerr == nil && ctrl.Op == targetOp {
					hookOnce.Do(func() { close(enteredHook) })
					<-releaseHook
					return context.DeadlineExceeded
				}
			}
		}
		return nil
	}))
	defer adapter.SetReplicationHook(nil)

	var enteredRollback, releaseRollback chan struct{}
	if mode == 1 {
		enteredRollback = make(chan struct{})
		releaseRollback = make(chan struct{})
		var rbOnce sync.Once
		adapter.SetBeforeControlRollbackHook(func() {
			rbOnce.Do(func() { close(enteredRollback) })
			<-releaseRollback
		})
		defer adapter.SetBeforeControlRollbackHook(nil)
	}

	opDone := make(chan error, 1)
	go func() {
		if isFreeze {
			_, ferr := adapter.FreezePartition(ctx, PartFreezeReq{PartitionID: pid, ExpectedEpoch: ep})
			opDone <- ferr
		} else {
			_, rerr := adapter.ReclaimPartition(ctx, PartReclaimReq{PartitionID: pid, ReclaimBelowEpoch: ep + 1})
			opDone <- rerr
		}
	}()

	select {
	case <-enteredHook:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: timed out waiting for control op %d to enter ReplicationHook", stepDesc, targetOp)
	}

	// While the control op is staged and in-flight, verify safety fencing:
	// - Write access MUST be rejected!
	// - If Reclaim, P1-1: FetchPartitionTail / ReadPartitionSnapshotChunk MUST reject with ErrPartReclaimed!
	accErr := adapter.AccessWriteCheck(pid, ep)
	require.Error(t, accErr, "%s: write access must be fenced while control op %d is in flight", stepDesc, targetOp)
	if !isFreeze {
		tfErr, srErr := adapter.FetchAndSnapProbe(ctx, pid, ep)
		require.ErrorIs(t, tfErr, ErrPartReclaimed, "%s: P1-1 FetchPartitionTail must reject reclaimFencing", stepDesc)
		require.ErrorIs(t, srErr, ErrPartReclaimed, "%s: P1-1 ReadPartitionSnapshotChunk must reject reclaimFencing", stepDesc)
	}

	switch mode {
	case 0: // T2 < T3 < F2 < F3
		_, _, _, err = adapter.Fence()
		require.NoError(t, err, "%s: Fence", stepDesc)
		require.NoError(t, adapter.TruncateWAL(term, anchorLSN, anchorHash), "%s: TruncateWAL", stepDesc)
		if useStagingReset {
			adapter.StagingReset(anchorLSN)
		}
		close(releaseHook)
		select {
		case opErr := <-opDone:
			require.Error(t, opErr, "%s: expected aborted op error", stepDesc)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out waiting for aborted op (mode=0)", stepDesc)
		}

	case 1: // F2 < T2 < T3 < F3 (exact P0-1a interleaving)
		_, _, _, err = adapter.Fence()
		require.NoError(t, err, "%s: Fence", stepDesc)
		close(releaseHook)
		select {
		case <-enteredRollback:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out waiting for beforeControlRollbackHook (mode=1)", stepDesc)
		}
		require.NoError(t, adapter.TruncateWAL(term, anchorLSN, anchorHash), "%s: TruncateWAL", stepDesc)
		if useStagingReset {
			adapter.StagingReset(anchorLSN)
		}
		close(releaseRollback)
		select {
		case opErr := <-opDone:
			require.Error(t, opErr, "%s: expected aborted op error", stepDesc)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out waiting for aborted op (mode=1)", stepDesc)
		}

	case 2: // F2 < F3 < T2 < T3
		_, _, _, err = adapter.Fence()
		require.NoError(t, err, "%s: Fence", stepDesc)
		close(releaseHook)
		select {
		case opErr := <-opDone:
			require.Error(t, opErr, "%s: expected aborted op error", stepDesc)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out waiting for aborted op (mode=2)", stepDesc)
		}
		require.NoError(t, adapter.TruncateWAL(term, anchorLSN, anchorHash), "%s: TruncateWAL", stepDesc)
		if useStagingReset {
			adapter.StagingReset(anchorLSN)
		}

	case 3: // Compound 2-call retry after ErrMutationOutcomeUnknown BEFORE TruncateWAL
		close(releaseHook)
		select {
		case opErr := <-opDone:
			require.Error(t, opErr, "%s: expected ErrMutationOutcomeUnknown", stepDesc)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out waiting for unknown-outcome op (mode=3)", stepDesc)
		}
		// Latched fence MUST survive a subsequent pre-WAL failure retry!
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		if isFreeze {
			_, _ = adapter.FreezePartition(canceledCtx, PartFreezeReq{PartitionID: pid, ExpectedEpoch: ep})
		} else {
			_, _ = adapter.ReclaimPartition(canceledCtx, PartReclaimReq{PartitionID: pid, ReclaimBelowEpoch: ep + 1})
		}
		require.Error(t, adapter.AccessWriteCheck(pid, ep),
			"%s: pre-WAL retry failure must NOT wipe latched unknown-outcome fence", stepDesc)
		if !isFreeze {
			// Now migMu is released while reclaimFencing is still latched: P1-1
			// InstallPartitionTail MUST also reject with ErrPartReclaimed!
			require.ErrorIs(t, adapter.InstallTailProbe(ctx, pid, ep), ErrPartReclaimed,
				"%s: P1-1 InstallPartitionTail must reject latched reclaimFencing", stepDesc)
		}

		// Now Fence + TruncateWAL (and optional StagingReset) MUST clear the latch!
		_, _, _, err = adapter.Fence()
		require.NoError(t, err, "%s: Fence", stepDesc)
		require.NoError(t, adapter.TruncateWAL(term, anchorLSN, anchorHash), "%s: TruncateWAL", stepDesc)
		if useStagingReset {
			adapter.StagingReset(anchorLSN)
		}
	}

	require.NoError(t, adapter.UnfenceAndAdvanceTerm(term+1), "%s: UnfenceAndAdvanceTerm", stepDesc)
	require.NoError(t, adapter.FlushPending(ctx), "%s: FlushPending after unfence", stepDesc)
}

// -----------------------------------------------------------------------------
// Generic Real-Runtime Concurrency & Fault Fuzzer
// -----------------------------------------------------------------------------

// TestPartControlLifecycleConcurrencyFaultFuzzer is an always-on, generic
// randomized concurrency/fault fuzzer driving REAL KVGroup and QueueGroup
// runtimes (both syncApply and DeferEngineApply modes) across split-boundary
// Freeze/Reclaim/Unfreeze/Activate/Bounce-Back/TruncateWAL/StagingReset races,
// asserting safety AND liveness-converse invariants after every step.
//
// Env knobs:
//   - PART_CTRL_FAULT_FUZZ_SEEDS (default 8 per group/mode = 32 real-runtime runs)
//   - PART_CTRL_FAULT_FUZZ_STEPS (default 24 steps per seed)
//   - PART_CTRL_FAULT_FUZZ_TRACE=1 (verbose per-step trace for replay)
func TestPartControlLifecycleConcurrencyFaultFuzzer(t *testing.T) {
	numSeeds := 8
	if raw := os.Getenv("PART_CTRL_FAULT_FUZZ_SEEDS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			numSeeds = n
		}
	}
	numSteps := 24
	if raw := os.Getenv("PART_CTRL_FAULT_FUZZ_STEPS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			numSteps = n
		}
	}
	trace := os.Getenv("PART_CTRL_FAULT_FUZZ_TRACE") == "1"

	factories := []struct {
		name  string
		build func(t *testing.T, groupID uint32) partControlFuzzAdapter
	}{
		{"KVGroup/syncApply", func(t *testing.T, gid uint32) partControlFuzzAdapter {
			return newKVPartControlFuzzAdapter(t, gid, false)
		}},
		{"KVGroup/deferApply", func(t *testing.T, gid uint32) partControlFuzzAdapter {
			return newKVPartControlFuzzAdapter(t, gid, true)
		}},
		{"QueueGroup/syncApply", func(t *testing.T, gid uint32) partControlFuzzAdapter {
			return newQueuePartControlFuzzAdapter(t, gid, false)
		}},
		{"QueueGroup/deferApply", func(t *testing.T, gid uint32) partControlFuzzAdapter {
			return newQueuePartControlFuzzAdapter(t, gid, true)
		}},
	}

	var nextGroupID atomic.Uint32
	nextGroupID.Store(4100)

	for _, fac := range factories {
		fac := fac
		t.Run(fac.name, func(t *testing.T) {
			for seed := 0; seed < numSeeds; seed++ {
				seed := seed
				t.Run(fmt.Sprintf("seed_%02d", seed), func(t *testing.T) {
					ctx := context.Background()
					gid := nextGroupID.Add(1)
					adapter := fac.build(t, gid)
					defer adapter.Close()

					rng := rand.New(rand.NewPCG(uint64(seed+1)*0x9e3779b97f4a7c15, uint64(gid)*0xbf58476d1ce4e5b9))
					partIDs := []partition.PartitionID{101, 102, 103}
					oracle := newPartControlFuzzOracle()

					// Initialize all 3 partitions at epoch 1 and mark CP-activated.
					for _, pid := range partIDs {
						require.NoError(t, adapter.InitPartition(ctx, pid, 1))
						adapter.MarkCPActivated(pid, 1)
					}
					require.NoError(t, adapter.FlushPending(ctx))
					require.NoError(t, oracle.checkQuiescedInvariants(t, adapter, partIDs, "init", true))

					writeSeq := 0
					snapSeqID := uint64(1)
					for step := 0; step < numSteps; step++ {
						pid := partIDs[rng.IntN(len(partIDs))]
						op := rng.IntN(9)
						stepDesc := fmt.Sprintf("%s seed=%d step=%d pid=%d op=%d", fac.name, seed, step, pid, op)
						if trace {
							t.Log(stepDesc)
						}

						snap, exists := adapter.InspectPartition(pid)

						switch op {
						case 0: // Real WriteProbe (verify writes succeed when live, fail when frozen/reclaimed)
							writeSeq++
							if !exists || !snap.localEpoch.Valid() {
								break
							}
							wErr := adapter.WriteProbe(ctx, pid, snap.localEpoch, writeSeq)
							if snap.frozen || snap.freezeFencing || snap.reclaimed || snap.reclaimFencing {
								require.Error(t, wErr, "%s: WriteProbe MUST fail when frozen/reclaimed/fenced", stepDesc)
							} else if snap.active && snap.cpActivatedEpoch >= snap.localEpoch {
								require.NoError(t, wErr, "%s: WriteProbe MUST succeed on live active partition", stepDesc)
							}

						case 1: // FreezePartition: happy path, pre-WAL cancel, P0-1 split-boundary race, or P0-2 committed no-op
							if !exists || snap.reclaimed || snap.frozen || !snap.active {
								break
							}
							ep := snap.localEpoch
							sub := rng.IntN(6)
							switch sub {
							case 0: // Happy-path freeze (with concurrent live WriteProbe racing it)
								writeSeq++
								var wg sync.WaitGroup
								wg.Add(1)
								go func(seq int) {
									defer wg.Done()
									_ = adapter.WriteProbe(ctx, pid, ep, seq)
								}(writeSeq)
								resp, ferr := adapter.FreezePartition(ctx, PartFreezeReq{PartitionID: pid, ExpectedEpoch: ep})
								wg.Wait()
								require.NoError(t, ferr, "%s: happy FreezePartition", stepDesc)
								require.True(t, resp.Committed)

							case 1: // Pre-WAL ctx cancel (must NOT brick partition)
								cctx, cancel := context.WithCancel(ctx)
								cancel()
								_, ferr := adapter.FreezePartition(cctx, PartFreezeReq{PartitionID: pid, ExpectedEpoch: ep})
								require.Error(t, ferr)

							case 2, 3, 4: // P0-1a/P0-1b/P0-3 split-boundary race across all 4 interleavings
								mode := rng.IntN(4)
								useReset := rng.IntN(2) == 0
								runSplitBoundaryRace(t, ctx, adapter, pid, ep, true, mode, useReset, fmt.Sprintf("%s/freezeRace(m=%d,rst=%v)", stepDesc, mode, useReset))

							case 5: // P0-2 committed no-op Freeze (epoch bumped in hook before commit)
								require.NoError(t, adapter.FlushPending(ctx))
								if adapter.DeferApply() {
									adapter.PauseApply()
								}
								var once sync.Once
								adapter.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
									if rec.Type == wal.RecPartitionBatch {
										if env, derr := partition.DecodeEnvelope(rec.Payload, true); derr == nil && env.PartitionID == pid && partgroup.IsControlPayload(env.Payload) {
											once.Do(func() {
												adapter.BumpEpochDirectly(pid, ep+1)
											})
										}
									}
									return nil
								}))
								resp, ferr := adapter.FreezePartition(ctx, PartFreezeReq{PartitionID: pid, ExpectedEpoch: ep})
								adapter.SetReplicationHook(nil)
								if adapter.DeferApply() {
									adapter.ResumeApply()
								}
								require.ErrorIs(t, ferr, ErrPartStaleEpoch, "%s: P0-2 committed no-op Freeze must return ErrPartStaleEpoch", stepDesc)
								require.False(t, resp.Committed)
							}

						case 2: // UnfreezePartition (valid on frozen; must reject non-frozen!)
							if !exists || snap.reclaimed {
								break
							}
							ep := snap.localEpoch
							resp, uerr := adapter.UnfreezePartition(ctx, PartUnfreezeReq{
								PartitionID:   pid,
								ExpectedEpoch: ep,
								NewEpoch:      ep + 1,
							})
							if snap.frozen {
								require.NoError(t, uerr, "%s: UnfreezePartition on frozen part", stepDesc)
								require.True(t, resp.Unfrozen)
								adapter.MarkCPActivated(pid, ep+1)
							} else {
								require.ErrorIs(t, uerr, ErrInvalidMessage, "%s: Bug #6 UnfreezePartition must reject non-frozen part", stepDesc)
							}

						case 3: // ReclaimPartition: happy path, pre-WAL cancel, P0-1 split-boundary race, P0-2 committed no-op, or already-absent/reclaimed
							if !exists || snap.reclaimed {
								// Absent or already reclaimed: raise ReclaimedBelow monotonically.
								nextRB := max(adapter.ReclaimedBelow(pid), oracle.maxDurableEp[pid]) + 1
								if exists && snap.localEpoch+1 > nextRB {
									nextRB = snap.localEpoch + 1
								}
								resp, rerr := adapter.ReclaimPartition(ctx, PartReclaimReq{
									PartitionID:       pid,
									ReclaimBelowEpoch: nextRB,
								})
								require.NoError(t, rerr, "%s: absent/reclaimed ReclaimPartition", stepDesc)
								require.True(t, resp.Reclaimed)
								break
							}
							ep := snap.localEpoch
							sub := rng.IntN(6)
							switch sub {
							case 0: // Happy-path reclaim (with concurrent live WriteProbe racing it)
								writeSeq++
								var wg sync.WaitGroup
								wg.Add(1)
								go func(seq int) {
									defer wg.Done()
									_ = adapter.WriteProbe(ctx, pid, ep, seq)
								}(writeSeq)
								resp, rerr := adapter.ReclaimPartition(ctx, PartReclaimReq{
									PartitionID:       pid,
									ReclaimBelowEpoch: ep + 1,
								})
								wg.Wait()
								require.NoError(t, rerr, "%s: happy ReclaimPartition", stepDesc)
								require.True(t, resp.Reclaimed)

							case 1: // Pre-WAL ctx cancel (must NOT brick partition)
								cctx, cancel := context.WithCancel(ctx)
								cancel()
								_, rerr := adapter.ReclaimPartition(cctx, PartReclaimReq{
									PartitionID:       pid,
									ReclaimBelowEpoch: ep + 1,
								})
								require.Error(t, rerr)

							case 2, 3, 4: // P0-1a/P0-1b/P0-3/P1-1 split-boundary race across all 4 interleavings
								mode := rng.IntN(4)
								useReset := rng.IntN(2) == 0
								runSplitBoundaryRace(t, ctx, adapter, pid, ep, false, mode, useReset, fmt.Sprintf("%s/reclaimRace(m=%d,rst=%v)", stepDesc, mode, useReset))

							case 5: // P0-2 committed no-op Reclaim (epoch bumped to ep+1 in hook before commit)
								if snap.frozen {
									break
								}
								require.NoError(t, adapter.FlushPending(ctx))
								if adapter.DeferApply() {
									adapter.PauseApply()
								}
								var once sync.Once
								adapter.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
									if rec.Type == wal.RecPartitionBatch {
										if env, derr := partition.DecodeEnvelope(rec.Payload, true); derr == nil && env.PartitionID == pid && partgroup.IsControlPayload(env.Payload) {
											once.Do(func() {
												adapter.BumpEpochDirectly(pid, ep+1)
											})
										}
									}
									return nil
								}))
								_, rerr := adapter.ReclaimPartition(ctx, PartReclaimReq{
									PartitionID:       pid,
									ReclaimBelowEpoch: ep + 1,
								})
								adapter.SetReplicationHook(nil)
								if adapter.DeferApply() {
									adapter.ResumeApply()
								}
								require.ErrorIs(t, rerr, ErrPartStaleEpoch, "%s: P0-2 committed no-op Reclaim must return ErrPartStaleEpoch", stepDesc)
							}

						case 4: // G1 -> G2 -> G1 bounce-back (InstallEmptySnap + ActivatePartition + MarkCPActivated)
							if exists && !snap.reclaimed {
								break
							}
							require.NoError(t, adapter.FlushPending(ctx))
							nextEp := max(adapter.ReclaimedBelow(pid), oracle.maxDurableEp[pid]) + 1
							snapSeqID++
							require.NoError(t, adapter.InstallEmptySnap(ctx, pid, nextEp, snapSeqID), "%s: bounce-back InstallEmptySnap", stepDesc)
							_, aerr := adapter.ActivatePartition(ctx, PartActivateReq{
								PartitionID: pid,
								Epoch:       nextEp,
								ExpectedSeq: 0,
							})
							require.NoError(t, aerr, "%s: bounce-back ActivatePartition", stepDesc)
							adapter.MarkCPActivated(pid, nextEp)

						case 5: // Stale control-op engine replay injection (Bug #2, Bug #4, P2-1 + partOpActivate twin)
							staleOps := []partControlOp{}
							if exists && snap.localEpoch.Valid() {
								ep := snap.localEpoch
								if snap.frozen {
									staleOps = append(staleOps,
										partControlOp{Op: partOpUnfreeze, ExpectedEpoch: max(ep-1, 1), NewEpoch: ep},
										partControlOp{Op: partOpActivate, Epoch: ep, ExpectedSeq: 0},
										partControlOp{Op: partOpInit, Epoch: ep},
										partControlOp{Op: partOpSnapInstall, SnapEpoch: ep, SnapSeq: 5, SnapDigest: 0xdeadbeef, ColdLogDigest: 0xcafebabe},
									)
								} else if snap.active {
									staleOps = append(staleOps,
										partControlOp{Op: partOpSnapInstall, SnapEpoch: ep, SnapSeq: 5, SnapDigest: 0xdeadbeef, ColdLogDigest: 0xcafebabe},
									)
								}
								if ep > 1 {
									staleOps = append(staleOps,
										partControlOp{Op: partOpSnapInstall, SnapEpoch: ep - 1, SnapSeq: 7, SnapDigest: 0x12345678, ColdLogDigest: 0x87654321},
										partControlOp{Op: partOpActivate, Epoch: ep - 1, ExpectedSeq: 9},
										partControlOp{Op: partOpInit, Epoch: ep - 1},
									)
								}
							} else if rb := adapter.ReclaimedBelow(pid); rb > 1 {
								staleOps = append(staleOps,
									partControlOp{Op: partOpSnapInstall, SnapEpoch: rb - 1, SnapSeq: 7, SnapDigest: 0xdeadbeef, ColdLogDigest: 0xcafebabe},
									partControlOp{Op: partOpActivate, Epoch: rb - 1, ExpectedSeq: 9},
									partControlOp{Op: partOpInit, Epoch: rb - 1},
								)
							}
							if len(staleOps) > 0 {
								chosen := staleOps[rng.IntN(len(staleOps))]
								err := adapter.InjectStaleControlToEngine(ctx, pid, chosen)
								require.NoError(t, err, "%s: stale op=%d replay must skip cleanly (not ErrNeedsCatchup)", stepDesc, chosen.Op)
							}

						case 6: // SyncPartitionsFromTable with mixed KV+Queue table
							tbl := NewTable()
							tbl.Shards[gid] = ShardRow{ShardID: gid, Kind: adapter.Kind()}
							otherKind := ShardKindQueue
							if adapter.Kind() == ShardKindQueue {
								otherKind = ShardKindKV
							}
							tbl.Shards[gid+1000] = ShardRow{ShardID: gid + 1000, Kind: otherKind}
							tbl.Partitions = map[partition.PartitionID]PartitionRow{
								999: {
									PartitionID:    999,
									Kind:           otherKind,
									OwnerGroupID:   gid + 1000,
									OwnershipEpoch: 1,
									OwnerActivated: true,
								},
							}
							for _, id := range partIDs {
								if s, ok := adapter.InspectPartition(id); ok && !s.reclaimed && s.localEpoch.Valid() {
									tbl.Partitions[id] = PartitionRow{
										PartitionID:    id,
										Kind:           adapter.Kind(),
										OwnerGroupID:   gid,
										OwnershipEpoch: s.localEpoch,
										OwnerActivated: s.cpActivatedEpoch >= s.localEpoch,
									}
								}
							}
							require.NoError(t, adapter.SyncPartitionsFromTable(tbl), "%s: SyncPartitionsFromTable", stepDesc)

						case 7: // Direct StagingReset recovery check (exercises P0-3 on QueueGroup)
							if !exists || snap.frozen || snap.reclaimed || !snap.active {
								break
							}
							runSplitBoundaryRace(t, ctx, adapter, pid, snap.localEpoch, rng.IntN(2) == 0, 2, true, stepDesc+"/resetRecovery")

						case 8: // FlushPending + idle quiesce check
							require.NoError(t, adapter.FlushPending(ctx), "%s: FlushPending", stepDesc)
						}

						// Drain pending applies so quiesced safety + liveness converse
						// invariants are strictly checked after every step!
						require.NoError(t, adapter.FlushPending(ctx), "%s: post-step FlushPending", stepDesc)
						require.NoError(t, oracle.checkQuiescedInvariants(t, adapter, partIDs, stepDesc, true))
					}

					// End-of-seed drain: reclaim all remaining partitions, flush, and
					// assert clean quiesced invariants with zero leaked writers or
					// orphaned applyQueue entries.
					require.NoError(t, adapter.FlushPending(ctx))
					for _, pid := range partIDs {
						nextRB := max(adapter.ReclaimedBelow(pid), oracle.maxDurableEp[pid]) + 1
						if s, ok := adapter.InspectPartition(pid); ok && s.localEpoch+1 > nextRB {
							nextRB = s.localEpoch + 1
						}
						_, err := adapter.ReclaimPartition(ctx, PartReclaimReq{
							PartitionID:       pid,
							ReclaimBelowEpoch: nextRB,
						})
						require.NoError(t, err, "end-of-seed reclaim part=%d", pid)
					}
					require.NoError(t, adapter.FlushPending(ctx))
					require.NoError(t, oracle.checkQuiescedInvariants(t, adapter, partIDs, "end-of-seed", true))
				})
			}
		})
	}
}

// TestPartControlFaultFuzzer_NegativeControls proves that the generic fuzzer's
// invariant oracle genuinely catches the exact P0-1a, P0-1b, and P0-3 defects
// rather than passing vacuously.
func TestPartControlFaultFuzzer_NegativeControls(t *testing.T) {
	ctx := context.Background()
	const pid partition.PartitionID = 101

	t.Run("Catches_P0_1a_LeakedFreezeLatch", func(t *testing.T) {
		a := newKVPartControlFuzzAdapter(t, 4901, false).(*kvPartControlFuzzAdapter)
		require.NoError(t, a.InitPartition(ctx, pid, 1))
		a.MarkCPActivated(pid, 1)

		// Inject the exact P0-1a bricked state: freezeFencing=true, freezeFenceLatched=true
		// at quiesce with zero pending Freeze ops in applyQueue.
		p := a.g.partition(pid)
		p.Mu.Lock()
		p.FreezeFencing = true
		p.FreezeFenceLatched = true
		p.Mu.Unlock()

		oracle := newPartControlFuzzOracle()
		err := oracle.checkQuiescedInvariants(t, a, []partition.PartitionID{pid}, "neg-P0-1a", true)
		require.Error(t, err, "oracle MUST catch P0-1a leaked freezeFencing/freezeFenceLatched")
		require.Contains(t, err.Error(), "BRICKED")

		// Clean up so t.Cleanup closes cleanly.
		p.ClearStuckFreezeFencing(false)
		require.NoError(t, oracle.checkQuiescedInvariants(t, a, []partition.PartitionID{pid}, "neg-P0-1a-cleaned", true))
	})

	t.Run("Catches_P0_1b_OrphanedApplyQueueEntryAboveDurableLSN", func(t *testing.T) {
		a := newKVPartControlFuzzAdapter(t, 4902, false).(*kvPartControlFuzzAdapter)
		require.NoError(t, a.InitPartition(ctx, pid, 1))
		a.MarkCPActivated(pid, 1)

		// Inject the exact P0-1b orphan: an applyQueue entry whose LSN > DurableLSN.
		orphanLSN := a.DurableLSN() + 10
		a.g.enqueueApplyEntry(kvGroupApplyEntry{
			lsn:       orphanLSN,
			partID:    pid,
			isControl: true,
			ctrl:      partControlOp{Op: partOpFreeze, FrozenEpoch: 1},
		})

		oracle := newPartControlFuzzOracle()
		err := oracle.checkQuiescedInvariants(t, a, []partition.PartitionID{pid}, "neg-P0-1b", true)
		require.Error(t, err, "oracle MUST catch P0-1b orphaned applyQueue entry above DurableLSN")
		require.Contains(t, err.Error(), "orphaned applyQueue entry")

		// Clean up via Truncate to DurableLSN.
		(&kvGroupStaging{group: a.g}).Truncate(a.DurableLSN())
		require.NoError(t, oracle.checkQuiescedInvariants(t, a, []partition.PartitionID{pid}, "neg-P0-1b-cleaned", true))
	})

	t.Run("Catches_P0_3_LeakedReclaimLatchOnQueueGroup", func(t *testing.T) {
		a := newQueuePartControlFuzzAdapter(t, 4903, false).(*queuePartControlFuzzAdapter)
		defer a.Close()
		require.NoError(t, a.InitPartition(ctx, pid, 1))
		a.MarkCPActivated(pid, 1)

		p := a.g.partition(pid)
		p.Mu.Lock()
		p.ReclaimFencing = true
		p.ReclaimFenceLatched = true
		p.Mu.Unlock()

		oracle := newPartControlFuzzOracle()
		err := oracle.checkQuiescedInvariants(t, a, []partition.PartitionID{pid}, "neg-P0-3", true)
		require.Error(t, err, "oracle MUST catch P0-3 leaked reclaimFencing/reclaimFenceLatched")
		require.Contains(t, err.Error(), "BRICKED")

		// StagingReset must clear it and satisfy the oracle!
		require.True(t, a.StagingReset(a.g.AppliedGroupLSN.Load()))
		require.NoError(t, oracle.checkQuiescedInvariants(t, a, []partition.PartitionID{pid}, "neg-P0-3-cleaned", true))
	})
}
