package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestQueueClaimWorkCodecRoundTrip(t *testing.T) {
	hdr := ClientHeader{ShardID: 19, Epoch: 7, TableVersion: 41}
	ptr := testQueuePointer(11)
	ownerID := testBytes16(0x41)
	gid := testBytes16(0x52)
	itemHash := stqueue.HashItemID([]byte("cw-codec-item"))

	inReq := QueueClaimWorkReq{
		Header: hdr,
		Req: stqueue.ClaimWorkReq{
			OwnerID:     ownerID,
			Seq:         123456,
			ClientID:    "cw-scanner-1",
			MaxItems:    24,
			LeaseTTLMS:  2_000,
			Provisional: true,
			LookaheadMS: 150,
			MaxWait:     4_250 * time.Millisecond,
			ShardID:     19,
		},
	}
	reqBytes, err := EncodeQueueClaimWorkReq(inReq)
	require.NoError(t, err)
	gotReq, err := DecodeQueueClaimWorkReq(reqBytes)
	require.NoError(t, err)
	require.True(t, reflect.DeepEqual(gotReq, inReq), "got=%+v want=%+v", gotReq, inReq)
	assertTruncatedAndTrailing(t, "QueueClaimWorkReq", reqBytes, DecodeQueueClaimWorkReq)

	// Verify MaxWaitMS overflow is rejected cleanly during decode.
	corruptReq := append([]byte(nil), reqBytes...)
	// MaxWaitMS sits right before the trailing 4-byte ShardID.
	maxWaitOff := len(corruptReq) - 4 - 8
	binary.LittleEndian.PutUint64(corruptReq[maxWaitOff:maxWaitOff+8], math.MaxInt64)
	_, err = DecodeQueueClaimWorkReq(corruptReq)
	require.ErrorIs(t, err, ErrInvalidMessage)

	respCases := []struct {
		name string
		in   QueueClaimWorkResp
	}{
		{
			name: "items",
			in: QueueClaimWorkResp{
				Resp: stqueue.ClaimWorkResp{
					Pointer: ptr,
					Items: []stqueue.ClaimedItem{
						{
							Pointer:             ptr,
							ItemID:              []byte("cw-codec-item"),
							ItemIDHash:          itemHash,
							GroupID:             gid,
							AtMS:                1766000011000,
							EnqueueLSN:          33,
							Flags:               0x0013,
							ConstraintKeys:      []byte("ck-codec"),
							Payload:             []byte("codec-payload"),
							LeaseToken:          (uint64(19) << 44) | 7,
							LeaseExpiresAtMS:    1766000013000,
							ClientID:            "cw-scanner-1",
							Provisional:         true,
							Attempt:             3,
							ScavengeCount:       1,
							ProvisionalExpiries: 2,
							SystemLatencyMS:     9,
							SojournLatencyMS:    22,
						},
					},
					RemainingCount: 7,
					NextAtMS:       1766000020000,
					Priority:       300,
				},
			},
		},
		{
			name: "empty",
			in:   QueueClaimWorkResp{},
		},
		{
			name: "limit_exceeded",
			in:   QueueClaimWorkResp{Err: EncodeWireError(statestore.ErrLimitExceeded)},
		},
	}
	for _, tc := range respCases {
		t.Run(tc.name, func(t *testing.T) {
			b, encErr := EncodeQueueClaimWorkResp(tc.in)
			require.NoError(t, encErr)
			got, decErr := DecodeQueueClaimWorkResp(b)
			require.NoError(t, decErr)
			require.True(t, reflect.DeepEqual(got, tc.in), "got=%+v want=%+v", got, tc.in)
			assertTruncatedAndTrailing(t, "QueueClaimWorkResp/"+tc.name, b, DecodeQueueClaimWorkResp)
		})
	}
}

// claimWorkDropOnceTransport wraps a real RPCTransport, asserts MsgQueueClaimWork
// uses CallBulk, lets the first MsgQueueClaimWork commit on the real primary,
// records its committed response, and replaces that reply with
// WireErrMutationOutcomeUnknown to simulate a dropped/ambiguous reply.
type claimWorkDropOnceTransport struct {
	inner RPCTransport

	mu               sync.Mutex
	claimWorkCalls   int
	usedControlLane  bool
	seenNonces       []queueengine.ClaimWorkNonceKey
	firstDroppedResp QueueClaimWorkResp
}

func (t *claimWorkDropOnceTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID == MsgQueueClaimWork {
		t.mu.Lock()
		t.usedControlLane = true
		t.mu.Unlock()
	}
	return t.inner.Call(ctx, addr, msgID, payload)
}

func (t *claimWorkDropOnceTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID != MsgQueueClaimWork {
		return t.inner.CallBulk(ctx, addr, msgID, payload)
	}
	req, decErr := DecodeQueueClaimWorkReq(payload)
	respID, respBytes, err := t.inner.CallBulk(ctx, addr, msgID, payload)
	if err != nil || decErr != nil {
		return respID, respBytes, err
	}

	t.mu.Lock()
	t.claimWorkCalls++
	callNum := t.claimWorkCalls
	t.seenNonces = append(t.seenNonces, queueengine.ClaimWorkNonceKey{
		OwnerID: req.Req.OwnerID,
		Seq:     req.Req.Seq,
	})
	if callNum == 1 {
		if committed, err := DecodeQueueClaimWorkResp(respBytes); err == nil {
			t.firstDroppedResp = committed
		}
		t.mu.Unlock()
		droppedBytes, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{
			Err: EncodeWireError(stqueue.ErrMutationOutcomeUnknown),
		})
		return msgID, droppedBytes, encErr
	}
	t.mu.Unlock()
	return respID, respBytes, nil
}

