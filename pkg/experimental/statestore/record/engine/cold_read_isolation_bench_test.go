package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// coldReadGateOSFS wraps a real sys.FileStore (such as *sys.OSFileStore) and
// pauses the first Pread after armed is set until release is closed.
type coldReadGateOSFS struct {
	sys.FileStore
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func newColdReadGateOSFS(inner sys.FileStore) *coldReadGateOSFS {
	return &coldReadGateOSFS{
		FileStore: inner,
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
	}
}

func (g *coldReadGateOSFS) Lock(name string) (io.Closer, error) {
	if l, ok := g.FileStore.(sys.Locker); ok {
		return l.Lock(name)
	}
	return nopCloser{}, nil
}

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

func (g *coldReadGateOSFS) Open(name string) (sys.File, error) {
	f, err := g.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &coldReadGateOSFile{File: f, g: g}, nil
}

type coldReadGateOSFile struct {
	sys.File
	g *coldReadGateOSFS
}

func (f *coldReadGateOSFile) Pread(p []byte, off int64) (int, error) {
	if f.g.armed.CompareAndSwap(true, false) {
		close(f.g.entered)
		<-f.g.release
	}
	return f.File.Pread(p, off)
}

// computePercentilesUS returns nearest-rank percentiles in microseconds.  a
// percentile is -1 when the samples cannot give it.  a p99 needs 100 samples
// and a p999 needs 1000, because with fewer samples it is only the maximum.
func computePercentilesUS(samplesNS []int64) (p50, p99, p999, maxUS float64) {
	if len(samplesNS) == 0 {
		return -1, -1, -1, -1
	}
	sorted := make([]int64, len(samplesNS))
	copy(sorted, samplesNS)
	slices.Sort(sorted)
	n := len(sorted)
	pct := func(p float64, minSamples int) float64 {
		if n < minSamples {
			return -1
		}
		idx := int(math.Ceil(p*float64(n))) - 1
		return float64(sorted[max(0, min(idx, n-1))]) / 1000.0
	}
	return pct(0.50, 1), pct(0.99, 100), pct(0.999, 1000), float64(sorted[n-1]) / 1000.0
}

// reportPercentileUS reports v under unit only when the samples could give it.
func reportPercentileUS(b *testing.B, v float64, unit string) {
	if v >= 0 {
		b.ReportMetric(v, unit)
	}
}

type coldIsolationEnv struct {
	eng       *Engine
	gate      *coldReadGateOSFS
	clock     *atomicBenchClock
	coldRunID ulid.ULID
	coldSprig int
	hotRunIDs []ulid.ULID
}

type syncWALCommitHook struct {
	eng atomic.Pointer[Engine]
}

func (h *syncWALCommitHook) OnMutation(_ context.Context, _ wal.Record) error {
	return nil
}

func (h *syncWALCommitHook) OnMutationWithLocalSync(_ context.Context, rec wal.Record, waitLocal func() error) error {
	if err := waitLocal(); err != nil {
		return err
	}
	if e := h.eng.Load(); e != nil {
		e.SetCommittedLSN(rec.LSN)
	}
	return nil
}

func setupColdIsolationEnv(tb testing.TB, numHotRuns int, walDelay time.Duration, syncAck bool) *coldIsolationEnv {
	tb.Helper()
	root := tb.TempDir()
	walFS, err := sys.NewOSFileStore(filepath.Join(root, "wal"))
	if err != nil {
		tb.Fatalf("NewOSFileStore(wal): %v", err)
	}
	rawColdFS, err := sys.NewOSFileStore(filepath.Join(root, "cold"))
	if err != nil {
		tb.Fatalf("NewOSFileStore(cold): %v", err)
	}
	gate := newColdReadGateOSFS(rawColdFS)
	clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))

	opts := []Option{
		WithClock(clock),
		WithShardID(1),
		WithArenaBytes(64 << 20),
		WithMaxRuns(16384),
		WithNumSprigs(128),
		WithTombstoneTTL(time.Second),
		WithFlushAge(time.Second),
		WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(16<<20)),
		WithColdStore(gate, cold.WithSyncIO(true)),
		WithKeyTTL(24 * time.Hour),
	}
	var hook *syncWALCommitHook
	if syncAck {
		// Force synchronous WAL durability on every write (T_wal = 0 forces
		// needWait=true in wal.planFlushLocked) and wait for WaitDurable inside
		// a LocalSyncReplicationHook before acknowledging each mutation.
		hook = &syncWALCommitHook{}
		opts = append(opts, WithWALDelay(0), WithCommitTracking(true), WithReplicationHook(hook))
	} else {
		opts = append(opts, WithWALDelay(walDelay))
	}

	eng, err := New(opts...)
	if err != nil {
		tb.Fatalf("New: %v", err)
	}
	if hook != nil {
		hook.eng.Store(eng)
	}
	tb.Cleanup(func() { _ = eng.Close() })

	ctx := context.Background()
	rng := sim.NewRand(91_000)
	acct, fn := rng.NewUUID(), rng.NewUUID()
	evt := [][]byte{[]byte(`{"name":"bench/cold-iso"}`)}
	basePayload := bytes.Repeat([]byte("c"), 512)
	basePayload[0], basePayload[len(basePayload)-1] = '"', '"'

	coldRunID := rng.NewULID(uint64(clock.NowMS()))
	if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(coldRunID, acct, fn, "", evt)); err != nil {
		tb.Fatalf("create cold run: %v", err)
	}
	if _, err := eng.AppendItem(ctx, record.AppendItemReq{ID: coldRunID, ItemID: "s-base", Data: basePayload}); err != nil {
		tb.Fatalf("append cold run base step: %v", err)
	}
	if err := eng.FlushRun(coldRunID); err != nil {
		tb.Fatalf("FlushRun(coldRunID): %v", err)
	}
	if err := eng.FlushWAL(); err != nil {
		tb.Fatalf("FlushWAL: %v", err)
	}

	coldSprig := eng.index.SprigFor(coldRunID)
	hotRunIDs := make([]ulid.ULID, 0, numHotRuns)
	for len(hotRunIDs) < numHotRuns {
		id := rng.NewULID(uint64(clock.NowMS()))
		if eng.index.SprigFor(id) == coldSprig {
			continue
		}
		if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evt)); err != nil {
			tb.Fatalf("create hot run: %v", err)
		}
		hotRunIDs = append(hotRunIDs, id)
	}
	if err := eng.FlushWAL(); err != nil {
		tb.Fatalf("FlushWAL after hot runs: %v", err)
	}

	return &coldIsolationEnv{
		eng:       eng,
		gate:      gate,
		clock:     clock,
		coldRunID: coldRunID,
		coldSprig: coldSprig,
		hotRunIDs: hotRunIDs,
	}
}

