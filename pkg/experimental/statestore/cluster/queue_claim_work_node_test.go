package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

func TestQueueClaimWorkNodeCodecRoundTrip(t *testing.T) {
	hdr := ClientHeader{ShardID: 0, Epoch: 0, TableVersion: 41}
	ptr := testQueuePointer(17)
	ownerID := testBytes16(0x61)
	gid := testBytes16(0x72)
	itemHash := stqueue.HashItemID([]byte("cwn-codec-item"))

	reqCases := []struct {
		name string
		in   QueueClaimWorkNodeReq
	}{
		{
			name: "with_shard_filter",
			in: QueueClaimWorkNodeReq{
				Header: hdr,
				Req: stqueue.ClaimWorkNodeReq{
					OwnerID:     ownerID,
					Seq:         987654,
					ClientID:    "cwn-scanner-1",
					MaxItems:    16,
					LeaseTTLMS:  2_000,
					Provisional: true,
					LookaheadMS: 120,
					MaxWait:     4_500 * time.Millisecond,
					ShardIDs:    []uint32{10, 12, 15},
				},
			},
		},
		{
			name: "all_shards_empty_filter",
			in: QueueClaimWorkNodeReq{
				Header: hdr,
				Req: stqueue.ClaimWorkNodeReq{
					OwnerID:     ownerID,
					Seq:         1,
					ClientID:    "cwn-all",
					MaxItems:    4,
					LeaseTTLMS:  2_000,
					Provisional: true,
					MaxWait:     time.Second,
				},
			},
		},
	}

	for _, tc := range reqCases {
		t.Run("req/"+tc.name, func(t *testing.T) {
			b, err := EncodeQueueClaimWorkNodeReq(tc.in)
			require.NoError(t, err)
			got, err := DecodeQueueClaimWorkNodeReq(b)
			require.NoError(t, err)
			require.True(t, reflect.DeepEqual(got, tc.in), "got=%+v want=%+v", got, tc.in)
			assertTruncatedAndTrailing(t, "QueueClaimWorkNodeReq/"+tc.name, b, DecodeQueueClaimWorkNodeReq)
		})
	}

	// Verify MaxWaitMS overflow and implausible ShardIDs count are rejected cleanly.
	baseReqBytes, err := EncodeQueueClaimWorkNodeReq(reqCases[1].in)
	require.NoError(t, err)
	corruptMaxWait := append([]byte(nil), baseReqBytes...)
	maxWaitOff := len(corruptMaxWait) - 4 - 8 // MaxWaitMS sits right before ShardIDs count (4)
	binary.LittleEndian.PutUint64(corruptMaxWait[maxWaitOff:maxWaitOff+8], math.MaxInt64)
	_, err = DecodeQueueClaimWorkNodeReq(corruptMaxWait)
	require.ErrorIs(t, err, ErrInvalidMessage)

	corruptCount := append([]byte(nil), baseReqBytes...)
	binary.LittleEndian.PutUint32(corruptCount[len(corruptCount)-4:], 999999)
	_, err = DecodeQueueClaimWorkNodeReq(corruptCount)
	require.ErrorIs(t, err, ErrInvalidMessage)

	respCases := []struct {
		name string
		in   QueueClaimWorkNodeResp
	}{
		{
			name: "items",
			in: QueueClaimWorkNodeResp{
				Resp: stqueue.ClaimWorkNodeResp{
					ShardID:           12,
					NextWakeMS:        1766000020000,
					PrimaryShardCount: 8,
					Resp: stqueue.ClaimWorkResp{
						Pointer: ptr,
						Items: []stqueue.ClaimedItem{
							{
								Pointer:             ptr,
								ItemID:              []byte("cwn-codec-item"),
								ItemIDHash:          itemHash,
								GroupID:             gid,
								AtMS:                1766000011000,
								EnqueueLSN:          33,
								Flags:               0x0013,
								ConstraintKeys:      []byte("ck-cwn"),
								Payload:             []byte("cwn-payload"),
								LeaseToken:          (uint64(12) << 44) | 7,
								LeaseExpiresAtMS:    1766000013000,
								ClientID:            "cwn-scanner-1",
								Provisional:         true,
								Attempt:             2,
								ScavengeCount:       1,
								ProvisionalExpiries: 1,
								SystemLatencyMS:     5,
								SojournLatencyMS:    11,
							},
						},
						RemainingCount: 5,
						NextAtMS:       1766000019000,
						Priority:       250,
					},
				},
			},
		},
		{
			name: "empty_drained",
			in: QueueClaimWorkNodeResp{
				Resp: stqueue.ClaimWorkNodeResp{
					ShardID:           0,
					NextWakeMS:        0,
					PrimaryShardCount: 0,
				},
			},
		},
		{
			name: "limit_exceeded",
			in:   QueueClaimWorkNodeResp{Err: EncodeWireError(statestore.ErrLimitExceeded)},
		},
	}

	for _, tc := range respCases {
		t.Run("resp/"+tc.name, func(t *testing.T) {
			b, encErr := EncodeQueueClaimWorkNodeResp(tc.in)
			require.NoError(t, encErr)
			got, decErr := DecodeQueueClaimWorkNodeResp(b)
			require.NoError(t, decErr)
			require.True(t, reflect.DeepEqual(got, tc.in), "got=%+v want=%+v", got, tc.in)
			assertTruncatedAndTrailing(t, "QueueClaimWorkNodeResp/"+tc.name, b, DecodeQueueClaimWorkNodeResp)
		})
	}
}