func TestQueueClaimWorkDroppedResponseNonceReplay(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 2, 2)
	ctx := context.Background()

	shardIDs := tc.client.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	sid0 := shardIDs[0]

	tbl := tc.coord.Table()
	group0 := findQueueGroupForShard(t, tbl, sid0, 501)
	ptr0 := makeQueuePointerForGroup(group0, 1, 101)
	nowMS := tc.clk.NowMS()

	// Enqueue two due items on shard 0.
	enq1, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0,
		ItemID:  []byte("nonce-job-1"),
		GroupID: testBytes16(0x11),
		AtMS:    nowMS - 200,
		Payload: []byte("payload-1"),
	})
	require.NoError(t, err)
	enq2, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0,
		ItemID:  []byte("nonce-job-2"),
		GroupID: testBytes16(0x12),
		AtMS:    nowMS - 100,
		Payload: []byte("payload-2"),
	})
	require.NoError(t, err)

	// Build a client whose transport drops the first MsgQueueClaimWork response
	// after the primary commits and caches it, returning ErrMutationOutcomeUnknown.
	dropTr := &claimWorkDropOnceTransport{inner: tc.clientTr}
	seeds := make([]string, len(tc.nodeOrder))
	for i, id := range tc.nodeOrder {
		seeds[i] = tc.addrs[id]
	}
	retryClient, err := NewClient(ClientConfig{
		Transport:    dropTr,
		Seeds:        seeds,
		Clock:        tc.clk,
		MaxRetries:   5,
		RetryBackoff: 10 * time.Millisecond,
	})
	require.NoError(t, err)

	ownerID := testBytes16(0xA1)
	firstSeq := uint64(77)
	got1, err := retryClient.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
		OwnerID:    ownerID,
		Seq:        firstSeq,
		ClientID:   "nonce-worker",
		MaxItems:   1,
		LeaseTTLMS: 5_000,
		MaxWait:    1 * time.Second,
	})
	require.NoError(t, err)
	require.Len(t, got1.Items, 1)

	dropTr.mu.Lock()
	require.False(t, dropTr.usedControlLane, "MsgQueueClaimWork must always use CallBulk (D8)")
	require.Equal(t, 2, dropTr.claimWorkCalls, "expected initial attempt + 1 idempotent retry")
	require.Len(t, dropTr.seenNonces, 2)
	require.Equal(t, dropTr.seenNonces[0], dropTr.seenNonces[1], "retry must reuse the exact same (OwnerID, Seq)")
	droppedResp := dropTr.firstDroppedResp
	dropTr.mu.Unlock()

	require.Len(t, droppedResp.Resp.Items, 1)
	require.Equal(t, enq1.ItemIDHash, got1.Items[0].ItemIDHash)
	require.Equal(t, droppedResp.Resp.Items[0].ItemIDHash, got1.Items[0].ItemIDHash)
	require.Equal(t, droppedResp.Resp.Items[0].LeaseToken, got1.Items[0].LeaseToken,
		"replayed ClaimWork must return the exact same LeaseToken without double-claiming")
	require.True(t, got1.Items[0].Provisional)
	require.Equal(t, sid0, stqueue.ShardIDFromLeaseToken(got1.Items[0].LeaseToken))

	// Explicit replay with the exact same (OwnerID, Seq) returns the exact same result.
	got1Again, err := tc.client.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
		OwnerID:    ownerID,
		Seq:        firstSeq,
		ClientID:   "nonce-worker",
		MaxItems:   1,
		LeaseTTLMS: 5_000,
		MaxWait:    0,
	})
	require.NoError(t, err)
	require.Len(t, got1Again.Items, 1)
	require.Equal(t, got1.Items[0].ItemIDHash, got1Again.Items[0].ItemIDHash)
	require.Equal(t, got1.Items[0].LeaseToken, got1Again.Items[0].LeaseToken)

	// Confirm the replayed provisional lease so ptr0's provisional gate clears
	// and verify the replayed LeaseToken is live and valid.
	_, err = tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: got1.Items[0].ItemIDHash,
		LeaseToken: got1.Items[0].LeaseToken,
		LeaseTTLMS: 15_000,
		ClientID:   "nonce-worker",
	})
	require.NoError(t, err)

	// A new Seq claims the second item (not already consumed by the retry!).
	got2, err := tc.client.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
		OwnerID:    ownerID,
		Seq:        firstSeq + 1,
		ClientID:   "nonce-worker",
		MaxItems:   1,
		LeaseTTLMS: 5_000,
		MaxWait:    1 * time.Second,
	})
	require.NoError(t, err)
	require.Len(t, got2.Items, 1)
	require.Equal(t, enq2.ItemIDHash, got2.Items[0].ItemIDHash)
	require.NotEqual(t, got1.Items[0].LeaseToken, got2.Items[0].LeaseToken)

	// Verify Fence() clears the group's ClaimWorkReplayCache so a demoted replica
	// never serves stale replay entries.
	sr0, ok := tc.coord.Table().Shard(sid0)
	require.True(t, ok)
	pGroup := tc.nodes[sr0.Primary].QueueGroup(sid0)
	require.NotNil(t, pGroup)
	replay := pGroup.ClaimWorkReplay()
	require.NotNil(t, replay)
	require.GreaterOrEqual(t, replay.Len(), 1)
	_, _, _, err = pGroup.Fence()
	require.NoError(t, err)
	require.Equal(t, 0, replay.Len())
}

func TestQueueClaimWorkParkedRedirectsOnPrimaryCrash(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 2, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	sid0 := shardIDs[0]

	tbl := tc.coord.Table()
	sr0, ok := tbl.Shard(sid0)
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

	group0 := findQueueGroupForShard(t, tbl, sid0, 601)
	ptr0 := makeQueuePointerForGroup(group0, 1, 202)

	// Start Controller on survivingFollower so crashing oldPrimary triggers failover.
	ctrl := NewController(tc.coord, tc.nodes[survivingFollower].ControllerConfig(ControllerConfig{
		Clock:         tc.clk,
		LeaseTTL:      600 * time.Millisecond,
		MaxDrift:      50 * time.Millisecond,
		NodeDeadAfter: 400 * time.Millisecond,
		StepInterval:  50 * time.Millisecond,
	}))
	ctrl.Start(ctx)
	t.Cleanup(ctrl.Stop)

	// Park a long-poll QueueClaimWork (MaxWait: 4s) on empty shard sid0.
	type claimResult struct {
		resp stqueue.ClaimWorkResp
		err  error
	}
	resCh := make(chan claimResult, 1)
	startTime := time.Now()
	go func() {
		resp, err := c.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
			ClientID:   "parked-crash-worker",
			MaxItems:   4,
			LeaseTTLMS: 5_000,
			MaxWait:    4 * time.Second,
		})
		resCh <- claimResult{resp: resp, err: err}
	}()

	// Wait until the ClaimWork RPC is actively parked on oldPrimary.
	queueTCPWaitUntil(t, 3*time.Second, "ClaimWork parked on oldPrimary", func() bool {
		return tc.nodes[oldPrimary].ClaimWorkActive() == 1
	})

	// Crash/stop oldPrimary while the call is parked.
	tc.stopNode(oldPrimary)

	// Wait for survivingFollower to elect and open as primary, then enqueue work.
	queueTCPWaitUntil(t, 10*time.Second, "survivingFollower promoted for sid0", func() bool {
		cur, exists := tc.coord.Table().Shard(sid0)
		if !exists || cur.Primary != survivingFollower || cur.MinCommittedTerm < cur.Term {
			return false
		}
		rep := tc.nodes[survivingFollower].Replica(sid0)
		return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary
	})

	enqResp, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0,
		ItemID:  []byte("after-crash-item"),
		GroupID: testBytes16(0x61),
		AtMS:    tc.clk.NowMS() - 50,
		Payload: []byte("woke-on-new-primary"),
	})
	require.NoError(t, err)

	select {
	case res := <-resCh:
		elapsed := time.Since(startTime)
		require.NoError(t, res.err)
		require.Len(t, res.resp.Items, 1)
		require.Equal(t, enqResp.ItemIDHash, res.resp.Items[0].ItemIDHash)
		require.Equal(t, []byte("woke-on-new-primary"), res.resp.Items[0].Payload)
		require.True(t, res.resp.Items[0].Provisional)
		require.Equal(t, sid0, stqueue.ShardIDFromLeaseToken(res.resp.Items[0].LeaseToken))
		require.Less(t, elapsed, 3500*time.Millisecond,
			"parked ClaimWork should wake immediately on primary crash and redirect without waiting out the 4s park timeout")
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for parked QueueClaimWork to redirect after primary crash")
	}
}

