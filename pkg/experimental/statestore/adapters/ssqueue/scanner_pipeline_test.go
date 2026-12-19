package ssqueue_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	errs "github.com/inngest/inngest/pkg/util/errs"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestScannerPipeline_AsyncNodeProcessorPool(t *testing.T) {
	t.Run("concurrent_batches_single_poller_bounded_and_clean_shutdown", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const (
			procConc     = 4
			totalBatches = 8
			batchSize    = 4
			totalItems   = totalBatches * batchSize
		)

		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		now := time.Now()

		batches := make([]ssqueue.ClaimWorkNodeResp, totalBatches)
		for b := range totalBatches {
			var ptr stqueue.PointerKey
			items := make([]stqueue.ClaimedItem, batchSize)
			for j := range batchSize {
				tok := uint64(b*100 + j + 1)
				p, ci := makeFakeClaimedItem(t, acctID, envID, fnID, fmt.Sprintf("async-b%d-i%d", b, j), tok, now)
				ptr = p
				items[j] = ci
			}
			batches[b] = ssqueue.ClaimWorkNodeResp{
				ShardID:           1,
				PrimaryShardCount: 1,
				ClaimWorkResp: ssqueue.ClaimWorkResp{
					Pointer: ptr,
					Items:   items,
				},
			}
		}

		var (
			pollerInFlight   atomic.Int32
			maxPollerConc    atomic.Int32
			confirmInFlight  atomic.Int32
			maxConfirmConc   atomic.Int32
			nextBatch        atomic.Int32
			reachedFour      = make(chan struct{})
			reachedFourOnce  sync.Once
			releaseGate      = make(chan struct{})
			dispatchedCnt    atomic.Int32
			allDispatched    = make(chan struct{})
			allDispOnce      sync.Once
		)

		recordMax := func(dst *atomic.Int32, cur int32) {
			for {
				prev := dst.Load()
				if cur <= prev || dst.CompareAndSwap(prev, cur) {
					return
				}
			}
		}

		cli := &fakeNodeClusterQueueClient{
			fakeClusterQueueClient: fakeClusterQueueClient{
				confirmLeaseBatchFn: func(cctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
					cur := confirmInFlight.Add(1)
					recordMax(&maxConfirmConc, cur)
					defer confirmInFlight.Add(-1)

					if cur == procConc {
						reachedFourOnce.Do(func() { close(reachedFour) })
					}
					select {
					case <-releaseGate:
					case <-time.After(2 * time.Second):
					}

					res := make([]stqueue.ConfirmLeaseItemResult, len(req.Items))
					exp := time.Now().Add(30 * time.Second).UnixMilli()
					for i := range res {
						res[i].LeaseExpiresAtMS = exp
					}
					return stqueue.ConfirmLeaseBatchResp{Results: res}, nil
				},
			},
			primaryNodesFn: func() []string { return []string{"node-1"} },
			claimWorkNodeFn: func(cctx context.Context, req ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
				cur := pollerInFlight.Add(1)
				recordMax(&maxPollerConc, cur)
				defer pollerInFlight.Add(-1)

				idx := int(nextBatch.Add(1) - 1)
				if idx < len(batches) {
					return batches[idx], nil
				}
				<-cctx.Done()
				return ssqueue.ClaimWorkNodeResp{}, cctx.Err()
			},
		}

		sh, err := ssqueue.NewCluster(
			cli,
			ssqueue.NewMemKV(sys.NewRealClock()),
			ssqueue.WithClaimBatchSize(batchSize),
			ssqueue.WithNodeProcessConcurrency(procConc),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		sem := newAuditingSemaphore(totalItems)
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: sem,
			Dispatch: func(_ context.Context, _ queue.ProcessItem) (queue.DispatchedItem, error) {
				defer sem.Release(1)
				if dispatchedCnt.Add(1) == totalItems {
					allDispOnce.Do(func() { close(allDispatched) })
				}
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		runDone := make(chan error, 1)
		go func() { runDone <- sh.Run(ctx, rt) }()

		// Wait until all 4 processor slots are concurrently inside ConfirmLeaseBatch.
		select {
		case <-reachedFour:
		case <-time.After(5 * time.Second):
			t.Fatalf("expected %d batches to process concurrently (max observed=%d)", procConc, maxConfirmConc.Load())
		}

		// Give the poller a moment to ensure it does NOT exceed procConc.
		time.Sleep(25 * time.Millisecond)
		require.Equal(t, int32(procConc), maxConfirmConc.Load(), "processor concurrency must be bounded by nodeProcessConcurrency")
		require.Equal(t, int32(1), maxPollerConc.Load(), "must run strictly 1 ClaimWorkNode poller per node")

		close(releaseGate)

		select {
		case <-allDispatched:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %d dispatched items (got %d)", totalItems, dispatchedCnt.Load())
		}

		cancel()
		require.NoError(t, <-runDone)

		require.Zero(t, confirmInFlight.Load(), "clean shutdown must wait for all in-flight batch processors (procWG.Wait)")
		require.Zero(t, pollerInFlight.Load())
		require.Equal(t, int32(1), maxPollerConc.Load())
		require.Equal(t, int32(procConc), maxConfirmConc.Load())

		cur, _, violations := sem.stats()
		require.Zero(t, violations)
		require.Zero(t, cur)
	})

	t.Run("shutdown_waits_for_inflight_processor_goroutines", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		ptr, ci := makeFakeClaimedItem(t, acctID, envID, fnID, "shutdown-wait-0", 7001, time.Now())

		var (
			servedOnce    atomic.Bool
			inConfirm     = make(chan struct{})
			allowExit     = make(chan struct{})
			confirmExited atomic.Bool
		)

		cli := &fakeNodeClusterQueueClient{
			fakeClusterQueueClient: fakeClusterQueueClient{
				confirmLeaseBatchFn: func(_ context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
					close(inConfirm)
					<-allowExit
					confirmExited.Store(true)
					res := make([]stqueue.ConfirmLeaseItemResult, len(req.Items))
					res[0].LeaseExpiresAtMS = time.Now().Add(30 * time.Second).UnixMilli()
					return stqueue.ConfirmLeaseBatchResp{Results: res}, nil
				},
			},
			primaryNodesFn: func() []string { return []string{"node-1"} },
			claimWorkNodeFn: func(cctx context.Context, _ ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
				if servedOnce.CompareAndSwap(false, true) {
					return ssqueue.ClaimWorkNodeResp{
						ShardID:           1,
						PrimaryShardCount: 1,
						ClaimWorkResp:     ssqueue.ClaimWorkResp{Pointer: ptr, Items: []stqueue.ClaimedItem{ci}},
					}, nil
				}
				<-cctx.Done()
				return ssqueue.ClaimWorkNodeResp{}, cctx.Err()
			},
		}

		sh, err := ssqueue.NewCluster(
			cli,
			ssqueue.NewMemKV(sys.NewRealClock()),
			ssqueue.WithNodeProcessConcurrency(4),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		sem := newAuditingSemaphore(4)
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: sem,
			Dispatch: func(_ context.Context, _ queue.ProcessItem) (queue.DispatchedItem, error) {
				defer sem.Release(1)
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		runDone := make(chan error, 1)
		go func() { runDone <- sh.Run(ctx, rt) }()

		<-inConfirm
		cancel()

		// sh.Run MUST stay blocked in procWG.Wait() until the in-flight batch exits.
		select {
		case err := <-runDone:
			t.Fatalf("sh.Run returned before in-flight processClaimedBatch finished: %v", err)
		case <-time.After(40 * time.Millisecond):
		}

		close(allowExit)
		require.NoError(t, <-runDone)
		require.True(t, confirmExited.Load())
		cur, _, violations := sem.stats()
		require.Zero(t, violations)
		require.Zero(t, cur)
	})

	t.Run("sync_inline_when_node_process_concurrency_is_1", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		now := time.Now()
		var (
			confirmInFlight atomic.Int32
			maxConfirmConc  atomic.Int32
			nextBatch       atomic.Int32
			dispatchedCnt   atomic.Int32
			allDone         = make(chan struct{})
		)
		const numBatches = 4
		cli := &fakeNodeClusterQueueClient{
			fakeClusterQueueClient: fakeClusterQueueClient{
				confirmLeaseBatchFn: func(_ context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
					cur := confirmInFlight.Add(1)
					for {
						prev := maxConfirmConc.Load()
						if cur <= prev || maxConfirmConc.CompareAndSwap(prev, cur) {
							break
						}
					}
					defer confirmInFlight.Add(-1)
					time.Sleep(15 * time.Millisecond)
					return stqueue.ConfirmLeaseBatchResp{
						Results: []stqueue.ConfirmLeaseItemResult{{LeaseExpiresAtMS: now.Add(30 * time.Second).UnixMilli()}},
					}, nil
				},
			},
			primaryNodesFn: func() []string { return []string{"node-1"} },
			claimWorkNodeFn: func(cctx context.Context, _ ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
				idx := int(nextBatch.Add(1) - 1)
				if idx < numBatches {
					ptr, ci := makeFakeClaimedItem(t, acctID, envID, fnID, fmt.Sprintf("sync-%d", idx), uint64(8000+idx), now)
					return ssqueue.ClaimWorkNodeResp{
						ShardID:           1,
						PrimaryShardCount: 1,
						ClaimWorkResp:     ssqueue.ClaimWorkResp{Pointer: ptr, Items: []stqueue.ClaimedItem{ci}},
					}, nil
				}
				<-cctx.Done()
				return ssqueue.ClaimWorkNodeResp{}, cctx.Err()
			},
		}

		sh, err := ssqueue.NewCluster(
			cli,
			ssqueue.NewMemKV(sys.NewRealClock()),
			ssqueue.WithNodeProcessConcurrency(1),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		sem := newAuditingSemaphore(8)
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: sem,
			Dispatch: func(_ context.Context, _ queue.ProcessItem) (queue.DispatchedItem, error) {
				defer sem.Release(1)
				if dispatchedCnt.Add(1) == numBatches {
					close(allDone)
				}
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		runDone := make(chan error, 1)
		go func() { runDone <- sh.Run(ctx, rt) }()

		select {
		case <-allDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for synchronous batches")
		}
		cancel()
		require.NoError(t, <-runDone)
		require.Equal(t, int32(1), maxConfirmConc.Load(), "WithNodeProcessConcurrency(1) must execute batches synchronously")
	})

	t.Run("semaphore_backpressure_prevents_overclaiming", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const (
			semCap    = 8
			batchSize = 4
		)
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		now := time.Now()

		var (
			claimedItems   atomic.Int32
			unclaimedItems atomic.Int32
			dispatchedCnt  atomic.Int32
			allEightBusy   = make(chan struct{})
			releaseWorkers = make(chan struct{})
			workerWG       sync.WaitGroup
		)

		cli := &fakeNodeClusterQueueClient{
			fakeClusterQueueClient: fakeClusterQueueClient{
				unclaimAndParkFn: func(_ context.Context, req stqueue.UnclaimAndParkReq) error {
					unclaimedItems.Add(int32(len(req.Items)))
					return nil
				},
			},
			primaryNodesFn: func() []string { return []string{"node-1"} },
			claimWorkNodeFn: func(cctx context.Context, req ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
				base := int(claimedItems.Add(int32(req.MaxItems))) - req.MaxItems
				var ptr stqueue.PointerKey
				items := make([]stqueue.ClaimedItem, req.MaxItems)
				for j := range req.MaxItems {
					p, ci := makeFakeClaimedItem(t, acctID, envID, fnID, fmt.Sprintf("bp-%d", base+j), uint64(9000+base+j), now)
					ptr = p
					items[j] = ci
				}
				return ssqueue.ClaimWorkNodeResp{
					ShardID:           1,
					PrimaryShardCount: 1,
					ClaimWorkResp:     ssqueue.ClaimWorkResp{Pointer: ptr, Items: items},
				}, nil
			},
		}

		sh, err := ssqueue.NewCluster(
			cli,
			ssqueue.NewMemKV(sys.NewRealClock()),
			ssqueue.WithClaimBatchSize(batchSize),
			ssqueue.WithNodeProcessConcurrency(16),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		sem := newAuditingSemaphore(semCap)
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: sem,
			Dispatch: func(_ context.Context, _ queue.ProcessItem) (queue.DispatchedItem, error) {
				workerWG.Add(1)
				go func() {
					defer workerWG.Done()
					defer sem.Release(1)
					if dispatchedCnt.Add(1) == semCap {
						close(allEightBusy)
					}
					<-releaseWorkers
				}()
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		runDone := make(chan error, 1)
		go func() { runDone <- sh.Run(ctx, rt) }()

		select {
		case <-allEightBusy:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %d workers to saturate semaphore", semCap)
		}

		// Wait briefly while workers hold all 8 slots; poller must stay blocked
		// and NOT over-claim extra batches.
		time.Sleep(40 * time.Millisecond)
		require.Equal(t, int32(semCap), claimedItems.Load(), "poller must not over-claim beyond WorkerSemaphore capacity")
		require.Zero(t, unclaimedItems.Load(), "zero over-claimed items should need UnclaimAndPark")

		cancel()
		close(releaseWorkers)
		require.NoError(t, <-runDone)
		workerWG.Wait()

		cur, maxObs, violations := sem.stats()
		require.Zero(t, violations)
		require.Equal(t, int64(semCap), maxObs)
		require.Zero(t, cur)
	})
}

// batchSimCapacityManager simulates a realistic CapacityManager supporting
// batch Acquire(Amount: N) with configurable latency, capacity cap, and exact
// RetryAfter reporting.
type batchSimCapacityManager struct {
	mu           sync.Mutex
	delay        time.Duration
	remaining    int
	retryAfter   time.Time
	acquireCalls atomic.Int32
	amounts      []int
	releaseCalls atomic.Int32
}

func (m *batchSimCapacityManager) Check(context.Context, *constraintapi.CapacityCheckRequest) (*constraintapi.CapacityCheckResponse, errs.UserError, errs.InternalError) {
	return &constraintapi.CapacityCheckResponse{}, nil, nil
}

func (m *batchSimCapacityManager) Acquire(ctx context.Context, req *constraintapi.CapacityAcquireRequest) (*constraintapi.CapacityAcquireResponse, errs.InternalError) {
	m.acquireCalls.Add(1)
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			return nil, errs.Wrap(0, false, "canceled: %w", ctx.Err())
		}
	}
	if err := req.Valid(); err != nil {
		return nil, errs.Wrap(0, false, "invalid request: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.amounts = append(m.amounts, req.Amount)

	grant := min(req.Amount, m.remaining)
	m.remaining -= grant

	leases := make([]constraintapi.CapacityLease, grant)
	for i := range grant {
		lid, err := ulid.New(ulid.Timestamp(req.CurrentTime.Add(req.Duration)), rand.Reader)
		if err != nil {
			return nil, errs.Wrap(0, false, "ulid: %w", err)
		}
		leases[i] = constraintapi.CapacityLease{
			LeaseID:        lid,
			IdempotencyKey: req.LeaseIdempotencyKeys[i],
		}
	}

	resp := &constraintapi.CapacityAcquireResponse{
		Leases: leases,
	}
	if grant < req.Amount {
		exhausted := constraintapi.ConstraintItem{
			Kind: constraintapi.ConstraintKindConcurrency,
			Concurrency: &constraintapi.ConcurrencyConstraint{
				Mode:  enums.ConcurrencyModeStep,
				Scope: enums.ConcurrencyScopeFn,
			},
		}
		resp.ExhaustedConstraints = []constraintapi.ConstraintItem{exhausted}
		resp.LimitingConstraints = []constraintapi.ConstraintItem{exhausted}
		resp.RetryAfter = m.retryAfter
	}
	return resp, nil
}

func (m *batchSimCapacityManager) ExtendLease(_ context.Context, req *constraintapi.CapacityExtendLeaseRequest) (*constraintapi.CapacityExtendLeaseResponse, errs.InternalError) {
	lid, err := ulid.New(ulid.Timestamp(time.Now().Add(req.Duration)), rand.Reader)
	if err != nil {
		return nil, errs.Wrap(0, false, "ulid: %w", err)
	}
	return &constraintapi.CapacityExtendLeaseResponse{LeaseID: &lid}, nil
}

func (m *batchSimCapacityManager) Release(_ context.Context, _ *constraintapi.CapacityReleaseRequest) (*constraintapi.CapacityReleaseResponse, errs.InternalError) {
	m.releaseCalls.Add(1)
	return &constraintapi.CapacityReleaseResponse{}, nil
}

func TestScannerPipeline_BatchConstraintCheck(t *testing.T) {
	runScenario := func(
		t *testing.T,
		batchSize int,
		grantCap int,
		delay time.Duration,
		retryAfter time.Time,
		now time.Time,
	) (
		elapsed time.Duration,
		acquireCalls int32,
		amounts []int,
		confirmedTokens []uint64,
		confirmParks []*stqueue.ConfirmLeasePark,
		dispatchedItems []queue.ProcessItem,
		unclaimReqs []stqueue.UnclaimAndParkReq,
		sem *auditingSemaphore,
	) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		var ptr stqueue.PointerKey
		claimed := make([]stqueue.ClaimedItem, batchSize)
		for i := range batchSize {
			p, ci := makeFakeClaimedItem(t, acctID, envID, fnID, fmt.Sprintf("cc-item-%02d", i), uint64(1000+i+1), now)
			ptr = p
			claimed[i] = ci
		}

		var (
			servedOnce     atomic.Bool
			mu             sync.Mutex
			claimStart     time.Time
			doneCh         = make(chan struct{})
			doneOnce       sync.Once
			expectDispatch = min(batchSize, grantCap)
			expectUnclaim  = batchSize - expectDispatch
			gotDispatch    int
			gotUnclaim     int
		)
		checkDone := func() {
			if gotDispatch == expectDispatch && gotUnclaim == expectUnclaim {
				doneOnce.Do(func() { close(doneCh) })
			}
		}

		cli := &fakeNodeClusterQueueClient{
			fakeClusterQueueClient: fakeClusterQueueClient{
				confirmLeaseBatchFn: func(_ context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
					mu.Lock()
					for _, it := range req.Items {
						confirmedTokens = append(confirmedTokens, it.LeaseToken)
					}
					if req.Park != nil {
						p := *req.Park
						confirmParks = append(confirmParks, &p)
					}
					mu.Unlock()
					res := make([]stqueue.ConfirmLeaseItemResult, len(req.Items))
					exp := now.Add(30 * time.Second).UnixMilli()
					for i := range res {
						res[i].LeaseExpiresAtMS = exp
					}
					return stqueue.ConfirmLeaseBatchResp{Results: res}, nil
				},
				unclaimAndParkFn: func(_ context.Context, req stqueue.UnclaimAndParkReq) error {
					mu.Lock()
					unclaimReqs = append(unclaimReqs, req)
					gotUnclaim += len(req.Items)
					checkDone()
					mu.Unlock()
					return nil
				},
			},
			primaryNodesFn: func() []string { return []string{"node-1"} },
			claimWorkNodeFn: func(cctx context.Context, _ ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
				if servedOnce.CompareAndSwap(false, true) {
					mu.Lock()
					claimStart = time.Now()
					mu.Unlock()
					return ssqueue.ClaimWorkNodeResp{
						ShardID:           1,
						PrimaryShardCount: 1,
						ClaimWorkResp:     ssqueue.ClaimWorkResp{Pointer: ptr, Items: claimed},
					}, nil
				}
				<-cctx.Done()
				return ssqueue.ClaimWorkNodeResp{}, cctx.Err()
			},
		}

		clk := sim.NewSimClock(now)
		sh, err := ssqueue.NewCluster(
			cli,
			ssqueue.NewMemKV(clk),
			ssqueue.WithClock(clk),
			ssqueue.WithClaimBatchSize(batchSize),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		cm := &batchSimCapacityManager{
			delay:      delay,
			remaining:  grantCap,
			retryAfter: retryAfter,
		}
		qp := makeTestProcessor(t, sh,
			queue.WithCapacityManager(cm),
			queue.WithPartitionConstraintConfigGetter(func(context.Context, queue.PartitionIdentifier) queue.PartitionConstraintConfig {
				return queue.PartitionConstraintConfig{
					FunctionVersion: 1,
					Concurrency: queue.PartitionConcurrency{
						AccountConcurrency:  100,
						FunctionConcurrency: 100,
					},
				}
			}),
		)

		sem = newAuditingSemaphore(batchSize)
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: sem,
			Leaser:          qp.(queue.QueueItemLeaser),
			Dispatch: func(_ context.Context, pi queue.ProcessItem) (queue.DispatchedItem, error) {
				defer sem.Release(1)
				mu.Lock()
				dispatchedItems = append(dispatchedItems, pi)
				gotDispatch++
				checkDone()
				mu.Unlock()
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		runDone := make(chan error, 1)
		go func() { runDone <- sh.Run(ctx, rt) }()

		select {
		case <-doneCh:
			mu.Lock()
			elapsed = time.Since(claimStart)
			mu.Unlock()
		case <-time.After(5 * time.Second):
			mu.Lock()
			d, u := gotDispatch, gotUnclaim
			mu.Unlock()
			t.Fatalf("timed out waiting for batch constraint scenario (dispatched=%d/%d, unclaimed=%d/%d)",
				d, expectDispatch, u, expectUnclaim)
		}

		cancel()
		require.NoError(t, <-runDone)

		cm.mu.Lock()
		amounts = append([]int(nil), cm.amounts...)
		cm.mu.Unlock()
		return elapsed, cm.acquireCalls.Load(), amounts, confirmedTokens, confirmParks, dispatchedItems, unclaimReqs, sem
	}

	t.Run("32_items_with_20ms_delay_completes_in_2_batch_rpcs", func(t *testing.T) {
		now := time.Now()
		elapsed, calls, amounts, confirmed, confirmParks, dispatched, unclaims, sem := runScenario(
			t, 32, 32, 20*time.Millisecond, now.Add(5*time.Second), now,
		)

		// 32 items split into 20 + 12 (constraintapi.MaximumAmount = 20) -> 2 RPCs (~40ms), NOT 32 RPCs (~640ms)!
		require.Equal(t, int32(2), calls, "expected 2 batch Acquire RPCs (20+12) for 32 items")
		require.Equal(t, []int{20, 12}, amounts)
		require.Less(t, elapsed, 250*time.Millisecond, "32 items with 20ms Acquire must finish in ~40ms, not 640ms (got %v)", elapsed)
		require.Len(t, confirmed, 32)
		require.Empty(t, confirmParks)
		require.Len(t, dispatched, 32)
		require.Empty(t, unclaims)

		seenLeases := make(map[ulid.ULID]bool, 32)
		for i, pi := range dispatched {
			require.Equal(t, fmt.Sprintf("cc-item-%02d", i), pi.I.ID)
			require.NotNil(t, pi.CapacityLease)
			require.False(t, seenLeases[pi.CapacityLease.LeaseID])
			seenLeases[pi.CapacityLease.LeaseID] = true
		}

		cur, _, violations := sem.stats()
		require.Zero(t, violations)
		require.Zero(t, cur)
	})

	t.Run("partial_grant_confirms_prefix_and_unclaims_tail_with_exact_retry_after", func(t *testing.T) {
		now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		retryAfter := now.Add(7500 * time.Millisecond)

		_, calls, amounts, confirmed, confirmParks, dispatched, unclaims, sem := runScenario(
			t, 32, 11, 0, retryAfter, now,
		)

		// Partial grant in chunk 1 (11 < 20) must NOT issue chunk 2.
		require.Equal(t, int32(1), calls)
		require.Equal(t, []int{20}, amounts)

		require.Len(t, confirmed, 11)
		require.Len(t, dispatched, 11)
		for i := range 11 {
			require.Equal(t, uint64(1000+i+1), confirmed[i])
			require.Equal(t, fmt.Sprintf("cc-item-%02d", i), dispatched[i].I.ID)
			require.NotNil(t, dispatched[i].CapacityLease)
		}

		// Park is piggybacked onto ConfirmLeaseBatch (1 WAL record), and the
		// trailing UnclaimAndPark releases the ungranted volatile tail with
		// ParkWakeAtMS=0 (0 WAL).
		require.Len(t, confirmParks, 1, "ConfirmLeaseBatch must piggyback exact RetryAfter park")
		require.Equal(t, retryAfter.UnixMilli(), confirmParks[0].WakeAtMS)
		require.Len(t, unclaims, 1, "ungranted tail must be unclaimed in 1 UnclaimAndPark RPC")
		require.Zero(t, unclaims[0].ParkWakeAtMS, "UnclaimAndPark tail release must not re-park after ConfirmLeaseBatch parked")
		require.Len(t, unclaims[0].Items, 21)
		for i, ack := range unclaims[0].Items {
			require.Equal(t, uint64(1000+11+i+1), ack.LeaseToken)
		}

		cur, _, violations := sem.stats()
		require.Zero(t, violations)
		require.Zero(t, cur, "all 21 ungranted and 11 dispatched worker semaphore slots must be released")
	})

	t.Run("partial_grant_in_second_chunk", func(t *testing.T) {
		now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		retryAfter := now.Add(9 * time.Second)

		_, calls, amounts, confirmed, confirmParks, dispatched, unclaims, sem := runScenario(
			t, 32, 25, 0, retryAfter, now,
		)

		require.Equal(t, int32(2), calls)
		require.Equal(t, []int{20, 12}, amounts)
		require.Len(t, confirmed, 25)
		require.Len(t, dispatched, 25)

		require.Len(t, confirmParks, 1)
		require.Equal(t, retryAfter.UnixMilli(), confirmParks[0].WakeAtMS)
		require.Len(t, unclaims, 1)
		require.Zero(t, unclaims[0].ParkWakeAtMS)
		require.Len(t, unclaims[0].Items, 7)
		for i, ack := range unclaims[0].Items {
			require.Equal(t, uint64(1000+25+i+1), ack.LeaseToken)
		}

		cur, _, violations := sem.stats()
		require.Zero(t, violations)
		require.Zero(t, cur)
	})

	t.Run("full_rejection_releases_all_worker_semaphores", func(t *testing.T) {
		now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		retryAfter := now.Add(12 * time.Second)

		_, calls, amounts, confirmed, confirmParks, dispatched, unclaims, sem := runScenario(
			t, 32, 0, 0, retryAfter, now,
		)

		require.Equal(t, int32(1), calls)
		require.Equal(t, []int{20}, amounts)
		require.Empty(t, confirmed)
		require.Empty(t, confirmParks)
		require.Empty(t, dispatched)

		require.Len(t, unclaims, 1)
		require.Equal(t, retryAfter.UnixMilli(), unclaims[0].ParkWakeAtMS)
		require.Len(t, unclaims[0].Items, 32)

		cur, _, violations := sem.stats()
		require.Zero(t, violations)
		require.Zero(t, cur, "all 32 worker semaphore slots must be released on full rejection")
	})

	t.Run("gcra_throttle_falls_back_to_per_item_constraint_check", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const batchN = 4
		now := time.Date(2026, 12, 16, 12, 30, 0, 0, time.UTC)
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()

		var ptr stqueue.PointerKey
		claimed := make([]stqueue.ClaimedItem, batchN)
		for i := range batchN {
			jobID := fmt.Sprintf("gcra-item-%d", i)
			it := makeItem(acctID, envID, fnID, ulid.Make(), jobID, queue.KindStart)
			it.Throttle = &queue.Throttle{
				Key:               "eval-throttle-key",
				KeyExpressionHash: "expr-throttle-hash",
				Limit:             10,
				Period:            60,
			}
			qi := queue.QueueItem{
				ID:          jobID,
				AtMS:        now.UnixMilli(),
				WallTimeMS:  now.UnixMilli(),
				FunctionID:  fnID,
				WorkspaceID: envID,
				Data:        it,
			}
			raw, err := ssqueue.EncodeQueueItem(qi)
			require.NoError(t, err)
			p := ssqueue.DefaultBucketKeyForItem(qi).PointerKey()
			ptr = p
			claimed[i] = stqueue.ClaimedItem{
				Pointer:          p,
				ItemID:           []byte(jobID),
				ItemIDHash:       stqueue.HashItemID([]byte(jobID)),
				GroupID:          it.Identifier.RunID,
				AtMS:             now.UnixMilli(),
				Payload:          raw,
				LeaseToken:       uint64(4000 + i + 1),
				LeaseExpiresAtMS: now.Add(2 * time.Second).UnixMilli(),
				Provisional:      true,
			}
		}

		var (
			servedOnce atomic.Bool
			mu         sync.Mutex
			reqs       []constraintapi.CapacityAcquireRequest
			dispatched []queue.ProcessItem
			allDone    = make(chan struct{})
		)

		cm := &funcCapacityManager{
			acquireFn: func(_ context.Context, req *constraintapi.CapacityAcquireRequest) (*constraintapi.CapacityAcquireResponse, errs.InternalError) {
				mu.Lock()
				reqs = append(reqs, *req)
				mu.Unlock()
				leases := make([]constraintapi.CapacityLease, req.Amount)
				for i := range req.Amount {
					lid := ulid.MustNew(ulid.Timestamp(req.CurrentTime.Add(req.Duration)), rand.Reader)
					leases[i] = constraintapi.CapacityLease{
						LeaseID:        lid,
						IdempotencyKey: req.LeaseIdempotencyKeys[i],
					}
				}
				return &constraintapi.CapacityAcquireResponse{Leases: leases}, nil
			},
		}

		cli := &fakeNodeClusterQueueClient{
			primaryNodesFn: func() []string { return []string{"node-1"} },
			claimWorkNodeFn: func(cctx context.Context, _ ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
				if servedOnce.CompareAndSwap(false, true) {
					return ssqueue.ClaimWorkNodeResp{
						ShardID:           1,
						PrimaryShardCount: 1,
						ClaimWorkResp:     ssqueue.ClaimWorkResp{Pointer: ptr, Items: claimed},
					}, nil
				}
				<-cctx.Done()
				return ssqueue.ClaimWorkNodeResp{}, cctx.Err()
			},
		}

		clk := sim.NewSimClock(now)
		sh, err := ssqueue.NewCluster(cli, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk), ssqueue.WithClaimBatchSize(batchN))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		qp := makeTestProcessor(t, sh,
			queue.WithCapacityManager(cm),
			queue.WithPartitionConstraintConfigGetter(func(context.Context, queue.PartitionIdentifier) queue.PartitionConstraintConfig {
				return queue.PartitionConstraintConfig{
					FunctionVersion: 1,
					Concurrency: queue.PartitionConcurrency{
						AccountConcurrency:  100,
						FunctionConcurrency: 100,
					},
					Throttle: &queue.PartitionThrottle{
						ThrottleKeyExpressionHash: "expr-throttle-hash",
						Limit:                     10,
						Period:                    60,
					},
				}
			}),
		)

		sem := newAuditingSemaphore(batchN)
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: sem,
			Leaser:          qp.(queue.QueueItemLeaser),
			Dispatch: func(_ context.Context, pi queue.ProcessItem) (queue.DispatchedItem, error) {
				defer sem.Release(1)
				mu.Lock()
				dispatched = append(dispatched, pi)
				done := len(dispatched) == batchN
				mu.Unlock()
				if done {
					close(allDone)
				}
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		runDone := make(chan error, 1)
		go func() { runDone <- sh.Run(ctx, rt) }()

		select {
		case <-allDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for throttled items")
		}
		cancel()
		require.NoError(t, <-runDone)

		mu.Lock()
		require.Len(t, reqs, batchN, "GCRA/throttle items must fall back to per-item ItemLeaseConstraintCheck")
		for i, r := range reqs {
			require.Equal(t, 1, r.Amount)
			require.Equal(t, fmt.Sprintf("gcra-item-%d", i), r.IdempotencyKey, "per-item IdempotencyKey must be preserved for skipGCRA")
		}
		require.Len(t, dispatched, batchN)
		mu.Unlock()

		cur, _, violations := sem.stats()
		require.Zero(t, violations)
		require.Zero(t, cur)
	})

	t.Run("fairness_reduction_with_non_exhausted_limiting_does_not_park", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const batchN = 6
		now := time.Date(2026, 12, 16, 12, 45, 0, 0, time.UTC)
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()

		var ptr stqueue.PointerKey
		claimed := make([]stqueue.ClaimedItem, batchN)
		for i := range batchN {
			p, ci := makeFakeClaimedItem(t, acctID, envID, fnID, fmt.Sprintf("fair-%d", i), uint64(5000+i+1), now)
			ptr = p
			claimed[i] = ci
		}

		var (
			servedOnce  atomic.Bool
			mu          sync.Mutex
			acquireCnt  int
			dispatched  []string
			unclaimReqs []stqueue.UnclaimAndParkReq
			doneCh      = make(chan struct{})
			doneOnce    sync.Once
		)
		checkDone := func() {
			if len(dispatched) == 3 && len(unclaimReqs) == 1 {
				doneOnce.Do(func() { close(doneCh) })
			}
		}

		cm := &funcCapacityManager{
			acquireFn: func(_ context.Context, req *constraintapi.CapacityAcquireRequest) (*constraintapi.CapacityAcquireResponse, errs.InternalError) {
				mu.Lock()
				acquireCnt++
				mu.Unlock()
				leases := make([]constraintapi.CapacityLease, 3)
				for i := range 3 {
					lid := ulid.MustNew(ulid.Timestamp(req.CurrentTime.Add(req.Duration)), rand.Reader)
					leases[i] = constraintapi.CapacityLease{
						LeaseID:        lid,
						IdempotencyKey: req.LeaseIdempotencyKeys[i],
					}
				}
				// Non-exhausted LimitingConstraints + FairnessReduction > 0 (even with a non-zero RetryAfter):
				// must NOT park the pointer because capacity still exists!
				return &constraintapi.CapacityAcquireResponse{
					Leases: leases,
					LimitingConstraints: []constraintapi.ConstraintItem{{
						Kind: constraintapi.ConstraintKindConcurrency,
						Concurrency: &constraintapi.ConcurrencyConstraint{
							Mode:  enums.ConcurrencyModeStep,
							Scope: enums.ConcurrencyScopeFn,
						},
					}},
					ExhaustedConstraints: nil,
					FairnessReduction:    3,
					RetryAfter:           now.Add(5 * time.Second),
				}, nil
			},
		}

		cli := &fakeNodeClusterQueueClient{
			fakeClusterQueueClient: fakeClusterQueueClient{
				unclaimAndParkFn: func(_ context.Context, req stqueue.UnclaimAndParkReq) error {
					mu.Lock()
					unclaimReqs = append(unclaimReqs, req)
					checkDone()
					mu.Unlock()
					return nil
				},
			},
			primaryNodesFn: func() []string { return []string{"node-1"} },
			claimWorkNodeFn: func(cctx context.Context, _ ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
				if servedOnce.CompareAndSwap(false, true) {
					return ssqueue.ClaimWorkNodeResp{
						ShardID:           1,
						PrimaryShardCount: 1,
						ClaimWorkResp:     ssqueue.ClaimWorkResp{Pointer: ptr, Items: claimed},
					}, nil
				}
				<-cctx.Done()
				return ssqueue.ClaimWorkNodeResp{}, cctx.Err()
			},
		}

		clk := sim.NewSimClock(now)
		sh, err := ssqueue.NewCluster(cli, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk), ssqueue.WithClaimBatchSize(batchN))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		qp := makeTestProcessor(t, sh,
			queue.WithCapacityManager(cm),
			queue.WithPartitionConstraintConfigGetter(func(context.Context, queue.PartitionIdentifier) queue.PartitionConstraintConfig {
				return queue.PartitionConstraintConfig{
					FunctionVersion: 1,
					Concurrency: queue.PartitionConcurrency{
						AccountConcurrency:  100,
						FunctionConcurrency: 100,
					},
				}
			}),
		)

		sem := newAuditingSemaphore(batchN)
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: sem,
			Leaser:          qp.(queue.QueueItemLeaser),
			Dispatch: func(_ context.Context, pi queue.ProcessItem) (queue.DispatchedItem, error) {
				defer sem.Release(1)
				mu.Lock()
				dispatched = append(dispatched, pi.I.ID)
				checkDone()
				mu.Unlock()
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		runDone := make(chan error, 1)
		go func() { runDone <- sh.Run(ctx, rt) }()

		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for fairness reduction scenario")
		}
		cancel()
		require.NoError(t, <-runDone)

		mu.Lock()
		require.Equal(t, 1, acquireCnt)
		require.Equal(t, []string{"fair-0", "fair-1", "fair-2"}, dispatched)
		require.Len(t, unclaimReqs, 1)
		require.Zero(t, unclaimReqs[0].ParkWakeAtMS, "FairnessReduction with non-exhausted LimitingConstraints must NOT park the pointer")
		require.Len(t, unclaimReqs[0].Items, 3)
		mu.Unlock()

		cur, _, violations := sem.stats()
		require.Zero(t, violations)
		require.Zero(t, cur)
	})

	t.Run("single_lease_mock_omitting_idempotency_key_grants_item_0", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const batchN = 3
		now := time.Date(2026, 12, 16, 12, 50, 0, 0, time.UTC)
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()

		var ptr stqueue.PointerKey
		claimed := make([]stqueue.ClaimedItem, batchN)
		for i := range batchN {
			p, ci := makeFakeClaimedItem(t, acctID, envID, fnID, fmt.Sprintf("empty-key-%d", i), uint64(6000+i+1), now)
			ptr = p
			claimed[i] = ci
		}

		var (
			servedOnce  atomic.Bool
			mu          sync.Mutex
			amounts     []int
			releaseCnt  atomic.Int32
			unclaimCnt  atomic.Int32
			dispatched  []queue.ProcessItem
			allDone     = make(chan struct{})
		)

		cm := &funcCapacityManager{
			acquireFn: func(_ context.Context, req *constraintapi.CapacityAcquireRequest) (*constraintapi.CapacityAcquireResponse, errs.InternalError) {
				mu.Lock()
				amounts = append(amounts, req.Amount)
				mu.Unlock()
				lid := ulid.MustNew(ulid.Timestamp(req.CurrentTime.Add(req.Duration)), rand.Reader)
				// Single-lease mock that omits CapacityLease.IdempotencyKey.
				return &constraintapi.CapacityAcquireResponse{
					Leases: []constraintapi.CapacityLease{{LeaseID: lid, IdempotencyKey: ""}},
				}, nil
			},
			releaseFn: func(_ context.Context, _ *constraintapi.CapacityReleaseRequest) (*constraintapi.CapacityReleaseResponse, errs.InternalError) {
				releaseCnt.Add(1)
				return &constraintapi.CapacityReleaseResponse{}, nil
			},
		}

		cli := &fakeNodeClusterQueueClient{
			fakeClusterQueueClient: fakeClusterQueueClient{
				unclaimAndParkFn: func(_ context.Context, _ stqueue.UnclaimAndParkReq) error {
					unclaimCnt.Add(1)
					return nil
				},
			},
			primaryNodesFn: func() []string { return []string{"node-1"} },
			claimWorkNodeFn: func(cctx context.Context, _ ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
				if servedOnce.CompareAndSwap(false, true) {
					return ssqueue.ClaimWorkNodeResp{
						ShardID:           1,
						PrimaryShardCount: 1,
						ClaimWorkResp:     ssqueue.ClaimWorkResp{Pointer: ptr, Items: claimed},
					}, nil
				}
				<-cctx.Done()
				return ssqueue.ClaimWorkNodeResp{}, cctx.Err()
			},
		}

		clk := sim.NewSimClock(now)
		sh, err := ssqueue.NewCluster(cli, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk), ssqueue.WithClaimBatchSize(batchN))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		qp := makeTestProcessor(t, sh,
			queue.WithCapacityManager(cm),
			queue.WithPartitionConstraintConfigGetter(func(context.Context, queue.PartitionIdentifier) queue.PartitionConstraintConfig {
				return queue.PartitionConstraintConfig{
					FunctionVersion: 1,
					Concurrency: queue.PartitionConcurrency{
						AccountConcurrency:  100,
						FunctionConcurrency: 100,
					},
				}
			}),
		)

		sem := newAuditingSemaphore(batchN)
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: sem,
			Leaser:          qp.(queue.QueueItemLeaser),
			Dispatch: func(_ context.Context, pi queue.ProcessItem) (queue.DispatchedItem, error) {
				defer sem.Release(1)
				mu.Lock()
				dispatched = append(dispatched, pi)
				done := len(dispatched) == batchN
				mu.Unlock()
				if done {
					close(allDone)
				}
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		runDone := make(chan error, 1)
		go func() { runDone <- sh.Run(ctx, rt) }()

		select {
		case <-allDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for single-lease mock items")
		}
		cancel()
		require.NoError(t, <-runDone)

		mu.Lock()
		require.Equal(t, []int{3, 1, 1}, amounts, "batch attempt grants item 0 then falls back to per-item checks for remaining items")
		require.Len(t, dispatched, batchN)
		for i, pi := range dispatched {
			require.Equal(t, fmt.Sprintf("empty-key-%d", i), pi.I.ID)
			require.NotNil(t, pi.CapacityLease)
		}
		mu.Unlock()
		require.Zero(t, releaseCnt.Load(), "item 0 lease must not be dropped/released")
		require.Zero(t, unclaimCnt.Load(), "no items should be unclaimed/parked")

		cur, _, violations := sem.stats()
		require.Zero(t, violations)
		require.Zero(t, cur)
	})
}

type funcCapacityManager struct {
	acquireFn func(ctx context.Context, req *constraintapi.CapacityAcquireRequest) (*constraintapi.CapacityAcquireResponse, errs.InternalError)
	releaseFn func(ctx context.Context, req *constraintapi.CapacityReleaseRequest) (*constraintapi.CapacityReleaseResponse, errs.InternalError)
}

func (m *funcCapacityManager) Check(context.Context, *constraintapi.CapacityCheckRequest) (*constraintapi.CapacityCheckResponse, errs.UserError, errs.InternalError) {
	return &constraintapi.CapacityCheckResponse{}, nil, nil
}

func (m *funcCapacityManager) Acquire(ctx context.Context, req *constraintapi.CapacityAcquireRequest) (*constraintapi.CapacityAcquireResponse, errs.InternalError) {
	return m.acquireFn(ctx, req)
}

func (m *funcCapacityManager) ExtendLease(_ context.Context, req *constraintapi.CapacityExtendLeaseRequest) (*constraintapi.CapacityExtendLeaseResponse, errs.InternalError) {
	lid := ulid.MustNew(ulid.Timestamp(time.Now().Add(req.Duration)), rand.Reader)
	return &constraintapi.CapacityExtendLeaseResponse{LeaseID: &lid}, nil
}

func (m *funcCapacityManager) Release(ctx context.Context, req *constraintapi.CapacityReleaseRequest) (*constraintapi.CapacityReleaseResponse, errs.InternalError) {
	if m.releaseFn != nil {
		return m.releaseFn(ctx, req)
	}
	return &constraintapi.CapacityReleaseResponse{}, nil
}

// scriptedMigKV wraps a KVBackend to inject deterministic migration lock
// responses/errors while counting every Get call.
type scriptedMigKV struct {
	ssqueue.KVBackend

	mu      sync.Mutex
	gets    int
	handler func(callNum int, key string) (ssqueue.KVEntry, bool, error)
}

func (k *scriptedMigKV) Get(ctx context.Context, key string) (ssqueue.KVEntry, bool, error) {
	k.mu.Lock()
	k.gets++
	n := k.gets
	h := k.handler
	k.mu.Unlock()
	if h != nil {
		return h(n, key)
	}
	return k.KVBackend.Get(ctx, key)
}

func (k *scriptedMigKV) getCount() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.gets
}

