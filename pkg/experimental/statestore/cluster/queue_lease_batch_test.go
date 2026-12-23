package cluster

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestQueueLeaseBatch_DirectPrimaryFollowerRedirectAndReplication(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 2, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	tbl := tc.coord.Table()

	sid0 := shardIDs[0]
	sr0, ok := tbl.Shard(sid0)
	require.True(t, ok)
	require.NotEmpty(t, sr0.Primary)
	var followerID string
	for _, m := range sr0.InSync {
		if m != sr0.Primary {
			followerID = m
			break
		}
	}
	require.NotEmpty(t, followerID)

	g0 := findQueueGroupForShard(t, tbl, sid0, 41)
	ptr0 := makeQueuePointerForGroup(g0, 1, 10)
	nowMS := tc.clk.NowMS()

	const n = 8
	for i := 0; i < n; i++ {
		var gid [16]byte
		gid[15] = byte(i + 1)
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr0,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("batch-rpc-item-%02d", i)),
			AtMS:    nowMS - int64(n-i),
			Payload: []byte("payload"),
		})
		require.NoError(t, err)
	}

	cl, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptr0,
		MaxItems:    n,
		LeaseTTLMS:  5_000,
		Provisional: true,
		OwnerID:     testBytes16(0xA1),
		ClientID:    "w1",
	})
	require.NoError(t, err)
	require.Len(t, cl.Items, n)

	// 1. Direct RPC to follower must reject with NotPrimaryError carrying LeaderHint.
	confirmReqs := make([]stqueue.ConfirmLeaseReq, n)
	for i, it := range cl.Items {
		confirmReqs[i] = stqueue.ConfirmLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			LeaseTTLMS: 20_000,
			ClientID:   "w1",
		}
	}
	rawReq, err := EncodeQueueConfirmLeaseBatchReq(QueueConfirmLeaseBatchReq{
		Header: ClientHeader{ShardID: sid0, TableVersion: tbl.Version},
		Req:    stqueue.ConfirmLeaseBatchReq{Items: confirmReqs},
	})
	require.NoError(t, err)

	respID, respBytes, err := tc.nodes[followerID].HandleRPC(ctx, MsgQueueConfirmLeaseBatch, rawReq)
	require.NoError(t, err)
	require.Equal(t, MsgQueueConfirmLeaseBatch, respID)
	folResp, err := DecodeQueueConfirmLeaseBatchResp(respBytes)
	require.NoError(t, err)
	var npErr *NotPrimaryError
	require.ErrorAs(t, DecodeWireError(folResp.Err), &npErr, "follower must return NotPrimaryError")
	require.Equal(t, sr0.Primary, npErr.PrimaryNode)

	// 2. Client call succeeds via primary in 1 WAL record (LSN += 1) and replicates to follower!
	primaryQG := tc.nodes[sr0.Primary].QueueGroup(sid0)
	followerQG := tc.nodes[followerID].QueueGroup(sid0)
	lsnBeforeConfirm := primaryQG.AppliedLSN()

	cResp, err := c.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{Items: confirmReqs})
	require.NoError(t, err)
	require.Len(t, cResp.Results, n)
	for i, r := range cResp.Results {
		require.NoError(t, r.Err, "confirm[%d]", i)
		require.Greater(t, r.LeaseExpiresAtMS, nowMS)
	}
	require.Equal(t, lsnBeforeConfirm+1, primaryQG.AppliedLSN(), "ConfirmLeaseBatch must write exactly 1 WAL record")

	// Wait for follower replication to apply the batch confirm LSN.
	confirmLSN := primaryQG.AppliedLSN()
	require.Eventually(t, func() bool {
		return followerQG.AppliedLSN() >= confirmLSN
	}, 5*time.Second, 10*time.Millisecond, "follower must replicate ConfirmLeaseBatch WAL record")
	for i, it := range cl.Items {
		st, gErr := queueGroupGetTestItem(ctx, t, tbl, followerQG, g0, it.ItemIDHash)
		require.NoError(t, gErr)
		require.False(t, st.Provisional, "follower item[%d] must be confirmed", i)
		require.Equal(t, cResp.Results[i].LeaseExpiresAtMS, st.LeaseExpiresAtMS)
	}

	// 3. Direct AckLeaseBatch RPC to follower returns NotPrimaryError; client acks all n in 1 WAL record.
	ackReqs := make([]stqueue.AckLeaseReq, n)
	for i, it := range cl.Items {
		ackReqs[i] = stqueue.AckLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			ClientID:   "w1",
		}
	}
	rawAckReq, err := EncodeQueueAckLeaseBatchReq(QueueAckLeaseBatchReq{
		Header: ClientHeader{ShardID: sid0, TableVersion: tbl.Version},
		Req:    stqueue.AckLeaseBatchReq{Items: ackReqs},
	})
	require.NoError(t, err)
	respID, respBytes, err = tc.nodes[followerID].HandleRPC(ctx, MsgQueueAckLeaseBatch, rawAckReq)
	require.NoError(t, err)
	require.Equal(t, MsgQueueAckLeaseBatch, respID)
	folAckResp, err := DecodeQueueAckLeaseBatchResp(respBytes)
	require.NoError(t, err)
	require.ErrorAs(t, DecodeWireError(folAckResp.Err), &npErr, "follower must reject AckLeaseBatch with NotPrimaryError")

	lsnBeforeAck := primaryQG.AppliedLSN()
	aResp, err := c.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{Items: ackReqs})
	require.NoError(t, err)
	require.Len(t, aResp.Results, n)
	for i, r := range aResp.Results {
		require.NoError(t, r.Err, "ack[%d]", i)
	}
	require.Equal(t, lsnBeforeAck+1, primaryQG.AppliedLSN(), "AckLeaseBatch must write exactly 1 WAL record")

	ackLSN := primaryQG.AppliedLSN()
	require.Eventually(t, func() bool {
		return followerQG.AppliedLSN() >= ackLSN
	}, 5*time.Second, 10*time.Millisecond, "follower must replicate AckLeaseBatch WAL record")
	for _, it := range cl.Items {
		_, gErr := queueGroupGetTestItem(ctx, t, tbl, followerQG, g0, it.ItemIDHash)
		require.ErrorIs(t, gErr, stqueue.ErrNotFound)
	}
}

