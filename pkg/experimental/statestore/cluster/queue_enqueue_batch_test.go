package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestQueueEnqueueBatch_SingleShardAndReplication(t *testing.T) {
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

	g0 := findQueueGroupForShard(t, tbl, sid0, 51)
	ptr0 := makeQueuePointerForGroup(g0, 1, 10)
	nowMS := tc.clk.NowMS()

	const n = 8
	reqs := make([]stqueue.EnqueueReq, n)
	for i := range n {
		var gid [16]byte
		gid[15] = byte(i + 1)
		reqs[i] = stqueue.EnqueueReq{
			Pointer: ptr0,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("enq-batch-single-%02d", i)),
			AtMS:    nowMS - int64(n-i),
			Payload: []byte(fmt.Sprintf("payload-%02d", i)),
		}
	}

	// Direct RPC to follower must reject with NotPrimaryError carrying leader hint.
	rawReq, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{
		Header: ClientHeader{ShardID: sid0, TableVersion: tbl.Version},
		Items:  reqs,
	})
	require.NoError(t, err)
	respID, respBytes, err := tc.nodes[followerID].HandleRPC(ctx, MsgQueueEnqueueBatch, rawReq)
	require.NoError(t, err)
	require.Equal(t, MsgQueueEnqueueBatch, respID)
	folResp, err := DecodeQueueEnqueueBatchResp(respBytes)
	require.NoError(t, err)
	var npErr *NotPrimaryError
	require.ErrorAs(t, DecodeWireError(folResp.Err), &npErr, "follower must return NotPrimaryError")
	require.Equal(t, sr0.Primary, npErr.PrimaryNode)

	// Client call succeeds via primary and replicates all items to follower.
	resps, err := c.QueueEnqueueBatch(ctx, reqs)
	require.NoError(t, err)
	require.Len(t, resps, n)

	var maxLSN uint64
	for i := range n {
		require.NoError(t, resps[i].Err, "item[%d] err", i)
		require.Greater(t, resps[i].Resp.LSN, uint64(0), "item[%d] LSN", i)
		require.Equal(t, stqueue.HashItemID(reqs[i].ItemID), resps[i].Resp.ItemIDHash, "item[%d] hash", i)
		if resps[i].Resp.LSN > maxLSN {
			maxLSN = resps[i].Resp.LSN
		}
	}

	followerQG := tc.nodes[followerID].QueueGroup(sid0)
	primaryQG := tc.nodes[sr0.Primary].QueueGroup(sid0)
	targetLSN := primaryQG.AppliedLSN()
	require.Eventually(t, func() bool {
		return followerQG.AppliedLSN() >= targetLSN
	}, 5*time.Second, 10*time.Millisecond, "follower must replicate enqueued batch")

	for i := range n {
		got, gErr := queueGroupGetTestItem(ctx, t, tbl, followerQG, g0, resps[i].Resp.ItemIDHash)
		require.NoError(t, gErr, "follower GetItem[%d]", i)
		require.Equal(t, reqs[i].Payload, got.Payload)
	}
}

func TestQueueEnqueueBatch_MultiShardAutoGroupingPreservesOrder(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 3, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 3)
	tbl := tc.coord.Table()
	nowMS := tc.clk.NowMS()

	ptrs := make([]stqueue.PointerKey, len(shardIDs))
	for sIdx, sid := range shardIDs {
		g := findQueueGroupForShard(t, tbl, sid, uint64(300+sIdx))
		ptrs[sIdx] = makeQueuePointerForGroup(g, 1, uint64(20+sIdx))
	}

	// Interleave items across all 3 shards in non-sorted order: 2, 0, 1, 0, 2, 1.
	shardOrder := []int{2, 0, 1, 0, 2, 1}
	reqs := make([]stqueue.EnqueueReq, len(shardOrder))
	for i, sIdx := range shardOrder {
		var gid [16]byte
		gid[14] = byte(sIdx + 1)
		gid[15] = byte(i + 1)
		reqs[i] = stqueue.EnqueueReq{
			Pointer: ptrs[sIdx],
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("multi-shard-item-%d-s%d", i, sIdx)),
			AtMS:    nowMS - 100 + int64(i),
			Payload: []byte(fmt.Sprintf("multi-payload-%d", i)),
		}
	}

	resps, err := c.QueueEnqueueBatch(ctx, reqs)
	require.NoError(t, err)
	require.Len(t, resps, len(reqs))

	for i, sIdx := range shardOrder {
		wantHash := stqueue.HashItemID(reqs[i].ItemID)
		require.NoError(t, resps[i].Err, "slot %d err", i)
		require.Equal(t, wantHash, resps[i].Resp.ItemIDHash, "slot %d hash mismatch", i)
		require.Greater(t, resps[i].Resp.LSN, uint64(0), "slot %d LSN must be > 0", i)

		// Verify the item landed on its exact owning shard primary.
		sr, ok := tbl.Shard(shardIDs[sIdx])
		require.True(t, ok)
		got, gErr := queueGroupGetTestItem(ctx, t, tbl, tc.nodes[sr.Primary].QueueGroup(shardIDs[sIdx]), reqs[i].Pointer.Scope.L4, wantHash)
		require.NoError(t, gErr, "primary shard %d missing item %d", shardIDs[sIdx], i)
		require.Equal(t, reqs[i].Payload, got.Payload)
		require.Equal(t, reqs[i].GroupID, got.GroupID)
	}
}

