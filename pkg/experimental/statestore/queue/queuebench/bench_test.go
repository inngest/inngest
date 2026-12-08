package queuebench

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// ============================================================================
// steady-state workload with hot items, about 5% cold spill, leases,
// scheduled items, and cancellations
// ============================================================================

type b1Params struct {
	numPointers  int
	coldPointers int
	cycles       int
	payloadSize  int
	maxKHot      int
	seed         uint64
	useLocalLog  bool
	walDir       string
	coldDir      string
	ioWorkers    int
	syncIO       bool
}

type b1Result struct {
	hist             *OpHistograms
	mem              MemDelta
	coldIO           IOStats
	logicalColdBytes int64
	snap             queue.TopKSnapshot
	coldStatsPeak    coldqueue.StoreStats
	conservation     ConservationReport
	totalOps         int64
}

func runB1SteadyStateMixed(tb testing.TB, p b1Params) b1Result {
	tb.Helper()
	ctx := context.Background()

	h, err := NewHarness(HarnessOptions{
		VShard:                1,
		Seed:                  p.seed,
		ColdDir:               p.coldDir,
		WALDir:                p.walDir,
		UseLocalLog:           p.useLocalLog,
		IOWorkers:             p.ioWorkers,
		SyncIO:                p.syncIO,
		MaxKHot:               p.maxKHot,
		MinKHot:               max(8, p.maxKHot/4),
		MaxStagingBytes:       4 << 20,
		PromoteThresholdBytes: 512 << 10,
	})
	if err != nil {
		tb.Fatalf("B1 NewHarness: %v", err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			tb.Errorf("B1 Close: %v", err)
		}
	}()

	pool := NewPayloadPool(p.seed, p.payloadSize)
	rng := rand.New(rand.NewPCG(p.seed^0x1111, p.seed^0x2222))
	ptrs := make([]queue.PointerKey, p.numPointers)
	for i := 0; i < p.numPointers; i++ {
		ptrs[i] = MakePointerKey(
			uint32(i%4+1),
			uint32(i%8+1),
			uint32(i%16+1),
			uint32(i%16+1),
			uint64(i+1),
			uint64(i+100),
		)
	}

	var idBuf [16]byte
	var seq uint64
	var logicalColdBytes int64
	nowMS := h.Clock.NowMS()

	// Seed cold-spilling pointers past MaxKHot so steady-state enqueues on those
	// ~5% pointers continuously spill into Tier-1 cold FIFO, while the remaining
	// ~95% pointers stay hot in DRAM.
	seedColdDepth := p.maxKHot + 24
	for i := 0; i < p.coldPointers; i++ {
		gid := MakeGroupID(nowMS, uint64(i+1))
		for k := 0; k < seedColdDepth; k++ {
			seq++
			if _, err := h.Table.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrs[i],
				ItemID:  PutItemID(&idBuf, seq),
				GroupID: gid,
				AtMS:    nowMS,
				Payload: pool.Slice(p.payloadSize, seq),
			}); err != nil {
				tb.Fatalf("B1 seed cold ptr %d: %v", i, err)
			}
			if k >= p.maxKHot {
				logicalColdBytes += int64(p.payloadSize + len(idBuf))
			}
		}
	}
	// Lightly warm hot pointers (4 items each, well below MaxKHot).
	for i := p.coldPointers; i < p.numPointers; i++ {
		gid := MakeGroupID(nowMS, uint64(i+1))
		for k := 0; k < 4; k++ {
			seq++
			if _, err := h.Table.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrs[i],
				ItemID:  PutItemID(&idBuf, seq),
				GroupID: gid,
				AtMS:    nowMS,
				Payload: pool.Slice(p.payloadSize, seq),
			}); err != nil {
				tb.Fatalf("B1 seed hot ptr %d: %v", i, err)
			}
		}
	}
	if _, _, err := h.SpillAndCheckpoint(ctx); err != nil {
		tb.Fatalf("B1 seed checkpoint: %v", err)
	}

	// Reset telemetry after seeding and capture baseline MemStats.
	h.ResetMetrics()
	logicalColdBytes = 0
	memBefore := CaptureMemStats(true)

	type cancelCandidate struct {
		ptr  queue.PointerKey
		hash queue.ItemKey
		gid  [16]byte
	}
	var cancelRing []cancelCandidate
	var peakCold coldqueue.StoreStats

	for c := 0; c < p.cycles; c++ {
		nowMS = h.Clock.NowMS()

		// Choose pointer: ~5% traffic hits cold-spilling pointers, ~95% hits hot pointers.
		isColdPtr := p.coldPointers > 0 && (c%20 == 0)
		var ptrIdx int
		if isColdPtr {
			ptrIdx = rng.IntN(p.coldPointers)
		} else {
			ptrIdx = p.coldPointers + rng.IntN(p.numPointers-p.coldPointers)
		}
		ptr := ptrs[ptrIdx]
		gid := MakeGroupID(nowMS, uint64(c+1))

		// 1. Immediate Enqueue (on cold ptr, enqueue 2 items so HeadWindow stays above K_hot and spills).
		enqCount := 1
		if isColdPtr {
			enqCount = 2
		}
		for k := 0; k < enqCount; k++ {
			seq++
			pl := pool.Slice(p.payloadSize, seq)
			t0 := time.Now()
			resp, err := h.Table.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  PutItemID(&idBuf, seq),
				GroupID: gid,
				AtMS:    nowMS,
				Payload: pl,
			})
			h.Hist.Record(OpEnqueue, time.Since(t0))
			if err != nil {
				tb.Fatalf("B1 Enqueue cycle %d: %v", c, err)
			}
			if isColdPtr {
				logicalColdBytes += int64(len(pl) + len(idBuf))
			}
			if c%25 == 0 && k == 0 && !isColdPtr {
				cancelRing = append(cancelRing, cancelCandidate{ptr: ptr, hash: resp.ItemIDHash, gid: gid})
			}
		}

		// 2. Occasional future enqueue: L0 (15s) and far-future (>60s cold wheel).
		if c%20 == 5 {
			seq++
			pl := pool.Slice(p.payloadSize, seq)
			t0 := time.Now()
			if _, err := h.Table.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  PutItemID(&idBuf, seq),
				GroupID: gid,
				AtMS:    nowMS + 15_000,
				Payload: pl,
			}); err != nil {
				tb.Fatalf("B1 L0 Enqueue cycle %d: %v", c, err)
			}
			h.Hist.Record(OpEnqueue, time.Since(t0))
		}
		if c%40 == 10 {
			seq++
			pl := pool.Slice(p.payloadSize, seq)
			t0 := time.Now()
			if _, err := h.Table.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  PutItemID(&idBuf, seq),
				GroupID: gid,
				AtMS:    nowMS + 120_000,
				Payload: pl,
			}); err != nil {
				tb.Fatalf("B1 FarFuture Enqueue cycle %d: %v", c, err)
			}
			h.Hist.Record(OpEnqueue, time.Since(t0))
			logicalColdBytes += int64(len(pl) + len(idBuf))
		}

		// 3. ClaimBatch + either (Provisional -> ConfirmLease -> AckLease) or CommitLease.
		provisional := c%2 == 0
		t0 := time.Now()
		claimResp, err := h.Table.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    2,
			Provisional: provisional,
			ClientID:    "bench-worker-1",
		})
		h.Hist.Record(OpClaimBatch, time.Since(t0))
		if err != nil {
			tb.Fatalf("B1 ClaimBatch cycle %d: %v", c, err)
		}

		for idx, it := range claimResp.Items {
			if provisional {
				t1 := time.Now()
				if err := h.Table.ConfirmLease(ctx, queue.ConfirmLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					LeaseTTLMS: 30_000,
					ClientID:   "bench-worker-1",
				}); err != nil {
					tb.Fatalf("B1 ConfirmLease cycle %d: %v", c, err)
				}
				h.Hist.Record(OpConfirmLease, time.Since(t1))

				t2 := time.Now()
				if err := h.Table.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "bench-worker-1",
				}); err != nil {
					tb.Fatalf("B1 AckLease cycle %d: %v", c, err)
				}
				h.Hist.Record(OpAckLease, time.Since(t2))
			} else if idx == 0 {
				seq++
				pl := pool.Slice(p.payloadSize, seq)
				t1 := time.Now()
				if _, err := h.Table.CommitLease(ctx, queue.CommitLeaseReq{
					Ack: queue.AckLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
						ClientID:   "bench-worker-1",
					},
					Next: []queue.EnqueueReq{{
						Pointer: ptr,
						ItemID:  PutItemID(&idBuf, seq),
						GroupID: gid,
						AtMS:    nowMS,
						Payload: pl,
					}},
				}); err != nil {
					tb.Fatalf("B1 CommitLease cycle %d: %v", c, err)
				}
				h.Hist.Record(OpCommitLease, time.Since(t1))
				if isColdPtr {
					logicalColdBytes += int64(len(pl) + len(idBuf))
				}
			} else {
				t2 := time.Now()
				if err := h.Table.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "bench-worker-1",
				}); err != nil {
					tb.Fatalf("B1 AckLease(non-prov) cycle %d: %v", c, err)
				}
				h.Hist.Record(OpAckLease, time.Since(t2))
			}
		}

		// 4. Periodic single-item and group cancellations.
		if c%50 == 49 && len(cancelRing) > 0 {
			cand := cancelRing[0]
			cancelRing = cancelRing[1:]
			if c%100 == 99 {
				t1 := time.Now()
				if err := h.Table.CancelGroup(ctx, queue.CancelGroupReq{GroupID: cand.gid}); err != nil {
					tb.Fatalf("B1 CancelGroup: %v", err)
				}
				h.Hist.Record(OpCancelGroup, time.Since(t1))
			} else {
				t1 := time.Now()
				if err := h.Table.CancelItem(ctx, queue.CancelItemReq{
					Pointer:    cand.ptr,
					ItemIDHash: cand.hash,
					GroupID:    cand.gid,
				}); err != nil {
					tb.Fatalf("B1 CancelItem: %v", err)
				}
				h.Hist.Record(OpCancelItem, time.Since(t1))
			}
		}

		// 5. Periodic clock tick, wheel promotion, and 0x13 checkpoint.
		if c > 0 && c%250 == 0 {
			if sc := h.SimClock(); sc != nil {
				sc.Advance(10 * time.Second)
			}
			if _, err := h.PromoteAllDue(ctx); err != nil {
				tb.Fatalf("B1 PromoteAllDue: %v", err)
			}
		}
		if c > 0 && c%1500 == 0 {
			if _, _, err := h.SpillAndCheckpoint(ctx); err != nil {
				tb.Fatalf("B1 SpillAndCheckpoint: %v", err)
			}
			cs := h.ColdStats()
			if cs.LiveBlocks > peakCold.LiveBlocks {
				peakCold = cs
			}
		}
	}

	// Final flush & checkpoint for the steady-state measurement window.
	if _, _, err := h.SpillAndCheckpoint(ctx); err != nil {
		tb.Fatalf("B1 final SpillAndCheckpoint: %v", err)
	}
	if cs := h.ColdStats(); cs.LiveBlocks > peakCold.LiveBlocks {
		peakCold = cs
	}

	memAfter := CaptureMemStats(false)
	coldIO := h.ColdFS.Stats()
	snap := h.TelemetrySnapshot(queue.TopKOptions{TopN: 10})
	totalOps := h.Hist.TotalOps()

	// Drain all remaining items (including future jobs) to verify 100% conservation.
	if sc := h.SimClock(); sc != nil {
		sc.Advance(5 * time.Minute)
	}
	if _, err := h.PromoteAllDue(ctx); err != nil {
		tb.Fatalf("B1 drain PromoteAllDue: %v", err)
	}
	drainAllPointers(tb, ctx, h.Table, ptrs, 128)
	reclaimEmptyColdBlocks(tb, ctx, h)

	cons, err := h.CheckConservation(true)
	if err != nil {
		tb.Fatalf("B1 conservation: %v", err)
	}

	return b1Result{
		hist:             h.Hist,
		mem:              ComputeMemDelta(memBefore, memAfter),
		coldIO:           coldIO,
		logicalColdBytes: logicalColdBytes,
		snap:             snap,
		coldStatsPeak:    peakCold,
		conservation:     cons,
		totalOps:         totalOps,
	}
}

