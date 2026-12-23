package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// -----------------------------------------------------------------------------
// Raw Pebble bijection & coldlog payload verifier (Rule #7)
// -----------------------------------------------------------------------------

type rawColdStats struct {
	orderKeys       int
	exactKeys       int
	eligibilityKeys int
	liveExactKeys   int
}

func requireRawPebbleColdBijection(t *testing.T, p *queueGroupPartition) rawColdStats {
	t.Helper()
	require.NotNil(t, p)
	require.NotNil(t, p.pebbleHandle, "expected Pebble-backed partition")
	require.NotNil(t, p.coldLog, "expected coldlog store")

	snap, err := p.pebbleHandle.NewSnapshot()
	require.NoError(t, err)
	defer func() { _ = snap.Close() }()

	type orderRec struct {
		qID     uint64
		atMS    int64
		itemKey stqueue.ItemKey
		val     coldstore.OrderValue
	}
	type exactRec struct {
		qID     uint64
		itemKey stqueue.ItemKey
		enqSeq  uint64
		val     coldstore.ExactItemValue
	}

	bulkCancels := make(map[uint64]uint64)
	windowedBulkCancels := make(map[uint64][]coldstore.WindowedBulkCancel)
	var orders []orderRec
	var exacts []exactRec
	eligQueues := make(map[uint64]struct{})

	it, err := snap.NewIter(nil, nil)
	require.NoError(t, err)
	for ok := it.First(); ok; ok = it.Next() {
		lk := it.LogicalKey()
		v, verr := it.ValueAndErr()
		require.NoError(t, verr)
		if len(lk) == 0 {
			continue
		}
		switch lk[0] {
		case coldstore.FamilyOrder:
			qID, atMS, ik, derr := coldstore.DecodeOrderKey(lk)
			require.NoError(t, derr)
			ov, derr := coldstore.DecodeOrderVal(v)
			require.NoError(t, derr)
			orders = append(orders, orderRec{qID: qID, atMS: atMS, itemKey: ik, val: ov})
		case coldstore.FamilyEligibility:
			require.GreaterOrEqual(t, len(lk), 1+8+8)
			qID := uint64(0)
			// FamilyEligibility key: [0x7A][atMS:8][queueID:8]
			for b := range 8 {
				qID = (qID << 8) | uint64(lk[1+8+b])
			}
			eligQueues[qID] = struct{}{}
		case coldstore.FamilyExactItem:
			ik, enqSeq, derr := coldstore.DecodeExactItemKey(lk)
			require.NoError(t, derr)
			ev, derr := coldstore.DecodeExactItemVal(v)
			require.NoError(t, derr)
			exacts = append(exacts, exactRec{qID: ev.QueueID, itemKey: ik, enqSeq: enqSeq, val: ev})
		case coldstore.FamilyMeta:
			if len(lk) >= 2 {
				switch lk[1] {
				case 0x02:
					require.Fail(t, "unexpected removed 0x7C|0x02 group cancel tombstone in snapshot")
				case coldstore.MetaSubtypeBulkCancel:
					qID, derr := coldstore.DecodeBulkCancelKey(lk)
					require.NoError(t, derr)
					seq, derr := coldstore.DecodeCancelVal(v)
					require.NoError(t, derr)
					if seq > bulkCancels[qID] {
						bulkCancels[qID] = seq
					}
				case coldstore.MetaSubtypeWindowedBulkCancel:
					qID, cancelSeq, derr := coldstore.DecodeWindowedBulkCancelKey(lk)
					require.NoError(t, derr)
					startMS, endMS, derr := coldstore.DecodeWindowedBulkCancelVal(v)
					require.NoError(t, derr)
					windowedBulkCancels[qID] = append(windowedBulkCancels[qID], coldstore.WindowedBulkCancel{
						QueueID:   qID,
						StartMS:   startMS,
						EndMS:     endMS,
						CancelSeq: cancelSeq,
					})
				}
			}
		}
	}
	require.NoError(t, it.Error())
	require.NoError(t, it.Close())

	type exactKeyID struct {
		qID     uint64
		itemKey stqueue.ItemKey
		enqSeq  uint64
	}
	exactByID := make(map[exactKeyID]exactRec, len(exacts))
	for _, ex := range exacts {
		k := exactKeyID{qID: ex.qID, itemKey: ex.itemKey, enqSeq: ex.enqSeq}
		_, dup := exactByID[k]
		require.False(t, dup, "duplicate exact key %+v", k)
		exactByID[k] = ex
	}

	orderByExact := make(map[exactKeyID]orderRec, len(orders))
	for _, o := range orders {
		k := exactKeyID{qID: o.qID, itemKey: o.itemKey, enqSeq: o.val.EnqueueSeq}
		ex, ok := exactByID[k]
		require.True(t, ok, "0x79 order row missing matching 0x7B exact row: qID=%d enqSeq=%d", o.qID, o.val.EnqueueSeq)
		require.Equal(t, o.atMS, ex.val.AtMS, "0x79/0x7B AtMS mismatch for qID=%d enqSeq=%d", o.qID, o.val.EnqueueSeq)
		require.Equal(t, o.val.Ref, ex.val.Ref, "0x79/0x7B PayloadRef mismatch for qID=%d enqSeq=%d", o.qID, o.val.EnqueueSeq)
		orderByExact[k] = o
	}

	var liveExact int
	liveQueues := make(map[uint64]struct{})
	for k, ex := range exactByID {
		_, hasOrder := orderByExact[k]
		require.True(t, hasOrder, "0x7B exact row missing matching 0x79 order row: qID=%d enqSeq=%d", ex.qID, ex.enqSeq)
		canceled := isExactItemCanceled(ex.qID, ex.val.GroupID, ex.enqSeq, ex.val.Flags, bulkCancels, windowedBulkCancels)
		if !canceled {
			liveExact++
			liveQueues[ex.qID] = struct{}{}
			if ex.val.Ref.SegmentID != 0 {
				_, ok := p.coldLog.SegmentInfo(ex.val.Ref.SegmentID)
				require.True(t, ok, "live 0x7B references missing coldlog segment %d", ex.val.Ref.SegmentID)
				// Verify physical payload readability and CRC integrity.
				rec, rerr := p.coldLog.ReadRecord(context.Background(), 0, ex.val.Ref)
				require.NoError(t, rerr, "live 0x7B coldlog payload read failed for seg=%d off=%d", ex.val.Ref.SegmentID, ex.val.Ref.Offset)
				require.NotEmpty(t, rec.Payload)
			}
		}
	}
	for qID := range liveQueues {
		_, ok := eligQueues[qID]
		require.True(t, ok, "queue %d with live 0x7B items missing 0x7A eligibility row", qID)
	}

	return rawColdStats{
		orderKeys:       len(orders),
		exactKeys:       len(exacts),
		eligibilityKeys: len(eligQueues),
		liveExactKeys:   liveExact,
	}
}

func openOSColdDirQGroupNode(
	t *testing.T,
	groupID uint32,
	nodeID string,
	clk *sim.SimClock,
	backing *testQGroupBacking,
	coldDir string,
	opts testQGroupOpts,
) *testQGroupNode {
	t.Helper()
	if backing == nil {
		backing = newTestQGroupBacking(uint64(groupID)*1000 + uint64(len(nodeID))*37 + 19)
	}
	w, err := wal.Open(backing.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)

	readPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{MaxNodeBytes: 4 << 20})
	require.NoError(t, err)
	cfg := QueueGroupConfig{
		GroupID:            groupID,
		NodeID:             nodeID,
		Clock:              clk,
		WALCoord:           wc,
		WAL:                w,
		MetaFS:             backing.metaFS,
		ColdLogDir:         coldDir,
		ColdLogSegmentSize: opts.coldLogSegmentSize,
		DirectColdLeadMS:   opts.directColdLeadMS,
		HotHeadMaxItems:    opts.hotHeadMaxItems,
		DeferEngineApply:   opts.deferEngineApply,
		CommitTracking:     opts.commitTracking,
		StartFenced:        opts.startFenced,
		InitialRole:        opts.initialRole,
		ReadyHub:           opts.readyHub,
		ArenaBudget:        queueengine.NewElasticArenaBudget(queueengine.ArenaBudgetConfig{TotalBytes: 64 << 20}),
		ReadBufferPool:     readPool,
	}

	var (
		pool    *pebblepool.Pool
		memPool *pebblepool.MemPool
	)
	if opts.usePebble {
		pool, err = pebblepool.Open(pebblepool.PoolConfig{
			Dir:           fmt.Sprintf("qpool-%s-%d", nodeID, groupID),
			FS:            backing.pebbleFS,
			Class:         pebblepool.ClassQueue,
			NumDBs:        1,
			MemTableBytes: 1 << 20,
			Clock:         clk,
		})
		require.NoError(t, err)
		cfg.PebbleDB = pool.DBForGroup(groupID)
		cfg.PebbleFS = backing.pebbleFS
		cfg.SnapshotDir = fmt.Sprintf("shard-%d/queue", groupID)
	} else {
		memPool, err = pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		require.NoError(t, err)
		cfg.MemDB = memPool.DBForGroup(groupID)
	}

	g, err := OpenQueueGroup(cfg)
	require.NoError(t, err)
	return &testQGroupNode{
		nodeID:  nodeID,
		groupID: groupID,
		backing: backing,
		wal:     w,
		wc:      wc,
		pool:    pool,
		memPool: memPool,
		group:   g,
	}
}

// -----------------------------------------------------------------------------
// 1. A15: SyncPartitionsFromTable NeedsCatchup Guard
// -----------------------------------------------------------------------------

func TestQueueGroupSyncPartitionsFromTableNeedsCatchupGuard(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_768_000_000, 0))
	const groupID uint32 = 940

	node := openTestQGroupNode(t, groupID, "q-a15", clk, nil, testQGroupOpts{usePebble: true})
	defer node.close()
	g := node.group

	// Transition into NeedsCatchup == true with Installing == false, Wiping == false.
	require.NoError(t, g.WipeForInstall())
	require.True(t, g.rt.Installing())
	g.AbortSnapshotInstall()

	require.True(t, g.NeedsCatchup())
	require.False(t, g.rt.Installing())
	require.False(t, g.rt.Wiping())
	require.Empty(t, g.sortedPartitionsSnapshot())

	// Explicit queue partition table must be a no-op while NeedsCatchup == true.
	explicitTbl := makeQueueGroupTestTable(groupID, "q-a15", []string{"q-a15"}, map[partition.PartitionID]partition.OwnershipEpoch{
		11: 1,
		12: 2,
	}, true)
	require.NoError(t, g.SyncPartitionsFromTable(explicitTbl))
	require.Empty(t, g.sortedPartitionsSnapshot(), "SyncPartitionsFromTable(explicit) must not create partitions while NeedsCatchup")
	require.Zero(t, g.meta.CPKnownEpochFor(11))
	require.Zero(t, g.meta.CPActivatedEpochFor(11))

	// Legacy table without PartitionRows must also be a no-op while NeedsCatchup == true.
	legacyTbl := makeQueueGroupTestTable(groupID, "q-a15", []string{"q-a15"}, nil, true)
	legacyTbl.Partitions = nil
	require.NoError(t, g.SyncPartitionsFromTable(legacyTbl))
	require.Empty(t, g.sortedPartitionsSnapshot(), "SyncPartitionsFromTable(legacy) must not create default partition while NeedsCatchup")
}

// -----------------------------------------------------------------------------
// 2. S-Fuzz-3: Single-Cut x Live Partition Move + MoveDst Crash Before Cut
// -----------------------------------------------------------------------------

