package kvbench

import (
	"bytes"
	"context"
	"flag"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/golang/snappy"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// requireExplicitRun skips heavy empirical measurement tests during default
// `go test ./...` runs while allowing targeted execution with `-run <name>`.
func requireExplicitRun(t *testing.T, name string) {
	t.Helper()
	f := flag.Lookup("test.run")
	if f == nil || !strings.Contains(f.Value.String(), name) {
		t.Skipf("empirical measurement test; run with -run %s", name)
	}
}

func TestWorkloadDeterminism(t *testing.T) {
	cfg := Config{
		Seed:            12345,
		NumLoops:        64,
		NumTenants:      8,
		ExtendsPerRun:   3,
		SizeMode:        SizeModeMixed,
		InboxItemBytes:  512,
		BaseTTL:         5 * time.Minute,
		RecordLatencies: true,
	}
	w1, err := NewWorkload(cfg)
	if err != nil {
		t.Fatalf("NewWorkload 1: %v", err)
	}
	w2, err := NewWorkload(cfg)
	if err != nil {
		t.Fatalf("NewWorkload 2: %v", err)
	}
	for i := 0; i < w1.LoopCount(); i++ {
		sk1, ik1, sz1 := w1.LoopKeys(i)
		sk2, ik2, sz2 := w2.LoopKeys(i)
		if sk1 != sk2 || ik1 != ik2 || sz1 != sz2 {
			t.Fatalf("loop %d mismatch: (%v,%v,%d) vs (%v,%v,%d)", i, sk1, ik1, sz1, sk2, ik2, sz2)
		}
		v1 := w1.Pool().Slice(sz1, uint64(i+1))
		v2 := w2.Pool().Slice(sz2, uint64(i+1))
		if !bytes.Equal(v1, v2) {
			t.Fatalf("loop %d payload mismatch for same seed", i)
		}
	}

	cfgDiff := cfg
	cfgDiff.Seed = 99999
	w3, err := NewWorkload(cfgDiff)
	if err != nil {
		t.Fatalf("NewWorkload 3: %v", err)
	}
	if bytes.Equal(w1.Pool().Slice(2<<10, 1), w3.Pool().Slice(2<<10, 1)) {
		t.Fatalf("different seeds produced identical 2 KiB payloads")
	}
}

func TestMixedSizeDistribution(t *testing.T) {
	cfg := Config{
		Seed:     777,
		NumLoops: 20000,
		SizeMode: SizeModeMixed,
	}
	w, err := NewWorkload(cfg)
	if err != nil {
		t.Fatalf("NewWorkload: %v", err)
	}
	sizes := make([]int, w.LoopCount())
	for i := 0; i < w.LoopCount(); i++ {
		_, _, sizes[i] = w.LoopKeys(i)
	}
	// Verify quantiles using LatencyRecorder helper (storing byte sizes as durations).
	rec := NewLatencyRecorder(len(sizes))
	for _, sz := range sizes {
		rec.Record(time.Duration(sz))
	}
	sum := rec.Summary()
	if got := int(sum.P50); got != 2<<10 {
		t.Fatalf("mixed p50 = %d, want %d (2 KiB)", got, 2<<10)
	}
	if got := int(sum.P99); got != 512<<10 {
		t.Fatalf("mixed p99 = %d, want %d (512 KiB)", got, 512<<10)
	}
	if got := int(sum.Max); got != 8<<20 {
		t.Fatalf("mixed max = %d, want %d (8 MiB)", got, 8<<20)
	}
}

func TestFixedSizeModes(t *testing.T) {
	for _, want := range []int{512, 64 << 10, 8 << 20} {
		w, err := NewWorkload(Config{
			Seed:      11,
			NumLoops:  8,
			SizeMode:  SizeModeFixed,
			FixedSize: want,
		})
		if err != nil {
			t.Fatalf("fixed %d: %v", want, err)
		}
		for i := 0; i < w.LoopCount(); i++ {
			_, _, got := w.LoopKeys(i)
			if got != want {
				t.Fatalf("loop %d size = %d, want %d", i, got, want)
			}
			sl := w.Pool().Slice(got, uint64(i))
			if len(sl) != want {
				t.Fatalf("slice len = %d, want %d", len(sl), want)
			}
		}
	}
}

func TestPayloadSnappyCompressibility(t *testing.T) {
	pool := NewPayloadPool(42)
	for _, sz := range []int{2 << 10, 64 << 10, 512 << 10} {
		raw := pool.Slice(sz, 7)
		compressed := snappy.Encode(nil, raw)
		ratio := float64(len(raw)) / float64(len(compressed))
		t.Logf("size=%d raw=%d snappy=%d ratio=%.3fx", sz, len(raw), len(compressed), ratio)
		if ratio < 1.15 || ratio > 1.65 {
			t.Fatalf("size %d Snappy ratio %.3fx outside semi-compressible range [1.15, 1.65]", sz, ratio)
		}
	}
}

func TestPayloadSliceZeroAlloc(t *testing.T) {
	pool := NewPayloadPool(42)
	_ = pool.Slice(2<<10, 0)
	allocs := testing.AllocsPerRun(100, func() {
		s := pool.Slice(2<<10, 5)
		if len(s) != 2<<10 {
			t.Fatalf("unexpected len %d", len(s))
		}
	})
	if allocs != 0 {
		t.Fatalf("PayloadPool.Slice allocated %.2f times/op, want 0", allocs)
	}
}

func TestWorkloadEndToEndMemEngine(t *testing.T) {
	ctx := context.Background()
	eng := kvengine.NewMemEngine()
	tr, err := NewTableRunner(TableRunnerOptions{
		Engine: eng,
		Clock:  sys.NewRealClock(),
	})
	if err != nil {
		t.Fatalf("NewTableRunner: %v", err)
	}
	defer func() { _ = tr.Close() }()

	w, err := NewWorkload(Config{
		Seed:            99,
		NumLoops:        16,
		NumTenants:      4,
		ExtendsPerRun:   4,
		SizeMode:        SizeModeFixed,
		FixedSize:       2 << 10,
		InboxItemBytes:  512,
		BaseTTL:         10 * time.Minute,
		RecordLatencies: true,
	})
	if err != nil {
		t.Fatalf("NewWorkload: %v", err)
	}
	if err := w.Seed(ctx, tr); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	tr.Log().ResetCounters()

	const runs = 32
	wk := w.NewWorker(0, runs)
	for i := 0; i < runs; i++ {
		if err := wk.RunOne(ctx, tr); err != nil {
			t.Fatalf("RunOne #%d: %v", i, err)
		}
	}

	st := wk.Stats()
	if st.Runs != runs {
		t.Fatalf("Runs = %d, want %d", st.Runs, runs)
	}
	if st.Conflicts != 0 {
		t.Fatalf("Conflicts = %d, want 0", st.Conflicts)
	}
	// Each run stages: 4 Extends + 1 Set + 1 Push + 1 Remove = 7 WAL records.
	wantStaged := int64(runs * 7)
	if got := tr.Log().StagedCount(); got != wantStaged {
		t.Fatalf("StagedCount = %d, want %d (check Extend did not short-circuit)", got, wantStaged)
	}
	if st.BytesRead != int64(runs*(2<<10)) {
		t.Fatalf("BytesRead = %d, want %d", st.BytesRead, runs*(2<<10))
	}
	if st.BytesWritten != int64(runs*((2<<10)+512)) {
		t.Fatalf("BytesWritten = %d, want %d", st.BytesWritten, runs*((2<<10)+512))
	}
	for _, op := range []OpKind{OpGet, OpExtend, OpSet, OpPush, OpStat, OpRemove} {
		sum := st.Ops[op].Summary()
		if sum.Count == 0 {
			t.Fatalf("op %s recorded 0 samples", op)
		}
		if sum.P50 > sum.P99 || sum.P99 > sum.P999 {
			t.Fatalf("op %s non-monotonic percentiles: p50=%v p99=%v p999=%v", op, sum.P50, sum.P99, sum.P999)
		}
	}

	// Verify all inboxes were drained cleanly.
	for i := 0; i < w.LoopCount(); i++ {
		_, ik, _ := w.LoopKeys(i)
		ls, err := tr.Stat(ctx, ik)
		if err != nil {
			t.Fatalf("Stat inbox %d: %v", i, err)
		}
		if ls.Count != 0 {
			t.Fatalf("inbox %d has %d items remaining, want 0", i, ls.Count)
		}
	}
}

func TestWorkloadEndToEndPebbleAndWAL(t *testing.T) {
	ctx := context.Background()
	cfs := NewCountingFS(vfs.Default)
	cache := pebble.NewCache(32 << 20)
	defer cache.Unref()

	eng, err := kvpebble.Open(kvpebble.Options{
		Dir:           t.TempDir(),
		FS:            cfs,
		Cache:         cache,
		MemTableBytes: 8 << 20,
	})
	if err != nil {
		t.Fatalf("kvpebble.Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tr, err := NewTableRunner(TableRunnerOptions{
		Engine:   eng,
		Clock:    sys.NewRealClock(),
		WALDir:   t.TempDir(),
		WALDelay: 0,
		WALLZ4:   true,
	})
	if err != nil {
		t.Fatalf("NewTableRunner: %v", err)
	}
	defer func() { _ = tr.Close() }()

	w, err := NewWorkload(Config{
		Seed:            7,
		NumLoops:        8,
		ExtendsPerRun:   2,
		SizeMode:        SizeModeFixed,
		FixedSize:       32 << 10, // above 16 KiB ValSep threshold
		InboxItemBytes:  512,
		BaseTTL:         10 * time.Minute,
		RecordLatencies: true,
	})
	if err != nil {
		t.Fatalf("NewWorkload: %v", err)
	}
	if err := w.Seed(ctx, tr); err != nil {
		t.Fatalf("Seed: %v", err)
	}

	wk := w.NewWorker(0, 8)
	for i := 0; i < 8; i++ {
		if err := wk.RunOneOnLoop(ctx, tr, i); err != nil {
			t.Fatalf("RunOneOnLoop %d: %v", i, err)
		}
	}
	if _, err := eng.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	vs := cfs.Stats()
	if vs.WrittenSST == 0 || vs.WrittenBlob == 0 {
		t.Fatalf("expected non-zero SST and blob writes after flushing 32 KiB values, got %+v", vs)
	}
	if tr.Log().WALBytes() == 0 {
		t.Fatalf("expected non-zero WAL bytes")
	}
}

func TestLatencyRecorderPercentilesNearestRank(t *testing.T) {
	cases := []struct {
		name     string
		n        int
		wantP50  time.Duration
		wantP99  time.Duration
		wantP999 time.Duration
	}{
		{
			name:     "n=1",
			n:        1,
			wantP50:  1,
			wantP99:  1,
			wantP999: 1,
		},
		{
			name:     "n=2_does_not_drop_outlier",
			n:        2,
			wantP50:  1,
			wantP99:  2,
			wantP999: 2,
		},
		{
			name:     "n=100_p999_is_max",
			n:        100,
			wantP50:  50,
			wantP99:  99,
			wantP999: 100,
		},
		{
			name:     "n=500_p999_is_max",
			n:        500,
			wantP50:  250,
			wantP99:  495,
			wantP999: 500,
		},
		{
			name:     "n=1000_exact_nearest_rank",
			n:        1000,
			wantP50:  500,
			wantP99:  990,
			wantP999: 999,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := NewLatencyRecorder(tc.n)
			// Record in reverse order to verify Summary sorts a copy without mutating order.
			for i := tc.n; i >= 1; i-- {
				rec.Record(time.Duration(i))
			}
			sum := rec.Summary()
			if sum.Count != tc.n {
				t.Fatalf("Count = %d, want %d", sum.Count, tc.n)
			}
			if sum.Min != 1 || sum.Max != time.Duration(tc.n) {
				t.Fatalf("Min/Max = (%v, %v), want (1, %v)", sum.Min, sum.Max, time.Duration(tc.n))
			}
			if sum.P50 != tc.wantP50 {
				t.Fatalf("P50 = %v, want %v", sum.P50, tc.wantP50)
			}
			if sum.P99 != tc.wantP99 {
				t.Fatalf("P99 = %v, want %v", sum.P99, tc.wantP99)
			}
			if sum.P999 != tc.wantP999 {
				t.Fatalf("P999 = %v, want %v", sum.P999, tc.wantP999)
			}
			if rec.samples[0] != int64(tc.n) {
				t.Fatalf("Summary mutated recorded sample order: samples[0]=%d, want %d", rec.samples[0], tc.n)
			}
		})
	}
}
