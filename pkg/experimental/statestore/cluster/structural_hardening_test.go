package cluster_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestUnmountForgetWALAndReassignForcesCleanFullCatchup verifies that
// unmounting a removed shard with forgetWAL=true wipes local cold/aux files
// and durably appends RecShardReset(0,0,0) before ForgetShard so that after
// WAL rotation and reclamation, re-assigning the same shard forces a clean
// full snapshot catchup rather than delta-rejoining over reclaimed WAL gaps.
func TestUnmountForgetWALAndReassignForcesCleanFullCatchup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_100_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	specs := []gateNodeSpec{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a"},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b"},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c"},
	}
	nodes := make(map[string]*cluster.Node, len(specs))
	disks := make(map[string]*gateNodeDisk, len(specs))
	initNodes := make([]cluster.NodeRow, len(specs))

	var (
		catchupMu       sync.Mutex
		catchupReqs     []cluster.CatchupStartReqMsg
		catchupResps    []cluster.CatchupStartRespMsg
		recordingTarget atomic.Value // string nodeID
	)
	recordingTarget.Store("")

	for i, sp := range specs {
		disk := newGateNodeDisk(uint64(41_000 + i*1000))
		disks[sp.ID] = disk
		bootID := sp.ID + "-boot-1"
		initNodes[i] = cluster.NodeRow{ID: sp.ID, Addr: sp.Addr, AZ: sp.AZ, BootID: bootID, Voter: true}
		n, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:          sp.ID,
			Addr:            sp.Addr,
			AZ:              sp.AZ,
			BootID:          bootID,
			WALFS:           disk.walFS,
			ShardFSFactory:  disk.shardFactory(),
			WALSegmentBytes: 4096, // small segments so WAL rotates and reclaims deterministically
			DisableLZ4WAL:   true,
			Clock:           clk,
			Coordinator:     coord,
			Transport:       mt.Client(sp.Addr),

			KeyTTL:   24 * time.Hour,
			ClaimTTL: 24 * time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = n.Close() }()
		nodes[sp.ID] = n

		nodeRef := n
		mt.Register(sp.Addr, func(c context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			respID, respBytes, err := nodeRef.HandleRPC(c, msgID, payload)
			if err == nil && msgID == cluster.MsgCatchupStartReq {
				if req, decErr := cluster.DecodeCatchupStartReq(payload); decErr == nil {
					if target, _ := recordingTarget.Load().(string); target != "" && req.FollowerID == target {
						resp, _ := cluster.DecodeCatchupStartResp(respBytes)
						catchupMu.Lock()
						catchupReqs = append(catchupReqs, req)
						catchupResps = append(catchupResps, resp)
						catchupMu.Unlock()
					}
				}
			}
			return respID, respBytes, err
		})
	}

	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        initNodes,
		RF:           2,
		NumRunShards: 2, // 2 shards so the second shard advances & rotates the shared WAL
	})
	require.NoError(t, err)

	nodeCtx, cancelNodes := context.WithCancel(ctx)
	defer cancelNodes()
	for _, sp := range specs {
		require.NoError(t, nodes[sp.ID].Start(nodeCtx))
	}

	sid := coord.Table().RunShardIDs[0]
	otherSID := coord.Table().RunShardIDs[1]
	waitUntilSim(t, clk, 50*time.Second, "all shards open", func() bool {
		clk.Advance(20 * time.Millisecond)
		for _, sp := range specs {
			_, _ = nodes[sp.ID].SendReport(ctx)
		}
		for _, id := range []uint32{sid, otherSID} {
			sr, _ := coord.Table().Shard(id)
			rep := nodes[sr.Primary].Replica(id)
			if sr.MinCommittedTerm != sr.Term || rep == nil || !rep.IsOpen() {
				return false
			}
		}
		return true
	})

	sr0, _ := coord.Table().Shard(sid)
	primID := sr0.Primary
	var removedID, spareID string
	for _, r := range sr0.Replicas {
		if r != primID {
			removedID = r
		}
	}
	for _, sp := range specs {
		if !slices.Contains(sr0.Replicas, sp.ID) {
			spareID = sp.ID
		}
	}
	require.NotEmpty(t, removedID)
	require.NotEmpty(t, spareID)

	// Write committed runs before removal so removedID persists LSNs on sid.
	var beforeIDs []statev2.ID
	for i := range 6 {
		id := gateRunID(uint64(clk.NowMS()), uint64(100+i))
		_, err := extCreate(ctx, nodes[primID].Engine(sid), gateCreateState(id, fmt.Sprintf("before-remove-%d", i), 512))
		require.NoError(t, err)
		beforeIDs = append(beforeIDs, id)
	}
	preRemoveLSN := nodes[primID].Engine(sid).CommittedLSN()
	waitUntil(t, 3*time.Second, "removedID applies initial runs", func() bool {
		return nodes[removedID].Engine(sid).AppliedLSN() >= preRemoveLSN
	})

	// Move sid off removedID onto spareID via RF+1 add -> catchup -> shrink -> remove.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdAddReplica,
		ShardID:       sid,
		ExpectedEpoch: coord.Table().Shards[sid].Epoch,
		NodeID:        spareID,
	})
	require.NoError(t, err)
	waitUntilSim(t, clk, 60*time.Second, "spareID joins InSync", func() bool {
		clk.Advance(25 * time.Millisecond)
		for _, sp := range specs {
			_, _ = nodes[sp.ID].SendReport(ctx)
		}
		sr, _ := coord.Table().Shard(sid)
		return slices.Contains(sr.InSync, spareID)
	})

	curSR, _ := coord.Table().Shard(sid)
	require.NoError(t, nodes[primID].SendPrimaryShrink(ctx, primID, sid, removedID, curSR.Term, curSR.Epoch))
	curSR, _ = coord.Table().Shard(sid)
	_, err = coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdRemoveReplica,
		ShardID:       sid,
		ExpectedEpoch: curSR.Epoch,
		NodeID:        removedID,
	})
	require.NoError(t, err)

	// Ensure removedID has completed ReconcileTable (including unmountShard with
	// forgetWAL=true, wipe, AppendShardReset(0,0,0), and ForgetShard).
	require.NoError(t, nodes[removedID].ReconcileTable(ctx, coord.Table()))
	require.Nil(t, nodes[removedID].Replica(sid))

	// Verify WAL.ShardState(sid) was durably reset to (0, 0, 0).
	stAfterUnmount, _ := nodes[removedID].WALCoordinator().WAL().ShardState(sid)
	require.Equal(t, uint64(0), stAfterUnmount.LastTerm, "unmountShard(forgetWAL=true) must reset WAL LastTerm to 0")
	require.Equal(t, uint64(0), stAfterUnmount.DurableLSN, "unmountShard(forgetWAL=true) must reset WAL DurableLSN to 0")
	require.Equal(t, uint64(0), stAfterUnmount.PrefixHash, "unmountShard(forgetWAL=true) must reset WAL PrefixHash to 0")

	// Write more runs to sid while removedID is gone AND write traffic to
	// otherSID (if hosted on removedID) or directly rotate+reclaim removedID's WAL.
	var afterIDs []statev2.ID
	for i := range 6 {
		id := gateRunID(uint64(clk.NowMS()), uint64(200+i))
		_, err := extCreate(ctx, nodes[primID].Engine(sid), gateCreateState(id, fmt.Sprintf("after-remove-%d", i), 512))
		require.NoError(t, err)
		afterIDs = append(afterIDs, id)
	}
	if otherSR, ok := coord.Table().Shard(otherSID); ok && slices.Contains(otherSR.Replicas, removedID) {
		for i := range 10 {
			id := gateRunID(uint64(clk.NowMS()), uint64(300+i))
			_, err := extCreate(ctx, nodes[otherSR.Primary].Engine(otherSID), gateCreateState(id, fmt.Sprintf("rotate-%d", i), 1024))
			require.NoError(t, err)
		}
	}
	_, _ = nodes[removedID].ReclaimSharedWAL()

	// Re-assign sid back to removedID and record its catchup requests.
	recordingTarget.Store(removedID)
	curSR, _ = coord.Table().Shard(sid)
	_, err = coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdAddReplica,
		ShardID:       sid,
		ExpectedEpoch: curSR.Epoch,
		NodeID:        removedID,
	})
	require.NoError(t, err)

	waitUntilSim(t, clk, 60*time.Second, "removedID rejoins InSync via full catchup", func() bool {
		clk.Advance(25 * time.Millisecond)
		for _, sp := range specs {
			_, _ = nodes[sp.ID].SendReport(ctx)
		}
		sr, _ := coord.Table().Shard(sid)
		return slices.Contains(sr.InSync, removedID)
	})

	// Verify removedID started from LocalLSN==0 and ran a clean full snapshot catchup (DeltaMode==false).
	catchupMu.Lock()
	require.NotEmpty(t, catchupReqs, "expected at least one CatchupStartReq after reassign")
	require.Equal(t, uint64(0), catchupReqs[0].LocalLSN, "reassigned shard must start from LocalLSN 0 after RecShardReset(0,0,0)")
	require.False(t, catchupResps[0].DeltaMode, "reassigned shard must use full snapshot catchup, not WAL delta")
	catchupMu.Unlock()

	// Transfer primary to removedID and verify every committed run (before AND
	// after removal) exists intact.
	curSR, _ = coord.Table().Shard(sid)
	require.NoError(t, nodes[primID].SendTransferPrimary(ctx, primID, sid, removedID, curSR.Term))
	waitUntilSim(t, clk, 50*time.Second, "removedID opens as new primary", func() bool {
		clk.Advance(20 * time.Millisecond)
		for _, sp := range specs {
			_, _ = nodes[sp.ID].SendReport(ctx)
		}
		rep := nodes[removedID].Replica(sid)
		return rep != nil && rep.IsOpen() && rep.Mode() == cluster.ModePrimary
	})

	for i, id := range append(beforeIDs, afterIDs...) {
		ex, err := nodes[removedID].Engine(sid).RecordExists(ctx, id.RunID)
		require.NoError(t, err, "run %d", i)
		require.True(t, ex, "committed run %d missing after unmount+forgetWAL+reassign", i)
	}
}

