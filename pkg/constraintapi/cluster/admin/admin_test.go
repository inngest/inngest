package admin_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
	"github.com/stretchr/testify/require"
)

const (
	testHeartbeatInterval = 20 * time.Millisecond
	testHeartbeatTimeout  = time.Second
	// testWait bounds every wait.  a Raft election with the default Raft
	// timeouts takes some seconds under the race detector.
	testWait = 30 * time.Second
)

// proc is one store process.  the node, the coordinator and the admin
// server share one listener through one Mux.
type proc struct {
	name     string
	mux      *cluster.Mux
	listener io.Closer
	raftNet  *raft.InmemTransport
	coord    *raftcoord.Coordinator
	node     *cluster.Node
	stopped  bool
}

// stop ends the process with no drain.
func (p *proc) stop() {
	if p.stopped {
		return
	}
	p.stopped = true
	if p.node != nil {
		_ = p.node.Close()
	}
	if p.coord != nil {
		_ = p.coord.Close()
	}
	_ = p.listener.Close()
}

func listen(t *testing.T, net *cluster.MemNetwork, name string) *proc {
	t.Helper()
	p := &proc{
		name: name,
		mux:  cluster.NewMux(),
	}
	var err error
	p.listener, err = net.Transport(name).Listen(name, p.mux.Accept)
	require.NoError(t, err)
	t.Cleanup(p.stop)
	return p
}

// startNode starts the node and the admin server of p.  members is nil
// when the process runs no Raft.
func startNode(t *testing.T, net *cluster.MemNetwork, p *proc, co cluster.Coordinator, members admin.Membership) {
	t.Helper()
	var err error
	p.node, err = cluster.NewNode(cluster.Config{
		Name:              p.name,
		Transport:         net.Transport(p.name),
		Coordinator:       co,
		Mux:               p.mux,
		AckTimeout:        200 * time.Millisecond,
		HeartbeatInterval: testHeartbeatInterval,
		DialBackoff:       5 * time.Millisecond,
	})
	require.NoError(t, err)
	admin.NewServer(p.node, members, p.mux)
}

// stable reports whether every shard has an open primary and every replica
// of it is in the in-sync set.
func stable(tbl *cluster.Table, procs []*proc) bool {
	if len(tbl.Shards) == 0 {
		return false
	}
	for i, row := range tbl.Shards {
		if len(row.InSync) != len(row.Replicas) {
			return false
		}
		for _, p := range procs {
			if p.name != row.Primary {
				continue
			}
			if _, err := p.node.Primary(i); err != nil {
				return false
			}
		}
	}
	return true
}

// startMemCluster starts three nodes on a MemCoordinator with three shards
// and three replicas of each.  it returns when the table is stable.
func startMemCluster(t *testing.T) (*cluster.MemNetwork, *cluster.MemCoordinator, []*proc) {
	t.Helper()
	net := cluster.NewMemNetwork()
	co := cluster.NewMemCoordinator(testHeartbeatInterval, testHeartbeatTimeout)
	t.Cleanup(func() { _ = co.Close() })
	var procs []*proc
	var names []string
	for i := range 3 {
		p := listen(t, net, fmt.Sprintf("n%d", i))
		startNode(t, net, p, co.Node(p.name), nil)
		procs = append(procs, p)
		names = append(names, p.name)
	}
	require.Eventually(t, func() bool {
		tbl, _ := co.Node("n0").Table()
		return len(tbl.Nodes) == len(names)
	}, testWait, 5*time.Millisecond, "the nodes did not register")
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	require.NoError(t, co.Node("n0").Propose(ctx, cluster.Init{
		Shards: 3,
		RF:     3,
		Nodes:  names,
	}))
	require.Eventually(t, func() bool {
		tbl, _ := co.Node("n0").Table()
		return stable(tbl, procs)
	}, testWait, 5*time.Millisecond, "the cluster did not become stable")
	return net, co, procs
}

