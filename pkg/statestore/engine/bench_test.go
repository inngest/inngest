package engine

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/oklog/ulid/v2"
)

// atomicBenchClock is a lock-free sys.Clock for parallel benchmarks that lets
// high-throughput Create+Delete loops advance virtual time smoothly so 24h
// fail-closed idemStore entries expire naturally via O(1) FIFO sweeping.
type atomicBenchClock struct {
	*sys.RealClock
	ms atomic.Int64
}

var _ sys.Clock = (*atomicBenchClock)(nil)

func newAtomicBenchClock(start time.Time) *atomicBenchClock {
	c := &atomicBenchClock{RealClock: sys.NewRealClock()}
	c.ms.Store(start.UnixMilli())
	return c
}

func (c *atomicBenchClock) NowMS() int64 { return c.ms.Load() }

func (c *atomicBenchClock) Now() time.Time { return time.UnixMilli(c.ms.Load()).UTC() }

var benchMetaBody = []byte(`{"fn":"00000000-0000-0000-0000-000000000001","fv":1,"sp":"0123456789abcdef"}`)

func makeBenchCreateReq(id ulid.ULID, acct, fn uuid.UUID, key string, events [][]byte) statestore.CreateRecordReq {
	return statestore.CreateRecordReq{
		ID: id,
		Meta: statestore.RecordMeta{
			ID:         id,
			Body:       benchMetaBody,
			AuxVersion: 2,
		},
		Events: events,
		Keys:   testKeysGeneric(id, acct, fn, key),
	}
}

