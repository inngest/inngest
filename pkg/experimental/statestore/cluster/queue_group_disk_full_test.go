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
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func requireDiskFull(t *testing.T, err error) {
	t.Helper()
	oe, ok := asOverloadError(err)
	require.True(t, ok, "want a disk full rejection, got %v", err)
	require.Equal(t, shard.OverloadDiskFull, oe.Reason)
}

// every replica has a full disk.  the queue must drain, and the followers must
// apply the same records.
func TestQueueGroupDrainsWhileDiskFull(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1_767_300_000, 0))
	rf3 := newTestRF3QueueGroup(t, 931, clk, testQGroupOpts{}, 93100)
	const partID partition.PartitionID = 401
	const ep partition.OwnershipEpoch = 1
	pri := rf3.primaryNode()
	require.NoError(t, pri.group.InitPartition(ctx, partID, ep))
	pri.group.MarkCPActivated(partID, ep)

	ptr := makeTestPtr(141, 1)
	const jobs = 6
	for i := range jobs {
		_, err := pri.group.Enqueue(ctx, partID, ep, makeTestEnqueueReq(ptr, fmt.Sprintf("job-%d", i), clk.NowMS(), []byte("x")))
		require.NoError(t, err)
	}
	for _, n := range rf3.nodes {
		n.wc.SetDiskSpaceLimits(2<<30, 90, 85)
		n.wc.UpdateDiskSpace(8<<30, 100<<30)
		require.True(t, n.wc.DiskFull())
	}

	claim, err := pri.group.ClaimBatch(ctx, partID, ep, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   jobs,
		LeaseTTLMS: 20_000,
		ClientID:   "w",
	})
	require.NoError(t, err)
	require.Len(t, claim.Items, jobs)
	ackReq := func(i int) queueengine.AckLeaseReq {
		return queueengine.AckLeaseReq{
			ItemKey:  claim.Items[i].ItemKey,
			Token:    claim.Items[i].Token,
			ClientID: "w",
		}
	}
	for i := range claim.Items {
		conf, err := pri.group.ConfirmLease(ctx, partID, ep, queueengine.ConfirmLeaseReq{
			ItemKey:    claim.Items[i].ItemKey,
			Token:      claim.Items[i].Token,
			LeaseTTLMS: 20_000,
			ClientID:   "w",
		})
		require.NoError(t, err)
		claim.Items[i].Token = conf.Token
	}

	require.NoError(t, pri.group.ExtendLease(ctx, partID, ep, queueengine.ExtendLeaseReq{
		ItemKey:       claim.Items[0].ItemKey,
		Token:         claim.Items[0].Token,
		NewLeaseTTLMS: 40_000,
		ClientID:      "w",
	}))
	require.NoError(t, pri.group.AckLease(ctx, partID, ep, ackReq(0)))
	_, err = pri.group.CommitLease(ctx, partID, ep, queueengine.CommitLeaseReq{Ack: ackReq(1)})
	require.NoError(t, err)
	require.NoError(t, pri.group.Requeue(ctx, partID, ep, queueengine.RequeueReq{
		ItemKey:  claim.Items[2].ItemKey,
		Token:    claim.Items[2].Token,
		NewAtMS:  clk.NowMS() + 1_000,
		ClientID: "w",
	}))

	// these add data, so the full disk rejects them.  a rejected op changes
	// nothing and its lease stays valid.
	_, err = pri.group.Enqueue(ctx, partID, ep, makeTestEnqueueReq(ptr, "new", clk.NowMS(), []byte("x")))
	requireDiskFull(t, err)
	_, err = pri.group.CommitLease(ctx, partID, ep, queueengine.CommitLeaseReq{
		Ack:  ackReq(3),
		Next: []stqueue.EnqueueReq{makeTestEnqueueReq(ptr, "next", clk.NowMS(), []byte("x"))},
	})
	requireDiskFull(t, err)
	requireDiskFull(t, pri.group.Requeue(ctx, partID, ep, queueengine.RequeueReq{
		ItemKey:        claim.Items[4].ItemKey,
		Token:          claim.Items[4].Token,
		NewAtMS:        clk.NowMS(),
		Payload:        []byte("larger"),
		ReplacePayload: true,
		ClientID:       "w",
	}))
	require.NoError(t, pri.group.AckLease(ctx, partID, ep, ackReq(3)))
	require.NoError(t, pri.group.AckLease(ctx, partID, ep, ackReq(4)))
	require.NoError(t, pri.group.CancelItem(ctx, partID, ep, stqueue.CancelItemReq{ItemIDHash: claim.Items[5].ItemKey}))

	rf3.flushAll(ctx)
	for _, n := range rf3.nodes {
		st := n.group.partition(partID).qv2.Stats()
		require.Equal(t, int64(1), st.HotItems+st.ColdItems+st.InProgItems, "node %s", n.nodeID)
	}
}

func TestQueueGroupDiskFullBypassKeepsReserveAndWALPendingCap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1_767_300_000, 0))
	node := openTestQGroupNode(t, 932, "n1", clk, newTestQGroupBacking(9321), testQGroupOpts{})
	defer node.close()
	const partID partition.PartitionID = 401
	const ep partition.OwnershipEpoch = 1
	require.NoError(t, node.group.InitPartition(ctx, partID, ep))
	node.group.MarkCPActivated(partID, ep)
	cancelMissing := func() error {
		return node.group.CancelGroup(ctx, partID, ep, stqueue.CancelGroupReq{GroupID: [16]byte{1}})
	}
	node.wc.SetDiskSpaceLimits(2<<30, 90, 85)

	node.wc.UpdateDiskSpace(1<<30, 100<<30)
	require.NoError(t, cancelMissing())
	node.wc.UpdateDiskSpace(1<<30-1, 100<<30)
	requireDiskFull(t, cancelMissing())

	node.wc.UpdateDiskSpace(8<<30, 100<<30)
	node.wc.SetMaxWALPendingBytes(1)
	require.NoError(t, cancelMissing())
	_, err := node.wal.AppendStagedWithLSNHook(wal.Record{
		Type:    wal.RecPartitionBatch,
		ShardID: 999,
		Term:    1,
		Payload: []byte("buffered"),
	}, false, false, nil)
	require.NoError(t, err)
	require.Positive(t, node.wc.WALPendingBytes())
	requireDiskFull(t, cancelMissing())
}
