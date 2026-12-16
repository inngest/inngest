package cluster_test

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

// TestAddEpochLargeTableExceedsSmallFrameCap verifies that
// Client.callCoordinatorAdminWithPolicy routes admin RPCs over CallBulk so
// MsgAdminAddEpoch (and other admin RPCs returning a full JSON routing Table)
// succeed even when the serialized Table exceeds the 256 KiB control-lane
// frame ceiling.
func TestAddEpochLargeTableExceedsSmallFrameCap(t *testing.T) {
	clk := sys.NewRealClock()
	coord := cluster.NewMemCoordinator(clk)
	ctx := context.Background()

	srvTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	t.Cleanup(func() { _ = srvTr.Close() })

	var node *cluster.Node
	addr, err := srvTr.Listen("127.0.0.1:0", func(rctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if node == nil {
			return 0, nil, cluster.ErrPeerUnavailable
		}
		return node.HandleRPC(rctx, msgID, payload)
	})
	require.NoError(t, err)

	// Initialize 1,200 shards with RF=3 across n1..n3 so the JSON-encoded Table
	// comfortably exceeds the 256 KiB control-lane MaxSmallFrameBytes limit.
	// The coordinator Node itself uses a separate ID ("n-coord") so NewNode does
	// not mount 1,200 storage engines during this transport-lane regression test.
	initTbl, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		RF:           3,
		NumRunShards: 1200,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "127.0.0.1:19001", AZ: "az-a", BootID: "n1-boot-1", Voter: true},
			{ID: "n2", Addr: "127.0.0.1:19002", AZ: "az-b", BootID: "n2-boot-1", Voter: true},
			{ID: "n3", Addr: "127.0.0.1:19003", AZ: "az-c", BootID: "n3-boot-1", Voter: true},
		},
	})
	require.NoError(t, err)

	encodedResp, err := cluster.EncodeProposeResp(initTbl, nil)
	require.NoError(t, err)
	require.Greater(t, len(encodedResp), cluster.MaxSmallFrameBytes,
		"test requires serialized ProposeResp(Table) > 256 KiB control-lane cap")

	node, err = cluster.NewNode(cluster.NodeConfig{
		NodeID:      "n-coord",
		Addr:        addr,
		AZ:          "az-a",
		BootID:      "n-coord-boot-1",
		Voter:       true,
		DataDir:     t.TempDir(),
		Clock:       clk,
		Coordinator: coord,
		Transport:   srvTr,
		KeyTTL:      time.Hour,
		ClaimTTL:    time.Minute,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })

	cliTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	t.Cleanup(func() { _ = cliTr.Close() })

	epochShards := []cluster.WeightedShard{
		{ShardID: initTbl.RunShardIDs[0], Weight: 100},
		{ShardID: initTbl.RunShardIDs[1], Weight: 100},
	}

	// Prove that a raw control-lane Call fails with tcp.ErrFrameTooLarge on
	// the oversized Table response (even though the proposal itself commits).
	rawPayload := cluster.EncodeAdminAddEpochReq(cluster.AdminAddEpochReq{
		StartMS: clk.NowMS() + cluster.MinEpochLeadMS + 30_000,
		Shards:  epochShards,
	})
	_, _, rawErr := cliTr.Call(ctx, addr, cluster.MsgAdminAddEpoch, rawPayload)
	require.ErrorIs(t, rawErr, tcp.ErrFrameTooLarge)

	// Now call Client.AddEpoch for the next epoch; it must route over CallBulk
	// and succeed cleanly with the full >256 KiB Table response.
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport: cliTr,
		Seeds:     []string{addr},
		Clock:     clk,
	})
	require.NoError(t, err)

	beforeBulk := cliTr.Stats().BulkRequests
	startMS := clk.NowMS() + cluster.MinEpochLeadMS + 60_000
	updatedTbl, err := client.AddEpoch(ctx, startMS, epochShards)
	require.NoError(t, err)
	require.NotNil(t, updatedTbl)
	require.GreaterOrEqual(t, len(updatedTbl.Epochs), 2)
	require.Equal(t, startMS, updatedTbl.Epochs[len(updatedTbl.Epochs)-1].StartMS)
	require.Equal(t, updatedTbl.Version, client.Table().Version)
	require.Greater(t, cliTr.Stats().BulkRequests, beforeBulk, "Client.AddEpoch must use CallBulk")
}

// TestRemoveNodeEndToEnd verifies MsgAdminRemoveNode / Client.RemoveNode:
// rejecting removal of nodes still hosting replicas, rejecting unknown nodes,
// and marking an empty/dead node as Removed=true in the routing table.
func TestRemoveNodeEndToEnd(t *testing.T) {
	clk := sys.NewRealClock()
	coord := cluster.NewMemCoordinator(clk)
	mt := cluster.NewMemTransport(clk)
	ctx := context.Background()

	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		RF:           2,
		NumRunShards: 2,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "addr-n1", AZ: "az-a", BootID: "n1-boot-1", Voter: true},
			{ID: "n2", Addr: "addr-n2", AZ: "az-b", BootID: "n2-boot-1", Voter: true},
		},
	})
	require.NoError(t, err)

	// Register an extra empty node n3 that owns zero shard replicas.
	_, err = coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:     "n3",
			Addr:   "addr-n3",
			AZ:     "az-c",
			BootID: "n3-boot-1",
		},
	})
	require.NoError(t, err)

	node, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:      "n1",
		Addr:        "addr-n1",
		AZ:          "az-a",
		BootID:      "n1-boot-1",
		Voter:       true,
		DataDir:     t.TempDir(),
		Clock:       clk,
		Coordinator: coord,
		Transport:   mt.Client("addr-n1"),
		KeyTTL:      time.Hour,
		ClaimTTL:    time.Minute,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })
	mt.Register("addr-n1", node.HandleRPC)

	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    mt.Client("admin-client"),
		Seeds:        []string{"addr-n1"},
		Clock:        clk,
		RetryBackoff: time.Millisecond,
	})
	require.NoError(t, err)

	// 1. Removing a node that still hosts shard replicas must fail with ErrInvalidCommand.
	_, err = client.RemoveNode(ctx, "n1")
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	// 2. Removing an unknown node must fail with ErrNodeNotFound.
	_, err = client.RemoveNode(ctx, "does-not-exist")
	require.ErrorIs(t, err, cluster.ErrNodeNotFound)

	// 3. Removing an empty/dead node with zero replicas succeeds and marks Removed=true.
	updatedTbl, err := client.RemoveNode(ctx, "n3")
	require.NoError(t, err)
	require.NotNil(t, updatedTbl)
	n3Row, ok := updatedTbl.Node("n3")
	require.True(t, ok)
	require.True(t, n3Row.Removed)
	require.Equal(t, updatedTbl.Version, client.Table().Version)

	coordRow, ok := coord.Table().Node("n3")
	require.True(t, ok)
	require.True(t, coordRow.Removed)
}
