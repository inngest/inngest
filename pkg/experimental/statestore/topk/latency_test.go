package topk

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestScopedLatency(t *testing.T) {
	now := time.Unix(100, 0)
	tr := NewTracker(TrackerOptions{Now: now})
	ev := Event{Op: "save_step", ShardKind: "run", Tenant: "t", FunctionID: "fn", AppID: "app", DurationUS: 100}
	tr.RecordSampled(now, ev, 16)
	later := now.Add(DefaultWindow)
	tr.RecordSampled(later, ev, 16)
	ev.IsError = true
	ev.DurationUS = 10000
	tr.RecordSampled(later, ev, 1)
	ev.IsError = false
	ev.FunctionID = "other"
	tr.RecordSampled(later, ev, 16)
	ev.AppID = "other"
	tr.RecordSampled(later, ev, 16)
	ev.Tenant = "other"
	tr.RecordSampled(later, ev, 16)

	opts := TopKOptions{Tenant: "t", IncludeLatency: true, TopN: 1}
	got := tr.Snapshot(later, opts)
	require.True(t, got.LatencySupported)
	require.False(t, got.LatencyPartial)
	require.Len(t, got.Latency, 2)
	require.Len(t, got.Slowest, 1)
	require.Equal(t, int64(81), got.TotalOps)
	require.Equal(t, uint64(4), got.Latency[0].Histogram.Count)
	require.Equal(t, int64(16), got.Latency[0].SampleRate)
	require.True(t, got.Latency[1].IsError)
	require.Equal(t, uint64(1), got.Latency[1].Histogram.Count)

	opts.AppID = "app"
	got = tr.Snapshot(later, opts)
	require.Equal(t, uint64(3), got.Latency[0].Histogram.Count)
	require.Equal(t, "app", got.Latency[0].AppID)
	opts.FunctionID = "fn"
	got = tr.Snapshot(later, opts)
	require.Equal(t, "fn", got.Latency[1].FunctionID)
	require.Equal(t, uint64(200), got.Latency[1].Histogram.SumUS)
	require.True(t, got.Slowest[0].IsError)
	require.Equal(t, got.Latency[0], got.Slowest[0])
	opts.AppID = "other"
	require.Empty(t, tr.Snapshot(later, opts).Latency)
	opts.AppID = ""
	opts.ShardKind = "kv"
	require.Empty(t, tr.Snapshot(later, opts).Latency)
	opts.ShardKind = "run"
	require.Len(t, tr.Snapshot(later, opts).Latency, 2)
	require.Empty(t, tr.Snapshot(later.Add(2*DefaultWindow), opts).Latency)
}

func TestLatencyMergeBeforeRanking(t *testing.T) {
	now := time.Unix(100, 0)
	a, b := NewTracker(TrackerOptions{}), NewTracker(TrackerOptions{})
	ev := Event{Tenant: "a", ShardKind: "kv", Op: "kv_get", DurationUS: 50}
	for range 100 {
		a.Record(now, ev)
	}
	ev.DurationUS = 100000
	b.Record(now, ev)
	ev.Tenant = "b"
	ev.DurationUS = 1000
	b.Record(now, ev)

	opts := TopKOptions{IncludeLatency: true, TopN: 1}
	snaps := []TopKSnapshot{a.Snapshot(now, opts), b.Snapshot(now, opts)}
	merged := MergeTopK(snaps, opts)
	require.Len(t, merged.Latency, 2)
	require.Len(t, merged.Slowest, 1)
	require.Equal(t, "b", merged.Slowest[0].Tenant)
	require.Equal(t, uint64(101), merged.Latency[1].Histogram.Count)
	require.Equal(t, uint64(50), merged.Latency[1].Histogram.Quantile(.99))
	require.Equal(t, uint64(100000), merged.Latency[1].Histogram.MaxUS)
	require.False(t, merged.LatencyPartial)
	require.Equal(t, merged, MergeTopK([]TopKSnapshot{merged}, opts))

	b.RecordSampled(now, ev, 16)
	mixed := MergeTopK([]TopKSnapshot{snaps[0], b.Snapshot(now, opts)}, opts)
	require.Len(t, mixed.Latency, 3)
	require.Equal(t, int64(1), mixed.Latency[0].SampleRate)
	require.Equal(t, int64(16), mixed.Latency[1].SampleRate)

	legacy := b.Snapshot(now, TopKOptions{})
	require.False(t, legacy.LatencySupported)
	require.Empty(t, legacy.Latency)
	require.True(t, MergeTopK(append(snaps, legacy), opts).LatencyPartial)
	opts.SummaryOnly = true
	require.Empty(t, MergeTopK(snaps, opts).Latency)
	require.Empty(t, a.Snapshot(now, opts).Latency)
}

func TestWatchLatencyAndEviction(t *testing.T) {
	now := time.Unix(100, 0)
	tr := NewTracker(TrackerOptions{})
	ev := Event{Tenant: "a", FunctionID: "fn", WatchID: "watch1", Op: "get", DurationUS: 100}
	tr.RecordWatched(now, ev)
	tr.RecordSampled(now, ev, 16)
	tr.RecordWatched(now, ev)
	ev.WatchID = "watch2"
	tr.RecordWatched(now, ev)
	all := TopKOptions{IncludeLatency: true}
	got := tr.Snapshot(now, all)
	require.Equal(t, int64(16), got.TotalOps)
	require.Len(t, got.Latency, 1)
	require.Equal(t, uint64(1), got.Latency[0].Histogram.Count)
	require.False(t, got.Latency[0].Watched)
	opts := TopKOptions{WatchID: "watch1", IncludeLatency: true}
	watched := tr.Snapshot(now, opts)
	require.Len(t, watched.Latency, 1)
	first := watched.Latency[0]
	require.True(t, first.Watched)
	require.Equal(t, "watch1", first.WatchID)
	require.Equal(t, "fn", first.FunctionID)
	require.Equal(t, uint64(2), first.Histogram.Count)
	require.Equal(t, int64(1), first.SampleRate)

	for i := range 2 * latencyCapacity {
		tr.Record(now, Event{Tenant: strconv.Itoa(i), Op: "get", DurationUS: uint64(i)})
	}
	got = tr.Snapshot(now, all)
	require.True(t, got.LatencyPartial)
	require.Len(t, got.Latency, latencyCapacity)
	for _, row := range got.Latency {
		require.False(t, row.Watched)
		require.Equal(t, uint64(1), row.Histogram.Count)
		require.Equal(t, row.Tenant, strconv.FormatUint(row.Histogram.MaxUS, 10))
	}

	got = tr.Snapshot(now, opts)
	require.False(t, got.LatencyPartial)
	require.Equal(t, []LatencyEntry{first}, got.Latency)
	require.Equal(t, got.Latency, MergeTopK([]TopKSnapshot{got}, opts).Latency)
	expired := tr.Snapshot(now.Add(2*DefaultWindow), all)
	require.Empty(t, expired.Latency)
	require.False(t, expired.LatencyPartial)
	require.Empty(t, tr.Snapshot(now.Add(2*DefaultWindow), opts).Latency)
}

func BenchmarkRecordLatency(b *testing.B) {
	now := time.Unix(100, 0)
	for _, n := range []int{1, 2 * latencyCapacity} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			tr := NewTracker(TrackerOptions{})
			events := make([]Event, n)
			for i := range events {
				events[i] = Event{Tenant: strconv.Itoa(i), FunctionID: "fn", AppID: "app", Op: "save_step", ShardKind: "run", DurationUS: 150}
				tr.Record(now, events[i])
			}
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				tr.Record(now, events[i%n])
				i++
			}
		})
	}
}
