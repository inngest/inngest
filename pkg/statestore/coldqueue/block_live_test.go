package coldqueue

import (
	"context"
	"math"
	"testing"
)

// sharedSlotFixture puts the items of each pointer in its own slot of one 0x11
// block and returns the location hint of every item, in input order.
func sharedSlotFixture(t *testing.T, s *ODirectFIFOWheelStore, ptrs []PointerHash, perPtr []int) ([][]ColdItem, [][]ColdLocHint) {
	t.Helper()
	ctx := context.Background()
	now := s.clock.NowMS()
	items := make([][]ColdItem, len(ptrs))
	hints := make([][]ColdLocHint, len(ptrs))
	id := uint64(0)
	for p, ptr := range ptrs {
		for i := 0; i < perPtr[p]; i++ {
			id++
			items[p] = append(items[p], makeTestItem(id, ptr, now+int64(id), now, id, 256))
		}
		h, err := s.AppendFIFO(1, ptr, LaneNormal, false, items[p])
		if err != nil {
			t.Fatalf("AppendFIFO ptr %d: %v", ptr, err)
		}
		hints[p] = h
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo ptr %d: %v", ptr, err)
		}
	}
	// AppendFIFO returns no block location for an item in a staging slab.  read
	// the location from the slot that the flush wrote.
	s.mu.Lock()
	defer s.mu.Unlock()
	var block uint32
	for p, ptr := range ptrs {
		st := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]
		if st == nil || len(st.segs) != 1 || st.segs[0].blockType != BlockTypeFIFOSharedSlab {
			t.Fatalf("ptr %d: want one 0x11 slot, got %+v", ptr, st)
		}
		seg := st.segs[0]
		if block == 0 {
			block = seg.blockID
		} else if seg.blockID != block {
			t.Fatalf("ptr %d: slot in block %d, want block %d", ptr, seg.blockID, block)
		}
		for i := range hints[p] {
			hints[p][i] = ColdLocHint{
				BlockID:    seg.blockID,
				BlockEpoch: seg.blockEpoch,
				SlotOrPage: seg.slotIdx,
				BlockType:  seg.blockType,
				Valid:      true,
			}
		}
	}
	return items, hints
}

func skipHashes(hashes ...ItemKey) ItemTombstoneCheck {
	set := map[ItemKey]bool{}
	for _, h := range hashes {
		set[h] = true
	}
	return func(it *ColdItem) bool { return set[it.ItemIDHash] }
}

func decHint(s *ODirectFIFOWheelStore, h ColdLocHint) bool {
	return s.DecrementBlockLiveItems(h.BlockID, h.BlockEpoch, 1)
}

// a canceled item's decrement can run after PopFIFO skipped the item and its
// slot retired.  the decrement must not free the block while another slot in
// it still has an unread item.
func TestDecrementAfterSharedSlotRetireKeepsOtherSlot(t *testing.T) {
	s, _, _ := openTestStore(t, 9101, nil)
	ctx := context.Background()
	items, hints := sharedSlotFixture(t, s, []PointerHash{1, 2}, []int{2, 2})
	a1, c1, c2 := items[0][0], items[1][0], items[1][1]

	var got []ColdItem
	if _, err := s.PopFIFO(ctx, 1, 1, LaneNormal, 10, 0, skipHashes(a1.ItemIDHash), &got); err != nil {
		t.Fatalf("PopFIFO ptr 1: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("PopFIFO ptr 1: got %d items, want 1", len(got))
	}

	// the decrement for a1 runs after its slot retired.  c1 is then canceled.
	if decHint(s, hints[0][0]) {
		t.Fatalf("decrement for a1 freed the block")
	}
	if decHint(s, hints[1][0]) {
		t.Fatalf("decrement for c1 freed the block while c2 is unread")
	}

	got = nil
	if _, err := s.PopFIFO(ctx, 1, 2, LaneNormal, 10, 0, skipHashes(c1.ItemIDHash), &got); err != nil {
		t.Fatalf("PopFIFO ptr 2: %v", err)
	}
	if len(got) != 1 || got[0].ItemIDHash != c2.ItemIDHash {
		t.Fatalf("PopFIFO ptr 2: got %d items, want c2", len(got))
	}
}

// a canceled item's decrement can run after a partial PopFIFO skipped the item
// while its slot stays live.  the decrement must not free the block while that
// slot still has an unread item.
func TestDecrementAfterPartialPopKeepsUnreadItem(t *testing.T) {
	s, _, _ := openTestStore(t, 9102, nil)
	ctx := context.Background()
	items, hints := sharedSlotFixture(t, s, []PointerHash{1, 2}, []int{3, 1})
	x1, x2, x3 := items[0][0], items[0][1], items[0][2]

	var got []ColdItem
	if _, err := s.PopFIFO(ctx, 1, 1, LaneNormal, 1, 0, skipHashes(x1.ItemIDHash), &got); err != nil {
		t.Fatalf("PopFIFO ptr 1: %v", err)
	}
	if len(got) != 1 || got[0].ItemIDHash != x2.ItemIDHash {
		t.Fatalf("PopFIFO ptr 1: got %d items, want x2", len(got))
	}

	// the decrement for x1 runs after the partial pop.  y1 is then canceled.
	if decHint(s, hints[0][0]) {
		t.Fatalf("decrement for x1 freed the block while x3 is unread")
	}
	if decHint(s, hints[1][0]) {
		t.Fatalf("decrement for y1 freed the block while x3 is unread")
	}

	got = nil
	if _, err := s.PopFIFO(ctx, 1, 1, LaneNormal, 10, 0, nil, &got); err != nil {
		t.Fatalf("PopFIFO ptr 1: %v", err)
	}
	if len(got) != 1 || got[0].ItemIDHash != x3.ItemIDHash {
		t.Fatalf("PopFIFO ptr 1: got %d items, want x3", len(got))
	}
}

// a deferred DecrementBlockLiveItems for an item whose slot was already dropped
// by DropPointerFIFO must not free the shared 0x11 block while another pointer's
// slot still has an unread item.
func TestDecrementAfterDropPointerFIFOKeepsOtherSlot(t *testing.T) {
	s, _, _ := openTestStore(t, 9103, nil)
	ctx := context.Background()
	items, hints := sharedSlotFixture(t, s, []PointerHash{1, 2}, []int{2, 2})
	c1, c2 := items[1][0], items[1][1]

	if _, err := s.DropPointerFIFO(1, 1, math.MaxUint64); err != nil {
		t.Fatalf("DropPointerFIFO ptr 1: %v", err)
	}
	// Deferred decrements for ptr 1 arrive after DropPointerFIFO retired slot 0,
	// followed by a real cancel of c1 in slot 1.
	if decHint(s, hints[0][0]) {
		t.Fatalf("deferred decrement 1 for dropped slot freed the block")
	}
	if decHint(s, hints[0][1]) {
		t.Fatalf("deferred decrement 2 for dropped slot freed the block")
	}
	if decHint(s, hints[1][0]) {
		t.Fatalf("decrement for c1 freed the block while c2 is unread")
	}

	var got []ColdItem
	if _, err := s.PopFIFO(ctx, 1, 2, LaneNormal, 10, 0, skipHashes(c1.ItemIDHash), &got); err != nil {
		t.Fatalf("PopFIFO ptr 2: %v", err)
	}
	if len(got) != 1 || got[0].ItemIDHash != c2.ItemIDHash {
		t.Fatalf("PopFIFO ptr 2: got %d items, want c2", len(got))
	}
}
