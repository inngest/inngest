package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func installTestSlogCapture(t *testing.T) *testSlogCapture {
	t.Helper()
	cap := &testSlogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(cap))
	t.Cleanup(func() {
		slog.SetDefault(prev)
	})
	return cap
}

func confirmAllShardBarriers(t *testing.T, coord *MemCoordinator) {
	t.Helper()
	ctx := context.Background()
	tbl := coord.Table()
	for sid, sh := range tbl.Shards {
		_, err := coord.Propose(ctx, Command{
			Type:           CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
	}
}

func reportAllNodesHealthy(t *testing.T, coord *MemCoordinator, nodes []NodeRow) {
	t.Helper()
	ctx := context.Background()
	tbl := coord.Table()
	for _, n := range nodes {
		sr := make(map[uint32]ShardReport, len(tbl.Shards))
		for sid, sh := range tbl.Shards {
			if !slices.Contains(sh.Replicas, n.ID) {
				continue
			}
			role := "follower"
			open := false
			if sh.Primary == n.ID {
				role = "primary"
				open = true
			}
			sr[sid] = ShardReport{
				ShardID:         sid,
				Term:            sh.Term,
				LastTerm:        sh.Term,
				Role:            role,
				Open:            open,
				NeedsCatchup:    !slices.Contains(sh.InSync, n.ID),
				DurableLSN:      100,
				CommittedLSN:    100,
				AppliedLSN:      100,
				LocalApplyP99US: 400,
				DiskReadP99US:   400,
			}
		}
		_, err := coord.Report(ctx, NodeReport{
			NodeID: n.ID,
			BootID: n.BootID,
			Shards: sr,
		})
		require.NoError(t, err)
	}
}

func TestReplicaRebalanceStuckMoveTimesOutAndDoesNotWedgeOtherShards(t *testing.T) {
	logCap := installTestSlogCapture(t)
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })

	nodes := []NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
	}
	_, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           3,
		NumRunShards: 4,
		Nodes:        nodes,
	})
	require.NoError(t, err)
	confirmAllShardBarriers(t, coord)

	// Join an empty 4th node so all 4 shards sit on {n1, n2, n3} (count 4 each)
	// while n4 has 0 replicas (skew = 4 >= 2).
	n4 := NodeRow{ID: "n4", Addr: "n4:9000", AZ: "az-a", BootID: "b4"}
	_, err = coord.Propose(ctx, Command{Type: CmdRegisterNode, Node: n4})
	require.NoError(t, err)
	nodes = append(nodes, n4)

	bootByID := map[string]string{"n1": "b1", "n2": "b2", "n3": "b3", "n4": "b4"}
	ctrl := NewController(coord, ControllerConfig{
		Clock:                     clk,
		ReplicaRebalanceSettle:    5 * time.Second,
		ReplicaRebalanceInterval:  2 * time.Second,
		MaxConcurrentReplicaMoves: 1,
		ReplicaMoveTimeout:        30 * time.Second,
		ReplicaMoveAbortCooldown:  20 * time.Second,
		DisablePrimaryRebalance:   true,
		PrimaryShrinkFunc: func(callCtx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
			sh, ok := coord.Table().Shard(shardID)
			if !ok {
				return ErrShardNotFound
			}
			_, pErr := coord.Propose(callCtx, Command{
				Type:           CmdShrinkInSync,
				ShardID:        shardID,
				ExpectedEpoch:  expectedEpoch,
				ExpectedTerm:   expectedTerm,
				ProposerNodeID: primaryNodeID,
				ProposerBootID: sh.PrimaryBootID,
				NodeID:         targetNodeID,
			})
			return pErr
		},
		TransferPrimaryFunc: func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			sh, ok := coord.Table().Shard(shardID)
			if !ok {
				return ErrShardNotFound
			}
			_, pErr := coord.Propose(callCtx, Command{
				Type:            CmdTransferPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    expectedTerm,
				ProposerNodeID:  fromNodeID,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        fromNodeID,
				ToNode:          toNodeID,
				CandidateBootID: bootByID[toNodeID],
			})
			if pErr != nil {
				return pErr
			}
			sh, _ = coord.Table().Shard(shardID)
			_, pErr = coord.Propose(callCtx, Command{
				Type:           CmdConfirmTermBarrier,
				ShardID:        shardID,
				ExpectedEpoch:  sh.Epoch,
				ExpectedTerm:   sh.Term,
				NodeID:         sh.Primary,
				ProposerNodeID: sh.Primary,
				ProposerBootID: sh.PrimaryBootID,
				Term:           sh.Term,
			})
			return pErr
		},
	})

	// Step through settle window until the first voluntary RF+1 move starts on Shard A.
	var shardA uint32
	for range 10 {
		reportAllNodesHealthy(t, coord, nodes)
		require.NoError(t, ctrl.Step(ctx))
		for _, sid := range coord.Table().RunShardIDs {
			sh := coord.Table().Shards[sid]
			require.GreaterOrEqual(t, len(sh.InSync), 3, "zero RF dip invariant")
			if len(sh.Replicas) == 4 && slices.Contains(sh.Replicas, "n4") {
				shardA = sid
				break
			}
		}
		if shardA != 0 {
			break
		}
		clk.Advance(time.Second)
	}
	require.NotZero(t, shardA, "expected a voluntary RF+1 move onto n4 to start")
	snap := ctrl.DebugSnapshot()
	require.True(t, snap.RebalanceInFlight)
	require.Equal(t, 1, snap.ActiveReplicaMoves)

	// Keep n4 alive (heartbeating) while Shard A NEVER catches up into InSync.
	// Advance up to just before ReplicaMoveTimeout (29s): Shard A must stay RF+1
	// and no second shard should start (MaxConcurrentReplicaMoves == 1).
	for range 29 {
		clk.Advance(time.Second)
		reportAllNodesHealthy(t, coord, nodes)
		require.NoError(t, ctrl.Step(ctx))
		shA := coord.Table().Shards[shardA]
		require.Len(t, shA.Replicas, 4, "Shard A should remain RF+1 before ReplicaMoveTimeout")
		require.GreaterOrEqual(t, len(shA.InSync), 3)
	}

	// Cross ReplicaMoveTimeout (30s): Shard A must abort cleanly back to RF=3
	// (zero RF dip), skip (Shard A, n4) during cooldown, AND start moving a
	// different Shard B onto n4!
	clk.Advance(2 * time.Second)
	reportAllNodesHealthy(t, coord, nodes)
	require.NoError(t, ctrl.Step(ctx))

	tbl := coord.Table()
	shA := tbl.Shards[shardA]
	require.Len(t, shA.Replicas, 3, "stalled Shard A must roll back to RF")
	require.Zero(t, ctrl.DebugSnapshot().ReplicaBalance["run"].LastSuccessTimestampSeconds)
	require.NotContains(t, shA.Replicas, "n4")
	require.GreaterOrEqual(t, len(shA.InSync), 3, "zero RF dip on abort")

	var shardB uint32
	for _, sid := range tbl.RunShardIDs {
		if sid == shardA {
			continue
		}
		sh := tbl.Shards[sid]
		if len(sh.Replicas) == 4 && slices.Contains(sh.Replicas, "n4") {
			shardB = sid
			break
		}
	}
	require.NotZero(t, shardB, "expected Shard B to start rebalancing onto n4 after Shard A aborted")

	// Verify the timeout abort warning was logged.
	var foundAbortWarn bool
	for _, rec := range logCap.records() {
		if rec.level == slog.LevelWarn && rec.msg == "controller: aborting stalled voluntary replica move" {
			foundAbortWarn = true
			break
		}
	}
	require.True(t, foundAbortWarn, "expected slog.Warn on stalled replica move abort")

	// Allow Shard B to catch up into InSync and complete cleanly!
	shB := coord.Table().Shards[shardB]
	_, err = coord.Propose(ctx, Command{
		Type:            CmdBeginExpand,
		ShardID:         shardB,
		ExpectedEpoch:   shB.Epoch,
		ExpectedTerm:    shB.Term,
		NodeID:          "n4",
		ProposerNodeID:  shB.Primary,
		ProposerBootID:  shB.PrimaryBootID,
		CandidateBootID: "b4",
	})
	require.NoError(t, err)
	shB = coord.Table().Shards[shardB]
	_, err = coord.Propose(ctx, Command{
		Type:            CmdExpandInSync,
		ShardID:         shardB,
		ExpectedEpoch:   shB.Epoch,
		ExpectedTerm:    shB.Term,
		NodeID:          "n4",
		ProposerNodeID:  shB.Primary,
		ProposerBootID:  shB.PrimaryBootID,
		CandidateBootID: "b4",
	})
	require.NoError(t, err)

	// Drive Shard B to completion while Shard A remains in abort cooldown.
	for range 5 {
		clk.Advance(time.Second)
		reportAllNodesHealthy(t, coord, nodes)
		require.NoError(t, ctrl.Step(ctx))
		curShB := coord.Table().Shards[shardB]
		require.GreaterOrEqual(t, len(curShB.InSync), 3)
		if len(curShB.Replicas) == 3 && slices.Contains(curShB.InSync, "n4") {
			break
		}
	}

	finalShB := coord.Table().Shards[shardB]
	require.Len(t, finalShB.Replicas, 3)
	require.Contains(t, finalShB.InSync, "n4", "Shard B must finish rebalancing onto n4")
	require.Equal(t, clk.Now().Unix(), ctrl.DebugSnapshot().ReplicaBalance["run"].LastSuccessTimestampSeconds)
	ctrl.flushReplicaBalance(ctx, true)
	got, ok := clusterGaugeValue(t, "inngest_statestore_replica_rebalance_last_success_timestamp_seconds", map[string]string{"shard_kind": "run"})
	require.True(t, ok)
	require.Equal(t, clk.Now().Unix(), got)
	// Shard A must STILL not have re-attempted n4 while inside ReplicaMoveAbortCooldown (20s).
	require.NotContains(t, coord.Table().Shards[shardA].Replicas, "n4", "(Shard A, n4) must stay skipped during cooldown")

	// Verify leader-failover lazy timestamp stamping: add n4 back to Shard A manually
	// (simulating an RF+1 move already in the table when a fresh Controller takes over)
	// and verify the new Controller aborts it after ReplicaMoveTimeout!
	shA = coord.Table().Shards[shardA]
	_, err = coord.Propose(ctx, Command{
		Type:          CmdAddReplica,
		ShardID:       shardA,
		ExpectedEpoch: shA.Epoch,
		NodeID:        "n4",
	})
	require.NoError(t, err)

	failoverCtrl := NewController(coord, ControllerConfig{
		Clock:                    clk,
		ReplicaRebalanceSettle:   5 * time.Second,
		ReplicaRebalanceInterval: 2 * time.Second,
		ReplicaMoveTimeout:       15 * time.Second,
		ReplicaMoveAbortCooldown: 10 * time.Second,
		DisablePrimaryRebalance:  true,
		PrimaryShrinkFunc:        ctrl.cfg.PrimaryShrinkFunc,
		TransferPrimaryFunc:      ctrl.cfg.TransferPrimaryFunc,
	})
	reportAllNodesHealthy(t, coord, nodes)
	require.NoError(t, failoverCtrl.Step(ctx))
	require.Len(t, coord.Table().Shards[shardA].Replicas, 4, "first sight lazily stamps startedAt")

	// Advance past failoverCtrl's 15s timeout while heartbeating every second.
	for range 16 {
		clk.Advance(time.Second)
		reportAllNodesHealthy(t, coord, nodes)
		require.NoError(t, failoverCtrl.Step(ctx))
	}
	require.Len(t, coord.Table().Shards[shardA].Replicas, 3, "failover controller must abort pre-existing stuck RF+1 move")
	require.NotContains(t, coord.Table().Shards[shardA].Replicas, "n4")
}

