package statestore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/cluster/admin"
	"github.com/inngest/inngest/pkg/statestore/cluster/clusterfx"
	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/topk"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

func reserveLocalTCPAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func fastRaftForCLI(cfg *raft.Config) {
	cfg.HeartbeatTimeout = 100 * time.Millisecond
	cfg.ElectionTimeout = 100 * time.Millisecond
	cfg.LeaderLeaseTimeout = 80 * time.Millisecond
	cfg.CommitTimeout = 20 * time.Millisecond
}

func smallEngineOptsForCLI() []engine.Option {
	return []engine.Option{
		engine.WithArenaBytes(8 << 20),
		engine.WithMaxOverflowBytes(16 << 20),
		engine.WithMaxRuns(512),
		engine.WithAuxMaxEntries(1024),
	}
}

func startTestStoreForCLI(t *testing.T, authToken string) (*clusterfx.Store, string, uint32) {
	t.Helper()
	cfg := clusterfx.Config{
		NodeID:            "cli-debug-node-1",
		AZ:                "az-a",
		BindAddr:          "127.0.0.1:0",
		RaftAddr:          reserveLocalTCPAddr(t),
		HTTPAddr:          "",
		DataDir:           t.TempDir(),
		ShardCount:        1,
		IdemShardCount:    1,
		KVShardCount:      1,
		KVUseMemEngine:    true,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		ClaimTTL:          24 * time.Hour,
		ReportInterval:    50 * time.Millisecond,
		StepInterval:      100 * time.Millisecond,
		Metrics:           clusterfx.MetricsNone,
		AuthToken:         authToken,
		TopKSampleRate:    1,
		EngineOpts:        smallEngineOptsForCLI(),
		TuneRaft:          fastRaftForCLI,
		Logger:            logger.VoidLogger(),
	}

	s, err := clusterfx.New(cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, s.Start(ctx))
	t.Cleanup(func() {
		s.CutDrain()
		_ = s.Stop(context.Background())
	})
	require.NoError(t, s.WaitReady(ctx))

	// Write KV traffic so TopK and tenant inspection return live counts.
	clTr := s.ClientTransport()
	defer func() { _ = clTr.Close() }()
	storeClient, err := cluster.NewClient(cluster.ClientConfig{
		Transport: clTr,
		Seeds:     []string{s.AdvertiseAddr()},
	})
	require.NoError(t, err)
	tbl, err := storeClient.RefreshTable(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, tbl.KVShardIDs)
	kvShardID := tbl.KVShardIDs[0]

	var tb [32]byte
	copy(tb[:], "cli-tenant-alpha")
	key, err := kvstore.NewKey(tb, kvstore.KindValue, "ns-cli", "hot-key")
	require.NoError(t, err)
	tenantID := topk.FormatTenantBytes(tb)

	for i := range 5 {
		_, err = storeClient.KVSet(ctx, kvstore.SetReq{
			Key:   key,
			Value: []byte(fmt.Sprintf("payload-%d", i)),
			TTL:   time.Hour,
		})
		require.NoError(t, err)
	}
	_, _, err = storeClient.KVGet(ctx, key)
	require.NoError(t, err)

	return s, tenantID, kvShardID
}

func runStatestoreCLI(t *testing.T, args ...string) (string, int, error) {
	t.Helper()
	var buf bytes.Buffer
	root := Command()
	root.Writer = &buf
	root.ErrWriter = &buf
	root.ExitErrHandler = func(context.Context, *cli.Command, error) {}

	err := root.Run(context.Background(), append([]string{"statestore"}, args...))
	code := 0
	if exit, ok := err.(cli.ExitCoder); ok {
		code = exit.ExitCode()
	} else if err != nil {
		code = -1
	}
	return buf.String(), code, err
}

