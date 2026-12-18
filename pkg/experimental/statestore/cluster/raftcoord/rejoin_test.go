package raftcoord

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

// rjCountingClient counts the Discover and Join calls of one process.
type rjCountingClient struct {
	inner    DiscoveryClient
	discover atomic.Int64
	join     atomic.Int64
}

func (r *rjCountingClient) Discover(ctx context.Context, addr string) (DiscoverReply, error) {
	r.discover.Add(1)
	return r.inner.Discover(ctx, addr)
}

func (r *rjCountingClient) Join(ctx context.Context, addr string, req JoinRequest) (JoinReply, error) {
	r.join.Add(1)
	return r.inner.Join(ctx, addr, req)
}

func rjCounting(into **rjCountingClient) func(*Config) {
	return func(cfg *Config) {
		c := &rjCountingClient{inner: NewRPCDiscoveryClient(cfg.Transport)}
		cfg.DiscoveryClient = c
		*into = c
	}
}

// rjRejoinAfter returns rejoinAfter for the Raft timeouts that tune sets.
func rjRejoinAfter(tune func(*raft.Config)) time.Duration {
	conf := raft.DefaultConfig()
	tune(conf)
	return 2 * (conf.HeartbeatTimeout + conf.ElectionTimeout)
}

func rjInConfig(n *discNode, raftID string) bool {
	_, ok := vrSuffrage(n, raftID)
	return ok
}

// rjPrunedNonvoter starts three voters and the nonvoter n3 with Raft stores
// on disk, cuts n3 from every node and moves the clock until the leader
// removes n3 from the configuration.
func rjPrunedNonvoter(t *testing.T, h *discHarness) (voters []*discNode, n3 *discNode, n3Dir string) {
	t.Helper()
	disk := func(dir string) func(*Config) {
		return genEdits(mdDisk(dir), mdTimers)
	}
	voters = []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", disk(t.TempDir())),
		h.startNode("n1", "10.0.0.2", "raft-n1", disk(t.TempDir())),
		h.startNode("n2", "10.0.0.3", "raft-n2", disk(t.TempDir())),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(voters...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 30*time.Second, 15*time.Millisecond)
	n3Dir = t.TempDir()
	n3 = h.startNode("n3", "10.0.0.4", "raft-n3", disk(n3Dir))
	require.Eventually(t, n3.coord.InCluster, 20*time.Second, 15*time.Millisecond)
	rid := n3.coord.RaftID()
	for _, n := range voters {
		mdCut(n, n3)
	}
	// the leader prunes a dead nonvoter after its settle time and
	// VoterReplaceAfter.  the settle time is at least the LastSeenMS refresh
	// limit.
	settle := max(2*mdDeadAfter, maxLastSeenRefresh) + mdReplaceAfter
	pruned := false
	for moved := time.Duration(0); moved < 2*settle && !pruned; moved += mdStep {
		h.clk.Advance(mdStep)
		time.Sleep(mdRealPause)
		pruned = !rjInConfig(h.waitLeader(), rid)
	}
	require.True(t, pruned, "the leader must prune the cut nonvoter")
	require.True(t, n3.coord.InCluster(), "the pruned nonvoter must not get its removal")
	return voters, n3, n3Dir
}

// TestRejoinPrunedNonvoter checks that a nonvoter that the leader pruned
// while it was cut off joins again.  in cut_heals the cut ends.  in restart
// the nonvoter restarts on its Raft store while the old process stays cut.
func TestRejoinPrunedNonvoter(t *testing.T) {
	bound := 5 * rjRejoinAfter(mdDiskRaft)
	t.Run("cut_heals", func(t *testing.T) {
		h := newDiscHarness(t)
		voters, n3, _ := rjPrunedNonvoter(t, h)
		rid := n3.coord.RaftID()
		for _, n := range voters {
			mdLink(n, n3)
		}
		require.Eventually(t, func() bool {
			return rjInConfig(h.waitLeader(), rid)
		}, bound, 20*time.Millisecond, "the pruned nonvoter must join again after the cut ends")
		require.Eventually(t, func() bool {
			return n3.coord.LeaderID() != ""
		}, bound, 20*time.Millisecond, "the nonvoter must get the leader again")
	})
	t.Run("restart", func(t *testing.T) {
		h := newDiscHarness(t)
		_, n3, dir := rjPrunedNonvoter(t, h)
		rid := n3.coord.RaftID()
		h.kill(n3)
		again := h.startNode("n3", "10.0.0.4", "raft-n3", genEdits(mdDisk(dir), mdTimers))
		require.Equal(t, rid, again.coord.RaftID(), "a restart on the Raft store must keep the Raft server ID")
		require.True(t, again.coord.InCluster())
		require.Eventually(t, func() bool {
			return rjInConfig(h.waitLeader(), rid)
		}, bound, 20*time.Millisecond, "the pruned nonvoter must join again after a restart on its store")
	})
}

