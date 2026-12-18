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

	// Unspecified RaftAddr is rejected by HandleJoin.
	for _, bad := range []string{"0.0.0.0:9002", "[::]:9002", ":9002"} {
		reply = lead.coord.HandleJoin(ctx, JoinRequest{
			ID:         f1.id,
			RaftID:     f1.coord.RaftID(),
			RaftAddr:   bad,
			Addr:       f1.addr,
			UpdateAddr: true,
		})
		require.False(t, reply.OK, "bad=%q", bad)
		require.True(t, reply.Rejected, "bad=%q", bad)
	}
}

// TestRejoinNonvoterInheritsDeadVoterIPSafety verifies the critical IP-recycling
// safety property (Adversarial Finding 1A): when a persisted-store nonvoter
// restarts onto a dead voter's recycled Raft IP while another voter is
// partitioned, its RPC gate stays closed (refusing AppendEntries intended for
// the dead voter) so the leader cannot falsely commit entries with a single
// voter + impersonating nonvoter. Once the partition heals and the dead voter's
// lease expires, the leader evicts the dead voter, updates the nonvoter's IP,
// and restores a 3-voter quorum.
func TestRejoinNonvoterInheritsDeadVoterIPSafety(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h := newDiscHarness(t)
	n3Dir := t.TempDir()
	voters := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", genEdits(mdDisk(t.TempDir()), mdTimers)),
		h.startNode("n1", "10.0.0.2", "raft-n1", genEdits(mdDisk(t.TempDir()), mdTimers)),
		h.startNode("n2", "10.0.0.3", "raft-n2", genEdits(mdDisk(t.TempDir()), mdTimers)),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(voters...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 30*time.Second, 15*time.Millisecond)

	n3 := h.startNode("n3", "10.0.0.4", "raft-n3", genEdits(mdDisk(n3Dir), mdTimers))
	require.Eventually(t, n3.coord.InCluster, 20*time.Second, 15*time.Millisecond)
	n3ID := n3.coord.RaftID()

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
		Node: cluster.NodeRow{ID: "n3", Addr: "10.0.0.4:7000", AZ: "az-a", BootID: "b3", Voter: false},
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		tbl := n3.coord.Table()
		return tbl != nil && tbl.Version >= 2
	}, 10*time.Second, 15*time.Millisecond)

	var deadVoter, partVoter *discNode
	for _, n := range voters {
		if n == lead {
			continue
		}
		if deadVoter == nil {
			deadVoter = n
		} else {
			partVoter = n
		}
	}

	// Kill deadVoter and partition partVoter so lead is the ONLY live voter
	// reachable. Restart nonvoter n3 on its persisted DataDir onto deadVoter's
	// recycled Raft IP.
	h.kill(deadVoter)
	mdCut(lead, partVoter)
	h.kill(n3)
	restarted := h.startNode("n3", "10.0.0.44", deadVoter.raddr, genEdits(mdDisk(n3Dir), mdTimers))
	require.Equal(t, n3ID, restarted.coord.RaftID())
	require.False(t, restarted.coord.gate.joined.Load(),
		"restarted member with stale local Raft addr must start with RPC gate closed")

	// Lead must NOT be able to commit using n3 impersonating deadVoter!
	shortCtx, shortCancel := context.WithTimeout(ctx, 600*time.Millisecond)
	_, propErr := lead.coord.Propose(shortCtx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "must-not-commit", Addr: "10.0.0.88:7000", BootID: "x"},
	})
	shortCancel()
	require.Error(t, propErr, "leader must not commit with only 1 live voter + nonvoter on recycled dead voter IP")

	// Heal partVoter so quorum returns (2/3 voters), wait for a stable leader
	// to finish onBecomeLeader(), then advance the fake clock past its grace
	// window and deadVoter's lease so deadVoter can be evicted on UpdateAddr.
	mdLink(lead, partVoter)
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(lead, partVoter)
		if l == nil {
			return false
		}
		_, rerr := l.coord.Report(ctx, cluster.NodeReport{NodeID: partVoter.id, BootID: "b-part"})
		return rerr == nil
	}, 10*time.Second, 20*time.Millisecond)
	h.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + time.Second)
	require.Eventually(t, func() bool {
		l := h.waitLeader()
		_, rerr := l.coord.Report(ctx, cluster.NodeReport{NodeID: partVoter.id, BootID: "b-part"})
		return rerr == nil
	}, 10*time.Second, 20*time.Millisecond)

	// Leader must evict deadVoter and update n3 to deadVoter's recycled IP.
	bound := 6 * rjRejoinAfter(mdDiskRaft)
	require.Eventually(t, func() bool {
		l := h.waitLeader()
		cfg, cfgErr := l.coord.Configuration()
		if cfgErr != nil {
			return false
		}
		foundN3 := false
		for _, s := range cfg.Servers {
			if string(s.ID) == deadVoter.coord.RaftID() {
				return false
			}
			if string(s.ID) == n3ID && string(s.Address) == deadVoter.raddr {
				foundN3 = true
			}
		}
		return foundN3 && restarted.coord.gate.joined.Load() && !restarted.coord.selfRaftAddrStale()
	}, bound, 20*time.Millisecond, "leader must evict dead voter and update nonvoter onto recycled IP")
}

