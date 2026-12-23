package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

type queueTCPCluster struct {
	t          *testing.T
	clk        sys.Clock
	coord      *MemCoordinator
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

func newQueueTCPCluster(t *testing.T, numNodes, numQueueShards, rf int) *queueTCPCluster {
	t.Helper()
	return newQueueTCPClusterWithOpts(t, numNodes, numQueueShards, rf, nil)
}

func newQueueTCPClusterWithOpts(t *testing.T, numNodes, numQueueShards, rf int, mutateNodeCfg func(*NodeConfig)) *queueTCPCluster {
	t.Helper()

	clk := sys.NewRealClock()
	leaseTTL := 600 * time.Millisecond
	maxDrift := 50 * time.Millisecond
	reportInterval := 75 * time.Millisecond

	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "mem-leader",
		LeaderAddr: "mem-leader",
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})

	nodeIDs := make([]string, numNodes)
	azs := []string{"az-a", "az-b", "az-c"}
	addrs := make(map[string]string, numNodes)
	transports := make(map[string]*tcp.Transport, numNodes)
	var handlerMu sync.RWMutex
	handlers := make(map[string]Handler, numNodes)

	for i := range numNodes {
		id := fmt.Sprintf("qn%d", i+1)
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

	initNodes := make([]NodeRow, numNodes)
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
			Transport:                   transports[id],
			ReportInterval:              reportInterval,
			KeyTTL:                      24 * time.Hour,
			ClaimTTL:                    24 * time.Hour,
			KVCacheBytes:                64 << 20,
			KVMinBlockCacheBytes:        8 << 20,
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
		}
		if mutateNodeCfg != nil {
			mutateNodeCfg(&nodeCfg)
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

	queueTCPWaitUntil(t, 10*time.Second, "all queue TCP cluster primaries open and synced", func() bool {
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
			if rep == nil || !rep.IsOpen() || rep.Mode() != ModePrimary {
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
		MaxRetries:   10,
		RetryBackoff: 15 * time.Millisecond,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewClient: %v", err)
	}

	tc := &queueTCPCluster{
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

func (tc *queueTCPCluster) stopNode(id string) {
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

func (tc *queueTCPCluster) close() {
	tc.cancel()
	if tc.clientTr != nil {
		_ = tc.clientTr.Close()
	}
	for _, id := range tc.nodeOrder {
		tc.stopNode(id)
	}
	_ = tc.coord.Close()
}

func queueTCPWaitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func findQueueGroupForShard(t *testing.T, tbl *Table, shardID uint32, salt uint64) [16]byte {
	t.Helper()
	for i := range uint64(100_000) {
		var scope [16]byte
		binary.LittleEndian.PutUint64(scope[0:8], salt)
		binary.LittleEndian.PutUint64(scope[8:16], i)
		if sr, ok := tbl.RouteQueueGroup(scope); ok && sr.ShardID == shardID {
			return scope
		}
	}
	t.Fatalf("failed to find queue group scope routing to shard %d", shardID)
	return [16]byte{}
}

func makeQueuePointerForGroup(groupScope [16]byte, bucketID, keyHash uint64) stqueue.PointerKey {
	var p stqueue.PointerKey
	p.Scope.L1[0] = 1
	p.Scope.L2[0] = 2
	p.Scope.L3[0] = 3
	p.Scope.L4 = groupScope
	p.BucketVer = 1
	p.BucketID = bucketID
	p.KeyHash = keyHash
	return p
}

func TestQueueTCPCoreOpsAndFailover(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 2, 2)
	ctx := context.Background()
	c := tc.client

	// 1. Verify QueueShardIDs returns the 2 sorted queue shards.
	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	require.Less(t, shardIDs[0], shardIDs[1])
	tbl := tc.coord.Table()

	group0 := findQueueGroupForShard(t, tbl, shardIDs[0], 100)
	group1 := findQueueGroupForShard(t, tbl, shardIDs[1], 200)
	ptr0 := makeQueuePointerForGroup(group0, 1, 11)
	ptr0Alt := makeQueuePointerForGroup(group0, 2, 22)
	ptr1 := makeQueuePointerForGroup(group1, 1, 33)

	nowMS := tc.clk.NowMS()
	origGroupID := testBytes16(0x55)
	otherGroupID := testBytes16(0x77)
	ownerID := testBytes16(0x99)

	// 2. Enqueue + duplicate item returning ExistingGroupID.
	largePayload := bytes.Repeat([]byte("Q"), MaxSmallFrameBytes+8192)
	enq1, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer:        ptr0,
		ItemID:         []byte("tcp-job-1"),
		GroupID:        origGroupID,
		AtMS:           nowMS - 100,
		Flags:          3,
		Attempt:        1,
		ConstraintKeys: []byte("ck-tcp"),
		Payload:        largePayload,
	})
	require.NoError(t, err)
	require.Greater(t, enq1.LSN, uint64(0))
	require.Equal(t, stqueue.HashItemID([]byte("tcp-job-1")), enq1.ItemIDHash)

	dupResp, dupErr := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0,
		ItemID:  []byte("tcp-job-1"),
		GroupID: otherGroupID,
		AtMS:    nowMS,
		Payload: []byte("dup"),
	})
	require.ErrorIs(t, dupErr, stqueue.ErrDuplicateItem)
	require.Equal(t, origGroupID, dupResp.ExistingGroupID, "ErrDuplicateItem must preserve ExistingGroupID across wire")
	require.Equal(t, enq1.ItemIDHash, dupResp.ItemIDHash)

	// Enqueue an item on shard 1 as well to verify multi-shard routing.
	enqShard1, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr1,
		ItemID:  []byte("tcp-shard1-job"),
		GroupID: otherGroupID,
		AtMS:    nowMS - 100,
		Payload: []byte("shard1-payload"),
	})
	require.NoError(t, err)
	require.Greater(t, enqShard1.LSN, uint64(0))

	// 3. ClaimBatch (provisional, large payload over bulk lane) + verify LeaseToken >> 44 prefix.
	claimResp, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptr0,
		MaxItems:    4,
		LeaseTTLMS:  2_000,
		Provisional: true,
		OwnerID:     ownerID,
		ClientID:    "tcp-worker-1",
	})
	require.NoError(t, err)
	require.Len(t, claimResp.Items, 1)
	claimed := claimResp.Items[0]
	require.Equal(t, enq1.ItemIDHash, claimed.ItemIDHash)
	require.Equal(t, []byte("tcp-job-1"), claimed.ItemID)
	require.Equal(t, origGroupID, claimed.GroupID)
	require.Equal(t, largePayload, claimed.Payload)
	require.True(t, claimed.Provisional)
	require.Equal(t, shardIDs[0], stqueue.ShardIDFromLeaseToken(claimed.LeaseToken))

	// 4. ConfirmLease (routed by LeaseToken >> 44) returns server expiry > 0.
	confExp, err := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: claimed.ItemIDHash,
		LeaseToken: claimed.LeaseToken,
		LeaseTTLMS: 10_000,
		ClientID:   "tcp-worker-1",
	})
	require.NoError(t, err)
	require.Greater(t, confExp, claimed.LeaseExpiresAtMS)

	// 5. ExtendLease (routed by LeaseToken >> 44) advances server expiry.
	extExp, err := c.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
		ItemIDHash:    claimed.ItemIDHash,
		LeaseToken:    claimed.LeaseToken,
		NewLeaseTTLMS: 30_000,
		ClientID:      "tcp-worker-1",
	})
	require.NoError(t, err)
	require.Greater(t, extExp, confExp)

	// 6. Requeue: NewPointer (both cross-shard and same-shard) rejected with
	// ErrInvalidArg; in-place Requeue on ptr0 succeeds.
	crossErr := c.QueueRequeue(ctx, stqueue.RequeueReq{
		ItemIDHash: claimed.ItemIDHash,
		LeaseToken: claimed.LeaseToken,
		NewAtMS:    nowMS,
		NewPointer: &ptr1, // on shard 1 while lease is on shard 0
		ClientID:   "tcp-worker-1",
	})
	require.ErrorIs(t, crossErr, stqueue.ErrInvalidArg)

	sameShardNewPtrErr := c.QueueRequeue(ctx, stqueue.RequeueReq{
		ItemIDHash: claimed.ItemIDHash,
		LeaseToken: claimed.LeaseToken,
		NewAtMS:    nowMS,
		NewPointer: &ptr0Alt,
		ClientID:   "tcp-worker-1",
	})
	require.ErrorIs(t, sameShardNewPtrErr, stqueue.ErrInvalidArg)

	newFlags := uint16(9)
	newAttempt := uint32(2)
	err = c.QueueRequeue(ctx, stqueue.RequeueReq{
		ItemIDHash:     claimed.ItemIDHash,
		LeaseToken:     claimed.LeaseToken,
		NewAtMS:        tc.clk.NowMS() - 50,
		Flags:          &newFlags,
		Attempt:        &newAttempt,
		Payload:        []byte("requeued-small-payload"),
		ReplacePayload: true,
		ClientID:       "tcp-worker-1",
	})
	require.NoError(t, err)

	// Re-claim from ptr0 and verify updated fields.
	reclaimResp, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:    ptr0,
		MaxItems:   4,
		LeaseTTLMS: 15_000,
		OwnerID:    ownerID,
		ClientID:   "tcp-worker-2",
	})
	require.NoError(t, err)
	require.Len(t, reclaimResp.Items, 1)
	reclaimed := reclaimResp.Items[0]
	require.Equal(t, []byte("requeued-small-payload"), reclaimed.Payload)
	require.Equal(t, uint16(9), reclaimed.Flags)
	require.Equal(t, uint32(2), reclaimed.Attempt)
	require.Equal(t, shardIDs[0], stqueue.ShardIDFromLeaseToken(reclaimed.LeaseToken))

	// 7. UnclaimAndPark returns item and parks ptr0.
	err = c.QueueUnclaimAndPark(ctx, stqueue.UnclaimAndParkReq{
		Pointer: ptr0,
		Items: []stqueue.AckLeaseReq{
			{
				ItemIDHash: reclaimed.ItemIDHash,
				LeaseToken: reclaimed.LeaseToken,
				ClientID:   "tcp-worker-2",
			},
		},
		ParkTTLMS: 250,
		ClientID:  "tcp-worker-2",
	})
	require.NoError(t, err)

	parkedResp, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:    ptr0,
		MaxItems:   4,
		LeaseTTLMS: 15_000,
		OwnerID:    ownerID,
		ClientID:   "tcp-worker-2",
	})
	require.NoError(t, err)
	require.Empty(t, parkedResp.Items)
	require.True(t, parkedResp.Parked)
	require.Greater(t, parkedResp.WakeAtMS, int64(0))

	// Wait until park expires, then reclaim and AckLease (with idempotency TTL).
	var finalClaim stqueue.ClaimedItem
	queueTCPWaitUntil(t, 5*time.Second, "ptr0 unparked and reclaimable", func() bool {
		resp, cErr := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:    ptr0,
			MaxItems:   4,
			LeaseTTLMS: 15_000,
			OwnerID:    ownerID,
			ClientID:   "tcp-worker-3",
		})
		if cErr != nil || len(resp.Items) == 0 {
			return false
		}
		finalClaim = resp.Items[0]
		return true
	})

	err = c.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash:       finalClaim.ItemIDHash,
		LeaseToken:       finalClaim.LeaseToken,
		ClientID:         "tcp-worker-3",
		IdempotencyTTLMS: 60_000,
	})
	require.NoError(t, err)

	// Stale token after ack must fail with ErrInvalidLease.
	err = c.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: finalClaim.ItemIDHash,
		LeaseToken: finalClaim.LeaseToken,
		ClientID:   "tcp-worker-3",
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidLease)

	// Re-enqueuing the same item ID within IdempotencyTTLMS returns ErrIdempotentDuplicate.
	_, idemErr := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0,
		ItemID:  []byte("tcp-job-1"),
		GroupID: origGroupID,
		AtMS:    tc.clk.NowMS(),
		Payload: []byte("retry-after-ack"),
	})
	require.ErrorIs(t, idemErr, stqueue.ErrIdempotentDuplicate)

	// Claim and ack the shard 1 item as well.
	s1Claim, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:    ptr1,
		MaxItems:   2,
		LeaseTTLMS: 15_000,
		OwnerID:    ownerID,
		ClientID:   "tcp-worker-s1",
	})
	require.NoError(t, err)
	require.Len(t, s1Claim.Items, 1)
	require.Equal(t, shardIDs[1], stqueue.ShardIDFromLeaseToken(s1Claim.Items[0].LeaseToken))
	require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: s1Claim.Items[0].ItemIDHash,
		LeaseToken: s1Claim.Items[0].LeaseToken,
		ClientID:   "tcp-worker-s1",
	}))

	// 8. Oversized request local size check (> tcp.MaxBulkFrameBytes) rejects locally.
	oversizedPayload := make([]byte, tcp.MaxBulkFrameBytes+1)
	_, oversizeErr := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0,
		ItemID:  []byte("oversized-job"),
		GroupID: origGroupID,
		AtMS:    tc.clk.NowMS(),
		Payload: oversizedPayload,
	})
	require.ErrorIs(t, oversizeErr, stqueue.ErrInvalidArg)
	require.NotErrorIs(t, oversizeErr, tcp.ErrFrameTooLarge)

	// 9. Primary kill + transparent client retry/failover on live TCP cluster.
	sid0 := shardIDs[0]
	sr0, ok := tc.coord.Table().Shard(sid0)
	require.True(t, ok)
	oldPrimary := sr0.Primary
	var survivingFollower string
	for _, r := range sr0.InSync {
		if r != oldPrimary {
			survivingFollower = r
			break
		}
	}
	require.NotEmpty(t, survivingFollower)

	// Enqueue, claim, and confirm a lease before killing oldPrimary.
	failoverEnq, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0,
		ItemID:  []byte("failover-live-lease"),
		GroupID: origGroupID,
		AtMS:    tc.clk.NowMS() - 100,
		Payload: []byte("must-survive-kill"),
	})
	require.NoError(t, err)

	failoverClaimResp, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptr0,
		MaxItems:    2,
		LeaseTTLMS:  5_000,
		Provisional: true,
		OwnerID:     ownerID,
		ClientID:    "failover-worker",
	})
	require.NoError(t, err)
	require.Len(t, failoverClaimResp.Items, 1)
	liveLease := failoverClaimResp.Items[0]
	require.Equal(t, failoverEnq.ItemIDHash, liveLease.ItemIDHash)

	beforeKillExp, err := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: liveLease.ItemIDHash,
		LeaseToken: liveLease.LeaseToken,
		LeaseTTLMS: 30_000,
		ClientID:   "failover-worker",
	})
	require.NoError(t, err)
	require.Greater(t, beforeKillExp, int64(0))

	// Wait until survivingFollower has replicated all committed records on sid0.
	queueTCPWaitUntil(t, 5*time.Second, "surviving follower replicated sid0", func() bool {
		pQ := tc.nodes[oldPrimary].QueueGroup(sid0)
		fQ := tc.nodes[survivingFollower].QueueGroup(sid0)
		return pQ != nil && fQ != nil && fQ.DurableLSN() >= pQ.CommittedLSN()
	})

	// Start Controller on survivingFollower to perform crash failover election.
	ctrl := NewController(tc.coord, tc.nodes[survivingFollower].ControllerConfig(ControllerConfig{
		Clock:         tc.clk,
		LeaseTTL:      600 * time.Millisecond,
		MaxDrift:      50 * time.Millisecond,
		NodeDeadAfter: 400 * time.Millisecond,
		StepInterval:  50 * time.Millisecond,
	}))
	ctrl.Start(ctx)
	t.Cleanup(ctrl.Stop)

	// Verify client still caches oldPrimary before we kill it.
	cachedBefore, ok := c.Table().Shard(sid0)
	require.True(t, ok)
	require.Equal(t, oldPrimary, cachedBefore.Primary)

	// Kill oldPrimary (closes TCP transport and Node).
	tc.stopNode(oldPrimary)

	// Wait for Controller to elect survivingFollower and open it as primary.
	queueTCPWaitUntil(t, 10*time.Second, "survivingFollower promoted to primary for sid0", func() bool {
		cur, exists := tc.coord.Table().Shard(sid0)
		if !exists || cur.Primary != survivingFollower || cur.MinCommittedTerm < cur.Term {
			return false
		}
		rep := tc.nodes[survivingFollower].Replica(sid0)
		return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary
	})

	// client still uses stale routing to oldPrimary; QueueExtendLease must
	// transparently fail over, refresh the table, and succeed on survivingFollower!
	afterKillExp, err := c.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
		ItemIDHash:    liveLease.ItemIDHash,
		LeaseToken:    liveLease.LeaseToken,
		NewLeaseTTLMS: 60_000,
		ClientID:      "failover-worker",
	})
	require.NoError(t, err)
	require.Greater(t, afterKillExp, beforeKillExp)

	cachedAfter, ok := c.Table().Shard(sid0)
	require.True(t, ok)
	require.Equal(t, survivingFollower, cachedAfter.Primary)

	// Ack the surviving lease and run a fresh Enqueue -> ClaimBatch -> Ack cycle on the new primary.
	require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: liveLease.ItemIDHash,
		LeaseToken: liveLease.LeaseToken,
		ClientID:   "failover-worker",
	}))

	postEnq, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0,
		ItemID:  []byte("post-failover-job"),
		GroupID: origGroupID,
		AtMS:    tc.clk.NowMS() - 50,
		Payload: []byte("after-failover"),
	})
	require.NoError(t, err)
	postClaim, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:    ptr0,
		MaxItems:   2,
		LeaseTTLMS: 10_000,
		OwnerID:    ownerID,
		ClientID:   "post-worker",
	})
	require.NoError(t, err)
	require.Len(t, postClaim.Items, 1)
	require.Equal(t, postEnq.ItemIDHash, postClaim.Items[0].ItemIDHash)
	require.Equal(t, []byte("after-failover"), postClaim.Items[0].Payload)
	require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: postClaim.Items[0].ItemIDHash,
		LeaseToken: postClaim.Items[0].LeaseToken,
		ClientID:   "post-worker",
	}))
}

func TestQueueTCPClientRetryAndErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("ErrOverlayFull_retries_with_backoff_then_succeeds", func(t *testing.T) {
		clk := sys.NewRealClock()
		coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:      clk,
			LeaderID:   "mem-leader",
			LeaderAddr: "mem-leader",
		})
		t.Cleanup(func() { _ = coord.Close() })
		_, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			},
			RF:             1,
			NumQueueShards: 1,
		})
		require.NoError(t, err)

		mt := NewMemTransport(clk)
		var calls int
		mt.Register("n1:9000", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			require.Equal(t, MsgQueueEnqueue, msgID)
			req, decErr := DecodeQueueEnqueueReq(payload)
			require.NoError(t, decErr)
			calls++
			if calls <= 2 {
				b, encErr := EncodeQueueEnqueueResp(QueueEnqueueResp{
					Err: EncodeWireError(stqueue.ErrOverlayFull),
				})
				return msgID, b, encErr
			}
			b, encErr := EncodeQueueEnqueueResp(QueueEnqueueResp{
				LSN:        77,
				ItemIDHash: stqueue.HashItemID(req.Req.ItemID),
			})
			return msgID, b, encErr
		})

		c, err := NewClient(ClientConfig{
			Transport:    mt.Client("c1"),
			Coordinator:  coord,
			Clock:        clk,
			MaxRetries:   4,
			RetryBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)

		resp, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: testQueuePointer(3),
			ItemID:  []byte("retry-overlay"),
		})
		require.NoError(t, err)
		require.Equal(t, uint64(77), resp.LSN)
		require.Equal(t, 3, calls)
	})

	t.Run("ErrMutationOutcomeUnknown_not_retried_and_matches_both_sentinels", func(t *testing.T) {
		clk := sys.NewRealClock()
		coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:      clk,
			LeaderID:   "mem-leader",
			LeaderAddr: "mem-leader",
		})
		t.Cleanup(func() { _ = coord.Close() })
		_, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			},
			RF:             1,
			NumQueueShards: 1,
		})
		require.NoError(t, err)

		mt := NewMemTransport(clk)
		var calls int
		mt.Register("n1:9000", func(_ context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
			calls++
			b, encErr := EncodeQueueEnqueueResp(QueueEnqueueResp{
				Err: EncodeWireError(stqueue.ErrMutationOutcomeUnknown),
			})
			return msgID, b, encErr
		})

		c, err := NewClient(ClientConfig{
			Transport:    mt.Client("c1"),
			Coordinator:  coord,
			Clock:        clk,
			MaxRetries:   5,
			RetryBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)

		_, err = c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: testQueuePointer(4),
			ItemID:  []byte("ambig-item"),
		})
		require.ErrorIs(t, err, stqueue.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
		require.Equal(t, 1, calls, "non-idempotent queue write must not retry ErrMutationOutcomeUnknown")
	})

	t.Run("NoQueueShards_returns_ErrShardNotFound_and_ZeroLeaseToken_returns_ErrInvalidArg", func(t *testing.T) {
		clk := sys.NewRealClock()
		coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:      clk,
			LeaderID:   "mem-leader",
			LeaderAddr: "mem-leader",
		})
		t.Cleanup(func() { _ = coord.Close() })
		_, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			},
			RF:           1,
			NumRunShards: 1,
		})
		require.NoError(t, err)

		mt := NewMemTransport(clk)
		c, err := NewClient(ClientConfig{
			Transport:    mt.Client("c1"),
			Coordinator:  coord,
			Clock:        clk,
			MaxRetries:   2,
			RetryBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)

		require.Empty(t, c.QueueShardIDs())
		_, err = c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: testQueuePointer(5),
			ItemID:  []byte("no-queue-shards"),
		})
		require.ErrorIs(t, err, ErrShardNotFound)

		_, err = c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{LeaseToken: 0})
		require.ErrorIs(t, err, stqueue.ErrInvalidArg)
	})
}
