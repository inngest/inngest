package ssqueue_test

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/queue/ssqueue"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------
// 1. Cluster scanner: zero WorkerSemaphore starvation on skewed shards
// -----------------------------------------------------------------------------

func TestScannerClusterSkewedShardsZeroStarvation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		numShards   = 16
		hotShardID  = uint32(16)
		totalItems  = 30
		semCap      = 4 // intentionally much smaller than numShards (4 < 16)
	)

	shardIDs := make([]uint32, numShards)
	for i := range numShards {
		shardIDs[i] = uint32(i + 1)
	}

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now()

	var (
		mu              sync.Mutex
		pending         []stqueue.ClaimedItem
		hotPtr          stqueue.PointerKey
		itemByHash      = make(map[stqueue.ItemKey]stqueue.ClaimedItem, totalItems)
		idleParked      = make(map[uint32]bool)
		allIdleParked   = make(chan struct{})
		allIdleOnce     sync.Once
		unclaimReqs     []stqueue.UnclaimAndParkReq
		excessTriggered atomic.Bool
	)

	for i := range totalItems {
		ptr, ci := makeFakeClaimedItem(t, acctID, envID, fnID, fmt.Sprintf("hot-%02d", i), uint64(1000+i), now)
		hotPtr = ptr
		pending = append(pending, ci)
		itemByHash[ci.ItemIDHash] = ci
	}

	sem := newAuditingSemaphore(semCap)

	fakeCli := &fakeClusterQueueClient{
		shardIDsFn: func() []uint32 { return shardIDs },
		claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
			if req.ShardID != hotShardID {
				// Idle shards park for the full 5s Timeout slice; they MUST hold
				// zero WorkerSemaphore slots while parked.
				mu.Lock()
				idleParked[req.ShardID] = true
				if len(idleParked) == numShards-1 {
					allIdleOnce.Do(func() { close(allIdleParked) })
				}
				mu.Unlock()

				park := req.Timeout
				if park <= 0 {
					park = 5 * time.Second
				}
				timer := time.NewTimer(park)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return ssqueue.ClaimWorkResp{}, ctx.Err()
				case <-timer.C:
					return ssqueue.ClaimWorkResp{}, nil
				}
			}

			// Wait until all 15 idle shards are concurrently parked in ClaimWork
			// before releasing items from the 1 hot shard, proving idle shards do
			// not hold semaphore slots and never starve the hot shard.
			select {
			case <-allIdleParked:
			case <-ctx.Done():
				return ssqueue.ClaimWorkResp{}, ctx.Err()
			}

			mu.Lock()
			if len(pending) == 0 {
				mu.Unlock()
				<-ctx.Done()
				return ssqueue.ClaimWorkResp{}, ctx.Err()
			}
			// On the first hot batch, intentionally return more items than free
			// semaphore slots (simulating concurrent worker saturation during the RPC)
			// to verify excess items are unclaimed immediately with ParkTTLMS == 0.
			n := min(len(pending), req.MaxItems)
			if excessTriggered.CompareAndSwap(false, true) && len(pending) >= semCap+2 {
				n = semCap + 2
			}
			batch := append([]stqueue.ClaimedItem(nil), pending[:n]...)
			pending = pending[n:]
			mu.Unlock()

			return ssqueue.ClaimWorkResp{
				Pointer: hotPtr,
				Items:   batch,
			}, nil
		},
		unclaimAndParkFn: func(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
			mu.Lock()
			defer mu.Unlock()
			unclaimReqs = append(unclaimReqs, req)
			for _, ack := range req.Items {
				if orig, ok := itemByHash[ack.ItemIDHash]; ok {
					pending = append(pending, orig)
				}
			}
			return nil
		},
	}

	sh, err := ssqueue.NewCluster(fakeCli, ssqueue.NewMemKV(sys.NewRealClock()), ssqueue.WithClaimBatchSize(8))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	var (
		completed  atomic.Int32
		seenIDsMu  sync.Mutex
		seenIDs    = make(map[string]int, totalItems)
		allDone    = make(chan struct{})
		workerWG   sync.WaitGroup
		startTime  = time.Now()
	)

	rt := queue.QueueScannerRuntime{
		WorkerSemaphore: sem,
		Dispatch: func(ctx context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
			workerWG.Add(1)
			go func() {
				defer workerWG.Done()
				defer sem.Release(1)
				time.Sleep(5 * time.Millisecond)
				seenIDsMu.Lock()
				seenIDs[item.I.ID]++
				seenIDsMu.Unlock()
				if completed.Add(1) == totalItems {
					close(allDone)
				}
			}()
			var zero queue.DispatchedItem
			return zero, nil
		},
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- sh.Run(ctx, rt)
	}()

	select {
	case <-allIdleParked:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for all 15 idle shards to park concurrently")
	}

	select {
	case <-allDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("hot shard starved behind idle shards: completed %d/%d items", completed.Load(), totalItems)
	}
	elapsed := time.Since(startTime)
	require.Less(t, elapsed, time.Second, "all 30 items on 1 hot shard must finish well under 1s (never stalling 5s behind 15 idle shards), took %v", elapsed)

	cancel()
	require.NoError(t, <-runDone)
	workerWG.Wait()

	// Verify all 30 items completed exactly once.
	seenIDsMu.Lock()
	require.Len(t, seenIDs, totalItems)
	for id, cnt := range seenIDs {
		require.Equal(t, 1, cnt, "item %s dispatched %d times", id, cnt)
	}
	seenIDsMu.Unlock()

	// Verify excess items were unclaimed immediately with ParkTTLMS == 0 and ParkWakeAtMS == 0.
	mu.Lock()
	require.NotEmpty(t, unclaimReqs, "expected excess items to be unclaimed when semaphore saturated")
	for _, ur := range unclaimReqs {
		require.Zero(t, ur.ParkTTLMS, "excess items must be unclaimed with ParkTTLMS == 0")
		require.Zero(t, ur.ParkWakeAtMS, "excess items must be unclaimed with ParkWakeAtMS == 0")
	}
	mu.Unlock()

	// Verify strict WorkerSemaphore conservation & zero leaks.
	cur, maxObs, violations := sem.stats()
	require.Zero(t, violations, "WorkerSemaphore violated [0, %d] bounds", semCap)
	require.LessOrEqual(t, maxObs, int64(semCap), "WorkerSemaphore over-subscribed")
	require.Zero(t, cur, "WorkerSemaphore leaked slots")
	require.Equal(t, int64(semCap), sem.Available())

	t.Run("ErrLimitExceeded_backoff_and_ConfirmLease_ambiguous_unclaim", func(t *testing.T) {
		subCtx, subCancel := context.WithCancel(context.Background())
		defer subCancel()

		ptr, ci := makeFakeClaimedItem(t, acctID, envID, fnID, "confirm-ambig-1", 7777, time.Now())
		var (
			attempts    atomic.Int32
			attemptTime []time.Time
			tMu         sync.Mutex
			unclaimed   = make(chan stqueue.UnclaimAndParkReq, 1)
		)

		cli := &fakeClusterQueueClient{
			shardIDsFn: func() []uint32 { return []uint32{42} },
			claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
				n := attempts.Add(1)
				tMu.Lock()
				attemptTime = append(attemptTime, time.Now())
				tMu.Unlock()
				if n == 1 {
					return ssqueue.ClaimWorkResp{}, statestore.ErrLimitExceeded
				}
				if n == 2 {
					return ssqueue.ClaimWorkResp{Pointer: ptr, Items: []stqueue.ClaimedItem{ci}}, nil
				}
				<-ctx.Done()
				return ssqueue.ClaimWorkResp{}, ctx.Err()
			},
			confirmLeaseFn: func(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
				// Simulate ambiguous post-send transport drop during ConfirmLease.
				return 0, io.EOF
			},
			unclaimAndParkFn: func(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
				select {
				case unclaimed <- req:
				default:
				}
				return nil
			},
		}

		subSh, err := ssqueue.NewCluster(cli, ssqueue.NewMemKV(sys.NewRealClock()))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, subSh.Close()) })

		subSem := newAuditingSemaphore(2)
		subRT := queue.QueueScannerRuntime{
			WorkerSemaphore: subSem,
			Dispatch: func(ctx context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
				t.Errorf("Dispatch must not run after ConfirmLease error")
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		done := make(chan error, 1)
		go func() { done <- subSh.Run(subCtx, subRT) }()

		select {
		case ureq := <-unclaimed:
			require.Len(t, ureq.Items, 1)
			require.Equal(t, ci.ItemIDHash, ureq.Items[0].ItemIDHash)
			require.Equal(t, ci.LeaseToken, ureq.Items[0].LeaseToken)
			require.Zero(t, ureq.ParkTTLMS)
			require.Zero(t, ureq.ParkWakeAtMS)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for best-effort unclaim after ambiguous ConfirmLease error")
		}

		subCancel()
		require.NoError(t, <-done)

		tMu.Lock()
		require.GreaterOrEqual(t, len(attemptTime), 2)
		gap := attemptTime[1].Sub(attemptTime[0])
		tMu.Unlock()
		require.GreaterOrEqual(t, gap, 200*time.Millisecond, "ErrLimitExceeded must apply >=250ms jittered backoff, got %v", gap)

		c, _, v := subSem.stats()
		require.Zero(t, v)
		require.Zero(t, c)
	})

	t.Run("dynamic_shard_refresh_adds_and_removes_loops_cleanly", func(t *testing.T) {
		subCtx, subCancel := context.WithCancel(context.Background())
		defer subCancel()

		var (
			shMu         sync.Mutex
			curShards    = []uint32{101}
			shard101Seen = make(chan struct{}, 1)
			shard102Seen = make(chan struct{}, 1)
			shard101Done = make(chan struct{}, 1)
		)

		cli := &fakeClusterQueueClient{
			shardIDsFn: func() []uint32 {
				shMu.Lock()
				defer shMu.Unlock()
				return append([]uint32(nil), curShards...)
			},
			claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
				if req.ShardID == 101 {
					select {
					case shard101Seen <- struct{}{}:
					default:
					}
					<-ctx.Done()
					select {
					case shard101Done <- struct{}{}:
					default:
					}
					return ssqueue.ClaimWorkResp{}, ctx.Err()
				}
				if req.ShardID == 102 {
					select {
					case shard102Seen <- struct{}{}:
					default:
					}
				}
				<-ctx.Done()
				return ssqueue.ClaimWorkResp{}, ctx.Err()
			},
		}

		subSh, err := ssqueue.NewCluster(cli, ssqueue.NewMemKV(sys.NewRealClock()))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, subSh.Close()) })

		subRT := queue.QueueScannerRuntime{
			WorkerSemaphore: newAuditingSemaphore(2),
			Dispatch: func(ctx context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		done := make(chan error, 1)
		go func() { done <- subSh.Run(subCtx, subRT) }()

		select {
		case <-shard101Seen:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for initial shard 101 loop")
		}

		// Replace shard 101 with shard 102: refresh ticker must cancel 101 and start 102.
		shMu.Lock()
		curShards = []uint32{102}
		shMu.Unlock()

		select {
		case <-shard101Done:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for removed shard 101 loop to exit")
		}
		select {
		case <-shard102Seen:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for newly added shard 102 loop to start")
		}

		subCancel()
		require.NoError(t, <-done)
	})
}