// TestOffHeapGCProof proves that:
//  1. Storing tens of megabytes of live runs inside Engine's off-heap mmap arena
//     keeps Go's runtime.MemStats.HeapAlloc tiny.
//  2. Running 50,000 Create + AcquireLease + Delete cycles (mix of explicit
//     and implicit idempotency keys) grows Go's HeapAlloc by < 2 MiB, proving
//     idemStore and claimStore hold zero per-entry Go heap pointers.
func TestOffHeapGCProof(t *testing.T) {
	t.Run("LiveRunsOffHeap", func(t *testing.T) {
		clock := sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(12345)

		eng, err := New(
			WithClock(clock),
			WithArenaBytes(192<<20),
			WithMaxRuns(16384),
			WithKeyTTL(24*time.Hour),
			WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		ctx := context.Background()
		acct := rng.NewUUID()
		fn := rng.NewUUID()

		// Insert 1,500 live runs, each with ~32 KB of step payloads = ~48 MiB of live run data off-heap.
		const (
			numRuns      = 1500
			stepsPerRun  = 8
			stepBodySize = 4096
		)
		payload := bytes.Repeat([]byte("x"), stepBodySize)
		payload[0], payload[len(payload)-1] = '"', '"'
		evts := [][]byte{[]byte(`{"name":"gc/proof"}`)}

		ids := make([]ulid.ULID, 0, numRuns)
		for i := 0; i < numRuns; i++ {
			id := rng.NewULID(uint64(clock.NowMS()))
			if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evts)); err != nil {
				t.Fatalf("Create %d: %v", i, err)
			}
			for s := 0; s < stepsPerRun; s++ {
				if _, err := engAppendItem(ctx, eng, id, fmt.Sprintf("s-%d", s), payload, 0); err != nil {
					t.Fatalf("AppendItem %d/%d: %v", i, s, err)
				}
			}
			ids = append(ids, id)
		}

		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)

		offHeapMB := float64(eng.SlabStats().AllocatedBytes) / (1 << 20)
		var heapGrowthMB float64
		if after.HeapAlloc > before.HeapAlloc {
			heapGrowthMB = float64(after.HeapAlloc-before.HeapAlloc) / (1 << 20)
		}

		t.Logf("live runs=%d off-heap allocated=%.1f MiB, Go HeapAlloc delta=%.2f MiB (before=%.2f MiB, after=%.2f MiB)",
			eng.ResourceStats().LiveRuns, offHeapMB, heapGrowthMB,
			float64(before.HeapAlloc)/(1<<20), float64(after.HeapAlloc)/(1<<20))

		if offHeapMB < 40 {
			t.Fatalf("expected >=40 MiB off-heap data, got %.1f MiB", offHeapMB)
		}
		if heapGrowthMB > 8.0 {
			t.Fatalf("Go HeapAlloc grew by %.2f MiB for %.1f MiB of runs; expected < 8 MiB", heapGrowthMB, offHeapMB)
		}

		for _, id := range ids {
			if err := engDelete(ctx, eng, id); err != nil {
				t.Fatalf("Delete: %v", err)
			}
		}
		if err := sim.VerifyConservation(eng); err != nil {
			t.Fatalf("VerifyConservation: %v", err)
		}
	})

	t.Run("HighChurn50KCyclesOffHeap", func(t *testing.T) {
		clock := sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(54321)

		eng, err := New(
			WithClock(clock),
			WithArenaBytes(32<<20),
			WithMaxRuns(16384),
			WithMaxIdemEntries(131072),
			WithMaxClaimEntries(131072),
			WithTombstoneTTL(time.Second),
			WithKeyTTL(24*time.Hour),
			WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		ctx := context.Background()
		acct := rng.NewUUID()
		fn := rng.NewUUID()
		evt := [][]byte{[]byte(`{"name":"gc/churn"}`)}

		// Warm up reusable Go runtime caches before taking baseline measurement.
		for i := 0; i < 256; i++ {
			id := rng.NewULID(uint64(clock.NowMS()))
			key := fmt.Sprintf("warm-%d", i)
			if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, key, evt)); err != nil {
				t.Fatalf("warmup Create %d: %v", i, err)
			}
			if _, err := eng.AcquireLease(ctx, testClaimKey128(acct, fn, id, key)); err != nil {
				t.Fatalf("warmup AcquireLease %d: %v", i, err)
			}
			if err := engDelete(ctx, eng, id); err != nil {
				t.Fatalf("warmup Delete %d: %v", i, err)
			}
		}

		runtime.GC()
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		const cycles = 50000
		for i := 0; i < cycles; i++ {
			if i%5000 == 0 {
				clock.Advance(2 * time.Second)
			}
			id := rng.NewULID(uint64(clock.NowMS()))
			idemKey := ""
			if i%2 == 0 {
				idemKey = fmt.Sprintf("churn-k-%d", i)
			}
			if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, idemKey, evt)); err != nil {
				t.Fatalf("Create %d: %v", i, err)
			}
			lease, err := eng.AcquireLease(ctx, testClaimKey128(acct, fn, id, idemKey))
			if err != nil || !lease.Acquired {
				t.Fatalf("AcquireLease %d = (%v, %v), want (true, nil)", i, lease.Acquired, err)
			}
			if err := engDelete(ctx, eng, id); err != nil {
				t.Fatalf("Delete %d: %v", i, err)
			}
		}

		runtime.GC()
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)

		var heapDeltaBytes int64
		if after.HeapAlloc > before.HeapAlloc {
			heapDeltaBytes = int64(after.HeapAlloc - before.HeapAlloc)
		}
		heapDeltaMB := float64(heapDeltaBytes) / (1 << 20)
		t.Logf("50k Create+AcquireLease+Delete cycles: Go HeapAlloc delta=%.3f MiB (before=%.2f MiB, after=%.2f MiB)",
			heapDeltaMB, float64(before.HeapAlloc)/(1<<20), float64(after.HeapAlloc)/(1<<20))

		if heapDeltaBytes >= 2<<20 {
			t.Fatalf("Go HeapAlloc grew by %.3f MiB across %d cycles; expected < 2 MiB", heapDeltaMB, cycles)
		}
		if err := sim.VerifyConservation(eng); err != nil {
			t.Fatalf("VerifyConservation: %v", err)
		}
	})
}

func makeBenchEngine(b *testing.B) (*Engine, *sim.SimClock, *sim.Rand) {
	b.Helper()
	clock := sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(999)
	eng, err := New(
		WithClock(clock),
		WithArenaBytes(128<<20),
		WithMaxRuns(131072),
		WithPreFault(true),
		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	b.Cleanup(func() { _ = eng.Close() })
	return eng, clock, rng
}

func BenchmarkEngineCreate(b *testing.B) {
	eng, clock, rng := makeBenchEngine(b)
	ctx := context.Background()
	evt := [][]byte{[]byte(`{"name":"bench/evt","data":{"user":"u1","n":42}}`)}
	acct, fn := rng.NewUUID(), rng.NewUUID()

	const batch = 2048
	live := make([]ulid.ULID, 0, batch)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if len(live) == batch {
			b.StopTimer()
			for _, id := range live {
				_ = engDelete(ctx, eng, id)
			}
			live = live[:0]
			clock.Advance(testDefaultKeyTTL + time.Second)
			b.StartTimer()
		}
		id := rng.NewULID(uint64(clock.NowMS()))
		if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evt)); err != nil {
			b.Fatalf("CreateRecord: %v", err)
		}
		live = append(live, id)
	}
}

