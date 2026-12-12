package cluster

import (
	"fmt"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/stretchr/testify/require"
)

// TestQueueColdRunCatchupAndRPC verifies:
//  1. Evicted tracked runs (singleton + FinalizeOnEmpty) and spilled pending
//     finalizes survive 2-family file-snapshot catchup (Data + Aux Pebble) onto
//     a wiped/restarted follower in a real 3-node TCP cluster.
//  2. Primary and caught-up follower have bit-for-bit identical RunTrackerDigest,
//     RunTrackerSnapshot, SingletonSnapshot, and VerifyRunTrackerInvariants() == nil.
//  3. QueueGetSingleton and QueueInspectRun RPCs serve evicted runs cleanly and
//     wide CancelPointer drains spilled pending finalizes across failover/catchup.
func TestQueueColdRunCatchupAndRPC(t *testing.T) {
	fc := newFinalizeProdCluster(t, finalizeProdClusterOpts{
		arenaMaxBytes:   4 << 20,
		maxKHot:         2,
		minKHot:         1,
		queueLeaderIntv: 50 * time.Millisecond,
		queueMaintIntv:  100 * time.Millisecond,
		ctxTimeout:      90 * time.Second,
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

	nowMS := fc.clk.NowMS()
	const numEvictedRuns = 40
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

	// Spill future L0 items + evict tracked runs into Pebble ColdIndex & cut 0x13 checkpoint.
	fc.kickColdSpill(sid)
	fc.assertReplicaRunTrackerParity(sid, 2, "before_follower_wipe")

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
	// file-snapshot catchup (Data + Aux Pebble containing evicted 't'/'l'/'u').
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

	fc.wipeAndRestartNode(fc.origPrimary)
	fc.assertReplicaRunTrackerParity(sid, 2, "after_2family_catchup")

	// Verify bit-for-bit RunTrackerDigest, SingletonSnapshot, and VerifyRunTrackerInvariants
	// across primary and caught-up follower!
	sr, exists := fc.coord.Table().Shard(sid)
	require.True(t, exists)
	pQS := fc.liveNode(sr.Primary).QueueShard(sid)
	require.NotNil(t, pQS)
	pDigest := pQS.Table().RunTrackerDigest()
	pSglSnap := pQS.Table().SingletonSnapshot()
	for _, nid := range sr.InSync {
		qs := fc.liveNode(nid).QueueShard(sid)
		require.NotNil(t, qs)
		require.Equal(t, pDigest, qs.Table().RunTrackerDigest(), "node %s digest mismatch after catchup", nid)
		require.True(t, queueengine.SingletonSnapshotsEqual(pSglSnap, qs.Table().SingletonSnapshot()),
			"node %s singleton snapshot mismatch after catchup", nid)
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

	// Verify MsgQueueGetSingleton RPC surfaces ColdIndex errors instead of
	// silently returning (zero, false, nil) when the primary shard is closed/draining.
	primaryNode := fc.liveNode(sr.Primary)
	require.NotNil(t, primaryNode)
	primaryQS := primaryNode.QueueShard(sid)
	require.NotNil(t, primaryQS)
	require.NoError(t, primaryQS.Close())
	_, _, rpcErr := c.QueueGetSingleton(ctx, l4, sglKeys[0])
	require.Error(t, rpcErr, "QueueGetSingleton RPC must surface error when shard/ColdIndex is closed")
}
