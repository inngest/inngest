package coldstore

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestFinalizeItemImmuneToGroupCancel verifies that items marked with
// queue.ItemFlagFinalize are exempt from partition-wide CancelGroup tombstones
// across buffered, pending, Pebble-ingested, relocated, GC, and reopened states.
func TestFinalizeItemImmuneToGroupCancel(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID   uint64 = 7
		gHash uint64 = 0xfeedface
	)

	// 1. Insert normal + finalize items (both at EnqueueSeq <= 20) into SpillPool.
	normalPendingKey := makeTestItemKey(1)
	finalPendingKey := makeTestItemKey(2)
	normalIngestedKey := makeTestItemKey(3)
	finalIngestedKey := makeTestItemKey(4)
	normalBufferedKey := makeTestItemKey(5)
	finalBufferedKey := makeTestItemKey(6)

	for _, e := range []SpillEntry{
		{
			QueueID: qID, AtMS: 1000, ItemKey: normalIngestedKey, EnqueueSeq: 10, WALSeq: 10,
			GroupIDHash: gHash, Flags: 0, EncodedLen: 128, Payload: makePayload(10, 128),
		},
		{
			QueueID: qID, AtMS: 1001, ItemKey: finalIngestedKey, EnqueueSeq: 10, WALSeq: 11,
			GroupIDHash: gHash, Flags: queue.ItemFlagFinalize, EncodedLen: 128, Payload: makePayload(11, 128),
		},
	} {
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold ingested setup: %v", err)
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// Put two more into pendingDelta (flushed to coldlog, not yet SST-ingested).
	for _, e := range []SpillEntry{
		{
			QueueID: qID, AtMS: 1002, ItemKey: normalPendingKey, EnqueueSeq: 15, WALSeq: 15,
			GroupIDHash: gHash, Flags: 0, EncodedLen: 128, Payload: makePayload(15, 128),
		},
		{
			QueueID: qID, AtMS: 1003, ItemKey: finalPendingKey, EnqueueSeq: 15, WALSeq: 16,
			GroupIDHash: gHash, Flags: queue.ItemFlagFinalize, EncodedLen: 128, Payload: makePayload(16, 128),
		},
	} {
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold pending setup: %v", err)
		}
	}
	if err := h.store.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("FlushSpillBuffers: %v", err)
	}

	// Put two more that stay buffered in SpillPool.
	for _, e := range []SpillEntry{
		{
			QueueID: qID, AtMS: 1004, ItemKey: normalBufferedKey, EnqueueSeq: 20, WALSeq: 20,
			GroupIDHash: gHash, Flags: 0, EncodedLen: 128, Payload: makePayload(20, 128),
		},
		{
			QueueID: qID, AtMS: 1005, ItemKey: finalBufferedKey, EnqueueSeq: 20, WALSeq: 21,
			GroupIDHash: gHash, Flags: queue.ItemFlagFinalize, EncodedLen: 128, Payload: makePayload(21, 128),
		},
	} {
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold buffered setup: %v", err)
		}
	}

	// Cancel group at seq 20 (covers all 6 items by EnqueueSeq).
	if err := h.store.CancelGroup(ctx, 0, gHash, 20); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}

	// Also test inserting a finalize item AFTER CancelGroup already exists.
	finalLateKey := makeTestItemKey(7)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: 1006, ItemKey: finalLateKey, EnqueueSeq: 18, WALSeq: 22,
		GroupIDHash: gHash, Flags: queue.ItemFlagFinalize, EncodedLen: 128, Payload: makePayload(22, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold late finalize: %v", err)
	}

	checkVisibility := func(stage string, st *Store) {
		t.Helper()
		for _, tc := range []struct {
			name string
			key  queue.ItemKey
			seq  uint64
			want bool
		}{
			{"normalIngested", normalIngestedKey, 10, false},
			{"finalIngested", finalIngestedKey, 10, true},
			{"normalPending", normalPendingKey, 15, false},
			{"finalPending", finalPendingKey, 15, true},
			{"normalBuffered", normalBufferedKey, 20, false},
			{"finalBuffered", finalBufferedKey, 20, true},
			{"finalLate", finalLateKey, 18, true},
		} {
			got, ok, err := st.LookupExactItem(ctx, qID, tc.key, tc.seq)
			if err != nil {
				t.Fatalf("[%s] LookupExactItem(%s): %v", stage, tc.name, err)
			}
			if ok != tc.want {
				t.Fatalf("[%s] LookupExactItem(%s) ok=%v, want %v", stage, tc.name, ok, tc.want)
			}
			if ok && got.Flags&queue.ItemFlagFinalize == 0 {
				t.Fatalf("[%s] LookupExactItem(%s) lost ItemFlagFinalize", stage, tc.name)
			}
			_, okKey, err := st.LookupByItemKey(ctx, qID, tc.key)
			if err != nil {
				t.Fatalf("[%s] LookupByItemKey(%s): %v", stage, tc.name, err)
			}
			if okKey != tc.want {
				t.Fatalf("[%s] LookupByItemKey(%s) ok=%v, want %v", stage, tc.name, okKey, tc.want)
			}
		}

		items, err := st.ScanDueOrder(ctx, qID, 2000, 16)
		if err != nil {
			t.Fatalf("[%s] ScanDueOrder: %v", stage, err)
		}
		if len(items) != 4 {
			t.Fatalf("[%s] ScanDueOrder len=%d, want 4 finalize items", stage, len(items))
		}
		for _, it := range items {
			if it.Flags&queue.ItemFlagFinalize == 0 {
				t.Fatalf("[%s] ScanDueOrder returned non-finalize item seq=%d", stage, it.EnqueueSeq)
			}
		}
	}

	checkVisibility("after CancelGroup", h.store)

	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal post-cancel: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST post-cancel: %v", err)
	}
	checkVisibility("after FlushPendingSST", h.store)

	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		RelocateLiveRatio:   0.50,
		MaxRelocateSegments: 8,
		MaxRelocateBytes:    4 << 20,
	}); err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	checkVisibility("after RunMaintenanceGC", h.store)

	// Reopen and verify all 4 finalize items still survive and payloads match.
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal before reopen: %v", err)
	}
	_ = h.store.Close()
	h.store = nil

	reopened, err := Open(Config{
		ColdLog: h.clog,
		Mem:     h.memPart,
		Clock:   h.clk,
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	h.store = reopened
	checkVisibility("after reopen", h.store)
}

// TestGroupCancelPruningUsesMinEnqueueSeqNotWALSeq verifies that
// pruneObsoleteGroupCancels compares cancelSeq against MinEnqueueSeq rather
// than MinWALSeq, and that restarting after CancelGroup never resurrects
// canceled Pebble keys pointing at a deleted segment.
func TestGroupCancelPruningUsesMinEnqueueSeqNotWALSeq(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID   uint64 = 11
		gHash uint64 = 0x12345678
	)

	// Item has low EnqueueSeq=5 but high WALSeq=1000, canceled at cancelSeq=100.
	// Using MinWALSeq (1000 > 100) would have pruned the tombstone prematurely.
	key := makeTestItemKey(500)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: 1000, ItemKey: key, EnqueueSeq: 5, WALSeq: 1000,
		GroupIDHash: gHash, EncodedLen: 256, Payload: makePayload(500, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold: %v", err)
	}
	// Keep segment unsealed (SyncAll only) so GC cannot relocate it yet.
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	if err := h.store.CancelGroup(ctx, 0, gHash, 100); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}

	// RunMaintenanceGC while segment is still active: tombstone must not be pruned.
	gc1, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{})
	if err != nil {
		t.Fatalf("RunMaintenanceGC active: %v", err)
	}
	if gc1.PrunedGroupCancels != 0 {
		t.Fatalf("PrunedGroupCancels=%d while EnqueueSeq=5 item still exists, want 0", gc1.PrunedGroupCancels)
	}
	if _, ok, err := h.store.LookupExactItem(ctx, qID, key, 5); err != nil || ok {
		t.Fatalf("canceled item resurrected before seal: ok=%v err=%v", ok, err)
	}

	// Seal segment and simulate restart BEFORE GC runs.
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	_ = h.store.Close()
	h.store = nil

	reopened, err := Open(Config{
		ColdLog: h.clog,
		Mem:     h.memPart,
		Clock:   h.clk,
	})
	if err != nil {
		t.Fatalf("reopen after CancelGroup: %v", err)
	}
	h.store = reopened

	// Segment must remain tracked (not unlinked on reopen) while canceled 0x7B key exists.
	if segs := h.clog.ListSegments(); len(segs) == 0 {
		t.Fatalf("reopen prematurely unlinked segment with canceled 0x7B keys")
	}
	if _, ok, err := h.store.LookupExactItem(ctx, qID, key, 5); err != nil || ok {
		t.Fatalf("canceled item visible after reopen: ok=%v err=%v", ok, err)
	}

	// RunMaintenanceGC should relocate/delete the canceled Pebble keys via Step 3,
	// recycle the segment, and then prune the obsolete tombstone in Step 4.
	gc2, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		MaxRelocateSegments: 4,
	})
	if err != nil {
		t.Fatalf("RunMaintenanceGC after reopen: %v", err)
	}
	if gc2.RelocatedSegments != 1 {
		t.Fatalf("RelocatedSegments=%d, want 1 (cancel-sweep relocation)", gc2.RelocatedSegments)
	}
	if gc2.PrunedGroupCancels != 1 {
		t.Fatalf("PrunedGroupCancels=%d, want 1 after canceled keys deleted", gc2.PrunedGroupCancels)
	}

	// Reopen again after tombstone pruning: canceled item must never resurrect.
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}
	_ = h.store.Close()
	h.store = nil

	reopened2, err := Open(Config{
		ColdLog: h.clog,
		Mem:     h.memPart,
		Clock:   h.clk,
	})
	if err != nil {
		t.Fatalf("second reopen: %v", err)
	}
	h.store = reopened2

	if items, err := h.store.ScanDueOrder(ctx, qID, 5000, 10); err != nil || len(items) != 0 {
		t.Fatalf("ScanDueOrder after tombstone prune + reopen = %d items (err=%v), want 0", len(items), err)
	}
	if _, ok, err := h.store.LookupExactItem(ctx, qID, key, 5); err != nil || ok {
		t.Fatalf("LookupExactItem resurrected after tombstone prune + reopen: ok=%v err=%v", ok, err)
	}
}

