package ssqueue_test

import (
	"context"
	"errors"
	"strings"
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
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------
// 1. Atomic WAL-replicated SingletonGetRunID & SingletonReleaseRunID over 3-node TCP cluster + failover
// -----------------------------------------------------------------------------

func TestAtomicSingletonClusterFailover(t *testing.T) {
	tc := newSSQueueTCPCluster(t, 3, 1, 2, 2)
	ctx := tc.ctx

	sh, err := ssqueue.NewCluster(
		ssqueue.NewClusterQueueClient(tc.client),
		ssqueue.NewClusterKVBackend(tc.client),
		ssqueue.WithClock(tc.clk),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	// Pick a FunctionID whose owning queue shard's primary is NOT the coordinator leader
	// so killing the shard primary tests live failover cleanly.
	tbl := tc.coord.Table()
	leaderID := tc.nodeOrder[0]
	var targetShardID uint32
	for _, sid := range tbl.QueueShardIDs {
		sr, ok := tbl.Shard(sid)
		if ok && sr.Primary != leaderID {
			targetShardID = sid
			break
		}
	}
	require.NotZero(t, targetShardID)

	acctID, envID := uuid.New(), uuid.New()
	var fnID uuid.UUID
	for range 10_000 {
		cand := uuid.New()
		if sr, ok := tbl.RouteQueueGroup([16]byte(cand)); ok && sr.ShardID == targetShardID {
			fnID = cand
			break
		}
	}
	require.NotEqual(t, uuid.Nil, fnID)
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

	// Acquire singleton lock k1 for run1 (with a follow-up step) and k2 for run2.
	run1 := ulid.Make()
	run2 := ulid.Make()
	k1, k2 := "tcp-failover-sgl-1", "tcp-failover-sgl-2"

	it1 := makeItem(acctID, envID, fnID, run1, "fo-step-1", queue.KindStart)
	it1.Singleton = &queue.Singleton{Key: k1}
	qi1, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID: "fo-step-1", FunctionID: fnID, WorkspaceID: envID, Data: it1,
	}, tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)

	it1Step2 := makeItem(acctID, envID, fnID, run1, "fo-step-2", queue.KindEdge)
	qi1Step2, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID: "fo-step-2", FunctionID: fnID, WorkspaceID: envID, Data: it1Step2,
	}, tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)

	it2 := makeItem(acctID, envID, fnID, run2, "fo-run2-step-1", queue.KindStart)
	it2.Singleton = &queue.Singleton{Key: k2}
	_, err = sh.EnqueueItem(ctx, queue.QueueItem{
		ID: "fo-run2-step-1", FunctionID: fnID, WorkspaceID: envID, Data: it2,
	}, tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)

	// Start controller on surviving follower, kill targetShardID's primary, and wait for promotion!
	srBefore, ok := tc.coord.Table().Shard(targetShardID)
	require.True(t, ok)
	origPrimary := srBefore.Primary
	var survivingFollower string
	for _, nid := range srBefore.InSync {
		if nid != origPrimary {
			survivingFollower = nid
			break
		}
	}
	require.NotEmpty(t, survivingFollower)
	ctrl := cluster.NewController(tc.coord, tc.nodes[survivingFollower].ControllerConfig(cluster.ControllerConfig{
		Clock:                  tc.clk,
		LeaseTTL:               600 * time.Millisecond,
		MaxDrift:               50 * time.Millisecond,
		NodeDeadAfter:          400 * time.Millisecond,
		StepInterval:           50 * time.Millisecond,
		RF1CircuitBreakerRatio: 1.0,
	}))
	ctrl.Start(ctx)
	t.Cleanup(ctrl.Stop)

	tc.stopNode(origPrimary)

	require.Eventually(t, func() bool {
		cur, exists := tc.coord.Table().Shard(targetShardID)
		return exists && cur.Primary != "" && cur.Primary != origPrimary && cur.MinCommittedTerm >= cur.Term
	}, 10*time.Second, 50*time.Millisecond, "follower must promote after primary kill")

	// SingletonGetRunID MUST return both surviving locks on the new primary!
	owner1, err := sh.SingletonGetRunID(ctx, scope, k1)
	require.NoError(t, err)
	require.NotNil(t, owner1)
	require.Equal(t, run1, *owner1)

	owner2, err := sh.SingletonGetRunID(ctx, scope, k2)
	require.NoError(t, err)
	require.NotNil(t, owner2)
	require.Equal(t, run2, *owner2)

	// Competing run on k1 MUST still fail with ErrQueueItemSingletonExists after failover!
	conflict := makeItem(acctID, envID, fnID, ulid.Make(), "fo-conflict", queue.KindStart)
	conflict.Singleton = &queue.Singleton{Key: k1}
	_, err = sh.EnqueueItem(ctx, queue.QueueItem{
		ID: "fo-conflict", FunctionID: fnID, WorkspaceID: envID, Data: conflict,
	}, tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.ErrorIs(t, err, queue.ErrQueueItemSingletonExists)

	// Dequeue step 1 of run1 -> k1 stays held; dequeue step 2 -> k1 atomically released!
	lid1, err := sh.Lease(ctx, qi1, 10*time.Second, tc.clk.Now())
	require.NoError(t, err)
	qi1.LeaseID = lid1
	require.NoError(t, sh.Dequeue(ctx, qi1, queue.DequeueMatchItemLease()))

	owner1, err = sh.SingletonGetRunID(ctx, scope, k1)
	require.NoError(t, err)
	require.NotNil(t, owner1)
	require.Equal(t, run1, *owner1)

	lid2, err := sh.Lease(ctx, qi1Step2, 10*time.Second, tc.clk.Now())
	require.NoError(t, err)
	qi1Step2.LeaseID = lid2
	require.NoError(t, sh.Dequeue(ctx, qi1Step2, queue.DequeueMatchItemLease()))

	owner1, err = sh.SingletonGetRunID(ctx, scope, k1)
	require.NoError(t, err)
	require.Nil(t, owner1)

	// SingletonReleaseRunID atomically gets & releases k2 on the new primary!
	released2, err := sh.SingletonReleaseRunID(ctx, scope, k2)
	require.NoError(t, err)
	require.NotNil(t, released2)
	require.Equal(t, run2, *released2)

	owner2, err = sh.SingletonGetRunID(ctx, scope, k2)
	require.NoError(t, err)
	require.Nil(t, owner2)

	// Releasing an absent lock returns (nil, nil).
	releasedAgain, err := sh.SingletonReleaseRunID(ctx, scope, k2)
	require.NoError(t, err)
	require.Nil(t, releasedAgain)
}

