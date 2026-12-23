package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	randv2 "math/rand/v2"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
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
	handlerMu     *sync.RWMutex
	handlers      map[string]Handler
	mutateNodeCfg func(nodeID string, cfg *NodeConfig)
	clientTr      *tcp.Transport
	client        *Client
	ctx           context.Context
	cancel        context.CancelFunc

	closedMu    sync.Mutex
	closedNodes map[string]bool
}

func newRestartableQueueTCPCluster(t *testing.T, numNodes, numQueueShards, rf int) *restartableQueueTCPCluster {
	return newRestartableQueueTCPClusterWithOpts(t, numNodes, numQueueShards, rf, nil)
}

func newRestartableQueueTCPClusterWithOpts(
	t *testing.T,
	numNodes, numQueueShards, rf int,
	mutateNodeCfg func(nodeID string, cfg *NodeConfig),
) *restartableQueueTCPCluster {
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
		ncfg := NodeConfig{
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
		}
		if mutateNodeCfg != nil {
			mutateNodeCfg(id, &ncfg)
		}
		node, err := NewNode(ncfg)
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
		expectedISR := min(rf, numNodes)
		for _, sid := range tbl.QueueShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || len(sr.InSync) < expectedISR || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodes[sr.Primary].Replica(sid)
			qg := nodes[sr.Primary].QueueGroup(sid)
			if rep == nil || qg == nil || !rep.IsOpen() || rep.Mode() != ModePrimary || qg.IsFenced() || qg.ReadyHub().IsResyncing() {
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
		handlerMu:     &handlerMu,
		handlers:      handlers,
		mutateNodeCfg: mutateNodeCfg,
		clientTr:      clientTr,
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

	if n != nil {
		_ = n.Close()
	}
	if tr != nil {
		_ = tr.Close()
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

	ncfg := NodeConfig{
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
	}
	if tc.mutateNodeCfg != nil {
		tc.mutateNodeCfg(id, &ncfg)
	}
	node, err := NewNode(ncfg)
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

// periodicMultiOpDropTransport wraps a real RPCTransport and deterministically
// drops responses with WireErrMutationOutcomeUnknown AFTER the primary commits
// across Enqueue, ConfirmLease, AckLease, AND ClaimWork (once per unique key/nonce).
type periodicMultiOpDropTransport struct {
	inner        RPCTransport
	claimEvery   int
	enqueueEvery int
	confirmEvery int
	ackEvery     int

	mu             sync.Mutex
	claimHits      int
	enqueueHits    int
	confirmHits    int
	ackHits        int
	droppedClaim   int
	droppedEnqueue int
	droppedConfirm int
	droppedAck     int
	droppedNonce   map[queueengine.ClaimWorkNonceKey]bool
	droppedEnqIDs  map[string]bool
	droppedConfTok map[uint64]bool
	droppedAckTok  map[uint64]bool
}

func newPeriodicMultiOpDropTransport(inner RPCTransport, claimEvery, enqueueEvery, confirmEvery, ackEvery int) *periodicMultiOpDropTransport {
	return &periodicMultiOpDropTransport{
		inner:          inner,
		claimEvery:     claimEvery,
		enqueueEvery:   enqueueEvery,
		confirmEvery:   confirmEvery,
		ackEvery:       ackEvery,
		droppedNonce:   make(map[queueengine.ClaimWorkNonceKey]bool),
		droppedEnqIDs:  make(map[string]bool),
		droppedConfTok: make(map[uint64]bool),
		droppedAckTok:  make(map[uint64]bool),
	}
}

func (t *periodicMultiOpDropTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	respID, respBytes, err := t.inner.Call(ctx, addr, msgID, payload)
	if err != nil {
		return respID, respBytes, err
	}
	switch msgID {
	case MsgQueueEnqueue:
		req, decErr := DecodeQueueEnqueueReq(payload)
		parsed, parseErr := DecodeQueueEnqueueResp(respBytes)
		if decErr == nil && parseErr == nil && parsed.Err.Code == WireErrNone {
			idKey := string(req.Req.ItemID)
			t.mu.Lock()
			if !t.droppedEnqIDs[idKey] {
				t.enqueueHits++
				if t.enqueueEvery > 0 && t.enqueueHits%t.enqueueEvery == 0 {
					t.droppedEnqIDs[idKey] = true
					t.droppedEnqueue++
					t.mu.Unlock()
					b, encErr := EncodeQueueEnqueueResp(QueueEnqueueResp{
						Err: EncodeWireError(stqueue.ErrMutationOutcomeUnknown),
					})
					return msgID, b, encErr
				}
			}
			t.mu.Unlock()
		}
	case MsgQueueConfirmLease:
		req, decErr := DecodeQueueConfirmLeaseReq(payload)
		parsed, parseErr := DecodeQueueConfirmLeaseResp(respBytes)
		if decErr == nil && parseErr == nil && parsed.Err.Code == WireErrNone {
			tok := req.Req.LeaseToken
			t.mu.Lock()
			if !t.droppedConfTok[tok] {
				t.confirmHits++
				if t.confirmEvery > 0 && t.confirmHits%t.confirmEvery == 0 {
					t.droppedConfTok[tok] = true
					t.droppedConfirm++
					t.mu.Unlock()
					b, encErr := EncodeQueueConfirmLeaseResp(QueueConfirmLeaseResp{
						Err: EncodeWireError(stqueue.ErrMutationOutcomeUnknown),
					})
					return msgID, b, encErr
				}
			}
			t.mu.Unlock()
		}
	case MsgQueueAckLease:
		req, decErr := DecodeQueueAckLeaseReq(payload)
		parsed, parseErr := DecodeQueueAckLeaseResp(respBytes)
		if decErr == nil && parseErr == nil && parsed.Err.Code == WireErrNone {
			tok := req.Req.LeaseToken
			t.mu.Lock()
			if !t.droppedAckTok[tok] {
				t.ackHits++
				if t.ackEvery > 0 && t.ackHits%t.ackEvery == 0 {
					t.droppedAckTok[tok] = true
					t.droppedAck++
					t.mu.Unlock()
					b, encErr := EncodeQueueAckLeaseResp(QueueAckLeaseResp{
						Err: EncodeWireError(stqueue.ErrMutationOutcomeUnknown),
					})
					return msgID, b, encErr
				}
			}
			t.mu.Unlock()
		}
	}
	return respID, respBytes, nil
}

func (t *periodicMultiOpDropTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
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

	nonce := queueengine.ClaimWorkNonceKey{OwnerID: req.Req.OwnerID, Seq: req.Req.Seq}
	t.mu.Lock()
	if !t.droppedNonce[nonce] {
		t.claimHits++
		if t.claimEvery > 0 && t.claimHits%t.claimEvery == 0 {
			t.droppedNonce[nonce] = true
			t.droppedClaim++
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

func (t *periodicMultiOpDropTransport) Counts() (claim, enq, conf, ack int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.droppedClaim, t.droppedEnqueue, t.droppedConfirm, t.droppedAck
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
// groups, 150 items) mixing Enqueue, ClaimWork, ConfirmLease, ExtendLease,
// AckLease, Requeue, CancelItem, CancelGroup, with tight follower ArenaMaxBytes
// (32 KiB) forcing real follower ErrArenaFull + cold spills, injected
// ErrMutationOutcomeUnknown dropped responses on Enqueue/ConfirmLease/AckLease/
// ClaimWork, uncommitted-tail truncation across primary isolation + failover +
// rejoin, and full replica state convergence verification.
func TestQueueCluster3NodeWorkConservationOracle(t *testing.T) {
	seeds := []uint64{2026120601, 2026120602}
	if envSeed := os.Getenv("QUEUE_ORACLE_SEED"); envSeed != "" {
		parsed, err := strconv.ParseUint(envSeed, 10, 64)
		require.NoError(t, err, "invalid QUEUE_ORACLE_SEED=%q", envSeed)
		seeds = []uint64{parsed}
	}
	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			runQueueCluster3NodeWorkConservationOracle(t, seed)
		})
	}
}

func runQueueCluster3NodeWorkConservationOracle(t *testing.T, seed uint64) {
	t.Logf("QUEUE_ORACLE_SEED=%d", seed)

	// Configure tight 128 KiB NodeQueueArenaBudgetBytes on qv2 and qv3 so
	// followers genuinely spill to cold storage during the 150-item oracle run.
	tc := newRestartableQueueTCPClusterWithOpts(t, 3, 2, 2, func(nodeID string, cfg *NodeConfig) {
		if nodeID != "qv1" {
			cfg.NodeQueueArenaBudgetBytes = 128 << 10
		}
	})
	ctx := context.Background()

	rng := randv2.New(randv2.NewPCG(seed, seed^0x9e3779b97f4a7c15))

	shardIDs := tc.client.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	tbl := tc.coord.Table()

	// Wrap client transport so Enqueue, ConfirmLease, AckLease, and ClaimWork
	// periodically drop replies with ErrMutationOutcomeUnknown AFTER commit.
	dropTr := newPeriodicMultiOpDropTransport(tc.clientTr, 3, 19, 13, 17)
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

	// Prepare 4 groups (2 per shard), each with 2 pointers on its shard.
	const numGroups = 4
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
		scope := findQueueGroupForShard(t, tbl, sid, seed+uint64(9000+g*17))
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

	confirmLeaseSafe := func(req stqueue.ConfirmLeaseReq) int64 {
		t.Helper()
		for attempt := range 6 {
			exp, cErr := c.QueueConfirmLease(ctx, req)
			if cErr == nil {
				return exp
			}
			if errors.Is(cErr, stqueue.ErrMutationOutcomeUnknown) || errors.Is(cErr, engine.ErrMutationOutcomeUnknown) {
				// ConfirmLease with the same LeaseToken is idempotent on retry.
				continue
			}
			if attempt < 5 && (errors.Is(cErr, stqueue.ErrArenaFull) || errors.Is(cErr, stqueue.ErrOverlayFull)) {
				time.Sleep(25 * time.Millisecond)
				continue
			}
			require.NoError(t, cErr, "ConfirmLease %x", req.ItemIDHash)
		}
		t.Fatalf("ConfirmLease exhausted retries for %x", req.ItemIDHash)
		return 0
	}

	ackLeaseSafe := func(req stqueue.AckLeaseReq, itemID string) {
		t.Helper()
		sawUnknown := false
		for attempt := range 6 {
			aErr := c.QueueAckLease(ctx, req)
			if aErr == nil {
				return
			}
			if errors.Is(aErr, stqueue.ErrMutationOutcomeUnknown) || errors.Is(aErr, engine.ErrMutationOutcomeUnknown) {
				sawUnknown = true
				continue
			}
			if sawUnknown && errors.Is(aErr, stqueue.ErrInvalidLease) {
				// Confirm the original ack actually committed and removed the item.
				_, gErr := c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: req.ItemIDHash})
				require.ErrorIs(t, gErr, stqueue.ErrNotFound, "item %s must be gone after AckLease outcome-unknown retry", itemID)
				return
			}
			if attempt < 5 && (errors.Is(aErr, stqueue.ErrArenaFull) || errors.Is(aErr, stqueue.ErrOverlayFull)) {
				time.Sleep(25 * time.Millisecond)
				continue
			}
			require.NoError(t, aErr, "AckLease %s", itemID)
		}
		t.Fatalf("AckLease exhausted retries for %s", itemID)
	}

	enqueueOne := func(groupIdx int, delayMS int64) {
		t.Helper()
		g := &groups[groupIdx]
		id := fmt.Sprintf("oracle-item-%03d", nextItemNum)
		nextItemNum++
		ptr := g.ptrs[rng.IntN(len(g.ptrs))]
		req := stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			GroupID: g.groupID,
			AtMS:    tc.clk.NowMS() + delayMS,
			// ~2 KiB payload uses 4 KiB arena slots (16 items / 64 KiB slab) so
			// 40 items/shard (~192 KiB) reliably exceed the 128 KiB follower budget
			// and spill to cold.
			Payload: bytes.Repeat([]byte(fmt.Sprintf("p%d-", groupIdx)), 680),
		}
		var (
			itemHash   stqueue.ItemKey
			sawUnknown bool
		)
		for attempt := range 40 {
			resp, enqErr := c.QueueEnqueue(ctx, req)
			if enqErr == nil {
				itemHash = resp.ItemIDHash
				break
			}
			if errors.Is(enqErr, stqueue.ErrMutationOutcomeUnknown) || errors.Is(enqErr, engine.ErrMutationOutcomeUnknown) {
				sawUnknown = true
				continue
			}
			if sawUnknown && errors.Is(enqErr, stqueue.ErrDuplicateItem) {
				itemHash = resp.ItemIDHash
				break
			}
			if errors.Is(enqErr, stqueue.ErrArenaFull) || errors.Is(enqErr, stqueue.ErrOverlayFull) {
				if attempt == 39 {
					require.NoError(t, enqErr, "enqueue %s exhausted arena retries", id)
				}
				for _, nid := range tc.nodeOrder {
					tc.closedMu.Lock()
					closed := tc.closedNodes[nid]
					n := tc.nodes[nid]
					tc.closedMu.Unlock()
					if !closed && n != nil {
						_ = n.PersistKVCommitsNow()
					}
				}
				time.Sleep(25 * time.Millisecond)
				continue
			}
			require.NoError(t, enqErr, "enqueue %s", id)
		}
		require.NotZero(t, itemHash)
		it := &oracleItem{
			id:         id,
			hash:       itemHash,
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

	// seed 80 items across all 6 groups & 2 shards.
	for i := range 80 {
		delay := int64(-50)
		if i%5 == 0 {
			delay = int64(40 + rng.IntN(80))
		}
		enqueueOne(i%numGroups, delay)
	}

	// Verify tight 32 KiB follower arena actually spilled items to cold storage.
	queueTCPWaitUntil(t, 5*time.Second, "tight-arena follower spilled items to cold storage", func() bool {
		for _, nid := range tc.nodeOrder {
			if nid == "qv1" {
				continue
			}
			for _, sid := range shardIDs {
				if qg := tc.nodes[nid].QueueGroup(sid); qg != nil {
					if queueGroupAggStats(qg).ColdItems > 0 {
						return true
					}
				}
			}
		}
		return false
	})

	// randomized operations before mid-flight primary kill.
	requeuedCount := 0
	canceledItemsCount := 0

	for step := range 90 {
		action := rng.IntN(100)
		switch {
		case action < 28 && nextItemNum < 120:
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
				require.Equal(t, sid, stqueue.ShardIDFromLeaseToken(claimed.LeaseToken))
				id := string(claimed.ItemID)
				it, known := itemsByID[id]
				require.True(t, known, "ClaimWork returned unknown item %q", id)
				require.NotEqual(t, oracleAcked, it.status, "double execution of already-acked item %q", id)
				require.NotEqual(t, oracleCanceled, it.status, "execution of canceled item %q", id)
				_, alreadyActive := activeLeases[id]
				require.False(t, alreadyActive, "concurrent double execution inside active confirmed lease for %q", id)

				confExp := confirmLeaseSafe(stqueue.ConfirmLeaseReq{
					ItemIDHash: claimed.ItemIDHash,
					LeaseToken: claimed.LeaseToken,
					LeaseTTLMS: 30_000,
					ClientID:   "oracle-worker",
				})
				require.Greater(t, confExp, int64(0))

				it.status = oracleInProgConfirmed
				it.leaseToken = claimed.LeaseToken
				activeLeases[id] = it

				sid0Held := 0
				for _, held := range activeLeases {
					if held.shardID == sid0 && !groups[held.groupIdx].canceled {
						sid0Held++
					}
				}
				if it.shardID == sid0 && sid0Held <= 2 && it.groupIdx != numGroups-1 {
					continue
				}

				if rng.IntN(5) == 0 {
					rqErr := c.QueueRequeue(ctx, stqueue.RequeueReq{
						ItemIDHash: claimed.ItemIDHash,
						LeaseToken: claimed.LeaseToken,
						NewAtMS:    tc.clk.NowMS() + int64(60+rng.IntN(90)),
						ClientID:   "oracle-worker",
					})
					if errors.Is(rqErr, stqueue.ErrArenaFull) || errors.Is(rqErr, stqueue.ErrOverlayFull) {
						ackLeaseSafe(stqueue.AckLeaseReq{
							ItemIDHash: claimed.ItemIDHash,
							LeaseToken: claimed.LeaseToken,
							ClientID:   "oracle-worker",
						}, id)
						it.status = oracleAcked
						it.leaseToken = 0
						it.ackedCount++
						require.Equal(t, 1, it.ackedCount)
						delete(activeLeases, id)
					} else {
						require.NoError(t, rqErr, "Requeue %s", id)
						it.status = oracleQueued
						it.leaseToken = 0
						delete(activeLeases, id)
						requeuedCount++
					}
				} else {
					ackLeaseSafe(stqueue.AckLeaseReq{
						ItemIDHash: claimed.ItemIDHash,
						LeaseToken: claimed.LeaseToken,
						ClientID:   "oracle-worker",
					}, id)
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

	// ensure we have at least 2 confirmed active leases on sid0 before crashing origPrimary.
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
			for gIdx := range groups {
				if groups[gIdx].shardID == sid0 && !groups[gIdx].canceled {
					enqueueOne(gIdx, -50)
					break
				}
			}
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
			confirmLeaseSafe(stqueue.ConfirmLeaseReq{
				ItemIDHash: claimed.ItemIDHash,
				LeaseToken: claimed.LeaseToken,
				LeaseTTLMS: 30_000,
				ClientID:   "oracle-failover-holder",
			})
			it.status = oracleInProgConfirmed
			it.leaseToken = claimed.LeaseToken
			activeLeases[id] = it
		}
	}

	// Wait for survivingFollower to replicate up to origPrimary's CommittedLSN on sid0.
	queueTCPWaitUntil(t, 5*time.Second, "survivingFollower replicated sid0 before kill", func() bool {
		pQ := tc.nodes[origPrimary].QueueGroup(sid0)
		fQ := tc.nodes[survivingFollower].QueueGroup(sid0)
		return pQ != nil && fQ != nil && fQ.DurableLSN() >= pQ.CommittedLSN()
	})
	// Persist commits on tight-arena followers so cold spill headroom is free
	// before triggering failover.
	for _, nid := range tc.nodeOrder {
		if n := tc.nodes[nid]; n != nil {
			_ = n.PersistKVCommitsNow()
		}
	}

	// uncommitted-tail truncation fault injection!
	// Partition survivingFollower from origPrimary's MsgReplBatch so origPrimary
	// stages an uncommitted WAL record above survivingFollower's durable tip,
	// then kill origPrimary BEFORE that record can commit.  Also delay
	// MsgLeaderTimeoutShrinkReq during this brief injection window so slow
	// scheduling under -race cannot shrink survivingFollower out of InSync
	// before origPrimary is killed.
	var blockReplToFollower atomic.Bool
	blockReplToFollower.Store(true)
	tc.handlerMu.Lock()
	origFollowerHandler := tc.handlers[survivingFollower]
	tc.handlers[survivingFollower] = func(hctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if (msgID == MsgReplBatch || msgID == MsgLeaderTimeoutShrinkReq) && blockReplToFollower.Load() {
			return 0, nil, ErrPeerUnavailable
		}
		return origFollowerHandler(hctx, msgID, payload)
	}
	var origLeaderHandler Handler
	if leaderNodeID != survivingFollower {
		origLeaderHandler = tc.handlers[leaderNodeID]
		tc.handlers[leaderNodeID] = func(hctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == MsgLeaderTimeoutShrinkReq && blockReplToFollower.Load() {
				return 0, nil, ErrPeerUnavailable
			}
			return origLeaderHandler(hctx, msgID, payload)
		}
	}
	tc.handlerMu.Unlock()

	var uncommGroupIdx int
	for gIdx := range groups {
		if groups[gIdx].shardID == sid0 && !groups[gIdx].canceled {
			uncommGroupIdx = gIdx
			break
		}
	}
	uncommittedItemID := fmt.Sprintf("oracle-uncommitted-tail-%d", seed)
	uncommittedHash := stqueue.HashItemID([]byte(uncommittedItemID))
	pQBeforeCrash := tc.nodes[origPrimary].QueueGroup(sid0)
	fQBeforeCrash := tc.nodes[survivingFollower].QueueGroup(sid0)

	uncommCtx, uncommCancel := context.WithCancel(ctx)
	uncommDone := make(chan error, 1)
	go func() {
		_, uErr := tc.client.QueueEnqueue(uncommCtx, stqueue.EnqueueReq{
			Pointer: groups[uncommGroupIdx].ptrs[0],
			ItemID:  []byte(uncommittedItemID),
			GroupID: groups[uncommGroupIdx].groupID,
			AtMS:    tc.clk.NowMS() - 10,
			Payload: []byte("must-be-truncated"),
		})
		uncommDone <- uErr
	}()

	// Wait until origPrimary durably staged the uncommitted record in its local
	// WAL while survivingFollower remains strictly behind it. Compare against
	// fQBeforeCrash.DurableLSN() dynamically so an already-in-flight batch that
	// landed right as blockReplToFollower turned on does not cause a false timeout.
	queueTCPWaitUntil(t, 5*time.Second, "origPrimary staged uncommitted tail above follower", func() bool {
		_, pDur, pStaged, _ := pQBeforeCrash.WALState()
		fDur := fQBeforeCrash.DurableLSN()
		return max(pDur, pStaged) > fDur && pQBeforeCrash.CommittedLSN() <= fDur
	})

	// Cancel the client call and immediately kill origPrimary while the tail
	// record is strictly uncommitted (and before LeaderTimeoutShrink can remove
	// survivingFollower from InSync), then restore survivingFollower's handler.
	uncommCancel()
	tc.stopNode(origPrimary)
	<-uncommDone
	blockReplToFollower.Store(false)
	tc.handlerMu.Lock()
	tc.handlers[survivingFollower] = origFollowerHandler
	if leaderNodeID != survivingFollower {
		tc.handlers[leaderNodeID] = origLeaderHandler
	}
	tc.handlerMu.Unlock()

	queueTCPWaitUntil(t, 10*time.Second, "all shards with dead origPrimary as primary failed over and opened", func() bool {
		curTbl := tc.coord.Table()
		for _, sid := range shardIDs {
			cur, exists := curTbl.Shard(sid)
			if !exists || cur.Primary == "" || cur.Primary == origPrimary || cur.MinCommittedTerm < cur.Term {
				return false
			}
			rep := tc.nodes[cur.Primary].Replica(sid)
			qg := tc.nodes[cur.Primary].QueueGroup(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != ModePrimary ||
				qg == nil || qg.IsFenced() || qg.ReadyHub().IsResyncing() {
				return false
			}
		}
		cur0, ok0 := curTbl.Shard(sid0)
		return ok0 && cur0.Primary == survivingFollower
	})

	// Uncommitted tail item must NEVER exist on the promoted primary.
	_, ghostErr := c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: uncommittedHash})
	require.ErrorIs(t, ghostErr, stqueue.ErrNotFound, "uncommitted tail item must not exist on promoted primary")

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
			require.NotNil(t, it, "unexpected item %q (must not be truncated uncommitted item)", id)
			_, isHeld := activeLeases[id]
			require.False(t, isHeld, "item %q was double-claimed while held under an active confirmed lease across failover", id)
			require.NotEqual(t, oracleAcked, it.status)
			require.NotEqual(t, oracleCanceled, it.status)
			confirmLeaseSafe(stqueue.ConfirmLeaseReq{
				ItemIDHash: claimed.ItemIDHash,
				LeaseToken: claimed.LeaseToken,
				LeaseTTLMS: 30_000,
				ClientID:   "oracle-post-failover-probe",
			})
			ackLeaseSafe(stqueue.AckLeaseReq{
				ItemIDHash: claimed.ItemIDHash,
				LeaseToken: claimed.LeaseToken,
				ClientID:   "oracle-post-failover-probe",
			}, id)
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

		ackLeaseSafe(stqueue.AckLeaseReq{
			ItemIDHash: held.hash,
			LeaseToken: held.leaseToken,
			ClientID:   "oracle-worker",
		}, id)
		held.status = oracleAcked
		held.leaseToken = 0
		held.ackedCount++
		require.Equal(t, 1, held.ackedCount)
		delete(activeLeases, id)
	}

	// Enqueue remaining items up to totalItems (150) while origPrimary is down,
	// advancing the new term's log past origPrimary's diverged uncommitted tail.
	for nextItemNum < totalItems {
		gIdx := rng.IntN(numGroups - 1)
		enqueueOne(gIdx, -20)
	}

	// Restart origPrimary against its surviving DataDir; wait for PacificA
	// uncommitted-tail truncation + rejoin back into InSync.
	tc.restartNode(origPrimary)
	queueTCPWaitUntil(t, 15*time.Second, "restarted origPrimary truncated uncommitted tail and rejoined InSync on sid0", func() bool {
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

	// drain all remaining items across both shards.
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

					confirmLeaseSafe(stqueue.ConfirmLeaseReq{
						ItemIDHash: claimed.ItemIDHash,
						LeaseToken: claimed.LeaseToken,
						LeaseTTLMS: 15_000,
						ClientID:   "oracle-drainer",
					})
					ackLeaseSafe(stqueue.AckLeaseReq{
						ItemIDHash: claimed.ItemIDHash,
						LeaseToken: claimed.LeaseToken,
						ClientID:   "oracle-drainer",
					}, id)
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
	require.Equal(t, totalItems, ackedTotal+canceledTotal)
	require.Greater(t, ackedTotal, 0)
	require.Greater(t, canceledTotal, 0)
	require.Greater(t, requeuedCount, 0)

	dropClaim, dropEnq, dropConf, dropAck := dropTr.Counts()
	require.GreaterOrEqual(t, dropClaim, 3, "expected dropped ClaimWork outcome-unknown replays")
	require.GreaterOrEqual(t, dropEnq, 1, "expected dropped Enqueue outcome-unknown recoveries")
	require.GreaterOrEqual(t, dropConf, 1, "expected dropped ConfirmLease outcome-unknown recoveries")
	require.GreaterOrEqual(t, dropAck, 1, "expected dropped AckLease outcome-unknown recoveries")

	// full replica state convergence across ALL live replicas of every shard!
	queueTCPWaitUntil(t, 10*time.Second, "all live replicas converged on identical QueueStats", func() bool {
		curTbl := tc.coord.Table()
		for _, sid := range shardIDs {
			sr, exists := curTbl.Shard(sid)
			if !exists || sr.Primary == "" {
				return false
			}
			pQG := tc.nodes[sr.Primary].QueueGroup(sid)
			if pQG == nil {
				return false
			}
			pCommitted := pQG.CommittedLSN()
			pStats := queueGroupAggStats(pQG)
			if pStats.HotItems+pStats.ColdItems != 0 || pStats.InProgItems != 0 {
				return false
			}
			for _, member := range sr.InSync {
				qg := tc.nodes[member].QueueGroup(sid)
				if qg == nil {
					return false
				}
				_ = tc.nodes[member].PersistKVCommitsNow()
				qg.NotifyPersistedCommit()
				if qg.AppliedLSN() < pCommitted || qg.LastApplyError() != nil || qg.HasPendingApply() {
					return false
				}
				st := queueGroupAggStats(qg)
				if st.HotItems != 0 || st.ColdItems != 0 || st.InProgItems != 0 {
					return false
				}
			}
		}
		return true
	})

	// Confirm the truncated uncommitted item is absent on the rejoined origPrimary too.
	_, rejoinedGhostErr := queueGroupGetTestItem(ctx, t, tc.coord.Table(), tc.nodes[origPrimary].QueueGroup(sid0), groups[uncommGroupIdx].scope, uncommittedHash)
	require.ErrorIs(t, rejoinedGhostErr, stqueue.ErrNotFound, "truncated uncommitted item must not survive on rejoined origPrimary")

	finalStats, err := c.QueueStats(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), finalStats.BacklogSize)
	require.Equal(t, int64(0), finalStats.InProgCount)

	t.Logf("3-node work conservation oracle passed (seed=%d): total=%d acked=%d canceled=%d requeued=%d drops={claim:%d enq:%d conf:%d ack:%d}",
		seed, totalItems, ackedTotal, canceledTotal, requeuedCount, dropClaim, dropEnq, dropConf, dropAck)
}

// ============================================================================
// 1b. Replica.completePromotion Uncommitted Suffix + ArenaFull + Delayed Spill
// ============================================================================

type delayedQueueColdFS struct {
	sys.FileStore
	delayEnabled *atomic.Bool
	delayDur     time.Duration
	spillCalls   *atomic.Int32
}

func (d *delayedQueueColdFS) Open(name string) (sys.File, error) {
	f, err := d.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &delayedQueueColdFile{File: f, parent: d}, nil
}

type delayedQueueColdFile struct {
	sys.File
	parent *delayedQueueColdFS
}

func (f *delayedQueueColdFile) Pwrite(p []byte, off int64) (int, error) {
	if f.parent.delayEnabled.Load() {
		f.parent.spillCalls.Add(1)
		time.Sleep(f.parent.delayDur)
	}
	return f.File.Pwrite(p, off)
}

// TestQueueReplicaCompletePromotionUncommittedSuffixArenaFull verifies that
// Replica.completePromotion runs a post-SetCommittedLSN drain across newly-
// committed uncommitted WAL suffix records larger than follower ArenaBudget
// even when cold spill I/O is slow (>500ms), guaranteeing AppliedLSN >= CommittedLSN,
// LastApplyError == nil, immediate primary access, and a 100% synced ReadyHub.
func TestQueueReplicaCompletePromotionUncommittedSuffixArenaFull(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	mt := NewMemTransport(clk)
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n2",
		LeaderAddr: "n2:9000",
		LeaseTTL:   300 * time.Millisecond,
		MaxDrift:   25 * time.Millisecond,
	})
	t.Cleanup(func() { _ = coord.Close() })

	initTbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-1", Voter: true},
		},
		RF:             2,
		NumQueueShards: 1,
		LeaseTTLMS:     300,
		MaxDriftMS:     25,
	})
	require.NoError(t, err)
	sid := initTbl.QueueShardIDs[0]
	sr, ok := initTbl.Shard(sid)
	require.True(t, ok)
	if sr.Primary != "n1" {
		initTbl, err = coord.Propose(ctx, Command{
			Type:          CmdElectPrimary,
			ShardID:       sid,
			ExpectedEpoch: sr.Epoch,
			NodeID:        "n1",
			Force:         true,
		})
		require.NoError(t, err)
	}

	var delayEnabled atomic.Bool
	var spillCalls atomic.Int32

	qg1, _, wc1 := openTestQueueGroup(t, clk, sid, 7101, true, func(cfg *QueueGroupConfig) {
		cfg.CommitTracking = true
		cfg.DeferEngineApply = true
	})
	qg2, _, wc2 := openTestQueueGroup(t, clk, sid, 7102, true, func(cfg *QueueGroupConfig) {
		cfg.CommitTracking = true
		cfg.DeferEngineApply = true
		cfg.ArenaBudget = queueengine.NewElasticArenaBudget(queueengine.ArenaBudgetConfig{
			TotalBytes: 16 << 10, // Tight 16 KiB follower arena!
		})
		cfg.ColdLogFlushBytes = 1
		var fsMu sync.Mutex
		coldFS := make(map[partition.PartitionID]sys.FileStore)
		cfg.ColdLogFSFactory = func(partID partition.PartitionID) (sys.FileStore, error) {
			fsMu.Lock()
			defer fsMu.Unlock()
			if fs, exists := coldFS[partID]; exists {
				return fs, nil
			}
			fs := &delayedQueueColdFS{
				FileStore:    sim.NewSimFS(sim.NewRand(7104 + uint64(partID)*17)),
				delayEnabled: &delayEnabled,
				delayDur:     60 * time.Millisecond,
				spillCalls:   &spillCalls,
			}
			coldFS[partID] = fs
			return fs, nil
		}
	})
	require.NoError(t, qg1.SyncPartitionsFromTable(initTbl))
	require.NoError(t, qg2.SyncPartitionsFromTable(initTbl))

	resolveAddr := func(id string) string { return id + ":9000" }
	rep1, err := NewReplica(ReplicaConfig{
		NodeID:      "n1",
		BootID:      "n1-1",
		ShardID:     sid,
		Kind:        ShardKindQueue,
		Clock:       clk,
		WALCoord:    wc1,
		Coordinator: coord,
		Transport:   mt.Client("n1"),
		Store:       qg1,
		ResolveAddr: resolveAddr,
	})
	require.NoError(t, err)
	defer rep1.Stop()

	rep2, err := NewReplica(ReplicaConfig{
		NodeID:      "n2",
		BootID:      "n2-1",
		ShardID:     sid,
		Kind:        ShardKindQueue,
		Clock:       clk,
		WALCoord:    wc2,
		Coordinator: coord,
		Transport:   mt.Client("n2"),
		Store:       qg2,
		ResolveAddr: resolveAddr,
	})
	require.NoError(t, err)
	defer rep2.Stop()

	var commitLimit atomic.Uint64
	mt.Register("n1:9000", func(hctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return rep1.HandleRPC(hctx, msgID, payload)
	})
	mt.Register("n2:9000", func(hctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == MsgReplBatch {
			if capLSN := commitLimit.Load(); capLSN > 0 {
				if b, decErr := DecodeReplBatch(payload); decErr == nil && b.LeaderCommittedLSN > capLSN {
					b.LeaderCommittedLSN = capLSN
					payload = EncodeReplBatch(b)
				}
			}
		}
		return rep2.HandleRPC(hctx, msgID, payload)
	})

	require.NoError(t, rep2.ApplyTable(ctx, initTbl))
	require.NoError(t, rep1.ApplyTable(ctx, initTbl))
	curTbl := coord.Table()
	curSR, ok := curTbl.Shard(sid)
	require.True(t, ok)
	rep1.OnReportAckTagged(curSR.Term, curSR.Epoch, clk.MonoNow(), 5*time.Second, clk.NowMS())
	rep2.OnReportAckTagged(curSR.Term, curSR.Epoch, clk.MonoNow(), 5*time.Second, clk.NowMS())

	queueTCPWaitUntil(t, 5*time.Second, "n1 primary open and n2 follower replicated barrier", func() bool {
		return rep1.IsOpen() && !qg1.IsFenced() && qg2.DurableLSN() >= qg1.CommittedLSN() && qg1.CommittedLSN() >= 1
	})

	// Pin n2's LeaderCommittedLSN at baseCommit so all subsequent replicated
	// writes (> 16 KiB) sit durably in n2's WAL & overlay as an UNCOMMITTED suffix.
	baseCommit := qg1.CommittedLSN()
	commitLimit.Store(baseCommit)

	g0 := findQueueGroupForShard(t, curTbl, sid, 4040)
	ptr0 := makeQueuePointerForGroup(g0, 1, 901)
	pid0, ep0 := queueGroupPartitionForScope(t, curTbl, qg1, g0)
	gid := testBytes16(0x99)
	const numSuffixItems = 16
	payload := bytes.Repeat([]byte("S"), 3072) // 16 * 3 KiB = 48 KiB > 16 KiB follower arena!
	nowMS := clk.NowMS()

	for i := range numSuffixItems {
		_, opErr := qg1.Enqueue(ctx, pid0, ep0, stqueue.EnqueueReq{
			Pointer: ptr0,
			ItemID:  []byte(fmt.Sprintf("uncomm-suffix-%02d", i)),
			GroupID: gid,
			AtMS:    nowMS - 100 + int64(i),
			Payload: payload,
		})
		require.NoError(t, opErr)
	}

	// Verify n2 has durably replicated the full 48 KiB uncommitted suffix while
	// its CommittedLSN is still held at baseCommit.
	targetSuffixLSN := qg1.CommittedLSN()
	require.Greater(t, targetSuffixLSN, baseCommit)
	queueTCPWaitUntil(t, 5*time.Second, "n2 durably replicated uncommitted suffix > ArenaMaxBytes", func() bool {
		return qg2.DurableLSN() >= targetSuffixLSN
	})
	require.Equal(t, baseCommit, qg2.CommittedLSN(), "suffix must be uncommitted on n2 before promotion")

	// Stop n1 and enable delayed cold spill I/O on n2 BEFORE promoting n2
	// through Replica.completePromotion!
	rep1.Stop()
	delayEnabled.Store(true)

	curTbl = coord.Table()
	curSR, ok = curTbl.Shard(sid)
	require.True(t, ok)
	electTbl, err := coord.Propose(ctx, Command{
		Type:          CmdElectPrimary,
		ShardID:       sid,
		ExpectedEpoch: curSR.Epoch,
		NodeID:        "n2",
		Force:         true,
	})
	require.NoError(t, err)
	electSR, ok := electTbl.Shard(sid)
	require.True(t, ok)
	for _, m := range electSR.InSync {
		if m == "n1" {
			electTbl, err = coord.Propose(ctx, Command{
				Type:          CmdShrinkInSync,
				ShardID:       sid,
				ExpectedEpoch: electSR.Epoch,
				NodeID:        "n1",
				Force:         true,
			})
			require.NoError(t, err)
			break
		}
	}

	require.NoError(t, rep2.ApplyTable(ctx, electTbl))
	queueTCPWaitUntil(t, 10*time.Second, "n2 promoted through Replica.completePromotion and opened", func() bool {
		if psr, exists := coord.Table().Shard(sid); exists {
			rep2.OnReportAckTagged(psr.Term, psr.Epoch, clk.MonoNow(), 300*time.Millisecond, clk.NowMS())
		}
		return rep2.IsOpen() && !qg2.IsFenced()
	})
	delayEnabled.Store(false)

	require.True(t, rep2.IsOpen(), "promoted replica n2 must be open")
	require.False(t, qg2.IsFenced(), "promoted QueueGroup n2 must be unfenced")
	require.GreaterOrEqual(t, qg2.AppliedLSN(), qg2.CommittedLSN(), "PrimaryAppliedCoversCommitted violated")
	require.NoError(t, qg2.LastApplyError(), "LastApplyError must be nil after completePromotion")

	stats := queueGroupAggStats(qg2)
	require.Equal(t, int64(numSuffixItems), stats.HotItems+stats.ColdItems)
	require.Greater(t, stats.ColdItems, int64(0), "tight-arena suffix must have spilled to cold storage")

	// ReadyHub must finish resyncing and surface ptr0!
	queueTCPWaitUntil(t, 5*time.Second, "ReadyHub finished resyncing and exposed ptr0", func() bool {
		if qg2.ReadyHub().IsResyncing() {
			return false
		}
		_, _, _, _, ok := qg2.ReadyHub().SelectNext(clk.NowMS(), 0)
		return ok
	})
	selPtr, _, _, _, selOK := qg2.ReadyHub().SelectNext(clk.NowMS(), 0)
	require.True(t, selOK)
	require.Equal(t, ptr0, selPtr)
}

