package ssqueue_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/util"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// auditingSemaphore wraps util.TrackingSemaphore to assert strict conservation
// of worker slots: count must never go below 0 or exceed capacity.
type auditingSemaphore struct {
	inner util.TrackingSemaphore
	cap   int64

	mu          sync.Mutex
	cur         int64
	maxObserved int64
	violations  int64
}

func newAuditingSemaphore(capacity int) *auditingSemaphore {
	return &auditingSemaphore{
		inner: util.NewTrackingSemaphore(capacity),
		cap:   int64(capacity),
	}
}

func (s *auditingSemaphore) recordDelta(delta int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur += delta
	if s.cur < 0 || s.cur > s.cap {
		s.violations++
	}
	if s.cur > s.maxObserved {
		s.maxObserved = s.cur
	}
}

func (s *auditingSemaphore) TryAcquire(n int64) bool {
	if !s.inner.TryAcquire(n) {
		return false
	}
	s.recordDelta(n)
	return true
}

func (s *auditingSemaphore) Acquire(ctx context.Context, n int64) error {
	if err := s.inner.Acquire(ctx, n); err != nil {
		return err
	}
	s.recordDelta(n)
	return nil
}

func (s *auditingSemaphore) Release(n int64) {
	s.recordDelta(-n)
	s.inner.Release(n)
}

func (s *auditingSemaphore) Count() int64     { return s.inner.Count() }
func (s *auditingSemaphore) Available() int64 { return s.inner.Available() }

func (s *auditingSemaphore) stats() (cur, maxObserved, violations int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur, s.maxObserved, s.violations
}

// fakeClusterQueueClient implements both ssqueue.QueueClient and
// ssqueue.ClusterQueueClient for focused cluster-mode scanner tests.
type fakeClusterQueueClient struct {
	ssqueue.QueueClient

	shardIDsFn       func() []uint32
	claimWorkFn      func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error)
	confirmLeaseFn      func(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error)
	confirmLeaseBatchFn func(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error)
	ackLeaseFn          func(ctx context.Context, req stqueue.AckLeaseReq) error
	ackLeaseBatchFn     func(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error)
	unclaimAndParkFn func(ctx context.Context, req stqueue.UnclaimAndParkReq) error
	isScopePausedFn  func(ctx context.Context, level uint8, scopeID [16]byte) (bool, error)
	getItemFn        func(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error)
}

var (
	_ ssqueue.QueueClient        = (*fakeClusterQueueClient)(nil)
	_ ssqueue.ClusterQueueClient = (*fakeClusterQueueClient)(nil)
)

func (f *fakeClusterQueueClient) QueueShardIDs() []uint32 {
	if f.shardIDsFn != nil {
		return f.shardIDsFn()
	}
	return nil
}

func (f *fakeClusterQueueClient) ClaimWork(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
	if f.claimWorkFn != nil {
		return f.claimWorkFn(ctx, req)
	}
	<-ctx.Done()
	return ssqueue.ClaimWorkResp{}, ctx.Err()
}

func (f *fakeClusterQueueClient) ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
	if f.confirmLeaseFn != nil {
		return f.confirmLeaseFn(ctx, req)
	}
	return time.Now().Add(time.Duration(req.LeaseTTLMS) * time.Millisecond).UnixMilli(), nil
}

func (f *fakeClusterQueueClient) ConfirmLeaseBatch(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
	if f.confirmLeaseBatchFn != nil {
		return f.confirmLeaseBatchFn(ctx, req)
	}
	res := make([]stqueue.ConfirmLeaseItemResult, len(req.Items))
	for i, item := range req.Items {
		exp, err := f.ConfirmLease(ctx, item)
		res[i] = stqueue.ConfirmLeaseItemResult{LeaseExpiresAtMS: exp, Err: err}
	}
	return stqueue.ConfirmLeaseBatchResp{Results: res}, nil
}

func (f *fakeClusterQueueClient) AckLease(ctx context.Context, req stqueue.AckLeaseReq) error {
	if f.ackLeaseFn != nil {
		return f.ackLeaseFn(ctx, req)
	}
	return nil
}

