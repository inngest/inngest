package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// offsetWallClock wraps RealClock so monotonic timers and TCP leases run at
// real speed while wall clock Now()/NowMS() can advance deterministically for
// far-future direct-to-cold cron tests.
type offsetWallClock struct {
	base     sys.Clock
	offsetMS atomic.Int64
}

func newOffsetWallClock() *offsetWallClock {
	return &offsetWallClock{base: sys.NewRealClock()}
}

func (c *offsetWallClock) AdvanceWall(d time.Duration) {
	c.offsetMS.Add(d.Milliseconds())
}

func (c *offsetWallClock) Now() time.Time {
	return c.base.Now().Add(time.Duration(c.offsetMS.Load()) * time.Millisecond)
}

func (c *offsetWallClock) NowMS() int64 {
	return c.base.NowMS() + c.offsetMS.Load()
}

func (c *offsetWallClock) MonoNow() time.Duration {
	return c.base.MonoNow()
}

func (c *offsetWallClock) AfterFunc(d time.Duration, fn func()) sys.Timer {
	return c.base.AfterFunc(d, fn)
}

type queueV2TCPClusterOpts struct {
	numNodes       int
	numQueueShards int
	numKVShards    int
	queuePartCount int
	rf             int
	clk            *offsetWallClock
	leaseTTL       time.Duration
	mutateNodeCfg  func(nodeID string, cfg *NodeConfig)
}

type queueV2TCPCluster struct {
	t          *testing.T
	clk        *offsetWallClock
	coord      *MemCoordinator
	ctrl       *Controller
	nodes      map[string]*Node
	nodeOrder  []string
	addrs      map[string]string
	transports map[string]*tcp.Transport
	handlerMu  *sync.RWMutex
	handlers   map[string]Handler
	clientTr   *tcp.Transport
	client     *Client
	ctx        context.Context
	cancel     context.CancelFunc

	closedMu    sync.Mutex
	closedNodes map[string]bool
}

func newQueueV2TCPCluster(t *testing.T, opts queueV2TCPClusterOpts) *queueV2TCPCluster {
	t.Helper()
	if opts.numNodes == 0 {
		opts.numNodes = 3
	}
	if opts.rf == 0 {
		opts.rf = min(3, opts.numNodes)
	}
	clk := opts.clk
	if clk == nil {
		clk = newOffsetWallClock()
	}

	leaseTTL := 800 * time.Millisecond
	if opts.leaseTTL > 0 {
		leaseTTL = opts.leaseTTL
	}
	maxDrift := 50 * time.Millisecond
	reportInterval := 75 * time.Millisecond

	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "mem-leader",
		LeaderAddr: "mem-leader",
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})

	nodeIDs := make([]string, opts.numNodes)
	azs := []string{"az-a", "az-b", "az-c"}
	addrs := make(map[string]string, opts.numNodes)
	transports := make(map[string]*tcp.Transport, opts.numNodes)
	var handlerMu sync.RWMutex
	handlers := make(map[string]Handler, opts.numNodes)

	for i := range opts.numNodes {
		id := fmt.Sprintf("qv2n%d", i+1)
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
				return 0, nil, ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		require.NoError(t, err, "tcp listen %s", id)
		transports[id] = tr
		addrs[id] = addr
	}

	initNodes := make([]NodeRow, opts.numNodes)
	for i, id := range nodeIDs {
		initNodes[i] = NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[i%len(azs)],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	_, err := coord.Propose(ctx, Command{
		Type:                CmdInit,
		Nodes:               initNodes,
		RF:                  opts.rf,
		NumKVShards:         opts.numKVShards,
		NumQueueShards:      opts.numQueueShards,
		QueuePartitionCount: opts.queuePartCount,
		LeaseTTLMS:          leaseTTL.Milliseconds(),
		MaxDriftMS:          maxDrift.Milliseconds(),
	})
	if err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	ctrl := NewController(coord, ControllerConfig{
		Clock:        clk,
		LeaseTTL:     leaseTTL,
		MaxDrift:     maxDrift,
		StepInterval: 50 * time.Millisecond,
		// zero keeps the default.
		NodeDeadAfter: opts.leaseTTL,
	})

	nodes := make(map[string]*Node, opts.numNodes)
	for i, id := range nodeIDs {
		dir := t.TempDir()
		nodeCfg := NodeConfig{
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
			KVCacheBytes:                64 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             4 << 20,
			KVPebblePoolDBs:             2,
			QueueV2:                     true,
			QueuePebblePoolDBs:          2,
			QueueColdIndexMemTableBytes: 4 << 20,
			QueueUseMemColdIndex:        false,
			QueueDirectColdLeadMS:       DefaultQueueDirectColdLeadMS,
			QueueMaxSegmentsPerSST:      DefaultQueueMaxSegmentsPerSST,
			QueueMaxSSTDueSpanMS:        DefaultQueueMaxSSTDueSpanMS,
			QueueColdLogSegmentBytes:    DefaultQueueColdLogSegmentBytes,
			QueueColdLogSealIdleAge:     500 * time.Millisecond,
			QueueLeaderInterval:         40 * time.Millisecond,
			QueueMaintInterval:          250 * time.Millisecond,
			KVCommitPersistInterval:     25 * time.Millisecond,
			KVCommitPersistMinInterval:  5 * time.Millisecond,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(4 << 20),
				engine.WithMaxOverflowBytes(8 << 20),
				engine.WithMaxRuns(64),
			},
		}
		if opts.mutateNodeCfg != nil {
			opts.mutateNodeCfg(id, &nodeCfg)
		}
		node, err := NewNode(nodeCfg)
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

	queueTCPWaitUntil(t, 12*time.Second, "all Queue v2 TCP cluster primaries open and synced", func() bool {
		tbl := coord.Table()
		if len(tbl.QueueShardIDs) != opts.numQueueShards {
			return false
		}
		for _, sid := range tbl.QueueShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodes[sr.Primary].Replica(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != ModePrimary {
				return false
			}
			qg := nodes[sr.Primary].QueueGroup(sid)
			if qg == nil || qg.IsFenced() || qg.Role() != queuev2.RolePrimary {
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
	client, err := NewClient(ClientConfig{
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

	tc := &queueV2TCPCluster{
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

func (tc *queueV2TCPCluster) stopNode(id string) {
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

func (tc *queueV2TCPCluster) close() {
	tc.cancel()
	if tc.clientTr != nil {
		_ = tc.clientTr.Close()
	}
	for _, id := range tc.nodeOrder {
		tc.stopNode(id)
	}
	_ = tc.coord.Close()
}

func (tc *queueV2TCPCluster) assertZeroFollowerColdAndExactReads(t *testing.T, shardID uint32, label string) {
	t.Helper()
	tbl := tc.coord.Table()
	sr, ok := tbl.Shard(shardID)
	require.True(t, ok, "%s: shard %d missing", label, shardID)
	for _, peerID := range sr.InSync {
		if peerID == sr.Primary {
			continue
		}
		tc.closedMu.Lock()
		isClosed := tc.closedNodes[peerID]
		tc.closedMu.Unlock()
		if isClosed {
			continue
		}
		qg := tc.nodes[peerID].QueueGroup(shardID)
		require.NotNil(t, qg, "%s: follower %s missing QueueGroup %d", label, peerID, shardID)
		require.Equal(t, uint64(0), qg.FollowerColdPayloadReads(),
			"%s: follower %s must have 0 cold payload reads", label, peerID)
		require.Equal(t, uint64(0), qg.FollowerExactIndexProbes(),
			"%s: follower %s must have 0 exact-index probes", label, peerID)
	}
}

func makeQueueV2ItemKey(salt uint64, idx uint64) stqueue.ItemKey {
	var k stqueue.ItemKey
	binary.LittleEndian.PutUint64(k[0:8], salt)
	binary.LittleEndian.PutUint64(k[8:16], idx)
	return k
}

func makeQueueV2Scope16(salt, idx uint64) [16]byte {
	var b [16]byte
	binary.LittleEndian.PutUint64(b[0:8], salt)
	binary.LittleEndian.PutUint64(b[8:16], idx)
	return b
}

// TestNodeQueueV2FullRPCSurfaceRF3TCP verifies the full 40-RPC Queue v2
// surface over real TCP RF3 Nodes + real Client, asserting zero follower cold
// payload reads and zero follower exact-index probes across all followers, plus
// mid-lease primary failover delivering leased cold payloads cleanly.
func TestNodeQueueV2FullRPCSurfaceRF3TCP(t *testing.T) {
	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 1,
		rf:             3,
		clk:            clk,
	})
	ctx := context.Background()

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 1)
	sid := tbl.QueueShardIDs[0]

	groupScope := findQueueGroupForShard(t, tbl, sid, 0xA11CE)
	ptrA := makeQueuePointerForGroup(groupScope, 1, 101)
	ptrB := makeQueuePointerForGroup(groupScope, 2, 202)
	ptrC := makeQueuePointerForGroup(groupScope, 3, 303)
	ptrCold := makeQueuePointerForGroup(groupScope, 4, 404)
	groupID := makeQueueV2Scope16(0x9999, 1)
	nowMS := clk.NowMS()

	// 1. QueueEnqueue + duplicate check.
	enq1, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptrA,
		ItemID:  []byte("hot-item-1"),
		GroupID: groupID,
		AtMS:    nowMS,
		Payload: []byte("hot-payload-1"),
	})
	require.NoError(t, err)
	kHot1 := enq1.ItemIDHash

	dupResp, dupErr := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptrA,
		ItemID:  []byte("hot-item-1"),
		GroupID: makeQueueV2Scope16(0x9999, 2),
		AtMS:    nowMS,
		Payload: []byte("dup"),
	})
	require.ErrorIs(t, dupErr, stqueue.ErrDuplicateItem)
	require.Equal(t, groupID, dupResp.ExistingGroupID)

	// 2. QueueEnqueueBatch with mixed hot + far-future direct-to-cold + duplicate.
	coldAtMS := nowMS + 120_000
	coldFailoverPayload := []byte("cold-failover-payload-exact-bytes-check")

	batchRes, err := tc.client.QueueEnqueueBatch(ctx, []stqueue.EnqueueReq{
		{Pointer: ptrA, ItemID: []byte("hot-item-2"), GroupID: groupID, AtMS: nowMS, Payload: []byte("hot-payload-2")},
		{Pointer: ptrB, ItemID: []byte("hot-item-3"), GroupID: groupID, AtMS: nowMS, Payload: []byte("hot-payload-3")},
		{Pointer: ptrCold, ItemID: []byte("cold-item-1"), GroupID: groupID, AtMS: coldAtMS, Payload: []byte("cold-payload-1")},
		{Pointer: ptrCold, ItemID: []byte("cold-item-failover"), GroupID: groupID, AtMS: coldAtMS, Payload: coldFailoverPayload},
		{Pointer: ptrA, ItemID: []byte("hot-item-1"), GroupID: groupID, AtMS: nowMS, Payload: []byte("dup-in-batch")},
	})
	require.ErrorIs(t, err, stqueue.ErrDuplicateItem)
	require.Len(t, batchRes, 5)
	for i := 0; i < 4; i++ {
		require.NoError(t, batchRes[i].Err, "batch item %d", i)
	}
	kColdFailover := batchRes[3].Resp.ItemIDHash
	require.ErrorIs(t, batchRes[4].Err, stqueue.ErrDuplicateItem)

	// 3. Inspection, Query, Stats, Telemetry RPCs.
	gotHot1, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: kHot1, GroupScope: groupScope})
	require.NoError(t, err)
	require.Equal(t, []byte("hot-payload-1"), gotHot1.Payload)

	peek, err := tc.client.QueuePeekPointer(ctx, stqueue.PeekPointerReq{Pointer: ptrA, MaxItems: 10})
	require.NoError(t, err)
	require.Len(t, peek.Items, 2)

	scopeStats, err := tc.client.QueueScopeStats(ctx, ptrA.Scope, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.GreaterOrEqual(t, scopeStats.ReadyCount+scopeStats.FutureCount+scopeStats.ColdCount, int64(4))

	ptrs, err := tc.client.QueueListPointers(ctx, ptrA.Scope, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(ptrs), 3)

	readyPtrs, err := tc.client.QueueReadyPointers(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, readyPtrs)

	byGroup, err := tc.client.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{GroupScope: groupScope, GroupID: groupID})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(byGroup.Items), 4)

	bucketInsp, foundBucket, err := tc.client.QueueInspectBucket(ctx, ptrA)
	require.NoError(t, err)
	require.True(t, foundBucket)
	require.Equal(t, ptrA, bucketInsp.Pointer)

	itemInsp, err := tc.client.QueueInspectItem(ctx, stqueue.InspectItemReq{ItemIDHash: kHot1, GroupScope: groupScope})
	require.NoError(t, err)
	require.Equal(t, kHot1, itemInsp.Item.ItemIDHash)

	_, _, err = tc.client.QueueGroupSketches(ctx, groupScope)
	require.NoError(t, err)

	_, err = tc.client.QueueTelemetrySnapshot(ctx, nowMS, stqueue.TopKOptions{TopN: 5})
	require.NoError(t, err)

	_, err = tc.client.QueueClientDeathStats(ctx)
	require.NoError(t, err)

	qStats, err := tc.client.QueueStats(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, qStats.BacklogSize, int64(4))

	_, err = tc.client.QueueInspectRun(ctx, groupScope, groupID)
	require.ErrorIs(t, err, stqueue.ErrRunNotTracked)

	// 4. Priority & Scope Pause/Unpause RPCs.
	require.NoError(t, tc.client.QueueSetScopePriority(ctx, stqueue.SetScopePriorityReq{
		Level:    stqueue.ScopeLevelL4,
		ScopeID:  groupScope,
		Priority: 200,
	}))
	require.NoError(t, tc.client.QueuePauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: groupScope,
	}))
	paused, err := tc.client.QueueIsScopePaused(ctx, stqueue.ScopeLevelL4, groupScope)
	require.NoError(t, err)
	require.True(t, paused)
	require.NoError(t, tc.client.QueueUnpauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: groupScope,
	}))
	paused, err = tc.client.QueueIsScopePaused(ctx, stqueue.ScopeLevelL4, groupScope)
	require.NoError(t, err)
	require.False(t, paused)

	// 5. Singleton RPCs (GetSingleton + ReleaseSingleton).
	sKey := makeQueueV2Scope16(0x51A6, 1)
	singEnq, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer:          ptrC,
		ItemID:           []byte("singleton-job-1"),
		GroupID:          groupID,
		AtMS:             nowMS + 10_000,
		Payload:          []byte("singleton-job"),
		SingletonKeyHash: sKey,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	_ = singEnq
	gotSing, foundSing, err := tc.client.QueueGetSingleton(ctx, groupScope, sKey)
	require.NoError(t, err)
	require.True(t, foundSing)
	require.Equal(t, groupID, gotSing)
	runInsp, err := tc.client.QueueInspectRun(ctx, groupScope, groupID)
	require.NoError(t, err)
	require.True(t, runInsp.Tracked)
	require.True(t, runInsp.HasSingleton)
	relSing, hadSing, err := tc.client.QueueReleaseSingleton(ctx, stqueue.ReleaseSingletonReq{
		ScopeL4: groupScope,
		KeyHash: sKey,
	})
	require.NoError(t, err)
	require.True(t, hadSing)
	require.Equal(t, groupID, relSing)

	// 6. QueueMutateItemByID.
	require.NoError(t, tc.client.QueueMutateItemByID(ctx, stqueue.MutateItemByIDReq{
		GroupScope: groupScope,
		ItemIDHash: kHot1,
		HasAtMS:    true,
		NewAtMS:    nowMS - 1,
	}))
	gotMut, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: kHot1, GroupScope: groupScope})
	require.NoError(t, err)
	require.Equal(t, nowMS-1, gotMut.AtMS)

	// 7. ClaimBatch -> ConfirmLease -> ExtendLease -> Requeue -> ClaimBatch -> AckLease.
	cb1, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrA,
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "worker-1",
	})
	require.NoError(t, err)
	require.Len(t, cb1.Items, 1)
	cItem := cb1.Items[0]
	exp1, err := tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: cItem.ItemIDHash,
		LeaseToken: cItem.LeaseToken,
		LeaseTTLMS: 5_000,
		ClientID:   "worker-1",
	})
	require.NoError(t, err)
	require.Greater(t, exp1, nowMS)

	exp2, err := tc.client.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
		ItemIDHash:    cItem.ItemIDHash,
		LeaseToken:    cItem.LeaseToken,
		NewLeaseTTLMS: 10_000,
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, exp2, exp1)

	require.NoError(t, tc.client.QueueRequeue(ctx, stqueue.RequeueReq{
		ItemIDHash: cItem.ItemIDHash,
		LeaseToken: cItem.LeaseToken,
		NewAtMS:    nowMS,
	}))

	// 8. ClaimWork + ConfirmLeaseBatch + AckLeaseBatch.
	cw1, err := tc.client.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
		OwnerID:    makeQueueV2Scope16(0x7001, 1),
		Seq:        1,
		ClientID:   "worker-2",
		MaxItems:   2,
		LeaseTTLMS: 5_000,
		MaxWait:    500 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NotEmpty(t, cw1.Items)

	confirmBatch := make([]stqueue.ConfirmLeaseReq, len(cw1.Items))
	ackBatch := make([]stqueue.AckLeaseReq, len(cw1.Items))
	for i, it := range cw1.Items {
		confirmBatch[i] = stqueue.ConfirmLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			LeaseTTLMS: 5_000,
			ClientID:   "worker-2",
		}
		ackBatch[i] = stqueue.AckLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
		}
	}
	cbResp, err := tc.client.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{Items: confirmBatch})
	require.NoError(t, err)
	require.Len(t, cbResp.Results, len(cw1.Items))
	for _, r := range cbResp.Results {
		require.NoError(t, r.Err)
	}
	abResp, err := tc.client.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{Items: ackBatch})
	require.NoError(t, err)
	for _, r := range abResp.Results {
		require.NoError(t, r.Err)
	}

	// 9. ClaimWorkNode + CommitLease (atomic ack + enqueue next) + AckLease.
	sr, ok := tc.coord.Table().Shard(sid)
	require.True(t, ok)
	cwn, err := tc.client.QueueClaimWorkNode(ctx, sr.Primary, stqueue.ClaimWorkNodeReq{
		OwnerID:    makeQueueV2Scope16(0x7002, 1),
		Seq:        1,
		ClientID:   "worker-node",
		MaxItems:   1,
		LeaseTTLMS: 5_000,
		MaxWait:    500 * time.Millisecond,
	})
	require.NoError(t, err)
	require.Equal(t, sid, cwn.ShardID)
	require.Len(t, cwn.Resp.Items, 1)
	nItem := cwn.Resp.Items[0]
	_, err = tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: nItem.ItemIDHash,
		LeaseToken: nItem.LeaseToken,
		LeaseTTLMS: 5_000,
		ClientID:   "worker-node",
	})
	require.NoError(t, err)
	nextResps, err := tc.client.QueueCommitLease(ctx, stqueue.CommitLeaseReq{
		Ack: stqueue.AckLeaseReq{
			ItemIDHash: nItem.ItemIDHash,
			LeaseToken: nItem.LeaseToken,
		},
		Next: []stqueue.EnqueueReq{{
			Pointer: ptrB,
			ItemID:  []byte("commit-next-item-1"),
			GroupID: groupID,
			AtMS:    nowMS,
			Payload: []byte("commit-next-item"),
		}},
	})
	require.NoError(t, err)
	require.Len(t, nextResps, 1)

	// 10. UnclaimAndPark, ParkBucket, WakeGroup.
	cbPark, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrB,
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "worker-park",
	})
	require.NoError(t, err)
	require.Len(t, cbPark.Items, 1)
	require.NoError(t, tc.client.QueueUnclaimAndPark(ctx, stqueue.UnclaimAndParkReq{
		Pointer: ptrB,
		Items: []stqueue.AckLeaseReq{{
			ItemIDHash: cbPark.Items[0].ItemIDHash,
			LeaseToken: cbPark.Items[0].LeaseToken,
		}},
		ParkTTLMS: 60_000,
		ClientID:  "worker-park",
	}))
	require.NoError(t, tc.client.QueueParkBucket(ctx, stqueue.ParkBucketReq{
		Pointer: ptrB,
		TTLMS:   60_000,
	}))
	require.NoError(t, tc.client.QueueWakeGroup(ctx, stqueue.WakeGroupReq{
		GroupScope: groupScope,
		Pointer:    &ptrB,
	}))

	// Claim and ack commit-next-item-1 via single AckLease.
	cbAck, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrB,
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "worker-ack",
	})
	require.NoError(t, err)
	require.Len(t, cbAck.Items, 1)
	_, err = tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: cbAck.Items[0].ItemIDHash,
		LeaseToken: cbAck.Items[0].LeaseToken,
		LeaseTTLMS: 5_000,
		ClientID:   "worker-ack",
	})
	require.NoError(t, err)
	require.NoError(t, tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: cbAck.Items[0].ItemIDHash,
		LeaseToken: cbAck.Items[0].LeaseToken,
	}))

	// 11. CancelItem, CancelPointer, CancelGroup, BulkCancel, Scavenge.
	cancelGrp := makeQueueV2Scope16(0xCA00, 1)
	cBatch, err := tc.client.QueueEnqueueBatch(ctx, []stqueue.EnqueueReq{
		{Pointer: ptrC, ItemID: []byte("cancel-1"), GroupID: cancelGrp, AtMS: nowMS, Payload: []byte("c1")},
		{Pointer: ptrC, ItemID: []byte("cancel-2"), GroupID: cancelGrp, AtMS: nowMS, Payload: []byte("c2")},
		{Pointer: ptrA, ItemID: []byte("cancel-3"), GroupID: cancelGrp, AtMS: nowMS, Payload: []byte("c3")},
		{Pointer: ptrB, ItemID: []byte("cancel-4"), GroupID: makeQueueV2Scope16(0xCA00, 2), AtMS: nowMS, Payload: []byte("c4")},
	})
	require.NoError(t, err)
	require.NoError(t, tc.client.QueueCancelItem(ctx, stqueue.CancelItemReq{Pointer: ptrC, ItemIDHash: cBatch[0].Resp.ItemIDHash, GroupID: cancelGrp}))
	require.NoError(t, tc.client.QueueCancelPointer(ctx, ptrC))
	require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{GroupScope: groupScope, GroupID: cancelGrp}))
	require.NoError(t, tc.client.QueueBulkCancel(ctx, stqueue.BulkCancelReq{
		GroupScope: groupScope,
		StartMS:    nowMS - 10_000,
		EndMS:      nowMS + 10_000,
	}))
	_, err = tc.client.QueueScavenge(ctx, stqueue.ScavengeReq{MaxItems: 64})
	require.NoError(t, err)

	// Assert 0 follower cold payload reads & 0 follower exact-index probes before failover.
	tc.assertZeroFollowerColdAndExactReads(t, sid, "pre-failover")

	// 12. Mid-lease primary failover on cold items:
	// Advance clock past coldAtMS, claim & ConfirmLease kColdFailover on current primary,
	// then stop the primary and elect a follower. Verify the new primary holds the confirmed
	// cold lease and delivers the exact cold payload after lease expiry + scavenge!
	clk.AdvanceWall(130 * time.Second)
	coldClaim, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrCold,
		MaxItems:    2,
		LeaseTTLMS:  3_000,
		Provisional: true,
		ClientID:    "cold-worker-1",
	})
	require.NoError(t, err)
	require.Len(t, coldClaim.Items, 2)
	var failoverItem stqueue.ClaimedItem
	for _, it := range coldClaim.Items {
		_, cErr := tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			LeaseTTLMS: 3_000,
			ClientID:   "cold-worker-1",
		})
		require.NoError(t, cErr)
		if it.ItemIDHash == kColdFailover {
			failoverItem = it
		} else {
			require.NoError(t, tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}))
		}
	}
	require.Equal(t, kColdFailover, failoverItem.ItemIDHash)
	require.Equal(t, coldFailoverPayload, failoverItem.Payload)

	// Assert followers STILL have 0 cold reads and 0 exact probes right up to failover.
	tc.assertZeroFollowerColdAndExactReads(t, sid, "with-active-cold-lease-pre-failover")

	oldPrimary := tc.coord.Table().Shards[sid].Primary
	tc.stopNode(oldPrimary)

	// Elect a surviving InSync follower via Controller.
	var newPrimary string
	for _, peer := range tc.coord.Table().Shards[sid].InSync {
		if peer != oldPrimary {
			newPrimary = peer
			break
		}
	}
	require.NotEmpty(t, newPrimary)
	srBefore := tc.coord.Table().Shards[sid]
	_, err = tc.coord.Propose(ctx, Command{
		Type:          CmdElectPrimary,
		ShardID:       sid,
		ExpectedEpoch: srBefore.Epoch,
		ExpectedTerm:  srBefore.Term,
		NodeID:        newPrimary,
		Force:         true,
	})
	require.NoError(t, err)

	queueTCPWaitUntil(t, 10*time.Second, "new primary open after failover", func() bool {
		tbl := tc.coord.Table()
		sr := tbl.Shards[sid]
		if sr.Primary != newPrimary || sr.MinCommittedTerm < sr.Term {
			return false
		}
		rep := tc.nodes[newPrimary].Replica(sid)
		return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary
	})

	// Advance clock past the 3s lease TTL so the new primary scavenges the
	// mid-lease cold item back to ready, then claim it and verify exact payload!
	clk.AdvanceWall(5 * time.Second)
	var recovered stqueue.ClaimBatchResp
	queueTCPWaitUntil(t, 8*time.Second, "new primary scavenge and re-claim leased cold item", func() bool {
		_, _ = tc.client.QueueScavenge(ctx, stqueue.ScavengeReq{MaxItems: 64})
		cb, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrCold,
			MaxItems:    1,
			LeaseTTLMS:  5_000,
			Provisional: true,
			ClientID:    "cold-worker-post-failover",
		})
		if err != nil || len(cb.Items) == 0 {
			return false
		}
		recovered = cb
		return true
	})
	require.Len(t, recovered.Items, 1)
	require.Equal(t, kColdFailover, recovered.Items[0].ItemIDHash)
	require.Equal(t, coldFailoverPayload, recovered.Items[0].Payload)
	_, err = tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: recovered.Items[0].ItemIDHash,
		LeaseToken: recovered.Items[0].LeaseToken,
		LeaseTTLMS: 5_000,
		ClientID:   "cold-worker-post-failover",
	})
	require.NoError(t, err)
	require.NoError(t, tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: recovered.Items[0].ItemIDHash,
		LeaseToken: recovered.Items[0].LeaseToken,
	}))

	// Surviving follower must STILL have 0 cold reads and 0 exact probes!
	tc.assertZeroFollowerColdAndExactReads(t, sid, "post-failover")
}