// BenchmarkRunsBlockedColdReadIsolation implements the Stage 0.1 runs
// cold-read isolation baseline: it deliberately blocks the first cold disk
// Pread on one sprig while measuring latency of unrelated hot AppendItem writes
// on other sprigs across a 128-sprig engine in both buffered group-commit
// (T_wal = 2ms) and synchronous WAL acknowledgement (T_wal = 0 +
// LocalSyncReplicationHook waiting on WaitDurable) modes.
func BenchmarkRunsBlockedColdReadIsolation(b *testing.B) {
	payload := bytes.Repeat([]byte("h"), 512)
	payload[0], payload[len(payload)-1] = '"', '"'

	runCase := func(b *testing.B, blockMode string, syncAck bool) {
		const numHotRuns = 128
		env := setupColdIsolationEnv(b, numHotRuns, 2*time.Millisecond, syncAck)
		ctx := context.Background()

		var (
			coldDone     chan error
			coldConsumed bool
			released     bool
		)
		releaseCold := func() {
			if coldDone != nil && !released {
				released = true
				close(env.gate.release)
				if !coldConsumed {
					coldConsumed = true
					if err := <-coldDone; err != nil {
						b.Errorf("blocked cold op (%s) failed after release: %v", blockMode, err)
					}
				}
			}
		}
		defer releaseCold()

		if blockMode != "Unblocked" {
			env.gate.armed.Store(true)
			coldDone = make(chan error, 1)
			go func() {
				switch blockMode {
				case "BlockedColdAppend":
					_, err := env.eng.AppendItem(ctx, record.AppendItemReq{
						ID:     env.coldRunID,
						ItemID: "s-cold-delta",
						Data:   payload,
					})
					coldDone <- err
				case "BlockedColdLoad":
					_, err := env.eng.LoadItemsByID(ctx, env.coldRunID, []string{"s-base"})
					coldDone <- err
				default:
					coldDone <- fmt.Errorf("unknown block mode %q", blockMode)
				}
			}()
			select {
			case <-env.gate.entered:
			case err := <-coldDone:
				coldConsumed = true
				b.Fatalf("cold op %s returned without hitting cold Pread gate (err=%v)", blockMode, err)
			case <-time.After(5 * time.Second):
				b.Fatalf("timed out waiting for cold op %s to enter cold Pread gate", blockMode)
			}
		}

		// Protect per-run step counters and rotate each hot run every 128 steps
		// (always picking a ULID outside coldSprig) so the 64 MiB slab arena
		// stays bounded at any -benchtime.
		const stepsPerRun = 128
		stepIDs := make([]string, stepsPerRun)
		for i := range stepIDs {
			stepIDs[i] = fmt.Sprintf("hot-%04d", i)
		}
		type hotSlot struct {
			mu    sync.Mutex
			id    ulid.ULID
			steps int
		}
		slots := make([]hotSlot, numHotRuns)
		for i, id := range env.hotRunIDs {
			slots[i].id = id
		}

		rotEvt := [][]byte{[]byte(`{"name":"bench/cold-iso"}`)}
		var (
			mu        sync.Mutex
			samples   = make([]int64, 0, b.N)
			seq       atomic.Uint64
			workerSeq atomic.Uint64
		)

		b.ReportAllocs()
		b.ResetTimer()
		start := time.Now()
		b.RunParallel(func(pb *testing.PB) {
			wid := workerSeq.Add(1)
			rng := sim.NewRand(95_000 + wid)
			acct, fn := rng.NewUUID(), rng.NewUUID()
			local := make([]int64, 0, 512)
			for pb.Next() {
				n := seq.Add(1) - 1
				slot := &slots[n%numHotRuns]
				slot.mu.Lock()
				if slot.steps == stepsPerRun {
					if err := engDelete(ctx, env.eng, slot.id); err != nil {
						slot.mu.Unlock()
						b.Errorf("hot rotate Delete: %v", err)
						return
					}
					env.clock.ms.Add(200_000)
					var nextID ulid.ULID
					for {
						nextID = rng.NewULID(uint64(env.clock.NowMS()))
						if env.eng.index.SprigFor(nextID) != env.coldSprig {
							break
						}
					}
					if _, err := env.eng.CreateRecord(ctx, makeBenchCreateReq(nextID, acct, fn, "", rotEvt)); err != nil {
						slot.mu.Unlock()
						b.Errorf("hot rotate Create: %v", err)
						return
					}
					slot.id = nextID
					slot.steps = 0
				}
				stepID := stepIDs[slot.steps]
				slot.steps++
				id := slot.id

				t0 := time.Now()
				_, err := env.eng.AppendItem(ctx, record.AppendItemReq{
					ID:     id,
					ItemID: stepID,
					Data:   payload,
				})
				local = append(local, time.Since(t0).Nanoseconds())
				slot.mu.Unlock()
				if err != nil {
					b.Errorf("hot AppendItem: %v", err)
					return
				}
			}
			mu.Lock()
			samples = append(samples, local...)
			mu.Unlock()
		})
		elapsed := time.Since(start)
		b.StopTimer()

		// Verify the cold operation stayed blocked across the entire hot-write window.
		if coldDone != nil {
			select {
			case err := <-coldDone:
				coldConsumed = true
				b.Fatalf("cold op %s completed prematurely before gate release (err=%v)", blockMode, err)
			default:
			}
		}

		releaseCold()

		p50, p99, p999, maxUS := computePercentilesUS(samples)
		if elapsed > 0 && len(samples) > 0 {
			b.ReportMetric(float64(len(samples))/elapsed.Seconds(), "ops/s")
		}
		reportPercentileUS(b, p50, "p50_us")
		reportPercentileUS(b, p99, "p99_us")
		reportPercentileUS(b, p999, "p999_us")
		reportPercentileUS(b, maxUS, "max_us")
	}

	b.Run("BufferedWAL2ms", func(b *testing.B) {
		b.Run("Unblocked", func(b *testing.B) { runCase(b, "Unblocked", false) })
		b.Run("BlockedColdAppend", func(b *testing.B) { runCase(b, "BlockedColdAppend", false) })
		b.Run("BlockedColdLoad", func(b *testing.B) { runCase(b, "BlockedColdLoad", false) })
	})
	b.Run("SyncWAL", func(b *testing.B) {
		b.Run("Unblocked", func(b *testing.B) { runCase(b, "Unblocked", true) })
		b.Run("BlockedColdAppend", func(b *testing.B) { runCase(b, "BlockedColdAppend", true) })
		b.Run("BlockedColdLoad", func(b *testing.B) { runCase(b, "BlockedColdLoad", true) })
	})
}

