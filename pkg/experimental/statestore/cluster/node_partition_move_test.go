package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// laneCountingTransport wraps an RPCTransport to assert control vs bulk lane
// routing for partition migration RPCs.
type laneCountingTransport struct {
	inner     RPCTransport
	ctrlCalls atomic.Int32
	bulkCalls atomic.Int32
}

func (l *laneCountingTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	l.ctrlCalls.Add(1)
	return l.inner.Call(ctx, addr, msgID, payload)
}

func (l *laneCountingTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	l.bulkCalls.Add(1)
	return l.inner.CallBulk(ctx, addr, msgID, payload)
}

func waitForKVGroupsAlive(t *testing.T, tc *kvTestCluster, ctrl *Controller, gids ...uint32) {
	t.Helper()
	h := NewControllerPartitionHealth(ctrl)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		tbl := tc.coord.Table()
		allAlive := true
		for _, gid := range gids {
			if !h.IsGroupAlive(tbl, gid) {
				allAlive = false
				break
			}
		}
		if allAlive {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for KV groups %v to report alive", gids)
}

func waitForNodesReconciledVersion(t *testing.T, tc *kvTestCluster, wantVersion uint64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		allSynced := true
		for _, id := range tc.nodeOrder {
			n := tc.nodes[id]
			if cur := n.currentTable(); cur == nil || cur.Version < wantVersion {
				allSynced = false
				break
			}
		}
		if allSynced {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for all nodes to observe table version %d", wantVersion)
}

func findKVKeysForPartition(t *testing.T, tbl *Table, wantPart partition.PartitionID, prefix string, count int) []kvstore.Key {
	t.Helper()
	keys := make([]kvstore.Key, 0, count)
	for i := 0; i < 100000 && len(keys) < count; i++ {
		var tenant [32]byte
		binary.LittleEndian.PutUint64(tenant[0:8], uint64(i+1))
		binary.LittleEndian.PutUint64(tenant[8:16], uint64(wantPart)*131+uint64(i))
		k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, "mig", prefix, fmt.Sprintf("k-%d", i))
		require.NoError(t, err)
		row, _, ok := tbl.RouteKVKeyPartition(k)
		if ok && row.PartitionID == wantPart {
			keys = append(keys, k)
		}
	}
	require.Len(t, keys, count, "could not find %d distinct KV keys routing to partition %d", count, wantPart)
	return keys
}

// TestNodePartitionMoveAll9RPCsRoundTripAndRouting verifies all 9 partition
// migration RPC pairs (192..209) over real Node.HandleRPC + MemTransport +
// TransportPartitionMoveClient on a 3-node RF3 cluster, including control vs
// bulk lane selection and Step 6 write/read fencing prior to OwnerActivated.
func TestNodePartitionMoveAll9RPCsRoundTripAndRouting(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     2,
		rf:              3,
		useMemEngine:    true,
		useMemTransport: true,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	require.Len(t, tbl.KVShardIDs, 2)
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	g1Parts := tbl.PartitionsForGroup(g1)
	require.GreaterOrEqual(t, len(g1Parts), 2)
	partID := g1Parts[0].PartitionID
	partID2 := g1Parts[1].PartitionID

	spy := &laneCountingTransport{inner: tc.mt.Client("part-move-ctrl:9000")}
	client := NewTransportPartitionMoveClient(tc.coord.Table, spy)

	// 1. PartitionStatus (control lane) on G1 (active) and G2 (not hosted).
	st1, err := client.PartitionStatus(ctx, g1, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	require.NoError(t, st1.Err.Err())
	require.True(t, st1.Active)
	require.Equal(t, partition.OwnershipEpoch(1), st1.LocalEpoch)
	require.Equal(t, int32(1), spy.ctrlCalls.Load())
	require.Equal(t, int32(0), spy.bulkCalls.Load())

	st2, err := client.PartitionStatus(ctx, g2, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	require.ErrorIs(t, st2.Err.Err(), ErrPartNotFound)

	// Write 3 keys to partID on G1 through real Client so snapshot has multi-chunk data.
	keys := findKVKeysForPartition(t, tbl, partID, "rpc", 3)
	k1, k2, k3 := keys[0], keys[1], keys[2]
	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: k1, Value: []byte("alpha-value-payload-111111111111"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: k2, Value: []byte("beta-value-payload-2222222222222"), TTL: time.Hour})
	require.NoError(t, err)

	// 2 & 3. ReadSnapshotChunk + InstallSnapshotChunk (bulk lane, multi-chunk).
	bulkBefore := spy.bulkCalls.Load()
	var (
		snapID  uint64
		snapSeq partition.PartitionSeq
		cursor  []byte
		chunks  int
	)
	for {
		rResp, err := client.ReadSnapshotChunk(ctx, g1, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: 1,
			SnapID:         snapID,
			Cursor:         cursor,
			MaxBytes:       48,
		})
		require.NoError(t, err)
		require.NoError(t, rResp.Err.Err())
		if chunks == 0 {
			snapID = rResp.SnapID
			snapSeq = rResp.SnapSeq
		}
		chunks++

		iResp, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: 1,
			SnapID:        snapID,
			SnapSeq:       snapSeq,
			Entries:       rResp.Entries,
			Final:         rResp.Done,
			TargetGen:     1,
			ChunkIndex:    uint64(chunks - 1),
		})
		require.NoError(t, err)
		require.NoError(t, iResp.Err.Err())
		if rResp.Done {
			require.True(t, iResp.SnapInstalled)
			require.Equal(t, snapSeq, iResp.DurableSeq)
			break
		}
		cursor = rResp.NextCursor
	}
	require.GreaterOrEqual(t, chunks, 2, "expected multi-chunk snapshot transfer")
	require.Greater(t, spy.bulkCalls.Load(), bulkBefore, "SnapRead/SnapInstall must route via CallBulk")

	// Write a 3rd key after snapshot cut to exercise FetchTail + InstallTail.
	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: k3, Value: []byte("gamma-tail-value"), TTL: time.Hour})
	require.NoError(t, err)

	// 4 & 5. FetchTail + InstallTail (bulk lane).
	bulkBeforeTail := spy.bulkCalls.Load()
	fResp, err := client.FetchTail(ctx, g1, PartTailFetchReq{
		PartitionID:    partID,
		OwnershipEpoch: 1,
		AfterSeq:       snapSeq,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.NoError(t, fResp.Err.Err())
	require.NotEmpty(t, fResp.Batches)
	require.Equal(t, partition.PartitionSeq(3), fResp.CommittedSeq)

	tiResp, err := client.InstallTail(ctx, g2, PartTailInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		Batches:       fResp.Batches,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.NoError(t, tiResp.Err.Err())
	require.Equal(t, partition.PartitionSeq(3), tiResp.DurableSeq)
	require.Equal(t, bulkBeforeTail+2, spy.bulkCalls.Load(), "TailFetch/TailInstall must route via CallBulk")

	// 6. FreezePartition (control lane) on G1 for partID.
	ctrlBefore := spy.ctrlCalls.Load()
	frResp, err := client.FreezePartition(ctx, g1, PartFreezeReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
	})
	require.NoError(t, err)
	require.NoError(t, frResp.Err.Err())
	require.True(t, frResp.Committed)
	require.Equal(t, partition.PartitionSeq(3), frResp.FrozenAtSeq)
	require.Equal(t, ctrlBefore+1, spy.ctrlCalls.Load())

	// 7. UnfreezePartition (control lane) tested on partID2 (freeze then unfreeze with epoch bump).
	fr2, err := client.FreezePartition(ctx, g1, PartFreezeReq{
		PartitionID:   partID2,
		ExpectedEpoch: 1,
	})
	require.NoError(t, err)
	require.NoError(t, fr2.Err.Err())
	require.True(t, fr2.Committed)

	uf2, err := client.UnfreezePartition(ctx, g1, PartUnfreezeReq{
		PartitionID:   partID2,
		ExpectedEpoch: 1,
		NewEpoch:      2,
	})
	require.NoError(t, err)
	require.NoError(t, uf2.Err.Err())
	require.True(t, uf2.Unfrozen)
	stPart2, err := client.PartitionStatus(ctx, g1, PartStatusReq{PartitionID: partID2})
	require.NoError(t, err)
	require.NoError(t, stPart2.Err.Err())
	require.False(t, stPart2.Frozen)
	require.Equal(t, partition.OwnershipEpoch(2), stPart2.LocalEpoch)

	// 8. PublishOwner in CP -> ActivatePartition (control lane) on G2.
	_, err = tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		TargetGroupID:          g2,
	})
	require.NoError(t, err)
	_, err = tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.NoError(t, err)
	pubTbl, err := tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
		FrozenAtSeq:            3,
	})
	require.NoError(t, err)
	waitForNodesReconciledVersion(t, tc, pubTbl.Version)

	actResp, err := client.ActivatePartition(ctx, g2, PartActivateReq{
		PartitionID: partID,
		Epoch:       2,
		ExpectedSeq: 3,
		TargetGen:   1,
	})
	require.NoError(t, err)
	require.NoError(t, actResp.Err.Err())
	require.True(t, actResp.Activated)

	// Step 6 fencing MUST stay active on G2 until OwnerActivated == true in CP!
	g2Primary := tc.nodes[pubTbl.Shards[g2].Primary]
	_, _, _, _, _, fenceErr := g2Primary.validateKVShardAccess(ClientHeader{
		ShardID:        g2,
		Epoch:          pubTbl.Shards[g2].Epoch,
		TableVersion:   pubTbl.Version,
		PartitionID:    partID,
		OwnershipEpoch: 2,
	}, k1, true)
	require.ErrorIs(t, fenceErr, ErrPartFutureEpoch, "Step 6 write fence must stay active before CmdPartitionAckActivated")

	// AckActivated lifts Step 6 fence once SyncPartitionsFromTable observes OwnerActivated=true.
	ackTbl, err := tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionAckActivated,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 2,
		GroupID:                g2,
	})
	require.NoError(t, err)
	waitForNodesReconciledVersion(t, tc, ackTbl.Version)

	// 9. ReclaimPartition (control lane) on G1.
	recResp, err := client.ReclaimPartition(ctx, g1, PartReclaimReq{
		PartitionID:        partID,
		ReclaimBelowEpoch:  2,
		TargetGen:          1,
		ExpectedLocalEpoch: 1,
	})
	require.NoError(t, err)
	require.NoError(t, recResp.Err.Err())
	require.True(t, recResp.Reclaimed)

	// Verify real Client reads all 3 keys from G2 after cutover.
	_, err = tc.client.RefreshTable(ctx)
	require.NoError(t, err)
	_, got1, err := tc.client.KVGet(ctx, k1)
	require.NoError(t, err)
	require.Equal(t, []byte("alpha-value-payload-111111111111"), got1)
	_, got3, err := tc.client.KVGet(ctx, k3)
	require.NoError(t, err)
	require.Equal(t, []byte("gamma-tail-value"), got3)
}