// ============================================================================
// enqueue and drain a burst on one pointer that spills to 4 MiB 0x10 blocks
// ============================================================================

type b2Params struct {
	numItems     int
	payloadSize  int
	maxKHot      int
	promoteBytes int64
	seed         uint64
	useLocalLog  bool
}

type b2Result struct {
	hist              *OpHistograms
	mem               MemDelta
	coldIO            IOStats
	logicalBytes      int64
	ingestDur         time.Duration
	drainDur          time.Duration
	peakDedicatedBlks int64
	blocksFreed       int64
	conservation      ConservationReport
}

func runB2BurstAndDrain(tb testing.TB, p b2Params) b2Result {
	tb.Helper()
	ctx := context.Background()

	h, err := NewHarness(HarnessOptions{
		VShard:                1,
		Seed:                  p.seed,
		UseLocalLog:           p.useLocalLog,
		SyncIO:                true,
		MaxKHot:               p.maxKHot,
		MinKHot:               max(16, p.maxKHot/4),
		MaxStagingBytes:       4 << 20,
		PromoteThresholdBytes: p.promoteBytes,
	})
	if err != nil {
		tb.Fatalf("B2 NewHarness: %v", err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			tb.Errorf("B2 Close: %v", err)
		}
	}()

	pool := NewPayloadPool(p.seed, p.payloadSize)
	ptr := MakePointerKey(1, 1, 1, 1, 1, 1)
	nowMS := h.Clock.NowMS()
	gid := MakeGroupID(nowMS, 1)
	var idBuf [16]byte
	var logicalBytes int64

	memBefore := CaptureMemStats(true)

	// Phase 1: Heavy single-pointer burst triggering Tier-1 -> Tier-2 0x10 dedicated 4 MiB blocks.
	ingestStart := time.Now()
	for i := 1; i <= p.numItems; i++ {
		pl := pool.Slice(p.payloadSize, uint64(i))
		t0 := time.Now()
		if _, err := h.Table.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  PutItemID(&idBuf, uint64(i)),
			GroupID: gid,
			AtMS:    nowMS - int64(p.numItems-i),
			Payload: pl,
		}); err != nil {
			tb.Fatalf("B2 Enqueue %d: %v", i, err)
		}
		h.Hist.Record(OpEnqueue, time.Since(t0))
		logicalBytes += int64(len(pl) + len(idBuf))
	}
	if _, _, err := h.SpillAndCheckpoint(ctx); err != nil {
		tb.Fatalf("B2 SpillAndCheckpoint: %v", err)
	}
	ingestDur := time.Since(ingestStart)

	csMid := h.ColdStats()
	if csMid.DedicatedBlocks == 0 {
		tb.Fatalf("B2 expected DedicatedBlocks > 0 (0x10), got stats=%+v", csMid)
	}
	if csMid.CheckpointBlocks != 1 {
		tb.Fatalf("B2 expected CheckpointBlocks == 1 (0x13), got %d", csMid.CheckpointBlocks)
	}

	// Phase 2: Full sequential drain.
	drainStart := time.Now()
	drained := 0
	for {
		t0 := time.Now()
		resp, err := h.Table.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: 128,
			ClientID: "b2-drainer",
		})
		h.Hist.Record(OpClaimBatch, time.Since(t0))
		if err != nil {
			tb.Fatalf("B2 ClaimBatch: %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			t1 := time.Now()
			if err := h.Table.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				ClientID:   "b2-drainer",
			}); err != nil {
				tb.Fatalf("B2 AckLease: %v", err)
			}
			h.Hist.Record(OpAckLease, time.Since(t1))
			drained++
		}
	}
	drainDur := time.Since(drainStart)

	if drained != p.numItems {
		tb.Fatalf("B2 drained=%d, want %d", drained, p.numItems)
	}

	memAfter := CaptureMemStats(false)
	cons, err := h.CheckConservation(true)
	if err != nil {
		tb.Fatalf("B2 conservation: %v", err)
	}

	return b2Result{
		hist:              h.Hist,
		mem:               ComputeMemDelta(memBefore, memAfter),
		coldIO:            h.ColdFS.Stats(),
		logicalBytes:      logicalBytes,
		ingestDur:         ingestDur,
		drainDur:          drainDur,
		peakDedicatedBlks: csMid.DedicatedBlocks,
		blocksFreed:       cons.Cold.BlocksFreed,
		conservation:      cons,
	}
}

