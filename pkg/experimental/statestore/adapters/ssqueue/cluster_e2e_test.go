package ssqueue_test

import (
	"context"
	"crypto/rand"
	"encoding/binary"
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
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/util"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------
// 3-node TCP cluster test harness (RF=2, NumKVShards=1, NumQueueShards=2)
// -----------------------------------------------------------------------------

type ssqueueTCPCluster struct {
	t          *testing.T
	clk        sys.Clock
	coord      *cluster.MemCoordinator
	nodes      map[string]*cluster.Node
	nodeOrder  []string
	addrs      map[string]string
	transports map[string]*tcp.Transport
	handlerMu  *sync.RWMutex
	handlers   map[string]cluster.Handler
	clientTr   *tcp.Transport
	client     *cluster.Client
	ctx        context.Context
	cancel     context.CancelFunc

	closedMu    sync.Mutex
	closedNodes map[string]bool
}

func newSSQueueTCPCluster(t *testing.T, numNodes, numKVShards, numQueueShards, rf int) *ssqueueTCPCluster {
	t.Helper()

	clk := sys.NewRealClock()
	leaseTTL := 600 * time.Millisecond
	maxDrift := 50 * time.Millisecond
	reportInterval := 75 * time.Millisecond

	nodeIDs := make([]string, numNodes)
	azs := []string{"az-a", "az-b", "az-c"}
	addrs := make(map[string]string, numNodes)
	transports := make(map[string]*tcp.Transport, numNodes)
	var handlerMu sync.RWMutex
	handlers := make(map[string]cluster.Handler, numNodes)

	for i := range numNodes {
		id := fmt.Sprintf("sqn%d", i+1)
		nodeIDs[i] = id
		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: 2,
			BulkStreamsPerNode:    2,
		})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nodeID]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, cluster.ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		require.NoError(t, err, "tcp listen %s", id)
		transports[id] = tr
		addrs[id] = addr
	}

	coord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   nodeIDs[0],
		LeaderAddr: addrs[nodeIDs[0]],
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})

	initNodes := make([]cluster.NodeRow, numNodes)
	for i, id := range nodeIDs {
		initNodes[i] = cluster.NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[i%len(azs)],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	_, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdInit,
		Nodes:          initNodes,
		RF:             rf,
		NumKVShards:    numKVShards,
		NumQueueShards: numQueueShards,
		LeaseTTLMS:     leaseTTL.Milliseconds(),
		MaxDriftMS:     maxDrift.Milliseconds(),
	})
	if err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	nodes := make(map[string]*cluster.Node, numNodes)
	for i, id := range nodeIDs {
		dir := t.TempDir()
		node, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:                      id,
			Addr:                        addrs[id],
			AZ:                          azs[i%len(azs)],
			BootID:                      id + "-boot-1",
			DataDir:                     dir,
			Clock:                       clk,
			Coordinator:                 coord,
			Transport:                   transports[id],
			ReportInterval:              reportInterval,
			KeyTTL:                      24 * time.Hour,
			ClaimTTL:                    24 * time.Hour,
			KVCacheBytes:                64 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             4 << 20,
			KVPebblePoolDBs:             2,
			QueueColdIndexMemTableBytes: 4 << 20,
			QueueUseMemColdIndex:        true,
			QueueLeaderInterval:         50 * time.Millisecond,
			QueueMaintInterval:          500 * time.Millisecond,
			KVCommitPersistInterval:     25 * time.Millisecond,
			KVCommitPersistMinInterval:  5 * time.Millisecond,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(4 << 20),
				engine.WithMaxOverflowBytes(8 << 20),
				engine.WithMaxRuns(64),
			},
		})
		if err != nil {
			cancel()
			t.Fatalf("NewNode %s: %v", id, err)
		}
		nodes[id] = node
		handlerMu.Lock()
		handlers[id] = node.HandleRPC
		handlerMu.Unlock()
	}

	for _, id := range nodeIDs {
		if err := nodes[id].Start(ctx); err != nil {
			cancel()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	waitClusterCond(t, 15*time.Second, "all KV and Queue shard primaries open and synced", func() bool {
		tbl := coord.Table()
		if len(tbl.KVShardIDs) != numKVShards || len(tbl.QueueShardIDs) != numQueueShards {
			return false
		}
		allShards := append(append([]uint32(nil), tbl.KVShardIDs...), tbl.QueueShardIDs...)
		for _, sid := range allShards {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodes[sr.Primary].Replica(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != cluster.ModePrimary {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				if nodes[peer].Replica(sid) == nil {
					return false
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					return false
				}
			}
		}
		return true
	})

	for _, id := range nodeIDs {
		_, err := nodes[id].SendReport(ctx)
		require.NoError(t, err, "initial SendReport %s", id)
	}

	seeds := make([]string, len(nodeIDs))
	for i, id := range nodeIDs {
		seeds[i] = addrs[id]
	}
	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    clientTr,
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   12,
		RetryBackoff: 15 * time.Millisecond,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewClient: %v", err)
	}

	tc := &ssqueueTCPCluster{
		t:           t,
		clk:         clk,
		coord:       coord,
		nodes:       nodes,
		nodeOrder:   nodeIDs,
		addrs:       addrs,
		transports:  transports,
		handlerMu:   &handlerMu,
		handlers:    handlers,
		clientTr:    clientTr,
		client:      client,
		ctx:         ctx,
		cancel:      cancel,
		closedNodes: make(map[string]bool),
	}
	t.Cleanup(tc.close)
	return tc
}

func (tc *ssqueueTCPCluster) stopNode(id string) {
	tc.closedMu.Lock()
	if tc.closedNodes[id] {
		tc.closedMu.Unlock()
		return
	}
	tc.closedNodes[id] = true
	tc.closedMu.Unlock()

	if tc.handlerMu != nil {
		tc.handlerMu.Lock()
		delete(tc.handlers, id)
		tc.handlerMu.Unlock()
	}
	if tr := tc.transports[id]; tr != nil {
		_ = tr.Close()
	}
	if n := tc.nodes[id]; n != nil {
		_ = n.Close()
	}
}

func (tc *ssqueueTCPCluster) close() {
	tc.cancel()
	if tc.clientTr != nil {
		_ = tc.clientTr.Close()
	}
	for _, id := range tc.nodeOrder {
		tc.stopNode(id)
	}
	_ = tc.coord.Close()
}

func waitClusterCond(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func findUUIDForQueueShard(t *testing.T, tbl *cluster.Table, shardID uint32, salt uint64) uuid.UUID {
	t.Helper()
	for i := range uint64(100_000) {
		var b [16]byte
		binary.LittleEndian.PutUint64(b[0:8], salt)
		binary.LittleEndian.PutUint64(b[8:16], i)
		if sr, ok := tbl.RouteQueueGroup(b); ok && sr.ShardID == shardID {
			return uuid.UUID(b)
		}
	}
	t.Fatalf("failed to find UUID routing to queue shard %d", shardID)
	return uuid.Nil
}

// -----------------------------------------------------------------------------
// Queue lease and request validation tests
// -----------------------------------------------------------------------------

func TestNewClusterRejectsNilKV(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lb.Close() })

	_, err = ssqueue.NewCluster(lb, nil, ssqueue.WithClock(clk))
	require.Error(t, err, "NewCluster must reject nil KV backend instead of falling back to MemKV")

	_, err = ssqueue.NewCluster(nil, ssqueue.NewMemKV(clk))
	require.Error(t, err, "NewCluster must reject nil QueueClient")

	// Providing KV via WithKV option when positional kvBackend is nil is accepted.
	sh, err := ssqueue.NewCluster(lb, nil, ssqueue.WithClock(clk), ssqueue.WithKV(ssqueue.NewMemKV(clk)))
	require.NoError(t, err)
	require.NoError(t, sh.Close())
}