// TestStatusOfEveryNode asks one seed and gets the status of every node.
// the roles match the table.
func TestStatusOfEveryNode(t *testing.T) {
	net, co, _ := startMemCluster(t)
	cl := admin.NewClient(net.Transport("admin"), []string{"n1"})
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()

	st, err := cl.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, "n1", st.Seed)
	tbl, _ := co.Node("n0").Table()
	require.Equal(t, tbl.Version, st.Table.Version)
	require.Len(t, st.Nodes, 3)
	for i, v := range st.Nodes {
		require.Equal(t, fmt.Sprintf("n%d", i), v.Name)
		require.Equal(t, v.Name, v.Addr)
		require.Empty(t, v.Error)
		require.NotNil(t, v.Status)
		require.Equal(t, v.Name, v.Status.Node.Name)
		require.Equal(t, tbl.Nodes[v.Name].BootID, v.Status.Node.BootID)
		require.False(t, v.Status.Node.Draining)
		require.False(t, v.Status.Node.Removed)
		require.Empty(t, v.Status.Members)
		require.Empty(t, v.Status.Leader)
		require.Empty(t, v.Status.MembersError)
		require.Len(t, v.Status.Node.Replicas, len(tbl.Shards))
		for shard, r := range v.Status.Node.Replicas {
			require.Equal(t, shard, r.Shard)
			if tbl.Shards[shard].Primary == v.Name {
				require.Equal(t, "primary", r.Role, "node %s shard %d", v.Name, shard)
				require.True(t, r.Open, "node %s shard %d", v.Name, shard)
				continue
			}
			require.Equal(t, "follower", r.Role, "node %s shard %d", v.Name, shard)
			require.False(t, r.Open, "node %s shard %d", v.Name, shard)
		}
	}
}

// TestStatusShowsADownNode stops one node.  the client asks the next seed
// when the first does not answer, and the stopped node is in the result
// with an error.
func TestStatusShowsADownNode(t *testing.T) {
	net, _, procs := startMemCluster(t)
	procs[2].stop()
	net.Kill("n2")
	cl := admin.NewClient(net.Transport("admin"), []string{"n2", "n0"})
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()

	st, err := cl.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, "n0", st.Seed)
	require.Len(t, st.Nodes, 3)
	for _, v := range st.Nodes {
		if v.Name == "n2" {
			require.Nil(t, v.Status)
			require.NotEmpty(t, v.Error)
			continue
		}
		require.NotNil(t, v.Status, "node %s", v.Name)
		require.Empty(t, v.Error, "node %s", v.Name)
	}
}

// TestDrainGoesToTheNode drains one node through a seed that is another
// node.  only that node drains, and the table has it in no in-sync set and
// in no primary seat.
func TestDrainGoesToTheNode(t *testing.T) {
	net, co, procs := startMemCluster(t)
	cl := admin.NewClient(net.Transport("admin"), []string{"n0"})
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()

	require.NoError(t, cl.Drain(ctx, "n1", 10*time.Second))
	require.False(t, procs[0].node.Status().Draining)
	require.True(t, procs[1].node.Status().Draining)
	require.False(t, procs[2].node.Status().Draining)
	tbl, _ := co.Node("n0").Table()
	for i, row := range tbl.Shards {
		require.NotContains(t, row.InSync, "n1", "shard %d", i)
		require.NotEqual(t, "n1", row.Primary, "shard %d", i)
	}

	err := cl.Drain(ctx, "n9", time.Second)
	require.ErrorContains(t, err, `node "n9" is not in the table`)
}

// TestMessagesRoundTrip encodes and decodes every admin message.  the
// MemNetwork passes messages by reference, so the other tests do not run
// the codec.
func TestMessagesRoundTrip(t *testing.T) {
	msgs := []cluster.Message{
		admin.StatusRequest{},
		admin.StatusReply{
			Node: cluster.NodeStatus{
				Name:     "n0",
				BootID:   "boot",
				Draining: true,
				Replicas: []cluster.ReplicaStatus{{
					Shard:        2,
					Role:         "primary",
					Open:         true,
					LastLSN:      7,
					AppliedLSN:   6,
					Transferring: true,
				}},
			},
			Table: &cluster.Table{
				Version: 3,
				RF:      1,
				Nodes: map[string]cluster.NodeInfo{
					"n0": {
						Addr:   "a",
						BootID: "boot",
					},
				},
			},
			Members: []raftcoord.Member{{
				ID:    "n0",
				Voter: true,
			}},
			Leader:       "n0",
			MembersError: "none",
		},
		admin.DrainRequest{Timeout: time.Minute},
		admin.DrainReply{Error: "late"},
	}
	for _, m := range msgs {
		b, err := cluster.EncodeMessage(nil, m)
		require.NoError(t, err)
		got, err := cluster.DecodeMessage(b)
		require.NoError(t, err)
		require.Equal(t, m, got)
	}
}