func TestQueueEnqueueBatch_DuplicateItemHandlingAndPerItemErrors(t *testing.T) {
	tc := newQueueTCPCluster(t, 2, 2, 1)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	tbl := tc.coord.Table()
	nowMS := tc.clk.NowMS()

	g0 := findQueueGroupForShard(t, tbl, shardIDs[0], 71)
	ptr0 := makeQueuePointerForGroup(g0, 1, 1)

	origGroup := testBytes16(0x41)
	_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0,
		GroupID: origGroup,
		ItemID:  []byte("dup-existing"),
		AtMS:    nowMS,
		Payload: []byte("original"),
	})
	require.NoError(t, err)

	// Mix fresh items, a pre-existing duplicate, and an intra-batch duplicate.
	newGroup := testBytes16(0x52)
	batch := []stqueue.EnqueueReq{
		{
			Pointer: ptr0,
			GroupID: newGroup,
			ItemID:  []byte("fresh-0"),
			AtMS:    nowMS,
			Payload: []byte("p0"),
		},
		{
			Pointer: ptr0,
			GroupID: newGroup,
			ItemID:  []byte("dup-existing"),
			AtMS:    nowMS,
			Payload: []byte("p1-dup"),
		},
		{
			Pointer: ptr0,
			GroupID: newGroup,
			ItemID:  []byte("fresh-0"),
			AtMS:    nowMS,
			Payload: []byte("p2-intra-dup"),
		},
		{
			Pointer: ptr0,
			GroupID: newGroup,
			ItemID:  []byte("fresh-3"),
			AtMS:    nowMS,
			Payload: []byte("p3"),
		},
	}

	resps, err := c.QueueEnqueueBatch(ctx, batch)
	require.ErrorIs(t, err, stqueue.ErrDuplicateItem)
	require.Len(t, resps, len(batch))

	// Fresh items succeeded with nil per-item errors and preserve input slots.
	require.NoError(t, resps[0].Err)
	require.Greater(t, resps[0].Resp.LSN, uint64(0))
	require.Equal(t, stqueue.HashItemID([]byte("fresh-0")), resps[0].Resp.ItemIDHash)

	require.NoError(t, resps[3].Err)
	require.Greater(t, resps[3].Resp.LSN, uint64(0))
	require.Equal(t, stqueue.HashItemID([]byte("fresh-3")), resps[3].Resp.ItemIDHash)

	// Duplicate entries carry exact per-item ErrDuplicateItem, ItemIDHash, and ExistingGroupID.
	require.ErrorIs(t, resps[1].Err, stqueue.ErrDuplicateItem)
	require.Equal(t, uint64(0), resps[1].Resp.LSN)
	require.Equal(t, stqueue.HashItemID([]byte("dup-existing")), resps[1].Resp.ItemIDHash)
	require.Equal(t, origGroup, resps[1].Resp.ExistingGroupID)

	require.ErrorIs(t, resps[2].Err, stqueue.ErrDuplicateItem)
	require.Equal(t, uint64(0), resps[2].Resp.LSN)
	require.Equal(t, stqueue.HashItemID([]byte("fresh-0")), resps[2].Resp.ItemIDHash)
	require.Equal(t, newGroup, resps[2].Resp.ExistingGroupID)
}

type laneSpyTransport struct {
	base            RPCTransport
	controlCalls    atomic.Int64
	bulkCalls       atomic.Int64
	onBatchCallOnce func(attempt int) (uint8, []byte, error, bool)
	batchAttempt    atomic.Int64
}

func (s *laneSpyTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID == MsgQueueEnqueueBatch {
		s.controlCalls.Add(1)
		if s.onBatchCallOnce != nil {
			n := int(s.batchAttempt.Add(1))
			if rid, rb, err, handled := s.onBatchCallOnce(n); handled {
				return rid, rb, err
			}
		}
	}
	return s.base.Call(ctx, addr, msgID, payload)
}

func (s *laneSpyTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID == MsgQueueEnqueueBatch {
		s.bulkCalls.Add(1)
		if s.onBatchCallOnce != nil {
			n := int(s.batchAttempt.Add(1))
			if rid, rb, err, handled := s.onBatchCallOnce(n); handled {
				return rid, rb, err
			}
		}
	}
	return s.base.CallBulk(ctx, addr, msgID, payload)
}

