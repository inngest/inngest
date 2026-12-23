package engine_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const coldBenchPayloadBytes = 1229

func coldBenchPtr(tenant, key uint64) queue.PointerKey {
	var ptr queue.PointerKey
	binary.BigEndian.PutUint64(ptr.Scope.L1[0:8], tenant)
	binary.BigEndian.PutUint64(ptr.Scope.L2[0:8], tenant)
	binary.BigEndian.PutUint64(ptr.Scope.L3[0:8], tenant)
	binary.BigEndian.PutUint64(ptr.Scope.L4[0:8], tenant)
	ptr.BucketVer = 1
	ptr.BucketID = 1
	ptr.KeyHash = key
	return ptr
}

func coldBenchGroupID(tsMS int64, seq uint64) [16]byte {
	var g [16]byte
	u := uint64(tsMS)
	g[0] = byte(u >> 40)
	g[1] = byte(u >> 32)
	g[2] = byte(u >> 24)
	g[3] = byte(u >> 16)
	g[4] = byte(u >> 8)
	g[5] = byte(u)
	binary.BigEndian.PutUint64(g[8:16], seq)
	return g
}

type coldBench struct {
	clk      *sim.SimClock
	ioPool   *sys.IOPool
	readPool *coldlog.ReadBufferPool
	clog     *coldlog.Store
	cache    *pebble.Cache
	pool     *pebblepool.Pool
	ph       *pebblepool.PartitionHandle
	cstore   *coldstore.Store
	part     *engine.Partition
}

func newColdBench(tb testing.TB, seed uint64) *coldBench {
	tb.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimFS(sim.NewRand(seed))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	ioPool := sys.NewIOPool(0, true)
	rp, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   32 << 20,
		MaxTenantBytes: 16 << 20,
	})
	if err != nil {
		ioPool.Close()
		tb.Fatalf("NewReadBufferPool: %v", err)
	}
	clog, err := coldlog.Open(coldlog.Config{
		FS:                 fs,
		Clock:              clk,
		IOPool:             ioPool,
		ReadPool:           rp,
		PartitionID:        1,
		Epoch:              1,
		SegmentTargetBytes: 16 << 20,
		FlushThreshold:     256 << 10,
	})
	if err != nil {
		rp.Close()
		ioPool.Close()
		tb.Fatalf("coldlog.Open: %v", err)
	}
	cache := pebble.NewCache(16 << 20)
	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:                "/q2-bench-pebble",
		FS:                 vfs.NewMem(),
		Class:              pebblepool.ClassQueue,
		NumDBs:             1,
		Cache:              cache,
		MemTableBytes:      4 << 20,
		DisableAutoReclaim: true,
	})
	if err != nil {
		cache.Unref()
		_ = clog.Close()
		rp.Close()
		ioPool.Close()
		tb.Fatalf("pebblepool.Open: %v", err)
	}
	ph, err := pool.DBForGroup(1).CreatePartition(ctx, 1, partition.PartitionID(1), 1)
	if err != nil {
		_ = pool.Close()
		cache.Unref()
		_ = clog.Close()
		rp.Close()
		ioPool.Close()
		tb.Fatalf("CreatePartition: %v", err)
	}
	idx := coldstore.NewPebbleBackend(ph)
	cs, err := coldstore.Open(coldstore.Config{
		ColdLog:          clog,
		Index:            idx,
		Clock:            clk,
		DirectColdLeadMS: engine.DefaultDirectColdLeadMS,
	})
	if err != nil {
		_ = ph.Close()
		_ = pool.Close()
		cache.Unref()
		_ = clog.Close()
		rp.Close()
		ioPool.Close()
		tb.Fatalf("coldstore.Open: %v", err)
	}
	part, err := engine.Open(ctx, engine.Config{
		PartitionID:      1,
		OwnershipEpoch:   1,
		Role:             engine.RolePrimary,
		ColdStore:        cs,
		Index:            idx,
		Clock:            clk,
		ArenaMaxBytes:    256 << 20,
		HotHeadMaxItems:  16,
		DirectColdLeadMS: engine.DefaultDirectColdLeadMS,
	})
	if err != nil {
		_ = cs.Close()
		_ = ph.Close()
		_ = pool.Close()
		cache.Unref()
		_ = clog.Close()
		rp.Close()
		ioPool.Close()
		tb.Fatalf("engine.Open: %v", err)
	}
	return &coldBench{
		clk: clk, ioPool: ioPool, readPool: rp, clog: clog, cache: cache, pool: pool, ph: ph, cstore: cs, part: part,
	}
}

