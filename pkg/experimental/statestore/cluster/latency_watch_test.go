package cluster

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
	"github.com/stretchr/testify/require"
)

func TestLatencyWatchSamplingAndExpiry(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1000, 0))
	n := &Node{clock: clk}
	tr := topk.NewTracker(topk.TrackerOptions{Now: clk.Now(), SampleRate: 16})
	ms := &mountedShard{topk: tr, kind: ShardKindKV}
	out := kvOutcomeForKey(makeTestTenantKey(kvstore.KindValue, "account", "ns", "key"))
	out.ms = ms
	out.durationUS = 42
	other := kvOutcomeForKey(makeTestTenantKey(kvstore.KindValue, "other", "ns", "key"))
	other.ms = ms
	w := LatencyWatch{ID: uuid.NewString(), Tenant: "account", Duration: time.Minute}
	require.NoError(t, n.WatchLatency(w))
	require.NoError(t, n.WatchLatency(w))
	for range 16 {
		n.recordTopKOutcome(&out, opKVGet, shardKindIdxKV, statusOK, false)
	}
	n.recordTopKOutcome(&other, opKVGet, shardKindIdxKV, statusOK, false)
	clk.Advance(time.Minute)
	n.recordTopKOutcome(&out, opKVGet, shardKindIdxKV, statusOK, false)
	require.Nil(t, n.watches.Load())
	opts := topk.TopKOptions{IncludeLatency: true, WatchID: w.ID}
	snap := tr.Snapshot(clk.Now(), opts)
	require.Len(t, snap.Latency, 1)
	require.EqualValues(t, 16, snap.Latency[0].Histogram.Count)
	require.EqualValues(t, 42, snap.Latency[0].Histogram.MaxUS)
	opts.WatchID = ""
	opts.Tenant = w.Tenant
	base := tr.Snapshot(clk.Now(), opts)
	require.Len(t, base.Latency, 1)
	require.EqualValues(t, 1, base.Latency[0].Histogram.Count)
	require.EqualValues(t, 16, base.Latency[0].SampleRate)
}

func TestLatencyWatchLimits(t *testing.T) {
	n := &Node{clock: sim.NewSimClock(time.Unix(1000, 0))}
	w := LatencyWatch{ID: uuid.NewString(), Tenant: "t", Duration: time.Minute}
	for _, bad := range []LatencyWatch{{}, {ID: w.ID, Tenant: "t", Duration: -1}, {ID: w.ID, Tenant: "t", Duration: MaxLatencyWatchDuration + 1}, {ID: w.ID, Tenant: "t", FunctionID: "bad", Duration: time.Minute}} {
		require.Error(t, n.WatchLatency(bad))
	}
	require.NoError(t, n.WatchLatency(w))
	w.ID = uuid.NewString()
	require.Error(t, n.WatchLatency(w))
	for i := 1; i < MaxLatencyWatches; i++ {
		w.ID = uuid.NewString()
		w.Tenant = uuid.NewString()
		require.NoError(t, n.WatchLatency(w))
	}
	w.Tenant = uuid.NewString()
	w.ID = uuid.NewString()
	require.Error(t, n.WatchLatency(w))
}