// TestRF3MultiDrainAtRFPlusOneMakesProgressWithoutDeadlock verifies that an
// RF=3 shard already at RF+1 with two draining replicas [N1(Drain), N2(Drain),
// N3, N4] drains N1 first to free the RF+1 slot and then adds N5 and drains N2
// without deadlocking or ever dipping below RF=3 in InSync.
func TestRF3MultiDrainAtRFPlusOneMakesProgressWithoutDeadlock(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	_, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3"},
			{ID: "n4", Addr: "n4:9000", AZ: "az-a", BootID: "b4"},
			{ID: "n5", Addr: "n5:9000", AZ: "az-b", BootID: "b5"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := coord.Table().RunShardIDs[0]

	// Confirm Term 1 barrier so transfers are allowed.
	sr0 := coord.Table().Shards[sid]
	_, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        sid,
		ExpectedEpoch:  sr0.Epoch,
		ExpectedTerm:   sr0.Term,
		NodeID:         sr0.Primary,
		ProposerNodeID: sr0.Primary,
		ProposerBootID: sr0.PrimaryBootID,
		Term:           sr0.Term,
	})
	require.NoError(t, err)

	// Ensure replicas start as [n1, n2, n3, n4] all InSync, with n1 and n2 drained.
	sr := coord.Table().Shards[sid]
	var fourth string
	for _, id := range []string{"n1", "n2", "n3", "n4"} {
		if !slices.Contains(sr.Replicas, id) {
			fourth = id
			break
		}
	}
	require.NotEmpty(t, fourth)
	_, err = coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdAddReplica,
		ShardID:       sid,
		ExpectedEpoch: sr.Epoch,
		NodeID:        fourth,
	})
	require.NoError(t, err)
	sr = coord.Table().Shards[sid]
	_, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdBeginExpand,
		ShardID:         sid,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		ProposerNodeID:  sr.Primary,
		ProposerBootID:  sr.PrimaryBootID,
		CandidateBootID: coord.Table().Nodes[fourth].BootID,
		NodeID:          fourth,
	})
	require.NoError(t, err)
	sr = coord.Table().Shards[sid]
	_, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdExpandInSync,
		ShardID:         sid,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		ProposerNodeID:  sr.Primary,
		ProposerBootID:  sr.PrimaryBootID,
		CandidateBootID: coord.Table().Nodes[fourth].BootID,
		NodeID:          fourth,
	})
	require.NoError(t, err)

	// Mark BOTH n1 and n2 as Drain simultaneously while at RF+1 = 4 replicas.
	for _, drainID := range []string{"n1", "n2"} {
		_, err = coord.Propose(ctx, cluster.Command{
			Type:   cluster.CmdSetNodeDegraded,
			NodeID: drainID,
			Drain:  new(true),
		})
		require.NoError(t, err)
	}

	reportAll := func() {
		tbl := coord.Table()
		cur := tbl.Shards[sid]
		for _, id := range []string{"n1", "n2", "n3", "n4", "n5"} {
			shards := map[uint32]cluster.ShardReport{}
			if slices.Contains(cur.Replicas, id) {
				role := "follower"
				open := false
				if id == cur.Primary {
					role = "primary"
					open = true
				}
				shards[sid] = cluster.ShardReport{
					ShardID:            sid,
					Epoch:              cur.Epoch,
					Term:               cur.Term,
					LastTerm:           cur.Term,
					DurableLSN:         10,
					AppliedLSN:         10,
					CommittedLSN:       10,
					Role:               role,
					Open:               open,
					TermBarrierDurable: true,
				}
			}
			_, rErr := coord.Report(ctx, cluster.NodeReport{
				NodeID:   id,
				BootID:   tbl.Nodes[id].BootID,
				SentMono: clk.MonoNow(),
				Shards:   shards,
			})
			require.NoError(t, rErr)
		}
	}

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                        clk,
		AllowUnfencedTransferForTest: true,
		PrimaryShrinkFunc: func(ctx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
			tbl := coord.Table()
			_, pErr := coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdShrinkInSync,
				ShardID:        shardID,
				ExpectedEpoch:  expectedEpoch,
				ExpectedTerm:   expectedTerm,
				ProposerNodeID: primaryNodeID,
				ProposerBootID: tbl.Nodes[primaryNodeID].BootID,
				NodeID:         targetNodeID,
			})
			return pErr
		},
	})

	// Drive controller steps and simulate catchup + barrier confirmation as needed.
	for range 16 {
		reportAll()
		require.NoError(t, ctrl.Step(ctx))
		cur := coord.Table().Shards[sid]
		require.GreaterOrEqual(t, len(cur.InSync), 3, "ISR must never dip below RF=3 during multi-drain")

		// Confirm term barrier after any TransferPrimary.
		if cur.MinCommittedTerm < cur.Term {
			_, err = coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        sid,
				ExpectedEpoch:  cur.Epoch,
				ExpectedTerm:   cur.Term,
				NodeID:         cur.Primary,
				ProposerNodeID: cur.Primary,
				ProposerBootID: cur.PrimaryBootID,
				Term:           cur.Term,
			})
			require.NoError(t, err)
			cur = coord.Table().Shards[sid]
		}

		// Simulate catchup expansion for newly added n5.
		if slices.Contains(cur.Replicas, "n5") && !slices.Contains(cur.InSync, "n5") {
			_, err = coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdBeginExpand,
				ShardID:         sid,
				ExpectedEpoch:   cur.Epoch,
				ExpectedTerm:    cur.Term,
				ProposerNodeID:  cur.Primary,
				ProposerBootID:  cur.PrimaryBootID,
				CandidateBootID: coord.Table().Nodes["n5"].BootID,
				NodeID:          "n5",
			})
			require.NoError(t, err)
			cur = coord.Table().Shards[sid]
			_, err = coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdExpandInSync,
				ShardID:         sid,
				ExpectedEpoch:   cur.Epoch,
				ExpectedTerm:    cur.Term,
				ProposerNodeID:  cur.Primary,
				ProposerBootID:  cur.PrimaryBootID,
				CandidateBootID: coord.Table().Nodes["n5"].BootID,
				NodeID:          "n5",
			})
			require.NoError(t, err)
		}

		cur = coord.Table().Shards[sid]
		if !slices.Contains(cur.Replicas, "n1") && !slices.Contains(cur.Replicas, "n2") && len(cur.Replicas) == 3 {
			break
		}
	}

	finalSR := coord.Table().Shards[sid]
	require.ElementsMatch(t, []string{"n3", "n4", "n5"}, finalSR.Replicas, "both drained nodes n1 and n2 must be replaced cleanly")
	require.ElementsMatch(t, []string{"n3", "n4", "n5"}, finalSR.InSync)
}

