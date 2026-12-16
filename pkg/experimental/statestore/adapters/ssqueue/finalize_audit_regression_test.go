package ssqueue_test

import (
	"context"
	"crypto/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/util"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// localBackendSpyClient wraps a real *ssqueue.LocalBackend with optional
// hooks for ConfirmLease, GetItem, InspectItem, MutateItemByID, and UnclaimAndPark.
type localBackendSpyClient struct {
	ssqueue.QueueClient

	confirmLeaseFn      func(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error)
	confirmLeaseBatchFn func(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error)
	getItemFn        func(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error)
	inspectItemFn    func(ctx context.Context, req stqueue.InspectItemReq) (stqueue.ItemInspection, error)
	mutateItemByIDFn func(ctx context.Context, req stqueue.MutateItemByIDReq) error
	unclaimAndParkFn func(ctx context.Context, req stqueue.UnclaimAndParkReq) error
}

func (c *localBackendSpyClient) ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
	if c.confirmLeaseFn != nil {
		return c.confirmLeaseFn(ctx, req)
	}
	return c.QueueClient.ConfirmLease(ctx, req)
}

func (c *localBackendSpyClient) ConfirmLeaseBatch(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
	if c.confirmLeaseBatchFn != nil {
		return c.confirmLeaseBatchFn(ctx, req)
	}
	if c.confirmLeaseFn != nil {
		res := make([]stqueue.ConfirmLeaseItemResult, len(req.Items))
		for i, item := range req.Items {
			exp, err := c.confirmLeaseFn(ctx, item)
			res[i] = stqueue.ConfirmLeaseItemResult{LeaseExpiresAtMS: exp, Err: err}
		}
		return stqueue.ConfirmLeaseBatchResp{Results: res}, nil
	}
	return c.QueueClient.ConfirmLeaseBatch(ctx, req)
}

func (c *localBackendSpyClient) GetItem(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
	if c.getItemFn != nil {
		return c.getItemFn(ctx, req)
	}
	return c.QueueClient.GetItem(ctx, req)
}

func (c *localBackendSpyClient) InspectItem(ctx context.Context, req stqueue.InspectItemReq) (stqueue.ItemInspection, error) {
	if c.inspectItemFn != nil {
		return c.inspectItemFn(ctx, req)
	}
	return c.QueueClient.InspectItem(ctx, req)
}

func (c *localBackendSpyClient) MutateItemByID(ctx context.Context, req stqueue.MutateItemByIDReq) error {
	if c.mutateItemByIDFn != nil {
		return c.mutateItemByIDFn(ctx, req)
	}
	return c.QueueClient.MutateItemByID(ctx, req)
}

func (c *localBackendSpyClient) UnclaimAndPark(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
	if c.unclaimAndParkFn != nil {
		return c.unclaimAndParkFn(ctx, req)
	}
	return c.QueueClient.UnclaimAndPark(ctx, req)
}

