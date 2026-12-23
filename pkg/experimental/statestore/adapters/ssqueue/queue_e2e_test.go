package ssqueue_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/util"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// offsetWallClockV2 wraps RealClock so monotonic timers and TCP/coordinator
// leases run at real speed while wall clock Now()/NowMS() can advance
// deterministically for far-future direct-to-cold and scavenge tests.
type offsetWallClockV2 struct {
	base     sys.Clock
	offsetMS atomic.Int64
}

func newOffsetWallClockV2() *offsetWallClockV2 {
	return &offsetWallClockV2{base: sys.NewRealClock()}
}

func (c *offsetWallClockV2) AdvanceWall(d time.Duration) {
	c.offsetMS.Add(d.Milliseconds())
}

func (c *offsetWallClockV2) Now() time.Time {
	return c.base.Now().Add(time.Duration(c.offsetMS.Load()) * time.Millisecond)
}

func (c *offsetWallClockV2) NowMS() int64 {
	return c.base.NowMS() + c.offsetMS.Load()
}

func (c *offsetWallClockV2) MonoNow() time.Duration {
	return c.base.MonoNow()
}

func (c *offsetWallClockV2) AfterFunc(d time.Duration, fn func()) sys.Timer {
	return c.base.AfterFunc(d, fn)
}

