package engine

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

func makeBenchColdEntry(seq uint64) ColdIndexEntry {
	var idBuf [24]byte
	copy(idBuf[:8], "benchid-")
	binary.BigEndian.PutUint64(idBuf[8:16], seq)
	binary.BigEndian.PutUint64(idBuf[16:24], seq^0x9e3779b97f4a7c15)
	id := make([]byte, 24)
	copy(id, idBuf[:])
	return ColdIndexEntry{
		ItemIDHash:  queue.HashItemID(id),
		GroupID:     makeTestGroupID(seq % 64),
		PointerHash: coldqueue.PointerHashFromUint64((seq % 1024) + 1),
		AtMS:        1_700_000_000_000 + int64(seq),
		EnqueueLSN:  seq + 1,
		MutLSN:      seq + 1,
		ColdLoc: coldqueue.ColdLocHint{
			BlockID:    uint32(seq/64) + 1,
			BlockEpoch: 1,
			SlotOrPage: uint16(seq % 64),
			BlockType:  coldqueue.BlockType(0x11),
			Valid:      true,
		},
		ItemID: id,
	}
}

func openBenchPebbleMemFS(b *testing.B) (*PebbleColdIndex, *pebble.Cache) {
	b.Helper()
	cache := pebble.NewCache(32 << 20)
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/coldidx",
		FS:            vfs.NewMem(),
		Cache:         cache,
		MemTableBytes: 8 << 20,
	})
	if err != nil {
		cache.Unref()
		b.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	b.Cleanup(func() {
		_ = idx.Close()
		cache.Unref()
	})
	return idx, cache
}

// BenchmarkColdIndexV1_PutBatch measures steady-state v1 PutBatch throughput
// across strictly advancing spill epochs (the common production spill path).
func BenchmarkColdIndexV1_PutBatch(b *testing.B) {
	for _, batchSize := range []int{16, 128} {
		b.Run(fmt.Sprintf("PebbleMemFS/n=%d", batchSize), func(b *testing.B) {
			idx, _ := openBenchPebbleMemFS(b)
			batch := make([]ColdIndexEntry, batchSize)
			var seq uint64
			var epoch uint64

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				epoch++
				for j := 0; j < batchSize; j++ {
					seq++
					batch[j] = makeBenchColdEntry(seq)
				}
				if err := idx.PutBatch(epoch, batch); err != nil {
					b.Fatalf("PutBatch: %v", err)
				}
			}
		})

		b.Run(fmt.Sprintf("MemColdIndex/n=%d", batchSize), func(b *testing.B) {
			idx := NewMemColdIndex()
			defer func() { _ = idx.Close() }()
			batch := make([]ColdIndexEntry, batchSize)
			var seq uint64
			var epoch uint64

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				epoch++
				for j := 0; j < batchSize; j++ {
					seq++
					batch[j] = makeBenchColdEntry(seq)
				}
				if err := idx.PutBatch(epoch, batch); err != nil {
					b.Fatalf("PutBatch: %v", err)
				}
			}
		})
	}
}

// BenchmarkColdIndexV1_PutBatchSameEpoch measures repeated PutBatch writes at a
// reused spillEpoch (matching production asyncSpillWorker bursts between
// MarkDeleted retirements) against an existing flushed Pebble DB.
func BenchmarkColdIndexV1_PutBatchSameEpoch(b *testing.B) {
	for _, batchSize := range []int{16, 128} {
		b.Run(fmt.Sprintf("PebbleMemFS/n=%d", batchSize), func(b *testing.B) {
			idx, _ := openBenchPebbleMemFS(b)
			seed := make([]ColdIndexEntry, 4096)
			for i := range seed {
				seed[i] = makeBenchColdEntry(uint64(i + 1))
			}
			if err := idx.PutBatch(1, seed); err != nil {
				b.Fatalf("PutBatch seed: %v", err)
			}
			if err := idx.Flush(context.Background()); err != nil {
				b.Fatalf("Flush: %v", err)
			}
			// Prime epoch 2 once so spillEpoch == maxWrittenEpoch on every op.
			if err := idx.PutBatch(2, []ColdIndexEntry{makeBenchColdEntry(10000)}); err != nil {
				b.Fatalf("PutBatch prime: %v", err)
			}
			entries := make([]ColdIndexEntry, batchSize)
			var seq uint64 = 10000

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for j := range entries {
					seq++
					entries[j] = makeBenchColdEntry(seq)
				}
				if err := idx.PutBatch(2, entries); err != nil {
					b.Fatalf("PutBatch: %v", err)
				}
			}
		})
	}
}

