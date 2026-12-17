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
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// Production 3-Node TCP Cluster Harness for FinalizeOnEmpty Verification
// ============================================================================

const finalizeArenaChunkBytes int64 = 64 // Dedicated finalize slab chunk size for payload-free F

type finalizeProdCluster struct {
	t                    *testing.T
	clk                  sys.Clock
	coord                *MemCoordinator
	ctrl                 *Controller
	nodeIDs              []string
	azs                  map[string]string
	dataDirs             map[string]string
	bootSeq              map[string]int
	addrs                map[string]string
	rawTransports        map[string]*tcp.Transport
	spyTransports        map[string]*catchupStartSpyTransport
	nodes                map[string]*Node
	handlerMu            sync.RWMutex
	handlers             map[string]Handler
	closedMu             sync.Mutex
	closedNodes          map[string]bool
	clientTr             *tcp.Transport
	client               *Client
	leaderNodeID         string
	sid0                 uint32
	sid1                 uint32
	origPrimary          string
	survivingFollower    string
	arenaMaxBytes        int64
	finalizePoolMaxBytes int64
	maxKHot              int
	minKHot              int
	l0SlotMaxBytes       int64
	queueLeaderIntv      time.Duration
	queueMaintIntv       time.Duration
	kvPersistIntv        time.Duration
	kvPersistMinIntv     time.Duration
	handlerWrap          func(id string, h Handler) Handler
	ctx                  context.Context
	cancel               context.CancelFunc
}

type finalizeProdClusterOpts struct {
	arenaMaxBytes        int64
	finalizePoolMaxBytes int64
	maxKHot              int
	minKHot              int
	l0SlotMaxBytes       int64
	queueLeaderIntv      time.Duration
	queueMaintIntv       time.Duration
	// kvPersistIntv and kvPersistMinIntv set how often a follower applies
	// committed queue records.  a longer interval leaves a deferred-apply
	// backlog on the follower.
	kvPersistIntv    time.Duration
	kvPersistMinIntv time.Duration
	// ctxTimeout bounds the whole cluster context.  the default is 90s.
	ctxTimeout time.Duration
}

func newFinalizeProdCluster(t *testing.T, opts finalizeProdClusterOpts) *finalizeProdCluster {
	t.Helper()

	if opts.arenaMaxBytes <= 0 {
		opts.arenaMaxBytes = 128 << 10
	}
	if opts.maxKHot <= 0 {
		opts.maxKHot = 4
	}
	if opts.minKHot <= 0 {
		opts.minKHot = 1
	}
	if opts.l0SlotMaxBytes <= 0 {
		opts.l0SlotMaxBytes = 1 << 10
	}
	if opts.queueLeaderIntv <= 0 {
		opts.queueLeaderIntv = 40 * time.Millisecond
	}
	if opts.queueMaintIntv <= 0 {
		opts.queueMaintIntv = 150 * time.Millisecond
	}
	if opts.kvPersistIntv <= 0 {
		opts.kvPersistIntv = 20 * time.Millisecond
	}
	if opts.kvPersistMinIntv <= 0 {
		opts.kvPersistMinIntv = 5 * time.Millisecond
	}
	if opts.ctxTimeout <= 0 {
		opts.ctxTimeout = 90 * time.Second
	}

	const (
		numNodes       = 3
		numQueueShards = 2
		rf             = 2
		leaseTTL       = 600 * time.Millisecond
		maxDrift       = 50 * time.Millisecond
		reportInterval = 60 * time.Millisecond
	)

	ctx, cancel := context.WithTimeout(context.Background(), opts.ctxTimeout)
	clk := sys.NewRealClock()
	fc := &finalizeProdCluster{
		t:                    t,
		clk:                  clk,
		nodeIDs:              []string{"fin1", "fin2", "fin3"},
		azs:                  map[string]string{"fin1": "az-a", "fin2": "az-b", "fin3": "az-c"},
		dataDirs:             make(map[string]string, numNodes),
		bootSeq:              make(map[string]int, numNodes),
		addrs:                make(map[string]string, numNodes),
		rawTransports:        make(map[string]*tcp.Transport, numNodes),
		spyTransports:        make(map[string]*catchupStartSpyTransport, numNodes),
		nodes:                make(map[string]*Node, numNodes),
		handlers:             make(map[string]Handler, numNodes),
		closedNodes:          make(map[string]bool, numNodes),
		arenaMaxBytes:        opts.arenaMaxBytes,
		finalizePoolMaxBytes: opts.finalizePoolMaxBytes,
		maxKHot:              opts.maxKHot,
		minKHot:              opts.minKHot,
		l0SlotMaxBytes:       opts.l0SlotMaxBytes,
		queueLeaderIntv:      opts.queueLeaderIntv,
		queueMaintIntv:       opts.queueMaintIntv,
		kvPersistIntv:        opts.kvPersistIntv,
		kvPersistMinIntv:     opts.kvPersistMinIntv,
		ctx:                  ctx,
		cancel:               cancel,
	}

	for _, id := range fc.nodeIDs {
		fc.dataDirs[id] = t.TempDir()
		fc.bootSeq[id] = 1
		tr, spy, addr := fc.newNodeTCPTransport(id)
		fc.rawTransports[id] = tr
		fc.spyTransports[id] = spy
		fc.addrs[id] = addr
	}

	fc.leaderNodeID = fc.nodeIDs[1]
	fc.coord = NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   fc.leaderNodeID,
		LeaderAddr: fc.addrs[fc.leaderNodeID],
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})

	initNodes := make([]NodeRow, numNodes)
	for i, id := range fc.nodeIDs {
		initNodes[i] = NodeRow{
			ID:     id,
			Addr:   fc.addrs[id],
			AZ:     fc.azs[id],
			BootID: fmt.Sprintf("%s-boot-%d", id, fc.bootSeq[id]),
			Voter:  true,
		}
	}
	_, err := fc.coord.Propose(ctx, Command{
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

	for _, id := range fc.nodeIDs {
		node, nErr := NewNode(fc.makeNodeConfig(id, fc.addrs[id], fmt.Sprintf("%s-boot-%d", id, fc.bootSeq[id]), fc.spyTransports[id]))
		require.NoError(t, nErr, "NewNode %s", id)
		fc.nodes[id] = node
		fc.handlerMu.Lock()
		fc.handlers[id] = node.HandleRPC
		fc.handlerMu.Unlock()
	}

	t.Cleanup(fc.close)

	for _, id := range fc.nodeIDs {
		require.NoError(t, fc.nodes[id].Start(ctx), "Start %s", id)
	}

	queueTCPWaitUntil(t, 12*time.Second, "finalize prod cluster queue shards open and RF=2 InSync", func() bool {
		tbl := fc.coord.Table()
		if len(tbl.QueueShardIDs) != numQueueShards {
			return false
		}
		for _, sid := range tbl.QueueShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term || len(sr.InSync) < rf {
				return false
			}
			rep := fc.nodes[sr.Primary].Replica(sid)
			qs := fc.nodes[sr.Primary].QueueShard(sid)
			if rep == nil || qs == nil || !rep.IsOpen() || rep.Mode() != ModePrimary || qs.IsFenced() || qs.ReadyHub().IsResyncing() {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				if fc.nodes[peer].Replica(sid) == nil {
					return false
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					return false
				}
			}
		}
		return true
	})

	for _, id := range fc.nodeIDs {
		_, rErr := fc.nodes[id].SendReport(ctx)
		require.NoError(t, rErr)
	}

	// Verify real PebbleColdIndex + shared bounded *pebble.Cache mounted on all queue replicas.
	var totalQueuePebble int
	for _, id := range fc.nodeIDs {
		_, qCnt := fc.nodes[id].mountedPebbleCounts()
		totalQueuePebble += qCnt
		if qCnt > 0 {
			fc.nodes[id].kvCacheMu.Lock()
			hasSharedCache := fc.nodes[id].kvSharedCache != nil
			fc.nodes[id].kvCacheMu.Unlock()
			require.True(t, hasSharedCache, "node %s must allocate shared bounded *pebble.Cache", id)
		}
	}
	require.Equal(t, numQueueShards*rf, totalQueuePebble, "all queue replicas must mount real PebbleColdIndex")

	tbl := fc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, numQueueShards)
	fc.sid0 = tbl.QueueShardIDs[0]
	fc.sid1 = tbl.QueueShardIDs[1]
	sr0, ok := tbl.Shard(fc.sid0)
	require.True(t, ok)
	if sr0.Primary == fc.leaderNodeID {
		fc.sid0, fc.sid1 = fc.sid1, fc.sid0
		sr0, ok = tbl.Shard(fc.sid0)
		require.True(t, ok)
	}
	fc.origPrimary = sr0.Primary
	require.NotEqual(t, fc.leaderNodeID, fc.origPrimary)
	for _, r := range sr0.InSync {
		if r != fc.origPrimary {
			fc.survivingFollower = r
			break
		}
	}
	require.NotEmpty(t, fc.survivingFollower)

	fc.ctrl = NewController(fc.coord, fc.nodes[fc.survivingFollower].ControllerConfig(ControllerConfig{
		Clock:                  clk,
		LeaseTTL:               leaseTTL,
		MaxDrift:               maxDrift,
		NodeDeadAfter:          400 * time.Millisecond,
		StepInterval:           50 * time.Millisecond,
		RF1CircuitBreakerRatio: 1.0,
	}))
	fc.ctrl.Start(ctx)

	fc.clientTr = tcp.New(tcp.Config{
		ControlStreamsPerNode: 4,
		BulkStreamsPerNode:    4,
	})
	fc.client = fc.newClient(fc.clientTr)
	return fc
}

func (fc *finalizeProdCluster) newNodeTCPTransport(id string) (*tcp.Transport, *catchupStartSpyTransport, string) {
	fc.t.Helper()
	tr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	nodeID := id
	addr, err := tr.Listen("127.0.0.1:0", func(callCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		fc.handlerMu.RLock()
		h := fc.handlers[nodeID]
		fc.handlerMu.RUnlock()
		if h == nil {
			return 0, nil, ErrPeerUnavailable
		}
		return h(callCtx, msgID, payload)
	})
	require.NoError(fc.t, err, "tcp listen %s", id)
	return tr, newCatchupStartSpyTransport(tr), addr
}

func (fc *finalizeProdCluster) makeNodeConfig(id, addr, bootID string, tr RPCTransport) NodeConfig {
	return NodeConfig{
		NodeID:                      id,
		Addr:                        addr,
		AZ:                          fc.azs[id],
		BootID:                      bootID,
		Voter:                       true,
		DataDir:                     fc.dataDirs[id],
		Clock:                       fc.clk,
		Coordinator:                 fc.coord,
		Transport:                   tr,
		WALSegmentBytes:             32 << 10, // Small WAL segments so ReclaimWAL forces real 2-family catchup on wiped restart.
		WALKeepReplayBytes:          0,
		ReportInterval:              60 * time.Millisecond,
		KeyTTL:                      24 * time.Hour,
		ClaimTTL:                    24 * time.Hour,
		KVCacheBytes:                64 << 20,
		KVMinBlockCacheBytes:        8 << 20,
		QueueUseMemCold:             false, // Real ODirectFIFOWheelStore on DataDir
		QueueUseMemColdIndex:        false, // Real PebbleColdIndex sharing node's bounded *pebble.Cache
		QueueColdIndexMemTableBytes: 4 << 20,
		QueueTableOpts: func(_ uint32) queueengine.TableOptions {
			return queueengine.TableOptions{
				OverlayBytes:         4 << 20,
				ArenaMaxBytes:        fc.arenaMaxBytes,
				FinalizePoolMaxBytes: fc.finalizePoolMaxBytes,
				MaxKHot:              fc.maxKHot,
				MinKHot:              fc.minKHot,
				L0SlotMaxBytes:       fc.l0SlotMaxBytes,
			}
		},
		QueueLeaderInterval:        fc.queueLeaderIntv,
		QueueMaintInterval:         fc.queueMaintIntv,
		KVCommitPersistInterval:    fc.kvPersistIntv,
		KVCommitPersistMinInterval: fc.kvPersistMinIntv,
	}
}