func (f *fakeClusterQueueClient) AckLeaseBatch(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
	if f.ackLeaseBatchFn != nil {
		return f.ackLeaseBatchFn(ctx, req)
	}
	res := make([]stqueue.AckLeaseItemResult, len(req.Items))
	for i, item := range req.Items {
		res[i] = stqueue.AckLeaseItemResult{Err: f.AckLease(ctx, item)}
	}
	return stqueue.AckLeaseBatchResp{Results: res}, nil
}

func (f *fakeClusterQueueClient) UnclaimAndPark(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
	if f.unclaimAndParkFn != nil {
		return f.unclaimAndParkFn(ctx, req)
	}
	return nil
}

func (f *fakeClusterQueueClient) IsScopePaused(ctx context.Context, level uint8, scopeID [16]byte) (bool, error) {
	if f.isScopePausedFn != nil {
		return f.isScopePausedFn(ctx, level, scopeID)
	}
	return false, nil
}

func (f *fakeClusterQueueClient) GetItem(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
	if f.getItemFn != nil {
		return f.getItemFn(ctx, req)
	}
	if f.QueueClient != nil {
		return f.QueueClient.GetItem(ctx, req)
	}
	return stqueue.StoredItem{}, stqueue.ErrNotFound
}

func (f *fakeClusterQueueClient) Close() error { return nil }

// countingKV wraps a KVBackend and tracks Get call counts by key.
type countingKV struct {
	ssqueue.KVBackend

	mu      sync.Mutex
	getHits map[string]int
}

func newCountingKV(base ssqueue.KVBackend) *countingKV {
	return &countingKV{
		KVBackend: base,
		getHits:   make(map[string]int),
	}
}

func (c *countingKV) Get(ctx context.Context, key string) (ssqueue.KVEntry, bool, error) {
	c.mu.Lock()
	c.getHits[key]++
	c.mu.Unlock()
	return c.KVBackend.Get(ctx, key)
}

func (c *countingKV) countPrefix(prefix string) (total int, byKey map[string]int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	byKey = make(map[string]int)
	for k, v := range c.getHits {
		if strings.HasPrefix(k, prefix) {
			byKey[k] = v
			total += v
		}
	}
	return total, byKey
}

func makeFakeClaimedItem(
	t *testing.T,
	acctID, envID, fnID uuid.UUID,
	jobID string,
	leaseToken uint64,
	now time.Time,
) (stqueue.PointerKey, stqueue.ClaimedItem) {
	t.Helper()
	item := makeItem(acctID, envID, fnID, ulid.Make(), jobID, queue.KindStart)
	qi := queue.QueueItem{
		ID:          jobID,
		AtMS:        now.UnixMilli(),
		WallTimeMS:  now.UnixMilli(),
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        item,
	}
	raw, err := ssqueue.EncodeQueueItem(qi)
	require.NoError(t, err)
	ptr := ssqueue.DefaultBucketKeyForItem(qi).PointerKey()
	return ptr, stqueue.ClaimedItem{
		Pointer:          ptr,
		ItemID:           []byte(jobID),
		ItemIDHash:       stqueue.HashItemID([]byte(jobID)),
		GroupID:          ulid.Make(),
		AtMS:             now.UnixMilli(),
		Payload:          raw,
		LeaseToken:       leaseToken,
		LeaseExpiresAtMS: now.Add(2 * time.Second).UnixMilli(),
		Provisional:      true,
	}
}

