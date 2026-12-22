package ssqueue_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type ackBatchSpyClient struct {
	ssqueue.QueueClient

	ackLeaseFn      func(ctx context.Context, req stqueue.AckLeaseReq) error
	ackLeaseBatchFn func(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error)
}

func (c *ackBatchSpyClient) AckLease(ctx context.Context, req stqueue.AckLeaseReq) error {
	if c.ackLeaseFn != nil {
		return c.ackLeaseFn(ctx, req)
	}
	return c.QueueClient.AckLease(ctx, req)
}

func (c *ackBatchSpyClient) AckLeaseBatch(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
	if c.ackLeaseBatchFn != nil {
		return c.ackLeaseBatchFn(ctx, req)
	}
	return c.QueueClient.AckLeaseBatch(ctx, req)
}

func enqueueAndLeaseItems(t *testing.T, ctx context.Context, sh *ssqueue.Shard, now time.Time, count int, prefix string) []queue.QueueItem {
	t.Helper()
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	items := make([]queue.QueueItem, count)
	for i := range count {
		jobID := fmt.Sprintf("%s-%03d", prefix, i)
		qi, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID:          jobID,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, ulid.Make(), jobID, queue.KindEdge),
		}, now, queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		lid, err := sh.Lease(ctx, qi, 30*time.Second, now)
		require.NoError(t, err)
		require.NotNil(t, lid)
		qi.LeaseID = lid
		items[i] = qi
	}
	return items
}

func TestAckBatcher_ImmediateFlushAtBatchSizeAndSingleWALRecord(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	var (
		singleCalls atomic.Int32
		batchCalls  atomic.Int32
		batchSize   atomic.Int32
		lsnDelta    atomic.Int64
	)
	spy := &ackBatchSpyClient{
		QueueClient: lb,
		ackLeaseFn: func(ctx context.Context, req stqueue.AckLeaseReq) error {
			singleCalls.Add(1)
			return lb.AckLease(ctx, req)
		},
		ackLeaseBatchFn: func(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
			batchCalls.Add(1)
			batchSize.Store(int32(len(req.Items)))
			before := lb.Table().AppliedLSN()
			resp, err := lb.AckLeaseBatch(ctx, req)
			after := lb.Table().AppliedLSN()
			lsnDelta.Store(int64(after - before))
			return resp, err
		},
	}

	// Use a very long linger window (5s) so finishing quickly proves the 32-item
	// size trigger flushed immediately without waiting for the timer.
	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
		ssqueue.WithClock(clk),
		ssqueue.WithAckBatchSize(32),
		ssqueue.WithAckBatchWindow(5*time.Second),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	const n = 32
	items := enqueueAndLeaseItems(t, ctx, sh, clk.Now(), n, "ack-full")

	start := time.Now()
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			errs[idx] = sh.Dequeue(ctx, items[idx], queue.DequeueMatchItemLease())
		}(i)
	}
	close(startGate)
	wg.Wait()
	elapsed := time.Since(start)

	for i, deqErr := range errs {
		require.NoError(t, deqErr, "item %d dequeue failed", i)
	}
	require.Less(t, elapsed, 2*time.Second, "32 concurrent Dequeue calls must trigger immediate flush without waiting for linger window")
	require.Zero(t, singleCalls.Load(), "expected 0 single AckLease RPCs")
	require.Equal(t, int32(1), batchCalls.Load(), "expected exactly 1 AckLeaseBatch RPC")
	require.Equal(t, int32(n), batchSize.Load(), "expected all 32 items in one AckLeaseBatch RPC")
	require.Equal(t, int64(1), lsnDelta.Load(), "32-item AckLeaseBatch must advance WAL LSN by exactly 1")

	st, err := lb.Stats(ctx)
	require.NoError(t, err)
	require.Zero(t, st.InProgCount)
	require.Zero(t, st.BacklogSize)
}

func TestAckBatcher_LingerWindowFlushesPartialBatch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	var (
		singleCalls atomic.Int32
		batchCalls  atomic.Int32
		batchItems  atomic.Int32
		lsnDelta    atomic.Int64
	)
	spy := &ackBatchSpyClient{
		QueueClient: lb,
		ackLeaseFn: func(ctx context.Context, req stqueue.AckLeaseReq) error {
			singleCalls.Add(1)
			return lb.AckLease(ctx, req)
		},
		ackLeaseBatchFn: func(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
			batchCalls.Add(1)
			batchItems.Add(int32(len(req.Items)))
			before := lb.Table().AppliedLSN()
			resp, err := lb.AckLeaseBatch(ctx, req)
			after := lb.Table().AppliedLSN()
			lsnDelta.Store(int64(after - before))
			return resp, err
		},
	}

	// Generous linger window (25ms) so all 8 goroutines reliably coalesce in one
	// timer-triggered AckLeaseBatch even under -race scheduling jitter.
	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
		ssqueue.WithClock(clk),
		ssqueue.WithAckBatchSize(32),
		ssqueue.WithAckBatchWindow(25*time.Millisecond),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	const n = 8
	items := enqueueAndLeaseItems(t, ctx, sh, clk.Now(), n, "ack-partial")

	startGate := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			errs[idx] = sh.Dequeue(ctx, items[idx], queue.DequeueMatchItemLease())
		}(i)
	}
	close(startGate)
	wg.Wait()

	for i, deqErr := range errs {
		require.NoError(t, deqErr, "item %d dequeue failed", i)
	}
	require.Zero(t, singleCalls.Load(), "expected 0 single AckLease RPCs")
	require.Equal(t, int32(1), batchCalls.Load(), "expected 8 concurrent Dequeue calls to flush in 1 AckLeaseBatch RPC")
	require.Equal(t, int32(n), batchItems.Load())
	require.Equal(t, int64(1), lsnDelta.Load(), "partial AckLeaseBatch must advance WAL LSN by exactly 1")

	st, err := lb.Stats(ctx)
	require.NoError(t, err)
	require.Zero(t, st.InProgCount)
	require.Zero(t, st.BacklogSize)
}