func TestQueueGroupSingleCutLiveMoveSnapshotAndDstCrash(t *testing.T) {
	ctx := t.Context()
	clk := sim.NewSimClock(time.Unix(1_768_100_000, 0))
	const (
		srcGroupID uint32                   = 941
		dstGroupID uint32                   = 942
		partID     partition.PartitionID    = 77
		srcEpoch   partition.OwnershipEpoch = 1
		dstEpoch   partition.OwnershipEpoch = 2
	)

	opts := testQGroupOpts{
		usePebble:          true,
		coldLogSegmentSize: 16 << 10,
		directColdLeadMS:   60_000,
		hotHeadMaxItems:    4,
	}

	srcDir := t.TempDir()
	src := openOSColdDirQGroupNode(t, srcGroupID, "move-src", clk, nil, srcDir, opts)
	defer src.close()
	require.NoError(t, src.group.InitPartition(ctx, partID, srcEpoch))
	src.group.MarkCPActivated(partID, srcEpoch)

	ptr1 := makeTestPtr(1, 1)
	ptr2 := makeTestPtr(2, 1)
	ptr3 := makeTestPtr(3, 1)
	grp1 := makeTestGroup(1)
	grp2 := makeTestGroup(2)
	grp3 := makeTestGroup(3)

	baseTime := clk.NowMS()
	expected := make(map[string][]byte)

	enqueueJob := func(g *QueueGroup, ep partition.OwnershipEpoch, ptr stqueue.PointerKey, grp [16]byte, id string, atMS int64, finalizeOnEmpty bool, bodyTag byte) {
		payload := bytes.Repeat([]byte{bodyTag}, 1024)
		req := stqueue.EnqueueReq{
			Pointer:         ptr,
			ItemID:          []byte(id),
			GroupID:         grp,
			AtMS:            atMS,
			Payload:         payload,
			FinalizeOnEmpty: finalizeOnEmpty,
		}
		_, err := g.Enqueue(ctx, partID, ep, req)
		require.NoError(t, err)
		expected[id] = payload
	}

	// Phase 1: Populate 60 cold jobs across 3 pointers & groups (with FinalizeOnEmpty on grp2).
	for i := range 20 {
		enqueueJob(src.group, srcEpoch, ptr1, grp1, fmt.Sprintf("p1-%02d", i), baseTime+120_000+int64(i*10), false, byte('A'+i%26))
	}
	for i := range 20 {
		enqueueJob(src.group, srcEpoch, ptr2, grp2, fmt.Sprintf("p2-%02d", i), baseTime+120_000+int64(i*10), true, byte('a'+i%26))
	}
	for i := range 20 {
		enqueueJob(src.group, srcEpoch, ptr3, grp3, fmt.Sprintf("p3-%02d", i), baseTime+120_000+int64(i*10), false, byte('0'+i%10))
	}
	require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))
	_, err := src.group.Checkpoint(ctx)
	require.NoError(t, err)

	// Phase 2: Mutate cold state on MoveSrc WITHOUT calling Checkpoint so the
	// Single-Cut overlay (activeCut / PendingCutSize) holds deferred deletes,
	// requeues, CancelGroup (preserving ItemFlagFinalize), and CancelPointer.
	clk.Advance(130 * time.Second)
	claimResp, err := src.group.ClaimBatch(ctx, partID, srcEpoch, queueengine.ClaimBatchReq{
		Pointer:    ptr1,
		MaxItems:   10,
		LeaseTTLMS: 30_000,
		ClientID:   "worker-src",
	})
	require.NoError(t, err)
	require.Len(t, claimResp.Items, 10)
	for i, ci := range claimResp.Items {
		id := string(ci.ItemID)
		if i < 6 {
			require.NoError(t, src.group.AckLease(ctx, partID, srcEpoch, queueengine.AckLeaseReq{
				ItemKey:  ci.ItemKey,
				Token:    ci.Token,
				ClientID: "worker-src",
			}))
			delete(expected, id)
		} else {
			newPayload := bytes.Repeat([]byte{'R'}, 1024)
			require.NoError(t, src.group.Requeue(ctx, partID, srcEpoch, queueengine.RequeueReq{
				ItemKey:        ci.ItemKey,
				Token:          ci.Token,
				NewAtMS:        clk.NowMS() + 300_000 + int64(i*10),
				ReplacePayload: true,
				Payload:        newPayload,
				ClientID:       "worker-src",
			}))
			expected[id] = newPayload
		}
	}

	// Claim one FinalizeOnEmpty item of grp2 to arm FinalizeOnEmpty run tracking,
	// then CancelGroup grp2 (cancels all remaining normal grp2 items and triggers
	// a system ItemFlagFinalize item on FinalizePointer(ptr2.Scope)) and CancelPointer ptr3.
	grp2StartResp, err := src.group.ClaimBatch(ctx, partID, srcEpoch, queueengine.ClaimBatchReq{
		Pointer:    ptr2,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		ClientID:   "worker-grp2-arm",
	})
	require.NoError(t, err)
	require.Len(t, grp2StartResp.Items, 1)
	require.NoError(t, src.group.CancelGroup(ctx, partID, srcEpoch, stqueue.CancelGroupReq{
		GroupID: grp2,
	}))
	for i := range 20 {
		delete(expected, fmt.Sprintf("p2-%02d", i))
	}
	finPtr := stqueue.FinalizePointer(ptr2.Scope)
	finItemID := string(stqueue.FinalizeItemID(grp2))
	require.NoError(t, src.group.CancelPointer(ctx, partID, srcEpoch, ptr3))
	for i := range 20 {
		delete(expected, fmt.Sprintf("p3-%02d", i))
	}

	// Enqueue new cold + hot jobs on top of the active Single-Cut overlay.
	for i := range 8 {
		enqueueJob(src.group, srcEpoch, ptr1, grp1, fmt.Sprintf("p1-cold-new-%02d", i), clk.NowMS()+250_000+int64(i*10), false, 'N')
	}
	for i := range 4 {
		enqueueJob(src.group, srcEpoch, ptr1, grp1, fmt.Sprintf("p1-hot-new-%02d", i), clk.NowMS()+1_000+int64(i*10), false, 'H')
	}
	require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

	srcPart := src.group.partition(partID)
	require.NotNil(t, srcPart)
	require.Positive(t, srcPart.qv2.PendingCutSize(), "expected non-empty Single-Cut overlay before partition move snapshot export")

	// Phase 3: Export live partition move snapshot while PendingCutSize > 0 and install on MoveDst.
	dstDir := t.TempDir()
	dstBacking := newTestQGroupBacking(942_001)
	dst := openOSColdDirQGroupNode(t, dstGroupID, "move-dst", clk, dstBacking, dstDir, opts)
	defer func() {
		if dst != nil {
			dst.close()
		}
	}()

	readReq := PartSnapReadReq{
		PartitionID:    partID,
		OwnershipEpoch: srcEpoch,
		MaxBytes:       32 << 10,
	}
	var snapID uint64
	var snapSeq partition.PartitionSeq
	var chunkIdx uint64
	for {
		resp, rerr := src.group.ReadPartitionSnapshotChunk(ctx, readReq)
		require.NoError(t, rerr)
		snapID = resp.SnapID
		snapSeq = resp.SnapSeq
		_, ierr := dst.group.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: dstEpoch,
			TargetGen:     1,
			SnapID:        resp.SnapID,
			SnapSeq:       resp.SnapSeq,
			ChunkIndex:    chunkIdx,
			Entries:       resp.Entries,
			Final:         resp.Done,
		})
		require.NoError(t, ierr)
		chunkIdx++
		if resp.Done {
			break
		}
		readReq.SnapID = resp.SnapID
		readReq.Cursor = resp.NextCursor
	}
	src.group.ClosePartitionSnapshotSession(snapID)

	_, err = dst.group.ActivatePartition(ctx, PartActivateReq{
		PartitionID: partID,
		Epoch:       dstEpoch,
		ExpectedSeq: snapSeq,
	}, nil)
	require.NoError(t, err)
	dst.group.MarkCPActivated(partID, dstEpoch)
	require.NoError(t, dst.group.FlushPendingReplicatedContext(ctx))

	// Phase 4A: Simulate MoveDst crashing immediately after snapshot import + activation
	// BEFORE any Checkpoint / CommitCheckpointCut on MoveDst, then reopen.
	dst.close()
	dst = openOSColdDirQGroupNode(t, dstGroupID, "move-dst", clk, dstBacking, dstDir, opts)
	dst.group.MarkCPActivated(partID, dstEpoch)
	dstPart := dst.group.partition(partID)
	require.NotNil(t, dstPart)
	requireRawPebbleColdBijection(t, dstPart)

	// Phase 4B: Perform new cold mutations on MoveDst (populating MoveDst's Single-Cut overlay
	// WITHOUT calling Checkpoint / CommitCheckpointCut), then crash & reopen MoveDst!
	clk.Advance(10 * time.Second)
	dstClaimResp, err := dst.group.ClaimBatch(ctx, partID, dstEpoch, queueengine.ClaimBatchReq{
		Pointer:    ptr1,
		MaxItems:   8,
		LeaseTTLMS: 30_000,
		ClientID:   "worker-dst-1",
	})
	require.NoError(t, err)
	require.NotEmpty(t, dstClaimResp.Items)
	for i, ci := range dstClaimResp.Items {
		id := string(ci.ItemID)
		if i%2 == 0 {
			require.NoError(t, dst.group.AckLease(ctx, partID, dstEpoch, queueengine.AckLeaseReq{
				ItemKey:  ci.ItemKey,
				Token:    ci.Token,
				ClientID: "worker-dst-1",
			}))
			delete(expected, id)
		} else {
			newPayload := bytes.Repeat([]byte{'D'}, 1024)
			require.NoError(t, dst.group.Requeue(ctx, partID, dstEpoch, queueengine.RequeueReq{
				ItemKey:        ci.ItemKey,
				Token:          ci.Token,
				NewAtMS:        clk.NowMS() + 400_000 + int64(i*10),
				ReplacePayload: true,
				Payload:        newPayload,
				ClientID:       "worker-dst-1",
			}))
			expected[id] = newPayload
		}
	}
	enqueueJob(dst.group, dstEpoch, ptr1, grp1, "dst-post-move-cold-1", clk.NowMS()+350_000, false, 'X')
	require.NoError(t, dst.group.FlushPendingReplicatedContext(ctx))
	require.Positive(t, dstPart.qv2.PendingCutSize(), "expected non-empty Single-Cut overlay on MoveDst before crash")

	// Crash MoveDst WITHOUT calling Checkpoint() / CommitCheckpointCut!
	dst.close()
	dst = openOSColdDirQGroupNode(t, dstGroupID, "move-dst", clk, dstBacking, dstDir, opts)
	dst.group.MarkCPActivated(partID, dstEpoch)
	dstPart = dst.group.partition(partID)
	require.NotNil(t, dstPart)
	requireRawPebbleColdBijection(t, dstPart)

	// Phase 5: Advance clock past all scheduled timestamps and drain every remaining job
	// on MoveDst, verifying exact set equality (zero lost, zero duplicated, zero resurrected).
	clk.Advance(600 * time.Second)
	seen := make(map[string][]byte, len(expected))
	sawFinalize := false
	for _, ptr := range []stqueue.PointerKey{ptr1, ptr2, ptr3, finPtr} {
		for {
			resp, cerr := dst.group.ClaimBatch(ctx, partID, dstEpoch, queueengine.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   16,
				LeaseTTLMS: 30_000,
				ClientID:   "worker-drain",
			})
			require.NoError(t, cerr)
			if len(resp.Items) == 0 {
				break
			}
			for _, ci := range resp.Items {
				id := string(ci.ItemID)
				if id == finItemID {
					require.False(t, sawFinalize, "duplicate delivery of finalize item")
					require.NotZero(t, ci.Flags&stqueue.ItemFlagFinalize, "finalize item missing ItemFlagFinalize")
					sawFinalize = true
				} else {
					_, dup := seen[id]
					require.False(t, dup, "duplicate delivery of %s after MoveDst crash", id)
					wantPayload, want := expected[id]
					require.True(t, want, "unexpected/resurrected item %s delivered after MoveDst crash", id)
					require.Equal(t, wantPayload, ci.Payload, "payload mismatch for %s", id)
					seen[id] = ci.Payload
				}
				require.NoError(t, dst.group.AckLease(ctx, partID, dstEpoch, queueengine.AckLeaseReq{
					ItemKey:  ci.ItemKey,
					Token:    ci.Token,
					ClientID: "worker-drain",
				}))
			}
		}
	}
	require.Len(t, seen, len(expected), "missing jobs after MoveDst crash/reopen")
	require.True(t, sawFinalize, "ItemFlagFinalize job triggered by CancelGroup(grp2) must survive Single-Cut move + MoveDst crash")

	// End-of-test drain & resource-return gate (Rule #2).
	// Advance clock past RelocateIdleAge (10s) so RunColdGC sweeps lazy-canceled
	// 0x79/0x7B rows and recycles every remaining sealed segment.
	require.NoError(t, dst.group.FlushPendingReplicatedContext(ctx))
	for range 4 {
		clk.Advance(15 * time.Second)
		_, err = dst.group.Checkpoint(ctx)
		require.NoError(t, err)
		_, err = dst.group.RunColdGC(ctx, 0)
		require.NoError(t, err)
	}

	require.Zero(t, dstPart.qv2.PendingCutSize())
	afterStats := requireRawPebbleColdBijection(t, dstPart)
	require.Zero(t, afterStats.liveExactKeys, "expected zero live 0x7B exact keys after drain")
	require.Zero(t, afterStats.orderKeys, "expected zero 0x79 order keys after drain")
	require.Zero(t, afterStats.exactKeys, "expected zero 0x7B exact keys after drain")
	require.Zero(t, afterStats.eligibilityKeys, "expected zero 0x7A eligibility keys after drain")
	require.Zero(t, dstPart.coldStore.DiskStats().SealedSegments, "expected zero sealed coldlog garbage segments after drain")
}

// -----------------------------------------------------------------------------
// 2B. S-Fuzz-3: Checkpoint vs Staged Import Sidecar Race & Orphan part-N Cleanup
// -----------------------------------------------------------------------------

func TestQueueGroupCheckpointVsStagedImportSidecarRaceAndOrphanCleanup(t *testing.T) {
	ctx := t.Context()

	t.Run("checkpoint_vs_staged_import_swap_race", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_200_000, 0))
		const (
			srcGID uint32                   = 943
			dstGID uint32                   = 944
			partID partition.PartitionID    = 81
			epoch  partition.OwnershipEpoch = 2
		)
		opts := testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 16 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    4,
		}
		src := openOSColdDirQGroupNode(t, srcGID, "race-src", clk, nil, t.TempDir(), opts)
		defer src.close()
		require.NoError(t, src.group.InitPartition(ctx, partID, epoch))
		src.group.MarkCPActivated(partID, epoch)

		dstDir := t.TempDir()
		dst := openOSColdDirQGroupNode(t, dstGID, "race-dst", clk, nil, dstDir, opts)
		defer dst.close()

		// Seed initial jobs on src and prepare a sibling active partition on dst so
		// Checkpoint() always performs real Pebble + sidecar writes.
		require.NoError(t, dst.group.InitPartition(ctx, 99, 1))
		dst.group.MarkCPActivated(99, 1)
		_, err := dst.group.Enqueue(ctx, 99, 1, makeTestEnqueueReq(makeTestPtr(99, 1), "sib-0", clk.NowMS()+10_000, bytes.Repeat([]byte("s"), 512)))
		require.NoError(t, err)

		stop := make(chan struct{})
		var ckptErr atomic.Pointer[error]
		var ckptRuns atomic.Int64
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, cerr := dst.group.Checkpoint(ctx); cerr != nil {
					e := cerr
					ckptErr.CompareAndSwap(nil, &e)
					return
				}
				ckptRuns.Add(1)
			}
		})

		var lastSnapSeq partition.PartitionSeq
		for round := 1; round <= 10; round++ {
			ptr := makeTestPtr(81, 1)
			for j := range 4 {
				_, eerr := src.group.Enqueue(ctx, partID, epoch, makeTestEnqueueReq(
					ptr,
					fmt.Sprintf("r%d-j%d", round, j),
					clk.NowMS()+600_000+int64(round*100+j),
					bytes.Repeat([]byte{byte('a' + round)}, 1024),
				))
				require.NoError(t, eerr)
			}
			require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

			readReq := PartSnapReadReq{
				PartitionID:    partID,
				OwnershipEpoch: epoch,
				MaxBytes:       16 << 10,
			}
			var chunks []PartSnapInstallReq
			var snapID uint64
			for {
				resp, rerr := src.group.ReadPartitionSnapshotChunk(ctx, readReq)
				require.NoError(t, rerr)
				snapID = resp.SnapID
				lastSnapSeq = resp.SnapSeq
				chunks = append(chunks, PartSnapInstallReq{
					PartitionID:   partID,
					ExpectedEpoch: epoch,
					TargetGen:     uint64(round),
					SnapID:        resp.SnapID,
					SnapSeq:       resp.SnapSeq,
					ChunkIndex:    uint64(len(chunks)),
					Entries:       resp.Entries,
					Final:         resp.Done,
				})
				if resp.Done {
					break
				}
				readReq.SnapID = resp.SnapID
				readReq.Cursor = resp.NextCursor
			}
			for _, ch := range chunks {
				_, serr := dst.group.StagePartitionSnapshotChunk(ctx, ch)
				require.NoError(t, serr)
			}
			src.group.ClosePartitionSnapshotSession(snapID)
		}

		close(stop)
		wg.Wait()
		if ep := ckptErr.Load(); ep != nil {
			require.NoError(t, *ep, "concurrent Checkpoint must never fail during staged partition swap")
		}
		require.Positive(t, ckptRuns.Load())

		// Verify final sidecar & checkpoint match the last staged import and no orphan dirs exist.
		part := dst.group.partition(partID)
		require.NotNil(t, part)
		_, ckptSeq, _, hasMeta, rerr := readQGroupCkptMeta(part.partFS)
		require.NoError(t, rerr)
		require.True(t, hasMeta)
		require.GreaterOrEqual(t, ckptSeq, lastSnapSeq)
		require.Equal(t, lastSnapSeq, part.qv2.CheckpointSeq())

		entries, derr := os.ReadDir(dstDir)
		require.NoError(t, derr)
		for _, e := range entries {
			require.NotContains(t, e.Name(), ".stage-")
			require.NotContains(t, e.Name(), ".old-")
		}
	})

	t.Run("aborted_install_post_swap_removes_orphan_part_dir", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_210_000, 0))
		const (
			srcGID uint32                   = 945
			dstGID uint32                   = 946
			partID partition.PartitionID    = 82
			epoch  partition.OwnershipEpoch = 2
		)
		opts := testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 16 << 10,
			directColdLeadMS:   60_000,
		}
		src := openOSColdDirQGroupNode(t, srcGID, "abort-src", clk, nil, t.TempDir(), opts)
		defer src.close()
		require.NoError(t, src.group.InitPartition(ctx, partID, epoch))
		src.group.MarkCPActivated(partID, epoch)
		for i := range 6 {
			_, err := src.group.Enqueue(ctx, partID, epoch, makeTestEnqueueReq(makeTestPtr(82, 1), fmt.Sprintf("j-%d", i), clk.NowMS()+600_000, bytes.Repeat([]byte("z"), 1024)))
			require.NoError(t, err)
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

		dstDir := t.TempDir()
		dst := openOSColdDirQGroupNode(t, dstGID, "abort-dst", clk, nil, dstDir, opts)
		defer dst.close()

		// Inject a failure right after swapStagedPartColdLogFS (before importer.Finish).
		injected := errors.New("injected importer finish failure")
		hook := func() error { return injected }
		dst.group.beforePartImportFinishHook.Store(&hook)

		resp, err := src.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: epoch,
			MaxBytes:       4 << 20,
		})
		require.NoError(t, err)
		require.True(t, resp.Done)

		_, err = dst.group.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: epoch,
			TargetGen:     1,
			SnapID:        resp.SnapID,
			SnapSeq:       resp.SnapSeq,
			Entries:       resp.Entries,
			Final:         true,
		})
		require.ErrorIs(t, err, injected)
		src.group.ClosePartitionSnapshotSession(resp.SnapID)

		// Must leave ZERO part-82, part-82.stage-*, or part-82.old-* orphan directories!
		entries, derr := os.ReadDir(dstDir)
		require.NoError(t, derr)
		require.Empty(t, entries, "aborted post-swap install must not leak orphan part-N directories")
	})

	t.Run("deferred_reclaim_with_aborted_staging_install_no_orphan_part_dir", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_220_000, 0))
		const (
			srcGID uint32                = 947
			dstGID uint32                = 948
			partID partition.PartitionID = 83
		)
		opts := testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 16 << 10,
			directColdLeadMS:   60_000,
		}
		src := openOSColdDirQGroupNode(t, srcGID, "reclaim-src", clk, nil, t.TempDir(), opts)
		defer src.close()
		require.NoError(t, src.group.InitPartition(ctx, partID, 2))
		src.group.MarkCPActivated(partID, 2)
		for i := range 8 {
			_, err := src.group.Enqueue(ctx, partID, 2, makeTestEnqueueReq(makeTestPtr(83, 1), fmt.Sprintf("r-%d", i), clk.NowMS()+600_000, bytes.Repeat([]byte("q"), 1024)))
			require.NoError(t, err)
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

		dstDir := t.TempDir()
		dst := openOSColdDirQGroupNode(t, dstGID, "reclaim-dst", clk, nil, dstDir, opts)
		defer dst.close()
		require.NoError(t, dst.group.InitPartition(ctx, partID, 1))
		dst.group.MarkCPActivated(partID, 1)
		for i := range 4 {
			_, err := dst.group.Enqueue(ctx, partID, 1, makeTestEnqueueReq(makeTestPtr(83, 1), fmt.Sprintf("old-%d", i), clk.NowMS()+600_000, bytes.Repeat([]byte("o"), 1024)))
			require.NoError(t, err)
		}
		require.NoError(t, dst.group.FlushPendingReplicatedContext(ctx))

		// Pin a group snapshot so ReclaimPartition defers closing/removing part-83.
		_, _, _, unpin, err := dst.group.PinSnapshotWithHandle(0)
		require.NoError(t, err)

		recResp, err := dst.group.ReclaimPartition(ctx, PartReclaimReq{
			PartitionID:       partID,
			ReclaimBelowEpoch: 2,
		})
		require.NoError(t, err)
		require.True(t, recResp.Reclaimed)

		// Start a non-final bounce-back staging install chunk 0 (creates part-83.stage-S).
		firstChunk, err := src.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: 2,
			MaxBytes:       1024,
		})
		require.NoError(t, err)
		require.False(t, firstChunk.Done)
		_, err = dst.group.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: 2,
			TargetGen:     1,
			SnapID:        firstChunk.SnapID,
			SnapSeq:       firstChunk.SnapSeq,
			ChunkIndex:    0,
			Entries:       firstChunk.Entries,
			Final:         false,
		})
		require.NoError(t, err)
		src.group.ClosePartitionSnapshotSession(firstChunk.SnapID)

		// Unpin group snapshot -> finalizeDeferredReclaimedColdLog must remove old part-83
		// even though an isolated staging install is in part-83.stage-S!
		unpin()

		// Now expire/abort the staging install.
		clk.Advance(partSnapSessionIdleTTL + time.Second)
		dst.group.EvictExpiredMigrationSessions()

		entries, derr := os.ReadDir(dstDir)
		require.NoError(t, derr)
		require.Empty(t, entries, "reclaimed part-83 and aborted staging dir must both be cleaned up")
	})

	t.Run("aborted_group_catchup_install_and_reopen_sweep_orphans", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_230_000, 0))
		const (
			srcGID uint32                = 949
			dstGID uint32                = 950
			partID partition.PartitionID = 84
		)
		opts := testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 16 << 10,
			directColdLeadMS:   60_000,
		}
		src := openOSColdDirQGroupNode(t, srcGID, "grp-abort-src", clk, nil, t.TempDir(), opts)
		defer src.close()
		require.NoError(t, src.group.InitPartition(ctx, partID, 1))
		src.group.MarkCPActivated(partID, 1)
		for i := range 6 {
			_, err := src.group.Enqueue(ctx, partID, 1, makeTestEnqueueReq(makeTestPtr(84, 1), fmt.Sprintf("g-%d", i), clk.NowMS()+600_000, bytes.Repeat([]byte("g"), 1024)))
			require.NoError(t, err)
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

		pinID, _, files, unpin, err := src.group.PinSnapshotWithHandle(0)
		require.NoError(t, err)
		defer unpin()

		dstDir := t.TempDir()
		dstBacking := newTestQGroupBacking(950_001)
		dst := openOSColdDirQGroupNode(t, dstGID, "grp-abort-dst", clk, dstBacking, dstDir, opts)
		defer func() {
			if dst != nil {
				dst.close()
			}
		}()

		require.NoError(t, dst.group.WipeForInstall())
		wroteAux := false
		for _, f := range files {
			if f.Family != SnapshotFamilyAux {
				continue
			}
			buf := make([]byte, 4096)
			n, rerr := src.group.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, 0, buf)
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				require.NoError(t, rerr)
			}
			require.Positive(t, n)
			require.NoError(t, dst.group.WriteSnapshotChunk(f.Family, f.Name, 0, buf[:n]))
			wroteAux = true
			break
		}
		require.True(t, wroteAux)

		// Abort group catchup install mid-transfer -> part-84 created by aux writer must be removed.
		dst.group.AbortSnapshotInstall()
		entries, derr := os.ReadDir(dstDir)
		require.NoError(t, derr)
		require.Empty(t, entries, "aborted group catchup install must remove orphan part-N dir")

		// Also verify reopen sweeps synthetic crash-orphan part-*, .stage-*, and .old-* dirs
		// while preserving live partitions.
		dst.close()
		freshDir := t.TempDir()
		freshBacking := newTestQGroupBacking(950_002)
		dst = openOSColdDirQGroupNode(t, dstGID, "grp-reopen-dst", clk, freshBacking, freshDir, opts)
		require.NoError(t, dst.group.InitPartition(ctx, 10, 1))
		dst.group.MarkCPActivated(10, 1)
		_, err = dst.group.Checkpoint(ctx)
		require.NoError(t, err)
		dst.close()

		for _, orphan := range []string{"part-999", "part-10.stage-42", "part-10.old-42"} {
			require.NoError(t, os.MkdirAll(filepath.Join(freshDir, orphan), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(freshDir, orphan, "junk"), []byte("x"), 0o644))
		}

		dst = openOSColdDirQGroupNode(t, dstGID, "grp-reopen-dst", clk, freshBacking, freshDir, opts)
		entries, derr = os.ReadDir(freshDir)
		require.NoError(t, derr)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		require.Equal(t, []string{"part-10"}, names, "reopen must sweep orphan part-* dirs and keep live part-10")
	})
}

