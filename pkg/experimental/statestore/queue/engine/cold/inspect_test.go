package coldqueue

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadItemAtAllStorageStates(t *testing.T) {
	t.Run("UnflushedTier1RAMStaging", func(t *testing.T) {
		s, _, clk := openTestStore(t, 101, nil)
		ctx := context.Background()
		now := clk.NowMS()

		var normalItems []ColdItem
		for i := 0; i < 8; i++ {
			normalItems = append(normalItems, makeTestItem(uint64(i+1), PointerHashFromUint64(10), now+int64(i*10), now, uint64(i+1), 200))
		}
		hints, err := s.AppendFIFO(1, PointerHashFromUint64(10), LaneNormal, false, normalItems)
		if err != nil {
			t.Fatalf("AppendFIFO normal: %v", err)
		}
		for i, h := range hints {
			if h.Valid {
				t.Fatalf("item %d expected RAM-staged invalid hint, got %+v", i, h)
			}
		}

		var prioItems []ColdItem
		for i := 0; i < 5; i++ {
			prioItems = append(prioItems, makeTestItem(uint64(100+i), PointerHashFromUint64(10), now+int64((5-i)*10), now, uint64(100+i), 200))
		}
		prioHints, err := s.AppendFIFO(1, PointerHashFromUint64(10), LanePriority, false, prioItems)
		if err != nil {
			t.Fatalf("AppendFIFO priority: %v", err)
		}

		// Lookup every RAM-staged item across both lanes via fallback (exact LSN and LSN=0).
		for i, want := range normalItems {
			got, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(10), want.ItemIDHash, want.EnqueueLSN, 0, 0, hints[i])
			if err != nil || !ok {
				t.Fatalf("ReadItemAt normal[%d]: ok=%v err=%v", i, ok, err)
			}
			assertItemsEqual(t, got, want)

			gotZeroLSN, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(10), want.ItemIDHash, 0, 0, 0, ColdLocHint{})
			if err != nil || !ok {
				t.Fatalf("ReadItemAt normal[%d] lsn=0: ok=%v err=%v", i, ok, err)
			}
			assertItemsEqual(t, gotZeroLSN, want)
		}
		for i, want := range prioItems {
			got, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(10), want.ItemIDHash, want.EnqueueLSN, 0, 0, prioHints[i])
			if err != nil || !ok {
				t.Fatalf("ReadItemAt prio[%d]: ok=%v err=%v", i, ok, err)
			}
			assertItemsEqual(t, got, want)
		}

		// Wrong LSN or unknown hash returns found=false.
		if _, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(10), normalItems[0].ItemIDHash, 999999, 0, 0, ColdLocHint{}); err != nil || ok {
			t.Fatalf("wrong LSN: got ok=%v err=%v, want false, nil", ok, err)
		}
		if _, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(10), ItemKeyFromUint64(0xdeadbeef), 0, 0, 0, ColdLocHint{}); err != nil || ok {
			t.Fatalf("unknown hash: got ok=%v err=%v, want false, nil", ok, err)
		}

		// Partially pop 3 normal items; consumed items must return found=false while remaining stay readable.
		var popped []ColdItem
		if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(10), LaneNormal, 3, 0, nil, &popped); err != nil {
			t.Fatalf("PopFIFO: %v", err)
		}
		for i := 0; i < 3; i++ {
			if _, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(10), normalItems[i].ItemIDHash, normalItems[i].EnqueueLSN, 0, 0, ColdLocHint{}); err != nil || ok {
				t.Fatalf("consumed item %d: got ok=%v err=%v, want false, nil", i, ok, err)
			}
		}
		for i := 3; i < len(normalItems); i++ {
			got, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(10), normalItems[i].ItemIDHash, normalItems[i].EnqueueLSN, 0, 0, ColdLocHint{})
			if err != nil || !ok {
				t.Fatalf("remaining item %d: ok=%v err=%v", i, ok, err)
			}
			assertItemsEqual(t, got, normalItems[i])
		}
	})

	t.Run("Sealed0x11SharedSlabOnDisk", func(t *testing.T) {
		s, _, clk := openTestStore(t, 102, func(o *Options) {
			o.PromoteThresholdBytes = 64 << 20 // stay in Tier-1 0x11
		})
		ctx := context.Background()
		now := clk.NowMS()

		// Fill 62 distinct pointers with 1 flushed slot each to seal a 0x11 block on disk.
		type tracked struct {
			ptr  PointerHash
			item ColdItem
			hint ColdLocHint
		}
		var all []tracked
		lsn := uint64(1)
		for p := 0; p < SharedSlotsPerBlock; p++ {
			ptr := PointerHashFromUint64(uint64(1000 + p))
			// Use a 40 KiB item + 30 KiB item so the first flushes to a 0x11 slot during AppendFIFO
			// (getting a valid 0x11 hint) and the second stays in RAM staging until FlushUpTo.
			it1 := makeTestItem(lsn, ptr, now+int64(lsn), now, lsn, 40*1024)
			lsn++
			it2 := makeTestItem(lsn, ptr, now+int64(lsn), now, lsn, 30*1024)
			lsn++
			hints, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{it1, it2})
			if err != nil {
				t.Fatalf("AppendFIFO ptr %d: %v", ptr, err)
			}
			if !hints[0].Valid || hints[0].BlockType != BlockTypeFIFOSharedSlab {
				t.Fatalf("expected valid 0x11 hint for flushed slot, got %+v", hints[0])
			}
			if hints[1].Valid {
				t.Fatalf("expected RAM-staged invalid hint for second item, got %+v", hints[1])
			}
			all = append(all, tracked{ptr: ptr, item: it1, hint: hints[0]})
			if p == 0 {
				// Also track the initially RAM-staged item that will flush to disk on FlushUpTo.
				all = append(all, tracked{ptr: ptr, item: it2, hint: hints[1]})
			}
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}

		// Confirm the first 0x11 block is actually BlockStateSealed.
		s.mu.Lock()
		firstMeta := s.blocks[all[0].hint.BlockID]
		firstState := BlockStateFree
		if firstMeta != nil {
			firstState = firstMeta.State
		}
		s.mu.Unlock()
		if firstState != BlockStateSealed {
			t.Fatalf("expected first 0x11 block sealed, got state=%d", firstState)
		}

		for idx, tr := range all {
			got, ok, err := s.ReadItemAt(ctx, 1, tr.ptr, tr.item.ItemIDHash, tr.item.EnqueueLSN, 0, 0, tr.hint)
			if err != nil || !ok {
				t.Fatalf("ReadItemAt[%d] hint=%+v: ok=%v err=%v", idx, tr.hint, ok, err)
			}
			assertItemsEqual(t, got, tr.item)
		}

		// Verify ReadItemAt does not leave ReadPins dangling.
		s.mu.Lock()
		pins := s.blocks[all[0].hint.BlockID].ReadPins
		s.mu.Unlock()
		if pins != 0 {
			t.Fatalf("ReadPins=%d after ReadItemAt, want 0", pins)
		}
	})

	t.Run("UnflushedAndPartiallyFlushed0x10DedicatedRAMBuffer", func(t *testing.T) {
		s, _, clk := openTestStore(t, 103, func(o *Options) {
			o.PromoteThresholdBytes = 16 << 10
		})
		ctx := context.Background()
		now := clk.NowMS()
		var ptr = PointerHashFromUint64(200)

		// Push initial Tier-1 batch to exceed PromoteThresholdBytes, then open a 0x10 dedicated RAM buffer.
		seed := makeTestItem(1, ptr, now+1, now, 1, 20*1024)
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{seed}); err != nil {
			t.Fatalf("seed AppendFIFO: %v", err)
		}

		// batch 1: unflushed 0x10 dedicated RAM buffer (multi-page + partial open page).
		var firstBatch []ColdItem
		for i := 0; i < 6; i++ {
			firstBatch = append(firstBatch, makeTestItem(uint64(10+i), ptr, now+int64(10+i), now, uint64(10+i), 3000))
		}
		hints1, err := s.AppendFIFO(1, ptr, LaneNormal, false, firstBatch)
		if err != nil {
			t.Fatalf("firstBatch AppendFIFO: %v", err)
		}
		for i, h := range hints1 {
			if !h.Valid || h.BlockType != BlockTypeFIFODedicated {
				t.Fatalf("firstBatch[%d] expected 0x10 hint, got %+v", i, h)
			}
		}

		// Verify dedicated buffer is open & completely unflushed in RAM.
		s.mu.Lock()
		st := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]
		if st == nil || st.dedicated == nil || st.dedicated.flushedPages != 0 {
			s.mu.Unlock()
			t.Fatalf("expected open unflushed dedicatedBuf")
		}
		s.mu.Unlock()

		for i, want := range firstBatch {
			got, ok, err := s.ReadItemAt(ctx, 1, ptr, want.ItemIDHash, want.EnqueueLSN, 0, 0, hints1[i])
			if err != nil || !ok {
				t.Fatalf("unflushed 0x10 ReadItemAt[%d]: ok=%v err=%v", i, ok, err)
			}
			assertItemsEqual(t, got, want)
		}

		// Partially flush batch 1 (incremental 4 KiB pages, NOT sealed).
		if err := s.FlushUpTo(ctx, 1, 100); err != nil {
			t.Fatalf("FlushUpTo firstBatch: %v", err)
		}
		s.mu.Lock()
		st = s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]
		if st == nil || st.dedicated == nil || st.dedicated.flushedPages == 0 || st.dedicated.curPageOff != 0 {
			s.mu.Unlock()
			t.Fatalf("expected partially flushed open dedicatedBuf with curPageOff==0")
		}
		s.mu.Unlock()

		// Read batch 1 immediately after partial flush (curPageOff == 0).
		for i, want := range firstBatch {
			got, ok, err := s.ReadItemAt(ctx, 1, ptr, want.ItemIDHash, want.EnqueueLSN, 0, 0, hints1[i])
			if err != nil || !ok {
				t.Fatalf("post-partial-flush 0x10 ReadItemAt[%d]: ok=%v err=%v", i, ok, err)
			}
			assertItemsEqual(t, got, want)
		}

		// batch 2: append more unflushed items onto the SAME partially flushed 0x10 dedicated RAM buffer.
		var secondBatch []ColdItem
		for i := 0; i < 5; i++ {
			secondBatch = append(secondBatch, makeTestItem(uint64(20+i), ptr, now+int64(20+i), now, uint64(20+i), 2500))
		}
		hints2, err := s.AppendFIFO(1, ptr, LaneNormal, false, secondBatch)
		if err != nil {
			t.Fatalf("secondBatch AppendFIFO: %v", err)
		}
		if hints2[0].BlockID != hints1[0].BlockID {
			t.Fatalf("expected secondBatch in same 0x10 block %d, got %d", hints1[0].BlockID, hints2[0].BlockID)
		}

		// Verify BOTH flushed-page items (batch 1) and unflushed-page items (batch 2) read cleanly.
		for i, want := range firstBatch {
			got, ok, err := s.ReadItemAt(ctx, 1, ptr, want.ItemIDHash, want.EnqueueLSN, 0, 0, hints1[i])
			if err != nil || !ok {
				t.Fatalf("partially-flushed firstBatch[%d]: ok=%v err=%v", i, ok, err)
			}
			assertItemsEqual(t, got, want)
		}
		for i, want := range secondBatch {
			got, ok, err := s.ReadItemAt(ctx, 1, ptr, want.ItemIDHash, want.EnqueueLSN, 0, 0, hints2[i])
			if err != nil || !ok {
				t.Fatalf("partially-flushed secondBatch[%d]: ok=%v err=%v", i, ok, err)
			}
			assertItemsEqual(t, got, want)
		}
	})

	t.Run("Sealed0x10DedicatedBlockOnDisk", func(t *testing.T) {
		s, _, clk := openTestStore(t, 104, func(o *Options) {
			o.PromoteThresholdBytes = 16 << 10
			o.MaxDedicatedBuffers = 1
		})
		ctx := context.Background()
		now := clk.NowMS()
		var ptr = PointerHashFromUint64(300)

		// Append out-of-order LanePriority items > SharedSlotPayloadCap so a 0x10 block opens immediately.
		items := []ColdItem{
			makeTestItem(1, ptr, now+500, now, 1, 70*1024),
			makeTestItem(2, ptr, now+100, now, 2, 70*1024),
			makeTestItem(3, ptr, now+300, now, 3, 70*1024),
		}
		hints, err := s.AppendFIFO(1, ptr, LanePriority, false, items)
		if err != nil {
			t.Fatalf("AppendFIFO priority 0x10: %v", err)
		}
		for i, h := range hints {
			if !h.Valid || h.BlockType != BlockTypeFIFODedicated {
				t.Fatalf("item %d expected 0x10 hint, got %+v", i, h)
			}
		}

		// Force LRU eviction (seal to disk) by opening a dedicated block for another pointer.
		other := makeTestItem(99, PointerHashFromUint64(301), now+10, now, 99, 70*1024)
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(301), LaneNormal, false, []ColdItem{other}); err != nil {
			t.Fatalf("AppendFIFO evictor: %v", err)
		}

		s.mu.Lock()
		meta := s.blocks[hints[0].BlockID]
		if meta == nil || meta.State != BlockStateSealed {
			s.mu.Unlock()
			t.Fatalf("expected sealed 0x10 block on disk, meta=%+v", meta)
		}
		s.mu.Unlock()

		// Even though sealing sorted LanePriority items in-place (changing page positions),
		// ReadItemAt must find every item via its original ColdLocHint.
		for i, want := range items {
			got, ok, err := s.ReadItemAt(ctx, 1, ptr, want.ItemIDHash, want.EnqueueLSN, 0, 0, hints[i])
			if err != nil || !ok {
				t.Fatalf("sealed 0x10 ReadItemAt[%d]: ok=%v err=%v", i, ok, err)
			}
			assertItemsEqual(t, got, want)
		}

		// Pop the earliest item (items[1], AtMS=now+100); it must now return found=false
		// while items[0] and items[2] remain readable.
		var popped []ColdItem
		if _, err := s.PopFIFO(ctx, 1, ptr, LanePriority, 1, 0, nil, &popped); err != nil {
			t.Fatalf("PopFIFO: %v", err)
		}
		assertItemsEqual(t, popped[0], items[1])

		if _, ok, err := s.ReadItemAt(ctx, 1, ptr, items[1].ItemIDHash, items[1].EnqueueLSN, 0, 0, hints[1]); err != nil || ok {
			t.Fatalf("consumed sealed 0x10 item: got ok=%v err=%v, want false, nil", ok, err)
		}
		for _, idx := range []int{0, 2} {
			got, ok, err := s.ReadItemAt(ctx, 1, ptr, items[idx].ItemIDHash, items[idx].EnqueueLSN, 0, 0, hints[idx])
			if err != nil || !ok {
				t.Fatalf("remaining sealed 0x10 item[%d]: ok=%v err=%v", idx, ok, err)
			}
			assertItemsEqual(t, got, items[idx])
		}
	})

	t.Run("Wheel0x12RAMAndDiskAndStaging", func(t *testing.T) {
		s, _, clk := openTestStore(t, 105, func(o *Options) {
			o.MaxDedicatedBuffers = 1
		})
		ctx := context.Background()
		now := clk.NowMS()

		// 1. Small wheel item stays in Tier-1 wheel RAM staging slab (!hint.Valid).
		stagedItem := makeTestItem(1, PointerHashFromUint64(501), now+120_000, now, 1, 512)
		stagedHints, err := s.PutFuture(1, []ColdItem{stagedItem})
		if err != nil {
			t.Fatalf("PutFuture staged: %v", err)
		}
		if stagedHints[0].Valid {
			t.Fatalf("expected invalid hint for RAM-staged wheel item, got %+v", stagedHints[0])
		}
		got, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(501), stagedItem.ItemIDHash, stagedItem.EnqueueLSN, 0, 0, stagedHints[0])
		if err != nil || !ok {
			t.Fatalf("ReadItemAt wheel RAM staging: ok=%v err=%v", ok, err)
		}
		assertItemsEqual(t, got, stagedItem)

		// 2. Large wheel items (> SharedSlotPayloadCap) open a dedicated 0x12 wheel block in RAM.
		w1 := makeTestItem(2, PointerHashFromUint64(502), now+2*3600_000, now, 2, 70*1024)
		w2 := makeTestItem(3, PointerHashFromUint64(502), now+2*3600_000+500, now, 3, 70*1024)
		whints, err := s.PutFuture(1, []ColdItem{w1, w2})
		if err != nil {
			t.Fatalf("PutFuture 0x12: %v", err)
		}
		if !whints[0].Valid || whints[0].BlockType != BlockTypeWheelBucket {
			t.Fatalf("expected 0x12 hint, got %+v", whints[0])
		}

		// Read from open RAM 0x12 wheel block.
		for i, want := range []ColdItem{w1, w2} {
			got, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(502), want.ItemIDHash, want.EnqueueLSN, 0, 0, whints[i])
			if err != nil || !ok {
				t.Fatalf("ReadItemAt wheel RAM 0x12[%d]: ok=%v err=%v", i, ok, err)
			}
			assertItemsEqual(t, got, want)
		}

		// Partially flush 0x12, append w3, and verify both flushed & unflushed pages read cleanly.
		if err := s.FlushUpTo(ctx, 1, 3); err != nil {
			t.Fatalf("FlushUpTo 0x12: %v", err)
		}
		w3 := makeTestItem(4, PointerHashFromUint64(502), now+2*3600_000+900, now, 4, 70*1024)
		whints3, err := s.PutFuture(1, []ColdItem{w3})
		if err != nil {
			t.Fatalf("PutFuture w3: %v", err)
		}
		for _, tc := range []struct {
			item ColdItem
			hint ColdLocHint
		}{{w1, whints[0]}, {w2, whints[1]}, {w3, whints3[0]}} {
			got, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(502), tc.item.ItemIDHash, tc.item.EnqueueLSN, 0, 0, tc.hint)
			if err != nil || !ok {
				t.Fatalf("ReadItemAt partially-flushed 0x12: ok=%v err=%v", ok, err)
			}
			assertItemsEqual(t, got, tc.item)
		}

		// Force LRU eviction of the 0x12 wheel block to seal it on disk by opening another 0x12 bucket.
		evictor := makeTestItem(5, PointerHashFromUint64(503), now+48*3600_000, now, 5, 70*1024)
		if _, err := s.PutFuture(1, []ColdItem{evictor}); err != nil {
			t.Fatalf("PutFuture evictor: %v", err)
		}

		s.mu.Lock()
		wMeta := s.blocks[whints[0].BlockID]
		if wMeta == nil || wMeta.State != BlockStateSealed {
			s.mu.Unlock()
			t.Fatalf("expected sealed 0x12 wheel block on disk, meta=%+v", wMeta)
		}
		s.mu.Unlock()

		// Read from sealed 0x12 wheel block on disk (both with hint and with unset hint fallback).
		for _, tc := range []struct {
			item ColdItem
			hint ColdLocHint
		}{{w1, whints[0]}, {w2, whints[1]}, {w3, whints3[0]}} {
			got, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(502), tc.item.ItemIDHash, tc.item.EnqueueLSN, 0, 0, tc.hint)
			if err != nil || !ok {
				t.Fatalf("ReadItemAt sealed disk 0x12: ok=%v err=%v", ok, err)
			}
			assertItemsEqual(t, got, tc.item)

			gotFB, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(502), tc.item.ItemIDHash, tc.item.EnqueueLSN, 0, 0, ColdLocHint{})
			if err != nil || !ok {
				t.Fatalf("ReadItemAt sealed disk 0x12 fallback: ok=%v err=%v", ok, err)
			}
			assertItemsEqual(t, gotFB, tc.item)
		}
	})

	t.Run("AfterDefragAndBlockRecycleEpochMismatch", func(t *testing.T) {
		s, _, clk := openTestStore(t, 106, func(o *Options) {
			o.PromoteThresholdBytes = 16 << 10
			o.MaxDedicatedBuffers = 1
		})
		ctx := context.Background()
		now := clk.NowMS()
		var ptr = PointerHashFromUint64(600)

		// Create a sealed 0x10 dedicated block with 20 items.
		var items []ColdItem
		for i := 0; i < 20; i++ {
			items = append(items, makeTestItem(uint64(i+1), ptr, now+int64(i+1), now, uint64(i+1), 70*1024))
		}
		hints, err := s.AppendFIFO(1, ptr, LaneNormal, false, items)
		if err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		origBlockID := hints[0].BlockID
		origEpoch := hints[0].BlockEpoch

		// Seal origBlockID to disk by opening a dedicated block for pointer 601.
		evictor := makeTestItem(500, PointerHashFromUint64(601), now+500, now, 500, 70*1024)
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(601), LaneNormal, false, []ColdItem{evictor}); err != nil {
			t.Fatalf("AppendFIFO evictor: %v", err)
		}

		// Cancel 19 of 20 items so DefragStepItems compacts the single survivor (items[19])
		// into a new block and retires origBlockID.
		canceled := make(map[ItemKey]bool)
		for i := 0; i < 19; i++ {
			canceled[items[i].ItemIDHash] = true
		}

		ds, err := s.DefragStepItems(ctx, DefragOptions{
			NowMS:      now + 1000,
			MaxDeadLSN: math.MaxUint64,
		}, func(it *ColdItem) bool {
			return canceled[it.ItemIDHash]
		})
		if err != nil {
			t.Fatalf("DefragStepItems: %v", err)
		}
		if ds.BlocksReclaimed != 1 {
			t.Fatalf("reclaimed=%d, want 1", ds.BlocksReclaimed)
		}

		// Write checkpoint so deferred physical recycle frees origBlockID (bumping its BlockEpoch).
		if err := s.WriteCheckpoint(ctx, 1, CheckpointData{CheckpointLSN: 600, PersistedCommitLSN: 600}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}

		// Reuse origBlockID by allocating a new dedicated block for an unrelated pointer 602.
		reusedItem := makeTestItem(700, PointerHashFromUint64(602), now+700, now, 700, 70*1024)
		reusedHints, err := s.AppendFIFO(1, PointerHashFromUint64(602), LaneNormal, false, []ColdItem{reusedItem})
		if err != nil {
			t.Fatalf("AppendFIFO reuse: %v", err)
		}
		if reusedHints[0].BlockID != origBlockID || reusedHints[0].BlockEpoch <= origEpoch {
			t.Fatalf("expected reused blockID=%d with bumped epoch > %d, got blockID=%d epoch=%d",
				origBlockID, origEpoch, reusedHints[0].BlockID, reusedHints[0].BlockEpoch)
		}

		// Stale hint for every canceled item MUST return found=false safely on epoch mismatch.
		for i := 0; i < 19; i++ {
			if _, ok, err := s.ReadItemAt(ctx, 1, ptr, items[i].ItemIDHash, items[i].EnqueueLSN, 0, 0, hints[i]); err != nil || ok {
				t.Fatalf("canceled item[%d] after defrag+recycle: got ok=%v err=%v, want false, nil", i, ok, err)
			}
		}

		// Stale hint for the surviving item[19] falls back cleanly to live segs and finds it!
		gotSurvivor, ok, err := s.ReadItemAt(ctx, 1, ptr, items[19].ItemIDHash, items[19].EnqueueLSN, 0, 0, hints[19])
		if err != nil || !ok {
			t.Fatalf("surviving item[19] after defrag: ok=%v err=%v", ok, err)
		}
		assertItemsEqual(t, gotSurvivor, items[19])

		// Drop pointer 600 completely, checkpoint to recycle, and verify survivor now returns found=false.
		if _, err := s.DropPointerFIFO(1, ptr, 0); err != nil {
			t.Fatalf("DropPointerFIFO: %v", err)
		}
		if err := s.WriteCheckpoint(ctx, 1, CheckpointData{CheckpointLSN: 800, PersistedCommitLSN: 800}); err != nil {
			t.Fatalf("WriteCheckpoint 2: %v", err)
		}
		if _, ok, err := s.ReadItemAt(ctx, 1, ptr, items[19].ItemIDHash, items[19].EnqueueLSN, 0, 0, hints[19]); err != nil || ok {
			t.Fatalf("dropped item[19]: got ok=%v err=%v, want false, nil", ok, err)
		}
	})

	t.Run("After0x11SharedSlabDefrag", func(t *testing.T) {
		s, _, clk := openTestStore(t, 107, func(o *Options) {
			o.PromoteThresholdBytes = 64 << 20
		})
		ctx := context.Background()
		now := clk.NowMS()

		// Fill 62 slots to seal a 0x11 shared block; drop 60 pointers so <25% live.
		var survivor ColdItem
		var survivorHint ColdLocHint
		var droppedItem ColdItem
		var droppedHint ColdLocHint
		lsn := uint64(1)
		for p := 0; p < SharedSlotsPerBlock; p++ {
			ptr := PointerHashFromUint64(uint64(2000 + p))
			it1 := makeTestItem(lsn, ptr, now+int64(lsn), now, lsn, 40*1024)
			lsn++
			it2 := makeTestItem(lsn, ptr, now+int64(lsn), now, lsn, 30*1024)
			lsn++
			hints, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{it1, it2})
			if err != nil {
				t.Fatalf("AppendFIFO ptr %d: %v", ptr, err)
			}
			if p == 0 {
				survivor = it1
				survivorHint = hints[0]
			}
			if p == 1 {
				droppedItem = it1
				droppedHint = hints[0]
			}
		}
		// Drop pointers 1..61 so only slot 0 survives in the sealed 0x11 block.
		for p := 1; p < SharedSlotsPerBlock; p++ {
			if _, err := s.DropPointerFIFO(1, PointerHashFromUint64(uint64(2000+p)), 0); err != nil {
				t.Fatalf("DropPointerFIFO %d: %v", p, err)
			}
		}

		// Defrag requires shared block age >= 60s.
		reclaimed, err := s.DefragStep(ctx, now+65_000, nil)
		if err != nil {
			t.Fatalf("DefragStep 0x11: %v", err)
		}
		if reclaimed != 1 {
			t.Fatalf("reclaimed=%d, want 1", reclaimed)
		}

		// Stale 0x11 hint for survivor falls back cleanly and finds it in the compacted 0x11 block!
		got, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(2000), survivor.ItemIDHash, survivor.EnqueueLSN, 0, 0, survivorHint)
		if err != nil || !ok {
			t.Fatalf("survivor after 0x11 defrag: ok=%v err=%v", ok, err)
		}
		assertItemsEqual(t, got, survivor)

		// Stale 0x11 hint for dropped item returns found=false.
		if _, ok, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(2001), droppedItem.ItemIDHash, droppedItem.EnqueueLSN, 0, 0, droppedHint); err != nil || ok {
			t.Fatalf("dropped item after 0x11 defrag: got ok=%v err=%v, want false, nil", ok, err)
		}
	})
}