// TestReplicaRebalanceFailoverFallbackIdentifiesStuckNonInSyncTarget verifies
// after controller leader failover mid-voluntary-RF+1-move, when
// rawCounts give the stuck non-InSync target equal or higher replica count than
// an InSync peer, pickFallbackReplicaMove prefers the !inSync replica as toNode
// so the new controller cleanly aborts it back to RF=3 after DefaultReplicaMoveTimeout.
func TestReplicaRebalanceFailoverFallbackIdentifiesStuckNonInSyncTarget(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })

	nodes := []NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
	}
	_, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           3,
		NumRunShards: 4,
		Nodes:        nodes,
	})
	require.NoError(t, err)
	confirmAllShardBarriers(t, coord)

	n4 := NodeRow{ID: "n4", Addr: "n4:9000", AZ: "az-a", BootID: "b4"}
	_, err = coord.Propose(ctx, Command{Type: CmdRegisterNode, Node: n4})
	require.NoError(t, err)
	nodes = append(nodes, n4)

	// Direct unit verification of pickFallbackReplicaMove for both equal-count
	// and higher-count (Expanding) non-InSync targets.
	unitCtrl := NewController(coord, ControllerConfig{Clock: clk})
	unitTbl := coord.Table()
	equalSh := ShardRow{
		ShardID:  100,
		Kind:     ShardKindRun,
		Primary:  "n1",
		Replicas: []string{"n1", "n2", "n3", "n4"},
		InSync:   []string{"n1", "n2", "n3"},
	}
	from, to := unitCtrl.pickFallbackReplicaMove(unitTbl, equalSh, map[string]int{
		"n1": 4,
		"n2": 3,
		"n3": 3,
		"n4": 3, // equal to InSync peers n2/n3 and lexically greater ("n4" > "n2")
	})
	require.Equal(t, "n1", from)
	require.Equal(t, "n4", to, "equal-count non-InSync target must be selected as toNode over InSync peers")

	higherExpandingSh := ShardRow{
		ShardID:   101,
		Kind:      ShardKindRun,
		Primary:   "n1",
		Replicas:  []string{"n1", "n2", "n3", "n4"},
		InSync:    []string{"n1", "n2", "n3"},
		Expanding: []string{"n4"},
	}
	from, to = unitCtrl.pickFallbackReplicaMove(unitTbl, higherExpandingSh, map[string]int{
		"n1": 4,
		"n2": 2, // strictly lower count than non-InSync target n4!
		"n3": 3,
		"n4": 3,
	})
	require.Equal(t, "n1", from)
	require.Equal(t, "n4", to, "higher-count non-InSync Expanding target must be selected as toNode over lower-count InSync peer")

	// End-to-end controller failover scenario:
	// Arrange the 4 shards so that:
	//   - Shard s1: Replicas [n1, n2, n3, n4], InSync [n1, n2, n3] (stuck voluntary RF+1 target n4)
	//   - Shard s2: Replicas [n1, n2, n4], InSync [n1, n2, n4] (moved off n3 onto n4)
	//   - Shard s3: Replicas [n1, n3, n4], InSync [n1, n3, n4] (moved off n2 onto n4)
	//   - Shard s4: Replicas [n1, n2, n3], InSync [n1, n2, n3]
	// Resulting rawCounts: n1=4, n2=3, n3=3, n4=3 (stuck non-InSync target n4
	// has equal count to InSync peers n2 and n3 and lexically greater ID!).
	bootByID := map[string]string{"n1": "b1", "n2": "b2", "n3": "b3", "n4": "b4"}
	moveShardOff := func(sid uint32, dropNode string) {
		t.Helper()
		sh := coord.Table().Shards[sid]
		_, pErr := coord.Propose(ctx, Command{
			Type:          CmdAddReplica,
			ShardID:       sid,
			ExpectedEpoch: sh.Epoch,
			NodeID:        "n4",
		})
		require.NoError(t, pErr)
		sh = coord.Table().Shards[sid]
		_, pErr = coord.Propose(ctx, Command{
			Type:            CmdBeginExpand,
			ShardID:         sid,
			ExpectedEpoch:   sh.Epoch,
			ExpectedTerm:    sh.Term,
			NodeID:          "n4",
			ProposerNodeID:  sh.Primary,
			ProposerBootID:  sh.PrimaryBootID,
			CandidateBootID: "b4",
		})
		require.NoError(t, pErr)
		sh = coord.Table().Shards[sid]
		_, pErr = coord.Propose(ctx, Command{
			Type:            CmdExpandInSync,
			ShardID:         sid,
			ExpectedEpoch:   sh.Epoch,
			ExpectedTerm:    sh.Term,
			NodeID:          "n4",
			ProposerNodeID:  sh.Primary,
			ProposerBootID:  sh.PrimaryBootID,
			CandidateBootID: "b4",
		})
		require.NoError(t, pErr)
		sh = coord.Table().Shards[sid]
		if sh.Primary == dropNode {
			_, pErr = coord.Propose(ctx, Command{
				Type:            CmdTransferPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    sh.Term,
				ProposerNodeID:  dropNode,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        dropNode,
				ToNode:          "n1",
				CandidateBootID: bootByID["n1"],
			})
			require.NoError(t, pErr)
			sh = coord.Table().Shards[sid]
			_, pErr = coord.Propose(ctx, Command{
				Type:           CmdConfirmTermBarrier,
				ShardID:        sid,
				ExpectedEpoch:  sh.Epoch,
				ExpectedTerm:   sh.Term,
				NodeID:         sh.Primary,
				ProposerNodeID: sh.Primary,
				ProposerBootID: sh.PrimaryBootID,
				Term:           sh.Term,
			})
			require.NoError(t, pErr)
			sh = coord.Table().Shards[sid]
		}
		_, pErr = coord.Propose(ctx, Command{
			Type:           CmdShrinkInSync,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			NodeID:         dropNode,
		})
		require.NoError(t, pErr)
		sh = coord.Table().Shards[sid]
		_, pErr = coord.Propose(ctx, Command{
			Type:          CmdRemoveReplica,
			ShardID:       sid,
			ExpectedEpoch: sh.Epoch,
			NodeID:        dropNode,
		})
		require.NoError(t, pErr)
	}

	sids := slices.Clone(coord.Table().RunShardIDs)
	require.Len(t, sids, 4)
	s1, s2, s3 := sids[0], sids[1], sids[2]
	moveShardOff(s2, "n3")
	moveShardOff(s3, "n2")

	// Start an RF+1 voluntary move on s1 onto n4 that gets stuck before InSync.
	sh1 := coord.Table().Shards[s1]
	_, err = coord.Propose(ctx, Command{
		Type:          CmdAddReplica,
		ShardID:       s1,
		ExpectedEpoch: sh1.Epoch,
		NodeID:        "n4",
	})
	require.NoError(t, err)

	// Verify exact rawCounts precondition: n1=4, n2=3, n3=3, n4=3, and n4 is not InSync on s1.
	counts := map[string]int{}
	for _, sid := range sids {
		for _, rid := range coord.Table().Shards[sid].Replicas {
			counts[rid]++
		}
	}
	require.Equal(t, map[string]int{"n1": 4, "n2": 3, "n3": 3, "n4": 3}, counts)
	require.NotContains(t, coord.Table().Shards[s1].InSync, "n4")

	// Simulate controller leader failover: brand-new Controller with zero in-memory
	// activeReplicaMoves and default ReplicaMoveTimeout (DefaultReplicaMoveTimeout).
	failoverCtrl := NewController(coord, ControllerConfig{
		Clock:                   clk,
		DisablePrimaryRebalance: true,
	})

	// First step lazily records startedAt for s1 with toNode="n4".
	reportAllNodesHealthy(t, coord, nodes)
	require.NoError(t, failoverCtrl.Step(ctx))
	require.Len(t, coord.Table().Shards[s1].Replicas, 4)

	// Advance up to just before DefaultReplicaMoveTimeout while keeping all nodes live:
	// s1 must remain RF+1 with all 3 InSync replicas intact.
	const stepSize = 5 * time.Second
	for elapsed := time.Duration(0); elapsed+stepSize < DefaultReplicaMoveTimeout; elapsed += stepSize {
		clk.Advance(stepSize)
		reportAllNodesHealthy(t, coord, nodes)
		require.NoError(t, failoverCtrl.Step(ctx))
		cur := coord.Table().Shards[s1]
		require.Len(t, cur.Replicas, 4, "s1 must remain RF+1 before DefaultReplicaMoveTimeout (elapsed=%v)", elapsed+stepSize)
		require.Len(t, cur.InSync, 3)
	}

	// Cross DefaultReplicaMoveTimeout: failover controller MUST identify stuck
	// non-InSync target n4 and abort it cleanly back to RF=3.
	clk.Advance(2 * stepSize)
	reportAllNodesHealthy(t, coord, nodes)
	require.NoError(t, failoverCtrl.Step(ctx))

	finalSh1 := coord.Table().Shards[s1]
	require.Len(t, finalSh1.Replicas, 3, "failover controller must abort stuck non-InSync target n4 back to RF=3")
	require.NotContains(t, finalSh1.Replicas, "n4")
	require.Len(t, finalSh1.InSync, 3, "zero RF dip invariant preserved on abort")
}