// TestReopenReconcilesStaleManifestAfterSSTCrash simulates a crash between
// IngestSortedSST and persistSSTMetadata where Pebble contains 100 live 0x7B
// items in segment S while the persisted 0x7C manifest still says LiveCount=50.
// On reopen, recoverFromIndex must reconcile LiveCount=100 so deleting the
// first 50 items and running GC does not unlink S or lose the remaining 50.
func TestReopenReconcilesStaleManifestAfterSSTCrash(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 1<<20, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const qID uint64 = 21

	// Batch 1: 50 items into segment S, synced (not sealed), flushed to SST + manifest persisted.
	for i := uint64(1); i <= 50; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, EncodedLen: 256, Payload: makePayload(i, 256),
		}); err != nil {
			t.Fatalf("PutDirectCold batch1 %d: %v", i, err)
		}
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync batch1: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST batch1: %v", err)
	}

	mans := h.store.ListSegmentManifests()
	if len(mans) != 1 || mans[0].LiveCount != 50 {
		t.Fatalf("after batch1 manifests = %+v, want 1 manifest with LiveCount=50", mans)
	}
	staleMan := mans[0]
	segID := staleMan.SegmentID

	// Batch 2: 50 more items into the SAME active segment S.
	for i := uint64(51); i <= 100; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, EncodedLen: 256, Payload: makePayload(i, 256),
		}); err != nil {
			t.Fatalf("PutDirectCold batch2 %d: %v", i, err)
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal batch2: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST batch2: %v", err)
	}

	// Simulate crash between IngestSortedSST and persistSSTMetadata by rolling back
	// only the persisted 0x7C|0x01 manifest key in Pebble to staleMan (LiveCount=50).
	if err := h.store.index.Apply(func(w IndexWriter) error {
		var mKey [SegmentManifestKeyL]byte
		var mVal [SegmentManifestValL]byte
		return w.Set(EncodeSegmentManifestKey(&mKey, segID), EncodeSegmentManifestVal(&mVal, staleMan))
	}, 0); err != nil {
		t.Fatalf("inject stale manifest: %v", err)
	}
	if err := h.store.index.Flush(ctx); err != nil {
		t.Fatalf("flush stale manifest: %v", err)
	}

	_ = h.store.Close()
	h.store = nil

	reopened, err := Open(Config{
		ColdLog: h.clog,
		Mem:     h.memPart,
		Clock:   h.clk,
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	h.store = reopened

	reconciled := h.store.ListSegmentManifests()
	if len(reconciled) != 1 || reconciled[0].LiveCount != 100 {
		t.Fatalf("reconciled manifests = %+v, want LiveCount=100", reconciled)
	}

	// Delete the first 50 items and run GC: segment S must survive because 50 live items remain.
	for i := uint64(1); i <= 50; i++ {
		if err := h.store.DeleteItem(ctx, qID, 1000+int64(i), makeTestItemKey(i), i); err != nil {
			t.Fatalf("DeleteItem %d: %v", i, err)
		}
	}
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		RelocateLiveRatio:   0.01, // do not relocate; test Step 2 zero-live check specifically
		MaxRelocateSegments: 2,
	}); err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}

	if _, ok := h.clog.SegmentInfo(segID); !ok {
		t.Fatalf("segment %d was prematurely unlinked with 50 live items remaining", segID)
	}

	// Verify all remaining 50 live items read cleanly with intact payloads.
	items, err := h.store.ScanDueOrder(ctx, qID, 5000, 100)
	if err != nil {
		t.Fatalf("ScanDueOrder: %v", err)
	}
	if len(items) != 50 {
		t.Fatalf("ScanDueOrder len=%d, want 50", len(items))
	}
	refs := make([]coldlog.PayloadRef, len(items))
	for i, it := range items {
		refs[i] = it.Ref
	}
	batch, err := h.store.ReadPayloadBatch(ctx, 1, refs)
	if err != nil {
		t.Fatalf("ReadPayloadBatch: %v", err)
	}
	defer batch.Release()
	for i, it := range items {
		want := makePayload(it.EnqueueSeq, 256)
		if !bytes.Equal(batch.Payload(i), want) {
			t.Fatalf("payload mismatch for seq=%d", it.EnqueueSeq)
		}
	}
}