// ============================================================================
// 2. Mutation Gates (matches TestQueuePrereq in make statestore-lockrank)
// ============================================================================

// TestQueuePrereqMutationGates checks six invariants for replicated queue
// mutations.  each subtest checks one invariant.
func TestQueuePrereqMutationGates(t *testing.T) {
	t.Run("SpillNeverExceedsFollowerPersistedCommit", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		const shardID uint32 = 41

		walFS := sim.NewSimFS(sim.NewRand(8801))
		metaFS := sim.NewSimFS(sim.NewRand(8802))
		coldFS := sim.NewSimFS(sim.NewRand(8803))
		poolDir := t.TempDir()

		tbl := &Table{
			Version: 1,
			Shards: map[uint32]ShardRow{
				shardID: {ShardID: shardID, Kind: ShardKindQueue},
			},
			QueueShardIDs: []uint32{shardID},
			Partitions: map[partition.PartitionID]PartitionRow{
				testQueueDefaultPartID: {
					PartitionID:    testQueueDefaultPartID,
					Kind:           ShardKindQueue,
					OwnerGroupID:   shardID,
					OwnershipEpoch: testQueueDefaultEpoch,
					OwnerActivated: true,
				},
			},
		}

		openFollower := func() (*QueueGroup, *wal.WAL, *wal.NodeWALCoordinator, *pebblepool.Pool) {
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			wc := wal.NewNodeWALCoordinator(w, clk)
			pool, err := pebblepool.Open(pebblepool.PoolConfig{
				Dir:           poolDir,
				Class:         pebblepool.ClassQueue,
				NumDBs:        1,
				MemTableBytes: 2 << 20,
				Clock:         clk,
			})
			require.NoError(t, err)
			qg, err := OpenQueueGroup(QueueGroupConfig{
				GroupID:          shardID,
				NodeID:           "follower-spill-gate",
				Clock:            clk,
				WALCoord:         wc,
				PebbleDB:         pool.DBForGroup(shardID),
				MetaFS:           metaFS,
				StartFenced:      true,
				InitialRole:      queueengine.RoleFollower,
				CommitTracking:   true,
				DeferEngineApply: true,
				OverlayBytes:     4 << 20,
				ArenaBudget: queueengine.NewElasticArenaBudget(queueengine.ArenaBudgetConfig{
					TotalBytes: 16 << 10, // Tight arena to force repeated spills.
				}),
				ColdLogFSFactory: func(_ partition.PartitionID) (sys.FileStore, error) {
					return coldFS, nil
				},
			})
			require.NoError(t, err)
			require.NoError(t, qg.SyncPartitionsFromTable(tbl))
			return qg, w, wc, pool
		}

		qg, w, wc, pool := openFollower()
		qg.UnfenceFollower(1)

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
			require.NoError(t, qg.ApplyReplicatedWithCommit(recs[off:end], leaderCommit))
			qg.NotifyPersistedCommit()

			persisted := w.PersistedCommittedLSN(shardID)
			require.LessOrEqual(t, qg.AppliedLSN(), persisted,
				"AppliedLSN (%d) must never exceed follower PersistedCommitLSN (%d)", qg.AppliedLSN(), persisted)
			require.LessOrEqual(t, qg.AppliedLSN(), uint64(committedMax),
				"AppliedLSN (%d) must never apply uncommitted records above %d", qg.AppliedLSN(), committedMax)
		}

		// Wait until follower applier has spilled and applied all committed records 1..25.
		queueWaitUntil(t, 5*time.Second, func() {
			clk.Advance(5 * time.Millisecond)
			qg.NotifyPersistedCommit()
		}, func() bool {
			persisted := w.PersistedCommittedLSN(shardID)
			require.LessOrEqual(t, qg.AppliedLSN(), persisted)
			require.LessOrEqual(t, qg.AppliedLSN(), uint64(committedMax))
			return qg.AppliedLSN() == committedMax && qg.LastApplyError() == nil
		}, "follower spills and applies all 25 committed records")

		require.Greater(t, queueGroupAggStats(qg).ColdItems, int64(0),
			"tight-arena follower must have spilled items to cold storage")

		ckptLSN, flushErr := qg.Checkpoint(context.Background())
		require.NoError(t, flushErr)
		require.Greater(t, ckptLSN, uint64(0))
		require.LessOrEqual(t, ckptLSN, uint64(committedMax))
		require.NoError(t, qg.UnhealthyError())
		require.False(t, qg.NeedsCatchup())

		// Close and reopen against the exact same disks to verify clean recovery
		// without quarantine and preserving the spill <= persisted invariant.
		require.NoError(t, qg.Close())
		require.NoError(t, wc.Close())
		require.NoError(t, pool.Close())

		qg2, _, wc2, pool2 := openFollower()
		t.Cleanup(func() {
			_ = qg2.Close()
			_ = wc2.Close()
			_ = pool2.Close()
		})
		require.False(t, qg2.NeedsCatchup(), "recovered follower must not quarantine")
		require.NoError(t, qg2.UnhealthyError())
		require.Equal(t, uint64(committedMax), qg2.AppliedLSN())
		st2 := queueGroupAggStats(qg2)
		require.Equal(t, int64(committedMax), st2.HotItems+st2.ColdItems)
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
		pQ := tc.nodes[origPrimary].QueueGroup(sid)
		fQ := tc.nodes[survivingFollower].QueueGroup(sid)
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

		// Wait for promotion AND automatic ReadyHub resync completion.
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

		qg, w, _ := openTestQueueGroup(t, clk, shardID, 8830, true, func(cfg *QueueGroupConfig) {
			cfg.CommitTracking = true
			cfg.DeferEngineApply = true
			cfg.OverlayBytes = 4 << 20
			cfg.ArenaBudget = queueengine.NewElasticArenaBudget(queueengine.ArenaBudgetConfig{
				TotalBytes: 12 << 10, // Very tight arena to force pressure & spills.
			})
		})
		qg.UnfenceFollower(1)

		follower := NewFollower(shardID, qg, clk)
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

			require.True(t, ack.OK, "Follower.HandleBatch must keep acking under tight arena (lsn=%d, err=%s)", lsn, ack.ErrMsg)
			require.False(t, follower.NeedsCatchup(), "tight arena must never set NeedsCatchup")
			require.False(t, follower.HasFatalDivergence(), "tight arena must never set applyDiverged")
			require.False(t, qg.NeedsCatchup())
			require.NoError(t, qg.UnhealthyError())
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
		require.NoError(t, qg.UnhealthyError())

		// Wait for off-ack-path applier to persist + spill + apply all 36 records.
		queueWaitUntil(t, 5*time.Second, func() {
			clk.Advance(5 * time.Millisecond)
			_ = w.PersistCommittedLSN(shardID, totalRecs)
			qg.NotifyPersistedCommit()
		}, func() bool {
			return qg.AppliedLSN() == totalRecs && qg.LastApplyError() == nil && !qg.HasPendingApply()
		}, "follower applier catches up under tight arena")

		require.Greater(t, queueGroupAggStats(qg).ColdItems, int64(0),
			"follower must have spilled to cold storage under tight arena")
		require.False(t, follower.NeedsCatchup())
		require.False(t, follower.HasFatalDivergence())
		require.NoError(t, qg.UnhealthyError())

		// Clean promotion: FlushPendingReplicatedContext + Unfence(2) + verify reads/claims work.
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		qg.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
			qg.SetCommittedLSN(rec.LSN)
			return nil
		}))
		qg.Unfence(2)
		queueWaitUntil(t, 2*time.Second, func() {
			clk.Advance(2 * time.Millisecond)
		}, func() bool {
			return !qg.IsFenced() && !qg.ReadyHub().IsResyncing()
		}, "promoted group unfenced and resynced")

		resp, err := qg.ClaimBatch(ctx, testQueueDefaultPartID, testQueueDefaultEpoch, queueengine.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    2,
			LookaheadMS: 5_000,
			LeaseTTLMS:  10_000,
			ClientID:    "promoted-worker",
		})
		require.NoError(t, err)
		require.Equal(t, 2, len(resp.Items))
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
		// 1. Direct QueueGroup.ClaimWorkAnyPartition on an empty group with tight 150ms context deadline.
		clk := sys.NewRealClock()
		qg, _, _ := openTestQueueGroup(t, clk, 45, 8850, false, func(cfg *QueueGroupConfig) {
			cfg.StartFenced = false
			cfg.CommitTracking = false
			cfg.DeferEngineApply = false
		})
		qg.Unfence(1)
		queueTCPWaitUntil(t, 2*time.Second, "direct group resynced", func() bool {
			return !qg.IsFenced() && !qg.ReadyHub().IsResyncing()
		})

		dlCtx, dlCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer dlCancel()
		dl, hasDL := dlCtx.Deadline()
		require.True(t, hasDL)

		start := time.Now()
		_, resp, err := qg.ClaimWorkAnyPartition(dlCtx, stqueue.ClaimWorkReq{
			ClientID: "margin-direct",
			MaxItems: 4,
			MaxWait:  2 * time.Second,
		})
		returnedAt := time.Now()
		require.NoError(t, err, "ClaimWorkAnyPartition must stop before ctx deadline instead of returning DeadlineExceeded")
		require.Empty(t, resp.Items)
		require.True(t, returnedAt.Before(dl),
			"ClaimWorkAnyPartition must return before context deadline (elapsed=%v, remaining=%v)", returnedAt.Sub(start), dl.Sub(returnedAt))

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

		qgA, _, wcA := openTestQueueGroup(t, clkA, sid, 8861, true, func(cfg *QueueGroupConfig) {
			cfg.CommitTracking = true
		})
		qgB, wB, wcB := openTestQueueGroup(t, clkB, sid, 8862, true, func(cfg *QueueGroupConfig) {
			cfg.CommitTracking = true
		})
		require.NoError(t, qgA.SyncPartitionsFromTable(tbl))
		require.NoError(t, qgB.SyncPartitionsFromTable(tbl))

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
			Store:       qgA,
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
			Store:       qgB,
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
			return exists && cur.MinCommittedTerm >= cur.Term && repA.IsOpen() && !qgA.IsFenced()
		}, "Node A open as primary in term 1")

		nodeAFloorMS := clkA.NowMS() // >= baseMS + 10_000
		require.GreaterOrEqual(t, nodeAFloorMS, baseMS+10_000)
		require.Less(t, clkB.NowMS(), baseMS+5_000, "Node B clock must still lag Node A by ~10s")

		ptr := queueTestPtr(1, 46, 1)
		pid, ep := queueGroupPartitionForScope(t, tbl, qgA, ptr.Scope.L4)

		// On Node A (+10s clock): enqueue two items, claim & confirm lease on item-1
		// with TTL=5s (stamped at >= T + 10s + 5s).
		e1, opErr := qgA.Enqueue(ctx, pid, ep, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("skew-leased-1"),
			GroupID: queueTestGroupID(1),
			AtMS:    nodeAFloorMS - 100,
			Payload: []byte("lease-from-nodeA"),
		})
		require.NoError(t, opErr)
		item1Hash := e1.ItemKey
		_, opErr = qgA.Enqueue(ctx, pid, ep, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("skew-ready-2"),
			GroupID: queueTestGroupID(2),
			AtMS:    nodeAFloorMS - 50,
			Payload: []byte("ready-for-nodeB"),
		})
		require.NoError(t, opErr)
		cl, opErr := qgA.ClaimBatch(ctx, pid, ep, queueengine.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  2_000,
			ClientID:    "worker-A",
		})
		require.NoError(t, opErr)
		require.Len(t, cl.Items, 1)
		item1Tok := cl.Items[0].Token
		item1ConfResp, opErr := qgA.ConfirmLease(ctx, pid, ep, queueengine.ConfirmLeaseReq{
			ItemKey:    item1Hash,
			Token:      item1Tok,
			LeaseTTLMS: 5_000,
			ClientID:   "worker-A",
		})
		require.NoError(t, opErr)
		item1ConfExp := item1ConfResp.LeaseExpiresAtMS
		require.GreaterOrEqual(t, item1ConfExp, nodeAFloorMS+5_000,
			"Node A confirmed lease expiry must reflect T + 10s + 5s")

		// Wait for Node B to replicate and apply every committed record from Node A.
		committedTerm1 := qgA.CommittedLSN()
		queueWaitUntil(t, 5*time.Second, func() {
			clkA.Advance(1 * time.Millisecond)
			clkB.Advance(1 * time.Millisecond)
			if c := qgB.CommittedLSN(); c > 0 {
				_ = wB.PersistCommittedLSN(sid, c)
			}
			qgB.NotifyPersistedCommit()
		}, func() bool {
			return qgB.AppliedLSN() >= committedTerm1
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
				repB.Mode() == ModePrimary && repB.IsOpen() && !qgB.IsFenced() && !qgB.ReadyHub().IsResyncing()
		}, "Node B promoted to primary in term 2")

		// Verify Node B's local clock is STILL ~10s behind Node A's applied timestamp!
		require.Less(t, clkB.NowMS(), nodeAFloorMS-5_000,
			"Node B SimClock must remain behind Node A's lastAppliedNowMS during skew assertions")

		scavResp, opErr := qgB.Scavenge(ctx, pid, ep, stqueue.ScavengeReq{})
		require.NoError(t, opErr)
		require.Equal(t, 0, scavResp.Requeued, "confirmed lease from Node A must not be prematurely scavenged")

		cl2, opErr := qgB.ClaimBatch(ctx, pid, ep, queueengine.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    2,
			LookaheadMS: 20_000,
			LeaseTTLMS:  3_000,
			ClientID:    "worker-B",
		})
		require.NoError(t, opErr)
		require.Len(t, cl2.Items, 1)
		item2Claim := cl2.Items[0]

		opErr = qgB.ExtendLease(ctx, pid, ep, queueengine.ExtendLeaseReq{
			ItemKey:       item1Hash,
			Token:         item1ConfResp.Token,
			NewLeaseTTLMS: 6_000,
			ClientID:      "worker-A",
		})
		require.NoError(t, opErr)
		item1AfterExt, opErr := qgB.GetItem(ctx, pid, ep, item1Hash)
		require.NoError(t, opErr)
		item1ExtExp := item1AfterExt.LeaseExpiresAtMS

		_, opErr = qgB.Enqueue(ctx, pid, ep, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("skew-post-failover-3"),
			GroupID: queueTestGroupID(3),
			AtMS:    clkB.NowMS(),
			Payload: []byte("written-on-lagging-nodeB"),
		})
		require.NoError(t, opErr)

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
			if rec.Term < 2 || rec.Type != wal.RecPartitionBatch {
				return nil
			}
			env, decErr := partition.DecodeEnvelope(rec.Payload, false)
			if decErr != nil {
				return decErr
			}
			ops, decErr := queueengine.DecodeBatchOps(env.Payload)
			if decErr != nil {
				return decErr
			}
			for _, m := range ops {
				if m.NowMS > 0 {
					term2MutsChecked++
					require.GreaterOrEqual(t, m.NowMS, nodeAFloorMS,
						"Node B WAL op=%d stamped NowMS=%d < lastAppliedNowMS=%d", m.Kind, m.NowMS, nodeAFloorMS)
				}
				if m.Kind == queueengine.OpExtendLease {
					term2ExtendsChecked++
					require.GreaterOrEqual(t, m.LeaseExpiresAtMS, nodeAFloorMS+6_000,
						"Node B WAL ExtendLease stamped LeaseExpiresAtMS=%d < %d", m.LeaseExpiresAtMS, nodeAFloorMS+6_000)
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
		nodeArenaBudget: func(_ string) int64 {
			return 4 << 20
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

	primaryQG := tc.nodes[origPrimary].QueueGroup(sid)
	followerQG := tc.nodes[survivingFollower].QueueGroup(sid)
	require.NotNil(t, primaryQG)
	require.NotNil(t, followerQG)

	const (
		numPtrs    = 8
		totalItems = 500
	)
	ptrs := findQueuePointersForShard(t, tbl, sid, numPtrs)
	nowMS := tc.clk.NowMS()
	const futureLeadMS int64 = 180_000
	dueAtMS := nowMS + futureLeadMS
	payload := bytes.Repeat([]byte("W"), 256)

	expectedIDs := make(map[string]bool, totalItems)
	for i := range totalItems {
		id := fmt.Sprintf("coldwheel-cron-%04d", i)
		expectedIDs[id] = true
		ptr := ptrs[i%numPtrs]
		pid, ep := queueGroupPartitionForScope(t, tbl, primaryQG, ptr.Scope.L4)
		tc.waitUntil(5*time.Second, fmt.Sprintf("enqueue cold item %s", id), func() bool {
			_, err := primaryQG.Enqueue(tc.ctx, pid, ep, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(id),
				GroupID: queueTestGroupID(uint64(5000 + i)),
				AtMS:    dueAtMS + int64((i%4)*1000) + int64(i%250),
				Payload: payload,
			})
			if err == nil {
				return true
			}
			if errors.Is(err, stqueue.ErrArenaFull) || errors.Is(err, stqueue.ErrOverlayFull) {
				tc.clk.Advance(30 * time.Millisecond)
				primaryQG.NotifyPersistedCommit()
				followerQG.NotifyPersistedCommit()
				return false
			}
			require.NoError(t, err)
			return false
		})
		if i%30 == 29 {
			tc.clk.Advance(30 * time.Millisecond)
			primaryQG.NotifyPersistedCommit()
		}
	}

	targetCommitted := primaryQG.CommittedLSN()
	tc.waitUntil(10*time.Second, "follower replicated and applied all 500 future items", func() bool {
		followerQG.NotifyPersistedCommit()
		return followerQG.AppliedLSN() >= targetCommitted &&
			followerQG.LastApplyError() == nil &&
			!followerQG.HasPendingApply()
	})

	require.NoError(t, tc.nodes[origPrimary].PersistKVCommitsNow())
	require.NoError(t, tc.nodes[survivingFollower].PersistKVCommitsNow())
	require.NoError(t, primaryQG.ReclaimWALContext(tc.ctx))
	require.NoError(t, followerQG.ReclaimWALContext(tc.ctx))

	followerStatsBefore := queueGroupAggStats(followerQG)
	require.Equal(t, int64(totalItems), followerStatsBefore.ColdItems,
		"expected all %d future items stored in follower cold storage (stats=%+v)", totalItems, followerStatsBefore)

	// Kill primary and promote survivingFollower.
	tc.stopNode(origPrimary)
	tc.waitUntil(10*time.Second, "survivingFollower promoted to primary with cold backlog", func() bool {
		cur, exists := tc.coord.Table().Shard(sid)
		if !exists || cur.Primary != survivingFollower || cur.MinCommittedTerm < cur.Term {
			return false
		}
		rep := tc.nodes[survivingFollower].Replica(sid)
		return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary &&
			!followerQG.IsFenced() && !followerQG.ReadyHub().IsResyncing()
	})

	require.Equal(t, int64(totalItems), queueGroupAggStats(followerQG).ColdItems,
		"promoted primary must retain all %d cold items before due time", totalItems)

	// Failover is complete; stop Controller before jumping SimClock so
	// the synthetic clock jump does not declare survivingFollower dead, and
	// immediately renew survivingFollower's primary lease at the advanced clock.
	tc.ctrl.Stop()

	// Advance SimClock past dueAtMS + 5s so all 500 cold items become simultaneously due.
	tc.clk.Advance(time.Duration(futureLeadMS+5_000) * time.Millisecond)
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
					LeaseTTLMS: 600_000,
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
						LeaseTTLMS: 600_000,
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

	require.Equal(t, expectedIDs, drainedIDs, "100%% of cold items must drain cleanly after failover")
	finalStats := queueGroupAggStats(followerQG)
	require.Equal(t, int64(0), finalStats.HotItems+finalStats.ColdItems)
	require.Equal(t, int64(0), finalStats.InProgItems)
	require.Equal(t, int64(0), finalStats.ColdItems)

	t.Logf("cold failover backlog drain: items=%d cold_items_before=%d elapsed=%v",
		totalItems, followerStatsBefore.ColdItems, drainElapsed)
	// the race detector and lockrank together slow the drain past the cron target.
	if !raceEnabled || !lockrank.Enabled {
		require.Less(t, drainElapsed, 2*time.Second,
			"cold-wheel failover backlog drain (%v) exceeded < 2s cron backlog target", drainElapsed)
	}
}

type catchupStartSpyTransport struct {
	inner RPCTransport

	mu             sync.Mutex
	catchupStarts  int
	blockFilesSeen map[uint32]int
	auxFilesSeen   map[uint32]int
}

func newCatchupStartSpyTransport(inner RPCTransport) *catchupStartSpyTransport {
	return &catchupStartSpyTransport{
		inner:          inner,
		blockFilesSeen: make(map[uint32]int),
		auxFilesSeen:   make(map[uint32]int),
	}
}

func (s *catchupStartSpyTransport) recordCatchupStart(reqBytes, respBytes []byte) {
	req, reqErr := DecodeCatchupStartReq(reqBytes)
	resp, respErr := DecodeCatchupStartResp(respBytes)
	if reqErr != nil || respErr != nil || !resp.OK {
		return
	}
	s.mu.Lock()
	s.catchupStarts++
	s.blockFilesSeen[req.ShardID] += len(resp.ColdBlocks)
	s.auxFilesSeen[req.ShardID] += len(resp.AuxSegments)
	s.mu.Unlock()
}

func (s *catchupStartSpyTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	respID, respBytes, err := s.inner.Call(ctx, addr, msgID, payload)
	if err == nil && msgID == MsgCatchupStartReq && respID == MsgCatchupStartResp {
		s.recordCatchupStart(payload, respBytes)
	}
	return respID, respBytes, err
}

func (s *catchupStartSpyTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	respID, respBytes, err := s.inner.CallBulk(ctx, addr, msgID, payload)
	if err == nil && msgID == MsgCatchupStartReq && respID == MsgCatchupStartResp {
		s.recordCatchupStart(payload, respBytes)
	}
	return respID, respBytes, err
}

func (s *catchupStartSpyTransport) counts(shardID uint32) (starts, blocks, aux int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.catchupStarts, s.blockFilesSeen[shardID], s.auxFilesSeen[shardID]
}

// TestQueueCluster3NodeProductionMountOptionsTCP checks failover with KV and
// queue shards sharing a cache.  the cold blocks and the index must
// both reach the new replica so it can serve every remaining item.
func TestQueueCluster3NodeProductionMountOptionsTCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	const (
		numNodes       = 3
		numKVShards    = 1
		numQueueShards = 2
		rf             = 2
		leaseTTL       = 600 * time.Millisecond
		maxDrift       = 50 * time.Millisecond
		reportInterval = 75 * time.Millisecond
	)

	nodeIDs := []string{"prod1", "prod2", "prod3"}
	azs := map[string]string{"prod1": "az-a", "prod2": "az-b", "prod3": "az-c"}
	dataDirs := make(map[string]string, numNodes)
	bootSeq := make(map[string]int, numNodes)
	addrs := make(map[string]string, numNodes)
	rawTransports := make(map[string]*tcp.Transport, numNodes)
	spyTransports := make(map[string]*catchupStartSpyTransport, numNodes)
	nodes := make(map[string]*Node, numNodes)
	var (
		handlerMu   sync.RWMutex
		handlers    = make(map[string]Handler, numNodes)
		closedMu    sync.Mutex
		closedNodes = make(map[string]bool, numNodes)
	)

	newNodeTCPTransport := func(id string) (*tcp.Transport, *catchupStartSpyTransport, string) {
		t.Helper()
		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: 2,
			BulkStreamsPerNode:    2,
		})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(callCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nodeID]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, ErrPeerUnavailable
			}
			return h(callCtx, msgID, payload)
		})
		require.NoError(t, err, "tcp listen %s", id)
		return tr, newCatchupStartSpyTransport(tr), addr
	}

	for _, id := range nodeIDs {
		dataDirs[id] = t.TempDir()
		bootSeq[id] = 1
		tr, spy, addr := newNodeTCPTransport(id)
		rawTransports[id] = tr
		spyTransports[id] = spy
		addrs[id] = addr
	}

	leaderNodeID := nodeIDs[1]
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   leaderNodeID,
		LeaderAddr: addrs[leaderNodeID],
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})
	t.Cleanup(func() { _ = coord.Close() })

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
	_, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		Nodes:          initNodes,
		RF:             rf,
		NumKVShards:    numKVShards,
		NumQueueShards: numQueueShards,
		LeaseTTLMS:     leaseTTL.Milliseconds(),
		MaxDriftMS:     maxDrift.Milliseconds(),
	})
	require.NoError(t, err)

	makeNodeConfig := func(id, addr, bootID string, tr RPCTransport) NodeConfig {
		return NodeConfig{
			NodeID:                      id,
			Addr:                        addr,
			AZ:                          azs[id],
			BootID:                      bootID,
			Voter:                       true,
			DataDir:                     dataDirs[id],
			Clock:                       clk,
			Coordinator:                 coord,
			Transport:                   tr,
			WALSegmentBytes:             32 << 10, // Small segments so ReclaimSharedWAL forces real 2-family catchup on wiped restart.
			WALKeepReplayBytes:          0,
			ReportInterval:              reportInterval,
			KeyTTL:                      24 * time.Hour,
			ClaimTTL:                    24 * time.Hour,
			KVUseMemEngine:              false,    // Real Pebble KV engine
			KVCacheBytes:                96 << 20, // 4 KV pool DBs * 4 * 4 MiB + 2 queue DBs * 2 * 4 MiB + 8 MiB min block cache = 88 MiB
			KVMemTableBytes:             4 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			QueueUseMemCold:             false,
			QueueUseMemColdIndex:        false,
			QueuePebblePoolDBs:          1,
			QueueColdIndexMemTableBytes: 4 << 20,
			QueueOverlayBytes:           4 << 20,
			NodeQueueArenaBudgetBytes:   64 << 10, // Tight 64 KiB arena forcing live cold spills on primary & followers
			QueueLeaderInterval:         40 * time.Millisecond,
			QueueMaintInterval:         250 * time.Millisecond,
			KVCommitPersistInterval:    20 * time.Millisecond,
			KVCommitPersistMinInterval: 5 * time.Millisecond,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(4 << 20),
				engine.WithMaxOverflowBytes(8 << 20),
				engine.WithMaxRuns(64),
			},
		}
	}

	stopNode := func(id string) {
		closedMu.Lock()
		if closedNodes[id] {
			closedMu.Unlock()
			return
		}
		closedNodes[id] = true
		n := nodes[id]
		tr := rawTransports[id]
		closedMu.Unlock()

		handlerMu.Lock()
		delete(handlers, id)
		handlerMu.Unlock()

		if n != nil {
			_ = n.Close()
		}
		if tr != nil {
			_ = tr.Close()
		}
	}

	wipeAndRestartNode := func(id string) *catchupStartSpyTransport {
		t.Helper()
		stopNode(id)

		require.NoError(t, os.RemoveAll(dataDirs[id]), "wipe DataDir for %s", id)
		require.NoError(t, os.MkdirAll(dataDirs[id], 0o755), "recreate DataDir for %s", id)

		closedMu.Lock()
		bootSeq[id]++
		bootID := fmt.Sprintf("%s-boot-%d", id, bootSeq[id])
		closedMu.Unlock()

		tr, spy, addr := newNodeTCPTransport(id)
		node, nErr := NewNode(makeNodeConfig(id, addr, bootID, spy))
		require.NoError(t, nErr, "restart NewNode %s", id)

		handlerMu.Lock()
		handlers[id] = node.HandleRPC
		handlerMu.Unlock()

		closedMu.Lock()
		rawTransports[id] = tr
		spyTransports[id] = spy
		addrs[id] = addr
		nodes[id] = node
		closedNodes[id] = false
		closedMu.Unlock()

		require.NoError(t, node.Start(ctx), "restart Start %s", id)
		return spy
	}

	t.Cleanup(func() {
		for _, id := range nodeIDs {
			stopNode(id)
		}
	})

	for _, id := range nodeIDs {
		node, nErr := NewNode(makeNodeConfig(id, addrs[id], fmt.Sprintf("%s-boot-%d", id, bootSeq[id]), spyTransports[id]))
		require.NoError(t, nErr, "NewNode %s", id)
		nodes[id] = node
		handlerMu.Lock()
		handlers[id] = node.HandleRPC
		handlerMu.Unlock()
	}
	for _, id := range nodeIDs {
		require.NoError(t, nodes[id].Start(ctx), "Start %s", id)
	}

	// Wait for all KV + Queue primaries to open with RF=2 InSync peers.
	queueTCPWaitUntil(t, 12*time.Second, "all KV and Queue shards open and RF=2 InSync", func() bool {
		tbl := coord.Table()
		if len(tbl.KVShardIDs) != numKVShards || len(tbl.QueueShardIDs) != numQueueShards {
			return false
		}
		for _, sr := range tbl.Shards {
			if sr.Kind != ShardKindKV && sr.Kind != ShardKindQueue {
				continue
			}
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term || len(sr.InSync) < rf {
				return false
			}
			rep := nodes[sr.Primary].Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() || rep.Mode() != ModePrimary {
				return false
			}
			if sr.Kind == ShardKindQueue {
				qg := nodes[sr.Primary].QueueGroup(sr.ShardID)
				if qg == nil || qg.IsFenced() || qg.ReadyHub().IsResyncing() {
					return false
				}
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				if nodes[peer].Replica(sr.ShardID) == nil {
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
		_, rErr := nodes[id].SendReport(ctx)
		require.NoError(t, rErr)
	}

	// Verify real Pebble KV + real PebbleColdIndex + shared bounded *pebble.Cache.
	var totalKVPebble, totalQueuePebble int
	for _, id := range nodeIDs {
		kvCnt, qCnt := nodes[id].mountedPebbleCounts()
		totalKVPebble += kvCnt
		totalQueuePebble += qCnt
		if kvCnt > 0 || qCnt > 0 {
			nodes[id].kvCacheMu.Lock()
			hasSharedCache := nodes[id].kvSharedCache != nil
			nodes[id].kvCacheMu.Unlock()
			require.True(t, hasSharedCache, "node %s must allocate shared bounded *pebble.Cache", id)
		}
	}
	// Each node hosting a KV replica lazily opens the full KV Pebble pool (DefaultKVNumDBs DBs);
	// with numKVShards=1 and rf=2, exactly rf nodes host a KV replica.
	require.Equal(t, numKVShards*rf*pebblepool.DefaultKVNumDBs, totalKVPebble, "each node hosting a KV replica must open the full KV Pebble pool")
	require.GreaterOrEqual(t, totalQueuePebble, rf, "each node hosting a Queue replica must open the Queue Pebble pool")

	seeds := make([]string, len(nodeIDs))
	for i, id := range nodeIDs {
		seeds[i] = addrs[id]
	}
	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	t.Cleanup(func() { _ = clientTr.Close() })

	// Leave MaxRetries=0 so the production defaultClientMaxRetries budget is exercised
	// directly across live TCP failover.
	client, err := NewClient(ClientConfig{
		Transport: clientTr,
		Seeds:     seeds,
		Clock:     clk,
	})
	require.NoError(t, err)

	// Pick a target queue shard whose primary is NOT leaderNodeID so killing it
	// preserves the coordinator leader and triggers clean failover.
	tbl := coord.Table()
	require.Len(t, tbl.QueueShardIDs, numQueueShards)
	sid0 := tbl.QueueShardIDs[0]
	sid1 := tbl.QueueShardIDs[1]
	sr0, ok := tbl.Shard(sid0)
	require.True(t, ok)
	if sr0.Primary == leaderNodeID {
		sid0, sid1 = sid1, sid0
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

	ctrl := NewController(coord, nodes[survivingFollower].ControllerConfig(ControllerConfig{
		Clock:                  clk,
		LeaseTTL:               leaseTTL,
		MaxDrift:               maxDrift,
		NodeDeadAfter:          400 * time.Millisecond,
		StepInterval:           50 * time.Millisecond,
		RF1CircuitBreakerRatio: 1.0,
	}))
	ctrl.Start(ctx)
	t.Cleanup(ctrl.Stop)

	// 1. Drive KV writes + readbacks on the real Pebble KV shard.
	const numKVKeys = 20
	kvKeys := make([]kvstore.Key, numKVKeys)
	for i := range numKVKeys {
		k := kvTestKey(t, kvstore.KindValue, "prod-e2e", fmt.Sprintf("kv-%02d", i))
		kvKeys[i] = k
		val := bytes.Repeat([]byte{byte('a' + (i % 26))}, 512)
		_, kErr := client.KVSet(ctx, kvstore.SetReq{Key: k, Value: val})
		require.NoError(t, kErr, "KVSet %d", i)
	}
	for i, k := range kvKeys {
		_, gotVal, gErr := client.KVGet(ctx, k)
		require.NoError(t, gErr, "KVGet %d", i)
		require.Equal(t, bytes.Repeat([]byte{byte('a' + (i % 26))}, 512), gotVal)
	}

	// 2. Enqueue 2 KiB payloads across both queue shards to force real cold
	// spills into ODirectFIFOWheelStore + PebbleColdIndex on primary & follower.
	nowMS := clk.NowMS()
	payload2K := bytes.Repeat([]byte("P"), 2048)
	ptrs0 := findQueuePointersForShard(t, tbl, sid0, 4)
	ptrs1 := findQueuePointersForShard(t, tbl, sid1, 2)

	expectedByShard := map[uint32]map[string]bool{
		sid0: make(map[string]bool),
		sid1: make(map[string]bool),
	}
	enqueueWithSpillRetry := func(sid uint32, ptr stqueue.PointerKey, id string, groupNum uint64, atMS int64) {
		t.Helper()
		queueTCPWaitUntil(t, 10*time.Second, "enqueue "+id, func() bool {
			_, eErr := client.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(id),
				GroupID: queueTestGroupID(groupNum),
				AtMS:    atMS,
				Payload: payload2K,
			})
			if eErr == nil || errors.Is(eErr, stqueue.ErrDuplicateItem) {
				return true
			}
			if errors.Is(eErr, stqueue.ErrArenaFull) || errors.Is(eErr, stqueue.ErrOverlayFull) {
				for _, nid := range nodeIDs {
					closedMu.Lock()
					isClosed := closedNodes[nid]
					n := nodes[nid]
					closedMu.Unlock()
					if !isClosed && n != nil {
						_ = n.PersistKVCommitsNow()
					}
				}
				return false
			}
			require.NoError(t, eErr, "enqueue %s", id)
			return false
		})
		expectedByShard[sid][id] = true
	}

	const (
		shard0Items = 48
		shard1Items = 24
	)
	for i := range shard0Items {
		enqueueWithSpillRetry(sid0, ptrs0[i%len(ptrs0)], fmt.Sprintf("prod-s0-%03d", i), uint64(1000+i), nowMS-500+int64(i))
	}
	for i := range shard1Items {
		enqueueWithSpillRetry(sid1, ptrs1[i%len(ptrs1)], fmt.Sprintf("prod-s1-%03d", i), uint64(2000+i), nowMS-500+int64(i))
	}

	// Verify live cold spills occurred on BOTH primary AND follower of sid0.
	origPrimaryQG := nodes[origPrimary].QueueGroup(sid0)
	followerQG := nodes[survivingFollower].QueueGroup(sid0)
	require.NotNil(t, origPrimaryQG)
	require.NotNil(t, followerQG)
	queueTCPWaitUntil(t, 10*time.Second, "live cold spills on both primary and follower of sid0", func() bool {
		_ = nodes[origPrimary].PersistKVCommitsNow()
		_ = nodes[survivingFollower].PersistKVCommitsNow()
		pStats := queueGroupAggStats(origPrimaryQG)
		fStats := queueGroupAggStats(followerQG)
		return pStats.ColdItems > 0 && fStats.ColdItems > 0 &&
			followerQG.AppliedLSN() >= origPrimaryQG.CommittedLSN()
	})
	t.Logf("pre-failover sid0 cold counts: primary=%d follower=%d",
		queueGroupAggStats(origPrimaryQG).ColdItems, queueGroupAggStats(followerQG).ColdItems)

	// 3. Normal lifecycle: QueueClaimWork -> QueueConfirmLease -> QueueExtendLease -> QueueAckLease.
	ownerID := testBytes16(0xD1)
	var seq uint64 = 1
	ackedByShard := map[uint32]map[string]bool{
		sid0: make(map[string]bool),
		sid1: make(map[string]bool),
	}

	for range 4 {
		cwResp, cwErr := client.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
			OwnerID:    ownerID,
			Seq:        seq,
			ClientID:   "prod-worker-pre",
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			MaxWait:    2 * time.Second,
		})
		seq++
		require.NoError(t, cwErr)
		require.Len(t, cwResp.Items, 1)
		it := cwResp.Items[0]
		require.Equal(t, payload2K, it.Payload)

		confExp, cErr := client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			LeaseTTLMS: 15_000,
			ClientID:   "prod-worker-pre",
		})
		require.NoError(t, cErr)
		require.Positive(t, confExp)

		extExp, eErr := client.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
			ItemIDHash:    it.ItemIDHash,
			LeaseToken:    it.LeaseToken,
			NewLeaseTTLMS: 25_000,
			ClientID:      "prod-worker-pre",
		})
		require.NoError(t, eErr)
		require.GreaterOrEqual(t, extExp, confExp)

		require.NoError(t, client.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			ClientID:   "prod-worker-pre",
		}))
		ackedByShard[sid0][string(it.ItemID)] = true
	}

	// 4.  only the confirmed lease reaches the follower through the WAL.
	cwA, err := client.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
		OwnerID:    ownerID,
		Seq:        seq,
		ClientID:   "prod-worker-fo-A",
		MaxItems:   1,
		LeaseTTLMS: 15_000,
		MaxWait:    2 * time.Second,
	})
	seq++
	require.NoError(t, err)
	require.Len(t, cwA.Items, 1)
	leaseA := cwA.Items[0]
	confExpA, err := client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: leaseA.ItemIDHash,
		LeaseToken: leaseA.LeaseToken,
		LeaseTTLMS: 20_000,
		ClientID:   "prod-worker-fo-A",
	})
	require.NoError(t, err)
	require.Positive(t, confExpA)

	cwB, err := client.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
		OwnerID:    ownerID,
		Seq:        seq,
		ClientID:   "prod-worker-fo-B",
		MaxItems:   1,
		LeaseTTLMS: 15_000,
		MaxWait:    2 * time.Second,
	})
	seq++
	require.NoError(t, err)
	require.Len(t, cwB.Items, 1)
	leaseB := cwB.Items[0]
	require.True(t, stqueue.IsVolatileLeaseToken(leaseB.LeaseToken))

	preKillCommitted := origPrimaryQG.CommittedLSN()
	queueTCPWaitUntil(t, 5*time.Second, "follower applied the confirmed lease before failover", func() bool {
		_ = nodes[survivingFollower].PersistKVCommitsNow()
		return followerQG.AppliedLSN() >= preKillCommitted && !followerQG.HasPendingApply()
	})

	// 5.  send both requests before promotion so the client has to retry.
	stopNode(origPrimary)

	var (
		foWG     sync.WaitGroup
		extExpA  int64
		extErrA  error
		confExpB int64
		confErrB error
	)
	foWG.Add(2)
	go func() {
		defer foWG.Done()
		extExpA, extErrA = client.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
			ItemIDHash:    leaseA.ItemIDHash,
			LeaseToken:    leaseA.LeaseToken,
			NewLeaseTTLMS: 30_000,
			ClientID:      "prod-worker-fo-A",
		})
	}()
	go func() {
		defer foWG.Done()
		confExpB, confErrB = client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: leaseB.ItemIDHash,
			LeaseToken: leaseB.LeaseToken,
			LeaseTTLMS: 30_000,
			ClientID:   "prod-worker-fo-B",
		})
	}()
	foWG.Wait()
	require.NoError(t, extErrA, "QueueExtendLease must survive live 3-node TCP primary failover cleanly")
	require.GreaterOrEqual(t, extExpA, confExpA)
	require.ErrorIs(t, confErrB, stqueue.ErrInvalidLease)
	require.Zero(t, confExpB)

	// Confirm survivingFollower is now the open primary of sid0.
	queueTCPWaitUntil(t, 5*time.Second, "survivingFollower promoted to primary of sid0", func() bool {
		cur, exists := coord.Table().Shard(sid0)
		return exists && cur.Primary == survivingFollower && cur.MinCommittedTerm >= cur.Term
	})

	// the new primary must offer the item from leaseB again during the drain.
	require.NoError(t, client.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: leaseA.ItemIDHash,
		LeaseToken: leaseA.LeaseToken,
		ClientID:   "prod-worker-fo-A",
	}))
	ackedByShard[sid0][string(leaseA.ItemID)] = true

	// 6. Enqueue extra 2 KiB items on the new primary so its WAL rotates past
	// segment 1, persist commits + reclaim WAL, then WIPE and restart origPrimary
	// to force a real 2-family (SnapshotFamilyBlock + SnapshotFamilyAux Pebble)
	// catchup install over TCP!
	for i := range 20 {
		enqueueWithSpillRetry(sid0, ptrs0[i%len(ptrs0)], fmt.Sprintf("prod-s0-postfo-%03d", i), uint64(3000+i), nowMS+int64(i))
	}
	queueTCPWaitUntil(t, 10*time.Second, "new primary spilled and reclaimed WAL before wiped follower restart", func() bool {
		_ = nodes[survivingFollower].PersistKVCommitsNow()
		_, _ = nodes[survivingFollower].ReclaimSharedWAL()
		w := nodes[survivingFollower].walCoord.WAL()
		return w != nil && w.Checkpoint(sid0) > 1 && queueGroupAggStats(followerQG).ColdItems > 0
	})

	restartedSpy := wipeAndRestartNode(origPrimary)

	queueTCPWaitUntil(t, 15*time.Second, "wiped follower completed 2-family catchup and rejoined InSync for sid0", func() bool {
		cur, exists := coord.Table().Shard(sid0)
		if !exists || len(cur.InSync) < rf {
			return false
		}
		foundRejoined := false
		for _, peer := range cur.InSync {
			if peer != cur.Primary {
				qg := nodes[peer].QueueGroup(sid0)
				rep := nodes[peer].Replica(sid0)
				if qg != nil && rep != nil && !qg.NeedsCatchup() && !rep.NeedsCatchup() {
					foundRejoined = true
				}
			}
		}
		return foundRejoined
	})

	// Verify a real 2-family (SnapshotFamilyBlock + SnapshotFamilyAux Pebble!)
	// catchup install occurred over TCP for sid0.
	starts, blockFiles, auxFiles := restartedSpy.counts(sid0)
	// If Controller placed sid0's replacement follower on the 3rd node instead
	// of origPrimary, check all live nodes' spy transports for sid0 catchup.
	if starts == 0 {
		for _, nid := range nodeIDs {
			if nid == survivingFollower {
				continue
			}
			s, b, a := spyTransports[nid].counts(sid0)
			starts += s
			blockFiles += b
			auxFiles += a
		}
	}
	require.Positive(t, starts, "wiped follower must perform snapshot catchup install over TCP for sid0")
	require.Positive(t, blockFiles, "2-family catchup install must transfer SnapshotFamilyBlock files")
	require.Positive(t, auxFiles, "2-family catchup install must transfer SnapshotFamilyAux (PebbleColdIndex) files")
	t.Logf("2-family TCP catchup verified for sid0: starts=%d block_files=%d aux_pebble_files=%d",
		starts, blockFiles, auxFiles)

	// 7. Drain all remaining items across both queue shards to 0 backlog.
	for _, sid := range []uint32{sid0, sid1} {
		expected := expectedByShard[sid]
		acked := ackedByShard[sid]
		for len(acked) < len(expected) {
			cwResp, cwErr := client.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
				OwnerID:    ownerID,
				Seq:        seq,
				ClientID:   "prod-drainer",
				MaxItems:   16,
				LeaseTTLMS: 15_000,
				MaxWait:    2 * time.Second,
			})
			seq++
			if errors.Is(cwErr, stqueue.ErrArenaFull) || errors.Is(cwErr, stqueue.ErrOverlayFull) {
				for _, nid := range nodeIDs {
					_ = nodes[nid].PersistKVCommitsNow()
				}
				time.Sleep(10 * time.Millisecond)
				continue
			}
			require.NoError(t, cwErr, "drain QueueClaimWork shard %d", sid)
			for _, it := range cwResp.Items {
				id := string(it.ItemID)
				require.True(t, expected[id], "unexpected item %q on shard %d", id, sid)
				require.False(t, acked[id], "duplicate item %q on shard %d", id, sid)
				require.Equal(t, payload2K, it.Payload)

				_, cErr := client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					LeaseTTLMS: 15_000,
					ClientID:   "prod-drainer",
				})
				require.NoError(t, cErr)

				require.NoError(t, client.QueueAckLease(ctx, stqueue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "prod-drainer",
				}))
				acked[id] = true
			}
		}
	}

	require.True(t, ackedByShard[sid0][string(leaseB.ItemID)], "the provisional item must be reclaimed after failover")

	// Verify KV entries remain intact across the entire failover + restart cycle.
	for i, k := range kvKeys {
		_, gotVal, gErr := client.KVGet(ctx, k)
		require.NoError(t, gErr, "post-drain KVGet %d", i)
		require.Equal(t, bytes.Repeat([]byte{byte('a' + (i % 26))}, 512), gotVal)
	}

	// Verify replica convergence to 0 backlog + UnhealthyError() == nil across all
	// live nodes and shards.
	queueTCPWaitUntil(t, 12*time.Second, "all queue replicas converged to 0 backlog and healthy", func() bool {
		for _, nid := range nodeIDs {
			_ = nodes[nid].PersistKVCommitsNow()
		}
		curTbl := coord.Table()
		for _, sid := range curTbl.QueueShardIDs {
			sr, exists := curTbl.Shard(sid)
			if !exists || len(sr.InSync) < rf {
				return false
			}
			for _, nid := range sr.InSync {
				qg := nodes[nid].QueueGroup(sid)
				if qg == nil || qg.HasPendingApply() || qg.LastApplyError() != nil || qg.UnhealthyError() != nil {
					return false
				}
				st := queueGroupAggStats(qg)
				if st.HotItems != 0 || st.InProgItems != 0 || st.ColdItems != 0 {
					return false
				}
			}
		}
		return true
	})

	for _, nid := range nodeIDs {
		n := nodes[nid]
		for _, sid := range coord.Table().KVShardIDs {
			if kvs := n.KVShard(sid); kvs != nil {
				require.NoError(t, kvs.UnhealthyError(), "node %s KVShard %d must be healthy", nid, sid)
			}
		}
		for _, sid := range coord.Table().QueueShardIDs {
			if qg := n.QueueGroup(sid); qg != nil {
				require.NoError(t, qg.UnhealthyError(), "node %s QueueGroup %d must be healthy", nid, sid)
			}
		}
	}
}