// -----------------------------------------------------------------------------
// 3. C4: Follower Full-Snapshot Export Off Apply Pause
// -----------------------------------------------------------------------------

func TestQueueGroupFollowerSnapshotExportOffApplyPause(t *testing.T) {
	ctx := t.Context()

	t.Run("concurrent_writes_apply_and_gc_unblocked_during_export_with_parity", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_300_000, 0))
		const (
			groupID uint32                   = 951
			partID  partition.PartitionID    = 55
			epoch   partition.OwnershipEpoch = 1
		)
		opts := testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 32 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    8,
		}
		src := openOSColdDirQGroupNode(t, groupID, "c4-src", clk, nil, t.TempDir(), opts)
		defer src.close()
		require.NoError(t, src.group.InitPartition(ctx, partID, epoch))
		src.group.MarkCPActivated(partID, epoch)

		ptr1 := makeTestPtr(55, 1)
		ptr2 := makeTestPtr(55, 2)
		grp1 := makeTestGroup(55)
		grp2 := makeTestGroup(56)
		baseTime := clk.NowMS()

		expectedPreCut := make(map[string][]byte)
		// Enqueue 300 cold jobs + 16 hot jobs before the snapshot cut.
		for i := range 240 {
			id := fmt.Sprintf("pre-cold-1-%03d", i)
			payload := bytes.Repeat([]byte{byte('A' + i%26)}, 1024)
			_, err := src.group.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr1,
				ItemID:  []byte(id),
				GroupID: grp1,
				AtMS:    baseTime + 120_000 + int64(i*5),
				Payload: payload,
			})
			require.NoError(t, err)
			expectedPreCut[id] = payload
		}
		for i := range 60 {
			id := fmt.Sprintf("pre-cold-2-%03d", i)
			payload := bytes.Repeat([]byte{byte('a' + i%26)}, 1024)
			_, err := src.group.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr2,
				ItemID:  []byte(id),
				GroupID: grp2,
				AtMS:    baseTime + 120_000 + int64(i*5),
				Payload: payload,
			})
			require.NoError(t, err)
			expectedPreCut[id] = payload
		}
		for i := range 16 {
			id := fmt.Sprintf("pre-hot-%02d", i)
			payload := bytes.Repeat([]byte{'H'}, 512)
			_, err := src.group.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr1,
				ItemID:  []byte(id),
				GroupID: grp1,
				AtMS:    baseTime + 5_000 + int64(i*5),
				Payload: payload,
			})
			require.NoError(t, err)
			expectedPreCut[id] = payload
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))
		_, err := src.group.Checkpoint(ctx)
		require.NoError(t, err)

		// Create pending Single-Cut mutations right before PinSnapshotWithHandle.
		require.NoError(t, src.group.CancelGroup(ctx, partID, epoch, stqueue.CancelGroupReq{
			GroupID: grp2,
		}))
		for i := range 60 {
			delete(expectedPreCut, fmt.Sprintf("pre-cold-2-%03d", i))
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

		// Park Phase 3 (the heavy Pebble scan) right after PauseAndDrainApply is released.
		scanEntered := make(chan struct{})
		allowScanFinish := make(chan struct{})
		hook := func() {
			close(scanEntered)
			<-allowScanFinish
		}
		src.group.beforeGroupSnapExportScanHook.Store(&hook)

		type pinRes struct {
			pinID     uint64
			pinnedLSN uint64
			files     []SnapshotFile
			unpin     func()
			err       error
		}
		resCh := make(chan pinRes, 1)
		go func() {
			id, lsn, files, unpin, perr := src.group.PinSnapshotWithHandle(0)
			resCh <- pinRes{pinID: id, pinnedLSN: lsn, files: files, unpin: unpin, err: perr}
		}()

		select {
		case <-scanEntered:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for PinSnapshotWithHandle to enter Phase 3 off-pause scan")
		}

		// While PinSnapshotWithHandle is parked inside Phase 3, concurrent writes,
		// WAL applies, Checkpoint, and RunColdGC MUST all complete immediately!
		expectedPostCut := make(map[string][]byte, len(expectedPreCut)+40)
		for k, v := range expectedPreCut {
			expectedPostCut[k] = v
		}
		doneConcurrent := make(chan error, 1)
		go func() {
			for i := range 40 {
				id := fmt.Sprintf("post-cut-%02d", i)
				payload := bytes.Repeat([]byte{'P'}, 1024)
				atMS := baseTime + 200_000 + int64(i*10)
				if i%4 == 0 {
					atMS = baseTime + 6_000 + int64(i*10)
				}
				if _, eerr := src.group.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
					Pointer: ptr1,
					ItemID:  []byte(id),
					GroupID: grp1,
					AtMS:    atMS,
					Payload: payload,
				}); eerr != nil {
					doneConcurrent <- eerr
					return
				}
				expectedPostCut[id] = payload
			}
			if ferr := src.group.FlushPendingReplicatedContext(ctx); ferr != nil {
				doneConcurrent <- ferr
				return
			}
			if _, cerr := src.group.Checkpoint(ctx); cerr != nil {
				doneConcurrent <- cerr
				return
			}
			if _, gerr := src.group.RunColdGC(ctx, 0); gerr != nil {
				doneConcurrent <- gerr
				return
			}
			doneConcurrent <- nil
		}()

		select {
		case cerr := <-doneConcurrent:
			require.NoError(t, cerr, "concurrent writes/apply/checkpoint/GC must not block during Phase 3 export")
		case <-time.After(10 * time.Second):
			close(allowScanFinish)
			t.Fatal("concurrent writes/apply/checkpoint/GC deadlocked while Phase 3 snapshot export was running")
		}

		// Unblock Phase 3 and collect the exported snapshot.
		close(allowScanFinish)
		src.group.beforeGroupSnapExportScanHook.Store(nil)
		pr := <-resCh
		require.NoError(t, pr.err)
		defer pr.unpin()

		// Install the exported snapshot onto a fresh Pebble-backed Follower.
		dst := openOSColdDirQGroupNode(t, groupID, "c4-fol", clk, nil, t.TempDir(), testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: opts.coldLogSegmentSize,
			directColdLeadMS:   opts.directColdLeadMS,
			hotHeadMaxItems:    opts.hotHeadMaxItems,
			commitTracking:     false,
			initialRole:        queueengine.RoleFollower,
		})
		defer dst.close()

		require.NoError(t, dst.group.WipeForInstall())
		for _, f := range pr.files {
			buf := make([]byte, 32<<10)
			for off := int64(0); ; {
				n, rerr := src.group.ReadSnapshotChunkForPin(pr.pinID, f.Family, f.Name, off, buf)
				if n > 0 {
					require.NoError(t, dst.group.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
					off += int64(n)
				}
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					require.NoError(t, rerr)
				}
				if rerr != nil || n == 0 {
					break
				}
			}
			require.NoError(t, dst.group.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
		}
		var snapRec wal.Record
		require.NoError(t, src.wal.ReplayShardRange(groupID, pr.pinnedLSN, pr.pinnedLSN, func(rec wal.Record) error {
			snapRec = rec
			return nil
		}))
		require.Equal(t, pr.pinnedLSN, snapRec.LSN)
		require.NoError(t, dst.group.ResetFromSnapshot(snapRec.Term, pr.pinnedLSN, snapRec.PrefixHash))

		// Verify raw Pebble bijection and exact point-in-time pre-cut state on follower
		// right after snapshot install (none of the 40 post-cut writes leaked in).
		dstPart := dst.group.partition(partID)
		require.NotNil(t, dstPart)
		requireRawPebbleColdBijection(t, dstPart)
		dstPart.qv2.SetRole(queueengine.RolePrimary)
		for id := range expectedPreCut {
			_, gerr := dstPart.qv2.GetItem(ctx, stqueue.HashItemID([]byte(id)))
			require.NoError(t, gerr, "snapshot missing pre-cut item %s", id)
		}
		for i := range 40 {
			postID := fmt.Sprintf("post-cut-%02d", i)
			_, gerr := dstPart.qv2.GetItem(ctx, stqueue.HashItemID([]byte(postID)))
			require.Error(t, gerr, "post-cut item %s leaked into point-in-time snapshot", postID)
		}
		dstPart.qv2.SetRole(queueengine.RoleFollower)

		// Replay the post-cut WAL suffix (pinnedLSN, latestLSN] onto Follower and
		// assert exact Rule #3 Primary == Follower logical state parity.
		_, _, latestLSN, _ := src.group.WALState()
		require.Greater(t, latestLSN, pr.pinnedLSN)
		var suffix []wal.Record
		require.NoError(t, src.wal.ReplayShardRange(groupID, pr.pinnedLSN+1, latestLSN, func(rec wal.Record) error {
			rec.Payload = bytes.Clone(rec.Payload)
			suffix = append(suffix, rec)
			return nil
		}))
		require.NotEmpty(t, suffix)
		require.NoError(t, dst.group.ApplyReplicatedWithCommit(suffix, latestLSN))
		require.NoError(t, dst.group.FlushPendingReplicatedContext(ctx))

		// Promote follower and drain both Primary and Follower independently, asserting
		// exact logical parity across all pre-cut + post-cut items.
		dst.group.Unfence(snapRec.Term + 1)
		dst.group.OnBecamePrimary()
		dst.group.MarkCPActivated(partID, epoch)
		clk.Advance(600 * time.Second)

		drainAll := func(g *QueueGroup) map[string][]byte {
			got := make(map[string][]byte)
			for _, ptr := range []stqueue.PointerKey{ptr1, ptr2} {
				for {
					resp, cerr := g.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
						Pointer:    ptr,
						MaxItems:   32,
						LeaseTTLMS: 30_000,
						ClientID:   "parity-drain",
					})
					require.NoError(t, cerr)
					if len(resp.Items) == 0 {
						break
					}
					for _, ci := range resp.Items {
						id := string(ci.ItemID)
						_, dup := got[id]
						require.False(t, dup, "duplicate item %s", id)
						got[id] = bytes.Clone(ci.Payload)
						require.NoError(t, g.AckLease(ctx, partID, epoch, queueengine.AckLeaseReq{
							ItemKey:  ci.ItemKey,
							Token:    ci.Token,
							ClientID: "parity-drain",
						}))
					}
				}
			}
			return got
		}

		priItems := drainAll(src.group)
		folItems := drainAll(dst.group)
		require.Equal(t, expectedPostCut, priItems)
		require.Equal(t, priItems, folItems, "Primary == Follower logical state parity violated")
	})

	t.Run("pause_duration_vs_export_duration", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_310_000, 0))
		const (
			groupID uint32                   = 952
			partID  partition.PartitionID    = 56
			epoch   partition.OwnershipEpoch = 1
		)
		src := openOSColdDirQGroupNode(t, groupID, "c4-bench", clk, nil, t.TempDir(), testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 128 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    8,
		})
		defer src.close()
		require.NoError(t, src.group.InitPartition(ctx, partID, epoch))
		src.group.MarkCPActivated(partID, epoch)

		ptr := makeTestPtr(56, 1)
		payload := bytes.Repeat([]byte("m"), 1024)
		for i := range 1500 {
			_, err := src.group.Enqueue(ctx, partID, epoch, makeTestEnqueueReq(ptr, fmt.Sprintf("bench-%04d", i), clk.NowMS()+600_000+int64(i), payload))
			require.NoError(t, err)
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))
		p := src.group.partition(partID)
		require.NotNil(t, p)
		_, err := p.coldStore.FlushPendingSST(ctx)
		require.NoError(t, err)
		_, err = src.group.SealIdleOlderThan(0)
		require.NoError(t, err)
		_, err = src.group.Checkpoint(ctx)
		require.NoError(t, err)

		var scanStart time.Time
		hook := func() {
			scanStart = time.Now()
		}
		src.group.beforeGroupSnapExportScanHook.Store(&hook)

		t0 := time.Now()
		_, _, files, unpin, err := src.group.PinSnapshotWithHandle(0)
		totalDur := time.Since(t0)
		require.NoError(t, err)
		defer unpin()
		require.False(t, scanStart.IsZero())
		cutPhaseDur := scanStart.Sub(t0)
		exportScanDur := totalDur - cutPhaseDur
		t.Logf("C4 timing (1500 cold jobs, %d files): pre+pausedCut=%v, offPauseExportScan+CRC=%v, total=%v",
			len(files), cutPhaseDur, exportScanDur, totalDur)
	})
}