// startRaftCluster starts three voters with in-memory Raft stores and
// transports.  it returns when every node has registered and knows the
// Raft leader.
func startRaftCluster(t *testing.T) (*cluster.MemNetwork, []*proc) {
	t.Helper()
	net := cluster.NewMemNetwork()
	var procs []*proc
	var peers []raftcoord.Peer
	for i := range 3 {
		p := listen(t, net, fmt.Sprintf("n%d", i))
		_, p.raftNet = raft.NewInmemTransport(raft.ServerAddress("raft-" + p.name))
		procs = append(procs, p)
		peers = append(peers, raftcoord.Peer{
			ID:       p.name,
			RaftAddr: "raft-" + p.name,
			Addr:     p.name,
			Voter:    true,
		})
	}
	for _, a := range procs {
		for _, b := range procs {
			if a != b {
				a.raftNet.Connect(b.raftNet.LocalAddr(), b.raftNet)
			}
		}
	}
	for _, p := range procs {
		var err error
		p.coord, err = raftcoord.New(raftcoord.Config{
			ID:                p.name,
			Addr:              p.name,
			Peers:             peers,
			Transport:         net.Transport(p.name),
			Mux:               p.mux,
			HeartbeatInterval: testHeartbeatInterval,
			HeartbeatTimeout:  testHeartbeatTimeout,
			RaftTransport:     p.raftNet,
			InMemory:          true,
		})
		require.NoError(t, err)
		startNode(t, net, p, p.coord, p.coord)
	}
	require.Eventually(t, func() bool {
		for _, p := range procs {
			tbl, _ := p.coord.Table()
			if len(tbl.Nodes) != len(procs) || p.coord.Leader() == "" {
				return false
			}
		}
		return true
	}, testWait, 5*time.Millisecond, "the nodes did not register")
	return net, procs
}

// leaderAndOthers returns the Raft leader and the other processes.
func leaderAndOthers(t *testing.T, procs []*proc) (*proc, []*proc) {
	t.Helper()
	id := procs[0].coord.Leader()
	var leader *proc
	var others []*proc
	for _, p := range procs {
		if p.name == id {
			leader = p
		} else {
			others = append(others, p)
		}
	}
	require.NotNil(t, leader, "no Raft leader")
	return leader, others
}

// retry calls f until it returns an error that does not wrap
// cluster.ErrUnavailable.  a Raft election makes the coordinator
// unavailable for a short time.
func retry(t *testing.T, f func(ctx context.Context) error) error {
	t.Helper()
	var err error
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = f(ctx)
		return !errors.Is(err, cluster.ErrUnavailable)
	}, testWait, 10*time.Millisecond, "the coordinator stayed unavailable, last error %v", err)
	return err
}

// initThrough creates three shards with rf replicas each through the seed.
// it returns when the table of every process is stable.
func initThrough(t *testing.T, cl *admin.Client, procs []*proc, rf int) {
	t.Helper()
	require.NoError(t, retry(t, func(ctx context.Context) error {
		return cl.Init(ctx, 3, rf, nil)
	}))
	require.Eventually(t, func() bool {
		for _, p := range procs {
			tbl, _ := p.coord.Table()
			if !stable(tbl, procs) {
				return false
			}
		}
		return true
	}, testWait, 5*time.Millisecond, "the cluster did not become stable")
}