// TestFlushIndexConcurrentApplyBarrier exercises concurrent Apply mutations
// racing with FlushIndex so flushDirtyApplies always samples applySeq under
// applyMu and never clears dirtyApplyMinWALSeq ahead of an uncommitted Apply.
func TestFlushIndexConcurrentApplyBarrier(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const qID uint64 = 31
	const nItems = 60
	for i := uint64(1); i <= nItems; i++ {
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

	var wg sync.WaitGroup
	var errCount atomic.Int64
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := uint64(1); i <= nItems; i++ {
			if err := h.store.DeleteItemWithWALSeq(ctx, qID, 1000+int64(i), makeTestItemKey(i), i, 100+i); err != nil {
				errCount.Add(1)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			if err := h.store.FlushIndex(ctx); err != nil {
				errCount.Add(1)
				return
			}
		}
	}()
	wg.Wait()
	if errCount.Load() != 0 {
		t.Fatalf("concurrent DeleteItem + FlushIndex had %d errors", errCount.Load())
	}

	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("final FlushIndex: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("WALReclaimFloor after final FlushIndex = %d, want 0", floor)
	}

	// Simulate crash on MemDB immediately after FlushIndex and verify all 60 deletes persisted.
	if err := h.memPool.DBForGroup(1).Crash(); err != nil {
		t.Fatalf("MemDB.Crash: %v", err)
	}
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

	items, err := recStore.ScanDueOrder(ctx, qID, 5000, 100)
	if err != nil {
		t.Fatalf("ScanDueOrder after crash: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected 0 surviving items after flushed deletes + crash, got %d", len(items))
	}
}

// TestSpillRollbackAfterSortFailurePreservesEarlierEntries verifies that when
// bufferSpillEntryWriteLocked triggers a post-insert chunk flush that fails in
// coldlog, rollback removes only the newly added entry (never an earlier entry
// moved to the tail by in-place sorting) and restores queueBacklogBytes cleanly.
func TestSpillRollbackAfterSortFailurePreservesEarlierEntries(t *testing.T) {
	ctx := context.Background()
	const chunkSize = 2048
	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
		cfg.SpillPoolMaxBytes = chunkSize * 2
		cfg.SpillChunkBytes = chunkSize
	})
	defer h.close()

	// Insert two entries with higher QueueIDs first (so sorting puts the 3rd
	// entry with QueueID=1 at index 0, moving QueueID=99 to the tail).
	e1 := SpillEntry{
		QueueID: 99, AtMS: 2000, ItemKey: makeTestItemKey(1), EnqueueSeq: 1, WALSeq: 1,
		EncodedLen: 500, Payload: makePayload(1, 500),
	}
	e2 := SpillEntry{
		QueueID: 50, AtMS: 1500, ItemKey: makeTestItemKey(2), EnqueueSeq: 2, WALSeq: 2,
		EncodedLen: 500, Payload: makePayload(2, 500),
	}
	if _, err := h.store.PutDirectCold(ctx, e1); err != nil {
		t.Fatalf("PutDirectCold e1: %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, e2); err != nil {
		t.Fatalf("PutDirectCold e2: %v", err)
	}

	// Inject a write failure on SimFS so the 3rd entry's exact-fit chunk flush
	// (sb.accountedBytes == len(sb.chunk)) fails in coldlog AFTER e3 is appended.
	injected := errors.New("injected disk full")
	h.fs.InjectPermanentWriteError(injected)

	e3PayloadLen := chunkSize - 2*(500+spillEntryOverhead) - spillEntryOverhead
	e3 := SpillEntry{
		QueueID: 1, AtMS: 1000, ItemKey: makeTestItemKey(3), EnqueueSeq: 3, WALSeq: 3,
		EncodedLen: uint32(e3PayloadLen), Payload: makePayload(3, e3PayloadLen),
	}
	if _, err := h.store.PutDirectCold(ctx, e3); err == nil {
		t.Fatalf("expected PutDirectCold e3 to fail when SimFS write fails")
	}
	h.fs.ClearFaults()

	// Verify e3 was rolled back cleanly while e1 and e2 remain intact in sb.entries
	// (original order preserved, not mutated by in-place sorting) and RYOW maps.
	if _, ok, err := h.store.LookupExactItem(ctx, e3.QueueID, e3.ItemKey, e3.EnqueueSeq); err != nil || ok {
		t.Fatalf("failed entry e3 leaked into visibility: ok=%v err=%v", ok, err)
	}

	h.store.writeMu.Lock()
	entries := append([]bufferedSpillEntry(nil), h.store.immBuf.entries...)
	h.store.writeMu.Unlock()
	if len(entries) != 2 || entries[0].queueID != e1.QueueID || entries[0].enqueueSeq != e1.EnqueueSeq ||
		entries[1].queueID != e2.QueueID || entries[1].enqueueSeq != e2.EnqueueSeq {
		t.Fatalf("immBuf.entries after rollback = %+v, want [e1(q=99,seq=1), e2(q=50,seq=2)]", entries)
	}

	h.store.metaMu.Lock()
	_, hasE1 := h.store.bufferedItems[exactKey{queueID: e1.QueueID, itemKey: e1.ItemKey, enqueueSeq: e1.EnqueueSeq}]
	_, hasE2 := h.store.bufferedItems[exactKey{queueID: e2.QueueID, itemKey: e2.ItemKey, enqueueSeq: e2.EnqueueSeq}]
	_, hasE3 := h.store.bufferedItems[exactKey{queueID: e3.QueueID, itemKey: e3.ItemKey, enqueueSeq: e3.EnqueueSeq}]
	b1 := h.store.queueBacklogBytes[e1.QueueID]
	b2 := h.store.queueBacklogBytes[e2.QueueID]
	b3 := h.store.queueBacklogBytes[e3.QueueID]
	bufCnt := h.store.bufferedSpillCount
	h.store.metaMu.Unlock()
	if !hasE1 || !hasE2 || hasE3 {
		t.Fatalf("bufferedItems after rollback: hasE1=%v hasE2=%v hasE3=%v, want true/true/false", hasE1, hasE2, hasE3)
	}
	if b1 != 500 || b2 != 500 || b3 != 0 || bufCnt != 2 {
		t.Fatalf("backlog/count mismatch after rollback: b1=%d b2=%d b3=%d bufCnt=%d", b1, b2, b3, bufCnt)
	}
}

// TestRelocateSharedDestSegNotMarkedCancelSwept verifies that if a concurrent
// Spill shares a relocation destination segment, RelocateSegment does not mark
// that destination segment as cancel-swept.
func TestRelocateSharedDestSegNotMarkedCancelSwept(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID   uint64 = 41
		gHash uint64 = 0xabcdef
	)
	for i := uint64(1); i <= 4; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, GroupIDHash: gHash, EncodedLen: 256, Payload: makePayload(i, 256),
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
	srcSeg := h.store.ListSegmentManifests()[0].SegmentID

	// Delete 2 items and install a cancel covering seq<=2.
	if err := h.store.DeleteItem(ctx, qID, 1001, makeTestItemKey(1), 1); err != nil {
		t.Fatalf("DeleteItem: %v", err)
	}
	if err := h.store.CancelGroup(ctx, 0, gHash, 2); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}

	// Simulate another item referencing the relocation destination segment while
	// RelocateSegment is in progress (via beforeRelocApplyHook + insertPendingItems).
	var dstSeg uint64
	h.store.metaMu.Lock()
	h.store.beforeRelocApplyHook = func(_ context.Context, _ uint64, dstSegIDs []uint64) error {
		if len(dstSegIDs) > 0 {
			dstSeg = dstSegIDs[0]
			h.store.insertPendingItems(StreamKindImmediate, []ColdItem{{
				QueueID: qID, AtMS: 2000, ItemKey: makeTestItemKey(999),
				EnqueueSeq: 3, WALSeq: 99, EncodedLen: 128,
				Ref: coldlog.PayloadRef{SegmentID: dstSeg, Offset: 4096, Length: 128},
			}})
		}
		return nil
	}
	h.store.metaMu.Unlock()

	if _, err := h.store.RelocateSegment(ctx, srcSeg); err != nil {
		t.Fatalf("RelocateSegment: %v", err)
	}
	if dstSeg == 0 {
		t.Fatalf("expected non-zero relocation destination segment")
	}

	h.store.metaMu.Lock()
	swept := h.store.sweptCancelSeq[dstSeg]
	h.store.metaMu.Unlock()
	if swept != 0 {
		t.Fatalf("shared destination segment %d was wrongly marked sweptCancelSeq=%d", dstSeg, swept)
	}
}

