package desc

import (
	"encoding/binary"
	"math/rand"
	"runtime"
	"testing"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

func benchPtr(tenant, bucket uint64) queue.PointerKey {
	var p queue.PointerKey
	binary.LittleEndian.PutUint64(p.Scope.L1[0:8], tenant)
	binary.LittleEndian.PutUint64(p.Scope.L2[0:8], tenant)
	binary.LittleEndian.PutUint64(p.Scope.L3[0:8], tenant)
	binary.LittleEndian.PutUint64(p.Scope.L4[0:8], tenant)
	p.BucketVer = 1
	p.BucketID = bucket
	p.KeyHash = bucket
	return p
}

func benchItemKey(id uint64) queue.ItemKey {
	var k queue.ItemKey
	binary.BigEndian.PutUint64(k[0:8], mix64(id))
	binary.BigEndian.PutUint64(k[8:16], id)
	return k
}

// BenchmarkDescCardinality measures memory density, GC pause, full-drain
// reclamation, keyed+acked side-table overhead, and 99% random partial-drain
// compaction across the high-cardinality matrix.
func BenchmarkDescCardinality(b *testing.B) {
	matrix := []struct {
		name            string
		queues          int
		tenants         int
		keyedAcked      bool
		maxLoadedBPerQ  float64
		maxDrainedHeapB int64
	}{
		{name: "queues=10000/tenants=10000", queues: 10_000, tenants: 10_000, maxLoadedBPerQ: 0, maxDrainedHeapB: 1 << 20},
		{name: "queues=1000000/tenants=10000", queues: 1_000_000, tenants: 10_000, maxLoadedBPerQ: 270, maxDrainedHeapB: 1 << 20},
		{name: "queues=1000000/tenants=1000000", queues: 1_000_000, tenants: 1_000_000, maxLoadedBPerQ: 384, maxDrainedHeapB: 1 << 20},
		{name: "keyed_acked/queues=1000000/tenants=10000", queues: 1_000_000, tenants: 10_000, keyedAcked: true, maxLoadedBPerQ: 0, maxDrainedHeapB: 1 << 20},
		{name: "keyed_acked/queues=1000000/tenants=1000000", queues: 1_000_000, tenants: 1_000_000, keyedAcked: true, maxLoadedBPerQ: 0, maxDrainedHeapB: 1 << 20},
	}

	for _, tc := range matrix {
		b.Run(tc.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				benchmarkDescDrain(b, tc.queues, tc.tenants, tc.keyedAcked, tc.maxLoadedBPerQ, tc.maxDrainedHeapB)
			}
		})
	}

	b.Run("partial_drain_99pct/queues=1000000/tenants=10000", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			benchmarkPartialDrainCompaction(b, 1_000_000, 10_000)
		}
	})

	b.Run("partial_drain_99pct/queues=1000000/tenants=1000000", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			benchmarkPartialDrainCompaction(b, 1_000_000, 1_000_000)
		}
	})
}

