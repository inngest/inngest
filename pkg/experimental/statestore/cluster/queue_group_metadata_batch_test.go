package cluster

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

type queueMetaObserver struct {
	ReadyHubSink
	onReady func()
}

func (s *queueMetaObserver) OnPointerReady(stqueue.PointerKey, int64, int64) {
	if s.onReady != nil {
		s.onReady()
	}
}

func (s *queueMetaObserver) OnPointerEvent(ev stqueue.ReadyEvent) {
	s.ReadyHubSink.OnPointerEvent(ev)
	if ev.Kind == stqueue.ReadyEventReady && s.onReady != nil {
		s.onReady()
	}
}

func TestQueueGroupEnqueueMetadataPrefix(t *testing.T) {
	for _, usePebble := range []bool{false, true} {
		t.Run(fmt.Sprintf("pebble=%v", usePebble), func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1766200000, 0))
			opts := testQGroupOpts{usePebble: usePebble, deferEngineApply: true}
			const pid partition.PartitionID = 7
			backing := newTestQGroupBacking(5060)
			node := openTestQGroupNode(t, 304, "metadata", clk, backing, opts)
			defer node.close()
			g := node.group
			sink := &queueMetaObserver{}
			g.cfg.ReadySink = sink
			require.NoError(t, g.InitPartition(ctx, pid, 1))
			g.MarkCPActivated(pid, 1)
			require.NoError(t, g.FlushPendingReplicatedContext(ctx))
			base, err := g.Checkpoint(ctx)
			require.NoError(t, err)
			part := g.partition(pid)
			ptr := makeTestPtr(7, 1)
			for i := range 6 {
				req := makeTestEnqueueReq(ptr, fmt.Sprintf("meta-%d", i), clk.NowMS(), []byte("body"))
				_, err = g.Enqueue(ctx, pid, 1, req)
				require.NoError(t, err)
			}
			require.Equal(t, base+6, g.CommittedLSN())
			require.Equal(t, base, g.EngineAppliedLSN())
			require.NoError(t, node.wal.PersistCommittedLSN(g.ShardID(), base+6))

			// truncate only the queued copy.  recovery still has the full record in the WAL.
			g.applyQ.Lock()
			entries := g.applyQ.EntriesLocked()
			raw := entries[3].env.Payload
			entries[3].env.Payload = raw[:len(raw)-1]
			g.applyQ.Unlock()
			seen := 0
			sink.onReady = func() {
				seen++
				require.Equal(t, base, part.poolMeta().AppliedGroupLSN)
				require.Equal(t, base, g.EngineAppliedLSN())
				require.Equal(t, base+1, g.WALReclaimFloor())
				if seen == 2 {
					covered, err := g.Checkpoint(ctx)
					require.NoError(t, err)
					require.Equal(t, base, covered)
					require.Equal(t, base+1, g.WALReclaimFloor())
				}
			}
			require.ErrorIs(t, g.applyUpTo(base+6), queueengine.ErrCorruptOp)
			sink.onReady = nil
			require.Equal(t, 3, seen)
			require.Equal(t, base+3, g.EngineAppliedLSN())
			require.Equal(t, base+3, part.poolMeta().AppliedGroupLSN)
			require.Equal(t, uint64(3), part.poolMeta().AppliedPartitionSeq)
			require.Equal(t, base+1, g.WALReclaimFloor())
			require.Equal(t, 3, g.applyQ.Len())
			head, ok := g.applyQ.PeekHead()
			require.True(t, ok)
			require.Equal(t, base+4, head.lsn)
			require.Equal(t, 3, g.applyQ.PendingForPartition(pid))

			g.applyQ.Lock()
			g.applyQ.EntriesLocked()[0].env.Payload = raw
			g.applyQ.Unlock()
			require.NoError(t, g.applyUpTo(base+5))
			require.Equal(t, base+5, g.EngineAppliedLSN())
			require.Equal(t, base+5, part.poolMeta().AppliedGroupLSN)
			require.Equal(t, 1, g.applyQ.Len())
			_, err = g.flushDBContext(ctx)
			require.NoError(t, err)
			node.close()

			reopened := openTestQGroupNode(t, 304, "metadata", clk, backing, opts)
			defer reopened.close()
			g = reopened.group
			g.MarkCPActivated(pid, 1)
			require.NoError(t, g.FlushPendingReplicatedContext(ctx))
			part = g.partition(pid)
			require.Equal(t, base+6, g.EngineAppliedLSN())
			require.Equal(t, base+6, part.poolMeta().AppliedGroupLSN)
			hot, cold, _, _, _, _ := part.qv2.PointerCounts(ptr)
			require.Equal(t, uint32(6), hot+cold)
			_, err = g.Checkpoint(ctx)
			require.NoError(t, err)
			require.Zero(t, g.WALReclaimFloor())
		})
	}
}