// TestRunsBlockedColdReadIsolation is a fast functional + latency sanity test
// verifying that blocking a cold read on one sprig does not head-of-line block
// unrelated hot writes on other sprigs, in both buffered WAL and sync-WAL
// acknowledgement modes.
func TestRunsBlockedColdReadIsolation(t *testing.T) {
	runSubtest := func(t *testing.T, syncAck bool, opsPerWorker int) {
		const numHotRuns = 64
		env := setupColdIsolationEnv(t, numHotRuns, 2*time.Millisecond, syncAck)
		ctx := context.Background()
		payload := bytes.Repeat([]byte("h"), 512)
		payload[0], payload[len(payload)-1] = '"', '"'

		env.gate.armed.Store(true)
		coldDone := make(chan error, 1)
		coldConsumed := false
		released := false
		releaseCold := func() error {
			if released {
				return nil
			}
			released = true
			close(env.gate.release)
			if coldConsumed {
				return nil
			}
			coldConsumed = true
			return <-coldDone
		}
		go func() {
			_, err := env.eng.AppendItem(ctx, record.AppendItemReq{
				ID:     env.coldRunID,
				ItemID: "s-cold-delta",
				Data:   payload,
			})
			coldDone <- err
		}()
		defer func() {
			if !released {
				_ = releaseCold()
			}
		}()

		select {
		case <-env.gate.entered:
		case err := <-coldDone:
			coldConsumed = true
			t.Fatalf("cold AppendItem finished without hitting cold Pread gate: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for cold AppendItem to block in cold Pread")
		}

		// Execute concurrent hot writes across unrelated sprigs while coldSprig stays blocked.
		const workers = 4
		samples := make([]int64, workers*opsPerWorker)
		var wg sync.WaitGroup
		var firstErr atomic.Pointer[error]
		for w := range workers {
			wg.Add(1)
			go func(wid int) {
				defer wg.Done()
				for i := range opsPerWorker {
					id := env.hotRunIDs[(wid*opsPerWorker+i)%numHotRuns]
					t0 := time.Now()
					_, err := env.eng.AppendItem(ctx, record.AppendItemReq{
						ID:     id,
						ItemID: fmt.Sprintf("w%d-s%d", wid, i),
						Data:   payload,
					})
					samples[wid*opsPerWorker+i] = time.Since(t0).Nanoseconds()
					if err != nil {
						firstErr.CompareAndSwap(nil, &err)
						return
					}
				}
			}(w)
		}
		hotDone := make(chan struct{})
		go func() {
			wg.Wait()
			close(hotDone)
		}()
		select {
		case <-hotDone:
		case <-time.After(15 * time.Second):
			_ = releaseCold()
			select {
			case <-hotDone:
			case <-time.After(5 * time.Second):
			}
			t.Fatal("hot AppendItem writes stalled while unrelated cold read was blocked")
		}

		// Verify the cold read is still blocked after all hot writes completed.
		select {
		case err := <-coldDone:
			coldConsumed = true
			t.Fatalf("cold AppendItem completed prematurely before gate release (err=%v)", err)
		default:
		}

		if err := releaseCold(); err != nil {
			t.Fatalf("cold AppendItem failed after gate release: %v", err)
		}
		if ep := firstErr.Load(); ep != nil {
			t.Fatalf("hot AppendItem failed while cold read blocked: %v", *ep)
		}

		p50, p99, p999, maxUS := computePercentilesUS(samples)
		t.Logf("blocked cold-read isolation (syncAck=%v, coldSprig=%d, hotOps=%d): p50=%.1fus p99=%.1fus p999=%.1fus max=%.1fus",
			syncAck, env.coldSprig, len(samples), p50, p99, p999, maxUS)
	}

	t.Run("BufferedWAL2ms", func(t *testing.T) {
		runSubtest(t, false, 16)
	})
	t.Run("SyncWAL", func(t *testing.T) {
		runSubtest(t, true, 4)
	})
}

