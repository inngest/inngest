package raftcoord

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

type autoReplaceStep struct {
	nodeID string
	stage  string
	voters int
}

type autoReplaceNode struct {
	id     string
	addr   string
	raddr  string
	az     string
	bootID string
	voter  bool
	trans  *raft.InmemTransport
	coord  *RaftCoordinator
	killed atomic.Bool
}

type autoReplaceCluster struct {
	t      *testing.T
	clk    sys.Clock
	nodes  []*autoReplaceNode
	stepMu sync.Mutex
	steps  []autoReplaceStep
	maxV   int
}

func stableAutoReplaceRaft(conf *raft.Config) {
	conf.HeartbeatTimeout = 200 * time.Millisecond
	conf.ElectionTimeout = 200 * time.Millisecond
	conf.LeaderLeaseTimeout = 150 * time.Millisecond
	conf.CommitTimeout = 5 * time.Millisecond
	conf.SnapshotThreshold = 1024
}

func newAutoReplaceCluster(
	t *testing.T,
	clk sys.Clock,
	specs []struct {
		id    string
		az    string
		voter bool
	},
	editCfg func(*Config),
) *autoReplaceCluster {
	t.Helper()
	if clk == nil {
		clk = sys.NewRealClock()
	}
	ac := &autoReplaceCluster{
		t:   t,
		clk: clk,
	}

	sp := NewStaticNet(clk)
	var bootstrapPeers []Peer
	var transports []*raft.InmemTransport
	for i, sp := range specs {
		raddr := "raft-" + sp.id
		addr := fmt.Sprintf("10.90.%d.1:7000", i+1)
		_, trans := NewInmemTransport(raddr)
		transports = append(transports, trans)
		n := &autoReplaceNode{
			id:     sp.id,
			addr:   addr,
			raddr:  raddr,
			az:     sp.az,
			bootID: "boot-" + sp.id,
			voter:  sp.voter,
			trans:  trans,
		}
		ac.nodes = append(ac.nodes, n)
		if sp.voter {
			bootstrapPeers = append(bootstrapPeers, Peer{
				ID:       sp.id,
				RaftAddr: raddr,
				Addr:     addr,
				Voter:    true,
			})
		}
	}
	ConnectInmemTransports(transports...)

	for _, n := range ac.nodes {
		nodeID := n.id
		cfg := Config{
			ID:                        n.id,
			Addr:                      n.addr,
			RaftAddr:                  n.raddr,
			InMemory:                  true,
			Clock:                     clk,
			RaftTransport:             n.trans,
			TuneRaft:                  stableAutoReplaceRaft,
			VoterReplaceAfter:         200 * time.Millisecond,
			VoterDeadAfter:            50 * time.Millisecond,
			VoterReplaceCheckInterval: 25 * time.Millisecond,
			OnVoterReplaceStep: func(stage string, voterCount int) {
				ac.stepMu.Lock()
				ac.steps = append(ac.steps, autoReplaceStep{
					nodeID: nodeID,
					stage:  stage,
					voters: voterCount,
				})
				if voterCount > ac.maxV {
					ac.maxV = voterCount
				}
				ac.stepMu.Unlock()
			},
		}
		if n.voter {
			cfg.Peers = bootstrapPeers
		} else {
			cfg.NoBootstrap = true
		}
		if editCfg != nil {
			editCfg(&cfg)
		}
		coord, err := sp.Start(cfg)
		require.NoError(t, err)
		n.coord = coord
	}

	t.Cleanup(func() {
		for _, n := range ac.nodes {
			if !n.killed.Load() && n.coord != nil {
				_ = n.coord.Close()
			}
		}
	})

	// Wait for initial voter leader, initialize routing table with all nodes,
	// and add non-voters to Raft.
	lead := ac.waitLeader()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	initNodes := make([]cluster.NodeRow, 0, len(ac.nodes))
	for _, n := range ac.nodes {
		initNodes = append(initNodes, cluster.NodeRow{
			ID:     n.id,
			Addr:   n.addr,
			AZ:     n.az,
			BootID: n.bootID,
			Voter:  n.voter,
		})
	}
	var err error
	require.Eventually(t, func() bool {
		lead = ac.waitLeader()
		_, err = lead.coord.Propose(ctx, cluster.Command{
			Type:          cluster.CmdInit,
			Nodes:         initNodes,
			RF:            2,
			NumRunShards:  3,
			NumIdemShards: 1,
		})
		return err == nil || errors.Is(err, cluster.ErrAlreadyExists)
	}, 10*time.Second, 25*time.Millisecond, "CmdInit failed: %v", err)

	for _, n := range ac.nodes {
		if n.voter {
			require.Eventually(t, n.coord.InCluster, 10*time.Second, 15*time.Millisecond, "voter %s must join cluster before test starts", n.id)
		} else {
			require.NoError(t, lead.coord.AddNonvoterWithAddr(ctx, n.coord.RaftID(), n.raddr, n.addr))
		}
		_, err := n.coord.Watch(ctx, 0)
		require.NoError(t, err)
	}
	return ac
}

func (ac *autoReplaceCluster) waitLeader() *autoReplaceNode {
	ac.t.Helper()
	var leader *autoReplaceNode
	require.Eventually(ac.t, func() bool {
		leader = nil
		for _, n := range ac.nodes {
			if !n.killed.Load() && n.coord.IsLeader() {
				leader = n
				break
			}
		}
		return leader != nil
	}, 10*time.Second, 15*time.Millisecond, "timed out waiting for Raft leader")
	return leader
}

func (ac *autoReplaceCluster) nodeByID(id string) *autoReplaceNode {
	for _, n := range ac.nodes {
		if n.id == id {
			return n
		}
	}
	ac.t.Fatalf("node %q not found", id)
	return nil
}

func (ac *autoReplaceCluster) kill(target *autoReplaceNode) {
	ac.t.Helper()
	target.killed.Store(true)
	for _, n := range ac.nodes {
		if n != target && !n.killed.Load() {
			n.trans.Disconnect(target.trans.LocalAddr())
			target.trans.Disconnect(n.trans.LocalAddr())
		}
	}
	require.NoError(ac.t, target.coord.Close())
}