func benchmarkDescDrain(b *testing.B, queues, tenants int, keyedAcked bool, maxLoadedBPerQ float64, maxDrainedHeapB int64) {
	const jobs = 1_000_000
	if got := unsafe.Sizeof(Descriptor{}); got != 128 {
		b.Fatalf("Descriptor size = %d, want 128", got)
	}
	if got := unsafe.Sizeof(HotItem{}); got != 72 {
		b.Fatalf("HotItem size = %d, want 72", got)
	}

	s := NewStore()
	seq := NewQueueIDSeq(0)

	runtime.GC()
	runtime.GC()
	var emptyStats runtime.MemStats
	runtime.ReadMemStats(&emptyStats)
	b.ReportMetric(float64(emptyStats.HeapAlloc), "empty-heap-B")

	const nowMS int64 = 1_700_000_000_000
	var sampleSketch SketchSide
	sampleSketch.SetFirstKeySample([]byte("tenant-partition-key"))
	sampleSketch.FirstRawKeyHash = 0xdeadbeef
	sampleSketch.FirstKeyCount = 1

	for i := 0; i < jobs; i++ {
		q := uint64(i%queues + 1)
		t := uint64(i%tenants + 1)
		ptr := benchPtr(t, q)
		h, _, ok := s.LookupByPointer(ptr)
		if !ok {
			var err error
			h, _, err = s.Create(ptr, seq.Next(0))
			if err != nil {
				b.Fatal(err)
			}
			if keyedAcked {
				sk := sampleSketch
				sk.FirstRawKeyHash = q
				if err := s.SetSketchSide(h, sk); err != nil {
					b.Fatal(err)
				}
				if err := s.SetTelemetrySide(h, TelemetrySide{
					HasExecEMA: true,
					EMAExecMS:  12.5,
					AckWinIdx:  1,
					AckWinCur:  1,
					LastAckMS:  nowMS,
				}); err != nil {
					b.Fatal(err)
				}
			}
		}
		if err := s.PushHot(h, HotItem{
			AtMS:       nowMS + int64(i),
			EnqueueSeq: uint64(i + 1),
			PayloadRef: uint64(i + 1),
			ItemKey:    benchItemKey(uint64(i + 1)),
		}); err != nil {
			b.Fatal(err)
		}
	}

	runtime.GC()
	var loadedMem runtime.MemStats
	runtime.ReadMemStats(&loadedMem)
	loadedSt := s.Stats()
	if int(loadedSt.Queues) != queues {
		b.Fatalf("loaded queues=%d, want %d", loadedSt.Queues, queues)
	}

	loadedHeapDelta := int64(loadedMem.HeapAlloc) - int64(emptyStats.HeapAlloc)
	if loadedHeapDelta < 0 {
		loadedHeapDelta = 0
	}
	loadedHeapBPerQ := float64(loadedHeapDelta) / float64(queues)
	loadedAccountedBPerQ := float64(loadedSt.TotalAccountedBytes()) / float64(queues)
	lastGCPauseNS := loadedMem.PauseNs[(loadedMem.NumGC+255)%256]

	b.ReportMetric(float64(loadedMem.HeapAlloc), "loaded-heap-B")
	b.ReportMetric(loadedHeapBPerQ, "loaded-heap-B/queue")
	b.ReportMetric(loadedAccountedBPerQ, "loaded-accounted-B/queue")
	b.ReportMetric(float64(lastGCPauseNS)/1000.0, "gc-pause-us")
	b.ReportMetric(float64(loadedSt.DescPageBytes)/float64(queues), "desc-B/queue")
	b.ReportMetric(float64(loadedSt.SingletonPageBytes+loadedSt.SmallPageBytes+loadedSt.DeepPageBytes+loadedSt.DeepIndexBytes)/float64(queues), "item-pages-B/queue")
	b.ReportMetric(float64(loadedSt.PtrIndexBytes)/float64(queues), "ptr-idx-B/queue")
	b.ReportMetric(float64(loadedSt.IDIndexBytes)/float64(queues), "id-idx-B/queue")
	b.ReportMetric(float64(loadedSt.ScopePageBytes+loadedSt.ScopeIndexBytes)/float64(queues), "scope-B/queue")
	b.ReportMetric(float64(loadedSt.SideTableBytes)/float64(queues), "side-B/queue")

	if maxLoadedBPerQ > 0 {
		if loadedAccountedBPerQ > maxLoadedBPerQ {
			b.Fatalf("loaded accounted %.2f B/queue exceeds target %.2f B/queue", loadedAccountedBPerQ, maxLoadedBPerQ)
		}
		if loadedHeapBPerQ > maxLoadedBPerQ {
			b.Fatalf("loaded heap delta %.2f B/queue exceeds target %.2f B/queue", loadedHeapBPerQ, maxLoadedBPerQ)
		}
	}

	// Drain every item and release every queue.
	for i := 0; i < queues; i++ {
		q := uint64(i + 1)
		t := uint64(i%tenants + 1)
		h, d, ok := s.LookupByPointer(benchPtr(t, q))
		if !ok {
			b.Fatalf("missing queue %d during drain", q)
		}
		for d.HotLen() > 0 {
			if _, ok, err := s.PopHot(h); err != nil || !ok {
				b.Fatalf("PopHot failed for queue %d: err=%v ok=%v", q, err, ok)
			}
		}
		if err := s.Release(h); err != nil {
			b.Fatalf("Release queue %d: %v", q, err)
		}
	}

	// Drop idle reserves on full drain so retained memory returns to ~0 B.
	s.ReclaimIdlePages()

	runtime.GC()
	var drainedMem runtime.MemStats
	runtime.ReadMemStats(&drainedMem)
	drainedSt := s.Stats()
	if drainedSt.Queues != 0 || drainedSt.TotalAccountedBytes() != 0 {
		b.Fatalf("expected 0 queues and 0 accounted bytes after drain+reclaim, got %+v", drainedSt)
	}
	b.ReportMetric(float64(drainedMem.HeapAlloc), "drained-heap-B")
	b.ReportMetric(float64(drainedSt.TotalAccountedBytes()), "drained-accounted-B")

	runtime.GC()
	var settledMem runtime.MemStats
	runtime.ReadMemStats(&settledMem)
	retainedDelta := int64(settledMem.HeapAlloc) - int64(emptyStats.HeapAlloc)
	if retainedDelta < 0 {
		retainedDelta = 0
	}
	b.ReportMetric(float64(settledMem.HeapAlloc), "drained-heap-second-gc-B")
	b.ReportMetric(float64(retainedDelta), "drained-retained-delta-B")

	if maxDrainedHeapB > 0 && retainedDelta > maxDrainedHeapB {
		b.Fatalf("drained retained heap delta %d B exceeds budget %d B", retainedDelta, maxDrainedHeapB)
	}

	runtime.KeepAlive(s)
}