// ============================================================================
// enqueue across many pointers that spill from 64 KiB staging slabs to
// shared 0x11 blocks
// ============================================================================

type b3Params struct {
	numPointers     int
	itemsPerPtr     int
	payloadSize     int
	maxKHot         int
	maxStagingBytes int64
	seed            uint64
}

type b3Result struct {
	hist            *OpHistograms
	mem             MemDelta
	coldIO          IOStats
	logicalBytes    int64
	ingestDur       time.Duration
	drainDur        time.Duration
	maxStagingSlabs int64
	stagingCapSlabs int64
	peakSharedBlks  int64
	conservation    ConservationReport
}

func runB3ManyMediumPointers(tb testing.TB, p b3Params) b3Result {
	tb.Helper()
	ctx := context.Background()

	h, err := NewHarness(HarnessOptions{
		VShard:                1,
		Seed:                  p.seed,
		SyncIO:                true,
		MaxKHot:               p.maxKHot,
		MinKHot:               max(8, p.maxKHot/2),
		MaxStagingBytes:       p.maxStagingBytes,
		PromoteThresholdBytes: 2 << 20, // keep all medium pointers on Tier-1 0x11 shared slabs
	})
	if err != nil {
		tb.Fatalf("B3 NewHarness: %v", err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			tb.Errorf("B3 Close: %v", err)
		}
	}()

	stagingCapSlabs := p.maxStagingBytes / coldqueue.SharedSlotSize
	pool := NewPayloadPool(p.seed, p.payloadSize)
	ptrs := make([]queue.PointerKey, p.numPointers)
	for i := 0; i < p.numPointers; i++ {
		ptrs[i] = MakePointerKey(1, 1, uint32(i%8+1), uint32(i%32+1), uint64(i+1), uint64(i+1))
	}

	nowMS := h.Clock.NowMS()
	var idBuf [16]byte
	var seq uint64
	var logicalBytes int64
	var maxStagingSlabs int64
	var peakSharedBlks int64

	memBefore := CaptureMemStats(true)

	// Phase 1: Interleaved ingest across all pointers so HeadWindow overflows into
	// Tier-1 64 KiB staging slabs and LRU-flushes into 0x11 shared blocks.
	ingestStart := time.Now()
	for i := 0; i < p.numPointers; i++ {
		gid := MakeGroupID(nowMS, uint64(i+1))
		for k := 0; k < p.itemsPerPtr; k++ {
			seq++
			pl := pool.Slice(p.payloadSize, seq)
			t0 := time.Now()
			if _, err := h.Table.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrs[i],
				ItemID:  PutItemID(&idBuf, seq),
				GroupID: gid,
				AtMS:    nowMS - int64(p.itemsPerPtr-k),
				Payload: pl,
			}); err != nil {
				tb.Fatalf("B3 Enqueue ptr=%d item=%d: %v", i, k, err)
			}
			h.Hist.Record(OpEnqueue, time.Since(t0))
			if k >= p.maxKHot {
				logicalBytes += int64(len(pl) + len(idBuf))
			}
		}
		cs := h.ColdStats()
		if cs.AllocatedStagingSlabs > stagingCapSlabs {
			tb.Fatalf("B3 staging slab cap exceeded: allocated=%d > cap=%d", cs.AllocatedStagingSlabs, stagingCapSlabs)
		}
		if cs.AllocatedStagingSlabs > maxStagingSlabs {
			maxStagingSlabs = cs.AllocatedStagingSlabs
		}
		if cs.SharedSlabBlocks > peakSharedBlks {
			peakSharedBlks = cs.SharedSlabBlocks
		}
	}
	if _, _, err := h.SpillAndCheckpoint(ctx); err != nil {
		tb.Fatalf("B3 SpillAndCheckpoint: %v", err)
	}
	if cs := h.ColdStats(); cs.SharedSlabBlocks > peakSharedBlks {
		peakSharedBlks = cs.SharedSlabBlocks
	}
	ingestDur := time.Since(ingestStart)

	if peakSharedBlks == 0 {
		tb.Fatalf("B3 expected SharedSlabBlocks > 0 (0x11), got 0")
	}
	if cs := h.ColdStats(); cs.DedicatedBlocks != 0 {
		tb.Fatalf("B3 expected DedicatedBlocks == 0 for medium pointers, got %d", cs.DedicatedBlocks)
	}

	// Phase 2: Random drain order across all pointers.
	rng := rand.New(rand.NewPCG(p.seed^0x3333, p.seed^0x4444))
	order := make([]int, p.numPointers)
	for i := range order {
		order[i] = i
	}
	rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })

	drainStart := time.Now()
	drained := 0
	for _, idx := range order {
		ptr := ptrs[idx]
		for {
			t0 := time.Now()
			resp, err := h.Table.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  ptr,
				MaxItems: 64,
				ClientID: "b3-drainer",
			})
			h.Hist.Record(OpClaimBatch, time.Since(t0))
			if err != nil {
				tb.Fatalf("B3 ClaimBatch ptr=%d: %v", idx, err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				t1 := time.Now()
				if err := h.Table.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "b3-drainer",
				}); err != nil {
					tb.Fatalf("B3 AckLease ptr=%d: %v", idx, err)
				}
				h.Hist.Record(OpAckLease, time.Since(t1))
				drained++
			}
		}
	}
	drainDur := time.Since(drainStart)

	wantTotal := p.numPointers * p.itemsPerPtr
	if drained != wantTotal {
		tb.Fatalf("B3 drained=%d, want %d", drained, wantTotal)
	}

	memAfter := CaptureMemStats(false)
	cons, err := h.CheckConservation(true)
	if err != nil {
		tb.Fatalf("B3 conservation: %v", err)
	}

	return b3Result{
		hist:            h.Hist,
		mem:             ComputeMemDelta(memBefore, memAfter),
		coldIO:          h.ColdFS.Stats(),
		logicalBytes:    logicalBytes,
		ingestDur:       ingestDur,
		drainDur:        drainDur,
		maxStagingSlabs: maxStagingSlabs,
		stagingCapSlabs: stagingCapSlabs,
		peakSharedBlks:  peakSharedBlks,
		conservation:    cons,
	}
}