func TestQueueClaimWorkProvisionalExpiryAndFailover(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 2, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	sid0 := shardIDs[0]

	tbl := tc.coord.Table()
	sr0, ok := tbl.Shard(sid0)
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

	group0 := findQueueGroupForShard(t, tbl, sid0, 701)
	ptr0 := makeQueuePointerForGroup(group0, 1, 303)

	enq, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0,
		ItemID:  []byte("prov-expiry-job"),
		GroupID: testBytes16(0x71),
		AtMS:    tc.clk.NowMS() - 100,
		Payload: []byte("provisional-payload"),
	})
	require.NoError(t, err)

	// claim with a short lease and leave it unconfirmed.  the cluster client
	// sends Provisional=true even if the caller passes Provisional=false.
	firstClaim, err := c.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
		ClientID:    "prov-worker-1",
		MaxItems:    2,
		LeaseTTLMS:  250,
		Provisional: false,
		MaxWait:     1 * time.Second,
	})
	require.NoError(t, err)
	require.Len(t, firstClaim.Items, 1)
	it1 := firstClaim.Items[0]
	require.Equal(t, enq.ItemIDHash, it1.ItemIDHash)
	require.True(t, it1.Provisional, "ClaimWork on wire must always be provisional (D5)")
	require.Equal(t, sid0, stqueue.ShardIDFromLeaseToken(it1.LeaseToken))

	// Wait for the unconfirmed provisional lease to expire and be reclaimed.
	var reclaimed stqueue.ClaimedItem
	queueTCPWaitUntil(t, 5*time.Second, "unconfirmed provisional lease expired and reclaimed", func() bool {
		resp, cwErr := c.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
			ClientID:   "prov-worker-2",
			MaxItems:   2,
			LeaseTTLMS: 2_000,
			MaxWait:    0,
		})
		if cwErr != nil || len(resp.Items) == 0 {
			return false
		}
		reclaimed = resp.Items[0]
		return true
	})
	require.Equal(t, enq.ItemIDHash, reclaimed.ItemIDHash)
	require.NotEqual(t, it1.LeaseToken, reclaimed.LeaseToken)
	require.GreaterOrEqual(t, reclaimed.ProvisionalExpiries, uint32(1))
	require.Equal(t, sid0, stqueue.ShardIDFromLeaseToken(reclaimed.LeaseToken))

	// Confirming the expired provisional lease token must fail with ErrInvalidLease.
	_, expConfErr := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: it1.ItemIDHash,
		LeaseToken: it1.LeaseToken,
		LeaseTTLMS: 10_000,
		ClientID:   "prov-worker-1",
	})
	require.ErrorIs(t, expConfErr, stqueue.ErrInvalidLease)

	// 2. Confirm the reclaimed lease and verify it survives primary crash + failover.
	confExp, err := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: reclaimed.ItemIDHash,
		LeaseToken: reclaimed.LeaseToken,
		LeaseTTLMS: 30_000,
		ClientID:   "prov-worker-2",
	})
	require.NoError(t, err)
	require.Greater(t, confExp, reclaimed.LeaseExpiresAtMS)

	queueTCPWaitUntil(t, 5*time.Second, "survivingFollower replicated confirmed lease", func() bool {
		pQ := tc.nodes[oldPrimary].QueueGroup(sid0)
		fQ := tc.nodes[survivingFollower].QueueGroup(sid0)
		return pQ != nil && fQ != nil && fQ.DurableLSN() >= pQ.CommittedLSN()
	})

	ctrl := NewController(tc.coord, tc.nodes[survivingFollower].ControllerConfig(ControllerConfig{
		Clock:         tc.clk,
		LeaseTTL:      600 * time.Millisecond,
		MaxDrift:      50 * time.Millisecond,
		NodeDeadAfter: 400 * time.Millisecond,
		StepInterval:  50 * time.Millisecond,
	}))
	ctrl.Start(ctx)
	t.Cleanup(ctrl.Stop)

	tc.stopNode(oldPrimary)

	queueTCPWaitUntil(t, 10*time.Second, "survivingFollower promoted to primary for sid0", func() bool {
		cur, exists := tc.coord.Table().Shard(sid0)
		if !exists || cur.Primary != survivingFollower || cur.MinCommittedTerm < cur.Term {
			return false
		}
		rep := tc.nodes[survivingFollower].Replica(sid0)
		return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary
	})

	// Confirmed lease must NOT be double-claimed on the new primary.
	emptyResp, err := c.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
		ClientID: "prov-worker-3",
		MaxItems: 2,
		MaxWait:  0,
	})
	require.NoError(t, err)
	require.Empty(t, emptyResp.Items, "confirmed lease must remain leased across failover")

	// Extending and acking the confirmed lease by LeaseToken >> 44 must succeed on the new primary.
	extExp, err := c.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
		ItemIDHash:    reclaimed.ItemIDHash,
		LeaseToken:    reclaimed.LeaseToken,
		NewLeaseTTLMS: 60_000,
		ClientID:      "prov-worker-2",
	})
	require.NoError(t, err)
	require.Greater(t, extExp, confExp)

	require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: reclaimed.ItemIDHash,
		LeaseToken: reclaimed.LeaseToken,
		ClientID:   "prov-worker-2",
	}))
}

