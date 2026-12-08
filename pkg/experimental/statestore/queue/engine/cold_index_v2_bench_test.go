package engine

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func makeBenchPtrKey(scopeNum, l5Num uint64) queue.PointerKey {
	return makeTestPointerKey(1, 2, 3, scopeNum, 1, 1, l5Num)
}

func makeBenchColdItem(seq uint64, ptrHash coldqueue.PointerHash, atMS int64, payloadSize int) coldqueue.ColdItem {
	id := make([]byte, 24)
	copy(id[:8], "shallow-")
	binary.BigEndian.PutUint64(id[8:16], seq)
	binary.BigEndian.PutUint64(id[16:24], seq^0x517cc1b727220a95)
	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte(seq + uint64(i))
	}
	return coldqueue.ColdItem{
		ItemIDHash:  queue.HashItemID(id),
		GroupID:     makeTestGroupID(seq % 64),
		PointerHash: ptrHash,
		AtMS:        atMS,
		EnqueueLSN:  seq + 1,
		LastMutLSN:  seq + 1,
		ItemID:      id,
		Payload:     payload,
	}
}

func dirDiskBytes(dir string) int64 {
	var total int64
	_ = filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// BenchmarkColdIndexV2_ShallowTier_BeforeVsAfter compares spilling & refilling
// 4,096 shallow partitions (1 item of 256 B each) using:
//   - Before: ODirectFIFOWheelStore (AppendFIFO + FlushUpTo) + ColdIndex.PutBatch
//   - After:  PebbleColdIndex.WriteSpillBatch ('i'+'g'+'h'+'p'+'q', zero ODirect)
//
// Reports latency, heap allocations, and on-disk bytes per partition.
func BenchmarkColdIndexV2_ShallowTier_BeforeVsAfter(b *testing.B) {
	ctx := context.Background()
	const numPtrs = 4096
	const payloadSize = 256
	const batchPtrs = 64
	const baseAtMS = int64(1_700_000_000_000)

	ptrs := make([]queue.PointerKey, numPtrs)
	ptrHashes := make([]coldqueue.PointerHash, numPtrs)
	coldItems := make([]coldqueue.ColdItem, numPtrs)
	idxEntries := make([]ColdIndexEntry, numPtrs)
	ptrMetas := make([]ColdPointerMeta, numPtrs)
	shallowItems := make([]ShallowFIFOItem, numPtrs)

	for i := 0; i < numPtrs; i++ {
		pk := makeBenchPtrKey(uint64(i/16+1), uint64(i+1))
		ph := pk.PointerHash()
		ptrs[i] = pk
		ptrHashes[i] = ph
		ci := makeBenchColdItem(uint64(i+1), ph, baseAtMS+int64(i), payloadSize)
		coldItems[i] = ci
		idxEntries[i] = ColdIndexEntry{
			ItemIDHash:  ci.ItemIDHash,
			GroupID:     ci.GroupID,
			PointerHash: ph,
			AtMS:        ci.AtMS,
			EnqueueLSN:  ci.EnqueueLSN,
			MutLSN:      ci.LastMutLSN,
			ItemID:      ci.ItemID,
		}
		ptrMetas[i] = ColdPointerMeta{
			Pointer:          pk,
			PointerHash:      ph,
			StorageTier:      ColdStorageTierPebble,
			ColdCount:        1,
			ColdFloorMS:      ci.AtMS,
			ColdTailMaxAtMS:  ci.AtMS,
			ShallowFIFOBytes: int64(payloadSize + len(ci.ItemID) + 57),
		}
		shallowItems[i] = ShallowFIFOItem{
			Lane: coldqueue.LaneNormal,
			Item: ci,
		}
	}

	b.Run("Before_ODirectFIFO_Spill4kPartitions", func(b *testing.B) {
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		var totalDiskBytes int64
		b.ReportAllocs()
		b.ResetTimer()
		for iter := 0; iter < b.N; iter++ {
			b.StopTimer()
			iterFS := sim.NewSimFS(sim.NewRand(uint64(100 + iter)))
			iterFS.SetRequireAlignedIO(coldqueue.PageSize)
			coldStore, err := coldqueue.Open(coldqueue.Options{
				FS:     iterFS,
				Clock:  clk,
				SyncIO: false,
			})
			if err != nil {
				b.Fatalf("coldqueue.Open: %v", err)
			}
			pebbleDir := filepath.Join(b.TempDir(), "coldidx")
			idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
				Dir:           pebbleDir,
				MemTableBytes: 8 << 20,
			})
			if err != nil {
				b.Fatalf("OpenPebbleColdIndex: %v", err)
			}
			b.StartTimer()

			var epoch uint64
			for off := 0; off < numPtrs; off += batchPtrs {
				epoch++
				end := off + batchPtrs
				for j := off; j < end; j++ {
					if _, err := coldStore.AppendFIFO(1, ptrHashes[j], coldqueue.LaneNormal, false, coldItems[j:j+1]); err != nil {
						b.Fatalf("AppendFIFO: %v", err)
					}
				}
				if err := idx.PutBatch(epoch, idxEntries[off:end]); err != nil {
					b.Fatalf("PutBatch: %v", err)
				}
			}
			if err := coldStore.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
				b.Fatalf("FlushUpTo: %v", err)
			}
			if err := idx.Flush(context.Background()); err != nil {
				b.Fatalf("idx.Flush: %v", err)
			}

			b.StopTimer()
			totalDiskBytes += iterFS.Stats().BytesWritten + dirDiskBytes(pebbleDir)
			_ = coldStore.Close()
			_ = idx.Close()
		}
		if b.N > 0 {
			b.ReportMetric(float64(totalDiskBytes)/float64(b.N*numPtrs), "disk-B/part")
		}
	})

	b.Run("After_PebbleShallow_Spill4kPartitions", func(b *testing.B) {
		var totalDiskBytes int64
		b.ReportAllocs()
		b.ResetTimer()
		for iter := 0; iter < b.N; iter++ {
			b.StopTimer()
			pebbleDir := filepath.Join(b.TempDir(), "coldidx")
			idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
				Dir:           pebbleDir,
				MemTableBytes: 8 << 20,
			})
			if err != nil {
				b.Fatalf("OpenPebbleColdIndex: %v", err)
			}
			b.StartTimer()

			var epoch uint64
			for off := 0; off < numPtrs; off += batchPtrs {
				epoch++
				end := off + batchPtrs
				if err := idx.WriteSpillBatch(epoch, ColdSpillBatch{
					Items:        idxEntries[off:end],
					PtrMetas:     ptrMetas[off:end],
					ShallowItems: shallowItems[off:end],
				}); err != nil {
					b.Fatalf("WriteSpillBatch: %v", err)
				}
			}
			if err := idx.Flush(context.Background()); err != nil {
				b.Fatalf("idx.Flush: %v", err)
			}

			b.StopTimer()
			totalDiskBytes += dirDiskBytes(pebbleDir)
			_ = idx.Close()
		}
		if b.N > 0 {
			b.ReportMetric(float64(totalDiskBytes)/float64(b.N*numPtrs), "disk-B/part")
		}
	})

	// Refill read latency: PopFIFO (ODirect) vs ScanShallowFIFO (Pebble 'q')
	// across 4,096 flushed partitions.
	b.Run("Before_ODirectFIFO_RefillRead1Item", func(b *testing.B) {
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		iterFS := sim.NewSimFS(sim.NewRand(777))
		iterFS.SetRequireAlignedIO(coldqueue.PageSize)
		coldStore, err := coldqueue.Open(coldqueue.Options{
			FS:     iterFS,
			Clock:  clk,
			SyncIO: false,
		})
		if err != nil {
			b.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = coldStore.Close() }()
		for i := 0; i < numPtrs; i++ {
			if _, err := coldStore.AppendFIFO(1, ptrHashes[i], coldqueue.LaneNormal, false, coldItems[i:i+1]); err != nil {
				b.Fatalf("AppendFIFO: %v", err)
			}
		}
		if err := coldStore.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			b.Fatalf("FlushUpTo: %v", err)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ph := ptrHashes[i%numPtrs]
			nGot := 0
			if _, err := coldStore.PeekFIFO(ctx, 1, ph, coldqueue.LaneNormal, math.MinInt64, math.MaxInt64, 1, func(coldqueue.ColdItem) bool {
				nGot++
				return true
			}); err != nil {
				b.Fatalf("PeekFIFO: %v", err)
			}
			if nGot != 1 {
				b.Fatalf("expected 1 item, got %d", nGot)
			}
		}
	})

	b.Run("After_PebbleShallow_RefillRead1Item", func(b *testing.B) {
		idx, _ := openBenchPebbleMemFS(b)
		for off := 0; off < numPtrs; off += batchPtrs {
			end := off + batchPtrs
			if err := idx.WriteSpillBatch(uint64(off/batchPtrs+1), ColdSpillBatch{
				Items:        idxEntries[off:end],
				PtrMetas:     ptrMetas[off:end],
				ShallowItems: shallowItems[off:end],
			}); err != nil {
				b.Fatalf("WriteSpillBatch: %v", err)
			}
		}
		if err := idx.Flush(context.Background()); err != nil {
			b.Fatalf("Flush: %v", err)
		}
		maxEp := idx.MaxWrittenEpoch()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ph := ptrHashes[i%numPtrs]
			got, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ph,
				Lane:        coldqueue.LaneNormal,
				Limit:       1,
			}, maxEp, nil)
			if err != nil || len(got) != 1 {
				b.Fatalf("ScanShallowFIFO: len=%d err=%v", len(got), err)
			}
		}
	})
}

