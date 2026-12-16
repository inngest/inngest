package cluster

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// TestLatencyTransferAndRebalanceRejectSlowFollowerByPrimaryAck checks how
// transfer and rebalance use follower ack latency measured by the primary.
//
//   - isHealthyFollowerForTransfer rejects a follower whose primary-observed
//     FollowerAckP99US >= healthyLimit even when the follower self-reports 0.
//   - pickHealthyFollowerForTransfer refuses the slow follower and breaks ties
//     using max(sr.LocalApplyP99US, primarySR.FollowerAckP99US[nodeID]).
//   - PlanMoveShard Step 3 refuses to transfer primary onto a slow follower.
//   - rebalancePrimaries refuses the slow follower ("n2") and selects the
//     healthy peer ("n3").
func TestLatencyTransferAndRebalanceRejectSlowFollowerByPrimaryAck(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := []NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
	}
	tbl, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		Nodes:        nodes,
		RF:           3,
		NumRunShards: 2,
	})
	require.NoError(t, err)

	confirmAll := func(cur *Table) *Table {
		t.Helper()
		for _, sid := range sortedShardIDs(cur) {
			sh := cur.Shards[sid]
			if sh.MinCommittedTerm == sh.Term {
				continue
			}
			next, pErr := coord.Propose(ctx, Command{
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
			cur = next
		}
		return cur
	}
	tbl = confirmAll(tbl)

	// Move every shard's primary to n1 so primary counts are n1=2, n2=0, n3=0.
	for _, sid := range tbl.RunShardIDs {
		sh := tbl.Shards[sid]
		if sh.Primary == "n1" {
			continue
		}
		tbl, err = coord.Propose(ctx, Command{
			Type:            CmdTransferPrimary,
			ShardID:         sid,
			ExpectedEpoch:   sh.Epoch,
			ExpectedTerm:    sh.Term,
			ProposerNodeID:  sh.Primary,
			ProposerBootID:  sh.PrimaryBootID,
			FromNode:        sh.Primary,
			ToNode:          "n1",
			CandidateBootID: tbl.Nodes["n1"].BootID,
		})
		require.NoError(t, err)
	}
	tbl = confirmAll(tbl)

	var (
		xferMu   sync.Mutex
		xferHits []string
	)
	ctrl := NewController(coord, ControllerConfig{
		Clock:                         clk,
		PrimaryRebalanceSettle:        2 * time.Second,
		PrimaryRebalanceInterval:      1 * time.Second,
		CorrelatedAZBrownoutThreshold: 100,
		TransferPrimaryFunc: func(_ context.Context, _ string, _ uint32, to string, _ uint64) error {
			xferMu.Lock()
			xferHits = append(xferHits, to)
			xferMu.Unlock()
			return nil
		},
	})

	healthyLimit := ctrl.slowPrimaryHealthyFollowerUS(ShardKindRun)
	sid1 := tbl.RunShardIDs[0]

	sendReports := func(n2Self, n2Ack, n3Self, n3Ack uint64) {
		cur := coord.Table()
		for _, n := range cur.Nodes {
			shards := make(map[uint32]ShardReport, len(cur.Shards))
			for sid, sh := range cur.Shards {
				if !slices.Contains(sh.Replicas, n.ID) {
					continue
				}
				role := "follower"
				localP99 := uint64(0)
				var acks map[string]uint64
				if sh.Primary == n.ID {
					role = "primary"
					localP99 = 500
					acks = map[string]uint64{
						"n2": n2Ack,
						"n3": n3Ack,
					}
				} else if n.ID == "n2" {
					localP99 = n2Self
				} else if n.ID == "n3" {
					localP99 = n3Self
				}
				shards[sid] = ShardReport{
					ShardID:          sid,
					Epoch:            sh.Epoch,
					Term:             sh.Term,
					LastTerm:         sh.Term,
					DurableLSN:       10,
					AppliedLSN:       10,
					CommittedLSN:     10,
					Role:             role,
					Open:             sh.Primary == n.ID,
					LocalApplyP99US:  localP99,
					FollowerAckP99US: acks,
				}
			}
			_, rErr := coord.Report(ctx, NodeReport{
				NodeID: n.ID,
				BootID: n.BootID,
				Shards: shards,
			})
			require.NoError(t, rErr)
		}
	}

	// Case 1: n2 self-reports 0ms, but primary observes FollowerAckP99US["n2"] >= healthyLimit.
	sendReports(0, healthyLimit+5_000, 600, 400)
	reports := coord.LatestReports()
	now := clk.MonoNow()
	sh1 := coord.Table().Shards[sid1]

	_, okN2 := ctrl.isHealthyFollowerForTransfer(coord.Table(), sh1, "n2", reports, now)
	require.False(t, okN2, "isHealthyFollowerForTransfer must reject follower with slow primary-observed FollowerAckP99US")
	_, okN3 := ctrl.isHealthyFollowerForTransfer(coord.Table(), sh1, "n3", reports, now)
	require.True(t, okN3, "isHealthyFollowerForTransfer must accept healthy follower n3")
	require.Equal(t, "n3", ctrl.pickHealthyFollowerForTransfer(coord.Table(), sh1, reports, now),
		"pickHealthyFollowerForTransfer must refuse n2 and pick healthy n3")

	// Case 2: Tie-breaker uses max(sr.LocalApplyP99US, primarySR.FollowerAckP99US[nodeID]).
	sendReports(100, 5_000, 800, 900)
	reports = coord.LatestReports()
	require.Equal(t, "n3", ctrl.pickHealthyFollowerForTransfer(coord.Table(), sh1, reports, clk.MonoNow()),
		"pickHealthyFollowerForTransfer must prefer lower max(local, primaryAck) latency")

	// Case 3: rebalancePrimaries refuses slow n2 (even though "n2" < "n3") and transfers to n3.
	sendReports(0, healthyLimit+5_000, 600, 400)
	for range 12 {
		clk.Advance(500 * time.Millisecond)
		sendReports(0, healthyLimit+5_000, 600, 400)
		require.NoError(t, ctrl.Step(ctx))
	}
	xferMu.Lock()
	gotXfers := slices.Clone(xferHits)
	xferMu.Unlock()
	require.NotEmpty(t, gotXfers, "rebalancePrimaries must transfer a primary off overloaded n1")
	for _, to := range gotXfers {
		require.Equal(t, "n3", to, "rebalancePrimaries must never pick slow follower n2")
	}

	// Case 4: PlanMoveShard Step 3 does not give the primary to n2, which is slow
	// by the primary ack latency, and gives it to the healthy n3.
	tbl, err = coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{
			ID:     "n4",
			Addr:   "n4:9000",
			AZ:     "az-d",
			BootID: "b4",
		},
	})
	require.NoError(t, err)
	sh1 = tbl.Shards[sid1]
	tbl, err = coord.Propose(ctx, Command{
		Type:          CmdAddReplica,
		ShardID:       sid1,
		ExpectedEpoch: sh1.Epoch,
		NodeID:        "n4",
	})
	require.NoError(t, err)
	for _, ct := range []CommandType{CmdBeginExpand, CmdExpandInSync} {
		sh1 = tbl.Shards[sid1]
		tbl, err = coord.Propose(ctx, Command{
			Type:            ct,
			ShardID:         sid1,
			ExpectedEpoch:   sh1.Epoch,
			ExpectedTerm:    sh1.Term,
			ProposerNodeID:  sh1.Primary,
			ProposerBootID:  sh1.PrimaryBootID,
			CandidateBootID: tbl.Nodes["n4"].BootID,
			NodeID:          "n4",
		})
		require.NoError(t, err)
	}
	sendReports(0, healthyLimit+5_000, 600, 400)
	// a voluntary move to the slow n2 gives the primary to a healthy peer.
	cmdN2, okMoveN2 := ctrl.PlanMoveShard(coord.Table(), sid1, "n1", "n2")
	require.True(t, okMoveN2, "a voluntary move to slow n2 must move the primary to a healthy peer")
	require.Equal(t, CmdTransferPrimary, cmdN2.Type)
	require.NotEqual(t, "n2", cmdN2.ToNode, "PlanMoveShard Step 3 must not give the primary to slow n2")
	cmdN3, okMoveN3 := ctrl.PlanMoveShard(coord.Table(), sid1, "n1", "n3")
	require.True(t, okMoveN3, "PlanMoveShard Step 3 must accept healthy follower n3")
	require.Equal(t, CmdTransferPrimary, cmdN3.Type)
	require.Equal(t, "n3", cmdN3.ToNode)
}

