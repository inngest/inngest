package storemetrics

import (
	"context"
	"testing"

	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/stretchr/testify/require"
)

// bucketOf is the bucket a histogram puts v in.
func bucketOf(bounds []float64, v int64) int {
	i := 0
	for i < len(bounds) && float64(v) > bounds[i] {
		i++
	}
	return i
}

func TestBucketValueFallsInItsBucket(t *testing.T) {
	for _, bounds := range [][]float64{
		metrics.ConstraintStoreLatencyBoundaries,
		metrics.ConstraintStoreFrameBoundaries,
	} {
		require.Less(t, len(bounds), maxBuckets)
		for i := 0; i <= len(bounds); i++ {
			require.Equal(t, i, bucketOf(bounds, BucketValue(bounds, i)), "bucket %d of %v", i, bounds)
		}
	}
}

func TestHistCountsAndFlushes(t *testing.T) {
	bounds := metrics.ConstraintStoreFrameBoundaries
	var h Hist
	for _, v := range []int64{0, 1, 2, 3, 600, 5000} {
		h.Observe(bounds, v)
	}
	require.Equal(t, int64(2), h.Count(0))
	require.Equal(t, int64(1), h.Count(1))
	require.Equal(t, int64(1), h.Count(2))
	require.Equal(t, int64(1), h.Count(10))
	require.Equal(t, int64(1), h.Count(len(bounds)))

	h.Flush(context.Background(), bounds, nil)
	for i := 0; i <= len(bounds); i++ {
		require.Zero(t, h.Count(i))
	}
}

func TestEvents(t *testing.T) {
	var got []map[string]any
	var sum int64
	ev := &Event{
		Add: func(_ context.Context, n int64, opts metrics.CounterOpt) {
			got = append(got, opts.Tags)
			sum += n
		},
		Tag1: "reason",
	}
	var e Events
	e.Inc(ev, "ack_timeout", "")
	e.Inc(ev, "ack_timeout", "")
	e.Add(ev, 0, "stream_broken", "")
	require.Equal(t, map[[2]string]int64{{"ack_timeout", ""}: 2}, e.Snapshot(ev))

	e.Flush(context.Background())
	require.Equal(t, []map[string]any{{"reason": "ack_timeout"}}, got)
	require.Equal(t, int64(2), sum)
	require.Empty(t, e.Snapshot(ev))
}