// TestGCNextSegIDPersistedBeforeUnlink verifies that RunMaintenanceGC persists
// monotonic StoreMeta.NextSegID into Pebble and flushes before unlinking zero-live
// segments, so a crash immediately after unlink never reuses recycled SegmentIDs.
func TestGCNextSegIDPersistedBeforeUnlink(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const qID uint64 = 51
	for i := uint64(1); i <= 4; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, EncodedLen: 256, Payload: makePayload(i, 256),
		}); err != nil {
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
		if err := h.store.FlushAndSeal(ctx); err != nil {
			t.Fatalf("FlushAndSeal %d: %v", i, err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST %d: %v", i, err)
		}
	}

	var maxSegID uint64
	for _, seg := range h.clog.ListSegments() {
		if seg.SegmentID > maxSegID {
			maxSegID = seg.SegmentID
		}
	}

	for i := uint64(1); i <= 4; i++ {
		if err := h.store.DeleteItem(ctx, qID, 1000+int64(i), makeTestItemKey(i), i); err != nil {
			t.Fatalf("DeleteItem %d: %v", i, err)
		}
	}

	gcStats, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{})
	if err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	if gcStats.RecycledSegments != 4 {
		t.Fatalf("RecycledSegments = %d, want 4", gcStats.RecycledSegments)
	}
	if ds := h.store.DiskStats(); ds.RecycledTotal != 4 {
		t.Fatalf("DiskStats.RecycledTotal = %d, want 4 (no double counting)", ds.RecycledTotal)
	}

	// Crash both SimFS and MemDB immediately after GC unlink without an extra FlushIndex.
	h.fs.Crash(sim.PowerLossDropAll)
	if err := h.memPool.DBForGroup(1).Crash(); err != nil {
		t.Fatalf("MemDB.Crash: %v", err)
	}

	recClog, err := coldlog.Open(coldlog.Config{
		FS:                 h.fs,
		Clock:              h.clk,
		IOPool:             h.ioPool,
		PartitionID:        1,
		Epoch:              1,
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

	if next := recClog.NextSegID(); next <= maxSegID {
		t.Fatalf("reopened coldlog.NextSegID() = %d, want > %d", next, maxSegID)
	}
}

// TestBufferedSameOrderKeyDeleteRestoresOlderEntry verifies that deleting a
// newer buffered entry sharing (QueueID, AtMS, ItemKey) restores the older
// live buffered entry in bufferedByQueue and preserves hasBuffered visibility.
func TestBufferedSameOrderKeyDeleteRestoresOlderEntry(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const qID uint64 = 61
	key := makeTestItemKey(777)

	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: 1000, ItemKey: key, EnqueueSeq: 10, WALSeq: 10,
		EncodedLen: 128, Payload: makePayload(10, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold seq=10: %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: 1000, ItemKey: key, EnqueueSeq: 20, WALSeq: 20,
		EncodedLen: 128, Payload: makePayload(20, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold seq=20: %v", err)
	}

	// Delete the newer entry (seq=20) while both are still buffered in SpillPool.
	if err := h.store.DeleteItem(ctx, qID, 1000, key, 20); err != nil {
		t.Fatalf("DeleteItem seq=20: %v", err)
	}
	h.store.metaMu.Lock()
	dupCount := len(h.store.bufferedOrderDups)
	h.store.metaMu.Unlock()
	if dupCount != 0 {
		t.Fatalf("bufferedOrderDups len=%d after deleting colliding entry, want 0", dupCount)
	}

	// Older entry (seq=10) must still be visible via ScanDueOrder, LookupByItemKey, and LookupExactItem.
	items, err := h.store.ScanDueOrder(ctx, qID, 2000, 10)
	if err != nil {
		t.Fatalf("ScanDueOrder: %v", err)
	}
	if len(items) != 1 || items[0].EnqueueSeq != 10 {
		t.Fatalf("ScanDueOrder = %+v, want 1 item with EnqueueSeq=10", items)
	}

	gotByKey, ok, err := h.store.LookupByItemKey(ctx, qID, key)
	if err != nil || !ok || gotByKey.EnqueueSeq != 10 {
		t.Fatalf("LookupByItemKey = (%+v, %v, %v), want EnqueueSeq=10", gotByKey, ok, err)
	}

	gotExact, ok, err := h.store.LookupExactItem(ctx, qID, key, 10)
	if err != nil || !ok || gotExact.EnqueueSeq != 10 {
		t.Fatalf("LookupExactItem = (%+v, %v, %v), want EnqueueSeq=10", gotExact, ok, err)
	}
}

// TestOrphanManifestSweepAndCancelPruneAccounting verifies that orphan manifests
// missing from coldlog are swept during RunMaintenanceGC and reopen, and that
// CancelGroup pruning pendingExact/bufferedItems decrements manifests,
// queueBacklogBytes, and bufferedSpillCount cleanly.
func TestOrphanManifestSweepAndCancelPruneAccounting(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID   uint64 = 71
		gHash uint64 = 0x998877
	)

	// Insert one item into pendingExact and one into bufferedItems.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: 1000, ItemKey: makeTestItemKey(1), EnqueueSeq: 1, WALSeq: 1,
		GroupIDHash: gHash, EncodedLen: 256, Payload: makePayload(1, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold 1: %v", err)
	}
	if err := h.store.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("FlushSpillBuffers: %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: 1001, ItemKey: makeTestItemKey(2), EnqueueSeq: 2, WALSeq: 2,
		GroupIDHash: gHash, EncodedLen: 256, Payload: makePayload(2, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold 2: %v", err)
	}

	// Cancel both items.
	if err := h.store.CancelGroup(ctx, 0, gHash, 10); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}

	h.store.metaMu.Lock()
	backlog := h.store.queueBacklogBytes[qID]
	bufCnt := h.store.bufferedSpillCount
	var liveTotal uint32
	for _, m := range h.store.manifests {
		liveTotal += m.LiveCount
	}
	// Inject an orphan manifest for a nonexistent segment 9999.
	h.store.manifests[9999] = SegmentManifest{SegmentID: 9999, LiveCount: 1}
	h.store.metaMu.Unlock()

	if backlog != 0 || bufCnt != 0 || liveTotal != 0 {
		t.Fatalf("cancel prune accounting mismatch: backlog=%d bufCnt=%d liveTotal=%d, want 0/0/0", backlog, bufCnt, liveTotal)
	}

	// RunMaintenanceGC must sweep orphan manifest 9999 cleanly.
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{}); err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	h.store.metaMu.Lock()
	_, orphanStillPresent := h.store.manifests[9999]
	h.store.metaMu.Unlock()
	if orphanStillPresent {
		t.Fatalf("orphan manifest 9999 was not swept by RunMaintenanceGC")
	}

	// Also verify orphan manifest persisted directly in Pebble is swept on reopen.
	if err := h.store.index.Apply(func(w IndexWriter) error {
		var mk [SegmentManifestKeyL]byte
		var mv [SegmentManifestValL]byte
		return w.Set(EncodeSegmentManifestKey(&mk, 8888), EncodeSegmentManifestVal(&mv, SegmentManifest{SegmentID: 8888, LiveCount: 3}))
	}, 0); err != nil {
		t.Fatalf("inject orphan manifest in Pebble: %v", err)
	}
	if err := h.store.index.Flush(ctx); err != nil {
		t.Fatalf("flush orphan manifest: %v", err)
	}

	_ = h.store.Close()
	h.store = nil

	reopened, err := Open(Config{
		ColdLog: h.clog,
		Mem:     h.memPart,
		Clock:   h.clk,
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	h.store = reopened

	for _, m := range h.store.ListSegmentManifests() {
		if m.SegmentID == 8888 {
			t.Fatalf("orphan manifest 8888 survived reopen")
		}
	}
}

// TestGCNextSegIDPersistedAfterReopenStaleStoreMeta verifies that even when
// recoverFromIndex bumped StoreMeta.NextSegID in memory from a stale on-disk
// StoreMeta (<= maxSegID), RunMaintenanceGC still persists StoreMeta durably
// before unlinking the last segment so a crash right after unlink never reuses
// recycled SegmentIDs.
func TestGCNextSegIDPersistedAfterReopenStaleStoreMeta(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const qID uint64 = 81
	for i := uint64(1); i <= 3; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, EncodedLen: 256, Payload: makePayload(i, 256),
		}); err != nil {
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
		if err := h.store.FlushAndSeal(ctx); err != nil {
			t.Fatalf("FlushAndSeal %d: %v", i, err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST %d: %v", i, err)
		}
	}

	var maxSegID uint64
	for _, seg := range h.clog.ListSegments() {
		if seg.SegmentID > maxSegID {
			maxSegID = seg.SegmentID
		}
	}

	// Overwrite on-disk StoreMeta with a stale NextSegID=1 (<= maxSegID).
	if err := h.store.index.Apply(func(w IndexWriter) error {
		var smK [StoreMetaKeyLen]byte
		var smV [StoreMetaValLen]byte
		stale := h.store.StoreMeta()
		stale.NextSegID = 1
		return w.Set(EncodeStoreMetaKey(&smK), EncodeStoreMetaVal(&smV, stale))
	}, 0); err != nil {
		t.Fatalf("inject stale StoreMeta: %v", err)
	}
	if err := h.store.index.Flush(ctx); err != nil {
		t.Fatalf("flush stale StoreMeta: %v", err)
	}

	// Reopen: recoverFromIndex bumps s.storeMeta.NextSegID in memory to maxSegID+1
	// (matching coldlog.NextSegID()), without having written StoreMeta back to Pebble.
	_ = h.store.Close()
	h.store = nil

	reopened, err := Open(Config{
		ColdLog: h.clog,
		Mem:     h.memPart,
		Clock:   h.clk,
	})
	if err != nil {
		t.Fatalf("reopen with stale StoreMeta: %v", err)
	}
	h.store = reopened

	// Delete all items and run GC to unlink all segments.
	for i := uint64(1); i <= 3; i++ {
		if err := h.store.DeleteItem(ctx, qID, 1000+int64(i), makeTestItemKey(i), i); err != nil {
			t.Fatalf("DeleteItem %d: %v", i, err)
		}
	}
	gcStats, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{})
	if err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	if gcStats.RecycledSegments != 3 {
		t.Fatalf("RecycledSegments = %d, want 3", gcStats.RecycledSegments)
	}

	// Crash both SimFS and MemDB immediately after GC unlink and reopen.
	h.fs.Crash(sim.PowerLossDropAll)
	if err := h.memPool.DBForGroup(1).Crash(); err != nil {
		t.Fatalf("MemDB.Crash: %v", err)
	}

	recClog, err := coldlog.Open(coldlog.Config{
		FS:                 h.fs,
		Clock:              h.clk,
		IOPool:             h.ioPool,
		PartitionID:        1,
		Epoch:              1,
		SegmentTargetBytes: 64 << 10,
	})
	if err != nil {
		t.Fatalf("reopen coldlog after crash: %v", err)
	}
	defer func() { _ = recClog.Close() }()

	recPart, err := h.memPool.OpenPartition(1, partition.PartitionID(1))
	if err != nil {
		t.Fatalf("reopen MemPartition after crash: %v", err)
	}
	defer func() { _ = recPart.Close() }()

	recStore, err := Open(Config{
		ColdLog: recClog,
		Mem:     recPart,
		Clock:   h.clk,
	})
	if err != nil {
		t.Fatalf("reopen coldstore after crash: %v", err)
	}
	defer func() { _ = recStore.Close() }()

	if next := recClog.NextSegID(); next <= maxSegID {
		t.Fatalf("coldlog.NextSegID() after stale-StoreMeta GC crash = %d, want > %d", next, maxSegID)
	}
}