func TestAckBatcher_PartialFailureExactPerItemErrorsAndFallback(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	var batchCalls atomic.Int32
	var batchLen atomic.Int32
	spy := &ackBatchSpyClient{
		QueueClient: lb,
		ackLeaseBatchFn: func(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
			batchCalls.Add(1)
			batchLen.Store(int32(len(req.Items)))
			return lb.AckLeaseBatch(ctx, req)
		},
	}

	// Exact batch size = 4 with a 50ms linger window lets all 4 mixed outcomes
	// coalesce into 1 AckLeaseBatch RPC deterministically while keeping the
	// trailing single-item Worker B dequeue fast.
	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
		ssqueue.WithClock(clk),
		ssqueue.WithAckBatchSize(4),
		ssqueue.WithAckBatchWindow(50*time.Millisecond),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	// 1. Valid leased item -> Dequeue succeeds via AckLeaseBatch.
	// 2. Expired+scavenged (unleased) item with stale LeaseID, Dequeue WITHOUT MatchItemLease ->
	//    AckLeaseBatch returns ErrInvalidLease; Dequeue MUST NOT delete an unleased item by ID
	//    (prevents late acks from deleting a newer re-enqueued job with the same ID) and returns
	//    ErrQueueItemLeaseMismatch while preserving items[1] in backlog.
	// 3. Expired+scavenged item with stale LeaseID, Dequeue WITH MatchItemLease ->
	//    AckLeaseBatch returns ErrInvalidLease -> returns ErrQueueItemLeaseMismatch.
	// 4. Expired+scavenged item re-leased by Worker B, stale Worker A calls Dequeue WITHOUT MatchItemLease ->
	//    AckLeaseBatch returns ErrInvalidLease -> returns ErrQueueItemLeaseMismatch and preserves
	//    Worker B's leased item!
	items := enqueueAndLeaseItems(t, ctx, sh, clk.Now(), 4, "ack-mixed")
	validItem := items[0]
	staleUnleased := items[1]
	staleMatchStrict := items[2]
	staleReLeased := items[3]

	// Expire and scavenge items[1..3], while extending items[0] so it stays validly leased.
	extLid, err := sh.ExtendLease(ctx, validItem, *validItem.LeaseID, 60*time.Second)
	require.NoError(t, err)
	validItem.LeaseID = extLid

	clk.Advance(35 * time.Second)
	scavenged, err := sh.Scavenge(ctx, 16)
	require.NoError(t, err)
	require.Equal(t, 3, scavenged)

	// Re-lease items[3] as Worker B.
	workerBLease, err := sh.Lease(ctx, staleReLeased, 30*time.Second, clk.Now())
	require.NoError(t, err)
	require.NotNil(t, workerBLease)
	workerBItem := staleReLeased
	workerBItem.LeaseID = workerBLease

	var wg sync.WaitGroup
	startGate := make(chan struct{})
	errs := make([]error, 4)
	run := func(idx int, fn func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate
			errs[idx] = fn()
		}()
	}

	run(0, func() error { return sh.Dequeue(ctx, validItem, queue.DequeueMatchItemLease()) })
	run(1, func() error { return sh.Dequeue(ctx, staleUnleased) })
	run(2, func() error { return sh.Dequeue(ctx, staleMatchStrict, queue.DequeueMatchItemLease()) })
	run(3, func() error { return sh.Dequeue(ctx, staleReLeased) })
	close(startGate)
	wg.Wait()

	require.Equal(t, int32(1), batchCalls.Load(), "all 4 mixed items must coalesce into 1 AckLeaseBatch RPC")
	require.Equal(t, int32(4), batchLen.Load())

	require.NoError(t, errs[0], "valid leased item must succeed")
	require.ErrorIs(t, errs[1], queue.ErrQueueItemLeaseMismatch, "stale unleased item with stale LeaseID must NOT be deleted and must return ErrQueueItemLeaseMismatch")
	require.ErrorIs(t, errs[2], queue.ErrQueueItemLeaseMismatch, "stale item with MatchItemLease must return ErrQueueItemLeaseMismatch")
	require.ErrorIs(t, errs[3], queue.ErrQueueItemLeaseMismatch, "stale item re-leased by Worker B must fail with ErrQueueItemLeaseMismatch")

	// Verify exact table state: items[0] deleted, items[1] and items[2] preserved in backlog, items[3] still leased by Worker B.
	st, err := lb.Stats(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), st.BacklogSize, "items[1] and items[2] must remain in backlog")
	require.Equal(t, int64(1), st.InProgCount, "Worker B's leased item must remain in-progress")

	// Worker B can still cleanly dequeue its own lease.
	require.NoError(t, sh.Dequeue(ctx, workerBItem, queue.DequeueMatchItemLease()))
}