// -----------------------------------------------------------------------------
// 2. Scanner MUST NOT AckLease / delete undecodable items
// -----------------------------------------------------------------------------

type scannerFaultHookClient struct {
	ssqueue.QueueClient
	ackLeaseFn       func(ctx context.Context, req stqueue.AckLeaseReq) error
	unclaimAndParkFn func(ctx context.Context, req stqueue.UnclaimAndParkReq) error
	isScopePausedFn  func(ctx context.Context, level uint8, scopeID [16]byte) (bool, error)
	getItemFn        func(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error)
}

func (h *scannerFaultHookClient) AckLease(ctx context.Context, req stqueue.AckLeaseReq) error {
	if h.ackLeaseFn != nil {
		return h.ackLeaseFn(ctx, req)
	}
	return h.QueueClient.AckLease(ctx, req)
}

func (h *scannerFaultHookClient) UnclaimAndPark(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
	if h.unclaimAndParkFn != nil {
		return h.unclaimAndParkFn(ctx, req)
	}
	return h.QueueClient.UnclaimAndPark(ctx, req)
}

func (h *scannerFaultHookClient) IsScopePaused(ctx context.Context, level uint8, scopeID [16]byte) (bool, error) {
	if h.isScopePausedFn != nil {
		return h.isScopePausedFn(ctx, level, scopeID)
	}
	return h.QueueClient.IsScopePaused(ctx, level, scopeID)
}

func (h *scannerFaultHookClient) GetItem(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
	if h.getItemFn != nil {
		return h.getItemFn(ctx, req)
	}
	return h.QueueClient.GetItem(ctx, req)
}