// TestNodePartitionMoveNonPrimaryAndUnmountedRejection verifies that every
// migration RPC routes strictly to the primary of req.GroupID (followers return
// *NotPrimaryError; unmounted groups return *WrongShardError) and that
// follower pre-staging rejects wrong terms and non-follower nodes.
func TestNodePartitionMoveNonPrimaryAndUnmountedRejection(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     2,
		rf:              3,
		useMemEngine:    true,
		useMemTransport: true,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	g1 := tbl.KVShardIDs[0]
	sr := tbl.Shards[g1]
	partID := tbl.PartitionsForGroup(g1)[0].PartitionID

	var followerID string
	for _, id := range sr.Replicas {
		if id != sr.Primary {
			followerID = id
			break
		}
	}
	require.NotEmpty(t, followerID)
	follower := tc.nodes[followerID]
	primary := tc.nodes[sr.Primary]

	type rpcCase struct {
		name    string
		reqID   uint8
		respID  uint8
		payload []byte
		decode  func([]byte) (PartWireError, error)
	}
	makeCases := func(gid uint32) []rpcCase {
		return []rpcCase{
			{
				name:    "SnapRead",
				reqID:   MsgPartSnapReadReq,
				respID:  MsgPartSnapReadResp,
				payload: EncodePartSnapReadReq(PartSnapReadReq{GroupID: gid, PartitionID: partID, OwnershipEpoch: 1}),
				decode:  func(b []byte) (PartWireError, error) { r, e := DecodePartSnapReadResp(b); return r.Err, e },
			},
			{
				name:    "SnapInstall",
				reqID:   MsgPartSnapInstallReq,
				respID:  MsgPartSnapInstallResp,
				payload: EncodePartSnapInstallReq(PartSnapInstallReq{GroupID: gid, PartitionID: partID, ExpectedEpoch: 1, SnapID: 1, Final: true}),
				decode:  func(b []byte) (PartWireError, error) { r, e := DecodePartSnapInstallResp(b); return r.Err, e },
			},
			{
				name:    "TailFetch",
				reqID:   MsgPartTailFetchReq,
				respID:  MsgPartTailFetchResp,
				payload: EncodePartTailFetchReq(PartTailFetchReq{GroupID: gid, PartitionID: partID, OwnershipEpoch: 1}),
				decode:  func(b []byte) (PartWireError, error) { r, e := DecodePartTailFetchResp(b); return r.Err, e },
			},
			{
				name:    "TailInstall",
				reqID:   MsgPartTailInstallReq,
				respID:  MsgPartTailInstallResp,
				payload: EncodePartTailInstallReq(PartTailInstallReq{GroupID: gid, PartitionID: partID, ExpectedEpoch: 1}),
				decode:  func(b []byte) (PartWireError, error) { r, e := DecodePartTailInstallResp(b); return r.Err, e },
			},
			{
				name:    "Freeze",
				reqID:   MsgPartFreezeReq,
				respID:  MsgPartFreezeResp,
				payload: EncodePartFreezeReq(PartFreezeReq{GroupID: gid, PartitionID: partID, ExpectedEpoch: 1}),
				decode:  func(b []byte) (PartWireError, error) { r, e := DecodePartFreezeResp(b); return r.Err, e },
			},
			{
				name:    "Status",
				reqID:   MsgPartStatusReq,
				respID:  MsgPartStatusResp,
				payload: EncodePartStatusReq(PartStatusReq{GroupID: gid, PartitionID: partID}),
				decode:  func(b []byte) (PartWireError, error) { r, e := DecodePartStatusResp(b); return r.Err, e },
			},
			{
				name:    "Activate",
				reqID:   MsgPartActivateReq,
				respID:  MsgPartActivateResp,
				payload: EncodePartActivateReq(PartActivateReq{GroupID: gid, PartitionID: partID, Epoch: 2}),
				decode:  func(b []byte) (PartWireError, error) { r, e := DecodePartActivateResp(b); return r.Err, e },
			},
			{
				name:    "Unfreeze",
				reqID:   MsgPartUnfreezeReq,
				respID:  MsgPartUnfreezeResp,
				payload: EncodePartUnfreezeReq(PartUnfreezeReq{GroupID: gid, PartitionID: partID, ExpectedEpoch: 1, NewEpoch: 2}),
				decode:  func(b []byte) (PartWireError, error) { r, e := DecodePartUnfreezeResp(b); return r.Err, e },
			},
			{
				name:    "Reclaim",
				reqID:   MsgPartReclaimReq,
				respID:  MsgPartReclaimResp,
				payload: EncodePartReclaimReq(PartReclaimReq{GroupID: gid, PartitionID: partID, ReclaimBelowEpoch: 2}),
				decode:  func(b []byte) (PartWireError, error) { r, e := DecodePartReclaimResp(b); return r.Err, e },
			},
		}
	}

	// Non-primary follower MUST reject all 9 RPCs with *NotPrimaryError.
	for _, tcCase := range makeCases(g1) {
		t.Run("follower_"+tcCase.name, func(t *testing.T) {
			respID, respBytes, err := follower.HandleRPC(ctx, tcCase.reqID, tcCase.payload)
			require.NoError(t, err)
			require.Equal(t, tcCase.respID, respID)
			pe, err := tcCase.decode(respBytes)
			require.NoError(t, err)
			var npe *NotPrimaryError
			require.ErrorAs(t, pe.Err(), &npe, "expected *NotPrimaryError for %s on follower, got %v", tcCase.name, pe.Err())
		})
	}

	// Unmounted group MUST reject with *WrongShardError.
	for _, tcCase := range makeCases(9999) {
		t.Run("unmounted_"+tcCase.name, func(t *testing.T) {
			respID, respBytes, err := primary.HandleRPC(ctx, tcCase.reqID, tcCase.payload)
			require.NoError(t, err)
			require.Equal(t, tcCase.respID, respID)
			pe, err := tcCase.decode(respBytes)
			require.NoError(t, err)
			var wse *WrongShardError
			require.ErrorAs(t, pe.Err(), &wse, "expected *WrongShardError for %s on unmounted group, got %v", tcCase.name, pe.Err())
		})
	}

	// Internal MsgPartSnapStageReq rejects wrong term on follower and rejects primary mode.
	stageReqBytes := EncodePartSnapInstallReq(PartSnapInstallReq{
		GroupID:       g1,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        1,
		Final:         false,
	})
	badTermWire := make([]byte, 8+len(stageReqBytes))
	binary.LittleEndian.PutUint64(badTermWire[0:8], sr.Term+99)
	copy(badTermWire[8:], stageReqBytes)

	respID, respBytes, err := follower.HandleRPC(ctx, MsgPartSnapStageReq, badTermWire)
	require.NoError(t, err)
	require.Equal(t, MsgPartSnapStageResp, respID)
	stageResp, err := DecodePartSnapInstallResp(respBytes)
	require.NoError(t, err)
	require.ErrorIs(t, stageResp.Err.Err(), ErrTermStale)

	goodTermWire := make([]byte, 8+len(stageReqBytes))
	binary.LittleEndian.PutUint64(goodTermWire[0:8], sr.Term)
	copy(goodTermWire[8:], stageReqBytes)
	respID, respBytes, err = primary.HandleRPC(ctx, MsgPartSnapStageReq, goodTermWire)
	require.NoError(t, err)
	require.Equal(t, MsgPartSnapStageResp, respID)
	stageResp, err = DecodePartSnapInstallResp(respBytes)
	require.NoError(t, err)
	require.ErrorIs(t, stageResp.Err.Err(), ErrNotPrimary)
}