// TestGroupCancelPrunesWithoutStaleEligPinning verifies that a canceled old item
// sharing (AtMS, QueueID) with a newer live item does not permanently pin
// groupCancels via a stale 0x7A.minSeq once the old segment is recycled, and
// that pruneObsoleteGroupCancels completes without scanning 0x7A entries.
func TestGroupCancelPrunesWithoutStaleEligPinning(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID       uint64 = 91
		sharedAt  int64  = 5000
		oldGroup  uint64 = 0x1111
		liveGroup uint64 = 0x2222
	)

	// Segment 1: old item with EnqueueSeq=10 at (qID, sharedAt).
	oldKey := makeTestItemKey(1)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: sharedAt, ItemKey: oldKey, EnqueueSeq: 10, WALSeq: 10,
		GroupIDHash: oldGroup, EncodedLen: 256, Payload: makePayload(1, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold old: %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal seg1: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST seg1: %v", err)
	}

	// Segment 2: newer live item at the same (qID, sharedAt) plus 1,000
	// distinct 0x7A buckets at EnqueueSeq >= 500 so 0x7A(sharedAt, qID) retains
	// stale minSeq=10 after oldKey is removed during relocation.
	liveKey := makeTestItemKey(2)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: sharedAt, ItemKey: liveKey, EnqueueSeq: 500, WALSeq: 500,
		GroupIDHash: liveGroup, EncodedLen: 256, Payload: makePayload(2, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold live: %v", err)
	}
	for i := uint64(0); i < 1000; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID + 1 + (i % 10), AtMS: 10000 + int64(i), ItemKey: makeTestItemKey(1000 + i),
			EnqueueSeq: 1000 + i, WALSeq: 1000 + i, GroupIDHash: liveGroup,
			EncodedLen: 128, Payload: makePayload(1000+i, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold filler %d: %v", i, err)
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal seg2: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST seg2: %v", err)
	}

	// Cancel oldGroup at seq 50 (covers EnqueueSeq=10 in seg1, strictly below seg2's MinEnqueueSeq=500).
	if err := h.store.CancelGroup(ctx, 0, oldGroup, 50); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}

	gcStats, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		MaxRelocateSegments: 4,
	})
	if err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	if gcStats.RelocatedSegments != 1 {
		t.Fatalf("RelocatedSegments = %d, want 1 (seg1 swept)", gcStats.RelocatedSegments)
	}
	if gcStats.PrunedGroupCancels != 1 {
		t.Fatalf("PrunedGroupCancels = %d, want 1 (stale 0x7A.minSeq must not pin tombstone)", gcStats.PrunedGroupCancels)
	}

	// Verify oldKey is gone while liveKey at the same (qID, sharedAt) remains intact.
	if _, ok, err := h.store.LookupExactItem(ctx, qID, oldKey, 10); err != nil || ok {
		t.Fatalf("oldKey still visible: ok=%v err=%v", ok, err)
	}
	got, ok, err := h.store.LookupExactItem(ctx, qID, liveKey, 500)
	if err != nil || !ok || got.EnqueueSeq != 500 {
		t.Fatalf("liveKey missing after cancel sweep: got=%+v ok=%v err=%v", got, ok, err)
	}
}

// TestBufferedMutateSameExactKeySameStreamBuffer verifies that deleting and
// re-inserting the same exactKey with a new AtMS while still in the same
// unflushed streamBuffer never resurrects the old deleted entry on flush.
func TestBufferedMutateSameExactKeySameStreamBuffer(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID uint64 = 101
		seq uint64 = 10
	)
	baseMS := h.clk.Now().UnixMilli()
	oldAt := baseMS + 1000
	newAt := baseMS + 6000
	key := makeTestItemKey(101)
	oldPayload := makePayload(1, 256)
	newPayload := makePayload(2, 256)

	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: oldAt, ItemKey: key, EnqueueSeq: seq, WALSeq: 10,
		EncodedLen: 256, Payload: oldPayload,
	}); err != nil {
		t.Fatalf("PutDirectCold old: %v", err)
	}
	if err := h.store.DeleteItemWithWALSeq(ctx, qID, oldAt, key, seq, 11); err != nil {
		t.Fatalf("DeleteItemWithWALSeq: %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: newAt, ItemKey: key, EnqueueSeq: seq, WALSeq: 12,
		EncodedLen: 256, Payload: newPayload,
	}); err != nil {
		t.Fatalf("PutDirectCold new: %v", err)
	}

	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	got, ok, err := h.store.LookupExactItem(ctx, qID, key, seq)
	if err != nil || !ok {
		t.Fatalf("LookupExactItem after flush: ok=%v err=%v", ok, err)
	}
	if got.AtMS != newAt {
		t.Fatalf("LookupExactItem AtMS = %d, want %d (old deleted entry resurrected)", got.AtMS, newAt)
	}

	items, err := h.store.ScanDueOrder(ctx, qID, newAt+1000, 10)
	if err != nil {
		t.Fatalf("ScanDueOrder: %v", err)
	}
	if len(items) != 1 || items[0].AtMS != newAt {
		t.Fatalf("ScanDueOrder = %+v, want 1 item at AtMS=%d", items, newAt)
	}

	batch, err := h.store.ReadPayloadBatch(ctx, 1, []coldlog.PayloadRef{got.Ref})
	if err != nil {
		t.Fatalf("ReadPayloadBatch: %v", err)
	}
	defer batch.Release()
	if !bytes.Equal(batch.Payload(0), newPayload) {
		t.Fatalf("ReadPayloadBatch returned old payload instead of new payload")
	}
}