// TestSSQueueFinalize_ConfirmLeaseAmbiguityLocalBackend exercises an ambiguous
// ConfirmLease end-to-end against a real LocalBackend wrapped with fault injection on ConfirmLease/GetItem.
func TestSSQueueFinalize_ConfirmLeaseAmbiguityLocalBackend(t *testing.T) {
	makeStartWithManualSem := func(acctID, envID, appID, fnID uuid.UUID, runID ulid.ULID, jobID string) queue.QueueItem {
		it := makeItem(acctID, envID, fnID, runID, jobID, queue.KindStart)
		it.Identifier.AppID = appID
		it.Semaphores = []constraintapi.Semaphore{
			{
				ID:      constraintapi.SemaphoreIDFn(fnID),
				Weight:  1,
				Release: constraintapi.SemaphoreReleaseManual,
			},
		}
		return queue.QueueItem{
			ID:          jobID,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        it,
		}
	}

	t.Run("case_A_commit_then_transport_error_recovers_and_dispatches", func(t *testing.T) {
		ctx := context.Background()
		acctID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
		runID := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)

		lb, err := ssqueue.NewLocalBackend(ctx, "",
			ssqueue.WithClaimBatchSize(4),
			ssqueue.WithClaimPollTimeout(50*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		var (
			injectedOnce atomic.Bool
			unclaimCalls atomic.Int32
		)
		spy := &localBackendSpyClient{
			QueueClient: lb,
			confirmLeaseFn: func(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
				exp, cErr := lb.ConfirmLease(ctx, req)
				if cErr == nil && injectedOnce.CompareAndSwap(false, true) {
					// simulate commit on backend followed by transport timeout on reply.
					return 0, context.DeadlineExceeded
				}
				return exp, cErr
			},
			unclaimAndParkFn: func(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
				unclaimCalls.Add(1)
				return lb.UnclaimAndPark(ctx, req)
			},
		}

		sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(sys.NewRealClock()),
			ssqueue.WithClaimBatchSize(4),
			ssqueue.WithClaimPollTimeout(50*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		cm := newManualSemaphorePool(1, 50*time.Millisecond)
		qp := makeTestProcessor(t, sh,
			queue.WithCapacityManager(cm),
			queue.WithPartitionConstraintConfigGetter(func(context.Context, queue.PartitionIdentifier) queue.PartitionConstraintConfig {
				return queue.PartitionConstraintConfig{}
			}),
		)

		startQI := makeStartWithManualSem(acctID, envID, appID, fnID, runID, "p01-case-a")
		_, err = sh.EnqueueItem(ctx, startQI, time.Now().Add(-50*time.Millisecond), queue.EnqueueOpts{FinalizeOnEmpty: true})
		require.NoError(t, err)

		scanCtx, scanCancel := context.WithCancel(ctx)
		defer scanCancel()
		sem := util.NewTrackingSemaphore(4)

		var (
			startDispatched atomic.Int32
			finalizeCh      = make(chan queue.QueueItem, 1)
			workerErr       atomic.Value
		)
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: sem,
			Leaser:          qp.(queue.QueueItemLeaser),
			Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
				defer sem.Release(1)
				var zero queue.DispatchedItem
				qi := item.I
				switch qi.Data.Kind {
				case queue.KindStart:
					startDispatched.Add(1)
					if item.CapacityLease == nil || cm.InUse() != 1 || len(cm.ReleaseCalls()) != 0 {
						workerErr.Store(context.Canceled)
						return zero, nil
					}
					if err := sh.Dequeue(ctx, qi, queue.DequeueMatchItemLease()); err != nil {
						workerErr.Store(err)
					}
				case queue.KindFinalize:
					cm.ReleaseManual(qi.Data.Identifier.RunID)
					if err := sh.Dequeue(ctx, qi, queue.DequeueMatchItemLease()); err != nil {
						workerErr.Store(err)
						return zero, nil
					}
					select {
					case finalizeCh <- qi:
					default:
					}
				}
				return zero, nil
			},
		}

		scanDone := make(chan error, 1)
		go func() { scanDone <- sh.Run(scanCtx, rt) }()

		select {
		case fQI := <-finalizeCh:
			require.Equal(t, queue.KindFinalize, fQI.Data.Kind)
			require.Equal(t, runID, fQI.Data.Identifier.RunID)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for recovered Start + KindFinalize (startDispatched=%d err=%v)",
				startDispatched.Load(), workerErr.Load())
		}

		scanCancel()
		require.NoError(t, <-scanDone)
		require.Nil(t, workerErr.Load())
		require.Equal(t, int32(1), startDispatched.Load())
		require.Zero(t, unclaimCalls.Load(), "recovered Start must not be unclaimed")
		require.Empty(t, cm.ReleaseCalls(), "capLease must not be prematurely released on recovered ConfirmLease")
		require.Zero(t, cm.InUse(), "KindFinalize must release manual semaphore")

		stEnd, err := sh.InspectTrackedRun(ctx, scope, runID)
		require.ErrorIs(t, err, stqueue.ErrRunNotTracked)
		require.False(t, stEnd.Tracked)
	})

	t.Run("case_B_failed_confirm_and_getitem_aborts_and_force_releases_manual_semaphore", func(t *testing.T) {
		ctx := context.Background()
		acctID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		runID := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)

		lb, err := ssqueue.NewLocalBackend(ctx, "",
			ssqueue.WithClaimBatchSize(4),
			ssqueue.WithClaimPollTimeout(50*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		unclaimedCh := make(chan struct{})
		var unclaimedOnce sync.Once
		var confirmCalls atomic.Int32
		var getItemCalls atomic.Int32

		spy := &localBackendSpyClient{
			QueueClient: lb,
			confirmLeaseFn: func(context.Context, stqueue.ConfirmLeaseReq) (int64, error) {
				confirmCalls.Add(1)
				// fail BEFORE committing on backend.
				return 0, context.DeadlineExceeded
			},
			getItemFn: func(context.Context, stqueue.GetItemReq) (stqueue.StoredItem, error) {
				getItemCalls.Add(1)
				return stqueue.StoredItem{}, context.DeadlineExceeded
			},
			unclaimAndParkFn: func(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
				err := lb.UnclaimAndPark(ctx, req)
				unclaimedOnce.Do(func() { close(unclaimedCh) })
				return err
			},
		}

		sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(sys.NewRealClock()),
			ssqueue.WithClaimBatchSize(4),
			ssqueue.WithClaimPollTimeout(50*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		cm := newManualSemaphorePool(1, 50*time.Millisecond)
		qp := makeTestProcessor(t, sh,
			queue.WithCapacityManager(cm),
			queue.WithPartitionConstraintConfigGetter(func(context.Context, queue.PartitionIdentifier) queue.PartitionConstraintConfig {
				return queue.PartitionConstraintConfig{}
			}),
		)

		startQI := makeStartWithManualSem(acctID, envID, appID, fnID, runID, "p01-case-b")
		_, err = sh.EnqueueItem(ctx, startQI, time.Now().Add(-50*time.Millisecond), queue.EnqueueOpts{FinalizeOnEmpty: true})
		require.NoError(t, err)

		scanCtx, scanCancel := context.WithCancel(ctx)
		defer scanCancel()
		var dispatched atomic.Int32
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: util.NewTrackingSemaphore(4),
			Leaser:          qp.(queue.QueueItemLeaser),
			Dispatch: func(context.Context, queue.ProcessItem) (queue.DispatchedItem, error) {
				dispatched.Add(1)
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		scanDone := make(chan error, 1)
		go func() { scanDone <- sh.Run(scanCtx, rt) }()

		select {
		case <-unclaimedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ConfirmLease abort + unclaim")
		}
		scanCancel()
		require.NoError(t, <-scanDone)

		require.Zero(t, dispatched.Load(), "aborted ConfirmLease must NOT dispatch")
		require.GreaterOrEqual(t, confirmCalls.Load(), int32(1))
		require.GreaterOrEqual(t, getItemCalls.Load(), int32(1))

		rels := cm.ReleaseCalls()
		require.NotEmpty(t, rels)
		for _, r := range rels {
			require.True(t, r.ForceReleaseSemaphores, "abort without dispatch must force-release manual semaphores")
		}
		require.Zero(t, cm.InUse(), "manual semaphore usage must return to 0")
	})
}

// TestSSQueueFinalize_PartitionRequeueDoesNotParkFinalizePointer verifies that
// PartitionRequeue parks normal function buckets while skipping FinalizePointer.
func TestSSQueueFinalize_PartitionRequeueDoesNotParkFinalizePointer(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 7, 2, 0, 0, 0, time.UTC))

	shard, err := ssqueue.NewEmbedded("", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	acctID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	runID := ulid.MustNew(ulid.Timestamp(clk.Now()), rand.Reader)

	startData := makeItem(acctID, envID, fnID, runID, "pr-start", queue.KindStart)
	startData.Identifier.AppID = appID
	startQI, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "pr-start",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        startData,
	}, clk.Now(), queue.EnqueueOpts{FinalizeOnEmpty: true})
	require.NoError(t, err)

	lid, err := shard.Lease(ctx, startQI, 10*time.Second, clk.Now())
	require.NoError(t, err)
	startQI.LeaseID = lid
	require.NoError(t, shard.Dequeue(ctx, startQI, queue.DequeueMatchItemLease()))

	// Enqueue a normal job on the same function so both a normal pointer and
	// FinalizePointer exist under fnID.
	normalData := makeItem(acctID, envID, fnID, ulid.Make(), "pr-normal", queue.KindEdge)
	normalData.Identifier.AppID = appID
	normalQI, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "pr-normal",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        normalData,
	}, clk.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)

	part := &queue.QueuePartition{
		ID:         fnID.String(),
		AccountID:  acctID,
		EnvID:      &envID,
		FunctionID: &fnID,
	}
	require.NoError(t, shard.PartitionRequeue(ctx, part, clk.Now().Add(time.Minute), true))

	normalPtr, _ := ssqueue.PointerKeyForItem(normalQI)
	normalBucket, err := shard.InspectBucket(ctx, ssqueue.InspectBucketReq{Pointer: &normalPtr})
	require.NoError(t, err)
	require.True(t, normalBucket.Found)
	require.True(t, normalBucket.Bucket.Parked, "normal bucket must be parked by PartitionRequeue")

	finPtr := stqueue.FinalizePointer(normalPtr.Scope)
	finBucket, err := shard.InspectBucket(ctx, ssqueue.InspectBucketReq{Pointer: &finPtr})
	require.NoError(t, err)
	require.True(t, finBucket.Found)
	require.False(t, finBucket.Bucket.Parked, "FinalizePointer must NEVER be parked by PartitionRequeue")
	require.Zero(t, finBucket.Bucket.ParkWakeAtMS)
}

