package raftcoord_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/raftcoord"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

type testClock struct {
	mu   sync.Mutex
	wall time.Time
	mono time.Duration
}

func newTestClock() *testClock {
	return &testClock{
		wall: time.UnixMilli(1_700_000_000_000).UTC(),
		mono: 5 * time.Second,
	}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *testClock) NowMS() int64 {
	return c.Now().UnixMilli()
}

func (c *testClock) MonoNow() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mono
}

func (c *testClock) AfterFunc(d time.Duration, fn func()) sys.Timer {
	t := time.AfterFunc(d, fn)
	return &stdTimer{t: t}
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mono += d
	c.wall = c.wall.Add(d)
}

type stdTimer struct{ t *time.Timer }

func (s *stdTimer) Stop() bool                 { return s.t.Stop() }
func (s *stdTimer) Reset(d time.Duration) bool { return s.t.Reset(d) }

func fastRaft(conf *raft.Config) {
	conf.HeartbeatTimeout = 80 * time.Millisecond
	conf.ElectionTimeout = 80 * time.Millisecond
	conf.LeaderLeaseTimeout = 80 * time.Millisecond
	conf.CommitTimeout = 5 * time.Millisecond
	conf.SnapshotThreshold = 1024
}

type raftNode struct {
	id     string
	addr   string
	raddr  string
	trans  *raft.InmemTransport
	coord  *raftcoord.RaftCoordinator
	killed bool
}

type raftTestCluster struct {
	t     *testing.T
	clk   *testClock
	sp    *raftcoord.StaticNet
	nodes []*raftNode
}

func newRaftTestCluster(t *testing.T, count int, cfgOpts ...func(*raftcoord.Config)) *raftTestCluster {
	t.Helper()
	clk := newTestClock()
	tc := &raftTestCluster{
		t:   t,
		clk: clk,
		sp:  raftcoord.NewStaticNet(clk),
	}

	peers := make([]raftcoord.Peer, 0, count)
	transports := make([]*raft.InmemTransport, 0, count)
	for i := range count {
		id := fmt.Sprintf("n%d", i+1)
		raddr := "raft-" + id
		addr := fmt.Sprintf("10.0.%d.1:7000", i+1)
		_, trans := raftcoord.NewInmemTransport(raddr)
		transports = append(transports, trans)
		tc.nodes = append(tc.nodes, &raftNode{
			id:    id,
			addr:  addr,
			raddr: raddr,
			trans: trans,
		})
		peers = append(peers, raftcoord.Peer{
			ID:       id,
			RaftAddr: raddr,
			Addr:     addr,
			Voter:    true,
		})
	}
	raftcoord.ConnectInmemTransports(transports...)

	for _, n := range tc.nodes {
		cfg := raftcoord.Config{
			ID:            n.id,
			Addr:          n.addr,
			RaftAddr:      n.raddr,
			Peers:         peers,
			InMemory:      true,
			Clock:         clk,
			RaftTransport: n.trans,
			TuneRaft:      fastRaft,
		}
		for _, opt := range cfgOpts {
			opt(&cfg)
		}
		coord, err := tc.sp.Start(cfg)
		require.NoError(t, err)
		n.coord = coord
	}

	t.Cleanup(func() {
		for _, n := range tc.nodes {
			if !n.killed && n.coord != nil {
				_ = n.coord.Close()
			}
		}
	})
	return tc
}

func (tc *raftTestCluster) waitLeader() *raftNode {
	tc.t.Helper()
	var leader *raftNode
	require.Eventually(tc.t, func() bool {
		leader = nil
		for _, n := range tc.nodes {
			if n.killed {
				continue
			}
			if n.coord.IsLeader() {
				leader = n
			}
		}
		if leader == nil {
			return false
		}
		for _, n := range tc.nodes {
			if n.killed {
				continue
			}
			if n.coord.LeaderAddr() != leader.addr {
				return false
			}
		}
		return true
	}, 10*time.Second, 15*time.Millisecond, "timed out waiting for Raft leader")
	return leader
}

func (tc *raftTestCluster) kill(target *raftNode) {
	tc.t.Helper()
	target.killed = true
	for _, n := range tc.nodes {
		if n != target && !n.killed {
			n.trans.Disconnect(target.trans.LocalAddr())
			target.trans.Disconnect(n.trans.LocalAddr())
		}
	}
	require.NoError(tc.t, target.coord.Close())
}

func TestRaftClusterInitAddEpochReportAndWatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tc := newRaftTestCluster(t, 3)
	leader := tc.waitLeader()

	// Find a follower and confirm Propose/Report return ErrNotLeader on it.
	var follower *raftNode
	for _, n := range tc.nodes {
		if n != leader {
			follower = n
			break
		}
	}
	require.NotNil(t, follower)

	_, err := follower.coord.Propose(ctx, cluster.Command{Type: cluster.CmdInit})
	require.ErrorIs(t, err, cluster.ErrNotLeader)
	_, err = follower.coord.Report(ctx, cluster.NodeReport{NodeID: follower.id, BootID: "b1"})
	require.ErrorIs(t, err, cluster.ErrNotLeader)

	// Propose CmdInit on leader.
	initNodes := []cluster.NodeRow{
		{ID: "n1", Addr: "10.0.1.1:7000", AZ: "az-a", BootID: "boot-1", Voter: true},
		{ID: "n2", Addr: "10.0.2.1:7000", AZ: "az-b", BootID: "boot-2", Voter: true},
		{ID: "n3", Addr: "10.0.3.1:7000", AZ: "az-c", BootID: "boot-3", Voter: true},
	}
	tbl, err := leader.coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdInit,
		Nodes:         initNodes,
		RF:            2,
		NumRunShards:  6,
		NumIdemShards: 3,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), tbl.Version)

	// Propose CmdAddEpoch using leader's wall clock.
	nowMS := tc.clk.NowMS()
	tbl, err = leader.coord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdAddEpoch,
		StartMS:     nowMS + cluster.MinEpochLeadMS,
		LeaderNowMS: nowMS,
		EpochShards: []cluster.WeightedShard{
			{ShardID: tbl.RunShardIDs[0], Weight: 100},
			{ShardID: tbl.RunShardIDs[1], Weight: 100},
		},
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), tbl.Version)
	require.Len(t, tbl.Epochs, 2)

	// All 3 nodes observe version 2 via Watch and have byte-identical tables.
	leaderBytes, err := tbl.MarshalBinary()
	require.NoError(t, err)
	for _, n := range tc.nodes {
		got, err := n.coord.Watch(ctx, 1)
		require.NoError(t, err)
		require.Equal(t, uint64(2), got.Version)
		gotBytes, err := got.MarshalBinary()
		require.NoError(t, err)
		require.Equal(t, leaderBytes, gotBytes)
	}

	// Report returns RaftLeaderNowMS from injected clock and LeaseTTL.
	reply, err := leader.coord.Report(ctx, cluster.NodeReport{
		NodeID: "n1",
		BootID: "boot-1",
	})
	require.NoError(t, err)
	require.Equal(t, tc.clk.NowMS(), reply.RaftLeaderNowMS)
	require.Equal(t, cluster.DefaultLeaseTTL, reply.LeaseTTL)
	require.Equal(t, uint64(2), reply.TableVersion)
	require.NotNil(t, reply.Table)
}