func (ac *autoReplaceCluster) reportAllAlive(ctx context.Context, exclude ...string) {
	lead := ac.waitLeader()
	skip := map[string]bool{}
	for _, id := range exclude {
		skip[id] = true
	}
	for _, n := range ac.nodes {
		if n.killed.Load() || skip[n.id] {
			continue
		}
		_, _ = lead.coord.Report(ctx, cluster.NodeReport{
			NodeID:   n.id,
			BootID:   n.bootID,
			SentMono: ac.clk.MonoNow(),
		})
	}
}

// passLeaderFloor moves the test clock past the leader floor of the current
// leader.  every live node except exclude reports after each step.
func (ac *autoReplaceCluster) passLeaderFloor(ctx context.Context, exclude ...string) {
	ac.t.Helper()
	clk, ok := ac.clk.(*testMonoClock)
	require.True(ac.t, ok, "passLeaderFloor needs a test clock")
	passFloor(clk, ac.waitLeader().coord, func() { ac.reportAllAlive(ctx, exclude...) })
}

// passFloor moves clk past the leader floor of lead in steps of half of
// VoterDeadAfter and calls report after each step, so no live member looks
// dead.  then lead runs a few checks, which write LastSeenMS again.
func passFloor(clk *testMonoClock, lead *RaftCoordinator, report func()) {
	lead.autoReplaceMu.Lock()
	floor := lead.autoReplace.leaderFloor
	step := lead.autoReplace.deadAfter / 2
	check := lead.autoReplace.checkInterval
	lead.autoReplaceMu.Unlock()
	for moved := time.Duration(0); moved < floor; moved += step {
		clk.Advance(step)
		report()
	}
	for range 4 {
		clk.Advance(step)
		report()
		time.Sleep(2 * check)
	}
}

func (ac *autoReplaceCluster) votersOnLeader() (map[string]bool, *autoReplaceNode) {
	for _, n := range ac.nodes {
		if n.killed.Load() || !n.coord.IsLeader() {
			continue
		}
		cfg, err := n.coord.Configuration()
		if err != nil {
			continue
		}
		out := map[string]bool{}
		for _, srv := range cfg.Servers {
			if srv.Suffrage == raft.Voter {
				out[nodeIDOf(srv.ID)] = true
			}
		}
		return out, n
	}
	return nil, nil
}

func (ac *autoReplaceCluster) allMembersOnLeader() (map[string]raft.ServerSuffrage, *autoReplaceNode) {
	for _, n := range ac.nodes {
		if n.killed.Load() || !n.coord.IsLeader() {
			continue
		}
		cfg, err := n.coord.Configuration()
		if err != nil {
			continue
		}
		out := map[string]raft.ServerSuffrage{}
		for _, srv := range cfg.Servers {
			out[nodeIDOf(srv.ID)] = srv.Suffrage
		}
		return out, n
	}
	return nil, nil
}

