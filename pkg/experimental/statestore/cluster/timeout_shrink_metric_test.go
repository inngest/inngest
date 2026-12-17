package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestBlockedTimeoutShrinkHasItsOwnAction checks the label that the alert
// StateStoreStuckFollowerBlocksWrites reads.  a blocked latency shrink does not
// stop writes, so it must not change that counter.
func TestBlockedTimeoutShrinkHasItsOwnAction(t *testing.T) {
	ensureClusterTestMeterProvider()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	nodes := []NodeRow{
		{
			ID:     "n1",
			BootID: "b1",
			AZ:     "a",
		},
		{
			ID:     "n2",
			BootID: "b2",
			AZ:     "b",
		},
	}
	_, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		Nodes:        nodes,
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sh, _ := coord.Table().Shard(coord.Table().RunShardIDs[0])
	_, err = coord.Propose(ctx, Command{
		Type:           CmdConfirmTermBarrier,
		ShardID:        sh.ShardID,
		ExpectedEpoch:  sh.Epoch,
		ExpectedTerm:   sh.Term,
		NodeID:         sh.Primary,
		ProposerNodeID: sh.Primary,
		ProposerBootID: sh.PrimaryBootID,
		Term:           sh.Term,
	})
	require.NoError(t, err)
	sh, _ = coord.Table().Shard(sh.ShardID)
	for _, n := range nodes {
		rep := NodeReport{
			NodeID: n.ID,
			BootID: n.BootID,
		}
		if n.ID == sh.Primary {
			rep.Shards = map[uint32]ShardReport{
				sh.ShardID: {
					ShardID: sh.ShardID,
					Term:    sh.Term,
					Role:    "primary",
					Open:    true,
				},
			}
		}
		_, err := coord.Report(ctx, rep)
		require.NoError(t, err)
	}
	ctrl := NewController(coord, ControllerConfig{
		Clock: clk,
	})
	blocked := func(action string) int64 {
		v, _ := clusterMetricValue(t, "inngest_statestore_controller_actions_total", map[string]string{
			"action": action,
			"result": "blocked_circuit_breaker",
		})
		return v
	}

	hard, soft := blocked("timeout_shrink"), blocked("slow_follower_shrink")
	err = ctrl.ProposeLatencyShrink(ctx, sh.ShardID, sh.Replicas[1], sh.Primary, sh.PrimaryBootID, sh.Term, sh.Epoch)
	require.ErrorIs(t, err, ErrCircuitBreakerOpen)
	require.Equal(t, hard, blocked("timeout_shrink"))
	require.Equal(t, soft+1, blocked("slow_follower_shrink"))

	err = ctrl.ProposeTimeoutShrink(ctx, sh.ShardID, sh.Replicas[1], sh.Primary, sh.PrimaryBootID, sh.Term, sh.Epoch)
	require.ErrorIs(t, err, ErrCircuitBreakerOpen)
	require.Equal(t, hard+1, blocked("timeout_shrink"))
	require.Equal(t, soft+1, blocked("slow_follower_shrink"))
}