func TestQueueVolatileProvisional_FailoverDropsReservationAndPreventsDoubleConfirm(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 2, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	sid0 := shardIDs[0]

	tbl := tc.coord.Table()
	sr0, ok := tbl.Shard(sid0)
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

	group0 := findQueueGroupForShard(t, tbl, sid0, 777)
	ptr0 := makeQueuePointerForGroup(group0, 1, 777)

	enq, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0,
		ItemID:  []byte("volatile-failover-job"),
		GroupID: testBytes16(0x77),
		AtMS:    tc.clk.NowMS() - 100,
		Payload: []byte("vf-payload"),
	})
	require.NoError(t, err)

	// Wait for follower to replicate the enqueue so it is eligible for promotion.
	queueTCPWaitUntil(t, 5*time.Second, "survivingFollower replicated enqueue", func() bool {
		pQ := tc.nodes[oldPrimary].QueueGroup(sid0)
		fQ := tc.nodes[survivingFollower].QueueGroup(sid0)
		return pQ != nil && fQ != nil && fQ.DurableLSN() >= pQ.CommittedLSN()
	})

	// Worker 1 takes a volatile provisional claim on oldPrimary (0 WAL, long TTL so
	// it would NOT expire on its own). Flush pending deferred apply before
	// recording AppliedLSN so the prior enqueue apply isn't counted as a claim WAL write.
	oldPrimaryQG := tc.nodes[oldPrimary].QueueGroup(sid0)
	require.NoError(t, tc.nodes[oldPrimary].PersistKVCommitsNow())
	queueTCPWaitUntil(t, 5*time.Second, "oldPrimaryQG applied enqueue before volatile claim", func() bool {
		return !oldPrimaryQG.HasPendingApply()
	})
	lsnBeforeClaim := oldPrimaryQG.AppliedLSN()
	claim1, err := c.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
		ClientID:   "vf-worker-1",
		MaxItems:   1,
		LeaseTTLMS: 60_000,
		MaxWait:    1 * time.Second,
	})
	require.NoError(t, err)
	require.Len(t, claim1.Items, 1)
	it1 := claim1.Items[0]
	require.Equal(t, enq.ItemIDHash, it1.ItemIDHash)
	require.True(t, it1.Provisional)
	require.True(t, stqueue.IsVolatileLeaseToken(it1.LeaseToken))
	// Background leader digest ticks may append OpReplicaDigest while the claim
	// runs; verify zero claim/mutation WAL records were written after lsnBeforeClaim.
	if afterLSN := oldPrimaryQG.AppliedLSN(); afterLSN > lsnBeforeClaim {
		w := tc.nodes[oldPrimary].shardWAL(sid0)
		require.NotNil(t, w)
		require.NoError(t, w.ReplayShardRange(sid0, lsnBeforeClaim+1, afterLSN, func(rec wal.Record) error {
			if rec.Type != wal.RecPartitionBatch {
				return nil
			}
			env, decErr := partition.DecodeEnvelope(rec.Payload, false)
			require.NoError(t, decErr)
			ops, decErr := queueengine.DecodeBatchOps(env.Payload)
			require.NoError(t, decErr)
			for _, op := range ops {
				require.Equal(t, queueengine.OpReplicaDigest, op.Kind, "volatile ClaimWork must write 0 non-digest WAL ops (got kind=%d)", op.Kind)
			}
			return nil
		}))
	}

	// Crash oldPrimary and promote survivingFollower at a higher term.
	ctrl := NewController(tc.coord, tc.nodes[survivingFollower].ControllerConfig(ControllerConfig{
		Clock:         tc.clk,
		LeaseTTL:      600 * time.Millisecond,
		MaxDrift:      50 * time.Millisecond,
		NodeDeadAfter: 400 * time.Millisecond,
		StepInterval:  50 * time.Millisecond,
	}))
	ctrl.Start(ctx)
	t.Cleanup(ctrl.Stop)

	tc.stopNode(oldPrimary)

	queueTCPWaitUntil(t, 10*time.Second, "survivingFollower promoted to primary for sid0", func() bool {
		cur, exists := tc.coord.Table().Shard(sid0)
		if !exists || cur.Primary != survivingFollower || cur.MinCommittedTerm < cur.Term {
			return false
		}
		rep := tc.nodes[survivingFollower].Replica(sid0)
		return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary
	})

	// New primary has no volatile reservation from oldPrimary, so Worker 2
	// immediately claims the item with a distinct term-tagged token and confirms it.
	claim2, err := c.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
		ClientID:   "vf-worker-2",
		MaxItems:   1,
		LeaseTTLMS: 60_000,
		MaxWait:    2 * time.Second,
	})
	require.NoError(t, err)
	require.Len(t, claim2.Items, 1)
	it2 := claim2.Items[0]
	require.Equal(t, enq.ItemIDHash, it2.ItemIDHash)
	require.True(t, stqueue.IsVolatileLeaseToken(it2.LeaseToken))
	require.NotEqual(t, it1.LeaseToken, it2.LeaseToken)
	require.NotEqual(t,
		stqueue.TermTagFromVolatileLeaseToken(it1.LeaseToken),
		stqueue.TermTagFromVolatileLeaseToken(it2.LeaseToken),
		"promoted primary must issue volatile token with a new term tag",
	)

	_, err = c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: it2.ItemIDHash,
		LeaseToken: it2.LeaseToken,
		LeaseTTLMS: 30_000,
		ClientID:   "vf-worker-2",
	})
	require.NoError(t, err)

	// Worker 1's retried ConfirmLease (single and batch) with stale token from
	// oldPrimary MUST be rejected with ErrInvalidLease — never double-dispatched!
	_, staleErr := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: it1.ItemIDHash,
		LeaseToken: it1.LeaseToken,
		LeaseTTLMS: 30_000,
		ClientID:   "vf-worker-1",
	})
	require.ErrorIs(t, staleErr, stqueue.ErrInvalidLease)

	staleBatch, err := c.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{
		Items: []stqueue.ConfirmLeaseReq{{
			ItemIDHash: it1.ItemIDHash,
			LeaseToken: it1.LeaseToken,
			LeaseTTLMS: 30_000,
			ClientID:   "vf-worker-1",
		}},
	})
	require.NoError(t, err)
	require.Len(t, staleBatch.Results, 1)
	require.ErrorIs(t, staleBatch.Results[0].Err, stqueue.ErrInvalidLease)

	// Worker 2 acks cleanly.
	require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: it2.ItemIDHash,
		LeaseToken: it2.LeaseToken,
		ClientID:   "vf-worker-2",
	}))
}

func TestQueueClaimWorkLimitRejectAndClientBackoff(t *testing.T) {
	t.Run("node_limit_rejects_direct_RPC_and_client_backs_off_until_slot_frees", func(t *testing.T) {
		tc := newQueueTCPClusterWithOpts(t, 3, 2, 2, func(cfg *NodeConfig) {
			cfg.ClaimWorkLimit = 2
		})
		ctx := context.Background()
		c := tc.client

		shardIDs := c.QueueShardIDs()
		require.Len(t, shardIDs, 2)
		sid0 := shardIDs[0]

		tbl := tc.coord.Table()
		sr0, ok := tbl.Shard(sid0)
		require.True(t, ok)
		primaryID := sr0.Primary
		pNode := tc.nodes[primaryID]
		require.NotNil(t, pNode)

		group0 := findQueueGroupForShard(t, tbl, sid0, 801)
		ptr0 := makeQueuePointerForGroup(group0, 1, 404)

		// Park 2 concurrent QueueClaimWork calls on empty shard sid0, saturating ClaimWorkLimit=2.
		// Using a bounded MaxWait ensures parkWG.Wait() returns only after both server
		// handlers have returned and released their ClaimWorkActive slots cleanly.
		var parkWG sync.WaitGroup
		for i := range 2 {
			parkWG.Add(1)
			go func(idx int) {
				defer parkWG.Done()
				_, _ = c.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
					ClientID:   "park-holder",
					MaxItems:   1,
					LeaseTTLMS: 2_000,
					MaxWait:    500 * time.Millisecond,
				})
			}(i)
		}

		queueTCPWaitUntil(t, 3*time.Second, "2 ClaimWork calls actively parked on primary", func() bool {
			return pNode.ClaimWorkActive() == 2
		})

		// 3rd direct RPC must immediately reject with statestore.ErrLimitExceeded
		// and increment node.ClaimWorkLimitRejected().
		directPayload, err := EncodeQueueClaimWorkReq(QueueClaimWorkReq{
			Header: ClientHeader{
				ShardID:      sid0,
				Epoch:        sr0.Epoch,
				TableVersion: tbl.Version,
			},
			Req: stqueue.ClaimWorkReq{
				OwnerID:    testBytes16(0x88),
				Seq:        1,
				ClientID:   "direct-3rd",
				MaxItems:   1,
				LeaseTTLMS: 2_000,
				MaxWait:    2 * time.Second,
				ShardID:    sid0,
			},
		})
		require.NoError(t, err)

		directStart := time.Now()
		respID, respBytes, err := tc.clientTr.CallBulk(ctx, tc.addrs[primaryID], MsgQueueClaimWork, directPayload)
		require.NoError(t, err)
		require.Equal(t, MsgQueueClaimWork, respID)
		require.Less(t, time.Since(directStart), 500*time.Millisecond, "over-limit ClaimWork must reject immediately")

		directResp, err := DecodeQueueClaimWorkResp(respBytes)
		require.NoError(t, err)
		require.ErrorIs(t, DecodeWireError(directResp.Err), statestore.ErrLimitExceeded)
		require.Equal(t, uint64(1), pNode.ClaimWorkLimitRejected())
		require.Equal(t, int64(2), pNode.ClaimWorkActive())

		// Now launch a 3rd Client.QueueClaimWork call: it must back off (50-200ms)
		// on ErrLimitExceeded and succeed once the 2 parked holders expire and work arrives.
		type cwRes struct {
			resp stqueue.ClaimWorkResp
			err  error
		}
		thirdCh := make(chan cwRes, 1)
		thirdStart := time.Now()
		go func() {
			resp, cwErr := c.QueueClaimWork(ctx, sid0, stqueue.ClaimWorkReq{
				ClientID:   "backoff-3rd",
				MaxItems:   1,
				LeaseTTLMS: 5_000,
				MaxWait:    4 * time.Second,
			})
			thirdCh <- cwRes{resp: resp, err: cwErr}
		}()

		// Confirm the 3rd client call hit the limit at least once and entered backoff.
		queueTCPWaitUntil(t, 2*time.Second, "3rd client ClaimWork rejected at least once", func() bool {
			return pNode.ClaimWorkLimitRejected() >= 2
		})

		// Wait until both parked holders finish naturally so their server-side slots are released.
		parkWG.Wait()

		enq, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr0,
			ItemID:  []byte("after-limit-backoff"),
			GroupID: testBytes16(0x89),
			AtMS:    tc.clk.NowMS() - 50,
			Payload: []byte("slot-freed"),
		})
		require.NoError(t, err)

		select {
		case res := <-thirdCh:
			require.NoError(t, res.err)
			require.Len(t, res.resp.Items, 1)
			require.Equal(t, enq.ItemIDHash, res.resp.Items[0].ItemIDHash)
			require.Equal(t, []byte("slot-freed"), res.resp.Items[0].Payload)
			require.GreaterOrEqual(t, time.Since(thirdStart), claimWorkLimitMinBackoff,
				"client must back off at least 50ms after ErrLimitExceeded")
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for 3rd Client.QueueClaimWork to succeed after backoff")
		}

		queueTCPWaitUntil(t, 2*time.Second, "ClaimWorkActive drains back to 0", func() bool {
			return pNode.ClaimWorkActive() == 0
		})
	})

	t.Run("client_backoff_and_local_frame_size_check", func(t *testing.T) {
		ctx := context.Background()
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
		sid := coord.Table().QueueShardIDs[0]

		mt := NewMemTransport(clk)
		var calls atomic.Int32
		var firstMaxWait, secondMaxWait atomic.Int64
		mt.Register("n1:9000", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			require.Equal(t, MsgQueueClaimWork, msgID)
			req, decErr := DecodeQueueClaimWorkReq(payload)
			require.NoError(t, decErr)
			n := calls.Add(1)
			if n == 1 {
				firstMaxWait.Store(req.Req.MaxWait.Milliseconds())
				b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{
					Err: EncodeWireError(statestore.ErrLimitExceeded),
				})
				return msgID, b, encErr
			}
			secondMaxWait.Store(req.Req.MaxWait.Milliseconds())
			b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{
				Resp: stqueue.ClaimWorkResp{
					Pointer: testQueuePointer(1),
					Items: []stqueue.ClaimedItem{
						{
							ItemID:     []byte("ok-after-limit"),
							ItemIDHash: stqueue.HashItemID([]byte("ok-after-limit")),
							LeaseToken: (uint64(sid) << 44) | 1,
						},
					},
				},
			})
			return msgID, b, encErr
		})

		c, err := NewClient(ClientConfig{
			Transport:    mt.Client("c1"),
			Coordinator:  coord,
			Clock:        clk,
			MaxRetries:   3,
			RetryBackoff: 10 * time.Millisecond,
		})
		require.NoError(t, err)

		start := time.Now()
		resp, err := c.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
			MaxWait:  2 * time.Second,
			MaxItems: 1,
		})
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.Equal(t, int32(2), calls.Load())
		require.GreaterOrEqual(t, elapsed, time.Millisecond)
		require.Less(t, elapsed, 2*time.Second)
		require.Greater(t, firstMaxWait.Load(), secondMaxWait.Load(),
			"recomputed MaxWait on retry must reflect elapsed backoff time")

		// Local payload size check (> tcp.MaxBulkFrameBytes) rejects locally without RPC.
		callsBefore := calls.Load()
		_, oversizeErr := c.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
			ClientID: strings.Repeat("X", tcp.MaxBulkFrameBytes+1),
			MaxItems: 1,
		})
		require.ErrorIs(t, oversizeErr, stqueue.ErrInvalidArg)
		require.Equal(t, callsBefore, calls.Load())
		require.False(t, errors.Is(oversizeErr, tcp.ErrFrameTooLarge))
	})
}

