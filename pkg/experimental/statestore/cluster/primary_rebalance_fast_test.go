package cluster_test

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

func setupThreeHostSkewedCluster(
	t *testing.T,
	ctx context.Context,
	clk *fakeClock,
	numRun int,
	numIdem int,
	h1RunTarget int,
	h1IdemTarget int,
) (*cluster.MemCoordinator, []cluster.NodeRow, map[string]string) {
	t.Helper()

	coord := cluster.NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })

	nodes := []cluster.NodeRow{
		{ID: "h0", Addr: "127.0.0.1:9901", AZ: "az-a", BootID: "bh0", Voter: true},
		{ID: "h1", Addr: "127.0.0.1:9902", AZ: "az-b", BootID: "bh1", Voter: true},
		{ID: "h2", Addr: "127.0.0.1:9903", AZ: "az-c", BootID: "bh2", Voter: true},
	}
	bootByID := map[string]string{"h0": "bh0", "h1": "bh1", "h2": "bh2"}

	_, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdInit,
		RF:            3,
		NumRunShards:  numRun,
		NumIdemShards: numIdem,
		Nodes:         nodes,
	})
	require.NoError(t, err)

	confirmAndMove := func(sid uint32, target string) {
		sh, ok := coord.Table().Shard(sid)
		require.True(t, ok)
		_, cErr := coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, cErr)

		sh, _ = coord.Table().Shard(sid)
		if sh.Primary != target {
			_, tErr := coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    sh.Term,
				ProposerNodeID:  sh.Primary,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        sh.Primary,
				ToNode:          target,
				CandidateBootID: bootByID[target],
			})
			require.NoError(t, tErr)

			cur, _ := coord.Table().Shard(sid)
			_, cErr = coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        sid,
				ExpectedEpoch:  cur.Epoch,
				ExpectedTerm:   cur.Term,
				NodeID:         cur.Primary,
				ProposerNodeID: cur.Primary,
				ProposerBootID: cur.PrimaryBootID,
				Term:           cur.Term,
			})
			require.NoError(t, cErr)
		}
	}

	tbl := coord.Table()
	for i, sid := range tbl.RunShardIDs {
		target := "h2"
		if i < h1RunTarget {
			target = "h1"
		}
		confirmAndMove(sid, target)
	}
	for i, sid := range tbl.IdemShardIDs {
		target := "h2"
		if i < h1IdemTarget {
			target = "h1"
		}
		confirmAndMove(sid, target)
	}

	return coord, nodes, bootByID
}

func makeConfirmingTransferFunc(
	coord *cluster.MemCoordinator,
	bootByID map[string]string,
	onTransfer func(fromNodeID string, shardID uint32, toNodeID string),
) cluster.TransferPrimaryFunc {
	return func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
		sh, ok := coord.Table().Shard(shardID)
		if !ok {
			return cluster.ErrNotPrimary
		}
		next, err := coord.Propose(callCtx, cluster.Command{
			Type:            cluster.CmdTransferPrimary,
			ShardID:         shardID,
			ExpectedEpoch:   sh.Epoch,
			ExpectedTerm:    expectedTerm,
			ProposerNodeID:  fromNodeID,
			ProposerBootID:  sh.PrimaryBootID,
			FromNode:        fromNodeID,
			ToNode:          toNodeID,
			CandidateBootID: bootByID[toNodeID],
		})
		if err != nil {
			return err
		}
		cur, _ := next.Shard(shardID)
		_, err = coord.Propose(callCtx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        shardID,
			ExpectedEpoch:  cur.Epoch,
			ExpectedTerm:   cur.Term,
			NodeID:         cur.Primary,
			ProposerNodeID: cur.Primary,
			ProposerBootID: cur.PrimaryBootID,
			Term:           cur.Term,
		})
		if err == nil && onTransfer != nil {
			onTransfer(fromNodeID, shardID, toNodeID)
		}
		return err
	}
}

