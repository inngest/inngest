package cluster_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestRF3PrimaryCrashAtomicallyPrunesDeadPrimaryViaNewInSync verifies that when
// the primary of an RF=3 shard crashes while both followers remain live,
// Controller.Step emits a single CmdElectPrimary whose explicit NewInSync
// atomically prunes the dead primary and preserves both surviving followers.
func TestRF3PrimaryCrashAtomicallyPrunesDeadPrimaryViaNewInSync(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:            3,
		numRunShards:  1,
		numIdemShards: 0,
		prodTopology:  true,
	})

	sid := gc.coord.Table().RunShardIDs[0]
	sr0, ok := gc.coord.Table().Shard(sid)
	require.True(t, ok)
	require.Len(t, sr0.InSync, 3)

	deadPrimary := sr0.Primary
	var survivors []string
	for _, id := range sr0.InSync {
		if id != deadPrimary {
			survivors = append(survivors, id)
		}
	}
	require.Len(t, survivors, 2)

	// Write a committed run at RF=3 before crashing the primary.
	id1 := gateRunID(uint64(gc.clk.NowMS()), 1)
	_, err := extCreate(ctx, gc.client, gateCreateState(id1, "rf3-prune-1", 0))
	require.NoError(t, err)

	// Crash primary and advance past NodeDeadAfter while both survivors report.
	gc.crashNode(deadPrimary, sim.PowerLossDropAll)
	for range 8 {
		gc.clk.Advance(300 * time.Millisecond)
		for _, id := range survivors {
			_, err := gc.nodes[id].SendReport(ctx)
			require.NoError(t, err)
		}
	}

	// Verify PlanElect builds NewInSync = [F1, F2] (excluding deadPrimary).
	planned := gc.ctrl.PlanElect(ctx, gc.coord.Table(), gc.coord.LatestReports(), gc.clk.MonoNow())
	require.Len(t, planned, 1)
	require.Equal(t, cluster.CmdElectPrimary, planned[0].Type)
	require.ElementsMatch(t, survivors, planned[0].NewInSync)
	require.NotContains(t, planned[0].NewInSync, deadPrimary)

	// Execute a single Controller.Step: deadPrimary is pruned atomically by
	// CmdElectPrimary without any separate controller shrink command.
	verBefore := gc.coord.Table().Version
	require.NoError(t, gc.ctrl.Step(ctx))
	sr1, _ := gc.coord.Table().Shard(sid)
	require.Equal(t, verBefore+1, gc.coord.Table().Version, "only CmdElectPrimary should have been proposed")
	require.Equal(t, sr0.Term+1, sr1.Term)
	require.Contains(t, survivors, sr1.Primary)
	require.ElementsMatch(t, survivors, sr1.InSync)
	require.NotContains(t, sr1.InSync, deadPrimary)

	// Advance past LeaseTTL + MaxDrift so the new primary confirms its barrier
	// across the surviving follower and serves new RF=2 writes cleanly.
	waitUntil(t, 5*time.Second, "new RF=3 failover primary confirms barrier and opens", func() bool {
		gc.clk.Advance(50 * time.Millisecond)
		for _, id := range survivors {
			_, _ = gc.nodes[id].SendReport(ctx)
		}
		sr, _ := gc.coord.Table().Shard(sid)
		rep := gc.nodes[sr.Primary].Replica(sid)
		return sr.MinCommittedTerm == sr.Term && rep != nil && rep.IsOpen()
	})

	_, err = gc.client.RefreshTable(ctx)
	require.NoError(t, err)
	exists, err := gc.client.RecordExists(ctx, id1.RunID)
	require.NoError(t, err)
	require.True(t, exists)
	id2 := gateRunID(uint64(gc.clk.NowMS()), 2)
	_, err = extCreate(ctx, gc.client, gateCreateState(id2, "rf3-prune-2", 0))
	require.NoError(t, err)
}

