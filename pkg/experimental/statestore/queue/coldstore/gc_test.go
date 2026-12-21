package coldstore

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func TestCheckpointSyncWithoutSealNoSegmentExplosion(t *testing.T) {
	ctx := context.Background()
	const (
		ticks       = 300
		itemsPerSec = 2
		totalItems  = ticks * itemsPerSec
		payloadSize = 1900 // 2 items + headers fit inside one 4 KiB page per checkpoint tick
		segTarget   = 4 << 20
	)

	h := newTestHarness(t, false, segTarget, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 2 << 20,
	}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()
	// Persist initial CreatePartition metadata in MemPool before crash testing.
	if err := h.memPool.DBForGroup(1).Flush(); err != nil {
		t.Fatalf("MemDB.Flush initial partition metadata: %v", err)
	}

	type expectedItem struct {
		queueID    uint64
		atMS       int64
		itemKey    queue.ItemKey
		enqueueSeq uint64
		payload    []byte
	}
	expected := make([]expectedItem, 0, totalItems)

	var seq uint64
	for tick := 0; tick < ticks; tick++ {
		h.clk.Advance(time.Second)
		nowMS := h.clk.NowMS()
		for j := 0; j < itemsPerSec; j++ {
			seq++
			key := makeTestItemKey(seq)
			payload := makePayload(seq, payloadSize)
			if err := h.store.Spill(ctx, SpillEntry{
				QueueID:    1,
				AtMS:       nowMS + int64(j),
				ItemKey:    key,
				EnqueueSeq: seq,
				WALSeq:     seq,
				EncodedLen: payloadSize,
				Payload:    payload,
			}); err != nil {
				t.Fatalf("Spill tick=%d j=%d: %v", tick, j, err)
			}
			expected = append(expected, expectedItem{
				queueID:    1,
				atMS:       nowMS + int64(j),
				itemKey:    key,
				enqueueSeq: seq,
				payload:    payload,
			})
		}

		if err := h.store.FlushAndSync(ctx); err != nil {
			t.Fatalf("FlushAndSync tick=%d: %v", tick, err)
		}
		if cFloor := h.clog.WALReclaimFloor(); cFloor != 0 {
			t.Fatalf("tick=%d coldlog.WALReclaimFloor after FlushAndSync = %d, want 0", tick, cFloor)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST tick=%d: %v", tick, err)
		}
		if sFloor := h.store.WALReclaimFloor(); sFloor != 0 {
			t.Fatalf("tick=%d store.WALReclaimFloor after FlushAndSync+FlushPendingSST = %d, want 0", tick, sFloor)
		}
	}

	segs := h.clog.ListSegments()
	if len(segs) > 2 {
		t.Fatalf("segment explosion: got %d segments after %d checkpoint ticks, want <= 2", len(segs), ticks)
	}

	ds := h.store.DiskStats()
	diskAmp := float64(ds.TotalSegmentBytes) / float64(ds.LiveBytes)
	t.Logf("300-tick checkpoint sync stats: segments=%d active=%d sealed=%d totalBytes=%d liveBytes=%d diskAmp=%.3fx",
		len(segs), ds.ActiveSegments, ds.SealedSegments, ds.TotalSegmentBytes, ds.LiveBytes, diskAmp)
	if diskAmp >= 1.5 {
		t.Fatalf("disk amp = %.3fx (total=%d live=%d), want < 1.5x", diskAmp, ds.TotalSegmentBytes, ds.LiveBytes)
	}

	// Simulate abrupt power loss without Seal or Close; all 600 synced items must recover intact.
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
		SegmentTargetBytes: segTarget,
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

	for i, want := range expected {
		it, ok, err := recStore.LookupExactItem(ctx, want.queueID, want.itemKey, want.enqueueSeq)
		if err != nil || !ok {
			t.Fatalf("recovered item %d (seq=%d) missing: ok=%v err=%v", i, want.enqueueSeq, ok, err)
		}
		lease, err := recStore.ReadPayloadBatch(ctx, want.queueID, []coldlog.PayloadRef{it.Ref})
		if err != nil {
			t.Fatalf("recovered ReadPayloadBatch %d: %v", i, err)
		}
		if !bytes.Equal(lease.Payload(0), want.payload) {
			lease.Release()
			t.Fatalf("recovered payload mismatch for item %d (seq=%d)", i, want.enqueueSeq)
		}
		lease.Release()
	}
}

