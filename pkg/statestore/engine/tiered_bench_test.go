package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/consts"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

func makeTieredBenchStores(b *testing.B) (walFS, coldFS *sys.OSFileStore) {
	b.Helper()
	root := b.TempDir()
	var err error
	walFS, err = sys.NewOSFileStore(filepath.Join(root, "wal"))
	if err != nil {
		b.Fatalf("NewOSFileStore(wal): %v", err)
	}
	coldFS, err = sys.NewOSFileStore(filepath.Join(root, "cold"))
	if err != nil {
		b.Fatalf("NewOSFileStore(cold): %v", err)
	}
	return walFS, coldFS
}

func reportOpsPerSec(b *testing.B, totalOps int) {
	b.Helper()
	if elapsed := b.Elapsed().Seconds(); elapsed > 0 {
		b.ReportMetric(float64(totalOps)/elapsed, "ops/s")
	}
}

// BenchmarkTieredCreateParallelWAL2ms measures parallel Create throughput with
// a segmented WAL with a 2 ms group-commit delay and a cold store on local
// disk.  each worker keeps a ring of 64 runs, the same as
// BenchmarkEngineCreateParallel, and moves virtual wall time forward.
// RealClock timers stay monotonic, so idemStore and tombstones stay bounded at
// any -benchtime.
func BenchmarkTieredCreateParallelWAL2ms(b *testing.B) {
	benchmarkTieredCreateParallelWAL2ms(b, 1)
}

// BenchmarkTieredCreateParallelWAL2msStriped8 measures parallel Create
// throughput with an 8-stripe WAL (T_wal = 2 ms) and Cold store on local disk.
func BenchmarkTieredCreateParallelWAL2msStriped8(b *testing.B) {
	benchmarkTieredCreateParallelWAL2ms(b, 8)
}

func benchmarkTieredCreateParallelWAL2ms(b *testing.B, walStripes int) {
	b.Helper()
	walFS, coldFS := makeTieredBenchStores(b)
	clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(256<<20),
		WithMaxRuns(512<<10),
		WithTombstoneTTL(time.Second),
		WithPreFault(true),
		WithWALStore(walFS, wal.WithSegmentBytes(16<<20)),
		WithColdStore(coldFS),
		WithWALDelay(2*time.Millisecond),
		WithWALStripes(walStripes),
		WithBackgroundMaintenance(50*time.Millisecond),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	b.Cleanup(func() { _ = eng.Close() })

	ctx := context.Background()
	evt := []json.RawMessage{json.RawMessage(`{"name":"bench/tiered/create","data":{"user":"u1","n":42}}`)}
	var workerSeq atomic.Uint64

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		wid := workerSeq.Add(1)
		rng := sim.NewRand(10_000 + wid)
		baseID := statev2.ID{
			FunctionID: rng.NewUUID(),
			Tenant: statev2.Tenant{
				AppID:     rng.NewUUID(),
				EnvID:     rng.NewUUID(),
				AccountID: rng.NewUUID(),
			},
		}

		const ringSize = 64
		var ring [ringSize]statev2.ID
		var used [ringSize]bool
		idx := 0
		ops := 0

		for pb.Next() {
			if ops&63 == 0 {
				clock.ms.Add(200_000)
			}
			ops++
			if used[idx] {
				if err := eng.Delete(ctx, ring[idx]); err != nil {
					b.Errorf("Delete: %v", err)
					return
				}
			}
			id := baseID
			id.RunID = rng.NewULID(uint64(clock.NowMS()))
			if _, err := testCreate(ctx, eng, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID: id,
					Config: *statev2.InitConfig(&statev2.Config{
						FunctionVersion: 1,
						RequestVersion:  2,
					}),
				},
				Events: evt,
			}); err != nil {
				b.Errorf("Create: %v", err)
				return
			}
			ring[idx] = id
			used[idx] = true
			idx = (idx + 1) & (ringSize - 1)
		}
	})
	b.StopTimer()
	reportOpsPerSec(b, b.N)
}

// BenchmarkTieredMixedLifecycleParallelWAL2ms measures parallel full-lifecycle
// throughput (Create + 2xSaveStep + LoadMetadata + Delete = 5 ops/cycle) with
// 2 ms WAL group-commit and Cold store initialized on real local disk.
func BenchmarkTieredMixedLifecycleParallelWAL2ms(b *testing.B) {
	benchmarkTieredMixedLifecycleParallelWAL2ms(b, 1)
}

// BenchmarkTieredMixedLifecycleParallelWAL2msStriped8 measures parallel
// full-lifecycle throughput with an 8-stripe WAL (T_wal = 2 ms) on local disk.
func BenchmarkTieredMixedLifecycleParallelWAL2msStriped8(b *testing.B) {
	benchmarkTieredMixedLifecycleParallelWAL2ms(b, 8)
}

