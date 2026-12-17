package admin_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/admin"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/raftcoord"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

type testTCPNode struct {
	id        string
	addr      string
	az        string
	bootID    string
	transport *tcp.Transport
	raftTrans *raft.InmemTransport
	coord     *raftcoord.RaftCoordinator
	node      *cluster.Node
	adminSrv  *admin.Server
}

type testTCPCluster struct {
	t           *testing.T
	clk         sys.Clock
	nodes       map[string]*testTCPNode
	nodeOrder   []string
	adminClient *admin.Client
	storeClient *cluster.Client
}

func fastRaftConfig(cfg *raft.Config) {
	cfg.HeartbeatTimeout = 100 * time.Millisecond
	cfg.ElectionTimeout = 100 * time.Millisecond
	cfg.LeaderLeaseTimeout = 80 * time.Millisecond
	cfg.CommitTimeout = 20 * time.Millisecond
}

func testSmallEngineOpts() []engine.Option {
	return []engine.Option{
		engine.WithArenaBytes(8 << 20),
		engine.WithMaxOverflowBytes(16 << 20),
		engine.WithMaxRuns(512),
	}
}

func makeTenantKVKey(kind kvstore.Kind, tenant, ns, name string) kvstore.Key {
	var tb [32]byte
	copy(tb[:], tenant)
	k, err := kvstore.NewKey(tb, kind, ns, name)
	if err != nil {
		panic(err)
	}
	return k
}

