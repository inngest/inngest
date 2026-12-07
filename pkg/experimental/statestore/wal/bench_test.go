package wal_test

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// makeBenchStepPayload constructs a realistic JSON step output of exact length n
// with natural JSON structure so LZ4 exercises realistic match-finding.
func makeBenchStepPayload(n int) []byte {
	const header = `{"step":"fetch-order","status":"completed","attempt":1,"run_id":"01J9ZK2M8N4P6Q8R0S2T4V6W8X","items":[`
	const tail = `]}`
	buf := make([]byte, 0, n)
	buf = append(buf, header...)
	for idx := 0; len(buf)+len(tail) < n; idx++ {
		if idx > 0 {
			buf = append(buf, ',')
		}
		item := fmt.Sprintf(`{"id":%d,"sku":"sku-%04d","qty":%d,"ok":true}`, idx, idx%97, (idx%5)+1)
		if len(buf)+len(item)+len(tail) > n {
			break
		}
		buf = append(buf, item...)
	}
	for len(buf)+len(tail) < n {
		buf = append(buf, ' ')
	}
	buf = append(buf, tail...)
	return buf[:n]
}

func BenchmarkWALAppendSync(b *testing.B) {
	fs, err := sys.NewOSFileStore(b.TempDir())
	if err != nil {
		b.Fatalf("NewOSFileStore: %v", err)
	}
	w, err := wal.Open(fs, wal.WithClock(sys.NewRealClock()), wal.WithWALDelay(0))
	if err != nil {
		b.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	const payloadSize = 512
	payload := makeBenchStepPayload(payloadSize)

	b.SetBytes(payloadSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: uint32(i & 15),
			Term:    1,
			Payload: payload,
		}); err != nil {
			b.Fatalf("Append: %v", err)
		}
	}
	b.StopTimer()
}

func BenchmarkWALAppendBatched(b *testing.B) {
	fs, err := sys.NewOSFileStore(b.TempDir())
	if err != nil {
		b.Fatalf("NewOSFileStore: %v", err)
	}
	w, err := wal.Open(fs,
		wal.WithClock(sys.NewRealClock()),
		wal.WithWALDelay(2*time.Millisecond),
	)
	if err != nil {
		b.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	const payloadSize = 512
	payload := makeBenchStepPayload(payloadSize)
	var workerSeq atomic.Uint32

	b.SetBytes(payloadSize)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		shardID := workerSeq.Add(1) & 15
		rec := wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: shardID,
			Term:    1,
			Payload: payload,
		}
		for pb.Next() {
			if _, err := w.Append(rec); err != nil {
				b.Errorf("Append: %v", err)
				return
			}
		}
	})
	if err := w.Flush(); err != nil {
		b.Fatalf("Flush: %v", err)
	}
	b.StopTimer()
}

func BenchmarkWALAppendLZ4CPU(b *testing.B) {
	fs := sim.NewSimFS(sim.NewRand(1))
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithLZ4(true),
		wal.WithWALDelay(time.Hour),
		wal.WithSegmentBytes(64<<10),
	)
	if err != nil {
		b.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	const payloadSize = 1024
	payload := makeBenchStepPayload(payloadSize)
	reclaimAll := func(uint32) uint64 { return ^uint64(0) }

	b.SetBytes(payloadSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i > 0 && i&255 == 0 {
			// Periodically reclaim sealed in-memory segments so SimFS stays bounded.
			b.StopTimer()
			if _, err := w.Reclaim(reclaimAll, 0); err != nil {
				b.Fatalf("Reclaim: %v", err)
			}
			b.StartTimer()
		}
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: uint32(i & 15),
			Term:    1,
			Payload: payload,
		}); err != nil {
			b.Fatalf("Append: %v", err)
		}
		if err := w.Flush(); err != nil {
			b.Fatalf("Flush: %v", err)
		}
	}
	b.StopTimer()
	if b.N > 0 && w.Stats().LZ4Batches == 0 {
		b.Fatalf("expected LZ4 compression to activate, got LZ4Batches=0")
	}
}