func TestStatusAndDebugCLICommands(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	s, tenantID, kvShardID := startTestStoreForCLI(t, "")
	addr := s.AdvertiseAddr()

	// Missing --node-addr / --seeds exits with code 2.
	_, code, err := runStatestoreCLI(t, "status")
	require.Error(t, err)
	require.Equal(t, 2, code)

	// 1. status (single-node human & JSON)
	out, code, err := runStatestoreCLI(t, "--node-addr", addr, "status")
	require.NoError(t, err)
	require.Zero(t, code)
	require.Contains(t, out, "cli-debug-node-1")
	require.Contains(t, out, "3 mounted / 3 total")

	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "status", "--json")
	require.NoError(t, err)
	require.Zero(t, code)
	var statusResp admin.StatusResponse
	require.NoError(t, json.Unmarshal([]byte(out), &statusResp))
	require.Equal(t, "cli-debug-node-1", statusResp.Status.NodeID)
	require.Equal(t, 3, statusResp.Status.MountedShards)

	// 1b. status (cluster-wide via --cluster and via --seeds)
	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "status", "--cluster", "--json")
	require.NoError(t, err)
	require.Zero(t, code)
	var clusterStatus admin.ClusterStatusResult
	require.NoError(t, json.Unmarshal([]byte(out), &clusterStatus))
	require.Len(t, clusterStatus.Nodes, 1)
	require.Equal(t, "cli-debug-node-1", clusterStatus.RaftLeader)

	out, code, err = runStatestoreCLI(t, "--seeds", addr, "status")
	require.NoError(t, err)
	require.Zero(t, code)
	require.Contains(t, out, "raft leader:")
	require.Contains(t, out, "cli-debug-node-1")

	// 2. debug raft (human & JSON)
	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "raft")
	require.NoError(t, err)
	require.Zero(t, code)
	require.Contains(t, out, "cli-debug-node-1")
	require.Contains(t, out, "Leader")

	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "raft", "--json")
	require.NoError(t, err)
	require.Zero(t, code)
	var raftResp admin.RaftDebugResponse
	require.NoError(t, json.Unmarshal([]byte(out), &raftResp))
	require.True(t, raftResp.Configured)
	require.Equal(t, "cli-debug-node-1", raftResp.Leader)

	// 3. debug reports (default & --discover)
	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "reports", "--discover", "--json")
	require.NoError(t, err)
	require.Zero(t, code)
	var reportsResp admin.ReportsDebugResponse
	require.NoError(t, json.Unmarshal([]byte(out), &reportsResp))
	require.True(t, reportsResp.Configured)
	require.NotNil(t, reportsResp.Discovery)

	// 4. debug shards (single-node & --cluster, human & JSON)
	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "shards")
	require.NoError(t, err)
	require.Zero(t, code)
	require.Contains(t, out, "replicas:       3")
	require.Contains(t, out, "cli-debug-node-1")

	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "shards", "--cluster", "--json")
	require.NoError(t, err)
	require.Zero(t, code)
	var shardsRes admin.ClusterShardsResult
	require.NoError(t, json.Unmarshal([]byte(out), &shardsRes))
	require.True(t, shardsRes.ClusterWide)
	require.Equal(t, 1, shardsRes.Nodes)
	require.Len(t, shardsRes.Shards, 3)

	// 5. debug shard <id>
	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "shard", fmt.Sprintf("%d", kvShardID), "--json")
	require.NoError(t, err)
	require.Zero(t, code)
	var shardResp admin.ShardDebugResponse
	require.NoError(t, json.Unmarshal([]byte(out), &shardResp))
	require.True(t, shardResp.Found)
	require.Equal(t, kvShardID, shardResp.Shard.ShardID)
	require.Equal(t, "kv", shardResp.Shard.Kind)

	_, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "shard", "not-a-number")
	require.Error(t, err)
	require.Equal(t, 2, code)

	// 6. debug table (human & JSON)
	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "table")
	require.NoError(t, err)
	require.Zero(t, code)
	require.Contains(t, out, "run=1, idem=1, kv=1")

	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "table", "--json")
	require.NoError(t, err)
	require.Zero(t, code)
	var tbl cluster.Table
	require.NoError(t, json.Unmarshal([]byte(out), &tbl))
	require.Len(t, tbl.Shards, 3)

	// 7. debug ready (human & JSON)
	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "ready")
	require.NoError(t, err)
	require.Zero(t, code)
	require.Contains(t, out, "cli-debug-node-1 is ready")

	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "ready", "--json")
	require.NoError(t, err)
	require.Zero(t, code)
	var readyResp admin.ReadyResponse
	require.NoError(t, json.Unmarshal([]byte(out), &readyResp))
	require.True(t, readyResp.Ready)
	require.Equal(t, "cli-debug-node-1", readyResp.NodeID)

	// 8. debug topk (human & JSON, with filters and --single-node)
	out, code, err = runStatestoreCLI(t,
		"--node-addr", addr,
		"debug", "topk",
		"--top", "10",
		"--kind", "kv",
		"--single-node",
	)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Contains(t, out, tenantID)

	out, code, err = runStatestoreCLI(t,
		"--node-addr", addr,
		"debug", "topk",
		"--top", "10",
		"--shard", fmt.Sprintf("%d", kvShardID),
		"--tenant", tenantID,
		"--kind", "kv",
		"--json",
	)
	require.NoError(t, err)
	require.Zero(t, code)
	var topkRes admin.ClusterTopKResult
	require.NoError(t, json.Unmarshal([]byte(out), &topkRes))
	require.Equal(t, 1, topkRes.Nodes)
	require.Equal(t, 1, topkRes.ShardsIncluded)
	require.GreaterOrEqual(t, topkRes.Snapshot.TotalOps, int64(6))

	_, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "topk", "--kind", "bogus")
	require.Error(t, err)
	require.Equal(t, 2, code)

	_, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "topk", "--shard", "0")
	require.Error(t, err)
	require.Equal(t, 2, code)

	_, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "tenant", tenantID, "--shard", "0")
	require.Error(t, err)
	require.Equal(t, 2, code)

	// 9. debug tenant (positional & --tenant flag, human & JSON)
	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "tenant", tenantID)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Contains(t, out, "tenant:            "+tenantID)
	require.Contains(t, out, "hot-key")

	out, code, err = runStatestoreCLI(t,
		"--node-addr", addr,
		"debug", "tenant",
		"--tenant", tenantID,
		"--top", "5",
		"--kind", "kv",
		"--single-node",
		"--json",
	)
	require.NoError(t, err)
	require.Zero(t, code)
	var tenantRes admin.ClusterTenantResult
	require.NoError(t, json.Unmarshal([]byte(out), &tenantRes))
	require.Equal(t, tenantID, tenantRes.Tenant)
	require.GreaterOrEqual(t, tenantRes.Summary.TotalOps, int64(6))

	// Missing or conflicting tenant returns exit code 2.
	_, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "tenant")
	require.Error(t, err)
	require.Equal(t, 2, code)

	_, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "tenant", "--tenant", "t1", "t2")
	require.Error(t, err)
	require.Equal(t, 2, code)

	// 10. Parent root command with global --json flag works seamlessly.
	var parentBuf bytes.Buffer
	parent := &cli.Command{
		Name:   "inngest",
		Writer: &parentBuf,
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "json"},
		},
		Commands: []*cli.Command{
			Command(),
		},
	}
	err = parent.Run(context.Background(), []string{"inngest", "--json", "statestore", "--node-addr", addr, "debug", "ready"})
	require.NoError(t, err)
	var parentReady admin.ReadyResponse
	require.NoError(t, json.Unmarshal(parentBuf.Bytes(), &parentReady))
	require.True(t, parentReady.Ready)
}

