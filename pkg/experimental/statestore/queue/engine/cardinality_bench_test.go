package engine

import (
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// BenchmarkQueueCardinality uses replicated records so the log does not keep
// a second copy of each item after the table drains.
func BenchmarkQueueCardinality(b *testing.B) {
	for _, tc := range []struct{ queues, tenants int }{{10_000, 10_000}, {1_000_000, 10_000}, {1_000_000, 1_000_000}} {
		b.Run(fmt.Sprintf("queues=%d/tenants=%d", tc.queues, tc.tenants), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				benchmarkQueueDrain(b, tc.queues, tc.tenants)
			}
		})
	}
}

func benchmarkQueueDrain(b *testing.B, queues, tenants int) {
	const jobs, batch = 1_000_000, 250
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{Clock: clk, Log: log})
	if err != nil {
		b.Fatal(err)
	}
	defer tbl.Close()
	log.BindTable(tbl)
	now := clk.NowMS()
	muts := make([]Mutation, batch)
	payload := []byte("cardinality")
	var lsn uint64
	apply := func() {
		lsn++
		if err := tbl.AddReplicated(lsn, AppendMutations(nil, muts)); err != nil {
			b.Fatal(err)
		}
		tbl.SetPersistedCommitLSN(lsn)
		if err := tbl.Commit(lsn); err != nil {
			b.Fatal(err)
		}
	}
	sample := func(label string, wantQueues, wantJobs int) {
		clear(muts)
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		n := 0
		for i := range tbl.stripes {
			n += len(tbl.stripes[i].ptrs)
		}
		if n != wantQueues || tbl.tracker.occupied != wantJobs || tbl.inProg.Len() != 0 {
			b.Fatalf("%s queues=%d jobs=%d leased=%d", label, n, tbl.tracker.occupied, tbl.inProg.Len())
		}
		b.ReportMetric(float64(stats.HeapAlloc), label+"-heap-B")
		b.ReportMetric(float64(tbl.ArenaAllocatedBytes()), label+"-arena-live-B")
		b.ReportMetric(float64(tbl.ArenaMappedBytes()), label+"-arena-mapped-B")
		b.ReportMetric(float64(len(tbl.tracker.tbl.data)), label+"-tracker-mapped-B")
	}
	sample("empty", 0, 0)
	for _, op := range []Op{OpEnqueue, OpClaim} {
		for off := 0; off < jobs; off += batch {
			for j := range muts {
				i := off + j
				q := uint64(i%queues + 1)
				t := uint64(i%tenants + 1)
				id := perfBenchULID(uint64(now), uint64(i+1))
				m := Mutation{Op: op, Pointer: perfTestPtr(t, t, t, t, q), GroupID: id, ItemIDHash: queue.HashItemID(id[:]), AtMS: now, NowMS: now, Payload: payload, ItemID: id[:]}
				if op == OpClaim {
					m.EnqueueLSN = uint64(off/batch + 1)
					m.ExpectedMutLSN = m.EnqueueLSN
					m.LeaseToken = tbl.leaseTokenPrefix | uint64(i+1)
					m.LeaseExpiresAt = now + 30_000
					m.OwnerID = [16]byte{1}
				}
				muts[j] = m
			}
			apply()
			if op == OpClaim {
				if tbl.inProg.Len() != batch {
					b.Fatalf("claimed %d at offset %d", tbl.inProg.Len(), off)
				}
				for j := range muts {
					muts[j].Op = OpAckLease
				}
				apply()
			}
		}
		if op == OpEnqueue {
			sample("loaded", queues, jobs)
		}
	}
	sample("drained", 0, 0)
	// a sync.Pool can keep unused entries through one GC.  report a
	// second sample with the table still open to show what remains.
	runtime.GC()
	var settled runtime.MemStats
	runtime.ReadMemStats(&settled)
	b.ReportMetric(float64(settled.HeapAlloc), "drained-heap-second-gc-B")
	runtime.KeepAlive(tbl)
}

func BenchmarkArenaPackedClasses(b *testing.B) {
	for _, size := range []int{1000, 1229, 1331, 1536, 2048, 2560, 3072} {
		b.Run(fmt.Sprintf("payload=%d", size), func(b *testing.B) {
			a := NewArena(32<<20, false)
			defer a.Close()
			id, keys, payload := make([]byte, 16), make([]byte, 64), make([]byte, size)
			var handles [1024]ArenaHandle
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for j := range handles {
					h, _, err := a.AllocPackedItem(id, keys, payload)
					if err != nil {
						b.Fatal(err)
					}
					handles[j] = h
				}
				b.ReportMetric(float64(a.AllocatedBytes())/float64(len(handles)), "B/item")
				for _, h := range handles {
					if err := a.Free(h); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

func BenchmarkQueueScopeChurn(b *testing.B) {
	r := newPointerRegistry()
	p := perfTestPointer(1)
	r.Register(p)
	p.BucketID++
	b.ReportAllocs()
	for b.Loop() {
		r.Register(p)
		r.Unregister(p)
	}
}
