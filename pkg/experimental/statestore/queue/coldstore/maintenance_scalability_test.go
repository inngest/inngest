package coldstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

type flushHookBackend struct {
	IndexBackend
	onFlush func(ctx context.Context, next func(context.Context) error) error
	onApply func(fn func(IndexWriter) error, lsn uint64, next func(func(IndexWriter) error, uint64) error) error
	flushes atomic.Int64
}

func (b *flushHookBackend) Flush(ctx context.Context) error {
	b.flushes.Add(1)
	if b.onFlush != nil {
		return b.onFlush(ctx, b.IndexBackend.Flush)
	}
	return b.IndexBackend.Flush(ctx)
}

func (b *flushHookBackend) Apply(fn func(IndexWriter) error, lsn uint64) error {
	if b.onApply != nil {
		return b.onApply(fn, lsn, b.IndexBackend.Apply)
	}
	return b.IndexBackend.Apply(fn, lsn)
}

// TestDoubleBufferedDirtyApplyWALFloorMonotonic verifies that steady concurrent
// deletes arriving during IndexBackend.Flush do not pin WALReclaimFloor at an
// earlier WAL sequence, and that a failed flush preserves the WAL floor safely.
func TestDoubleBufferedDirtyApplyWALFloorMonotonic(t *testing.T) {
	ctx := context.Background()
	var hook *flushHookBackend
	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		hook = &flushHookBackend{IndexBackend: NewMemBackend(c.Mem)}
		c.Index = hook
	})
	defer h.close()

	const qID uint64 = 1
	for i := uint64(1); i <= 20; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, EncodedLen: 128, Payload: makePayload(i, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("initial WALReclaimFloor = %d, want 0", floor)
	}

	// Delete item 1 at WALSeq=100.
	if err := h.store.DeleteItemWithWALSeq(ctx, qID, 1001, makeTestItemKey(1), 1, 100); err != nil {
		t.Fatalf("DeleteItem 1: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 100 {
		t.Fatalf("WALReclaimFloor after delete 1 = %d, want 100", floor)
	}

	// During each Flush, inject a newer concurrent DeleteItemWithWALSeq so
	// applySeq advances while Flush is in flight.
	for round := uint64(2); round <= 10; round++ {
		nextWAL := round * 100
		injected := make(chan error, 1)
		hook.onFlush = func(fctx context.Context, next func(context.Context) error) error {
			// Verify the flushing epoch still pins WALReclaimFloor while Flush runs.
			prevWAL := (round - 1) * 100
			if f := h.store.WALReclaimFloor(); f != prevWAL {
				injected <- fmt.Errorf("round %d mid-flush floor=%d, want %d", round, f, prevWAL)
				return next(fctx)
			}
			go func() {
				injected <- h.store.DeleteItemWithWALSeq(ctx, qID, 1000+int64(round), makeTestItemKey(round), round, nextWAL)
			}()
			if err := <-injected; err != nil {
				injected <- err
				return err
			}
			injected <- nil
			return next(fctx)
		}
		if err := h.store.FlushIndex(ctx); err != nil {
			t.Fatalf("FlushIndex round %d: %v", round, err)
		}
		if err := <-injected; err != nil {
			t.Fatalf("concurrent delete round %d: %v", round, err)
		}
		// After Flush finishes, WALReclaimFloor must advance to nextWAL instead
		// of staying wedged at (round-1)*100.
		if floor := h.store.WALReclaimFloor(); floor != nextWAL {
			t.Fatalf("round %d WALReclaimFloor = %d, want %d", round, floor, nextWAL)
		}
	}

	// Verify failed Flush restores the flushing epoch back into dirtyApplyMinWALSeq.
	errInjected := errors.New("injected flush failure")
	hook.onFlush = func(fctx context.Context, _ func(context.Context) error) error {
		return errInjected
	}
	if err := h.store.FlushIndex(ctx); !errors.Is(err, errInjected) {
		t.Fatalf("expected injected flush error, got %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 1000 {
		t.Fatalf("WALReclaimFloor after failed Flush = %d, want 1000", floor)
	}

	hook.onFlush = nil
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("final FlushIndex: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("final WALReclaimFloor = %d, want 0", floor)
	}
}

// TestCancelGroupAndBulkCancelPruneWithoutRewritingUnrelatedSegments verifies
// that 1,000 CancelGroups (empty and populated) plus BulkCancels prune cleanly
// to zero even with a long-lived unrelated cold item present, without rewriting
// the unrelated live segment.
func TestCancelGroupAndBulkCancelPruneWithoutRewritingUnrelatedSegments(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		unrelatedQueue uint64 = 1
	)
	unrelatedGroup := makeTestGroupID(0xaaaa_1111)

	// Segment 1: one long-lived unrelated cold item at EnqueueSeq=1.
	unrelatedKey := makeTestItemKey(1)
	unrelatedPayload := makePayload(1, 256)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID:    unrelatedQueue,
		AtMS:       10_000,
		ItemKey:    unrelatedKey,
		EnqueueSeq: 1,
		WALSeq:     1,
		GroupID:    unrelatedGroup,
		EncodedLen: 256,
		Payload:    unrelatedPayload,
	}); err != nil {
		t.Fatalf("PutDirectCold unrelated: %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal seg1: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST seg1: %v", err)
	}

	mans := h.store.ListSegmentManifests()
	if len(mans) != 1 {
		t.Fatalf("expected 1 segment manifest, got %d", len(mans))
	}
	unrelatedSegID := mans[0].SegmentID

	// Segments 2+: 500 populated groups across queues 2..6, plus bulk-canceled queues 7..10.
	seq := uint64(10)
	for g := uint64(0); g < 500; g++ {
		seq++
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    2 + (g % 5),
			AtMS:       20_000 + int64(g),
			ItemKey:    makeTestItemKey(seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			GroupID:    makeTestGroupID(0x2000 + g),
			EncodedLen: 256,
			Payload:    makePayload(seq, 256),
		}); err != nil {
			t.Fatalf("PutDirectCold group %d: %v", g, err)
		}
	}
	for q := uint64(7); q <= 10; q++ {
		for j := 0; j < 5; j++ {
			seq++
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID:    q,
				AtMS:       30_000 + int64(j),
				ItemKey:    makeTestItemKey(seq),
				EnqueueSeq: seq,
				WALSeq:     seq,
				GroupID:    makeTestGroupID(0x9000 + q),
				EncodedLen: 256,
				Payload:    makePayload(seq, 256),
			}); err != nil {
				t.Fatalf("PutDirectCold bulk q=%d: %v", q, err)
			}
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal populated: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST populated: %v", err)
	}

	cancelSeq := seq + 100
	// Fire 500 CancelGroups for empty runs (zero cold items) and 500 for populated runs.
	// With 0x78 exact group index, CancelGroup eagerly sweeps matching rows and writes
	// ZERO 0x7C|0x02 tombstones.
	for g := uint64(0); g < 500; g++ {
		if err := h.store.CancelGroup(ctx, 0, makeTestGroupID(0x5000+g), cancelSeq+g); err != nil {
			t.Fatalf("CancelGroup empty %d: %v", g, err)
		}
		if err := h.store.CancelGroup(ctx, 0, makeTestGroupID(0x2000+g), cancelSeq+500+g); err != nil {
			t.Fatalf("CancelGroup populated %d: %v", g, err)
		}
	}
	// BulkCancel both populated queues (7..10) and empty queues (11..14).
	for q := uint64(7); q <= 14; q++ {
		if err := h.store.BulkCancel(ctx, q, cancelSeq+2000); err != nil {
			t.Fatalf("BulkCancel q=%d: %v", q, err)
		}
	}

	// Add a newer surviving item on queue 10 above the BulkCancel sequence to verify
	// BulkCancel still prunes once all older items of queue 10 are swept.
	newerSeq := cancelSeq + 3000
	newerKey := makeTestItemKey(newerSeq)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID:    10,
		AtMS:       40_000,
		ItemKey:    newerKey,
		EnqueueSeq: newerSeq,
		WALSeq:     newerSeq,
		GroupID:    makeTestGroupID(0x7777),
		EncodedLen: 256,
		Payload:    makePayload(newerSeq, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold newer q=10: %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal newer: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST newer: %v", err)
	}

	var totalPrunedBulks int
	for tick := 0; tick < 8; tick++ {
		st, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
			MaxRelocateSegments: 16,
		})
		if err != nil {
			t.Fatalf("RunMaintenanceGC tick %d: %v", tick, err)
		}
		totalPrunedBulks += st.PrunedBulkCancels
		if st.RelocatedSegments == 0 && st.RecycledSegments == 0 && st.PrunedGroupCancels == 0 && st.PrunedBulkCancels == 0 {
			break
		}
	}

	if totalPrunedBulks != 8 {
		t.Fatalf("totalPrunedBulks = %d, want 8", totalPrunedBulks)
	}

	// Verify zero group/bulk cancel entries remain in memory or Pebble.
	h.store.metaMu.Lock()
	remGroups := len(h.store.groupCancels)
	remBulks := len(h.store.bulkCancels)
	h.store.metaMu.Unlock()
	if remGroups != 0 || h.store.groupCancelCount.Load() != 0 {
		t.Fatalf("remaining groupCancels=%d count=%d, want 0", remGroups, h.store.groupCancelCount.Load())
	}
	if remBulks != 0 {
		t.Fatalf("remaining bulkCancels=%d, want 0", remBulks)
	}
	countRange := func(subtype byte) int {
		low, up := metaSubtypeBounds(subtype)
		n := 0
		if err := h.store.scanRange(low, up, func(_, _ []byte) error {
			n++
			return nil
		}); err != nil {
			t.Fatalf("scanRange subtype %x: %v", subtype, err)
		}
		return n
	}
	if n := countRange(MetaSubtypeGroupCancel); n != 0 {
		t.Fatalf("Pebble 0x7C|0x02 keys = %d, want 0", n)
	}
	if n := countRange(MetaSubtypeBulkCancel); n != 0 {
		t.Fatalf("Pebble 0x7C|0x03 keys = %d, want 0", n)
	}

	// Verify the unrelated live segment was NEVER rewritten.
	if _, ok := h.store.SegmentManifest(unrelatedSegID); !ok {
		t.Fatalf("unrelated live segment %d was rewritten unexpectedly", unrelatedSegID)
	}
	gotUnrelated, ok, err := h.store.LookupExactItem(ctx, unrelatedQueue, unrelatedKey, 1)
	if err != nil || !ok || gotUnrelated.Ref.SegmentID != unrelatedSegID {
		t.Fatalf("unrelated item seg=%d ok=%v err=%v, want seg=%d", gotUnrelated.Ref.SegmentID, ok, err, unrelatedSegID)
	}
	lease, err := h.store.ReadPayloadBatch(ctx, 1, []coldlog.PayloadRef{gotUnrelated.Ref})
	if err != nil {
		t.Fatalf("ReadPayloadBatch unrelated: %v", err)
	}
	if !bytes.Equal(lease.Payload(0), unrelatedPayload) {
		lease.Release()
		t.Fatalf("unrelated payload corrupted")
	}
	lease.Release()

	// Verify newer item on queue 10 survived.
	if gotNew, ok, err := h.store.LookupExactItem(ctx, 10, newerKey, newerSeq); err != nil || !ok || gotNew.EnqueueSeq != newerSeq {
		t.Fatalf("newer item on queue 10 missing: got=%+v ok=%v err=%v", gotNew, ok, err)
	}
}

