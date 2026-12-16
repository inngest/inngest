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
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/util"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type fakeNodeClusterQueueClient struct {
	fakeClusterQueueClient

	primaryNodesFn        func() []string
	refreshPrimaryNodesFn func(ctx context.Context) ([]string, error)
	claimWorkNodeFn       func(ctx context.Context, req ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error)
}

var _ ssqueue.NodeClusterQueueClient = (*fakeNodeClusterQueueClient)(nil)

func (f *fakeNodeClusterQueueClient) QueuePrimaryNodeIDs() []string {
	if f.primaryNodesFn != nil {
		return f.primaryNodesFn()
	}
	return nil
}

func (f *fakeNodeClusterQueueClient) RefreshQueuePrimaryNodeIDs(ctx context.Context) ([]string, error) {
	if f.refreshPrimaryNodesFn != nil {
		return f.refreshPrimaryNodesFn(ctx)
	}
	return f.QueuePrimaryNodeIDs(), nil
}

func (f *fakeNodeClusterQueueClient) ClaimWorkNode(ctx context.Context, req ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
	if f.claimWorkNodeFn != nil {
		return f.claimWorkNodeFn(ctx, req)
	}
	<-ctx.Done()
	return ssqueue.ClaimWorkNodeResp{}, ctx.Err()
}

