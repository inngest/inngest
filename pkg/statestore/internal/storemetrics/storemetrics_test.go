package storemetrics

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

var tailTestSeq atomic.Int64

// bucketOf returns the bucket index a histogram places v into.
func bucketOf(bounds []float64, v int64) int {
	i := 0
	for i < len(bounds) && float64(v) > bounds[i] {
		i++
	}
	return i
}

func TestBucketValueFallsInItsBucket(t *testing.T) {
	allBounds := []struct {
		name   string
		bounds []float64
	}{
		{name: "latency", bounds: metrics.StatestoreLatencyBoundaries},
		{name: "maintenance_duration", bounds: metrics.StatestoreMaintenanceDurationBoundaries},
		{name: "transfer_duration", bounds: metrics.StatestoreTransferDurationBoundaries},
		{name: "lag_lsn", bounds: metrics.StatestoreLagLSNBoundaries},
		{name: "lag_bytes", bounds: metrics.StatestoreLagBytesBoundaries},
		{name: "payload_bytes", bounds: metrics.StatestorePayloadBytesBoundaries},
	}

	for _, tc := range allBounds {
		t.Run(tc.name, func(t *testing.T) {
			require.Less(t, len(tc.bounds), maxBuckets)
			for i := 0; i <= len(tc.bounds); i++ {
				require.Equal(t, i, bucketOf(tc.bounds, BucketValue(tc.bounds, i)), "bucket %d of %v", i, tc.bounds)
			}
		})
	}
}

func TestHistCountsSnapshotAndFlushes(t *testing.T) {
	ctx := context.Background()
	bounds := metrics.StatestorePayloadBytesBoundaries

	var h Hist
	samples := []int64{0, 64, 65, 256, 1024, 4 * 1024, 9 * 1024 * 1024}
	for _, v := range samples {
		h.Observe(bounds, v)
	}

	require.Equal(t, int64(2), h.Count(0))           // 0, 64 -> <= 64
	require.Equal(t, int64(2), h.Count(1))           // 65, 256 -> <= 256
	require.Equal(t, int64(1), h.Count(2))           // 1024 -> <= 1024
	require.Equal(t, int64(1), h.Count(3))           // 4096 -> <= 4096
	require.Equal(t, int64(1), h.Count(len(bounds))) // 9 MiB -> overflow

	snap := h.Snapshot(bounds)
	require.Len(t, snap, len(bounds)+1)
	require.Equal(t, int64(2), snap[0])
	require.Equal(t, int64(2), snap[1])
	require.Equal(t, int64(1), snap[2])
	require.Equal(t, int64(1), snap[3])
	require.Equal(t, int64(1), snap[len(bounds)])

	// Flush into a real OTel PreparedHistogram and verify bucket counts match.
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		_ = mp.Shutdown(context.Background())
	})

	p, err := metrics.PrepareStatestorePayloadBytes(ctx, metrics.HistogramOpt{
		PkgName: PkgName,
		Meter:   mp.Meter("storemetrics_test"),
		Tags:    map[string]any{"shard_kind": "run", "direction": "in"},
	})
	require.NoError(t, err)

	h.Flush(ctx, bounds, p)
	for i := 0; i <= len(bounds); i++ {
		require.Zero(t, h.Count(i))
	}

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 1)

	histData, ok := rm.ScopeMetrics[0].Metrics[0].Data.(metricdata.Histogram[int64])
	require.True(t, ok)
	require.Len(t, histData.DataPoints, 1)
	dp := histData.DataPoints[0]
	require.Equal(t, uint64(len(samples)), dp.Count)
	require.Equal(t, []uint64{2, 2, 1, 1, 0, 0, 0, 0, 0, 0, 1}, dp.BucketCounts)

	// Flushing with nil PreparedHistogram drains without panicking.
	h.Observe(bounds, 512)
	h.Flush(ctx, bounds, nil)
	for i := 0; i <= len(bounds); i++ {
		require.Zero(t, h.Count(i))
	}
}

func TestEvents(t *testing.T) {
	type call struct {
		pkg  string
		n    int64
		tags map[string]any
	}
	var calls []call
	ev1 := &Event{
		Add: func(_ context.Context, n int64, opts metrics.CounterOpt) {
			calls = append(calls, call{pkg: opts.PkgName, n: n, tags: opts.Tags})
		},
		Tag1: "reason",
	}
	ev2 := &Event{
		Add: func(_ context.Context, n int64, opts metrics.CounterOpt) {
			calls = append(calls, call{pkg: opts.PkgName, n: n, tags: opts.Tags})
		},
		Tag1: "shard_kind",
		Tag2: "reason",
	}

	var e Events
	e.Inc(ev1, "ack_timeout", "")
	e.Inc(ev1, "ack_timeout", "")
	e.Add(ev1, 0, "ignored", "")
	e.Add(ev2, 3, "run", "overloaded")

	require.Equal(t, map[[2]string]int64{{"ack_timeout", ""}: 2}, e.Snapshot(ev1))
	require.Equal(t, map[[2]string]int64{{"run", "overloaded"}: 3}, e.Snapshot(ev2))

	e.Flush(context.Background())
	require.Empty(t, e.Snapshot(ev1))
	require.Empty(t, e.Snapshot(ev2))

	require.Len(t, calls, 2)
	byReason := map[string]call{}
	for _, c := range calls {
		require.Equal(t, PkgName, c.pkg)
		byReason[c.tags["reason"].(string)] = c
	}
	require.Equal(t, int64(2), byReason["ack_timeout"].n)
	require.Equal(t, map[string]any{"reason": "ack_timeout"}, byReason["ack_timeout"].tags)
	require.Equal(t, int64(3), byReason["overloaded"].n)
	require.Equal(t, map[string]any{"shard_kind": "run", "reason": "overloaded"}, byReason["overloaded"].tags)
}

