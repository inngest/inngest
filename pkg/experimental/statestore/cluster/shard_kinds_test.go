package cluster_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

var (
	runOnly   = cluster.NewShardKindSet(cluster.ShardKindRun)
	idemOnly  = cluster.NewShardKindSet(cluster.ShardKindIdem)
	kvOnly    = cluster.NewShardKindSet(cluster.ShardKindKV)
	queueOnly = cluster.NewShardKindSet(cluster.ShardKindQueue)
)

// pooledNodes returns n1 to n3, which accept only run shards, and n4 to n6,
// which accept only idem shards.  each pool has one node in each AZ.
func pooledNodes() []cluster.NodeRow {
	nodes := threeAZNodes()
	for i := range nodes {
		if i < 3 {
			nodes[i].ShardKinds = runOnly
		} else {
			nodes[i].ShardKinds = idemOnly
		}
	}
	return nodes
}

// requireReplicasAcceptKind fails when a replica of a shard is on a node that
// does not accept the kind of that shard.
func requireReplicasAcceptKind(t *testing.T, tbl *cluster.Table) {
	t.Helper()
	for id, shard := range tbl.Shards {
		for _, r := range shard.Replicas {
			node, ok := tbl.Node(r)
			require.True(t, ok)
			require.True(t, node.ShardKinds.Accepts(shard.Kind), "%s shard %d has a replica on node %s", shard.Kind, id, r)
		}
	}
}

func TestShardKindSet(t *testing.T) {
	var all cluster.ShardKindSet
	require.True(t, all.Accepts(cluster.ShardKindRun))
	require.True(t, all.Accepts(cluster.ShardKindIdem))
	require.True(t, all.Accepts(cluster.ShardKindKV))
	require.True(t, all.Accepts(cluster.ShardKindQueue))
	require.True(t, all.Valid())
	require.Equal(t, all, cluster.NewShardKindSet())

	require.True(t, runOnly.Accepts(cluster.ShardKindRun))
	require.False(t, runOnly.Accepts(cluster.ShardKindIdem))
	require.False(t, runOnly.Accepts(cluster.ShardKindKV))
	require.False(t, runOnly.Accepts(cluster.ShardKindQueue))
	require.True(t, idemOnly.Accepts(cluster.ShardKindIdem))
	require.False(t, idemOnly.Accepts(cluster.ShardKindRun))
	require.False(t, idemOnly.Accepts(cluster.ShardKindKV))
	require.False(t, idemOnly.Accepts(cluster.ShardKindQueue))
	require.True(t, kvOnly.Accepts(cluster.ShardKindKV))
	require.False(t, kvOnly.Accepts(cluster.ShardKindRun))
	require.False(t, kvOnly.Accepts(cluster.ShardKindIdem))
	require.False(t, kvOnly.Accepts(cluster.ShardKindQueue))
	require.True(t, kvOnly.Valid())
	require.True(t, queueOnly.Accepts(cluster.ShardKindQueue))
	require.False(t, queueOnly.Accepts(cluster.ShardKindRun))
	require.False(t, queueOnly.Accepts(cluster.ShardKindIdem))
	require.False(t, queueOnly.Accepts(cluster.ShardKindKV))
	require.True(t, queueOnly.Valid())

	both := cluster.NewShardKindSet(cluster.ShardKindRun, cluster.ShardKindIdem)
	require.True(t, both.Accepts(cluster.ShardKindRun))
	require.True(t, both.Accepts(cluster.ShardKindIdem))
	require.False(t, both.Accepts(cluster.ShardKindKV), "a set that names kinds does not accept a kind it does not name")
	require.False(t, both.Accepts(cluster.ShardKindQueue), "a set that names kinds does not accept a kind it does not name")
	require.True(t, both.Valid())
	require.False(t, cluster.NewShardKindSet(cluster.ShardKind(5)).Valid())
	require.False(t, cluster.NewShardKindSet(cluster.ShardKind(99)).Valid())
	require.False(t, cluster.NewShardKindSet(cluster.ShardKind(0)).Valid())

	for _, kind := range []cluster.ShardKind{cluster.ShardKindRun, cluster.ShardKindIdem, cluster.ShardKindKV, cluster.ShardKindQueue} {
		parsed, err := cluster.ParseShardKind(kind.String())
		require.NoError(t, err)
		require.Equal(t, kind, parsed)
	}
	_, err := cluster.ParseShardKind("loops")
	require.Error(t, err)
}