// -----------------------------------------------------------------------------
// 2. Dequeue, DebounceUpdate, and Lease under +10s forward executor clock skew
// -----------------------------------------------------------------------------

func TestDequeueAndDebounceUnderExecutorClockSkew(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// Primary clock is at T0; executor clock is +10s ahead of primary clock!
	primaryClk := sim.NewSimClock(base)
	execClk := sim.NewSimClock(base.Add(10 * time.Second))

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(primaryClk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	kv := ssqueue.NewMemKV(primaryClk)
	sh, err := ssqueue.NewCluster(lb, kv,
		ssqueue.WithClock(execClk),
		ssqueue.WithLeaseTTL(5*time.Second),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

	// 1. Enqueue item scheduled at primaryNow + 2s (in the future on primary,
	//    but 8s in the PAST according to executor clock!). Lease MUST still find
	//    and lease it instead of collapsing lookaheadMS to 0.
	jobID := "clock-skew-job-1"
	qi, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          jobID,
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), jobID, queue.KindStart),
	}, primaryClk.Now().Add(2*time.Second), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)

	leaseID, err := sh.Lease(ctx, qi, 5*time.Second, execClk.Now())
	require.NoError(t, err, "Lease must succeed despite +10s forward executor clock skew")
	require.NotNil(t, leaseID)
	qi.LeaseID = leaseID

	// Sanity check: from the skewed executor's local clock perspective, the
	// server-stamped 5s lease expiry (primaryNow + 5s) ALREADY looks expired!
	require.False(t, qi.IsLeased(execClk.Now()), "sanity: executor clock (+10s) is past server 5s expiry")

	// 2. DebounceUpdate MUST consult server-authoritative stored.InProgress via
	//    GetItem and report DebounceUpdateInProgress despite skewed executor clock.
	debounceID := ulid.MustNew(ulid.Timestamp(primaryClk.Now()), nil)
	debouncePayload := []byte(fmt.Sprintf(`{"e":{"ts":%d},"t":0}`, primaryClk.Now().UnixMilli()))
	existing, err := sh.DebounceCreate(ctx, scope, "dbc-key", debounceID, debouncePayload, 30*time.Second)
	require.NoError(t, err)
	require.Nil(t, existing)

	_, status, err := sh.DebounceUpdate(ctx, scope, "dbc-key", debounceID, debouncePayload, 30*time.Second, jobID, execClk.Now(), primaryClk.Now().UnixMilli()+100)
	require.NoError(t, err)
	require.Equal(t, queue.DebounceUpdateInProgress, status, "DebounceUpdate must respect server InProgress under +10s executor clock skew")

	// 3. Dequeue with DequeueMatchItemLease() MUST succeed cleanly because the
	//    lease is still valid on the primary (NO client-clock ErrQueueItemLeaseMismatch!).
	require.NoError(t, sh.Dequeue(ctx, qi, queue.DequeueMatchItemLease()),
		"Dequeue(MatchItemLease) must let primary validate lease token instead of rejecting on skewed executor clock")

	// 4. Verify primary still authoritatively rejects a scavenged/expired lease
	//    with ErrQueueItemLeaseMismatch when the primary clock actually expires it.
	jobID2 := "clock-skew-job-2"
	qi2, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          jobID2,
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), jobID2, queue.KindStart),
	}, primaryClk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)

	leaseID2, err := sh.Lease(ctx, qi2, 5*time.Second, execClk.Now())
	require.NoError(t, err)
	qi2.LeaseID = leaseID2

	// Advance PRIMARY clock past the 5s lease TTL and scavenge.
	primaryClk.Advance(6 * time.Second)
	scavenged, err := sh.Scavenge(ctx, 16)
	require.NoError(t, err)
	require.Equal(t, 1, scavenged)

	require.ErrorIs(t, sh.Dequeue(ctx, qi2, queue.DequeueMatchItemLease()), queue.ErrQueueItemLeaseMismatch)
}