// TestLatencyDemotedPrimaryDoesNotCarryOverPrimaryApplyP99 checks a replica
// that recorded high primary
// eng.Telemetry().LocalApplyP99US immediately reports follower-only apply
// latency upon demotion to ModeFollower, never max(primary, follower).
func TestLatencyDemotedPrimaryDoesNotCarryOverPrimaryApplyP99(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_761_000_000, 0))
	mt := NewMemTransport(clk)
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := []NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
	}
	tbl, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		Nodes:        nodes,
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sh := tbl.Shards[sid]
	primaryID := sh.Primary
	var followerIDs []string
	for _, id := range sh.Replicas {
		if id != primaryID {
			followerIDs = append(followerIDs, id)
		}
	}
	slices.Sort(followerIDs)
	newPrimaryID := followerIDs[0]

	replicas := make(map[string]*Replica, len(nodes))
	engines := make(map[string]*engine.Engine, len(nodes))
	walFSes := make(map[string]*sim.SimFS, len(nodes))
	coldFSes := make(map[string]*sim.SimFS, len(nodes))

	for idx, n := range nodes {
		walFS := sim.NewSimFS(sim.NewRand(uint64(7100 + idx)))
		walFS.SetClock(clk)
		coldFS := sim.NewSimFS(sim.NewRand(uint64(7200 + idx)))
		coldFS.SetClock(clk)
		w, wErr := wal.Open(walFS,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(64<<10),
		)
		require.NoError(t, wErr)
		wc := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = wc.Close() })

		reclaimer := NewDeferredReclaimer()
		eng, eErr := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(sid),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxOverflowBytes(32<<20),
			engine.WithMaxRuns(1024),
			engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
			engine.WithSharedWAL(wc),
			engine.WithReclaimHookWithLSN(reclaimer.Hook),
			engine.WithCommitTracking(true),
			engine.WithStartFenced(true),
			engine.WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, eErr)
		t.Cleanup(func() { _ = eng.Close() })

		rep, rErr := NewReplica(ReplicaConfig{
			ShardID:           sid,
			Kind:              ShardKindRun,
			NodeID:            n.ID,
			BootID:            n.BootID,
			SelfAddr:          n.Addr,
			Clock:             clk,
			Engine:            eng,
			DeferredReclaimer: reclaimer,
			WALCoord:          wc,
			Transport:         mt.Client(n.Addr),
			Coordinator:       coord,
		})
		require.NoError(t, rErr)
		t.Cleanup(rep.Stop)
		mt.Register(n.Addr, rep.HandleRPC)

		replicas[n.ID] = rep
		engines[n.ID] = eng
		walFSes[n.ID] = walFS
		coldFSes[n.ID] = coldFS
	}

	grantLease := func(r *Replica) {
		sent := r.OnReportSent()
		r.OnReportAck(sent, 30*time.Second, clk.NowMS())
	}

	for _, id := range append(slices.Clone(followerIDs), primaryID) {
		require.NoError(t, replicas[id].ApplyTable(ctx, tbl))
	}
	grantLease(replicas[primaryID])

	require.Eventually(t, func() bool {
		cur, ok := coord.Table().Shard(sid)
		return ok && cur.MinCommittedTerm == cur.Term && replicas[primaryID].IsOpen()
	}, 3*time.Second, 5*time.Millisecond, "initial primary must open")

	// Inject a 60ms WAL latency spike on the primary so eng.Telemetry().LocalApplyP99US is high,
	// and a 60ms coldFS latency spike + cold read so eng.Telemetry().DiskReadP99US is also high.
	createReq := makeLatencyTestCreateReq(101, "primary-slow-write")
	walFSes[primaryID].InjectLatencySpike(60*time.Millisecond, 10)
	_, err = engines[primaryID].CreateRecord(ctx, createReq)
	require.NoError(t, err)
	walFSes[primaryID].InjectLatencySpike(0, 0)

	require.NoError(t, engines[primaryID].FlushRun(createReq.ID))
	coldFSes[primaryID].InjectLatencySpike(60*time.Millisecond, 10)
	_, err = engines[primaryID].LoadSections(ctx, createReq.ID, record.SectionAll)
	require.NoError(t, err)
	coldFSes[primaryID].InjectLatencySpike(0, 0)

	require.GreaterOrEqual(t, engines[primaryID].Telemetry().LocalApplyP99US, uint64(50_000),
		"primary engine telemetry must record the high primary write latency")
	require.GreaterOrEqual(t, engines[primaryID].Telemetry().DiskReadP99US, uint64(50_000),
		"primary engine telemetry must record the high primary cold-read latency")
	primaryRep := replicas[primaryID].BuildReport()
	require.Equal(t, ModePrimary.String(), primaryRep.Role)
	require.GreaterOrEqual(t, primaryRep.LocalApplyP99US, uint64(50_000),
		"BuildReport on primary must report primary local apply latency")
	require.GreaterOrEqual(t, primaryRep.DiskReadP99US, uint64(50_000),
		"BuildReport on primary must report primary cold-read latency")

	// Demote primaryID to follower by transferring leadership to newPrimaryID.
	curTbl := coord.Table()
	curSh := curTbl.Shards[sid]
	nextTbl, err := coord.Propose(ctx, Command{
		Type:            CmdTransferPrimary,
		ShardID:         sid,
		ExpectedEpoch:   curSh.Epoch,
		ExpectedTerm:    curSh.Term,
		ProposerNodeID:  primaryID,
		ProposerBootID:  curSh.PrimaryBootID,
		FromNode:        primaryID,
		ToNode:          newPrimaryID,
		CandidateBootID: curTbl.Nodes[newPrimaryID].BootID,
	})
	require.NoError(t, err)

	require.NoError(t, replicas[primaryID].ApplyTable(ctx, nextTbl))
	for _, id := range followerIDs {
		require.NoError(t, replicas[id].ApplyTable(ctx, nextTbl))
	}
	grantLease(replicas[newPrimaryID])

	require.Eventually(t, func() bool {
		return replicas[primaryID].Mode() == ModeFollower && replicas[newPrimaryID].IsOpen()
	}, 3*time.Second, 5*time.Millisecond, "old primary must demote to follower and new primary must open")

	// Primary engine telemetry still contains the old 60ms apply + cold-read samples,
	// yet the demoted follower's BuildReport MUST report follower-only latency
	// and never carry over DiskReadP99US or QueueDepth.
	require.GreaterOrEqual(t, engines[primaryID].Telemetry().LocalApplyP99US, uint64(50_000),
		"engine telemetry should still contain the recent primary sample to prove no carryover")
	require.GreaterOrEqual(t, engines[primaryID].Telemetry().DiskReadP99US, uint64(50_000),
		"engine telemetry should still contain the recent cold-read sample to prove no carryover")
	demotedRep := replicas[primaryID].BuildReport()
	require.Equal(t, ModeFollower.String(), demotedRep.Role)
	require.Equal(t, uint64(0), demotedRep.LocalApplyP99US,
		"demoted follower BuildReport must NOT carry over primary eng.Telemetry().LocalApplyP99US")
	require.Equal(t, uint64(0), demotedRep.DiskReadP99US,
		"demoted follower BuildReport must NOT carry over primary eng.Telemetry().DiskReadP99US")
	require.Equal(t, uint32(0), demotedRep.QueueDepth,
		"demoted follower BuildReport must NOT carry over primary eng.Telemetry().QueueDepth")

	// Replicate a healthy write from the new primary; demoted follower reports its own fast follower apply latency.
	_, err = engines[newPrimaryID].CreateRecord(ctx, makeLatencyTestCreateReq(102, "post-demotion-fast-write"))
	require.NoError(t, err)
	afterFastRep := replicas[primaryID].BuildReport()
	require.Less(t, afterFastRep.LocalApplyP99US, uint64(10_000),
		"demoted follower must report only its fast follower apply latency")
}

// TestLatencyFollowerWindowDecayCatchupRefreshAndRejoin checks the follower
// apply latency window.
//   - Follower.ReportStats() evaluates P99 against f.clock.MonoNow() so old
//     slow samples expire once SimClock advances past defaultLatencyWindowDuration.
//   - a window with fewer than minSlowLatencySamples samples reports zero.
//   - Heartbeats do not inject fake 0ms samples.
//   - Catchup applies (applyCatchupBatchWithDrain) record actual apply duration
//     into f.applyLat (fast catchup -> low P99, slow catchup -> high P99).
//   - After AntiFlapCooldown + latency window expiry, CanExpandInSync allows
//     rejoin and the follower returns to InSync.
func TestLatencyFollowerWindowDecayCatchupRefreshAndRejoin(t *testing.T) {
	ctx := context.Background()

	t.Run("WindowedDecayAndHeartbeatRefresh", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_762_000_000, 0))
		f := NewFollower(1, nil, clk)
		f.UpdateMembership(1, 1)

		// one slow apply does not make the follower slow.  the second does.
		f.RecordApplyLatency(clk.MonoNow(), 80_000)
		_, _, _, _, p99, _ := f.ReportStats()
		require.Equal(t, uint64(0), p99, "one slow apply must not count as a slow follower")
		f.RecordApplyLatency(clk.MonoNow(), 80_000)
		_, _, _, _, p99, _ = f.ReportStats()
		require.Equal(t, uint64(80_000), p99)

		// Send an empty heartbeat within the latency window: it must NOT inject
		// a fake 0ms sample that would mask a genuinely slow follower.
		clk.Advance(defaultLatencyWindowDuration / 2)
		hbAck := f.HandleBatch(ReplBatchMsg{
			ShardID: 1,
			Epoch:   1,
			Term:    1,
		})
		require.True(t, hbAck.OK)
		_, _, _, _, p99, _ = f.ReportStats()
		require.Equal(t, uint64(80_000), p99, "heartbeat inside window must not inject fake 0ms samples")

		// Advance past the latency window with zero data batches: ReportStats
		// and heartbeat refresh must expire the stale 80ms sample to 0.
		clk.Advance(defaultLatencyWindowDuration)
		_, _, _, _, p99, _ = f.ReportStats()
		require.Equal(t, uint64(0), p99, "ReportStats must expire old slow samples once window passes")
	})

	t.Run("CatchupApplyRecordsActualLatency", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_762_100_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(8101))
		walFS.SetClock(clk)
		coldFS := sim.NewSimFS(sim.NewRand(8102))

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = wc.Close() })

		reclaimer := NewDeferredReclaimer()
		eng, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxOverflowBytes(32<<20),
			engine.WithMaxRuns(1024),
			engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
			engine.WithSharedWAL(wc),
			engine.WithReclaimHookWithLSN(reclaimer.Hook),
			engine.WithCommitTracking(true),
			engine.WithStartFenced(true),
			engine.WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = eng.Close() })

		rep, err := NewReplica(ReplicaConfig{
			ShardID:           1,
			Kind:              ShardKindRun,
			NodeID:            "f1",
			BootID:            "bf1",
			Clock:             clk,
			Engine:            eng,
			DeferredReclaimer: reclaimer,
			WALCoord:          wc,
		})
		require.NoError(t, err)
		t.Cleanup(rep.Stop)

		// Produce two valid WAL records from a temporary source engine so
		// ApplyReplicatedWithCommit exercises real WAL + engine apply.
		srcFS := sim.NewSimFS(sim.NewRand(8103))
		srcCold := sim.NewSimFS(sim.NewRand(8104))
		srcW, err := wal.Open(srcFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		srcWC := wal.NewNodeWALCoordinator(srcW, clk)
		t.Cleanup(func() { _ = srcWC.Close() })
		srcEng, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxOverflowBytes(32<<20),
			engine.WithMaxRuns(1024),
			engine.WithColdStore(srcCold, cold.WithSyncIO(true)),
			engine.WithSharedWAL(srcWC),
			engine.WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = srcEng.Close() })
		srcEng.Unfence(1)

		for i := range 3 {
			_, err = srcEng.CreateRecord(ctx, makeLatencyTestCreateReq(uint64(200+i), "catchup-rec"))
			require.NoError(t, err)
		}
		var recs []wal.Record
		require.NoError(t, srcW.ReplayShard(1, 1, func(rec wal.Record) error {
			recs = append(recs, rec)
			return nil
		}))
		require.GreaterOrEqual(t, len(recs), 3)

		// 1. two slow catchup applies (70ms WAL spike) record high follower
		// latency.  one sample is not enough to count as slow.
		walFS.InjectLatencySpike(70*time.Millisecond, 5)
		require.NoError(t, rep.applyCatchupBatchWithDrain(ctx, recs[:1], recs[0].LSN, nil))
		require.NoError(t, rep.applyCatchupBatchWithDrain(ctx, recs[1:2], recs[1].LSN, nil))
		walFS.InjectLatencySpike(0, 0)

		_, _, _, _, p99Slow, _ := rep.follower.ReportStats()
		require.GreaterOrEqual(t, p99Slow, uint64(65_000),
			"slow catchup apply must record real high apply latency in follower window")

		// 2. Advance past latency window and apply a healthy fast catchup batch.
		clk.Advance(defaultLatencyWindowDuration + time.Second)
		require.NoError(t, rep.applyCatchupBatchWithDrain(ctx, recs[2:3], recs[2].LSN, nil))
		_, _, _, _, p99Fast, _ := rep.follower.ReportStats()
		require.Less(t, p99Fast, uint64(10_000),
			"fast catchup apply after window expiry must report low follower latency")
	})

	t.Run("CooldownAndWindowExpiryAllowRejoin", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_762_200_000, 0))
		mt := NewMemTransport(clk)
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()

		nodes := []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
		}
		tbl, err := coord.Propose(ctx, Command{
			Type:         CmdInit,
			Nodes:        nodes,
			RF:           3,
			NumRunShards: 1,
		})
		require.NoError(t, err)
		sid := tbl.RunShardIDs[0]
		sh := tbl.Shards[sid]
		primaryID := sh.Primary
		var followerIDs []string
		for _, id := range sh.Replicas {
			if id != primaryID {
				followerIDs = append(followerIDs, id)
			}
		}
		slices.Sort(followerIDs)
		shrunkID := followerIDs[0]

		ctrl := NewController(coord, ControllerConfig{
			Clock:                         clk,
			AntiFlapCooldown:              4 * time.Second,
			AntiFlapMaxShrinks:            5,
			CorrelatedAZBrownoutThreshold: 100,
		})

		replicas, engines := buildTestRunCluster(t, clk, mt, coord, ctrl, nodes, sid)
		for _, id := range append(slices.Clone(followerIDs), primaryID) {
			require.NoError(t, replicas[id].ApplyTable(ctx, tbl))
		}
		grantReplicaLease := func(r *Replica) {
			sent := r.OnReportSent()
			r.OnReportAck(sent, 30*time.Second, clk.NowMS())
		}
		grantReplicaLease(replicas[primaryID])

		require.Eventually(t, func() bool {
			cur, ok := coord.Table().Shard(sid)
			return ok && cur.MinCommittedTerm == cur.Term && replicas[primaryID].IsOpen()
		}, 3*time.Second, 5*time.Millisecond)

		_, err = engines[primaryID].CreateRecord(ctx, makeLatencyTestCreateReq(301, "seed-write"))
		require.NoError(t, err)

		// Record high follower latency on shrunkID and shrink it out of InSync.
		replicas[shrunkID].follower.RecordApplyLatency(clk.MonoNow(), 80_000)
		curSh := coord.Table().Shards[sid]
		tbl, err = coord.Propose(ctx, Command{
			Type:           CmdShrinkInSync,
			ShardID:        sid,
			ExpectedEpoch:  curSh.Epoch,
			ExpectedTerm:   curSh.Term,
			ProposerNodeID: primaryID,
			ProposerBootID: curSh.PrimaryBootID,
			NodeID:         shrunkID,
		})
		require.NoError(t, err)
		ctrl.RecordSlowShrink(shrunkID, sid, clk.MonoNow())

		publishReports := func() {
			for _, n := range nodes {
				_, rErr := coord.Report(ctx, NodeReport{
					NodeID: n.ID,
					BootID: n.BootID,
					Shards: map[uint32]ShardReport{sid: replicas[n.ID].BuildReport()},
				})
				require.NoError(t, rErr)
			}
			grantReplicaLease(replicas[primaryID])
		}
		publishReports()
		for _, n := range nodes {
			require.NoError(t, replicas[n.ID].ApplyTable(ctx, tbl))
		}
		// Run real catchup so the primary registers shrunkID as expanding.
		primaryAddr := tbl.Nodes[primaryID].Addr
		require.NoError(t, replicas[shrunkID].RunCatchup(ctx, primaryAddr, sim.NewSimFS(sim.NewRand(8701))))

		// Right after shrink: blocked by cooldown AND high latency.
		require.False(t, ctrl.CanExpandInSync(shrunkID, sid, clk.MonoNow()))

		// Advance past AntiFlapCooldown (4s) but STILL inside 10s latency window:
		// follower still reports 80ms so CanExpandInSync stays false.
		clk.Advance(5 * time.Second)
		publishReports()
		require.GreaterOrEqual(t, replicas[shrunkID].BuildReport().LocalApplyP99US, uint64(80_000))
		require.False(t, ctrl.CanExpandInSync(shrunkID, sid, clk.MonoNow()),
			"CanExpandInSync must remain false while high latency is still in window")

		// Advance past the 10s latency window with zero writes: ReportStats
		// decays to 0, CanExpandInSync flips to true, and shrunkID rejoins InSync.
		clk.Advance(defaultLatencyWindowDuration)
		publishReports()
		require.Equal(t, uint64(0), replicas[shrunkID].BuildReport().LocalApplyP99US)
		require.True(t, ctrl.CanExpandInSync(shrunkID, sid, clk.MonoNow()),
			"CanExpandInSync must return true once cooldown and latency window expire")

		// Tick clock to drive the primary's idle expand-probe heartbeats and table adoption.
		rejoined := false
		for range 40 {
			clk.Advance(250 * time.Millisecond)
			publishReports()
			curTbl := coord.Table()
			for _, n := range nodes {
				_ = replicas[n.ID].ApplyTable(ctx, curTbl)
			}
			if curSh, ok := curTbl.Shard(sid); ok && slices.Contains(curSh.InSync, shrunkID) && len(curSh.Expanding) == 0 {
				rejoined = true
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		require.True(t, rejoined, "recovered follower must rejoin InSync after cooldown and latency window expiry")
	})
}