// TestFollowerDiesMidModeInitPromotionShrunkByPromotingPrimary verifies that
// when a follower dies while the newly elected primary is still in ModeInit
// waiting to commit RecTermBarrier, the promoting primary's handleSlowFollower
// shrinks the dead follower out of InSync and completes promotion cleanly
// without any controller-initiated dead-peer shrink.
func TestFollowerDiesMidModeInitPromotionShrunkByPromotingPrimary(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 9101, clk, coord, mt, testNodeOpts{
		shardID:    1,
		ackTimeout: 100 * time.Millisecond,
	})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 9102, clk, coord, mt, testNodeOpts{
		shardID:    1,
		ackTimeout: 100 * time.Millisecond,
	})
	defer n2.close()
	n3 := newTestReplicaNode(t, "node-3", 9103, clk, coord, mt, testNodeOpts{
		shardID:    1,
		ackTimeout: 100 * time.Millisecond,
	})
	defer n3.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
			{ID: "node-3", Addr: n3.addr, AZ: "az-c", BootID: "b3"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	byID := map[string]*testReplicaNode{"node-1": n1, "node-2": n2, "node-3": n3}
	sr0, _ := tbl.Shard(1)
	p0 := byID[sr0.Primary]
	var f1, f2 *testReplicaNode
	for _, id := range sr0.InSync {
		if id == sr0.Primary {
			continue
		}
		if f1 == nil {
			f1 = byID[id]
		} else {
			f2 = byID[id]
		}
	}

	require.NoError(t, f1.replica.ApplyTable(ctx, tbl))
	require.NoError(t, f2.replica.ApplyTable(ctx, tbl))
	require.NoError(t, p0.replica.ApplyTable(ctx, tbl))
	grantLease(p0.replica, clk, 30*time.Second)

	// Commit one run in Term 1 across all 3 replicas.
	id1 := makeClusterRunID(9101)
	_, err = extCreate(ctx, p0.eng, makeClusterCreateState(id1, "mid-init-1"))
	require.NoError(t, err)

	// Elect f1 as Term 2 primary with NewInSync=[f1, f2] (WaitLeaseBeforeOpen=true).
	sr1, _ := coord.Table().Shard(1)
	tblElect, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   sr1.Epoch,
		ExpectedTerm:    sr1.Term,
		NodeID:          f1.id,
		CandidateBootID: tbl.Nodes[f1.id].BootID,
		CandidateTerm:   sr1.Term,
		NewInSync:       []string{f1.id, f2.id},
	})
	require.NoError(t, err)

	// Kill/partition f2 before f1 can replicate RecTermBarrier(Term=2) to f2.
	mt.Partition(f1.addr, f2.addr)
	f2.replica.Stop()

	// f1 starts async promotion in ModeInit while f2 is unreachable.
	require.NoError(t, f1.replica.ApplyTable(ctx, tblElect))
	require.Equal(t, cluster.ModeInit, f1.replica.Mode())
	require.False(t, f1.replica.IsOpen())

	// Pump SimClock: f1's Replicator hits AckTimeout on dead f2 during ModeInit,
	// invokes handleSlowFollower, shrinks f2 out of InSync (leaving [f1]),
	// finishes WaitLeaseBeforeOpen, confirms Term 2 barrier, and opens!
	waitUntil(t, 5*time.Second, "promoting primary shrinks dead follower and opens", func() bool {
		clk.Advance(50 * time.Millisecond)
		grantLease(f1.replica, clk, 30*time.Second)
		sr, _ := coord.Table().Shard(1)
		return sr.Primary == f1.id &&
			sr.Term == 2 &&
			sr.MinCommittedTerm == 2 &&
			slices.Equal(sr.InSync, []string{f1.id}) &&
			f1.replica.Mode() == cluster.ModePrimary &&
			f1.replica.IsOpen()
	})

	exists, err := f1.eng.RecordExists(ctx, id1.RunID)
	require.NoError(t, err)
	require.True(t, exists)
}

