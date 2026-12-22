package raftcoord

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

type debugTestNode struct {
	id    string
	addr  string
	raddr string
	trans *raft.InmemTransport
	coord *RaftCoordinator
}

type debugTestCluster struct {
	t     *testing.T
	clk   *testMonoClock
	sp    *StaticNet
	nodes []*debugTestNode
}

func newDebugTestCluster(t *testing.T, count int, cfgOpts ...func(*Config)) *debugTestCluster {
	t.Helper()
	clk := newTestMonoClock()
	tc := &debugTestCluster{t: t, clk: clk, sp: NewStaticNet(clk)}

	peers := make([]Peer, 0, count)
	transports := make([]*raft.InmemTransport, 0, count)
	for i := range count {
		id := fmt.Sprintf("n%d", i+1)
		raddr := "raft-" + id
		addr := fmt.Sprintf("10.10.%d.1:7000", i+1)
		_, trans := NewInmemTransport(raddr)
		transports = append(transports, trans)
		tc.nodes = append(tc.nodes, &debugTestNode{
			id:    id,
			addr:  addr,
			raddr: raddr,
			trans: trans,
		})
		peers = append(peers, Peer{
			ID:       id,
			RaftAddr: raddr,
			Addr:     addr,
			Voter:    true,
		})
	}
	ConnectInmemTransports(transports...)

	for _, n := range tc.nodes {
		cfg := Config{
			ID:            n.id,
			Addr:          n.addr,
			RaftAddr:      n.raddr,
			Peers:         peers,
			InMemory:      true,
			Clock:         clk,
			RaftTransport: n.trans,
			TuneRaft:      fastInternalRaft,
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
			if n.coord != nil {
				_ = n.coord.Close()
			}
		}
	})
	return tc
}

func (tc *debugTestCluster) waitLeader() *debugTestNode {
	tc.t.Helper()
	var leader *debugTestNode
	require.Eventually(tc.t, func() bool {
		leader = nil
		for _, n := range tc.nodes {
			if n.coord.IsLeader() {
				leader = n
				break
			}
		}
		if leader == nil {
			return false
		}
		for _, n := range tc.nodes {
			if n.coord.Leader() != leader.id {
				return false
			}
		}
		return true
	}, 10*time.Second, 15*time.Millisecond, "timed out waiting for Raft leader")
	return leader
}

func startReadLoop(t *testing.T, fn func()) {
	t.Helper()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			fn()
			time.Sleep(time.Millisecond)
		}
	}()
	t.Cleanup(func() {
		close(stop)
		wg.Wait()
	})
}

func TestDebugRaftStatsSingleNode(t *testing.T) {
	ctx := context.Background()
	tc := newDebugTestCluster(t, 1)
	lead := tc.waitLeader()

	tbl, err := lead.coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		RF:           1,
		NumRunShards: 2,
		Nodes: []cluster.NodeRow{{
			ID:     lead.id,
			Addr:   lead.addr,
			AZ:     "us-east-1a",
			BootID: "boot-n1",
			Voter:  true,
		}},
		LeaseTTLMS: 1500,
		MaxDriftMS: 20,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), tbl.Version)

	require.Equal(t, lead.id, lead.coord.Leader())
	members, err := lead.coord.Members()
	require.NoError(t, err)
	require.Equal(t, []Member{{
		ID:       lead.coord.RaftID(),
		RaftAddr: lead.raddr,
		Addr:     lead.addr,
		Suffrage: raft.Voter.String(),
		Voter:    true,
	}}, members)

	st := lead.coord.RaftStats()
	require.Equal(t, lead.id, st.NodeID)
	require.Equal(t, raft.Leader.String(), st.State)
	require.GreaterOrEqual(t, st.Term, uint64(1))
	require.GreaterOrEqual(t, st.LastLogIndex, uint64(1))
	require.GreaterOrEqual(t, st.LastLogTerm, uint64(1))
	require.GreaterOrEqual(t, st.CommitIndex, uint64(1))
	require.GreaterOrEqual(t, st.AppliedIndex, uint64(1))
	require.Equal(t, uint64(1), st.FSMTableVersion)
	require.Equal(t, lead.id, st.LeaderID)
	require.Equal(t, lead.addr, st.LeaderAddr)
	require.Equal(t, int64(0), st.LastContactMS)
	require.Equal(t, 0, st.NumPeers)
	require.Equal(t, 1, st.Voters)
	require.Equal(t, 0, st.NonVoters)
	require.Equal(t, members, st.Members)
	require.Empty(t, st.MembersError)
	require.Equal(t, raft.Leader.String(), st.Stats["state"])

	raw, err := json.Marshal(st)
	require.NoError(t, err)
	var decoded RaftStats
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, st, decoded)

	// Without Join seeds configured, DiscoverRound returns Configured=false.
	disc := lead.coord.DiscoverRound(ctx)
	require.False(t, disc.Configured)
	require.Empty(t, disc.Seeds)
	require.Empty(t, disc.Replies)
	require.Empty(t, disc.Error)
}