func TestScannerClusterNodeLoops_OnePollerPerNodeAndDynamicReconcile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	acctID, envID := uuid.New(), uuid.New()
	now := time.Now()
	ptrA, ciA := makeFakeClaimedItem(t, acctID, envID, uuid.New(), "node-a-item", 1001, now)
	ptrB, ciB := makeFakeClaimedItem(t, acctID, envID, uuid.New(), "node-b-item", 2001, now)
	ptrC, ciC := makeFakeClaimedItem(t, acctID, envID, uuid.New(), "node-c-item", 3001, now)

	var (
		mu             sync.Mutex
		primaryNodes   = []string{"node-a", "node-b"}
		legacyClaimCnt atomic.Int32
		activePollers  = make(map[string]int)
		maxPollers     int
		served         = make(map[string]bool)
		drainedNodeA   atomic.Bool
		dispatched     = make(map[string]bool)
		allDispatched  = make(chan struct{})
		allDispOnce    sync.Once
		nodeACanceled  = make(chan struct{})
		nodeACanOnce   sync.Once
	)

	cli := &fakeNodeClusterQueueClient{
		fakeClusterQueueClient: fakeClusterQueueClient{
			shardIDsFn: func() []uint32 { return []uint32{1, 2, 3, 4, 5, 6, 7, 8} },
			claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
				legacyClaimCnt.Add(1)
				return ssqueue.ClaimWorkResp{}, errors.New("unexpected legacy ClaimWork call")
			},
		},
		primaryNodesFn: func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), primaryNodes...)
		},
		claimWorkNodeFn: func(ctx context.Context, req ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
			mu.Lock()
			activePollers[req.NodeID]++
			if len(activePollers) > maxPollers {
				maxPollers = len(activePollers)
			}
			mu.Unlock()
			defer func() {
				mu.Lock()
				activePollers[req.NodeID]--
				if activePollers[req.NodeID] == 0 {
					delete(activePollers, req.NodeID)
				}
				mu.Unlock()
			}()

			switch req.NodeID {
			case "node-a":
				go func() {
					<-ctx.Done()
					nodeACanOnce.Do(func() { close(nodeACanceled) })
				}()
				mu.Lock()
				if !served["node-a"] {
					served["node-a"] = true
					mu.Unlock()
					return ssqueue.ClaimWorkNodeResp{
						ShardID:           1,
						PrimaryShardCount: 4,
						ClaimWorkResp: ssqueue.ClaimWorkResp{
							Pointer: ptrA,
							Items:   []stqueue.ClaimedItem{ciA},
						},
					}, nil
				}
				// Drain node-a and move its primaries to node-c!
				if drainedNodeA.CompareAndSwap(false, true) {
					primaryNodes = []string{"node-b", "node-c"}
				}
				mu.Unlock()
				return ssqueue.ClaimWorkNodeResp{
					ShardID:           0,
					PrimaryShardCount: 0,
				}, nil
			case "node-b":
				mu.Lock()
				if !served["node-b"] {
					served["node-b"] = true
					mu.Unlock()
					return ssqueue.ClaimWorkNodeResp{
						ShardID:           5,
						PrimaryShardCount: 4,
						ClaimWorkResp: ssqueue.ClaimWorkResp{
							Pointer: ptrB,
							Items:   []stqueue.ClaimedItem{ciB},
						},
					}, nil
				}
				mu.Unlock()
			case "node-c":
				mu.Lock()
				if !served["node-c"] {
					served["node-c"] = true
					mu.Unlock()
					return ssqueue.ClaimWorkNodeResp{
						ShardID:           2,
						PrimaryShardCount: 4,
						ClaimWorkResp: ssqueue.ClaimWorkResp{
							Pointer: ptrC,
							Items:   []stqueue.ClaimedItem{ciC},
						},
					}, nil
				}
				mu.Unlock()
			}
			<-ctx.Done()
			return ssqueue.ClaimWorkNodeResp{}, ctx.Err()
		},
	}

	sh, err := ssqueue.NewCluster(cli, ssqueue.NewMemKV(sys.NewRealClock()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	sem := newAuditingSemaphore(4)
	rt := queue.QueueScannerRuntime{
		WorkerSemaphore: sem,
		Dispatch: func(ctx context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
			defer sem.Release(1)
			mu.Lock()
			dispatched[item.I.ID] = true
			if len(dispatched) == 3 {
				allDispOnce.Do(func() { close(allDispatched) })
			}
			mu.Unlock()
			var zero queue.DispatchedItem
			return zero, nil
		},
	}

	done := make(chan error, 1)
	go func() { done <- sh.Run(ctx, rt) }()

	select {
	case <-allDispatched:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for items across node-a, node-b, and newly promoted node-c")
	}

	select {
	case <-nodeACanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("expected drained node-a poller to be canceled promptly")
	}

	cancel()
	require.NoError(t, <-done)

	require.Zero(t, legacyClaimCnt.Load(), "must use ClaimWorkNode instead of per-shard ClaimWork")
	mu.Lock()
	require.LessOrEqual(t, maxPollers, 3, "must run at most 1 poller per primary node (not 8 per shard)")
	mu.Unlock()
	cur, _, violations := sem.stats()
	require.Zero(t, violations)
	require.Zero(t, cur)
}

func TestScannerClusterNodeLoops_DrainWhileAnotherNodeIsIdle(t *testing.T) {
	const count = 32
	pending := make(chan stqueue.ClaimedItem, count)
	acct, env := uuid.New(), uuid.New()
	for i := range count {
		_, item := makeFakeClaimedItem(t, acct, env, uuid.New(), fmt.Sprintf("job-%d", i), uint64(i+1), time.Now())
		pending <- item
	}

	// keep the idle poll open until shutdown.  the busy node needs the
	// only worker slot for each of its pointers.
	parked := make(chan struct{})
	cli := &fakeNodeClusterQueueClient{
		primaryNodesFn: func() []string { return []string{"idle", "busy"} },
		claimWorkNodeFn: func(ctx context.Context, req ssqueue.ClaimWorkNodeReq) (ssqueue.ClaimWorkNodeResp, error) {
			if req.NodeID == "idle" {
				close(parked)
				<-ctx.Done()
				return ssqueue.ClaimWorkNodeResp{}, ctx.Err()
			}
			select {
			case <-ctx.Done():
				return ssqueue.ClaimWorkNodeResp{}, ctx.Err()
			case <-parked:
			}
			select {
			case <-ctx.Done():
				return ssqueue.ClaimWorkNodeResp{}, ctx.Err()
			case item := <-pending:
				return ssqueue.ClaimWorkNodeResp{
					ShardID:           1,
					PrimaryShardCount: 1,
					ClaimWorkResp: ssqueue.ClaimWorkResp{
						Pointer: item.Pointer,
						Items:   []stqueue.ClaimedItem{item},
					},
				}, nil
			}
		},
	}
	sh, err := ssqueue.NewCluster(cli, ssqueue.NewMemKV(sys.NewRealClock()))
	require.NoError(t, err)
	defer sh.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sem := newAuditingSemaphore(1)
	var dispatched atomic.Int32
	err = sh.Run(ctx, queue.QueueScannerRuntime{
		WorkerSemaphore: sem,
		Dispatch: func(ctx context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
			sem.Release(1)
			if dispatched.Add(1) == count {
				cancel()
			}
			return nil, nil
		},
	})
	require.NoError(t, err)
	require.EqualValues(t, count, dispatched.Load())
	cur, _, violations := sem.stats()
	require.Zero(t, cur)
	require.Zero(t, violations)
}

type claimWorkNodeAuditingTransport struct {
	inner cluster.RPCTransport

	claimWorkSingleCount atomic.Int64
	claimWorkNodeCount   atomic.Int64
	claimWorkNodeInFlight atomic.Int64
	claimWorkNodeMaxConc  atomic.Int64
}

func (tr *claimWorkNodeAuditingTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID == cluster.MsgQueueClaimWork {
		tr.claimWorkSingleCount.Add(1)
	}
	if msgID == cluster.MsgQueueClaimWorkNode {
		tr.claimWorkNodeCount.Add(1)
	}
	return tr.inner.Call(ctx, addr, msgID, payload)
}

func (tr *claimWorkNodeAuditingTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID == cluster.MsgQueueClaimWork {
		tr.claimWorkSingleCount.Add(1)
	}
	if msgID == cluster.MsgQueueClaimWorkNode {
		tr.claimWorkNodeCount.Add(1)
		cur := tr.claimWorkNodeInFlight.Add(1)
		for {
			prev := tr.claimWorkNodeMaxConc.Load()
			if cur <= prev || tr.claimWorkNodeMaxConc.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer tr.claimWorkNodeInFlight.Add(-1)
	}
	return tr.inner.CallBulk(ctx, addr, msgID, payload)
}

func TestClusterE2E_MultiShard_ClaimWorkNode_AndFailover(t *testing.T) {
	// 3 nodes, 6 queue shards (2 primary shards per node on average), RF=2.
	tc := newSSQueueTCPCluster(t, 3, 1, 6, 2)
	ctx := context.Background()

	auditTr := &claimWorkNodeAuditingTransport{inner: tc.clientTr}
	seeds := make([]string, len(tc.nodeOrder))
	for i, id := range tc.nodeOrder {
		seeds[i] = tc.addrs[id]
	}
	auditedClient, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    auditTr,
		Seeds:        seeds,
		Clock:        tc.clk,
		MaxRetries:   12,
		RetryBackoff: 15 * time.Millisecond,
	})
	require.NoError(t, err)

	qCli := ssqueue.NewClusterQueueClient(auditedClient)
	kvCli := ssqueue.NewClusterKVBackend(auditedClient)

	nqc, ok := qCli.(ssqueue.NodeClusterQueueClient)
	require.True(t, ok, "NewClusterQueueClient must implement ssqueue.NodeClusterQueueClient")
	shardIDs := nqc.QueueShardIDs()
	require.Len(t, shardIDs, 6)
	primaryNodes := nqc.QueuePrimaryNodeIDs()
	require.NotEmpty(t, primaryNodes)
	require.LessOrEqual(t, len(primaryNodes), 3)

	sh, err := ssqueue.NewCluster(
		qCli,
		kvCli,
		ssqueue.WithName("cluster-cwn-e2e"),
		ssqueue.WithClientID("worker-cwn-e2e"),
		ssqueue.WithClaimBatchSize(4),
		ssqueue.WithClaimPollTimeout(1500*time.Millisecond),
		ssqueue.WithLeaseTTL(15*time.Second),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	tbl := tc.coord.Table()
	acctID, envID := uuid.New(), uuid.New()

	// Find one FunctionID routing to EACH of the 6 queue shards.
	fnByShard := make(map[uint32]uuid.UUID, len(shardIDs))
	for i, sid := range shardIDs {
		fnByShard[sid] = findUUIDForQueueShard(t, tbl, sid, uint64(0xC000+i))
	}

	// Pick a non-leader node hosting at least one Queue primary to kill mid-flight.
	var killNode string
	for _, sid := range shardIDs {
		if sr, ok := tbl.Shard(sid); ok && sr.Primary != "" && sr.Primary != tc.nodeOrder[0] {
			killNode = sr.Primary
			break
		}
	}
	require.NotEmpty(t, killNode)

	const itemsPerShard = 5
	totalJobs := len(shardIDs) * itemsPerShard
	now := time.Now().Add(-100 * time.Millisecond)

	// Enqueue phase 1: 3 items per shard across all 6 shards (18 jobs).
	for _, sid := range shardIDs {
		fnID := fnByShard[sid]
		for j := range 3 {
			id := fmt.Sprintf("cwn-p1-s%d-%d", sid, j)
			_, err := sh.EnqueueItem(ctx, queue.QueueItem{
				ID:          id,
				FunctionID:  fnID,
				WorkspaceID: envID,
				Data:        makeItem(acctID, envID, fnID, ulid.Make(), id, queue.KindStart),
			}, now.Add(time.Duration(j)*time.Millisecond), queue.EnqueueOpts{})
			require.NoError(t, err)
		}
	}

	var (
		mu          sync.Mutex
		completed   = make(map[string]int, totalJobs)
		phase1Done  = make(chan struct{})
		phase1Once  sync.Once
		allDone     = make(chan struct{})
		allDoneOnce sync.Once
		workerErr   atomic.Value
		workerWG    sync.WaitGroup
	)
	sem := util.NewTrackingSemaphore(8)
	scanCtx, scanCancel := context.WithCancel(ctx)
	defer scanCancel()

	rt := queue.QueueScannerRuntime{
		WorkerSemaphore: sem,
		Dispatch: func(dctx context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
			workerWG.Add(1)
			go func(qi queue.QueueItem) {
				defer workerWG.Done()
				defer sem.Release(1)
				for attempt := 0; ; attempt++ {
					deqErr := sh.Dequeue(ctx, qi)
					if deqErr == nil || (attempt > 0 && errors.Is(deqErr, queue.ErrQueueItemNotFound)) {
						break
					}
					if errors.Is(deqErr, stqueue.ErrMutationOutcomeUnknown) && attempt < 20 {
						time.Sleep(100 * time.Millisecond)
						continue
					}
					workerErr.Store(fmt.Errorf("Dequeue %s failed: %w", qi.ID, deqErr))
					return
				}
				mu.Lock()
				completed[qi.ID]++
				if len(completed) >= len(shardIDs)*3 {
					phase1Once.Do(func() { close(phase1Done) })
				}
				if len(completed) == totalJobs {
					allDoneOnce.Do(func() { close(allDone) })
				}
				mu.Unlock()
			}(item.I)
			var zero queue.DispatchedItem
			return zero, nil
		},
	}

	scanDone := make(chan error, 1)
	go func() { scanDone <- sh.Run(scanCtx, rt) }()

	select {
	case <-phase1Done:
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out draining phase 1 jobs across 6 shards")
	}

	// Verify ClaimWorkNode was used (ZERO legacy single-shard ClaimWork RPCs)
	// and concurrency stayed <= numNodes (3), NOT numShards (6)!
	require.Zero(t, auditTr.claimWorkSingleCount.Load(), "scanner must NOT issue per-shard MsgQueueClaimWork RPCs")
	require.Greater(t, auditTr.claimWorkNodeCount.Load(), int64(0), "scanner must issue MsgQueueClaimWorkNode RPCs")
	require.LessOrEqual(t, auditTr.claimWorkNodeMaxConc.Load(), int64(len(tc.nodeOrder)),
		"concurrent ClaimWorkNode RPCs must be <= numNodes (%d), not numShards (%d)", len(tc.nodeOrder), len(shardIDs))

	// Start Controller and kill killNode mid-flight to verify failover recovery!
	ctrl := cluster.NewController(tc.coord, tc.nodes[tc.nodeOrder[0]].ControllerConfig(cluster.ControllerConfig{
		Clock:         tc.clk,
		LeaseTTL:      600 * time.Millisecond,
		MaxDrift:      50 * time.Millisecond,
		NodeDeadAfter: 400 * time.Millisecond,
		StepInterval:  50 * time.Millisecond,
	}))
	ctrl.Start(ctx)
	t.Cleanup(ctrl.Stop)

	tc.stopNode(killNode)

	waitClusterCond(t, 15*time.Second, "all 6 queue shards promoted away from killed node", func() bool {
		cur := tc.coord.Table()
		for _, sid := range shardIDs {
			sr, ok := cur.Shard(sid)
			if !ok || sr.Primary == "" || sr.Primary == killNode || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := tc.nodes[sr.Primary].Replica(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != cluster.ModePrimary {
				return false
			}
		}
		return true
	})

	// Enqueue phase 2: 2 more items per shard across all 6 shards (12 jobs) after failover!
	for _, sid := range shardIDs {
		fnID := fnByShard[sid]
		for j := range 2 {
			id := fmt.Sprintf("cwn-p2-s%d-%d", sid, j)
			_, err := sh.EnqueueItem(ctx, queue.QueueItem{
				ID:          id,
				FunctionID:  fnID,
				WorkspaceID: envID,
				Data:        makeItem(acctID, envID, fnID, ulid.Make(), id, queue.KindStart),
			}, time.Now(), queue.EnqueueOpts{})
			require.NoError(t, err)
		}
	}

	select {
	case <-allDone:
	case <-time.After(20 * time.Second):
		mu.Lock()
		got := len(completed)
		mu.Unlock()
		t.Fatalf("timed out draining phase 2 jobs after failover: got %d/%d (err=%v)", got, totalJobs, workerErr.Load())
	}

	scanCancel()
	require.NoError(t, <-scanDone)
	workerWG.Wait()

	if v := workerErr.Load(); v != nil {
		t.Fatalf("worker error: %v", v)
	}
	require.Zero(t, auditTr.claimWorkSingleCount.Load())
	require.Zero(t, sem.Count(), "worker semaphore must not leak slots")

	finalStats, err := sh.Client().Stats(ctx)
	require.NoError(t, err)
	require.Zero(t, finalStats.BacklogSize)
	require.Zero(t, finalStats.InProgCount)
}