// TestShipOfTheseusAutoVoterReplacement verifies end-to-end leader-driven
// automatic dead-voter replacement across two sequential permanent voter kills
// in a 5-node (3 voters + 2 non-voters across 3 AZs) cluster:
//   - Voter #1 (az-b) killed -> leader automatically promotes nv-b (az-b) via 3 -> 2 -> 3
//   - Voter #2 (az-c) killed -> quorum survives (2/3) and leader automatically promotes nv-c (az-c) via 3 -> 2 -> 3
//   - Voter count never exceeds 3, all 3 AZs remain represented, and Table.Nodes[id].Voter stays synced.
func TestShipOfTheseusAutoVoterReplacement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	specs := []struct {
		id    string
		az    string
		voter bool
	}{
		{id: "v-a", az: "az-a", voter: true},
		{id: "v-b", az: "az-b", voter: true},
		{id: "v-c", az: "az-c", voter: true},
		{id: "nv-b", az: "az-b", voter: false},
		{id: "nv-c", az: "az-c", voter: false},
	}

	clk := newTestMonoClock()
	ac := newAutoReplaceCluster(t, clk, specs, nil)
	if lead := ac.waitLeader(); lead.id != "v-a" {
		mdTransfer(t, lead, ac.nodeByID("v-a"))
	}

	// Start periodic heartbeats for all live nodes.  each tick moves the test
	// clock by less than VoterDeadAfter, so a live node never looks dead.
	hbCtx, hbCancel := context.WithCancel(ctx)
	var hbWG sync.WaitGroup
	hbWG.Add(1)
	go func() {
		defer hbWG.Done()
		ticker := time.NewTicker(15 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				clk.Advance(10 * time.Millisecond)
				for _, n := range ac.nodes {
					if n.killed.Load() || !n.coord.IsLeader() {
						continue
					}
					for _, peer := range ac.nodes {
						if peer.killed.Load() {
							continue
						}
						rctx, rcancel := context.WithTimeout(hbCtx, 200*time.Millisecond)
						_, _ = n.coord.Report(rctx, cluster.NodeReport{
							NodeID:   peer.id,
							BootID:   peer.bootID,
							SentMono: ac.clk.MonoNow(),
						})
						rcancel()
					}
					break
				}
			}
		}
	}()
	defer func() {
		hbCancel()
		hbWG.Wait()
	}()

	// Wait for all 5 nodes to have reported to the leader.
	require.Eventually(t, func() bool {
		lead := ac.waitLeader()
		return len(lead.coord.LatestReports()) == 5
	}, 5*time.Second, 20*time.Millisecond)
	ac.passLeaderFloor(ctx)

	// Step 1: Kill Voter #1 (v-b in az-b) permanently. Do NOT call ReplaceVoter manually.
	ac.kill(ac.nodeByID("v-b"))

	require.Eventually(t, func() bool {
		members, lead := ac.allMembersOnLeader()
		if lead == nil {
			return false
		}
		_, oldStillPresent := members["v-b"]
		return !oldStillPresent &&
			members["v-a"] == raft.Voter &&
			members["nv-b"] == raft.Voter &&
			members["v-c"] == raft.Voter &&
			members["nv-c"] == raft.Nonvoter
	}, 10*time.Second, 25*time.Millisecond, "leader must automatically replace dead voter v-b with az-b non-voter nv-b")

	// Verify 3 -> 2 -> 3 sequence, max voters <= 3, 3-AZ diversity, and Table.Nodes["nv-b"].Voter == true.
	var (
		first3 []autoReplaceStep
		maxV1  int
	)
	require.Eventually(t, func() bool {
		ac.stepMu.Lock()
		defer ac.stepMu.Unlock()
		if len(ac.steps) < 3 {
			return false
		}
		first3 = slices.Clone(ac.steps[:3])
		maxV1 = ac.maxV
		return true
	}, 5*time.Second, 15*time.Millisecond, "expected 3 voter replacement steps for first replacement")
	require.LessOrEqual(t, maxV1, 3, "voter count must never exceed 3")
	require.Equal(t, []string{"nonvoter_caught_up", "old_removed", "new_promoted"},
		[]string{first3[0].stage, first3[1].stage, first3[2].stage})
	require.Equal(t, []int{3, 2, 3},
		[]int{first3[0].voters, first3[1].voters, first3[2].voters})

	lead := ac.waitLeader()
	require.Eventually(t, func() bool {
		row, ok := lead.coord.Table().Node("nv-b")
		return ok && row.Voter
	}, 5*time.Second, 20*time.Millisecond, "Table.Nodes[nv-b].Voter must be synced to true")

	var dbg AutoVoterReplaceDebug
	require.Eventually(t, func() bool {
		dbg = lead.coord.AutoVoterReplaceDebug()
		return dbg.AutoReplacementsOK >= 1
	}, 5*time.Second, 15*time.Millisecond, "AutoReplacementsOK must reflect completed auto-replacement")
	require.True(t, dbg.Enabled)
	require.Zero(t, dbg.AutoReplacementsErr)
	require.Greater(t, dbg.LastVoterReplaceAt, int64(0))
	require.Empty(t, dbg.LastVoterReplaceErr)

	rs := lead.coord.RaftStats()
	require.NotNil(t, rs.AutoVoterReplace)
	require.Equal(t, dbg.AutoReplacementsOK, rs.AutoVoterReplace.AutoReplacementsOK)

	// Step 2: Kill Voter #2 (v-c in az-c) permanently! Quorum survives (2/3: v-a + nv-b),
	// and leader automatically promotes nv-c (az-c) via 3 -> 2 -> 3.
	ac.kill(ac.nodeByID("v-c"))

	require.Eventually(t, func() bool {
		members, curLead := ac.allMembersOnLeader()
		if curLead == nil {
			return false
		}
		_, oldStillPresent := members["v-c"]
		return !oldStillPresent &&
			len(members) == 3 &&
			members["v-a"] == raft.Voter &&
			members["nv-b"] == raft.Voter &&
			members["nv-c"] == raft.Voter
	}, 10*time.Second, 25*time.Millisecond, "leader must automatically replace dead voter v-c with az-c non-voter nv-c")

	var (
		allSteps []autoReplaceStep
		maxV2    int
	)
	require.Eventually(t, func() bool {
		ac.stepMu.Lock()
		defer ac.stepMu.Unlock()
		if len(ac.steps) < 6 {
			return false
		}
		allSteps = slices.Clone(ac.steps)
		maxV2 = ac.maxV
		return true
	}, 5*time.Second, 15*time.Millisecond, "expected 6 voter replacement steps across both replacements")
	require.LessOrEqual(t, maxV2, 3, "voter count must never exceed 3 across sequential replacements")
	require.Len(t, allSteps, 6)
	second3 := allSteps[3:6]
	require.Equal(t, []string{"nonvoter_caught_up", "old_removed", "new_promoted"},
		[]string{second3[0].stage, second3[1].stage, second3[2].stage})
	require.Equal(t, []int{3, 2, 3},
		[]int{second3[0].voters, second3[1].voters, second3[2].voters})

	// Verify all 3 AZs are still represented in the final 3-voter set and cluster still commits proposals.
	lead = ac.waitLeader()
	finalVoters, _ := ac.votersOnLeader()
	require.Equal(t, map[string]bool{"v-a": true, "nv-b": true, "nv-c": true}, finalVoters)

	finalAZs := map[string]bool{}
	tbl := lead.coord.Table()
	for id := range finalVoters {
		row, ok := tbl.Node(id)
		require.True(t, ok)
		require.True(t, row.Voter, "promoted voter %s must have Voter=true in Table", id)
		finalAZs[row.AZ] = true
	}
	require.Equal(t, map[string]bool{"az-a": true, "az-b": true, "az-c": true}, finalAZs,
		"all 3 AZs must remain represented after Ship of Theseus replacements")

	// Prove the transformed 3-voter cluster (v-a, nv-b, nv-c) can still commit proposals.
	nextTbl, err := lead.coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdSetNodeDegraded,
		NodeID: "v-a",
		Drain:  new(false),
	})
	require.NoError(t, err)
	for _, id := range []string{"v-a", "nv-b", "nv-c"} {
		got, err := ac.nodeByID(id).coord.Watch(ctx, nextTbl.Version-1)
		require.NoError(t, err)
		require.Equal(t, nextTbl.Version, got.Version)
	}
}

