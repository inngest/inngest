package raftcoord

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/stretchr/testify/require"
)

// newTransports returns the edit that lets Recover make a new in-memory Raft
// transport at the node's address.  the new transport reaches every live
// node for which reach returns true.  get returns the test cluster when
// Recover runs.
func newTransports(get func() *testCluster, reach func(id string) bool) func(*Config) {
	return func(cfg *Config) {
		id := cfg.ID
		addr := cfg.Peers[0].RaftAddr
		cfg.newRaftTransport = func() (raft.Transport, error) {
			_, trans := raft.NewInmemTransport(raft.ServerAddress(addr))
			for _, node := range get().live() {
				if node.id == id {
					node.trans = trans
					continue
				}
				if reach(node.id) {
					node.trans.Connect(trans.LocalAddr(), trans)
					trans.Connect(node.trans.LocalAddr(), node.trans)
				}
			}
			return trans, nil
		}
	}
}

func reachAll(string) bool { return true }

// isolate cuts the Raft transport of a node from every other live node.  the
// cluster transport still connects them.
func (tc *testCluster) isolate(node *testNode) {
	for _, other := range tc.live() {
		if other != node {
			other.trans.Disconnect(node.trans.LocalAddr())
			node.trans.Disconnect(other.trans.LocalAddr())
		}
	}
}

func recoverNow(t *testing.T, node *testNode, dryRun bool) (RecoverPlan, error) {
	t.Helper()
	return recoverWith(t, node, RecoverOptions{
		DryRun: dryRun,
	})
}

func recoverWith(t *testing.T, node *testNode, opts RecoverOptions) (RecoverPlan, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	return node.coord.Recover(ctx, opts)
}

// killTwo forms a cluster of three fresh nodes, kills n1 and n2, and waits
// until n0 knows no leader.  edit changes the config of every node.
func killTwo(t *testing.T, edit func(*Config)) (*testCluster, *seeds, *testNode) {
	t.Helper()
	var tc *testCluster
	tc, s := formFresh(t, func(cfg *Config) {
		cfg.ReplaceAfter = time.Hour
		newTransports(func() *testCluster { return tc }, reachAll)(cfg)
		if edit != nil {
			edit(cfg)
		}
	})
	survivor := tc.nodes[0]
	waitTable(t, survivor.coord, func(table *cluster.Table) bool {
		return len(table.Shards) == 3 && len(table.Nodes) == 3
	})
	tc.kill(tc.nodes[1])
	tc.kill(tc.nodes[2])
	eventually(t, func() bool { return survivor.coord.Leader() == "" })
	return tc, s, survivor
}

// allMembers is the Raft membership of a cluster of n0, n1 and n2.
var allMembers = map[string]bool{
	"n0": true,
	"n1": true,
	"n2": true,
}

// TestRecoverAfterLosingTwoVoters kills two of three voters.  the survivor
// knows no leader and the operator confirms which voters stopped.  a dry
// run changes nothing.  Recover makes the survivor the only voter and
// the primary of every shard.  two fresh nodes at the Raft addresses of the
// dead ones join, take the seats with no wait, and Raft gets three voters
// again.
func TestRecoverAfterLosingTwoVoters(t *testing.T) {
	tc, s, survivor := killTwo(t, nil)
	dead := []*testNode{
		tc.nodes[1],
		tc.nodes[2],
	}

	before, _ := survivor.coord.Table()
	opts := RecoverOptions{
		DryRun:    true,
		ForceDead: []string{"n1", "n2"},
	}
	plan, err := recoverWith(t, survivor, opts)
	require.NoError(t, err)
	require.Equal(t, RecoverPlan{
		Node: "n0",
		Shards: []RecoverShard{
			{
				Shard:   0,
				Primary: before.Shards[0].Primary,
			},
			{
				Shard:   1,
				Primary: before.Shards[1].Primary,
			},
			{
				Shard:   2,
				Primary: before.Shards[2].Primary,
			},
		},
		Nodes: []RecoverNode{
			{
				ID:    "n1",
				Addr:  "n1",
				Voter: true,
				Proof: ProofForced,
			},
			{
				ID:    "n2",
				Addr:  "n2",
				Voter: true,
				Proof: ProofForced,
			},
		},
		Removed: []string{
			"n1",
			"n2",
		},
	}, plan)
	after, _ := survivor.coord.Table()
	require.Same(t, before, after, "a dry run does not change the table")
	require.Equal(t, allMembers, members(t, survivor), "a dry run does not change Raft")

	opts.DryRun = false
	plan, err = recoverWith(t, survivor, opts)
	require.NoError(t, err)
	require.Equal(t, RecoverDone, plan.Stage)
	table := waitTable(t, survivor.coord, func(table *cluster.Table) bool {
		return table.Removed["n1"] == "n0" && table.Removed["n2"] == "n0"
	})
	for i, row := range table.Shards {
		require.Equal(t, "n0", row.Primary, "shard %d", i)
		require.Equal(t, []string{"n0"}, row.InSync, "shard %d", i)
	}
	require.Equal(t, map[string]bool{
		"n0": true,
	}, members(t, survivor))

	for i, node := range dead {
		next := tc.startFresh(s, []string{"n3", "n4"}[i], "raft-"+node.id, nil)
		tc.up(next)
	}
	tc.waitMembers(map[string]bool{
		"n0": true,
		"n3": true,
		"n4": true,
	})
	table = waitTable(t, survivor.coord, func(table *cluster.Table) bool {
		return table.Removed["n1"] == "n3" && table.Removed["n2"] == "n4"
	})
	for i, row := range table.Shards {
		require.ElementsMatch(t, []string{"n0", "n3", "n4"}, row.Replicas, "shard %d", i)
	}
}

