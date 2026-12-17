package statestore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/admin"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/clusterfx"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/oklog/ulid/v2"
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

// fastRaftForCLI keeps bootstrap elections quick while giving on-disk BoltDB
// fsyncs enough headroom under parallel test load that the Raft leader does not
// spuriously step down mid-RPC.
func fastRaftForCLI(cfg *raft.Config) {
	cfg.HeartbeatTimeout = 500 * time.Millisecond
	cfg.ElectionTimeout = 500 * time.Millisecond
	cfg.LeaderLeaseTimeout = 300 * time.Millisecond
	cfg.CommitTimeout = 20 * time.Millisecond
}

func smallEngineOptsForCLI() []engine.Option {
	return []engine.Option{
		engine.WithArenaBytes(8 << 20),
		engine.WithMaxOverflowBytes(16 << 20),
		engine.WithMaxRuns(512),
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
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		Security: clusterfx.SecurityConfig{
			AuthToken: authToken,
		},
		Observability: clusterfx.ObservabilityConfig{
			Metrics:        clusterfx.MetricsNone,
			TopKSampleRate: 1,
		},
		Admission: clusterfx.AdmissionConfig{
			DisableDiskAdmission: true,
		},
		Tuning: clusterfx.TuningConfig{
			KVUseMemEngine: true,
			ReportInterval: 50 * time.Millisecond,
			StepInterval:   100 * time.Millisecond,
			EngineOpts:     smallEngineOptsForCLI(),
			TuneRaft:       fastRaftForCLI,
		},
		Logger: logger.VoidLogger(),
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

	client, err := cluster.NewClient(cluster.ClientConfig{Transport: s.ClientTransport(), Seeds: []string{addr}})
	require.NoError(t, err)
	defer client.Close()
	ids := cluster.Attribution{AccountID: uuid.New(), FunctionID: uuid.New(), AppID: uuid.New()}
	_, err = client.RecordExists(cluster.WithAttribution(t.Context(), ids), ulid.Make())
	require.NoError(t, err)
	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "topk", "--kind", "run",
		"--function-id", ids.FunctionID.String(), "--app-id", uuid.NewString())
	require.NoError(t, err)
	require.Zero(t, code)
	require.Contains(t, out, ids.FunctionID.String())
	require.NotContains(t, out, ids.AppID.String())
	out, code, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "tenant", ids.AccountID.String(),
		"--function-id", uuid.NewString(), "--app-id", ids.AppID.String())
	require.NoError(t, err)
	require.Zero(t, code)
	require.Contains(t, out, ids.AppID.String())
	require.NotContains(t, out, ids.FunctionID.String())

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