// TestRejoinPartitionedMemberSendsNoJoin cuts a nonvoter from every node
// while the leader keeps it in the configuration.  the nonvoter has no leader
// contact, so it asks the seeds.  each seed shows it in the configuration,
// and it must send no join request.
func TestRejoinPartitionedMemberSendsNoJoin(t *testing.T) {
	h := newDiscHarness(t)
	voters := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", nil),
		h.startNode("n1", "10.0.0.2", "raft-n1", nil),
		h.startNode("n2", "10.0.0.3", "raft-n2", nil),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(voters...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 20*time.Second, 15*time.Millisecond)
	var client *rjCountingClient
	n3 := h.startNode("n3", "10.0.0.4", "raft-n3", rjCounting(&client))
	require.Eventually(t, n3.coord.InCluster, 20*time.Second, 15*time.Millisecond)
	rid := n3.coord.RaftID()

	for _, n := range voters {
		mdCut(n, n3)
	}
	probes, joins := client.discover.Load(), client.join.Load()
	rejoinAfter := rjRejoinAfter(fastInternalRaft)
	time.Sleep(5 * rejoinAfter)
	require.Greater(t, client.discover.Load(), probes, "a member without leader contact must ask the seeds")
	require.Equal(t, joins, client.join.Load(), "a member that the seeds show in the configuration must send no join request")
	require.True(t, rjInConfig(h.waitLeader(), rid))
}