func (fc *finalizeProdCluster) newClient(tr RPCTransport) *Client {
	fc.t.Helper()
	seeds := make([]string, len(fc.nodeIDs))
	fc.closedMu.Lock()
	for i, id := range fc.nodeIDs {
		seeds[i] = fc.addrs[id]
	}
	fc.closedMu.Unlock()
	c, err := NewClient(ClientConfig{
		Transport:    tr,
		Seeds:        seeds,
		Clock:        fc.clk,
		MaxRetries:   16,
		RetryBackoff: 10 * time.Millisecond,
	})
	require.NoError(fc.t, err)
	return c
}

func (fc *finalizeProdCluster) stopNode(id string) {
	fc.closedMu.Lock()
	if fc.closedNodes[id] {
		fc.closedMu.Unlock()
		return
	}
	fc.closedNodes[id] = true
	n := fc.nodes[id]
	tr := fc.rawTransports[id]
	fc.closedMu.Unlock()

	fc.handlerMu.Lock()
	delete(fc.handlers, id)
	fc.handlerMu.Unlock()

	if n != nil {
		_ = n.Close()
	}
	if tr != nil {
		_ = tr.Close()
	}
}

func (fc *finalizeProdCluster) wipeAndRestartNode(id string) *catchupStartSpyTransport {
	fc.t.Helper()
	fc.stopNode(id)

	require.NoError(fc.t, os.RemoveAll(fc.dataDirs[id]), "wipe DataDir for %s", id)
	require.NoError(fc.t, os.MkdirAll(fc.dataDirs[id], 0o755), "recreate DataDir for %s", id)

	fc.closedMu.Lock()
	fc.bootSeq[id]++
	bootID := fmt.Sprintf("%s-boot-%d", id, fc.bootSeq[id])
	fc.closedMu.Unlock()

	tr, spy, addr := fc.newNodeTCPTransport(id)
	node, nErr := NewNode(fc.makeNodeConfig(id, addr, bootID, spy))
	require.NoError(fc.t, nErr, "restart NewNode %s", id)

	fc.handlerMu.Lock()
	fc.handlers[id] = fc.wrapHandlerLocked(id, node.HandleRPC)
	fc.handlerMu.Unlock()

	fc.closedMu.Lock()
	fc.rawTransports[id] = tr
	fc.spyTransports[id] = spy
	fc.addrs[id] = addr
	fc.nodes[id] = node
	fc.closedNodes[id] = false
	fc.closedMu.Unlock()

	require.NoError(fc.t, node.Start(fc.ctx), "restart Start %s", id)
	return spy
}

// wrapHandlerLocked returns h wrapped by fc.handlerWrap.  the caller must
// lock fc.handlerMu.
func (fc *finalizeProdCluster) wrapHandlerLocked(id string, h Handler) Handler {
	if fc.handlerWrap == nil {
		return h
	}
	return fc.handlerWrap(id, h)
}

// setHandlerWrap wraps the RPC handler of every live node now and of every
// node that restarts later.
func (fc *finalizeProdCluster) setHandlerWrap(wrap func(id string, h Handler) Handler) {
	fc.handlerMu.Lock()
	defer fc.handlerMu.Unlock()
	fc.handlerWrap = wrap
	for id := range fc.handlers {
		if n := fc.nodes[id]; n != nil {
			fc.handlers[id] = fc.wrapHandlerLocked(id, n.HandleRPC)
		}
	}
}

func (fc *finalizeProdCluster) close() {
	if fc.ctrl != nil {
		fc.ctrl.Stop()
	}
	fc.cancel()
	if fc.clientTr != nil {
		_ = fc.clientTr.Close()
	}
	for _, id := range fc.nodeIDs {
		fc.stopNode(id)
	}
	if fc.coord != nil {
		_ = fc.coord.Close()
	}
}

func (fc *finalizeProdCluster) liveNode(id string) *Node {
	fc.closedMu.Lock()
	defer fc.closedMu.Unlock()
	if fc.closedNodes[id] {
		return nil
	}
	return fc.nodes[id]
}

func (fc *finalizeProdCluster) kickColdSpill(shardID uint32) {
	nowMS := fc.clk.NowMS()
	for _, nid := range fc.nodeIDs {
		n := fc.liveNode(nid)
		if n == nil {
			continue
		}
		_ = n.PersistKVCommitsNow()
		if qs := n.QueueShard(shardID); qs != nil && !qs.NeedsCatchup() {
			_ = qs.ReclaimWALContext(fc.ctx)
			_, _ = qs.MaintainCold(fc.ctx, qs.EffectiveNowMS(nowMS))
		}
	}
}

func (fc *finalizeProdCluster) primaryQueueShard(shardID uint32) *QueueShard {
	sr, ok := fc.coord.Table().Shard(shardID)
	if !ok || sr.Primary == "" {
		return nil
	}
	n := fc.liveNode(sr.Primary)
	if n == nil {
		return nil
	}
	return n.QueueShard(shardID)
}

// assertReplicaRunTrackerParity waits until every InSync replica of shardID has
// applied up to the primary's CommittedLSN and asserts bit-for-bit identical
// RunTrackerSnapshot(), VerifyRunTrackerInvariants() == nil, and UnhealthyError() == nil.
func (fc *finalizeProdCluster) assertReplicaRunTrackerParity(shardID uint32, minInSync int, label string) []queueengine.RunTrackerSnapshotEntry {
	fc.t.Helper()
	var primarySnap []queueengine.RunTrackerSnapshotEntry
	queueTCPWaitUntil(fc.t, 12*time.Second, "runTracker parity "+label, func() bool {
		sr, exists := fc.coord.Table().Shard(shardID)
		if !exists || sr.Primary == "" || len(sr.InSync) < minInSync {
			return false
		}
		pNode := fc.liveNode(sr.Primary)
		if pNode == nil {
			return false
		}
		pQS := pNode.QueueShard(shardID)
		if pQS == nil || pQS.HasPendingApply() {
			return false
		}
		_ = pNode.PersistKVCommitsNow()
		targetLSN := pQS.CommittedLSN()
		if pQS.AppliedLSN() < targetLSN {
			return false
		}
		if pQS.UnhealthyError() != nil || pQS.Table().VerifyRunTrackerInvariants() != nil {
			return false
		}
		pSnap := pQS.Table().RunTrackerSnapshot()
		for _, nid := range sr.InSync {
			n := fc.liveNode(nid)
			if n == nil {
				return false
			}
			_ = n.PersistKVCommitsNow()
			qs := n.QueueShard(shardID)
			if qs == nil || qs.HasPendingApply() || qs.AppliedLSN() < targetLSN {
				return false
			}
			if qs.UnhealthyError() != nil || qs.Table().VerifyRunTrackerInvariants() != nil {
				return false
			}
			if !queueengine.RunTrackerSnapshotsEqual(pSnap, qs.Table().RunTrackerSnapshot()) {
				return false
			}
		}
		primarySnap = pSnap
		return true
	})

	sr, exists := fc.coord.Table().Shard(shardID)
	require.True(fc.t, exists)
	require.GreaterOrEqual(fc.t, len(sr.InSync), minInSync, "%s: InSync count", label)
	for _, nid := range sr.InSync {
		n := fc.liveNode(nid)
		require.NotNil(fc.t, n, "%s: node %s not live", label, nid)
		qs := n.QueueShard(shardID)
		require.NotNil(fc.t, qs)
		require.NoError(fc.t, qs.UnhealthyError(), "%s: node %s unhealthy", label, nid)
		require.NoError(fc.t, qs.Table().VerifyRunTrackerInvariants(), "%s: node %s runTracker invariants", label, nid)
		require.True(fc.t, queueengine.RunTrackerSnapshotsEqual(primarySnap, qs.Table().RunTrackerSnapshot()),
			"%s: node %s runTracker snapshot diverged from primary", label, nid)
	}
	return primarySnap
}

// ============================================================================
// Dropped-Reply Fault Injector (Enqueue, ConfirmLease, AckLease, CommitLease)
// ============================================================================

// finalizeMultiOpDropTransport wraps an RPCTransport and deterministically
// drops responses with stqueue.ErrMutationOutcomeUnknown AFTER primary commit
// across Enqueue, ConfirmLease, AckLease, AND CommitLease (once per unique key/token).
type finalizeMultiOpDropTransport struct {
	inner        RPCTransport
	enqueueEvery int
	confirmEvery int
	ackEvery     int
	commitEvery  int

	mu               sync.Mutex
	enqueueHits      int
	confirmHits      int
	ackHits          int
	commitHits       int
	droppedEnqueue   int
	droppedConfirm   int
	droppedAck       int
	droppedCommit    int
	droppedEnqIDs    map[string]bool
	droppedConfTok   map[uint64]bool
	droppedAckTok    map[uint64]bool
	droppedCommitTok map[uint64]bool
}

func newFinalizeMultiOpDropTransport(inner RPCTransport, enqueueEvery, confirmEvery, ackEvery, commitEvery int) *finalizeMultiOpDropTransport {
	return &finalizeMultiOpDropTransport{
		inner:            inner,
		enqueueEvery:     enqueueEvery,
		confirmEvery:     confirmEvery,
		ackEvery:         ackEvery,
		commitEvery:      commitEvery,
		droppedEnqIDs:    make(map[string]bool),
		droppedConfTok:   make(map[uint64]bool),
		droppedAckTok:    make(map[uint64]bool),
		droppedCommitTok: make(map[uint64]bool),
	}
}