// TestNodeQueueV2CronStormIsolationAndZeroColdArena verifies Option-A
// direct-to-cold cron-storm isolation over real TCP RF3 Nodes with bounded
// ElasticArenaBudget + ReadBufferPool: 1,024 far-future items across 64 queues
// allocate 0 B hot Arena while a quiet tenant runs concurrent hot enqueue/claim/ack,
// then advancing the clock drains all 1,024 cold jobs with 0 leaked ReadBufferPool
// bytes, 0 follower cold reads/exact probes, and WALReclaimLag == 0 after checkpoint.
func TestNodeQueueV2CronStormIsolationAndZeroColdArena(t *testing.T) {
	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 1,
		rf:             3,
		clk:            clk,
		mutateNodeCfg: func(_ string, cfg *NodeConfig) {
			cfg.NodeQueueArenaBudgetBytes = 4 << 20
			cfg.QueueReadPoolMaxBytes = 2 << 20
			cfg.QueueReadPoolMaxTenantBytes = 1 << 20
			cfg.QueueDirectColdLeadMS = 60_000
			cfg.QueueColdLogSegmentBytes = 256 << 10
			cfg.QueueColdLogSealIdleAge = 50 * time.Millisecond
		},
	})
	ctx := context.Background()

	tbl := tc.coord.Table()
	sid := tbl.QueueShardIDs[0]
	stormScope := findQueueGroupForShard(t, tbl, sid, 0x5700)
	quietScope := findQueueGroupForShard(t, tbl, sid, 0x001E)
	quietPtr := makeQueuePointerForGroup(quietScope, 1, 1)
	quietPtr.Scope.L1 = makeQueueV2Scope16(0x9001, 1)
	quietGroupID := makeQueueV2Scope16(0x9002, 1)

	// Record baseline hot Arena usage across all nodes before cron storm.
	primaryNodeID := tbl.Shards[sid].Primary
	primaryArena := tc.nodes[primaryNodeID].QueueArenaBudget()
	require.NotNil(t, primaryArena)
	require.Equal(t, int64(4<<20), primaryArena.Stats().TotalBytes)

	const (
		numStormQueues = 64
		itemsPerQueue  = 16 // 64 * 16 = 1,024 far-future cold items
		totalColdItems = numStormQueues * itemsPerQueue
	)
	nowMS := clk.NowMS()
	coldDeadlineMS := nowMS + 120_000 // > now + 60s DirectColdLeadMS

	expectedPayloads := make(map[stqueue.ItemKey][]byte, totalColdItems)
	allStormReqs := make([]stqueue.EnqueueReq, 0, totalColdItems)
	stormTenantL1 := makeQueueV2Scope16(0x5701, 1)
	for q := range numStormQueues {
		ptr := makeQueuePointerForGroup(stormScope, uint64(q+1), uint64(q+1000))
		ptr.Scope.L1 = stormTenantL1
		grp := makeQueueV2Scope16(0x5702, uint64(q+1))
		for j := range itemsPerQueue {
			idx := uint64(q*itemsPerQueue + j + 1)
			itemID := fmt.Appendf(nil, "storm-item-%04d", idx)
			k := stqueue.HashItemID(itemID)
			payload := fmt.Appendf(nil, "cron-storm-q%02d-item%04d-payload", q, idx)
			expectedPayloads[k] = payload
			allStormReqs = append(allStormReqs, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  itemID,
				GroupID: grp,
				AtMS:    coldDeadlineMS + int64(j),
				Payload: payload,
			})
		}
	}

	// Run quiet tenant hot workload concurrently with the 1,024-item cold burst.
	const quietItems = 24
	var (
		quietRejects atomic.Int64
		quietDone    atomic.Int64
		wg           sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range quietItems {
			_, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: quietPtr,
				ItemID:  fmt.Appendf(nil, "quiet-item-%04d", i),
				GroupID: quietGroupID,
				AtMS:    clk.NowMS(),
				Payload: []byte("quiet-hot-job"),
			})
			if err != nil {
				quietRejects.Add(1)
				continue
			}
			cb, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     quietPtr,
				MaxItems:    1,
				LeaseTTLMS:  5_000,
				Provisional: true,
				ClientID:    "quiet-worker",
			})
			if err != nil || len(cb.Items) == 0 {
				quietRejects.Add(1)
				continue
			}
			if _, err := tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: cb.Items[0].ItemIDHash,
				LeaseToken: cb.Items[0].LeaseToken,
				LeaseTTLMS: 5_000,
				ClientID:   "quiet-worker",
			}); err != nil {
				quietRejects.Add(1)
				continue
			}
			if err := tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash: cb.Items[0].ItemIDHash,
				LeaseToken: cb.Items[0].LeaseToken,
			}); err != nil {
				quietRejects.Add(1)
				continue
			}
			quietDone.Add(1)
		}
	}()

	// Burst 1,024 far-future items in batches of 64 via QueueEnqueueBatch.
	for off := 0; off < len(allStormReqs); off += 64 {
		end := min(off+64, len(allStormReqs))
		res, err := tc.client.QueueEnqueueBatch(ctx, allStormReqs[off:end])
		require.NoError(t, err)
		require.Len(t, res, end-off)
		for i, r := range res {
			require.NoError(t, r.Err, "cold batch item %d", off+i)
		}
	}
	wg.Wait()

	require.Zero(t, quietRejects.Load(), "quiet tenant must suffer 0 rejections during cron storm")
	require.Equal(t, int64(quietItems), quietDone.Load(), "all quiet tenant hot jobs must complete")

	// Wait for deferred apply to catch up on all replicas (so the last quiet
	// tenant AckLease has applied on followers too), then verify 0 B hot Arena
	// across every node while all 1,024 direct-to-cold jobs sit in cold storage.
	priCommitted := tc.nodes[primaryNodeID].QueueGroup(sid).CommittedLSN()
	queueTCPWaitUntil(t, 5*time.Second, "all replicas apply quiet tenant acks", func() bool {
		for _, nid := range tc.nodeOrder {
			qg := tc.nodes[nid].QueueGroup(sid)
			if qg == nil || qg.AppliedLSN() < priCommitted {
				return false
			}
		}
		return true
	})
	for _, nid := range tc.nodeOrder {
		ab := tc.nodes[nid].QueueArenaBudget()
		require.NotNil(t, ab)
		st := ab.Stats()
		require.Equal(t, int64(0), st.UsedGeneralBytes+st.UsedHeadroomBytes,
			"node %s must allocate 0 hot Arena bytes for 1,024 direct-to-cold items", nid)
	}

	// Advance clock past deadline and drain all 1,024 cold jobs via ClaimWork / ClaimWorkNode + AckLeaseBatch.
	clk.AdvanceWall(130 * time.Second)
	drained := make(map[stqueue.ItemKey]struct{}, totalColdItems)
	ownerID := makeQueueV2Scope16(0xD8A1, 1)
	var claimSeq uint64
	deadline := time.Now().Add(45 * time.Second)
	for len(drained) < totalColdItems && time.Now().Before(deadline) {
		claimSeq++
		var items []stqueue.ClaimedItem
		if claimSeq%2 == 0 {
			cwn, err := tc.client.QueueClaimWorkNode(ctx, primaryNodeID, stqueue.ClaimWorkNodeReq{
				OwnerID:    ownerID,
				Seq:        claimSeq,
				ClientID:   "storm-drainer",
				MaxItems:   32,
				LeaseTTLMS: 10_000,
				MaxWait:    150 * time.Millisecond,
			})
			require.NoError(t, err)
			items = cwn.Resp.Items
		} else {
			cw, err := tc.client.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
				OwnerID:    ownerID,
				Seq:        claimSeq,
				ClientID:   "storm-drainer",
				MaxItems:   32,
				LeaseTTLMS: 10_000,
				MaxWait:    150 * time.Millisecond,
			})
			require.NoError(t, err)
			items = cw.Items
		}
		if len(items) == 0 {
			continue
		}
		// Even mid-claim of cold items, hot Arena bytes MUST remain 0 B!
		st := primaryArena.Stats()
		require.Equal(t, int64(0), st.UsedGeneralBytes+st.UsedHeadroomBytes,
			"cold claim/promotion must allocate 0 hot Arena bytes")

		confReqs := make([]stqueue.ConfirmLeaseReq, len(items))
		ackReqs := make([]stqueue.AckLeaseReq, len(items))
		for i, it := range items {
			want, ok := expectedPayloads[it.ItemIDHash]
			require.True(t, ok, "unexpected item key %x", it.ItemIDHash)
			require.True(t, bytes.Equal(want, it.Payload), "payload mismatch for item %x", it.ItemIDHash)
			confReqs[i] = stqueue.ConfirmLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				LeaseTTLMS: 10_000,
				ClientID:   "storm-drainer",
			}
			ackReqs[i] = stqueue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}
		}
		cr, err := tc.client.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{Items: confReqs})
		require.NoError(t, err)
		for _, r := range cr.Results {
			require.NoError(t, r.Err)
		}
		ar, err := tc.client.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{Items: ackReqs})
		require.NoError(t, err)
		for _, r := range ar.Results {
			require.NoError(t, r.Err)
		}
		for _, it := range items {
			drained[it.ItemIDHash] = struct{}{}
		}
	}
	require.Len(t, drained, totalColdItems, "must drain 100%% of 1,024 far-future cold items")

	// Assert 0 leaked ReadBufferPool bytes and 0 hot Arena bytes across ALL nodes.
	for _, nid := range tc.nodeOrder {
		rp := tc.nodes[nid].QueueReadBufferPool()
		require.NotNil(t, rp)
		require.Equal(t, int64(0), rp.InUseBytes(), "node %s leaked ReadBufferPool bytes", nid)
		ab := tc.nodes[nid].QueueArenaBudget()
		require.NotNil(t, ab)
		st := ab.Stats()
		require.Equal(t, int64(0), st.UsedGeneralBytes+st.UsedHeadroomBytes, "node %s leaked hot Arena bytes", nid)
	}

	// Wait for followers to finish applying all acks before asserting zero
	// follower cold reads/exact probes, checkpointing, and WAL reclaim lag.
	drainCommitted := tc.nodes[primaryNodeID].QueueGroup(sid).CommittedLSN()
	queueTCPWaitUntil(t, 5*time.Second, "all replicas apply cron-storm acks", func() bool {
		for _, nid := range tc.nodeOrder {
			qg := tc.nodes[nid].QueueGroup(sid)
			if qg == nil || qg.AppliedLSN() < drainCommitted {
				return false
			}
		}
		return true
	})

	// Assert 0 follower cold payload reads & 0 follower exact-index probes.
	tc.assertZeroFollowerColdAndExactReads(t, sid, "post-cron-storm-drain")

	// Checkpoint + maint pass on all nodes and assert WALReclaimLag == 0!
	for _, nid := range tc.nodeOrder {
		qg := tc.nodes[nid].QueueGroup(sid)
		require.NotNil(t, qg)
		_, err := qg.SealIdleOlderThan(0)
		require.NoError(t, err)
		_, err = qg.Checkpoint(ctx)
		require.NoError(t, err)
		require.NoError(t, qg.ReclaimWALContext(ctx))
		head := max(qg.DurableLSN(), qg.CommittedLSN(), qg.AppliedLSN())
		require.Equal(t, uint64(0), qg.WALReclaimLag(head),
			"node %s must have WALReclaimLag == 0 after checkpoint/reclaim", nid)
	}
	// Re-assert 0 follower cold payload reads & exact probes AFTER follower apply + checkpoint!
	tc.assertZeroFollowerColdAndExactReads(t, sid, "post-cron-storm-checkpoint")
}