type singleNodeQueueHarness struct {
	t      *testing.T
	clk    sys.Clock
	coord  *MemCoordinator
	mt     *MemTransport
	node   *Node
	client *Client
	shards []uint32
	nodeID string
}

func newSingleNodeMultiShardQueueHarness(
	t *testing.T,
	clk sys.Clock,
	numShards int,
	claimWorkLimit int,
) *singleNodeQueueHarness {
	t.Helper()
	ctx := context.Background()
	if clk == nil {
		clk = sys.NewRealClock()
	}
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	nodeID := "n-cwn-1"
	addr := "n-cwn-1:9000"
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: nodeID, Addr: addr, AZ: "az-a", BootID: "boot-cwn"},
		},
		RF:             1,
		NumQueueShards: numShards,
	})
	require.NoError(t, err)
	require.Len(t, tbl.QueueShardIDs, numShards)

	n, err := NewNode(NodeConfig{
		NodeID:               nodeID,
		Addr:                 addr,
		BootID:               "boot-cwn",
		Clock:                clk,
		Coordinator:          coord,
		Transport:            mt.Client(addr),
		WALFS:                sim.NewSimFS(sim.NewRand(7701)),
		ShardFSFactory:       makeQueueSimShardFSFactory(7700),
		KeyTTL:               time.Hour,
		QueueUseMemCold:      true,
		QueueUseMemColdIndex: true,
		QueueLeaderInterval:  25 * time.Millisecond,
		QueueMaintInterval:   time.Hour,
		ClaimWorkLimit:       claimWorkLimit,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	mt.Register(addr, n.HandleRPC)

	require.NoError(t, n.ReconcileTable(ctx, tbl))
	for _, sid := range tbl.QueueShardIDs {
		rep := n.Replica(sid)
		require.NotNil(t, rep)
		sent := rep.OnReportSent()
		rep.OnReportAck(sent, 5*time.Minute, clk.NowMS())
		require.True(t, rep.IsOpen(), "shard %d should be open primary", sid)
	}
	// Wait for ReadyHub resync to settle on every shard.
	waitCondReal(t, 5*time.Second, "all shards readyHub resynced", func() bool {
		for _, sid := range tbl.QueueShardIDs {
			qs := n.QueueGroup(sid)
			if qs == nil || qs.ReadyHub().IsResyncing() {
				return false
			}
		}
		return true
	})

	cli, err := NewClient(ClientConfig{
		Transport:    mt.Client("cwn-client"),
		Coordinator:  coord,
		Clock:        clk,
		MaxRetries:   6,
		RetryBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)

	return &singleNodeQueueHarness{
		t:      t,
		clk:    clk,
		coord:  coord,
		mt:     mt,
		node:   n,
		client: cli,
		shards: append([]uint32(nil), tbl.QueueShardIDs...),
		nodeID: nodeID,
	}
}

func waitCondReal(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func (h *singleNodeQueueHarness) pointerForShard(shardID uint32, salt uint64) stqueue.PointerKey {
	h.t.Helper()
	tbl := h.coord.Table()
	for i := uint64(0); i < 100_000; i++ {
		var l4 [16]byte
		binary.LittleEndian.PutUint64(l4[0:8], salt)
		binary.LittleEndian.PutUint64(l4[8:16], i)
		if sr, ok := tbl.RouteQueueGroup(l4); ok && sr.ShardID == shardID {
			return stqueue.PointerKey{
				Scope:    stqueue.ScopePath{L4: l4},
				BucketID: 1,
				KeyHash:  salt ^ i,
			}
		}
	}
	h.t.Fatalf("failed to find L4 scope routing to shard %d", shardID)
	return stqueue.PointerKey{}
}

func (h *singleNodeQueueHarness) enqueueOnShard(ctx context.Context, shardID uint32, salt uint64, itemID string, atMS int64) stqueue.PointerKey {
	h.t.Helper()
	ptr := h.pointerForShard(shardID, salt)
	_, err := h.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte(itemID),
		GroupID: ptr.Scope.L4,
		AtMS:    atMS,
		Payload: []byte("payload-" + itemID),
	})
	require.NoError(h.t, err)
	return ptr
}

func TestClaimWorkNode_ImmediateAndLongPollWake(t *testing.T) {
	ctx := context.Background()
	h := newSingleNodeMultiShardQueueHarness(t, sys.NewRealClock(), 8, 128)

	// 1. Immediate claim: work only on shard index 3 out of 8 returns shard[3] immediately.
	targetImmediate := h.shards[3]
	h.enqueueOnShard(ctx, targetImmediate, 0x1003, "imm-s3-1", h.clk.NowMS())

	resp, err := h.client.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
		ClientID: "worker-imm",
		MaxItems: 4,
		MaxWait:  2 * time.Second,
	})
	require.NoError(t, err)
	require.Equal(t, targetImmediate, resp.ShardID)
	require.Equal(t, uint32(8), resp.PrimaryShardCount)
	require.Len(t, resp.Resp.Items, 1)
	require.Equal(t, "imm-s3-1", string(resp.Resp.Items[0].ItemID))

	// 2. Long-poll wake: park 1 RPC watching all 8 primaries, enqueue on shard index 7 -> wakes immediately.
	targetWake := h.shards[7]
	type claimOut struct {
		resp stqueue.ClaimWorkNodeResp
		err  error
	}
	resCh := make(chan claimOut, 1)
	go func() {
		r, e := h.client.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
			ClientID: "worker-park",
			MaxItems: 4,
			MaxWait:  5 * time.Second,
		})
		resCh <- claimOut{resp: r, err: e}
	}()

	waitCondReal(t, 2*time.Second, "ClaimWorkNode waiter parked", func() bool {
		return h.node.ClaimWorkNodeWaiters() == 1
	})

	start := time.Now()
	h.enqueueOnShard(ctx, targetWake, 0x1007, "wake-s7-1", h.clk.NowMS())

	select {
	case out := <-resCh:
		require.NoError(t, out.err)
		require.Equal(t, targetWake, out.resp.ShardID)
		require.Len(t, out.resp.Resp.Items, 1)
		require.Equal(t, "wake-s7-1", string(out.resp.Resp.Items[0].ItemID))
		require.Less(t, time.Since(start), time.Second, "parked ClaimWorkNode should wake promptly on shard 7 enqueue")
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ClaimWorkNode wake on shard 7")
	}

	waitCondReal(t, time.Second, "waiters drained back to 0", func() bool {
		return h.node.ClaimWorkNodeWaiters() == 0
	})
}