// TestAutoVoterReplaceSafetyNoHealthyNonVoter verifies that killing a voter
// when NO healthy non-voter exists MUST NOT remove the dead voter (voter set
// stays at 3, 2/3 quorum intact, and a rate-limited warning is logged).
func TestAutoVoterReplaceSafetyNoHealthyNonVoter(t *testing.T) {
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	handler := slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelInfo})
	prev := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	clk := newTestMonoClock()
	specs := []struct {
		id    string
		az    string
		voter bool
	}{
		{id: "v-a", az: "az-a", voter: true},
		{id: "v-b", az: "az-b", voter: true},
		{id: "v-c", az: "az-c", voter: true},
	}

	ac := newAutoReplaceCluster(t, clk, specs, func(cfg *Config) {
		cfg.VoterReplaceAfter = 200 * time.Millisecond
		cfg.VoterDeadAfter = 50 * time.Millisecond
		cfg.VoterReplaceCheckInterval = 20 * time.Millisecond
	})

	ac.reportAllAlive(ctx)
	lead := ac.waitLeader()
	var victim *autoReplaceNode
	for _, n := range ac.nodes {
		if n != lead {
			victim = n
			break
		}
	}
	require.NotNil(t, victim)
	ac.passLeaderFloor(ctx)

	ac.kill(victim)

	// Advance clock well past VoterDeadAfter + VoterReplaceAfter while refreshing surviving voters.
	for range 8 {
		clk.Advance(40 * time.Millisecond)
		ac.reportAllAlive(ctx)
		time.Sleep(30 * time.Millisecond)
	}

	// Dead voter must STILL be in the 3-voter configuration (never removed without replacement).
	lead = ac.waitLeader()
	voters, err := lead.coord.VoterCount()
	require.NoError(t, err)
	require.Equal(t, 3, voters, "must NOT remove dead voter when no healthy non-voter exists")

	members, _ := ac.allMembersOnLeader()
	require.Equal(t, raft.Voter, members[victim.id])

	dbg := lead.coord.AutoVoterReplaceDebug()
	require.Zero(t, dbg.AutoReplacementsOK)
	require.Contains(t, dbg.TrackedDeadVoters, victim.coord.RaftID())
	require.GreaterOrEqual(t, dbg.TrackedDeadVoters[victim.coord.RaftID()], int64(200))

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	require.Contains(t, logs, "no healthy non-voter available")
	require.Contains(t, logs, "raftcoord: leadership state changed")
}

// TestAutoVoterReplaceLeaderFailoverKeepsDeadTimeAndWaitsFloor first stops
// only the heartbeat reports of a voter that still answers Raft, and no
// replacement happens.  then it cuts the Raft transport of the voter and moves
// leadership more than once.  each new leader waits max(2*VoterDeadAfter,
// 30s) after it won its term, reads the dead time from LastSeenMS in the
// routing table, and replaces before its own timer reaches VoterReplaceAfter.
func TestAutoVoterReplaceLeaderFailoverKeepsDeadTimeAndWaitsFloor(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	const (
		replaceAfter = 40 * time.Second
		deadAfter    = 1 * time.Second
		step         = deadAfter / 4
	)
	seenRefresh := min(maxLastSeenRefresh, replaceAfter/2)
	floor := max(2*deadAfter, maxLastSeenRefresh)

	clk := newTestMonoClock()
	specs := []struct {
		id    string
		az    string
		voter bool
	}{
		{id: "v-a", az: "az-a", voter: true},
		{id: "v-b", az: "az-b", voter: true},
		{id: "v-c", az: "az-c", voter: true},
		{id: "nv-b", az: "az-b", voter: false},
	}
	ac := newAutoReplaceCluster(t, clk, specs, func(cfg *Config) {
		cfg.VoterReplaceAfter = replaceAfter
		cfg.VoterDeadAfter = deadAfter
		cfg.VoterReplaceCheckInterval = 20 * time.Millisecond
	})
	advance := func(d time.Duration, done func() bool, skip ...string) bool {
		for moved := time.Duration(0); moved < d; moved += step {
			clk.Advance(step)
			ac.reportAllAlive(ctx, skip...)
			time.Sleep(30 * time.Millisecond)
			if done != nil && done() {
				return true
			}
		}
		return done != nil && done()
	}

	ac.reportAllAlive(ctx)
	lead1 := ac.waitLeader()
	var victim, nextLead *autoReplaceNode
	for _, n := range ac.nodes {
		if !n.voter || n == lead1 {
			continue
		}
		if victim == nil {
			victim = n
		} else {
			nextLead = n
		}
	}
	require.NotNil(t, victim)
	require.NotNil(t, nextLead)
	ac.passLeaderFloor(ctx)

	// only the heartbeat reports stop.  Raft still reaches the victim.
	advance(replaceAfter+4*step, nil, victim.id)
	voters, _ := ac.votersOnLeader()
	require.True(t, voters[victim.id], "a voter that answers Raft must not be replaced")
	require.Empty(t, lead1.coord.AutoVoterReplaceDebug().TrackedDeadVoters)
	clk.Advance(seenRefresh)
	ac.reportAllAlive(ctx, victim.id)
	mdRequireLastSeen(t, mdLiveCoords(ac), victim.id, clk.NowMS())

	// cut Raft to the victim.  lead1 tracks it dead but does not reach
	// VoterReplaceAfter.
	for _, n := range ac.nodes {
		if n != victim {
			n.trans.Disconnect(victim.trans.LocalAddr())
			victim.trans.Disconnect(n.trans.LocalAddr())
		}
	}
	cutAt := clk.MonoNow()
	advance(replaceAfter-3*deadAfter, nil, victim.id)
	_, tracked := lead1.coord.AutoVoterReplaceDebug().TrackedDeadVoters[victim.coord.RaftID()]
	require.True(t, tracked, "lead1 must track the cut voter as dead")
	voters, _ = ac.votersOnLeader()
	require.True(t, voters[victim.id], "lead1 must not replace before VoterReplaceAfter")

	replaced := func() bool {
		voters, _ := ac.votersOnLeader()
		return voters != nil && !voters[victim.id]
	}
	// leadership moves before each new leader reaches its floor.  after the
	// last move the age of LastSeenMS alone is more than VoterReplaceAfter, so
	// only the floor stops the new leader from a replacement at once.
	from, to := lead1, nextLead
	var won time.Duration
	for {
		mdTransfer(t, from, to)
		won = clk.MonoNow()
		require.False(t, advance(floor-2*step, replaced, victim.id),
			"a new leader must not replace before max(2*VoterDeadAfter, 30s)")
		if won-cutAt >= replaceAfter+seenRefresh+step {
			break
		}
		from, to = to, from
	}
	require.True(t, advance(replaceAfter, replaced, victim.id),
		"the new leader must replace the voter once LastSeenMS shows it dead for VoterReplaceAfter")
	require.Less(t, clk.MonoNow()-won, replaceAfter,
		"the dead time must survive the leader change, so the new leader replaces before its own timer reaches VoterReplaceAfter")
	require.Positive(t, to.coord.AutoVoterReplaceDebug().AutoReplacementsOK)
}