type ssqueueRF3TCPCluster struct {
	t          *testing.T
	clk        *offsetWallClockV2
	coord      *cluster.MemCoordinator
	ctrl       *cluster.Controller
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

func newSSQueueRF3Cluster(t *testing.T, numNodes, numKVShards, numQueueShards, queuePartCount, rf int) *ssqueueRF3TCPCluster {
	t.Helper()

	clk := newOffsetWallClockV2()
	leaseTTL := 800 * time.Millisecond
	maxDrift := 50 * time.Millisecond
	reportInterval := 75 * time.Millisecond

	nodeIDs := make([]string, numNodes)
	azs := []string{"az-a", "az-b", "az-c"}
	addrs := make(map[string]string, numNodes)
	transports := make(map[string]*tcp.Transport, numNodes)
	var handlerMu sync.RWMutex
	handlers := make(map[string]cluster.Handler, numNodes)

	for i := range numNodes {
		id := fmt.Sprintf("sqv2n%d", i+1)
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
		Type:                cluster.CmdInit,
		Nodes:               initNodes,
		RF:                  rf,
		NumKVShards:         numKVShards,
		NumQueueShards:      numQueueShards,
		QueuePartitionCount: queuePartCount,
		LeaseTTLMS:          leaseTTL.Milliseconds(),
		MaxDriftMS:          maxDrift.Milliseconds(),
	})
	if err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:        clk,
		LeaseTTL:     leaseTTL,
		MaxDrift:     maxDrift,
		StepInterval: 50 * time.Millisecond,
	})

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
			Controller:                  ctrl,
			Transport:                   transports[id],
			ReportInterval:              reportInterval,
			KeyTTL:                      24 * time.Hour,
			ClaimTTL:                    24 * time.Hour,
			KVCacheBytes:                64 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             4 << 20,
			KVPebblePoolDBs:             2,
			QueuePebblePoolDBs:          2,
			QueueColdIndexMemTableBytes: 4 << 20,
			QueueUseMemColdIndex:        false,
			QueueDirectColdLeadMS:       60_000,
			QueueMaxSegmentsPerSST:      cluster.DefaultQueueMaxSegmentsPerSST,
			QueueMaxSSTDueSpanMS:        cluster.DefaultQueueMaxSSTDueSpanMS,
			QueueColdLogSegmentBytes:    64 << 10,
			QueueColdLogSealIdleAge:     250 * time.Millisecond,
			QueueLeaderInterval:         35 * time.Millisecond,
			QueueMaintInterval:          200 * time.Millisecond,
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

	waitClusterCond(t, 15*time.Second, "all KV and Queue v2 shard primaries open and synced", func() bool {
		tbl := coord.Table()
		if len(tbl.KVShardIDs) != numKVShards || len(tbl.QueueShardIDs) != numQueueShards {
			return false
		}
		for _, sid := range tbl.KVShardIDs {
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
		for _, sid := range tbl.QueueShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodes[sr.Primary].Replica(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != cluster.ModePrimary {
				return false
			}
			qg := nodes[sr.Primary].QueueGroup(sid)
			if qg == nil || qg.IsFenced() || qg.Role() != queueengine.RolePrimary {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				if nodes[peer].Replica(sid) == nil || nodes[peer].QueueGroup(sid) == nil {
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
		MaxRetries:   16,
		RetryBackoff: 15 * time.Millisecond,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewClient: %v", err)
	}

	tc := &ssqueueRF3TCPCluster{
		t:           t,
		clk:         clk,
		coord:       coord,
		ctrl:        ctrl,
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

func (tc *ssqueueRF3TCPCluster) stopNode(id string) {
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

func (tc *ssqueueRF3TCPCluster) close() {
	tc.cancel()
	if tc.clientTr != nil {
		_ = tc.clientTr.Close()
	}
	for _, id := range tc.nodeOrder {
		tc.stopNode(id)
	}
	_ = tc.coord.Close()
}

// makeRealisticItem builds a queue.Item whose encoded ssqueue payload is ~1.5 KiB.
func makeRealisticItem(acctID, envID, fnID uuid.UUID, runID ulid.ULID, jobID, kind, tag string) queue.Item {
	it := makeItem(acctID, envID, fnID, runID, jobID, kind)
	pad := fmt.Sprintf("%s:%s", tag, strings.Repeat("p", 1450))
	it.Payload = queue.PayloadEdge{
		Edge: inngest.Edge{
			Incoming: pad,
			Outgoing: tag,
		},
	}
	return it
}

func extractEdgeTag(t *testing.T, qi queue.QueueItem) (incoming, outgoing string) {
	t.Helper()
	switch p := qi.Data.Payload.(type) {
	case queue.PayloadEdge:
		return p.Edge.Incoming, p.Edge.Outgoing
	case map[string]any:
		if edge, ok := p["edge"].(map[string]any); ok {
			in, _ := edge["in"].(string)
			out, _ := edge["out"].(string)
			return in, out
		}
	}
	t.Fatalf("unexpected payload type %T in item %s", qi.Data.Payload, qi.ID)
	return "", ""
}

type v2ConfirmAmbigHookClient struct {
	ssqueue.QueueClient
	ssqueue.NodeClusterQueueClient
	confirmLeaseBatchFn func(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error)
	unclaimAndParkFn    func(ctx context.Context, req stqueue.UnclaimAndParkReq) error
}

func (h *v2ConfirmAmbigHookClient) ConfirmLeaseBatch(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
	if h.confirmLeaseBatchFn != nil {
		return h.confirmLeaseBatchFn(ctx, req)
	}
	return h.QueueClient.ConfirmLeaseBatch(ctx, req)
}

func (h *v2ConfirmAmbigHookClient) UnclaimAndPark(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
	if h.unclaimAndParkFn != nil {
		return h.unclaimAndParkFn(ctx, req)
	}
	return h.QueueClient.UnclaimAndPark(ctx, req)
}

func TestSSQueueE2E_FullSurfaceAndOps(t *testing.T) {
	tc := newSSQueueRF3Cluster(t, 3, 1, 2, 2, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	qCli := ssqueue.NewClusterQueueClient(tc.client)
	kvCli := ssqueue.NewClusterKVBackend(tc.client)

	sh, err := ssqueue.NewCluster(
		qCli,
		kvCli,
		ssqueue.WithName("ssqueue-e2e"),
		ssqueue.WithClientID("worker-v2-e2e"),
		ssqueue.WithClock(tc.clk),
		ssqueue.WithClaimBatchSize(8),
		ssqueue.WithClaimPollTimeout(500*time.Millisecond),
		ssqueue.WithLeaseTTL(15*time.Second),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 2)
	acctID, envID, appID := uuid.New(), uuid.New(), uuid.New()
	fnA := findUUIDForQueueShard(t, tbl, tbl.QueueShardIDs[0], 0xA201)
	fnB := findUUIDForQueueShard(t, tbl, tbl.QueueShardIDs[1], 0xB202)
	scopeA := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnA}

	now := tc.clk.Now()
	coldAt := now.Add(2 * time.Minute) // > 60s QueueDirectColdLeadMS -> direct-to-cold

	// 1. Single Enqueue (immediate hot + far-future direct-to-cold) with 1.5 KiB payloads.
	runSingle := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	hotSingle, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          "v2-single-hot",
		FunctionID:  fnA,
		WorkspaceID: envID,
		Data:        makeRealisticItem(acctID, envID, fnA, runSingle, "v2-single-hot", queue.KindEdge, "hot-v1"),
	}, now, queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)

	encodedCheck, err := ssqueue.EncodeQueueItem(hotSingle)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(encodedCheck), 1500, "test payload must be >= 1.5 KiB")

	coldSingle, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          "v2-single-cold",
		FunctionID:  fnA,
		WorkspaceID: envID,
		Data:        makeRealisticItem(acctID, envID, fnA, runSingle, "v2-single-cold", queue.KindEdge, "cold-single"),
	}, coldAt, queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)

	// 2. Batched Enqueue (mixed hot + far-future cold) through cluster.Client.QueueEnqueueBatch
	// using real ssqueue codec and pointer derivation.
	batchHotExpected := make(map[string]string)
	batchColdExpected := make(map[string]string)
	batchReqs := make([]stqueue.EnqueueReq, 0, 8)
	for i := range 4 {
		hid := fmt.Sprintf("v2-batch-hot-%02d", i)
		htag := fmt.Sprintf("batch-hot-%02d", i)
		hqi := queue.QueueItem{
			ID:           hid,
			FunctionID:   fnB,
			WorkspaceID:  envID,
			AtMS:         now.UnixMilli() + int64(i),
			WallTimeMS:   now.UnixMilli(),
			EnqueuedAt:   now.UnixMilli(),
			GenerationID: 1,
			Data:         makeRealisticItem(acctID, envID, fnB, ulid.Make(), hid, queue.KindEdge, htag),
		}
		hPayload, encErr := ssqueue.EncodeQueueItem(hqi)
		require.NoError(t, encErr)
		hPtr, _ := ssqueue.PointerKeyForItem(hqi)
		batchReqs = append(batchReqs, stqueue.EnqueueReq{
			Pointer:        hPtr,
			ItemID:         []byte(hqi.ID),
			GroupID:        ssqueue.GroupIDForItem(hqi),
			AtMS:           hqi.AtMS,
			Payload:        hPayload,
			TrackSingleton: true,
		})
		batchHotExpected[hid] = htag

		cid := fmt.Sprintf("v2-batch-cold-%02d", i)
		ctag := fmt.Sprintf("batch-cold-%02d", i)
		cqi := queue.QueueItem{
			ID:           cid,
			FunctionID:   fnB,
			WorkspaceID:  envID,
			AtMS:         coldAt.UnixMilli() + int64(i),
			WallTimeMS:   coldAt.UnixMilli(),
			EnqueuedAt:   now.UnixMilli(),
			GenerationID: 1,
			Data:         makeRealisticItem(acctID, envID, fnB, ulid.Make(), cid, queue.KindEdge, ctag),
		}
		cPayload, encErr := ssqueue.EncodeQueueItem(cqi)
		require.NoError(t, encErr)
		cPtr, _ := ssqueue.PointerKeyForItem(cqi)
		batchReqs = append(batchReqs, stqueue.EnqueueReq{
			Pointer:        cPtr,
			ItemID:         []byte(cqi.ID),
			GroupID:        ssqueue.GroupIDForItem(cqi),
			AtMS:           cqi.AtMS,
			Payload:        cPayload,
			TrackSingleton: true,
		})
		batchColdExpected[cid] = ctag
	}
	batchRes, err := tc.client.QueueEnqueueBatch(ctx, batchReqs)
	require.NoError(t, err)
	for i, r := range batchRes {
		require.NoError(t, r.Err, "batch item %d", i)
	}

	// 3. Lease, ExtendLease, and Requeue replacing payload (both hot and hot->cold).
	lid, err := sh.Lease(ctx, hotSingle, 10*time.Second, tc.clk.Now())
	require.NoError(t, err)
	require.NotNil(t, lid)

	storedLeased, err := sh.Client().GetItem(ctx, stqueue.GetItemReq{
		ItemIDHash: ssqueue.ItemIDHash(hotSingle.ID),
		GroupScope: [16]byte(fnA),
	})
	require.NoError(t, err)
	expMS, _, _ := ssqueue.DecodeLeaseID(*lid)
	require.Equal(t, storedLeased.LeaseExpiresAtMS, expMS)
	decodedLeased, err := ssqueue.DecodeStoredItem(storedLeased)
	require.NoError(t, err)
	require.Equal(t, *lid, *decodedLeased.LeaseID)

	tc.clk.AdvanceWall(20 * time.Millisecond)
	extLid, err := sh.ExtendLease(ctx, hotSingle, *lid, 20*time.Second)
	require.NoError(t, err)
	extExpMS, _, _ := ssqueue.DecodeLeaseID(*extLid)
	require.Greater(t, extExpMS, expMS)

	// Requeue replacing payload (new 1.5 KiB payload + Attempt=2), keeping hot.
	hotSingle.LeaseID = extLid
	hotSingle.Data = makeRealisticItem(acctID, envID, fnA, runSingle, hotSingle.ID, queue.KindEdge, "hot-v2-replaced")
	hotSingle.Data.Attempt = 2
	require.NoError(t, sh.Requeue(ctx, hotSingle, tc.clk.Now()))

	loadedHot, err := sh.LoadQueueItem(ctx, hotSingle.ID)
	require.NoError(t, err)
	require.Equal(t, 2, loadedHot.Data.Attempt)
	inStr, outTag := extractEdgeTag(t, *loadedHot)
	require.Equal(t, "hot-v2-replaced", outTag)
	require.True(t, strings.HasPrefix(inStr, "hot-v2-replaced:"))

	// Re-lease and requeue hotSingle into far-future cold replacing payload again!
	lidReCold, err := sh.Lease(ctx, *loadedHot, 10*time.Second, tc.clk.Now())
	require.NoError(t, err)
	loadedHot.LeaseID = lidReCold
	loadedHot.Data = makeRealisticItem(acctID, envID, fnA, runSingle, loadedHot.ID, queue.KindEdge, "requeued-to-cold")
	loadedHot.Data.Attempt = 3
	require.NoError(t, sh.Requeue(ctx, *loadedHot, coldAt.Add(time.Second)))

	// 4. Scavenge: lease an item with short TTL, advance wall clock past expiry, scavenge, re-lease & ack.
	scavRun := ulid.MustNew(ulid.Timestamp(tc.clk.Now()), rand.Reader)
	scavQI, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          "v2-scavenge-item",
		FunctionID:  fnA,
		WorkspaceID: envID,
		Data:        makeRealisticItem(acctID, envID, fnA, scavRun, "v2-scavenge-item", queue.KindEdge, "scav-body"),
	}, tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)

	scavLid, err := sh.Lease(ctx, scavQI, 3*time.Second, tc.clk.Now())
	require.NoError(t, err)
	require.NotNil(t, scavLid)

	tc.clk.AdvanceWall(5 * time.Second)
	requeuedCount, err := sh.Scavenge(ctx, 32)
	require.NoError(t, err)
	require.GreaterOrEqual(t, requeuedCount, 1, "expired lease must be scavenged back to backlog")

	scavLid2, err := sh.Lease(ctx, scavQI, 10*time.Second, tc.clk.Now())
	require.NoError(t, err)
	require.NotEqual(t, *scavLid, *scavLid2)
	scavQI.LeaseID = scavLid2
	require.NoError(t, sh.Dequeue(ctx, scavQI, queue.DequeueMatchItemLease()))

	// 5. Singleton: atomic acquisition, conflict rejection, release on final dequeue, and explicit release.
	sglRun1 := ulid.MustNew(ulid.Timestamp(tc.clk.Now()), rand.Reader)
	sglRun2 := ulid.MustNew(ulid.Timestamp(tc.clk.Now().Add(time.Millisecond)), rand.Reader)
	sglData1 := makeRealisticItem(acctID, envID, fnA, sglRun1, "v2-sgl-1", queue.KindStart, "sgl-1")
	sglData1.Singleton = &queue.Singleton{Key: "v2-sgl-key-1"}
	sglQI1, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          "v2-sgl-1",
		FunctionID:  fnA,
		WorkspaceID: envID,
		Data:        sglData1,
	}, tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)

	owner, err := sh.SingletonGetRunID(ctx, scopeA, "v2-sgl-key-1")
	require.NoError(t, err)
	require.NotNil(t, owner)
	require.Equal(t, sglRun1, *owner)

	sglConflict := makeRealisticItem(acctID, envID, fnA, sglRun2, "v2-sgl-conflict", queue.KindStart, "sgl-conflict")
	sglConflict.Singleton = &queue.Singleton{Key: "v2-sgl-key-1"}
	_, err = sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          "v2-sgl-conflict",
		FunctionID:  fnA,
		WorkspaceID: envID,
		Data:        sglConflict,
	}, tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.ErrorIs(t, err, queue.ErrQueueItemSingletonExists)

	sglLid, err := sh.Lease(ctx, sglQI1, 10*time.Second, tc.clk.Now())
	require.NoError(t, err)
	sglQI1.LeaseID = sglLid
	require.NoError(t, sh.Dequeue(ctx, sglQI1, queue.DequeueMatchItemLease()))

	ownerAfter, err := sh.SingletonGetRunID(ctx, scopeA, "v2-sgl-key-1")
	require.NoError(t, err)
	require.Nil(t, ownerAfter, "singleton lock must release atomically when final item dequeues")

	// Explicit SingletonReleaseRunID on a second lock.
	sglData2 := makeRealisticItem(acctID, envID, fnA, sglRun2, "v2-sgl-2", queue.KindStart, "sgl-2")
	sglData2.Singleton = &queue.Singleton{Key: "v2-sgl-key-2"}
	sglQI2, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          "v2-sgl-2",
		FunctionID:  fnA,
		WorkspaceID: envID,
		Data:        sglData2,
	}, tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)
	released, err := sh.SingletonReleaseRunID(ctx, scopeA, "v2-sgl-key-2")
	require.NoError(t, err)
	require.NotNil(t, released)
	require.Equal(t, sglRun2, *released)
	require.NoError(t, sh.RemoveQueueItem(ctx, scopeA, fnA.String(), sglQI2.ID))

	// 6. Finalize (finalize-on-empty): Start -> Lease -> Dequeue -> auto KindFinalize -> Requeue -> Dequeue.
	finRun := ulid.MustNew(ulid.Timestamp(tc.clk.Now()), rand.Reader)
	finStart := makeRealisticItem(acctID, envID, fnA, finRun, "v2-fin-start", queue.KindStart, "fin-start")
	finStart.Identifier.AppID = appID
	finQI, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          "v2-fin-start",
		FunctionID:  fnA,
		WorkspaceID: envID,
		Data:        finStart,
	}, tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true, FinalizeOnEmpty: true})
	require.NoError(t, err)

	_, err = sh.InspectTrackedRun(ctx, scopeA, finRun)
	require.ErrorIs(t, err, stqueue.ErrRunNotTracked)

	finLid, err := sh.Lease(ctx, finQI, 10*time.Second, tc.clk.Now())
	require.NoError(t, err)
	stFin, err := sh.InspectTrackedRun(ctx, scopeA, finRun)
	require.NoError(t, err)
	require.True(t, stFin.Tracked)
	require.Equal(t, uint32(1), stFin.NormalJobs)
	require.False(t, stFin.Finalizing)

	finQI.LeaseID = finLid
	require.NoError(t, sh.Dequeue(ctx, finQI, queue.DequeueMatchItemLease()))
	stFin, err = sh.InspectTrackedRun(ctx, scopeA, finRun)
	require.NoError(t, err)
	require.True(t, stFin.Tracked)
	require.Zero(t, stFin.NormalJobs)
	require.True(t, stFin.Finalizing)

	expectedFID := ssqueue.FinalizeJobID(finRun)
	loadedF, err := sh.LoadQueueItem(ctx, expectedFID)
	require.NoError(t, err)
	require.Equal(t, queue.KindFinalize, loadedF.Data.Kind)
	require.Equal(t, appID, loadedF.Data.Identifier.AppID)

	fLid, err := sh.Lease(ctx, *loadedF, 10*time.Second, tc.clk.Now())
	require.NoError(t, err)
	loadedF.LeaseID = fLid
	loadedF.Data.Attempt = 1
	require.NoError(t, sh.Requeue(ctx, *loadedF, tc.clk.Now()))

	fLid2, err := sh.Lease(ctx, *loadedF, 10*time.Second, tc.clk.Now())
	require.NoError(t, err)
	loadedF.LeaseID = fLid2
	require.NoError(t, sh.Dequeue(ctx, *loadedF, queue.DequeueMatchItemLease()))

	_, err = sh.InspectTrackedRun(ctx, scopeA, finRun)
	require.ErrorIs(t, err, stqueue.ErrRunNotTracked)

	// 7. CancelGroup across hot and far-future cold items.
	cancelRun := ulid.MustNew(ulid.Timestamp(tc.clk.Now()), rand.Reader)
	for i := range 2 {
		id := fmt.Sprintf("v2-cancel-hot-%d", i)
		_, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID:          id,
			FunctionID:  fnA,
			WorkspaceID: envID,
			Data:        makeRealisticItem(acctID, envID, fnA, cancelRun, id, queue.KindEdge, "cancel-hot"),
		}, tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)
	}
	for i := range 2 {
		id := fmt.Sprintf("v2-cancel-cold-%d", i)
		_, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID:          id,
			FunctionID:  fnA,
			WorkspaceID: envID,
			Data:        makeRealisticItem(acctID, envID, fnA, cancelRun, id, queue.KindEdge, "cancel-cold"),
		}, coldAt.Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)
	}
	require.NoError(t, sh.CancelGroup(ctx, cancelRun, scopeA))
	byCancel, err := sh.ItemsByRunID(ctx, scopeA, cancelRun)
	require.NoError(t, err)
	require.Empty(t, byCancel)

	// 8. ClaimWork + Ack via real ssqueue.Shard.Run scanner across both hot and promoted cold items.
	wantTags := map[string]string{
		hotSingle.ID:  "requeued-to-cold",
		coldSingle.ID: "cold-single",
	}
	for k, v := range batchHotExpected {
		wantTags[k] = v
	}
	for k, v := range batchColdExpected {
		wantTags[k] = v
	}

	var (
		mu          sync.Mutex
		gotTags     = make(map[string]string, len(wantTags))
		hotDrained  = make(chan struct{})
		hotOnce     sync.Once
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
		Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
			workerWG.Add(1)
			go func(qi queue.QueueItem) {
				defer workerWG.Done()
				defer sem.Release(1)
				inStr, outTag := extractEdgeTag(t, qi)
				if !strings.HasPrefix(inStr, outTag+":") || len(inStr) < 1450 {
					workerErr.Store(fmt.Errorf("item %s payload corrupted: tag=%q len=%d", qi.ID, outTag, len(inStr)))
					return
				}
				if err := sh.Dequeue(ctx, qi, queue.DequeueMatchItemLease()); err != nil {
					workerErr.Store(fmt.Errorf("Dequeue %s: %w", qi.ID, err))
					return
				}
				mu.Lock()
				gotTags[qi.ID] = outTag
				if len(gotTags) >= len(batchHotExpected) {
					hotOnce.Do(func() { close(hotDrained) })
				}
				if len(gotTags) == len(wantTags) {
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

	// First let immediate hot batch items drain, then advance clock past +2m so
	// far-future direct-to-cold and requeued-to-cold items promote and drain.
	select {
	case <-hotDrained:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for immediate hot items to drain (err=%v)", workerErr.Load())
	}

	tc.clk.AdvanceWall(130 * time.Second)

	select {
	case <-allDone:
	case <-time.After(15 * time.Second):
		mu.Lock()
		nGot := len(gotTags)
		mu.Unlock()
		t.Fatalf("timed out draining cold items: got %d/%d (err=%v)", nGot, len(wantTags), workerErr.Load())
	}

	scanCancel()
	require.NoError(t, <-scanDone)
	workerWG.Wait()
	if v := workerErr.Load(); v != nil {
		t.Fatalf("worker error: %v", v)
	}
	require.Equal(t, wantTags, gotTags)
	require.Zero(t, sem.Count())

	// 9. Regression: scanner confirm-ambiguity recovery against real Queue v2 RF3.
	// Simulate ConfirmLeaseBatch committing on the primary before returning
	// ErrMutationOutcomeUnknown; scanner must probe GetItem, observe matching
	// client LeaseToken with Provisional=false, dispatch, and dequeue cleanly.
	var (
		ambigDropped atomic.Bool
		ambigUnclaim atomic.Int32
	)
	nqc, ok := qCli.(ssqueue.NodeClusterQueueClient)
	require.True(t, ok, "NewClusterQueueClient must implement NodeClusterQueueClient")
	ambigHook := &v2ConfirmAmbigHookClient{
		QueueClient:            qCli,
		NodeClusterQueueClient: nqc,
		confirmLeaseBatchFn: func(hctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
			if ambigDropped.CompareAndSwap(false, true) {
				_, cErr := qCli.ConfirmLeaseBatch(hctx, req)
				if cErr != nil {
					return stqueue.ConfirmLeaseBatchResp{}, cErr
				}
				return stqueue.ConfirmLeaseBatchResp{}, stqueue.ErrMutationOutcomeUnknown
			}
			return qCli.ConfirmLeaseBatch(hctx, req)
		},
		unclaimAndParkFn: func(hctx context.Context, req stqueue.UnclaimAndParkReq) error {
			ambigUnclaim.Add(1)
			return qCli.UnclaimAndPark(hctx, req)
		},
	}
	shAmbig, err := ssqueue.NewCluster(
		ambigHook,
		kvCli,
		ssqueue.WithName("ssqueue-ambig"),
		ssqueue.WithClientID("worker-v2-ambig"),
		ssqueue.WithClock(tc.clk),
		ssqueue.WithClaimBatchSize(4),
		ssqueue.WithClaimPollTimeout(400*time.Millisecond),
		ssqueue.WithLeaseTTL(15*time.Second),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shAmbig.Close()) })

	ambigID := "v2-confirm-ambig-1"
	_, err = shAmbig.EnqueueItem(ctx, queue.QueueItem{
		ID:          ambigID,
		FunctionID:  fnA,
		WorkspaceID: envID,
		Data:        makeRealisticItem(acctID, envID, fnA, ulid.Make(), ambigID, queue.KindStart, "ambig-ok"),
	}, tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true, FinalizeOnEmpty: true})
	require.NoError(t, err)

	ambigDispatched := make(chan queue.QueueItem, 2)
	ambigSem := util.NewTrackingSemaphore(4)
	ambigCtx, ambigCancel := context.WithCancel(ctx)
	defer ambigCancel()
	ambigDone := make(chan error, 1)
	go func() {
		ambigDone <- shAmbig.Run(ambigCtx, queue.QueueScannerRuntime{
			WorkerSemaphore: ambigSem,
			Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
				defer ambigSem.Release(1)
				require.NoError(t, shAmbig.Dequeue(ctx, item.I, queue.DequeueMatchItemLease()))
				ambigDispatched <- item.I
				var zero queue.DispatchedItem
				return zero, nil
			},
		})
	}()

	var sawStart, sawFinalize bool
	ambigDeadline := time.After(10 * time.Second)
	for !(sawStart && sawFinalize) {
		select {
		case qi := <-ambigDispatched:
			if qi.ID == ambigID {
				sawStart = true
			} else if qi.Data.Kind == queue.KindFinalize {
				sawFinalize = true
			}
		case <-ambigDeadline:
			t.Fatalf("timed out waiting for confirm-ambiguity recovery (sawStart=%v sawFinalize=%v)", sawStart, sawFinalize)
		}
	}
	ambigCancel()
	require.NoError(t, <-ambigDone)
	require.True(t, ambigDropped.Load())
	require.Zero(t, ambigUnclaim.Load(), "committed confirm must recover via GetItem without unclaiming")
	require.Zero(t, ambigSem.Count())
}