// -----------------------------------------------------------------------------
// 4. S-Fuzz-1: Sustained Cold-Drain PendingCutSize >= 64_000 Cluster Test (RF3)
// -----------------------------------------------------------------------------

func TestQueueGroupSustainedColdDrainPendingCutTriggerRF3(t *testing.T) {
	ctx := t.Context()
	clk := sim.NewSimClock(time.Unix(1_768_400_000, 0))
	const (
		groupID uint32                   = 953
		partID  partition.PartitionID    = 61
		epoch   partition.OwnershipEpoch = 1
	)

	rf3 := newTestRF3QueueGroup(t, groupID, clk, testQGroupOpts{
		usePebble:          true,
		coldLogSegmentSize: 16 << 10,
		directColdLeadMS:   60_000,
		hotHeadMaxItems:    4,
	}, 953_000)

	pri := rf3.primaryNode()
	fols := rf3.followerNodes()

	// Verify production default threshold is 64,000 when unset.
	require.Equal(t, 64_000, pri.group.pendingCutThreshold())
	for _, f := range fols {
		require.Equal(t, 64_000, f.group.pendingCutThreshold())
	}

	replicas := []string{rf3.nodes[0].nodeID, rf3.nodes[1].nodeID, rf3.nodes[2].nodeID}
	tbl := makeQueueGroupTestTable(groupID, pri.nodeID, replicas, map[partition.PartitionID]partition.OwnershipEpoch{
		partID: epoch,
	}, true)
	rf3.syncTable(tbl)
	require.NoError(t, pri.group.InitPartition(ctx, partID, epoch))
	rf3.markCPActivated(partID, epoch)
	rf3.flushAll(ctx)

	// Populate 280 cold jobs (1 KiB each) across 2 pointers so sealed coldlog
	// segments exist across Primary and both Followers.
	ptr1 := makeTestPtr(61, 1)
	ptr2 := makeTestPtr(61, 2)
	grp1 := makeTestGroup(61)
	grp2 := makeTestGroup(62)
	baseTime := clk.NowMS()
	const (
		ptr1Jobs = 200
		ptr2Jobs = 80
	)
	for i := range ptr1Jobs {
		_, err := pri.group.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptr1,
			ItemID:  []byte(fmt.Sprintf("drain-p1-%03d", i)),
			GroupID: grp1,
			AtMS:    baseTime + 120_000 + int64(i*5),
			Payload: bytes.Repeat([]byte{byte('a' + i%26)}, 1024),
		})
		require.NoError(t, err)
	}
	for i := range ptr2Jobs {
		_, err := pri.group.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte(fmt.Sprintf("drain-p2-%03d", i)),
			GroupID: grp2,
			AtMS:    baseTime + 120_000 + int64(i*5),
			Payload: bytes.Repeat([]byte{byte('A' + i%26)}, 1024),
		})
		require.NoError(t, err)
	}
	rf3.flushAll(ctx)

	// Initial checkpoint + SST flush across all 3 replicas so all jobs sit in sealed cold segments.
	for _, n := range rf3.nodes {
		_, err := n.group.FlushColdPendingSSTIfNeeded(ctx)
		require.NoError(t, err)
		_, err = n.group.Checkpoint(ctx)
		require.NoError(t, err)
	}

	// Configure a fast test threshold (48) on all 3 replicas while exercising the
	// exact production HasMaintenanceWork() -> FlushColdPendingSSTIfNeeded() -> RunColdGC()
	// early-checkpoint trigger wiring (never calling Checkpoint() directly during drain!).
	const testThreshold = 48
	for _, n := range rf3.nodes {
		n.group.pendingCutCheckpointThreshold = testThreshold
	}

	prevCkptSeq := make([]partition.PartitionSeq, len(rf3.nodes))
	earlyCkptsFired := make([]int, len(rf3.nodes))
	peakPendingCut := make([]int, len(rf3.nodes))
	recycledTotal := make([]uint64, len(rf3.nodes))
	sawMaintWorkFromThreshold := make([]bool, len(rf3.nodes))
	for i, n := range rf3.nodes {
		prevCkptSeq[i] = n.group.partition(partID).qv2.CheckpointSeq()
	}

	// Production maintenance tick helper (mirrors cluster/node_queue_v2.go).
	runProdMaintTick := func(sealIdleAge time.Duration) {
		for i, n := range rf3.nodes {
			p := n.group.partition(partID)
			require.NotNil(t, p)
			pc := p.qv2.PendingCutSize()
			if pc > peakPendingCut[i] {
				peakPendingCut[i] = pc
			}
			if pc >= testThreshold {
				require.True(t, n.group.HasMaintenanceWork(), "node %s must report HasMaintenanceWork when PendingCutSize=%d >= %d", n.nodeID, pc, testThreshold)
				sawMaintWorkFromThreshold[i] = true
			}
			_, err := n.group.FlushColdPendingSSTIfNeeded(ctx)
			require.NoError(t, err)
			st, err := n.group.RunColdGC(ctx, sealIdleAge)
			require.NoError(t, err)
			recycledTotal[i] += uint64(st.RecycledSegments)
			curCkpt := p.qv2.CheckpointSeq()
			if curCkpt > prevCkptSeq[i] {
				earlyCkptsFired[i]++
				prevCkptSeq[i] = curCkpt
			}
		}
	}

	// Advance clock so all cold jobs are due, then drain ptr1 in batches of 25
	// and cancel ptr2 mid-way WITHOUT calling Checkpoint() manually!
	clk.Advance(200 * time.Second)
	acked := 0
	for round := 0; acked < ptr1Jobs; round++ {
		resp, err := pri.group.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
			Pointer:    ptr1,
			MaxItems:   25,
			LeaseTTLMS: 30_000,
			ClientID:   "drain-worker",
		})
		require.NoError(t, err)
		require.NotEmpty(t, resp.Items)
		for _, ci := range resp.Items {
			require.NoError(t, pri.group.AckLease(ctx, partID, epoch, queueengine.AckLeaseReq{
				ItemKey:  ci.ItemKey,
				Token:    ci.Token,
				ClientID: "drain-worker",
			}))
			acked++
		}
		if round == 3 {
			// Mix a bulk group cancel into the sustained drain.
			require.NoError(t, pri.group.CancelGroup(ctx, partID, epoch, stqueue.CancelGroupReq{
				GroupID: grp2,
			}))
		}
		rf3.flushAll(ctx)
		// Run production maintenance tick (10s sealIdleAge so active segments only seal via early checkpoint / GC).
		runProdMaintTick(10 * time.Second)
	}
	require.Equal(t, ptr1Jobs, acked)

	// Assert the production PendingCutSize trigger actually fired early checkpoints
	// AND kept overlay size strictly bounded on Primary AND both Followers!
	for i, n := range rf3.nodes {
		require.True(t, sawMaintWorkFromThreshold[i], "node %s never reached PendingCutSize threshold %d", n.nodeID, testThreshold)
		require.GreaterOrEqual(t, earlyCkptsFired[i], 2, "node %s expected >=2 automatic early checkpoints via RunColdGC PendingCutSize trigger", n.nodeID)
		require.Less(t, peakPendingCut[i], ptr1Jobs, "node %s PendingCutSize (%d) was not bounded by early-checkpoint trigger", n.nodeID, peakPendingCut[i])
		require.Positive(t, recycledTotal[i], "node %s expected coldlog segment recycling during sustained drain", n.nodeID)
	}

	// Final post-drain maintenance + checkpoint across Primary and both Followers (Rule #2).
	for _, n := range rf3.nodes {
		_, err := n.group.Checkpoint(ctx)
		require.NoError(t, err)
		_, err = n.group.RunColdGC(ctx, 0)
		require.NoError(t, err)
		_, err = n.group.Checkpoint(ctx)
		require.NoError(t, err)
		_, err = n.group.RunColdGC(ctx, 0)
		require.NoError(t, err)
	}

	for _, n := range rf3.nodes {
		p := n.group.partition(partID)
		require.NotNil(t, p)
		require.Zero(t, p.qv2.PendingCutSize(), "node %s PendingCutSize must return to 0 after drain", n.nodeID)
		ds := p.coldStore.DiskStats()
		require.Zero(t, ds.SealedSegments, "node %s sealed coldlog segments must return to 0 after drain", n.nodeID)
		stats := requireRawPebbleColdBijection(t, p)
		require.Zero(t, stats.orderKeys, "node %s must have 0 raw 0x79 order keys after drain", n.nodeID)
		require.Zero(t, stats.exactKeys, "node %s must have 0 raw 0x7B exact keys after drain", n.nodeID)
		require.Zero(t, stats.eligibilityKeys, "node %s must have 0 raw 0x7A eligibility keys after drain", n.nodeID)
		qs := p.qv2.Stats()
		require.Zero(t, qs.HotItems, "node %s HotItems must be 0", n.nodeID)
		require.Zero(t, qs.ColdItems, "node %s ColdItems must be 0", n.nodeID)
		require.Zero(t, qs.InProgItems, "node %s InProgItems must be 0", n.nodeID)
	}

	// Rule #3 parity check: fail over to Follower 1 and verify identical empty logical state.
	rf3.failoverTo(1)
	newPri := rf3.primaryNode()
	for _, ptr := range []stqueue.PointerKey{ptr1, ptr2} {
		resp, err := newPri.group.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   10,
			LeaseTTLMS: 30_000,
			ClientID:   "post-failover",
		})
		require.NoError(t, err)
		require.Empty(t, resp.Items, "new primary after failover must have zero remaining items")
	}
	if !strings.HasPrefix(newPri.nodeID, "g953-") {
		t.Fatalf("unexpected nodeID %s", newPri.nodeID)
	}
}

// -----------------------------------------------------------------------------
// 5. Adversarial Review Regression Suite (P1-1 .. P1-6, P2-7, A15 TOCTOU)
// -----------------------------------------------------------------------------

