package cluster

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func TestQueueGroupScavengeFIFOWithFullProvisionalBudgetRF3(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766400000, 0))
	rf3 := newTestRF3QueueGroup(t, 100, clk, testQGroupOpts{deferEngineApply: true}, 571)
	pri := rf3.primaryNode().group
	require.NoError(t, pri.InitPartition(ctx, 1, 1))
	rf3.markCPActivated(1, 1)
	rf3.flushAll(ctx)

	fifo, noisy := makeTestPtr(1, 1), makeTestPtr(2, 2)
	now := clk.NowMS()
	reqs := []queue.EnqueueReq{
		makeTestEnqueueReq(fifo, "head", now-2, []byte("a")),
		makeTestEnqueueReq(fifo, "tail", now-1, []byte("b")),
	}
	reqs[0].Sequential, reqs[1].Sequential = true, true
	for i := range 256 {
		reqs = append(reqs, makeTestEnqueueReq(noisy, fmt.Sprintf("job-%d", i), now, []byte("c")))
	}
	_, err := pri.EnqueueBatch(ctx, 1, 1, reqs)
	require.NoError(t, err)
	rf3.flushAll(ctx)

	claim := engine.ClaimBatchReq{Pointer: fifo, MaxItems: 1, LeaseTTLMS: 10, ClientID: "fifo"}
	head, err := pri.ClaimBatch(ctx, 1, 1, claim)
	require.NoError(t, err)
	require.Len(t, head.Items, 1)
	rf3.flushAll(ctx)
	clk.Advance(20 * time.Millisecond)
	batch, err := pri.ClaimBatch(ctx, 1, 1, engine.ClaimBatchReq{
		Pointer: noisy, MaxItems: 256, Provisional: true, LeaseTTLMS: 10, ClientID: "other",
	})
	require.NoError(t, err)
	require.Len(t, batch.Items, 256)
	clk.Advance(50 * time.Millisecond)
	before := pri.MetricsSnapshot()
	require.Equal(t, int64(60), before.OldestExpiredConfirmedAgeMS)
	require.Equal(t, int64(40), before.OldestExpiredProvisionalAgeMS)
	for _, f := range rf3.followerNodes() {
		require.Zero(t, f.group.MetricsSnapshot().OldestExpiredConfirmedAgeMS)
	}

	sc, _, err, unparkErr := pri.RunPartitionLeaderMaint(ctx, 1, 1, clk.NowMS(), queue.ScavengeReq{}, 4096)
	require.NoError(t, err)
	require.NoError(t, unparkErr)
	require.Equal(t, 255, sc.ProvisionalRequeued)
	require.Equal(t, 1, sc.ConfirmedRequeued)
	require.Zero(t, pri.MetricsSnapshot().OldestExpiredConfirmedAgeMS)
	require.Equal(t, int64(40), pri.MetricsSnapshot().OldestExpiredProvisionalAgeMS)
	counters := pri.PartitionCountersSnapshot()[1]
	require.Equal(t, uint64(1), counters.ProvisionalBudgetExhaustedTotal)
	require.Zero(t, counters.ConfirmedBudgetExhaustedTotal)

	// the new primary must deliver the recovered head before the waiting job.
	rf3.failoverTo(1)
	next := rf3.primaryNode().group
	for _, id := range []string{"head", "tail"} {
		cl, err := next.ClaimBatch(ctx, 1, 1, claim)
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		item := cl.Items[0]
		require.Equal(t, id, string(item.ItemID))
		require.NoError(t, next.AckLease(ctx, 1, 1, engine.AckLeaseReq{ItemKey: item.ItemKey, Token: item.Token, ClientID: claim.ClientID}))
	}
	rf3.flushAll(ctx)
}