// TestInitThroughAFollower sends Init to a node that is not the Raft
// leader.  the node sends it on to the leader.  nodes default to every
// registered node in sorted order, and a second Init is rejected.
func TestInitThroughAFollower(t *testing.T) {
	net, procs := startRaftCluster(t)
	_, others := leaderAndOthers(t, procs)
	cl := admin.NewClient(net.Transport("admin"), []string{others[0].name})

	initThrough(t, cl, procs, 2)
	tbl, _ := procs[0].coord.Table()
	require.Equal(t, 2, tbl.RF)
	require.Len(t, tbl.Shards, 3)
	require.Equal(t, []string{"n0", "n1"}, tbl.Shards[0].Replicas)
	require.Equal(t, []string{"n1", "n2"}, tbl.Shards[1].Replicas)
	require.Equal(t, []string{"n2", "n0"}, tbl.Shards[2].Replicas)

	err := retry(t, func(ctx context.Context) error {
		return cl.Init(ctx, 3, 2, nil)
	})
	require.ErrorIs(t, err, cluster.ErrRejected)
}

// TestStatusShowsRaft asks for the status of a Raft cluster.  every node
// reports the same Raft leader and the three voters.
func TestStatusShowsRaft(t *testing.T) {
	net, procs := startRaftCluster(t)
	leader, _ := leaderAndOthers(t, procs)
	cl := admin.NewClient(net.Transport("admin"), []string{"n0"})
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()

	want := []raftcoord.Member{
		{
			ID:    "n0",
			Voter: true,
		},
		{
			ID:    "n1",
			Voter: true,
		},
		{
			ID:    "n2",
			Voter: true,
		},
	}
	st, err := cl.Status(ctx)
	require.NoError(t, err)
	require.Len(t, st.Nodes, 3)
	for _, v := range st.Nodes {
		require.NotNil(t, v.Status, "node %s: %s", v.Name, v.Error)
		require.Equal(t, leader.name, v.Status.Leader, "node %s", v.Name)
		require.Empty(t, v.Status.MembersError, "node %s", v.Name)
		require.ElementsMatch(t, want, v.Status.Members, "node %s", v.Name)
	}
}

// TestReplaceThroughAFollower drains a node, starts a new one and sends
// Replace to a node that is not the Raft leader.  the table gives the
// seats to the new node, the old node stops, and the new node takes the
// vote.  ReplaceWait returns when the new node is in sync in every shard
// and has the vote.
func TestReplaceThroughAFollower(t *testing.T) {
	net, procs := startRaftCluster(t)
	leader, others := leaderAndOthers(t, procs)
	seed, old := others[0], others[1]
	cl := admin.NewClient(net.Transport("admin"), []string{seed.name})
	initThrough(t, cl, procs, 3)

	// the new process joins Raft with no vote and registers.
	p := listen(t, net, "n3")
	_, p.raftNet = raft.NewInmemTransport("raft-n3")
	for _, other := range procs {
		other.raftNet.Connect(p.raftNet.LocalAddr(), p.raftNet)
		p.raftNet.Connect(other.raftNet.LocalAddr(), other.raftNet)
	}
	var err error
	p.coord, err = raftcoord.New(raftcoord.Config{
		ID:   p.name,
		Addr: p.name,
		Peers: []raftcoord.Peer{{
			ID:       p.name,
			RaftAddr: "raft-n3",
			Addr:     p.name,
		}},
		Join:              []string{seed.name},
		Transport:         net.Transport(p.name),
		Mux:               p.mux,
		HeartbeatInterval: testHeartbeatInterval,
		HeartbeatTimeout:  testHeartbeatTimeout,
		RaftTransport:     p.raftNet,
		InMemory:          true,
	})
	require.NoError(t, err)
	startNode(t, net, p, p.coord, p.coord)
	require.Eventually(t, func() bool {
		tbl, _ := leader.coord.Table()
		members, err := leader.coord.Members()
		_, registered := tbl.Nodes[p.name]
		return err == nil && registered && slices.ContainsFunc(members, func(m raftcoord.Member) bool {
			return m.ID == p.name
		})
	}, testWait, 5*time.Millisecond, "the new node did not join and register")

	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	require.NoError(t, cl.Drain(ctx, old.name, 10*time.Second))
	var progress strings.Builder
	require.NoError(t, cl.ReplaceWait(ctx, old.name, p.name, &progress))
	require.True(t, strings.HasPrefix(progress.String(), "the table gave the seats of "+old.name+" to n3\n"), progress.String())
	require.True(t, strings.HasSuffix(progress.String(), "n3 is in sync in 3 of 3 shards, Raft voter yes\n"), progress.String())

	tbl, _ := leader.coord.Table()
	require.Equal(t, p.name, tbl.Removed[old.name])
	require.Eventually(t, old.node.Removed, testWait, 5*time.Millisecond, "the old node did not stop")
	want := []raftcoord.Member{
		{
			ID:    leader.name,
			Voter: true,
		},
		{
			ID:    seed.name,
			Voter: true,
		},
		{
			ID:    p.name,
			Voter: true,
		},
	}
	require.Eventually(t, func() bool {
		got, err := leader.coord.Members()
		return err == nil && len(got) == len(want) && !slices.ContainsFunc(want, func(m raftcoord.Member) bool {
			return !slices.Contains(got, m)
		})
	}, testWait, 5*time.Millisecond, "the Raft membership did not follow the table")

	err = retry(t, func(ctx context.Context) error {
		return cl.Replace(ctx, p.name, "n9")
	})
	require.ErrorIs(t, err, cluster.ErrRejected)
}