// TestGCCompactsSyncPaddingBloatWithZeroDeadCount verifies that sealed segments
// bloated by 4 KiB sync padding with DeadCount == 0 compact down to baseline
// without ping-pong rewriting on subsequent GC ticks.
func TestGCCompactsSyncPaddingBloatWithZeroDeadCount(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 4<<20, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.DirectColdLeadMS = 10_000
	})
	defer h.close()

	const (
		qID         uint64 = 7
		numItems           = 48
		payloadSize        = 512
	)
	nowMS := h.clk.NowMS()
	expectedPayloads := make(map[uint64][]byte, numItems)

	// Write 48 small future items with FlushAndSync after each item so each
	// append triggers 4 KiB sync padding (~200 KiB on disk for 24 KiB live).
	for i := uint64(1); i <= numItems; i++ {
		payload := makePayload(i, payloadSize)
		expectedPayloads[i] = payload
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    qID,
			AtMS:       nowMS + 120_000 + int64(i),
			ItemKey:    makeTestItemKey(i),
			EnqueueSeq: i,
			WALSeq:     i,
			EncodedLen: payloadSize,
			Payload:    payload,
		}); err != nil {
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
		if err := h.store.FlushAndSync(ctx); err != nil {
			t.Fatalf("FlushAndSync %d: %v", i, err)
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	mansBefore := h.store.ListSegmentManifests()
	if len(mansBefore) != 1 {
		t.Fatalf("expected 1 padded segment, got %d", len(mansBefore))
	}
	if mansBefore[0].DeadCount != 0 {
		t.Fatalf("expected DeadCount == 0, got %d", mansBefore[0].DeadCount)
	}
	diskBefore := h.store.DiskStats()
	if diskBefore.TotalSegmentBytes < 180<<10 {
		t.Fatalf("expected sync-padded segment >= 180 KiB, got %d", diskBefore.TotalSegmentBytes)
	}

	// First tick with idle cooldown should wait before compacting.
	gcWait, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		RelocateLiveRatio:   0.25,
		RelocateIdleAge:     5 * time.Second,
		MaxRelocateSegments: 4,
	})
	if err != nil {
		t.Fatalf("RunMaintenanceGC wait: %v", err)
	}
	if gcWait.RelocatedSegments != 0 {
		t.Fatalf("expected 0 relocations before RelocateIdleAge elapsed, got %d", gcWait.RelocatedSegments)
	}

	// Advance past cooldown: GC should compact the padded segment once.
	h.clk.Advance(6 * time.Second)
	gcCompact, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		RelocateLiveRatio:   0.25,
		RelocateIdleAge:     5 * time.Second,
		MaxRelocateSegments: 4,
	})
	if err != nil {
		t.Fatalf("RunMaintenanceGC compact: %v", err)
	}
	if gcCompact.RelocatedSegments != 1 {
		t.Fatalf("RelocatedSegments = %d, want 1", gcCompact.RelocatedSegments)
	}

	diskAfter := h.store.DiskStats()
	if diskAfter.TotalSegmentBytes >= 64<<10 {
		t.Fatalf("compacted segment still too large: %d bytes (before=%d)", diskAfter.TotalSegmentBytes, diskBefore.TotalSegmentBytes)
	}

	// Subsequent GC ticks must NOT ping-pong rewrite the already-compact segment.
	h.clk.Advance(10 * time.Second)
	gcAgain, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		RelocateLiveRatio:   0.25,
		RelocateIdleAge:     5 * time.Second,
		MaxRelocateSegments: 4,
	})
	if err != nil {
		t.Fatalf("RunMaintenanceGC second tick: %v", err)
	}
	if gcAgain.RelocatedSegments != 0 {
		t.Fatalf("unexpected ping-pong relocation on compact segment: %d", gcAgain.RelocatedSegments)
	}

	// Verify all 48 items remain readable with exact payloads.
	items, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, numItems+10)
	if err != nil {
		t.Fatalf("ScanDueOrder: %v", err)
	}
	if len(items) != numItems {
		t.Fatalf("got %d items after compaction, want %d", len(items), numItems)
	}
	refs := make([]coldlog.PayloadRef, len(items))
	for i, it := range items {
		refs[i] = it.Ref
	}
	lease, err := h.store.ReadPayloadBatch(ctx, 1, refs)
	if err != nil {
		t.Fatalf("ReadPayloadBatch: %v", err)
	}
	defer lease.Release()
	for i, it := range items {
		if !bytes.Equal(lease.Payload(i), expectedPayloads[it.EnqueueSeq]) {
			t.Fatalf("payload mismatch for seq=%d after padding compaction", it.EnqueueSeq)
		}
	}
}