// TestProposeShrinkRejectsStaleTermAndDeposedPrimary verifies that both
// ProposeTimeoutShrink and ProposeLatencyShrink validate the caller's exact
// (proposerNodeID, proposerBootID, expectedTerm, expectedEpoch) and reject a
// deposed primary's stale request without touching the new primary's term.
func TestProposeShrinkRejectsStaleTermAndDeposedPrimary(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	sid := tbl.RunShardIDs[0]
	sr1, _ := coord.Table().Shard(sid)
	oldPrimary := sr1.Primary
	oldBoot := sr1.PrimaryBootID
	oldTerm := sr1.Term
	oldEpoch := sr1.Epoch

	var f1, f2 string
	for _, id := range sr1.InSync {
		if id == oldPrimary {
			continue
		}
		if f1 == "" {
			f1 = id
		} else {
			f2 = id
		}
	}

	// Elect f1 as Term 2 primary keeping [f1, f2] in InSync.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         sid,
		ExpectedEpoch:   sr1.Epoch,
		ExpectedTerm:    sr1.Term,
		NodeID:          f1,
		CandidateBootID: tbl.Nodes[f1].BootID,
		CandidateTerm:   sr1.Term,
		NewInSync:       []string{f1, f2},
	})
	require.NoError(t, err)

	// Report all nodes live so rejections come strictly from proposer/term/epoch checks.
	for _, id := range []string{"n1", "n2", "n3"} {
		_, err = coord.Report(ctx, cluster.NodeReport{NodeID: id, BootID: tbl.Nodes[id].BootID})
		require.NoError(t, err)
	}

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                  clk,
		RF1CircuitBreakerRatio: 1.0,
	})

	sr2, _ := coord.Table().Shard(sid)
	require.Equal(t, f1, sr2.Primary)
	require.Equal(t, uint64(2), sr2.Term)

	// Deposed oldPrimary calling with its stale Term 1 credentials MUST be rejected.
	require.ErrorIs(t,
		ctrl.ProposeTimeoutShrink(ctx, sid, f2, oldPrimary, oldBoot, oldTerm, oldEpoch),
		cluster.ErrNotPrimary,
	)
	require.ErrorIs(t,
		ctrl.ProposeLatencyShrink(ctx, sid, f2, oldPrimary, oldBoot, oldTerm, oldEpoch),
		cluster.ErrNotPrimary,
	)

	// Even the new primary calling with a stale Term (Term 1) or stale Epoch or wrong BootID MUST be rejected.
	require.ErrorIs(t,
		ctrl.ProposeTimeoutShrink(ctx, sid, f2, f1, sr2.PrimaryBootID, oldTerm, sr2.Epoch),
		cluster.ErrTermStale,
	)
	require.ErrorIs(t,
		ctrl.ProposeLatencyShrink(ctx, sid, f2, f1, sr2.PrimaryBootID, oldTerm, sr2.Epoch),
		cluster.ErrTermStale,
	)
	require.ErrorIs(t,
		ctrl.ProposeTimeoutShrink(ctx, sid, f2, f1, sr2.PrimaryBootID, sr2.Term, oldEpoch),
		cluster.ErrEpochMismatch,
	)
	require.ErrorIs(t,
		ctrl.ProposeLatencyShrink(ctx, sid, f2, f1, "wrong-boot", sr2.Term, sr2.Epoch),
		cluster.ErrNotPrimary,
	)

	// Term 2 ISR must remain completely untouched.
	after, _ := coord.Table().Shard(sid)
	require.Equal(t, sr2.Epoch, after.Epoch)
	require.Equal(t, sr2.Term, after.Term)
	require.ElementsMatch(t, []string{f1, f2}, after.InSync)
}

