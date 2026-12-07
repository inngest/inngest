package coldqueue

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// BenchmarkB2_BurstAndDrain models a heavy single-pointer FIFO burst (promoting
// to Tier-2 dedicated 4 MiB 0x10 blocks) followed by sequential batch drain.
func BenchmarkB2_BurstAndDrain(b *testing.B) {
	ctx := context.Background()
	const itemsPerIter = 20000
	const payloadSize = 512

	fs := sim.NewSimFS(sim.NewRand(200))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	now := clk.NowMS()

	items := make([]ColdItem, itemsPerIter)
	for i := 0; i < itemsPerIter; i++ {
		items[i] = makeTestItem(uint64(i+1), PointerHashFromUint64(1), now+int64(i), now, uint64(i+1), payloadSize)
	}

	b.ResetTimer()
	var totalBytesW, totalBytesR int64
	for iter := 0; iter < b.N; iter++ {
		iterFS := sim.NewSimFS(sim.NewRand(uint64(200 + iter)))
		iterFS.SetRequireAlignedIO(PageSize)
		s, err := Open(Options{
			FS:                    iterFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 512 << 10,
		})
		if err != nil {
			b.Fatalf("Open: %v", err)
		}

		for off := 0; off < itemsPerIter; off += 1000 {
			if _, err := s.AppendFIFO(1, PointerHashFromUint64(1), LaneNormal, false, items[off:off+1000]); err != nil {
				b.Fatalf("AppendFIFO: %v", err)
			}
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			b.Fatalf("FlushUpTo: %v", err)
		}

		var dst []ColdItem
		for {
			dst = dst[:0]
			ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(1), LaneNormal, 1000, 0, nil, &dst)
			if err != nil {
				b.Fatalf("PopFIFO: %v", err)
			}
			if ps.ColdEmpty {
				break
			}
		}

		ds := iterFS.Stats()
		totalBytesW += ds.BytesWritten
		totalBytesR += ds.BytesRead
		_ = s.Close()
	}
	b.StopTimer()
	if b.N > 0 {
		b.ReportMetric(float64(totalBytesW)/float64(b.N*itemsPerIter), "sim_bytes_written/item")
		b.ReportMetric(float64(totalBytesR)/float64(b.N*itemsPerIter), "sim_bytes_read/item")
	}
}

// BenchmarkB3_ManyMediumPointers models many Tier-1 medium pointers sharing
// 0x11 blocks with bounded staging slabs and random drain order.
func BenchmarkB3_ManyMediumPointers(b *testing.B) {
	ctx := context.Background()
	const numPtrs = 256
	const itemsPerPtr = 120
	const payloadSize = 512

	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	now := clk.NowMS()

	b.ResetTimer()
	var totalBytesW, totalBytesR int64
	for iter := 0; iter < b.N; iter++ {
		rng := sim.NewRand(uint64(300 + iter))
		iterFS := sim.NewSimFS(rng)
		iterFS.SetRequireAlignedIO(PageSize)
		s, err := Open(Options{
			FS:              iterFS,
			Clock:           clk,
			SyncIO:          true,
			MaxStagingBytes: 4 << 20, // force LRU staging slab flushes
		})
		if err != nil {
			b.Fatalf("Open: %v", err)
		}

		var lsn uint64
		for p := 0; p < numPtrs; p++ {
			batch := make([]ColdItem, itemsPerPtr)
			for i := 0; i < itemsPerPtr; i++ {
				lsn++
				batch[i] = makeTestItem(lsn, PointerHashFromUint64(uint64(p+1)), now+int64(i), now, lsn, payloadSize)
			}
			if _, err := s.AppendFIFO(1, PointerHashFromUint64(uint64(p+1)), LaneNormal, false, batch); err != nil {
				b.Fatalf("AppendFIFO: %v", err)
			}
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			b.Fatalf("FlushUpTo: %v", err)
		}

		// Random drain order across pointers.
		order := make([]int, numPtrs)
		for i := range order {
			order[i] = i
		}
		for i := numPtrs - 1; i > 0; i-- {
			j := rng.IntN(i + 1)
			order[i], order[j] = order[j], order[i]
		}
		var dst []ColdItem
		for _, p := range order {
			for {
				dst = dst[:0]
				ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(uint64(p+1)), LaneNormal, 200, 0, nil, &dst)
				if err != nil {
					b.Fatalf("PopFIFO: %v", err)
				}
				if ps.ColdEmpty {
					break
				}
			}
		}

		ds := iterFS.Stats()
		totalBytesW += ds.BytesWritten
		totalBytesR += ds.BytesRead
		_ = s.Close()
	}
	b.StopTimer()
	if b.N > 0 {
		totalItems := float64(b.N * numPtrs * itemsPerPtr)
		b.ReportMetric(float64(totalBytesW)/totalItems, "sim_bytes_written/item")
		b.ReportMetric(float64(totalBytesR)/totalItems, "sim_bytes_read/item")
	}
}