// ============================================================================
// fast-forward the L2 wheel without copying, then promote and drain the
// scheduled burst from 0x12 blocks
// ============================================================================

type b4Params struct {
	numJobs      int
	numPointers  int
	payloadSize  int
	promoteBytes int64
	stormBytes   int64
	seed         uint64
}

type b4Result struct {
	hist          *OpHistograms
	peakHeapMB    float64
	coldIO        IOStats
	logicalBytes  int64
	promoDur      time.Duration
	drainDur      time.Duration
	fastForwards  int64
	peakWheelBlks int64
	conservation  ConservationReport
}

func runB4MidnightCronStorm(tb testing.TB, p b4Params) b4Result {
	tb.Helper()
	ctx := context.Background()

	h, err := NewHarness(HarnessOptions{
		VShard:                1,
		Seed:                  p.seed,
		SyncIO:                true,
		MaxKHot:               512,
		MinKHot:               64,
		MaxStagingBytes:       4 << 20,
		PromoteThresholdBytes: p.promoteBytes,
		StormThresholdBytes:   p.stormBytes,
	})
	if err != nil {
		tb.Fatalf("B4 NewHarness: %v", err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			tb.Errorf("B4 Close: %v", err)
		}
	}()

	pool := NewPayloadPool(p.seed, p.payloadSize)
	ptrs := make([]queue.PointerKey, p.numPointers)
	for i := 0; i < p.numPointers; i++ {
		ptrs[i] = MakePointerKey(1, 1, 1, uint32(i%8+1), uint64(i+1), uint64(i+1))
	}

	nowMS := h.Clock.NowMS()
	// Align stormT to the start of a 2h-future hour + 15s so ±10s jitter stays
	// strictly inside the same 60-second L1 bucket (enabling zero-copy whole-block
	// L2 -> L1 fast-forward of sealed 0x12 blocks).
	hourMS := int64(3600 * 1000)
	stormHourMS := ((nowMS + 2*hourMS) / hourMS) * hourMS
	stormT := stormHourMS + 15_000

	var idBuf [16]byte
	var logicalBytes int64
	gid := MakeGroupID(nowMS, 404)

	// Phase 1: Schedule thousands of far-future jobs at T0 (+ jitter) and spill to 0x12 wheel blocks.
	for i := 1; i <= p.numJobs; i++ {
		at := stormT
		if i%2 == 0 {
			// Deterministic ±10s jitter strictly within [stormHourMS+5s, stormHourMS+25s].
			jitterSec := int64((i/2)%21) - 10
			at = stormT + jitterSec*1000
		}
		pl := pool.Slice(p.payloadSize, uint64(i))
		if _, err := h.Table.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrs[i%p.numPointers],
			ItemID:  PutItemID(&idBuf, uint64(i)),
			GroupID: gid,
			AtMS:    at,
			Payload: pl,
		}); err != nil {
			tb.Fatalf("B4 Enqueue %d: %v", i, err)
		}
		logicalBytes += int64(len(pl) + len(idBuf))
	}
	if _, _, err := h.SpillAndCheckpoint(ctx); err != nil {
		tb.Fatalf("B4 SpillAndCheckpoint: %v", err)
	}

	csWheel := h.ColdStats()
	if csWheel.WheelBlocks == 0 {
		tb.Fatalf("B4 expected WheelBlocks > 0 (0x12), got stats=%+v", csWheel)
	}

	// Phase 2: Advance clock into L2 pre-cascade window (triggers zero-copy fast-forward)
	// then past T0 (triggers storm streaming promotion).
	sc := h.SimClock()
	promoStart := time.Now()

	// Step A: L2 -> L1 pre-cascade window (4m before stormHourMS).
	if delta := (stormHourMS - 4*60*1000) - sc.NowMS(); delta > 0 {
		sc.Advance(time.Duration(delta) * time.Millisecond)
	}
	promoted1, err := h.PromoteAllDue(ctx)
	if err != nil {
		tb.Fatalf("B4 pre-cascade PromoteAllDue: %v", err)
	}

	// Step B: Advance past stormT + 60s to fire the entire storm bucket.
	if delta := (stormT + 60_000) - sc.NowMS(); delta > 0 {
		sc.Advance(time.Duration(delta) * time.Millisecond)
	}
	promoted2, err := h.PromoteAllDue(ctx)
	if err != nil {
		tb.Fatalf("B4 storm PromoteAllDue: %v", err)
	}
	promoDur := time.Since(promoStart)

	totalPromoted := promoted1 + promoted2
	if totalPromoted != p.numJobs {
		tb.Fatalf("B4 promoted=%d (pre=%d storm=%d), want %d (stats=%+v cold=%+v)",
			totalPromoted, promoted1, promoted2, p.numJobs, h.QueueStats(), h.ColdStats())
	}

	fastForwards := h.ColdStats().FastForwards
	if fastForwards == 0 {
		tb.Fatalf("B4 expected FastForwards > 0 for sealed 0x12 L2->L1 promotion, got 0")
	}

	peakMem := CaptureMemStats(false)
	peakHeapMB := float64(peakMem.HeapAllocBytes) / (1024.0 * 1024.0)

	// Phase 3: Drain all promoted jobs across all pointers.
	drainStart := time.Now()
	drained := drainAllPointers(tb, ctx, h.Table, ptrs, 128)
	drainDur := time.Since(drainStart)

	if drained != p.numJobs {
		tb.Fatalf("B4 drained=%d, want %d", drained, p.numJobs)
	}

	cons, err := h.CheckConservation(true)
	if err != nil {
		tb.Fatalf("B4 conservation: %v", err)
	}

	return b4Result{
		hist:          h.Hist,
		peakHeapMB:    peakHeapMB,
		coldIO:        h.ColdFS.Stats(),
		logicalBytes:  logicalBytes,
		promoDur:      promoDur,
		drainDur:      drainDur,
		fastForwards:  fastForwards,
		peakWheelBlks: csWheel.WheelBlocks,
		conservation:  cons,
	}
}

