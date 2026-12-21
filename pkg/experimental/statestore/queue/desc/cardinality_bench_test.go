package desc

import (
	"encoding/binary"
	"fmt"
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

// BenchmarkDescCardinality mirrors the 0.5.8 CI cardinality matrix from
// queue/engine/cardinality_bench_test.go with full byte accounting:
// runtime.MemStats.HeapAlloc after GC plus explicit per-pool byte counts and
// post-drain retained heap after a second GC.
func BenchmarkDescCardinality(b *testing.B) {
	matrix := []struct {
		queues          int
		tenants         int
		maxLoadedBPerQ  float64 // 0 disables per-queue cap (e.g. 100 items/queue in 10k cell)
		maxDrainedHeapB int64
	}{
		{queues: 10_000, tenants: 10_000, maxLoadedBPerQ: 0, maxDrainedHeapB: 1 << 20},
		{queues: 1_000_000, tenants: 10_000, maxLoadedBPerQ: 220, maxDrainedHeapB: 1 << 20},
		{queues: 1_000_000, tenants: 1_000_000, maxLoadedBPerQ: 384, maxDrainedHeapB: 1 << 20},
	}

	for _, tc := range matrix {
		b.Run(fmt.Sprintf("queues=%d/tenants=%d", tc.queues, tc.tenants), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				benchmarkDescDrain(b, tc.queues, tc.tenants, tc.maxLoadedBPerQ, tc.maxDrainedHeapB)
			}
		})
	}
}

func benchmarkDescDrain(b *testing.B, queues, tenants int, maxLoadedBPerQ float64, maxDrainedHeapB int64) {
	const jobs = 1_000_000
	if got := unsafe.Sizeof(Descriptor{}); got != 128 {
		b.Fatalf("Descriptor size = %d, want 128", got)
	}

	s := NewStore()
	seq := NewQueueIDSeq(1)

	// Run two GCs before sampling baseline HeapAlloc so any sync.Pool objects
	// retained from prior tests do not inflate emptyStats and understate delta.
	runtime.GC()
	runtime.GC()
	var emptyStats runtime.MemStats
	runtime.ReadMemStats(&emptyStats)
	b.ReportMetric(float64(emptyStats.HeapAlloc), "empty-heap-B")

	// Load 1,000,000 jobs across `queues` queues and `tenants` unique scopes.
	// Do not retain an external handles slice so HeapAlloc reflects Store alone.
	const nowMS int64 = 1_700_000_000_000
	for i := 0; i < jobs; i++ {
		q := uint64(i%queues + 1)
		t := uint64(i%tenants + 1)
		ptr := benchPtr(t, q)
		h, _, ok := s.LookupByPointer(ptr)
		if !ok {
			var err error
			h, _, err = s.Create(ptr, seq.Next())
			if err != nil {
				b.Fatal(err)
			}
		}
		if err := s.PushHot(h, ItemRef{
			AtMS:       nowMS + int64(i),
			ItemIDHash: uint64(i + 1),
			PayloadRef: uint64(i + 1),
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

	b.ReportMetric(float64(loadedMem.HeapAlloc), "loaded-heap-B")
	b.ReportMetric(loadedHeapBPerQ, "loaded-heap-B/queue")
	b.ReportMetric(loadedAccountedBPerQ, "loaded-accounted-B/queue")
	b.ReportMetric(float64(loadedSt.DescPageBytes)/float64(queues), "desc-B/queue")
	b.ReportMetric(float64(loadedSt.SmallPageBytes+loadedSt.DeepPageBytes)/float64(queues), "item-pages-B/queue")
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
			if _, ok := s.PopHot(h); !ok {
				b.Fatalf("PopHot failed for queue %d", q)
			}
		}
		if err := s.Release(h); err != nil {
			b.Fatalf("Release queue %d: %v", q, err)
		}
	}

	runtime.GC()
	var drainedMem runtime.MemStats
	runtime.ReadMemStats(&drainedMem)
	drainedSt := s.Stats()
	if drainedSt.Queues != 0 || drainedSt.TotalAccountedBytes() != 0 {
		b.Fatalf("expected 0 queues and 0 accounted bytes after drain, got %+v", drainedSt)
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