// TestAutoVoterReplaceDisabled verifies DisableAutoVoterReplace: true completely
// disables automatic dead-voter replacement.
func TestAutoVoterReplaceDisabled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	clk := newTestMonoClock()
	specs := []struct {
		id    string
		az    string
		voter bool
	}{
		{id: "v-a", az: "az-a", voter: true},
		{id: "v-b", az: "az-b", voter: true},
		{id: "v-c", az: "az-c", voter: true},
		{id: "nv-b", az: "az-b", voter: false},
	}

	ac := newAutoReplaceCluster(t, clk, specs, func(cfg *Config) {
		cfg.DisableAutoVoterReplace = true
		cfg.VoterReplaceAfter = 100 * time.Millisecond
		cfg.VoterDeadAfter = 25 * time.Millisecond
		cfg.VoterReplaceCheckInterval = 15 * time.Millisecond
	})

	ac.reportAllAlive(ctx)
	lead := ac.waitLeader()
	require.False(t, lead.coord.AutoVoterReplaceDebug().Enabled)

	var victim *autoReplaceNode
	for _, n := range ac.nodes {
		if n.voter && n != lead {
			victim = n
			break
		}
	}
	require.NotNil(t, victim)
	ac.kill(victim)

	for range 6 {
		clk.Advance(100 * time.Millisecond)
		ac.reportAllAlive(ctx)
		time.Sleep(25 * time.Millisecond)
	}

	members, _ := ac.allMembersOnLeader()
	require.Equal(t, raft.Voter, members[victim.id], "dead voter must remain when DisableAutoVoterReplace=true")
	require.Equal(t, raft.Nonvoter, members["nv-b"], "non-voter must not be promoted when DisableAutoVoterReplace=true")
}

// TestDiscoverAddressReuseRestoresThreeVoters verifies the discover.go:347
// 3 -> 2 -> 3 fix: when a replacement node reuses a dead voter's Raft address
// (temporarily evicting the dead voter and dropping voters 3 -> 2), once the
// replacement node registers, reports heartbeats, and catches up, the leader
// automatically promotes it back to 3 voters.
func TestDiscoverAddressReuseRestoresThreeVoters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	h := newDiscHarness(t)
	fastAuto := func(cfg *Config) {
		cfg.VoterReplaceAfter = 200 * time.Millisecond
		cfg.VoterDeadAfter = 50 * time.Millisecond
		cfg.VoterReplaceCheckInterval = 20 * time.Millisecond
	}
	n0 := h.startNode("n0", "10.0.0.1", "raft-n0", fastAuto)
	n1 := h.startNode("n1", "10.0.0.2", "raft-n1", fastAuto)
	n2 := h.startNode("n2", "10.0.0.3", "raft-n2", fastAuto)
	h.waitMembers(map[string]bool{"n0": true, "n1": true, "n2": true})

	lead := h.waitLeader()
	var dead, keep *discNode
	for _, n := range []*discNode{n0, n1, n2} {
		if n == lead {
			continue
		}
		if dead == nil {
			dead = n
		} else {
			keep = n
		}
	}

	_, err := lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: lead.id, Addr: lead.addr, AZ: "az-a", BootID: "b0", Voter: true},
			{ID: keep.id, Addr: keep.addr, AZ: "az-b", BootID: "b1", Voter: true},
			{ID: dead.id, Addr: dead.addr, AZ: "az-c", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)

	// Advance past leader grace window, refresh keep's lease, and kill dead.
	h.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + time.Second)
	_, err = lead.coord.Report(ctx, cluster.NodeReport{NodeID: keep.id, BootID: "b1"})
	require.NoError(t, err)
	h.kill(dead)

	// Start replacement node n9 reusing dead's RaftAddr.
	// Leader evicts dead (3 -> 2) and adds n9 as a non-voter.
	n9 := h.startNode("n9", "10.0.0.9", dead.raddr, fastAuto)
	h.waitMembers(map[string]bool{
		lead.id: true,
		keep.id: true,
		"n9":    false,
	})

	// Register n9 in the routing table and report heartbeats so it becomes live.
	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "n9", Addr: n9.addr, AZ: "az-c", BootID: "b9", Voter: false},
	})
	require.NoError(t, err)
	_, err = n9.coord.Watch(ctx, 1)
	require.NoError(t, err)
	_, err = lead.coord.Report(ctx, cluster.NodeReport{NodeID: "n9", BootID: "b9"})
	require.NoError(t, err)

	// Leader must automatically promote caught-up n9 from 2 -> 3 voters!
	h.waitMembers(map[string]bool{
		lead.id: true,
		keep.id: true,
		"n9":    true,
	})

	require.Eventually(t, func() bool {
		row, ok := lead.coord.Table().Node("n9")
		return ok && row.Voter
	}, 5*time.Second, 20*time.Millisecond, "Table.Nodes[n9].Voter must be updated to true after 2->3 promotion")

	require.Eventually(t, func() bool {
		dbg := lead.coord.AutoVoterReplaceDebug()
		return dbg.AutoReplacementsOK >= 1 && dbg.AutoReplacementsErr == 0
	}, 5*time.Second, 15*time.Millisecond)
}