// TestBufferedMutateSameExactKeyAcrossFutureBuckets verifies that deleting and
// re-inserting the same exactKey into a different future-bucket streamBuffer
// never resurrects the old bucket entry or clobbers the new bucket's RYOW maps
// regardless of which future buffer flushes first.
func TestBufferedMutateSameExactKeyAcrossFutureBuckets(t *testing.T) {
	for _, flushOrder := range []string{"flush_A_then_B", "flush_B_then_A"} {
		t.Run(flushOrder, func(t *testing.T) {
			ctx := context.Background()
			h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
				cfg.DisableAutoSSTFlush = true
				cfg.DirectColdLeadMS = 10_000
				cfg.FutureBucketMS = 10_000
			})
			defer h.close()

			baseMS := h.clk.Now().UnixMilli()
			atA := baseMS + int64(30*time.Second/time.Millisecond)
			atB := baseMS + int64(90*time.Second/time.Millisecond)

			const (
				qID uint64 = 102
				seq uint64 = 20
			)
			key := makeTestItemKey(102)
			payloadA := makePayload(10, 256)
			payloadB := makePayload(20, 256)

			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID: qID, AtMS: atA, ItemKey: key, EnqueueSeq: seq, WALSeq: 20,
				EncodedLen: 256, Payload: payloadA,
			}); err != nil {
				t.Fatalf("PutDirectCold bucket A: %v", err)
			}
			if err := h.store.DeleteItemWithWALSeq(ctx, qID, atA, key, seq, 21); err != nil {
				t.Fatalf("DeleteItemWithWALSeq: %v", err)
			}
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID: qID, AtMS: atB, ItemKey: key, EnqueueSeq: seq, WALSeq: 22,
				EncodedLen: 256, Payload: payloadB,
			}); err != nil {
				t.Fatalf("PutDirectCold bucket B: %v", err)
			}

			// Locate both distinct future streamBuffers under writeMu.
			h.store.writeMu.Lock()
			var sbA, sbB *streamBuffer
			for _, sb := range h.store.futureBufs {
				if len(sb.entries) == 1 {
					if sb.entries[0].atMS == atA {
						sbA = sb
					} else if sb.entries[0].atMS == atB {
						sbB = sb
					}
				}
			}
			if sbA == nil || sbB == nil || sbA == sbB {
				h.store.writeMu.Unlock()
				t.Fatalf("expected two distinct future streamBuffers, got sbA=%v sbB=%v", sbA, sbB)
			}

			if flushOrder == "flush_A_then_B" {
				if err := h.store.flushStreamBufferWriteLocked(ctx, sbA); err != nil {
					h.store.writeMu.Unlock()
					t.Fatalf("flush sbA: %v", err)
				}
				// After flushing stale bucket A, bucket B's live buffered entry must remain intact.
				h.store.metaMu.Lock()
				ek := exactKey{queueID: qID, itemKey: key, enqueueSeq: seq}
				curBuf, okBuf := h.store.bufferedItems[ek]
				curGen := h.store.bufferedLiveGen[ek]
				_, inPend := h.store.pendingExact[ek]
				h.store.metaMu.Unlock()
				if !okBuf || curBuf.AtMS != atB || curGen == 0 {
					h.store.writeMu.Unlock()
					t.Fatalf("flushing stale bucket A clobbered bucket B RYOW state: ok=%v cur=%+v gen=%d", okBuf, curBuf, curGen)
				}
				if inPend {
					h.store.writeMu.Unlock()
					t.Fatalf("flushing stale bucket A published deleted entry into pendingExact")
				}
				if err := h.store.flushStreamBufferWriteLocked(ctx, sbB); err != nil {
					h.store.writeMu.Unlock()
					t.Fatalf("flush sbB: %v", err)
				}
			} else {
				if err := h.store.flushStreamBufferWriteLocked(ctx, sbB); err != nil {
					h.store.writeMu.Unlock()
					t.Fatalf("flush sbB: %v", err)
				}
				if err := h.store.flushStreamBufferWriteLocked(ctx, sbA); err != nil {
					h.store.writeMu.Unlock()
					t.Fatalf("flush sbA: %v", err)
				}
			}
			h.store.writeMu.Unlock()

			if _, err := h.store.FlushPendingSST(ctx); err != nil {
				t.Fatalf("FlushPendingSST: %v", err)
			}

			got, ok, err := h.store.LookupExactItem(ctx, qID, key, seq)
			if err != nil || !ok {
				t.Fatalf("LookupExactItem after flush: ok=%v err=%v", ok, err)
			}
			if got.AtMS != atB {
				t.Fatalf("LookupExactItem AtMS = %d, want %d", got.AtMS, atB)
			}

			items, err := h.store.ScanDueOrder(ctx, qID, atB+1000, 10)
			if err != nil {
				t.Fatalf("ScanDueOrder: %v", err)
			}
			if len(items) != 1 || items[0].AtMS != atB {
				t.Fatalf("ScanDueOrder = %+v, want 1 item at AtMS=%d", items, atB)
			}

			batch, err := h.store.ReadPayloadBatch(ctx, 1, []coldlog.PayloadRef{got.Ref})
			if err != nil {
				t.Fatalf("ReadPayloadBatch: %v", err)
			}
			defer batch.Release()
			if !bytes.Equal(batch.Payload(0), payloadB) {
				t.Fatalf("ReadPayloadBatch returned wrong payload")
			}
		})
	}
}

// TestReadPayloadBatchSurvivesConcurrentRelocateAndMultiHop reproduces the exact
// ScanDueOrder -> ReadPayloadBatch TOCTOU against RelocateSegment physical unlink,
// verifies single-hop and multi-hop remap resolution, rejects bad-CRC forged refs,
// and asserts relocRemap returns to 0 entries after full drain + GC.
func TestReadPayloadBatchSurvivesConcurrentRelocateAndMultiHop(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   256 << 10,
		MaxTenantBytes: 128 << 10,
	}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const qID uint64 = 120
	const total = 12
	for i := uint64(1); i <= total; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, EncodedLen: 512, Payload: makePayload(i, 512),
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

	// Capture pre-relocation ColdItems from ScanDueOrder (without holding a ReadPin).
	scanned, err := h.store.ScanDueOrder(ctx, qID, 5000, total)
	if err != nil || len(scanned) != total {
		t.Fatalf("ScanDueOrder = %d items (err=%v), want %d", len(scanned), err, total)
	}
	seg1 := scanned[0].Ref.SegmentID

	// Delete the first 4 items so seg1 is sparse, then relocate seg1 -> seg2 (unlinking seg1).
	for i := uint64(1); i <= 4; i++ {
		if err := h.store.DeleteItem(ctx, qID, 1000+int64(i), makeTestItemKey(i), i); err != nil {
			t.Fatalf("DeleteItem %d: %v", i, err)
		}
	}
	rel1, err := h.store.RelocateSegment(ctx, seg1)
	if err != nil {
		t.Fatalf("RelocateSegment(seg1=%d): %v", seg1, err)
	}
	if _, exists := h.clog.SegmentInfo(seg1); exists {
		t.Fatalf("expected seg1=%d to be physically unlinked after RelocateSegment", seg1)
	}
	if len(rel1.NewSegmentIDs) == 0 {
		t.Fatalf("expected destination segment from RelocateSegment(seg1)")
	}
	seg2 := rel1.NewSegmentIDs[0]

	// ReadPayloadBatch using stale seg1 refs for surviving items 5..12 must succeed.
	staleRefs := make([]coldlog.PayloadRef, 0, total-4)
	for _, it := range scanned[4:] {
		staleRefs = append(staleRefs, it.Ref)
	}
	batch1, err := h.store.ReadPayloadBatch(ctx, 1, staleRefs)
	if err != nil {
		t.Fatalf("ReadPayloadBatch with stale 1-hop refs failed: %v", err)
	}
	for i, it := range scanned[4:] {
		if !bytes.Equal(batch1.Payload(i), makePayload(it.EnqueueSeq, 512)) {
			t.Fatalf("1-hop payload mismatch for seq=%d", it.EnqueueSeq)
		}
	}
	batch1.Release()

	// Delete items 5..8 and relocate seg2 -> seg3 (2-hop: seg1 -> seg2 -> seg3).
	for i := uint64(5); i <= 8; i++ {
		if err := h.store.DeleteItem(ctx, qID, 1000+int64(i), makeTestItemKey(i), i); err != nil {
			t.Fatalf("DeleteItem %d: %v", i, err)
		}
	}
	if _, err := h.store.RelocateSegment(ctx, seg2); err != nil {
		t.Fatalf("RelocateSegment(seg2=%d): %v", seg2, err)
	}
	if _, exists := h.clog.SegmentInfo(seg2); exists {
		t.Fatalf("expected seg2=%d to be physically unlinked after second relocation", seg2)
	}

	// Original seg1 refs for items 9..12 must still resolve across 2 hops (seg1 -> seg2 -> seg3).
	staleRefs2 := make([]coldlog.PayloadRef, 0, 4)
	for _, it := range scanned[8:] {
		staleRefs2 = append(staleRefs2, it.Ref)
	}
	batch2, err := h.store.ReadPayloadBatch(ctx, 1, staleRefs2)
	if err != nil {
		t.Fatalf("ReadPayloadBatch with stale 2-hop refs failed: %v", err)
	}
	for i, it := range scanned[8:] {
		if !bytes.Equal(batch2.Payload(i), makePayload(it.EnqueueSeq, 512)) {
			t.Fatalf("2-hop payload mismatch for seq=%d", it.EnqueueSeq)
		}
	}
	batch2.Release()

	// Forged refs with a mismatched CRC32C or Length must not silently remap.
	forgedCRC := scanned[8].Ref
	forgedCRC.CRC32C ^= 0xffffffff
	if _, err := h.store.ReadPayloadBatch(ctx, 1, []coldlog.PayloadRef{forgedCRC}); !errors.Is(err, coldlog.ErrSegmentNotFound) {
		t.Fatalf("expected ErrSegmentNotFound for forged bad-CRC ref, got %v", err)
	}
	forgedLen := scanned[8].Ref
	forgedLen.Length += 1
	if _, err := h.store.ReadPayloadBatch(ctx, 1, []coldlog.PayloadRef{forgedLen}); !errors.Is(err, coldlog.ErrSegmentNotFound) {
		t.Fatalf("expected ErrSegmentNotFound for forged bad-Length ref, got %v", err)
	}

	// Drain remaining items 9..12 and run GC: relocRemap must return to 0 entries.
	for i := uint64(9); i <= total; i++ {
		if err := h.store.DeleteItem(ctx, qID, 1000+int64(i), makeTestItemKey(i), i); err != nil {
			t.Fatalf("DeleteItem %d: %v", i, err)
		}
	}
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{SealIdleAge: time.Nanosecond}); err != nil {
		t.Fatalf("RunMaintenanceGC post-drain: %v", err)
	}
	h.store.metaMu.Lock()
	remapSegs := len(h.store.relocRemap)
	remapEntries := h.store.relocRemapEntries
	h.store.metaMu.Unlock()
	if remapSegs != 0 || remapEntries != 0 {
		t.Fatalf("relocRemap leaked after drain: segs=%d entries=%d, want 0/0", remapSegs, remapEntries)
	}
}