func TestRaftLeaderKillAndGraceWindowEnforcement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tc := newRaftTestCluster(t, 3)
	oldLeader := tc.waitLeader()

	// Initialize a 1-shard RF=2 cluster.
	initNodes := []cluster.NodeRow{
		{ID: "n1", Addr: "10.0.1.1:7000", AZ: "az-a", BootID: "boot-1", Voter: true},
		{ID: "n2", Addr: "10.0.2.1:7000", AZ: "az-b", BootID: "boot-2", Voter: true},
		{ID: "n3", Addr: "10.0.3.1:7000", AZ: "az-c", BootID: "boot-3", Voter: true},
	}
	tbl, err := oldLeader.coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        initNodes,
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	shard, _ := tbl.Shard(tbl.RunShardIDs[0])

	// Ensure all nodes have applied version 1 before killing the leader.
	for _, n := range tc.nodes {
		_, err := n.coord.Watch(ctx, 0)
		require.NoError(t, err)
	}

	// Kill the current Raft leader and elect a new one.
	tc.kill(oldLeader)
	newLeader := tc.waitLeader()
	require.NotEqual(t, oldLeader.id, newLeader.id)

	// New leader must have set its leadership grace window and cleared volatile reports.
	graceUntil := newLeader.coord.LeaderGraceUntil()
	require.Greater(t, graceUntil, tc.clk.MonoNow())
	require.Empty(t, newLeader.coord.LatestReports())

	// Report only the non-primary follower to the new leader while inside grace window.
	follower := shard.Replicas[1]
	fNode, _ := newLeader.coord.Table().Node(follower)
	_, err = newLeader.coord.Report(ctx, cluster.NodeReport{
		NodeID: follower,
		BootID: fNode.BootID,
		Shards: map[uint32]cluster.ShardReport{
			shard.ShardID: {ShardID: shard.ShardID, LastTerm: 1, DurableLSN: 50, Open: true},
		},
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(newLeader.coord, cluster.ControllerConfig{Clock: tc.clk})

	// Inside grace window: controller MUST NOT elect a new primary.
	require.NoError(t, ctrl.Step(ctx))
	cur, _ := newLeader.coord.Table().Shard(shard.ShardID)
	require.Equal(t, shard.Primary, cur.Primary, "must not promote during new Raft leader grace window")

	// Advance past the lease grace window (but still below NodeDeadAfter since
	// the Raft leader turnover): the unreported old primary must remain
	// protected until NodeDeadAfter elapses.
	tc.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)
	_, err = newLeader.coord.Report(ctx, cluster.NodeReport{
		NodeID: follower,
		BootID: fNode.BootID,
		Shards: map[uint32]cluster.ShardReport{
			shard.ShardID: {ShardID: shard.ShardID, LastTerm: 1, DurableLSN: 50, Open: true},
		},
	})
	require.NoError(t, err)

	require.NoError(t, ctrl.Step(ctx))
	mid, _ := newLeader.coord.Table().Shard(shard.ShardID)
	require.Equal(t, shard.Primary, mid.Primary, "must wait NodeDeadAfter after leader turnover before deposing an unreported primary")

	// Advance past NodeDeadAfter and refresh follower report -> failover proceeds!
	tc.clk.Advance(600 * time.Millisecond)
	_, err = newLeader.coord.Report(ctx, cluster.NodeReport{
		NodeID: follower,
		BootID: fNode.BootID,
		Shards: map[uint32]cluster.ShardReport{
			shard.ShardID: {ShardID: shard.ShardID, LastTerm: 1, DurableLSN: 50, Open: true},
		},
	})
	require.NoError(t, err)

	require.NoError(t, ctrl.Step(ctx))
	after, _ := newLeader.coord.Table().Shard(shard.ShardID)
	require.Equal(t, follower, after.Primary)
}

