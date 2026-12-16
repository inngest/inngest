package clusterfx

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

func TestConfigValidateRejectsUnknownShardKind(t *testing.T) {
	cfg := Config{
		NodeID:            "node-1",
		BindAddr:          "127.0.0.1:9001",
		RaftAddr:          "127.0.0.1:9002",
		DataDir:           t.TempDir(),
		ShardCount:        4,
		IdemShardCount:    1,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		ShardKinds:        cluster.NewShardKindSet(cluster.ShardKindRun, cluster.ShardKindIdem, cluster.ShardKindKV, cluster.ShardKindQueue),
	}
	require.NoError(t, cfg.Validate())

	cfg.ShardKinds = cluster.NewShardKindSet(cluster.ShardKind(7))
	require.ErrorContains(t, cfg.Validate(), "unknown shard kind")

	cfg.ShardKinds = cluster.NewShardKindSet(cluster.ShardKindKV)
	cfg.ShardCount = 0
	cfg.IdemShardCount = 0
	cfg.KVShardCount = -1
	require.ErrorContains(t, cfg.Validate(), "KVShardCount")

	cfg.KVShardCount = 1
	require.NoError(t, cfg.Validate())

	cfg.Tuning.KVCacheBytes = 128 << 20
	require.ErrorContains(t, cfg.Validate(), "kv cache")

	// Auto-sized KVCacheBytes == 0 covers at least 24 replicas (1216 MiB) and
	// scales to the dedicated KV-only node's RAM ratio (50% of RAM, up to 50 GiB),
	// whereas an explicit 1 GiB cache is rejected (24*2*20 MiB + 256 MiB = 1216 MiB > 1 GiB).
	cfg.Tuning.KVCacheBytes = 0
	cfg.KVShardCount = 24
	require.NoError(t, cfg.Validate())
	require.GreaterOrEqual(t, cfg.withDefaults().Tuning.KVCacheBytes, int64(1216<<20))
	tightKV := cfg
	tightKV.Admission.NodeMemoryTotalBytes = 2400 << 20 // 50% = 1200 MiB < 1216 MiB required floor
	require.Equal(t, int64(1216<<20), tightKV.withDefaults().Tuning.KVCacheBytes)

	cfg.Tuning.KVCacheBytes = cluster.DefaultKVCacheBytes
	require.ErrorContains(t, cfg.Validate(), "kv cache")

	cfg.Tuning.KVCacheBytes = 2 << 30
	require.NoError(t, cfg.Validate())

	cfg.Tuning.KVCacheBytes = cluster.DefaultKVCacheBytes
	cfg.BootstrapExpect = 3
	cfg.Join = []string{"127.0.0.1:9001"}
	cfg.ReplicationFactor = 2
	// Role-scoped KV-only node cannot assume all 3 cluster nodes accept KV:
	// conservatively estimates 24 replicas -> 24*40 MiB + 256 MiB = 1216 MiB > 1 GiB.
	require.ErrorContains(t, cfg.Validate(), "kv cache")

	// Homogeneous node (ShardKinds == 0 or all kinds) divides by BootstrapExpect:
	// ceil(24*2/3) = 16 replicas/node -> 16*40 MiB + 256 MiB = 896 MiB <= 1 GiB.
	cfg.ShardKinds = 0
	require.NoError(t, cfg.Validate())
	cfg.ShardKinds = allShardKindSet
	require.NoError(t, cfg.Validate())

	cfg.ShardKinds = cluster.NewShardKindSet(cluster.ShardKindKV)
	cfg.BootstrapExpect = 0
	cfg.Join = nil
	cfg.ReplicationFactor = 1
	cfg.Tuning.KVUseMemEngine = true
	require.NoError(t, cfg.Validate())

	cfg.Tuning.KVUseMemEngine = false
	cfg.Tuning.KVCacheBytes = -1
	require.ErrorContains(t, cfg.Validate(), "KVCacheBytes")

	cfg.Tuning.KVCacheBytes = 0
	cfg.Tuning.KVMemTableBytes = -1
	require.ErrorContains(t, cfg.Validate(), "KVMemTableBytes")

	cfg.Tuning.KVMemTableBytes = 0
	cfg.KVShardCount = 0
	cfg.NoBootstrap = true
	require.NoError(t, cfg.Validate())
}

