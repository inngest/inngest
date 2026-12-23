package cluster

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestClusterExpiredParksDoNotStarveUnderBusyReadyHub reproduces the exact P0
// starvation bug (sequential, finalize-on-empty, and normal pointers parked for
// 80ms while unrelated pointers keep ReadyHub continuously saturated) and
// verifies that deadline-driven primary leader maintenance unparks and delivers
// all expired pointers independently of ReadyHub saturation, with full RF3
// replica parity and starvation observability.
func TestClusterExpiredParksDoNotStarveUnderBusyReadyHub(t *testing.T) {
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
	require.NotEmpty(t, tbl.QueueShardIDs)
	sid := tbl.QueueShardIDs[0]
	priID := findQueueV2PrimaryNode(t, tc, sid)
	priNode := tc.nodes[priID]
	priQG := priNode.QueueGroup(sid)
	parts := priQG.sortedPartitionsSnapshot()
	require.Len(t, parts, 1)
	partID := parts[0].partID
	ep, active := parts[0].activePrimaryEpoch()
	require.True(t, active)

	const parkTTLMS = int64(5_000)
	t0 := clk.NowMS()
	ptrSeq := triadMakePtr(1, 1, 1, 1, 1)
	ptrFin := triadMakePtr(2, 2, 2, 2, 1)
	ptrNorm := triadMakePtr(3, 3, 3, 3, 1)
	finGroup := triadScope16(0x7002, 1)

	// 1. Sequential pointer: enqueue, provisional claim, then UnclaimAndPark
	// releasing its only provisional reservation (exact Q6 starvation trigger).
	seqEnq, err := priQG.Enqueue(ctx, partID, ep, stqueue.EnqueueReq{
		Pointer:    ptrSeq,
		ItemID:     []byte("seq-park-1"),
		GroupID:    triadScope16(0x7001, 1),
		AtMS:       t0,
		Sequential: true,
		Payload:    triadMakePayload(1, 1, 128),
	})
	require.NoError(t, err)
	clSeq, err := priQG.ClaimBatch(ctx, partID, ep, queueengine.ClaimBatchReq{
		Pointer:     ptrSeq,
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  5_000,
		ClientID:    "w-seq",
	})
	require.NoError(t, err)
	require.Len(t, clSeq.Items, 1)
	require.NoError(t, priQG.UnclaimAndPark(ctx, partID, ep, stqueue.UnclaimAndParkReq{
		Pointer: ptrSeq,
		Items: []stqueue.AckLeaseReq{{
			ItemIDHash: clSeq.Items[0].ItemKey,
			LeaseToken: clSeq.Items[0].Token.Token,
			ClientID:   "w-seq",
		}},
		ParkTTLMS: parkTTLMS,
		ClientID:  "w-seq",
	}))

	// 2. Finalize-on-empty run item + normal pointer, each parked for parkTTLMS.
	finEnq, err := priQG.Enqueue(ctx, partID, ep, stqueue.EnqueueReq{
		Pointer:         ptrFin,
		ItemID:          []byte("fin-park-1"),
		GroupID:         finGroup,
		AtMS:            t0,
		FinalizeOnEmpty: true,
		Payload:         triadMakePayload(2, 1, 128),
	})
	require.NoError(t, err)
	require.NoError(t, priQG.ParkBucket(ctx, partID, ep, stqueue.ParkBucketReq{
		Pointer: ptrFin,
		TTLMS:   parkTTLMS,
	}))

	normEnq, err := priQG.Enqueue(ctx, partID, ep, stqueue.EnqueueReq{
		Pointer: ptrNorm,
		ItemID:  []byte("norm-park-1"),
		GroupID: triadScope16(0x7003, 1),
		AtMS:    t0,
		Payload: triadMakePayload(3, 1, 128),
	})
	require.NoError(t, err)
	require.NoError(t, priQG.ParkBucket(ctx, partID, ep, stqueue.ParkBucketReq{
		Pointer: ptrNorm,
		TTLMS:   parkTTLMS,
	}))

	// 3. Saturate ReadyHub with unrelated competing pointers so SelectNext
	// continuously returns ok=true (fallback probeReadyIntoHub never runs).
	const competingPtrs = 64
	for i := range competingPtrs {
		cp := triadMakePtr(100, 100, 100, uint64(i+1), 1)
		_, err := priQG.Enqueue(ctx, partID, ep, stqueue.EnqueueReq{
			Pointer: cp,
			ItemID:  []byte(fmt.Sprintf("busy-%d", i)),
			GroupID: triadScope16(0x8000, uint64(i+1)),
			AtMS:    t0 + 200, // newer than the parked items at t0
			Payload: triadMakePayload(100, uint64(i+1), 128),
		})
		require.NoError(t, err)
	}
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	require.GreaterOrEqual(t, priQG.ReadyHub().Len(), competingPtrs)
	require.Equal(t, int64(3), priQG.MetricsSnapshot().ParkedPointers)
	require.Equal(t, int64(0), priQG.MetricsSnapshot().ParkOldestOverdueMS)

	// 4. Advance clock past the park deadline (+5.3s):
	//    - Before leader tick: overdue age is observable in metrics & ScopeLatencySnapshot.
	clk.AdvanceWall(time.Duration(parkTTLMS+300) * time.Millisecond)
	vmBefore := priQG.MetricsSnapshot()
	require.GreaterOrEqual(t, vmBefore.ParkOldestOverdueMS, int64(200))
	latSeq, _, _ := parts[0].qv2.ScopeLatencySnapshot(clk.NowMS(), ptrSeq.Scope, stqueue.ScopeLevelL4)
	require.GreaterOrEqual(t, latSeq.OldestEligibleAgeMS, int64(200), "expired park starvation must be visible in eligibleAgeLocked")

	// 5. Run primary leader maintenance pass while ReadyHub is still busy.
	priNode.queueLeaderDirty.MarkDirty(sid)
	priNode.runQueueLeaderPass(ctx)

	vmAfter := priQG.MetricsSnapshot()
	require.Equal(t, int64(0), vmAfter.ParkedPointers)
	require.Equal(t, int64(0), vmAfter.ParkOldestOverdueMS)
	require.Equal(t, uint64(3), vmAfter.ParkExpiredTotal)
	require.Equal(t, uint64(3), vmAfter.ParkExpiryLagCount)
	require.GreaterOrEqual(t, vmAfter.ParkExpiryLagMaxMS, int64(200))

	// 6. Claim ONLY 3 items while 64 competing pointers remain due in ReadyHub!
	//    Because the 3 unparked pointers have older AtMS (t0 < t0+200), they
	//    must be claimed immediately without ever draining ReadyHub.
	claimed := make(map[stqueue.ItemKey]bool, 3)
	for i := range 3 {
		resp, err := priQG.ClaimWork(ctx, partID, ep, stqueue.ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "w-drain",
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1, "claim %d should return an unparked item", i)
		claimed[resp.Items[0].ItemIDHash] = true
		_, err = priQG.AckLeaseBatch(ctx, partID, ep, stqueue.AckLeaseBatchReq{
			Items: []stqueue.AckLeaseReq{{
				ItemIDHash: resp.Items[0].ItemIDHash,
				LeaseToken: resp.Items[0].LeaseToken,
				ClientID:   "w-drain",
			}},
		})
		require.NoError(t, err)
	}
	require.True(t, claimed[seqEnq.ItemKey], "expired sequential pointer must not starve under busy ReadyHub")
	require.True(t, claimed[finEnq.ItemKey], "expired finalize-on-empty pointer must not starve under busy ReadyHub")
	require.True(t, claimed[normEnq.ItemKey], "expired normal pointer must not starve under busy ReadyHub")
	require.GreaterOrEqual(t, priQG.ReadyHub().Len(), competingPtrs, "competing work was never drained")

	// 7. Verify RF3 Primary & Follower exact logical parity and 0 follower cold reads.
	waitQueueV2RF3Converged(t, ctx, tc, sid, partID, parts[0].qv2.AppliedSeq())
	priSnap, err := priQG.SnapshotLogicalState(ctx, partID, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
	require.NoError(t, err)
	for _, nid := range tc.nodeOrder {
		qg := tc.nodes[nid].QueueGroup(sid)
		snap, err := qg.SnapshotLogicalState(ctx, partID, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
		require.NoError(t, err)
		require.Equal(t, priSnap, snap, "replica %s must match primary logical state", nid)
		if nid != priID {
			require.Zero(t, qg.MetricsSnapshot().FollowerColdPayloadReads)
		}
	}
}

// TestClusterExpiredParkPreservesAwaitingConfirmInReadyHub verifies that
// expiring a park on a provisionally head-locked FIFO pointer establishes
// AwaitingConfirm=true in ReadyHub (never evicting or spinning) and delivers
// cleanly once provisional Scavenge releases the head.
func TestClusterExpiredParkPreservesAwaitingConfirmInReadyHub(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766330000, 0))
	const (
		partID = partition.PartitionID(1)
		epoch  = partition.OwnershipEpoch(1)
	)
	h := newTriadSingleHarness(t, 9201, clk, &queueengine.ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         16,
		MaxEntriesPerScope: 8,
	}, partID)
	g := h.group
	ptr := triadMakePtr(21, 21, 21, 21, 1)
	t0 := clk.NowMS()

	e1, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer:    ptr,
		ItemID:     []byte("fifo-aw-1"),
		GroupID:    triadScope16(0x9201, 1),
		AtMS:       t0,
		Sequential: true,
		Payload:    triadMakePayload(9201, 1, 128),
	})
	require.NoError(t, err)
	_, err = g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer:    ptr,
		ItemID:     []byte("fifo-aw-2"),
		GroupID:    triadScope16(0x9201, 2),
		AtMS:       t0 + 1,
		Sequential: true,
		Payload:    triadMakePayload(9201, 2, 128),
	})
	require.NoError(t, err)

	// Provisionally claim head item 1 (TTL = 5s).
	cl, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
		MaxItems:    2,
		Provisional: true,
		LeaseTTLMS:  5_000,
		ClientID:    "w-aw-1",
	})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)
	require.Equal(t, e1.ItemKey, cl.Items[0].ItemIDHash)
	require.True(t, g.ReadyHub().IsAwaitingConfirm(ptr))

	// Park ptr for 80ms -> OnPointerParked deletes ptr from ReadyHub.
	require.NoError(t, g.ParkBucket(ctx, partID, epoch, stqueue.ParkBucketReq{Pointer: ptr, TTLMS: 80}))
	require.Equal(t, 0, g.ReadyHub().Len())

	// Advance past 80ms (still well before 5s provisional TTL) and run UnparkExpired.
	clk.Advance(100 * time.Millisecond)
	unp, hasMore, err := g.UnparkExpired(ctx, partID, epoch, clk.NowMS(), 100)
	require.NoError(t, err)
	require.Equal(t, 1, unp)
	require.False(t, hasMore)

	// ReadyHub must re-establish AwaitingConfirm=true (NOT drop it or make it selectable).
	require.Equal(t, 1, g.ReadyHub().Len())
	require.True(t, g.ReadyHub().IsAwaitingConfirm(ptr), "expired park on provisionally blocked FIFO must establish AwaitingConfirm")

	// Concurrent ClaimWork must not spin or evict ptr.
	sel0 := g.ReadyHub().SelectSeq()
	empty, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, ClientID: "w-aw-2"})
	require.NoError(t, err)
	require.Empty(t, empty.Items)
	require.Equal(t, sel0, g.ReadyHub().SelectSeq())
	require.True(t, g.ReadyHub().IsAwaitingConfirm(ptr))

	// Advance past provisional TTL and run shared RunPartitionLeaderMaint -> Scavenge wakes & delivers item 1.
	clk.Advance(5_100 * time.Millisecond)
	scav, _, scavErr, unpErr := g.RunPartitionLeaderMaint(ctx, partID, epoch, clk.NowMS(), stqueue.ScavengeReq{}, 100)
	require.NoError(t, scavErr)
	require.NoError(t, unpErr)
	require.Equal(t, 1, scav.ProvisionalRequeued)
	require.False(t, g.ReadyHub().IsAwaitingConfirm(ptr))

	cl2, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-aw-2"})
	require.NoError(t, err)
	require.Len(t, cl2.Items, 1)
	require.Equal(t, e1.ItemKey, cl2.Items[0].ItemIDHash)
}

