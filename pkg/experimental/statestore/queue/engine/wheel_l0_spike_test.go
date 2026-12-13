package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// assertL0WheelInvariants validates every internal invariant of l0Wheel:
//   - farFuture min-heap order by atMS and node consistency
//   - exact node slab (activeNodes, freeHead free-list, slot/pos back-references)
//   - exact w.index[id] -> nodeIdx consistency across slots, farFuture, and inTransit
//   - conservative slot minAtMS <= every entry in that slot (and MaxInt64 when empty)
//   - exact w.byPtrHead intrusive doubly-linked list integrity with no zero heads
//   - exact w.count and w.inTransitCount accounting
func assertL0WheelInvariants(t *testing.T, w *l0Wheel) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()

	seen := make(map[queue.ItemKey]queue.PointerKey, int(w.count))
	seenNodes := make(map[uint32]struct{}, int(w.count))

	// 1. Validate 60x1s slots.
	for s := 0; s < l0SlotCount; s++ {
		sl := &w.slots[s]
		if len(sl.entries) == 0 {
			if sl.minAtMS != math.MaxInt64 {
				t.Fatalf("empty slot %d has minAtMS=%d, want MaxInt64", s, sl.minAtMS)
			}
			if sl.bytes != 0 {
				t.Fatalf("empty slot %d has bytes=%d, want 0", s, sl.bytes)
			}
			continue
		}
		var wantBytes int64
		for i, nodeIdx := range sl.entries {
			if nodeIdx == 0 || int(nodeIdx) > len(w.nodes) {
				t.Fatalf("slot %d entry[%d] invalid nodeIdx=%d (len=%d)", s, i, nodeIdx, len(w.nodes))
			}
			nd := &w.nodes[nodeIdx-1]
			if !nd.active || int(nd.slot) != s || int(nd.pos) != i {
				t.Fatalf("slot %d entry[%d] node %d mismatch: active=%v slot=%d pos=%d",
					s, i, nodeIdx, nd.active, nd.slot, nd.pos)
			}
			ent := nd.entry
			id := ent.Entry.ItemIDHash
			if ent.Entry.AtMS < sl.minAtMS {
				t.Fatalf("slot %d entry[%d] AtMS=%d < slot.minAtMS=%d (conservative lower bound violated)",
					s, i, ent.Entry.AtMS, sl.minAtMS)
			}
			gotIdx, ok := w.index[id]
			if !ok || gotIdx != nodeIdx {
				t.Fatalf("slot %d entry[%d] index mismatch: got (%d, ok=%v), want %d",
					s, i, gotIdx, ok, nodeIdx)
			}
			if _, dup := seen[id]; dup {
				t.Fatalf("duplicate item %x found in slot %d", id, s)
			}
			seen[id] = ent.Pointer
			seenNodes[nodeIdx] = struct{}{}
			wantBytes += int64(ent.Entry.EncodedLen) + 64
		}
		if sl.bytes != wantBytes {
			t.Fatalf("slot %d bytes=%d, want %d", s, sl.bytes, wantBytes)
		}
	}

	// 2. Validate farFuture min-heap property + index consistency.
	for i, ref := range w.farFuture {
		if ref.nodeIdx == 0 || int(ref.nodeIdx) > len(w.nodes) {
			t.Fatalf("farFuture[%d] invalid nodeIdx=%d (len=%d)", i, ref.nodeIdx, len(w.nodes))
		}
		nd := &w.nodes[ref.nodeIdx-1]
		if !nd.active || nd.slot != l0IndexFarFuture || int(nd.pos) != i {
			t.Fatalf("farFuture[%d] node %d mismatch: active=%v slot=%d pos=%d",
				i, ref.nodeIdx, nd.active, nd.slot, nd.pos)
		}
		if ref.atMS != nd.entry.Entry.AtMS {
			t.Fatalf("farFuture[%d] atMS=%d != node AtMS=%d", i, ref.atMS, nd.entry.Entry.AtMS)
		}
		if i > 0 {
			p := (i - 1) / 2
			if w.farFuture[p].atMS > ref.atMS {
				t.Fatalf("farFuture heap property violated: parent[%d].atMS=%d > child[%d].atMS=%d",
					p, w.farFuture[p].atMS, i, ref.atMS)
			}
		}
		ent := nd.entry
		id := ent.Entry.ItemIDHash
		gotIdx, ok := w.index[id]
		if !ok || gotIdx != ref.nodeIdx {
			t.Fatalf("farFuture[%d] index mismatch: got (%d, ok=%v), want %d",
				i, gotIdx, ok, ref.nodeIdx)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate item %x found in farFuture[%d]", id, i)
		}
		seen[id] = ent.Pointer
		seenNodes[ref.nodeIdx] = struct{}{}
	}

	// 3. Validate inTransit nodes and overall node slab active/free accounting.
	inTransitSeen := 0
	activeCount := 0
	for i := range w.nodes {
		nodeIdx := uint32(i + 1)
		nd := &w.nodes[i]
		if !nd.active {
			continue
		}
		activeCount++
		if nd.slot == l0IndexInTransit {
			inTransitSeen++
			id := nd.entry.Entry.ItemIDHash
			gotIdx, ok := w.index[id]
			if !ok || gotIdx != nodeIdx {
				t.Fatalf("inTransit node %d index mismatch: got (%d, ok=%v)", nodeIdx, gotIdx, ok)
			}
			if _, dup := seen[id]; dup {
				t.Fatalf("duplicate item %x found in inTransit", id)
			}
			seen[id] = nd.entry.Pointer
			seenNodes[nodeIdx] = struct{}{}
		} else if _, ok := seenNodes[nodeIdx]; !ok {
			t.Fatalf("active node %d (slot=%d pos=%d) not found in slots/farFuture/inTransit",
				nodeIdx, nd.slot, nd.pos)
		}
	}
	if inTransitSeen != w.inTransitCount {
		t.Fatalf("inTransitCount=%d != actual inTransit nodes %d", w.inTransitCount, inTransitSeen)
	}
	if activeCount != w.activeNodes {
		t.Fatalf("activeNodes=%d != actual active nodes %d", w.activeNodes, activeCount)
	}

	// Validate free list has no cycles and covers all inactive nodes.
	freeSeen := make(map[uint32]struct{}, len(w.nodes)-activeCount)
	for cur := w.freeHead; cur != 0; {
		if int(cur) > len(w.nodes) {
			t.Fatalf("free list nodeIdx=%d out of bounds (len=%d)", cur, len(w.nodes))
		}
		if _, dup := freeSeen[cur]; dup {
			t.Fatalf("cycle in free list at nodeIdx=%d", cur)
		}
		if w.nodes[cur-1].active {
			t.Fatalf("active node %d present on free list", cur)
		}
		freeSeen[cur] = struct{}{}
		cur = w.nodes[cur-1].nextFree
	}
	if len(freeSeen)+activeCount != len(w.nodes) {
		t.Fatalf("freeSeen(%d) + active(%d) != len(nodes)(%d)", len(freeSeen), activeCount, len(w.nodes))
	}

	// 4. Validate w.count, w.index, and w.byPtrHead doubly-linked list completeness.
	if int64(len(seen)) != w.count {
		t.Fatalf("w.count=%d != total stored items %d", w.count, len(seen))
	}
	if len(w.index) != len(seen) {
		t.Fatalf("len(w.index)=%d != total stored items %d", len(w.index), len(seen))
	}
	byPtrCount := 0
	for ptr, head := range w.byPtrHead {
		if head == 0 {
			t.Fatalf("zero head left behind in byPtrHead for pointer %+v", ptr)
		}
		var prev uint32
		for cur := head; cur != 0; {
			if int(cur) > len(w.nodes) {
				t.Fatalf("byPtrHead[%+v] nodeIdx=%d out of bounds", ptr, cur)
			}
			nd := &w.nodes[cur-1]
			if !nd.active {
				t.Fatalf("byPtrHead[%+v] links inactive node %d", ptr, cur)
			}
			if nd.ptrPrev != prev {
				t.Fatalf("byPtrHead[%+v] node %d ptrPrev=%d, want %d", ptr, cur, nd.ptrPrev, prev)
			}
			id := nd.entry.Entry.ItemIDHash
			wantPtr, ok := seen[id]
			if !ok {
				t.Fatalf("byPtrHead[%+v] contains unknown item %x", ptr, id)
			}
			if wantPtr != ptr {
				t.Fatalf("byPtrHead mismatch for %x: in %+v, stored under %+v", id, ptr, wantPtr)
			}
			byPtrCount++
			if byPtrCount > len(seen) {
				t.Fatalf("cycle detected in byPtrHead[%+v]", ptr)
			}
			prev = cur
			cur = nd.ptrNext
		}
	}
	if byPtrCount != len(seen) {
		t.Fatalf("byPtrHead total=%d != stored items %d", byPtrCount, len(seen))
	}
}

