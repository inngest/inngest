package engine

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

func benchDirKey(b *testing.B, tenantByte byte, ns, dir, name string) kvstore.Key {
	b.Helper()
	k, err := kvstore.NewDirKey(testTenant(tenantByte), kvstore.KindValue, ns, dir, name)
	if err != nil {
		b.Fatalf("NewDirKey: %v", err)
	}
	return k
}

// BenchmarkTableRangeEngineOnly measures Table.Range on the engine-only fast
// path (no overlay entries in bounds) across forward/reverse and keysOnly/values.
func BenchmarkTableRangeEngineOnly(b *testing.B) {
	ctx := context.Background()
	clk := newFakeClock(1_700_000_000_000)
	eng := NewMemEngine()
	log := &nopLog{}
	tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		b.Fatalf("NewTable: %v", err)
	}

	val := bytes.Repeat([]byte("v"), 512)
	for i := range 256 {
		k := benchDirKey(b, 1, "ns", "dir", fmt.Sprintf("k%04d", i))
		if _, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: val, TTL: time.Hour}); err != nil {
			b.Fatalf("Set: %v", err)
		}
	}
	if err := tbl.Commit(log.next); err != nil {
		b.Fatalf("Commit: %v", err)
	}

	tenant := testTenant(1)
	for _, tc := range []struct {
		name     string
		keysOnly bool
		reverse  bool
		limit    int
	}{
		{"KeysOnly/Forward/50", true, false, 50},
		{"KeysOnly/Reverse/50", true, true, 50},
		{"Values512B/Forward/50", false, false, 50},
		{"Values512B/Reverse/50", false, true, 50},
	} {
		b.Run(tc.name, func(b *testing.B) {
			req := kvstore.RangeReq{
				Tenant:    tenant,
				Kind:      kvstore.KindValue,
				Namespace: "ns",
				Directory: "dir",
				Limit:     tc.limit,
				KeysOnly:  tc.keysOnly,
				Reverse:   tc.reverse,
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				resp, err := tbl.Range(ctx, req)
				if err != nil || len(resp.Entries) != tc.limit {
					b.Fatalf("Range: len=%d err=%v", len(resp.Entries), err)
				}
			}
		})
	}
}

// BenchmarkTableRangeWithOverlay measures Table.Range when 128 keys with 64 KiB
// values reside in the overlay and Limit=10, exercising ref-pinned off-lock
// cloning (only emitted entries clone their 64 KiB payloads).
func BenchmarkTableRangeWithOverlay(b *testing.B) {
	ctx := context.Background()
	clk := newFakeClock(1_700_000_000_000)
	eng := NewMemEngine()
	log := &nopLog{}
	tbl, err := NewTable(TableOptions{
		Engine:       eng,
		Log:          log,
		Clock:        clk,
		OverlayBytes: 64 << 20,
	})
	if err != nil {
		b.Fatalf("NewTable: %v", err)
	}

	val := bytes.Repeat([]byte("x"), 64<<10)
	for i := range 128 {
		k := benchDirKey(b, 1, "ns", "ovdir", fmt.Sprintf("k%04d", i))
		if _, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: val, TTL: time.Hour}); err != nil {
			b.Fatalf("Set: %v", err)
		}
	}
	tbl.AdvanceCommit(log.next)

	tenant := testTenant(1)
	for _, tc := range []struct {
		name     string
		keysOnly bool
		limit    int
	}{
		{"KeysOnly/Limit10", true, 10},
		{"Values64KiB/Limit10", false, 10},
	} {
		b.Run(tc.name, func(b *testing.B) {
			req := kvstore.RangeReq{
				Tenant:    tenant,
				Kind:      kvstore.KindValue,
				Namespace: "ns",
				Directory: "ovdir",
				Limit:     tc.limit,
				KeysOnly:  tc.keysOnly,
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				resp, err := tbl.Range(ctx, req)
				if err != nil || len(resp.Entries) != tc.limit {
					b.Fatalf("Range: len=%d err=%v", len(resp.Entries), err)
				}
			}
		})
	}
}