func TestQueueClaimWorkBlackholedPrimaryPerAttemptTimeout(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()

	// Spin up two real TCP listeners:
	// - blackholeTr ("n1") receives MsgQueueClaimWork and NEVER replies (simulating a silent/blackholed primary).
	// - liveTr ("n2") is the new primary that immediately serves the retried claim with the SAME (OwnerID, Seq).
	blackholeUnblock := make(chan struct{})

	var (
		blackholeSeen  atomic.Bool
		blackholeOwner [16]byte
		blackholeSeq   atomic.Uint64
		liveOwner      [16]byte
		liveSeq        atomic.Uint64
		liveCalls      atomic.Int32
		mu             sync.Mutex
	)

	blackholeTr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
	t.Cleanup(func() {
		// Unblock stalled blackhole handlers BEFORE closing blackholeTr (LIFO cleanup).
		close(blackholeUnblock)
		_ = blackholeTr.Close()
	})
	liveTr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
	t.Cleanup(func() { _ = liveTr.Close() })

	var coord *MemCoordinator
	var sid uint32
	blackholeHitCh := make(chan struct{}, 1)

	bhAddr, err := blackholeTr.Listen("127.0.0.1:0", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == MsgQueueClaimWork {
			if req, decErr := DecodeQueueClaimWorkReq(payload); decErr == nil {
				mu.Lock()
				blackholeOwner = req.Req.OwnerID
				mu.Unlock()
				blackholeSeq.Store(req.Req.Seq)
			}
			blackholeSeen.Store(true)
			select {
			case blackholeHitCh <- struct{}{}:
			default:
			}
			<-blackholeUnblock
			return msgID, nil, context.Canceled
		}
		return msgID, nil, ErrPeerUnavailable
	})
	require.NoError(t, err)

	liveAddr, err := liveTr.Listen("127.0.0.1:0", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == MsgQueueClaimWork {
			req, decErr := DecodeQueueClaimWorkReq(payload)
			if decErr != nil {
				return msgID, nil, decErr
			}
			mu.Lock()
			liveOwner = req.Req.OwnerID
			mu.Unlock()
			liveSeq.Store(req.Req.Seq)
			liveCalls.Add(1)
			b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{
				Resp: stqueue.ClaimWorkResp{
					Pointer: testQueuePointer(9),
					Items: []stqueue.ClaimedItem{
						{
							ItemID:     []byte("redirected-after-blackhole"),
							ItemIDHash: stqueue.HashItemID([]byte("redirected-after-blackhole")),
							LeaseToken: (uint64(sid) << 44) | 42,
						},
					},
				},
			})
			return msgID, b, encErr
		}
		return msgID, nil, ErrPeerUnavailable
	})
	require.NoError(t, err)

	coord = NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n2",
		LeaderAddr: liveAddr,
	})
	t.Cleanup(func() { _ = coord.Close() })

	initTbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: bhAddr, AZ: "az-a", BootID: "n1-1", Voter: true},
			{ID: "n2", Addr: liveAddr, AZ: "az-b", BootID: "n2-1", Voter: true},
		},
		RF:             2,
		NumQueueShards: 1,
	})
	require.NoError(t, err)
	sid = initTbl.QueueShardIDs[0]
	sr, ok := initTbl.Shard(sid)
	require.True(t, ok)
	// Ensure n1 (the blackholed peer) starts as primary.
	if sr.Primary != "n1" {
		_, err = coord.Propose(ctx, Command{
			Type:          CmdElectPrimary,
			ShardID:       sid,
			ExpectedEpoch: sr.Epoch,
			NodeID:        "n1",
			Force:         true,
		})
		require.NoError(t, err)
	}

	// Once n1 receives the blackholed ClaimWork request, elect n2 as the new primary.
	go func() {
		<-blackholeHitCh
		cur, exists := coord.Table().Shard(sid)
		if !exists {
			return
		}
		_, _ = coord.Propose(context.Background(), Command{
			Type:          CmdElectPrimary,
			ShardID:       sid,
			ExpectedEpoch: cur.Epoch,
			NodeID:        "n2",
			Force:         true,
		})
	}()

	clientTr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
	t.Cleanup(func() { _ = clientTr.Close() })
	c, err := NewClient(ClientConfig{
		Transport:    clientTr,
		Coordinator:  coord,
		Clock:        clk,
		MaxRetries:   5,
		RetryBackoff: 10 * time.Millisecond,
	})
	require.NoError(t, err)

	ownerID := testBytes16(0x55)
	const wantSeq uint64 = 77

	start := time.Now()
	// Deliberately pass context.Background() (no caller deadline!) to prove
	// QueueClaimWork's per-attempt timeout (~250ms + headroom) prevents a 30s
	// TCP read hang and promptly redirects to n2 with the SAME (OwnerID, Seq).
	resp, err := c.QueueClaimWork(context.Background(), sid, stqueue.ClaimWorkReq{
		OwnerID:    ownerID,
		Seq:        wantSeq,
		ClientID:   "blackhole-worker",
		MaxItems:   1,
		LeaseTTLMS: 2_000,
		MaxWait:    250 * time.Millisecond,
	})
	elapsed := time.Since(start)

	require.NoError(t, err)
	require.True(t, blackholeSeen.Load(), "attempt 0 must hit blackholed primary n1")
	require.Equal(t, int32(1), liveCalls.Load(), "attempt 1 must redirect to new primary n2")
	require.GreaterOrEqual(t, elapsed, 250*time.Millisecond)
	require.Less(t, elapsed, 3*time.Second, "blackholed primary must time out promptly well under 3s (got %v)", elapsed)
	require.Len(t, resp.Items, 1)
	require.Equal(t, []byte("redirected-after-blackhole"), resp.Items[0].ItemID)

	mu.Lock()
	require.Equal(t, ownerID, blackholeOwner)
	require.Equal(t, ownerID, liveOwner, "redirected ClaimWork must preserve OwnerID")
	mu.Unlock()
	require.Equal(t, wantSeq, blackholeSeq.Load())
	require.Equal(t, wantSeq, liveSeq.Load(), "redirected ClaimWork must preserve Seq")
}