// BenchmarkB4_MidnightCronStorm models future jobs scheduled at T0 = now+2h
// (50% exact T0, 50% ±10s jitter), testing zero-copy fast-forward + storm-mode
// streaming promotion directly into cold FIFO.
func BenchmarkB4_MidnightCronStorm(b *testing.B) {
	ctx := context.Background()
	const numJobs = 12000
	const payloadSize = 512

	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	t0 := clk.NowMS()
	stormT := ((t0 + 2*3600*1000) / (3600 * 1000)) * (3600 * 1000)

	jobs := make([]ColdItem, numJobs)
	for i := 0; i < numJobs; i++ {
		at := stormT
		if i%2 == 1 {
			// ±10s jitter within the same hour/minute window around stormT
			at = stormT + int64((i%20)-10)*1000
		}
		jobs[i] = makeTestItem(uint64(i+1), PointerHashFromUint64(uint64(1+(i%64))), at, t0, uint64(i+1), payloadSize)
	}

	b.ResetTimer()
	var totalBytesW, totalBytesR, totalFF int64
	for iter := 0; iter < b.N; iter++ {
		iterFS := sim.NewSimFS(sim.NewRand(uint64(400 + iter)))
		iterFS.SetRequireAlignedIO(PageSize)
		s, err := Open(Options{
			FS:                    iterFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 256 << 10,
			StormThresholdBytes:   1 << 20,
		})
		if err != nil {
			b.Fatalf("Open: %v", err)
		}

		if _, err := s.PutFuture(1, jobs); err != nil {
			b.Fatalf("PutFuture: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			b.Fatalf("FlushUpTo: %v", err)
		}

		promoted, _, err := s.AdvanceWheel(ctx, 1, stormT+60*1000, CascadeBudget{}, nil, func(batch []ColdItem, _ bool) error {
			for _, it := range batch {
				if _, err := s.AppendFIFO(1, it.PointerHash, LaneNormal, false, []ColdItem{it}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			b.Fatalf("AdvanceWheel: %v", err)
		}
		if promoted != numJobs {
			b.Fatalf("promoted=%d, want %d", promoted, numJobs)
		}

		ds := iterFS.Stats()
		totalBytesW += ds.BytesWritten
		totalBytesR += ds.BytesRead
		totalFF += s.Stats().FastForwards
		_ = s.Close()
	}
	b.StopTimer()
	if b.N > 0 {
		b.ReportMetric(float64(totalBytesW)/float64(b.N*numJobs), "sim_bytes_written/item")
		b.ReportMetric(float64(totalBytesR)/float64(b.N*numJobs), "sim_bytes_read/item")
		b.ReportMetric(float64(totalFF)/float64(b.N), "fast_forwards/op")
	}
}

// BenchmarkB5_LazyCancelAndPop models 50% run cancellation (combining O(1)
// bulk time-range drop + lazy ItemTombstoneCheck) followed by draining remaining items.
func BenchmarkB5_LazyCancelAndPop(b *testing.B) {
	ctx := context.Background()
	const totalItems = 16000
	const payloadSize = 512

	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	now := clk.NowMS()

	items := make([]ColdItem, totalItems)
	for i := 0; i < totalItems; i++ {
		// First half in groupTS [1000..1999] (bulk-cancelable), second half in [5000..5999].
		gts := int64(1000 + (i % 1000))
		if i >= totalItems/2 {
			gts = int64(5000 + (i % 1000))
		}
		items[i] = makeTestItem(uint64(i+1), PointerHashFromUint64(1), now+int64(i), gts, uint64(i+1), payloadSize)
	}

	isCanceled := func(it *ColdItem) bool {
		ts := GroupTimestampMS(it.GroupID)
		return ts >= 1000 && ts <= 2000
	}

	b.ResetTimer()
	var totalBytesW, totalBytesR int64
	for iter := 0; iter < b.N; iter++ {
		iterFS := sim.NewSimFS(sim.NewRand(uint64(500 + iter)))
		iterFS.SetRequireAlignedIO(PageSize)
		s, err := Open(Options{
			FS:                    iterFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 512 << 10,
		})
		if err != nil {
			b.Fatalf("Open: %v", err)
		}

		for off := 0; off < totalItems; off += 1000 {
			if _, err := s.AppendFIFO(1, PointerHashFromUint64(1), LaneNormal, false, items[off:off+1000]); err != nil {
				b.Fatalf("AppendFIFO: %v", err)
			}
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			b.Fatalf("FlushUpTo: %v", err)
		}

		// O(1) bulk-drop whole blocks in [1000..2000].
		if _, _, err := s.DropBlocksInGroupTSRange(1, PointerHashFromUint64(1), 1000, 2000, ^uint64(0)); err != nil {
			b.Fatalf("DropBlocksInGroupTSRange: %v", err)
		}

		// Drain remaining live items with lazy tombstone check.
		var dst []ColdItem
		poppedTotal := 0
		for {
			dst = dst[:0]
			ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(1), LaneNormal, 1000, 0, isCanceled, &dst)
			if err != nil {
				b.Fatalf("PopFIFO: %v", err)
			}
			poppedTotal += ps.ItemsPopped
			if ps.ColdEmpty {
				break
			}
		}
		if poppedTotal != totalItems/2 {
			b.Fatalf("poppedTotal=%d, want %d", poppedTotal, totalItems/2)
		}

		ds := iterFS.Stats()
		totalBytesW += ds.BytesWritten
		totalBytesR += ds.BytesRead
		_ = s.Close()
	}
	b.StopTimer()
	if b.N > 0 {
		b.ReportMetric(float64(totalBytesW)/float64(b.N*totalItems), "sim_bytes_written/item")
		b.ReportMetric(float64(totalBytesR)/float64(b.N*totalItems), "sim_bytes_read/item")
	}
}
