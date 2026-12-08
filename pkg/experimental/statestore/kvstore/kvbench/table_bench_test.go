package kvbench

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

type tableWorkloadSpec struct {
	name      string
	cfg       Config
	runs      int
	workers   int
	cacheSize int64
}

func defaultTableWorkloadSpecs() []tableWorkloadSpec {
	return []tableWorkloadSpec{
		{
			name: "Mixed(2KiB/512KiB/8MiB)",
			cfg: Config{
				Seed:            42,
				NumLoops:        1024,
				NumTenants:      64,
				ExtendsPerRun:   4,
				SizeMode:        SizeModeMixed,
				InboxItemBytes:  1 << 10,
				BaseTTL:         10 * time.Minute,
				RecordLatencies: true,
			},
			runs:      2000,
			workers:   8,
			cacheSize: 512 << 20,
		},
		{
			name: "Fixed-512B",
			cfg: Config{
				Seed:            43,
				NumLoops:        1024,
				NumTenants:      64,
				ExtendsPerRun:   4,
				SizeMode:        SizeModeFixed,
				FixedSize:       512,
				InboxItemBytes:  512,
				BaseTTL:         10 * time.Minute,
				RecordLatencies: true,
			},
			runs:      4000,
			workers:   8,
			cacheSize: 256 << 20,
		},
		{
			name: "Fixed-64KiB",
			cfg: Config{
				Seed:            44,
				NumLoops:        512,
				NumTenants:      64,
				ExtendsPerRun:   4,
				SizeMode:        SizeModeFixed,
				FixedSize:       64 << 10,
				InboxItemBytes:  1 << 10,
				BaseTTL:         10 * time.Minute,
				RecordLatencies: true,
			},
			runs:      1000,
			workers:   8,
			cacheSize: 512 << 20,
		},
		{
			name: "Fixed-8MiB",
			cfg: Config{
				Seed:            45,
				NumLoops:        32,
				NumTenants:      16,
				ExtendsPerRun:   4,
				SizeMode:        SizeModeFixed,
				FixedSize:       8 << 20,
				InboxItemBytes:  1 << 10,
				BaseTTL:         10 * time.Minute,
				RecordLatencies: true,
			},
			runs:      64,
			workers:   4,
			cacheSize: 512 << 20,
		},
	}
}

func openBenchTable(tb testing.TB, cacheSize int64, useRealWAL bool, walDelay time.Duration) (*TableRunner, *kvpebble.Engine, *CountingFS) {
	tb.Helper()
	cfs := NewCountingFS(vfs.Default)
	cache := pebble.NewCache(cacheSize)
	eng, err := kvpebble.Open(kvpebble.Options{
		Dir:   tb.TempDir(),
		FS:    cfs,
		Cache: cache,
	})
	if err != nil {
		cache.Unref()
		tb.Fatalf("kvpebble.Open: %v", err)
	}
	opts := TableRunnerOptions{
		Engine:   eng,
		Clock:    sys.NewRealClock(),
		WALDelay: walDelay,
		WALLZ4:   true,
	}
	if useRealWAL {
		opts.WALDir = tb.TempDir()
	}
	tr, err := NewTableRunner(opts)
	if err != nil {
		_ = eng.Close()
		cache.Unref()
		tb.Fatalf("NewTableRunner: %v", err)
	}
	tb.Cleanup(func() {
		if err := tr.Close(); err != nil {
			tb.Errorf("TableRunner.Close: %v", err)
		}
		if err := eng.Close(); err != nil {
			tb.Errorf("Engine.Close: %v", err)
		}
		cache.Unref()
	})
	return tr, eng, cfs
}