func testL0ItemKey(n uint64) queue.ItemKey {
	var k queue.ItemKey
	k[0] = byte(n)
	k[1] = byte(n >> 8)
	k[2] = byte(n >> 16)
	k[3] = byte(n >> 24)
	k[4] = byte(n >> 32)
	k[5] = byte(n >> 40)
	k[6] = byte(n >> 48)
	k[7] = byte(n >> 56)
	return k
}

func TestL0FarFutureHeapInvariants(t *testing.T) {
	// Use a small slotMaxBytes so slot overflow into farFuture is also exercised.
	w := newL0Wheel(512, DefaultMaxParkTTLMS)
	assertL0WheelInvariants(t, w)

	const baseMS int64 = 1_700_000_000_000
	rng := rand.New(rand.NewSource(42))

	// 1. Add 200 items into farFuture with mixed ascending/descending/random AtMS.
	for i := uint64(1); i <= 200; i++ {
		ptr := makePtr(1, 0, 1+(i%16))
		atMS := baseMS + 100_000 + int64(rng.Intn(500_000))
		added, overflowed := w.Add(ptr, hotEntry{
			AtMS:       atMS,
			ItemIDHash: testL0ItemKey(i),
			EncodedLen: 64,
			EnqueueLSN: i,
		}, true)
		if !added || !overflowed {
			t.Fatalf("Add(%d) = (%v, %v), want (true, true)", i, added, overflowed)
		}
	}
	assertL0WheelInvariants(t, w)

	// 2. Remove head (pos 0), middle (forcing both siftDown and siftUp), and tail.
	w.mu.Lock()
	headID := w.nodes[w.farFuture[0].nodeIdx-1].entry.Entry.ItemIDHash
	midID := w.nodes[w.farFuture[len(w.farFuture)/2].nodeIdx-1].entry.Entry.ItemIDHash
	tailID := w.nodes[w.farFuture[len(w.farFuture)-1].nodeIdx-1].entry.Entry.ItemIDHash
	w.mu.Unlock()

	for _, id := range []queue.ItemKey{headID, midID, tailID} {
		if _, ok := w.Remove(id); !ok {
			t.Fatalf("Remove(%x) returned false", id)
		}
		assertL0WheelInvariants(t, w)
	}

	// Construct an explicit siftUp-on-middle-removal scenario in farFuture:
	// Smallest items on right subtree, larger item at left child, removing a deep
	// right-ish node or left-subtree node where last element < parent(pos).
	wUp := newL0Wheel(DefaultL0SlotMaxBytes, DefaultMaxParkTTLMS)
	// Heap values: [10, 50, 20, 60, 70, 25, 30]
	// Removing index 3 (60) moves last (30) into index 3, whose parent is index 1 (50) -> must siftUp!
	vals := []int64{10, 50, 20, 60, 70, 25, 30}
	for i, v := range vals {
		wUp.Add(makePtr(1, 0, 1), hotEntry{
			AtMS:       baseMS + v*1000,
			ItemIDHash: testL0ItemKey(uint64(i + 1)),
			EncodedLen: 32,
		}, true)
	}
	assertL0WheelInvariants(t, wUp)
	if _, ok := wUp.Remove(testL0ItemKey(4)); !ok { // 60
		t.Fatalf("Remove(60) failed")
	}
	assertL0WheelInvariants(t, wUp)

	// 3. RemoveByPointer from farFuture.
	ptrToDrop := makePtr(1, 0, 3)
	removedByPtr := w.RemoveByPointer(ptrToDrop)
	if len(removedByPtr) == 0 {
		t.Fatalf("expected non-empty RemoveByPointer")
	}
	assertL0WheelInvariants(t, w)

	// 4. RemoveMatching across both slots and farFuture.
	for i := uint64(201); i <= 260; i++ {
		ptr := makePtr(1, 0, 1+(i%8))
		atMS := baseMS + 10_000 + int64((i%30)*1000)
		w.Add(ptr, hotEntry{
			AtMS:       atMS,
			ItemIDHash: testL0ItemKey(i),
			EncodedLen: 64,
			EnqueueLSN: i,
		}, false)
	}
	assertL0WheelInvariants(t, w)
	_ = w.RemoveMatching(func(ent l0Entry) bool {
		return ent.Entry.EnqueueLSN%5 == 0
	})
	assertL0WheelInvariants(t, w)

	// 5. CollectSpillableFuture + PutBackInTransit.
	spilled := w.CollectSpillableFuture(25, 1000)
	if len(spilled) != 25 {
		t.Fatalf("CollectSpillableFuture got %d, want 25", len(spilled))
	}
	assertL0WheelInvariants(t, w)
	for i, ent := range spilled {
		if i%2 == 0 {
			if !w.PutBackInTransit(ent) {
				t.Fatalf("PutBackInTransit(%d) returned false", i)
			}
		} else {
			if _, ok := w.TakeInTransit(ent.Entry.ItemIDHash); !ok {
				t.Fatalf("TakeInTransit(%d) returned false", i)
			}
		}
	}
	assertL0WheelInvariants(t, w)

	// 6. CollectDueL0Limit pops farFuture entries in non-decreasing AtMS order
	// when slots are not due, and respects maxItems.
	w2 := newL0Wheel(DefaultL0SlotMaxBytes, DefaultMaxParkTTLMS)
	for i := uint64(1); i <= 100; i++ {
		w2.Add(makePtr(2, 0, 1+(i%4)), hotEntry{
			AtMS:       baseMS + 100_000 + int64(rng.Intn(10_000)),
			ItemIDHash: testL0ItemKey(i),
			EncodedLen: 32,
		}, true)
	}
	assertL0WheelInvariants(t, w2)

	due1 := w2.CollectDueL0Limit(baseMS+120_000, 35)
	if len(due1) != 35 {
		t.Fatalf("CollectDueL0Limit(35) got %d, want 35", len(due1))
	}
	for i := 1; i < len(due1); i++ {
		if due1[i].Entry.AtMS < due1[i-1].Entry.AtMS {
			t.Fatalf("farFuture pop order not monotonic at %d: %d < %d", i, due1[i].Entry.AtMS, due1[i-1].Entry.AtMS)
		}
	}
	assertL0WheelInvariants(t, w2)

	// Put back half of due1 via PutBackInTransitToL0Batch and claim the other half via TakeInTransitBatch.
	ids := make([]queue.ItemKey, 0, 20)
	for i := 0; i < 15; i++ {
		ids = append(ids, due1[i].Entry.ItemIDHash)
	}
	// Include a non-existent ID to verify TakeInTransitBatch skips absent/canceled entries.
	ids = append(ids, testL0ItemKey(999_999))
	claimed := w2.TakeInTransitBatch(ids, nil)
	if len(claimed) != 15 {
		t.Fatalf("TakeInTransitBatch got %d, want 15", len(claimed))
	}
	returned := w2.PutBackInTransitToL0Batch(due1[15:])
	if returned != 20 {
		t.Fatalf("PutBackInTransitToL0Batch returned %d, want 20", returned)
	}
	// Calling PutBackInTransitToL0 again on already-returned items must be a no-op.
	if w2.PutBackInTransitToL0(due1[15]) {
		t.Fatalf("PutBackInTransitToL0 on non-inTransit entry returned true")
	}
	assertL0WheelInvariants(t, w2)

	// Drain all remaining 85 items.
	dueRest := w2.CollectDueL0Limit(baseMS+200_000, 0)
	if len(dueRest) != 85 {
		t.Fatalf("expected 85 remaining due items, got %d", len(dueRest))
	}
	for i := 1; i < len(dueRest); i++ {
		if dueRest[i].Entry.AtMS < dueRest[i-1].Entry.AtMS {
			t.Fatalf("farFuture drain order not monotonic at %d: %d < %d", i, dueRest[i].Entry.AtMS, dueRest[i-1].Entry.AtMS)
		}
	}
	assertL0WheelInvariants(t, w2)

	// 7. Randomized fuzz of 1,000 mixed operations verifying invariants throughout.
	wFuzz := newL0Wheel(1024, DefaultMaxParkTTLMS)
	var nextID uint64 = 1
	liveIDs := make([]queue.ItemKey, 0, 256)
	var inTransitPool []l0Entry

	for step := 0; step < 1000; step++ {
		op := rng.Intn(100)
		switch {
		case op < 45: // Add (mix of slot and farFuture)
			id := testL0ItemKey(nextID)
			nextID++
			ptr := makePtr(3, 0, 1+uint64(rng.Intn(12)))
			ff := rng.Intn(2) == 0
			atMS := baseMS + 10_000 + int64(rng.Intn(120_000))
			if added, _ := wFuzz.Add(ptr, hotEntry{
				AtMS:       atMS,
				ItemIDHash: id,
				EncodedLen: uint32(32 + rng.Intn(96)),
				EnqueueLSN: nextID,
			}, ff); added {
				liveIDs = append(liveIDs, id)
			}
		case op < 60 && len(liveIDs) > 0: // Remove random live ID
			idx := rng.Intn(len(liveIDs))
			id := liveIDs[idx]
			liveIDs[idx] = liveIDs[len(liveIDs)-1]
			liveIDs = liveIDs[:len(liveIDs)-1]
			wFuzz.Remove(id)
		case op < 70: // CollectDueL0Limit
			horizon := baseMS + 10_000 + int64(rng.Intn(120_000))
			limit := rng.Intn(10)
			got := wFuzz.CollectDueL0Limit(horizon, limit)
			inTransitPool = append(inTransitPool, got...)
		case op < 80 && len(inTransitPool) > 0: // TakeInTransitBatch or PutBackInTransitToL0
			n := 1 + rng.Intn(min(5, len(inTransitPool)))
			batch := inTransitPool[:n]
			inTransitPool = inTransitPool[n:]
			if rng.Intn(2) == 0 {
				var batchIDs []queue.ItemKey
				for _, e := range batch {
					batchIDs = append(batchIDs, e.Entry.ItemIDHash)
				}
				wFuzz.TakeInTransitBatch(batchIDs, nil)
			} else {
				wFuzz.PutBackInTransitToL0Batch(batch)
			}
		case op < 88: // CollectSpillableFuture
			got := wFuzz.CollectSpillableFuture(5, nextID)
			for _, e := range got {
				if rng.Intn(2) == 0 {
					wFuzz.PutBackInTransit(e)
				} else {
					inTransitPool = append(inTransitPool, e)
				}
			}
		case op < 94: // RemoveByPointer
			ptr := makePtr(3, 0, 1+uint64(rng.Intn(12)))
			wFuzz.RemoveByPointer(ptr)
		default: // RemoveMatching
			mod := uint64(2 + rng.Intn(7))
			wFuzz.RemoveMatching(func(ent l0Entry) bool {
				return ent.Entry.EnqueueLSN%mod == 0
			})
		}
		if step%25 == 0 {
			assertL0WheelInvariants(t, wFuzz)
		}
	}
	assertL0WheelInvariants(t, wFuzz)
}

