package cluster

import (
	"context"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/stretchr/testify/require"
)

// the primary's leader pass runs the run tracker reconcile tick.  a counted
// job that is not in the table on any replica is removed through an
// OpReconcileRun record, the run gets its F, and every replica ends with the
// same tracker and passes the tracker-vs-table invariant.
func TestQueueFinalizeReconcileRepairsMissingJobOnEveryReplica(t *testing.T) {
	fc := newFinalizeProdCluster(t, finalizeProdClusterOpts{
		arenaMaxBytes: 128 << 10,
		maxKHot:       8,
		minKHot:       2,
	})
	ctx := fc.ctx
	c := fc.client
	tbl := fc.coord.Table()

	l4 := findQueueGroupForShard(t, tbl, fc.sid0, 7301)
	ptrStep := makeFinalizeScopePointer(testBytes16(0x21), testBytes16(0x22), testBytes16(0x23), l4, 1, 301)
	ownerID := testBytes16(0x61)
	nowMS := fc.clk.NowMS()
	run := makeFinalizeULIDGroup(nowMS, 31)

	_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer:         ptrStep,
		ItemID:          []byte("reconcile-start"),
		GroupID:         run,
		AtMS:            nowMS - 10,
		Payload:         []byte("start"),
		FinalizeOnEmpty: true,
	})
	require.NoError(t, err)
	cb, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrStep,
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		OwnerID:     ownerID,
		ClientID:    "reconcile-w",
	})
	require.NoError(t, err)
	require.Len(t, cb.Items, 1)
	_, err = c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: cb.Items[0].ItemIDHash,
		LeaseToken: cb.Items[0].LeaseToken,
		LeaseTTLMS: 10_000,
		ClientID:   "reconcile-w",
	})
	require.NoError(t, err)
	fc.assertReplicaRunTrackerParity(fc.sid0, 2, "after confirm")

	// every replica counts a job that the table does not have.
	phantom := stqueue.HashItemID([]byte("reconcile-phantom"))
	sr, ok := fc.coord.Table().Shard(fc.sid0)
	require.True(t, ok)
	for _, nid := range sr.InSync {
		n := fc.liveNode(nid)
		require.NotNil(t, n)
		qs := n.QueueShard(fc.sid0)
		require.NotNil(t, qs)
		require.True(t, qs.Table().AddPhantomRunTrackerJobForTest(run, phantom, ptrStep.PointerHash()), "inject on %s", nid)
	}

	// the Start ack leaves the run with only the phantom job, so no F yet,
	// unless the reconcile tick already ran.
	require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: cb.Items[0].ItemIDHash,
		LeaseToken: cb.Items[0].LeaseToken,
		ClientID:   "reconcile-w",
	}))

	queueTCPWaitUntil(t, 15*time.Second, "reconcile repairs the run", func() bool {
		ins, iErr := c.QueueInspectRun(ctx, l4, run)
		return iErr == nil && ins.Tracked && ins.Finalizing && ins.NormalJobs == 0
	})
	fc.assertReplicaRunTrackerParity(fc.sid0, 2, "after reconcile")

	sr, ok = fc.coord.Table().Shard(fc.sid0)
	require.True(t, ok)
	for _, nid := range sr.InSync {
		qs := fc.liveNode(nid).QueueShard(fc.sid0)
		require.NotNil(t, qs)
		qt := qs.Table()
		require.NoError(t, qt.CheckRunTrackerAgainstTable(context.Background()), "node %s", nid)
		require.Equal(t, uint64(1), qt.RunTrackerStats().Repairs[queueengine.ReconcileKindDropMissing], "node %s drop_missing repairs", nid)
		require.NoError(t, qs.UnhealthyError(), "node %s", nid)
	}
	primary := fc.primaryQueueShard(fc.sid0)
	require.NotNil(t, primary)
	require.Equal(t, uint64(1), primary.Table().RunTrackerStats().Found[queueengine.ReconcileKindDropMissing])
}
