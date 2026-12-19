package metrics

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestParseAttributes(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name     string
		attrs    map[string]any
		expected []attribute.KeyValue
	}{
		{
			name: "should be able to parse multiple types of data",
			attrs: map[string]any{
				"string": "world",
				"int":    200,
				"int64":  100000000000000,
				"uint":   uint(10),
				"float":  0.2,
				"bool":   true,
				"uuid":   uuid.MustParse("a8267138-39c2-4a36-8fa3-ed530b765006"),
			},
			expected: []attribute.KeyValue{
				{Key: attribute.Key("string"), Value: attribute.StringValue("world")},
				{Key: attribute.Key("int"), Value: attribute.IntValue(200)},
				{Key: attribute.Key("int64"), Value: attribute.IntValue(100000000000000)},
				{Key: attribute.Key("uint"), Value: attribute.Int64Value(10)},
				{Key: attribute.Key("float"), Value: attribute.Float64Value(0.2)},
				{Key: attribute.Key("bool"), Value: attribute.BoolValue(true)},
				{Key: attribute.Key("uuid"), Value: attribute.StringValue("a8267138-39c2-4a36-8fa3-ed530b765006")},
			},
		},
		{
			name: "unsupported type will be ignored",
			attrs: map[string]any{
				"string":  "world",
				"int":     200,
				"unknown": map[string]string{},
			},
			expected: []attribute.KeyValue{
				{Key: attribute.Key("string"), Value: attribute.StringValue("world")},
				{Key: attribute.Key("int"), Value: attribute.IntValue(200)},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := parseAttributes(ctx, test.attrs)
			require.ElementsMatch(t, test.expected, result)
		})
	}
}

func TestPreparedHistogramRecordZeroAllocs(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	isolateMetricsRegistry(t, reader)

	ctx := context.Background()
	p, err := PrepareHistogram(ctx, HistogramOpt{
		PkgName:    "test_prepared_hist",
		MetricName: "prepared_zero_alloc_test",
		Tags:       map[string]any{"op": "claim"},
	})
	require.NoError(t, err)

	// Warm up OTel SDK internal attribute-set aggregation map once.
	p.Record(ctx, 1)

	const runs = 100
	allocs := testing.AllocsPerRun(runs, func() {
		p.Record(ctx, 42)
	})
	require.Equal(t, float64(0), allocs)

	// Concurrent -race stress test.
	const workers = 8
	const perWorker = 50
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for i := range perWorker {
				p.Record(ctx, int64(i+1))
			}
		}()
	}
	wg.Wait()

	// Verify observations were actually recorded through the real OTel SDK meter.
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	var gotCount uint64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "inngest_prepared_zero_alloc_test" {
				if hist, ok := m.Data.(metricdata.Histogram[int64]); ok {
					for _, dp := range hist.DataPoints {
						gotCount += dp.Count
					}
				}
			}
		}
	}
	// Expected count: 1 warmup + 1 AllocsPerRun warmup + runs + workers*perWorker.
	wantCount := uint64(1 + 1 + runs + workers*perWorker)
	require.Equal(t, wantCount, gotCount)
}