// TestCancelGroupOMatchedWith50kPendingItems verifies that CancelGroup does
// O(matched) work under metaMu rather than scanning 50k pendingDelta entries.
func TestCancelGroupOMatchedWith50kPendingItems(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 4<<20, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		totalPending = 50_000
		targetCount  = 5
	)
	targetGroup := makeTestGroupID(0xdead_beef)

	// Populate 50k pending items directly into pendingDelta across unrelated groups.
	items := make([]ColdItem, 0, totalPending+targetCount)
	for i := uint64(1); i <= totalPending; i++ {
		items = append(items, ColdItem{
			QueueID:    1 + (i % 16),
			AtMS:       10_000 + int64(i),
			ItemKey:    makeTestItemKey(i),
			EnqueueSeq: i,
			WALSeq:     i,
			EncodedLen: 64,
			GroupID:    makeTestGroupID(0x1000 + (i % 10_000)),
			Ref:        coldlog.PayloadRef{SegmentID: 1, Offset: 4096, Length: 64},
		})
	}
	for i := uint64(1); i <= targetCount; i++ {
		seq := totalPending + i
		items = append(items, ColdItem{
			QueueID:    1,
			AtMS:       10_000 + int64(seq),
			ItemKey:    makeTestItemKey(seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			EncodedLen: 64,
			GroupID:    targetGroup,
			Ref:        coldlog.PayloadRef{SegmentID: 1, Offset: 4096, Length: 64},
		})
	}
	h.store.insertPendingItems(StreamKindImmediate, items)

	if st := h.store.Stats(); st.PendingDeltaEntries != totalPending+targetCount {
		t.Fatalf("PendingDeltaEntries = %d, want %d", st.PendingDeltaEntries, totalPending+targetCount)
	}

	// Benchmark 200 CancelGroup calls (199 misses + 1 hit matching 5 items) against
	// 50,000 pending items. O(N) scanning would iterate 10,000,000 map entries.
	start := time.Now()
	for i := uint64(0); i < 199; i++ {
		if err := h.store.CancelGroup(ctx, 0, makeTestGroupID(0x9000_0000+i), totalPending+100); err != nil {
			t.Fatalf("CancelGroup miss %d: %v", i, err)
		}
	}
	if err := h.store.CancelGroup(ctx, 0, targetGroup, totalPending+100); err != nil {
		t.Fatalf("CancelGroup target: %v", err)
	}
	elapsed := time.Since(start)
	t.Logf("200 CancelGroups over %d pending items: %v", totalPending, elapsed)
	if elapsed > 250*time.Millisecond {
		t.Fatalf("CancelGroup over 50k pending items too slow (%v): possible O(N) scan regression", elapsed)
	}

	if st := h.store.Stats(); st.PendingDeltaEntries != totalPending {
		t.Fatalf("PendingDeltaEntries after target CancelGroup = %d, want %d", st.PendingDeltaEntries, totalPending)
	}
	h.store.metaMu.Lock()
	_, stillInByGroup := h.store.pendingByGroup[targetGroup]
	h.store.metaMu.Unlock()
	if stillInByGroup {
		t.Fatalf("targetGroup still present in pendingByGroup after CancelGroup")
	}
}

// TestBloomAutoSizeAndNoEndlessRebuildLoop verifies that with >250k live items,
// RunMaintenanceGC rebuilds and auto-sizes coldItemBloom to FPR < 2% and does
// not rebuild again on subsequent GC ticks.
func TestBloomAutoSizeAndNoEndlessRebuildLoop(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<20, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		totalLive = 260_000
		batchSize = 10_000
	)
	payload := makePayload(1, 16)
	batch := make([]SpillEntry, batchSize)
	for base := uint64(0); base < totalLive; base += batchSize {
		for j := uint64(0); j < batchSize; j++ {
			id := base + j + 1
			batch[j] = SpillEntry{
				QueueID:    1 + (id % 8),
				AtMS:       10_000 + int64(id),
				ItemKey:    makeTestItemKey(id),
				EnqueueSeq: id,
				WALSeq:     id,
				EncodedLen: 16,
				Payload:    payload,
			}
		}
		if err := h.store.Spill(ctx, batch...); err != nil {
			t.Fatalf("Spill base=%d: %v", base, err)
		}
	}
	if err := h.store.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("FlushSpillBuffers: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// First GC tick should trigger one rebuild and auto-size the Bloom filter.
	gc1, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{})
	if err != nil {
		t.Fatalf("RunMaintenanceGC 1: %v", err)
	}
	if !gc1.BloomRebuilt {
		t.Fatalf("expected gc1.BloomRebuilt == true for %d live items", totalLive)
	}

	rebuiltBloom := h.store.bloom.Load()
	wantMinBits := bloomBitsForCount(totalLive)
	if rebuiltBloom.numBits() < wantMinBits {
		t.Fatalf("rebuilt bloom bits = %d, want >= %d", rebuiltBloom.numBits(), wantMinBits)
	}

	// Verify zero false negatives on a sampled subset of present keys.
	for id := uint64(1); id <= totalLive; id += 97 {
		if !h.store.HasItem(1+(id%8), makeTestItemKey(id)) {
			t.Fatalf("false negative on live item id=%d", id)
		}
	}

	// Measure FPR across 50,000 absent keys.
	const probeAbsent = 50_000
	falsePositives := 0
	for i := uint64(1); i <= probeAbsent; i++ {
		if h.store.HasItem(99, makeTestItemKey(totalLive+1_000_000+i)) {
			falsePositives++
		}
	}
	fpr := float64(falsePositives) / float64(probeAbsent)
	t.Logf("rebuilt bloom for %d live items: bits=%d (%.1f KiB) FPR=%.4f%%",
		totalLive, rebuiltBloom.numBits(), float64(rebuiltBloom.numBits())/8192, fpr*100)
	if fpr >= 0.02 {
		t.Fatalf("bloom FPR = %.4f, want < 0.02", fpr)
	}

	// Subsequent GC ticks must NOT trigger endless rebuilds.
	for tick := 2; tick <= 4; tick++ {
		gcN, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{})
		if err != nil {
			t.Fatalf("RunMaintenanceGC %d: %v", tick, err)
		}
		if gcN.BloomRebuilt {
			t.Fatalf("tick %d unexpectedly rebuilt bloom again (inserts=%d deletes=%d)",
				tick, h.store.bloomInserts.Load(), h.store.bloomDeletes.Load())
		}
	}
}

