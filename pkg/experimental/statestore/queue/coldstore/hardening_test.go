package coldstore

import (
	"bytes"
	"context"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func TestSSTIngestSyncsColdLogBeforeCrash(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 128<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 2 << 20,
	}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()
	if err := h.memPool.DBForGroup(1).Flush(); err != nil {
		t.Fatalf("MemDB.Flush init: %v", err)
	}

	const count = 40
	for i := uint64(1); i <= count; i++ {
		if err := h.store.Spill(ctx, SpillEntry{
			QueueID:    (i % 4) + 1,
			AtMS:       1000 + int64(i*10),
			ItemKey:    makeTestItemKey(i),
			EnqueueSeq: i,
			WALSeq:     i,
			EncodedLen: 512,
			Payload:    makePayload(i, 512),
		}); err != nil {
			t.Fatalf("Spill %d: %v", i, err)
		}
	}

	// Call FlushPendingSST directly without calling FlushAndSync or Seal first.
	// FlushPendingSST must sync coldlog before ingesting the SST into Pebble.
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// Abrupt power loss immediately after SST ingest.
	h.fs.Crash(sim.PowerLossDropAll)
	if err := h.memPool.DBForGroup(1).Crash(); err != nil {
		t.Fatalf("MemDB.Crash: %v", err)
	}

	recClog, err := coldlog.Open(coldlog.Config{
		FS:                 h.fs,
		Clock:              h.clk,
		IOPool:             h.ioPool,
		ReadPool:           h.readPool,
		PartitionID:        1,
		Epoch:              2,
		SegmentTargetBytes: 128 << 10,
	})
	if err != nil {
		t.Fatalf("reopen coldlog: %v", err)
	}
	defer func() { _ = recClog.Close() }()

	recPart, err := h.memPool.OpenPartition(1, partition.PartitionID(1))
	if err != nil {
		t.Fatalf("reopen MemPartition: %v", err)
	}
	defer func() { _ = recPart.Close() }()

	recStore, err := Open(Config{
		ColdLog: recClog,
		Mem:     recPart,
		Clock:   h.clk,
	})
	if err != nil {
		t.Fatalf("reopen coldstore: %v", err)
	}
	defer func() { _ = recStore.Close() }()

	for i := uint64(1); i <= count; i++ {
		qID := (i % 4) + 1
		it, ok, err := recStore.LookupExactItem(ctx, qID, makeTestItemKey(i), i)
		if err != nil || !ok {
			t.Fatalf("recovered item %d missing: ok=%v err=%v", i, ok, err)
		}
		lease, err := recStore.ReadPayloadBatch(ctx, qID, []coldlog.PayloadRef{it.Ref})
		if err != nil {
			t.Fatalf("recovered ReadPayloadBatch %d failed (dangling segment ref?): %v", i, err)
		}
		if !bytes.Equal(lease.Payload(0), makePayload(i, 512)) {
			lease.Release()
			t.Fatalf("recovered item %d payload mismatch", i)
		}
		lease.Release()
	}
}