// TestAutoVoterReplaceAZDiversityPreference verifies that selectReplacementNonvoter
// strictly prefers a non-voter in an AZ missing from the remaining live voters,
// then tie-breaks by dead voter's AZ, then lexical NodeID.
func TestAutoVoterReplaceAZDiversityPreference(t *testing.T) {
	clk := newTestMonoClock()
	c := &RaftCoordinator{
		cfg:   Config{ID: "v-a"},
		clock: clk,
		addrs: map[raft.ServerID]string{},
	}

	now := clk.MonoNow()
	tbl := cluster.NewTable()
	tbl.Nodes = map[string]cluster.NodeRow{
		"v-a":        {ID: "v-a", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "b1", Voter: true},
		"v-b":        {ID: "v-b", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "b2", Voter: true},
		"v-c":        {ID: "v-c", Addr: "10.0.0.3:7000", AZ: "az-c", BootID: "b3", Voter: true},
		"nv-a-first": {ID: "nv-a-first", Addr: "10.0.0.4:7000", AZ: "az-a", BootID: "b4"},
		"nv-b-2":     {ID: "nv-b-2", Addr: "10.0.0.5:7000", AZ: "az-b", BootID: "b5"},
		"nv-b-1":     {ID: "nv-b-1", Addr: "10.0.0.6:7000", AZ: "az-b", BootID: "b6"},
		"nv-b-deg":   {ID: "nv-b-deg", Addr: "10.0.0.7:7000", AZ: "az-b", BootID: "b7", Degraded: true},
	}
	voters := []raft.Server{
		{ID: "v-a", Address: "raft-v-a", Suffrage: raft.Voter},
		{ID: "v-b", Address: "raft-v-b", Suffrage: raft.Voter},
		{ID: "v-c", Address: "raft-v-c", Suffrage: raft.Voter},
	}
	nonvoters := []raft.Server{
		{ID: "nv-a-first", Address: "raft-nv-a-first", Suffrage: raft.Nonvoter},
		{ID: "nv-b-2", Address: "raft-nv-b-2", Suffrage: raft.Nonvoter},
		{ID: "nv-b-1", Address: "raft-nv-b-1", Suffrage: raft.Nonvoter},
		{ID: "nv-b-deg", Address: "raft-nv-b-deg", Suffrage: raft.Nonvoter},
	}
	reports := map[string]cluster.NodeReportState{}
	for id, row := range tbl.Nodes {
		reports[id] = cluster.NodeReportState{
			Report:       cluster.NodeReport{NodeID: id, BootID: row.BootID},
			ReceivedMono: now,
		}
	}

	// Dead voter is v-b (az-b). Remaining voters are in az-a and az-c.
	// Even though nv-a-first is lexically earlier, nv-b-1 MUST win (missing AZ az-b, lexical tie-break over nv-b-2, ignoring degraded nv-b-deg).
	cands := c.selectReplacementNonvoters("v-b", voters, nonvoters, tbl, reports, now, 10*time.Second)
	require.NotEmpty(t, cands)
	cand := cands[0]
	require.Equal(t, "nv-b-1", cand.id)
	require.Equal(t, "az-b", cand.az)
	require.True(t, cand.missingAZ)

	// If nv-b-1 is stale (past deadAfter), nv-b-2 must win over nv-a-first.
	staleReports := maps.Clone(reports)
	r := staleReports["nv-b-1"]
	r.ReceivedMono = now - 15*time.Second
	staleReports["nv-b-1"] = r

	cands = c.selectReplacementNonvoters("v-b", voters, nonvoters, tbl, staleReports, now, 10*time.Second)
	require.NotEmpty(t, cands)
	cand = cands[0]
	require.Equal(t, "nv-b-2", cand.id)
}

// TestAutoVoterReplacePrunesRemovedNonvoter verifies that when a Raft non-voter
// is explicitly removed from the routing table (CmdRemoveNode during scale-down),
// the leader prunes it from the Raft configuration so Raft stops replicating to
// terminated non-voter addresses.
func TestAutoVoterReplacePrunesRemovedNonvoter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	clk := newTestMonoClock()
	specs := []struct {
		id    string
		az    string
		voter bool
	}{
		{id: "v-a", az: "az-a", voter: true},
		{id: "v-b", az: "az-b", voter: true},
		{id: "v-c", az: "az-c", voter: true},
	}

	ac := newAutoReplaceCluster(t, clk, specs, func(cfg *Config) {
		cfg.VoterReplaceAfter = 200 * time.Millisecond
		cfg.VoterDeadAfter = 50 * time.Millisecond
		cfg.VoterReplaceCheckInterval = 20 * time.Millisecond
	})

	ac.reportAllAlive(ctx)
	lead := ac.waitLeader()

	// Dynamically join a non-voter (holding 0 shards, matching a drained scale-down node).
	_, nvTrans := NewInmemTransport("raft-nv-d")
	allTrans := make([]*raft.InmemTransport, 0, len(ac.nodes)+1)
	for _, n := range ac.nodes {
		allTrans = append(allTrans, n.trans)
	}
	allTrans = append(allTrans, nvTrans)
	ConnectInmemTransports(allTrans...)

	nvCoord, err := New(Config{
		ID:            "nv-d",
		Addr:          "10.90.99.1:7000",
		RaftAddr:      "raft-nv-d",
		NoBootstrap:   true,
		InMemory:      true,
		Clock:         clk,
		RaftTransport: nvTrans,
		TuneRaft:      stableAutoReplaceRaft,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = nvCoord.Close() })

	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:     "nv-d",
			Addr:   "10.90.99.1:7000",
			AZ:     "az-a",
			BootID: "boot-nv-d",
		},
	})
	require.NoError(t, err)
	require.NoError(t, lead.coord.AddNonvoterWithAddr(ctx, nvCoord.RaftID(), "raft-nv-d", "10.90.99.1:7000"))

	members, _ := ac.allMembersOnLeader()
	require.Equal(t, raft.Nonvoter, members["nv-d"])

	// Mark nv-d removed in the routing table (matching `clusterctl remove`).
	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdRemoveNode,
		NodeID: "nv-d",
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		m, _ := ac.allMembersOnLeader()
		_, stillPresent := m["nv-d"]
		return !stillPresent
	}, 5*time.Second, 20*time.Millisecond, "removed non-voter must be pruned from Raft configuration")

	voters, err := lead.coord.VoterCount()
	require.NoError(t, err)
	require.Equal(t, 3, voters, "pruning a removed non-voter must preserve 3 voters")
}