// TestRelocationWALFloorNeverRegresses verifies that relocating an old segment
// containing historical WALSeq values never pulls WALReclaimFloor backwards
// below StoreMeta.AppliedWALSeq at any phase of relocation.
func TestRelocationWALFloorNeverRegresses(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const qID uint64 = 3
	for i := uint64(1); i <= 10; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, EncodedLen: 256, Payload: makePayload(i, 256),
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
	srcSegID := h.store.ListSegmentManifests()[0].SegmentID

	// Advance StoreMeta.AppliedWALSeq far ahead of the historical segment WALSeqs.
	const highWAL uint64 = 500_000
	if err := h.store.SetStoreMeta(ctx, StoreMeta{AppliedWALSeq: highWAL}); err != nil {
		t.Fatalf("SetStoreMeta: %v", err)
	}
	for i := uint64(1); i <= 8; i++ {
		if err := h.store.DeleteItemWithWALSeq(ctx, qID, 1000+int64(i), makeTestItemKey(i), i, highWAL+i); err != nil {
			t.Fatalf("DeleteItem %d: %v", i, err)
		}
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}

	// Sample WALReclaimFloor continuously while RelocateSegment runs.
	stopMonitor := make(chan struct{})
	var regressed atomic.Uint64
	var monWG sync.WaitGroup
	monWG.Add(1)
	go func() {
		defer monWG.Done()
		for {
			select {
			case <-stopMonitor:
				return
			default:
				if f := h.store.WALReclaimFloor(); f > 0 && f < highWAL {
					regressed.Store(f)
				}
			}
		}
	}()

	h.store.SetBeforeRelocateApplyHook(func(_ context.Context, _ uint64, _ []uint64) error {
		if f := h.store.WALReclaimFloor(); f > 0 && f < highWAL {
			return fmt.Errorf("WALReclaimFloor regressed before Apply: %d < %d", f, highWAL)
		}
		return nil
	})

	if _, err := h.store.RelocateSegment(ctx, srcSegID); err != nil {
		close(stopMonitor)
		monWG.Wait()
		t.Fatalf("RelocateSegment: %v", err)
	}
	close(stopMonitor)
	monWG.Wait()

	if bad := regressed.Load(); bad != 0 {
		t.Fatalf("WALReclaimFloor regressed during RelocateSegment to %d (want 0 or >= %d)", bad, highWAL)
	}
	if f := h.store.WALReclaimFloor(); f != 0 {
		t.Fatalf("final WALReclaimFloor = %d, want 0", f)
	}
}

// TestRecoverySweepsCanceledExactKeysPointingAtMissingSegment verifies that
// Open cleans up stale canceled 0x7B/0x79/0x7A keys whose physical segment no
// longer exists on disk, allowing groupCancels to prune cleanly afterwards.
func TestRecoverySweepsCanceledExactKeysPointingAtMissingSegment(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID uint64 = 19
	)
	gID := makeTestGroupID(0xfeed_face)
	for i := uint64(1); i <= 4; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 5000, ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, GroupID: gID, EncodedLen: 128, Payload: makePayload(i, 128),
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
	segID := h.store.ListSegmentManifests()[0].SegmentID

	if err := h.store.BulkCancel(ctx, qID, 10); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}

	// Close coldstore and remove the physical segment from coldlog so Pebble still
	// contains canceled 0x7B/0x79/0x7A keys referencing a missing segment.
	if err := h.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	h.store = nil
	if _, err := h.clog.MarkEligibleForRecycle(segID); err != nil {
		t.Fatalf("MarkEligibleForRecycle: %v", err)
	}
	if _, err := h.clog.RecycleEligible(); err != nil {
		t.Fatalf("RecycleEligible: %v", err)
	}
	if _, exists := h.clog.SegmentInfo(segID); exists {
		t.Fatalf("expected segment %d to be deleted from coldlog", segID)
	}

	reopened, err := Open(Config{
		ColdLog: h.clog,
		Mem:     h.memPart,
		Clock:   h.clk,
	})
	if err != nil {
		t.Fatalf("Open after missing segment: %v", err)
	}
	h.store = reopened

	// Verify stale canceled 0x7B, 0x79, and 0x7A keys were all swept on Open.
	for _, fam := range []byte{FamilyOrder, FamilyEligibility, FamilyExactItem} {
		low, up := familyBounds(fam)
		cnt := 0
		if err := h.store.scanRange(low, up, func(_, _ []byte) error {
			cnt++
			return nil
		}); err != nil {
			t.Fatalf("scanRange family %x: %v", fam, err)
		}
		if cnt != 0 {
			t.Fatalf("family 0x%x still has %d stale keys after recovery sweep", fam, cnt)
		}
	}

	gcStats, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{})
	if err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	if gcStats.PrunedBulkCancels != 1 {
		t.Fatalf("PrunedBulkCancels = %d, want 1", gcStats.PrunedBulkCancels)
	}
}

// TestSpillPoolShrinkOnDrainAndNodeBudgetCap verifies both SpillPool.ShrinkIdle
// memory return on drain/GC and shared node-wide budget enforcement across
// multiple Store instances.
func TestSpillPoolShrinkOnDrainAndNodeBudgetCap(t *testing.T) {
	ctx := context.Background()
	var nodeBudget atomic.Int64
	const chunkSize = 64 << 10
	const nodeCap = 2 * chunkSize

	h1 := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SpillChunkBytes = chunkSize
		c.SpillPoolMaxBytes = 4 * chunkSize
		c.SpillPoolBudget = &nodeBudget
		c.SpillPoolNodeMaxBytes = nodeCap
	})
	defer h1.close()

	h2 := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SpillChunkBytes = chunkSize
		c.SpillPoolMaxBytes = 4 * chunkSize
		c.SpillPoolBudget = &nodeBudget
		c.SpillPoolNodeMaxBytes = nodeCap
	})
	defer h2.close()

	// Allocate two future buckets in h1 to consume the entire 2-chunk node cap.
	nowMS := h1.clk.NowMS()
	for b := int64(0); b < 2; b++ {
		if _, err := h1.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: nowMS + (b+2)*60_000, ItemKey: makeTestItemKey(uint64(b + 1)),
			EnqueueSeq: uint64(b + 1), WALSeq: uint64(b + 1), EncodedLen: 256, Payload: makePayload(uint64(b+1), 256),
		}); err != nil {
			t.Fatalf("h1 PutDirectCold %d: %v", b, err)
		}
	}
	if got := nodeBudget.Load(); got != nodeCap {
		t.Fatalf("nodeBudget after 2 h1 chunks = %d, want %d", got, nodeCap)
	}

	// Writing to h2 while nodeBudget is at cap must succeed (direct fallback)
	// without exceeding nodeCap.
	if _, err := h2.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 2, AtMS: nowMS + 120_000, ItemKey: makeTestItemKey(100),
		EnqueueSeq: 100, WALSeq: 100, EncodedLen: 256, Payload: makePayload(100, 256),
	}); err != nil {
		t.Fatalf("h2 PutDirectCold under full node budget: %v", err)
	}
	if got := nodeBudget.Load(); got > nodeCap {
		t.Fatalf("nodeBudget exceeded cap: %d > %d", got, nodeCap)
	}
	if _, ok, err := h2.store.LookupExactItem(ctx, 2, makeTestItemKey(100), 100); err != nil || !ok {
		t.Fatalf("h2 item not visible: ok=%v err=%v", ok, err)
	}

	// Flushing only one queue's buffer leaves cached bytes; flushing all buffers
	// (or calling ShrinkSpillPool / RunMaintenanceGC) returns cached bytes to 0.
	if err := h1.store.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("h1 FlushSpillBuffers: %v", err)
	}
	if st := h1.store.Stats(); st.SpillPoolInUseBytes != 0 || st.SpillPoolCachedBytes != 0 {
		t.Fatalf("h1 SpillPool after drain: inUse=%d cached=%d, want 0/0", st.SpillPoolInUseBytes, st.SpillPoolCachedBytes)
	}
	if got := nodeBudget.Load(); got != 0 {
		t.Fatalf("nodeBudget after h1 drain = %d, want 0", got)
	}

	// Re-buffer in h2, flush single stream via LookupExactItem (leaving idle cache),
	// and verify RunMaintenanceGC shrinks idle spill pool buffers back to 0.
	if _, err := h2.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 2, AtMS: nowMS + 180_000, ItemKey: makeTestItemKey(101),
		EnqueueSeq: 101, WALSeq: 101, EncodedLen: 256, Payload: makePayload(101, 256),
	}); err != nil {
		t.Fatalf("h2 PutDirectCold 101: %v", err)
	}
	if _, ok, err := h2.store.LookupExactItem(ctx, 2, makeTestItemKey(101), 101); err != nil || !ok {
		t.Fatalf("h2 LookupExactItem 101: ok=%v err=%v", ok, err)
	}
	if st := h2.store.Stats(); st.SpillPoolCachedBytes == 0 {
		t.Fatalf("expected non-zero cached bytes after single-queue flush before GC shrink")
	}
	if _, err := h2.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{}); err != nil {
		t.Fatalf("h2 RunMaintenanceGC: %v", err)
	}
	if st := h2.store.Stats(); st.SpillPoolCachedBytes != 0 || nodeBudget.Load() != 0 {
		t.Fatalf("expected 0 cached bytes and 0 nodeBudget after GC shrink, got cached=%d nodeBudget=%d",
			st.SpillPoolCachedBytes, nodeBudget.Load())
	}
}