func TestScannerClusterPerShardLoopsAndSharedSemaphore(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		semCap          = 4
		itemsPerShard   = 3
		failConfirmTok  = uint64(11002) // shard 11's second item fails ConfirmLease to test slot release
	)
	shardIDs := []uint32{10, 11, 12}

	acctID, envID := uuid.New(), uuid.New()
	now := time.Now()

	// Seed 3 items per shard (9 total, 1 will fail ConfirmLease -> 8 dispatched).
	var (
		mu             sync.Mutex
		pendingByShard = make(map[uint32][]stqueue.ClaimedItem, len(shardIDs))
		ptrByShard     = make(map[uint32]stqueue.PointerKey, len(shardIDs))
		inClaimWork    = make(map[uint32]bool)
		allConcurrent  = make(chan struct{})
		allConcOnce    sync.Once
		seenReqs       []ssqueue.ClaimWorkReq
		confirmCalls   atomic.Int32
		shardIDCalls   atomic.Int32
	)

	for _, sid := range shardIDs {
		fnID := uuid.New()
		for i := range itemsPerShard {
			tok := uint64(sid)*1000 + uint64(i+1)
			ptr, ci := makeFakeClaimedItem(t, acctID, envID, fnID, fmt.Sprintf("s%d-item-%d", sid, i), tok, now)
			ptrByShard[sid] = ptr
			pendingByShard[sid] = append(pendingByShard[sid], ci)
		}
	}

	itemByHash := make(map[stqueue.ItemKey]struct {
		sid uint32
		ci  stqueue.ClaimedItem
	}, len(shardIDs)*itemsPerShard)
	for sid, list := range pendingByShard {
		for _, ci := range list {
			itemByHash[ci.ItemIDHash] = struct {
				sid uint32
				ci  stqueue.ClaimedItem
			}{sid: sid, ci: ci}
		}
	}

	fakeCli := &fakeClusterQueueClient{
		shardIDsFn: func() []uint32 {
			// Return empty on first call to also verify startup retry before table sync.
			if shardIDCalls.Add(1) == 1 {
				return nil
			}
			return shardIDs
		},
		claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
			mu.Lock()
			seenReqs = append(seenReqs, req)
			inClaimWork[req.ShardID] = true
			if len(inClaimWork) == len(shardIDs) {
				allConcOnce.Do(func() { close(allConcurrent) })
			}
			mu.Unlock()

			// Wait until all 3 shard loops have concurrently entered ClaimWork
			// (proving no single shard starves sibling shards on the tight semaphore).
			select {
			case <-allConcurrent:
			case <-ctx.Done():
				return ssqueue.ClaimWorkResp{}, ctx.Err()
			}

			// Poll briefly when a shard has no pending items yet, because excess
			// provisionally claimed items from sibling shards may be unclaimed back.
			for {
				mu.Lock()
				avail := pendingByShard[req.ShardID]
				if len(avail) > 0 {
					n := min(len(avail), req.MaxItems)
					batch := append([]stqueue.ClaimedItem(nil), avail[:n]...)
					pendingByShard[req.ShardID] = avail[n:]
					ptr := ptrByShard[req.ShardID]
					mu.Unlock()
					return ssqueue.ClaimWorkResp{
						Pointer: ptr,
						Items:   batch,
					}, nil
				}
				mu.Unlock()
				select {
				case <-ctx.Done():
					return ssqueue.ClaimWorkResp{}, ctx.Err()
				case <-time.After(5 * time.Millisecond):
				}
			}
		},
		unclaimAndParkFn: func(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
			mu.Lock()
			defer mu.Unlock()
			for _, ack := range req.Items {
				if orig, ok := itemByHash[ack.ItemIDHash]; ok {
					pendingByShard[orig.sid] = append(pendingByShard[orig.sid], orig.ci)
				}
			}
			return nil
		},
		confirmLeaseFn: func(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
			confirmCalls.Add(1)
			if req.LeaseToken == failConfirmTok {
				return 0, stqueue.ErrInvalidLease
			}
			return time.Now().Add(time.Duration(req.LeaseTTLMS) * time.Millisecond).UnixMilli(), nil
		},
	}

	shard, err := ssqueue.NewCluster(fakeCli, ssqueue.NewMemKV(sys.NewRealClock()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	sem := newAuditingSemaphore(semCap)
	expectedDispatched := int32(len(shardIDs)*itemsPerShard - 1)

	var (
		dispatched    atomic.Int32
		allDispatched = make(chan struct{})
		workerWG      sync.WaitGroup
	)

	rt := queue.QueueScannerRuntime{
		WorkerSemaphore: sem,
		// CapacityManager is nil (no Leaser/QueueProcessor wired): cluster mode
		// must still claim provisional and call ConfirmLease.
		Dispatch: func(ctx context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
			workerWG.Add(1)
			go func() {
				defer workerWG.Done()
				defer sem.Release(1) // mirrors worker.go releasing WorkerSemaphore on exit
				time.Sleep(10 * time.Millisecond)
				if dispatched.Add(1) == expectedDispatched {
					close(allDispatched)
				}
			}()
			var zero queue.DispatchedItem
			return zero, nil
		},
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- shard.Run(ctx, rt)
	}()

	select {
	case <-allConcurrent:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for all 3 shard loops to enter ClaimWork concurrently")
	}

	select {
	case <-allDispatched:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %d dispatched items (got %d)", expectedDispatched, dispatched.Load())
	}

	cancel()
	require.NoError(t, <-runDone)
	workerWG.Wait()

	// Verify semaphore conservation: never exceeded capacity, never negative,
	// and zero leaked slots after shutdown.
	cur, maxObserved, violations := sem.stats()
	require.Zero(t, violations, "WorkerSemaphore violated [0, %d] bounds", semCap)
	require.LessOrEqual(t, maxObserved, int64(semCap), "WorkerSemaphore over-subscribed")
	require.Zero(t, cur, "WorkerSemaphore leaked slots after shutdown")
	require.Zero(t, sem.Count(), "TrackingSemaphore.Count must be 0 after shutdown")
	require.Equal(t, int64(semCap), sem.Available(), "TrackingSemaphore.Available must equal full capacity after shutdown")

	// Verify ConfirmLease ran for every claimed item even with CapacityManager == nil.
	require.Equal(t, int32(len(shardIDs)*itemsPerShard), confirmCalls.Load())

	// Verify every ClaimWork request carried cluster-mode fields:
	// valid ShardID, Provisional == true, 2s default TTL, park slice >= 1s (not 100ms), monotonic Seq.
	mu.Lock()
	reqs := append([]ssqueue.ClaimWorkReq(nil), seenReqs...)
	mu.Unlock()

	seenShards := make(map[uint32]bool)
	seenSeqs := make(map[uint64]bool)
	for _, r := range reqs {
		seenShards[r.ShardID] = true
		require.True(t, r.Provisional, "cluster ClaimWork must always be provisional (D5)")
		require.Equal(t, int64(2000), r.LeaseTTLMS, "cluster default provisional lease TTL must be 2s (D5)")
		require.GreaterOrEqual(t, r.Timeout, time.Second, "cluster ClaimWork park slice must be >= 1s, not local 100ms")
		require.LessOrEqual(t, r.Timeout, stqueue.MaxClaimWorkParkSlice)
		require.GreaterOrEqual(t, r.MaxItems, 1)
		require.NotZero(t, r.Seq, "cluster ClaimWork must populate request nonce Seq")
		require.False(t, seenSeqs[r.Seq], "cluster ClaimWork Seq must be unique across calls")
		seenSeqs[r.Seq] = true
	}
	for _, sid := range shardIDs {
		require.True(t, seenShards[sid], "expected ClaimWork loop for shard %d", sid)
	}

	t.Run("partial_batch_and_mid_batch_abort_release_slots", func(t *testing.T) {
		subCtx, subCancel := context.WithCancel(context.Background())
		defer subCancel()

		kv := ssqueue.NewMemKV(sys.NewRealClock())
		acct, env := uuid.New(), uuid.New()
		fnOK, fnLocked := uuid.New(), uuid.New()

		// Migration-lock fnLocked so a batch containing [fnOK, fnLocked, fnOK]
		// dispatches item 0, hits migration lock at item 1, unclaims [1,2], and
		// MUST release the remaining 2 pre-reserved worker slots.
		lockUntil := time.Now().Add(5 * time.Minute)
		lockULID := ulid.MustNew(uint64(lockUntil.UnixMilli()), nil)
		_, err := kv.Put(subCtx, "mig:lock:"+fnLocked.String(), []byte(lockULID.String()), 5*time.Minute, -1)
		require.NoError(t, err)

		ptr, ci0 := makeFakeClaimedItem(t, acct, env, fnOK, "partial-0", 9001, time.Now())
		_, ci1 := makeFakeClaimedItem(t, acct, env, fnOK, "mid-0", 9002, time.Now())
		_, ci2 := makeFakeClaimedItem(t, acct, env, fnLocked, "mid-1-locked", 9003, time.Now())
		_, ci3 := makeFakeClaimedItem(t, acct, env, fnOK, "mid-2-tail", 9004, time.Now())
		ci1.Pointer, ci2.Pointer, ci3.Pointer = ptr, ptr, ptr

		var (
			callNum      atomic.Int32
			unclaimCalls atomic.Int32
			dispatchedID = make(chan string, 4)
			unclaimDone  = make(chan struct{})
		)

		cli := &fakeClusterQueueClient{
			shardIDsFn: func() []uint32 { return []uint32{20} },
			claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
				switch callNum.Add(1) {
				case 1:
					// Reserved 4 slots, return only 1 item -> 3 unused slots must be released.
					require.Equal(t, 4, req.MaxItems)
					return ssqueue.ClaimWorkResp{Pointer: ptr, Items: []stqueue.ClaimedItem{ci0}}, nil
				case 2:
					// Reserved 4 slots, return 3 items where item 1 is migration-locked.
					return ssqueue.ClaimWorkResp{Pointer: ptr, Items: []stqueue.ClaimedItem{ci1, ci2, ci3}}, nil
				default:
					<-ctx.Done()
					return ssqueue.ClaimWorkResp{}, ctx.Err()
				}
			},
			unclaimAndParkFn: func(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
				if unclaimCalls.Add(1) == 1 {
					close(unclaimDone)
				}
				return nil
			},
		}

		sh, err := ssqueue.NewCluster(cli, kv, ssqueue.WithClaimBatchSize(4))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		subSem := newAuditingSemaphore(4)
		subRT := queue.QueueScannerRuntime{
			WorkerSemaphore: subSem,
			Dispatch: func(ctx context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
				defer subSem.Release(1)
				dispatchedID <- item.I.ID
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		done := make(chan error, 1)
		go func() { done <- sh.Run(subCtx, subRT) }()

		select {
		case <-unclaimDone:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for mid-batch migration lock unclaim")
		}

		subCancel()
		require.NoError(t, <-done)

		require.Equal(t, "partial-0", <-dispatchedID)
		require.Equal(t, "mid-0", <-dispatchedID)
		require.Empty(t, dispatchedID)

		c, maxObs, viol := subSem.stats()
		require.Zero(t, viol)
		require.LessOrEqual(t, maxObs, int64(4))
		require.Zero(t, c, "all unused and mid-batch-aborted pre-reserved slots must be released")
		require.Equal(t, int64(4), subSem.Available())
	})
}

func TestScannerClusterRemoteErrClosedBacksOffInsteadOfExiting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	ptr, ci := makeFakeClaimedItem(t, acctID, envID, fnID, "after-closed-item", 4201, time.Now())

	var (
		claimAttempts atomic.Int32
		attemptTimes  []time.Time
		mu            sync.Mutex
	)

	fakeCli := &fakeClusterQueueClient{
		shardIDsFn: func() []uint32 { return []uint32{7} },
		claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
			n := claimAttempts.Add(1)
			mu.Lock()
			attemptTimes = append(attemptTimes, time.Now())
			mu.Unlock()

			if n <= 2 {
				return ssqueue.ClaimWorkResp{}, stqueue.ErrClosed
			}
			if n == 3 {
				return ssqueue.ClaimWorkResp{
					Pointer: ptr,
					Items:   []stqueue.ClaimedItem{ci},
				}, nil
			}
			<-ctx.Done()
			return ssqueue.ClaimWorkResp{}, ctx.Err()
		},
	}

	shard, err := ssqueue.NewCluster(fakeCli, ssqueue.NewMemKV(sys.NewRealClock()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	sem := newAuditingSemaphore(2)
	processedCh := make(chan string, 1)

	rt := queue.QueueScannerRuntime{
		WorkerSemaphore: sem,
		Dispatch: func(ctx context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
			defer sem.Release(1)
			processedCh <- item.I.ID
			var zero queue.DispatchedItem
			return zero, nil
		},
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- shard.Run(ctx, rt)
	}()

	select {
	case gotID := <-processedCh:
		require.Equal(t, "after-closed-item", gotID)
	case err := <-runDone:
		t.Fatalf("Scanner.Run exited prematurely on remote ErrClosed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for item after remote ErrClosed retries (attempts=%d)", claimAttempts.Load())
	}

	cancel()
	require.NoError(t, <-runDone)

	// Verify backoff actually happened between the first 2 ErrClosed retries and attempt 3.
	mu.Lock()
	require.GreaterOrEqual(t, len(attemptTimes), 3)
	elapsed := attemptTimes[2].Sub(attemptTimes[0])
	mu.Unlock()
	require.GreaterOrEqual(t, elapsed, 80*time.Millisecond, "expected backoff between remote ErrClosed retries")

	cur, _, violations := sem.stats()
	require.Zero(t, violations)
	require.Zero(t, cur, "WorkerSemaphore must not leak slots on ErrClosed retries")
}

func TestScannerClusterDropsClientSidePauseChecksAndCachesMigrationLock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	acctID, envID := uuid.New(), uuid.New()
	fnA, fnB := uuid.New(), uuid.New()
	now := time.Now()

	// Build a single batch of 6 items mixing two distinct FunctionIDs (4 for fnA,
	// 2 for fnB) as happens on system queues or custom bucketFn pointers.
	var batch []stqueue.ClaimedItem
	var batchPtr stqueue.PointerKey
	for i := range 4 {
		ptr, ci := makeFakeClaimedItem(t, acctID, envID, fnA, fmt.Sprintf("fnA-%d", i), uint64(5000+i), now)
		batchPtr = ptr
		batch = append(batch, ci)
	}
	for i := range 2 {
		_, ci := makeFakeClaimedItem(t, acctID, envID, fnB, fmt.Sprintf("fnB-%d", i), uint64(6000+i), now)
		ci.Pointer = batchPtr
		batch = append(batch, ci)
	}

	var (
		servedBatch      atomic.Bool
		isScopePausedCnt atomic.Int32
		confirmCnt       atomic.Int32
	)

	fakeCli := &fakeClusterQueueClient{
		shardIDsFn: func() []uint32 { return []uint32{99} },
		claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
			if servedBatch.CompareAndSwap(false, true) {
				return ssqueue.ClaimWorkResp{
					Pointer: batchPtr,
					Items:   batch,
				}, nil
			}
			<-ctx.Done()
			return ssqueue.ClaimWorkResp{}, ctx.Err()
		},
		confirmLeaseFn: func(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
			confirmCnt.Add(1)
			return time.Now().Add(time.Duration(req.LeaseTTLMS) * time.Millisecond).UnixMilli(), nil
		},
		isScopePausedFn: func(ctx context.Context, level uint8, scopeID [16]byte) (bool, error) {
			isScopePausedCnt.Add(1)
			return true, nil // would reject everything if called!
		},
	}

	kv := newCountingKV(ssqueue.NewMemKV(sys.NewRealClock()))
	shard, err := ssqueue.NewCluster(fakeCli, kv, ssqueue.WithClaimBatchSize(8))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	sem := newAuditingSemaphore(8)
	var (
		dispatchedCnt atomic.Int32
		allDone       = make(chan struct{})
	)

	rt := queue.QueueScannerRuntime{
		WorkerSemaphore: sem,
		Dispatch: func(ctx context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
			defer sem.Release(1)
			if dispatchedCnt.Add(1) == int32(len(batch)) {
				close(allDone)
			}
			var zero queue.DispatchedItem
			return zero, nil
		},
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- shard.Run(ctx, rt)
	}()

	select {
	case <-allDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for batch of %d items (dispatched=%d)", len(batch), dispatchedCnt.Load())
	}

	cancel()
	require.NoError(t, <-runDone)

	// 1. Client-side IsScopePaused MUST NOT be called in cluster mode.
	require.Zero(t, isScopePausedCnt.Load(), "cluster mode must skip client-side IsScopePaused calls")

	// 2. ConfirmLease MUST still run cleanly for every item in the batch.
	require.Equal(t, int32(len(batch)), confirmCnt.Load())

	// 3. IsMigrationLocked MUST be cached per FunctionID per batch:
	// 6 items across 2 FunctionIDs -> exactly 2 KV lookups (1 per FunctionID).
	totalMigGets, byKey := kv.countPrefix("mig:lock:")
	require.Equal(t, 2, totalMigGets, "expected exactly 1 migration lock KV lookup per FunctionID per batch, got %v", byKey)
	require.Equal(t, 1, byKey["mig:lock:"+fnA.String()])
	require.Equal(t, 1, byKey["mig:lock:"+fnB.String()])

	// 4. Verify zero leaked semaphore slots.
	cur, _, violations := sem.stats()
	require.Zero(t, violations)
	require.Zero(t, cur)
}