// ============================================================================
// drain a cold backlog after group and bulk operations cancel half of it
// and individual items are canceled
// ============================================================================

type b5Params struct {
	numGroups     int // must be divisible by 4 (25% bulk cancel, 25% group cancel, 50% live)
	itemsPerGroup int
	singleCancels int
	payloadSize   int
	maxKHot       int
	promoteBytes  int64
	seed          uint64
}

type b5Result struct {
	hist         *OpHistograms
	mem          MemDelta
	coldIO       IOStats
	logicalLive  int64
	drainDur     time.Duration
	expectedLive int
	drainedLive  int
	blocksFreed  int64
	conservation ConservationReport
}

func runB5LazyCancelAndPop(tb testing.TB, p b5Params) b5Result {
	tb.Helper()
	ctx := context.Background()

	h, err := NewHarness(HarnessOptions{
		VShard:                1,
		Seed:                  p.seed,
		SyncIO:                true,
		MaxKHot:               p.maxKHot,
		MinKHot:               max(16, p.maxKHot/4),
		MaxStagingBytes:       4 << 20,
		PromoteThresholdBytes: p.promoteBytes,
	})
	if err != nil {
		tb.Fatalf("B5 NewHarness: %v", err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			tb.Errorf("B5 Close: %v", err)
		}
	}()

	pool := NewPayloadPool(p.seed, p.payloadSize)
	ptr := MakePointerKey(1, 1, 1, 7, 1, 1)
	nowMS := h.Clock.NowMS()
	const tsBase int64 = 1_700_000_000_000

	qGroups := p.numGroups / 4
	bulkGroups := qGroups
	groupCancelGroups := qGroups

	var idBuf [16]byte
	var seq uint64
	groupIDs := make([][16]byte, p.numGroups)
	type itemRef struct {
		hash queue.ItemKey
		gid  [16]byte
	}
	var singleCancelTargets []itemRef

	// Phase 1: Enqueue cold backlog across numGroups with distinct ULID timestamp bands:
	//   [0, bulkGroups):                 tsBase + [0..999]        -> BulkCancel
	//   [bulkGroups, 2*qGroups):         tsBase + [5000..5999]    -> CancelGroup
	//   [2*qGroups, numGroups):          tsBase + [10000..10999]  -> live (minus singleCancels)
	for g := 0; g < p.numGroups; g++ {
		var ts int64
		switch {
		case g < bulkGroups:
			ts = tsBase + int64(g%1000)
		case g < bulkGroups+groupCancelGroups:
			ts = tsBase + 5000 + int64(g%1000)
		default:
			ts = tsBase + 10000 + int64(g%1000)
		}
		gid := MakeGroupID(ts, uint64(g+1))
		groupIDs[g] = gid

		for k := 0; k < p.itemsPerGroup; k++ {
			seq++
			resp, err := h.Table.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  PutItemID(&idBuf, seq),
				GroupID: gid,
				AtMS:    nowMS - int64(p.numGroups-g),
				Payload: pool.Slice(p.payloadSize, seq),
			})
			if err != nil {
				tb.Fatalf("B5 Enqueue g=%d k=%d: %v", g, k, err)
			}
			if g >= bulkGroups+groupCancelGroups && k == 0 && len(singleCancelTargets) < p.singleCancels {
				singleCancelTargets = append(singleCancelTargets, itemRef{
					hash: resp.ItemIDHash,
					gid:  gid,
				})
			}
		}
	}
	if _, _, err := h.SpillAndCheckpoint(ctx); err != nil {
		tb.Fatalf("B5 SpillAndCheckpoint: %v", err)
	}
	if qs := h.QueueStats(); qs.ColdItemCount == 0 {
		tb.Fatalf("B5 expected ColdItemCount > 0 after spill, got %+v", qs)
	}

	// Reset I/O & histograms to measure cancellation + lazy-skipping drain cleanly.
	h.ResetMetrics()
	memBefore := CaptureMemStats(true)

	// Phase 2A: O(1) BulkCancel covering first 25% of groups.
	t0 := time.Now()
	if err := h.Table.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: ptr.Scope.L4,
		StartMS:    tsBase,
		EndMS:      tsBase + 1000,
	}); err != nil {
		tb.Fatalf("B5 BulkCancel: %v", err)
	}
	h.Hist.Record(OpBulkCancel, time.Since(t0))

	// Phase 2B: CancelGroup covering second 25% of groups (50% total group+bulk canceled).
	for g := bulkGroups; g < bulkGroups+groupCancelGroups; g++ {
		t1 := time.Now()
		if err := h.Table.CancelGroup(ctx, queue.CancelGroupReq{GroupID: groupIDs[g]}); err != nil {
			tb.Fatalf("B5 CancelGroup %d: %v", g, err)
		}
		h.Hist.Record(OpCancelGroup, time.Since(t1))
	}

	// Phase 2C: Single-item cancels via CancelItem.
	for _, tgt := range singleCancelTargets {
		t1 := time.Now()
		if err := h.Table.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: tgt.hash,
			GroupID:    tgt.gid,
		}); err != nil {
			tb.Fatalf("B5 CancelItem: %v", err)
		}
		h.Hist.Record(OpCancelItem, time.Since(t1))
	}

	expectedLive := (p.numGroups-bulkGroups-groupCancelGroups)*p.itemsPerGroup - len(singleCancelTargets)
	if qs := h.QueueStats(); qs.BacklogSize < int64(expectedLive) || qs.HotItemCount+qs.L0ItemCount > int64(expectedLive) {
		tb.Fatalf("B5 post-cancel BacklogSize=%d below expectedLive=%d (stats=%+v)", qs.BacklogSize, expectedLive, qs)
	}

	// Phase 3: Drain remaining live items.
	drainStart := time.Now()
	drained := 0
	for {
		t1 := time.Now()
		resp, err := h.Table.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: 128,
			ClientID: "b5-drainer",
		})
		h.Hist.Record(OpClaimBatch, time.Since(t1))
		if err != nil {
			tb.Fatalf("B5 ClaimBatch: %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			t2 := time.Now()
			if err := h.Table.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				ClientID:   "b5-drainer",
			}); err != nil {
				tb.Fatalf("B5 AckLease: %v", err)
			}
			h.Hist.Record(OpAckLease, time.Since(t2))
			drained++
		}
	}
	drainDur := time.Since(drainStart)

	if drained != expectedLive {
		tb.Fatalf("B5 drained=%d, want %d (stats=%+v)", drained, expectedLive, h.QueueStats())
	}
	reclaimEmptyColdBlocks(tb, ctx, h)

	memAfter := CaptureMemStats(false)
	cons, err := h.CheckConservation(true)
	if err != nil {
		tb.Fatalf("B5 conservation: %v", err)
	}

	return b5Result{
		hist:         h.Hist,
		mem:          ComputeMemDelta(memBefore, memAfter),
		coldIO:       h.ColdFS.Stats(),
		logicalLive:  int64(expectedLive * (p.payloadSize + len(idBuf))),
		drainDur:     drainDur,
		expectedLive: expectedLive,
		drainedLive:  drained,
		blocksFreed:  cons.Cold.BlocksFreed,
		conservation: cons,
	}
}