func newTestTCPCluster(
	t *testing.T,
	nodeCount int,
	rf int,
	numRun, numIdem, numKV int,
	readyFns map[string]func() (bool, map[string]any),
) *testTCPCluster {
	t.Helper()
	clk := sys.NewRealClock()
	tc := &testTCPCluster{
		t:     t,
		clk:   clk,
		nodes: make(map[string]*testTCPNode, nodeCount),
	}

	var handlerMu sync.RWMutex
	handlers := make(map[string]tcp.Handler, nodeCount)

	azs := []string{"az-a", "az-b", "az-c"}
	raftTransports := make([]*raft.InmemTransport, 0, nodeCount)
	seedAddrs := make([]string, 0, nodeCount)

	for i := range nodeCount {
		id := fmt.Sprintf("n%d", i+1)
		az := azs[i%len(azs)]
		bootID := fmt.Sprintf("%s-boot-1", id)
		raddr := "raft-" + id

		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: 2,
			BulkStreamsPerNode:    2,
		})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nodeID]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, cluster.ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		require.NoError(t, err)

		_, rtr := raftcoord.NewInmemTransport(raddr)
		raftTransports = append(raftTransports, rtr)

		tc.nodes[id] = &testTCPNode{
			id:        id,
			addr:      addr,
			az:        az,
			bootID:    bootID,
			transport: tr,
			raftTrans: rtr,
		}
		tc.nodeOrder = append(tc.nodeOrder, id)
		seedAddrs = append(seedAddrs, addr)
	}
	raftcoord.ConnectInmemTransports(raftTransports...)

	for _, id := range tc.nodeOrder {
		tn := tc.nodes[id]
		coord, err := raftcoord.New(raftcoord.Config{
			ID:                tn.id,
			Addr:              tn.addr,
			RaftAddr:          "raft-" + tn.id,
			Join:              seedAddrs,
			BootstrapExpect:   nodeCount,
			DiscoveryInterval: 50 * time.Millisecond,
			DiscoveryTimeout:  2 * time.Second,
			Transport:         tn.transport,
			InMemory:          true,
			Clock:             clk,
			LeaseTTL:          4 * time.Second,
			MaxDrift:          400 * time.Millisecond,
			RaftTransport:     tn.raftTrans,
			TuneRaft:          fastRaftConfig,
		})
		require.NoError(t, err)
		tn.coord = coord

		c := coord
		handlerMu.Lock()
		handlers[id] = func(rctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if respID, respPayload, handled, err := c.HandleDiscoveryRPC(rctx, msgID, payload); handled {
				return respID, respPayload, err
			}
			return 0, nil, cluster.ErrPeerUnavailable
		}
		handlerMu.Unlock()
	}

	// Wait for Raft leader election across all nodes.
	var leader *testTCPNode
	require.Eventually(t, func() bool {
		leader = nil
		for _, id := range tc.nodeOrder {
			if tc.nodes[id].coord.IsLeader() {
				leader = tc.nodes[id]
				break
			}
		}
		if leader == nil {
			return false
		}
		for _, id := range tc.nodeOrder {
			if tc.nodes[id].coord.Leader() != leader.id {
				return false
			}
		}
		return true
	}, 10*time.Second, 20*time.Millisecond, "timed out waiting for Raft leader")

	initNodes := make([]cluster.NodeRow, 0, nodeCount)
	for _, id := range tc.nodeOrder {
		tn := tc.nodes[id]
		initNodes = append(initNodes, cluster.NodeRow{
			ID:     tn.id,
			Addr:   tn.addr,
			AZ:     tn.az,
			BootID: tn.bootID,
			Voter:  true,
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	_, err := leader.coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdInit,
		RF:            rf,
		NumRunShards:  numRun,
		NumIdemShards: numIdem,
		NumKVShards:   numKV,
		Nodes:         initNodes,
	})
	require.NoError(t, err)

	for _, id := range tc.nodeOrder {
		tn := tc.nodes[id]
		node, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:         tn.id,
			Addr:           tn.addr,
			AZ:             tn.az,
			BootID:         tn.bootID,
			Voter:          true,
			DataDir:        t.TempDir(),
			Clock:          clk,
			Coordinator:    tn.coord,
			Transport:      tn.transport,
			ReportInterval: 50 * time.Millisecond,
			KeyTTL:         time.Hour,
			ClaimTTL:       time.Minute,
			EngineOpts:     testSmallEngineOpts(),
			KVUseMemEngine: true,
			KVOverlayBytes: 16 << 20,
			TopKSampleRate: 1,
		})
		require.NoError(t, err)
		tn.node = node

		var readyFn func() (bool, map[string]any)
		if readyFns != nil {
			readyFn = readyFns[id]
		}
		tn.adminSrv = admin.NewServer(node, tn.coord, readyFn)
		tn.adminSrv.Register()

		coord := tn.coord
		handlerMu.Lock()
		handlers[id] = func(rctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if respID, respPayload, handled, err := coord.HandleDiscoveryRPC(rctx, msgID, payload); handled {
				return respID, respPayload, err
			}
			return node.HandleRPC(rctx, msgID, payload)
		}
		handlerMu.Unlock()
	}

	for _, id := range tc.nodeOrder {
		require.NoError(t, tc.nodes[id].node.Start(ctx))
	}

	// Wait until every shard has an open primary and all replicas mounted.
	require.Eventually(t, func() bool {
		tbl := leader.coord.Table()
		if tbl == nil || len(tbl.Shards) == 0 {
			return false
		}
		for _, sr := range tbl.Shards {
			pNode := tc.nodes[sr.Primary]
			if pNode == nil {
				return false
			}
			rep := pNode.node.Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
			for _, rid := range sr.Replicas {
				if tc.nodes[rid].node.Replica(sr.ShardID) == nil {
					return false
				}
			}
		}
		return true
	}, 10*time.Second, 25*time.Millisecond, "timed out waiting for shards to open")

	// Wait until the leader has received at least one heartbeat report from every node.
	require.Eventually(t, func() bool {
		rep := leader.coord.DebugReports()
		if !rep.IsLeader || len(rep.Nodes) != nodeCount {
			return false
		}
		for _, nr := range rep.Nodes {
			if !nr.Reported || !nr.Alive {
				return false
			}
		}
		return true
	}, 10*time.Second, 25*time.Millisecond, "timed out waiting for heartbeat reports")

	tc.adminClient = admin.NewTCPClient(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	}, seedAddrs...)

	storeClientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	storeClient, err := cluster.NewClient(cluster.ClientConfig{
		Transport:   storeClientTr,
		Coordinator: leader.coord,
		Clock:       clk,
	})
	require.NoError(t, err)
	tc.storeClient = storeClient

	t.Cleanup(func() {
		_ = tc.adminClient.Close()
		_ = storeClientTr.Close()
		for _, id := range tc.nodeOrder {
			tn := tc.nodes[id]
			if tn.node != nil {
				_ = tn.node.Close()
			}
			if tn.coord != nil {
				_ = tn.coord.Close()
			}
			if tn.transport != nil {
				_ = tn.transport.Close()
			}
		}
	})

	return tc
}