// BenchmarkColdIndexV1_MarkDeleted measures v1 MarkDeleted latency at advancing
// retire epochs against an existing flushed Pebble DB.
func BenchmarkColdIndexV1_MarkDeleted(b *testing.B) {
	const batchSize = 16
	b.Run("PebbleMemFS/n=16", func(b *testing.B) {
		idx, _ := openBenchPebbleMemFS(b)
		seed := make([]ColdIndexEntry, 2048)
		for i := range seed {
			seed[i] = makeBenchColdEntry(uint64(i + 1))
		}
		if err := idx.PutBatch(1, seed); err != nil {
			b.Fatalf("PutBatch seed: %v", err)
		}
		if err := idx.Flush(context.Background()); err != nil {
			b.Fatalf("Flush: %v", err)
		}

		keys := make([]ColdIndexDeleteKey, batchSize)
		epoch := uint64(1)
		var seq uint64

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			epoch++
			for j := 0; j < batchSize; j++ {
				seq++
				e := seed[seq%uint64(len(seed))]
				keys[j] = ColdIndexDeleteKey{
					ItemIDHash: e.ItemIDHash,
					GroupID:    e.GroupID,
					MaxMutLSN:  e.MutLSN,
				}
			}
			if err := idx.MarkDeleted(epoch, keys); err != nil {
				b.Fatalf("MarkDeleted: %v", err)
			}
		}
	})
}

// BenchmarkColdIndexV1_LookupByItem measures flushed SST point lookup hit and
// Bloom-filtered miss latency.
func BenchmarkColdIndexV1_LookupByItem(b *testing.B) {
	const totalItems = 10_000
	idx, _ := openBenchPebbleMemFS(b)

	entries := make([]ColdIndexEntry, totalItems)
	for i := range entries {
		entries[i] = makeBenchColdEntry(uint64(i + 1))
	}
	for off := 0; off < totalItems; off += 500 {
		end := off + 500
		if end > totalItems {
			end = totalItems
		}
		if err := idx.PutBatch(uint64(off/500+1), entries[off:end]); err != nil {
			b.Fatalf("PutBatch: %v", err)
		}
	}
	if err := idx.Flush(context.Background()); err != nil {
		b.Fatalf("Flush: %v", err)
	}
	maxEp := idx.MaxWrittenEpoch()

	missKeys := make([]queue.ItemKey, 4096)
	for i := range missKeys {
		missKeys[i] = queue.HashItemID([]byte(fmt.Sprintf("missing-item-%d", i)))
	}

	b.Run("PebbleMemFS/Hit", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			k := entries[i%totalItems].ItemIDHash
			_, ok, err := idx.GetItem(k, maxEp, nil)
			if err != nil || !ok {
				b.Fatalf("LookupByItem hit failed: ok=%v err=%v", ok, err)
			}
		}
	})

	b.Run("PebbleMemFS/Miss_Bloom", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			k := missKeys[i%len(missKeys)]
			_, ok, err := idx.GetItem(k, maxEp, nil)
			if err != nil || ok {
				b.Fatalf("LookupByItem miss failed: ok=%v err=%v", ok, err)
			}
		}
	})
}