func TestPeekFIFOLaneNormalAcrossAllTiers(t *testing.T) {
	s, _, clk := openTestStore(t, 201, func(o *Options) {
		o.PromoteThresholdBytes = 20 << 10
		o.MaxDedicatedBuffers = 1
	})
	ctx := context.Background()
	now := clk.NowMS()
	var ptrA = PointerHashFromUint64(77)
	var ptrB = PointerHashFromUint64(78)

	var expected []ColdItem
	lsn := uint64(1)

	// Tier 1 (disk 0x11): append small items and flush to disk 0x11.
	for i := 0; i < 6; i++ {
		it := makeTestItem(lsn, ptrA, now+int64(lsn*100), now, lsn, 2048)
		expected = append(expected, it)
		lsn++
	}
	if _, err := s.AppendFIFO(1, ptrA, LaneNormal, false, expected[:6]); err != nil {
		t.Fatalf("AppendFIFO tier1: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo tier1: %v", err)
	}

	// Tier 2 (sealed disk 0x10): append large items (> SharedSlotPayloadCap) so 0x10 opens,
	// then open a dedicated buffer on ptrB to LRU-evict & seal ptrA's 0x10 block to disk.
	var sealedDed []ColdItem
	for i := 0; i < 4; i++ {
		it := makeTestItem(lsn, ptrA, now+int64(lsn*100), now, lsn, 70*1024)
		sealedDed = append(sealedDed, it)
		expected = append(expected, it)
		lsn++
	}
	if _, err := s.AppendFIFO(1, ptrA, LaneNormal, false, sealedDed); err != nil {
		t.Fatalf("AppendFIFO sealed 0x10: %v", err)
	}
	// Evictor on ptrB seals ptrA's 0x10 block and takes the single MaxDedicatedBuffers slot.
	evictor := makeTestItem(9000, ptrB, now+99999, now, 9000, 70*1024)
	if _, err := s.AppendFIFO(1, ptrB, LaneNormal, false, []ColdItem{evictor}); err != nil {
		t.Fatalf("AppendFIFO evictor: %v", err)
	}

	// Tier 1 RAM staging: while ptrB has the single dedicated buffer slot, small appends
	// on ptrA land in ptrA's open RAM staging slab!
	var staged []ColdItem
	for i := 0; i < 5; i++ {
		it := makeTestItem(lsn, ptrA, now+int64(lsn*100), now, lsn, 1024)
		staged = append(staged, it)
		expected = append(expected, it)
		lsn++
	}
	if _, err := s.AppendFIFO(1, ptrA, LaneNormal, false, staged); err != nil {
		t.Fatalf("AppendFIFO RAM staging: %v", err)
	}

	// Verify ptrA actually has disk 0x11 + sealed disk 0x10 + RAM staging simultaneously.
	s.mu.Lock()
	stA := s.fifos[ptrLaneKey{vshard: 1, ptr: ptrA, lane: LaneNormal}]
	if stA == nil || len(stA.segs) != 2 || stA.segs[0].blockType != BlockTypeFIFOSharedSlab ||
		stA.segs[1].blockType != BlockTypeFIFODedicated || stA.staging == nil {
		s.mu.Unlock()
		t.Fatalf("unexpected ptrA layout: %+v", stA)
	}
	s.mu.Unlock()

	// 1. Full unbounded peek returns all 15 items in exact FIFO order.
	gotAll, err := s.PeekFIFO(ctx, 1, ptrA, LaneNormal, 0, 0, 100, nil)
	if err != nil {
		t.Fatalf("PeekFIFO all: %v", err)
	}
	if len(gotAll) != len(expected) {
		t.Fatalf("PeekFIFO all len=%d, want %d", len(gotAll), len(expected))
	}
	for i := range expected {
		assertItemsEqual(t, gotAll[i], expected[i])
	}

	// 2. [fromMS, untilMS] range filtering across tier boundaries (items 4..12 inclusive -> AtMS 500..1300).
	fromMS := expected[4].AtMS
	untilMS := expected[12].AtMS
	gotRange, err := s.PeekFIFO(ctx, 1, ptrA, LaneNormal, fromMS, untilMS, 100, nil)
	if err != nil {
		t.Fatalf("PeekFIFO range: %v", err)
	}
	wantRange := expected[4:13]
	if len(gotRange) != len(wantRange) {
		t.Fatalf("PeekFIFO range len=%d, want %d", len(gotRange), len(wantRange))
	}
	for i := range wantRange {
		assertItemsEqual(t, gotRange[i], wantRange[i])
	}

	// 3. Lower-bounded only and upper-bounded only.
	gotLower, err := s.PeekFIFO(ctx, 1, ptrA, LaneNormal, expected[10].AtMS, 0, 100, nil)
	if err != nil || len(gotLower) != 5 {
		t.Fatalf("PeekFIFO lower-bound: len=%d err=%v, want 5", len(gotLower), err)
	}
	gotUpper, err := s.PeekFIFO(ctx, 1, ptrA, LaneNormal, 0, expected[2].AtMS, 100, nil)
	if err != nil || len(gotUpper) != 3 {
		t.Fatalf("PeekFIFO upper-bound: len=%d err=%v, want 3", len(gotUpper), err)
	}

	// 4. maxItems truncation + isCanceled skipping.
	gotFiltered, err := s.PeekFIFO(ctx, 1, ptrA, LaneNormal, 0, 0, 5, func(it ColdItem) bool {
		return it.EnqueueLSN%2 == 1 // skip odd LSNs
	})
	if err != nil {
		t.Fatalf("PeekFIFO filtered: %v", err)
	}
	if len(gotFiltered) != 5 {
		t.Fatalf("PeekFIFO filtered len=%d, want 5", len(gotFiltered))
	}
	for i, it := range gotFiltered {
		wantLSN := uint64((i + 1) * 2)
		if it.EnqueueLSN != wantLSN {
			t.Fatalf("filtered[%d].EnqueueLSN=%d, want %d", i, it.EnqueueLSN, wantLSN)
		}
	}

	// 5. Edge cases: maxItems <= 0 and inverted range return nil, nil.
	if res, err := s.PeekFIFO(ctx, 1, ptrA, LaneNormal, 0, 0, 0, nil); err != nil || res != nil {
		t.Fatalf("maxItems=0: got %v, %v", res, err)
	}
	if res, err := s.PeekFIFO(ctx, 1, ptrA, LaneNormal, untilMS+100, fromMS, 10, nil); err != nil || res != nil {
		t.Fatalf("inverted range: got %v, %v", res, err)
	}

	// 6. Now also test a pointer with disk 0x11 + sealed disk 0x10 + OPEN RAM 0x10 dedicated buffer!
	// Drain ptrB to release the dedicated slot, then open a dedicated RAM buffer on ptrA.
	var tmp []ColdItem
	if _, err := s.PopFIFO(ctx, 1, ptrB, LaneNormal, 10, 0, nil, &tmp); err != nil {
		t.Fatalf("PopFIFO ptrB: %v", err)
	}
	var openDed []ColdItem
	for i := 0; i < 3; i++ {
		it := makeTestItem(lsn, ptrA, now+int64(lsn*100), now, lsn, 70*1024)
		openDed = append(openDed, it)
		expected = append(expected, it)
		lsn++
	}
	if _, err := s.AppendFIFO(1, ptrA, LaneNormal, false, openDed); err != nil {
		t.Fatalf("AppendFIFO open RAM 0x10: %v", err)
	}

	s.mu.Lock()
	stA = s.fifos[ptrLaneKey{vshard: 1, ptr: ptrA, lane: LaneNormal}]
	if stA == nil || stA.dedicated == nil || len(stA.segs) < 3 {
		s.mu.Unlock()
		t.Fatalf("expected open RAM dedicatedBuf alongside disk 0x11 and sealed 0x10")
	}
	s.mu.Unlock()

	gotAllWithRAMDed, err := s.PeekFIFO(ctx, 1, ptrA, LaneNormal, 0, 0, 100, nil)
	if err != nil {
		t.Fatalf("PeekFIFO with open RAM 0x10: %v", err)
	}
	if len(gotAllWithRAMDed) != len(expected) {
		t.Fatalf("len=%d, want %d", len(gotAllWithRAMDed), len(expected))
	}
	for i := range expected {
		assertItemsEqual(t, gotAllWithRAMDed[i], expected[i])
	}
}