// -----------------------------------------------------------------------------
// 3. Post-send ambiguity: singleton rollback, step2 race, KV acquire, Dequeue retry, Lease confirm
// -----------------------------------------------------------------------------

type hookKVBackend struct {
	ssqueue.KVBackend
	getFn    func(ctx context.Context, key string) (ssqueue.KVEntry, bool, error)
	putFn    func(ctx context.Context, key string, value []byte, ttl time.Duration, expectedVersion int64) (uint64, error)
	deleteFn func(ctx context.Context, key string, expectedVersion int64) error
}

var _ ssqueue.KVListBackend = (*hookKVBackend)(nil)

func (h *hookKVBackend) Get(ctx context.Context, key string) (ssqueue.KVEntry, bool, error) {
	if h.getFn != nil {
		return h.getFn(ctx, key)
	}
	return h.KVBackend.Get(ctx, key)
}

func (h *hookKVBackend) Put(ctx context.Context, key string, value []byte, ttl time.Duration, expectedVersion int64) (uint64, error) {
	if h.putFn != nil {
		return h.putFn(ctx, key, value, ttl, expectedVersion)
	}
	return h.KVBackend.Put(ctx, key, value, ttl, expectedVersion)
}

func (h *hookKVBackend) Delete(ctx context.Context, key string, expectedVersion int64) error {
	if h.deleteFn != nil {
		return h.deleteFn(ctx, key, expectedVersion)
	}
	return h.KVBackend.Delete(ctx, key, expectedVersion)
}

func (h *hookKVBackend) ListPush(ctx context.Context, listKey string, entry []byte) error {
	if lb, ok := h.KVBackend.(ssqueue.KVListBackend); ok {
		return lb.ListPush(ctx, listKey, entry)
	}
	return nil
}

func (h *hookKVBackend) ListPeek(ctx context.Context, listKey string, limit int) ([][]byte, error) {
	if lb, ok := h.KVBackend.(ssqueue.KVListBackend); ok {
		return lb.ListPeek(ctx, listKey, limit)
	}
	return nil, nil
}

func (h *hookKVBackend) ListRemove(ctx context.Context, listKey string, entry []byte) error {
	if lb, ok := h.KVBackend.(ssqueue.KVListBackend); ok {
		return lb.ListRemove(ctx, listKey, entry)
	}
	return nil
}

type ackLeaseHookClient struct {
	ssqueue.QueueClient
	ackLeaseFn func(ctx context.Context, req stqueue.AckLeaseReq) error
}

func (a *ackLeaseHookClient) AckLease(ctx context.Context, req stqueue.AckLeaseReq) error {
	if a.ackLeaseFn != nil {
		return a.ackLeaseFn(ctx, req)
	}
	return a.QueueClient.AckLease(ctx, req)
}