// TestNodePartitionMoveTargetGenAndPostPublishFencing verifies monotonic
// TargetGen fencing on SnapInstall / TailInstall / ActivatePartition, staging
// buffer reset on higher TargetGen, and rejection of SnapInstall / TailInstall
// after PublishOwner and after activation.
func TestNodePartitionMoveTargetGenAndPostPublishFencing(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     2,
		rf:              3,
		useMemEngine:    true,
		useMemTransport: true,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	partID := tbl.PartitionsForGroup(g1)[0].PartitionID
	client := NewTransportPartitionMoveClient(tc.coord.Table, tc.mt.Client("fence-ctrl:9000"))

	// Write 1 key on G1 and read snapshot.
	tgenKeys := findKVKeysForPartition(t, tbl, partID, "tgen", 2)
	k1, k2 := tgenKeys[0], tgenKeys[1]
	_, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1"), TTL: time.Hour})
	require.NoError(t, err)

	rResp, err := client.ReadSnapshotChunk(ctx, g1, PartSnapReadReq{
		PartitionID:    partID,
		OwnershipEpoch: 1,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.NoError(t, rResp.Err.Err())
	require.True(t, rResp.Done)

	// Stage non-final chunk at TargetGen=5.
	iResp, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        rResp.SnapID,
		SnapSeq:       rResp.SnapSeq,
		Entries:       rResp.Entries,
		Final:         false,
		TargetGen:     5,
	})
	require.NoError(t, err)
	require.NoError(t, iResp.Err.Err())
	require.False(t, iResp.SnapInstalled)

	// Stale TargetGen=4 chunk MUST be rejected with ErrPartStaleEpoch.
	staleSnap, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        rResp.SnapID + 100,
		SnapSeq:       rResp.SnapSeq,
		Entries:       rResp.Entries,
		Final:         true,
		TargetGen:     4,
	})
	require.NoError(t, err)
	require.ErrorIs(t, staleSnap.Err.Err(), ErrPartStaleEpoch)

	// Higher TargetGen=6 resets the old staging session and installs cleanly.
	freshSnap, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        rResp.SnapID + 1,
		SnapSeq:       rResp.SnapSeq,
		Entries:       rResp.Entries,
		Final:         true,
		TargetGen:     6,
	})
	require.NoError(t, err)
	require.NoError(t, freshSnap.Err.Err())
	require.True(t, freshSnap.SnapInstalled)

	// Delayed SnapInstall at TargetGen=5 MUST now fail closed.
	staleSnap2, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        rResp.SnapID + 2,
		SnapSeq:       rResp.SnapSeq,
		Entries:       rResp.Entries,
		Final:         true,
		TargetGen:     5,
	})
	require.NoError(t, err)
	require.ErrorIs(t, staleSnap2.Err.Err(), ErrPartStaleEpoch)

	// Write a 2nd key on G1 and fetch tail.
	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2"), TTL: time.Hour})
	require.NoError(t, err)
	tailResp, err := client.FetchTail(ctx, g1, PartTailFetchReq{
		PartitionID:    partID,
		OwnershipEpoch: 1,
		AfterSeq:       rResp.SnapSeq,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.NoError(t, tailResp.Err.Err())

	// Stale TargetGen=5 on TailInstall MUST be rejected with ErrPartStaleEpoch.
	staleTail, err := client.InstallTail(ctx, g2, PartTailInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		Batches:       tailResp.Batches,
		TargetGen:     5,
	})
	require.NoError(t, err)
	require.ErrorIs(t, staleTail.Err.Err(), ErrPartStaleEpoch)

	// Matching TargetGen=6 on TailInstall succeeds.
	okTail, err := client.InstallTail(ctx, g2, PartTailInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		Batches:       tailResp.Batches,
		TargetGen:     6,
	})
	require.NoError(t, err)
	require.NoError(t, okTail.Err.Err())
	require.Equal(t, partition.PartitionSeq(2), okTail.DurableSeq)

	// Stale TargetGen=5 on ActivatePartition MUST be rejected even directly on KVGroup.
	g2Primary := tc.nodes[tc.coord.Table().Shards[g2].Primary]
	_, actStaleErr := g2Primary.KVGroup(g2).ActivatePartition(ctx, PartActivateReq{
		GroupID:     g2,
		PartitionID: partID,
		Epoch:       2,
		ExpectedSeq: 2,
		TargetGen:   5,
	}, nil)
	require.ErrorIs(t, actStaleErr, ErrPartStaleEpoch)

	// PublishOwner in CP (OwnerGroupID=G2, Epoch=2, OwnerActivated=false) ->
	// after G2 observes the published table, SnapInstall & TailInstall at old
	// epoch 1 MUST be rejected!
	_, err = tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		TargetGroupID:          g2,
	})
	require.NoError(t, err)
	curRow, _ := tc.coord.Table().Partition(partID)
	curGen := curRow.Migration.TargetGen
	_, err = tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      curGen,
	})
	require.NoError(t, err)
	pubTbl, err := tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      curGen,
		FrozenAtSeq:            2,
	})
	require.NoError(t, err)
	waitForNodesReconciledVersion(t, tc, pubTbl.Version)

	postPubSnap, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        rResp.SnapID + 99,
		SnapSeq:       rResp.SnapSeq,
		Entries:       rResp.Entries,
		Final:         true,
		TargetGen:     6,
	})
	require.NoError(t, err)
	require.ErrorIs(t, postPubSnap.Err.Err(), ErrPartStaleEpoch, "SnapInstall must fail after PublishOwner")

	postPubTail, err := client.InstallTail(ctx, g2, PartTailInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		Batches:       tailResp.Batches,
		TargetGen:     6,
	})
	require.NoError(t, err)
	require.ErrorIs(t, postPubTail.Err.Err(), ErrPartStaleEpoch, "TailInstall must fail after PublishOwner")

	// Activate at Epoch=2 (direct KVGroup call since TargetGen=6 > CP gen=1 in this unit test)
	// and verify SnapInstall & TailInstall are also rejected after activation.
	actOK, err := g2Primary.KVGroup(g2).ActivatePartition(ctx, PartActivateReq{
		GroupID:     g2,
		PartitionID: partID,
		Epoch:       2,
		ExpectedSeq: 2,
		TargetGen:   6,
	}, nil)
	require.NoError(t, err)
	require.True(t, actOK.Activated)

	postActSnap, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 2,
		SnapID:        rResp.SnapID + 101,
		SnapSeq:       2,
		Entries:       rResp.Entries,
		Final:         true,
		TargetGen:     7,
	})
	require.NoError(t, err)
	require.ErrorIs(t, postActSnap.Err.Err(), ErrPartStaleEpoch, "SnapInstall must fail after activation")

	postActTail, err := client.InstallTail(ctx, g2, PartTailInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 2,
		Batches:       tailResp.Batches,
		TargetGen:     7,
	})
	require.NoError(t, err)
	require.ErrorIs(t, postActTail.Err.Err(), ErrPartStaleEpoch, "TailInstall must fail after activation")
}

// TestNodePartitionMoveReclaimEpochAndGenFencing verifies that ReclaimPartition
// enforces ExpectedLocalEpoch, ExpectedSnapEpoch, ReclaimBelowEpoch, and
// monotonic TargetGen without wiping fresh staging data on mismatch.
func TestNodePartitionMoveReclaimEpochAndGenFencing(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     2,
		rf:              3,
		useMemEngine:    true,
		useMemTransport: true,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	partID := tbl.PartitionsForGroup(g1)[0].PartitionID
	client := NewTransportPartitionMoveClient(tc.coord.Table, tc.mt.Client("reclaim-ctrl:9000"))

	k1 := findKVKeysForPartition(t, tbl, partID, "rec", 1)[0]
	_, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k1, Value: []byte("keep-me"), TTL: time.Hour})
	require.NoError(t, err)

	rResp, err := client.ReadSnapshotChunk(ctx, g1, PartSnapReadReq{
		PartitionID:    partID,
		OwnershipEpoch: 1,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.NoError(t, rResp.Err.Err())

	iResp, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        rResp.SnapID,
		SnapSeq:       rResp.SnapSeq,
		Entries:       rResp.Entries,
		Final:         true,
		TargetGen:     3,
	})
	require.NoError(t, err)
	require.NoError(t, iResp.Err.Err())
	require.True(t, iResp.SnapInstalled)

	// 1. Mismatched ExpectedLocalEpoch -> rejected.
	resp, err := client.ReclaimPartition(ctx, g2, PartReclaimReq{
		PartitionID:        partID,
		ReclaimBelowEpoch:  2,
		TargetGen:          3,
		ExpectedLocalEpoch: 2, // actual is 1
		ExpectedSnapEpoch:  1,
	})
	require.NoError(t, err)
	require.ErrorIs(t, resp.Err.Err(), ErrPartStaleEpoch)

	// 2. Mismatched ExpectedSnapEpoch -> rejected.
	resp, err = client.ReclaimPartition(ctx, g2, PartReclaimReq{
		PartitionID:        partID,
		ReclaimBelowEpoch:  2,
		TargetGen:          3,
		ExpectedLocalEpoch: 1,
		ExpectedSnapEpoch:  99, // actual is 1
	})
	require.NoError(t, err)
	require.ErrorIs(t, resp.Err.Err(), ErrPartStaleEpoch)

	// 3. Stale TargetGen -> rejected.
	resp, err = client.ReclaimPartition(ctx, g2, PartReclaimReq{
		PartitionID:        partID,
		ReclaimBelowEpoch:  2,
		TargetGen:          2, // stale (< 3)
		ExpectedLocalEpoch: 1,
		ExpectedSnapEpoch:  1,
	})
	require.NoError(t, err)
	require.ErrorIs(t, resp.Err.Err(), ErrPartStaleEpoch)

	// 4. ReclaimBelowEpoch <= localEpoch -> rejected.
	resp, err = client.ReclaimPartition(ctx, g2, PartReclaimReq{
		PartitionID:        partID,
		ReclaimBelowEpoch:  1,
		TargetGen:          3,
		ExpectedLocalEpoch: 1,
		ExpectedSnapEpoch:  1,
	})
	require.NoError(t, err)
	require.ErrorIs(t, resp.Err.Err(), ErrPartStaleEpoch)

	// Verify staging data survived all rejected reclaims intact!
	st, err := client.PartitionStatus(ctx, g2, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	require.NoError(t, st.Err.Err())
	require.False(t, st.Reclaimed)
	require.True(t, st.SnapInstalled)
	require.Equal(t, partition.OwnershipEpoch(1), st.SnapEpoch)
	require.Equal(t, rResp.SnapSeq, st.DurableSeq)

	// 5. Exact matching reclaim succeeds.
	resp, err = client.ReclaimPartition(ctx, g2, PartReclaimReq{
		PartitionID:        partID,
		ReclaimBelowEpoch:  2,
		TargetGen:          3,
		ExpectedLocalEpoch: 1,
		ExpectedSnapEpoch:  1,
	})
	require.NoError(t, err)
	require.NoError(t, resp.Err.Err())
	require.True(t, resp.Reclaimed)
}

// TestNodePartitionMoveActivateHardCPFenceAfterRecoverDeadDest verifies that
// when RecoverDeadDest has already rolled back CP ownership to G1 (bumping
// OwnershipEpoch), a delayed MsgPartActivateReq at the old epoch is rejected by
// handlePartActivate's authoritative cpVerify and NEVER commits kvPartOpActivate.
func TestNodePartitionMoveActivateHardCPFenceAfterRecoverDeadDest(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     2,
		rf:              3,
		useMemEngine:    true,
		useMemTransport: true,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	partID := tbl.PartitionsForGroup(g1)[0].PartitionID
	client := NewTransportPartitionMoveClient(tc.coord.Table, tc.mt.Client("cpfence-ctrl:9000"))

	k1 := findKVKeysForPartition(t, tbl, partID, "cpfence", 1)[0]
	_, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k1, Value: []byte("safe"), TTL: time.Hour})
	require.NoError(t, err)

	// Stage snapshot on G2 and freeze G1.
	rResp, err := client.ReadSnapshotChunk(ctx, g1, PartSnapReadReq{
		PartitionID:    partID,
		OwnershipEpoch: 1,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.NoError(t, rResp.Err.Err())

	iResp, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        rResp.SnapID,
		SnapSeq:       rResp.SnapSeq,
		Entries:       rResp.Entries,
		Final:         true,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.NoError(t, iResp.Err.Err())

	frResp, err := client.FreezePartition(ctx, g1, PartFreezeReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
	})
	require.NoError(t, err)
	require.NoError(t, frResp.Err.Err())

	// PublishOwner to G2 at Epoch=2 (OwnerActivated=false).
	_, err = tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		TargetGroupID:          g2,
	})
	require.NoError(t, err)
	_, err = tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.NoError(t, err)
	_, err = tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
		FrozenAtSeq:            frResp.FrozenAtSeq,
	})
	require.NoError(t, err)

	// Simulate RecoverDeadDest committing BEFORE delayed MsgPartActivateReq arrives:
	// OwnerGroupID reverts to G1, OwnershipEpoch bumps 2 -> 3, Aborting = true.
	_, err = tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionRecoverDeadDest,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 2,
	})
	require.NoError(t, err)

	// Delayed MsgPartActivateReq at old Epoch=2 MUST be rejected by cpVerify!
	actResp, err := client.ActivatePartition(ctx, g2, PartActivateReq{
		PartitionID: partID,
		Epoch:       2,
		ExpectedSeq: frResp.FrozenAtSeq,
		TargetGen:   1,
	})
	require.NoError(t, err)
	require.ErrorIs(t, actResp.Err.Err(), ErrPartStaleEpoch)
	require.False(t, actResp.Activated)

	// Verify G2 NEVER committed kvPartOpActivate!
	st2, err := client.PartitionStatus(ctx, g2, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	require.NoError(t, st2.Err.Err())
	require.False(t, st2.Active, "stale destination must remain inactive after RecoverDeadDest")
	require.Equal(t, partition.OwnershipEpoch(1), st2.LocalEpoch)
}