func TestPeekFIFOLanePriorityAcrossAllTiers(t *testing.T) {
	s, _, clk := openTestStore(t, 202, func(o *Options) {
		o.PromoteThresholdBytes = 20 << 10
		o.MaxDedicatedBuffers = 1
	})
	ctx := context.Background()
	now := clk.NowMS()
	var ptr = PointerHashFromUint64(88)
	var evictorPtr = PointerHashFromUint64(89)

	// Build deliberately out-of-order AtMS items (including tied AtMS across tiers!)
	// across disk 0x11 + sealed disk 0x10 + open RAM staging + open RAM dedicated.
	tier1 := []ColdItem{
		makeTestItem(10, ptr, now+500, now, 1, 2048),
		makeTestItem(2, ptr, now+200, now, 2, 2048), // tied AtMS=now+200
		makeTestItem(30, ptr, now+900, now, 3, 2048),
	}
	if _, err := s.AppendFIFO(1, ptr, LanePriority, false, tier1); err != nil {
		t.Fatalf("AppendFIFO tier1: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo tier1: %v", err)
	}

	// Sealed disk 0x10 with overlapping timestamps.
	sealedDed := []ColdItem{
		makeTestItem(5, ptr, now+200, now, 4, 70*1024), // tied AtMS=now+200
		makeTestItem(1, ptr, now+100, now, 5, 70*1024),
		makeTestItem(25, ptr, now+700, now, 6, 70*1024),
	}
	if _, err := s.AppendFIFO(1, ptr, LanePriority, false, sealedDed); err != nil {
		t.Fatalf("AppendFIFO sealed 0x10: %v", err)
	}
	// Evict ptr's 0x10 block to disk and occupy the single dedicated buffer slot.
	ev := makeTestItem(999, evictorPtr, now+10000, now, 999, 70*1024)
	if _, err := s.AppendFIFO(1, evictorPtr, LaneNormal, false, []ColdItem{ev}); err != nil {
		t.Fatalf("AppendFIFO evictor: %v", err)
	}

	// Unsorted RAM staging slab with the earliest and tied timestamps!
	staged := []ColdItem{
		makeTestItem(20, ptr, now+600, now, 7, 1024),
		makeTestItem(3, ptr, now+200, now, 8, 1024), // tied AtMS=now+200
		makeTestItem(4, ptr, now+50, now, 9, 1024),  // earliest overall!
	}
	if _, err := s.AppendFIFO(1, ptr, LanePriority, false, staged); err != nil {
		t.Fatalf("AppendFIFO staged: %v", err)
	}

	all := append(append(append([]ColdItem(nil), tier1...), sealedDed...), staged...)
	sort.Slice(all, func(i, j int) bool { return comparePriorityItems(all[i], all[j]) })

	// 1. Full peek must return strict (AtMS, ItemIDHash) order across all tiers.
	gotAll, err := s.PeekFIFO(ctx, 1, ptr, LanePriority, 0, 0, 100, nil)
	if err != nil {
		t.Fatalf("PeekFIFO priority all: %v", err)
	}
	if len(gotAll) != len(all) {
		t.Fatalf("len=%d, want %d", len(gotAll), len(all))
	}
	for i := range all {
		assertItemsEqual(t, gotAll[i], all[i])
	}

	// 2. Truncation right inside the tied AtMS=now+200 group (top 4 items must break ties by ItemIDHash!).
	gotTop4, err := s.PeekFIFO(ctx, 1, ptr, LanePriority, 0, 0, 4, nil)
	if err != nil {
		t.Fatalf("PeekFIFO top4: %v", err)
	}
	if len(gotTop4) != 4 {
		t.Fatalf("top4 len=%d, want 4", len(gotTop4))
	}
	for i := 0; i < 4; i++ {
		assertItemsEqual(t, gotTop4[i], all[i])
	}

	// 3. Range [now+200, now+700] + isCanceled skipping one of the tied items.
	cancelHash := all[2].ItemIDHash
	gotRange, err := s.PeekFIFO(ctx, 1, ptr, LanePriority, now+200, now+700, 10, func(it ColdItem) bool {
		return it.ItemIDHash == cancelHash
	})
	if err != nil {
		t.Fatalf("PeekFIFO range+cancel: %v", err)
	}
	var wantRange []ColdItem
	for _, it := range all {
		if it.AtMS >= now+200 && it.AtMS <= now+700 && it.ItemIDHash != cancelHash {
			wantRange = append(wantRange, it)
		}
	}
	if len(gotRange) != len(wantRange) {
		t.Fatalf("range len=%d, want %d", len(gotRange), len(wantRange))
	}
	for i := range wantRange {
		assertItemsEqual(t, gotRange[i], wantRange[i])
	}

	// 4. Now free evictorPtr and also open an UNSORTED RAM 0x10 dedicated buffer on ptr!
	var tmp []ColdItem
	if _, err := s.PopFIFO(ctx, 1, evictorPtr, LaneNormal, 10, 0, nil, &tmp); err != nil {
		t.Fatalf("PopFIFO evictor: %v", err)
	}
	ramDed := []ColdItem{
		makeTestItem(15, ptr, now+800, now, 10, 70*1024),
		makeTestItem(6, ptr, now+75, now, 11, 70*1024),
	}
	if _, err := s.AppendFIFO(1, ptr, LanePriority, false, ramDed); err != nil {
		t.Fatalf("AppendFIFO RAM 0x10 priority: %v", err)
	}
	all = append(all, ramDed...)
	sort.Slice(all, func(i, j int) bool { return comparePriorityItems(all[i], all[j]) })

	gotWithRAMDed, err := s.PeekFIFO(ctx, 1, ptr, LanePriority, 0, 0, 100, nil)
	if err != nil {
		t.Fatalf("PeekFIFO with RAM 0x10: %v", err)
	}
	if len(gotWithRAMDed) != len(all) {
		t.Fatalf("len=%d, want %d", len(gotWithRAMDed), len(all))
	}
	for i := range all {
		assertItemsEqual(t, gotWithRAMDed[i], all[i])
	}
}

func TestPeekFIFONonDestructiveAndConservation(t *testing.T) {
	for _, lane := range []LaneID{LaneNormal, LanePriority} {
		name := "LaneNormal"
		if lane == LanePriority {
			name = "LanePriority"
		}
		t.Run(name, func(t *testing.T) {
			s, _, clk := openTestStore(t, 300+uint64(lane), func(o *Options) {
				o.PromoteThresholdBytes = 20 << 10
				o.MaxDedicatedBuffers = 1
			})
			ctx := context.Background()
			now := clk.NowMS()
			var ptr = PointerHashFromUint64(44)

			var all []ColdItem
			// batch 1: flushed disk 0x11
			var w1 []ColdItem
			for i := 0; i < 6; i++ {
				at := now + int64(500-i*20)
				if lane == LaneNormal {
					at = now + int64(i*10)
				}
				it := makeTestItem(uint64(i+1), ptr, at, now, uint64(i+1), 2048)
				w1 = append(w1, it)
				all = append(all, it)
			}
			if _, err := s.AppendFIFO(1, ptr, lane, false, w1); err != nil {
				t.Fatalf("AppendFIFO w1: %v", err)
			}
			if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
				t.Fatalf("FlushUpTo w1: %v", err)
			}

			// batch 2: open RAM 0x10 dedicated buffer (partially flushed + unflushed)
			var w2 []ColdItem
			for i := 0; i < 4; i++ {
				at := now + int64(300-i*40)
				if lane == LaneNormal {
					at = now + int64(100+i*10)
				}
				it := makeTestItem(uint64(20+i), ptr, at, now, uint64(20+i), 70*1024)
				w2 = append(w2, it)
				all = append(all, it)
			}
			if _, err := s.AppendFIFO(1, ptr, lane, false, w2); err != nil {
				t.Fatalf("AppendFIFO w2: %v", err)
			}

			statsBefore := s.Stats()
			wmBefore := s.ColdWatermarkMS(1, ptr, lane)

			// Run repeated PeekFIFO calls with various ranges, truncations, and cancel filters
			// (including a callback that marks 100% of items canceled!).
			if _, err := s.PeekFIFO(ctx, 1, ptr, lane, 0, 0, 100, nil); err != nil {
				t.Fatalf("PeekFIFO 1: %v", err)
			}
			if _, err := s.PeekFIFO(ctx, 1, ptr, lane, 0, 0, 3, nil); err != nil {
				t.Fatalf("PeekFIFO 2: %v", err)
			}
			empty, err := s.PeekFIFO(ctx, 1, ptr, lane, 0, 0, 100, func(ColdItem) bool {
				return true
			})
			if err != nil {
				t.Fatalf("PeekFIFO all-canceled: %v", err)
			}
			if len(empty) != 0 {
				t.Fatalf("expected 0 items when all canceled, got %d", len(empty))
			}

			statsAfter := s.Stats()
			wmAfter := s.ColdWatermarkMS(1, ptr, lane)
			if statsAfter.LiveBlocks != statsBefore.LiveBlocks ||
				statsAfter.LiveItems != statsBefore.LiveItems ||
				statsAfter.LiveSlots != statsBefore.LiveSlots ||
				statsAfter.AllocatedStagingSlabs != statsBefore.AllocatedStagingSlabs ||
				statsAfter.BlocksFreed != statsBefore.BlocksFreed ||
				statsAfter.PinnedBlocks != statsBefore.PinnedBlocks ||
				wmAfter != wmBefore {
				t.Fatalf("PeekFIFO mutated store state!\nbefore: %+v (wm=%d)\nafter:  %+v (wm=%d)",
					statsBefore, wmBefore, statsAfter, wmAfter)
			}

			// Now PopFIFO 2 items, PeekFIFO the remaining items (must skip popped prefix
			// without mutating cursors), then PopFIFO the rest and verify exact full order!
			if lane == LanePriority {
				sort.Slice(all, func(i, j int) bool { return comparePriorityItems(all[i], all[j]) })
			}
			var popped []ColdItem
			if _, err := s.PopFIFO(ctx, 1, ptr, lane, 2, 0, nil, &popped); err != nil {
				t.Fatalf("PopFIFO prefix: %v", err)
			}
			if len(popped) != 2 {
				t.Fatalf("PopFIFO prefix returned %d items, want 2", len(popped))
			}

			midStats := s.Stats()
			peekRem, err := s.PeekFIFO(ctx, 1, ptr, lane, 0, 0, 100, nil)
			if err != nil {
				t.Fatalf("PeekFIFO after partial pop: %v", err)
			}
			if len(peekRem) != len(all)-2 {
				t.Fatalf("PeekFIFO remaining=%d, want %d", len(peekRem), len(all)-2)
			}
			for i := range peekRem {
				assertItemsEqual(t, peekRem[i], all[i+2])
			}
			midStatsAfter := s.Stats()
			if midStatsAfter.LiveItems != midStats.LiveItems || midStatsAfter.LiveBlocks != midStats.LiveBlocks {
				t.Fatalf("PeekFIFO after partial pop mutated stats: before=%+v after=%+v", midStats, midStatsAfter)
			}

			for {
				ps, err := s.PopFIFO(ctx, 1, ptr, lane, 3, 0, nil, &popped)
				if err != nil {
					t.Fatalf("PopFIFO: %v", err)
				}
				if ps.ColdEmpty {
					break
				}
			}
			if len(popped) != len(all) {
				t.Fatalf("PopFIFO returned %d items, want %d", len(popped), len(all))
			}
			for i := range all {
				assertItemsEqual(t, popped[i], all[i])
			}

			assertQuiescentConservation(t, s, 0)
		})
	}
}

func TestPeekFIFOReentrancyInsideIsCanceled(t *testing.T) {
	s, _, clk := openTestStore(t, 401, func(o *Options) {
		o.PromoteThresholdBytes = 20 << 10
		o.MaxDedicatedBuffers = 1
	})
	ctx := context.Background()
	now := clk.NowMS()
	var ptr = PointerHashFromUint64(55)

	// Populate disk 0x11 + sealed disk 0x10 + RAM staging so isCanceled fires across all tiers.
	var batch1 []ColdItem
	for i := 0; i < 6; i++ {
		batch1 = append(batch1, makeTestItem(uint64(i+1), ptr, now+int64(i+1), now, uint64(i+1), 2048))
	}
	if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, batch1); err != nil {
		t.Fatalf("AppendFIFO batch1: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo batch1: %v", err)
	}
	batch2 := []ColdItem{
		makeTestItem(10, ptr, now+10, now, 10, 70*1024),
		makeTestItem(11, ptr, now+11, now, 11, 70*1024),
	}
	hints2, err := s.AppendFIFO(1, ptr, LaneNormal, false, batch2)
	if err != nil {
		t.Fatalf("AppendFIFO batch2: %v", err)
	}
	// Evict ptr's 0x10 to disk and take the dedicated slot on ptr=56.
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(56), LaneNormal, false, []ColdItem{makeTestItem(99, PointerHashFromUint64(56), now+99, now, 99, 70*1024)}); err != nil {
		t.Fatalf("AppendFIFO evictor: %v", err)
	}
	// Add RAM staging items on ptr.
	batch3 := []ColdItem{
		makeTestItem(20, ptr, now+20, now, 20, 1024),
		makeTestItem(21, ptr, now+21, now, 21, 1024),
	}
	if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, batch3); err != nil {
		t.Fatalf("AppendFIFO batch3: %v", err)
	}

	// Single-goroutine re-entrancy probe: call Stats(), ColdWatermarkMS(), and ReadItemAt()
	// directly from inside PeekFIFO's isCanceled callback.
	callbacks := 0
	got, err := s.PeekFIFO(ctx, 1, ptr, LaneNormal, 0, 0, 50, func(it ColdItem) bool {
		callbacks++
		st := s.Stats()
		if st.LiveItems <= 0 {
			t.Errorf("reentrant Stats() returned LiveItems=%d", st.LiveItems)
		}
		wm := s.ColdWatermarkMS(1, ptr, LaneNormal)
		if wm == EmptyWatermarkMS {
			t.Errorf("reentrant ColdWatermarkMS() returned EmptyWatermarkMS")
		}
		if _, ok, rerr := s.ReadItemAt(ctx, 1, ptr, batch2[0].ItemIDHash, batch2[0].EnqueueLSN, 0, 0, hints2[0]); rerr != nil || !ok {
			t.Errorf("reentrant ReadItemAt failed: ok=%v err=%v", ok, rerr)
		}
		return it.EnqueueLSN == 10 // skip one item
	})
	if err != nil {
		t.Fatalf("PeekFIFO reentrant: %v", err)
	}
	if callbacks != 10 {
		t.Fatalf("callbacks=%d, want 10", callbacks)
	}
	if len(got) != 9 {
		t.Fatalf("len(got)=%d, want 9", len(got))
	}

	// Concurrent re-entrancy stress under -race -tags lockrank.
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iter := 0; iter < 10; iter++ {
				items, perr := s.PeekFIFO(ctx, 1, ptr, LaneNormal, 0, 0, 50, func(ColdItem) bool {
					_ = s.Stats()
					_ = s.ColdWatermarkMS(1, ptr, LaneNormal)
					return false
				})
				if perr != nil {
					errCh <- perr
					return
				}
				if len(items) != 10 {
					errCh <- errors.New("unexpected peek count under concurrent reads")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for rerr := range errCh {
		t.Fatalf("concurrent reentrant PeekFIFO error: %v", rerr)
	}
}

func TestInspectionErrorHandling(t *testing.T) {
	s, _, clk := openTestStore(t, 501, nil)
	now := clk.NowMS()
	ctx := context.Background()

	it := makeTestItem(1, PointerHashFromUint64(1), now+1, now, 1, 256)
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(1), LaneNormal, false, []ColdItem{it}); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}

	// Invalid lane on PeekFIFO.
	if _, err := s.PeekFIFO(ctx, 1, PointerHashFromUint64(1), LaneID(99), 0, 0, 10, nil); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("invalid lane: got %v, want ErrInvalidArg", err)
	}

	// Canceled context.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := s.ReadItemAt(cctx, 1, PointerHashFromUint64(1), it.ItemIDHash, it.EnqueueLSN, 0, 0, ColdLocHint{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadItemAt canceled ctx: got %v, want context.Canceled", err)
	}
	if _, err := s.PeekFIFO(cctx, 1, PointerHashFromUint64(1), LaneNormal, 0, 0, 10, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("PeekFIFO canceled ctx: got %v, want context.Canceled", err)
	}

	// Closed store.
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, _, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(1), it.ItemIDHash, it.EnqueueLSN, 0, 0, ColdLocHint{}); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("ReadItemAt closed: got %v, want ErrStoreClosed", err)
	}
	if _, err := s.PeekFIFO(ctx, 1, PointerHashFromUint64(1), LaneNormal, 0, 0, 10, nil); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("PeekFIFO closed: got %v, want ErrStoreClosed", err)
	}
	if _, _, _, err := s.EstimatePositionFIFO(ctx, 1, PointerHashFromUint64(1), it.ItemIDHash, it.EnqueueLSN, ColdLocHint{}, nil); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("EstimatePositionFIFO closed: got %v, want ErrStoreClosed", err)
	}
}

