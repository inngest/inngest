package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func perfTestPointer(id uint64) queue.PointerKey {
	var sc queue.ScopePath
	binary.BigEndian.PutUint64(sc.L1[:8], 1)
	binary.BigEndian.PutUint64(sc.L2[:8], 1)
	binary.BigEndian.PutUint64(sc.L3[:8], 1)
	binary.BigEndian.PutUint64(sc.L4[:8], id)
	return queue.PointerKey{Scope: sc, BucketVer: 1, BucketID: id}
}

func perfBenchULID(tsMS uint64, seq uint64) [16]byte {
	var u [16]byte
	u[0] = byte(tsMS >> 40)
	u[1] = byte(tsMS >> 32)
	u[2] = byte(tsMS >> 24)
	u[3] = byte(tsMS >> 16)
	u[4] = byte(tsMS >> 8)
	u[5] = byte(tsMS)
	binary.BigEndian.PutUint64(u[8:16], seq)
	return u
}

// BenchmarkClaimWith100kUnrelatedL0 measures ClaimBatch latency on pointer A
// while 100,000 unrelated future jobs sit in L0 / farFuture on other pointers.
func BenchmarkClaimWith100kUnrelatedL0(b *testing.B) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:  0,
		Log:     log,
		Clock:   clk,
		MaxKHot: 2048,
	})
	if err != nil {
		b.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ctx := context.Background()
	for i := 0; i < 100_000; i++ {
		ptr := perfTestPointer(uint64(10 + (i % 100)))
		atMS := now + 10_000 + int64(i%45_000)
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: perfBenchULID(uint64(now), uint64(i+1)),
			ItemID:  []byte(fmt.Sprintf("l0-%d", i)),
			AtMS:    atMS,
			Payload: []byte("x"),
		})
		if err != nil {
			b.Fatalf("seed L0 %d: %v", i, err)
		}
	}

	targetPtr := perfTestPointer(1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: targetPtr,
			GroupID: perfBenchULID(uint64(now), uint64(200_000+i)),
			ItemID:  []byte(fmt.Sprintf("hot-%d", i)),
			AtMS:    now,
			Payload: []byte("p"),
		})
		if err != nil {
			b.Fatalf("Enqueue hot: %v", err)
		}
		b.StartTimer()

		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    targetPtr,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "c1",
		})
		if err != nil || len(resp.Items) != 1 {
			b.Fatalf("ClaimBatch: items=%d err=%v", len(resp.Items), err)
		}

		b.StopTimer()
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: resp.Items[0].ItemIDHash,
			LeaseToken: resp.Items[0].LeaseToken,
		}); err != nil {
			b.Fatalf("AckLease: %v", err)
		}
	}
}