type d11HookQueueClient struct {
	ssqueue.QueueClient

	enqueueFn           func(ctx context.Context, req ssqueue.EnqueueReq) (stqueue.EnqueueResp, error)
	getItemFn           func(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error)
	confirmLeaseFn      func(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error)
	confirmLeaseBatchFn func(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error)
	extendLeaseFn       func(ctx context.Context, req stqueue.ExtendLeaseReq) (int64, error)
	unclaimAndParkFn    func(ctx context.Context, req stqueue.UnclaimAndParkReq) error
	parkBucketFn        func(ctx context.Context, req stqueue.ParkBucketReq) error
	peekPointerFn       func(ctx context.Context, req stqueue.PeekPointerReq) (stqueue.PeekPointerResp, error)
	mutateItemFn        func(ctx context.Context, req stqueue.MutateItemByIDReq) error
	itemsByGroupFn      func(ctx context.Context, req stqueue.ItemsByGroupReq) (stqueue.ItemsByGroupResp, error)
	cancelGroupFn       func(ctx context.Context, req stqueue.CancelGroupReq) error
}

func (h *d11HookQueueClient) Enqueue(ctx context.Context, req ssqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
	if h.enqueueFn != nil {
		return h.enqueueFn(ctx, req)
	}
	return h.QueueClient.Enqueue(ctx, req)
}

func (h *d11HookQueueClient) GetItem(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
	if h.getItemFn != nil {
		return h.getItemFn(ctx, req)
	}
	return h.QueueClient.GetItem(ctx, req)
}

func (h *d11HookQueueClient) ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
	if h.confirmLeaseFn != nil {
		return h.confirmLeaseFn(ctx, req)
	}
	return h.QueueClient.ConfirmLease(ctx, req)
}

func (h *d11HookQueueClient) ConfirmLeaseBatch(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
	if h.confirmLeaseBatchFn != nil {
		return h.confirmLeaseBatchFn(ctx, req)
	}
	if h.confirmLeaseFn != nil {
		res := make([]stqueue.ConfirmLeaseItemResult, len(req.Items))
		for i, item := range req.Items {
			exp, err := h.confirmLeaseFn(ctx, item)
			res[i] = stqueue.ConfirmLeaseItemResult{LeaseExpiresAtMS: exp, Err: err}
		}
		return stqueue.ConfirmLeaseBatchResp{Results: res}, nil
	}
	return h.QueueClient.ConfirmLeaseBatch(ctx, req)
}

func (h *d11HookQueueClient) ExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) (int64, error) {
	if h.extendLeaseFn != nil {
		return h.extendLeaseFn(ctx, req)
	}
	return h.QueueClient.ExtendLease(ctx, req)
}

func (h *d11HookQueueClient) UnclaimAndPark(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
	if h.unclaimAndParkFn != nil {
		return h.unclaimAndParkFn(ctx, req)
	}
	return h.QueueClient.UnclaimAndPark(ctx, req)
}

func (h *d11HookQueueClient) ParkBucket(ctx context.Context, req stqueue.ParkBucketReq) error {
	if h.parkBucketFn != nil {
		return h.parkBucketFn(ctx, req)
	}
	return h.QueueClient.ParkBucket(ctx, req)
}

func (h *d11HookQueueClient) PeekPointer(ctx context.Context, req stqueue.PeekPointerReq) (stqueue.PeekPointerResp, error) {
	if h.peekPointerFn != nil {
		return h.peekPointerFn(ctx, req)
	}
	return h.QueueClient.PeekPointer(ctx, req)
}

func (h *d11HookQueueClient) MutateItemByID(ctx context.Context, req stqueue.MutateItemByIDReq) error {
	if h.mutateItemFn != nil {
		return h.mutateItemFn(ctx, req)
	}
	return h.QueueClient.MutateItemByID(ctx, req)
}

