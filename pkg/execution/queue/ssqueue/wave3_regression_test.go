package ssqueue_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/queue/ssqueue"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------
// 1. N3 Option 1: Level-triggered TTL-0 singleton lock + two-source two-pass reconciler
// -----------------------------------------------------------------------------

func TestSingletonLevelTriggeredReconciler(t *testing.T) {
	ctx := context.Background()
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

	t.Run("two_source_two_pass_grace_reset_and_fail_closed", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		kv := ssqueue.NewMemKV(clk)
		var (
			stateMu             sync.Mutex
			runFinishedOrAbsent = true
			runStateErr         error
			enqErr              error = io.EOF
		)
		hook := &d11HookQueueClient{
			QueueClient: lb,
			enqueueFn: func(ctx context.Context, req ssqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
				if enqErr != nil {
					// Simulate ambiguous failure where item never committed.
					return stqueue.EnqueueResp{}, enqErr
				}
				return lb.Enqueue(ctx, req)
			},
		}

		const grace = 30 * time.Second
		sh, err := ssqueue.NewCluster(hook, kv,
			ssqueue.WithClock(clk),
			ssqueue.WithSingletonReconcileGrace(grace),
			ssqueue.WithSingletonReconcileInterval(0),
			ssqueue.WithSingletonRunStateChecker(func(_ context.Context, _ ulid.ULID) (bool, error) {
				stateMu.Lock()
				defer stateMu.Unlock()
				return runFinishedOrAbsent, runStateErr
			}),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		// (a) Ambiguous Enqueue (io.EOF and ErrMutationOutcomeUnknown) even when item
		//     never committed MUST NOT roll back sgl:lock:<key> inline.
		run1 := ulid.Make()
		sglKey1 := "sgl-opt1-eof"
		it1 := makeItem(acctID, envID, fnID, run1, "job-eof", queue.KindStart)
		it1.Singleton = &queue.Singleton{Key: sglKey1}
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "job-eof", FunctionID: fnID, WorkspaceID: envID, Data: it1,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, io.EOF)

		owner, err := sh.SingletonGetRunID(ctx, scope, sglKey1)
		require.NoError(t, err)
		require.NotNil(t, owner, "ambiguous io.EOF must NOT roll back singleton lock inline")
		require.Equal(t, run1, *owner)

		// Lock must have NO TTL (ExpiresAtMS == 0).
		lockEnt, ok, err := kv.Get(ctx, "sgl:lock:"+sglKey1)
		require.NoError(t, err)
		require.True(t, ok)
		require.Zero(t, lockEnt.ExpiresAtMS, "sgl:lock:<key> must have NO TTL")

		// Active tracking entry must be durably present in sgl:active.
		activeEntries, err := kv.ListPeek(ctx, "sgl:active", 256)
		require.NoError(t, err)
		require.Len(t, activeEntries, 1)

		// (b) Pass 1 sees BOTH sources empty -> persists emptySinceMS and does NOT release yet.
		released, err := sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Zero(t, released, "Pass 1 must only record emptySinceMS and NOT release yet")

		owner, err = sh.SingletonGetRunID(ctx, scope, sglKey1)
		require.NoError(t, err)
		require.NotNil(t, owner)
		require.Equal(t, run1, *owner)

		// (c) Calling again BEFORE reconcileGrace elapses -> still does NOT release.
		clk.Advance(grace - time.Second)
		released, err = sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Zero(t, released, "must NOT release before reconcileGrace elapses")

		owner, err = sh.SingletonGetRunID(ctx, scope, sglKey1)
		require.NoError(t, err)
		require.NotNil(t, owner)

		// (d) State store reports run is STILL ACTIVE (finishedOrAbsent == false) even
		//     though OutstandingJobCount == 0 -> MUST reset emptySinceMS to 0 and NOT release!
		stateMu.Lock()
		runFinishedOrAbsent = false
		stateMu.Unlock()

		clk.Advance(5 * time.Second) // now past original Pass 1 + grace
		released, err = sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Zero(t, released, "must NOT release when state store reports run still active")

		lockEntAfterReset, ok, err := kv.Get(ctx, "sgl:lock:"+sglKey1)
		require.NoError(t, err)
		require.True(t, ok)
		require.True(t, strings.HasSuffix(string(lockEntAfterReset.Value), "|0"),
			"activity observed on state store must reset emptySinceMS to 0, got %q", string(lockEntAfterReset.Value))

		// Flip state store back to finishedOrAbsent == true: because emptySinceMS was reset,
		// the next call MUST act as a fresh Pass 1 (does NOT immediately delete!).
		stateMu.Lock()
		runFinishedOrAbsent = true
		stateMu.Unlock()

		released, err = sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Zero(t, released, "after reset, next reconcile must be a fresh Pass 1")

		// (e) Advance past reconcileGrace, then inject state store error -> MUST fail closed!
		clk.Advance(grace)
		stateMu.Lock()
		runStateErr = errors.New("state store temporarily unavailable")
		stateMu.Unlock()

		released, err = sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Zero(t, released, "state store error must fail closed and NOT release")

		owner, err = sh.SingletonGetRunID(ctx, scope, sglKey1)
		require.NoError(t, err)
		require.NotNil(t, owner)

		// (f) Clear state store error -> Pass 2 after reconcileGrace when BOTH sources agree
		//     releases sgl:lock:<key>, sgl:run:<runID>, and sgl:active cleanly!
		stateMu.Lock()
		runStateErr = nil
		stateMu.Unlock()

		released, err = sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, released, "Pass 2 after grace with both sources agreeing must release lock")

		owner, err = sh.SingletonGetRunID(ctx, scope, sglKey1)
		require.NoError(t, err)
		require.Nil(t, owner, "sgl:lock:<key> must be deleted")

		_, runKeyExists, err := kv.Get(ctx, "sgl:run:"+run1.String())
		require.NoError(t, err)
		require.False(t, runKeyExists, "sgl:run:<runID> must be deleted")

		activeAfter, err := kv.ListPeek(ctx, "sgl:active", 256)
		require.NoError(t, err)
		require.Empty(t, activeAfter, "sgl:active must be empty after release")

		// Also check ErrMutationOutcomeUnknown behaves identically (no inline rollback).
		enqErr = stqueue.ErrMutationOutcomeUnknown
		run2 := ulid.Make()
		sglKey2 := "sgl-opt1-unknown"
		it2 := makeItem(acctID, envID, fnID, run2, "job-unknown", queue.KindStart)
		it2.Singleton = &queue.Singleton{Key: sglKey2}
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "job-unknown", FunctionID: fnID, WorkspaceID: envID, Data: it2,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, stqueue.ErrMutationOutcomeUnknown)

		owner2, err := sh.SingletonGetRunID(ctx, scope, sglKey2)
		require.NoError(t, err)
		require.NotNil(t, owner2)
		require.Equal(t, run2, *owner2)

		rel, err := sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Zero(t, rel)
		clk.Advance(grace)
		rel, err = sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, rel)

		owner2, err = sh.SingletonGetRunID(ctx, scope, sglKey2)
		require.NoError(t, err)
		require.Nil(t, owner2)
	})

	t.Run("active_run_never_expires_past_grace_no_ttl", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		kv := ssqueue.NewMemKV(clk)
		sh, err := ssqueue.NewCluster(lb, kv,
			ssqueue.WithClock(clk),
			ssqueue.WithSingletonReconcileGrace(30*time.Second),
			ssqueue.WithSingletonReconcileInterval(0),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		runID := ulid.Make()
		sglKey := "sgl-long-sleep"
		it := makeItem(acctID, envID, fnID, runID, "sleep-job", queue.KindSleep)
		it.Singleton = &queue.Singleton{Key: sglKey}
		// Schedule 48h in the future (long-running sleeping run!).
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "sleep-job", FunctionID: fnID, WorkspaceID: envID, Data: it,
		}, clk.Now().Add(48*time.Hour), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		// Advance clock 24 hours across multiple reconciler passes -> lock MUST remain held!
		for range 4 {
			rel, err := sh.ReconcileSingletons(ctx)
			require.NoError(t, err)
			require.Zero(t, rel)
			clk.Advance(6 * time.Hour)
		}
		owner, err := sh.SingletonGetRunID(ctx, scope, sglKey)
		require.NoError(t, err)
		require.NotNil(t, owner, "active long-running/sleeping singleton must NEVER expire")
		require.Equal(t, runID, *owner)
	})

	t.Run("pod_crash_recovery_and_cross_pod_pass1_pass2", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		baseKV := ssqueue.NewMemKV(clk)
		var failLockDeletes atomic.Bool
		kvPodA := &hookKVBackend{
			KVBackend: baseKV,
			deleteFn: func(ctx context.Context, key string, expectedVersion int64) error {
				if failLockDeletes.Load() && strings.HasPrefix(key, "sgl:lock:") {
					return io.EOF
				}
				return baseKV.Delete(ctx, key, expectedVersion)
			},
		}

		const grace = 30 * time.Second
		podA, err := ssqueue.NewCluster(lb, kvPodA,
			ssqueue.WithClock(clk),
			ssqueue.WithSingletonReconcileGrace(grace),
			ssqueue.WithSingletonReconcileInterval(0),
		)
		require.NoError(t, err)

		runID := ulid.Make()
		sglKey := "sgl-pod-crash"
		it := makeItem(acctID, envID, fnID, runID, "crash-job", queue.KindStart)
		it.Singleton = &queue.Singleton{Key: sglKey}
		qi, err := podA.EnqueueItem(ctx, queue.QueueItem{
			ID: "crash-job", FunctionID: fnID, WorkspaceID: envID, Data: it,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		lid, err := podA.Lease(ctx, qi, 10*time.Second, clk.Now())
		require.NoError(t, err)
		qi.LeaseID = lid

		// Simulate KV delete failures during Dequeue's fast-path release, then Pod A crashes!
		failLockDeletes.Store(true)
		require.NoError(t, podA.Dequeue(ctx, qi, queue.DequeueMatchItemLease()))
		require.NoError(t, podA.Close())

		// Lock is now orphaned in KV (OutstandingJobCount == 0, sgl:lock + sgl:run + sgl:active remain).
		cnt, err := lb.ItemsByGroup(ctx, stqueue.ItemsByGroupReq{GroupID: runID})
		require.NoError(t, err)
		require.Empty(t, cnt.Items)

		// Brand-new Pod B attaches to the SAME KV + Queue backends and runs Pass 1.
		podB, err := ssqueue.NewCluster(lb, baseKV,
			ssqueue.WithClock(clk),
			ssqueue.WithSingletonReconcileGrace(grace),
			ssqueue.WithSingletonReconcileInterval(0),
		)
		require.NoError(t, err)
		owner, err := podB.SingletonGetRunID(ctx, scope, sglKey)
		require.NoError(t, err)
		require.NotNil(t, owner)
		require.Equal(t, runID, *owner)

		rel, err := podB.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Zero(t, rel, "Pod B Pass 1 persists emptySinceMS without releasing")
		require.NoError(t, podB.Close()) // Pod B crashes too before Pass 2!

		// Brand-new Pod C attaches after grace and runs Pass 2 -> releases cleanly!
		clk.Advance(grace)
		podC, err := ssqueue.NewCluster(lb, baseKV,
			ssqueue.WithClock(clk),
			ssqueue.WithSingletonReconcileGrace(grace),
			ssqueue.WithSingletonReconcileInterval(0),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, podC.Close()) })

		rel, err = podC.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, rel, "Pod C Pass 2 must release orphaned lock using KV-persisted emptySinceMS")

		owner, err = podC.SingletonGetRunID(ctx, scope, sglKey)
		require.NoError(t, err)
		require.Nil(t, owner)
	})

	t.Run("cluster_kv_list_backend_reconcile_and_background_loop", func(t *testing.T) {
		tc := newSSQueueTCPCluster(t, 3, 1, 1, 1)

		var failEnq atomic.Bool
		failEnq.Store(true)
		qCli := ssqueue.NewClusterQueueClient(tc.client)
		hook := &d11HookQueueClient{
			QueueClient: qCli,
			enqueueFn: func(ctx context.Context, req ssqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
				if failEnq.CompareAndSwap(true, false) {
					return stqueue.EnqueueResp{}, io.EOF
				}
				return qCli.Enqueue(ctx, req)
			},
		}

		kvCli := ssqueue.NewClusterKVBackend(tc.client)
		_, isList := kvCli.(ssqueue.KVListBackend)
		require.True(t, isList, "clusterKVBackend must implement KVListBackend")

		const grace = 30 * time.Second
		simClk := sim.NewSimClock(tc.clk.Now())
		sh, err := ssqueue.NewCluster(hook, kvCli,
			ssqueue.WithClock(simClk),
			ssqueue.WithSingletonReconcileGrace(grace),
			ssqueue.WithSingletonReconcileInterval(0),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		runID := ulid.Make()
		sglKey := "cluster-kvlist-sgl"
		it := makeItem(acctID, envID, fnID, runID, "cluster-job-1", queue.KindStart)
		it.Singleton = &queue.Singleton{Key: sglKey}
		_, err = sh.EnqueueItem(tc.ctx, queue.QueueItem{
			ID: "cluster-job-1", FunctionID: fnID, WorkspaceID: envID, Data: it,
		}, simClk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, io.EOF)

		owner, err := sh.SingletonGetRunID(tc.ctx, scope, sglKey)
		require.NoError(t, err)
		require.NotNil(t, owner)
		require.Equal(t, runID, *owner)

		// Pass 1 -> marks emptySinceMS in replicated KV.
		rel, err := sh.ReconcileSingletons(tc.ctx)
		require.NoError(t, err)
		require.Zero(t, rel)

		// Advance clock past grace -> Pass 2 releases via replicated KVListRemove!
		simClk.Advance(grace)
		rel, err = sh.ReconcileSingletons(tc.ctx)
		require.NoError(t, err)
		require.Equal(t, 1, rel)

		owner, err = sh.SingletonGetRunID(tc.ctx, scope, sglKey)
		require.NoError(t, err)
		require.Nil(t, owner)

		// Verify background reconciler goroutine runs automatically and stops cleanly on Close.
		realClk := sys.NewRealClock()
		bgLB, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(realClk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, bgLB.Close()) })

		bgHook := &d11HookQueueClient{
			QueueClient: bgLB,
			enqueueFn: func(ctx context.Context, req ssqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
				return stqueue.EnqueueResp{}, io.EOF
			},
		}
		bgSh, err := ssqueue.NewCluster(bgHook, ssqueue.NewMemKV(realClk),
			ssqueue.WithClock(realClk),
			ssqueue.WithSingletonReconcileGrace(20*time.Millisecond),
			ssqueue.WithSingletonReconcileInterval(15*time.Millisecond),
		)
		require.NoError(t, err)

		bgRun := ulid.Make()
		bgIt := makeItem(acctID, envID, fnID, bgRun, "bg-job", queue.KindStart)
		bgIt.Singleton = &queue.Singleton{Key: "bg-sgl"}
		_, err = bgSh.EnqueueItem(ctx, queue.QueueItem{
			ID: "bg-job", FunctionID: fnID, WorkspaceID: envID, Data: bgIt,
		}, realClk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, io.EOF)

		require.Eventually(t, func() bool {
			o, gerr := bgSh.SingletonGetRunID(ctx, scope, "bg-sgl")
			return gerr == nil && o == nil
		}, 2*time.Second, 15*time.Millisecond, "background reconciler must automatically release orphaned singleton lock")
		require.NoError(t, bgSh.Close())
	})

	t.Run("kvstore_table_backend_list_reconcile", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
		memEng := kvstore.NewMemEngine()
		var tbl *kvstore.Table
		var lsn uint64
		tbl, err := kvstore.NewTable(kvstore.TableOptions{
			Engine: memEng,
			Log: kvTestLog{
				stage: func() uint64 { lsn++; return lsn },
				finish: func(cur uint64) {
					tbl.AdvanceCommit(cur)
					_ = tbl.Commit(cur)
				},
			},
			Clock: clk,
		})
		require.NoError(t, err)

		kv := ssqueue.NewKVStoreBackend(tbl)
		lbList, isList := kv.(ssqueue.KVListBackend)
		require.True(t, isList, "kvStoreBackend must implement KVListBackend")

		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lb.Close()) })

		hook := &d11HookQueueClient{
			QueueClient: lb,
			enqueueFn: func(ctx context.Context, req ssqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
				return stqueue.EnqueueResp{}, io.EOF
			},
		}

		const grace = 30 * time.Second
		sh, err := ssqueue.NewCluster(hook, kv,
			ssqueue.WithClock(clk),
			ssqueue.WithSingletonReconcileGrace(grace),
			ssqueue.WithSingletonReconcileInterval(0),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		runID := ulid.Make()
		sglKey := "kvstore-table-sgl"
		it := makeItem(acctID, envID, fnID, runID, "kvstore-job-1", queue.KindStart)
		it.Singleton = &queue.Singleton{Key: sglKey}
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID: "kvstore-job-1", FunctionID: fnID, WorkspaceID: envID, Data: it,
		}, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, io.EOF)

		active, err := lbList.ListPeek(ctx, "sgl:active", 256)
		require.NoError(t, err)
		require.Len(t, active, 1)

		rel, err := sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Zero(t, rel)

		clk.Advance(grace)
		rel, err = sh.ReconcileSingletons(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, rel)

		owner, err := sh.SingletonGetRunID(ctx, scope, sglKey)
		require.NoError(t, err)
		require.Nil(t, owner)

		activeAfter, err := lbList.ListPeek(ctx, "sgl:active", 256)
		require.NoError(t, err)
		require.Empty(t, activeAfter)
	})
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
		ssqueue.WithSingletonReconcileInterval(0),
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
		ssqueue.WithSingletonReconcileInterval(0),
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
		"stale worker Dequeue fallback must fail with ErrQueueItemLeaseMismatch when another worker holds the lease")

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
			ssqueue.WithSingletonReconcileInterval(0),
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
			ssqueue.WithSingletonReconcileInterval(0),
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
			mu         sync.Mutex
			gotScopes  [][16]byte
			zeroScope  [16]byte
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
			ssqueue.WithSingletonReconcileInterval(0),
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
			ssqueue.WithSingletonReconcileInterval(0),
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