func TestQueueEnqueueBatch_BulkTransportLargeBytesAndLargeItemCount(t *testing.T) {
	tc := newQueueTCPCluster(t, 2, 2, 1)
	ctx := context.Background()

	spy := &laneSpyTransport{base: tc.clientTr}
	c, err := NewClient(ClientConfig{
		Transport:   spy,
		Coordinator: tc.coord,
		Seeds:       []string{tc.addrs[tc.nodeOrder[0]], tc.addrs[tc.nodeOrder[1]]},
		Clock:       tc.clk,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	tbl := tc.coord.Table()
	nowMS := tc.clk.NowMS()

	g0 := findQueueGroupForShard(t, tbl, shardIDs[0], 81)
	g1 := findQueueGroupForShard(t, tbl, shardIDs[1], 82)
	ptr0 := makeQueuePointerForGroup(g0, 1, 1)
	ptr1 := makeQueuePointerForGroup(g1, 1, 2)

	// 1. Small batch (<= 16 items, <= 256 KiB) uses the control lane.
	smallReqs := []stqueue.EnqueueReq{
		{Pointer: ptr0, GroupID: testBytes16(0x01), ItemID: []byte("small-1"), AtMS: nowMS, Payload: []byte("hi")},
		{Pointer: ptr0, GroupID: testBytes16(0x02), ItemID: []byte("small-2"), AtMS: nowMS, Payload: []byte("there")},
	}
	resps, err := c.QueueEnqueueBatch(ctx, smallReqs)
	require.NoError(t, err)
	require.Len(t, resps, 2)
	require.Equal(t, int64(1), spy.controlCalls.Load())
	require.Equal(t, int64(0), spy.bulkCalls.Load())

	// 2. Batch with > 16 small items routes over CallBulk to avoid control-lane response overflow.
	manySmall := make([]stqueue.EnqueueReq, maxControlLaneEnqueueBatchItems+1)
	for i := range manySmall {
		manySmall[i] = stqueue.EnqueueReq{
			Pointer: ptr0,
			GroupID: testBytes16(byte(0x20 + i)),
			ItemID:  []byte(fmt.Sprintf("many-small-%02d", i)),
			AtMS:    nowMS,
			Payload: []byte("x"),
		}
	}
	resps, err = c.QueueEnqueueBatch(ctx, manySmall)
	require.NoError(t, err)
	require.Len(t, resps, len(manySmall))
	require.Equal(t, int64(1), spy.controlCalls.Load(), "batch > 16 items must not use control lane")
	require.Equal(t, int64(1), spy.bulkCalls.Load(), "batch > 16 items must use CallBulk")

	// 3. Large payload batch (> MaxSmallFrameBytes) routes over CallBulk.
	largeReqs := make([]stqueue.EnqueueReq, 4)
	for i := range largeReqs {
		pl := bytes.Repeat([]byte{byte('A' + i)}, 100<<10)
		largeReqs[i] = stqueue.EnqueueReq{
			Pointer: ptr0,
			GroupID: testBytes16(byte(0x50 + i)),
			ItemID:  []byte(fmt.Sprintf("bulk-item-%d", i)),
			AtMS:    nowMS,
			Payload: pl,
		}
	}
	resps, err = c.QueueEnqueueBatch(ctx, largeReqs)
	require.NoError(t, err)
	require.Len(t, resps, len(largeReqs))
	require.Equal(t, int64(2), spy.bulkCalls.Load())

	sr0, ok := tbl.Shard(shardIDs[0])
	require.True(t, ok)
	for i := range largeReqs {
		require.NoError(t, resps[i].Err)
		got, gErr := queueGroupGetTestItem(ctx, t, tbl, tc.nodes[sr0.Primary].QueueGroup(shardIDs[0]), g0, resps[i].Resp.ItemIDHash)
		require.NoError(t, gErr)
		require.Equal(t, largeReqs[i].Payload, got.Payload)
	}

	// 4. Raw MsgQueueEnqueueBatch with an item routed to a different shard rejects with WrongShardError.
	mixedWire, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{
		Header: ClientHeader{ShardID: shardIDs[0], TableVersion: tbl.Version},
		Items: []stqueue.EnqueueReq{
			{Pointer: ptr0, ItemID: []byte("ok-s0"), AtMS: nowMS},
			{Pointer: ptr1, ItemID: []byte("wrong-s1"), AtMS: nowMS},
		},
	})
	require.NoError(t, err)
	_, rawResp, err := tc.nodes[sr0.Primary].HandleRPC(ctx, MsgQueueEnqueueBatch, mixedWire)
	require.NoError(t, err)
	decResp, err := DecodeQueueEnqueueBatchResp(rawResp)
	require.NoError(t, err)
	var wsErr *WrongShardError
	require.ErrorAs(t, DecodeWireError(decResp.Err), &wsErr)
	require.Equal(t, shardIDs[1], wsErr.ExpectedShardID)
}

func TestQueueEnqueueBatch_MultiShardOversizedGroupNoPartialCommit(t *testing.T) {
	tc := newQueueTCPCluster(t, 2, 2, 1)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	tbl := tc.coord.Table()
	nowMS := tc.clk.NowMS()

	g0 := findQueueGroupForShard(t, tbl, shardIDs[0], 101)
	g1 := findQueueGroupForShard(t, tbl, shardIDs[1], 102)
	ptr0 := makeQueuePointerForGroup(g0, 1, 1)
	ptr1 := makeQueuePointerForGroup(g1, 1, 2)

	// Shard 0 gets 1 tiny valid item; shard 1 gets 14 * 3 MiB = 42 MiB > MaxBulkFrameBytes.
	// Upfront per-group validation must reject BEFORE sending ANY RPC so shard 0 is untouched.
	sharedThreeMiB := make([]byte, stqueue.MaxItemPayloadBytes)
	batch := make([]stqueue.EnqueueReq, 0, 15)
	batch = append(batch, stqueue.EnqueueReq{
		Pointer: ptr0,
		GroupID: testBytes16(0x01),
		ItemID:  []byte("sibling-must-not-commit"),
		AtMS:    nowMS,
		Payload: []byte("small"),
	})
	for i := range 14 {
		batch = append(batch, stqueue.EnqueueReq{
			Pointer: ptr1,
			GroupID: testBytes16(byte(0x10 + i)),
			ItemID:  []byte(fmt.Sprintf("oversized-s1-%d", i)),
			AtMS:    nowMS,
			Payload: sharedThreeMiB,
		})
	}

	resps, err := c.QueueEnqueueBatch(ctx, batch)
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)
	require.ErrorIs(t, err, tcp.ErrFrameTooLarge)
	require.Nil(t, resps)

	sr0, ok := tbl.Shard(shardIDs[0])
	require.True(t, ok)
	_, gErr := queueGroupGetTestItem(ctx, t, tbl, tc.nodes[sr0.Primary].QueueGroup(shardIDs[0]), g0, stqueue.HashItemID([]byte("sibling-must-not-commit")))
	require.ErrorIs(t, gErr, stqueue.ErrNotFound, "shard 0 must have zero partial commits when shard 1 fails upfront frame size check")
}

