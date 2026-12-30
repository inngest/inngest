package admin_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
	"github.com/stretchr/testify/require"
)

// fakeRecoverer records the options of every call and answers with plan
// and err.
type fakeRecoverer struct {
	admin.Membership
	plan   raftcoord.RecoverPlan
	err    error
	dryRun []bool
	force  [][]string
}

func (f *fakeRecoverer) Recover(_ context.Context, opts raftcoord.RecoverOptions) (raftcoord.RecoverPlan, error) {
	f.dryRun = append(f.dryRun, opts.DryRun)
	f.force = append(f.force, opts.ForceDead)
	return f.plan, f.err
}

func testPlan(stage raftcoord.RecoverStage) raftcoord.RecoverPlan {
	return raftcoord.RecoverPlan{
		Node: "n0",
		Shards: []raftcoord.RecoverShard{
			{
				Shard:   0,
				Primary: "n1",
			},
			{
				Shard: 1,
			},
		},
		Nodes: []raftcoord.RecoverNode{
			{
				ID:    "n1",
				Addr:  "10.0.0.1:7000",
				Voter: true,
				Proof: raftcoord.ProofForced,
			},
			{
				ID:      "n2",
				Voter:   true,
				Blocker: "it does not answer",
			},
			{
				ID:    "n3",
				Addr:  "10.0.0.3:7000",
				Proof: raftcoord.ProofFence,
			},
		},
		Removed: []string{
			"n1",
			"n2",
			"n3",
		},
		Stage: stage,
	}
}

func TestRecoverMessagesRoundTrip(t *testing.T) {
	msgs := []cluster.Message{
		admin.RecoverRequest{
			DryRun:    true,
			Confirmed: true,
			ForceDead: []string{
				"n1",
			},
		},
		admin.RecoverReply{
			Plan:  testPlan(raftcoord.RecoverDone),
			Error: "refused",
		},
	}
	for _, m := range msgs {
		b, err := cluster.EncodeMessage(nil, m)
		require.NoError(t, err)
		got, err := cluster.DecodeMessage(b)
		require.NoError(t, err)
		require.Equal(t, m, got)
	}
}

// TestRecoverGoesToTheNode sends a dry run and a recovery to one server and
// checks the plan and the error text that come back.
func TestRecoverGoesToTheNode(t *testing.T) {
	net := cluster.NewMemNetwork()
	p := listen(t, net, "n0")
	fake := &fakeRecoverer{
		plan: testPlan(raftcoord.RecoverUnchanged),
	}
	admin.NewServer(nil, fake, p.mux)
	cl := admin.NewClient(net.Transport("client"), nil)
	ctx := context.Background()

	plan, err := cl.Recover(ctx, "n0", admin.RecoverOptions{
		DryRun: true,
	})
	require.NoError(t, err)
	require.Equal(t, testPlan(raftcoord.RecoverUnchanged), plan)

	// with neither option only a dry run goes out, and the error names the
	// nodes that a recovery drops.
	plan, err = cl.Recover(ctx, "n0", admin.RecoverOptions{})
	require.ErrorIs(t, err, admin.ErrNotConfirmed)
	require.ErrorContains(t, err, "drop the nodes n1, n2, n3")
	require.Equal(t, testPlan(raftcoord.RecoverUnchanged), plan)

	fake.err = errors.New("node \"n0\" knows the Raft leader \"n1\"")
	plan, err = cl.Recover(ctx, "n0", admin.RecoverOptions{
		Confirm: true,
		ForceDead: []string{
			"n2",
		},
	})
	require.ErrorContains(t, err, "knows the Raft leader")
	require.Equal(t, "n0", plan.Node, "a refusal has the plan")
	require.Equal(t, []bool{true, true, false}, fake.dryRun)
	require.Equal(t, [][]string{
		nil,
		nil,
		{
			"n2",
		},
	}, fake.force)

	_, err = cl.Recover(ctx, "nobody", admin.RecoverOptions{
		DryRun: true,
	})
	require.Error(t, err)
}