func TestMonotonicPersistedNextSegIDAcrossRecycleAndRestart(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 1 << 20,
	}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()
	if err := h.memPool.DBForGroup(1).Flush(); err != nil {
		t.Fatalf("MemDB.Flush init: %v", err)
	}

	var maxSegID uint64
	var seq uint64
	for round := 0; round < 3; round++ {
		seq++
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    1,
			AtMS:       1000 + int64(seq),
			ItemKey:    makeTestItemKey(seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			EncodedLen: 512,
			Payload:    makePayload(seq, 512),
		}); err != nil {
			t.Fatalf("PutDirectCold %d: %v", round, err)
		}
		if err := h.store.FlushAndSeal(ctx); err != nil {
			t.Fatalf("FlushAndSeal %d: %v", round, err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST %d: %v", round, err)
		}
		it, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(seq), seq)
		if err != nil || !ok {
			t.Fatalf("LookupExactItem %d: ok=%v err=%v", round, ok, err)
		}
		if it.Ref.SegmentID > maxSegID {
			maxSegID = it.Ref.SegmentID
		}
		if err := h.store.DeleteItemWithWALSeq(ctx, 1, it.AtMS, it.ItemKey, it.EnqueueSeq, seq+100); err != nil {
			t.Fatalf("DeleteItem %d: %v", round, err)
		}
	}

	// Recycle all segments so coldlog directory is empty, then flush index and close.
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{}); err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}
	if segs := h.clog.ListSegments(); len(segs) != 0 {
		t.Fatalf("expected 0 coldlog segments before restart, got %d", len(segs))
	}
	if err := h.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	if err := h.clog.Close(); err != nil {
		t.Fatalf("Close coldlog: %v", err)
	}
	h.store = nil
	h.clog = nil

	// Reopen with empty coldlog directory: coldstore.Open must restore NextSegID from StoreMeta.
	recClog, err := coldlog.Open(coldlog.Config{
		FS:                 h.fs,
		Clock:              h.clk,
		IOPool:             h.ioPool,
		ReadPool:           h.readPool,
		PartitionID:        1,
		Epoch:              2,
		SegmentTargetBytes: 64 << 10,
	})
	if err != nil {
		t.Fatalf("reopen coldlog: %v", err)
	}
	defer func() { _ = recClog.Close() }()

	recStore, err := Open(Config{
		ColdLog:             recClog,
		Mem:                 h.memPart,
		Clock:               h.clk,
		DisableAutoSSTFlush: true,
	})
	if err != nil {
		t.Fatalf("reopen coldstore: %v", err)
	}
	defer func() { _ = recStore.Close() }()

	seq++
	if _, err := recStore.PutDirectCold(ctx, SpillEntry{
		QueueID:    1,
		AtMS:       2000,
		ItemKey:    makeTestItemKey(seq),
		EnqueueSeq: seq,
		WALSeq:     seq,
		EncodedLen: 512,
		Payload:    makePayload(seq, 512),
	}); err != nil {
		t.Fatalf("PutDirectCold after restart: %v", err)
	}
	if err := recStore.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync after restart: %v", err)
	}
	itAfter, ok, err := recStore.LookupExactItem(ctx, 1, makeTestItemKey(seq), seq)
	if err != nil || !ok {
		t.Fatalf("LookupExactItem after restart: ok=%v err=%v", ok, err)
	}
	if itAfter.Ref.SegmentID <= maxSegID {
		t.Fatalf("segment ID reused after full recycle + restart: got %d, want > %d", itAfter.Ref.SegmentID, maxSegID)
	}
}

