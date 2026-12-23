package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPrepareForRestart(t *testing.T) {
	n := newStuckWALNode(t, 7843)
	require.NoError(t, n.writeRound(0, false))
	n.applyKV(0)
	require.NoError(t, n.wal().SealActiveSegment())
	sealed := n.wal().Stats().SealedSegments
	require.Positive(t, sealed)
	targets := make(map[uint32]uint64)
	for _, id := range n.shardIDs() {
		targets[id] = n.mounted(id).mountedStore().AppliedLSN()
		require.Positive(t, targets[id])
	}
	for _, id := range n.runs {
		require.LessOrEqual(t, n.wal().Checkpoint(id), targets[id])
	}
	result, err := n.node.PrepareForRestart(n.ctx)
	require.NoError(t, err)
	require.Equal(t, sealed, n.wal().Stats().SealedSegments)
	for id, target := range targets {
		require.Greater(t, n.wal().Checkpoint(id), target, "shard %d", id)
	}
	require.Equal(t, len(targets), result.Covered)
	require.Zero(t, result.Skipped)
	require.Zero(t, result.Failed)

	// writes continue between the checkpoint and the primary transfer.
	// recovery needs both the checkpoint and the later WAL records.
	require.NoError(t, n.writeRound(0, false))
	n.crashAndReopen(0)
	for id, target := range targets {
		require.Greater(t, n.wal().Checkpoint(id), target, "reopened shard %d", id)
	}
	n.requireData(n, n.shardIDs())
}

func TestPrepareForRestartCanceled(t *testing.T) {
	n := newStuckWALNode(t, 7844)
	id := n.runs[0]
	require.NoError(t, n.writeRun(id))
	before := n.wal().Checkpoint(id)
	ctx, cancel := context.WithCancel(n.ctx)
	cancel()
	_, err := n.node.PrepareForRestart(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, before, n.wal().Checkpoint(id))
	require.NoError(t, n.writeRun(id))
}

func TestPrepareForRestartRespectsPinsAndFences(t *testing.T) {
	n := newStuckWALNode(t, 7845)
	pinned, fenced := n.runs[0], n.runs[1]
	require.NoError(t, n.writeRun(pinned))
	require.NoError(t, n.writeRun(fenced))
	rt := n.node.Engine(pinned).Runtime()
	target := rt.AppliedLSN()
	unpin := rt.PinWAL(target)
	defer unpin()
	_, _, _, err := n.node.Engine(fenced).Fence()
	require.NoError(t, err)
	before := n.node.Engine(fenced).Runtime().CheckpointLSN()
	result, err := n.node.PrepareForRestart(n.ctx)
	require.NoError(t, err)
	require.Equal(t, 1, result.Skipped)
	require.LessOrEqual(t, n.wal().Checkpoint(pinned), target)
	require.Equal(t, before, n.node.Engine(fenced).Runtime().CheckpointLSN())
	require.LessOrEqual(t, n.wal().Checkpoint(fenced), before+1)
	unpin()
	_, err = n.node.PrepareForRestart(n.ctx)
	require.NoError(t, err)
	require.Greater(t, n.wal().Checkpoint(pinned), target)
}

func TestPrepareForRestartCancelDuringCheckpoint(t *testing.T) {
	n := newStuckWALNode(t, 7846)
	id := n.queues[0]
	require.NoError(t, n.writeQueue(id))
	q := n.node.QueueGroup(id)
	entered := make(chan struct{})
	store := struct {
		waitingReclaimStore
		runtimeProviderStore
	}{waitingReclaimStore{q, entered}, q}
	ms := n.mounted(id)
	ms.store = store
	defer func() { ms.store = q }()

	ctx, cancel := context.WithCancel(n.ctx)
	defer cancel()
	done := make(chan error, 1)
	// a snapshot owns the checkpoint lock.  shutdown must be able to
	// cancel the wait before the snapshot releases the lock.
	require.NoError(t, q.Runtime().WithReclaim(func() error {
		go func() {
			_, err := n.node.PrepareForRestart(ctx)
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("checkpoint did not start")
		}
		_, err := n.node.PrepareForRestart(ctx)
		require.ErrorContains(t, err, "already in progress")
		cancel()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(3 * time.Second):
			t.Fatal("checkpoint did not stop on cancellation")
		}
		return nil
	}))
}