// TestNodeQueueV2LivePartitionMoveOverTCP moves a Queue v2 partition containing
// hot items, multi-segment sealed coldlog/ far-future items, and live confirmed
// leases across 2 RF3 replication groups over real TCP MsgPartMove* RPCs,
// verifying the destination drains 100% of items with exact payloads and 0 loss.
func TestNodeQueueV2LivePartitionMoveOverTCP(t *testing.T) {
	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 2,
		queuePartCount: 2,
		rf:             3,
		clk:            clk,
		mutateNodeCfg: func(_ string, cfg *NodeConfig) {
			cfg.QueueColdLogSegmentBytes = 64 << 10 // small segments so multi-segment sealed coldlog forms easily
			cfg.QueueColdLogSealIdleAge = 10 * time.Minute
			cfg.QueueMaintInterval = 10 * time.Minute
			cfg.QueueDirectColdLeadMS = 60_000
		},
	})
	ctx := context.Background()

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 2)
	srcGroup, dstGroup := tbl.QueueShardIDs[0], tbl.QueueShardIDs[1]
	srcParts := tbl.PartitionsForGroup(srcGroup)
	require.Len(t, srcParts, 1)
	partID := srcParts[0].PartitionID

	// Wait for every node to report alive for both Queue groups.
	health := NewControllerPartitionHealth(tc.ctrl)
	queueTCPWaitUntil(t, 10*time.Second, "both Queue groups healthy targets", func() bool {
		tNow := tc.coord.Table()
		return health.IsGroupHealthyTarget(tNow, srcGroup) && health.IsGroupHealthyTarget(tNow, dstGroup)
	})

	// Seed hot items, multi-segment sealed far-future coldlog items, and live confirmed leases on srcGroup.
	srcScope := findQueueGroupForShard(t, tbl, srcGroup, 0x30BE)
	hotPtr := makeQueuePointerForGroup(srcScope, 1, 1)
	coldPtr := makeQueuePointerForGroup(srcScope, 2, 2)
	leasePtr := makeQueuePointerForGroup(srcScope, 3, 3)
	grpID := makeQueueV2Scope16(0x30BF, 1)

	nowMS := clk.NowMS()
	expected := make(map[stqueue.ItemKey][]byte)

	// 1) Hot items (12 items).
	const numHot = 12
	for i := range numHot {
		itemID := fmt.Appendf(nil, "move-hot-%02d", i)
		payload := fmt.Appendf(nil, "move-hot-item-%02d", i)
		enq, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: hotPtr,
			ItemID:  itemID,
			GroupID: grpID,
			AtMS:    nowMS,
			Payload: payload,
		})
		require.NoError(t, err)
		expected[enq.ItemIDHash] = payload
	}

	// 2) Multi-segment sealed far-future coldlog items (40 x 4 KiB = ~160 KiB > 2 x 64 KiB segments!).
	const numCold = 40
	coldAtMS := nowMS + 120_000
	coldReqs := make([]stqueue.EnqueueReq, 0, numCold)
	for i := range numCold {
		itemID := fmt.Appendf(nil, "move-cold-%03d", i)
		payload := make([]byte, 4096)
		copy(payload, fmt.Appendf(nil, "move-cold-item-%03d-", i))
		for b := 32; b < len(payload); b++ {
			payload[b] = byte((i + b) % 251)
		}
		coldReqs = append(coldReqs, stqueue.EnqueueReq{
			Pointer: coldPtr,
			ItemID:  itemID,
			GroupID: grpID,
			AtMS:    coldAtMS + int64(i),
			Payload: payload,
		})
	}
	coldRes, err := tc.client.QueueEnqueueBatch(ctx, coldReqs)
	require.NoError(t, err)
	for i, r := range coldRes {
		require.NoError(t, r.Err, "cold enqueue %d", i)
		expected[r.Resp.ItemIDHash] = coldReqs[i].Payload
	}

	// Wait for followers to apply all 40 cold items, then seal active coldlog
	// segments on source replicas and assert sealed > 0.
	srcPrimaryID := tbl.Shards[srcGroup].Primary
	srcCommitted := tc.nodes[srcPrimaryID].QueueGroup(srcGroup).CommittedLSN()
	queueTCPWaitUntil(t, 5*time.Second, "source replicas apply cold items before seal", func() bool {
		for _, nid := range tc.nodeOrder {
			qg := tc.nodes[nid].QueueGroup(srcGroup)
			if qg == nil || qg.AppliedLSN() < srcCommitted {
				return false
			}
		}
		return true
	})
	for _, nid := range tc.nodeOrder {
		qg := tc.nodes[nid].QueueGroup(srcGroup)
		require.NotNil(t, qg)
		// Flush buffered direct-cold spill chunks into active coldlog segments,
		// then verify SealIdleOlderThan(0) seals the active non-empty segment
		// and yields multi-segment sealed coldlog files on disk before move.
		p := qg.partition(partID)
		require.NotNil(t, p)
		require.NoError(t, p.coldStore.FlushSpillBuffers(ctx))
		sealed, err := qg.SealIdleOlderThan(0)
		require.NoError(t, err)
		require.Greater(t, sealed, 0, "node %s SealIdleOlderThan(0) must seal active non-empty coldlog segment", nid)
		sealedCount := 0
		for _, seg := range p.coldLog.ListSegments() {
			if seg.Sealed && seg.RecordCount > 0 {
				sealedCount++
			}
		}
		require.GreaterOrEqual(t, sealedCount, 2, "node %s must have multi-segment sealed coldlog before PartitionMove", nid)
	}

	// 3) Live confirmed leases (4 items).
	const numLeased = 4
	for i := range numLeased {
		itemID := fmt.Appendf(nil, "move-leased-%02d", i)
		payload := fmt.Appendf(nil, "move-leased-item-%02d", i)
		enq, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: leasePtr,
			ItemID:  itemID,
			GroupID: grpID,
			AtMS:    nowMS,
			Payload: payload,
		})
		require.NoError(t, err)
		expected[enq.ItemIDHash] = payload
	}
	cbLease, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     leasePtr,
		MaxItems:    numLeased,
		LeaseTTLMS:  4_000,
		Provisional: true,
		ClientID:    "pre-move-worker",
	})
	require.NoError(t, err)
	require.Len(t, cbLease.Items, numLeased)
	for _, it := range cbLease.Items {
		_, err := tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			LeaseTTLMS: 4_000,
			ClientID:   "pre-move-worker",
		})
		require.NoError(t, err)
	}

	// Execute full 7-step live PartitionMove over real TCP (MsgPartMove* RPCs) using
	// TransportPartitionMoveClient + PartitionMoveOrchestrator!
	moveClient := NewTransportPartitionMoveClient(tc.coord.Table, tc.clientTr)
	orch := NewPartitionMoveOrchestrator(tc.coord, moveClient, health, PartitionMoveConfig{
		SnapChunkBytes: 32 << 10,
		TailFetchBytes: 64 << 10,
	})

	startTbl := tc.coord.Table()
	rowBefore, ok := startTbl.Partition(partID)
	require.True(t, ok)
	_, err = tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: rowBefore.OwnershipEpoch,
		TargetGroupID:          dstGroup,
	})
	require.NoError(t, err)

	moveDone := false
	for step := range 128 {
		curTbl := tc.coord.Table()
		done, stepErr := orch.StepPartitionMove(ctx, uint64(step+1), curTbl, partID)
		if stepErr != nil {
			t.Logf("StepPartitionMove step %d transient err: %v", step+1, stepErr)
			time.Sleep(25 * time.Millisecond)
			continue
		}
		if done {
			moveDone = true
			break
		}
	}
	require.True(t, moveDone, "live Queue v2 PartitionMove must complete cleanly")

	finalTbl := tc.coord.Table()
	rowAfter, ok := finalTbl.Partition(partID)
	require.True(t, ok)
	require.Equal(t, dstGroup, rowAfter.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), rowAfter.OwnershipEpoch)
	require.True(t, rowAfter.OwnerActivated)
	require.Nil(t, rowAfter.Migration)

	// Reconcile all nodes to the final table version.
	for _, nid := range tc.nodeOrder {
		require.NoError(t, tc.nodes[nid].ReconcileTable(ctx, finalTbl))
	}

	// Advance clock past both the cold deadline (120s) and the 4s lease TTL so
	// ALL items (hot + multi-segment cold + scavenged live leases) become due
	// on dstGroup, and drain 100% of them directly from dstGroup's primary!
	clk.AdvanceWall(130 * time.Second)
	dstPrimaryID := finalTbl.Shards[dstGroup].Primary
	dstQG := tc.nodes[dstPrimaryID].QueueGroup(dstGroup)
	require.NotNil(t, dstQG)

	// Scavenge expired live leases on dstGroup so they return to ready.
	_, err = dstQG.Scavenge(ctx, partID, rowAfter.OwnershipEpoch, stqueue.ScavengeReq{MaxItems: 64})
	require.NoError(t, err)

	drained := make(map[stqueue.ItemKey][]byte, len(expected))
	drainPointer := func(ptr stqueue.PointerKey, wantCount int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		gotCount := 0
		for gotCount < wantCount && time.Now().Before(deadline) {
			cb, err := dstQG.ClaimBatch(ctx, partID, rowAfter.OwnershipEpoch, queuev2.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    16,
				LeaseTTLMS:  10_000,
				Provisional: true,
				ClientID:    "dst-drainer",
			})
			require.NoError(t, err)
			if len(cb.Items) == 0 {
				_, _ = dstQG.Scavenge(ctx, partID, rowAfter.OwnershipEpoch, stqueue.ScavengeReq{MaxItems: 64})
				time.Sleep(25 * time.Millisecond)
				continue
			}
			for _, it := range cb.Items {
				drained[it.ItemKey] = bytes.Clone(it.Payload)
				gotCount++
				_, _, err := dstQG.ConfirmLeaseWire(ctx, partID, rowAfter.OwnershipEpoch, it.ItemKey, it.Token.Token, 10_000, "dst-drainer")
				require.NoError(t, err)
				_, err = dstQG.AckLeaseWire(ctx, partID, rowAfter.OwnershipEpoch, it.ItemKey, it.Token.Token, "dst-drainer", 0)
				require.NoError(t, err)
			}
		}
		require.Equal(t, wantCount, gotCount, "pointer %+v drained count", ptr)
	}

	drainPointer(hotPtr, numHot)
	drainPointer(coldPtr, numCold)
	drainPointer(leasePtr, numLeased)

	require.Len(t, drained, len(expected), "destination must drain 100%% of migrated items with 0 loss")
	for k, wantPayload := range expected {
		gotPayload, ok := drained[k]
		require.True(t, ok, "missing migrated item %x", k)
		require.True(t, bytes.Equal(wantPayload, gotPayload), "payload mismatch for migrated item %x", k)
	}

	// Verify Table.QueueSlotPartitions synced QueueSlots so tc.client
	// automatically routes post-move RPCs for srcScope to dstGroup (without
	// passing PartitionID), and verify multi-partition QueueStats /
	// QueueReadyPointers aggregation + ConfirmLeaseBatch/AckLeaseBatch across
	// both partitions hosted on dstGroup.
	_, err = tc.client.RefreshTable(ctx)
	require.NoError(t, err)
	routedPart, routedShard, ok := finalTbl.RouteQueueGroupPartition(srcScope)
	require.True(t, ok)
	require.Equal(t, partID, routedPart.PartitionID)
	require.Equal(t, dstGroup, routedShard.ShardID)

	dstNativeScope := findQueueGroupForShard(t, tbl, dstGroup, 0x7711)
	dstNativePtr := makeQueuePointerForGroup(dstNativeScope, 1, 1)

	// Enqueue one item into migrated partition (via tc.client routing automatically
	// to dstGroup!) and one item into dstGroup's original partition.
	postMoveEnq, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: hotPtr,
		ItemID:  []byte("post-move-auto-routed-item"),
		GroupID: grpID,
		AtMS:    clk.NowMS(),
		Payload: []byte("auto-routed-payload"),
	})
	require.NoError(t, err)
	nativeEnq, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: dstNativePtr,
		ItemID:  []byte("dst-native-part-item"),
		GroupID: grpID,
		AtMS:    clk.NowMS(),
		Payload: []byte("native-part-payload"),
	})
	require.NoError(t, err)

	// QueueStats and QueueReadyPointers must aggregate across BOTH partitions on dstGroup!
	aggStats, err := tc.client.QueueStats(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, aggStats.BacklogSize, int64(2))
	aggReady, err := tc.client.QueueReadyPointers(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(aggReady), 2)

	// Claim both items from their respective partitions via tc.client, then
	// ConfirmLeaseBatch and AckLeaseBatch BOTH in a single multi-partition batch!
	cbMig, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     hotPtr,
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "post-move-wire-worker",
	})
	require.NoError(t, err)
	require.Len(t, cbMig.Items, 1)
	require.Equal(t, postMoveEnq.ItemIDHash, cbMig.Items[0].ItemIDHash)

	cbNat, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     dstNativePtr,
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "post-move-wire-worker",
	})
	require.NoError(t, err)
	require.Len(t, cbNat.Items, 1)
	require.Equal(t, nativeEnq.ItemIDHash, cbNat.Items[0].ItemIDHash)

	confBoth, err := tc.client.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{
		Items: []stqueue.ConfirmLeaseReq{
			{
				ItemIDHash: cbMig.Items[0].ItemIDHash,
				LeaseToken: cbMig.Items[0].LeaseToken,
				LeaseTTLMS: 5_000,
				ClientID:   "post-move-wire-worker",
			},
			{
				ItemIDHash: cbNat.Items[0].ItemIDHash,
				LeaseToken: cbNat.Items[0].LeaseToken,
				LeaseTTLMS: 5_000,
				ClientID:   "post-move-wire-worker",
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, confBoth.Results, 2)
	require.NoError(t, confBoth.Results[0].Err)
	require.NoError(t, confBoth.Results[1].Err)

	ackBoth, err := tc.client.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{
		Items: []stqueue.AckLeaseReq{
			{ItemIDHash: cbMig.Items[0].ItemIDHash, LeaseToken: cbMig.Items[0].LeaseToken},
			{ItemIDHash: cbNat.Items[0].ItemIDHash, LeaseToken: cbNat.Items[0].LeaseToken},
		},
	})
	require.NoError(t, err)
	require.Len(t, ackBoth.Results, 2)
	require.NoError(t, ackBoth.Results[0].Err)
	require.NoError(t, ackBoth.Results[1].Err)

	// Verify destination followers also respected zero cold reads / exact probes.
	tc.assertZeroFollowerColdAndExactReads(t, dstGroup, "post-partition-move-dst")
}

// TestNodeQueueV2LazyPoolAndCacheBudget verifies:
//  1. A KV-only (or Run-only) Node with QueueV2: true opens 0 queue Pebble DBs
//     (mountedPebbleCounts queue == 0) and passes tight cache budgets.
//  2. Mounting 4 QueueGroups on a QueueV2 node counts queuePool.NumDBs() ONCE
//     (not 4x) in mountedPebbleCounts and cache budget validation.
func TestNodeQueueV2LazyPoolAndCacheBudget(t *testing.T) {
	ctx := context.Background()

	// Part 1: KV-only node with QueueV2: true opens 0 Queue Pebble DBs and
	// fits a tight cache budget that only covers KV pool DBs (no queue DBs).
	t.Run("KVOnlyOpensZeroQueuePebbleDBs", func(t *testing.T) {
		clk := sys.NewRealClock()
		coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:    clk,
			LeaseTTL: 600 * time.Millisecond,
			MaxDrift: 50 * time.Millisecond,
		})
		defer func() { _ = coord.Close() }()

		tr := tcp.New(tcp.Config{ControlStreamsPerNode: 1, BulkStreamsPerNode: 1})
		defer func() { _ = tr.Close() }()
		var h Handler
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if h == nil {
				return 0, nil, ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		require.NoError(t, err)

		_, err = coord.Propose(ctx, Command{
			Type:        CmdInit,
			Nodes:       []NodeRow{{ID: "kv-only-1", Addr: addr, AZ: "az-a", BootID: "b1", Voter: true}},
			RF:          1,
			NumKVShards: 2,
			LeaseTTLMS:  600,
			MaxDriftMS:  50,
		})
		require.NoError(t, err)

		// Tight cache: covers 2 KV pool DBs * 4 * 2 MiB = 16 MiB + 8 MiB min block cache = 24 MiB.
		// Would FAIL if 4 Queue Pebble DBs (4 * 2 * 4 MiB = 32 MiB) were eagerly opened!
		node, err := NewNode(NodeConfig{
			NodeID:                      "kv-only-1",
			Addr:                        addr,
			AZ:                          "az-a",
			BootID:                      "b1",
			DataDir:                     t.TempDir(),
			Clock:                       clk,
			Coordinator:                 coord,
			Transport:                   tr,
			KeyTTL:                      24 * time.Hour,
			KVPebblePoolDBs:             2,
			KVMemTableBytes:             2 << 20,
			KVCacheBytes:                28 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			QueueV2:                     true,
			QueuePebblePoolDBs:          4,
			QueueColdIndexMemTableBytes: 4 << 20,
		})
		require.NoError(t, err)
		h = node.HandleRPC
		defer func() { _ = node.Close() }()

		require.NoError(t, node.Start(ctx))
		queueTCPWaitUntil(t, 5*time.Second, "KV shards mounted on kv-only node", func() bool {
			kvCount, _ := node.mountedPebbleCounts()
			return kvCount == 2
		})

		kvCount, queueCount := node.mountedPebbleCounts()
		require.Equal(t, 2, kvCount, "KV pool must open exactly KVPebblePoolDBs=2 DBs")
		require.Equal(t, 0, queueCount, "KV-only node with QueueV2=true must open 0 Queue Pebble DBs")
		require.Nil(t, node.QueueArenaBudget(), "QueueArenaBudget must remain nil until first QueueGroup mounts")
		require.Nil(t, node.QueueReadBufferPool(), "QueueReadBufferPool must remain nil until first QueueGroup mounts")
	})

	// Part 2: Mounting 4 QueueGroups counts queuePool.NumDBs() ONCE (not 4x).
	t.Run("FourQueueGroupsCountPoolOnce", func(t *testing.T) {
		clk := sys.NewRealClock()
		coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:    clk,
			LeaseTTL: 600 * time.Millisecond,
			MaxDrift: 50 * time.Millisecond,
		})
		defer func() { _ = coord.Close() }()

		tr := tcp.New(tcp.Config{ControlStreamsPerNode: 1, BulkStreamsPerNode: 1})
		defer func() { _ = tr.Close() }()
		var h Handler
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if h == nil {
				return 0, nil, ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		require.NoError(t, err)

		// Pool has 2 DBs (2 * 2 * 4 MiB = 16 MiB memtable + 8 MiB min block = 24 MiB).
		// With 4 mounted QueueGroups, a buggy 4x multiplier would need 4*2*4 + 8 = 40 MiB
		// (or 4*2*2*4 + 8 = 72 MiB) and fail against 28 MiB cache!
		// Create Node before CmdInit so NewNode opens 0 queue Pebble DBs lazily.
		node, err := NewNode(NodeConfig{
			NodeID:                      "q-node-1",
			Addr:                        addr,
			AZ:                          "az-a",
			BootID:                      "b1",
			DataDir:                     t.TempDir(),
			Clock:                       clk,
			Coordinator:                 coord,
			Transport:                   tr,
			KeyTTL:                      24 * time.Hour,
			KVCacheBytes:                28 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			QueueV2:                     true,
			QueuePebblePoolDBs:          2,
			QueueColdIndexMemTableBytes: 4 << 20,
			NodeQueueArenaBudgetBytes:   8 << 20,
		})
		require.NoError(t, err)
		h = node.HandleRPC
		defer func() { _ = node.Close() }()

		// Before any QueueGroup mounts, pool is NOT opened yet!
		kvBefore, qBefore := node.mountedPebbleCounts()
		require.Equal(t, 0, kvBefore)
		require.Equal(t, 0, qBefore)
		require.Nil(t, node.QueueArenaBudget())
		require.Nil(t, node.QueueReadBufferPool())

		_, err = coord.Propose(ctx, Command{
			Type:           CmdInit,
			Nodes:          []NodeRow{{ID: "q-node-1", Addr: addr, AZ: "az-a", BootID: "b1", Voter: true}},
			RF:             1,
			NumQueueShards: 4,
			LeaseTTLMS:     600,
			MaxDriftMS:     50,
		})
		require.NoError(t, err)

		require.NoError(t, node.Start(ctx))
		tbl := coord.Table()
		require.Len(t, tbl.QueueShardIDs, 4)
		queueTCPWaitUntil(t, 8*time.Second, "all 4 QueueGroups mounted", func() bool {
			for _, sid := range tbl.QueueShardIDs {
				if node.QueueGroup(sid) == nil {
					return false
				}
			}
			return true
		})

		kvAfter, qAfter := node.mountedPebbleCounts()
		require.Equal(t, 0, kvAfter, "Queue-only node must open 0 KV Pebble DBs")
		require.Equal(t, 2, qAfter, "4 QueueGroups must count queuePool.NumDBs() (2) ONCE, not 4x")
		require.Equal(t, 2, node.effectiveQueuePoolDBCount(4))
		require.NotNil(t, node.QueueArenaBudget())
		require.NotNil(t, node.QueueReadBufferPool())
		require.Equal(t, pebblepool.DefaultQueueNumDBs, 4)

		// Also verify validation rejects negative / out-of-range Queue v2 config values.
		_, badErr := NewNode(NodeConfig{
			NodeID:             "bad",
			QueueV2:            true,
			QueuePebblePoolDBs: pebblepool.MaxNumDBs + 1,
		})
		require.Error(t, badErr)
	})
}

