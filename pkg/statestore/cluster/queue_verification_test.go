package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	randv2 "math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/engine"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// Restartable 3-node TCP cluster helper & dropped-response injector
// ============================================================================

type restartableQueueTCPCluster struct {
	t          *testing.T
	clk        sys.Clock
	coord      *MemCoordinator
	nodes      map[string]*Node
	nodeOrder  []string
	dataDirs   map[string]string
	azs        map[string]string
	bootSeq    map[string]int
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

func newRestartableQueueTCPCluster(t *testing.T, numNodes, numQueueShards, rf int) *restartableQueueTCPCluster {
	t.Helper()

	clk := sys.NewRealClock()
	leaseTTL := 600 * time.Millisecond
	maxDrift := 50 * time.Millisecond
	reportInterval := 75 * time.Millisecond

	nodeIDs := make([]string, numNodes)
	azList := []string{"az-a", "az-b", "az-c"}
	azs := make(map[string]string, numNodes)
	dataDirs := make(map[string]string, numNodes)
	bootSeq := make(map[string]int, numNodes)
	addrs := make(map[string]string, numNodes)
	transports := make(map[string]*tcp.Transport, numNodes)
	var handlerMu sync.RWMutex
	handlers := make(map[string]Handler, numNodes)

	for i := range numNodes {
		id := fmt.Sprintf("qv%d", i+1)
		nodeIDs[i] = id
		azs[id] = azList[i%len(azList)]
		dataDirs[id] = t.TempDir()
		bootSeq[id] = 1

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

	// Point MemCoordinator.LeaderAddr at a real listening node (qv2) so
	// forwardLeaderTimeoutShrink forwards MsgLeaderTimeoutShrinkReq over TCP to
	// a live handler instead of dialing a placeholder hostname.
	leaderIdx := 0
	if numNodes > 1 {
		leaderIdx = 1
	}
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   nodeIDs[leaderIdx],
		LeaderAddr: addrs[nodeIDs[leaderIdx]],
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})

	initNodes := make([]NodeRow, numNodes)
	for i, id := range nodeIDs {
		initNodes[i] = NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[id],
			BootID: fmt.Sprintf("%s-boot-%d", id, bootSeq[id]),
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	_, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		Nodes:          initNodes,
		RF:             rf,
		NumQueueShards: numQueueShards,
		LeaseTTLMS:     leaseTTL.Milliseconds(),
		MaxDriftMS:     maxDrift.Milliseconds(),
	})
	if err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	nodes := make(map[string]*Node, numNodes)
	for _, id := range nodeIDs {
		node, err := NewNode(NodeConfig{
			NodeID:                      id,
			Addr:                        addrs[id],
			AZ:                          azs[id],
			BootID:                      fmt.Sprintf("%s-boot-%d", id, bootSeq[id]),
			Voter:                       true,
			DataDir:                     dataDirs[id],
			Clock:                       clk,
			Coordinator:                 coord,
			Transport:                   transports[id],
			ReportInterval:              reportInterval,
			KeyTTL:                      24 * time.Hour,
			ClaimTTL:                    24 * time.Hour,
			KVCacheBytes:                64 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			QueueColdIndexMemTableBytes: 4 << 20,
			QueueUseMemColdIndex:        true,
			QueueLeaderInterval:         40 * time.Millisecond,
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

	queueTCPWaitUntil(t, 10*time.Second, "all restartable queue TCP primaries open and synced", func() bool {
		tbl := coord.Table()
		if len(tbl.QueueShardIDs) != numQueueShards {
			return false
		}
		for _, sid := range tbl.QueueShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodes[sr.Primary].Replica(sid)
			qs := nodes[sr.Primary].QueueShard(sid)
			if rep == nil || qs == nil || !rep.IsOpen() || rep.Mode() != ModePrimary || qs.IsFenced() || qs.ReadyHub().IsResyncing() {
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

	tc := &restartableQueueTCPCluster{
		t:           t,
		clk:         clk,
		coord:       coord,
		nodes:       nodes,
		nodeOrder:   nodeIDs,
		dataDirs:    dataDirs,
		azs:         azs,
		bootSeq:     bootSeq,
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

func (tc *restartableQueueTCPCluster) stopNode(id string) {
	tc.closedMu.Lock()
	if tc.closedNodes[id] {
		tc.closedMu.Unlock()
		return
	}
	tc.closedNodes[id] = true
	tr := tc.transports[id]
	n := tc.nodes[id]
	tc.closedMu.Unlock()

	tc.handlerMu.Lock()
	delete(tc.handlers, id)
	tc.handlerMu.Unlock()

	if tr != nil {
		_ = tr.Close()
	}
	if n != nil {
		_ = n.Close()
	}
}

func (tc *restartableQueueTCPCluster) restartNode(id string) {
	tc.t.Helper()
	tc.closedMu.Lock()
	tc.bootSeq[id]++
	bootID := fmt.Sprintf("%s-boot-%d", id, tc.bootSeq[id])
	tc.closedMu.Unlock()

	tr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	nodeID := id
	addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		tc.handlerMu.RLock()
		h := tc.handlers[nodeID]
		tc.handlerMu.RUnlock()
		if h == nil {
			return 0, nil, ErrPeerUnavailable
		}
		return h(ctx, msgID, payload)
	})
	require.NoError(tc.t, err, "restart tcp listen %s", id)

	node, err := NewNode(NodeConfig{
		NodeID:                      id,
		Addr:                        addr,
		AZ:                          tc.azs[id],
		BootID:                      bootID,
		Voter:                       true,
		DataDir:                     tc.dataDirs[id],
		Clock:                       tc.clk,
		Coordinator:                 tc.coord,
		Transport:                   tr,
		ReportInterval:              75 * time.Millisecond,
		KeyTTL:                      24 * time.Hour,
		ClaimTTL:                    24 * time.Hour,
		KVCacheBytes:                64 << 20,
		KVMinBlockCacheBytes:        8 << 20,
		QueueColdIndexMemTableBytes: 4 << 20,
		QueueUseMemColdIndex:        true,
		QueueLeaderInterval:         40 * time.Millisecond,
		QueueMaintInterval:          500 * time.Millisecond,
		KVCommitPersistInterval:     25 * time.Millisecond,
		KVCommitPersistMinInterval:  5 * time.Millisecond,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxOverflowBytes(8 << 20),
			engine.WithMaxRuns(64),
		},
	})
	require.NoError(tc.t, err, "restart NewNode %s", id)

	tc.handlerMu.Lock()
	tc.handlers[id] = node.HandleRPC
	tc.handlerMu.Unlock()

	tc.closedMu.Lock()
	tc.transports[id] = tr
	tc.addrs[id] = addr
	tc.nodes[id] = node
	tc.closedNodes[id] = false
	tc.closedMu.Unlock()

	require.NoError(tc.t, node.Start(tc.ctx), "restart Start %s", id)
}

func (tc *restartableQueueTCPCluster) close() {
	tc.cancel()
	if tc.clientTr != nil {
		_ = tc.clientTr.Close()
	}
	for _, id := range tc.nodeOrder {
		tc.stopNode(id)
	}
	_ = tc.coord.Close()
}

// periodicClaimWorkDropTransport wraps a real RPCTransport and deterministically
// drops every Nth non-empty MsgQueueClaimWork reply (once per unique nonce) by
// replacing it with WireErrMutationOutcomeUnknown AFTER the primary commits it.
// This exercises the client's transparent (OwnerID, Seq) nonce replay path.
type periodicClaimWorkDropTransport struct {
	inner      RPCTransport
	dropEveryN int

	mu           sync.Mutex
	nonEmptyHits int
	droppedCount int
	droppedNonce map[stqueue.ClaimWorkNonceKey]QueueClaimWorkResp
}

func newPeriodicClaimWorkDropTransport(inner RPCTransport, dropEveryN int) *periodicClaimWorkDropTransport {
	return &periodicClaimWorkDropTransport{
		inner:        inner,
		dropEveryN:   dropEveryN,
		droppedNonce: make(map[stqueue.ClaimWorkNonceKey]QueueClaimWorkResp),
	}
}

func (t *periodicClaimWorkDropTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	return t.inner.Call(ctx, addr, msgID, payload)
}

func (t *periodicClaimWorkDropTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID != MsgQueueClaimWork {
		return t.inner.CallBulk(ctx, addr, msgID, payload)
	}
	req, decErr := DecodeQueueClaimWorkReq(payload)
	respID, respBytes, err := t.inner.CallBulk(ctx, addr, msgID, payload)
	if err != nil || decErr != nil {
		return respID, respBytes, err
	}
	parsed, parseErr := DecodeQueueClaimWorkResp(respBytes)
	if parseErr != nil || parsed.Err.Code != WireErrNone || len(parsed.Resp.Items) == 0 {
		return respID, respBytes, nil
	}

	nonce := stqueue.ClaimWorkNonceKey{OwnerID: req.Req.OwnerID, Seq: req.Req.Seq}
	t.mu.Lock()
	if _, alreadyDropped := t.droppedNonce[nonce]; !alreadyDropped {
		t.nonEmptyHits++
		if t.dropEveryN > 0 && t.nonEmptyHits%t.dropEveryN == 0 {
			t.droppedNonce[nonce] = parsed
			t.droppedCount++
			t.mu.Unlock()
			droppedBytes, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{
				Err: EncodeWireError(stqueue.ErrMutationOutcomeUnknown),
			})
			return msgID, droppedBytes, encErr
		}
	}
	t.mu.Unlock()
	return respID, respBytes, nil
}

func (t *periodicClaimWorkDropTransport) DroppedCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.droppedCount
}

// ============================================================================
// 1. 3-Node Work Conservation Oracle
// ============================================================================

type oracleItemStatus uint8

const (
	oracleQueued oracleItemStatus = iota + 1
	oracleInProgConfirmed
	oracleAcked
	oracleCanceled
)

type oracleItem struct {
	id         string
	hash       stqueue.ItemKey
	shardID    uint32
	groupIdx   int
	groupScope [16]byte
	groupID    [16]byte
	ptr        stqueue.PointerKey
	status     oracleItemStatus
	leaseToken uint64
	ackedCount int
}

// TestQueueCluster3NodeWorkConservationOracle drives a deterministic seeded
// multi-phase workload across a 3-node TCP cluster (RF=2, 2 queue shards, 6
// groups, 150 items) mixing Enqueue, ClaimWork (with explicit nonces and
// injected dropped responses), ConfirmLease, ExtendLease, AckLease, Requeue,
// CancelItem, CancelGroup, plus mid-flight primary crash, failover, and node
// restart/rejoin catchup. After draining all remaining work it asserts strict
// work conservation: every enqueued item is either acked or canceled (zero
// lost, zero double-acks, zero concurrent double-executions inside an active
// lease, BacklogSize == 0, InProgCount == 0).
func TestQueueCluster3NodeWorkConservationOracle(t *testing.T) {
	tc := newRestartableQueueTCPCluster(t, 3, 2, 2)
	ctx := context.Background()

	rng := randv2.New(randv2.NewPCG(20261206, 8003))

	shardIDs := tc.client.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	tbl := tc.coord.Table()

	// Wrap client transport so every 3rd non-empty ClaimWork response is dropped
	// after primary commit and transparently recovered via (OwnerID, Seq) replay.
	dropTr := newPeriodicClaimWorkDropTransport(tc.clientTr, 3)
	seeds := make([]string, len(tc.nodeOrder))
	for i, id := range tc.nodeOrder {
		seeds[i] = tc.addrs[id]
	}
	c, err := NewClient(ClientConfig{
		Transport:    dropTr,
		Seeds:        seeds,
		Clock:        tc.clk,
		MaxRetries:   16,
		RetryBackoff: 15 * time.Millisecond,
	})
	require.NoError(t, err)

	// Pick a shard whose initial primary is NOT the coordinator leader node (qv2)
	// so stopping origPrimary keeps the coordinator leader handler alive.
	leaderNodeID := tc.nodeOrder[1]
	sid0 := shardIDs[0]
	sr0, ok := tbl.Shard(sid0)
	require.True(t, ok)
	if sr0.Primary == leaderNodeID {
		sid0 = shardIDs[1]
		sr0, ok = tbl.Shard(sid0)
		require.True(t, ok)
	}
	origPrimary := sr0.Primary
	require.NotEqual(t, leaderNodeID, origPrimary)
	var survivingFollower string
	for _, r := range sr0.InSync {
		if r != origPrimary {
			survivingFollower = r
			break
		}
	}
	require.NotEmpty(t, survivingFollower)

	ctrl := NewController(tc.coord, tc.nodes[survivingFollower].ControllerConfig(ControllerConfig{
		Clock:                  tc.clk,
		LeaseTTL:               600 * time.Millisecond,
		MaxDrift:               50 * time.Millisecond,
		NodeDeadAfter:          400 * time.Millisecond,
		StepInterval:           50 * time.Millisecond,
		RF1CircuitBreakerRatio: 1.0,
	}))
	ctrl.Start(ctx)
	t.Cleanup(ctrl.Stop)

	// Prepare 6 groups (3 per shard), each with 2 pointers on its shard.
	const numGroups = 6
	type groupMeta struct {
		shardID  uint32
		scope    [16]byte
		groupID  [16]byte
		ptrs     [2]stqueue.PointerKey
		canceled bool
	}
	groups := make([]groupMeta, numGroups)
	for g := range numGroups {
		sid := shardIDs[g%len(shardIDs)]
		scope := findQueueGroupForShard(t, tbl, sid, uint64(9000+g*17))
		var gid [16]byte
		binary.LittleEndian.PutUint64(gid[0:8], uint64(g+1))
		gid[15] = 0xCA
		groups[g] = groupMeta{
			shardID: sid,
			scope:   scope,
			groupID: gid,
			ptrs: [2]stqueue.PointerKey{
				makeQueuePointerForGroup(scope, 1, uint64(g*10+1)),
				makeQueuePointerForGroup(scope, 2, uint64(g*10+2)),
			},
		}
	}

	const totalItems = 150
	ownerID := testBytes16(0xE7)
	var nextSeq uint64 = 1

	itemsByID := make(map[string]*oracleItem, totalItems)
	itemOrder := make([]string, 0, totalItems)
	activeLeases := make(map[string]*oracleItem)
	nextItemNum := 0

	enqueueOne := func(groupIdx int, delayMS int64) {
		t.Helper()
		g := &groups[groupIdx]
		id := fmt.Sprintf("oracle-item-%03d", nextItemNum)
		nextItemNum++
		ptr := g.ptrs[rng.IntN(len(g.ptrs))]
		resp, enqErr := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			GroupID: g.groupID,
			AtMS:    tc.clk.NowMS() + delayMS,
			Payload: fmt.Appendf(nil, "payload-%s-g%d", id, groupIdx),
		})
		require.NoError(t, enqErr, "enqueue %s", id)
		it := &oracleItem{
			id:         id,
			hash:       resp.ItemIDHash,
			shardID:    g.shardID,
			groupIdx:   groupIdx,
			groupScope: g.scope,
			groupID:    g.groupID,
			ptr:        ptr,
			status:     oracleQueued,
		}
		itemsByID[id] = it
		itemOrder = append(itemOrder, id)
	}

	// Phase 1: Seed 80 items across all 6 groups & 2 shards.
	for i := range 80 {
		delay := int64(-50)
		if i%5 == 0 {
			delay = int64(40 + rng.IntN(80))
		}
		enqueueOne(i%numGroups, delay)
	}

	// Phase 2: Randomized operations before mid-flight primary kill.
	// Track a set of confirmed active leases on sid0 to hold across failover.
	requeuedCount := 0
	canceledItemsCount := 0

	for step := range 90 {
		action := rng.IntN(100)
		switch {
		case action < 28 && nextItemNum < 120:
			// Enqueue into a non-canceled group.
			gIdx := rng.IntN(numGroups)
			for groups[gIdx].canceled {
				gIdx = (gIdx + 1) % numGroups
			}
			delay := int64(-20)
			if rng.IntN(4) == 0 {
				delay = int64(30 + rng.IntN(70))
			}
			enqueueOne(gIdx, delay)

		case action < 82:
			// ClaimWork with explicit monotonic (OwnerID, Seq) nonce.
			sid := shardIDs[step%len(shardIDs)]
			seq := nextSeq
			nextSeq++
			cwResp, cwErr := c.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
				OwnerID:     ownerID,
				Seq:         seq,
				ClientID:    "oracle-worker",
				MaxItems:    1 + rng.IntN(3),
				LeaseTTLMS:  3_000,
				LookaheadMS: 50,
				MaxWait:     30 * time.Millisecond,
			})
			require.NoError(t, cwErr)

			// Periodically issue an explicit same-nonce replay to verify exact
			// token deduplication while the provisional lease is active.
			if len(cwResp.Items) > 0 && step%11 == 0 {
				replayResp, rErr := c.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
					OwnerID:    ownerID,
					Seq:        seq,
					ClientID:   "oracle-worker",
					MaxItems:   len(cwResp.Items),
					LeaseTTLMS: 3_000,
					MaxWait:    0,
				})
				require.NoError(t, rErr)
				require.Len(t, replayResp.Items, len(cwResp.Items))
				for i := range cwResp.Items {
					require.Equal(t, cwResp.Items[i].ItemIDHash, replayResp.Items[i].ItemIDHash)
					require.Equal(t, cwResp.Items[i].LeaseToken, replayResp.Items[i].LeaseToken)
				}
			}

			for _, claimed := range cwResp.Items {
				require.Equal(t, sid, stqueue.ShardIDFromLeaseToken(claimed.LeaseToken),
					"ClaimWork lease token must carry shardID prefix")
				id := string(claimed.ItemID)
				it, known := itemsByID[id]
				require.True(t, known, "ClaimWork returned unknown item %q", id)
				require.NotEqual(t, oracleAcked, it.status, "double execution of already-acked item %q", id)
				require.NotEqual(t, oracleCanceled, it.status, "execution of canceled item %q", id)
				_, alreadyActive := activeLeases[id]
				require.False(t, alreadyActive, "concurrent double execution inside active confirmed lease for %q", id)

				// Confirm the provisional lease.
				confExp, cErr := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
					ItemIDHash: claimed.ItemIDHash,
					LeaseToken: claimed.LeaseToken,
					LeaseTTLMS: 30_000,
					ClientID:   "oracle-worker",
				})
				require.NoError(t, cErr, "ConfirmLease %s", id)
				require.Greater(t, confExp, int64(0))

				it.status = oracleInProgConfirmed
				it.leaseToken = claimed.LeaseToken
				activeLeases[id] = it

				// Hold up to 3 confirmed leases on sid0 across the primary kill.
				sid0Held := 0
				for _, held := range activeLeases {
					if held.shardID == sid0 && !groups[held.groupIdx].canceled {
						sid0Held++
					}
				}
				if it.shardID == sid0 && sid0Held <= 3 && it.groupIdx != numGroups-1 {
					continue
				}

				// Otherwise either requeue with short delay or ack immediately.
				if rng.IntN(5) == 0 {
					altPtr := groups[it.groupIdx].ptrs[rng.IntN(2)]
					rqErr := c.QueueRequeue(ctx, stqueue.RequeueReq{
						ItemIDHash: claimed.ItemIDHash,
						LeaseToken: claimed.LeaseToken,
						NewAtMS:    tc.clk.NowMS() + int64(60+rng.IntN(90)),
						NewPointer: &altPtr,
						ClientID:   "oracle-worker",
					})
					require.NoError(t, rqErr, "Requeue %s", id)
					it.status = oracleQueued
					it.leaseToken = 0
					it.ptr = altPtr
					delete(activeLeases, id)
					requeuedCount++
				} else {
					require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
						ItemIDHash: claimed.ItemIDHash,
						LeaseToken: claimed.LeaseToken,
						ClientID:   "oracle-worker",
					}), "AckLease %s", id)
					// Verify double-ack with same token is rejected.
					dupAckErr := c.QueueAckLease(ctx, stqueue.AckLeaseReq{
						ItemIDHash: claimed.ItemIDHash,
						LeaseToken: claimed.LeaseToken,
						ClientID:   "oracle-worker",
					})
					require.ErrorIs(t, dupAckErr, stqueue.ErrInvalidLease)
					it.status = oracleAcked
					it.leaseToken = 0
					it.ackedCount++
					require.Equal(t, 1, it.ackedCount)
					delete(activeLeases, id)
				}
			}

		case action < 94 && canceledItemsCount < 14:
			// Cancel a currently queued item via QueueCancelItem.
			for _, id := range itemOrder {
				it := itemsByID[id]
				if it.status == oracleQueued && !groups[it.groupIdx].canceled && it.groupIdx != numGroups-1 {
					require.NoError(t, c.QueueCancelItem(ctx, stqueue.CancelItemReq{
						Pointer:    it.ptr,
						ItemIDHash: it.hash,
						GroupID:    it.groupID,
					}))
					it.status = oracleCanceled
					canceledItemsCount++
					break
				}
			}

		default:
			// Cancel group 5 once via QueueCancelGroup (authoritative GroupScope hint).
			targetG := numGroups - 1
			if !groups[targetG].canceled {
				require.NoError(t, c.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
					GroupID:    groups[targetG].groupID,
					GroupScope: groups[targetG].scope,
				}))
				groups[targetG].canceled = true
				for _, it := range itemsByID {
					if it.groupIdx == targetG && it.status != oracleAcked {
						delete(activeLeases, it.id)
						it.status = oracleCanceled
						it.leaseToken = 0
					}
				}
			}
		}
	}

	// Ensure group 5 is canceled if random steps didn't hit the branch.
	if !groups[numGroups-1].canceled {
		g := &groups[numGroups-1]
		require.NoError(t, c.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:    g.groupID,
			GroupScope: g.scope,
		}))
		g.canceled = true
		for _, it := range itemsByID {
			if it.groupIdx == numGroups-1 && it.status != oracleAcked {
				delete(activeLeases, it.id)
				it.status = oracleCanceled
				it.leaseToken = 0
			}
		}
	}

	// Ensure we hold at least 2 confirmed active leases on sid0 before crashing origPrimary.
	for countSid0Active := func() int {
		n := 0
		for _, it := range activeLeases {
			if it.shardID == sid0 {
				n++
			}
		}
		return n
	}; countSid0Active() < 2; {
		if nextItemNum < totalItems-10 {
			enqueueOne(0, -50) // group 0 routes to sid0
		}
		seq := nextSeq
		nextSeq++
		resp, cwErr := c.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
			OwnerID:    ownerID,
			Seq:        seq,
			ClientID:   "oracle-failover-holder",
			MaxItems:   2,
			LeaseTTLMS: 3_000,
			MaxWait:    200 * time.Millisecond,
		})
		require.NoError(t, cwErr)
		for _, claimed := range resp.Items {
			id := string(claimed.ItemID)
			it := itemsByID[id]
			require.NotNil(t, it)
			require.NotEqual(t, oracleAcked, it.status)
			require.NotEqual(t, oracleCanceled, it.status)
			_, dup := activeLeases[id]
			require.False(t, dup)
			_, cErr := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: claimed.ItemIDHash,
				LeaseToken: claimed.LeaseToken,
				LeaseTTLMS: 30_000,
				ClientID:   "oracle-failover-holder",
			})
			require.NoError(t, cErr)
			it.status = oracleInProgConfirmed
			it.leaseToken = claimed.LeaseToken
			activeLeases[id] = it
		}
	}

	// Wait for survivingFollower to replicate up to origPrimary's CommittedLSN on sid0.
	queueTCPWaitUntil(t, 5*time.Second, "survivingFollower replicated sid0 before kill", func() bool {
		pQ := tc.nodes[origPrimary].QueueShard(sid0)
		fQ := tc.nodes[survivingFollower].QueueShard(sid0)
		return pQ != nil && fQ != nil && fQ.DurableLSN() >= pQ.CommittedLSN()
	})

	// Phase 3: Mid-flight fault injection — kill origPrimary, fail over to
	// survivingFollower, verify active leases survive without double-execution,
	// write new items in the new term, then restart origPrimary and verify rejoin.
	tc.stopNode(origPrimary)

	queueTCPWaitUntil(t, 10*time.Second, "all shards with dead origPrimary as primary failed over and opened", func() bool {
		curTbl := tc.coord.Table()
		for _, sid := range shardIDs {
			cur, exists := curTbl.Shard(sid)
			if !exists || cur.Primary == "" || cur.Primary == origPrimary || cur.MinCommittedTerm < cur.Term {
				return false
			}
			rep := tc.nodes[cur.Primary].Replica(sid)
			qs := tc.nodes[cur.Primary].QueueShard(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != ModePrimary ||
				qs == nil || qs.IsFenced() || qs.ReadyHub().IsResyncing() {
				return false
			}
		}
		cur0, ok0 := curTbl.Shard(sid0)
		return ok0 && cur0.Primary == survivingFollower
	})

	// Verify while active leases are held on sid0, ClaimWork on sid0 NEVER returns
	// any item currently held under an active confirmed lease.
	for range 3 {
		seq := nextSeq
		nextSeq++
		resp, cwErr := c.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
			OwnerID:    ownerID,
			Seq:        seq,
			ClientID:   "oracle-post-failover-probe",
			MaxItems:   4,
			LeaseTTLMS: 3_000,
			MaxWait:    0,
		})
		require.NoError(t, cwErr)
		for _, claimed := range resp.Items {
			id := string(claimed.ItemID)
			it := itemsByID[id]
			require.NotNil(t, it)
			_, isHeld := activeLeases[id]
			require.False(t, isHeld, "item %q was double-claimed while held under an active confirmed lease across failover", id)
			require.NotEqual(t, oracleAcked, it.status)
			require.NotEqual(t, oracleCanceled, it.status)
			_, cErr := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: claimed.ItemIDHash,
				LeaseToken: claimed.LeaseToken,
				LeaseTTLMS: 30_000,
				ClientID:   "oracle-post-failover-probe",
			})
			require.NoError(t, cErr)
			require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash: claimed.ItemIDHash,
				LeaseToken: claimed.LeaseToken,
				ClientID:   "oracle-post-failover-probe",
			}))
			it.status = oracleAcked
			it.ackedCount++
			require.Equal(t, 1, it.ackedCount)
		}
	}

	// Verify every active confirmed lease held across the crash can be extended
	// and acked on the new primary!
	for id, held := range activeLeases {
		extExp, eErr := c.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
			ItemIDHash:    held.hash,
			LeaseToken:    held.leaseToken,
			NewLeaseTTLMS: 45_000,
			ClientID:      "oracle-worker",
		})
		require.NoError(t, eErr, "active lease %s must survive failover and extend cleanly", id)
		require.Greater(t, extExp, int64(0))

		require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: held.hash,
			LeaseToken: held.leaseToken,
			ClientID:   "oracle-worker",
		}), "active lease %s must ack cleanly on new primary", id)
		held.status = oracleAcked
		held.leaseToken = 0
		held.ackedCount++
		require.Equal(t, 1, held.ackedCount)
		delete(activeLeases, id)
	}

	// Enqueue remaining items up to totalItems (150) while origPrimary is down,
	// advancing the new term's log before restarting origPrimary.
	for nextItemNum < totalItems {
		gIdx := rng.IntN(numGroups - 1) // exclude canceled group 5
		enqueueOne(gIdx, -20)
	}

	// Restart origPrimary against its surviving DataDir; wait for PacificA
	// rejoin + catchup/suffix reconciliation back into InSync.
	tc.restartNode(origPrimary)
	queueTCPWaitUntil(t, 15*time.Second, "restarted origPrimary rejoined InSync on sid0", func() bool {
		cur, exists := tc.coord.Table().Shard(sid0)
		if !exists {
			return false
		}
		for _, member := range cur.InSync {
			if member == origPrimary {
				rep := tc.nodes[origPrimary].Replica(sid0)
				return rep != nil && !rep.NeedsCatchup()
			}
		}
		return false
	})

	// Phase 4: Drain all remaining items across both shards via ClaimWork ->
	// ConfirmLease -> AckLease until BacklogSize == 0 && InProgCount == 0.
	queueTCPWaitUntil(t, 15*time.Second, "all remaining oracle items drained", func() bool {
		for _, sid := range shardIDs {
			for range 8 {
				seq := nextSeq
				nextSeq++
				resp, cwErr := c.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
					OwnerID:     ownerID,
					Seq:         seq,
					ClientID:    "oracle-drainer",
					MaxItems:    16,
					LeaseTTLMS:  5_000,
					LookaheadMS: 250,
					MaxWait:     0,
				})
				if cwErr != nil {
					return false
				}
				if len(resp.Items) == 0 {
					break
				}
				for _, claimed := range resp.Items {
					require.Equal(t, sid, stqueue.ShardIDFromLeaseToken(claimed.LeaseToken))
					id := string(claimed.ItemID)
					it, known := itemsByID[id]
					require.True(t, known, "drainer saw unknown item %q", id)
					require.NotEqual(t, oracleAcked, it.status, "double execution during drain for %q", id)
					require.NotEqual(t, oracleCanceled, it.status, "canceled item returned during drain: %q", id)

					_, cErr := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
						ItemIDHash: claimed.ItemIDHash,
						LeaseToken: claimed.LeaseToken,
						LeaseTTLMS: 15_000,
						ClientID:   "oracle-drainer",
					})
					require.NoError(t, cErr)
					require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
						ItemIDHash: claimed.ItemIDHash,
						LeaseToken: claimed.LeaseToken,
						ClientID:   "oracle-drainer",
					}))
					it.status = oracleAcked
					it.ackedCount++
					require.Equal(t, 1, it.ackedCount)
				}
			}
		}
		st, stErr := c.QueueStats(ctx)
		return stErr == nil && st.BacklogSize == 0 && st.InProgCount == 0
	})

	// Strict work conservation assertions.
	require.Len(t, itemsByID, totalItems)
	var ackedTotal, canceledTotal int
	for _, id := range itemOrder {
		it := itemsByID[id]
		switch it.status {
		case oracleAcked:
			require.Equal(t, 1, it.ackedCount, "item %s ackedCount=%d", id, it.ackedCount)
			ackedTotal++
		case oracleCanceled:
			require.Equal(t, 0, it.ackedCount, "canceled item %s must never be acked", id)
			canceledTotal++
		default:
			t.Fatalf("work conservation violation: item %s ended in status=%d (lost or stuck)", id, it.status)
		}
	}
	require.Equal(t, totalItems, ackedTotal+canceledTotal, "every enqueued item must be strictly in {acked} U {canceled}")
	require.Greater(t, ackedTotal, 0)
	require.Greater(t, canceledTotal, 0)
	require.Greater(t, requeuedCount, 0)
	require.GreaterOrEqual(t, dropTr.DroppedCount(), 3, "expected dropped ClaimWork response replay path to execute multiple times")

	finalStats, err := c.QueueStats(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), finalStats.BacklogSize)
	require.Equal(t, int64(0), finalStats.InProgCount)

	t.Logf("3-node work conservation oracle passed: total=%d acked=%d canceled=%d requeued=%d dropped_claim_replays=%d",
		totalItems, ackedTotal, canceledTotal, requeuedCount, dropTr.DroppedCount())
}