func TestL0SlotMinAtMSSkipAndRecompute(t *testing.T) {
	w := newL0Wheel(DefaultL0SlotMaxBytes, DefaultMaxParkTTLMS)
	const baseMS int64 = 1_700_000_000_000

	// Pick a single 1s slot (baseMS + 20_000 -> second 20).
	slotBase := baseMS + 20_000
	slotIdx := l0SlotIndex(slotBase)
	ptr := makePtr(4, 0, 1)

	// Insert three items into the same slot at +20.1s, +20.5s, +20.9s.
	id1 := testL0ItemKey(1)
	id2 := testL0ItemKey(2)
	id3 := testL0ItemKey(3)
	w.Add(ptr, hotEntry{AtMS: slotBase + 500, ItemIDHash: id2, EncodedLen: 32}, false)
	w.Add(ptr, hotEntry{AtMS: slotBase + 100, ItemIDHash: id1, EncodedLen: 32}, false)
	w.Add(ptr, hotEntry{AtMS: slotBase + 900, ItemIDHash: id3, EncodedLen: 32}, false)

	w.mu.Lock()
	if got := w.slots[slotIdx].minAtMS; got != slotBase+100 {
		w.mu.Unlock()
		t.Fatalf("slot minAtMS=%d, want %d", got, slotBase+100)
	}
	w.mu.Unlock()

	// Horizon before minAtMS skips in O(1).
	if due := w.CollectDueL0Limit(slotBase+99, 0); len(due) != 0 {
		t.Fatalf("expected 0 due before minAtMS, got %d", len(due))
	}

	// Remove the minimum item (id1). minAtMS remains conservative (slotBase+100 <= slotBase+500).
	if _, ok := w.Remove(id1); !ok {
		t.Fatalf("Remove(id1) failed")
	}
	assertL0WheelInvariants(t, w)

	// CollectDueL0Limit at slotBase+200 sees stale minAtMS (slotBase+100 <= slotBase+200),
	// scans the slot, collects 0 items, and tightens minAtMS to slotBase+500!
	if due := w.CollectDueL0Limit(slotBase+200, 0); len(due) != 0 {
		t.Fatalf("expected 0 due at +200ms after id1 removed, got %d", len(due))
	}
	w.mu.Lock()
	if got := w.slots[slotIdx].minAtMS; got != slotBase+500 {
		w.mu.Unlock()
		t.Fatalf("expected minAtMS tightened to %d, got %d", slotBase+500, got)
	}
	w.mu.Unlock()
	assertL0WheelInvariants(t, w)

	// Now clear and test mid-slot stopping with CollectDueL0Limit.
	w.Clear()
	assertL0WheelInvariants(t, w)

	// 100 due items (slotBase+100..slotBase+199) + 10 non-due items (slotBase+800..slotBase+809) in the same slot.
	for i := 0; i < 100; i++ {
		w.Add(ptr, hotEntry{AtMS: slotBase + 100 + int64(i), ItemIDHash: testL0ItemKey(uint64(1000 + i)), EncodedLen: 32}, false)
	}
	for i := 0; i < 10; i++ {
		w.Add(ptr, hotEntry{AtMS: slotBase + 800 + int64(i), ItemIDHash: testL0ItemKey(uint64(2000 + i)), EncodedLen: 32}, false)
	}
	assertL0WheelInvariants(t, w)

	horizon := slotBase + 500
	var totalDue int
	expectedBatches := []int{30, 30, 30, 10, 0}
	for step, want := range expectedBatches {
		got := w.CollectDueL0Limit(horizon, 30)
		if len(got) != want {
			t.Fatalf("step %d: CollectDueL0Limit(30) got %d, want %d", step, len(got), want)
		}
		for _, ent := range got {
			if ent.Entry.AtMS > horizon {
				t.Fatalf("collected non-due entry AtMS=%d > horizon=%d", ent.Entry.AtMS, horizon)
			}
			w.TakeInTransit(ent.Entry.ItemIDHash)
		}
		totalDue += len(got)
		assertL0WheelInvariants(t, w)
	}
	if totalDue != 100 {
		t.Fatalf("totalDue=%d, want 100", totalDue)
	}

	// After draining all 100 due entries, minAtMS must be tightened to slotBase+800!
	w.mu.Lock()
	if got := w.slots[slotIdx].minAtMS; got != slotBase+800 {
		w.mu.Unlock()
		t.Fatalf("after draining due entries, slot minAtMS=%d, want %d", got, slotBase+800)
	}
	w.mu.Unlock()

	// Remove remaining 10 items; empty slot must reset minAtMS to MaxInt64.
	for i := 0; i < 10; i++ {
		w.Remove(testL0ItemKey(uint64(2000 + i)))
	}
	assertL0WheelInvariants(t, w)
}

