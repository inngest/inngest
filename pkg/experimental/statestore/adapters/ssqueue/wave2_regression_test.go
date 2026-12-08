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
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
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
		numShards  = 16
		hotShardID = uint32(16)
		totalItems = 30
		semCap     = 4 // intentionally much smaller than numShards (4 < 16)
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
		completed atomic.Int32
		seenIDsMu sync.Mutex
		seenIDs   = make(map[string]int, totalItems)
		allDone   = make(chan struct{})
		workerWG  sync.WaitGroup
		startTime = time.Now()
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
// 3. Atomic singleton lifecycle, ambiguous retries, cold cancels, Lease confirm
// -----------------------------------------------------------------------------

type hookKVBackend struct {
	ssqueue.KVBackend
	getFn    func(ctx context.Context, key string) (ssqueue.KVEntry, bool, error)
	putFn    func(ctx context.Context, key string, value []byte, ttl time.Duration, expectedVersion int64) (uint64, error)
	deleteFn func(ctx context.Context, key string, expectedVersion int64) error
}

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

func TestAtomicSingletonLifecycleAndAmbiguousRetries(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

	t.Run("a_concurrent_conflict_step1_to_step2_requeue_and_release", func(t *testing.T) {
		sh, err := ssqueue.NewEmbedded("", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		run1 := ulid.Make()
		run2 := ulid.Make()
		sglKey := "atomic-step-lifecycle"

		// Step 1 acquires singleton lock for run1.
		it1 := makeItem(acctID, envID, fnID, run1, "step-1", queue.KindStart)
		it1.Singleton = &queue.Singleton{Key: sglKey}
		qi1, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "step-1", FunctionID: fnID, WorkspaceID: envID, Data: it1,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		// Competing run2 fails with ErrQueueItemSingletonExists.
		it2Conflict := makeItem(acctID, envID, fnID, run2, "run2-step-1", queue.KindStart)
		it2Conflict.Singleton = &queue.Singleton{Key: sglKey}
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "run2-step-1", FunctionID: fnID, WorkspaceID: envID, Data: it2Conflict,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, queue.ErrQueueItemSingletonExists)

		// Enqueue Step 2 for run1 (no Singleton field, non-system item -> automatically tracked!).
		itStep2 := makeItem(acctID, envID, fnID, run1, "step-2", queue.KindEdge)
		qi2, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "step-2", FunctionID: fnID, WorkspaceID: envID, Data: itStep2,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		// Lease & Requeue Step 1 -> lock MUST stay held!
		lid1, err := sh.Lease(ctx, qi1, 10*time.Second, clk.Now())
		require.NoError(t, err)
		qi1.LeaseID = lid1
		require.NoError(t, sh.Requeue(ctx, qi1, clk.Now()))
		owner, err := sh.SingletonGetRunID(ctx, scope, sglKey)
		require.NoError(t, err)
		require.NotNil(t, owner)
		require.Equal(t, run1, *owner)

		// Re-lease & Dequeue Step 1 -> lock MUST stay held because Step 2 is still live!
		lid1b, err := sh.Lease(ctx, qi1, 10*time.Second, clk.Now())
		require.NoError(t, err)
		qi1.LeaseID = lid1b
		require.NoError(t, sh.Dequeue(ctx, qi1, queue.DequeueMatchItemLease()))
		owner, err = sh.SingletonGetRunID(ctx, scope, sglKey)
		require.NoError(t, err)
		require.NotNil(t, owner, "singleton lock must stay held while Step 2 is active")
		require.Equal(t, run1, *owner)

		// Lease & Dequeue Step 2 -> lock MUST be atomically released!
		lid2, err := sh.Lease(ctx, qi2, 10*time.Second, clk.Now())
		require.NoError(t, err)
		qi2.LeaseID = lid2
		require.NoError(t, sh.Dequeue(ctx, qi2, queue.DequeueMatchItemLease()))
		owner, err = sh.SingletonGetRunID(ctx, scope, sglKey)
		require.NoError(t, err)
		require.Nil(t, owner, "singleton lock must release atomically once Step 2 dequeues")

		// Run 2 can now acquire sglKey cleanly.
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "run2-step-1", FunctionID: fnID, WorkspaceID: envID, Data: it2Conflict,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)
		owner, err = sh.SingletonGetRunID(ctx, scope, sglKey)
		require.NoError(t, err)
		require.NotNil(t, owner)
		require.Equal(t, run2, *owner)
	})

	t.Run("b_cold_cancels_and_remove_queue_item_release_singleton_atomically", func(t *testing.T) {
		dir := t.TempDir()
		sh, err := ssqueue.NewEmbedded(dir,
			ssqueue.WithClock(clk),
			ssqueue.WithMaintenanceInterval(time.Hour),
			ssqueue.WithTableOptions(queueengine.TableOptions{
				MaxKHot: 1,
				MinKHot: 1,
			}),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		enqSgl := func(id, key string, runID ulid.ULID, at time.Time) queue.QueueItem {
			t.Helper()
			it := makeItem(acctID, envID, fnID, runID, id, queue.KindStart)
			it.Singleton = &queue.Singleton{Key: key}
			qi, eErr := sh.EnqueueItem(ctx, queue.QueueItem{
				ID: id, FunctionID: fnID, WorkspaceID: envID, Data: it,
			}, at, queue.EnqueueOpts{PassthroughJobId: true})
			require.NoError(t, eErr)
			return qi
		}

		now := clk.Now()
		rCItem := ulid.MustNew(uint64(now.UnixMilli()), nil)
		rCGroup := ulid.MustNew(uint64(now.UnixMilli()+1), nil)
		rBulk := ulid.MustNew(uint64(now.UnixMilli()+60_000), nil)
		rRem := ulid.MustNew(uint64(now.UnixMilli()+2), nil)

		qiCItem := enqSgl("cold-citem", "k-cold-citem", rCItem, now.Add(time.Second))
		_ = enqSgl("cold-cgroup", "k-cold-cgroup", rCGroup, now.Add(2*time.Second))
		_ = enqSgl("cold-bulk", "k-cold-bulk", rBulk, now.Add(3*time.Second))
		qiRem := enqSgl("cold-rem", "k-cold-rem", rRem, now.Add(4*time.Second))

		// FlushAndCheckpoint spills items past MaxKHot=1 to real cold storage!
		_, err = sh.FlushAndCheckpoint(ctx)
		require.NoError(t, err)
		st, err := sh.Client().Stats(ctx)
		require.NoError(t, err)
		require.Greater(t, st.ColdItemCount, int64(0), "items must be spilled to cold storage")

		// 1. CancelItem
		require.NoError(t, sh.CancelItem(ctx, qiCItem.ID))
		owner, err := sh.SingletonGetRunID(ctx, scope, "k-cold-citem")
		require.NoError(t, err)
		require.Nil(t, owner)

		// 2. CancelGroup
		require.NoError(t, sh.CancelGroup(ctx, rCGroup, scope))
		owner, err = sh.SingletonGetRunID(ctx, scope, "k-cold-cgroup")
		require.NoError(t, err)
		require.Nil(t, owner)

		// 3. BulkCancel
		require.NoError(t, sh.BulkCancel(ctx, fnID, now.Add(50*time.Second), now.Add(70*time.Second)))
		owner, err = sh.SingletonGetRunID(ctx, scope, "k-cold-bulk")
		require.NoError(t, err)
		require.Nil(t, owner)

		// 4. RemoveQueueItem
		require.NoError(t, sh.RemoveQueueItem(ctx, scope, fnID.String(), qiRem.ID))
		owner, err = sh.SingletonGetRunID(ctx, scope, "k-cold-rem")
		require.NoError(t, err)
		require.Nil(t, owner)
	})

	t.Run("c_ambiguous_enqueue_outcome_unknown_retry_live_and_completed", func(t *testing.T) {
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		var injectUnknown atomic.Bool
		injectUnknown.Store(true)
		hook := &d11HookQueueClient{
			QueueClient: lb,
			enqueueFn: func(ctx context.Context, req ssqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
				resp, eErr := lb.Enqueue(ctx, req)
				if eErr == nil && injectUnknown.CompareAndSwap(true, false) {
					return stqueue.EnqueueResp{}, stqueue.ErrMutationOutcomeUnknown
				}
				return resp, eErr
			},
		}

		sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		run1 := ulid.Make()
		sglKey := "ambiguous-outcome-sgl"
		it := makeItem(acctID, envID, fnID, run1, "ambig-step-1", queue.KindStart)
		it.Singleton = &queue.Singleton{Key: sglKey}
		qiReq := queue.QueueItem{
			ID: "ambig-step-1", FunctionID: fnID, WorkspaceID: envID, Data: it,
		}

		// 1. Initial EnqueueItem commits on primary then drops reply (ErrMutationOutcomeUnknown).
		_, err = sh.EnqueueItem(ctx, qiReq, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, stqueue.ErrMutationOutcomeUnknown)

		// Lock is atomically held by run1 despite the lost reply.
		owner, err := sh.SingletonGetRunID(ctx, scope, sglKey)
		require.NoError(t, err)
		require.NotNil(t, owner)
		require.Equal(t, run1, *owner)

		// 2. Retrying the exact same Step 1 while live hits ErrDuplicateItem ->
		//    mapped to ErrQueueItemExists (NOT ErrQueueItemSingletonExists) and lock stays held!
		_, err = sh.EnqueueItem(ctx, qiReq, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, queue.ErrQueueItemExists)
		require.NotErrorIs(t, err, queue.ErrQueueItemSingletonExists)
		owner, err = sh.SingletonGetRunID(ctx, scope, sglKey)
		require.NoError(t, err)
		require.NotNil(t, owner)
		require.Equal(t, run1, *owner)

		// 3. Lease & Dequeue Step 1 -> lock atomically released!
		lid, err := sh.Lease(ctx, qiReq, 10*time.Second, clk.Now())
		require.NoError(t, err)
		qiLeased := qiReq
		qiLeased.LeaseID = lid
		require.NoError(t, sh.Dequeue(ctx, qiLeased, queue.DequeueMatchItemLease()))
		owner, err = sh.SingletonGetRunID(ctx, scope, sglKey)
		require.NoError(t, err)
		require.Nil(t, owner)

		// 4. Late retry of the already-completed Step 1 hits seenRing (ErrIdempotentDuplicate) ->
		//    mapped to ErrQueueItemExists AND MUST NOT re-acquire the singleton lock!
		_, err = sh.EnqueueItem(ctx, qiReq, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, queue.ErrQueueItemExists)
		require.NotErrorIs(t, err, queue.ErrQueueItemSingletonExists)
		owner, err = sh.SingletonGetRunID(ctx, scope, sglKey)
		require.NoError(t, err)
		require.Nil(t, owner, "seenRing duplicate retry after completion MUST NOT re-acquire singleton lock")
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