func TestAckBatcher_ContextCancellationAndDeadlineIsolation(t *testing.T) {
	t.Run("pre_canceled_caller_returns_immediately_without_RPC", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
		lb, err := ssqueue.NewLocalBackend(context.Background(), "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		var anyAckCalls atomic.Int32
		spy := &ackBatchSpyClient{
			QueueClient: lb,
			ackLeaseFn: func(ctx context.Context, req stqueue.AckLeaseReq) error {
				anyAckCalls.Add(1)
				return lb.AckLease(ctx, req)
			},
			ackLeaseBatchFn: func(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
				anyAckCalls.Add(1)
				return lb.AckLeaseBatch(ctx, req)
			},
		}
		sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		items := enqueueAndLeaseItems(t, context.Background(), sh, clk.Now(), 1, "ack-precancel")
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		err = sh.Dequeue(canceledCtx, items[0], queue.DequeueMatchItemLease())
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, anyAckCalls.Load())
	})

	t.Run("queued_cancel_removed_before_flush", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
		lb, err := ssqueue.NewLocalBackend(context.Background(), "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		var (
			singleAckCount atomic.Int32
			batchAckCount  atomic.Int32
			ackedHash      atomic.Value
		)
		spy := &ackBatchSpyClient{
			QueueClient: lb,
			ackLeaseFn: func(ctx context.Context, req stqueue.AckLeaseReq) error {
				singleAckCount.Add(1)
				ackedHash.Store(req.ItemIDHash)
				return lb.AckLease(ctx, req)
			},
			ackLeaseBatchFn: func(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
				batchAckCount.Add(1)
				return lb.AckLeaseBatch(ctx, req)
			},
		}

		sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
			ssqueue.WithClock(clk),
			ssqueue.WithAckBatchSize(8),
			ssqueue.WithAckBatchWindow(60*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		items := enqueueAndLeaseItems(t, context.Background(), sh, clk.Now(), 2, "ack-qcancel")

		cancelCtx, cancel := context.WithCancel(context.Background())
		errCh0 := make(chan error, 1)
		errCh1 := make(chan error, 1)
		go func() { errCh0 <- sh.Dequeue(cancelCtx, items[0], queue.DequeueMatchItemLease()) }()
		go func() { errCh1 <- sh.Dequeue(context.Background(), items[1], queue.DequeueMatchItemLease()) }()

		// Cancel caller 0 while still buffered (well before the 60ms linger timer).
		time.Sleep(10 * time.Millisecond)
		cancel()

		require.ErrorIs(t, <-errCh0, context.Canceled)
		require.NoError(t, <-errCh1)

		// Because caller 0 was removed while queued, only caller 1 remained when
		// the timer fired -> flushed as a single AckLease, never touching item 0.
		require.Zero(t, batchAckCount.Load())
		require.Equal(t, int32(1), singleAckCount.Load())
		require.Equal(t, ssqueue.ItemIDHash(items[1].ID), ackedHash.Load())

		st, err := lb.Stats(context.Background())
		require.NoError(t, err)
		require.Equal(t, int64(1), st.InProgCount, "canceled item 0 must still be leased")
	})

	t.Run("mid_RPC_cancel_does_not_abort_siblings_and_uses_latest_deadline", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
		lb, err := ssqueue.NewLocalBackend(context.Background(), "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		inRPC := make(chan struct{})
		releaseRPC := make(chan struct{})
		var (
			rpcCtxErrAfterCancel atomic.Value
			observedHasDeadline  atomic.Bool
			observedDeadlineUnix atomic.Int64
		)
		spy := &ackBatchSpyClient{
			QueueClient: lb,
			ackLeaseBatchFn: func(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
				if dl, ok := ctx.Deadline(); ok {
					observedHasDeadline.Store(true)
					observedDeadlineUnix.Store(dl.UnixNano())
				}
				close(inRPC)
				<-releaseRPC
				if ctx.Err() != nil {
					rpcCtxErrAfterCancel.Store(ctx.Err())
				}
				return lb.AckLeaseBatch(ctx, req)
			},
		}

		sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
			ssqueue.WithClock(clk),
			ssqueue.WithAckBatchSize(3),
			ssqueue.WithAckBatchWindow(5*time.Second),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		items := enqueueAndLeaseItems(t, context.Background(), sh, clk.Now(), 3, "ack-midcancel")

		// Caller 0: cancellable with short deadline (1s).
		// Caller 1: longer deadline (30s).
		// Caller 2: medium deadline (10s).
		// -> Shared flushCtx MUST use the latest deadline (30s) and NOT cancel when caller 0 cancels.
		shortDL := time.Now().Add(1 * time.Second)
		medDL := time.Now().Add(10 * time.Second)
		longDL := time.Now().Add(30 * time.Second)

		ctx0, cancel0 := context.WithDeadline(context.Background(), shortDL)
		defer cancel0()
		ctx1, cancel1 := context.WithDeadline(context.Background(), longDL)
		defer cancel1()
		ctx2, cancel2 := context.WithDeadline(context.Background(), medDL)
		defer cancel2()

		errCh0 := make(chan error, 1)
		errCh1 := make(chan error, 1)
		errCh2 := make(chan error, 1)
		go func() { errCh0 <- sh.Dequeue(ctx0, items[0], queue.DequeueMatchItemLease()) }()
		go func() { errCh1 <- sh.Dequeue(ctx1, items[1], queue.DequeueMatchItemLease()) }()
		go func() { errCh2 <- sh.Dequeue(ctx2, items[2], queue.DequeueMatchItemLease()) }()

		// Wait until AckLeaseBatch is actively in-flight.
		select {
		case <-inRPC:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for AckLeaseBatch to enter RPC")
		}

		// Cancel caller 0 mid-RPC: caller 0 must unblock immediately with context.Canceled.
		cancel0()
		select {
		case err0 := <-errCh0:
			require.ErrorIs(t, err0, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("canceled caller 0 stalled waiting for in-flight batch RPC")
		}

		// Release the RPC: siblings 1 and 2 must succeed and flushCtx must remain uncanceled.
		close(releaseRPC)
		require.NoError(t, <-errCh1)
		require.NoError(t, <-errCh2)
		require.Nil(t, rpcCtxErrAfterCancel.Load(), "canceling caller 0 must not cancel shared flushCtx")
		require.True(t, observedHasDeadline.Load(), "when all callers have deadlines, flushCtx must have the latest deadline")
		require.Equal(t, longDL.UnixNano(), observedDeadlineUnix.Load())
	})

	t.Run("no_deadline_caller_removes_batch_deadline", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
		lb, err := ssqueue.NewLocalBackend(context.Background(), "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		var observedHasDeadline atomic.Bool
		spy := &ackBatchSpyClient{
			QueueClient: lb,
			ackLeaseBatchFn: func(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
				_, ok := ctx.Deadline()
				observedHasDeadline.Store(ok)
				return lb.AckLeaseBatch(ctx, req)
			},
		}

		sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
			ssqueue.WithClock(clk),
			ssqueue.WithAckBatchSize(2),
			ssqueue.WithAckBatchWindow(5*time.Second),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		items := enqueueAndLeaseItems(t, context.Background(), sh, clk.Now(), 2, "ack-nodl")
		ctxWithDL, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() { defer wg.Done(); errs[0] = sh.Dequeue(ctxWithDL, items[0], queue.DequeueMatchItemLease()) }()
		go func() {
			defer wg.Done()
			errs[1] = sh.Dequeue(context.Background(), items[1], queue.DequeueMatchItemLease())
		}()
		wg.Wait()

		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
		require.False(t, observedHasDeadline.Load(), "if any caller has no deadline, flushCtx must have no deadline")
	})
}

