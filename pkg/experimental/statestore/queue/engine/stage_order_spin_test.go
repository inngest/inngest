package engine

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// a stage that waits between its WAL append and its hook stops apply below
// its LSN.  a caller that waits in Finish for a later record must not make the
// applier run again and again until the stage finishes, which uses CPU for no
// progress.
func TestStageOrder_GapDoesNotSpinApply(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(7002)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:    71,
		VShard:     71,
		WAL:        w,
		Clock:      clk,
		Term:       1,
		DeferApply: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sh.Close() })
	tbl := sh.Table()
	now := clk.NowMS()

	enqueue := func(id string) error {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: makePtr(42, 420, 1),
			ItemID:  []byte(id),
			GroupID: makeGroupIDWithTS(now, 1),
			AtMS:    now,
			Payload: []byte("p"),
		})
		return err
	}
	// the table has applied state before the gap opens.
	require.NoError(t, enqueue("warm"))

	paused := make(chan struct{})
	release := make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	var passes, trails atomic.Int64
	var counting atomic.Bool
	sim.SetPointHook(func(point string) {
		if point == "shard.stage.before_hook" && armed.CompareAndSwap(true, false) {
			close(paused)
			<-release
		}
		if counting.Load() {
			switch point {
			case "shard.apply.before_step":
				passes.Add(1)
			case "queue.apply.before_trail":
				trails.Add(1)
			}
		}
	})
	var once sync.Once
	rel := func() { once.Do(func() { close(release) }) }
	t.Cleanup(func() {
		rel()
		sim.SetPointHook(nil)
	})

	firstErr := make(chan error, 1)
	go func() { firstErr <- enqueue("in-flight") }()
	<-paused
	secondErr := make(chan error, 1)
	go func() { secondErr <- enqueue("waiter") }()
	waitUntil(t, 10*time.Second, nil, func() bool {
		return len(overlayLSNs(tbl)) == 1 && tbl.committed.Load() >= overlayLSNs(tbl)[0]
	}, "second record committed in the overlay")

	counting.Store(true)
	const window = 200 * time.Millisecond
	time.Sleep(window)
	counting.Store(false)
	p, tr := passes.Load(), trails.Load()
	t.Logf("gap open %v: apply passes=%d trailing advances=%d", window, p, tr)
	require.Less(t, p, int64(20), "apply passes while the gap is open")

	rel()
	require.NoError(t, <-firstErr)
	require.NoError(t, <-secondErr)
}