// TestNonLeaderPrimaryForwardsTimeoutShrinkToLeaderController verifies that a
// primary running on a non-leader storage node (RemoteCoordinator) forwards
// hard AckTimeout shrink proposals to the leader's Controller.ProposeTimeoutShrink
// via MsgLeaderTimeoutShrinkReq so the quiet-primary and RF=1 circuit-breaker
// guards apply uniformly across all storage nodes.
func TestNonLeaderPrimaryForwardsTimeoutShrinkToLeaderController(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:    clk,
		LeaseTTL: cluster.DefaultLeaseTTL,
	})

	// n1 is the coordinator leader voter (hosts Controller).
	d1 := newGateNodeDisk(42_001)
	n1, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n1",
		Addr:           "n1:9000",
		AZ:             "az-a",
		BootID:         "n1-b1",
		Voter:          true,
		WALFS:          d1.walFS,
		ShardFSFactory: d1.shardFactory(),
		Clock:          clk,
		Coordinator:    coord,
		Controller:     ctrl,
		Transport:      mt.Client("n1:9000"),

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = n1.Close() }()

	var leaderShrinkRPCs atomic.Int32
	mt.Register("n1:9000", func(c context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == cluster.MsgLeaderTimeoutShrinkReq {
			leaderShrinkRPCs.Add(1)
		}
		return n1.HandleRPC(c, msgID, payload)
	})

	// n2 is a non-leader pure storage node using RemoteCoordinator (no local Controller).
	rc2, err := cluster.NewRemoteCoordinator(cluster.RemoteCoordinatorConfig{
		Transport: mt.Client("n2:9000"),
		Seeds:     []string{"n1:9000"},
		Clock:     clk,
	})
	require.NoError(t, err)
	defer func() { _ = rc2.Close() }()

	d2 := newGateNodeDisk(42_002)
	n2, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n2",
		Addr:           "n2:9000",
		AZ:             "az-b",
		BootID:         "n2-b1",
		WALFS:          d2.walFS,
		ShardFSFactory: d2.shardFactory(),
		Clock:          clk,
		Coordinator:    rc2,
		Transport:      mt.Client("n2:9000"),
		AckTimeout:     100 * time.Millisecond,

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = n2.Close() }()
	mt.Register("n2:9000", n2.HandleRPC)

	// Initialize RF=2 with 2 shards so we can trip the RF=1 circuit breaker
	// (ratio 0.10: 1 RF=1 shard out of 2 = 50% >= 10%).
	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-b1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-b1", Voter: false},
		},
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)

	sid0, sid1 := tbl.RunShardIDs[0], tbl.RunShardIDs[1]
	// Force n2 as primary on sid1 so the non-leader storage node is primary.
	if sr1, _ := coord.Table().Shard(sid1); sr1.Primary != "n2" {
		_, err = coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         sid1,
			ExpectedEpoch:   sr1.Epoch,
			ExpectedTerm:    sr1.Term,
			NodeID:          "n2",
			CandidateBootID: "n2-b1",
			NewInSync:       []string{"n2", "n1"},
			Force:           true,
		})
		require.NoError(t, err)
	}

	_, err = rc2.RefreshTable(ctx)
	require.NoError(t, err)
	require.NoError(t, n1.ReconcileTable(ctx, coord.Table()))
	require.NoError(t, n2.ReconcileTable(ctx, coord.Table()))
	// both shards confirm their barriers first.  a later barrier on sid0 bumps
	// its epoch and makes the shrink below fail on a stale epoch.
	waitUntilSim(t, clk, 50*time.Second, "sid1 primary n2 opens and sid0 confirms its barrier", func() bool {
		clk.Advance(20 * time.Millisecond)
		_, _ = n1.SendReport(ctx)
		_, _ = n2.SendReport(ctx)
		sr0, _ := coord.Table().Shard(sid0)
		sr1, _ := coord.Table().Shard(sid1)
		return sr0.MinCommittedTerm == sr0.Term && sr1.MinCommittedTerm == sr1.Term && n2.Replica(sid1).IsOpen()
	})

	// Drop sid0 to RF=1 (and stop its shrunk follower so sid0 stays stably at
	// RF=1) so the RF=1 circuit breaker is tripped for live followers.
	sr0, _ := coord.Table().Shard(sid0)
	otherOn0 := "n2"
	otherNodeOn0 := n2
	if sr0.Primary == "n2" {
		otherOn0 = "n1"
		otherNodeOn0 = n1
	}
	otherNodeOn0.Replica(sid0).Stop()
	_, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        sid0,
		ExpectedEpoch:  sr0.Epoch,
		ExpectedTerm:   sr0.Term,
		ProposerNodeID: sr0.Primary,
		ProposerBootID: sr0.PrimaryBootID,
		NodeID:         otherOn0,
	})
	require.NoError(t, err)

	// Block only MsgReplBatch from n2 -> n1 while keeping coordinator RPCs and
	// n1's heartbeats live! n2 hits AckTimeout on live follower n1, forwards
	// MsgLeaderTimeoutShrinkReq to n1's Controller, and the RF=1 circuit breaker
	// MUST reject the shrink so sid1 stays at RF=2!
	mt.Register("n1:9000", func(c context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == cluster.MsgLeaderTimeoutShrinkReq {
			leaderShrinkRPCs.Add(1)
		}
		if msgID == cluster.MsgReplBatch {
			return 0, nil, cluster.ErrPeerUnavailable
		}
		return n1.HandleRPC(c, msgID, payload)
	})

	writeCtx, cancelWrite := context.WithCancel(ctx)
	defer cancelWrite()
	writeDone := make(chan error, 1)
	writeID := gateRunID(uint64(clk.NowMS()), 777)
	go func() {
		_, wErr := extCreate(writeCtx, n2.Engine(sid1), gateCreateState(writeID, "forwarded-timeout-shrink", 32))
		writeDone <- wErr
	}()

	waitUntilSim(t, clk, 100*time.Second, "n2 forwards MsgLeaderTimeoutShrinkReq to leader controller", func() bool {
		clk.Advance(40 * time.Millisecond)
		_, _ = n1.SendReport(ctx)
		_, _ = n2.SendReport(ctx)
		return leaderShrinkRPCs.Load() > 0
	})

	// Circuit breaker must have refused shrinking live follower n1!
	sr1Now, _ := coord.Table().Shard(sid1)
	require.ElementsMatch(t, []string{"n2", "n1"}, sr1Now.InSync, "leader controller circuit breaker must block non-leader timeout shrink of live follower")

	// Now let n1 stop heartbeating (genuinely dead past NodeDeadAfter=2s) while
	// n2 continues heartbeating: the forwarded timeout shrink MUST succeed!
	for range 25 {
		clk.Advance(100 * time.Millisecond)
		_, _ = n2.SendReport(ctx)
		if sr1, _ := coord.Table().Shard(sid1); slices.Equal(sr1.InSync, []string{"n2"}) {
			break
		}
	}
	waitUntilSim(t, clk, 120*time.Second, "forwarded timeout shrink succeeds once follower is dead", func() bool {
		clk.Advance(50 * time.Millisecond)
		_, _ = n2.SendReport(ctx)
		sr1, _ := coord.Table().Shard(sid1)
		return slices.Equal(sr1.InSync, []string{"n2"})
	})
	// with n1 out of the in-sync set, the write that waited on n1 commits on
	// n2 alone.
	select {
	case wErr := <-writeDone:
		require.NoError(t, wErr)
	case <-time.After(20 * time.Second):
		t.Fatal("the write blocked on dead follower n1 did not commit after the shrink")
	}
	exists, err := n2.Engine(sid1).RecordExists(ctx, writeID.RunID)
	require.NoError(t, err)
	require.True(t, exists)
}