func TestRaftSnapshotRestoreAndSafeVoterReplacement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	type replaceStep struct {
		stage  string
		voters int
	}
	var (
		stepMu sync.Mutex
		steps  []replaceStep
	)

	tc := newRaftTestCluster(t, 3, func(cfg *raftcoord.Config) {
		cfg.OnVoterReplaceStep = func(stage string, voterCount int) {
			stepMu.Lock()
			steps = append(steps, replaceStep{stage: stage, voters: voterCount})
			stepMu.Unlock()
		}
	})
	leader := tc.waitLeader()

	initialVoters, err := leader.coord.VoterCount()
	require.NoError(t, err)
	require.Equal(t, 3, initialVoters)

	initNodes := []cluster.NodeRow{
		{ID: "n1", Addr: "10.0.1.1:7000", AZ: "az-a", BootID: "boot-1", Voter: true},
		{ID: "n2", Addr: "10.0.2.1:7000", AZ: "az-b", BootID: "boot-2", Voter: true},
		{ID: "n3", Addr: "10.0.3.1:7000", AZ: "az-c", BootID: "boot-3", Voter: true},
	}
	tbl, err := leader.coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        initNodes,
		RF:           2,
		NumRunShards: 4,
	})
	require.NoError(t, err)

	// Apply a second command and force a Raft snapshot on the leader.
	s0 := tbl.Shards[tbl.RunShardIDs[0]]
	tbl, err = leader.coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        s0.ShardID,
		ExpectedEpoch:  s0.Epoch,
		ExpectedTerm:   s0.Term,
		NodeID:         s0.Primary,
		ProposerNodeID: s0.Primary,
		ProposerBootID: s0.PrimaryBootID,
		Term:           1,
	})
	require.NoError(t, err)
	require.NoError(t, leader.coord.Snapshot())

	// Start a fresh 4th node (NoBootstrap: true) and wire it into the in-memory mesh.
	_, trans4 := raftcoord.NewInmemTransport("raft-n4")
	for _, n := range tc.nodes {
		n.trans.Connect(trans4.LocalAddr(), trans4)
		trans4.Connect(n.trans.LocalAddr(), n.trans)
	}
	n4Coord, err := raftcoord.New(raftcoord.Config{
		ID:            "n4",
		Addr:          "10.0.4.1:7000",
		RaftAddr:      "raft-n4",
		NoBootstrap:   true,
		InMemory:      true,
		Clock:         tc.clk,
		RaftTransport: trans4,
		TuneRaft:      fastRaft,
	})
	require.NoError(t, err)
	defer func() { _ = n4Coord.Close() }()

	var removeTarget *raftNode
	for _, n := range tc.nodes {
		if n != leader {
			removeTarget = n
			break
		}
	}
	require.NotNil(t, removeTarget)

	// Safely replace removeTarget with n4: AddNonvoter -> wait caught up (3 voters)
	// -> RemoveServer(old) (2 voters) -> AddVoter(n4) (3 voters). Voter count must
	// never reach 4.
	require.NoError(t, leader.coord.ReplaceVoter(ctx, removeTarget.coord.RaftID(), n4Coord.RaftID(), "raft-n4", "10.0.4.1:7000"))

	stepMu.Lock()
	gotSteps := append([]replaceStep(nil), steps...)
	stepMu.Unlock()
	require.Equal(t, []replaceStep{
		{stage: "nonvoter_caught_up", voters: 3},
		{stage: "old_removed", voters: 2},
		{stage: "new_promoted", voters: 3},
	}, gotSteps)
	for _, st := range gotSteps {
		require.LessOrEqual(t, st.voters, 3, "voter count must never exceed 3 during replacement")
	}

	// Verify n4 restored exact table parity from snapshot/log.
	n4Tbl, err := n4Coord.Watch(ctx, 1)
	require.NoError(t, err)
	leaderBytes, err := tbl.MarshalBinary()
	require.NoError(t, err)
	n4Bytes, err := n4Tbl.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, leaderBytes, n4Bytes, "joining node must restore exact table state from snapshot/log")

	cfg, err := leader.coord.Configuration()
	require.NoError(t, err)
	voters := map[string]bool{}
	for _, srv := range cfg.Servers {
		require.NotEqual(t, raft.ServerID(removeTarget.coord.RaftID()), srv.ID)
		if srv.Suffrage == raft.Voter {
			voters[string(srv.ID)] = true
		}
	}
	require.True(t, voters[n4Coord.RaftID()], "n4 must be promoted to Voter")
	require.Len(t, voters, 3)

	finalVoters, err := leader.coord.VoterCount()
	require.NoError(t, err)
	require.Equal(t, 3, finalVoters)

	// Confirm the replaced 3-voter cluster continues committing proposals to n4.
	tbl, err = leader.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "n4", Addr: "10.0.4.1:7000", AZ: "az-a", BootID: "boot-4", Voter: true},
	})
	require.NoError(t, err)
	got4, err := n4Coord.Watch(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, tbl.Version, got4.Version)
}

func TestRaftReplaceVoterValidationAndAbortsBeforeRemoval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tc := newRaftTestCluster(t, 3)
	leader := tc.waitLeader()

	var follower *raftNode
	for _, n := range tc.nodes {
		if n != leader {
			follower = n
			break
		}
	}
	require.NotNil(t, follower)

	// Follower rejects ReplaceVoter with ErrNotLeader.
	require.ErrorIs(t, follower.coord.ReplaceVoter(ctx, leader.coord.RaftID(), "n4", "raft-n4", "10.0.4.1:7000"), cluster.ErrNotLeader)

	// Invalid arguments and invalid membership transitions are rejected cleanly.
	require.Error(t, leader.coord.ReplaceVoter(ctx, "", "n4", "raft-n4", "10.0.4.1:7000"))
	require.Error(t, leader.coord.ReplaceVoter(ctx, follower.coord.RaftID(), "", "raft-n4", "10.0.4.1:7000"))
	require.Error(t, leader.coord.ReplaceVoter(ctx, follower.coord.RaftID(), follower.coord.RaftID(), "raft-n4", "10.0.4.1:7000"))
	require.Error(t, leader.coord.ReplaceVoter(ctx, follower.coord.RaftID(), "n4", "", "10.0.4.1:7000"))
	require.Error(t, leader.coord.ReplaceVoter(ctx, leader.coord.RaftID(), "n4", "raft-n4", "10.0.4.1:7000"))
	require.Error(t, leader.coord.ReplaceVoter(ctx, "missing", "n4", "raft-n4", "10.0.4.1:7000"))
	require.Error(t, leader.coord.ReplaceVoter(ctx, follower.coord.RaftID(), leader.coord.RaftID(), leader.raddr, leader.addr))

	// If the replacement learner is unreachable and ctx expires while waiting
	// for catch-up, ReplaceVoter must abort BEFORE removing oldID.
	shortCtx, shortCancel := context.WithTimeout(ctx, 180*time.Millisecond)
	defer shortCancel()
	err := leader.coord.ReplaceVoter(shortCtx, follower.coord.RaftID(), "n-unreachable", "raft-unreachable", "10.0.9.1:7000")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	voters, err := leader.coord.VoterCount()
	require.NoError(t, err)
	require.Equal(t, 3, voters, "original 3 voters must remain intact when learner never catches up")

	cfg, err := leader.coord.Configuration()
	require.NoError(t, err)
	voterIDs := map[string]bool{}
	for _, srv := range cfg.Servers {
		if srv.Suffrage == raft.Voter {
			voterIDs[string(srv.ID)] = true
		}
	}
	require.True(t, voterIDs[follower.coord.RaftID()], "old voter must not be removed when learner catch-up fails")
	require.False(t, voterIDs["n-unreachable"], "unreachable learner must not be promoted")
}