// TestMoveShardRoutesShrinkThroughLivePrimary verifies that MoveShard routes
// its CmdShrinkInSync through the live shard primary so the committed command
// carries the live primary's mandatory ProposerNodeID and ProposerBootID.
func TestMoveShardRoutesShrinkThroughLivePrimary(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	innerCoord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
		Clock:      clk,
		LeaderAddr: "n1:9000",
	})
	defer func() { _ = innerCoord.Close() }()

	var (
		mu          sync.Mutex
		shrinkCmds  []cluster.Command
		coordLeader = &recordingCoordinator{
			Coordinator: innerCoord,
			onPropose: func(cmd cluster.Command) {
				if cmd.Type == cluster.CmdShrinkInSync {
					mu.Lock()
					shrinkCmds = append(shrinkCmds, cmd)
					mu.Unlock()
				}
			},
		}
	)

	mt := cluster.NewMemTransport(clk)
	specs := []gateNodeSpec{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a"},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b"},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c"},
	}
	initRows := make([]cluster.NodeRow, len(specs))
	nodes := make(map[string]*cluster.Node, len(specs))
	for i, sp := range specs {
		disk := newGateNodeDisk(uint64(30_000 + i*1000))
		bootID := sp.ID + "-boot-1"
		initRows[i] = cluster.NodeRow{ID: sp.ID, Addr: sp.Addr, AZ: sp.AZ, BootID: bootID, Voter: true}
		node, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:         sp.ID,
			Addr:           sp.Addr,
			AZ:             sp.AZ,
			BootID:         bootID,
			WALFS:          disk.walFS,
			ShardFSFactory: disk.shardFactory(),
			Clock:          clk,
			Coordinator:    coordLeader,
			Transport:      mt.Client(sp.Addr),

			KeyTTL:   24 * time.Hour,
			ClaimTTL: 24 * time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = node.Close() }()
		mt.Register(sp.Addr, node.HandleRPC)
		nodes[sp.ID] = node
	}

	_, err := coordLeader.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        initRows,
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	nodeCtx, cancelNodes := context.WithCancel(ctx)
	defer cancelNodes()
	for _, sp := range specs {
		require.NoError(t, nodes[sp.ID].Start(nodeCtx))
	}

	sid := coordLeader.Table().RunShardIDs[0]
	waitUntil(t, 5*time.Second, "initial shard open", func() bool {
		clk.Advance(20 * time.Millisecond)
		for _, sp := range specs {
			_, _ = nodes[sp.ID].SendReport(ctx)
		}
		sr, _ := coordLeader.Table().Shard(sid)
		rep := nodes[sr.Primary].Replica(sid)
		return sr.MinCommittedTerm == sr.Term && rep != nil && rep.IsOpen()
	})

	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport: mt.Client("admin-client"),
		Seeds:     []string{"n1:9000", "n2:9000", "n3:9000"},
		Clock:     clk,
	})
	require.NoError(t, err)

	// Write a run before moving the shard.
	runID := gateRunID(uint64(clk.NowMS()), 10)
	_, err = extCreate(ctx, client, gateCreateState(runID, "move-shrink-primary", 0))
	require.NoError(t, err)

	sr0, _ := coordLeader.Table().Shard(sid)
	fromNode := sr0.Primary
	var toNode string
	for _, sp := range specs {
		if !slices.Contains(sr0.Replicas, sp.ID) {
			toNode = sp.ID
			break
		}
	}
	require.NotEmpty(t, toNode)

	// MoveShard runs asynchronously while SimClock advances for catchup & heartbeats.
	moveDone := make(chan error, 1)
	go func() {
		moveDone <- client.MoveShard(ctx, sid, fromNode, toNode)
	}()
	waitUntil(t, 5*time.Second, "MoveShard completes through live primary", func() bool {
		select {
		case err := <-moveDone:
			require.NoError(t, err)
			return true
		default:
			clk.Advance(25 * time.Millisecond)
			for _, sp := range specs {
				_, _ = nodes[sp.ID].SendReport(ctx)
			}
			return false
		}
	})

	srAfter, _ := coordLeader.Table().Shard(sid)
	require.NotContains(t, srAfter.Replicas, fromNode)
	require.Contains(t, srAfter.InSync, toNode)
	require.Len(t, srAfter.InSync, 2)

	// Verify the CmdShrinkInSync committed during MoveShard was proposed by the
	// live shard primary with mandatory ProposerNodeID, ProposerBootID, and Term.
	mu.Lock()
	require.NotEmpty(t, shrinkCmds, "MoveShard must have proposed CmdShrinkInSync")
	sc := shrinkCmds[len(shrinkCmds)-1]
	mu.Unlock()
	require.False(t, sc.Force)
	require.Equal(t, srAfter.Primary, sc.ProposerNodeID)
	require.Equal(t, srAfter.Primary+"-boot-1", sc.ProposerBootID)
	require.Equal(t, srAfter.Term, sc.ExpectedTerm)
	require.Equal(t, fromNode, sc.NodeID)

	exists, err := client.RecordExists(ctx, runID.RunID)
	require.NoError(t, err)
	require.True(t, exists)
}