func (h *d11HookQueueClient) ItemsByGroup(ctx context.Context, req stqueue.ItemsByGroupReq) (stqueue.ItemsByGroupResp, error) {
	if h.itemsByGroupFn != nil {
		return h.itemsByGroupFn(ctx, req)
	}
	return h.QueueClient.ItemsByGroup(ctx, req)
}

func (h *d11HookQueueClient) CancelGroup(ctx context.Context, req stqueue.CancelGroupReq) error {
	if h.cancelGroupFn != nil {
		return h.cancelGroupFn(ctx, req)
	}
	return h.QueueClient.CancelGroup(ctx, req)
}

func TestD11_AtomicSingletonOnMutationOutcomeUnknown(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

	mkSingletonItem := func(id, sglKey string, runID ulid.ULID) queue.QueueItem {
		it := makeItem(acctID, envID, fnID, runID, id, queue.KindStart)
		it.Singleton = &queue.Singleton{Key: sglKey}
		return queue.QueueItem{
			ID:          id,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        it,
		}
	}

	t.Run("committed_item_owns_singleton_and_retry_is_idempotent", func(t *testing.T) {
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { _ = lb.Close() })

		var dropFirst atomic.Bool
		dropFirst.Store(true)
		hook := &d11HookQueueClient{
			QueueClient: lb,
			enqueueFn: func(ctx context.Context, req ssqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
				if dropFirst.CompareAndSwap(true, false) {
					// Simulate atomic WAL commit on server before reply is lost.
					_, enqErr := lb.Enqueue(ctx, req)
					require.NoError(t, enqErr)
					return stqueue.EnqueueResp{}, stqueue.ErrMutationOutcomeUnknown
				}
				return lb.Enqueue(ctx, req)
			},
		}
		sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		runID := ulid.Make()
		item1 := mkSingletonItem("sgl-committed", "lock-committed", runID)
		_, err = sh.EnqueueItem(ctx, item1, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, stqueue.ErrMutationOutcomeUnknown)

		// Lock was acquired atomically with the item; retry hits ErrQueueItemExists and lock remains held.
		held, err := sh.SingletonGetRunID(ctx, scope, "lock-committed")
		require.NoError(t, err)
		require.NotNil(t, held)
		require.Equal(t, runID, *held)

		_, err = sh.EnqueueItem(ctx, item1, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, queue.ErrQueueItemExists)

		// Lease & Dequeue step 1 -> lock atomically released!
		lid, err := sh.Lease(ctx, item1, 10*time.Second, clk.Now())
		require.NoError(t, err)
		item1.LeaseID = lid
		require.NoError(t, sh.Dequeue(ctx, item1, queue.DequeueMatchItemLease()))

		held, err = sh.SingletonGetRunID(ctx, scope, "lock-committed")
		require.NoError(t, err)
		require.Nil(t, held, "singleton lock must atomically release when final item dequeues")

		// Late retry of completed step 1 hits seenRing (ErrQueueItemExists) and MUST NOT re-acquire lock!
		_, err = sh.EnqueueItem(ctx, item1, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, queue.ErrQueueItemExists)
		held, err = sh.SingletonGetRunID(ctx, scope, "lock-committed")
		require.NoError(t, err)
		require.Nil(t, held, "seenRing duplicate retry must NOT re-acquire singleton lock")
	})

	t.Run("uncommitted_item_never_acquires_singleton", func(t *testing.T) {
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { _ = lb.Close() })

		var failFirst atomic.Bool
		failFirst.Store(true)
		hook := &d11HookQueueClient{
			QueueClient: lb,
			enqueueFn: func(ctx context.Context, req ssqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
				if failFirst.CompareAndSwap(true, false) {
					return stqueue.EnqueueResp{}, stqueue.ErrMutationOutcomeUnknown
				}
				return lb.Enqueue(ctx, req)
			},
		}
		sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		run1 := ulid.Make()
		_, err = sh.EnqueueItem(ctx, mkSingletonItem("sgl-absent", "lock-absent", run1), clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(t, err, stqueue.ErrMutationOutcomeUnknown)

		// Because lock acquisition is atomic with WAL enqueue, an uncommitted write NEVER leaks a lock!
		held, err := sh.SingletonGetRunID(ctx, scope, "lock-absent")
		require.NoError(t, err)
		require.Nil(t, held, "uncommitted enqueue must never leave an orphaned singleton lock")

		// Another run can immediately acquire the lock without any reconciler or rollback.
		run2 := ulid.Make()
		_, err = sh.EnqueueItem(ctx, mkSingletonItem("sgl-run2", "lock-absent", run2), clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)
		held, err = sh.SingletonGetRunID(ctx, scope, "lock-absent")
		require.NoError(t, err)
		require.NotNil(t, held)
		require.Equal(t, run2, *held)
	})
}

