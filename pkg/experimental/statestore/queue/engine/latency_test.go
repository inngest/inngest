package engine

import (
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

func BenchmarkScopeLatencyClaimAndAck(b *testing.B) {
	tr := newTelemetryTracker()
	ptr := perfTestPtr(1, 2, 3, 4, 1)
	claims := []queue.ClaimedItem{{SystemLatencyMS: 8, SojournLatencyMS: 21}}
	tr.RecordClaimBatch(1, ptr, claims)
	b.ReportAllocs()
	for b.Loop() {
		tr.RecordClaimBatch(1, ptr, claims)
		tr.RecordAck(1, ptr, 32)
	}
}

func TestQueueScopeLatencyOverflow(t *testing.T) {
	tr := newTelemetryTracker()
	ptr := perfTestPtr(1, 2, 3, 4, 1)
	tr.RecordClaimBatch(1, ptr, []queue.ClaimedItem{{SystemLatencyMS: math.MaxInt64, SojournLatencyMS: 1}})
	tr.RecordAck(1, ptr, -1)
	row := tr.shardOf(ptr.Scope.L4).cur.funcLL[ptr.Scope].latency
	require.Equal(t, uint64(math.MaxUint64), row.SystemWait.MaxUS)
	require.Equal(t, uint64(math.MaxUint64), row.QueueWait.MaxUS)
	require.Equal(t, uint32(1), row.Execution.Bins[0])
}

func TestQueueScopeLatency(t *testing.T) {
	tbl, _, clk, _, _ := newTestTable(t)
	t.Cleanup(func() { _ = tbl.Close() })
	now := clk.NowMS()
	a := perfTestPtr(1, 2, 3, 4, 1)
	b := perfTestPtr(1, 2, 3, 5, 1)
	other := perfTestPtr(2, 2, 3, 4, 1)
	tr := tbl.telemetry
	tr.RecordClaimBatch(now, a, []queue.ClaimedItem{{SystemLatencyMS: 3, SojournLatencyMS: 7}, {SystemLatencyMS: 5}})
	tr.RecordAck(now, a, 0)
	tr.RecordAck(now, other, 10000)
	tr.RecordAck(now, b, 300)
	require.Empty(t, tbl.TelemetrySnapshot(now, queue.TopKOptions{}).Latency)

	now += topKWindowMS
	tr.RecordCommitLease(now, a, 40, nil, nil)
	opts := queue.TopKOptions{IncludeLatency: true, FilterAccount: &a.Scope.L1}
	got := tbl.TelemetrySnapshot(now, opts)
	require.False(t, got.LatencyPartial)
	require.Len(t, got.Latency, 5)
	for i, row := range got.Latency[:3] {
		require.Equal(t, uint8(i+1), row.Level)
		require.Equal(t, a.Scope.L1, row.Scope.L1)
		require.Zero(t, row.Scope.L4)
		require.Equal(t, uint64(3), row.Execution.Count)
		require.Equal(t, uint64(340000), row.Execution.SumUS)
	}
	opts.FilterScope, opts.FilterLevel = &a.Scope, queue.ScopeLevelL4
	scoped := tbl.TelemetrySnapshot(now, opts)
	require.Len(t, scoped.Latency, 1)
	row := scoped.Latency[0]
	require.Equal(t, a.Scope, row.Scope)
	require.Equal(t, uint64(8000), row.SystemWait.SumUS)
	require.Equal(t, uint64(7000), row.SojournWait.SumUS)
	require.Equal(t, uint64(15000), row.QueueWait.SumUS)
	require.Equal(t, uint64(10000), row.QueueWait.MaxUS)
	require.Equal(t, uint64(2), row.Execution.Count)
	require.Equal(t, uint64(40000), row.Execution.SumUS)
	require.Equal(t, uint32(1), row.Execution.Bins[0])

	opts.FilterLevel = queue.ScopeLevelL3
	opts.TopN = 1
	limited := tbl.TelemetrySnapshot(now, opts)
	require.True(t, limited.LatencyPartial)
	require.Len(t, limited.Latency, 2)
	require.Equal(t, uint64(3), limited.Latency[0].Execution.Count)
	require.Equal(t, b.Scope, limited.Latency[1].Scope)
	require.Empty(t, tbl.TelemetrySnapshot(now+topKWindowMS*2, opts).Latency)
}

func TestQueueScopeLatencyBeyondTopN(t *testing.T) {
	tbl, _, clk, _, _ := newTestTable(t)
	t.Cleanup(func() { _ = tbl.Close() })
	now := clk.NowMS()
	for id := uint64(1); id <= 120; id++ {
		ptr := perfTestPtr(1, 2, 3, id, 1)
		tbl.telemetry.RecordAck(now, ptr, 10)
	}
	tbl.telemetry.RecordAck(now, perfTestPtr(2, 2, 3, 1, 1), 20)
	scope := queue.ScopePath{L1: perfTestPtr(1, 2, 3, 1, 1).Scope.L1}
	row, _, partial := tbl.ScopeLatencySnapshot(now+topKWindowMS, scope, queue.ScopeLevelL1)
	require.False(t, partial)
	require.EqualValues(t, 120, row.Execution.Count)
	require.EqualValues(t, 1_200_000, row.Execution.SumUS)

	all, _, partial := tbl.QueueLatencySnapshot(now+topKWindowMS)
	require.False(t, partial)
	require.EqualValues(t, 121, all.Execution.Count)
	require.EqualValues(t, 1_220_000, all.Execution.SumUS)
}

func TestQueueScopeLatencyMerge(t *testing.T) {
	scope := perfTestPtr(1, 2, 3, 4, 1).Scope
	a := queue.ScopeLatency{Scope: scope, Level: 4, OldestEligibleAgeMS: 42}
	b := queue.ScopeLatency{Scope: scope, Level: 4, OldestEligibleAgeMS: 40}
	for range 100 {
		a.QueueWait.Observe(5000)
	}
	b.QueueWait.Observe(1_000_000)
	snap := MergeTopKSnapshots(queue.TopKSnapshot{Latency: []queue.ScopeLatency{a}}, queue.TopKSnapshot{Latency: []queue.ScopeLatency{b}}, queue.TopKSnapshot{LatencyPartial: true})
	require.True(t, snap.LatencyPartial)
	require.Len(t, snap.Latency, 1)
	require.Equal(t, uint64(101), snap.Latency[0].QueueWait.Count)
	require.Equal(t, uint64(5000), snap.Latency[0].QueueWait.Quantile(.99))
	require.Equal(t, int64(42), snap.Latency[0].OldestEligibleAgeMS)
	require.True(t, MergeTopKSnapshots(queue.TopKSnapshot{LatencyPartial: true}).LatencyPartial)
}

func TestQueueScopeLatencyOldestEligible(t *testing.T) {
	tbl, _, clk, _, _ := newTestTable(t)
	t.Cleanup(func() { _ = tbl.Close() })
	ctx := t.Context()
	now := clk.NowMS()
	ptr := perfTestPtr(1, 2, 3, 4, 1)
	other := perfTestPtr(1, 2, 3, 5, 1)
	for i, p := range []queue.PointerKey{ptr, other} {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: p, ItemID: []byte{byte(i + 1)}, GroupID: makeGroupIDWithTS(now, uint64(i+1)), AtMS: now + int64(i)*5000})
		require.NoError(t, err)
	}
	clk.Advance(time.Second)
	opts := queue.TopKOptions{IncludeLatency: true}
	age := tbl.TelemetrySnapshot(clk.NowMS(), opts)
	require.Len(t, age.Latency, 4)
	row, _, _ := tbl.ScopeLatencySnapshot(clk.NowMS(), ptr.Scope, queue.ScopeLevelL4)
	require.Equal(t, int64(1000), row.OldestEligibleAgeMS)
	for _, row := range age.Latency {
		require.Equal(t, int64(1000), row.OldestEligibleAgeMS)
		require.Zero(t, row.QueueWait.Count)
	}

	require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{Level: 4, ScopeID: ptr.Scope.L4, Version: 1}))
	require.Empty(t, tbl.TelemetrySnapshot(clk.NowMS(), opts).Latency)
	require.NoError(t, tbl.UnpauseScope(ctx, queue.PauseScopeReq{Level: 4, ScopeID: ptr.Scope.L4, Version: 2}))
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10000})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)
	scoped := tbl.TelemetrySnapshot(clk.NowMS(), opts)
	require.Len(t, scoped.Latency, 4)
	require.Equal(t, uint64(1_000_000), scoped.Latency[0].QueueWait.SumUS)
	require.Zero(t, scoped.Latency[0].OldestEligibleAgeMS)
}

func TestQueueScopeLatencyEviction(t *testing.T) {
	tbl, _, clk, _, _ := newTestTable(t)
	t.Cleanup(func() { _ = tbl.Close() })
	now := clk.NowMS()
	var ptr queue.PointerKey
	for i := 1; i <= maxTelemetryScopes+1; i++ {
		ptr = perfTestPtr(1, 2, 3, uint64(i), 1)
		tbl.telemetry.RecordAck(now, ptr, int64(i))
	}
	opts := queue.TopKOptions{IncludeLatency: true, FilterScope: &ptr.Scope, FilterLevel: 4}
	scoped := tbl.TelemetrySnapshot(now, opts)
	require.True(t, scoped.LatencyPartial)
	require.Len(t, scoped.Latency, 1)
	require.Equal(t, uint64(1), scoped.Latency[0].Execution.Count)
	require.Equal(t, uint64(1000*(maxTelemetryScopes+1)), scoped.Latency[0].Execution.SumUS)
	require.False(t, tbl.TelemetrySnapshot(now+2*topKWindowMS, opts).LatencyPartial)
}