func TestQueueGroupEnqueueMetadataRF3(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	r := newTestRF3QueueGroup(t, 305, clk, testQGroupOpts{usePebble: true, deferEngineApply: true, directColdLeadMS: 60_000}, 5001)
	const pid partition.PartitionID = 7
	ptr := makeTestPtr(7, 1)
	g := r.primaryNode().group
	require.NoError(t, g.InitPartition(ctx, pid, 1))
	r.markCPActivated(pid, 1)
	r.flushAll(ctx)
	base := g.EngineAppliedLSN()
	for i := range 10 {
		id := fmt.Sprintf("cold-%d", i)
		_, err := g.Enqueue(ctx, pid, 1, makeTestEnqueueReq(ptr, id, clk.NowMS()+120_000, []byte(id)))
		require.NoError(t, err)
	}
	require.Equal(t, base, g.EngineAppliedLSN())
	r.flushAll(ctx)
	for _, n := range r.nodes {
		p := n.group.partition(pid)
		require.Equal(t, base+10, p.poolMeta().AppliedGroupLSN)
		require.Equal(t, uint64(10), p.poolMeta().AppliedPartitionSeq)
		_, cold, _, _, _, _ := p.qv2.PointerCounts(ptr)
		require.Equal(t, uint32(10), cold)
	}
	r.failoverTo(1)
	g = r.primaryNode().group
	for i := range 10 {
		id := fmt.Sprintf("cold-%d", i)
		payload, found, err := g.GetItemPayload(ctx, pid, 1, ptr, stqueue.HashItemID([]byte(id)))
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, []byte(id), payload)
	}
}

func TestQueueGroupEnqueueMetadataWriteFailure(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	backing := newTestQGroupBacking(6511)
	opts := testQGroupOpts{usePebble: true, deferEngineApply: true}
	node := openTestQGroupNode(t, 306, "failed", clk, backing, opts)
	defer node.close()
	const pid partition.PartitionID = 7
	g := node.group
	sink := &queueMetaObserver{}
	g.cfg.ReadySink = sink
	require.NoError(t, g.InitPartition(ctx, pid, 1))
	g.MarkCPActivated(pid, 1)
	require.NoError(t, g.FlushPendingReplicatedContext(ctx))
	base, err := g.Checkpoint(ctx)
	require.NoError(t, err)
	p := g.partition(pid)
	ptr := makeTestPtr(7, 1)
	for i := range 4 {
		_, err = g.Enqueue(ctx, pid, 1, makeTestEnqueueReq(ptr, fmt.Sprintf("retry-%d", i), clk.NowMS(), []byte("body")))
		require.NoError(t, err)
	}
	require.NoError(t, node.wal.PersistCommittedLSN(g.ShardID(), base+4))
	// keep a checkpoint from the middle of the run.  close the handle
	// before the index update so restart must replay the remaining records.
	sink.onReady = func() {
		switch p.qv2.AppliedSeq() {
		case 2:
			covered, err := g.Checkpoint(ctx)
			require.NoError(t, err)
			require.Equal(t, base, covered)
		case 4:
			require.NoError(t, p.pebbleHandle.Close())
		}
	}
	require.ErrorIs(t, g.applyUpTo(base+4), pebblepool.ErrClosed)
	require.Equal(t, base, g.EngineAppliedLSN())
	require.Equal(t, base, p.poolMeta().AppliedGroupLSN)
	require.Equal(t, base+1, g.WALReclaimFloor())
	require.Equal(t, 4, g.applyQ.Len())
	_, staged := p.lookupStagedItemKey(stqueue.HashItemID([]byte("retry-0")))
	require.True(t, staged)
	node.close()
	reopened := openTestQGroupNode(t, 306, "failed", clk, backing, opts)
	defer reopened.close()
	g = reopened.group
	g.MarkCPActivated(pid, 1)
	require.NoError(t, g.FlushPendingReplicatedContext(ctx))
	p = g.partition(pid)
	require.Equal(t, base+4, p.poolMeta().AppliedGroupLSN)
	hot, cold, _, _, _, _ := p.qv2.PointerCounts(ptr)
	require.Equal(t, uint32(4), hot+cold)
}