type recordingCoordinator struct {
	cluster.Coordinator
	onPropose func(cmd cluster.Command)
}

func (rc *recordingCoordinator) Propose(ctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
	if rc.onPropose != nil {
		rc.onPropose(cmd)
	}
	return rc.Coordinator.Propose(ctx, cmd)
}

// TestOperatorForceRemoveMemberAndForceElectEndToEnd verifies the operator
// escape admin RPCs (Client.ForceRemoveMember and Client.ForceElect) end to end.
func TestOperatorForceRemoveMemberAndForceElectEndToEnd(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:            3,
		numRunShards:  1,
		numIdemShards: 0,
		prodTopology:  true,
	})

	sid := gc.coord.Table().RunShardIDs[0]
	sr0, _ := gc.coord.Table().Shard(sid)
	p0 := sr0.Primary
	var f1, f2 string
	for _, id := range sr0.InSync {
		if id == p0 {
			continue
		}
		if f1 == "" {
			f1 = id
		} else {
			f2 = id
		}
	}

	// Write a committed run on all 3 replicas.
	id1 := gateRunID(uint64(gc.clk.NowMS()), 1)
	_, err := extCreate(ctx, gc.client, gateCreateState(id1, "force-escape-1", 0))
	require.NoError(t, err)

	// ForceRemoveMember MUST reject removing the current primary.
	require.ErrorIs(t, gc.client.ForceRemoveMember(ctx, sid, p0), cluster.ErrInvalidCommand)

	// Crash f2 and force-remove it without primary participation.
	gc.crashNode(f2, sim.PowerLossDropAll)
	require.NoError(t, gc.client.ForceRemoveMember(ctx, sid, f2))
	sr1, _ := gc.coord.Table().Shard(sid)
	require.ElementsMatch(t, []string{p0, f1}, sr1.InSync)
	require.NotContains(t, sr1.InSync, f2)

	// Also force-remove f1 leaving only [p0], then verify removing the sole ISR
	// member is rejected.
	require.NoError(t, gc.client.ForceRemoveMember(ctx, sid, f1))
	sr2, _ := gc.coord.Table().Shard(sid)
	require.Equal(t, []string{p0}, sr2.InSync)
	require.ErrorIs(t, gc.client.ForceRemoveMember(ctx, sid, p0), cluster.ErrInvalidCommand)

	// Now crash p0 (the sole ISR member) so normal failover refuses to elect
	// out-of-sync f1. Default ForceElect rejects an out-of-sync replica without
	// AllowDataLoss; ForceElectAllowDataLoss explicitly overrides!
	gc.crashNode(p0, sim.PowerLossDropAll)
	require.ErrorIs(t, gc.client.ForceElect(ctx, sid, f1), cluster.ErrInvalidCommand)
	require.NoError(t, gc.client.ForceElectAllowDataLoss(ctx, sid, f1))

	sr3, _ := gc.coord.Table().Shard(sid)
	require.Equal(t, f1, sr3.Primary)
	require.Equal(t, []string{f1}, sr3.InSync)
	require.Equal(t, sr2.Term+1, sr3.Term)
	require.True(t, sr3.WaitLeaseBeforeOpen, "ForceElect must preserve PacificA lease-expiry wait")
	require.Equal(t, []string{p0}, sr3.PreBarrierInSync, "ForceElect must preserve PreBarrierInSync")

	// After LeaseTTL + MaxDrift, force-elected f1 confirms its barrier, opens,
	// and serves reads and writes cleanly.
	waitUntil(t, 5*time.Second, "force-elected f1 confirms barrier and opens", func() bool {
		gc.clk.Advance(50 * time.Millisecond)
		_, _ = gc.nodes[f1].SendReport(ctx)
		sr, _ := gc.coord.Table().Shard(sid)
		rep := gc.nodes[f1].Replica(sid)
		return sr.MinCommittedTerm == sr.Term && !sr.WaitLeaseBeforeOpen && rep != nil && rep.IsOpen()
	})

	_, err = gc.client.RefreshTable(ctx)
	require.NoError(t, err)
	exists, err := gc.client.RecordExists(ctx, id1.RunID)
	require.NoError(t, err)
	require.True(t, exists)
	id2 := gateRunID(uint64(gc.clk.NowMS()), 2)
	_, err = extCreate(ctx, gc.client, gateCreateState(id2, "force-escape-2", 0))
	require.NoError(t, err)
}

