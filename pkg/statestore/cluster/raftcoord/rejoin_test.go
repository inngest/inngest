package raftcoord

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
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

// TestRejoinWhenInClusterDropsToFalse verifies that a live nonvoter which
// receives its own RemoveServer entry (so InCluster() drops true -> false)
// is not stranded and cleanly rejoins via the unified discoverLoop.
func TestRejoinWhenInClusterDropsToFalse(t *testing.T) {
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

	// Remove n3 directly from Raft while it is connected so n3 observes its
	// own removal and InCluster() transitions true -> false.
	lead := h.waitLeader()
	require.NoError(t, lead.coord.Raft().RemoveServer(raft.ServerID(rid), 0, 5*time.Second).Error())
	require.Eventually(t, func() bool {
		return !n3.coord.InCluster()
	}, 10*time.Second, 5*time.Millisecond, "n3 must observe its own removal")

	// Without restarting n3, the unified discoverLoop must rejoin after rejoinAfter.
	bound := 10 * rjRejoinAfter(fastInternalRaft)
	require.Eventually(t, func() bool {
		return n3.coord.InCluster() && rjInConfig(h.waitLeader(), rid)
	}, bound, 15*time.Millisecond, "nonvoter whose InCluster() dropped to false must rejoin cleanly")
}

// rjDropFirstJoinClient returns JoinReply{OK: true} on the first Join without
// contacting the leader (simulating a JoinReply that succeeded before
// AddNonvoter replicated and the node was pruned), then forwards later Joins.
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

// TestRejoinAfterUnreplicatedInitialJoin verifies that a node which receives
// JoinReply{OK: true} before AddNonvoter ever replicates is not permanently
// stranded and retries discovery after rejoinAfter to join cleanly.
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

// rjRejectingClient delegates to inner until reject is set, after which every
// Discover reports an in-cluster seed missing the caller and every Join returns
// Rejected=true so we can verify rejoinIfRemoved stops on the first rejection.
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
	// Wait until LastContact is older than rejoinAfter, then switch to rejecting
	// mode and invoke rejoinIfRemoved once across all 3 seeds.
	rejoinAfter := rjRejoinAfter(fastInternalRaft)
	time.Sleep(rejoinAfter + 20*time.Millisecond)
	client.reject.Store(true)

	lastProbe := time.Now().Add(-2 * rejoinAfter)
	n3.coord.rejoinIfRemoved(&lastProbe)
	require.Equal(t, int64(1), client.joins.Load(), "rejoinIfRemoved must stop after the first Rejected reply")
}