func (e *coldBench) close() {
	_ = e.part.Close()
	_ = e.cstore.Close()
	_ = e.ph.Close()
	_ = e.pool.Close()
	e.cache.Unref()
	_ = e.clog.Close()
	e.readPool.Close()
	e.ioPool.Close()
}

func (e *coldBench) populateCold(tb testing.TB, ctx context.Context, ptr queue.PointerKey, total int, cancelPct int, bulkWindow bool) int {
	tb.Helper()
	now := e.clk.NowMS()
	payload := bytes.Repeat([]byte("P"), coldBenchPayloadBytes)
	cancelCount := (total * cancelPct) / 100
	var cancelGIDs [][16]byte
	for i := 0; i < total; i++ {
		var gid [16]byte
		if bulkWindow {
			if i < cancelCount {
				gid = coldBenchGroupID(now+int64(i), uint64(i+1))
			} else {
				gid = coldBenchGroupID(now+1_000_000+int64(i), uint64(i+1))
			}
		} else {
			gid = coldBenchGroupID(now, uint64(i+1))
			if i < cancelCount {
				cancelGIDs = append(cancelGIDs, gid)
			}
		}
		if _, err := e.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("cold-%06d", i)),
			GroupID: gid,
			AtMS:    now + 120_000 + int64(i),
			Payload: payload,
		}); err != nil {
			tb.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	if bulkWindow && cancelCount > 0 {
		if err := e.part.BulkCancel(ctx, queue.BulkCancelReq{
			GroupScope: ptr.Scope.L4,
			StartMS:    now,
			EndMS:      now + 500_000,
		}); err != nil {
			tb.Fatalf("BulkCancel: %v", err)
		}
	} else {
		for _, gid := range cancelGIDs {
			if err := e.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
				tb.Fatalf("CancelGroup: %v", err)
			}
		}
	}
	if err := e.cstore.FlushAndSync(ctx); err != nil {
		tb.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := e.cstore.FlushPendingSST(ctx); err != nil {
		tb.Fatalf("FlushPendingSST: %v", err)
	}
	e.clk.Advance(10 * time.Minute)
	return total - cancelCount
}

func percentilesUS(samplesNS []int64) (p50, p99 float64) {
	if len(samplesNS) == 0 {
		return 0, 0
	}
	cp := slices.Clone(samplesNS)
	slices.Sort(cp)
	p50 = float64(cp[len(cp)/2]) / 1000.0
	idx99 := (len(cp)*99 - 1) / 100
	if idx99 < 0 {
		idx99 = 0
	}
	if idx99 >= len(cp) {
		idx99 = len(cp) - 1
	}
	p99 = float64(cp[idx99]) / 1000.0
	return p50, p99
}