// --- Shared Drain / Reclamation Helpers ---

func drainAllPointers(tb testing.TB, ctx context.Context, tbl *queueengine.Table, ptrs []queue.PointerKey, batchSize int) int {
	tb.Helper()
	total := 0
	for _, ptr := range ptrs {
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  ptr,
				MaxItems: batchSize,
				ClientID: "bench-drain",
			})
			if err != nil {
				tb.Fatalf("drain ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "bench-drain",
				}); err != nil {
					tb.Fatalf("drain AckLease: %v", err)
				}
				total++
			}
		}
	}
	return total
}

// reclaimEmptyColdBlocks runs DefragStep if any partially-canceled blocks remain
// after all live items have been drained.
func reclaimEmptyColdBlocks(tb testing.TB, ctx context.Context, h *Harness) {
	tb.Helper()
	allCanceled := func(_ *coldqueue.ColdItem) bool { return true }
	for i := 0; i < 16; i++ {
		cs := h.ColdStats()
		if cs.LiveBlocks-cs.CheckpointBlocks == 0 {
			return
		}
		reclaimed, err := h.Cold.DefragStep(ctx, h.Clock.NowMS(), allCanceled)
		if err != nil {
			tb.Fatalf("DefragStep: %v", err)
		}
		if reclaimed == 0 {
			return
		}
	}
}

// ============================================================================
// End-to-End Benchmarks B1 - B5
// ============================================================================

func BenchmarkB1_SteadyStateMixed(b *testing.B) {
	b.ReportAllocs()
	var last b1Result
	for iter := 0; iter < b.N; iter++ {
		last = runB1SteadyStateMixed(b, b1Params{
			numPointers:  128,
			coldPointers: 8,
			cycles:       3000,
			payloadSize:  512,
			maxKHot:      32,
			seed:         uint64(101 + iter),
			syncIO:       true,
		})
	}
	enq := last.hist.Summary(OpEnqueue)
	clm := last.hist.Summary(OpClaimBatch)
	ack := last.hist.Summary(OpAckLease)
	cmt := last.hist.Summary(OpCommitLease)

	b.ReportMetric(Micros(enq.P50), "enq_p50_us")
	b.ReportMetric(Micros(enq.P99), "enq_p99_us")
	b.ReportMetric(Micros(enq.P999), "enq_p999_us")
	b.ReportMetric(Micros(clm.P50), "claim_p50_us")
	b.ReportMetric(Micros(clm.P99), "claim_p99_us")
	b.ReportMetric(Micros(clm.P999), "claim_p999_us")
	b.ReportMetric(Micros(ack.P50), "ack_p50_us")
	b.ReportMetric(Micros(cmt.P50), "commit_p50_us")
	b.ReportMetric(last.mem.HeapAllocMB, "heap_mb")
	b.ReportMetric(last.mem.GCPauseMS, "gc_pause_ms")
	b.ReportMetric(last.coldIO.WriteAmplification(last.logicalColdBytes), "cold_wa")
	b.ReportMetric(float64(last.coldIO.FdatasyncOps), "fdatasyncs")
}