// TestSSQueueFinalize_ScannerFilterMismatchDoesNotParkFinalizePointer verifies that
// when a worker's AllowQueues/DenyQueues rejects a finalize item, Scanner unclaims
// without parking FinalizePointer (ParkWakeAtMS == 0).
func TestSSQueueFinalize_ScannerFilterMismatchDoesNotParkFinalizePointer(t *testing.T) {
	ctx := context.Background()
	acctID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	runID := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClaimBatchSize(4),
		ssqueue.WithClaimPollTimeout(50*time.Millisecond),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	var (
		mu             sync.Mutex
		unclaimReqs    []stqueue.UnclaimAndParkReq
		unclaimFirstCh = make(chan struct{})
		unclaimOnce    sync.Once
	)
	spy := &localBackendSpyClient{
		QueueClient: lb,
		unclaimAndParkFn: func(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
			mu.Lock()
			unclaimReqs = append(unclaimReqs, req)
			mu.Unlock()
			unclaimOnce.Do(func() { close(unclaimFirstCh) })
			return lb.UnclaimAndPark(ctx, req)
		},
	}

	// deny this function's partition on the scanner shard.
	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(sys.NewRealClock()),
		ssqueue.WithClaimBatchSize(4),
		ssqueue.WithClaimPollTimeout(50*time.Millisecond),
		ssqueue.WithQueueOptions(queue.WithDenyQueueNames(fnID.String())),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	startData := makeItem(acctID, envID, fnID, runID, "deny-start", queue.KindStart)
	startData.Identifier.AppID = appID
	startQI, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          "deny-start",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        startData,
	}, time.Now().Add(-50*time.Millisecond), queue.EnqueueOpts{FinalizeOnEmpty: true})
	require.NoError(t, err)

	lid, err := sh.Lease(ctx, startQI, 10*time.Second, time.Now())
	require.NoError(t, err)
	startQI.LeaseID = lid
	require.NoError(t, sh.Dequeue(ctx, startQI, queue.DequeueMatchItemLease()))

	scanCtx, scanCancel := context.WithCancel(ctx)
	defer scanCancel()
	rt := queue.QueueScannerRuntime{
		WorkerSemaphore: util.NewTrackingSemaphore(4),
		Dispatch: func(context.Context, queue.ProcessItem) (queue.DispatchedItem, error) {
			var zero queue.DispatchedItem
			return zero, nil
		},
	}

	scanDone := make(chan error, 1)
	go func() { scanDone <- sh.Run(scanCtx, rt) }()

	select {
	case <-unclaimFirstCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for filtered KindFinalize unclaim")
	}
	scanCancel()
	require.NoError(t, <-scanDone)

	mu.Lock()
	reqsCopy := append([]stqueue.UnclaimAndParkReq(nil), unclaimReqs...)
	mu.Unlock()
	require.NotEmpty(t, reqsCopy)
	for _, r := range reqsCopy {
		require.True(t, stqueue.IsFinalizePointer(r.Pointer))
		require.Zero(t, r.ParkWakeAtMS, "FinalizePointer must not be parked on AllowQueues/DenyQueues mismatch")
		require.Zero(t, r.ParkTTLMS)
	}
}