func TestEstimatePositionFIFO_MultiSegmentAndMinimalIO(t *testing.T) {
	s, _, clk := openTestStore(t, 601, func(o *Options) {
		o.PromoteThresholdBytes = 20 << 10
		o.MaxDedicatedBuffers = 1
	})
	ctx := context.Background()
	now := clk.NowMS()
	var ptrA = PointerHashFromUint64(900)
	var ptrB = PointerHashFromUint64(901)

	type tracked struct {
		item ColdItem
		hint ColdLocHint
	}
	var expected []tracked
	lsn := uint64(1)

	// 1. LanePriority segment (flushed 0x11 on disk): 4 items (positions 0..3).
	var prioItems []ColdItem
	for i := 0; i < 4; i++ {
		prioItems = append(prioItems, makeTestItem(lsn, ptrA, now+int64(lsn*10), now, lsn, 2048))
		lsn++
	}
	if _, err := s.AppendFIFO(1, ptrA, LanePriority, false, prioItems); err != nil {
		t.Fatalf("AppendFIFO priority: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo priority: %v", err)
	}
	// Resolve actual 0x11 hint for LanePriority seg from store metadata.
	s.mu.Lock()
	stPrio := s.fifos[ptrLaneKey{vshard: 1, ptr: ptrA, lane: LanePriority}]
	if stPrio == nil || len(stPrio.segs) != 1 {
		s.mu.Unlock()
		t.Fatalf("expected 1 flushed priority seg, got %+v", stPrio)
	}
	prioHint := ColdLocHint{
		BlockID:    stPrio.segs[0].blockID,
		BlockEpoch: stPrio.segs[0].blockEpoch,
		SlotOrPage: stPrio.segs[0].slotIdx,
		BlockType:  stPrio.segs[0].blockType,
		Valid:      true,
	}
	s.mu.Unlock()
	for _, it := range prioItems {
		expected = append(expected, tracked{item: it, hint: prioHint})
	}

	// 2. LaneNormal seg 0 (flushed 0x11 on disk): 6 items (positions 4..9).
	var norm0 []ColdItem
	for i := 0; i < 6; i++ {
		norm0 = append(norm0, makeTestItem(lsn, ptrA, now+int64(lsn*100), now, lsn, 2048))
		lsn++
	}
	if _, err := s.AppendFIFO(1, ptrA, LaneNormal, false, norm0); err != nil {
		t.Fatalf("AppendFIFO norm0: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo norm0: %v", err)
	}
	s.mu.Lock()
	stNorm := s.fifos[ptrLaneKey{vshard: 1, ptr: ptrA, lane: LaneNormal}]
	if stNorm == nil || len(stNorm.segs) != 1 {
		s.mu.Unlock()
		t.Fatalf("expected 1 flushed normal seg, got %+v", stNorm)
	}
	norm0Hint := ColdLocHint{
		BlockID:    stNorm.segs[0].blockID,
		BlockEpoch: stNorm.segs[0].blockEpoch,
		SlotOrPage: stNorm.segs[0].slotIdx,
		BlockType:  stNorm.segs[0].blockType,
		Valid:      true,
	}
	s.mu.Unlock()
	for _, it := range norm0 {
		expected = append(expected, tracked{item: it, hint: norm0Hint})
	}

	// 3. LaneNormal seg 1 (sealed 0x10 dedicated block on disk): 4 items (positions 10..13).
	var norm1 []ColdItem
	for i := 0; i < 4; i++ {
		norm1 = append(norm1, makeTestItem(lsn, ptrA, now+int64(lsn*100), now, lsn, 70*1024))
		lsn++
	}
	norm1Hints, err := s.AppendFIFO(1, ptrA, LaneNormal, false, norm1)
	if err != nil {
		t.Fatalf("AppendFIFO norm1 0x10: %v", err)
	}
	// Evict ptrA's 0x10 dedicated buffer to disk using ptrB.
	evictor := makeTestItem(9999, ptrB, now+999999, now, 9999, 70*1024)
	if _, err := s.AppendFIFO(1, ptrB, LaneNormal, false, []ColdItem{evictor}); err != nil {
		t.Fatalf("AppendFIFO evictor: %v", err)
	}
	for i, it := range norm1 {
		if !norm1Hints[i].Valid || norm1Hints[i].BlockType != BlockTypeFIFODedicated {
			t.Fatalf("expected valid 0x10 hint, got %+v", norm1Hints[i])
		}
		expected = append(expected, tracked{item: it, hint: norm1Hints[i]})
	}

	// 4. LaneNormal tail (open RAM staging slab): 5 items (positions 14..18).
	var norm2 []ColdItem
	for i := 0; i < 5; i++ {
		norm2 = append(norm2, makeTestItem(lsn, ptrA, now+int64(lsn*100), now, lsn, 1024))
		lsn++
	}
	norm2Hints, err := s.AppendFIFO(1, ptrA, LaneNormal, false, norm2)
	if err != nil {
		t.Fatalf("AppendFIFO norm2 staging: %v", err)
	}
	for i, it := range norm2 {
		if norm2Hints[i].Valid {
			t.Fatalf("expected RAM-staged invalid hint, got %+v", norm2Hints[i])
		}
		expected = append(expected, tracked{item: it, hint: norm2Hints[i]})
	}

	// Verify exact position for every single item across all 4 segments!
	for wantPos, tr := range expected {
		bytesBefore := s.Stats().BytesRead
		ahead, exact, found, err := s.EstimatePositionFIFO(ctx, 1, ptrA, tr.item.ItemIDHash, tr.item.EnqueueLSN, tr.hint, nil)
		bytesAfter := s.Stats().BytesRead
		if err != nil {
			t.Fatalf("item %d EstimatePositionFIFO: %v", wantPos, err)
		}
		if !found || !exact || ahead != int64(wantPos) {
			t.Fatalf("item %d: got ahead=%d exact=%v found=%v, want %d, true, true", wantPos, ahead, exact, found, wantPos)
		}
		deltaRead := bytesAfter - bytesBefore
		// RAM staging items (pos 14..18) must skip all earlier disk segments via maxEnqueueLSN -> 0 bytes read!
		if wantPos >= 14 && deltaRead != 0 {
			t.Fatalf("RAM staging item %d read %d bytes from disk, want 0", wantPos, deltaRead)
		}
		// 0x11 items (pos 0..9) should only read 1 shared slot (<= 64 KiB + 4 KiB header), never the 0x10 block!
		if wantPos < 10 && deltaRead > SharedSlotSize+PageSize {
			t.Fatalf("0x11 item %d read %d bytes, exceeded single slot bound", wantPos, deltaRead)
		}
		// Sealed 0x10 items (pos 10..13) with valid hint should only read the 0x10 block (not earlier 0x11 slots).
		if wantPos >= 10 && wantPos < 14 {
			// 4 items * 70 KiB ~= 280 KiB (~72 pages ~= 295 KiB). Earlier two 0x11 slots would add 128 KiB if read.
			if deltaRead == 0 || deltaRead > 350*1024 {
				t.Fatalf("0x10 item %d read %d bytes, expected single 0x10 segment only", wantPos, deltaRead)
			}
		}
	}

	// Verify fallback without hint still finds middle item accurately.
	mid := expected[12]
	aheadNoHint, exactNoHint, foundNoHint, err := s.EstimatePositionFIFO(ctx, 1, ptrA, mid.item.ItemIDHash, mid.item.EnqueueLSN, ColdLocHint{}, nil)
	if err != nil || !foundNoHint || !exactNoHint || aheadNoHint != 12 {
		t.Fatalf("no-hint mid item: ahead=%d exact=%v found=%v err=%v", aheadNoHint, exactNoHint, foundNoHint, err)
	}

	// Verify isCanceled handling:
	// - In first segment (earlierCount == 0): canceling item 0 shifts item 2 from pos 2 -> pos 1 with exact=true.
	aheadPrioCancel, exactPrioCancel, foundPrioCancel, err := s.EstimatePositionFIFO(
		ctx, 1, ptrA, expected[2].item.ItemIDHash, expected[2].item.EnqueueLSN, expected[2].hint,
		func(it ColdItem) bool { return it.ItemIDHash == expected[0].item.ItemIDHash },
	)
	if err != nil || !foundPrioCancel || !exactPrioCancel || aheadPrioCancel != 1 {
		t.Fatalf("first seg cancel: ahead=%d exact=%v found=%v err=%v, want 1, true, true", aheadPrioCancel, exactPrioCancel, foundPrioCancel, err)
	}
	// - In later segment with hint (earlierCount > 0) and isCanceled != nil: exact=false (earlier segments not read).
	aheadLaterCancel, exactLaterCancel, foundLaterCancel, err := s.EstimatePositionFIFO(
		ctx, 1, ptrA, expected[12].item.ItemIDHash, expected[12].item.EnqueueLSN, expected[12].hint,
		func(it ColdItem) bool { return it.ItemIDHash == expected[10].item.ItemIDHash },
	)
	if err != nil || !foundLaterCancel || exactLaterCancel || aheadLaterCancel != 11 {
		t.Fatalf("later seg cancel: ahead=%d exact=%v found=%v err=%v, want 11, false, true", aheadLaterCancel, exactLaterCancel, foundLaterCancel, err)
	}

	// Partially pop 2 items from LanePriority; remaining items shift down by 2.
	var popped []ColdItem
	if _, err := s.PopFIFO(ctx, 1, ptrA, LanePriority, 2, 0, nil, &popped); err != nil {
		t.Fatalf("PopFIFO: %v", err)
	}
	if len(popped) != 2 {
		t.Fatalf("popped=%d, want 2", len(popped))
	}
	aheadAfterPop, exactAfterPop, foundAfterPop, err := s.EstimatePositionFIFO(ctx, 1, ptrA, expected[15].item.ItemIDHash, expected[15].item.EnqueueLSN, expected[15].hint, nil)
	if err != nil || !foundAfterPop || !exactAfterPop || aheadAfterPop != 13 {
		t.Fatalf("after pop item 15: ahead=%d exact=%v found=%v err=%v, want 13, true, true", aheadAfterPop, exactAfterPop, foundAfterPop, err)
	}

	// Missing item returns found=false, no error.
	if _, _, found, err := s.EstimatePositionFIFO(ctx, 1, ptrA, ItemKeyFromUint64(0xdeadbeef), 0, ColdLocHint{}, nil); err != nil || found {
		t.Fatalf("missing item: found=%v err=%v, want false, nil", found, err)
	}
}

func TestEstimatePositionFIFO_LanePriorityGlobalAtMSOrdering(t *testing.T) {
	s, _, clk := openTestStore(t, 701, func(o *Options) {
		o.PromoteThresholdBytes = 20 << 10
		o.MaxDedicatedBuffers = 1
	})
	ctx := context.Background()
	now := clk.NowMS()
	var ptr = PointerHashFromUint64(910)
	var evictorPtr = PointerHashFromUint64(911)

	type tracked struct {
		item ColdItem
		hint ColdLocHint
	}

	// Seg 0 (sealed disk 0x11): AtMS = 500, 510, 520, 530.
	seg0Items := []ColdItem{
		makeTestItem(10, ptr, now+500, now, 1, 2048),
		makeTestItem(20, ptr, now+510, now, 2, 2048),
		makeTestItem(30, ptr, now+520, now, 3, 2048),
		makeTestItem(40, ptr, now+530, now, 4, 2048),
	}
	if _, err := s.AppendFIFO(1, ptr, LanePriority, false, seg0Items); err != nil {
		t.Fatalf("AppendFIFO seg0: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo seg0: %v", err)
	}
	s.mu.Lock()
	stPrio := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LanePriority}]
	if stPrio == nil || len(stPrio.segs) != 1 {
		s.mu.Unlock()
		t.Fatalf("expected 1 flushed priority seg, got %+v", stPrio)
	}
	seg0Hint := ColdLocHint{
		BlockID:    stPrio.segs[0].blockID,
		BlockEpoch: stPrio.segs[0].blockEpoch,
		SlotOrPage: stPrio.segs[0].slotIdx,
		BlockType:  stPrio.segs[0].blockType,
		Valid:      true,
	}
	s.mu.Unlock()

	// Seg 1 (sealed disk 0x10): overlapping [200, 900], including an item strictly
	// earlier than seg0 (200), an item strictly between seg0 items (515), and an
	// item strictly after seg0 (900).
	seg1Items := []ColdItem{
		makeTestItem(50, ptr, now+900, now, 5, 70*1024),
		makeTestItem(60, ptr, now+200, now, 6, 70*1024),
		makeTestItem(70, ptr, now+515, now, 7, 70*1024),
	}
	seg1Hints, err := s.AppendFIFO(1, ptr, LanePriority, false, seg1Items)
	if err != nil {
		t.Fatalf("AppendFIFO seg1: %v", err)
	}
	// Evict ptr's 0x10 block to disk and occupy the single dedicated buffer slot.
	evictor := makeTestItem(9999, evictorPtr, now+99999, now, 9999, 70*1024)
	if _, err := s.AppendFIFO(1, evictorPtr, LaneNormal, false, []ColdItem{evictor}); err != nil {
		t.Fatalf("AppendFIFO evictor: %v", err)
	}

	// Seg 2 (RAM staging slab): earliest timestamps overall (AtMS = 100, 110)!
	seg2Items := []ColdItem{
		makeTestItem(80, ptr, now+110, now, 8, 1024),
		makeTestItem(90, ptr, now+100, now, 9, 1024),
	}
	seg2Hints, err := s.AppendFIFO(1, ptr, LanePriority, false, seg2Items)
	if err != nil {
		t.Fatalf("AppendFIFO seg2 staging: %v", err)
	}

	// Also add a LaneNormal segment (3 items) after LanePriority.
	normItems := []ColdItem{
		makeTestItem(100, ptr, now+1000, now, 10, 1024),
		makeTestItem(101, ptr, now+1010, now, 11, 1024),
		makeTestItem(102, ptr, now+1020, now, 12, 1024),
	}
	normHints, err := s.AppendFIFO(1, ptr, LaneNormal, false, normItems)
	if err != nil {
		t.Fatalf("AppendFIFO norm: %v", err)
	}

	// Build expected global LanePriority order matching PopFIFO/PeekFIFO.
	var prioTracked []tracked
	for _, it := range seg0Items {
		prioTracked = append(prioTracked, tracked{item: it, hint: seg0Hint})
	}
	for i, it := range seg1Items {
		prioTracked = append(prioTracked, tracked{item: it, hint: seg1Hints[i]})
	}
	for i, it := range seg2Items {
		prioTracked = append(prioTracked, tracked{item: it, hint: seg2Hints[i]})
	}
	sort.Slice(prioTracked, func(i, j int) bool {
		return comparePriorityItems(prioTracked[i].item, prioTracked[j].item)
	})

	// 1. Verify exact ahead for every LanePriority item (both with hint and without hint).
	for wantPos, tr := range prioTracked {
		bytesBefore := s.Stats().BytesRead
		ahead, exact, found, err := s.EstimatePositionFIFO(ctx, 1, ptr, tr.item.ItemIDHash, tr.item.EnqueueLSN, tr.hint, nil)
		bytesAfter := s.Stats().BytesRead
		if err != nil {
			t.Fatalf("prio[%d] (AtMS=%d) with hint: %v", wantPos, tr.item.AtMS-now, err)
		}
		if !found || !exact || ahead != int64(wantPos) {
			t.Fatalf("prio[%d] (AtMS=%d) with hint: got ahead=%d exact=%v found=%v, want %d, true, true",
				wantPos, tr.item.AtMS-now, ahead, exact, found, wantPos)
		}
		// RAM staging items (AtMS=100, 110) are strictly below both disk segs' minAtMS
		// (200 and 500), so neither disk segment overlaps -> 0 bytes read from disk!
		if tr.item.AtMS <= now+110 && bytesAfter-bytesBefore != 0 {
			t.Fatalf("RAM staging prio item AtMS=%d read %d disk bytes, want 0", tr.item.AtMS-now, bytesAfter-bytesBefore)
		}

		// Also verify without hint.
		aheadNH, exactNH, foundNH, err := s.EstimatePositionFIFO(ctx, 1, ptr, tr.item.ItemIDHash, tr.item.EnqueueLSN, ColdLocHint{}, nil)
		if err != nil {
			t.Fatalf("prio[%d] no-hint: %v", wantPos, err)
		}
		if !foundNH || !exactNH || aheadNH != int64(wantPos) {
			t.Fatalf("prio[%d] no-hint: got ahead=%d exact=%v found=%v, want %d, true, true",
				wantPos, aheadNH, exactNH, foundNH, wantPos)
		}
	}

	// 2. Verify isCanceled exactness semantics on LanePriority:
	// - For AtMS=510 (pos 4: behind 100, 110, 200, 500):
	//   seg2 ([100,110]) has maxAtMS < 510 -> counted via liveCount without scanning -> exact=false!
	//   Canceling 200 (in overlapping seg1) drops ahead from 4 -> 3!
	target510 := seg0Items[1]
	ahead510, exact510, found510, err := s.EstimatePositionFIFO(
		ctx, 1, ptr, target510.ItemIDHash, target510.EnqueueLSN, seg0Hint,
		func(it ColdItem) bool { return it.ItemIDHash == seg1Items[1].ItemIDHash }, // cancel AtMS=200
	)
	if err != nil || !found510 || exact510 || ahead510 != 3 {
		t.Fatalf("prio AtMS=510 with cancel: ahead=%d exact=%v found=%v err=%v, want 3, false, true",
			ahead510, exact510, found510, err)
	}

	// - For AtMS=110 (in RAM staging, no other segment has maxAtMS < 110):
	//   canceling AtMS=100 drops ahead from 1 -> 0 with exact=true!
	ahead110, exact110, found110, err := s.EstimatePositionFIFO(
		ctx, 1, ptr, seg2Items[0].ItemIDHash, seg2Items[0].EnqueueLSN, seg2Hints[0],
		func(it ColdItem) bool { return it.ItemIDHash == seg2Items[1].ItemIDHash },
	)
	if err != nil || !found110 || !exact110 || ahead110 != 0 {
		t.Fatalf("prio AtMS=110 with cancel: ahead=%d exact=%v found=%v err=%v, want 0, true, true",
			ahead110, exact110, found110, err)
	}

	// 3. Verify LaneNormal target sums all 9 LanePriority items ahead of it.
	for i, it := range normItems {
		wantAhead := int64(len(prioTracked) + i)
		ahead, exact, found, err := s.EstimatePositionFIFO(ctx, 1, ptr, it.ItemIDHash, it.EnqueueLSN, normHints[i], nil)
		if err != nil || !found || !exact || ahead != wantAhead {
			t.Fatalf("norm[%d]: ahead=%d exact=%v found=%v err=%v, want %d, true, true",
				i, ahead, exact, found, err, wantAhead)
		}
		aheadC, exactC, foundC, err := s.EstimatePositionFIFO(ctx, 1, ptr, it.ItemIDHash, it.EnqueueLSN, normHints[i], func(ColdItem) bool { return false })
		if err != nil || !foundC || exactC || aheadC != wantAhead {
			t.Fatalf("norm[%d] with isCanceled: ahead=%d exact=%v found=%v err=%v, want %d, false, true",
				i, aheadC, exactC, foundC, err, wantAhead)
		}
	}

	// 4. Drain LanePriority via PopFIFO and confirm EstimatePositionFIFO positions
	// matched actual PopFIFO dequeue order 1-for-1!
	var popped []ColdItem
	for {
		ps, err := s.PopFIFO(ctx, 1, ptr, LanePriority, 2, 0, nil, &popped)
		if err != nil {
			t.Fatalf("PopFIFO LanePriority: %v", err)
		}
		if ps.ColdEmpty {
			break
		}
	}
	if len(popped) != len(prioTracked) {
		t.Fatalf("PopFIFO len=%d, want %d", len(popped), len(prioTracked))
	}
	for i, tr := range prioTracked {
		assertItemsEqual(t, popped[i], tr.item)
	}
}