// ============================================================================
// Stage 0.2: 10M-run shard lifecycle harness (cold start, rebuild, snapshot send & install)
// ============================================================================

type runShardScaleResult struct {
	TotalRuns        int
	ColdRuns         int
	HotTailRuns      int
	PopulateTime     time.Duration
	ColdStartTime    time.Duration
	RebuildTime      time.Duration
	SnapshotSendTime time.Duration
	SnapFlushPinTime time.Duration
	SnapStreamTime   time.Duration
	SnapInstallTime  time.Duration
	SnapWriteTime    time.Duration
	SnapResetTime    time.Duration
	ColdBlockCount   int
	SnapshotBytes    int64
}

func envBenchRuns(tb testing.TB, defaultRuns int) int {
	tb.Helper()
	raw := os.Getenv("STATESTORE_BENCH_RUNS")
	if raw == "" {
		return defaultRuns
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 100 {
		tb.Fatalf("invalid STATESTORE_BENCH_RUNS=%q (must be integer >= 100): %v", raw, err)
	}
	return n
}

func runShardScaleLifecycle(tb testing.TB, totalRuns int) runShardScaleResult {
	tb.Helper()
	ctx := context.Background()

	hotTail := min(1000, totalRuns/10)
	if raw := os.Getenv("STATESTORE_BENCH_HOT_TAIL"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > totalRuns {
			tb.Fatalf("invalid STATESTORE_BENCH_HOT_TAIL=%q: %v", raw, err)
		}
		hotTail = n
	}
	coldRuns := totalRuns - hotTail
	maxRuns := max(totalRuns+totalRuns/10+1024, 16384)
	const shardID uint32 = 1

	root := tb.TempDir()
	walFS, err := sys.NewOSFileStore(filepath.Join(root, "src-wal"))
	if err != nil {
		tb.Fatalf("NewOSFileStore(src-wal): %v", err)
	}
	coldFS, err := sys.NewOSFileStore(filepath.Join(root, "src-cold"))
	if err != nil {
		tb.Fatalf("NewOSFileStore(src-cold): %v", err)
	}
	clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))

	openSource := func() *Engine {
		e, err := New(
			WithClock(clock),
			WithShardID(shardID),
			WithArenaBytes(64<<20),
			WithMaxRuns(maxRuns),
			WithNumSprigs(128),
			WithTombstoneTTL(time.Second),
			WithFlushAge(time.Second),
			WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(64<<20), wal.WithLZ4(true)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithWALDelay(2*time.Millisecond),
			WithKeyTTL(24*time.Hour),
		)
		if err != nil {
			tb.Fatalf("New(source): %v", err)
		}
		return e
	}

	eng := openSource()
	defer func() {
		if eng != nil {
			_ = eng.Close()
		}
	}()
	evt := [][]byte{[]byte(`{"name":"scale/run","v":1}`)}
	workers := min(max(runtime.GOMAXPROCS(0), 2), 8)
	// Keep each populate batch at 75% of the 64 MiB (16,384 x 4 KiB) arena so
	// concurrent workers' local slab refill batches have headroom before FlushAgedRuns.
	const batchSize = 12288

	popStart := time.Now()
	populateBatch := func(count int, seedBase uint64) {
		if count <= 0 {
			return
		}
		var (
			wg       sync.WaitGroup
			firstErr atomic.Pointer[error]
			idx      atomic.Int64
		)
		for w := range workers {
			wg.Add(1)
			go func(wid int) {
				defer wg.Done()
				rng := sim.NewRand(seedBase + uint64(wid)*7919)
				acct, fn := rng.NewUUID(), rng.NewUUID()
				for {
					i := int(idx.Add(1) - 1)
					if i >= count || firstErr.Load() != nil {
						return
					}
					id := rng.NewULID(uint64(clock.NowMS()))
					if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evt)); err != nil {
						firstErr.CompareAndSwap(nil, &err)
						return
					}
				}
			}(w)
		}
		wg.Wait()
		if ep := firstErr.Load(); ep != nil {
			tb.Fatalf("populate CreateRecord: %v", *ep)
		}
	}

	// Populate cold runs in bounded batches, flushing each batch to cold blocks
	// and reclaiming old WAL segments so DRAM and WAL stay bounded even at 10M runs.
	var batchNum uint64
	for remaining := coldRuns; remaining > 0; {
		n := min(remaining, batchSize)
		batchNum++
		populateBatch(n, 200_000+batchNum*100_003)
		clock.ms.Add(2000)
		flushed, err := eng.FlushAgedRuns()
		if err != nil {
			tb.Fatalf("FlushAgedRuns batch %d: %v", batchNum, err)
		}
		if flushed < n {
			tb.Fatalf("FlushAgedRuns batch %d flushed %d, want >= %d", batchNum, flushed, n)
		}
		if _, err := eng.ReclaimWAL(0); err != nil {
			tb.Fatalf("ReclaimWAL batch %d: %v", batchNum, err)
		}
		remaining -= n
	}

	// Populate hot tail (left in WAL + hot slabs).
	if hotTail > 0 {
		populateBatch(hotTail, 999_999)
	}
	if err := eng.FlushWAL(); err != nil {
		tb.Fatalf("FlushWAL after populate: %v", err)
	}
	popElapsed := time.Since(popStart)

	if got := eng.ResourceStats().LiveRuns; got != int64(totalRuns) {
		tb.Fatalf("populated LiveRuns = %d, want %d", got, totalRuns)
	}
	if err := eng.Close(); err != nil {
		tb.Fatalf("Close source before cold start: %v", err)
	}
	eng = nil

	// 1. Cold start: reopen engine from cold blocks + WAL.
	tColdStart := time.Now()
	eng = openSource()
	coldStartElapsed := time.Since(tColdStart)

	if got := eng.ResourceStats().LiveRuns; got != int64(totalRuns) {
		tb.Fatalf("cold-start LiveRuns = %d, want %d", got, totalRuns)
	}

	// 2. Rebuild from WAL + cold blocks.
	tRebuild := time.Now()
	if err := eng.RebuildFromWALAll(); err != nil {
		tb.Fatalf("RebuildFromWALAll: %v", err)
	}
	rebuildElapsed := time.Since(tRebuild)
	if got := eng.ResourceStats().LiveRuns; got != int64(totalRuns) {
		tb.Fatalf("rebuild LiveRuns = %d, want %d", got, totalRuns)
	}

	// 3. Snapshot send: flush dirty hot runs, pin snapshot, stream all cold block chunks.
	// WALState returns (term, durableLSN, stagedLSN, prefixHash).
	snapTerm, snapLSN, _, snapHash := eng.WALState()
	if snapLSN == 0 || snapHash == 0 {
		tb.Fatalf("source WALState returned unexpected anchor (term=%d, lsn=%d, hash=%d)", snapTerm, snapLSN, snapHash)
	}
	eng.SetCommittedLSN(snapLSN)

	tSend := time.Now()
	if err := eng.FlushDirtyForSnapshot(ctx, snapLSN, 0); err != nil {
		tb.Fatalf("FlushDirtyForSnapshot: %v", err)
	}
	snap, err := eng.PinCatchupSnapshotUpTo(snapLSN)
	if err != nil {
		tb.Fatalf("PinCatchupSnapshotUpTo: %v", err)
	}
	flushPinElapsed := time.Since(tSend)

	readBuf := make([]byte, 256<<10)
	var snapBytes int64
	tStream := time.Now()
	for _, blk := range snap.ColdBlocks {
		var off int64
		for off < blk.Size {
			want := min(int64(len(readBuf)), blk.Size-off)
			n, err := eng.readColdBlockChunk(blk.Filename, off, readBuf[:want])
			if err != nil {
				snap.Unpin()
				tb.Fatalf("readColdBlockChunk(%s, %d): %v", blk.Filename, off, err)
			}
			if n == 0 {
				snap.Unpin()
				tb.Fatalf("readColdBlockChunk(%s, %d): returned 0 bytes with nil error", blk.Filename, off)
			}
			snapBytes += int64(n)
			off += int64(n)
		}
	}
	streamElapsed := time.Since(tStream)
	sendElapsed := time.Since(tSend)

	// 4. Snapshot install onto a fresh target Engine.
	dstWALFS, err := sys.NewOSFileStore(filepath.Join(root, "dst-wal"))
	if err != nil {
		snap.Unpin()
		tb.Fatalf("NewOSFileStore(dst-wal): %v", err)
	}
	dstColdFS, err := sys.NewOSFileStore(filepath.Join(root, "dst-cold"))
	if err != nil {
		snap.Unpin()
		tb.Fatalf("NewOSFileStore(dst-cold): %v", err)
	}
	dst, err := New(
		WithClock(clock),
		WithShardID(shardID),
		WithArenaBytes(64<<20),
		WithMaxRuns(maxRuns),
		WithNumSprigs(128),
		WithTombstoneTTL(time.Second),
		WithFlushAge(time.Second),
		WithWALStore(dstWALFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(64<<20), wal.WithLZ4(true)),
		WithColdStore(dstColdFS, cold.WithSyncIO(true)),
		WithWALDelay(2*time.Millisecond),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		snap.Unpin()
		tb.Fatalf("New(dst): %v", err)
	}
	defer func() { _ = dst.Close() }()

	// Measure receiver-only install time (excluding source readColdBlockChunk).
	var writeElapsed time.Duration
	tWipe := time.Now()
	if err := dst.WipeColdAndAuxForInstall(); err != nil {
		snap.Unpin()
		tb.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	writeElapsed += time.Since(tWipe)
	for _, blk := range snap.ColdBlocks {
		var off int64
		for off < blk.Size {
			want := min(int64(len(readBuf)), blk.Size-off)
			n, err := eng.readColdBlockChunk(blk.Filename, off, readBuf[:want])
			if err != nil {
				snap.Unpin()
				tb.Fatalf("install readColdBlockChunk(%s): %v", blk.Filename, err)
			}
			if n == 0 {
				snap.Unpin()
				tb.Fatalf("install readColdBlockChunk(%s, %d): returned 0 bytes with nil error", blk.Filename, off)
			}
			tW := time.Now()
			if err := dst.WriteColdBlockChunk(blk.Filename, off, readBuf[:n]); err != nil {
				snap.Unpin()
				tb.Fatalf("WriteColdBlockChunk(%s): %v", blk.Filename, err)
			}
			writeElapsed += time.Since(tW)
			off += int64(n)
		}
		tFin := time.Now()
		if err := dst.FinalizeColdBlock(blk.Filename); err != nil {
			snap.Unpin()
			tb.Fatalf("FinalizeColdBlock(%s): %v", blk.Filename, err)
		}
		writeElapsed += time.Since(tFin)
	}
	blockCount := len(snap.ColdBlocks)
	snap.Unpin()

	tReset := time.Now()
	dst.CopyRunCutForTest(tb, snap)
	if err := dst.ResetFromColdSnapshot(snapTerm, snapLSN, snapHash); err != nil {
		tb.Fatalf("ResetFromColdSnapshot: %v", err)
	}
	resetElapsed := time.Since(tReset)
	installElapsed := writeElapsed + resetElapsed

	dstTerm, dstLSN, _, dstHash := dst.WALState()
	if dstTerm != snapTerm || dstLSN != snapLSN || dstHash != snapHash {
		tb.Fatalf("installed WALState mismatch: got (term=%d, lsn=%d, hash=%d), want (term=%d, lsn=%d, hash=%d)",
			dstTerm, dstLSN, dstHash, snapTerm, snapLSN, snapHash)
	}
	if got := dst.ResourceStats().LiveRuns; got != int64(totalRuns) {
		tb.Fatalf("installed LiveRuns = %d, want %d", got, totalRuns)
	}

	return runShardScaleResult{
		TotalRuns:        totalRuns,
		ColdRuns:         coldRuns,
		HotTailRuns:      hotTail,
		PopulateTime:     popElapsed,
		ColdStartTime:    coldStartElapsed,
		RebuildTime:      rebuildElapsed,
		SnapshotSendTime: sendElapsed,
		SnapFlushPinTime: flushPinElapsed,
		SnapStreamTime:   streamElapsed,
		SnapInstallTime:  installElapsed,
		SnapWriteTime:    writeElapsed,
		SnapResetTime:    resetElapsed,
		ColdBlockCount:   blockCount,
		SnapshotBytes:    snapBytes,
	}
}