// TestConcurrentReplaceVoterAndAutoPromoteNeverExceedsThreeVoters verifies
// CRITICAL #1: voterOpMu serializes ReplaceVoter against voterAutoReplaceLoop's
// degraded-2-voter promotion so even when ReplaceVoter pauses at the 2-voter
// window ("old_removed") and autoReplaceWake fires repeatedly, voter count
// NEVER exceeds 3 (never creates a 4-voter quorum) and Election Safety holds.
func TestConcurrentReplaceVoterAndAutoPromoteNeverExceedsThreeVoters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := newTestMonoClock()
	specs := []struct {
		id    string
		az    string
		voter bool
	}{
		{id: "v-a", az: "az-a", voter: true},
		{id: "v-b", az: "az-b", voter: true},
		{id: "v-c", az: "az-c", voter: true},
		{id: "nv-b", az: "az-b", voter: false},
		{id: "nv-c", az: "az-c", voter: false},
	}

	enteredOldRemoved := make(chan struct{}, 1)
	releaseOldRemoved := make(chan struct{})
	var (
		pauseOnce         sync.Once
		maxObservedVoters atomic.Int32
	)
	maxObservedVoters.Store(3)

	ac := newAutoReplaceCluster(t, clk, specs, func(cfg *Config) {
		cfg.VoterReplaceAfter = 10 * time.Second
		cfg.VoterDeadAfter = 5 * time.Second
		cfg.VoterReplaceCheckInterval = 10 * time.Millisecond
		origHook := cfg.OnVoterReplaceStep
		cfg.OnVoterReplaceStep = func(stage string, voterCount int) {
			if origHook != nil {
				origHook(stage, voterCount)
			}
			for {
				cur := maxObservedVoters.Load()
				if int32(voterCount) <= cur || maxObservedVoters.CompareAndSwap(cur, int32(voterCount)) {
					break
				}
			}
			if stage == "old_removed" {
				pauseOnce.Do(func() {
					enteredOldRemoved <- struct{}{}
					<-releaseOldRemoved
				})
			}
		}
	})

	// Report all 5 nodes alive so nv-b and nv-c are both eligible healthy
	// non-voter promotion candidates for voterAutoReplaceLoop.
	ac.reportAllAlive(ctx)
	lead := ac.waitLeader()

	var victim *autoReplaceNode
	for _, n := range ac.nodes {
		if n.voter && n != lead {
			victim = n
			break
		}
	}
	require.NotNil(t, victim)
	nvB := ac.nodeByID("nv-b")

	replaceErrCh := make(chan error, 1)
	go func() {
		replaceErrCh <- lead.coord.ReplaceVoter(ctx, victim.coord.RaftID(), nvB.coord.RaftID(), nvB.raddr, nvB.addr)
	}()

	select {
	case <-enteredOldRemoved:
	case err := <-replaceErrCh:
		t.Fatalf("ReplaceVoter returned before old_removed pause: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for ReplaceVoter to reach old_removed")
	}

	// While ReplaceVoter is paused in the transient 2-voter window holding
	// voterOpMu, repeatedly wake voterAutoReplaceLoop and verify it cannot
	// interleave a concurrent promotion (voter count stays 2, never jumps to 3
	// before ReplaceVoter promotes nv-b -> which would overshoot to 4).
	for range 12 {
		lead.coord.triggerAutoVoterReplace()
		time.Sleep(15 * time.Millisecond)

		vCount, err := lead.coord.VoterCount()
		require.NoError(t, err)
		require.Equal(t, 2, vCount, "concurrent auto-promote must block on voterOpMu during ReplaceVoter")
		for {
			cur := maxObservedVoters.Load()
			if int32(vCount) <= cur || maxObservedVoters.CompareAndSwap(cur, int32(vCount)) {
				break
			}
		}

		// Verify Election Safety: at most one leader at any instant.
		leaders := 0
		for _, n := range ac.nodes {
			if !n.killed.Load() && n.coord.IsLeader() {
				leaders++
			}
		}
		require.LessOrEqual(t, leaders, 1, "Election Safety violated: observed %d simultaneous leaders", leaders)
	}

	close(releaseOldRemoved)
	require.NoError(t, <-replaceErrCh)

	// Give voterAutoReplaceLoop several more ticks after unblocking from voterOpMu
	// to verify it re-checks VoterCount() == 3 and refuses to promote nv-c (never 4 voters).
	for range 10 {
		lead.coord.triggerAutoVoterReplace()
		time.Sleep(15 * time.Millisecond)
		vCount, err := lead.coord.VoterCount()
		require.NoError(t, err)
		require.Equal(t, 3, vCount, "voter count must stay 3 and never overshoot to 4")
		for {
			cur := maxObservedVoters.Load()
			if int32(vCount) <= cur || maxObservedVoters.CompareAndSwap(cur, int32(vCount)) {
				break
			}
		}
	}

	require.LessOrEqual(t, maxObservedVoters.Load(), int32(3), "voter count must NEVER exceed 3")
	members, _ := ac.allMembersOnLeader()
	require.Equal(t, raft.Voter, members[nvB.id])
	require.Equal(t, raft.Nonvoter, members["nv-c"], "second non-voter must not be promoted to create 4 voters")
	finalVoters := 0
	for _, s := range members {
		if s == raft.Voter {
			finalVoters++
		}
	}
	require.Equal(t, 3, finalVoters, "final voter count must be 3")
	if suffrage, oldStillPresent := members[victim.id]; oldStillPresent {
		require.NotEqual(t, raft.Voter, suffrage, "replaced old voter must not remain a voter (may rejoin as a spare nonvoter)")
	}
}