func transferGroupSnapshotToFollower(
	t *testing.T,
	src *testQGroupNode,
	dst *testQGroupNode,
	pinID uint64,
	pinnedLSN uint64,
	files []SnapshotFile,
) wal.Record {
	t.Helper()
	require.NoError(t, dst.group.WipeForInstall())
	for _, f := range files {
		buf := make([]byte, 16<<10)
		for off := int64(0); ; {
			n, rerr := src.group.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
			if n > 0 {
				require.NoError(t, dst.group.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
				off += int64(n)
			}
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				require.NoError(t, rerr)
			}
			if rerr != nil || n == 0 {
				break
			}
		}
		require.NoError(t, dst.group.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
	}
	var snapRec wal.Record
	if pinnedLSN > 0 {
		require.NoError(t, src.wal.ReplayShardRange(src.groupID, pinnedLSN, pinnedLSN, func(rec wal.Record) error {
			snapRec = rec
			return nil
		}))
		require.Equal(t, pinnedLSN, snapRec.LSN)
	}
	require.NoError(t, dst.group.ResetFromSnapshot(snapRec.Term, pinnedLSN, snapRec.PrefixHash))
	return snapRec
}

func TestQueueGroupSnapshotAdversarialFixes(t *testing.T) {
	ctx := t.Context()

	// [P1-1] Concurrent Checkpoint() + RunColdGC() vs PinSnapshotWithHandle() and
	// ReadPartitionSnapshotChunk(): p.gcMu serializes checkpointAllPartitions
	// against snapshot cuts without lockrank inversion or Single-Cut skew.
	t.Run("p1_1_concurrent_checkpoint_vs_pin_snapshot_no_single_cut_skew", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_500_000, 0))
		const (
			groupID uint32                   = 961
			partID  partition.PartitionID    = 101
			epoch   partition.OwnershipEpoch = 1
		)
		opts := testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 16 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    4,
		}
		src := openOSColdDirQGroupNode(t, groupID, "p1-1-src", clk, nil, t.TempDir(), opts)
		defer src.close()
		require.NoError(t, src.group.InitPartition(ctx, partID, epoch))
		src.group.MarkCPActivated(partID, epoch)

		ptr := makeTestPtr(101, 1)
		grp := makeTestGroup(101)
		baseTime := clk.NowMS()
		for i := range 80 {
			_, err := src.group.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("init-%03d", i)),
				GroupID: grp,
				AtMS:    baseTime + 120_000 + int64(i*5),
				Payload: bytes.Repeat([]byte{byte('A' + i%26)}, 1024),
			})
			require.NoError(t, err)
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))
		_, err := src.group.Checkpoint(ctx)
		require.NoError(t, err)

		// Drive concurrent mutations + Checkpoint() + RunColdGC() while repeatedly
		// taking PinSnapshotWithHandle and ReadPartitionSnapshotChunk cuts.
		stop := make(chan struct{})
		var bgErr atomic.Pointer[error]
		recordBgErr := func(err error) {
			if err != nil {
				e := err
				bgErr.CompareAndSwap(nil, &e)
			}
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if _, cerr := src.group.Checkpoint(ctx); cerr != nil {
					recordBgErr(cerr)
					return
				}
				if i%3 == 0 {
					if _, gerr := src.group.RunColdGC(ctx, 0); gerr != nil {
						recordBgErr(gerr)
						return
					}
				}
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				select {
				case <-stop:
					return
				default:
				}
				_, eerr := src.group.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(fmt.Sprintf("live-%03d", i)),
					GroupID: grp,
					AtMS:    baseTime + 300_000 + int64(i*5),
					Payload: bytes.Repeat([]byte{byte('a' + i%26)}, 1024),
				})
				if eerr != nil {
					recordBgErr(eerr)
					return
				}
			}
		}()

		for iter := range 6 {
			pinID, pinnedLSN, files, unpin, perr := src.group.PinSnapshotWithHandle(0)
			require.NoError(t, perr)
			if iter == 2 || iter == 5 {
				fol := openOSColdDirQGroupNode(t, groupID, fmt.Sprintf("p1-1-fol-%d", iter), clk, nil, t.TempDir(), testQGroupOpts{
					usePebble:          true,
					coldLogSegmentSize: opts.coldLogSegmentSize,
					directColdLeadMS:   opts.directColdLeadMS,
					hotHeadMaxItems:    opts.hotHeadMaxItems,
					initialRole:        queueengine.RoleFollower,
				})
				transferGroupSnapshotToFollower(t, src, fol, pinID, pinnedLSN, files)
				folPart := fol.group.partition(partID)
				require.NotNil(t, folPart)
				requireRawPebbleColdBijection(t, folPart)
				fol.close()
			}
			unpin()

			readResp, rerr := src.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
				PartitionID:    partID,
				OwnershipEpoch: epoch,
				MaxBytes:       64 << 10,
			})
			require.NoError(t, rerr)
			src.group.ClosePartitionSnapshotSession(readResp.SnapID)
		}

		close(stop)
		wg.Wait()
		if ep := bgErr.Load(); ep != nil {
			require.NoError(t, *ep)
		}
		requireRawPebbleColdBijection(t, src.group.partition(partID))
	})

	// [P1-2] installOrStagePartitionSnapshotChunk rollback when replacing an
	// existing StateStaging oldPart != nil (both OS ColdLogDir and SimFS
	// ColdLogFSFactory): oldPart must be remounted with intact metadata, raw
	// Pebble bijection, and payloads rather than silently vanishing.
	for _, useOSColdDir := range []bool{true, false} {
		mode := "simfs_factory"
		if useOSColdDir {
			mode = "os_coldlog_dir"
		}
		t.Run("p1_2_stage_import_rollback_preserves_old_staging_partition_"+mode, func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_768_510_000, 0))
			const (
				partID partition.PartitionID    = 102
				epoch  partition.OwnershipEpoch = 2
			)
			var srcGID, dstGID uint32 = 962, 963
			if !useOSColdDir {
				srcGID, dstGID = 964, 965
			}
			opts := testQGroupOpts{
				usePebble:          true,
				coldLogSegmentSize: 16 << 10,
				directColdLeadMS:   60_000,
				hotHeadMaxItems:    4,
			}

			var src, dst *testQGroupNode
			var dstDir string
			if useOSColdDir {
				src = openOSColdDirQGroupNode(t, srcGID, "p1-2-src-os", clk, nil, t.TempDir(), opts)
				dstDir = t.TempDir()
				dst = openOSColdDirQGroupNode(t, dstGID, "p1-2-dst-os", clk, nil, dstDir, opts)
			} else {
				src = openTestQGroupNode(t, srcGID, "p1-2-src-sim", clk, nil, opts)
				dst = openTestQGroupNode(t, dstGID, "p1-2-dst-sim", clk, nil, opts)
			}
			defer src.close()
			defer dst.close()

			require.NoError(t, src.group.InitPartition(ctx, partID, epoch))
			src.group.MarkCPActivated(partID, epoch)

			ptr := makeTestPtr(102, 1)
			baseTime := clk.NowMS()
			gen1Expected := make(map[string][]byte)
			for i := range 12 {
				id := fmt.Sprintf("gen1-%02d", i)
				payload := bytes.Repeat([]byte{byte('A' + i)}, 1024)
				_, err := src.group.Enqueue(ctx, partID, epoch, makeTestEnqueueReq(ptr, id, baseTime+120_000+int64(i*10), payload))
				require.NoError(t, err)
				gen1Expected[id] = payload
			}
			require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

			// Stage gen-1 cleanly onto dst so dst hosts a StateStaging oldPart != nil.
			readGen1, err := src.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
				PartitionID:    partID,
				OwnershipEpoch: epoch,
				MaxBytes:       4 << 20,
			})
			require.NoError(t, err)
			require.True(t, readGen1.Done)
			_, err = dst.group.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
				PartitionID:   partID,
				ExpectedEpoch: epoch,
				TargetGen:     1,
				SnapID:        readGen1.SnapID,
				SnapSeq:       readGen1.SnapSeq,
				Entries:       readGen1.Entries,
				Final:         true,
			})
			require.NoError(t, err)
			src.group.ClosePartitionSnapshotSession(readGen1.SnapID)

			oldPart := dst.group.partition(partID)
			require.NotNil(t, oldPart)
			oldPart.Mu.RLock()
			wantEpoch := oldPart.LocalEpoch
			wantSnapSeq := oldPart.SnapSeq
			wantGen := oldPart.StagingTargetGen
			wantSnapDigest := oldPart.SnapDigest
			wantColdDigest := oldPart.ColdLogDigest
			oldPart.Mu.RUnlock()
			require.Equal(t, epoch, wantEpoch)
			require.Equal(t, uint64(1), wantGen)
			requireRawPebbleColdBijection(t, oldPart)

			// Add gen-2 jobs on src and inject importer.Finish failure on dst.
			for i := range 8 {
				id := fmt.Sprintf("gen2-%02d", i)
				_, err := src.group.Enqueue(ctx, partID, epoch, makeTestEnqueueReq(ptr, id, baseTime+240_000+int64(i*10), bytes.Repeat([]byte{'Z'}, 1024)))
				require.NoError(t, err)
			}
			require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

			injected := errors.New("injected gen-2 importer finish failure")
			hook := func() error { return injected }
			dst.group.beforePartImportFinishHook.Store(&hook)

			readGen2, err := src.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
				PartitionID:    partID,
				OwnershipEpoch: epoch,
				MaxBytes:       4 << 20,
			})
			require.NoError(t, err)
			require.True(t, readGen2.Done)
			_, err = dst.group.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
				PartitionID:   partID,
				ExpectedEpoch: epoch,
				TargetGen:     2,
				SnapID:        readGen2.SnapID,
				SnapSeq:       readGen2.SnapSeq,
				Entries:       readGen2.Entries,
				Final:         true,
			})
			require.ErrorIs(t, err, injected)
			dst.group.beforePartImportFinishHook.Store(nil)
			src.group.ClosePartitionSnapshotSession(readGen2.SnapID)

			// Rollback must leave dst healthy with oldPart remounted and metadata preserved!
			require.NoError(t, dst.group.rt.UnhealthyError())
			restored := dst.group.partition(partID)
			require.NotNil(t, restored, "oldPart must remain mounted after rollback, not vanish")
			restored.Mu.RLock()
			require.Equal(t, wantEpoch, restored.LocalEpoch)
			require.Equal(t, wantSnapSeq, restored.SnapSeq)
			require.Equal(t, wantGen, restored.StagingTargetGen)
			require.Equal(t, wantSnapDigest, restored.SnapDigest)
			require.Equal(t, wantColdDigest, restored.ColdLogDigest)
			restored.Mu.RUnlock()

			// Verify raw Pebble bijection & physical coldlog payload readability of gen-1!
			stats := requireRawPebbleColdBijection(t, restored)
			require.Equal(t, len(gen1Expected), stats.liveExactKeys)

			if useOSColdDir {
				entries, derr := os.ReadDir(dstDir)
				require.NoError(t, derr)
				var dirNames []string
				for _, e := range entries {
					dirNames = append(dirNames, e.Name())
				}
				require.Equal(t, []string{fmt.Sprintf("part-%d", partID)}, dirNames)
			}

			// Verify gen-1 items are readable and intact on the remounted partition.
			for id, wantPayload := range gen1Expected {
				it, gerr := restored.qv2.GetItem(ctx, stqueue.HashItemID([]byte(id)))
				require.NoError(t, gerr, "remounted oldPart missing gen-1 item %s", id)
				require.Equal(t, wantPayload, it.Payload)
			}
		})
	}

	// [P1-3] PinSnapshotWithHandle Phase 0 must ignore closed-partition errors
	// (stqueue.ErrClosed / coldstore.ErrClosed / coldlog.ErrClosed / pebblepool.ErrClosed)
	// when a concurrent qPartOpReclaim closes p.qv2 before setting p.retired.
	t.Run("p1_3_pin_snapshot_phase0_concurrent_partition_close_and_reclaim", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_520_000, 0))
		const (
			groupID uint32                   = 966
			partA   partition.PartitionID    = 103
			partB   partition.PartitionID    = 104
			epoch   partition.OwnershipEpoch = 1
		)
		opts := testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 16 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    4,
		}
		src := openOSColdDirQGroupNode(t, groupID, "p1-3-src", clk, nil, t.TempDir(), opts)
		defer src.close()
		require.NoError(t, src.group.InitPartition(ctx, partA, epoch))
		require.NoError(t, src.group.InitPartition(ctx, partB, epoch))
		src.group.MarkCPActivated(partA, epoch)
		src.group.MarkCPActivated(partB, epoch)

		ptrA := makeTestPtr(103, 1)
		ptrB := makeTestPtr(104, 1)
		baseTime := clk.NowMS()
		for i := range 8 {
			_, err := src.group.Enqueue(ctx, partA, epoch, makeTestEnqueueReq(ptrA, fmt.Sprintf("a-%02d", i), baseTime+120_000+int64(i*5), bytes.Repeat([]byte{'A'}, 1024)))
			require.NoError(t, err)
			_, err = src.group.Enqueue(ctx, partB, epoch, makeTestEnqueueReq(ptrB, fmt.Sprintf("b-%02d", i), baseTime+120_000+int64(i*5), bytes.Repeat([]byte{'B'}, 1024)))
			require.NoError(t, err)
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

		// Hook Phase 0 on partA right before p.qv2.Checkpoint(ctx): close partA's
		// qv2 & coldStore while partA.retired is STILL false (exact race window
		// inside qPartOpReclaim!), then reclaim partA so Phase 2 skips it cleanly.
		var hookFired atomic.Bool
		var reclaimErr atomic.Pointer[error]
		reclaimDone := make(chan struct{})
		phase0Hook := func(pid partition.PartitionID) {
			if pid != partA || !hookFired.CompareAndSwap(false, true) {
				return
			}
			pA := src.group.partition(partA)
			if pA != nil {
				// Close qv2 and coldStore BEFORE pA.retired is set -> Phase 0
				// observes stqueue.ErrClosed / coldstore.ErrClosed with retired==false.
				_ = pA.qv2.Close()
				_ = pA.coldStore.Close()
			}
			go func() {
				defer close(reclaimDone)
				_, rerr := src.group.ReclaimPartition(ctx, PartReclaimReq{
					PartitionID:       partA,
					ReclaimBelowEpoch: epoch + 1,
				})
				if rerr != nil {
					e := rerr
					reclaimErr.Store(&e)
				}
			}()
			// Wait for ReclaimPartition to finish hiding partA before Phase 2 cuts.
			<-reclaimDone
		}
		src.group.beforeGroupSnapPhase0PartHook.Store(&phase0Hook)

		pinID, pinnedLSN, files, unpin, err := src.group.PinSnapshotWithHandle(0)
		src.group.beforeGroupSnapPhase0PartHook.Store(nil)
		require.NoError(t, err, "Phase 0 must ignore closed-partition errors during concurrent reclaim")
		defer unpin()
		require.True(t, hookFired.Load())
		if ep := reclaimErr.Load(); ep != nil {
			require.NoError(t, *ep)
		}

		// Install snapshot onto a follower and assert partB is intact and partA is absent.
		fol := openOSColdDirQGroupNode(t, groupID, "p1-3-fol", clk, nil, t.TempDir(), testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: opts.coldLogSegmentSize,
			directColdLeadMS:   opts.directColdLeadMS,
			hotHeadMaxItems:    opts.hotHeadMaxItems,
			initialRole:        queueengine.RoleFollower,
		})
		defer fol.close()
		transferGroupSnapshotToFollower(t, src, fol, pinID, pinnedLSN, files)

		require.Nil(t, fol.group.partition(partA))
		folB := fol.group.partition(partB)
		require.NotNil(t, folB)
		statsB := requireRawPebbleColdBijection(t, folB)
		require.Equal(t, 8, statsB.liveExactKeys)
	})

	// [P1-4] finalizeDeferredReclaimedColdLog racing with ensurePartition on the
	// same partID must serialize cleanly via g.mu (openingParts + removingPartDirs)
	// with zero lockrank inversion and zero corrupted/missing coldlog directory.
	t.Run("p1_4_finalize_deferred_reclaim_vs_ensure_partition_race", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_530_000, 0))
		const (
			groupID uint32                = 967
			partID  partition.PartitionID = 105
		)
		opts := testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 16 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    4,
		}
		dir := t.TempDir()
		node := openOSColdDirQGroupNode(t, groupID, "p1-4-node", clk, nil, dir, opts)
		defer node.close()

		// Deterministic ordering 1: invoke finalizeDeferredReclaimedColdLog with
		// removePart=true paused inside beforeDeferredColdLogRemoveHook while
		// ensurePartition starts concurrently -> ensurePartition must block on
		// removingPartDirs[partID] until removePartColdLogDir completes.
		require.NoError(t, node.group.InitPartition(ctx, partID, 1))
		node.group.MarkCPActivated(partID, 1)
		_, err := node.group.Enqueue(ctx, partID, 1, makeTestEnqueueReq(makeTestPtr(105, 1), "old-1", clk.NowMS()+120_000, bytes.Repeat([]byte{'x'}, 1024)))
		require.NoError(t, err)
		require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))

		recResp, err := node.group.ReclaimPartition(ctx, PartReclaimReq{
			PartitionID:       partID,
			ReclaimBelowEpoch: 2,
		})
		require.NoError(t, err)
		require.True(t, recResp.Reclaimed)

		// Recreate a stale directory at part-105 to simulate the deferred-remove
		// fallback path where removePart=true removes part-105.
		staleDir := filepath.Join(dir, fmt.Sprintf("part-%d", partID))
		require.NoError(t, os.MkdirAll(staleDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(staleDir, "stale-marker"), []byte("stale"), 0o644))

		removeEntered := make(chan struct{})
		allowRemove := make(chan struct{})
		var hookedOnce atomic.Bool
		rmHook := func(pid partition.PartitionID) {
			if pid == partID && hookedOnce.CompareAndSwap(false, true) {
				close(removeEntered)
				<-allowRemove
			}
		}
		node.group.beforeDeferredColdLogRemoveHook.Store(&rmHook)

		finalizeDone := make(chan struct{})
		go func() {
			defer close(finalizeDone)
			node.group.finalizeDeferredReclaimedColdLog(qGroupDeferredColdLogClose{
				partID:     partID,
				removePart: true,
			})
		}()
		<-removeEntered

		// Launch ensurePartition on the same partID at epoch 2 while removePartColdLogDir
		// is paused inside the hook -> must block until remove completes!
		type ensureRes struct {
			p   *queueGroupPartition
			err error
		}
		ensureCh := make(chan ensureRes, 1)
		go func() {
			p, eerr := node.group.ensurePartition(ctx, partID, 2, true, 2)
			ensureCh <- ensureRes{p: p, err: eerr}
		}()

		select {
		case res := <-ensureCh:
			close(allowRemove)
			t.Fatalf("ensurePartition returned early while deferred removePartColdLogDir was active: part=%v err=%v", res.p, res.err)
		case <-time.After(40 * time.Millisecond):
		}

		// Unblock deferred remove -> both finalize and ensurePartition must finish cleanly.
		close(allowRemove)
		node.group.beforeDeferredColdLogRemoveHook.Store(nil)
		<-finalizeDone
		res := <-ensureCh
		require.NoError(t, res.err)
		require.NotNil(t, res.p)

		// Verify the stale file was removed and the freshly opened partition directory
		// exists and accepts writes + checkpoint.
		_, staleErr := os.Stat(filepath.Join(staleDir, "stale-marker"))
		require.True(t, os.IsNotExist(staleErr))
		_, statErr := os.Stat(staleDir)
		require.NoError(t, statErr)
		node.group.MarkCPActivated(partID, 2)
		_, err = node.group.Enqueue(ctx, partID, 2, makeTestEnqueueReq(makeTestPtr(105, 1), "new-2", clk.NowMS()+120_000, bytes.Repeat([]byte{'y'}, 1024)))
		require.NoError(t, err)
		require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
		_, err = node.group.Checkpoint(ctx)
		require.NoError(t, err)
		requireRawPebbleColdBijection(t, res.p)

		// Deterministic ordering 2: openingParts[partID] > 0 prevents
		// finalizeDeferredReclaimedColdLog(removePart=true) from removing part-P!
		node.group.meta.Mu.Lock()
		if node.group.openingParts == nil {
			node.group.openingParts = make(map[partition.PartitionID]int)
		}
		node.group.openingParts[partID]++
		node.group.meta.Mu.Unlock()
		node.group.finalizeDeferredReclaimedColdLog(qGroupDeferredColdLogClose{
			partID:     partID,
			removePart: true,
		})
		node.group.meta.Mu.Lock()
		node.group.decOpeningPartLocked(partID)
		node.group.meta.Mu.Unlock()
		_, statErr = os.Stat(staleDir)
		require.NoError(t, statErr)

		// Concurrent -race stress loop: race unpin() (finalizeDeferredReclaimedColdLog)
		// against ensurePartition across multiple epochs on the same partID, also
		// verifying pinned snapshot aux segments remain readable and no stale
		// checkpoint leaks across epochs or leaves orphan .old-reclaim-* dirs.
		for ep := partition.OwnershipEpoch(3); ep <= 10; ep++ {
			pinID, _, files, loopUnpin, perr := node.group.PinSnapshotWithHandle(0)
			require.NoError(t, perr)
			rresp, rerr := node.group.ReclaimPartition(ctx, PartReclaimReq{
				PartitionID:       partID,
				ReclaimBelowEpoch: ep,
			})
			require.NoError(t, rerr)
			require.True(t, rresp.Reclaimed)

			// Verify pinned SnapshotFamilyAux segments are still readable after ReclaimPartition!
			for _, f := range files {
				if f.Family == SnapshotFamilyAux {
					buf := make([]byte, 4096)
					n, rerr := node.group.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, 0, buf)
					if rerr != nil && !errors.Is(rerr, io.EOF) {
						require.NoError(t, rerr)
					}
					require.Positive(t, n)
				}
			}

			var wg sync.WaitGroup
			wg.Add(2)
			var ensuredPart *queueGroupPartition
			var ensuredErr error
			go func() {
				defer wg.Done()
				loopUnpin()
			}()
			go func() {
				defer wg.Done()
				ensuredPart, ensuredErr = node.group.ensurePartition(ctx, partID, ep, true, ep)
			}()
			wg.Wait()
			require.NoError(t, ensuredErr)
			require.NotNil(t, ensuredPart)

			node.group.MarkCPActivated(partID, ep)
			_, eerr := node.group.Enqueue(ctx, partID, ep, makeTestEnqueueReq(makeTestPtr(105, 1), fmt.Sprintf("stress-%d", ep), clk.NowMS()+120_000, bytes.Repeat([]byte{'s'}, 1024)))
			require.NoError(t, eerr)
			require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
			_, cerr := node.group.Checkpoint(ctx)
			require.NoError(t, cerr)
			requireRawPebbleColdBijection(t, ensuredPart)

			entries, derr := os.ReadDir(dir)
			require.NoError(t, derr)
			var dirNames []string
			for _, e := range entries {
				dirNames = append(dirNames, e.Name())
			}
			require.Equal(t, []string{fmt.Sprintf("part-%d", partID)}, dirNames, "ep %d must leave zero orphan reclaim dirs", ep)
		}
	})

	// [P1-5] PinSnapshotWithHandle Phase 2 (and ReadPartitionSnapshotChunk) must
	// cleanly export a StateFrozen partition even when queuev2 dirtyCheckpoint == true
	// (and also an empty frozen partition on a follower with no checkpoint file).
	t.Run("p1_5_pin_snapshot_phase2_state_frozen_with_dirty_checkpoint", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_540_000, 0))
		const (
			groupID    uint32                   = 968
			partFrozen partition.PartitionID    = 106
			partEmpty  partition.PartitionID    = 107
			epoch      partition.OwnershipEpoch = 1
		)
		opts := testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 16 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    4,
		}
		src := openOSColdDirQGroupNode(t, groupID, "p1-5-src", clk, nil, t.TempDir(), opts)
		defer src.close()
		require.NoError(t, src.group.InitPartition(ctx, partFrozen, epoch))
		require.NoError(t, src.group.InitPartition(ctx, partEmpty, epoch))
		src.group.MarkCPActivated(partFrozen, epoch)
		src.group.MarkCPActivated(partEmpty, epoch)

		ptr1 := makeTestPtr(106, 1)
		ptr2 := makeTestPtr(106, 2)
		grp1 := makeTestGroup(106)
		grp2 := makeTestGroup(107)
		baseTime := clk.NowMS()
		expected := make(map[string][]byte)
		for i := range 10 {
			id := fmt.Sprintf("keep-%02d", i)
			payload := bytes.Repeat([]byte{byte('K' + i%10)}, 1024)
			_, err := src.group.Enqueue(ctx, partFrozen, epoch, stqueue.EnqueueReq{
				Pointer: ptr1,
				ItemID:  []byte(id),
				GroupID: grp1,
				AtMS:    baseTime + 120_000 + int64(i*5),
				Payload: payload,
			})
			require.NoError(t, err)
			expected[id] = payload
		}
		for i := range 6 {
			_, err := src.group.Enqueue(ctx, partFrozen, epoch, stqueue.EnqueueReq{
				Pointer: ptr2,
				ItemID:  []byte(fmt.Sprintf("cancel-%02d", i)),
				GroupID: grp2,
				AtMS:    baseTime + 120_000 + int64(i*5),
				Payload: bytes.Repeat([]byte{'C'}, 1024),
			})
			require.NoError(t, err)
		}
		// CancelGroup deletes the 6 cancel-* items (eagerly swept by A11/C7),
		// and a windowed BulkCancel on an unused scope keeps tracker.hasAnyCancels()
		// true across FreezePartition's checkpoint so SetRole(Follower->Primary)
		// triggers real dirtyCheckpoint == true on the StateFrozen partition.
		require.NoError(t, src.group.CancelGroup(ctx, partFrozen, epoch, stqueue.CancelGroupReq{GroupID: grp2}))
		require.NoError(t, src.group.BulkCancel(ctx, partFrozen, epoch, stqueue.BulkCancelReq{
			GroupScope: makeTestGroup(108),
			StartMS:    baseTime,
			EndMS:      baseTime + 600_000,
		}))
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

		// Freeze both partitions (StateFrozen in Pebble).
		fResp, err := src.group.FreezePartition(ctx, PartFreezeReq{PartitionID: partFrozen, ExpectedEpoch: epoch})
		require.NoError(t, err)
		require.True(t, fResp.Committed)
		fEmptyResp, err := src.group.FreezePartition(ctx, PartFreezeReq{PartitionID: partEmpty, ExpectedEpoch: epoch})
		require.NoError(t, err)
		require.True(t, fEmptyResp.Committed)

		// Trigger real production dirtyCheckpoint == true on the StateFrozen
		// partition via RoleFollower -> RolePrimary promotion with active cancels.
		pFrozen := src.group.partition(partFrozen)
		require.NotNil(t, pFrozen)
		require.Equal(t, pebblepool.StateFrozen, pFrozen.poolMeta().State)
		pFrozen.qv2.SetRole(queueengine.RoleFollower)
		pFrozen.qv2.SetRole(queueengine.RolePrimary)

		// Confirm a direct qv2.Checkpoint(ctx) fails with ErrPartitionFrozen
		// (proving dirtyCheckpoint == true bypassed clean-skip!).
		_, directErr := pFrozen.qv2.Checkpoint(ctx)
		require.ErrorIs(t, directErr, pebblepool.ErrPartitionFrozen)

		// PinSnapshotWithHandle must succeed cleanly despite StateFrozen + dirtyCheckpoint!
		pinID, pinnedLSN, files, unpin, err := src.group.PinSnapshotWithHandle(0)
		require.NoError(t, err)
		defer unpin()

		// ReadPartitionSnapshotChunk on the StateFrozen + dirtyCheckpoint partition
		// must also succeed cleanly.
		mvResp, err := src.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partFrozen,
			OwnershipEpoch: epoch,
			MaxBytes:       4 << 20,
		})
		require.NoError(t, err)
		require.True(t, mvResp.Done)
		src.group.ClosePartitionSnapshotSession(mvResp.SnapID)

		// Install exported group snapshot onto a fresh follower and verify exact state!
		fol := openOSColdDirQGroupNode(t, groupID, "p1-5-fol", clk, nil, t.TempDir(), testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: opts.coldLogSegmentSize,
			directColdLeadMS:   opts.directColdLeadMS,
			hotHeadMaxItems:    opts.hotHeadMaxItems,
			initialRole:        queueengine.RoleFollower,
		})
		defer fol.close()
		transferGroupSnapshotToFollower(t, src, fol, pinID, pinnedLSN, files)

		folFrozen := fol.group.partition(partFrozen)
		require.NotNil(t, folFrozen)
		require.Equal(t, pebblepool.StateFrozen, folFrozen.poolMeta().State)
		stats := requireRawPebbleColdBijection(t, folFrozen)
		require.Equal(t, len(expected), stats.liveExactKeys)
		folFrozen.qv2.SetRole(queueengine.RolePrimary)
		for id, wantPayload := range expected {
			it, gerr := folFrozen.qv2.GetItem(ctx, stqueue.HashItemID([]byte(id)))
			require.NoError(t, gerr)
			require.Equal(t, wantPayload, it.Payload)
		}
		folFrozen.qv2.SetRole(queueengine.RoleFollower)
		folEmpty := fol.group.partition(partEmpty)
		require.NotNil(t, folEmpty)
		require.Equal(t, pebblepool.StateFrozen, folEmpty.poolMeta().State)
	})

	// [P1-6] Staging a higher-gen replacement over an existing StateStaging
	// partition while PinSnapshotWithHandle has oldPart.coldLog pinned must NOT
	// close oldPart.coldLog or unlink oldDir until unpinned; SnapshotFamilyAux
	// streaming must complete cleanly without coldlog.ErrClosed and oldDir must
	// be removed upon unpin.
	for _, useOSColdDir := range []bool{true, false} {
		mode := "simfs_factory"
		if useOSColdDir {
			mode = "os_coldlog_dir"
		}
		t.Run("p1_6_stage_replace_pinned_old_coldlog_defers_close_and_unlink_"+mode, func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_768_550_000, 0))
			const (
				partID partition.PartitionID    = 108
				epoch  partition.OwnershipEpoch = 2
			)
			var srcGID, dstGID uint32 = 969, 970
			if !useOSColdDir {
				srcGID, dstGID = 971, 972
			}
			opts := testQGroupOpts{
				usePebble:          true,
				coldLogSegmentSize: 16 << 10,
				directColdLeadMS:   60_000,
				hotHeadMaxItems:    4,
			}

			var src, dst *testQGroupNode
			var dstDir string
			if useOSColdDir {
				src = openOSColdDirQGroupNode(t, srcGID, "p1-6-src-os", clk, nil, t.TempDir(), opts)
				dstDir = t.TempDir()
				dst = openOSColdDirQGroupNode(t, dstGID, "p1-6-dst-os", clk, nil, dstDir, opts)
			} else {
				src = openTestQGroupNode(t, srcGID, "p1-6-src-sim", clk, nil, opts)
				dst = openTestQGroupNode(t, dstGID, "p1-6-dst-sim", clk, nil, opts)
			}
			defer src.close()
			defer dst.close()

			require.NoError(t, src.group.InitPartition(ctx, partID, epoch))
			src.group.MarkCPActivated(partID, epoch)

			ptr := makeTestPtr(108, 1)
			baseTime := clk.NowMS()
			gen1Expected := make(map[string][]byte)
			for i := range 20 {
				id := fmt.Sprintf("pin-gen1-%02d", i)
				payload := bytes.Repeat([]byte{byte('A' + i%26)}, 1024)
				_, err := src.group.Enqueue(ctx, partID, epoch, makeTestEnqueueReq(ptr, id, baseTime+120_000+int64(i*10), payload))
				require.NoError(t, err)
				gen1Expected[id] = payload
			}
			require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

			// Install gen-1 (commits qPartOpSnapInstall so PinSnapshotWithHandle
			// includes this StateStaging partition and pins oldPart.coldLog!).
			readGen1, err := src.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
				PartitionID:    partID,
				OwnershipEpoch: epoch,
				MaxBytes:       4 << 20,
			})
			require.NoError(t, err)
			require.True(t, readGen1.Done)
			instResp, err := dst.group.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
				PartitionID:   partID,
				ExpectedEpoch: epoch,
				TargetGen:     1,
				SnapID:        readGen1.SnapID,
				SnapSeq:       readGen1.SnapSeq,
				Entries:       readGen1.Entries,
				Final:         true,
			})
			require.NoError(t, err)
			require.True(t, instResp.SnapInstalled)
			src.group.ClosePartitionSnapshotSession(readGen1.SnapID)

			// Pin a group snapshot on dst BEFORE staging the gen-2 replacement.
			pinID, pinnedLSN, files, unpin, err := dst.group.PinSnapshotWithHandle(0)
			require.NoError(t, err)
			hasAux := false
			for _, f := range files {
				if f.Family == SnapshotFamilyAux {
					hasAux = true
					break
				}
			}
			require.True(t, hasAux, "expected pinned SnapshotFamilyAux coldlog segments for StateStaging gen-1")

			// Enqueue additional gen-2 jobs on src and stage gen-2 over dst's
			// StateStaging partition WHILE the group snapshot pin is still active!
			for i := range 12 {
				id := fmt.Sprintf("pin-gen2-%02d", i)
				_, err := src.group.Enqueue(ctx, partID, epoch, makeTestEnqueueReq(ptr, id, baseTime+240_000+int64(i*10), bytes.Repeat([]byte{'Q'}, 1024)))
				require.NoError(t, err)
			}
			require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

			readGen2, err := src.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
				PartitionID:    partID,
				OwnershipEpoch: epoch,
				MaxBytes:       4 << 20,
			})
			require.NoError(t, err)
			require.True(t, readGen2.Done)
			_, err = dst.group.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
				PartitionID:   partID,
				ExpectedEpoch: epoch,
				TargetGen:     2,
				SnapID:        readGen2.SnapID,
				SnapSeq:       readGen2.SnapSeq,
				Entries:       readGen2.Entries,
				Final:         true,
			})
			require.NoError(t, err)
			src.group.ClosePartitionSnapshotSession(readGen2.SnapID)

			if useOSColdDir {
				// oldDir must still exist while pinned!
				entries, derr := os.ReadDir(dstDir)
				require.NoError(t, derr)
				foundOld := false
				for _, e := range entries {
					if strings.Contains(e.Name(), ".old-") {
						foundOld = true
					}
				}
				require.True(t, foundOld, "oldDir must be preserved until pinned snapshot releases")
			}

			// Now stream EVERY SnapshotFamilyBlock and SnapshotFamilyAux file
			// from the pinned snapshot onto a follower AFTER gen-2 replaced oldPart!
			fol := openOSColdDirQGroupNode(t, dstGID, "p1-6-fol-"+mode, clk, nil, t.TempDir(), testQGroupOpts{
				usePebble:          true,
				coldLogSegmentSize: opts.coldLogSegmentSize,
				directColdLeadMS:   opts.directColdLeadMS,
				hotHeadMaxItems:    opts.hotHeadMaxItems,
				initialRole:        queueengine.RoleFollower,
			})
			defer fol.close()
			transferGroupSnapshotToFollower(t, dst, fol, pinID, pinnedLSN, files)

			folPart := fol.group.partition(partID)
			require.NotNil(t, folPart)
			stats := requireRawPebbleColdBijection(t, folPart)
			require.Equal(t, len(gen1Expected), stats.liveExactKeys)
			folPart.qv2.SetRole(queueengine.RolePrimary)
			for id, wantPayload := range gen1Expected {
				it, gerr := folPart.qv2.GetItem(ctx, stqueue.HashItemID([]byte(id)))
				require.NoError(t, gerr, "follower snapshot missing gen-1 item %s", id)
				require.Equal(t, wantPayload, it.Payload)
			}
			folPart.qv2.SetRole(queueengine.RoleFollower)

			// Unpin -> deferred close of oldPart.coldLog + os.RemoveAll(oldDir) must run!
			unpin()

			if useOSColdDir {
				entries, derr := os.ReadDir(dstDir)
				require.NoError(t, derr)
				var dirNames []string
				for _, e := range entries {
					dirNames = append(dirNames, e.Name())
				}
				require.Equal(t, []string{fmt.Sprintf("part-%d", partID)}, dirNames, "oldDir must be removed once snapshot unpins")
			}
			// And dst's gen-2 partition must remain intact.
			dstPart := dst.group.partition(partID)
			require.NotNil(t, dstPart)
			dstStats := requireRawPebbleColdBijection(t, dstPart)
			require.Equal(t, len(gen1Expected)+12, dstStats.liveExactKeys)
		})
	}

	// [A15 TOCTOU] Concurrent SyncPartitionsFromTable vs WipeForInstall must
	// serialize via WithEnginePinned(false, ...) / PauseAndDrainOps so
	// WipeForInstall never leaks a newly created partition while NeedsCatchup.
	t.Run("a15_sync_partitions_from_table_vs_wipe_for_install_race", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_560_000, 0))
		const groupID uint32 = 973

		for iter := range 16 {
			node := openTestQGroupNode(t, groupID, fmt.Sprintf("a15-race-%d", iter), clk, nil, testQGroupOpts{usePebble: true})
			tbl := makeQueueGroupTestTable(groupID, node.nodeID, []string{node.nodeID}, map[partition.PartitionID]partition.OwnershipEpoch{
				partition.PartitionID(200 + iter*2):     1,
				partition.PartitionID(200 + iter*2 + 1): 1,
			}, true)

			stop := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					_ = node.group.SyncPartitionsFromTable(tbl)
				}
			}()

			require.NoError(t, node.group.WipeForInstall())
			node.group.AbortSnapshotInstall()
			close(stop)
			wg.Wait()

			require.True(t, node.group.NeedsCatchup())
			require.Empty(t, node.group.sortedPartitionsSnapshot(), "iter %d: WipeForInstall must leave zero partitions even under concurrent SyncPartitionsFromTable", iter)
			node.close()
		}
	})
}

