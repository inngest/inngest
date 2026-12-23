package cluster

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
)

func findQueueV2PrimaryNode(t *testing.T, tc *queueV2TCPCluster, sid uint32) string {
	t.Helper()
	for _, nid := range tc.nodeOrder {
		rep := tc.nodes[nid].Replica(sid)
		if rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary {
			return nid
		}
	}
	t.Fatalf("no open primary found for queue shard %d", sid)
	return ""
}

func waitQueueV2RF3Converged(
	t *testing.T,
	ctx context.Context,
	tc *queueV2TCPCluster,
	sid uint32,
	partID partition.PartitionID,
	wantSeq partition.PartitionSeq,
) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, nid := range tc.nodeOrder {
			qg := tc.nodes[nid].QueueGroup(sid)
			if qg == nil {
				return false
			}
			if err := qg.FlushPendingReplicatedContext(ctx); err != nil {
				return false
			}
			part := qg.partition(partID)
			if part == nil || part.qv2 == nil || part.qv2.AppliedSeq() < wantSeq {
				return false
			}
		}
		return true
	}, 10*time.Second, 20*time.Millisecond, "all RF3 replicas must converge to seq >= %d", wantSeq)
}

// TestQueueV2DigestRF3AsymmetricTiersAndLeaderTick exercises Option A runtime
// enumerable digests wired through runQueueGroupLeaderTick AND Option C
// QueueGroup.SnapshotLogicalState across a real 3-node RF3 TCP cluster with
// asymmetric hot/cold tiering across Primary and both Followers.
func TestQueueDigestRF3AsymmetricTiersAndLeaderTick(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 1,
		queuePartCount: 1,
		rf:             3,
		clk:            clk,
		mutateNodeCfg: func(nid string, cfg *NodeConfig) {
			cfg.QueueColdLogSegmentBytes = 32 << 10
			cfg.QueueColdLogSealIdleAge = 20 * time.Millisecond
			// Disable background leader/maint tickers so the test drives
			// runQueueGroupLeaderTick deterministically on exact clock advances.
			cfg.QueueLeaderInterval = time.Hour
			cfg.QueueMaintInterval = time.Hour
			cfg.KVCommitPersistInterval = 20 * time.Millisecond
			switch nid {
			case "qv2n1":
				cfg.QueueDirectColdLeadMS = 60_000
				cfg.QueueArenaMaxBytes = 4 << 20
			case "qv2n2":
				// Tiny arena forces spilling on qv2n2.
				cfg.QueueDirectColdLeadMS = 60_000
				cfg.QueueArenaMaxBytes = 4 << 10
			default:
				// Tiny direct-cold lead routes almost everything directly cold on qv2n3.
				cfg.QueueDirectColdLeadMS = 1
				cfg.QueueArenaMaxBytes = 4 << 20
			}
		},
	})

	tbl := tc.coord.Table()
	sid := tbl.QueueShardIDs[0]
	partID := tbl.PartitionsForGroup(sid)[0].PartitionID

	priID := findQueueV2PrimaryNode(t, tc, sid)
	priNode := tc.nodes[priID]
	priQG := priNode.QueueGroup(sid)
	require.NotNil(t, priQG)
	ep, active := priQG.partition(partID).activePrimaryEpoch()
	require.True(t, active)

	groupScope := findQueueGroupForShard(t, tbl, sid, 0xD16E)
	ptrMain := makeQueuePointerForGroup(groupScope, 1, 101)
	ptrFIFO := makeQueuePointerForGroup(groupScope, 1, 102)
	ptrPark := makeQueuePointerForGroup(groupScope, 1, 103)

	nowMS := clk.NowMS()
	grpA := qv2MakeULIDGroup(nowMS, 1)
	grpB := qv2MakeULIDGroup(nowMS+1_000, 2)
	grpCancel := qv2MakeULIDGroup(nowMS+2_000, 3)
	var singKey [16]byte
	singKey[0] = 0xAB
	payload := bytes.Repeat([]byte("D"), 1200)

	// Exercise full op mix across hot + direct-cold items.
	for i := range 6 {
		atMS := nowMS + 500
		if i%2 == 1 {
			atMS = nowMS + 120_000
		}
		_, err := priQG.Enqueue(ctx, partID, ep, stqueue.EnqueueReq{
			Pointer: ptrMain,
			ItemID:  fmt.Appendf(nil, "rf3-main-%d", i),
			GroupID: grpCancel,
			AtMS:    atMS,
			Payload: payload,
		})
		require.NoError(t, err)
	}
	// Enqueue 3 non-canceled items at +10s so qv2n1 (lead=60s) keeps them HOT
	// while qv2n3 (lead=1ms) routes them DIRECTLY COLD, guaranteeing genuinely
	// asymmetric hot/cold tiers across replicas at parity snapshot time.
	for i := range 3 {
		_, err := priQG.Enqueue(ctx, partID, ep, stqueue.EnqueueReq{
			Pointer: ptrMain,
			ItemID:  fmt.Appendf(nil, "rf3-asym-%d", i),
			GroupID: grpA,
			AtMS:    nowMS + 10_000 + int64(i),
			Payload: payload,
		})
		require.NoError(t, err)
	}
	_, err := priQG.Enqueue(ctx, partID, ep, stqueue.EnqueueReq{
		Pointer:    ptrFIFO,
		ItemID:     []byte("rf3-fifo-1"),
		GroupID:    grpA,
		AtMS:       nowMS + 100,
		Sequential: true,
		Payload:    payload,
	})
	require.NoError(t, err)
	_, err = priQG.Enqueue(ctx, partID, ep, stqueue.EnqueueReq{
		Pointer:          ptrMain,
		ItemID:           []byte("rf3-sing-foe"),
		GroupID:          grpB,
		AtMS:             nowMS,
		HasSingletonKey:  true,
		SingletonKeyHash: singKey,
		FinalizeOnEmpty:  true,
		Payload:          payload,
	})
	require.NoError(t, err)

	// Claim + Extend + Requeue + Pause + Priority + Park + CancelGroup.
	clk.AdvanceWall(time.Second)
	cb, err := priQG.ClaimBatch(ctx, partID, ep, queueengine.ClaimBatchReq{
		Pointer:    ptrMain,
		MaxItems:   2,
		LeaseTTLMS: 60_000,
		ClientID:   "rf3-worker",
	})
	require.NoError(t, err)
	require.Len(t, cb.Items, 2)

	err = priQG.ExtendLease(ctx, partID, ep, queueengine.ExtendLeaseReq{
		ItemKey:       cb.Items[0].ItemKey,
		Token:         cb.Items[0].Token,
		NewLeaseTTLMS: 90_000,
	})
	require.NoError(t, err)
	require.NoError(t, priQG.Requeue(ctx, partID, ep, queueengine.RequeueReq{
		ItemKey: cb.Items[1].ItemKey,
		Token:   cb.Items[1].Token,
		NewAtMS: clk.NowMS() + 5_000,
	}))
	require.NoError(t, priQG.PauseScope(ctx, partID, ep, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: ptrPark.Scope.L4,
		Version: 1,
	}))
	require.NoError(t, priQG.SetScopePriority(ctx, partID, ep, stqueue.SetScopePriorityReq{
		Level:    stqueue.ScopeLevelPointer,
		Pointer:  ptrMain,
		Priority: 88,
		Version:  1,
	}))
	require.NoError(t, priQG.ParkBucket(ctx, partID, ep, stqueue.ParkBucketReq{
		Pointer:  ptrPark,
		WakeAtMS: clk.NowMS() + 30_000,
	}))
	require.NoError(t, priQG.CancelGroup(ctx, partID, ep, stqueue.CancelGroupReq{
		GroupID: grpCancel,
	}))

	// Drive two leader ticks 11s apart -> Tick 1 emits baseline OpReplicaDigest,
	// Tick 2 emits verification OpReplicaDigest so all 3 replicas run DigestChecks!
	priNode.mu.RLock()
	ms := priNode.replicas[sid]
	priNode.mu.RUnlock()
	require.NotNil(t, ms)

	priNode.runQueueGroupLeaderTick(ctx, ms)
	clk.AdvanceWall(11 * time.Second)
	priNode.runQueueGroupLeaderTick(ctx, ms)

	wantSeq := priQG.partition(partID).qv2.AppliedSeq()
	waitQueueV2RF3Converged(t, ctx, tc, sid, partID, wantSeq)

	// Option C parity check across Primary + both Followers with full payload CRC checks!
	priSnap, err := priQG.SnapshotLogicalState(ctx, partID, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
	require.NoError(t, err)
	require.NotEmpty(t, priSnap.Leases)
	require.NotEmpty(t, priSnap.Runs)
	require.NotEmpty(t, priSnap.ParkedPointers)
	require.NotEmpty(t, priSnap.FIFOPointers)
	require.NotEmpty(t, priSnap.ScopePauses)
	require.NotEmpty(t, priSnap.PointerPriorities)

	for _, nid := range tc.nodeOrder {
		qg := tc.nodes[nid].QueueGroup(sid)
		vm := qg.MetricsSnapshot()
		require.GreaterOrEqual(t, vm.ReplicaDigestChecksTotal, uint64(1), "node %s must execute digest checks", nid)
		require.Zero(t, vm.ReplicaDigestMismatchesTotal, "node %s must have 0 digest mismatches", nid)
		pc := qg.PartitionCountersSnapshot()[partID]
		require.Equal(t, vm.ReplicaDigestChecksTotal, pc.ReplicaDigestChecksTotal)
		require.Zero(t, pc.ReplicaDigestMismatchesTotal)

		if nid != priID {
			require.Zero(t, vm.FollowerColdPayloadReads, "follower %s cold payload reads", nid)
			require.Zero(t, vm.FollowerExactIndexProbes, "follower %s exact index probes", nid)
		}

		snap, serr := qg.SnapshotLogicalState(ctx, partID, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
		require.NoError(t, serr)
		require.Nil(t, queueengine.CompareLogicalState(priSnap, snap), "primary vs %s logical parity diff", nid)
		require.Equal(t, priSnap.Digest(), snap.Digest(), "primary vs %s full digest", nid)
	}

	// Verify the cluster genuinely exercised asymmetric hot/cold placement across replicas.
	n1Hot := tc.nodes["qv2n1"].QueueGroup(sid).partition(partID).qv2.Stats().HotItems
	n3Hot := tc.nodes["qv2n3"].QueueGroup(sid).partition(partID).qv2.Stats().HotItems
	require.NotEqual(t, n1Hot, n3Hot, "expected genuinely asymmetric hot/cold tiers between qv2n1 and qv2n3")
}

// TestQueueV2DigestNegativeFollowerPerturbation proves that perturbing a
// follower's enumerable logical state in an RF3 cluster causes
// ReplicaDigestMismatchesTotal > 0 on the perturbed follower while keeping
// replication alive, and CompareLogicalState pinpoints the exact diff.
func TestQueueDigestNegativeFollowerPerturbation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 1,
		queuePartCount: 1,
		rf:             3,
		clk:            clk,
		mutateNodeCfg: func(_ string, cfg *NodeConfig) {
			cfg.QueueLeaderInterval = time.Hour
			cfg.QueueMaintInterval = time.Hour
			cfg.KVCommitPersistInterval = 20 * time.Millisecond
		},
	})

	tbl := tc.coord.Table()
	sid := tbl.QueueShardIDs[0]
	partID := tbl.PartitionsForGroup(sid)[0].PartitionID

	priID := findQueueV2PrimaryNode(t, tc, sid)
	priNode := tc.nodes[priID]
	priQG := priNode.QueueGroup(sid)
	ep, active := priQG.partition(partID).activePrimaryEpoch()
	require.True(t, active)

	var badFollowerID, goodFollowerID string
	for _, nid := range tc.nodeOrder {
		if nid == priID {
			continue
		}
		if badFollowerID == "" {
			badFollowerID = nid
		} else {
			goodFollowerID = nid
		}
	}
	require.NotEmpty(t, badFollowerID)
	require.NotEmpty(t, goodFollowerID)

	groupScope := findQueueGroupForShard(t, tbl, sid, 0xBAD1)
	ptr := makeQueuePointerForGroup(groupScope, 1, 1)
	_, err := priQG.Enqueue(ctx, partID, ep, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("neg-job-1"),
		GroupID: qv2MakeULIDGroup(clk.NowMS(), 1),
		AtMS:    clk.NowMS(),
		Payload: []byte("hello"),
	})
	require.NoError(t, err)
	waitQueueV2RF3Converged(t, ctx, tc, sid, partID, priQG.partition(partID).qv2.AppliedSeq())

	badQG := tc.nodes[badFollowerID].QueueGroup(sid)
	badPart := badQG.partition(partID).qv2

	priNode.mu.RLock()
	ms := priNode.replicas[sid]
	priNode.mu.RUnlock()

	// Establish baseline digest at seq S1 across all 3 replicas via leader tick.
	priNode.runQueueGroupLeaderTick(ctx, ms)
	s1 := priQG.partition(partID).qv2.AppliedSeq()
	waitQueueV2RF3Converged(t, ctx, tc, sid, partID, s1)
	require.EqualValues(t, s1, badPart.DigestSeq())

	// Craft a valid OpReplicaDigest envelope for seq s1+1 carrying a deliberately
	// corrupted primary digest for s1, and apply it to badFollower directly.
	var wrongDigest [16]byte
	wrongDigest[0] = 0xDE
	wrongDigest[15] = 0xAD
	badEnv, err := queueengine.EncodeEnvelope(partID, ep, s1+1, []queueengine.WALOp{{
		Kind:       queueengine.OpReplicaDigest,
		EnqueueSeq: uint64(s1),
		GroupID:    wrongDigest,
	}})
	require.NoError(t, err)
	require.NoError(t, badPart.ApplyEnvelope(ctx, badEnv))

	require.EqualValues(t, 1, badQG.MetricsSnapshot().ReplicaDigestMismatchesTotal)
	require.EqualValues(t, 1, badQG.PartitionCountersSnapshot()[partID].ReplicaDigestMismatchesTotal)
	require.Zero(t, priQG.MetricsSnapshot().ReplicaDigestMismatchesTotal)
	require.Zero(t, tc.nodes[goodFollowerID].QueueGroup(sid).MetricsSnapshot().ReplicaDigestMismatchesTotal)

	// Also apply a divergent OpPauseScope locally on badPart at s1+2 and verify
	// QueueGroup.SnapshotLogicalState + CompareLogicalState reports the exact diff!
	pauseEnv, err := queueengine.EncodeEnvelope(partID, ep, s1+2, []queueengine.WALOp{{
		Kind:       queueengine.OpPauseScope,
		ScopeLevel: stqueue.ScopeLevelL4,
		ScopeID:    ptr.Scope.L4,
		Version:    42,
	}})
	require.NoError(t, err)
	require.NoError(t, badPart.ApplyEnvelope(ctx, pauseEnv))

	priSnap, err := priQG.SnapshotLogicalState(ctx, partID, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
	require.NoError(t, err)
	badSnap, err := badQG.SnapshotLogicalState(ctx, partID, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
	require.NoError(t, err)
	diffs := queueengine.CompareLogicalState(priSnap, badSnap)
	require.NotEmpty(t, diffs)
	require.True(t, strings.Contains(strings.Join(diffs, "\n"), "scope_pause only in b"), "expected scope_pause diff, got %v", diffs)
}

// TestQueueV2DigestIdlePartitionZeroWALOps proves that runQueueGroupLeaderTick:
//  1. Emits 0 WAL ops on a brand-new empty partition across repeated 10s+ ticks.
//  2. Emits baseline + verification digests after writes, and then emits 0 WAL
//     ops across 10+ subsequent 10s+ idle ticks (Rule #5: O(1) idle ticks).
//  3. Resumes digest emission after new writes arrive, then returns to 0 WAL ops.
func TestQueueDigestIdlePartitionZeroWALOps(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 1,
		queuePartCount: 1,
		rf:             3,
		clk:            clk,
		mutateNodeCfg: func(_ string, cfg *NodeConfig) {
			cfg.QueueLeaderInterval = time.Hour
			cfg.QueueMaintInterval = time.Hour
			cfg.KVCommitPersistInterval = 20 * time.Millisecond
		},
	})

	tbl := tc.coord.Table()
	sid := tbl.QueueShardIDs[0]
	partID := tbl.PartitionsForGroup(sid)[0].PartitionID

	priID := findQueueV2PrimaryNode(t, tc, sid)
	priNode := tc.nodes[priID]
	priQG := priNode.QueueGroup(sid)
	part := priQG.partition(partID)
	ep, active := part.activePrimaryEpoch()
	require.True(t, active)

	priNode.mu.RLock()
	ms := priNode.replicas[sid]
	priNode.mu.RUnlock()

	// 1. Brand-new empty partition: 5 ticks 15s apart must emit ZERO WAL ops.
	for range 5 {
		priNode.runQueueGroupLeaderTick(ctx, ms)
		clk.AdvanceWall(15 * time.Second)
	}
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	require.Zero(t, part.qv2.AppliedSeq(), "empty idle partition must emit 0 WAL ops")
	require.Zero(t, part.qv2.StagedSeq(), "empty idle partition must stage 0 WAL ops")

	// 2. Write 1 item and ack/drain it so the partition is active then idle.
	groupScope := findQueueGroupForShard(t, tbl, sid, 0x1D1E)
	ptr := makeQueuePointerForGroup(groupScope, 1, 7)
	_, err := priQG.Enqueue(ctx, partID, ep, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("idle-test-1"),
		GroupID: qv2MakeULIDGroup(clk.NowMS(), 1),
		AtMS:    clk.NowMS(),
		Payload: []byte("p"),
	})
	require.NoError(t, err)
	cb, err := priQG.ClaimBatch(ctx, partID, ep, queueengine.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: 1,
		ClientID: "w",
	})
	require.NoError(t, err)
	require.Len(t, cb.Items, 1)
	require.NoError(t, priQG.AckLease(ctx, partID, ep, queueengine.AckLeaseReq{
		ItemKey: cb.Items[0].ItemKey,
		Token:   cb.Items[0].Token,
	}))

	// Tick 1 establishes baseline digest; tick <10s later is rate-limited;
	// Tick 2 (after 11s) verifies the baseline across all replicas.
	priNode.runQueueGroupLeaderTick(ctx, ms)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	seqAfterTick1 := part.qv2.AppliedSeq()
	require.NotZero(t, part.qv2.DigestSeq())

	clk.AdvanceWall(5 * time.Second)
	priNode.runQueueGroupLeaderTick(ctx, ms)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	require.Equal(t, seqAfterTick1, part.qv2.AppliedSeq(), "ticks within 10s interval must not emit digest")

	clk.AdvanceWall(6 * time.Second)
	priNode.runQueueGroupLeaderTick(ctx, ms)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	seqAfterVerify := part.qv2.AppliedSeq()
	require.Greater(t, seqAfterVerify, seqAfterTick1, "second tick must emit verification digest")
	require.EqualValues(t, 1, part.qv2.DigestChecks())

	// 3. Partition is now idle after verified baseline: 10 consecutive ticks
	// 15s apart MUST emit ZERO WAL ops!
	for i := range 10 {
		clk.AdvanceWall(15 * time.Second)
		priNode.runQueueGroupLeaderTick(ctx, ms)
		require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
		require.Equal(t, seqAfterVerify, part.qv2.AppliedSeq(), "idle tick %d emitted unexpected WAL op", i)
		require.Equal(t, seqAfterVerify, part.qv2.StagedSeq(), "idle tick %d staged unexpected WAL op", i)
	}

	// 4. Write one new item: ticks resume emitting until verified, then return to 0 WAL ops.
	_, err = priQG.Enqueue(ctx, partID, ep, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("idle-test-2"),
		GroupID: qv2MakeULIDGroup(clk.NowMS(), 2),
		AtMS:    clk.NowMS() + 60_000,
		Payload: []byte("p2"),
	})
	require.NoError(t, err)
	clk.AdvanceWall(15 * time.Second)
	priNode.runQueueGroupLeaderTick(ctx, ms)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	clk.AdvanceWall(15 * time.Second)
	priNode.runQueueGroupLeaderTick(ctx, ms)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	seqIdleAgain := part.qv2.AppliedSeq()
	require.EqualValues(t, 3, part.qv2.DigestChecks())

	for i := range 5 {
		clk.AdvanceWall(15 * time.Second)
		priNode.runQueueGroupLeaderTick(ctx, ms)
		require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
		require.Equal(t, seqIdleAgain, part.qv2.AppliedSeq(), "post-resume idle tick %d emitted unexpected WAL op", i)
	}
}