// benchBlockingLog is a minimal bounded-memory blocking Log for concurrency
// benchmarks (unlike fakeLog, it does not retain staged payloads in memory).
type benchBlockingLog struct {
	mu        sync.Mutex
	next      uint64
	committed uint64
	cond      *sync.Cond
}

func newBenchBlockingLog() *benchBlockingLog {
	l := &benchBlockingLog{}
	l.cond = sync.NewCond(&l.mu)
	return l
}

func (l *benchBlockingLog) Stage([]byte) (Staged, error) {
	l.mu.Lock()
	l.next++
	lsn := l.next
	l.mu.Unlock()
	return Staged{LSN: lsn}, nil
}

func (l *benchBlockingLog) Finish(ctx context.Context, s Staged) error {
	return l.WaitCommitted(ctx, s.LSN)
}

func (l *benchBlockingLog) WaitCommitted(ctx context.Context, lsn uint64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.committed >= lsn {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if ctx.Done() != nil {
		stop := context.AfterFunc(ctx, func() {
			l.mu.Lock()
			l.cond.Broadcast()
			l.mu.Unlock()
		})
		defer stop()
	}
	for l.committed < lsn {
		if err := ctx.Err(); err != nil {
			return err
		}
		l.cond.Wait()
	}
	return nil
}

func (l *benchBlockingLog) last() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.next
}

func (l *benchBlockingLog) committedLSN() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.committed
}

func (l *benchBlockingLog) commitTo(lsn uint64) {
	l.mu.Lock()
	if lsn > l.committed {
		l.committed = lsn
		l.cond.Broadcast()
	}
	l.mu.Unlock()
}

// BenchmarkTableRangeConcurrentWriteAndScan measures parallel Range scans
// alongside a concurrent writer + Apply loop on the same directory, covering
// both disjoint-prefix and overlapping-prefix contention.
func BenchmarkTableRangeConcurrentWriteAndScan(b *testing.B) {
	for _, tc := range []struct {
		name        string
		writePrefix string
	}{
		{"DisjointPrefix", "z:"},
		{"OverlappingPrefix", "a:"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := context.Background()
			clk := newFakeClock(1_700_000_000_000)
			eng := NewMemEngine()
			log := newBenchBlockingLog()
			tbl, err := NewTable(TableOptions{
				Engine:          eng,
				Log:             log,
				Clock:           clk,
				ApplyBatchBytes: 64 << 10,
			})
			if err != nil {
				b.Fatalf("NewTable: %v", err)
			}

			// Background commit+apply loop.
			var stop atomic.Bool
			var bgWG sync.WaitGroup
			bgWG.Add(1)
			go func() {
				defer bgWG.Done()
				for !stop.Load() {
					if lsn := log.last(); lsn > log.committedLSN() {
						log.commitTo(lsn)
						_ = tbl.Commit(lsn)
					} else {
						time.Sleep(50 * time.Microsecond)
					}
				}
			}()
			b.Cleanup(func() {
				stop.Store(true)
				bgWG.Wait()
			})

			val := bytes.Repeat([]byte("p"), 512)
			for i := range 64 {
				k := benchDirKey(b, 1, "ns", "cdir", fmt.Sprintf("a:%04d", i))
				if _, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: val, TTL: time.Hour}); err != nil {
					b.Fatalf("seed Set: %v", err)
				}
			}

			// Pre-build writer keys so the background goroutine never calls
			// b.Fatalf or allocates key strings on the hot loop.
			writeKeys := make([]kvstore.Key, 32)
			for i := range writeKeys {
				writeKeys[i] = benchDirKey(b, 1, "ns", "cdir", fmt.Sprintf("%s%04d", tc.writePrefix, i))
			}

			// Concurrent writer hammering the same directory on writePrefix.
			var stopWriter atomic.Bool
			var writerWG sync.WaitGroup
			writerWG.Add(1)
			go func() {
				defer writerWG.Done()
				for i := 0; !stopWriter.Load(); i++ {
					_, _ = tbl.Set(ctx, kvstore.SetReq{Key: writeKeys[i%len(writeKeys)], Value: val, TTL: time.Hour})
				}
			}()
			b.Cleanup(func() {
				stopWriter.Store(true)
				writerWG.Wait()
			})

			req := kvstore.RangeReq{
				Tenant:    testTenant(1),
				Kind:      kvstore.KindValue,
				Namespace: "ns",
				Directory: "cdir",
				Prefix:    "a:",
				Limit:     32,
			}

			beforeRetries := tbl.rangeSnapRetries.Load()
			// Omit b.ReportAllocs here because runtime.MemStats is process-wide
			// and would attribute background writer/Apply allocations to Range.
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					resp, err := tbl.Range(ctx, req)
					if err != nil {
						b.Errorf("Range: %v", err)
						return
					}
					if len(resp.Entries) == 0 {
						b.Errorf("Range returned 0 entries")
						return
					}
				}
			})
			b.StopTimer()
			retries := tbl.rangeSnapRetries.Load() - beforeRetries
			b.ReportMetric(float64(retries)/float64(max(b.N, 1)), "snap-retries/op")
		})
	}
}