func benchmarkTieredMixedLifecycleParallelWAL2ms(b *testing.B, walStripes int) {
	b.Helper()
	walFS, coldFS := makeTieredBenchStores(b)
	clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(256<<20),
		WithMaxRuns(512<<10),
		WithTombstoneTTL(time.Second),
		WithPreFault(true),
		WithWALStore(walFS, wal.WithSegmentBytes(16<<20)),
		WithColdStore(coldFS),
		WithWALDelay(2*time.Millisecond),
		WithWALStripes(walStripes),
		WithBackgroundMaintenance(50*time.Millisecond),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	b.Cleanup(func() { _ = eng.Close() })

	ctx := context.Background()
	evt := []json.RawMessage{json.RawMessage(`{"name":"bench/tiered/mix","v":1}`)}
	payload := bytes.Repeat([]byte("m"), 512)
	payload[0], payload[len(payload)-1] = '"', '"'
	var workerSeq atomic.Uint64

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		wid := workerSeq.Add(1)
		rng := sim.NewRand(20_000 + wid)
		baseID := statev2.ID{
			FunctionID: rng.NewUUID(),
			Tenant: statev2.Tenant{
				AppID:     rng.NewUUID(),
				EnvID:     rng.NewUUID(),
				AccountID: rng.NewUUID(),
			},
		}

		ops := 0
		for pb.Next() {
			if ops&63 == 0 {
				clock.ms.Add(200_000)
			}
			ops++
			id := baseID
			id.RunID = rng.NewULID(uint64(clock.NowMS()))
			if _, err := testCreate(ctx, eng, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID: id,
					Config: *statev2.InitConfig(&statev2.Config{
						FunctionVersion: 1,
						RequestVersion:  2,
					}),
				},
				Events: evt,
			}); err != nil {
				b.Errorf("Create: %v", err)
				return
			}
			if _, err := eng.SaveStep(ctx, id, "s1", payload, 0, ""); err != nil {
				b.Errorf("SaveStep 1: %v", err)
				return
			}
			if _, err := eng.SaveStep(ctx, id, "s2", payload, 0, ""); err != nil {
				b.Errorf("SaveStep 2: %v", err)
				return
			}
			if _, err := eng.LoadMetadata(ctx, id); err != nil {
				b.Errorf("LoadMetadata: %v", err)
				return
			}
			if err := eng.Delete(ctx, id); err != nil {
				b.Errorf("Delete: %v", err)
				return
			}
		}
	})
	b.StopTimer()
	reportOpsPerSec(b, b.N*5)
}

type tieredBenchRunSlot struct {
	mu    sync.Mutex
	id    statev2.ID
	steps int
}

func benchmarkTieredSaveStepParallel(b *testing.B, walDelay time.Duration, walStripes int) {
	b.Helper()

	const (
		numLiveRuns = 1024
		stepsPerRun = 128
	)

	walFS, coldFS := makeTieredBenchStores(b)
	clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))

	// Use group-commit during setup so pre-populating 1,024 runs stays fast,
	// then flush the WAL and apply the requested walDelay before timing.
	eng, err := New(
		WithClock(clock),
		WithArenaBytes(512<<20),
		WithMaxRuns(262144),
		WithTombstoneTTL(time.Second),
		WithPreFault(true),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithWALDelay(2*time.Millisecond),
		WithWALStripes(walStripes),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	b.Cleanup(func() { _ = eng.Close() })

	ctx := context.Background()
	evt := []json.RawMessage{json.RawMessage(`{"name":"bench/tiered/step"}`)}
	payload := bytes.Repeat([]byte("a"), 512)
	payload[0], payload[len(payload)-1] = '"', '"'

	stepIDs := make([]string, stepsPerRun)
	for i := range stepIDs {
		stepIDs[i] = fmt.Sprintf("step-%04d", i)
	}

	setupRng := sim.NewRand(30_000)
	acct, env, app, fn := setupRng.NewUUID(), setupRng.NewUUID(), setupRng.NewUUID(), setupRng.NewUUID()
	slots := make([]tieredBenchRunSlot, numLiveRuns)
	for i := 0; i < numLiveRuns; i++ {
		id := statev2.ID{
			RunID:      setupRng.NewULID(uint64(clock.NowMS())),
			FunctionID: fn,
			Tenant: statev2.Tenant{
				AppID:     app,
				EnvID:     env,
				AccountID: acct,
			},
		}
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: id,
				Config: *statev2.InitConfig(&statev2.Config{
					FunctionVersion: 1,
					RequestVersion:  2,
				}),
			},
			Events: evt,
		}); err != nil {
			b.Fatalf("setup Create %d: %v", i, err)
		}
		slots[i].id = id
	}
	if err := eng.FlushWAL(); err != nil {
		b.Fatalf("setup FlushWAL: %v", err)
	}
	eng.SetWALDelay(walDelay)

	var (
		seq       atomic.Uint64
		workerSeq atomic.Uint64
	)

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		wid := workerSeq.Add(1)
		rng := sim.NewRand(31_000 + wid)

		for pb.Next() {
			n := seq.Add(1) - 1
			slot := &slots[n&(numLiveRuns-1)]
			slot.mu.Lock()
			if slot.steps == stepsPerRun {
				if err := eng.Delete(ctx, slot.id); err != nil {
					slot.mu.Unlock()
					b.Errorf("Delete rotate: %v", err)
					return
				}
				clock.ms.Add(200_000)
				slot.id.RunID = rng.NewULID(uint64(clock.NowMS()))
				if _, err := testCreate(ctx, eng, statev2.CreateState{
					Metadata: statev2.Metadata{
						ID: slot.id,
						Config: *statev2.InitConfig(&statev2.Config{
							FunctionVersion: 1,
							RequestVersion:  2,
						}),
					},
					Events: evt,
				}); err != nil {
					slot.mu.Unlock()
					b.Errorf("Create rotate: %v", err)
					return
				}
				slot.steps = 0
			}
			stepID := stepIDs[slot.steps]
			slot.steps++
			_, err := eng.SaveStep(ctx, slot.id, stepID, payload, 0, "")
			slot.mu.Unlock()
			if err != nil {
				b.Errorf("SaveStep: %v", err)
				return
			}
		}
	})
	b.StopTimer()
	reportOpsPerSec(b, b.N)
}