func TestQueueLeaseBatch_MultiShardGroupingOrderAndPartialFailures(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 3, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 3)
	tbl := tc.coord.Table()
	nowMS := tc.clk.NowMS()

	// Enqueue and provisionally claim 2 items on each of the 3 shards.
	type claimedRef struct {
		shardID uint32
		item    stqueue.ClaimedItem
	}
	var perShard [3][]claimedRef
	for sIdx, sid := range shardIDs {
		g := findQueueGroupForShard(t, tbl, sid, uint64(200+sIdx))
		ptr := makeQueuePointerForGroup(g, 1, uint64(10+sIdx))
		for j := 0; j < 2; j++ {
			var gid [16]byte
			gid[14] = byte(sIdx + 1)
			gid[15] = byte(j + 1)
			_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("ms-s%d-i%d", sIdx, j)),
				AtMS:    nowMS - 10 + int64(j),
				Payload: []byte("p"),
			})
			require.NoError(t, err)
		}
		cl, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    2,
			LeaseTTLMS:  5_000,
			Provisional: true,
			OwnerID:     testBytes16(0xB1),
			ClientID:    "w-multi",
		})
		require.NoError(t, err)
		require.Len(t, cl.Items, 2)
		for _, it := range cl.Items {
			perShard[sIdx] = append(perShard[sIdx], claimedRef{shardID: sid, item: it})
		}
	}

	// Interleave items across all 3 shards plus local/remote failure entries to verify
	// shard grouping, exact input-order preservation, and partial failure handling.
	bogusShardTok := (uint64(99999) << 44) | 1
	confirmBatch := []stqueue.ConfirmLeaseReq{
		// 0: shard 2 item 0 (valid, TTL 21s)
		{ItemIDHash: perShard[2][0].item.ItemIDHash, LeaseToken: perShard[2][0].item.LeaseToken, LeaseTTLMS: 21_000, ClientID: "w-multi"},
		// 1: shard 0 item 0 (valid, TTL 22s)
		{ItemIDHash: perShard[0][0].item.ItemIDHash, LeaseToken: perShard[0][0].item.LeaseToken, LeaseTTLMS: 22_000, ClientID: "w-multi"},
		// 2: zero lease token (local ErrInvalidArg)
		{ItemIDHash: stqueue.HashItemID([]byte("zero-tok")), LeaseToken: 0, LeaseTTLMS: 10_000},
		// 3: shard 1 item 0 (wrong lease token -> remote ErrInvalidLease)
		{ItemIDHash: perShard[1][0].item.ItemIDHash, LeaseToken: perShard[1][0].item.LeaseToken + 77, LeaseTTLMS: 10_000, ClientID: "w-multi"},
		// 4: unknown shard in token (local ErrShardNotFound)
		{ItemIDHash: stqueue.HashItemID([]byte("unknown-shard")), LeaseToken: bogusShardTok, LeaseTTLMS: 10_000},
		// 5: shard 1 item 1 (valid, TTL 23s)
		{ItemIDHash: perShard[1][1].item.ItemIDHash, LeaseToken: perShard[1][1].item.LeaseToken, LeaseTTLMS: 23_000, ClientID: "w-multi"},
		// 6: shard 0 item 1 (valid, TTL 24s)
		{ItemIDHash: perShard[0][1].item.ItemIDHash, LeaseToken: perShard[0][1].item.LeaseToken, LeaseTTLMS: 24_000, ClientID: "w-multi"},
		// 7: shard 2 item 1 (valid, TTL 25s)
		{ItemIDHash: perShard[2][1].item.ItemIDHash, LeaseToken: perShard[2][1].item.LeaseToken, LeaseTTLMS: 25_000, ClientID: "w-multi"},
	}

	cResp, err := c.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{Items: confirmBatch})
	require.NoError(t, err)
	require.Len(t, cResp.Results, len(confirmBatch))

	require.NoError(t, cResp.Results[0].Err)
	require.NoError(t, cResp.Results[1].Err)
	require.ErrorIs(t, cResp.Results[2].Err, stqueue.ErrInvalidArg)
	require.ErrorIs(t, cResp.Results[3].Err, stqueue.ErrInvalidLease)
	require.ErrorIs(t, cResp.Results[4].Err, ErrShardNotFound)
	require.NoError(t, cResp.Results[5].Err)
	require.NoError(t, cResp.Results[6].Err)
	require.NoError(t, cResp.Results[7].Err)

	// Verify distinct TTLs landed on the right result slots (proving order preservation).
	require.Less(t, cResp.Results[0].LeaseExpiresAtMS, cResp.Results[7].LeaseExpiresAtMS)
	require.Less(t, cResp.Results[1].LeaseExpiresAtMS, cResp.Results[6].LeaseExpiresAtMS)

	// Interleaved multi-shard AckLeaseBatch with partial failure.
	ackBatch := []stqueue.AckLeaseReq{
		{ItemIDHash: perShard[1][1].item.ItemIDHash, LeaseToken: perShard[1][1].item.LeaseToken, ClientID: "w-multi"},
		{ItemIDHash: perShard[0][0].item.ItemIDHash, LeaseToken: perShard[0][0].item.LeaseToken, ClientID: "w-multi"},
		{ItemIDHash: perShard[2][0].item.ItemIDHash, LeaseToken: perShard[2][0].item.LeaseToken + 55, ClientID: "w-multi"}, // wrong token
		{ItemIDHash: stqueue.HashItemID([]byte("zero-ack")), LeaseToken: 0},
		{ItemIDHash: perShard[2][1].item.ItemIDHash, LeaseToken: perShard[2][1].item.LeaseToken, ClientID: "w-multi"},
	}
	aResp, err := c.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{Items: ackBatch})
	require.NoError(t, err)
	require.Len(t, aResp.Results, len(ackBatch))
	require.NoError(t, aResp.Results[0].Err)
	require.NoError(t, aResp.Results[1].Err)
	require.ErrorIs(t, aResp.Results[2].Err, stqueue.ErrInvalidLease)
	require.ErrorIs(t, aResp.Results[3].Err, stqueue.ErrInvalidArg)
	require.NoError(t, aResp.Results[4].Err)

	// Oversized batch rejects cleanly with ErrInvalidArg.
	_, err = c.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{
		Items: make([]stqueue.ConfirmLeaseReq, stqueue.MaxLeaseBatchItems+1),
	})
	require.True(t, errors.Is(err, stqueue.ErrInvalidArg))
	_, err = c.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{
		Items: make([]stqueue.AckLeaseReq, stqueue.MaxLeaseBatchItems+1),
	})
	require.True(t, errors.Is(err, stqueue.ErrInvalidArg))
}