func (t *finalizeMultiOpDropTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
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

func (t *finalizeMultiOpDropTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	respID, respBytes, err := t.inner.CallBulk(ctx, addr, msgID, payload)
	if err != nil {
		return respID, respBytes, err
	}
	if msgID == MsgQueueCommitLease {
		req, decErr := DecodeQueueCommitLeaseReq(payload)
		parsed, parseErr := DecodeQueueCommitLeaseResp(respBytes)
		if decErr == nil && parseErr == nil && parsed.Err.Code == WireErrNone {
			tok := req.Req.Ack.LeaseToken
			t.mu.Lock()
			if !t.droppedCommitTok[tok] {
				t.commitHits++
				if t.commitEvery > 0 && t.commitHits%t.commitEvery == 0 {
					t.droppedCommitTok[tok] = true
					t.droppedCommit++
					t.mu.Unlock()
					b, encErr := EncodeQueueCommitLeaseResp(QueueCommitLeaseResp{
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

func (t *finalizeMultiOpDropTransport) Counts() (enq, conf, ack, commit int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.droppedEnqueue, t.droppedConfirm, t.droppedAck, t.droppedCommit
}

func makeFinalizeULIDGroup(tsMS int64, seq uint32) [16]byte {
	var g [16]byte
	g[0] = byte(tsMS >> 40)
	g[1] = byte(tsMS >> 32)
	g[2] = byte(tsMS >> 24)
	g[3] = byte(tsMS >> 16)
	g[4] = byte(tsMS >> 8)
	g[5] = byte(tsMS)
	binary.BigEndian.PutUint32(g[12:16], seq)
	return g
}

func makeFinalizeScopePointer(l1, l2, l3, l4 [16]byte, bucketID, keyHash uint64) stqueue.PointerKey {
	return stqueue.PointerKey{
		Scope: stqueue.ScopePath{
			L1: l1,
			L2: l2,
			L3: l3,
			L4: l4,
		},
		BucketVer: 1,
		BucketID:  bucketID,
		KeyHash:   keyHash,
	}
}

// ============================================================================
// 1. Section 7 3-Node Production-Mount-Options Oracle
// ============================================================================

// TestQueueFinalize3NodeProductionOracle drives a seeded randomized 36-run
// workload (mix of FinalizeOnEmpty, Singleton+FinalizeOnEmpty, ScavengeDrop,
// and non-opted-in runs) across a real 3-node TCP cluster with ALL production
// mount options (DeferApply, bounded 128 KiB ArenaMaxBytes, real
// PebbleColdIndex sharing *pebble.Cache, real ODirectFIFOWheelStore), injecting:
//   - Dropped replies (ErrMutationOutcomeUnknown) on Enqueue, ConfirmLease,
//     AckLease, AND CommitLease;
//   - Mid-run primary kill + PacificA failover + WAL reclaim + wiped follower
//     2-family (Block + Pebble Aux) TCP snapshot catchup;
//   - Confirmed-lease ScavengeDrop hitting ScavengeDropLimit;
//   - Simulated F handler failures via QueueRequeue(F) + backoff retry;
//   - QueueInspectRun verification (both single-shard L4 and zero-scope fan-out)
//     before acking F.
func TestQueueFinalize3NodeProductionOracle(t *testing.T) {
	seed := uint64(2026120701)
	if envSeed := os.Getenv("QUEUE_FINALIZE_ORACLE_SEED"); envSeed != "" {
		parsed, err := strconv.ParseUint(envSeed, 10, 64)
		require.NoError(t, err, "invalid QUEUE_FINALIZE_ORACLE_SEED=%q", envSeed)
		seed = parsed
	}
	t.Logf("QUEUE_FINALIZE_ORACLE_SEED=%d", seed)

	fc := newFinalizeProdCluster(t, finalizeProdClusterOpts{
		arenaMaxBytes:   128 << 10, // Bounded 128 KiB arena forcing live cold spills
		maxKHot:         4,
		minKHot:         1,
		l0SlotMaxBytes:  1 << 10,
		queueLeaderIntv: 35 * time.Millisecond,
		queueMaintIntv:  120 * time.Millisecond,
	})
	ctx := fc.ctx
	rng := randv2.New(randv2.NewPCG(seed, seed^0x9e3779b97f4a7c15))

	dropTr := newFinalizeMultiOpDropTransport(fc.clientTr, 7, 5, 6, 4)
	c := fc.newClient(dropTr)

	tbl := fc.coord.Table()
	shardIDs := []uint32{fc.sid0, fc.sid1}

	type fnScope struct {
		shardID uint32
		l1      [16]byte
		l2      [16]byte
		l3      [16]byte
		l4      [16]byte
		ptrStep stqueue.PointerKey
		ptrFin  stqueue.PointerKey
	}
	scopes := make([]fnScope, 4)
	for i := range scopes {
		sid := shardIDs[i%len(shardIDs)]
		l4 := findQueueGroupForShard(t, tbl, sid, seed+uint64(400+i*29))
		l1 := testBytes16(byte(0xA0 + i))
		l2 := testBytes16(byte(0xB0 + i))
		l3 := testBytes16(byte(0xC0 + i))
		ptr := makeFinalizeScopePointer(l1, l2, l3, l4, uint64(10+i), uint64(100+i))
		scopes[i] = fnScope{
			shardID: sid,
			l1:      l1,
			l2:      l2,
			l3:      l3,
			l4:      l4,
			ptrStep: ptr,
			ptrFin:  stqueue.FinalizePointer(ptr.Scope),
		}
	}

	type runKind uint8
	const (
		kindFinalizeNormal runKind = iota
		kindFinalizeSingleton
		kindFinalizeScavengeDrop
		kindPlainNoFinalize
	)

	type oracleRun struct {
		idx            int
		kind           runKind
		scopeIdx       int
		groupID        [16]byte
		singletonKey   [16]byte
		stepsTotal     int // number of follow-up steps after Start
		stepsSpawned   int
		startConfirmed bool
		startDropped   bool
		fRequeuedOnce  bool
		fAckedCount    int
		normalAcked    int
	}

	const totalRuns = 36
	runs := make([]*oracleRun, totalRuns)
	runsByGID := make(map[[16]byte]*oracleRun, totalRuns)
	baseTS := fc.clk.NowMS()

	// Build a deterministic randomized mix of 36 runs:
	//   - 2 ScavengeDrop FinalizeOnEmpty runs (one on sid0 pre-failover, one post-failover)
	//   - 8 Singleton + FinalizeOnEmpty runs
	//   - 8 Non-opted-in runs
	//   - 18 FinalizeOnEmpty multi-step runs
	kinds := make([]runKind, 0, totalRuns)
	for range 18 {
		kinds = append(kinds, kindFinalizeNormal)
	}
	for range 8 {
		kinds = append(kinds, kindFinalizeSingleton)
	}
	for range 8 {
		kinds = append(kinds, kindPlainNoFinalize)
	}
	for range 2 {
		kinds = append(kinds, kindFinalizeScavengeDrop)
	}
	rng.Shuffle(len(kinds), func(i, j int) { kinds[i], kinds[j] = kinds[j], kinds[i] })

	// pin two scavenge-drop runs to predictable batch positions (batch 0 and batch 4) so
	// both pre-failover and post-failover scavenge drops are exercised deterministically.
	scavIndices := []int{}
	for i, k := range kinds {
		if k == kindFinalizeScavengeDrop {
			scavIndices = append(scavIndices, i)
		}
	}
	require.Len(t, scavIndices, 2)
	kinds[scavIndices[0]], kinds[2] = kinds[2], kinds[scavIndices[0]]
	// Re-scan second scavenge index after first swap.
	for i, k := range kinds {
		if k == kindFinalizeScavengeDrop && i != 2 {
			kinds[i], kinds[30] = kinds[30], kinds[i]
			break
		}
	}

	for i := range totalRuns {
		gid := makeFinalizeULIDGroup(baseTS+int64(i), uint32(i+1))
		steps := 1 + rng.IntN(3) // 1..3 follow-up steps
		if kinds[i] == kindFinalizeScavengeDrop {
			steps = 0
		}
		var sglKey [16]byte
		if kinds[i] == kindFinalizeSingleton {
			sglKey = stqueue.HashSingletonKey(fmt.Sprintf("oracle-sgl-%d-%d", seed, i))
		}
		r := &oracleRun{
			idx:          i,
			kind:         kinds[i],
			scopeIdx:     i % len(scopes),
			groupID:      gid,
			singletonKey: sglKey,
			stepsTotal:   steps,
		}
		runs[i] = r
		runsByGID[gid] = r
	}

	ownerID := testBytes16(0xF1)
	var claimSeq atomic.Uint64
	payload2K := bytes.Repeat([]byte("F"), 2048)
	var sawColdSpill atomic.Bool

	checkColdSpill := func() {
		for _, sid := range shardIDs {
			for _, nid := range fc.nodeIDs {
				if n := fc.liveNode(nid); n != nil {
					if qs := n.QueueShard(sid); qs != nil {
						if qs.Table().Stats().ColdItemCount > 0 {
							sawColdSpill.Store(true)
						}
					}
				}
			}
		}
	}

	enqueueSafe := func(sid uint32, req stqueue.EnqueueReq) stqueue.ItemKey {
		t.Helper()
		sawUnknown := false
		for attempt := range 50 {
			resp, err := c.QueueEnqueue(ctx, req)
			if err == nil {
				checkColdSpill()
				return resp.ItemIDHash
			}
			if errors.Is(err, stqueue.ErrMutationOutcomeUnknown) || errors.Is(err, engine.ErrMutationOutcomeUnknown) {
				sawUnknown = true
				continue
			}
			if sawUnknown && (errors.Is(err, stqueue.ErrDuplicateItem) || errors.Is(err, stqueue.ErrIdempotentDuplicate)) {
				return stqueue.HashItemID(req.ItemID)
			}
			if errors.Is(err, stqueue.ErrArenaFull) || errors.Is(err, stqueue.ErrOverlayFull) {
				fc.kickColdSpill(sid)
				time.Sleep(25 * time.Millisecond)
				if attempt == 49 {
					require.NoError(t, err, "enqueue %s exhausted arena retries", string(req.ItemID))
				}
				continue
			}
			require.NoError(t, err, "enqueue %s", string(req.ItemID))
		}
		t.Fatalf("enqueue %s failed", string(req.ItemID))
		return stqueue.ItemKey{}
	}

	confirmSafe := func(sid uint32, req stqueue.ConfirmLeaseReq) int64 {
		t.Helper()
		for attempt := range 40 {
			exp, err := c.QueueConfirmLease(ctx, req)
			if err == nil {
				return exp
			}
			if errors.Is(err, stqueue.ErrMutationOutcomeUnknown) || errors.Is(err, engine.ErrMutationOutcomeUnknown) {
				continue
			}
			if errors.Is(err, stqueue.ErrArenaFull) || errors.Is(err, stqueue.ErrOverlayFull) {
				fc.kickColdSpill(sid)
				time.Sleep(25 * time.Millisecond)
				if attempt == 39 {
					require.NoError(t, err, "confirmLease %x exhausted arena retries", req.ItemIDHash)
				}
				continue
			}
			require.NoError(t, err, "confirmLease %x", req.ItemIDHash)
		}
		t.Fatalf("confirmLease %x failed", req.ItemIDHash)
		return 0
	}

	ackSafe := func(sid uint32, req stqueue.AckLeaseReq, itemID string) {
		t.Helper()
		sawUnknown := false
		for attempt := range 30 {
			err := c.QueueAckLease(ctx, req)
			if err == nil {
				return
			}
			if errors.Is(err, stqueue.ErrMutationOutcomeUnknown) || errors.Is(err, engine.ErrMutationOutcomeUnknown) {
				sawUnknown = true
				continue
			}
			if sawUnknown && errors.Is(err, stqueue.ErrInvalidLease) {
				_, gErr := c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: req.ItemIDHash})
				require.ErrorIs(t, gErr, stqueue.ErrNotFound, "item %s must be absent after AckLease outcome-unknown", itemID)
				return
			}
			if errors.Is(err, stqueue.ErrArenaFull) || errors.Is(err, stqueue.ErrOverlayFull) {
				fc.kickColdSpill(sid)
				time.Sleep(20 * time.Millisecond)
				continue
			}
			if attempt == 29 {
				require.NoError(t, err, "ackLease %s", itemID)
			}
			require.NoError(t, err, "ackLease %s", itemID)
		}
		t.Fatalf("ackLease %s failed", itemID)
	}

	commitLeaseSafe := func(sid uint32, req stqueue.CommitLeaseReq, ackItemID string) {
		t.Helper()
		sawUnknown := false
		for attempt := range 50 {
			_, err := c.QueueCommitLease(ctx, req)
			if err == nil {
				checkColdSpill()
				return
			}
			if errors.Is(err, stqueue.ErrMutationOutcomeUnknown) || errors.Is(err, engine.ErrMutationOutcomeUnknown) {
				sawUnknown = true
				// Check whether the acked item is already gone (meaning CommitLease committed).
				_, gErr := c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: req.Ack.ItemIDHash})
				if errors.Is(gErr, stqueue.ErrNotFound) {
					return
				}
				continue
			}
			if sawUnknown && errors.Is(err, stqueue.ErrInvalidLease) {
				_, gErr := c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: req.Ack.ItemIDHash})
				require.ErrorIs(t, gErr, stqueue.ErrNotFound, "acked item %s must be absent after CommitLease outcome-unknown", ackItemID)
				return
			}
			if errors.Is(err, stqueue.ErrArenaFull) || errors.Is(err, stqueue.ErrOverlayFull) {
				fc.kickColdSpill(sid)
				time.Sleep(25 * time.Millisecond)
				if attempt == 49 {
					require.NoError(t, err, "commitLease %s exhausted arena retries", ackItemID)
				}
				continue
			}
			require.NoError(t, err, "commitLease %s", ackItemID)
		}
		t.Fatalf("commitLease %s failed", ackItemID)
	}

	// driveScavengeDrop drives a single-Start run through ScavengeDropLimit (20)
	// confirmed expiries until the queue drops Start and atomically enqueues F.
	driveScavengeDrop := func(r *oracleRun) {
		t.Helper()
		sc := scopes[r.scopeIdx]
		itemID := fmt.Sprintf("oracle-scav-start-%02d", r.idx)
		itemKey := enqueueSafe(sc.shardID, stqueue.EnqueueReq{
			Pointer:         sc.ptrStep,
			ItemID:          []byte(itemID),
			GroupID:         r.groupID,
			AtMS:            fc.clk.NowMS() - 10,
			Payload:         payload2K,
			FinalizeOnEmpty: true,
		})

		for expiry := 1; expiry <= queueengine.ScavengeDropLimit; expiry++ {
			var claimed stqueue.ClaimedItem
			queueTCPWaitUntil(t, 6*time.Second, fmt.Sprintf("claim scavenge run %d iter %d", r.idx, expiry), func() bool {
				cb, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
					Pointer:     sc.ptrStep,
					MaxItems:    8,
					LeaseTTLMS:  2_000,
					Provisional: true,
					OwnerID:     ownerID,
					ClientID:    "oracle-scav",
				})
				if err != nil {
					return false
				}
				found := false
				for _, it := range cb.Items {
					if it.ItemIDHash == itemKey {
						claimed = it
						found = true
						continue
					}
					// Put back any unrelated item we happened to grab.
					_ = c.QueueRequeue(ctx, stqueue.RequeueReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
						NewAtMS:    fc.clk.NowMS(),
						ClientID:   "oracle-scav",
					})
				}
				return found
			})

			confirmSafe(sc.shardID, stqueue.ConfirmLeaseReq{
				ItemIDHash: claimed.ItemIDHash,
				LeaseToken: claimed.LeaseToken,
				LeaseTTLMS: 80, // Long enough to survive a dropped ConfirmLease reply retry, short enough for 20 expiries in ~1.8s
				ClientID:   "oracle-scav",
			})
			r.startConfirmed = true

			time.Sleep(90 * time.Millisecond)
			_, _ = c.QueueScavenge(ctx, stqueue.ScavengeReq{MaxItems: 64})
		}

		// Confirm Start was scavenge-dropped and F is now live.
		queueTCPWaitUntil(t, 5*time.Second, fmt.Sprintf("scavenge run %d dropped and finalizing", r.idx), func() bool {
			_, _ = c.QueueScavenge(ctx, stqueue.ScavengeReq{MaxItems: 64})
			ins, err := c.QueueInspectRun(ctx, sc.l4, r.groupID)
			return err == nil && ins.Tracked && ins.NormalJobs == 0 && ins.Finalizing
		})
		r.startDropped = true
	}

	// enqueueBatch enqueues Start jobs for runs[startIdx:endIdx] (except scavenge-drop
	// runs, which are handled explicitly via driveScavengeDrop).
	enqueueBatch := func(startIdx, endIdx int) {
		nowMS := fc.clk.NowMS()
		for i := startIdx; i < endIdx; i++ {
			r := runs[i]
			if r.kind == kindFinalizeScavengeDrop {
				continue
			}
			sc := scopes[r.scopeIdx]
			req := stqueue.EnqueueReq{
				Pointer:         sc.ptrStep,
				ItemID:          []byte(fmt.Sprintf("oracle-r%02d-start", r.idx)),
				GroupID:         r.groupID,
				AtMS:            nowMS - 20 + int64(i),
				Payload:         payload2K,
				FinalizeOnEmpty: r.kind == kindFinalizeNormal || r.kind == kindFinalizeSingleton,
			}
			if r.kind == kindFinalizeSingleton {
				req.HasSingletonKey = true
				req.TrackSingleton = true
				req.SingletonKeyHash = r.singletonKey
			}
			enqueueSafe(sc.shardID, req)
		}
	}

	// drainBatch processes all queued jobs (Starts, follow-up steps via CommitLease
	// or Enqueue+Ack, and F jobs with simulated F handler failure + QueueInspectRun)
	// until every run in runs[startIdx:endIdx] has completed.
	drainBatch := func(startIdx, endIdx int) {
		batchDone := func() bool {
			for i := startIdx; i < endIdx; i++ {
				r := runs[i]
				if r.kind == kindPlainNoFinalize {
					if r.normalAcked < 1+r.stepsTotal {
						return false
					}
				} else {
					if r.fAckedCount < 1 {
						return false
					}
				}
			}
			return true
		}

		deadline := time.Now().Add(45 * time.Second)
		for !batchDone() {
			require.True(t, time.Now().Before(deadline), "drainBatch[%d:%d] timed out", startIdx, endIdx)
			progressed := false

			for _, sid := range shardIDs {
				cw, err := c.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
					OwnerID:    ownerID,
					Seq:        claimSeq.Add(1),
					ClientID:   "oracle-worker",
					MaxItems:   2,
					LeaseTTLMS: 10_000,
					MaxWait:    100 * time.Millisecond,
				})
				if err != nil {
					if errors.Is(err, context.DeadlineExceeded) {
						continue
					}
					// Transient errors during failover/catchup: retry on next loop.
					time.Sleep(25 * time.Millisecond)
					continue
				}
				if len(cw.Items) == 0 {
					continue
				}
				progressed = true

				for _, it := range cw.Items {
					r, ok := runsByGID[it.GroupID]
					require.True(t, ok, "claimed unknown group %x", it.GroupID)
					sc := scopes[r.scopeIdx]

					confirmSafe(sid, stqueue.ConfirmLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
						LeaseTTLMS: 15_000,
						ClientID:   "oracle-worker",
					})

					if it.Flags&stqueue.ItemFlagFinalize != 0 {
						require.NotEqual(t, kindPlainNoFinalize, r.kind, "non-opted-in run %d must never receive F", r.idx)

						// Verify QueueInspectRun before handling F: alternate single-shard L4
						// and zero-scope fan-out reads!
						var inspectScope [16]byte
						if (r.idx+r.fAckedCount)%2 == 0 {
							inspectScope = sc.l4
						}
						ins, insErr := c.QueueInspectRun(ctx, inspectScope, r.groupID)
						require.NoError(t, insErr)
						require.True(t, ins.Tracked, "run %d must be tracked when F is claimed", r.idx)
						require.Zero(t, ins.NormalJobs, "run %d NormalJobs must be 0 when F is claimed", r.idx)
						require.True(t, ins.Finalizing, "run %d Finalizing must be true when F is claimed", r.idx)
						// Singleton lock must already have been released at NormalJobs==0 even while F is live!
						require.False(t, ins.HasSingleton, "run %d singleton lock must be released before F", r.idx)

						// Simulate F handler failure once per run via QueueRequeue with short backoff.
						if !r.fRequeuedOnce {
							r.fRequeuedOnce = true
							rqErr := c.QueueRequeue(ctx, stqueue.RequeueReq{
								ItemIDHash: it.ItemIDHash,
								LeaseToken: it.LeaseToken,
								NewAtMS:    fc.clk.NowMS() + 25,
								ClientID:   "oracle-worker",
							})
							require.NoError(t, rqErr, "requeue F for run %d", r.idx)
							continue
						}

						ackSafe(sid, stqueue.AckLeaseReq{
							ItemIDHash: it.ItemIDHash,
							LeaseToken: it.LeaseToken,
							ClientID:   "oracle-worker",
						}, string(it.ItemID))
						r.fAckedCount++
						continue
					}

					// Normal item (Start or follow-up step).
					r.startConfirmed = true
					if r.stepsSpawned < r.stepsTotal {
						// Spawn 1..2 successor steps using CommitLease (or Enqueue+Ack)
						// so NormalJobs never passes through 0.
						toSpawn := min(r.stepsTotal-r.stepsSpawned, 1+rng.IntN(2))
						useCommitLease := rng.IntN(3) != 0 // 2/3 CommitLease, 1/3 Enqueue-before-Ack
						nextReqs := make([]stqueue.EnqueueReq, toSpawn)
						for k := range toSpawn {
							stepNum := r.stepsSpawned + k + 1
							nReq := stqueue.EnqueueReq{
								Pointer: sc.ptrStep,
								ItemID:  []byte(fmt.Sprintf("oracle-r%02d-step-%d", r.idx, stepNum)),
								GroupID: r.groupID,
								AtMS:    fc.clk.NowMS() - 5,
								Payload: payload2K,
							}
							if r.kind == kindFinalizeSingleton {
								nReq.TrackSingleton = true
							}
							nextReqs[k] = nReq
						}
						r.stepsSpawned += toSpawn

						if useCommitLease {
							commitLeaseSafe(sid, stqueue.CommitLeaseReq{
								Ack: stqueue.AckLeaseReq{
									ItemIDHash: it.ItemIDHash,
									LeaseToken: it.LeaseToken,
									ClientID:   "oracle-worker",
								},
								Next: nextReqs,
							}, string(it.ItemID))
							r.normalAcked++
						} else {
							for _, nReq := range nextReqs {
								enqueueSafe(sid, nReq)
							}
							ackSafe(sid, stqueue.AckLeaseReq{
								ItemIDHash: it.ItemIDHash,
								LeaseToken: it.LeaseToken,
								ClientID:   "oracle-worker",
							}, string(it.ItemID))
							r.normalAcked++
						}
						continue
					}

					ackSafe(sid, stqueue.AckLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
						ClientID:   "oracle-worker",
					}, string(it.ItemID))
					r.normalAcked++
				}
			}
			if !progressed {
				checkColdSpill()
				time.Sleep(25 * time.Millisecond)
			}
		}
	}

	// --- batch 0 (runs 0..11) including pre-failover scavenge-drop run 2 ---
	enqueueBatch(0, 12)
	driveScavengeDrop(runs[2])
	drainBatch(0, 12)
	fc.assertReplicaRunTrackerParity(fc.sid0, 2, "after_batch_0_sid0")
	fc.assertReplicaRunTrackerParity(fc.sid1, 2, "after_batch_0_sid1")

	// --- batch 1 (runs 12..19) + mid-run primary kill & PacificA failover ---
	enqueueBatch(12, 20)
	// Confirm a few Starts on sid0 so active tracked FinalizeOnEmpty runs exist right
	// across the primary crash and failover!
	confirmedAcrossFailover := 0
	for range 6 {
		cw, err := c.QueueClaimWork(ctx, fc.sid0, stqueue.ClaimWorkReq{
			OwnerID:    ownerID,
			Seq:        claimSeq.Add(1),
			ClientID:   "oracle-pre-fo",
			MaxItems:   1,
			LeaseTTLMS: 12_000,
			MaxWait:    500 * time.Millisecond,
		})
		if err != nil || len(cw.Items) == 0 {
			break
		}
		it := cw.Items[0]
		confirmSafe(fc.sid0, stqueue.ConfirmLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			LeaseTTLMS: 15_000,
			ClientID:   "oracle-pre-fo",
		})
		r := runsByGID[it.GroupID]
		if it.Flags&stqueue.ItemFlagFinalize != 0 {
			// an acked Start makes F ready at once, so this loop can claim F.
			// put F back so that it is live across the failover.  drainBatch
			// counts only the F jobs that it acks itself.
			require.NoError(t, c.QueueRequeue(ctx, stqueue.RequeueReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				NewAtMS:    fc.clk.NowMS() + 200,
				ClientID:   "oracle-pre-fo",
			}))
			continue
		}
		r.startConfirmed = true
		confirmedAcrossFailover++
		// Leave leases confirmed and requeue back after failover? Better: ack immediately
		// on half so F is live across failover, and requeue on the other half so active
		// tracked runs with NormalJobs>0 survive failover!
		if confirmedAcrossFailover%2 == 1 {
			ackSafe(fc.sid0, stqueue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				ClientID:   "oracle-pre-fo",
			}, string(it.ItemID))
			r.normalAcked++
			// this ack enqueues no follow-up step, so the run has no more
			// normal jobs.  drainBatch waits for stepsTotal acks after Start.
			r.stepsTotal = 0
		} else {
			require.NoError(t, c.QueueRequeue(ctx, stqueue.RequeueReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				NewAtMS:    fc.clk.NowMS() + 200,
				ClientID:   "oracle-pre-fo",
			}))
		}
	}
	require.Positive(t, confirmedAcrossFailover, "expected active confirmed runs on sid0 before primary kill")

	// Wait for survivingFollower to apply pre-kill mutations, then KILL origPrimary!
	origPQS := fc.nodes[fc.origPrimary].QueueShard(fc.sid0)
	survFQS := fc.nodes[fc.survivingFollower].QueueShard(fc.sid0)
	preKillCommitted := origPQS.CommittedLSN()
	queueTCPWaitUntil(t, 6*time.Second, "survivingFollower applied pre-kill state", func() bool {
		_ = fc.nodes[fc.survivingFollower].PersistKVCommitsNow()
		return survFQS.AppliedLSN() >= preKillCommitted && !survFQS.HasPendingApply()
	})

	fc.stopNode(fc.origPrimary)

	// Wait for PacificA failover to promote survivingFollower as new primary for sid0.
	queueTCPWaitUntil(t, 12*time.Second, "sid0 failover to survivingFollower", func() bool {
		sr, ok := fc.coord.Table().Shard(fc.sid0)
		if !ok || sr.Primary != fc.survivingFollower || sr.MinCommittedTerm < sr.Term {
			return false
		}
		rep := fc.nodes[fc.survivingFollower].Replica(fc.sid0)
		qs := fc.nodes[fc.survivingFollower].QueueShard(fc.sid0)
		return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary && qs != nil && !qs.IsFenced() && !qs.ReadyHub().IsResyncing()
	})

	// Finish draining batch 1 on the new primary!
	drainBatch(12, 20)

	// --- Advance WAL & create active tracked state, then wipe & restart origPrimary
	//              for a real 2-family (Block + Pebble Aux) TCP snapshot catchup! ---
	// Enqueue batch 2 (runs 20..27) and confirm a few runs so RunTrackerSnapshot is NON-EMPTY
	// when the wiped follower catches up via 2-family snapshot!
	enqueueBatch(20, 28)
	// Also pump enough WAL bytes on new primary of sid0 to roll past segment 1.
	newPrimaryNode := fc.nodes[fc.survivingFollower]
	newPrimaryQS := newPrimaryNode.QueueShard(fc.sid0)
	require.NotNil(t, newPrimaryQS)
	for i := range 24 {
		enqueueSafe(fc.sid0, stqueue.EnqueueReq{
			Pointer: scopes[0].ptrStep,
			ItemID:  []byte(fmt.Sprintf("oracle-wal-pad-%02d", i)),
			GroupID: makeFinalizeULIDGroup(baseTS+9000+int64(i), uint32(9000+i)),
			AtMS:    fc.clk.NowMS() + 60_000,
			Payload: payload2K,
		})
	}
	fc.kickColdSpill(fc.sid0)
	checkColdSpill()
	// Cancel those padding items cleanly (they are not FinalizeOnEmpty).
	for i := range 24 {
		_ = c.QueueCancelItem(ctx, stqueue.CancelItemReq{
			Pointer:    scopes[0].ptrStep,
			ItemIDHash: stqueue.HashItemID([]byte(fmt.Sprintf("oracle-wal-pad-%02d", i))),
			GroupID:    makeFinalizeULIDGroup(baseTS+9000+int64(i), uint32(9000+i)),
		})
	}
	require.NoError(t, newPrimaryQS.ReclaimWALContext(ctx))
	_, _ = newPrimaryNode.ReclaimSharedWAL()

	// Wipe origPrimary DataDir and restart so it must catch up via 2-family snapshot!
	rejoinSpy := fc.wipeAndRestartNode(fc.origPrimary)

	// Wait for origPrimary to rejoin InSync on BOTH shards!
	queueTCPWaitUntil(t, 15*time.Second, "wiped origPrimary rejoined InSync on sid0", func() bool {
		sr, ok := fc.coord.Table().Shard(fc.sid0)
		if !ok || len(sr.InSync) < 2 {
			return false
		}
		for _, nid := range sr.InSync {
			if nid == fc.origPrimary {
				qs := fc.liveNode(fc.origPrimary).QueueShard(fc.sid0)
				return qs != nil && !qs.NeedsCatchup() && !qs.HasPendingApply()
			}
		}
		return false
	})

	// Verify real 2-family snapshot catchup occurred on rejoin!
	rejoinStarts, rejoinBlocks, rejoinAux := rejoinSpy.counts(fc.sid0)
	t.Logf("oracle rejoin catchup on sid0: starts=%d blocks=%d aux=%d", rejoinStarts, rejoinBlocks, rejoinAux)
	require.GreaterOrEqual(t, rejoinStarts, 1, "wiped follower must initiate catchup")
	require.Positive(t, rejoinBlocks, "wiped follower must transfer Block family files")
	require.Positive(t, rejoinAux, "wiped follower must transfer Pebble Aux family files")

	// Assert mid-run parity right after 2-family catchup!
	fc.assertReplicaRunTrackerParity(fc.sid0, 2, "mid_run_post_2family_catchup_sid0")

	// Drain batch 2 (runs 20..27).
	drainBatch(20, 28)

	// --- batch 3 (runs 28..35) including post-failover scavenge-drop run 30 ---
	enqueueBatch(28, totalRuns)
	driveScavengeDrop(runs[30])
	drainBatch(28, totalRuns)

	// --- Quiescence Verification ---
	// 1. Verify all 4 fault-injection categories fired.
	dEnq, dConf, dAck, dCommit := dropTr.Counts()
	t.Logf("oracle dropped replies: enqueue=%d confirm=%d ack=%d commit=%d coldSpill=%v",
		dEnq, dConf, dAck, dCommit, sawColdSpill.Load())
	require.Positive(t, dEnq, "expected dropped Enqueue replies")
	require.Positive(t, dConf, "expected dropped ConfirmLease replies")
	require.Positive(t, dAck, "expected dropped AckLease replies")
	require.Positive(t, dCommit, "expected dropped CommitLease replies")
	require.True(t, sawColdSpill.Load(), "expected live cold spills under bounded 128 KiB arena")

	// 2. Every confirmed FinalizeOnEmpty run got EXACT 1 F acked; non-opted-in got 0.
	finalizeRunCount := 0
	plainRunCount := 0
	for _, r := range runs {
		sc := scopes[r.scopeIdx]
		if r.kind == kindPlainNoFinalize {
			plainRunCount++
			require.Zero(t, r.fAckedCount, "plain run %d must get 0 Fs", r.idx)
		} else {
			finalizeRunCount++
			require.True(t, r.startConfirmed, "finalize run %d must have been confirmed", r.idx)
			require.Equal(t, 1, r.fAckedCount, "finalize run %d (kind=%d) must get exact 1 F acked", r.idx, r.kind)
			require.True(t, r.fRequeuedOnce, "finalize run %d must have exercised F requeue retry", r.idx)
		}
		// InspectRun (single-shard and zero-scope fan-out) must report untracked.
		_, err := c.QueueInspectRun(ctx, sc.l4, r.groupID)
		require.ErrorIs(t, err, stqueue.ErrRunNotTracked, "run %d must be untracked at quiescence", r.idx)

		if r.idx%4 == 0 {
			_, err := c.QueueInspectRun(ctx, [16]byte{}, r.groupID)
			require.ErrorIs(t, err, stqueue.ErrRunNotTracked, "run %d zero-scope fanout must be untracked at quiescence", r.idx)
		}
	}
	require.Equal(t, 28, finalizeRunCount)
	require.Equal(t, 8, plainRunCount)

	// 3. Bit-for-bit RunTrackerSnapshotsEqual parity, empty snapshot, ReservedFinalizeBytes==0,
	//    and VerifyRunTrackerInvariants()==nil on primary & every in-sync follower of BOTH shards!
	for _, sid := range shardIDs {
		snap := fc.assertReplicaRunTrackerParity(sid, 2, fmt.Sprintf("quiescence_shard_%d", sid))
		require.Empty(t, snap, "shard %d must have zero tracked entries at quiescence", sid)

		sr, ok := fc.coord.Table().Shard(sid)
		require.True(t, ok)
		for _, nid := range sr.InSync {
			qs := fc.liveNode(nid).QueueShard(sid)
			require.Zero(t, qs.ReservedFinalizeBytes(), "shard %d node %s must have 0 ReservedFinalizeBytes", sid, nid)
			require.NoError(t, qs.Table().VerifyRunTrackerInvariants(), "shard %d node %s invariants", sid, nid)
		}
	}
}