type swapRestoreFailFS struct {
	inner     sys.FileStore
	failWrite *atomic.Bool
	err       error
}

func (f *swapRestoreFailFS) Open(name string) (sys.File, error) {
	file, err := f.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &swapRestoreFailFile{inner: file, failWrite: f.failWrite, err: f.err}, nil
}

func (f *swapRestoreFailFS) Remove(name string) error {
	if f.failWrite.Load() {
		return f.err
	}
	return f.inner.Remove(name)
}

func (f *swapRestoreFailFS) Rename(oldName, newName string) error {
	if f.failWrite.Load() {
		return f.err
	}
	return f.inner.Rename(oldName, newName)
}

func (f *swapRestoreFailFS) List() ([]string, error) {
	return f.inner.List()
}

func (f *swapRestoreFailFS) SyncDir() error {
	if f.failWrite.Load() {
		return f.err
	}
	return f.inner.SyncDir()
}

type swapRestoreFailFile struct {
	inner     sys.File
	failWrite *atomic.Bool
	err       error
}

func (f *swapRestoreFailFile) Pread(p []byte, off int64) (int, error) {
	return f.inner.Pread(p, off)
}

func (f *swapRestoreFailFile) Pwrite(p []byte, off int64) (int, error) {
	if f.failWrite.Load() {
		return 0, f.err
	}
	return f.inner.Pwrite(p, off)
}

func (f *swapRestoreFailFile) Fdatasync() error {
	if f.failWrite.Load() {
		return f.err
	}
	return f.inner.Fdatasync()
}

func (f *swapRestoreFailFile) Truncate(size int64) error {
	if f.failWrite.Load() {
		return f.err
	}
	return f.inner.Truncate(size)
}

func (f *swapRestoreFailFile) Size() (int64, error) {
	return f.inner.Size()
}

func (f *swapRestoreFailFile) Close() error {
	return f.inner.Close()
}

// -----------------------------------------------------------------------------
// 6. Second-Pass Re-Audit Regressions (3 P1s + 2 P2s)
// -----------------------------------------------------------------------------