func TestDebugRaftStatsThreeNodeClusterAndNonVoter(t *testing.T) {
	ctx := context.Background()
	tc := newDebugTestCluster(t, 3)
	for _, n := range tc.nodes {
		node := n
		startReadLoop(t, func() {
			_ = node.coord.RaftStats()
			_, _ = node.coord.Members()
			_ = node.coord.Leader()
			_ = node.coord.DebugReports()
		})
	}
	lead := tc.waitLeader()

	// Add a 4th non-voting learner so Voters and NonVoters are both verified.
	_, learnerTrans := NewInmemTransport("raft-n4")
	for _, n := range tc.nodes {
		n.trans.Connect(learnerTrans.LocalAddr(), learnerTrans)
		learnerTrans.Connect(n.trans.LocalAddr(), n.trans)
	}
	learnerCoord, err := New(Config{
		ID:            "n4",
		Addr:          "10.10.4.1:7000",
		RaftAddr:      "raft-n4",
		NoBootstrap:   true,
		InMemory:      true,
		Clock:         tc.clk,
		RaftTransport: learnerTrans,
		TuneRaft:      fastInternalRaft,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = learnerCoord.Close() })

	require.NoError(t, lead.coord.AddNonvoterWithAddr(ctx, learnerCoord.RaftID(), "raft-n4", "10.10.4.1:7000"))

	wantMembers := []Member{
		{ID: tc.nodes[0].coord.RaftID(), RaftAddr: "raft-n1", Addr: "10.10.1.1:7000", Suffrage: raft.Voter.String(), Voter: true},
		{ID: tc.nodes[1].coord.RaftID(), RaftAddr: "raft-n2", Addr: "10.10.2.1:7000", Suffrage: raft.Voter.String(), Voter: true},
		{ID: tc.nodes[2].coord.RaftID(), RaftAddr: "raft-n3", Addr: "10.10.3.1:7000", Suffrage: raft.Voter.String(), Voter: true},
		{ID: learnerCoord.RaftID(), RaftAddr: "raft-n4", Addr: "10.10.4.1:7000", Suffrage: raft.Nonvoter.String(), Voter: false},
	}

	require.Eventually(t, func() bool {
		for _, n := range tc.nodes {
			st := n.coord.RaftStats()
			if st.Voters != 3 || st.NonVoters != 1 || len(st.Members) != 4 {
				return false
			}
		}
		return learnerCoord.Leader() == lead.id
	}, 5*time.Second, 15*time.Millisecond)

	for _, n := range tc.nodes {
		st := n.coord.RaftStats()
		require.Equal(t, n.id, st.NodeID)
		require.Equal(t, lead.id, st.LeaderID)
		require.Equal(t, lead.addr, st.LeaderAddr)
		require.Empty(t, st.MembersError)
		require.Equal(t, 3, st.Voters)
		require.Equal(t, 1, st.NonVoters)
		require.Equal(t, 2, st.NumPeers)
		if n == lead {
			require.Equal(t, raft.Leader.String(), st.State)
			require.Equal(t, int64(0), st.LastContactMS)
			require.Equal(t, wantMembers, st.Members)
		} else {
			require.Equal(t, raft.Follower.String(), st.State)
			require.GreaterOrEqual(t, st.LastContactMS, int64(0))
			require.Len(t, st.Members, 4)
		}
	}

	lst := learnerCoord.RaftStats()
	require.Equal(t, "n4", lst.NodeID)
	require.Equal(t, raft.Follower.String(), lst.State)
	require.Equal(t, lead.id, lst.LeaderID)
	require.Equal(t, 3, lst.Voters)
	require.Equal(t, 1, lst.NonVoters)
	require.Equal(t, 0, lst.NumPeers)
}