// TestConcurrentPutFlushDeleteSameExactKeyNoDrop verifies that re-putting the
// same exactKey while an older DeleteItem is in flight and flushing its spill
// buffer never drops the newer item.
func TestConcurrentPutFlushDeleteSameExactKeyNoDrop(t *testing.T) {
	ctx := context.Background()
	var hook *flushHookBackend
	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		hook = &flushHookBackend{IndexBackend: NewMemBackend(c.Mem)}
		c.Index = hook
	})
	defer h.close()

	const (
		qID uint64 = 42
		seq uint64 = 10
	)
	key := makeTestItemKey(42)
	oldPayload := makePayload(1, 256)
	newPayload := makePayload(2, 256)

	// 1. Buffer v1 in SpillPool.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: 1000, ItemKey: key, EnqueueSeq: seq, WALSeq: 10,
		EncodedLen: 256, Payload: oldPayload,
	}); err != nil {
		t.Fatalf("PutDirectCold v1: %v", err)
	}

	// 2. Start DeleteItem(v1) and pause it inside Apply (while inFlightDeleted[ek] is set).
	inDeleteApply := make(chan struct{})
	releaseDelete := make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	hook.onApply = func(fn func(IndexWriter) error, lsn uint64, next func(func(IndexWriter) error, uint64) error) error {
		if armed.CompareAndSwap(true, false) {
			close(inDeleteApply)
			<-releaseDelete
		}
		return next(fn, lsn)
	}

	delErrCh := make(chan error, 1)
	go func() {
		delErrCh <- h.store.DeleteItemWithWALSeq(ctx, qID, 1000, key, seq, 11)
	}()
	<-inDeleteApply

	// 3. While DeleteItem(v1) is in flight, re-put the SAME exactKey (v2) with a
	// new payload and flush spill buffers to pendingDelta (and verify visibility).
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: 2000, ItemKey: key, EnqueueSeq: seq, WALSeq: 12,
		EncodedLen: 256, Payload: newPayload,
	}); err != nil {
		close(releaseDelete)
		t.Fatalf("PutDirectCold v2: %v", err)
	}
	if err := h.store.FlushSpillBuffers(ctx); err != nil {
		close(releaseDelete)
		t.Fatalf("FlushSpillBuffers v2: %v", err)
	}

	// 4. Release the older DeleteItem(v1) and flush SST.
	close(releaseDelete)
	if err := <-delErrCh; err != nil {
		t.Fatalf("DeleteItem v1: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST v2: %v", err)
	}

	got, ok, err := h.store.LookupExactItem(ctx, qID, key, seq)
	if err != nil || !ok {
		t.Fatalf("re-put v2 dropped by concurrent in-flight delete/flush: ok=%v err=%v", ok, err)
	}
	if got.AtMS != 2000 {
		t.Fatalf("re-put v2 AtMS = %d, want 2000", got.AtMS)
	}
	lease, err := h.store.ReadPayloadBatch(ctx, 1, []coldlog.PayloadRef{got.Ref})
	if err != nil {
		t.Fatalf("ReadPayloadBatch v2: %v", err)
	}
	defer lease.Release()
	if !bytes.Equal(lease.Payload(0), newPayload) {
		t.Fatalf("re-put v2 payload mismatch")
	}

	// Concurrent stress test under -race pounding PutDirectCold, DeleteItem,
	// FlushSpillBuffers, and FlushPendingSST across overlapping keys.
	var wg sync.WaitGroup
	var stressErr atomic.Value
	setErr := func(err error) {
		if err != nil {
			stressErr.CompareAndSwap(nil, err)
		}
	}
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := uint64(1); i <= 150; i++ {
			k := makeTestItemKey(1000 + (i % 15))
			_, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID: qID, AtMS: 3000 + int64(i), ItemKey: k, EnqueueSeq: 100 + (i % 15),
				WALSeq: 200 + i, EncodedLen: 64, Payload: makePayload(i, 64),
			})
			setErr(err)
		}
	}()
	go func() {
		defer wg.Done()
		for i := uint64(1); i <= 150; i++ {
			k := makeTestItemKey(1000 + (i % 15))
			err := h.store.DeleteItemWithWALSeq(ctx, qID, 3000+int64(i), k, 100+(i%15), 400+i)
			setErr(err)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			if i%2 == 0 {
				setErr(h.store.FlushSpillBuffers(ctx))
			} else {
				_, err := h.store.FlushPendingSST(ctx)
				setErr(err)
			}
		}
	}()
	wg.Wait()
	if v := stressErr.Load(); v != nil {
		t.Fatalf("concurrent put/flush/delete stress error: %v", v)
	}
}

