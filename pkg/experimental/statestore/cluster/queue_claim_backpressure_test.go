package cluster

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func claimNodeOnce(ctx context.Context, node *Node, seq uint64, shards ...uint32) (stqueue.ClaimWorkNodeResp, error) {
	payload, err := EncodeQueueClaimWorkNodeReq(QueueClaimWorkNodeReq{Req: stqueue.ClaimWorkNodeReq{
		OwnerID:    [16]byte{1},
		Seq:        seq,
		ShardIDs:   shards,
		MaxItems:   1,
		LeaseTTLMS: 30000,
	}})
	if err != nil {
		return stqueue.ClaimWorkNodeResp{}, err
	}
	_, raw, err := node.HandleRPC(ctx, MsgQueueClaimWorkNode, payload)
	if err != nil {
		return stqueue.ClaimWorkNodeResp{}, err
	}
	reply, err := DecodeQueueClaimWorkNodeResp(raw)
	if err != nil {
		return stqueue.ClaimWorkNodeResp{}, err
	}
	return reply.Resp, DecodeWireError(reply.Err)
}

func TestClaimWorkNode_BlockedFollower(t *testing.T) {
	tc := newQueueSimTestCluster(t, queueSimClusterOpts{numNodes: 3, numQueueShards: 7, rf: 3, useMemColdIdx: true})
	ctx, cancel := context.WithTimeout(tc.ctx, 10*time.Second)
	defer cancel()
	tbl := tc.coord.Table()
	var node *Node
	var primaries []*mountedShard
	for _, id := range tc.nodeOrder {
		node = tc.nodes[id]
		primaries = node.localPrimaryQueueShards(nil)
		if len(primaries) == 3 {
			break
		}
	}
	require.Len(t, primaries, 3)
	enqueue := func(ms *mountedShard, ptr stqueue.PointerKey, i int) error {
		pid, ep := queueGroupPartitionForScope(t, tbl, ms.queueGroup, ptr.Scope.L4)
		_, err := ms.queueGroup.Enqueue(ctx, pid, ep, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("item-%d-%d", ms.shardID, i)),
			GroupID: queueTestGroupID(uint64(ms.shardID)*100 + uint64(i)),
			AtMS:    tc.clk.NowMS(),
			Payload: []byte("test"),
		})
		return err
	}
	var firstPtrs []stqueue.PointerKey
	for idx, ms := range primaries {
		ptrs := findQueuePointersForShard(t, tbl, ms.shardID, 6)
		if idx == 0 {
			firstPtrs = ptrs
		}
		for i, ptr := range ptrs {
			require.NoError(t, enqueue(ms, ptr, i))
		}
	}

	first := primaries[0]
	sid := first.shardID
	before, err := claimNodeOnce(ctx, node, 1, sid)
	require.NoError(t, err)
	require.Len(t, before.Resp.Items, 1)
	require.Equal(t, sid, before.ShardID)
	// Park remaining pointers on sid so ReadyHub has no immediately selectable
	// pointer on sid while we arm a committed-but-unapplied enqueue to hold the
	// single backpressured claim probe open below.
	for _, p := range firstPtrs {
		if p == before.Resp.Pointer {
			continue
		}
		pid, ep := queueGroupPartitionForScope(t, tbl, first.queueGroup, p.Scope.L4)
		require.NoError(t, first.queueGroup.ParkBucket(ctx, pid, ep, stqueue.ParkBucketReq{Pointer: p, WakeAtMS: tc.clk.NowMS() + 50}))
	}
	rep := first.replica.Replicator()
	require.NotNil(t, rep)
	// Hold one committed enqueue on sid unapplied via Runtime.PauseAndDrainApply
	// so the single filtered ClaimWorkNode probe blocks in FlushPendingReplicatedContext
	// while holding rep.claimProbe.
	first.queueGroup.rt.PauseAndDrainApply()
	applyResumed := false
	resumeApply := func() {
		if !applyResumed {
			applyResumed = true
			first.queueGroup.rt.ResumeApply()
		}
	}
	defer resumeApply()
	require.NoError(t, enqueue(first, firstPtrs[1], 100))

	committed := rep.CommittedLSN()
	row, ok := tbl.Shard(sid)
	require.True(t, ok)
	require.Len(t, row.InSync, 3)
	var follower *QueueGroup
	for _, id := range row.InSync {
		if id != row.Primary {
			follower = tc.nodes[id].QueueGroup(sid)
			break
		}
	}
	require.NotNil(t, follower)
	budget := follower.maxOverlayBytes.Load()
	follower.SetMaxOverlayBytes(1)
	defer follower.SetMaxOverlayBytes(budget)

	// one follower rejects the next WAL record.  keep the other follower
	// healthy to check that one required ack can stop the commit.
	ptr := findQueuePointersForShard(t, tbl, sid, 7)[6]
	done := make(chan error, 1)
	go func() { done <- enqueue(first, ptr, 6) }()
	tc.waitUntil(2*time.Second, "required peer rejects a queue record", rep.claimBackpressured)
	require.Equal(t, committed, rep.CommittedLSN())
	head := rep.HeadLSN()
	require.Greater(t, head, committed)

	// the same nonce must replay before any new claim, even on the shard
	// that a fresh request visits last.
	replay, err := claimNodeOnce(ctx, node, 1)
	require.NoError(t, err)
	require.Equal(t, sid, replay.ShardID)
	require.Equal(t, before.Resp, replay.Resp)
	require.Equal(t, uint32(3), replay.PrimaryShardCount)

	node.claimWorkNodeRR.Store(2)
	counts := make(map[uint32]int)
	for seq := uint64(2); seq < 10; seq++ {
		result, err := claimNodeOnce(ctx, node, seq)
		require.NoError(t, err)
		require.Len(t, result.Resp.Items, 1)
		require.Equal(t, uint32(3), result.PrimaryShardCount)
		counts[result.ShardID]++
	}
	require.Equal(t, map[uint32]int{primaries[1].shardID: 4, primaries[2].shardID: 4}, counts)
	require.Equal(t, head, rep.HeadLSN())

	// Advance past the 50ms park wake time on sid (well below the 600ms sim
	// primary lease TTL).
	tc.clk.Advance(100 * time.Millisecond)

	// a filtered call has no sibling.  only one such call can enter the
	// blocked shard and wait while holding rep.claimProbe.
	probed := make(chan error, 1)
	go func() {
		_, err := claimNodeOnce(ctx, node, 10, sid)
		probed <- err
	}()
	tc.waitUntil(2*time.Second, "one claim waits on the blocked shard", func() bool { return rep.claimProbe.Load() })
	_, err = claimNodeOnce(ctx, node, 11, sid)
	require.ErrorIs(t, err, statestore.ErrLimitExceeded)
	sibling, err := claimNodeOnce(ctx, node, 12, sid, primaries[1].shardID)
	require.NoError(t, err)
	require.Equal(t, primaries[1].shardID, sibling.ShardID)
	require.Equal(t, uint32(2), sibling.PrimaryShardCount)
	require.Equal(t, committed, rep.CommittedLSN())

	resumeApply()
	follower.SetMaxOverlayBytes(budget)
	tc.waitUntil(2*time.Second, "the follower resumes and the claim completes", func() bool { return !rep.claimBackpressured() && !rep.claimProbe.Load() })
	require.NoError(t, <-done)
	require.NoError(t, <-probed)
	node.claimWorkNodeRR.Store(2)
	resumed, err := claimNodeOnce(ctx, node, 13)
	require.NoError(t, err)
	require.Equal(t, sid, resumed.ShardID)
}