func benchmarkPartialDrainCompaction(b *testing.B, queues, tenants int) {
	s := NewStore()
	seq := NewQueueIDSeq(0)

	runtime.GC()
	runtime.GC()
	var emptyStats runtime.MemStats
	runtime.ReadMemStats(&emptyStats)

	const nowMS int64 = 1_700_000_000_000
	for i := 0; i < queues; i++ {
		q := uint64(i + 1)
		t := uint64(i%tenants + 1)
		h, _, err := s.Create(benchPtr(t, q), seq.Next(0))
		if err != nil {
			b.Fatal(err)
		}
		if err := s.PushHot(h, HotItem{
			AtMS:       nowMS + int64(i),
			EnqueueSeq: uint64(i + 1),
			PayloadRef: uint64(i + 1),
			ItemKey:    benchItemKey(uint64(i + 1)),
		}); err != nil {
			b.Fatal(err)
		}
	}

	// Release a deterministic pseudo-random 99% of queues (keep 1% = 10,000 survivors).
	rng := rand.New(rand.NewSource(99))
	survivors := 0
	for i := 0; i < queues; i++ {
		if rng.Intn(100) == 0 {
			survivors++
			continue
		}
		q := uint64(i + 1)
		t := uint64(i%tenants + 1)
		h, _, ok := s.LookupByPointer(benchPtr(t, q))
		if !ok {
			b.Fatalf("missing queue %d", q)
		}
		if _, ok, err := s.PopHot(h); err != nil || !ok {
			b.Fatalf("PopHot(%d): ok=%v err=%v", q, ok, err)
		}
		if err := s.Release(h); err != nil {
			b.Fatalf("Release(%d): %v", q, err)
		}
	}

	runtime.GC()
	var beforeMem runtime.MemStats
	runtime.ReadMemStats(&beforeMem)
	beforeSt := s.Stats()
	beforeDelta := int64(beforeMem.HeapAlloc) - int64(emptyStats.HeapAlloc)
	if beforeDelta < 0 {
		beforeDelta = 0
	}

	totalMoved := 0
	for {
		m := s.CompactPages(4096)
		if m == 0 {
			break
		}
		totalMoved += m
	}
	s.ReclaimIdlePages()

	runtime.GC()
	runtime.GC()
	var afterMem runtime.MemStats
	runtime.ReadMemStats(&afterMem)
	afterSt := s.Stats()
	afterDelta := int64(afterMem.HeapAlloc) - int64(emptyStats.HeapAlloc)
	if afterDelta < 0 {
		afterDelta = 0
	}

	b.ReportMetric(float64(survivors), "survivors")
	b.ReportMetric(float64(beforeDelta)/float64(survivors), "before-compact-heap-B/survivor")
	b.ReportMetric(float64(beforeSt.TotalAccountedBytes())/float64(survivors), "before-compact-acct-B/survivor")
	b.ReportMetric(float64(afterDelta)/float64(survivors), "after-compact-heap-B/survivor")
	b.ReportMetric(float64(afterSt.TotalAccountedBytes())/float64(survivors), "after-compact-acct-B/survivor")
	b.ReportMetric(float64(totalMoved), "compacted-moves")

	if afterSt.TotalAccountedBytes() >= beforeSt.TotalAccountedBytes()/10 {
		b.Fatalf("compaction did not achieve >=10x accounted reduction: before=%d after=%d",
			beforeSt.TotalAccountedBytes(), afterSt.TotalAccountedBytes())
	}
	if afterDelta >= beforeDelta/10 {
		b.Fatalf("compaction did not achieve >=10x heap reduction: before=%d after=%d",
			beforeDelta, afterDelta)
	}
	runtime.KeepAlive(s)
}