// TestRejoinWhenInClusterDropsToFalse verifies both sides of the latch-free
// discoverLoop rule when a node's InCluster() drops true -> false:
//   - a non-Removed node cleanly rejoins as a nonvoter after rejoinAfter, and
//   - a node marked Removed in Table.Nodes does not rejoin.
func TestRejoinWhenInClusterDropsToFalse(t *testing.T) {
	t.Run("non_removed_rejoins", func(t *testing.T) {
		h := newDiscHarness(t)
		voters := []*discNode{
			h.startNode("n0", "10.0.0.1", "raft-n0", nil),
			h.startNode("n1", "10.0.0.2", "raft-n1", nil),
			h.startNode("n2", "10.0.0.3", "raft-n2", nil),
		}
		require.Eventually(t, func() bool {
			l := vrLeaderAmong(voters...)
			if l == nil {
				return false
			}
			n, err := l.coord.VoterCount()
			return err == nil && n == 3
		}, 20*time.Second, 15*time.Millisecond)

		n3 := h.startNode("n3", "10.0.0.4", "raft-n3", nil)
		require.Eventually(t, n3.coord.InCluster, 20*time.Second, 15*time.Millisecond)
		rid := n3.coord.RaftID()

		// Remove n3 directly from Raft while connected (without marking it
		// Removed in Table.Nodes) so n3 observes RemoveServer and InCluster()
		// drops true -> false.
		lead := h.waitLeader()
		require.NoError(t, lead.coord.Raft().RemoveServer(raft.ServerID(rid), 0, 5*time.Second).Error())
		require.Eventually(t, func() bool {
			return !n3.coord.InCluster()
		}, 10*time.Second, 5*time.Millisecond, "n3 must observe its own removal")

		// Without restarting n3, discoverLoop must rejoin it as a nonvoter after rejoinAfter.
		bound := 10 * rjRejoinAfter(fastInternalRaft)
		require.Eventually(t, func() bool {
			suffrage, ok := vrSuffrage(h.waitLeader(), rid)
			return n3.coord.InCluster() && ok && suffrage == raft.Nonvoter
		}, bound, 15*time.Millisecond, "non-Removed node whose InCluster() dropped to false must rejoin as a nonvoter")
	})

	t.Run("removed_in_table_does_not_rejoin", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		h := newDiscHarness(t)
		noAuto := func(cfg *Config) {
			cfg.DisableAutoVoterReplace = true
		}
		voters := []*discNode{
			h.startNode("n0", "10.0.0.1", "raft-n0", noAuto),
			h.startNode("n1", "10.0.0.2", "raft-n1", noAuto),
			h.startNode("n2", "10.0.0.3", "raft-n2", noAuto),
		}
		require.Eventually(t, func() bool {
			l := vrLeaderAmong(voters...)
			if l == nil {
				return false
			}
			n, err := l.coord.VoterCount()
			return err == nil && n == 3
		}, 20*time.Second, 15*time.Millisecond)

		var client *rjCountingClient
		n3 := h.startNode("n3", "10.0.0.4", "raft-n3", rjCounting(&client))
		require.Eventually(t, n3.coord.InCluster, 20*time.Second, 15*time.Millisecond)
		rid := n3.coord.RaftID()

		lead := h.waitLeader()
		_, err := lead.coord.Propose(ctx, cluster.Command{
			Type: cluster.CmdInit,
			Nodes: []cluster.NodeRow{
				{ID: "n0", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "b0", Voter: true},
				{ID: "n1", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "b1", Voter: true},
				{ID: "n2", Addr: "10.0.0.3:7000", AZ: "az-c", BootID: "b2", Voter: true},
			},
			RF:           2,
			NumRunShards: 2,
		})
		require.NoError(t, err)
		_, err = lead.coord.Propose(ctx, cluster.Command{
			Type: cluster.CmdRegisterNode,
			Node: cluster.NodeRow{
				ID:     "n3",
				Addr:   "10.0.0.4:7000",
				AZ:     "az-a",
				BootID: "b3",
				Voter:  false,
			},
		})
		require.NoError(t, err)
		_, err = lead.coord.Propose(ctx, cluster.Command{
			Type:   cluster.CmdRemoveNode,
			NodeID: "n3",
		})
		require.NoError(t, err)

		require.Eventually(t, n3.coord.selfRemovedInTable, 10*time.Second, 10*time.Millisecond,
			"n3 must apply CmdRemoveNode before leaving Raft")

		require.NoError(t, lead.coord.Raft().RemoveServer(raft.ServerID(rid), 0, 5*time.Second).Error())
		require.Eventually(t, func() bool {
			return !n3.coord.InCluster()
		}, 10*time.Second, 5*time.Millisecond, "n3 must observe its own removal")

		joinsBefore := client.join.Load()
		time.Sleep(4 * rjRejoinAfter(fastInternalRaft))
		require.Equal(t, joinsBefore, client.join.Load(), "node marked Removed in Table.Nodes must not send Join")
		require.False(t, n3.coord.InCluster(), "node marked Removed in Table.Nodes must stay out of Raft")
		require.False(t, rjInConfig(h.waitLeader(), rid), "node marked Removed in Table.Nodes must remain absent from leader config")
	})
}

// rjDropFirstJoinClient answers the first Join with an OK JoinReply and does
// not send it to the leader.  the process then has an OK reply but is not in
// the configuration, as when the leader pruned it before its AddNonvoter entry
// replicated.  each later Join goes to inner.
type rjDropFirstJoinClient struct {
	inner DiscoveryClient
	joins atomic.Int64
}

func (c *rjDropFirstJoinClient) Discover(ctx context.Context, addr string) (DiscoverReply, error) {
	return c.inner.Discover(ctx, addr)
}

func (c *rjDropFirstJoinClient) Join(ctx context.Context, addr string, req JoinRequest) (JoinReply, error) {
	if c.joins.Add(1) == 1 {
		return JoinReply{OK: true}, nil
	}
	return c.inner.Join(ctx, addr, req)
}