type countingReadyObserver struct {
	mu           sync.Mutex
	readyEvents  int
	emptyEvents  int
	parkedEvents int
}

func (o *countingReadyObserver) OnPointerReady(ptr queue.PointerKey, minAtMS int64, count int64) {
	o.mu.Lock()
	o.readyEvents++
	o.mu.Unlock()
}

func (o *countingReadyObserver) OnPointerEmpty(ptr queue.PointerKey) {
	o.mu.Lock()
	o.emptyEvents++
	o.mu.Unlock()
}

func (o *countingReadyObserver) OnPointerParked(ptr queue.PointerKey, wakeAtMS int64) {
	o.mu.Lock()
	o.parkedEvents++
	o.mu.Unlock()
}

func TestPromoteDue_BoundedL0BatchDrain(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	log := NewLocalLog()
	obs := &countingReadyObserver{}
	tbl, err := NewTable(TableOptions{
		VShard:   1,
		Log:      log,
		Clock:    clk,
		MaxKHot:  256,
		Observer: obs,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	const (
		totalItems = 10_000
		numPtrs    = 200
	)
	baseMS := clk.NowMS()
	ptrs := make([]queue.PointerKey, numPtrs)
	for i := 0; i < numPtrs; i++ {
		ptrs[i] = makePtr(1, 0, uint64(i+1))
	}

	// Enqueue 10,000 items into L0 (mix of 1s wheel slots and farFuture > 60s).
	for i := 0; i < totalItems; i++ {
		ptr := ptrs[i%numPtrs]
		atMS := baseMS + 15_000 + int64(i%40_000)
		if i%5 == 0 {
			atMS = baseMS + 90_000 + int64(i%30_000) // farFuture heap
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: makeGroupIDWithTS(baseMS, uint64(i+1)),
			ItemID:  []byte(fmt.Sprintf("bounded-l0-%d", i)),
			AtMS:    atMS,
			Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	st0 := tbl.Stats()
	if st0.L0ItemCount != totalItems || st0.HotItemCount != 0 || st0.BacklogSize != totalItems {
		t.Fatalf("initial stats mismatch: %+v", st0)
	}

	// Advance clock so all 10,000 items are due.
	clk.Advance(3 * time.Minute)
	nowMS := clk.NowMS()

	// Drain in bounded calls of 4096, 4096, 1808, 0.
	wantBatches := []int{DefaultMaxL0PromoteBatch, DefaultMaxL0PromoteBatch, totalItems - 2*DefaultMaxL0PromoteBatch, 0}
	var promotedSoFar int64
	for callIdx, want := range wantBatches {
		got, err := tbl.PromoteDue(ctx, nowMS)
		if err != nil {
			t.Fatalf("PromoteDue call %d: %v", callIdx, err)
		}
		if got != want {
			t.Fatalf("PromoteDue call %d promoted=%d, want %d", callIdx, got, want)
		}
		promotedSoFar += int64(got)
		st := tbl.Stats()
		if st.HotItemCount != promotedSoFar || st.L0ItemCount != totalItems-promotedSoFar || st.BacklogSize != totalItems {
			t.Fatalf("after call %d stats mismatch: %+v (promotedSoFar=%d)", callIdx, st, promotedSoFar)
		}
		assertL0WheelInvariants(t, tbl.l0)
	}

	stAfter := tbl.Stats()
	if stAfter.ReadyPointerCount != numPtrs {
		t.Fatalf("ReadyPointerCount=%d, want %d", stAfter.ReadyPointerCount, numPtrs)
	}
	// Stripe-batched readiness deduplication should emit far fewer ready events than totalItems.
	obs.mu.Lock()
	readyEvs := obs.readyEvents
	obs.mu.Unlock()
	if readyEvs == 0 || readyEvs > numPtrs*4 {
		t.Fatalf("expected deduplicated ready events (<= %d), got %d", numPtrs*4, readyEvs)
	}

	// Claim and ack all 10,000 items across all 200 pointers.
	claimedTotal := 0
	for _, ptr := range ptrs {
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   64,
				LeaseTTLMS: 30_000,
			})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
				}); err != nil {
					t.Fatalf("AckLease: %v", err)
				}
				claimedTotal++
			}
		}
	}
	if claimedTotal != totalItems {
		t.Fatalf("claimedTotal=%d, want %d", claimedTotal, totalItems)
	}
	stEnd := tbl.Stats()
	if stEnd.BacklogSize != 0 || stEnd.HotItemCount != 0 || stEnd.L0ItemCount != 0 || stEnd.ReadyPointerCount != 0 || stEnd.AllocatedHotChunks != 0 {
		t.Fatalf("expected clean zero stats after drain, got %+v", stEnd)
	}
}