func (tc *testTCPCluster) raftLeaderAndFollower() (*testTCPNode, *testTCPNode) {
	var leader, follower *testTCPNode
	for _, id := range tc.nodeOrder {
		tn := tc.nodes[id]
		if tn.coord.IsLeader() {
			leader = tn
		} else if follower == nil {
			follower = tn
		}
	}
	return leader, follower
}

func TestAdminRPCsEndToEndTCP(t *testing.T) {
	customReadyFns := map[string]func() (bool, map[string]any){
		"n2": func() (bool, map[string]any) {
			return false, map[string]any{
				"reason": "maintenance drain",
				"checks": 2,
			}
		},
	}

	tc := newTestTCPCluster(t, 2, 2, 1, 1, 2, customReadyFns)
	ctx := context.Background()
	leader, follower := tc.raftLeaderAndFollower()
	require.NotNil(t, leader)
	require.NotNil(t, follower)

	// 1. Table (MsgGetTableReq)
	tbl, err := tc.adminClient.Table(ctx, follower.addr)
	require.NoError(t, err)
	require.NotNil(t, tbl)
	require.GreaterOrEqual(t, tbl.Version, uint64(1))
	require.Len(t, tbl.Nodes, 2)
	require.Len(t, tbl.Shards, 4)

	// 2. Status (MsgAdminStatus = 103)
	st, err := tc.adminClient.Status(ctx, leader.addr)
	require.NoError(t, err)
	require.Equal(t, leader.id, st.Status.NodeID)
	require.Equal(t, leader.id, st.RaftLeader)
	require.GreaterOrEqual(t, st.RaftTerm, uint64(1))
	require.Len(t, st.RaftMembers, 2)
	require.Equal(t, 4, st.Status.MountedShards)
	require.NotNil(t, st.Status.Transport)

	// 3. ClusterStatus fan-out across both nodes
	clusterSt, err := tc.adminClient.ClusterStatus(ctx, []string{follower.addr, leader.addr})
	require.NoError(t, err)
	require.Equal(t, leader.id, clusterSt.RaftLeader)
	require.GreaterOrEqual(t, clusterSt.RaftTerm, uint64(1))
	require.Len(t, clusterSt.Nodes, 2)
	require.Empty(t, clusterSt.NodeErrors)
	for _, nv := range clusterSt.Nodes {
		require.NotNil(t, nv.Status)
		require.Empty(t, nv.Error)
	}

	// 4. Raft (MsgAdminDebugRaft = 104)
	raftResp, err := tc.adminClient.Raft(ctx, leader.addr)
	require.NoError(t, err)
	require.True(t, raftResp.Configured)
	require.Equal(t, leader.id, raftResp.NodeID)
	require.Equal(t, leader.id, raftResp.Leader)
	require.Equal(t, "Leader", raftResp.RaftStats.State)
	require.Len(t, raftResp.Members, 2)

	// 5. Reports (MsgAdminDebugReports = 105) from follower automatically redirects to leader
	// and preserves discovery round results.
	reportsResp, err := tc.adminClient.Reports(ctx, follower.addr, true)
	require.NoError(t, err)
	require.True(t, reportsResp.Configured)
	require.True(t, reportsResp.Reports.IsLeader)
	require.Equal(t, leader.id, reportsResp.Reports.LeaderID)
	require.Len(t, reportsResp.Reports.Nodes, 2)
	for _, nr := range reportsResp.Reports.Nodes {
		require.True(t, nr.Reported, "node %s should be reported", nr.NodeID)
		require.True(t, nr.Alive, "node %s should be alive", nr.NodeID)
	}
	require.NotNil(t, reportsResp.Discovery)
	require.True(t, reportsResp.Discovery.Configured)
	require.NotEmpty(t, reportsResp.Discovery.Replies)

	// 6. Shard (MsgAdminDebugShard = 106)
	var kvShardID uint32
	for _, sr := range tbl.Shards {
		if sr.Kind == cluster.ShardKindKV {
			kvShardID = sr.ShardID
			break
		}
	}
	require.NotZero(t, kvShardID)

	shardResp, err := tc.adminClient.Shard(ctx, leader.addr, kvShardID)
	require.NoError(t, err)
	require.True(t, shardResp.Found)
	require.Equal(t, kvShardID, shardResp.Shard.ShardID)
	require.Equal(t, "kv", shardResp.Shard.Kind)

	// Unknown shard ID returns ErrShardNotFound.
	_, err = tc.adminClient.Shard(ctx, leader.addr, 99999)
	require.ErrorIs(t, err, cluster.ErrShardNotFound)

	// 7. Shards (MsgAdminDebugShards = 107) single-node and cluster-wide
	singleShards, err := tc.adminClient.Shards(ctx, leader.addr, false)
	require.NoError(t, err)
	require.Equal(t, 1, singleShards.Nodes)
	require.False(t, singleShards.ClusterWide)
	require.Len(t, singleShards.Shards, 4)

	clusterShards, err := tc.adminClient.Shards(ctx, follower.addr, true)
	require.NoError(t, err)
	require.Equal(t, 2, clusterShards.Nodes)
	require.True(t, clusterShards.ClusterWide)
	require.Empty(t, clusterShards.NodeErrors)
	require.Len(t, clusterShards.Shards, 8) // 4 shards * RF=2 replicas

	// 8. Ready (MsgAdminDebugReady = 108): n1 uses default readiness (ready=true),
	// n2 uses custom readyFn (ready=false with reason and details).
	readyN1, err := tc.adminClient.Ready(ctx, tc.nodes["n1"].addr)
	require.NoError(t, err)
	require.True(t, readyN1.Ready, "n1 should be ready, got reason=%q details=%v", readyN1.Reason, readyN1.Details)
	require.Equal(t, "n1", readyN1.NodeID)
	require.Equal(t, "n1", readyN1.Status.NodeID)

	readyN2, err := tc.adminClient.Ready(ctx, tc.nodes["n2"].addr)
	require.NoError(t, err)
	require.False(t, readyN2.Ready)
	require.Equal(t, "maintenance drain", readyN2.Reason)
	require.Equal(t, "maintenance drain", readyN2.Details["reason"])
}