func TestPutDirectColdReadAmplification512Queues(t *testing.T) {
	ctx := context.Background()
	const (
		numQueues       = 512
		heavyQueueCount = 16
		heavyItemsPerQ  = 512 // 1 MiB per heavy queue -> promotes at 256 KiB
		lightItemsPerQ  = 4
		payloadSize     = 2048
	)

	h := newTestHarness(t, true, 4<<20, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	}, func(c *Config) {
		c.SpillChunkBytes = DefaultSpillChunkBytes
		c.SpillPoolMaxBytes = DefaultSpillPoolMaxBytes
		c.HeavyPointerThresholdBytes = DefaultHeavyPointerThresholdBytes
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	// Verify immediate RYOW visibility while item sits in SpillPool before FlushSpillBuffers.
	ryowKey := makeTestItemKey(999_999)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID:    9999,
		AtMS:       500,
		ItemKey:    ryowKey,
		EnqueueSeq: 1,
		WALSeq:     1,
		EncodedLen: 64,
		Payload:    makePayload(1, 64),
	}); err != nil {
		t.Fatalf("PutDirectCold RYOW: %v", err)
	}
	if !h.store.HasItem(9999, ryowKey) {
		t.Fatalf("HasItem missed buffered PutDirectCold item")
	}
	if eligs, err := h.store.ScanDueEligibility(ctx, 1000, 10); err != nil || len(eligs) != 1 || eligs[0].QueueID != 9999 {
		t.Fatalf("ScanDueEligibility missed buffered PutDirectCold item: %+v err=%v", eligs, err)
	}
	if it, ok, err := h.store.LookupExactItem(ctx, 9999, ryowKey, 1); err != nil || !ok || it.Ref.SegmentID == 0 {
		t.Fatalf("LookupExactItem RYOW failed: it=%+v ok=%v err=%v", it, ok, err)
	}
	if err := h.store.DeleteItem(ctx, 9999, 500, ryowKey, 1); err != nil {
		t.Fatalf("DeleteItem RYOW: %v", err)
	}

	// Interleave 512 queues with equal deadlines via PutDirectCold.
	deadline := h.clk.NowMS() + 5000
	var seq uint64 = 10
	for round := 0; round < heavyItemsPerQ; round++ {
		for q := uint64(1); q <= numQueues; q++ {
			if q > heavyQueueCount && round >= lightItemsPerQ {
				continue
			}
			seq++
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID:    q,
				AtMS:       deadline,
				ItemKey:    makeTestItemKey(seq),
				EnqueueSeq: seq,
				WALSeq:     seq,
				EncodedLen: payloadSize,
				Payload:    makePayload(seq, payloadSize),
			}); err != nil {
				t.Fatalf("PutDirectCold q=%d round=%d: %v", q, round, err)
			}
		}
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	if prom := h.store.Stats().HeavyQueuePromotions; prom != heavyQueueCount {
		t.Fatalf("HeavyQueuePromotions via PutDirectCold = %d, want %d", prom, heavyQueueCount)
	}

	// Drain heavy queues in (QueueID, AtMS, ItemKey) order and measure cold read amplification.
	var totalPayloadBytes uint64
	bytesReadBefore := h.fs.Stats().BytesRead
	for q := uint64(1); q <= heavyQueueCount; q++ {
		items, err := h.store.ScanDueOrder(ctx, q, math.MaxInt64, heavyItemsPerQ+10)
		if err != nil {
			t.Fatalf("ScanDueOrder q=%d: %v", q, err)
		}
		if len(items) != heavyItemsPerQ {
			t.Fatalf("ScanDueOrder q=%d len=%d, want %d", q, len(items), heavyItemsPerQ)
		}
		const batchSize = 64
		for start := 0; start < len(items); start += batchSize {
			end := min(start+batchSize, len(items))
			refs := make([]coldlog.PayloadRef, end-start)
			for i := start; i < end; i++ {
				refs[i-start] = items[i].Ref
			}
			lease, err := h.store.ReadPayloadBatch(ctx, q, refs)
			if err != nil {
				t.Fatalf("ReadPayloadBatch q=%d [%d:%d]: %v", q, start, end, err)
			}
			for i := 0; i < lease.Len(); i++ {
				p := lease.Payload(i)
				if !bytes.Equal(p, makePayload(items[start+i].EnqueueSeq, payloadSize)) {
					lease.Release()
					t.Fatalf("payload mismatch q=%d seq=%d", q, items[start+i].EnqueueSeq)
				}
				totalPayloadBytes += uint64(len(p))
			}
			lease.Release()
		}
	}

	diskBytesRead := h.fs.Stats().BytesRead - bytesReadBefore
	coldRA := float64(diskBytesRead) / float64(totalPayloadBytes)
	t.Logf("PutDirectCold 512-queue drain: diskRead=%d logicalPayload=%d cold_ra=%.3fx",
		diskBytesRead, totalPayloadBytes, coldRA)
	if coldRA > 1.25 {
		t.Fatalf("PutDirectCold cold_ra = %.3fx, want <= 1.25x", coldRA)
	}
}