// BenchmarkTieredSaveStepParallelWAL2ms measures parallel SaveStep throughput
// across 1,024 live runs with WAL group-commit (T_wal = 2 ms).
func BenchmarkTieredSaveStepParallelWAL2ms(b *testing.B) {
	benchmarkTieredSaveStepParallel(b, 2*time.Millisecond, 1)
}

// BenchmarkTieredSaveStepParallelWAL2msStriped8 measures parallel SaveStep
// throughput across 1,024 live runs with an 8-stripe WAL (T_wal = 2 ms).
func BenchmarkTieredSaveStepParallelWAL2msStriped8(b *testing.B) {
	benchmarkTieredSaveStepParallel(b, 2*time.Millisecond, 8)
}

// BenchmarkTieredSaveStepParallelWALSync measures parallel SaveStep throughput
// across 1,024 live runs with immediate Fdatasync per op (T_wal = 0).
func BenchmarkTieredSaveStepParallelWALSync(b *testing.B) {
	benchmarkTieredSaveStepParallel(b, 0, 1)
}

// BenchmarkTieredSaveStepParallelWALSyncStriped8 measures parallel SaveStep
// throughput across 1,024 live runs with an 8-stripe WAL (T_wal = 0).
func BenchmarkTieredSaveStepParallelWALSyncStriped8(b *testing.B) {
	benchmarkTieredSaveStepParallel(b, 0, 8)
}

// BenchmarkTieredFlushRunToCold measures FlushRun latency moving a hot run
// (~2 KiB payload) from DRAM slabs into a 4 MiB cold block with Fdatasync.
func BenchmarkTieredFlushRunToCold(b *testing.B) {
	walFS, coldFS := makeTieredBenchStores(b)
	clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(128<<20),
		WithMaxRuns(65536),
		WithTombstoneTTL(time.Second),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithWALDelay(2*time.Millisecond),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	b.Cleanup(func() { _ = eng.Close() })

	ctx := context.Background()
	rng := sim.NewRand(40_000)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	evt := []json.RawMessage{json.RawMessage(`{"name":"bench/tiered/flush"}`)}
	payload := bytes.Repeat([]byte("f"), 2048)
	payload[0], payload[len(payload)-1] = '"', '"'

	const batch = 256
	ids := make([]statev2.ID, batch)
	populated := false

	refill := func() {
		if populated {
			for _, id := range ids {
				if err := eng.Delete(ctx, id); err != nil {
					b.Fatalf("refill Delete: %v", err)
				}
			}
			if err := eng.FlushTombstones(); err != nil {
				b.Fatalf("refill FlushTombstones: %v", err)
			}
		}
		clock.ms.Add(int64((consts.FunctionIdempotencyPeriod + time.Second) / time.Millisecond))
		for i := 0; i < batch; i++ {
			id := statev2.ID{
				RunID:      rng.NewULID(uint64(clock.NowMS())),
				FunctionID: fn,
				Tenant: statev2.Tenant{
					AppID:     app,
					EnvID:     env,
					AccountID: acct,
				},
			}
			if _, err := testCreate(ctx, eng, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID: id,
					Config: *statev2.InitConfig(&statev2.Config{
						FunctionVersion: 1,
						RequestVersion:  2,
					}),
				},
				Events: evt,
			}); err != nil {
				b.Fatalf("refill Create %d: %v", i, err)
			}
			if _, err := eng.SaveStep(ctx, id, "s1", payload, 0, ""); err != nil {
				b.Fatalf("refill SaveStep %d: %v", i, err)
			}
			ids[i] = id
		}
		// Drain pending WAL records so FlushRun times cold write + Fdatasync alone.
		if err := eng.FlushWAL(); err != nil {
			b.Fatalf("refill FlushWAL: %v", err)
		}
		populated = true
	}
	refill()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx := i % batch
		if idx == 0 && i > 0 {
			b.StopTimer()
			refill()
			b.StartTimer()
		}
		if err := eng.FlushRun(ids[idx].RunID); err != nil {
			b.Fatalf("FlushRun: %v", err)
		}
	}
	b.StopTimer()
	reportOpsPerSec(b, b.N)
}