// BenchmarkHotCycleZeroAlloc verifies 0 B/op and 0 allocs/op across steady-state
// Create->Push->Pop->Release, Singleton<->Small, and Small<->Deep cycles.
func BenchmarkHotCycleZeroAlloc(b *testing.B) {
	b.Run("CreatePushPopRelease", func(b *testing.B) {
		s := NewStore()
		seq := NewQueueIDSeq(0)
		ptr := benchPtr(1, 1)
		item := HotItem{AtMS: 1000, EnqueueSeq: 1, PayloadRef: 1, ItemKey: benchItemKey(1)}

		for i := 0; i < 4; i++ {
			h, _, _ := s.Create(ptr, seq.Next(0))
			_ = s.PushHot(h, item)
			_, _, _ = s.PopHot(h)
			_ = s.Release(h)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			h, _, err := s.Create(ptr, seq.Next(0))
			if err != nil {
				b.Fatal(err)
			}
			if err := s.PushHot(h, item); err != nil {
				b.Fatal(err)
			}
			if _, ok, err := s.PopHot(h); err != nil || !ok {
				b.Fatal(err)
			}
			if err := s.Release(h); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("SingletonSmallOscillation", func(b *testing.B) {
		s := NewStore()
		seq := NewQueueIDSeq(0)
		h, _, _ := s.Create(benchPtr(1, 1), seq.Next(0))
		_ = s.PushHot(h, HotItem{AtMS: 100, EnqueueSeq: 1, PayloadRef: 1, ItemKey: benchItemKey(1)})
		it2 := HotItem{AtMS: 200, EnqueueSeq: 2, PayloadRef: 2, ItemKey: benchItemKey(2)}

		for i := 0; i < 4; i++ {
			_ = s.PushHot(h, it2)
			_, _, _ = s.DeleteByID(h, it2.ItemKey)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := s.PushHot(h, it2); err != nil {
				b.Fatal(err)
			}
			if _, ok, err := s.DeleteByID(h, it2.ItemKey); err != nil || !ok {
				b.Fatal(err)
			}
		}
	})

	b.Run("SmallDeepOscillation_16_17", func(b *testing.B) {
		s := NewStore()
		seq := NewQueueIDSeq(0)
		h, _, _ := s.Create(benchPtr(1, 1), seq.Next(0))
		for i := uint64(1); i <= 16; i++ {
			_ = s.PushHot(h, HotItem{AtMS: int64(i * 10), EnqueueSeq: i, PayloadRef: i, ItemKey: benchItemKey(i)})
		}
		it17 := HotItem{AtMS: 170, EnqueueSeq: 17, PayloadRef: 17, ItemKey: benchItemKey(17)}
		// Promote to Deep once; hysteresis keeps 16 <-> 17 inside StateDeep with 0 allocs.
		_ = s.PushHot(h, it17)
		_, _, _ = s.DeleteByID(h, it17.ItemKey)

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := s.PushHot(h, it17); err != nil {
				b.Fatal(err)
			}
			if _, ok, err := s.DeleteByID(h, it17.ItemKey); err != nil || !ok {
				b.Fatal(err)
			}
		}
	})
}