// TestNodeQueueV2ReviewRegressions verifies:
//   - ClaimWorkVerified does not poison claimReplay on verify failure
//     and does not revoke live volatile tokens on replay-hit verify failure.
//   - MsgQueueUnclaimAndPark rejects wrong-shard lease token prefixes.
func TestNodeQueueV2ReviewRegressions(t *testing.T) {
	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 1,
		rf:             3,
		clk:            clk,
	})
	ctx := context.Background()

	tbl := tc.coord.Table()
	sid := tbl.QueueShardIDs[0]
	primaryID := tbl.Shards[sid].Primary
	primaryNode := tc.nodes[primaryID]
	qg := primaryNode.QueueGroup(sid)
	require.NotNil(t, qg)

	groupScope := findQueueGroupForShard(t, tbl, sid, 0xFACE)
	ptr := makeQueuePointerForGroup(groupScope, 1, 1)
	grpID := makeQueueV2Scope16(0xFACF, 1)

	enq, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("review-reg-item-1"),
		GroupID: grpID,
		AtMS:    clk.NowMS(),
		Payload: []byte("review-payload"),
	})
	require.NoError(t, err)

	// Case 1a: verifyBeforeRecord fails on fresh claim -> volatile tokens are
	// released and claimReplay is NOT poisoned, so retry with same nonce succeeds.
	partID, epoch, ok := qg.PrimaryPartitionIDForGroup()
	require.True(t, ok)
	nonceOwner := makeQueueV2Scope16(0x7777, 1)
	cwReq := stqueue.ClaimWorkReq{
		OwnerID:     nonceOwner,
		Seq:         42,
		ClientID:    "reg-worker",
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		MaxWait:     0,
		ShardID:     sid,
	}
	errVerifyFailed := errors.New("simulated primary lease expired")
	_, err = qg.ClaimWorkVerified(ctx, partID, epoch, cwReq, func() error {
		return errVerifyFailed
	})
	require.ErrorIs(t, err, errVerifyFailed)

	// Retry with identical nonce must NOT hit a poisoned replay entry; it must
	// claim a fresh live volatile token.
	claimed, err := qg.ClaimWorkVerified(ctx, partID, epoch, cwReq, func() error { return nil })
	require.NoError(t, err)
	require.Len(t, claimed.Items, 1)
	require.Equal(t, enq.ItemIDHash, claimed.Items[0].ItemIDHash)

	// Case 1b: duplicate retry hits claimReplay and fails verifyBeforeRecord ->
	// live volatile token delivered above must NOT be revoked!
	_, err = qg.ClaimWorkVerified(ctx, partID, epoch, cwReq, func() error {
		return errVerifyFailed
	})
	require.ErrorIs(t, err, errVerifyFailed)

	// MsgQueueUnclaimAndPark with a wrong-shard lease token prefix must
	// reject with WrongShardError rather than stripping the upper 20 bits.
	wrongShardTok := wireLeaseTokenFromQueueV2(sid+1, claimed.Items[0].LeaseToken)
	reqPayload, err := EncodeQueueUnclaimAndParkReq(QueueUnclaimAndParkReq{
		Header: ClientHeader{ShardID: sid},
		Req: stqueue.UnclaimAndParkReq{
			Pointer: ptr,
			Items: []stqueue.AckLeaseReq{{
				ItemIDHash: claimed.Items[0].ItemIDHash,
				LeaseToken: wrongShardTok,
			}},
			ParkTTLMS: 10_000,
			ClientID:  "reg-worker",
		},
	})
	require.NoError(t, err)
	_, respBytes, err := primaryNode.HandleRPC(ctx, MsgQueueUnclaimAndPark, reqPayload)
	require.NoError(t, err)
	uResp, err := DecodeQueueUnclaimAndParkResp(respBytes)
	require.NoError(t, err)
	var wrongErr *WrongShardError
	require.ErrorAs(t, DecodeWireError(uResp.Err), &wrongErr)

	// Confirm the original live volatile token still confirms and acks cleanly!
	wireTok := wireLeaseTokenFromQueueV2(sid, claimed.Items[0].LeaseToken)
	_, err = tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: claimed.Items[0].ItemIDHash,
		LeaseToken: wireTok,
		LeaseTTLMS: 5_000,
		ClientID:   "reg-worker",
	})
	require.NoError(t, err)
	require.NoError(t, tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: claimed.Items[0].ItemIDHash,
		LeaseToken: wireTok,
	}))

	// Sequential: true pointer must not wedge when ReleaseVolatileTokens runs.
	// ReleaseVolatileTokens rolls back a provisional claim (Descriptor.ProvisionalCount
	// must decrement back to 0 so the pointer remains immediately claimable).
	seqPtr := makeQueuePointerForGroup(groupScope, 99, 9901)
	_, err = tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer:    seqPtr,
		ItemID:     []byte("seq-reg-item-1"),
		GroupID:    grpID,
		AtMS:       clk.NowMS(),
		Sequential: true,
		Payload:    []byte("seq-1"),
	})
	require.NoError(t, err)
	_, err = tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer:    seqPtr,
		ItemID:     []byte("seq-reg-item-2"),
		GroupID:    grpID,
		AtMS:       clk.NowMS() + 1,
		Sequential: true,
		Payload:    []byte("seq-2"),
	})
	require.NoError(t, err)

	_, err = qg.ClaimWorkVerified(ctx, partID, epoch, stqueue.ClaimWorkReq{
		OwnerID:     nonceOwner,
		Seq:         99,
		ClientID:    "seq-worker",
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ShardID:     sid,
	}, func() error { return errVerifyFailed })
	require.ErrorIs(t, err, errVerifyFailed)

	// Immediately claim via Sequential ClaimBatch; if ProvisionalCount leaked,
	// this would return 0 items forever!
	seqCB1, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     seqPtr,
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		Sequential:  true,
		ClientID:    "seq-worker",
	})
	require.NoError(t, err)
	require.Len(t, seqCB1.Items, 1, "Sequential pointer must not wedge after ReleaseVolatileTokens rollback")
	_, err = tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: seqCB1.Items[0].ItemIDHash,
		LeaseToken: seqCB1.Items[0].LeaseToken,
		LeaseTTLMS: 5_000,
		ClientID:   "seq-worker",
	})
	require.NoError(t, err)
	require.NoError(t, tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: seqCB1.Items[0].ItemIDHash,
		LeaseToken: seqCB1.Items[0].LeaseToken,
	}))
	seqCB2, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     seqPtr,
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		Sequential:  true,
		ClientID:    "seq-worker",
	})
	require.NoError(t, err)
	require.Len(t, seqCB2.Items, 1)
	_, err = tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: seqCB2.Items[0].ItemIDHash,
		LeaseToken: seqCB2.Items[0].LeaseToken,
		LeaseTTLMS: 5_000,
		ClientID:   "seq-worker",
	})
	require.NoError(t, err)
	require.NoError(t, tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: seqCB2.Items[0].ItemIDHash,
		LeaseToken: seqCB2.Items[0].LeaseToken,
	}))

	// DeferEngineApply=true with paused applier on a 2-partition QueueGroup:
	// ResolvePartitionForLease must flush pending replicated records
	// when AppliedLSN < CommittedLSN and locate a confirmed lease on partition 2!
	t.Run("PausedApplierMultiPartitionResolveLease", func(t *testing.T) {
		tc2 := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
			numNodes:       3,
			numQueueShards: 1,
			queuePartCount: 2,
			rf:             3,
			mutateNodeCfg: func(_ string, cfg *NodeConfig) {
				// Long commit-persist interval so deferred apply stays lagged after commit.
				cfg.KVCommitPersistInterval = 10 * time.Second
				cfg.KVCommitPersistMinInterval = 10 * time.Second
			},
		})
		tbl2 := tc2.coord.Table()
		sid2 := tbl2.QueueShardIDs[0]
		parts := tbl2.PartitionsForGroup(sid2)
		require.Len(t, parts, 2)
		part2 := parts[1]

		pri2ID := tbl2.Shards[sid2].Primary
		qg2 := tc2.nodes[pri2ID].QueueGroup(sid2)
		require.NotNil(t, qg2)

		var scope2 [16]byte
		for i := range uint64(100_000) {
			var cand [16]byte
			binary.LittleEndian.PutUint64(cand[0:8], 0x2222)
			binary.LittleEndian.PutUint64(cand[8:16], i)
			if pr, _, ok := tbl2.RouteQueueGroupPartition(cand); ok && pr.PartitionID == part2.PartitionID {
				scope2 = cand
				break
			}
		}
		require.NotEqual(t, [16]byte{}, scope2)
		ptr2 := makeQueuePointerForGroup(scope2, 1, 1)

		_, err := tc2.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte("paused-apply-p2-item"),
			GroupID: makeQueueV2Scope16(0x2223, 1),
			AtMS:    tc2.clk.NowMS(),
			Payload: []byte("p2-payload"),
		})
		require.NoError(t, err)
		cb2, err := tc2.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptr2,
			MaxItems:    1,
			LeaseTTLMS:  10_000,
			Provisional: true,
			ClientID:    "p2-worker",
		})
		require.NoError(t, err)
		require.Len(t, cb2.Items, 1)
		_, err = tc2.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: cb2.Items[0].ItemIDHash,
			LeaseToken: cb2.Items[0].LeaseToken,
			LeaseTTLMS: 10_000,
			ClientID:   "p2-worker",
		})
		require.NoError(t, err)

		// Failover to a follower whose deferred applier has NOT yet run the 10s
		// persist tick; verify ResolvePartitionForLease flushes pending records
		// and finds the confirmed lease on partition 2!
		oldPri := pri2ID
		tc2.stopNode(oldPri)
		var newPri string
		for _, peer := range tbl2.Shards[sid2].InSync {
			if peer != oldPri {
				newPri = peer
				break
			}
		}
		require.NotEmpty(t, newPri)
		sr2 := tc2.coord.Table().Shards[sid2]
		_, err = tc2.coord.Propose(ctx, Command{
			Type:          CmdElectPrimary,
			ShardID:       sid2,
			ExpectedEpoch: sr2.Epoch,
			ExpectedTerm:  sr2.Term,
			NodeID:        newPri,
			Force:         true,
		})
		require.NoError(t, err)
		queueTCPWaitUntil(t, 10*time.Second, "new primary open on 2-part paused-applier cluster", func() bool {
			tNow := tc2.coord.Table()
			sr := tNow.Shards[sid2]
			if sr.Primary != newPri || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := tc2.nodes[newPri].Replica(sid2)
			return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary
		})

		newQG := tc2.nodes[newPri].QueueGroup(sid2)
		rawTok := queueV2TokenFromWire(cb2.Items[0].LeaseToken)
		gotPID, gotEp, found := newQG.ResolvePartitionForLease(ctx, cb2.Items[0].ItemIDHash, rawTok)
		require.True(t, found, "ResolvePartitionForLease must flush pending replicated records and find confirmed lease on part2")
		require.Equal(t, part2.PartitionID, gotPID)
		require.Equal(t, part2.OwnershipEpoch, gotEp)

		// Also verify ExtendLease + AckLease over real TCP Client succeed on part2!
		_, err = tc2.client.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
			ItemIDHash:    cb2.Items[0].ItemIDHash,
			LeaseToken:    cb2.Items[0].LeaseToken,
			NewLeaseTTLMS: 15_000,
		})
		require.NoError(t, err)
		require.NoError(t, tc2.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: cb2.Items[0].ItemIDHash,
			LeaseToken: cb2.Items[0].LeaseToken,
		}))
	})
}

func findQueueScopeForPartition(t *testing.T, tbl *Table, wantPID partition.PartitionID, seed uint64) [16]byte {
	t.Helper()
	for i := range uint64(200_000) {
		var cand [16]byte
		binary.LittleEndian.PutUint64(cand[0:8], seed)
		binary.LittleEndian.PutUint64(cand[8:16], i)
		if pr, _, ok := tbl.RouteQueueGroupPartition(cand); ok && pr.PartitionID == wantPID {
			return cand
		}
	}
	t.Fatalf("could not find queue scope routing to partition %d", wantPID)
	return [16]byte{}
}

func moveQueuePartitionOverTCP(
	t *testing.T,
	ctx context.Context,
	tc *queueV2TCPCluster,
	partID partition.PartitionID,
	dstGroup uint32,
) *Table {
	t.Helper()
	health := NewControllerPartitionHealth(tc.ctrl)
	moveClient := NewTransportPartitionMoveClient(tc.coord.Table, tc.clientTr)
	orch := NewPartitionMoveOrchestrator(tc.coord, moveClient, health, PartitionMoveConfig{
		SnapChunkBytes: 32 << 10,
		TailFetchBytes: 64 << 10,
	})

	startTbl := tc.coord.Table()
	rowBefore, ok := startTbl.Partition(partID)
	require.True(t, ok)
	_, err := tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: rowBefore.OwnershipEpoch,
		TargetGroupID:          dstGroup,
	})
	require.NoError(t, err)

	moveDone := false
	for step := range 128 {
		curTbl := tc.coord.Table()
		done, stepErr := orch.StepPartitionMove(ctx, uint64(step+1), curTbl, partID)
		if stepErr != nil {
			t.Logf("StepPartitionMove step %d transient err: %v", step+1, stepErr)
			time.Sleep(25 * time.Millisecond)
			continue
		}
		if done {
			moveDone = true
			break
		}
	}
	require.True(t, moveDone, "live Queue v2 PartitionMove for partition %d must complete cleanly", partID)

	finalTbl := tc.coord.Table()
	rowAfter, ok := finalTbl.Partition(partID)
	require.True(t, ok)
	require.Equal(t, dstGroup, rowAfter.OwnerGroupID)
	require.Greater(t, rowAfter.OwnershipEpoch, rowBefore.OwnershipEpoch)
	require.True(t, rowAfter.OwnerActivated)
	require.Nil(t, rowAfter.Migration)

	for _, nid := range tc.nodeOrder {
		require.NoError(t, tc.nodes[nid].ReconcileTable(ctx, finalTbl))
	}
	return finalTbl
}