type countingCoord struct {
	cluster.Coordinator
	reportCount atomic.Int64
}

func (c *countingCoord) Report(ctx context.Context, rep cluster.NodeReport) (cluster.ReportReply, error) {
	c.reportCount.Add(1)
	return c.Coordinator.Report(ctx, rep)
}

// TestRefusedPromotionDoesNotCauseSendReportStorm verifies that when a replica
// refuses promotion (e.g. ErrCatchupAborted due to latched NeedsCatchup),
// Node.ReconcileTable / maybeRetryReconcile applies bounded per-version backoff
// and does not tight-loop reportWakeCh into a SendReport storm.
func TestRefusedPromotionDoesNotCauseSendReportStorm(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_300_000, 0))
	memCoord := cluster.NewMemCoordinator(clk)
	defer func() { _ = memCoord.Close() }()
	cc := &countingCoord{Coordinator: memCoord}
	mt := cluster.NewMemTransport(clk)

	d1 := newGateNodeDisk(43_001)
	n1, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n1",
		Addr:           "n1:9000",
		AZ:             "az-a",
		BootID:         "n1-b1",
		WALFS:          d1.walFS,
		ShardFSFactory: d1.shardFactory(),
		Clock:          clk,
		Coordinator:    cc,
		Transport:      mt.Client("n1:9000"),
		ReportInterval: 300 * time.Millisecond,

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = n1.Close() }()
	mt.Register("n1:9000", n1.HandleRPC)

	tbl1, err := memCoord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-b1"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl1.RunShardIDs[0]

	// Ensure n1 starts as follower so it mounts cleanly before we latch fatal divergence.
	sr0, _ := tbl1.Shard(sid)
	if sr0.Primary == "n1" {
		_, err = memCoord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         sid,
			ExpectedEpoch:   sr0.Epoch,
			ExpectedTerm:    sr0.Term,
			NodeID:          "n2",
			CandidateBootID: "n2-b1",
			NewInSync:       []string{"n2", "n1"},
			Force:           true,
		})
		require.NoError(t, err)
	}

	nodeCtx, cancelNode := context.WithCancel(ctx)
	defer cancelNode()
	require.NoError(t, n1.Start(nodeCtx))

	// Latch fatal divergence so n1 refuses promotion with ErrCatchupAborted.
	rep := n1.Replica(sid)
	require.NotNil(t, rep)
	rep.Follower().SetNeedsCatchup(true)

	// Elect n1 as primary (Force -> WaitLeaseBeforeOpen=false -> synchronous refusal).
	sr1, _ := memCoord.Table().Shard(sid)
	_, err = memCoord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         sid,
		ExpectedEpoch:   sr1.Epoch,
		ExpectedTerm:    sr1.Term,
		NodeID:          "n1",
		CandidateBootID: "n1-b1",
		NewInSync:       []string{"n1"},
		Force:           true,
	})
	require.NoError(t, err)

	// the forced election does not wait for a lease, so the refusal is
	// synchronous.  the watch loop sees the same refusal for this table.
	require.ErrorIs(t, n1.ReconcileTable(ctx, memCoord.Table()), cluster.ErrCatchupAborted)
	const maxReports = 8
	waitReportsQuiet(t, cc, clk, -1, maxReports)
	timers := clk.Pending()
	cc.reportCount.Store(0)

	// advance 900ms of sim time, 3 report intervals.  after each step the
	// report loop sends its report and arms its next timer before the next
	// step, so the count is exact.
	for range 18 {
		clk.Advance(50 * time.Millisecond)
		waitReportsQuiet(t, cc, clk, timers, maxReports)
	}

	reports := cc.reportCount.Load()
	require.Equal(t, int64(3), reports, "a refused promotion must add no reports to the 3 periodic reports in 900ms")
}