func TestClaimWorkNode_100ConcurrentWaiters_BoundedGoroutinesAndNoWakeStorm(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		numShards  = 16
		numWaiters = 100
	)
	h := newSingleNodeMultiShardQueueHarness(t, sys.NewRealClock(), numShards, 256)

	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()

	type claimOut struct {
		idx  int
		resp stqueue.ClaimWorkNodeResp
		err  error
	}
	resCh := make(chan claimOut, numWaiters)
	var wg sync.WaitGroup
	for i := range numWaiters {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			// keep reservations live through the burst.  an expired lease
			// can return the same item to another waiter during this test.
			r, err := h.client.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
				ClientID:   fmt.Sprintf("w-%03d", idx),
				MaxItems:   1,
				MaxWait:    10 * time.Second,
				LeaseTTLMS: 30_000,
			})
			resCh <- claimOut{idx: idx, resp: r, err: err}
		}(i)
	}

	waitCondReal(t, 5*time.Second, "all 100 ClaimWorkNode waiters parked", func() bool {
		return h.node.ClaimWorkNodeWaiters() == numWaiters
	})

	// Verify O(waiters) goroutines — NOT O(waiters * shards) = 1600!
	// Even with caller goroutines + MemTransport RPC handler goroutines (~2*numWaiters),
	// total delta must stay far below numWaiters * numShards.
	parkedGoroutines := runtime.NumGoroutine()
	deltaG := parkedGoroutines - baseGoroutines
	require.Less(t, deltaG, numWaiters*4,
		"expected O(waiters) goroutines for 100 parked RPCs over 16 shards, got delta=%d (would be >=%d with per-shard fanout)",
		deltaG, numWaiters*numShards)

	// commit and apply can each wake one worker.  the second worker
	// must park again because only one can claim the item.
	before := h.node.queueWakeHub.Snapshot(nil)
	h.enqueueOnShard(ctx, h.shards[11], 0x2011, "single-storm-check", h.clk.NowMS())
	select {
	case out := <-resCh:
		require.NoError(t, out.err)
		require.Equal(t, h.shards[11], out.resp.ShardID)
		require.Len(t, out.resp.Resp.Items, 1)
		require.Equal(t, "single-storm-check", string(out.resp.Resp.Items[0].ItemID))
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for single item claim")
	}
	require.GreaterOrEqual(t, h.node.ClaimWorkNodeWaiters(), numWaiters-2)
	waitCondReal(t, 2*time.Second, "remaining 99 ClaimWorkNode waiters parked", func() bool {
		return h.node.ClaimWorkNodeWaiters() == numWaiters-1
	})
	require.LessOrEqual(t, h.node.queueWakeHub.Snapshot(nil).globalSeq-before.globalSeq, uint64(2))
	require.Empty(t, resCh)

	// Enqueue 99 more items spread across all 16 shards -> all remaining 99 waiters claim unique items!
	for i := range numWaiters - 1 {
		sid := h.shards[i%numShards]
		h.enqueueOnShard(ctx, sid, uint64(0x3000+i), fmt.Sprintf("burst-%03d", i), h.clk.NowMS())
	}

	seen := make(map[string]bool, numWaiters)
	seen["single-storm-check"] = true
	deadline := time.After(10 * time.Second)
	for len(seen) < numWaiters {
		select {
		case out := <-resCh:
			require.NoError(t, out.err)
			require.Len(t, out.resp.Resp.Items, 1)
			id := string(out.resp.Resp.Items[0].ItemID)
			require.False(t, seen[id], "duplicate claim for %s", id)
			seen[id] = true
		case <-deadline:
			t.Fatalf("timed out draining burst: claimed %d/%d", len(seen), numWaiters)
		}
	}
	wg.Wait()
	require.Zero(t, h.node.ClaimWorkNodeWaiters())
	require.Zero(t, h.node.ClaimWorkActive())
	require.Zero(t, h.node.ClaimWorkLimitRejected())
}