func TestQueueClientNonIdempotentPostSendWrapsOutcomeUnknown(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()

	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1:9000",
	})
	t.Cleanup(func() { _ = coord.Close() })

	initTbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-1", Voter: true},
		},
		RF:             1,
		NumQueueShards: 1,
	})
	require.NoError(t, err)
	sid := initTbl.QueueShardIDs[0]
	g0 := findQueueGroupForShard(t, initTbl, sid, 42)
	ptr0 := makeQueuePointerForGroup(g0, 1, 1)

	t.Run("post_send_eof_wraps_ErrMutationOutcomeUnknown_and_does_not_retry", func(t *testing.T) {
		var calls atomic.Int32
		tr := &funcRPCTransport{
			call: func(_ context.Context, _ string, msgID uint8, _ []byte) (uint8, []byte, error) {
				if msgID == MsgQueueEnqueue || msgID == MsgQueueCancelPointer || msgID == MsgQueueParkBucket {
					calls.Add(1)
					return 0, nil, io.ErrUnexpectedEOF
				}
				return 0, nil, ErrPeerUnavailable
			},
		}
		c, err := NewClient(ClientConfig{
			Transport:    tr,
			Coordinator:  coord,
			Clock:        clk,
			MaxRetries:   5,
			RetryBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)

		_, enqErr := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr0,
			ItemID:  []byte("post-send-eof"),
			GroupID: testBytes16(0x11),
			AtMS:    clk.NowMS(),
		})
		require.ErrorIs(t, enqErr, engine.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, enqErr, stqueue.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, enqErr, io.ErrUnexpectedEOF)
		require.Equal(t, int32(1), calls.Load(), "non-idempotent Enqueue must never retry post-send EOF")

		// CancelPointer and ParkBucket are also non-idempotent.
		calls.Store(0)
		cpErr := c.QueueCancelPointer(ctx, ptr0)
		require.ErrorIs(t, cpErr, engine.ErrMutationOutcomeUnknown)
		require.Equal(t, int32(1), calls.Load(), "CancelPointer must not retry post-send EOF")

		calls.Store(0)
		pbErr := c.QueueParkBucket(ctx, stqueue.ParkBucketReq{Pointer: ptr0, TTLMS: 1000})
		require.ErrorIs(t, pbErr, engine.ErrMutationOutcomeUnknown)
		require.Equal(t, int32(1), calls.Load(), "ParkBucket must not retry post-send EOF")
	})

	t.Run("post_send_deadline_exceeded_wraps_ErrMutationOutcomeUnknown_preserving_DeadlineExceeded", func(t *testing.T) {
		var calls atomic.Int32
		tr := &funcRPCTransport{
			call: func(callCtx context.Context, _ string, msgID uint8, _ []byte) (uint8, []byte, error) {
				if msgID == MsgQueueEnqueue {
					calls.Add(1)
					<-callCtx.Done()
					return 0, nil, callCtx.Err()
				}
				return 0, nil, ErrPeerUnavailable
			},
		}
		c, err := NewClient(ClientConfig{
			Transport:    tr,
			Coordinator:  coord,
			Clock:        clk,
			MaxRetries:   5,
			RetryBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)

		dlCtx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer cancel()
		_, enqErr := c.QueueEnqueue(dlCtx, stqueue.EnqueueReq{
			Pointer: ptr0,
			ItemID:  []byte("post-send-deadline"),
			GroupID: testBytes16(0x12),
			AtMS:    clk.NowMS(),
		})
		require.ErrorIs(t, enqErr, engine.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, enqErr, stqueue.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, enqErr, context.DeadlineExceeded)
		require.Equal(t, int32(1), calls.Load())
	})

	t.Run("bad_lease_token_does_not_thrash_coordinator", func(t *testing.T) {
		var getTableCalls atomic.Int32
		tr := &funcRPCTransport{
			call: func(_ context.Context, _ string, msgID uint8, _ []byte) (uint8, []byte, error) {
				if msgID == MsgGetTableReq {
					getTableCalls.Add(1)
					b, encErr := EncodeGetTableResp(initTbl, "n1:9000", nil)
					return MsgGetTableResp, b, encErr
				}
				return 0, nil, ErrPeerUnavailable
			},
		}
		c, err := NewClient(ClientConfig{
			Transport:    tr,
			Seeds:        []string{"n1:9000"},
			Clock:        clk,
			MaxRetries:   5,
			RetryBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)

		badToken := (uint64(99999) << 44) | 1
		for range 10 {
			ackErr := c.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash: stqueue.HashItemID([]byte("bad-tok")),
				LeaseToken: badToken,
			})
			require.ErrorIs(t, ackErr, ErrShardNotFound)
		}
		require.Equal(t, int32(1), getTableCalls.Load(), "bad lease tokens must refresh routing table at most once")
	})

	t.Run("extend_lease_is_idempotent_and_retries_across_failover", func(t *testing.T) {
		foCoord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:      clk,
			LeaderID:   "n2",
			LeaderAddr: "n2:9000",
		})
		t.Cleanup(func() { _ = foCoord.Close() })
		foTbl, err := foCoord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-1", Voter: true},
				{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-1", Voter: true},
			},
			RF:             2,
			NumQueueShards: 1,
		})
		require.NoError(t, err)
		foSID := foTbl.QueueShardIDs[0]
		foSR, ok := foTbl.Shard(foSID)
		require.True(t, ok)
		if foSR.Primary != "n1" {
			foTbl, err = foCoord.Propose(ctx, Command{
				Type:          CmdElectPrimary,
				ShardID:       foSID,
				ExpectedEpoch: foSR.Epoch,
				NodeID:        "n1",
				Force:         true,
			})
			require.NoError(t, err)
			foSR, _ = foTbl.Shard(foSID)
		}

		var n1Calls, n2Calls atomic.Int32
		const wantExp int64 = 1766000099999
		tr := &funcRPCTransport{
			call: func(_ context.Context, addr string, msgID uint8, _ []byte) (uint8, []byte, error) {
				if msgID != MsgQueueExtendLease {
					return 0, nil, ErrPeerUnavailable
				}
				if addr == "n1:9000" {
					n1Calls.Add(1)
					// Fail over to n2 and simulate post-send EOF on old primary n1.
					cur, exists := foCoord.Table().Shard(foSID)
					if exists && cur.Primary == "n1" {
						_, _ = foCoord.Propose(context.Background(), Command{
							Type:          CmdElectPrimary,
							ShardID:       foSID,
							ExpectedEpoch: cur.Epoch,
							NodeID:        "n2",
							Force:         true,
						})
					}
					return 0, nil, io.ErrUnexpectedEOF
				}
				if addr == "n2:9000" {
					n2Calls.Add(1)
					b, encErr := EncodeQueueExtendLeaseResp(QueueExtendLeaseResp{
						LeaseExpiresAtMS: wantExp,
					})
					return msgID, b, encErr
				}
				return 0, nil, ErrPeerUnavailable
			},
		}
		c, err := NewClient(ClientConfig{
			Transport:    tr,
			Coordinator:  foCoord,
			Clock:        clk,
			MaxRetries:   5,
			RetryBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)

		gotExp, extErr := c.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
			ItemIDHash:    stqueue.HashItemID([]byte("extend-fo-item")),
			LeaseToken:    (uint64(foSID) << 44) | 7,
			NewLeaseTTLMS: 30_000,
			ClientID:      "worker-fo",
		})
		require.NoError(t, extErr, "idempotent ExtendLease must retry across failover and succeed on new primary")
		require.Equal(t, wantExp, gotExp)
		require.Equal(t, int32(1), n1Calls.Load())
		require.Equal(t, int32(1), n2Calls.Load())
	})

	t.Run("post_send_fatal_transport_errors_wrap_ErrMutationOutcomeUnknown", func(t *testing.T) {
		fatalCases := []struct {
			name string
			err  error
		}{
			{name: "tcp_ErrClosed", err: tcp.ErrClosed},
			{name: "tcp_ErrFrameTooLarge", err: tcp.ErrFrameTooLarge},
			{name: "tcp_RemoteError", err: &tcp.RemoteError{Message: "handler panicked post-commit"}},
		}
		for _, fc := range fatalCases {
			t.Run(fc.name, func(t *testing.T) {
				var calls atomic.Int32
				tr := &funcRPCTransport{
					call: func(_ context.Context, _ string, msgID uint8, _ []byte) (uint8, []byte, error) {
						if msgID == MsgQueueEnqueue {
							calls.Add(1)
							return 0, nil, fc.err
						}
						return 0, nil, ErrPeerUnavailable
					},
				}
				c, err := NewClient(ClientConfig{
					Transport:    tr,
					Coordinator:  coord,
					Clock:        clk,
					MaxRetries:   5,
					RetryBackoff: 5 * time.Millisecond,
				})
				require.NoError(t, err)

				_, enqErr := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
					Pointer: ptr0,
					ItemID:  []byte("post-send-fatal-" + fc.name),
					GroupID: testBytes16(0x23),
					AtMS:    clk.NowMS(),
				})
				require.ErrorIs(t, enqErr, engine.ErrMutationOutcomeUnknown)
				require.ErrorIs(t, enqErr, stqueue.ErrMutationOutcomeUnknown)
				if rem, ok := fc.err.(*tcp.RemoteError); ok {
					var gotRem *tcp.RemoteError
					require.ErrorAs(t, enqErr, &gotRem)
					require.Equal(t, rem.Message, gotRem.Message)
				} else {
					require.ErrorIs(t, enqErr, fc.err)
				}
				require.Equal(t, int32(1), calls.Load(), "non-idempotent write must not retry post-send %s", fc.name)
			})
		}

		// Also verify ctx cancellation concurrent with post-send tcp.ErrClosed wraps
		// ErrMutationOutcomeUnknown while preserving both ctx.Err() and tcp.ErrClosed.
		var cancelCalls atomic.Int32
		cancCtx, cancelFn := context.WithCancel(ctx)
		tr := &funcRPCTransport{
			call: func(_ context.Context, _ string, msgID uint8, _ []byte) (uint8, []byte, error) {
				if msgID == MsgQueueEnqueue {
					cancelCalls.Add(1)
					cancelFn()
					return 0, nil, tcp.ErrClosed
				}
				return 0, nil, ErrPeerUnavailable
			},
		}
		c, err := NewClient(ClientConfig{
			Transport:    tr,
			Coordinator:  coord,
			Clock:        clk,
			MaxRetries:   5,
			RetryBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)
		_, enqErr := c.QueueEnqueue(cancCtx, stqueue.EnqueueReq{
			Pointer: ptr0,
			ItemID:  []byte("post-send-cancel-closed"),
			GroupID: testBytes16(0x24),
			AtMS:    clk.NowMS(),
		})
		require.ErrorIs(t, enqErr, engine.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, enqErr, stqueue.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, enqErr, context.Canceled)
		require.ErrorIs(t, enqErr, tcp.ErrClosed)
		require.Equal(t, int32(1), cancelCalls.Load())
	})

	t.Run("confirm_lease_is_idempotent_and_retries_across_failover_with_default_budget", func(t *testing.T) {
		foCoord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:      clk,
			LeaderID:   "n2",
			LeaderAddr: "n2:9000",
		})
		t.Cleanup(func() { _ = foCoord.Close() })
		foTbl, err := foCoord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-1", Voter: true},
				{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-1", Voter: true},
			},
			RF:             2,
			NumQueueShards: 1,
		})
		require.NoError(t, err)
		foSID := foTbl.QueueShardIDs[0]
		foSR, ok := foTbl.Shard(foSID)
		require.True(t, ok)
		if foSR.Primary != "n1" {
			foTbl, err = foCoord.Propose(ctx, Command{
				Type:          CmdElectPrimary,
				ShardID:       foSID,
				ExpectedEpoch: foSR.Epoch,
				NodeID:        "n1",
				Force:         true,
			})
			require.NoError(t, err)
		}

		// Simulate a realistic primary outage lasting 7 attempts (which would have
		// exhausted the old defaultClientMaxRetries=5!) before n2 is elected.
		var attempts atomic.Int32
		const wantExp int64 = 1766000188888
		tr := &funcRPCTransport{
			call: func(_ context.Context, addr string, msgID uint8, _ []byte) (uint8, []byte, error) {
				if msgID != MsgQueueConfirmLease {
					return 0, nil, ErrPeerUnavailable
				}
				n := attempts.Add(1)
				if n == 1 {
					// First attempt hits post-send EOF on old primary n1.
					return 0, nil, io.ErrUnexpectedEOF
				}
				if n < 8 {
					// Next 6 attempts see transient failover outage before n2 takes over.
					if n == 7 {
						cur, exists := foCoord.Table().Shard(foSID)
						if exists && cur.Primary == "n1" {
							_, _ = foCoord.Propose(context.Background(), Command{
								Type:          CmdElectPrimary,
								ShardID:       foSID,
								ExpectedEpoch: cur.Epoch,
								NodeID:        "n2",
								Force:         true,
							})
						}
					}
					return 0, nil, ErrPeerUnavailable
				}
				if addr == "n2:9000" {
					b, encErr := EncodeQueueConfirmLeaseResp(QueueConfirmLeaseResp{
						LeaseExpiresAtMS: wantExp,
					})
					return msgID, b, encErr
				}
				return 0, nil, ErrPeerUnavailable
			},
		}
		// Leave MaxRetries unset (0) to verify defaultClientMaxRetries covers
		// realistic 1-2s primary failovers.
		c, err := NewClient(ClientConfig{
			Transport:    tr,
			Coordinator:  foCoord,
			Clock:        clk,
			RetryBackoff: 2 * time.Millisecond,
		})
		require.NoError(t, err)
		require.GreaterOrEqual(t, c.maxRetries, 12, "defaultClientMaxRetries must cover primary failover")

		gotExp, confErr := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: stqueue.HashItemID([]byte("confirm-fo-item")),
			LeaseToken: (uint64(foSID) << 44) | 9,
			LeaseTTLMS: 30_000,
			ClientID:   "worker-fo",
		})
		require.NoError(t, confErr, "idempotent ConfirmLease must retry across failover and succeed on new primary")
		require.Equal(t, wantExp, gotExp)
		require.Equal(t, int32(8), attempts.Load())
	})
}

