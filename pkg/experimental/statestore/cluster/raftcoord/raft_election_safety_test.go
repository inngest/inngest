package raftcoord

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

// TestProposeForTermFencedDeterministicallyInFSM verifies HIGH #3:
// ExpectedRaftTerm is stamped by ProposeForTerm and deterministically checked
// in fsm.Apply against log.Term before mutating Table.
func TestProposeForTermFencedDeterministicallyInFSM(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	clk := newTestMonoClock()
	_, trans := NewInmemTransport("raft-fence-n0")
	coord, err := New(Config{
		ID:       "n0",
		Addr:     "10.80.0.1:7000",
		RaftAddr: "raft-fence-n0",
		Peers: []Peer{{
			ID:       "n0",
			RaftAddr: "raft-fence-n0",
			Addr:     "10.80.0.1:7000",
			Voter:    true,
		}},
		InMemory:                true,
		Clock:                   clk,
		RaftTransport:           trans,
		TuneRaft:                fastInternalRaft,
		DisableAutoVoterReplace: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = coord.Close() })

	require.Eventually(t, coord.IsLeader, 5*time.Second, 15*time.Millisecond)
	term, ok := coord.activeLeaderTerm()
	require.True(t, ok)
	require.NotZero(t, term)

	// Observe the committed log entry via onBeforeFSMApply to prove ProposeForTerm
	// stamps ExpectedRaftTerm == term into the serialized Raft log command.
	var seenExpectedTerm atomic.Uint64
	var seenLogTerm atomic.Uint64
	hook := func(l *raft.Log) {
		cmd, decErr := cluster.DecodeCommand(l.Data)
		if decErr == nil && cmd.Type == cluster.CmdInit {
			seenExpectedTerm.Store(cmd.ExpectedRaftTerm)
			seenLogTerm.Store(l.Term)
		}
	}
	coord.onBeforeFSMApply.Store(&hook)

	tbl, err := coord.ProposeForTerm(ctx, term, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n0", Addr: "10.80.0.1:7000", AZ: "az-a", BootID: "b0", Voter: true},
		},
		RF:           1,
		NumRunShards: 1,
	})
	coord.onBeforeFSMApply.Store(nil)
	require.NoError(t, err)
	require.Equal(t, uint64(1), tbl.Version)
	require.Equal(t, term, seenExpectedTerm.Load())
	require.Equal(t, term, seenLogTerm.Load())

	// Calling ProposeForTerm with a stale term is rejected without mutating Table.
	_, err = coord.ProposeForTerm(ctx, term-1, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "stale-node", Addr: "10.80.0.2:7000", AZ: "az-b", BootID: "b2"},
	})
	require.ErrorIs(t, err, cluster.ErrNotLeader)
	require.Equal(t, uint64(1), coord.Table().Version)

	// Directly exercise fsm.Apply with a log whose Term does not match
	// ExpectedRaftTerm (simulating a command prepared in term T that was later
	// appended after re-election in term T+2): FSM MUST deterministically return
	// cluster.ErrNotLeader without mutating Table.
	fencedCmd := cluster.Command{
		Type:             cluster.CmdRegisterNode,
		Node:             cluster.NodeRow{ID: "fenced-node", Addr: "10.80.0.9:7000", AZ: "az-c", BootID: "b9"},
		ExpectedRaftTerm: 4,
	}
	fencedData, err := cluster.EncodeCommand(fencedCmd)
	require.NoError(t, err)

	res, ok := (*fsm)(coord).Apply(&raft.Log{
		Index: 100,
		Term:  6, // differs from ExpectedRaftTerm=4
		Type:  raft.LogCommand,
		Data:  fencedData,
	}).(applyResult)
	require.True(t, ok)
	require.ErrorIs(t, res.err, cluster.ErrNotLeader)
	require.Nil(t, res.table)
	require.Equal(t, uint64(1), coord.Table().Version, "fenced command must not advance Table version")
	_, exists := coord.Table().Node("fenced-node")
	require.False(t, exists, "fenced command must not mutate Table")

	// When log.Term matches ExpectedRaftTerm, fsm.Apply succeeds normally.
	matchingData, err := cluster.EncodeCommand(cluster.Command{
		Type:             cluster.CmdRegisterNode,
		Node:             cluster.NodeRow{ID: "matched-node", Addr: "10.80.0.10:7000", AZ: "az-c", BootID: "b10"},
		ExpectedRaftTerm: 6,
	})
	require.NoError(t, err)
	res, ok = (*fsm)(coord).Apply(&raft.Log{
		Index: 101,
		Term:  6,
		Type:  raft.LogCommand,
		Data:  matchingData,
	}).(applyResult)
	require.True(t, ok)
	require.NoError(t, res.err)
	require.Equal(t, uint64(2), res.table.Version)
	_, exists = coord.Table().Node("matched-node")
	require.True(t, exists)
}