func TestHistBoundsSafety(t *testing.T) {
	ctx := context.Background()

	// Empty bounds must not panic in BucketValue, Observe, Snapshot, or Flush.
	require.Equal(t, int64(0), BucketValue(nil, 0))
	require.Equal(t, int64(0), BucketValue([]float64{}, 3))
	var empty Hist
	empty.Observe(nil, 42)
	require.Equal(t, int64(1), empty.Count(0))
	require.Equal(t, []int64{1}, empty.Snapshot(nil))
	empty.Flush(ctx, nil, nil)
	require.Zero(t, empty.Count(0))

	// 18 boundaries fit within maxBuckets=32 without clamping.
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
	require.Len(t, h40.Snapshot(bounds40), maxBuckets)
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

	// Above maxFlushRecords: proportionally scaled down and bounded without
	// inflating sub-1 tail counts.
	huge := []int64{750_000, 249_000, 0, 1_000}
	recorded = map[int64]int64{}
	var totalRecorded int64
	flushBuckets(ctx, bounds, huge, 1_000_000, func(_ context.Context, v int64) {
		recorded[v]++
		totalRecorded++
	})
	require.Equal(t, int64(maxFlushRecords), totalRecorded)
	require.InDelta(t, float64(maxFlushRecords)*0.75, float64(recorded[BucketValue(bounds, 0)]), 1)
	require.InDelta(t, float64(maxFlushRecords)*0.249, float64(recorded[BucketValue(bounds, 1)]), 1)
	require.Zero(t, recorded[BucketValue(bounds, 2)])
	// 0.1% tail bucket scales proportionally (~16 out of 16384).
	require.InDelta(t, float64(maxFlushRecords)*0.001, float64(recorded[BucketValue(bounds, 3)]), 1)
}

func TestHistFlushScalingDoesNotInflateSingleTailOutlier(t *testing.T) {
	ctx := context.Background()
	bounds := metrics.StatestoreLatencyBoundaries
	tailBucket := len(bounds)

	// 1. Single flush via Hist.Flush into a real OTel PreparedHistogram:
	// 160,000 fast samples (<= 25us) + 1 extreme tail outlier (> 5s).
	// True tail share is 1/160,001 (~0.000625%), so p99.9 must stay in bucket 0
	// and the tail share must not be artificially inflated ~40x.
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		_ = mp.Shutdown(context.Background())
	})

	p, err := metrics.PrepareHistogram(ctx, metrics.HistogramOpt{
		PkgName:    PkgName,
		MetricName: fmt.Sprintf("storemetrics_tail_outlier_test_%d", tailTestSeq.Add(1)),
		Boundaries: bounds,
		Meter:      mp.Meter("storemetrics_tail_test"),
		Tags:       map[string]any{"op": "get", "shard_kind": "run"},
	})
	require.NoError(t, err)

	var h Hist
	h.counts[0].Store(160_000)
	h.counts[tailBucket].Store(1)
	h.Flush(ctx, bounds, p)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 1)
	histData, ok := rm.ScopeMetrics[0].Metrics[0].Data.(metricdata.Histogram[int64])
	require.True(t, ok)
	require.Len(t, histData.DataPoints, 1)
	dp := histData.DataPoints[0]

	require.LessOrEqual(t, dp.Count, uint64(maxFlushRecords+maxBuckets))
	require.Greater(t, dp.BucketCounts[0], uint64(0))
	tailShare := float64(dp.BucketCounts[tailBucket]) / float64(dp.Count)
	require.Less(t, tailShare, 0.0001, "single 1-in-160k outlier must not inflate tail share (got %.6f)", tailShare)
	// p99.9 must remain in bucket 0 (fast path), not the tail bucket.
	require.GreaterOrEqual(t, float64(dp.BucketCounts[0])/float64(dp.Count), 0.999)

	// 2. Across 10 repeated identical flushes (1,600,000 fast + 10 tail outliers),
	// fractional carry accumulates mass and emits the outlier at its true ~1/160k rate.
	for range 9 {
		h.counts[0].Store(160_000)
		h.counts[tailBucket].Store(1)
		h.Flush(ctx, bounds, p)
	}
	var rm10 metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm10))
	dp10 := rm10.ScopeMetrics[0].Metrics[0].Data.(metricdata.Histogram[int64]).DataPoints[0]
	require.Equal(t, uint64(1), dp10.BucketCounts[tailBucket], "expected 10 flushes of 1/160k mass (~1.024) to emit exactly 1 tail record")
	multiTailShare := float64(dp10.BucketCounts[tailBucket]) / float64(dp10.Count)
	require.InDelta(t, 1.0/160_001.0, multiTailShare, 2e-6)

	// 3. Stateless flushBuckets also does not inflate a single 1-in-160k outlier.
	counts := make([]int64, len(bounds)+1)
	counts[0] = 160_000
	counts[tailBucket] = 1
	recorded := map[int64]int64{}
	flushBuckets(ctx, bounds, counts, 160_001, func(_ context.Context, v int64) {
		recorded[v]++
	})
	require.Equal(t, int64(maxFlushRecords), recorded[BucketValue(bounds, 0)])
	require.Zero(t, recorded[BucketValue(bounds, tailBucket)])
}

func TestBits(t *testing.T) {
	var empty []int
	Bits(0, func(i int) { empty = append(empty, i) })
	require.Empty(t, empty)

	mask := uint64(1<<0) | uint64(1<<5) | uint64(1<<31) | uint64(1<<63)
	var got []int
	Bits(mask, func(i int) { got = append(got, i) })
	require.Equal(t, []int{0, 5, 31, 63}, got)
}