func TestRaftPartitionedLeaderReportFailsVerifyLeader(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Use a 300ms LeaderLeaseTimeout so the partitioned old leader remains in
	// raft.Leader state when Report is called immediately after network
	// isolation; VerifyLeader must still reject it.
	clk := newTestClock()
	tc := &raftTestCluster{
		t:   t,
		clk: clk,
		sp:  raftcoord.NewStaticNet(clk),
	}
	tune := func(conf *raft.Config) {
		conf.HeartbeatTimeout = 300 * time.Millisecond
		conf.ElectionTimeout = 300 * time.Millisecond
		conf.LeaderLeaseTimeout = 300 * time.Millisecond
		conf.CommitTimeout = 5 * time.Millisecond
		conf.SnapshotThreshold = 1024
	}

	peers := make([]raftcoord.Peer, 0, 3)
	transports := make([]*raft.InmemTransport, 0, 3)
	for i := range 3 {
		id := fmt.Sprintf("n%d", i+1)
		raddr := "raft-part-" + id
		addr := fmt.Sprintf("10.1.%d.1:7000", i+1)
		_, trans := raftcoord.NewInmemTransport(raddr)
		transports = append(transports, trans)
		tc.nodes = append(tc.nodes, &raftNode{id: id, addr: addr, raddr: raddr, trans: trans})
		peers = append(peers, raftcoord.Peer{ID: id, RaftAddr: raddr, Addr: addr, Voter: true})
	}
	raftcoord.ConnectInmemTransports(transports...)

	for _, n := range tc.nodes {
		coord, err := tc.sp.Start(raftcoord.Config{
			ID:            n.id,
			Addr:          n.addr,
			RaftAddr:      n.raddr,
			Peers:         peers,
			InMemory:      true,
			Clock:         clk,
			RaftTransport: n.trans,
			TuneRaft:      tune,
		})
		require.NoError(t, err)
		n.coord = coord
	}
	t.Cleanup(func() {
		for _, n := range tc.nodes {
			if !n.killed && n.coord != nil {
				_ = n.coord.Close()
			}
		}
	})

	oldLeader := tc.waitLeader()

	// Sanity check: Report succeeds while leader has quorum.
	_, err := oldLeader.coord.Report(ctx, cluster.NodeReport{NodeID: oldLeader.id, BootID: "b-ok"})
	require.NoError(t, err)

	// Partition oldLeader from the remaining two voters.
	for _, n := range tc.nodes {
		if n != oldLeader {
			n.trans.Disconnect(oldLeader.trans.LocalAddr())
			oldLeader.trans.Disconnect(n.trans.LocalAddr())
		}
	}
	require.True(t, oldLeader.coord.IsLeader(), "partitioned leader should still have a valid local lease immediately after isolation")

	// Report on the partitioned old leader MUST fail with ErrNotLeader via
	// VerifyLeader rather than returning a stale lease while local lease state
	// has not yet expired.
	_, err = oldLeader.coord.Report(ctx, cluster.NodeReport{NodeID: "stale-node", BootID: "b-stale"})
	require.ErrorIs(t, err, cluster.ErrNotLeader)
	require.NotContains(t, oldLeader.coord.LatestReports(), "stale-node")

	// Remaining majority elects a new leader that accepts reports.
	var newLeader *raftNode
	require.Eventually(t, func() bool {
		for _, n := range tc.nodes {
			if n != oldLeader && n.coord.IsLeader() {
				newLeader = n
				return true
			}
		}
		return false
	}, 10*time.Second, 15*time.Millisecond)
	_, err = newLeader.coord.Report(ctx, cluster.NodeReport{NodeID: newLeader.id, BootID: "b-new"})
	require.NoError(t, err)
}

func TestRaftConcurrentProposeWatchAndCloseNoPanic(t *testing.T) {
	for iter := range 6 {
		clk := newTestClock()
		raddr := fmt.Sprintf("raft-close-%d", iter)
		_, trans := raftcoord.NewInmemTransport(raddr)
		coord, err := raftcoord.New(raftcoord.Config{
			ID:       "n1",
			Addr:     "10.2.0.1:7000",
			RaftAddr: raddr,
			Peers: []raftcoord.Peer{
				{ID: "n1", RaftAddr: raddr, Addr: "10.2.0.1:7000", Voter: true},
			},
			InMemory:      true,
			Clock:         clk,
			RaftTransport: trans,
			TuneRaft:      fastRaft,
		})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			return coord.IsLeader()
		}, 5*time.Second, 10*time.Millisecond)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)

		var (
			wg        sync.WaitGroup
			seq       atomic.Uint64
			committed atomic.Uint64
		)

		// Writers hammering Propose concurrently with Close.
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					n := seq.Add(1)
					tbl, err := coord.Propose(ctx, cluster.Command{
						Type: cluster.CmdRegisterNode,
						Node: cluster.NodeRow{
							ID:     fmt.Sprintf("node-%d", n%8),
							Addr:   fmt.Sprintf("10.2.1.%d:7000", n%8),
							BootID: fmt.Sprintf("boot-%d", n),
							Voter:  true,
						},
					})
					if err != nil {
						require.True(t,
							errors.Is(err, cluster.ErrNotLeader) || errors.Is(err, context.Canceled),
							"unexpected propose error during Close: %v", err,
						)
						return
					}
					committed.Store(tbl.Version)
				}
			}()
		}

		// Watchers that must unblock cleanly without panicking when Close runs.
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var after uint64
				for {
					tbl, err := coord.Watch(ctx, after)
					if err != nil {
						require.ErrorIs(t, err, context.Canceled)
						return
					}
					after = tbl.Version
				}
			}()
		}

		// Reporters calling Report concurrently with Close.
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					_, err := coord.Report(ctx, cluster.NodeReport{NodeID: "n1", BootID: "boot-1"})
					if err != nil {
						require.True(t,
							errors.Is(err, cluster.ErrNotLeader) || errors.Is(err, context.Canceled),
							"unexpected report error during Close: %v", err,
						)
						return
					}
				}
			}()
		}

		require.Eventually(t, func() bool {
			return committed.Load() >= 5
		}, 5*time.Second, 5*time.Millisecond)

		// Concurrent Close calls must be idempotent and never panic with
		// "close of closed channel" while FSM Apply is still active.
		var closeWG sync.WaitGroup
		closeWG.Add(2)
		go func() {
			defer closeWG.Done()
			require.NoError(t, coord.Close())
		}()
		go func() {
			defer closeWG.Done()
			require.NoError(t, coord.Close())
		}()
		closeWG.Wait()

		wg.Wait()
		cancel()

		require.False(t, coord.IsLeader())
		_, err = coord.Propose(context.Background(), cluster.Command{Type: cluster.CmdInit})
		require.ErrorIs(t, err, cluster.ErrNotLeader)
	}
}