func TestQueueGroupSnapshotAndA15SecondPassReAuditFixes(t *testing.T) {
	ctx := t.Context()

	// [P1 #1] When swapStagedPartColdLogFS fails AND restoreLiveFS fails on a
	// pinned oldPart, the restore error must propagate into
	// installOrStagePartitionSnapshotChunk's defer so oldColdLog is deferred
	// and coldlog.ErrColdHalted is latched (never silently remounting oldPart
	// on *memReadOnlyFileStore).
	t.Run("p1_1_swap_restore_failure_on_pinned_old_part_latches_cold_halted", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_600_000, 0))
		const (
			srcGID uint32                   = 980
			dstGID uint32                   = 981
			partID partition.PartitionID    = 110
			epoch  partition.OwnershipEpoch = 2
		)
		opts := testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 16 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    4,
		}
		src := openTestQGroupNode(t, srcGID, "p1-1-src", clk, nil, opts)
		dst := openTestQGroupNode(t, dstGID, "p1-1-dst", clk, nil, opts)
		defer src.close()
		defer dst.close()

		var failWrite atomic.Bool
		injectedIOErr := errors.New("injected liveFS ENOSPC")
		baseFactory := dst.group.cfg.ColdLogFSFactory
		dst.group.cfg.ColdLogFSFactory = func(pid partition.PartitionID) (sys.FileStore, error) {
			inner, err := baseFactory(pid)
			if err != nil {
				return nil, err
			}
			if pid == partID {
				return &swapRestoreFailFS{inner: inner, failWrite: &failWrite, err: injectedIOErr}, nil
			}
			return inner, nil
		}

		require.NoError(t, src.group.InitPartition(ctx, partID, epoch))
		src.group.MarkCPActivated(partID, epoch)
		ptr := makeTestPtr(110, 1)
		baseTime := clk.NowMS()
		for i := range 12 {
			_, err := src.group.Enqueue(ctx, partID, epoch, makeTestEnqueueReq(
				ptr,
				fmt.Sprintf("gen1-%02d", i),
				baseTime+120_000+int64(i*10),
				bytes.Repeat([]byte{byte('A' + i)}, 1024),
			))
			require.NoError(t, err)
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

		readGen1, err := src.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: epoch,
			MaxBytes:       4 << 20,
		})
		require.NoError(t, err)
		require.True(t, readGen1.Done)
		instResp, err := dst.group.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: epoch,
			TargetGen:     1,
			SnapID:        readGen1.SnapID,
			SnapSeq:       readGen1.SnapSeq,
			Entries:       readGen1.Entries,
			Final:         true,
		})
		require.NoError(t, err)
		require.True(t, instResp.SnapInstalled)
		src.group.ClosePartitionSnapshotSession(readGen1.SnapID)

		// Pin a group snapshot on dst so oldPart.coldLog is pinned.
		pinID, _, files, unpin, err := dst.group.PinSnapshotWithHandle(0)
		require.NoError(t, err)
		defer unpin()

		// Prepare gen-2 replacement on src.
		for i := range 6 {
			_, err := src.group.Enqueue(ctx, partID, epoch, makeTestEnqueueReq(
				ptr,
				fmt.Sprintf("gen2-%02d", i),
				baseTime+240_000+int64(i*10),
				bytes.Repeat([]byte{'Z'}, 1024),
			))
			require.NoError(t, err)
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))
		readGen2, err := src.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: epoch,
			MaxBytes:       4 << 20,
		})
		require.NoError(t, err)
		require.True(t, readGen2.Done)
		defer src.group.ClosePartitionSnapshotSession(readGen2.SnapID)

		// Arm write failure on dst's liveFS so BOTH swap copy AND restoreLiveFS fail.
		failWrite.Store(true)
		_, err = dst.group.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: epoch,
			TargetGen:     2,
			SnapID:        readGen2.SnapID,
			SnapSeq:       readGen2.SnapSeq,
			Entries:       readGen2.Entries,
			Final:         true,
		})
		require.Error(t, err)
		require.ErrorIs(t, err, injectedIOErr)

		// Verify oldPart was NOT silently remounted on *memReadOnlyFileStore and
		// coldlog.ErrColdHalted is latched!
		require.Nil(t, dst.group.partition(partID), "failed restore must not remount oldPart on read-only backup FS")
		require.ErrorIs(t, dst.group.rt.UnhealthyError(), coldlog.ErrColdHalted)

		// Pinned snapshot aux files must still be readable via the in-memory backup
		// until unpin releases the deferred oldColdLog.
		for _, f := range files {
			if f.Family == SnapshotFamilyAux {
				buf := make([]byte, 4096)
				n, rerr := dst.group.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, 0, buf)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					require.NoError(t, rerr)
				}
				require.Positive(t, n)
			}
		}
	})

	// [P1 #2] StateStaging oldPart with uncheckpointed tail records seq 11..15
	// (AppliedSeq=15 > CheckpointSeq=10): when replacement install fails at
	// importer.Finish, oldPart must have been checkpointed before detach so
	// rollback preserves all tail records (AppliedSeq == 15, all 15 items intact).
	t.Run("p1_2_stage_replace_checkpoints_old_part_uncheckpointed_tail_before_rollback", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_610_000, 0))
		const (
			srcGID   uint32                   = 982
			dstGID   uint32                   = 983
			partID   partition.PartitionID    = 111
			srcEpoch partition.OwnershipEpoch = 1
			dstEpoch partition.OwnershipEpoch = 2
		)
		opts := testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 16 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    4,
		}
		src := openOSColdDirQGroupNode(t, srcGID, "p1-2-tail-src", clk, nil, t.TempDir(), opts)
		dst := openOSColdDirQGroupNode(t, dstGID, "p1-2-tail-dst", clk, nil, t.TempDir(), opts)
		defer src.close()
		defer dst.close()

		require.NoError(t, src.group.InitPartition(ctx, partID, srcEpoch))
		src.group.MarkCPActivated(partID, srcEpoch)

		ptr := makeTestPtr(111, 1)
		baseTime := clk.NowMS()
		expected := make(map[string][]byte)

		// Enqueue seq 1..10 on src and install gen-1 snapshot onto dst.
		for i := 1; i <= 10; i++ {
			id := fmt.Sprintf("item-%02d", i)
			payload := bytes.Repeat([]byte{byte('A' + i)}, 1024)
			_, err := src.group.Enqueue(ctx, partID, srcEpoch, makeTestEnqueueReq(ptr, id, baseTime+120_000+int64(i*10), payload))
			require.NoError(t, err)
			expected[id] = payload
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

		readGen1, err := src.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: srcEpoch,
			MaxBytes:       4 << 20,
		})
		require.NoError(t, err)
		require.True(t, readGen1.Done)
		require.Equal(t, partition.PartitionSeq(10), readGen1.SnapSeq)
		instResp, err := dst.group.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: dstEpoch,
			TargetGen:     1,
			SnapID:        readGen1.SnapID,
			SnapSeq:       readGen1.SnapSeq,
			Entries:       readGen1.Entries,
			Final:         true,
		})
		require.NoError(t, err)
		require.True(t, instResp.SnapInstalled)
		src.group.ClosePartitionSnapshotSession(readGen1.SnapID)

		// Enqueue tail records seq 11..15 (mix of hot + cold) on src and install
		// them via FetchPartitionTail + InstallPartitionTail onto dst WITHOUT
		// checkpointing dst!
		for i := 11; i <= 15; i++ {
			id := fmt.Sprintf("item-%02d", i)
			payload := bytes.Repeat([]byte{byte('a' + i)}, 1024)
			atMS := baseTime + 120_000 + int64(i*10)
			if i%2 == 0 {
				atMS = baseTime + 1_000 + int64(i*10) // hot item
			}
			_, err := src.group.Enqueue(ctx, partID, srcEpoch, makeTestEnqueueReq(ptr, id, atMS, payload))
			require.NoError(t, err)
			expected[id] = payload
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

		tailResp, err := src.group.FetchPartitionTail(ctx, PartTailFetchReq{
			PartitionID:    partID,
			OwnershipEpoch: srcEpoch,
			AfterSeq:       10,
			MaxBytes:       4 << 20,
		})
		require.NoError(t, err)
		require.NotEmpty(t, tailResp.Batches)
		tailInstResp, err := dst.group.InstallPartitionTail(ctx, PartTailInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: dstEpoch,
			Batches:       tailResp.Batches,
		})
		require.NoError(t, err)
		require.Equal(t, partition.PartitionSeq(15), tailInstResp.DurableSeq)
		require.NoError(t, dst.group.FlushPendingReplicatedContext(ctx))

		oldPart := dst.group.partition(partID)
		require.NotNil(t, oldPart)
		require.Equal(t, partition.PartitionSeq(15), oldPart.qv2.AppliedSeq())
		require.Equal(t, partition.PartitionSeq(10), oldPart.qv2.CheckpointSeq(), "tail records 11..15 must be uncheckpointed before replacement")

		// Prepare gen-2 snapshot on src (seq 16..20, SnapSeq=20 >= 15).
		for i := 16; i <= 20; i++ {
			_, err := src.group.Enqueue(ctx, partID, srcEpoch, makeTestEnqueueReq(ptr, fmt.Sprintf("item-%02d", i), baseTime+240_000+int64(i*10), bytes.Repeat([]byte{'X'}, 1024)))
			require.NoError(t, err)
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))
		readGen2, err := src.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: srcEpoch,
			MaxBytes:       4 << 20,
		})
		require.NoError(t, err)
		require.True(t, readGen2.Done)
		defer src.group.ClosePartitionSnapshotSession(readGen2.SnapID)

		// Inject failure at importer.Finish during gen-2 replacement install!
		injectedFinishErr := errors.New("injected gen2 importer finish failure")
		hook := func() error { return injectedFinishErr }
		dst.group.beforePartImportFinishHook.Store(&hook)
		defer dst.group.beforePartImportFinishHook.Store(nil)

		_, err = dst.group.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: dstEpoch,
			TargetGen:     2,
			SnapID:        readGen2.SnapID,
			SnapSeq:       readGen2.SnapSeq,
			Entries:       readGen2.Entries,
			Final:         true,
		})
		require.ErrorIs(t, err, injectedFinishErr)

		// Verify clean rollback preserved ALL tail records seq 11..15!
		require.NoError(t, dst.group.rt.UnhealthyError())
		rolledBack := dst.group.partition(partID)
		require.NotNil(t, rolledBack)
		require.Equal(t, partition.PartitionSeq(15), rolledBack.qv2.AppliedSeq(), "rollback must preserve all uncheckpointed tail records")
		require.Equal(t, partition.PartitionSeq(15), rolledBack.qv2.CheckpointSeq())
		requireRawPebbleColdBijection(t, rolledBack)

		for id, wantPayload := range expected {
			it, gerr := rolledBack.qv2.GetItem(ctx, stqueue.HashItemID([]byte(id)))
			require.NoError(t, gerr, "rolled-back partition missing item %s", id)
			require.Equal(t, wantPayload, it.Payload, "payload mismatch for %s", id)
		}

		// Verify reopenPartitionAfterRollback fails closed when saved.appliedPartSeq
		// exceeds the reopened queuev2 AppliedSeq.
		savedTooHigh := qPartRollbackState{
			localEpoch:     dstEpoch,
			appliedPartSeq: 99,
		}
		rolledBack.closeHandles()
		dst.group.meta.Mu.Lock()
		delete(dst.group.meta.Partitions, partID)
		dst.group.meta.Mu.Unlock()
		_, mismatchErr := dst.group.reopenPartitionAfterRollback(ctx, partID, savedTooHigh, nil, nil)
		require.Error(t, mismatchErr)
		require.Contains(t, mismatchErr.Error(), "applied seq")
	})

	// [P1 #3] SyncPartitionsFromTable / ensurePartition must serialize cleanly
	// against installOrStagePartitionSnapshotChunk (and openingParts > 0 must
	// return ErrNeedCatchup without aborting the install buffer or deadlocking).
	t.Run("p1_3_sync_partitions_and_ensure_partition_serialize_with_snapshot_swap", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_620_000, 0))
		const (
			srcGID uint32                   = 984
			dstGID uint32                   = 985
			partID partition.PartitionID    = 112
			epoch  partition.OwnershipEpoch = 2
		)
		opts := testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 16 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    4,
		}
		src := openOSColdDirQGroupNode(t, srcGID, "p1-3-swap-src", clk, nil, t.TempDir(), opts)
		dstDir := t.TempDir()
		dst := openOSColdDirQGroupNode(t, dstGID, "p1-3-swap-dst", clk, nil, dstDir, opts)
		defer src.close()
		defer dst.close()

		require.NoError(t, src.group.InitPartition(ctx, partID, epoch))
		src.group.MarkCPActivated(partID, epoch)
		ptr := makeTestPtr(112, 1)
		baseTime := clk.NowMS()
		for i := range 8 {
			_, err := src.group.Enqueue(ctx, partID, epoch, makeTestEnqueueReq(ptr, fmt.Sprintf("swap-%02d", i), baseTime+120_000+int64(i*10), bytes.Repeat([]byte{'M'}, 1024)))
			require.NoError(t, err)
		}
		require.NoError(t, src.group.FlushPendingReplicatedContext(ctx))

		readSnap, err := src.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: epoch,
			MaxBytes:       4 << 20,
		})
		require.NoError(t, err)
		require.True(t, readSnap.Done)
		defer src.group.ClosePartitionSnapshotSession(readSnap.SnapID)

		// Ordering 1: openingParts[partID] > 0 causes StagePartitionSnapshotChunk
		// to fail closed with ErrNeedCatchup without aborting the install buffer,
		// so retrying immediately once openingParts clears succeeds cleanly.
		dst.group.meta.Mu.Lock()
		if dst.group.openingParts == nil {
			dst.group.openingParts = make(map[partition.PartitionID]int)
		}
		dst.group.openingParts[partID]++
		dst.group.meta.Mu.Unlock()

		_, err = dst.group.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: epoch,
			TargetGen:     1,
			SnapID:        readSnap.SnapID,
			SnapSeq:       readSnap.SnapSeq,
			Entries:       readSnap.Entries,
			Final:         true,
		})
		require.ErrorIs(t, err, ErrNeedCatchup)

		dst.group.meta.Mu.Lock()
		dst.group.decOpeningPartLocked(partID)
		dst.group.meta.Mu.Unlock()

		// Ordering 2: Pause StagePartitionSnapshotChunk right after swapStagedPartColdLogFS
		// (inside beforePartImportFinishHook) and launch SyncPartitionsFromTable +
		// ensurePartition concurrently -> both MUST block on removingPartDirs[partID]
		// until the swap + reopen finishes!
		hookEntered := make(chan struct{})
		allowFinish := make(chan struct{})
		var once sync.Once
		pauseHook := func() error {
			once.Do(func() {
				close(hookEntered)
				<-allowFinish
			})
			return nil
		}
		dst.group.beforePartImportFinishHook.Store(&pauseHook)

		stageErrCh := make(chan error, 1)
		go func() {
			_, serr := dst.group.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
				PartitionID:   partID,
				ExpectedEpoch: epoch,
				TargetGen:     1,
				SnapID:        readSnap.SnapID,
				SnapSeq:       readSnap.SnapSeq,
				Entries:       readSnap.Entries,
				Final:         true,
			})
			stageErrCh <- serr
		}()

		<-hookEntered

		tbl := makeQueueGroupTestTable(dstGID, dst.nodeID, []string{dst.nodeID}, map[partition.PartitionID]partition.OwnershipEpoch{
			partID: epoch,
		}, false)
		syncDone := make(chan error, 1)
		go func() {
			syncDone <- dst.group.SyncPartitionsFromTable(tbl)
		}()

		type ensureOut struct {
			p   *queueGroupPartition
			err error
		}
		ensureDone := make(chan ensureOut, 1)
		go func() {
			p, eerr := dst.group.ensurePartition(ctx, partID, epoch, false, 0)
			ensureDone <- ensureOut{p: p, err: eerr}
		}()

		select {
		case err := <-syncDone:
			close(allowFinish)
			t.Fatalf("SyncPartitionsFromTable returned early while snapshot swap was active: err=%v", err)
		case out := <-ensureDone:
			close(allowFinish)
			t.Fatalf("ensurePartition returned early while snapshot swap was active: part=%v err=%v", out.p, out.err)
		case <-time.After(40 * time.Millisecond):
		}

		// Unblock swap -> all three goroutines must finish cleanly and observe
		// the newly imported partition.
		close(allowFinish)
		dst.group.beforePartImportFinishHook.Store(nil)
		require.NoError(t, <-stageErrCh)
		require.NoError(t, <-syncDone)
		ensured := <-ensureDone
		require.NoError(t, ensured.err)
		require.NotNil(t, ensured.p)
		require.Same(t, dst.group.partition(partID), ensured.p)
		require.Equal(t, readSnap.SnapSeq, ensured.p.qv2.AppliedSeq())
		requireRawPebbleColdBijection(t, ensured.p)
	})

	// [P2 #4] InitPartition must pin engine via WithEnginePinned(false, ...) in
	// both QueueGroup and KVGroup so NeedsCatchup / WipeForInstall never creates
	// orphaned partitions.
	t.Run("p2_4_init_partition_needs_catchup_and_wipe_guard", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_630_000, 0))

		qNode := openTestQGroupNode(t, 986, "p2-4-q", clk, nil, testQGroupOpts{usePebble: true})
		defer qNode.close()
		require.NoError(t, qNode.group.WipeForInstall())
		qNode.group.AbortSnapshotInstall()
		require.True(t, qNode.group.NeedsCatchup())

		err := qNode.group.InitPartition(ctx, 113, 1)
		require.ErrorIs(t, err, shard.ErrNeedsCatchup)
		require.Empty(t, qNode.group.sortedPartitionsSnapshot(), "QueueGroup.InitPartition must not create partition while NeedsCatchup")

		kvGrp, kvWAL, kvWC := openTestKVGroupPair(t, 987, true, false, clk)
		defer func() {
			_ = kvGrp.Close()
			_ = kvWC.Close()
			_ = kvWAL.Close()
		}()
		require.NoError(t, kvGrp.WipeForInstall())
		kvGrp.AbortSnapshotInstall()
		require.True(t, kvGrp.NeedsCatchup())

		err = kvGrp.InitPartition(ctx, 114, 1)
		require.ErrorIs(t, err, shard.ErrNeedsCatchup)
		require.Empty(t, kvGrp.sortedPartitionsSnapshot(), "KVGroup.InitPartition must not create partition while NeedsCatchup")
	})

	// [P2 #5] FreezePartition must hold snapImportMu.RLock() + part.gcMu.Lock()
	// around part.qv2.Checkpoint(ctx) with clean lockrank order under concurrent
	// PinSnapshotWithHandle and Checkpoint.
	t.Run("p2_5_freeze_partition_serializes_checkpoint_with_pin_snapshot", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_768_640_000, 0))
		const (
			groupID uint32                   = 988
			epoch   partition.OwnershipEpoch = 1
		)
		opts := testQGroupOpts{
			usePebble:          true,
			coldLogSegmentSize: 16 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    4,
		}
		node := openOSColdDirQGroupNode(t, groupID, "p2-5-freeze", clk, nil, t.TempDir(), opts)
		defer node.close()

		for pIdx := 0; pIdx < 4; pIdx++ {
			pid := partition.PartitionID(120 + pIdx)
			require.NoError(t, node.group.InitPartition(ctx, pid, epoch))
			node.group.MarkCPActivated(pid, epoch)
			ptr := makeTestPtr(byte(pid), 1)
			for i := range 8 {
				_, err := node.group.Enqueue(ctx, pid, epoch, makeTestEnqueueReq(ptr, fmt.Sprintf("f-%d-%d", pid, i), clk.NowMS()+120_000+int64(i*10), bytes.Repeat([]byte{'F'}, 1024)))
				require.NoError(t, err)
			}
		}
		require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))

		stop := make(chan struct{})
		var pinErr atomic.Pointer[error]
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _, _, unpin, perr := node.group.PinSnapshotWithHandle(0)
				if perr != nil {
					e := perr
					pinErr.CompareAndSwap(nil, &e)
					return
				}
				unpin()
			}
		})

		for pIdx := 0; pIdx < 4; pIdx++ {
			pid := partition.PartitionID(120 + pIdx)
			resp, ferr := node.group.FreezePartition(ctx, PartFreezeReq{
				PartitionID:   pid,
				ExpectedEpoch: epoch,
			})
			require.NoError(t, ferr)
			require.True(t, resp.Committed)
			require.Equal(t, partition.PartitionSeq(8), resp.FrozenAtSeq)
		}

		close(stop)
		wg.Wait()
		if ep := pinErr.Load(); ep != nil {
			require.NoError(t, *ep)
		}
	})
}