// TestClusterParkExpiryShardBudgetAndRoundRobin verifies the shard-wide 4,096
// expiry budget, 512-op WAL chunking, round-robin starting partition rotation,
// ParkExpiryBudgetExhaustedTotal increment, and immediate queueLeaderDirty
// re-arming when expired parks remain.
func TestClusterParkExpiryShardBudgetAndRoundRobin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       1,
		numQueueShards: 1,
		queuePartCount: 3,
		rf:             1,
		clk:            clk,
		mutateNodeCfg: func(_ string, cfg *NodeConfig) {
			cfg.QueueLeaderInterval = time.Hour
			cfg.QueueMaintInterval = time.Hour
			cfg.KVCommitPersistInterval = 20 * time.Millisecond
		},
	})

	tbl := tc.coord.Table()
	sid := tbl.QueueShardIDs[0]
	priID := findQueueV2PrimaryNode(t, tc, sid)
	priNode := tc.nodes[priID]
	priQG := priNode.QueueGroup(sid)
	parts := priQG.sortedPartitionsSnapshot()
	require.Len(t, parts, 3)

	// Park 2,000 pointers per partition (6,000 total > 4,096 shard budget) via
	// direct batched WAL ops so setup stays fast.
	const perPart = 2000
	t0 := clk.NowMS()
	for pi, p := range parts {
		ops := make([]queueengine.WALOp, 0, perPart)
		for j := range perPart {
			ptr := triadMakePtr(uint64(pi+1), uint64(j/64+1), uint64(j%64+1), uint64(pi+1), uint64(j+1))
			ops = append(ops, queueengine.WALOp{
				Kind:         queueengine.OpParkBucket,
				NowMS:        t0,
				Pointer:      ptr,
				ParkWakeAtMS: t0 + 80,
			})
		}
		ep, active := p.activePrimaryEpoch()
		require.True(t, active)
		for start := 0; start < len(ops); start += 512 {
			end := min(start+512, len(ops))
			_, err := priQG.stagePrimaryBatchForTest(ctx, p.partID, ep, ops[start:end])
			require.NoError(t, err)
		}
	}
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	require.Equal(t, int64(3*perPart), priQG.MetricsSnapshot().ParkedPointers)

	// Advance past 80ms and run Pass 1: must cap at exactly 4,096 unparks,
	// increment ParkExpiryBudgetExhaustedTotal, and keep shard dirty!
	clk.AdvanceWall(150 * time.Millisecond)
	priNode.queueLeaderDirty.MarkDirty(sid)
	priNode.runQueueLeaderPass(ctx)

	vm1 := priQG.MetricsSnapshot()
	require.Equal(t, uint64(maxQueueUnparkPerShardPass), vm1.ParkExpiredTotal, "Pass 1 must cap at shard budget 4096")
	require.Equal(t, int64(3*perPart-maxQueueUnparkPerShardPass), vm1.ParkedPointers)
	require.Equal(t, uint64(1), vm1.ParkExpiryBudgetExhaustedTotal)
	require.Greater(t, priNode.queueLeaderDirty.Len(), 0, "exhausted budget must immediately re-arm queueLeaderDirty")

	// Pass 2 rotates starting partition and drains the remaining 1,904 expired parks.
	priNode.runQueueLeaderPass(ctx)
	vm2 := priQG.MetricsSnapshot()
	require.Equal(t, uint64(3*perPart), vm2.ParkExpiredTotal)
	require.Equal(t, int64(0), vm2.ParkedPointers)
	require.Equal(t, int64(0), vm2.ParkOldestOverdueMS)
	require.Equal(t, uint64(1), vm2.ParkExpiryBudgetExhaustedTotal, "Pass 2 finished within budget")
}

