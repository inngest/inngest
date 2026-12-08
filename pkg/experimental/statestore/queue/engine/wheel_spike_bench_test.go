package engine

import (
	"context"
	"fmt"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// BenchmarkCollectExpiredParks_100kNoneDue measures idle 50ms-tick overhead when
// 100,000 pointers are parked and none have expired yet.
func BenchmarkCollectExpiredParks_100kNoneDue(b *testing.B) {
	w := newL0Wheel(DefaultL0SlotMaxBytes, DefaultMaxParkTTLMS)
	const nowMS int64 = 1_700_000_000_000
	for i := uint64(1); i <= 100_000; i++ {
		w.SetParked(perfTestPointer(i), nowMS+1_000+int64(i%4_000))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		exp := w.CollectExpiredParks(nowMS)
		if len(exp) != 0 {
			b.Fatalf("expected 0 expired, got %d", len(exp))
		}
	}
}

// BenchmarkCollectExpiredParks_100kFewDue measures tick overhead when 100,000
// pointers are parked and only 64 have expired.
func BenchmarkCollectExpiredParks_100kFewDue(b *testing.B) {
	w := newL0Wheel(DefaultL0SlotMaxBytes, DefaultMaxParkTTLMS)
	const nowMS int64 = 1_700_000_000_000
	for i := uint64(1); i <= 100_000; i++ {
		wake := nowMS + 1_000 + int64(i%4_000)
		if i <= 64 {
			wake = nowMS - int64(i)
		}
		w.SetParked(perfTestPointer(i), wake)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		exp := w.CollectExpiredParks(nowMS)
		if len(exp) != 64 {
			b.Fatalf("expected 64 expired, got %d", len(exp))
		}
	}
}

// BenchmarkParkedByGroupScope_100k measures WakeGroup's lookup of parked
// pointers for one L4 scope when 100,000 pointers are parked across scopes.
func BenchmarkParkedByGroupScope_100k(b *testing.B) {
	w := newL0Wheel(DefaultL0SlotMaxBytes, DefaultMaxParkTTLMS)
	const nowMS int64 = 1_700_000_000_000
	for i := uint64(1); i <= 100_000; i++ {
		w.SetParked(perfTestPointer(i), nowMS+2_000)
	}
	targetScope := perfTestPointer(42).Scope.L4

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got := w.ParkedByGroupScope(targetScope)
		if len(got) != 1 {
			b.Fatalf("expected 1 parked in scope, got %d", len(got))
		}
	}
}

// BenchmarkCollectDueL0_100kFarFutureNoneDue measures idle 50ms-tick overhead
// of CollectDueL0 when 100,000 far-future items sit in l0Wheel with 0 due.
func BenchmarkCollectDueL0_100kFarFutureNoneDue(b *testing.B) {
	w := newL0Wheel(DefaultL0SlotMaxBytes, DefaultMaxParkTTLMS)
	const nowMS int64 = 1_700_000_000_000
	for i := uint64(1); i <= 100_000; i++ {
		ptr := perfTestPointer(1 + (i % 1024))
		var id queue.ItemKey
		id[0] = byte(i)
		id[1] = byte(i >> 8)
		id[2] = byte(i >> 16)
		id[3] = byte(i >> 24)
		w.Add(ptr, hotEntry{
			AtMS:       nowMS + 120_000 + int64(i%600_000),
			ItemIDHash: id,
			EncodedLen: 64,
		}, true)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		due := w.CollectDueL0(nowMS + L0ImmediateHorizonMS)
		if len(due) != 0 {
			b.Fatalf("expected 0 due, got %d", len(due))
		}
	}
}

// BenchmarkPromoteDue_L0_Burst20k measures single-call PromoteDue latency when
// 20,000 L0 timers across 1,000 pointers all become due at once.
func BenchmarkPromoteDue_L0_Burst20k(b *testing.B) {
	const burstN = 20_000
	ctx := context.Background()

	b.ReportAllocs()
	var totalPromoted int64
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:  0,
			Log:     log,
			Clock:   clk,
			MaxKHot: 2048,
		})
		if err != nil {
			b.Fatalf("NewTable: %v", err)
		}
		log.BindTable(tbl)

		baseMS := clk.NowMS()
		for j := 0; j < burstN; j++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: perfTestPointer(uint64(1 + (j % 1000))),
				GroupID: perfBenchULID(uint64(baseMS), uint64(j+1)),
				ItemID:  []byte(fmt.Sprintf("burst-%d", j)),
				AtMS:    baseMS + 15_000 + int64(j%10_000),
				Payload: []byte("p"),
			}); err != nil {
				b.Fatalf("Enqueue: %v", err)
			}
		}
		clk.Advance(30 * time.Second)
		nowMS := clk.NowMS()

		b.StartTimer()
		n, err := tbl.PromoteDue(ctx, nowMS)
		b.StopTimer()
		if err != nil {
			b.Fatalf("PromoteDue: %v", err)
		}
		totalPromoted += int64(n)
		_ = tbl.Close()
	}
	b.ReportMetric(float64(totalPromoted)/float64(b.N), "promoted/op")
}