func BenchmarkB2_BurstAndDrain(b *testing.B) {
	b.ReportAllocs()
	const numItems = 10_000
	var last b2Result
	for iter := 0; iter < b.N; iter++ {
		last = runB2BurstAndDrain(b, b2Params{
			numItems:     numItems,
			payloadSize:  512,
			maxKHot:      256,
			promoteBytes: 512 << 10,
			seed:         uint64(201 + iter),
		})
	}
	enq := last.hist.Summary(OpEnqueue)
	clm := last.hist.Summary(OpClaimBatch)
	ingestOPS := float64(numItems) / last.ingestDur.Seconds()
	drainOPS := float64(numItems) / last.drainDur.Seconds()

	b.ReportMetric(ingestOPS, "ingest_ops/s")
	b.ReportMetric(drainOPS, "drain_ops/s")
	b.ReportMetric(last.coldIO.WriteAmplification(last.logicalBytes), "cold_wa")
	b.ReportMetric(last.coldIO.ReadAmplification(last.logicalBytes), "cold_ra")
	b.ReportMetric(float64(last.peakDedicatedBlks), "peak_0x10_blks")
	b.ReportMetric(float64(last.blocksFreed), "blks_freed")
	b.ReportMetric(float64(last.conservation.DataLiveBlocks()), "leaked_blks")
	b.ReportMetric(Micros(enq.P99), "enq_p99_us")
	b.ReportMetric(Micros(clm.P99), "claim_p99_us")
	b.ReportMetric(last.mem.HeapAllocMB, "heap_mb")
}

func BenchmarkB3_ManyMediumPointers(b *testing.B) {
	b.ReportAllocs()
	const (
		numPointers = 256
		itemsPerPtr = 96
		totalItems  = numPointers * itemsPerPtr
	)
	var last b3Result
	for iter := 0; iter < b.N; iter++ {
		last = runB3ManyMediumPointers(b, b3Params{
			numPointers:     numPointers,
			itemsPerPtr:     itemsPerPtr,
			payloadSize:     512,
			maxKHot:         12,
			maxStagingBytes: 2 << 20, // 32 × 64 KiB staging slabs max
			seed:            uint64(301 + iter),
		})
	}
	ingestOPS := float64(totalItems) / last.ingestDur.Seconds()
	drainOPS := float64(totalItems) / last.drainDur.Seconds()

	b.ReportMetric(ingestOPS, "ingest_ops/s")
	b.ReportMetric(drainOPS, "drain_ops/s")
	b.ReportMetric(float64(last.maxStagingSlabs), "max_staging_slabs")
	b.ReportMetric(float64(last.stagingCapSlabs), "cap_staging_slabs")
	b.ReportMetric(float64(last.peakSharedBlks), "peak_0x11_blks")
	b.ReportMetric(last.coldIO.WriteAmplification(last.logicalBytes), "cold_wa")
	b.ReportMetric(last.coldIO.ReadAmplification(last.logicalBytes), "cold_ra")
	b.ReportMetric(float64(last.conservation.DataLiveBlocks()), "leaked_blks")
	b.ReportMetric(last.mem.HeapAllocMB, "heap_mb")
}

func BenchmarkB4_MidnightCronStorm(b *testing.B) {
	b.ReportAllocs()
	const numJobs = 10_000
	var last b4Result
	for iter := 0; iter < b.N; iter++ {
		last = runB4MidnightCronStorm(b, b4Params{
			numJobs:      numJobs,
			numPointers:  64,
			payloadSize:  512,
			promoteBytes: 256 << 10,
			stormBytes:   1 << 20,
			seed:         uint64(401 + iter),
		})
	}
	promoOPS := float64(numJobs) / last.promoDur.Seconds()
	drainOPS := float64(numJobs) / last.drainDur.Seconds()

	b.ReportMetric(float64(last.fastForwards), "fast_forwards")
	b.ReportMetric(promoOPS, "promo_ops/s")
	b.ReportMetric(drainOPS, "drain_ops/s")
	b.ReportMetric(float64(last.peakWheelBlks), "peak_0x12_blks")
	b.ReportMetric(last.peakHeapMB, "peak_heap_mb")
	b.ReportMetric(last.coldIO.WriteAmplification(last.logicalBytes), "cold_wa")
	b.ReportMetric(last.coldIO.ReadAmplification(last.logicalBytes), "cold_ra")
	b.ReportMetric(float64(last.conservation.DataLiveBlocks()), "leaked_blks")
}

func BenchmarkB5_LazyCancelAndPop(b *testing.B) {
	b.ReportAllocs()
	var last b5Result
	for iter := 0; iter < b.N; iter++ {
		last = runB5LazyCancelAndPop(b, b5Params{
			numGroups:     200,
			itemsPerGroup: 50,
			singleCancels: 100,
			payloadSize:   512,
			maxKHot:       64,
			promoteBytes:  512 << 10,
			seed:          uint64(501 + iter),
		})
	}
	cg := last.hist.Summary(OpCancelGroup)
	ci := last.hist.Summary(OpCancelItem)
	bc := last.hist.Summary(OpBulkCancel)
	drainOPS := float64(last.drainedLive) / last.drainDur.Seconds()

	b.ReportMetric(Micros(cg.P50), "cancel_grp_p50_us")
	b.ReportMetric(Micros(cg.P99), "cancel_grp_p99_us")
	b.ReportMetric(Micros(ci.P50), "cancel_item_p50_us")
	b.ReportMetric(Micros(bc.P50), "bulk_cancel_us")
	b.ReportMetric(drainOPS, "drain_ops/s")
	b.ReportMetric(last.coldIO.ReadAmplification(last.logicalLive), "cold_ra")
	b.ReportMetric(float64(last.blocksFreed), "blks_freed")
	b.ReportMetric(float64(last.conservation.Queue.BacklogSize), "backlog_after")
	b.ReportMetric(last.mem.HeapAllocMB, "heap_mb")
}

// ============================================================================
// Unit & Smoke Tests (-race and -tags lockrank verified)
// ============================================================================