func TestD11_ServerReturnedLeaseExpiryAndOutcomeUnknownUnclaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()

	lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lb.Close() })

	// Server expiry deliberately differs from local clock.NowMS() + ttl by +77_777ms.
	serverConfirmExp := clk.NowMS() + 77_777
	serverExtendExp := clk.NowMS() + 188_888

	var unclaimCalls atomic.Int32
	var parkCalls atomic.Int32
	hook := &d11HookQueueClient{
		QueueClient: lb,
		confirmLeaseFn: func(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
			_, err := lb.ConfirmLease(ctx, req)
			if err != nil {
				return 0, err
			}
			return serverConfirmExp, nil
		},
		extendLeaseFn: func(ctx context.Context, req stqueue.ExtendLeaseReq) (int64, error) {
			_, err := lb.ExtendLease(ctx, req)
			if err != nil {
				return 0, err
			}
			return serverExtendExp, nil
		},
		unclaimAndParkFn: func(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
			n := unclaimCalls.Add(1)
			if n == 1 {
				// Force batch failure into per-item fallback.
				return stqueue.ErrInvalidLease
			}
			// First per-item call hits ErrMutationOutcomeUnknown -> must stop loop immediately.
			return engine.ErrMutationOutcomeUnknown
		},
		parkBucketFn: func(ctx context.Context, req stqueue.ParkBucketReq) error {
			parkCalls.Add(1)
			return nil
		},
	}

	sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	// Enqueue 3 items in same bucket so Leasing item[2] produces 2 bystanders
	// that trigger unclaimItemsBestEffort on return.
	var items []queue.QueueItem
	for i := range 3 {
		id := fmt.Sprintf("exp-item-%d", i)
		qi, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID:          id,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, ulid.Make(), id, queue.KindEdge),
		}, clk.Now().Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{})
		require.NoError(t, err)
		items = append(items, qi)
	}

	lid, err := sh.Lease(ctx, items[2], 10*time.Second, clk.Now())
	require.NoError(t, err)
	expMS, _, _ := ssqueue.DecodeLeaseID(*lid)
	require.Equal(t, serverConfirmExp, expMS, "Shard.Lease must use server-returned ConfirmLease expiry")

	// unclaimItemsBestEffort had 2 bystanders: 1 batch call (ErrInvalidLease) + 1
	// per-item call (ErrMutationOutcomeUnknown) -> must stop without calling item #2 or ParkBucket!
	require.Equal(t, int32(2), unclaimCalls.Load(), "unclaimItemsBestEffort must stop on ErrMutationOutcomeUnknown")
	require.Equal(t, int32(0), parkCalls.Load())

	extLid, err := sh.ExtendLease(ctx, items[2], *lid, 15*time.Second)
	require.NoError(t, err)
	extExpMS, _, _ := ssqueue.DecodeLeaseID(*extLid)
	require.Equal(t, serverExtendExp, extExpMS, "Shard.ExtendLease must use server-returned ExtendLease expiry")
}