func BenchmarkWALReplay(b *testing.B) {
	const (
		numRecords   = 10_000
		payloadSize  = 1024
		setupBatch   = 250
		segmentBytes = 1 << 20
	)

	fs, err := sys.NewOSFileStore(b.TempDir())
	if err != nil {
		b.Fatalf("NewOSFileStore: %v", err)
	}
	w, err := wal.Open(fs,
		wal.WithClock(sys.NewRealClock()),
		wal.WithLZ4(true),
		wal.WithWALDelay(time.Hour),
		wal.WithSegmentBytes(segmentBytes),
	)
	if err != nil {
		b.Fatalf("wal.Open setup: %v", err)
	}

	payload := makeBenchStepPayload(payloadSize)
	batch := make([]wal.Record, 0, setupBatch)
	for i := 0; i < numRecords; i++ {
		batch = append(batch, wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: uint32(i & 15),
			Term:    1,
			Payload: payload,
		})
		if len(batch) == setupBatch {
			if _, err := w.AppendBatch(batch); err != nil {
				_ = w.Close()
				b.Fatalf("AppendBatch setup: %v", err)
			}
			if err := w.Flush(); err != nil {
				_ = w.Close()
				b.Fatalf("Flush setup: %v", err)
			}
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		if _, err := w.AppendBatch(batch); err != nil {
			_ = w.Close()
			b.Fatalf("AppendBatch tail: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		b.Fatalf("Close setup: %v", err)
	}

	b.SetBytes(int64(numRecords * payloadSize))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rw, err := wal.Open(fs,
			wal.WithClock(sys.NewRealClock()),
			wal.WithSegmentBytes(segmentBytes),
		)
		if err != nil {
			b.Fatalf("wal.Open: %v", err)
		}
		replayed := 0
		if err := rw.Replay(1, func(wal.Record) error {
			replayed++
			return nil
		}); err != nil {
			_ = rw.Close()
			b.Fatalf("Replay: %v", err)
		}
		if err := rw.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
		if replayed != numRecords {
			b.Fatalf("replayed %d records, want %d", replayed, numRecords)
		}
	}
	b.StopTimer()
}

func benchmarkWALAppendWorkers(b *testing.B, delay time.Duration, workers int, staged bool) {
	fs, err := sys.NewOSFileStore(b.TempDir())
	if err != nil {
		b.Fatalf("NewOSFileStore: %v", err)
	}
	w, err := wal.Open(fs,
		wal.WithClock(sys.NewRealClock()),
		wal.WithWALDelay(delay),
	)
	if err != nil {
		b.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	const payloadSize = 512
	payload := makeBenchStepPayload(payloadSize)
	var workerSeq atomic.Uint32

	procs := runtime.GOMAXPROCS(0)
	par := (workers + procs - 1) / procs
	if par < 1 {
		par = 1
	}

	b.SetBytes(payloadSize)
	b.ReportAllocs()
	b.SetParallelism(par)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		shardID := workerSeq.Add(1) & 63
		rec := wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: shardID,
			Term:    1,
			Payload: payload,
		}
		if staged {
			for pb.Next() {
				sa, err := w.AppendStaged(rec, false)
				if err != nil {
					b.Errorf("AppendStaged: %v", err)
					return
				}
				if err := w.WaitDurable(sa); err != nil {
					b.Errorf("WaitDurable: %v", err)
					return
				}
			}
			return
		}
		for pb.Next() {
			if _, err := w.Append(rec); err != nil {
				b.Errorf("Append: %v", err)
				return
			}
		}
	})
	if err := w.Flush(); err != nil {
		b.Fatalf("Flush: %v", err)
	}
	b.StopTimer()
}

func BenchmarkWALAppend256WorkersTwal0(b *testing.B) {
	benchmarkWALAppendWorkers(b, 0, 256, false)
}

func BenchmarkWALAppend256WorkersTwal2ms(b *testing.B) {
	benchmarkWALAppendWorkers(b, 2*time.Millisecond, 256, false)
}

func BenchmarkWALAppendStaged256WorkersTwal0(b *testing.B) {
	benchmarkWALAppendWorkers(b, 0, 256, true)
}