// BenchmarkTieredFlushAgedBatch64 measures coalesced batch flushing via
// FlushAgedRuns (64 hot ~2 KiB runs flushed in 1 Fdatasync).
func BenchmarkTieredFlushAgedBatch64(b *testing.B) {
	walFS, coldFS := makeTieredBenchStores(b)
	clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(128<<20),
		WithMaxRuns(65536),
		WithTombstoneTTL(time.Second),
		WithFlushAge(time.Second),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithWALDelay(2*time.Millisecond),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	b.Cleanup(func() { _ = eng.Close() })

	ctx := context.Background()
	rng := sim.NewRand(45_000)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	evt := []json.RawMessage{json.RawMessage(`{"name":"bench/tiered/flush-batch"}`)}
	payload := bytes.Repeat([]byte("b"), 2048)
	payload[0], payload[len(payload)-1] = '"', '"'

	const batch = 64
	ids := make([]statev2.ID, batch)
	populated := false

	refill := func() {
		if populated {
			for _, id := range ids {
				if err := eng.Delete(ctx, id); err != nil {
					b.Fatalf("refill Delete: %v", err)
				}
			}
			if err := eng.FlushTombstones(); err != nil {
				b.Fatalf("refill FlushTombstones: %v", err)
			}
		}
		clock.ms.Add(int64((consts.FunctionIdempotencyPeriod + time.Second) / time.Millisecond))
		for i := 0; i < batch; i++ {
			id := statev2.ID{
				RunID:      rng.NewULID(uint64(clock.NowMS())),
				FunctionID: fn,
				Tenant: statev2.Tenant{
					AppID:     app,
					EnvID:     env,
					AccountID: acct,
				},
			}
			if _, err := testCreate(ctx, eng, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID: id,
					Config: *statev2.InitConfig(&statev2.Config{
						FunctionVersion: 1,
						RequestVersion:  2,
					}),
				},
				Events: evt,
			}); err != nil {
				b.Fatalf("refill Create %d: %v", i, err)
			}
			if _, err := eng.SaveStep(ctx, id, "s1", payload, 0, ""); err != nil {
				b.Fatalf("refill SaveStep %d: %v", i, err)
			}
			ids[i] = id
		}
		if err := eng.FlushWAL(); err != nil {
			b.Fatalf("refill FlushWAL: %v", err)
		}
		// Age runs past flushAgeSec so FlushAgedRuns picks all 64 up.
		clock.ms.Add(2000)
		populated = true
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		refill()
		b.StartTimer()
		n, err := eng.FlushAgedRuns()
		if err != nil {
			b.Fatalf("FlushAgedRuns: %v", err)
		}
		if n != batch {
			b.Fatalf("FlushAgedRuns flushed %d, want %d", n, batch)
		}
	}
	b.StopTimer()
	if sec := b.Elapsed().Seconds(); sec > 0 {
		b.ReportMetric(float64(b.N*batch)/sec, "runs/s")
	}
}