func TestAckBatcher_DuplicateItemIDHashHandledWithoutErrInvalidArg(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	var (
		dupInBatchDetected atomic.Bool
		invalidArgDetected atomic.Bool
	)
	spy := &ackBatchSpyClient{
		QueueClient: lb,
		ackLeaseFn: func(ctx context.Context, req stqueue.AckLeaseReq) error {
			err := lb.AckLease(ctx, req)
			if errors.Is(err, stqueue.ErrInvalidArg) {
				invalidArgDetected.Store(true)
			}
			return err
		},
		ackLeaseBatchFn: func(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
			seen := make(map[stqueue.ItemKey]struct{}, len(req.Items))
			for _, it := range req.Items {
				if _, dup := seen[it.ItemIDHash]; dup {
					dupInBatchDetected.Store(true)
				}
				seen[it.ItemIDHash] = struct{}{}
			}
			resp, err := lb.AckLeaseBatch(ctx, req)
			if errors.Is(err, stqueue.ErrInvalidArg) {
				invalidArgDetected.Store(true)
			}
			for _, r := range resp.Results {
				if errors.Is(r.Err, stqueue.ErrInvalidArg) {
					invalidArgDetected.Store(true)
				}
			}
			return resp, err
		},
	}

	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
		ssqueue.WithClock(clk),
		ssqueue.WithAckBatchSize(8),
		ssqueue.WithAckBatchWindow(20*time.Millisecond),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	// 1. Concurrent calls sharing the exact same (ItemIDHash, LeaseToken) plus
	//    distinct sibling items in the same window.
	items := enqueueAndLeaseItems(t, ctx, sh, clk.Now(), 4, "ack-dup-same")

	// Send 3 duplicates of items[0] + items[1..3] concurrently (total 6 calls < batchSize 8,
	// so all land in the pending buffer before the linger timer fires).
	calls := []queue.QueueItem{items[0], items[1], items[0], items[2], items[0], items[3]}
	errs := make([]error, len(calls))
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	for i, qi := range calls {
		wg.Add(1)
		go func(idx int, item queue.QueueItem) {
			defer wg.Done()
			<-startGate
			errs[idx] = sh.Dequeue(ctx, item, queue.DequeueMatchItemLease())
		}(i, qi)
	}
	close(startGate)
	wg.Wait()

	require.False(t, dupInBatchDetected.Load(), "AckLeaseBatch must never receive duplicate ItemIDHash in one batch")
	require.False(t, invalidArgDetected.Load(), "duplicate concurrent Dequeue calls must never surface ErrInvalidArg")

	// Distinct items[1..3] must all succeed.
	require.NoError(t, errs[1])
	require.NoError(t, errs[3])
	require.NoError(t, errs[5])

	// Exactly one of the 3 duplicate calls on items[0] succeeds; the other two
	// see ErrQueueItemLeaseMismatch (never ErrInvalidArg).
	var okCnt, mismatchCnt int
	for _, idx := range []int{0, 2, 4} {
		if errs[idx] == nil {
			okCnt++
		} else {
			require.ErrorIs(t, errs[idx], queue.ErrQueueItemLeaseMismatch)
			mismatchCnt++
		}
	}
	require.Equal(t, 1, okCnt)
	require.Equal(t, 2, mismatchCnt)

	// 2. Concurrent calls sharing the same ItemIDHash with DIFFERENT LeaseTokens
	//    (stale worker A vs active worker B) must also split cleanly.
	raceItems := enqueueAndLeaseItems(t, ctx, sh, clk.Now(), 1, "ack-dup-diff-tok")
	staleWorkerA := raceItems[0]
	clk.Advance(35 * time.Second)
	_, err = sh.Scavenge(ctx, 16)
	require.NoError(t, err)
	freshLease, err := sh.Lease(ctx, raceItems[0], 30*time.Second, clk.Now())
	require.NoError(t, err)
	activeWorkerB := raceItems[0]
	activeWorkerB.LeaseID = freshLease

	var errA, errB error
	wg.Add(2)
	gate2 := make(chan struct{})
	go func() {
		defer wg.Done()
		<-gate2
		errA = sh.Dequeue(ctx, staleWorkerA, queue.DequeueMatchItemLease())
	}()
	go func() {
		defer wg.Done()
		<-gate2
		errB = sh.Dequeue(ctx, activeWorkerB, queue.DequeueMatchItemLease())
	}()
	close(gate2)
	wg.Wait()

	require.False(t, dupInBatchDetected.Load())
	require.False(t, invalidArgDetected.Load())
	require.ErrorIs(t, errA, queue.ErrQueueItemLeaseMismatch)
	require.NoError(t, errB, "active worker B must succeed even when racing stale worker A on the same item")
}