// BenchmarkRangePending keeps all versions in the overlay so the scan
// cost excludes writes to the engine.
func BenchmarkRangePending(b *testing.B) {
	for _, mode := range []string{"live", "reverse", "deleted", "deleted128", "expired", "superseded"} {
		b.Run(mode, func(b *testing.B) {
			ctx := context.Background()
			clk := newFakeClock(1_700_000_000_000)
			log := &nopLog{}
			tbl, err := NewTable(TableOptions{Engine: NewMemEngine(), Log: log, Clock: clk, OverlayBytes: 256 << 20})
			if err != nil {
				b.Fatal(err)
			}
			req := kvstore.RangeReq{Tenant: testTenant(1), Kind: kvstore.KindValue, Namespace: "ns", Directory: "dir", Limit: 10, KeysOnly: true}
			if mode == "reverse" {
				req.Reverse = true
				req.After = "k16000"
			}
			width := 6
			if mode == "deleted128" {
				req.Limit = 1
				width = kvstore.MaxNameLen
			}
			for i := range 32768 {
				k := benchDirKey(b, 1, "ns", "dir", fmt.Sprintf("k%0*d", width-1, i))
				set := kvstore.SetReq{Key: k, Value: []byte("v"), TTL: time.Second}
				if _, err := tbl.Set(ctx, set); err != nil {
					b.Fatal(err)
				}
				switch mode {
				case "deleted", "deleted128":
					if err := tbl.Delete(ctx, kvstore.DeleteReq{Key: k}); err != nil {
						b.Fatal(err)
					}
				case "superseded":
					if _, err := tbl.Set(ctx, set); err != nil {
						b.Fatal(err)
					}
				}
			}
			tbl.AdvanceCommit(log.next)
			want := req.Limit
			if mode == "expired" {
				clk.advance(time.Minute)
			}
			if mode == "deleted" || mode == "deleted128" || mode == "expired" {
				want = 0
			}
			b.ReportAllocs()
			for b.Loop() {
				resp, err := tbl.Range(ctx, req)
				if err != nil || len(resp.Entries) != want || !resp.HasMore {
					b.Fatalf("Range len=%d more=%t err=%v", len(resp.Entries), resp.HasMore, err)
				}
			}
		})
	}
}

// BenchmarkRangePendingMaintenance measures the cost to link and unlink
// one directory.  records are reused so WAL and engine I/O stay out of
// the measurement.
func BenchmarkRangePendingMaintenance(b *testing.B) {
	for _, size := range []int{32, 32768} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			records := make([]rec, size)
			for i := range records {
				records[i].key = benchDirKey(b, 1, "ns", "dir", fmt.Sprintf("k%05d", i))
				records[i].lsn = uint64(i + 1)
			}
			st := stripe{recs: make(map[uint64]*rec, size)}
			b.ReportAllocs()
			for b.Loop() {
				for i := range records {
					st.linkLocked(&records[i])
				}
				for i := range records {
					st.unlinkHeadLocked(&records[i])
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/(float64(size)*float64(b.N)), "ns/pair")
		})
	}
}
