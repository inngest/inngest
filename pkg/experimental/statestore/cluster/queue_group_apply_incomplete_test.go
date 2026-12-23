package cluster

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// the requeue removes the lease and then finds no space for the cold copy.  the
// job is then only in the WAL, so nothing may save or export this state.
func TestQueueGroupKeepsJobWhenCheckpointFollowsFailedApply(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1_767_300_000, 0))
	backing := newTestQGroupBacking(9341)
	opts := testQGroupOpts{directColdLeadMS: 60_000}
	node := openTestQGroupNode(t, 934, "n1", clk, backing, opts)
	defer func() { node.close() }()
	const partID partition.PartitionID = 401
	const ep partition.OwnershipEpoch = 1
	require.NoError(t, node.group.InitPartition(ctx, partID, ep))
	node.group.MarkCPActivated(partID, ep)

	ptr := makeTestPtr(141, 1)
	_, err := node.group.Enqueue(ctx, partID, ep, makeTestEnqueueReq(ptr, "job", clk.NowMS(), []byte("x")))
	require.NoError(t, err)
	claim, err := node.group.ClaimBatch(ctx, partID, ep, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 20_000,
		ClientID:   "w",
	})
	require.NoError(t, err)
	require.Len(t, claim.Items, 1)
	conf, err := node.group.ConfirmLease(ctx, partID, ep, queueengine.ConfirmLeaseReq{
		ItemKey:    claim.Items[0].ItemKey,
		Token:      claim.Items[0].Token,
		LeaseTTLMS: 20_000,
		ClientID:   "w",
	})
	require.NoError(t, err)

	// the payload is larger than a spill buffer, so apply writes it to disk.
	coldFS := backing.coldFSMap[partID].(*spyColdLogFS).inner
	coldFS.InjectWriteError(sim.ErrNoSpace, 1)
	require.Error(t, node.group.Requeue(ctx, partID, ep, queueengine.RequeueReq{
		ItemKey:        claim.Items[0].ItemKey,
		Token:          conf.Token,
		NewAtMS:        clk.NowMS() + 600_000,
		Payload:        bytes.Repeat([]byte("p"), 700<<10),
		ReplacePayload: true,
		ClientID:       "w",
	}))
	coldFS.ClearFaults()
	require.Error(t, node.group.UnhealthyError())

	_, err = node.group.Checkpoint(ctx)
	require.ErrorIs(t, err, queueengine.ErrApplyIncomplete)
	_, _, _, _, err = node.group.PinSnapshotWithHandle(0)
	require.ErrorIs(t, err, queueengine.ErrApplyIncomplete)

	node.close()
	node = openTestQGroupNode(t, 934, "n1", clk, backing, opts)
	require.NoError(t, node.group.UnhealthyError())
	node.group.MarkCPActivated(partID, ep)
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	got, err := node.group.GetItem(ctx, partID, ep, stqueue.HashItemID([]byte("job")))
	require.NoError(t, err)
	require.False(t, got.InProgress)
	_, err = node.group.Checkpoint(ctx)
	require.NoError(t, err)
}