// TestNodePartitionMoveRF3FollowerFailoverAfterSnapAndTail verifies that
// RF3 follower pre-staging + WAL replication preserves 100% of snapshot and
// tail data on followers with zero InSync shrink, surviving immediate primary
// transfer right after SnapInstall + TailInstall.
func TestNodePartitionMoveRF3FollowerFailoverAfterSnapAndTail(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     2,
		rf:              3,
		useMemEngine:    false, // real pebblepool-kv
		useMemTransport: false, // real loopback TCP + disk-backed pebblepool
	})
	defer tc.close()

	tbl := tc.coord.Table()
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	partID := tbl.PartitionsForGroup(g1)[0].PartitionID
	client := NewTransportPartitionMoveClient(tc.coord.Table, tc.nodes[tc.nodeOrder[0]].transport)

	rf3Keys := findKVKeysForPartition(t, tbl, partID, "rf3", 2)
	k1, k2 := rf3Keys[0], rf3Keys[1]
	_, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k1, Value: []byte("snap-rf3-val"), TTL: time.Hour})
	require.NoError(t, err)

	rResp, err := client.ReadSnapshotChunk(ctx, g1, PartSnapReadReq{
		PartitionID:    partID,
		OwnershipEpoch: 1,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.NoError(t, rResp.Err.Err())

	iResp, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        rResp.SnapID,
		SnapSeq:       rResp.SnapSeq,
		Entries:       rResp.Entries,
		Final:         true,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.NoError(t, iResp.Err.Err())
	require.True(t, iResp.SnapInstalled)

	// Verify G2 kept full RF3 InSync with zero drops!
	require.Len(t, tc.coord.Table().Shards[g2].InSync, 3)

	// Write tail key on G1 and install onto G2.
	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: k2, Value: []byte("tail-rf3-val"), TTL: time.Hour})
	require.NoError(t, err)
	fResp, err := client.FetchTail(ctx, g1, PartTailFetchReq{
		PartitionID:    partID,
		OwnershipEpoch: 1,
		AfterSeq:       rResp.SnapSeq,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.NoError(t, fResp.Err.Err())
	tiResp, err := client.InstallTail(ctx, g2, PartTailInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		Batches:       fResp.Batches,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.NoError(t, tiResp.Err.Err())
	require.Equal(t, partition.PartitionSeq(2), tiResp.DurableSeq)

	// Transfer G2 primary to one of its followers immediately!
	srG2 := tc.coord.Table().Shards[g2]
	var newPrimaryID string
	for _, peer := range srG2.InSync {
		if peer != srG2.Primary {
			newPrimaryID = peer
			break
		}
	}
	require.NotEmpty(t, newPrimaryID)
	require.NoError(t, tc.nodes[srG2.Primary].SendTransferPrimary(ctx, srG2.Primary, g2, newPrimaryID, srG2.Term))

	// Wait until newPrimaryID is open and serving G2.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st, stErr := client.PartitionStatus(ctx, g2, PartStatusReq{PartitionID: partID})
		if stErr == nil && st.Err.OK() {
			require.True(t, st.SnapInstalled, "promoted RF3 follower must preserve SnapInstalled")
			require.Equal(t, partition.OwnershipEpoch(1), st.SnapEpoch)
			require.Equal(t, partition.PartitionSeq(2), st.DurableSeq, "promoted RF3 follower must preserve snapshot + tail DurableSeq")
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for promoted RF3 follower to report PartitionStatus")
}

// TestNodePartitionMoveControllerEndToEndRF3PebbleKV drives a real 2-group RF3
// cluster backed by real pebblepool-kv and loopback TCP transport through Steps
// 1..7 via Controller.StartPartitionMove and Controller.Step, verifying real
// Client reads and writes before, during, and after migration.
func TestNodePartitionMoveControllerEndToEndRF3PebbleKV(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     2,
		rf:              3,
		useMemEngine:    false, // real pebblepool-kv
		useMemTransport: false, // real loopback TCP transport
	})
	defer tc.close()

	tbl := tc.coord.Table()
	require.Len(t, tbl.KVShardIDs, 2)
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	g1Parts := tbl.PartitionsForGroup(g1)
	require.GreaterOrEqual(t, len(g1Parts), 2)
	partID := g1Parts[0].PartitionID
	siblingPartID := g1Parts[1].PartitionID

	e2eKeys := findKVKeysForPartition(t, tbl, partID, "e2e", 4)
	k1, k2, k3, k4 := e2eKeys[0], e2eKeys[1], e2eKeys[2], e2eKeys[3]
	kSib := findKVKeysForPartition(t, tbl, siblingPartID, "sib", 1)[0]

	// Pre-migration real Client writes on moving partition + sibling partition.
	_, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k1, Value: []byte("pre-move-1"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: k2, Value: []byte("pre-move-2"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: kSib, Value: []byte("sibling-stays-on-g1"), TTL: time.Hour})
	require.NoError(t, err)

	ctrlNode := tc.nodes[tc.nodeOrder[0]]
	ctrl := NewController(tc.coord, ctrlNode.ControllerConfig(ControllerConfig{
		Clock: tc.clk,
		PartitionMoveConfig: PartitionMoveConfig{
			FreezeOnlyWhenZeroLag: true,
		},
	}))

	waitForKVGroupsAlive(t, tc, ctrl, g1, g2)

	// Start Step 1a via Controller.StartPartitionMove.
	require.NoError(t, ctrl.StartPartitionMove(ctx, partID, g2))

	// Drive Controller.Step through Steps 1..7; write k3 after snapshot installs
	// (while still pre-freeze) so live tail replication is also exercised!
	wroteLiveTail := false
	moveClient := NewTransportPartitionMoveClient(tc.coord.Table, ctrlNode.transport)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		require.NoError(t, ctrl.Step(ctx))
		curTbl := tc.coord.Table()
		row, ok := curTbl.Partition(partID)
		require.True(t, ok)

		if !wroteLiveTail && row.Migration != nil && !row.Migration.FreezeSent {
			st2, stErr := moveClient.PartitionStatus(ctx, g2, PartStatusReq{PartitionID: partID})
			if stErr == nil && st2.Err.OK() && st2.SnapInstalled {
				_, setErr := tc.client.KVSet(ctx, kvstore.SetReq{Key: k3, Value: []byte("live-tail-3"), TTL: time.Hour})
				require.NoError(t, setErr)
				wroteLiveTail = true
			}
		}

		if row.Migration == nil && row.OwnerGroupID == g2 && row.OwnerActivated {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	finalTbl := tc.coord.Table()
	finalRow, ok := finalTbl.Partition(partID)
	require.True(t, ok)
	require.Nil(t, finalRow.Migration, "migration should complete to idle (Migration==nil)")
	require.Equal(t, g2, finalRow.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), finalRow.OwnershipEpoch)
	require.True(t, finalRow.OwnerActivated)
	require.True(t, wroteLiveTail, "expected live tail write to execute between snapshot install and freeze")

	// Verify both groups remained at full RF3 InSync with zero drops!
	require.Len(t, finalTbl.Shards[g1].InSync, 3)
	require.Len(t, finalTbl.Shards[g2].InSync, 3)

	// Verify Step 7 reclaimed former source G1.
	srcStatus, err := moveClient.PartitionStatus(ctx, g1, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	if rerr := srcStatus.Err.Err(); rerr != nil {
		require.True(t, errors.Is(rerr, ErrPartNotFound) || errors.Is(rerr, ErrPartReclaimed),
			"unexpected source status error after Step 7: %v", rerr)
	} else {
		require.True(t, srcStatus.Reclaimed, "former source must be reclaimed after Step 7")
	}

	// Verify real Client reads k1..k3 from G2, writes k4 onto G2, and still reads sibling on G1.
	waitForNodesReconciledVersion(t, tc, finalTbl.Version)
	_, err = tc.client.RefreshTable(ctx)
	require.NoError(t, err)

	for _, tcKV := range []struct {
		key kvstore.Key
		val string
	}{
		{k1, "pre-move-1"},
		{k2, "pre-move-2"},
		{k3, "live-tail-3"},
		{kSib, "sibling-stays-on-g1"},
	} {
		_, got, gErr := tc.client.KVGet(ctx, tcKV.key)
		require.NoError(t, gErr)
		require.Equal(t, []byte(tcKV.val), got)
	}

	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: k4, Value: []byte("post-move-4"), TTL: time.Hour})
	require.NoError(t, err)
	_, got4, err := tc.client.KVGet(ctx, k4)
	require.NoError(t, err)
	require.Equal(t, []byte("post-move-4"), got4)
}

