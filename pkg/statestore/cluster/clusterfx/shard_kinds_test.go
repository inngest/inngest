package clusterfx

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/stretchr/testify/require"
)

func TestConfigValidateRejectsUnknownShardKind(t *testing.T) {
	cfg := Config{
		NodeID:            "node-1",
		BindAddr:          "127.0.0.1:9001",
		RaftAddr:          "127.0.0.1:9002",
		DataDir:           t.TempDir(),
		ShardCount:        4,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		ClaimTTL:          24 * time.Hour,
		ShardKinds:        cluster.NewShardKindSet(cluster.ShardKindRun, cluster.ShardKindIdem),
	}
	require.NoError(t, cfg.Validate())

	cfg.ShardKinds = cluster.NewShardKindSet(cluster.ShardKind(7))
	require.ErrorContains(t, cfg.Validate(), "unknown shard kind")
}

func TestInitHasNodes(t *testing.T) {
	runOnly := cluster.NewShardKindSet(cluster.ShardKindRun)
	idemOnly := cluster.NewShardKindSet(cluster.ShardKindIdem)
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

	require.True(t, initHasNodes(table(0, 0), 2, 4))
	require.True(t, initHasNodes(table(runOnly, runOnly, idemOnly, idemOnly), 2, 4))
	require.True(t, initHasNodes(table(runOnly, 0, idemOnly), 2, 4))
	require.False(t, initHasNodes(table(runOnly, runOnly, runOnly, idemOnly), 2, 4))
	require.True(t, initHasNodes(table(runOnly, runOnly, runOnly, idemOnly), 2, 0), "a cluster with no idem shards needs no idem node")
	require.False(t, initHasNodes(table(runOnly, idemOnly, idemOnly), 2, 4))

	draining := table(runOnly, runOnly, idemOnly, idemOnly)
	row := draining.Nodes["d"]
	row.Drain = true
	draining.Nodes["d"] = row
	require.False(t, initHasNodes(draining, 2, 4))
}

// the test starts one node that accepts only run shards and reads the node
// row from the Raft table, which is the row that placement uses.
func TestShardKindsReachTheNodeRow(t *testing.T) {
	runOnly := cluster.NewShardKindSet(cluster.ShardKindRun)
	cfg := Config{
		NodeID:            "node-run",
		ShardKinds:        runOnly,
		BindAddr:          "127.0.0.1:0",
		RaftAddr:          reserveTCPAddr(t),
		DataDir:           t.TempDir(),
		ShardCount:        2,
		IdemShardCount:    0,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		ClaimTTL:          24 * time.Hour,
		ReportInterval:    50 * time.Millisecond,
		StepInterval:      100 * time.Millisecond,
		Metrics:           MetricsNone,
		EngineOpts:        testEngineOpts(),
		TuneRaft:          fastTestRaft,
		Logger:            logger.VoidLogger(),
	}
	s, err := New(cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.NoError(t, s.Start(ctx))
	defer func() { _ = s.Stop(ctx) }()
	require.NoError(t, s.WaitReady(ctx))

	tbl := s.Coordinator().Table()
	row, ok := tbl.Node("node-run")
	require.True(t, ok)
	require.Equal(t, runOnly, row.ShardKinds)
	require.Len(t, tbl.RunShardIDs, 2)
	require.Empty(t, tbl.IdemShardIDs)
}
