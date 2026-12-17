package coldqueue

import (
	"context"
	"math"
	"testing"
	"time"
)

// sharedSlotFixture puts the items of each pointer in its own slot of one 0x11
// block and returns the items for each pointer.
func sharedSlotFixture(t *testing.T, s *ODirectFIFOWheelStore, ptrs []PointerHash, perPtr []int) [][]ColdItem {
	t.Helper()
	ctx := context.Background()
	now := s.clock.NowMS()
	items := make([][]ColdItem, len(ptrs))
	id := uint64(0)
	for p, ptr := range ptrs {
		for i := 0; i < perPtr[p]; i++ {
			id++
			items[p] = append(items[p], makeTestItem(id, ptr, now+int64(id), now+int64(p+1)*10_000, id, 256))
		}
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, items[p]); err != nil {
			t.Fatalf("AppendFIFO ptr %d: %v", ptr, err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo ptr %d: %v", ptr, err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var block uint32
	for _, ptr := range ptrs {
		st := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]
		if st == nil || len(st.segs) != 1 || st.segs[0].blockType != BlockTypeFIFOSharedSlab {
			t.Fatalf("ptr %d: want one 0x11 slot, got %+v", ptr, st)
		}
		if block == 0 {
			block = st.segs[0].blockID
		} else if st.segs[0].blockID != block {
			t.Fatalf("ptr %d: slot in block %d, want block %d", ptr, st.segs[0].blockID, block)
		}
	}
	return items
}

func skipHashes(hashes ...ItemKey) ItemTombstoneCheck {
	set := map[ItemKey]bool{}
	for _, h := range hashes {
		set[h] = true
	}
	return func(it *ColdItem) bool { return set[it.ItemIDHash] }
}

// TestPopFIFOSkipDecrementsLiveItemsAndFreesBlock verifies that PopFIFO
// decrements BlockMeta.LiveItems for both popped AND skipped items on 0x11
// shared slabs and 0x10 dedicated blocks, freeing blocks and reaching
// Stats().LiveItems == 0 when drained.
func TestPopFIFOSkipDecrementsLiveItemsAndFreesBlock(t *testing.T) {
	t.Run("SharedSlab0x11", func(t *testing.T) {
		s, _, _ := openTestStore(t, 9101, nil)
		ctx := context.Background()
		items := sharedSlotFixture(t, s, []PointerHash{PointerHashFromUint64(1), PointerHashFromUint64(2)}, []int{3, 2})
		if st := s.Stats(); st.LiveItems != 5 || st.SharedSlabBlocks != 1 {
			t.Fatalf("initial stats=%+v, want LiveItems=5 SharedSlabBlocks=1", st)
		}

		// Partial pop on ptr 1: skip items[0][0], pop items[0][1], leave items[0][2].
		var got []ColdItem
		ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(1), LaneNormal, 1, 0, skipHashes(items[0][0].ItemIDHash), &got)
		if err != nil {
			t.Fatalf("PopFIFO ptr 1 partial: %v", err)
		}
		if ps.ItemsPopped != 1 || ps.ItemsSkipped != 1 || len(got) != 1 || got[0].ItemIDHash != items[0][1].ItemIDHash {
			t.Fatalf("partial pop=%+v got=%d, want popped=1 skipped=1", ps, len(got))
		}
		if st := s.Stats(); st.LiveItems != 3 || st.LiveSlots != 2 {
			t.Fatalf("after partial pop stats=%+v, want LiveItems=3 LiveSlots=2", st)
		}

		// Skip remaining item on ptr 1 -> retires slot 0, keeps slot 1 live.
		got = nil
		ps, err = s.PopFIFO(ctx, 1, PointerHashFromUint64(1), LaneNormal, 10, 0, skipHashes(items[0][2].ItemIDHash), &got)
		if err != nil {
			t.Fatalf("PopFIFO ptr 1 skip tail: %v", err)
		}
		if ps.ItemsPopped != 0 || ps.ItemsSkipped != 1 || !ps.ColdEmpty {
			t.Fatalf("skip tail=%+v, want popped=0 skipped=1 ColdEmpty=true", ps)
		}
		if st := s.Stats(); st.LiveItems != 2 || st.LiveSlots != 1 || st.SharedSlabBlocks != 1 {
			t.Fatalf("after slot 0 drain stats=%+v, want LiveItems=2 LiveSlots=1 SharedSlabBlocks=1", st)
		}

		// Skip all items on ptr 2 -> retires slot 1 and frees the 0x11 block.
		got = nil
		ps, err = s.PopFIFO(ctx, 1, PointerHashFromUint64(2), LaneNormal, 10, 0, skipHashes(items[1][0].ItemIDHash, items[1][1].ItemIDHash), &got)
		if err != nil {
			t.Fatalf("PopFIFO ptr 2 skip all: %v", err)
		}
		if ps.ItemsPopped != 0 || ps.ItemsSkipped != 2 || ps.BlocksFreed != 1 || !ps.ColdEmpty {
			t.Fatalf("skip all ptr 2=%+v, want popped=0 skipped=2 BlocksFreed=1 ColdEmpty=true", ps)
		}
		assertQuiescentConservation(t, s, 0)
	})

	t.Run("Dedicated0x10", func(t *testing.T) {
		s, _, clk := openTestStore(t, 9102, func(o *Options) {
			o.PromoteThresholdBytes = 16 << 10
		})
		ctx := context.Background()
		now := clk.NowMS()

		var batch []ColdItem
		for i := 0; i < 10; i++ {
			batch = append(batch, makeTestItem(uint64(i+1), PointerHashFromUint64(42), now+int64(i), now, uint64(i+1), 70*1024))
		}
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(42), LaneNormal, false, batch); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		if st := s.Stats(); st.DedicatedBlocks != 1 || st.LiveItems != 10 {
			t.Fatalf("before skip stats=%+v, want DedicatedBlocks=1 LiveItems=10", st)
		}

		var got []ColdItem
		ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(42), LaneNormal, 10, 0, func(*ColdItem) bool { return true }, &got)
		if err != nil {
			t.Fatalf("PopFIFO skip all 0x10: %v", err)
		}
		if ps.ItemsPopped != 0 || ps.ItemsSkipped != 10 || ps.BlocksFreed != 1 || !ps.ColdEmpty {
			t.Fatalf("0x10 skip all=%+v, want popped=0 skipped=10 BlocksFreed=1 ColdEmpty=true", ps)
		}
		assertQuiescentConservation(t, s, 0)
	})
}

