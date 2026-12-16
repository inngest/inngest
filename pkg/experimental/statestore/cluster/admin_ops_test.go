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

// TestClearNodeDegradedEndToEnd verifies MsgAdminClearNodeDegraded / Client.ClearNodeDegraded:
//   - follows coordinator leader redirects when sent to a follower,
//   - clears Degraded while preserving an independent Drain and DrainBootID,
//   - resets the leader controller's shrinkHistory while preserving per-shard lastShrinkAt cooldown,
//   - is idempotent when called again on a non-degraded node and rejects unknown nodes,
//   - allows an already-degraded 3-node RF=3 cluster to recover back to full 3/3 InSync.
func TestClearNodeDegradedEndToEnd(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	mt := cluster.NewMemTransport(clk)
	leaderCoord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "addr-n1",
	})
	defer func() { _ = leaderCoord.Close() }()

	_, err := leaderCoord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		RF:           3,
		NumRunShards: 1,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "addr-n1", AZ: "az-a", BootID: "boot-1", Voter: true},
			{ID: "n2", Addr: "addr-n2", AZ: "az-b", BootID: "boot-2", Voter: true},
			{ID: "n3", Addr: "addr-n3", AZ: "az-c", BootID: "boot-3", Voter: true},
		},
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(leaderCoord, cluster.ControllerConfig{
		Clock:                  clk,
		AntiFlapCooldown:       80 * time.Millisecond,
		AntiFlapCoalesceWindow: 20 * time.Millisecond,
		AntiFlapMaxShrinks:     3,
	})

	leaderNode, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:      "n1",
		Addr:        "addr-n1",
		AZ:          "az-a",
		BootID:      "boot-1",
		Voter:       true,
		DataDir:     t.TempDir(),
		Clock:       clk,
		Coordinator: leaderCoord,
		Controller:  ctrl,
		Transport:   mt.Client("addr-n1"),
		KeyTTL:      time.Hour,
		ClaimTTL:    time.Minute,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = leaderNode.Close() })
	mt.Register("addr-n1", leaderNode.HandleRPC)

	followerCoord, err := cluster.NewRemoteCoordinator(cluster.RemoteCoordinatorConfig{
		Transport: mt.Client("addr-n2"),
		Seeds:     []string{"addr-n1"},
		Clock:     clk,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = followerCoord.Close() })
	_, err = followerCoord.RefreshTable(ctx)
	require.NoError(t, err)
	followerNode, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:      "n2",
		Addr:        "addr-n2",
		AZ:          "az-b",
		BootID:      "boot-2",
		Voter:       true,
		DataDir:     t.TempDir(),
		Clock:       clk,
		Coordinator: followerCoord,
		Transport:   mt.Client("addr-n2"),
		KeyTTL:      time.Hour,
		ClaimTTL:    time.Minute,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = followerNode.Close() })
	mt.Register("addr-n2", followerNode.HandleRPC)

	// Mark n3 Degraded and independently Drain=true with DrainBootID="boot-3"
	// (simulating a cluster already stuck in quarantine with an active drain).
	_, err = leaderCoord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdSetNodeDegraded,
		NodeID:      "n3",
		Degraded:    new(true),
		Drain:       new(true),
		DrainBootID: "boot-3",
	})
	require.NoError(t, err)

	// Seed 2 slow-shrink episodes on n3 so one more episode would hit
	// AntiFlapMaxShrinks=3 unless ClearNodeDegraded resets shrinkHistory.
	shardID := leaderCoord.Table().RunShardIDs[0]
	now := clk.MonoNow()
	require.False(t, ctrl.RecordSlowShrink("n3", shardID, now-40*time.Millisecond))
	require.False(t, ctrl.RecordSlowShrink("n3", shardID, now))

	// Publish live healthy reports for all 3 nodes.
	for _, n := range leaderCoord.Table().Nodes {
		_, rErr := leaderCoord.Report(ctx, cluster.NodeReport{
			NodeID: n.ID,
			BootID: n.BootID,
			Shards: map[uint32]cluster.ShardReport{
				shardID: {ShardID: shardID, LocalApplyP99US: 1_000},
			},
		})
		require.NoError(t, rErr)
	}

	// Target the non-leader follower seed to verify leader redirect.
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    mt.Client("admin-client"),
		Seeds:        []string{"addr-n2"},
		Clock:        clk,
		RetryBackoff: time.Millisecond,
	})
	require.NoError(t, err)

	// Unknown node returns ErrNodeNotFound.
	_, err = client.ClearNodeDegraded(ctx, "does-not-exist")
	require.ErrorIs(t, err, cluster.ErrNodeNotFound)

	// Permanently removed node returns ErrInvalidCommand.
	_, err = leaderCoord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "n-removed", Addr: "addr-n-removed", AZ: "az-a", BootID: "boot-rem"},
	})
	require.NoError(t, err)
	_, err = leaderCoord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdRemoveNode,
		NodeID: "n-removed",
	})
	require.NoError(t, err)
	_, err = client.ClearNodeDegraded(ctx, "n-removed")
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	// Clear Degraded on n3 via follower redirect.
	updatedTbl, err := client.ClearNodeDegraded(ctx, "n3")
	require.NoError(t, err)
	require.NotNil(t, updatedTbl)
	n3Row, ok := updatedTbl.Node("n3")
	require.True(t, ok)
	require.False(t, n3Row.Degraded, "Degraded must be cleared")
	require.True(t, n3Row.Drain, "independent Drain must be preserved")
	require.Equal(t, "boot-3", n3Row.DrainBootID, "DrainBootID must be preserved")
	require.Equal(t, updatedTbl.Version, client.Table().Version)

	// Calling ClearNodeDegraded again on a non-degraded node is idempotent.
	idempotentTbl, err := client.ClearNodeDegraded(ctx, "n3")
	require.NoError(t, err)
	require.NotNil(t, idempotentTbl)
	n3Row, _ = idempotentTbl.Node("n3")
	require.False(t, n3Row.Degraded)
	require.True(t, n3Row.Drain)
	require.Equal(t, "boot-3", n3Row.DrainBootID)

	// Per-shard lastShrinkAt cooldown was preserved even if Drain is also cleared.
	require.NoError(t, client.DrainNode(ctx, "n3", false))
	// Refresh report so n3 is live, then verify cooldown blocks expansion immediately.
	_, err = leaderCoord.Report(ctx, cluster.NodeReport{
		NodeID: "n3",
		BootID: "boot-3",
		Shards: map[uint32]cluster.ShardReport{
			shardID: {ShardID: shardID, LocalApplyP99US: 1_000},
		},
	})
	require.NoError(t, err)
	require.False(t, ctrl.CanExpandInSync("n3", shardID, now+10*time.Millisecond),
		"per-shard lastShrinkAt cooldown must still block expansion before AntiFlapCooldown elapses")
	// Once cooldown elapses, n3 is eligible to rejoin InSync on the 3-node RF=3 cluster!
	time.Sleep(90 * time.Millisecond)
	_, err = leaderCoord.Report(ctx, cluster.NodeReport{
		NodeID: "n3",
		BootID: "boot-3",
		Shards: map[uint32]cluster.ShardReport{
			shardID: {ShardID: shardID, LocalApplyP99US: 1_000},
		},
	})
	require.NoError(t, err)
	require.True(t, ctrl.CanExpandInSync("n3", shardID, clk.MonoNow()),
		"recovered 3-node RF=3 peer must be eligible for InSync expansion once cooldown clears")

	// shrinkHistory was reset by ClearNodeDegraded, so one new episode does NOT reach AntiFlapMaxShrinks=3.
	require.False(t, ctrl.RecordSlowShrink("n3", shardID, clk.MonoNow()+50*time.Millisecond),
		"shrinkHistory must have been reset by ClearNodeDegraded")
}