func BenchmarkEngineSaveStep(b *testing.B) {
	eng, clock, rng := makeBenchEngine(b)
	ctx := context.Background()
	acct, fn := rng.NewUUID(), rng.NewUUID()
	evts := [][]byte{[]byte(`{"name":"bench/step"}`)}
	id := rng.NewULID(uint64(clock.NowMS()))
	if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evts)); err != nil {
		b.Fatalf("CreateRecord: %v", err)
	}
	payload := bytes.Repeat([]byte("a"), 1024)
	payload[0], payload[len(payload)-1] = '"', '"'

	stepIDs := make([]string, 4096)
	for i := range stepIDs {
		stepIDs[i] = fmt.Sprintf("step-%05d", i)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx := i & 4095
		if idx == 0 && i > 0 {
			b.StopTimer()
			_ = engDelete(ctx, eng, id)
			clock.Advance(testDefaultKeyTTL + time.Second)
			id = rng.NewULID(uint64(clock.NowMS()))
			if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evts)); err != nil {
				b.Fatalf("Create rotate: %v", err)
			}
			b.StartTimer()
		}
		if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{ID: id, ItemID: stepIDs[idx], Data: payload}); err != nil {
			b.Fatalf("AppendItem: %v", err)
		}
	}
}

func BenchmarkEngineLoadMetadata(b *testing.B) {
	eng, clock, rng := makeBenchEngine(b)
	ctx := context.Background()
	acct, fn := rng.NewUUID(), rng.NewUUID()
	id := rng.NewULID(uint64(clock.NowMS()))
	_, _ = eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", [][]byte{[]byte(`{"name":"bench/md"}`)}))
	for i := 0; i < 10; i++ {
		_, _ = eng.AppendItem(ctx, statestore.AppendItemReq{ID: id, ItemID: fmt.Sprintf("s-%d", i), Data: []byte(`{"data":"ok"}`)})
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := eng.LoadSections(ctx, id, statestore.SectionMeta|statestore.SectionOrder); err != nil {
			b.Fatalf("LoadSections: %v", err)
		}
	}
}

func BenchmarkEngineLoadSteps(b *testing.B) {
	eng, clock, rng := makeBenchEngine(b)
	ctx := context.Background()
	acct, fn := rng.NewUUID(), rng.NewUUID()
	id := rng.NewULID(uint64(clock.NowMS()))
	_, _ = eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", [][]byte{[]byte(`{"name":"bench/ls"}`)}))
	payload := bytes.Repeat([]byte("b"), 1024)
	payload[0], payload[len(payload)-1] = '"', '"'
	for i := 0; i < 20; i++ {
		_, _ = eng.AppendItem(ctx, statestore.AppendItemReq{ID: id, ItemID: fmt.Sprintf("s-%02d", i), Data: payload})
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := eng.LoadSections(ctx, id, statestore.SectionItems); err != nil {
			b.Fatalf("LoadSections(items): %v", err)
		}
	}
}

func BenchmarkEngineLoadStepsWithIDs(b *testing.B) {
	eng, clock, rng := makeBenchEngine(b)
	ctx := context.Background()
	acct, fn := rng.NewUUID(), rng.NewUUID()
	id := rng.NewULID(uint64(clock.NowMS()))
	_, _ = eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", [][]byte{[]byte(`{"name":"bench/lswi"}`)}))
	payload := bytes.Repeat([]byte("c"), 1024)
	payload[0], payload[len(payload)-1] = '"', '"'
	for i := 0; i < 100; i++ {
		_, _ = eng.AppendItem(ctx, statestore.AppendItemReq{ID: id, ItemID: fmt.Sprintf("s-%03d", i), Data: payload})
	}
	want := []string{"s-005", "s-050", "s-099"}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := eng.LoadItemsByID(ctx, id, want); err != nil {
			b.Fatalf("LoadItemsByID: %v", err)
		}
	}
}