func TestAdminCrossNodeShardLookupAndNilCoord(t *testing.T) {
	// 2-node RF=1 cluster where each node owns only a subset of shards, proving
	// Client.Shard transparently routes across nodes via the table and Server
	// works cleanly with a nil RaftCoordinator.
	clk := sys.NewRealClock()
	coord := cluster.NewMemCoordinator(clk)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var handlerMu sync.RWMutex
	handlers := map[string]tcp.Handler{}
	transports := map[string]*tcp.Transport{}
	addrs := map[string]string{}

	for _, id := range []string{"n1", "n2"} {
		tr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(rctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nodeID]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, cluster.ErrPeerUnavailable
			}
			return h(rctx, msgID, payload)
		})
		require.NoError(t, err)
		transports[id] = tr
		addrs[id] = addr
		t.Cleanup(func() { _ = tr.Close() })
	}

	_, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdInit,
		RF:            1,
		NumRunShards:  0,
		NumIdemShards: 0,
		NumKVShards:   4,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: addrs["n1"], AZ: "az-a", BootID: "n1-b1", Voter: true},
			{ID: "n2", Addr: addrs["n2"], AZ: "az-b", BootID: "n2-b1", Voter: true},
		},
	})
	require.NoError(t, err)

	nodes := map[string]*cluster.Node{}
	for _, id := range []string{"n1", "n2"} {
		n, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:         id,
			Addr:           addrs[id],
			BootID:         id + "-b1",
			Voter:          true,
			DataDir:        t.TempDir(),
			Clock:          clk,
			Coordinator:    coord,
			Transport:      transports[id],
			ReportInterval: 50 * time.Millisecond,
			KeyTTL:         time.Hour,
			ClaimTTL:       time.Minute,
			EngineOpts:     testSmallEngineOpts(),
			KVUseMemEngine: true,
			KVOverlayBytes: 8 << 20,
			TopKSampleRate: 1,
		})
		require.NoError(t, err)
		nodes[id] = n
		t.Cleanup(func() { _ = n.Close() })

		// Register Server with nil coord and nil readyFn.
		admin.NewServer(n, nil, nil).Register()
		handlerMu.Lock()
		handlers[id] = n.HandleRPC
		handlerMu.Unlock()
		require.NoError(t, n.Start(ctx))
	}

	require.Eventually(t, func() bool {
		tbl := coord.Table()
		for _, sr := range tbl.Shards {
			rep := nodes[sr.Primary].Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
		}
		return true
	}, 10*time.Second, 20*time.Millisecond)

	cli := admin.NewTCPClient(tcp.Config{ControlStreamsPerNode: 2}, addrs["n1"], addrs["n2"])
	t.Cleanup(func() { _ = cli.Close() })

	// Find a shard owned exclusively by n2 and query it via n1's address.
	var n2Shard uint32
	for _, sr := range coord.Table().Shards {
		if sr.Primary == "n2" {
			n2Shard = sr.ShardID
			break
		}
	}
	require.NotZero(t, n2Shard)

	sd, err := cli.Shard(ctx, addrs["n1"], n2Shard)
	require.NoError(t, err)
	require.True(t, sd.Found)
	require.Equal(t, "n2", sd.NodeID)
	require.Equal(t, n2Shard, sd.Shard.ShardID)

	// Nil RaftCoordinator returns a clean error on Raft and Reports.
	raftResp, err := cli.Raft(ctx, addrs["n1"])
	require.Error(t, err)
	require.False(t, raftResp.Configured)

	reportsResp, err := cli.Reports(ctx, addrs["n1"], false)
	require.Error(t, err)
	require.False(t, reportsResp.Configured)

	// Partial failure: close n2's transport and verify ClusterStatus & Shards
	// still succeed for n1 while recording n2 in NodeErrors.
	require.NoError(t, transports["n2"].Close())
	cli.SetRPCTimeout(500 * time.Millisecond)

	cs, err := cli.ClusterStatus(ctx, []string{addrs["n2"], addrs["n1"]})
	require.NoError(t, err)
	require.Equal(t, addrs["n1"], cs.Seed)
	require.Len(t, cs.Nodes, 2)
	require.Contains(t, cs.NodeErrors, "n2")
	require.NotContains(t, cs.NodeErrors, "n1")

	sh, err := cli.Shards(ctx, addrs["n1"], true)
	require.NoError(t, err)
	require.Equal(t, 1, sh.Nodes)
	require.Contains(t, sh.NodeErrors, "n2")
	require.NotEmpty(t, sh.Shards)
}