type nonLeaderCoordWrapper struct {
	*MemCoordinator
	beginExpandProposals atomic.Int64
}

func (w *nonLeaderCoordWrapper) IsLeader() bool { return false }

func (w *nonLeaderCoordWrapper) Propose(ctx context.Context, cmd Command) (*Table, error) {
	if cmd.Type == CmdBeginExpand {
		w.beginExpandProposals.Add(1)
	}
	return w.MemCoordinator.Propose(ctx, cmd)
}

// TestDegradedClearIdleShardRejoinAndNonLeaderNoSpam verifies:
//   - On an idle shard whose primary is the Raft leader, shrinking a follower,
//     marking it Degraded, and later clearing Degraded without any new client
//     writes cleanly re-expands the follower back into InSync once cooldown and
//     latency window pass.
//   - On a non-leader primary, handleBeginExpand skips proposing CmdBeginExpand
//     while the peer is Degraded (avoiding Raft proposal spam), and resumes
//     proposing once Degraded is cleared.
func TestDegradedClearIdleShardRejoinAndNonLeaderNoSpam(t *testing.T) {
	ctx := context.Background()

	t.Run("IdleShardLeaderPrimaryRejoinsAfterDegradedClear", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_763_000_000, 0))
		mt := NewMemTransport(clk)
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()

		nodes := []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
		}
		tbl, err := coord.Propose(ctx, Command{
			Type:         CmdInit,
			Nodes:        nodes,
			RF:           3,
			NumRunShards: 1,
		})
		require.NoError(t, err)
		sid := tbl.RunShardIDs[0]
		sh := tbl.Shards[sid]
		primaryID := sh.Primary
		var followerIDs []string
		for _, id := range sh.Replicas {
			if id != primaryID {
				followerIDs = append(followerIDs, id)
			}
		}
		slices.Sort(followerIDs)
		degradedID := followerIDs[0]

		ctrl := NewController(coord, ControllerConfig{
			Clock:                         clk,
			AntiFlapCooldown:              2 * time.Second,
			CorrelatedAZBrownoutThreshold: 100,
		})

		replicas, engines := buildTestRunCluster(t, clk, mt, coord, ctrl, nodes, sid)
		for _, id := range append(slices.Clone(followerIDs), primaryID) {
			require.NoError(t, replicas[id].ApplyTable(ctx, tbl))
		}
		grantLease := func() {
			sent := replicas[primaryID].OnReportSent()
			replicas[primaryID].OnReportAck(sent, 30*time.Second, clk.NowMS())
		}
		grantLease()

		require.Eventually(t, func() bool {
			cur, ok := coord.Table().Shard(sid)
			return ok && cur.MinCommittedTerm == cur.Term && replicas[primaryID].IsOpen()
		}, 3*time.Second, 5*time.Millisecond)

		// Perform one initial write so the shard has non-zero LSN, then go completely idle.
		_, err = engines[primaryID].CreateRecord(ctx, makeLatencyTestCreateReq(401, "initial-write"))
		require.NoError(t, err)
		lsnBeforeIdle := engines[primaryID].CommittedLSN()
		require.Greater(t, lsnBeforeIdle, uint64(0))

		// Shrink degradedID for latency and mark it Degraded.
		replicas[degradedID].follower.RecordApplyLatency(clk.MonoNow(), 85_000)
		curSh := coord.Table().Shards[sid]
		_, err = coord.Propose(ctx, Command{
			Type:           CmdShrinkInSync,
			ShardID:        sid,
			ExpectedEpoch:  curSh.Epoch,
			ExpectedTerm:   curSh.Term,
			ProposerNodeID: primaryID,
			ProposerBootID: curSh.PrimaryBootID,
			NodeID:         degradedID,
		})
		require.NoError(t, err)
		ctrl.RecordSlowShrink(degradedID, sid, clk.MonoNow())

		tbl, err = coord.Propose(ctx, Command{
			Type:     CmdSetNodeDegraded,
			NodeID:   degradedID,
			Degraded: new(true),
		})
		require.NoError(t, err)

		publishReports := func() {
			for _, n := range nodes {
				_, rErr := coord.Report(ctx, NodeReport{
					NodeID: n.ID,
					BootID: n.BootID,
					Shards: map[uint32]ShardReport{sid: replicas[n.ID].BuildReport()},
				})
				require.NoError(t, rErr)
			}
			grantLease()
		}
		publishReports()
		for _, n := range nodes {
			require.NoError(t, replicas[n.ID].ApplyTable(ctx, tbl))
		}
		// Run real catchup so the primary registers degradedID as expanding.
		primaryAddr := tbl.Nodes[primaryID].Addr
		require.NoError(t, replicas[degradedID].RunCatchup(ctx, primaryAddr, sim.NewSimFS(sim.NewRand(8702))))

		// Tick briefly while Degraded: follower completes catchup but MUST stay out of InSync.
		for range 8 {
			clk.Advance(250 * time.Millisecond)
			publishReports()
			curTbl := coord.Table()
			for _, n := range nodes {
				_ = replicas[n.ID].ApplyTable(ctx, curTbl)
			}
			time.Sleep(5 * time.Millisecond)
		}
		require.False(t, slices.Contains(coord.Table().Shards[sid].InSync, degradedID),
			"degraded follower must not rejoin InSync while Degraded=true")

		// Clear Degraded WITHOUT sending any new client writes.
		tbl, err = coord.Propose(ctx, Command{
			Type:     CmdSetNodeDegraded,
			NodeID:   degradedID,
			Degraded: new(false),
		})
		require.NoError(t, err)
		for _, n := range nodes {
			require.NoError(t, replicas[n.ID].ApplyTable(ctx, tbl))
		}

		// Advance clock past AntiFlapCooldown + defaultLatencyWindowDuration while
		// keeping the shard completely idle; follower must cleanly rejoin InSync.
		rejoined := false
		for range 60 {
			clk.Advance(500 * time.Millisecond)
			publishReports()
			curTbl := coord.Table()
			for _, n := range nodes {
				_ = replicas[n.ID].ApplyTable(ctx, curTbl)
			}
			if curSh, ok := curTbl.Shard(sid); ok && len(curSh.InSync) == 3 && slices.Contains(curSh.InSync, degradedID) && len(curSh.Expanding) == 0 {
				rejoined = true
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		require.True(t, rejoined, "follower on idle leader-primary shard must rejoin InSync after Degraded is cleared")
		require.Equal(t, lsnBeforeIdle, engines[primaryID].CommittedLSN(),
			"shard must have remained idle with zero new client writes")
	})

	t.Run("NonLeaderPrimarySkipsCmdBeginExpandWhilePeerDegraded", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_763_100_000, 0))
		mt := NewMemTransport(clk)
		baseCoord := NewMemCoordinator(clk)
		defer func() { _ = baseCoord.Close() }()
		wrappedCoord := &nonLeaderCoordWrapper{MemCoordinator: baseCoord}

		nodes := []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
		}
		tbl, err := baseCoord.Propose(ctx, Command{
			Type:         CmdInit,
			Nodes:        nodes,
			RF:           3,
			NumRunShards: 1,
		})
		require.NoError(t, err)
		sid := tbl.RunShardIDs[0]
		sh := tbl.Shards[sid]
		primaryID := sh.Primary
		var followerIDs []string
		for _, id := range sh.Replicas {
			if id != primaryID {
				followerIDs = append(followerIDs, id)
			}
		}
		slices.Sort(followerIDs)
		degradedID := followerIDs[0]

		ctrl := NewController(baseCoord, ControllerConfig{Clock: clk})

		// Build replicas using wrappedCoord on primary so Coordinator.IsLeader() == false.
		replicas := make(map[string]*Replica, len(nodes))
		for idx, n := range nodes {
			walFS := sim.NewSimFS(sim.NewRand(uint64(9100 + idx)))
			coldFS := sim.NewSimFS(sim.NewRand(uint64(9200 + idx)))
			w, wErr := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, wErr)
			wc := wal.NewNodeWALCoordinator(w, clk)
			t.Cleanup(func() { _ = wc.Close() })

			reclaimer := NewDeferredReclaimer()
			eng, eErr := engine.New(
				engine.WithClock(clk),
				engine.WithShardID(sid),
				engine.WithArenaBytes(4<<20),
				engine.WithMaxOverflowBytes(32<<20),
				engine.WithMaxRuns(1024),
				engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
				engine.WithSharedWAL(wc),
				engine.WithReclaimHookWithLSN(reclaimer.Hook),
				engine.WithCommitTracking(true),
				engine.WithStartFenced(true),
				engine.WithKeyTTL(24*time.Hour),
			)
			require.NoError(t, eErr)
			t.Cleanup(func() { _ = eng.Close() })

			var useCoord Coordinator = baseCoord
			if n.ID == primaryID {
				useCoord = wrappedCoord
			}
			rep, rErr := NewReplica(ReplicaConfig{
				ShardID:           sid,
				Kind:              ShardKindRun,
				NodeID:            n.ID,
				BootID:            n.BootID,
				SelfAddr:          n.Addr,
				Clock:             clk,
				Engine:            eng,
				DeferredReclaimer: reclaimer,
				WALCoord:          wc,
				Transport:         mt.Client(n.Addr),
				Coordinator:       useCoord,
				Controller:        ctrl,
			})
			require.NoError(t, rErr)
			t.Cleanup(rep.Stop)
			mt.Register(n.Addr, rep.HandleRPC)
			replicas[n.ID] = rep
		}

		for _, id := range append(slices.Clone(followerIDs), primaryID) {
			require.NoError(t, replicas[id].ApplyTable(ctx, tbl))
		}
		sent := replicas[primaryID].OnReportSent()
		replicas[primaryID].OnReportAck(sent, 30*time.Second, clk.NowMS())

		require.Eventually(t, func() bool {
			cur, ok := baseCoord.Table().Shard(sid)
			return ok && cur.MinCommittedTerm == cur.Term && replicas[primaryID].IsOpen()
		}, 3*time.Second, 5*time.Millisecond)

		// Shrink degradedID out of InSync and mark it Degraded.
		curSh := baseCoord.Table().Shards[sid]
		_, err = baseCoord.Propose(ctx, Command{
			Type:           CmdShrinkInSync,
			ShardID:        sid,
			ExpectedEpoch:  curSh.Epoch,
			ExpectedTerm:   curSh.Term,
			ProposerNodeID: primaryID,
			ProposerBootID: curSh.PrimaryBootID,
			NodeID:         degradedID,
		})
		require.NoError(t, err)
		tbl, err = baseCoord.Propose(ctx, Command{
			Type:     CmdSetNodeDegraded,
			NodeID:   degradedID,
			Degraded: new(true),
		})
		require.NoError(t, err)
		for _, n := range nodes {
			require.NoError(t, replicas[n.ID].ApplyTable(ctx, tbl))
		}

		// Calling handleBeginExpand on the non-leader primary while peer is
		// Degraded must NOT propose CmdBeginExpand.
		wrappedCoord.beginExpandProposals.Store(0)
		degradedBoot := tbl.Nodes[degradedID].BootID
		for range 5 {
			replicas[primaryID].handleBeginExpand(curSh.Term, degradedID, degradedBoot)
		}
		time.Sleep(50 * time.Millisecond)
		require.Equal(t, int64(0), wrappedCoord.beginExpandProposals.Load(),
			"non-leader primary must skip CmdBeginExpand proposals while peer is Degraded")

		// Once Degraded is cleared, handleBeginExpand proposes CmdBeginExpand cleanly.
		tbl, err = baseCoord.Propose(ctx, Command{
			Type:     CmdSetNodeDegraded,
			NodeID:   degradedID,
			Degraded: new(false),
		})
		require.NoError(t, err)
		for _, n := range nodes {
			require.NoError(t, replicas[n.ID].ApplyTable(ctx, tbl))
		}
		replicas[primaryID].handleBeginExpand(curSh.Term, degradedID, degradedBoot)
		require.Eventually(t, func() bool {
			sh := baseCoord.Table().Shards[sid]
			return wrappedCoord.beginExpandProposals.Load() >= 1 &&
				(slices.Contains(sh.Expanding, degradedID) || slices.Contains(sh.InSync, degradedID))
		}, 3*time.Second, 5*time.Millisecond,
			"non-leader primary must propose CmdBeginExpand and expand peer once Degraded is cleared")
	})
}

