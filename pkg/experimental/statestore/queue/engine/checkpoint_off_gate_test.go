package engine

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// the 0x13 write runs with coldGateMu unlocked, so spills, retires and
// enqueues can run during it.  the commit must use the values of the cut.
// with live values it can delete an index key that the checkpoint on disk
// still needs, or mark work as saved that the checkpoint does not contain.
func TestCheckpointCommitUsesCutValues(t *testing.T) {
	e := newIdxDrainEnv(t, 0)
	ctx := context.Background()
	e.checkpoint(ctx)

	e.put(0, 4, 1)
	e.retire(0, 2, 1)
	e.tbl.coldGateMu.Lock()
	e.tbl.pendingHintWrites = maxColdRelocations
	e.tbl.coldGateMu.Unlock()
	e.enqueue()
	cutApplied := e.tbl.AppliedLSN()

	var cutTombSafe uint64
	e.store.afterWrite = func() {
		require.True(t, e.tbl.coldGateMu.TryLock(), "coldGateMu is locked during the checkpoint write")
		cutTombSafe = e.tbl.liveColdTombSafeLSNLocked()
		e.tbl.evictedShallowTombSafeLSNAtomic.Store(1)
		e.tbl.pendingHintWrites += 3
		e.tbl.recordPendingRunIdxDeletesLocked(e.tbl.currentSpillEpoch.Load(), ColdRunDeleteKeys{
			Runs: [][16]byte{{1}},
		})
		e.tbl.coldGateMu.Unlock()
		e.put(4, 2, 1)
		e.retire(2, 2, 1)
		e.enqueue()
	}
	_, wrote, err := e.tbl.SpillAndCheckpoint(ctx, cutApplied)
	e.store.afterWrite = nil
	require.NoError(t, err)
	require.True(t, wrote)

	require.Equal(t, cutApplied, e.tbl.CheckpointLSN())
	require.Less(t, cutApplied, e.tbl.AppliedLSN())
	require.Equal(t, e.store.durableEpoch, e.tbl.committedSpillEpoch.Load())
	require.Greater(t, e.tbl.currentSpillEpoch.Load(), e.tbl.committedSpillEpoch.Load())
	require.NotEqual(t, uint64(1), cutTombSafe)
	require.Equal(t, cutTombSafe, e.tbl.ckptTombSafeLSN.Load())
	e.tbl.coldGateMu.Lock()
	hintWrites := e.tbl.pendingHintWrites
	runDeletes := len(e.tbl.pendingRunIdxDeletes)
	e.tbl.coldGateMu.Unlock()
	require.Equal(t, uint64(3), hintWrites, "hints written after the cut need the next checkpoint")
	require.Equal(t, 1, runDeletes, "run keys retired after the cut need the next checkpoint")
	require.Equal(t, 2, e.idx.itemKeys, "only keys retired before the cut are deleted")

	e.tbl.evictedShallowTombSafeLSNAtomic.Store(0)
	e.checkpoint(ctx)
	require.Equal(t, 4, e.idx.itemKeys)
	e.tbl.coldGateMu.Lock()
	runDeletes = len(e.tbl.pendingRunIdxDeletes)
	e.tbl.coldGateMu.Unlock()
	require.Zero(t, runDeletes)
}

// Close must wait for a checkpoint that writes with coldGateMu unlocked.
// without this, the 0x13 lands after Close, and the next Table can restore
// from a checkpoint that the closed Table wrote.
func TestCloseWaitsForCheckpointWrite(t *testing.T) {
	e := newIdxDrainEnv(t, 0)
	ctx := context.Background()
	e.checkpoint(ctx)
	e.enqueue()
	ckptLSN := e.tbl.CheckpointLSN()

	inWrite := make(chan struct{})
	release := make(chan struct{})
	e.store.afterWrite = func() {
		close(inWrite)
		<-release
	}
	ckptErr := make(chan error, 1)
	go func() {
		_, _, err := e.tbl.SpillAndCheckpoint(ctx, e.tbl.AppliedLSN())
		ckptErr <- err
	}()
	<-inWrite

	closed := make(chan struct{})
	go func() {
		_ = e.tbl.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned while the checkpoint write ran")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	require.ErrorIs(t, <-ckptErr, queue.ErrClosed)
	<-closed
	require.Equal(t, ckptLSN, e.tbl.CheckpointLSN())
}

// a restore between the cut and the commit replaces the Table state that the
// cut describes.  the commit must change nothing.
func TestCheckpointCommitAfterRestoreChangesNothing(t *testing.T) {
	e := newIdxDrainEnv(t, 0)
	ctx := context.Background()
	e.checkpoint(ctx)
	e.put(0, 2, 1)
	e.retire(0, 2, 1)
	e.enqueue()
	ckptLSN := e.tbl.CheckpointLSN()
	epoch := e.tbl.committedSpillEpoch.Load()
	tombSafe := e.tbl.ckptTombSafeLSN.Load()

	e.store.afterWrite = func() {
		e.tbl.restoreGen.Add(1)
	}
	_, wrote, err := e.tbl.SpillAndCheckpoint(ctx, e.tbl.AppliedLSN())
	e.store.afterWrite = nil
	require.NoError(t, err)
	require.False(t, wrote)
	require.Equal(t, ckptLSN, e.tbl.CheckpointLSN())
	require.Equal(t, epoch, e.tbl.committedSpillEpoch.Load())
	require.Equal(t, tombSafe, e.tbl.ckptTombSafeLSN.Load())
	require.Zero(t, e.idx.itemKeys)
}