// TestDiscoverAddressReuseRefusesEvictionOnDegradedTwoVoterCluster verifies
// CRITICAL #1: when Raft is already degraded to 2 voters, discover.go
// addJoiningMember MUST refuse to evict a voter on Raft address reuse so Raft
// can NEVER drop from 2 voters to 1 voter.
func TestDiscoverAddressReuseRefusesEvictionOnDegradedTwoVoterCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	h := newDiscHarness(t)
	noAuto := func(cfg *Config) {
		cfg.DisableAutoVoterReplace = true
	}
	n0 := h.startNode("n0", "10.0.0.1", "raft-n0", noAuto)
	n1 := h.startNode("n1", "10.0.0.2", "raft-n1", noAuto)
	n2 := h.startNode("n2", "10.0.0.3", "raft-n2", noAuto)
	h.waitMembers(map[string]bool{"n0": true, "n1": true, "n2": true})

	lead := h.waitLeader()
	var dead, keep *discNode
	for _, n := range []*discNode{n0, n1, n2} {
		if n == lead {
			continue
		}
		if dead == nil {
			dead = n
		} else {
			keep = n
		}
	}

	_, err := lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: lead.id, Addr: lead.addr, AZ: "az-a", BootID: "b0", Voter: true},
			{ID: keep.id, Addr: keep.addr, AZ: "az-b", BootID: "b1", Voter: true},
			{ID: dead.id, Addr: dead.addr, AZ: "az-c", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)

	// Kill dead and remove it so the cluster is in a degraded 2-voter state
	// (lead + keep). Keep remains connected at the Raft layer so lead retains
	// 2/2 quorum and passes barrierLeader, while we advance the clock past the
	// leader grace window and let keep's lease expire so address-reuse eviction
	// would otherwise fire.
	h.kill(dead)
	require.NoError(t, lead.coord.RemoveServer(ctx, dead.coord.RaftID()))
	voters, err := lead.coord.VoterCount()
	require.NoError(t, err)
	require.Equal(t, 2, voters)

	h.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + time.Second)

	// Attempting to join a replacement node reusing keep's Raft address MUST be
	// rejected rather than evicting keep and dropping 2 -> 1 voters.
	reply := lead.coord.HandleJoin(ctx, JoinRequest{
		ID:       "n9",
		RaftID:   "n9@g1",
		RaftAddr: keep.raddr,
		Addr:     "10.0.0.9",
	})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected, "degraded-quorum eviction refusal must return Rejected=true")
	require.Contains(t, reply.Error, "refusing to evict voter")
	require.Contains(t, reply.Error, "2 voters")

	// Voter count MUST stay 2 (never dropped to 1) and keep must remain a voter.
	voters, err = lead.coord.VoterCount()
	require.NoError(t, err)
	require.Equal(t, 2, voters, "voter count must stay 2 and never drop to 1")
	cfg, err := lead.coord.Configuration()
	require.NoError(t, err)
	voterIDs := map[string]bool{}
	for _, s := range cfg.Servers {
		if s.Suffrage == raft.Voter {
			voterIDs[nodeIDOf(s.ID)] = true
		}
	}
	require.Equal(t, map[string]bool{lead.id: true, keep.id: true}, voterIDs)

	// ReplaceVoter must also refuse to drop 2 -> 1 while quorum is degraded.
	err = lead.coord.ReplaceVoter(ctx, keep.coord.RaftID(), "n9@g1", "raft-n9", "10.0.0.9")
	require.Error(t, err)
	require.Contains(t, err.Error(), "degraded")
	voters, err = lead.coord.VoterCount()
	require.NoError(t, err)
	require.Equal(t, 2, voters)
}

// TestAutoVoterReplaceReconcilesStaleVoterMetadata verifies MEDIUM #4: when an
// active Raft voter has Table.Nodes[id].Voter == false (for example after a
// pre-registration promotion or transient Propose failure during promotion),
// checkAutoVoterReplace idempotently reconciles Table.Nodes[id].Voter to true.
func TestAutoVoterReplaceReconcilesStaleVoterMetadata(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	clk := newTestMonoClock()
	specs := []struct {
		id    string
		az    string
		voter bool
	}{
		{id: "v-a", az: "az-a", voter: true},
		{id: "v-b", az: "az-b", voter: true},
		{id: "v-c", az: "az-c", voter: true},
	}

	ac := newAutoReplaceCluster(t, clk, specs, func(cfg *Config) {
		cfg.VoterReplaceAfter = 10 * time.Second
		cfg.VoterDeadAfter = 5 * time.Second
		cfg.VoterReplaceCheckInterval = 20 * time.Millisecond
	})

	ac.reportAllAlive(ctx)
	lead := ac.waitLeader()

	var victim *autoReplaceNode
	for _, n := range ac.nodes {
		if n.voter && n != lead {
			victim = n
			break
		}
	}
	require.NotNil(t, victim)

	// Start a fresh 4th node nv-late WITHOUT registering it in Table.Nodes yet,
	// then promote it via ReplaceVoter so syncPromotedVoterMetadata during
	// ReplaceVoter is a no-op.
	_, nvTrans := NewInmemTransport("raft-nv-late")
	allTrans := make([]*raft.InmemTransport, 0, len(ac.nodes)+1)
	for _, n := range ac.nodes {
		allTrans = append(allTrans, n.trans)
	}
	allTrans = append(allTrans, nvTrans)
	ConnectInmemTransports(allTrans...)

	nvCoord, err := New(Config{
		ID:            "nv-late",
		Addr:          "10.90.98.1:7000",
		RaftAddr:      "raft-nv-late",
		NoBootstrap:   true,
		InMemory:      true,
		Clock:         clk,
		RaftTransport: nvTrans,
		TuneRaft:      stableAutoReplaceRaft,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = nvCoord.Close() })

	require.NoError(t, lead.coord.ReplaceVoter(ctx, victim.coord.RaftID(), nvCoord.RaftID(), "raft-nv-late", "10.90.98.1:7000"))

	// Confirm nv-late is an active Raft voter, but still absent from Table.Nodes.
	members, _ := ac.allMembersOnLeader()
	require.Equal(t, raft.Voter, members["nv-late"])
	_, exists := lead.coord.Table().Node("nv-late")
	require.False(t, exists)

	// Register nv-late AFTER promotion with Voter: false (simulating either a
	// pre-registration promotion or a transient sync failure).
	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:     "nv-late",
			Addr:   "10.90.98.1:7000",
			AZ:     victim.az,
			BootID: "boot-nv-late",
			Voter:  false,
		},
	})
	require.NoError(t, err)

	// checkAutoVoterReplace must idempotently reconcile Table.Nodes["nv-late"].Voter to true.
	lead.coord.triggerAutoVoterReplace()
	require.Eventually(t, func() bool {
		row, ok := lead.coord.Table().Node("nv-late")
		return ok && row.Voter
	}, 5*time.Second, 20*time.Millisecond, "checkAutoVoterReplace must reconcile Table.Nodes[nv-late].Voter to true")

	// Verify idempotency: subsequent ticks must not keep mutating the routing table.
	reconciledVersion := lead.coord.Table().Version
	for range 5 {
		lead.coord.triggerAutoVoterReplace()
		time.Sleep(25 * time.Millisecond)
	}
	require.Equal(t, reconciledVersion, lead.coord.Table().Version, "reconciliation must be idempotent once Voter=true")
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