func TestQueueEnqueueBatch_StaleTableSplitRegroupsAndPartitionMovedRetries(t *testing.T) {
	tc := newQueueTCPCluster(t, 2, 2, 1)
	ctx := context.Background()

	spy := &laneSpyTransport{base: tc.clientTr}
	c, err := NewClient(ClientConfig{
		Transport:   spy,
		Coordinator: tc.coord,
		Seeds:       []string{tc.addrs[tc.nodeOrder[0]], tc.addrs[tc.nodeOrder[1]]},
		Clock:       tc.clk,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	realTbl := tc.coord.Table()
	nowMS := tc.clk.NowMS()

	g0 := findQueueGroupForShard(t, realTbl, shardIDs[0], 111)
	g1 := findQueueGroupForShard(t, realTbl, shardIDs[1], 112)
	ptr0 := makeQueuePointerForGroup(g0, 1, 1)
	ptr1 := makeQueuePointerForGroup(g1, 1, 2)

	// 1. Simulate a stale routing table where both g0 and g1 map to shard 0
	// (single queue shard in cached table before a shard split). The server
	// rejects the multi-slot batch with WrongShardError before mutating WAL;
	// the client must refresh, regroup into 2 shard batches, and succeed.
	staleTbl := realTbl.Clone()
	staleTbl.Version = 0
	staleTbl.QueueShardIDs = []uint32{shardIDs[0]}
	c.table.Store(staleTbl)

	splitReqs := []stqueue.EnqueueReq{
		{Pointer: ptr1, GroupID: testBytes16(0x61), ItemID: []byte("split-item-1"), AtMS: nowMS, Payload: []byte("p-s1")},
		{Pointer: ptr0, GroupID: testBytes16(0x62), ItemID: []byte("split-item-0"), AtMS: nowMS, Payload: []byte("p-s0")},
	}
	resps, err := c.QueueEnqueueBatch(ctx, splitReqs)
	require.NoError(t, err)
	require.Len(t, resps, 2)
	for i := range splitReqs {
		require.NoError(t, resps[i].Err)
		require.Greater(t, resps[i].Resp.LSN, uint64(0))
		require.Equal(t, stqueue.HashItemID(splitReqs[i].ItemID), resps[i].Resp.ItemIDHash)
	}
	sr0, _ := realTbl.Shard(shardIDs[0])
	sr1, _ := realTbl.Shard(shardIDs[1])
	got0, err := queueGroupGetTestItem(ctx, t, realTbl, tc.nodes[sr0.Primary].QueueGroup(shardIDs[0]), g0, resps[1].Resp.ItemIDHash)
	require.NoError(t, err)
	require.Equal(t, []byte("p-s0"), got0.Payload)
	got1, err := queueGroupGetTestItem(ctx, t, realTbl, tc.nodes[sr1.Primary].QueueGroup(shardIDs[1]), g1, resps[0].Resp.ItemIDHash)
	require.NoError(t, err)
	require.Equal(t, []byte("p-s1"), got1.Payload)

	// 2. Inject PartitionMovedError on the first attempt of a batch and verify
	// client refreshes and retries cleanly to completion.
	pme := &PartitionMovedError{
		PartitionID:    partition.PartitionID(7),
		OwnerGroupID:   shardIDs[0],
		OwnershipEpoch: partition.OwnershipEpoch(3),
		PrimaryAddr:    tc.addrs[sr0.Primary],
	}
	pmeWire, err := EncodeQueueEnqueueBatchResp(QueueEnqueueBatchResp{Err: EncodeWireError(pme)})
	require.NoError(t, err)
	spy.batchAttempt.Store(0)
	spy.onBatchCallOnce = func(attempt int) (uint8, []byte, error, bool) {
		if attempt == 1 {
			return MsgQueueEnqueueBatch, pmeWire, nil, true
		}
		return 0, nil, nil, false
	}
	defer func() { spy.onBatchCallOnce = nil }()

	movedReqs := []stqueue.EnqueueReq{
		{Pointer: ptr0, GroupID: testBytes16(0x71), ItemID: []byte("moved-item-1"), AtMS: nowMS, Payload: []byte("moved-ok")},
	}
	resps, err = c.QueueEnqueueBatch(ctx, movedReqs)
	require.NoError(t, err)
	require.Len(t, resps, 1)
	require.NoError(t, resps[0].Err)
	require.Greater(t, resps[0].Resp.LSN, uint64(0))
	require.GreaterOrEqual(t, spy.batchAttempt.Load(), int64(2), "expected retry after PartitionMovedError")
}

func TestQueueEnqueueBatch_CapRejection(t *testing.T) {
	tc := newQueueTCPCluster(t, 2, 2, 1)
	ctx := context.Background()
	c := tc.client

	// Empty batch returns nil, nil.
	resps, err := c.QueueEnqueueBatch(ctx, nil)
	require.NoError(t, err)
	require.Nil(t, resps)

	// Exceeding MaxEnqueueBatchItems rejects locally with ErrInvalidArg.
	_, err = c.QueueEnqueueBatch(ctx, make([]stqueue.EnqueueReq, MaxEnqueueBatchItems+1))
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)

	tbl := tc.coord.Table()
	shardIDs := c.QueueShardIDs()
	g0 := findQueueGroupForShard(t, tbl, shardIDs[0], 91)
	ptr0 := makeQueuePointerForGroup(g0, 1, 1)

	// Per-item cap rejections fail locally before hitting the wire.
	_, err = c.QueueEnqueueBatch(ctx, []stqueue.EnqueueReq{{Pointer: ptr0, ItemID: nil}})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)

	_, err = c.QueueEnqueueBatch(ctx, []stqueue.EnqueueReq{{Pointer: ptr0, ItemID: bytes.Repeat([]byte("x"), stqueue.MaxItemIDBytes+1)}})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)

	_, err = c.QueueEnqueueBatch(ctx, []stqueue.EnqueueReq{{Pointer: ptr0, ItemID: []byte("ok"), ConstraintKeys: bytes.Repeat([]byte("c"), stqueue.MaxConstraintKeysBytes+1)}})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)

	_, err = c.QueueEnqueueBatch(ctx, []stqueue.EnqueueReq{{Pointer: ptr0, ItemID: []byte("ok"), Payload: make([]byte, stqueue.MaxItemPayloadBytes+1)}})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)
}