func TestClaimWorkNode_FutureDeferredWakeAccuracy(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
	h := newSingleNodeMultiShardQueueHarness(t, clk, 8, 64)

	nowMS := clk.NowMS()
	// Enqueue far-future item on shard 2 (+5000ms) and nearer future item on shard 5 (+200ms).
	h.enqueueOnShard(ctx, h.shards[2], 0x4002, "future-far", nowMS+5000)
	h.enqueueOnShard(ctx, h.shards[5], 0x4005, "future-near", nowMS+200)

	type claimOut struct {
		resp stqueue.ClaimWorkNodeResp
		err  error
	}
	resCh := make(chan claimOut, 1)
	go func() {
		r, e := h.client.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
			ClientID: "worker-future",
			MaxItems: 1,
			MaxWait:  5 * time.Second,
		})
		resCh <- claimOut{resp: r, err: e}
	}()

	waitCondReal(t, 2*time.Second, "future ClaimWorkNode waiter parked", func() bool {
		return h.node.ClaimWorkNodeWaiters() == 1
	})

	// Advance SimClock by 100ms -> not due yet, must remain parked!
	clk.Advance(100 * time.Millisecond)
	time.Sleep(15 * time.Millisecond)
	select {
	case out := <-resCh:
		t.Fatalf("unexpected early wake before +200ms: resp=%+v err=%v", out.resp, out.err)
	default:
	}

	// Advance SimClock another 105ms (total +205ms) -> wakes at earliest minAtMS on shard 5 with NO new enqueue!
	clk.Advance(105 * time.Millisecond)
	select {
	case out := <-resCh:
		require.NoError(t, out.err)
		require.Equal(t, h.shards[5], out.resp.ShardID)
		require.Len(t, out.resp.Resp.Items, 1)
		require.Equal(t, "future-near", string(out.resp.Resp.Items[0].ItemID))
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for future deferred wake on shard 5")
	}
}