// TestDiscoverFailsClosedOnPartialSeedVisibility verifies CRITICAL #1:
// when any resolved peer seed fails to respond (or any seed fails resolution)
// during initial discovery, unclustered nodes fail closed and NEVER call
// BootstrapCluster even if BootstrapExpect fresh peers are visible.
func TestDiscoverFailsClosedOnPartialSeedVisibility(t *testing.T) {
	h := newDiscHarness(t)

	// Register an unreachable/hanging 4th seed BEFORE starting n0..n2.
	var hangSeed atomic.Bool
	hangSeed.Store(true)
	h.net.Register("10.0.0.250:7000", func(ctx context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
		if hangSeed.Load() {
			<-ctx.Done()
			return 0, nil, ctx.Err()
		}
		if msgID == MsgDiscoverReq {
			return MsgDiscoverResp, []byte(`{"id":"n3","raft_addr":"raft-n3","addr":"10.0.0.250:7000","in_cluster":false,"fresh":["n0","n1","n2","n3"]}`), nil
		}
		return 0, nil, errors.New("unexpected rpc")
	})
	h.addSeedHost("seeds.statestore.local", "10.0.0.250")

	fastDisc := func(cfg *Config) {
		cfg.DiscoveryInterval = 15 * time.Millisecond
		cfg.DiscoveryTimeout = 60 * time.Millisecond
	}
	n0 := h.startNode("n0", "10.0.0.1", "raft-n0", fastDisc)
	n1 := h.startNode("n1", "10.0.0.2", "raft-n1", fastDisc)
	n2 := h.startNode("n2", "10.0.0.3", "raft-n2", fastDisc)

	// Wait across multiple discovery rounds while 10.0.0.250 times out.
	// All 3 fresh nodes see each other (= BootstrapExpect), yet MUST refuse to
	// bootstrap because seed 10.0.0.250 failed to respond.
	time.Sleep(350 * time.Millisecond)
	for _, n := range []*discNode{n0, n1, n2} {
		require.False(t, n.coord.InCluster(), "%s must not bootstrap under partial seed visibility", n.id)
		require.Empty(t, n.coord.LeaderID(), "%s must not elect a leader under partial seed visibility", n.id)
		n.coord.mu.Lock()
		require.Empty(t, n.coord.fresh, "%s must clear fresh set under partial seed visibility", n.id)
		n.coord.mu.Unlock()
	}

	// Once the 4th seed becomes reachable and confirms no cluster exists,
	// full visibility is restored and the first 3 peers (n0, n1, n2) bootstrap.
	hangSeed.Store(false)
	h.waitMembers(map[string]bool{"n0": true, "n1": true, "n2": true})
	h.waitLeader()
}

