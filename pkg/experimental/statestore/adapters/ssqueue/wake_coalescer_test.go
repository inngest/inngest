package ssqueue_test

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type wakeSpyClient struct {
	ssqueue.QueueClient

	wakeGroupFn func(ctx context.Context, req stqueue.WakeGroupReq) error
}

func (c *wakeSpyClient) WakeGroup(ctx context.Context, req stqueue.WakeGroupReq) error {
	if c.wakeGroupFn != nil {
		return c.wakeGroupFn(ctx, req)
	}
	return c.QueueClient.WakeGroup(ctx, req)
}

func makeWakeTestItem(acctID, envID, fnID uuid.UUID) queue.QueueItem {
	return queue.QueueItem{
		ID:          "job-wake",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "job-wake", queue.KindEdge),
	}
}

func TestWakeCoalescer_BurstCollapsesAndTrailingPassWakesLatePark(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	var (
		rpcCalls      atomic.Int32
		activeCalls   atomic.Int32
		maxConcurrent atomic.Int32
	)
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstOnce sync.Once

	spy := &wakeSpyClient{
		QueueClient: lb,
		wakeGroupFn: func(ctx context.Context, req stqueue.WakeGroupReq) error {
			n := rpcCalls.Add(1)
			cur := activeCalls.Add(1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer activeCalls.Add(-1)

			if n == 1 {
				firstOnce.Do(func() { close(firstEntered) })
				<-releaseFirst
			}
			return lb.WakeGroup(ctx, req)
		},
	}

	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	item := makeWakeTestItem(acctID, envID, fnID)

	// Enqueue an item so its pointer exists in the backend.
	_, err = sh.EnqueueItem(ctx, item, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)
	ptr, _ := ssqueue.PointerKeyForItem(item)

	// Start caller 1 (holds RPC #1 open at firstEntered).
	var firstWG sync.WaitGroup
	firstWG.Add(1)
	go func() {
		defer firstWG.Done()
		sh.CapacityReleased(ctx, item)
	}()
	<-firstEntered

	// Park the pointer AFTER RPC #1 already started: trailing RPC #2 must wake it.
	require.NoError(t, lb.ParkBucket(ctx, stqueue.ParkBucketReq{Pointer: ptr, TTLMS: 5000}))

	// Fire 99 concurrent CapacityReleased calls for the same L4 scope while RPC #1 is in flight.
	const burst = 99
	var burstWG sync.WaitGroup
	burstWG.Add(burst)
	for range burst {
		go func() {
			defer burstWG.Done()
			sh.CapacityReleased(ctx, item)
		}()
	}
	// All 99 coalesced callers must return immediately without waiting for RPC #1!
	burstDone := make(chan struct{})
	go func() {
		burstWG.Wait()
		close(burstDone)
	}()
	select {
	case <-burstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("coalesced CapacityReleased callers blocked behind in-flight RPC")
	}

	// Release RPC #1 and wait for caller 1 to finish RPC #1 + trailing RPC #2.
	close(releaseFirst)
	firstWG.Wait()

	require.Equal(t, int32(2), rpcCalls.Load(), "100 concurrent releases must collapse into 1 active + 1 trailing RPC")
	require.Equal(t, int32(1), maxConcurrent.Load(), "at most 1 WakeGroup RPC may be in flight per L4")

	// Trailing RPC #2 must have woken the pointer that parked mid-RPC #1.
	cl, err := lb.ClaimBatch(ctx, stqueue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	require.NoError(t, err)
	require.False(t, cl.Parked, "trailing WakeGroup pass must wake pointer parked mid-RPC")
	require.Len(t, cl.Items, 1)
}

func TestWakeCoalescer_DistinctL4ScopesRunConcurrently(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	acctID, envID := uuid.New(), uuid.New()
	fnA, fnB := uuid.New(), uuid.New()
	itemA := makeWakeTestItem(acctID, envID, fnA)
	itemB := makeWakeTestItem(acctID, envID, fnB)
	scopeA := ssqueue.ScopePathForItem(itemA).L4
	scopeB := ssqueue.ScopePathForItem(itemB).L4
	require.NotEqual(t, scopeA, scopeB)

	scopeAEntered := make(chan struct{})
	releaseScopeA := make(chan struct{})
	var scopeBCalls atomic.Int32

	spy := &wakeSpyClient{
		QueueClient: lb,
		wakeGroupFn: func(ctx context.Context, req stqueue.WakeGroupReq) error {
			if req.GroupScope == scopeA {
				close(scopeAEntered)
				<-releaseScopeA
				return nil
			}
			if req.GroupScope == scopeB {
				scopeBCalls.Add(1)
			}
			return lb.WakeGroup(ctx, req)
		},
	}

	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	var wgA sync.WaitGroup
	wgA.Add(1)
	go func() {
		defer wgA.Done()
		sh.CapacityReleased(ctx, itemA)
	}()
	<-scopeAEntered

	// Scope B must complete immediately while scope A is blocked in WakeGroup.
	doneB := make(chan struct{})
	go func() {
		sh.CapacityReleased(ctx, itemB)
		close(doneB)
	}()
	select {
	case <-doneB:
	case <-time.After(2 * time.Second):
		t.Fatal("distinct L4 scope B blocked on in-flight WakeGroup for scope A")
	}
	require.Equal(t, int32(1), scopeBCalls.Load())

	close(releaseScopeA)
	wgA.Wait()
}

func TestWakeCoalescer_CanceledInitiatorHandsOffToLiveTrailingCtx(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls atomic.Int32
	var secondCtxErr atomic.Value

	spy := &wakeSpyClient{
		QueueClient: lb,
		wakeGroupFn: func(callCtx context.Context, req stqueue.WakeGroupReq) error {
			n := calls.Add(1)
			if n == 1 {
				close(firstEntered)
				<-releaseFirst
				return callCtx.Err()
			}
			if err := callCtx.Err(); err != nil {
				secondCtxErr.Store(err)
			}
			return lb.WakeGroup(callCtx, req)
		},
	}

	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	item := makeWakeTestItem(uuid.New(), uuid.New(), uuid.New())
	ctxA, cancelA := context.WithCancel(ctx)
	defer cancelA()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sh.CapacityReleased(ctxA, item)
	}()
	<-firstEntered

	// Coalesced caller B arrives with a live context; caller A cancels mid-RPC #1.
	sh.CapacityReleased(ctx, item)
	cancelA()
	close(releaseFirst)
	wg.Wait()

	require.Equal(t, int32(2), calls.Load(), "trailing pass must still run with live coalesced ctx")
	require.Nil(t, secondCtxErr.Load(), "trailing pass must receive non-canceled ctx")
}

func TestWakeCoalescer_ConcurrentRaceAndZeroLeakedGoroutines(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	var totalRPCs atomic.Int64
	spy := &wakeSpyClient{
		QueueClient: lb,
		wakeGroupFn: func(ctx context.Context, req stqueue.WakeGroupReq) error {
			totalRPCs.Add(1)
			return lb.WakeGroup(ctx, req)
		},
	}

	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	baseGoroutines := runtime.NumGoroutine()

	acctID, envID := uuid.New(), uuid.New()
	items := make([]queue.QueueItem, 4)
	for i := range items {
		items[i] = makeWakeTestItem(acctID, envID, uuid.New())
	}

	var wg sync.WaitGroup
	for g := range 32 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			it := items[id%len(items)]
			for range 50 {
				sh.CapacityReleased(ctx, it)
			}
		}(g)
	}
	wg.Wait()

	require.Greater(t, totalRPCs.Load(), int64(0))
	require.LessOrEqual(t, runtime.NumGoroutine(), baseGoroutines+4,
		"wakeCoalescer must not leak background goroutines")
}