func TestShardKindLabel(t *testing.T) {
	require.Equal(t, "run", shardKindLabel(cluster.ShardKindRun))
	require.Equal(t, "idem", shardKindLabel(cluster.ShardKindIdem))
	require.Equal(t, "kv", shardKindLabel(cluster.ShardKindKV))
	require.Equal(t, "queue", shardKindLabel(cluster.ShardKindQueue))
	require.Equal(t, "unknown", shardKindLabel(cluster.ShardKind(99)))
}

func TestInitHasNodes(t *testing.T) {
	runOnly := cluster.NewShardKindSet(cluster.ShardKindRun)
	idemOnly := cluster.NewShardKindSet(cluster.ShardKindIdem)
	kvOnly := cluster.NewShardKindSet(cluster.ShardKindKV)
	table := func(kinds ...cluster.ShardKindSet) *cluster.Table {
		tbl := cluster.NewTable()
		for i, k := range kinds {
			id := string(rune('a' + i))
			tbl.Nodes[id] = cluster.NodeRow{
				ID:         id,
				BootID:     "boot-" + id,
				ShardKinds: k,
			}
		}
		return tbl
	}

	require.True(t, initHasNodes(table(0, 0), 2, 4, 0))
	require.True(t, initHasNodes(table(0, 0), 2, 4, 8))
	require.True(t, initHasNodes(table(runOnly, runOnly, idemOnly, idemOnly), 2, 4, 0))
	require.False(t, initHasNodes(table(runOnly, runOnly, idemOnly, idemOnly), 2, 4, 8), "need kv-accepting nodes when kv shards requested")
	require.True(t, initHasNodes(table(runOnly, runOnly, idemOnly, idemOnly, kvOnly, kvOnly), 2, 4, 8))
	require.True(t, initHasNodes(table(runOnly, 0, idemOnly), 2, 4, 0))
	require.False(t, initHasNodes(table(runOnly, runOnly, runOnly, idemOnly), 2, 4, 0))
	require.True(t, initHasNodes(table(runOnly, runOnly, runOnly, idemOnly), 2, 0, 0), "a cluster with no idem shards needs no idem node")
	require.False(t, initHasNodes(table(runOnly, idemOnly, idemOnly), 2, 4, 0))

	draining := table(runOnly, runOnly, idemOnly, idemOnly, kvOnly, kvOnly)
	row := draining.Nodes["d"]
	row.Drain = true
	draining.Nodes["d"] = row
	require.False(t, initHasNodes(draining, 2, 4, 8))

	drainingKV := table(runOnly, runOnly, idemOnly, idemOnly, kvOnly, kvOnly)
	kvRow := drainingKV.Nodes["f"]
	kvRow.Drain = true
	drainingKV.Nodes["f"] = kvRow
	require.False(t, initHasNodes(drainingKV, 2, 4, 8))
	require.True(t, initHasNodes(drainingKV, 2, 4, 0))
}

// the test starts one node with a restricted ShardKinds set and reads the node
// row from the Raft table, which is the row that placement uses.
func TestShardKindsReachTheNodeRow(t *testing.T) {
	idemOnly := cluster.NewShardKindSet(cluster.ShardKindIdem)
	cfg := Config{
		NodeID:            "node-idem",
		ShardKinds:        idemOnly,
		BindAddr:          "127.0.0.1:0",
		RaftAddr:          reserveTCPAddr(t),
		DataDir:           t.TempDir(),
		ShardCount:        0,
		IdemShardCount:    2,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		Observability: ObservabilityConfig{
			Metrics: MetricsNone,
		},
		Tuning: TuningConfig{
			ReportInterval: 50 * time.Millisecond,
			StepInterval:   100 * time.Millisecond,
			EngineOpts:     testEngineOpts(),
			TuneRaft:       fastTestRaft,
		},
		Logger: logger.VoidLogger(),
	}
	s, err := New(cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.NoError(t, s.Start(ctx))
	defer func() { _ = s.Stop(ctx) }()
	require.NoError(t, s.WaitReady(ctx))

	tbl := s.Coordinator().Table()
	row, ok := tbl.Node("node-idem")
	require.True(t, ok)
	require.Equal(t, idemOnly, row.ShardKinds)
	require.Len(t, tbl.IdemShardIDs, 2)
	require.Empty(t, tbl.RunShardIDs)
}