// TestAdvanceWheelSkipDecrementsLiveItemsAndFreesBlock verifies that
// AdvanceWheel / AdvanceWheelWithStats decrements LiveItems on skipped items
// across both L2->L1 cascade and L1/L0 promotion for 0x11 and 0x12 blocks.
func TestAdvanceWheelSkipDecrementsLiveItemsAndFreesBlock(t *testing.T) {
	t.Run("SharedWheel0x11_DueAndCascadeSkip", func(t *testing.T) {
		s, _, clk := openTestStore(t, 9103, nil)
		ctx := context.Background()
		now := clk.NowMS()

		// Two wheel buckets packed into the same 0x11 block:
		//   - L1 bucket (+2m): 2 dead items (promoted & skipped in promoteDueLevel)
		//   - L2 bucket (+2h): 2 dead items (skipped during L2->L1 cascadeLevel)
		l1At := now + 2*60*1000
		l2At := now + 2*3600*1000
		items := []ColdItem{
			makeTestItem(1, PointerHashFromUint64(10), l1At, now, 1, 256),
			makeTestItem(2, PointerHashFromUint64(10), l1At+100, now, 2, 256),
			makeTestItem(3, PointerHashFromUint64(11), l2At, now, 3, 256),
			makeTestItem(4, PointerHashFromUint64(11), l2At+100, now, 4, 256),
		}
		if _, err := s.PutFuture(1, items); err != nil {
			t.Fatalf("PutFuture: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		if st := s.Stats(); st.SharedSlabBlocks != 1 || st.LiveSlots != 2 || st.LiveItems != 4 {
			t.Fatalf("before advance stats=%+v, want SharedSlabBlocks=1 LiveSlots=2 LiveItems=4", st)
		}

		// Advance past L1 bucket only -> skips 2 items in promoteDueLevel, leaves 2 in L2.
		ws, err := s.AdvanceWheelWithStats(ctx, 1, l1At+5000, CascadeBudget{}, func(*ColdItem) bool { return true },
			func([]ColdItem, bool) error { return nil })
		if err != nil {
			t.Fatalf("AdvanceWheelWithStats L1: %v", err)
		}
		if ws.Promoted != 0 || ws.Skipped != 2 {
			t.Fatalf("L1 advance stats=%+v, want Promoted=0 Skipped=2", ws)
		}
		if st := s.Stats(); st.LiveItems != 2 || st.LiveSlots != 1 || st.SharedSlabBlocks != 1 {
			t.Fatalf("after L1 skip stats=%+v, want LiveItems=2 LiveSlots=1 SharedSlabBlocks=1", st)
		}

		// Advance into L2 pre-cascade window -> skips remaining 2 items in cascadeLevel and frees block!
		promoted, skipped, err := s.AdvanceWheel(ctx, 1, l2At, CascadeBudget{}, func(*ColdItem) bool { return true },
			func([]ColdItem, bool) error { return nil })
		if err != nil {
			t.Fatalf("AdvanceWheel L2: %v", err)
		}
		if promoted != 0 || skipped != 2 {
			t.Fatalf("L2 advance got promoted=%d skipped=%d, want 0, 2", promoted, skipped)
		}
		assertQuiescentConservation(t, s, 0)
	})

	t.Run("DedicatedWheel0x12_SkipAll", func(t *testing.T) {
		s, _, clk := openTestStore(t, 9104, func(o *Options) {
			o.PromoteThresholdBytes = 16 << 10
		})
		ctx := context.Background()
		now := clk.NowMS()
		l1At := now + 2*60*1000

		var items []ColdItem
		for i := 0; i < 6; i++ {
			items = append(items, makeTestItem(uint64(i+1), PointerHashFromUint64(20), l1At+int64(i*10), now, uint64(i+1), 70*1024))
		}
		if _, err := s.PutFuture(1, items); err != nil {
			t.Fatalf("PutFuture 0x12: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo 0x12: %v", err)
		}
		if st := s.Stats(); st.WheelBlocks != 1 || st.LiveItems != 6 {
			t.Fatalf("before advance 0x12 stats=%+v, want WheelBlocks=1 LiveItems=6", st)
		}

		ws, err := s.AdvanceWheelWithStats(ctx, 1, l1At+5000, CascadeBudget{}, func(*ColdItem) bool { return true },
			func([]ColdItem, bool) error { return nil })
		if err != nil {
			t.Fatalf("AdvanceWheelWithStats 0x12: %v", err)
		}
		if ws.Promoted != 0 || ws.Skipped != 6 {
			t.Fatalf("0x12 advance=%+v, want Promoted=0 Skipped=6", ws)
		}
		assertQuiescentConservation(t, s, 0)
	})
}

// TestRetireSharedSlotKeepsLiveItemsExact verifies that retiring a 0x11 shared
// slab segment with unconsumed items (via DropPointerFIFO or
// DropBlocksInGroupTSRange) keeps Stats().LiveItems exact at every step and 0
// at quiescence.
func TestRetireSharedSlotKeepsLiveItemsExact(t *testing.T) {
	s, _, _ := openTestStore(t, 9105, nil)
	ctx := context.Background()
	items := sharedSlotFixture(t, s, []PointerHash{PointerHashFromUint64(1), PointerHashFromUint64(2), PointerHashFromUint64(3)}, []int{3, 4, 2})
	if st := s.Stats(); st.SharedSlabBlocks != 1 || st.LiveSlots != 3 || st.LiveItems != 9 {
		t.Fatalf("initial stats=%+v, want SharedSlabBlocks=1 LiveSlots=3 LiveItems=9", st)
	}

	// Pop 1 item from ptr 1 so ptr 1 has 2 unconsumed items left (total LiveItems = 8).
	var got []ColdItem
	if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(1), LaneNormal, 1, 0, nil, &got); err != nil {
		t.Fatalf("PopFIFO ptr 1: %v", err)
	}
	if st := s.Stats(); st.LiveItems != 8 || st.LiveSlots != 3 {
		t.Fatalf("after 1 pop stats=%+v, want LiveItems=8 LiveSlots=3", st)
	}

	// DropPointerFIFO on ptr 1 retires slot 0 with 2 unconsumed items -> LiveItems must drop to 6.
	if _, err := s.DropPointerFIFO(1, PointerHashFromUint64(1), math.MaxUint64); err != nil {
		t.Fatalf("DropPointerFIFO ptr 1: %v", err)
	}
	if st := s.Stats(); st.LiveItems != 6 || st.LiveSlots != 2 || st.SharedSlabBlocks != 1 {
		t.Fatalf("after DropPointerFIFO stats=%+v, want LiveItems=6 LiveSlots=2 SharedSlabBlocks=1", st)
	}

	// DropBlocksInGroupTSRange on ptr 2 retires slot 1 with 4 unconsumed items -> LiveItems must drop to 2.
	ptr2TS := GroupTimestampMS(items[1][0].GroupID)
	_, dropped, err := s.DropBlocksInGroupTSRange(1, PointerHashFromUint64(2), ptr2TS-1, ptr2TS+1, ^uint64(0))
	if err != nil || dropped != 4 {
		t.Fatalf("DropBlocksInGroupTSRange ptr 2: dropped=%d err=%v, want 4, nil", dropped, err)
	}
	if st := s.Stats(); st.LiveItems != 2 || st.LiveSlots != 1 || st.SharedSlabBlocks != 1 {
		t.Fatalf("after DropBlocksInGroupTSRange stats=%+v, want LiveItems=2 LiveSlots=1 SharedSlabBlocks=1", st)
	}

	// Drain ptr 3 -> frees the block and reaches 0 LiveItems.
	got = nil
	if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(3), LaneNormal, 10, 0, nil, &got); err != nil {
		t.Fatalf("PopFIFO ptr 3: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("PopFIFO ptr 3 got %d items, want 2", len(got))
	}
	assertQuiescentConservation(t, s, 0)
}