func TestNodeQueueV2ClientPostMoveAndMultiPartitionProbe(t *testing.T) {
	t.Run("2GroupMove_DrainedSource_2PartDest_ClientAndStaleRedirect", func(t *testing.T) {
		tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
			numNodes:       3,
			numQueueShards: 2,
			queuePartCount: 2,
			rf:             3,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		preTbl := tc.coord.Table()
		require.Len(t, preTbl.QueueShardIDs, 2)
		g1, g2 := preTbl.QueueShardIDs[0], preTbl.QueueShardIDs[1]
		g1Parts := preTbl.PartitionsForGroup(g1)
		g2Parts := preTbl.PartitionsForGroup(g2)
		require.Len(t, g1Parts, 1)
		require.Len(t, g2Parts, 1)
		p1, p2 := g1Parts[0].PartitionID, g2Parts[0].PartitionID

		health := NewControllerPartitionHealth(tc.ctrl)
		queueTCPWaitUntil(t, 10*time.Second, "both Queue groups healthy", func() bool {
			tNow := tc.coord.Table()
			return health.IsGroupHealthyTarget(tNow, g1) && health.IsGroupHealthyTarget(tNow, g2)
		})

		scope1 := findQueueScopeForPartition(t, preTbl, p1, 0x8101)
		scope2 := findQueueScopeForPartition(t, preTbl, p2, 0x8202)
		ptr1 := makeQueuePointerForGroup(scope1, 1, 1)
		ptr2 := makeQueuePointerForGroup(scope2, 1, 1)
		grpP1 := makeQueueV2Scope16(0x8301, 1)
		cancelGrpP1 := makeQueueV2Scope16(0x8302, 1)
		grpP2 := makeQueueV2Scope16(0x8303, 1)

		nowMS := tc.clk.NowMS()

		// Seed items in both P1 and P2 before the move via tc.client.
		p1Keep, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr1,
			ItemID:  []byte("probe-p1-keep"),
			GroupID: grpP1,
			AtMS:    nowMS,
			Payload: []byte("probe-p1-keep-payload"),
		})
		require.NoError(t, err)

		p1CancelKeys := make([]stqueue.ItemKey, 4)
		for i := range 4 {
			enq, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr1,
				ItemID:  fmt.Appendf(nil, "probe-p1-cancel-%d", i),
				GroupID: cancelGrpP1,
				AtMS:    nowMS + int64(i),
				Payload: fmt.Appendf(nil, "probe-p1-cancel-payload-%d", i),
			})
			require.NoError(t, err)
			p1CancelKeys[i] = enq.ItemIDHash
		}

		p2Keep, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte("probe-p2-keep"),
			GroupID: grpP2,
			AtMS:    nowMS,
			Payload: []byte("probe-p2-keep-payload"),
		})
		require.NoError(t, err)

		// Create a second client that caches the pre-move table (P1 -> G1, epoch 1).
		seeds := make([]string, len(tc.nodeOrder))
		for i, id := range tc.nodeOrder {
			seeds[i] = tc.addrs[id]
		}
		staleClient, err := NewClient(ClientConfig{
			Transport:    tc.clientTr,
			Seeds:        seeds,
			Clock:        tc.clk,
			MaxRetries:   12,
			RetryBackoff: 15 * time.Millisecond,
		})
		require.NoError(t, err)
		staleTblBefore, err := staleClient.RefreshTable(ctx)
		require.NoError(t, err)
		require.Equal(t, preTbl.Version, staleTblBefore.Version)

		// Move P1 from G1 -> G2 so G2 owns P1 + P2 and G1 owns 0 partitions.
		finalTbl := moveQueuePartitionOverTCP(t, ctx, tc, p1, g2)
		require.Empty(t, finalTbl.PartitionsForGroup(g1))
		require.Len(t, finalTbl.PartitionsForGroup(g2), 2)

		_, err = tc.client.RefreshTable(ctx)
		require.NoError(t, err)

		// 1) QueueGetItem WITH GroupScope AND WITHOUT GroupScope (scatter-gather) for P1 and P2.
		gotP1Scoped, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: p1Keep.ItemIDHash,
			GroupScope: scope1,
		})
		require.NoError(t, err)
		require.Equal(t, []byte("probe-p1-keep-payload"), gotP1Scoped.Payload)

		gotP1Scatter, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: p1Keep.ItemIDHash,
		})
		require.NoError(t, err)
		require.Equal(t, []byte("probe-p1-keep-payload"), gotP1Scatter.Payload)

		gotP2Scoped, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: p2Keep.ItemIDHash,
			GroupScope: scope2,
		})
		require.NoError(t, err)
		require.Equal(t, []byte("probe-p2-keep-payload"), gotP2Scoped.Payload)

		gotP2Scatter, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: p2Keep.ItemIDHash,
		})
		require.NoError(t, err)
		require.Equal(t, []byte("probe-p2-keep-payload"), gotP2Scatter.Payload)

		// Also verify QueueInspectItem without GroupScope on both P1 and P2.
		inspP1, err := tc.client.QueueInspectItem(ctx, stqueue.InspectItemReq{ItemIDHash: p1Keep.ItemIDHash})
		require.NoError(t, err)
		require.Equal(t, p1Keep.ItemIDHash, inspP1.Item.ItemIDHash)
		inspP2, err := tc.client.QueueInspectItem(ctx, stqueue.InspectItemReq{ItemIDHash: p2Keep.ItemIDHash})
		require.NoError(t, err)
		require.Equal(t, p2Keep.ItemIDHash, inspP2.Item.ItemIDHash)

		// 2) QueueItemsByGroup WITH and WITHOUT GroupScope for both P1 and P2.
		byGrpP1Scoped, err := tc.client.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{
			GroupID:    cancelGrpP1,
			GroupScope: scope1,
		})
		require.NoError(t, err)
		require.Len(t, byGrpP1Scoped.Items, 4)

		byGrpP1Fanout, err := tc.client.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{
			GroupID: cancelGrpP1,
		})
		require.NoError(t, err)
		require.Len(t, byGrpP1Fanout.Items, 4)

		byGrpP2Scoped, err := tc.client.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{
			GroupID:    grpP2,
			GroupScope: scope2,
		})
		require.NoError(t, err)
		require.Len(t, byGrpP2Scoped.Items, 1)

		byGrpP2Fanout, err := tc.client.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{
			GroupID: grpP2,
		})
		require.NoError(t, err)
		require.Len(t, byGrpP2Fanout.Items, 1)

		// 3) QueueCancelGroup WITHOUT GroupScope (fan-out across drained G1 + 2-part G2)
		// must cancel all 4 moved items in P1!
		require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID: cancelGrpP1,
		}))
		for _, k := range p1CancelKeys {
			_, gerr := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: k})
			require.ErrorIs(t, gerr, stqueue.ErrNotFound, "canceled P1 item must not be found")
		}
		afterCancel, err := tc.client.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{
			GroupID: cancelGrpP1,
		})
		require.NoError(t, err)
		require.Empty(t, afterCancel.Items)

		// Also verify QueueCancelGroup WITH GroupScope on P1.
		scopedCancelGrp := makeQueueV2Scope16(0x8304, 1)
		scopedEnq, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr1,
			ItemID:  []byte("probe-p1-scoped-cancel"),
			GroupID: scopedCancelGrp,
			AtMS:    nowMS,
			Payload: []byte("scoped-cancel-payload"),
		})
		require.NoError(t, err)
		require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:    scopedCancelGrp,
			GroupScope: scope1,
		}))
		_, err = tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: scopedEnq.ItemIDHash,
			GroupScope: scope1,
		})
		require.ErrorIs(t, err, stqueue.ErrNotFound)

		// 4) QueueEnqueue + mixed-partition QueueEnqueueBatch (P1 + P2 in ONE call)
		// + QueueClaimBatch + QueueConfirmLease + QueueAckLease for both P1 and P2!
		ptr1Post := makeQueuePointerForGroup(scope1, 9, 1)
		ptr2Post := makeQueuePointerForGroup(scope2, 9, 1)
		batchRes, err := tc.client.QueueEnqueueBatch(ctx, []stqueue.EnqueueReq{
			{
				Pointer: ptr1Post,
				ItemID:  []byte("post-batch-p1"),
				GroupID: grpP1,
				AtMS:    nowMS,
				Payload: []byte("post-batch-p1-payload"),
			},
			{
				Pointer: ptr2Post,
				ItemID:  []byte("post-batch-p2"),
				GroupID: grpP2,
				AtMS:    nowMS,
				Payload: []byte("post-batch-p2-payload"),
			},
		})
		require.NoError(t, err)
		require.Len(t, batchRes, 2)
		require.NoError(t, batchRes[0].Err)
		require.NoError(t, batchRes[1].Err)

		for _, tcCase := range []struct {
			name string
			ptr  stqueue.PointerKey
			want string
		}{
			{"P1", ptr1Post, "post-batch-p1-payload"},
			{"P2", ptr2Post, "post-batch-p2-payload"},
		} {
			cb, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     tcCase.ptr,
				MaxItems:    4,
				LeaseTTLMS:  10_000,
				Provisional: true,
				ClientID:    "post-move-worker",
			})
			require.NoError(t, err, tcCase.name)
			require.Len(t, cb.Items, 1, tcCase.name)
			require.Equal(t, []byte(tcCase.want), cb.Items[0].Payload, tcCase.name)
			_, err = tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: cb.Items[0].ItemIDHash,
				LeaseToken: cb.Items[0].LeaseToken,
				LeaseTTLMS: 10_000,
				ClientID:   "post-move-worker",
			})
			require.NoError(t, err, tcCase.name)
			require.NoError(t, tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash: cb.Items[0].ItemIDHash,
				LeaseToken: cb.Items[0].LeaseToken,
				ClientID:   "post-move-worker",
			}), tcCase.name)
		}

		// 5) Raw stale RPC to old owner G1 must return *PartitionMovedError
		// pointing at G2 (with exact OwnerGroupID, OwnershipEpoch, and PrimaryAddr).
		g1PriAddr := tc.addrs[finalTbl.Shards[g1].Primary]
		g2PriAddr := tc.addrs[finalTbl.Shards[g2].Primary]
		staleHdr := ClientHeader{
			ShardID:        g1,
			Epoch:          finalTbl.Shards[g1].Epoch,
			TableVersion:   preTbl.Version,
			PartitionID:    p1,
			OwnershipEpoch: 1,
		}
		rawGetReq, err := EncodeQueueGetItemReq(QueueGetItemReq{
			Header: staleHdr,
			Req:    stqueue.GetItemReq{ItemIDHash: p1Keep.ItemIDHash, GroupScope: scope1},
		})
		require.NoError(t, err)
		_, rawGetRespBytes, err := tc.clientTr.Call(ctx, g1PriAddr, MsgQueueGetItem, rawGetReq)
		require.NoError(t, err)
		rawGetResp, err := DecodeQueueGetItemResp(rawGetRespBytes)
		require.NoError(t, err)
		var movedErr *PartitionMovedError
		require.ErrorAs(t, DecodeWireError(rawGetResp.Err), &movedErr, "stale GetItem to old owner must return PartitionMovedError")
		require.Equal(t, p1, movedErr.PartitionID)
		require.Equal(t, g2, movedErr.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(2), movedErr.OwnershipEpoch)
		require.Equal(t, g2PriAddr, movedErr.PrimaryAddr)

		rawEnqReq, err := EncodeQueueEnqueueReq(QueueEnqueueReq{
			Header: staleHdr,
			Req: stqueue.EnqueueReq{
				Pointer: ptr1,
				ItemID:  []byte("stale-raw-enq"),
				GroupID: grpP1,
				AtMS:    nowMS,
				Payload: []byte("stale-raw"),
			},
		})
		require.NoError(t, err)
		_, rawEnqRespBytes, err := tc.clientTr.Call(ctx, g1PriAddr, MsgQueueEnqueue, rawEnqReq)
		require.NoError(t, err)
		rawEnqResp, err := DecodeQueueEnqueueResp(rawEnqRespBytes)
		require.NoError(t, err)
		movedErr = nil
		require.ErrorAs(t, DecodeWireError(rawEnqResp.Err), &movedErr, "stale Enqueue to old owner must return PartitionMovedError")
		require.Equal(t, p1, movedErr.PartitionID)
		require.Equal(t, g2, movedErr.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(2), movedErr.OwnershipEpoch)
		require.Equal(t, g2PriAddr, movedErr.PrimaryAddr)

		// 6) Stale-table Client hitting old owner G1 receives PartitionMovedError,
		// refreshes its cached Table automatically, and succeeds on G2!
		staleGot, err := staleClient.QueueGetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: p1Keep.ItemIDHash,
			GroupScope: scope1,
		})
		require.NoError(t, err)
		require.Equal(t, []byte("probe-p1-keep-payload"), staleGot.Payload)
		require.GreaterOrEqual(t, staleClient.Table().Version, finalTbl.Version)

		staleEnq, err := staleClient.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr1,
			ItemID:  []byte("stale-client-auto-redirect"),
			GroupID: grpP1,
			AtMS:    nowMS,
			Payload: []byte("auto-redirect-payload"),
		})
		require.NoError(t, err)
		staleGot2, err := staleClient.QueueGetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: staleEnq.ItemIDHash,
			GroupScope: scope1,
		})
		require.NoError(t, err)
		require.Equal(t, []byte("auto-redirect-payload"), staleGot2.Payload)
	})

	t.Run("3PartMove_RetainedSourcePart_And_2PartDest", func(t *testing.T) {
		tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
			numNodes:       3,
			numQueueShards: 2,
			queuePartCount: 3,
			rf:             3,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		preTbl := tc.coord.Table()
		require.Len(t, preTbl.QueueShardIDs, 2)
		var srcGroup, dstGroup uint32
		var p1, p2, p3 partition.PartitionID
		for _, sid := range preTbl.QueueShardIDs {
			parts := preTbl.PartitionsForGroup(sid)
			if len(parts) == 2 {
				srcGroup = sid
				p1, p3 = parts[0].PartitionID, parts[1].PartitionID
			} else if len(parts) == 1 {
				dstGroup = sid
				p2 = parts[0].PartitionID
			}
		}
		require.NotZero(t, srcGroup)
		require.NotZero(t, dstGroup)

		health := NewControllerPartitionHealth(tc.ctrl)
		queueTCPWaitUntil(t, 10*time.Second, "both 3-part Queue groups healthy", func() bool {
			tNow := tc.coord.Table()
			return health.IsGroupHealthyTarget(tNow, srcGroup) && health.IsGroupHealthyTarget(tNow, dstGroup)
		})

		scope1 := findQueueScopeForPartition(t, preTbl, p1, 0x9101)
		scope2 := findQueueScopeForPartition(t, preTbl, p2, 0x9202)
		scope3 := findQueueScopeForPartition(t, preTbl, p3, 0x9303)
		ptr1 := makeQueuePointerForGroup(scope1, 1, 1)
		ptr2 := makeQueuePointerForGroup(scope2, 1, 1)
		ptr3 := makeQueuePointerForGroup(scope3, 1, 1)
		grpP1Cancel := makeQueueV2Scope16(0x9401, 1)
		grpP2Keep := makeQueueV2Scope16(0x9402, 1)
		grpP3Keep := makeQueueV2Scope16(0x9403, 1)

		nowMS := tc.clk.NowMS()

		// Seed items across P1, P2, and P3 before moving P1 from srcGroup -> dstGroup.
		p1Keys := make([]stqueue.ItemKey, 4)
		for i := range 4 {
			enq, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr1,
				ItemID:  fmt.Appendf(nil, "3p-p1-item-%d", i),
				GroupID: grpP1Cancel,
				AtMS:    nowMS + int64(i),
				Payload: fmt.Appendf(nil, "3p-p1-payload-%d", i),
			})
			require.NoError(t, err)
			p1Keys[i] = enq.ItemIDHash
		}
		p2Item, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte("3p-p2-item"),
			GroupID: grpP2Keep,
			AtMS:    nowMS,
			Payload: []byte("3p-p2-payload"),
		})
		require.NoError(t, err)
		p3Item, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr3,
			ItemID:  []byte("3p-p3-item"),
			GroupID: grpP3Keep,
			AtMS:    nowMS,
			Payload: []byte("3p-p3-payload"),
		})
		require.NoError(t, err)

		// Move P1 to dstGroup so srcGroup retains P3 and dstGroup holds P1 + P2.
		finalTbl := moveQueuePartitionOverTCP(t, ctx, tc, p1, dstGroup)
		require.Len(t, finalTbl.PartitionsForGroup(srcGroup), 1)
		require.Equal(t, p3, finalTbl.PartitionsForGroup(srcGroup)[0].PartitionID)
		require.Len(t, finalTbl.PartitionsForGroup(dstGroup), 2)

		_, err = tc.client.RefreshTable(ctx)
		require.NoError(t, err)

		// Verify P1 (moved to dstGroup), P2 (native on dstGroup), and P3 (retained on srcGroup)
		// all work cleanly through tc.client with and without GroupScope.
		for _, tcItem := range []struct {
			name  string
			key   stqueue.ItemKey
			scope [16]byte
			want  string
		}{
			{"P1-moved", p1Keys[0], scope1, "3p-p1-payload-0"},
			{"P2-dst", p2Item.ItemIDHash, scope2, "3p-p2-payload"},
			{"P3-retained", p3Item.ItemIDHash, scope3, "3p-p3-payload"},
		} {
			gotScoped, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
				ItemIDHash: tcItem.key,
				GroupScope: tcItem.scope,
			})
			require.NoError(t, err, tcItem.name)
			require.Equal(t, []byte(tcItem.want), gotScoped.Payload, tcItem.name)

			gotScatter, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
				ItemIDHash: tcItem.key,
			})
			require.NoError(t, err, tcItem.name)
			require.Equal(t, []byte(tcItem.want), gotScatter.Payload, tcItem.name)
		}

		// Enqueue a single batch spanning ALL 3 partitions (P1 + P2 on dstGroup, P3 on srcGroup),
		// then claim and ack each via tc.client!
		ptr1New := makeQueuePointerForGroup(scope1, 5, 1)
		ptr2New := makeQueuePointerForGroup(scope2, 5, 1)
		ptr3New := makeQueuePointerForGroup(scope3, 5, 1)
		mixRes, err := tc.client.QueueEnqueueBatch(ctx, []stqueue.EnqueueReq{
			{Pointer: ptr1New, ItemID: []byte("mix-p1"), GroupID: makeQueueV2Scope16(0x9501, 1), AtMS: nowMS, Payload: []byte("mix-p1-val")},
			{Pointer: ptr2New, ItemID: []byte("mix-p2"), GroupID: makeQueueV2Scope16(0x9502, 1), AtMS: nowMS, Payload: []byte("mix-p2-val")},
			{Pointer: ptr3New, ItemID: []byte("mix-p3"), GroupID: makeQueueV2Scope16(0x9503, 1), AtMS: nowMS, Payload: []byte("mix-p3-val")},
		})
		require.NoError(t, err)
		require.Len(t, mixRes, 3)
		for i, r := range mixRes {
			require.NoError(t, r.Err, "mix item %d", i)
		}
		for _, tcPtr := range []struct {
			ptr  stqueue.PointerKey
			want string
		}{
			{ptr1New, "mix-p1-val"},
			{ptr2New, "mix-p2-val"},
			{ptr3New, "mix-p3-val"},
		} {
			cb, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     tcPtr.ptr,
				MaxItems:    4,
				LeaseTTLMS:  10_000,
				Provisional: true,
				ClientID:    "3p-worker",
			})
			require.NoError(t, err)
			require.Len(t, cb.Items, 1)
			require.Equal(t, []byte(tcPtr.want), cb.Items[0].Payload)
			_, err = tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: cb.Items[0].ItemIDHash,
				LeaseToken: cb.Items[0].LeaseToken,
				LeaseTTLMS: 10_000,
				ClientID:   "3p-worker",
			})
			require.NoError(t, err)
			require.NoError(t, tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash: cb.Items[0].ItemIDHash,
				LeaseToken: cb.Items[0].LeaseToken,
				ClientID:   "3p-worker",
			}))
		}

		// CancelGroup without GroupScope cancels all 4 moved items in P1 while leaving P2 and P3 intact!
		require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID: grpP1Cancel,
		}))
		for _, k := range p1Keys {
			_, gerr := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: k})
			require.ErrorIs(t, gerr, stqueue.ErrNotFound)
		}
		stillP2, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: p2Item.ItemIDHash})
		require.NoError(t, err)
		require.Equal(t, []byte("3p-p2-payload"), stillP2.Payload)
		stillP3, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: p3Item.ItemIDHash})
		require.NoError(t, err)
		require.Equal(t, []byte("3p-p3-payload"), stillP3.Payload)
	})
}

// failOnWriteFile wraps a sys.File so any Pwrite fails once armed, triggering
// coldlog.ErrColdHalted deterministically in tests.
type failOnWriteFS struct {
	base  sys.FileStore
	armed atomic.Bool
}

func (fs *failOnWriteFS) Open(name string) (sys.File, error) {
	f, err := fs.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &failOnWriteFile{File: f, armed: &fs.armed}, nil
}

func (fs *failOnWriteFS) Remove(name string) error { return fs.base.Remove(name) }
func (fs *failOnWriteFS) Rename(oldName, newName string) error {
	return fs.base.Rename(oldName, newName)
}
func (fs *failOnWriteFS) List() ([]string, error) { return fs.base.List() }
func (fs *failOnWriteFS) SyncDir() error          { return fs.base.SyncDir() }

type failOnWriteFile struct {
	sys.File
	armed *atomic.Bool
}

func (f *failOnWriteFile) Pwrite(p []byte, off int64) (int, error) {
	if f.armed.Load() {
		return 0, errors.New("injected disk write failure")
	}
	return f.File.Pwrite(p, off)
}

type funcReplicationHook func(ctx context.Context, rec wal.Record) error

func (f funcReplicationHook) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec)
}

func (f *failOnWriteFile) Fdatasync() error {
	if f.armed.Load() {
		return errors.New("injected fdatasync failure")
	}
	return f.File.Fdatasync()
}