func TestSSTStormNoL0PileupAndNoMetaInBulkSST(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 256<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 2 << 20,
	}, func(c *Config) {
		c.MaxSSTDueSpanMS = 30_000
		c.MinEntriesForDueSpanSST = 512
		c.MinBytesForDueSpanSST = 256 << 10
		c.MaxPendingDeltaAge = time.Hour
		c.MaxPendingDeltaEntries = 1000
		c.DeferAutoSSTFlush = true
	})
	defer h.close()

	// Insert 200 items spanning 10 minutes (> 30s due span) -> below 512-entry / 256 KiB floor,
	// so NO tiny 9-key SST storm may fire.
	for i := uint64(1); i <= 200; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    (i % 10) + 1,
			AtMS:       int64(i * 3_000),
			ItemKey:    makeTestItemKey(i),
			EnqueueSeq: i,
			WALSeq:     i,
			EncodedLen: 128,
			Payload:    makePayload(i, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
	}
	if err := h.store.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("FlushSpillBuffers: %v", err)
	}
	if st := h.store.Stats(); st.SSTIngests != 0 {
		t.Fatalf("tiny due-span SST storm fired: SSTIngests=%d, want 0 below floor", st.SSTIngests)
	}
	if h.store.NeedsSSTFlush() {
		t.Fatalf("NeedsSSTFlush() = true below due-span floor, want false")
	}

	// Verify buildSortedSSTEntries never emits any 0x7C metadata keys into bulk SSTs.
	h.store.metaMu.Lock()
	snapItems := make([]ColdItem, 0, len(h.store.pendingExact))
	for _, it := range h.store.pendingExact {
		snapItems = append(snapItems, *it)
	}
	h.store.metaMu.Unlock()
	kvEntries, _, _, _, _, _, err := h.store.buildSortedSSTEntries(snapItems)
	if err != nil {
		t.Fatalf("buildSortedSSTEntries: %v", err)
	}
	for _, e := range kvEntries {
		if len(e.Key) > 0 && e.Key[0] == FamilyMeta {
			t.Fatalf("bulk SST entry contained 0x7C metadata key %x", e.Key)
		}
	}

	// Cross the entry floor (600 total items spanning >30s) with DeferAutoSSTFlush=true:
	// synchronous writes do not stall in IngestSortedSST, while NeedsSSTFlush() becomes true.
	for i := uint64(201); i <= 600; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    (i % 10) + 1,
			AtMS:       int64(i * 3_000),
			ItemKey:    makeTestItemKey(i),
			EnqueueSeq: i,
			WALSeq:     i,
			EncodedLen: 128,
			Payload:    makePayload(i, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
	}
	if err := h.store.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("FlushSpillBuffers 2: %v", err)
	}
	if st := h.store.Stats(); st.SSTIngests != 0 {
		t.Fatalf("DeferAutoSSTFlush allowed synchronous SST ingest (%d) below hard cap", st.SSTIngests)
	}
	if !h.store.NeedsSSTFlush() {
		t.Fatalf("expected NeedsSSTFlush() == true once due-span entry floor reached")
	}

	// Explicit maintenance FlushPendingSST ingests cleanly with 0 write stalls and low L0 count.
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	health := h.pebPool.HealthStats()
	comp := h.pebPool.CompactionStats()
	st := h.store.Stats()
	t.Logf("SST storm check: sstIngests=%d l0Files=%d l0Sublevels=%d writeStalls=%d metaIndexBytes=%d",
		st.SSTIngests, comp.L0Files, comp.L0Sublevels, health.WriteStallCount, st.MetaIndexBytesWritten)
	if st.SSTIngests != 1 {
		t.Fatalf("expected 1 bulk SST ingest, got %d", st.SSTIngests)
	}
	if health.WriteStallCount != 0 || st.WriteStalls != 0 {
		t.Fatalf("expected 0 write stalls, got pool=%d store=%d", health.WriteStallCount, st.WriteStalls)
	}
	if comp.L0Files > 4 {
		t.Fatalf("unexpected L0 pileup: L0Files=%d", comp.L0Files)
	}
	if st.MetaIndexBytesWritten == 0 {
		t.Fatalf("expected 0x7C metadata persisted via Apply")
	}
}