// TestRejoinAfterUnreplicatedInitialJoin gives n3 an OK JoinReply for a join
// that never gets to the leader.  n3 must ask the seeds again after
// rejoinAfter and join the cluster.
func TestRejoinAfterUnreplicatedInitialJoin(t *testing.T) {
	h := newDiscHarness(t)
	voters := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", nil),
		h.startNode("n1", "10.0.0.2", "raft-n1", nil),
		h.startNode("n2", "10.0.0.3", "raft-n2", nil),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(voters...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 20*time.Second, 15*time.Millisecond)

	var client *rjDropFirstJoinClient
	n3 := h.startNode("n3", "10.0.0.4", "raft-n3", func(cfg *Config) {
		client = &rjDropFirstJoinClient{inner: NewRPCDiscoveryClient(cfg.Transport)}
		cfg.DiscoveryClient = client
	})
	bound := 10 * rjRejoinAfter(fastInternalRaft)
	require.Eventually(t, func() bool {
		return client.joins.Load() >= 2 && n3.coord.InCluster() && rjInConfig(h.waitLeader(), n3.coord.RaftID())
	}, bound, 15*time.Millisecond, "node must retry Join after rejoinAfter when initial Join did not replicate")
}

// rjRejectingClient forwards to inner until reject is set.  after that, each
// Discover shows a seed in the cluster without the caller, and each Join gets
// a Rejected reply.
type rjRejectingClient struct {
	inner  DiscoveryClient
	reject atomic.Bool
	joins  atomic.Int64
}

func (c *rjRejectingClient) Discover(ctx context.Context, addr string) (DiscoverReply, error) {
	if !c.reject.Load() {
		return c.inner.Discover(ctx, addr)
	}
	return DiscoverReply{
		ID:        "seed-" + addr,
		InCluster: true,
		Members: []raft.Server{{
			Suffrage: raft.Voter,
			ID:       "seed@g1",
			Address:  "raft-seed",
		}},
	}, nil
}

func (c *rjRejectingClient) Join(ctx context.Context, addr string, req JoinRequest) (JoinReply, error) {
	if !c.reject.Load() {
		return c.inner.Join(ctx, addr, req)
	}
	c.joins.Add(1)
	return JoinReply{Rejected: true, Error: "removed"}, nil
}

func TestRejoinIfRemovedStopsOnRejected(t *testing.T) {
	h := newDiscHarness(t)
	voters := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", nil),
		h.startNode("n1", "10.0.0.2", "raft-n1", nil),
		h.startNode("n2", "10.0.0.3", "raft-n2", nil),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(voters...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 20*time.Second, 15*time.Millisecond)

	var client *rjRejectingClient
	n3 := h.startNode("n3", "10.0.0.4", "raft-n3", func(cfg *Config) {
		client = &rjRejectingClient{inner: NewRPCDiscoveryClient(cfg.Transport)}
		cfg.DiscoveryClient = client
		cfg.DiscoveryInterval = time.Hour
	})
	require.Eventually(t, n3.coord.InCluster, 20*time.Second, 15*time.Millisecond)
	for _, n := range voters {
		mdCut(n, n3)
	}
	// wait until the last leader contact of n3 is older than rejoinAfter.  then
	// the client rejects, and one rejoinIfRemoved call asks all 3 seeds.
	rejoinAfter := rjRejoinAfter(fastInternalRaft)
	time.Sleep(rejoinAfter + 20*time.Millisecond)
	client.reject.Store(true)

	lastProbe := time.Now().Add(-2 * rejoinAfter)
	n3.coord.rejoinIfRemoved(&lastProbe)
	require.Equal(t, int64(1), client.joins.Load(), "rejoinIfRemoved must stop after the first Rejected reply")
}