func TestRaftProposeCmdAddEpochStampsLeaderClock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tc := newRaftTestCluster(t, 3)
	leader := tc.waitLeader()

	tbl, err := leader.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "10.0.1.1:7000", AZ: "az-a", BootID: "boot-1", Voter: true},
			{ID: "n2", Addr: "10.0.2.1:7000", AZ: "az-b", BootID: "boot-2", Voter: true},
			{ID: "n3", Addr: "10.0.3.1:7000", AZ: "az-c", BootID: "boot-3", Voter: true},
		},
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)

	shards := []cluster.WeightedShard{
		{ShardID: tbl.RunShardIDs[0], Weight: 100},
		{ShardID: tbl.RunShardIDs[1], Weight: 100},
	}

	// Spoofed LeaderNowMS=0 with insufficient lead time must be rejected using
	// the leader's stamped wall clock.
	_, err = leader.coord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdAddEpoch,
		StartMS:     tc.clk.NowMS() + 1000,
		LeaderNowMS: 0,
		EpochShards: shards,
	})
	require.ErrorIs(t, err, cluster.ErrClockSkewTooHigh)

	// Spoofed LeaderNowMS=1 with a small StartMS must also be rejected.
	_, err = leader.coord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdAddEpoch,
		StartMS:     100_000,
		LeaderNowMS: 1,
		EpochShards: shards,
	})
	require.ErrorIs(t, err, cluster.ErrClockSkewTooHigh)

	// Valid StartMS >= leader clock + MinEpochLeadMS succeeds even when the
	// caller leaves LeaderNowMS unset (leader stamps it before applying).
	tbl, err = leader.coord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdAddEpoch,
		StartMS:     tc.clk.NowMS() + cluster.MinEpochLeadMS,
		LeaderNowMS: 0,
		EpochShards: shards,
	})
	require.NoError(t, err)
	require.Len(t, tbl.Epochs, 2)
}

func TestRaftSetPeerAddrAndAddVoterWithAddr(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tc := newRaftTestCluster(t, 3)
	leader := tc.waitLeader()

	var followers []*raftNode
	for _, n := range tc.nodes {
		if n != leader {
			followers = append(followers, n)
		}
	}
	require.Len(t, followers, 2)

	// Follower rejects AddNonvoterWithAddr and AddVoterWithAddr with ErrNotLeader.
	require.ErrorIs(t, followers[0].coord.AddNonvoterWithAddr(ctx, "n4", "raft-n4", "10.0.4.1:7000"), cluster.ErrNotLeader)
	require.ErrorIs(t, followers[0].coord.AddVoterWithAddr(ctx, "n4", "raft-n4", "10.0.4.1:7000"), cluster.ErrNotLeader)

	// Start a fresh 4th node without proposing CmdRegisterNode for it.
	_, trans4 := raftcoord.NewInmemTransport("raft-n4")
	for _, n := range tc.nodes {
		n.trans.Connect(trans4.LocalAddr(), trans4)
		trans4.Connect(n.trans.LocalAddr(), n.trans)
	}
	n4Coord, err := raftcoord.New(raftcoord.Config{
		ID:            "n4",
		Addr:          "10.0.4.1:7000",
		RaftAddr:      "raft-n4",
		NoBootstrap:   true,
		InMemory:      true,
		Clock:         tc.clk,
		RaftTransport: trans4,
		TuneRaft:      fastRaft,
	})
	require.NoError(t, err)
	defer func() { _ = n4Coord.Close() }()

	// Add n4 via AddNonvoterWithAddr and promote via AddVoterWithAddr on leader;
	// register peer app address on followers via SetPeerAddr.
	require.NoError(t, leader.coord.AddNonvoterWithAddr(ctx, n4Coord.RaftID(), "raft-n4", "10.0.4.1:7000"))
	require.NoError(t, leader.coord.AddVoterWithAddr(ctx, n4Coord.RaftID(), "raft-n4", "10.0.4.1:7000"))
	for _, f := range followers {
		f.coord.SetPeerAddr("n4", "10.0.4.1:7000")
	}

	// Transfer leadership to n4 before any CmdRegisterNode exists for n4.
	require.NoError(t, leader.coord.Raft().LeadershipTransferToServer(raft.ServerID(n4Coord.RaftID()), raft.ServerAddress("raft-n4")).Error())

	require.Eventually(t, func() bool {
		if !n4Coord.IsLeader() {
			return false
		}
		if n4Coord.LeaderAddr() != "10.0.4.1:7000" {
			return false
		}
		for _, n := range tc.nodes {
			if n.coord.LeaderAddr() != "10.0.4.1:7000" {
				return false
			}
		}
		return true
	}, 10*time.Second, 15*time.Millisecond, "all peers must immediately resolve dynamically added voter's app RPC address")
}