func TestNodeQueueV2TrackCPart2Regressions(t *testing.T) {
	t.Run("CanceledRecycledSegment_Then_LivePartitionMove", func(t *testing.T) {
		clk := newOffsetWallClock()
		tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
			numNodes:       3,
			numQueueShards: 2,
			queuePartCount: 2,
			rf:             3,
			clk:            clk,
			mutateNodeCfg: func(_ string, cfg *NodeConfig) {
				cfg.QueueColdLogSegmentBytes = 64 << 10
				cfg.QueueDirectColdLeadMS = 60_000
				cfg.QueueColdLogSealIdleAge = 1 * time.Millisecond
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		tbl := tc.coord.Table()
		srcGroup, dstGroup := tbl.QueueShardIDs[0], tbl.QueueShardIDs[1]
		srcParts := tbl.PartitionsForGroup(srcGroup)
		require.Len(t, srcParts, 1)
		partID := srcParts[0].PartitionID

		health := NewControllerPartitionHealth(tc.ctrl)
		queueTCPWaitUntil(t, 10*time.Second, "both groups healthy", func() bool {
			tNow := tc.coord.Table()
			return health.IsGroupHealthyTarget(tNow, srcGroup) && health.IsGroupHealthyTarget(tNow, dstGroup)
		})

		srcScope := findQueueScopeForPartition(t, tbl, partID, 0xA101)
		ptr := makeQueuePointerForGroup(srcScope, 1, 1)
		cancelGrp := makeQueueV2Scope16(0xA102, 1)
		keepGrp := makeQueueV2Scope16(0xA103, 1)
		nowMS := clk.NowMS()

		// Enqueue cold items in cancelGrp (filling a segment) + 1 live cold item in keepGrp.
		reqs := make([]stqueue.EnqueueReq, 0, 20)
		for i := range 20 {
			payload := bytes.Repeat([]byte{byte('a' + (i % 26))}, 4096)
			reqs = append(reqs, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "gc-cancel-%02d", i),
				GroupID: cancelGrp,
				AtMS:    nowMS + 120_000 + int64(i),
				Payload: payload,
			})
		}
		res, err := tc.client.QueueEnqueueBatch(ctx, reqs)
		require.NoError(t, err)
		for _, r := range res {
			require.NoError(t, r.Err)
		}

		// Flush spill buffers & seal segment on source replicas before canceling.
		srcPriID := tbl.Shards[srcGroup].Primary
		srcCommit := tc.nodes[srcPriID].QueueGroup(srcGroup).CommittedLSN()
		queueTCPWaitUntil(t, 5*time.Second, "source replicas apply cold items", func() bool {
			for _, nid := range tc.nodeOrder {
				qg := tc.nodes[nid].QueueGroup(srcGroup)
				if qg == nil || qg.AppliedLSN() < srcCommit {
					return false
				}
			}
			return true
		})
		for _, nid := range tc.nodeOrder {
			qg := tc.nodes[nid].QueueGroup(srcGroup)
			p := qg.partition(partID)
			require.NotNil(t, p)
			require.NoError(t, p.coldStore.FlushSpillBuffers(ctx))
			_, err := p.coldStore.FlushPendingSST(ctx)
			require.NoError(t, err)
			_, err = qg.SealIdleOlderThan(0)
			require.NoError(t, err)
		}

		// Cancel all items in cancelGrp, then enqueue one surviving live item on a fresh segment.
		require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:    cancelGrp,
			GroupScope: srcScope,
		}))
		keepEnq, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("gc-keep-item"),
			GroupID: keepGrp,
			AtMS:    nowMS + 120_000,
			Payload: []byte("gc-keep-payload"),
		})
		require.NoError(t, err)

		// Run online maintenance GC on all source replicas (recycling dead sealed segments).
		srcCommit = tc.nodes[srcPriID].QueueGroup(srcGroup).CommittedLSN()
		queueTCPWaitUntil(t, 5*time.Second, "source replicas apply cancel+keep", func() bool {
			for _, nid := range tc.nodeOrder {
				qg := tc.nodes[nid].QueueGroup(srcGroup)
				if qg == nil || qg.AppliedLSN() < srcCommit {
					return false
				}
			}
			return true
		})
		for _, nid := range tc.nodeOrder {
			qg := tc.nodes[nid].QueueGroup(srcGroup)
			_, err := qg.RunColdGC(ctx, 0)
			require.NoError(t, err)
		}

		// Live partition move must succeed even with stale/recycled coldlog refs!
		finalTbl := moveQueuePartitionOverTCP(t, ctx, tc, partID, dstGroup)
		require.Equal(t, dstGroup, finalTbl.Partitions[partID].OwnerGroupID)
		_, err = tc.client.RefreshTable(ctx)
		require.NoError(t, err)

		got, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: keepEnq.ItemIDHash,
			GroupScope: srcScope,
		})
		require.NoError(t, err)
		require.Equal(t, []byte("gc-keep-payload"), got.Payload)
	})

	t.Run("LeaderTick_NoSyncReadyHub_IncrementalDueColdPromotion", func(t *testing.T) {
		clk := newOffsetWallClock()
		tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
			numNodes:       3,
			numQueueShards: 1,
			queuePartCount: 1,
			rf:             3,
			clk:            clk,
			mutateNodeCfg: func(_ string, cfg *NodeConfig) {
				cfg.QueueDirectColdLeadMS = 60_000
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()

		tbl := tc.coord.Table()
		sid := tbl.QueueShardIDs[0]
		priID := tbl.Shards[sid].Primary
		priNode := tc.nodes[priID]
		qg := priNode.QueueGroup(sid)
		require.NotNil(t, qg)

		// Enqueue 1,000 far-future items across 1,000 distinct queues.
		nowMS := clk.NowMS()
		coldAtMS := nowMS + 120_000
		const numQueues = 1000
		for base := 0; base < numQueues; base += 100 {
			batch := make([]stqueue.EnqueueReq, 100)
			for j := range 100 {
				idx := base + j
				sc := makeQueueV2Scope16(0xB100, uint64(idx+1))
				batch[j] = stqueue.EnqueueReq{
					Pointer: makeQueuePointerForGroup(sc, 1, uint64(idx+1)),
					ItemID:  fmt.Appendf(nil, "many-q-%04d", idx),
					GroupID: makeQueueV2Scope16(0xB200, uint64(idx+1)),
					AtMS:    coldAtMS,
					Payload: []byte("cold-due"),
				}
			}
			res, err := tc.client.QueueEnqueueBatch(ctx, batch)
			require.NoError(t, err)
			for _, r := range res {
				require.NoError(t, r.Err)
			}
		}

		// Wait for primary apply to settle and flush pending coldstore SST so
		// eligibility keys live in 0x79.
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		_, err := qg.FlushColdPendingSST(ctx)
		require.NoError(t, err)

		ms := priNode.mountedShardFast(sid)
		require.NotNil(t, ms)

		syncBefore := qg.SyncReadyHubCalls()
		for range 10 {
			priNode.runQueueGroupLeaderTick(ctx, ms)
		}
		require.Equal(t, syncBefore, qg.SyncReadyHubCalls(),
			"50ms leader tick must never call full SyncReadyHub")

		// Advance clock past coldAtMS: leader tick must promote due cold items
		// incrementally without calling SyncReadyHub.
		clk.AdvanceWall(125 * time.Second)
		priNode.runQueueGroupLeaderTick(ctx, ms)
		require.Equal(t, syncBefore, qg.SyncReadyHubCalls(),
			"due-cold promotion in leader tick must not call full SyncReadyHub")

		cw, err := tc.client.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
			OwnerID:    makeQueueV2Scope16(0xB300, 1),
			Seq:        1,
			ClientID:   "promo-worker",
			MaxItems:   16,
			LeaseTTLMS: 10_000,
			MaxWait:    500 * time.Millisecond,
		})
		require.NoError(t, err)
		require.NotEmpty(t, cw.Items, "promoted cold items must be claimable via QueueClaimWork")
	})

	t.Run("ConcurrentEnqueuesPipelineCommit", func(t *testing.T) {
		clk := sys.NewRealClock()
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(777)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()

		openFS, removeFS := newSimColdLogFSFactory(991)
		qg, err := OpenQueueGroup(QueueGroupConfig{
			GroupID:          1,
			NodeID:           "n1",
			Clock:            clk,
			WAL:              w,
			MemDB:            mp.DBForGroup(1),
			StartFenced:      false,
			InitialRole:      queuev2.RolePrimary,
			CommitTracking:   true,
			DeferEngineApply: false,
			ColdLogFSFactory: openFS,
			ColdLogRemoveFS:  removeFS,
		})
		require.NoError(t, err)
		defer func() { _ = qg.Close() }()

		// Install a replication hook that simulates a 5ms quorum commit RTT
		// (coalescing concurrent in-flight LSNs every 5ms, like a real WAL/RTT).
		var (
			hookMu      sync.Mutex
			batchGate   chan struct{}
			batchMaxLSN uint64
		)
		qg.SetReplicationHook(funcReplicationHook(func(ctx context.Context, rec wal.Record) error {
			hookMu.Lock()
			if rec.LSN > batchMaxLSN {
				batchMaxLSN = rec.LSN
			}
			ch := batchGate
			if ch == nil {
				ch = make(chan struct{})
				batchGate = ch
				go func(done chan struct{}) {
					time.Sleep(5 * time.Millisecond)
					hookMu.Lock()
					commitLSN := batchMaxLSN
					if batchGate == done {
						batchGate = nil
					}
					hookMu.Unlock()
					qg.rt.AdvanceCommit(commitLSN)
					close(done)
				}(ch)
			}
			hookMu.Unlock()
			select {
			case <-ch:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}))

		partID := defaultQueuePartitionIDForGroup(1)
		epoch := partition.OwnershipEpoch(1)
		qg.recordCPKnownEpoch(partID, epoch)
		qg.recordCPActivatedEpoch(partID, epoch)
		_, err = qg.ensurePartition(context.Background(), partID, epoch, true, epoch)
		require.NoError(t, err)

		const workers = 16
		var wg sync.WaitGroup
		errs := make([]error, workers)
		ptr := makeQueuePointerForGroup(makeQueueV2Scope16(0xC100, 1), 1, 1)
		nowMS := clk.NowMS()

		start := time.Now()
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, errs[idx] = qg.Enqueue(context.Background(), partID, epoch, stqueue.EnqueueReq{
					Pointer: ptr,
					ItemID:  fmt.Appendf(nil, "pipe-item-%02d", idx),
					GroupID: makeQueueV2Scope16(0xC101, uint64(idx+1)),
					AtMS:    nowMS,
					Payload: []byte("pipelined"),
				})
			}(i)
		}
		wg.Wait()
		elapsed := time.Since(start)
		for i, e := range errs {
			require.NoError(t, e, "worker %d", i)
		}
		// Serialized execution would take >= 16 * 5ms = 80ms; pipelined staging
		// releases part.stageMu before rt.Finish so all 16 share ~1-2 batches.
		require.Less(t, elapsed, 50*time.Millisecond,
			"16 concurrent enqueues with 5ms commit delay must pipeline (elapsed=%v)", elapsed)
	})

	t.Run("GoMemLimit_NoDoubleCountQueueV2Arena", func(t *testing.T) {
		const sixteenGiB = int64(16) << 30
		legacyPlan, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes: sixteenGiB,
			QueueReplicas:  4,
			KVCacheBytes:   2 << 30,
			QueueV2:        false,
		})
		require.NoError(t, err)

		v2Plan, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes: sixteenGiB,
			QueueReplicas:  4,
			KVCacheBytes:   2 << 30,
			QueueV2:        true,
		})
		require.NoError(t, err)

		require.Greater(t, v2Plan.NodeQueueArenaBudgetBytes, int64(0))
		require.Zero(t, v2Plan.NodeQueueFinalizeBudgetBytes, "Queue v2 has no off-heap finalize mmap pool")
		require.Less(t, v2Plan.OffHeapReservedBytes, legacyPlan.OffHeapReservedBytes,
			"Queue v2 must not count Go-heap Arena in OffHeapReservedBytes")
		require.Greater(t, v2Plan.RecommendedGoMemLimit, legacyPlan.RecommendedGoMemLimit,
			"Queue v2 GOMEMLIMIT must not be double-penalized by subtracting the Go-heap Arena")

		// Verify mounted Node.memoryPools does not add QueueArenaBudget to off-heap capacity.
		tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
			numNodes:       1,
			numQueueShards: 1,
			queuePartCount: 1,
			rf:             1,
		})
		n := tc.nodes[tc.nodeOrder[0]]
		pools := n.memoryPools(v2Plan)
		require.True(t, pools.mounted)
		require.Less(t, pools.capacity, v2Plan.NodeQueueArenaBudgetBytes,
			"mounted Queue v2 Node.memoryPools must not include Go-heap QueueArenaBudget in off-heap capacity")
	})

	t.Run("OnlineGC_Debug_Latency_AutoChunk_And_Defaults", func(t *testing.T) {
		clk := newOffsetWallClock()
		tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
			numNodes:       3,
			numQueueShards: 1,
			queuePartCount: 1,
			rf:             3,
			clk:            clk,
			mutateNodeCfg: func(_ string, cfg *NodeConfig) {
				cfg.QueueColdLogSegmentBytes = 64 << 10
				cfg.QueueDirectColdLeadMS = 60_000
				cfg.QueueColdLogSealIdleAge = 1 * time.Millisecond
				// Leave NodeQueueArenaBudgetBytes == 0 and QueueArenaMaxBytes == 0 to verify bounded default!
				cfg.NodeQueueArenaBudgetBytes = 0
				cfg.QueueArenaMaxBytes = 0
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		tbl := tc.coord.Table()
		sid := tbl.QueueShardIDs[0]
		priID := tbl.Shards[sid].Primary
		priNode := tc.nodes[priID]

		// Verify bounded default ElasticArenaBudget and shared node-wide IOPool.
		ab := priNode.QueueArenaBudget()
		require.NotNil(t, ab)
		require.Equal(t, DefaultQueueV2NodeArenaBudgetBytes, ab.Stats().TotalBytes)
		require.NotNil(t, priNode.QueueColdIOPool())

		// Verify large >512 KiB QueueEnqueueBatch auto-chunks and succeeds cleanly.
		sc := makeQueueV2Scope16(0xD100, 1)
		ptr := makeQueuePointerForGroup(sc, 1, 1)
		nowMS := clk.NowMS()
		largeBatch := make([]stqueue.EnqueueReq, 24)
		for i := range largeBatch {
			largeBatch[i] = stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "chunk-item-%02d", i),
				GroupID: makeQueueV2Scope16(0xD101, 1),
				AtMS:    nowMS,
				Payload: bytes.Repeat([]byte{'x'}, 32<<10), // 24 * 32 KiB = 768 KiB > 512 KiB chunk limit
			}
		}
		batchRes, err := tc.client.QueueEnqueueBatch(ctx, largeBatch)
		require.NoError(t, err)
		require.Len(t, batchRes, 24)
		for i, r := range batchRes {
			require.NoError(t, r.Err, "chunked item %d", i)
		}

		// Claim + Confirm + Ack one item so QueueLatency records real samples.
		cb, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    1,
			LeaseTTLMS:  10_000,
			Provisional: true,
			ClientID:    "lat-worker",
		})
		require.NoError(t, err)
		require.Len(t, cb.Items, 1)
		_, err = tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: cb.Items[0].ItemIDHash,
			LeaseToken: cb.Items[0].LeaseToken,
			LeaseTTLMS: 10_000,
			ClientID:   "lat-worker",
		})
		require.NoError(t, err)
		require.NoError(t, tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: cb.Items[0].ItemIDHash,
			LeaseToken: cb.Items[0].LeaseToken,
			ClientID:   "lat-worker",
		}))

		// Verify ShardDebug populates live QueueV2 stats and QueueLatency returns non-nil.
		sd, ok := priNode.ShardDebug(sid)
		require.True(t, ok)
		require.NotNil(t, sd.QueueV2)
		require.Positive(t, sd.QueueV2.ArenaLiveBytes)
		lat := priNode.QueueLatency()
		require.NotNil(t, lat)
		require.Greater(t, lat.WindowSeconds, 0.0)

		// Enqueue far-future cold items, flush & seal, cancel them, then run
		// runQueueGroupMaintTick on ALL replicas (primary + followers) and
		// verify online GC recycles dead segments on every replica!
		coldGrp := makeQueueV2Scope16(0xD200, 1)
		coldPtr := makeQueuePointerForGroup(sc, 2, 1)
		coldReqs := make([]stqueue.EnqueueReq, 20)
		for i := range coldReqs {
			coldReqs[i] = stqueue.EnqueueReq{
				Pointer: coldPtr,
				ItemID:  fmt.Appendf(nil, "maint-gc-%02d", i),
				GroupID: coldGrp,
				AtMS:    nowMS + 120_000 + int64(i),
				Payload: bytes.Repeat([]byte{'z'}, 4096),
			}
		}
		cRes, err := tc.client.QueueEnqueueBatch(ctx, coldReqs)
		require.NoError(t, err)
		for _, r := range cRes {
			require.NoError(t, r.Err)
		}
		partID := tbl.PartitionsForGroup(sid)[0].PartitionID
		commitLSN := priNode.QueueGroup(sid).CommittedLSN()
		queueTCPWaitUntil(t, 5*time.Second, "all replicas apply cold batch", func() bool {
			for _, nid := range tc.nodeOrder {
				qg := tc.nodes[nid].QueueGroup(sid)
				if qg == nil || qg.AppliedLSN() < commitLSN {
					return false
				}
			}
			return true
		})
		for _, nid := range tc.nodeOrder {
			qg := tc.nodes[nid].QueueGroup(sid)
			p := qg.partition(partID)
			require.NoError(t, p.coldStore.FlushSpillBuffers(ctx))
			_, err := p.coldStore.FlushPendingSST(ctx)
			require.NoError(t, err)
			_, err = qg.SealIdleOlderThan(0)
			require.NoError(t, err)
		}
		require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:    coldGrp,
			GroupScope: sc,
		}))
		commitLSN = priNode.QueueGroup(sid).CommittedLSN()
		queueTCPWaitUntil(t, 5*time.Second, "all replicas apply cold cancel", func() bool {
			for _, nid := range tc.nodeOrder {
				qg := tc.nodes[nid].QueueGroup(sid)
				if qg == nil || qg.AppliedLSN() < commitLSN {
					return false
				}
			}
			return true
		})
		for _, nid := range tc.nodeOrder {
			nd := tc.nodes[nid]
			ms := nd.mountedShardFast(sid)
			nd.runQueueGroupMaintTick(ctx, ms)
			vm := nd.QueueGroup(sid).V2MetricsSnapshot()
			require.Greater(t, vm.ColdLogRecycledTotal, uint64(0),
				"replica %s maint tick must recycle dead coldlog segments", nid)
		}
	})

	t.Run("ColdLogHalted_MarksUnhealthyOnReadAndClaim", func(t *testing.T) {
		clk := sys.NewRealClock()
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(888)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()

		failFS := &failOnWriteFS{base: sim.NewSimFS(sim.NewRand(889))}
		qg, err := OpenQueueGroup(QueueGroupConfig{
			GroupID:                   1,
			NodeID:                    "n1",
			Clock:                     clk,
			WAL:                       w,
			MemDB:                     mp.DBForGroup(1),
			StartFenced:               false,
			InitialRole:               queuev2.RolePrimary,
			CommitTracking:            false,
			DeferEngineApply:          false,
			ColdLogSegmentSize:        64 << 10,
			ColdStoreDirectColdLeadMS: 60_000,
			DirectColdLeadMS:          60_000,
			ColdLogFSFactory: func(partition.PartitionID) (sys.FileStore, error) {
				return failFS, nil
			},
			ColdLogRemoveFS: func(partition.PartitionID) error { return nil },
		})
		require.NoError(t, err)
		defer func() { _ = qg.Close() }()

		partID := defaultQueuePartitionIDForGroup(1)
		require.GreaterOrEqual(t, uint64(partID), DefaultQueuePartitionIDBase)
		epoch := partition.OwnershipEpoch(1)
		qg.recordCPKnownEpoch(partID, epoch)
		qg.recordCPActivatedEpoch(partID, epoch)
		_, err = qg.ensurePartition(context.Background(), partID, epoch, true, epoch)
		require.NoError(t, err)

		ptr := makeQueuePointerForGroup(makeQueueV2Scope16(0xE100, 1), 1, 1)
		nowMS := clk.NowMS()
		enq, err := qg.Enqueue(context.Background(), partID, epoch, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("halt-cold-item"),
			GroupID: makeQueueV2Scope16(0xE101, 1),
			AtMS:    nowMS + 120_000,
			Payload: bytes.Repeat([]byte{'h'}, 4096),
		})
		require.NoError(t, err)
		p := qg.partition(partID)
		require.NoError(t, p.coldStore.FlushSpillBuffers(context.Background()))

		// Arm disk write failures and trigger SealAll so coldlog latches ErrColdHalted.
		failFS.armed.Store(true)
		_, sealErr := p.coldLog.SealAll()
		require.ErrorIs(t, sealErr, coldlog.ErrColdHalted)
		require.ErrorIs(t, p.coldLog.HaltedErr(), coldlog.ErrColdHalted)

		// Now issue a primary read (GetItem) hitting coldlog -> must latch
		// rt.SetHealthError and mark qg.ColdHalted() == true!
		_, getErr := qg.GetItem(context.Background(), partID, epoch, enq.ItemKey)
		require.Error(t, getErr)
		require.ErrorIs(t, qg.UnhealthyError(), coldlog.ErrColdHalted)
		require.True(t, qg.ColdHalted())
		require.NotEmpty(t, qg.ColdHaltErr())
	})
}

