package cluster

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/stretchr/testify/require"
)

func TestKVCommitWaitMetrics(t *testing.T) {
	n := &Node{}
	synctest.Test(t, func(t *testing.T) {
		r := NewReplicator(ReplicatorConfig{shardKind: ShardKindKV, metrics: &n.metrics, BaseLSN: 1})
		defer r.Stop()
		require.NoError(t, r.WaitCommitted(t.Context(), 1))
		require.Zero(t, n.metrics.kvCommitWaits.Load())

		done := make(chan error, 1)
		go func() { done <- r.WaitCommitted(t.Context(), 3) }()
		for _, lsn := range []uint64{1, 2, 3} {
			synctest.Wait()
			time.Sleep(time.Millisecond)
			r.committedLSN.Store(lsn)
			r.broadcastCommitWaiters()
		}
		require.NoError(t, <-done)
		bucket, _ := slices.BinarySearch(metrics.StatestoreLatencyBoundaries, 3000)
		require.Equal(t, int64(1), n.metrics.kvCommitWaitDur.Count(bucket))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, r.WaitCommitted(ctx, 4), context.Canceled)
	})

	const prefix = "inngest_statestore_kv_commit_"
	waits, _ := clusterMetricValue(t, prefix+"waits_total", nil)
	samples, _ := clusterHistCount(t, prefix+"wait_duration", nil)
	before := map[string]int64{}
	for _, result := range []string{"unchanged", "partial", "committed"} {
		before[result], _ = clusterMetricValue(t, prefix+"wakeups_total", map[string]string{"result": result})
	}
	n.FlushMetrics(t.Context(), true)
	n.FlushMetrics(t.Context(), true)
	got, _ := clusterMetricValue(t, prefix+"waits_total", nil)
	require.Equal(t, waits+2, got)
	count, _ := clusterHistCount(t, prefix+"wait_duration", nil)
	require.Equal(t, samples+2, count)
	for result, base := range before {
		got, _ := clusterMetricValue(t, prefix+"wakeups_total", map[string]string{"result": result})
		require.Equal(t, base+1, got, result)
	}
}

// TestReplicatorWaitCommittedLSNTargetedAndFlushIsolated verifies that
// FlushPeers wakeups (local durability / partial peer acks) never wake
// WaitCommitted callers, and commit advances wake only waiters with lsn <= adv.
func TestReplicatorWaitCommittedLSNTargetedAndFlushIsolated(t *testing.T) {
	n := &Node{}
	synctest.Test(t, func(t *testing.T) {
		r := NewReplicator(ReplicatorConfig{shardKind: ShardKindKV, metrics: &n.metrics, BaseLSN: 1})
		defer r.Stop()

		done2 := make(chan error, 1)
		done3 := make(chan error, 1)
		done5 := make(chan error, 1)
		go func() { done2 <- r.WaitCommitted(t.Context(), 2) }()
		go func() { done3 <- r.WaitCommitted(t.Context(), 3) }()
		go func() { done5 <- r.WaitCommitted(t.Context(), 5) }()
		synctest.Wait()
		require.Equal(t, int32(3), r.commitWaiterCount.Load())

		// Flush-only wakeup (e.g. localAdvanced or faster follower ack) must not
		// wake any WaitCommitted waiter.
		r.mu.Lock()
		flushCh := r.takeFlushWaitChLocked()
		wokenFlush := r.detachFlushWaitChLocked()
		r.mu.Unlock()
		closeIfNonNil(wokenFlush)
		select {
		case <-flushCh:
		default:
			t.Fatal("flushWaitCh was not closed")
		}
		synctest.Wait()
		require.Equal(t, int32(3), r.commitWaiterCount.Load())

		// Commit LSN 2: only waiter for 2 wakes; waiters for 3 and 5 stay parked.
		r.committedLSN.Store(2)
		r.notifyCommitWaiters(2)
		synctest.Wait()
		require.NoError(t, <-done2)
		require.Equal(t, int32(2), r.commitWaiterCount.Load())
		select {
		case err := <-done3:
			t.Fatalf("waiter for LSN 3 woke early: %v", err)
		default:
		}

		// Commit LSN 3: waiter for 3 wakes; waiter for 5 stays parked.
		r.committedLSN.Store(3)
		r.notifyCommitWaiters(3)
		synctest.Wait()
		require.NoError(t, <-done3)
		require.Equal(t, int32(1), r.commitWaiterCount.Load())

		// Stop wakes remaining waiter with ErrNotPrimary.
		r.Stop()
		synctest.Wait()
		require.ErrorIs(t, <-done5, ErrNotPrimary)
		require.Zero(t, r.commitWaiterCount.Load())
	})

	// Zero unchanged or partial wakeups occurred for the 2 committed waits.
	require.Zero(t, n.metrics.kvCommitWakes[kvCommitWakeUnchanged].Load())
	require.Zero(t, n.metrics.kvCommitWakes[kvCommitWakePartial].Load())
	require.Equal(t, int64(2), n.metrics.kvCommitWakes[kvCommitWakeCommitted].Load())
}

func TestKVPebbleStallMetrics(t *testing.T) {
	eng := &failingApplyFlushEngine{MemEngine: kvengine.NewMemEngine(), pebble: kvpebble.PebbleHealthStats{
		MemTableStalledBatches: 3, MemTableStallUS: 1250,
		L0StalledBatches: 1, L0StallUS: 300,
	}}
	kv, err := OpenKVShard(KVShardConfig{
		ShardID: 1,
		Backend: &slowFlushBackend{KVSnapshotEngine: NewMemKVSnapshotter(nil), eng: eng},
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, kv.Close()) }()
	n := &Node{replicas: map[uint32]*mountedShard{1: {shardID: 1, kind: ShardKindKV, kv: kv}}}
	sd, ok := n.ShardDebug(1)
	require.True(t, ok)
	require.Equal(t, uint64(1250), sd.KVPebbleMemStallUS)
	require.Equal(t, uint64(300), sd.KVPebbleL0StallUS)

	read := func(reason string) [2]int64 {
		tags := map[string]string{"reason": reason}
		batches, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stalled_batches_total", tags)
		us, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stall_duration_total", tags)
		return [2]int64{batches, us}
	}
	mem, l0 := read("memtable"), read("l0")
	n.FlushMetrics(t.Context(), true)
	n.FlushMetrics(t.Context(), true)
	require.Equal(t, [2]int64{mem[0] + 3, mem[1] + 1250}, read("memtable"))
	require.Equal(t, [2]int64{l0[0] + 1, l0[1] + 300}, read("l0"))
}