func TestRaftLeaderTurnoverResetsGraceAndReports(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tc := newRaftTestCluster(t, 3)
	leader1 := tc.waitLeader()

	var other *raftNode
	for _, n := range tc.nodes {
		if n != leader1 {
			other = n
			break
		}
	}
	require.NotNil(t, other)

	// Record a heartbeat report on leader1 and advance past its initial grace window.
	_, err := leader1.coord.Report(ctx, cluster.NodeReport{NodeID: "n1", BootID: "boot-1"})
	require.NoError(t, err)
	require.Contains(t, leader1.coord.LatestReports(), "n1")
	grace1 := leader1.coord.LeaderGraceUntil()

	tc.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)

	// Transfer leadership from leader1 -> other -> leader1.
	require.NoError(t, leader1.coord.Raft().LeadershipTransferToServer(raft.ServerID(other.coord.RaftID()), raft.ServerAddress(other.raddr)).Error())
	require.Eventually(t, func() bool {
		return other.coord.IsLeader() && !leader1.coord.IsLeader()
	}, 10*time.Second, 10*time.Millisecond)
	require.Empty(t, leader1.coord.LatestReports(), "stepping down must immediately clear volatile reports")

	tc.clk.Advance(100 * time.Millisecond)

	require.NoError(t, other.coord.Raft().LeadershipTransferToServer(raft.ServerID(leader1.coord.RaftID()), raft.ServerAddress(leader1.raddr)).Error())
	require.Eventually(t, func() bool {
		return leader1.coord.IsLeader()
	}, 10*time.Second, 10*time.Millisecond)

	// Upon re-election in the new term, leader1 must have cleared volatile
	// reports and started a fresh grace window strictly past the current clock.
	require.Empty(t, leader1.coord.LatestReports())
	require.Greater(t, leader1.coord.LeaderGraceUntil(), tc.clk.MonoNow())
	require.Greater(t, leader1.coord.LeaderGraceUntil(), grace1)
}

func TestOnLoseLeadershipReturnsInfiniteGraceAndPreventsElectionBypass(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Unit check on CoordinatorLeaseBook: losing leadership fails closed via
	// GraceState() == (math.MaxInt64, false) and Snapshot().GraceUntil == math.MaxInt64
	// while keeping backward-compatible LeaderGraceUntil() == 0 for non-leader replicas.
	lb := cluster.NewCoordinatorLeaseBook(1*time.Second, 20*time.Millisecond)
	lb.OnBecomeLeader(10 * time.Second)
	grace, isLeader := lb.GraceState()
	require.True(t, isLeader)
	require.Equal(t, 11*time.Second+20*time.Millisecond, grace)

	lb.OnLoseLeadership()
	grace, isLeader = lb.GraceState()
	require.False(t, isLeader)
	require.Equal(t, time.Duration(math.MaxInt64), grace)
	snap := lb.Snapshot()
	require.False(t, snap.IsLeader)
	require.Equal(t, time.Duration(math.MaxInt64), snap.GraceUntil)
	require.Nil(t, snap.Reports)
	_, granted, _ := lb.RecordReport(nil, cluster.NodeReport{NodeID: "n1", BootID: "b1"}, 20*time.Second)
	require.False(t, granted, "RecordReport must reject reports while not leader")

	// Multi-node Raft check: rapid leadership flip T -> lose -> T+1 must not
	// allow a stale term-T decision to commit inside term-(T+1)'s grace window,
	// and a non-leader coordinator must fail closed in PlanElect and Step.
	tc := newRaftTestCluster(t, 3)
	leader1 := tc.waitLeader()
	var other *raftNode
	for _, n := range tc.nodes {
		if n != leader1 {
			other = n
			break
		}
	}
	require.NotNil(t, other)

	initNodes := []cluster.NodeRow{
		{ID: "n1", Addr: "10.0.1.1:7000", AZ: "az-a", BootID: "boot-1", Voter: true},
		{ID: "n2", Addr: "10.0.2.1:7000", AZ: "az-b", BootID: "boot-2", Voter: true},
		{ID: "n3", Addr: "10.0.3.1:7000", AZ: "az-c", BootID: "boot-3", Voter: true},
	}
	tbl, err := leader1.coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        initNodes,
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	shard, _ := tbl.Shard(tbl.RunShardIDs[0])

	// Advance past initial grace window on leader1 and capture its leader term.
	tc.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)
	oldTerm, _, oldSnap, ok := leader1.coord.LeaderSnapshot()
	require.True(t, ok)
	require.True(t, oldSnap.IsLeader)

	// Non-leader follower must fail closed in LeaderSnapshot, GraceState, and PlanElect.
	_, _, followerSnap, followerOK := other.coord.LeaderSnapshot()
	require.False(t, followerOK)
	require.Equal(t, time.Duration(math.MaxInt64), followerSnap.GraceUntil)
	fGrace, fIsLeader := other.coord.LeaseBook().GraceState()
	require.False(t, fIsLeader)
	require.Equal(t, time.Duration(math.MaxInt64), fGrace)

	followerCtrl := cluster.NewController(other.coord, cluster.ControllerConfig{Clock: tc.clk})
	require.Empty(t, followerCtrl.PlanElect(ctx, tbl, map[string]cluster.NodeReportState{}, tc.clk.MonoNow()+time.Hour))

	// Flip leadership: leader1 -> other -> leader1 (new term).
	require.NoError(t, leader1.coord.Raft().LeadershipTransferToServer(raft.ServerID(other.coord.RaftID()), raft.ServerAddress(other.raddr)).Error())
	require.Eventually(t, func() bool {
		return other.coord.IsLeader() && !leader1.coord.IsLeader()
	}, 10*time.Second, 10*time.Millisecond)

	// While leader1 is stepped down, GraceState fails closed with math.MaxInt64.
	lostGrace, lostLeader := leader1.coord.LeaseBook().GraceState()
	require.False(t, lostLeader)
	require.Equal(t, time.Duration(math.MaxInt64), lostGrace)

	tc.clk.Advance(100 * time.Millisecond)
	require.NoError(t, other.coord.Raft().LeadershipTransferToServer(raft.ServerID(leader1.coord.RaftID()), raft.ServerAddress(leader1.raddr)).Error())
	require.Eventually(t, func() bool {
		return leader1.coord.IsLeader()
	}, 10*time.Second, 10*time.Millisecond)

	newTerm, _, newSnap, newOK := leader1.coord.LeaderSnapshot()
	require.True(t, newOK)
	require.Greater(t, newTerm, oldTerm)
	require.Greater(t, newSnap.GraceUntil, tc.clk.MonoNow())

	// A stale ProposeForTerm from oldTerm MUST be rejected with ErrNotLeader
	// even though leader1 is leader again in newTerm (inside newTerm's grace window!).
	followerID := shard.Replicas[1]
	_, err = leader1.coord.ProposeForTerm(ctx, oldTerm, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         shard.ShardID,
		ExpectedEpoch:   shard.Epoch,
		NodeID:          followerID,
		CandidateBootID: tbl.Nodes[followerID].BootID,
		CandidateTerm:   shard.Term,
		NewInSync:       []string{followerID},
	})
	require.ErrorIs(t, err, cluster.ErrNotLeader)

	// And Controller.Step inside newTerm's grace window must NOT elect even with empty reports.
	ctrl1 := cluster.NewController(leader1.coord, cluster.ControllerConfig{Clock: tc.clk})
	require.NoError(t, ctrl1.Step(ctx))
	after, _ := leader1.coord.Table().Shard(shard.ShardID)
	require.Equal(t, shard.Primary, after.Primary)
}