func TestNodeQueueV2AdversarialFixRegressions(t *testing.T) {
	t.Run("ConcurrentRunColdGC_And_ReadPartitionSnapshotChunk", func(t *testing.T) {
		ctx := context.Background()
		clk := newOffsetWallClock()
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(1901)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		openFS, removeFS := newSimColdLogFSFactory(1902)

		qg, err := OpenQueueGroup(QueueGroupConfig{
			GroupID:              1,
			NodeID:               "gc-snap-n1",
			WAL:                  w,
			MemDB:                mp.DBForGroup(1),
			Clock:                clk,
			InitialRole:          queuev2.RolePrimary,
			CommitTracking:       false,
			DeferEngineApply:     false,
			ColdLogFSFactory:     openFS,
			ColdLogRemoveFS:      removeFS,
			ColdLogSegmentSize:   64 << 10,
			ColdLogFlushBytes:    4 << 10,
			DirectColdLeadMS:     60_000,
			ColdLogDisableAdvise: true,
		})
		require.NoError(t, err)
		defer func() { _ = qg.Close() }()

		partID := defaultQueuePartitionIDForGroup(1)
		epoch := partition.OwnershipEpoch(1)
		qg.recordCPKnownEpoch(partID, epoch)
		qg.recordCPActivatedEpoch(partID, epoch)
		_, err = qg.ensurePartition(ctx, partID, epoch, true, epoch)
		require.NoError(t, err)

		nowMS := clk.NowMS()
		ptr := makeQueuePointerForGroup(makeQueueV2Scope16(0x9A01, 1), 1, 1)
		cancelGrp := makeQueueV2Scope16(0x9A02, 1)
		keepGrp := makeQueueV2Scope16(0x9A03, 1)

		// Create several sparse sealed segments: 10 canceled items + 1 live item each.
		liveKeys := make([]stqueue.ItemKey, 0, 8)
		for seg := range 8 {
			for i := range 10 {
				_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
					Pointer: ptr,
					ItemID:  fmt.Appendf(nil, "gc-dead-%d-%d", seg, i),
					GroupID: cancelGrp,
					AtMS:    nowMS + 300_000 + int64(seg*100+i),
					Payload: bytes.Repeat([]byte{'d'}, 4096),
				})
				require.NoError(t, err)
			}
			keep, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "gc-live-%d", seg),
				GroupID: keepGrp,
				AtMS:    nowMS + 300_000 + int64(seg*100+50),
				Payload: bytes.Repeat([]byte{'L'}, 2048),
			})
			require.NoError(t, err)
			liveKeys = append(liveKeys, keep.ItemKey)
			_, err = qg.SealIdleOlderThan(0)
			require.NoError(t, err)
		}
		require.NoError(t, qg.CancelGroup(ctx, partID, epoch, stqueue.CancelGroupReq{
			GroupID: cancelGrp,
		}))
		_, err = qg.FlushColdPendingSST(ctx)
		require.NoError(t, err)

		// Race RunColdGC against ReadPartitionSnapshotChunk concurrently under lockrank+race.
		var wg sync.WaitGroup
		errCh := make(chan error, 32)
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 12 {
				if _, gerr := qg.RunColdGC(ctx, 0); gerr != nil {
					errCh <- gerr
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range 12 {
				resp, serr := qg.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
					PartitionID:    partID,
					OwnershipEpoch: epoch,
					MaxBytes:       4 << 20,
				})
				if serr != nil {
					errCh <- serr
					return
				}
				if resp.SnapID != 0 {
					qg.ClosePartitionSnapshotSession(resp.SnapID)
				}
			}
		}()
		wg.Wait()
		close(errCh)
		for rerr := range errCh {
			require.NoError(t, rerr)
		}

		// Every live cold item must still be readable with intact payload.
		for _, k := range liveKeys {
			got, gerr := qg.GetItem(ctx, partID, epoch, k)
			require.NoError(t, gerr)
			require.Equal(t, bytes.Repeat([]byte{'L'}, 2048), got.Payload)
		}
	})

	t.Run("PromoteDueColdPointers_PaginationPast256_And_QIDCacheDrain", func(t *testing.T) {
		ctx := context.Background()
		clk := newOffsetWallClock()
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(1903)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		openFS, removeFS := newSimColdLogFSFactory(1904)

		qg, err := OpenQueueGroup(QueueGroupConfig{
			GroupID:              1,
			NodeID:               "paginate-n1",
			WAL:                  w,
			MemDB:                mp.DBForGroup(1),
			Clock:                clk,
			InitialRole:          queuev2.RolePrimary,
			CommitTracking:       false,
			DeferEngineApply:     false,
			ColdLogFSFactory:     openFS,
			ColdLogRemoveFS:      removeFS,
			DirectColdLeadMS:     60_000,
			ColdLogDisableAdvise: true,
		})
		require.NoError(t, err)
		defer func() { _ = qg.Close() }()

		partID := defaultQueuePartitionIDForGroup(1)
		epoch := partition.OwnershipEpoch(1)
		qg.recordCPKnownEpoch(partID, epoch)
		qg.recordCPActivatedEpoch(partID, epoch)
		_, err = qg.ensurePartition(ctx, partID, epoch, true, epoch)
		require.NoError(t, err)

		nowMS := clk.NowMS()
		pausedScope := makeQueueV2Scope16(0x9B01, 1)
		activeScope := makeQueueV2Scope16(0x9B02, 1)
		require.NoError(t, qg.PauseScope(ctx, partID, epoch, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL4,
			ScopeID: pausedScope,
			Version: 1,
		}))

		// 260 paused far-future cold pointers with earlier AtMS, plus 20 active
		// far-future cold pointers with later AtMS (past the 256-entry batch cap).
		const (
			pausedPtrs = 260
			activePtrs = 20
		)
		for i := range pausedPtrs {
			ptr := makeQueuePointerForGroup(pausedScope, uint64(i+1), uint64(i+1))
			_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "paused-cold-%03d", i),
				GroupID: makeQueueV2Scope16(0x9B10, uint64(i+1)),
				AtMS:    nowMS + 100_000 + int64(i),
				Payload: []byte("paused-payload"),
			})
			require.NoError(t, err)
		}
		activeKeys := make(map[stqueue.ItemKey]struct{}, activePtrs)
		for i := range activePtrs {
			ptr := makeQueuePointerForGroup(activeScope, uint64(i+1), uint64(1000+i))
			enq, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "active-cold-%03d", i),
				GroupID: makeQueueV2Scope16(0x9B20, uint64(i+1)),
				AtMS:    nowMS + 110_000 + int64(i),
				Payload: []byte("active-payload"),
			})
			require.NoError(t, err)
			activeKeys[enq.ItemKey] = struct{}{}
		}
		_, err = qg.FlushColdPendingSST(ctx)
		require.NoError(t, err)

		// Advance clock past all 280 deadlines and run 2 incremental promotion ticks.
		clk.AdvanceWall(120 * time.Second)
		p1, err := qg.PromoteDueColdPointers(ctx, clk.NowMS())
		require.NoError(t, err)
		p2, err := qg.PromoteDueColdPointers(ctx, clk.NowMS())
		require.NoError(t, err)
		require.GreaterOrEqual(t, p1+p2, activePtrs,
			"paginated PromoteDueColdPointers must advance past 256 paused pointers and promote active pointers #261..280")

		// Drain all 20 active cold items via ClaimWork + AckLease.
		drainedActive := 0
		for drainedActive < activePtrs {
			cw, err := qg.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
				ClientID:   "paginate-worker",
				MaxItems:   10,
				LeaseTTLMS: 10_000,
			})
			require.NoError(t, err)
			require.NotEmpty(t, cw.Items, "active pointers beyond 256 must be claimable")
			for _, it := range cw.Items {
				_, ok := activeKeys[it.ItemIDHash]
				require.True(t, ok)
				_, err = qg.AckLeaseWire(ctx, partID, epoch, it.ItemIDHash, it.LeaseToken, "paginate-worker", 0)
				require.NoError(t, err)
				drainedActive++
			}
		}

		// Cancel paused scope items so all pointers become empty -> qidToPtr cache must shrink to 0.
		for i := range pausedPtrs {
			ptr := makeQueuePointerForGroup(pausedScope, uint64(i+1), uint64(i+1))
			require.NoError(t, qg.CancelPointer(ctx, partID, epoch, ptr))
		}
		require.Equal(t, 0, qg.QueueIDPointerCacheLen(),
			"qidToPtr/ptrToQID cache must return to 0 after all pointers drain")
	})

	t.Run("SameShardMultiPart_ScatterGatherHintMiss_And_CrossPartLeaseReject", func(t *testing.T) {
		clk := newOffsetWallClock()
		tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
			numNodes:       3,
			numQueueShards: 1,
			queuePartCount: 2,
			rf:             3,
			clk:            clk,
		})
		ctx := context.Background()
		tbl := tc.coord.Table()
		require.Len(t, tbl.QueueShardIDs, 1)
		sid := tbl.QueueShardIDs[0]

		var partIDs []partition.PartitionID
		for _, pr := range tbl.Partitions {
			if pr.Kind == ShardKindQueue && pr.OwnerGroupID == sid {
				partIDs = append(partIDs, pr.PartitionID)
			}
		}
		require.Len(t, partIDs, 2)
		p1, p2 := partIDs[0], partIDs[1]

		findScopeForPart := func(want partition.PartitionID, seed uint64) [16]byte {
			for i := uint64(1); i < 100_000; i++ {
				sc := makeQueueV2Scope16(seed, i)
				if pr, _, ok := tbl.RouteQueueGroupPartition(sc); ok && pr.PartitionID == want {
					return sc
				}
			}
			t.Fatalf("no scope routed to partition %d", want)
			return [16]byte{}
		}
		scopeP1 := findScopeForPart(p1, 0x9C10)
		scopeP2 := findScopeForPart(p2, 0x9C20)
		ptrP1 := makeQueuePointerForGroup(scopeP1, 1, 1)
		ptrP2 := makeQueuePointerForGroup(scopeP2, 2, 2)
		nowMS := clk.NowMS()

		// Enqueue item on P2.
		enqP2, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrP2,
			ItemID:  []byte("sibling-p2-item"),
			GroupID: makeQueueV2Scope16(0x9C21, 1),
			AtMS:    nowMS + 10_000,
			Payload: []byte("payload-on-p2"),
		})
		require.NoError(t, err)

		// Probe GetItem, InspectItem, and MutateItemByID passing a hint pointing
		// to P1 on the SAME shard S1 -> scatterGatherQueue must still scan S1 with
		// PartitionID=0 and find the item on P2.
		got, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: enqP2.ItemIDHash,
			Pointer:    &ptrP1,
			GroupScope: scopeP1,
		})
		require.NoError(t, err)
		require.Equal(t, []byte("payload-on-p2"), got.Payload)

		insp, err := tc.client.QueueInspectItem(ctx, stqueue.InspectItemReq{
			ItemIDHash: enqP2.ItemIDHash,
			Pointer:    &ptrP1,
			GroupScope: scopeP1,
		})
		require.NoError(t, err)
		require.Equal(t, enqP2.ItemIDHash, insp.Item.ItemIDHash)

		newAt := nowMS + 20_000
		require.NoError(t, tc.client.QueueMutateItemByID(ctx, stqueue.MutateItemByIDReq{
			ItemIDHash: enqP2.ItemIDHash,
			Pointer:    &ptrP1,
			GroupScope: scopeP1,
			HasAtMS:    true,
			NewAtMS:    newAt,
		}))
		gotAfter, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: enqP2.ItemIDHash,
			Pointer:    &ptrP2,
		})
		require.NoError(t, err)
		require.Equal(t, newAt, gotAfter.AtMS)

		// Enqueue + Claim + Confirm an item on P1, then verify Requeue(NewPointer=P2)
		// and CommitLease(Next=P2) on the same shard are rejected with ErrInvalidArg.
		enqP1, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrP1,
			ItemID:  []byte("lease-p1-item"),
			GroupID: makeQueueV2Scope16(0x9C11, 1),
			AtMS:    nowMS,
			Payload: []byte("payload-on-p1"),
		})
		require.NoError(t, err)

		claimed, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:    ptrP1,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "cross-part-worker",
		})
		require.NoError(t, err)
		require.Len(t, claimed.Items, 1)
		tok := claimed.Items[0].LeaseToken

		_, err = tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: enqP1.ItemIDHash,
			LeaseToken: tok,
			LeaseTTLMS: 10_000,
			ClientID:   "cross-part-worker",
		})
		require.NoError(t, err)

		err = tc.client.QueueRequeue(ctx, stqueue.RequeueReq{
			ItemIDHash: enqP1.ItemIDHash,
			LeaseToken: tok,
			NewAtMS:    nowMS + 1000,
			NewPointer: &ptrP2,
		})
		require.ErrorIs(t, err, stqueue.ErrInvalidArg)

		_, err = tc.client.QueueCommitLease(ctx, stqueue.CommitLeaseReq{
			Ack: stqueue.AckLeaseReq{
				ItemIDHash: enqP1.ItemIDHash,
				LeaseToken: tok,
			},
			Next: []stqueue.EnqueueReq{
				{
					Pointer: ptrP2,
					ItemID:  []byte("cross-part-next"),
					GroupID: makeQueueV2Scope16(0x9C22, 1),
					AtMS:    nowMS + 1000,
					Payload: []byte("bad-next"),
				},
			},
		})
		require.ErrorIs(t, err, stqueue.ErrInvalidArg)

		// Same-partition CommitLease (Next targeting P1) must still succeed.
		nextRes, err := tc.client.QueueCommitLease(ctx, stqueue.CommitLeaseReq{
			Ack: stqueue.AckLeaseReq{
				ItemIDHash: enqP1.ItemIDHash,
				LeaseToken: tok,
			},
			Next: []stqueue.EnqueueReq{
				{
					Pointer: ptrP1,
					ItemID:  []byte("same-part-next"),
					GroupID: makeQueueV2Scope16(0x9C12, 1),
					AtMS:    nowMS + 1000,
					Payload: []byte("good-next"),
				},
			},
		})
		require.NoError(t, err)
		require.Len(t, nextRes, 1)
	})

	t.Run("HasMaintenanceWork_TracksSealedGarbageAndStopsWhenIdle", func(t *testing.T) {
		clk := newOffsetWallClock()
		tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
			numNodes:       3,
			numQueueShards: 1,
			rf:             3,
			clk:            clk,
			mutateNodeCfg: func(_ string, cfg *NodeConfig) {
				cfg.QueueDirectColdLeadMS = 60_000
				cfg.QueueColdLogSegmentBytes = 64 << 10
				cfg.QueueColdLogSealIdleAge = 50 * time.Millisecond
				cfg.QueueMaintInterval = time.Hour
			},
		})
		ctx := context.Background()
		tbl := tc.coord.Table()
		sid := tbl.QueueShardIDs[0]
		priNode := tc.nodes[tbl.Shards[sid].Primary]
		qg := priNode.QueueGroup(sid)
		require.NotNil(t, qg)
		ms := priNode.mountedShardFast(sid)
		require.NotNil(t, ms)

		scope := findQueueGroupForShard(t, tbl, sid, 0x9D00)
		ptr := makeQueuePointerForGroup(scope, 1, 1)
		grp := makeQueueV2Scope16(0x9D01, 1)
		nowMS := clk.NowMS()

		for i := range 8 {
			_, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "maint-gc-%d", i),
				GroupID: grp,
				AtMS:    nowMS + 300_000 + int64(i),
				Payload: bytes.Repeat([]byte{'g'}, 4096),
			})
			require.NoError(t, err)
		}
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		// Checkpoint flushes SpillPool into coldlog (sync-without-seal), then
		// SealIdleOlderThan(0) seals the non-empty segment on disk.
		_, err := qg.Checkpoint(ctx)
		require.NoError(t, err)
		sealed, err := qg.SealIdleOlderThan(0)
		require.NoError(t, err)
		require.GreaterOrEqual(t, sealed, 1)
		mBefore := qg.V2MetricsSnapshot()
		require.Greater(t, mBefore.ColdLogDiskBytes, uint64(0))
		require.GreaterOrEqual(t, mBefore.ColdLogSealedSegments, int64(1))

		// Cancel all cold items and checkpoint so WALReclaimFloor == 0, while the
		// sealed coldlog segment still has 0 live items awaiting RunColdGC recycle.
		require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:    grp,
			GroupScope: scope,
		}))
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		_, err = qg.Checkpoint(ctx)
		require.NoError(t, err)
		require.NoError(t, qg.ReclaimWALContext(ctx))

		require.True(t, qg.HasMaintenanceWork(),
			"HasMaintenanceWork must remain true while sealed dead coldlog segments await GC")

		// Run maint ticks until GC recycles the dead segment and returns to idle.
		for range 5 {
			priNode.runQueueGroupMaintTick(ctx, ms)
		}
		m := qg.V2MetricsSnapshot()
		require.GreaterOrEqual(t, m.ColdLogRecycledTotal, uint64(1))
		require.Equal(t, uint64(0), m.ColdLogDiskBytes)
		require.False(t, qg.HasMaintenanceWork(),
			"HasMaintenanceWork must return false once drained to idle baseline")
	})
}