func TestQueueClaimWorkResponseByteCap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	tc := newRestartableQueueTCPClusterWithOpts(t, 1, 1, 1, func(_ string, cfg *NodeConfig) {
		cfg.QueueOverlayBytes = 64 << 20
		cfg.NodeQueueArenaBudgetBytes = 64 << 20
	})

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 1)
	sid := tbl.QueueShardIDs[0]
	ptr := findQueuePointersForShard(t, tbl, sid, 1)[0]
	nowMS := tc.clk.NowMS()

	// Enqueue 15 items of 2.5 MiB each (37.5 MiB total > 32 MiB MaxQueueBulkResponseBytes).
	const (
		totalItems  = 15
		payloadSize = (2 << 20) + (512 << 10)
	)
	for i := range totalItems {
		payload := bytes.Repeat([]byte{byte('A' + i)}, payloadSize)
		_, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("large-cw-%02d", i)),
			GroupID: testBytes16(byte(0x40 + i)),
			AtMS:    nowMS - 1000 + int64(i),
			Payload: payload,
		})
		require.NoError(t, err, "enqueue large item %d", i)
	}

	// ClaimWork with MaxItems=100 over real TCP must cap each response strictly
	// below MaxQueueBulkResponseBytes (32 MiB) and tcp.MaxBulkFrameBytes (40 MiB),
	// never returning tcp.ErrFrameTooLarge, while draining all items across batches.
	claimedIDs := make(map[string]bool, totalItems)
	ownerID := testBytes16(0x99)
	batches := 0
	for len(claimedIDs) < totalItems {
		resp, err := tc.client.QueueClaimWork(ctx, sid, stqueue.ClaimWorkReq{
			OwnerID:    ownerID,
			Seq:        uint64(batches + 1),
			ClientID:   "large-batch-worker",
			MaxItems:   100,
			LeaseTTLMS: 30_000,
			MaxWait:    2 * time.Second,
		})
		require.NoError(t, err, "ClaimWork batch %d must succeed without ErrFrameTooLarge", batches)
		require.NotEmpty(t, resp.Items)
		require.Less(t, len(resp.Items), totalItems, "25 MiB of items must be split across multiple bounded batches")

		encoded, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{Resp: resp})
		require.NoError(t, encErr)
		require.LessOrEqual(t, len(encoded), MaxQueueBulkResponseBytes,
			"ClaimWork wire response must stay <= MaxQueueBulkResponseBytes (32 MiB)")
		require.Less(t, len(encoded), tcp.MaxBulkFrameBytes,
			"ClaimWork wire response must stay strictly below tcp.MaxBulkFrameBytes (40 MiB)")

		for _, it := range resp.Items {
			id := string(it.ItemID)
			require.False(t, claimedIDs[id], "duplicate claim %s", id)
			require.Len(t, it.Payload, payloadSize)
			claimedIDs[id] = true
			_, confErr := tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				LeaseTTLMS: 30_000,
				ClientID:   "large-batch-worker",
			})
			require.NoError(t, confErr)
			require.NoError(t, tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				ClientID:   "large-batch-worker",
			}))
		}
		batches++
	}
	require.GreaterOrEqual(t, batches, 2, "25 MiB payload set must span at least 2 ClaimWork responses")

	// Also verify boundClaimResponse + claimResponseTooLarge:
	// when queueBulkResponseMaxBytesOverride is lowered to 1024 with two 4 KiB
	// items, boundClaimResponse limits ClaimWork to 1 item so the single item
	// still makes forward progress (<= tcp.MaxBulkFrameBytes), while
	// claimResponseTooLarge rejects multi-item responses over the cap or any
	// single item exceeding tcp.MaxBulkFrameBytes.
	for i := range 2 {
		_, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "defensive-cap-item-%d", i),
			GroupID: testBytes16(byte(0xEE + i)),
			AtMS:    nowMS - 1000 + int64(i),
			Payload: bytes.Repeat([]byte("X"), 4096),
		})
		require.NoError(t, err)
	}

	queueBulkResponseMaxBytesOverride.Store(1024)
	t.Cleanup(func() { queueBulkResponseMaxBytesOverride.Store(0) })

	sr, ok := tc.coord.Table().Shard(sid)
	require.True(t, ok)
	reqBytes, err := EncodeQueueClaimWorkReq(QueueClaimWorkReq{
		Header: ClientHeader{ShardID: sid, Epoch: sr.Epoch, TableVersion: tc.coord.Table().Version},
		Req: stqueue.ClaimWorkReq{
			ShardID:    sid,
			OwnerID:    testBytes16(0x9A),
			Seq:        1,
			ClientID:   "defensive-cap-worker",
			MaxItems:   2,
			LeaseTTLMS: 2000,
			MaxWait:    0,
		},
	})
	require.NoError(t, err)
	_, rawResp, rpcErr := tc.nodes[sr.Primary].HandleRPC(ctx, MsgQueueClaimWork, reqBytes)
	require.NoError(t, rpcErr)
	parsed, decErr := DecodeQueueClaimWorkResp(rawResp)
	require.NoError(t, decErr)
	require.Equal(t, WireErrNone, parsed.Err.Code)
	require.Len(t, parsed.Resp.Items, 1, "boundClaimResponse must split to 1 item when 2 items exceed bulk cap")
	require.True(t, claimResponseTooLarge(2048, 2), "multi-item response above cap must trigger defensive guard")
	require.True(t, claimResponseTooLarge(tcp.MaxBulkFrameBytes+1, 1), "single-item response above tcp.MaxBulkFrameBytes must trigger defensive guard")
	require.False(t, claimResponseTooLarge(4455, 1), "single item below tcp.MaxBulkFrameBytes must make forward progress")
}

type funcRPCTransport struct {
	call     func(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error)
	callBulk func(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error)
}

func (f *funcRPCTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if f.call != nil {
		return f.call(ctx, addr, msgID, payload)
	}
	return 0, nil, ErrPeerUnavailable
}

func (f *funcRPCTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if f.callBulk != nil {
		return f.callBulk(ctx, addr, msgID, payload)
	}
	if f.call != nil {
		return f.call(ctx, addr, msgID, payload)
	}
	return 0, nil, ErrPeerUnavailable
}