// TestQueueSingletonReplicaParityFailoverAndCatchup drives atomic singleton
// locks across all queue operations (Enqueue with duplicate/seenRing retries,
// follow-up step tracking, Requeue, AckLease, CancelItem, CancelPointer,
// CancelGroup, BulkCancel, MutateItemByID(Delete), ReleaseSingleton), cold
// spill, primary failover, and 2-family (Block + Pebble Aux) TCP snapshot
// catchup on a real 3-node TCP cluster, verifying primary and follower
// SingletonSnapshot() are bit-for-bit identical and VerifySingletonInvariants()
// == nil on every replica at every checkpoint.
func TestQueueSingletonReplicaParityFailoverAndCatchup(t *testing.T) {
	ctx := context.Background()
	const (
		numNodes       = 3
		numQueueShards = 2
		rf             = 2
		leaseTTL       = 600 * time.Millisecond
		maxDrift       = 50 * time.Millisecond
		reportInterval = 50 * time.Millisecond
	)

	clk := sys.NewRealClock()
	nodeIDs := []string{"n1", "n2", "n3"}
	azs := map[string]string{"n1": "az-a", "n2": "az-b", "n3": "az-c"}
	dataDirs := make(map[string]string, numNodes)
	addrs := make(map[string]string, numNodes)
	bootSeq := make(map[string]int, numNodes)

	var handlerMu sync.RWMutex
	handlers := make(map[string]func(context.Context, uint8, []byte) (uint8, []byte, error), numNodes)

	var closedMu sync.Mutex
	closedNodes := make(map[string]bool, numNodes)
	rawTransports := make(map[string]*tcp.Transport, numNodes)
	spyTransports := make(map[string]*catchupStartSpyTransport, numNodes)
	nodes := make(map[string]*Node, numNodes)

	newNodeTCPTransport := func(id string) (*tcp.Transport, *catchupStartSpyTransport, string) {
		t.Helper()
		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: 2,
			BulkStreamsPerNode:    2,
		})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(callCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nodeID]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, ErrPeerUnavailable
			}
			return h(callCtx, msgID, payload)
		})
		require.NoError(t, err, "tcp listen %s", id)
		return tr, newCatchupStartSpyTransport(tr), addr
	}

	for _, id := range nodeIDs {
		dataDirs[id] = t.TempDir()
		bootSeq[id] = 1
		tr, spy, addr := newNodeTCPTransport(id)
		rawTransports[id] = tr
		spyTransports[id] = spy
		addrs[id] = addr
	}

	leaderNodeID := nodeIDs[1]
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   leaderNodeID,
		LeaderAddr: addrs[leaderNodeID],
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})
	t.Cleanup(func() { _ = coord.Close() })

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
	_, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		Nodes:          initNodes,
		RF:             rf,
		NumQueueShards: numQueueShards,
		LeaseTTLMS:     leaseTTL.Milliseconds(),
		MaxDriftMS:     maxDrift.Milliseconds(),
	})
	require.NoError(t, err)

	makeNodeConfig := func(id, addr, bootID string, tr RPCTransport) NodeConfig {
		return NodeConfig{
			NodeID:                      id,
			Addr:                        addr,
			AZ:                          azs[id],
			BootID:                      bootID,
			Voter:                       true,
			DataDir:                     dataDirs[id],
			Clock:                       clk,
			Coordinator:                 coord,
			Transport:                   tr,
			WALSegmentBytes:             32 << 10,
			WALKeepReplayBytes:          0,
			ReportInterval:              reportInterval,
			KeyTTL:                      24 * time.Hour,
			ClaimTTL:                    24 * time.Hour,
			QueueUseMemCold:             false,
			QueueUseMemColdIndex:        false,
			QueuePebblePoolDBs:          1,
			QueueColdIndexMemTableBytes: 4 << 20,
			QueueOverlayBytes:           4 << 20,
			NodeQueueArenaBudgetBytes:   128 << 10,
			QueueLeaderInterval:         40 * time.Millisecond,
			QueueMaintInterval:         150 * time.Millisecond,
			KVCommitPersistInterval:    20 * time.Millisecond,
			KVCommitPersistMinInterval: 5 * time.Millisecond,
		}
	}

	stopNode := func(id string) {
		closedMu.Lock()
		if closedNodes[id] {
			closedMu.Unlock()
			return
		}
		closedNodes[id] = true
		n := nodes[id]
		tr := rawTransports[id]
		closedMu.Unlock()

		handlerMu.Lock()
		delete(handlers, id)
		handlerMu.Unlock()

		if n != nil {
			_ = n.Close()
		}
		if tr != nil {
			_ = tr.Close()
		}
	}

	wipeAndRestartNode := func(id string) *catchupStartSpyTransport {
		t.Helper()
		stopNode(id)

		require.NoError(t, os.RemoveAll(dataDirs[id]), "wipe DataDir for %s", id)
		require.NoError(t, os.MkdirAll(dataDirs[id], 0o755), "recreate DataDir for %s", id)

		closedMu.Lock()
		bootSeq[id]++
		bootID := fmt.Sprintf("%s-boot-%d", id, bootSeq[id])
		closedMu.Unlock()

		tr, spy, addr := newNodeTCPTransport(id)
		node, nErr := NewNode(makeNodeConfig(id, addr, bootID, spy))
		require.NoError(t, nErr, "restart NewNode %s", id)

		handlerMu.Lock()
		handlers[id] = node.HandleRPC
		handlerMu.Unlock()

		closedMu.Lock()
		rawTransports[id] = tr
		spyTransports[id] = spy
		addrs[id] = addr
		nodes[id] = node
		closedNodes[id] = false
		closedMu.Unlock()

		require.NoError(t, node.Start(ctx), "restart Start %s", id)
		return spy
	}

	t.Cleanup(func() {
		for _, id := range nodeIDs {
			stopNode(id)
		}
	})

	for _, id := range nodeIDs {
		node, nErr := NewNode(makeNodeConfig(id, addrs[id], fmt.Sprintf("%s-boot-%d", id, bootSeq[id]), spyTransports[id]))
		require.NoError(t, nErr, "NewNode %s", id)
		nodes[id] = node
		handlerMu.Lock()
		handlers[id] = node.HandleRPC
		handlerMu.Unlock()
	}
	for _, id := range nodeIDs {
		require.NoError(t, nodes[id].Start(ctx), "Start %s", id)
	}

	queueTCPWaitUntil(t, 12*time.Second, "queue shards open and RF=2 InSync", func() bool {
		tbl := coord.Table()
		if len(tbl.QueueShardIDs) != numQueueShards {
			return false
		}
		for _, sr := range tbl.Shards {
			if sr.Kind != ShardKindQueue {
				continue
			}
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term || len(sr.InSync) < rf {
				return false
			}
			rep := nodes[sr.Primary].Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() || rep.Mode() != ModePrimary {
				return false
			}
			qg := nodes[sr.Primary].QueueGroup(sr.ShardID)
			if qg == nil || qg.IsFenced() || qg.ReadyHub().IsResyncing() {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				if nodes[peer].Replica(sr.ShardID) == nil {
					return false
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					return false
				}
			}
		}
		return true
	})

	seeds := make([]string, len(nodeIDs))
	for i, id := range nodeIDs {
		seeds[i] = addrs[id]
	}
	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	t.Cleanup(func() { _ = clientTr.Close() })

	client, err := NewClient(ClientConfig{
		Transport: clientTr,
		Seeds:     seeds,
		Clock:     clk,
	})
	require.NoError(t, err)

	// Pick a queue shard whose primary is NOT leaderNodeID so killing it
	// preserves the coordinator leader and triggers clean failover.
	tbl := coord.Table()
	sid := tbl.QueueShardIDs[0]
	srInit, ok := tbl.Shard(sid)
	require.True(t, ok)
	if srInit.Primary == leaderNodeID {
		sid = tbl.QueueShardIDs[1]
		srInit, ok = tbl.Shard(sid)
		require.True(t, ok)
	}
	origPrimary := srInit.Primary
	require.NotEqual(t, leaderNodeID, origPrimary)
	var survivingFollower string
	for _, r := range srInit.InSync {
		if r != origPrimary {
			survivingFollower = r
			break
		}
	}
	require.NotEmpty(t, survivingFollower)

	ctrl := NewController(coord, nodes[survivingFollower].ControllerConfig(ControllerConfig{
		Clock:                  clk,
		LeaseTTL:               leaseTTL,
		MaxDrift:               maxDrift,
		NodeDeadAfter:          400 * time.Millisecond,
		StepInterval:           50 * time.Millisecond,
		RF1CircuitBreakerRatio: 1.0,
	}))
	ctrl.Start(ctx)
	t.Cleanup(ctrl.Stop)

	// Helper: assert all InSync replicas converged and have identical logical
	// singleton & enumerable digest state.
	assertReplicaSingletonParity := func(label string) {
		t.Helper()
		var primaryState queueGroupLogicalState
		queueTCPWaitUntil(t, 8*time.Second, "singleton parity: "+label, func() bool {
			sr, exists := coord.Table().Shard(sid)
			if !exists || sr.Primary == "" || len(sr.InSync) < rf {
				return false
			}
			pQG := nodes[sr.Primary].QueueGroup(sid)
			if pQG == nil || pQG.HasPendingApply() {
				return false
			}
			targetLSN := pQG.CommittedLSN()
			if pQG.AppliedLSN() < targetLSN {
				return false
			}
			pSnap, err := queueGroupSnapshotLogical(ctx, pQG)
			if err != nil {
				return false
			}
			for _, nid := range sr.InSync {
				qg := nodes[nid].QueueGroup(sid)
				if qg == nil || qg.HasPendingApply() || qg.AppliedLSN() < targetLSN {
					return false
				}
				fSnap, fErr := queueGroupSnapshotLogical(ctx, qg)
				if fErr != nil || !queueGroupLogicalEqual(pSnap, fSnap) {
					return false
				}
			}
			primaryState = pSnap
			return true
		})
		sr, exists := coord.Table().Shard(sid)
		require.True(t, exists)
		for _, nid := range sr.InSync {
			qg := nodes[nid].QueueGroup(sid)
			fSnap, err := queueGroupSnapshotLogical(ctx, qg)
			require.NoError(t, err, "%s node %s snapshot", label, nid)
			require.True(t, queueGroupLogicalEqual(primaryState, fSnap),
				"%s node %s logical state diverged from primary", label, nid)
		}
	}

	makeULIDGroup := func(tsMS int64, seq byte) [16]byte {
		var g [16]byte
		g[0] = byte(tsMS >> 40)
		g[1] = byte(tsMS >> 32)
		g[2] = byte(tsMS >> 24)
		g[3] = byte(tsMS >> 16)
		g[4] = byte(tsMS >> 8)
		g[5] = byte(tsMS)
		g[15] = seq
		return g
	}

	scopeL4 := findQueueGroupForShard(t, coord.Table(), sid, 8101)
	ptr1 := makeQueuePointerForGroup(scopeL4, 1, 10)
	ptr2 := makeQueuePointerForGroup(scopeL4, 2, 20)
	ptr3 := makeQueuePointerForGroup(scopeL4, 3, 30)
	nowMS := clk.NowMS()

	// 1. Acquire lock kAck with run1 (step 1 + follow-up step 2), verify conflict for run2,
	//    Requeue step 1 (preserves lock), Ack step 1 (keeps lock via step 2), Ack step 2 (releases lock!),
	//    then seenRing retry of step 1 (ErrIdempotentDuplicate, MUST NOT re-acquire!).
	kAck := stqueue.HashSingletonKey("tcp-sgl-ack")
	run1 := makeULIDGroup(nowMS, 1)
	run2 := makeULIDGroup(nowMS, 2)

	enq1, err := client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("sgl-ack-1"),
		GroupID:          run1,
		AtMS:             nowMS - 10,
		Payload:          []byte("p1"),
		SingletonKeyHash: kAck,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	// Duplicate live enqueue returns ErrDuplicateItem (not ErrSingletonExists).
	_, err = client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("sgl-ack-1"),
		GroupID:          run2,
		AtMS:             nowMS - 10,
		Payload:          []byte("p1-dup"),
		SingletonKeyHash: kAck,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.ErrorIs(t, err, stqueue.ErrDuplicateItem)
	// Conflict by run2 returns ErrSingletonExists.
	_, err = client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("sgl-ack-conflict"),
		GroupID:          run2,
		AtMS:             nowMS - 10,
		Payload:          []byte("p-conflict"),
		SingletonKeyHash: kAck,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.ErrorIs(t, err, stqueue.ErrSingletonExists)

	// Follow-up step 2 for run1.
	enq2, err := client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer:        ptr2,
		ItemID:         []byte("sgl-ack-2"),
		GroupID:        run1,
		AtMS:           nowMS - 5,
		Payload:        []byte("p2"),
		TrackSingleton: true,
	})
	require.NoError(t, err)
	gotOwner, found, err := client.QueueGetSingleton(ctx, scopeL4, kAck)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, run1, gotOwner)
	assertReplicaSingletonParity("after_enq_step1_step2")

	// Claim step 1, Requeue to ptr1 at nowMS-1 -> lock stays held.
	cb1, err := client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{Pointer: ptr1, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w1"})
	require.NoError(t, err)
	require.Len(t, cb1.Items, 1)
	require.NoError(t, client.QueueRequeue(ctx, stqueue.RequeueReq{
		ItemIDHash: enq1.ItemIDHash,
		LeaseToken: cb1.Items[0].LeaseToken,
		NewAtMS:    nowMS - 1,
		ClientID:   "w1",
	}))
	assertReplicaSingletonParity("after_requeue_step1")

	// Claim & Ack step 1 -> lock stays held because step 2 is live!
	cb1b, err := client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{Pointer: ptr1, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w1"})
	require.NoError(t, err)
	require.Len(t, cb1b.Items, 1)
	require.NoError(t, client.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash:       enq1.ItemIDHash,
		LeaseToken:       cb1b.Items[0].LeaseToken,
		ClientID:         "w1",
		IdempotencyTTLMS: 60_000,
	}))
	gotOwner, found, err = client.QueueGetSingleton(ctx, scopeL4, kAck)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, run1, gotOwner)

	// Claim & Ack step 2 -> lock atomically released!
	cb2, err := client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{Pointer: ptr2, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w1"})
	require.NoError(t, err)
	require.Len(t, cb2.Items, 1)
	require.NoError(t, client.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash:       enq2.ItemIDHash,
		LeaseToken:       cb2.Items[0].LeaseToken,
		ClientID:         "w1",
		IdempotencyTTLMS: 60_000,
	}))
	_, found, err = client.QueueGetSingleton(ctx, scopeL4, kAck)
	require.NoError(t, err)
	require.False(t, found)

	// seenRing retry of step 1 by run2 MUST return ErrIdempotentDuplicate and NOT acquire kAck!
	_, err = client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("sgl-ack-1"),
		GroupID:          run2,
		AtMS:             nowMS,
		Payload:          []byte("p1-retry"),
		SingletonKeyHash: kAck,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.ErrorIs(t, err, stqueue.ErrIdempotentDuplicate)
	_, found, err = client.QueueGetSingleton(ctx, scopeL4, kAck)
	require.NoError(t, err)
	require.False(t, found)
	assertReplicaSingletonParity("after_ack_and_seenring_retry")

	// 2. Test CancelItem, CancelPointer, CancelGroup, BulkCancel, MutateItemByID(Delete),
	//    ReleaseSingleton, plus cold-spilled singleton locks that survive failover & catchup!
	kCItem := stqueue.HashSingletonKey("tcp-sgl-citem")
	kCGroup := stqueue.HashSingletonKey("tcp-sgl-cgroup")
	kCPtr := stqueue.HashSingletonKey("tcp-sgl-cptr")
	kCBulk := stqueue.HashSingletonKey("tcp-sgl-cbulk")
	kDel := stqueue.HashSingletonKey("tcp-sgl-del")
	kRel := stqueue.HashSingletonKey("tcp-sgl-rel")
	kColdSurvive1 := stqueue.HashSingletonKey("tcp-sgl-cold-survive-1")
	kColdSurvive2 := stqueue.HashSingletonKey("tcp-sgl-cold-survive-2")

	gCItem := makeULIDGroup(nowMS, 10)
	gCGroup := makeULIDGroup(nowMS, 11)
	gCPtr := makeULIDGroup(nowMS, 12)
	gCBulk := makeULIDGroup(nowMS+50_000, 13)
	gDel := makeULIDGroup(nowMS, 14)
	gRel := makeULIDGroup(nowMS, 15)
	gSurvive1 := makeULIDGroup(nowMS, 16)
	gSurvive2 := makeULIDGroup(nowMS, 17)

	enqSgl := func(ptr stqueue.PointerKey, id string, gid, kh [16]byte, at int64, payload []byte) stqueue.ItemKey {
		t.Helper()
		r, eErr := client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer:          ptr,
			ItemID:           []byte(id),
			GroupID:          gid,
			AtMS:             at,
			Payload:          payload,
			SingletonKeyHash: kh,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		})
		require.NoError(t, eErr)
		return r.ItemIDHash
	}

	hCItem := enqSgl(ptr1, "citem-1", gCItem, kCItem, nowMS+60_000, []byte("ci"))
	_ = enqSgl(ptr1, "cgroup-1", gCGroup, kCGroup, nowMS+60_000, []byte("cg"))
	_ = enqSgl(ptr3, "cptr-1", gCPtr, kCPtr, nowMS+60_000, []byte("cp"))
	_ = enqSgl(ptr1, "cbulk-1", gCBulk, kCBulk, nowMS+60_000, []byte("cb"))
	hDel := enqSgl(ptr1, "del-1", gDel, kDel, nowMS+60_000, []byte("dl"))
	_ = enqSgl(ptr1, "rel-1", gRel, kRel, nowMS+60_000, []byte("rl"))

	// CancelItem
	require.NoError(t, client.QueueCancelItem(ctx, stqueue.CancelItemReq{Pointer: ptr1, ItemIDHash: hCItem, GroupID: gCItem}))
	_, found, err = client.QueueGetSingleton(ctx, scopeL4, kCItem)
	require.NoError(t, err)
	require.False(t, found)

	// CancelGroup
	require.NoError(t, client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{GroupID: gCGroup, GroupScope: scopeL4}))
	_, found, err = client.QueueGetSingleton(ctx, scopeL4, kCGroup)
	require.NoError(t, err)
	require.False(t, found)

	// CancelPointer
	require.NoError(t, client.QueueCancelPointer(ctx, ptr3))
	_, found, err = client.QueueGetSingleton(ctx, scopeL4, kCPtr)
	require.NoError(t, err)
	require.False(t, found)

	// BulkCancel
	require.NoError(t, client.QueueBulkCancel(ctx, stqueue.BulkCancelReq{
		GroupScope: scopeL4,
		StartMS:    nowMS + 40_000,
		EndMS:      nowMS + 60_000,
	}))
	_, found, err = client.QueueGetSingleton(ctx, scopeL4, kCBulk)
	require.NoError(t, err)
	require.False(t, found)

	// MutateItemByID(Delete)
	require.NoError(t, client.QueueMutateItemByID(ctx, stqueue.MutateItemByIDReq{
		ItemIDHash:       hDel,
		GroupScope:       scopeL4,
		Delete:           true,
		IdempotencyTTLMS: 60_000,
	}))
	_, found, err = client.QueueGetSingleton(ctx, scopeL4, kDel)
	require.NoError(t, err)
	require.False(t, found)

	// ReleaseSingleton CAS mismatch then match
	_, released, err := client.QueueReleaseSingleton(ctx, stqueue.ReleaseSingletonReq{
		ScopeL4:         scopeL4,
		KeyHash:         kRel,
		ExpectedGroupID: gDel,
	})
	require.NoError(t, err)
	require.False(t, released)
	prevGID, released, err := client.QueueReleaseSingleton(ctx, stqueue.ReleaseSingletonReq{
		ScopeL4:         scopeL4,
		KeyHash:         kRel,
		ExpectedGroupID: gRel,
	})
	require.NoError(t, err)
	require.True(t, released)
	require.Equal(t, gRel, prevGID)
	_, found, err = client.QueueGetSingleton(ctx, scopeL4, kRel)
	require.NoError(t, err)
	require.False(t, found)
	assertReplicaSingletonParity("after_all_cancel_delete_release")

	// 3. Enqueue surviving singleton locks + 2KiB bulk items to force cold spill
	//    and WAL rotation, verify parity before & after primary failover and
	//    after wiped-follower 2-family snapshot catchup!
	bigPayload := bytes.Repeat([]byte("S"), 2048)
	_ = enqSgl(ptr2, "survive-1a", gSurvive1, kColdSurvive1, nowMS+1000, bigPayload)
	_, err = client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer:        ptr2,
		ItemID:         []byte("survive-1b"),
		GroupID:        gSurvive1,
		AtMS:           nowMS + 1001,
		Payload:        bigPayload,
		TrackSingleton: true,
	})
	require.NoError(t, err)
	_ = enqSgl(ptr2, "survive-2a", gSurvive2, kColdSurvive2, nowMS+1002, bigPayload)
	for i := range 25 {
		_, err = client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte(fmt.Sprintf("cold-pad-%02d", i)),
			GroupID: makeULIDGroup(nowMS, byte(40+i)),
			AtMS:    nowMS + 2000 + int64(i),
			Payload: bigPayload,
		})
		require.NoError(t, err)
	}
	assertReplicaSingletonParity("before_failover_with_cold_spill")

	// Kill original primary and wait for survivingFollower to promote!
	stopNode(origPrimary)

	queueTCPWaitUntil(t, 10*time.Second, "survivingFollower promoted after primary crash", func() bool {
		cur, exists := coord.Table().Shard(sid)
		return exists && cur.Primary == survivingFollower && cur.MinCommittedTerm >= cur.Term
	})

	// Verify both surviving singleton locks survived failover!
	got1, found1, err := client.QueueGetSingleton(ctx, scopeL4, kColdSurvive1)
	require.NoError(t, err)
	require.True(t, found1)
	require.Equal(t, gSurvive1, got1)
	got2, found2, err := client.QueueGetSingleton(ctx, scopeL4, kColdSurvive2)
	require.NoError(t, err)
	require.True(t, found2)
	require.Equal(t, gSurvive2, got2)

	// Push extra 2KiB items on new primary + reclaim WAL to force 2-family catchup on wiped origPrimary!
	for i := range 25 {
		_, err = client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte(fmt.Sprintf("post-fo-pad-%02d", i)),
			GroupID: makeULIDGroup(nowMS, byte(80+i)),
			AtMS:    nowMS + 3000 + int64(i),
			Payload: bigPayload,
		})
		require.NoError(t, err)
	}
	newPrimaryQG := nodes[survivingFollower].QueueGroup(sid)
	queueTCPWaitUntil(t, 10*time.Second, "new primary spilled and reclaimed WAL", func() bool {
		_ = nodes[survivingFollower].PersistKVCommitsNow()
		_, _ = nodes[survivingFollower].ReclaimSharedWAL()
		w := nodes[survivingFollower].walCoord.WAL()
		return w != nil && w.Checkpoint(sid) > 1 && queueGroupAggStats(newPrimaryQG).ColdItems > 0
	})

	// Wipe origPrimary's disk and restart it to force 2-family snapshot catchup over TCP!
	restartedSpy := wipeAndRestartNode(origPrimary)

	queueTCPWaitUntil(t, 15*time.Second, "wiped follower completed 2-family catchup and rejoined InSync", func() bool {
		cur, exists := coord.Table().Shard(sid)
		if !exists || len(cur.InSync) < rf {
			return false
		}
		for _, peer := range cur.InSync {
			if peer != cur.Primary {
				qg := nodes[peer].QueueGroup(sid)
				rep := nodes[peer].Replica(sid)
				if qg != nil && rep != nil && !qg.NeedsCatchup() && !rep.NeedsCatchup() {
					return true
				}
			}
		}
		return false
	})

	starts, blockFiles, auxFiles := restartedSpy.counts(sid)
	if starts == 0 {
		for _, nid := range nodeIDs {
			if nid == survivingFollower {
				continue
			}
			s, b, a := spyTransports[nid].counts(sid)
			starts += s
			blockFiles += b
			auxFiles += a
		}
	}
	require.Positive(t, starts, "wiped follower must install snapshot over TCP")
	require.Positive(t, blockFiles, "2-family catchup must transfer SnapshotFamilyBlock files")
	require.Positive(t, auxFiles, "2-family catchup must transfer SnapshotFamilyAux files")

	// Assert bit-for-bit identical SingletonSnapshot() across primary and caught-up follower!
	assertReplicaSingletonParity("after_failover_and_2family_catchup")
}