func TestAdminClientCallBulkFallbackOnFrameTooLarge(t *testing.T) {
	// the small control limit forces the debug replies to use the bulk fallback.
	const smallFrameCap = 512

	clk := sys.NewRealClock()
	coord := cluster.NewMemCoordinator(clk)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srvTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
		MaxSmallFrameBytes:    smallFrameCap,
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

	_, err = coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdInit,
		RF:            1,
		NumRunShards:  2,
		NumIdemShards: 1,
		NumKVShards:   4,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: addr, AZ: "az-a", BootID: "n1-b1", Voter: true},
		},
	})
	require.NoError(t, err)

	node, err = cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n1",
		Addr:           addr,
		AZ:             "az-a",
		BootID:         "n1-b1",
		Voter:          true,
		DataDir:        t.TempDir(),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      srvTr,
		ReportInterval: 50 * time.Millisecond,
		KeyTTL:         time.Hour,
		ClaimTTL:       time.Minute,
		EngineOpts:     testSmallEngineOpts(),
		KVUseMemEngine: true,
		KVOverlayBytes: 8 << 20,
		TopKSampleRate: 1,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })

	admin.NewServer(node, nil, nil).Register()
	require.NoError(t, node.Start(ctx))

	require.Eventually(t, func() bool {
		tbl := coord.Table()
		for _, sr := range tbl.Shards {
			rep := node.Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
		}
		return true
	}, 10*time.Second, 20*time.Millisecond)

	// Populate KV traffic across several tenants so TopK responses are well over 512 bytes.
	storeTr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
	t.Cleanup(func() { _ = storeTr.Close() })
	storeClient, err := cluster.NewClient(cluster.ClientConfig{
		Transport:   storeTr,
		Coordinator: coord,
		Clock:       clk,
	})
	require.NoError(t, err)
	for i := range 10 {
		k := makeTenantKVKey(kvstore.KindValue, fmt.Sprintf("bulk-tenant-%02d", i), "ns", fmt.Sprintf("key-%d", i))
		_, setErr := storeClient.KVSet(ctx, kvstore.SetReq{
			Key:   k,
			Value: []byte("value-payload"),
			TTL:   time.Hour,
		})
		require.NoError(t, setErr)
	}

	cliTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
		MaxSmallFrameBytes:    smallFrameCap,
	})
	t.Cleanup(func() { _ = cliTr.Close() })

	// Prove the control lane rejects the oversized responses directly with ErrFrameTooLarge.
	_, _, rawErr := cliTr.Call(ctx, addr, cluster.MsgAdminDebugShards, []byte(`{}`))
	require.ErrorIs(t, rawErr, tcp.ErrFrameTooLarge)

	_, _, rawErr = cliTr.Call(ctx, addr, cluster.MsgAdminDebugTopK, []byte(`{"top_n":10}`))
	require.ErrorIs(t, rawErr, tcp.ErrFrameTooLarge)

	_, _, rawErr = cliTr.Call(ctx, addr, cluster.MsgGetTableReq, cluster.EncodeGetTableReq(cluster.GetTableReq{}))
	require.ErrorIs(t, rawErr, tcp.ErrFrameTooLarge)

	cli := admin.NewClient(cliTr, addr)

	before := cliTr.Stats()

	tbl, err := cli.Table(ctx, addr)
	require.NoError(t, err)
	require.Len(t, tbl.Shards, 7)
	require.Equal(t, before.ControlRequests, cliTr.Stats().ControlRequests)
	require.Equal(t, before.BulkRequests+1, cliTr.Stats().BulkRequests)

	shardsRes, err := cli.Shards(ctx, addr, false)
	require.NoError(t, err)
	require.Equal(t, 1, shardsRes.Nodes)
	require.Len(t, shardsRes.Shards, 7)
	// Default Shards uses AllShardsDebugLite: keeps TotalOps while omitting heavy-hitter lists.
	sawSummaryOps := false
	for _, ns := range shardsRes.Shards {
		if ns.Shard.TopKSummary != nil {
			require.Greater(t, ns.Shard.TopKSummary.TotalOps, int64(0))
			require.Empty(t, ns.Shard.TopKSummary.TopTenantsByOps)
			require.Empty(t, ns.Shard.TopKSummary.TopHotKeys)
			sawSummaryOps = true
		}
	}
	require.True(t, sawSummaryOps, "expected at least one shard with TopKSummary.TotalOps")

	topKRes, err := cli.TopK(ctx, addr, admin.TopKRequest{TopN: 10, SingleNode: true})
	require.NoError(t, err)
	require.Equal(t, 1, topKRes.Nodes)
	require.GreaterOrEqual(t, len(topKRes.Snapshot.TopTenantsByOps), 10)

	require.GreaterOrEqual(t, cliTr.Stats().BulkRequests, before.BulkRequests+3)
}