// TestAcquireVoterOpHonorsContextCancelAndClose verifies HIGH #4:
// HandleJoin and RemoveServer honor caller context cancellation instead of
// blocking indefinitely while voterOpSem is held by a slow catch-up, and
// Close() exits promptly without stalling on voterOpSem.
func TestAcquireVoterOpHonorsContextCancelAndClose(t *testing.T) {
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
	}

	ac := newAutoReplaceCluster(t, clk, specs, func(cfg *Config) {
		cfg.DisableAutoVoterReplace = true
	})
	lead := ac.waitLeader()

	var victim *autoReplaceNode
	for _, n := range ac.nodes {
		if n != lead {
			victim = n
			break
		}
	}
	require.NotNil(t, victim)

	// Launch a ReplaceVoter targeting an unreachable learner so waitLearnerCaughtUp
	// holds voterOpSem until canceled or the coordinator is closed.
	replaceCtx, replaceCancel := context.WithCancel(ctx)
	defer replaceCancel()
	replaceErrCh := make(chan error, 1)
	go func() {
		replaceErrCh <- lead.coord.ReplaceVoter(replaceCtx, victim.coord.RaftID(), "nv-unreachable", "raft-unreachable", "10.90.99.9:7000")
	}()

	// Wait until ReplaceVoter has acquired voterOpSem.
	require.Eventually(t, func() bool {
		return len(lead.coord.voterOpSem) == 1
	}, 5*time.Second, 10*time.Millisecond, "expected ReplaceVoter to hold voterOpSem")

	// HandleJoin with a short timeout MUST return promptly instead of blocking.
	joinStart := time.Now()
	joinCtx, joinCancel := context.WithTimeout(ctx, 100*time.Millisecond)
	reply := lead.coord.HandleJoin(joinCtx, JoinRequest{
		ID:       "nv-late",
		RaftID:   "nv-late@g1",
		RaftAddr: "raft-nv-late",
		Addr:     "10.90.99.10:7000",
	})
	joinCancel()
	require.False(t, reply.OK)
	require.Contains(t, reply.Error, context.DeadlineExceeded.Error())
	require.Less(t, time.Since(joinStart), time.Second, "HandleJoin must honor context timeout while voterOpSem is held")

	// RemoveServer with a short timeout MUST also return context.DeadlineExceeded promptly.
	rmStart := time.Now()
	rmCtx, rmCancel := context.WithTimeout(ctx, 100*time.Millisecond)
	rmErr := lead.coord.RemoveServer(rmCtx, victim.coord.RaftID())
	rmCancel()
	require.ErrorIs(t, rmErr, context.DeadlineExceeded)
	require.Less(t, time.Since(rmStart), time.Second, "RemoveServer must honor context timeout while voterOpSem is held")

	// Close() MUST exit promptly even while ReplaceVoter is still holding voterOpSem.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- lead.coord.Close()
	}()
	select {
	case closeErr := <-closeDone:
		require.NoError(t, closeErr)
		lead.killed.Store(true)
	case <-time.After(3 * time.Second):
		t.Fatal("Close hung while voterOpSem was held by slow ReplaceVoter")
	}

	select {
	case repErr := <-replaceErrCh:
		require.Error(t, repErr)
	case <-time.After(3 * time.Second):
		t.Fatal("ReplaceVoter did not unblock after coordinator Close")
	}
}

// TestAutoVoterReplaceSkipsBrokenRaftNonvoterCandidate verifies HIGH #5:
// a non-voter with live app heartbeats but broken Raft transport is cooled down
// after failing catch-up and skipped in favor of a healthy second non-voter,
// preventing a single broken non-voter from permanently wedging 2-voter recovery.
func TestAutoVoterReplaceSkipsBrokenRaftNonvoterCandidate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	specs := []struct {
		id    string
		az    string
		voter bool
	}{
		{id: "v-a", az: "az-a", voter: true},
		{id: "v-b", az: "az-b", voter: true},
		{id: "v-c", az: "az-c", voter: true},
		// nv-broken shares v-b's AZ (az-b), so AZ diversity ranks it ahead of
		// nv-healthy (az-c) when v-b is gone.
		{id: "nv-broken", az: "az-b", voter: false},
		{id: "nv-healthy", az: "az-c", voter: false},
	}

	ac := newAutoReplaceCluster(t, sys.NewRealClock(), specs, func(cfg *Config) {
		cfg.ApplyTimeout = 250 * time.Millisecond
		cfg.VoterReplaceAfter = 200 * time.Millisecond
		cfg.VoterDeadAfter = 2 * time.Second
		cfg.VoterReplaceCheckInterval = 25 * time.Millisecond
	})

	lead := ac.waitLeader()
	// Ensure v-b is not the leader so we can kill+remove v-b cleanly without a
	// leadership flap, placing the cluster into a degraded 2-voter state where
	// az-b is the missing AZ.
	if lead.id == "v-b" {
		target := ac.nodeByID("v-a")
		require.NoError(t, lead.coord.Raft().LeadershipTransferToServer(
			raft.ServerID(target.coord.RaftID()), raft.ServerAddress(target.raddr)).Error())
		require.Eventually(t, target.coord.IsLeader, 5*time.Second, 15*time.Millisecond)
		lead = target
	}

	// Break Raft transport to nv-broken completely while keeping its app
	// heartbeats alive.
	nvBroken := ac.nodeByID("nv-broken")
	for _, n := range ac.nodes {
		if n != nvBroken {
			n.trans.Disconnect(nvBroken.trans.LocalAddr())
			nvBroken.trans.Disconnect(n.trans.LocalAddr())
		}
	}

	// Keep sending app heartbeats for every live node (including nv-broken!).
	hbCtx, hbCancel := context.WithCancel(ctx)
	var hbDone = make(chan struct{})
	go func() {
		defer close(hbDone)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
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
		<-hbDone
	}()

	require.Eventually(t, func() bool {
		return len(lead.coord.LatestReports()) == len(ac.nodes)
	}, 5*time.Second, 20*time.Millisecond)

	// Kill and remove v-b so Raft drops to 2 voters (v-a + v-c) with missing AZ az-b.
	// Auto-recovery first attempts nv-broken (missing AZ az-b), hits catch-up
	// timeout, cools down nv-broken, and promotes nv-healthy back to 3 voters!
	vB := ac.nodeByID("v-b")
	ac.kill(vB)
	require.NoError(t, lead.coord.RemoveServer(ctx, vB.coord.RaftID()))
	lead.coord.triggerAutoVoterReplace()

	require.Eventually(t, func() bool {
		members, curLead := ac.allMembersOnLeader()
		if curLead == nil {
			return false
		}
		return members["v-a"] == raft.Voter &&
			members["v-c"] == raft.Voter &&
			members["nv-healthy"] == raft.Voter &&
			members["nv-broken"] == raft.Nonvoter
	}, 10*time.Second, 25*time.Millisecond, "leader must skip broken Raft non-voter and promote healthy fallback nv-healthy")

	require.Eventually(t, func() bool {
		curLead := ac.waitLeader()
		row, ok := curLead.coord.Table().Node("nv-healthy")
		return ok && row.Voter
	}, 5*time.Second, 20*time.Millisecond)

	dbg := ac.waitLeader().coord.AutoVoterReplaceDebug()
	require.GreaterOrEqual(t, dbg.AutoReplacementsErr, int64(1), "broken non-voter attempt should be recorded before fallback")
	require.GreaterOrEqual(t, dbg.AutoReplacementsOK, int64(1), "healthy fallback non-voter promotion must succeed")
}