func TestQueueEnqueueBatch_CanceledContextLeadingLogicalAndMidBatchMetrics(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n-q-batch-edge", Addr: "n-q-batch-edge:9000", AZ: "az-a", BootID: "boot-qbe"},
		},
		RF:             1,
		NumQueueShards: 1,
	})
	require.NoError(t, err)
	qSID := tbl.QueueShardIDs[0]

	// Configure a small QueueOverlayBytes (4 KiB) so a single 8 KiB item hits ErrOverlayFull
	// deterministically while small items succeed.
	n, err := NewNode(NodeConfig{
		NodeID:                      "n-q-batch-edge",
		Addr:                        "n-q-batch-edge:9000",
		BootID:                      "boot-qbe",
		Clock:                       clk,
		Coordinator:                 coord,
		Transport:                   mt.Client("n-q-batch-edge:9000"),
		WALFS:                       sim.NewSimFS(sim.NewRand(9305)),
		ShardFSFactory:              makeQueueSimShardFSFactory(9305),
		KeyTTL:                      time.Hour,
		ClaimTTL:                    time.Hour,
		QueueColdIndexMemTableBytes: 1 << 20,
		QueueOverlayBytes:           4 << 10,
		QueuePebbleFS:               vfs.NewMem(),
		TopKSampleRate:              1,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	mt.Register("n-q-batch-edge:9000", n.HandleRPC)

	require.NoError(t, n.ReconcileTable(ctx, tbl))
	rep := n.Replica(qSID)
	require.NotNil(t, rep)
	sent := rep.OnReportSent()
	rep.OnReportAck(sent, 30*time.Second, clk.NowMS())
	require.True(t, rep.IsOpen())

	ptr := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L1: testBytes16(0x01), L4: testBytes16(0x04)},
		BucketID: 1,
		KeyHash:  77,
	}
	hdr := ClientHeader{ShardID: qSID, TableVersion: tbl.Version}

	// 1. P1-4: Already-canceled context must abort before staging any WAL record.
	lsnBefore := n.QueueGroup(qSID).AppliedLSN()
	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	cancelWire, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{
		Header: hdr,
		Items: []stqueue.EnqueueReq{
			{Pointer: ptr, ItemID: []byte("must-not-stage"), GroupID: testBytes16(0x10), AtMS: clk.NowMS(), Payload: []byte("p")},
		},
	})
	require.NoError(t, err)
	_, respBytes, err := n.HandleRPC(canceledCtx, MsgQueueEnqueueBatch, cancelWire)
	require.NoError(t, err)
	cancelResp, err := DecodeQueueEnqueueBatchResp(respBytes)
	require.NoError(t, err)
	require.NotEqual(t, WireErrNone, cancelResp.Err.Code)
	require.Contains(t, DecodeWireError(cancelResp.Err).Error(), context.Canceled.Error())
	require.Equal(t, lsnBefore, n.QueueGroup(qSID).AppliedLSN(), "canceled context must not stage WAL")

	// Seed one existing item to trigger a pre-WAL duplicate on item 0.
	seedWire, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{
		Header: hdr,
		Items: []stqueue.EnqueueReq{
			{Pointer: ptr, ItemID: []byte("pre-existing"), GroupID: testBytes16(0x11), AtMS: clk.NowMS(), Payload: []byte("seed")},
		},
	})
	require.NoError(t, err)
	_, seedRespBytes, err := n.HandleRPC(ctx, MsgQueueEnqueueBatch, seedWire)
	require.NoError(t, err)
	seedResp, err := DecodeQueueEnqueueBatchResp(seedRespBytes)
	require.NoError(t, err)
	require.Equal(t, WireErrNone, seedResp.Err.Code)

	// 2. P2-1: Leading pre-WAL logical rejection (item 0 duplicate) followed by
	// retryable shard error (item 1 ErrOverlayFull) must return top-level
	// ErrOverlayFull because no WAL write was attempted.
	hugePayload := bytes.Repeat([]byte("z"), 8<<10) // > 4 KiB QueueOverlayBytes
	leadDupWire, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{
		Header: hdr,
		Items: []stqueue.EnqueueReq{
			{Pointer: ptr, ItemID: []byte("pre-existing"), GroupID: testBytes16(0x12), AtMS: clk.NowMS(), Payload: []byte("dup")},
			{Pointer: ptr, ItemID: []byte("hits-overlay"), GroupID: testBytes16(0x13), AtMS: clk.NowMS(), Payload: hugePayload},
		},
	})
	require.NoError(t, err)
	_, leadDupRespBytes, err := n.HandleRPC(ctx, MsgQueueEnqueueBatch, leadDupWire)
	require.NoError(t, err)
	leadDupResp, err := DecodeQueueEnqueueBatchResp(leadDupRespBytes)
	require.NoError(t, err)
	require.ErrorIs(t, DecodeWireError(leadDupResp.Err), stqueue.ErrOverlayFull,
		"leading pre-WAL duplicate + shard ErrOverlayFull must surface top-level ErrOverlayFull")

	// 3. P2-3: Mid-batch shard abort (item 0 commits, item 1 hits ErrOverlayFull,
	// item 2 unattempted) must preserve item 0 on wire AND record overlay_full
	// status (not ok) in metrics.
	n.FlushMetrics(ctx, true)
	baseOK, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_enqueue_batch", "status": "ok", "shard_kind": "queue"})
	baseOverlay, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_enqueue_batch", "status": "overlay_full", "shard_kind": "queue"})

	midAbortWire, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{
		Header: hdr,
		Items: []stqueue.EnqueueReq{
			{Pointer: ptr, ItemID: []byte("mid-ok-0"), GroupID: testBytes16(0x21), AtMS: clk.NowMS(), Payload: []byte("ok")},
			{Pointer: ptr, ItemID: []byte("mid-overlay-1"), GroupID: testBytes16(0x22), AtMS: clk.NowMS(), Payload: hugePayload},
			{Pointer: ptr, ItemID: []byte("mid-tail-2"), GroupID: testBytes16(0x23), AtMS: clk.NowMS(), Payload: []byte("tail")},
		},
	})
	require.NoError(t, err)
	_, midRespBytes, err := n.HandleRPC(ctx, MsgQueueEnqueueBatch, midAbortWire)
	require.NoError(t, err)
	midResp, err := DecodeQueueEnqueueBatchResp(midRespBytes)
	require.NoError(t, err)
	require.Equal(t, WireErrNone, midResp.Err.Code)
	require.Len(t, midResp.Results, 3)
	require.Equal(t, WireErrNone, midResp.Results[0].Err.Code)
	require.Greater(t, midResp.Results[0].LSN, uint64(0))
	require.ErrorIs(t, DecodeWireError(midResp.Results[1].Err), stqueue.ErrOverlayFull)
	require.ErrorIs(t, DecodeWireError(midResp.Results[2].Err), stqueue.ErrOverlayFull)

	n.FlushMetrics(ctx, true)
	gotOK, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_enqueue_batch", "status": "ok", "shard_kind": "queue"})
	gotOverlay, ok := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_enqueue_batch", "status": "overlay_full", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, int64(0), gotOK-baseOK, "mid-batch shard abort must not be counted as status=ok")
	require.Equal(t, int64(1), gotOverlay-baseOverlay, "mid-batch shard abort must be counted as status=overlay_full")
}