// BenchmarkRefillWith50kColdTracker measures refillPointerFromCold cost & allocs
// when 50,000 cold jobs are tracked in GroupJobTracker.
func BenchmarkRefillWith50kColdTracker(b *testing.B) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sfs := sim.NewSimFS(sim.NewRand(19))
	sfs.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{FS: sfs, Clock: clk, SyncIO: true})
	if err != nil {
		b.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:  0,
		Log:     log,
		Clock:   clk,
		Cold:    cold,
		MaxKHot: 2,
		MinKHot: 2,
	})
	if err != nil {
		b.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr := perfTestPointer(1)
	batch := make([]coldqueue.ColdItem, 0, 1000)
	for i := 0; i < 50_000; i++ {
		id := []byte(fmt.Sprintf("cold-%06d", i))
		h := queue.HashItemID(id)
		gid := perfBenchULID(uint64(now), uint64(i+1))
		batch = append(batch, coldqueue.ColdItem{
			ItemIDHash:  h,
			GroupID:     gid,
			PointerHash: ptr.PointerHash(),
			AtMS:        now + int64(i),
			EnqueueLSN:  uint64(i + 1),
			LastMutLSN:  uint64(i + 1),
			ItemID:      id,
			Payload:     []byte("payload-64b"),
		})
		if len(batch) == 1000 {
			hints, err := cold.AppendFIFO(0, ptr.PointerHash(), coldqueue.LaneNormal, false, batch)
			if err != nil {
				b.Fatalf("AppendFIFO: %v", err)
			}
			if tbl.coldIdx != nil {
				entries := make([]ColdIndexEntry, len(batch))
				for j, ci := range batch {
					entries[j] = ColdIndexEntry{
						ItemIDHash:  ci.ItemIDHash,
						GroupID:     ci.GroupID,
						PointerHash: ptr.PointerHash(),
						AtMS:        ci.AtMS,
						EnqueueLSN:  ci.EnqueueLSN,
						MutLSN:      ci.LastMutLSN,
						ColdLoc:     hints[j],
						IsWheel:     false,
						ItemID:      ci.ItemID,
					}
				}
				tbl.coldItemBloomAddEntries(entries)
				if err := tbl.coldIdx.PutBatch(tbl.currentSpillEpoch.Load(), entries); err != nil {
					b.Fatalf("coldIdx.PutBatch: %v", err)
				}
			}
			batch = batch[:0]
		}
	}
	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	ps := tbl.getOrCreatePointerLocked(st, ptr)
	ps.coldCount = 50_000
	ps.hw.coldFloorMS = now
	ps.hw.coldTailMaxAtMS = now + 49_999
	st.mu.Unlock()
	tbl.coldItemCount.Store(50_000)
	tbl.backlogSize.Store(50_000)
	tbl.SetPersistedCommitLSN(50_000)
	if err := cold.FlushUpTo(context.Background(), 0, 50_000); err != nil {
		b.Fatalf("FlushUpTo: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	ctx := context.Background()
	for i := 0; i < b.N; i++ {
		if i >= 1000 {
			break
		}
		if err := tbl.refillPointerFromCold(ctx, ptr, 2, 1); err != nil {
			b.Fatalf("refill: %v", err)
		}
		b.StopTimer()
		st.mu.Lock()
		for {
			e, ok := ps.hw.PopMin()
			if !ok {
				break
			}
			_ = tbl.arena.Free(e.ArenaHandle)
			tbl.hotItemCount.Add(-1)
			tbl.backlogSize.Add(-1)
			tbl.trackerMu.Lock()
			tbl.tracker.RemoveItem(e.ItemIDHash)
			tbl.trackerMu.Unlock()
		}
		st.mu.Unlock()
		b.StartTimer()
	}
}

// BenchmarkScavengeWith10kUnexpiredLeases measures DetectExpiredLeases cost
// when 10,000 active leases exist and 0 are due.
func BenchmarkScavengeWith10kUnexpiredLeases(b *testing.B) {
	ip := newInProgStore()
	now := int64(1_700_000_000_000)
	ptr := perfTestPointer(1)
	for i := 0; i < 10_000; i++ {
		ip.Put(&InProgEntry{
			Pointer:          ptr,
			ItemIDHash:       coldqueue.ItemKeyFromUint64(uint64(i + 1)),
			LeaseToken:       uint64(i + 1),
			LeaseExpiresAtMS: now + 30_000 + int64(i%10_000),
		})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		expired := ip.DetectExpiredLeases(now, 64)
		if len(expired) != 0 {
			b.Fatalf("expected 0 expired, got %d", len(expired))
		}
	}
}

// BenchmarkForegroundCommitDuringCheckpoint measures foreground Enqueue+Commit
// latency while FlushAndCheckpoint runs with a simulated 5ms disk Fdatasync.
func BenchmarkForegroundCommitDuringCheckpoint(b *testing.B) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coldFS := sim.NewSimFS(sim.NewRand(33))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	walFS := sim.NewSimFS(sim.NewRand(34))
	cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		b.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		b.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	sh, err := OpenShard(context.Background(), ShardOptions{
		ShardID:     1,
		VShard:      0,
		WAL:         w,
		Cold:        cold,
		Clock:       clk,
		AutoPersist: true,
	})
	if err != nil {
		b.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	ctx := context.Background()
	ptr := perfTestPointer(1)
	for i := 0; i < 64; i++ {
		_, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: perfBenchULID(uint64(clk.NowMS()), uint64(i+1)),
			ItemID:  []byte(fmt.Sprintf("seed-%d", i)),
			AtMS:    clk.NowMS(),
			Payload: make([]byte, 512),
		})
		if err != nil {
			b.Fatalf("seed: %v", err)
		}
	}

	sim.SetPointHook(func(point string) {
		if point == "coldqueue.checkpoint.before_commit_footer" {
			time.Sleep(5 * time.Millisecond)
		}
	})
	defer sim.SetPointHook(nil)

	b.ResetTimer()
	var maxFgDur time.Duration
	for i := 0; i < b.N; i++ {
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = sh.FlushAndCheckpoint(ctx)
		}()
		time.Sleep(1 * time.Millisecond)
		t0 := time.Now()
		_, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: perfBenchULID(uint64(clk.NowMS()), uint64(10_000+i)),
			ItemID:  []byte(fmt.Sprintf("fg-%d", i)),
			AtMS:    clk.NowMS(),
			Payload: []byte("fg"),
		})
		fgDur := time.Since(t0)
		if err != nil {
			b.Fatalf("fg Enqueue: %v", err)
		}
		if fgDur > maxFgDur {
			maxFgDur = fgDur
		}
		wg.Wait()
	}
	b.ReportMetric(float64(maxFgDur.Microseconds()), "max_fg_us")
}