// ============================================================================
// 2. Stage 5 Mutation Gates (matches TestQueuePrereq in make statestore-lockrank)
// ============================================================================

// TestQueuePrereqMutationGates enforces all 6 Stage 5 mutation gates from
// Section 5 of stage5_implementation_plan.md. Reverting any one of these 6
// invariants must fail its corresponding subtest.
func TestQueuePrereqMutationGates(t *testing.T) {
	t.Run("SpillNeverExceedsFollowerPersistedCommit", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		const shardID uint32 = 41

		walFS := sim.NewSimFS(sim.NewRand(8801))
		coldFS := sim.NewSimFS(sim.NewRand(8802))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		openFollower := func(wFS, cFS *sim.SimFS) (*QueueShard, *wal.WAL, *wal.NodeWALCoordinator, coldqueue.ColdQueueStore) {
			w, err := wal.Open(wFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			wc := wal.NewNodeWALCoordinator(w, clk)
			coldStore, err := coldqueue.Open(coldqueue.Options{
				FS:                    cFS,
				Clock:                 clk,
				SyncIO:                true,
				PromoteThresholdBytes: 4 << 10,
				MaxStagingBytes:       128 << 10,
			})
			require.NoError(t, err)
			qs, err := OpenQueueShard(QueueShardConfig{
				ShardID:        shardID,
				VShard:         coldqueue.VShardID(shardID),
				Clock:          clk,
				WALCoord:       wc,
				ColdStore:      coldStore,
				ColdIndex:      stqueue.NewMemColdIndex(),
				StartFenced:    true,
				CommitTracking: true,
				DeferApply:     true,
				OverlayBytes:   4 << 20,
				ArenaMaxBytes:  16 << 10, // Tight arena to force repeated spills.
				MaxKHot:        2,
				MinKHot:        1,
				L0SlotMaxBytes: 1024,
			})
			require.NoError(t, err)
			return qs, w, wc, coldStore
		}

		qs, w, wc, coldStore := openFollower(walFS, coldFS)
		qs.UnfenceFollower(1)

		ptr := queueTestPtr(1, 41, 1)
		nowMS := clk.NowMS()
		payload := bytes.Repeat([]byte("S"), 2048)

		// Build 35 enqueue WAL records (70 KiB >> 16 KiB arena).
		// Commit only 1..25 and leave 26..35 replicated but UNCOMMITTED.
		const (
			committedMax = 25
			totalRecs    = 35
		)
		var prevHash uint64
		recs := make([]wal.Record, totalRecs)
		for i := range totalRecs {
			lsn := uint64(i + 1)
			rec := queueTestEnqueueRecord(
				shardID, 1, lsn, prevHash, ptr,
				fmt.Sprintf("spill-gate-%03d", i+1),
				queueTestGroupID(uint64(i+1)),
				nowMS+int64(i), nowMS+int64(i), payload,
			)
			prevHash = rec.PrefixHash
			recs[i] = rec
		}

		// Deliver batches of 5 records. Keep leaderCommittedLSN capped at committedMax.
		for off := 0; off < totalRecs; off += 5 {
			end := min(off+5, totalRecs)
			leaderCommit := min(uint64(end), uint64(committedMax))
			require.NoError(t, qs.ApplyReplicatedWithCommit(recs[off:end], leaderCommit))
			qs.NotifyPersistedCommit()

			// Invariant check at every step: cold.MaxPersistedLSN <= PersistedCommitLSN <= leaderCommit.
			coldMax := coldStore.MaxPersistedLSN()
			persisted := w.PersistedCommittedLSN(shardID)
			require.LessOrEqual(t, coldMax, persisted,
				"cold.MaxPersistedLSN (%d) must never exceed follower PersistedCommitLSN (%d)", coldMax, persisted)
			require.LessOrEqual(t, coldMax, uint64(committedMax),
				"cold.MaxPersistedLSN (%d) must never spill uncommitted records above %d", coldMax, committedMax)
		}

		// Wait until follower applier has spilled and applied all committed records 1..25.
		queueWaitUntil(t, 5*time.Second, func() {
			clk.Advance(5 * time.Millisecond)
			qs.NotifyPersistedCommit()
		}, func() bool {
			coldMax := coldStore.MaxPersistedLSN()
			persisted := w.PersistedCommittedLSN(shardID)
			require.LessOrEqual(t, coldMax, persisted)
			require.LessOrEqual(t, coldMax, uint64(committedMax))
			return qs.AppliedLSN() == committedMax && qs.LastApplyError() == nil
		}, "follower spills and applies all 25 committed records")

		require.Greater(t, qs.Table().Stats().ColdItemCount, int64(0),
			"tight-arena follower must have spilled items to cold storage")
		require.LessOrEqual(t, coldStore.MaxPersistedLSN(), w.PersistedCommittedLSN(shardID))
		require.LessOrEqual(t, coldStore.MaxPersistedLSN(), uint64(committedMax))

		// Flush staged cold blocks + checkpoint and re-verify MaxPersistedLSN > 0
		// while still strictly bounded by follower PersistedCommitLSN <= committedMax.
		ckptLSN, flushErr := qs.Shard().FlushAndCheckpoint(context.Background())
		require.NoError(t, flushErr)
		require.Greater(t, ckptLSN, uint64(0))
		require.LessOrEqual(t, ckptLSN, uint64(committedMax))
		require.Greater(t, coldStore.MaxPersistedLSN(), uint64(0),
			"coldStore.MaxPersistedLSN must advance when follower flushes spilled blocks")
		require.LessOrEqual(t, coldStore.MaxPersistedLSN(), w.PersistedCommittedLSN(shardID))
		require.LessOrEqual(t, coldStore.MaxPersistedLSN(), uint64(committedMax))
		require.NoError(t, qs.UnhealthyError())
		require.False(t, qs.NeedsCatchup())

		// Close and reopen against the exact same SimFS disks to verify clean
		// recovery without quarantine and preserving the spill <= persisted invariant.
		require.NoError(t, qs.Close())
		require.NoError(t, wc.Close())

		qs2, w2, wc2, coldStore2 := openFollower(walFS, coldFS)
		t.Cleanup(func() {
			_ = qs2.Close()
			_ = wc2.Close()
		})
		require.False(t, qs2.NeedsCatchup(), "recovered follower must not quarantine when cold.MaxPersistedLSN <= PersistedCommitLSN")
		require.NoError(t, qs2.UnhealthyError())
		require.LessOrEqual(t, coldStore2.MaxPersistedLSN(), w2.PersistedCommittedLSN(shardID))
		require.LessOrEqual(t, coldStore2.MaxPersistedLSN(), uint64(committedMax))
		require.Equal(t, uint64(committedMax), qs2.AppliedLSN())
		require.Equal(t, int64(committedMax), qs2.Table().Stats().BacklogSize)
	})

	t.Run("ReadyHubResyncAfterFailover", func(t *testing.T) {
		tc := newQueueTCPCluster(t, 3, 1, 2)
		ctx := context.Background()
		c := tc.client

		shardIDs := c.QueueShardIDs()
		require.Len(t, shardIDs, 1)
		sid := shardIDs[0]

		tbl := tc.coord.Table()
		sr, ok := tbl.Shard(sid)
		require.True(t, ok)
		origPrimary := sr.Primary
		var survivingFollower string
		for _, r := range sr.InSync {
			if r != origPrimary {
				survivingFollower = r
				break
			}
		}
		require.NotEmpty(t, survivingFollower)

		groupScope := findQueueGroupForShard(t, tbl, sid, 4201)
		ptr0 := makeQueuePointerForGroup(groupScope, 1, 10)
		ptr1 := makeQueuePointerForGroup(groupScope, 2, 20)
		nowMS := tc.clk.NowMS()

		// Enqueue 5 immediately due hot items (3 on ptr0, 2 on ptr1).
		const totalItems = 5
		expectedIDs := make(map[string]bool, totalItems)
		for i := range totalItems {
			id := fmt.Sprintf("resync-gate-item-%d", i)
			expectedIDs[id] = true
			ptr := ptr0
			if i >= 3 {
				ptr = ptr1
			}
			_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(id),
				GroupID: testBytes16(byte(0x10 + i)),
				AtMS:    nowMS - 100 + int64(i),
				Payload: []byte("resync-payload"),
			})
			require.NoError(t, err)
		}

		// Wait for survivingFollower to apply all committed records while acting as follower.
		pQ := tc.nodes[origPrimary].QueueShard(sid)
		fQ := tc.nodes[survivingFollower].QueueShard(sid)
		require.NotNil(t, pQ)
		require.NotNil(t, fQ)
		targetCommit := pQ.CommittedLSN()
		queueTCPWaitUntil(t, 5*time.Second, "follower applied all enqueued items", func() bool {
			return fQ.AppliedLSN() >= targetCommit
		})

		// While acting as follower (replicaOnly == true), ReadyHub was NEVER notified.
		require.False(t, fQ.ReadyHub().HasDueWork(tc.clk.NowMS(), 0),
			"follower ReadyHub must stay empty while replicaOnly is true")

		// Start controller on survivingFollower and crash origPrimary.
		ctrl := NewController(tc.coord, tc.nodes[survivingFollower].ControllerConfig(ControllerConfig{
			Clock:         tc.clk,
			LeaseTTL:      600 * time.Millisecond,
			MaxDrift:      50 * time.Millisecond,
			NodeDeadAfter: 400 * time.Millisecond,
			StepInterval:  50 * time.Millisecond,
		}))
		ctrl.Start(ctx)
		t.Cleanup(ctrl.Stop)

		tc.stopNode(origPrimary)

		// Wait for promotion AND automatic D6 ReadyHub resync completion.
		queueTCPWaitUntil(t, 10*time.Second, "follower promoted and ReadyHub resynced", func() bool {
			cur, exists := tc.coord.Table().Shard(sid)
			if !exists || cur.Primary != survivingFollower || cur.MinCommittedTerm < cur.Term {
				return false
			}
			rep := tc.nodes[survivingFollower].Replica(sid)
			return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary &&
				!fQ.IsFenced() && !fQ.ReadyHub().IsResyncing()
		})

		require.False(t, fQ.ReadyHub().IsResyncing())
		require.True(t, fQ.ReadyHub().HasDueWork(tc.clk.NowMS(), 0),
			"post-promotion ReadyHub must automatically contain pre-existing due pointers")

		// Immediately claim all 5 pre-existing items via QueueClaimWork(MaxWait: 0)
		// (proving a skipped resync would immediately fail with 0 items returned!).
		claimedIDs := make(map[string]bool, totalItems)
		for range 4 {
			if len(claimedIDs) == totalItems {
				break
			}
			resp, err := c.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
				ClientID:   "resync-verifier",
				MaxItems:   10,
				LeaseTTLMS: 5_000,
				MaxWait:    0,
			})
			require.NoError(t, err)
			require.NotEmpty(t, resp.Items, "QueueClaimWork(MaxWait=0) must immediately discover resynced items")
			for _, it := range resp.Items {
				claimedIDs[string(it.ItemID)] = true
				_, err = c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					LeaseTTLMS: 10_000,
					ClientID:   "resync-verifier",
				})
				require.NoError(t, err)
				require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "resync-verifier",
				}))
			}
		}
		require.Equal(t, expectedIDs, claimedIDs)
	})

	t.Run("TransientArenaFullNeverMarksDiverged", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		const shardID uint32 = 43

		qs, w, _ := openTestQueueShard(t, clk, shardID, 8830, false, func(cfg *QueueShardConfig) {
			cfg.StartFenced = true
			cfg.CommitTracking = true
			cfg.DeferApply = true
			cfg.OverlayBytes = 4 << 20
			cfg.ArenaMaxBytes = 12 << 10 // Very tight arena to force transient ErrArenaFull.
			cfg.MaxKHot = 2
			cfg.MinKHot = 1
			cfg.L0SlotMaxBytes = 1024
		})
		qs.UnfenceFollower(1)

		follower := NewFollower(shardID, qs, clk)
		follower.SetWAL(w)
		follower.UpdateMembership(1, 1)

		ptr := queueTestPtr(1, 43, 1)
		nowMS := clk.NowMS()
		payload := bytes.Repeat([]byte("A"), 2048)

		const totalRecs = 36
		var prevHash uint64
		for i := range totalRecs {
			lsn := uint64(i + 1)
			rec := queueTestEnqueueRecord(
				shardID, 1, lsn, prevHash, ptr,
				fmt.Sprintf("arena-div-%03d", i+1),
				queueTestGroupID(uint64(i+1)),
				nowMS+int64(i), nowMS+int64(i), payload,
			)
			ack := follower.HandleBatch(ReplBatchMsg{
				ShardID:            shardID,
				Epoch:              1,
				Term:               1,
				PrevLSN:            lsn - 1,
				PrevPrefixHash:     prevHash,
				LeaderCommittedLSN: lsn,
				Records:            []wal.Record{rec},
			})
			prevHash = rec.PrefixHash

			require.True(t, ack.OK, "Follower.HandleBatch must keep acking under transient ErrArenaFull (lsn=%d, err=%s)", lsn, ack.ErrMsg)
			require.False(t, follower.NeedsCatchup(), "transient ErrArenaFull must never set NeedsCatchup")
			require.False(t, follower.HasFatalDivergence(), "transient ErrArenaFull must never set applyDiverged")
			require.False(t, qs.NeedsCatchup())
			require.NoError(t, qs.UnhealthyError())
		}

		// Also send a commit heartbeat (Records == nil) while pressured.
		hbAck := follower.HandleBatch(ReplBatchMsg{
			ShardID:            shardID,
			Epoch:              1,
			Term:               1,
			PrevLSN:            totalRecs,
			PrevPrefixHash:     prevHash,
			LeaderCommittedLSN: totalRecs,
		})
		require.True(t, hbAck.OK, "heartbeat must ack cleanly: err=%s", hbAck.ErrMsg)
		require.False(t, follower.NeedsCatchup())
		require.False(t, follower.HasFatalDivergence())
		require.NoError(t, qs.UnhealthyError())

		// Wait for off-ack-path applier to persist + spill + apply all 36 records.
		queueWaitUntil(t, 5*time.Second, func() {
			clk.Advance(5 * time.Millisecond)
			qs.NotifyPersistedCommit()
		}, func() bool {
			return qs.AppliedLSN() == totalRecs && qs.LastApplyError() == nil && !qs.HasPendingApply()
		}, "follower applier catches up after transient ErrArenaFull")

		require.Greater(t, qs.Table().Stats().ColdItemCount, int64(0),
			"follower must have spilled to cold storage to relieve ErrArenaFull")
		require.False(t, follower.NeedsCatchup())
		require.False(t, follower.HasFatalDivergence())
		require.NoError(t, qs.UnhealthyError())

		// Clean promotion: FlushPendingReplicatedContext + Unfence(2) + verify reads/claims work.
		require.NoError(t, qs.FlushPendingReplicatedContext(ctx))
		qs.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
			qs.SetCommittedLSN(rec.LSN)
			return nil
		}))
		qs.Unfence(2)
		queueWaitUntil(t, 2*time.Second, func() {
			clk.Advance(2 * time.Millisecond)
		}, func() bool {
			return !qs.IsFenced() && !qs.ReadyHub().IsResyncing()
		}, "promoted shard unfenced and resynced")

		var claimedCount int
		require.NoError(t, qs.WithTable(func(qt *stqueue.Table) error {
			resp, err := qt.ClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    2,
				LookaheadMS: 5_000,
				LeaseTTLMS:  10_000,
				ClientID:    "promoted-worker",
			})
			if err != nil {
				return err
			}
			claimedCount = len(resp.Items)
			return nil
		}))
		require.Equal(t, 2, claimedCount)
	})

	t.Run("LeaseTokenPrefixRequiredForRouting", func(t *testing.T) {
		tc := newQueueTCPCluster(t, 3, 2, 2)
		ctx := context.Background()
		c := tc.client

		shardIDs := c.QueueShardIDs()
		require.Len(t, shardIDs, 2)
		tbl := tc.coord.Table()

		claimedByShard := make(map[uint32]stqueue.ClaimedItem, len(shardIDs))
		for i, sid := range shardIDs {
			scope := findQueueGroupForShard(t, tbl, sid, uint64(4400+i))
			ptr := makeQueuePointerForGroup(scope, 1, uint64(50+i))
			_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "prefix-gate-s%d", sid),
				GroupID: testBytes16(byte(0x40 + i)),
				AtMS:    tc.clk.NowMS() - 100,
				Payload: []byte("prefix-check"),
			})
			require.NoError(t, err)

			resp, err := c.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
				ClientID:   "prefix-worker",
				MaxItems:   2,
				LeaseTTLMS: 10_000,
				MaxWait:    500 * time.Millisecond,
			})
			require.NoError(t, err)
			require.Len(t, resp.Items, 1)

			it := resp.Items[0]
			require.Equal(t, sid, stqueue.ShardIDFromLeaseToken(it.LeaseToken),
				"LeaseToken top 20 bits must carry shardID %d", sid)
			sr, ok := tbl.RouteQueueLease(it.LeaseToken)
			require.True(t, ok, "RouteQueueLease must route prefixed LeaseToken")
			require.Equal(t, sid, sr.ShardID)
			claimedByShard[sid] = it
		}

		const low44Mask = (uint64(1) << 44) - 1
		for sid, it := range claimedByShard {
			// Stripping the top-20-bit shardID prefix MUST fail routing, ConfirmLease, and AckLease.
			stripped := it.LeaseToken & low44Mask
			require.NotZero(t, stripped, "low 44-bit sequence must be non-zero")
			require.Equal(t, uint32(0), stqueue.ShardIDFromLeaseToken(stripped))

			_, ok := tbl.RouteQueueLease(stripped)
			require.False(t, ok, "RouteQueueLease must reject LeaseToken with stripped shardID prefix")

			_, confErr := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: stripped,
				LeaseTTLMS: 10_000,
				ClientID:   "prefix-worker",
			})
			require.Error(t, confErr, "QueueConfirmLease must fail when shardID prefix is stripped")
			require.ErrorIs(t, confErr, ErrShardNotFound)

			ackErr := c.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: stripped,
				ClientID:   "prefix-worker",
			})
			require.Error(t, ackErr, "QueueAckLease must fail when shardID prefix is stripped")
			require.ErrorIs(t, ackErr, ErrShardNotFound)

			// Swapping in the OTHER shard's prefix must route to the wrong shard and fail ErrInvalidLease.
			otherSID := shardIDs[0]
			if otherSID == sid {
				otherSID = shardIDs[1]
			}
			wrongShardTok := stqueue.LeaseTokenPrefixForShard(otherSID) | stripped
			_, wrongConfErr := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: wrongShardTok,
				LeaseTTLMS: 10_000,
				ClientID:   "prefix-worker",
			})
			require.ErrorIs(t, wrongConfErr, stqueue.ErrInvalidLease)

			// Original properly prefixed LeaseToken still succeeds cleanly.
			exp, err := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				LeaseTTLMS: 10_000,
				ClientID:   "prefix-worker",
			})
			require.NoError(t, err)
			require.Greater(t, exp, int64(0))
			require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				ClientID:   "prefix-worker",
			}))
		}
	})

	t.Run("ClaimWorkHonorsDeadlineMargin", func(t *testing.T) {
		// 1. Direct RunClaimWork on an empty shard with tight 150ms context deadline.
		clk := sys.NewRealClock()
		qs, _, _ := openTestQueueShard(t, sim.NewSimClock(time.Unix(1_766_000_000, 0)), 45, 8850, false, func(cfg *QueueShardConfig) {
			cfg.Clock = clk
			cfg.StartFenced = false
			cfg.CommitTracking = false
			cfg.DeferApply = false
		})
		qs.Unfence(1)
		queueTCPWaitUntil(t, 2*time.Second, "direct shard resynced", func() bool {
			return !qs.IsFenced() && !qs.ReadyHub().IsResyncing()
		})

		dlCtx, dlCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer dlCancel()
		dl, hasDL := dlCtx.Deadline()
		require.True(t, hasDL)

		start := time.Now()
		resp, err := stqueue.RunClaimWork(dlCtx, stqueue.ClaimWorkDeps{
			Clock:     clk,
			Hub:       qs.ReadyHub(),
			WithTable: qs.WithTable,
			FenceCh:   qs.FenceCh(),
			Margin:    stqueue.DefaultClaimWorkMargin, // 25ms
		}, stqueue.ClaimWorkReq{
			ClientID: "margin-direct",
			MaxItems: 4,
			MaxWait:  2 * time.Second,
		})
		returnedAt := time.Now()
		require.NoError(t, err, "RunClaimWork must stop before ctx deadline instead of returning DeadlineExceeded")
		require.Empty(t, resp.Items)
		require.True(t, returnedAt.Before(dl),
			"RunClaimWork must return before context deadline (elapsed=%v, remaining=%v)", returnedAt.Sub(start), dl.Sub(returnedAt))

		// 2. End-to-end TCP QueueClaimWork on an empty cluster shard with 150ms deadline.
		tc := newQueueTCPCluster(t, 3, 1, 2)
		sid := tc.client.QueueShardIDs()[0]

		wireCtx, wireCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer wireCancel()
		wireDL, _ := wireCtx.Deadline()
		wireStart := time.Now()

		wireResp, wireErr := tc.client.QueueClaimWork(wireCtx, sid, stqueue.ClaimWorkReq{
			ClientID: "margin-tcp",
			MaxItems: 4,
			MaxWait:  2 * time.Second,
		})
		wireReturnedAt := time.Now()
		require.NoError(t, wireErr, "QueueClaimWork over TCP must return cleanly before 150ms ctx deadline")
		require.Empty(t, wireResp.Items)
		require.True(t, wireReturnedAt.Before(wireDL),
			"QueueClaimWork must leave headroom before ctx deadline (elapsed=%v, remaining=%v)",
			wireReturnedAt.Sub(wireStart), wireDL.Sub(wireReturnedAt))
	})

	t.Run("NowMSMonotonicClampAcrossTermFailover", func(t *testing.T) {
		ctx := context.Background()
		baseTime := time.Unix(1_766_000_000, 0)
		baseMS := baseTime.UnixMilli()

		// Node A's clock is +10 seconds AHEAD of Node B's clock.
		clkCoord := sim.NewSimClock(baseTime)
		clkA := sim.NewSimClock(baseTime.Add(10 * time.Second))
		clkB := sim.NewSimClock(baseTime)

		coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:      clkCoord,
			LeaderID:   "mem-leader",
			LeaderAddr: "mem-leader",
			LeaseTTL:   5 * time.Second,
			MaxDrift:   100 * time.Millisecond,
		})
		t.Cleanup(func() { _ = coord.Close() })

		tbl, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{
				{ID: "nodeA", Addr: "nodeA:9000", AZ: "az-a", BootID: "boot-A", Voter: true},
				{ID: "nodeB", Addr: "nodeB:9000", AZ: "az-b", BootID: "boot-B", Voter: true},
			},
			RF:             2,
			NumQueueShards: 1,
		})
		require.NoError(t, err)
		require.Len(t, tbl.QueueShardIDs, 1)
		sid := tbl.QueueShardIDs[0]
		sr, ok := tbl.Shard(sid)
		require.True(t, ok)

		// Assign the +10s clock to the initial primary and the lagging clock (baseTime) to the follower.
		primaryID := sr.Primary
		followerID := "nodeB"
		if primaryID == "nodeB" {
			followerID = "nodeA"
		}

		mt := NewMemTransport(clkCoord)

		qsA, _, wcA := openTestQueueShard(t, clkA, sid, 8861, false, nil)
		qsB, wB, wcB := openTestQueueShard(t, clkB, sid, 8862, false, nil)

		repA, err := NewReplica(ReplicaConfig{
			ShardID:     sid,
			Kind:        ShardKindQueue,
			NodeID:      primaryID,
			BootID:      tbl.Nodes[primaryID].BootID,
			SelfAddr:    primaryID + ":9000",
			Clock:       clkA,
			WALCoord:    wcA,
			Coordinator: coord,
			Transport:   mt.Client(primaryID + ":9000"),
			Store:       qsA,
		})
		require.NoError(t, err)
		t.Cleanup(repA.Stop)
		mt.Register(primaryID+":9000", repA.HandleRPC)

		repB, err := NewReplica(ReplicaConfig{
			ShardID:     sid,
			Kind:        ShardKindQueue,
			NodeID:      followerID,
			BootID:      tbl.Nodes[followerID].BootID,
			SelfAddr:    followerID + ":9000",
			Clock:       clkB,
			WALCoord:    wcB,
			Coordinator: coord,
			Transport:   mt.Client(followerID + ":9000"),
			Store:       qsB,
		})
		require.NoError(t, err)
		t.Cleanup(repB.Stop)
		mt.Register(followerID+":9000", repB.HandleRPC)

		require.NoError(t, repB.ApplyTable(ctx, tbl))
		require.NoError(t, repA.ApplyTable(ctx, tbl))
		repA.OnReportAck(clkA.MonoNow(), 30*time.Second, clkA.NowMS())
		repB.OnReportAck(clkB.MonoNow(), 30*time.Second, clkB.NowMS())

		queueWaitUntil(t, 5*time.Second, func() {
			clkA.Advance(1 * time.Millisecond)
			clkB.Advance(1 * time.Millisecond)
			clkCoord.Advance(1 * time.Millisecond)
		}, func() bool {
			cur, exists := coord.Table().Shard(sid)
			return exists && cur.MinCommittedTerm >= cur.Term && repA.IsOpen() && !qsA.IsFenced()
		}, "Node A open as primary in term 1")

		nodeAFloorMS := clkA.NowMS() // >= baseMS + 10_000
		require.GreaterOrEqual(t, nodeAFloorMS, baseMS+10_000)
		require.Less(t, clkB.NowMS(), baseMS+5_000, "Node B clock must still lag Node A by ~10s")

		ptr := queueTestPtr(1, 46, 1)

		// On Node A (+10s clock): enqueue two items, claim & confirm lease on item-1
		// with TTL=5s (stamped at >= T + 10s + 5s).
		var item1Hash stqueue.ItemKey
		var item1Tok uint64
		var item1ConfExp int64
		require.NoError(t, qsA.WithTable(func(qt *stqueue.Table) error {
			e1, opErr := qt.Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("skew-leased-1"),
				GroupID: queueTestGroupID(1),
				AtMS:    nodeAFloorMS - 100,
				Payload: []byte("lease-from-nodeA"),
			})
			if opErr != nil {
				return opErr
			}
			item1Hash = e1.ItemIDHash
			if _, opErr := qt.Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("skew-ready-2"),
				GroupID: queueTestGroupID(2),
				AtMS:    nodeAFloorMS - 50,
				Payload: []byte("ready-for-nodeB"),
			}); opErr != nil {
				return opErr
			}
			cl, opErr := qt.ClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    1,
				Provisional: true,
				LeaseTTLMS:  2_000,
				ClientID:    "worker-A",
			})
			if opErr != nil {
				return opErr
			}
			require.Len(t, cl.Items, 1)
			item1Tok = cl.Items[0].LeaseToken
			item1ConfExp, opErr = qt.ConfirmLeaseWithExpiry(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: item1Hash,
				LeaseToken: item1Tok,
				LeaseTTLMS: 5_000,
				ClientID:   "worker-A",
			})
			return opErr
		}))
		require.GreaterOrEqual(t, item1ConfExp, nodeAFloorMS+5_000,
			"Node A confirmed lease expiry must reflect T + 10s + 5s")

		// Wait for Node B to replicate and apply every committed record from Node A.
		committedTerm1 := qsA.CommittedLSN()
		queueWaitUntil(t, 5*time.Second, func() {
			clkA.Advance(1 * time.Millisecond)
			clkB.Advance(1 * time.Millisecond)
			qsB.NotifyPersistedCommit()
		}, func() bool {
			return qsB.AppliedLSN() >= committedTerm1
		}, "Node B applied all Term 1 records from Node A")

		// Transfer primary from Node A to Node B (Term 2).
		curTbl := coord.Table()
		curSR, ok := curTbl.Shard(sid)
		require.True(t, ok)
		tbl2, err := coord.Propose(ctx, Command{
			Type:            CmdTransferPrimary,
			ShardID:         sid,
			ExpectedEpoch:   curSR.Epoch,
			ExpectedTerm:    curSR.Term,
			ProposerNodeID:  primaryID,
			ProposerBootID:  curSR.PrimaryBootID,
			CandidateBootID: curTbl.Nodes[followerID].BootID,
			FromNode:        primaryID,
			ToNode:          followerID,
		})
		require.NoError(t, err)
		require.NoError(t, repA.ApplyTable(ctx, tbl2))
		require.NoError(t, repB.ApplyTable(ctx, tbl2))
		repB.OnReportAck(clkB.MonoNow(), 30*time.Second, clkB.NowMS())

		queueWaitUntil(t, 5*time.Second, func() {
			clkA.Advance(1 * time.Millisecond)
			clkB.Advance(1 * time.Millisecond)
			clkCoord.Advance(1 * time.Millisecond)
		}, func() bool {
			cur, exists := coord.Table().Shard(sid)
			return exists && cur.Primary == followerID && cur.MinCommittedTerm >= cur.Term &&
				repB.Mode() == ModePrimary && repB.IsOpen() && !qsB.IsFenced() && !qsB.ReadyHub().IsResyncing()
		}, "Node B promoted to primary in term 2")

		// Verify Node B's local clock is STILL ~10s behind Node A's applied timestamp!
		require.Less(t, clkB.NowMS(), nodeAFloorMS-5_000,
			"Node B SimClock must remain behind Node A's lastAppliedNowMS during skew assertions")

		// On Node B (lagging clock):
		// 1. Scavenge must keep Node A's confirmed lease intact.
		// 2. ClaimBatch on item-2 must clamp NowMS >= nodeAFloorMS so LeaseExpiresAtMS >= nodeAFloorMS + 3_000.
		// 3. ExtendLease on item-1 with 6s TTL must stamp >= nodeAFloorMS + 6_000 (never regressing to T + 6s!).
		// 4. Enqueue a new item-3 on Node B and verify every term-2 WAL mutation stamps NowMS >= nodeAFloorMS.
		var item2Claim stqueue.ClaimedItem
		var item1ExtExp int64
		require.NoError(t, qsB.WithTable(func(qt *stqueue.Table) error {
			scavResp, opErr := qt.Scavenge(ctx, stqueue.ScavengeReq{})
			if opErr != nil {
				return opErr
			}
			require.Equal(t, 0, scavResp.Requeued, "confirmed lease from Node A must not be prematurely scavenged")

			cl2, opErr := qt.ClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    2,
				LookaheadMS: 20_000,
				LeaseTTLMS:  3_000,
				ClientID:    "worker-B",
			})
			if opErr != nil {
				return opErr
			}
			require.Len(t, cl2.Items, 1)
			item2Claim = cl2.Items[0]

			item1ExtExp, opErr = qt.ExtendLeaseWithExpiry(ctx, stqueue.ExtendLeaseReq{
				ItemIDHash:    item1Hash,
				LeaseToken:    item1Tok,
				NewLeaseTTLMS: 6_000,
				ClientID:      "worker-A",
			})
			if opErr != nil {
				return opErr
			}

			_, opErr = qt.Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("skew-post-failover-3"),
				GroupID: queueTestGroupID(3),
				AtMS:    clkB.NowMS(),
				Payload: []byte("written-on-lagging-nodeB"),
			})
			return opErr
		}))

		require.GreaterOrEqual(t, item2Claim.LeaseExpiresAtMS, nodeAFloorMS+3_000,
			"Node B claim LeaseExpiresAtMS (%d) must be clamped >= nodeAFloorMS+3000 (%d), not lagging clock %d",
			item2Claim.LeaseExpiresAtMS, nodeAFloorMS+3_000, clkB.NowMS()+3_000)
		require.GreaterOrEqual(t, item1ExtExp, nodeAFloorMS+6_000,
			"Node B ExtendLease expiry (%d) must never regress below nodeAFloorMS+6000 (%d)",
			item1ExtExp, nodeAFloorMS+6_000)
		require.Greater(t, item1ExtExp, item1ConfExp,
			"extending a 5s lease to 6s across clock skew must advance, not regress, LeaseExpiresAtMS")

		// Inspect every Term 2 WAL record written by Node B and verify zero stamped NowMS < nodeAFloorMS
		// and every ExtendLease stamped LeaseExpiresAtMS >= nodeAFloorMS + 6_000.
		term2MutsChecked := 0
		term2ExtendsChecked := 0
		err = wB.ReplayShard(sid, 1, func(rec wal.Record) error {
			if rec.Term < 2 || rec.Type != wal.RecQueueOp {
				return nil
			}
			muts, decErr := stqueue.DecodeMutations(nil, rec.Payload)
			if decErr != nil {
				return decErr
			}
			for _, m := range muts {
				if m.NowMS > 0 {
					term2MutsChecked++
					require.GreaterOrEqual(t, m.NowMS, nodeAFloorMS,
						"Node B WAL op=%d stamped NowMS=%d < lastAppliedNowMS=%d", m.Op, m.NowMS, nodeAFloorMS)
				}
				if m.Op == stqueue.OpExtendLease {
					term2ExtendsChecked++
					require.GreaterOrEqual(t, m.LeaseExpiresAt, nodeAFloorMS+6_000,
						"Node B WAL ExtendLease stamped LeaseExpiresAt=%d < %d", m.LeaseExpiresAt, nodeAFloorMS+6_000)
				}
			}
			return nil
		})
		require.NoError(t, err)
		require.GreaterOrEqual(t, term2MutsChecked, 2, "expected at least 2 Term 2 WAL mutations with clamped NowMS")
		require.Equal(t, 1, term2ExtendsChecked, "expected 1 Term 2 ExtendLease WAL mutation")
	})
}