// TestRunShardScaleLifecycle implements the Stage 0.2 parameterized run shard
// scale harness (cold start, rebuild, snapshot send, and snapshot install).
// Under `go test -short` it defaults to 1,000 runs; set STATESTORE_BENCH_RUNS
// (e.g. STATESTORE_BENCH_RUNS=100000 or STATESTORE_BENCH_RUNS=10000000) for
// full-scale measurements.
func TestRunShardScaleLifecycle(t *testing.T) {
	if os.Getenv("STATESTORE_RUN_BENCH_TESTS") != "1" {
		t.Skip("set STATESTORE_RUN_BENCH_TESTS=1 to run Stage 0.2 shard scale lifecycle harness")
	}
	defaultRuns := 10_000
	if testing.Short() {
		defaultRuns = 1_000
	}
	runs := envBenchRuns(t, defaultRuns)
	res := runShardScaleLifecycle(t, runs)
	snapMiB := float64(res.SnapshotBytes) / (1024.0 * 1024.0)
	t.Logf("Stage 0.2 Run Shard Scale (runs=%d cold=%d hotTail=%d blocks=%d snap=%.2f MiB): "+
		"populate=%s cold_start=%s rebuild=%s snap_send=%s (flush_pin=%s stream=%s) snap_install=%s (write=%s reset=%s)",
		res.TotalRuns, res.ColdRuns, res.HotTailRuns, res.ColdBlockCount, snapMiB,
		res.PopulateTime.Round(time.Millisecond),
		res.ColdStartTime.Round(time.Millisecond),
		res.RebuildTime.Round(time.Millisecond),
		res.SnapshotSendTime.Round(time.Millisecond),
		res.SnapFlushPinTime.Round(time.Millisecond),
		res.SnapStreamTime.Round(time.Millisecond),
		res.SnapInstallTime.Round(time.Millisecond),
		res.SnapWriteTime.Round(time.Millisecond),
		res.SnapResetTime.Round(time.Millisecond),
	)
}

