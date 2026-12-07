// Package storemetrics keeps replicated state store metrics off the hot
// request path. Requests update lock-free atomic counters and bucketed
// histograms; a single background goroutine per node flushes the totals to
// package metrics on a periodic tick.
package storemetrics

import (
	"context"
	"math/bits"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

// PkgName is the meter name of every metric emitted by the state store.
const PkgName = "statestore"

// Event binds a counter helper in package metrics to up to two low-cardinality
// tag names. An empty tag name omits that tag.
type Event struct {
	Add  func(context.Context, int64, metrics.CounterOpt)
	Tag1 string
	Tag2 string
}

type eventKey struct {
	ev     *Event
	v1, v2 string
}

// Events accumulates low-frequency event counts keyed by counter and tag
// values until Flush emits them. It takes a mutex per event, so it is intended
// for infrequent operational events rather than per-request hot paths. Every
// tag value must come from a small fixed set of constants.
type Events struct {
	mu sync.Mutex
	m  map[eventKey]int64
}

// Inc counts one event with tag values v1 and v2.
func (e *Events) Inc(ev *Event, v1, v2 string) {
	e.Add(ev, 1, v1, v2)
}

// Add counts n events with tag values v1 and v2. Zero counts are ignored.
func (e *Events) Add(ev *Event, n int64, v1, v2 string) {
	if n == 0 {
		return
	}
	e.mu.Lock()
	if e.m == nil {
		e.m = map[eventKey]int64{}
	}
	e.m[eventKey{
		ev: ev,
		v1: v1,
		v2: v2,
	}] += n
	e.mu.Unlock()
}

// Flush emits all accumulated counts and resets the map.
func (e *Events) Flush(ctx context.Context) {
	e.mu.Lock()
	m := e.m
	e.m = nil
	e.mu.Unlock()
	for k, n := range m {
		tags := map[string]any{}
		if k.ev.Tag1 != "" {
			tags[k.ev.Tag1] = k.v1
		}
		if k.ev.Tag2 != "" {
			tags[k.ev.Tag2] = k.v2
		}
		k.ev.Add(ctx, n, metrics.CounterOpt{
			PkgName: PkgName,
			Tags:    tags,
		})
	}
}

// Snapshot returns the unflushed counts for ev keyed by [v1, v2].
func (e *Events) Snapshot(ev *Event) map[[2]string]int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[[2]string]int64{}
	for k, n := range e.m {
		if k.ev == ev {
			out[[2]string{k.v1, k.v2}] += n
		}
	}
	return out
}

// maxBuckets is the maximum number of buckets supported by Hist, including
// the overflow bucket.
const maxBuckets = 32

// maxFlushRecords caps the target number of p.Record calls one Hist.Flush
// executes. When total observations exceed this cap, bucket counts are scaled
// proportionally using deterministic per-bucket fractional carry so quantiles
// stay unbiased while bounding flush CPU.
const maxFlushRecords = 16384

// Hist counts observations in fixed buckets using one atomic add per sample.
// Callers on the hot path record with no locks and no heap allocations; Flush
// drains the buckets into a PreparedHistogram configured with the same bounds.
type Hist struct {
	counts [maxBuckets]atomic.Int64

	// flushMu protects frac across Flush calls; Observe never acquires it.
	flushMu sync.Mutex
	frac    [maxBuckets]float64
}

// Observe increments the first bucket whose upper bound is at or above v.
// bounds has at most maxBuckets-1 values; if len(bounds) >= maxBuckets,
// observations beyond bucket maxBuckets-2 clamp into the last bucket so
// Observe never panics.
func (h *Hist) Observe(bounds []float64, v int64) {
	limit := min(len(bounds), maxBuckets-1)
	i := 0
	for i < limit && float64(v) > bounds[i] {
		i++
	}
	h.counts[i].Add(1)
}