func buildTestRunCluster(
	t *testing.T,
	clk *sim.SimClock,
	mt *MemTransport,
	coord Coordinator,
	ctrl *Controller,
	nodes []NodeRow,
	sid uint32,
) (map[string]*Replica, map[string]*engine.Engine) {
	t.Helper()
	replicas := make(map[string]*Replica, len(nodes))
	engines := make(map[string]*engine.Engine, len(nodes))
	for idx, n := range nodes {
		walFS := sim.NewSimFS(sim.NewRand(uint64(8500 + idx)))
		walFS.SetClock(clk)
		coldFS := sim.NewSimFS(sim.NewRand(uint64(8600 + idx)))
		w, err := wal.Open(walFS,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(64<<10),
		)
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = wc.Close() })

		reclaimer := NewDeferredReclaimer()
		eng, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(sid),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxOverflowBytes(32<<20),
			engine.WithMaxRuns(1024),
			engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
			engine.WithSharedWAL(wc),
			engine.WithReclaimHookWithLSN(reclaimer.Hook),
			engine.WithCommitTracking(true),
			engine.WithStartFenced(true),
			engine.WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = eng.Close() })

		rep, err := NewReplica(ReplicaConfig{
			ShardID:           sid,
			Kind:              ShardKindRun,
			NodeID:            n.ID,
			BootID:            n.BootID,
			SelfAddr:          n.Addr,
			Clock:             clk,
			Engine:            eng,
			DeferredReclaimer: reclaimer,
			WALCoord:          wc,
			Transport:         mt.Client(n.Addr),
			Coordinator:       coord,
			Controller:        ctrl,
		})
		require.NoError(t, err)
		t.Cleanup(rep.Stop)
		mt.Register(n.Addr, rep.HandleRPC)

		replicas[n.ID] = rep
		engines[n.ID] = eng
	}
	return replicas, engines
}

func makeLatencyTestCreateReq(n uint64, label string) record.CreateRecordReq {
	var id ulid.ULID
	id[0] = byte(n >> 56)
	id[1] = byte(n >> 48)
	id[2] = byte(n >> 40)
	id[3] = byte(n >> 32)
	id[4] = byte(n >> 24)
	id[5] = byte(n >> 16)
	id[6] = byte(n >> 8)
	id[7] = byte(n)
	id[15] = 1
	return record.CreateRecordReq{
		ID:     id,
		Meta:   record.RecordMeta{Body: []byte(`{"label":"` + label + `"}`)},
		Events: [][]byte{[]byte(`{"name":"test/event"}`)},
	}
}

// blockingReplHook waits until the test closes release and then commits the
// record on eng, as the cluster replicator commits after quorum.
type blockingReplHook struct {
	eng     *engine.Engine
	entered chan struct{}
	release chan struct{}
}

func (h *blockingReplHook) OnMutation(_ context.Context, rec wal.Record) error {
	close(h.entered)
	<-h.release
	h.eng.SetCommittedLSN(rec.LSN)
	return nil
}

// TestLatencyDemotedFollowerDoesNotCarryOverQueueDepth verifies that non-zero
// eng.Telemetry().QueueDepth is reported on ModePrimary but never carried over
// onto a follower BuildReport.
func TestLatencyDemotedFollowerDoesNotCarryOverQueueDepth(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_763_500_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9301))
	coldFS := sim.NewSimFS(sim.NewRand(9302))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = wc.Close() })

	reclaimer := NewDeferredReclaimer()
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxOverflowBytes(32<<20),
		engine.WithMaxRuns(1024),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithSharedWAL(wc),
		engine.WithReclaimHookWithLSN(reclaimer.Hook),
		engine.WithCommitTracking(true),
		engine.WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = eng.Close() })

	hook := &blockingReplHook{
		eng:     eng,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	eng.SetReplicationHook(hook)
	eng.Unfence(1)

	rep, err := NewReplica(ReplicaConfig{
		ShardID:           1,
		Kind:              ShardKindRun,
		NodeID:            "n1",
		BootID:            "b1",
		Clock:             clk,
		Engine:            eng,
		DeferredReclaimer: reclaimer,
		WALCoord:          wc,
	})
	require.NoError(t, err)
	t.Cleanup(rep.Stop)

	done := make(chan error, 1)
	go func() {
		_, cErr := eng.CreateRecord(ctx, makeLatencyTestCreateReq(501, "in-flight-depth"))
		done <- cErr
	}()
	<-hook.entered
	defer func() {
		close(hook.release)
		require.NoError(t, <-done)
	}()

	require.GreaterOrEqual(t, eng.Telemetry().QueueDepth, uint32(1),
		"in-flight mutation must produce non-zero eng.Telemetry().QueueDepth")

	// ModePrimary reports engine QueueDepth.
	rep.primarySnap.Store(&replicaPrimarySnap{mode: ModePrimary, epoch: 1, term: 1})
	primaryRep := rep.BuildReport()
	require.Equal(t, ModePrimary.String(), primaryRep.Role)
	require.GreaterOrEqual(t, primaryRep.QueueDepth, uint32(1),
		"primary BuildReport must report engine QueueDepth")

	// ModeFollower must NOT carry over primary engine QueueDepth.
	rep.primarySnap.Store(&replicaPrimarySnap{mode: ModeFollower, epoch: 1, term: 1})
	followerRep := rep.BuildReport()
	require.Equal(t, ModeFollower.String(), followerRep.Role)
	require.Equal(t, uint32(0), followerRep.QueueDepth,
		"demoted follower BuildReport must NOT carry over engine QueueDepth")
}

