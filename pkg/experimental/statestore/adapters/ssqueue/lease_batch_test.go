package ssqueue_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestScannerBatchConfirm_SingleBatchRPCAndPartialFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const batchN = 6
	const failIdx = 2

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now()

	var ptr stqueue.PointerKey
	claimed := make([]stqueue.ClaimedItem, batchN)
	for i := range batchN {
		p, ci := makeFakeClaimedItem(t, acctID, envID, fnID, fmt.Sprintf("batch-conf-%d", i), uint64(1000+i+1), now)
		ptr = p
		claimed[i] = ci
	}

	var (
		claimOnce        atomic.Bool
		singleConfirmCnt atomic.Int32
		batchConfirmCnt  atomic.Int32
		lastBatchLen     atomic.Int32
		dispatchedMu     sync.Mutex
		dispatchedIDs    []string
		unclaimedMu      sync.Mutex
		unclaimedTokens  []uint64
	)

	fakeCli := &fakeClusterQueueClient{
		shardIDsFn: func() []uint32 { return []uint32{10} },
		claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
			if claimOnce.CompareAndSwap(false, true) {
				return ssqueue.ClaimWorkResp{
					Pointer:  ptr,
					Items:    claimed,
					Priority: 10,
				}, nil
			}
			<-ctx.Done()
			return ssqueue.ClaimWorkResp{}, ctx.Err()
		},
		confirmLeaseFn: func(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
			singleConfirmCnt.Add(1)
			return 0, errors.New("unexpected single ConfirmLease call")
		},
		confirmLeaseBatchFn: func(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
			batchConfirmCnt.Add(1)
			lastBatchLen.Store(int32(len(req.Items)))
			res := make([]stqueue.ConfirmLeaseItemResult, len(req.Items))
			baseExp := now.Add(30 * time.Second).UnixMilli()
			for i, item := range req.Items {
				if item.LeaseToken == claimed[failIdx].LeaseToken {
					res[i].Err = stqueue.ErrInvalidLease
				} else {
					res[i].LeaseExpiresAtMS = baseExp + int64(i*100)
				}
			}
			return stqueue.ConfirmLeaseBatchResp{Results: res}, nil
		},
		unclaimAndParkFn: func(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
			unclaimedMu.Lock()
			for _, it := range req.Items {
				unclaimedTokens = append(unclaimedTokens, it.LeaseToken)
			}
			unclaimedMu.Unlock()
			return nil
		},
	}

	sem := newAuditingSemaphore(batchN)
	sh, err := ssqueue.NewCluster(fakeCli, ssqueue.NewMemKV(sim.NewSimClock(now)),
		ssqueue.WithClaimBatchSize(batchN),
		ssqueue.WithLeaseTTL(30*time.Second),
	)
	require.NoError(t, err)
	defer func() { _ = sh.Close() }()

	doneAll := make(chan struct{})
	rt := queue.QueueScannerRuntime{
		WorkerSemaphore: sem,
		Dispatch: func(ctx context.Context, pi queue.ProcessItem) (queue.DispatchedItem, error) {
			defer sem.Release(1)
			dispatchedMu.Lock()
			dispatchedIDs = append(dispatchedIDs, pi.I.ID)
			if len(dispatchedIDs) == batchN-1 {
				close(doneAll)
			}
			dispatchedMu.Unlock()
			var zero queue.DispatchedItem
			return zero, nil
		},
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- sh.Run(ctx, rt)
	}()

	select {
	case <-doneAll:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %d dispatched items", batchN-1)
	}
	cancel()
	require.NoError(t, <-runDone)

	require.Zero(t, singleConfirmCnt.Load(), "scanner must use ConfirmLeaseBatch, not single ConfirmLease")
	require.Equal(t, int32(1), batchConfirmCnt.Load(), "scanner must confirm the entire claimed batch in 1 RPC")
	require.Equal(t, int32(batchN), lastBatchLen.Load())

	// Failed item (ErrInvalidLease) must NOT be dispatched, must release its semaphore slot,
	// and must NOT be unclaimed (since ErrInvalidLease means the lease is already gone).
	curSem, _, violations := sem.stats()
	require.Zero(t, curSem, "all semaphore slots (including failed confirm) must be released")
	require.Zero(t, violations)
	dispatchedMu.Lock()
	require.Len(t, dispatchedIDs, batchN-1)
	require.NotContains(t, dispatchedIDs, fmt.Sprintf("batch-conf-%d", failIdx))
	dispatchedMu.Unlock()
	unclaimedMu.Lock()
	require.Empty(t, unclaimedTokens)
	unclaimedMu.Unlock()
}