func TestScannerMigLockCache(t *testing.T) {
	t.Run("10_batches_within_250ms_single_kv_call_and_requery_after_250ms", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		t0 := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
		clk := sim.NewSimClock(t0)
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()

		batchCh := make(chan ssqueue.ClaimWorkNodeResp, 1)
		dispatchedCh := make(chan string, 16)

		cli := &fakeNodeClusterQueueClient{
			primaryNodesFn: func() []string { return []string{"node-1"} },
			claimWorkNodeFn: func(cctx context.Context, _ ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
				select {
				case b := <-batchCh:
					return b, nil
				case <-cctx.Done():
					return ssqueue.ClaimWorkNodeResp{}, cctx.Err()
				}
			},
		}

		kv := newCountingKV(ssqueue.NewMemKV(clk))
		sh, err := ssqueue.NewCluster(
			cli,
			kv,
			ssqueue.WithClock(clk),
			ssqueue.WithNodeProcessConcurrency(1), // synchronous for deterministic SimClock stepping
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		rt := queue.QueueScannerRuntime{
			Dispatch: func(_ context.Context, pi queue.ProcessItem) (queue.DispatchedItem, error) {
				dispatchedCh <- pi.I.ID
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		runDone := make(chan error, 1)
		go func() { runDone <- sh.Run(ctx, rt) }()

		sendBatch := func(id string, tok uint64) {
			ptr, ci := makeFakeClaimedItem(t, acctID, envID, fnID, id, tok, clk.Now())
			batchCh <- ssqueue.ClaimWorkNodeResp{
				ShardID:           1,
				PrimaryShardCount: 1,
				ClaimWorkResp:     ssqueue.ClaimWorkResp{Pointer: ptr, Items: []stqueue.ClaimedItem{ci}},
			}
			select {
			case got := <-dispatchedCh:
				require.Equal(t, id, got)
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for %s", id)
			}
		}

		// 10 consecutive batches within 250ms must make only 1 KV lookup.
		for i := range 10 {
			sendBatch(fmt.Sprintf("mig-hit-%d", i), uint64(100+i))
		}
		totalGets, _ := kv.countPrefix("mig:lock:")
		require.Equal(t, 1, totalGets, "10 batches within 250ms must hit migrationLockCache and make only 1 KV call")

		// Still cached at +249ms.
		clk.Advance(249 * time.Millisecond)
		sendBatch("mig-hit-249ms", 200)
		totalGets, _ = kv.countPrefix("mig:lock:")
		require.Equal(t, 1, totalGets, "entry must remain cached at 249ms")

		// Expires at +250ms and re-queries KV.
		clk.Advance(1 * time.Millisecond)
		sendBatch("mig-miss-250ms", 201)
		totalGets, _ = kv.countPrefix("mig:lock:")
		require.Equal(t, 2, totalGets, "entry must expire and re-query KV after 250ms")

		cancel()
		require.NoError(t, <-runDone)
	})

	t.Run("never_caches_errors_and_requeries_expired_lock_until", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		t0 := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
		clk := sim.NewSimClock(t0)
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()

		lockUntil := t0.Add(100 * time.Millisecond)
		lockULID := ulid.MustNew(uint64(lockUntil.UnixMilli()), nil)

		kv := &scriptedMigKV{
			KVBackend: ssqueue.NewMemKV(clk),
			handler: func(callNum int, _ string) (ssqueue.KVEntry, bool, error) {
				switch callNum {
				case 1, 2:
					return ssqueue.KVEntry{}, false, errors.New("transient kv outage")
				case 3:
					return ssqueue.KVEntry{Value: []byte(lockULID.String())}, true, nil
				default:
					return ssqueue.KVEntry{}, false, nil
				}
			},
		}

		batchCh := make(chan ssqueue.ClaimWorkNodeResp, 1)
		unclaimCh := make(chan stqueue.UnclaimAndParkReq, 8)
		dispatchedCh := make(chan string, 8)

		cli := &fakeNodeClusterQueueClient{
			fakeClusterQueueClient: fakeClusterQueueClient{
				unclaimAndParkFn: func(_ context.Context, req stqueue.UnclaimAndParkReq) error {
					unclaimCh <- req
					return nil
				},
			},
			primaryNodesFn: func() []string { return []string{"node-1"} },
			claimWorkNodeFn: func(cctx context.Context, _ ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
				select {
				case b := <-batchCh:
					return b, nil
				case <-cctx.Done():
					return ssqueue.ClaimWorkNodeResp{}, cctx.Err()
				}
			},
		}

		sh, err := ssqueue.NewCluster(
			cli,
			kv,
			ssqueue.WithClock(clk),
			ssqueue.WithNodeProcessConcurrency(1),
			ssqueue.WithMigrationLockCacheTTL(250*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		rt := queue.QueueScannerRuntime{
			Dispatch: func(_ context.Context, pi queue.ProcessItem) (queue.DispatchedItem, error) {
				dispatchedCh <- pi.I.ID
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		runDone := make(chan error, 1)
		go func() { runDone <- sh.Run(ctx, rt) }()

		push := func(id string, tok uint64) {
			ptr, ci := makeFakeClaimedItem(t, acctID, envID, fnID, id, tok, clk.Now())
			batchCh <- ssqueue.ClaimWorkNodeResp{
				ShardID:           1,
				PrimaryShardCount: 1,
				ClaimWorkResp:     ssqueue.ClaimWorkResp{Pointer: ptr, Items: []stqueue.ClaimedItem{ci}},
			}
		}

		// Batch 1 & 2: KV errors must fail-closed and NEVER be cached.
		push("err-1", 1)
		<-unclaimCh
		require.Equal(t, 1, kv.getCount())

		push("err-2", 2)
		<-unclaimCh
		require.Equal(t, 2, kv.getCount(), "KV error must never be cached")

		// Batch 3: KV returns lockUntil = T0 + 100ms -> parked and cached.
		push("locked-1", 3)
		req := <-unclaimCh
		require.Equal(t, lockUntil.UnixMilli(), req.ParkWakeAtMS)
		require.Equal(t, 3, kv.getCount())

		// Batch 4 at T0 + 50ms: cache hit (still locked, no new KV call).
		clk.Advance(50 * time.Millisecond)
		push("locked-2-cached", 4)
		req = <-unclaimCh
		require.Equal(t, lockUntil.UnixMilli(), req.ParkWakeAtMS)
		require.Equal(t, 3, kv.getCount(), "active lockUntil should be served from cache")

		// Batch 5 at T0 + 100ms: lockUntil has expired (!lockUntil.After(now)),
		// even though 250ms cache TTL has not elapsed -> MUST re-query KV!
		clk.Advance(50 * time.Millisecond)
		push("unlocked-after-lock-expiry", 5)
		select {
		case got := <-dispatchedCh:
			require.Equal(t, "unlocked-after-lock-expiry", got)
		case <-time.After(3 * time.Second):
			t.Fatal("expected item to dispatch after cached lockUntil expired")
		}
		require.Equal(t, 4, kv.getCount(), "expired lockUntil must be treated as cache miss and re-query KV")

		cancel()
		require.NoError(t, <-runDone)
	})

	t.Run("ttl_zero_disables_cross_batch_caching", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		t0 := time.Date(2026, 12, 16, 16, 0, 0, 0, time.UTC)
		clk := sim.NewSimClock(t0)
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()

		batchCh := make(chan ssqueue.ClaimWorkNodeResp, 1)
		dispatchedCh := make(chan string, 8)

		cli := &fakeNodeClusterQueueClient{
			primaryNodesFn: func() []string { return []string{"node-1"} },
			claimWorkNodeFn: func(cctx context.Context, _ ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
				select {
				case b := <-batchCh:
					return b, nil
				case <-cctx.Done():
					return ssqueue.ClaimWorkNodeResp{}, cctx.Err()
				}
			},
		}

		kv := newCountingKV(ssqueue.NewMemKV(clk))
		sh, err := ssqueue.NewCluster(
			cli,
			kv,
			ssqueue.WithClock(clk),
			ssqueue.WithNodeProcessConcurrency(1),
			ssqueue.WithMigrationLockCacheTTL(0),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		rt := queue.QueueScannerRuntime{
			Dispatch: func(_ context.Context, pi queue.ProcessItem) (queue.DispatchedItem, error) {
				dispatchedCh <- pi.I.ID
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		runDone := make(chan error, 1)
		go func() { runDone <- sh.Run(ctx, rt) }()

		const numBatches = 5
		for i := range numBatches {
			ptr, ci := makeFakeClaimedItem(t, acctID, envID, fnID, fmt.Sprintf("nocache-%d", i), uint64(300+i), clk.Now())
			batchCh <- ssqueue.ClaimWorkNodeResp{
				ShardID:           1,
				PrimaryShardCount: 1,
				ClaimWorkResp:     ssqueue.ClaimWorkResp{Pointer: ptr, Items: []stqueue.ClaimedItem{ci}},
			}
			select {
			case got := <-dispatchedCh:
				require.Equal(t, fmt.Sprintf("nocache-%d", i), got)
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for nocache-%d", i)
			}
		}

		totalGets, _ := kv.countPrefix("mig:lock:")
		require.Equal(t, numBatches, totalGets, "WithMigrationLockCacheTTL(0) must disable cross-batch caching")

		cancel()
		require.NoError(t, <-runDone)
	})

	t.Run("stale_out_of_order_kv_response_does_not_overwrite_newer_entry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		t0 := time.Date(2026, 12, 16, 17, 0, 0, 0, time.UTC)
		clk := sim.NewSimClock(t0)
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()

		lockUntil := t0.Add(200 * time.Millisecond)
		lockULID := ulid.MustNew(uint64(lockUntil.UnixMilli()), nil)

		call1Entered := make(chan struct{})
		releaseCall1 := make(chan struct{})

		kv := &scriptedMigKV{
			KVBackend: ssqueue.NewMemKV(clk),
			handler: func(callNum int, _ string) (ssqueue.KVEntry, bool, error) {
				switch callNum {
				case 1:
					// Slower earlier RPC started at t0 returning unlocked.
					close(call1Entered)
					<-releaseCall1
					return ssqueue.KVEntry{}, false, nil
				case 2:
					// Newer RPC started at t0+10ms returning locked until t0+200ms.
					return ssqueue.KVEntry{Value: []byte(lockULID.String())}, true, nil
				default:
					return ssqueue.KVEntry{}, false, nil
				}
			},
		}

		batchCh := make(chan ssqueue.ClaimWorkNodeResp, 2)
		unclaimCh := make(chan stqueue.UnclaimAndParkReq, 4)
		dispatchedCh := make(chan string, 4)

		cli := &fakeNodeClusterQueueClient{
			fakeClusterQueueClient: fakeClusterQueueClient{
				unclaimAndParkFn: func(_ context.Context, req stqueue.UnclaimAndParkReq) error {
					unclaimCh <- req
					return nil
				},
			},
			primaryNodesFn: func() []string { return []string{"node-1"} },
			claimWorkNodeFn: func(cctx context.Context, _ ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
				select {
				case b := <-batchCh:
					return b, nil
				case <-cctx.Done():
					return ssqueue.ClaimWorkNodeResp{}, cctx.Err()
				}
			},
		}

		sh, err := ssqueue.NewCluster(
			cli,
			kv,
			ssqueue.WithClock(clk),
			ssqueue.WithNodeProcessConcurrency(2),
			ssqueue.WithMigrationLockCacheTTL(250*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		rt := queue.QueueScannerRuntime{
			Dispatch: func(_ context.Context, pi queue.ProcessItem) (queue.DispatchedItem, error) {
				dispatchedCh <- pi.I.ID
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		runDone := make(chan error, 1)
		go func() { runDone <- sh.Run(ctx, rt) }()

		push := func(id string, tok uint64) {
			ptr, ci := makeFakeClaimedItem(t, acctID, envID, fnID, id, tok, clk.Now())
			batchCh <- ssqueue.ClaimWorkNodeResp{
				ShardID:           1,
				PrimaryShardCount: 1,
				ClaimWorkResp:     ssqueue.ClaimWorkResp{Pointer: ptr, Items: []stqueue.ClaimedItem{ci}},
			}
		}

		// 1. Start slow batch 1 at t0; wait until it enters KV Get.
		push("slow-unlocked", 1)
		select {
		case <-call1Entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for call 1 to enter KV Get")
		}

		// 2. Advance clock to t0+10ms and run batch 2, which completes first
		//    and populates the cache with lockUntil (fetchedAt = t0+10ms).
		clk.Advance(10 * time.Millisecond)
		push("fresh-locked", 2)
		select {
		case req := <-unclaimCh:
			require.Equal(t, lockUntil.UnixMilli(), req.ParkWakeAtMS)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for batch 2 locked unclaim")
		}
		require.Equal(t, 2, kv.getCount())

		// 3. Let slow batch 1 finish its older (t0) unlocked response. Its stale
		//    set(fetchedAt=t0) MUST NOT overwrite batch 2's newer (t0+10ms) lock.
		close(releaseCall1)
		select {
		case got := <-dispatchedCh:
			require.Equal(t, "slow-unlocked", got)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for batch 1 dispatch")
		}

		// 4. Send batch 3 at t0+20ms: must hit cache and observe the newer lock
		//    (no 3rd KV call, and parked until lockUntil!).
		clk.Advance(10 * time.Millisecond)
		push("verify-cached-lock", 3)
		select {
		case req := <-unclaimCh:
			require.Equal(t, lockUntil.UnixMilli(), req.ParkWakeAtMS)
		case got := <-dispatchedCh:
			t.Fatalf("batch 3 dispatched (%s): stale earlier KV response overwrote newer lock entry!", got)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for batch 3 cached lock")
		}
		require.Equal(t, 2, kv.getCount(), "batch 3 must hit the newer cached lock entry without re-querying KV")

		cancel()
		require.NoError(t, <-runDone)
	})
}