func TestQueueEnqueueBatch_UnknownOutcomeDoesNotTaintUnattemptedTail(t *testing.T) {
	tc := newQueueTCPCluster(t, 2, 1, 2)
	ctx := context.Background()

	shardIDs := tc.client.QueueShardIDs()
	require.Len(t, shardIDs, 1)
	sid := shardIDs[0]
	tbl := tc.coord.Table()
	sr, ok := tbl.Shard(sid)
	require.True(t, ok)

	var followerID string
	for _, m := range sr.InSync {
		if m != sr.Primary {
			followerID = m
			break
		}
	}
	require.NotEmpty(t, followerID)

	g0 := findQueueGroupForShard(t, tbl, sid, 131)
	ptr0 := makeQueuePointerForGroup(g0, 1, 1)
	nowMS := tc.clk.NowMS()

	// Seed one committed item before stopping the follower so a batch led by a
	// pre-WAL duplicate falls back to the per-item enqueue loop, where item 1 is
	// attempted alone (stalling with ErrMutationOutcomeUnknown) and item 2 is
	// genuinely unattempted.
	_, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0,
		GroupID: testBytes16(0x80),
		ItemID:  []byte("dup-lead"),
		AtMS:    nowMS,
		Payload: []byte("seed"),
	})
	require.NoError(t, err)

	// Shut down follower so RF=2 quorum commit stalls until the caller's deadline
	// expires.
	tc.stopNode(followerID)

	// 1. Per-item fallback path: item 0 fails pre-WAL with ErrDuplicateItem,
	// item 1 is attempted and stalls with ErrMutationOutcomeUnknown, and
	// unattempted tail item 2 must receive a retryable non-unknown error via
	// enqueueBatchUnattemptedTailErr.
	fallbackReqWire, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{
		Header: ClientHeader{ShardID: sid, TableVersion: tbl.Version},
		Items: []stqueue.EnqueueReq{
			{Pointer: ptr0, GroupID: testBytes16(0x81), ItemID: []byte("dup-lead"), AtMS: nowMS, Payload: []byte("p0")},
			{Pointer: ptr0, GroupID: testBytes16(0x82), ItemID: []byte("unknown-1"), AtMS: nowMS, Payload: []byte("p1")},
			{Pointer: ptr0, GroupID: testBytes16(0x83), ItemID: []byte("unattempted-2"), AtMS: nowMS, Payload: []byte("p2")},
		},
	})
	require.NoError(t, err)

	shortCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	_, respBytes, err := tc.nodes[sr.Primary].HandleRPC(shortCtx, MsgQueueEnqueueBatch, fallbackReqWire)
	require.NoError(t, err)
	resp, err := DecodeQueueEnqueueBatchResp(respBytes)
	require.NoError(t, err)
	require.Equal(t, WireErrNone, resp.Err.Code)
	require.Len(t, resp.Results, 3)

	err0 := mapQueueClientErr(DecodeWireError(resp.Results[0].Err))
	err1 := mapQueueClientErr(DecodeWireError(resp.Results[1].Err))
	err2 := mapQueueClientErr(DecodeWireError(resp.Results[2].Err))

	require.ErrorIs(t, err0, stqueue.ErrDuplicateItem, "leading duplicate item 0 must report ErrDuplicateItem")
	require.ErrorIs(t, err1, stqueue.ErrMutationOutcomeUnknown, "attempted item 1 must report ErrMutationOutcomeUnknown")
	require.ErrorIs(t, err1, engine.ErrMutationOutcomeUnknown)
	require.Error(t, err2)
	require.False(t, errors.Is(err2, stqueue.ErrMutationOutcomeUnknown) || errors.Is(err2, engine.ErrMutationOutcomeUnknown),
		"unattempted tail item 2 must not report ErrMutationOutcomeUnknown (got %v)", err2)

	// 2. Atomic batch fast path: all items are staged in one WAL envelope, so
	// quorum timeout must report top-level ErrMutationOutcomeUnknown covering
	// the entire batch.
	atomicReqWire, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{
		Header: ClientHeader{ShardID: sid, TableVersion: tbl.Version},
		Items: []stqueue.EnqueueReq{
			{Pointer: ptr0, GroupID: testBytes16(0x84), ItemID: []byte("atomic-unknown-0"), AtMS: nowMS, Payload: []byte("a0")},
			{Pointer: ptr0, GroupID: testBytes16(0x85), ItemID: []byte("atomic-unknown-1"), AtMS: nowMS, Payload: []byte("a1")},
			{Pointer: ptr0, GroupID: testBytes16(0x86), ItemID: []byte("atomic-unknown-2"), AtMS: nowMS, Payload: []byte("a2")},
		},
	})
	require.NoError(t, err)

	shortCtx2, cancel2 := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel2()
	_, atomicRespBytes, err := tc.nodes[sr.Primary].HandleRPC(shortCtx2, MsgQueueEnqueueBatch, atomicReqWire)
	require.NoError(t, err)
	atomicResp, err := DecodeQueueEnqueueBatchResp(atomicRespBytes)
	require.NoError(t, err)
	atomicErr := mapQueueClientErr(DecodeWireError(atomicResp.Err))
	require.ErrorIs(t, atomicErr, stqueue.ErrMutationOutcomeUnknown)
	require.ErrorIs(t, atomicErr, engine.ErrMutationOutcomeUnknown)
}