func TestCLIExitCodeMatrix(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	const token = "cli-exit-matrix-token"

	s, tenantID, kvShardID := startTestStoreForCLI(t, token)
	healthyAddr := s.AdvertiseAddr()
	unreachableAddr := reserveLocalTCPAddr(t)

	// Stand up a minimal not-ready node for verifying debug ready exit code 1.
	clk := sys.NewRealClock()
	coord := cluster.NewMemCoordinator(clk)
	nrTr := tcp.New(tcp.Config{ControlStreamsPerNode: 1, BulkStreamsPerNode: 1})
	t.Cleanup(func() { _ = nrTr.Close() })

	var nrNode *cluster.Node
	notReadyAddr, err := nrTr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if nrNode == nil {
			return 0, nil, cluster.ErrPeerUnavailable
		}
		return nrNode.HandleRPC(ctx, msgID, payload)
	})
	require.NoError(t, err)

	nrNode, err = cluster.NewNode(cluster.NodeConfig{
		NodeID:         "matrix-not-ready",
		Addr:           notReadyAddr,
		BootID:         "boot-nr",
		DataDir:        t.TempDir(),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      nrTr,
		KeyTTL:         time.Hour,
		ClaimTTL:       time.Minute,
		EngineOpts:     smallEngineOptsForCLI(),
		KVUseMemEngine: true,
		TopKSampleRate: 1,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = nrNode.Close() })

	admin.NewServer(nrNode, nil, func() (bool, map[string]any) {
		return false, map[string]any{
			"status": "not_ready",
			"reason": "shards warming",
		}
	}).Register()

	shardArg := fmt.Sprintf("%d", kvShardID)

	type subcmdSpec struct {
		name           string
		healthyArgs    []string
		badArgCases    [][]string
		unreachableCmd []string
	}

	subcommands := []subcmdSpec{
		{
			name:        "status",
			healthyArgs: []string{"status"},
			badArgCases: [][]string{
				{"status"}, // missing --node-addr / --seeds
			},
			unreachableCmd: []string{"status", "--timeout", "400ms"},
		},
		{
			name:        "debug_ready",
			healthyArgs: []string{"debug", "ready"},
			badArgCases: [][]string{
				{"debug", "ready"}, // missing --node-addr / --seeds
			},
			unreachableCmd: []string{"debug", "--timeout", "400ms", "ready"},
		},
		{
			name:        "debug_raft",
			healthyArgs: []string{"debug", "raft"},
			badArgCases: [][]string{
				{"debug", "raft"}, // missing --node-addr / --seeds
			},
			unreachableCmd: []string{"debug", "--timeout", "400ms", "raft"},
		},
		{
			name:        "debug_shards",
			healthyArgs: []string{"debug", "shards"},
			badArgCases: [][]string{
				{"debug", "shards"}, // missing --node-addr / --seeds
			},
			unreachableCmd: []string{"debug", "--timeout", "400ms", "shards"},
		},
		{
			name:        "debug_shard",
			healthyArgs: []string{"debug", "shard", shardArg},
			badArgCases: [][]string{
				{"--node-addr", healthyAddr, "--auth-token", token, "debug", "shard"},
				{"--node-addr", healthyAddr, "--auth-token", token, "debug", "shard", "bad-id"},
				{"debug", "shard", shardArg}, // missing target
			},
			unreachableCmd: []string{"debug", "--timeout", "400ms", "shard", shardArg},
		},
		{
			name:        "debug_table",
			healthyArgs: []string{"debug", "table"},
			badArgCases: [][]string{
				{"debug", "table"}, // missing --node-addr / --seeds
			},
			unreachableCmd: []string{"debug", "--timeout", "400ms", "table"},
		},
		{
			name:        "debug_topk",
			healthyArgs: []string{"debug", "topk", "--single-node"},
			badArgCases: [][]string{
				{"--node-addr", healthyAddr, "--auth-token", token, "debug", "topk", "--shard", "0"},
				{"--node-addr", healthyAddr, "--auth-token", token, "debug", "topk", "--top", "0"},
				{"--node-addr", healthyAddr, "--auth-token", token, "debug", "topk", "--kind", "invalid"},
				{"debug", "topk"}, // missing target
			},
			unreachableCmd: []string{"debug", "--timeout", "400ms", "topk", "--single-node"},
		},
		{
			name:        "debug_tenant",
			healthyArgs: []string{"debug", "tenant", tenantID, "--single-node"},
			badArgCases: [][]string{
				{"--node-addr", healthyAddr, "--auth-token", token, "debug", "tenant"},
				{"--node-addr", healthyAddr, "--auth-token", token, "debug", "tenant", tenantID, "--shard", "0"},
				{"--node-addr", healthyAddr, "--auth-token", token, "debug", "tenant", "--tenant", "a", "b"},
				{"debug", "tenant", tenantID}, // missing target
			},
			unreachableCmd: []string{"debug", "--timeout", "400ms", "tenant", tenantID, "--single-node"},
		},
		{
			name:        "debug_reports",
			healthyArgs: []string{"debug", "reports"},
			badArgCases: [][]string{
				{"debug", "reports"}, // missing --node-addr / --seeds
			},
			unreachableCmd: []string{"debug", "--timeout", "400ms", "reports"},
		},
	}

	for _, sc := range subcommands {
		t.Run(sc.name, func(t *testing.T) {
			// Healthy node: text mode -> exit 0.
			textArgs := append([]string{"--node-addr", healthyAddr, "--auth-token", token}, sc.healthyArgs...)
			out, code, err := runStatestoreCLI(t, textArgs...)
			require.NoError(t, err, "healthy text args=%v out=%s", textArgs, out)
			require.Equal(t, 0, code)
			require.NotEmpty(t, out)

			// Healthy node: JSON mode -> exit 0 and valid JSON.
			jsonArgs := append([]string{"--node-addr", healthyAddr, "--auth-token", token, "--json"}, sc.healthyArgs...)
			out, code, err = runStatestoreCLI(t, jsonArgs...)
			require.NoError(t, err, "healthy json args=%v out=%s", jsonArgs, out)
			require.Equal(t, 0, code)
			require.True(t, json.Valid([]byte(out)), "expected valid JSON for %v, got:\n%s", jsonArgs, out)

			// Bad arguments -> exit 2.
			for _, badArgs := range sc.badArgCases {
				_, code, err = runStatestoreCLI(t, badArgs...)
				require.Error(t, err, "bad args=%v should fail", badArgs)
				require.Equal(t, 2, code, "bad args=%v exit code", badArgs)
			}

			// Unreachable node -> non-zero exit.
			unreachArgs := append([]string{"--node-addr", unreachableAddr}, sc.unreachableCmd...)
			_, code, err = runStatestoreCLI(t, unreachArgs...)
			require.Error(t, err, "unreachable args=%v should fail", unreachArgs)
			require.NotEqual(t, 0, code, "unreachable args=%v must return non-zero exit", unreachArgs)

			// Auth failure (missing token against auth-enabled store) -> non-zero exit.
			unauthArgs := append([]string{"--node-addr", healthyAddr}, sc.unreachableCmd...)
			_, code, err = runStatestoreCLI(t, unauthArgs...)
			require.Error(t, err, "unauthenticated args=%v should fail", unauthArgs)
			require.NotEqual(t, 0, code, "unauthenticated args=%v must return non-zero exit", unauthArgs)
		})
	}

	// Not-ready node: debug ready exits with code 1 in both text and JSON modes.
	t.Run("debug_ready_not_ready", func(t *testing.T) {
		out, code, err := runStatestoreCLI(t, "--node-addr", notReadyAddr, "debug", "ready")
		require.Error(t, err)
		require.Equal(t, 1, code)
		require.Contains(t, out, "matrix-not-ready is not ready")

		out, code, err = runStatestoreCLI(t, "--node-addr", notReadyAddr, "--json", "debug", "ready")
		require.Error(t, err)
		require.Equal(t, 1, code)
		require.True(t, json.Valid([]byte(out)), "not-ready JSON output must be valid JSON:\n%s", out)
		var resp admin.ReadyResponse
		require.NoError(t, json.Unmarshal([]byte(out), &resp))
		require.False(t, resp.Ready)
		require.Equal(t, "matrix-not-ready", resp.NodeID)
	})
}