// BenchmarkColdClaimContinuousDrain benchmarks continuous cold drains at
// claim sizes 1, 8, 32, and 128 with realistic 1.2 KiB payloads.
func BenchmarkColdClaimContinuousDrain(b *testing.B) {
	ctx := context.Background()
	claimSizes := []int{1, 8, 32, 128}
	const backlog = 2048

	for _, batchSize := range claimSizes {
		b.Run(fmt.Sprintf("batch_%d", batchSize), func(b *testing.B) {
			ptr := coldBenchPtr(1, uint64(batchSize))
			var env *coldBench
			var remaining int
			var lats []int64

			refill := func() {
				b.StopTimer()
				if env != nil {
					env.close()
				}
				env = newColdBench(b, 2000+uint64(batchSize))
				remaining = env.populateCold(b, ctx, ptr, backlog, 0, false)
				b.StartTimer()
			}
			refill()
			defer func() {
				if env != nil {
					env.close()
				}
			}()

			b.ReportAllocs()
			b.ResetTimer()
			var itemsDrained int64
			for i := 0; i < b.N; i++ {
				if remaining < batchSize {
					refill()
				}
				t0 := time.Now()
				cl, err := env.part.ClaimBatch(ctx, engine.ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   batchSize,
					LeaseTTLMS: 60_000,
					ClientID:   "drain",
				})
				if err != nil {
					b.Fatalf("ClaimBatch: %v", err)
				}
				for _, it := range cl.Items {
					if err := env.part.AckLease(ctx, engine.AckLeaseReq{
						ItemKey:  it.ItemKey,
						Token:    it.Token,
						ClientID: "drain",
					}); err != nil {
						b.Fatalf("AckLease: %v", err)
					}
				}
				lats = append(lats, time.Since(t0).Nanoseconds())
				remaining -= len(cl.Items)
				itemsDrained += int64(len(cl.Items))
				if len(cl.Items) == 0 {
					refill()
				}
			}
			b.StopTimer()
			p50, p99 := percentilesUS(lats)
			b.ReportMetric(p50, "p50_us/op")
			b.ReportMetric(p99, "p99_us/op")
			b.ReportMetric(float64(itemsDrained)/b.Elapsed().Seconds(), "items/s")
		})
	}
}

// BenchmarkColdClaimConcurrentHeavyPointer benchmarks 128 concurrent consumers
// draining one heavy cold pointer.
func BenchmarkColdClaimConcurrentHeavyPointer(b *testing.B) {
	ctx := context.Background()
	const consumers = 128
	const itemsPerRound = 1024

	b.Run("consumers_128", func(b *testing.B) {
		b.ReportAllocs()
		var allLats []int64
		var totalItems int64
		var totalElapsed time.Duration
		for round := 0; round < b.N; round++ {
			b.StopTimer()
			ptr := coldBenchPtr(2, uint64(round+1))
			env := newColdBench(b, 4000+uint64(round))
			want := env.populateCold(b, ctx, ptr, itemsPerRound, 0, false)
			var drained atomic.Int64
			var latMu sync.Mutex
			b.StartTimer()
			tStart := time.Now()
			var wg sync.WaitGroup
			for w := 0; w < consumers; w++ {
				wg.Add(1)
				go func(wid int) {
					defer wg.Done()
					cid := fmt.Sprintf("w-%d", wid)
					var localLats []int64
					for drained.Load() < int64(want) {
						t0 := time.Now()
						cl, err := env.part.ClaimBatch(ctx, engine.ClaimBatchReq{
							Pointer:    ptr,
							MaxItems:   1,
							LeaseTTLMS: 60_000,
							ClientID:   cid,
						})
						if err != nil {
							return
						}
						if len(cl.Items) == 0 {
							continue
						}
						for _, it := range cl.Items {
							_ = env.part.AckLease(ctx, engine.AckLeaseReq{
								ItemKey:  it.ItemKey,
								Token:    it.Token,
								ClientID: cid,
							})
						}
						localLats = append(localLats, time.Since(t0).Nanoseconds())
						drained.Add(int64(len(cl.Items)))
					}
					latMu.Lock()
					allLats = append(allLats, localLats...)
					latMu.Unlock()
				}(w)
			}
			wg.Wait()
			totalElapsed += time.Since(tStart)
			totalItems += drained.Load()
			b.StopTimer()
			env.close()
		}
		p50, p99 := percentilesUS(allLats)
		b.ReportMetric(p50, "p50_us/item")
		b.ReportMetric(p99, "p99_us/item")
		if totalElapsed > 0 {
			b.ReportMetric(float64(totalItems)/totalElapsed.Seconds(), "items/s")
		}
	})
}

