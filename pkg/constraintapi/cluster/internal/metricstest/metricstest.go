// Package metricstest reads the metrics of the store in tests.  only test
// files import it.
package metricstest

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

var (
	once   sync.Once
	reader *sdkmetric.ManualReader
)

// Reader returns a reader of the global meter provider.  the first call
// sets the provider for the whole test binary, because package metrics
// keeps every instrument it made and a later provider does not get them.
func Reader() *sdkmetric.ManualReader {
	once.Do(func() {
		reader = sdkmetric.NewManualReader()
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	})
	return reader
}

// Point is one series of one metric.
type Point struct {
	Name  string
	Attrs attribute.Set
	// Value is the value of a counter or gauge, or the count of a
	// histogram.
	Value int64
}

// Collect returns every series whose metric name starts with prefix.
func Collect(t testing.TB, prefix string) []Point {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, Reader().Collect(context.Background(), &rm))
	var out []Point
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if !strings.HasPrefix(m.Name, prefix) {
				continue
			}
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					out = append(out, Point{
						Name:  m.Name,
						Attrs: p.Attributes,
						Value: p.Value,
					})
				}
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					out = append(out, Point{
						Name:  m.Name,
						Attrs: p.Attributes,
						Value: p.Value,
					})
				}
			case metricdata.Histogram[int64]:
				for _, p := range d.DataPoints {
					out = append(out, Point{
						Name:  m.Name,
						Attrs: p.Attributes,
						Value: int64(p.Count),
					})
				}
			}
		}
	}
	return out
}

// Sum returns the sum of the values of every series of the metric name whose
// attributes include every key and value of tags.
func Sum(t testing.TB, name string, tags map[string]string) int64 {
	t.Helper()
	var sum int64
	for _, p := range Collect(t, name) {
		if p.Name != name {
			continue
		}
		match := true
		for k, v := range tags {
			if got, ok := p.Attrs.Value(attribute.Key(k)); !ok || got.Emit() != v {
				match = false
			}
		}
		if match {
			sum += p.Value
		}
	}
	return sum
}

// HistogramSum returns the sum of every observation of the histogram name,
// over all its series.
func HistogramSum(t testing.TB, name string) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, Reader().Collect(context.Background(), &rm))
	var sum int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if d, ok := m.Data.(metricdata.Histogram[int64]); ok && m.Name == name {
				for _, p := range d.DataPoints {
					sum += p.Sum
				}
			}
		}
	}
	return sum
}

// CheckTags fails the test when a series whose name starts with prefix has
// a tag key outside allowed, or a tag value that contains one of forbidden.
// node names and addresses go in forbidden.
func CheckTags(t testing.TB, prefix string, allowed []string, forbidden []string) []Point {
	t.Helper()
	points := Collect(t, prefix)
	for _, p := range points {
		for _, kv := range p.Attrs.ToSlice() {
			require.Contains(t, allowed, string(kv.Key), "metric %s has tag %s=%s", p.Name, kv.Key, kv.Value.Emit())
			for _, f := range forbidden {
				require.NotContains(t, kv.Value.Emit(), f, "metric %s has tag %s=%s", p.Name, kv.Key, kv.Value.Emit())
			}
		}
	}
	return points
}
