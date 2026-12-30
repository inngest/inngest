package raftcoord

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/stretchr/testify/require"
)

const (
	freshInterval = 10 * time.Millisecond
	freshTimeout  = time.Second
)

// seeds is the list of cluster transport addresses that the seed name
// resolves to.  it has every node that was started, also the dead ones.
type seeds struct {
	mu    sync.Mutex
	addrs []string
}

func (s *seeds) add(addr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addrs = append(s.addrs, addr)
}

func (s *seeds) resolve(_ context.Context, seed string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if seed != "seeds" {
		return nil, nil
	}
	return slices.Clone(s.addrs), nil
}

// startFresh starts a node with an empty store that finds the others
// through the seed name.  it waits for three nodes and creates three
// shards with three replicas.  edit changes the config before the start.
func (tc *testCluster) startFresh(s *seeds, id, raftAddr string, edit func(*Config)) *testNode {
	tc.t.Helper()
	_, trans := raft.NewInmemTransport(raft.ServerAddress(raftAddr))
	node := &testNode{
		id:    id,
		trans: trans,
	}
	for _, other := range tc.live() {
		other.trans.Connect(trans.LocalAddr(), trans)
		trans.Connect(other.trans.LocalAddr(), other.trans)
	}
	mux := cluster.NewMux()
	transport := tc.net.Transport(id)
	_, err := transport.Listen(id, mux.Accept)
	require.NoError(tc.t, err)
	s.add(id)
	cfg := Config{
		ID:   id,
		Addr: id,
		Peers: []Peer{{
			ID:       id,
			RaftAddr: raftAddr,
			Addr:     id,
		}},
		Join:              []string{"seeds"},
		BootstrapExpect:   3,
		Resolve:           s.resolve,
		Shards:            3,
		RF:                3,
		Transport:         transport,
		Mux:               mux,
		HeartbeatInterval: freshInterval,
		HeartbeatTimeout:  freshTimeout,
		RaftTransport:     trans,
		InMemory:          true,
		tune:              fastRaft,
	}
	if edit != nil {
		edit(&cfg)
	}
	node.coord, err = New(cfg)
	require.NoError(tc.t, err)
	tc.nodes = append(tc.nodes, node)
	return node
}

// up registers a node and starts its reports.
func (tc *testCluster) up(node *testNode) {
	tc.t.Helper()
	tc.register(node)
	tc.startReport(node, freshInterval, 0)
}

// formFresh starts three nodes with empty stores and waits until they have
// one Raft leader, three voters and the table from Init.
func formFresh(t *testing.T, edit func(*Config)) (*testCluster, *seeds) {
	tc := newTestCluster(t, 0, 0, 0)
	s := &seeds{}
	for _, id := range []string{"n0", "n1", "n2"} {
		tc.startFresh(s, id, "raft-"+id, edit)
	}
	for _, node := range tc.nodes {
		tc.up(node)
	}
	tc.waitMembers(map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
	})
	lead := tc.leader()
	table := waitTable(t, lead.coord, func(table *cluster.Table) bool {
		return len(table.Shards) == 3
	})
	require.Equal(t, 3, table.RF)
	for i, row := range table.Shards {
		require.ElementsMatch(t, []string{"n0", "n1", "n2"}, row.Replicas, "shard %d", i)
	}
	require.Equal(t, "n0", table.Shards[0].Primary)
	return tc, s
}

// TestDiscoverFormsOneCluster starts three nodes with empty stores.  they
// bootstrap one cluster and the leader creates the shards.  a fourth node
// that starts later joins with no vote and gets no seat.
func TestDiscoverFormsOneCluster(t *testing.T) {
	tc, s := formFresh(t, nil)

	late := tc.startFresh(s, "n3", "raft-n3", nil)
	tc.up(late)
	want := map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
		"n3": false,
	}
	tc.waitMembers(want)
	table := waitTable(t, late.coord, func(table *cluster.Table) bool {
		_, ok := table.Nodes["n3"]
		return ok && len(table.Shards) == 3
	})
	for _, row := range table.Shards {
		require.NotContains(t, row.Replicas, "n3")
	}
	// Raft has the target of three voters, and n3 has no seat.  it does
	// not get a vote.
	time.Sleep(20 * freshInterval)
	require.True(t, mapsEqual(members(t, tc.leader()), want))
}