// TestRejoinVoterInheritsDeadNonvoterIP verifies Adversarial Finding 1B: when a
// persisted-store voter restarts onto a dead nonvoter's recycled Raft IP, it
// refuses AppendEntries intended for the dead nonvoter, the leader evicts the
// dead nonvoter once its lease expires, updates the voter to the recycled IP,
// and the voter regains selfMayVote() and replicates new entries.
func TestRejoinVoterInheritsDeadNonvoterIP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h := newDiscHarness(t)
	dirs := map[string]string{
		"n0": t.TempDir(),
		"n1": t.TempDir(),
		"n2": t.TempDir(),
	}
	voters := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", genEdits(mdDisk(dirs["n0"]), vrNoReplace)),
		h.startNode("n1", "10.0.0.2", "raft-n1", genEdits(mdDisk(dirs["n1"]), vrNoReplace)),
		h.startNode("n2", "10.0.0.3", "raft-n2", genEdits(mdDisk(dirs["n2"]), vrNoReplace)),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(voters...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 30*time.Second, 15*time.Millisecond)

	n3 := h.startNode("n3", "10.0.0.4", "raft-n3", genEdits(mdDisk(t.TempDir()), vrNoReplace))
	require.Eventually(t, n3.coord.InCluster, 20*time.Second, 15*time.Millisecond)
	n3ID := n3.coord.RaftID()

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
	victimID := victim.coord.RaftID()

	// Kill nonvoter n3 and voter victim, advance past grace/lease, then restart
	// victim onto dead n3's recycled Raft IP.
	h.kill(n3)
	h.kill(victim)
	h.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + time.Second)

	restarted := h.startNode(victim.id, "10.0.0.44", n3.raddr, genEdits(mdDisk(dirs[victim.id]), vrNoReplace))
	require.Equal(t, victimID, restarted.coord.RaftID())

	bound := 6 * rjRejoinAfter(mdDiskRaft)
	require.Eventually(t, func() bool {
		l := h.waitLeader()
		cfg, cfgErr := l.coord.Configuration()
		if cfgErr != nil {
			return false
		}
		foundVictim := false
		for _, s := range cfg.Servers {
			if string(s.ID) == n3ID {
				return false
			}
			if string(s.ID) == victimID && s.Suffrage == raft.Voter && string(s.Address) == n3.raddr {
				foundVictim = true
			}
		}
		return foundVictim && restarted.coord.selfMayVote() && !restarted.coord.selfRaftAddrStale()
	}, bound, 20*time.Millisecond, "leader must evict dead nonvoter and update restarted voter onto recycled IP")

	wantTbl, err := h.waitLeader().coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: victim.id, Addr: "10.0.0.44:7000", AZ: "az-b", BootID: "b-recycled", Voter: true},
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		tbl := restarted.coord.Table()
		return tbl != nil && tbl.Version >= wantTbl.Version
	}, bound, 20*time.Millisecond)
}

// rjLaggingFollowerClient simulates a lagging follower seed (whose Members
// omit a promoted voter) alongside the authoritative leader seed.
type rjLaggingFollowerClient struct {
	inner     DiscoveryClient
	staleAddr string
	leaderID  string
}

func (c *rjLaggingFollowerClient) Discover(ctx context.Context, addr string) (DiscoverReply, error) {
	r, err := c.inner.Discover(ctx, addr)
	if err != nil {
		return r, err
	}
	if addr == c.staleAddr {
		// Return stale Members missing the restarting voter so a naive
		// follower-first scan would send UpdateAddr=false and get Rejected.
		r.Leader = c.leaderID
		r.Members = []raft.Server{{
			Suffrage: raft.Voter,
			ID:       raft.ServerID(c.leaderID + "@g1"),
			Address:  "raft-lead",
		}}
	}
	return r, nil
}

func (c *rjLaggingFollowerClient) Join(ctx context.Context, addr string, req JoinRequest) (JoinReply, error) {
	return c.inner.Join(ctx, addr, req)
}

