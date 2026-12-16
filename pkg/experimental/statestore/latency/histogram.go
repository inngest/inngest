// Package latency keeps mergeable timing samples for storage diagnostics.
package latency

import (
	"encoding/json"
	"math"
	"math/bits"
	"sort"
)

// BoundsUS returns inclusive upper bounds.  the last bin holds larger values.
// keep the order fixed because queue snapshots send only the bin counts.
func BoundsUS() [31]uint64 {
	return [31]uint64{
		0, 25, 50, 100, 250, 500,
		1_000, 1_500, 2_500, 5_000, 7_500, 10_000, 15_000, 25_000,
		50_000, 75_000, 100_000, 150_000, 250_000, 500_000,
		1_000_000, 2_500_000, 5_000_000, 10_000_000, 30_000_000,
		60_000_000, 120_000_000, 300_000_000, 600_000_000, 1_800_000_000, 3_600_000_000,
	}
}

var bounds = BoundsUS()

// Histogram stores unweighted observations.  callers synchronize writes.
type Histogram struct {
	Bins  [32]uint32 `json:"bins"`
	Count uint64     `json:"samples"`
	SumUS uint64     `json:"sum_us"`
	MaxUS uint64     `json:"max_us"`
}

func add(a, b uint64) uint64 {
	if sum, carry := bits.Add64(a, b, 0); carry == 0 {
		return sum
	}
	return math.MaxUint64
}

func (h *Histogram) Observe(us uint64) {
	i := sort.Search(len(bounds), func(i int) bool { return bounds[i] >= us })
	if h.Bins[i] < math.MaxUint32 {
		h.Bins[i]++
	}
	h.Count = add(h.Count, 1)
	h.SumUS = add(h.SumUS, us)
	h.MaxUS = max(h.MaxUS, us)
}

func (h *Histogram) Merge(other Histogram) {
	for i, n := range other.Bins {
		h.Bins[i] = uint32(min(math.MaxUint32, uint64(h.Bins[i])+uint64(n)))
	}
	h.Count = add(h.Count, other.Count)
	h.SumUS = add(h.SumUS, other.SumUS)
	h.MaxUS = max(h.MaxUS, other.MaxUS)
}

// Quantile returns a bucket upper bound capped at the observed maximum.
// an empty histogram has no percentile and returns zero.
func (h Histogram) Quantile(q float64) uint64 {
	if h.Count == 0 || math.IsNaN(q) {
		return 0
	}
	if q >= 1 {
		return h.MaxUS
	}
	rank := max(uint64(1), uint64(math.Ceil(max(0, q)*float64(h.Count))))
	var cumulative uint64
	for i, b := range bounds {
		cumulative += uint64(h.Bins[i])
		if cumulative >= rank {
			return min(b, h.MaxUS)
		}
	}
	return h.MaxUS
}

func (h Histogram) MeanUS() float64 {
	if h.Count == 0 {
		return 0
	}
	return float64(h.SumUS) / float64(h.Count)
}

// Above100MS counts samples above the exact 100 ms boundary.
func (h Histogram) Above100MS() uint64 {
	var n uint64
	for i, b := range bounds {
		n += uint64(h.Bins[i])
		if b == 100_000 {
			break
		}
	}
	return h.Count - min(n, h.Count)
}

// MarshalJSON computes percentiles after merging the source histograms.
func (h Histogram) MarshalJSON() ([]byte, error) {
	type raw Histogram
	var total uint64
	for _, v := range h.Bins {
		total += uint64(v)
	}
	return json.Marshal(struct {
		raw
		Mean      float64 `json:"mean_us"`
		P50       uint64  `json:"p50_us"`
		P90       uint64  `json:"p90_us"`
		P95       uint64  `json:"p95_us"`
		P99       uint64  `json:"p99_us"`
		P999      uint64  `json:"p999_us"`
		Slow      uint64  `json:"over_100ms"`
		Saturated bool    `json:"saturated,omitempty"`
	}{raw(h), h.MeanUS(), h.Quantile(.5), h.Quantile(.9), h.Quantile(.95), h.Quantile(.99), h.Quantile(.999), h.Above100MS(), total != h.Count || h.SumUS == math.MaxUint64})
}