func TestQueueLeaseBatch_ServerRejectsMisroutedTokenAndDuplicateHashConsistency(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 2, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	tbl := tc.coord.Table()
	sid0, sid1 := shardIDs[0], shardIDs[1]
	sr0, ok := tbl.Shard(sid0)
	require.True(t, ok)

	g1 := findQueueGroupForShard(t, tbl, sid1, 77)
	ptr1 := makeQueuePointerForGroup(g1, 1, 10)
	nowMS := tc.clk.NowMS()
	_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr1,
		GroupID: [16]byte{7},
		ItemID:  []byte("misrouted-item"),
		AtMS:    nowMS - 10,
		Payload: []byte("p"),
	})
	require.NoError(t, err)
	cl, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptr1,
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		OwnerID:     testBytes16(0xC1),
		ClientID:    "w1",
	})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)
	it := cl.Items[0]

	// 1. Direct ConfirmLeaseBatch RPC to shard 0 primary containing shard 1's LeaseToken
	// must fail with WrongShardError naming shard 1 as ExpectedShardID.
	rawConfirm, err := EncodeQueueConfirmLeaseBatchReq(QueueConfirmLeaseBatchReq{
		Header: ClientHeader{ShardID: sid0, TableVersion: tbl.Version},
		Req: stqueue.ConfirmLeaseBatchReq{
			Items: []stqueue.ConfirmLeaseReq{
				{ItemIDHash: stqueue.HashItemID([]byte("zero-tok")), LeaseToken: 0, LeaseTTLMS: 10_000},
				{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken, LeaseTTLMS: 10_000},
			},
		},
	})
	require.NoError(t, err)
	_, respBytes, err := tc.nodes[sr0.Primary].HandleRPC(ctx, MsgQueueConfirmLeaseBatch, rawConfirm)
	require.NoError(t, err)
	cWireResp, err := DecodeQueueConfirmLeaseBatchResp(respBytes)
	require.NoError(t, err)
	var wsErr *WrongShardError
	require.ErrorAs(t, DecodeWireError(cWireResp.Err), &wsErr)
	require.Equal(t, sid0, wsErr.ShardID)
	require.Equal(t, sid1, wsErr.ExpectedShardID)

	// 2. Direct AckLeaseBatch RPC to shard 0 primary containing shard 1's LeaseToken
	// must also fail with WrongShardError.
	rawAck, err := EncodeQueueAckLeaseBatchReq(QueueAckLeaseBatchReq{
		Header: ClientHeader{ShardID: sid0, TableVersion: tbl.Version},
		Req: stqueue.AckLeaseBatchReq{
			Items: []stqueue.AckLeaseReq{
				{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken},
			},
		},
	})
	require.NoError(t, err)
	_, respBytes, err = tc.nodes[sr0.Primary].HandleRPC(ctx, MsgQueueAckLeaseBatch, rawAck)
	require.NoError(t, err)
	aWireResp, err := DecodeQueueAckLeaseBatchResp(respBytes)
	require.NoError(t, err)
	wsErr = nil
	require.ErrorAs(t, DecodeWireError(aWireResp.Err), &wsErr)
	require.Equal(t, sid0, wsErr.ShardID)
	require.Equal(t, sid1, wsErr.ExpectedShardID)

	// 3. LeaseToken == 0 on a valid shard flows to Table and yields per-item ErrInvalidArg.
	rawZero, err := EncodeQueueConfirmLeaseBatchReq(QueueConfirmLeaseBatchReq{
		Header: ClientHeader{ShardID: sid0, TableVersion: tbl.Version},
		Req: stqueue.ConfirmLeaseBatchReq{
			Items: []stqueue.ConfirmLeaseReq{
				{ItemIDHash: stqueue.HashItemID([]byte("zero-only")), LeaseToken: 0, LeaseTTLMS: 10_000},
			},
		},
	})
	require.NoError(t, err)
	_, respBytes, err = tc.nodes[sr0.Primary].HandleRPC(ctx, MsgQueueConfirmLeaseBatch, rawZero)
	require.NoError(t, err)
	zWireResp, err := DecodeQueueConfirmLeaseBatchResp(respBytes)
	require.NoError(t, err)
	require.NoError(t, DecodeWireError(zWireResp.Err))
	require.Len(t, zWireResp.Results, 1)
	require.ErrorIs(t, DecodeWireError(zWireResp.Results[0].Err), stqueue.ErrInvalidArg)

	// 4. Duplicate ItemIDHash where the first entry has LeaseToken == 0 and the second has
	// the valid LeaseToken must reject BOTH with ErrInvalidArg (matching Table/LocalBackend).
	dupConfirmResp, err := c.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{
		Items: []stqueue.ConfirmLeaseReq{
			{ItemIDHash: it.ItemIDHash, LeaseToken: 0, LeaseTTLMS: 10_000},
			{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken, LeaseTTLMS: 10_000},
		},
	})
	require.NoError(t, err)
	require.Len(t, dupConfirmResp.Results, 2)
	require.ErrorIs(t, dupConfirmResp.Results[0].Err, stqueue.ErrInvalidArg)
	require.ErrorIs(t, dupConfirmResp.Results[1].Err, stqueue.ErrInvalidArg)

	// Verify the item is still provisional (was not confirmed by the duplicate entry).
	sr1, ok := tbl.Shard(sid1)
	require.True(t, ok)
	st, err := queueGroupGetTestItem(ctx, t, tbl, tc.nodes[sr1.Primary].QueueGroup(sid1), g1, it.ItemIDHash)
	require.NoError(t, err)
	require.True(t, st.Provisional)

	// Same duplicate consistency for QueueAckLeaseBatch.
	dupAckResp, err := c.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{
		Items: []stqueue.AckLeaseReq{
			{ItemIDHash: it.ItemIDHash, LeaseToken: 0},
			{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken},
		},
	})
	require.NoError(t, err)
	require.Len(t, dupAckResp.Results, 2)
	require.ErrorIs(t, dupAckResp.Results[0].Err, stqueue.ErrInvalidArg)
	require.ErrorIs(t, dupAckResp.Results[1].Err, stqueue.ErrInvalidArg)

	// the client keeps its cached table when the version is unchanged.
	staleTbl := tbl.Clone()
	require.Positive(t, staleTbl.Version)
	staleTbl.Version--
	delete(staleTbl.Shards, sid1)
	c.table.Store(staleTbl)

	cResp, err := c.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{
		Items: []stqueue.ConfirmLeaseReq{
			{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken, LeaseTTLMS: 15_000},
		},
	})
	require.NoError(t, err)
	require.Len(t, cResp.Results, 1)
	require.NoError(t, cResp.Results[0].Err)
	require.Greater(t, c.Table().Version, staleTbl.Version)

	c.table.Store(staleTbl)
	aResp, err := c.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{
		Items: []stqueue.AckLeaseReq{
			{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken},
		},
	})
	require.NoError(t, err)
	require.Len(t, aResp.Results, 1)
	require.NoError(t, aResp.Results[0].Err)
	require.Greater(t, c.Table().Version, staleTbl.Version)
}