func TestInitPlacesEachKindOnAcceptingNodes(t *testing.T) {
	for _, rf := range []int{1, 2, 3} {
		tbl, err := cluster.NewTable().Apply(cluster.Command{
			Type:          cluster.CmdInit,
			Nodes:         pooledNodes(),
			RF:            rf,
			NumRunShards:  9,
			NumIdemShards: 6,
		})
		require.NoError(t, err)
		require.NoError(t, tbl.ValidateInvariants())
		requireReplicasAcceptKind(t, tbl)

		replicas := map[string]int{}
		for _, shard := range tbl.Shards {
			require.Len(t, shard.Replicas, rf)
			for _, r := range shard.Replicas {
				replicas[r]++
			}
		}
		for _, id := range []string{"n1", "n2", "n3"} {
			require.Equal(t, 9*rf/3, replicas[id], "run replicas on %s", id)
		}
		for _, id := range []string{"n4", "n5", "n6"} {
			require.Equal(t, 6*rf/3, replicas[id], "idem replicas on %s", id)
		}

		// the set is in the encoded table that nodes and clients receive.
		raw, err := tbl.MarshalBinary()
		require.NoError(t, err)
		decoded, err := cluster.DecodeTable(raw)
		require.NoError(t, err)
		require.Equal(t, runOnly, decoded.Nodes["n1"].ShardKinds)
		require.Equal(t, idemOnly, decoded.Nodes["n6"].ShardKinds)
	}
}

func TestInitFailsWhenKindHasTooFewAcceptingNodes(t *testing.T) {
	nodes := pooledNodes()

	// three run nodes and one idem node.
	_, err := cluster.NewTable().Apply(cluster.Command{
		Type:          cluster.CmdInit,
		Nodes:         nodes[:4],
		RF:            2,
		NumRunShards:  4,
		NumIdemShards: 2,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)
	require.ErrorContains(t, err, "accept idem shards for RF=2, have 1")

	// the same nodes are enough when the cluster has no idem shards.
	tbl, err := cluster.NewTable().Apply(cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        nodes[:4],
		RF:           2,
		NumRunShards: 4,
	})
	require.NoError(t, err)
	require.NoError(t, tbl.ValidateInvariants())
	requireReplicasAcceptKind(t, tbl)

	// one run node and three idem nodes.
	_, err = cluster.NewTable().Apply(cluster.Command{
		Type:          cluster.CmdInit,
		Nodes:         nodes[2:],
		RF:            2,
		NumRunShards:  4,
		NumIdemShards: 2,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)
	require.ErrorContains(t, err, "accept run shards for RF=2, have 1")

	// a draining node does not count for its kind.
	_, err = cluster.NewTable().Apply(cluster.Command{
		Type: cluster.CmdInit,
		Nodes: func() []cluster.NodeRow {
			out := pooledNodes()
			out[4].Drain = true
			out[5].Drain = true
			return out
		}(),
		RF:            2,
		NumRunShards:  4,
		NumIdemShards: 2,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)
	require.ErrorContains(t, err, "accept idem shards for RF=2, have 1")

	// a set with a kind that the table does not know is refused.
	bad := pooledNodes()
	bad[0].ShardKinds = cluster.NewShardKindSet(cluster.ShardKind(7))
	_, err = cluster.NewTable().Apply(cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        bad,
		RF:           2,
		NumRunShards: 4,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)
}

func TestRegisterNodeStoresShardKinds(t *testing.T) {
	tbl, err := cluster.NewTable().Apply(cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:         "n1",
			Addr:       "10.0.1.1:7000",
			AZ:         "az-a",
			BootID:     "boot-1",
			ShardKinds: idemOnly,
		},
	})
	require.NoError(t, err)
	require.Equal(t, idemOnly, tbl.Nodes["n1"].ShardKinds)

	// the same process registers again with the same set.
	tbl, err = tbl.Apply(cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:         "n1",
			BootID:     "boot-1",
			ShardKinds: idemOnly,
		},
	})
	require.NoError(t, err)
	require.Equal(t, idemOnly, tbl.Nodes["n1"].ShardKinds)
	require.Equal(t, "az-a", tbl.Nodes["n1"].AZ)

	// a restart without the flag makes the node accept every kind.
	tbl, err = tbl.Apply(cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:     "n1",
			BootID: "boot-2",
		},
	})
	require.NoError(t, err)
	require.Equal(t, cluster.ShardKindSet(0), tbl.Nodes["n1"].ShardKinds)

	_, err = tbl.Apply(cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:         "n1",
			BootID:     "boot-3",
			ShardKinds: cluster.NewShardKindSet(cluster.ShardKind(7)),
		},
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)
}