func TestClaimWorkNode_BackpressureSignals(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		required, expanding, stale, timeout bool
	}{
		{name: "in sync", required: true},
		{name: "expanding", expanding: true},
		{name: "catchup"},
		{name: "stale result", required: true, stale: true},
		{name: "ack timeout", required: true, timeout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := NewReplicator(ReplicatorConfig{
				ShardID:   1,
				NodeID:    "n1",
				BaseLSN:   5,
				Clock:     sim.NewSimClock(time.Unix(1_750_000_000, 0)),
				shardKind: ShardKindQueue,
			})
			t.Cleanup(rep.Stop)
			peer := &peerState{peerID: "n2", inSync: tc.required, tableExpanding: tc.expanding, ctx: context.Background()}
			b := &inFlightBatch{
				firstLSN: 4, lastLSN: 7, respID: MsgReplAck,
				respPayload: EncodeReplAck(ReplAckMsg{ShardID: 1, OverloadReason: shard.OverloadOverlayBudget}),
			}
			if tc.stale {
				peer.resetGen++
			}
			if tc.timeout {
				b.err = context.DeadlineExceeded
				b.isTimeout = true
			}
			rep.handleDataBatchResult(peer, b)
			require.Equal(t, (tc.required || tc.expanding) && !tc.stale, rep.claimBackpressured())
			rep.committedLSN.Store(6)
			require.Equal(t, (tc.required || tc.expanding) && !tc.stale && !tc.timeout, rep.claimBackpressured())
			rep.committedLSN.Store(7)
			require.False(t, rep.claimBackpressured())
		})
	}
}