// waitReportsQuiet waits until the report count of cc stays the same for 20
// polls in a row and clk has timers armed again (timers < 0 skips that check).
// a fired report timer is armed again only after its report is sent.  it fails
// as soon as the count passes limit, because a report storm never goes quiet.
func waitReportsQuiet(t *testing.T, cc *countingCoord, clk *sim.SimClock, timers int, limit int64) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	last := cc.reportCount.Load()
	quiet := 0
	for quiet < 20 || (timers >= 0 && clk.Pending() < timers) {
		if time.Now().After(deadline) {
			t.Fatalf("reports did not go quiet, count %d, timers %d of %d", cc.reportCount.Load(), clk.Pending(), timers)
		}
		time.Sleep(time.Millisecond)
		cur := cc.reportCount.Load()
		if cur > limit {
			t.Fatalf("refused promotion triggered a SendReport storm: %d reports", cur)
		}
		if cur == last {
			quiet++
			continue
		}
		last = cur
		quiet = 0
	}
}

func TestWatchTableReqIdleTimeoutReturnsCleanlyWithNilError(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_400_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	_, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-b1", Voter: true},
		},
		RF:           1,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	d1 := newGateNodeDisk(44_001)
	n1, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n1",
		Addr:           "n1:9000",
		AZ:             "az-a",
		BootID:         "n1-b1",
		WALFS:          d1.walFS,
		ShardFSFactory: d1.shardFactory(),
		Clock:          clk,
		Coordinator:    coord,

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = n1.Close() }()
	curVer := coord.Table().Version

	type rpcResult struct {
		respID    uint8
		respBytes []byte
		err       error
	}
	resCh := make(chan rpcResult, 1)
	timersBefore := clk.Pending()
	go func() {
		id, b, rErr := n1.HandleRPC(ctx, cluster.MsgWatchTableReq, cluster.EncodeWatchTableReq(cluster.WatchTableReq{
			AfterVersion: curVer,
			TimeoutMS:    200,
		}))
		resCh <- rpcResult{respID: id, respBytes: b, err: rErr}
	}()

	// the long poll arms one sim timer for TimeoutMS.  wait for it, then
	// advance the sim clock past it.
	waitUntil(t, 10*time.Second, "MsgWatchTableReq arms its idle timeout", func() bool {
		return clk.Pending() > timersBefore
	})
	select {
	case res := <-resCh:
		t.Fatalf("MsgWatchTableReq returned before its idle timeout: %+v", res)
	default:
	}
	clk.Advance(250 * time.Millisecond)

	select {
	case res := <-resCh:
		require.NoError(t, res.err)
		require.Equal(t, cluster.MsgWatchTableResp, res.respID)
		tbl, leader, decErr := cluster.DecodeWatchTableResp(res.respBytes)
		require.NoError(t, decErr)
		require.Nil(t, tbl)
		require.Equal(t, coord.LeaderAddr(), leader)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for idle MsgWatchTableReq to return")
	}

	_, payload, err := n1.HandleRPC(ctx, cluster.MsgWatchTableReq, cluster.EncodeWatchTableReq(cluster.WatchTableReq{
		AfterVersion: curVer - 1,
	}))
	require.NoError(t, err)
	tbl, _, err := cluster.DecodeWatchTableResp(payload)
	require.NoError(t, err)
	require.NotNil(t, tbl)
	require.Equal(t, curVer, tbl.Version)
}

type laneSpyTransport struct {
	inner     cluster.RPCTransport
	smallCall atomic.Int32
	bulkCall  atomic.Int32
}

func (s *laneSpyTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID == cluster.MsgCreateRun {
		s.smallCall.Add(1)
	}
	return s.inner.Call(ctx, addr, msgID, payload)
}

func (s *laneSpyTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID == cluster.MsgCreateRun {
		s.bulkCall.Add(1)
	}
	return s.inner.CallBulk(ctx, addr, msgID, payload)
}

