package coldstore

import (
	"context"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
)

// twice as many heavy queues as heavy streams enqueue in turn.  no queue may
// flush the buffer of another queue on each write.
func TestHeavyQueuesOverStreamLimitDoNotFlushEachOther(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 64<<20, coldlog.ReadBufferPoolConfig{MaxNodeBytes: 64 << 20}, func(c *Config) {
		c.DeferAutoSSTFlush = true
	})
	defer h.close()
	const (
		queues   = uint64(2 * DefaultMaxOpenHeavyStreams)
		perQueue = 500
	)
	due := h.clk.NowMS() + 5_000
	var seq uint64
	for range perQueue {
		for q := uint64(1); q <= queues; q++ {
			seq++
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID:    q,
				AtMS:       due,
				ItemKey:    makeTestItemKey(seq),
				EnqueueSeq: seq,
				WALSeq:     seq,
				Payload:    makePayload(seq, 1200),
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	st := h.store.Stats()
	if st.HeavyQueuePromotions != queues {
		t.Fatalf("%d heavy queues, want %d", st.HeavyQueuePromotions, queues)
	}
	if st.SpillFlushes == 0 || seq/st.SpillFlushes < 50 {
		t.Fatalf("%d items used %d flushes, want at least 50 items per flush", seq, st.SpillFlushes)
	}
	t.Logf("items per flush=%d peak pool=%d MiB", seq/st.SpillFlushes, st.SpillPoolPeakBytes>>20)

	for q := uint64(1); q <= queues; q++ {
		items, err := h.store.ScanDueOrder(ctx, q, due, perQueue+1)
		if err != nil || len(items) != perQueue {
			t.Fatalf("queue %d has %d items, %v, want %d", q, len(items), err, perQueue)
		}
	}
}