func TestFutureBucketStreamCap(t *testing.T) {
	ctx := context.Background()
	const (
		distinctBuckets = 500
		maxOpenFuture   = 32
		payloadSize     = 256
	)

	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 2 << 20,
	}, func(c *Config) {
		c.MaxOpenFutureBuckets = maxOpenFuture
		c.SpillChunkBytes = 32 << 10
		c.SpillPoolMaxBytes = 2 << 20
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	nowMS := h.clk.NowMS()
	var peakActive int

	for b := 1; b <= distinctBuckets; b++ {
		seq := uint64(b)
		futureAt := nowMS + DefaultDirectColdLeadMS + int64(b)*DefaultFutureBucketMS
		if err := h.store.Spill(ctx, SpillEntry{
			QueueID:    uint64((b % 10) + 1),
			AtMS:       futureAt,
			ItemKey:    makeTestItemKey(seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			EncodedLen: payloadSize,
			Payload:    makePayload(seq, payloadSize),
		}); err != nil {
			t.Fatalf("Spill future bucket %d: %v", b, err)
		}
		if b%25 == 0 {
			if err := h.store.FlushAndSync(ctx); err != nil {
				t.Fatalf("FlushAndSync at b=%d: %v", b, err)
			}
		}
		if act := h.store.DiskStats().ActiveSegments; act > peakActive {
			peakActive = act
		}
	}

	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("final FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("final FlushPendingSST: %v", err)
	}
	if act := h.store.DiskStats().ActiveSegments; act > peakActive {
		peakActive = act
	}

	t.Logf("500 future buckets: peakActiveSegments=%d (cap=%d+2)", peakActive, maxOpenFuture)
	if peakActive > maxOpenFuture+2 {
		t.Fatalf("active coldlog segments = %d exceeded cap %d+2", peakActive, maxOpenFuture)
	}

	// Verify all 500 future items are present and readable with exact payloads.
	for b := 1; b <= distinctBuckets; b++ {
		seq := uint64(b)
		qID := uint64((b % 10) + 1)
		it, ok, err := h.store.LookupExactItem(ctx, qID, makeTestItemKey(seq), seq)
		if err != nil || !ok {
			t.Fatalf("future item %d missing: ok=%v err=%v", b, ok, err)
		}
		lease, err := h.store.ReadPayloadBatch(ctx, qID, []coldlog.PayloadRef{it.Ref})
		if err != nil {
			t.Fatalf("ReadPayloadBatch future %d: %v", b, err)
		}
		if !bytes.Equal(lease.Payload(0), makePayload(seq, payloadSize)) {
			lease.Release()
			t.Fatalf("future item %d payload mismatch", b)
		}
		lease.Release()
	}
}

func TestOnlineGCRelocationBoundsDiskGrowth(t *testing.T) {
	ctx := context.Background()
	const (
		numItems      = 200
		churnRounds   = 20
		payloadSize   = 2048 // 2 KiB payloads
		segTargetSize = 128 << 10
		peakLiveBytes = numItems * payloadSize
	)

	h := newTestHarness(t, true, segTargetSize, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 4 << 20,
	}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	type liveSlot struct {
		queueID    uint64
		atMS       int64
		itemKey    queue.ItemKey
		enqueueSeq uint64
		payload    []byte
	}
	slots := make([]liveSlot, numItems)

	var (
		seq            uint64
		peakTotalBytes uint64
		totalGCStats   MaintenanceGCStats
	)

	// Initial insert of 200 items with 2 KiB payloads.
	baseAt := h.clk.NowMS() + 1000
	for i := 0; i < numItems; i++ {
		seq++
		qID := uint64((i % 4) + 1)
		key := makeTestItemKey(uint64(i + 1))
		payload := makePayload(seq, payloadSize)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    qID,
			AtMS:       baseAt + int64(i),
			ItemKey:    key,
			EnqueueSeq: seq,
			WALSeq:     seq,
			EncodedLen: payloadSize,
			Payload:    payload,
		}); err != nil {
			t.Fatalf("initial PutDirectCold %d: %v", i, err)
		}
		slots[i] = liveSlot{
			queueID:    qID,
			atMS:       baseAt + int64(i),
			itemKey:    key,
			enqueueSeq: seq,
			payload:    payload,
		}
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("initial FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("initial FlushPendingSST: %v", err)
	}

	// 20 churn rounds: delete and re-insert all 200 items with replaced 2 KiB payloads
	// (4,000 total writes after initial insert). Strided order ensures segments hit
	// both partly-live relocation and zero-live recycling.
	for round := 1; round <= churnRounds; round++ {
		h.clk.Advance(2 * time.Second)
		for step := 0; step < numItems; step++ {
			idx := (step*37 + round*13) % numItems
			old := slots[idx]
			seq++
			if err := h.store.DeleteItemWithWALSeq(ctx, old.queueID, old.atMS, old.itemKey, old.enqueueSeq, seq); err != nil {
				t.Fatalf("round=%d delete idx=%d: %v", round, idx, err)
			}
			seq++
			newAt := baseAt + int64(round*1000+idx)
			payload := makePayload(seq, payloadSize)
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID:    old.queueID,
				AtMS:       newAt,
				ItemKey:    old.itemKey,
				EnqueueSeq: seq,
				WALSeq:     seq,
				EncodedLen: payloadSize,
				Payload:    payload,
			}); err != nil {
				t.Fatalf("round=%d reinsert idx=%d: %v", round, idx, err)
			}
			slots[idx] = liveSlot{
				queueID:    old.queueID,
				atMS:       newAt,
				itemKey:    old.itemKey,
				enqueueSeq: seq,
				payload:    payload,
			}

			if (step+1)%50 == 0 {
				if err := h.store.FlushAndSync(ctx); err != nil {
					t.Fatalf("round=%d step=%d FlushAndSync: %v", round, step, err)
				}
				if _, err := h.store.FlushPendingSST(ctx); err != nil {
					t.Fatalf("round=%d step=%d FlushPendingSST: %v", round, step, err)
				}
				gcStats, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
					RelocateLiveRatio:   0.50,
					MaxRelocateSegments: 4,
					MaxRelocateBytes:    8 << 20,
				})
				if err != nil {
					t.Fatalf("round=%d step=%d RunMaintenanceGC: %v", round, step, err)
				}
				totalGCStats.SealedByAge += gcStats.SealedByAge
				totalGCStats.RecycledSegments += gcStats.RecycledSegments
				totalGCStats.RelocatedSegments += gcStats.RelocatedSegments
				totalGCStats.RelocatedLiveBytes += gcStats.RelocatedLiveBytes
				totalGCStats.FreedBytes += gcStats.FreedBytes

				ds := h.store.DiskStats()
				if ds.TotalSegmentBytes > peakTotalBytes {
					peakTotalBytes = ds.TotalSegmentBytes
				}
			}
		}
	}

	dsMid := h.store.DiskStats()
	maxAllowedBytes := uint64(2.5*float64(peakLiveBytes)) + segTargetSize
	t.Logf("200x20 churn probe: peakTotalBytes=%d (%.2fx live) finalTotalBytes=%d liveBytes=%d garbageBytes=%d liveRatio=%.2f recycled=%d relocated=%d freedBytes=%d",
		peakTotalBytes, float64(peakTotalBytes)/float64(peakLiveBytes),
		dsMid.TotalSegmentBytes, dsMid.LiveBytes, dsMid.GarbageBytes, dsMid.LiveRatio,
		dsMid.RecycledTotal, dsMid.RelocatedTotal, totalGCStats.FreedBytes)

	if peakTotalBytes > maxAllowedBytes {
		t.Fatalf("peak TotalSegmentBytes = %d (%.2fx live) exceeded bound %d (2.5x live + 1 active segment)",
			peakTotalBytes, float64(peakTotalBytes)/float64(peakLiveBytes), maxAllowedBytes)
	}
	if dsMid.RecycledTotal == 0 {
		t.Fatalf("expected RecycledTotal > 0 during churn")
	}
	if dsMid.RelocatedTotal == 0 {
		t.Fatalf("expected RelocatedTotal > 0 during interleaved churn")
	}

	// Verify all 200 surviving items read back with their exact final payloads.
	for i, want := range slots {
		it, ok, err := h.store.LookupExactItem(ctx, want.queueID, want.itemKey, want.enqueueSeq)
		if err != nil || !ok {
			t.Fatalf("surviving item %d missing: ok=%v err=%v", i, ok, err)
		}
		lease, err := h.store.ReadPayloadBatch(ctx, want.queueID, []coldlog.PayloadRef{it.Ref})
		if err != nil {
			t.Fatalf("ReadPayloadBatch surviving %d: %v", i, err)
		}
		if !bytes.Equal(lease.Payload(0), want.payload) {
			lease.Release()
			t.Fatalf("surviving item %d payload mismatch", i)
		}
		lease.Release()
	}

	// Delete all 200 items, age out any active segment, and run GC -> 0 sealed segments and 0 garbage bytes.
	for i, cur := range slots {
		seq++
		if err := h.store.DeleteItemWithWALSeq(ctx, cur.queueID, cur.atMS, cur.itemKey, cur.enqueueSeq, seq); err != nil {
			t.Fatalf("final delete %d: %v", i, err)
		}
	}
	h.clk.Advance(30 * time.Second)
	gcFinal, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		SealIdleAge: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("final RunMaintenanceGC: %v", err)
	}
	dsAfter := h.store.DiskStats()
	t.Logf("post-drain GC: sealedByAge=%d recycled=%d freedBytes=%d remaining=(active=%d sealed=%d total=%d garbage=%d)",
		gcFinal.SealedByAge, gcFinal.RecycledSegments, gcFinal.FreedBytes,
		dsAfter.ActiveSegments, dsAfter.SealedSegments, dsAfter.TotalSegmentBytes, dsAfter.GarbageBytes)

	if dsAfter.SealedSegments != 0 {
		t.Fatalf("expected 0 sealed segments after deleting all items + GC, got %d", dsAfter.SealedSegments)
	}
	if dsAfter.GarbageBytes != 0 {
		t.Fatalf("expected GarbageBytes == 0 after deleting all items + GC, got %d", dsAfter.GarbageBytes)
	}
	if dsAfter.TotalSegmentBytes != 0 {
		t.Fatalf("expected TotalSegmentBytes == 0 after deleting all items + GC, got %d", dsAfter.TotalSegmentBytes)
	}
	if manifests := h.store.ListSegmentManifests(); len(manifests) != 0 {
		t.Fatalf("expected 0 segment manifests remaining after full recycle, got %d", len(manifests))
	}
}