func TestSingletonRollbackAmbiguousPostSendTCPAndStep2Race(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

	t.Run("a_raw_ioEOF_and_DeadlineExceeded_recheck_before_rollback", func(t *testing.T) {
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		var (
			getCalls atomic.Int32
			enqMode  string
		)
		hook := &d11HookQueueClient{
			QueueClient: lb,
			enqueueFn: func(ctx context.Context, req ssqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
				switch enqMode {
				case "commit_then_eof":
					_, err := lb.Enqueue(ctx, req)
					require.NoError(t, err)
					return stqueue.EnqueueResp{}, io.EOF
				case "commit_then_deadline":
					_, err := lb.Enqueue(context.WithoutCancel(ctx), req)
					require.NoError(t, err)
					return stqueue.EnqueueResp{}, context.DeadlineExceeded
				case "drop_before_commit_eof":
					return stqueue.EnqueueResp{}, io.EOF
				case "commit_then_wrapped_arena_full":
					_, enqErr := lb.Enqueue(ctx, req)
					require.NoError(t, enqErr)
					return stqueue.EnqueueResp{}, fmt.Errorf("%w: %w", stqueue.ErrMutationOutcomeUnknown, stqueue.ErrArenaFull)
				case "deterministic_overlay_full":
					return stqueue.EnqueueResp{}, stqueue.ErrOverlayFull
				case "deterministic_not_primary":
					return stqueue.EnqueueResp{}, cluster.ErrNotPrimary
				default:
					return lb.Enqueue(ctx, req)
				}
			},
			getItemFn: func(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
				getCalls.Add(1)
				return lb.GetItem(ctx, req)
			},
		}

		const grace = 30 * time.Second
		sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk),
			ssqueue.WithClock(clk),
			ssqueue.WithSingletonReconcileGrace(grace),
			ssqueue.WithSingletonReconcileInterval(0),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		// Case 1: Committed on server then TCP reply dropped (raw io.EOF) -> lock MUST stay held
		// (Option 1 never rolls back inline on ambiguous errors, and reconciler keeps it held while active).
		enqMode = "commit_then_eof"
		run1 := ulid.Make()
		item1 := makeItem(acctID, envID, fnID, run1, "sgl-eof-committed", queue.KindStart)
		item1.Singleton = &queue.Singleton{Key: "k-eof-committed"}
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "sgl-eof-committed", FunctionID: fnID, WorkspaceID: envID, Data: item1,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, io.EOF)
		owner, err := sh.SingletonGetRunID(ctx, scope, "k-eof-committed")
		require.NoError(t, err)
		require.NotNil(t, owner, "singleton lock must NOT be rolled back when item committed before io.EOF")
		require.Equal(t, run1, *owner)

		// Case 2: Committed on server then caller ctx hit DeadlineExceeded -> lock MUST stay held!
		enqMode = "commit_then_deadline"
		run2 := ulid.Make()
		item2 := makeItem(acctID, envID, fnID, run2, "sgl-deadline-committed", queue.KindStart)
		item2.Singleton = &queue.Singleton{Key: "k-deadline-committed"}
		expiredCtx, cancelExpired := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		defer cancelExpired()
		_, err = sh.EnqueueItem(expiredCtx, queue.QueueItem{
			ID: "sgl-deadline-committed", FunctionID: fnID, WorkspaceID: envID, Data: item2,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		owner2, err := sh.SingletonGetRunID(ctx, scope, "k-deadline-committed")
		require.NoError(t, err)
		require.NotNil(t, owner2, "singleton lock must NOT be rolled back when item committed before DeadlineExceeded")
		require.Equal(t, run2, *owner2)

		// Case 3: Dropped BEFORE commit with io.EOF (Option 1):
		// Lock is NOT rolled back inline on ambiguous io.EOF; Pass 1 + advancing
		// clock past reconcileGrace + Pass 2 (ReconcileSingletons) releases it cleanly
		// once OutstandingJobCount == 0 (while committed k-eof-committed & k-deadline-committed remain held!).
		enqMode = "drop_before_commit_eof"
		run3 := ulid.Make()
		item3 := makeItem(acctID, envID, fnID, run3, "sgl-eof-absent", queue.KindStart)
		item3.Singleton = &queue.Singleton{Key: "k-eof-absent"}
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "sgl-eof-absent", FunctionID: fnID, WorkspaceID: envID, Data: item3,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, io.EOF)
		owner3, err := sh.SingletonGetRunID(ctx, scope, "k-eof-absent")
		require.NoError(t, err)
		require.NotNil(t, owner3, "Option 1: ambiguous io.EOF must NOT roll back singleton lock inline")
		require.Equal(t, run3, *owner3)

		// Pass 1 marks emptySinceMS without releasing yet.
		rel, err := sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Zero(t, rel)
		owner3, err = sh.SingletonGetRunID(ctx, scope, "k-eof-absent")
		require.NoError(t, err)
		require.NotNil(t, owner3)

		// Advance past reconcileGrace -> Pass 2 releases k-eof-absent cleanly!
		clk.Advance(grace)
		rel, err = sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, rel)
		owner3, err = sh.SingletonGetRunID(ctx, scope, "k-eof-absent")
		require.NoError(t, err)
		require.Nil(t, owner3, "ReconcileSingletons must release orphaned singleton after Pass 1 + grace + Pass 2")

		// Committed runs MUST still hold their locks after ReconcileSingletons!
		owner, err = sh.SingletonGetRunID(ctx, scope, "k-eof-committed")
		require.NoError(t, err)
		require.NotNil(t, owner)
		require.Equal(t, run1, *owner)
		owner2, err = sh.SingletonGetRunID(ctx, scope, "k-deadline-committed")
		require.NoError(t, err)
		require.NotNil(t, owner2)
		require.Equal(t, run2, *owner2)

		// Case 4: Wrapped ErrMutationOutcomeUnknown + ErrArenaFull MUST NOT match
		// the deterministic pre-commit allowlist (must NOT roll back inline!).
		enqMode = "commit_then_wrapped_arena_full"
		runW := ulid.Make()
		itW := makeItem(acctID, envID, fnID, runW, "sgl-wrapped-arena-full", queue.KindStart)
		itW.Singleton = &queue.Singleton{Key: "k-wrapped-arena-full"}
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "sgl-wrapped-arena-full", FunctionID: fnID, WorkspaceID: envID, Data: itW,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, stqueue.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, err, stqueue.ErrArenaFull)
		ownerW, err := sh.SingletonGetRunID(ctx, scope, "k-wrapped-arena-full")
		require.NoError(t, err)
		require.NotNil(t, ownerW, "singleton lock must NOT be rolled back on wrapped ErrMutationOutcomeUnknown+ErrArenaFull")
		require.Equal(t, runW, *ownerW)

		// Case 5: Deterministic pre-commit rejection (ErrOverlayFull / ErrNotPrimary) skips GetItem and rolls back!
		for _, tc := range []struct {
			mode string
			key  string
			want error
		}{
			{"deterministic_overlay_full", "k-overlay", stqueue.ErrOverlayFull},
			{"deterministic_not_primary", "k-notprimary", cluster.ErrNotPrimary},
		} {
			enqMode = tc.mode
			beforeGets := getCalls.Load()
			runD := ulid.Make()
			itD := makeItem(acctID, envID, fnID, runD, "sgl-"+tc.key, queue.KindStart)
			itD.Singleton = &queue.Singleton{Key: tc.key}
			_, err = sh.EnqueueItem(ctx, queue.QueueItem{
				ID: "sgl-" + tc.key, FunctionID: fnID, WorkspaceID: envID, Data: itD,
			}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, beforeGets, getCalls.Load(), "deterministic pre-commit error %v must skip GetItem", tc.want)
			ownerD, err := sh.SingletonGetRunID(ctx, scope, tc.key)
			require.NoError(t, err)
			require.Nil(t, ownerD)
		}
	})

	t.Run("b_step1_completed_step2_active_does_not_rollback_singleton", func(t *testing.T) {
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		runID := ulid.Make()
		step2Enqueued := false
		hook := &d11HookQueueClient{
			QueueClient: lb,
			enqueueFn: func(ctx context.Context, req ssqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
				if !step2Enqueued {
					// Simulate: step1 committed, ran, completed (so GetItem(step1) returns ErrNotFound),
					// and enqueued step2 for the SAME runID — all before step1's client received io.EOF!
					step2Enqueued = true
					step2QI := queue.QueueItem{
						ID:          "step-2",
						AtMS:        clk.NowMS(),
						WallTimeMS:  clk.NowMS(),
						FunctionID:  fnID,
						WorkspaceID: envID,
						Data:        makeItem(acctID, envID, fnID, runID, "step-2", queue.KindEdge),
					}
					payload, encErr := ssqueue.EncodeQueueItem(step2QI)
					require.NoError(t, encErr)
					_, enqErr := lb.Enqueue(ctx, stqueue.EnqueueReq{
						Pointer: ssqueue.DefaultBucketKeyForItem(step2QI).PointerKey(),
						ItemID:  []byte("step-2"),
						GroupID: runID,
						AtMS:    clk.NowMS(),
						Payload: payload,
					})
					require.NoError(t, enqErr)
					return stqueue.EnqueueResp{}, io.EOF
				}
				return lb.Enqueue(ctx, req)
			},
		}

		sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		step1 := makeItem(acctID, envID, fnID, runID, "step-1", queue.KindStart)
		step1.Singleton = &queue.Singleton{Key: "k-step2-race"}
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "step-1", FunctionID: fnID, WorkspaceID: envID, Data: step1,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, io.EOF)

		// step1 is absent, but step2 is active (OutstandingJobCount == 1), so
		// the singleton lock MUST NOT be rolled back!
		owner, err := sh.SingletonGetRunID(ctx, scope, "k-step2-race")
		require.NoError(t, err)
		require.NotNil(t, owner, "singleton lock must NOT be rolled back while step2 is active for runID")
		require.Equal(t, runID, *owner)
	})

	t.Run("c_acquireSingleton_recovers_on_ambiguous_KV_Put_error", func(t *testing.T) {
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		baseKV := ssqueue.NewMemKV(clk)
		var dropFirstPut atomic.Bool
		dropFirstPut.Store(true)

		kv := &hookKVBackend{
			KVBackend: baseKV,
			putFn: func(ctx context.Context, key string, value []byte, ttl time.Duration, expectedVersion int64) (uint64, error) {
				if key == "sgl:lock:k-kv-ambig" && expectedVersion == 0 && dropFirstPut.CompareAndSwap(true, false) {
					// Commit the NX Put (with no TTL!) to backing KV, then fail with ambiguous io.EOF.
					_, putErr := baseKV.Put(context.WithoutCancel(ctx), key, value, ttl, expectedVersion)
					require.NoError(t, putErr)
					return 0, io.EOF
				}
				return baseKV.Put(ctx, key, value, ttl, expectedVersion)
			},
		}

		const grace = 30 * time.Second
		sh, err := ssqueue.NewCluster(lb, kv,
			ssqueue.WithClock(clk),
			ssqueue.WithSingletonReconcileGrace(grace),
			ssqueue.WithSingletonReconcileInterval(0),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		run1 := ulid.Make()
		it1 := makeItem(acctID, envID, fnID, run1, "kv-ambig-1", queue.KindStart)
		it1.Singleton = &queue.Singleton{Key: "k-kv-ambig"}
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "kv-ambig-1", FunctionID: fnID, WorkspaceID: envID, Data: it1,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, io.EOF)

		// Option 1 (N3c): ambiguous KV Put does NOT delete lockKey blindly inline;
		// instead it records on sgl:active so ReconcileSingletons cleans it up safely
		// after Pass 1 + grace + Pass 2.
		owner, err := sh.SingletonGetRunID(ctx, scope, "k-kv-ambig")
		require.NoError(t, err)
		require.NotNil(t, owner)
		require.Equal(t, run1, *owner)

		rel, err := sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Zero(t, rel)
		clk.Advance(grace)
		rel, err = sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, rel)

		owner, err = sh.SingletonGetRunID(ctx, scope, "k-kv-ambig")
		require.NoError(t, err)
		require.Nil(t, owner, "sgl:lock:<key> must be released by ReconcileSingletons after ambiguous KV Put error")

		// A new run can now acquire k-kv-ambig cleanly!
		run2 := ulid.Make()
		it2 := makeItem(acctID, envID, fnID, run2, "kv-ambig-2", queue.KindStart)
		it2.Singleton = &queue.Singleton{Key: "k-kv-ambig"}
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "kv-ambig-2", FunctionID: fnID, WorkspaceID: envID, Data: it2,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		// Also verify: if run2 already owns k-kv-ambig and a step-2 Put hits an
		// ambiguous io.EOF, run2's active lock MUST NOT be deleted (inline OR by reconciler)!
		kv.putFn = func(ctx context.Context, key string, value []byte, ttl time.Duration, expectedVersion int64) (uint64, error) {
			if key == "sgl:lock:k-kv-ambig" && expectedVersion == 0 {
				return 0, io.EOF
			}
			return baseKV.Put(ctx, key, value, ttl, expectedVersion)
		}
		it2Step2 := makeItem(acctID, envID, fnID, run2, "kv-ambig-2-step2", queue.KindEdge)
		it2Step2.Singleton = &queue.Singleton{Key: "k-kv-ambig"}
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "kv-ambig-2-step2", FunctionID: fnID, WorkspaceID: envID, Data: it2Step2,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, io.EOF)
		rel, err = sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Zero(t, rel)
		clk.Advance(grace * 2)
		rel, err = sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Zero(t, rel)
		ownerAfter, err := sh.SingletonGetRunID(ctx, scope, "k-kv-ambig")
		require.NoError(t, err)
		require.NotNil(t, ownerAfter)
		require.Equal(t, run2, *ownerAfter, "step-2 ambiguous Put must not delete an already-owned active singleton lock")
	})

	t.Run("d_Dequeue_retry_hitting_ErrInvalidLease_after_item_deleted_releases_singleton", func(t *testing.T) {
		for _, matchLease := range []bool{true, false} {
			name := "unmatched"
			if matchLease {
				name = "MatchItemLease"
			}
			t.Run(name, func(t *testing.T) {
				lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, lb.Close()) })

				var dropAckReply atomic.Bool
				dropAckReply.Store(true)

				hook := &ackLeaseHookClient{
					QueueClient: lb,
					ackLeaseFn: func(ctx context.Context, req stqueue.AckLeaseReq) error {
						if dropAckReply.CompareAndSwap(true, false) {
							// First AckLease commits on the server, then loses its TCP reply!
							require.NoError(t, lb.AckLease(ctx, req))
							return io.EOF
						}
						// Second attempt hits real ErrInvalidLease because item is already gone.
						return lb.AckLease(ctx, req)
					},
				}

				sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, sh.Close()) })

				runID := ulid.Make()
				sglKey := "k-deq-retry-" + name
				it := makeItem(acctID, envID, fnID, runID, "deq-retry-"+name, queue.KindStart)
				it.Singleton = &queue.Singleton{Key: sglKey}
				qi, err := sh.EnqueueItem(ctx, queue.QueueItem{
					ID: "deq-retry-" + name, FunctionID: fnID, WorkspaceID: envID, Data: it,
				}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
				require.NoError(t, err)

				lid, err := sh.Lease(ctx, qi, 10*time.Second, clk.Now())
				require.NoError(t, err)
				qi.LeaseID = lid

				var opts []queue.DequeueOptionFn
				if matchLease {
					opts = append(opts, queue.DequeueMatchItemLease())
				}

				// Attempt 1: AckLease committed, reply lost (io.EOF), singleton still held!
				require.ErrorIs(t, sh.Dequeue(ctx, qi, opts...), io.EOF)
				ownerBefore, err := sh.SingletonGetRunID(ctx, scope, sglKey)
				require.NoError(t, err)
				require.NotNil(t, ownerBefore)

				// Attempt 2: AckLease returns ErrInvalidLease because item is already deleted;
				// Dequeue MUST check GetItem -> ErrNotFound and release the singleton lock!
				err = sh.Dequeue(ctx, qi, opts...)
				if matchLease {
					require.ErrorIs(t, err, queue.ErrQueueItemLeaseMismatch)
				} else {
					require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
				}

				ownerAfter, err := sh.SingletonGetRunID(ctx, scope, sglKey)
				require.NoError(t, err)
				require.Nil(t, ownerAfter, "singleton lock must be released on Dequeue retry after item already acked")
			})
		}
	})

	t.Run("e_Lease_ambiguous_ConfirmLease_unclaims_matched_item", func(t *testing.T) {
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		var failConfirm atomic.Bool
		failConfirm.Store(true)
		hook := &d11HookQueueClient{
			QueueClient: lb,
			confirmLeaseFn: func(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
				if failConfirm.CompareAndSwap(true, false) {
					// ConfirmLease actually commits with long TTL, then drops reply!
					_, cerr := lb.ConfirmLease(ctx, req)
					require.NoError(t, cerr)
					return 0, io.EOF
				}
				return lb.ConfirmLease(ctx, req)
			},
		}

		sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		qi, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "lease-confirm-ambig", FunctionID: fnID, WorkspaceID: envID,
			Data: makeItem(acctID, envID, fnID, ulid.Make(), "lease-confirm-ambig", queue.KindStart),
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		_, err = sh.Lease(ctx, qi, time.Minute, clk.Now())
		require.ErrorIs(t, err, io.EOF)

		// Because Lease best-effort unclaimed matched on ambiguous ConfirmLease error,
		// the item is immediately unleased and can be leased again right away!
		lid, err := sh.Lease(ctx, qi, 10*time.Second, clk.Now())
		require.NoError(t, err, "item must not be orphaned with a 1-minute confirmed lease after ambiguous ConfirmLease error")
		require.NotNil(t, lid)
	})

	t.Run("f_maybeReleaseSingletonForRun_deletes_lockKey_before_runKey_and_retries_transient_errors", func(t *testing.T) {
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		baseKV := ssqueue.NewMemKV(clk)
		var (
			mu            sync.Mutex
			deleteOrder   []string
			lockDelFails  int
			lockDelBudget = 2 // fail first 2 Delete(lockKey) attempts transiently
		)
		kv := &hookKVBackend{
			KVBackend: baseKV,
			deleteFn: func(ctx context.Context, key string, expectedVersion int64) error {
				mu.Lock()
				deleteOrder = append(deleteOrder, key)
				if key == "sgl:lock:k-release-order" && lockDelFails < lockDelBudget {
					lockDelFails++
					mu.Unlock()
					return io.EOF
				}
				mu.Unlock()
				return baseKV.Delete(ctx, key, expectedVersion)
			},
		}

		sh, err := ssqueue.NewCluster(lb, kv, ssqueue.WithClock(clk))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		runID := ulid.Make()
		it := makeItem(acctID, envID, fnID, runID, "sgl-release-order-job", queue.KindStart)
		it.Singleton = &queue.Singleton{Key: "k-release-order"}
		qi, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "sgl-release-order-job", FunctionID: fnID, WorkspaceID: envID, Data: it,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		lid, err := sh.Lease(ctx, qi, 10*time.Second, clk.Now())
		require.NoError(t, err)
		qi.LeaseID = lid

		require.NoError(t, sh.Dequeue(ctx, qi, queue.DequeueMatchItemLease()))

		// Lock must be released despite 2 transient Delete(lockKey) failures.
		owner, err := sh.SingletonGetRunID(ctx, scope, "k-release-order")
		require.NoError(t, err)
		require.Nil(t, owner, "singleton lock must be released after transient KV Delete retries")

		// Verify sgl:lock: was attempted and succeeded BEFORE sgl:run: was deleted!
		mu.Lock()
		order := append([]string(nil), deleteOrder...)
		mu.Unlock()
		require.Len(t, order, 4, "expected 3 lockKey attempts (2 fails + 1 success) followed by 1 runKey delete, got %v", order)
		require.Equal(t, "sgl:lock:k-release-order", order[0])
		require.Equal(t, "sgl:lock:k-release-order", order[1])
		require.Equal(t, "sgl:lock:k-release-order", order[2])
		require.Equal(t, "sgl:run:"+runID.String(), order[3])
	})
}