// TestRejoinLaggingFollowerSeedDoesNotAbortUpdate verifies Adversarial Finding 2:
// when a lagging follower seed reports stale Members, rejoinIfRemoved prioritizes
// the leader seed (and does not abort on a non-leader's Rejected reply).
func TestRejoinLaggingFollowerSeedDoesNotAbortUpdate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h := newDiscHarness(t)
	dirs := map[string]string{
		"n0": t.TempDir(),
		"n1": t.TempDir(),
		"n2": t.TempDir(),
	}
	voters := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", genEdits(mdDisk(dirs["n0"]), vrNoReplace)),
		h.startNode("n1", "10.0.0.2", "raft-n1", genEdits(mdDisk(dirs["n1"]), vrNoReplace)),
		h.startNode("n2", "10.0.0.3", "raft-n2", genEdits(mdDisk(dirs["n2"]), vrNoReplace)),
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
	var staleFollower, victim *discNode
	for _, n := range voters {
		if n == lead {
			continue
		}
		if staleFollower == nil {
			staleFollower = n
		} else {
			victim = n
		}
	}
	victimID := victim.coord.RaftID()
	h.kill(victim)

	const newRaftAddr = "raft-victim-lag-seed"
	restarted := h.startNode(victim.id, "10.0.0.77", newRaftAddr, genEdits(mdDisk(dirs[victim.id]), vrNoReplace, func(cfg *Config) {
		cfg.DiscoveryClient = &rjLaggingFollowerClient{
			inner:     NewRPCDiscoveryClient(cfg.Transport),
			staleAddr: staleFollower.addr,
			leaderID:  lead.id,
		}
	}))
	require.Equal(t, victimID, restarted.coord.RaftID())

	bound := 5 * rjRejoinAfter(mdDiskRaft)
	require.Eventually(t, func() bool {
		cfg, err := h.waitLeader().coord.Configuration()
		if err != nil {
			return false
		}
		for _, s := range cfg.Servers {
			if string(s.ID) == victimID {
				return s.Suffrage == raft.Voter && string(s.Address) == newRaftAddr
			}
		}
		return false
	}, bound, 20*time.Millisecond, "rejoinIfRemoved must succeed via leader even when a follower seed has stale Members")

	_ = ctx
}

// TestSelfUpdateRaftAddrSingleNode verifies Adversarial Finding 3: a single-node
// cluster (discoverMode == false, no Join) restarting on its persisted DataDir
// with a new Raft address automatically self-updates its Raft configuration via
// watchLeadership/tryUpdateSelfRaftAddr and reopens its RPC gate.
func TestSelfUpdateRaftAddrSingleNode(t *testing.T) {
	dir := t.TempDir()
	_, trans1 := raft.NewInmemTransport("raft-single-old")
	c1, err := New(Config{
		ID:            "n0",
		Addr:          "10.0.0.1:7000",
		RaftAddr:      "raft-single-old",
		Peers:         []Peer{{ID: "n0", RaftAddr: "raft-single-old", Addr: "10.0.0.1:7000", Voter: true}},
		DataDir:       dir,
		RaftTransport: trans1,
		TuneRaft:      mdDiskRaft,
	})
	require.NoError(t, err)
	require.Eventually(t, c1.IsLeader, 10*time.Second, 15*time.Millisecond)
	rid := c1.RaftID()
	require.NoError(t, c1.Close())

	// Restart single-node cluster on the same DataDir with a new Raft address and no Join.
	_, trans2 := raft.NewInmemTransport("raft-single-new")
	c2, err := New(Config{
		ID:            "n0",
		Addr:          "10.0.0.2:7000",
		RaftAddr:      "raft-single-new",
		Peers:         []Peer{{ID: "n0", RaftAddr: "raft-single-new", Addr: "10.0.0.2:7000", Voter: true}},
		DataDir:       dir,
		RaftTransport: trans2,
		TuneRaft:      mdDiskRaft,
	})
	require.NoError(t, err)
	defer func() { _ = c2.Close() }()
	require.Equal(t, rid, c2.RaftID())

	require.Eventually(t, func() bool {
		if !c2.IsLeader() || c2.selfRaftAddrStale() || !c2.gate.joined.Load() {
			return false
		}
		cfg, cfgErr := c2.Configuration()
		if cfgErr != nil || len(cfg.Servers) != 1 {
			return false
		}
		return string(cfg.Servers[0].ID) == rid && string(cfg.Servers[0].Address) == "raft-single-new"
	}, 10*time.Second, 20*time.Millisecond, "single-node cluster must self-update its Raft address on restart")
}

// TestHandleJoinLoopbackOnlyRejectsNonLoopbackRaftAddr verifies Adversarial Finding 5.
func TestHandleJoinLoopbackOnlyRejectsNonLoopbackRaftAddr(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adv := freeLoopbackAddrs(t, 1)[0]
	c, err := New(Config{
		ID:           "lo-n0",
		Addr:         "127.0.0.1:17910",
		RaftAddr:     adv,
		Peers:        []Peer{{ID: "lo-n0", RaftAddr: adv, Addr: "127.0.0.1:17910", Voter: true}},
		InMemory:     true,
		LoopbackOnly: true,
		TuneRaft:     fastInternalRaft,
	})
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	require.Eventually(t, c.IsLeader, 10*time.Second, 15*time.Millisecond)

	for _, updateAddr := range []bool{false, true} {
		reply := c.HandleJoin(ctx, JoinRequest{
			ID:         "n1",
			RaftID:     "n1@g1",
			RaftAddr:   "192.0.2.50:9002",
			Addr:       "127.0.0.1:17911",
			UpdateAddr: updateAddr,
		})
		require.False(t, reply.OK)
		require.True(t, reply.Rejected)
		require.Contains(t, reply.Error, ErrLoopbackOnly.Error())
	}
}