// BenchmarkColdIndexV1_DeleteKeys measures flushed-SST DeleteKeys latency and
// allocations over 512 keys in random order (with MaxMutLSN > 0, matching the
// production post-checkpoint retirement drain).
func BenchmarkColdIndexV1_DeleteKeys(b *testing.B) {
	const (
		totalItems = 16_384
		batchSize  = 512
	)
	entries := make([]ColdIndexEntry, totalItems)
	allDelKeys := make([]ColdIndexDeleteKey, totalItems)
	for i := range entries {
		entries[i] = makeBenchColdEntry(uint64(i + 1))
		allDelKeys[i] = ColdIndexDeleteKey{
			ItemIDHash: entries[i].ItemIDHash,
			GroupID:    entries[i].GroupID,
			MaxMutLSN:  entries[i].MutLSN,
		}
	}

	for _, chunkSize := range []int{32, 256, 512} {
		b.Run(fmt.Sprintf("PebbleMemFS/512keys_chunk=%d", chunkSize), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				cache := pebble.NewCache(32 << 20)
				idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
					Dir:           "/coldidx-del",
					FS:            vfs.NewMem(),
					Cache:         cache,
					MemTableBytes: 4 << 20,
				})
				if err != nil {
					cache.Unref()
					b.Fatalf("OpenPebbleColdIndex: %v", err)
				}
				for off := 0; off < totalItems; off += 512 {
					end := min(off+512, totalItems)
					if err := idx.PutBatch(uint64(off/512+1), entries[off:end]); err != nil {
						b.Fatalf("PutBatch: %v", err)
					}
				}
				maxEp := idx.MaxWrittenEpoch()
				if err := idx.Flush(context.Background()); err != nil {
					b.Fatalf("Flush: %v", err)
				}

				// Pick 512 keys spread across the full flushed keyspace.
				delBatch := make([]ColdIndexDeleteKey, batchSize)
				for j := range delBatch {
					delBatch[j] = allDelKeys[(j*31)%totalItems]
				}

				b.StartTimer()
				for off := 0; off < len(delBatch); off += chunkSize {
					end := min(off+chunkSize, len(delBatch))
					if err := idx.DeleteKeys(maxEp, delBatch[off:end]); err != nil {
						b.Fatalf("DeleteKeys: %v", err)
					}
				}
				b.StopTimer()
				_ = idx.Close()
				cache.Unref()
			}
		})
	}
}

// BenchmarkColdIndexV1_ScrubStep measures a full scrub pass over 4,000 items
// (half dead/deleted, half live) in PebbleMemFS.
func BenchmarkColdIndexV1_ScrubStep(b *testing.B) {
	ctx := context.Background()
	const numItems = 4000
	entries := make([]ColdIndexEntry, numItems)
	delKeys := make([]ColdIndexDeleteKey, 0, numItems/2)
	for i := range entries {
		entries[i] = makeBenchColdEntry(uint64(i + 1))
		if i%2 == 0 {
			delKeys = append(delKeys, ColdIndexDeleteKey{
				ItemIDHash: entries[i].ItemIDHash,
				GroupID:    entries[i].GroupID,
				MaxMutLSN:  entries[i].MutLSN,
			})
		}
	}

	b.Run("PebbleMemFS/4kItems", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			cache := pebble.NewCache(16 << 20)
			idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
				Dir:           "/coldidx",
				FS:            vfs.NewMem(),
				Cache:         cache,
				MemTableBytes: 4 << 20,
			})
			if err != nil {
				cache.Unref()
				b.Fatalf("Open: %v", err)
			}
			if err := idx.PutBatch(1, entries); err != nil {
				b.Fatalf("PutBatch: %v", err)
			}
			if err := idx.MarkDeleted(2, delKeys); err != nil {
				b.Fatalf("MarkDeleted: %v", err)
			}
			if err := idx.Flush(context.Background()); err != nil {
				b.Fatalf("Flush: %v", err)
			}

			var cur ColdIndexScrubCursor
			b.StartTimer()
			for {
				st, err := idx.ScrubStep(ctx, &cur, 1024, 2, nil, nil)
				if err != nil {
					b.Fatalf("ScrubStep: %v", err)
				}
				if st.Done {
					break
				}
			}
			b.StopTimer()
			_ = idx.Close()
			cache.Unref()
		}
	})
}