// TestDrainChangesDefaultTimeout verifies that DrainChanges with timeout <= 0
// defaults to DefaultDrainTimeout instead of failing immediately with
// context.DeadlineExceeded.
func TestDrainChangesDefaultTimeout(t *testing.T) {
	net, _, _ := startMemCluster(t)
	cl := admin.NewClient(net.Transport("admin"), []string{"n0"})
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()

	res, err := cl.DrainChanges(ctx, "n1", 0)
	require.NoError(t, err)
	require.NoError(t, res.Err())
	require.Equal(t, "n1", res.Node)
	require.Len(t, res.Changed, 3)
}

// TestOnDrainCapsExcessiveTimeout verifies that Server.onDrain caps excessive
// DrainRequest.Timeout values to its configured maximum and that DrainChanges
// preserves the server's DrainReply.Error instead of masking it with client
// context.DeadlineExceeded.
func TestOnDrainCapsExcessiveTimeout(t *testing.T) {
	net := cluster.NewMemNetwork()
	co := cluster.NewMemCoordinator(testHeartbeatInterval, testHeartbeatTimeout)
	t.Cleanup(func() { _ = co.Close() })

	p := listen(t, net, "n0")
	var err error
	p.node, err = cluster.NewNode(cluster.Config{
		Name:              p.name,
		Transport:         net.Transport(p.name),
		Coordinator:       co.Node(p.name),
		Mux:               p.mux,
		AckTimeout:        30 * time.Second,
		HeartbeatInterval: testHeartbeatInterval,
		DialBackoff:       5 * time.Millisecond,
	})
	require.NoError(t, err)
	srv := admin.NewServer(p.node, nil, p.mux)

	require.Eventually(t, func() bool {
		tbl, _ := co.Node("n0").Table()
		return len(tbl.Nodes) == 1
	}, testWait, 5*time.Millisecond, "node did not register")

	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	require.NoError(t, co.Node("n0").Propose(ctx, cluster.Init{
		Shards: 1,
		RF:     1,
		Nodes:  []string{"n0"},
	}))
	require.Eventually(t, func() bool {
		tbl, _ := co.Node("n0").Table()
		return stable(tbl, []*proc{p})
	}, testWait, 5*time.Millisecond, "cluster did not become stable")

	// Cap the server's drain timeout tightly and send an excessive 1h timeout.
	srv.SetMaxDrainTimeout(150 * time.Millisecond)
	cl := admin.NewClient(net.Transport("admin"), []string{"n0"})

	start := time.Now()
	err = cl.Drain(ctx, "n0", time.Hour)
	elapsed := time.Since(start)
	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded, "expected server DrainReply.Error, not client deadline")
	require.Less(t, elapsed, 2*time.Second, "onDrain did not cap excessive timeout")

	// Restore default cap and verify DrainChanges gives the client context a
	// grace margin so the server's DrainReply.Error is returned rather than
	// being masked by client context.DeadlineExceeded.
	srv.SetMaxDrainTimeout(admin.MaxDrainTimeout)
	res, err := cl.DrainChanges(ctx, "n0", 150*time.Millisecond)
	require.NoError(t, err)
	require.Error(t, res.Err())
	require.Contains(t, res.Error, "context deadline exceeded")
}