func TestCloseTransfersLeadershipFast(t *testing.T) {
	// Use a long ElectionTimeout (3s) so an ungraceful leader shutdown would
	// take ~3s+ to elect a new leader, while graceful LeadershipTransfer on
	// Close() hands off leadership well within 1500ms.
	slowElectionRaft := func(conf *raft.Config) {
		conf.HeartbeatTimeout = 3 * time.Second
		conf.ElectionTimeout = 3 * time.Second
		conf.LeaderLeaseTimeout = 1500 * time.Millisecond
		conf.CommitTimeout = 10 * time.Millisecond
		conf.SnapshotThreshold = 1024
	}

	tc := newRaftTestCluster(t, 3, func(cfg *raftcoord.Config) {
		cfg.TuneRaft = slowElectionRaft
	})
	leader := tc.waitLeader()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := leader.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: tc.nodes[0].addr, AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: tc.nodes[1].addr, AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: tc.nodes[2].addr, AZ: "az-c", BootID: "b3", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	// Wait for followers to apply version 1 so both are caught up.
	for _, n := range tc.nodes {
		tbl, watchErr := n.coord.Watch(ctx, 0)
		require.NoError(t, watchErr)
		require.Equal(t, uint64(1), tbl.Version)
	}

	// Non-leader TransferLeadership is a no-op.
	for _, n := range tc.nodes {
		if n != leader {
			require.NoError(t, n.coord.TransferLeadership(ctx))
			break
		}
	}

	// Closing the leader must transfer leadership cleanly and much faster than ElectionTimeout.
	start := time.Now()
	leader.killed = true
	require.NoError(t, leader.coord.Close())

	var newLeader *raftNode
	require.Eventually(t, func() bool {
		for _, n := range tc.nodes {
			if n.killed {
				continue
			}
			if n.coord.IsLeader() {
				newLeader = n
				return true
			}
		}
		return false
	}, 1500*time.Millisecond, 5*time.Millisecond, "new leader should be elected via LeadershipTransfer well before 3s ElectionTimeout")
	require.Less(t, time.Since(start), 1500*time.Millisecond)
	require.NotEqual(t, leader.id, newLeader.id)

	// Proposals succeed immediately on the new leader.
	tbl, err := newLeader.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:     "n4",
			Addr:   "10.0.4.1:7000",
			AZ:     "az-d",
			BootID: "b4",
		},
	})
	require.NoError(t, err)
	require.Contains(t, tbl.Nodes, "n4")

	// Calling Close() again on the already-closed leader is a safe no-op.
	require.NoError(t, leader.coord.Close())
}

// blockingTimeoutNowTransport wraps an InmemTransport and blocks TimeoutNow
// RPCs until releaseCh is closed, making LeadershipTransfer stall
// deterministically in tests without relying on network timing.
type blockingTimeoutNowTransport struct {
	*raft.InmemTransport
	entered   chan struct{}
	once      sync.Once
	releaseCh chan struct{}
}

func (b *blockingTimeoutNowTransport) TimeoutNow(
	id raft.ServerID,
	target raft.ServerAddress,
	args *raft.TimeoutNowRequest,
	resp *raft.TimeoutNowResponse,
) error {
	b.once.Do(func() { close(b.entered) })
	<-b.releaseCh
	return errors.New("TimeoutNow blocked by test")
}

