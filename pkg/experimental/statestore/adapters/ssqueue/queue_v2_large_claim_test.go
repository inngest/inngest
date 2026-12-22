package ssqueue_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/util"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestSSQueueV2E2E_LargeJobsOnOnePointer runs the scanner against one pointer
// whose due jobs are larger than one claim response.  every job must arrive
// once with its own payload, and the last small job must not wait forever.
func TestSSQueueV2E2E_LargeJobsOnOnePointer(t *testing.T) {
	logs := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	const (
		maxJob = 3<<20 - 4096
		medium = 700 << 10
	)
	repeat := func(n, size int) []int {
		out := make([]int, n)
		for i := range out {
			out[i] = size
		}
		return out
	}
	mixed := make([]int, 40)
	for i := range mixed {
		mixed[i] = []int{maxJob, 1000, medium, 200 << 10}[i%4]
	}
	cases := []struct {
		name  string
		sizes []int
	}{
		{name: "11x3MiB", sizes: repeat(11, maxJob)},
		{name: "12x3MiB", sizes: repeat(12, maxJob)},
		{name: "32x3MiB", sizes: repeat(32, maxJob)},
		{name: "40x700KB", sizes: repeat(40, medium)},
		{name: "mixed", sizes: mixed},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			tc := newSSQueueV2RF3Cluster(t, 3, 0, 1, 1, 3)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			sh, err := ssqueue.NewCluster(
				ssqueue.NewClusterQueueClient(tc.client),
				ssqueue.NewMemKV(tc.clk),
				ssqueue.WithName("large"),
				ssqueue.WithClientID("large"),
				ssqueue.WithClock(tc.clk),
				ssqueue.WithClaimBatchSize(32),
				ssqueue.WithClaimPollTimeout(200*time.Millisecond),
				ssqueue.WithLeaseTTL(5*time.Minute),
			)
			require.NoError(t, err)
			t.Cleanup(func() { _ = sh.Close() })

			acctID, envID, fnID, runID := uuid.New(), uuid.New(), uuid.New(), ulid.Make()
			body := func(i, size int) string {
				unit := fmt.Sprintf("%s/%d;", tt.name, i)
				return strings.Repeat(unit, size/len(unit)+1)[:size]
			}
			want := map[string]string{}
			sizes := append(append([]int(nil), tt.sizes...), 100)
			for i, size := range sizes {
				tag := fmt.Sprintf("job-%d", i)
				want[tag] = body(i, size)
				it := makeItem(acctID, envID, fnID, runID, tag, queue.KindEdge)
				it.Payload = queue.PayloadEdge{
					Edge: inngest.Edge{
						Outgoing: tag,
						Incoming: want[tag],
					},
				}
				_, err := sh.EnqueueItem(ctx, queue.QueueItem{FunctionID: fnID, WorkspaceID: envID, Data: it}, tc.clk.Now().Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{})
				require.NoError(t, err)
			}

			var (
				mu    sync.Mutex
				seen  = map[string]int{}
				wrong []string
			)
			sem := util.NewTrackingSemaphore(64)
			scanCtx, stop := context.WithCancel(ctx)
			defer stop()
			done := make(chan error, 1)
			go func() {
				done <- sh.Run(scanCtx, queue.QueueScannerRuntime{
					WorkerSemaphore: sem,
					Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
						defer sem.Release(1)
						edge, ok := item.I.Data.Payload.(queue.PayloadEdge)
						mu.Lock()
						seen[edge.Edge.Outgoing]++
						if !ok || edge.Edge.Incoming != want[edge.Edge.Outgoing] {
							wrong = append(wrong, edge.Edge.Outgoing)
						}
						mu.Unlock()
						if err := sh.Dequeue(ctx, item.I, queue.DequeueMatchItemLease()); err != nil {
							t.Errorf("dequeue %s: %v", edge.Edge.Outgoing, err)
						}
						var none queue.DispatchedItem
						return none, nil
					},
				})
			}()
			// an empty queue has no job left to deliver a second time.
			require.Eventually(t, func() bool {
				mu.Lock()
				n := len(seen)
				mu.Unlock()
				if n < len(sizes) {
					return false
				}
				st, err := tc.client.QueueStats(ctx)
				return err == nil && st.BacklogSize == 0 && st.InProgCount == 0
			}, 45*time.Second, 25*time.Millisecond, "jobs were not all delivered")
			stop()
			<-done
			mu.Lock()
			defer mu.Unlock()
			require.Empty(t, wrong)
			for tag := range want {
				require.Equal(t, 1, seen[tag], "deliveries of %s", tag)
			}
			require.NotContains(t, logs.String(), "exceeded MaxQueueBulkResponseBytes")
		})
	}
}