func TestControllerDebugSnapshotAndSlogWarnings(t *testing.T) {
	logCap := installTestSlogCapture(t)
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })

	nodes := []NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
	}
	_, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           3,
		NumRunShards: 2,
		Nodes:        nodes,
	})
	require.NoError(t, err)
	confirmAllShardBarriers(t, coord)

	// Force a slow primary on shard 1 and make TransferPrimaryFunc fail AND burn
	// past stepSyncRPCBudget (2s) so we observe LastActionErr,
	// SyncBudgetExceededTotal, and rate-limited slog.Warn logs.
	injectedErr := errors.New("simulated primary transfer failure")
	ctrl := NewController(coord, ControllerConfig{
		Clock:                   clk,
		SlowPrimaryDuration:     2 * time.Second,
		DisablePrimaryRebalance: true,
		DisableReplicaRebalance: true,
		TransferPrimaryFunc: func(_ context.Context, _ string, _ uint32, _ string, _ uint64) error {
			clk.Advance(3 * time.Second)
			return injectedErr
		},
	})

	sh1 := coord.Table().Shards[coord.Table().RunShardIDs[0]]
	reportSlowPrimary := func() {
		tbl := coord.Table()
		for _, n := range nodes {
			sr := make(map[uint32]ShardReport, len(tbl.Shards))
			for sid, sh := range tbl.Shards {
				role := "follower"
				open := false
				lat := uint64(400)
				if sh.Primary == n.ID {
					role = "primary"
					open = true
					if sid == sh1.ShardID {
						lat = DefaultSlowPrimaryThresholdUS + 25_000
					}
				}
				sr[sid] = ShardReport{
					ShardID:         sid,
					Term:            sh.Term,
					LastTerm:        sh.Term,
					Role:            role,
					Open:            open,
					DurableLSN:      100,
					CommittedLSN:    100,
					AppliedLSN:      100,
					LocalApplyP99US: lat,
					DiskReadP99US:   400,
				}
			}
			_, rErr := coord.Report(ctx, NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: sr})
			require.NoError(t, rErr)
		}
	}

	reportSlowPrimary()
	require.NoError(t, ctrl.Step(ctx))
	snap1 := ctrl.DebugSnapshot()
	require.Equal(t, uint64(1), snap1.StepsTotal)
	require.Equal(t, 1, snap1.SlowPrimariesTracked)

	clk.Advance(3 * time.Second)
	reportSlowPrimary()
	require.NoError(t, ctrl.Step(ctx))

	snap2 := ctrl.DebugSnapshot()
	require.Equal(t, uint64(2), snap2.StepsTotal)
	require.Equal(t, uint64(1), snap2.SyncBudgetExceededTotal)
	require.Contains(t, snap2.LastActionErr, injectedErr.Error())
	require.NotZero(t, snap2.LastActionErrAt)

	var foundActionWarn, foundBudgetWarn bool
	for _, rec := range logCap.records() {
		if rec.level != slog.LevelWarn {
			continue
		}
		if rec.msg == "controller: action failed" {
			foundActionWarn = true
		}
		if rec.msg == "controller: sync RPC budget exceeded; deferring remaining actions" {
			foundBudgetWarn = true
		}
	}
	require.True(t, foundActionWarn, "expected slog.Warn on controller action failure")
	require.True(t, foundBudgetWarn, "expected slog.Warn on sync RPC budget cutoff")
}