func TestD11_PeekPointerTruncatedPaginationAndGroupScopeHints(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

	t.Run("truncated_short_pages_paginate_to_completion", func(t *testing.T) {
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { _ = lb.Close() })

		var peekCalls atomic.Int32
		hook := &d11HookQueueClient{
			QueueClient: lb,
			peekPointerFn: func(ctx context.Context, req stqueue.PeekPointerReq) (stqueue.PeekPointerResp, error) {
				peekCalls.Add(1)
				full, err := lb.PeekPointer(ctx, req)
				if err != nil {
					return stqueue.PeekPointerResp{}, err
				}
				// Simulate a <32 MiB wire cap returning at most 3 items per page with Truncated=true.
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

		// Enqueue 10 items with strictly increasing timestamps and 2 ties.
		for i := range 10 {
			id := fmt.Sprintf("trunc-%02d", i)
			at := clk.Now().Add(time.Duration(i/2) * time.Millisecond)
			_, err := sh.EnqueueItem(ctx, queue.QueueItem{
				ID:          id,
				FunctionID:  fnID,
				WorkspaceID: envID,
				Data:        makeItem(acctID, envID, fnID, ulid.Make(), id, queue.KindEdge),
			}, at, queue.EnqueueOpts{})
			require.NoError(t, err)
		}

		seq, err := sh.ItemsByPartition(ctx, scope, fnID.String(), time.Time{}, time.Time{})
		require.NoError(t, err)
		seen := make(map[string]int)
		for it := range seq {
			seen[it.ID]++
		}
		require.Len(t, seen, 10, "must paginate through all Truncated pages")
		for id, cnt := range seen {
			require.Equal(t, 1, cnt, "item %s must be yielded exactly once", id)
		}
		require.Greater(t, peekCalls.Load(), int32(3), "expected multiple paginated PeekPointer calls")
	})

	t.Run("truncated_empty_page_guards_infinite_loop", func(t *testing.T) {
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { _ = lb.Close() })

		var peekCalls atomic.Int32
		hook := &d11HookQueueClient{
			QueueClient: lb,
			peekPointerFn: func(ctx context.Context, req stqueue.PeekPointerReq) (stqueue.PeekPointerResp, error) {
				peekCalls.Add(1)
				return stqueue.PeekPointerResp{Items: nil, Truncated: true}, nil
			},
		}
		sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID:          "guard-1",
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, ulid.Make(), "guard-1", queue.KindEdge),
		}, clk.Now(), queue.EnqueueOpts{})
		require.NoError(t, err)

		seq, err := sh.ItemsByPartition(ctx, scope, fnID.String(), time.Time{}, time.Time{})
		require.NoError(t, err)
		count := 0
		for range seq {
			count++
		}
		require.Zero(t, count)
		require.Equal(t, int32(1), peekCalls.Load(), "Truncated=true with 0 items must stop immediately")
	})

	t.Run("system_scope_and_bucketFn_hints", func(t *testing.T) {
		lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { _ = lb.Close() })

		var mutateReqs []stqueue.MutateItemByIDReq
		var groupReqs []stqueue.ItemsByGroupReq
		var cancelReqs []stqueue.CancelGroupReq
		hook := &d11HookQueueClient{
			QueueClient: lb,
			mutateItemFn: func(ctx context.Context, req stqueue.MutateItemByIDReq) error {
				mutateReqs = append(mutateReqs, req)
				return lb.MutateItemByID(ctx, req)
			},
			itemsByGroupFn: func(ctx context.Context, req stqueue.ItemsByGroupReq) (stqueue.ItemsByGroupResp, error) {
				groupReqs = append(groupReqs, req)
				return lb.ItemsByGroup(ctx, req)
			},
			cancelGroupFn: func(ctx context.Context, req stqueue.CancelGroupReq) error {
				cancelReqs = append(cancelReqs, req)
				return lb.CancelGroup(ctx, req)
			},
		}

		// 1. Without bucketFn: system scope uses SystemScopeID(partitionID) or zero (never FunctionID).
		sh, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		sysScope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID, IsSystem: true}
		_ = sh.ResetAttemptsByJobID(ctx, sysScope, "missing-sys-1")
		_ = sh.RemoveQueueItem(ctx, sysScope, "debounce-sys", "missing-sys-2")
		_, _ = sh.ItemsByRunID(ctx, scope, ulid.Make())
		_ = sh.CancelGroup(ctx, ulid.Make(), scope)
		_ = sh.CancelGroup(ctx, ulid.Make(), sysScope)
		_ = sh.CancelGroup(ctx, ulid.Make())

		var zeroScope [16]byte
		require.GreaterOrEqual(t, len(mutateReqs), 2)
		require.Equal(t, zeroScope, mutateReqs[0].GroupScope, "system scope without partitionID must never use raw FunctionID")
		require.Equal(t, ssqueue.SystemScopeID("debounce-sys"), mutateReqs[len(mutateReqs)-1].GroupScope, "RemoveQueueItem on system scope must use SystemScopeID(partitionID)")
		require.Len(t, groupReqs, 1)
		require.Equal(t, zeroScope, groupReqs[0].GroupScope, "per-run ItemsByRunID must always fan-out (zero GroupScope) so system-queue items on other shards are never missed")
		require.Len(t, cancelReqs, 3)
		require.Equal(t, [16]byte(fnID), cancelReqs[0].GroupScope, "scoped CancelGroup must route by FunctionID")
		require.ElementsMatch(t, [][16]byte{
			ssqueue.SystemScopeID("job-promote:" + fnID.String()),
			ssqueue.SystemScopeID("job-promote"),
			ssqueue.SystemScopeID(queue.KindPause),
		}, cancelReqs[0].ExtraGroupScopes, "scoped CancelGroup must include run-scoped system queue scopes for O(1) routing")
		require.Equal(t, zeroScope, cancelReqs[1].GroupScope, "system-scope CancelGroup without queue name must fall back to full fan-out")
		require.Empty(t, cancelReqs[1].ExtraGroupScopes)
		require.Equal(t, zeroScope, cancelReqs[2].GroupScope, "scopeless CancelGroup must fall back to full fan-out")
		require.Empty(t, cancelReqs[2].ExtraGroupScopes)

		// 2. With bucketFn overriding L4: scope-only calls must pass zero GroupScope
		//    (safe fan-out / scatter-gather) while item-based Lease passes bucketFn's L4.
		customL4 := uuid.New()
		mutateReqs = nil
		groupReqs = nil
		cancelReqs = nil
		var leaseGetReq stqueue.GetItemReq
		hook.getItemFn = func(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
			leaseGetReq = req
			return lb.GetItem(ctx, req)
		}
		shCustom, err := ssqueue.NewCluster(hook, ssqueue.NewMemKV(clk),
			ssqueue.WithClock(clk),
			ssqueue.WithBucketFunc(func(_ context.Context, _ queue.QueueItem, def ssqueue.BucketKey) ssqueue.BucketKey {
				def.Scope.L4 = [16]byte(customL4)
				return def
			}),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, shCustom.Close()) })

		runID := ulid.Make()
		qi, err := shCustom.EnqueueItem(ctx, queue.QueueItem{
			ID:          "custom-l4-item",
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, runID, "custom-l4-item", queue.KindEdge),
		}, clk.Now(), queue.EnqueueOpts{})
		require.NoError(t, err)

		_, err = shCustom.Lease(ctx, qi, 10*time.Second, clk.Now())
		require.NoError(t, err)
		require.NotNil(t, leaseGetReq.Pointer)
		require.Equal(t, [16]byte(customL4), leaseGetReq.GroupScope, "Lease must use bucketFn-resolved L4 hint")

		_, err = shCustom.ItemsByRunID(ctx, scope, runID)
		require.NoError(t, err)
		require.Equal(t, zeroScope, groupReqs[0].GroupScope, "bucketFn-configured shard must fan-out scope-only ItemsByGroup")

		require.NoError(t, shCustom.CancelGroup(ctx, runID, scope))
		require.Equal(t, zeroScope, cancelReqs[0].GroupScope, "bucketFn-configured shard must fan-out scope-only CancelGroup")
		require.Empty(t, cancelReqs[0].ExtraGroupScopes, "bucketFn-configured shard must not set ExtraGroupScopes")
	})
}

// -----------------------------------------------------------------------------
// KV CAS Delete(expectedVersion == 0) parity across MemKV, KVStoreBackend, ClusterKVBackend
// -----------------------------------------------------------------------------