func BenchmarkEngineDelete(b *testing.B) {
	eng, clock, rng := makeBenchEngine(b)
	ctx := context.Background()
	evt := [][]byte{[]byte(`{"name":"bench/del"}`)}
	acct, fn := rng.NewUUID(), rng.NewUUID()

	const batch = 1024
	ids := make([]ulid.ULID, batch)
	refill := func() {
		clock.Advance(testDefaultKeyTTL + time.Second)
		for i := 0; i < batch; i++ {
			id := rng.NewULID(uint64(clock.NowMS()))
			ids[i] = id
			if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evt)); err != nil {
				b.Fatalf("refill Create: %v", err)
			}
			if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{ID: id, ItemID: "s1", Data: []byte(`{"data":"ok"}`)}); err != nil {
				b.Fatalf("refill AppendItem: %v", err)
			}
		}
	}
	refill()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx := i % batch
		if idx == 0 && i > 0 {
			b.StopTimer()
			refill()
			b.StartTimer()
		}
		if err := engDelete(ctx, eng, ids[idx]); err != nil {
			b.Fatalf("Delete: %v", err)
		}
	}
}

// BenchmarkEngineDeleteLargeBody64KiB verifies that Delete stays fast even with
// a 64 KiB RecordMeta.Body (multi-chunk MetaAux) because keys-first MetaAux
// reads only chunk 0 to extract idempotency keys.
func BenchmarkEngineDeleteLargeBody64KiB(b *testing.B) {
	eng, clock, rng := makeBenchEngine(b)
	ctx := context.Background()
	evt := [][]byte{[]byte(`{"name":"bench/del64k"}`)}
	acct, fn := rng.NewUUID(), rng.NewUUID()
	largeBody := bytes.Repeat([]byte("A"), 64<<10)

	const batch = 256
	ids := make([]ulid.ULID, batch)
	refill := func() {
		clock.Advance(testDefaultKeyTTL + time.Second)
		for i := 0; i < batch; i++ {
			id := rng.NewULID(uint64(clock.NowMS()))
			ids[i] = id
			req := statestore.CreateRecordReq{
				ID: id,
				Meta: statestore.RecordMeta{
					ID:         id,
					Body:       largeBody,
					AuxVersion: 2,
				},
				Events: evt,
				Keys:   testKeysGeneric(id, acct, fn, fmt.Sprintf("del64k-%d", i)),
			}
			if _, err := eng.CreateRecord(ctx, req); err != nil {
				b.Fatalf("refill Create: %v", err)
			}
		}
	}
	refill()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx := i % batch
		if idx == 0 && i > 0 {
			b.StopTimer()
			refill()
			b.StartTimer()
		}
		if err := engDelete(ctx, eng, ids[idx]); err != nil {
			b.Fatalf("Delete: %v", err)
		}
	}
}

func BenchmarkEngineMixedLifecycle(b *testing.B) {
	eng, clock, rng := makeBenchEngine(b)
	ctx := context.Background()
	evt := [][]byte{[]byte(`{"name":"bench/mix","v":1}`)}
	payload := bytes.Repeat([]byte("m"), 512)
	payload[0], payload[len(payload)-1] = '"', '"'
	acct, fn := rng.NewUUID(), rng.NewUUID()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i > 0 && i&4095 == 0 {
			b.StopTimer()
			clock.Advance(testDefaultKeyTTL + time.Second)
			b.StartTimer()
		}
		id := rng.NewULID(uint64(clock.NowMS()))
		if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evt)); err != nil {
			b.Fatalf("Create: %v", err)
		}
		if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{ID: id, ItemID: "s1", Data: payload}); err != nil {
			b.Fatalf("AppendItem 1: %v", err)
		}
		if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{ID: id, ItemID: "s2", Data: payload}); err != nil {
			b.Fatalf("AppendItem 2: %v", err)
		}
		if _, err := eng.LoadSections(ctx, id, statestore.SectionMeta|statestore.SectionOrder); err != nil {
			b.Fatalf("LoadSections: %v", err)
		}
		if _, err := eng.LoadItemsByID(ctx, id, []string{"s2"}); err != nil {
			b.Fatalf("LoadItemsByID: %v", err)
		}
		if err := engDelete(ctx, eng, id); err != nil {
			b.Fatalf("Delete: %v", err)
		}
	}
}