func TestWakeCoalescer_BoundedLoopDoesNotPinInitiator(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	var calls atomic.Int32
	pass1Entered := make(chan struct{})
	releasePass1 := make(chan struct{})
	pass2Entered := make(chan struct{})
	releasePass2 := make(chan struct{})

	spy := &wakeSpyClient{
		QueueClient: lb,
		wakeGroupFn: func(callCtx context.Context, req stqueue.WakeGroupReq) error {
			switch calls.Add(1) {
			case 1:
				close(pass1Entered)
				<-releasePass1
			case 2:
				close(pass2Entered)
				<-releasePass2
			}
			return lb.WakeGroup(callCtx, req)
		},
	}

	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	item := makeWakeTestItem(uuid.New(), uuid.New(), uuid.New())

	initDone := make(chan struct{})
	go func() {
		sh.CapacityReleased(ctx, item)
		close(initDone)
	}()
	<-pass1Entered

	// Coalesce during Pass 1 so Pass 2 will run.
	sh.CapacityReleased(ctx, item)
	close(releasePass1)
	<-pass2Entered

	// Fire a sustained burst during Pass 2; initiator MUST still exit after Pass 2
	// instead of looping forever.
	for range 25 {
		sh.CapacityReleased(ctx, item)
	}
	close(releasePass2)

	select {
	case <-initDone:
	case <-time.After(2 * time.Second):
		t.Fatal("initiator goroutine remained pinned beyond 1 trailing pass")
	}
	require.Equal(t, int32(2), calls.Load(), "single Wake() must execute at most 2 RPCs (initial + 1 trailing)")

	// Next caller immediately starts a fresh flight cleanly.
	sh.CapacityReleased(ctx, item)
	require.Equal(t, int32(3), calls.Load())
}