// TestQueueV2DigestLeaderDirtyPassWiring drives the real production
// runQueueLeaderPass via n.queueLeaderDirty (never calling
// runQueueGroupLeaderTick directly) and verifies that:
//  1. After a short drained burst (Enqueue -> Claim -> Ack) where HasLeaderWork()
//     is already false within the 10s digest cooldown, queueLeaderDirty retains
//     the shard until both baseline & verification digests run (DigestChecks > 0,
//     DigestMismatches == 0) and then drops cleanly out of queueLeaderDirty.
//  2. After a metadata-only op (PauseScope) on an empty partition where
//     HasLeaderWork() is false, fanoutRuntimeDirty marks queueLeaderDirty via
//     HasPendingReplicaDigest(), both baseline & verification digests run, and
//     the shard subsequently drops cleanly out of queueLeaderDirty (0 visits,
//     0 WAL ops while idle).
func TestQueueDigestLeaderDirtyPassWiring(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 1,
		queuePartCount: 1,
		rf:             3,
		clk:            clk,
		mutateNodeCfg: func(_ string, cfg *NodeConfig) {
			cfg.QueueLeaderInterval = time.Hour
			cfg.QueueMaintInterval = time.Hour
			cfg.KVCommitPersistInterval = 20 * time.Millisecond
		},
	})

	tbl := tc.coord.Table()
	sid := tbl.QueueShardIDs[0]
	partID := tbl.PartitionsForGroup(sid)[0].PartitionID

	priID := findQueueV2PrimaryNode(t, tc, sid)
	priNode := tc.nodes[priID]
	require.True(t, priNode.dirtyTrackingEnabled, "test must exercise production dirtyTrackingEnabled path")
	priQG := priNode.QueueGroup(sid)
	part := priQG.partition(partID)
	ep, active := part.activePrimaryEpoch()
	require.True(t, active)

	// Drain initial boot dirty mark on the brand-new empty partition.
	priNode.runQueueLeaderPass(ctx)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	require.Zero(t, priNode.queueLeaderDirty.Len(), "empty partition must drop out of queueLeaderDirty")

	// (a) Short drained burst (Enqueue -> Claim -> Ack) so HasLeaderWork() is
	// false before the 10s digest cooldown expires.
	groupScope := findQueueGroupForShard(t, tbl, sid, 0xD1A7)
	ptr := makeQueuePointerForGroup(groupScope, 1, 11)
	_, err := priQG.Enqueue(ctx, partID, ep, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("burst-1"),
		GroupID: qv2MakeULIDGroup(clk.NowMS(), 1),
		AtMS:    clk.NowMS(),
		Payload: []byte("burst-payload"),
	})
	require.NoError(t, err)
	cb, err := priQG.ClaimBatch(ctx, partID, ep, queueengine.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: 1,
		ClientID: "burst-worker",
	})
	require.NoError(t, err)
	require.Len(t, cb.Items, 1)
	require.NoError(t, priQG.AckLease(ctx, partID, ep, queueengine.AckLeaseReq{
		ItemKey: cb.Items[0].ItemKey,
		Token:   cb.Items[0].Token,
	}))
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	require.False(t, priQG.HasLeaderWork(), "drained partition must have HasLeaderWork == false")
	require.True(t, priQG.HasPendingReplicaDigest(), "drained partition must have HasPendingReplicaDigest == true")

	// Pass 1 emits baseline digest #1 and MUST keep shard dirty for verification digest #2.
	priNode.runQueueLeaderPass(ctx)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	require.NotZero(t, part.qv2.DigestSeq(), "pass 1 must emit baseline digest")
	require.Greater(t, priNode.queueLeaderDirty.Len(), 0, "shard must stay in queueLeaderDirty after baseline digest #1")

	// Pass 1b within 10s cooldown: rate-limited, MUST still keep shard dirty!
	clk.AdvanceWall(5 * time.Second)
	seqBeforeCooldown := part.qv2.AppliedSeq()
	priNode.runQueueLeaderPass(ctx)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	require.Equal(t, seqBeforeCooldown, part.qv2.AppliedSeq(), "pass within 10s cooldown must not emit digest")
	require.Greater(t, priNode.queueLeaderDirty.Len(), 0, "rate-limited shard must stay in queueLeaderDirty")

	// Pass 2 after 10s cooldown emits verification digest #2!
	clk.AdvanceWall(6 * time.Second)
	priNode.runQueueLeaderPass(ctx)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	// One extra pass settles any deferred-apply dirty mark after digest #2 applies.
	priNode.runQueueLeaderPass(ctx)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))

	waitQueueV2RF3Converged(t, ctx, tc, sid, partID, part.qv2.AppliedSeq())
	for _, nid := range tc.nodeOrder {
		vm := tc.nodes[nid].QueueGroup(sid).MetricsSnapshot()
		require.GreaterOrEqual(t, vm.ReplicaDigestChecksTotal, uint64(1), "node %s must execute digest checks after drained burst", nid)
		require.Zero(t, vm.ReplicaDigestMismatchesTotal, "node %s must have 0 digest mismatches", nid)
	}
	require.False(t, priQG.HasPendingReplicaDigest(), "verified idle partition must report HasPendingReplicaDigest == false")
	require.Zero(t, priNode.queueLeaderDirty.Len(), "verified idle shard must drop cleanly out of queueLeaderDirty")

	// Confirm 0 visits and 0 WAL ops while idle.
	visitsBeforeIdle := priNode.queueLeaderVisitedShards.Load()
	seqIdle1 := part.qv2.AppliedSeq()
	clk.AdvanceWall(15 * time.Second)
	priNode.runQueueLeaderPass(ctx)
	require.Equal(t, visitsBeforeIdle, priNode.queueLeaderVisitedShards.Load(), "idle shard must receive 0 leader visits")
	require.Equal(t, seqIdle1, part.qv2.AppliedSeq(), "idle shard must emit 0 WAL ops")

	// (b) Metadata-only op (PauseScope) on empty partition (HasLeaderWork == false):
	// fanoutRuntimeDirty must mark queueLeaderDirty via HasPendingReplicaDigest(),
	// run baseline + verification digests, and drop cleanly back to idle.
	checksBeforePause := part.qv2.DigestChecks()
	require.NoError(t, priQG.PauseScope(ctx, partID, ep, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: ptr.Scope.L4,
		Version: 1,
	}))
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	require.False(t, priQG.HasLeaderWork(), "PauseScope on empty partition must have HasLeaderWork == false")
	require.True(t, priQG.HasPendingReplicaDigest(), "PauseScope must trigger HasPendingReplicaDigest == true")

	// Pass 1 after PauseScope emits new baseline digest (also verifies previous baseline).
	priNode.runQueueLeaderPass(ctx)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	require.Greater(t, priNode.queueLeaderDirty.Len(), 0, "shard must remain dirty until PauseScope is verified")

	// Pass 2 after 11s verifies PauseScope digest across all RF3 replicas.
	clk.AdvanceWall(11 * time.Second)
	priNode.runQueueLeaderPass(ctx)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	priNode.runQueueLeaderPass(ctx)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))

	waitQueueV2RF3Converged(t, ctx, tc, sid, partID, part.qv2.AppliedSeq())
	require.GreaterOrEqual(t, part.qv2.DigestChecks(), checksBeforePause+2, "PauseScope must run baseline + verification digest checks")
	for _, nid := range tc.nodeOrder {
		vm := tc.nodes[nid].QueueGroup(sid).MetricsSnapshot()
		require.GreaterOrEqual(t, vm.ReplicaDigestChecksTotal, uint64(3), "node %s must verify PauseScope digest", nid)
		require.Zero(t, vm.ReplicaDigestMismatchesTotal, "node %s must have 0 digest mismatches", nid)
	}
	require.False(t, priQG.HasPendingReplicaDigest())
	require.Zero(t, priNode.queueLeaderDirty.Len(), "shard must drop cleanly out of queueLeaderDirty after PauseScope verification")

	// Confirm 0 visits and 0 WAL ops while idle again.
	visitsBeforeIdle2 := priNode.queueLeaderVisitedShards.Load()
	seqIdle2 := part.qv2.AppliedSeq()
	clk.AdvanceWall(15 * time.Second)
	priNode.runQueueLeaderPass(ctx)
	require.Equal(t, visitsBeforeIdle2, priNode.queueLeaderVisitedShards.Load(), "post-PauseScope idle shard must receive 0 leader visits")
	require.Equal(t, seqIdle2, part.qv2.AppliedSeq(), "post-PauseScope idle shard must emit 0 WAL ops")
}
