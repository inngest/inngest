package queueclient

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

func TestClusterClient_LogicalLeaseAcrossLivePartitionMove(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()

	const (
		numNodes       = 3
		numQueueShards = 2
		queuePartCount = 2
		rf             = 3
	)
	var (
		handlerMu sync.RWMutex
		handlers  = make(map[string]cluster.Handler, numNodes)
		addrs     = make(map[string]string, numNodes)
		trs       = make(map[string]*tcp.Transport, numNodes)
	)
	nodeIDs := []string{"qcm-n1", "qcm-n2", "qcm-n3"}
	for _, id := range nodeIDs {
		tr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
		nid := id
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nid]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, cluster.ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		require.NoError(t, err)
		addrs[id] = addr
		trs[id] = tr
		t.Cleanup(func() { _ = tr.Close() })
	}

	leaseTTL := 600 * time.Millisecond
	maxDrift := 50 * time.Millisecond
	coord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   nodeIDs[0],
		LeaderAddr: addrs[nodeIDs[0]],
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})
	t.Cleanup(func() { _ = coord.Close() })

	initNodes := make([]cluster.NodeRow, numNodes)
	for i, id := range nodeIDs {
		initNodes[i] = cluster.NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     fmt.Sprintf("az-%d", i),
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}
	_, err := coord.Propose(ctx, cluster.Command{
		Type:                cluster.CmdInit,
		Nodes:               initNodes,
		RF:                  rf,
		NumQueueShards:      numQueueShards,
		QueuePartitionCount: queuePartCount,
		LeaseTTLMS:          leaseTTL.Milliseconds(),
		MaxDriftMS:          maxDrift.Milliseconds(),
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:        clk,
		LeaseTTL:     leaseTTL,
		MaxDrift:     maxDrift,
		StepInterval: 50 * time.Millisecond,
	})

	nodes := make(map[string]*cluster.Node, numNodes)
	for i, id := range nodeIDs {
		nd, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:                      id,
			Addr:                        addrs[id],
			AZ:                          fmt.Sprintf("az-%d", i),
			BootID:                      id + "-boot-1",
			Transport:                   trs[id],
			Coordinator:                 coord,
			Controller:                  ctrl,
			Clock:                       clk,
			DataDir:                     t.TempDir(),
			ReportInterval:              50 * time.Millisecond,
			KeyTTL:                      time.Hour,
			ClaimTTL:                    time.Hour,
			KVCacheBytes:                64 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             4 << 20,
			KVPebblePoolDBs:             2,
			QueueV2:                     true,
			QueuePebblePoolDBs:          2,
			QueueColdIndexMemTableBytes: 4 << 20,
			QueueUseMemColdIndex:        true,
			QueueLeaderInterval:         50 * time.Millisecond,
			QueueMaintInterval:          10 * time.Minute,
		})
		require.NoError(t, err)
		nodes[id] = nd
		handlerMu.Lock()
		handlers[id] = nd.HandleRPC
		handlerMu.Unlock()
		require.NoError(t, nd.Start(ctx))
		t.Cleanup(func() { _ = nd.Close() })
	}

	seeds := make([]string, len(nodeIDs))
	for i, id := range nodeIDs {
		seeds[i] = addrs[id]
	}

	clientTr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
	t.Cleanup(func() { _ = clientTr.Close() })
	rawClient, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    clientTr,
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   12,
		RetryBackoff: 15 * time.Millisecond,
	})
	require.NoError(t, err)
	qc := NewCluster(rawClient)

	health := cluster.NewControllerPartitionHealth(ctrl)
	require.Eventually(t, func() bool {
		for _, id := range nodeIDs {
			_, _ = nodes[id].SendReport(ctx)
		}
		tbl := coord.Table()
		if tbl == nil || len(tbl.QueueShardIDs) < 2 {
			return false
		}
		return health.IsGroupHealthyTarget(tbl, tbl.QueueShardIDs[0]) &&
			health.IsGroupHealthyTarget(tbl, tbl.QueueShardIDs[1])
	}, 10*time.Second, 50*time.Millisecond)

	tbl := coord.Table()
	srcGroup, dstGroup := tbl.QueueShardIDs[0], tbl.QueueShardIDs[1]
	srcParts := tbl.PartitionsForGroup(srcGroup)
	require.Len(t, srcParts, 1)
	partID := srcParts[0].PartitionID

	var srcScope [16]byte
	for i := uint64(1); i < 100_000; i++ {
		var cand [16]byte
		binary.BigEndian.PutUint64(cand[8:], i)
		if row, _, ok := tbl.RouteQueueGroupPartition(cand); ok && row.PartitionID == partID {
			srcScope = cand
			break
		}
	}
	require.NotEqual(t, [16]byte{}, srcScope)

	ptr := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L1: [16]byte{1}, L2: [16]byte{2}, L3: [16]byte{3}, L4: srcScope},
		BucketID: 1,
		KeyHash:  77,
	}
	nowMS := clk.NowMS()
	for i := range 2 {
		var gid [16]byte
		gid[15] = byte(i + 1)
		_, err := qc.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "qc-move-item-%d", i),
			GroupID: gid,
			AtMS:    nowMS + int64(i),
			Payload: fmt.Appendf(nil, "qc-move-payload-%d", i),
		})
		require.NoError(t, err)
	}

	claimed, err := qc.ClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    2,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "qc-worker",
	})
	require.NoError(t, err)
	require.Len(t, claimed.Items, 2)
	for _, it := range claimed.Items {
		require.True(t, it.LogicalToken.IsValid())
		require.Equal(t, partID, it.LogicalToken.PartitionID)
		_, err := qc.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash:   it.ItemIDHash,
			LeaseToken:   it.LeaseToken,
			LogicalToken: it.LogicalToken,
			LeaseTTLMS:   30_000,
			ClientID:     "qc-worker",
		})
		require.NoError(t, err)
	}

	// Move partID from srcGroup -> dstGroup.
	moveClient := cluster.NewTransportPartitionMoveClient(coord.Table, clientTr)
	orch := cluster.NewPartitionMoveOrchestrator(coord, moveClient, health, cluster.PartitionMoveConfig{
		SnapChunkBytes: 32 << 10,
		TailFetchBytes: 64 << 10,
	})
	rowBefore, ok := coord.Table().Partition(partID)
	require.True(t, ok)
	_, err = coord.Propose(ctx, cluster.Command{
		Type:                   cluster.CmdPartitionStartMigration,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: rowBefore.OwnershipEpoch,
		TargetGroupID:          dstGroup,
	})
	require.NoError(t, err)

	moved := false
	for step := range 128 {
		done, stepErr := orch.StepPartitionMove(ctx, uint64(step+1), coord.Table(), partID)
		if stepErr != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if done {
			moved = true
			break
		}
	}
	require.True(t, moved)
	finalTbl := coord.Table()
	rowAfter, ok := finalTbl.Partition(partID)
	require.True(t, ok)
	require.Equal(t, dstGroup, rowAfter.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), rowAfter.OwnershipEpoch)
	for _, nid := range nodeIDs {
		require.NoError(t, nodes[nid].ReconcileTable(ctx, finalTbl))
	}

	// ExtendLease + AckLeaseBatch through clients/queue.ClusterClient using pre-move LogicalTokens!
	expMS, err := qc.ExtendLease(ctx, stqueue.ExtendLeaseReq{
		ItemIDHash:    claimed.Items[0].ItemIDHash,
		LeaseToken:    claimed.Items[0].LeaseToken,
		LogicalToken:  claimed.Items[0].LogicalToken,
		NewLeaseTTLMS: 60_000,
		ClientID:      "qc-worker",
	})
	require.NoError(t, err)
	require.Greater(t, expMS, nowMS)

	ackResp, err := qc.AckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{
		Items: []stqueue.AckLeaseReq{
			{ItemIDHash: claimed.Items[0].ItemIDHash, LeaseToken: claimed.Items[0].LeaseToken, LogicalToken: claimed.Items[0].LogicalToken},
			{ItemIDHash: claimed.Items[1].ItemIDHash, LeaseToken: claimed.Items[1].LeaseToken, LogicalToken: claimed.Items[1].LogicalToken},
		},
	})
	require.NoError(t, err)
	require.Len(t, ackResp.Results, 2)
	require.NoError(t, ackResp.Results[0].Err)
	require.NoError(t, ackResp.Results[1].Err)
}