func TestScannerUndecodableItemUnclaimsInsteadOfDeleting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clk := sys.NewRealClock()
	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(20*time.Millisecond),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	var (
		ackCalls      atomic.Int32
		dispatchCalls atomic.Int32
		unclaimCh     = make(chan stqueue.UnclaimAndParkReq, 4)
	)
	hook := &scannerFaultHookClient{
		QueueClient: lb,
		ackLeaseFn: func(ctx context.Context, req stqueue.AckLeaseReq) error {
			ackCalls.Add(1)
			return lb.AckLease(ctx, req)
		},
		unclaimAndParkFn: func(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
			err := lb.UnclaimAndPark(ctx, req)
			select {
			case unclaimCh <- req:
			default:
			}
			return err
		},
	}

	sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk),
		ssqueue.WithClock(clk),
		ssqueue.WithClaimPollTimeout(50*time.Millisecond),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	// Enqueue an item with corrupt / unknown payload bytes directly into the queue backend.
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	ptr := stqueue.PointerKey{
		Scope: stqueue.ScopePath{L1: acctID, L2: envID, L4: fnID},
	}
	_, err = lb.Enqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("undecodable-item-1"),
		GroupID: ulid.Make(),
		AtMS:    clk.NowMS(),
		Payload: []byte{0xff, 0xfe, 0x00, 0xde, 0xad, 0xbe, 0xef, 0x01, 0x02},
	})
	require.NoError(t, err)

	runDone := make(chan error, 1)
	go func() {
		runDone <- sh.Run(ctx, queue.QueueScannerRuntime{
			Dispatch: func(ctx context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
				dispatchCalls.Add(1)
				var zero queue.DispatchedItem
				return zero, nil
			},
		})
	}()

	select {
	case ureq := <-unclaimCh:
		require.Len(t, ureq.Items, 1)
		require.Equal(t, int64(2_000), ureq.ParkTTLMS, "undecodable item must be unclaimed with short park TTL")
		require.Greater(t, ureq.ParkWakeAtMS, int64(0), "undecodable item must set ParkWakeAtMS")
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for scanner to unclaim undecodable item")
	}

	cancel()
	require.NoError(t, <-runDone)

	require.Zero(t, ackCalls.Load(), "scanner MUST NEVER call AckLease on undecodable items")
	require.Zero(t, dispatchCalls.Load(), "scanner MUST NOT dispatch undecodable items")

	st, err := lb.Stats(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(1), st.BacklogSize, "undecodable item must remain intact in the queue (BacklogSize == 1)")
	require.Zero(t, st.InProgCount)
}

// -----------------------------------------------------------------------------
// 3. Dequeue fallback MUST NOT delete an item re-leased by another worker
// -----------------------------------------------------------------------------

func TestDequeueFallbackNeverDeletesReLeasedItem(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))

	lb, err := ssqueue.NewLocalBackend(ctx, "",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lb.Close()) })

	sh, err := ssqueue.NewCluster(lb, ssqueue.NewMemKV(clk),
		ssqueue.WithClock(clk),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
	runID := ulid.Make()

	it := makeItem(acctID, envID, fnID, runID, "re-leased-job", queue.KindStart)
	it.Singleton = &queue.Singleton{Key: "sgl-re-leased"}
	qi, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID: "re-leased-job", FunctionID: fnID, WorkspaceID: envID, Data: it,
	}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)

	// Worker A leases the item.
	leaseA, err := sh.Lease(ctx, qi, 5*time.Second, clk.Now())
	require.NoError(t, err)
	require.NotNil(t, leaseA)
	qiWorkerA := qi
	qiWorkerA.LeaseID = leaseA

	// Worker A's lease expires and is scavenged back to backlog.
	clk.Advance(6 * time.Second)
	scavenged, err := sh.Scavenge(ctx, 16)
	require.NoError(t, err)
	require.Equal(t, 1, scavenged)

	// Worker B leases the exact same item.
	leaseB, err := sh.Lease(ctx, qi, 30*time.Second, clk.Now())
	require.NoError(t, err)
	require.NotNil(t, leaseB)
	require.NotEqual(t, *leaseA, *leaseB)
	qiWorkerB := qi
	qiWorkerB.LeaseID = leaseB

	// Stale Worker A calls Dequeue WITHOUT DequeueMatchItemLease():
	// AckLease returns ErrInvalidLease, fallback MutateItemByID has UnleasedOnly: true
	// and MUST NOT delete Worker B's actively leased item!
	err = sh.Dequeue(ctx, qiWorkerA)
	require.ErrorIs(t, err, queue.ErrQueueItemLeaseMismatch,
		"stale worker Dequeue fallback must fail with ErrQueueItemLeaseMismatch when another worker owns the lease")

	// Verify Worker B's item is still intact and in-progress, and singleton lock is still held!
	exists, err := sh.ItemExists(ctx, scope, qi.ID)
	require.NoError(t, err)
	require.True(t, exists, "Worker B's leased item must NOT have been deleted by stale Worker A")

	st, err := lb.Stats(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), st.InProgCount)

	owner, err := sh.SingletonGetRunID(ctx, scope, "sgl-re-leased")
	require.NoError(t, err)
	require.NotNil(t, owner)
	require.Equal(t, runID, *owner)

	// Worker B finishes and dequeues cleanly with its valid lease.
	require.NoError(t, sh.Dequeue(ctx, qiWorkerB, queue.DequeueMatchItemLease()))

	existsAfter, err := sh.ItemExists(ctx, scope, qi.ID)
	require.NoError(t, err)
	require.False(t, existsAfter)

	ownerAfter, err := sh.SingletonGetRunID(ctx, scope, "sgl-re-leased")
	require.NoError(t, err)
	require.Nil(t, ownerAfter)
}