// TestRejoinVoterRestartWithChangedRaftAddr verifies that a voter restarting on
// its persisted Raft DataDir with a new Raft IP (such as a Kubernetes
// StatefulSet pod rescheduled with a new pod IP) updates its Raft address on
// the leader, remains a voter, and resumes replicating new entries.
func TestRejoinVoterRestartWithChangedRaftAddr(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h := newDiscHarness(t)
	dirs := map[string]string{
		"n0": t.TempDir(),
		"n1": t.TempDir(),
		"n2": t.TempDir(),
	}
	disk := func(id string) func(*Config) {
		return genEdits(mdDisk(dirs[id]), vrNoReplace)
	}
	voters := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", disk("n0")),
		h.startNode("n1", "10.0.0.2", "raft-n1", disk("n1")),
		h.startNode("n2", "10.0.0.3", "raft-n2", disk("n2")),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(voters...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 30*time.Second, 15*time.Millisecond)

	lead := h.waitLeader()
	_, err := lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n0", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "b0", Voter: true},
			{ID: "n1", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "10.0.0.3:7000", AZ: "az-c", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)

	var victim *discNode
	for _, n := range voters {
		if n != lead {
			victim = n
			break
		}
	}
	require.NotNil(t, victim)
	oldRaftID := victim.coord.RaftID()

	// Kill the follower voter and restart it on the same persisted Raft store
	// with a brand-new Raft address and RPC IP.
	h.kill(victim)
	const newRaftAddr = "raft-victim-new-ip"
	restarted := h.startNode(victim.id, "10.0.0.99", newRaftAddr, disk(victim.id))
	require.Equal(t, oldRaftID, restarted.coord.RaftID(), "persisted store must retain RaftID")
	require.True(t, restarted.coord.InCluster())

	// Leader must update the voter's Raft address while keeping it a voter.
	bound := 5 * rjRejoinAfter(mdDiskRaft)
	require.Eventually(t, func() bool {
		l := h.waitLeader()
		cfg, cfgErr := l.coord.Configuration()
		if cfgErr != nil {
			return false
		}
		for _, s := range cfg.Servers {
			if string(s.ID) == oldRaftID {
				return s.Suffrage == raft.Voter && string(s.Address) == newRaftAddr
			}
		}
		return false
	}, bound, 20*time.Millisecond, "leader must update restarted voter's Raft address while keeping voter suffrage")

	// Commit a new entry and verify it replicates to the restarted voter at its new IP.
	lead = h.waitLeader()
	wantTbl, err := lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:     victim.id,
			Addr:   "10.0.0.99:7000",
			AZ:     "az-c",
			BootID: "b-restarted",
			Voter:  true,
		},
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		tbl := restarted.coord.Table()
		return tbl != nil && tbl.Version >= wantTbl.Version && !restarted.coord.selfRaftAddrStale()
	}, bound, 20*time.Millisecond, "restarted voter must receive new entries at its updated Raft address")

	nVoters, err := lead.coord.VoterCount()
	require.NoError(t, err)
	require.Equal(t, 3, nVoters)
}

// TestRejoinNonvoterRestartWithChangedRaftAddr verifies that a nonvoter
// restarting on its persisted Raft DataDir with a new Raft IP updates its
// address while remaining a nonvoter and resumes receiving log entries.
func TestRejoinNonvoterRestartWithChangedRaftAddr(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h := newDiscHarness(t)
	n3Dir := t.TempDir()
	voters := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", genEdits(mdDisk(t.TempDir()), vrNoReplace)),
		h.startNode("n1", "10.0.0.2", "raft-n1", genEdits(mdDisk(t.TempDir()), vrNoReplace)),
		h.startNode("n2", "10.0.0.3", "raft-n2", genEdits(mdDisk(t.TempDir()), vrNoReplace)),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(voters...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 30*time.Second, 15*time.Millisecond)

	n3 := h.startNode("n3", "10.0.0.4", "raft-n3", genEdits(mdDisk(n3Dir), vrNoReplace))
	require.Eventually(t, n3.coord.InCluster, 20*time.Second, 15*time.Millisecond)
	rid := n3.coord.RaftID()

	h.kill(n3)
	const newRaftAddr = "raft-n3-new-ip"
	restarted := h.startNode("n3", "10.0.0.44", newRaftAddr, genEdits(mdDisk(n3Dir), vrNoReplace))
	require.Equal(t, rid, restarted.coord.RaftID())

	bound := 5 * rjRejoinAfter(mdDiskRaft)
	require.Eventually(t, func() bool {
		l := h.waitLeader()
		cfg, err := l.coord.Configuration()
		if err != nil {
			return false
		}
		for _, s := range cfg.Servers {
			if string(s.ID) == rid {
				return s.Suffrage == raft.Nonvoter && string(s.Address) == newRaftAddr
			}
		}
		return false
	}, bound, 20*time.Millisecond, "leader must update restarted nonvoter's Raft address")

	lead := h.waitLeader()
	wantTbl, err := lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n0", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "b0", Voter: true},
			{ID: "n1", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "10.0.0.3:7000", AZ: "az-c", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		tbl := restarted.coord.Table()
		return tbl != nil && tbl.Version >= wantTbl.Version
	}, bound, 20*time.Millisecond, "restarted nonvoter must receive new entries at its updated Raft address")
}