// BenchmarkStormPromotionPeakArena measures peak hot arena bytes when 512 due
// wheel items are promoted in storm mode with K_hot = 16.
func BenchmarkStormPromotionPeakArena(b *testing.B) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sfs := sim.NewSimFS(sim.NewRand(55))
	sfs.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                  sfs,
		Clock:               clk,
		SyncIO:              true,
		StormThresholdBytes: 64 << 10,
	})
	if err != nil {
		b.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:  0,
		Log:     log,
		Clock:   clk,
		Cold:    cold,
		MaxKHot: 16,
		MinKHot: 16,
	})
	if err != nil {
		b.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	dueMS := now + 120_000
	ptr := perfTestPointer(1)
	payload := make([]byte, 256)

	b.ResetTimer()
	var peakArenaBytes int64
	for iter := 0; iter < b.N; iter++ {
		b.StopTimer()
		items := make([]coldqueue.ColdItem, 512)
		for i := range items {
			id := []byte(fmt.Sprintf("storm-%d-%04d", iter, i))
			h := queue.HashItemID(id)
			gid := perfBenchULID(uint64(now), uint64(iter*1000+i+1))
			items[i] = coldqueue.ColdItem{
				ItemIDHash:  h,
				GroupID:     gid,
				PointerHash: ptr.PointerHash(),
				AtMS:        dueMS,
				EnqueueLSN:  uint64(iter*1000 + i + 1),
				LastMutLSN:  uint64(iter*1000 + i + 1),
				ItemID:      id,
				Payload:     payload,
			}
		}
		hints, err := cold.PutFuture(0, items)
		if err != nil {
			b.Fatalf("PutFuture: %v", err)
		}
		if tbl.coldIdx != nil {
			entries := make([]ColdIndexEntry, len(items))
			for i, ci := range items {
				entries[i] = ColdIndexEntry{
					ItemIDHash:  ci.ItemIDHash,
					GroupID:     ci.GroupID,
					PointerHash: ptr.PointerHash(),
					AtMS:        ci.AtMS,
					EnqueueLSN:  ci.EnqueueLSN,
					MutLSN:      ci.LastMutLSN,
					ColdLoc:     hints[i],
					IsWheel:     true,
					ItemID:      ci.ItemID,
				}
			}
			tbl.coldItemBloomAddEntries(entries)
			if err := tbl.coldIdx.PutBatch(tbl.currentSpillEpoch.Load(), entries); err != nil {
				b.Fatalf("coldIdx.PutBatch: %v", err)
			}
		}
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		ps := tbl.getOrCreatePointerLocked(st, ptr)
		ps.coldCount += int64(len(items))
		ps.coldWheelCount += int64(len(items))
		if dueMS < ps.coldWheelMinAtMS {
			ps.coldWheelMinAtMS = dueMS
		}
		st.mu.Unlock()
		tbl.coldItemCount.Add(int64(len(items)))
		tbl.backlogSize.Add(int64(len(items)))
		if err := cold.FlushUpTo(context.Background(), 0, uint64((iter+1)*1000)); err != nil {
			b.Fatalf("FlushUpTo: %v", err)
		}
		clk.Advance(125 * time.Second)
		b.StartTimer()

		_, err = tbl.PromoteDue(context.Background(), clk.NowMS())
		if err != nil {
			b.Fatalf("PromoteDue: %v", err)
		}
		curBytes := tbl.arena.AllocatedBytes()
		if curBytes > peakArenaBytes {
			peakArenaBytes = curBytes
		}

		b.StopTimer()
		_ = tbl.CancelPointer(context.Background(), ptr)
		now = clk.NowMS()
		dueMS = now + 120_000
	}
	b.ReportMetric(float64(peakArenaBytes)/1024.0, "peak_arena_kb")
}