func makeParallelBenchEngine(b *testing.B) (*Engine, *atomicBenchClock) {
	b.Helper()
	clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
	eng, err := New(
		WithClock(clock),
		WithArenaBytes(256<<20),
		WithMaxRuns(262144),
		WithTombstoneTTL(time.Second),
		WithPreFault(true),
		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	b.Cleanup(func() { _ = eng.Close() })
	return eng, clock
}

func BenchmarkEngineCreateParallel(b *testing.B) {
	eng, clock := makeParallelBenchEngine(b)
	ctx := context.Background()
	evt := [][]byte{[]byte(`{"name":"bench/evt","data":{"user":"u1","n":42}}`)}
	var workerSeq atomic.Uint64

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		wid := workerSeq.Add(1)
		rng := sim.NewRand(1000 + wid)
		acct, fn := rng.NewUUID(), rng.NewUUID()
		const ringSize = 64
		var ring [ringSize]ulid.ULID
		var used [ringSize]bool
		idx := 0
		ops := 0

		for pb.Next() {
			if ops&63 == 0 {
				// Advance virtual clock ~200s every 64 ops so 24h fail-closed
				// idemStore entries expire steadily via O(1) FIFO sweeps.
				clock.ms.Add(200_000)
			}
			ops++
			if used[idx] {
				if err := engDelete(ctx, eng, ring[idx]); err != nil {
					b.Errorf("Delete: %v", err)
					return
				}
			}
			id := rng.NewULID(uint64(clock.NowMS()))
			if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evt)); err != nil {
				b.Errorf("Create: %v", err)
				return
			}
			ring[idx] = id
			used[idx] = true
			idx = (idx + 1) & (ringSize - 1)
		}
	})
}

func BenchmarkEngineSaveStepParallel(b *testing.B) {
	eng, clock := makeParallelBenchEngine(b)
	ctx := context.Background()
	evt := [][]byte{[]byte(`{"name":"bench/step"}`)}
	payload := bytes.Repeat([]byte("a"), 1024)
	payload[0], payload[len(payload)-1] = '"', '"'

	const stepsPerRun = 2048
	stepIDs := make([]string, stepsPerRun)
	for i := range stepIDs {
		stepIDs[i] = fmt.Sprintf("step-%05d", i)
	}
	var workerSeq atomic.Uint64

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		wid := workerSeq.Add(1)
		rng := sim.NewRand(2000 + wid)
		acct, fn := rng.NewUUID(), rng.NewUUID()
		id := rng.NewULID(uint64(clock.NowMS()))
		if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evt)); err != nil {
			b.Errorf("Create: %v", err)
			return
		}

		i := 0
		for pb.Next() {
			idx := i & (stepsPerRun - 1)
			if idx == 0 && i > 0 {
				_ = engDelete(ctx, eng, id)
				clock.ms.Add(200_000)
				id = rng.NewULID(uint64(clock.NowMS()))
				if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evt)); err != nil {
					b.Errorf("Create rotate: %v", err)
					return
				}
			}
			if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{ID: id, ItemID: stepIDs[idx], Data: payload}); err != nil {
				b.Errorf("AppendItem: %v", err)
				return
			}
			i++
		}
	})
}

func BenchmarkEngineMixedLifecycleParallel(b *testing.B) {
	eng, clock := makeParallelBenchEngine(b)
	ctx := context.Background()
	evt := [][]byte{[]byte(`{"name":"bench/mix","v":1}`)}
	payload := bytes.Repeat([]byte("m"), 512)
	payload[0], payload[len(payload)-1] = '"', '"'
	want := []string{"s2"}
	var workerSeq atomic.Uint64

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		wid := workerSeq.Add(1)
		rng := sim.NewRand(3000 + wid)
		acct, fn := rng.NewUUID(), rng.NewUUID()

		ops := 0
		for pb.Next() {
			if ops&63 == 0 {
				clock.ms.Add(200_000)
			}
			ops++
			id := rng.NewULID(uint64(clock.NowMS()))
			if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evt)); err != nil {
				b.Errorf("Create: %v", err)
				return
			}
			if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{ID: id, ItemID: "s1", Data: payload}); err != nil {
				b.Errorf("AppendItem 1: %v", err)
				return
			}
			if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{ID: id, ItemID: "s2", Data: payload}); err != nil {
				b.Errorf("AppendItem 2: %v", err)
				return
			}
			if _, err := eng.LoadSections(ctx, id, statestore.SectionMeta|statestore.SectionOrder); err != nil {
				b.Errorf("LoadSections: %v", err)
				return
			}
			if _, err := eng.LoadItemsByID(ctx, id, want); err != nil {
				b.Errorf("LoadItemsByID: %v", err)
				return
			}
			if err := engDelete(ctx, eng, id); err != nil {
				b.Errorf("Delete: %v", err)
				return
			}
		}
	})
}