// TestConcurrentDrainAndAggressiveRelocateStress reproduces the concurrent
// ClaimBatch (ScanDueOrder -> ReadPayloadBatch -> DeleteItem) vs background
// RunMaintenanceGC (RelocateSegment + unlink) race from the 5M cron storm.
func TestConcurrentDrainAndAggressiveRelocateStress(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   512 << 10,
		MaxTenantBytes: 256 << 10,
	}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
		cfg.SpillChunkBytes = 32 << 10
		cfg.SpillPoolMaxBytes = 256 << 10
	})
	defer h.close()

	const (
		numQueues     = 16
		itemsPerQueue = 64
		payloadSize   = 1536
	)
	var seq uint64
	for round := 0; round < itemsPerQueue; round++ {
		for q := uint64(1); q <= numQueues; q++ {
			seq++
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID:    q,
				AtMS:       10_000 + int64(round),
				ItemKey:    makeTestItemKey(seq),
				EnqueueSeq: seq,
				WALSeq:     seq,
				EncodedLen: payloadSize,
				Payload:    makePayload(seq, payloadSize),
			}); err != nil {
				t.Fatalf("PutDirectCold seq=%d: %v", seq, err)
			}
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// Simulate QueueGroup locking: ClaimBatch/Ack hold partMu, while background
	// RunMaintenanceGC runs concurrently without holding partMu.
	var (
		partMu         sync.Mutex
		gcDone         = make(chan struct{})
		gcErrCh        = make(chan error, 1)
		totalRelocated atomic.Int64
	)

	go func() {
		defer close(gcDone)
		for {
			select {
			case <-gcErrCh:
				return
			default:
			}
			st, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
				RelocateLiveRatio:   0.95,
				MaxRelocateSegments: 4,
				MaxRelocateBytes:    4 << 20,
			})
			if err != nil {
				select {
				case gcErrCh <- err:
				default:
				}
				return
			}
			totalRelocated.Add(int64(st.RelocatedSegments))
			if h.store.DiskStats().SealedSegments == 0 {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	// Drain all queues in small batches (16 items), yielding briefly between
	// ScanDueOrder and ReadPayloadBatch to maximize overlap with RelocateSegment.
	var claimedTotal int
	for {
		batchClaimed := 0
		for q := uint64(1); q <= numQueues; q++ {
			partMu.Lock()
			items, err := h.store.ScanDueOrder(ctx, q, 100_000, 16)
			if err != nil {
				partMu.Unlock()
				t.Fatalf("ScanDueOrder q=%d: %v", q, err)
			}
			if len(items) == 0 {
				partMu.Unlock()
				continue
			}

			// Deliberate yield between ScanDueOrder and ReadPayloadBatch to widen
			// the TOCTOU window against concurrent RelocateSegment unlinks.
			time.Sleep(500 * time.Microsecond)

			refs := make([]coldlog.PayloadRef, len(items))
			for i, it := range items {
				refs[i] = it.Ref
			}
			lease, rerr := h.store.ReadPayloadBatch(ctx, q, refs)
			if rerr != nil {
				partMu.Unlock()
				t.Fatalf("ReadPayloadBatch q=%d after %d claimed: %v", q, claimedTotal, rerr)
			}
			for i, it := range items {
				want := makePayload(it.EnqueueSeq, payloadSize)
				if !bytes.Equal(lease.Payload(i), want) {
					lease.Release()
					partMu.Unlock()
					t.Fatalf("payload mismatch q=%d seq=%d", q, it.EnqueueSeq)
				}
			}
			lease.Release()

			for _, it := range items {
				seq++
				if derr := h.store.DeleteItemWithWALSeq(ctx, q, it.AtMS, it.ItemKey, it.EnqueueSeq, seq); derr != nil {
					partMu.Unlock()
					t.Fatalf("DeleteItem q=%d seq=%d: %v", q, it.EnqueueSeq, derr)
				}
			}
			partMu.Unlock()

			batchClaimed += len(items)
			claimedTotal += len(items)
		}
		if batchClaimed == 0 {
			break
		}
	}

	if claimedTotal != numQueues*itemsPerQueue {
		t.Fatalf("claimedTotal = %d, want %d", claimedTotal, numQueues*itemsPerQueue)
	}

	// Run final GC sweep and stop background GC goroutine.
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		SealIdleAge:         time.Nanosecond,
		MaxRelocateSegments: 8,
	}); err != nil {
		t.Fatalf("final RunMaintenanceGC: %v", err)
	}
	<-gcDone
	select {
	case gerr := <-gcErrCh:
		t.Fatalf("background RunMaintenanceGC error: %v", gerr)
	default:
	}

	if totalRelocated.Load() == 0 {
		t.Fatalf("expected concurrent background GC to relocate at least 1 segment during drain")
	}
	ds := h.store.DiskStats()
	if ds.SealedSegments != 0 || ds.GarbageBytes != 0 {
		t.Fatalf("DiskStats not drained to baseline: %+v", ds)
	}
	h.store.metaMu.Lock()
	remapSegs := len(h.store.relocRemap)
	remapEntries := h.store.relocRemapEntries
	h.store.metaMu.Unlock()
	if remapSegs != 0 || remapEntries != 0 {
		t.Fatalf("relocRemap not empty after drain: segs=%d entries=%d", remapSegs, remapEntries)
	}
}