func TestPrimaryRebalanceFastPostFailoverRecovery(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()

	// Mirror the 3-host 96-shard cluster after h0 fails over and recovers:
	// 48 Run + 48 Idem shards with h0=0, h1=60 (30 Run + 30 Idem), h2=36 (18 Run + 18 Idem).
	coord, nodes, bootByID := setupThreeHostSkewedCluster(t, ctx, clk, 48, 48, 30, 30)

	var (
		transferCount int
		transferTimes []time.Duration
	)
	// Leave PrimaryRebalanceSettle and PrimaryRebalanceInterval unset to verify
	// the faster production defaults (10s settle, 3s interval).
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock: clk,
		TransferPrimaryFunc: makeConfirmingTransferFunc(coord, bootByID, func(_ string, _ uint32, _ string) {
			transferCount++
			transferTimes = append(transferTimes, clk.MonoNow())
		}),
	})

	reportAllHealthy := func() {
		tbl := coord.Table()
		for _, n := range nodes {
			sr := make(map[uint32]cluster.ShardReport, len(tbl.Shards))
			for sid, sh := range tbl.Shards {
				role := "follower"
				if sh.Primary == n.ID {
					role = "primary"
				}
				sr[sid] = cluster.ShardReport{
					ShardID:         sid,
					Term:            sh.Term,
					LastTerm:        sh.Term,
					Role:            role,
					Open:            sh.Primary == n.ID,
					DurableLSN:      100,
					CommittedLSN:    100,
					AppliedLSN:      100,
					LocalApplyP99US: 400,
					DiskReadP99US:   400,
				}
			}
			_, err := coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: sr})
			require.NoError(t, err)
		}
	}

	// 1. Inside the default 10s settle window: zero transfers.
	for range 10 {
		clk.Advance(time.Second)
		reportAllHealthy()
		require.NoError(t, ctrl.Step(ctx))
	}
	require.Equal(t, 0, transferCount, "must not rebalance before default 10s PrimaryRebalanceSettle elapses")

	// 2. Step 1s at a time for 105s more (total 115s): all 32 displaced primaries
	//    must rebalance back onto h0 at 3s intervals (10s settle + 31*3s = 103s).
	for range 105 {
		clk.Advance(time.Second)
		reportAllHealthy()
		require.NoError(t, ctrl.Step(ctx))
	}

	require.Equal(t, 32, transferCount, "expected exactly 32 transfers to rebalance 0/60/36 -> 32/32/32")
	require.Len(t, transferTimes, 32)
	for i := 1; i < len(transferTimes); i++ {
		require.Equal(t, 3*time.Second, transferTimes[i]-transferTimes[i-1], "transfers must pace at default 3s interval")
	}

	runCounts := map[string]int{}
	idemCounts := map[string]int{}
	for _, sid := range coord.Table().RunShardIDs {
		sh, _ := coord.Table().Shard(sid)
		runCounts[sh.Primary]++
	}
	for _, sid := range coord.Table().IdemShardIDs {
		sh, _ := coord.Table().Shard(sid)
		idemCounts[sh.Primary]++
	}
	require.Equal(t, map[string]int{"h0": 16, "h1": 16, "h2": 16}, runCounts)
	require.Equal(t, map[string]int{"h0": 16, "h1": 16, "h2": 16}, idemCounts)

	// 3. Once balanced, further steps produce zero oscillation transfers.
	for range 20 {
		clk.Advance(3 * time.Second)
		reportAllHealthy()
		require.NoError(t, ctrl.Step(ctx))
	}
	require.Equal(t, 32, transferCount, "balanced cluster must never oscillate")
}