// TestNodeQueueV2RF3PostDrainAllReplicasAndLeaderTickScaling verifies:
//   - PendingDeltaEntries metric accurately reflects coldstore pendingExact
//     before SST ingest and returns to 0 after FlushColdPendingSST.
//   - Part A: After sustained hot + far-future cold churn (1.5 KiB payloads,
//     requeues replacing payloads, cancels) and full drain via Client RPCs,
//     normal production runQueueGroupMaintTick cycles return coldlog disk/garbage,
//     QueueIDPointerCacheLen, arena live bytes, and PendingDeltaEntries to
//     baseline on EVERY replica (primary and both followers).
//   - Part B: With 2,000+ idle/future-cold pointers mounted, PromoteDueColdPointers
//     runs in O(due) time (< 5 ms per idle tick, zero SyncReadyHub calls) and
//     promotes newly due pointers promptly when the clock advances.
func TestNodeQueueV2RF3PostDrainAllReplicasAndLeaderTickScaling(t *testing.T) {
	t.Run("PendingDeltaEntries_BeforeAndAfterSSTFlush", func(t *testing.T) {
		ctx := context.Background()
		clk := newOffsetWallClock()
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(2101)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		openFS, removeFS := newSimColdLogFSFactory(2102)

		qg, err := OpenQueueGroup(QueueGroupConfig{
			GroupID:              1,
			NodeID:               "pending-delta-n1",
			WAL:                  w,
			MemDB:                mp.DBForGroup(1),
			Clock:                clk,
			InitialRole:          queuev2.RolePrimary,
			CommitTracking:       false,
			DeferEngineApply:     false,
			ColdLogFSFactory:     openFS,
			ColdLogRemoveFS:      removeFS,
			DirectColdLeadMS:     60_000,
			ColdLogDisableAdvise: true,
		})
		require.NoError(t, err)
		defer func() { _ = qg.Close() }()

		partID := defaultQueuePartitionIDForGroup(1)
		epoch := partition.OwnershipEpoch(1)
		qg.recordCPKnownEpoch(partID, epoch)
		qg.recordCPActivatedEpoch(partID, epoch)
		_, err = qg.ensurePartition(ctx, partID, epoch, true, epoch)
		require.NoError(t, err)

		ptr := makeQueuePointerForGroup(makeQueueV2Scope16(0x5501, 1), 1, 1)
		nowMS := clk.NowMS()
		const nItems = 12
		for i := range nItems {
			_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "pending-delta-%02d", i),
				GroupID: makeQueueV2Scope16(0x5502, uint64(i+1)),
				AtMS:    nowMS + 180_000 + int64(i),
				Payload: bytes.Repeat([]byte{'p'}, 1536),
			})
			require.NoError(t, err)
		}

		// Flush spill buffers into pendingExact without triggering SST ingest.
		p := qg.partition(partID)
		require.NotNil(t, p)
		require.NoError(t, p.coldStore.FlushSpillBuffers(ctx))

		before := qg.V2MetricsSnapshot()
		require.Equal(t, int64(nItems), before.PendingDeltaEntries,
			"V2MetricsSnapshot().PendingDeltaEntries must reflect pending coldstore entries before SST ingest")

		flushed, err := qg.FlushColdPendingSST(ctx)
		require.NoError(t, err)
		require.True(t, flushed)

		after := qg.V2MetricsSnapshot()
		require.Equal(t, int64(0), after.PendingDeltaEntries,
			"V2MetricsSnapshot().PendingDeltaEntries must return to 0 after FlushColdPendingSST")
		require.Greater(t, after.SSTIngestsTotal, before.SSTIngestsTotal)
	})

	t.Run("PartA_RF3PostDrainAllReplicas", func(t *testing.T) {
		clk := newOffsetWallClock()
		tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
			numNodes:       3,
			numQueueShards: 1,
			queuePartCount: 1,
			rf:             3,
			clk:            clk,
			mutateNodeCfg: func(_ string, cfg *NodeConfig) {
				cfg.QueueDirectColdLeadMS = 60_000
				cfg.QueueColdLogSegmentBytes = 64 << 10
				cfg.QueueColdLogSealIdleAge = 15 * time.Millisecond
				cfg.QueueLeaderInterval = 25 * time.Millisecond
				cfg.QueueMaintInterval = time.Hour // drive production maint ticks explicitly
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		tbl := tc.coord.Table()
		require.Len(t, tbl.QueueShardIDs, 1)
		sid := tbl.QueueShardIDs[0]
		priID := tbl.Shards[sid].Primary
		priNode := tc.nodes[priID]

		groupScope := findQueueGroupForShard(t, tbl, sid, 0xD300)
		nowMS := clk.NowMS()

		makePayload := func(tag byte, id int) []byte {
			b := make([]byte, 1536) // realistic 1.5 KiB payload
			b[0] = tag
			binary.LittleEndian.PutUint64(b[1:9], uint64(id))
			for i := 9; i < len(b); i++ {
				b[i] = byte((int(tag) + id + i) % 251)
			}
			return b
		}

		// 1. Sustained churn: 40 immediate hot items + 80 far-future cold items
		// (1.5 KiB payloads across multiple pointers and groups).
		const (
			hotPtrs      = 4
			hotPerPtr    = 10
			coldPtrs     = 4
			coldPerPtr   = 20
			requeueCount = 10
		)
		liveGrp := makeQueueV2Scope16(0xD301, 1)
		cancelGrp := makeQueueV2Scope16(0xD302, 1)

		hotLiveCount := 0
		hotReqs := make([]stqueue.EnqueueReq, 0, hotPtrs*hotPerPtr)
		for p := range hotPtrs {
			ptr := makeQueuePointerForGroup(groupScope, uint64(p+1), uint64(p+1))
			for i := range hotPerPtr {
				idx := p*hotPerPtr + i
				grp := liveGrp
				if i < 2 {
					grp = cancelGrp
				} else {
					hotLiveCount++
				}
				hotReqs = append(hotReqs, stqueue.EnqueueReq{
					Pointer: ptr,
					ItemID:  fmt.Appendf(nil, "drain-hot-%03d", idx),
					GroupID: grp,
					AtMS:    nowMS + int64(i),
					Payload: makePayload('H', idx),
				})
			}
		}
		hotRes, err := tc.client.QueueEnqueueBatch(ctx, hotReqs)
		require.NoError(t, err)
		for i, r := range hotRes {
			require.NoError(t, r.Err, "hot enqueue %d", i)
		}

		coldAtMS := nowMS + 120_000
		coldLiveCount := 0
		cancelColdPtr := makeQueuePointerForGroup(groupScope, 100, 100)
		var cancelItemKeys []struct {
			ptr stqueue.PointerKey
			key stqueue.ItemKey
			grp [16]byte
		}
		coldReqs := make([]stqueue.EnqueueReq, 0, coldPtrs*coldPerPtr)
		for p := range coldPtrs {
			ptr := makeQueuePointerForGroup(groupScope, uint64(100+p), uint64(100+p))
			for i := range coldPerPtr {
				idx := p*coldPerPtr + i
				coldReqs = append(coldReqs, stqueue.EnqueueReq{
					Pointer: ptr,
					ItemID:  fmt.Appendf(nil, "drain-cold-%03d", idx),
					GroupID: liveGrp,
					AtMS:    coldAtMS + int64(idx),
					Payload: makePayload('C', idx),
				})
			}
		}
		coldRes, err := tc.client.QueueEnqueueBatch(ctx, coldReqs)
		require.NoError(t, err)
		for i, r := range coldRes {
			require.NoError(t, r.Err, "cold enqueue %d", i)
			pIdx := i / coldPerPtr
			inPtr := i % coldPerPtr
			if pIdx == 0 {
				continue // canceled via QueueCancelPointer below
			}
			if inPtr < 2 {
				cancelItemKeys = append(cancelItemKeys, struct {
					ptr stqueue.PointerKey
					key stqueue.ItemKey
					grp [16]byte
				}{ptr: coldReqs[i].Pointer, key: r.Resp.ItemIDHash, grp: liveGrp})
				continue
			}
			coldLiveCount++
		}

		// Wait for all 3 replicas to apply the cold batch and run one production
		// maint tick on every replica so all 3 replicas materialize on-disk coldlog
		// segments and SSTs before drain/cancel (proving real disk return later).
		preDrainLSN := priNode.QueueGroup(sid).CommittedLSN()
		queueTCPWaitUntil(t, 5*time.Second, "all RF3 replicas apply pre-drain cold batch", func() bool {
			for _, nid := range tc.nodeOrder {
				qg := tc.nodes[nid].QueueGroup(sid)
				if qg == nil || qg.AppliedLSN() < preDrainLSN {
					return false
				}
			}
			return true
		})
		for _, nid := range tc.nodeOrder {
			nd := tc.nodes[nid]
			ms := nd.mountedShardFast(sid)
			require.NotNil(t, ms)
			require.NoError(t, nd.reclaimShardWAL(ctx, ms.queueGroup))
			nd.runQueueGroupMaintTick(ctx, ms)
			vmPre := nd.QueueGroup(sid).V2MetricsSnapshot()
			require.Greater(t, vmPre.ColdLogDiskBytes, uint64(0),
				"replica %s must materialize on-disk coldlog bytes before drain", nid)
		}

		// Cancel cancelGrp (hot items), cancel one entire cold pointer, and cancel
		// individual cold items via real Client RPCs.
		require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:    cancelGrp,
			GroupScope: groupScope,
		}))
		byCancelGrp, err := tc.client.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{
			GroupID:    cancelGrp,
			GroupScope: groupScope,
		})
		require.NoError(t, err)
		require.Empty(t, byCancelGrp.Items, "canceled group must have 0 live items")
		require.NoError(t, tc.client.QueueCancelPointer(ctx, cancelColdPtr))
		for _, ci := range cancelItemKeys {
			require.NoError(t, tc.client.QueueCancelItem(ctx, stqueue.CancelItemReq{
				Pointer:    ci.ptr,
				ItemIDHash: ci.key,
				GroupID:    ci.grp,
			}))
		}

		// 2. Claim & requeue a subset of hot items replacing their 1.5 KiB payloads
		// (half immediate, half pushed far-future into cold).
		ownerID := makeQueueV2Scope16(0xD399, 1)
		var claimSeq uint64
		requeued := 0
		for requeued < requeueCount {
			claimSeq++
			cw, err := tc.client.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
				OwnerID:    ownerID,
				Seq:        claimSeq,
				ClientID:   "requeue-worker",
				MaxItems:   min(4, requeueCount-requeued),
				LeaseTTLMS: 10_000,
				MaxWait:    500 * time.Millisecond,
			})
			require.NoError(t, err)
			require.NotEmpty(t, cw.Items)
			for _, it := range cw.Items {
				_, err := tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					LeaseTTLMS: 10_000,
					ClientID:   "requeue-worker",
				})
				require.NoError(t, err)
				newAt := nowMS
				if requeued%2 == 1 {
					newAt = coldAtMS + 500 + int64(requeued)
				}
				require.NoError(t, tc.client.QueueRequeue(ctx, stqueue.RequeueReq{
					ItemIDHash:     it.ItemIDHash,
					LeaseToken:     it.LeaseToken,
					NewAtMS:        newAt,
					Payload:        makePayload('R', requeued),
					ReplacePayload: true,
					ClientID:       "requeue-worker",
				}))
				requeued++
			}
		}

		// 3. Advance wall clock past far-future deadline and drain 100% of remaining
		// items via real Client ClaimWork + ConfirmLease + AckLease RPCs.
		clk.AdvanceWall(130 * time.Second)
		wantDrain := hotLiveCount + coldLiveCount
		drained := 0
		deadline := time.Now().Add(20 * time.Second)
		for drained < wantDrain && time.Now().Before(deadline) {
			claimSeq++
			cw, err := tc.client.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
				OwnerID:    ownerID,
				Seq:        claimSeq,
				ClientID:   "drain-worker",
				MaxItems:   16,
				LeaseTTLMS: 10_000,
				MaxWait:    200 * time.Millisecond,
			})
			require.NoError(t, err)
			for _, it := range cw.Items {
				require.Equal(t, 1536, len(it.Payload), "drained item must preserve 1.5 KiB payload")
				_, err := tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					LeaseTTLMS: 10_000,
					ClientID:   "drain-worker",
				})
				require.NoError(t, err)
				require.NoError(t, tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "drain-worker",
				}))
				drained++
			}
		}
		require.Equal(t, wantDrain, drained, "all non-canceled hot and cold items must drain cleanly")

		qStats, err := tc.client.QueueStats(ctx)
		require.NoError(t, err)
		require.Zero(t, qStats.BacklogSize)
		require.Zero(t, qStats.InProgCount)

		// 4. Wait for all 3 replicas (primary + both followers) to apply up to CommittedLSN.
		commitLSN := priNode.QueueGroup(sid).CommittedLSN()
		queueTCPWaitUntil(t, 5*time.Second, "all RF3 replicas apply post-drain commitLSN", func() bool {
			for _, nid := range tc.nodeOrder {
				qg := tc.nodes[nid].QueueGroup(sid)
				if qg == nil || qg.AppliedLSN() < commitLSN {
					return false
				}
			}
			return true
		})

		// 5. Run normal production reclaim + maint tick cycles on ALL 3 nodes
		// (Primary + both Followers) after letting SealIdleAge elapse.
		time.Sleep(30 * time.Millisecond)
		for round := range 4 {
			if round > 0 {
				time.Sleep(25 * time.Millisecond)
			}
			for _, nid := range tc.nodeOrder {
				nd := tc.nodes[nid]
				ms := nd.mountedShardFast(sid)
				require.NotNil(t, ms)
				require.NoError(t, nd.reclaimShardWAL(ctx, ms.queueGroup))
				nd.runQueueGroupMaintTick(ctx, ms)
			}
		}

		// 6. Assert resource return to baseline on EVERY replica (primary + followers).
		for _, nid := range tc.nodeOrder {
			qg := tc.nodes[nid].QueueGroup(sid)
			require.NotNil(t, qg)
			vm := qg.V2MetricsSnapshot()
			require.Equal(t, uint64(0), vm.ColdLogDiskBytes, "replica %s ColdLogDiskBytes must return to 0", nid)
			require.Equal(t, uint64(0), vm.ColdLogGarbageBytes, "replica %s ColdLogGarbageBytes must return to 0", nid)
			require.Equal(t, uint64(0), vm.ColdLogLiveBytes, "replica %s ColdLogLiveBytes must return to 0", nid)
			require.Equal(t, int64(0), vm.PendingDeltaEntries, "replica %s PendingDeltaEntries must return to 0", nid)
			require.Equal(t, int64(0), vm.ArenaLiveBytes, "replica %s ArenaLiveBytes must return to 0", nid)
			require.Equal(t, 0, qg.QueueIDPointerCacheLen(), "replica %s QueueIDPointerCacheLen must return to 0", nid)
			require.Greater(t, vm.ColdLogRecycledTotal, uint64(0), "replica %s must have recycled coldlog segments", nid)
			if nid == priID {
				require.Greater(t, vm.ColdReadsTotal, uint64(0), "primary %s must record coldlog segment reads", nid)
				require.Greater(t, vm.ColdReadBytesTotal, uint64(0), "primary %s must record coldlog read bytes", nid)
			} else {
				require.Equal(t, uint64(0), vm.FollowerColdPayloadReads, "follower %s must have 0 cold payload reads", nid)
				require.Equal(t, uint64(0), vm.FollowerExactIndexProbes, "follower %s must have 0 exact-index probes", nid)
			}
		}
	})

	t.Run("PartB_LeaderTickScaling_2000IdleColdPointers", func(t *testing.T) {
		ctx := context.Background()
		clk := newOffsetWallClock()
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(2103)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		openFS, removeFS := newSimColdLogFSFactory(2104)

		qg, err := OpenQueueGroup(QueueGroupConfig{
			GroupID:              1,
			NodeID:               "scale-n1",
			WAL:                  w,
			MemDB:                mp.DBForGroup(1),
			Clock:                clk,
			InitialRole:          queuev2.RolePrimary,
			CommitTracking:       false,
			DeferEngineApply:     false,
			ColdLogFSFactory:     openFS,
			ColdLogRemoveFS:      removeFS,
			DirectColdLeadMS:     60_000,
			ColdLogDisableAdvise: true,
		})
		require.NoError(t, err)
		defer func() { _ = qg.Close() }()

		partID := defaultQueuePartitionIDForGroup(1)
		epoch := partition.OwnershipEpoch(1)
		qg.recordCPKnownEpoch(partID, epoch)
		qg.recordCPActivatedEpoch(partID, epoch)
		_, err = qg.ensurePartition(ctx, partID, epoch, true, epoch)
		require.NoError(t, err)

		const (
			totalPointers = 2048
			dueSoonCount  = 16
		)
		nowMS := clk.NowMS()
		scope := makeQueueV2Scope16(0x5600, 1)
		dueSoonKeys := make(map[stqueue.ItemKey]struct{}, dueSoonCount)

		// Enqueue 2,048 distinct far-future cold pointers in batches: 16 due at +120s,
		// 2,032 due at +300s.
		const batchSize = 64
		for start := 0; start < totalPointers; start += batchSize {
			end := min(start+batchSize, totalPointers)
			reqs := make([]stqueue.EnqueueReq, 0, end-start)
			for i := start; i < end; i++ {
				ptr := makeQueuePointerForGroup(scope, uint64(i+1), uint64(i+1))
				atMS := nowMS + 300_000 + int64(i)
				if i < dueSoonCount {
					atMS = nowMS + 120_000 + int64(i)
				}
				reqs = append(reqs, stqueue.EnqueueReq{
					Pointer: ptr,
					ItemID:  fmt.Appendf(nil, "scale-cold-%04d", i),
					GroupID: makeQueueV2Scope16(0x5601, uint64(i+1)),
					AtMS:    atMS,
					Payload: []byte("scale-cold-payload"),
				})
			}
			res, err := qg.EnqueueBatch(ctx, partID, epoch, reqs)
			require.NoError(t, err)
			for j, r := range res {
				if start+j < dueSoonCount {
					dueSoonKeys[r.ItemKey] = struct{}{}
				}
			}
		}

		flushed, err := qg.FlushColdPendingSST(ctx)
		require.NoError(t, err)
		require.True(t, flushed)
		require.Equal(t, int64(0), qg.V2MetricsSnapshot().PendingDeltaEntries)

		// Warm up once and measure 10 idle PromoteDueColdPointers ticks.
		syncBefore := qg.SyncReadyHubCalls()
		promoted, err := qg.PromoteDueColdPointers(ctx, clk.NowMS())
		require.NoError(t, err)
		require.Equal(t, 0, promoted)

		const idleTicks = 10
		t0 := time.Now()
		for range idleTicks {
			p, err := qg.PromoteDueColdPointers(ctx, clk.NowMS())
			require.NoError(t, err)
			require.Equal(t, 0, p)
		}
		avgIdleTick := time.Since(t0) / idleTicks
		require.Less(t, avgIdleTick, 5*time.Millisecond,
			"idle PromoteDueColdPointers with %d future-cold pointers must complete in < 5ms (got %v)", totalPointers, avgIdleTick)
		require.Equal(t, syncBefore, qg.SyncReadyHubCalls(),
			"idle PromoteDueColdPointers must execute 0 SyncReadyHub calls")

		// Advance clock past the +120s subset (16 pointers due, 2,032 still future)
		// and verify O(due) promotion pushes all 16 promptly with 0 SyncReadyHub calls.
		clk.AdvanceWall(130 * time.Second)
		tPromote := time.Now()
		promoted, err = qg.PromoteDueColdPointers(ctx, clk.NowMS())
		promoteDur := time.Since(tPromote)
		require.NoError(t, err)
		require.Equal(t, dueSoonCount, promoted, "must promote exactly the %d newly due cold pointers", dueSoonCount)
		require.Less(t, promoteDur, 250*time.Millisecond, "promoting %d due pointers must be prompt", dueSoonCount)
		require.Equal(t, syncBefore, qg.SyncReadyHubCalls(),
			"active PromoteDueColdPointers must execute 0 SyncReadyHub calls")

		// Claim and ack all 16 newly promoted cold pointers to prove they are immediately deliverable.
		claimed := 0
		for claimed < dueSoonCount {
			cw, err := qg.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
				ClientID:   "scale-worker",
				MaxItems:   16,
				LeaseTTLMS: 10_000,
			})
			require.NoError(t, err)
			require.NotEmpty(t, cw.Items)
			for _, it := range cw.Items {
				_, ok := dueSoonKeys[it.ItemIDHash]
				require.True(t, ok, "unexpected item claimed from future-cold set")
				_, err := qg.AckLeaseWire(ctx, partID, epoch, it.ItemIDHash, it.LeaseToken, "scale-worker", 0)
				require.NoError(t, err)
				claimed++
			}
		}
	})
}

// TestNodeQueueV2_ClaimBatchRetriesOnPendingCancelRetrySelection verifies B11:
// when >=64 head items on a pointer are covered by a committed-but-unapplied
// CancelGroup (DeferEngineApply=true), QueueGroup.ClaimBatch(MaxItems=32) drops
// the first 32 items and returns Items=nil with RetrySelection=true. The
// MsgQueueClaimBatch RPC handler MUST flush pending applied cancels and retry
// boundedly so callers (including Shard.Lease) immediately receive the live job
// sitting behind >32 canceled items.
func TestNodeQueueV2_ClaimBatchRetriesOnPendingCancelRetrySelection(t *testing.T) {
	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       1,
		numKVShards:    1,
		numQueueShards: 1,
		queuePartCount: 1,
		rf:             1,
		clk:            clk,
		mutateNodeCfg: func(_ string, cfg *NodeConfig) {
			cfg.QueueMaintInterval = time.Hour
		},
	})

	ctx := context.Background()
	tbl := tc.coord.Table()
	sid := tbl.QueueShardIDs[0]
	priNode := tc.nodes[tbl.Shards[sid].Primary]
	qg := priNode.QueueGroup(sid)
	require.NotNil(t, qg)

	scope := findQueueGroupForShard(t, tbl, sid, 0xB110)
	ptr := makeQueuePointerForGroup(scope, 1, 1)
	canceledGroup := makeQueueV2Scope16(0xB111, 1)
	liveGroup := makeQueueV2Scope16(0xB112, 2)
	nowMS := clk.NowMS()

	const canceledCount = 64
	for i := range canceledCount {
		_, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "b11-canceled-%03d", i),
			GroupID: canceledGroup,
			AtMS:    nowMS + int64(i),
			Payload: []byte("canceled-payload"),
		})
		require.NoError(t, err)
	}
	liveID := []byte("b11-live-after-64")
	_, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  liveID,
		GroupID: liveGroup,
		AtMS:    nowMS + int64(canceledCount+10),
		Payload: []byte("live-payload"),
	})
	require.NoError(t, err)
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))

	// Gate CancelGroup's replication so the cancel is deterministically staged
	// in pendingQueue (unapplied) while MsgQueueClaimBatch enters the handler,
	// forcing v2 ClaimBatch(MaxItems=32) to drop all 32 head items and return
	// Items=nil with RetrySelection=true.
	qg.hookMu.Lock()
	prevHook := qg.repHook
	qg.hookMu.Unlock()

	cancelEntered := make(chan struct{})
	cancelRelease := make(chan struct{})
	var gateOnce sync.Once
	qg.SetReplicationHook(funcReplicationHook(func(hctx context.Context, rec wal.Record) error {
		gateOnce.Do(func() {
			close(cancelEntered)
			<-cancelRelease
		})
		if prevHook != nil {
			return prevHook.OnMutation(hctx, rec)
		}
		qg.rt.AdvanceCommit(rec.LSN)
		return nil
	}))
	defer qg.SetReplicationHook(prevHook)

	cancelDone := make(chan error, 1)
	go func() {
		cancelDone <- tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:    canceledGroup,
			GroupScope: scope,
		})
	}()
	<-cancelEntered

	// Confirm the raw partition ClaimBatch(MaxItems=32) hits RetrySelection=true
	// with 0 items while CancelGroup is staged in pendingQueue.
	partID, _, err := priNode.resolveQueueGroupPartitionForScope(ClientHeader{ShardID: sid}, qg, scope)
	require.NoError(t, err)
	rawPart := qg.partition(partID)
	require.NotNil(t, rawPart)
	rawResp, err := rawPart.qv2.ClaimBatch(ctx, queuev2.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    32,
		LookaheadMS: 60_000,
		LeaseTTLMS:  10_000,
		Provisional: true,
		ClientID:    "b11-probe",
	})
	require.NoError(t, err)
	require.Empty(t, rawResp.Items, "raw v2 ClaimBatch(32) must drop all 32 pending-canceled head items")
	require.True(t, rawResp.RetrySelection, "raw v2 ClaimBatch(32) must signal RetrySelection=true")

	// Subcase (a): When CancelGroup stays in-flight (uncommitted) longer than
	// the bounded server retry window, MsgQueueClaimBatch must return promptly
	// with Items=nil and RetrySelection=true (never falsely RetrySelection=false),
	// and once CancelGroup completes, the very next QueueClaimBatch returns liveID.
	inFlightResp, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    32,
		LookaheadMS: 60_000,
		LeaseTTLMS:  10_000,
		Provisional: true,
		ClientID:    "b11-rpc-inflight",
	})
	require.NoError(t, err)
	require.Empty(t, inFlightResp.Items, "in-flight uncommitted cancel must not leak canceled head items")
	require.True(t, inFlightResp.RetrySelection, "exhausted server retry cap must surface RetrySelection=true")

	close(cancelRelease)
	require.NoError(t, <-cancelDone)

	afterCompleteResp, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    32,
		LookaheadMS: 60_000,
		LeaseTTLMS:  10_000,
		Provisional: true,
		ClientID:    "b11-rpc-after-complete",
	})
	require.NoError(t, err)
	require.Len(t, afterCompleteResp.Items, 1, "QueueClaimBatch after CancelGroup completion must return liveID")
	require.Equal(t, liveID, afterCompleteResp.Items[0].ItemID)

	// Subcase (b): Enqueue a second batch of 64 canceled head items + live item,
	// commit CancelGroup with background apply paused (committed-but-unapplied),
	// and verify a SINGLE MsgQueueClaimBatch RPC flushes the pending cancel on
	// retry attempt 0 and immediately returns the live item with zero timing race.
	canceledGroup2 := makeQueueV2Scope16(0xB113, 3)
	for i := range canceledCount {
		_, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "b11-canceled2-%03d", i),
			GroupID: canceledGroup2,
			AtMS:    nowMS + int64(i),
			Payload: []byte("canceled-payload-2"),
		})
		require.NoError(t, err)
	}
	liveID2 := []byte("b11-live-after-64-second")
	_, err = tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  liveID2,
		GroupID: liveGroup,
		AtMS:    nowMS + int64(canceledCount+20),
		Payload: []byte("live-payload-2"),
	})
	require.NoError(t, err)
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))

	qg.SetReplicationHook(prevHook)
	qg.Runtime().PauseAndDrainApply()
	cancelDone2 := make(chan error, 1)
	go func() {
		cancelDone2 <- tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:    canceledGroup2,
			GroupScope: scope,
		})
	}()
	require.Eventually(t, func() bool {
		return qg.CommittedLSN() > qg.EngineAppliedLSN()
	}, 5*time.Second, time.Millisecond, "CancelGroup must commit while apply is paused")

	rawResp2, err := rawPart.qv2.ClaimBatch(ctx, queuev2.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    32,
		LookaheadMS: 60_000,
		LeaseTTLMS:  10_000,
		Provisional: true,
		ClientID:    "b11-probe-2",
	})
	require.NoError(t, err)
	require.Empty(t, rawResp2.Items, "raw v2 ClaimBatch(32) must drop all 32 pending-canceled head items in subcase b")
	require.True(t, rawResp2.RetrySelection, "raw v2 ClaimBatch(32) must signal RetrySelection=true in subcase b")

	// Resume apply right before ClaimBatch so flushPendingForClaimRetry can
	// synchronously flush the committed-but-unapplied cancel on attempt 0.
	qg.Runtime().ResumeApply()
	claimResp, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    32,
		LookaheadMS: 60_000,
		LeaseTTLMS:  10_000,
		Provisional: true,
		ClientID:    "b11-rpc-worker",
	})
	require.NoError(t, err)
	require.NoError(t, <-cancelDone2)
	require.Len(t, claimResp.Items, 1, "single MsgQueueClaimBatch RPC must flush committed-but-unapplied cancel and return liveID2")
	require.Equal(t, liveID2, claimResp.Items[0].ItemID)
}

// Verify errors import stays used if needed across subtests.
var _ = errors.Is