// BenchmarkTieredColdLoadMetadata measures LoadMetadata on 1,000 cold (TierCold)
// runs (single 4 KiB Page 0 pread without full hydration).
func BenchmarkTieredColdLoadMetadata(b *testing.B) {
	walFS, coldFS := makeTieredBenchStores(b)
	clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(64<<20),
		WithMaxRuns(16384),
		WithFlushAge(time.Second),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithWALDelay(2*time.Millisecond),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	b.Cleanup(func() { _ = eng.Close() })

	ctx := context.Background()
	rng := sim.NewRand(50_000)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	evt := []json.RawMessage{json.RawMessage(`{"name":"bench/tiered/cold-md"}`)}
	payload := bytes.Repeat([]byte("c"), 512)
	payload[0], payload[len(payload)-1] = '"', '"'

	const numRuns = 1000
	ids := make([]statev2.ID, numRuns)
	for i := 0; i < numRuns; i++ {
		id := statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: fn,
			Tenant: statev2.Tenant{
				AppID:     app,
				EnvID:     env,
				AccountID: acct,
			},
		}
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: id,
				Config: *statev2.InitConfig(&statev2.Config{
					FunctionVersion: 1,
					RequestVersion:  2,
				}),
			},
			Events: evt,
		}); err != nil {
			b.Fatalf("Create %d: %v", i, err)
		}
		if _, err := eng.SaveStep(ctx, id, "s1", payload, 0, ""); err != nil {
			b.Fatalf("SaveStep %d: %v", i, err)
		}
		ids[i] = id
	}
	clock.ms.Add(2000)
	if n, err := eng.FlushAgedRuns(); err != nil || n != numRuns {
		b.Fatalf("FlushAgedRuns: n=%d err=%v, want %d", n, err, numRuns)
	}
	if got := eng.ResourceStats().AllocatedHotChunks; got != 0 {
		b.Fatalf("expected 0 hot chunks after flushing all runs, got %d", got)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := eng.LoadMetadata(ctx, ids[i%numRuns]); err != nil {
			b.Fatalf("LoadMetadata: %v", err)
		}
	}
	b.StopTimer()
	reportOpsPerSec(b, b.N)
}

// BenchmarkTieredColdLoadStepsWithIDs measures LoadStepsWithIDs (2 of 8 steps)
// across 200 cold (TierCold) runs on local disk.
func BenchmarkTieredColdLoadStepsWithIDs(b *testing.B) {
	walFS, coldFS := makeTieredBenchStores(b)
	clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(64<<20),
		WithMaxRuns(16384),
		WithFlushAge(time.Second),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithWALDelay(2*time.Millisecond),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	b.Cleanup(func() { _ = eng.Close() })

	ctx := context.Background()
	rng := sim.NewRand(60_000)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	evt := []json.RawMessage{json.RawMessage(`{"name":"bench/tiered/cold-steps"}`)}
	payload := bytes.Repeat([]byte("s"), 1024)
	payload[0], payload[len(payload)-1] = '"', '"'

	const (
		numRuns     = 200
		stepsPerRun = 8
	)
	stepIDs := make([]string, stepsPerRun)
	for s := 0; s < stepsPerRun; s++ {
		stepIDs[s] = fmt.Sprintf("s-%d", s)
	}

	ids := make([]statev2.ID, numRuns)
	for i := 0; i < numRuns; i++ {
		id := statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: fn,
			Tenant: statev2.Tenant{
				AppID:     app,
				EnvID:     env,
				AccountID: acct,
			},
		}
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: id,
				Config: *statev2.InitConfig(&statev2.Config{
					FunctionVersion: 1,
					RequestVersion:  2,
				}),
			},
			Events: evt,
		}); err != nil {
			b.Fatalf("Create %d: %v", i, err)
		}
		for s := 0; s < stepsPerRun; s++ {
			if _, err := eng.SaveStep(ctx, id, stepIDs[s], payload, 0, ""); err != nil {
				b.Fatalf("SaveStep %d/%d: %v", i, s, err)
			}
		}
		ids[i] = id
	}
	clock.ms.Add(2000)
	if n, err := eng.FlushAgedRuns(); err != nil || n != numRuns {
		b.Fatalf("FlushAgedRuns: n=%d err=%v, want %d", n, err, numRuns)
	}

	want := []string{"s-1", "s-6"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := eng.LoadStepsWithIDs(ctx, ids[i%numRuns], want)
		if err != nil {
			b.Fatalf("LoadStepsWithIDs: %v", err)
		}
		if len(got) != len(want) {
			b.Fatalf("LoadStepsWithIDs len = %d, want %d", len(got), len(want))
		}
	}
	b.StopTimer()
	reportOpsPerSec(b, b.N)
}