func TestSSQueueE2E_LeaderFailoverHotAndCold(t *testing.T) {
	tc := newSSQueueRF3Cluster(t, 3, 1, 2, 2, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	sh, err := ssqueue.NewCluster(
		ssqueue.NewClusterQueueClient(tc.client),
		ssqueue.NewClusterKVBackend(tc.client),
		ssqueue.WithName("ssqueue-failover"),
		ssqueue.WithClientID("worker-v2-failover"),
		ssqueue.WithClock(tc.clk),
		ssqueue.WithClaimBatchSize(4),
		ssqueue.WithClaimPollTimeout(500*time.Millisecond),
		ssqueue.WithLeaseTTL(15*time.Second),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 2)

	// Pick a queue shard whose primary is NOT nodeOrder[0] (coordinator leader)
	// so killing the shard primary exercises real failover promotion cleanly.
	var targetShardID, otherShardID uint32
	for _, sid := range tbl.QueueShardIDs {
		sr, ok := tbl.Shard(sid)
		if ok && sr.Primary != tc.nodeOrder[0] {
			targetShardID = sid
			break
		}
	}
	if targetShardID == 0 {
		targetShardID = tbl.QueueShardIDs[0]
	}
	for _, sid := range tbl.QueueShardIDs {
		if sid != targetShardID {
			otherShardID = sid
			break
		}
	}
	require.NotZero(t, targetShardID)
	require.NotZero(t, otherShardID)

	acctID, envID := uuid.New(), uuid.New()
	fnTarget := findUUIDForQueueShard(t, tbl, targetShardID, 0xF101)
	fnOther := findUUIDForQueueShard(t, tbl, otherShardID, 0xF202)
	scopeTarget := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnTarget}

	now := tc.clk.Now()
	coldAt := now.Add(2 * time.Minute)

	wantTags := make(map[string]string)

	// Enqueue one held item on targetShardID that stays actively leased across failover.
	heldID := "v2-fo-held"
	heldQI, err := sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          heldID,
		FunctionID:  fnTarget,
		WorkspaceID: envID,
		Data:        makeRealisticItem(acctID, envID, fnTarget, ulid.Make(), heldID, queue.KindStart, "held-body"),
	}, now.Add(-100*time.Millisecond), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)
	wantTags[heldQI.ID] = "held-body"

	// Enqueue 6 immediate hot items across both shards.
	for i := range 3 {
		idT := fmt.Sprintf("v2-fo-hot-t-%d", i)
		tagT := fmt.Sprintf("hot-t-%d", i)
		_, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID:          idT,
			FunctionID:  fnTarget,
			WorkspaceID: envID,
			Data:        makeRealisticItem(acctID, envID, fnTarget, ulid.Make(), idT, queue.KindEdge, tagT),
		}, now.Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)
		wantTags[idT] = tagT

		idO := fmt.Sprintf("v2-fo-hot-o-%d", i)
		tagO := fmt.Sprintf("hot-o-%d", i)
		_, err = sh.EnqueueItem(ctx, queue.QueueItem{
			ID:          idO,
			FunctionID:  fnOther,
			WorkspaceID: envID,
			Data:        makeRealisticItem(acctID, envID, fnOther, ulid.Make(), idO, queue.KindEdge, tagO),
		}, now.Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)
		wantTags[idO] = tagO
	}

	// Enqueue 8 far-future direct-to-cold items on targetShardID (1.5 KiB payloads)
	// plus 1 far-future singleton item to verify follower promotion serves both hot and cold!
	sglRun := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	sglData := makeRealisticItem(acctID, envID, fnTarget, sglRun, "v2-fo-cold-sgl", queue.KindStart, "cold-sgl")
	sglData.Singleton = &queue.Singleton{Key: "v2-fo-sgl-key"}
	_, err = sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          "v2-fo-cold-sgl",
		FunctionID:  fnTarget,
		WorkspaceID: envID,
		Data:        sglData,
	}, coldAt, queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)
	wantTags["v2-fo-cold-sgl"] = "cold-sgl"

	for i := range 8 {
		id := fmt.Sprintf("v2-fo-cold-%02d", i)
		tag := fmt.Sprintf("cold-%02d", i)
		_, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID:          id,
			FunctionID:  fnTarget,
			WorkspaceID: envID,
			Data:        makeRealisticItem(acctID, envID, fnTarget, ulid.Make(), id, queue.KindEdge, tag),
		}, coldAt.Add(time.Duration(i+1)*time.Millisecond), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)
		wantTags[id] = tag
	}

	var (
		mu          sync.Mutex
		gotTags     = make(map[string]string, len(wantTags))
		hotWant     = 7 // held + 3 target hot + 3 other hot
		hotDone     = make(chan struct{})
		hotDoneOnce sync.Once
		heldStarted = make(chan struct{})
		heldOnce    sync.Once
		resumeHeld  = make(chan struct{})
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
		Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
			workerWG.Add(1)
			go func(qi queue.QueueItem) {
				defer workerWG.Done()
				defer sem.Release(1)
				inStr, outTag := extractEdgeTag(t, qi)
				if !strings.HasPrefix(inStr, outTag+":") || len(inStr) < 1450 {
					workerErr.Store(fmt.Errorf("item %s corrupted payload", qi.ID))
					return
				}
				if qi.ID == heldQI.ID {
					heldOnce.Do(func() { close(heldStarted) })
					<-resumeHeld
					newLid, extErr := sh.ExtendLease(ctx, qi, *qi.LeaseID, 15*time.Second)
					if extErr != nil {
						workerErr.Store(fmt.Errorf("ExtendLease post-failover: %w", extErr))
						return
					}
					qi.LeaseID = newLid
				}
				for attempt := 0; ; attempt++ {
					deqErr := sh.Dequeue(ctx, qi)
					if deqErr == nil || (attempt > 0 && errors.Is(deqErr, queue.ErrQueueItemNotFound)) {
						break
					}
					if (errors.Is(deqErr, stqueue.ErrMutationOutcomeUnknown) || errors.Is(deqErr, engine.ErrMutationOutcomeUnknown)) && attempt < 20 {
						time.Sleep(100 * time.Millisecond)
						continue
					}
					workerErr.Store(fmt.Errorf("Dequeue %s: %w", qi.ID, deqErr))
					return
				}
				mu.Lock()
				gotTags[qi.ID] = outTag
				if len(gotTags) >= hotWant {
					hotDoneOnce.Do(func() { close(hotDone) })
				}
				if len(gotTags) == len(wantTags) {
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
	case <-heldStarted:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for held item to start executing")
	}

	// Kill targetShardID's primary and start Controller on a surviving node to promote a follower!
	srBefore, ok := tc.coord.Table().Shard(targetShardID)
	require.True(t, ok)
	oldPrimary := srBefore.Primary
	oldTerm := srBefore.Term
	var survivor string
	for _, nid := range srBefore.InSync {
		if nid != oldPrimary {
			survivor = nid
			break
		}
	}
	require.NotEmpty(t, survivor)

	ctrl := cluster.NewController(tc.coord, tc.nodes[survivor].ControllerConfig(cluster.ControllerConfig{
		Clock:                  tc.clk,
		LeaseTTL:               800 * time.Millisecond,
		MaxDrift:               50 * time.Millisecond,
		NodeDeadAfter:          400 * time.Millisecond,
		StepInterval:           50 * time.Millisecond,
		RF1CircuitBreakerRatio: 1.0,
	}))
	ctrl.Start(ctx)
	t.Cleanup(ctrl.Stop)

	tc.stopNode(oldPrimary)

	waitClusterCond(t, 15*time.Second, "target queue v2 shard promoted to surviving follower", func() bool {
		sr, ok := tc.coord.Table().Shard(targetShardID)
		if !ok || sr.Primary == "" || sr.Primary == oldPrimary || sr.Term <= oldTerm || sr.MinCommittedTerm < sr.Term {
			return false
		}
		rep := tc.nodes[sr.Primary].Replica(targetShardID)
		qg := tc.nodes[sr.Primary].QueueGroup(targetShardID)
		return rep != nil && rep.IsOpen() && rep.Mode() == cluster.ModePrimary &&
			qg != nil && !qg.IsFenced() && qg.Role() == queueengine.RolePrimary
	})

	// Singleton lock must survive failover on the promoted follower.
	owner, err := sh.SingletonGetRunID(ctx, scopeTarget, "v2-fo-sgl-key")
	require.NoError(t, err)
	require.NotNil(t, owner)
	require.Equal(t, sglRun, *owner)

	// Release held worker to extend lease & dequeue on promoted primary, wait for all
	// immediate hot items to finish before advancing the simulated clock past their 15s
	// lease TTL, then advance wall clock so all far-future cold items promote and drain.
	close(resumeHeld)
	select {
	case <-hotDone:
	case <-time.After(20 * time.Second):
		mu.Lock()
		nGot := len(gotTags)
		mu.Unlock()
		t.Fatalf("timed out draining hot items after failover: got %d/%d (err=%v)", nGot, hotWant, workerErr.Load())
	}
	tc.clk.AdvanceWall(130 * time.Second)

	select {
	case <-allDone:
	case <-time.After(20 * time.Second):
		mu.Lock()
		nGot := len(gotTags)
		mu.Unlock()
		t.Fatalf("timed out draining hot+cold items after failover: got %d/%d (err=%v)", nGot, len(wantTags), workerErr.Load())
	}

	scanCancel()
	require.NoError(t, <-scanDone)
	workerWG.Wait()
	if v := workerErr.Load(); v != nil {
		t.Fatalf("worker error after failover: %v", v)
	}
	require.Equal(t, wantTags, gotTags)

	ownerAfter, err := sh.SingletonGetRunID(ctx, scopeTarget, "v2-fo-sgl-key")
	require.NoError(t, err)
	require.Nil(t, ownerAfter, "singleton lock must release after cold singleton item drains on promoted primary")

	finalStats, err := sh.Client().Stats(ctx)
	require.NoError(t, err)
	require.Zero(t, finalStats.BacklogSize)
	require.Zero(t, finalStats.InProgCount)
	require.Zero(t, sem.Count())
}

func TestSSQueueE2E_LivePartitionMigrationUnderAdapterLoad(t *testing.T) {
	tc := newSSQueueRF3Cluster(t, 3, 1, 2, 2, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	sh, err := ssqueue.NewCluster(
		ssqueue.NewClusterQueueClient(tc.client),
		ssqueue.NewClusterKVBackend(tc.client),
		ssqueue.WithName("ssqueue-mig"),
		ssqueue.WithClientID("worker-v2-mig"),
		ssqueue.WithClock(tc.clk),
		ssqueue.WithClaimBatchSize(8),
		ssqueue.WithClaimPollTimeout(400*time.Millisecond),
		ssqueue.WithLeaseTTL(15*time.Second),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 2)
	srcGroup, dstGroup := tbl.QueueShardIDs[0], tbl.QueueShardIDs[1]
	srcParts := tbl.PartitionsForGroup(srcGroup)
	require.Len(t, srcParts, 1)
	partID := srcParts[0].PartitionID

	health := cluster.NewControllerPartitionHealth(tc.ctrl)
	waitClusterCond(t, 10*time.Second, "both Queue v2 groups healthy for migration", func() bool {
		tNow := tc.coord.Table()
		return health.IsGroupHealthyTarget(tNow, srcGroup) && health.IsGroupHealthyTarget(tNow, dstGroup)
	})

	acctID, envID := uuid.New(), uuid.New()
	fnMig := findUUIDForQueueShard(t, tbl, srcGroup, 0x3301)
	fnDst := findUUIDForQueueShard(t, tbl, dstGroup, 0x4402)
	scopeMig := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnMig}

	now := tc.clk.Now()
	coldAt := now.Add(2 * time.Minute)

	var (
		expMu        sync.Mutex
		expectedTags = make(map[string]string)
		canceledIDs  = make(map[string]bool)
		directAcked  = make(map[string]bool)
	)

	// 1. Seed pre-migration hot + far-future cold items (1.5 KiB payloads) on fnMig and fnDst.
	for i := range 10 {
		id := fmt.Sprintf("mig-pre-hot-%02d", i)
		tag := fmt.Sprintf("pre-hot-%02d", i)
		_, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID:          id,
			FunctionID:  fnMig,
			WorkspaceID: envID,
			Data:        makeRealisticItem(acctID, envID, fnMig, ulid.Make(), id, queue.KindEdge, tag),
		}, now.Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)
		expectedTags[id] = tag
	}
	for i := range 20 {
		id := fmt.Sprintf("mig-pre-cold-%02d", i)
		tag := fmt.Sprintf("pre-cold-%02d", i)
		_, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID:          id,
			FunctionID:  fnMig,
			WorkspaceID: envID,
			Data:        makeRealisticItem(acctID, envID, fnMig, ulid.Make(), id, queue.KindEdge, tag),
		}, coldAt.Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)
		expectedTags[id] = tag
	}
	// Seed 4 items on dstGroup's existing partition to verify multi-partition coexistence.
	for i := range 4 {
		id := fmt.Sprintf("mig-dst-native-%02d", i)
		tag := fmt.Sprintf("dst-native-%02d", i)
		_, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID:          id,
			FunctionID:  fnDst,
			WorkspaceID: envID,
			Data:        makeRealisticItem(acctID, envID, fnDst, ulid.Make(), id, queue.KindEdge, tag),
		}, now.Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)
		expectedTags[id] = tag
	}

	// 2. Start concurrent adapter workload (enqueuing, leasing, acking, canceling)
	// while executing the full 7-step live PartitionMove across shards!
	stopLoad := make(chan struct{})
	loadDone := make(chan error, 1)
	go func() {
		var (
			enqIdx       int
			cancelIdx    int
			leaseAckDone int
		)
		for {
			select {
			case <-stopLoad:
				loadDone <- nil
				return
			default:
			}

			// Enqueue a live item (alternating hot and cold) with retry across transient migration cutover.
			enqIdx++
			id := fmt.Sprintf("mig-live-%03d", enqIdx)
			tag := fmt.Sprintf("live-%03d", enqIdx)
			at := now.Add(time.Duration(enqIdx) * time.Millisecond)
			if enqIdx%3 == 0 {
				at = coldAt.Add(time.Duration(enqIdx) * time.Millisecond)
			}
			qi := queue.QueueItem{
				ID:          id,
				FunctionID:  fnMig,
				WorkspaceID: envID,
				Data:        makeRealisticItem(acctID, envID, fnMig, ulid.Make(), id, queue.KindEdge, tag),
			}
			var enqOK bool
			for attempt := 0; attempt < 25; attempt++ {
				_, eErr := sh.EnqueueItem(ctx, qi, at, queue.EnqueueOpts{PassthroughJobId: true})
				if eErr == nil || (attempt > 0 && errors.Is(eErr, queue.ErrQueueItemExists)) {
					enqOK = true
					break
				}
				time.Sleep(15 * time.Millisecond)
			}
			if !enqOK {
				loadDone <- fmt.Errorf("live enqueue %s failed after retries", id)
				return
			}
			expMu.Lock()
			expectedTags[id] = tag
			expMu.Unlock()

			// Periodically lease + ack a hot live item directly via adapter.
			if enqIdx%3 != 0 && leaseAckDone < 8 {
				lid, lErr := sh.Lease(ctx, qi, 10*time.Second, tc.clk.Now())
				if lErr == nil && lid != nil {
					qi.LeaseID = lid
					for attempt := 0; attempt < 15; attempt++ {
						dErr := sh.Dequeue(ctx, qi, queue.DequeueMatchItemLease())
						if dErr == nil || (attempt > 0 && errors.Is(dErr, queue.ErrQueueItemNotFound)) {
							expMu.Lock()
							directAcked[id] = true
							expMu.Unlock()
							leaseAckDone++
							break
						}
						time.Sleep(15 * time.Millisecond)
					}
				}
			}

			// Periodically enqueue a disposable run and cancel it via adapter CancelGroup.
			if enqIdx%4 == 0 {
				cancelIdx++
				cRun := ulid.Make()
				cid := fmt.Sprintf("mig-live-cancel-%03d", cancelIdx)
				cqi := queue.QueueItem{
					ID:          cid,
					FunctionID:  fnMig,
					WorkspaceID: envID,
					Data:        makeRealisticItem(acctID, envID, fnMig, cRun, cid, queue.KindEdge, "live-cancel"),
				}
				for attempt := 0; attempt < 25; attempt++ {
					_, eErr := sh.EnqueueItem(ctx, cqi, now.Add(time.Minute), queue.EnqueueOpts{PassthroughJobId: true})
					if eErr == nil || (attempt > 0 && errors.Is(eErr, queue.ErrQueueItemExists)) {
						break
					}
					time.Sleep(15 * time.Millisecond)
				}
				expMu.Lock()
				canceledIDs[cid] = true
				expMu.Unlock()
				for attempt := 0; attempt < 25; attempt++ {
					if cErr := sh.CancelGroup(ctx, cRun, scopeMig); cErr == nil {
						break
					}
					time.Sleep(15 * time.Millisecond)
				}
			}

			time.Sleep(10 * time.Millisecond)
		}
	}()

	// Execute full 7-step live PartitionMove over real TCP while adapter load runs!
	moveClient := cluster.NewTransportPartitionMoveClient(tc.coord.Table, tc.clientTr)
	orch := cluster.NewPartitionMoveOrchestrator(tc.coord, moveClient, health, cluster.PartitionMoveConfig{
		SnapChunkBytes: 32 << 10,
		TailFetchBytes: 64 << 10,
	})

	startTbl := tc.coord.Table()
	rowBefore, ok := startTbl.Partition(partID)
	require.True(t, ok)
	_, err = tc.coord.Propose(ctx, cluster.Command{
		Type:                   cluster.CmdPartitionStartMigration,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: rowBefore.OwnershipEpoch,
		TargetGroupID:          dstGroup,
	})
	require.NoError(t, err)

	moveDone := false
	for step := range 160 {
		curTbl := tc.coord.Table()
		done, stepErr := orch.StepPartitionMove(ctx, uint64(step+1), curTbl, partID)
		if stepErr != nil {
			time.Sleep(25 * time.Millisecond)
			continue
		}
		if done {
			moveDone = true
			break
		}
	}
	require.True(t, moveDone, "live Queue v2 partition migration under adapter load must complete cleanly")

	close(stopLoad)
	require.NoError(t, <-loadDone)

	finalTbl := tc.coord.Table()
	rowAfter, ok := finalTbl.Partition(partID)
	require.True(t, ok)
	require.Equal(t, dstGroup, rowAfter.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), rowAfter.OwnershipEpoch)
	require.True(t, rowAfter.OwnerActivated)
	require.Nil(t, rowAfter.Migration)

	for _, nid := range tc.nodeOrder {
		require.NoError(t, tc.nodes[nid].ReconcileTable(ctx, finalTbl))
	}
	_, err = tc.client.RefreshTable(ctx)
	require.NoError(t, err)

	// Enqueue one post-migration item through the adapter to confirm seamless routing to dstGroup.
	postID := "mig-post-move-1"
	_, err = sh.EnqueueItem(ctx, queue.QueueItem{
		ID:          postID,
		FunctionID:  fnMig,
		WorkspaceID: envID,
		Data:        makeRealisticItem(acctID, envID, fnMig, ulid.Make(), postID, queue.KindEdge, "post-move"),
	}, tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)
	expMu.Lock()
	expectedTags[postID] = "post-move"
	wantRemaining := make(map[string]string, len(expectedTags))
	for id, tag := range expectedTags {
		if !directAcked[id] {
			wantRemaining[id] = tag
		}
	}
	expMu.Unlock()

	// Advance wall clock past cold deadlines and drain 100% of remaining items via sh.Run scanner.
	tc.clk.AdvanceWall(130 * time.Second)

	var (
		mu          sync.Mutex
		gotTags     = make(map[string]string, len(wantRemaining))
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
		Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
			workerWG.Add(1)
			go func(qi queue.QueueItem) {
				defer workerWG.Done()
				defer sem.Release(1)
				expMu.Lock()
				isCanceled := canceledIDs[qi.ID]
				expMu.Unlock()
				if isCanceled {
					workerErr.Store(fmt.Errorf("canceled item %s was unexpectedly dispatched after migration", qi.ID))
					return
				}
				inStr, outTag := extractEdgeTag(t, qi)
				if !strings.HasPrefix(inStr, outTag+":") || len(inStr) < 1450 {
					workerErr.Store(fmt.Errorf("migrated item %s payload corrupted", qi.ID))
					return
				}
				if err := sh.Dequeue(ctx, qi, queue.DequeueMatchItemLease()); err != nil {
					workerErr.Store(fmt.Errorf("Dequeue %s: %w", qi.ID, err))
					return
				}
				mu.Lock()
				gotTags[qi.ID] = outTag
				if len(gotTags) == len(wantRemaining) {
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
	case <-allDone:
	case <-time.After(20 * time.Second):
		mu.Lock()
		nGot := len(gotTags)
		mu.Unlock()
		t.Fatalf("timed out draining migrated items: got %d/%d (err=%v)", nGot, len(wantRemaining), workerErr.Load())
	}

	scanCancel()
	require.NoError(t, <-scanDone)
	workerWG.Wait()
	if v := workerErr.Load(); v != nil {
		t.Fatalf("worker error after migration: %v", v)
	}
	require.Equal(t, wantRemaining, gotTags, "100%% of non-canceled items must drain with exact 1.5 KiB payloads")
	require.Zero(t, sem.Count())
}
