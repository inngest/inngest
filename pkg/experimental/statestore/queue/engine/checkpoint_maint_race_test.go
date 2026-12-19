package engine

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// MaintainCold can run while a checkpoint writes its 0x13 with coldGateMu
// unlocked.  if it aborts the epoch of that checkpoint, the scrub deletes the
// index records the checkpoint needs and a restart from it fails.
func TestMaintainColdKeepsEpochOfCheckpointBeingWritten(t *testing.T) {
	t.Run("during_write", func(t *testing.T) { maintainColdDuringCheckpointWrite(t, true) })
	t.Run("control_after_commit", func(t *testing.T) { maintainColdDuringCheckpointWrite(t, false) })
}

func maintainColdDuringCheckpointWrite(t *testing.T, duringWrite bool) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 5, 18, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(9481))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	coldOpts := coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true}
	cq, err := coldqueue.Open(coldOpts)
	require.NoError(t, err)

	idxFS := vfs.NewMem()
	idxOpts := PebbleColdIndexOptions{
		Dir:           "/ckpt-maint-drop",
		FS:            idxFS,
		Cache:         pebble.NewCache(4 << 20),
		MemTableBytes: 2 << 20,
	}
	rawIdx, err := OpenPebbleColdIndex(idxOpts)
	require.NoError(t, err)

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:    1,
		Log:       log,
		Clock:     clk,
		Cold:      cq,
		ColdIndex: rawIdx,
		MaxKHot:   4,
		MinKHot:   2,
	})
	require.NoError(t, err)
	log.BindTable(tbl)

	// C0 has no cold item.
	hotP := makeTestPointerKey(1, 2, 3, 4, 1, 1, 777)
	enqueueFutureJob(t, tbl, hotP, "hot", 1, clk.NowMS())
	_, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	require.True(t, wrote)
	require.Equal(t, int64(0), tbl.ckptColdItemCount)
	tbl.raiseUnscrubbedDropLSN(tbl.checkpointLSN.Load())

	// one far-future item goes cold before C1.
	p := makeTestPointerKey(1, 2, 3, 4, 1, 1, 888)
	resp := enqueueFutureJob(t, tbl, p, "keep", 2, clk.NowMS()+2*time.Minute.Milliseconds())
	tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)
	require.NoError(t, tbl.spillFutureUpToContext(ctx, tbl.persistedCommitLSN.Load()))
	require.Equal(t, int64(1), tbl.Stats().ColdItemCount)

	// cut C1 the way ShardEngineAdapter.Checkpoint does.
	tbl.coldGateMu.Lock()
	cut, err := tbl.checkpointCutUpToUnderColdGateLocked(ctx, math.MaxUint64, nil)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)
	require.NotNil(t, cut)
	require.Equal(t, int64(1), cut.coldItemCount)
	writeErr := cut.write(ctx)
	require.NoError(t, writeErr)

	race := func() {
		clk.Advance(3 * time.Minute)
		_, err := tbl.PromoteDue(ctx, clk.NowMS())
		require.NoError(t, err)
		require.Equal(t, int64(0), tbl.Stats().ColdItemCount)
		_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
		require.NoError(t, err)
	}
	// coldGateMu is unlocked here.  the item leaves cold and MaintainCold runs.
	if duringWrite {
		race()
	}

	tbl.coldGateMu.Lock()
	_, wrote, err = tbl.commitCheckpointUnderColdGateLocked(cut, writeErr)
	tbl.coldGateMu.Unlock()
	cut.recycle()
	require.NoError(t, err)
	require.True(t, wrote)
	if !duringWrite {
		race()
	}
	require.Equal(t, int64(1), tbl.ckptColdItemCount)

	committedEp := tbl.committedSpillEpoch.Load()
	t.Logf("committedEp=%d aborted=%v", committedEp, tbl.coldIdxRawAbortedState())
	for _, r := range tbl.coldIdxRawAbortedState() {
		if r.From <= committedEp && committedEp <= r.To {
			t.Errorf("aborted range %v covers epoch %d of the latest durable checkpoint, which lists 1 cold item", r, committedEp)
		}
	}

	_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
	require.NoError(t, err)
	_, found, err := rawIdx.GetItem(resp.ItemIDHash, committedEp, nil)
	require.NoError(t, err)
	if !found {
		t.Errorf("cold item of the latest durable checkpoint was scrubbed")
	}

	// restart from C1.  the item was cold at C1 and nothing removed it.
	ckpt1, ok := cq.LatestCheckpoint(1)
	require.True(t, ok)
	_ = tbl.Close()
	_ = cq.Close()
	_ = rawIdx.Close()
	cq2, err := coldqueue.Open(coldOpts)
	require.NoError(t, err)
	defer func() { _ = cq2.Close() }()
	require.NoError(t, cq2.Recover(ctx))
	rec, ok := cq2.LatestCheckpoint(1)
	require.True(t, ok)
	require.Equal(t, ckpt1.CheckpointLSN, rec.CheckpointLSN)
	idx2, err := OpenPebbleColdIndex(idxOpts)
	require.NoError(t, err)
	defer func() { _ = idx2.Close() }()
	log2 := NewLocalLog()
	log2.SetBaseLSN(rec.CheckpointLSN)
	tbl2, err := NewTable(TableOptions{
		VShard:    1,
		Log:       log2,
		Clock:     clk,
		Cold:      cq2,
		ColdIndex: idx2,
		MaxKHot:   4,
		MinKHot:   2,
	})
	require.NoError(t, err)
	defer func() { _ = tbl2.Close() }()
	log2.BindTable(tbl2)
	require.NoError(t, tbl2.RestoreFromCheckpoint(rec))
	t.Logf("after restart: coldItemCount=%d", tbl2.Stats().ColdItemCount)
	_, gerr := tbl2.GetItem(ctx, resp.ItemIDHash)
	t.Logf("after restart: GetItem err=%v", gerr)
	_, err = tbl2.PromoteDue(ctx, clk.NowMS())
	require.NoError(t, err)
	cl, err := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: p, MaxItems: 4, OwnerID: [16]byte{1}})
	require.NoError(t, err)
	t.Logf("after restart: claimed=%d", len(cl.Items))
	require.NoError(t, gerr, "item lost after restart from C1")
	require.Len(t, cl.Items, 1, "item lost after restart from C1")
}