func TestPartitionWideCancelGroupO1ScanAndGCPrune(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 64<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 2 << 20,
	}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	// Insert 100 items across 2 queues, some in group 777 (which will be canceled partition-wide).
	const baseAt int64 = 10_000
	for i := uint64(1); i <= 100; i++ {
		qID := uint64(1)
		if i > 50 {
			qID = 2
		}
		gID := makeTestGroupID(888)
		if i%2 == 0 {
			gID = makeTestGroupID(777)
		}
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    qID,
			AtMS:       baseAt,
			ItemKey:    makeTestItemKey(i),
			EnqueueSeq: i,
			WALSeq:     i,
			GroupID:    gID,
			EncodedLen: 256,
			Payload:    makePayload(i, 256),
		}); err != nil {
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// Single partition-wide CancelGroup(0, g777, 100) eagerly sweeps group 777 across BOTH queues!
	if err := h.store.CancelGroup(ctx, 0, makeTestGroupID(777), 100); err != nil {
		t.Fatalf("CancelGroup partition-wide: %v", err)
	}

	// Populate 50,000 legacy group cancel tombstones in-memory to benchmark
	// O(items scanned) vs O(tombstones) ScanDueOrder latency.
	const numTombstones = 50_000
	h.store.metaMu.Lock()
	for g := uint64(10_000); g < 10_000+numTombstones; g++ {
		h.store.groupCancels[g] = 100
	}
	h.store.groupCancelCount.Store(int64(len(h.store.groupCancels)))
	h.store.metaMu.Unlock()

	// Warm one scan, then measure average ScanDueOrder latency over 20 calls.
	got1, err := h.store.ScanDueOrder(ctx, 1, math.MaxInt64, 100)
	if err != nil {
		t.Fatalf("ScanDueOrder q=1: %v", err)
	}
	got2, err := h.store.ScanDueOrder(ctx, 2, math.MaxInt64, 100)
	if err != nil {
		t.Fatalf("ScanDueOrder q=2: %v", err)
	}
	if len(got1) != 25 || len(got2) != 25 {
		t.Fatalf("partition-wide CancelGroup left q1=%d q2=%d items, want 25 each", len(got1), len(got2))
	}

	const iters = 20
	start := time.Now()
	for i := 0; i < iters; i++ {
		if _, err := h.store.ScanDueOrder(ctx, 1, math.MaxInt64, 25); err != nil {
			t.Fatalf("ScanDueOrder bench: %v", err)
		}
	}
	avgDur := time.Since(start) / iters
	t.Logf("ScanDueOrder with %d CancelGroup tombstones: avg=%v", numTombstones, avgDur)
	if avgDur > 2*time.Millisecond {
		// Generous CI margin under -race; without -race it is typically ~20-80 us.
		t.Fatalf("ScanDueOrder with 50k tombstones too slow: %v", avgDur)
	}

	// 0x7A eligibility counts must ALREADY reflect exact surviving 25 items per queue
	// immediately after eager 0x78 CancelGroup sweep, with zero 0x7C|0x02 tombstones.
	eligsPreGC, err := h.store.ScanDueEligibility(ctx, math.MaxInt64, 10)
	if err != nil {
		t.Fatalf("ScanDueEligibility after eager CancelGroup: %v", err)
	}
	if len(eligsPreGC) != 2 || eligsPreGC[0].Count != 25 || eligsPreGC[1].Count != 25 {
		t.Fatalf("0x7A eligibility counts immediately after eager CancelGroup = %+v, want Count=25 for q1 and q2", eligsPreGC)
	}

	// Clear the synthetic legacy tombstones and verify GC relocates the 50%-dead segment.
	h.store.metaMu.Lock()
	clear(h.store.groupCancels)
	h.store.groupCancelCount.Store(0)
	h.store.metaMu.Unlock()

	gc1, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		MaxRelocateSegments: 8,
		RelocateLiveRatio:   0.6,
	})
	if err != nil {
		t.Fatalf("RunMaintenanceGC cancel sweep: %v", err)
	}
	if gc1.RelocatedSegments == 0 {
		t.Fatalf("expected RunMaintenanceGC to relocate 50%%-dead segment after eager CancelGroup")
	}
	if h.store.groupCancelCount.Load() != 0 {
		t.Fatalf("groupCancelCount = %d after gc1, want 0", h.store.groupCancelCount.Load())
	}

	// 0x7A eligibility counts must now reflect exact surviving 25 items per queue!
	eligs, err := h.store.ScanDueEligibility(ctx, math.MaxInt64, 10)
	if err != nil {
		t.Fatalf("ScanDueEligibility after cancel sweep: %v", err)
	}
	if len(eligs) != 2 || eligs[0].Count != 25 || eligs[1].Count != 25 {
		t.Fatalf("0x7A eligibility counts after cancel sweep = %+v, want Count=25 for q1 and q2", eligs)
	}

	// Now delete all old items (seq <= 100) and insert one newer item at seq=500,
	// then run GC: once old segments recycle and MinWALSeq == 500 > 100, GC prunes groupCancels[777]!
	for _, it := range append(got1, got2...) {
		if err := h.store.DeleteItemWithWALSeq(ctx, it.QueueID, it.AtMS, it.ItemKey, it.EnqueueSeq, 200+it.EnqueueSeq); err != nil {
			t.Fatalf("DeleteItem old: %v", err)
		}
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID:    1,
		AtMS:       baseAt + 5000,
		ItemKey:    makeTestItemKey(500),
		EnqueueSeq: 500,
		WALSeq:     500,
		EncodedLen: 256,
		Payload:    makePayload(500, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold newer: %v", err)
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync newer: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST newer: %v", err)
	}

	gc2, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{})
	if err != nil {
		t.Fatalf("RunMaintenanceGC post-drain: %v", err)
	}
	if gc2.PrunedGroupCancels != 0 {
		t.Fatalf("gc2.PrunedGroupCancels = %d, want 0 (already pruned in gc1)", gc2.PrunedGroupCancels)
	}
	if h.store.groupCancelCount.Load() != 0 {
		t.Fatalf("groupCancelCount = %d after prune, want 0", h.store.groupCancelCount.Load())
	}
}

func TestColdStoreHardeningEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("PutDirectColdAtomicErrorNoExpose", func(t *testing.T) {
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		key := makeTestItemKey(1)
		if _, err := h.store.PutDirectCold(canceledCtx, SpillEntry{
			QueueID: 1, AtMS: 1000, ItemKey: key, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 128),
		}); err == nil {
			t.Fatalf("expected canceled ctx error")
		}
		if h.store.HasItem(1, key) {
			t.Fatalf("failed PutDirectCold exposed key in bloom")
		}
		if _, ok, err := h.store.LookupExactItem(ctx, 1, key, 1); err != nil || ok {
			t.Fatalf("failed PutDirectCold exposed item: ok=%v err=%v", ok, err)
		}
	})

	t.Run("HeavyStreamCapBounded", func(t *testing.T) {
		const maxHeavy = 8
		h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.MaxOpenHeavyStreams = maxHeavy
			c.HeavyPointerThresholdBytes = 1024
			c.SpillChunkBytes = 4096
			c.SpillPoolMaxBytes = 1 << 20
			c.DisableAutoSSTFlush = true
		})
		defer h.close()

		var seq uint64
		for q := uint64(1); q <= 40; q++ {
			for j := 0; j < 2; j++ {
				seq++
				if _, err := h.store.PutDirectCold(ctx, SpillEntry{
					QueueID: q, AtMS: 1000 + int64(seq), ItemKey: makeTestItemKey(seq),
					EnqueueSeq: seq, WALSeq: seq, EncodedLen: 1024, Payload: makePayload(seq, 1024),
				}); err != nil {
					t.Fatalf("PutDirectCold q=%d: %v", q, err)
				}
			}
		}
		if err := h.store.FlushAndSync(ctx); err != nil {
			t.Fatalf("FlushAndSync: %v", err)
		}
		var activeHeavy int
		for _, seg := range h.clog.ListSegments() {
			if !seg.Sealed && seg.StreamKind >= StreamKindHeavyBase {
				activeHeavy++
			}
		}
		if activeHeavy > maxHeavy {
			t.Fatalf("active heavy coldlog segments = %d exceeded cap %d", activeHeavy, maxHeavy)
		}
	})

	t.Run("BloomRebuildThresholdAndManifestReplayAndBufferedDelete", func(t *testing.T) {
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()

		// Delete older seq=10 while newer seq=20 is buffered in SpillPool -> newer seq=20 survives!
		dupKey := makeTestItemKey(555)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 5000, ItemKey: dupKey, EnqueueSeq: 10, WALSeq: 10, EncodedLen: 128, Payload: makePayload(10, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold 10: %v", err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST: %v", err)
		}
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 5000, ItemKey: dupKey, EnqueueSeq: 20, WALSeq: 20, EncodedLen: 128, Payload: makePayload(20, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold 20: %v", err)
		}
		if err := h.store.DeleteItem(ctx, 1, 5000, dupKey, 10); err != nil {
			t.Fatalf("DeleteItem 10: %v", err)
		}
		order, err := h.store.ScanDueOrder(ctx, 1, 10_000, 10)
		if err != nil || len(order) != 1 || order[0].EnqueueSeq != 20 {
			t.Fatalf("older DeleteItem clobbered newer buffered Put: got=%+v err=%v", order, err)
		}

		// Idempotent replay of identical ColdItem into insertPendingItems must not inflate LiveCount.
		it20, ok, err := h.store.LookupExactItem(ctx, 1, dupKey, 20)
		if err != nil || !ok {
			t.Fatalf("LookupExactItem 20: ok=%v err=%v", ok, err)
		}
		manBefore, _ := h.store.SegmentManifest(it20.Ref.SegmentID)
		h.store.insertPendingItems(StreamKindImmediate, []ColdItem{it20})
		manAfter, _ := h.store.SegmentManifest(it20.Ref.SegmentID)
		if manAfter.LiveCount != manBefore.LiveCount || manAfter.LiveBytes != manBefore.LiveBytes {
			t.Fatalf("idempotent replay inflated manifest: before=%+v after=%+v", manBefore, manAfter)
		}

		// Bloom auto-rebuild trigger in RunMaintenanceGC.
		gcStats, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
			BloomRebuildThreshold: 1,
		})
		if err != nil {
			t.Fatalf("RunMaintenanceGC bloom rebuild: %v", err)
		}
		if !gcStats.BloomRebuilt {
			t.Fatalf("expected BloomRebuilt == true when bloomInserts >= threshold")
		}
		if !h.store.HasItem(1, dupKey) {
			t.Fatalf("rebuilt bloom lost live item")
		}
	})
}