func TestDebugReportsFreshExpiredAndShardTelemetry(t *testing.T) {
	ctx := context.Background()
	tc := newDebugTestCluster(t, 3, func(cfg *Config) {
		cfg.LeaseTTL = 1500 * time.Millisecond
		cfg.MaxDrift = 20 * time.Millisecond
	})
	lead := tc.waitLeader()

	var follower *debugTestNode
	for _, n := range tc.nodes {
		if n != lead {
			follower = n
			break
		}
	}
	require.NotNil(t, follower)

	_, err := lead.coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		RF:           2,
		NumRunShards: 2,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "10.10.1.1:7000", AZ: "us-east-1a", BootID: "boot-n1", Voter: true},
			{ID: "n2", Addr: "10.10.2.1:7000", AZ: "us-east-1b", BootID: "boot-n2", Voter: true},
			{ID: "n3", Addr: "10.10.3.1:7000", AZ: "us-east-1c", BootID: "boot-n3", Voter: true},
		},
		LeaseTTLMS: 1500,
		MaxDriftMS: 20,
	})
	require.NoError(t, err)

	degradedTrue := true
	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type:     cluster.CmdSetNodeDegraded,
		NodeID:   "n2",
		Degraded: &degradedTrue,
	})
	require.NoError(t, err)

	drainTrue := true
	tbl, err := lead.coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdSetNodeDegraded,
		NodeID: "n3",
		Drain:  &drainTrue,
	})
	require.NoError(t, err)

	// Send heartbeat reports from n1 and n2 (leaving n3 unreported).
	_, err = lead.coord.Report(ctx, cluster.NodeReport{
		NodeID:            "n1",
		BootID:            "boot-n1",
		SentMono:          tc.clk.MonoNow(),
		KnownTableVersion: tbl.Version,
		DiskFreeBytes:     100 << 20,
		DiskTotalBytes:    500 << 20,
		Shards: map[uint32]cluster.ShardReport{
			5: {
				ShardID:            5,
				Epoch:              2,
				Term:               7,
				LastTerm:           7,
				DurableLSN:         42,
				AppliedLSN:         41,
				CommittedLSN:       40,
				Role:               "follower",
				Open:               true,
				TermBarrierDurable: false,
				NeedsCatchup:       true,
				KeptData:           true,
				LocalApplyP99US:    320,
				DiskReadP99US:      150,
				QueueDepth:         4,
			},
			1: {
				ShardID:            1,
				Epoch:              3,
				Term:               9,
				LastTerm:           9,
				DurableLSN:         100,
				AppliedLSN:         99,
				CommittedLSN:       98,
				Role:               "primary",
				Open:               true,
				TermBarrierDurable: true,
				NeedsCatchup:       false,
				LocalApplyP99US:    210,
				DiskReadP99US:      80,
				QueueDepth:         2,
				FollowerAckP99US:   map[string]uint64{"n2": 450, "n3": 610},
			},
		},
	})
	require.NoError(t, err)

	_, err = lead.coord.Report(ctx, cluster.NodeReport{
		NodeID:            "n2",
		BootID:            "boot-n2",
		SentMono:          tc.clk.MonoNow(),
		KnownTableVersion: tbl.Version,
	})
	require.NoError(t, err)

	tc.clk.Advance(500 * time.Millisecond)

	rep := lead.coord.DebugReports()
	require.Equal(t, lead.id, rep.NodeID)
	require.Equal(t, lead.id, rep.LeaderID)
	require.Equal(t, lead.addr, rep.LeaderAddr)
	require.True(t, rep.IsLeader)
	require.GreaterOrEqual(t, rep.LeaderForMS, int64(500))
	require.Positive(t, rep.GraceRemainingMS)
	require.Equal(t, int64(1500), rep.LeaseTTLMS)
	require.Equal(t, int64(20), rep.MaxDriftMS)
	require.Equal(t, tbl.Version, rep.TableVersion)
	require.Len(t, rep.Nodes, 3)

	n1 := rep.Nodes[0]
	require.Equal(t, "n1", n1.NodeID)
	require.Equal(t, "boot-n1", n1.BootID)
	require.Equal(t, "10.10.1.1:7000", n1.Addr)
	require.Equal(t, "us-east-1a", n1.AZ)
	require.True(t, n1.Reported)
	require.Equal(t, int64(500), n1.AgeMS)
	require.Equal(t, int64(1020), n1.LeaseRemainingMS)
	require.True(t, n1.Alive)
	require.False(t, n1.Degraded)
	require.False(t, n1.Drain)
	require.True(t, n1.InRaft)
	require.True(t, n1.Voter)
	require.Equal(t, uint64(100<<20), n1.DiskFreeBytes)
	require.Equal(t, uint64(500<<20), n1.DiskTotalBytes)
	require.Equal(t, 2, n1.ShardCount)
	require.Len(t, n1.Shards, 2)
	// Shards must be sorted by ShardID.
	require.Equal(t, uint32(1), n1.Shards[0].ShardID)
	require.Equal(t, "primary", n1.Shards[0].Role)
	require.True(t, n1.Shards[0].Open)
	require.True(t, n1.Shards[0].TermBarrierDurable)
	require.False(t, n1.Shards[0].NeedsCatchup)
	require.False(t, n1.Shards[0].KeptData)
	require.Equal(t, uint64(100), n1.Shards[0].DurableLSN)
	require.Equal(t, uint64(99), n1.Shards[0].AppliedLSN)
	require.Equal(t, uint64(98), n1.Shards[0].CommittedLSN)
	require.Equal(t, uint64(210), n1.Shards[0].LocalApplyP99US)
	require.Equal(t, map[string]uint64{"n2": 450, "n3": 610}, n1.Shards[0].FollowerAckP99US)

	require.Equal(t, uint32(5), n1.Shards[1].ShardID)
	require.Equal(t, "follower", n1.Shards[1].Role)
	require.True(t, n1.Shards[1].NeedsCatchup)
	require.True(t, n1.Shards[1].KeptData)
	require.Equal(t, uint64(320), n1.Shards[1].LocalApplyP99US)

	// Mutating the returned map must not affect internal lease state.
	n1.Shards[0].FollowerAckP99US["n2"] = 99999
	repAgain := lead.coord.DebugReports()
	require.Equal(t, uint64(450), repAgain.Nodes[0].Shards[0].FollowerAckP99US["n2"])

	n2 := rep.Nodes[1]
	require.Equal(t, "n2", n2.NodeID)
	require.True(t, n2.Reported)
	require.True(t, n2.Alive)
	require.True(t, n2.Degraded)
	require.False(t, n2.Drain)
	require.Equal(t, 0, n2.ShardCount)

	n3 := rep.Nodes[2]
	require.Equal(t, "n3", n3.NodeID)
	require.Equal(t, "us-east-1c", n3.AZ)
	require.False(t, n3.Reported)
	require.False(t, n3.Alive)
	require.Equal(t, int64(0), n3.LeaseRemainingMS)
	require.True(t, n3.Drain)
	require.Equal(t, 0, n3.ShardCount)

	// JSON round-trip check.
	raw, err := json.Marshal(rep)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"kept_data":true`)
	require.NoError(t, err)
	var decoded ReportsDebug
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, rep, decoded)

	// Follower view: IsLeader=false and no reports populated, while table rows remain visible.
	require.Eventually(t, func() bool {
		return follower.coord.Table().Version == tbl.Version
	}, 5*time.Second, 15*time.Millisecond)
	frep := follower.coord.DebugReports()
	require.Equal(t, follower.id, frep.NodeID)
	require.Equal(t, lead.id, frep.LeaderID)
	require.Equal(t, lead.addr, frep.LeaderAddr)
	require.False(t, frep.IsLeader)
	require.Equal(t, int64(0), frep.LeaderForMS)
	require.Equal(t, int64(0), frep.GraceRemainingMS)
	require.Equal(t, tbl.Version, frep.TableVersion)
	require.Len(t, frep.Nodes, 3)
	for _, nr := range frep.Nodes {
		require.False(t, nr.Reported, nr.NodeID)
		require.False(t, nr.Alive, nr.NodeID)
		require.Equal(t, 0, nr.ShardCount, nr.NodeID)
		require.Empty(t, nr.Shards, nr.NodeID)
	}

	// Advance clock past lease expiry and verify Alive flips to false.
	tc.clk.Advance(2 * time.Second)
	expired := lead.coord.DebugReports()
	require.Equal(t, int64(0), expired.GraceRemainingMS)
	require.True(t, expired.Nodes[0].Reported)
	require.False(t, expired.Nodes[0].Alive)
	require.Equal(t, int64(0), expired.Nodes[0].LeaseRemainingMS)
	require.Equal(t, int64(2500), expired.Nodes[0].AgeMS)
}

type spyDiscoveryClient struct {
	base      DiscoveryClient
	joinCalls atomic.Int64
}

func (s *spyDiscoveryClient) Discover(ctx context.Context, addr string) (DiscoverReply, error) {
	return s.base.Discover(ctx, addr)
}

func (s *spyDiscoveryClient) Join(ctx context.Context, addr string, req JoinRequest) (JoinReply, error) {
	s.joinCalls.Add(1)
	return s.base.Join(ctx, addr, req)
}

func TestDebugDiscoverRoundNonMutating(t *testing.T) {
	ctx := context.Background()
	h := newDiscHarness(t)
	n0 := h.startNode("n0", "10.0.0.10", "raft-n0", nil)
	n1 := h.startNode("n1", "10.0.0.11", "raft-n1", nil)
	n2 := h.startNode("n2", "10.0.0.12", "raft-n2", nil)
	h.waitMembers(map[string]bool{"n0": true, "n1": true, "n2": true})
	lead := h.waitLeader()

	// Cluster member probing seeds observes all 3 clustered peers sorted by addr.
	disc := n0.coord.DiscoverRound(ctx)
	require.True(t, disc.Configured)
	require.Equal(t, []string{"seeds.statestore.local:7000"}, disc.Seeds)
	require.Empty(t, disc.Error)
	require.Len(t, disc.Replies, 3)
	wantAddrs := []string{"10.0.0.10:7000", "10.0.0.11:7000", "10.0.0.12:7000"}
	wantIDs := []string{"n0", "n1", "n2"}
	for i, r := range disc.Replies {
		require.Equal(t, wantAddrs[i], r.Addr)
		require.Equal(t, wantIDs[i], r.Reply.ID)
		require.Equal(t, "raft-"+wantIDs[i], r.Reply.RaftAddr)
		require.True(t, r.Reply.InCluster, r.Addr)
		require.Equal(t, lead.id, r.Reply.Leader, r.Addr)
	}
	_ = n1
	_ = n2

	raw, err := json.Marshal(disc)
	require.NoError(t, err)
	var decoded DiscoveryDebug
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, disc, decoded)

	// An unclustered node calling DiscoverRound against seeds with BootstrapExpect=0
	// and a spy client must probe without joining or bootstrapping.
	h2 := newDiscHarness(t)
	p0 := h2.startNode("p0", "10.1.0.10", "raft-p0", func(cfg *Config) {
		cfg.BootstrapExpect = 0
		cfg.DiscoveryInterval = time.Hour
	})
	p1 := h2.startNode("p1", "10.1.0.11", "raft-p1", func(cfg *Config) {
		cfg.BootstrapExpect = 0
		cfg.DiscoveryInterval = time.Hour
	})
	spy := &spyDiscoveryClient{base: NewRPCDiscoveryClient(h2.net.Client("10.1.0.12:7000"))}
	lone := h2.startNode("p2", "10.1.0.12", "raft-p2", func(cfg *Config) {
		cfg.BootstrapExpect = 0
		cfg.DiscoveryInterval = time.Hour
		cfg.DiscoveryClient = spy
	})
	startReadLoop(t, func() { _ = lone.coord.DiscoverRound(ctx) })

	loneDisc := lone.coord.DiscoverRound(ctx)
	require.True(t, loneDisc.Configured)
	require.Empty(t, loneDisc.Error)
	require.Len(t, loneDisc.Replies, 3)
	for _, r := range loneDisc.Replies {
		require.False(t, r.Reply.InCluster, r.Addr)
	}
	require.Zero(t, spy.joinCalls.Load())
	require.False(t, lone.coord.InCluster())
	require.False(t, p0.coord.InCluster())
	require.False(t, p1.coord.InCluster())

	// Join seeds configured without a DiscoveryClient or Transport must be
	// rejected by New, while DiscoverRound itself stays nil-client safe.
	_, noClientTrans := NewInmemTransport("raft-noclient")
	_, err = New(Config{
		ID:                "noclient",
		Addr:              "10.2.0.1:7000",
		RaftAddr:          "raft-noclient",
		Join:              []string{"10.2.0.2:7000"},
		BootstrapExpect:   0,
		DiscoveryInterval: time.Hour,
		InMemory:          true,
		RaftTransport:     noClientTrans,
		TuneRaft:          fastInternalRaft,
	})
	require.ErrorContains(t, err, "Transport or DiscoveryClient")

	noClientCoord := &RaftCoordinator{
		cfg: Config{Join: []string{"10.2.0.2:7000"}},
	}
	noClientDisc := noClientCoord.DiscoverRound(ctx)
	require.True(t, noClientDisc.Configured)
	require.Equal(t, []string{"10.2.0.2:7000"}, noClientDisc.Seeds)
	require.NotEmpty(t, noClientDisc.Error)
	require.Empty(t, noClientDisc.Replies)
}

func TestDebugConcurrentCloseAndNilSafety(t *testing.T) {
	ctx := context.Background()

	// Nil receiver must never panic.
	var nilCoord *RaftCoordinator
	require.Equal(t, raft.Shutdown.String(), nilCoord.RaftStats().State)
	require.Equal(t, "", nilCoord.Leader())
	_, err := nilCoord.Members()
	require.Error(t, err)
	require.False(t, nilCoord.DebugReports().IsLeader)
	require.False(t, nilCoord.DiscoverRound(ctx).Configured)

	// Exercise concurrent inspection during and after Close for both InMemory
	// and BoltDB-backed coordinators.
	for _, inMem := range []bool{true, false} {
		name := "boltdb"
		if inMem {
			name = "inmem"
		}
		t.Run(name, func(t *testing.T) {
			clk := newTestMonoClock()
			_, trans := NewInmemTransport("raft-close-" + name)
			cfg := Config{
				ID:       "n1",
				Addr:     "10.20.0.1:7000",
				RaftAddr: "raft-close-" + name,
				Peers: []Peer{{
					ID:       "n1",
					RaftAddr: "raft-close-" + name,
					Addr:     "10.20.0.1:7000",
					Voter:    true,
				}},
				InMemory:      inMem,
				Clock:         clk,
				RaftTransport: trans,
				TuneRaft:      fastInternalRaft,
			}
			if !inMem {
				cfg.DataDir = t.TempDir()
			}
			coord, err := New(cfg)
			require.NoError(t, err)
			require.Eventually(t, coord.IsLeader, 5*time.Second, 15*time.Millisecond)

			stop := make(chan struct{})
			var wg sync.WaitGroup
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						select {
						case <-stop:
							return
						default:
						}
						_ = coord.RaftStats()
						_ = coord.DebugReports()
						_ = coord.DiscoverRound(ctx)
						_, _ = coord.Members()
						_ = coord.Leader()
					}
				}()
			}

			time.Sleep(20 * time.Millisecond)
			require.NoError(t, coord.Close())
			time.Sleep(20 * time.Millisecond)
			close(stop)
			wg.Wait()

			// Post-close calls remain safe and reflect shutdown state.
			st := coord.RaftStats()
			require.Equal(t, raft.Shutdown.String(), st.State)
			rep := coord.DebugReports()
			require.False(t, rep.IsLeader)
			disc := coord.DiscoverRound(ctx)
			require.False(t, disc.Configured)
		})
	}

	t.Run("discover_during_close", func(t *testing.T) {
		h := newDiscHarness(t)
		n := h.startNode("d0", "10.30.0.10", "raft-d0", func(cfg *Config) {
			cfg.BootstrapExpect = 0
			cfg.DiscoveryInterval = time.Hour
		})

		stop := make(chan struct{})
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					_ = n.coord.DiscoverRound(ctx)
				}
			}()
		}

		time.Sleep(15 * time.Millisecond)
		h.kill(n)
		time.Sleep(15 * time.Millisecond)
		close(stop)
		wg.Wait()

		disc := n.coord.DiscoverRound(ctx)
		require.True(t, disc.Configured)
		require.Equal(t, "coordinator closed", disc.Error)
		require.Empty(t, disc.Replies)
	})
}