func TestClaimWorkNode_DynamicTopology_Filter_Promote_StepDown_Close(t *testing.T) {
	ctx := context.Background()
	h := newSingleNodeMultiShardQueueHarness(t, sys.NewRealClock(), 4, 64)

	// 1. ShardIDs filter: enqueue on shard 0, watch ONLY shard 2 -> returns empty without claiming shard 0.
	h.enqueueOnShard(ctx, h.shards[0], 0x5000, "filtered-s0", h.clk.NowMS())
	resp, err := h.client.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
		ClientID: "worker-filter",
		MaxItems: 1,
		MaxWait:  0,
		ShardIDs: []uint32{h.shards[2]},
	})
	require.NoError(t, err)
	require.Empty(t, resp.Resp.Items)
	require.Equal(t, uint32(0), resp.ShardID)
	require.Equal(t, uint32(1), resp.PrimaryShardCount)

	// Watching non-existent shard returns PrimaryShardCount == 0 immediately.
	respMissing, err := h.client.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
		ClientID: "worker-missing",
		MaxItems: 1,
		MaxWait:  5 * time.Second,
		ShardIDs: []uint32{99999},
	})
	require.NoError(t, err)
	require.Empty(t, respMissing.Resp.Items)
	require.Equal(t, uint32(0), respMissing.PrimaryShardCount)

	// Drain the item on shard 0 so all shards are idle.
	resp0, err := h.client.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
		ClientID: "worker-filter",
		MaxItems: 1,
		MaxWait:  0,
		ShardIDs: []uint32{h.shards[0]},
	})
	require.NoError(t, err)
	require.Equal(t, h.shards[0], resp0.ShardID)
	require.Len(t, resp0.Resp.Items, 1)

	// 2. Step-down / fence on filtered shard wakes parked waiter and returns PrimaryShardCount == 0.
	stepDownShard := h.shards[3]
	resCh := make(chan struct {
		resp stqueue.ClaimWorkNodeResp
		err  error
	}, 1)
	go func() {
		r, e := h.client.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
			ClientID: "worker-stepdown",
			MaxItems: 1,
			MaxWait:  5 * time.Second,
			ShardIDs: []uint32{stepDownShard},
		})
		resCh <- struct {
			resp stqueue.ClaimWorkNodeResp
			err  error
		}{r, e}
	}()
	waitCondReal(t, 2*time.Second, "step-down waiter parked", func() bool {
		return h.node.ClaimWorkNodeWaiters() == 1
	})

	// Fence shard 3 (simulating primary step-down).
	h.node.QueueGroup(stepDownShard).Fence()
	select {
	case out := <-resCh:
		require.NoError(t, out.err)
		require.Empty(t, out.resp.Resp.Items)
		require.Equal(t, uint32(0), out.resp.PrimaryShardCount)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for fenced/stepped-down ClaimWorkNode waiter to unblock")
	}

	// 3. Primary promote/open wakes parked waiter watching all shards!
	// Unfence shard 3 back to primary after parking a waiter on all shards.
	promoteCh := make(chan struct {
		resp stqueue.ClaimWorkNodeResp
		err  error
	}, 1)
	go func() {
		r, e := h.client.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
			ClientID: "worker-promote",
			MaxItems: 1,
			MaxWait:  5 * time.Second,
		})
		promoteCh <- struct {
			resp stqueue.ClaimWorkNodeResp
			err  error
		}{r, e}
	}()
	waitCondReal(t, 2*time.Second, "promote waiter parked", func() bool {
		return h.node.ClaimWorkNodeWaiters() == 1
	})

	// Re-open shard 3 as primary (triggering OnPrimaryOpen + ReadyHub resync) and enqueue an item on shard 3.
	rep3 := h.node.Replica(stepDownShard)
	qs3 := h.node.QueueGroup(stepDownShard)
	qs3.Unfence(rep3.term + 1)
	h.node.queueWakeHub.NotifyTopologyChange(stepDownShard)
	waitCondReal(t, 2*time.Second, "shard 3 readyHub resynced", func() bool {
		return !qs3.ReadyHub().IsResyncing()
	})
	h.enqueueOnShard(ctx, stepDownShard, 0x5003, "after-promote-s3", h.clk.NowMS())

	select {
	case out := <-promoteCh:
		require.NoError(t, out.err)
		require.Equal(t, stepDownShard, out.resp.ShardID)
		require.Len(t, out.resp.Resp.Items, 1)
		require.Equal(t, "after-promote-s3", string(out.resp.Resp.Items[0].ItemID))
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for newly promoted shard 3 to wake parked ClaimWorkNode waiter")
	}

	// 4. Node.Close unblocks parked waiter cleanly with ErrClosed.
	closeCh := make(chan error, 1)
	go func() {
		_, e := h.client.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
			ClientID: "worker-close",
			MaxItems: 1,
			MaxWait:  5 * time.Second,
		})
		closeCh <- e
	}()
	waitCondReal(t, 2*time.Second, "close waiter parked", func() bool {
		return h.node.ClaimWorkNodeWaiters() == 1
	})
	require.NoError(t, h.node.Close())
	select {
	case err := <-closeCh:
		require.Error(t, err)
		require.True(t, errors.Is(err, stqueue.ErrClosed) || errors.Is(err, ErrReplicaClosed),
			"expected ErrClosed after Node.Close, got %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for parked ClaimWorkNode to unblock on Node.Close")
	}
}

func TestClaimWorkNode_RoundRobinFairness(t *testing.T) {
	ctx := context.Background()
	const (
		numShards     = 8
		itemsPerShard = 8
	)
	h := newSingleNodeMultiShardQueueHarness(t, sys.NewRealClock(), numShards, 64)

	// Enqueue itemsPerShard independent pointers on EVERY shard.
	for sIdx, sid := range h.shards {
		for j := range itemsPerShard {
			h.enqueueOnShard(ctx, sid, uint64(0x6000+sIdx*100+j), fmt.Sprintf("fair-s%d-%d", sIdx, j), h.clk.NowMS())
		}
	}

	// Claim the first 24 items (out of 64) and verify higher-numbered shards are NOT starved.
	counts := make(map[uint32]int, numShards)
	for i := range 24 {
		resp, err := h.client.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
			ClientID: fmt.Sprintf("fair-w-%d", i),
			MaxItems: 1,
			MaxWait:  0,
		})
		require.NoError(t, err)
		require.Len(t, resp.Resp.Items, 1)
		counts[resp.ShardID]++
	}
	for _, sid := range h.shards {
		require.GreaterOrEqual(t, counts[sid], 1, "shard %d starved under round-robin fairness; counts=%v", sid, counts)
	}
}

type claimWorkNodeDropOnceTransport struct {
	inner RPCTransport

	mu              sync.Mutex
	calls           int
	usedControlLane bool
	firstResp       QueueClaimWorkNodeResp
}

func (tr *claimWorkNodeDropOnceTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID == MsgQueueClaimWorkNode {
		tr.mu.Lock()
		tr.usedControlLane = true
		tr.mu.Unlock()
	}
	return tr.inner.Call(ctx, addr, msgID, payload)
}

func (tr *claimWorkNodeDropOnceTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID != MsgQueueClaimWorkNode {
		return tr.inner.CallBulk(ctx, addr, msgID, payload)
	}
	respID, respBytes, err := tr.inner.CallBulk(ctx, addr, msgID, payload)
	if err != nil {
		return respID, respBytes, err
	}
	tr.mu.Lock()
	tr.calls++
	n := tr.calls
	if n == 1 {
		decoded, decErr := DecodeQueueClaimWorkNodeResp(respBytes)
		if decErr == nil {
			tr.firstResp = decoded
		}
		tr.mu.Unlock()
		return 0, nil, io.EOF // simulate dropped reply after server commit
	}
	tr.mu.Unlock()
	return respID, respBytes, nil
}

func TestClaimWorkNode_IdempotentReplayAndAdmissionLimit(t *testing.T) {
	ctx := context.Background()
	h := newSingleNodeMultiShardQueueHarness(t, sys.NewRealClock(), 4, 2)

	// 1. Replay deduplication on dropped reply: drop first reply, client retries with same nonce and gets identical lease token!
	h.enqueueOnShard(ctx, h.shards[2], 0x7002, "replay-item-1", h.clk.NowMS())
	h.enqueueOnShard(ctx, h.shards[2], 0x7003, "replay-item-2", h.clk.NowMS())

	dropTr := &claimWorkNodeDropOnceTransport{inner: h.mt.Client("drop-client")}
	replayCli, err := NewClient(ClientConfig{
		Transport:    dropTr,
		Coordinator:  h.coord,
		Clock:        h.clk,
		MaxRetries:   5,
		RetryBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)

	got, err := replayCli.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
		ClientID: "replay-worker",
		MaxItems: 1,
		MaxWait:  2 * time.Second,
	})
	require.NoError(t, err)
	require.False(t, dropTr.usedControlLane, "MsgQueueClaimWorkNode must always use CallBulk")
	require.Equal(t, 2, dropTr.calls, "expected 1 dropped attempt + 1 replay hit attempt")
	require.Equal(t, dropTr.firstResp.Resp.ShardID, got.ShardID)
	require.Len(t, got.Resp.Items, 1)
	require.Equal(t, dropTr.firstResp.Resp.Resp.Items[0].ItemID, got.Resp.Items[0].ItemID)
	require.Equal(t, dropTr.firstResp.Resp.Resp.Items[0].LeaseToken, got.Resp.Items[0].LeaseToken)

	// Claim the second item to prove it was NOT double-claimed during replay.
	got2, err := h.client.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
		ClientID: "replay-worker-2",
		MaxItems: 1,
		MaxWait:  0,
	})
	require.NoError(t, err)
	require.Len(t, got2.Resp.Items, 1)
	require.NotEqual(t, string(got.Resp.Items[0].ItemID), string(got2.Resp.Items[0].ItemID))

	// 2. ClaimWorkLimit admission control (limit = 2): park 2 RPCs, 3rd direct RPC rejected with ErrLimitExceeded.
	parkCtx, parkCancel := context.WithCancel(ctx)
	defer parkCancel()
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = h.client.QueueClaimWorkNode(parkCtx, h.nodeID, stqueue.ClaimWorkNodeReq{
				ClientID: fmt.Sprintf("limit-park-%d", idx),
				MaxItems: 1,
				MaxWait:  5 * time.Second,
			})
		}(i)
	}
	waitCondReal(t, 2*time.Second, "2 ClaimWorkNode RPCs admitted and parked", func() bool {
		return h.node.ClaimWorkActive() == 2 && h.node.ClaimWorkNodeWaiters() == 2
	})

	rawReq, err := EncodeQueueClaimWorkNodeReq(QueueClaimWorkNodeReq{
		Header: ClientHeader{TableVersion: h.coord.Table().Version},
		Req: stqueue.ClaimWorkNodeReq{
			ClientID: "limit-reject",
			MaxItems: 1,
			MaxWait:  0,
		},
	})
	require.NoError(t, err)
	respID, respBytes, err := h.node.HandleRPC(ctx, MsgQueueClaimWorkNode, rawReq)
	require.NoError(t, err)
	require.Equal(t, MsgQueueClaimWorkNode, respID)
	wireResp, err := DecodeQueueClaimWorkNodeResp(respBytes)
	require.NoError(t, err)
	require.ErrorIs(t, DecodeWireError(wireResp.Err), statestore.ErrLimitExceeded)
	require.Equal(t, uint64(1), h.node.ClaimWorkLimitRejected())

	parkCancel()
	wg.Wait()
	require.Zero(t, h.node.ClaimWorkActive())
}