func TestReadItemAt_FallbackAfterAdvanceWheelPartialPromotion(t *testing.T) {
	s, _, clk := openTestStore(t, 702, func(o *Options) {
		o.MaxDedicatedBuffers = 2
	})
	ctx := context.Background()
	now := clk.NowMS()
	var ptr = PointerHashFromUint64(920)

	// Align to an L1 1-minute bucket strictly beyond the 60s L0 horizon.
	bucketStartMS := (now/60_000 + 2) * 60_000

	// Put 3 large items (> SharedSlotPayloadCap) into the same L1 0x12 bucket:
	// - item0: AtMS = bucketStartMS + 40s (future relative to advanceNow -> relocated to L0)
	// - item1: AtMS = bucketStartMS + 5s  (due -> delivered to onDue, hitting MaxItems=1)
	// - item2: AtMS = bucketStartMS + 6s  (stays unconsumed in the L1 block so L1 block stays live!)
	futureItem := makeTestItem(1, ptr, bucketStartMS+40_000, now, 1, 70*1024)
	dueItem1 := makeTestItem(2, ptr, bucketStartMS+5_000, now, 2, 70*1024)
	dueItem2 := makeTestItem(3, ptr, bucketStartMS+6_000, now, 3, 70*1024)

	hints, err := s.PutFuture(1, []ColdItem{futureItem, dueItem1, dueItem2})
	if err != nil {
		t.Fatalf("PutFuture: %v", err)
	}
	oldHint := hints[0]
	if !oldHint.Valid || oldHint.BlockType != BlockTypeWheelBucket {
		t.Fatalf("expected valid 0x12 hint, got %+v", oldHint)
	}

	// AdvanceWheel with MaxItems=1 at bucketStartMS+10s:
	// item0 (AtMS=+40s) is relocated to L0, item1 (AtMS=+5s) is delivered to onDue,
	// and item2 stays unconsumed in the original L1 block (so oldHint's block remains live!).
	advanceNow := bucketStartMS + 10_000
	clk.Advance(time.Duration(advanceNow-now) * time.Millisecond)
	var promotedItems []ColdItem
	promoted, _, err := s.AdvanceWheel(ctx, 1, advanceNow, CascadeBudget{MaxItems: 1}, nil, func(batch []ColdItem, _ bool) error {
		promotedItems = append(promotedItems, batch...)
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheel: %v", err)
	}
	if promoted != 1 || len(promotedItems) != 1 || promotedItems[0].ItemIDHash != dueItem1.ItemIDHash {
		t.Fatalf("unexpected promoted=%d items=%+v", promoted, promotedItems)
	}

	// Confirm the original L1 block is STILL live and pinned with consumedIdx == 2.
	s.mu.Lock()
	origMeta := s.blocks[oldHint.BlockID]
	if origMeta == nil || origMeta.BlockEpoch != oldHint.BlockEpoch ||
		(origMeta.State != BlockStateActive && origMeta.State != BlockStateSealed) ||
		origMeta.Seg == nil || !origMeta.Seg.live || origMeta.Seg.consumedIdx != 2 {
		s.mu.Unlock()
		t.Fatalf("expected original L1 block still live with consumedIdx=2, meta=%+v", origMeta)
	}
	s.mu.Unlock()

	// ReadItemAt using the old (still-live block) hint MUST fall through to L0 wheel
	// fallback and return futureItem (not a false negative!).
	got, ok, err := s.ReadItemAt(ctx, 1, ptr, futureItem.ItemIDHash, futureItem.EnqueueLSN, 0, 0, oldHint)
	if err != nil || !ok {
		t.Fatalf("ReadItemAt(oldHint) after partial promotion: ok=%v err=%v", ok, err)
	}
	assertItemsEqual(t, got, futureItem)

	// Remaining unconsumed dueItem2 is still readable directly via hints[2].
	got2, ok2, err := s.ReadItemAt(ctx, 1, ptr, dueItem2.ItemIDHash, dueItem2.EnqueueLSN, 0, 0, hints[2])
	if err != nil || !ok2 {
		t.Fatalf("ReadItemAt(dueItem2): ok=%v err=%v", ok2, err)
	}
	assertItemsEqual(t, got2, dueItem2)

	// the first request already searched the live L1 block.  the other
	// request still needs that block after the first item moves to L0.
	batch := []ReadItemReq{wheelLookup(futureItem), wheelLookup(dueItem2)}
	batch[0].Hint = oldHint
	before := s.InspectionStats()
	out, err := s.ReadItemsBatch(ctx, 1, batch)
	if err != nil || len(out) != 2 || !out[0].Found || !out[1].Found || s.InspectionStats().LiveHintMisses-before.LiveHintMisses != 1 {
		t.Fatalf("batch after partial promotion, err %v, stats %+v", err, s.InspectionStats())
	}
	assertItemsEqual(t, out[0].Item, futureItem)
	assertItemsEqual(t, out[1].Item, dueItem2)

}

func TestReadItemAtAndEstimatePosition_StaleCopyShadowing(t *testing.T) {
	s, _, clk := openTestStore(t, 703, func(o *Options) {
		o.PromoteThresholdBytes = 20 << 10
		o.MaxDedicatedBuffers = 1
	})
	ctx := context.Background()
	now := clk.NowMS()
	var ptr = PointerHashFromUint64(930)
	const targetID uint64 = 7777
	const targetEnqLSN uint64 = 10

	// Segment 0 (flushed 0x11 on disk): filler item + stale pre-mutation copy (LastMutLSN=10).
	filler0 := makeTestItem(1, ptr, now+100, now, 1, 2048)
	staleCopy := makeTestItem(targetID, ptr, now+200, now, targetEnqLSN, 2048)
	staleCopy.LastMutLSN = 10
	staleCopy.Attempt = 1
	staleCopy.Payload = []byte("stale-v1")
	filler1 := makeTestItem(2, ptr, now+300, now, 11, 2048)

	if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{filler0, staleCopy, filler1}); err != nil {
		t.Fatalf("AppendFIFO seg0: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo seg0: %v", err)
	}

	// Segment 1 (sealed 0x10 on disk): another filler + mutated live copy (same ItemIDHash & EnqueueLSN, newer LastMutLSN=25).
	filler2 := makeTestItem(3, ptr, now+400, now, 20, 70*1024)
	freshCopy := makeTestItem(targetID, ptr, now+500, now, targetEnqLSN, 70*1024)
	freshCopy.LastMutLSN = 25
	freshCopy.Attempt = 3
	freshCopy.Payload = []byte("fresh-v2")
	targetHash := freshCopy.ItemIDHash

	seg1Hints, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{filler2, freshCopy})
	if err != nil {
		t.Fatalf("AppendFIFO seg1: %v", err)
	}
	// Evict ptr's 0x10 block to disk.
	ev := makeTestItem(999, PointerHashFromUint64(931), now+999, now, 999, 70*1024)
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(931), LaneNormal, false, []ColdItem{ev}); err != nil {
		t.Fatalf("AppendFIFO evictor: %v", err)
	}

	// 1. ReadItemAt fallback (!hint.Valid) MUST return freshCopy (highest effectiveItemLSN=25),
	// never staleCopy (LastMutLSN=10)!
	got, ok, err := s.ReadItemAt(ctx, 1, ptr, targetHash, targetEnqLSN, 0, 0, ColdLocHint{})
	if err != nil || !ok {
		t.Fatalf("ReadItemAt FIFO fallback: ok=%v err=%v", ok, err)
	}
	if got.LastMutLSN != 25 || got.Attempt != 3 || string(got.Payload) != "fresh-v2" {
		t.Fatalf("ReadItemAt returned stale copy: LastMutLSN=%d Attempt=%d Payload=%q, want 25/3/fresh-v2",
			got.LastMutLSN, got.Attempt, string(got.Payload))
	}

	// 2. EstimatePositionFIFO with isCanceled rejecting older LastMutLSN (< 25) MUST skip
	// staleCopy in seg0 (neither matching it nor counting it as ahead) and match freshCopy
	// in seg1!
	isStale := func(it ColdItem) bool {
		return it.ItemIDHash == targetHash && it.LastMutLSN < 25
	}
	// Without hint: scans seg0 (filler0 + filler1 = 2 non-canceled, skipping staleCopy)
	// + seg1 (filler2 = 1 ahead of freshCopy) -> ahead == 3, exact == true!
	ahead, exact, found, err := s.EstimatePositionFIFO(ctx, 1, ptr, targetHash, targetEnqLSN, ColdLocHint{}, isStale)
	if err != nil || !found || !exact || ahead != 3 {
		t.Fatalf("EstimatePositionFIFO no-hint: ahead=%d exact=%v found=%v err=%v, want 3, true, true",
			ahead, exact, found, err)
	}

	// With seg0 stale hint: scanPosSegSource skips staleCopy -> returns !ok -> falls back
	// to full scan -> still finds freshCopy at exact position 3!
	s.mu.Lock()
	stNorm := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]
	staleHint := ColdLocHint{
		BlockID:    stNorm.segs[0].blockID,
		BlockEpoch: stNorm.segs[0].blockEpoch,
		SlotOrPage: stNorm.segs[0].slotIdx,
		BlockType:  stNorm.segs[0].blockType,
		Valid:      true,
	}
	s.mu.Unlock()
	aheadStaleHint, exactStaleHint, foundStaleHint, err := s.EstimatePositionFIFO(ctx, 1, ptr, targetHash, targetEnqLSN, staleHint, isStale)
	if err != nil || !foundStaleHint || !exactStaleHint || aheadStaleHint != 3 {
		t.Fatalf("EstimatePositionFIFO stale-hint: ahead=%d exact=%v found=%v err=%v, want 3, true, true",
			aheadStaleHint, exactStaleHint, foundStaleHint, err)
	}

	// With fresh hint on seg1: sums seg0 liveCount (3) + filler2 (1) = 4 with exact=false
	// (because seg0 was not scanned under isCanceled != nil).
	aheadFreshHint, exactFreshHint, foundFreshHint, err := s.EstimatePositionFIFO(ctx, 1, ptr, targetHash, targetEnqLSN, seg1Hints[1], isStale)
	if err != nil || !foundFreshHint || exactFreshHint || aheadFreshHint != 4 {
		t.Fatalf("EstimatePositionFIFO fresh-hint: ahead=%d exact=%v found=%v err=%v, want 4, false, true",
			aheadFreshHint, exactFreshHint, foundFreshHint, err)
	}

	// 3. Also verify wheel fallback prefers highest effectiveItemLSN across wheel buckets!
	const wheelID uint64 = 8888
	const wheelEnqLSN uint64 = 50
	wStale := makeTestItem(wheelID, PointerHashFromUint64(935), now+180_000, now, wheelEnqLSN, 512)
	wStale.LastMutLSN = 50
	wStale.Payload = []byte("wheel-stale")
	wFresh := makeTestItem(wheelID, PointerHashFromUint64(935), now+3*3600_000, now, wheelEnqLSN, 512)
	wFresh.LastMutLSN = 75
	wFresh.Payload = []byte("wheel-fresh")
	wheelHash := wFresh.ItemIDHash
	if _, err := s.PutFuture(1, []ColdItem{wStale, wFresh}); err != nil {
		t.Fatalf("PutFuture wheel copies: %v", err)
	}
	gotW, okW, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(935), wheelHash, wheelEnqLSN, 0, 0, ColdLocHint{})
	if err != nil || !okW {
		t.Fatalf("ReadItemAt wheel fallback: ok=%v err=%v", okW, err)
	}
	if gotW.LastMutLSN != 75 || string(gotW.Payload) != "wheel-fresh" {
		t.Fatalf("ReadItemAt wheel returned stale copy: LastMutLSN=%d Payload=%q, want 75/wheel-fresh",
			gotW.LastMutLSN, string(gotW.Payload))
	}
}