func TestAckBatcher_DisabledBypassAndSingleItemFlush(t *testing.T) {
	cases := []struct {
		name string
		opt  ssqueue.Option
	}{
		{name: "window_zero", opt: ssqueue.WithAckBatchWindow(0)},
		{name: "window_negative", opt: ssqueue.WithAckBatchWindow(-time.Millisecond)},
		{name: "batch_size_one", opt: ssqueue.WithAckBatchSize(1)},
		{name: "batch_size_zero", opt: ssqueue.WithAckBatchSize(0)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
			lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, lb.Close()) })

			var singleCalls, batchCalls atomic.Int32
			spy := &ackBatchSpyClient{
				QueueClient: lb,
				ackLeaseFn: func(ctx context.Context, req stqueue.AckLeaseReq) error {
					singleCalls.Add(1)
					return lb.AckLease(ctx, req)
				},
				ackLeaseBatchFn: func(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
					batchCalls.Add(1)
					return lb.AckLeaseBatch(ctx, req)
				},
			}

			sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
				ssqueue.WithClock(clk),
				tc.opt,
			)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sh.Close()) })

			const n = 8
			items := enqueueAndLeaseItems(t, ctx, sh, clk.Now(), n, "ack-disabled-"+tc.name)
			var wg sync.WaitGroup
			for i := range n {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					require.NoError(t, sh.Dequeue(ctx, items[idx], queue.DequeueMatchItemLease()))
				}(i)
			}
			wg.Wait()

			require.Equal(t, int32(n), singleCalls.Load(), "disabled batcher must call AckLease directly")
			require.Zero(t, batchCalls.Load(), "disabled batcher must never call AckLeaseBatch")
		})
	}

	t.Run("single_item_flush_uses_AckLease", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		var singleCalls, batchCalls atomic.Int32
		spy := &ackBatchSpyClient{
			QueueClient: lb,
			ackLeaseFn: func(ctx context.Context, req stqueue.AckLeaseReq) error {
				singleCalls.Add(1)
				return lb.AckLease(ctx, req)
			},
			ackLeaseBatchFn: func(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
				batchCalls.Add(1)
				return lb.AckLeaseBatch(ctx, req)
			},
		}

		sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		items := enqueueAndLeaseItems(t, ctx, sh, clk.Now(), 1, "ack-lone")
		require.NoError(t, sh.Dequeue(ctx, items[0], queue.DequeueMatchItemLease()))

		require.Equal(t, int32(1), singleCalls.Load(), "single-item flush should call AckLease directly")
		require.Zero(t, batchCalls.Load())
	})

	t.Run("batch_size_capped_at_MaxLeaseBatchItems", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		var maxObservedBatch atomic.Int32
		spy := &ackBatchSpyClient{
			QueueClient: lb,
			ackLeaseBatchFn: func(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
				for {
					cur := maxObservedBatch.Load()
					n := int32(len(req.Items))
					if n <= cur || maxObservedBatch.CompareAndSwap(cur, n) {
						break
					}
				}
				return lb.AckLeaseBatch(ctx, req)
			},
		}

		sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
			ssqueue.WithClock(clk),
			ssqueue.WithAckBatchSize(stqueue.MaxLeaseBatchItems+100),
			ssqueue.WithAckBatchWindow(50*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		const n = stqueue.MaxLeaseBatchItems + 1
		items := enqueueAndLeaseItems(t, ctx, sh, clk.Now(), n, "ack-cap")
		startGate := make(chan struct{})
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startGate
				require.NoError(t, sh.Dequeue(ctx, items[idx], queue.DequeueMatchItemLease()))
			}(i)
		}
		close(startGate)
		wg.Wait()

		require.LessOrEqual(t, int(maxObservedBatch.Load()), stqueue.MaxLeaseBatchItems)
		require.Greater(t, int(maxObservedBatch.Load()), 1)
	})
}