func runKVDeleteCASParitySuite(t *testing.T, kv ssqueue.KVBackend) {
	t.Helper()
	ctx := context.Background()

	k := "cas-parity-" + uuid.NewString()

	// Absent key: expectedVersion < 0 and == 0 succeed; > 0 conflicts.
	require.NoError(t, kv.Delete(ctx, k, -1))
	require.NoError(t, kv.Delete(ctx, k, 0))
	require.ErrorIs(t, kv.Delete(ctx, k, 1), ssqueue.ErrKVConflict)

	// Create-if-absent (NX, expectedVersion == 0).
	ver1, err := kv.Put(ctx, k, []byte("val-1"), 0, 0)
	require.NoError(t, err)
	require.Greater(t, ver1, uint64(0))

	// Put NX when key exists -> ErrKVConflict.
	_, err = kv.Put(ctx, k, []byte("val-dup"), 0, 0)
	require.ErrorIs(t, err, ssqueue.ErrKVConflict)

	// Delete(expectedVersion == 0) when key exists -> ErrKVConflict and key MUST survive!
	require.ErrorIs(t, kv.Delete(ctx, k, 0), ssqueue.ErrKVConflict)
	ent, ok, err := kv.Get(ctx, k)
	require.NoError(t, err)
	require.True(t, ok, "Delete(expectedVersion==0) conflict must not delete live key")
	require.Equal(t, []byte("val-1"), ent.Value)
	require.Equal(t, ver1, ent.Version)

	// Delete with wrong positive version -> ErrKVConflict.
	require.ErrorIs(t, kv.Delete(ctx, k, int64(ver1+99)), ssqueue.ErrKVConflict)
	_, ok, err = kv.Get(ctx, k)
	require.NoError(t, err)
	require.True(t, ok)

	// Delete with exact version -> succeeds and removes key.
	require.NoError(t, kv.Delete(ctx, k, int64(ver1)))
	_, ok, err = kv.Get(ctx, k)
	require.NoError(t, err)
	require.False(t, ok)

	// Unconditional delete (< 0) removes live key.
	_, err = kv.Put(ctx, k, []byte("val-2"), 0, -1)
	require.NoError(t, err)
	require.NoError(t, kv.Delete(ctx, k, -1))
	_, ok, err = kv.Get(ctx, k)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestKVBackend_DeleteZeroCASParity_LocalBackends(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))

	t.Run("MemKV", func(t *testing.T) {
		runKVDeleteCASParitySuite(t, ssqueue.NewMemKV(clk))
	})

	t.Run("KVStoreBackend", func(t *testing.T) {
		memEng := kvengine.NewMemEngine()
		var tbl *kvengine.Table
		var lsn uint64
		log := kvTestLog{
			stage: func() uint64 { lsn++; return lsn },
			finish: func(cur uint64) {
				tbl.AdvanceCommit(cur)
				_ = tbl.Commit(cur)
			},
		}
		var err error
		tbl, err = kvengine.NewTable(kvengine.TableOptions{
			Engine: memEng,
			Log:    log,
			Clock:  clk,
		})
		require.NoError(t, err)
		runKVDeleteCASParitySuite(t, ssqueue.NewKVStoreBackend(tbl))
	})
}

// -----------------------------------------------------------------------------
// End-to-End 3-Node TCP Cluster Test: ssqueue.NewCluster over *cluster.Client
// -----------------------------------------------------------------------------