// TestDiscoverWaitsForTheExpectedCount starts two of three nodes.  they do
// not bootstrap until the third one starts.
func TestDiscoverWaitsForTheExpectedCount(t *testing.T) {
	tc := newTestCluster(t, 0, 0, 0)
	s := &seeds{}
	first := tc.startFresh(s, "n0", "raft-n0", nil)
	second := tc.startFresh(s, "n1", "raft-n1", nil)

	eventually(t, func() bool {
		first.coord.mu.Lock()
		defer first.coord.mu.Unlock()
		return slices.Equal(first.coord.fresh, []string{"n0", "n1"})
	})
	time.Sleep(30 * freshInterval)
	for _, node := range []*testNode{first, second} {
		require.Empty(t, members(t, node), node.id)
		require.Empty(t, node.coord.Leader(), node.id)
	}

	tc.startFresh(s, "n2", "raft-n2", nil)
	tc.waitMembers(map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
	})
	tc.leader()
}

// TestAutoReplace kills a voter that has seats while a spare reports.  the
// leader gives the dead node's seats and its vote to the spare.
func TestAutoReplace(t *testing.T) {
	tc, s := formFresh(t, func(cfg *Config) {
		cfg.ReplaceAfter = 3 * freshTimeout / 2
	})
	spare := tc.startFresh(s, "n3", "raft-n3", nil)
	tc.up(spare)
	tc.waitMembers(map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
		"n3": false,
	})

	lead := tc.leader()
	dead := tc.other(lead, spare)
	keep := tc.other(lead, spare, dead)
	tc.kill(dead)
	tc.leaveInSync(lead, dead.id, lead.id)

	table := waitTable(t, lead.coord, func(table *cluster.Table) bool {
		return table.Removed[dead.id] == spare.id
	})
	require.True(t, table.Nodes[spare.id].Voter)
	for i, row := range table.Shards {
		require.Contains(t, row.Replicas, spare.id, "shard %d", i)
	}
	tc.waitMembers(map[string]bool{
		lead.id:  true,
		keep.id:  true,
		spare.id: true,
	})
}

// TestAutoRemoveNodeWithNoSeat kills a spare that has no seat and speaks
// only the old protocol version.  the leader removes it from the table and
// from Raft, and then raises the protocol version.
func TestAutoRemoveNodeWithNoSeat(t *testing.T) {
	both := cluster.ProtocolRange{
		Min: 1,
		Max: 2,
	}
	tc, s := formFresh(t, func(cfg *Config) {
		cfg.ReplaceAfter = freshTimeout
		cfg.Protocols = both
	})
	spare := tc.startFresh(s, "n3", "raft-n3", nil)
	tc.up(spare)
	tc.waitMembers(map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
		"n3": false,
	})
	lead := tc.leader()
	for _, id := range []string{"n0", "n1", "n2"} {
		tc.propose(lead, cluster.RegisterNode{
			ID:        id,
			Addr:      id,
			BootID:    "boot-" + id,
			Protocols: both,
		})
	}
	table, _ := lead.coord.Table()
	_, ok := cluster.PlanProtocol(table, both.High())
	require.False(t, ok)
	require.Equal(t, 1, table.ActiveProtocol())

	tc.kill(spare)
	table = waitTable(t, lead.coord, func(table *cluster.Table) bool {
		_, ok := table.Nodes[spare.id]
		return !ok
	})
	require.Equal(t, "n0", table.Removed[spare.id])
	tc.waitMembers(map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
	})
	waitTable(t, lead.coord, func(table *cluster.Table) bool {
		return table.ActiveProtocol() == both.High()
	})
}