// TestDefragStepAndItemsLiveItemsExact verifies DefragStep and DefragStepItems
// with ItemTombstoneCheck across 0x10, 0x11, and 0x12 blocks while keeping
// Stats().LiveItems exact at every step.
func TestDefragStepAndItemsLiveItemsExact(t *testing.T) {
	ctx := context.Background()
	s, _, clk := openTestStore(t, 9106, func(o *Options) {
		o.PromoteThresholdBytes = 16 << 10
		o.MaxDedicatedBuffers = 1
	})
	now := clk.NowMS()

	// 1. Sealed 0x11 shared block with 62 slots, drop 58 -> 4 slots live (2 items each = 8 items).
	// Mark 1 item per surviving slot dead and verify DefragStep with ItemTombstoneCheck compacts
	// the block leaving exactly 4 live items.
	dead := make(map[ItemKey]bool)
	lsn := uint64(1)
	for p := 1; p <= SharedSlotsPerBlock; p++ {
		it1 := makeTestItem(lsn, PointerHashFromUint64(uint64(p)), now+int64(lsn), now, lsn, 256)
		lsn++
		it2 := makeTestItem(lsn, PointerHashFromUint64(uint64(p)), now+int64(lsn), now, lsn, 256)
		lsn++
		if p > 58 {
			dead[it1.ItemIDHash] = true
		}
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(uint64(p)), LaneNormal, false, []ColdItem{it1, it2}); err != nil {
			t.Fatalf("AppendFIFO 0x11 ptr %d: %v", p, err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo 0x11 ptr %d: %v", p, err)
		}
	}
	for p := 1; p <= 58; p++ {
		if _, err := s.DropPointerFIFO(1, PointerHashFromUint64(uint64(p)), math.MaxUint64); err != nil {
			t.Fatalf("DropPointerFIFO ptr %d: %v", p, err)
		}
	}
	if st := s.Stats(); st.LiveItems != 8 || st.LiveSlots != 4 {
		t.Fatalf("before 0x11 DefragStep stats=%+v, want LiveItems=8 LiveSlots=4", st)
	}

	clk.Advance(65 * time.Second)
	isDead := func(it *ColdItem) bool { return dead[it.ItemIDHash] }
	reclaimed, err := s.DefragStep(ctx, clk.NowMS(), isDead)
	if err != nil || reclaimed != 1 {
		t.Fatalf("DefragStep 0x11: reclaimed=%d err=%v, want 1, nil", reclaimed, err)
	}
	if st := s.Stats(); st.LiveItems != 4 || st.LiveSlots != 4 {
		t.Fatalf("after 0x11 DefragStep stats=%+v, want LiveItems=4 LiveSlots=4", st)
	}
	for p := 59; p <= SharedSlotsPerBlock; p++ {
		var dst []ColdItem
		if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(uint64(p)), LaneNormal, 10, 0, nil, &dst); err != nil {
			t.Fatalf("PopFIFO surviving ptr %d: %v", p, err)
		}
		if len(dst) != 1 {
			t.Fatalf("ptr %d got %d survivors, want 1", p, len(dst))
		}
	}
	assertQuiescentConservation(t, s, 0)

	// 2. Sealed 0x10 dedicated FIFO block + sealed 0x12 dedicated wheel block.
	var ptrFIFO = PointerHashFromUint64(500)
	var fifoItems []ColdItem
	for i := 0; i < 6; i++ {
		it := makeTestItem(lsn, ptrFIFO, now+int64(lsn), now, lsn, 70*1024)
		lsn++
		if i < 4 {
			dead[it.ItemIDHash] = true
		}
		fifoItems = append(fifoItems, it)
	}
	if _, err := s.AppendFIFO(1, ptrFIFO, LaneNormal, false, fifoItems); err != nil {
		t.Fatalf("AppendFIFO 0x10: %v", err)
	}

	// Put 6 large wheel items into one L2 bucket; MaxDedicatedBuffers=1 evicts & seals the 0x10 block!
	l2At := clk.NowMS() + 2*3600*1000
	var wheelItems []ColdItem
	for i := 0; i < 6; i++ {
		it := makeTestItem(lsn, PointerHashFromUint64(600), l2At+int64(i*10), now, lsn, 70*1024)
		lsn++
		if i < 5 {
			dead[it.ItemIDHash] = true
		}
		wheelItems = append(wheelItems, it)
	}
	if _, err := s.PutFuture(1, wheelItems); err != nil {
		t.Fatalf("PutFuture 0x12: %v", err)
	}
	// Force-seal the 0x12 block so both 0x10 and 0x12 are sealed scrub candidates.
	s.mu.Lock()
	for _, wb := range s.wheel {
		if wb.dedicated != nil {
			if err := s.flushDedicatedLocked(wb.dedicated, true); err != nil {
				s.mu.Unlock()
				t.Fatalf("seal 0x12: %v", err)
			}
		}
	}
	s.mu.Unlock()
	if st := s.Stats(); st.DedicatedBlocks != 1 || st.WheelBlocks != 1 || st.LiveItems != 12 {
		t.Fatalf("before 0x10+0x12 DefragStepItems stats=%+v, want Dedicated=1 Wheel=1 LiveItems=12", st)
	}

	ds, err := s.DefragStepItems(ctx, DefragOptions{
		NowMS:          clk.NowMS(),
		MaxDeadLSN:     lsn,
		MaxRelocations: 3,
		MaxScrubBlocks: 4,
	}, isDead)
	if err != nil {
		t.Fatalf("DefragStepItems 0x10+0x12: %v", err)
	}
	if ds.BlocksReclaimed != 2 || ds.DroppedFIFOByPtr[ptrFIFO] != 4 || ds.DroppedWheelByPtr[PointerHashFromUint64(600)] != 5 {
		t.Fatalf("DefragStepItems stats=%+v, want reclaimed=2 fifo=4 wheel=5", ds)
	}
	if len(ds.Relocations) != 3 {
		t.Fatalf("got %d relocations for three survivors", len(ds.Relocations))
	}
	before := s.InspectionStats()
	for _, move := range ds.Relocations {
		if !move.Destination.Valid || move.IsWheel != (move.PointerHash != ptrFIFO) {
			t.Fatalf("wrong destination %+v", move)
		}
		item, found, err := s.ReadItemAt(ctx, move.VShard, move.PointerHash, move.ItemIDHash, move.EnqueueLSN, move.LastMutLSN, move.AtMS, move.Destination)
		if err != nil || !found || item.ItemIDHash != move.ItemIDHash {
			t.Fatalf("read relocated item %+v, found=%t err=%v", move, found, err)
		}
	}
	if after := s.InspectionStats(); after.StaleHints != before.StaleHints || after.LiveHintMisses != before.LiveHintMisses {
		t.Fatalf("relocated item needed fallback, before=%+v after=%+v", before, after)
	}
	// Surviving items: 2 FIFO + 1 wheel = 3 LiveItems total!
	if st := s.Stats(); st.LiveItems != 3 {
		t.Fatalf("after 0x10+0x12 DefragStepItems stats=%+v, want LiveItems=3", st)
	}

	// Drain both surviving FIFO and wheel items and verify 0 leaks.
	var poppedFIFO []ColdItem
	for {
		ps, err := s.PopFIFO(ctx, 1, ptrFIFO, LaneNormal, 10, 0, nil, &poppedFIFO)
		if err != nil {
			t.Fatalf("PopFIFO 0x10 survivors: %v", err)
		}
		if ps.ColdEmpty {
			break
		}
	}
	if len(poppedFIFO) != 2 {
		t.Fatalf("poppedFIFO=%d, want 2", len(poppedFIFO))
	}

	var poppedWheel []ColdItem
	promoted, skipped, err := s.AdvanceWheel(ctx, 1, l2At+60_000, CascadeBudget{}, nil,
		func(batch []ColdItem, _ bool) error {
			poppedWheel = append(poppedWheel, batch...)
			return nil
		})
	if err != nil {
		t.Fatalf("AdvanceWheel survivor: %v", err)
	}
	if promoted != 1 || skipped != 0 || len(poppedWheel) != 1 {
		t.Fatalf("wheel survivor promoted=%d skipped=%d len=%d, want 1, 0, 1", promoted, skipped, len(poppedWheel))
	}
	assertQuiescentConservation(t, s, 0)
}