type divergingFollowerStore struct {
	mu           sync.Mutex
	term         uint64
	durableLSN   uint64
	appliedLSN   uint64
	committedLSN uint64
	prefixHash   uint64
	failApply    bool
}

func (s *divergingFollowerStore) ApplyReplicated(recs []wal.Record) error {
	return s.ApplyReplicatedWithCommit(recs, 0)
}

func (s *divergingFollowerStore) ApplyReplicatedWithCommit(recs []wal.Record, _ uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failApply {
		if len(recs) > 0 {
			last := recs[len(recs)-1]
			s.durableLSN = last.LSN
			s.term = last.Term
			s.prefixHash = last.PrefixHash
		}
		return errors.New("simulated in-memory apply failure after WAL append")
	}
	if len(recs) > 0 {
		last := recs[len(recs)-1]
		s.durableLSN = last.LSN
		s.appliedLSN = last.LSN
		s.term = last.Term
		s.prefixHash = last.PrefixHash
	}
	return nil
}

func (s *divergingFollowerStore) FlushPendingReplicated() error { return nil }
func (s *divergingFollowerStore) TruncateUnappliedSuffix(uint64, uint64, uint64) error {
	return nil
}
func (s *divergingFollowerStore) WALState() (uint64, uint64, uint64, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.term, s.durableLSN, s.durableLSN, s.prefixHash
}
func (s *divergingFollowerStore) AppliedLSN() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appliedLSN
}
func (s *divergingFollowerStore) CommittedLSN() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.committedLSN
}
func (s *divergingFollowerStore) SetCommittedLSN(lsn uint64) {
	s.mu.Lock()
	s.committedLSN = lsn
	s.mu.Unlock()
}

func TestFollowerApplyDivergedLogsErrorAndExposesFlag(t *testing.T) {
	logCap := installTestSlogCapture(t)
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	st := &divergingFollowerStore{failApply: true}
	f := NewFollower(7, st, clk)
	f.SetShardKind(ShardKindKV)
	require.False(t, f.ApplyDiverged())

	ack := f.HandleBatch(ReplBatchMsg{
		ShardID:            7,
		Epoch:              1,
		Term:               1,
		LeaderCommittedLSN: 1,
		Records: []wal.Record{
			{ShardID: 7, Term: 1, LSN: 1, PrefixHash: 0xabc},
		},
	})
	require.False(t, ack.OK)
	require.True(t, ack.NeedCatchup)
	require.True(t, f.ApplyDiverged())

	var foundErr bool
	for _, rec := range logCap.records() {
		if rec.level == slog.LevelError && rec.msg == "follower: fatal apply divergence latched; full catchup required" {
			foundErr = true
			require.Equal(t, "kv", rec.attrs["shard_kind"])
			break
		}
	}
	require.True(t, foundErr, "expected slog.Error when follower applyDiverged is latched")
}