// BenchmarkTieredColdSaveStepDelta measures SaveStep wakeup on a TierCold run
// (TierCold -> TierColdWithHotDelta hot delta write).
func BenchmarkTieredColdSaveStepDelta(b *testing.B) {
	walFS, coldFS := makeTieredBenchStores(b)
	clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(128<<20),
		WithMaxRuns(65536),
		WithTombstoneTTL(time.Second),
		WithFlushAge(time.Second),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithWALDelay(2*time.Millisecond),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	b.Cleanup(func() { _ = eng.Close() })

	ctx := context.Background()
	rng := sim.NewRand(70_000)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	evt := []json.RawMessage{json.RawMessage(`{"name":"bench/tiered/cold-delta"}`)}
	basePayload := bytes.Repeat([]byte("b"), 1024)
	basePayload[0], basePayload[len(basePayload)-1] = '"', '"'
	deltaPayload := bytes.Repeat([]byte("d"), 1024)
	deltaPayload[0], deltaPayload[len(deltaPayload)-1] = '"', '"'

	const batch = 256
	ids := make([]statev2.ID, batch)
	populated := false

	refill := func() {
		if populated {
			for _, id := range ids {
				if err := eng.Delete(ctx, id); err != nil {
					b.Fatalf("refill Delete: %v", err)
				}
			}
			if err := eng.FlushTombstones(); err != nil {
				b.Fatalf("refill FlushTombstones: %v", err)
			}
		}
		clock.ms.Add(int64((consts.FunctionIdempotencyPeriod + time.Second) / time.Millisecond))
		for i := 0; i < batch; i++ {
			id := statev2.ID{
				RunID:      rng.NewULID(uint64(clock.NowMS())),
				FunctionID: fn,
				Tenant: statev2.Tenant{
					AppID:     app,
					EnvID:     env,
					AccountID: acct,
				},
			}
			if _, err := testCreate(ctx, eng, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID: id,
					Config: *statev2.InitConfig(&statev2.Config{
						FunctionVersion: 1,
						RequestVersion:  2,
					}),
				},
				Events: evt,
			}); err != nil {
				b.Fatalf("refill Create %d: %v", i, err)
			}
			if _, err := eng.SaveStep(ctx, id, "s-base", basePayload, 0, ""); err != nil {
				b.Fatalf("refill SaveStep %d: %v", i, err)
			}
			ids[i] = id
		}
		clock.ms.Add(2000)
		if n, err := eng.FlushAgedRuns(); err != nil || n != batch {
			b.Fatalf("refill FlushAgedRuns: n=%d err=%v, want %d", n, err, batch)
		}
		if err := eng.FlushWAL(); err != nil {
			b.Fatalf("refill FlushWAL: %v", err)
		}
		populated = true
	}
	refill()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx := i % batch
		if idx == 0 && i > 0 {
			b.StopTimer()
			refill()
			b.StartTimer()
		}
		if _, err := eng.SaveStep(ctx, ids[idx], "s-delta", deltaPayload, 0, ""); err != nil {
			b.Fatalf("SaveStep cold delta: %v", err)
		}
	}
	b.StopTimer()
	reportOpsPerSec(b, b.N)
}

