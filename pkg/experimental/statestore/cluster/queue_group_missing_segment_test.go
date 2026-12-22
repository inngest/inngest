package cluster

import (
	"context"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestQueueGroupClaimWorkPassesPointerWithMissingSegment(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	node := openTestQGroupNode(t, 323, "claim-missing", clk, newTestQGroupBacking(5392), testQGroupOpts{directColdLeadMS: 60_000})
	defer node.close()
	g := node.group
	require.NoError(t, g.InitPartition(ctx, 1, 1))
	g.MarkCPActivated(1, 1)

	ptrLost := makeTestPtr(7, 1)
	ptrHealthy := makeTestPtr(7, 2)
	lost, err := g.Enqueue(ctx, 1, 1, makeTestEnqueueReq(ptrLost, "lost", clk.NowMS()+120_000, []byte("body")))
	require.NoError(t, err)
	require.True(t, lost.DirectCold)
	part := g.partition(1)
	require.NoError(t, part.coldStore.FlushAndSeal(ctx))
	_, err = part.coldStore.FlushPendingSST(ctx)
	require.NoError(t, err)
	for _, seg := range part.coldLog.ListSegments() {
		ok, err := part.coldLog.MarkEligibleForRecycle(seg.SegmentID)
		require.NoError(t, err)
		require.True(t, ok)
	}

	clk.Advance(3 * time.Minute)
	healthy, err := g.Enqueue(ctx, 1, 1, makeTestEnqueueReq(ptrHealthy, "healthy", clk.NowMS(), []byte("body")))
	require.NoError(t, err)
	require.NoError(t, g.SetScopePriority(ctx, 1, 1, stqueue.SetScopePriorityReq{
		Level:    stqueue.ScopeLevelPointer,
		Pointer:  ptrLost,
		Priority: 1000,
		Explicit: true,
	}))

	req := stqueue.ClaimWorkReq{MaxItems: 1, Provisional: true, ClientID: "w"}
	got, err := g.ClaimWork(ctx, 1, 1, req)
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	require.Equal(t, healthy.ItemKey, got.Items[0].ItemIDHash)

	// the pointer returns after the delay, so the loss is counted again.
	require.True(t, g.ReadyHub().HasDeferrals())
	before := part.qv2.ColdSegmentMissingCount()
	require.Positive(t, before)
	clk.Advance(queueGroupClaimMissingSegDeferMS * time.Millisecond)
	g.ReadyHub().ReleaseExpiredDeferrals(clk.NowMS())
	got, err = g.ClaimWork(ctx, 1, 1, req)
	require.NoError(t, err)
	require.Empty(t, got.Items)
	require.Greater(t, part.qv2.ColdSegmentMissingCount(), before)
}