type scriptedReplTransport struct {
	mu    sync.Mutex
	calls int
	fn    func(callIdx int, msgID uint8, payload []byte) (uint8, []byte, error)
}

func (s *scriptedReplTransport) Call(_ context.Context, _ string, msgID uint8, payload []byte) (uint8, []byte, error) {
	s.mu.Lock()
	idx := s.calls
	s.calls++
	fn := s.fn
	s.mu.Unlock()
	return fn(idx, msgID, payload)
}

func (s *scriptedReplTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	return s.Call(ctx, addr, msgID, payload)
}

func TestReplicatorPeerStatusAndSlogWarnRecovery(t *testing.T) {
	logCap := installTestSlogCapture(t)
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	tail := NewTail(0, 0)

	var phase atomic.Int32
	tr := &scriptedReplTransport{
		fn: func(_ int, _ uint8, payload []byte) (uint8, []byte, error) {
			batch, err := DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			switch phase.Load() {
			case 0:
				return 0, nil, errors.New("simulated peer disconnect")
			case 1:
				return MsgReplAck, EncodeReplAck(ReplAckMsg{
					ShardID:        batch.ShardID,
					Epoch:          batch.Epoch,
					Term:           batch.Term,
					OK:             false,
					OverloadReason: shard.OverloadOverlayBudget,
					ErrMsg:         kvstore.ErrOverlayFull.Error(),
				}), nil
			default:
				var last uint64
				if len(batch.Records) > 0 {
					last = batch.Records[len(batch.Records)-1].LSN
				}
				return MsgReplAck, EncodeReplAck(ReplAckMsg{
					ShardID:    batch.ShardID,
					Epoch:      batch.Epoch,
					Term:       batch.Term,
					OK:         true,
					DurableLSN: last,
					AppliedLSN: last,
				}), nil
			}
		},
	}

	rep := NewReplicator(ReplicatorConfig{
		ShardID:      1,
		NodeID:       "n1",
		Epoch:        1,
		Term:         1,
		Replicas:     []string{"n1", "n2"},
		InSync:       []string{"n1", "n2"},
		Clock:        clk,
		Transport:    tr,
		Tail:         tail,
		RetryBackoff: 5 * time.Millisecond,
		shardKind:    ShardKindKV,
	})
	t.Cleanup(rep.Stop)

	done := make(chan error, 1)
	go func() {
		done <- rep.Replicate(context.Background(), wal.Record{
			ShardID:    1,
			Term:       1,
			LSN:        1,
			PrefixHash: 0x111,
			Payload:    []byte("v1"),
		})
	}()

	// Wait for the RPC error to be recorded in PeerStatuses and logged via slog.Warn.
	require.Eventually(t, func() bool {
		statuses := rep.PeerStatuses()
		return len(statuses) == 1 && statuses[0].LastErr != "" && statuses[0].LastErrAt > 0
	}, 2*time.Second, 5*time.Millisecond)

	// Switch to overlay_full rejection, advance clock past retry backoff, and
	// verify OverlayBackpressure surfaces in PeerStatuses.
	phase.Store(1)
	clk.Advance(20 * time.Millisecond)
	require.Eventually(t, func() bool {
		statuses := rep.PeerStatuses()
		return len(statuses) == 1 && statuses[0].OverlayBackpressure
	}, 2*time.Second, 5*time.Millisecond)

	// Switch to healthy acks and advance clock so peer recovers and logs slog.Info.
	phase.Store(2)
	clk.Advance(100 * time.Millisecond)
	require.NoError(t, <-done)

	var foundWarn, foundRecoveryInfo bool
	for _, rec := range logCap.records() {
		if rec.level == slog.LevelWarn && rec.msg == "replicator: peer batch error" {
			foundWarn = true
		}
		if rec.level == slog.LevelInfo && rec.msg == "replicator: peer replication recovered" {
			foundRecoveryInfo = true
		}
	}
	require.True(t, foundWarn, "expected slog.Warn on replicator peer error")
	require.True(t, foundRecoveryInfo, "expected slog.Info on replicator peer recovery")
}