func TestRunMaintenanceGCFlushesDeletesBeforeRecycleCrashSafe(t *testing.T) {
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

	// Write 4 items into segment 1 and seal + ingest.
	var items []ColdItem
	for i := uint64(1); i <= 4; i++ {
		it, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    1,
			AtMS:       1000 + int64(i),
			ItemKey:    makeTestItemKey(i),
			EnqueueSeq: i,
			WALSeq:     i,
			EncodedLen: 512,
			Payload:    makePayload(i, 512),
		})
		if err != nil {
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
		items = append(items, it)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// Delete all 4 items WITHOUT calling FlushIndex, then run MaintenanceGC.
	// RunMaintenanceGC must flush Pebble deletes before physically deleting segment 1.
	for i, it := range items {
		if err := h.store.DeleteItemWithWALSeq(ctx, it.QueueID, it.AtMS, it.ItemKey, it.EnqueueSeq, uint64(10+i)); err != nil {
			t.Fatalf("DeleteItem %d: %v", i, err)
		}
	}
	gcStats, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{})
	if err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	if gcStats.RecycledSegments != 1 {
		t.Fatalf("RecycledSegments = %d, want 1", gcStats.RecycledSegments)
	}

	// Crash abruptly immediately after RunMaintenanceGC and reopen: no deleted item
	// may resurrect pointing at the deleted segment.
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
		SegmentTargetBytes: 64 << 10,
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

	for i, it := range items {
		if _, ok, err := recStore.LookupExactItem(ctx, it.QueueID, it.ItemKey, it.EnqueueSeq); err != nil || ok {
			t.Fatalf("deleted item %d resurrected after GC+crash: ok=%v err=%v", i, ok, err)
		}
	}
	if segs := recClog.ListSegments(); len(segs) != 0 {
		t.Fatalf("expected 0 coldlog segments after GC+crash, got %d", len(segs))
	}
}