// ============================================================================
// 3. Cold-Wheel Failover Backlog Drain
// ============================================================================

// TestQueueClusterColdWheelFailoverBacklogDrain builds a 3-node SimFS cluster
// with ODirectFIFOWheelStore and tight ArenaMaxBytes + L0SlotMaxBytes, spills
// 500 future-scheduled items into the cold wheel on both primary and follower,
// kills the primary, promotes the follower, advances SimClock past the items'
// due time so all 500 cold-wheel items become simultaneously due, and measures
// wall-clock time to promote (bounded by CascadeBudget) and drain 100% of items
// via ClaimWork + ConfirmLease + AckLease against the < 2s cron backlog target.
func TestQueueClusterColdWheelFailoverBacklogDrain(t *testing.T) {
	tc := newQueueSimTestCluster(t, queueSimClusterOpts{
		numNodes:       3,
		numQueueShards: 1,
		rf:             2,
		useMemColdIdx:  true,
		tableOpts: func(_ string, _ uint32) stqueue.TableOptions {
			return stqueue.TableOptions{
				OverlayBytes:   4 << 20,
				ArenaMaxBytes:  4 << 20, // Small arena (4 MiB; each hot item uses one 4 KiB slab chunk).
				MaxKHot:        16,
				MinKHot:        4,
				L0SlotMaxBytes: 512,
			}
		},
	})

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 1)
	sid := tbl.QueueShardIDs[0]
	sr, ok := tbl.Shard(sid)
	require.True(t, ok)
	origPrimary := sr.Primary
	var survivingFollower string
	for _, r := range sr.InSync {
		if r != origPrimary {
			survivingFollower = r
			break
		}
	}
	require.NotEmpty(t, survivingFollower)

	tc.startControllerOn(survivingFollower)

	primaryQS := tc.nodes[origPrimary].QueueShard(sid)
	followerQS := tc.nodes[survivingFollower].QueueShard(sid)
	require.NotNil(t, primaryQS)
	require.NotNil(t, followerQS)

	const (
		numPtrs    = 8
		totalItems = 500
	)
	ptrs := findQueuePointersForShard(t, tbl, sid, numPtrs)
	nowMS := tc.clk.NowMS()
	// Schedule well beyond L0MaxHorizonMS (60s) so every item enters farFuture ->
	// cold wheel even as SimClock advances slightly during tight-arena enqueues.
	dueAtMS := nowMS + stqueue.L0MaxHorizonMS + 120_000
	payload := bytes.Repeat([]byte("W"), 256)

	expectedIDs := make(map[string]bool, totalItems)
	for i := range totalItems {
		id := fmt.Sprintf("coldwheel-cron-%04d", i)
		expectedIDs[id] = true
		ptr := ptrs[i%numPtrs]
		tc.waitUntil(5*time.Second, fmt.Sprintf("enqueue cold-wheel item %s under tight arena", id), func() bool {
			err := primaryQS.WithTable(func(qt *stqueue.Table) error {
				_, opErr := qt.Enqueue(tc.ctx, stqueue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(id),
					GroupID: queueTestGroupID(uint64(5000 + i)),
					AtMS:    dueAtMS + int64((i%4)*1000) + int64(i%250),
					Payload: payload,
				})
				return opErr
			})
			if err == nil {
				return true
			}
			// Under tight ArenaMaxBytes (64 KiB), let commitPersistLoop persist
			// commits and spill far-future items to the cold wheel, then retry.
			if errors.Is(err, stqueue.ErrArenaFull) || errors.Is(err, stqueue.ErrOverlayFull) {
				tc.clk.Advance(30 * time.Millisecond)
				primaryQS.NotifyPersistedCommit()
				followerQS.NotifyPersistedCommit()
				return false
			}
			require.NoError(t, err)
			return false
		})
		if i%30 == 29 {
			tc.clk.Advance(30 * time.Millisecond)
			primaryQS.NotifyPersistedCommit()
		}
	}

	targetCommitted := primaryQS.CommittedLSN()
	tc.waitUntil(10*time.Second, "follower replicated and applied all 500 future items", func() bool {
		followerQS.NotifyPersistedCommit()
		return followerQS.AppliedLSN() >= targetCommitted &&
			followerQS.LastApplyError() == nil &&
			!followerQS.HasPendingApply()
	})

	// Persist commit watermark up to targetCommitted and flush/reclaim WAL on
	// both primary and follower so all 500 far-future items are physically
	// spilled into ODirectFIFOWheelStore's cold wheel before failover.
	require.NoError(t, primaryQS.Shard().PersistCommit(targetCommitted))
	require.NoError(t, followerQS.Shard().PersistCommit(targetCommitted))
	require.NoError(t, primaryQS.ReclaimWALContext(tc.ctx))
	require.NoError(t, followerQS.ReclaimWALContext(tc.ctx))

	sumColdWheel := func(qs *QueueShard) int64 {
		var sum int64
		for _, ps := range qs.Table().ListPointers(stqueue.ScopePath{}, 0) {
			sum += ps.ColdWheelCount
		}
		return sum
	}

	followerStatsBefore := followerQS.Table().Stats()
	followerColdWheelBefore := sumColdWheel(followerQS)
	require.Greater(t, followerStatsBefore.ColdItemCount, int64(0),
		"follower must hold spilled items in cold storage before failover")
	require.Equal(t, int64(totalItems), followerColdWheelBefore,
		"expected all %d future items spilled to follower's cold wheel (stats=%+v)", totalItems, followerStatsBefore)

	// Kill primary and promote survivingFollower.
	tc.stopNode(origPrimary)
	tc.waitUntil(10*time.Second, "survivingFollower promoted to primary with cold-wheel backlog", func() bool {
		cur, exists := tc.coord.Table().Shard(sid)
		if !exists || cur.Primary != survivingFollower || cur.MinCommittedTerm < cur.Term {
			return false
		}
		rep := tc.nodes[survivingFollower].Replica(sid)
		return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary &&
			!followerQS.IsFenced() && !followerQS.ReadyHub().IsResyncing()
	})

	require.Equal(t, int64(totalItems), sumColdWheel(followerQS),
		"promoted primary must retain all %d cold-wheel items before due time", totalItems)

	// Failover is complete; stop Controller before jumping SimClock by +75s so
	// the synthetic clock jump does not declare survivingFollower dead, and
	// immediately renew survivingFollower's primary lease at the advanced clock.
	tc.ctrl.Stop()

	// Advance SimClock past dueAtMS + 500ms so all 500 cold-wheel items become
	// simultaneously due (midnight cron backlog).
	tc.clk.Advance(time.Duration(stqueue.L0MaxHorizonMS+125_000) * time.Millisecond)
	_, err := tc.nodes[survivingFollower].SendReport(tc.ctx)
	require.NoError(t, err, "renew survivingFollower primary lease at advanced SimClock")

	// Attach a cluster Client over MemTransport to exercise full RPC ClaimWork + Confirm + Ack.
	client, err := NewClient(ClientConfig{
		Transport:    tc.mt.Client("coldwheel-drain-client"),
		Coordinator:  tc.coord,
		Clock:        sys.NewRealClock(),
		MaxRetries:   8,
		RetryBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)

	drainCtx, drainCancel := context.WithTimeout(tc.ctx, 10*time.Second)
	defer drainCancel()
	drainStart := time.Now()
	var (
		drainedMu  sync.Mutex
		drainedIDs = make(map[string]bool, totalItems)
		drainErr   error
		clkMu      sync.Mutex
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		drainedMu.Lock()
		if drainErr == nil {
			drainErr = err
		}
		drainedMu.Unlock()
		drainCancel()
	}

	// Drain all 500 cold-wheel items concurrently across 8 worker loops (matching
	// production scanner workers and exercising WAL group commit under -race).
	const workers = 8
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(workerIdx int) {
			defer wg.Done()
			ownerID := testBytes16(byte(0xC0 + workerIdx))
			clientID := fmt.Sprintf("coldwheel-drainer-%d", workerIdx)
			var seq uint64 = 1
			for {
				drainedMu.Lock()
				done := len(drainedIDs) >= totalItems || drainErr != nil
				drainedMu.Unlock()
				if done || drainCtx.Err() != nil {
					return
				}

				resp, cwErr := client.QueueClaimWork(drainCtx, sid, stqueue.ClaimWorkReq{
					OwnerID:    ownerID,
					Seq:        seq,
					ClientID:   clientID,
					MaxItems:   32,
					LeaseTTLMS: 10_000,
					MaxWait:    0,
				})
				seq++
				if cwErr != nil {
					if drainCtx.Err() != nil {
						return
					}
					recordErr(cwErr)
					return
				}
				if len(resp.Items) == 0 {
					// Tick SimClock so queueLeaderLoop runs its bounded PromoteDue pass
					// and keep survivingFollower's lease fresh across ticks.
					clkMu.Lock()
					tc.clk.Advance(50 * time.Millisecond)
					_, _ = tc.nodes[survivingFollower].SendReport(drainCtx)
					clkMu.Unlock()
					time.Sleep(1 * time.Millisecond)
					continue
				}
				for _, it := range resp.Items {
					if gotSID := stqueue.ShardIDFromLeaseToken(it.LeaseToken); gotSID != sid {
						recordErr(fmt.Errorf("unexpected shardID %d in lease token (want %d)", gotSID, sid))
						return
					}
					id := string(it.ItemID)
					drainedMu.Lock()
					if drainedIDs[id] {
						drainedMu.Unlock()
						recordErr(fmt.Errorf("duplicate drain of cold-wheel item %q", id))
						return
					}
					drainedIDs[id] = true
					drainedMu.Unlock()

					if _, cErr := client.QueueConfirmLease(drainCtx, stqueue.ConfirmLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
						LeaseTTLMS: 15_000,
						ClientID:   clientID,
					}); cErr != nil {
						recordErr(cErr)
						return
					}
					if aErr := client.QueueAckLease(drainCtx, stqueue.AckLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
						ClientID:   clientID,
					}); aErr != nil {
						recordErr(aErr)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	drainElapsed := time.Since(drainStart)
	require.NoError(t, drainErr)

	require.Equal(t, expectedIDs, drainedIDs, "100%% of cold-wheel items must drain cleanly after failover")
	finalStats := followerQS.Table().Stats()
	require.Equal(t, int64(0), finalStats.BacklogSize)
	require.Equal(t, int64(0), finalStats.InProgCount)
	require.Equal(t, int64(0), finalStats.ColdItemCount)
	require.Equal(t, int64(0), sumColdWheel(followerQS))

	t.Logf("cold-wheel failover backlog drain: items=%d cold_items_before=%d cold_wheel_before=%d elapsed=%v",
		totalItems, followerStatsBefore.ColdItemCount, followerColdWheelBefore, drainElapsed)
	require.Less(t, drainElapsed, 2*time.Second,
		"cold-wheel failover backlog drain (%v) exceeded < 2s cron backlog target", drainElapsed)
}