// -----------------------------------------------------------------------------
// 4. Multi-shard run with system-queue items (job-promote) + custom bucketFn
// -----------------------------------------------------------------------------

func TestMultiShardRunWithSystemQueueItemsAndBucketFn(t *testing.T) {
	tc := newSSQueueTCPCluster(t, 3, 1, 2, 2)
	ctx := tc.ctx

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 2)

	// Find which queue shard owns the "job-promote" system queue, then pick a
	// regular FunctionID that routes to the OTHER queue shard!
	sysQueueName := "job-promote"
	sysRoute, ok := tbl.RouteQueueGroup(ssqueue.SystemScopeID(sysQueueName))
	require.True(t, ok)
	shardB := sysRoute.ShardID
	var shardA uint32
	for _, sid := range tbl.QueueShardIDs {
		if sid != shardB {
			shardA = sid
			break
		}
	}
	require.NotZero(t, shardA)
	require.NotEqual(t, shardA, shardB)

	fnID := findUUIDForQueueShard(t, tbl, shardA, 4242)
	acctID, envID := uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

	sh, err := ssqueue.NewCluster(
		ssqueue.NewClusterQueueClient(tc.client),
		ssqueue.NewClusterKVBackend(tc.client),
		ssqueue.WithClock(tc.clk),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	// Enqueue BOTH a regular function item (on shardA) AND a system-queue item
	// ("job-promote", on shardB) sharing the EXACT same RunID!
	runID := ulid.Make()
	now := tc.clk.Now()

	_, err = sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          "run-regular-item",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, runID, "run-regular-item", queue.KindEdge),
	}, now, queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)

	sysItem := makeItem(acctID, envID, fnID, runID, "run-sys-promote-item", queue.KindJobPromote)
	sysItem.QueueName = &sysQueueName
	_, err = sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          "run-sys-promote-item",
		FunctionID:  fnID,
		WorkspaceID: envID,
		QueueName:   &sysQueueName,
		Data:        sysItem,
	}, now.Add(time.Millisecond), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)

	// 1. OutstandingJobCount MUST see BOTH items across shardA and shardB.
	cnt, err := sh.OutstandingJobCount(ctx, scope, runID)
	require.NoError(t, err)
	require.Equal(t, 2, cnt, "OutstandingJobCount must fan out and include system-queue items on other shards")

	// 2. ItemsByRunID & RunJobs & InspectRun MUST return BOTH items.
	byRun, err := sh.ItemsByRunID(ctx, scope, runID)
	require.NoError(t, err)
	require.Len(t, byRun, 2)
	gotIDs := []string{byRun[0].ID, byRun[1].ID}
	require.ElementsMatch(t, []string{"run-regular-item", "run-sys-promote-item"}, gotIDs)

	jobs, err := sh.RunJobs(ctx, scope, runID, 10, 0)
	require.NoError(t, err)
	require.Len(t, jobs, 2)

	inspRun, err := sh.InspectRun(ctx, runID)
	require.NoError(t, err)
	require.Len(t, inspRun.Items, 2)

	// 3. CancelGroup MUST cancel BOTH items (regular on shardA AND job-promote on shardB).
	require.NoError(t, sh.CancelGroup(ctx, runID, scope))
	cntAfter, err := sh.OutstandingJobCount(ctx, scope, runID)
	require.NoError(t, err)
	require.Zero(t, cntAfter, "CancelGroup must cancel system-queue items on other shards too")

	// 4. Custom WithBucketFunc: remap fnA -> customL4 (on shardB, different from fnA's default shardA!)
	//    and test shared bucket with fnB as well!
	t.Run("custom_bucketFn_routing", func(t *testing.T) {
		fnA := findUUIDForQueueShard(t, tbl, shardA, 5001)
		fnB := findUUIDForQueueShard(t, tbl, shardA, 5002)
		sharedCustomL4 := findUUIDForQueueShard(t, tbl, shardB, 6001)

		scopeA := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnA}
		scopeB := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnB}

		// Remap fnA -> sharedCustomL4 (on shardB), keep fnB on its own L4 (on shardA).
		// Also test a separate fnC sharing sharedCustomL4 with fnA to prove BulkCancel /
		// PartitionSize / ItemsByPartition filter cleanly by FunctionID!
		fnC := findUUIDForQueueShard(t, tbl, shardA, 5003)
		scopeC := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnC}

		shCustom, err := ssqueue.NewCluster(
			ssqueue.NewClusterQueueClient(tc.client),
			ssqueue.NewClusterKVBackend(tc.client),
			ssqueue.WithClock(tc.clk),
			ssqueue.WithBucketFunc(func(_ context.Context, qi queue.QueueItem, def ssqueue.BucketKey) ssqueue.BucketKey {
				if qi.FunctionID == fnA || qi.FunctionID == fnC {
					def.Scope.L4 = [16]byte(sharedCustomL4)
				}
				return def
			}),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, shCustom.Close()) })

		t0 := tc.clk.Now()
		runA1 := ulid.MustNew(ulid.Timestamp(t0.Add(10*time.Second)), crand.Reader)
		runA2 := ulid.MustNew(ulid.Timestamp(t0.Add(30*time.Second)), crand.Reader)
		runC1 := ulid.MustNew(ulid.Timestamp(t0.Add(10*time.Second)), crand.Reader)
		runB1 := ulid.MustNew(ulid.Timestamp(t0.Add(10*time.Second)), crand.Reader)

		for _, entry := range []struct {
			id    string
			fn    uuid.UUID
			runID ulid.ULID
		}{
			{"bf-a1", fnA, runA1},
			{"bf-a2", fnA, runA2},
			{"bf-c1", fnC, runC1},
			{"bf-b1", fnB, runB1},
		} {
			_, err := shCustom.EnqueueItem(ctx, queue.QueueItem{
				ID:          entry.id,
				FunctionID:  entry.fn,
				WorkspaceID: envID,
				Data:        makeItem(acctID, envID, entry.fn, entry.runID, entry.id, queue.KindEdge),
			}, t0, queue.EnqueueOpts{PassthroughJobId: true})
			require.NoError(t, err)
		}

		// PartitionSize and ItemsByPartition must find fnA on shardB and NOT include fnC (same custom L4) or fnB!
		szA, err := shCustom.PartitionSize(ctx, scopeA, fnA.String(), time.Time{})
		require.NoError(t, err)
		require.Equal(t, int64(2), szA)

		szC, err := shCustom.PartitionSize(ctx, scopeC, fnC.String(), time.Time{})
		require.NoError(t, err)
		require.Equal(t, int64(1), szC)

		seqA, err := shCustom.ItemsByPartition(ctx, scopeA, fnA.String(), time.Time{}, time.Time{})
		require.NoError(t, err)
		var gotA []string
		for it := range seqA {
			gotA = append(gotA, it.ID)
		}
		require.ElementsMatch(t, []string{"bf-a1", "bf-a2"}, gotA)

		// PauseFunction / UnpauseFunction must pause & unpause the remapped custom L4 without pausing fnB!
		require.NoError(t, shCustom.PauseFunction(ctx, scopeA))
		pausedCustom, err := shCustom.IsScopePaused(ctx, stqueue.ScopeLevelL4, [16]byte(sharedCustomL4))
		require.NoError(t, err)
		require.True(t, pausedCustom, "PauseFunction must pause remapped custom L4")
		pausedB, err := shCustom.IsScopePaused(ctx, stqueue.ScopeLevelL4, [16]byte(fnB))
		require.NoError(t, err)
		require.False(t, pausedB, "PauseFunction for fnA must not pause unrelated fnB")

		require.NoError(t, shCustom.UnpauseFunction(ctx, scopeA))
		pausedCustomAfter, err := shCustom.IsScopePaused(ctx, stqueue.ScopeLevelL4, [16]byte(sharedCustomL4))
		require.NoError(t, err)
		require.False(t, pausedCustomAfter, "UnpauseFunction must unpause remapped custom L4")

		// BulkCancel for fnA in [t0+5s, t0+20s] MUST cancel bf-a1 ONLY — keeping bf-a2 (outside window),
		// bf-c1 (different FunctionID on the SAME sharedCustomL4!), and bf-b1!
		require.NoError(t, shCustom.BulkCancel(ctx, fnA, t0.Add(5*time.Second), t0.Add(20*time.Second)))

		szAAfter, err := shCustom.PartitionSize(ctx, scopeA, fnA.String(), time.Time{})
		require.NoError(t, err)
		require.Equal(t, int64(1), szAAfter, "BulkCancel must cancel bf-a1 and preserve bf-a2")

		cntA1, err := shCustom.OutstandingJobCount(ctx, scopeA, runA1)
		require.NoError(t, err)
		require.Zero(t, cntA1)
		cntA2, err := shCustom.OutstandingJobCount(ctx, scopeA, runA2)
		require.NoError(t, err)
		require.Equal(t, 1, cntA2)
		cntC1, err := shCustom.OutstandingJobCount(ctx, scopeC, runC1)
		require.NoError(t, err)
		require.Equal(t, 1, cntC1, "BulkCancel for fnA must not cancel fnC sharing the custom L4 bucket")
		cntB1, err := shCustom.OutstandingJobCount(ctx, scopeB, runB1)
		require.NoError(t, err)
		require.Equal(t, 1, cntB1)
	})
}

