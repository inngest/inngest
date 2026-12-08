package engine

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// BenchmarkEngineColdRestart measures full Engine startup cold recovery
// (cold.Store.RecoverInto streaming directly into off-heap RunIndex) over
// 50,000 cold runs.
func BenchmarkEngineColdRestart(b *testing.B) {
	const numRuns = 50_000
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8501)
	coldFS := sim.NewSimFS(rng)
	ctx := context.Background()

	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithColdStore(coldFS, cold.WithSyncIO(false)),
		WithArenaBytes(64<<20),
		WithMaxRuns(numRuns+1024),
		WithFlushAge(time.Second),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}

	evts := [][]byte{[]byte(`{"name":"bench/restart"}`)}
	body := []byte(`{"v":1}`)
	stepData := []byte(`{"ok":true}`)
	const chunk = 2048
	for start := 0; start < numRuns; start += chunk {
		end := min(start+chunk, numRuns)
		for i := start; i < end; i++ {
			id := rng.NewULID(uint64(clk.NowMS()) + uint64(i))
			if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
				ID:     id,
				Meta:   record.RecordMeta{ID: id, Body: body},
				Events: evts,
			}); err != nil {
				b.Fatalf("CreateRecord %d: %v", i, err)
			}
			if _, err := eng.AppendItem(ctx, record.AppendItemReq{
				ID:     id,
				ItemID: "s1",
				Data:   stepData,
			}); err != nil {
				b.Fatalf("AppendItem %d: %v", i, err)
			}
		}
		clk.Advance(5 * time.Second)
		if _, err := eng.FlushAgedRuns(); err != nil {
			b.Fatalf("FlushAgedRuns: %v", err)
		}
	}
	if err := eng.SealActiveColdBlock(); err != nil {
		b.Fatalf("SealActiveColdBlock: %v", err)
	}
	if err := eng.Close(); err != nil {
		b.Fatalf("Close: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		eng2, err := New(
			WithClock(clk),
			WithShardID(1),
			WithColdStore(coldFS, cold.WithSyncIO(false)),
			WithArenaBytes(4<<20),
			WithMaxRuns(numRuns+1024),
			WithKeyTTL(24*time.Hour),
		)
		if err != nil {
			b.Fatalf("reopen Engine: %v", err)
		}
		if got := eng2.IndexStats().LiveRuns; got != numRuns {
			_ = eng2.Close()
			b.Fatalf("recovered LiveRuns = %d, want %d", got, numRuns)
		}
		if err := eng2.Close(); err != nil {
			b.Fatalf("Close eng2: %v", err)
		}
	}
	elapsedNS := float64(b.Elapsed().Nanoseconds())
	b.ReportMetric(elapsedNS/float64(b.N*numRuns), "ns/run")
}