// -----------------------------------------------------------------------------
// 4. Fail-closed KV/pause errors & ItemExists zero GroupScope for system/bucketFn
// -----------------------------------------------------------------------------

func TestKVErrorFailsClosedOnMigrationLock(t *testing.T) {
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

	t.Run("IsMigrationLocked_propagates_error_and_scanner_unclaims", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		clk := sys.NewRealClock()
		lb, err := ssqueue.NewLocalBackend(ctx, "",
			ssqueue.WithClock(clk),
			ssqueue.WithMaintenanceInterval(20*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		kvErr := errors.New("kv backend read failed")
		baseKV := ssqueue.NewMemKV(clk)
		kv := &hookKVBackend{
			KVBackend: baseKV,
			getFn: func(ctx context.Context, key string) (ssqueue.KVEntry, bool, error) {
				if strings.HasPrefix(key, "mig:lock:") {
					return ssqueue.KVEntry{}, false, kvErr
				}
				return baseKV.Get(ctx, key)
			},
		}

		var (
			dispatchCalls atomic.Int32
			unclaimCh     = make(chan stqueue.UnclaimAndParkReq, 4)
		)
		hook := &scannerFaultHookClient{
			QueueClient: lb,
			unclaimAndParkFn: func(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
				err := lb.UnclaimAndPark(ctx, req)
				select {
				case unclaimCh <- req:
				default:
				}
				return err
			},
		}

		sh, err := ssqueue.NewCluster(hook, kv,
			ssqueue.WithClock(clk),
			ssqueue.WithClaimPollTimeout(50*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		// 1. IsMigrationLocked MUST return the KV error instead of (nil, nil).
		lockedUntil, err := sh.IsMigrationLocked(ctx, scope)
		require.ErrorIs(t, err, kvErr)
		require.Nil(t, lockedUntil)

		// 2. Scanner MUST fail closed (unclaim instead of dispatching) on migration-lock KV error!
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "mig-fail-closed-1", FunctionID: fnID, WorkspaceID: envID,
			Data: makeItem(acctID, envID, fnID, ulid.Make(), "mig-fail-closed-1", queue.KindStart),
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		runDone := make(chan error, 1)
		go func() {
			runDone <- sh.Run(ctx, queue.QueueScannerRuntime{
				Dispatch: func(ctx context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
					dispatchCalls.Add(1)
					var zero queue.DispatchedItem
					return zero, nil
				},
			})
		}()

		select {
		case ureq := <-unclaimCh:
			require.Len(t, ureq.Items, 1)
			require.Greater(t, ureq.ParkWakeAtMS, int64(0))
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for scanner to fail-closed unclaim on migration lock KV error")
		}

		cancel()
		require.NoError(t, <-runDone)
		require.Zero(t, dispatchCalls.Load(), "scanner must NOT dispatch when migration lock KV lookup fails")

		st, err := lb.Stats(context.Background())
		require.NoError(t, err)
		require.Equal(t, int64(1), st.BacklogSize)
	})

	t.Run("isPointerScopePaused_fails_closed_on_RPC_error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		clk := sys.NewRealClock()
		lb, err := ssqueue.NewLocalBackend(ctx, "",
			ssqueue.WithClock(clk),
			ssqueue.WithMaintenanceInterval(20*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		var (
			dispatchCalls atomic.Int32
			unclaimCh     = make(chan stqueue.UnclaimAndParkReq, 4)
		)
		hook := &scannerFaultHookClient{
			QueueClient: lb,
			isScopePausedFn: func(ctx context.Context, level uint8, scopeID [16]byte) (bool, error) {
				return false, errors.New("pause check RPC failed")
			},
			unclaimAndParkFn: func(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
				err := lb.UnclaimAndPark(ctx, req)
				select {
				case unclaimCh <- req:
				default:
				}
				return err
			},
		}

		sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk),
			ssqueue.WithClock(clk),
			ssqueue.WithClaimPollTimeout(50*time.Millisecond),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "pause-fail-closed-1", FunctionID: fnID, WorkspaceID: envID,
			Data: makeItem(acctID, envID, fnID, ulid.Make(), "pause-fail-closed-1", queue.KindStart),
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		runDone := make(chan error, 1)
		go func() {
			runDone <- sh.Run(ctx, queue.QueueScannerRuntime{
				Dispatch: func(ctx context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
					dispatchCalls.Add(1)
					var zero queue.DispatchedItem
					return zero, nil
				},
			})
		}()

		select {
		case ureq := <-unclaimCh:
			require.Len(t, ureq.Items, 1)
			require.Greater(t, ureq.ParkWakeAtMS, int64(0))
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for scanner to fail-closed unclaim on IsScopePaused error")
		}

		cancel()
		require.NoError(t, <-runDone)
		require.Zero(t, dispatchCalls.Load(), "scanner must NOT dispatch when IsScopePaused returns an RPC error")
	})

	t.Run("ItemExists_zero_GroupScope_hint_for_system_scope_and_bucketFn", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		var (
			mu        sync.Mutex
			gotScopes [][16]byte
			zeroScope [16]byte
		)
		hook := &scannerFaultHookClient{
			QueueClient: lb,
			getItemFn: func(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
				mu.Lock()
				gotScopes = append(gotScopes, req.GroupScope)
				mu.Unlock()
				return lb.GetItem(ctx, req)
			},
		}

		sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk),
			ssqueue.WithClock(clk),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		// System scope without queue name (e.g. cron) -> MUST pass zero GroupScope.
		_, err = sh.ItemExists(ctx, queue.Scope{IsSystem: true, AccountID: acctID, EnvID: envID, FunctionID: fnID}, "cron-job-1")
		require.NoError(t, err)

		// Regular scope without bucketFn -> passes fnID as GroupScope hint.
		_, err = sh.ItemExists(ctx, scope, "fn-job-1")
		require.NoError(t, err)

		// WithBucketFunc configured -> MUST pass zero GroupScope even for regular scope.
		shCustom, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk),
			ssqueue.WithClock(clk),
			ssqueue.WithBucketFunc(func(_ context.Context, _ queue.QueueItem, def ssqueue.BucketKey) ssqueue.BucketKey {
				return def
			}),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, shCustom.Close()) })

		_, err = shCustom.ItemExists(ctx, scope, "custom-job-1")
		require.NoError(t, err)

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, gotScopes, 3)
		require.Equal(t, zeroScope, gotScopes[0], "system scope ItemExists must pass zero GroupScope")
		require.Equal(t, [16]byte(fnID), gotScopes[1], "regular scope ItemExists without bucketFn should pass FunctionID hint")
		require.Equal(t, zeroScope, gotScopes[2], "ItemExists with bucketFn must pass zero GroupScope")
	})
}