// TestClientCreateNearMaxSmallFrameRoutesToBulkLane verifies that Client.Create
// switches to CallBulk when the encoded CreateRunReq exceeds
// MaxSmallFrameBytes - 32 KiB (> 224 KiB) so CreateRunResp never overflows the
// small control lane post-commit, while keeping small creates on Call.
func TestClientCreateNearMaxSmallFrameRoutesToBulkLane(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	d1 := newGateNodeDisk(45_001)
	n1, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n1",
		Addr:           "n1:9000",
		AZ:             "az-a",
		BootID:         "n1-b1",
		WALFS:          d1.walFS,
		ShardFSFactory: d1.shardFactory(),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      mt.Client("n1:9000"),

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = n1.Close() }()
	mt.Register("n1:9000", n1.HandleRPC)

	_, err = coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-b1", Voter: true},
		},
		RF:           1,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	require.NoError(t, n1.ReconcileTable(ctx, coord.Table()))
	_, err = n1.SendReport(ctx)
	require.NoError(t, err)

	spy := &laneSpyTransport{inner: mt.Client("client")}
	cli, err := cluster.NewClient(cluster.ClientConfig{
		Transport:   spy,
		Coordinator: coord,
		Clock:       clk,
	})
	require.NoError(t, err)

	// Small run (< 224 KiB): must use small control lane.
	smallID := gateRunID(uint64(clk.NowMS()), 1)
	_, err = extCreate(ctx, cli, gateCreateState(smallID, "", 128))
	require.NoError(t, err)
	require.Equal(t, int32(1), spy.smallCall.Load())
	require.Equal(t, int32(0), spy.bulkCall.Load())

	// Near-limit run (~235 KiB, between 224 KiB and 256 KiB): must use bulk lane!
	nearLimitID := gateRunID(uint64(clk.NowMS()), 2)
	cs := gateCreateState(nearLimitID, "", 0)
	bigPayload := `{"data":"` + strings.Repeat("x", 235*1024) + `"}`
	cs.Events = []json.RawMessage{json.RawMessage(bigPayload)}
	_, err = extCreate(ctx, cli, cs)
	require.NoError(t, err)
	require.Equal(t, int32(1), spy.smallCall.Load(), "near-limit CreateRunReq must not use small lane")
	require.Equal(t, int32(1), spy.bulkCall.Load(), "near-limit CreateRunReq (>224 KiB) must route over CallBulk")
}