// BenchmarkRunShardScaleLifecycle runs the Stage 0.2 lifecycle harness as a
// Go benchmark reporting cold-start, rebuild, snapshot-send, and snapshot-install
// milliseconds per run count (configurable via STATESTORE_BENCH_RUNS).
func BenchmarkRunShardScaleLifecycle(b *testing.B) {
	defaultRuns := 10_000
	if testing.Short() {
		defaultRuns = 1_000
	}
	runs := envBenchRuns(b, defaultRuns)
	b.ResetTimer()
	var last runShardScaleResult
	for i := 0; i < b.N; i++ {
		last = runShardScaleLifecycle(b, runs)
	}
	b.StopTimer()
	b.ReportMetric(float64(last.TotalRuns), "runs")
	b.ReportMetric(float64(last.ColdStartTime.Microseconds())/1000.0, "cold_start_ms")
	b.ReportMetric(float64(last.RebuildTime.Microseconds())/1000.0, "rebuild_ms")
	b.ReportMetric(float64(last.SnapshotSendTime.Microseconds())/1000.0, "snap_send_ms")
	b.ReportMetric(float64(last.SnapInstallTime.Microseconds())/1000.0, "snap_install_ms")
	b.ReportMetric(float64(last.SnapResetTime.Microseconds())/1000.0, "snap_reset_ms")
	b.ReportMetric(float64(last.SnapshotBytes)/(1024.0*1024.0), "snap_MiB")
}

func TestComputePercentilesUSSampleGuard(t *testing.T) {
	seq := func(n int) []int64 {
		out := make([]int64, n)
		for i := range out {
			out[i] = int64(i+1) * 1000
		}
		return out
	}
	p50, p99, p999, maxUS := computePercentilesUS(seq(999))
	if p50 != 500 || p99 != 990 || p999 != -1 || maxUS != 999 {
		t.Fatalf("999 samples: p50=%v p99=%v p999=%v max=%v", p50, p99, p999, maxUS)
	}
	_, p99, p999, _ = computePercentilesUS(seq(1000))
	if p99 != 990 || p999 != 999 {
		t.Fatalf("1000 samples: p99=%v p999=%v", p99, p999)
	}
	_, p99, p999, _ = computePercentilesUS(seq(99))
	if p99 != -1 || p999 != -1 {
		t.Fatalf("99 samples: p99=%v p999=%v", p99, p999)
	}
}