// Verifies:
// (a) ClaimWorkNode does not re-scan shard replay caches across spurious wakeups
//     when topology (topoSeq) is unchanged;
// (b) ClaimWorkNode re-checks replay caches when topoSeq advances; and
// (c) Concurrent MsgQueueClaimWork and ClaimWorkNode sharing the same
//     (OwnerID, Seq) nonce serialize cleanly via AcquireNonce without claiming
//     duplicate items.
func TestClaimWorkNode_ReplayLookupGatingAndConcurrentMsgQueueClaimWork(t *testing.T) {
	ctx := context.Background()
	h := newSingleNodeMultiShardQueueHarness(t, sys.NewRealClock(), 2, 16)

	// Part 1: topoSeq-gated replay.Lookup skip & re-check.
	owner := testBytes16(0xA7)
	nonceKey := queueengine.ClaimWorkNonceKey{OwnerID: owner, Seq: 42}
	rawReq, err := EncodeQueueClaimWorkNodeReq(QueueClaimWorkNodeReq{
		Header: ClientHeader{TableVersion: h.coord.Table().Version},
		Req: stqueue.ClaimWorkNodeReq{
			OwnerID:  owner,
			Seq:      42,
			ClientID: "topo-replay-worker",
			MaxItems: 1,
			MaxWait:  4 * time.Second,
		},
	})
	require.NoError(t, err)

	type nodeRes struct {
		resp stqueue.ClaimWorkNodeResp
		err  error
	}
	resCh := make(chan nodeRes, 1)
	go func() {
		_, b, rpcErr := h.node.HandleRPC(ctx, MsgQueueClaimWorkNode, rawReq)
		if rpcErr != nil {
			resCh <- nodeRes{err: rpcErr}
			return
		}
		wire, decErr := DecodeQueueClaimWorkNodeResp(b)
		if decErr != nil {
			resCh <- nodeRes{err: decErr}
			return
		}
		resCh <- nodeRes{resp: wire.Resp, err: DecodeWireError(wire.Err)}
	}()

	waitCondReal(t, 2*time.Second, "ClaimWorkNode parked on wake hub", func() bool {
		return h.node.ClaimWorkNodeWaiters() == 1
	})

	// Inject a replay entry directly AFTER iteration 0 already ran and parked.
	ms0 := h.node.mountedShardFast(h.shards[0])
	require.NotNil(t, ms0)
	nowMS := h.clk.NowMS()
	pid0, ep0 := queueGroupPrimaryPart(t, ms0.queueGroup)
	injectedResp := stqueue.ClaimWorkResp{
		Items: []stqueue.ClaimedItem{{
			ItemID:       []byte("injected-replay-item"),
			LeaseToken:   9999,
			LogicalToken: stqueue.LogicalLeaseToken{PartitionID: pid0, OwnershipEpoch: ep0, Token: 9999},
		}},
	}
	ms0.queueGroup.ClaimWorkReplay().Record(nonceKey, injectedResp, nowMS+60_000, nowMS)

	// Trigger multiple readiness wakeups WITHOUT changing topoSeq: the parked
	// ClaimWorkNode must NOT re-scan replay.Lookup and must re-park.
	for range 3 {
		h.node.queueWakeHub.SignalShard(h.shards[0], 1)
		time.Sleep(15 * time.Millisecond)
	}
	select {
	case got := <-resCh:
		t.Fatalf("ClaimWorkNode unexpectedly re-scanned replay cache on non-topology wakeup: %+v", got)
	default:
	}

	// Now signal a topology change (bumps topoSeq): ClaimWorkNode MUST re-scan
	// replay caches and immediately return the injected cached response!
	h.node.queueWakeHub.NotifyTopologyChange(h.shards[0])
	select {
	case got := <-resCh:
		require.NoError(t, got.err)
		require.Equal(t, h.shards[0], got.resp.ShardID)
		require.Len(t, got.resp.Resp.Items, 1)
		require.Equal(t, uint64(9999), got.resp.Resp.Items[0].LeaseToken)
	case <-time.After(2 * time.Second):
		t.Fatal("ClaimWorkNode did not re-check replay cache after topology change")
	}

	// Part 2: Concurrent MsgQueueClaimWork + ClaimWorkNode with the same nonce.
	// Enqueue 2 ready items on shard 0; both RPCs share (owner2, seq=77) and
	// MaxItems=1 -> they must serialize via AcquireNonce and BOTH receive the
	// exact same single claimed item (leaving the 2nd item unclaimed).
	h.enqueueOnShard(ctx, h.shards[0], 0x8101, "shared-nonce-1", h.clk.NowMS())
	h.enqueueOnShard(ctx, h.shards[0], 0x8102, "shared-nonce-2", h.clk.NowMS())

	owner2 := testBytes16(0xB8)
	const sharedSeq = uint64(77)

	rawDirect, err := EncodeQueueClaimWorkReq(QueueClaimWorkReq{
		Header: ClientHeader{
			ShardID:      h.shards[0],
			Epoch:        1,
			TableVersion: h.coord.Table().Version,
		},
		Req: stqueue.ClaimWorkReq{
			OwnerID:  owner2,
			Seq:      sharedSeq,
			ClientID: "direct-worker",
			MaxItems: 1,
			MaxWait:  500 * time.Millisecond,
			ShardID:  h.shards[0],
		},
	})
	require.NoError(t, err)
	rawNode, err := EncodeQueueClaimWorkNodeReq(QueueClaimWorkNodeReq{
		Header: ClientHeader{TableVersion: h.coord.Table().Version},
		Req: stqueue.ClaimWorkNodeReq{
			OwnerID:  owner2,
			Seq:      sharedSeq,
			ClientID: "node-worker",
			MaxItems: 1,
			MaxWait:  500 * time.Millisecond,
			ShardIDs: []uint32{h.shards[0]},
		},
	})
	require.NoError(t, err)

	startCh := make(chan struct{})
	var directResp stqueue.ClaimWorkResp
	var nodeResp stqueue.ClaimWorkNodeResp
	var directErr, nodeErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startCh
		_, b, e := h.node.HandleRPC(ctx, MsgQueueClaimWork, rawDirect)
		if e != nil {
			directErr = e
			return
		}
		w, e := DecodeQueueClaimWorkResp(b)
		if e != nil {
			directErr = e
			return
		}
		directResp, directErr = w.Resp, DecodeWireError(w.Err)
	}()
	go func() {
		defer wg.Done()
		<-startCh
		_, b, e := h.node.HandleRPC(ctx, MsgQueueClaimWorkNode, rawNode)
		if e != nil {
			nodeErr = e
			return
		}
		w, e := DecodeQueueClaimWorkNodeResp(b)
		if e != nil {
			nodeErr = e
			return
		}
		nodeResp, nodeErr = w.Resp, DecodeWireError(w.Err)
	}()
	close(startCh)
	wg.Wait()

	require.NoError(t, directErr)
	require.NoError(t, nodeErr)
	require.Len(t, directResp.Items, 1)
	require.Len(t, nodeResp.Resp.Items, 1)
	require.Equal(t, directResp.Items[0].ItemID, nodeResp.Resp.Items[0].ItemID, "concurrent MsgQueueClaimWork + ClaimWorkNode claimed different items for same nonce")
	require.Equal(t, directResp.Items[0].LeaseToken, nodeResp.Resp.Items[0].LeaseToken, "concurrent MsgQueueClaimWork + ClaimWorkNode returned different lease tokens for same nonce")
}

