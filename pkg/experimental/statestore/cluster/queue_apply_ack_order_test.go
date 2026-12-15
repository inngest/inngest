package cluster

import (
	"context"
	"sync"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestQueueApplyCompleteTraceBeforeFinishAck checks that the runtime trace
// shows the apply of a queue write before the ack of that write.  the queue
// reads at the applied LSN, so a trace with the ack first shows a caller that
// returned before the write was visible.  the point hook stops the applier at
// shard.apply.complete until the ack shows or 500 ms pass.
func TestQueueApplyCompleteTraceBeforeFinishAck(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
	const shardID uint32 = 339
	sh, _, _ := openTestQueueShard(t, clk, shardID, 33_901, false, func(c *QueueShardConfig) {
		c.StartFenced = false
		c.CommitTracking = false
		c.AutoPersist = true
	})
	sh.Unfence(1)

	var (
		mu     sync.Mutex
		events []shard.TraceEvent
	)
	acked := make(chan struct{})
	var ackOnce sync.Once
	sh.Runtime().SetTraceSink(func(ev shard.TraceEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
		if ev.Action == "PrimaryAckWrite" {
			ackOnce.Do(func() { close(acked) })
		}
	})
	t.Cleanup(func() { sh.Runtime().SetTraceSink(nil) })

	var hookOnce sync.Once
	sim.SetPointHook(func(point string) {
		if point != "shard.apply.complete" {
			return
		}
		hookOnce.Do(func() {
			select {
			case <-acked:
			case <-time.After(500 * time.Millisecond):
			}
		})
	})
	t.Cleanup(func() { sim.SetPointHook(nil) })

	resp, err := sh.Table().Enqueue(context.Background(), stqueue.EnqueueReq{
		Pointer: queueTestPtr(1, 10, 339),
		GroupID: queueTestGroupID(1),
		ItemID:  []byte("q-order-1"),
		AtMS:    clk.NowMS(),
		Payload: []byte("payload"),
	})
	require.NoError(t, err)
	sim.SetPointHook(nil)

	mu.Lock()
	defer mu.Unlock()
	applyIdx, ackIdx := -1, -1
	for i, ev := range events {
		switch ev.Action {
		case "ApplyCompleteHead", "ApplyCompleteBatch":
			if applyIdx < 0 && ev.Watermarks.A >= resp.LSN {
				applyIdx = i
			}
		case "PrimaryAckWrite":
			if ackIdx < 0 && ev.RecordID.LSN == resp.LSN {
				ackIdx = i
			}
		}
	}
	require.GreaterOrEqual(t, applyIdx, 0, "no apply trace for LSN %d", resp.LSN)
	require.GreaterOrEqual(t, ackIdx, 0, "no ack trace for LSN %d", resp.LSN)
	require.Less(t, applyIdx, ackIdx, "ack of LSN %d traced before its apply", resp.LSN)
}
