package engine

import (
	"bytes"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/stretchr/testify/require"
)

func TestLiveRunCensusAges(t *testing.T) {
	h := newCrashEnv(t, 5549)
	h.open()
	defer h.eng.Close()
	e := h.eng
	e.maintInterval = 5 * time.Second
	now := h.clock.NowMS()
	for _, d := range liveRunAgeLimits {
		h.create(h.rng.NewULID(uint64(now-d.Milliseconds())), "", nil)
		h.create(h.rng.NewULID(uint64(now-d.Milliseconds()-1)), "", nil)
	}
	h.create(h.rng.NewULID(uint64(now+1000)), "", nil)
	deleted := h.newID()
	h.create(deleted, "", nil)
	require.NoError(t, engDelete(h.ctx, e, deleted))

	var scan liveRunScan
	for range 59 {
		scan.step(e)
		require.Zero(t, e.LiveRunCensus())
	}
	scan.step(e)
	first := e.LiveRunCensus()
	require.Equal(t, [9]int64{2, 2, 2, 2, 2, 2, 2, 2, 1}, first.Runs)
	for i, count := range first.Runs {
		require.Equal(t, count*4096, first.Bytes[i])
	}

	h.create(h.newID(), "", nil)
	scan.step(e)
	require.Equal(t, first, e.LiveRunCensus())
	e.rt.SetFenced(true)
	e.UnfenceFollower(e.Term() + 1)
	require.True(t, e.rt.ReplicaOnly())
	require.Zero(t, e.LiveRunCensus())
	for range 60 {
		scan.step(e)
	}
	require.Zero(t, e.LiveRunCensus())
	e.Unfence(e.Term() + 1)
	for range 59 {
		scan.step(e)
		require.Zero(t, e.LiveRunCensus())
	}
	scan.step(e)
	require.Equal(t, int64(3), e.LiveRunCensus().Runs[0])
}

func TestLiveRunCensusBytes(t *testing.T) {
	h := newCrashEnv(t, 5550)
	h.open()
	defer h.eng.Close()
	e := h.eng
	e.maintInterval = 5 * time.Minute
	var scan liveRunScan
	check := func(coldBytes int64) {
		t.Helper()
		require.NoError(t, e.FlushPendingReplicatedContext(h.ctx))
		before := h.coldFS.Stats().BytesRead
		scan.step(e)
		require.Equal(t, before, h.coldFS.Stats().BytesRead)
		c := e.LiveRunCensus()
		require.Equal(t, int64(1), c.Runs[0])
		require.Equal(t, e.SlabStats().AllocatedBytes+coldBytes, c.Bytes[0])
	}
	id := h.newID()
	h.create(id, "", bytes.Repeat([]byte("x"), 512<<10))
	check(0)
	require.NoError(t, e.FlushRun(id))
	check(cold.BlockSize + cold.PageSize)
	_, err := engAppendItem(h.ctx, e, id, "small", []byte("x"), 0)
	require.NoError(t, err)
	check(cold.BlockSize + cold.PageSize)
	require.NoError(t, e.FlushRun(id))
	check(cold.BlockSize + 2*cold.PageSize)
	require.NoError(t, engDelete(h.ctx, e, id))
	id = h.newID()
	h.create(id, "", nil)
	require.NoError(t, e.FlushRun(id))
	check(cold.PageSize)
}