func TestDebugCLIAuthTokenFlag(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	const token = "super-secret-admin-token"
	s, _, _ := startTestStoreForCLI(t, token)
	addr := s.AdvertiseAddr()

	// Without token, RPC fails authentication.
	_, code, err := runStatestoreCLI(t, "--node-addr", addr, "status", "--timeout", "2s")
	require.Error(t, err)
	require.Equal(t, -1, code)

	// With --auth-token, status succeeds.
	out, code, err := runStatestoreCLI(t, "--node-addr", addr, "--auth-token", token, "status", "--json")
	require.NoError(t, err)
	require.Zero(t, code)
	var resp admin.StatusResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.Equal(t, "cli-debug-node-1", resp.Status.NodeID)
}

func TestDebugCLIReadyNotReadyReturnsExitCode1(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	clk := sys.NewRealClock()
	coord := cluster.NewMemCoordinator(clk)

	tr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
	t.Cleanup(func() { _ = tr.Close() })

	var node *cluster.Node
	addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if node == nil {
			return 0, nil, cluster.ErrPeerUnavailable
		}
		return node.HandleRPC(ctx, msgID, payload)
	})
	require.NoError(t, err)

	node, err = cluster.NewNode(cluster.NodeConfig{
		NodeID:         "draining-node-1",
		Addr:           addr,
		BootID:         "boot-1",
		DataDir:        t.TempDir(),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      tr,
		KeyTTL:         time.Hour,
		ClaimTTL:       time.Minute,
		EngineOpts:     smallEngineOptsForCLI(),
		KVUseMemEngine: true,
		TopKSampleRate: 1,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })

	admin.NewServer(node, nil, func() (bool, map[string]any) {
		return false, map[string]any{
			"status":   "not_ready",
			"draining": true,
			"reason":   "node is draining",
		}
	}).Register()

	// Text mode renders the not-ready diagnostic and exits with code 1.
	out, code, err := runStatestoreCLI(t, "--node-addr", addr, "debug", "ready")
	require.Error(t, err)
	require.Equal(t, 1, code)
	require.Contains(t, out, "draining-node-1 is not ready: node is draining")

	// JSON mode still outputs valid JSON with ready=false and exits with code 1.
	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "ready", "--json")
	require.Error(t, err)
	require.Equal(t, 1, code)
	var readyResp admin.ReadyResponse
	require.NoError(t, json.Unmarshal([]byte(out), &readyResp), "output must remain valid JSON:\n%s", out)
	require.False(t, readyResp.Ready)
	require.Equal(t, "draining-node-1", readyResp.NodeID)
	require.Equal(t, "node is draining", readyResp.Reason)
}