// BenchmarkDrainedPointersAndSketchesRetention enqueues and drains 4,000
// distinct transient pointers & groups and reports retained map entries.
func BenchmarkDrainedPointersAndSketchesRetention(b *testing.B) {
	b.ResetTimer()
	var retainedPtrs, retainedSketches int64
	for iter := 0; iter < b.N; iter++ {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{VShard: 0, Log: log, Clock: clk})
		if err != nil {
			b.Fatalf("NewTable: %v", err)
		}
		log.BindTable(tbl)
		ctx := context.Background()
		now := clk.NowMS()
		for i := 0; i < 4000; i++ {
			var scope queue.ScopePath
			scope.L1[0] = byte(i >> 8)
			scope.L1[1] = byte(i)
			scope.L2[0] = byte(i >> 8)
			scope.L2[1] = byte(i)
			scope.L4[0] = byte(i >> 8)
			scope.L4[1] = byte(i)
			ptr := queue.PointerKey{Scope: scope, BucketID: uint64(i)}
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: perfBenchULID(uint64(now), uint64(i+1)),
				ItemID:  []byte(fmt.Sprintf("tr-%d", i)),
				AtMS:    now,
				Payload: []byte("x"),
			})
			if err != nil {
				b.Fatalf("Enqueue: %v", err)
			}
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
			if err != nil || len(resp.Items) != 1 {
				b.Fatalf("ClaimBatch: %v", err)
			}
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: resp.Items[0].ItemIDHash, LeaseToken: resp.Items[0].LeaseToken}); err != nil {
				b.Fatalf("AckLease: %v", err)
			}
		}
		var ptrCount int64
		for i := range tbl.stripes {
			tbl.stripes[i].mu.Lock()
			ptrCount += int64(len(tbl.stripes[i].ptrs))
			tbl.stripes[i].mu.Unlock()
		}
		skCount := int64(tbl.telemetry.groupCount())
		retainedPtrs = ptrCount
		retainedSketches = skCount
		_ = tbl.Close()
	}
	b.ReportMetric(float64(retainedPtrs), "retained_ptrs")
	b.ReportMetric(float64(retainedSketches), "retained_sketches")
}

// BenchmarkClaimBatchLargePayloadsCap measures allocations when claiming up to
// 8 valid 3 MiB items where the cumulative batch exceeds the 16 MiB WAL record cap.
func BenchmarkClaimBatchLargePayloadsCap(b *testing.B) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:        0,
		Log:           log,
		Clock:         clk,
		ArenaMaxBytes: 64 << 20,
	})
	if err != nil {
		b.Fatalf("NewTable: %v", err)
	}
	defer tbl.Close()
	log.BindTable(tbl)
	ctx := context.Background()
	ptr := queue.PointerKey{BucketID: 88}
	gid := perfBenchULID(uint64(clk.NowMS()), 1)
	bigPayload := bytes.Repeat([]byte("P"), 3<<20) // valid 3 MiB payload
	for i := 0; i < 8; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("big-%d", i)),
			AtMS:    clk.NowMS(),
			Payload: bigPayload,
		}); err != nil {
			b.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	var claimedTotal int
	for i := 0; i < b.N; i++ {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   8,
			LeaseTTLMS: 10_000,
		})
		if err != nil {
			// Pre-fix: 8x3 MiB copies 24 MiB under stripe lock then fails WAL cap check.
			continue
		}
		claimedTotal += len(resp.Items)
		b.StopTimer()
		// Re-enqueue / release claimed items for next iteration by expiring leases
		for _, it := range resp.Items {
			_ = tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken})
			_, _ = tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  it.ItemID,
				AtMS:    clk.NowMS(),
				Payload: bigPayload,
			})
		}
		b.StartTimer()
	}
	b.ReportMetric(float64(claimedTotal)/float64(b.N), "claimed_items/op")
}