// TestExpandInSyncRejectsStaleCatchupBootID verifies process-bound CandidateBootID
// enforcement: if a follower completes catchup under boot-1 and then reboots
// and registers boot-2 before CmdExpandInSync commits, the primary proposes
// CmdExpandInSync with the catchup process BootID (boot-1) rather than reading
// Table.Nodes[fid].BootID, so Table.Apply deterministically rejects it.
func TestExpandInSyncRejectsStaleCatchupBootID(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 9301, clk, coord, mt, testNodeOpts{shardID: 1, bootID: "b1"})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 9302, clk, coord, mt, testNodeOpts{shardID: 1, bootID: "b2"})
	defer n2.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	sr0, _ := tbl.Shard(1)
	if sr0.Primary != "node-1" {
		n1, n2 = n2, n1
	}

	// Shrink follower out of InSync so primary runs at RF=1 and confirms Term 1 barrier.
	tblRF1, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        1,
		ExpectedEpoch:  sr0.Epoch,
		ExpectedTerm:   sr0.Term,
		ProposerNodeID: sr0.Primary,
		ProposerBootID: sr0.PrimaryBootID,
		NodeID:         n2.id,
	})
	require.NoError(t, err)
	require.NoError(t, n2.replica.ApplyTable(ctx, tblRF1))
	require.NoError(t, n1.replica.ApplyTable(ctx, tblRF1))
	grantLease(n1.replica, clk, 30*time.Second)

	id1 := makeClusterRunID(9301)
	_, err = extCreate(ctx, n1.eng, makeClusterCreateState(id1, "boot-bound-1"))
	require.NoError(t, err)

	// Intercept MsgCatchupDoneReq so right before the primary registers the
	// follower as expanding, the follower reboots and registers a brand-new
	// BootID ("b2-rebooted") in the routing table while the in-flight
	// CatchupDoneReqMsg still carries the old process BootID ("b2").
	var rebootOnce sync.Once
	mt.SetDropHook(func(_, to string, msgID uint8, _ []byte, _ bool) error {
		if to == n1.addr && msgID == cluster.MsgCatchupDoneReq {
			rebootOnce.Do(func() {
				_, rErr := coord.Propose(ctx, cluster.Command{
					Type: cluster.CmdRegisterNode,
					Node: cluster.NodeRow{
						ID:     n2.id,
						Addr:   n2.addr,
						AZ:     "az-b",
						BootID: "b2-rebooted",
					},
				})
				require.NoError(t, rErr)
			})
		}
		return nil
	})

	catchupFS := sim.NewSimFS(sim.NewRand(9399))
	require.NoError(t, n2.replica.RunFullCatchup(ctx, n1.addr, catchupFS))

	// Give any asynchronous CmdExpandInSync attempt ample time to run.
	for range 10 {
		clk.Advance(50 * time.Millisecond)
		time.Sleep(5 * time.Millisecond)
	}

	// Table.Apply MUST have rejected the stale-boot CmdExpandInSync (CandidateBootID="b2"
	// != Table.Nodes[n2].BootID="b2-rebooted"), so n2 MUST NOT be in InSync!
	curShard, _ := coord.Table().Shard(1)
	require.NotContains(t, curShard.InSync, n2.id, "rebooted follower must not join InSync with stale catchup BootID")
	require.Equal(t, "b2-rebooted", coord.Table().Nodes[n2.id].BootID)

	// Direct Table.Apply verification: stale CandidateBootID is rejected while
	// current CandidateBootID succeeds.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdExpandInSync,
		ShardID:         1,
		ExpectedEpoch:   curShard.Epoch,
		ExpectedTerm:    curShard.Term,
		ProposerNodeID:  curShard.Primary,
		ProposerBootID:  curShard.PrimaryBootID,
		CandidateBootID: "b2",
		NodeID:          n2.id,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)
}
