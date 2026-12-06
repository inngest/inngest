package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
	"github.com/inngest/inngest/pkg/statestore/sys"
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
	seenNonces       []stqueue.ClaimWorkNonceKey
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
	t.seenNonces = append(t.seenNonces, stqueue.ClaimWorkNonceKey{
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

	// Verify Fence() clears the shard's ClaimWorkReplayCache so a demoted replica
	// never serves stale replay entries.
	sr0, ok := tc.coord.Table().Shard(sid0)
	require.True(t, ok)
	pShard := tc.nodes[sr0.Primary].QueueShard(sid0)
	require.NotNil(t, pShard)
	require.GreaterOrEqual(t, pShard.ClaimWorkReplay().Len(), 1)
	_, _, _, err = pShard.Fence()
	require.NoError(t, err)
	require.Equal(t, 0, pShard.ClaimWorkReplay().Len())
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

	// 1. ClaimWork with short provisional TTL (even if caller passes Provisional=false,
	// wire/client forces Provisional=true per D5) and do NOT confirm.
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
		pQ := tc.nodes[oldPrimary].QueueShard(sid0)
		fQ := tc.nodes[survivingFollower].QueueShard(sid0)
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
		require.GreaterOrEqual(t, elapsed, claimWorkLimitMinBackoff)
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