func TestRemoteCoordinatorWatchSlogWarnAndReconnect(t *testing.T) {
	logCap := installTestSlogCapture(t)
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))

	tbl := NewTable()
	tbl.Version = 2
	var calls atomic.Int32
	tr := &scriptedReplTransport{
		fn: func(_ int, _ uint8, _ []byte) (uint8, []byte, error) {
			if calls.Add(1) <= 2 {
				return 0, nil, errors.New("seed unreachable")
			}
			respBytes, encErr := EncodeWatchTableResp(tbl, "seed1:9000", nil)
			if encErr != nil {
				return 0, nil, encErr
			}
			return MsgWatchTableResp, respBytes, nil
		},
	}

	rc, err := NewRemoteCoordinator(RemoteCoordinatorConfig{
		Transport:    tr,
		Seeds:        []string{"seed1:9000", "seed2:9000"},
		Clock:        clk,
		WatchTimeout: 500 * time.Millisecond,
		RetryBackoff: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rc.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	resCh := make(chan *Table, 1)
	errCh := make(chan error, 1)
	go func() {
		got, wErr := rc.Watch(ctx, 1)
		if wErr != nil {
			errCh <- wErr
			return
		}
		resCh <- got
	}()

	// Wait for the first round (2 seeds) to fail and emit slog.Warn.
	require.Eventually(t, func() bool {
		for _, rec := range logCap.records() {
			if rec.level == slog.LevelWarn && rec.msg == "remote_coordinator: watch failed across all seeds" {
				return true
			}
		}
		return false
	}, 2*time.Second, 5*time.Millisecond)

	// Advance SimClock past retry backoff so the next round succeeds and logs reconnect.
	clk.Advance(50 * time.Millisecond)

	select {
	case got := <-resCh:
		require.Equal(t, uint64(2), got.Version)
	case wErr := <-errCh:
		t.Fatalf("unexpected watch error: %v", wErr)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RemoteCoordinator.Watch to reconnect")
	}

	var foundReconnect bool
	for _, rec := range logCap.records() {
		if rec.level == slog.LevelInfo && rec.msg == "remote_coordinator: watch reconnected" {
			foundReconnect = true
			break
		}
	}
	require.True(t, foundReconnect, "expected slog.Info on RemoteCoordinator watch reconnect")
}

func TestReplicaLastProposalErrAndSlogWarn(t *testing.T) {
	logCap := installTestSlogCapture(t)
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	idem, err := NewIdemStore(IdemStoreConfig{
		ShardID:    1,
		Clock:      clk,
		DefaultTTL: time.Minute,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = idem.Close() })

	propErr := errors.New("simulated raft proposal rejected")
	var failPropose atomic.Bool
	failPropose.Store(true)

	rep, err := NewReplica(ReplicaConfig{
		ShardID:   1,
		Kind:      ShardKindIdem,
		NodeID:    "n1",
		BootID:    "b1",
		Clock:     clk,
		IdemStore: idem,
		ProposeFunc: func(_ context.Context, cmd Command) (*Table, error) {
			// the coordinator confirms the term of the promotion and rejects
			// the membership proposals.
			if failPropose.Load() && cmd.Type != CmdConfirmTermBarrier {
				return nil, propErr
			}
			return nil, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(rep.Stop)

	// Record a failed proposal via recordProposalResult / ProposeShrinkMember path
	// after promoting replica to open primary.
	tbl := NewTable()
	tbl.Version = 1
	tbl.RF = 2
	tbl.Nodes["n1"] = NodeRow{ID: "n1", Addr: "n1:9000", BootID: "b1"}
	tbl.Nodes["n2"] = NodeRow{ID: "n2", Addr: "n2:9000", BootID: "b2"}
	tbl.Shards[1] = ShardRow{
		ShardID:          1,
		Kind:             ShardKindIdem,
		Epoch:            1,
		Term:             1,
		MinCommittedTerm: 0,
		Primary:          "n1",
		PrimaryBootID:    "b1",
		Replicas:         []string{"n1", "n2"},
		InSync:           []string{"n1", "n2"},
	}
	require.NoError(t, rep.ApplyTable(context.Background(), tbl))
	require.Empty(t, rep.LastProposalErr())

	err = rep.ProposeShrinkMember(context.Background(), "n2", 1, 1)
	require.ErrorIs(t, err, propErr)
	require.Contains(t, rep.LastProposalErr(), propErr.Error())

	var foundProposalWarn bool
	for _, rec := range logCap.records() {
		if rec.level == slog.LevelWarn && rec.msg == "replica: membership proposal failed" {
			foundProposalWarn = true
			require.Equal(t, "shrink_in_sync", rec.attrs["action"])
			require.Equal(t, "idem", rec.attrs["shard_kind"])
			break
		}
	}
	require.True(t, foundProposalWarn, "expected slog.Warn on replica membership proposal failure")
}

// TestReplicaRebalanceBlockedPrimaryMoveAborts checks a voluntary move off the
// primary when every InSync peer is too slow to take the primary.  the move
// waits at RF+1 until ReplicaMoveTimeout.  then the controller removes toNode
// from InSync and from Replicas, so the shard is back at RF, and a later move
// of the shard can start again.
func TestReplicaRebalanceBlockedPrimaryMoveAborts(t *testing.T) {
	for _, rf := range []int{1, 2} {
		t.Run(fmt.Sprintf("rf%d", rf), func(t *testing.T) {
			logCap := installTestSlogCapture(t)
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
			coord := NewMemCoordinator(clk)
			t.Cleanup(func() { _ = coord.Close() })

			var nodes []NodeRow
			for i := 1; i <= rf; i++ {
				nodes = append(nodes, NodeRow{
					ID:     fmt.Sprintf("n%d", i),
					Addr:   fmt.Sprintf("n%d:9000", i),
					AZ:     fmt.Sprintf("az-%d", i),
					BootID: fmt.Sprintf("b%d", i),
					Voter:  true,
				})
			}
			_, err := coord.Propose(ctx, Command{
				Type:         CmdInit,
				RF:           rf,
				NumRunShards: 2,
				Nodes:        nodes,
			})
			require.NoError(t, err)
			confirmAllShardBarriers(t, coord)
			target := NodeRow{
				ID:     "nt",
				Addr:   "nt:9000",
				AZ:     "az-t",
				BootID: "bt",
			}
			_, err = coord.Propose(ctx, Command{
				Type: CmdRegisterNode,
				Node: target,
			})
			require.NoError(t, err)
			nodes = append(nodes, target)

			const (
				moveTimeout   = 30 * time.Second
				abortCooldown = 20 * time.Second
				step          = time.Second
			)
			ctrl := NewController(coord, ControllerConfig{
				Clock:                     clk,
				ReplicaRebalanceSettle:    step,
				ReplicaRebalanceInterval:  step,
				MaxConcurrentReplicaMoves: 1,
				ReplicaMoveTimeout:        moveTimeout,
				ReplicaMoveAbortCooldown:  abortCooldown,
				DisablePrimaryRebalance:   true,
				PrimaryShrinkFunc: func(callCtx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
					sh, ok := coord.Table().Shard(shardID)
					if !ok {
						return ErrShardNotFound
					}
					_, pErr := coord.Propose(callCtx, Command{
						Type:           CmdShrinkInSync,
						ShardID:        shardID,
						ExpectedEpoch:  expectedEpoch,
						ExpectedTerm:   expectedTerm,
						ProposerNodeID: primaryNodeID,
						ProposerBootID: sh.PrimaryBootID,
						NodeID:         targetNodeID,
					})
					return pErr
				},
				TransferPrimaryFunc: func(context.Context, string, uint32, string, uint64) error {
					t.Errorf("the primary must not move to a slow peer")
					return errors.New("unexpected primary transfer")
				},
			})
			// a peer between the healthy limit and the slow follower threshold
			// cannot take the primary, and the controller does not shrink it.
			slowUS := (ctrl.cfg.SlowPrimaryHealthyFollowerUS + ctrl.cfg.SlowFollowerThresholdUS) / 2
			report := func() {
				t.Helper()
				tbl := coord.Table()
				for _, n := range nodes {
					shards := make(map[uint32]ShardReport, len(tbl.Shards))
					for sid, sh := range tbl.Shards {
						if !slices.Contains(sh.Replicas, n.ID) {
							continue
						}
						rep := ShardReport{
							ShardID:         sid,
							Term:            sh.Term,
							LastTerm:        sh.Term,
							Role:            "follower",
							NeedsCatchup:    !slices.Contains(sh.InSync, n.ID),
							DurableLSN:      100,
							CommittedLSN:    100,
							AppliedLSN:      100,
							LocalApplyP99US: slowUS,
						}
						if sh.Primary == n.ID {
							rep.Role = "primary"
							rep.Open = true
							rep.LocalApplyP99US = 400
						}
						shards[sid] = rep
					}
					_, err := coord.Report(ctx, NodeReport{
						NodeID: n.ID,
						BootID: n.BootID,
						Shards: shards,
					})
					require.NoError(t, err)
				}
			}
			stepCtrl := func() {
				t.Helper()
				clk.Advance(step)
				report()
				require.NoError(t, ctrl.Step(ctx))
			}

			// the first step starts the settle timer and starts no move.
			report()
			require.NoError(t, ctrl.Step(ctx))
			for _, sh := range coord.Table().Shards {
				require.Len(t, sh.Replicas, rf)
			}

			// the move of shard sid off its primary has nt in InSync.
			sid := coord.Table().RunShardIDs[0]
			sh := coord.Table().Shards[sid]
			fromNode := sh.Primary
			for _, cmdType := range []CommandType{CmdAddReplica, CmdBeginExpand, CmdExpandInSync} {
				sh = coord.Table().Shards[sid]
				_, err = coord.Propose(ctx, Command{
					Type:            cmdType,
					ShardID:         sid,
					ExpectedEpoch:   sh.Epoch,
					ExpectedTerm:    sh.Term,
					NodeID:          "nt",
					ProposerNodeID:  sh.Primary,
					ProposerBootID:  sh.PrimaryBootID,
					CandidateBootID: "bt",
				})
				require.NoError(t, err)
			}
			ctrl.mu.Lock()
			ctrl.activeReplicaMoves[sid] = replicaMovePlan{
				fromNode:     fromNode,
				toNode:       "nt",
				startedAt:    clk.MonoNow(),
				hasStartedAt: true,
			}
			ctrl.mu.Unlock()

			stepCtrl()
			ctrl.mu.Lock()
			plan := ctrl.activeReplicaMoves[sid]
			ctrl.mu.Unlock()
			require.True(t, plan.hasBlockedSince, "the move must find no healthy target for the primary")

			// before the timeout the move waits at RF+1.
			for clk.MonoNow()+step-plan.blockedSince < moveTimeout {
				stepCtrl()
				cur := coord.Table().Shards[sid]
				require.Len(t, cur.Replicas, rf+1, "the move must wait before ReplicaMoveTimeout")
				require.Contains(t, cur.InSync, "nt")
				require.Equal(t, fromNode, cur.Primary)
			}

			// at the timeout the controller aborts the move back to RF.
			stepCtrl()
			cur := coord.Table().Shards[sid]
			require.Len(t, cur.Replicas, rf, "an aborted move must return the shard to RF")
			require.NotContains(t, cur.Replicas, "nt")
			require.NotContains(t, cur.InSync, "nt")
			require.NotContains(t, cur.PreBarrierInSync, "nt")
			require.NotContains(t, cur.Expanding, "nt")
			require.Len(t, cur.InSync, rf)
			require.Equal(t, fromNode, cur.Primary)
			ctrl.mu.Lock()
			_, stillActive := ctrl.activeReplicaMoves[sid]
			ctrl.mu.Unlock()
			require.False(t, stillActive, "an aborted move must not stay active")

			var abortWarn *capturedSlogRecord
			for _, rec := range logCap.records() {
				if rec.level == slog.LevelWarn && rec.msg == "controller: aborting stalled voluntary replica move" {
					abortWarn = &rec
				}
			}
			require.NotNil(t, abortWarn, "the abort must log a warning")
			require.EqualValues(t, sid, abortWarn.attrs["shard_id"])
			require.Equal(t, "nt", abortWarn.attrs["to_node"])
			require.Equal(t, "no healthy primary transfer target", abortWarn.attrs["reason"])

			// after the cooldown a new move of the shard starts.
			restarted := false
			for range 3 * int((moveTimeout+abortCooldown)/step) {
				stepCtrl()
				if len(coord.Table().Shards[sid].Replicas) > rf {
					restarted = true
					break
				}
			}
			require.True(t, restarted, "a new move of shard %d must start after the abort", sid)
		})
	}
}

// TestRegisterReplicaMovePreventsFallbackEviction verifies that when an admin
// MoveShard adds a replica onto a node that already hosts more shards than the
// minimum-count peer, registering the move on the leader Controller stops
// rebalanceReplicas from mistaking the catching-up target for an already-shrunk
// excess replica and removing it mid-catchup.
func TestRegisterReplicaMovePreventsFallbackEviction(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })

	nodes := []NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
	}
	_, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		Nodes:        nodes,
		RF:           2,
		NumRunShards: 1,
		NumKVShards:  4,
	})
	require.NoError(t, err)
	confirmAllShardBarriers(t, coord)

	// Find a KV shard whose missing 3rd node (toNode) already has strictly more
	// KV shards than one of the existing replicas, so pickFallbackReplicaMove's
	// isAlreadyShrunk heuristic would have evicted toNode without registration.
	tbl := coord.Table()
	counts := map[string]int{}
	for _, sid := range tbl.KVShardIDs {
		for _, rid := range tbl.Shards[sid].Replicas {
			counts[rid]++
		}
	}
	var targetSID uint32
	var fromNode, toNode string
	for _, sid := range tbl.KVShardIDs {
		sh := tbl.Shards[sid]
		for _, n := range nodes {
			if slices.Contains(sh.Replicas, n.ID) {
				continue
			}
			// After CmdAddReplica(toNode), counts[n.ID]+1 > minCount.
			for _, existing := range sh.Replicas {
				if existing != sh.Primary && counts[n.ID]+1 > counts[existing] {
					targetSID = sid
					fromNode = existing
					toNode = n.ID
					break
				}
			}
			if targetSID != 0 {
				break
			}
		}
		if targetSID != 0 {
			break
		}
	}
	require.NotZero(t, targetSID, "expected a KV shard whose missing node has >= count of an existing follower")

	ctrl := NewController(coord, ControllerConfig{
		Clock:                   clk,
		DisablePrimaryRebalance: true,
		ReplicaMoveTimeout:      time.Minute,
	})

	// Register the admin move BEFORE proposing CmdAddReplica (same order as
	// Node.executeMoveShard), then step Controller multiple times while toNode
	// is still catching up (not yet in InSync).
	ctrl.RegisterReplicaMove(targetSID, fromNode, toNode)
	sh := coord.Table().Shards[targetSID]
	_, err = coord.Propose(ctx, Command{
		Type:          CmdAddReplica,
		ShardID:       targetSID,
		ExpectedEpoch: sh.Epoch,
		NodeID:        toNode,
	})
	require.NoError(t, err)

	for range 5 {
		clk.Advance(100 * time.Millisecond)
		reportAllNodesHealthy(t, coord, nodes)
		require.NoError(t, ctrl.Step(ctx))
		cur := coord.Table().Shards[targetSID]
		require.Contains(t, cur.Replicas, toNode, "controller must not evict catching-up admin MoveShard target")
		require.Len(t, cur.Replicas, 3, "shard must stay at RF+1 while admin target catches up")
	}
}

