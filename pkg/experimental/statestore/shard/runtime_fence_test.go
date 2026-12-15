package shard

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type countingFenceObserver struct {
	NopLifecycleObserver
	fenced atomic.Int32
}

func (o *countingFenceObserver) OnFenced() { o.fenced.Add(1) }

// TestFenceCallsOnFencedWhenWALFlushFails checks that a Fence whose WAL flush
// fails still tells the lifecycle observer.  without the callback the queue
// keeps sending ready notifications for a shard that no longer accepts writes.
func TestFenceCallsOnFencedWhenWALFlushFails(t *testing.T) {
	t.Parallel()

	fs := sim.NewSimFS(sim.NewRand(611))
	w, err := wal.Open(fs, wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	eng := newListTestEngine(1<<20, 100)
	rt, err := OpenRuntime(context.Background(), RuntimeConfig{
		ShardID:           611,
		RecordType:        wal.RecUpdateMeta,
		VisibilityMode:    VisibilityApplied,
		Engine:            eng,
		WAL:               w,
		Term:              1,
		ApplierMinBackoff: time.Millisecond,
		ApplierMaxBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	obs := &countingFenceObserver{}
	rt.SetLifecycleObserver(obs)

	errSync := errors.New("injected wal fsync failure")
	fs.InjectPermanentSyncError(errSync)
	st, err := eng.StageOnly(rt, listTestOp{
		Key: "k",
		Val: "v",
	})
	require.NoError(t, err)
	require.Error(t, w.WaitDurable(st.Append))

	_, _, _, err = rt.Fence()
	require.Error(t, err)
	require.Equal(t, int32(1), obs.fenced.Load(), "fence with a failed WAL flush did not call OnFenced")
}