func TestScannerBatchConfirm_LocalBackendSingleWALRecord(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithClaimBatchSize(8),
		ssqueue.WithClaimPollTimeout(50*time.Millisecond),
	)
	require.NoError(t, err)
	defer func() { _ = lb.Close() }()

	const batchN = 8
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	now := clk.Now()
	for i := range batchN {
		runID := ulid.Make()
		jobID := fmt.Sprintf("lb-batch-%02d", i)
		qi := queue.QueueItem{
			ID:          jobID,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, runID, jobID, queue.KindEdge),
		}
		raw, encErr := ssqueue.EncodeQueueItem(qi)
		require.NoError(t, encErr)
		ptr := ssqueue.DefaultBucketKeyForItem(qi).PointerKey()
		_, enqErr := lb.Enqueue(ctx, ssqueue.EnqueueReq{
			Pointer: ptr,
			GroupID: runID,
			ItemID:  []byte(qi.ID),
			AtMS:    now.UnixMilli() - int64(batchN-i),
			Payload: raw,
		})
		require.NoError(t, enqErr)
	}

	var batchCalls atomic.Int32
	var lsnDelta atomic.Int64
	spy := &localClusterSpyClient{
		localBackendSpyClient: localBackendSpyClient{
			QueueClient: lb,
			confirmLeaseBatchFn: func(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
				batchCalls.Add(1)
				before := lb.Table().AppliedLSN()
				resp, cErr := lb.ConfirmLeaseBatch(ctx, req)
				after := lb.Table().AppliedLSN()
				lsnDelta.Store(int64(after - before))
				return resp, cErr
			},
		},
		shardIDs: []uint32{1},
	}

	sh, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
		ssqueue.WithClock(clk),
		ssqueue.WithClaimBatchSize(batchN),
		ssqueue.WithLeaseTTL(20*time.Second),
	)
	require.NoError(t, err)
	defer func() { _ = sh.Close() }()

	var dispatched atomic.Int32
	allDispatched := make(chan struct{})
	rt := queue.QueueScannerRuntime{
		Dispatch: func(ctx context.Context, pi queue.ProcessItem) (queue.DispatchedItem, error) {
			if dispatched.Add(1) == batchN {
				close(allDispatched)
			}
			var zero queue.DispatchedItem
			return zero, nil
		},
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- sh.Run(ctx, rt)
	}()

	select {
	case <-allDispatched:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %d dispatched items (got %d)", batchN, dispatched.Load())
	}
	cancel()
	require.NoError(t, <-runDone)

	require.Equal(t, int32(1), batchCalls.Load(), "expected 1 ConfirmLeaseBatch call for %d claimed items", batchN)
	require.Equal(t, int64(1), lsnDelta.Load(), "ConfirmLeaseBatch must advance WAL LSN by exactly 1")
}

type localClusterSpyClient struct {
	localBackendSpyClient
	shardIDs []uint32
}

func (c *localClusterSpyClient) QueueShardIDs() []uint32 {
	return c.shardIDs
}