// slowReadFS wraps a sys.FileStore to inject a deterministic per-Pread delay,
// simulating NVMe/EBS disk read latency during cold wheel promotion.
type slowReadFS struct {
	sys.FileStore
	readDelay time.Duration
}

func (s *slowReadFS) Open(name string) (sys.File, error) {
	f, err := s.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &slowReadFile{File: f, readDelay: s.readDelay}, nil
}

type slowReadFile struct {
	sys.File
	readDelay time.Duration
}

func (f *slowReadFile) Pread(p []byte, off int64) (int, error) {
	if f.readDelay > 0 {
		time.Sleep(f.readDelay)
	}
	return f.File.Pread(p, off)
}

// BenchmarkForegroundEnqueueDuringColdWheelPromote measures foreground Enqueue
// tail latency (p50/p99/max) while PromoteDue is concurrently promoting cold
// wheel segments from disk (2ms simulated ReadAt latency per segment).
func BenchmarkForegroundEnqueueDuringColdWheelPromote(b *testing.B) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	rawFS := sim.NewSimFS(sim.NewRand(4242))
	rawFS.SetRequireAlignedIO(coldqueue.PageSize)
	sfs := &slowReadFS{FileStore: rawFS, readDelay: 2 * time.Millisecond}

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                  sfs,
		Clock:               clk,
		SyncIO:              true,
		StormThresholdBytes: 1 << 20,
	})
	if err != nil {
		b.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:  0,
		Log:     log,
		Clock:   clk,
		Cold:    cold,
		MaxKHot: 2048,
	})
	if err != nil {
		b.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	// Seed 4,000 far-future items across 40 distinct L1 minutes, spill to cold,
	// and flush so reading them back requires disk ReadAt.
	baseMS := clk.NowMS()
	payload := make([]byte, 512)
	const seedN = 4000
	for j := 0; j < seedN; j++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: perfTestPointer(uint64(100 + (j % 50))),
			GroupID: perfBenchULID(uint64(baseMS), uint64(j+1)),
			ItemID:  []byte(fmt.Sprintf("cold-w-%d", j)),
			AtMS:    baseMS + 120_000 + int64(j%40)*60_000,
			Payload: payload,
		}); err != nil {
			b.Fatalf("seed Enqueue: %v", err)
		}
	}
	if _, _, err := tbl.SpillAndCheckpoint(ctx, 0); err != nil {
		b.Fatalf("SpillAndCheckpoint: %v", err)
	}

	// Advance clock so all 40 L1 buckets are due on disk.
	clk.Advance(60 * time.Minute)
	dueNowMS := clk.NowMS()

	fgPtr := perfTestPointer(999_999)
	var stopPromote atomic.Bool
	var promoteCount atomic.Int64
	doneCh := make(chan struct{})

	// Background loop continuously promoting due cold wheel items (and
	// re-seeding nothing so it runs during the measured Enqueue loop).
	// To ensure PromoteDue stays active throughout b.N, run one PromoteDue
	// goroutine per iteration chunk.
	go func() {
		defer close(doneCh)
		for !stopPromote.Load() {
			n, _ := tbl.PromoteDue(ctx, dueNowMS)
			if n > 0 {
				promoteCount.Add(int64(n))
			} else {
				// Re-seed another batch of cold wheel items if drained so
				// contention stays active for the whole benchmark run.
				bNow := clk.NowMS()
				seq := promoteCount.Add(1)
				for j := 0; j < 256; j++ {
					_, _ = tbl.Enqueue(ctx, queue.EnqueueReq{
						Pointer: perfTestPointer(uint64(200 + (j % 16))),
						GroupID: perfBenchULID(uint64(bNow), uint64(seq*1000+int64(j))),
						ItemID:  []byte(fmt.Sprintf("reseed-%d-%d", seq, j)),
						AtMS:    bNow + 120_000 + int64(j%8)*60_000,
						Payload: payload,
					})
				}
				_, _, _ = tbl.SpillAndCheckpoint(ctx, 0)
				clk.Advance(15 * time.Minute)
				dueNowMS = clk.NowMS()
			}
		}
	}()

	// Give the promoter a brief moment to enter disk I/O.
	time.Sleep(1 * time.Millisecond)

	samples := make([]time.Duration, 0, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		t0 := time.Now()
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: fgPtr,
			GroupID: perfBenchULID(uint64(dueNowMS), uint64(10_000_000+i)),
			ItemID:  []byte(fmt.Sprintf("fg-%d", i)),
			AtMS:    dueNowMS,
			Payload: []byte("fg"),
		})
		dt := time.Since(t0)
		if err != nil {
			b.Fatalf("fg Enqueue: %v", err)
		}
		samples = append(samples, dt)
	}
	b.StopTimer()
	stopPromote.Store(true)
	<-doneCh

	if len(samples) > 0 {
		sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
		p50 := samples[len(samples)*50/100]
		p99 := samples[len(samples)*99/100]
		pMax := samples[len(samples)-1]
		b.ReportMetric(float64(p50.Microseconds()), "p50_us")
		b.ReportMetric(float64(p99.Microseconds()), "p99_us")
		b.ReportMetric(float64(pMax.Microseconds()), "max_us")
	}
}