// TestRecoverServerRequiresConfirmation verifies that the server rejects a
// raw destructive RecoverRequest (DryRun=false) when Confirmed is false,
// without invoking Recoverer.Recover.
func TestRecoverServerRequiresConfirmation(t *testing.T) {
	net := cluster.NewMemNetwork()
	p := listen(t, net, "n0")
	fake := &fakeRecoverer{
		plan: testPlan(raftcoord.RecoverDone),
	}
	admin.NewServer(nil, fake, p.mux)
	tr := net.Transport("client")

	st, err := tr.Dial(context.Background(), "n0")
	require.NoError(t, err)
	defer st.Close()
	require.NoError(t, st.Send(admin.RecoverRequest{
		DryRun:    false,
		Confirmed: false,
	}))
	m, err := st.Recv()
	require.NoError(t, err)
	reply, ok := m.(admin.RecoverReply)
	require.True(t, ok, "expected RecoverReply, got %T", m)
	require.Equal(t, admin.ErrNotConfirmed.Error(), reply.Error)
	require.Empty(t, fake.dryRun, "server must not invoke Recover without confirmation")
}

// TestRecoverRefusedByARaftNode sends a recovery to a node of a cluster
// that has a Raft leader.  the node refuses and nothing changes.
func TestRecoverRefusedByARaftNode(t *testing.T) {
	net, procs := startRaftCluster(t)
	cl := admin.NewClient(net.Transport("client"), nil)
	before, _ := procs[1].coord.Table()
	for _, dryRun := range []bool{true, false} {
		_, err := cl.Recover(context.Background(), procs[1].name, admin.RecoverOptions{
			DryRun:  dryRun,
			Confirm: !dryRun,
		})
		require.ErrorContains(t, err, "knows the Raft leader")
	}
	after, _ := procs[1].coord.Table()
	require.Empty(t, after.Removed)
	require.Equal(t, before.Nodes, after.Nodes)
}

func TestRenderRecover(t *testing.T) {
	var b strings.Builder
	require.NoError(t, admin.RenderRecover(&b, testPlan(raftcoord.RecoverUnchanged), false))
	require.Equal(t, `recovery plan for n0.  nothing changed.
Raft voters dropped: n1, n2
nodes removed: n1, n2, n3
NODE  RAFT VOTE  ADDRESS        PROOF THAT IT STOPPED
n1    yes        10.0.0.1:7000  --force-dead
n2    yes        -              none, it does not answer
n3    no         10.0.0.3:7000  it answers, and recover retires it first
SHARD  PRIMARY BEFORE  PRIMARY AFTER  IN SYNC AFTER
0      n1              n0             n0
1      -               n0             n0
`, b.String())

	b.Reset()
	require.NoError(t, admin.RenderRecover(&b, testPlan(raftcoord.RecoverDone), false))
	require.True(t, strings.HasPrefix(b.String(), "recovered on n0."), b.String())

	b.Reset()
	require.NoError(t, admin.RenderRecover(&b, testPlan(raftcoord.RecoverRaftRestarted), false))
	require.True(t, strings.HasPrefix(b.String(), "Raft on n0 has it as the only voter, and the table did not change."), b.String())

	b.Reset()
	require.NoError(t, admin.RenderRecover(&b, raftcoord.RecoverPlan{}, false))
	require.Empty(t, b.String())

	b.Reset()
	require.NoError(t, admin.RenderRecover(&b, testPlan(raftcoord.RecoverDone), true))
	var got raftcoord.RecoverPlan
	require.NoError(t, json.Unmarshal([]byte(b.String()), &got))
	require.Equal(t, testPlan(raftcoord.RecoverDone), got)
}

// TestRecoverChecksTheReplicasOfTheNode closes the node of n0 and stops n1
// and n2.  the dry run on n0 then refuses because n0 has no replica of the
// shard.  the check comes from the node that the admin server has.
func TestRecoverChecksTheReplicasOfTheNode(t *testing.T) {
	net, procs := startRaftCluster(t)
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	require.NoError(t, procs[0].coord.Propose(ctx, cluster.Init{
		Shards: 1,
		RF:     3,
		Nodes: []string{
			"n0",
			"n1",
			"n2",
		},
	}))
	require.Eventually(t, func() bool {
		tbl, _ := procs[0].coord.Table()
		return stable(tbl, procs)
	}, testWait, 5*time.Millisecond)
	require.NoError(t, procs[0].node.Close())
	procs[1].stop()
	procs[2].stop()
	require.Eventually(t, func() bool { return procs[0].coord.Leader() == "" }, testWait, 5*time.Millisecond)

	cl := admin.NewClient(net.Transport("client"), nil)
	_, err := cl.Recover(ctx, "n0", admin.RecoverOptions{
		DryRun: true,
	})
	require.ErrorContains(t, err, `node "n0" cannot be the only copy of shards 0 (no replica)`)
}
