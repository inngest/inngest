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
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storeerr"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

func TestLocalBackend_ConfirmLeaseBatchAndAckLeaseBatch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	dir := t.TempDir()

	lb, err := OpenLocal(ctx, dir, LocalOptions{
		Clock:               clk,
		MaintenanceInterval: time.Hour,
		ShardID:             1,
	})
	require.NoError(t, err)
	defer func() { _ = lb.Close() }()

	baseMS := clk.NowMS()
	ptr := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L1: [16]byte{1}, L2: [16]byte{2}, L3: [16]byte{3}, L4: [16]byte{4}},
		BucketID: 1,
		KeyHash:  7,
	}
	for i := 0; i < 4; i++ {
		var gid [16]byte
		gid[15] = byte(i + 1)
		_, err := lb.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("local-batch-%d", i)),
			AtMS:    baseMS - 10 + int64(i),
			Payload: []byte("p"),
		})
		require.NoError(t, err)
	}

	cl, err := lb.ClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    4,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "local-w1",
	})
	require.NoError(t, err)
	require.Len(t, cl.Items, 4)

	// Confirm 3 valid + 1 wrong token in 1 WAL record, preserving order.
	lsnBefore := lb.Table().AppliedLSN()
	cResp, err := lb.ConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{
		Items: []stqueue.ConfirmLeaseReq{
			{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, LeaseTTLMS: 11_000, ClientID: "local-w1"},
			{ItemIDHash: cl.Items[1].ItemIDHash, LeaseToken: cl.Items[1].LeaseToken + 99, LeaseTTLMS: 12_000, ClientID: "local-w1"},
			{ItemIDHash: cl.Items[2].ItemIDHash, LeaseToken: cl.Items[2].LeaseToken, LeaseTTLMS: 13_000, ClientID: "local-w1"},
			{ItemIDHash: cl.Items[3].ItemIDHash, LeaseToken: cl.Items[3].LeaseToken, LeaseTTLMS: 14_000, ClientID: "local-w1"},
		},
	})
	require.NoError(t, err)
	require.Len(t, cResp.Results, 4)
	require.Equal(t, lsnBefore+1, lb.Table().AppliedLSN())
	require.NoError(t, cResp.Results[0].Err)
	require.Equal(t, baseMS+11_000, cResp.Results[0].LeaseExpiresAtMS)
	require.ErrorIs(t, cResp.Results[1].Err, stqueue.ErrInvalidLease)
	require.NoError(t, cResp.Results[2].Err)
	require.Equal(t, baseMS+13_000, cResp.Results[2].LeaseExpiresAtMS)
	require.NoError(t, cResp.Results[3].Err)
	require.Equal(t, baseMS+14_000, cResp.Results[3].LeaseExpiresAtMS)

	// Ack all 4 in 1 WAL record: items 0,2,3 are confirmed so they succeed,
	// while item 1 is still an unconfirmed volatile reservation and rejects
	// per-item with ErrInvalidLease (Decision 1).
	lsnBeforeAck := lb.Table().AppliedLSN()
	aResp, err := lb.AckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{
		Items: []stqueue.AckLeaseReq{
			{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, ClientID: "local-w1"},
			{ItemIDHash: cl.Items[1].ItemIDHash, LeaseToken: cl.Items[1].LeaseToken, ClientID: "local-w1"},
			{ItemIDHash: cl.Items[2].ItemIDHash, LeaseToken: cl.Items[2].LeaseToken, ClientID: "local-w1"},
			{ItemIDHash: cl.Items[3].ItemIDHash, LeaseToken: cl.Items[3].LeaseToken, ClientID: "local-w1"},
		},
	})
	require.NoError(t, err)
	require.Len(t, aResp.Results, 4)
	require.Equal(t, lsnBeforeAck+1, lb.Table().AppliedLSN())
	require.NoError(t, aResp.Results[0].Err, "ack[0]")
	require.ErrorIs(t, aResp.Results[1].Err, stqueue.ErrInvalidLease, "ack[1] unconfirmed volatile lease")
	require.NoError(t, aResp.Results[2].Err, "ack[2]")
	require.NoError(t, aResp.Results[3].Err, "ack[3]")

	// Confirm item 1 with piggybacked Park in 1 WAL record, then ack item 1.
	lsnBeforeConfirmPark := lb.Table().AppliedLSN()
	cpResp, err := lb.ConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{
		Items: []stqueue.ConfirmLeaseReq{
			{ItemIDHash: cl.Items[1].ItemIDHash, LeaseToken: cl.Items[1].LeaseToken, LeaseTTLMS: 12_000, ClientID: "local-w1"},
		},
		Park: &stqueue.ConfirmLeasePark{
			Pointer:  ptr,
			WakeAtMS: baseMS + 15_000,
		},
	})
	require.NoError(t, err)
	require.Len(t, cpResp.Results, 1)
	require.NoError(t, cpResp.Results[0].Err)
	require.Equal(t, lsnBeforeConfirmPark+1, lb.Table().AppliedLSN())
	require.NoError(t, lb.AckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: cl.Items[1].ItemIDHash,
		LeaseToken: cl.Items[1].LeaseToken,
		ClientID:   "local-w1",
	}))
}

