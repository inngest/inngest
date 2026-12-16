package cluster

import (
	"context"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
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
	primaryTbl := primaryNode.QueueShard(sid0).Table()
	followerTbl := followerNode.QueueShard(sid0).Table()

	// 1. Healthy primary with nothing parked takes the zero-WAL fast path.
	lsnBefore := primaryTbl.AppliedLSN()
	require.NoError(t, c.QueueWakeGroup(ctx, stqueue.WakeGroupReq{GroupScope: g0}))
	require.NoError(t, c.QueueWakeGroup(ctx, stqueue.WakeGroupReq{GroupScope: g0, Pointer: &ptr0}))
	require.Equal(t, lsnBefore, primaryTbl.AppliedLSN(), "idle WakeGroup on healthy primary must write 0 WAL records")

	// 2. Direct Table.WakeGroup on follower's QueueShard must fail with ErrFenced
	// (via runtimeWriteGate.checkPrimaryWrite), never silently return nil.
	require.ErrorIs(t, followerTbl.WakeGroup(ctx, stqueue.WakeGroupReq{GroupScope: g0}), stqueue.ErrFenced)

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

	// Restore valid lease on primary, then fence the underlying queue shard store
	// to prove both runtimeWriteGate.checkPrimaryWrite() and recheckRead() reject
	// a fenced primary on the zero-WAL fast path.
	rep.lease.RecordRenewal(tc.clk.MonoNow(), 5*time.Second)
	primaryNode.mu.RLock()
	primaryMS := primaryNode.replicas[sid0]
	primaryNode.mu.RUnlock()
	require.NotNil(t, primaryMS)
	primaryMS.queue.Fence()
	t.Cleanup(func() {
		primaryMS.queue.Unfence(sr0.Epoch)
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
	primaryMS.queue.Unfence(sr0.Epoch)
	validatedMS, _, termBefore, err := primaryNode.validateQueueShardByGroup(ClientHeader{
		ShardID:      sid0,
		TableVersion: tbl.Version,
	}, g0, false)
	require.NoError(t, err)
	require.Equal(t, primaryMS, validatedMS)
	require.Greater(t, termBefore, uint64(0))
	require.ErrorAs(t, recheckRead(primaryMS, termBefore+1, nil), &npErr, "recheckRead must reject term mismatch after nil WakeGroup")
}