// TestLatencyUrgentDrainPrefersHealthyPeerAndCompletesUnderLoadSpike verifies:
//   - Urgent drain (fromNode.Drain == true) selects healthy peer "n3" over
//     slow "n2" (even though "n2" < "n3" alphabetically) via
//     activeReplacementTarget and PlanMoveShard Step 3.
//   - When all remaining peers are moderately slow in [25ms, 50ms), urgent
//     drain still picks the lowest-latency peer and completes leadership
//     handoff instead of deadlocking, while a voluntary move still rejects
//     slow peers.
func TestLatencyUrgentDrainPrefersHealthyPeerAndCompletesUnderLoadSpike(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_764_000_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := []NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
		{ID: "n4", Addr: "n4:9000", AZ: "az-d", BootID: "b4", Voter: false},
	}
	_, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		Nodes:        nodes[:3],
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: nodes[3],
	})
	require.NoError(t, err)

	sid := tbl.RunShardIDs[0]
	sh := tbl.Shards[sid]
	tbl, err = coord.Propose(ctx, Command{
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
	sh = tbl.Shards[sid]
	if sh.Primary != "n1" {
		tbl, err = coord.Propose(ctx, Command{
			Type:            CmdTransferPrimary,
			ShardID:         sid,
			ExpectedEpoch:   sh.Epoch,
			ExpectedTerm:    sh.Term,
			ProposerNodeID:  sh.Primary,
			ProposerBootID:  sh.PrimaryBootID,
			FromNode:        sh.Primary,
			ToNode:          "n1",
			CandidateBootID: tbl.Nodes["n1"].BootID,
		})
		require.NoError(t, err)
		sh = tbl.Shards[sid]
		tbl, err = coord.Propose(ctx, Command{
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

	// Add n4 as RF+1 replacement and expand it into InSync.
	sh = tbl.Shards[sid]
	tbl, err = coord.Propose(ctx, Command{
		Type:          CmdAddReplica,
		ShardID:       sid,
		ExpectedEpoch: sh.Epoch,
		NodeID:        "n4",
	})
	require.NoError(t, err)
	for _, ct := range []CommandType{CmdBeginExpand, CmdExpandInSync} {
		sh = tbl.Shards[sid]
		tbl, err = coord.Propose(ctx, Command{
			Type:            ct,
			ShardID:         sid,
			ExpectedEpoch:   sh.Epoch,
			ExpectedTerm:    sh.Term,
			ProposerNodeID:  sh.Primary,
			ProposerBootID:  sh.PrimaryBootID,
			CandidateBootID: tbl.Nodes["n4"].BootID,
			NodeID:          "n4",
		})
		require.NoError(t, err)
	}

	// Mark n1 as draining.
	_, err = coord.Propose(ctx, Command{
		Type:   CmdSetNodeDegraded,
		NodeID: "n1",
		Drain:  new(true),
	})
	require.NoError(t, err)

	var (
		xferMu   sync.Mutex
		xferHits []string
	)
	ctrl := NewController(coord, ControllerConfig{
		Clock:                         clk,
		CorrelatedAZBrownoutThreshold: 100,
		TransferPrimaryFunc: func(_ context.Context, _ string, _ uint32, to string, _ uint64) error {
			xferMu.Lock()
			xferHits = append(xferHits, to)
			xferMu.Unlock()
			return nil
		},
	})

	publish := func(latencies map[string]uint64, acks map[string]uint64) {
		cur := coord.Table()
		curSh := cur.Shards[sid]
		for _, n := range nodes {
			role := "follower"
			var fAcks map[string]uint64
			if curSh.Primary == n.ID {
				role = "primary"
				fAcks = acks
			}
			_, rErr := coord.Report(ctx, NodeReport{
				NodeID: n.ID,
				BootID: n.BootID,
				Shards: map[uint32]ShardReport{
					sid: {
						ShardID:          sid,
						Epoch:            curSh.Epoch,
						Term:             curSh.Term,
						LastTerm:         curSh.Term,
						DurableLSN:       20,
						AppliedLSN:       20,
						CommittedLSN:     20,
						Role:             role,
						Open:             curSh.Primary == n.ID,
						LocalApplyP99US:  latencies[n.ID],
						FollowerAckP99US: fAcks,
					},
				},
			})
			require.NoError(t, rErr)
		}
	}

	// Case 1: n2 is slow (35ms >= 25ms), n3 is healthy (1ms), n4 is healthy (5ms).
	// Urgent drain must pick healthy n3 over alphabetically earlier slow n2.
	publish(
		map[string]uint64{"n1": 500, "n2": 35_000, "n3": 1_000, "n4": 5_000},
		map[string]uint64{"n2": 35_000, "n3": 1_000, "n4": 5_000},
	)
	curTbl := coord.Table()
	curSh := curTbl.Shards[sid]
	reports := coord.LatestReports()
	now := clk.MonoNow()

	require.Equal(t, "n3", ctrl.activeReplacementTarget(curTbl, curSh, "n1", reports, now),
		"activeReplacementTarget must pick healthy n3 over alphabetically earlier slow n2")
	_, okSlowN2 := ctrl.PlanMoveShard(curTbl, sid, "n1", "n2")
	require.False(t, okSlowN2,
		"PlanMoveShard must reject slow n2 during urgent drain when healthy eligible peer n3 exists")
	cmdN3, okFastN3 := ctrl.PlanMoveShard(curTbl, sid, "n1", "n3")
	require.True(t, okFastN3)
	require.Equal(t, CmdTransferPrimary, cmdN3.Type)
	require.Equal(t, "n3", cmdN3.ToNode)

	require.NoError(t, ctrl.Step(ctx))
	xferMu.Lock()
	require.Equal(t, []string{"n3"}, xferHits, "controller drain Step must transfer primary to healthy n3")
	xferHits = nil
	xferMu.Unlock()

	// Case 2: All remaining peers are moderately slow in [25ms, 50ms).
	// Urgent drain must NOT deadlock: activeReplacementTarget picks lowest-latency
	// peer (n3 at 30ms) and PlanMoveShard allows the urgent leadership handoff.
	publish(
		map[string]uint64{"n1": 500, "n2": 40_000, "n3": 30_000, "n4": 35_000},
		map[string]uint64{"n2": 40_000, "n3": 30_000, "n4": 35_000},
	)
	reports = coord.LatestReports()
	now = clk.MonoNow()

	require.Equal(t, "n3", ctrl.activeReplacementTarget(curTbl, curSh, "n1", reports, now),
		"activeReplacementTarget must fall back to lowest-latency eligible peer n3 under load spike")
	cmdUrgent, okUrgent := ctrl.PlanMoveShard(curTbl, sid, "n1", "n3")
	require.True(t, okUrgent, "urgent drain must not deadlock when all eligible peers are moderately slow")
	require.Equal(t, CmdTransferPrimary, cmdUrgent.Type)
	require.Equal(t, "n3", cmdUrgent.ToNode)

	require.NoError(t, ctrl.Step(ctx))
	xferMu.Lock()
	require.Equal(t, []string{"n3"}, xferHits, "controller urgent drain must complete under moderate load spike")
	xferMu.Unlock()

	// Contrast: a voluntary move (n1 NOT Drain/Degraded/Removed) must still reject
	// moderately slow peers under the same load spike.
	tbl, err = coord.Propose(ctx, Command{
		Type:   CmdSetNodeDegraded,
		NodeID: "n1",
		Drain:  new(false),
	})
	require.NoError(t, err)
	_, okVoluntary := ctrl.PlanMoveShard(tbl, sid, "n1", "n3")
	require.False(t, okVoluntary,
		"voluntary PlanMoveShard Step 3 must still enforce strict < healthyLimit")

	// a voluntary move to a slow n3 moves the primary to the healthy n4.
	// without it the shard stays at RF+1 while n3 is slow, and every other
	// voluntary move of the shard kind waits for it.
	publish(
		map[string]uint64{"n1": 500, "n2": 40_000, "n3": 30_000, "n4": 1_000},
		map[string]uint64{"n2": 40_000, "n3": 30_000, "n4": 1_000},
	)
	cmdPeer, okPeer := ctrl.PlanMoveShard(coord.Table(), sid, "n1", "n3")
	require.True(t, okPeer, "a voluntary move to a slow target must move the primary to a healthy peer")
	require.Equal(t, CmdTransferPrimary, cmdPeer.Type)
	require.Equal(t, "n4", cmdPeer.ToNode)
	require.Equal(t, coord.Table().Nodes["n4"].BootID, cmdPeer.CandidateBootID)

	// a stuck follower cannot take the primary or be a move target.
	cur := coord.Table()
	curSh = cur.Shards[sid]
	_, rErr := coord.Report(ctx, NodeReport{
		NodeID: "n4",
		BootID: cur.Nodes["n4"].BootID,
		Shards: map[uint32]ShardReport{
			sid: {
				ShardID:         sid,
				Epoch:           curSh.Epoch,
				Term:            curSh.Term,
				LastTerm:        curSh.Term,
				DurableLSN:      20,
				AppliedLSN:      20,
				CommittedLSN:    20,
				Role:            "follower",
				LocalApplyP99US: 1_000,
				Stuck:           true,
			},
		},
	})
	require.NoError(t, rErr)
	reports = coord.LatestReports()
	now = clk.MonoNow()
	_, okStuck := ctrl.PlanMoveShard(cur, sid, "n1", "n4")
	require.False(t, okStuck, "PlanMoveShard must not transfer the primary to a stuck follower")
	_, okStuckPeer := ctrl.PlanMoveShard(cur, sid, "n1", "n3")
	require.False(t, okStuckPeer, "a voluntary move must not move the primary to a stuck peer")
	require.Equal(t, "", ctrl.pickHealthyFollowerForTransfer(cur, curSh, reports, now),
		"a stuck follower must not take the primary")
	require.NotEqual(t, "n4", ctrl.activeReplacementTarget(cur, curSh, "n1", reports, now),
		"a stuck follower must not be a replacement target")
}

type catchupLatencyStubStore struct {
	*engine.Engine
	clk        *sim.SimClock
	applyDelay time.Duration
}

func (s *catchupLatencyStubStore) ApplyReplicatedWithCommit(_ []wal.Record, _ uint64) error {
	s.clk.Advance(s.applyDelay)
	return nil
}

// TestLatencyBulkCatchupBatchThroughputNormalized verifies that
// applyCatchupBatchWithDrain normalizes batch duration by the byte-throughput
// allowance (batchBytes * 1_000_000 / SlowFollowerFloorBytesPerSec), so:
//   - An 8 MiB (1024 x 8 KiB) catchup batch on a healthy disk (~80ms, >64 MiB/s)
//     does NOT falsely spike LocalApplyP99US >= 25ms.
//   - A genuinely slow disk applying the same 8 MiB batch (~200ms, <64 MiB/s)
//     DOES register LocalApplyP99US >= 25ms.
//   - A slow disk applying a tiny single-record batch (~40ms) DOES register
//     LocalApplyP99US >= 25ms.
func TestLatencyBulkCatchupBatchThroughputNormalized(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_764_500_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9401))
	coldFS := sim.NewSimFS(sim.NewRand(9402))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = wc.Close() })

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxOverflowBytes(32<<20),
		engine.WithMaxRuns(1024),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithSharedWAL(wc),
		engine.WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = eng.Close() })

	stub := &catchupLatencyStubStore{Engine: eng, clk: clk}
	rep, err := NewReplica(ReplicaConfig{
		ShardID:  1,
		Kind:     ShardKindRun,
		NodeID:   "f1",
		BootID:   "bf1",
		Clock:    clk,
		Store:    stub,
		WALCoord: wc,
	})
	require.NoError(t, err)
	t.Cleanup(rep.Stop)

	// Build an 8 MiB catchup batch (1024 records x 8 KiB payload) with valid
	// chained non-zero PrefixHashes.
	const numRecs = 1024
	const payloadSize = 8 << 10
	bulkBatch := make([]wal.Record, numRecs)
	payload := make([]byte, payloadSize)
	var prevHash uint64
	for i := range bulkBatch {
		lsn := uint64(i + 1)
		prevHash = wal.NextPrefixHash(prevHash, 1, lsn, wal.RecSaveStep, payload)
		bulkBatch[i] = wal.Record{
			Type:       wal.RecSaveStep,
			ShardID:    1,
			Term:       1,
			LSN:        lsn,
			PrefixHash: prevHash,
			Payload:    payload,
		}
	}

	// 1. Healthy disk: 8 MiB applied in 80ms (~100 MiB/s > 64 MiB/s floor) ->
	// allowance is ~125ms, so normalized latency is 0 (< 25ms).
	stub.applyDelay = 80 * time.Millisecond
	require.NoError(t, rep.applyCatchupBatchWithDrain(ctx, bulkBatch, numRecs, nil))
	_, _, _, _, p99HealthyBulk, _ := rep.follower.ReportStats()
	require.Less(t, p99HealthyBulk, uint64(25_000),
		"healthy 8 MiB bulk catchup batch must NOT falsely spike LocalApplyP99US >= 25ms")

	// 2. Slow disk on 8 MiB batch: 200ms (~40 MiB/s < 64 MiB/s floor) ->
	// 200ms - ~125ms allowance ≈ 75ms (>= 25ms).
	clk.Advance(defaultLatencyWindowDuration + time.Second)
	// two slow batches, because one sample does not count as slow.
	stub.applyDelay = 200 * time.Millisecond
	require.NoError(t, rep.applyCatchupBatchWithDrain(ctx, bulkBatch, numRecs, nil))
	require.NoError(t, rep.applyCatchupBatchWithDrain(ctx, bulkBatch, numRecs, nil))
	_, _, _, _, p99SlowBulk, _ := rep.follower.ReportStats()
	require.GreaterOrEqual(t, p99SlowBulk, uint64(60_000),
		"slow-disk 8 MiB catchup batch must register high effective apply latency")

	// 3. Slow disk on small 1-record batch: 40ms with negligible size allowance -> ~40ms.
	clk.Advance(defaultLatencyWindowDuration + time.Second)
	smallPayload := make([]byte, 128)
	smallHash := wal.NextPrefixHash(prevHash, 1, numRecs+1, wal.RecSaveStep, smallPayload)
	smallBatch := []wal.Record{{
		Type:       wal.RecSaveStep,
		ShardID:    1,
		Term:       1,
		LSN:        numRecs + 1,
		PrefixHash: smallHash,
		Payload:    smallPayload,
	}}
	stub.applyDelay = 40 * time.Millisecond
	require.NoError(t, rep.applyCatchupBatchWithDrain(ctx, smallBatch, numRecs+1, nil))
	require.NoError(t, rep.applyCatchupBatchWithDrain(ctx, smallBatch, numRecs+1, nil))
	_, _, _, _, p99SlowSmall, _ := rep.follower.ReportStats()
	require.GreaterOrEqual(t, p99SlowSmall, uint64(35_000),
		"slow-disk small catchup batch must register high apply latency")
}

