package batch

import (
	"context"
	"crypto/rand"
	"fmt"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution/state/redis_state"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

// TestBulkAppendAfterMaxSizeLowered covers an open batch which already holds more events
// than the function's current maxSize, eg. because the function was synced with a lower
// maxSize while the batch was waiting for its timeout.
func TestBulkAppendAfterMaxSizeLowered(t *testing.T) {
	for _, newEvents := range []int{1, 2} {
		t.Run(fmt.Sprintf("appending %d", newEvents), func(t *testing.T) {
			r := miniredis.RunT(t)
			rc, err := rueidis.NewClient(rueidis.ClientOption{InitAddress: []string{r.Addr()}, DisableCache: true})
			require.NoError(t, err)
			defer rc.Close()

			ctx := context.Background()
			bc := redis_state.NewBatchClient(rc, redis_state.QueueDefaultKey)
			bm := NewRedisBatchManager(bc, nil, WithoutBuffer())

			accountID, fnID := uuid.New(), uuid.New()
			newItems := func(n int) []BatchItem {
				items := make([]BatchItem, n)
				for i := range items {
					items[i] = BatchItem{
						AccountID:  accountID,
						FunctionID: fnID,
						EventID:    ulid.MustNew(ulid.Now(), rand.Reader),
						Event:      event.Event{Name: "test/batch", Data: map[string]any{"i": i}},
					}
				}
				return items
			}
			eventIDs := func(items []BatchItem) []ulid.ULID {
				ids := make([]ulid.ULID, len(items))
				for i, item := range items {
					ids[i] = item.EventID
				}
				return ids
			}

			before := newItems(4)
			fn := inngest.Function{ID: fnID, EventBatch: &inngest.EventBatchConfig{MaxSize: 10, Timeout: "60s"}}
			opened, err := bm.BulkAppend(ctx, before, fn)
			require.NoError(t, err)
			require.Equal(t, "new", opened.Status)

			fn.EventBatch = &inngest.EventBatchConfig{MaxSize: 2, Timeout: "60s"}
			after := newItems(newEvents)
			res, err := bm.BulkAppend(ctx, after, fn)
			require.NoError(t, err)

			// The open batch is over the new limit, so it is closed as it is and every new
			// event goes to the next batch.
			require.Equal(t, "overflow", res.Status)
			require.Equal(t, opened.BatchID, res.BatchID)
			require.Equal(t, 4, res.BatchSize)
			require.Equal(t, newEvents, res.Committed)
			require.Equal(t, newEvents, res.OverflowCount)

			stored, err := bm.RetrieveItems(ctx, accountID, fnID, ulid.MustParse(res.BatchID))
			require.NoError(t, err)
			require.Equal(t, eventIDs(before), eventIDs(stored))

			stored, err = bm.RetrieveItems(ctx, accountID, fnID, ulid.MustParse(res.NextBatchID))
			require.NoError(t, err)
			require.Equal(t, eventIDs(after), eventIDs(stored))

			pointer, err := r.Get(res.BatchPointer)
			require.NoError(t, err)
			require.Equal(t, res.NextBatchID, pointer)
		})
	}
}