func TestUpdateMemberRaftAddrSafetyRejections(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	h := newDiscHarness(t)
	nodes := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", vrNoReplace),
		h.startNode("n1", "10.0.0.2", "raft-n1", vrNoReplace),
		h.startNode("n2", "10.0.0.3", "raft-n2", vrNoReplace),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(nodes...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 20*time.Second, 15*time.Millisecond)

	lead := h.waitLeader()
	var f1, f2 *discNode
	for _, n := range nodes {
		if n == lead {
			continue
		}
		if f1 == nil {
			f1 = n
		} else {
			f2 = n
		}
	}

	// Plain JoinRequest (UpdateAddr: false) for an existing voter is still rejected.
	reply := lead.coord.HandleJoin(ctx, JoinRequest{
		ID:       f1.id,
		RaftID:   f1.coord.RaftID(),
		RaftAddr: "raft-f1-new",
		Addr:     f1.addr,
	})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected)

	// UpdateAddr for unknown server is rejected.
	reply = lead.coord.HandleJoin(ctx, JoinRequest{
		ID:         "ghost",
		RaftID:     "ghost@g1",
		RaftAddr:   "raft-ghost",
		Addr:       "10.0.0.80:7000",
		UpdateAddr: true,
	})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected)

	// Remote UpdateAddr targeting the leader itself is rejected.
	reply = lead.coord.HandleJoin(ctx, JoinRequest{
		ID:         lead.id,
		RaftID:     lead.coord.RaftID(),
		RaftAddr:   "raft-lead-spoof",
		Addr:       lead.addr,
		UpdateAddr: true,
	})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected)

	// UpdateAddr trying to steal another server's RaftAddr is rejected.
	reply = lead.coord.HandleJoin(ctx, JoinRequest{
		ID:         f1.id,
		RaftID:     f1.coord.RaftID(),
		RaftAddr:   f2.raddr,
		Addr:       f1.addr,
		UpdateAddr: true,
	})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected)

	// UpdateAddr with unchanged address is an idempotent no-op.
	reply = lead.coord.HandleJoin(ctx, JoinRequest{
		ID:         f1.id,
		RaftID:     f1.coord.RaftID(),
		RaftAddr:   f1.raddr,
		Addr:       f1.addr,
		UpdateAddr: true,
	})
	require.True(t, reply.OK)
	require.False(t, reply.Rejected)

	// UpdateAddr for a node marked Removed in the routing table is rejected.
	n3 := h.startNode("n3", "10.0.0.4", "raft-n3", vrNoReplace)
	require.Eventually(t, n3.coord.InCluster, 20*time.Second, 15*time.Millisecond)
	_, err := lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: lead.id, Addr: lead.addr, AZ: "az-a", BootID: "b0", Voter: true},
			{ID: f1.id, Addr: f1.addr, AZ: "az-b", BootID: "b1", Voter: true},
			{ID: f2.id, Addr: f2.addr, AZ: "az-c", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)
	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:     n3.id,
			Addr:   n3.addr,
			AZ:     "az-a",
			BootID: "b3",
			Voter:  false,
		},
	})
	require.NoError(t, err)
	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdRemoveNode,
		NodeID: n3.id,
	})
	require.NoError(t, err)
	reply = lead.coord.HandleJoin(ctx, JoinRequest{
		ID:         n3.id,
		RaftID:     n3.coord.RaftID(),
		RaftAddr:   "raft-n3-new",
		Addr:       n3.addr,
		UpdateAddr: true,
	})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected)
}
