// Package storemetrics keeps the metrics of the replicated constraint store
// off the request path.  a request adds to atomics.  one goroutine per node
// sends the totals to package metrics once a second.
package storemetrics

import (
	"context"
	"math/bits"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

// PkgName is the meter name of every metric of the store.
const PkgName = "constraintstore"

// Event is one counter function of package metrics and the names of its
// tags.  an empty name means the counter has fewer tags.
type Event struct {
	Add  func(context.Context, int64, metrics.CounterOpt)
	Tag1 string
	Tag2 string
}

type eventKey struct {
	ev     *Event
	v1, v2 string
}

// Events counts events by counter and tag values until Flush sends them.
// it takes a mutex for each event, so it is for events that come a few
// times a second, not for requests.  every tag value must come from a fixed
// list in the code.
type Events struct {
	mu sync.Mutex
	m  map[eventKey]int64
}

// Inc counts one event.  v1 and v2 are the values of the tags of ev.
func (e *Events) Inc(ev *Event, v1, v2 string) {
	e.Add(ev, 1, v1, v2)
}

// Add counts n events.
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

// Flush sends every count and starts again from zero.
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

// Snapshot returns the counts that Flush has not sent yet, by counter and
// tag values.  tests use it.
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

// maxBuckets is the most buckets a Hist has, the overflow bucket included.
const maxBuckets = 16

// Hist counts observations in fixed buckets with one atomic add each.  a
// request path records into it with no lock and no allocation.  Flush sends
// the counts to a histogram with the same bounds.
type Hist struct {
	counts [maxBuckets]atomic.Int64
}

// Observe counts v in the first bucket whose bound is at or above v.
// bounds has at most maxBuckets-1 values.
func (h *Hist) Observe(bounds []float64, v int64) {
	i := 0
	for i < len(bounds) && float64(v) > bounds[i] {
		i++
	}
	h.counts[i].Add(1)
}

// Flush records every counted observation at a value inside its bucket and
// starts again from zero.  the bucket counts of p are then exact, and the
// sum of p is near the real sum.  a nil p drops the counts.
func (h *Hist) Flush(ctx context.Context, bounds []float64, p *metrics.PreparedHistogram) {
	for i := 0; i <= len(bounds); i++ {
		n := h.counts[i].Swap(0)
		if n == 0 || p == nil {
			continue
		}
		v := BucketValue(bounds, i)
		for range n {
			p.Record(ctx, v)
		}
	}
}

// Count returns how many observations are in bucket i.  tests use it.
func (h *Hist) Count(i int) int64 {
	return h.counts[i].Load()
}

// BucketValue is a whole number that falls in bucket i of bounds.  a
// histogram puts v in the first bucket whose bound is at or above v.
func BucketValue(bounds []float64, i int) int64 {
	switch {
	case i == 0:
		return int64(bounds[0])
	case i == len(bounds):
		return 2 * int64(bounds[i-1])
	}
	lo, hi := int64(bounds[i-1]), int64(bounds[i])
	return lo + max(1, (hi-lo)/2)
}

// Bits calls fn with the index of every set bit of set, lowest first.
func Bits(set uint64, fn func(i int)) {
	for set != 0 {
		fn(bits.TrailingZeros64(set))
		set &= set - 1
	}
}