func TestAdminClientMutatingOperations(t *testing.T) {
	ctx := context.Background()
	tc := newTestTCPCluster(t, 4, 2, 1, 1, 1, nil)

	// Identify the Raft leader and a non-leader follower. Seed a dedicated
	// admin.Client with ONLY the follower address so every mutating RPC
	// exercises automatic leader redirect over CallBulk.
	var leaderNode, followerNode *testTCPNode
	for _, id := range tc.nodeOrder {
		tn := tc.nodes[id]
		if tn.coord.IsLeader() {
			leaderNode = tn
		} else if followerNode == nil {
			followerNode = tn
		}
	}
	require.NotNil(t, leaderNode)
	require.NotNil(t, followerNode)

	cliTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	t.Cleanup(func() { _ = cliTr.Close() })
	cli := admin.NewClient(cliTr, followerNode.addr)
	cli.SetRPCTimeout(15 * time.Second)

	// Verify validateShardKind error message includes "queue".
	_, rawErrBytes, err := cliTr.Call(ctx, leaderNode.addr, cluster.MsgAdminDebugShards, []byte(`{"kind":"bogus"}`))
	require.NoError(t, err)
	require.Contains(t, string(rawErrBytes), "valid: run, idem, kv, queue")

	// 1. DrainNode(true) and DrainNode(false) via follower redirect.
	beforeBulk := cliTr.Stats().BulkRequests
	tbl, err := cli.DrainNode(ctx, followerNode.id, true)
	require.NoError(t, err)
	require.NotNil(t, tbl)
	row, ok := tbl.Node(followerNode.id)
	require.True(t, ok)
	require.True(t, row.Drain)
	require.Greater(t, cliTr.Stats().BulkRequests, beforeBulk)

	tbl, err = cli.DrainNode(ctx, followerNode.id, false)
	require.NoError(t, err)
	row, ok = tbl.Node(followerNode.id)
	require.True(t, ok)
	require.False(t, row.Drain)

	// 2. TransferPrimary on the Run shard.
	// Wait until both replicas are steady in InSync (follower mounted in
	// ModeFollower and acked >= 1 LSN on the primary's replicator) so any
	// startup shrink/re-expand cycle has settled.
	runShardID := tbl.RunShardIDs[0]
	var (
		runRow        cluster.ShardRow
		targetPrimary string
	)
	require.Eventually(t, func() bool {
		cur := leaderNode.coord.Table()
		sr, ok := cur.Shard(runShardID)
		if !ok || sr.MinCommittedTerm < sr.Term || len(sr.Replicas) != 2 || len(sr.InSync) != 2 || len(sr.Expanding) != 0 {
			return false
		}
		var cand string
		for _, id := range sr.InSync {
			if id != sr.Primary {
				cand = id
				break
			}
		}
		if cand == "" {
			return false
		}
		pRep := tc.nodes[sr.Primary].node.Replica(runShardID)
		fRep := tc.nodes[cand].node.Replica(runShardID)
		if pRep == nil || !pRep.IsOpen() || fRep == nil || fRep.Mode() != cluster.ModeFollower {
			return false
		}
		repl := pRep.Replicator()
		if repl == nil || repl.PeerAckedLSN(cand) < 1 {
			return false
		}
		runRow = sr
		targetPrimary = cand
		return true
	}, 10*time.Second, 25*time.Millisecond)
	require.NotEmpty(t, targetPrimary)

	tbl, err = cli.TransferPrimary(ctx, runShardID, targetPrimary)
	require.NoError(t, err)
	require.NotNil(t, tbl)
	runRow, ok = tbl.Shard(runShardID)
	require.True(t, ok)
	require.Equal(t, targetPrimary, runRow.Primary)

	// 3. MoveShard: move one non-primary replica of the KV shard to a node not currently hosting it.
	kvShardID := tbl.KVShardIDs[0]
	kvRow, ok := tbl.Shard(kvShardID)
	require.True(t, ok)
	var moveFrom, moveTo string
	for _, id := range kvRow.Replicas {
		if id != kvRow.Primary {
			moveFrom = id
			break
		}
	}
	for _, id := range tc.nodeOrder {
		if !slices.Contains(kvRow.Replicas, id) {
			moveTo = id
			break
		}
	}
	require.NotEmpty(t, moveFrom)
	require.NotEmpty(t, moveTo)

	tbl, err = cli.MoveShard(ctx, kvShardID, moveFrom, moveTo)
	require.NoError(t, err)
	require.NotNil(t, tbl)
	kvRow, ok = tbl.Shard(kvShardID)
	require.True(t, ok)
	require.NotContains(t, kvRow.Replicas, moveFrom)
	require.Contains(t, kvRow.Replicas, moveTo)

	// 4. AddEpoch: schedule a new future placement epoch.
	epochStartMS := tc.clk.NowMS() + cluster.MinEpochLeadMS + 30_000
	tbl, err = cli.AddEpoch(ctx, epochStartMS, []cluster.WeightedShard{
		{ShardID: runShardID, Weight: 100},
	})
	require.NoError(t, err)
	require.NotNil(t, tbl)
	require.GreaterOrEqual(t, len(tbl.Epochs), 2)
	require.Equal(t, epochStartMS, tbl.Epochs[len(tbl.Epochs)-1].StartMS)

	// 5. RemoveNode: register an empty node n5, verify removing a live node with
	// replicas fails, and removing empty n5 succeeds.
	_, err = leaderNode.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:     "n5",
			Addr:   "127.0.0.1:19995",
			AZ:     "az-a",
			BootID: "n5-boot-1",
		},
	})
	require.NoError(t, err)

	_, err = cli.RemoveNode(ctx, runRow.Primary)
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	tbl, err = cli.RemoveNode(ctx, "n5")
	require.NoError(t, err)
	require.NotNil(t, tbl)
	n5Row, ok := tbl.Node("n5")
	require.True(t, ok)
	require.True(t, n5Row.Removed)

	// 6. ForceRemoveMember and ForceElect on the Idem shard (using non-leader
	// replicas so the Raft quorum remains healthy with 3/4 voters up).
	idemShardID := tbl.IdemShardIDs[0]
	var idemRow cluster.ShardRow
	require.Eventually(t, func() bool {
		cur := leaderNode.coord.Table()
		sr, ok := cur.Shard(idemShardID)
		if !ok || len(sr.InSync) != 2 {
			return false
		}
		idemRow = sr
		return true
	}, 10*time.Second, 25*time.Millisecond)

	var idemFollower string
	for _, id := range idemRow.InSync {
		if id != idemRow.Primary {
			idemFollower = id
			break
		}
	}
	require.NotEmpty(t, idemFollower)

	// ForceRemoveMember removes the non-primary member from InSync.
	tbl, err = cli.ForceRemoveMember(ctx, idemShardID, idemFollower)
	require.NoError(t, err)
	require.NotNil(t, tbl)
	idemRow, ok = tbl.Shard(idemShardID)
	require.True(t, ok)
	require.NotContains(t, idemRow.InSync, idemFollower)

	// ForceElect re-elects the surviving InSync primary cleanly (and
	// ForceElectAllowDataLoss can elect the out-of-sync follower).
	tbl, err = cli.ForceElect(ctx, idemShardID, idemRow.Primary)
	require.NoError(t, err)
	require.NotNil(t, tbl)
	idemRow, ok = tbl.Shard(idemShardID)
	require.True(t, ok)
	require.Equal(t, []string{idemRow.Primary}, idemRow.InSync)

	tbl, err = cli.ForceElectAllowDataLoss(ctx, idemShardID, idemFollower)
	require.NoError(t, err)
	require.NotNil(t, tbl)
	idemRow, ok = tbl.Shard(idemShardID)
	require.True(t, ok)
	require.Equal(t, idemFollower, idemRow.Primary)
}