func TestQueueConfirmLeaseBatch_PiggybackPark_CodecAndClusterRouting(t *testing.T) {
	// 1. Wire codec round-trip with Park == nil and Park != nil.
	ptr := stqueue.PointerKey{
		Scope:     stqueue.ScopePath{L1: [16]byte{1}, L2: [16]byte{2}, L3: [16]byte{3}, L4: [16]byte{4}},
		BucketVer: 1,
		BucketID:  42,
		KeyHash:   99,
	}
	for _, tc := range []struct {
		name string
		req  QueueConfirmLeaseBatchReq
	}{
		{
			name: "without_park",
			req: QueueConfirmLeaseBatchReq{
				Header: ClientHeader{ShardID: 7, TableVersion: 3},
				Req: stqueue.ConfirmLeaseBatchReq{
					Items: []stqueue.ConfirmLeaseReq{{
						ItemIDHash: stqueue.HashItemID([]byte("codec-a")),
						LeaseToken: stqueue.FormatVolatileLeaseToken(7, 2, 11),
						LeaseTTLMS: 30_000,
						ClientID:   "w1",
					}},
				},
			},
		},
		{
			name: "with_park",
			req: QueueConfirmLeaseBatchReq{
				Header: ClientHeader{ShardID: 7, TableVersion: 3},
				Req: stqueue.ConfirmLeaseBatchReq{
					Items: []stqueue.ConfirmLeaseReq{{
						ItemIDHash: stqueue.HashItemID([]byte("codec-b")),
						LeaseToken: stqueue.FormatVolatileLeaseToken(7, 2, 12),
						LeaseTTLMS: 30_000,
						ClientID:   "w1",
					}},
					Park: &stqueue.ConfirmLeasePark{
						Pointer:  ptr,
						WakeAtMS: 1_700_000_050_000,
						TTLMS:    15_000,
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := EncodeQueueConfirmLeaseBatchReq(tc.req)
			require.NoError(t, err)
			got, err := DecodeQueueConfirmLeaseBatchReq(raw)
			require.NoError(t, err)
			require.Equal(t, tc.req, got)
		})
	}

	// 2. End-to-end cluster confirm+park commits in 1 WAL record and enforces
	//    WrongShardError when Park.Pointer.Scope.L4 mismatches header ShardID.
	tc := newQueueTCPCluster(t, 3, 2, 2)
	ctx := context.Background()
	c := tc.client
	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	tbl := tc.coord.Table()
	sid0, sid1 := shardIDs[0], shardIDs[1]
	sr0, ok := tbl.Shard(sid0)
	require.True(t, ok)

	g0 := findQueueGroupForShard(t, tbl, sid0, 501)
	g1 := findQueueGroupForShard(t, tbl, sid1, 502)
	ptr0 := makeQueuePointerForGroup(g0, 1, 501)
	ptr1 := makeQueuePointerForGroup(g1, 1, 502)
	nowMS := tc.clk.NowMS()
	for i := range 3 {
		var gid [16]byte
		gid[15] = byte(i + 1)
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr0,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("cp-item-%d", i)),
			AtMS:    nowMS - 100 + int64(i),
			Payload: []byte("p"),
		})
		require.NoError(t, err)
	}

	// the primary can append a replica digest between client requests.
	// count the other WAL records so a digest cannot hide an extra park record.
	primary := tc.nodes[sr0.Primary]
	w := primary.WALCoordinatorForShard(sid0).WAL()
	from := primary.QueueGroup(sid0).DurableLSN() + 1
	checkRecords := func(want int) {
		t.Helper()
		records := 0
		require.NoError(t, w.ReplayShard(sid0, from, func(rec wal.Record) error {
			if rec.Type != wal.RecPartitionBatch {
				return nil
			}
			env, err := partition.DecodeEnvelope(rec.Payload, false)
			if err != nil {
				return err
			}
			ops, err := queueengine.DecodeBatchOps(env.Payload)
			if err != nil {
				return err
			}
			if len(ops) == 1 && ops[0].Kind == queueengine.OpReplicaDigest {
				return nil
			}
			records++
			return nil
		}))
		require.Equal(t, want, records)
	}
	cl, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptr0,
		MaxItems:    3,
		Provisional: true,
		LeaseTTLMS:  5_000,
		ClientID:    "cw1",
	})
	require.NoError(t, err)
	require.Len(t, cl.Items, 3)
	checkRecords(0)

	// Confirm item 0 + park ptr0 in 1 RPC & 1 WAL record.
	cResp, err := c.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{
		Items: []stqueue.ConfirmLeaseReq{{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
			LeaseTTLMS: 30_000,
			ClientID:   "cw1",
		}},
		Park: &stqueue.ConfirmLeasePark{
			Pointer:  ptr0,
			WakeAtMS: nowMS + 30_000,
		},
	})
	require.NoError(t, err)
	require.Len(t, cResp.Results, 1)
	require.NoError(t, cResp.Results[0].Err)
	checkRecords(1)

	// Releasing ungranted volatile items 1..2 with no park writes 0 WAL records.
	require.NoError(t, c.QueueUnclaimAndPark(ctx, stqueue.UnclaimAndParkReq{
		Pointer: ptr0,
		Items: []stqueue.AckLeaseReq{
			{ItemIDHash: cl.Items[1].ItemIDHash, LeaseToken: cl.Items[1].LeaseToken, ClientID: "cw1"},
			{ItemIDHash: cl.Items[2].ItemIDHash, LeaseToken: cl.Items[2].LeaseToken, ClientID: "cw1"},
		},
	}))
	checkRecords(1)

	// Pointer is parked on primary.
	blocked, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{Pointer: ptr0, MaxItems: 2, Provisional: true, LeaseTTLMS: 5_000})
	require.NoError(t, err)
	require.True(t, blocked.Parked)
	require.Empty(t, blocked.Items)

	// Misrouted Park.Pointer.Scope.L4 (ptr1 sent to sid0) must return WrongShardError.
	rawWrong, err := EncodeQueueConfirmLeaseBatchReq(QueueConfirmLeaseBatchReq{
		Header: ClientHeader{ShardID: sid0, TableVersion: tbl.Version},
		Req: stqueue.ConfirmLeaseBatchReq{
			Park: &stqueue.ConfirmLeasePark{Pointer: ptr1, WakeAtMS: nowMS + 10_000},
		},
	})
	require.NoError(t, err)
	_, respBytes, err := tc.nodes[sr0.Primary].HandleRPC(ctx, MsgQueueConfirmLeaseBatch, rawWrong)
	require.NoError(t, err)
	wireResp, err := DecodeQueueConfirmLeaseBatchResp(respBytes)
	require.NoError(t, err)
	var wsErr *WrongShardError
	require.ErrorAs(t, DecodeWireError(wireResp.Err), &wsErr)
	require.Equal(t, sid0, wsErr.ShardID)
	require.Equal(t, sid1, wsErr.ExpectedShardID)
}