func TestScannerBatchConfirm_RollingUpgradeFallbackOnInvalidMessage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const batchN = 4
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now()

	var ptr stqueue.PointerKey
	claimed := make([]stqueue.ClaimedItem, batchN)
	for i := range batchN {
		p, ci := makeFakeClaimedItem(t, acctID, envID, fnID, fmt.Sprintf("upgrade-conf-%d", i), uint64(2000+i+1), now)
		ptr = p
		claimed[i] = ci
	}

	var (
		claimOnce        atomic.Bool
		batchConfirmCnt  atomic.Int32
		singleConfirmCnt atomic.Int32
		dispatchedMu     sync.Mutex
		dispatchedIDs    []string
	)

	fakeCli := &fakeClusterQueueClient{
		shardIDsFn: func() []uint32 { return []uint32{10} },
		claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
			if claimOnce.CompareAndSwap(false, true) {
				return ssqueue.ClaimWorkResp{
					Pointer:  ptr,
					Items:    claimed,
					Priority: 10,
				}, nil
			}
			<-ctx.Done()
			return ssqueue.ClaimWorkResp{}, ctx.Err()
		},
		confirmLeaseBatchFn: func(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
			batchConfirmCnt.Add(1)
			return stqueue.ConfirmLeaseBatchResp{}, fmt.Errorf("%w: unsupported queue client msgID 164", cluster.ErrInvalidMessage)
		},
		confirmLeaseFn: func(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
			singleConfirmCnt.Add(1)
			return now.Add(30 * time.Second).UnixMilli(), nil
		},
	}

	sem := newAuditingSemaphore(batchN)
	sh, err := ssqueue.NewCluster(fakeCli, ssqueue.NewMemKV(sim.NewSimClock(now)),
		ssqueue.WithClaimBatchSize(batchN),
		ssqueue.WithLeaseTTL(30*time.Second),
	)
	require.NoError(t, err)
	defer func() { _ = sh.Close() }()

	doneAll := make(chan struct{})
	rt := queue.QueueScannerRuntime{
		WorkerSemaphore: sem,
		Dispatch: func(ctx context.Context, pi queue.ProcessItem) (queue.DispatchedItem, error) {
			defer sem.Release(1)
			dispatchedMu.Lock()
			dispatchedIDs = append(dispatchedIDs, pi.I.ID)
			if len(dispatchedIDs) == batchN {
				close(doneAll)
			}
			dispatchedMu.Unlock()
			var zero queue.DispatchedItem
			return zero, nil
		},
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- sh.Run(ctx, rt)
	}()

	select {
	case <-doneAll:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %d dispatched items via rolling-upgrade fallback", batchN)
	}
	cancel()
	require.NoError(t, <-runDone)

	require.Equal(t, int32(1), batchConfirmCnt.Load(), "scanner should attempt ConfirmLeaseBatch once")
	require.Equal(t, int32(batchN), singleConfirmCnt.Load(), "scanner must fall back to per-item ConfirmLease on ErrInvalidMessage")
	curSem, _, violations := sem.stats()
	require.Zero(t, curSem)
	require.Zero(t, violations)
	dispatchedMu.Lock()
	require.Len(t, dispatchedIDs, batchN)
	dispatchedMu.Unlock()
}

func TestScannerBatchConfirm_Phase2RecoveryAbortsProbeOnTransportError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const batchN = 5
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now()

	var ptr stqueue.PointerKey
	claimed := make([]stqueue.ClaimedItem, batchN)
	for i := range batchN {
		p, ci := makeFakeClaimedItem(t, acctID, envID, fnID, fmt.Sprintf("probe-abort-%d", i), uint64(3000+i+1), now)
		ptr = p
		claimed[i] = ci
	}

	var (
		claimOnce    atomic.Bool
		getItemCalls atomic.Int32
		unclaimedMu  sync.Mutex
		unclaimed    []uint64
		unclaimDone  = make(chan struct{})
	)

	fakeCli := &fakeClusterQueueClient{
		shardIDsFn: func() []uint32 { return []uint32{10} },
		claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
			if claimOnce.CompareAndSwap(false, true) {
				return ssqueue.ClaimWorkResp{
					Pointer:  ptr,
					Items:    claimed,
					Priority: 10,
				}, nil
			}
			<-ctx.Done()
			return ssqueue.ClaimWorkResp{}, ctx.Err()
		},
		confirmLeaseBatchFn: func(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
			return stqueue.ConfirmLeaseBatchResp{}, stqueue.ErrMutationOutcomeUnknown
		},
		getItemFn: func(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
			getItemCalls.Add(1)
			return stqueue.StoredItem{}, context.DeadlineExceeded
		},
		unclaimAndParkFn: func(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
			unclaimedMu.Lock()
			for _, it := range req.Items {
				unclaimed = append(unclaimed, it.LeaseToken)
			}
			done := len(unclaimed) == batchN
			unclaimedMu.Unlock()
			if done {
				select {
				case <-unclaimDone:
				default:
					close(unclaimDone)
				}
			}
			return nil
		},
	}

	sem := newAuditingSemaphore(batchN)
	sh, err := ssqueue.NewCluster(fakeCli, ssqueue.NewMemKV(sim.NewSimClock(now)),
		ssqueue.WithClaimBatchSize(batchN),
		ssqueue.WithLeaseTTL(30*time.Second),
	)
	require.NoError(t, err)
	defer func() { _ = sh.Close() }()

	rt := queue.QueueScannerRuntime{
		WorkerSemaphore: sem,
		Dispatch: func(ctx context.Context, pi queue.ProcessItem) (queue.DispatchedItem, error) {
			t.Errorf("unexpected dispatch of unconfirmed item %s", pi.I.ID)
			var zero queue.DispatchedItem
			return zero, nil
		},
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- sh.Run(ctx, rt)
	}()

	select {
	case <-unclaimDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for unclaim of %d items", batchN)
	}
	cancel()
	require.NoError(t, <-runDone)

	require.Equal(t, int32(1), getItemCalls.Load(), "Phase 2 recovery must stop probing after the first transport/context GetItem error")
	curSem, _, violations := sem.stats()
	require.Zero(t, curSem)
	require.Zero(t, violations)
}