// -----------------------------------------------------------------------------
// 5. PeekPointer keyset cursor pagination on 20 tied-timestamp items (Truncated: 3/page)
// -----------------------------------------------------------------------------

func TestPeekPointerTruncatedTiedTimestampNoSkips(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

	lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	var (
		mu       sync.Mutex
		peekReqs []stqueue.PeekPointerReq
	)
	hook := &d11HookQueueClient{
		QueueClient: lb,
		peekPointerFn: func(ctx context.Context, req stqueue.PeekPointerReq) (stqueue.PeekPointerResp, error) {
			mu.Lock()
			peekReqs = append(peekReqs, req)
			mu.Unlock()
			full, err := lb.PeekPointer(ctx, req)
			if err != nil {
				return stqueue.PeekPointerResp{}, err
			}
			// Simulate wire ceiling truncating to at most 3 items per page.
			if len(full.Items) > 3 {
				return stqueue.PeekPointerResp{
					Items:     full.Items[:3],
					Truncated: true,
				}, nil
			}
			return full, nil
		},
	}

	sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	const totalItems = 20
	tiedAt := clk.Now()
	var samplePtr stqueue.PointerKey
	for i := range totalItems {
		id := fmt.Sprintf("tied-%02d", i)
		qi, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID:          id,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, ulid.Make(), id, queue.KindEdge),
		}, tiedAt, queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)
		samplePtr = ssqueue.DefaultBucketKeyForItem(qi).PointerKey()
	}

	// 1. ItemsByPartition (forEachPointerStoredItemWithBatch) MUST yield ALL 20
	//    tied-timestamp items with zero skips and zero duplicates!
	seq, err := sh.ItemsByPartition(ctx, scope, fnID.String(), time.Time{}, time.Time{})
	require.NoError(t, err)
	seen := make(map[string]int, totalItems)
	for it := range seq {
		seen[it.ID]++
	}
	require.Len(t, seen, totalItems, "must yield all %d tied-timestamp items with zero skips", totalItems)
	for id, cnt := range seen {
		require.Equal(t, 1, cnt, "item %s yielded %d times (expected 1)", id, cnt)
	}

	// Verify keyset cursor progressed cleanly across pages (ceil(20/3) = 7 pages).
	mu.Lock()
	require.Equal(t, 7, len(peekReqs), "expected exactly 7 pages for 20 items @ 3/page")
	require.False(t, peekReqs[0].HasAfterCursor)
	for p := 1; p < len(peekReqs); p++ {
		require.True(t, peekReqs[p].HasAfterCursor, "page %d must set HasAfterCursor", p)
		require.Equal(t, tiedAt.UnixMilli(), peekReqs[p].AfterAtMS)
		require.Equal(t, tiedAt.UnixMilli(), peekReqs[p].FromMS)
		require.False(t, peekReqs[p].AfterItemIDHash.IsZero())
	}
	mu.Unlock()

	// 2. Diagnostics PeekBucket (peekDecodedBucket) MUST also yield ALL 20 items!
	peekResp, err := sh.PeekBucket(ctx, ssqueue.PeekBucketReq{
		Pointer: &samplePtr,
		Limit:   totalItems,
	})
	require.NoError(t, err)
	require.Len(t, peekResp.Items, totalItems)
	seenDiag := make(map[string]int, totalItems)
	for _, it := range peekResp.Items {
		seenDiag[it.ID]++
	}
	require.Len(t, seenDiag, totalItems)
}