func TestAddShardsHonorsShardKinds(t *testing.T) {
	base, err := cluster.NewTable().Apply(cluster.Command{
		Type:          cluster.CmdInit,
		Nodes:         pooledNodes(),
		RF:            2,
		NumRunShards:  3,
		NumIdemShards: 3,
	})
	require.NoError(t, err)

	for _, kind := range []cluster.ShardKind{cluster.ShardKindRun, cluster.ShardKindIdem} {
		tbl, err := base.Apply(cluster.Command{
			Type:      cluster.CmdAddShards,
			Count:     6,
			ShardKind: kind,
		})
		require.NoError(t, err)
		require.NoError(t, tbl.ValidateInvariants())
		require.Len(t, tbl.Shards, 12)
		requireReplicasAcceptKind(t, tbl)
	}

	// named candidates that accept the kind.
	tbl, err := base.Apply(cluster.Command{
		Type:           cluster.CmdAddShards,
		Count:          2,
		ShardKind:      cluster.ShardKindIdem,
		CandidateNodes: []string{"n4", "n6"},
	})
	require.NoError(t, err)
	requireReplicasAcceptKind(t, tbl)

	// one named candidate does not accept the kind.
	_, err = base.Apply(cluster.Command{
		Type:           cluster.CmdAddShards,
		Count:          1,
		ShardKind:      cluster.ShardKindIdem,
		CandidateNodes: []string{"n3", "n4", "n5"},
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)
	require.ErrorContains(t, err, `node "n3" does not accept idem shards`)

	_, err = base.Apply(cluster.Command{
		Type:           cluster.CmdAddShards,
		Count:          1,
		ShardKind:      cluster.ShardKindRun,
		CandidateNodes: []string{"n1", "n4"},
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)
	require.ErrorContains(t, err, `node "n4" does not accept run shards`)

	// with two idem nodes draining, one node accepts idem shards.
	drained := base
	for _, id := range []string{"n5", "n6"} {
		drained, err = drained.Apply(cluster.Command{
			Type:   cluster.CmdSetNodeDegraded,
			NodeID: id,
			Drain:  new(true),
		})
		require.NoError(t, err)
	}
	_, err = drained.Apply(cluster.Command{
		Type:      cluster.CmdAddShards,
		Count:     1,
		ShardKind: cluster.ShardKindIdem,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)
	require.ErrorContains(t, err, "accept idem shards for RF=2, have 1")
}

func TestMoveToNodeThatDoesNotAcceptKindIsRefused(t *testing.T) {
	tbl, err := cluster.NewTable().Apply(cluster.Command{
		Type:          cluster.CmdInit,
		Nodes:         pooledNodes(),
		RF:            2,
		NumRunShards:  1,
		NumIdemShards: 1,
	})
	require.NoError(t, err)
	coord := cluster.NewMemCoordinator(newFakeClock())
	defer func() { _ = coord.Close() }()
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{})

	for _, tc := range []struct {
		shardID uint32
		accepts []string
		refuses []string
	}{
		{tbl.RunShardIDs[0], []string{"n1", "n2", "n3"}, []string{"n4", "n5", "n6"}},
		{tbl.IdemShardIDs[0], []string{"n4", "n5", "n6"}, []string{"n1", "n2", "n3"}},
	} {
		shard, ok := tbl.Shard(tc.shardID)
		require.True(t, ok)
		from := shard.Replicas[1]

		for _, to := range tc.refuses {
			_, err := tbl.Apply(cluster.Command{
				Type:          cluster.CmdAddReplica,
				ShardID:       shard.ShardID,
				ExpectedEpoch: shard.Epoch,
				NodeID:        to,
			})
			require.ErrorIs(t, err, cluster.ErrInvalidCommand, "%s shard to %s", shard.Kind, to)
			require.ErrorContains(t, err, "does not accept "+shard.Kind.String()+" shards")

			_, planned := ctrl.PlanMoveShard(tbl, shard.ShardID, from, to)
			require.False(t, planned, "%s shard to %s", shard.Kind, to)
		}

		moved := 0
		for _, to := range tc.accepts {
			if shard.Replicas[0] == to || shard.Replicas[1] == to {
				continue
			}
			cmd, planned := ctrl.PlanMoveShard(tbl, shard.ShardID, from, to)
			require.True(t, planned)
			require.Equal(t, cluster.CmdAddReplica, cmd.Type)
			next, err := tbl.Apply(cmd)
			require.NoError(t, err)
			requireReplicasAcceptKind(t, next)
			moved++
		}
		require.Equal(t, 1, moved)
	}
}

// reportHealthy sends one report for each node in live.  each report says
// that every replica on the node is open at the term in the table, so the
// controller has no cause to elect a new primary.
func reportHealthy(t *testing.T, coord *cluster.MemCoordinator, live []string) {
	t.Helper()
	tbl := coord.Table()
	for _, id := range live {
		shards := map[uint32]cluster.ShardReport{}
		for _, shard := range tbl.ShardsForNode(id) {
			role := "follower"
			if shard.Primary == id {
				role = "primary"
			}
			shards[shard.ShardID] = cluster.ShardReport{
				ShardID: shard.ShardID,
				Epoch:   shard.Epoch,
				Term:    shard.Term,
				Role:    role,
				Open:    true,
			}
		}
		_, err := coord.Report(context.Background(), cluster.NodeReport{
			NodeID: id,
			BootID: tbl.Nodes[id].BootID,
			Shards: shards,
		})
		require.NoError(t, err)
	}
}

func TestLostNodeReplicasAreRebuiltOnlyOnAcceptingNodes(t *testing.T) {
	const replaceAfter = 30 * time.Second

	// loseIdemFollower starts a cluster with the given nodes, registers the
	// late nodes after CmdInit so that they have no replicas, stops the
	// reports of the follower of the one idem shard, and steps the
	// controller until that node is past ReplaceAfter.
	loseIdemFollower := func(t *testing.T, nodes, late []cluster.NodeRow) (before, after cluster.ShardRow, tbl *cluster.Table) {
		ctx := context.Background()
		clk := newFakeClock()
		coord := cluster.NewMemCoordinator(clk)
		t.Cleanup(func() { _ = coord.Close() })

		_, err := coord.Propose(ctx, cluster.Command{
			Type:          cluster.CmdInit,
			Nodes:         nodes,
			RF:            2,
			NumRunShards:  1,
			NumIdemShards: 1,
		})
		require.NoError(t, err)
		for _, n := range late {
			_, err := coord.Propose(ctx, cluster.Command{
				Type: cluster.CmdRegisterNode,
				Node: n,
			})
			require.NoError(t, err)
		}
		before, _ = coord.Table().Shard(coord.Table().IdemShardIDs[0])
		lost := before.Replicas[1]
		require.NotEqual(t, before.Primary, lost)

		var live []string
		for _, n := range append(slices.Clone(nodes), late...) {
			if n.ID != lost {
				live = append(live, n.ID)
			}
		}

		ctrl := cluster.NewController(coord, cluster.ControllerConfig{
			Clock:        clk,
			ReplaceAfter: replaceAfter,
		})
		reportHealthy(t, coord, append([]string{lost}, live...))
		require.NoError(t, ctrl.Step(ctx))

		for elapsed := time.Duration(0); elapsed < replaceAfter+10*time.Second; elapsed += time.Second {
			clk.Advance(time.Second)
			reportHealthy(t, coord, live)
			require.NoError(t, ctrl.Step(ctx))
		}

		tbl = coord.Table()
		require.NoError(t, tbl.ValidateInvariants())
		after, _ = tbl.Shard(before.ShardID)
		require.Equal(t, before.Primary, after.Primary)
		require.Equal(t, before.Term, after.Term)
		return before, after, tbl
	}

	t.Run("the replacement is the idem node and not a run node with a lower ID", func(t *testing.T) {
		before, after, tbl := loseIdemFollower(t, pooledNodes(), nil)
		require.Len(t, after.Replicas, 3)
		var added string
		for _, r := range after.Replicas {
			if r != before.Replicas[0] && r != before.Replicas[1] {
				added = r
			}
		}
		require.Contains(t, []string{"n4", "n5", "n6"}, added)
		requireReplicasAcceptKind(t, tbl)
	})

	t.Run("no replacement when no other node accepts idem shards", func(t *testing.T) {
		before, after, tbl := loseIdemFollower(t, pooledNodes()[:5], nil)
		require.Equal(t, before.Replicas, after.Replicas)
		requireReplicasAcceptKind(t, tbl)
	})

	t.Run("a node that accepts every kind is a replacement", func(t *testing.T) {
		nodes := pooledNodes()
		nodes[5].ShardKinds = 0
		before, after, tbl := loseIdemFollower(t, nodes[:5], nodes[5:])
		require.ElementsMatch(t, append([]string{"n6"}, before.Replicas...), after.Replicas)
		requireReplicasAcceptKind(t, tbl)
	})
}