func TestClaimWorkNode_OverlayRetries(t *testing.T) {
	rep := NewReplicator(ReplicatorConfig{
		ShardID: 1, NodeID: "n1", BaseLSN: 5, Clock: sim.NewSimClock(time.Unix(1_750_000_000, 0)), shardKind: ShardKindQueue,
	})
	t.Cleanup(rep.Stop)
	peer := &peerState{
		peerID: "n2", inSync: true, ctx: context.Background(),
		lat:    newLatencyWindow(defaultLatencyWindowDuration),
		rawLat: newLatencyWindow(defaultLatencyWindowDuration),
	}
	rep.peers[peer.peerID] = peer
	defer delete(rep.peers, peer.peerID)
	rep.headLSN, rep.localStagedLSN = 26, 26
	accept := func(last uint64) {
		t.Helper()
		first := rep.CommittedLSN() + 1
		ok, _ := rep.handleDataBatchResult(peer, &inFlightBatch{
			firstLSN: first, lastLSN: last, respID: MsgReplAck,
			respPayload: EncodeReplAck(ReplAckMsg{ShardID: 1, OK: true, DurableLSN: last, AppliedLSN: first - 1}),
		})
		require.True(t, ok)
		require.False(t, peer.hasOverlayBackpressure)
		require.Equal(t, last, rep.CommittedLSN())
	}
	reject := func(first, last uint64) {
		rep.handleDataBatchResult(peer, &inFlightBatch{
			firstLSN: first, lastLSN: last, respID: MsgReplAck,
			respPayload: EncodeReplAck(ReplAckMsg{ShardID: 1, OverloadReason: shard.OverloadOverlayBudget}),
		})
	}
	reject(6, 20)
	reject(6, 6)
	accept(6)
	require.True(t, rep.claimBackpressured())
	reject(7, 25)
	accept(20)
	require.True(t, rep.claimBackpressured())
	accept(25)
	require.False(t, rep.claimBackpressured())
	reject(26, 26)
	require.True(t, rep.claimBackpressured())
	accept(26)
	require.False(t, rep.claimBackpressured())
}

func TestClaimWorkNode_AmbiguousClaimStopsScan(t *testing.T) {
	for _, cause := range []error{stqueue.ErrFenced, stqueue.ErrOverlayFull} {
		t.Run(cause.Error(), func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
			h := newSingleNodeMultiShardQueueHarness(t, clk, 2, 16)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// Verify post-WAL-append retryable errors on non-provisional ClaimBatch
			// wrap into ErrMutationOutcomeUnknown, and that marking an ambiguous
			// nonce on nodeQueueWakeHub rejects repeated retries with
			// ErrMutationOutcomeUnknown without touching any shard while a fresh
			// nonce still claims from the sibling shard.
			h.enqueueOnShard(ctx, h.shards[0], 10, "item-0", clk.NowMS())
			ptr1 := h.enqueueOnShard(ctx, h.shards[1], 11, "item-1", clk.NowMS())
			qg1 := h.node.QueueGroup(h.shards[1])
			pid1, ep1 := queueGroupPartitionForScope(t, h.coord.Table(), qg1, ptr1.Scope.L4)
			hook := &queueTestLocalSyncHook{onMutation: func(ctx context.Context, rec wal.Record, waitLocal func() error) error {
				if err := waitLocal(); err != nil {
					return err
				}
				return cause
			}}
			qg1.SetReplicationHook(hook)
			_, err := qg1.ClaimBatch(ctx, pid1, ep1, queueengine.ClaimBatchReq{
				Pointer:     ptr1,
				MaxItems:    1,
				Provisional: false,
				LeaseTTLMS:  5_000,
				ClientID:    "ambig-worker",
			})
			require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
			require.Equal(t, int32(1), hook.localSyncCalls.Load())
			// Mark nonce 1 as ambiguous (matching tryClaimWorkNodeQueueGroup's
			// markUnknown path) and verify repeated ClaimWorkNode retries fail
			// closed without rescanning while nonce 2 claims from shards[0].
			h.node.queueWakeHub.markUnknown(queueengine.ClaimWorkNonceKey{OwnerID: [16]byte{1}, Seq: 1}, 5_000)
			_, err = claimNodeOnce(ctx, h.node, 1)
			require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
			require.Equal(t, int32(1), hook.localSyncCalls.Load())
			result, err := claimNodeOnce(ctx, h.node, 2, h.shards[0])
			require.NoError(t, err)
			require.Equal(t, h.shards[0], result.ShardID)
		})
	}
}