// TestSSQueueFinalize_SynthesizeFinalizeItemZeroAtMS verifies that
// synthesizeFinalizeItem leaves EnqueuedAt and At zero (not 1970-01-01) when AtMS <= 0.
func TestSSQueueFinalize_SynthesizeFinalizeItemZeroAtMS(t *testing.T) {
	acctID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	runID := ulid.Make()
	ptr := stqueue.FinalizePointer(stqueue.ScopePath{
		L1: acctID,
		L2: envID,
		L3: appID,
		L4: fnID,
	})

	for _, atMS := range []int64{0, -1000} {
		qi, err := ssqueue.DecodeStoredItem(stqueue.StoredItem{
			Pointer: ptr,
			GroupID: [16]byte(runID),
			Flags:   stqueue.ItemFlagFinalize,
			AtMS:    atMS,
		})
		require.NoError(t, err)
		require.Equal(t, queue.KindFinalize, qi.Data.Kind)
		require.Zero(t, qi.AtMS)
		require.Zero(t, qi.WallTimeMS)
		require.Zero(t, qi.EnqueuedAt)
		require.True(t, qi.Data.At.IsZero(), "At must stay zero when atMS=%d, got %v", atMS, qi.Data.At)
		require.True(t, qi.Data.EnqueuedAt.IsZero(), "EnqueuedAt must stay zero when atMS=%d, got %v", atMS, qi.Data.EnqueuedAt)

		claimed, err := ssqueue.DecodeClaimedItem(stqueue.ClaimedItem{
			Pointer:          ptr,
			GroupID:          [16]byte(runID),
			Flags:            stqueue.ItemFlagFinalize,
			AtMS:             atMS,
			LeaseToken:       42,
			LeaseExpiresAtMS: 1700000005000,
		})
		require.NoError(t, err)
		require.Zero(t, claimed.AtMS)
		require.True(t, claimed.Data.At.IsZero())
		require.True(t, claimed.Data.EnqueuedAt.IsZero())
	}

	const positiveAtMS int64 = 1700000000000
	qiPos, err := ssqueue.DecodeStoredItem(stqueue.StoredItem{
		Pointer: ptr,
		GroupID: [16]byte(runID),
		Flags:   stqueue.ItemFlagFinalize,
		AtMS:    positiveAtMS,
	})
	require.NoError(t, err)
	require.Equal(t, positiveAtMS, qiPos.AtMS)
	require.Equal(t, positiveAtMS, qiPos.WallTimeMS)
	require.Equal(t, positiveAtMS, qiPos.EnqueuedAt)
	require.Equal(t, time.UnixMilli(positiveAtMS), qiPos.Data.At)
	require.Equal(t, time.UnixMilli(positiveAtMS), qiPos.Data.EnqueuedAt)
}