// TestLateAckNeverDeletesNewerJobWithSameID verifies the P0 fix in
// Shard.Dequeue: when Worker A's lease expires, Worker B completes that job and
// enqueues a newer unleased iteration with the exact same job ID (e.g. a loop
// or cron job), Worker A's late Dequeue(qiWorkerA) WITHOUT DequeueMatchItemLease
// MUST NOT fall back to unleased deletion and delete the newer job.
func TestLateAckNeverDeletesNewerJobWithSameID(t *testing.T) {
	for _, batched := range []bool{false, true} {
		name := "direct"
		if batched {
			name = "batched"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			baseTime := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
			clk := sim.NewSimClock(baseTime)

			lb, err := ssqueue.NewLocalBackend(ctx, "",
				ssqueue.WithClock(clk),
				ssqueue.WithIdempotencyTTL(0),
				ssqueue.WithMaintenanceInterval(time.Hour),
			)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, lb.Close()) })

			opts := []ssqueue.Option{
				ssqueue.WithClock(clk),
				ssqueue.WithIdempotencyTTL(0),
			}
			if batched {
				opts = append(opts, ssqueue.WithAckBatchSize(4), ssqueue.WithAckBatchWindow(5*time.Millisecond))
			}
			sh, err := ssqueue.NewCluster(lb, ssqueue.NewMemKV(clk), opts...)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sh.Close()) })

			acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
			scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
			const loopJobID = "loop-job-same-id"
			noIdem := time.Duration(0)

			// 1. Enqueue generation 1 of the loop job and lease it as Worker A.
			run1 := ulid.Make()
			qi1, err := sh.EnqueueItem(ctx, queue.QueueItem{
				ID:          loopJobID,
				FunctionID:  fnID,
				WorkspaceID: envID,
				Data:        makeItem(acctID, envID, fnID, run1, loopJobID, queue.KindStart),
			}, baseTime, queue.EnqueueOpts{IdempotencyPeriod: &noIdem})
			require.NoError(t, err)

			leaseA, err := sh.Lease(ctx, qi1, 5*time.Second, clk.Now())
			require.NoError(t, err)
			require.NotNil(t, leaseA)
			qiWorkerA := qi1
			qiWorkerA.LeaseID = leaseA

			// 2. Worker A stalls; lease expires and scavenges; Worker B leases,
			// completes, and dequeues generation 1.
			clk.Advance(6 * time.Second)
			scavenged, err := sh.Scavenge(ctx, 16)
			require.NoError(t, err)
			require.Equal(t, 1, scavenged)

			leaseB, err := sh.Lease(ctx, qi1, 30*time.Second, clk.Now())
			require.NoError(t, err)
			require.NotNil(t, leaseB)
			qiWorkerB := qi1
			qiWorkerB.LeaseID = leaseB
			require.NoError(t, sh.Dequeue(ctx, qiWorkerB, queue.DequeueMatchItemLease()))

			// Sanity: while no newer job exists, late Worker A ack without
			// MatchItemLease returns ErrQueueItemNotFound (preserving process.go
			// and failover retry handling).
			require.ErrorIs(t, sh.Dequeue(ctx, qiWorkerA), queue.ErrQueueItemNotFound)

			// 3. Enqueue generation 2 with the exact same job ID (unleased).
			run2 := ulid.Make()
			qi2, err := sh.EnqueueItem(ctx, queue.QueueItem{
				ID:          loopJobID,
				FunctionID:  fnID,
				WorkspaceID: envID,
				Data:        makeItem(acctID, envID, fnID, run2, loopJobID, queue.KindStart),
			}, clk.Now().Add(10*time.Second), queue.EnqueueOpts{IdempotencyPeriod: &noIdem})
			require.NoError(t, err)

			// 4. Stale Worker A wakes up and calls Dequeue WITHOUT MatchItemLease.
			// It MUST fail with ErrQueueItemLeaseMismatch and leave gen 2 intact!
			err = sh.Dequeue(ctx, qiWorkerA)
			require.ErrorIs(t, err, queue.ErrQueueItemLeaseMismatch,
				"late ack must not delete a newer unleased job with the same ID")

			// A zero-token non-nil LeaseID must also never delete the newer job.
			zeroTokLease := ssqueue.EncodeLeaseID(clk.Now().Add(time.Minute).UnixMilli(), 0, 0)
			qiZeroLease := qi2
			qiZeroLease.LeaseID = &zeroTokLease
			require.ErrorIs(t, sh.Dequeue(ctx, qiZeroLease), queue.ErrQueueItemLeaseMismatch)

			// 5. Generation 2 MUST still exist, carry run2, and be leaseable + runnable.
			loaded, err := sh.LoadQueueItem(ctx, qi2.ID)
			require.NoError(t, err)
			require.Equal(t, run2, loaded.Data.Identifier.RunID, "newer generation must remain untouched")

			clk.Advance(11 * time.Second)
			leaseGen2, err := sh.Lease(ctx, qi2, 30*time.Second, clk.Now())
			require.NoError(t, err)
			require.NotNil(t, leaseGen2)
			qi2.LeaseID = leaseGen2
			require.NoError(t, sh.Dequeue(ctx, qi2, queue.DequeueMatchItemLease()))

			exists, err := sh.ItemExists(ctx, scope, qi2.ID)
			require.NoError(t, err)
			require.False(t, exists)
		})
	}
}
