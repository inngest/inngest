package cluster

import (
	"fmt"
	"slices"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/stretchr/testify/require"
)

// TestQueueColdRunCatchupAndRPC verifies:
//  1. Evicted tracked runs (singleton + armed FinalizeOnEmpty) and spilled
//     pending finalizes ('f'/'k') survive 2-family file-snapshot catchup
//     (Data + Aux Pebble) onto a wiped/restarted follower in a real 3-node TCP cluster.
//  2. Primary and caught-up follower have bit-for-bit identical RunTrackerDigest,
//     RunTrackerSnapshotErr, SingletonSnapshotErr, positive evicted run & pending
//     counts, and VerifyRunTrackerInvariants() == nil.
//  3. After planned TransferPrimary to the caught-up node, all spilled finalize
//     jobs materialize, claim, and ack cleanly to 0 across both replicas.
//  4. QueueGetSingleton RPC surfaces live ErrColdIndexDraining on an open primary
//     without returning unheld, and recovers immediately once drain completes.
func TestQueueColdRunCatchupAndRPC(t *testing.T) {
	fc := newFinalizeProdCluster(t, finalizeProdClusterOpts{
		arenaMaxBytes:        4 << 20,
		finalizePoolMaxBytes: 2 * finalizeArenaChunkBytes, // 2 slots -> forces pendingFinalizes overflow into ColdIndex 'f'/'k'
		maxKHot:              2,
		minKHot:              1,
		queueLeaderIntv:      50 * time.Millisecond,
		queueMaintIntv:       100 * time.Millisecond,
		ctxTimeout:           90 * time.Second,
	})
	defer fc.close()

	ctx := fc.ctx
	c := fc.client
	tbl := fc.coord.Table()
	sid := fc.sid0

	l4 := findQueueGroupForShard(t, tbl, sid, 8101)
	l1 := testBytes16(0x51)
	l2 := testBytes16(0x52)
	l3 := testBytes16(0x53)
	ptr := makeFinalizeScopePointer(l1, l2, l3, l4, 1, 101)
	ptrCancel := makeFinalizeScopePointer(l1, l2, l3, l4, 2, 102)
	ptrFOE := makeFinalizeScopePointer(l1, l2, l3, l4, 3, 103)
	finPtr := stqueue.FinalizePointer(ptrFOE.Scope)

	nowMS := fc.clk.NowMS()
	const numEvictedRuns = 40
	const numFOERuns = 12
	gids := make([][16]byte, numEvictedRuns)
	sglKeys := make([][16]byte, numEvictedRuns)
	for i := 0; i < numEvictedRuns; i++ {
		gids[i] = makeFinalizeULIDGroup(nowMS, uint32(1000+i))
		sglKeys[i] = stqueue.HashSingletonKey(fmt.Sprintf("cluster-cold-sgl-%d", i))
		targetPtr := ptr
		if i >= numEvictedRuns/2 {
			targetPtr = ptrCancel
		}
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer:          targetPtr,
			ItemID:           []byte(fmt.Sprintf("cr-item-%d", i)),
			GroupID:          gids[i],
			AtMS:             nowMS + 1000,
			Payload:          []byte("cluster-cold-run"),
			SingletonKeyHash: sglKeys[i],
			HasSingletonKey:  true,
			TrackSingleton:   true,
		})
		require.NoError(t, err)
	}

	// Arm numFOERuns FinalizeOnEmpty runs (non-provisional ClaimBatch + Requeue),
	// then cancel ptrFOE BEFORE snapshot catchup so 2 finalize jobs fill the 128 B
	// finalize pool and the remaining 10 overflow into pendingFinalizes -> ColdIndex 'f'/'k'.
	foeGIDs := make([][16]byte, numFOERuns)
	for i := 0; i < numFOERuns; i++ {
		foeGIDs[i] = makeFinalizeULIDGroup(nowMS, uint32(5000+i))
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer:         ptrFOE,
			ItemID:          []byte(fmt.Sprintf("cr-foe-%d", i)),
			GroupID:         foeGIDs[i],
			AtMS:            nowMS,
			Payload:         []byte("foe-start"),
			FinalizeOnEmpty: true,
		})
		require.NoError(t, err)
	}
	armed := 0
	for armed < numFOERuns {
		cl, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:    ptrFOE,
			MaxItems:   numFOERuns - armed,
			LeaseTTLMS: 10_000,
			ClientID:   "arm-foe",
		})
		require.NoError(t, err)
		if len(cl.Items) == 0 {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		for _, it := range cl.Items {
			require.NoError(t, c.QueueRequeue(ctx, stqueue.RequeueReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				NewAtMS:    nowMS + 60_000,
				ClientID:   "arm-foe",
			}))
			armed++
		}
	}
	for _, fg := range foeGIDs {
		ins, err := c.QueueInspectRun(ctx, l4, fg)
		require.NoError(t, err)
		require.True(t, ins.Tracked && !ins.Finalizing && ins.NormalJobs == 1, "expected armed FOE run %x", fg)
	}
	require.NoError(t, c.QueueCancelPointer(ctx, ptrFOE))

	// Spill future L0 items + evict tracked runs & overflowed pendingFinalizes into Pebble ColdIndex.
	fc.kickColdSpill(sid)
	fc.assertReplicaRunTrackerParity(sid, 2, "before_follower_wipe")

	// Assert positive evicted run count AND positive spilled pending-finalize count BEFORE catchup!
	srBefore, exists := fc.coord.Table().Shard(sid)
	require.True(t, exists)
	for _, nid := range srBefore.InSync {
		qs := fc.liveNode(nid).QueueShard(sid)
		require.NotNil(t, qs)
		evRuns, evPend := qs.Table().ColdRunCounts()
		require.GreaterOrEqual(t, evRuns, int64(numEvictedRuns), "node %s must have evicted runs before catchup", nid)
		require.Greater(t, evPend, int64(0), "node %s must have spilled pending finalizes in ColdIndex before catchup", nid)
	}

	// Confirm RPC reads work for evicted singleton runs on primary.
	for _, idx := range []int{0, numEvictedRuns/2 - 1, numEvictedRuns - 1} {
		owner, held, err := c.QueueGetSingleton(ctx, l4, sglKeys[idx])
		require.NoError(t, err)
		require.True(t, held, "expected singleton %d held", idx)
		require.Equal(t, gids[idx], owner)

		ins, err := c.QueueInspectRun(ctx, l4, gids[idx])
		require.NoError(t, err)
		require.True(t, ins.Tracked && ins.HasSingleton && ins.NormalJobs == 1)
	}

	// Stop origPrimary (triggering PacificA failover to survivingFollower),
	// write extra WAL records + reclaim WAL on the new primary so old segments
	// are trimmed, then wipe and restart origPrimary to force real 2-family
	// file-snapshot catchup (Data + Aux Pebble containing evicted 't'/'l'/'u'/'f'/'k').
	fc.stopNode(fc.origPrimary)
	queueTCPWaitUntil(t, 12*time.Second, "sid failover to survivingFollower", func() bool {
		sr, ok := fc.coord.Table().Shard(sid)
		return ok && sr.Primary == fc.survivingFollower
	})
	for i := 0; i < 120; i++ {
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("pad-wal-%d", i)),
			GroupID: makeFinalizeULIDGroup(nowMS, uint32(9000+i)),
			AtMS:    nowMS + 1000,
			Payload: make([]byte, 512),
		})
		require.NoError(t, err)
	}
	fc.kickColdSpill(sid)
	fc.kickColdSpill(sid)

	rejoinSpy := fc.wipeAndRestartNode(fc.origPrimary)
	// the controller can still have a catchup report after the snapshot arrives.
	// transfer checks the report for this node even when two replicas agree.
	queueTCPWaitUntil(t, 12*time.Second, "restored node eligible for transfer", func() bool {
		tbl := fc.coord.Table()
		row, ok := tbl.Shard(sid)
		if !ok || !slices.Contains(row.InSync, fc.origPrimary) {
			return false
		}
		reports := fc.coord.LatestReports()
		if _, ok := reports[fc.origPrimary].Report.Shards[sid]; !ok {
			return false
		}
		_, ineligible := transferTargetReportIneligible(tbl, row, fc.origPrimary, reports, fc.clk.MonoNow(), tbl.LeaseTTL(), false)
		return !ineligible
	})
	fc.assertReplicaRunTrackerParity(sid, 2, "after_2family_catchup")

	// Confirm real 2-family file snapshot transfer (Data blocks + Aux Pebble files).
	starts, blocks, aux := rejoinSpy.counts(sid)
	require.Greater(t, starts, 0, "expected file-snapshot catchup start on %s", fc.origPrimary)
	require.Greater(t, blocks, 0, "expected Data block transfer on %s", fc.origPrimary)
	require.Greater(t, aux, 0, "expected Aux Pebble ColdIndex file transfer on %s", fc.origPrimary)

	// Verify bit-for-bit RunTrackerDigest, RunTrackerSnapshotErr, SingletonSnapshotErr,
	// positive evicted run & pending finalize counts, and VerifyRunTrackerInvariants
	// across primary and caught-up follower!
	sr, exists := fc.coord.Table().Shard(sid)
	require.True(t, exists)
	pQS := fc.liveNode(sr.Primary).QueueShard(sid)
	require.NotNil(t, pQS)
	pDigest := pQS.Table().RunTrackerDigest()
	pRunSnap, err := pQS.Table().RunTrackerSnapshotErr()
	require.NoError(t, err)
	pSglSnap, err := pQS.Table().SingletonSnapshotErr()
	require.NoError(t, err)
	for _, nid := range sr.InSync {
		qs := fc.liveNode(nid).QueueShard(sid)
		require.NotNil(t, qs)
		evRuns, evPend := qs.Table().ColdRunCounts()
		require.GreaterOrEqual(t, evRuns, int64(numEvictedRuns), "node %s evicted runs after catchup", nid)
		require.Greater(t, evPend, int64(0), "node %s evicted pending finalizes after catchup", nid)
		require.Equal(t, pDigest, qs.Table().RunTrackerDigest(), "node %s digest mismatch after catchup", nid)
		nRunSnap, rErr := qs.Table().RunTrackerSnapshotErr()
		require.NoError(t, rErr)
		require.True(t, queueengine.RunTrackerSnapshotsEqual(pRunSnap, nRunSnap),
			"node %s run tracker snapshot mismatch after catchup", nid)
		nSglSnap, sErr := qs.Table().SingletonSnapshotErr()
		require.NoError(t, sErr)
		require.True(t, queueengine.SingletonSnapshotsEqual(pSglSnap, nSglSnap),
			"node %s singleton snapshot mismatch after catchup", nid)
		require.NoError(t, qs.Table().VerifyRunTrackerInvariants())
	}

	// Planned primary transfer to the caught-up node (origPrimary) so the node
	// restored from the 2-family snapshot serves all subsequent finalize draining,
	// wide cancels, and RPCs!
	require.NoError(t, c.TransferPrimary(ctx, sid, fc.origPrimary))
	queueTCPWaitUntil(t, 12*time.Second, "sid primary transferred to caught-up node", func() bool {
		cur, ok := fc.coord.Table().Shard(sid)
		return ok && cur.Primary == fc.origPrimary && len(cur.InSync) >= 2
	})

	// Claim and ack ALL numFOERuns finalize jobs on the caught-up primary (forcing
	// materialization of all spilled ColdIndex 'f'/'k' entries) and verify parity!
	drainedFin := 0
	drainDeadline := time.Now().Add(20 * time.Second)
	for drainedFin < numFOERuns && time.Now().Before(drainDeadline) {
		cl, cErr := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:    finPtr,
			MaxItems:   4,
			LeaseTTLMS: 10_000,
			ClientID:   "drain-fin-after-catchup",
		})
		require.NoError(t, cErr)
		if len(cl.Items) == 0 {
			time.Sleep(15 * time.Millisecond)
			continue
		}
		for _, it := range cl.Items {
			require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				ClientID:   "drain-fin-after-catchup",
			}))
			drainedFin++
		}
	}
	require.Equal(t, numFOERuns, drainedFin, "all spilled finalize jobs must drain after failover to caught-up node")
	fc.assertReplicaRunTrackerParity(sid, 2, "after_finalize_drain_on_caught_up_primary")
	srAfterDrain, ok := fc.coord.Table().Shard(sid)
	require.True(t, ok)
	for _, nid := range srAfterDrain.InSync {
		qs := fc.liveNode(nid).QueueShard(sid)
		require.NotNil(t, qs)
		_, evPend := qs.Table().ColdRunCounts()
		require.Equal(t, int64(0), evPend, "node %s evictedPendingFinCount must reach 0 after draining all finalize jobs", nid)
		require.NoError(t, qs.Table().VerifyRunTrackerInvariants())
	}

	// Run wide CancelPointer on ptrCancel (all evicted runs on ptrCancel) and
	// verify singletons release atomically across primary and follower!
	require.NoError(t, c.QueueCancelPointer(ctx, ptrCancel))
	fc.assertReplicaRunTrackerParity(sid, 2, "after_wide_cancel_pointer")

	for i := numEvictedRuns / 2; i < numEvictedRuns; i++ {
		_, held, err := c.QueueGetSingleton(ctx, l4, sglKeys[i])
		require.NoError(t, err)
		require.False(t, held, "wide CancelPointer must release evicted singleton %d", i)
	}
	for i := 0; i < numEvictedRuns/2; i++ {
		owner, held, err := c.QueueGetSingleton(ctx, l4, sglKeys[i])
		require.NoError(t, err)
		require.True(t, held, "unrelated evicted singleton %d must remain held", i)
		require.Equal(t, gids[i], owner)
	}

	// Verify MsgQueueGetSingleton RPC surfaces live ErrColdIndexDraining on an
	// OPEN, LIVE primary shard (without closing the primary) instead of silently
	// returning (zero, false, nil), and immediately recovers once reads resume.
	primaryNode := fc.liveNode(fc.origPrimary)
	require.NotNil(t, primaryNode)
	primaryQS := primaryNode.QueueShard(sid)
	require.NotNil(t, primaryQS)
	pebIdx, isPebble := primaryQS.Table().ColdIndex().(*queueengine.PebbleColdIndex)
	require.True(t, isPebble, "expected live PebbleColdIndex on primary queue shard")

	resumeReads := pebIdx.PauseReadsForDrain()
	_, _, drainErr := c.QueueGetSingleton(ctx, l4, sglKeys[0])
	resumeReads()
	require.Error(t, drainErr, "QueueGetSingleton RPC must surface live ErrColdIndexDraining while primary stays open")

	ownerAfter, heldAfter, afterErr := c.QueueGetSingleton(ctx, l4, sglKeys[0])
	require.NoError(t, afterErr)
	require.True(t, heldAfter, "evicted singleton must remain held once ColdIndex read drain clears")
	require.Equal(t, gids[0], ownerAfter)
}