// TestNodePartitionMoveControllerPartitionHealthAndRetarget verifies
// ControllerPartitionHealth.IsGroupAlive and PickRetargetGroup across 3 KV
// groups (excluding SrcGroupID, TargetGroupID, and dead/degraded groups).
func TestNodePartitionMoveControllerPartitionHealthAndRetarget(t *testing.T) {
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     3,
		rf:              3,
		useMemEngine:    true,
		useMemTransport: true,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	require.Len(t, tbl.KVShardIDs, 3)
	g1, g2, g3 := tbl.KVShardIDs[0], tbl.KVShardIDs[1], tbl.KVShardIDs[2]

	ctrlNode := tc.nodes[tc.nodeOrder[0]]
	ctrl := NewController(tc.coord, ctrlNode.ControllerConfig(ControllerConfig{
		Clock: tc.clk,
	}))
	waitForKVGroupsAlive(t, tc, ctrl, g1, g2, g3)

	h := NewControllerPartitionHealth(ctrl)
	partID := tbl.PartitionsForGroup(g1)[0].PartitionID
	row := tbl.Partitions[partID]
	row.Migration = &PartitionMigration{
		SrcGroupID:    g1,
		TargetGroupID: g2,
		TargetGen:     1,
	}

	picked, ok := h.PickRetargetGroup(tbl, row)
	require.True(t, ok)
	require.Equal(t, g3, picked, "PickRetargetGroup must pick healthy alternate group g3")

	// Degrading g3's primary must make g3 unavailable as a new/retarget
	// destination (IsGroupHealthyTarget == false, PickRetargetGroup skips g3),
	// while IsGroupAlive remains true while healthy live InSync peers can
	// still take over primary (P1-1 failover hysteresis).
	tblDegraded := tbl.Clone()
	p3 := tblDegraded.Shards[g3].Primary
	n3 := tblDegraded.Nodes[p3]
	n3.Degraded = true
	tblDegraded.Nodes[p3] = n3
	require.False(t, h.IsGroupHealthyTarget(tblDegraded, g3))
	require.True(t, h.IsGroupAlive(tblDegraded, g3), "group with 2 healthy live InSync peers must stay alive during failover")
	_, ok = h.PickRetargetGroup(tblDegraded, row)
	require.False(t, ok)

	// Marking a majority of g3's InSync replicas removed/dead MUST flip IsGroupAlive to false.
	tblDead := tbl.Clone()
	sr3 := tblDead.Shards[g3]
	for _, nid := range sr3.InSync[:2] {
		nr := tblDead.Nodes[nid]
		nr.Removed = true
		tblDead.Nodes[nid] = nr
	}
	require.False(t, h.IsGroupAlive(tblDead, g3), "group that lost InSync quorum must report not alive")

	// P1-1 failover hysteresis: during PlanElect / TransferPrimary where primary
	// is temporarily unopened (Role="init", Open=false) or MinCommittedTerm < Term
	// with live PreBarrierInSync peers, IsGroupAlive MUST stay true so ongoing
	// migrations retry RPCs instead of triggering AbortMigration or RecoverDeadDest.
	tblFailover := tbl.Clone()
	srF := tblFailover.Shards[g3]
	srF.Term++
	srF.PreBarrierInSync = append([]string(nil), srF.InSync...)
	tblFailover.Shards[g3] = srF

	reports := tc.coord.LatestReports()
	nowMono := tc.clk.MonoNow()
	// Simulate primary reporting Role="init", Open=false during promotion.
	pRep := reports[srF.Primary]
	pShards := make(map[uint32]ShardReport, len(pRep.Report.Shards))
	for sid, sr := range pRep.Report.Shards {
		pShards[sid] = sr
	}
	initSR := pShards[g3]
	initSR.Open = false
	initSR.Role = "init"
	initSR.Term = srF.Term
	pShards[g3] = initSR
	pRep.Report.Shards = pShards
	reportsCopy := make(map[string]NodeReportState, len(reports))
	for k, v := range reports {
		reportsCopy[k] = v
	}
	reportsCopy[srF.Primary] = pRep

	snapH := newControllerPartitionHealthSnapshot(ctrl, reportsCopy, nowMono)
	require.True(t, snapH.IsGroupAlive(tblFailover, g3), "group in mid-failover/transfer must remain alive")
	require.False(t, snapH.IsGroupHealthyTarget(tblFailover, g3), "unopened group must not be selected as a new target")
}

// TestNodePartitionMoveP0_1_PartialFanOutRetryAndIdempotency verifies that
// transient follower failures during both non-final and final chunks of a
// multi-chunk RF3 snapshot retry cleanly and idempotently without losing
// earlier chunks, corrupting SnapDigest, or dropping RF3 InSync membership.
func TestNodePartitionMoveP0_1_PartialFanOutRetryAndIdempotency(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     2,
		rf:              3,
		useMemEngine:    true,
		useMemTransport: true,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	partID := tbl.PartitionsForGroup(g1)[0].PartitionID
	client := NewTransportPartitionMoveClient(tc.coord.Table, tc.mt.Client("p01-retry-ctrl:9000"))

	// Write 4 distinct keys on G1 so small MaxBytes yields >= 3 chunks.
	keys := findKVKeysForPartition(t, tbl, partID, "p01retry", 4)
	for i, k := range keys {
		_, err := tc.client.KVSet(ctx, kvstore.SetReq{
			Key:   k,
			Value: []byte(fmt.Sprintf("chunk-payload-%d-xxxxxxxxxxxxxxxxxxxxxxxx", i)),
			TTL:   time.Hour,
		})
		require.NoError(t, err)
	}

	// Pull all snapshot chunks from G1 first so we can replay exact chunks on retry.
	var (
		snapID  uint64
		snapSeq partition.PartitionSeq
		cursor  []byte
		chunks  []PartSnapReadResp
	)
	for {
		rResp, err := client.ReadSnapshotChunk(ctx, g1, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: 1,
			SnapID:         snapID,
			Cursor:         cursor,
			MaxBytes:       40,
		})
		require.NoError(t, err)
		require.NoError(t, rResp.Err.Err())
		if len(chunks) == 0 {
			snapID = rResp.SnapID
			snapSeq = rResp.SnapSeq
		}
		chunks = append(chunks, rResp)
		if rResp.Done {
			break
		}
		cursor = rResp.NextCursor
	}
	require.GreaterOrEqual(t, len(chunks), 3, "need at least 3 chunks to test non-final + final retry")

	// Pick one follower of G2 to inject transient fan-out failures on chunk #1 (non-final)
	// and on the final chunk while the other follower succeeds.
	sr2 := tc.coord.Table().Shards[g2]
	var failFollowerAddr string
	for _, peerID := range sr2.InSync {
		if peerID != sr2.Primary {
			failFollowerAddr = tc.addrs[peerID]
			break
		}
	}
	require.NotEmpty(t, failFollowerAddr)

	var (
		failNonFinal atomic.Bool
		failFinal    atomic.Bool
	)
	tc.mt.SetDropHook(func(_, to string, msgID uint8, _ []byte, _ bool) error {
		if msgID != MsgPartSnapStageReq || to != failFollowerAddr {
			return nil
		}
		if failNonFinal.CompareAndSwap(true, false) {
			return ErrPeerUnavailable
		}
		if failFinal.CompareAndSwap(true, false) {
			return ErrPeerUnavailable
		}
		return nil
	})
	defer tc.mt.SetDropHook(nil)

	for i, ch := range chunks {
		req := PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: 1,
			SnapID:        snapID,
			SnapSeq:       snapSeq,
			Entries:       ch.Entries,
			Final:         ch.Done,
			TargetGen:     2,
			ChunkIndex:    uint64(i),
		}
		if i == 1 {
			failNonFinal.Store(true)
			firstResp, err := client.InstallSnapshotChunk(ctx, g2, req)
			require.NoError(t, err)
			require.ErrorIs(t, firstResp.Err.Err(), ErrPeerUnavailable, "expected injected non-final follower failure")
		}
		if ch.Done {
			failFinal.Store(true)
			firstResp, err := client.InstallSnapshotChunk(ctx, g2, req)
			require.NoError(t, err)
			require.ErrorIs(t, firstResp.Err.Err(), ErrPeerUnavailable, "expected injected final follower failure")
		}
		// Retry must succeed idempotently on the follower that already buffered/imported!
		resp, err := client.InstallSnapshotChunk(ctx, g2, req)
		require.NoError(t, err)
		require.NoError(t, resp.Err.Err())
		if ch.Done {
			require.True(t, resp.SnapInstalled)
			require.Equal(t, snapSeq, resp.DurableSeq)
		}
	}

	// All 3 RF3 replicas of G2 MUST remain InSync and hold all 4 keys with identical SnapDigest!
	require.Len(t, tc.coord.Table().Shards[g2].InSync, 3)
	var expectedDigest uint64
	for _, nid := range sr2.InSync {
		kvg := tc.nodes[nid].KVGroup(g2)
		require.NoError(t, kvg.FlushPendingReplicatedContext(ctx))
		p := kvg.partition(partID)
		require.NotNil(t, p, "replica %s missing staged partition", nid)
		meta := p.rawEng.Meta()
		require.NotZero(t, meta.SnapDigest, "replica %s missing persisted SnapDigest", nid)
		if expectedDigest == 0 {
			expectedDigest = meta.SnapDigest
		} else {
			require.Equal(t, expectedDigest, meta.SnapDigest, "replica %s SnapDigest mismatch", nid)
		}
		for i, k := range keys {
			_, val, err := p.tbl.Get(ctx, k, nil)
			require.NoError(t, err, "replica %s missing key %d", nid, i)
			require.Equal(t, []byte(fmt.Sprintf("chunk-payload-%d-xxxxxxxxxxxxxxxxxxxxxxxx", i)), val)
		}
	}
}