func TestWakeCoalescer_CoalescedShortLivedCtxDoesNotDropTrailingWake(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	var (
		calls        atomic.Int32
		pass1CtxErr  atomic.Value
		pass2CtxErr  atomic.Value
		pass1Entered = make(chan struct{})
		releasePass1 = make(chan struct{})
	)
	spy := &wakeSpyClient{
		QueueClient: lb,
		wakeGroupFn: func(callCtx context.Context, req stqueue.WakeGroupReq) error {
			switch calls.Add(1) {
			case 1:
				close(pass1Entered)
				<-releasePass1
				if err := callCtx.Err(); err != nil {
					pass1CtxErr.Store(err)
				}
			case 2:
				if err := callCtx.Err(); err != nil {
					pass2CtxErr.Store(err)
				}
			}
			return lb.WakeGroup(callCtx, req)
		},
	}

	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	item := makeWakeTestItem(uuid.New(), uuid.New(), uuid.New())
	_, err = sh.EnqueueItem(ctx, item, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)
	ptr, _ := ssqueue.PointerKeyForItem(item)

	ctxA, cancelA := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sh.CapacityReleased(ctxA, item)
	}()
	<-pass1Entered

	// Park after Pass 1 started.
	require.NoError(t, lb.ParkBucket(ctx, stqueue.ParkBucketReq{Pointer: ptr, TTLMS: 5000}))

	// Coalesced caller B uses a short-lived request context that cancels immediately
	// upon CapacityReleased returning, and caller A also cancels its ctxA before
	// Pass 1 finishes.
	ctxB, cancelB := context.WithCancel(ctx)
	sh.CapacityReleased(ctxB, item)
	cancelB()
	cancelA()

	close(releasePass1)
	wg.Wait()

	require.Equal(t, int32(2), calls.Load(), "trailing pass must not be dropped when both caller contexts cancel")
	require.Nil(t, pass1CtxErr.Load(), "coalesced Pass 1 must not abort when initiator ctx cancels after coalescing")
	require.Nil(t, pass2CtxErr.Load(), "Pass 2 must run with a live closeCtx-derived context")

	cl, err := lb.ClaimBatch(ctx, stqueue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	require.NoError(t, err)
	require.False(t, cl.Parked, "trailing WakeGroup pass must wake parked pointer")
	require.Len(t, cl.Items, 1)
}

func TestWakeCoalescer_CloseCancelsAndWaitsForInFlightRPC(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	rpcEntered := make(chan struct{})
	var (
		rpcCalls     atomic.Int32
		rpcInFlight  atomic.Int32
		rpcCanceled  atomic.Bool
		rpcCompleted atomic.Bool
	)
	spy := &wakeSpyClient{
		QueueClient: lb,
		wakeGroupFn: func(callCtx context.Context, req stqueue.WakeGroupReq) error {
			rpcCalls.Add(1)
			rpcInFlight.Add(1)
			defer rpcInFlight.Add(-1)
			close(rpcEntered)
			<-callCtx.Done()
			rpcCanceled.Store(true)
			time.Sleep(25 * time.Millisecond)
			rpcCompleted.Store(true)
			return callCtx.Err()
		},
	}

	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)

	item := makeWakeTestItem(uuid.New(), uuid.New(), uuid.New())
	var wakeWG sync.WaitGroup
	wakeWG.Add(1)
	go func() {
		defer wakeWG.Done()
		sh.CapacityReleased(ctx, item)
	}()
	<-rpcEntered

	// Coalesce a dirty caller before Close to confirm Close suppresses trailing pass.
	sh.CapacityReleased(ctx, item)

	// Close must cancel the in-flight RPC and wait for it to finish before returning.
	require.NoError(t, sh.Close())
	require.True(t, rpcCanceled.Load(), "Close must cancel in-flight WakeGroup RPC context")
	require.True(t, rpcCompleted.Load(), "Close must wait for in-flight WakeGroup RPC to finish")
	require.Equal(t, int32(0), rpcInFlight.Load(), "zero RPCs may remain in flight after Close returns")
	require.Equal(t, int32(1), rpcCalls.Load(), "Close must suppress trailing re-run")

	wakeWG.Wait()

	// Post-Close CapacityReleased is a no-op.
	sh.CapacityReleased(ctx, item)
	require.Equal(t, int32(1), rpcCalls.Load())
}

func TestWakeCoalescer_NilContextDoesNotPanic(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(context.Background(), "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	var (
		calls       atomic.Int32
		hasDeadline atomic.Bool
	)
	spy := &wakeSpyClient{
		QueueClient: lb,
		wakeGroupFn: func(callCtx context.Context, req stqueue.WakeGroupReq) error {
			require.NotNil(t, callCtx)
			_, ok := callCtx.Deadline()
			hasDeadline.Store(ok)
			calls.Add(1)
			return lb.WakeGroup(callCtx, req)
		},
	}

	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	item := makeWakeTestItem(uuid.New(), uuid.New(), uuid.New())
	var nilCtx context.Context
	require.NotPanics(t, func() {
		sh.CapacityReleased(nilCtx, item)
	})
	require.Equal(t, int32(1), calls.Load())
	require.True(t, hasDeadline.Load(), "WakeGroup RPC context must carry a bounded timeout")
}