// BenchmarkColdClaimCanceledRatios benchmarks draining cold queues with 10%,
// 50%, and 90% cancelled prefixes under both CancelGroup and time-windowed
// BulkCancel.
func BenchmarkColdClaimCanceledRatios(b *testing.B) {
	ctx := context.Background()
	pcts := []int{10, 50, 90}
	modes := []struct {
		name       string
		bulkWindow bool
	}{
		{name: "group_cancel", bulkWindow: false},
		{name: "bulk_window", bulkWindow: true},
	}
	const totalItems = 1000
	const claimBatch = 8

	for _, mode := range modes {
		for _, pct := range pcts {
			b.Run(fmt.Sprintf("%s/cancel_%dpct", mode.name, pct), func(b *testing.B) {
				b.ReportAllocs()
				var allLats []int64
				var liveDrained int64
				var totalElapsed time.Duration
				for round := 0; round < b.N; round++ {
					b.StopTimer()
					ptr := coldBenchPtr(3, uint64(pct*100+round+1))
					env := newColdBench(b, 6000+uint64(pct*100+round))
					want := env.populateCold(b, ctx, ptr, totalItems, pct, mode.bulkWindow)
					b.StartTimer()
					tStart := time.Now()
					got := 0
					for got < want {
						t0 := time.Now()
						cl, err := env.part.ClaimBatch(ctx, engine.ClaimBatchReq{
							Pointer:    ptr,
							MaxItems:   claimBatch,
							LeaseTTLMS: 60_000,
							ClientID:   "canc",
						})
						if err != nil {
							b.Fatalf("ClaimBatch: %v", err)
						}
						for _, it := range cl.Items {
							if err := env.part.AckLease(ctx, engine.AckLeaseReq{
								ItemKey:  it.ItemKey,
								Token:    it.Token,
								ClientID: "canc",
							}); err != nil {
								b.Fatalf("AckLease: %v", err)
							}
						}
						allLats = append(allLats, time.Since(t0).Nanoseconds())
						if len(cl.Items) == 0 {
							break
						}
						got += len(cl.Items)
					}
					totalElapsed += time.Since(tStart)
					liveDrained += int64(got)
					b.StopTimer()
					if got != want {
						b.Fatalf("drained %d live items, want %d", got, want)
					}
					env.close()
				}
				p50, p99 := percentilesUS(allLats)
				b.ReportMetric(p50, "p50_us/claim")
				b.ReportMetric(p99, "p99_us/claim")
				if totalElapsed > 0 {
					b.ReportMetric(float64(liveDrained)/totalElapsed.Seconds(), "live_items/s")
				}
			})
		}
	}
}

func BenchmarkColdAckLeaseBatch32(b *testing.B) {
	ctx := context.Background()
	ptr := coldBenchPtr(1, 32)
	b.ReportAllocs()
	b.StopTimer()
	for done := 0; done < b.N; {
		env := newColdBench(b, 2032)
		env.populateCold(b, ctx, ptr, 2048, 0, false)
		for range min(64, b.N-done) {
			cl, err := env.part.ClaimBatch(ctx, engine.ClaimBatchReq{
				Pointer: ptr, MaxItems: 32, LeaseTTLMS: 60_000, ClientID: "drain",
			})
			if err != nil || len(cl.Items) != 32 {
				b.Fatalf("claim returned %d items, err %v", len(cl.Items), err)
			}
			var req [32]queue.AckLeaseReq
			for i, it := range cl.Items {
				req[i] = queue.AckLeaseReq{ItemIDHash: it.ItemKey, LeaseToken: it.Token.Token}
			}
			b.StartTimer()
			res, err := env.part.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{Items: req[:]})
			b.StopTimer()
			if err != nil || len(res.Results) != len(req) {
				b.Fatalf("ack returned %d results, err %v", len(res.Results), err)
			}
			for _, r := range res.Results {
				if r.Err != nil {
					b.Fatal(r.Err)
				}
			}
			done++
		}
		env.close()
	}
}
