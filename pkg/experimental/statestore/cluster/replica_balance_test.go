package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestReplicaRebalanceMetrics(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	nodes := []NodeRow{{ID: "a", BootID: "a1"}, {ID: "b", BootID: "b1"}, {ID: "c", BootID: "c1"}}
	_, err := coord.Propose(ctx, Command{Type: CmdInit, RF: 3, Nodes: nodes, NumRunShards: 12, NumKVShards: 8, NumQueueShards: 4})
	require.NoError(t, err)
	confirmAllShardBarriers(t, coord)
	join := func(n NodeRow) {
		t.Helper()
		_, err := coord.Propose(ctx, Command{Type: CmdRegisterNode, Node: n})
		require.NoError(t, err)
		nodes = append(nodes, n)
	}
	join(NodeRow{ID: "d", BootID: "d1", ShardKinds: NewShardKindSet(ShardKindRun, ShardKindQueue)})
	join(NodeRow{ID: "e", BootID: "e1"})
	ctrl := NewController(coord, ControllerConfig{Clock: clk, DisablePrimaryRebalance: true,
		PrimaryShrinkFunc: func(context.Context, string, uint32, string, uint64, uint64) error {
			t.Fatal("unexpected shrink")
			return nil
		},
	})
	step := func(live []NodeRow) {
		t.Helper()
		reportAllNodesHealthy(t, coord, live)
		require.NoError(t, ctrl.Step(ctx))
		ctrl.flushReplicaBalance(ctx, true)
	}
	gauge := func(name, kind, reason string, want int64) {
		t.Helper()
		tags := map[string]string{"shard_kind": kind}
		if reason != "" {
			tags["reason"] = reason
		}
		got, ok := clusterGaugeValue(t, "inngest_statestore_replica_"+name, tags)
		require.True(t, ok, "%s %v", name, tags)
		require.Equal(t, want, got, "%s %v", name, tags)
	}

	step(nodes[:4])
	clk.Advance(time.Minute)
	step(nodes[:4])
	gauge("skew_valid", "run", "", 1)
	gauge("skew", "run", "", 12)
	gauge("skew", "queue", "", 4)
	gauge("skew", "kv", "", 0)
	gauge("imbalanced_seconds", "run", "", 60)
	gauge("rebalance_blocked", "run", "node_dead", 1)
	require.Equal(t, ReplicaBalanceDebug{Skew: 12, ImbalancedSeconds: 60, BlockedReason: "node_dead"}, ctrl.DebugSnapshot().ReplicaBalance["run"])

	step(nodes)
	gauge("rebalance_blocked", "run", "node_dead", 0)
	gauge("rebalance_blocked", "run", "settling", 1)
	gauge("imbalanced_seconds", "run", "", 60)
	gauge("skew", "kv", "", 8)
	gauge("imbalanced_seconds", "kv", "", 0)
	clk.Advance(DefaultReplicaRebalanceSettle)
	step(nodes)
	gauge("rebalance_blocked", "run", "settling", 0)
	gauge("rebalance_blocked", "run", "move_in_flight", 1)
	gauge("rebalance_last_success_timestamp_seconds", "run", "", 0)

	clk.Advance(time.Minute)
	step(nodes[3:4])
	gauge("skew_valid", "kv", "", 0)
	gauge("skew_valid", "run", "", 1)
	require.NotContains(t, ctrl.DebugSnapshot().ReplicaBalance, "kv")
	step(nodes)
	coord.SetLeader(false)
	require.Empty(t, ctrl.DebugSnapshot().ReplicaBalance)
	ctrl.flushReplicaBalance(ctx, true)
	gauge("skew_valid", "run", "", 0)
	gauge("skew", "run", "", 0)
	gauge("rebalance_blocked", "run", "move_in_flight", 0)
	coord.SetLeader(true)
	step(nodes)
	gauge("skew_valid", "run", "", 0)
	clk.Advance(time.Minute)
	step(nodes)
	gauge("skew_valid", "run", "", 1)
	gauge("imbalanced_seconds", "run", "", 0)
	ctrl.flushReplicaBalance(ctx, false)
	gauge("skew_valid", "run", "", 0)
	gauge("skew", "run", "", 0)
}

func TestReplicaRebalanceCompletionRequiresHealthyVoluntaryMove(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	ctrl := NewController(nil, ControllerConfig{Clock: clk})
	for _, tc := range []struct {
		name   string
		admin  bool
		inSync []string
		want   int64
	}{
		{name: "admin", admin: true, inSync: []string{"a", "b", "d"}},
		{name: "another follower lost sync", inSync: []string{"a", "d"}},
		{name: "voluntary", inSync: []string{"a", "b", "d"}, want: clk.Now().Unix()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tbl := &Table{RF: 3, Shards: map[uint32]ShardRow{1: {Replicas: []string{"a", "b", "d"}, InSync: tc.inSync}}}
			ctrl.activeReplicaMoves[1] = replicaMovePlan{fromNode: "c", toNode: "d", voluntary: true, admin: tc.admin}
			var step replicaBalanceStep
			ctrl.finishReplicaMove(tbl, 1, &step)
			require.Empty(t, ctrl.activeReplicaMoves)
			require.Equal(t, tc.want, step.completedAt)
		})
	}
}