// -----------------------------------------------------------------------------
// 6. Additional targeted regressions: bounded EWMA map & PartitionRequeue error propagation
// -----------------------------------------------------------------------------

type parkFailQueueClient struct {
	ssqueue.QueueClient
	parkErr error
}

func (p *parkFailQueueClient) ParkBucket(ctx context.Context, req stqueue.ParkBucketReq) error {
	return p.parkErr
}

func TestShardEWMABoundedAndPartitionRequeuePropagatesError(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	parkErr := errors.New("simulated park failure")
	sh, err := ssqueue.NewCluster(&parkFailQueueClient{QueueClient: lb, parkErr: parkErr}, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	// 1. Bounded EWMA: inserting > 16,384 unique FunctionIDs evicts the oldest
	//    and keeps the most recent entries.
	firstID := uuid.New()
	require.NoError(t, sh.SetPeekEWMA(ctx, &firstID, 42))
	var lastID uuid.UUID
	for i := range 17_000 {
		id := uuid.New()
		lastID = id
		require.NoError(t, sh.SetPeekEWMA(ctx, &id, int64(i+1)))
	}
	evictedVal, err := sh.PeekEWMA(ctx, firstID)
	require.NoError(t, err)
	require.Zero(t, evictedVal, "oldest EWMA entry must be evicted once cap is exceeded")
	keptVal, err := sh.PeekEWMA(ctx, lastID)
	require.NoError(t, err)
	require.Equal(t, int64(17_000), keptVal, "newest EWMA entry must be retained")

	// 2. PartitionRequeue MUST propagate ParkBucket errors instead of discarding them.
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	_, err = sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          "park-err-item",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "park-err-item", queue.KindStart),
	}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)

	part := &queue.QueuePartition{
		ID:         fnID.String(),
		AccountID:  acctID,
		EnvID:      &envID,
		FunctionID: &fnID,
	}
	err = sh.PartitionRequeue(ctx, part, clk.Now().Add(time.Minute), true)
	require.ErrorIs(t, err, parkErr, "PartitionRequeue must propagate ParkBucket error")
}
