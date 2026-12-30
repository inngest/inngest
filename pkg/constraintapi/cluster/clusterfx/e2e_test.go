package clusterfx

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
	"github.com/stretchr/testify/require"
)

// TestRollingRestartAndKill runs three nodes through run with real TCP for
// the cluster transport and for Raft.  the nodes form a cluster from their
// seeds and create the shards.  every node then restarts one at a time with
// a drain and a new name at the same addresses.  last, one node stops with
// no drain and a new one takes its addresses.  every lease from the start
// is still there after each step.
func TestRollingRestartAndKill(t *testing.T) {
	const (
		shards = 4
		rf     = 3
	)
	ctx, cancel := context.WithTimeout(context.Background(), 10*testWait)
	defer cancel()
	cfgs := testConfigs(t, 3, 3, shards, rf)

	step := "formation"
	started := time.Now()
	var nodes []*testNode
	for _, cfg := range cfgs {
		nodes = append(nodes, startNode(t, cfg))
	}
	waitReady(t, step, nodes)
	t.Logf("step %q: every node was ready %s after the start", step, time.Since(started).Round(time.Millisecond))
	for _, n := range nodes {
		require.Empty(t, n.probe("/health"), "step %q: node %s", step, n.name)
	}

	step = "status"
	st, err := admin.NewClient(tcp.New(), seedsOf(nodes)).Status(ctx)
	require.NoError(t, err, "step %q", step)
	require.Len(t, st.Table.Shards, shards, "step %q", step)
	require.Len(t, st.Nodes, 3, "step %q", step)
	for _, v := range st.Nodes {
		require.NotNil(t, v.Status, "step %q: node %s did not answer, %s", step, v.Name, v.Error)
		require.NotEmpty(t, v.Status.Leader, "step %q: node %s knows no Raft leader", step, v.Name)
	}

	step = "load"
	cl, err := cluster.NewClient(cluster.ClientConfig{
		Transport: tcp.New(),
		Seeds:     seedsOf(nodes),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cl.Close() })
	var grants []grant
	for _, a := range accounts(st.Table, 3) {
		for range 2 {
			lease, err := a.acquire(ctx, cl)
			require.NoError(t, err, "step %q: shard %d, account %s", step, a.shard, a.id)
			grants = append(grants, grant{
				account: a,
				lease:   lease,
			})
		}
	}

	for i := range nodes {
		step = "rolling restart of " + nodes[i].name
		old := nodes[i]
		stopped := time.Now()
		require.NoError(t, old.stop(1), "step %q", step)
		drained := time.Since(stopped)
		others := slices.Delete(slices.Clone(nodes), i, i+1)
		// run returns nil only when the drain left every in-sync set.  the
		// other nodes see that a few commands later.
		waitDrained(t, step, others, old.name)

		nodes[i] = startNode(t, cfgs[i])
		ready := waitReady(t, step, nodes)
		t.Logf("step %q: the drain took %s, %s was ready %s after its start", step, drained.Round(time.Millisecond), nodes[i].name, ready.Round(time.Millisecond))
		extendAll(ctx, t, step, cl, grants)
	}

	step = "kill"
	victim := 1
	old := nodes[victim]
	killed := time.Now()
	require.NoError(t, old.stop(2), "step %q", step)
	nodes[victim] = startNode(t, cfgs[victim])
	waitReady(t, step, nodes)
	t.Logf("step %q: every node was ready %s after %s stopped with no drain", step, time.Since(killed).Round(time.Millisecond), old.name)
	tbl := tableOf(ctx, t, nodes)
	_, ok := tbl.Removed[old.name]
	require.True(t, ok, "step %q: the table did not replace %s", step, old.name)
	extendAll(ctx, t, step, cl, grants)

	step = "grant after the kill"
	for _, g := range grants {
		_, err := g.account.acquire(ctx, cl)
		require.NoError(t, err, "step %q: shard %d, account %s", step, g.account.shard, g.account.id)
	}
}
