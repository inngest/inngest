package cluster

import (
	"context"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/stretchr/testify/require"
)

func TestQueueWakeGroup_FastPathFencingAndLeaseRecheck(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 1, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 1)
	tbl := tc.coord.Table()

	sid0 := shardIDs[0]
	sr0, ok := tbl.Shard(sid0)
	require.True(t, ok)
	require.NotEmpty(t, sr0.Primary)

	var followerID string
	for _, m := range sr0.InSync {
		if m != sr0.Primary {
			followerID = m
			break
		}
	}
	require.NotEmpty(t, followerID)

	g0 := findQueueGroupForShard(t, tbl, sid0, 55)
	ptr0 := makeQueuePointerForGroup(g0, 1, 10)
	primaryNode := tc.nodes[sr0.Primary]
	followerNode := tc.nodes[followerID]
	primaryQG := primaryNode.QueueGroup(sid0)
	followerQG := followerNode.QueueGroup(sid0)
	pid0, ep0 := queueGroupPartitionForScope(t, tbl, primaryQG, g0)

	// 1. Healthy primary with nothing parked takes the zero-WAL fast path.
	lsnBefore := primaryQG.AppliedLSN()
	require.NoError(t, c.QueueWakeGroup(ctx, stqueue.WakeGroupReq{GroupScope: g0}))
	require.NoError(t, c.QueueWakeGroup(ctx, stqueue.WakeGroupReq{GroupScope: g0, Pointer: &ptr0}))
	require.Equal(t, lsnBefore, primaryQG.AppliedLSN(), "idle WakeGroup on healthy primary must write 0 WAL records")

	// 2. Direct QueueGroup.WakeGroup on follower must fail with ErrNotPrimary
	// (via runtime write gate), never silently return nil.
	require.ErrorIs(t, followerQG.WakeGroup(ctx, pid0, ep0, stqueue.WakeGroupReq{GroupScope: g0}), queueengine.ErrNotPrimary)

	// 3. Direct MsgQueueWakeGroup RPC to follower must reject with *NotPrimaryError.
	rawReq, err := EncodeQueueWakeGroupReq(QueueWakeGroupReq{
		Header: ClientHeader{ShardID: sid0, TableVersion: tbl.Version},
		Req:    stqueue.WakeGroupReq{GroupScope: g0},
	})
	require.NoError(t, err)

	respID, respBytes, err := followerNode.HandleRPC(ctx, MsgQueueWakeGroup, rawReq)
	require.NoError(t, err)
	require.Equal(t, MsgQueueWakeGroup, respID)
	folResp, err := DecodeQueueWakeGroupResp(respBytes)
	require.NoError(t, err)
	var npErr *NotPrimaryError
	require.ErrorAs(t, DecodeWireError(folResp.Err), &npErr, "follower MsgQueueWakeGroup must return NotPrimaryError")
	require.Equal(t, sr0.Primary, npErr.PrimaryNode)

	// 4. Primary with revoked lease must reject MsgQueueWakeGroup with *NotPrimaryError
	// even when nothing is parked.
	rep := primaryNode.Replica(sid0)
	rep.lease.Revoke()

	respID, respBytes, err = primaryNode.HandleRPC(ctx, MsgQueueWakeGroup, rawReq)
	require.NoError(t, err)
	require.Equal(t, MsgQueueWakeGroup, respID)
	revokedResp, err := DecodeQueueWakeGroupResp(respBytes)
	require.NoError(t, err)
	require.ErrorAs(t, DecodeWireError(revokedResp.Err), &npErr, "lease-revoked primary MsgQueueWakeGroup must return NotPrimaryError")

	// Restore valid lease on primary, then fence the underlying queue group store
	// to prove both write gate and recheckRead() reject a fenced primary on the
	// zero-WAL fast path.
	rep.lease.RecordRenewal(tc.clk.MonoNow(), 5*time.Second)
	primaryNode.mu.RLock()
	primaryMS := primaryNode.replicas[sid0]
	primaryNode.mu.RUnlock()
	require.NotNil(t, primaryMS)
	_, _, _, _ = primaryMS.queueGroup.Fence()
	t.Cleanup(func() {
		primaryMS.queueGroup.Unfence(sr0.Epoch)
	})

	respID, respBytes, err = primaryNode.HandleRPC(ctx, MsgQueueWakeGroup, rawReq)
	require.NoError(t, err)
	require.Equal(t, MsgQueueWakeGroup, respID)
	fencedResp, err := DecodeQueueWakeGroupResp(respBytes)
	require.NoError(t, err)
	require.ErrorAs(t, DecodeWireError(fencedResp.Err), &npErr, "fenced primary MsgQueueWakeGroup must return NotPrimaryError")

	// Unfence and confirm validateQueueShardByGroup(..., false) (used by
	// MsgQueueWakeGroup) returns a non-zero live termBefore so recheckRead
	// rejects Term 1->2->3 ABA even when WakeGroup takes the zero-WAL fast path.
	primaryMS.queueGroup.Unfence(sr0.Epoch)
	validatedMS, _, termBefore, err := primaryNode.validateQueueShardByGroup(ClientHeader{
		ShardID:      sid0,
		TableVersion: tbl.Version,
	}, g0, false)
	require.NoError(t, err)
	require.Equal(t, primaryMS, validatedMS)
	require.Greater(t, termBefore, uint64(0))
	require.ErrorAs(t, recheckRead(primaryMS, termBefore+1, nil), &npErr, "recheckRead must reject term mismatch after nil WakeGroup")
}
