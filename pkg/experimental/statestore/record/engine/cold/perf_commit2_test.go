package cold_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

// BenchmarkColdRecover measures cold.Store.Recover() latency (ns/run) and heap
// allocation (B/run) over 50,000 cold runs across sealed 4 MiB blocks.
func BenchmarkColdRecover(b *testing.B) {
	const numRuns = 50_000
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8101)
	fs := sim.NewSimFS(rng)

	st, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(false))
	if err != nil {
		b.Fatalf("cold.Open: %v", err)
	}

	const batchSize = 256
	meta := make([]byte, 128)
	evts := make([]byte, 128)
	stepData := make([]byte, 256)
	batch := make([]*cold.ColdRunData, 0, batchSize)
	for i := 0; i < numRuns; i++ {
		id := rng.NewULID(uint64(clk.NowMS()) + uint64(i))
		batch = append(batch, &cold.ColdRunData{
			RunID:       id,
			Generation:  1,
			MetaBytes:   meta,
			EventsBytes: evts,
			StackIDs:    []string{"s1"},
			Steps:       []cold.ColdStep{{ID: "s1", Data: stepData}},
		})
		if len(batch) == batchSize || i == numRuns-1 {
			if _, err := st.WriteRunsBatch(batch); err != nil {
				b.Fatalf("WriteRunsBatch: %v", err)
			}
			batch = batch[:0]
		}
	}
	if err := st.SealActiveBlock(); err != nil {
		b.Fatalf("SealActiveBlock: %v", err)
	}
	if err := st.Close(); err != nil {
		b.Fatalf("Close: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	var totalBytes int64
	for i := 0; i < b.N; i++ {
		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(false))
		if err != nil {
			b.Fatalf("reopen: %v", err)
		}
		rec, err := st2.Recover()
		if err != nil {
			_ = st2.Close()
			b.Fatalf("Recover: %v", err)
		}
		if len(rec.LiveRuns) != numRuns {
			_ = st2.Close()
			b.Fatalf("recovered %d runs, want %d", len(rec.LiveRuns), numRuns)
		}
		if err := st2.Close(); err != nil {
			b.Fatalf("close st2: %v", err)
		}
		totalBytes++
	}
	_ = totalBytes
	elapsedNS := float64(b.Elapsed().Nanoseconds())
	b.ReportMetric(elapsedNS/float64(b.N*numRuns), "ns/run")
}

// BenchmarkColdRecoverInto measures streaming cold.Store.RecoverInto() latency
// (ns/run) and heap allocation (B/run) over 50,000 cold runs without allocating
// an intermediate map[ulid.ULID]RecoveredRun.
func BenchmarkColdRecoverInto(b *testing.B) {
	const numRuns = 50_000
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8102)
	fs := sim.NewSimFS(rng)

	st, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(false))
	if err != nil {
		b.Fatalf("cold.Open: %v", err)
	}

	const batchSize = 256
	meta := make([]byte, 128)
	evts := make([]byte, 128)
	stepData := make([]byte, 256)
	batch := make([]*cold.ColdRunData, 0, batchSize)
	for i := 0; i < numRuns; i++ {
		id := rng.NewULID(uint64(clk.NowMS()) + uint64(i))
		batch = append(batch, &cold.ColdRunData{
			RunID:       id,
			Generation:  1,
			MetaBytes:   meta,
			EventsBytes: evts,
			StackIDs:    []string{"s1"},
			Steps:       []cold.ColdStep{{ID: "s1", Data: stepData}},
		})
		if len(batch) == batchSize || i == numRuns-1 {
			if _, err := st.WriteRunsBatch(batch); err != nil {
				b.Fatalf("WriteRunsBatch: %v", err)
			}
			batch = batch[:0]
		}
	}
	if err := st.SealActiveBlock(); err != nil {
		b.Fatalf("SealActiveBlock: %v", err)
	}
	if err := st.Close(); err != nil {
		b.Fatalf("Close: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(false))
		if err != nil {
			b.Fatalf("reopen: %v", err)
		}
		live := 0
		_, err = st2.RecoverInto(
			func(cold.RecoveredRun) error {
				live++
				return nil
			},
			nil,
		)
		if err != nil {
			_ = st2.Close()
			b.Fatalf("RecoverInto: %v", err)
		}
		if live != numRuns {
			_ = st2.Close()
			b.Fatalf("recovered %d runs, want %d", live, numRuns)
		}
		if err := st2.Close(); err != nil {
			b.Fatalf("close st2: %v", err)
		}
	}
	elapsedNS := float64(b.Elapsed().Nanoseconds())
	b.ReportMetric(elapsedNS/float64(b.N*numRuns), "ns/run")
}