// TestGCDeferFlushAndFinalizeRecycledSegmentsSafety verifies that DeferFlush
// skips Pebble flushes and physical unlinks until the shared DB is flushed,
// recovers cleanly if a crash occurs before flush, and unlinks safely once
// finalized (auto-flushing if the caller did not flush first).
func TestGCDeferFlushAndFinalizeRecycledSegmentsSafety(t *testing.T) {
	ctx := context.Background()
	var hook *flushHookBackend
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		hook = &flushHookBackend{IndexBackend: NewMemBackend(c.Mem)}
		c.Index = hook
	})
	defer h.close()

	const qID uint64 = 55
	// Segment 1: will become zero-live.
	for i := uint64(1); i <= 4; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, EncodedLen: 256, Payload: makePayload(i, 256),
		}); err != nil {
			t.Fatalf("PutDirectCold seg1 %d: %v", i, err)
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal seg1: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST seg1: %v", err)
	}

	// Segment 2: will become sparse (1 live, 9 dead -> triggers relocation).
	for i := uint64(11); i <= 20; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 2000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, EncodedLen: 256, Payload: makePayload(i, 256),
		}); err != nil {
			t.Fatalf("PutDirectCold seg2 %d: %v", i, err)
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal seg2: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST seg2: %v", err)
	}

	mans := h.store.ListSegmentManifests()
	if len(mans) != 2 {
		t.Fatalf("expected 2 segments, got %d", len(mans))
	}
	seg1ID, seg2ID := mans[0].SegmentID, mans[1].SegmentID

	// Delete all items in seg1, and 9 of 10 items in seg2 (leaving item 20 live).
	for i := uint64(1); i <= 4; i++ {
		if err := h.store.DeleteItemWithWALSeq(ctx, qID, 1000+int64(i), makeTestItemKey(i), i, 100+i); err != nil {
			t.Fatalf("DeleteItem seg1 %d: %v", i, err)
		}
	}
	for i := uint64(11); i <= 19; i++ {
		if err := h.store.DeleteItemWithWALSeq(ctx, qID, 2000+int64(i), makeTestItemKey(i), i, 100+i); err != nil {
			t.Fatalf("DeleteItem seg2 %d: %v", i, err)
		}
	}

	// Run GC with DeferFlush: true -> zero Pebble flushes and zero unlinks yet!
	flushesBefore := hook.flushes.Load()
	gcDef, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		RelocateLiveRatio:   0.5,
		MaxRelocateSegments: 4,
		DeferFlush:          true,
	})
	if err != nil {
		t.Fatalf("RunMaintenanceGC DeferFlush: %v", err)
	}
	if !gcDef.NeedsFlush {
		t.Fatalf("expected NeedsFlush == true under DeferFlush")
	}
	if gcDef.RelocatedSegments != 1 {
		t.Fatalf("expected 1 relocated segment, got %d", gcDef.RelocatedSegments)
	}
	if hook.flushes.Load() != flushesBefore {
		t.Fatalf("DeferFlush unexpectedly called Flush (%d -> %d)", flushesBefore, hook.flushes.Load())
	}
	// Both seg1 and seg2 MUST still exist on disk before Pebble flushes.
	if _, exists := h.clog.SegmentInfo(seg1ID); !exists {
		t.Fatalf("zero-live seg %d unlinked before Pebble flush", seg1ID)
	}
	if _, exists := h.clog.SegmentInfo(seg2ID); !exists {
		t.Fatalf("relocated seg %d unlinked before Pebble flush", seg2ID)
	}

	// Perform ONE shared external flush cut + single Pebble Flush + FinalizeRecycledSegments.
	tok, err := h.store.BeginExternalFlush(ctx)
	if err != nil {
		t.Fatalf("BeginExternalFlush: %v", err)
	}
	fErr := hook.Flush(ctx)
	h.store.EndExternalFlush(tok, fErr)
	if fErr != nil {
		t.Fatalf("shared Flush: %v", fErr)
	}
	if got := hook.flushes.Load() - flushesBefore; got != 1 {
		t.Fatalf("expected exactly 1 shared Flush, got %d", got)
	}

	fin, err := h.store.FinalizeRecycledSegments(ctx)
	if err != nil {
		t.Fatalf("FinalizeRecycledSegments: %v", err)
	}
	if fin.RecycledSegments < 2 {
		t.Fatalf("expected >= 2 finalized recycled segments, got %d", fin.RecycledSegments)
	}
	// No additional Flush should have been needed since EndExternalFlush covered minApplySeq.
	if got := hook.flushes.Load() - flushesBefore; got != 1 {
		t.Fatalf("FinalizeRecycledSegments triggered extra Flush (%d total, want 1)", got)
	}
	if _, exists := h.clog.SegmentInfo(seg1ID); exists {
		t.Fatalf("seg %d still present after FinalizeRecycledSegments", seg1ID)
	}
	if _, exists := h.clog.SegmentInfo(seg2ID); exists {
		t.Fatalf("seg %d still present after FinalizeRecycledSegments", seg2ID)
	}

	// Verify item 20 survived intact in its relocated segment across reopen.
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}
	_ = h.store.Close()
	h.store = nil

	recPart, err := h.memPool.OpenPartition(1, partition.PartitionID(1))
	if err != nil {
		t.Fatalf("OpenPartition: %v", err)
	}
	defer func() { _ = recPart.Close() }()
	recStore, err := Open(Config{
		ColdLog: h.clog,
		Mem:     recPart,
		Clock:   h.clk,
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = recStore.Close() }()

	got20, ok, err := recStore.LookupExactItem(ctx, qID, makeTestItemKey(20), 20)
	if err != nil || !ok || got20.Ref.SegmentID == seg2ID {
		t.Fatalf("item 20 after deferred GC + reopen: got=%+v ok=%v err=%v", got20, ok, err)
	}
	lease, err := recStore.ReadPayloadBatch(ctx, 1, []coldlog.PayloadRef{got20.Ref})
	if err != nil {
		t.Fatalf("ReadPayloadBatch item 20: %v", err)
	}
	if !bytes.Equal(lease.Payload(0), makePayload(20, 256)) {
		lease.Release()
		t.Fatalf("item 20 payload corrupted")
	}
	lease.Release()

	// Verify FinalizeRecycledSegments auto-flushes safely if caller did NOT flush first.
	if err := recStore.DeleteItemWithWALSeq(ctx, qID, 2020, makeTestItemKey(20), 20, 500); err != nil {
		t.Fatalf("DeleteItem 20: %v", err)
	}
	gcDef2, err := recStore.RunMaintenanceGC(ctx, MaintenanceGCConfig{DeferFlush: true})
	if err != nil {
		t.Fatalf("RunMaintenanceGC DeferFlush 2: %v", err)
	}
	if !gcDef2.NeedsFlush {
		t.Fatalf("expected NeedsFlush == true for last zero-live segment")
	}
	fin2, err := recStore.FinalizeRecycledSegments(ctx)
	if err != nil {
		t.Fatalf("FinalizeRecycledSegments auto-flush: %v", err)
	}
	if fin2.RecycledSegments != 1 {
		t.Fatalf("expected 1 recycled segment from auto-flushing finalize, got %d", fin2.RecycledSegments)
	}
	if segs := h.clog.ListSegments(); len(segs) != 0 {
		t.Fatalf("expected 0 remaining coldlog segments, got %d", len(segs))
	}
}