// TestSSQueueFinalize_JobIDLookupOrderAndBucketFnPinning verifies two things.
//  1. LoadQueueItem, ItemExists, InspectItem, RequeueByJobID, and ResetAttemptsByJobID
//     all resolve FinalizeJobID(runID) on the FIRST backend RPC using FinalizeItemKey.
//  2. custom WithBucketFunc cannot move KindFinalize off FinalizeBucketID / BucketVer=0 / KeyHash=0.
func TestSSQueueFinalize_JobIDLookupOrderAndBucketFnPinning(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC))
	acctID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
	runID := ulid.MustNew(ulid.Timestamp(clk.Now()), rand.Reader)
	expectedFKey := stqueue.FinalizeItemKey([16]byte(runID))
	fJobID := ssqueue.FinalizeJobID(runID)

	lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	var (
		getItemKeys     []stqueue.ItemKey
		inspectItemKeys []stqueue.ItemKey
		mutateItemKeys  []stqueue.ItemKey
	)
	spy := &localBackendSpyClient{
		QueueClient: lb,
		getItemFn: func(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
			getItemKeys = append(getItemKeys, req.ItemIDHash)
			return lb.GetItem(ctx, req)
		},
		inspectItemFn: func(ctx context.Context, req stqueue.InspectItemReq) (stqueue.ItemInspection, error) {
			inspectItemKeys = append(inspectItemKeys, req.ItemIDHash)
			return lb.InspectItem(ctx, req)
		},
		mutateItemByIDFn: func(ctx context.Context, req stqueue.MutateItemByIDReq) error {
			mutateItemKeys = append(mutateItemKeys, req.ItemIDHash)
			return lb.MutateItemByID(ctx, req)
		},
	}

	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	// create live F by leasing & dequeuing a FinalizeOnEmpty Start job.
	startData := makeItem(acctID, envID, fnID, runID, "p22-start", queue.KindStart)
	startData.Identifier.AppID = appID
	startQI, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          "p22-start",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        startData,
	}, clk.Now(), queue.EnqueueOpts{FinalizeOnEmpty: true})
	require.NoError(t, err)

	lid, err := sh.Lease(ctx, startQI, 10*time.Second, clk.Now())
	require.NoError(t, err)
	startQI.LeaseID = lid
	require.NoError(t, sh.Dequeue(ctx, startQI, queue.DequeueMatchItemLease()))

	// 1. LoadQueueItem must try FinalizeItemKey on the very first GetItem call (1 RPC).
	getItemKeys = nil
	loaded, err := sh.LoadQueueItem(ctx, fJobID)
	require.NoError(t, err)
	require.Equal(t, queue.KindFinalize, loaded.Data.Kind)
	require.Equal(t, []stqueue.ItemKey{expectedFKey}, getItemKeys)

	// 2. ItemExists must try FinalizeItemKey on the very first GetItem call (1 RPC).
	getItemKeys = nil
	exists, err := sh.ItemExists(ctx, scope, fJobID)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, []stqueue.ItemKey{expectedFKey}, getItemKeys)

	// 3. InspectItem must try FinalizeItemKey on the very first InspectItem call (1 RPC).
	inspectItemKeys = nil
	insp, err := sh.InspectItem(ctx, ssqueue.InspectItemReq{JobID: fJobID})
	require.NoError(t, err)
	require.Equal(t, fJobID, insp.JobID)
	require.Equal(t, []stqueue.ItemKey{expectedFKey}, inspectItemKeys)

	// 4. RequeueByJobID must support FinalizeJobID on the very first MutateItemByID call (1 RPC).
	mutateItemKeys = nil
	newAt := clk.Now().Add(30 * time.Second)
	require.NoError(t, sh.RequeueByJobID(ctx, fJobID, newAt))
	require.Equal(t, []stqueue.ItemKey{expectedFKey}, mutateItemKeys)

	reloaded, err := sh.LoadQueueItem(ctx, fJobID)
	require.NoError(t, err)
	require.Equal(t, newAt.UnixMilli(), reloaded.AtMS)

	// 5. ResetAttemptsByJobID: bump attempt via leased requeue, then reset via ResetAttemptsByJobID.
	clk.Advance(31 * time.Second)
	_, err = lb.PromoteDue(ctx)
	require.NoError(t, err)
	fLid, err := sh.Lease(ctx, *reloaded, 10*time.Second, clk.Now())
	require.NoError(t, err)
	reloaded.LeaseID = fLid
	reloaded.Data.Attempt = 3
	require.NoError(t, sh.Requeue(ctx, *reloaded, clk.Now().Add(5*time.Second)))

	mutateItemKeys = nil
	require.NoError(t, sh.ResetAttemptsByJobID(ctx, scope, fJobID))
	require.Equal(t, []stqueue.ItemKey{expectedFKey}, mutateItemKeys)

	afterReset, err := sh.LoadQueueItem(ctx, fJobID)
	require.NoError(t, err)
	require.Zero(t, afterReset.Data.Attempt)

	// 6. custom WithBucketFunc must NOT move KindFinalize off FinalizeBucketID / BucketVer=0 / KeyHash=0.
	customShard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
		ssqueue.WithBucketFunc(func(_ context.Context, _ queue.QueueItem, def ssqueue.BucketKey) ssqueue.BucketKey {
			def.BucketID = 0xDEADBEEF
			def.BucketVer = 99
			def.KeyHash = 0xCAFEBABE
			def.KeySample = []byte("custom-key")
			return def
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, customShard.Close()) })

	finItem := queue.QueueItem{
		ID:          fJobID,
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, runID, fJobID, queue.KindFinalize),
	}
	peekResp, err := customShard.PeekBucket(ctx, ssqueue.PeekBucketReq{Item: &finItem})
	require.NoError(t, err)
	require.True(t, stqueue.IsFinalizePointer(peekResp.Pointer), "KindFinalize must stay pinned to FinalizePointer")
	require.Equal(t, stqueue.FinalizeBucketID, peekResp.Pointer.BucketID)
	require.Zero(t, peekResp.Pointer.BucketVer)
	require.Zero(t, peekResp.Pointer.KeyHash)
}