// TestLatencyPrimaryBrownoutFallbackAndRoleTermGuard checks that
// pickHealthyFollowerForTransfer returns no target when the primary reports a
// FollowerAckP99US at or above the healthy limit for every follower, also
// when the followers report a low apply latency.  a slow follower must not
// take the primary.  FollowerAckP99US from a report with a role other than
// primary or with an old term is ignored.
func TestLatencyPrimaryBrownoutFallbackAndRoleTermGuard(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_765_000_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := []NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
	}
	tbl, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		Nodes:        nodes,
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sh := tbl.Shards[sid]
	tbl, err = coord.Propose(ctx, Command{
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
	sh = tbl.Shards[sid]
	if sh.Primary != "n1" {
		tbl, err = coord.Propose(ctx, Command{
			Type:            CmdTransferPrimary,
			ShardID:         sid,
			ExpectedEpoch:   sh.Epoch,
			ExpectedTerm:    sh.Term,
			ProposerNodeID:  sh.Primary,
			ProposerBootID:  sh.PrimaryBootID,
			FromNode:        sh.Primary,
			ToNode:          "n1",
			CandidateBootID: tbl.Nodes["n1"].BootID,
		})
		require.NoError(t, err)
		sh = tbl.Shards[sid]
		tbl, err = coord.Propose(ctx, Command{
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
	// Ensure shard.Term >= 2 so we can test a stale-term (sh.Term - 1) report.
	sh = tbl.Shards[sid]
	if sh.Term < 2 {
		tbl, err = coord.Propose(ctx, Command{
			Type:            CmdTransferPrimary,
			ShardID:         sid,
			ExpectedEpoch:   sh.Epoch,
			ExpectedTerm:    sh.Term,
			ProposerNodeID:  "n1",
			ProposerBootID:  sh.PrimaryBootID,
			FromNode:        "n1",
			ToNode:          "n2",
			CandidateBootID: tbl.Nodes["n2"].BootID,
		})
		require.NoError(t, err)
		sh = tbl.Shards[sid]
		tbl, err = coord.Propose(ctx, Command{
			Type:           CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         "n2",
			ProposerNodeID: "n2",
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
		sh = tbl.Shards[sid]
		tbl, err = coord.Propose(ctx, Command{
			Type:            CmdTransferPrimary,
			ShardID:         sid,
			ExpectedEpoch:   sh.Epoch,
			ExpectedTerm:    sh.Term,
			ProposerNodeID:  "n2",
			ProposerBootID:  sh.PrimaryBootID,
			FromNode:        "n2",
			ToNode:          "n1",
			CandidateBootID: tbl.Nodes["n1"].BootID,
		})
		require.NoError(t, err)
		sh = tbl.Shards[sid]
		tbl, err = coord.Propose(ctx, Command{
			Type:           CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         "n1",
			ProposerNodeID: "n1",
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
	}

	ctrl := NewController(coord, ControllerConfig{Clock: clk})
	sh = tbl.Shards[sid]

	reportAll := func(primaryRole string, primaryTerm uint64, n2Self, n3Self uint64, acks map[string]uint64) {
		for _, n := range nodes {
			sr := ShardReport{
				ShardID:      sid,
				Epoch:        sh.Epoch,
				Term:         sh.Term,
				LastTerm:     sh.Term,
				DurableLSN:   10,
				AppliedLSN:   10,
				CommittedLSN: 10,
				Role:         "follower",
			}
			switch n.ID {
			case "n1":
				sr.Role = primaryRole
				sr.Term = primaryTerm
				sr.Open = primaryRole == "primary"
				sr.LocalApplyP99US = 80_000
				sr.FollowerAckP99US = acks
			case "n2":
				sr.LocalApplyP99US = n2Self
			case "n3":
				sr.LocalApplyP99US = n3Self
			}
			_, rErr := coord.Report(ctx, NodeReport{
				NodeID: n.ID,
				BootID: n.BootID,
				Shards: map[uint32]ShardReport{sid: sr},
			})
			require.NoError(t, rErr)
		}
	}

	// 1. the followers report less than 1ms, and the primary reports a
	// FollowerAckP99US of 50ms or more for each.  no follower is healthy.
	reportAll("primary", sh.Term, 800, 400, map[string]uint64{"n2": 60_000, "n3": 55_000})
	require.Equal(t, "", ctrl.pickHealthyFollowerForTransfer(tbl, sh, coord.LatestReports(), clk.MonoNow()),
		"a follower with a slow ack latency must not take the primary")

	// 2. n2 also reports a high apply latency.
	reportAll("primary", sh.Term, 60_000, 400, map[string]uint64{"n2": 60_000, "n3": 55_000})
	require.Equal(t, "", ctrl.pickHealthyFollowerForTransfer(tbl, sh, coord.LatestReports(), clk.MonoNow()),
		"a follower with a slow apply latency must not take the primary")

	// 3. Stale role ("follower") on primary report: FollowerAckP99US must be ignored.
	reportAll("follower", sh.Term, 200, 900, map[string]uint64{"n2": 80_000, "n3": 100})
	_, okStaleRole := ctrl.isHealthyFollowerForTransfer(tbl, sh, "n2", coord.LatestReports(), clk.MonoNow())
	require.True(t, okStaleRole, "FollowerAckP99US from non-primary role report must be ignored")
	require.Equal(t, "n2", ctrl.pickHealthyFollowerForTransfer(tbl, sh, coord.LatestReports(), clk.MonoNow()),
		"pickHealthyFollowerForTransfer must ignore FollowerAckP99US from non-primary role")

	// 4. Stale term (sh.Term - 1) on primary report: FollowerAckP99US must be ignored.
	reportAll("primary", sh.Term-1, 200, 900, map[string]uint64{"n2": 80_000, "n3": 100})
	_, okStaleTerm := ctrl.isHealthyFollowerForTransfer(tbl, sh, "n2", coord.LatestReports(), clk.MonoNow())
	require.True(t, okStaleTerm, "FollowerAckP99US from stale term report must be ignored")
	require.Equal(t, "n2", ctrl.pickHealthyFollowerForTransfer(tbl, sh, coord.LatestReports(), clk.MonoNow()),
		"pickHealthyFollowerForTransfer must ignore FollowerAckP99US from stale term")
}

// TestDegradedHandleBeginExpandSuppressesDrainAndRemovedPeers verifies that
// Replica.handleBeginExpand suppresses CmdBeginExpand proposals and
// Controller.CanExpandInSync returns false for Drain and Removed peers.
func TestDegradedHandleBeginExpandSuppressesDrainAndRemovedPeers(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_765_500_000, 0))
	mt := NewMemTransport(clk)
	baseCoord := NewMemCoordinator(clk)
	defer func() { _ = baseCoord.Close() }()
	wrappedCoord := &nonLeaderCoordWrapper{MemCoordinator: baseCoord}

	nodes := []NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
	}
	tbl, err := baseCoord.Propose(ctx, Command{
		Type:         CmdInit,
		Nodes:        nodes,
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sh := tbl.Shards[sid]
	primaryID := sh.Primary
	var followerIDs []string
	for _, id := range sh.Replicas {
		if id != primaryID {
			followerIDs = append(followerIDs, id)
		}
	}
	slices.Sort(followerIDs)
	targetID := followerIDs[0]

	ctrl := NewController(baseCoord, ControllerConfig{Clock: clk})

	replicas := make(map[string]*Replica, len(nodes))
	for idx, n := range nodes {
		walFS := sim.NewSimFS(sim.NewRand(uint64(9500 + idx)))
		coldFS := sim.NewSimFS(sim.NewRand(uint64(9600 + idx)))
		w, wErr := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, wErr)
		wc := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = wc.Close() })

		reclaimer := NewDeferredReclaimer()
		eng, eErr := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(sid),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxOverflowBytes(32<<20),
			engine.WithMaxRuns(1024),
			engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
			engine.WithSharedWAL(wc),
			engine.WithReclaimHookWithLSN(reclaimer.Hook),
			engine.WithCommitTracking(true),
			engine.WithStartFenced(true),
			engine.WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, eErr)
		t.Cleanup(func() { _ = eng.Close() })

		var useCoord Coordinator = baseCoord
		if n.ID == primaryID {
			useCoord = wrappedCoord
		}
		rep, rErr := NewReplica(ReplicaConfig{
			ShardID:           sid,
			Kind:              ShardKindRun,
			NodeID:            n.ID,
			BootID:            n.BootID,
			SelfAddr:          n.Addr,
			Clock:             clk,
			Engine:            eng,
			DeferredReclaimer: reclaimer,
			WALCoord:          wc,
			Transport:         mt.Client(n.Addr),
			Coordinator:       useCoord,
			Controller:        ctrl,
		})
		require.NoError(t, rErr)
		t.Cleanup(rep.Stop)
		mt.Register(n.Addr, rep.HandleRPC)
		replicas[n.ID] = rep
	}

	for _, id := range append(slices.Clone(followerIDs), primaryID) {
		require.NoError(t, replicas[id].ApplyTable(ctx, tbl))
	}
	sent := replicas[primaryID].OnReportSent()
	replicas[primaryID].OnReportAck(sent, 30*time.Second, clk.NowMS())
	require.Eventually(t, func() bool {
		cur, ok := baseCoord.Table().Shard(sid)
		return ok && cur.MinCommittedTerm == cur.Term && replicas[primaryID].IsOpen()
	}, 3*time.Second, 5*time.Millisecond)

	// Publish live reports so CanExpandInSync liveness checks pass.
	for _, n := range nodes {
		_, rErr := baseCoord.Report(ctx, NodeReport{
			NodeID: n.ID,
			BootID: n.BootID,
			Shards: map[uint32]ShardReport{sid: replicas[n.ID].BuildReport()},
		})
		require.NoError(t, rErr)
	}

	// Shrink targetID out of InSync.
	curSh := baseCoord.Table().Shards[sid]
	tbl, err = baseCoord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        sid,
		ExpectedEpoch:  curSh.Epoch,
		ExpectedTerm:   curSh.Term,
		ProposerNodeID: primaryID,
		ProposerBootID: curSh.PrimaryBootID,
		NodeID:         targetID,
	})
	require.NoError(t, err)
	targetBoot := tbl.Nodes[targetID].BootID

	// 1. Drain peer: CanExpandInSync must be false and handleBeginExpand must suppress proposals.
	tbl, err = baseCoord.Propose(ctx, Command{
		Type:   CmdSetNodeDegraded,
		NodeID: targetID,
		Drain:  new(true),
	})
	require.NoError(t, err)
	for _, n := range nodes {
		require.NoError(t, replicas[n.ID].ApplyTable(ctx, tbl))
	}
	require.False(t, ctrl.CanExpandInSync(targetID, sid, clk.MonoNow()),
		"CanExpandInSync must return false for draining peer")
	wrappedCoord.beginExpandProposals.Store(0)
	for range 5 {
		replicas[primaryID].handleBeginExpand(curSh.Term, targetID, targetBoot)
	}
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int64(0), wrappedCoord.beginExpandProposals.Load(),
		"handleBeginExpand must suppress CmdBeginExpand proposals for Drain peers")

	// Clear Drain and verify CanExpandInSync becomes true again.
	_, err = baseCoord.Propose(ctx, Command{
		Type:   CmdSetNodeDegraded,
		NodeID: targetID,
		Drain:  new(false),
	})
	require.NoError(t, err)
	require.True(t, ctrl.CanExpandInSync(targetID, sid, clk.MonoNow()),
		"CanExpandInSync must return true after Drain is cleared on healthy live peer")

	// 2. Removed peer: CanExpandInSync must be false and handleBeginExpand must suppress proposals.
	tbl, err = baseCoord.Propose(ctx, Command{
		Type:   CmdRemoveNode,
		NodeID: targetID,
		Force:  true,
	})
	require.NoError(t, err)
	for _, n := range nodes {
		require.NoError(t, replicas[n.ID].ApplyTable(ctx, tbl))
	}
	require.False(t, ctrl.CanExpandInSync(targetID, sid, clk.MonoNow()),
		"CanExpandInSync must return false for removed peer")
	wrappedCoord.beginExpandProposals.Store(0)
	for range 5 {
		replicas[primaryID].handleBeginExpand(curSh.Term, targetID, targetBoot)
	}
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int64(0), wrappedCoord.beginExpandProposals.Load(),
		"handleBeginExpand must suppress CmdBeginExpand proposals for Removed peers")
}