// TestNodePartitionMoveP0_1_DelayedSnapInstallAfterTailNeverFannedOut verifies
// that a delayed SnapInstall carrying an older SnapSeq after tail installation
// is rejected on the primary BEFORE fanning out MsgPartSnapStageReq to followers.
func TestNodePartitionMoveP0_1_DelayedSnapInstallAfterTailNeverFannedOut(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     2,
		rf:              3,
		useMemEngine:    true,
		useMemTransport: true,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	partID := tbl.PartitionsForGroup(g1)[0].PartitionID
	client := NewTransportPartitionMoveClient(tc.coord.Table, tc.mt.Client("p01-seq-ctrl:9000"))

	keys := findKVKeysForPartition(t, tbl, partID, "p01seq", 3)
	_, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: keys[0], Value: []byte("k1"), TTL: time.Hour})
	require.NoError(t, err)

	rResp, err := client.ReadSnapshotChunk(ctx, g1, PartSnapReadReq{
		PartitionID:    partID,
		OwnershipEpoch: 1,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.NoError(t, rResp.Err.Err())
	require.Equal(t, partition.PartitionSeq(1), rResp.SnapSeq)

	iResp, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        rResp.SnapID,
		SnapSeq:       rResp.SnapSeq,
		Entries:       rResp.Entries,
		Final:         true,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.NoError(t, iResp.Err.Err())

	// Install tail batches seq 2..3 onto G2.
	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: keys[1], Value: []byte("k2"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: keys[2], Value: []byte("k3"), TTL: time.Hour})
	require.NoError(t, err)

	fResp, err := client.FetchTail(ctx, g1, PartTailFetchReq{
		PartitionID:    partID,
		OwnershipEpoch: 1,
		AfterSeq:       1,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.NoError(t, fResp.Err.Err())
	tiResp, err := client.InstallTail(ctx, g2, PartTailInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		Batches:       fResp.Batches,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.NoError(t, tiResp.Err.Err())
	require.Equal(t, partition.PartitionSeq(3), tiResp.DurableSeq)

	// Observe follower fan-out RPCs while delivering a delayed SnapInstall(seq=1).
	var fanOutCount atomic.Int32
	tc.mt.SetDropHook(func(_, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == MsgPartSnapStageReq {
			fanOutCount.Add(1)
		}
		return nil
	})
	defer tc.mt.SetDropHook(nil)

	delayed, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        rResp.SnapID + 999,
		SnapSeq:       1, // older than installed tail seq=3!
		Entries:       rResp.Entries,
		Final:         true,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.ErrorIs(t, delayed.Err.Err(), ErrPartStaleEpoch)
	require.Zero(t, fanOutCount.Load(), "rejected SnapInstall must never fan out MsgPartSnapStageReq to followers")
}

// TestNodePartitionMoveP0_1_FollowerActivateMissingSeqFailsClosed verifies that
// kvPartOpActivate(expectedSeq=20) on a follower holding only seq=1 fails closed
// with ErrNeedCatchup instead of silently advancing AppliedPartitionSeq.
func TestNodePartitionMoveP0_1_FollowerActivateMissingSeqFailsClosed(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	fol, _, _ := openTestKVGroupPair(t, 201, true, false, clk)
	const partID = partition.PartitionID(42)

	// Stage a local snapshot at seq=1 on follower.
	_, err := fol.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       201,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        1,
		SnapSeq:       1,
		Entries:       nil,
		Final:         true,
		TargetGen:     1,
	})
	require.NoError(t, err)

	// Deliver kvPartOpActivate expecting seq=20 when follower only has seq=1.
	payload, err := partgroup.EncodeControlEnvelope(partID, 2, 20, partControlOp{
		Op:          partOpActivate,
		Epoch:       2,
		ExpectedSeq: 20,
	}, false)
	require.NoError(t, err)

	admitted, err := fol.staging.Admit([]shard.AdmitItem{{
		Kind:    shard.AdmitEngineRecord,
		LSN:     1,
		Payload: payload,
	}})
	require.False(t, admitted)
	require.ErrorIs(t, err, shard.ErrNeedsCatchup)

	_, err = fol.StageReplicated([]wal.Record{{
		ShardID:    201,
		Term:       1,
		LSN:        1,
		PrefixHash: 0x111,
		Type:       wal.RecPartitionBatch,
		Payload:    payload,
	}})
	require.ErrorIs(t, err, ErrNeedCatchup)
}

// TestNodePartitionMoveP0_2_LinearizableActivateRejectsStaleNonLeaderCache
// verifies that Node.fetchAuthoritativeTable NEVER trusts a non-leader voter's
// stale table cache (failing closed when only a non-leader is reachable, and
// following *NotLeaderError redirects over CallBulk to the real leader).
func TestNodePartitionMoveP0_2_LinearizableActivateRejectsStaleNonLeaderCache(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	mt := NewMemTransport(clk)

	// Build a standalone coordinator state:
	//   - stalePublishedTbl: Epoch=2, Owner=G2, OwnerActivated=false (pre-RecoverDeadDest)
	//   - liveCoord: Epoch=3, Owner=G1, Aborting=true (post-RecoverDeadDest)
	const (
		staleVoterAddr = "stale-voter:9000"
		realLeaderAddr = "real-leader:9000"
		destAddr       = "dest-node:9000"
	)
	liveCoord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "leader",
		LeaderAddr: realLeaderAddr,
	})
	defer func() { _ = liveCoord.Close() }()

	initTbl, err := liveCoord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: staleVoterAddr, AZ: "az-a", BootID: "n1-b1", Voter: true},
			{ID: "n2", Addr: destAddr, AZ: "az-b", BootID: "n2-b1", Voter: false},
		},
		RF:               1,
		NumRunShards:     1,
		NumKVShards:      2,
		KVPartitionCount: 2,
	})
	require.NoError(t, err)
	g1, g2 := initTbl.KVShardIDs[0], initTbl.KVShardIDs[1]
	partID := initTbl.PartitionsForGroup(g1)[0].PartitionID

	_, err = liveCoord.Propose(ctx, Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		TargetGroupID:          g2,
	})
	require.NoError(t, err)
	_, err = liveCoord.Propose(ctx, Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.NoError(t, err)
	stalePublishedTbl, err := liveCoord.Propose(ctx, Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
		FrozenAtSeq:            0,
	})
	require.NoError(t, err)
	// Real leader commits RecoverDeadDest (Owner reverts to G1, Epoch bumps 2 -> 3).
	_, err = liveCoord.Propose(ctx, Command{
		Type:                   CmdPartitionRecoverDeadDest,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 2,
	})
	require.NoError(t, err)

	var redirectToReal atomic.Bool
	var bulkCallsToLeader atomic.Int32
	mt.Register(staleVoterAddr, func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		require.Equal(t, MsgGetTableReq, msgID)
		req, decErr := DecodeGetTableReq(payload)
		require.NoError(t, decErr)
		if req.Linearizable {
			hint := ""
			if redirectToReal.Load() {
				hint = realLeaderAddr
			}
			b, encErr := EncodeGetTableResp(nil, hint, &NotLeaderError{LeaderAddr: hint})
			return MsgGetTableResp, b, encErr
		}
		// Non-linearizable cached read returns stalePublishedTbl!
		b, encErr := EncodeGetTableResp(stalePublishedTbl, "", nil)
		return MsgGetTableResp, b, encErr
	})
	mt.Register(realLeaderAddr, func(callCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		require.Equal(t, MsgGetTableReq, msgID)
		req, decErr := DecodeGetTableReq(payload)
		require.NoError(t, decErr)
		require.True(t, req.Linearizable, "fetchAuthoritativeTable MUST set Linearizable=true")
		bulkCallsToLeader.Add(1)
		authTbl, authErr := liveCoord.GetAuthoritativeTable(callCtx)
		b, encErr := EncodeGetTableResp(authTbl, realLeaderAddr, authErr)
		return MsgGetTableResp, b, encErr
	})

	// Build a RemoteCoordinator seeded ONLY with staleVoterAddr and prime its
	// cache with stalePublishedTbl (proving fetchAuthoritativeTable never trusts
	// RemoteCoordinator.RefreshTable or cached tables!).
	spyTr := &laneCountingTransport{inner: mt.Client(destAddr)}
	rc, err := NewRemoteCoordinator(RemoteCoordinatorConfig{
		Transport: mt.Client(destAddr),
		Seeds:     []string{staleVoterAddr},
		Clock:     clk,
	})
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()
	cached, err := rc.RefreshTable(ctx)
	require.NoError(t, err)
	require.Equal(t, stalePublishedTbl.Version, cached.Version)

	destNode := &Node{
		cfg:       NodeConfig{NodeID: "n2", Addr: destAddr},
		clock:     clk,
		coord:     rc,
		transport: spyTr,
	}
	destNode.advanceTable(stalePublishedTbl, true)

	destGroup, _, _ := openTestKVGroupPair(t, g2, true, false, clk)
	_, err = destGroup.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       g2,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        1,
		SnapSeq:       0,
		Final:         true,
		TargetGen:     1,
	})
	require.NoError(t, err)

	req := PartActivateReq{
		GroupID:     g2,
		PartitionID: partID,
		Epoch:       2,
		ExpectedSeq: 0,
		TargetGen:   1,
	}

	// Case A: Only staleVoterAddr responds (no leader hint) -> MUST fail closed
	// with *NotLeaderError (never using cached stalePublishedTbl!).
	_, errA := destGroup.ActivatePartition(ctx, req, func() error {
		return destNode.verifyPartitionActivateAgainstCP(ctx, req)
	})
	var nle *NotLeaderError
	require.ErrorAs(t, errA, &nle, "must fail closed with *NotLeaderError when no linearizable leader is reachable")
	require.GreaterOrEqual(t, spyTr.bulkCalls.Load(), int32(1), "linearizable GetTableReq must use CallBulk")
	require.Zero(t, spyTr.ctrlCalls.Load(), "linearizable GetTableReq must not use small Call lane")
	stA, err := destGroup.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	require.False(t, stA.Active)

	// Case B: staleVoterAddr returns *NotLeaderError{LeaderAddr: realLeaderAddr} ->
	// follows redirect over CallBulk to real leader, observes Epoch=3, rejects with ErrPartStaleEpoch!
	redirectToReal.Store(true)
	_, errB := destGroup.ActivatePartition(ctx, req, func() error {
		return destNode.verifyPartitionActivateAgainstCP(ctx, req)
	})
	require.ErrorIs(t, errB, ErrPartStaleEpoch)
	require.Equal(t, int32(1), bulkCallsToLeader.Load())
	stB, err := destGroup.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	require.False(t, stB.Active)
}

// TestNodePartitionMoveP0_3_FollowerStageRejectsMidFlightPromotion verifies that
// StagePartitionSnapshotChunkWithVerify re-checks follower mode/term inside
// snapImportMu + PauseAndDrainApply and rejects mid-flight promotion without
// overwriting primary data.
func TestNodePartitionMoveP0_3_FollowerStageRejectsMidFlightPromotion(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	g, _, _ := openTestKVGroupPair(t, 203, true, false, clk)
	const partID = partition.PartitionID(55)

	var calls atomic.Int32
	verifyFollower := func() error {
		// Pass initial upfront check, then simulate promotion to primary before
		// the snapImportMu + PauseAndDrainApply import window!
		if calls.Add(1) == 1 {
			return nil
		}
		return ErrNotPrimary
	}

	_, err := g.StagePartitionSnapshotChunkWithVerify(ctx, PartSnapInstallReq{
		GroupID:       203,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        77,
		SnapSeq:       1,
		Entries:       nil,
		Final:         true,
		TargetGen:     1,
	}, verifyFollower)
	require.ErrorIs(t, err, ErrNotPrimary)
	require.Nil(t, g.partition(partID), "aborted follower pre-stage must not open or overwrite partition")
}

// TestNodePartitionMoveP1_3_RecoverDeadDestMonotonicCPKnownEpochFencesOldRPCs
// verifies that after RecoverDeadDest bumps OwnershipEpoch (1 -> 2 -> 3) and
// reverts ownership back to G1, G2 retains monotonic cpKnownEpochs[partID]=3
// and rejects delayed Epoch-1 SnapInstall and TailInstall RPCs.
func TestNodePartitionMoveP1_3_RecoverDeadDestMonotonicCPKnownEpochFencesOldRPCs(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     2,
		rf:              3,
		useMemEngine:    true,
		useMemTransport: true,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	partID := tbl.PartitionsForGroup(g1)[0].PartitionID
	client := NewTransportPartitionMoveClient(tc.coord.Table, tc.mt.Client("p13-ctrl:9000"))

	k1 := findKVKeysForPartition(t, tbl, partID, "p13", 1)[0]
	_, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1"), TTL: time.Hour})
	require.NoError(t, err)

	rResp, err := client.ReadSnapshotChunk(ctx, g1, PartSnapReadReq{
		PartitionID:    partID,
		OwnershipEpoch: 1,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.NoError(t, rResp.Err.Err())
	iResp, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        rResp.SnapID,
		SnapSeq:       rResp.SnapSeq,
		Entries:       rResp.Entries,
		Final:         true,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.NoError(t, iResp.Err.Err())

	// PublishOwner (Epoch 2) -> RecoverDeadDest (Epoch 3, owner reverts to G1).
	_, err = tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		TargetGroupID:          g2,
	})
	require.NoError(t, err)
	_, err = tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.NoError(t, err)
	_, err = tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
		FrozenAtSeq:            1,
	})
	require.NoError(t, err)
	recTbl, err := tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionRecoverDeadDest,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 2,
	})
	require.NoError(t, err)
	waitForNodesReconciledVersion(t, tc, recTbl.Version)

	// G2 reconciles Epoch 3 where G1 owns partID again: cpKnownEpochs[partID] MUST remain 3!
	g2Primary := tc.nodes[recTbl.Shards[g2].Primary]
	require.NoError(t, g2Primary.ReconcileTable(ctx, recTbl))
	require.Equal(t, partition.OwnershipEpoch(3), g2Primary.KVGroup(g2).meta.CPKnownEpochFor(partID))

	// Delayed Epoch-1 SnapInstall and TailInstall MUST fail closed both via RPC and directly on KVGroup!
	staleSnap, err := client.InstallSnapshotChunk(ctx, g2, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        rResp.SnapID + 50,
		SnapSeq:       1,
		Entries:       rResp.Entries,
		Final:         true,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.ErrorIs(t, staleSnap.Err.Err(), ErrPartStaleEpoch)

	_, directSnapErr := g2Primary.KVGroup(g2).InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       g2,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        rResp.SnapID + 51,
		SnapSeq:       1,
		Entries:       rResp.Entries,
		Final:         true,
		TargetGen:     1,
	})
	require.ErrorIs(t, directSnapErr, ErrPartStaleEpoch)

	_, directTailErr := g2Primary.KVGroup(g2).InstallPartitionTail(ctx, PartTailInstallReq{
		GroupID:       g2,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		TargetGen:     1,
	})
	require.ErrorIs(t, directTailErr, ErrPartStaleEpoch)
}