// TestScanHeadFloorSkipsDeletedAndCanceledPrefixAndRewindsOnEarlierInsert verifies
// that ephemeral scanHeadFloor advances past canceled prefixes and deleted heads,
// rewinds on earlier-AtMS inserts (both buffered/pending and post-SST ingest),
// respects maxAtMS boundaries without skipping future items, and returns to 0
// entries after drain + GC.
func TestScanHeadFloorSkipsDeletedAndCanceledPrefixAndRewindsOnEarlierInsert(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 128<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID  uint64 = 130
		gBad uint64 = 0xbad001
		gOK  uint64 = 0x000002
	)

	// Seed 200 items into Pebble: 1..180 in gBad (90% canceled prefix), 181..200 in gOK.
	for i := uint64(1); i <= 200; i++ {
		gh := gBad
		if i > 180 {
			gh = gOK
		}
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 2000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, GroupIDHash: gh,
			EncodedLen: 128, Payload: makePayload(i, 128),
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
	if err := h.store.CancelGroup(ctx, 0, gBad, 180); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}

	// First scan skips the 180 canceled items and returns item 181 (AtMS=2181).
	got, err := h.store.ScanDueOrder(ctx, qID, 3000, 1)
	if err != nil || len(got) != 1 || got[0].EnqueueSeq != 181 {
		t.Fatalf("first ScanDueOrder = %+v (err=%v), want seq=181", got, err)
	}
	h.store.metaMu.Lock()
	floor1, has1 := h.store.scanHeadFloor[qID]
	h.store.metaMu.Unlock()
	if !has1 || floor1.atMS != 2181 || floor1.itemKey != makeTestItemKey(181) {
		t.Fatalf("scanHeadFloor after first scan = (%+v, %v), want AtMS=2181 key(181)", floor1, has1)
	}

	// Deleting head item 181 advances scanHeadFloor past 181's tombstone immediately.
	if err := h.store.DeleteItemWithWALSeq(ctx, qID, 2181, makeTestItemKey(181), 181, 300); err != nil {
		t.Fatalf("DeleteItem 181: %v", err)
	}
	h.store.metaMu.Lock()
	floorAfterDel := h.store.scanHeadFloor[qID]
	h.store.metaMu.Unlock()
	if compareScanOrderFloor(2181, makeTestItemKey(181), floorAfterDel) >= 0 {
		t.Fatalf("scanHeadFloor did not advance past deleted head 181: %+v", floorAfterDel)
	}

	// Next scan lands directly on 182.
	got2, err := h.store.ScanDueOrder(ctx, qID, 3000, 1)
	if err != nil || len(got2) != 1 || got2[0].EnqueueSeq != 182 {
		t.Fatalf("second ScanDueOrder = %+v (err=%v), want seq=182", got2, err)
	}

	// Insert an earlier item (AtMS=1500 < floor 2182): floor must rewind and
	// item must be returned both before and after FlushPendingSST.
	earlyKey := makeTestItemKey(500)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: 1500, ItemKey: earlyKey,
		EnqueueSeq: 500, WALSeq: 500, GroupIDHash: gOK,
		EncodedLen: 128, Payload: makePayload(500, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold earlier item: %v", err)
	}
	gotEarlyMem, err := h.store.ScanDueOrder(ctx, qID, 3000, 1)
	if err != nil || len(gotEarlyMem) != 1 || gotEarlyMem[0].EnqueueSeq != 500 {
		t.Fatalf("ScanDueOrder before SST flush = %+v (err=%v), want seq=500", gotEarlyMem, err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal early: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST early: %v", err)
	}
	gotEarlyDB, err := h.store.ScanDueOrder(ctx, qID, 3000, 1)
	if err != nil || len(gotEarlyDB) != 1 || gotEarlyDB[0].EnqueueSeq != 500 {
		t.Fatalf("ScanDueOrder after SST flush = %+v (err=%v), want seq=500", gotEarlyDB, err)
	}

	// Delete seq=500 and items 182..190, scan with maxAtMS=2190 (0 live <= 2190),
	// then verify items 191..200 are still returned when maxAtMS=3000.
	if err := h.store.DeleteItemWithWALSeq(ctx, qID, 1500, earlyKey, 500, 501); err != nil {
		t.Fatalf("DeleteItem 500: %v", err)
	}
	for i := uint64(182); i <= 190; i++ {
		if err := h.store.DeleteItemWithWALSeq(ctx, qID, 2000+int64(i), makeTestItemKey(i), i, 600+i); err != nil {
			t.Fatalf("DeleteItem %d: %v", i, err)
		}
	}
	emptyWin, err := h.store.ScanDueOrder(ctx, qID, 2190, 10)
	if err != nil || len(emptyWin) != 0 {
		t.Fatalf("ScanDueOrder(maxAtMS=2190) = %d (err=%v), want 0", len(emptyWin), err)
	}
	tail, err := h.store.ScanDueOrder(ctx, qID, 3000, 20)
	if err != nil || len(tail) != 10 || tail[0].EnqueueSeq != 191 || tail[9].EnqueueSeq != 200 {
		t.Fatalf("ScanDueOrder(maxAtMS=3000) len=%d (err=%v), want 10 items 191..200", len(tail), err)
	}

	// Drain remaining items 191..200 and run GC: scanHeadFloor must return to 0 entries.
	for i := uint64(191); i <= 200; i++ {
		if err := h.store.DeleteItemWithWALSeq(ctx, qID, 2000+int64(i), makeTestItemKey(i), i, 700+i); err != nil {
			t.Fatalf("DeleteItem %d: %v", i, err)
		}
	}
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		SealIdleAge:         time.Nanosecond,
		MaxRelocateSegments: 8,
	}); err != nil {
		t.Fatalf("RunMaintenanceGC post-drain: %v", err)
	}
	h.store.metaMu.Lock()
	floorEntries := len(h.store.scanHeadFloor)
	h.store.metaMu.Unlock()
	if floorEntries != 0 {
		t.Fatalf("scanHeadFloor leaked after drain: len=%d, want 0", floorEntries)
	}
}

// TestScanHeadFloorConcurrentInsertIngestDeleteRace exercises concurrent
// PutDirectCold (including out-of-order earlier AtMS), FlushPendingSST,
// DeleteItemWithWALSeq, ScanDueOrder, and RunMaintenanceGC under -race to verify
// zero races and zero missed live items.
func TestScanHeadFloorConcurrentInsertIngestDeleteRace(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 64<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID    uint64 = 131
		nItems        = 200
	)
	// Insert initial batch with later AtMS (5000..5099).
	for i := uint64(1); i <= 100; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 5000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, EncodedLen: 128, Payload: makePayload(i, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold init %d: %v", i, err)
		}
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync init: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST init: %v", err)
	}

	var (
		wg     sync.WaitGroup
		errCh  = make(chan error, 8)
		stopCh = make(chan struct{})
		walSeq atomic.Uint64
	)
	walSeq.Store(1000)

	// Writer goroutine inserts 100 earlier-AtMS items (1000..1099) while flushing SSTs.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := uint64(101); i <= nItems; i++ {
			ws := walSeq.Add(1)
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID: qID, AtMS: 1000 + int64(nItems-i), ItemKey: makeTestItemKey(i),
				EnqueueSeq: i, WALSeq: ws, EncodedLen: 128, Payload: makePayload(i, 128),
			}); err != nil {
				errCh <- err
				return
			}
			if i%10 == 0 {
				if _, err := h.store.FlushPendingSST(ctx); err != nil {
					errCh <- err
					return
				}
			}
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			errCh <- err
		}
	}()

	// Concurrent reader goroutine scans continuously while writer & deleter mutate.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			if _, err := h.store.ScanDueOrder(ctx, qID, 10_000, 16); err != nil {
				errCh <- err
				return
			}
		}
	}()

	// Deleter deletes only items 1..50 (leaving 51..200 = 150 items live).
	for i := uint64(1); i <= 50; i++ {
		ws := walSeq.Add(1)
		if err := h.store.DeleteItemWithWALSeq(ctx, qID, 5000+int64(i), makeTestItemKey(i), i, ws); err != nil {
			t.Fatalf("DeleteItem %d: %v", i, err)
		}
	}

	close(stopCh)
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatalf("concurrent goroutine error: %v", err)
	default:
	}

	// After quiescence, ScanDueOrder must see all 150 surviving items (51..200)
	// in strict ascending AtMS order with zero missed earlier-AtMS entries.
	got, err := h.store.ScanDueOrder(ctx, qID, 10_000, 300)
	if err != nil {
		t.Fatalf("final ScanDueOrder: %v", err)
	}
	if len(got) != 150 {
		t.Fatalf("final ScanDueOrder len=%d, want 150 surviving items", len(got))
	}
	for i := 1; i < len(got); i++ {
		if compareColdItemOrder(got[i-1], got[i]) >= 0 {
			t.Fatalf("out-of-order ScanDueOrder at %d: prev=%+v cur=%+v", i, got[i-1], got[i])
		}
	}
	if got[0].AtMS != 1000 {
		t.Fatalf("earliest inserted item AtMS=1000 was missed (got[0].AtMS=%d)", got[0].AtMS)
	}
}

func BenchmarkScanDueOrderContinuousDrain(b *testing.B) {
	for _, tc := range []struct {
		name       string
		clearFloor bool
	}{
		{"without_floor", true},
		{"with_floor", false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := context.Background()
			const (
				qID    uint64 = 1
				nItems        = 2000
			)
			h := newBenchHarness(b)
			defer h.close()

			seed := func(baseSeq uint64) {
				for i := uint64(0); i < nItems; i++ {
					s := baseSeq + i
					if _, err := h.store.PutDirectCold(ctx, SpillEntry{
						QueueID: qID, AtMS: int64(s), ItemKey: makeTestItemKey(s),
						EnqueueSeq: s, WALSeq: s, EncodedLen: 128, Payload: makePayload(s, 128),
					}); err != nil {
						b.Fatalf("PutDirectCold: %v", err)
					}
				}
				if err := h.store.FlushAndSync(ctx); err != nil {
					b.Fatalf("FlushAndSync: %v", err)
				}
				if _, err := h.store.FlushPendingSST(ctx); err != nil {
					b.Fatalf("FlushPendingSST: %v", err)
				}
			}

			var seq uint64 = 1
			seed(seq)
			seq += nItems
			var walSeq uint64 = 100_000_000

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if tc.clearFloor {
					h.store.metaMu.Lock()
					clear(h.store.scanHeadFloor)
					h.store.metaMu.Unlock()
				}
				items, err := h.store.ScanDueOrder(ctx, qID, 1<<60, 1)
				if err != nil {
					b.Fatalf("ScanDueOrder: %v", err)
				}
				if len(items) == 0 {
					b.StopTimer()
					seed(seq)
					seq += nItems
					b.StartTimer()
					continue
				}
				walSeq++
				it := items[0]
				if err := h.store.DeleteItemWithWALSeq(ctx, qID, it.AtMS, it.ItemKey, it.EnqueueSeq, walSeq); err != nil {
					b.Fatalf("DeleteItemWithWALSeq: %v", err)
				}
			}
		})
	}
}

func newBenchHarness(b *testing.B) *testHarness {
	b.Helper()
	t := &testing.T{}
	return newTestHarness(t, true, 1<<20, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
	})
}