func TestClusterE2E_ThreeNodeTCP_SSQueue(t *testing.T) {
	tc := newSSQueueTCPCluster(t, 3, 1, 2, 2)
	ctx := context.Background()

	qCli := ssqueue.NewClusterQueueClient(tc.client)
	kvCli := ssqueue.NewClusterKVBackend(tc.client)

	// Verify NewCluster rejects nil KV even with a real ClusterQueueClient.
	_, err := ssqueue.NewCluster(qCli, nil)
	require.Error(t, err, "NewCluster must reject nil KV backend")

	// Verify ClusterKVBackend Delete(0) CAS parity matches MemKV and KVStoreBackend.
	t.Run("cluster_kv_delete_zero_cas_parity", func(t *testing.T) {
		runKVDeleteCASParitySuite(t, kvCli)
	})

	// Verify ClusterQueueClient exposes both queue shard IDs.
	cqc, ok := qCli.(ssqueue.ClusterQueueClient)
	require.True(t, ok, "NewClusterQueueClient must implement ssqueue.ClusterQueueClient")
	shardIDs := cqc.QueueShardIDs()
	require.Len(t, shardIDs, 2)

	tbl := tc.coord.Table()
	acctID := uuid.New()
	envID := uuid.New()
	fnA := findUUIDForQueueShard(t, tbl, shardIDs[0], 0xA001)
	fnB := findUUIDForQueueShard(t, tbl, shardIDs[1], 0xB002)
	scopeA := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnA}
	scopeB := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnB}

	shard, err := ssqueue.NewCluster(
		qCli,
		kvCli,
		ssqueue.WithName("cluster-e2e"),
		ssqueue.WithClientID("worker-e2e"),
		ssqueue.WithClaimBatchSize(4),
		ssqueue.WithClaimPollTimeout(1500*time.Millisecond),
		ssqueue.WithLeaseTTL(15*time.Second),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	// 1. Enqueue + Singleton + Duplicate detection + KV operations across cluster.
	runSgl1 := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)
	runSgl2 := ulid.MustNew(ulid.Timestamp(time.Now().Add(time.Millisecond)), rand.Reader)
	sglItem1 := makeItem(acctID, envID, fnA, runSgl1, "e2e-sgl-1", queue.KindStart)
	sglItem1.Singleton = &queue.Singleton{Key: "e2e-sgl-key"}

	qiSgl1, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "e2e-sgl-1",
		FunctionID:  fnA,
		WorkspaceID: envID,
		Data:        sglItem1,
	}, time.Now().Add(10*time.Minute), queue.EnqueueOpts{})
	require.NoError(t, err)

	// Second distinct run with the same singleton key MUST fail with ErrQueueItemSingletonExists.
	sglItem2 := makeItem(acctID, envID, fnA, runSgl2, "e2e-sgl-2", queue.KindStart)
	sglItem2.Singleton = &queue.Singleton{Key: "e2e-sgl-key"}
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "e2e-sgl-2",
		FunctionID:  fnA,
		WorkspaceID: envID,
		Data:        sglItem2,
	}, time.Now().Add(10*time.Minute), queue.EnqueueOpts{})
	require.ErrorIs(t, err, queue.ErrQueueItemSingletonExists)

	// Duplicate live item ID for same run MUST fail with ErrQueueItemExists carrying ExistingGroupID.
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "e2e-sgl-1",
		FunctionID:  fnA,
		WorkspaceID: envID,
		Data:        sglItem1,
	}, time.Now().Add(10*time.Minute), queue.EnqueueOpts{})
	require.ErrorIs(t, err, queue.ErrQueueItemExists)

	// 2. Lease / ExtendLease (server-returned expiry) / Requeue / Dequeue.
	lid, err := shard.Lease(ctx, qiSgl1, 12*time.Second, time.Now())
	require.NoError(t, err)
	require.NotNil(t, lid)

	storedLeased, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{
		ItemIDHash: ssqueue.ItemIDHash(qiSgl1.ID),
		GroupScope: [16]byte(fnA),
	})
	require.NoError(t, err)
	leaseExpMS, _, _ := ssqueue.DecodeLeaseID(*lid)
	require.Equal(t, storedLeased.LeaseExpiresAtMS, leaseExpMS, "LeaseID expiry must match server LeaseExpiresAtMS")
	require.NotZero(t, storedLeased.LeaseToken)
	require.True(t, storedLeased.LogicalToken.IsValid())

	time.Sleep(20 * time.Millisecond)
	extLid, err := shard.ExtendLease(ctx, qiSgl1, *lid, 20*time.Second)
	require.NoError(t, err)
	require.NotNil(t, extLid)

	storedExt, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{
		ItemIDHash: ssqueue.ItemIDHash(qiSgl1.ID),
		GroupScope: [16]byte(fnA),
	})
	require.NoError(t, err)
	extExpMS, _, _ := ssqueue.DecodeLeaseID(*extLid)
	require.Equal(t, storedExt.LeaseExpiresAtMS, extExpMS, "ExtendLease LeaseID expiry must match server LeaseExpiresAtMS")
	require.Greater(t, extExpMS, leaseExpMS)

	// Requeue leased item with Attempt=3, then ResetAttemptsByJobID -> Attempt=0.
	qiSgl1.LeaseID = extLid
	qiSgl1.Data.Attempt = 3
	require.NoError(t, shard.Requeue(ctx, qiSgl1, time.Now().Add(10*time.Minute)))
	loaded, err := shard.LoadQueueItem(ctx, qiSgl1.ID)
	require.NoError(t, err)
	require.Equal(t, 3, loaded.Data.Attempt)

	require.NoError(t, shard.ResetAttemptsByJobID(ctx, scopeA, qiSgl1.ID))
	loaded, err = shard.LoadQueueItem(ctx, qiSgl1.ID)
	require.NoError(t, err)
	require.Equal(t, 0, loaded.Data.Attempt)

	// Re-lease and Dequeue -> singleton lock releases automatically when run hits 0 outstanding jobs.
	lid2, err := shard.Lease(ctx, qiSgl1, 10*time.Second, time.Now())
	require.NoError(t, err)
	qiSgl1.LeaseID = lid2
	require.NoError(t, shard.Dequeue(ctx, qiSgl1))
	heldAfter, err := shard.SingletonGetRunID(ctx, scopeA, "e2e-sgl-key")
	require.NoError(t, err)
	require.Nil(t, heldAfter, "singleton lock must release after final run item dequeues")

	// 3. ItemsByRunID, InspectRun, Inspect, CancelGroup (with GroupScope hint), RemoveQueueItem.
	runCancel := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)
	runRemove := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)
	futureAt := time.Now().Add(10 * time.Minute)

	for i := range 3 {
		id := fmt.Sprintf("e2e-cancel-%d", i)
		_, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          id,
			FunctionID:  fnA,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnA, runCancel, id, queue.KindEdge),
		}, futureAt.Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{})
		require.NoError(t, err)
	}
	remQI, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "e2e-remove-1",
		FunctionID:  fnB,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnB, runRemove, "e2e-remove-1", queue.KindEdge),
	}, futureAt, queue.EnqueueOpts{})
	require.NoError(t, err)

	byRun, err := shard.ItemsByRunID(ctx, scopeA, runCancel)
	require.NoError(t, err)
	require.Len(t, byRun, 3)

	runInsp, err := shard.InspectRun(ctx, runCancel)
	require.NoError(t, err)
	require.Len(t, runInsp.Items, 3)

	snap, err := shard.Inspect(ctx, ssqueue.InspectOptions{GroupScope: &fnA})
	require.NoError(t, err)
	require.Equal(t, int64(4), snap.Stats.BacklogSize)
	require.NotNil(t, snap.GroupSketch)

	// CancelGroup with explicit scopeA (populates GroupScope + run-scoped system queue hints -> O(1) routed cancel).
	require.NoError(t, shard.CancelGroup(ctx, runCancel, scopeA))
	byRunAfter, err := shard.ItemsByRunID(ctx, scopeA, runCancel)
	require.NoError(t, err)
	require.Empty(t, byRunAfter)

	// RemoveQueueItem removes item on shard 1.
	require.NoError(t, shard.RemoveQueueItem(ctx, scopeB, fnB.String(), remQI.ID))
	existsRem, err := shard.ItemExists(ctx, scopeB, remQI.ID)
	require.NoError(t, err)
	require.False(t, existsRem)

	// 4. Scanner.Run() across both queue shards + mid-flight primary kill & failover!
	// Choose a queue shard whose current primary is not the coordinator leader
	// (nodeOrder[0]) so the coordinator leader stays alive to process both
	// failover election and sibling-shard timeout shrinks over real TCP.
	failoverShardID := shardIDs[0]
	leasedFn := fnA
	otherFn := fnB
	if sr0, ok := tc.coord.Table().Shard(shardIDs[0]); ok && sr0.Primary == tc.nodeOrder[0] {
		failoverShardID = shardIDs[1]
		leasedFn = fnB
		otherFn = fnA
	}

	const (
		itemsPerShard = 10
		totalJobs     = itemsPerShard * 2
	)
	now := time.Now().Add(-100 * time.Millisecond)

	// keep one lease active across failover so ExtendLease reaches the new primary.
	leasedJobID := "e2e-failover-leased"
	leasedQI, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          leasedJobID,
		FunctionID:  leasedFn,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, leasedFn, ulid.Make(), leasedJobID, queue.KindStart),
	}, now, queue.EnqueueOpts{})
	require.NoError(t, err)
	leasedStoredID := leasedQI.ID

	for i := range itemsPerShard - 1 {
		idA := fmt.Sprintf("e2e-scan-A-%02d", i)
		_, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          idA,
			FunctionID:  leasedFn,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, leasedFn, ulid.Make(), idA, queue.KindStart),
		}, now.Add(time.Duration(i+1)*time.Millisecond), queue.EnqueueOpts{})
		require.NoError(t, err)
	}
	for i := range itemsPerShard {
		idB := fmt.Sprintf("e2e-scan-B-%02d", i)
		_, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          idB,
			FunctionID:  otherFn,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, otherFn, ulid.Make(), idB, queue.KindStart),
		}, now.Add(time.Duration(i+1)*time.Millisecond), queue.EnqueueOpts{})
		require.NoError(t, err)
	}

	var (
		mu              sync.Mutex
		completed       = make(map[string]int)
		leasedStarted   = make(chan struct{})
		leasedStartOnce sync.Once
		resumeJob       = make(chan struct{})
		allDone         = make(chan struct{})
		allDoneOnce     sync.Once
		leasedExtendErr atomic.Value
		workerWG        sync.WaitGroup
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

				// Every cluster-dispatched item MUST have a confirmed LeaseID with a valid expiry.
				if qi.LeaseID == nil || qi.LeaseID.Timestamp().Before(time.Now()) {
					leasedExtendErr.Store(fmt.Errorf("item %s missing valid confirmed LeaseID", qi.ID))
					return
				}

				if qi.ID == leasedStoredID {
					leasedStartOnce.Do(func() { close(leasedStarted) })
					<-resumeJob
					// ExtendLease on the NEW primary after shard 0 failover!
					newLid, extErr := shard.ExtendLease(ctx, qi, *qi.LeaseID, 15*time.Second)
					if extErr != nil {
						leasedExtendErr.Store(fmt.Errorf("ExtendLease after failover failed: %w", extErr))
						return
					}
					qi.LeaseID = newLid
				}

				// With batch ConfirmLease, sibling jobs from the same ClaimWork batch
				// dispatch concurrently with leasedStoredID and may have an AckLease
				// RPC in flight when the primary is killed mid-flight. Retry ambiguous
				// Dequeue outcomes after failover; ErrQueueItemNotFound on retry means
				// the pre-crash ack already committed.
				for attempt := 0; ; attempt++ {
					deqErr := shard.Dequeue(ctx, qi)
					if deqErr == nil || (attempt > 0 && errors.Is(deqErr, queue.ErrQueueItemNotFound)) {
						break
					}
					if errors.Is(deqErr, stqueue.ErrMutationOutcomeUnknown) && attempt < 20 {
						time.Sleep(100 * time.Millisecond)
						continue
					}
					leasedExtendErr.Store(fmt.Errorf("Dequeue %s failed: %w", qi.ID, deqErr))
					return
				}

				mu.Lock()
				completed[qi.ID]++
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
	go func() {
		scanDone <- shard.Run(scanCtx, rt)
	}()

	// Wait for the held item on shard 0 to be actively leased and executing.
	select {
	case <-leasedStarted:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for leased job %s to start executing", leasedJobID)
	}

	// Start a Controller on the coordinator leader node to perform crash failover election.
	srFailover, ok := tc.coord.Table().Shard(failoverShardID)
	require.True(t, ok)
	oldPrimary := srFailover.Primary
	oldTerm := srFailover.Term
	require.NotEqual(t, tc.nodeOrder[0], oldPrimary)
	var survivingFollower string
	for _, r := range srFailover.InSync {
		if r != oldPrimary {
			survivingFollower = r
			break
		}
	}
	require.NotEmpty(t, survivingFollower)

	ctrl := cluster.NewController(tc.coord, tc.nodes[tc.nodeOrder[0]].ControllerConfig(cluster.ControllerConfig{
		Clock:         tc.clk,
		LeaseTTL:      600 * time.Millisecond,
		MaxDrift:      50 * time.Millisecond,
		NodeDeadAfter: 400 * time.Millisecond,
		StepInterval:  50 * time.Millisecond,
	}))
	ctrl.Start(ctx)
	t.Cleanup(ctrl.Stop)

	// Kill failoverShardID's current primary node mid-flight!
	tc.stopNode(oldPrimary)

	// Wait for Controller to elect survivingFollower as new primary at a higher term.
	waitClusterCond(t, 15*time.Second, "failover shard promoted to new primary", func() bool {
		sr, ok := tc.coord.Table().Shard(failoverShardID)
		if !ok || sr.Primary != survivingFollower || sr.Term <= oldTerm || sr.MinCommittedTerm < sr.Term {
			return false
		}
		rep := tc.nodes[survivingFollower].Replica(failoverShardID)
		return rep != nil && rep.IsOpen() && rep.Mode() == cluster.ModePrimary
	})

	// Release the held worker so it extends its active lease and dequeues on the new primary.
	close(resumeJob)

	select {
	case <-allDone:
	case <-time.After(20 * time.Second):
		mu.Lock()
		got := len(completed)
		mu.Unlock()
		st, stErr := shard.Client().Stats(ctx)
		t.Fatalf("timed out draining backlog across failover: got %d/%d items (err=%v, semCount=%d, stats=%+v/%v)",
			got, totalJobs, leasedExtendErr.Load(), sem.Count(), st, stErr)
	}

	scanCancel()
	require.NoError(t, <-scanDone)
	workerWG.Wait()

	if v := leasedExtendErr.Load(); v != nil {
		t.Fatalf("worker error during failover drain: %v", v)
	}

	mu.Lock()
	require.Len(t, completed, totalJobs)
	for id, cnt := range completed {
		require.Equal(t, 1, cnt, "job %s executed %d times (expected exactly once)", id, cnt)
	}
	mu.Unlock()

	finalStats, err := shard.Client().Stats(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), finalStats.BacklogSize, "all backlog items must drain to 0 across both shards")
	require.Equal(t, int64(0), finalStats.InProgCount, "all in-progress leases must drain to 0 across both shards")
	require.Equal(t, int64(0), sem.Count(), "worker semaphore must not leak slots")
}