// TestPlanReplaceCountsFromRegistration checks that a node with no seat
// that registered after this node became the leader is not dead before its
// first report.  the leader's own node and a live node that is not in Raft
// are never removed.
func TestPlanReplaceCountsFromRegistration(t *testing.T) {
	c := newSingle(t)
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	for _, id := range []string{"a", "b", "l", c.cfg.ID} {
		require.NoError(t, c.Propose(ctx, cluster.RegisterNode{
			ID:     id,
			BootID: "boot-" + id,
		}))
	}
	require.NoError(t, c.Propose(ctx, cluster.Init{
		Shards: 1,
		RF:     1,
		Nodes:  []string{"a"},
	}))

	live := func(node string) bool {
		return node == "a" || node == "l"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.leaderSince = time.Now().Add(-time.Hour)
	table := c.table
	now := time.Now()
	require.Empty(t, c.planReplace(table, live, now, nil))
	require.Equal(t, []cluster.ReplaceNode{{
		Old: "b",
		New: "a",
	}}, c.planReplace(table, live, now.Add(defaultReplaceAfter), nil))
}

// TestJoinAtTheAddressOfADeadServer starts a node with a new name at the
// Raft address of a dead voter, as a pod that restarts with its old IP
// does.  the leader removes the dead server and adds the new one.  after the
// new node takes the dead node's seats, it gets a vote because Raft has
// fewer voters than the target.
func TestJoinAtTheAddressOfADeadServer(t *testing.T) {
	tc, s := formFresh(t, nil)
	lead := tc.leader()
	dead := tc.other(lead)
	keep := tc.other(lead, dead)
	tc.kill(dead)
	tc.leaveInSync(lead, dead.id, lead.id)

	next := tc.startFresh(s, "n9", "raft-"+dead.id, nil)
	tc.waitMembers(map[string]bool{
		lead.id: true,
		keep.id: true,
		"n9":    false,
	})
	tc.up(next)
	tc.replace(keep, dead.id, "n9")

	tc.waitMembers(map[string]bool{
		lead.id: true,
		keep.id: true,
		"n9":    true,
	})
	// the dead server was out of Raft when the table replaced it.  the vote
	// comes from the voter target, not from the table.
	table, _ := lead.coord.Table()
	require.False(t, table.Nodes["n9"].Voter)
}

// TestJoinWhileTheLeaderSendsToTheDeadServer starts a node at the Raft
// address of a dead voter and lets the leader reach it before the node can
// resolve a seed.  the node then knows the leader from the messages for the
// dead server.  it must still join under its own name.
func TestJoinWhileTheLeaderSendsToTheDeadServer(t *testing.T) {
	tc, s := formFresh(t, nil)
	lead := tc.leader()
	dead := tc.other(lead)
	keep := tc.other(lead, dead)
	tc.kill(dead)

	var resolve atomic.Bool
	next := tc.startFresh(s, "n9", "raft-"+dead.id, func(cfg *Config) {
		cfg.Resolve = func(ctx context.Context, seed string) ([]string, error) {
			if !resolve.Load() {
				return nil, nil
			}
			return s.resolve(ctx, seed)
		}
	})
	eventually(t, func() bool { return next.coord.Leader() != "" })
	resolve.Store(true)
	tc.waitMembers(map[string]bool{
		lead.id: true,
		keep.id: true,
		"n9":    false,
	})
}

// TestJoinWithHangingSeed checks that a seed that never answers
// DiscoverRequest does not stop a fresh node from joining through the seeds
// that did answer.
func TestJoinWithHangingSeed(t *testing.T) {
	tc, s := formFresh(t, nil)
	ln, err := tc.net.Transport("hang").Listen("hang", func(st cluster.Stream) {
		defer st.Close()
		_, _ = st.Recv()
		// wait until the caller closes the stream on timeout.
		_, _ = st.Recv()
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	s.add("hang")

	tc.startFresh(s, "n3", "raft-n3", func(cfg *Config) {
		cfg.HeartbeatTimeout = 100 * time.Millisecond
	})
	tc.waitMembers(map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
		"n3": false,
	})
}

// TestDiscoverWaitsWhenExistingClusterRejectsJoin checks that fresh nodes
// never bootstrap a second split-brain cluster when an existing InCluster
// peer fails JoinRequest (e.g. during a transient Raft election).
func TestDiscoverWaitsWhenExistingClusterRejectsJoin(t *testing.T) {
	tc := newTestCluster(t, 0, 0, 0)
	s := &seeds{}

	var joins atomic.Int32
	mux := cluster.NewMux()
	mux.Handle(DiscoverRequest{}, func(_ cluster.Message, st cluster.Stream) {
		defer st.Close()
		_ = st.Send(DiscoverReply{
			ID:        "existing",
			RaftAddr:  "raft-existing",
			Addr:      "existing",
			InCluster: true,
		})
	})
	mux.Handle(JoinRequest{}, func(_ cluster.Message, st cluster.Stream) {
		defer st.Close()
		joins.Add(1)
		_ = st.Send(replyOf(unavailable(raft.ErrNotLeader)))
	})
	ln, err := tc.net.Transport("existing").Listen("existing", mux.Accept)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	s.add("existing")

	fresh := []*testNode{
		tc.startFresh(s, "n0", "raft-n0", nil),
		tc.startFresh(s, "n1", "raft-n1", nil),
		tc.startFresh(s, "n2", "raft-n2", nil),
	}

	eventually(t, func() bool { return joins.Load() >= 3 })
	time.Sleep(30 * freshInterval)
	for _, node := range fresh {
		require.Empty(t, members(t, node), node.id)
		require.Empty(t, node.coord.Leader(), node.id)
		node.coord.mu.Lock()
		require.Empty(t, node.coord.fresh, node.id)
		node.coord.mu.Unlock()
	}
}