// TestRecoverRefusedWhileThisNodeKnowsALeader checks that a node of a
// healthy cluster refuses, and that nothing changes.
func TestRecoverRefusedWhileThisNodeKnowsALeader(t *testing.T) {
	tc, _ := formFresh(t, nil)
	lead := tc.leader()
	for _, node := range []*testNode{lead, tc.other(lead)} {
		_, err := recoverNow(t, node, false)
		require.ErrorIs(t, err, cluster.ErrRejected, node.id)
		require.ErrorContains(t, err, "knows the Raft leader")
	}
	tc.waitMembers(map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
	})
	table, _ := lead.coord.Table()
	require.Empty(t, table.Removed)
}

// TestRecoverRefusedWhileAReachableMemberKnowsALeader cuts the Raft
// transport of one follower.  it knows no leader, but the two other nodes
// still have one and answer on the cluster transport.
func TestRecoverRefusedWhileAReachableMemberKnowsALeader(t *testing.T) {
	var tc *testCluster
	tc, _ = formFresh(t, func(cfg *Config) {
		newTransports(func() *testCluster { return tc }, reachAll)(cfg)
	})
	lead := tc.leader()
	cut := tc.other(lead)
	tc.isolate(cut)
	eventually(t, func() bool { return cut.coord.Leader() == "" })

	_, err := recoverNow(t, cut, true)
	require.ErrorIs(t, err, cluster.ErrRejected)
	require.ErrorContains(t, err, "knows the Raft leader \""+lead.id+"\"")
	_, err = recoverNow(t, cut, false)
	require.ErrorIs(t, err, cluster.ErrRejected)
	require.Equal(t, map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
	}, members(t, cut))
	table, _ := lead.coord.Table()
	require.Empty(t, table.Removed)
}

// TestRecoverRetiresVotersThatAnswer cuts the Raft transport of every node,
// so none knows a leader while all of them answer on the cluster transport.
// n1 runs a cluster.Node.  a dry run retires no one.  Recover sends a
// RetireRequest to n1 and n2 before Raft changes.  their Raft stops, the
// node of n1 reports Removed, and a later report gets ErrRemoved.
func TestRecoverRetiresVotersThatAnswer(t *testing.T) {
	var tc *testCluster
	tc, _ = formFresh(t, func(cfg *Config) {
		newTransports(func() *testCluster { return tc }, func(string) bool { return false })(cfg)
	})
	survivor := tc.nodes[0]
	node1, err := cluster.NewNode(cluster.Config{
		Name:              "n1",
		Transport:         tc.net.Transport("n1"),
		Coordinator:       tc.nodes[1].coord,
		Mux:               cluster.NewMux(),
		HeartbeatInterval: freshInterval,
		DialBackoff:       5 * time.Millisecond,
		Logger:            logger.VoidLogger(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = node1.Close() })
	for _, node := range tc.nodes {
		waitTable(t, node.coord, func(table *cluster.Table) bool {
			return len(table.Shards) == 3 && table.Nodes["n1"].BootID != "boot-n1"
		})
	}
	for _, node := range tc.nodes {
		tc.isolate(node)
	}
	for _, node := range tc.nodes {
		eventually(t, func() bool { return node.coord.Leader() == "" })
	}

	plan, err := recoverNow(t, survivor, true)
	require.NoError(t, err)
	require.Equal(t, []RecoverNode{
		{
			ID:    "n1",
			Addr:  "n1",
			Voter: true,
			Proof: ProofFence,
		},
		{
			ID:    "n2",
			Addr:  "n2",
			Voter: true,
			Proof: ProofFence,
		},
	}, plan.Nodes)
	require.False(t, node1.Removed(), "a dry run retires no one")
	require.NotEqual(t, raft.Shutdown, tc.nodes[2].coord.raft().State())

	plan, err = recoverNow(t, survivor, false)
	require.NoError(t, err)
	require.Equal(t, RecoverDone, plan.Stage)
	for _, v := range plan.Nodes {
		require.Equal(t, ProofFenced, v.Proof, v.ID)
	}
	eventually(t, node1.Removed)
	for _, node := range tc.nodes[1:] {
		require.Equal(t, raft.Shutdown, node.coord.raft().State(), node.id)
		eventually(t, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := node.coord.Report(ctx, cluster.Report{
				Node:   node.id,
				BootID: "boot-" + node.id,
			})
			return errors.Is(err, cluster.ErrRemoved)
		})
	}
}