func TestPrimaryRebalanceUnrelatedShardWobbleDoesNotStarveHealthyShards(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()

	// 48 Run shards skewed across h1/h2 with h0=0.
	coord, nodes, bootByID := setupThreeHostSkewedCluster(t, ctx, clk, 48, 0, 24, 0)

	runSIDs := coord.Table().RunShardIDs
	underRepSID := runSIDs[0]    // primary on h1: shrink h0 out of InSync (len(InSync)=2 < RF)
	unconfirmedSID := runSIDs[1] // primary on h1: leave MinCommittedTerm < Term
	slowSID := runSIDs[2]        // primary on h1: transient slow p99 spikes

	// Shrink h0 out of InSync on underRepSID so it stays under-replicated.
	shUnder, ok := coord.Table().Shard(underRepSID)
	require.True(t, ok)
	_, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        underRepSID,
		ExpectedEpoch:  shUnder.Epoch,
		ExpectedTerm:   shUnder.Term,
		ProposerNodeID: shUnder.Primary,
		ProposerBootID: shUnder.PrimaryBootID,
		NodeID:         "h0",
	})
	require.NoError(t, err)

	// Bump term on unconfirmedSID without confirming its term barrier.
	shUnconf, ok := coord.Table().Shard(unconfirmedSID)
	require.True(t, ok)
	_, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdTransferPrimary,
		ShardID:         unconfirmedSID,
		ExpectedEpoch:   shUnconf.Epoch,
		ExpectedTerm:    shUnconf.Term,
		ProposerNodeID:  shUnconf.Primary,
		ProposerBootID:  shUnconf.PrimaryBootID,
		FromNode:        shUnconf.Primary,
		ToNode:          "h2",
		CandidateBootID: bootByID["h2"],
	})
	require.NoError(t, err)

	transferred := map[uint32]int{}
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock: clk,
		TransferPrimaryFunc: makeConfirmingTransferFunc(coord, bootByID, func(_ string, shardID uint32, _ string) {
			transferred[shardID]++
		}),
	})

	// Step 1s at a time for 75s while slowSID periodically trips slowPrimarySince
	// (2s slow / 1s normal, never reaching SlowPrimaryDuration=5s) and underRepSID
	// / unconfirmedSID remain unhealthy the entire time.
	for step := range 75 {
		clk.Advance(time.Second)
		tbl := coord.Table()
		for _, n := range nodes {
			sr := make(map[uint32]cluster.ShardReport, len(tbl.Shards))
			for sid, sh := range tbl.Shards {
				role := "follower"
				open := false
				if sh.Primary == n.ID {
					role = "primary"
					open = true
				}
				applyUS := uint64(400)
				if sid == slowSID && sh.Primary == n.ID && step%3 != 0 {
					// Above DefaultSlowPrimaryThresholdUS -> arms slowPrimarySince.
					applyUS = cluster.DefaultSlowPrimaryThresholdUS + 10_000
				}
				sr[sid] = cluster.ShardReport{
					ShardID:         sid,
					Term:            sh.Term,
					LastTerm:        sh.Term,
					Role:            role,
					Open:            open,
					DurableLSN:      100,
					CommittedLSN:    100,
					AppliedLSN:      100,
					LocalApplyP99US: applyUS,
					DiskReadP99US:   400,
				}
			}
			_, rErr := coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: sr})
			require.NoError(t, rErr)
		}
		require.NoError(t, ctrl.Step(ctx))
	}

	// Unhealthy shards must never be touched by the rebalancer.
	require.Zero(t, transferred[underRepSID], "must never transfer an under-replicated shard")
	require.Zero(t, transferred[unconfirmedSID], "must never transfer a shard with MinCommittedTerm < Term")
	require.Zero(t, transferred[slowSID], "must never transfer a shard with slowPrimarySince")

	// All healthy shards must still rebalance rapidly to 16/16/16 without starvation.
	counts := map[string]int{}
	for _, sid := range coord.Table().RunShardIDs {
		sh, _ := coord.Table().Shard(sid)
		counts[sh.Primary]++
	}
	require.Equal(t, map[string]int{"h0": 16, "h1": 16, "h2": 16}, counts)
}