func TestAckBatcher_NoGoroutineLeakAfterIdleDrain(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
	lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	// Allow existing runtime goroutines to settle before capturing baseline.
	runtime.GC()
	time.Sleep(10 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	// Intentionally do NOT call sh.Close() to prove ackBatcher leaves 0 idle
	// goroutines after draining without requiring Close().
	sh, err := ssqueue.NewCluster(lb, ssqueue.NewMemKV(clk),
		ssqueue.WithClock(clk),
		ssqueue.WithAckBatchSize(16),
		ssqueue.WithAckBatchWindow(2*time.Millisecond),
	)
	require.NoError(t, err)

	// Burst 1: size-triggered full batch (16 items).
	// Burst 2: timer-triggered partial batch (5 items).
	// Burst 3: single item.
	items := enqueueAndLeaseItems(t, ctx, sh, clk.Now(), 22, "ack-leak")

	runBurst := func(slice []queue.QueueItem) {
		var wg sync.WaitGroup
		for _, qi := range slice {
			wg.Add(1)
			go func(item queue.QueueItem) {
				defer wg.Done()
				require.NoError(t, sh.Dequeue(ctx, item, queue.DequeueMatchItemLease()))
			}(qi)
		}
		wg.Wait()
	}
	runBurst(items[:16])
	runBurst(items[16:21])
	runBurst(items[21:22])

	// Poll in the current goroutine (require.Eventually spawns its own helper
	// goroutine, which would inflate runtime.NumGoroutine() by +1 inside the check).
	deadline := time.Now().Add(2 * time.Second)
	for {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ackBatcher leaked goroutines after idle drain: baseline=%d current=%d", baseGoroutines, runtime.NumGoroutine())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAckBatcher_PartialMultiShardErrorPreservesCommittedResults(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	shard2Err := errors.New("shard 2 unavailable")
	hook := &ackBatchSpyClient{
		QueueClient: lb,
		ackLeaseBatchFn: func(callCtx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
			// Simulate QueueAckLeaseBatch returning BOTH a full per-item Results
			// slice (first half succeeded on Shard 1, second half failed on Shard 2)
			// AND a non-nil top-level joined error.
			res := make([]stqueue.AckLeaseItemResult, len(req.Items))
			for i, it := range req.Items {
				if i < len(req.Items)/2 {
					require.NoError(t, lb.AckLease(callCtx, it))
					res[i] = stqueue.AckLeaseItemResult{Err: nil}
				} else {
					res[i] = stqueue.AckLeaseItemResult{Err: shard2Err}
				}
			}
			return stqueue.AckLeaseBatchResp{Results: res}, shard2Err
		},
	}

	sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk),
		ssqueue.WithClock(clk),
		ssqueue.WithAckBatchSize(4),
		ssqueue.WithAckBatchWindow(50*time.Millisecond),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	items := enqueueAndLeaseItems(t, ctx, sh, clk.Now(), 4, "ack-partial-shard")
	errs := make([]error, len(items))
	var wg sync.WaitGroup
	for i, qi := range items {
		wg.Add(1)
		go func(idx int, item queue.QueueItem) {
			defer wg.Done()
			errs[idx] = sh.Dequeue(ctx, item, queue.DequeueMatchItemLease())
		}(i, qi)
	}
	wg.Wait()

	var okCount, errCount int
	for _, e := range errs {
		if e == nil {
			okCount++
		} else if errors.Is(e, shard2Err) {
			errCount++
		} else {
			t.Fatalf("unexpected error: %v", e)
		}
	}
	require.Equal(t, 2, okCount, "healthy shard items must receive nil even when sibling shard errored")
	require.Equal(t, 2, errCount, "failing shard items must receive their exact shard error")
}

func TestAckBatcher_CrossShardHeadOfLineIsolation(t *testing.T) {
	makeLeasedItem := func(id string, leaseID ulid.ULID) queue.QueueItem {
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		lid := leaseID
		return queue.QueueItem{
			ID:          id,
			FunctionID:  fnID,
			WorkspaceID: envID,
			LeaseID:     &lid,
			Data:        makeItem(acctID, envID, fnID, ulid.Make(), id, queue.KindEdge),
		}
	}

	t.Run("legacy_v1_shard_prefixed_batch_does_not_block_healthy_shard", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		shard1Started := make(chan struct{}, 1)
		shard1Release := make(chan struct{})
		shard1Err := errors.New("shard 1 primary frozen")
		var (
			shard1Batches atomic.Int32
			shard2Batches atomic.Int32
			mixedBatch    atomic.Bool
		)

		spy := &ackBatchSpyClient{
			QueueClient: lb,
			ackLeaseBatchFn: func(callCtx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
				require.NotEmpty(t, req.Items)
				firstShard := stqueue.ShardIDFromLeaseToken(req.Items[0].LeaseToken)
				for _, it := range req.Items[1:] {
					if stqueue.ShardIDFromLeaseToken(it.LeaseToken) != firstShard {
						mixedBatch.Store(true)
					}
				}
				if firstShard == 1 {
					shard1Batches.Add(1)
					select {
					case shard1Started <- struct{}{}:
					default:
					}
					select {
					case <-shard1Release:
						return stqueue.AckLeaseBatchResp{}, shard1Err
					case <-callCtx.Done():
						return stqueue.AckLeaseBatchResp{}, callCtx.Err()
					}
				}
				shard2Batches.Add(1)
				return stqueue.AckLeaseBatchResp{
					Results: make([]stqueue.AckLeaseItemResult, len(req.Items)),
				}, nil
			},
		}

		sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
			ssqueue.WithClock(clk),
			ssqueue.WithAckBatchSize(4),
			ssqueue.WithAckBatchWindow(50*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		expiryMS := clk.Now().Add(30 * time.Second).UnixMilli()
		s1Item0 := makeLeasedItem("s1-job-0", ssqueue.EncodeLeaseID(expiryMS, 0, stqueue.LeaseTokenPrefixForShard(1)|1))
		s1Item1 := makeLeasedItem("s1-job-1", ssqueue.EncodeLeaseID(expiryMS, 0, stqueue.LeaseTokenPrefixForShard(1)|2))
		s2Item0 := makeLeasedItem("s2-job-0", ssqueue.EncodeLeaseID(expiryMS, 0, stqueue.LeaseTokenPrefixForShard(2)|1))
		s2Item1 := makeLeasedItem("s2-job-1", ssqueue.EncodeLeaseID(expiryMS, 0, stqueue.LeaseTokenPrefixForShard(2)|2))

		s1ErrCh0 := make(chan error, 1)
		s1ErrCh1 := make(chan error, 1)
		s2ErrCh0 := make(chan error, 1)
		s2ErrCh1 := make(chan error, 1)

		startGate := make(chan struct{})
		go func() { <-startGate; s1ErrCh0 <- sh.Dequeue(ctx, s1Item0, queue.DequeueMatchItemLease()) }()
		go func() { <-startGate; s1ErrCh1 <- sh.Dequeue(ctx, s1Item1, queue.DequeueMatchItemLease()) }()
		go func() { <-startGate; s2ErrCh0 <- sh.Dequeue(ctx, s2Item0, queue.DequeueMatchItemLease()) }()
		go func() { <-startGate; s2ErrCh1 <- sh.Dequeue(ctx, s2Item1, queue.DequeueMatchItemLease()) }()
		close(startGate)

		// Healthy shard 2 acks MUST return immediately while shard 1 is still hung!
		for i, ch := range []chan error{s2ErrCh0, s2ErrCh1} {
			select {
			case deqErr := <-ch:
				require.NoError(t, deqErr, "healthy shard 2 item %d must complete immediately", i)
			case <-time.After(1 * time.Second):
				close(shard1Release)
				t.Fatalf("healthy shard 2 item %d was head-of-line blocked by frozen shard 1", i)
			}
		}

		// Confirm shard 1's batch is actively blocked before releasing it.
		select {
		case <-shard1Started:
		case <-time.After(1 * time.Second):
			close(shard1Release)
			t.Fatal("timed out waiting for shard 1 AckLeaseBatch to start")
		}
		select {
		case err0 := <-s1ErrCh0:
			t.Fatalf("shard 1 item 0 returned prematurely before release: %v", err0)
		default:
		}

		close(shard1Release)
		require.ErrorIs(t, <-s1ErrCh0, shard1Err)
		require.ErrorIs(t, <-s1ErrCh1, shard1Err)
		require.False(t, mixedBatch.Load(), "AckLeaseBatch must not mix distinct shards in one RPC")
		require.Equal(t, int32(1), shard1Batches.Load())
		require.Equal(t, int32(1), shard2Batches.Load())
	})

	t.Run("logical_v2_partition_batch_does_not_block_healthy_partition", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		part1Started := make(chan struct{}, 1)
		part1Release := make(chan struct{})
		part1Err := errors.New("partition 101 primary frozen")
		var (
			part1Batches atomic.Int32
			part2Batches atomic.Int32
			mixedPart    atomic.Bool
		)

		spy := &ackBatchSpyClient{
			QueueClient: lb,
			ackLeaseBatchFn: func(callCtx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
				require.NotEmpty(t, req.Items)
				firstPart := req.Items[0].LogicalToken.PartitionID
				require.NotZero(t, firstPart, "expected v2 LogicalToken.PartitionID")
				for _, it := range req.Items[1:] {
					if it.LogicalToken.PartitionID != firstPart {
						mixedPart.Store(true)
					}
				}
				if firstPart == 101 {
					part1Batches.Add(1)
					select {
					case part1Started <- struct{}{}:
					default:
					}
					select {
					case <-part1Release:
						return stqueue.AckLeaseBatchResp{}, part1Err
					case <-callCtx.Done():
						return stqueue.AckLeaseBatchResp{}, callCtx.Err()
					}
				}
				part2Batches.Add(1)
				return stqueue.AckLeaseBatchResp{
					Results: make([]stqueue.AckLeaseItemResult, len(req.Items)),
				}, nil
			},
		}

		sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
			ssqueue.WithClock(clk),
			ssqueue.WithAckBatchSize(4),
			ssqueue.WithAckBatchWindow(50*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		const logicalFlag = uint16(1) << 15
		encodeLogicalLease := func(partID partition.PartitionID, epoch uint64, seq uint64) ulid.ULID {
			expiryMS := clk.Now().Add(30 * time.Second).UnixMilli()
			return ssqueue.EncodeLeaseID(
				expiryMS,
				logicalFlag|uint16(partID),
				epoch<<stqueue.LeaseTokenShardShift|seq,
			)
		}

		p1Item0 := makeLeasedItem("p101-job-0", encodeLogicalLease(101, 1, 1))
		p1Item1 := makeLeasedItem("p101-job-1", encodeLogicalLease(101, 1, 2))
		p2Item0 := makeLeasedItem("p202-job-0", encodeLogicalLease(202, 1, 1))
		p2Item1 := makeLeasedItem("p202-job-1", encodeLogicalLease(202, 1, 2))

		p1ErrCh0 := make(chan error, 1)
		p1ErrCh1 := make(chan error, 1)
		p2ErrCh0 := make(chan error, 1)
		p2ErrCh1 := make(chan error, 1)

		startGate := make(chan struct{})
		go func() { <-startGate; p1ErrCh0 <- sh.Dequeue(ctx, p1Item0, queue.DequeueMatchItemLease()) }()
		go func() { <-startGate; p1ErrCh1 <- sh.Dequeue(ctx, p1Item1, queue.DequeueMatchItemLease()) }()
		go func() { <-startGate; p2ErrCh0 <- sh.Dequeue(ctx, p2Item0, queue.DequeueMatchItemLease()) }()
		go func() { <-startGate; p2ErrCh1 <- sh.Dequeue(ctx, p2Item1, queue.DequeueMatchItemLease()) }()
		close(startGate)

		for i, ch := range []chan error{p2ErrCh0, p2ErrCh1} {
			select {
			case deqErr := <-ch:
				require.NoError(t, deqErr, "healthy partition 202 item %d must complete immediately", i)
			case <-time.After(1 * time.Second):
				close(part1Release)
				t.Fatalf("healthy partition 202 item %d was head-of-line blocked by frozen partition 101", i)
			}
		}

		select {
		case <-part1Started:
		case <-time.After(1 * time.Second):
			close(part1Release)
			t.Fatal("timed out waiting for partition 101 AckLeaseBatch to start")
		}

		close(part1Release)
		require.ErrorIs(t, <-p1ErrCh0, part1Err)
		require.ErrorIs(t, <-p1ErrCh1, part1Err)
		require.False(t, mixedPart.Load(), "AckLeaseBatch must not mix distinct partitions in one RPC")
		require.Equal(t, int32(1), part1Batches.Load())
		require.Equal(t, int32(1), part2Batches.Load())
	})

	t.Run("single_item_per_shard_in_same_window_isolated", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		shard1Release := make(chan struct{})
		shard1Err := errors.New("shard 1 single hung")
		spy := &ackBatchSpyClient{
			QueueClient: lb,
			ackLeaseFn: func(callCtx context.Context, req stqueue.AckLeaseReq) error {
				if stqueue.ShardIDFromLeaseToken(req.LeaseToken) == 1 {
					select {
					case <-shard1Release:
						return shard1Err
					case <-callCtx.Done():
						return callCtx.Err()
					}
				}
				return nil
			},
			ackLeaseBatchFn: func(_ context.Context, _ stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
				t.Errorf("single-item per-shard sub-batches should use AckLease directly")
				return stqueue.AckLeaseBatchResp{}, errors.New("unexpected batch call")
			},
		}

		sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
			ssqueue.WithClock(clk),
			ssqueue.WithAckBatchSize(8),
			ssqueue.WithAckBatchWindow(20*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		expiryMS := clk.Now().Add(30 * time.Second).UnixMilli()
		s1Item := makeLeasedItem("s1-lone", ssqueue.EncodeLeaseID(expiryMS, 0, stqueue.LeaseTokenPrefixForShard(1)|1))
		s2Item := makeLeasedItem("s2-lone", ssqueue.EncodeLeaseID(expiryMS, 0, stqueue.LeaseTokenPrefixForShard(2)|1))

		s1ErrCh := make(chan error, 1)
		s2ErrCh := make(chan error, 1)
		go func() { s1ErrCh <- sh.Dequeue(ctx, s1Item, queue.DequeueMatchItemLease()) }()
		go func() { s2ErrCh <- sh.Dequeue(ctx, s2Item, queue.DequeueMatchItemLease()) }()

		select {
		case deqErr := <-s2ErrCh:
			require.NoError(t, deqErr)
		case <-time.After(1 * time.Second):
			close(shard1Release)
			t.Fatal("healthy shard 2 single-item ack was blocked by frozen shard 1")
		}

		close(shard1Release)
		require.ErrorIs(t, <-s1ErrCh, shard1Err)
	})
}