func TestRecoverConcurrentAttemptsDoNotRetireBothTargets(t *testing.T) {
	var tc *testCluster
	tc, _ = formFresh(t, func(cfg *Config) {
		newTransports(func() *testCluster { return tc }, func(string) bool { return false })(cfg)
	})
	for _, node := range tc.nodes {
		waitTable(t, node.coord, func(table *cluster.Table) bool {
			return len(table.Shards) == 3
		})
	}
	for _, node := range tc.nodes {
		tc.isolate(node)
	}
	for _, node := range tc.nodes {
		eventually(t, func() bool { return node.coord.Leader() == "" })
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	targets := tc.nodes[:2]
	checked := make(chan struct{}, len(targets))
	proceed := make(chan struct{})
	results := make(chan error, len(targets))
	for _, target := range targets {
		go func() {
			first := true
			_, err := target.coord.Recover(ctx, RecoverOptions{
				Local: func(*cluster.Table) error {
					if first {
						first = false
						checked <- struct{}{}
						select {
						case <-proceed:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return nil
				},
			})
			results <- err
		}()
	}
	for range targets {
		select {
		case <-checked:
		case <-ctx.Done():
			t.Fatal("both recoveries must reach the local check")
		}
	}
	close(proceed)
	for range targets {
		if err := <-results; err != nil {
			require.ErrorContains(t, err, "the node is busy with a Raft operation")
		}
	}
	require.False(t, targets[0].coord.raft().State() == raft.Shutdown && targets[1].coord.raft().State() == raft.Shutdown)
}

// TestRecoverRefusedWhileAnUnreachableMajorityHasALeader cuts n0 from n1 and
// n2 on both transports.  n1 and n2 keep a leader.  n0 has no proof that
// they stopped, so it refuses and Raft does not change.  with both in
// ForceDead a dry run passes.  when the cluster transport comes back, n0
// sees their leader and refuses also with ForceDead.
func TestRecoverRefusedWhileAnUnreachableMajorityHasALeader(t *testing.T) {
	var tc *testCluster
	tc, _ = formFresh(t, func(cfg *Config) {
		newTransports(func() *testCluster { return tc }, reachAll)(cfg)
	})
	survivor := tc.nodes[0]
	tc.isolate(survivor)
	tc.net.Isolate(survivor.id)
	eventually(t, func() bool { return survivor.coord.Leader() == "" })
	eventually(t, func() bool {
		id := tc.nodes[1].coord.Leader()
		return id != "" && id != survivor.id
	})

	for _, dryRun := range []bool{true, false} {
		plan, err := recoverNow(t, survivor, dryRun)
		require.ErrorIs(t, err, cluster.ErrRejected)
		require.ErrorContains(t, err, "no proof that the nodes n1, n2 stopped")
		require.Equal(t, RecoverUnchanged, plan.Stage)
		for _, v := range plan.Nodes {
			require.Empty(t, v.Proof, v.ID)
			require.Contains(t, v.Blocker, "does not answer", v.ID)
		}
	}
	require.Equal(t, allMembers, members(t, survivor))

	forced := RecoverOptions{
		DryRun: true,
		ForceDead: []string{
			"n1",
			"n2",
		},
	}
	plan, err := recoverWith(t, survivor, forced)
	require.NoError(t, err)
	for _, v := range plan.Nodes {
		require.Equal(t, ProofForced, v.Proof, v.ID)
	}

	tc.net.Rejoin(survivor.id)
	forced.DryRun = false
	_, err = recoverWith(t, survivor, forced)
	require.ErrorIs(t, err, cluster.ErrRejected)
	require.ErrorContains(t, err, "knows the Raft leader")
	require.Equal(t, allMembers, members(t, survivor))
}

// closedTCP sends dials to a TCP port where nothing listens once on is set.
type closedTCP struct {
	cluster.Transport
	port string
	on   *atomic.Bool
}

func (c closedTCP) Dial(ctx context.Context, addr string) (cluster.Stream, error) {
	if c.on.Load() {
		return tcp.New().Dial(ctx, c.port)
	}
	return c.Transport.Dial(ctx, addr)
}

func TestRecoverRefusedWhenClusterPortsRejectConnections(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().String()
	require.NoError(t, ln.Close())
	var on atomic.Bool
	var tc *testCluster
	tc, _ = formFresh(t, func(cfg *Config) {
		newTransports(func() *testCluster { return tc }, reachAll)(cfg)
		if cfg.ID == "n0" {
			cfg.Transport = closedTCP{
				Transport: cfg.Transport,
				port:      port,
				on:        &on,
			}
		}
	})
	survivor := tc.nodes[0]
	waitTable(t, survivor.coord, func(table *cluster.Table) bool {
		return len(table.Shards) == 3
	})
	tc.isolate(survivor)
	on.Store(true)
	eventually(t, func() bool { return survivor.coord.Leader() == "" })
	eventually(t, func() bool {
		id := tc.nodes[1].coord.Leader()
		return id != "" && id == tc.nodes[2].coord.Leader()
	})
	for _, dryRun := range []bool{true, false} {
		plan, err := recoverNow(t, survivor, dryRun)
		require.ErrorIs(t, err, cluster.ErrRejected)
		require.ErrorContains(t, err, "--force-dead")
		require.Equal(t, RecoverUnchanged, plan.Stage)
		require.Len(t, plan.Nodes, 2)
		for _, voter := range plan.Nodes {
			require.Empty(t, voter.Proof)
			require.Contains(t, voter.Blocker, "connection refused")
		}
	}
	require.Equal(t, allMembers, members(t, survivor))
}

func TestRecoverRequiresConfirmationForReusedAddress(t *testing.T) {
	tc, _, survivor := killTwo(t, nil)
	mux := cluster.NewMux()
	mux.Handle(DiscoverRequest{}, func(_ cluster.Message, s cluster.Stream) {
		defer s.Close()
		_ = s.Send(DiscoverReply{
			ID: "n9",
		})
	})
	// the new process at the address of n1 has another ID.
	listener, err := tc.net.Transport("n1").Listen("n1", mux.Accept)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	plan, err := recoverWith(t, survivor, RecoverOptions{ForceDead: []string{"n2"}})
	require.ErrorIs(t, err, cluster.ErrRejected)
	require.Equal(t, RecoverUnchanged, plan.Stage)
	require.Equal(t, RecoverNode{
		ID:      "n1",
		Addr:    "n1",
		Voter:   true,
		Blocker: `node "n9" answers at its address`,
	}, plan.Nodes[0])
	require.Equal(t, allMembers, members(t, survivor))

	plan, err = recoverWith(t, survivor, RecoverOptions{ForceDead: []string{"n1", "n2"}})
	require.NoError(t, err)
	require.Equal(t, RecoverDone, plan.Stage)
	for _, voter := range plan.Nodes {
		require.Equal(t, ProofForced, voter.Proof)
	}
}

// TestRecoverRefusedForAPendingShrink writes a ShrinkInSync of n0 into the
// Raft log of n0 that Raft has not applied.  RecoverCluster replays it, and
// n0 is then out of sync on that shard.  the dry run and Recover refuse, and
// Raft does not change.
func TestRecoverRefusedForAPendingShrink(t *testing.T) {
	_, _, survivor := killTwo(t, nil)
	table, _ := survivor.coord.Table()
	shard := slices.IndexFunc(table.Shards, func(row cluster.ShardRow) bool { return row.Primary != "n0" })
	require.GreaterOrEqual(t, shard, 0)
	require.Contains(t, table.Shards[shard].InSync, "n0")
	data, err := cluster.EncodeCommand(cluster.ShrinkInSync{
		Shard: shard,
		Epoch: table.Shards[shard].Epoch,
		Node:  "n0",
	})
	require.NoError(t, err)
	logs := survivor.coord.logs
	last, err := logs.LastIndex()
	require.NoError(t, err)
	var prev raft.Log
	require.NoError(t, logs.GetLog(last, &prev))
	require.NoError(t, logs.StoreLog(&raft.Log{
		Index: last + 1,
		Term:  prev.Term,
		Type:  raft.LogCommand,
		Data:  data,
	}))

	for _, dryRun := range []bool{true, false} {
		plan, err := recoverNow(t, survivor, dryRun)
		require.ErrorIs(t, err, cluster.ErrRejected)
		require.ErrorContains(t, err, fmt.Sprintf("not in sync on shards %d", shard))
		require.Equal(t, RecoverUnchanged, plan.Stage)
	}
	require.Equal(t, allMembers, members(t, survivor))
}

// TestRecoverWithACancelledContext changes nothing.
func TestRecoverWithACancelledContext(t *testing.T) {
	_, _, survivor := killTwo(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	plan, err := survivor.coord.Recover(ctx, RecoverOptions{ForceDead: []string{"n1", "n2"}})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, RecoverUnchanged, plan.Stage)
	require.Equal(t, allMembers, members(t, survivor))
	table, _ := survivor.coord.Table()
	require.Empty(t, table.Removed)
}

// TestRecoverRetryAfterRaftRestarted fails the first recovery after Raft
// restarted.  the plan says so, and Raft has n0 alone while the table did
// not change.  a retry knows its own leader, skips the Raft change and
// applies the table command.  n1 and n2 are still in the table with no
// vote, so the retry needs the same --force-dead.
func TestRecoverRetryAfterRaftRestarted(t *testing.T) {
	var failed atomic.Bool
	_, _, survivor := killTwo(t, func(cfg *Config) {
		cfg.beforeRecoverCommand = func() error {
			if failed.CompareAndSwap(false, true) {
				return errors.New("test failure")
			}
			return nil
		}
	})
	plan, err := recoverWith(t, survivor, RecoverOptions{ForceDead: []string{"n1", "n2"}})
	require.ErrorContains(t, err, "test failure")
	require.Equal(t, RecoverRaftRestarted, plan.Stage)
	require.Equal(t, map[string]bool{
		"n0": true,
	}, members(t, survivor))
	table, _ := survivor.coord.Table()
	require.Empty(t, table.Removed)
	eventually(t, func() bool { return survivor.coord.Leader() == "n0" })

	_, err = recoverNow(t, survivor, true)
	require.ErrorContains(t, err, "no proof that the nodes n1, n2 stopped")

	plan, err = recoverWith(t, survivor, RecoverOptions{
		DryRun:    true,
		ForceDead: []string{"n1", "n2"},
	})
	require.NoError(t, err)
	require.Equal(t, RecoverRaftRestarted, plan.Stage)
	require.Equal(t, []RecoverNode{
		{
			ID:    "n1",
			Addr:  "n1",
			Proof: ProofForced,
		},
		{
			ID:    "n2",
			Addr:  "n2",
			Proof: ProofForced,
		},
	}, plan.Nodes)

	plan, err = recoverWith(t, survivor, RecoverOptions{ForceDead: []string{"n1", "n2"}})
	require.NoError(t, err)
	require.Equal(t, RecoverDone, plan.Stage)
	waitTable(t, survivor.coord, func(table *cluster.Table) bool {
		return table.Removed["n1"] == "n0" && table.Removed["n2"] == "n0"
	})
}

// TestRecoverRefusedByTheLocalCheck checks that an error from
// RecoverOptions.Local refuses the dry run and the recovery.
func TestRecoverRefusedByTheLocalCheck(t *testing.T) {
	_, _, survivor := killTwo(t, nil)
	var got []*cluster.Table
	for _, dryRun := range []bool{true, false} {
		plan, err := recoverWith(t, survivor, RecoverOptions{
			DryRun: dryRun,
			Local: func(table *cluster.Table) error {
				got = append(got, table)
				return fmt.Errorf("%w: shard 1 is broken", cluster.ErrRejected)
			},
		})
		require.ErrorContains(t, err, "shard 1 is broken")
		require.Equal(t, RecoverUnchanged, plan.Stage)
	}
	require.Len(t, got, 2)
	require.Len(t, got[0].Shards, 3)
	require.Equal(t, allMembers, members(t, survivor))
}

// TestProposeRefusesRecover sends a Recover through Propose on the leader
// and on a follower, and as a ProposeRequest on the cluster transport.  each
// one is refused and the table does not change.
func TestProposeRefusesRecover(t *testing.T) {
	tc, _ := formFresh(t, nil)
	lead := tc.leader()
	follower := tc.other(lead)
	cmd := cluster.Recover{
		Node: follower.id,
	}
	for _, node := range []*testNode{lead, follower} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := node.coord.Propose(ctx, cmd)
		cancel()
		require.ErrorIs(t, err, cluster.ErrRejected, node.id)
	}
	data, err := cluster.EncodeCommand(cmd)
	require.NoError(t, err)
	for _, req := range []ProposeRequest{
		{
			Command: data,
		},
		{
			Command: data,
			Relay:   true,
		},
	} {
		to := lead.id
		if req.Relay {
			to = follower.id
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := lead.coord.send(ctx, to, req)
		cancel()
		require.ErrorIs(t, err, cluster.ErrRejected, to)
	}
	table, _ := lead.coord.Table()
	require.Empty(t, table.Removed)
}

// cutRaft cuts the Raft transport of every node and waits until no node
// knows a leader.  the cluster transport still connects them.
func (tc *testCluster) cutRaft() {
	tc.t.Helper()
	for _, node := range tc.live() {
		tc.isolate(node)
	}
	for _, node := range tc.live() {
		eventually(tc.t, func() bool { return node.coord.Leader() == "" })
	}
}

// lateRetire keeps every RetireRequest that its transport sends while on is
// set, as a network that delays the request.  each send fails when release
// is closed, and the recovery that sent it ends.
type lateRetire struct {
	on      atomic.Bool
	sent    chan RetireRequest
	release chan struct{}
}

func newLateRetire() *lateRetire {
	return &lateRetire{
		sent:    make(chan RetireRequest, 8),
		release: make(chan struct{}),
	}
}

func (l *lateRetire) wrap(tr cluster.Transport) cluster.Transport {
	return lateTransport{
		Transport: tr,
		l:         l,
	}
}

type lateTransport struct {
	cluster.Transport
	l *lateRetire
}

func (t lateTransport) Dial(ctx context.Context, addr string) (cluster.Stream, error) {
	s, err := t.Transport.Dial(ctx, addr)
	if err != nil || !t.l.on.Load() {
		return s, err
	}
	return lateStream{
		Stream: s,
		l:      t.l,
	}, nil
}

type lateStream struct {
	cluster.Stream
	l *lateRetire
}

func (s lateStream) Send(m cluster.Message) error {
	req, ok := m.(RetireRequest)
	if !ok {
		return s.Stream.Send(m)
	}
	s.l.sent <- req
	<-s.l.release
	return errors.New("the network delays the request")
}

// next returns the next RetireRequest that the transport kept.
func (l *lateRetire) next(t *testing.T) RetireRequest {
	t.Helper()
	select {
	case req := <-l.sent:
		return req
	case <-time.After(waitFor):
		t.Fatal("no RetireRequest was sent")
		return RetireRequest{}
	}
}

// retireVia sends req from node to the node that req names.
func retireVia(node *testNode, req RetireRequest) error {
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	return node.coord.send(ctx, req.ID, req)
}

// requireRunning checks that the node did not retire.
func requireRunning(t *testing.T, node *testNode) {
	t.Helper()
	require.NotEqual(t, raft.Shutdown, node.coord.raft().State(), node.id)
	table, _ := node.coord.Table()
	require.NotContains(t, table.Removed, node.id)
	_, err := node.coord.stable.Get([]byte(retiredKey))
	require.Error(t, err, "node %s has no retired marker", node.id)
}

// TestRetireRequestNeedsItsAttempt delays the RetireRequest of a recovery on
// n0 to n1.  while the attempt runs, a request with another attempt ID is
// refused.  the delayed request is refused after the attempt ended, and also
// a request with no attempt.  n1 keeps running in each case.
func TestRetireRequestNeedsItsAttempt(t *testing.T) {
	late := newLateRetire()
	var tc *testCluster
	tc, _ = formFresh(t, func(cfg *Config) {
		newTransports(func() *testCluster { return tc }, func(string) bool { return false })(cfg)
		if cfg.ID == "n0" {
			cfg.Transport = late.wrap(cfg.Transport)
		}
	})
	survivor, target, sender := tc.nodes[0], tc.nodes[1], tc.nodes[2]
	tc.cutRaft()

	late.on.Store(true)
	done := make(chan error, 1)
	go func() {
		_, err := survivor.coord.Recover(context.Background(), RecoverOptions{})
		done <- err
	}()
	req := late.next(t)
	require.Equal(t, RetireRequest{
		ID:      "n1",
		By:      "n0",
		Addr:    "n0",
		Attempt: req.Attempt,
	}, req)
	require.NotEmpty(t, req.Attempt)

	wrong := req
	wrong.Attempt = "another"
	err := retireVia(sender, wrong)
	require.ErrorIs(t, err, cluster.ErrRejected)
	require.ErrorContains(t, err, `node "n0" runs no recovery attempt "another"`)
	requireRunning(t, target)

	close(late.release)
	err = <-done
	require.ErrorIs(t, err, cluster.ErrRejected)
	require.ErrorContains(t, err, `node "n1" did not retire`)
	require.Equal(t, allMembers, members(t, survivor))

	for _, r := range []RetireRequest{
		req,
		{
			ID:   "n1",
			By:   "n0",
			Addr: "n0",
		},
	} {
		err = retireVia(sender, r)
		require.ErrorIs(t, err, cluster.ErrRejected)
		require.ErrorContains(t, err, "runs no recovery attempt")
		requireRunning(t, target)
	}
}

// TestLateRetireRequestsOfTwoRecoveries runs a recovery on n0 and one on n1
// at the same time.  the network delays the RetireRequest of each until both
// recoveries ended.  then both requests arrive, and both nodes refuse them.
func TestLateRetireRequestsOfTwoRecoveries(t *testing.T) {
	late := newLateRetire()
	var tc *testCluster
	tc, _ = formFresh(t, func(cfg *Config) {
		newTransports(func() *testCluster { return tc }, func(string) bool { return false })(cfg)
		if cfg.ID != "n2" {
			cfg.Transport = late.wrap(cfg.Transport)
		}
	})
	targets := tc.nodes[:2]
	tc.cutRaft()

	late.on.Store(true)
	done := make(chan error, len(targets))
	for _, node := range targets {
		go func() {
			_, err := node.coord.Recover(context.Background(), RecoverOptions{})
			done <- err
		}()
	}
	reqs := []RetireRequest{
		late.next(t),
		late.next(t),
	}
	close(late.release)
	for range targets {
		require.ErrorIs(t, <-done, cluster.ErrRejected)
	}

	for _, req := range reqs {
		err := retireVia(tc.nodes[2], req)
		require.ErrorIs(t, err, cluster.ErrRejected, req.ID)
		require.ErrorContains(t, err, "runs no recovery attempt", req.ID)
	}
	for _, node := range targets {
		requireRunning(t, node)
		require.Equal(t, allMembers, members(t, node))
	}
}

// TestRetiredNodeCannotStartOnItsStore keeps the Raft store of n1 on disk.
// a recovery on n0 retires n1.  n1 then cannot start again on that store
// under its own name.  a node under a new name with an empty store starts
// and joins n0.
func TestRetiredNodeCannotStartOnItsStore(t *testing.T) {
	dir := t.TempDir()
	var tc *testCluster
	tc, s := formFresh(t, func(cfg *Config) {
		newTransports(func() *testCluster { return tc }, func(string) bool { return false })(cfg)
		if cfg.ID == "n1" {
			cfg.InMemory = false
			cfg.DataDir = dir
		}
	})
	survivor, retired := tc.nodes[0], tc.nodes[1]
	tc.cutRaft()
	plan, err := recoverNow(t, survivor, false)
	require.NoError(t, err)
	require.Equal(t, RecoverDone, plan.Stage)

	cfg := retired.coord.cfg
	tc.kill(retired)
	tc.kill(tc.nodes[2])
	cfg.Mux = cluster.NewMux()
	_, cfg.RaftTransport = raft.NewInmemTransport("raft-n1")
	_, err = New(cfg)
	require.ErrorContains(t, err, `node "n1" was retired by the recovery on node "n0".  start it under a new name with an empty store`)

	tc.startFresh(s, "n5", "raft-n5", func(cfg *Config) {
		cfg.InMemory = false
		cfg.DataDir = t.TempDir()
	})
	tc.waitMembers(map[string]bool{
		"n0": true,
		"n5": false,
	})
}

// nonVoterPrimary forms a cluster of the voters n0, n1 and n2 and of n3,
// which joins with no vote.  every node runs a cluster.Node.  the table has
// four shards with four replicas, and n3 is the open primary of shard 3.
// then no node knows a Raft leader.
func nonVoterPrimary(t *testing.T) (*testCluster, map[string]*cluster.Node) {
	t.Helper()
	tc := newTestCluster(t, 0, 0, 0)
	s := &seeds{}
	for _, id := range []string{"n0", "n1", "n2", "n3"} {
		tc.startFresh(s, id, "raft-"+id, func(cfg *Config) {
			cfg.Shards = 0
			cfg.ReplaceAfter = time.Hour
			newTransports(func() *testCluster { return tc }, func(string) bool { return false })(cfg)
		})
		if id == "n2" {
			tc.waitMembers(map[string]bool{
				"n0": true,
				"n1": true,
				"n2": true,
			})
		}
	}
	nodes := map[string]*cluster.Node{}
	for _, tn := range tc.nodes {
		n, err := cluster.NewNode(cluster.Config{
			Name:              tn.id,
			Transport:         tc.net.Transport(tn.id),
			Coordinator:       tn.coord,
			Mux:               tn.coord.cfg.Mux,
			AckTimeout:        5 * time.Second,
			FenceTimeout:      300 * time.Millisecond,
			HeartbeatInterval: freshInterval,
			DialBackoff:       5 * time.Millisecond,
			Logger:            logger.VoidLogger(),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = n.Close() })
		nodes[tn.id] = n
	}
	tc.waitMembers(map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
		"n3": false,
	})
	for _, tn := range tc.nodes {
		waitTable(t, tn.coord, func(table *cluster.Table) bool {
			return len(table.Nodes) == 4
		})
	}
	tc.propose(tc.nodes[0], cluster.Init{
		Shards: 4,
		RF:     4,
		Nodes: []string{
			"n0",
			"n1",
			"n2",
			"n3",
		},
	})
	// a new primary takes a peer that does not answer its Fence out of the
	// in-sync set.  the peer comes back after its state transfer.  the long
	// AckTimeout keeps a slow follower in the set after that.
	for i, tn := range tc.nodes {
		eventually(t, func() bool { return slices.Equal(openShards(nodes[tn.id]), []int{i}) })
	}
	full := func(table *cluster.Table) bool {
		for _, row := range table.Shards {
			if len(row.InSync) != 4 {
				return false
			}
		}
		return true
	}
	want := waitTable(t, tc.leader().coord, full)
	waitTable(t, tc.nodes[0].coord, func(table *cluster.Table) bool {
		return table.Version >= want.Version && full(table)
	})
	tc.cutRaft()
	table, _ := tc.nodes[0].coord.Table()
	_, err := cluster.PlanRecover(table, "n0")
	require.NoError(t, err)
	return tc, nodes
}

// openShards returns the shards where the node is the open primary.
func openShards(n *cluster.Node) []int {
	var out []int
	for _, r := range n.Status().Replicas {
		if r.Open {
			out = append(out, r.Shard)
		}
	}
	return out
}

// TestRecoverNeedsProofForANonVoter cuts n3, the primary of shard 3 with no
// vote, from every node.  the recovery on n0 has no proof that n3 stopped
// and refuses.  with n3 in ForceDead it retires n1 and n2 and recovers.
func TestRecoverNeedsProofForANonVoter(t *testing.T) {
	tc, nodes := nonVoterPrimary(t)
	survivor := tc.nodes[0]
	tc.net.Isolate("n3")
	for _, dryRun := range []bool{true, false} {
		plan, err := recoverNow(t, survivor, dryRun)
		require.ErrorIs(t, err, cluster.ErrRejected)
		require.ErrorContains(t, err, "no proof that the nodes n3 stopped")
		require.Equal(t, RecoverUnchanged, plan.Stage)
		require.Len(t, plan.Nodes, 3)
		n3 := plan.Nodes[2]
		require.Equal(t, "n3", n3.ID)
		require.False(t, n3.Voter)
		require.Empty(t, n3.Proof)
		require.Contains(t, n3.Blocker, "does not answer")
	}
	require.False(t, nodes["n1"].Removed(), "a refusal retires no one")

	plan, err := recoverWith(t, survivor, RecoverOptions{ForceDead: []string{"n3"}})
	require.NoError(t, err)
	require.Equal(t, RecoverDone, plan.Stage)
	require.Equal(t, []RecoverNode{
		{
			ID:    "n1",
			Addr:  "n1",
			Voter: true,
			Proof: ProofFenced,
		},
		{
			ID:    "n2",
			Addr:  "n2",
			Voter: true,
			Proof: ProofFenced,
		},
		{
			ID:    "n3",
			Addr:  "n3",
			Proof: ProofForced,
		},
	}, plan.Nodes)
}

// TestRecoverFencesANonVoter recovers on n0 while n3, the primary of shard 3
// with no vote, answers.  the recovery retires n3 like a voter.  the node of
// n3 closes and is no longer open as the primary, and n0 opens shard 3.
func TestRecoverFencesANonVoter(t *testing.T) {
	tc, nodes := nonVoterPrimary(t)
	survivor := tc.nodes[0]
	plan, err := recoverNow(t, survivor, true)
	require.NoError(t, err)
	require.Equal(t, RecoverNode{
		ID:    "n3",
		Addr:  "n3",
		Proof: ProofFence,
	}, plan.Nodes[2])
	require.Equal(t, []int{3}, openShards(nodes["n3"]), "a dry run retires no one")

	plan, err = recoverNow(t, survivor, false)
	require.NoError(t, err)
	require.Equal(t, RecoverDone, plan.Stage)
	require.Equal(t, ProofFenced, plan.Nodes[2].Proof)
	require.Equal(t, raft.Shutdown, tc.nodes[3].coord.raft().State())
	eventually(t, nodes["n3"].Removed)
	eventually(t, func() bool { return len(openShards(nodes["n3"])) == 0 })
	eventually(t, func() bool { return slices.Equal(openShards(nodes["n0"]), []int{0, 1, 2, 3}) })
}

// TestRecoverWithHigherProtocolVersion runs Recover (both dry-run and real)
// on a cluster whose log and snapshot contain SetProtocol{Version: 2}.
func TestRecoverWithHigherProtocolVersion(t *testing.T) {
	both := cluster.ProtocolRange{Min: 1, Max: 2}
	var tc *testCluster
	tc, _ = formFresh(t, func(cfg *Config) {
		cfg.ReplaceAfter = time.Hour
		cfg.Protocols = both
		newTransports(func() *testCluster { return tc }, reachAll)(cfg)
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
	survivor := tc.nodes[0]
	waitTable(t, survivor.coord, func(table *cluster.Table) bool {
		return table.ActiveProtocol() == 2
	})
	require.NoError(t, survivor.coord.raft().Snapshot().Error())
	tc.kill(tc.nodes[1])
	tc.kill(tc.nodes[2])
	eventually(t, func() bool { return survivor.coord.Leader() == "" })

	opts := RecoverOptions{
		DryRun:    true,
		ForceDead: []string{"n1", "n2"},
	}
	plan, err := recoverWith(t, survivor, opts)
	require.NoError(t, err)
	require.Equal(t, RecoverUnchanged, plan.Stage)

	opts.DryRun = false
	plan, err = recoverWith(t, survivor, opts)
	require.NoError(t, err)
	require.Equal(t, RecoverDone, plan.Stage)
	table, _ := survivor.coord.Table()
	require.Equal(t, 2, table.ActiveProtocol())
}

// TestRecoverWithCorruptLogEntry verifies that Recover (both dry-run and real)
// returns an error instead of panicking when the Raft log contains an
// undecodable or unsupported command.
func TestRecoverWithCorruptLogEntry(t *testing.T) {
	_, _, survivor := killTwo(t, nil)

	last, err := survivor.coord.logs.LastIndex()
	require.NoError(t, err)
	var prev raft.Log
	require.NoError(t, survivor.coord.logs.GetLog(last, &prev))
	require.NoError(t, survivor.coord.logs.StoreLog(&raft.Log{
		Index: last + 1,
		Term:  prev.Term,
		Type:  raft.LogCommand,
		Data:  []byte(`{"type":"split_shard","cmd":{"Shard":1}}`),
	}))

	for _, dryRun := range []bool{true, false} {
		plan, err := recoverWith(t, survivor, RecoverOptions{
			DryRun:    dryRun,
			ForceDead: []string{"n1", "n2"},
		})
		require.Error(t, err, "dryRun=%v", dryRun)
		require.ErrorContains(t, err, "Raft log entry", "dryRun=%v", dryRun)
		require.Equal(t, RecoverUnchanged, plan.Stage, "dryRun=%v", dryRun)
	}
}

// TestRetireAlreadyInTableRemoved verifies that a node already present in
// table.Removed (for example from ReplaceNode before quorum loss) still shuts
// down Raft and writes retiredKey when RetireRequest arrives.
func TestRetireAlreadyInTableRemoved(t *testing.T) {
	var tc *testCluster
	tc, _ = formFresh(t, func(cfg *Config) {
		cfg.ReplaceAfter = time.Hour
		newTransports(func() *testCluster { return tc }, reachAll)(cfg)
	})
	survivor, target := tc.nodes[0], tc.nodes[1]
	waitTable(t, survivor.coord, func(table *cluster.Table) bool {
		return len(table.Shards) == 3 && len(table.Nodes) == 3
	})
	tc.cutRaft()

	// Simulate target already having itself in table.Removed (e.g. from
	// ReplaceNode before quorum was lost), while Raft is still running and
	// retiredKey has not been written.
	target.coord.mu.Lock()
	next := target.coord.table.Clone()
	if next.Removed == nil {
		next.Removed = map[string]string{}
	}
	next.Removed[target.id] = "n3"
	(*fsm)(target.coord).publish(next)
	target.coord.mu.Unlock()

	require.NotEqual(t, raft.Shutdown, target.coord.raft().State())
	_, err := target.coord.stable.Get([]byte(retiredKey))
	require.Error(t, err)

	plan, err := recoverNow(t, survivor, false)
	require.NoError(t, err)
	require.Equal(t, RecoverDone, plan.Stage)
	require.Equal(t, raft.Shutdown, target.coord.raft().State())
	require.Error(t, target.coord.ctx.Err())
	by, err := target.coord.stable.Get([]byte(retiredKey))
	require.NoError(t, err)
	require.Equal(t, survivor.id, string(by))

	// A repeated RetireRequest after full retirement short-circuits cleanly.
	err = target.coord.retire(RetireRequest{
		ID:      target.id,
		By:      survivor.id,
		Addr:    survivor.id,
		Attempt: "late-attempt",
	})
	require.NoError(t, err)
}