// ============================================================================
// 2. Section 7 Cluster Scenario Tests
// ============================================================================

func TestQueueFinalizeClusterScenarios(t *testing.T) {
	t.Run("CancelGroup_And_BulkCancel_While_F_Live", func(t *testing.T) {
		fc := newFinalizeProdCluster(t, finalizeProdClusterOpts{
			arenaMaxBytes: 128 << 10,
			maxKHot:       8,
			minKHot:       2,
		})
		ctx := fc.ctx
		c := fc.client
		tbl := fc.coord.Table()

		l4 := findQueueGroupForShard(t, tbl, fc.sid0, 7101)
		l1 := testBytes16(0x11)
		l2 := testBytes16(0x12)
		l3 := testBytes16(0x13)
		ptrStep := makeFinalizeScopePointer(l1, l2, l3, l4, 1, 101)
		ptrFin := stqueue.FinalizePointer(ptrStep.Scope)
		ownerID := testBytes16(0x51)
		nowMS := fc.clk.NowMS()

		// --- Run R1: Start + 20 parallel steps -> CancelGroup triggers F ->
		//     CancelGroup, BulkCancel, and CancelItem while F is live MUST NOT remove F! ---
		run1 := makeFinalizeULIDGroup(nowMS, 1)
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer:         ptrStep,
			ItemID:          []byte("sc1-r1-start"),
			GroupID:         run1,
			AtMS:            nowMS - 10,
			Payload:         []byte("start"),
			FinalizeOnEmpty: true,
		})
		require.NoError(t, err)

		cb1, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrStep,
			MaxItems:    1,
			LeaseTTLMS:  5_000,
			Provisional: true,
			OwnerID:     ownerID,
			ClientID:    "sc1-w",
		})
		require.NoError(t, err)
		require.Len(t, cb1.Items, 1)
		_, err = c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: cb1.Items[0].ItemIDHash,
			LeaseToken: cb1.Items[0].LeaseToken,
			LeaseTTLMS: 10_000,
			ClientID:   "sc1-w",
		})
		require.NoError(t, err)

		// Fan out 20 parallel steps via CommitLease.
		next20 := make([]stqueue.EnqueueReq, 20)
		for i := range 20 {
			next20[i] = stqueue.EnqueueReq{
				Pointer: ptrStep,
				ItemID:  []byte(fmt.Sprintf("sc1-r1-step-%02d", i)),
				GroupID: run1,
				AtMS:    nowMS + 30_000, // Keep queued so CancelGroup cancels all 20
				Payload: []byte("step"),
			}
		}
		_, err = c.QueueCommitLease(ctx, stqueue.CommitLeaseReq{
			Ack: stqueue.AckLeaseReq{
				ItemIDHash: cb1.Items[0].ItemIDHash,
				LeaseToken: cb1.Items[0].LeaseToken,
				ClientID:   "sc1-w",
			},
			Next: next20,
		})
		require.NoError(t, err)

		ins, err := c.QueueInspectRun(ctx, l4, run1)
		require.NoError(t, err)
		require.True(t, ins.Tracked)
		require.Equal(t, uint32(20), ins.NormalJobs)
		require.False(t, ins.Finalizing)

		// CancelGroup mid-fan-out triggers F atomically.
		require.NoError(t, c.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:    run1,
			GroupScope: l4,
		}))
		ins, err = c.QueueInspectRun(ctx, l4, run1)
		require.NoError(t, err)
		require.True(t, ins.Tracked)
		require.Zero(t, ins.NormalJobs)
		require.True(t, ins.Finalizing)

		// While F is live: CancelGroup + BulkCancel + CancelItem MUST leave F intact!
		require.NoError(t, c.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:    run1,
			GroupScope: l4,
		}))
		require.NoError(t, c.QueueBulkCancel(ctx, stqueue.BulkCancelReq{
			GroupScope: l4,
			StartMS:    nowMS - 10_000,
			EndMS:      nowMS + 10_000,
		}))
		_ = c.QueueCancelItem(ctx, stqueue.CancelItemReq{
			Pointer:    ptrFin,
			ItemIDHash: stqueue.FinalizeItemKey(run1),
			GroupID:    run1,
		})

		// F must still be claimable & ackable.
		fClaim1, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrFin,
			MaxItems:    4,
			LeaseTTLMS:  5_000,
			Provisional: false,
			OwnerID:     ownerID,
			ClientID:    "sc1-w",
		})
		require.NoError(t, err)
		require.Len(t, fClaim1.Items, 1)
		require.Equal(t, run1, fClaim1.Items[0].GroupID)
		require.NotZero(t, fClaim1.Items[0].Flags&stqueue.ItemFlagFinalize)

		require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: fClaim1.Items[0].ItemIDHash,
			LeaseToken: fClaim1.Items[0].LeaseToken,
			ClientID:   "sc1-w",
		}))
		_, err = c.QueueInspectRun(ctx, l4, run1)
		require.ErrorIs(t, err, stqueue.ErrRunNotTracked)

		// --- Run R2: Start + 10 steps -> BulkCancel triggers F -> second BulkCancel
		//     while F is live leaves F intact -> claim & ack F! ---
		run2TS := nowMS + 20_000
		run2 := makeFinalizeULIDGroup(run2TS, 2)
		_, err = c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer:         ptrStep,
			ItemID:          []byte("sc1-r2-start"),
			GroupID:         run2,
			AtMS:            nowMS - 5,
			Payload:         []byte("start2"),
			FinalizeOnEmpty: true,
		})
		require.NoError(t, err)
		cb2, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrStep,
			MaxItems:    1,
			LeaseTTLMS:  5_000,
			Provisional: true,
			OwnerID:     ownerID,
			ClientID:    "sc1-w",
		})
		require.NoError(t, err)
		require.Len(t, cb2.Items, 1)
		_, err = c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: cb2.Items[0].ItemIDHash,
			LeaseToken: cb2.Items[0].LeaseToken,
			LeaseTTLMS: 10_000,
			ClientID:   "sc1-w",
		})
		require.NoError(t, err)

		next10 := make([]stqueue.EnqueueReq, 10)
		for i := range 10 {
			next10[i] = stqueue.EnqueueReq{
				Pointer: ptrStep,
				ItemID:  []byte(fmt.Sprintf("sc1-r2-step-%02d", i)),
				GroupID: run2,
				AtMS:    nowMS + 30_000,
				Payload: []byte("step2"),
			}
		}
		_, err = c.QueueCommitLease(ctx, stqueue.CommitLeaseReq{
			Ack: stqueue.AckLeaseReq{
				ItemIDHash: cb2.Items[0].ItemIDHash,
				LeaseToken: cb2.Items[0].LeaseToken,
				ClientID:   "sc1-w",
			},
			Next: next10,
		})
		require.NoError(t, err)

		require.NoError(t, c.QueueBulkCancel(ctx, stqueue.BulkCancelReq{
			GroupScope: l4,
			StartMS:    run2TS - 1_000,
			EndMS:      run2TS + 1_000,
		}))
		ins, err = c.QueueInspectRun(ctx, l4, run2)
		require.NoError(t, err)
		require.True(t, ins.Tracked)
		require.Zero(t, ins.NormalJobs)
		require.True(t, ins.Finalizing)

		// Second BulkCancel while F is live MUST NOT touch F!
		require.NoError(t, c.QueueBulkCancel(ctx, stqueue.BulkCancelReq{
			GroupScope: l4,
			StartMS:    run2TS - 1_000,
			EndMS:      run2TS + 1_000,
		}))

		fClaim2, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrFin,
			MaxItems:    4,
			LeaseTTLMS:  5_000,
			Provisional: false,
			OwnerID:     ownerID,
			ClientID:    "sc1-w",
		})
		require.NoError(t, err)
		require.Len(t, fClaim2.Items, 1)
		require.Equal(t, run2, fClaim2.Items[0].GroupID)
		require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: fClaim2.Items[0].ItemIDHash,
			LeaseToken: fClaim2.Items[0].LeaseToken,
			ClientID:   "sc1-w",
		}))

		snap := fc.assertReplicaRunTrackerParity(fc.sid0, 2, "sc1_quiescence")
		require.Empty(t, snap)
		require.Zero(t, fc.primaryQueueShard(fc.sid0).ReservedFinalizeBytes())
	})

	t.Run("PauseScope_L4_And_L1_While_F_Queued", func(t *testing.T) {
		fc := newFinalizeProdCluster(t, finalizeProdClusterOpts{
			arenaMaxBytes: 128 << 10,
		})
		ctx := fc.ctx
		c := fc.client
		tbl := fc.coord.Table()

		l4 := findQueueGroupForShard(t, tbl, fc.sid0, 7202)
		l1 := testBytes16(0x21)
		l2 := testBytes16(0x22)
		l3 := testBytes16(0x23)
		ptrStep := makeFinalizeScopePointer(l1, l2, l3, l4, 2, 202)
		ownerID := testBytes16(0x52)
		nowMS := fc.clk.NowMS()
		runID := makeFinalizeULIDGroup(nowMS, 21)

		// Enqueue & confirm FinalizeOnEmpty Start, then ack Start so F is queued.
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer:         ptrStep,
			ItemID:          []byte("sc2-start"),
			GroupID:         runID,
			AtMS:            nowMS - 10,
			Payload:         []byte("start"),
			FinalizeOnEmpty: true,
		})
		require.NoError(t, err)

		cb, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrStep,
			MaxItems:    1,
			LeaseTTLMS:  5_000,
			Provisional: true,
			OwnerID:     ownerID,
			ClientID:    "sc2-w",
		})
		require.NoError(t, err)
		require.Len(t, cb.Items, 1)
		_, err = c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: cb.Items[0].ItemIDHash,
			LeaseToken: cb.Items[0].LeaseToken,
			LeaseTTLMS: 10_000,
			ClientID:   "sc2-w",
		})
		require.NoError(t, err)
		require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: cb.Items[0].ItemIDHash,
			LeaseToken: cb.Items[0].LeaseToken,
			ClientID:   "sc2-w",
		}))

		ins, err := c.QueueInspectRun(ctx, l4, runID)
		require.NoError(t, err)
		require.True(t, ins.Tracked && ins.Finalizing && ins.NormalJobs == 0)

		// Pause BOTH L4 (function) AND L1 (account) while F is queued!
		require.NoError(t, c.QueuePauseScope(ctx, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL4,
			ScopeID: l4,
		}))
		require.NoError(t, c.QueuePauseScope(ctx, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL1,
			ScopeID: l1,
		}))
		pL4, err := c.QueueIsScopePaused(ctx, stqueue.ScopeLevelL4, l4)
		require.NoError(t, err)
		require.True(t, pL4)
		pL1, err := c.QueueIsScopePaused(ctx, stqueue.ScopeLevelL1, l1)
		require.NoError(t, err)
		require.True(t, pL1)

		// Enqueue a normal job on ptrStep under the paused L4/L1: it must NOT be claimed,
		// while F MUST be claimed via QueueClaimWork!
		_, err = c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrStep,
			ItemID:  []byte("sc2-paused-normal"),
			GroupID: makeFinalizeULIDGroup(nowMS, 22),
			AtMS:    nowMS - 10,
			Payload: []byte("paused"),
		})
		require.NoError(t, err)

		cw, err := c.QueueClaimWork(ctx, fc.sid0, stqueue.ClaimWorkReq{
			OwnerID:    ownerID,
			Seq:        1,
			ClientID:   "sc2-w",
			MaxItems:   4,
			LeaseTTLMS: 5_000,
			MaxWait:    2 * time.Second,
		})
		require.NoError(t, err)
		require.Len(t, cw.Items, 1, "only F should be claimable while L4 and L1 are paused")
		fItem := cw.Items[0]
		require.Equal(t, runID, fItem.GroupID)
		require.NotZero(t, fItem.Flags&stqueue.ItemFlagFinalize)
		require.True(t, stqueue.IsFinalizePointer(fItem.Pointer))

		_, err = c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: fItem.ItemIDHash,
			LeaseToken: fItem.LeaseToken,
			LeaseTTLMS: 5_000,
			ClientID:   "sc2-w",
		})
		require.NoError(t, err)
		require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: fItem.ItemIDHash,
			LeaseToken: fItem.LeaseToken,
			ClientID:   "sc2-w",
		}))

		// Verify normal job is STILL blocked by pause!
		cwEmpty, err := c.QueueClaimWork(ctx, fc.sid0, stqueue.ClaimWorkReq{
			OwnerID:    ownerID,
			Seq:        2,
			ClientID:   "sc2-w",
			MaxItems:   4,
			LeaseTTLMS: 2_000,
			MaxWait:    150 * time.Millisecond,
		})
		require.NoError(t, err)
		require.Empty(t, cwEmpty.Items, "normal job must remain paused while L4 and L1 are paused")

		_, err = c.QueueInspectRun(ctx, l4, runID)
		require.ErrorIs(t, err, stqueue.ErrRunNotTracked)

		snap := fc.assertReplicaRunTrackerParity(fc.sid0, 2, "sc2_paused_quiescence")
		require.Empty(t, snap)
		require.Zero(t, fc.primaryQueueShard(fc.sid0).ReservedFinalizeBytes())
	})

	t.Run("Start_20_Confirmed_Expiries_ScavengeDrop_Across_Failover", func(t *testing.T) {
		fc := newFinalizeProdCluster(t, finalizeProdClusterOpts{
			arenaMaxBytes:   128 << 10,
			queueLeaderIntv: 30 * time.Millisecond,
		})
		ctx := fc.ctx
		c := fc.client
		tbl := fc.coord.Table()

		l4 := findQueueGroupForShard(t, tbl, fc.sid0, 7303)
		l1 := testBytes16(0x31)
		l2 := testBytes16(0x32)
		l3 := testBytes16(0x33)
		ptrStep := makeFinalizeScopePointer(l1, l2, l3, l4, 3, 303)
		ptrFin := stqueue.FinalizePointer(ptrStep.Scope)
		ownerID := testBytes16(0x53)
		nowMS := fc.clk.NowMS()
		runID := makeFinalizeULIDGroup(nowMS, 31)

		enqResp, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer:         ptrStep,
			ItemID:          []byte("sc3-start"),
			GroupID:         runID,
			AtMS:            nowMS - 10,
			Payload:         []byte("start"),
			FinalizeOnEmpty: true,
		})
		require.NoError(t, err)
		startKey := enqResp.ItemIDHash

		// 1. Provisional expiries (3x) MUST NOT track the run, reserve bytes, or drop the item!
		for i := range 3 {
			var claimed stqueue.ClaimedItem
			queueTCPWaitUntil(t, 5*time.Second, fmt.Sprintf("provisional claim %d", i), func() bool {
				cb, cErr := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
					Pointer:     ptrStep,
					MaxItems:    1,
					LeaseTTLMS:  25,
					Provisional: true,
					OwnerID:     ownerID,
					ClientID:    "sc3-prov",
				})
				if cErr != nil || len(cb.Items) == 0 {
					return false
				}
				claimed = cb.Items[0]
				return true
			})
			require.True(t, claimed.Provisional)
			time.Sleep(35 * time.Millisecond)
			_, _ = c.QueueScavenge(ctx, stqueue.ScavengeReq{MaxItems: 32})
		}

		stored, err := c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: startKey, Pointer: &ptrStep})
		require.NoError(t, err)
		require.Zero(t, stored.ScavengeCount, "provisional expiries must not increment ScavengeCount")
		require.Equal(t, uint32(3), stored.ProvisionalExpiries)
		ins, err := c.QueueInspectRun(ctx, l4, runID)
		require.ErrorIs(t, err, stqueue.ErrRunNotTracked, "provisional expiries must not track run")
		require.Zero(t, fc.primaryQueueShard(fc.sid0).ReservedFinalizeBytes())

		// 2. Drive 20 confirmed lease expiries, with primary kill + failover after expiry 10!
		for expiry := 1; expiry <= queueengine.ScavengeDropLimit; expiry++ {
			var claimed stqueue.ClaimedItem
			queueTCPWaitUntil(t, 6*time.Second, fmt.Sprintf("confirmed claim %d", expiry), func() bool {
				cb, cErr := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
					Pointer:     ptrStep,
					MaxItems:    1,
					LeaseTTLMS:  2_000,
					Provisional: true,
					OwnerID:     ownerID,
					ClientID:    "sc3-conf",
				})
				if cErr != nil || len(cb.Items) == 0 {
					return false
				}
				claimed = cb.Items[0]
				return true
			})

			_, err = c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: claimed.ItemIDHash,
				LeaseToken: claimed.LeaseToken,
				LeaseTTLMS: 20,
				ClientID:   "sc3-conf",
			})
			require.NoError(t, err)

			if expiry == 1 {
				// 1st confirm MUST immediately track the run and reserve fSize!
				ins, err = c.QueueInspectRun(ctx, l4, runID)
				require.NoError(t, err)
				require.True(t, ins.Tracked)
				require.Equal(t, uint32(1), ins.NormalJobs)
				require.False(t, ins.Finalizing)
				require.Zero(t, fc.primaryQueueShard(fc.sid0).ReservedFinalizeBytes())
			}

			time.Sleep(30 * time.Millisecond)
			_, _ = c.QueueScavenge(ctx, stqueue.ScavengeReq{MaxItems: 32})

			if expiry == 10 {
				// Wait for follower to apply expiry 10, then kill origPrimary -> failover!
				fc.assertReplicaRunTrackerParity(fc.sid0, 2, "sc3_before_failover")
				fc.stopNode(fc.origPrimary)
				queueTCPWaitUntil(t, 12*time.Second, "sc3 failover to survivingFollower", func() bool {
					sr, ok := fc.coord.Table().Shard(fc.sid0)
					if !ok || sr.Primary != fc.survivingFollower || sr.MinCommittedTerm < sr.Term {
						return false
					}
					rep := fc.nodes[fc.survivingFollower].Replica(fc.sid0)
					qs := fc.nodes[fc.survivingFollower].QueueShard(fc.sid0)
					return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary && qs != nil && !qs.IsFenced() && !qs.ReadyHub().IsResyncing()
				})
			}

			if expiry == queueengine.ScavengeDropLimit-1 {
				// After 19th confirmed expiry: Start must still be alive, not yet finalizing.
				queueTCPWaitUntil(t, 4*time.Second, "sc3 19th expiry requeued", func() bool {
					_, _ = c.QueueScavenge(ctx, stqueue.ScavengeReq{MaxItems: 32})
					it, gErr := c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: startKey, Pointer: &ptrStep})
					return gErr == nil && !it.InProgress && it.ScavengeCount == queueengine.ScavengeDropLimit-1
				})
				ins, err = c.QueueInspectRun(ctx, l4, runID)
				require.NoError(t, err)
				require.True(t, ins.Tracked)
				require.Equal(t, uint32(1), ins.NormalJobs)
				require.False(t, ins.Finalizing)
			}
		}

		// 3. On 20th confirmed expiry: Start is dropped and EXACTLY ONE F is enqueued atomically!
		queueTCPWaitUntil(t, 6*time.Second, "sc3 20th expiry drops Start and enqueues F", func() bool {
			_, _ = c.QueueScavenge(ctx, stqueue.ScavengeReq{MaxItems: 32})
			ins, iErr := c.QueueInspectRun(ctx, l4, runID)
			return iErr == nil && ins.Tracked && ins.NormalJobs == 0 && ins.Finalizing
		})
		_, err = c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: startKey, Pointer: &ptrStep})
		require.ErrorIs(t, err, stqueue.ErrNotFound, "Start must be dropped at 20th confirmed expiry")

		fClaim, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrFin,
			MaxItems:    4,
			LeaseTTLMS:  5_000,
			Provisional: false,
			OwnerID:     ownerID,
			ClientID:    "sc3-f",
		})
		require.NoError(t, err)
		require.Len(t, fClaim.Items, 1, "must enqueue exact 1 F")
		require.Equal(t, runID, fClaim.Items[0].GroupID)
		require.NotZero(t, fClaim.Items[0].Flags&stqueue.ItemFlagFinalize)

		require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: fClaim.Items[0].ItemIDHash,
			LeaseToken: fClaim.Items[0].LeaseToken,
			ClientID:   "sc3-f",
		}))

		// Confirm no second F exists.
		fClaimAgain, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrFin,
			MaxItems:    4,
			LeaseTTLMS:  5_000,
			Provisional: false,
			OwnerID:     ownerID,
			ClientID:    "sc3-f",
		})
		require.NoError(t, err)
		require.Empty(t, fClaimAgain.Items)

		_, err = c.QueueInspectRun(ctx, l4, runID)
		require.ErrorIs(t, err, stqueue.ErrRunNotTracked)

		snap := fc.assertReplicaRunTrackerParity(fc.sid0, 1, "sc3_quiescence")
		require.Empty(t, snap)
		require.Zero(t, fc.primaryQueueShard(fc.sid0).ReservedFinalizeBytes())
	})

	t.Run("ColdSpilled_LastJob_And_O1_CancelPointer_And_QueuedStarts_MemoryBound", func(t *testing.T) {
		fc := newFinalizeProdCluster(t, finalizeProdClusterOpts{
			arenaMaxBytes:   128 << 10,
			maxKHot:         2,
			minKHot:         1,
			l0SlotMaxBytes:  512,
			queueLeaderIntv: 35 * time.Millisecond,
			queueMaintIntv:  80 * time.Millisecond,
		})
		ctx := fc.ctx
		c := fc.client
		tbl := fc.coord.Table()

		l4 := findQueueGroupForShard(t, tbl, fc.sid0, 7404)
		l1 := testBytes16(0x41)
		l2 := testBytes16(0x42)
		l3 := testBytes16(0x43)
		ptrColdLast := makeFinalizeScopePointer(l1, l2, l3, l4, 10, 401)
		ptrBulkCold := makeFinalizeScopePointer(l1, l2, l3, l4, 11, 402)
		ptrQueued2K := makeFinalizeScopePointer(l1, l2, l3, l4, 12, 403)
		ptrFin := stqueue.FinalizePointer(ptrColdLast.Scope)
		ownerID := testBytes16(0x54)
		payload2K := bytes.Repeat([]byte("C"), 2048)

		// a leadership change under load fails an enqueue with an unknown
		// outcome, a not-primary error or a deadline.  every enqueue here has an
		// ItemID, so a retry is safe, and a duplicate after an unknown outcome
		// means the first attempt committed.
		leaderChangeErr := func(err error) bool {
			return errors.Is(err, stqueue.ErrMutationOutcomeUnknown) ||
				errors.Is(err, engine.ErrMutationOutcomeUnknown) ||
				errors.Is(err, ErrNotPrimary) ||
				errors.Is(err, context.DeadlineExceeded)
		}
		committedDuplicate := func(err error, sawLeaderChange bool) bool {
			return sawLeaderChange &&
				(errors.Is(err, stqueue.ErrDuplicateItem) || errors.Is(err, stqueue.ErrIdempotentDuplicate))
		}
		leaderChangeBackoff := func(n int) time.Duration {
			return min(time.Duration(n)*20*time.Millisecond, 250*time.Millisecond)
		}

		enqueueRetry := func(req stqueue.EnqueueReq) stqueue.ItemKey {
			t.Helper()
			leaderChanges := 0
			for attempt := range 80 {
				resp, err := c.QueueEnqueue(ctx, req)
				if err == nil {
					return resp.ItemIDHash
				}
				if committedDuplicate(err, leaderChanges > 0) {
					return stqueue.HashItemID(req.ItemID)
				}
				if leaderChangeErr(err) && leaderChanges < 40 {
					leaderChanges++
					time.Sleep(leaderChangeBackoff(leaderChanges))
					continue
				}
				if errors.Is(err, stqueue.ErrArenaFull) || errors.Is(err, stqueue.ErrOverlayFull) {
					fc.kickColdSpill(fc.sid0)
					time.Sleep(15 * time.Millisecond)
					if attempt == 79 {
						require.NoError(t, err, "enqueue %s exhausted arena retries", string(req.ItemID))
					}
					continue
				}
				require.NoError(t, err, "enqueue %s", string(req.ItemID))
			}
			t.Fatalf("enqueue %s failed", string(req.ItemID))
			return stqueue.ItemKey{}
		}

		// --- Part A: Cold-spilled last job triggers F cleanly on last ack ---
		nowMS := fc.clk.NowMS()
		runCold := makeFinalizeULIDGroup(nowMS, 41)
		enqueueRetry(stqueue.EnqueueReq{
			Pointer:         ptrColdLast,
			ItemID:          []byte("sc4-cold-start"),
			GroupID:         runCold,
			AtMS:            nowMS - 100,
			Payload:         []byte("start"),
			FinalizeOnEmpty: true,
		})
		cbStart, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrColdLast,
			MaxItems:    1,
			LeaseTTLMS:  5_000,
			Provisional: true,
			OwnerID:     ownerID,
			ClientID:    "sc4-w",
		})
		require.NoError(t, err)
		require.Len(t, cbStart.Items, 1)
		_, err = c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: cbStart.Items[0].ItemIDHash,
			LeaseToken: cbStart.Items[0].LeaseToken,
			LeaseTTLMS: 10_000,
			ClientID:   "sc4-w",
		})
		require.NoError(t, err)

		// a spill evicts the hot window tail, which is the largest AtMS, and only
		// items whose LSN is persisted.  the last step has the largest AtMS and
		// the lowest LSN of the five items, so every spill takes it first.  if
		// the fillers came first, a spill during the last enqueue could evict
		// fillers and leave the last step hot.
		lastStepKey := enqueueRetry(stqueue.EnqueueReq{
			Pointer: ptrColdLast,
			ItemID:  []byte("sc4-cold-last-step"),
			GroupID: runCold,
			AtMS:    nowMS - 10,
			Payload: payload2K,
		})
		fillerKeys := make([]stqueue.ItemKey, 4)
		for i := range 4 {
			fillerKeys[i] = enqueueRetry(stqueue.EnqueueReq{
				Pointer: ptrColdLast,
				ItemID:  []byte(fmt.Sprintf("sc4-cold-filler-%d", i)),
				GroupID: makeFinalizeULIDGroup(nowMS, uint32(400+i)),
				AtMS:    nowMS - 50 + int64(i),
				Payload: payload2K,
			})
		}
		// Ack Start so lastStepKey is the ONLY remaining job of runCold.
		require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: cbStart.Items[0].ItemIDHash,
			LeaseToken: cbStart.Items[0].LeaseToken,
			ClientID:   "sc4-w",
		}))

		// Force cold spill and verify lastStepKey is genuinely in cold storage!
		queueTCPWaitUntil(t, 8*time.Second, "sc4 lastStepKey spilled to cold", func() bool {
			fc.kickColdSpill(fc.sid0)
			it, gErr := c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: lastStepKey, Pointer: &ptrColdLast})
			return gErr == nil && it.Location == stqueue.ItemLocCold
		})
		// Cancel the 4 filler jobs so claiming ptrColdLast refills and claims lastStepKey directly.
		for i, fk := range fillerKeys {
			require.NoError(t, c.QueueCancelItem(ctx, stqueue.CancelItemReq{
				Pointer:    ptrColdLast,
				ItemIDHash: fk,
				GroupID:    makeFinalizeULIDGroup(nowMS, uint32(400+i)),
			}))
		}

		// Claim & ack the cold-spilled last job -> F must be enqueued atomically!
		var cbLast stqueue.ClaimBatchResp
		queueTCPWaitUntil(t, 5*time.Second, "claim cold-spilled lastStepKey", func() bool {
			resp, cErr := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     ptrColdLast,
				MaxItems:    4,
				LeaseTTLMS:  5_000,
				Provisional: false,
				OwnerID:     ownerID,
				ClientID:    "sc4-w",
			})
			if cErr != nil || len(resp.Items) == 0 {
				return false
			}
			cbLast = resp
			return true
		})
		require.Len(t, cbLast.Items, 1)
		require.Equal(t, lastStepKey, cbLast.Items[0].ItemIDHash)
		require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: cbLast.Items[0].ItemIDHash,
			LeaseToken: cbLast.Items[0].LeaseToken,
			ClientID:   "sc4-w",
		}))

		ins, err := c.QueueInspectRun(ctx, l4, runCold)
		require.NoError(t, err)
		require.True(t, ins.Tracked && ins.NormalJobs == 0 && ins.Finalizing)

		fClaimCold, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrFin,
			MaxItems:    4,
			LeaseTTLMS:  5_000,
			Provisional: false,
			OwnerID:     ownerID,
			ClientID:    "sc4-w",
		})
		require.NoError(t, err)
		require.Len(t, fClaimCold.Items, 1)
		require.Equal(t, runCold, fClaimCold.Items[0].GroupID)
		require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: fClaimCold.Items[0].ItemIDHash,
			LeaseToken: fClaimCold.Items[0].LeaseToken,
			ClientID:   "sc4-w",
		}))

		// --- Part B: O(1) CancelPointer on a cold pointer ---
		runPtrCancel := makeFinalizeULIDGroup(nowMS, 42)
		enqueueRetry(stqueue.EnqueueReq{
			Pointer:         ptrBulkCold,
			ItemID:          []byte("sc4-ptr-cancel-start"),
			GroupID:         runPtrCancel,
			AtMS:            nowMS - 100,
			Payload:         []byte("start"),
			FinalizeOnEmpty: true,
		})
		cbPC, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrBulkCold,
			MaxItems:    1,
			LeaseTTLMS:  5_000,
			Provisional: true,
			OwnerID:     ownerID,
			ClientID:    "sc4-w",
		})
		require.NoError(t, err)
		require.Len(t, cbPC.Items, 1)
		_, err = c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: cbPC.Items[0].ItemIDHash,
			LeaseToken: cbPC.Items[0].LeaseToken,
			LeaseTTLMS: 10_000,
			ClientID:   "sc4-w",
		})
		require.NoError(t, err)

		// the step goes in before the 80 fillers for the same reason as the last
		// step above.  it has the largest AtMS and the lowest LSN, so the first
		// spill of ptrBulkCold always moves it to cold.
		pcStepKey := enqueueRetry(stqueue.EnqueueReq{
			Pointer: ptrBulkCold,
			ItemID:  []byte("sc4-ptr-cancel-step"),
			GroupID: runPtrCancel,
			AtMS:    nowMS - 10,
			Payload: payload2K,
		})
		for i := range 80 {
			enqueueRetry(stqueue.EnqueueReq{
				Pointer: ptrBulkCold,
				ItemID:  []byte(fmt.Sprintf("sc4-cold-ptr-fill-%03d", i)),
				GroupID: makeFinalizeULIDGroup(nowMS, uint32(500+i)),
				AtMS:    nowMS - 200 + int64(i),
				Payload: payload2K,
			})
		}
		require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: cbPC.Items[0].ItemIDHash,
			LeaseToken: cbPC.Items[0].LeaseToken,
			ClientID:   "sc4-w",
		}))

		pQS := fc.primaryQueueShard(fc.sid0)
		require.NotNil(t, pQS)
		queueTCPWaitUntil(t, 8*time.Second, "ptrBulkCold spilled to cold", func() bool {
			fc.kickColdSpill(fc.sid0)
			st := pQS.Table().Stats()
			it, gErr := c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: pcStepKey, Pointer: &ptrBulkCold})
			return st.ColdItemCount >= 60 && gErr == nil && it.Location == stqueue.ItemLocCold
		})

		// CancelPointer on a cold pointer MUST commit in a single O(1) WAL record (deltaLSN == 1)
		// and atomically trigger F for runPtrCancel without reading ColdIndex!
		lsnBefore := pQS.CommittedLSN()
		require.NoError(t, c.QueueCancelPointer(ctx, ptrBulkCold))
		lsnAfter := pQS.CommittedLSN()
		require.Equal(t, uint64(1), lsnAfter-lsnBefore, "CancelPointer on cold pointer must be O(1) (1 WAL record)")

		ins, err = c.QueueInspectRun(ctx, l4, runPtrCancel)
		require.NoError(t, err)
		require.True(t, ins.Tracked && ins.NormalJobs == 0 && ins.Finalizing)

		fClaimPC, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrFin,
			MaxItems:    4,
			LeaseTTLMS:  5_000,
			Provisional: false,
			OwnerID:     ownerID,
			ClientID:    "sc4-w",
		})
		require.NoError(t, err)
		require.Len(t, fClaimPC.Items, 1)
		require.Equal(t, runPtrCancel, fClaimPC.Items[0].GroupID)
		require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: fClaimPC.Items[0].ItemIDHash,
			LeaseToken: fClaimPC.Items[0].LeaseToken,
			ClientID:   "sc4-w",
		}))

		// --- Part C: 2,000 queued FinalizeOnEmpty Starts with only 10 confirmed ---
		//     MUST track ONLY 10 runs (ReservedFinalizeBytes == 10 * fSize), NOT 2,000!
		const (
			totalQueuedStarts = 2000
			confirmCount      = 10
		)
		startBaseMS := fc.clk.NowMS() - 1_000
		const workers = 16
		var nextStart atomic.Int64
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					idx := int(nextStart.Add(1) - 1)
					if idx >= totalQueuedStarts {
						return
					}
					req := stqueue.EnqueueReq{
						Pointer:         ptrQueued2K,
						ItemID:          []byte(fmt.Sprintf("sc4-2k-start-%04d", idx)),
						GroupID:         makeFinalizeULIDGroup(startBaseMS, uint32(10_000+idx)),
						AtMS:            startBaseMS + int64(idx),
						Payload:         []byte("q"),
						FinalizeOnEmpty: true,
					}
					leaderChanges := 0
					for attempt := range 120 {
						_, eErr := c.QueueEnqueue(ctx, req)
						if eErr == nil || committedDuplicate(eErr, leaderChanges > 0) {
							break
						}
						if leaderChangeErr(eErr) && leaderChanges < 40 {
							leaderChanges++
							time.Sleep(leaderChangeBackoff(leaderChanges))
							continue
						}
						if errors.Is(eErr, stqueue.ErrArenaFull) || errors.Is(eErr, stqueue.ErrOverlayFull) {
							fc.kickColdSpill(fc.sid0)
							time.Sleep(15 * time.Millisecond)
							if attempt == 119 {
								errCh <- fmt.Errorf("2k start %d: %w", idx, eErr)
								return
							}
							continue
						}
						errCh <- fmt.Errorf("2k start %d: %w", idx, eErr)
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for eErr := range errCh {
			require.NoError(t, eErr)
		}

		// Before confirming any of the 2,000 Starts: 0 runs tracked, 0 reserved bytes!
		fc.kickColdSpill(fc.sid0)
		require.Empty(t, pQS.Table().RunTrackerSnapshot(), "queued unconfirmed Starts must NOT be tracked")
		require.Zero(t, pQS.ReservedFinalizeBytes(), "queued unconfirmed Starts must NOT reserve finalize bytes")
		require.Greater(t, pQS.Table().Stats().ColdItemCount, int64(1500), "most of the 2,000 Starts must spill to cold")

		// Claim and confirm ONLY 10 of the 2,000 Starts.
		confirmedStarts := make([]stqueue.ClaimedItem, 0, confirmCount)
		queueTCPWaitUntil(t, 8*time.Second, "claim 10 Starts out of 2,000", func() bool {
			need := confirmCount - len(confirmedStarts)
			if need <= 0 {
				return true
			}
			cb, cErr := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     ptrQueued2K,
				MaxItems:    need,
				LeaseTTLMS:  10_000,
				Provisional: true,
				OwnerID:     ownerID,
				ClientID:    "sc4-10",
			})
			if cErr != nil || len(cb.Items) == 0 {
				return false
			}
			confirmedStarts = append(confirmedStarts, cb.Items...)
			return len(confirmedStarts) == confirmCount
		})
		for _, it := range confirmedStarts {
			for attempt := range 40 {
				_, cErr := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					LeaseTTLMS: 15_000,
					ClientID:   "sc4-10",
				})
				if cErr == nil {
					break
				}
				if errors.Is(cErr, stqueue.ErrArenaFull) || errors.Is(cErr, stqueue.ErrOverlayFull) {
					fc.kickColdSpill(fc.sid0)
					time.Sleep(15 * time.Millisecond)
					if attempt == 39 {
						require.NoError(t, cErr, "confirm start exhausted arena retries")
					}
					continue
				}
				require.NoError(t, cErr)
			}
		}

		// Verify memory bound: ONLY 10 tracked runs and 0 user-data arena bytes reserved!
		trackedSnap := fc.assertReplicaRunTrackerParity(fc.sid0, 2, "sc4_10_of_2000_confirmed")
		require.Len(t, trackedSnap, confirmCount, "only the 10 confirmed Starts may be tracked, NOT 2,000")
		require.Zero(t, pQS.ReservedFinalizeBytes(), "armed runs must reserve 0 bytes of user-data Arena")

		// CancelPointer on ptrQueued2K clears the remaining 1,990 cold Starts in O(1)
		// AND atomically enqueues all 10 F jobs into the 64-byte finalize pool without ErrArenaFull!
		lsnBefore2K := pQS.CommittedLSN()
		require.NoError(t, c.QueueCancelPointer(ctx, ptrQueued2K))
		require.Equal(t, uint64(1), pQS.CommittedLSN()-lsnBefore2K,
			"CancelPointer on 2,000 cold Starts must be O(1) (1 WAL record)")
		require.Equal(t, int64(confirmCount)*finalizeArenaChunkBytes, pQS.FinalizePoolAllocatedBytes(),
			"FinalizePoolAllocatedBytes must equal 10 * 64 B")

		// Claim & ack all 10 F jobs cleanly.
		fAcked := make(map[[16]byte]int, confirmCount)
		queueTCPWaitUntil(t, 10*time.Second, "claim and ack all 10 F jobs", func() bool {
			if len(fAcked) == confirmCount {
				return true
			}
			cb, cErr := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     ptrFin,
				MaxItems:    confirmCount,
				LeaseTTLMS:  5_000,
				Provisional: false,
				OwnerID:     ownerID,
				ClientID:    "sc4-f10",
			})
			if cErr != nil || len(cb.Items) == 0 {
				return false
			}
			for _, it := range cb.Items {
				require.NotZero(t, it.Flags&stqueue.ItemFlagFinalize)
				require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "sc4-f10",
				}))
				fAcked[it.GroupID]++
			}
			return len(fAcked) == confirmCount
		})
		for _, it := range confirmedStarts {
			require.Equal(t, 1, fAcked[it.GroupID], "confirmed run %x must receive exact 1 F", it.GroupID)
		}

		// Final quiescence & parity check!
		finalSnap := fc.assertReplicaRunTrackerParity(fc.sid0, 2, "sc4_final_quiescence")
		require.Empty(t, finalSnap)
		require.Zero(t, pQS.ReservedFinalizeBytes())
	})
}