func TestPromoteDue_ContextCancelReturnsInTransitToL0(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:  2,
		Log:     log,
		Clock:   clk,
		MaxKHot: 256,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	const totalItems = 1000
	baseMS := clk.NowMS()
	for i := 0; i < totalItems; i++ {
		atMS := baseMS + 15_000 + int64(i%10_000)
		if i%3 == 0 {
			atMS = baseMS + 90_000 + int64(i%10_000)
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: makePtr(2, 0, uint64(1+(i%64))),
			GroupID: makeGroupIDWithTS(baseMS, uint64(i+1)),
			ItemID:  []byte(fmt.Sprintf("cancel-ctx-%d", i)),
			AtMS:    atMS,
			Payload: []byte("x"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	clk.Advance(3 * time.Minute)
	nowMS := clk.NowMS()

	// Cancel ctx inside queue.l0.after_detach so PromoteDue detaches all 1000
	// items and must return every single one back to L0 without stranding any
	// in inTransit!
	cancelCtx, cancel := context.WithCancel(ctx)
	var hooked atomic.Bool
	sim.SetPointHook(func(point string) {
		if point == "queue.l0.after_detach" && hooked.CompareAndSwap(false, true) {
			cancel()
		}
	})
	promoted, err := tbl.PromoteDue(cancelCtx, nowMS)
	sim.SetPointHook(nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v (promoted=%d)", err, promoted)
	}
	if promoted != 0 || !hooked.Load() {
		t.Fatalf("expected 0 promoted and hook fired, got promoted=%d hooked=%v", promoted, hooked.Load())
	}

	// Verify 0 items stranded in inTransit and all 1000 remain in L0.
	tbl.l0.mu.Lock()
	inTransitLen := tbl.l0.inTransitCount
	tbl.l0.mu.Unlock()
	if inTransitLen != 0 {
		t.Fatalf("expected 0 inTransit after ctx cancel, got %d", inTransitLen)
	}
	assertL0WheelInvariants(t, tbl.l0)
	if st := tbl.Stats(); st.L0ItemCount != totalItems || st.HotItemCount != 0 {
		t.Fatalf("unexpected stats after ctx cancel: %+v", st)
	}

	// Retry PromoteDue with live ctx: all 1000 promote cleanly.
	promoted2, err := tbl.PromoteDue(ctx, nowMS)
	if err != nil || promoted2 != totalItems {
		t.Fatalf("retry PromoteDue: promoted=%d err=%v, want %d", promoted2, err, totalItems)
	}
	if st := tbl.Stats(); st.L0ItemCount != 0 || st.HotItemCount != totalItems || st.BacklogSize != totalItems {
		t.Fatalf("unexpected stats after retry PromoteDue: %+v", st)
	}
}

func TestPromoteDue_BatchedL0ConcurrentCancelAndBuggify(t *testing.T) {
	t.Run("buggify_after_detach_mixed_cancel_item_and_pointer", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:  3,
			Log:     log,
			Clock:   clk,
			MaxKHot: 256,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		const (
			numPtrs        = 12
			itemsPerPtr    = 50
			totalItems     = numPtrs * itemsPerPtr
			cancelPtrCount = 2
		)
		baseMS := clk.NowMS()
		ptrs := make([]queue.PointerKey, numPtrs)
		type itemRec struct {
			ptr  queue.PointerKey
			gid  [16]byte
			hash queue.ItemKey
		}
		var cancelItems []itemRec
		for p := 0; p < numPtrs; p++ {
			ptrs[p] = makePtr(3, 0, uint64(p+1))
			for j := 0; j < itemsPerPtr; j++ {
				gid := makeGroupIDWithTS(baseMS, uint64(p*itemsPerPtr+j+1))
				idBytes := []byte(fmt.Sprintf("buggify-%d-%d", p, j))
				atMS := baseMS + 15_000 + int64((j%20)*1000)
				if j%4 == 0 {
					atMS = baseMS + 90_000 + int64(j*100) // farFuture
				}
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptrs[p],
					GroupID: gid,
					ItemID:  idBytes,
					AtMS:    atMS,
					Payload: []byte("payload"),
				}); err != nil {
					t.Fatalf("Enqueue: %v", err)
				}
				// Schedule first 10 items of each non-canceled pointer for CancelItem.
				if p >= cancelPtrCount && j < 10 {
					cancelItems = append(cancelItems, itemRec{
						ptr:  ptrs[p],
						gid:  gid,
						hash: queue.HashItemID(idBytes),
					})
				}
			}
		}

		clk.Advance(3 * time.Minute)
		nowMS := clk.NowMS()

		var hookFired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.l0.after_detach" && hookFired.CompareAndSwap(false, true) {
				for p := 0; p < cancelPtrCount; p++ {
					if err := tbl.CancelPointer(ctx, ptrs[p]); err != nil {
						t.Errorf("CancelPointer %d: %v", p, err)
					}
				}
				for _, rec := range cancelItems {
					if err := tbl.CancelItem(ctx, queue.CancelItemReq{
						Pointer:    rec.ptr,
						ItemIDHash: rec.hash,
						GroupID:    rec.gid,
					}); err != nil {
						t.Errorf("CancelItem %x: %v", rec.hash, err)
					}
				}
			}
		})
		promoted, err := tbl.PromoteDue(ctx, nowMS)
		sim.SetPointHook(nil)
		if err != nil || !hookFired.Load() {
			t.Fatalf("PromoteDue: promoted=%d hookFired=%v err=%v", promoted, hookFired.Load(), err)
		}

		wantLive := totalItems - cancelPtrCount*itemsPerPtr - len(cancelItems)
		if promoted != wantLive {
			t.Fatalf("promoted=%d, want %d", promoted, wantLive)
		}
		st := tbl.Stats()
		if st.L0ItemCount != 0 || st.HotItemCount != int64(wantLive) || st.BacklogSize != int64(wantLive) {
			t.Fatalf("unexpected stats after buggify promote: %+v (wantLive=%d)", st, wantLive)
		}
		assertL0WheelInvariants(t, tbl.l0)

		// Drain and ack all remaining items.
		claimed := 0
		for _, ptr := range ptrs {
			for {
				resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   64,
					LeaseTTLMS: 30_000,
				})
				if err != nil {
					t.Fatalf("ClaimBatch: %v", err)
				}
				if len(resp.Items) == 0 {
					break
				}
				for _, it := range resp.Items {
					if err := tbl.AckLease(ctx, queue.AckLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
					}); err != nil {
						t.Fatalf("AckLease: %v", err)
					}
					claimed++
				}
			}
		}
		if claimed != wantLive {
			t.Fatalf("claimed=%d, want %d", claimed, wantLive)
		}
		stEnd := tbl.Stats()
		if stEnd.BacklogSize != 0 || stEnd.HotItemCount != 0 || stEnd.L0ItemCount != 0 || stEnd.AllocatedHotChunks != 0 {
			t.Fatalf("expected clean zero state, got %+v", stEnd)
		}
	})

	t.Run("concurrent_race_promote_and_cancels", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:  4,
			Log:     log,
			Clock:   clk,
			MaxKHot: 256,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		const (
			numPtrs     = 64
			itemsPerPtr = 50
		)
		baseMS := clk.NowMS()
		ptrs := make([]queue.PointerKey, numPtrs)
		type itemRec struct {
			ptr  queue.PointerKey
			gid  [16]byte
			hash queue.ItemKey
		}
		var itemCancels []itemRec
		for p := 0; p < numPtrs; p++ {
			ptrs[p] = makePtr(4, 0, uint64(p+1))
			for j := 0; j < itemsPerPtr; j++ {
				gid := makeGroupIDWithTS(baseMS, uint64(p*itemsPerPtr+j+1))
				idBytes := []byte(fmt.Sprintf("race-%d-%d", p, j))
				atMS := baseMS + 12_000 + int64((j%30)*1000)
				if j%3 == 0 {
					atMS = baseMS + 90_000 + int64(j*100)
				}
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptrs[p],
					GroupID: gid,
					ItemID:  idBytes,
					AtMS:    atMS,
					Payload: []byte("r"),
				}); err != nil {
					t.Fatalf("Enqueue: %v", err)
				}
				if p%4 == 1 && j%2 == 0 {
					itemCancels = append(itemCancels, itemRec{
						ptr:  ptrs[p],
						gid:  gid,
						hash: queue.HashItemID(idBytes),
					})
				}
			}
		}

		clk.Advance(3 * time.Minute)
		nowMS := clk.NowMS()

		var wg sync.WaitGroup
		// 2 concurrent promoters.
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 10; i++ {
					if _, err := tbl.PromoteDue(ctx, nowMS); err != nil {
						t.Errorf("concurrent PromoteDue: %v", err)
					}
				}
			}()
		}
		// Concurrent CancelPointer on every 4th pointer.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := 0; p < numPtrs; p += 4 {
				if err := tbl.CancelPointer(ctx, ptrs[p]); err != nil {
					t.Errorf("concurrent CancelPointer %d: %v", p, err)
				}
			}
		}()
		// Concurrent CancelItem on subset of items.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, rec := range itemCancels {
				if err := tbl.CancelItem(ctx, queue.CancelItemReq{
					Pointer:    rec.ptr,
					ItemIDHash: rec.hash,
					GroupID:    rec.gid,
				}); err != nil {
					t.Errorf("concurrent CancelItem: %v", err)
				}
			}
		}()
		wg.Wait()

		// Final PromoteDue drain to quiescence.
		for {
			n, err := tbl.PromoteDue(ctx, nowMS)
			if err != nil {
				t.Fatalf("quiesce PromoteDue: %v", err)
			}
			if n == 0 {
				break
			}
		}
		assertL0WheelInvariants(t, tbl.l0)

		// Drain and ack everything still live.
		for _, ptr := range ptrs {
			for {
				resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   64,
					LeaseTTLMS: 30_000,
				})
				if err != nil {
					t.Fatalf("ClaimBatch: %v", err)
				}
				if len(resp.Items) == 0 {
					break
				}
				for _, it := range resp.Items {
					if err := tbl.AckLease(ctx, queue.AckLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
					}); err != nil {
						t.Fatalf("AckLease: %v", err)
					}
				}
			}
		}

		stEnd := tbl.Stats()
		if stEnd.BacklogSize != 0 || stEnd.HotItemCount != 0 || stEnd.L0ItemCount != 0 ||
			stEnd.ReadyPointerCount != 0 || stEnd.AllocatedHotChunks != 0 || tbl.l0.Len() != 0 {
			t.Fatalf("expected exact zero state after concurrent cancel+promote race, got stats=%+v l0Len=%d",
				stEnd, tbl.l0.Len())
		}
	})
}