// TestNonLeaderPrimaryExpandAntiFlapAndAbort verifies that expansion anti-flap
// cooldown and latency hysteresis are enforced on the Raft leader even when the
// shard primary runs on a different (non-leader) node forwarding proposals over
// MsgProposeReq, and that an Expanding peer whose CmdExpandInSync is rejected
// by the leader controller is aborted cleanly via CmdAbortExpand instead of
// remaining wedged in Expanding.
func TestNonLeaderPrimaryExpandAntiFlapAndAbort(t *testing.T) {
	ctx := context.Background()

	buildNonLeaderPrimaryHarness := func(t *testing.T, baseSeed uint64) (
		clk *sim.SimClock,
		mt *MemTransport,
		baseCoord *MemCoordinator,
		remoteCoord *RemoteCoordinator,
		ctrl *Controller,
		leaderNode *Node,
		replicas map[string]*Replica,
		engines map[string]*engine.Engine,
		nodes []NodeRow,
		sid uint32,
		primaryID, leaderID, shrunkID string,
		blockedBeginExpand *atomic.Int64,
		blockedExpandInSync *atomic.Int64,
		committedAbortExpand *atomic.Int64,
		publishReports func(),
	) {
		t.Helper()
		clk = sim.NewSimClock(time.Unix(1_766_000_000, 0))
		mt = NewMemTransport(clk)
		nodes = []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
		}

		baseCoord = NewMemCoordinator(clk)
		t.Cleanup(func() { _ = baseCoord.Close() })

		tbl, err := baseCoord.Propose(ctx, Command{
			Type:         CmdInit,
			Nodes:        nodes,
			RF:           3,
			NumRunShards: 1,
		})
		require.NoError(t, err)
		sid = tbl.RunShardIDs[0]
		sh := tbl.Shards[sid]
		primaryID = sh.Primary
		var followerIDs []string
		for _, id := range sh.Replicas {
			if id != primaryID {
				followerIDs = append(followerIDs, id)
			}
		}
		slices.Sort(followerIDs)
		shrunkID = followerIDs[0]
		leaderID = followerIDs[1]
		leaderAddr := tbl.Nodes[leaderID].Addr

		ctrl = NewController(baseCoord, ControllerConfig{
			Clock:                         clk,
			AntiFlapCooldown:              4 * time.Second,
			AntiFlapHealthyLatencyUS:      10_000,
			AntiFlapMaxShrinks:            5,
			CorrelatedAZBrownoutThreshold: 100,
		})
		leaderNode = &Node{
			coord: baseCoord,
			clock: clk,
			cfg: NodeConfig{
				NodeID:     leaderID,
				Addr:       leaderAddr,
				Controller: ctrl,
			},
		}

		remoteCoord, err = NewRemoteCoordinator(RemoteCoordinatorConfig{
			Transport: mt.Client(tbl.Nodes[primaryID].Addr),
			Seeds:     []string{leaderAddr},
			Clock:     clk,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = remoteCoord.Close() })
		remoteCoord.storeTableIfNewer(tbl)

		// Empty non-leader controller on the primary node mirrors real voter
		// nodes where only the Raft leader holds live shrink/cooldown state.
		nonLeaderCtrl := NewController(remoteCoord, ControllerConfig{Clock: clk})

		blockedBeginExpand = &atomic.Int64{}
		blockedExpandInSync = &atomic.Int64{}
		committedAbortExpand = &atomic.Int64{}

		replicas = make(map[string]*Replica, len(nodes))
		engines = make(map[string]*engine.Engine, len(nodes))
		for idx, n := range nodes {
			walFS := sim.NewSimFS(sim.NewRand(baseSeed + uint64(idx)))
			walFS.SetClock(clk)
			coldFS := sim.NewSimFS(sim.NewRand(baseSeed + 100 + uint64(idx)))
			w, wErr := wal.Open(walFS,
				wal.WithClock(clk),
				wal.WithPerShardLSN(true),
				wal.WithSegmentBytes(64<<10),
			)
			require.NoError(t, wErr)
			wc := wal.NewNodeWALCoordinator(w, clk)
			t.Cleanup(func() { _ = wc.Close() })

			reclaimer := NewDeferredReclaimer()
			eng, eErr := engine.New(
				engine.WithClock(clk),
				engine.WithShardID(sid),
				engine.WithArenaBytes(4<<20),
				engine.WithMaxOverflowBytes(32<<20),
				engine.WithMaxRuns(1024),
				engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
				engine.WithSharedWAL(wc),
				engine.WithReclaimHookWithLSN(reclaimer.Hook),
				engine.WithCommitTracking(true),
				engine.WithStartFenced(true),
				engine.WithKeyTTL(24*time.Hour),
			)
			require.NoError(t, eErr)
			t.Cleanup(func() { _ = eng.Close() })

			repCfg := ReplicaConfig{
				ShardID:           sid,
				Kind:              ShardKindRun,
				NodeID:            n.ID,
				BootID:            n.BootID,
				SelfAddr:          n.Addr,
				Clock:             clk,
				Engine:            eng,
				DeferredReclaimer: reclaimer,
				WALCoord:          wc,
				Transport:         mt.Client(n.Addr),
				Coordinator:       baseCoord,
				Controller:        ctrl,
			}
			if n.ID == primaryID {
				// Shard primary is NOT the Raft leader: forward all proposals via
				// RemoteCoordinator -> MsgProposeReq -> leaderNode.handleCoordinatorRPC.
				repCfg.Coordinator = remoteCoord
				repCfg.Controller = nonLeaderCtrl
				repCfg.ProposeFunc = func(pCtx context.Context, cmd Command) (*Table, error) {
					resTbl, pErr := remoteCoord.Propose(pCtx, cmd)
					switch cmd.Type {
					case CmdBeginExpand:
						if errors.Is(pErr, ErrCircuitBreakerOpen) {
							blockedBeginExpand.Add(1)
						}
					case CmdExpandInSync:
						if errors.Is(pErr, ErrCircuitBreakerOpen) {
							blockedExpandInSync.Add(1)
						}
					case CmdAbortExpand:
						if pErr == nil {
							committedAbortExpand.Add(1)
						}
					}
					return resTbl, pErr
				}
			}

			rep, rErr := NewReplica(repCfg)
			require.NoError(t, rErr)
			t.Cleanup(rep.Stop)

			replicas[n.ID] = rep
			engines[n.ID] = eng
			if n.ID == leaderID {
				repRef := rep
				mt.Register(n.Addr, func(rCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
					switch msgID {
					case MsgProposeReq, MsgReportReq, MsgGetTableReq, MsgWatchTableReq, MsgLeaderTimeoutShrinkReq:
						return leaderNode.handleCoordinatorRPC(rCtx, msgID, payload)
					default:
						return repRef.HandleRPC(rCtx, msgID, payload)
					}
				})
			} else {
				mt.Register(n.Addr, rep.HandleRPC)
			}
		}

		for _, id := range append(slices.Clone(followerIDs), primaryID) {
			require.NoError(t, replicas[id].ApplyTable(ctx, tbl))
		}
		grantLease := func() {
			sent := replicas[primaryID].OnReportSent()
			replicas[primaryID].OnReportAck(sent, 30*time.Second, clk.NowMS())
		}
		grantLease()

		require.Eventually(t, func() bool {
			cur, ok := baseCoord.Table().Shard(sid)
			return ok && cur.MinCommittedTerm == cur.Term && replicas[primaryID].IsOpen()
		}, 3*time.Second, 5*time.Millisecond)
		remoteCoord.storeTableIfNewer(baseCoord.Table())

		publishReports = func() {
			for _, n := range nodes {
				_, rErr := baseCoord.Report(ctx, NodeReport{
					NodeID: n.ID,
					BootID: n.BootID,
					Shards: map[uint32]ShardReport{sid: replicas[n.ID].BuildReport()},
				})
				require.NoError(t, rErr)
			}
			grantLease()
		}
		return
	}

	t.Run("AntiFlapCooldownAndLatencyHysteresisEnforcedByLeader", func(t *testing.T) {
		clk, _, baseCoord, remoteCoord, ctrl, _, replicas, engines, nodes, sid, primaryID, leaderID, shrunkID,
			blockedBeginExpand, _, _, publishReports := buildNonLeaderPrimaryHarness(t, 9700)

		// Also verify that a non-leader node receiving MsgProposeReq returns
		// *NotLeaderError rather than mistaking its empty controller state for
		// cooldown rejection.
		nonLeaderCoord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:      clk,
			LeaderID:   leaderID,
			LeaderAddr: baseCoord.Table().Nodes[leaderID].Addr,
		})
		t.Cleanup(func() { _ = nonLeaderCoord.Close() })
		nonLeaderCoord.SetLeader(false)
		nonLeaderNode := &Node{
			coord: nonLeaderCoord,
			clock: clk,
			cfg: NodeConfig{
				NodeID:     primaryID,
				Controller: NewController(nonLeaderCoord, ControllerConfig{Clock: clk}),
			},
		}
		curSh := baseCoord.Table().Shards[sid]
		reqBytes, err := EncodeProposeReq(Command{
			Type:            CmdBeginExpand,
			ShardID:         sid,
			ExpectedEpoch:   curSh.Epoch,
			ExpectedTerm:    curSh.Term,
			ProposerNodeID:  primaryID,
			ProposerBootID:  curSh.PrimaryBootID,
			CandidateBootID: baseCoord.Table().Nodes[shrunkID].BootID,
			NodeID:          shrunkID,
		})
		require.NoError(t, err)
		respID, respBytes, err := nonLeaderNode.handleCoordinatorRPC(ctx, MsgProposeReq, reqBytes)
		require.NoError(t, err)
		require.Equal(t, MsgProposeResp, respID)
		_, decErr := DecodeProposeResp(respBytes)
		var nle *NotLeaderError
		require.ErrorAs(t, decErr, &nle, "non-leader handleCoordinatorRPC must return NotLeaderError, not ErrCircuitBreakerOpen")
		require.False(t, errors.Is(decErr, ErrCircuitBreakerOpen))
		require.Equal(t, baseCoord.Table().Nodes[leaderID].Addr, nle.LeaderAddr)

		// Seed an initial write on the non-leader primary.
		_, err = engines[primaryID].CreateRecord(ctx, makeLatencyTestCreateReq(601, "non-leader-seed"))
		require.NoError(t, err)

		// Record high follower latency on shrunkID (two samples so P99 >= 80ms),
		// shrink it out of InSync, and record the slow shrink on the leader controller.
		replicas[shrunkID].follower.RecordApplyLatency(clk.MonoNow(), 80_000)
		replicas[shrunkID].follower.RecordApplyLatency(clk.MonoNow(), 80_000)
		curSh = baseCoord.Table().Shards[sid]
		tbl, err := baseCoord.Propose(ctx, Command{
			Type:           CmdShrinkInSync,
			ShardID:        sid,
			ExpectedEpoch:  curSh.Epoch,
			ExpectedTerm:   curSh.Term,
			ProposerNodeID: primaryID,
			ProposerBootID: curSh.PrimaryBootID,
			NodeID:         shrunkID,
		})
		require.NoError(t, err)
		ctrl.RecordSlowShrink(shrunkID, sid, clk.MonoNow())
		publishReports()
		remoteCoord.storeTableIfNewer(tbl)
		for _, n := range nodes {
			require.NoError(t, replicas[n.ID].ApplyTable(ctx, tbl))
		}

		// Run real catchup so the non-leader primary registers shrunkID as expanding
		// and actively attempts CmdBeginExpand via MsgProposeReq.
		primaryAddr := tbl.Nodes[primaryID].Addr
		require.NoError(t, replicas[shrunkID].RunCatchup(ctx, primaryAddr, sim.NewSimFS(sim.NewRand(9791))))

		// Phase 1: Inside AntiFlapCooldown (0s..3s < 4s).
		// Leader must reject CmdBeginExpand with ErrCircuitBreakerOpen and keep
		// shrunkID out of both Expanding and InSync.
		for range 6 {
			clk.Advance(500 * time.Millisecond)
			publishReports()
			curTbl := baseCoord.Table()
			remoteCoord.storeTableIfNewer(curTbl)
			for _, n := range nodes {
				_ = replicas[n.ID].ApplyTable(ctx, curTbl)
			}
			time.Sleep(10 * time.Millisecond)
		}
		require.GreaterOrEqual(t, blockedBeginExpand.Load(), int64(1),
			"non-leader primary CmdBeginExpand must reach leader and be rejected with ErrCircuitBreakerOpen during cooldown")
		shDuringCooldown := baseCoord.Table().Shards[sid]
		require.NotContains(t, shDuringCooldown.Expanding, shrunkID,
			"shrunk follower must stay out of Expanding during AntiFlapCooldown")
		require.NotContains(t, shDuringCooldown.InSync, shrunkID,
			"shrunk follower must stay out of InSync during AntiFlapCooldown")

		// Phase 2: Past AntiFlapCooldown (5s > 4s), but STILL inside 10s latency
		// window so shrunkID reports LocalApplyP99US >= AntiFlapHealthyLatencyUS (10ms).
		blockedBeforeHysteresis := blockedBeginExpand.Load()
		clk.Advance(2 * time.Second) // total elapsed: 5s
		publishReports()
		require.GreaterOrEqual(t, replicas[shrunkID].BuildReport().LocalApplyP99US, uint64(80_000))
		require.False(t, ctrl.CanExpandInSync(shrunkID, sid, clk.MonoNow()))
		for range 4 {
			clk.Advance(500 * time.Millisecond)
			publishReports()
			curTbl := baseCoord.Table()
			remoteCoord.storeTableIfNewer(curTbl)
			for _, n := range nodes {
				_ = replicas[n.ID].ApplyTable(ctx, curTbl)
			}
			time.Sleep(10 * time.Millisecond)
		}
		require.Greater(t, blockedBeginExpand.Load(), blockedBeforeHysteresis,
			"leader must continue rejecting CmdBeginExpand while LocalApplyP99US >= AntiFlapHealthyLatencyUS")
		require.Empty(t, replicas[primaryID].LastProposalErr(),
			"expected anti-flap cooldown/hysteresis gate must not pollute LastProposalErr or spam WARN logs")
		shDuringHighLat := baseCoord.Table().Shards[sid]
		require.NotContains(t, shDuringHighLat.Expanding, shrunkID,
			"shrunk follower must stay out of Expanding while high latency persists")
		require.NotContains(t, shDuringHighLat.InSync, shrunkID,
			"shrunk follower must stay out of InSync while high latency persists")

		// Phase 3: Advance past the latency window so shrunkID reports healthy
		// latency (< 10ms). Non-leader primary must expand shrunkID through
		// CmdBeginExpand -> CmdExpandInSync back into full InSync.
		clk.Advance(defaultLatencyWindowDuration)
		publishReports()
		require.Less(t, replicas[shrunkID].BuildReport().LocalApplyP99US, uint64(10_000))
		require.True(t, ctrl.CanExpandInSync(shrunkID, sid, clk.MonoNow()))

		rejoined := false
		for range 40 {
			clk.Advance(250 * time.Millisecond)
			publishReports()
			curTbl := baseCoord.Table()
			remoteCoord.storeTableIfNewer(curTbl)
			for _, n := range nodes {
				_ = replicas[n.ID].ApplyTable(ctx, curTbl)
			}
			if curSh, ok := curTbl.Shard(sid); ok &&
				len(curSh.InSync) == 3 &&
				slices.Contains(curSh.InSync, shrunkID) &&
				len(curSh.Expanding) == 0 {
				rejoined = true
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		require.True(t, rejoined,
			"follower must complete CmdBeginExpand -> CmdExpandInSync back to full InSync once cooldown and latency hysteresis clear")
	})

	t.Run("ExpandingPeerAbortedWhenLeaderRejectsExpandInSync", func(t *testing.T) {
		clk, _, baseCoord, remoteCoord, ctrl, _, replicas, engines, nodes, sid, primaryID, _, shrunkID,
			_, blockedExpandInSync, committedAbortExpand, publishReports := buildNonLeaderPrimaryHarness(t, 9800)

		// Seed a write, shrink shrunkID, and put it directly into Expanding (healthy).
		_, err := engines[primaryID].CreateRecord(ctx, makeLatencyTestCreateReq(602, "abort-expand-seed"))
		require.NoError(t, err)

		curSh := baseCoord.Table().Shards[sid]
		tbl, err := baseCoord.Propose(ctx, Command{
			Type:           CmdShrinkInSync,
			ShardID:        sid,
			ExpectedEpoch:  curSh.Epoch,
			ExpectedTerm:   curSh.Term,
			ProposerNodeID: primaryID,
			ProposerBootID: curSh.PrimaryBootID,
			NodeID:         shrunkID,
		})
		require.NoError(t, err)
		curSh = tbl.Shards[sid]
		shrunkBoot := tbl.Nodes[shrunkID].BootID
		tbl, err = baseCoord.Propose(ctx, Command{
			Type:            CmdBeginExpand,
			ShardID:         sid,
			ExpectedEpoch:   curSh.Epoch,
			ExpectedTerm:    curSh.Term,
			ProposerNodeID:  primaryID,
			ProposerBootID:  curSh.PrimaryBootID,
			CandidateBootID: shrunkBoot,
			NodeID:          shrunkID,
		})
		require.NoError(t, err)
		require.Contains(t, tbl.Shards[sid].Expanding, shrunkID)

		// Now spike latency and activate cooldown on the leader controller while
		// shrunkID is in Expanding and NOT Degraded/Drain/Removed in the table.
		replicas[shrunkID].follower.RecordApplyLatency(clk.MonoNow(), 85_000)
		replicas[shrunkID].follower.RecordApplyLatency(clk.MonoNow(), 85_000)
		ctrl.RecordSlowShrink(shrunkID, sid, clk.MonoNow())
		publishReports()
		require.False(t, ctrl.CanExpandInSync(shrunkID, sid, clk.MonoNow()))
		require.False(t, tbl.Nodes[shrunkID].Degraded)
		require.False(t, tbl.Nodes[shrunkID].Drain)
		require.False(t, tbl.Nodes[shrunkID].Removed)

		remoteCoord.storeTableIfNewer(tbl)
		for _, n := range nodes {
			require.NoError(t, replicas[n.ID].ApplyTable(ctx, tbl))
		}

		// Trigger handleExpandingReady on the non-leader primary: CmdExpandInSync
		// is rejected by the leader with ErrCircuitBreakerOpen, and the primary
		// must abort Expanding via CmdAbortExpand instead of leaving shrunkID wedged.
		replicas[primaryID].handleExpandingReady(tbl.Shards[sid].Term, shrunkID, shrunkBoot)

		require.Eventually(t, func() bool {
			sh := baseCoord.Table().Shards[sid]
			return blockedExpandInSync.Load() >= 1 &&
				committedAbortExpand.Load() >= 1 &&
				!slices.Contains(sh.Expanding, shrunkID) &&
				!slices.Contains(sh.InSync, shrunkID)
		}, 3*time.Second, 5*time.Millisecond,
			"non-leader primary must abort Expanding via CmdAbortExpand when leader rejects CmdExpandInSync")

		// Apply aborted table and verify primary writes commit cleanly without
		// waiting on the aborted peer.
		abortedTbl := baseCoord.Table()
		remoteCoord.storeTableIfNewer(abortedTbl)
		for _, n := range nodes {
			require.NoError(t, replicas[n.ID].ApplyTable(ctx, abortedTbl))
		}
		_, err = engines[primaryID].CreateRecord(ctx, makeLatencyTestCreateReq(603, "post-abort-write"))
		require.NoError(t, err)
	})

	t.Run("LeaderGatePreservesCanonicalErrorsAndGraceWindow", func(t *testing.T) {
		clk, _, baseCoord, _, ctrl, leaderNode, _, _, _, sid, primaryID, _, shrunkID,
			_, _, _, _ := buildNonLeaderPrimaryHarness(t, 9900)

		// Put shrunkID under active cooldown while ALREADY in InSync: retrying
		// CmdBeginExpand / CmdExpandInSync must fall through to Raft and return
		// ErrAlreadyExists (not ErrCircuitBreakerOpen).
		ctrl.RecordSlowShrink(shrunkID, sid, clk.MonoNow())
		curSh := baseCoord.Table().Shards[sid]
		shrunkBoot := baseCoord.Table().Nodes[shrunkID].BootID
		dupReq, err := EncodeProposeReq(Command{
			Type:            CmdBeginExpand,
			ShardID:         sid,
			ExpectedEpoch:   curSh.Epoch,
			ExpectedTerm:    curSh.Term,
			ProposerNodeID:  primaryID,
			ProposerBootID:  curSh.PrimaryBootID,
			CandidateBootID: shrunkBoot,
			NodeID:          shrunkID,
		})
		require.NoError(t, err)
		_, respBytes, err := leaderNode.handleCoordinatorRPC(ctx, MsgProposeReq, dupReq)
		require.NoError(t, err)
		_, decErr := DecodeProposeResp(respBytes)
		require.ErrorIs(t, decErr, ErrAlreadyExists, "duplicate CmdBeginExpand for InSync peer must return ErrAlreadyExists, not ErrCircuitBreakerOpen")

		// Stale epoch must return ErrEpochMismatch, not ErrCircuitBreakerOpen.
		staleReq, err := EncodeProposeReq(Command{
			Type:            CmdBeginExpand,
			ShardID:         sid,
			ExpectedEpoch:   curSh.Epoch - 1,
			ExpectedTerm:    curSh.Term,
			ProposerNodeID:  primaryID,
			ProposerBootID:  curSh.PrimaryBootID,
			CandidateBootID: shrunkBoot,
			NodeID:          shrunkID,
		})
		require.NoError(t, err)
		_, respBytes, err = leaderNode.handleCoordinatorRPC(ctx, MsgProposeReq, staleReq)
		require.NoError(t, err)
		_, decErr = DecodeProposeResp(respBytes)
		require.ErrorIs(t, decErr, ErrEpochMismatch)

		// During leadership grace window (e.g. immediately after Raft election
		// with empty/incomplete reports), a healthy Expanding peer's
		// CmdExpandInSync must NOT be spuriously rejected with ErrCircuitBreakerOpen.
		tbl, err := baseCoord.Propose(ctx, Command{
			Type:           CmdShrinkInSync,
			ShardID:        sid,
			ExpectedEpoch:  curSh.Epoch,
			ExpectedTerm:   curSh.Term,
			ProposerNodeID: primaryID,
			ProposerBootID: curSh.PrimaryBootID,
			NodeID:         shrunkID,
		})
		require.NoError(t, err)
		curSh = tbl.Shards[sid]
		tbl, err = baseCoord.Propose(ctx, Command{
			Type:            CmdBeginExpand,
			ShardID:         sid,
			ExpectedEpoch:   curSh.Epoch,
			ExpectedTerm:    curSh.Term,
			ProposerNodeID:  primaryID,
			ProposerBootID:  curSh.PrimaryBootID,
			CandidateBootID: shrunkBoot,
			NodeID:          shrunkID,
		})
		require.NoError(t, err)
		curSh = tbl.Shards[sid]
		// Reset leadership grace window on coordinator so nowMono < LeaderGraceUntil.
		baseCoord.SetLeader(false)
		baseCoord.SetLeader(true)
		require.Less(t, clk.MonoNow(), baseCoord.LeaderGraceUntil())
		expandReq, err := EncodeProposeReq(Command{
			Type:            CmdExpandInSync,
			ShardID:         sid,
			ExpectedEpoch:   curSh.Epoch,
			ExpectedTerm:    curSh.Term,
			ProposerNodeID:  primaryID,
			ProposerBootID:  curSh.PrimaryBootID,
			CandidateBootID: shrunkBoot,
			NodeID:          shrunkID,
		})
		require.NoError(t, err)
		_, respBytes, err = leaderNode.handleCoordinatorRPC(ctx, MsgProposeReq, expandReq)
		require.NoError(t, err)
		expandedTbl, decErr := DecodeProposeResp(respBytes)
		require.NoError(t, decErr, "CmdExpandInSync during leadership grace window must not be spuriously rejected")
		require.Contains(t, expandedTbl.Shards[sid].InSync, shrunkID)
	})
}