// Flush drains all bucket counts and records representative bucket values into
// p. When total observations are at most maxFlushRecords, every observation is
// recorded verbatim so bucket counts are exact. When the total exceeds
// maxFlushRecords, buckets are scaled proportionally with per-bucket fractional
// carry across flushes so rare tail outliers are emitted at their true rate
// rather than amplified by a per-bucket minimum floor. A nil p drains and
// drops the counts.
func (h *Hist) Flush(ctx context.Context, bounds []float64, p *metrics.PreparedHistogram) {
	nBuckets := min(len(bounds)+1, maxBuckets)
	var snap [maxBuckets]int64
	var total int64
	for i := range nBuckets {
		n := h.counts[i].Swap(0)
		snap[i] = n
		total += n
	}
	if total == 0 {
		return
	}
	if p == nil {
		h.flushMu.Lock()
		clear(h.frac[:nBuckets])
		h.flushMu.Unlock()
		return
	}
	var scaled [maxBuckets]int64
	if total > maxFlushRecords {
		h.flushMu.Lock()
		scaleBucketsWithCarry(snap[:nBuckets], total, h.frac[:nBuckets], scaled[:nBuckets])
		h.flushMu.Unlock()
	} else {
		copy(scaled[:nBuckets], snap[:nBuckets])
	}
	emitBuckets(ctx, bounds, scaled[:nBuckets], p.Record)
}

func flushBuckets(ctx context.Context, bounds []float64, counts []int64, total int64, record func(context.Context, int64)) {
	var scaled [maxBuckets]int64
	n := min(len(counts), maxBuckets)
	scaleBucketsWithCarry(counts[:n], total, nil, scaled[:n])
	emitBuckets(ctx, bounds, scaled[:n], record)
}

// scaleBucketsWithCarry scales counts proportionally to maxFlushRecords when
// total > maxFlushRecords. When carry is non-nil, fractional remainders are
// accumulated across flushes per bucket so sub-1 tail buckets emit only when
// their accumulated scaled mass reaches >= 1. When carry is nil, largest-
// remainder proportional rounding distributes the exact maxFlushRecords budget
// without artificially flooring sub-1 buckets up to 1.
func scaleBucketsWithCarry(counts []int64, total int64, carry []float64, out []int64) {
	if total <= maxFlushRecords {
		copy(out, counts)
		return
	}
	scale := float64(maxFlushRecords) / float64(total)
	if carry != nil {
		for i, n := range counts {
			if n == 0 {
				out[i] = 0
				continue
			}
			exact := float64(n)*scale + carry[i]
			emit := int64(exact)
			rem := exact - float64(emit)
			if rem < 0 {
				rem = 0
			}
			carry[i] = rem
			out[i] = emit
		}
		return
	}

	var rems [maxBuckets]float64
	var allocated int64
	for i, n := range counts {
		if n == 0 {
			out[i] = 0
			continue
		}
		exact := float64(n) * scale
		emit := int64(exact)
		out[i] = emit
		rems[i] = exact - float64(emit)
		allocated += emit
	}
	for leftover := int64(maxFlushRecords) - allocated; leftover > 0; leftover-- {
		best := -1
		bestRem := -1.0
		for i := range counts {
			if counts[i] > 0 && rems[i] > bestRem {
				best = i
				bestRem = rems[i]
			}
		}
		if best < 0 {
			break
		}
		out[best]++
		rems[best] = -1
	}
}

func emitBuckets(ctx context.Context, bounds []float64, counts []int64, record func(context.Context, int64)) {
	for i, n := range counts {
		if n <= 0 {
			continue
		}
		v := BucketValue(bounds, i)
		for range n {
			record(ctx, v)
		}
	}
}

// Count returns the current unflushed count in bucket i.
func (h *Hist) Count(i int) int64 {
	if i < 0 || i >= maxBuckets {
		return 0
	}
	return h.counts[i].Load()
}

// Snapshot returns a copy of the current unflushed bucket counts for bounds,
// including the overflow bucket.
func (h *Hist) Snapshot(bounds []float64) []int64 {
	nBuckets := min(len(bounds)+1, maxBuckets)
	out := make([]int64, nBuckets)
	for i := range nBuckets {
		out[i] = h.counts[i].Load()
	}
	return out
}

// BucketValue returns a whole number that falls in bucket i of bounds.
// A histogram places v in the first bucket whose bound is at or above v.
func BucketValue(bounds []float64, i int) int64 {
	if len(bounds) == 0 {
		return 0
	}
	switch {
	case i <= 0:
		return int64(bounds[0])
	case i >= len(bounds):
		last := int64(bounds[len(bounds)-1])
		return max(last+1, 2*last)
	}
	lo, hi := int64(bounds[i-1]), int64(bounds[i])
	return lo + max(1, (hi-lo)/2)
}

// Bits calls fn with the bit index of every set bit in mask, lowest bit first.
func Bits(mask uint64, fn func(int)) {
	for mask != 0 {
		fn(bits.TrailingZeros64(mask))
		mask &= mask - 1
	}
}