func BenchmarkWALAppendStagedSmallNoFlush(b *testing.B) {
	fs := sim.NewSimFS(sim.NewRand(7))
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithWALDelay(time.Hour),
		wal.WithMaxBatchBytes(16<<20),
		wal.WithSegmentBytes(64<<20),
	)
	if err != nil {
		b.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	const payloadSize = 512
	payload := makeBenchStepPayload(payloadSize)
	reclaimAll := func(uint32) uint64 { return ^uint64(0) }

	// Warm up arena & shard map.
	for i := uint32(0); i < 16; i++ {
		if _, err := w.AppendStaged(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: i,
			Term:    1,
			Payload: payload,
		}, false); err != nil {
			b.Fatalf("warmup: %v", err)
		}
	}
	if err := w.Flush(); err != nil {
		b.Fatalf("warmup flush: %v", err)
	}

	b.SetBytes(payloadSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i > 0 && i&1023 == 0 {
			b.StopTimer()
			if err := w.Flush(); err != nil {
				b.Fatalf("Flush: %v", err)
			}
			if _, err := w.Reclaim(reclaimAll, 0); err != nil {
				b.Fatalf("Reclaim: %v", err)
			}
			b.StartTimer()
		}
		if _, err := w.AppendStaged(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: uint32(i & 15),
			Term:    1,
			Payload: payload,
		}, false); err != nil {
			b.Fatalf("AppendStaged: %v", err)
		}
	}
	b.StopTimer()
}

type discardFile struct {
	size int64
}

func (f *discardFile) Pread(p []byte, off int64) (int, error) { return 0, nil }
func (f *discardFile) Pwrite(p []byte, off int64) (int, error) {
	if end := off + int64(len(p)); end > f.size {
		f.size = end
	}
	return len(p), nil
}
func (f *discardFile) Fdatasync() error          { return nil }
func (f *discardFile) Truncate(size int64) error { f.size = size; return nil }
func (f *discardFile) Size() (int64, error)      { return f.size, nil }
func (f *discardFile) Close() error              { return nil }

type discardFileStore struct{}

func (discardFileStore) Open(string) (sys.File, error) { return &discardFile{}, nil }
func (discardFileStore) Remove(string) error           { return nil }
func (discardFileStore) Rename(string, string) error   { return nil }
func (discardFileStore) List() ([]string, error)       { return nil, nil }
func (discardFileStore) SyncDir() error                { return nil }

func benchmarkWALAppendStagedSize(b *testing.B, payloadSize int, batchLen int, flushEvery int) {
	fs := discardFileStore{}
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	segBytes := int64(64 << 20)
	if payloadSize >= 1<<20 {
		segBytes = int64(32 << 20)
	}
	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithWALDelay(time.Hour),
		wal.WithMaxBatchBytes(32<<20),
		wal.WithSegmentBytes(segBytes),
	)
	if err != nil {
		b.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	payload := makeBenchStepPayload(payloadSize)
	reclaimAll := func(uint32) uint64 { return ^uint64(0) }

	// Warm up shard map, pending/recycle slices, and buffer pools.
	warmRecs := make([]wal.Record, batchLen)
	for i := range warmRecs {
		warmRecs[i] = wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: uint32(i & 15),
			Term:    1,
			Payload: payload,
		}
	}
	for round := 0; round < 2; round++ {
		for s := uint32(0); s < 16; s++ {
			if batchLen == 1 {
				if _, err := w.AppendStaged(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: s,
					Term:    1,
					Payload: payload,
				}, false); err != nil {
					b.Fatalf("warmup: %v", err)
				}
			} else {
				for i := range warmRecs {
					warmRecs[i].ShardID = (s + uint32(i)) & 15
				}
				if _, err := w.AppendBatchStaged(warmRecs, false); err != nil {
					b.Fatalf("warmup batch: %v", err)
				}
			}
			if flushEvery == 1 {
				if err := w.Flush(); err != nil {
					b.Fatalf("warmup flush: %v", err)
				}
				if _, err := w.Reclaim(reclaimAll, 0); err != nil {
					b.Fatalf("warmup reclaim: %v", err)
				}
			}
		}
		if err := w.Flush(); err != nil {
			b.Fatalf("warmup flush: %v", err)
		}
		if _, err := w.Reclaim(reclaimAll, 0); err != nil {
			b.Fatalf("warmup reclaim: %v", err)
		}
	}

	recs := make([]wal.Record, batchLen)
	for i := range recs {
		recs[i] = wal.Record{
			Type:    wal.RecSaveStep,
			Term:    1,
			Payload: payload,
		}
	}

	b.SetBytes(int64(payloadSize * batchLen))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i > 0 && i%flushEvery == 0 {
			b.StopTimer()
			if err := w.Flush(); err != nil {
				b.Fatalf("Flush: %v", err)
			}
			if _, err := w.Reclaim(reclaimAll, 0); err != nil {
				b.Fatalf("Reclaim: %v", err)
			}
			b.StartTimer()
		}
		if batchLen == 1 {
			if _, err := w.AppendStaged(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: uint32(i & 15),
				Term:    1,
				Payload: payload,
			}, false); err != nil {
				b.Fatalf("AppendStaged: %v", err)
			}
		} else {
			for j := range recs {
				recs[j].ShardID = uint32((i + j) & 15)
			}
			if _, err := w.AppendBatchStaged(recs, false); err != nil {
				b.Fatalf("AppendBatchStaged: %v", err)
			}
		}
	}
	b.StopTimer()
}