// TestInFlightReputIngestionAndOrderCleanup verifies that an older in-flight
// DeleteItem deletes stale Pebble 0x79/0x7A/0x7B when a concurrent re-put is
// still in memory or canceled before ingest, while preserving a re-put that has
// actually ingested into Pebble.
func TestInFlightReputIngestionAndOrderCleanup(t *testing.T) {
	ctx := context.Background()

	t.Run("ReputStillInMemoryDeletesOldOrderNoDoubleElig", func(t *testing.T) {
		var hook *flushHookBackend
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
			hook = &flushHookBackend{IndexBackend: NewMemBackend(c.Mem)}
			c.Index = hook
		})
		defer h.close()

		const (
			qID  uint64 = 71
			seq  uint64 = 10
			atMS int64  = 5000
		)
		key := makeTestItemKey(71)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: atMS, ItemKey: key, EnqueueSeq: seq, WALSeq: 10,
			EncodedLen: 128, Payload: makePayload(1, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold v1: %v", err)
		}
		if err := h.store.FlushAndSeal(ctx); err != nil {
			t.Fatalf("FlushAndSeal v1: %v", err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST v1: %v", err)
		}

		paused := make(chan struct{})
		release := make(chan struct{})
		var armed atomic.Bool
		armed.Store(true)
		hook.onApply = func(fn func(IndexWriter) error, lsn uint64, next func(func(IndexWriter) error, uint64) error) error {
			if armed.CompareAndSwap(true, false) {
				close(paused)
				<-release
			}
			return next(fn, lsn)
		}

		delErr := make(chan error, 1)
		go func() {
			delErr <- h.store.DeleteItemWithWALSeq(ctx, qID, atMS, key, seq, 11)
		}()
		<-paused

		// Re-put same exactKey at the same AtMS in memory (not yet ingested to Pebble).
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: atMS, ItemKey: key, EnqueueSeq: seq, WALSeq: 12,
			EncodedLen: 128, Payload: makePayload(2, 128),
		}); err != nil {
			close(release)
			t.Fatalf("PutDirectCold v2: %v", err)
		}
		if err := h.store.FlushSpillBuffers(ctx); err != nil {
			close(release)
			t.Fatalf("FlushSpillBuffers v2: %v", err)
		}

		close(release)
		if err := <-delErr; err != nil {
			t.Fatalf("DeleteItem v1: %v", err)
		}

		// ScanDueEligibility must see Count == 1 (no double-count from stale DB 0x7A).
		eligs, err := h.store.ScanDueEligibility(ctx, math.MaxInt64, 10)
		if err != nil {
			t.Fatalf("ScanDueEligibility: %v", err)
		}
		if len(eligs) != 1 || eligs[0].Count != 1 {
			t.Fatalf("eligibility = %+v, want single entry with Count=1", eligs)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST v2: %v", err)
		}
		if got, ok, err := h.store.LookupExactItem(ctx, qID, key, seq); err != nil || !ok || got.AtMS != atMS {
			t.Fatalf("v2 lookup after SST flush: got=%+v ok=%v err=%v", got, ok, err)
		}
	})

	t.Run("ReputAlreadyIngestedToPebblePreserved", func(t *testing.T) {
		var hook *flushHookBackend
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
			hook = &flushHookBackend{IndexBackend: NewMemBackend(c.Mem)}
			c.Index = hook
		})
		defer h.close()

		const (
			qID  uint64 = 72
			seq  uint64 = 10
			atMS int64  = 6000
		)
		key := makeTestItemKey(72)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: atMS, ItemKey: key, EnqueueSeq: seq, WALSeq: 10,
			EncodedLen: 128, Payload: makePayload(1, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold v1: %v", err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST v1: %v", err)
		}

		paused := make(chan struct{})
		release := make(chan struct{})
		var armed atomic.Bool
		armed.Store(true)
		hook.onApply = func(fn func(IndexWriter) error, lsn uint64, next func(func(IndexWriter) error, uint64) error) error {
			if armed.CompareAndSwap(true, false) {
				close(paused)
				<-release
			}
			return next(fn, lsn)
		}

		delErr := make(chan error, 1)
		go func() {
			delErr <- h.store.DeleteItemWithWALSeq(ctx, qID, atMS, key, seq, 11)
		}()
		<-paused

		// Re-put v2 and ingest it all the way into Pebble before releasing DeleteItem(v1).
		v2Payload := makePayload(99, 128)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: atMS + 500, ItemKey: key, EnqueueSeq: seq, WALSeq: 12,
			EncodedLen: 128, Payload: v2Payload,
		}); err != nil {
			close(release)
			t.Fatalf("PutDirectCold v2: %v", err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			close(release)
			t.Fatalf("FlushPendingSST v2: %v", err)
		}

		close(release)
		if err := <-delErr; err != nil {
			t.Fatalf("DeleteItem v1: %v", err)
		}

		got, ok, err := h.store.LookupExactItem(ctx, qID, key, seq)
		if err != nil || !ok || got.AtMS != atMS+500 {
			t.Fatalf("ingested v2 was deleted by stale DeleteItem: got=%+v ok=%v err=%v", got, ok, err)
		}
	})

	t.Run("ReputCanceledInMemoryStillDeletesOldPebbleEntry", func(t *testing.T) {
		var hook *flushHookBackend
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
			hook = &flushHookBackend{IndexBackend: NewMemBackend(c.Mem)}
			c.Index = hook
		})
		defer h.close()

		const (
			qID  uint64 = 73
			seq  uint64 = 10
			atMS int64  = 7000
		)
		gOld := makeTestGroupID(0x111)
		gTemp := makeTestGroupID(0x222)
		key := makeTestItemKey(73)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: atMS, ItemKey: key, EnqueueSeq: seq, WALSeq: 10,
			GroupID: gOld, EncodedLen: 128, Payload: makePayload(1, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold v1: %v", err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST v1: %v", err)
		}

		paused := make(chan struct{})
		release := make(chan struct{})
		var armed atomic.Bool
		armed.Store(true)
		hook.onApply = func(fn func(IndexWriter) error, lsn uint64, next func(func(IndexWriter) error, uint64) error) error {
			if armed.CompareAndSwap(true, false) {
				close(paused)
				<-release
			}
			return next(fn, lsn)
		}

		delErr := make(chan error, 1)
		go func() {
			delErr <- h.store.DeleteItemWithWALSeq(ctx, qID, atMS, key, seq, 11)
		}()
		<-paused

		// Re-put v2 in memory with gTemp, then cancel gTemp before v2 ever reaches Pebble.
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: atMS, ItemKey: key, EnqueueSeq: seq, WALSeq: 12,
			GroupID: gTemp, EncodedLen: 128, Payload: makePayload(2, 128),
		}); err != nil {
			close(release)
			t.Fatalf("PutDirectCold v2: %v", err)
		}
		if err := h.store.CancelGroup(ctx, 0, gTemp, 50); err != nil {
			close(release)
			t.Fatalf("CancelGroup gTemp: %v", err)
		}

		close(release)
		if err := <-delErr; err != nil {
			t.Fatalf("DeleteItem v1: %v", err)
		}

		if _, ok, err := h.store.LookupExactItem(ctx, qID, key, seq); err != nil || ok {
			t.Fatalf("old Pebble v1 survived after canceled in-memory re-put: ok=%v err=%v", ok, err)
		}
	})
}

// TestExternalFlushPanicSafetyAndIdempotentEnd verifies that a panic inside
// IndexBackend.Flush restores the WAL floor and does not deadlock future
// flushes, and that duplicate EndExternalFlush calls are safe no-ops.
func TestExternalFlushPanicSafetyAndIdempotentEnd(t *testing.T) {
	ctx := context.Background()
	var hook *flushHookBackend
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		hook = &flushHookBackend{IndexBackend: NewMemBackend(c.Mem)}
		c.Index = hook
	})
	defer h.close()

	if err := h.store.SetStoreMeta(ctx, StoreMeta{AppliedWALSeq: 250}); err != nil {
		t.Fatalf("SetStoreMeta: %v", err)
	}
	hook.onFlush = func(context.Context, func(context.Context) error) error {
		panic("injected flush panic")
	}

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = h.store.FlushIndex(ctx)
	}()
	if !panicked {
		t.Fatalf("expected panic during FlushIndex")
	}
	if floor := h.store.WALReclaimFloor(); floor != 250 {
		t.Fatalf("WALReclaimFloor after panicked FlushIndex = %d, want 250", floor)
	}

	hook.onFlush = nil
	tok, err := h.store.BeginExternalFlush(ctx)
	if err != nil || !tok.active {
		t.Fatalf("BeginExternalFlush after panic recovery: tok=%+v err=%v", tok, err)
	}
	if err := hook.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	h.store.EndExternalFlush(tok, nil)
	// Duplicate call with the same token must be a safe no-op.
	h.store.EndExternalFlush(tok, nil)
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("WALReclaimFloor after EndExternalFlush = %d, want 0", floor)
	}
}

// TestUngroupedAndFinalizeSegmentsNotRewrittenByCancelGroup verifies that live
// segments containing only ungrouped (GroupIDHash == 0) or Finalize items are
// not rewritten when an unrelated active CancelGroup is present.
func TestUngroupedAndFinalizeSegmentsNotRewrittenByCancelGroup(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	// Segment 1: ungrouped item (GroupID == zero) + finalize item.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 1, AtMS: 1000, ItemKey: makeTestItemKey(1), EnqueueSeq: 1, WALSeq: 1,
		GroupID: [16]byte{}, EncodedLen: 256, Payload: makePayload(1, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold ungrouped: %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 1, AtMS: 1001, ItemKey: makeTestItemKey(2), EnqueueSeq: 2, WALSeq: 2,
		GroupID: makeTestGroupID(0x3333), Flags: queue.ItemFlagFinalize, EncodedLen: 256, Payload: makePayload(2, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold finalize: %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal seg1: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST seg1: %v", err)
	}
	seg1ID := h.store.ListSegmentManifests()[0].SegmentID

	// Segment 2: active (unsealed) segment with grouped item.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 2, AtMS: 2000, ItemKey: makeTestItemKey(3), EnqueueSeq: 3, WALSeq: 3,
		GroupID: makeTestGroupID(0x4444), EncodedLen: 256, Payload: makePayload(3, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold grouped: %v", err)
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync seg2: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST seg2: %v", err)
	}
	if err := h.store.CancelGroup(ctx, 0, makeTestGroupID(0x4444), 100); err != nil {
		t.Fatalf("CancelGroup 0x4444: %v", err)
	}

	gcStats, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{MaxRelocateSegments: 4})
	if err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	if gcStats.RelocatedSegments != 0 {
		t.Fatalf("RelocatedSegments = %d, want 0 (ungrouped/finalize seg %d must not be rewritten)", gcStats.RelocatedSegments, seg1ID)
	}
	if _, ok := h.store.SegmentManifest(seg1ID); !ok {
		t.Fatalf("ungrouped/finalize segment %d disappeared", seg1ID)
	}
}

