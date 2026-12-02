package clusterfx

import (
	"context"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
	"github.com/stretchr/testify/require"
)

// TestRecoverAfterLosingTwoNodes runs three nodes with real TCP for the
// cluster transport and for Raft.  two of them stop at once with no drain,
// so Raft has no leader.  a dry run and then a recovery go to the survivor
// through the admin client.  two new nodes start at the addresses of the
// dead ones, take their seats and votes, and every lease from the start
// still extends.
func TestRecoverAfterLosingTwoNodes(t *testing.T) {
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

	step = "load"
	cl, err := cluster.NewClient(cluster.ClientConfig{
		Transport: tcp.New(),
		Seeds:     seedsOf(nodes),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cl.Close() })
	var grants []grant
	for _, a := range accounts(tableOf(ctx, t, nodes), 2) {
		lease, err := a.acquire(ctx, cl)
		require.NoError(t, err, "step %q: shard %d, account %s", step, a.shard, a.id)
		grants = append(grants, grant{
			account: a,
			lease:   lease,
		})
	}
	extendAll(ctx, t, step, cl, grants)

	step = "kill two"
	survivor := nodes[0]
	dead := nodes[1:]
	var deadNames []string
	killed := time.Now()
	for _, n := range dead {
		deadNames = append(deadNames, n.name)
		n.signals <- syscall.SIGTERM
		n.signals <- syscall.SIGTERM
	}
	for _, n := range dead {
		require.NoError(t, n.wait(), "step %q", step)
	}
	slices.Sort(deadNames)
	t.Logf("step %q: %v stopped %s after the signals", step, deadNames, time.Since(killed).Round(time.Millisecond))

	step = "dry run"
	ops := admin.NewClient(tcp.New(), nil)
	var plan raftcoord.RecoverPlan
	deadline := time.Now().Add(testWait)
	for {
		// the survivor knows the old leader until its Raft heartbeat
		// timeout ends.
		plan, err = ops.Recover(ctx, survivor.cfg.Addr, admin.RecoverOptions{
			DryRun:    true,
			ForceDead: deadNames,
		})
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	require.NoError(t, err, "step %q", step)
	t.Logf("step %q: the survivor allowed a recovery %s after the kill", step, time.Since(killed).Round(time.Millisecond))
	require.Equal(t, survivor.name, plan.Node, "step %q", step)
	var voters []string
	for _, v := range plan.Nodes {
		voters = append(voters, v.ID)
		require.Equal(t, raftcoord.ProofForced, v.Proof, "step %q: voter %s", step, v.ID)
	}
	require.Equal(t, deadNames, voters, "step %q", step)
	require.Equal(t, deadNames, plan.Removed, "step %q", step)
	require.Len(t, plan.Shards, shards, "step %q", step)
	require.Equal(t, raftcoord.RecoverUnchanged, plan.Stage, "step %q", step)
	tbl := tableOf(ctx, t, nodes[:1])
	require.Empty(t, tbl.Removed, "step %q: a dry run changes nothing", step)

	step = "recover"
	recovered := time.Now()
	plan, err = ops.Recover(ctx, survivor.cfg.Addr, admin.RecoverOptions{
		Confirm:   true,
		ForceDead: deadNames,
	})
	require.NoError(t, err, "step %q", step)
	require.Equal(t, raftcoord.RecoverDone, plan.Stage, "step %q", step)
	t.Logf("step %q: the recovery took %s", step, time.Since(recovered).Round(time.Millisecond))
	tbl = tableOf(ctx, t, nodes[:1])
	for _, name := range deadNames {
		require.Equal(t, survivor.name, tbl.Removed[name], "step %q", step)
	}
	for i, row := range tbl.Shards {
		require.Equal(t, survivor.name, row.Primary, "step %q: shard %d", step, i)
		require.Equal(t, []string{survivor.name}, row.InSync, "step %q: shard %d", step, i)
	}

	step = "new nodes"
	for i := range dead {
		nodes[i+1] = startNode(t, cfgs[i+1])
	}
	ready := waitReady(t, step, nodes)
	t.Logf("step %q: every node was ready %s after the new nodes started, %s after the kill", step, ready.Round(time.Millisecond), time.Since(killed).Round(time.Millisecond))
	tbl = tableOf(ctx, t, nodes)
	for _, name := range deadNames {
		by := tbl.Removed[name]
		require.True(t, by == nodes[1].name || by == nodes[2].name, "step %q: %s was replaced by %q", step, name, by)
	}
	for i, row := range tbl.Shards {
		require.ElementsMatch(t, []string{nodes[0].name, nodes[1].name, nodes[2].name}, row.Replicas, "step %q: shard %d", step, i)
	}
	extendAll(ctx, t, step, cl, grants)
	t.Logf("step %q: every lease extended %s after the kill", step, time.Since(killed).Round(time.Millisecond))

	step = "grant after the recovery"
	for _, g := range grants {
		_, err := g.account.acquire(ctx, cl)
		require.NoError(t, err, "step %q: shard %d, account %s", step, g.account.shard, g.account.id)
	}
}
