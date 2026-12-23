package cluster_test

import (
	"context"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

func TestAllowLatencyShrinkIsolatesKVAndQueueShards(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := threeAZNodes()[:3]
	_, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdInit,
		Nodes:          nodes,
		RF:             2,
		NumRunShards:   4,
		NumIdemShards:  4,
		NumKVShards:    4,
		NumQueueShards: 4,
	})
	require.NoError(t, err)

	// the breaker trips at 25% of the shards of one kind, which is 1 of 4.
	// across all 16 shards, 1 shard at RF=1 is under 25%, so a breaker that
	// counted every kind together would not trip.
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                  clk,
		RF1CircuitBreakerRatio: 0.25,
	})

	tbl := coord.Table()
	for sid, sh := range tbl.Shards {
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
	}
	tbl = coord.Table()
	for _, n := range nodes {
		shards := map[uint32]cluster.ShardReport{}
		for sid, sh := range tbl.Shards {
			if sh.Primary != n.ID {
				continue
			}
			shards[sid] = cluster.ShardReport{
				ShardID: sid,
				Term:    sh.Term,
				Role:    "primary",
				Open:    true,
			}
		}
		_, err = coord.Report(ctx, cluster.NodeReport{
			NodeID: n.ID,
			BootID: n.BootID,
			Shards: shards,
		})
		require.NoError(t, err)
	}

	follower := func(sh cluster.ShardRow) string {
		for _, r := range sh.InSync {
			if r != sh.Primary {
				return r
			}
		}
		return ""
	}
	timeoutShrink := func(sid uint32) error {
		sh, ok := coord.Table().Shard(sid)
		require.True(t, ok)
		return ctrl.ProposeTimeoutShrink(ctx, sid, follower(sh), sh.Primary, sh.PrimaryBootID, sh.Term, sh.Epoch)
	}

	// a latency shrink never takes an RF=2 shard of any kind down to one copy.
	now := clk.MonoNow()
	for _, ids := range [][]uint32{tbl.RunShardIDs, tbl.IdemShardIDs, tbl.KVShardIDs, tbl.QueueShardIDs} {
		sh, _ := tbl.Shard(ids[1])
		require.False(t, ctrl.AllowLatencyShrink(tbl, sh.ShardID, follower(sh), now))
	}

	// each kind gets its own breaker.  the first shard of a kind may drop to
	// RF=1 even when shards of other kinds are already at RF=1, and the second
	// shard of the same kind is refused.
	for _, kind := range []struct {
		name string
		ids  []uint32
	}{
		{name: "queue", ids: tbl.QueueShardIDs},
		{name: "kv", ids: tbl.KVShardIDs},
		{name: "run", ids: tbl.RunShardIDs},
		{name: "idem", ids: tbl.IdemShardIDs},
	} {
		require.NoError(t, timeoutShrink(kind.ids[0]), "%s: first RF=1 shrink of this kind must pass", kind.name)
		sh, _ := coord.Table().Shard(kind.ids[0])
		require.Len(t, sh.InSync, 1, kind.name)
		require.ErrorIs(t, timeoutShrink(kind.ids[1]), cluster.ErrCircuitBreakerOpen, "%s: second RF=1 shrink of this kind must trip the breaker", kind.name)
	}
}