// TestRegisterReplicaMoveSurvivesLeaderGraceReset verifies that an in-progress
// admin MoveShard survives a controller leader grace window reset without
// losing its registered (fromNode -> toNode) direction or its original
// startedAt timeout timestamp, and that Node.executeMoveShard's wait loop
// re-registers the move while waiting for toNode to join InSync.
func TestRegisterReplicaMoveSurvivesLeaderGraceReset(t *testing.T) {
	setupSkewedKVCluster := func(t *testing.T) (*sim.SimClock, *MemCoordinator, []NodeRow, uint32, string, string) {
		t.Helper()
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
		coord := NewMemCoordinator(clk)
		t.Cleanup(func() { _ = coord.Close() })

		nodes := []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
		}
		_, err := coord.Propose(ctx, Command{
			Type:         CmdInit,
			Nodes:        nodes,
			RF:           2,
			NumRunShards: 1,
			NumKVShards:  4,
		})
		require.NoError(t, err)
		confirmAllShardBarriers(t, coord)

		tbl := coord.Table()
		counts := map[string]int{}
		for _, sid := range tbl.KVShardIDs {
			for _, rid := range tbl.Shards[sid].Replicas {
				counts[rid]++
			}
		}
		var targetSID uint32
		var fromNode, toNode string
		for _, sid := range tbl.KVShardIDs {
			sh := tbl.Shards[sid]
			for _, n := range nodes {
				if slices.Contains(sh.Replicas, n.ID) {
					continue
				}
				for _, existing := range sh.Replicas {
					if existing != sh.Primary && counts[n.ID]+1 > counts[existing] {
						targetSID = sid
						fromNode = existing
						toNode = n.ID
						break
					}
				}
				if targetSID != 0 {
					break
				}
			}
			if targetSID != 0 {
				break
			}
		}
		require.NotZero(t, targetSID)
		return clk, coord, nodes, targetSID, fromNode, toNode
	}

	t.Run("controller_grace_window_preserves_admin_move_and_timeout", func(t *testing.T) {
		ctx := context.Background()
		clk, coord, nodes, targetSID, fromNode, toNode := setupSkewedKVCluster(t)

		const moveTimeout = 30 * time.Second
		ctrl := NewController(coord, ControllerConfig{
			Clock:                   clk,
			DisablePrimaryRebalance: true,
			ReplicaMoveTimeout:      moveTimeout,
		})

		initialMono := clk.MonoNow()
		ctrl.RegisterReplicaMove(targetSID, fromNode, toNode)
		sh := coord.Table().Shards[targetSID]
		_, err := coord.Propose(ctx, Command{
			Type:          CmdAddReplica,
			ShardID:       targetSID,
			ExpectedEpoch: sh.Epoch,
			NodeID:        toNode,
		})
		require.NoError(t, err)

		// Enter a leader grace window and step the controller during grace.
		coord.LeaseBook().OnBecomeLeader(clk.MonoNow())
		graceUntil := coord.LeaderGraceUntil()
		require.Greater(t, graceUntil, clk.MonoNow())

		reportAllNodesHealthy(t, coord, nodes)
		require.NoError(t, ctrl.Step(ctx))

		// Advance just past the grace window and step immediately.
		clk.Advance(graceUntil - clk.MonoNow() + 10*time.Millisecond)
		reportAllNodesHealthy(t, coord, nodes)
		require.NoError(t, ctrl.Step(ctx))

		cur := coord.Table().Shards[targetSID]
		require.Contains(t, cur.Replicas, toNode, "controller must not evict admin target immediately after leader grace window")
		require.Len(t, cur.Replicas, 3)

		// Re-registering the active move must be idempotent and preserve the
		// original startedAt so ReplicaMoveTimeout is not extended.
		clk.Advance(2 * time.Second)
		ctrl.RegisterReplicaMove(targetSID, fromNode, toNode)
		ctrl.mu.Lock()
		plan, ok := ctrl.activeReplicaMoves[targetSID]
		ctrl.mu.Unlock()
		require.True(t, ok)
		require.Equal(t, initialMono, plan.startedAt, "re-registering must preserve original startedAt")

		// Advancing past ReplicaMoveTimeout from initialMono must still abort
		// a genuinely stuck admin move cleanly back to RF.
		remaining := moveTimeout - (clk.MonoNow() - initialMono) + time.Second
		require.Positive(t, remaining)
		clk.Advance(remaining)
		reportAllNodesHealthy(t, coord, nodes)
		require.NoError(t, ctrl.Step(ctx))

		aborted := coord.Table().Shards[targetSID]
		require.Len(t, aborted.Replicas, 2, "stalled admin move must still abort at ReplicaMoveTimeout")
		require.NotContains(t, aborted.Replicas, toNode)
	})

	t.Run("executeMoveShard_wait_loop_reregisters_active_move", func(t *testing.T) {
		ctx := context.Background()
		clk, coord, nodes, targetSID, fromNode, toNode := setupSkewedKVCluster(t)

		ctrl := NewController(coord, ControllerConfig{
			Clock:                   clk,
			DisablePrimaryRebalance: true,
			ReplicaMoveTimeout:      time.Minute,
		})
		node := &Node{
			coord: coord,
			clock: clk,
			cfg:   NodeConfig{Controller: ctrl},
		}

		moveCtx, moveCancel := context.WithCancel(ctx)
		moveErrCh := make(chan error, 1)
		go func() {
			moveErrCh <- node.executeMoveShard(moveCtx, targetSID, fromNode, toNode)
		}()
		t.Cleanup(func() {
			moveCancel()
			<-moveErrCh
		})

		// watchWhileLeader registers the move again before it starts the
		// timer.  clearing the plan earlier races with that registration.
		require.Eventually(t, func() bool {
			return clk.Pending() > 0 && slices.Contains(coord.Table().Shards[targetSID].Replicas, toNode)
		}, 2*time.Second, 5*time.Millisecond)

		// Simulate activeReplicaMoves being cleared while executeMoveShard is
		// blocked in watchWhileLeader (e.g. a rebalance health reset).
		ctrl.clearRebalanceHealth()
		ctrl.mu.Lock()
		_, existsAfterClear := ctrl.activeReplicaMoves[targetSID]
		ctrl.mu.Unlock()
		require.False(t, existsAfterClear)

		// Advance past watchWhileLeader's 250ms tick so executeMoveShard
		// re-registers the active move before the controller steps.
		require.Eventually(t, func() bool {
			clk.Advance(300 * time.Millisecond)
			ctrl.mu.Lock()
			plan, ok := ctrl.activeReplicaMoves[targetSID]
			ctrl.mu.Unlock()
			return ok && plan.admin && !plan.voluntary && plan.fromNode == fromNode && plan.toNode == toNode
		}, 2*time.Second, 10*time.Millisecond, "executeMoveShard wait loop must re-register active move")

		reportAllNodesHealthy(t, coord, nodes)
		require.NoError(t, ctrl.Step(ctx))
		cur := coord.Table().Shards[targetSID]
		require.Contains(t, cur.Replicas, toNode, "controller must not evict catching-up admin MoveShard target after re-registration")
		require.Len(t, cur.Replicas, 3)
	})
}