func (g *QueueGroup) stagePrimaryBatchForTest(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	ops []queueengine.WALOp,
) (partition.PartitionSeq, error) {
	part, err := g.preparePrimaryWrite(ctx, partID, epoch)
	if err != nil {
		return 0, err
	}
	defer part.endWrite()
	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return 0, err
	}
	seq, _, err := g.stageDeferredQueueOps(ctx, part, epoch, ops, nil, nil)
	return seq, err
}

// TestClusterParkExpiryAfterFailoverPromotionAndEmptyRelease verifies that a
// newly promoted RF3 primary expires parks inherited from the old primary
// (including releasing an empty parked descriptor) and converges all 3 replicas.
func TestClusterParkExpiryAfterFailoverPromotionAndEmptyRelease(t *testing.T) {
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
	oldPriID := findQueueV2PrimaryNode(t, tc, sid)
	oldQG := tc.nodes[oldPriID].QueueGroup(sid)
	parts := oldQG.sortedPartitionsSnapshot()
	partID := parts[0].partID
	ep, active := parts[0].activePrimaryEpoch()
	require.True(t, active)

	ptrLive := triadMakePtr(31, 31, 31, 31, 1)
	ptrEmpty := triadMakePtr(32, 32, 32, 32, 1)
	t0 := clk.NowMS()
	enq, err := oldQG.Enqueue(ctx, partID, ep, stqueue.EnqueueReq{
		Pointer:    ptrLive,
		ItemID:     []byte("failover-park-1"),
		GroupID:    triadScope16(0x9301, 1),
		AtMS:       t0,
		Sequential: true,
		Payload:    triadMakePayload(9301, 1, 128),
	})
	require.NoError(t, err)
	require.NoError(t, oldQG.ParkBucket(ctx, partID, ep, stqueue.ParkBucketReq{Pointer: ptrLive, TTLMS: 80}))
	require.NoError(t, oldQG.ParkBucket(ctx, partID, ep, stqueue.ParkBucketReq{Pointer: ptrEmpty, TTLMS: 80}))
	waitQueueV2RF3Converged(t, ctx, tc, sid, partID, parts[0].qv2.AppliedSeq())

	// Step down old primary and promote a follower.
	cur := tc.coord.Table()
	sr, ok := cur.Shard(sid)
	require.True(t, ok)
	var newPriID string
	for _, nid := range sr.InSync {
		if nid != oldPriID {
			newPriID = nid
			break
		}
	}
	require.NotEmpty(t, newPriID)
	_, err = tc.coord.Propose(ctx, Command{
		Type:            CmdTransferPrimary,
		ShardID:         sid,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		ProposerNodeID:  oldPriID,
		ProposerBootID:  cur.Nodes[oldPriID].BootID,
		CandidateBootID: cur.Nodes[newPriID].BootID,
		FromNode:        oldPriID,
		ToNode:          newPriID,
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		rep := tc.nodes[newPriID].Replica(sid)
		return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary
	}, 10*time.Second, 20*time.Millisecond)

	newPriNode := tc.nodes[newPriID]
	newQG := newPriNode.QueueGroup(sid)
	newPart := newQG.partition(partID)
	newEp, ok := newPart.activePrimaryEpoch()
	require.True(t, ok)

	// Advance past 80ms and run leader pass on the newly promoted primary.
	clk.AdvanceWall(150 * time.Millisecond)
	newPriNode.runQueueLeaderPass(ctx)

	vm := newQG.MetricsSnapshot()
	require.Equal(t, int64(0), vm.ParkedPointers)
	require.Equal(t, uint64(2), vm.ParkExpiredTotal)

	// Empty parked pointer must have been released; live sequential pointer must be claimable.
	_, _, _, _, _, emptyExists := newPart.qv2.PointerCounts(ptrEmpty)
	require.False(t, emptyExists, "empty parked pointer must be released after expiry on promoted primary")

	cl, err := newQG.ClaimWork(ctx, partID, newEp, stqueue.ClaimWorkReq{
		MaxItems:   1,
		LeaseTTLMS: 10_000,
		ClientID:   "w-failover",
	})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)
	require.Equal(t, enq.ItemKey, cl.Items[0].ItemIDHash)

	waitQueueV2RF3Converged(t, ctx, tc, sid, partID, newPart.qv2.AppliedSeq())
	priSnap, err := newQG.SnapshotLogicalState(ctx, partID, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
	require.NoError(t, err)
	for _, nid := range tc.nodeOrder {
		snap, err := tc.nodes[nid].QueueGroup(sid).SnapshotLogicalState(ctx, partID, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
		require.NoError(t, err)
		require.Equal(t, priSnap, snap)
	}
}

// TestClaimWorkVerifiedProvisionalConcurrentEnqueueNotStarvedByAwaitingConfirm
// is the P1 regression test reproducing the race in reconcileHubAfterClaim:
//  1. Worker provisionally claims the last available item on non-FIFO pointer A.
//  2. Concurrently (before reconcileHubAfterClaim runs), another request enqueues
//     a new item onto A and ReadyHub marks A selectable.
//  3. reconcileHubAfterClaim must NOT overwrite A with AwaitingConfirm — both
//     for normal ReadyHub selection (snapVer > 0) and direct selection (snapVer == 0).
func TestClaimWorkVerifiedProvisionalConcurrentEnqueueNotStarvedByAwaitingConfirm(t *testing.T) {
	t.Run("ReadyHubSelection_SnapVerPositive", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1766360000, 0))
		const (
			partID = partition.PartitionID(1)
			epoch  = partition.OwnershipEpoch(1)
		)
		h := newTriadSingleHarness(t, 9301, clk, &queueengine.ReadyHubOptions{
			Clock:              clk,
			MaxEntries:         128,
			MaxEntriesPerScope: 128,
		}, partID)
		g := h.group
		t0 := clk.NowMS()

		ptrA := triadMakePtr(1, 1, 1, 1, 1)
		eA1, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptrA,
			ItemID:  []byte("a-1"),
			GroupID: triadScope16(0x9310, 1),
			AtMS:    t0,
			Payload: triadMakePayload(9301, 1, 64),
		})
		require.NoError(t, err)

		// Enqueue 32 newer competing jobs on unrelated pointers.
		for i := range 32 {
			ptrB := triadMakePtr(2, 2, 2, uint64(i+1), 1)
			_, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptrB,
				ItemID:  []byte(fmt.Sprintf("b-%d", i)),
				GroupID: triadScope16(0x9320, uint64(i+1)),
				AtMS:    t0 + 500 + int64(i),
				Payload: triadMakePayload(9302, uint64(i+1), 64),
			})
			require.NoError(t, err)
		}

		// Provisionally claim A-1; inside verifyBeforeRecord (after ClaimBatch
		// returns RemainingCount=0 and strictly before reconcileHubAfterClaim),
		// enqueue A-2 onto pointer A.
		var eA2 queueengine.EnqueueResp
		cl1, err := g.ClaimWorkVerified(ctx, partID, epoch, stqueue.ClaimWorkReq{
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  10_000,
			ClientID:    "w-race-1",
		}, func() error {
			var eErr error
			eA2, eErr = g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptrA,
				ItemID:  []byte("a-2"),
				GroupID: triadScope16(0x9310, 2),
				AtMS:    t0 + 1,
				Payload: triadMakePayload(9301, 2, 64),
			})
			return eErr
		})
		require.NoError(t, err)
		require.Len(t, cl1.Items, 1)
		require.Equal(t, eA1.ItemKey, cl1.Items[0].ItemIDHash)

		// A must NOT be overwritten with AwaitingConfirm!
		require.False(t, g.ReadyHub().IsAwaitingConfirm(ptrA), "stale provisional reconcile must not overwrite freshly enqueued selectable pointer")
		require.NoError(t, g.ReadyHub().VerifyInvariants())

		// The very next ClaimWork must deliver A-2 immediately (0 of 32 newer jobs ahead of it).
		clk.Advance(10 * time.Millisecond)
		cl2, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "w-race-2",
		})
		require.NoError(t, err)
		require.Len(t, cl2.Items, 1)
		require.Equal(t, eA2.ItemKey, cl2.Items[0].ItemIDHash, "A-2 must be delivered immediately ahead of all 32 newer competing jobs")
	})

	t.Run("DirectSelection_SnapVerZero", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1766361000, 0))
		const (
			partID = partition.PartitionID(1)
			epoch  = partition.OwnershipEpoch(1)
		)
		h := newTriadSingleHarness(t, 9302, clk, &queueengine.ReadyHubOptions{
			Clock:              clk,
			MaxEntries:         64,
			MaxEntriesPerScope: 64,
		}, partID)
		g := h.group
		t0 := clk.NowMS()

		ptrA := triadMakePtr(1, 1, 1, 1, 1)
		eA1, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptrA,
			ItemID:  []byte("direct-a-1"),
			GroupID: triadScope16(0x9330, 1),
			AtMS:    t0,
			Payload: triadMakePayload(9303, 1, 64),
		})
		require.NoError(t, err)

		// Evict ptrA from ReadyHub and cap ReadyHub at 0? Better: drive
		// reconcileHubAfterClaim directly with snapVer == 0 to deterministically
		// exercise the directPick path under both concurrent-enqueue and idle cases.
		part := g.partition(partID)
		require.NotNil(t, part)

		// Case 1: direct pick (snapVer == 0) + concurrent enqueue A-2 before reconcile -> stays selectable!
		bResp, err := g.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
			Pointer:     ptrA,
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  10_000,
			ClientID:    "w-direct-1",
		})
		require.NoError(t, err)
		require.Len(t, bResp.Items, 1)
		require.Equal(t, eA1.ItemKey, bResp.Items[0].ItemKey)
		require.Equal(t, int64(0), bResp.RemainingCount)

		g.ReadyHub().OnPointerEmpty(ptrA)
		eA2, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptrA,
			ItemID:  []byte("direct-a-2"),
			GroupID: triadScope16(0x9330, 2),
			AtMS:    t0 + 1,
			Payload: triadMakePayload(9303, 2, 64),
		})
		require.NoError(t, err)

		// Enqueue 32 newer competing jobs, then run reconcileHubAfterClaim with snapVer == 0.
		for i := range 32 {
			ptrB := triadMakePtr(2, 2, 2, uint64(i+1), 1)
			_, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptrB,
				ItemID:  []byte(fmt.Sprintf("direct-b-%d", i)),
				GroupID: triadScope16(0x9340, uint64(i+1)),
				AtMS:    t0 + 500 + int64(i),
				Payload: triadMakePayload(9304, uint64(i+1), 64),
			})
			require.NoError(t, err)
		}

		g.reconcileHubAfterClaim(part, ptrA, stqueue.DefaultScopePriority, 0, stqueue.ClaimWorkReq{
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  10_000,
			ClientID:    "w-direct-1",
		}, bResp, clk.NowMS())

		require.False(t, g.ReadyHub().IsAwaitingConfirm(ptrA), "direct-selection reconcile must not overwrite freshly enqueued work with AwaitingConfirm")
		require.NoError(t, g.ReadyHub().VerifyInvariants())

		clk.Advance(10 * time.Millisecond)
		cl2, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "w-direct-2",
		})
		require.NoError(t, err)
		require.Len(t, cl2.Items, 1)
		require.Equal(t, eA2.ItemKey, cl2.Items[0].ItemIDHash)

		// Case 2: direct pick (snapVer == 0) with NO concurrent enqueue -> establishes AwaitingConfirm!
		ptrC := triadMakePtr(3, 3, 3, 3, 1)
		_, err = g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptrC,
			ItemID:  []byte("direct-c-1"),
			GroupID: triadScope16(0x9350, 1),
			AtMS:    t0,
			Payload: triadMakePayload(9305, 1, 64),
		})
		require.NoError(t, err)
		bRespC, err := g.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
			Pointer:     ptrC,
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  10_000,
			ClientID:    "w-direct-c",
		})
		require.NoError(t, err)
		require.Len(t, bRespC.Items, 1)
		g.ReadyHub().OnPointerEmpty(ptrC)
		g.reconcileHubAfterClaim(part, ptrC, stqueue.DefaultScopePriority, 0, stqueue.ClaimWorkReq{
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  10_000,
			ClientID:    "w-direct-c",
		}, bRespC, clk.NowMS())
		require.True(t, g.ReadyHub().IsAwaitingConfirm(ptrC), "direct-selection reconcile with no remaining unreserved work must establish AwaitingConfirm")
		require.NoError(t, g.ReadyHub().VerifyInvariants())
	})
}