func TestPrimaryRebalanceSafetyGatesPreserved(t *testing.T) {
	t.Run("DisablePrimaryRebalance suppresses all transfers", func(t *testing.T) {
		ctx := context.Background()
		clk := newFakeClock()
		coord, nodes, _ := setupThreeHostSkewedCluster(t, ctx, clk, 12, 0, 6, 0)

		ctrl := cluster.NewController(coord, cluster.ControllerConfig{
			Clock:                   clk,
			DisablePrimaryRebalance: true,
			TransferPrimaryFunc: func(context.Context, string, uint32, string, uint64) error {
				t.Fatal("transfer must not be called when DisablePrimaryRebalance is true")
				return nil
			},
		})

		for range 30 {
			clk.Advance(time.Second)
			tbl := coord.Table()
			for _, n := range nodes {
				sr := make(map[uint32]cluster.ShardReport, len(tbl.Shards))
				for sid, sh := range tbl.Shards {
					role := "follower"
					if sh.Primary == n.ID {
						role = "primary"
					}
					sr[sid] = cluster.ShardReport{
						ShardID:         sid,
						Term:            sh.Term,
						LastTerm:        sh.Term,
						Role:            role,
						Open:            sh.Primary == n.ID,
						DurableLSN:      100,
						CommittedLSN:    100,
						AppliedLSN:      100,
						LocalApplyP99US: 400,
						DiskReadP99US:   400,
					}
				}
				_, err := coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: sr})
				require.NoError(t, err)
			}
			require.NoError(t, ctrl.Step(ctx))
		}
	})

	t.Run("never transfers under-replicated or catching-up shard", func(t *testing.T) {
		ctx := context.Background()
		clk := newFakeClock()
		coord, nodes, bootByID := setupThreeHostSkewedCluster(t, ctx, clk, 6, 0, 3, 0)

		// Shrink h0 out of InSync on the first 3 shards; on the remaining 3 shards
		// h0 will report NeedsCatchup=true.
		runSIDs := coord.Table().RunShardIDs
		for _, sid := range runSIDs[:3] {
			sh, _ := coord.Table().Shard(sid)
			_, err := coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdShrinkInSync,
				ShardID:        sid,
				ExpectedEpoch:  sh.Epoch,
				ExpectedTerm:   sh.Term,
				ProposerNodeID: sh.Primary,
				ProposerBootID: sh.PrimaryBootID,
				NodeID:         "h0",
			})
			require.NoError(t, err)
		}

		transfers := 0
		ctrl := cluster.NewController(coord, cluster.ControllerConfig{
			Clock: clk,
			TransferPrimaryFunc: makeConfirmingTransferFunc(coord, bootByID, func(_ string, _ uint32, _ string) {
				transfers++
			}),
		})

		for range 30 {
			clk.Advance(time.Second)
			tbl := coord.Table()
			for _, n := range nodes {
				sr := make(map[uint32]cluster.ShardReport, len(tbl.Shards))
				for sid, sh := range tbl.Shards {
					role := "follower"
					if sh.Primary == n.ID {
						role = "primary"
					}
					sr[sid] = cluster.ShardReport{
						ShardID:         sid,
						Term:            sh.Term,
						LastTerm:        sh.Term,
						Role:            role,
						Open:            sh.Primary == n.ID,
						NeedsCatchup:    n.ID == "h0",
						DurableLSN:      100,
						CommittedLSN:    100,
						AppliedLSN:      100,
						LocalApplyP99US: 400,
						DiskReadP99US:   400,
					}
				}
				_, err := coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: sr})
				require.NoError(t, err)
			}
			require.NoError(t, ctrl.Step(ctx))
		}
		require.Equal(t, 0, transfers, "must never transfer under-replicated shards or onto catching-up followers")
	})

	t.Run("never transfers onto degraded draining or stale-boot node", func(t *testing.T) {
		ctx := context.Background()
		clk := newFakeClock()
		coord, nodes, bootByID := setupThreeHostSkewedCluster(t, ctx, clk, 12, 0, 6, 0)

		var targets []string
		ctrl := cluster.NewController(coord, cluster.ControllerConfig{
			Clock: clk,
			TransferPrimaryFunc: makeConfirmingTransferFunc(coord, bootByID, func(_ string, _ uint32, toNodeID string) {
				targets = append(targets, toNodeID)
			}),
		})

		reportWithH0Boot := func(h0Boot string) {
			tbl := coord.Table()
			for _, n := range nodes {
				boot := n.BootID
				if n.ID == "h0" {
					boot = h0Boot
				}
				sr := make(map[uint32]cluster.ShardReport, len(tbl.Shards))
				for sid, sh := range tbl.Shards {
					role := "follower"
					if sh.Primary == n.ID {
						role = "primary"
					}
					sr[sid] = cluster.ShardReport{
						ShardID:         sid,
						Term:            sh.Term,
						LastTerm:        sh.Term,
						Role:            role,
						Open:            sh.Primary == n.ID,
						DurableLSN:      100,
						CommittedLSN:    100,
						AppliedLSN:      100,
						LocalApplyP99US: 400,
						DiskReadP99US:   400,
					}
				}
				_, err := coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: boot, Shards: sr})
				require.NoError(t, err)
			}
		}

		// Phase 1: h0 Degraded -> zero transfers.
		_, err := coord.Propose(ctx, cluster.Command{
			Type:     cluster.CmdSetNodeDegraded,
			NodeID:   "h0",
			Degraded: new(true),
		})
		require.NoError(t, err)
		for range 15 {
			clk.Advance(time.Second)
			reportWithH0Boot("bh0")
			require.NoError(t, ctrl.Step(ctx))
		}
		require.Empty(t, targets, "must not transfer onto Degraded node")

		// Phase 2: h0 un-degraded but Draining -> zero transfers.
		_, err = coord.Propose(ctx, cluster.Command{
			Type:     cluster.CmdSetNodeDegraded,
			NodeID:   "h0",
			Degraded: new(false),
			Drain:    new(true),
		})
		require.NoError(t, err)
		for range 15 {
			clk.Advance(time.Second)
			reportWithH0Boot("bh0")
			require.NoError(t, ctrl.Step(ctx))
		}
		require.Empty(t, targets, "must not transfer onto Draining node")

		// Phase 3: h0 not draining, but re-registered with a new BootID while its
		// reports still carry the old BootID -> zero transfers.
		_, err = coord.Propose(ctx, cluster.Command{
			Type:   cluster.CmdSetNodeDegraded,
			NodeID: "h0",
			Drain:  new(false),
		})
		require.NoError(t, err)
		h0Row, ok := coord.Table().Node("h0")
		require.True(t, ok)
		h0Row.BootID = "bh0-v2"
		bootByID["h0"] = "bh0-v2"
		_, err = coord.Propose(ctx, cluster.Command{
			Type: cluster.CmdRegisterNode,
			Node: h0Row,
		})
		require.NoError(t, err)
		for range 15 {
			clk.Advance(time.Second)
			reportWithH0Boot("bh0")
			require.NoError(t, ctrl.Step(ctx))
		}
		require.Empty(t, targets, "must not transfer onto node with stale BootID")

		// Phase 4: h0 healthy and boot-current -> converges cleanly to 4/4/4.
		for range 20 {
			clk.Advance(time.Second)
			reportWithH0Boot("bh0-v2")
			require.NoError(t, ctrl.Step(ctx))
		}
		counts := map[string]int{}
		for _, sid := range coord.Table().RunShardIDs {
			sh, _ := coord.Table().Shard(sid)
			counts[sh.Primary]++
		}
		require.Equal(t, map[string]int{"h0": 4, "h1": 4, "h2": 4}, counts)
	})
}