func BenchmarkWALAppendStagedSizes(b *testing.B) {
	b.Run("512B", func(b *testing.B) { benchmarkWALAppendStagedSize(b, 512, 1, 1024) })
	b.Run("64KiB", func(b *testing.B) { benchmarkWALAppendStagedSize(b, 64<<10, 1, 16) })
	b.Run("8MiB", func(b *testing.B) { benchmarkWALAppendStagedSize(b, 8<<20, 1, 1) })
}

func BenchmarkWALAppendBatchStagedSizes(b *testing.B) {
	b.Run("512B", func(b *testing.B) { benchmarkWALAppendStagedSize(b, 512, 2, 512) })
	b.Run("64KiB", func(b *testing.B) { benchmarkWALAppendStagedSize(b, 64<<10, 2, 8) })
	b.Run("8MiB", func(b *testing.B) { benchmarkWALAppendStagedSize(b, 8<<20, 2, 1) })
}

func BenchmarkWALAppendFlushSizes(b *testing.B) {
	cases := []struct {
		name         string
		payloadSize  int
		reclaimEvery int
	}{
		{"512B", 512, 256},
		{"64KiB", 64 << 10, 64},
		{"8MiB", 8 << 20, 4},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			fs := discardFileStore{}
			clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
			segBytes := int64(64 << 20)
			w, err := wal.Open(fs,
				wal.WithClock(clk),
				wal.WithLZ4(true),
				wal.WithWALDelay(0),
				wal.WithSegmentBytes(segBytes),
			)
			if err != nil {
				b.Fatalf("wal.Open: %v", err)
			}
			defer func() { _ = w.Close() }()

			payload := makeBenchStepPayload(tc.payloadSize)
			reclaimAll := func(uint32) uint64 { return ^uint64(0) }

			// Warm up shard map, active segment, and buffer pools.
			for s := uint32(0); s < 16; s++ {
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: s,
					Term:    1,
					Payload: payload,
				}); err != nil {
					b.Fatalf("warmup: %v", err)
				}
			}
			if _, err := w.Reclaim(reclaimAll, 0); err != nil {
				b.Fatalf("warmup reclaim: %v", err)
			}

			b.SetBytes(int64(tc.payloadSize))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if i > 0 && i%tc.reclaimEvery == 0 {
					b.StopTimer()
					if _, err := w.Reclaim(reclaimAll, 0); err != nil {
						b.Fatalf("Reclaim: %v", err)
					}
					b.StartTimer()
				}
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: uint32(i & 15),
					Term:    1,
					Payload: payload,
				}); err != nil {
					b.Fatalf("Append: %v", err)
				}
			}
			b.StopTimer()
		})
	}
}