func TestCloseImmediateSkipsLeadershipTransfer(t *testing.T) {
	// Wrap every node's transport so any LeadershipTransfer RPC blocks until
	// releaseCh is closed. CloseImmediate() must bypass TransferLeadership
	// completely (never invoking TimeoutNow) and shut down immediately.
	slowElectionRaft := func(conf *raft.Config) {
		conf.HeartbeatTimeout = 2 * time.Second
		conf.ElectionTimeout = 2 * time.Second
		conf.LeaderLeaseTimeout = 2 * time.Second
		conf.CommitTimeout = 10 * time.Millisecond
		conf.SnapshotThreshold = 1024
	}

	wrappers := make(map[string]*blockingTimeoutNowTransport)
	releaseCh := make(chan struct{})
	t.Cleanup(func() { close(releaseCh) })

	tc := newRaftTestCluster(t, 3, func(cfg *raftcoord.Config) {
		cfg.TuneRaft = slowElectionRaft
		cfg.ApplyTimeout = 2 * time.Second
		w := &blockingTimeoutNowTransport{
			InmemTransport: cfg.RaftTransport.(*raft.InmemTransport),
			entered:        make(chan struct{}),
			releaseCh:      releaseCh,
		}
		wrappers[cfg.ID] = w
		cfg.RaftTransport = w
	})
	leader := tc.waitLeader()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := leader.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: tc.nodes[0].addr, AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: tc.nodes[1].addr, AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: tc.nodes[2].addr, AZ: "az-c", BootID: "b3", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	for _, n := range tc.nodes {
		tbl, watchErr := n.coord.Watch(ctx, 0)
		require.NoError(t, watchErr)
		require.Equal(t, uint64(1), tbl.Version)
	}

	start := time.Now()
	leader.killed = true
	require.NoError(t, leader.coord.CloseImmediate())
	elapsed := time.Since(start)

	require.Less(t, elapsed, 500*time.Millisecond, "CloseImmediate must not block on Raft LeadershipTransfer")
	select {
	case <-wrappers[leader.id].entered:
		t.Fatalf("CloseImmediate unexpectedly attempted TimeoutNow leadership transfer")
	default:
	}
	require.Equal(t, "Shutdown", leader.coord.RaftStats().State)

	// Subsequent Close / CloseImmediate calls are safe no-ops returning the cached error.
	require.NoError(t, leader.coord.Close())
	require.NoError(t, leader.coord.CloseImmediate())

	// Close remaining nodes cleanly without hitting the blocked TimeoutNow.
	for _, n := range tc.nodes {
		if !n.killed {
			n.killed = true
			require.NoError(t, n.coord.CloseImmediate())
		}
	}
}

func TestCloseConcurrentWaitsForShutdown(t *testing.T) {
	// Stall TimeoutNow inside the first Close() call so shutdown stays
	// in-flight deterministically. Concurrent Close() / CloseImmediate()
	// callers MUST block until the first Close() finishes shutting down Raft,
	// rather than returning nil prematurely.
	slowElectionRaft := func(conf *raft.Config) {
		conf.HeartbeatTimeout = 2 * time.Second
		conf.ElectionTimeout = 2 * time.Second
		conf.LeaderLeaseTimeout = 2 * time.Second
		conf.CommitTimeout = 10 * time.Millisecond
		conf.SnapshotThreshold = 1024
	}

	wrappers := make(map[string]*blockingTimeoutNowTransport)
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	t.Cleanup(release)

	tc := newRaftTestCluster(t, 3, func(cfg *raftcoord.Config) {
		cfg.TuneRaft = slowElectionRaft
		cfg.ApplyTimeout = 2 * time.Second
		w := &blockingTimeoutNowTransport{
			InmemTransport: cfg.RaftTransport.(*raft.InmemTransport),
			entered:        make(chan struct{}),
			releaseCh:      releaseCh,
		}
		wrappers[cfg.ID] = w
		cfg.RaftTransport = w
	})
	leader := tc.waitLeader()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := leader.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: tc.nodes[0].addr, AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: tc.nodes[1].addr, AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: tc.nodes[2].addr, AZ: "az-c", BootID: "b3", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	for _, n := range tc.nodes {
		tbl, watchErr := n.coord.Watch(ctx, 0)
		require.NoError(t, watchErr)
		require.Equal(t, uint64(1), tbl.Version)
	}
	curVersion := leader.coord.Table().Version

	leader.killed = true
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- leader.coord.Close()
	}()

	// Wait until the first Close() is deterministically blocked inside TransferLeadership.
	select {
	case <-wrappers[leader.id].entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first Close() to enter LeadershipTransfer")
	}

	type callerResult struct {
		err      error
		state    string
		watchErr error
	}
	results := make(chan callerResult, 2)
	runConcurrent := func(fn func() error) {
		err := fn()
		state := leader.coord.RaftStats().State
		watchCtx, watchCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		_, watchErr := leader.coord.Watch(watchCtx, curVersion)
		watchCancel()
		results <- callerResult{
			err:      err,
			state:    state,
			watchErr: watchErr,
		}
	}

	go runConcurrent(leader.coord.Close)
	go runConcurrent(leader.coord.CloseImmediate)

	// Neither concurrent caller may return while the first Close() is still blocked.
	select {
	case res := <-results:
		t.Fatalf("concurrent Close caller returned before shutdown completed (state=%q err=%v)", res.state, res.err)
	case <-time.After(150 * time.Millisecond):
	}

	// Unblock TransferLeadership so the first Close() completes shutdown.
	release()

	for range 2 {
		select {
		case res := <-results:
			require.NoError(t, res.err)
			require.Equal(t, "Shutdown", res.state, "concurrent Close caller returned before Raft shutdown completed")
			require.ErrorIs(t, res.watchErr, context.Canceled, "concurrent Close caller returned before coordinator marked closed")
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for concurrent Close caller to return")
		}
	}
	require.NoError(t, <-firstDone)

	for _, n := range tc.nodes {
		if !n.killed {
			n.killed = true
			require.NoError(t, n.coord.CloseImmediate())
		}
	}
}

func TestRaftCoordinatorGetAuthoritativeTable(t *testing.T) {
	tc := newRaftTestCluster(t, 3)
	leader := tc.waitLeader()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	initTbl, err := leader.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: tc.nodes[0].addr, AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: tc.nodes[1].addr, AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: tc.nodes[2].addr, AZ: "az-c", BootID: "b3", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
		NumKVShards:  2,
	})
	require.NoError(t, err)

	// Leader returns linearizable authoritative table matching committed version.
	got, err := leader.coord.GetAuthoritativeTable(ctx)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, initTbl.Version, got.Version)

	// Followers MUST reject GetAuthoritativeTable with ErrNotLeader.
	for _, n := range tc.nodes {
		if n.id == leader.id {
			continue
		}
		_, ferr := n.coord.GetAuthoritativeTable(ctx)
		require.ErrorIs(t, ferr, cluster.ErrNotLeader)
	}
}