func TestQueueBenchSmoke(t *testing.T) {
	t.Run("CountingFileStore_SimFS_and_OSFS", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			fs   sys.FileStore
		}{
			{name: "SimFS", fs: sim.NewSimFS(sim.NewRand(7))},
			{name: "OSFileStore", fs: mustOSFS(t)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfs := NewCountingFileStore(tc.fs)
				lock, err := cfs.Lock("test.lock")
				if err != nil {
					t.Fatalf("Lock: %v", err)
				}
				defer func() { _ = lock.Close() }()

				f, err := cfs.Open("block-0001.dat")
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				wbuf := make([]byte, coldqueue.PageSize)
				for i := range wbuf {
					wbuf[i] = byte(i)
				}
				if _, err := f.Pwrite(wbuf, 0); err != nil {
					t.Fatalf("Pwrite: %v", err)
				}
				if err := f.Fdatasync(); err != nil {
					t.Fatalf("Fdatasync: %v", err)
				}
				rbuf := make([]byte, coldqueue.PageSize)
				if _, err := f.Pread(rbuf, 0); err != nil {
					t.Fatalf("Pread: %v", err)
				}
				if err := f.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				if err := cfs.SyncDir(); err != nil {
					t.Fatalf("SyncDir: %v", err)
				}

				if cfs.BytesWritten() != coldqueue.PageSize || cfs.PwriteOps() != 1 {
					t.Fatalf("write counters: bytes=%d ops=%d", cfs.BytesWritten(), cfs.PwriteOps())
				}
				if cfs.BytesRead() != coldqueue.PageSize || cfs.PreadOps() != 1 {
					t.Fatalf("read counters: bytes=%d ops=%d", cfs.BytesRead(), cfs.PreadOps())
				}
				if cfs.FdatasyncOps() != 1 || cfs.SyncDirOps() != 1 {
					t.Fatalf("sync counters: fdatasync=%d syncdir=%d", cfs.FdatasyncOps(), cfs.SyncDirOps())
				}
				if wa := cfs.WriteAmplification(coldqueue.PageSize / 2); wa != 2.0 {
					t.Fatalf("WriteAmplification = %v, want 2.0", wa)
				}
				cfs.Reset()
				if cfs.BytesWritten() != 0 || cfs.BytesRead() != 0 {
					t.Fatalf("Reset did not zero counters")
				}
			})
		}
	})

	t.Run("B1_SteadyStateMixed_LocalLog", func(t *testing.T) {
		res := runB1SteadyStateMixed(t, b1Params{
			numPointers:  32,
			coldPointers: 4,
			cycles:       300,
			payloadSize:  256,
			maxKHot:      16,
			seed:         11,
			useLocalLog:  true,
			ioWorkers:    2,
			syncIO:       false,
		})
		if res.totalOps == 0 {
			t.Fatalf("expected recorded ops > 0")
		}
		if res.coldIO.BytesWritten == 0 {
			t.Fatalf("expected cold writes > 0")
		}
		if len(res.snap.TopAccounts) == 0 || len(res.snap.EnvLittlesLaw) == 0 {
			t.Fatalf("expected non-empty TelemetrySnapshot (accounts=%d envs=%d)",
				len(res.snap.TopAccounts), len(res.snap.EnvLittlesLaw))
		}
	})

	t.Run("B1_SteadyStateMixed_RealWAL_OSFS", func(t *testing.T) {
		res := runB1SteadyStateMixed(t, b1Params{
			numPointers:  16,
			coldPointers: 2,
			cycles:       120,
			payloadSize:  256,
			maxKHot:      16,
			seed:         12,
			coldDir:      t.TempDir(),
			walDir:       t.TempDir(),
			ioWorkers:    2,
			syncIO:       false,
		})
		if res.coldIO.BytesWritten == 0 {
			t.Fatalf("expected real OS cold writes > 0")
		}
		if res.conservation.DataLiveBlocks() != 0 {
			t.Fatalf("expected 0 leaked data blocks, got %d", res.conservation.DataLiveBlocks())
		}
	})

	t.Run("B2_BurstAndDrain", func(t *testing.T) {
		res := runB2BurstAndDrain(t, b2Params{
			numItems:     2500,
			payloadSize:  512,
			maxKHot:      128,
			promoteBytes: 128 << 10,
			seed:         21,
		})
		if res.peakDedicatedBlks == 0 {
			t.Fatalf("expected 0x10 dedicated blocks > 0")
		}
		if res.conservation.DataLiveBlocks() != 0 {
			t.Fatalf("expected 0 leaked data blocks")
		}
	})

	t.Run("B3_ManyMediumPointers", func(t *testing.T) {
		res := runB3ManyMediumPointers(t, b3Params{
			numPointers:     64,
			itemsPerPtr:     64,
			payloadSize:     512,
			maxKHot:         16,
			maxStagingBytes: 512 << 10, // 8 slabs cap
			seed:            31,
		})
		if res.peakSharedBlks == 0 {
			t.Fatalf("expected 0x11 shared blocks > 0")
		}
		if res.maxStagingSlabs > res.stagingCapSlabs {
			t.Fatalf("staging cap violated: %d > %d", res.maxStagingSlabs, res.stagingCapSlabs)
		}
	})

	t.Run("B4_MidnightCronStorm", func(t *testing.T) {
		// 5000 items × 1024 B (~5.4 MiB) guarantees sealing >= 1 full 4 MiB 0x12 wheel block
		// and exercising zero-copy L2->L1 fast-forward + storm streaming promotion quickly.
		res := runB4MidnightCronStorm(t, b4Params{
			numJobs:      5000,
			numPointers:  32,
			payloadSize:  1024,
			promoteBytes: 256 << 10,
			stormBytes:   1 << 20,
			seed:         41,
		})
		if res.fastForwards == 0 {
			t.Fatalf("expected fastForwards > 0")
		}
		if res.peakWheelBlks == 0 {
			t.Fatalf("expected 0x12 wheel blocks > 0")
		}
	})

	t.Run("B5_LazyCancelAndPop", func(t *testing.T) {
		res := runB5LazyCancelAndPop(t, b5Params{
			numGroups:     100,
			itemsPerGroup: 30,
			singleCancels: 50,
			payloadSize:   512,
			maxKHot:       64,
			promoteBytes:  128 << 10,
			seed:          51,
		})
		if res.drainedLive != res.expectedLive {
			t.Fatalf("drained=%d, want %d", res.drainedLive, res.expectedLive)
		}
		if res.conservation.Queue.BacklogSize != 0 {
			t.Fatalf("expected BacklogSize == 0, got %d", res.conservation.Queue.BacklogSize)
		}
	})
}

func mustOSFS(t *testing.T) sys.FileStore {
	t.Helper()
	fs, err := sys.NewOSFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewOSFileStore: %v", err)
	}
	return fs
}

// Keep fmt referenced if needed for future verbose diagnostics.
var _ = fmt.Sprintf