// BenchmarkColdIndexV2_NewOps measures the new Phase 1 'h', 'p', and 'q'
// operations over flushed Pebble SSTs.
func BenchmarkColdIndexV2_NewOps(b *testing.B) {
	const numScopes = 16
	const ptrsPerScope = 512 // 8,192 total pointers
	const numPtrs = numScopes * ptrsPerScope
	const baseAtMS = int64(1_700_000_000_000)

	idx, _ := openBenchPebbleMemFS(b)
	ptrs := make([]queue.PointerKey, numPtrs)
	ptrHashes := make([]coldqueue.PointerHash, numPtrs)
	metas := make([]ColdPointerMeta, numPtrs)

	for i := 0; i < numPtrs; i++ {
		pk := makeBenchPtrKey(uint64(i/ptrsPerScope+1), uint64(i+1))
		ph := pk.PointerHash()
		ptrs[i] = pk
		ptrHashes[i] = ph
		metas[i] = ColdPointerMeta{
			Pointer:          pk,
			PointerHash:      ph,
			StorageTier:      ColdStorageTierPebble,
			ColdCount:        16,
			ColdFloorMS:      baseAtMS,
			ColdTailMaxAtMS:  baseAtMS + 16,
			ShallowFIFOBytes: 4096,
		}
	}

	var epoch uint64
	for off := 0; off < numPtrs; off += 256 {
		epoch++
		end := off + 256
		if err := idx.PutPointerMeta(epoch, metas[off:end]); err != nil {
			b.Fatalf("PutPointerMeta: %v", err)
		}
	}
	// Populate 16 shallow items on 128 pointers for ScanShallowFIFO_16Items.
	shallowBatch := make([]ShallowFIFOItem, 0, 128*16)
	var seq uint64
	for p := 0; p < 128; p++ {
		for k := 0; k < 16; k++ {
			seq++
			ci := makeBenchColdItem(seq, ptrHashes[p], baseAtMS+int64(k*10), 256)
			shallowBatch = append(shallowBatch, ShallowFIFOItem{
				Lane: coldqueue.LaneNormal,
				Item: ci,
			})
		}
	}
	epoch++
	if err := idx.PutShallowFIFO(epoch, shallowBatch); err != nil {
		b.Fatalf("PutShallowFIFO: %v", err)
	}
	if err := idx.Flush(context.Background()); err != nil {
		b.Fatalf("Flush: %v", err)
	}
	maxEp := idx.MaxWrittenEpoch()

	missHashes := make([]coldqueue.PointerHash, 1024)
	for i := range missHashes {
		missHashes[i] = makeBenchPtrKey(999_999, uint64(i+1)).PointerHash()
	}

	b.Run("LookupPointerKey/Hit", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, ok, err := idx.GetPointerKey(ptrHashes[i%numPtrs], maxEp, nil)
			if err != nil || !ok {
				b.Fatalf("LookupPointerKey hit: ok=%v err=%v", ok, err)
			}
		}
	})

	b.Run("LookupPointerKey/Miss_Bloom", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, ok, err := idx.GetPointerKey(missHashes[i%len(missHashes)], maxEp, nil)
			if err != nil || ok {
				b.Fatalf("LookupPointerKey miss: ok=%v err=%v", ok, err)
			}
		}
	})

	b.Run("GetPointerMeta/Hit", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			p := ptrs[i%numPtrs]
			_, ok, err := idx.GetPointerMeta(p.Scope.L4, ptrHashes[i%numPtrs], maxEp, nil)
			if err != nil || !ok {
				b.Fatalf("GetPointerMeta: ok=%v err=%v", ok, err)
			}
		}
	})

	b.Run("ListPointerMetaByScope/Page64", func(b *testing.B) {
		scopeL4 := ptrs[0].Scope.L4
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			got, _, err := idx.ListPointerMetaByScope(ColdPointerListOptions{
				ScopeL4: scopeL4,
				Limit:   64,
			}, maxEp, nil)
			if err != nil || len(got) != 64 {
				b.Fatalf("ListPointerMetaByScope: len=%d err=%v", len(got), err)
			}
		}
	})

	b.Run("ScanShallowFIFO/16Items", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			got, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ptrHashes[i%128],
				Lane:        coldqueue.LaneNormal,
				Limit:       16,
			}, maxEp, nil)
			if err != nil || len(got) != 16 {
				b.Fatalf("ScanShallowFIFO: len=%d err=%v", len(got), err)
			}
		}
	})

	b.Run("WriteSpillBatch/Mixed16Items4Ptrs", func(b *testing.B) {
		wIdx, _ := openBenchPebbleMemFS(b)
		const ringSize = 64
		batches := make([]ColdSpillBatch, ringSize)
		var seq uint64
		for r := 0; r < ringSize; r++ {
			items := make([]ColdIndexEntry, 16)
			pms := make([]ColdPointerMeta, 4)
			sh := make([]ShallowFIFOItem, 16)
			for p := 0; p < 4; p++ {
				pk := makeBenchPtrKey(uint64(r%16+1), uint64(r*4+p+1))
				ph := pk.PointerHash()
				pms[p] = ColdPointerMeta{
					Pointer:          pk,
					PointerHash:      ph,
					StorageTier:      ColdStorageTierPebble,
					ColdCount:        4,
					ColdFloorMS:      baseAtMS,
					ColdTailMaxAtMS:  baseAtMS + 4,
					ShallowFIFOBytes: 1400,
				}
				for k := 0; k < 4; k++ {
					seq++
					ci := makeBenchColdItem(seq, ph, baseAtMS+int64(k), 256)
					idxPos := p*4 + k
					items[idxPos] = ColdIndexEntry{
						ItemIDHash:  ci.ItemIDHash,
						GroupID:     ci.GroupID,
						PointerHash: ph,
						AtMS:        ci.AtMS,
						EnqueueLSN:  ci.EnqueueLSN,
						MutLSN:      ci.LastMutLSN,
						ItemID:      ci.ItemID,
					}
					sh[idxPos] = ShallowFIFOItem{
						Lane: coldqueue.LaneNormal,
						Item: ci,
					}
				}
			}
			batches[r] = ColdSpillBatch{
				Items:        items,
				PtrMetas:     pms,
				ShallowItems: sh,
			}
		}

		var ep uint64
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ep++
			if err := wIdx.WriteSpillBatch(ep, batches[i%ringSize]); err != nil {
				b.Fatalf("WriteSpillBatch: %v", err)
			}
		}
	})
}

// Keep unused imports check quiet if needed.
var _ = pebble.NoSync
var _ = vfs.NewMem
var _ = fmt.Sprintf