// TestControllerFailureTimersResetOnTermChange verifies that initPrimarySince,
// unhealthyPrimarySince, and slowPrimarySince are scoped to shard.Term so an
// external ForceElect or TransferPrimary never inherits a stale timer from a
// prior term.
func TestControllerFailureTimersResetOnTermChange(t *testing.T) {
	ctx := context.Background()

	t.Run("InitAndUnhealthyPrimaryTimersResetOnExternalForceElect", func(t *testing.T) {
		clk := newFakeClock()
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()

		_, err := coord.Propose(ctx, cluster.Command{
			Type: cluster.CmdInit,
			Nodes: []cluster.NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
				{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
			},
			RF:           2,
			NumRunShards: 1,
		})
		require.NoError(t, err)
		sid := coord.Table().RunShardIDs[0]
		ctrl := cluster.NewController(coord, cluster.ControllerConfig{
			Clock:    clk,
			LeaseTTL: 1500 * time.Millisecond,
			MaxDrift: 500 * time.Millisecond,
		})

		reportState := func(primaryID, peerID string, term uint64, role string, open bool) {
			tbl := coord.Table()
			sr := tbl.Shards[sid]
			_, rErr := coord.Report(ctx, cluster.NodeReport{
				NodeID:   primaryID,
				BootID:   tbl.Nodes[primaryID].BootID,
				SentMono: clk.MonoNow(),
				Shards: map[uint32]cluster.ShardReport{
					sid: {ShardID: sid, Epoch: sr.Epoch, Term: term, LastTerm: term, Role: role, Open: open},
				},
			})
			require.NoError(t, rErr)
			_, rErr = coord.Report(ctx, cluster.NodeReport{
				NodeID:   peerID,
				BootID:   tbl.Nodes[peerID].BootID,
				SentMono: clk.MonoNow(),
				Shards: map[uint32]cluster.ShardReport{
					sid: {ShardID: sid, Epoch: sr.Epoch, Term: term, LastTerm: term, Role: "follower"},
				},
			})
			require.NoError(t, rErr)
		}

		sr1 := coord.Table().Shards[sid]
		peer1 := "n2"
		if sr1.Primary == "n2" {
			peer1 = "n1"
		}

		// Accumulate 2.9s of unhealthy timer in Term 1 (threshold = 2*1.5s = 3.0s).
		reportState(sr1.Primary, peer1, sr1.Term, "recovering", false)
		require.Empty(t, ctrl.PlanElect(ctx, coord.Table(), coord.LatestReports(), clk.MonoNow()))
		clk.Advance(2900 * time.Millisecond)
		reportState(sr1.Primary, peer1, sr1.Term, "recovering", false)
		require.Empty(t, ctrl.PlanElect(ctx, coord.Table(), coord.LatestReports(), clk.MonoNow()))

		// Externally ForceElect peer1 at Term 2 (bypassing Controller.Step!).
		_, err = coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         sid,
			ExpectedEpoch:   sr1.Epoch,
			ExpectedTerm:    sr1.Term,
			NodeID:          peer1,
			CandidateBootID: coord.Table().Nodes[peer1].BootID,
			NewInSync:       []string{peer1, sr1.Primary},
			Force:           true,
		})
		require.NoError(t, err)
		sr2 := coord.Table().Shards[sid]
		require.Equal(t, sr1.Term+1, sr2.Term)

		// Advance only 200ms in Term 2 with peer1 still closed/recovering: if Term 1's
		// timer leaked into Term 2, 2.9s + 0.2s >= 3.0s would fire immediately!
		clk.Advance(200 * time.Millisecond)
		reportState(peer1, sr1.Primary, sr2.Term, "recovering", false)
		require.Empty(t, ctrl.PlanElect(ctx, coord.Table(), coord.LatestReports(), clk.MonoNow()), "Term 2 must not inherit Term 1 unhealthyPrimarySince timer")

		// Also verify initPrimarySince resets across external ForceElect:
		// accumulate 3.5s of init timer in Term 2 (threshold = 1.5 + 0.3 + 2.0 = 3.8s).
		reportState(peer1, sr1.Primary, sr2.Term, "init", false)
		require.Empty(t, ctrl.PlanElect(ctx, coord.Table(), coord.LatestReports(), clk.MonoNow()))
		clk.Advance(3500 * time.Millisecond)
		reportState(peer1, sr1.Primary, sr2.Term, "init", false)
		require.Empty(t, ctrl.PlanElect(ctx, coord.Table(), coord.LatestReports(), clk.MonoNow()))

		// External ForceElect to sr1.Primary at Term 3.
		_, err = coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         sid,
			ExpectedEpoch:   sr2.Epoch,
			ExpectedTerm:    sr2.Term,
			NodeID:          sr1.Primary,
			CandidateBootID: coord.Table().Nodes[sr1.Primary].BootID,
			NewInSync:       []string{sr1.Primary, peer1},
			Force:           true,
		})
		require.NoError(t, err)
		sr3 := coord.Table().Shards[sid]
		clk.Advance(500 * time.Millisecond)
		reportState(sr1.Primary, peer1, sr3.Term, "init", false)
		require.Empty(t, ctrl.PlanElect(ctx, coord.Table(), coord.LatestReports(), clk.MonoNow()), "Term 3 must not inherit Term 2 initPrimarySince timer")
	})

	t.Run("SlowPrimaryTimerResetsOnExternalTransfer", func(t *testing.T) {
		clk := newFakeClock()
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()

		_, err := coord.Propose(ctx, cluster.Command{
			Type: cluster.CmdInit,
			Nodes: []cluster.NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
				{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
			},
			RF:           2,
			NumRunShards: 1,
		})
		require.NoError(t, err)
		sid := coord.Table().RunShardIDs[0]
		sr1 := coord.Table().Shards[sid]
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sr1.Epoch,
			ExpectedTerm:   sr1.Term,
			NodeID:         sr1.Primary,
			ProposerNodeID: sr1.Primary,
			ProposerBootID: sr1.PrimaryBootID,
			Term:           sr1.Term,
		})
		require.NoError(t, err)

		var transfers atomic.Int32
		ctrl := cluster.NewController(coord, cluster.ControllerConfig{
			Clock:                        clk,
			SlowPrimaryThresholdUS:       8000,
			SlowPrimaryDuration:          5 * time.Second,
			SlowPrimaryHealthyFollowerUS: 2000,
			TransferPrimaryFunc: func(_ context.Context, _ string, _ uint32, _ string, _ uint64) error {
				transfers.Add(1)
				return nil
			},
		})

		reportLat := func(primP99, folP99 uint64) {
			tbl := coord.Table()
			cur := tbl.Shards[sid]
			for _, id := range cur.Replicas {
				role := "follower"
				open := false
				p99 := folP99
				if id == cur.Primary {
					role = "primary"
					open = true
					p99 = primP99
				}
				_, rErr := coord.Report(ctx, cluster.NodeReport{
					NodeID:   id,
					BootID:   tbl.Nodes[id].BootID,
					SentMono: clk.MonoNow(),
					Shards: map[uint32]cluster.ShardReport{
						sid: {
							ShardID:            sid,
							Epoch:              cur.Epoch,
							Term:               cur.Term,
							LastTerm:           cur.Term,
							Role:               role,
							Open:               open,
							TermBarrierDurable: true,
							LocalApplyP99US:    p99,
						},
					},
				})
				require.NoError(t, rErr)
			}
		}

		// Accumulate 4.5s of slow-primary timer in Term 1 (threshold = 5s).
		reportLat(12_000, 500)
		require.NoError(t, ctrl.Step(ctx))
		clk.Advance(4500 * time.Millisecond)
		reportLat(12_000, 500)
		require.NoError(t, ctrl.Step(ctx))
		require.Equal(t, int32(0), transfers.Load())

		// Externally transfer leadership to the peer at Term 2 and confirm barrier.
		cur := coord.Table().Shards[sid]
		peer := "n2"
		if cur.Primary == "n2" {
			peer = "n1"
		}
		_, err = coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdTransferPrimary,
			ShardID:         sid,
			ExpectedEpoch:   cur.Epoch,
			ExpectedTerm:    cur.Term,
			FromNode:        cur.Primary,
			ToNode:          peer,
			ProposerNodeID:  cur.Primary,
			ProposerBootID:  cur.PrimaryBootID,
			CandidateBootID: coord.Table().Nodes[peer].BootID,
		})
		require.NoError(t, err)
		sr2 := coord.Table().Shards[sid]
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sr2.Epoch,
			ExpectedTerm:   sr2.Term,
			NodeID:         sr2.Primary,
			ProposerNodeID: sr2.Primary,
			ProposerBootID: sr2.PrimaryBootID,
			Term:           sr2.Term,
		})
		require.NoError(t, err)

		// Advance 1s with slow primary in Term 2: must NOT transfer yet!
		reportLat(12_000, 500)
		require.NoError(t, ctrl.Step(ctx))
		clk.Advance(1 * time.Second)
		reportLat(12_000, 500)
		require.NoError(t, ctrl.Step(ctx))
		require.Equal(t, int32(0), transfers.Load(), "Term 2 must not inherit Term 1 slowPrimarySince timer")

		// Advance the remaining 4s in Term 2: now slowPrimaryDuration (5s) elapses and triggers transfer.
		clk.Advance(4 * time.Second)
		reportLat(12_000, 500)
		require.NoError(t, ctrl.Step(ctx))
		require.Equal(t, int32(1), transfers.Load())
	})
}