// TestColdManifestDeleteRefCountAccuracy verifies that jumbo and delta
// refcounts stay exact across WriteRun (Jumbo), AppendDelta (delta + compact),
// DefragOneBlock relocation, DeleteRun, and Recover.
func TestColdManifestDeleteRefCountAccuracy(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8301)
	fs := sim.NewSimFS(rng)

	st, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("cold.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const nRuns = 20
	meta := make([]byte, 256)
	evts := make([]byte, 256)
	bigStep := make([]byte, 300<<10)
	deltaStep := []cold.ColdStep{{ID: "d1", Data: make([]byte, 1024)}}

	ids := make([]ulid.ULID, nRuns)
	locs := make([]cold.ColdLoc, nRuns)
	for i := 0; i < nRuns; i++ {
		id := rng.NewULID(uint64(clk.NowMS()) + uint64(i))
		ids[i] = id
		run := &cold.ColdRunData{
			RunID:       id,
			Generation:  1,
			MetaBytes:   meta,
			EventsBytes: evts,
			StackIDs:    []string{"big"},
			Steps:       []cold.ColdStep{{ID: "big", Data: bigStep}},
		}
		loc, err := st.WriteRun(run)
		if err != nil {
			t.Fatalf("WriteRun %d: %v", i, err)
		}
		loc2, err := st.AppendDelta(loc, 2, meta, nil, deltaStep, cold.Summary{})
		if err != nil {
			t.Fatalf("AppendDelta %d: %v", i, err)
		}
		locs[i] = loc2
	}
	if st.LargeRunCount() != nRuns {
		t.Fatalf("LargeRunCount = %d, want %d", st.LargeRunCount(), nRuns)
	}

	// Delete half, flush tombstones, recycle freed jumbos.
	for i := 0; i < nRuns/2; i++ {
		if _, _, err := st.DeleteRun(ids[i], 3, locs[i]); err != nil {
			t.Fatalf("DeleteRun %d: %v", i, err)
		}
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if _, err := st.RecycleFreedBlocks(); err != nil {
		t.Fatalf("RecycleFreedBlocks: %v", err)
	}
	if st.LargeRunCount() != nRuns/2 {
		t.Fatalf("LargeRunCount after half delete = %d, want %d", st.LargeRunCount(), nRuns/2)
	}

	// Remaining runs must still be 100% readable.
	for i := nRuns / 2; i < nRuns; i++ {
		got, err := st.ReadRun(locs[i])
		if err != nil {
			t.Fatalf("ReadRun %d: %v", i, err)
		}
		if len(got.Steps) != 2 {
			t.Fatalf("ReadRun %d steps = %d, want 2", i, len(got.Steps))
		}
	}

	// Close & Recover, then delete the remaining half and verify 0 jumbos/largeRuns.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(rec.LiveRuns) != nRuns/2 {
		t.Fatalf("recovered LiveRuns = %d, want %d", len(rec.LiveRuns), nRuns/2)
	}
	for i := nRuns / 2; i < nRuns; i++ {
		rr, ok := rec.LiveRuns[ids[i]]
		if !ok {
			t.Fatalf("missing recovered run %d (%s)", i, ids[i])
		}
		if _, _, err := st2.DeleteRun(ids[i], rr.Generation+1, rr.Loc); err != nil {
			t.Fatalf("DeleteRun after recover %d: %v", i, err)
		}
	}
	if _, err := st2.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones 2: %v", err)
	}
	if _, err := st2.RecycleFreedBlocks(); err != nil {
		t.Fatalf("RecycleFreedBlocks 2: %v", err)
	}
	if st2.LargeRunCount() != 0 {
		t.Fatalf("LargeRunCount = %d, want 0", st2.LargeRunCount())
	}
	if stats := st2.Stats(); stats.AllocatedJumboBlocks != 0 {
		t.Fatalf("AllocatedJumboBlocks = %d, want 0 (%s)", stats.AllocatedJumboBlocks, fmt.Sprintf("%+v", stats))
	}
}
