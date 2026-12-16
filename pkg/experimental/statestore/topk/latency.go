package topk

import (
	"cmp"
	"errors"
	"slices"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/latency"
)

func ValidateLatencyGroup(group, watchID string) error {
	if group == "" {
		return nil
	}
	if group != "app" && group != "function" && group != "tenant" {
		return errors.New("latency group must be tenant, app, or function")
	}
	if watchID != "" {
		return errors.New("a watch already has a fixed scope")
	}
	return nil
}

const (
	latencyCapacity = 256
	watchedCapacity = 512
)

// LatencyEntry reports the observed RPC durations for one operation.
// SampleRate is the number of calls per sample.  different rates and errors
// stay separate so changes to sampling do not bias the percentiles.
type LatencyEntry struct {
	Tenant     string            `json:"tenant"`
	FunctionID string            `json:"function_id,omitempty"`
	AppID      string            `json:"app_id,omitempty"`
	ShardKind  string            `json:"shard_kind"`
	Op         string            `json:"op"`
	IsError    bool              `json:"is_error"`
	SampleRate int64             `json:"sample_rate"`
	Watched    bool              `json:"watched,omitempty"`
	WatchID    string            `json:"watch_id,omitempty"`
	Histogram  latency.Histogram `json:"histogram"`
}

type latencyKey struct {
	tenant, function, app, kind, op, watchID string
	rate                                     int64
	isError, watched                         bool
}

func (e *LatencyEntry) key() latencyKey {
	return latencyKey{e.Tenant, e.FunctionID, e.AppID, e.ShardKind, e.Op, e.WatchID, e.SampleRate, e.IsError, e.Watched}
}

func (e *LatencyEntry) matches(opts TopKOptions) bool {
	return (opts.Tenant == "" || e.Tenant == opts.Tenant) &&
		(opts.LatencyGroup != "function" || e.FunctionID != "") &&
		(opts.LatencyGroup != "app" || e.AppID != "") &&
		(opts.FunctionID == "" || e.FunctionID == opts.FunctionID) &&
		(opts.AppID == "" || e.AppID == opts.AppID) &&
		(opts.ShardKind == "" || e.ShardKind == opts.ShardKind) &&
		e.WatchID == opts.WatchID
}

// latencyWindow reserves separate space for watches so traffic from other
// tenants cannot evict the entries under investigation.
type latencyWindow struct {
	sampled, watched latencyCache
}

type latencySlot struct {
	entry  LatencyEntry
	recent bool
}

type latencyCache struct {
	positions map[latencyKey]int
	slots     []latencySlot
	next      int
	partial   bool
}

func (c *latencyCache) reset() {
	clear(c.positions)
	clear(c.slots)
	c.slots = c.slots[:0]
	c.next = 0
	c.partial = false
}

func (w *latencyWindow) reset() {
	w.sampled.reset()
	w.watched.reset()
}

func (w *latencyWindow) observe(ev Event, rate int64, watched bool) {
	if ev.Op == "" || (ev.Tenant == "" && ev.FunctionID == "" && ev.AppID == "") {
		return
	}
	c, limit := &w.sampled, latencyCapacity
	if watched {
		c, limit = &w.watched, watchedCapacity
	} else {
		ev.WatchID = ""
	}
	k := latencyKey{ev.Tenant, ev.FunctionID, ev.AppID, ev.ShardKind, ev.Op, ev.WatchID, rate, ev.IsError, watched}
	if i, ok := c.positions[k]; ok {
		c.slots[i].recent = true
		c.slots[i].entry.Histogram.Observe(ev.DurationUS)
		return
	}
	if c.positions == nil {
		c.positions = make(map[latencyKey]int, limit)
		c.slots = make([]latencySlot, 0, limit)
	}
	i := len(c.slots)
	if i < limit {
		c.slots = c.slots[:i+1]
	} else {
		// give recently used entries a second chance.  never transfer
		// samples from the previous tenant to the new histogram.
		for c.slots[c.next].recent {
			c.slots[c.next].recent = false
			c.next = (c.next + 1) % limit
		}
		i = c.next
		c.next = (i + 1) % limit
		delete(c.positions, c.slots[i].entry.key())
		c.partial = true
	}
	c.positions[k] = i
	c.slots[i] = latencySlot{entry: LatencyEntry{
		Tenant: ev.Tenant, FunctionID: ev.FunctionID, AppID: ev.AppID,
		ShardKind: ev.ShardKind, Op: ev.Op, IsError: ev.IsError,
		SampleRate: rate, Watched: watched, WatchID: ev.WatchID,
	}}
	c.slots[i].entry.Histogram.Observe(ev.DurationUS)
}

// RecordWatched observes one RPC without changing the sampled traffic counts.
// a watch has its own samples so the usual sampling rate stays the same.
func (t *Tracker) RecordWatched(now time.Time, ev Event) {
	if t == nil || ev.WatchID == "" {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	t.mu.Lock()
	t.rotateLocked(now.UnixMilli())
	t.cur.timing.observe(ev, 1, true)
	t.mu.Unlock()
}

func (w *latencyWindow) copyMatching(dst []LatencyEntry, opts TopKOptions) ([]LatencyEntry, bool) {
	c := &w.sampled
	if opts.WatchID != "" {
		c = &w.watched
	}
	for i := range c.slots {
		if e := &c.slots[i].entry; e.matches(opts) {
			dst = append(dst, *e)
		}
	}
	return dst, c.partial
}

// mergeLatency combines bins before ranking.  the same tenant can have
// a different number of samples on each shard.
func (s *TopKSnapshot) mergeLatency(snaps []TopKSnapshot, opts TopKOptions) {
	s.LatencySupported = true
	positions := make(map[latencyKey]int)
	for i := range snaps {
		src := &snaps[i]
		s.LatencyPartial = s.LatencyPartial || src.LatencyPartial || !src.LatencySupported
		for _, row := range src.Latency {
			if !row.matches(opts) {
				continue
			}
			if opts.FunctionID == "" && opts.WatchID == "" && opts.LatencyGroup != "function" {
				row.FunctionID = ""
			}
			if opts.AppID == "" && opts.WatchID == "" && opts.LatencyGroup != "app" {
				row.AppID = ""
			}
			k := row.key()
			if i, ok := positions[k]; ok {
				s.Latency[i].Histogram.Merge(row.Histogram)
				continue
			}
			positions[k] = len(s.Latency)
			s.Latency = append(s.Latency, row)
		}
	}

	slices.SortFunc(s.Latency, func(a, b LatencyEntry) int {
		if c := cmp.Compare(b.Histogram.Quantile(.99), a.Histogram.Quantile(.99)); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Histogram.Count, a.Histogram.Count); c != 0 {
			return c
		}
		if a.IsError != b.IsError {
			if a.IsError {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(a.Tenant, b.Tenant), cmp.Compare(a.ShardKind, b.ShardKind),
			cmp.Compare(a.Op, b.Op), cmp.Compare(a.FunctionID, b.FunctionID), cmp.Compare(a.AppID, b.AppID), cmp.Compare(a.SampleRate, b.SampleRate))
	})
	if len(s.Latency) > latencyCapacity {
		s.Latency = slices.Clone(s.Latency[:latencyCapacity])
		s.LatencyPartial = true
	}
	s.Slowest = s.Latency[:min(normalizeTopN(opts.TopN), len(s.Latency))]
}