func TestQueueClaimWorkNode_NoLostWakeupWithConcurrentShardWaiter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	h := newSingleNodeMultiShardQueueHarness(t, sys.NewRealClock(), 2, 16)
	sid := h.shards[0]

	// Park a per-shard ClaimWork waiter with LookaheadMS=0 on Shard 0 so
	// ReadyHub.waitHead is non-nil.
	shardCtx, shardCancel := context.WithCancel(ctx)
	defer shardCancel()
	shardDone := make(chan struct{})
	go func() {
		defer close(shardDone)
		_, _ = h.client.QueueClaimWork(shardCtx, sid, stqueue.ClaimWorkReq{
			ClientID:    "per-shard-zero-lookahead",
			MaxItems:    1,
			LeaseTTLMS:  30_000,
			LookaheadMS: 0,
			MaxWait:     5 * time.Second,
		})
	}()
	waitCondReal(t, 2*time.Second, "per-shard waiter parked on ReadyHub", func() bool {
		return h.node.ClaimWorkActive() >= 1
	})

	// Park a ClaimWorkNode waiter with LookaheadMS=5000 on the same node.
	type nodeRes struct {
		resp stqueue.ClaimWorkNodeResp
		err  error
	}
	nodeCh := make(chan nodeRes, 1)
	go func() {
		resp, err := h.client.QueueClaimWorkNode(ctx, h.nodeID, stqueue.ClaimWorkNodeReq{
			ClientID:    "node-wide-lookahead",
			MaxItems:    1,
			LeaseTTLMS:  30_000,
			LookaheadMS: 5_000,
			MaxWait:     5 * time.Second,
		})
		nodeCh <- nodeRes{resp: resp, err: err}
	}()
	waitCondReal(t, 2*time.Second, "ClaimWorkNode waiter parked", func() bool {
		return h.node.ClaimWorkNodeWaiters() == 1
	})

	// Enqueue an item due at now + 1000ms: NOT due for the Lookahead=0 per-shard
	// waiter, but IMMEDIATELY due for the Lookahead=5000 ClaimWorkNode waiter.
	h.enqueueOnShard(ctx, sid, 0x77, "lookahead-wake-item", h.clk.NowMS()+1000)

	// ClaimWorkNode must wake promptly (< 1s, well under 5s MaxWait) and claim it.
	select {
	case got := <-nodeCh:
		require.NoError(t, got.err)
		require.Equal(t, sid, got.resp.ShardID)
		require.Len(t, got.resp.Resp.Items, 1)
		require.Equal(t, []byte("lookahead-wake-item"), got.resp.Resp.Items[0].ItemID)
	case <-time.After(1 * time.Second):
		t.Fatal("ClaimWorkNode lost wakeup when per-shard waiter was parked concurrently on ReadyHub")
	}

	shardCancel()
	<-shardDone
}