// BenchmarkTieredCrashRecovery pre-populates 1,000 cold runs + 500 hot WAL runs
// (2 steps each), closes the engine, and benchmarks clean New(...) cold+WAL
// crash recovery latency on real local disk.
func BenchmarkTieredCrashRecovery(b *testing.B) {
	const (
		coldRuns = 1000
		hotRuns  = 500
	)

	walFS, coldFS := makeTieredBenchStores(b)
	clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(64<<20),
		WithMaxRuns(16384),
		WithFlushAge(time.Second),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithWALDelay(2*time.Millisecond),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		b.Fatalf("setup New: %v", err)
	}

	ctx := context.Background()
	rng := sim.NewRand(80_000)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	evt := []json.RawMessage{json.RawMessage(`{"name":"bench/tiered/recover"}`)}
	payload := bytes.Repeat([]byte("r"), 1024)
	payload[0], payload[len(payload)-1] = '"', '"'

	createWithTwoSteps := func() statev2.ID {
		id := statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: fn,
			Tenant: statev2.Tenant{
				AppID:     app,
				EnvID:     env,
				AccountID: acct,
			},
		}
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: id,
				Config: *statev2.InitConfig(&statev2.Config{
					FunctionVersion: 1,
					RequestVersion:  2,
				}),
			},
			Events: evt,
		}); err != nil {
			b.Fatalf("setup Create: %v", err)
		}
		if _, err := eng.SaveStep(ctx, id, "s1", payload, 0, ""); err != nil {
			b.Fatalf("setup SaveStep 1: %v", err)
		}
		if _, err := eng.SaveStep(ctx, id, "s2", payload, 0, ""); err != nil {
			b.Fatalf("setup SaveStep 2: %v", err)
		}
		return id
	}

	for i := 0; i < coldRuns; i++ {
		createWithTwoSteps()
	}
	clock.ms.Add(2000)
	if n, err := eng.FlushAgedRuns(); err != nil || n != coldRuns {
		b.Fatalf("setup FlushAgedRuns: n=%d err=%v, want %d", n, err, coldRuns)
	}
	for i := 0; i < hotRuns; i++ {
		createWithTwoSteps()
	}
	if err := eng.FlushWAL(); err != nil {
		b.Fatalf("setup FlushWAL: %v", err)
	}
	if err := eng.Close(); err != nil {
		b.Fatalf("setup Close: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.StopTimer()
	for i := 0; i < b.N; i++ {
		b.StartTimer()
		recovered, err := New(
			WithClock(clock),
			WithArenaBytes(64<<20),
			WithMaxRuns(16384),
			WithWALStore(walFS),
			WithColdStore(coldFS),
			WithWALDelay(2*time.Millisecond),

			WithKeyTTL(24*time.Hour),
			WithClaimTTL(24*time.Hour),
		)
		b.StopTimer()
		if err != nil {
			b.Fatalf("New (recover): %v", err)
		}
		if got := recovered.ResourceStats().LiveRuns; got != coldRuns+hotRuns {
			_ = recovered.Close()
			b.Fatalf("recovered LiveRuns = %d, want %d", got, coldRuns+hotRuns)
		}
		if err := recovered.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}
}

// BenchmarkTieredLatencyP999WithConcurrentDefrag measures a realistic mixed
// read/write workload (66% reads / 34% writes) at T_wal=0 and T_wal=2ms while
// cold DefragStep actively compacts and recycles sparse sealed cold blocks in
// the background, reporting ops/s, p50_us, p99_us, and p999_us.
func BenchmarkTieredLatencyP999WithConcurrentDefrag(b *testing.B) {
	cases := []struct {
		name     string
		walDelay time.Duration
	}{
		{name: "WALDelay0", walDelay: 0},
		{name: "WALDelay2ms", walDelay: 2 * time.Millisecond},
	}

	for _, tc := range cases {
		tc := tc
		b.Run(tc.name, func(b *testing.B) {
			walFS, coldFS := makeTieredBenchStores(b)
			clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))

			eng, err := New(
				WithClock(clock),
				WithArenaBytes(256<<20),
				WithMaxRuns(262144),
				WithTombstoneTTL(time.Second),
				WithFlushAge(time.Second),
				WithPreFault(true),
				WithWALStore(walFS, wal.WithSegmentBytes(32<<20)),
				WithColdStore(coldFS, cold.WithDefragMaxBytesPerSec(64<<20)),
				WithWALDelay(2*time.Millisecond),

				WithKeyTTL(24*time.Hour),
				WithClaimTTL(24*time.Hour),
			)
			if err != nil {
				b.Fatalf("New: %v", err)
			}
			b.Cleanup(func() { _ = eng.Close() })

			ctx := context.Background()
			setupRng := sim.NewRand(90_000)
			acct, env, app, fn := setupRng.NewUUID(), setupRng.NewUUID(), setupRng.NewUUID(), setupRng.NewUUID()
			evt := []json.RawMessage{json.RawMessage(`{"name":"bench/p999"}`)}
			stepPayload := bytes.Repeat([]byte("p"), 512)
			stepPayload[0], stepPayload[len(stepPayload)-1] = '"', '"'
			coldPayload := bytes.Repeat([]byte("c"), 32<<10)
			coldPayload[0], coldPayload[len(coldPayload)-1] = '"', '"'

			// Seed 4 sparse sealed cold blocks (~25% live) so background DefragStep
			// has substantial real cold compaction + recycling work.
			seedSparseColdBlocks := func(nBlocks int) {
				for blk := 0; blk < nBlocks; blk++ {
					var blkIDs []statev2.ID
					// ~100 runs x 32 KiB = ~3.2 MiB per sealed 4 MiB block.
					for i := 0; i < 100; i++ {
						id := statev2.ID{
							RunID:      setupRng.NewULID(uint64(clock.NowMS())),
							FunctionID: fn,
							Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
						}
						if _, err := testCreate(ctx, eng, statev2.CreateState{
							Metadata: statev2.Metadata{
								ID:     id,
								Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
							},
							Events: evt,
						}); err != nil {
							b.Fatalf("seed cold Create: %v", err)
						}
						if _, err := eng.SaveStep(ctx, id, "cold-s", coldPayload, 0, ""); err != nil {
							b.Fatalf("seed cold SaveStep: %v", err)
						}
						blkIDs = append(blkIDs, id)
					}
					clock.ms.Add(2000)
					if _, err := eng.FlushAgedRuns(); err != nil {
						b.Fatalf("seed FlushAgedRuns: %v", err)
					}
					// Delete 75% to make the block ~25% live (eligible for defrag).
					for i, id := range blkIDs {
						if i%4 != 0 {
							if err := eng.Delete(ctx, id); err != nil {
								b.Fatalf("seed Delete: %v", err)
							}
						}
					}
					if err := eng.FlushTombstones(); err != nil {
						b.Fatalf("seed FlushTombstones: %v", err)
					}
					if err := eng.SealActiveColdBlock(); err != nil {
						b.Fatalf("seed SealActiveColdBlock: %v", err)
					}
				}
			}
			seedSparseColdBlocks(4)

			// Seed 512 hot runs for the mixed 66% read / 34% write workload.
			const (
				numHotRuns  = 512
				stepsPerRun = 128
			)
			stepIDs := make([]string, stepsPerRun)
			for i := range stepIDs {
				stepIDs[i] = fmt.Sprintf("p-step-%04d", i)
			}
			slots := make([]tieredBenchRunSlot, numHotRuns)
			for i := 0; i < numHotRuns; i++ {
				id := statev2.ID{
					RunID:      setupRng.NewULID(uint64(clock.NowMS())),
					FunctionID: fn,
					Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
				}
				if _, err := testCreate(ctx, eng, statev2.CreateState{
					Metadata: statev2.Metadata{
						ID:     id,
						Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, RequestVersion: 2}),
					},
					Events: evt,
				}); err != nil {
					b.Fatalf("seed hot Create %d: %v", i, err)
				}
				slots[i].id = id
			}
			if err := eng.FlushWAL(); err != nil {
				b.Fatalf("setup FlushWAL: %v", err)
			}
			eng.SetWALDelay(tc.walDelay)

			// Start background concurrent cold DefragStep loop.
			defragStop := make(chan struct{})
			var defragWG sync.WaitGroup
			defragWG.Add(1)
			go func() {
				defer defragWG.Done()
				for {
					select {
					case <-defragStop:
						return
					default:
					}
					if _, err := eng.DefragStep(); err != nil {
						// No more eligible blocks right now; yield briefly.
						select {
						case <-defragStop:
							return
						case <-time.After(2 * time.Millisecond):
						}
					}
				}
			}()

			var (
				seq       atomic.Uint64
				workerSeq atomic.Uint64
				latMu     sync.Mutex
				allLatsNS []int64
			)

			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				wid := workerSeq.Add(1)
				rng := sim.NewRand(91_000 + wid)
				localLats := make([]int64, 0, 1024)

				for pb.Next() {
					n := seq.Add(1) - 1
					slot := &slots[n&(numHotRuns-1)]
					isRead := (n % 3) != 0 // 66.7% reads, 33.3% writes

					start := time.Now()
					if isRead {
						slot.mu.Lock()
						id := slot.id
						slot.mu.Unlock()
						if _, err := eng.LoadMetadata(ctx, id); err != nil && !errors.Is(err, statestore.ErrNotFound) {
							b.Errorf("LoadMetadata: %v", err)
							return
						}
					} else {
						slot.mu.Lock()
						if slot.steps == stepsPerRun {
							if err := eng.Delete(ctx, slot.id); err != nil {
								slot.mu.Unlock()
								b.Errorf("Delete rotate: %v", err)
								return
							}
							clock.ms.Add(200_000)
							slot.id.RunID = rng.NewULID(uint64(clock.NowMS()))
							if _, err := testCreate(ctx, eng, statev2.CreateState{
								Metadata: statev2.Metadata{
									ID:     slot.id,
									Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, RequestVersion: 2}),
								},
								Events: evt,
							}); err != nil {
								slot.mu.Unlock()
								b.Errorf("Create rotate: %v", err)
								return
							}
							slot.steps = 0
						}
						sid := stepIDs[slot.steps]
						slot.steps++
						id := slot.id
						slot.mu.Unlock()
						if _, err := eng.SaveStep(ctx, id, sid, stepPayload, 0, ""); err != nil && !errors.Is(err, statestore.ErrNotFound) {
							b.Errorf("SaveStep: %v", err)
							return
						}
					}
					localLats = append(localLats, time.Since(start).Nanoseconds())
				}

				latMu.Lock()
				allLatsNS = append(allLatsNS, localLats...)
				latMu.Unlock()
			})
			b.StopTimer()
			close(defragStop)
			defragWG.Wait()

			reportOpsPerSec(b, b.N)
			if len(allLatsNS) > 0 {
				sort.Slice(allLatsNS, func(i, j int) bool { return allLatsNS[i] < allLatsNS[j] })
				pct := func(p float64) float64 {
					idx := int(float64(len(allLatsNS)-1) * p)
					return float64(allLatsNS[idx]) / 1000.0
				}
				b.ReportMetric(pct(0.50), "p50_us")
				b.ReportMetric(pct(0.99), "p99_us")
				b.ReportMetric(pct(0.999), "p999_us")
			}
		})
	}
}