// TestProgressTrackerClearedOnLoseLeadership verifies MEDIUM #6:
// stepping down from leadership clears progressTracker.matched so stale match
// indices from an old term can never fool waitLearnerCaughtUp in a later term.
func TestProgressTrackerClearedOnLoseLeadership(t *testing.T) {
	specs := []struct {
		id    string
		az    string
		voter bool
	}{
		{id: "v-a", az: "az-a", voter: true},
		{id: "v-b", az: "az-b", voter: true},
		{id: "v-c", az: "az-c", voter: true},
		{id: "nv-1", az: "az-a", voter: false},
	}

	ac := newAutoReplaceCluster(t, newTestMonoClock(), specs, func(cfg *Config) {
		cfg.DisableAutoVoterReplace = true
	})

	lead := ac.waitLeader()
	// Confirm the leader has recorded positive replication progress for nv-1.
	require.Eventually(t, func() bool {
		return lead.coord.progress.matchedIndex(raft.ServerID(ac.nodeByID("nv-1").coord.RaftID())) > 0
	}, 5*time.Second, 15*time.Millisecond, "leader should record replication progress for non-voter")

	// Transfer leadership to another voter.
	var nextLead *autoReplaceNode
	for _, n := range ac.nodes {
		if n.voter && n != lead {
			nextLead = n
			break
		}
	}
	require.NotNil(t, nextLead)
	require.NoError(t, lead.coord.Raft().LeadershipTransferToServer(
		raft.ServerID(nextLead.coord.RaftID()), raft.ServerAddress(nextLead.raddr)).Error())
	require.Eventually(t, nextLead.coord.IsLeader, 5*time.Second, 15*time.Millisecond)
	require.Eventually(t, func() bool {
		return !lead.coord.IsLeader()
	}, 5*time.Second, 15*time.Millisecond)

	// Old leader's progressTracker.matched MUST be completely cleared on step-down.
	require.Zero(t, lead.coord.progress.matchedIndex(raft.ServerID(ac.nodeByID("nv-1").coord.RaftID())), "stale match index must be cleared on lose leadership")
	lead.coord.progress.mu.Lock()
	remaining := len(lead.coord.progress.matched)
	lead.coord.progress.mu.Unlock()
	require.Zero(t, remaining, "all progressTracker.matched entries must be cleared on lose leadership")
}