func TestQueueEnqueueBatch_HandleRPCPooledBorrowedSliceClobber(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n-q-batch-borrow", Addr: "n-q-batch-borrow:9000", AZ: "az-a", BootID: "boot-qbb"},
		},
		RF:             1,
		NumQueueShards: 1,
	})
	require.NoError(t, err)
	qSID := tbl.QueueShardIDs[0]

	n, err := NewNode(NodeConfig{
		NodeID:                      "n-q-batch-borrow",
		Addr:                        "n-q-batch-borrow:9000",
		BootID:                      "boot-qbb",
		Clock:                       clk,
		Coordinator:                 coord,
		Transport:                   mt.Client("n-q-batch-borrow:9000"),
		WALFS:                       sim.NewSimFS(sim.NewRand(9311)),
		ShardFSFactory:              makeQueueSimShardFSFactory(9311),
		KeyTTL:                      time.Hour,
		ClaimTTL:                    time.Hour,
		QueueColdIndexMemTableBytes: 1 << 20,
		QueuePebbleFS:               vfs.NewMem(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	mt.Register("n-q-batch-borrow:9000", n.HandleRPC)

	require.NoError(t, n.ReconcileTable(ctx, tbl))
	rep := n.Replica(qSID)
	require.NotNil(t, rep)
	sent := rep.OnReportSent()
	rep.OnReportAck(sent, 30*time.Second, clk.NowMS())
	require.True(t, rep.IsOpen())

	ptr := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L1: testBytes16(0x01), L4: testBytes16(0x04)},
		BucketID: 1,
		KeyHash:  88,
	}

	items := []stqueue.EnqueueReq{
		{
			Pointer:        ptr,
			ItemID:         []byte("borrow-item-1"),
			GroupID:        testBytes16(0x31),
			AtMS:           clk.NowMS(),
			ConstraintKeys: []byte("ck-borrow-1"),
			Payload:        []byte("payload-borrow-immutable-1"),
			KeySample:      []byte("sample-borrow-1"),
		},
		{
			Pointer:        ptr,
			ItemID:         []byte("borrow-item-2"),
			GroupID:        testBytes16(0x32),
			AtMS:           clk.NowMS(),
			ConstraintKeys: []byte("ck-borrow-2"),
			Payload:        []byte("payload-borrow-immutable-2"),
			KeySample:      []byte("sample-borrow-2"),
		},
	}
	reqWire, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{
		Header: ClientHeader{ShardID: qSID, TableVersion: tbl.Version},
		Items:  items,
	})
	require.NoError(t, err)

	_, respBytes, respBP, rel, rpcErr := n.HandleRPCPooled(ctx, MsgQueueEnqueueBatch, reqWire)
	require.NoError(t, rpcErr)
	decResp, decErr := DecodeQueueEnqueueBatchResp(respBytes)
	if respBP != nil && rel != nil {
		rel(respBP)
	}
	require.NoError(t, decErr)
	require.Equal(t, WireErrNone, decResp.Err.Code)
	require.Len(t, decResp.Results, len(items))

	// Immediately clobber every byte of reqWire to simulate pooled receive-buffer reuse.
	for i := range reqWire {
		reqWire[i] = 0xAA
	}

	// Read back every item and verify ItemID, ConstraintKeys, and Payload were copied cleanly.
	qg := n.QueueGroup(qSID)
	for i, want := range items {
		got, gErr := queueGroupGetTestItem(ctx, t, tbl, qg, ptr.Scope.L4, decResp.Results[i].ItemIDHash)
		require.NoError(t, gErr, "GetItem[%d]", i)
		require.Equal(t, want.ItemID, got.ItemID)
		require.Equal(t, want.ConstraintKeys, got.ConstraintKeys)
		require.Equal(t, want.Payload, got.Payload)
	}
}

