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

func TestHistBoundsSafety(t *testing.T) {
	ctx := context.Background()

	// Empty bounds must not panic in BucketValue, Observe, or Flush.
	require.Equal(t, int64(0), BucketValue(nil, 0))
	require.Equal(t, int64(0), BucketValue([]float64{}, 3))
	var empty Hist
	empty.Observe(nil, 42)
	require.Equal(t, int64(1), empty.Count(0))
	empty.Flush(ctx, nil, nil)
	require.Zero(t, empty.Count(0))

	// 16+ boundaries fit within maxBuckets=32 without clamping.
	bounds18 := make([]float64, 18)
	for i := range bounds18 {
		bounds18[i] = float64((i + 1) * 10)
	}
	var h18 Hist
	h18.Observe(bounds18, 175) // bucket 17
	h18.Observe(bounds18, 999) // overflow bucket 18
	require.Equal(t, int64(1), h18.Count(17))
	require.Equal(t, int64(1), h18.Count(18))
	h18.Flush(ctx, bounds18, nil)
	require.Zero(t, h18.Count(17))
	require.Zero(t, h18.Count(18))

	// More than maxBuckets boundaries clamp safely into maxBuckets-1.
	bounds40 := make([]float64, 40)
	for i := range bounds40 {
		bounds40[i] = float64((i + 1) * 10)
	}
	var h40 Hist
	h40.Observe(bounds40, 10_000)
	require.Equal(t, int64(1), h40.Count(maxBuckets-1))
	require.Equal(t, int64(0), h40.Count(-1))
	require.Equal(t, int64(0), h40.Count(maxBuckets))
	h40.Flush(ctx, bounds40, nil)
	require.Zero(t, h40.Count(maxBuckets-1))
}

func TestHistFlushExactAndScaled(t *testing.T) {
	ctx := context.Background()
	bounds := []float64{10, 100, 1000}

	// Below maxFlushRecords: exact counts are recorded.
	small := []int64{50, 30, 15, 5}
	recorded := map[int64]int64{}
	flushBuckets(ctx, bounds, small, 100, func(_ context.Context, v int64) {
		recorded[v]++
	})
	require.Equal(t, int64(50), recorded[BucketValue(bounds, 0)])
	require.Equal(t, int64(30), recorded[BucketValue(bounds, 1)])
	require.Equal(t, int64(15), recorded[BucketValue(bounds, 2)])
	require.Equal(t, int64(5), recorded[BucketValue(bounds, 3)])

	// Above maxFlushRecords: proportionally scaled down and bounded.
	huge := []int64{750_000, 249_990, 0, 10}
	recorded = map[int64]int64{}
	var totalRecorded int64
	flushBuckets(ctx, bounds, huge, 1_000_000, func(_ context.Context, v int64) {
		recorded[v]++
		totalRecorded++
	})
	require.LessOrEqual(t, totalRecorded, int64(maxFlushRecords+maxBuckets))
	require.InDelta(t, float64(maxFlushRecords)*0.75, float64(recorded[BucketValue(bounds, 0)]), 2)
	require.InDelta(t, float64(maxFlushRecords)*0.25, float64(recorded[BucketValue(bounds, 1)]), 2)
	require.Zero(t, recorded[BucketValue(bounds, 2)])
	// Small non-empty tail bucket keeps at least 1 observation.
	require.Equal(t, int64(1), recorded[BucketValue(bounds, 3)])
}