// TestNodePartitionMoveP2_1_PersistStagingGenAndSnapDigestAcrossReopen verifies
// that StagingTargetGen and SnapDigest persist in pebblepool.PartitionMeta and
// survive reopenAllPartitionsFromDB so stale TargetGen remains fenced after reopen.
func TestNodePartitionMoveP2_1_PersistStagingGenAndSnapDigestAcrossReopen(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	g, _, _ := openTestKVGroupPair(t, 205, true, false, clk)
	const partID = partition.PartitionID(66)

	resp, err := g.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       205,
		PartitionID:   partID,
		ExpectedEpoch: 2,
		SnapID:        9,
		SnapSeq:       3,
		Entries:       nil,
		Final:         true,
		TargetGen:     7,
	})
	require.NoError(t, err)
	require.True(t, resp.SnapInstalled)

	metaBefore := g.partition(partID).rawEng.Meta()
	require.Equal(t, uint64(7), metaBefore.StagingTargetGen)
	require.NotZero(t, metaBefore.SnapDigest)

	// Reopen all partitions from pebblepool and clear volatile session state.
	g.closeAllMigrationSessions()
	require.NoError(t, g.reopenAllPartitionsFromDB(nil, g.EngineAppliedLSN()))

	p := g.partition(partID)
	require.NotNil(t, p)
	require.Equal(t, uint64(7), g.effectiveStagingGen(partID, p))
	require.Equal(t, metaBefore.SnapDigest, p.rawEng.Meta().SnapDigest)

	// Stale TargetGen=6 MUST remain rejected even after reopen!
	_, err = g.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       205,
		PartitionID:   partID,
		ExpectedEpoch: 2,
		SnapID:        10,
		SnapSeq:       3,
		Entries:       nil,
		Final:         true,
		TargetGen:     6,
	})
	require.ErrorIs(t, err, ErrPartStaleEpoch)
}

// TestNodePartitionMoveP1_SameEpochResnapshotWALReplay verifies that a same-epoch
// re-snapshot (higher SnapSeq / higher TargetGen with a different SnapDigest)
// before checkpointing past the first kvPartOpSnapInstall WAL record recovers
// cleanly on restart without failing with ErrNeedCatchup on the superseded digest.
func TestNodePartitionMoveP1_SameEpochResnapshotWALReplay(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	g, _, _ := openTestKVGroupPair(t, 206, true, false, clk)
	const partID = partition.PartitionID(77)

	// Install Snapshot 1: Epoch=1, TargetGen=1, SnapSeq=10, Entry "a"="1".
	resp1, err := g.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       206,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        1,
		SnapSeq:       10,
		Entries:       []PartSnapEntry{{Key: []byte("a"), Value: []byte("1")}},
		Final:         true,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.True(t, resp1.SnapInstalled)
	digest1 := g.partition(partID).rawEng.Meta().SnapDigest
	require.NotZero(t, digest1)

	// Install Snapshot 2 at the SAME epoch (e.g. CancelPreFreeze retry or ErrNeedCatchup
	// re-snapshot): Epoch=1, TargetGen=2, SnapSeq=20, Entry "a"="2", "b"="3".
	resp2, err := g.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       206,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        2,
		SnapSeq:       20,
		Entries: []PartSnapEntry{
			{Key: []byte("a"), Value: []byte("2")},
			{Key: []byte("b"), Value: []byte("3")},
		},
		Final:     true,
		TargetGen: 2,
	})
	require.NoError(t, err)
	require.True(t, resp2.SnapInstalled)
	digest2 := g.partition(partID).rawEng.Meta().SnapDigest
	require.NotEqual(t, digest1, digest2)

	// Simulate WAL replay of Snapshot 1's superseded kvPartOpSnapInstall record
	// against the durable Pebble/MemDB state holding Snapshot 2.
	supersededCtrl := partControlOp{
		Op:          partOpSnapInstall,
		SnapSeq:     10,
		SnapEpoch:   1,
		Incarnation: 1,
		TargetGen:   1,
		SnapDigest:  digest1,
	}
	require.True(t, g.isStaleControlRecord(partID, supersededCtrl),
		"superseded same-epoch partOpSnapInstall must be classified as stale during WAL replay")

	// A same-seq, same-gen record with a mismatched digest must NOT be classified
	// as stale and must still fail closed with shard.ErrNeedsCatchup.
	corruptCtrl := partControlOp{
		Op:          partOpSnapInstall,
		SnapSeq:     20,
		SnapEpoch:   1,
		Incarnation: 2,
		TargetGen:   2,
		SnapDigest:  digest1, // mismatched digest!
	}
	require.False(t, g.isStaleControlRecord(partID, corruptCtrl))
	require.ErrorIs(t, g.validateSnapInstallLocalData(partID, corruptCtrl), shard.ErrNeedsCatchup)
}

type adminMovePartitionRedirectTransport struct {
	inner      RPCTransport
	nodesByAdr map[string]*Node
}

func (t *adminMovePartitionRedirectTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID == MsgAdminMovePartition {
		if n := t.nodesByAdr[addr]; n != nil {
			return n.handleAdminMovePartition(ctx, payload)
		}
	}
	return t.inner.Call(ctx, addr, msgID, payload)
}

func (t *adminMovePartitionRedirectTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID == MsgAdminMovePartition {
		if n := t.nodesByAdr[addr]; n != nil {
			return n.handleAdminMovePartition(ctx, payload)
		}
	}
	return t.inner.CallBulk(ctx, addr, msgID, payload)
}