// BenchmarkTableLoopLifecycle benchmarks kvengine.Table on kvpebble.Engine
// across Mixed, 512 B, 64 KiB, and 8 MiB loop lifecycle workloads, reporting
// allocs/op, latency quantiles, and write amplification.
//
// Example:
//
//	go test ./pkg/statestore/kvstore/kvbench/ -run '^$' -bench BenchmarkTableLoopLifecycle -benchtime=200x
func BenchmarkTableLoopLifecycle(b *testing.B) {
	specs := defaultTableWorkloadSpecs()
	for _, spec := range specs {
		for _, logMode := range []struct {
			name    string
			realWAL bool
		}{
			{name: "LocalLog", realWAL: false},
			{name: "RealWAL", realWAL: true},
		} {
			b.Run(spec.name+"/"+logMode.name, func(b *testing.B) {
				ctx := context.Background()
				tr, eng, cfs := openBenchTable(b, spec.cacheSize, logMode.realWAL, 0)
				w, err := NewWorkload(spec.cfg)
				if err != nil {
					b.Fatalf("NewWorkload: %v", err)
				}
				if err := w.Seed(ctx, tr); err != nil {
					b.Fatalf("Seed: %v", err)
				}
				if _, err := eng.Flush(); err != nil {
					b.Fatalf("Seed Flush: %v", err)
				}

				cfs.Reset()
				tr.Log().ResetCounters()
				wk := w.NewWorker(0, b.N)

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if err := wk.RunOne(ctx, tr); err != nil {
						b.Fatalf("RunOne #%d: %v", i, err)
					}
				}
				b.StopTimer()
				if _, err := eng.Flush(); err != nil {
					b.Fatalf("Final Flush: %v", err)
				}

				st := wk.Stats()
				vs := cfs.Stats()
				if st.BytesWritten > 0 {
					b.ReportMetric(float64(tr.Log().WALBytes())/float64(st.BytesWritten), "wal-WA")
					b.ReportMetric(float64(vs.WrittenTotal)/float64(st.BytesWritten), "pebble-WA")
				}
				b.ReportMetric(float64(st.Ops[OpGet].Summary().P50.Microseconds()), "get-p50-us")
				b.ReportMetric(float64(st.Ops[OpExtend].Summary().P50.Microseconds()), "ext-p50-us")
				b.ReportMetric(float64(st.Ops[OpSet].Summary().P50.Microseconds()), "set-p50-us")
				b.ReportMetric(float64(st.Ops[OpSet].Summary().P99.Microseconds()), "set-p99-us")
			})
		}
	}
}

type tableMeasureRow struct {
	Workload      string
	LogMode       string
	Workers       int
	Runs          int64
	TotalOps      int64
	Elapsed       time.Duration
	BytesRead     int64
	BytesWritten  int64
	WALBytes      int64
	VFSTotalBytes int64
	VFSSSTBytes   int64
	VFSBlobBytes  int64
	Stats         *Stats
}

func runTableWorkloadMeasurement(t *testing.T, spec tableWorkloadSpec, useRealWAL bool, walDelay time.Duration, workers int) tableMeasureRow {
	t.Helper()
	ctx := context.Background()
	tr, eng, cfs := openBenchTable(t, spec.cacheSize, useRealWAL, walDelay)
	w, err := NewWorkload(spec.cfg)
	if err != nil {
		t.Fatalf("NewWorkload: %v", err)
	}
	if err := w.Seed(ctx, tr); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	if _, err := eng.Flush(); err != nil {
		t.Fatalf("Seed Flush: %v", err)
	}

	cfs.Reset()
	tr.Log().ResetCounters()

	if workers < 1 {
		workers = 1
	}
	if workers > w.LoopCount() {
		workers = w.LoopCount()
	}

	runsPerWorker := spec.runs / workers
	rem := spec.runs % workers
	workerStats := make([]*Stats, workers)

	start := time.Now()
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for wid := 0; wid < workers; wid++ {
		nRuns := runsPerWorker
		if wid < rem {
			nRuns++
		}
		// Partition loops across workers so concurrent runs exercise CAS Set
		// without synthetic contention on identical loop keys.
		lo := (wid * w.LoopCount()) / workers
		hi := ((wid + 1) * w.LoopCount()) / workers
		wg.Add(1)
		go func(id, count, startIdx, endIdx int) {
			defer wg.Done()
			wk := w.NewWorker(uint64(id), count)
			span := endIdx - startIdx
			for i := 0; i < count; i++ {
				loopIdx := startIdx + wk.rng.IntN(span)
				if err := wk.RunOneOnLoop(ctx, tr, loopIdx); err != nil {
					errCh <- err
					return
				}
			}
			workerStats[id] = wk.Stats()
		}(wid, nRuns, lo, hi)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("worker error: %v", err)
	}
	elapsed := time.Since(start)

	if _, err := eng.Flush(); err != nil {
		t.Fatalf("Final Flush: %v", err)
	}

	merged := NewStats(0, spec.cfg.ExtendsPerRun)
	for _, ws := range workerStats {
		merged.Merge(ws)
	}
	vs := cfs.Stats()

	mode := "LocalLog"
	if useRealWAL {
		mode = fmt.Sprintf("RealWAL(T=%s,LZ4)", walDelay)
	}
	return tableMeasureRow{
		Workload:      spec.name,
		LogMode:       mode,
		Workers:       workers,
		Runs:          merged.Runs,
		TotalOps:      merged.TotalOps(),
		Elapsed:       elapsed,
		BytesRead:     merged.BytesRead,
		BytesWritten:  merged.BytesWritten,
		WALBytes:      tr.Log().WALBytes(),
		VFSTotalBytes: vs.WrittenTotal,
		VFSSSTBytes:   vs.WrittenSST,
		VFSBlobBytes:  vs.WrittenBlob,
		Stats:         merged,
	}
}