func TestInspect_SurvivesConcurrentDefrag(t *testing.T) {
	t.Run("DeterministicSeqNumReplacement", func(t *testing.T) {
		s, _, clk := openTestStore(t, 704, func(o *Options) {
			o.PromoteThresholdBytes = 16 << 10
			o.MaxDedicatedBuffers = 1
		})
		ctx := context.Background()
		now := clk.NowMS()
		var ptr = PointerHashFromUint64(940)

		// Create a sealed 0x10 block with 20 items; cancel 19 so DefragStepItems compacts
		// survivor items[19] into a new block preserving exact SeqNum.
		var items []ColdItem
		for i := 0; i < 20; i++ {
			items = append(items, makeTestItem(uint64(i+1), ptr, now+int64(i+1), now, uint64(i+1), 70*1024))
		}
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, items); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		// Seal ptr's 0x10 block via evictor.
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(941), LaneNormal, false, []ColdItem{makeTestItem(500, PointerHashFromUint64(941), now+500, now, 500, 70*1024)}); err != nil {
			t.Fatalf("AppendFIFO evictor: %v", err)
		}

		// Capture pre-defrag segRefLocator (simulating Step 1 snapshot before DefragStepItems runs).
		s.mu.Lock()
		st := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]
		if st == nil || len(st.segs) != 1 {
			s.mu.Unlock()
			t.Fatalf("expected 1 seg before defrag, got %+v", st)
		}
		oldLoc := makeSegRefLocator(st.segs[0])
		s.mu.Unlock()

		canceled := make(map[ItemKey]bool)
		for i := 0; i < 19; i++ {
			canceled[items[i].ItemIDHash] = true
		}

		ds, err := s.DefragStepItems(ctx, DefragOptions{
			NowMS:      now + 1000,
			MaxDeadLSN: math.MaxUint64,
		}, func(it *ColdItem) bool {
			return canceled[it.ItemIDHash]
		})
		if err != nil || ds.BlocksReclaimed != 1 {
			t.Fatalf("DefragStepItems: reclaimed=%d err=%v, want 1, nil", ds.BlocksReclaimed, err)
		}

		// Old physical location is retired (!matched on direct readPinnedSegment).
		if matched, err := s.readPinnedSegment(1, true, oldLoc.blockID, oldLoc.blockEpoch, oldLoc.blockType, oldLoc.slotIdx, hintWindow{}, true, itemKeyFilter{},
			func([]ColdItem, bool) bool { return false }); err != nil || matched {
			t.Fatalf("old physical loc should be retired: matched=%v err=%v", matched, err)
		}

		// readSegmentItems MUST relocate via preserved SeqNum and return items[19]!
		gotItems, matched, err := s.readSegmentItems(oldLoc)
		if err != nil || !matched {
			t.Fatalf("readSegmentItems: matched=%v err=%v", matched, err)
		}
		if len(gotItems) != 1 {
			t.Fatalf("relocated items len=%d, want 1", len(gotItems))
		}
		assertItemsEqual(t, gotItems[0], items[19])
	})

	t.Run("ConcurrentDefragRaceStress", func(t *testing.T) {
		s, _, clk := openTestStore(t, 705, func(o *Options) {
			o.PromoteThresholdBytes = 16 << 10
			o.MaxDedicatedBuffers = 1
		})
		ctx := context.Background()
		now := clk.NowMS()
		var ptr = PointerHashFromUint64(950)

		// Create 4 sealed 0x10 segments on ptr, each with 19 canceled + 1 live survivor.
		const numSegs = 4
		canceled := make(map[ItemKey]bool)
		var survivors []ColdItem
		type origBlock struct {
			id    uint32
			epoch uint64
		}
		var origBlocks []origBlock
		lsn := uint64(1)
		for segIdx := 0; segIdx < numSegs; segIdx++ {
			var batch []ColdItem
			for i := 0; i < 20; i++ {
				it := makeTestItem(lsn, ptr, now+int64(lsn), now, lsn, 70*1024)
				batch = append(batch, it)
				if i < 19 {
					canceled[it.ItemIDHash] = true
				} else {
					survivors = append(survivors, it)
				}
				lsn++
			}
			hints, err := s.AppendFIFO(1, ptr, LaneNormal, false, batch)
			if err != nil {
				t.Fatalf("AppendFIFO seg %d: %v", segIdx, err)
			}
			origBlocks = append(origBlocks, origBlock{id: hints[0].BlockID, epoch: hints[0].BlockEpoch})
			// Evict to seal this 0x10 block so the next segment allocates a fresh 0x10 block.
			ev := makeTestItem(lsn, PointerHashFromUint64(uint64(960+segIdx)), now+int64(lsn), now, lsn, 70*1024)
			lsn++
			if _, err := s.AppendFIFO(1, PointerHashFromUint64(uint64(960+segIdx)), LaneNormal, false, []ColdItem{ev}); err != nil {
				t.Fatalf("AppendFIFO evictor %d: %v", segIdx, err)
			}
		}

		isDead := func(it *ColdItem) bool { return canceled[it.ItemIDHash] }
		isCanceledItem := func(it ColdItem) bool { return canceled[it.ItemIDHash] }

		var stop atomic.Bool
		errCh := make(chan error, 16)
		var wg sync.WaitGroup

		// Reader goroutines continuously run PeekFIFO, ReadItemAt, and EstimatePositionFIFO.
		for r := 0; r < 3; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					peeked, err := s.PeekFIFO(ctx, 1, ptr, LaneNormal, 0, 0, 100, func(it ColdItem) bool { return canceled[it.ItemIDHash] })
					if err != nil {
						errCh <- fmt.Errorf("PeekFIFO: %w", err)
						return
					}
					if len(peeked) != len(survivors) {
						errCh <- fmt.Errorf("PeekFIFO dropped live items during defrag: got %d, want %d", len(peeked), len(survivors))
						return
					}
					for idx, want := range survivors {
						if peeked[idx].ItemIDHash != want.ItemIDHash {
							errCh <- fmt.Errorf("PeekFIFO[%d]=%s, want %s", idx, peeked[idx].ItemIDHash, want.ItemIDHash)
							return
						}
						got, ok, err := s.ReadItemAt(ctx, 1, ptr, want.ItemIDHash, want.EnqueueLSN, 0, 0, ColdLocHint{})
						if err != nil || !ok || got.ItemIDHash != want.ItemIDHash {
							errCh <- fmt.Errorf("ReadItemAt(%s): ok=%v err=%v", want.ItemIDHash, ok, err)
							return
						}
						ahead, exact, found, err := s.EstimatePositionFIFO(ctx, 1, ptr, want.ItemIDHash, want.EnqueueLSN, ColdLocHint{}, isCanceledItem)
						if err != nil || !found || ahead < int64(idx) || (exact && ahead != int64(idx)) {
							errCh <- fmt.Errorf("EstimatePositionFIFO(%s): ahead=%d exact=%v found=%v err=%v, want >=%d (exact=%d), true",
								want.ItemIDHash, ahead, exact, found, err, idx, idx)
							return
						}
						// With enqueueLSN=0, all segments are scanned so ahead must be exact even mid-defrag!
						aheadExact, isExact, foundExact, err := s.EstimatePositionFIFO(ctx, 1, ptr, want.ItemIDHash, 0, ColdLocHint{}, isCanceledItem)
						if err != nil || !foundExact || !isExact || aheadExact != int64(idx) {
							errCh <- fmt.Errorf("EstimatePositionFIFO(%s, lsn=0): ahead=%d exact=%v found=%v err=%v, want %d, true, true",
								want.ItemIDHash, aheadExact, isExact, foundExact, err, idx)
							return
						}
						time.Sleep(time.Millisecond)
					}
				}
			}()
		}

		allCompacted := func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			st := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]
			if st == nil || len(st.segs) != numSegs {
				return false
			}
			for _, seg := range st.segs {
				if !seg.live || seg.totalItems != 1 {
					return false
				}
			}
			return true
		}

		// Run DefragStep concurrently with active readers until all 4 sparse blocks
		// are compacted (note: a block whose source recycle is deferred to an active
		// reader's ReadPins drop is still compacted even when DefragStep returns
		// freed=false for that cycle).
		for attempt := 0; attempt < 200 && !allCompacted(); attempt++ {
			ds, err := s.DefragStepItems(ctx, DefragOptions{
				NowMS:          now + 10_000,
				MaxDeadLSN:     math.MaxUint64,
				MaxScrubBlocks: numSegs * 4,
			}, isDead)
			if err != nil {
				stop.Store(true)
				wg.Wait()
				t.Fatalf("DefragStepItems: %v", err)
			}
			if ds.BlocksReclaimed == 0 && !allCompacted() {
				time.Sleep(time.Millisecond)
			}
		}
		stop.Store(true)
		wg.Wait()
		close(errCh)

		for rerr := range errCh {
			t.Fatalf("concurrent inspect error during defrag: %v", rerr)
		}
		if !allCompacted() {
			t.Fatalf("not all %d sparse segments were compacted", numSegs)
		}
		// Verify all original sparse blocks left active/sealed state (free or
		// pending checkpoint recycle) and no pins remain dangling.
		s.mu.Lock()
		for _, ob := range origBlocks {
			if m, ok := s.blocks[ob.id]; ok && m.BlockEpoch == ob.epoch &&
				m.State != BlockStateFree && m.State != BlockStatePendingRecycle {
				s.mu.Unlock()
				t.Fatalf("original sparse block (%d, epoch %d) still active after readers finished (state=%d pins=%d)",
					ob.id, ob.epoch, m.State, m.ReadPins)
			}
		}
		s.mu.Unlock()
		if pins := s.Stats().PinnedBlocks; pins != 0 {
			t.Fatalf("PinnedBlocks=%d after concurrent defrag, want 0", pins)
		}
	})
}

func TestPeekFIFO_LargeMaxItemsNoOOMAndNilCtx(t *testing.T) {
	s, _, clk := openTestStore(t, 706, nil)
	now := clk.NowMS()
	var ptr = PointerHashFromUint64(970)

	normItems := []ColdItem{
		makeTestItem(1, ptr, now+10, now, 1, 256),
		makeTestItem(2, ptr, now+20, now, 2, 256),
	}
	prioItems := []ColdItem{
		makeTestItem(3, ptr, now+50, now, 3, 256),
		makeTestItem(4, ptr, now+5, now, 4, 256),
	}
	if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, normItems); err != nil {
		t.Fatalf("AppendFIFO normal: %v", err)
	}
	if _, err := s.AppendFIFO(1, ptr, LanePriority, false, prioItems); err != nil {
		t.Fatalf("AppendFIFO priority: %v", err)
	}

	// PeekFIFO with nil ctx and math.MaxInt must not panic or OOM!
	gotNorm, err := s.PeekFIFO(nil, 1, ptr, LaneNormal, 0, 0, math.MaxInt, nil)
	if err != nil {
		t.Fatalf("PeekFIFO(nil, MaxInt) normal: %v", err)
	}
	if len(gotNorm) != 2 {
		t.Fatalf("normal len=%d, want 2", len(gotNorm))
	}
	assertItemsEqual(t, gotNorm[0], normItems[0])
	assertItemsEqual(t, gotNorm[1], normItems[1])

	gotPrio, err := s.PeekFIFO(nil, 1, ptr, LanePriority, 0, 0, math.MaxInt, nil)
	if err != nil {
		t.Fatalf("PeekFIFO(nil, MaxInt) priority: %v", err)
	}
	if len(gotPrio) != 2 {
		t.Fatalf("priority len=%d, want 2", len(gotPrio))
	}
	assertItemsEqual(t, gotPrio[0], prioItems[1]) // AtMS=5
	assertItemsEqual(t, gotPrio[1], prioItems[0]) // AtMS=50

	// ReadItemAt and EstimatePositionFIFO must also accept nil ctx cleanly.
	gotItem, ok, err := s.ReadItemAt(nil, 1, ptr, normItems[1].ItemIDHash, normItems[1].EnqueueLSN, 0, 0, ColdLocHint{})
	if err != nil || !ok {
		t.Fatalf("ReadItemAt(nil): ok=%v err=%v", ok, err)
	}
	assertItemsEqual(t, gotItem, normItems[1])

	ahead, exact, found, err := s.EstimatePositionFIFO(nil, 1, ptr, normItems[1].ItemIDHash, normItems[1].EnqueueLSN, ColdLocHint{}, nil)
	if err != nil || !found || !exact || ahead != 3 {
		t.Fatalf("EstimatePositionFIFO(nil): ahead=%d exact=%v found=%v err=%v, want 3, true, true",
			ahead, exact, found, err)
	}
}

func TestReadItemAt_NewerWheelCopyBeatsStaleFIFOCopy(t *testing.T) {
	s, _, clk := openTestStore(t, 707, nil)
	ctx := context.Background()
	now := clk.NowMS()
	var ptr = PointerHashFromUint64(980)
	const itemID uint64 = 4242

	// Put (H, EnqueueLSN=10, LastMutLSN=10, Payload="v1") in cold FIFO and flush to 0x11 on disk.
	staleFIFO := makeTestItem(itemID, ptr, now+100, now, 10, 0)
	staleFIFO.LastMutLSN = 10
	staleFIFO.Attempt = 1
	staleFIFO.Payload = []byte("v1")
	if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{staleFIFO}); err != nil {
		t.Fatalf("AppendFIFO stale v1: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo FIFO: %v", err)
	}

	s.mu.Lock()
	st := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]
	if st == nil || len(st.segs) != 1 {
		s.mu.Unlock()
		t.Fatalf("expected 1 flushed FIFO segment, got %+v", st)
	}
	fifoSeg := st.segs[0]
	staleFIFOHint := ColdLocHint{
		BlockID:    fifoSeg.blockID,
		BlockEpoch: fifoSeg.blockEpoch + 1, // stale epoch -> misses fast path, falls back to FIFO + wheel
		SlotOrPage: fifoSeg.slotIdx,
		BlockType:  BlockTypeFIFOSharedSlab,
		Valid:      true,
	}
	staleZeroTypeHint := ColdLocHint{
		BlockID:    fifoSeg.blockID,
		BlockEpoch: fifoSeg.blockEpoch + 1,
		SlotOrPage: fifoSeg.slotIdx,
		BlockType:  0,
		Valid:      true,
	}
	s.mu.Unlock()

	// Put (H, EnqueueLSN=10, LastMutLSN=20, Payload="v2") in cold wheel (L1) and flush to disk.
	freshWheel := makeTestItem(itemID, ptr, now+180_000, now, 10, 0)
	freshWheel.LastMutLSN = 20
	freshWheel.Attempt = 2
	freshWheel.Payload = []byte("v2")
	if _, err := s.PutFuture(1, []ColdItem{freshWheel}); err != nil {
		t.Fatalf("PutFuture fresh v2: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo wheel: %v", err)
	}

	for _, tc := range []struct {
		name string
		hint ColdLocHint
	}{
		{name: "InvalidHint", hint: ColdLocHint{}},
		{name: "StaleFIFOSharedSlabHint", hint: staleFIFOHint},
		{name: "StaleZeroBlockTypeHint", hint: staleZeroTypeHint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := s.ReadItemAt(ctx, 1, ptr, freshWheel.ItemIDHash, freshWheel.EnqueueLSN, 0, 0, tc.hint)
			if err != nil || !ok {
				t.Fatalf("ReadItemAt(%s): ok=%v err=%v", tc.name, ok, err)
			}
			if got.LastMutLSN != 20 || got.Attempt != 2 || string(got.Payload) != "v2" {
				t.Fatalf("ReadItemAt(%s) returned stale copy: LastMutLSN=%d Attempt=%d Payload=%q, want 20/2/v2",
					tc.name, got.LastMutLSN, got.Attempt, string(got.Payload))
			}
		})
	}

	// Common-case pruning check: when FIFO already contains an item with higher LSN
	// (30 > wheel maxLSN 20) in RAM staging, ReadItemAt must prune the older
	// on-disk wheel bucket without any disk I/O.
	latestFIFO := makeTestItem(itemID+1, ptr, now+200, now, 30, 0)
	latestFIFO.LastMutLSN = 30
	latestFIFO.Payload = []byte("v3-fifo-latest")
	if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{latestFIFO}); err != nil {
		t.Fatalf("AppendFIFO latestFIFO: %v", err)
	}
	bytesBefore := s.Stats().BytesRead
	gotLatest, ok, err := s.ReadItemAt(ctx, 1, ptr, latestFIFO.ItemIDHash, latestFIFO.EnqueueLSN, 0, 0, ColdLocHint{})
	if err != nil || !ok {
		t.Fatalf("ReadItemAt(latestFIFO): ok=%v err=%v", ok, err)
	}
	if string(gotLatest.Payload) != "v3-fifo-latest" {
		t.Fatalf("ReadItemAt(latestFIFO) Payload=%q, want v3-fifo-latest", string(gotLatest.Payload))
	}
	if bytesAfter := s.Stats().BytesRead; bytesAfter != bytesBefore {
		t.Fatalf("expected 0 disk bytes read when FIFO LSN (30) beats wheel maxLSN (20), got %d", bytesAfter-bytesBefore)
	}
}