// TestNodePartitionMoveAdminCodecAndHandler verifies MsgAdminMovePartition
// binary codec round-trip, validation errors, non-leader redirect, leader
// Controller.StartPartitionMove execution, and Client.AdminMovePartition
// leader-redirect flow.
func TestNodePartitionMoveAdminCodecAndHandler(t *testing.T) {
	// 1. Binary codec round-trip for AdminMovePartitionReq (including 64-bit PartitionID > math.MaxUint32)
	// and AdminMovePartitionResp.
	for _, reqIn := range []AdminMovePartitionReq{
		{PartitionID: partition.PartitionID(42), TargetGroupID: 7},
		{PartitionID: partition.PartitionID(0x1_0000_0007), TargetGroupID: 19},
	} {
		rawReq := EncodeAdminMovePartitionReq(reqIn)
		require.Len(t, rawReq, 12, "AdminMovePartitionReq must encode 8B PartitionID + 4B TargetGroupID")
		reqOut, err := DecodeAdminMovePartitionReq(rawReq)
		require.NoError(t, err)
		require.Equal(t, reqIn, reqOut)

		// Truncated payloads fail cleanly; trailing bytes are ignored for forward-compatible extensions.
		_, err = DecodeAdminMovePartitionReq(rawReq[:7])
		require.ErrorIs(t, err, ErrInvalidMessage)
		_, err = DecodeAdminMovePartitionReq(rawReq[:11])
		require.ErrorIs(t, err, ErrInvalidMessage)
		extOut, err := DecodeAdminMovePartitionReq(append(append([]byte(nil), rawReq...), 0xFF))
		require.NoError(t, err)
		require.Equal(t, reqIn, extOut)
	}

	for _, tcErr := range []struct {
		name string
		err  error
	}{
		{"ok", nil},
		{"invalid_command", fmt.Errorf("%w: bad arg", ErrInvalidCommand)},
		{"not_found", fmt.Errorf("%w: partition 99", ErrPartNotFound)},
		{"not_leader", &NotLeaderError{LeaderAddr: "127.0.0.1:9100"}},
	} {
		t.Run("resp_codec_"+tcErr.name, func(t *testing.T) {
			rawResp := EncodeAdminMovePartitionResp(AdminMovePartitionResp{Err: EncodeWireError(tcErr.err)})
			gotResp, decErr := DecodeAdminMovePartitionResp(rawResp)
			require.NoError(t, decErr)
			gotErr := DecodeWireError(gotResp.Err)
			if tcErr.err == nil {
				require.NoError(t, gotErr)
				return
			}
			var wantNLE *NotLeaderError
			if errors.As(tcErr.err, &wantNLE) {
				var gotNLE *NotLeaderError
				require.ErrorAs(t, gotErr, &gotNLE)
				require.Equal(t, wantNLE.LeaderAddr, gotNLE.LeaderAddr)
			} else {
				require.ErrorIs(t, gotErr, errors.Unwrap(tcErr.err))
			}
		})
	}

	// 2. Handler validation + leader redirect + Controller.StartPartitionMove execution.
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     2,
		rf:              3,
		useMemEngine:    true,
		useMemTransport: true,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	g1Parts := tbl.PartitionsForGroup(g1)
	require.GreaterOrEqual(t, len(g1Parts), 2)
	part1 := g1Parts[0].PartitionID
	part2 := g1Parts[1].PartitionID

	leaderNode := tc.nodes[tc.nodeOrder[0]]
	ctrl := NewController(tc.coord, leaderNode.ControllerConfig(ControllerConfig{
		Clock: tc.clk,
	}))
	waitForKVGroupsAlive(t, tc, ctrl, g1, g2)

	// Point MemCoordinator leaderAddr to leaderNode's address for redirect verification.
	tc.coord.mu.Lock()
	tc.coord.leaderAddr = tc.addrs[tc.nodeOrder[0]]
	tc.coord.mu.Unlock()

	// Dedicated lightweight handler nodes avoid mutating live running Node fields under -race.
	adminLeaderNode := &Node{
		cfg:   NodeConfig{NodeID: tc.nodeOrder[0], Addr: tc.addrs[tc.nodeOrder[0]], Controller: ctrl},
		coord: tc.coord,
	}
	nonLeaderCoord := NewMemCoordinator(nil)
	defer func() { _ = nonLeaderCoord.Close() }()
	nonLeaderCoord.SetLeader(false)
	nonLeaderCoord.mu.Lock()
	nonLeaderCoord.leaderAddr = tc.addrs[tc.nodeOrder[0]]
	nonLeaderCoord.mu.Unlock()
	adminFollowerNode := &Node{
		cfg:   NodeConfig{NodeID: tc.nodeOrder[1], Addr: tc.addrs[tc.nodeOrder[1]]},
		coord: nonLeaderCoord,
	}

	// Invalid partition ID (0) -> ErrInvalidCommand.
	respID, respBytes, err := adminLeaderNode.handleAdminMovePartition(ctx, EncodeAdminMovePartitionReq(AdminMovePartitionReq{
		PartitionID:   0,
		TargetGroupID: g2,
	}))
	require.NoError(t, err)
	require.Equal(t, MsgAdminMovePartition, respID)
	resp, err := DecodeAdminMovePartitionResp(respBytes)
	require.NoError(t, err)
	require.ErrorIs(t, DecodeWireError(resp.Err), ErrInvalidCommand)

	// Invalid target group ID (0) -> ErrInvalidCommand.
	respID, respBytes, err = adminLeaderNode.handleAdminMovePartition(ctx, EncodeAdminMovePartitionReq(AdminMovePartitionReq{
		PartitionID:   part1,
		TargetGroupID: 0,
	}))
	require.NoError(t, err)
	require.Equal(t, MsgAdminMovePartition, respID)
	resp, err = DecodeAdminMovePartitionResp(respBytes)
	require.NoError(t, err)
	require.ErrorIs(t, DecodeWireError(resp.Err), ErrInvalidCommand)

	// Non-leader node returns *NotLeaderError pointing at leaderNode.
	respID, respBytes, err = adminFollowerNode.handleAdminMovePartition(ctx, EncodeAdminMovePartitionReq(AdminMovePartitionReq{
		PartitionID:   part1,
		TargetGroupID: g2,
	}))
	require.NoError(t, err)
	require.Equal(t, MsgAdminMovePartition, respID)
	resp, err = DecodeAdminMovePartitionResp(respBytes)
	require.NoError(t, err)
	var nle *NotLeaderError
	require.ErrorAs(t, DecodeWireError(resp.Err), &nle)
	require.Equal(t, tc.addrs[tc.nodeOrder[0]], nle.LeaderAddr)

	// Leader node initiates migration via Controller.StartPartitionMove.
	respID, respBytes, err = adminLeaderNode.handleAdminMovePartition(ctx, EncodeAdminMovePartitionReq(AdminMovePartitionReq{
		PartitionID:   part1,
		TargetGroupID: g2,
	}))
	require.NoError(t, err)
	require.Equal(t, MsgAdminMovePartition, respID)
	resp, err = DecodeAdminMovePartitionResp(respBytes)
	require.NoError(t, err)
	require.NoError(t, DecodeWireError(resp.Err))

	row1, ok := tc.coord.Table().Partition(part1)
	require.True(t, ok)
	require.NotNil(t, row1.Migration)
	require.Equal(t, g1, row1.Migration.SrcGroupID)
	require.Equal(t, g2, row1.Migration.TargetGroupID)

	// Duplicate move on already-migrating partition fails with ErrInvalidCommand.
	_, respBytes, err = adminLeaderNode.handleAdminMovePartition(ctx, EncodeAdminMovePartitionReq(AdminMovePartitionReq{
		PartitionID:   part1,
		TargetGroupID: g2,
	}))
	require.NoError(t, err)
	resp, err = DecodeAdminMovePartitionResp(respBytes)
	require.NoError(t, err)
	require.ErrorIs(t, DecodeWireError(resp.Err), ErrInvalidCommand)

	// 3. Client.AdminMovePartition follows *NotLeaderError redirect from follower to leader.
	nodesByAddr := map[string]*Node{
		tc.addrs[tc.nodeOrder[0]]: adminLeaderNode,
		tc.addrs[tc.nodeOrder[1]]: adminFollowerNode,
	}
	adminClient, err := NewClient(ClientConfig{
		Transport: &adminMovePartitionRedirectTransport{
			inner:      tc.mt.Client("admin-move-part-client:9000"),
			nodesByAdr: nodesByAddr,
		},
		Seeds: []string{tc.addrs[tc.nodeOrder[1]]}, // seed with non-leader first!
		Clock: tc.clk,
	})
	require.NoError(t, err)
	defer adminClient.Close()

	require.NoError(t, adminClient.AdminMovePartition(ctx, part2, g2))
	row2, ok := tc.coord.Table().Partition(part2)
	require.True(t, ok)
	require.NotNil(t, row2.Migration)
	require.Equal(t, g2, row2.Migration.TargetGroupID)
}

// TestPartSnapChunkIndexFailClosedWithoutBufferAndOutOfOrder verifies the P0
// ChunkIndex guard on both primary InstallPartitionSnapshotChunk and follower
// StagePartitionSnapshotChunk:
//   - Non-zero ChunkIndex when buf == nil (fresh group or after buffer eviction)
//     MUST fail closed with ErrCatchupAborted without creating an importer or
//     committing a truncated snapshot.
//   - Out-of-order ChunkIndex (skipping a chunk or regressing after ChunkIndex > 0)
//     MUST abort the staging buffer and fail closed with ErrCatchupAborted.
//   - Idempotent duplicate retries of the immediately preceding chunk succeed.
func TestPartSnapChunkIndexFailClosedWithoutBufferAndOutOfOrder(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	pri, _, _ := openTestKVGroupPair(t, 207, true, false, clk)
	fol, _, _ := openTestKVGroupPair(t, 208, false, false, clk)
	const partID = partition.PartitionID(88)

	// 1. Fresh primary and follower with buf == nil MUST reject ChunkIndex == 1.
	resp, err := pri.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       207,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        10,
		SnapSeq:       5,
		Entries:       []PartSnapEntry{{Key: []byte("k2"), Value: []byte("v2")}},
		Final:         true,
		TargetGen:     1,
		ChunkIndex:    1,
	})
	require.ErrorIs(t, err, ErrCatchupAborted)
	require.False(t, resp.SnapInstalled)
	require.Nil(t, pri.partition(partID), "must not create partition on rejected non-zero chunk")

	fResp, err := fol.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       208,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        10,
		SnapSeq:       5,
		Entries:       []PartSnapEntry{{Key: []byte("k2"), Value: []byte("v2")}},
		Final:         true,
		TargetGen:     1,
		ChunkIndex:    1,
	})
	require.ErrorIs(t, err, ErrCatchupAborted)
	require.False(t, fResp.SnapInstalled)

	// 2. Chunk 0 succeeds, then staging buffer eviction causes Chunk 1 to fail closed!
	chunk0 := PartSnapInstallReq{
		GroupID:       207,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        11,
		SnapSeq:       5,
		Entries:       []PartSnapEntry{{Key: []byte("k1"), Value: []byte("v1")}},
		Final:         false,
		TargetGen:     1,
		ChunkIndex:    0,
	}
	resp, err = pri.InstallPartitionSnapshotChunk(ctx, chunk0)
	require.NoError(t, err)
	require.False(t, resp.SnapInstalled)

	// Evict volatile staging buffer (simulating TTL expiry or WipeForInstall).
	pri.closeAllMigrationSessions()

	resp, err = pri.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       207,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        11,
		SnapSeq:       5,
		Entries:       []PartSnapEntry{{Key: []byte("k2"), Value: []byte("v2")}},
		Final:         true,
		TargetGen:     1,
		ChunkIndex:    1,
	})
	require.ErrorIs(t, err, ErrCatchupAborted)
	require.False(t, resp.SnapInstalled)

	// 3. Out-of-order ChunkIndex == 2 immediately after ChunkIndex == 0 aborts buffer.
	chunk0New := chunk0
	chunk0New.SnapID = 12
	_, err = pri.InstallPartitionSnapshotChunk(ctx, chunk0New)
	require.NoError(t, err)

	_, err = pri.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       207,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        12,
		SnapSeq:       5,
		Entries:       []PartSnapEntry{{Key: []byte("k3"), Value: []byte("v3")}},
		Final:         false,
		TargetGen:     1,
		ChunkIndex:    2, // skipped chunk 1!
	})
	require.ErrorIs(t, err, ErrCatchupAborted)
	_, installs, _ := pri.partMig.Counts()
	require.Zero(t, installs, "out-of-order chunk must detach and abort staging buffer")

	// 4. Valid contiguous stream (0 -> dup 0 -> 1 -> dup 1 -> out-of-order 0 fails; then fresh 0 -> 1(Final) succeeds).
	c0 := PartSnapInstallReq{
		GroupID:       207,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        13,
		SnapSeq:       5,
		Entries:       []PartSnapEntry{{Key: []byte("a"), Value: []byte("1")}},
		Final:         false,
		TargetGen:     1,
		ChunkIndex:    0,
	}
	_, err = pri.InstallPartitionSnapshotChunk(ctx, c0)
	require.NoError(t, err)
	// Duplicate retry of chunk 0 succeeds idempotently.
	_, err = pri.InstallPartitionSnapshotChunk(ctx, c0)
	require.NoError(t, err)

	c1 := PartSnapInstallReq{
		GroupID:       207,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        13,
		SnapSeq:       5,
		Entries:       []PartSnapEntry{{Key: []byte("b"), Value: []byte("2")}},
		Final:         false,
		TargetGen:     1,
		ChunkIndex:    1,
	}
	_, err = pri.InstallPartitionSnapshotChunk(ctx, c1)
	require.NoError(t, err)
	// Duplicate retry of chunk 1 succeeds idempotently.
	_, err = pri.InstallPartitionSnapshotChunk(ctx, c1)
	require.NoError(t, err)
	// Regressing back to ChunkIndex == 0 after ChunkIndex == 1 fails closed!
	_, err = pri.InstallPartitionSnapshotChunk(ctx, c0)
	require.ErrorIs(t, err, ErrCatchupAborted)

	// Fresh SnapID=14 starting at ChunkIndex 0 -> 1(Final) installs cleanly.
	c0Fresh := c0
	c0Fresh.SnapID = 14
	c1Fresh := c1
	c1Fresh.SnapID = 14
	c1Fresh.Final = true
	_, err = pri.InstallPartitionSnapshotChunk(ctx, c0Fresh)
	require.NoError(t, err)
	finalResp, err := pri.InstallPartitionSnapshotChunk(ctx, c1Fresh)
	require.NoError(t, err)
	require.True(t, finalResp.SnapInstalled)
	require.Equal(t, partition.PartitionSeq(5), finalResp.DurableSeq)
}