// TestPlanElectDetectsMissingPrimaryShardReportAndPass1RequiresSR verifies
// both that a live primary omitting shardID from its NodeReport (!hasSR) is
// failed over after 2*leaseTTL, and that SelectElectCandidate Pass 1 requires
// hasSR consistently even when MinCommittedTerm == 0.
func TestPlanElectDetectsMissingPrimaryShardReportAndPass1RequiresSR(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	_, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := coord.Table().RunShardIDs[0]
	sr := coord.Table().Shards[sid]
	require.Equal(t, uint64(0), sr.MinCommittedTerm)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:    clk,
		LeaseTTL: 1500 * time.Millisecond,
	})

	var followers []string
	for _, id := range sr.InSync {
		if id != sr.Primary {
			followers = append(followers, id)
		}
	}
	fNoSR, fWithSR := followers[0], followers[1]

	// Part A: SelectElectCandidate Pass 1 with MinCommittedTerm == 0 must skip
	// a live InSync peer missing Shards[sid] (!hasSR).
	tbl := coord.Table()
	reportsNoCandidateSR := map[string]cluster.NodeReportState{
		fNoSR: {
			Report:       cluster.NodeReport{NodeID: fNoSR, BootID: tbl.Nodes[fNoSR].BootID, Shards: map[uint32]cluster.ShardReport{}},
			ReceivedMono: clk.MonoNow(),
		},
	}
	_, ok := ctrl.SelectElectCandidate(tbl, sr, reportsNoCandidateSR, clk.MonoNow())
	require.False(t, ok, "Pass 1 must not elect an InSync peer that has not reported Shards[sid]")

	reportsOneSR := map[string]cluster.NodeReportState{
		fNoSR: {
			Report:       cluster.NodeReport{NodeID: fNoSR, BootID: tbl.Nodes[fNoSR].BootID, Shards: map[uint32]cluster.ShardReport{}},
			ReceivedMono: clk.MonoNow(),
		},
		fWithSR: {
			Report: cluster.NodeReport{
				NodeID: fWithSR,
				BootID: tbl.Nodes[fWithSR].BootID,
				Shards: map[uint32]cluster.ShardReport{
					sid: {ShardID: sid, Epoch: sr.Epoch, Term: sr.Term, LastTerm: 0, Role: "follower"},
				},
			},
			ReceivedMono: clk.MonoNow(),
		},
	}
	cand, ok := ctrl.SelectElectCandidate(tbl, sr, reportsOneSR, clk.MonoNow())
	require.True(t, ok)
	require.Equal(t, fWithSR, cand.NodeID, "Pass 1 must pick the peer that reported Shards[sid]")

	// Part B: Live primary with matching BootID whose report omits Shards[sid]
	// (!hasSR) must be marked unhealthy and failed over after 2*leaseTTL.
	submitReports := func() {
		_, rErr := coord.Report(ctx, cluster.NodeReport{
			NodeID:   sr.Primary,
			BootID:   tbl.Nodes[sr.Primary].BootID,
			SentMono: clk.MonoNow(),
			Shards:   map[uint32]cluster.ShardReport{}, // missing sid!
		})
		require.NoError(t, rErr)
		_, rErr = coord.Report(ctx, cluster.NodeReport{
			NodeID:   fWithSR,
			BootID:   tbl.Nodes[fWithSR].BootID,
			SentMono: clk.MonoNow(),
			Shards: map[uint32]cluster.ShardReport{
				sid: {ShardID: sid, Epoch: sr.Epoch, Term: sr.Term, LastTerm: sr.Term, Role: "follower"},
			},
		})
		require.NoError(t, rErr)
	}

	submitReports()
	require.Empty(t, ctrl.PlanElect(ctx, coord.Table(), coord.LatestReports(), clk.MonoNow()), "must wait 2*leaseTTL before failing over missing-SR primary")

	clk.Advance(2900 * time.Millisecond)
	submitReports()
	require.Empty(t, ctrl.PlanElect(ctx, coord.Table(), coord.LatestReports(), clk.MonoNow()))

	clk.Advance(200 * time.Millisecond) // total 3100ms >= 2*1500ms
	submitReports()
	cmds := ctrl.PlanElect(ctx, coord.Table(), coord.LatestReports(), clk.MonoNow())
	require.Len(t, cmds, 1, "PlanElect must fail over a live primary omitting Shards[sid] after 2*leaseTTL")
	require.Equal(t, cluster.CmdElectPrimary, cmds[0].Type)
	require.Equal(t, fWithSR, cmds[0].NodeID)
}

// TestRefreshTableSkipsEmptyUninitializedSeeds verifies that both
// Client.RefreshTable and RemoteCoordinator.RefreshTable skip seeds returning
// an empty uninitialized table (Version==0 && len(Shards)==0) and continue to
// remaining seeds, returning an empty table only when all seeds return empty.
func TestRefreshTableSkipsEmptyUninitializedSeeds(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_600_000, 0))
	mt := cluster.NewMemTransport(clk)

	// Build a populated routing table served by seed2.
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	populatedTbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "seed1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "seed2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	require.Greater(t, populatedTbl.Version, uint64(0))

	emptyHandler := func(_ context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
		require.Equal(t, cluster.MsgGetTableReq, msgID)
		b, encErr := cluster.EncodeGetTableResp(cluster.NewTable(), "", nil)
		return cluster.MsgGetTableResp, b, encErr
	}
	populatedHandler := func(_ context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
		require.Equal(t, cluster.MsgGetTableReq, msgID)
		b, encErr := cluster.EncodeGetTableResp(populatedTbl, "seed2:9000", nil)
		return cluster.MsgGetTableResp, b, encErr
	}

	mt.Register("empty1:9000", emptyHandler)
	mt.Register("empty2:9000", emptyHandler)
	mt.Register("seed2:9000", populatedHandler)

	// Client.RefreshTable: skips empty1 and fetches populated table from seed2.
	cli, err := cluster.NewClient(cluster.ClientConfig{
		Transport: mt.Client("client-1"),
		Seeds:     []string{"empty1:9000", "seed2:9000"},
		Clock:     clk,
	})
	require.NoError(t, err)
	got, err := cli.RefreshTable(ctx)
	require.NoError(t, err)
	require.Equal(t, populatedTbl.Version, got.Version)
	require.Len(t, got.Shards, len(populatedTbl.Shards))

	// Client.RefreshTable: when ALL seeds are empty, returns the empty table cleanly.
	cliAllEmpty, err := cluster.NewClient(cluster.ClientConfig{
		Transport: mt.Client("client-2"),
		Seeds:     []string{"empty1:9000", "empty2:9000"},
		Clock:     clk,
	})
	require.NoError(t, err)
	gotEmpty, err := cliAllEmpty.RefreshTable(ctx)
	require.NoError(t, err)
	require.NotNil(t, gotEmpty)
	require.Equal(t, uint64(0), gotEmpty.Version)
	require.Empty(t, gotEmpty.Shards)

	// RemoteCoordinator.RefreshTable: skips empty1 and fetches populated table from seed2.
	rc, err := cluster.NewRemoteCoordinator(cluster.RemoteCoordinatorConfig{
		Transport: mt.Client("rc-1"),
		Seeds:     []string{"empty1:9000", "seed2:9000"},
		Clock:     clk,
	})
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()
	gotRC, err := rc.RefreshTable(ctx)
	require.NoError(t, err)
	require.Equal(t, populatedTbl.Version, gotRC.Version)
	require.Len(t, gotRC.Shards, len(populatedTbl.Shards))

	// RemoteCoordinator.RefreshTable: when ALL seeds are empty, returns empty table cleanly.
	rcAllEmpty, err := cluster.NewRemoteCoordinator(cluster.RemoteCoordinatorConfig{
		Transport: mt.Client("rc-2"),
		Seeds:     []string{"empty1:9000", "empty2:9000"},
		Clock:     clk,
	})
	require.NoError(t, err)
	defer func() { _ = rcAllEmpty.Close() }()
	gotRCEmpty, err := rcAllEmpty.RefreshTable(ctx)
	require.NoError(t, err)
	require.NotNil(t, gotRCEmpty)
	require.Equal(t, uint64(0), gotRCEmpty.Version)
	require.Empty(t, gotRCEmpty.Shards)
}