// TestQueueGroupFrozenPartitionLowMemoryReopen verifies P1 #2:
// A partition frozen for a move (pebblepool.StateFrozen) with hot + leased
// inProg items must NOT prevent its QueueGroup from reopening under a tiny
// ArenaMaxBytes cap. On reopen:
//  1. The entire QueueGroup opens cleanly without ErrPartitionFrozen.
//  2. Sibling StateActive partition P2 immediately serves live writes/claims.
//  3. Frozen partition P1 preserves its exact coldLogDigest and segments,
//     all hot + leased + cold items remain intact, and snapshot export works.
//  4. Unfreezing P1 back to StateActive allows draining all restored items and
//     returns Arena + ElasticArenaBudget accounting to exact 0 baseline.
func TestQueueGroupFrozenPartitionLowMemoryReopen(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_100_000, 0))
	const (
		groupID    uint32                   = 989
		partFrozen partition.PartitionID    = 201
		partActive partition.PartitionID    = 202
		epoch1     partition.OwnershipEpoch = 1
		epoch2     partition.OwnershipEpoch = 2
	)

	backing := newTestQGroupBacking(98901)
	coldDir := t.TempDir()

	openWithArenaCap := func(arenaMaxBytes int64) (*testQGroupNode, *queueengine.ElasticArenaBudget) {
		t.Helper()
		w, err := wal.Open(backing.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)

		readPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{MaxNodeBytes: 4 << 20})
		require.NoError(t, err)
		budget := queueengine.NewElasticArenaBudget(queueengine.ArenaBudgetConfig{TotalBytes: 64 << 20})

		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           fmt.Sprintf("qpool-frozen-lowmem-%d", groupID),
			FS:            backing.pebbleFS,
			Class:         pebblepool.ClassQueue,
			NumDBs:        1,
			MemTableBytes: 1 << 20,
			Clock:         clk,
		})
		require.NoError(t, err)

		cfg := QueueGroupConfig{
			GroupID:            groupID,
			NodeID:             "frozen-lowmem-node",
			Clock:              clk,
			WALCoord:           wc,
			WAL:                w,
			MetaFS:             backing.metaFS,
			ColdLogDir:         coldDir,
			ColdLogSegmentSize: 16 << 10,
			DirectColdLeadMS:   60_000,
			HotHeadMaxItems:    32,
			ArenaBudget:        budget,
			ArenaMaxBytes:      arenaMaxBytes,
			ReadBufferPool:     readPool,
			PebbleDB:           pool.DBForGroup(groupID),
			PebbleFS:           backing.pebbleFS,
			SnapshotDir:        fmt.Sprintf("shard-%d/queue", groupID),
		}
		g, err := OpenQueueGroup(cfg)
		require.NoError(t, err)
		return &testQGroupNode{
			nodeID:  cfg.NodeID,
			groupID: groupID,
			backing: backing,
			wal:     w,
			wc:      wc,
			pool:    pool,
			group:   g,
		}, budget
	}

	// Phase 1: Populate P1 (hot + leased inProg + cold) and P2 (hot), freeze P1.
	n1, budget1 := openWithArenaCap(0)
	require.NoError(t, n1.group.InitPartition(ctx, partFrozen, epoch1))
	n1.group.MarkCPActivated(partFrozen, epoch1)
	require.NoError(t, n1.group.InitPartition(ctx, partActive, epoch1))
	n1.group.MarkCPActivated(partActive, epoch1)

	ptr1 := makeTestPtr(201, 1)
	ptr2 := makeTestPtr(202, 1)
	baseMS := clk.NowMS()
	p1Expected := make(map[string][]byte)

	for i := range 8 {
		id := fmt.Sprintf("p1-hot-%02d", i)
		payload := bytes.Repeat([]byte{byte('A' + i)}, 2048)
		_, err := n1.group.Enqueue(ctx, partFrozen, epoch1, makeTestEnqueueReq(ptr1, id, baseMS+int64(i*10), payload))
		require.NoError(t, err)
		p1Expected[id] = payload
	}
	for i := range 4 {
		id := fmt.Sprintf("p1-cold-%02d", i)
		payload := bytes.Repeat([]byte{byte('a' + i)}, 2048)
		_, err := n1.group.Enqueue(ctx, partFrozen, epoch1, makeTestEnqueueReq(ptr1, id, baseMS+120_000+int64(i*10), payload))
		require.NoError(t, err)
		p1Expected[id] = payload
	}

	// Lease 2 hot items on P1 so inProgs restore is also exercised under low memory.
	clk.Advance(100 * time.Millisecond)
	claim1, err := n1.group.ClaimBatch(ctx, partFrozen, epoch1, queueengine.ClaimBatchReq{
		Pointer:     ptr1,
		MaxItems:    2,
		LeaseTTLMS:  60_000,
		Provisional: true,
		ClientID:    "w-p1",
	})
	require.NoError(t, err)
	require.Len(t, claim1.Items, 2)
	type leasedRec struct {
		itemKey stqueue.ItemKey
		token   stqueue.LogicalLeaseToken
	}
	var p1Leased []leasedRec
	for _, ci := range claim1.Items {
		require.False(t, ci.IsCold)
		conf, cerr := n1.group.ConfirmLease(ctx, partFrozen, epoch1, queueengine.ConfirmLeaseReq{
			ItemKey:    ci.ItemKey,
			Token:      ci.Token,
			LeaseTTLMS: 60_000,
			ClientID:   "w-p1",
		})
		require.NoError(t, cerr)
		p1Leased = append(p1Leased, leasedRec{itemKey: ci.ItemKey, token: conf.Token})
	}

	// Populate P2 (StateActive).
	for i := range 4 {
		_, err := n1.group.Enqueue(ctx, partActive, epoch1, makeTestEnqueueReq(ptr2, fmt.Sprintf("p2-init-%02d", i), baseMS+int64(i*10), bytes.Repeat([]byte{'P'}, 512)))
		require.NoError(t, err)
	}
	require.NoError(t, n1.group.FlushPendingReplicatedContext(ctx))

	// Freeze P1 in Pebble (StateFrozen).
	fResp, err := n1.group.FreezePartition(ctx, PartFreezeReq{
		PartitionID:   partFrozen,
		ExpectedEpoch: epoch1,
	})
	require.NoError(t, err)
	require.True(t, fResp.Committed)

	p1Before := n1.group.partition(partFrozen)
	require.NotNil(t, p1Before)
	require.Equal(t, pebblepool.StateFrozen, p1Before.poolMeta().State)
	// Flush Pebble so StateFrozen is durable on disk before simulating a restart
	// (pebblepool disables its own WAL and relies on explicit FlushContext).
	require.NoError(t, n1.pool.DBForGroup(groupID).FlushContext(ctx))
	wantSegs := p1Before.coldLog.ListSegments()
	wantColdDigest := computeColdLogSegmentsDigest(wantSegs)

	// Close cleanly to simulate a node restart with a much smaller ArenaMaxBytes.
	n1.close()
	budget1.Close()

	// Phase 2: Reopen entire QueueGroup with tiny ArenaMaxBytes (512B << 16 KiB P1 hot items!).
	n2, budget2 := openWithArenaCap(512)
	defer func() {
		n2.close()
		require.NoError(t, budget2.CheckConservation())
		budget2.Close()
	}()
	n2.group.MarkCPActivated(partFrozen, epoch1)
	n2.group.MarkCPActivated(partActive, epoch1)

	p1After := n2.group.partition(partFrozen)
	p2After := n2.group.partition(partActive)
	require.NotNil(t, p1After)
	require.NotNil(t, p2After)
	require.Equal(t, pebblepool.StateFrozen, p1After.poolMeta().State)
	require.Equal(t, pebblepool.StateActive, p2After.poolMeta().State)
	require.True(t, p1After.coldStore.IsFrozen())
	require.False(t, p2After.coldStore.IsFrozen())

	// P1's coldlog digest and segments must be completely unchanged!
	gotSegs := p1After.coldLog.ListSegments()
	require.Equal(t, wantSegs, gotSegs, "frozen partition coldlog segments must not change on low-memory reopen")
	require.Equal(t, wantColdDigest, computeColdLogSegmentsDigest(gotSegs))
	require.Zero(t, p1After.coldStore.Stats().SpillPoolInUseBytes)
	requireRawPebbleColdBijection(t, p1After)

	// Verify all P1 hot, leased inProg, and cold items are intact.
	require.Equal(t, int64(6), p1After.qv2.Stats().HotItems)
	require.Equal(t, int64(2), p1After.qv2.Stats().InProgItems)
	require.Equal(t, int64(4), p1After.qv2.Stats().ColdItems)
	for id, wantPayload := range p1Expected {
		it, gerr := p1After.qv2.GetItem(ctx, stqueue.HashItemID([]byte(id)))
		require.NoError(t, gerr, "frozen P1 missing item %s after low-memory reopen", id)
		require.Equal(t, wantPayload, it.Payload, "frozen P1 payload mismatch for %s", id)
	}

	// Verify P2 (StateActive) immediately serves live writes and claims!
	_, err = n2.group.Enqueue(ctx, partActive, epoch1, makeTestEnqueueReq(ptr2, "p2-live-after-reopen", baseMS+50, []byte("live-payload")))
	require.NoError(t, err)
	require.NoError(t, n2.group.FlushPendingReplicatedContext(ctx))
	clk.Advance(200 * time.Millisecond)
	p2Claim, err := n2.group.ClaimBatch(ctx, partActive, epoch1, queueengine.ClaimBatchReq{
		Pointer:     ptr2,
		MaxItems:    10,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "w-p2",
	})
	require.NoError(t, err)
	require.Len(t, p2Claim.Items, 5)
	for _, ci := range p2Claim.Items {
		conf, cerr := n2.group.ConfirmLease(ctx, partActive, epoch1, queueengine.ConfirmLeaseReq{
			ItemKey:    ci.ItemKey,
			Token:      ci.Token,
			LeaseTTLMS: 30_000,
			ClientID:   "w-p2",
		})
		require.NoError(t, cerr)
		require.NoError(t, n2.group.AckLease(ctx, partActive, epoch1, queueengine.AckLeaseReq{
			ItemKey:  ci.ItemKey,
			Token:    conf.Token,
			ClientID: "w-p2",
		}))
	}
	require.NoError(t, n2.group.FlushPendingReplicatedContext(ctx))
	require.Zero(t, p2After.qv2.Stats().HotItems)
	require.Zero(t, p2After.qv2.Stats().ColdItems)
	require.Zero(t, p2After.qv2.Stats().InProgItems)

	// Verify P1 can export a snapshot cleanly via PinSnapshotWithHandle + ReadPartitionSnapshotChunk!
	_, _, snapFiles, unpin, err := n2.group.PinSnapshotWithHandle(0)
	require.NoError(t, err)
	require.NotEmpty(t, snapFiles)
	unpin()

	readSnap, err := n2.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
		PartitionID:    partFrozen,
		OwnershipEpoch: epoch1,
		MaxBytes:       4 << 20,
	})
	require.NoError(t, err)
	require.True(t, readSnap.Done)
	n2.group.ClosePartitionSnapshotSession(readSnap.SnapID)

	// Verify P1 can UnfreezePartition back to StateActive and drain all its restored items cleanly!
	_, err = n2.group.UnfreezePartition(ctx, PartUnfreezeReq{
		PartitionID:   partFrozen,
		ExpectedEpoch: epoch1,
		NewEpoch:      epoch2,
	})
	require.NoError(t, err)
	n2.group.MarkCPActivated(partFrozen, epoch2)
	require.Equal(t, pebblepool.StateActive, p1After.poolMeta().State)
	require.False(t, p1After.coldStore.IsFrozen())

	for _, lr := range p1Leased {
		require.NoError(t, n2.group.AckLease(ctx, partFrozen, epoch2, queueengine.AckLeaseReq{
			ItemKey:  lr.itemKey,
			Token:    lr.token,
			ClientID: "w-p1",
		}))
	}
	// Claim and ack all remaining 6 hot + 4 cold items.
	clk.Advance(130 * time.Second)
	drained := 0
	for drained < 10 {
		cb, cerr := n2.group.ClaimBatch(ctx, partFrozen, epoch2, queueengine.ClaimBatchReq{
			Pointer:     ptr1,
			MaxItems:    16,
			LeaseTTLMS:  30_000,
			Provisional: true,
			ClientID:    "w-p1-drain",
		})
		require.NoError(t, cerr)
		require.NotEmpty(t, cb.Items, "expected remaining items on unfrozen P1 (drained=%d)", drained)
		for _, ci := range cb.Items {
			conf, cerr := n2.group.ConfirmLease(ctx, partFrozen, epoch2, queueengine.ConfirmLeaseReq{
				ItemKey:    ci.ItemKey,
				Token:      ci.Token,
				LeaseTTLMS: 30_000,
				ClientID:   "w-p1-drain",
			})
			require.NoError(t, cerr)
			require.NoError(t, n2.group.AckLease(ctx, partFrozen, epoch2, queueengine.AckLeaseReq{
				ItemKey:  ci.ItemKey,
				Token:    conf.Token,
				ClientID: "w-p1-drain",
			}))
			drained++
		}
	}
	require.NoError(t, n2.group.FlushPendingReplicatedContext(ctx))
	require.Zero(t, p1After.qv2.Stats().HotItems)
	require.Zero(t, p1After.qv2.Stats().ColdItems)
	require.Zero(t, p1After.qv2.Stats().InProgItems)
	require.NoError(t, budget2.CheckConservation())
}