func TestReadItemAt_WheelFallbackCascadeOrder(t *testing.T) {
	ctx := context.Background()
	var ptr = PointerHashFromUint64(985)

	// Run multiple rounds of concurrent L2 -> L1 -> L0 cascades while readers
	// continuously hammer ReadItemAt with both !hint.Valid and stale BlockType==0 hints.
	for round := 0; round < 8; round++ {
		s, _, clk := openTestStore(t, uint64(708+round), nil)
		now := clk.NowMS()

		// Target item lives in L2 (2h + 30s in the future). A companion due item in the
		// same L1 minute bucket (+5s) forces promoteDueLevel to process that L1 bucket
		// and cascade our non-due target (+30s) into L0!
		targetHourSec := (floorDivInt64(now/1000, 3600) + 2) * 3600
		dueAtMS := targetHourSec*1000 + 5_000
		targetAtMS := targetHourSec*1000 + 30_000

		target := makeTestItem(uint64(1000+round), ptr, targetAtMS, now, 100, 512)
		target.LastMutLSN = 100
		target.Payload = []byte(fmt.Sprintf("cascade-target-%d", round))
		companionDue := makeTestItem(uint64(2000+round), ptr, dueAtMS, now, 99, 512)

		// Add decoy buckets in L3 and L2 so readFallbackWheel iterates across
		// multiple levels and buckets while AdvanceWheel cascades our target.
		decoyL3 := makeTestItem(uint64(3000+round), ptr, now+30*3600_000, now, 150, 2048)
		decoyL2 := makeTestItem(uint64(4000+round), ptr, targetAtMS+2*3600_000, now, 151, 2048)

		if _, err := s.PutFuture(1, []ColdItem{decoyL3, decoyL2, companionDue, target}); err != nil {
			t.Fatalf("round %d PutFuture: %v", round, err)
		}
		if round%2 == 0 {
			// Flush even rounds to disk so disk-backed 0x11 wheel cascades are exercised too.
			if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
				t.Fatalf("round %d FlushUpTo: %v", round, err)
			}
		}

		// Confirm target starts in WheelLevelL2.
		s.mu.Lock()
		_, inL2 := s.wheel[wheelBucketKey{vshard: 1, level: WheelLevelL2, bucketTimeSec: targetHourSec}]
		s.mu.Unlock()
		if !inL2 {
			t.Fatalf("round %d: expected target bucket in L2 before cascade", round)
		}

		staleZeroTypeHint := ColdLocHint{
			BlockID:    999999,
			BlockEpoch: 1,
			SlotOrPage: 0,
			BlockType:  0,
			Valid:      true,
		}

		var stop atomic.Bool
		errCh := make(chan error, 16)
		var wg sync.WaitGroup
		for r := 0; r < 4; r++ {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for iter := 0; !stop.Load(); iter++ {
					hint := ColdLocHint{}
					if (worker+iter)%2 == 1 {
						hint = staleZeroTypeHint
					}
					req := wheelLookup(target)
					req.Hint = hint
					results, batchErr := s.ReadItemsBatch(ctx, 1, []ReadItemReq{req, req})
					if batchErr != nil || len(results) != 2 || !results[0].Found || !results[1].Found ||
						string(results[0].Item.Payload) != string(target.Payload) || string(results[1].Item.Payload) != string(target.Payload) {
						errCh <- fmt.Errorf("round %d worker %d lost a batch item during cascade, err %v", round, worker, batchErr)
						return
					}
					got, ok, err := s.ReadItemAt(ctx, 1, ptr, target.ItemIDHash, target.EnqueueLSN, 0, 0, hint)
					if err != nil {
						errCh <- fmt.Errorf("round %d worker %d hint=%+v: err=%v", round, worker, hint, err)
						return
					}
					if !ok {
						errCh <- fmt.Errorf("round %d worker %d hint=%+v: target missed during L2->L1->L0 cascade", round, worker, hint)
						return
					}
					if string(got.Payload) != string(target.Payload) {
						errCh <- fmt.Errorf("round %d worker %d: payload=%q want %q", round, worker, string(got.Payload), string(target.Payload))
						return
					}
				}
			}(r)
		}

		// Step 1: Cascade L2 -> L1 (within 5m pre-cascade window before targetHourSec).
		l2CascadeNowMS := (targetHourSec - 60) * 1000
		if _, _, err := s.AdvanceWheel(ctx, 1, l2CascadeNowMS, CascadeBudget{MaxItems: 100}, nil, func(batch []ColdItem, _ bool) error {
			for _, it := range batch {
				if it.ItemIDHash == target.ItemIDHash {
					return fmt.Errorf("target unexpectedly due during L2->L1 cascade")
				}
			}
			return nil
		}); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("round %d AdvanceWheel L2->L1: %v", round, err)
		}

		// Step 2: Cascade L1 -> L0 (at targetHourSec+10s: companionDue promotes, target at +30s moves to L0).
		l1CascadeNowMS := targetHourSec*1000 + 10_000
		if _, _, err := s.AdvanceWheel(ctx, 1, l1CascadeNowMS, CascadeBudget{MaxItems: 100}, nil, func(batch []ColdItem, _ bool) error {
			for _, it := range batch {
				if it.ItemIDHash == target.ItemIDHash {
					return fmt.Errorf("target unexpectedly due during L1->L0 cascade")
				}
			}
			return nil
		}); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("round %d AdvanceWheel L1->L0: %v", round, err)
		}

		stop.Store(true)
		wg.Wait()
		close(errCh)
		for rerr := range errCh {
			t.Fatalf("concurrent wheel cascade read failure: %v", rerr)
		}

		// Verify target truly landed in WheelLevelL0 and is still readable with both hints.
		l0Sec := bucketTimeSecFor(WheelLevelL0, targetAtMS)
		s.mu.Lock()
		_, inL0 := s.wheel[wheelBucketKey{vshard: 1, level: WheelLevelL0, bucketTimeSec: l0Sec}]
		s.mu.Unlock()
		if !inL0 {
			t.Fatalf("round %d: expected target bucket in L0 after cascade", round)
		}
		for _, hint := range []ColdLocHint{{}, staleZeroTypeHint} {
			got, ok, err := s.ReadItemAt(ctx, 1, ptr, target.ItemIDHash, target.EnqueueLSN, 0, 0, hint)
			if err != nil || !ok {
				t.Fatalf("round %d post-cascade ReadItemAt(hint=%+v): ok=%v err=%v", round, hint, ok, err)
			}
			assertItemsEqual(t, got, target)
		}
	}
}

func TestPeekFIFO_PriorityShrinksDiscardedTail(t *testing.T) {
	t.Run("ClearsDiscardedTailWithoutShrink", func(t *testing.T) {
		s, _, clk := openTestStore(t, 709, nil)
		ctx := context.Background()
		now := clk.NowMS()
		var ptr = PointerHashFromUint64(990)

		// 100 items in a single staging slab -> cap(out) <= 256, so tail must be
		// explicitly cleared by clear(out[maxItems:]) without pinning payloads.
		const total = 100
		items := make([]ColdItem, 0, total)
		for i := 0; i < total; i++ {
			atMS := now + int64(total-i)*10
			items = append(items, makeTestItem(uint64(i+1), ptr, atMS, now, uint64(i+1), 64))
		}
		if _, err := s.AppendFIFO(1, ptr, LanePriority, false, items); err != nil {
			t.Fatalf("AppendFIFO priority: %v", err)
		}

		got, err := s.PeekFIFO(ctx, 1, ptr, LanePriority, 0, 0, 8, nil)
		if err != nil {
			t.Fatalf("PeekFIFO: %v", err)
		}
		if len(got) != 8 {
			t.Fatalf("len(got)=%d, want 8", len(got))
		}
		full := got[:cap(got)]
		for i := len(got); i < len(full); i++ {
			if full[i].Payload != nil || full[i].ItemID != nil || !full[i].ItemIDHash.IsZero() {
				t.Fatalf("discarded tail slot %d was not cleared: %+v", i, full[i])
			}
		}
		for i := 0; i < len(got); i++ {
			assertItemsEqual(t, got[i], items[total-1-i])
		}
	})

	t.Run("ShrinksOversizedBackingArray", func(t *testing.T) {
		s, _, clk := openTestStore(t, 710, nil)
		ctx := context.Background()
		now := clk.NowMS()
		var ptr = PointerHashFromUint64(991)

		// 400 small items fit in a single 64 KiB staging slab, growing out's
		// capacity > 256 before trimming down to maxItems=8 -> must shrink.
		const total = 400
		items := make([]ColdItem, 0, total)
		for i := 0; i < total; i++ {
			atMS := now + int64(total-i)*10
			items = append(items, makeTestItem(uint64(i+1), ptr, atMS, now, uint64(i+1), 16))
		}
		if _, err := s.AppendFIFO(1, ptr, LanePriority, false, items); err != nil {
			t.Fatalf("AppendFIFO priority: %v", err)
		}

		got, err := s.PeekFIFO(ctx, 1, ptr, LanePriority, 0, 0, 8, nil)
		if err != nil {
			t.Fatalf("PeekFIFO: %v", err)
		}
		if len(got) != 8 {
			t.Fatalf("len(got)=%d, want 8", len(got))
		}
		if cap(got) > 16 {
			t.Fatalf("expected oversized backing array (>256) to be shrunk, got cap=%d len=%d", cap(got), len(got))
		}
		for i := 0; i < len(got); i++ {
			assertItemsEqual(t, got[i], items[total-1-i])
		}
	})
}

// openDeepPointer fills one LaneNormal pointer with 20,000 items of 1 KiB, which
// end up in one 0x11 slot and several 4 MiB 0x10 blocks, and flushes them to
// disk.  it returns every item with its hint.
func openDeepPointer(t *testing.T, seed uint64, ptr PointerHash) (*ODirectFIFOWheelStore, []ColdItem, []ColdLocHint) {
	t.Helper()
	s, _, clk := openTestStore(t, seed, func(o *Options) {
		o.PromoteThresholdBytes = 8 << 10
		o.MaxDedicatedBuffers = 4
	})
	now := clk.NowMS()
	var items []ColdItem
	var hints []ColdLocHint
	id := uint64(1)
	for b := 0; b < 20; b++ {
		var batch []ColdItem
		for i := 0; i < 1000; i++ {
			batch = append(batch, makeTestItem(id, ptr, now+int64(id), now, id, 1000))
			id++
		}
		h, err := s.AppendFIFO(1, ptr, LaneNormal, false, batch)
		if err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		items = append(items, batch...)
		hints = append(hints, h...)
	}
	if err := s.FlushUpTo(context.Background(), 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	return s, items, hints
}

// oneWindowBytes is the most a single bounded read of a 0x10 block reads.
const oneWindowBytes = 64 * PageSize

func TestReadItemAtWithDedicatedHintReadsOneWindow(t *testing.T) {
	var ptr = PointerHashFromUint64(4242)
	s, items, hints := openDeepPointer(t, 811, ptr)
	ctx := context.Background()

	// item 5500 starts on a page deep inside a 0x10 block.
	target, hint := items[5500], hints[5500]
	if !hint.Valid || hint.BlockType != BlockTypeFIFODedicated || hint.SlotOrPage < 100 {
		t.Fatalf("expected a deep 0x10 hint, got %+v", hint)
	}
	before := s.Stats().BytesRead
	got, ok, err := s.ReadItemAt(ctx, 1, ptr, target.ItemIDHash, target.EnqueueLSN, target.EnqueueLSN, target.AtMS, hint)
	read := s.Stats().BytesRead - before
	if err != nil || !ok {
		t.Fatalf("ReadItemAt: ok=%v err=%v", ok, err)
	}
	assertItemsEqual(t, got, target)
	if read == 0 || read > oneWindowBytes {
		t.Fatalf("ReadItemAt with a 0x10 hint read %d bytes, want 1..%d", read, oneWindowBytes)
	}

	// a missing due time does not invalidate the current mutation LSN.
	before = s.Stats().BytesRead
	got, ok, err = s.ReadItemAt(ctx, 1, ptr, target.ItemIDHash, target.EnqueueLSN, target.EnqueueLSN, 0, hint)
	read = s.Stats().BytesRead - before
	if err != nil || !ok {
		t.Fatalf("ReadItemAt without a due time: ok=%v err=%v", ok, err)
	}
	assertItemsEqual(t, got, target)
	if read > oneWindowBytes {
		t.Fatalf("ReadItemAt with a 0x10 hint and no due time read %d bytes, want <= %d", read, oneWindowBytes)
	}
}

func TestPeekFIFOReadsFromTheReadCursor(t *testing.T) {
	var ptr = PointerHashFromUint64(4243)
	s, items, _ := openDeepPointer(t, 812, ptr)
	ctx := context.Background()

	// pop past the 0x11 slot and into the first 0x10 block, so its read cursor
	// is on a page after page 1.
	var popped []ColdItem
	for len(popped) < 1500 {
		if _, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 1500-len(popped), 0, nil, &popped); err != nil {
			t.Fatalf("PopFIFO: %v", err)
		}
	}

	before := s.Stats().BytesRead
	got, err := s.PeekFIFO(ctx, 1, ptr, LaneNormal, 0, 0, 1, nil)
	read := s.Stats().BytesRead - before
	if err != nil || len(got) != 1 {
		t.Fatalf("PeekFIFO: n=%d err=%v", len(got), err)
	}
	assertItemsEqual(t, got[0], items[1500])
	if read == 0 || read > oneWindowBytes {
		t.Fatalf("PeekFIFO(max=1) read %d bytes, want 1..%d", read, oneWindowBytes)
	}
}

func TestReadItemAtWithoutHintStopsAtTheCurrentCopy(t *testing.T) {
	var ptr = PointerHashFromUint64(4244)
	s, items, _ := openDeepPointer(t, 813, ptr)
	ctx := context.Background()

	// the head item is in the oldest segment, a 0x11 slot.
	head := items[0]
	before := s.Stats().BytesRead
	got, ok, err := s.ReadItemAt(ctx, 1, ptr, head.ItemIDHash, head.EnqueueLSN, head.EnqueueLSN, head.AtMS, ColdLocHint{})
	read := s.Stats().BytesRead - before
	if err != nil || !ok {
		t.Fatalf("ReadItemAt head: ok=%v err=%v", ok, err)
	}
	assertItemsEqual(t, got, head)
	if read > SharedSlotSize {
		t.Fatalf("hint-less ReadItemAt of the head item read %d bytes, want <= one 0x11 slot (%d)", read, SharedSlotSize)
	}

	// a middle item costs at most the one 0x10 block that contains it.  older
	// segments are pruned by their max enqueue LSN and newer ones are not read.
	mid := items[5500]
	before = s.Stats().BytesRead
	got, ok, err = s.ReadItemAt(ctx, 1, ptr, mid.ItemIDHash, mid.EnqueueLSN, mid.EnqueueLSN, mid.AtMS, ColdLocHint{})
	read = s.Stats().BytesRead - before
	if err != nil || !ok {
		t.Fatalf("ReadItemAt middle: ok=%v err=%v", ok, err)
	}
	assertItemsEqual(t, got, mid)
	if read > BlockSize {
		t.Fatalf("hint-less ReadItemAt of a middle item read %d bytes, want <= one block (%d)", read, BlockSize)
	}

	// a newer copy of the head item is appended to the tail.  with its mutation
	// LSN, the older copy at the head does not match.
	fresh := head
	fresh.LastMutLSN = uint64(len(items)) + 100
	fresh.Payload = []byte("fresh")
	if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{fresh}); err != nil {
		t.Fatalf("AppendFIFO fresh copy: %v", err)
	}
	got, ok, err = s.ReadItemAt(ctx, 1, ptr, head.ItemIDHash, head.EnqueueLSN, fresh.LastMutLSN, fresh.AtMS, ColdLocHint{})
	if err != nil || !ok {
		t.Fatalf("ReadItemAt fresh copy: ok=%v err=%v", ok, err)
	}
	assertItemsEqual(t, got, fresh)
	got, ok, err = s.ReadItemAt(ctx, 1, ptr, head.ItemIDHash, head.EnqueueLSN, 0, 0, ColdLocHint{})
	if err != nil || !ok {
		t.Fatalf("ReadItemAt fresh copy without LSNs: ok=%v err=%v", ok, err)
	}
	assertItemsEqual(t, got, fresh)
}