func fmtLatTriple(s LatencySummary) string {
	return fmt.Sprintf("%s / %s / %s",
		fmtShortDur(s.P50),
		fmtShortDur(s.P99),
		fmtShortDur(s.P999),
	)
}

func fmtShortDur(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return fmt.Sprintf("%.1fµs", float64(d)/float64(time.Microsecond))
	case d < time.Second:
		return fmt.Sprintf("%.2fms", float64(d)/float64(time.Millisecond))
	default:
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
}

// TestMeasureTableWorkload runs the no-cluster kvengine.Table on kvpebble.Engine
// loop lifecycle measurements across Mixed, 512 B, 64 KiB, and 8 MiB workloads
// under both LocalLog and RealWAL (group commit T_wal=2ms, LZ4).
//
// Run explicitly:
//
//	go test -v -timeout 10m -run TestMeasureTableWorkload ./pkg/statestore/kvstore/kvbench/
func TestMeasureTableWorkload(t *testing.T) {
	requireExplicitRun(t, "TestMeasureTableWorkload")

	specs := defaultTableWorkloadSpecs()
	var rows []tableMeasureRow
	for _, spec := range specs {
		rows = append(rows, runTableWorkloadMeasurement(t, spec, false, 0, 1))
		rows = append(rows, runTableWorkloadMeasurement(t, spec, true, 2*time.Millisecond, spec.workers))
	}

	var sb strings.Builder
	sb.WriteString("\n### No-Cluster kvstore.Table on kvpebble.Engine — Throughput & Write Amp\n")
	sb.WriteString("| Workload | Log Mode | Workers | Runs | Runs/s | Ops/s | Logical Wr (MiB/s) | WAL Bytes (WA) | Pebble VFS (SST / Blob) | Pebble WA |\n")
	sb.WriteString("|---|---|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, r := range rows {
		sec := r.Elapsed.Seconds()
		runsPerSec := float64(r.Runs) / sec
		opsPerSec := float64(r.TotalOps) / sec
		wrMiBs := (float64(r.BytesWritten) / (1024.0 * 1024.0)) / sec
		walWA := float64(r.WALBytes) / float64(r.BytesWritten)
		pebWA := float64(r.VFSTotalBytes) / float64(r.BytesWritten)
		fmt.Fprintf(&sb,
			"| %s | %s | %d | %d | %.0f | %.0f | %.1f | %s (%.2fx) | %s (%s / %s) | %.2fx |\n",
			r.Workload, r.LogMode, r.Workers, r.Runs,
			runsPerSec, opsPerSec, wrMiBs,
			fmtMiB(r.WALBytes), walWA,
			fmtMiB(r.VFSTotalBytes), fmtMiB(r.VFSSSTBytes), fmtMiB(r.VFSBlobBytes),
			pebWA,
		)
	}

	sb.WriteString("\n### No-Cluster kvstore.Table on kvpebble.Engine — Per-Op Latency (p50 / p99 / p99.9)\n")
	sb.WriteString("| Workload | Log Mode | Get | Extend | Set | Push | Stat | Remove |\n")
	sb.WriteString("|---|---|---|---|---|---|---|---|\n")
	for _, r := range rows {
		fmt.Fprintf(&sb,
			"| %s | %s | %s | %s | %s | %s | %s | %s |\n",
			r.Workload, r.LogMode,
			fmtLatTriple(r.Stats.Ops[OpGet].Summary()),
			fmtLatTriple(r.Stats.Ops[OpExtend].Summary()),
			fmtLatTriple(r.Stats.Ops[OpSet].Summary()),
			fmtLatTriple(r.Stats.Ops[OpPush].Summary()),
			fmtLatTriple(r.Stats.Ops[OpStat].Summary()),
			fmtLatTriple(r.Stats.Ops[OpRemove].Summary()),
		)
	}
	t.Log(sb.String())
}