func TestClaimWorkNode_AmbiguousNonceExpiry(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	h := newNodeQueueWakeHub(clk)
	key := queueengine.ClaimWorkNonceKey{OwnerID: [16]byte{1}, Seq: 5}
	require.NoError(t, h.AcquireNonce(t.Context(), key))
	h.markUnknown(key, 2000)
	h.ReleaseNonce(key)
	clk.Advance(1999 * time.Millisecond)
	require.ErrorIs(t, h.AcquireNonce(t.Context(), key), engine.ErrMutationOutcomeUnknown)
	clk.Advance(time.Millisecond)
	require.NoError(t, h.AcquireNonce(t.Context(), key))
	h.ReleaseNonce(key)
}

func TestClaimWorkNode_AllProbesBusy(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	h := newSingleNodeMultiShardQueueHarness(t, clk, 2, 16)
	h.enqueueOnShard(context.Background(), h.shards[1], 30, "waiting", clk.NowMS())
	for _, sid := range h.shards {
		rep := h.node.Replica(sid).Replicator()
		next := rep.CommittedLSN() + 1
		rep.noteClaimBackpressure(next)
		rep.claimProbe.Store(true)
	}
	_, err := claimNodeOnce(context.Background(), h.node, 1)
	require.ErrorIs(t, err, statestore.ErrLimitExceeded)

	// an empty healthy sibling lets callers park.  give them a wake time
	// because a commit on the blocked shard does not publish a new item.
	h.node.Replica(h.shards[0]).Replicator().claimBlockedLSN.Store(0)
	empty, err := claimNodeOnce(context.Background(), h.node, 2)
	require.NoError(t, err)
	require.Empty(t, empty.Resp.Items)
	require.Equal(t, clk.NowMS()+claimWorkLimitBaseBackoff.Milliseconds(), empty.NextWakeMS)
	h.node.Replica(h.shards[1]).Replicator().claimProbe.Store(false)
	resumed, err := claimNodeOnce(context.Background(), h.node, 3)
	require.NoError(t, err)
	require.Equal(t, h.shards[1], resumed.ShardID)
}

func TestClaimWorkNode_ScanEveryPressureMask(t *testing.T) {
	const n = 4
	var primaries [n]*mountedShard
	for i := range primaries {
		rep := &Replicator{cfg: ReplicatorConfig{shardKind: ShardKindQueue}}
		r := &Replica{}
		r.primarySnap.Store(&replicaPrimarySnap{replicator: rep})
		primaries[i] = &mountedShard{replica: r, shardID: uint32(i + 1)}
	}
	for mask := range 1 << n {
		for i, ms := range primaries {
			ms.replica.Replicator().claimBlockedLSN.Store(uint64((mask >> i) & 1))
		}
		for round := range n {
			for hint := range n + 2 {
				input := primaries
				seen := 0
				sawBlocked := false
				for ms := range claimWorkNodeOrder(input[:], uint64(round), uint32(hint)) {
					bit := 1 << (ms.shardID - 1)
					if seen&bit != 0 {
						t.Fatalf("duplicate shard %d", ms.shardID)
					}
					blocked := bit&mask != 0
					if !blocked && sawBlocked {
						t.Fatalf("blocked shard before healthy sibling for mask %b", mask)
					}
					if int(ms.shardID) == hint && ((blocked && sawBlocked) || (!blocked && seen != 0)) {
						t.Fatalf("hint %d lost priority for mask %b", hint, mask)
					}
					sawBlocked = blocked
					seen |= bit
				}
				require.Equal(t, 1<<n-1, seen)
			}
		}
	}
}
