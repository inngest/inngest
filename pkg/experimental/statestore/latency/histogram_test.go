package latency

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHistogramMerge(t *testing.T) {
	var fast, slow Histogram
	require.Zero(t, fast.Quantile(.99))
	for range 98 {
		fast.Observe(25)
	}
	slow.Observe(100_000)
	slow.Observe(100_001)
	fast.Merge(slow)
	require.EqualValues(t, 100, fast.Count)
	require.EqualValues(t, 25, fast.Quantile(.50))
	require.EqualValues(t, 100_000, fast.Quantile(.99))
	require.EqualValues(t, 100_001, fast.Quantile(.999))
	require.EqualValues(t, 1, fast.Above100MS())
	require.Equal(t, 2024.51, fast.MeanUS())
	wire, err := json.Marshal(fast)
	require.NoError(t, err)
	require.Contains(t, string(wire), `"p99_us":100000`)
	var got Histogram
	require.NoError(t, json.Unmarshal(wire, &got))
	require.Equal(t, fast, got)
}

func TestHistogramBounds(t *testing.T) {
	var h Histogram
	for i, b := range BoundsUS() {
		h.Observe(b)
		require.EqualValues(t, 1, h.Bins[i])
	}
	h.Observe(5_000_000_000)
	require.EqualValues(t, 1, h.Bins[31])
	require.EqualValues(t, 5_000_000_000, h.Quantile(1))
	h.Bins[0] = math.MaxUint32
	h.Observe(0)
	h.Merge(h)
	require.EqualValues(t, math.MaxUint32, h.Bins[0])
}