func TestClusterClient_NilClientBatchErrors(t *testing.T) {
	ctx := context.Background()
	cc := NewCluster(nil)

	_, err := cc.ConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{})
	require.ErrorIs(t, err, storeerr.ErrNilClusterClient)

	_, err = cc.AckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{})
	require.ErrorIs(t, err, storeerr.ErrNilClusterClient)
}

func TestClusterClient_SingleAndMultiShardLeaseBatch(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()

	const (
		numNodes       = 2
		numQueueShards = 2
		rf             = 2
	)
	var (
		handlerMu sync.RWMutex
		handlers  = make(map[string]cluster.Handler, numNodes)
		addrs     = make(map[string]string, numNodes)
		trs       = make(map[string]*tcp.Transport, numNodes)
	)
	nodeIDs := []string{"qc-n1", "qc-n2"}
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
		Type:           cluster.CmdInit,
		Nodes:          initNodes,
		RF:             rf,
		NumKVShards:    1,
		NumQueueShards: numQueueShards,
		LeaseTTLMS:     leaseTTL.Milliseconds(),
		MaxDriftMS:     maxDrift.Milliseconds(),
	})
	require.NoError(t, err)

	nodes := make(map[string]*cluster.Node, numNodes)
	for i, id := range nodeIDs {
		n, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:               id,
			Addr:                 addrs[id],
			AZ:                   fmt.Sprintf("az-%d", i),
			BootID:               id + "-boot-1",
			Clock:                clk,
			Coordinator:          coord,
			Transport:            trs[id],
			DataDir:              t.TempDir(),
			ReportInterval:       75 * time.Millisecond,
			KeyTTL:               time.Hour,
			ClaimTTL:             time.Hour,
			KVCacheBytes:         64 << 20,
			KVMinBlockCacheBytes: 8 << 20,
			KVMemTableBytes:      4 << 20,
			KVPebblePoolDBs:      2,
			QueueUseMemColdIndex: true,
		})
		require.NoError(t, err)
		nodes[id] = n
		handlerMu.Lock()
		handlers[id] = n.HandleRPC
		handlerMu.Unlock()
		require.NoError(t, n.Start(ctx))
		t.Cleanup(func() { _ = n.Close() })
	}

	seeds := make([]string, len(nodeIDs))
	for i, id := range nodeIDs {
		seeds[i] = addrs[id]
	}
	clientTr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
	t.Cleanup(func() { _ = clientTr.Close() })
	rawClient, err := cluster.NewClient(cluster.ClientConfig{
		Clock:        clk,
		Transport:    clientTr,
		Seeds:        seeds,
		MaxRetries:   12,
		RetryBackoff: 15 * time.Millisecond,
	})
	require.NoError(t, err)
	cc := NewCluster(rawClient)

	require.Eventually(t, func() bool {
		tbl := coord.Table()
		if tbl == nil || len(tbl.QueueShardIDs) != numQueueShards {
			return false
		}
		for _, sid := range tbl.QueueShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" {
				return false
			}
			if nodes[sr.Primary].QueueShard(sid) == nil {
				return false
			}
		}
		return true
	}, 10*time.Second, 25*time.Millisecond)

	shardIDs := cc.QueueShardIDs()
	require.Len(t, shardIDs, numQueueShards)
	tbl := coord.Table()
	findGroup := func(sid uint32, seed uint64) [16]byte {
		for k := seed; k < seed+10_000; k++ {
			var g [16]byte
			binary.LittleEndian.PutUint64(g[:8], k)
			binary.LittleEndian.PutUint64(g[8:], ^k)
			if sr, ok := tbl.RouteQueueGroup(g); ok && sr.ShardID == sid {
				return g
			}
		}
		t.Fatalf("no group routed to shard %d", sid)
		return [16]byte{}
	}

	nowMS := clk.NowMS()
	var claimed [2][]stqueue.ClaimedItem
	for sIdx, sid := range shardIDs {
		g := findGroup(sid, uint64(500+sIdx*100))
		ptr := stqueue.PointerKey{
			Scope:    stqueue.ScopePath{L1: [16]byte{1}, L4: g},
			BucketID: 1,
			KeyHash:  uint64(sIdx + 1),
		}
		for j := 0; j < 2; j++ {
			var gid [16]byte
			gid[14] = byte(sIdx + 1)
			gid[15] = byte(j + 1)
			_, err := cc.Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("cc-s%d-i%d", sIdx, j)),
				AtMS:    nowMS - 10 + int64(j),
				Payload: []byte("payload"),
			})
			require.NoError(t, err)
		}
		cl, err := cc.ClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    2,
			LeaseTTLMS:  5_000,
			Provisional: true,
			ClientID:    "cc-w1",
		})
		require.NoError(t, err)
		require.Len(t, cl.Items, 2)
		claimed[sIdx] = cl.Items
	}

	// Single-shard ConfirmLeaseBatch via ClusterClient.
	singleResp, err := cc.ConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{
		Items: []stqueue.ConfirmLeaseReq{
			{ItemIDHash: claimed[0][0].ItemIDHash, LeaseToken: claimed[0][0].LeaseToken, LeaseTTLMS: 15_000, ClientID: "cc-w1"},
			{ItemIDHash: claimed[0][1].ItemIDHash, LeaseToken: claimed[0][1].LeaseToken, LeaseTTLMS: 16_000, ClientID: "cc-w1"},
		},
	})
	require.NoError(t, err)
	require.Len(t, singleResp.Results, 2)
	require.NoError(t, singleResp.Results[0].Err)
	require.NoError(t, singleResp.Results[1].Err)
	require.Less(t, singleResp.Results[0].LeaseExpiresAtMS, singleResp.Results[1].LeaseExpiresAtMS)

	// Multi-shard interleaved ConfirmLeaseBatch + error propagation.
	multiConfirm, err := cc.ConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{
		Items: []stqueue.ConfirmLeaseReq{
			{ItemIDHash: claimed[1][0].ItemIDHash, LeaseToken: claimed[1][0].LeaseToken, LeaseTTLMS: 21_000, ClientID: "cc-w1"},
			{ItemIDHash: claimed[0][0].ItemIDHash, LeaseToken: claimed[0][0].LeaseToken + 1, LeaseTTLMS: 22_000, ClientID: "cc-w1"},
			{ItemIDHash: claimed[1][1].ItemIDHash, LeaseToken: claimed[1][1].LeaseToken, LeaseTTLMS: 23_000, ClientID: "cc-w1"},
		},
	})
	require.NoError(t, err)
	require.Len(t, multiConfirm.Results, 3)
	require.NoError(t, multiConfirm.Results[0].Err)
	require.ErrorIs(t, multiConfirm.Results[1].Err, stqueue.ErrInvalidLease)
	require.NoError(t, multiConfirm.Results[2].Err)
	require.Less(t, multiConfirm.Results[0].LeaseExpiresAtMS, multiConfirm.Results[2].LeaseExpiresAtMS)

	// Multi-shard AckLeaseBatch across both shards.
	multiAck, err := cc.AckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{
		Items: []stqueue.AckLeaseReq{
			{ItemIDHash: claimed[1][1].ItemIDHash, LeaseToken: claimed[1][1].LeaseToken, ClientID: "cc-w1"},
			{ItemIDHash: claimed[0][0].ItemIDHash, LeaseToken: claimed[0][0].LeaseToken, ClientID: "cc-w1"},
			{ItemIDHash: claimed[1][0].ItemIDHash, LeaseToken: claimed[1][0].LeaseToken, ClientID: "cc-w1"},
			{ItemIDHash: claimed[0][1].ItemIDHash, LeaseToken: claimed[0][1].LeaseToken, ClientID: "cc-w1"},
		},
	})
	require.NoError(t, err)
	require.Len(t, multiAck.Results, 4)
	for i, r := range multiAck.Results {
		require.NoError(t, r.Err, "multiAck[%d]", i)
	}
}