func TestQueueEnqueueBatch_MetricsRecording(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n-q-batch-metrics", Addr: "n-q-batch-metrics:9000", AZ: "az-a", BootID: "boot-qbm"},
		},
		RF:             1,
		NumQueueShards: 1,
	})
	require.NoError(t, err)
	qSID := tbl.QueueShardIDs[0]

	n, err := NewNode(NodeConfig{
		NodeID:                      "n-q-batch-metrics",
		Addr:                        "n-q-batch-metrics:9000",
		BootID:                      "boot-qbm",
		Clock:                       clk,
		Coordinator:                 coord,
		Transport:                   mt.Client("n-q-batch-metrics:9000"),
		WALFS:                       sim.NewSimFS(sim.NewRand(9301)),
		ShardFSFactory:              makeQueueSimShardFSFactory(9300),
		KeyTTL:                      time.Hour,
		ClaimTTL:                    time.Hour,
		QueueColdIndexMemTableBytes: 1 << 20,
		QueuePebbleFS:               vfs.NewMem(),
		TopKSampleRate:              1,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	mt.Register("n-q-batch-metrics:9000", n.HandleRPC)

	require.NoError(t, n.ReconcileTable(ctx, tbl))
	rep := n.Replica(qSID)
	require.NotNil(t, rep)
	sent := rep.OnReportSent()
	rep.OnReportAck(sent, 30*time.Second, clk.NowMS())
	require.True(t, rep.IsOpen())

	n.FlushMetrics(ctx, true)
	baseBatchOK, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_enqueue_batch", "status": "ok", "shard_kind": "queue"})
	baseBatchInvalid, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_enqueue_batch", "status": "invalid_arg", "shard_kind": "queue"})
	baseBatchDur, _ := clusterHistCount(t, "inngest_statestore_op_duration", map[string]string{"op": "queue_enqueue_batch", "shard_kind": "queue"})
	baseWriteBytes, _ := clusterMetricValue(t, "inngest_statestore_payload_bytes_total", map[string]string{"shard_kind": "queue", "direction": "write"})

	ptr := stqueue.PointerKey{
		Scope: stqueue.ScopePath{
			L1: testBytes16(0x01),
			L4: testBytes16(0x04),
		},
		BucketID: 1,
		KeyHash:  77,
	}
	payload := bytes.Repeat([]byte("b"), 512)
	reqWire, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{
		Header: ClientHeader{ShardID: qSID, TableVersion: tbl.Version},
		Items: []stqueue.EnqueueReq{
			{Pointer: ptr, ItemID: []byte("m-1"), GroupID: testBytes16(0x10), AtMS: clk.NowMS(), Payload: payload},
			{Pointer: ptr, ItemID: []byte("m-2"), GroupID: testBytes16(0x20), AtMS: clk.NowMS(), Payload: payload},
		},
	})
	require.NoError(t, err)

	respID, respBytes, err := n.HandleRPC(ctx, MsgQueueEnqueueBatch, reqWire)
	require.NoError(t, err)
	require.Equal(t, MsgQueueEnqueueBatch, respID)
	decResp, err := DecodeQueueEnqueueBatchResp(respBytes)
	require.NoError(t, err)
	require.Equal(t, WireErrNone, decResp.Err.Code)
	require.Len(t, decResp.Results, 2)

	// Malformed payload increments invalid_arg status for queue_enqueue_batch.
	_, badRespBytes, err := n.HandleRPC(ctx, MsgQueueEnqueueBatch, []byte{0xff})
	require.NoError(t, err)
	badResp, err := DecodeQueueEnqueueBatchResp(badRespBytes)
	require.NoError(t, err)
	require.NotEqual(t, WireErrNone, badResp.Err.Code)

	n.FlushMetrics(ctx, true)
	gotBatchOK, ok := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_enqueue_batch", "status": "ok", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotBatchOK-baseBatchOK)

	gotBatchInvalid, ok := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_enqueue_batch", "status": "invalid_arg", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotBatchInvalid-baseBatchInvalid)

	gotBatchDur, ok := clusterHistCount(t, "inngest_statestore_op_duration", map[string]string{"op": "queue_enqueue_batch", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, uint64(2), gotBatchDur-baseBatchDur)

	gotWriteBytes, ok := clusterMetricValue(t, "inngest_statestore_payload_bytes_total", map[string]string{"shard_kind": "queue", "direction": "write"})
	require.True(t, ok)
	require.Greater(t, gotWriteBytes-baseWriteBytes, int64(2*len(payload)))
}
