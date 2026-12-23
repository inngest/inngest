package cluster

import (
	"context"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestQueueGroupClaimWorkCanceledColdReaderKeepsPointerReady(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	node := openTestQGroupNode(t, 321, "claim", clk, newTestQGroupBacking(5390), testQGroupOpts{directColdLeadMS: 60_000})
	defer node.close()
	g := node.group
	require.NoError(t, g.InitPartition(ctx, 1, 1))
	g.MarkCPActivated(1, 1)
	ptr := makeTestPtr(7, 1)
	item, err := g.Enqueue(ctx, 1, 1, makeTestEnqueueReq(ptr, "read-busy", clk.NowMS()+120_000, []byte("body")))
	require.NoError(t, err)
	require.True(t, item.DirectCold)
	part := g.partition(1)
	require.NoError(t, part.coldStore.FlushSpillBuffers(ctx))
	_, err = part.coldStore.FlushPendingSST(ctx)
	require.NoError(t, err)
	_, err = part.coldLog.SealAll()
	require.NoError(t, err)
	clk.Advance(3 * time.Minute)
	require.True(t, g.ReadyHub().HasDueWork(clk.NowMS(), 0))

	// the first claim selects the only item, then waits for read credit.
	// canceling this claim releases the item without a ready event.
	pool := g.ReadBufferPool()
	credit, err := pool.Acquire(ctx, 1, int(pool.MaxLeaseBytes()))
	require.NoError(t, err)
	defer credit.Release()
	first, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		_, err := g.ClaimBatch(first, 1, 1, queueengine.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		done <- err
	}()
	require.Eventually(t, func() bool { return pool.Waits() == 1 }, time.Second, time.Millisecond)
	req := stqueue.ClaimWorkReq{MaxItems: 1, Provisional: true, ClientID: "other"}
	got, err := g.ClaimWork(ctx, 1, 1, req)
	require.NoError(t, err)
	require.Empty(t, got.Items)
	require.Equal(t, 1, g.ReadyHub().Len())
	require.True(t, g.ReadyHub().HasDeferrals())
	require.Equal(t, int64(1), pool.Waits())

	stop()
	require.ErrorIs(t, <-done, context.Canceled)
	credit.Release()
	clk.Advance(queueGroupClaimTransientDeferMS * time.Millisecond)
	g.ReadyHub().ReleaseExpiredDeferrals(clk.NowMS())
	require.True(t, g.ReadyHub().HasDueWork(clk.NowMS(), 0))
	got, err = g.ClaimWork(ctx, 1, 1, req)
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	require.Equal(t, item.ItemKey, got.Items[0].ItemIDHash)
	require.Zero(t, pool.InUseBytes())
}

func TestQueueGroupClaimWorkBusyPointerDefersToHealthySibling(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	node := openTestQGroupNode(t, 322, "claim-sibling", clk, newTestQGroupBacking(5391), testQGroupOpts{directColdLeadMS: 60_000})
	defer node.close()
	g := node.group
	require.NoError(t, g.InitPartition(ctx, 1, 1))
	g.MarkCPActivated(1, 1)

	ptrBusy := makeTestPtr(7, 1)
	ptrSibling := makeTestPtr(7, 2)
	busyAtMS := clk.NowMS() + 120_000
	itemBusy, err := g.Enqueue(ctx, 1, 1, makeTestEnqueueReq(ptrBusy, "read-busy-earliest", busyAtMS, []byte("cold-body")))
	require.NoError(t, err)
	require.True(t, itemBusy.DirectCold)

	part := g.partition(1)
	require.NoError(t, part.coldStore.FlushSpillBuffers(ctx))
	_, err = part.coldStore.FlushPendingSST(ctx)
	require.NoError(t, err)
	_, err = part.coldLog.SealAll()
	require.NoError(t, err)

	// Make ptrBusy both earliest-due and highest priority so ReadyHub selects it first.
	clk.Advance(3 * time.Minute)
	itemSibling, err := g.Enqueue(ctx, 1, 1, makeTestEnqueueReq(ptrSibling, "healthy-sibling", clk.NowMS(), []byte("hot-body")))
	require.NoError(t, err)
	require.False(t, itemSibling.DirectCold)
	require.NoError(t, g.SetScopePriority(ctx, 1, 1, stqueue.SetScopePriorityReq{
		Level:    stqueue.ScopeLevelPointer,
		Pointer:  ptrBusy,
		Priority: 1000,
		Explicit: true,
	}))
	require.NoError(t, g.SetScopePriority(ctx, 1, 1, stqueue.SetScopePriorityReq{
		Level:    stqueue.ScopeLevelPointer,
		Pointer:  ptrSibling,
		Priority: 1,
		Explicit: true,
	}))
	require.Equal(t, 2, g.ReadyHub().Len())

	// Block the first reader on ptrBusy while holding its cold-read reservation.
	pool := g.ReadBufferPool()
	credit, err := pool.Acquire(ctx, 1, int(pool.MaxLeaseBytes()))
	require.NoError(t, err)
	defer credit.Release()
	first, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		_, err := g.ClaimBatch(first, 1, 1, queueengine.ClaimBatchReq{Pointer: ptrBusy, MaxItems: 1})
		done <- err
	}()
	require.Eventually(t, func() bool { return pool.Waits() == 1 }, time.Second, time.Millisecond)

	// Non-blocking ClaimWork (MaxWait == 0) must transiently defer ptrBusy and
	// claim the healthy sibling immediately with zero backoff or extra pool waits.
	req := stqueue.ClaimWorkReq{MaxItems: 1, MaxWait: 0, Provisional: true, ClientID: "worker-2"}
	startMono := clk.MonoNow()
	got, err := g.ClaimWork(ctx, 1, 1, req)
	require.NoError(t, err)
	require.Equal(t, startMono, clk.MonoNow())
	require.Equal(t, ptrSibling, got.Pointer)
	require.Len(t, got.Items, 1)
	require.Equal(t, itemSibling.ItemKey, got.Items[0].ItemIDHash)
	require.Equal(t, int64(1), pool.Waits())

	// ptrBusy must remain tracked in ReadyHub (deferred, not evicted) and become
	// claimable again once unblocked and its transient deferral expires.
	require.GreaterOrEqual(t, g.ReadyHub().Len(), 1)
	require.True(t, g.ReadyHub().HasDeferrals())

	stop()
	require.ErrorIs(t, <-done, context.Canceled)
	credit.Release()
	clk.Advance(queueGroupClaimTransientDeferMS * time.Millisecond)
	g.ReadyHub().ReleaseExpiredDeferrals(clk.NowMS())
	require.True(t, g.ReadyHub().HasDueWork(clk.NowMS(), 0))

	gotBusy, err := g.ClaimWork(ctx, 1, 1, req)
	require.NoError(t, err)
	require.Equal(t, ptrBusy, gotBusy.Pointer)
	require.Len(t, gotBusy.Items, 1)
	require.Equal(t, itemBusy.ItemKey, gotBusy.Items[0].ItemIDHash)
	require.Zero(t, pool.InUseBytes())
}