// TestBulkCancelShadowedOrderKeyInPendingNotResurrected verifies that when two
// items sharing the same (QueueID, AtMS, ItemKey) sit in pendingExact on an
// already-tracked active segment, BulkCancel prunes the shadowed older
// EnqueueSeq and RunMaintenanceGC + FlushPendingSST never resurrect it.
func TestBulkCancelShadowedOrderKeyInPendingNotResurrected(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	// 1. Flush an unrelated item (QueueID=99) into active segment S1 so
	// segQueueFilter[S1] already exists as {99} while S1 remains unsealed.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 99, AtMS: 500, ItemKey: makeTestItemKey(99), EnqueueSeq: 1, WALSeq: 1,
		EncodedLen: 128, Payload: makePayload(99, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold unrelated: %v", err)
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync unrelated: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST unrelated: %v", err)
	}

	// 2. Spill A(seq=10) and B(seq=50) sharing (QueueID=1, AtMS=100, ItemKey=K)
	// into active S1 and flush spill buffers so both sit in pendingExact while
	// pendingByQueue[1] holds only B(seq=50).
	sharedKey := makeTestItemKey(1)
	if err := h.store.Spill(ctx,
		SpillEntry{
			QueueID: 1, AtMS: 100, ItemKey: sharedKey, EnqueueSeq: 10, WALSeq: 10,
			EncodedLen: 128, Payload: makePayload(10, 128),
		},
		SpillEntry{
			QueueID: 1, AtMS: 100, ItemKey: sharedKey, EnqueueSeq: 50, WALSeq: 50,
			EncodedLen: 128, Payload: makePayload(50, 128),
		},
	); err != nil {
		t.Fatalf("Spill A+B: %v", err)
	}
	if err := h.store.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("FlushSpillBuffers A+B: %v", err)
	}

	// Verify pendingCountByQueue tracked both items while pendingByQueue has 1 entry.
	h.store.metaMu.Lock()
	pendCnt := h.store.pendingCountByQueue[1]
	byQLen := len(h.store.pendingByQueue[1])
	h.store.metaMu.Unlock()
	if pendCnt != 2 || byQLen != 1 {
		t.Fatalf("pendingCountByQueue[1]=%d len(pendingByQueue[1])=%d, want 2 and 1", pendCnt, byQLen)
	}

	// 3. BulkCancel(1, 20), run GC, then flush SST.
	if err := h.store.BulkCancel(ctx, 1, 20); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{}); err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// 4. A(seq=10) must NOT be resurrected; B(seq=50) must survive.
	if _, ok, err := h.store.LookupExactItem(ctx, 1, sharedKey, 10); err != nil || ok {
		t.Fatalf("canceled shadowed item A(seq=10) resurrected: ok=%v err=%v", ok, err)
	}
	gotB, ok, err := h.store.LookupExactItem(ctx, 1, sharedKey, 50)
	if err != nil || !ok || gotB.EnqueueSeq != 50 {
		t.Fatalf("surviving item B(seq=50) missing: got=%+v ok=%v err=%v", gotB, ok, err)
	}
}

// TestRetryFlushDrainsOrphanedSSTMetaWALPins verifies that a retry
// FlushPendingSST carrying only dirty manifests (metaPinID == 0) drains
// orphaned pendingSSTMetaWALPins once persistSSTMetadata succeeds, and restores
// them cleanly if persistSSTMetadata fails.
func TestRetryFlushDrainsOrphanedSSTMetaWALPins(t *testing.T) {
	ctx := context.Background()
	var hook *flushHookBackend
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		hook = &flushHookBackend{IndexBackend: NewMemBackend(c.Mem)}
		c.Index = hook
	})
	defer h.close()

	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 1, AtMS: 1000, ItemKey: makeTestItemKey(1), EnqueueSeq: 1, WALSeq: 100,
		EncodedLen: 128, Payload: makePayload(1, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold: %v", err)
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}

	// Fail the first two persistSSTMetadata Apply calls so FlushPendingSST #1
	// ingests data and leaves an orphaned pin + dirty manifest, and retry #1
	// (with metaPinID == 0) fails and must restore the drained pin.
	errInjected := errors.New("injected persistSSTMetadata failure")
	var remainingFails atomic.Int32
	remainingFails.Store(2)
	hook.onApply = func(fn func(IndexWriter) error, lsn uint64, next func(func(IndexWriter) error, uint64) error) error {
		if remainingFails.Add(-1) >= 0 {
			// Run fn against a failing wrapper? Returning error after calling fn
			// simulates Apply failing after metaMu drained the pin.
			_ = next(func(w IndexWriter) error {
				_ = fn(w)
				return errInjected
			}, lsn)
			return errInjected
		}
		return next(fn, lsn)
	}

	// Flush #1 ingests the SST (consuming pendingExact), then fails persistSSTMetadata.
	if _, err := h.store.FlushPendingSST(ctx); !errors.Is(err, errInjected) {
		t.Fatalf("FlushPendingSST #1 err = %v, want %v", err, errInjected)
	}
	if floor := h.store.WALReclaimFloor(); floor != 100 {
		t.Fatalf("WALReclaimFloor after failed persist #1 = %d, want 100", floor)
	}

	// Retry #1 has len(pendingExact)==0, len(dirtyManifests)>0 (metaPinID==0) and
	// also fails: drained pins must be restored so WALReclaimFloor stays at 100.
	if _, err := h.store.FlushPendingSST(ctx); !errors.Is(err, errInjected) {
		t.Fatalf("FlushPendingSST retry #1 err = %v, want %v", err, errInjected)
	}
	h.store.metaMu.Lock()
	pinCountAfterFail := len(h.store.pendingSSTMetaWALPins)
	h.store.metaMu.Unlock()
	if pinCountAfterFail == 0 {
		t.Fatalf("expected pendingSSTMetaWALPins restored after failed retry #1")
	}
	if floor := h.store.WALReclaimFloor(); floor != 100 {
		t.Fatalf("WALReclaimFloor after failed retry #1 = %d, want 100", floor)
	}

	// Retry #2 (still metaPinID == 0) succeeds and must drain pendingSSTMetaWALPins
	// completely so WALReclaimFloor returns to 0.
	hook.onApply = nil
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST retry #2: %v", err)
	}
	h.store.metaMu.Lock()
	pinCountAfterOK := len(h.store.pendingSSTMetaWALPins)
	h.store.metaMu.Unlock()
	if pinCountAfterOK != 0 {
		t.Fatalf("pendingSSTMetaWALPins = %d after successful retry, want 0", pinCountAfterOK)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("WALReclaimFloor after successful retry = %d, want 0", floor)
	}
}

// Keep unused imports checked cleanly if build constraints change.
var (
	_ = slices.Sort[[]uint64]
	_ = pebblepool.IngestStats{}
	_ = queue.ItemKey{}
)