func TestReadItemAtSkipsTheWheelWhenTheFIFOCopyIsCurrent(t *testing.T) {
	s, _, clk := openTestStore(t, 814, nil)
	ctx := context.Background()
	now := clk.NowMS()
	var ptr = PointerHashFromUint64(5151)

	// 3,000 far-future items of other pointers fill the cold wheel on disk.
	var fut []ColdItem
	for i := uint64(0); i < 3000; i++ {
		fut = append(fut, makeTestItem(1000+i, PointerHashFromUint64(uint64(9000+i%50)), now+int64(i%40)*3600_000+2*86400_000, now, 1000+i, 1000))
	}
	if _, err := s.PutFuture(1, fut); err != nil {
		t.Fatalf("PutFuture: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	// the target has a higher LSN than every wheel item and stays in the RAM
	// staging slab, so the FIFO search costs no disk bytes.
	target := makeTestItem(1, ptr, now, now, 5000, 200)
	if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{target}); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	before := s.Stats().BytesRead
	got, ok, err := s.ReadItemAt(ctx, 1, ptr, target.ItemIDHash, target.EnqueueLSN, target.EnqueueLSN, target.AtMS, ColdLocHint{})
	read := s.Stats().BytesRead - before
	if err != nil || !ok {
		t.Fatalf("ReadItemAt: ok=%v err=%v", ok, err)
	}
	assertItemsEqual(t, got, target)
	if read != 0 {
		t.Fatalf("ReadItemAt of a FIFO item in RAM read %d wheel bytes, want 0", read)
	}

	// a wheel item is looked up in the bucket for its AtMS only.  it has the
	// lowest LSN of its bucket, so one window of that bucket contains it.
	wt := fut[0]
	before = s.Stats().BytesRead
	got, ok, err = s.ReadItemAt(ctx, 1, wt.PointerHash, wt.ItemIDHash, wt.EnqueueLSN, wt.EnqueueLSN, wt.AtMS, ColdLocHint{})
	read = s.Stats().BytesRead - before
	if err != nil || !ok {
		t.Fatalf("ReadItemAt wheel item: ok=%v err=%v", ok, err)
	}
	assertItemsEqual(t, got, wt)
	if read == 0 || read > oneWindowBytes {
		t.Fatalf("ReadItemAt of a wheel item read %d bytes, want 1..%d", read, oneWindowBytes)
	}
}

func TestReadItemAtCopiesAnOpenRAMBufferOneWindowAtATime(t *testing.T) {
	s, _, clk := openTestStore(t, 815, func(o *Options) {
		o.PromoteThresholdBytes = 8 << 10
		o.MaxDedicatedBuffers = 4
	})
	ctx := context.Background()
	now := clk.NowMS()
	var ptr = PointerHashFromUint64(6161)

	// 3,000 items of 1 KiB leave about 3 MiB in an open 0x10 RAM buffer.
	var items []ColdItem
	for id := uint64(1); id <= 3000; id++ {
		items = append(items, makeTestItem(id, ptr, now+int64(id), now, id, 1000))
	}
	hints, err := s.AppendFIFO(1, ptr, LaneNormal, false, items)
	if err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	s.mu.Lock()
	st := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]
	if st == nil || st.dedicated == nil || st.dedicated.flushedPages != 0 || st.dedicated.curPage < 600 {
		s.mu.Unlock()
		t.Fatalf("expected a large unflushed RAM buffer, got %+v", st)
	}
	loc := makeSegRefLocator(st.dedicated.seg)
	s.mu.Unlock()

	// each window copies at most 64 pages plus the rest of one record.
	maxWindowBytes := 65 * PagePayloadCapacity
	windows, total := 0, 0
	matched, err := s.readSegmentWithDefragRetry(loc, false, itemKeyFilter{}, func(win []ColdItem, _ bool) bool {
		windows++
		n := 0
		for _, it := range win {
			sz, err := encodedColdItemSize(it)
			if err != nil {
				t.Fatalf("encodedColdItemSize: %v", err)
			}
			n += sz
		}
		if n > maxWindowBytes {
			t.Errorf("window %d copied %d record bytes, want <= %d", windows, n, maxWindowBytes)
		}
		total += len(win)
		return false
	})
	if err != nil || !matched {
		t.Fatalf("readSegmentWithDefragRetry: matched=%v err=%v", matched, err)
	}
	s.mu.Lock()
	segItems := int(st.dedicated.seg.totalItems)
	s.mu.Unlock()
	if total != segItems || windows < 2 {
		t.Fatalf("read %d items in %d windows, want %d items in more than one window", total, windows, segItems)
	}

	// a hinted read of the last item copies one window from its page and reads
	// no disk bytes.
	last := len(items) - 1
	before := s.Stats().BytesRead
	got, ok, err := s.ReadItemAt(ctx, 1, ptr, items[last].ItemIDHash, items[last].EnqueueLSN, items[last].EnqueueLSN, items[last].AtMS, hints[last])
	if err != nil || !ok {
		t.Fatalf("ReadItemAt: ok=%v err=%v", ok, err)
	}
	assertItemsEqual(t, got, items[last])
	if read := s.Stats().BytesRead - before; read != 0 {
		t.Fatalf("ReadItemAt of an item in RAM read %d disk bytes, want 0", read)
	}
}

func TestPeekFIFOStaleCopiesDoNotUseUpTheLimit(t *testing.T) {
	s, _, clk := openTestStore(t, 816, nil)
	ctx := context.Background()
	now := clk.NowMS()
	var ptr = PointerHashFromUint64(7171)

	// items 1..10 are at the head.  items 1..5 were mutated later, and their
	// newer copies are at the tail.
	var items []ColdItem
	for id := uint64(1); id <= 10; id++ {
		items = append(items, makeTestItem(id, ptr, now+int64(id), now, id, 100))
	}
	for id := uint64(1); id <= 5; id++ {
		fresh := makeTestItem(id, ptr, now+int64(id), now, id, 100)
		fresh.LastMutLSN = 100 + id
		items = append(items, fresh)
	}
	if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, items); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	mutated := make(map[ItemKey]bool)
	for _, it := range items[10:] {
		mutated[it.ItemIDHash] = true
	}
	isStale := func(it ColdItem) bool {
		return mutated[it.ItemIDHash] && it.LastMutLSN == 0
	}

	got, err := s.PeekFIFO(ctx, 1, ptr, LaneNormal, 0, 0, 5, isStale)
	if err != nil {
		t.Fatalf("PeekFIFO: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("PeekFIFO with 5 stale copies at the head returned %d items, want a full page of 5", len(got))
	}
	for i, it := range got {
		assertItemsEqual(t, it, items[5+i])
	}
}

func TestReadItemsBatch_CoalescesSharedSlabAndDedicatedBlock(t *testing.T) {
	ctx := context.Background()

	t.Run("shared_slab_single_slot_read", func(t *testing.T) {
		s, _, clk := openTestStore(t, 821, func(opts *Options) {
			opts.PromoteThresholdBytes = 256 << 10
		})
		now := clk.NowMS()
		ptr := PointerHashFromUint64(82101)
		const n = 32
		items := make([]ColdItem, n)
		for i := range n {
			items[i] = makeTestItem(uint64(i+1), ptr, now+int64(i), now, uint64(i+1), 1024)
		}
		hints, err := s.AppendFIFO(1, ptr, LaneNormal, false, items)
		if err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		// Refresh hints after flush by checking if staging flushed to 0x11:
		// AppendFIFO returns Valid=false while staged; re-append a second small
		// batch or directly push enough bytes to force a 0x11 slot flush so hints are valid.
		// If the first batch was staged in RAM, flush puts it on disk (0x11); let's
		// also test with >64 KiB across two slots or check Flush behavior!
		reqs := make([]ReadItemReq, n)
		for i := range n {
			reqs[i] = ReadItemReq{
				Ptr:        ptr,
				ItemIDHash: items[i].ItemIDHash,
				EnqueueLSN: items[i].EnqueueLSN,
				MutLSN:     items[i].EnqueueLSN,
				AtMS:       items[i].AtMS,
				Hint:       hints[i],
			}
		}
		before := s.Stats().BytesRead
		res, err := s.ReadItemsBatch(ctx, 1, reqs)
		if err != nil {
			t.Fatalf("ReadItemsBatch: %v", err)
		}
		readBytes := s.Stats().BytesRead - before
		if len(res) != n {
			t.Fatalf("got %d results, want %d", len(res), n)
		}
		for i := range n {
			if !res[i].Found {
				t.Fatalf("item %d not found", i)
			}
			assertItemsEqual(t, res[i].Item, items[i])
		}
		// All 32 items fit in 1 × 64 KiB shared-slab slot -> 1 slot read (64 KiB),
		// not 32 × 64 KiB = 2 MiB!
		if readBytes == 0 || readBytes > SharedSlotSize {
			t.Fatalf("shared-slab ReadItemsBatch read %d bytes, want 1..%d (1 slot read)", readBytes, SharedSlotSize)
		}
	})

	t.Run("dedicated_block_single_window_read", func(t *testing.T) {
		ptr := PointerHashFromUint64(82102)
		s, items, hints := openDeepPointer(t, 822, ptr)

		// 32 sequential items deep inside the dedicated 0x10 block (all within
		// one 64-page / 256 KiB O_DIRECT read window).
		const base = 5500
		const n = 32
		reqs := make([]ReadItemReq, n)
		for i := range n {
			it := items[base+i]
			reqs[i] = ReadItemReq{
				Ptr:        ptr,
				ItemIDHash: it.ItemIDHash,
				EnqueueLSN: it.EnqueueLSN,
				MutLSN:     it.EnqueueLSN,
				AtMS:       it.AtMS,
				Hint:       hints[base+i],
			}
			if !reqs[i].Hint.Valid || reqs[i].Hint.BlockType != BlockTypeFIFODedicated {
				t.Fatalf("item %d expected dedicated 0x10 hint, got %+v", base+i, reqs[i].Hint)
			}
		}

		before := s.Stats().BytesRead
		res, err := s.ReadItemsBatch(ctx, 1, reqs)
		if err != nil {
			t.Fatalf("ReadItemsBatch(dedicated): %v", err)
		}
		readBytes := s.Stats().BytesRead - before
		for i := range n {
			if !res[i].Found {
				t.Fatalf("dedicated item %d not found", i)
			}
			assertItemsEqual(t, res[i].Item, items[base+i])
		}
		if readBytes == 0 || readBytes > oneWindowBytes {
			t.Fatalf("dedicated ReadItemsBatch read %d bytes, want 1..%d (1 window read)", readBytes, oneWindowBytes)
		}
	})

	t.Run("mixed_ram_stale_hint_wheel_and_missing", func(t *testing.T) {
		s, _, clk := openTestStore(t, 823, nil)
		now := clk.NowMS()
		ptrDisk := PointerHashFromUint64(82301)
		ptrRAM := PointerHashFromUint64(82302)
		ptrWheel := PointerHashFromUint64(82303)

		// 4 items flushed to disk, then requested with deliberately stale hints.
		diskItems := make([]ColdItem, 4)
		for i := range 4 {
			diskItems[i] = makeTestItem(uint64(10+i), ptrDisk, now+int64(i), now, uint64(10+i), 512)
		}
		diskHints, err := s.AppendFIFO(1, ptrDisk, LaneNormal, false, diskItems)
		if err != nil {
			t.Fatalf("AppendFIFO(disk): %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo(disk): %v", err)
		}

		// 3 items still in RAM staging (unflushed).
		ramItems := make([]ColdItem, 3)
		for i := range 3 {
			ramItems[i] = makeTestItem(uint64(20+i), ptrRAM, now+int64(i), now, uint64(20+i), 256)
		}
		ramHints, err := s.AppendFIFO(1, ptrRAM, LaneNormal, false, ramItems)
		if err != nil {
			t.Fatalf("AppendFIFO(ram): %v", err)
		}

		// 2 items in wheel bucket.
		wheelAt := now + 120_000
		wheelItems := make([]ColdItem, 2)
		for i := range 2 {
			wheelItems[i] = makeTestItem(uint64(30+i), ptrWheel, wheelAt+int64(i), now, uint64(30+i), 384)
		}
		wheelHints, err := s.PutFuture(1, wheelItems)
		if err != nil {
			t.Fatalf("PutFuture: %v", err)
		}

		var reqs []ReadItemReq
		for i, it := range diskItems {
			stale := diskHints[i]
			stale.Valid = true
			stale.BlockEpoch += 99 // deliberately stale epoch -> coalesced FIFO fallback
			reqs = append(reqs, ReadItemReq{
				Ptr: ptrDisk, ItemIDHash: it.ItemIDHash, EnqueueLSN: it.EnqueueLSN, MutLSN: it.EnqueueLSN, AtMS: it.AtMS, Hint: stale,
			})
		}
		for i, it := range ramItems {
			reqs = append(reqs, ReadItemReq{
				Ptr: ptrRAM, ItemIDHash: it.ItemIDHash, EnqueueLSN: it.EnqueueLSN, MutLSN: it.EnqueueLSN, AtMS: it.AtMS, Hint: ramHints[i],
			})
		}
		for i, it := range wheelItems {
			reqs = append(reqs, ReadItemReq{
				Ptr: ptrWheel, ItemIDHash: it.ItemIDHash, EnqueueLSN: it.EnqueueLSN, MutLSN: it.EnqueueLSN, AtMS: it.AtMS, Hint: wheelHints[i],
			})
		}
		// Plus one nonexistent item.
		reqs = append(reqs, ReadItemReq{
			Ptr: ptrDisk, ItemIDHash: ItemKeyFromUint64(0xDEADBEEF), EnqueueLSN: 999, MutLSN: 999, AtMS: now,
		})

		before := s.Stats().BytesRead
		res, err := s.ReadItemsBatch(ctx, 1, reqs)
		if err != nil {
			t.Fatalf("ReadItemsBatch(mixed): %v", err)
		}
		readBytes := s.Stats().BytesRead - before
		if len(res) != len(reqs) {
			t.Fatalf("got %d results, want %d", len(res), len(reqs))
		}
		for i, it := range diskItems {
			if !res[i].Found {
				t.Fatalf("disk item %d not found", i)
			}
			assertItemsEqual(t, res[i].Item, it)
		}
		off := len(diskItems)
		for i, it := range ramItems {
			if !res[off+i].Found {
				t.Fatalf("ram item %d not found", i)
			}
			assertItemsEqual(t, res[off+i].Item, it)
		}
		off += len(ramItems)
		for i, it := range wheelItems {
			if !res[off+i].Found {
				t.Fatalf("wheel item %d not found", i)
			}
			assertItemsEqual(t, res[off+i].Item, it)
		}
		if res[len(res)-1].Found {
			t.Fatal("nonexistent item unexpectedly found")
		}
		// All 4 stale-hint disk items share 1 slot -> coalesced FIFO fallback reads <= 1 slot.
		if readBytes > SharedSlotSize {
			t.Fatalf("stale-hint FIFO fallback read %d bytes, want <= %d", readBytes, SharedSlotSize)
		}
	})

	t.Run("unspecified_blocktype_zero_shared_slab_multiple_slots", func(t *testing.T) {
		// Regression test: when two items live in different slots (slot 0 and
		// slot > 0) of the SAME 0x11 shared slab block and both carry
		// Hint.BlockType == 0 (unspecified), ReadItemsBatch must read each
		// slot independently instead of grouping them and marking slot > 0 as
		// matchedHint during the slot 0 read.
		s, _, clk := openTestStore(t, 829, func(opts *Options) {
			opts.PromoteThresholdBytes = 256 << 10
		})
		now := clk.NowMS()
		const numPtrs = 4
		ptrs := make([]PointerHash, numPtrs)
		items := make([]ColdItem, numPtrs)
		hints := make([]ColdLocHint, numPtrs)
		for i := range numPtrs {
			ptrs[i] = PointerHashFromUint64(uint64(500 + i))
			items[i] = makeTestItem(uint64(6000+i), ptrs[i], now+int64(i), now, uint64(6000+i), 256)
			h, err := s.AppendFIFO(1, ptrs[i], LaneNormal, false, []ColdItem{items[i]})
			if err != nil {
				t.Fatalf("AppendFIFO ptr %d: %v", i, err)
			}
			hints[i] = h[0]
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}

		// Re-resolve exact on-disk shared-slab block + slot for each pointer via
		// internal state, then clear BlockType to 0 to exercise the unspecified
		// BlockType path with slot 0 and slot > 0 in the same shared block.
		s.mu.Lock()
		for i := range numPtrs {
			st := s.fifos[ptrLaneKey{vshard: 1, ptr: ptrs[i], lane: LaneNormal}]
			if st == nil || len(st.segs) == 0 {
				s.mu.Unlock()
				t.Fatalf("ptr %d missing flushed shared segment", i)
			}
			seg := st.segs[0]
			if seg.blockType != BlockTypeFIFOSharedSlab {
				s.mu.Unlock()
				t.Fatalf("ptr %d blockType=%x, want BlockTypeFIFOSharedSlab", i, seg.blockType)
			}
			hints[i] = ColdLocHint{
				Valid:      true,
				BlockID:    seg.blockID,
				BlockEpoch: seg.blockEpoch,
				BlockType:  0, // explicitly unspecified
				SlotOrPage: seg.slotIdx,
			}
		}
		s.mu.Unlock()

		reqs := make([]ReadItemReq, numPtrs)
		for i := range numPtrs {
			reqs[i] = ReadItemReq{
				Ptr:        ptrs[i],
				ItemIDHash: items[i].ItemIDHash,
				EnqueueLSN: items[i].EnqueueLSN,
				MutLSN:     items[i].EnqueueLSN,
				AtMS:       items[i].AtMS,
				Hint:       hints[i],
			}
		}
		res, err := s.ReadItemsBatch(ctx, 1, reqs)
		if err != nil {
			t.Fatalf("ReadItemsBatch: %v", err)
		}
		for i, want := range items {
			if !res[i].Found {
				t.Fatalf("item %d (slot=%d) returned Found=false with BlockType=0 hint", i, hints[i].SlotOrPage)
			}
			assertItemsEqual(t, res[i].Item, want)
		}
	})
}
