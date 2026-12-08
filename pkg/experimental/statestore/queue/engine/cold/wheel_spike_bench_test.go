package coldqueue

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// BenchmarkAdvanceWheel_10kBucketsNoneDue measures idle 50ms-tick overhead of
// AdvanceWheel when 10,000 distinct wheel buckets exist across L1/L2/L3 and
// none are due yet.
func BenchmarkAdvanceWheel_10kBucketsNoneDue(b *testing.B) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sfs := sim.NewSimFS(sim.NewRand(901))
	sfs.SetRequireAlignedIO(PageSize)
	st, err := Open(Options{
		FS:              sfs,
		Clock:           clk,
		SyncIO:          true,
		MaxStagingBytes: 128 << 20,
	})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	baseMS := clk.NowMS()
	// Populate 10,000 distinct wheel buckets in the far future (L3 daily buckets
	// spanning 10,000 days + L2 hourly buckets + L1 minute buckets).
	items := make([]ColdItem, 0, 10_000)
	for i := 0; i < 10_000; i++ {
		atMS := baseMS + 2*86400_000 + int64(i)*86400_000
		items = append(items, ColdItem{
			ItemIDHash:  ItemKeyFromUint64(uint64(i + 1)),
			PointerHash: PointerHashFromUint64(1 + uint64(i%128)),
			AtMS:        atMS,
			EnqueueLSN:  uint64(i + 1),
			Payload:     []byte("x"),
		})
	}
	if _, err := st.PutFuture(0, items); err != nil {
		b.Fatalf("PutFuture: %v", err)
	}

	ctx := context.Background()
	budget := CascadeBudget{MaxItems: 4096, MaxBytes: 16 << 20}
	noop := func([]ColdItem, bool) error { return nil }

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		promoted, _, err := st.AdvanceWheel(ctx, 0, baseMS, budget, nil, noop)
		if err != nil {
			b.Fatalf("AdvanceWheel: %v", err)
		}
		if promoted != 0 {
			b.Fatalf("expected 0 promoted, got %d", promoted)
		}
	}
}

// BenchmarkAdvanceWheel_10kBucketsDueBudgeted measures per-tick AdvanceWheel
// latency when 10,000 distinct L1 buckets are all due at once and each call is
// capped by CascadeBudget{MaxItems: 64}.
func BenchmarkAdvanceWheel_10kBucketsDueBudgeted(b *testing.B) {
	ctx := context.Background()
	noop := func([]ColdItem, bool) error { return nil }
	budget := CascadeBudget{MaxItems: 64, MaxBytes: 16 << 20}

	// Build one store with 10,000 distinct due buckets; recreate only if drained.
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sfs := sim.NewSimFS(sim.NewRand(902))
	sfs.SetRequireAlignedIO(PageSize)
	st, err := Open(Options{
		FS:              sfs,
		Clock:           clk,
		SyncIO:          true,
		MaxStagingBytes: 128 << 20,
	})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	baseMS := clk.NowMS()
	seed := func(offset uint64) int64 {
		items := make([]ColdItem, 0, 10_000)
		// Put 10,000 items into 10,000 distinct L0 1s buckets directly in the
		// wheel via L0 horizon (< 60s? No, use L1/L0 via distinct timestamps
		// after advancing clock). Here we seed 10,000 distinct L3 day buckets
		// and jump the clock past all of them so 10,000 buckets are due.
		for i := 0; i < 10_000; i++ {
			atMS := baseMS + 2*86400_000 + int64(i)*86400_000
			items = append(items, ColdItem{
				ItemIDHash:  ItemKeyFromUint64(offset + uint64(i+1)),
				PointerHash: PointerHashFromUint64(1 + uint64(i%128)),
				AtMS:        atMS,
				EnqueueLSN:  offset + uint64(i+1),
				Payload:     []byte("x"),
			})
		}
		if _, err := st.PutFuture(0, items); err != nil {
			b.Fatalf("PutFuture: %v", err)
		}
		return baseMS + 2*86400_000 + int64(10_005)*86400_000
	}

	dueMS := seed(0)
	var nextOffset uint64 = 100_000
	remaining := 10_000

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if remaining < 5_000 {
			b.StopTimer()
			dueMS = seed(nextOffset)
			nextOffset += 100_000
			remaining += 10_000
			b.StartTimer()
		}
		promoted, _, err := st.AdvanceWheel(ctx, 0, dueMS, budget, nil, noop)
		if err != nil {
			b.Fatalf("AdvanceWheel: %v", err)
		}
		remaining -= promoted
	}
}