func TestDebugLatency(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	s, tenant, _ := startTestStoreForCLI(t, "")
	addr := s.AdvertiseAddr()
	out, _, err := runStatestoreCLI(t, "--node-addr", addr, "debug", "tenant", "--latency", "--kind", "kv", tenant)
	require.NoError(t, err)
	require.Contains(t, out, "P99")
	require.Contains(t, out, "kv_set")
	out, _, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "topk", "--group-by", "tenant", "--kind", "kv")
	require.NoError(t, err)
	require.Contains(t, out, "Slowest RPCs by p99")
	_, _, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "topk", "--group-by", "bad")
	require.Error(t, err)
	out, _, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "watch", "--tenant", tenant, "--duration", "30s", "--json")
	require.NoError(t, err)
	var watch admin.WatchResult
	require.NoError(t, json.Unmarshal([]byte(out), &watch))
	require.NotEmpty(t, watch.ID)
	require.Equal(t, 1, watch.Nodes)
	out, _, err = runStatestoreCLI(t, "--node-addr", addr, "debug", "tenant", "--watch-id", watch.ID, "--tenant", tenant, "--json")
	require.NoError(t, err)
	var got admin.ClusterTenantResult
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.True(t, got.Snapshot.LatencySupported)
	require.Empty(t, got.Snapshot.Latency)
}
