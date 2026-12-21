package desc

import (
	"encoding/binary"
	"errors"
	"math"
	"math/rand"
	"reflect"
	"runtime"
	"sort"
	"testing"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

func makeTestPtr(tenant, env, app, fn, bucket uint64) queue.PointerKey {
	var p queue.PointerKey
	binary.LittleEndian.PutUint64(p.Scope.L1[0:8], tenant)
	binary.LittleEndian.PutUint64(p.Scope.L2[0:8], env)
	binary.LittleEndian.PutUint64(p.Scope.L3[0:8], app)
	binary.LittleEndian.PutUint64(p.Scope.L4[0:8], fn)
	p.BucketVer = 1
	p.BucketID = bucket
	p.KeyHash = bucket*31 + tenant
	return p
}

func makeItemKey(id uint64) queue.ItemKey {
	var k queue.ItemKey
	binary.BigEndian.PutUint64(k[0:8], mix64(id^0x123456789abcdef0))
	binary.BigEndian.PutUint64(k[8:16], id)
	return k
}

func makeHotItem(atMS int64, id uint64, enqSeq uint64) HotItem {
	var g [16]byte
	binary.LittleEndian.PutUint64(g[0:8], id%17)
	return HotItem{
		AtMS:                atMS,
		EnqueueSeq:          enqSeq,
		PayloadRef:          id*10 + 1,
		ItemKey:             makeItemKey(id),
		GroupID:             g,
		Flags:               uint8(id & 0xFF),
		Attempt:             uint8(id % 5),
		ScavengeCount:       uint8(id % 3),
		ProvisionalExpiries: uint8(id % 2),
	}
}

func typeContainsPointer(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.UnsafePointer, reflect.Slice, reflect.Map,
		reflect.Chan, reflect.Func, reflect.Interface, reflect.String:
		return true
	case reflect.Array:
		return typeContainsPointer(t.Elem())
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if typeContainsPointer(t.Field(i).Type) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func assertNoPointers(t *testing.T, sample any) {
	t.Helper()
	rt := reflect.TypeOf(sample)
	if typeContainsPointer(rt) {
		t.Fatalf("type %s contains Go pointers; must be strictly pointer-free", rt)
	}
}

func TestDescriptorAndHotItemLayoutZeroPointers(t *testing.T) {
	if got := unsafe.Sizeof(Descriptor{}); got != 128 {
		t.Fatalf("unsafe.Sizeof(Descriptor{}) = %d, want 128", got)
	}
	if got := unsafe.Sizeof(HotItem{}); got != 72 {
		t.Fatalf("unsafe.Sizeof(HotItem{}) = %d, want 72", got)
	}
	if got := unsafe.Sizeof(descPage{}); got != 8192 {
		t.Fatalf("unsafe.Sizeof(descPage{}) = %d, want 8192 (64 * 128B)", got)
	}
	if got := unsafe.Sizeof(singletonPage{}); got != 64*72 {
		t.Fatalf("unsafe.Sizeof(singletonPage{}) = %d, want %d (64 * 72B)", got, 64*72)
	}
	if got := unsafe.Sizeof(smallChunk{}); got != 16*72 {
		t.Fatalf("unsafe.Sizeof(smallChunk{}) = %d, want %d (16 * 72B)", got, 16*72)
	}
	if got := unsafe.Sizeof(smallPage{}); got != 7*16*72 {
		t.Fatalf("unsafe.Sizeof(smallPage{}) = %d, want %d (7 * 1152B)", got, 7*16*72)
	}
	if got := unsafe.Sizeof(deepPage{}); got != 56*72 {
		t.Fatalf("unsafe.Sizeof(deepPage{}) = %d, want %d (56 * 72B)", got, 56*72)
	}
	if got := unsafe.Sizeof(deepByIDEntry{}); got != 16 {
		t.Fatalf("unsafe.Sizeof(deepByIDEntry{}) = %d, want 16", got)
	}
	if got := unsafe.Sizeof(indexSlot{}); got != 8 {
		t.Fatalf("unsafe.Sizeof(indexSlot{}) = %d, want 8", got)
	}
	if got := unsafe.Sizeof(scopeSlot{}); got != 72 {
		t.Fatalf("unsafe.Sizeof(scopeSlot{}) = %d, want 72", got)
	}
	if got := unsafe.Sizeof(scopePage{}); got != 64*72 {
		t.Fatalf("unsafe.Sizeof(scopePage{}) = %d, want %d", got, 64*72)
	}

	var sampleDesc Descriptor
	if got := unsafe.Sizeof(sampleDesc.readyEventSeq); got != 8 {
		t.Fatalf("readyEventSeq size = %d, want 8", got)
	}
	if got := unsafe.Sizeof(sampleDesc.evictPinCount); got != 4 {
		t.Fatalf("evictPinCount size = %d, want 4", got)
	}
	if got := unsafe.Sizeof(sampleDesc.flags); got != 2 {
		t.Fatalf("flags size = %d, want 2 (uint16)", got)
	}

	for _, sample := range []any{
		Descriptor{},
		descPage{},
		HotItem{},
		singletonPage{},
		smallChunk{},
		smallPage{},
		deepPage{},
		deepByIDEntry{},
		indexSlot{},
		scopeSlot{},
		scopePage{},
		SketchSide{},
		TelemetrySide{},
		LeaseSide{},
		ParkSide{},
		coldMetaSide{},
		EvictedColdMeta{},
	} {
		assertNoPointers(t, sample)
	}
}

func TestFiveStatesHysteresisAndDeterministicOrder(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(0)
	ptr := makeTestPtr(1, 2, 3, 4, 100)

	h, d, err := s.Create(ptr, seq.Next(3))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if d.State() != StateEmpty || d.HotLen() != 0 {
		t.Fatalf("initial state=%s hotLen=%d, want empty/0", d.State(), d.HotLen())
	}

	var expected []HotItem
	push := func(it HotItem) {
		t.Helper()
		if err := s.PushHot(h, it); err != nil {
			t.Fatalf("PushHot(%+v): %v", it, err)
		}
		expected = append(expected, it)
		sort.Slice(expected, func(i, j int) bool { return HotItemLess(expected[i], expected[j]) })
	}

	// Empty -> Singleton.
	item1 := makeHotItem(500, 1, 1)
	push(item1)
	if d.State() != StateSingleton || d.HotLen() != 1 {
		t.Fatalf("after 1 push: state=%s hotLen=%d", d.State(), d.HotLen())
	}
	if err := s.PushHot(h, item1); !errors.Is(err, ErrDuplicateItem) {
		t.Fatalf("duplicate in singleton: got %v, want ErrDuplicateItem", err)
	}

	// Singleton -> Small (2..16 items), including equal AtMS with unsorted ItemKeys.
	item2 := makeHotItem(500, 2, 2)
	push(item2)
	if d.State() != StateSmall || d.HotLen() != 2 {
		t.Fatalf("after 2 pushes: state=%s hotLen=%d", d.State(), d.HotLen())
	}
	if err := s.PushHot(h, item2); !errors.Is(err, ErrDuplicateItem) {
		t.Fatalf("duplicate in small: got %v, want ErrDuplicateItem", err)
	}
	for i := uint64(3); i <= 16; i++ {
		at := int64(400 + (i%3)*100)
		push(makeHotItem(at, i, i))
		if d.State() != StateSmall || d.HotLen() != uint32(i) {
			t.Fatalf("after %d pushes: state=%s hotLen=%d", i, d.State(), d.HotLen())
		}
	}
	if s.deepIdx.liveTables != 0 {
		t.Fatalf("expected 0 deep byID tables in StateSmall, got %d", s.deepIdx.liveTables)
	}

	// Small -> Deep (17th item up to 200 items, spanning multiple 64-item pages).
	for i := uint64(17); i <= 200; i++ {
		at := int64(200 + ((200-i)%17)*50)
		push(makeHotItem(at, i, i))
		if d.State() != StateDeep || d.HotLen() != uint32(i) {
			t.Fatalf("after %d pushes: state=%s hotLen=%d", i, d.State(), d.HotLen())
		}
	}
	if err := s.PushHot(h, expected[100]); !errors.Is(err, ErrDuplicateItem) {
		t.Fatalf("duplicate in deep: got %v, want ErrDuplicateItem", err)
	}

	// Attach cold state + cold floor while in Deep so draining all hot items
	// transitions Singleton -> ColdOnly with preserved ColdMinAtMS & ColdFloorMS.
	if err := s.SetColdState(h, 7, 9999, 42); err != nil {
		t.Fatal(err)
	}
	if err := s.SetColdFloorMS(h, 8888); err != nil {
		t.Fatal(err)
	}

	// Pop all 200 items verifying exact deterministic (AtMS, ItemKey) order and
	// hysteresis (Deep stays Deep for 16..9, demotes to Small at <= 8).
	var sawDeepHysteresis, sawSmallDemote, sawSingletonDemote bool
	for popped, want := range expected {
		peek, ok, err := s.PeekHot(h)
		if err != nil || !ok || peek != want {
			t.Fatalf("pop %d PeekHot=(%+v,%v,%v) want %+v", popped, peek, ok, err, want)
		}
		got, ok, err := s.PopHot(h)
		if err != nil || !ok || got != want {
			t.Fatalf("pop %d PopHot=(%+v,%v,%v) want %+v", popped, got, ok, err, want)
		}
		rem := uint32(len(expected) - popped - 1)
		if d.HotLen() != rem {
			t.Fatalf("rem=%d got HotLen=%d", rem, d.HotLen())
		}
		switch {
		case rem > deepDemoteThreshold:
			if d.State() != StateDeep {
				t.Fatalf("rem=%d state=%s, want deep (hysteresis threshold=%d)", rem, d.State(), deepDemoteThreshold)
			}
			if rem <= smallChunkCap {
				sawDeepHysteresis = true
			}
		case rem >= 2:
			if d.State() != StateSmall {
				t.Fatalf("rem=%d state=%s, want small", rem, d.State())
			}
			if s.deepIdx.liveTables != 0 {
				t.Fatalf("expected deepByID freed immediately upon demotion to StateSmall, got %d", s.deepIdx.liveTables)
			}
			sawSmallDemote = true
		case rem == 1:
			if d.State() != StateSingleton {
				t.Fatalf("rem=%d state=%s, want singleton", rem, d.State())
			}
			sawSingletonDemote = true
		case rem == 0:
			if d.State() != StateColdOnly {
				t.Fatalf("rem=0 with coldCount=7: state=%s, want cold_only", d.State())
			}
		}
	}
	if !sawDeepHysteresis || !sawSmallDemote || !sawSingletonDemote {
		t.Fatalf("missing expected transitions: hysteresis=%v small=%v singleton=%v",
			sawDeepHysteresis, sawSmallDemote, sawSingletonDemote)
	}

	if cmAt, cmSeq, ok := d.ColdOnlyMeta(); !ok || cmAt != 9999 || cmSeq != 42 {
		t.Fatalf("ColdOnlyMeta = (%d, %d, %v), want (9999, 42, true)", cmAt, cmSeq, ok)
	}
	if floor, ok := s.ColdFloorMS(h); !ok || floor != 8888 || d.ColdFloorMS() != 8888 {
		t.Fatalf("ColdFloorMS = (%d, %v, desc=%d), want 8888", floor, ok, d.ColdFloorMS())
	}

	if err := s.SetColdState(h, 0, EmptyWatermarkMS, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.SetColdFloorMS(h, EmptyWatermarkMS); err != nil {
		t.Fatal(err)
	}
	if err := s.Release(h); err != nil {
		t.Fatalf("Release: %v", err)
	}
	s.ReclaimIdlePages()
	if st := s.Stats(); st.TotalAccountedBytes() != 0 {
		t.Fatalf("expected 0 accounted bytes after drain+reclaim, got %+v", st)
	}
}

func TestFullKeyedHeadWindowAPI(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(0)
	h, d, err := s.Create(makeTestPtr(1, 1, 1, 1, 1), seq.Next(1))
	if err != nil {
		t.Fatal(err)
	}

	// Push 150 items across multiple deep pages.
	items := make([]HotItem, 150)
	for i := range items {
		it := makeHotItem(int64(1000+(i%30)*100), uint64(i+1), uint64(i+1))
		if i%10 == 0 {
			it.LastMutSeq = it.EnqueueSeq + uint64(math.MaxUint32) + uint64(i) + 1
		} else {
			it.LastMutSeq = it.EnqueueSeq + uint64(i*3)
		}
		items[i] = it
		if err := s.PushHot(h, it); err != nil {
			t.Fatalf("PushHot(%d): %v", i, err)
		}
	}

	// Verify GetByID / HasID for all items.
	for _, it := range items {
		has, err := s.HasID(h, it.ItemKey)
		if err != nil || !has {
			t.Fatalf("HasID missing %v: err=%v", it.ItemKey, err)
		}
		got, ok, err := s.GetByID(h, it.ItemKey)
		if err != nil || !ok || got != it {
			t.Fatalf("GetByID mismatch: got=%+v ok=%v err=%v want=%+v", got, ok, err, it)
		}
	}
	if has, err := s.HasID(h, makeItemKey(999999)); err != nil || has {
		t.Fatalf("HasID non-existent = (%v, %v)", has, err)
	}

	// Verify PeekDue (miss before 1000, hit at 1000) and PeekDueBatch.
	if _, ok, err := s.PeekDue(h, 999); err != nil || ok {
		t.Fatalf("PeekDue(999) = (%v, %v), want false", ok, err)
	}
	due, ok, err := s.PeekDue(h, 1000)
	if err != nil || !ok || due.AtMS != 1000 {
		t.Fatalf("PeekDue(1000) = (%+v, %v, %v)", due, ok, err)
	}
	batch, err := s.PeekDueBatch(h, 3, 1200, func(k queue.ItemKey) bool { return k == due.ItemKey }, nil)
	if err != nil || len(batch) != 3 {
		t.Fatalf("PeekDueBatch = len %d err=%v", len(batch), err)
	}
	for _, b := range batch {
		if b.ItemKey == due.ItemKey || b.AtMS > 1200 {
			t.Fatalf("PeekDueBatch returned skipped or late item: %+v", b)
		}
	}

	// Verify UpdateByID with AtMS change re-sorts item to become the new minimum and new maximum.
	target := items[75]
	ok, err = s.UpdateByID(h, target.ItemKey, func(it *HotItem) {
		it.AtMS = 50
		it.Attempt = 9
	})
	if err != nil || !ok {
		t.Fatalf("UpdateByID(min): ok=%v err=%v", ok, err)
	}
	minIt, ok, err := s.PeekHot(h)
	if err != nil || !ok || minIt.ItemKey != target.ItemKey || minIt.AtMS != 50 || minIt.Attempt != 9 {
		t.Fatalf("PeekHot after UpdateByID(min) = %+v", minIt)
	}
	if minAt, ok := d.HotMinAtMS(); !ok || minAt != 50 {
		t.Fatalf("HotMinAtMS = (%d, %v), want 50", minAt, ok)
	}

	ok, err = s.UpdateByID(h, target.ItemKey, func(it *HotItem) {
		it.AtMS = 999_999
	})
	if err != nil || !ok {
		t.Fatalf("UpdateByID(max): ok=%v err=%v", ok, err)
	}
	maxIt, ok, err := s.PeekMax(h)
	if err != nil || !ok || maxIt.ItemKey != target.ItemKey || maxIt.AtMS != 999_999 {
		t.Fatalf("PeekMax after UpdateByID(max) = %+v", maxIt)
	}

	// Verify ForEachHot visits all 150 items in strict ascending HotItemLess order.
	var visited []HotItem
	if err := s.ForEachHot(h, func(it HotItem) bool {
		visited = append(visited, it)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if len(visited) != 150 {
		t.Fatalf("ForEachHot count = %d, want 150", len(visited))
	}
	for i := 1; i < len(visited); i++ {
		if !HotItemLess(visited[i-1], visited[i]) {
			t.Fatalf("ForEachHot out of order at %d", i)
		}
	}

	// Verify PopEvictableTail with maxLastMutSeq filter + cursor strictly below maxIt.
	evicted, err := s.PopEvictableTail(h, 10, 10_000, maxIt.AtMS, maxIt.ItemKey, true, nil)
	if err != nil || len(evicted) != 10 {
		t.Fatalf("PopEvictableTail = len %d err=%v", len(evicted), err)
	}
	for i, ev := range evicted {
		if hotItemCompareKey(ev, maxIt.AtMS, maxIt.ItemKey) >= 0 {
			t.Fatalf("PopEvictableTail returned item >= cursor: %+v", ev)
		}
		if ev.MutSeq() > 10_000 {
			t.Fatalf("PopEvictableTail returned item with MutSeq > 10000: %+v", ev)
		}
		if i > 0 && !HotItemLess(ev, evicted[i-1]) {
			t.Fatalf("PopEvictableTail not descending at %d", i)
		}
	}
	// maxIt itself must still be present because it was >= cursor!
	if has, _ := s.HasID(h, maxIt.ItemKey); !has {
		t.Fatal("PopEvictableTail evicted item at cursor boundary")
	}

	// Delete remaining items via DeleteByID down through Deep -> Small -> Singleton -> Empty.
	var rem []HotItem
	_ = s.ForEachHot(h, func(it HotItem) bool {
		rem = append(rem, it)
		return true
	})
	for _, it := range rem {
		got, ok, err := s.DeleteByID(h, it.ItemKey)
		if err != nil || !ok || got.ItemKey != it.ItemKey {
			t.Fatalf("DeleteByID(%v) = (%+v, %v, %v)", it.ItemKey, got, ok, err)
		}
	}
	if d.State() != StateEmpty || d.HotLen() != 0 {
		t.Fatalf("post-delete state=%s hotLen=%d", d.State(), d.HotLen())
	}
}

func TestInlineLastMutSeqLosslessAndCrossQueueIsolation(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(0)

	h1, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 1), seq.Next(0))
	if err != nil {
		t.Fatal(err)
	}
	h2, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 2), seq.Next(0))
	if err != nil {
		t.Fatal(err)
	}

	sharedKey := makeItemKey(777)
	bigSeq1 := uint64(1000) + uint64(math.MaxUint32) + 42
	bigSeq2 := uint64(1000) + uint64(math.MaxUint32) + 99999

	it1 := HotItem{AtMS: 100, EnqueueSeq: 1000, LastMutSeq: bigSeq1, ItemKey: sharedKey, PayloadRef: 11}
	it2 := HotItem{AtMS: 200, EnqueueSeq: 1000, LastMutSeq: bigSeq2, ItemKey: sharedKey, PayloadRef: 22}

	if err := s.PushHot(h1, it1); err != nil {
		t.Fatal(err)
	}
	if err := s.PushHot(h2, it2); err != nil {
		t.Fatal(err)
	}
	// Zero side-table entries needed for >MaxUint32 LastMutSeq.
	if st := s.Stats(); st.SideTableEntries != 0 {
		t.Fatalf("expected 0 side-table entries, got %d", st.SideTableEntries)
	}

	// PopHot on queue 1 preserves exact LastMutSeq on returned item and does not interfere with queue 2.
	pop1, ok, err := s.PopHot(h1)
	if err != nil || !ok || pop1.LastMutSeq != bigSeq1 || pop1.MutSeq() != bigSeq1 {
		t.Fatalf("PopHot(h1) = %+v ok=%v err=%v, want LastMutSeq=%d", pop1, ok, err, bigSeq1)
	}
	got2, ok, err := s.GetByID(h2, sharedKey)
	if err != nil || !ok || got2.LastMutSeq != bigSeq2 || got2.MutSeq() != bigSeq2 {
		t.Fatalf("GetByID(h2) after PopHot(h1) = %+v ok=%v err=%v, want LastMutSeq=%d", got2, ok, err, bigSeq2)
	}

	// PopEvictableTail respects full 64-bit MutSeq directly.
	if out, err := s.PopEvictableTail(h2, 1, bigSeq2-1, 0, queue.ItemKey{}, false, nil); err != nil || len(out) != 0 {
		t.Fatalf("PopEvictableTail below bigSeq2 popped %d items (err=%v)", len(out), err)
	}
	out, err := s.PopEvictableTail(h2, 1, bigSeq2, 0, queue.ItemKey{}, false, nil)
	if err != nil || len(out) != 1 || out[0].LastMutSeq != bigSeq2 {
		t.Fatalf("PopEvictableTail at bigSeq2 = %+v err=%v", out, err)
	}

	// DeleteByID also preserves exact LastMutSeq on returned item.
	if err := s.PushHot(h1, it1); err != nil {
		t.Fatal(err)
	}
	del1, ok, err := s.DeleteByID(h1, sharedKey)
	if err != nil || !ok || del1.LastMutSeq != bigSeq1 {
		t.Fatalf("DeleteByID(h1) = %+v ok=%v err=%v", del1, ok, err)
	}

	// Default MutSeq falls back to EnqueueSeq when LastMutSeq <= EnqueueSeq.
	def := HotItem{EnqueueSeq: 500, LastMutSeq: 0}
	if def.MutSeq() != 500 {
		t.Fatalf("def.MutSeq() = %d, want 500", def.MutSeq())
	}
}

func TestQueueIDStripeEncodingAndCheckpointableSeq(t *testing.T) {
	for stripe := 0; stripe < 256; stripe++ {
		id := EncodeQueueID(uint64(stripe+1)*1000, uint8(stripe))
		if gotStripe := QueueIDStripe(id); gotStripe != uint8(stripe) {
			t.Fatalf("QueueIDStripe(%#x) = %d, want %d", id, gotStripe, stripe)
		}
		if gotSeq := QueueIDSeqNum(id); gotSeq != uint64(stripe+1)*1000 {
			t.Fatalf("QueueIDSeqNum(%#x) = %d", id, gotSeq)
		}
	}

	seq := NewQueueIDSeq(0)
	if seq.HighWater() != 0 {
		t.Fatalf("initial HighWater = %d, want 0", seq.HighWater())
	}
	id1 := seq.Next(5)
	id2 := seq.Next(12)
	if QueueIDSeqNum(id1) != 1 || QueueIDStripe(id1) != 5 {
		t.Fatalf("id1 = %#x", id1)
	}
	if QueueIDSeqNum(id2) != 2 || QueueIDStripe(id2) != 12 {
		t.Fatalf("id2 = %#x", id2)
	}
	if seq.HighWater() != 2 {
		t.Fatalf("HighWater = %d, want 2", seq.HighWater())
	}

	// Checkpoint & restore; Restore must never rewind over higher values.
	restored := NewQueueIDSeq(0)
	restored.Restore(seq.HighWater())
	restored.Restore(1)
	if restored.HighWater() != 2 {
		t.Fatalf("restored HighWater = %d, want 2", restored.HighWater())
	}
	id3 := restored.Next(7)
	if QueueIDSeqNum(id3) != 3 || QueueIDStripe(id3) != 7 {
		t.Fatalf("id3 = %#x", id3)
	}
}

func TestEvictColdOnlyAndRestoreColdOnly(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(0)
	ptr := makeTestPtr(9, 8, 7, 6, 55)
	qid := seq.Next(4)

	h, d, err := s.Create(ptr, qid)
	if err != nil {
		t.Fatal(err)
	}
	// Empty queue cannot be evicted as cold-only.
	if _, err := s.EvictColdOnly(h); !errors.Is(err, ErrQueueNotColdOnly) {
		t.Fatalf("EvictColdOnly(empty): got %v, want ErrQueueNotColdOnly", err)
	}

	if err := s.SetColdState(h, 25, 12345, 77); err != nil {
		t.Fatal(err)
	}
	if err := s.SetColdWheelState(h, 3, 20000); err != nil {
		t.Fatal(err)
	}
	if err := s.SetColdFloorMS(h, 11111); err != nil {
		t.Fatal(err)
	}
	if err := s.SetFlag(h, FlagSequential|FlagColdMetaLoaded); err != nil {
		t.Fatal(err)
	}
	s.TouchLRU(h)

	// Guard: active L0 / InProg / Provisional / EvictPin / FlagParked block EvictColdOnly.
	_, _ = s.PinEvict(h)
	if _, err := s.EvictColdOnly(h); !errors.Is(err, ErrQueueNotColdOnly) {
		t.Fatalf("EvictColdOnly(pinned): got %v", err)
	}
	_, _ = s.UnpinEvict(h)

	if err := s.SetFlag(h, FlagParked); err != nil {
		t.Fatal(err)
	}
	if d.CanEvictColdOnly() {
		t.Fatal("expected CanEvictColdOnly false while FlagParked is set")
	}
	if _, err := s.EvictColdOnly(h); !errors.Is(err, ErrQueueNotColdOnly) {
		t.Fatalf("EvictColdOnly(parked): got %v, want ErrQueueNotColdOnly", err)
	}
	if err := s.ClearFlag(h, FlagParked); err != nil {
		t.Fatal(err)
	}

	if !d.CanEvictColdOnly() {
		t.Fatal("expected CanEvictColdOnly true")
	}

	meta, err := s.EvictColdOnly(h)
	if err != nil {
		t.Fatalf("EvictColdOnly: %v", err)
	}
	if s.Len() != 0 || s.LRULen() != 0 {
		t.Fatalf("expected 0 live queues and 0 LRU after eviction, got len=%d lru=%d", s.Len(), s.LRULen())
	}
	if _, ok := s.Resolve(h); ok {
		t.Fatal("evicted handle still resolved")
	}
	if meta.Pointer != ptr || meta.QueueID != qid || meta.ColdCount != 25 ||
		meta.ColdWheelCount != 3 || meta.ColdWheelMinAtMS != 20000 ||
		meta.ColdMinAtMS != 12345 || meta.ColdHeadSeq != 77 ||
		meta.ColdFloorMS != 11111 || meta.Flags != (FlagSequential|FlagColdMetaLoaded) {
		t.Fatalf("unexpected EvictedColdMeta: %+v", meta)
	}

	// Rehydrate with exact preserved QueueID and cold metadata.
	h2, err := s.RestoreColdOnly(meta)
	if err != nil {
		t.Fatalf("RestoreColdOnly: %v", err)
	}
	d2, ok := s.Resolve(h2)
	if !ok {
		t.Fatal("restored handle failed Resolve")
	}
	if d2.QueueID() != qid || d2.State() != StateColdOnly || d2.ColdCount() != 25 ||
		d2.ColdWheelCount() != 3 || d2.ColdWheelMinAtMS() != 20000 ||
		d2.ColdFloorMS() != 11111 || d2.Flags() != (FlagSequential|FlagColdMetaLoaded) {
		t.Fatalf("restored descriptor mismatch: id=%d state=%s cold=%d wheel=%d floor=%d flags=%#x",
			d2.QueueID(), d2.State(), d2.ColdCount(), d2.ColdWheelCount(), d2.ColdFloorMS(), d2.Flags())
	}
	if cmAt, cmSeq, ok := d2.ColdOnlyMeta(); !ok || cmAt != 12345 || cmSeq != 77 {
		t.Fatalf("restored ColdOnlyMeta = (%d, %d, %v)", cmAt, cmSeq, ok)
	}
	if hID, _, ok := s.LookupByID(qid); !ok || hID != h2 {
		t.Fatalf("LookupByID(%d) mismatch after restore", qid)
	}
	if _, err := s.RestoreColdOnly(meta); !errors.Is(err, ErrDuplicateQueueID) {
		t.Fatalf("duplicate RestoreColdOnly: got %v, want ErrDuplicateQueueID", err)
	}

	// Regression test (P1-3): RestoreColdOnly with ColdWheelCount == 0 must
	// normalize ColdWheelMinAtMS to EmptyWatermarkMS rather than storing 0.
	zeroWheelMeta := EvictedColdMeta{
		Pointer:          makeTestPtr(50, 50, 50, 50, 50),
		QueueID:          seq.Next(2),
		ColdCount:        10,
		ColdWheelCount:   0,
		ColdWheelMinAtMS: 0,
		ColdMinAtMS:      5000,
		ColdHeadSeq:      1,
		ColdFloorMS:      EmptyWatermarkMS,
	}
	hNorm, err := s.RestoreColdOnly(zeroWheelMeta)
	if err != nil {
		t.Fatalf("RestoreColdOnly(zeroWheelMeta): %v", err)
	}
	dNorm, ok := s.Resolve(hNorm)
	if !ok {
		t.Fatal("Resolve(hNorm) failed")
	}
	if dNorm.ColdWheelMinAtMS() != EmptyWatermarkMS {
		t.Fatalf("ColdWheelMinAtMS = %d, want EmptyWatermarkMS (%d)", dNorm.ColdWheelMinAtMS(), EmptyWatermarkMS)
	}
}

func TestFIFOFreeSlotRingAndStaleHandleFencing(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(0)

	// Create and release 64 queues one by one on page 0. Because freed slots
	// use a FIFO ring, the 64 allocations must visit all 64 distinct slots
	// before wrapping back to slot 0 on the 65th allocation.
	seenSlots := make(map[uint32]bool, descPageSize)
	var firstHandle QueueHandle
	for i := 0; i < descPageSize; i++ {
		h, _, err := s.Create(makeTestPtr(1, 1, 1, 1, uint64(i+1)), seq.Next(0))
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			firstHandle = h
		}
		slot, _ := h.Slot()
		if seenSlots[slot] {
			t.Fatalf("FIFO ring reused slot %d prematurely on iteration %d", slot, i)
		}
		seenSlots[slot] = true
		if err := s.Release(h); err != nil {
			t.Fatal(err)
		}
	}
	if len(seenSlots) != descPageSize {
		t.Fatalf("expected all %d slots visited in FIFO order, got %d", descPageSize, len(seenSlots))
	}

	// The 65th Create wraps back to slot 0 with generation incremented to 2.
	hWrap, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 999), seq.Next(0))
	if err != nil {
		t.Fatal(err)
	}
	slot0, _ := firstHandle.Slot()
	slotWrap, _ := hWrap.Slot()
	if slotWrap != slot0 || hWrap.Gen() != firstHandle.Gen()+1 {
		t.Fatalf("wrap handle slot=%d gen=%d, want slot=%d gen=%d",
			slotWrap, hWrap.Gen(), slot0, firstHandle.Gen()+1)
	}
	if _, ok := s.Resolve(firstHandle); ok {
		t.Fatal("stale firstHandle resolved after wrap")
	}

	// Drain and ReclaimIdlePages, then verify generation advances across page release.
	if err := s.Release(hWrap); err != nil {
		t.Fatal(err)
	}
	s.ReclaimIdlePages()
	if st := s.Stats(); st.DescPages != 0 || st.TotalAccountedBytes() != 0 {
		t.Fatalf("expected 0 pages after reclaim, got %+v", st)
	}
	hAfter, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 1000), seq.Next(0))
	if err != nil {
		t.Fatal(err)
	}
	if hAfter.Gen() <= hWrap.Gen() {
		t.Fatalf("expected monotonic gen across page reclaim: before=%d after=%d", hWrap.Gen(), hAfter.Gen())
	}
	if _, ok := s.Resolve(hWrap); ok {
		t.Fatal("stale hWrap resolved after page reclaim")
	}
}

func TestGenerationNeverRewindsPastHalfRange(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(0)

	h1, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 1), seq.Next(0))
	if err != nil {
		t.Fatal(err)
	}
	const highGen uint64 = 0x80000005
	s.maxGenIssued = highGen
	s.minNewPageGen = highGen + 1

	h2, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 2), seq.Next(0))
	if err != nil {
		t.Fatal(err)
	}
	if s.maxGenIssued < highGen || s.minNewPageGen < highGen+1 {
		t.Fatalf("watermarks rewound: max=%#x min=%#x", s.maxGenIssued, s.minNewPageGen)
	}
	_ = s.Release(h2)
	_ = s.Release(h1)
	s.ReclaimIdlePages()
	if s.maxGenIssued < highGen || s.minNewPageGen != highGen+1 {
		t.Fatalf("watermarks rewound after reclaim: max=%#x min=%#x", s.maxGenIssued, s.minNewPageGen)
	}

	h4, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 4), seq.Next(0))
	if err != nil {
		t.Fatal(err)
	}
	if wantGen := gen32(highGen + 1); h4.Gen() != wantGen {
		t.Fatalf("h4.Gen() = %#x, want %#x", h4.Gen(), wantGen)
	}
	if _, ok := s.Resolve(h1); ok {
		t.Fatal("stale h1 resolved")
	}
	if _, ok := s.Resolve(h2); ok {
		t.Fatal("stale h2 resolved")
	}
}

func TestFlagsUint16AndInternalBitsProtected(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(0)
	h, d, err := s.Create(makeTestPtr(1, 1, 1, 1, 1), seq.Next(0))
	if err != nil {
		t.Fatal(err)
	}

	if err := s.SetFlag(h, 0xFFFF); err != nil {
		t.Fatal(err)
	}
	if d.IsLRULinked() || d.HasSideData() {
		t.Fatalf("SetFlag(0xFFFF) corrupted internal bits: flags=%#04x", d.flags)
	}
	if d.Flags() != UserFlagMask {
		t.Fatalf("d.Flags() = %#04x, want %#04x", d.Flags(), UserFlagMask)
	}

	s.TouchLRU(h)
	_ = s.SetParkSide(h, ParkSide{WakeAtMS: 42})
	if !d.IsLRULinked() || !d.HasSideData() {
		t.Fatal("expected internal bits set by Store")
	}
	if err := s.ClearFlag(h, 0xFFFF); err != nil {
		t.Fatal(err)
	}
	if !d.IsLRULinked() || !d.HasSideData() {
		t.Fatal("ClearFlag(0xFFFF) corrupted internal bits")
	}
	if d.Flags() != 0 {
		t.Fatalf("d.Flags() after ClearFlag = %#04x, want 0", d.Flags())
	}
}

func TestCompactPagesPartialDrainReclamation(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	s := NewStore()
	seq := NewQueueIDSeq(0)

	const total = 10_000
	type savedQueue struct {
		ptr    queue.PointerKey
		qid    uint64
		handle QueueHandle
		items  []HotItem
		park   int64
	}
	queues := make([]*savedQueue, total)
	for i := 0; i < total; i++ {
		ptr := makeTestPtr(uint64(i+1), uint64(i+1), 1, 1, uint64(i+1))
		qid := seq.Next(uint8(i % 8))
		h, _, err := s.Create(ptr, qid)
		if err != nil {
			t.Fatal(err)
		}
		sq := &savedQueue{ptr: ptr, qid: qid, handle: h, park: int64(i + 100)}
		nItems := 1
		if i%20 == 0 {
			nItems = 4
		}
		for k := 0; k < nItems; k++ {
			it := makeHotItem(int64(1000+k*10), uint64(i*10+k+1), uint64(i*10+k+1))
			if err := s.PushHot(h, it); err != nil {
				t.Fatal(err)
			}
			sq.items = append(sq.items, it)
		}
		sort.Slice(sq.items, func(a, b int) bool { return HotItemLess(sq.items[a], sq.items[b]) })
		_ = s.SetParkSide(h, ParkSide{WakeAtMS: sq.park})
		s.TouchLRU(h)
		queues[i] = sq
	}

	// Randomly release 98% of queues, leaving ~200 survivors scattered across all pages.
	perm := rng.Perm(total)
	survivors := make([]*savedQueue, 0, 250)
	for idx, i := range perm {
		sq := queues[i]
		if idx < total-200 {
			for {
				_, ok, err := s.PopHot(sq.handle)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					break
				}
			}
			if err := s.Release(sq.handle); err != nil {
				t.Fatal(err)
			}
		} else {
			survivors = append(survivors, sq)
		}
	}

	before := s.Stats()
	totalMoved := 0
	for {
		m := s.CompactPages(64)
		if m == 0 {
			break
		}
		totalMoved += m
	}
	s.ReclaimIdlePages()
	after := s.Stats()

	if totalMoved == 0 {
		t.Fatal("expected CompactPages to relocate sparse entries")
	}
	if after.DescPages >= before.DescPages/4 {
		t.Fatalf("expected dramatic desc page reduction: before=%d after=%d", before.DescPages, after.DescPages)
	}
	if after.SingletonPages >= before.SingletonPages/4 {
		t.Fatalf("expected dramatic singleton page reduction: before=%d after=%d", before.SingletonPages, after.SingletonPages)
	}
	if after.ScopePages >= before.ScopePages/4 {
		t.Fatalf("expected dramatic scope page reduction: before=%d after=%d", before.ScopePages, after.ScopePages)
	}

	// Verify every survivor resolves cleanly by QueueID & PointerKey with intact items, side data, and LRU.
	if int(s.Len()) != len(survivors) || int(s.LRULen()) != len(survivors) {
		t.Fatalf("survivor counts mismatch: len=%d lru=%d want=%d", s.Len(), s.LRULen(), len(survivors))
	}
	for _, sq := range survivors {
		hID, d, ok := s.LookupByID(sq.qid)
		if !ok {
			t.Fatalf("LookupByID(%d) missing after compaction", sq.qid)
		}
		hPtr, _, ok := s.LookupByPointer(sq.ptr)
		if !ok || hPtr != hID {
			t.Fatalf("LookupByPointer mismatch after compaction for qid=%d", sq.qid)
		}
		if hID != sq.handle {
			if _, staleOK := s.Resolve(sq.handle); staleOK {
				t.Fatalf("old handle %v still resolved after descriptor moved to %v", sq.handle, hID)
			}
		}
		if !d.IsLRULinked() {
			t.Fatalf("LRU link lost after compaction for qid=%d", sq.qid)
		}
		if ps, ok := s.GetParkSide(hID); !ok || ps.WakeAtMS != sq.park {
			t.Fatalf("ParkSide lost/corrupted after compaction: got (%+v,%v) want %d", ps, ok, sq.park)
		}
		var gotItems []HotItem
		if err := s.ForEachHot(hID, func(it HotItem) bool {
			gotItems = append(gotItems, it)
			return true
		}); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotItems, sq.items) {
			t.Fatalf("items corrupted after compaction for qid=%d", sq.qid)
		}
	}
}

// TestCompactPagesRelocatesSingleSurvivorFromHighPageToPageZero verifies P2-1:
// when pages 0..999 are all empty and a single survivor sits on page 1000,
// CompactPages relocates it into page 0 so ReclaimIdlePages trims len(pages)
// all the way down to 1 across descriptor, singleton, and scope pools.
func TestCompactPagesRelocatesSingleSurvivorFromHighPageToPageZero(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(0)

	const total = 1000*descPageSize + 1 // 64,001 queues -> 1,001 pages
	handles := make([]QueueHandle, total)
	var lastPtr queue.PointerKey
	var lastQID uint64
	var lastItem HotItem

	for i := 0; i < total; i++ {
		ptr := makeTestPtr(uint64(i+1), uint64(i+1), 1, 1, uint64(i+1))
		qid := seq.Next(0)
		h, _, err := s.Create(ptr, qid)
		if err != nil {
			t.Fatal(err)
		}
		it := makeHotItem(int64(1000+i), uint64(i+1), uint64(i+1))
		if err := s.PushHot(h, it); err != nil {
			t.Fatal(err)
		}
		handles[i] = h
		if i == total-1 {
			lastPtr = ptr
			lastQID = qid
			lastItem = it
		}
	}

	if len(s.pages) != 1001 || len(s.singleton.pages) != 1001 || len(s.scopes.pages) != 1001 {
		t.Fatalf("expected 1001 pages in desc/singleton/scope, got %d/%d/%d",
			len(s.pages), len(s.singleton.pages), len(s.scopes.pages))
	}

	// Delete pages 0..999, leaving only the single survivor on page 1000.
	for i := 0; i < total-1; i++ {
		if _, ok, err := s.PopHot(handles[i]); err != nil || !ok {
			t.Fatalf("PopHot(%d): ok=%v err=%v", i, ok, err)
		}
		if err := s.Release(handles[i]); err != nil {
			t.Fatalf("Release(%d): %v", i, err)
		}
	}

	totalMoved := 0
	for {
		m := s.CompactPages(16)
		if m == 0 {
			break
		}
		totalMoved += m
	}
	s.ReclaimIdlePages()

	if totalMoved == 0 {
		t.Fatal("expected CompactPages to relocate the single survivor down to page 0")
	}
	if len(s.pages) != 1 || len(s.singleton.pages) != 1 || len(s.scopes.pages) != 1 {
		t.Fatalf("expected len(pages) == 1 across desc/singleton/scope after compaction+reclaim, got %d/%d/%d",
			len(s.pages), len(s.singleton.pages), len(s.scopes.pages))
	}
	h, d, ok := s.LookupByID(lastQID)
	if !ok || d.QueueID() != lastQID {
		t.Fatalf("LookupByID(%d) missing after compaction", lastQID)
	}
	if hPtr, _, ok := s.LookupByPointer(lastPtr); !ok || hPtr != h {
		t.Fatalf("LookupByPointer mismatch after compaction")
	}
	if peek, ok, err := s.PeekHot(h); err != nil || !ok || peek != lastItem {
		t.Fatalf("PeekHot mismatch after compaction: got %+v ok=%v err=%v", peek, ok, err)
	}
}

func TestZeroAllocHotCycles(t *testing.T) {
	t.Run("CreatePushPopRelease", func(t *testing.T) {
		s := NewStore()
		seq := NewQueueIDSeq(0)
		ptr := makeTestPtr(1, 2, 3, 4, 5)
		item := makeHotItem(1000, 1, 1)

		cycle := func() {
			h, _, err := s.Create(ptr, seq.Next(0))
			if err != nil {
				t.Fatal(err)
			}
			if err := s.PushHot(h, item); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := s.PopHot(h); err != nil || !ok {
				t.Fatalf("PopHot: ok=%v err=%v", ok, err)
			}
			if err := s.Release(h); err != nil {
				t.Fatal(err)
			}
		}
		// Warm up idle reserve.
		for i := 0; i < 4; i++ {
			cycle()
		}
		allocs := testing.AllocsPerRun(500, cycle)
		if allocs != 0 {
			t.Fatalf("Create->Push->Pop->Release allocs/op = %.2f, want 0", allocs)
		}
	})

	t.Run("SingletonSmallOscillation", func(t *testing.T) {
		s := NewStore()
		seq := NewQueueIDSeq(0)
		h, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 1), seq.Next(0))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.PushHot(h, makeHotItem(100, 1, 1)); err != nil {
			t.Fatal(err)
		}
		it2 := makeHotItem(200, 2, 2)
		oscillate := func() {
			if err := s.PushHot(h, it2); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := s.DeleteByID(h, it2.ItemKey); err != nil || !ok {
				t.Fatalf("DeleteByID: ok=%v err=%v", ok, err)
			}
		}
		for i := 0; i < 4; i++ {
			oscillate()
		}
		allocs := testing.AllocsPerRun(500, oscillate)
		if allocs != 0 {
			t.Fatalf("Singleton<->Small oscillation allocs/op = %.2f, want 0", allocs)
		}
	})

	t.Run("SmallDeepOscillation", func(t *testing.T) {
		s := NewStore()
		seq := NewQueueIDSeq(0)
		h, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 1), seq.Next(0))
		if err != nil {
			t.Fatal(err)
		}
		for i := uint64(1); i <= 8; i++ {
			if err := s.PushHot(h, makeHotItem(int64(i*10), i, i)); err != nil {
				t.Fatal(err)
			}
		}
		extra := make([]HotItem, 9)
		for i := range extra {
			extra[i] = makeHotItem(int64(100+i*10), uint64(9+i), uint64(9+i))
		}
		// Full hysteresis cycle: 8 (Small) -> 17 (Deep) -> 8 (Small).
		oscillateFull := func() {
			for _, it := range extra {
				if err := s.PushHot(h, it); err != nil {
					t.Fatal(err)
				}
			}
			for _, it := range extra {
				if _, ok, err := s.DeleteByID(h, it.ItemKey); err != nil || !ok {
					t.Fatalf("DeleteByID: ok=%v err=%v", ok, err)
				}
			}
		}
		for i := 0; i < 4; i++ {
			oscillateFull()
		}
		allocs := testing.AllocsPerRun(200, oscillateFull)
		if allocs != 0 {
			t.Fatalf("Small<->Deep full hysteresis oscillation allocs/op = %.2f, want 0", allocs)
		}

		// Boundary 16 <-> 17 oscillation stays in StateDeep due to hysteresis (0 allocs).
		for _, it := range extra {
			_ = s.PushHot(h, it)
		}
		top := extra[len(extra)-1]
		oscillate16_17 := func() {
			_, _, _ = s.DeleteByID(h, top.ItemKey)
			_ = s.PushHot(h, top)
		}
		allocs16_17 := testing.AllocsPerRun(500, oscillate16_17)
		if allocs16_17 != 0 {
			t.Fatalf("16<->17 oscillation allocs/op = %.2f, want 0", allocs16_17)
		}
	})
}

func TestRandomizedDifferentialAgainstReferenceModel(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	s := NewStore()
	seq := NewQueueIDSeq(0)

	type refQueue struct {
		ptr       queue.PointerKey
		queueID   uint64
		items     []HotItem
		mutSeqs   map[queue.ItemKey]uint64
		coldCount uint32
		coldMinAt int64
		coldSeq   uint64
		coldFloor int64
		lease     *LeaseSide
		park      *ParkSide
		telemetry *TelemetrySide
		sketch    *SketchSide
		inLRU     bool
	}

	model := make(map[queue.PointerKey]*refQueue)
	var activeKeys []queue.PointerKey
	var evicted []EvictedColdMeta
	var lruOrder []queue.PointerKey
	var nextItemID uint64

	removeLRU := func(ptr queue.PointerKey) {
		for i, k := range lruOrder {
			if k == ptr {
				lruOrder = append(lruOrder[:i], lruOrder[i+1:]...)
				return
			}
		}
	}
	touchLRU := func(ptr queue.PointerKey) {
		removeLRU(ptr)
		lruOrder = append([]queue.PointerKey{ptr}, lruOrder...)
	}
	handleFor := func(rq *refQueue) QueueHandle {
		h, _, ok := s.LookupByID(rq.queueID)
		if !ok {
			t.Fatalf("LookupByID(%d) missing", rq.queueID)
		}
		return h
	}
	sortItems := func(rq *refQueue) {
		sort.Slice(rq.items, func(i, j int) bool { return HotItemLess(rq.items[i], rq.items[j]) })
	}

	const totalOps = 5000
	for step := 0; step < totalOps; step++ {
		op := rng.Intn(100)
		switch {
		case op < 14 || len(activeKeys) == 0:
			tenant := uint64(rng.Intn(30) + 1)
			bucket := uint64(rng.Intn(400) + 1)
			ptr := makeTestPtr(tenant, tenant, 1, tenant%8+1, bucket)
			if _, exists := model[ptr]; exists {
				if _, _, err := s.Create(ptr, seq.Peek(0)); !errors.Is(err, ErrDuplicatePointer) {
					t.Fatalf("step %d: expected ErrDuplicatePointer, got %v", step, err)
				}
				continue
			}
			// Skip if currently evicted.
			skipEvicted := false
			for _, ev := range evicted {
				if ev.Pointer == ptr {
					skipEvicted = true
					break
				}
			}
			if skipEvicted {
				continue
			}
			id := seq.Next(uint8(step % 16))
			_, d, err := s.Create(ptr, id)
			if err != nil {
				t.Fatalf("step %d: Create: %v", step, err)
			}
			if d.QueueID() != id {
				t.Fatalf("step %d: QueueID=%d want %d", step, d.QueueID(), id)
			}
			model[ptr] = &refQueue{
				ptr:       ptr,
				queueID:   id,
				mutSeqs:   make(map[queue.ItemKey]uint64),
				coldMinAt: EmptyWatermarkMS,
				coldFloor: EmptyWatermarkMS,
			}
			activeKeys = append(activeKeys, ptr)

		case op < 42:
			// Push 1..5 hot items (including occasional overflow LastMutSeq).
			ptr := activeKeys[rng.Intn(len(activeKeys))]
			rq := model[ptr]
			h := handleFor(rq)
			burst := 1 + rng.Intn(5)
			for b := 0; b < burst; b++ {
				nextItemID++
				it := makeHotItem(int64(rng.Intn(20)*10), nextItemID, nextItemID)
				mutSeq := it.EnqueueSeq + uint64(rng.Intn(100))
				if rng.Intn(10) == 0 {
					mutSeq = it.EnqueueSeq + uint64(math.MaxUint32) + uint64(rng.Intn(500)) + 1
				}
				it.LastMutSeq = mutSeq
				if err := s.PushHot(h, it); err != nil {
					t.Fatalf("step %d: PushHot: %v", step, err)
				}
				rq.items = append(rq.items, it)
				rq.mutSeqs[it.ItemKey] = mutSeq
				sortItems(rq)
			}

		case op < 56:
			// Peek + Pop hot item.
			ptr := activeKeys[rng.Intn(len(activeKeys))]
			rq := model[ptr]
			h := handleFor(rq)
			peek, pOK, err := s.PeekHot(h)
			if err != nil {
				t.Fatalf("step %d: PeekHot: %v", step, err)
			}
			got, ok, err := s.PopHot(h)
			if err != nil {
				t.Fatalf("step %d: PopHot: %v", step, err)
			}
			if len(rq.items) == 0 {
				if pOK || ok {
					t.Fatalf("step %d: expected empty peek/pop", step)
				}
			} else {
				want := rq.items[0]
				rq.items = rq.items[1:]
				delete(rq.mutSeqs, want.ItemKey)
				if !pOK || !ok || peek != want || got != want {
					t.Fatalf("step %d: peek/pop mismatch", step)
				}
			}

		case op < 66:
			// DeleteByID or UpdateByID (including AtMS mutations).
			ptr := activeKeys[rng.Intn(len(activeKeys))]
			rq := model[ptr]
			if len(rq.items) == 0 {
				continue
			}
			h := handleFor(rq)
			idx := rng.Intn(len(rq.items))
			target := rq.items[idx]
			if rng.Intn(2) == 0 {
				got, ok, err := s.DeleteByID(h, target.ItemKey)
				if err != nil || !ok || got != target {
					t.Fatalf("step %d: DeleteByID mismatch: got=%+v ok=%v err=%v", step, got, ok, err)
				}
				rq.items = append(rq.items[:idx], rq.items[idx+1:]...)
				delete(rq.mutSeqs, target.ItemKey)
			} else {
				newAt := int64(rng.Intn(25) * 10)
				newAttempt := uint8(rng.Intn(20))
				ok, err := s.UpdateByID(h, target.ItemKey, func(it *HotItem) {
					it.AtMS = newAt
					it.Attempt = newAttempt
				})
				if err != nil || !ok {
					t.Fatalf("step %d: UpdateByID failed: ok=%v err=%v", step, ok, err)
				}
				rq.items[idx].AtMS = newAt
				rq.items[idx].Attempt = newAttempt
				sortItems(rq)
			}

		case op < 74:
			// PopEvictableTail with optional cursor and maxLastMutSeq filter.
			ptr := activeKeys[rng.Intn(len(activeKeys))]
			rq := model[ptr]
			if len(rq.items) == 0 {
				continue
			}
			h := handleFor(rq)
			maxItems := 1 + rng.Intn(4)
			maxMut := nextItemID + 50
			if rng.Intn(3) == 0 {
				maxMut = math.MaxUint64
			}
			hasCursor := rng.Intn(2) == 0
			var cAt int64
			var cKey queue.ItemKey
			if hasCursor {
				ci := rng.Intn(len(rq.items))
				cAt = rq.items[ci].AtMS
				cKey = rq.items[ci].ItemKey
			}
			got, err := s.PopEvictableTail(h, maxItems, maxMut, cAt, cKey, hasCursor, nil)
			if err != nil {
				t.Fatalf("step %d: PopEvictableTail: %v", step, err)
			}
			var want []HotItem
			for i := len(rq.items) - 1; i >= 0 && len(want) < maxItems; i-- {
				it := rq.items[i]
				if hasCursor && hotItemCompareKey(it, cAt, cKey) >= 0 {
					continue
				}
				if rq.mutSeqs[it.ItemKey] <= maxMut {
					want = append(want, it)
					rq.items = append(rq.items[:i], rq.items[i+1:]...)
					delete(rq.mutSeqs, it.ItemKey)
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("step %d: PopEvictableTail mismatch: got len=%d want len=%d", step, len(got), len(want))
			}

		case op < 80:
			// Cold state and cold floor updates.
			ptr := activeKeys[rng.Intn(len(activeKeys))]
			rq := model[ptr]
			h := handleFor(rq)
			if rng.Intn(2) == 0 {
				rq.coldCount = uint32(1 + rng.Intn(50))
				rq.coldMinAt = int64(rng.Intn(1000))
				rq.coldSeq = uint64(step + 1)
			} else {
				rq.coldCount = 0
				rq.coldMinAt = EmptyWatermarkMS
				rq.coldSeq = 0
			}
			if err := s.SetColdState(h, rq.coldCount, rq.coldMinAt, rq.coldSeq); err != nil {
				t.Fatalf("step %d: SetColdState: %v", step, err)
			}
			if rng.Intn(3) == 0 {
				if rng.Intn(2) == 0 {
					rq.coldFloor = int64(rng.Intn(500))
				} else {
					rq.coldFloor = EmptyWatermarkMS
				}
				if err := s.SetColdFloorMS(h, rq.coldFloor); err != nil {
					t.Fatalf("step %d: SetColdFloorMS: %v", step, err)
				}
			}

		case op < 86:
			// Side tables.
			ptr := activeKeys[rng.Intn(len(activeKeys))]
			rq := model[ptr]
			h := handleFor(rq)
			switch rng.Intn(4) {
			case 0:
				if rq.lease == nil {
					v := LeaseSide{ProvisionalLeaseUntilMS: int64(step), LastReadyLeaseUntilMS: int64(step + 5)}
					rq.lease = &v
					_ = s.SetLeaseSide(h, v)
				} else {
					rq.lease = nil
					_ = s.ClearLeaseSide(h)
				}
			case 1:
				if rq.park == nil {
					v := ParkSide{WakeAtMS: int64(step * 2)}
					rq.park = &v
					_ = s.SetParkSide(h, v)
				} else {
					rq.park = nil
					_ = s.ClearParkSide(h)
				}
			case 2:
				if rq.telemetry == nil {
					v := TelemetrySide{HasExecEMA: true, EMAExecMS: float64(step)}
					rq.telemetry = &v
					_ = s.SetTelemetrySide(h, v)
				} else {
					rq.telemetry = nil
					_ = s.ClearTelemetrySide(h)
				}
			case 3:
				if rq.sketch == nil {
					v := SketchSide{FirstRawKeyHash: uint64(step), FirstKeyCount: 1}
					v.SetFirstKeySample([]byte("sample-key"))
					rq.sketch = &v
					_ = s.SetSketchSide(h, v)
				} else {
					rq.sketch = nil
					_ = s.ClearSketchSide(h)
				}
			}

		case op < 90:
			// LRU touch/unlink.
			ptr := activeKeys[rng.Intn(len(activeKeys))]
			rq := model[ptr]
			h := handleFor(rq)
			if !rq.inLRU || rng.Intn(3) != 0 {
				s.TouchLRU(h)
				rq.inLRU = true
				touchLRU(ptr)
			} else {
				s.UnlinkLRU(h)
				rq.inLRU = false
				removeLRU(ptr)
			}

		case op < 93:
			// EvictColdOnly or RestoreColdOnly.
			if len(evicted) > 0 && rng.Intn(2) == 0 {
				meta := evicted[len(evicted)-1]
				evicted = evicted[:len(evicted)-1]
				if _, err := s.RestoreColdOnly(meta); err != nil {
					t.Fatalf("step %d: RestoreColdOnly: %v", step, err)
				}
				model[meta.Pointer] = &refQueue{
					ptr:       meta.Pointer,
					queueID:   meta.QueueID,
					mutSeqs:   make(map[queue.ItemKey]uint64),
					coldCount: meta.ColdCount,
					coldMinAt: meta.ColdMinAtMS,
					coldSeq:   meta.ColdHeadSeq,
					coldFloor: meta.ColdFloorMS,
				}
				activeKeys = append(activeKeys, meta.Pointer)
			} else {
				idx := rng.Intn(len(activeKeys))
				ptr := activeKeys[idx]
				rq := model[ptr]
				h := handleFor(rq)
				meta, err := s.EvictColdOnly(h)
				if len(rq.items) == 0 && rq.coldCount > 0 {
					if err != nil {
						t.Fatalf("step %d: EvictColdOnly failed: %v", step, err)
					}
					if rq.inLRU {
						removeLRU(ptr)
					}
					evicted = append(evicted, meta)
					delete(model, ptr)
					activeKeys[idx] = activeKeys[len(activeKeys)-1]
					activeKeys = activeKeys[:len(activeKeys)-1]
				} else if !errors.Is(err, ErrQueueNotColdOnly) {
					t.Fatalf("step %d: expected ErrQueueNotColdOnly, got %v", step, err)
				}
			}

		case op < 96:
			// Incremental compaction.
			s.CompactPages(16)

		default:
			// Release attempt.
			idx := rng.Intn(len(activeKeys))
			ptr := activeKeys[idx]
			rq := model[ptr]
			h := handleFor(rq)
			err := s.Release(h)
			if len(rq.items) > 0 || rq.coldCount > 0 {
				if !errors.Is(err, ErrQueueNotEmpty) {
					t.Fatalf("step %d: expected ErrQueueNotEmpty, got %v", step, err)
				}
			} else {
				if err != nil {
					t.Fatalf("step %d: Release empty failed: %v", step, err)
				}
				if rq.inLRU {
					removeLRU(ptr)
				}
				delete(model, ptr)
				activeKeys[idx] = activeKeys[len(activeKeys)-1]
				activeKeys = activeKeys[:len(activeKeys)-1]
			}
		}

		if step%500 == 0 || step == totalOps-1 {
			if int(s.Len()) != len(model) {
				t.Fatalf("step %d: Store.Len()=%d model=%d", step, s.Len(), len(model))
			}
			if int(s.LRULen()) != len(lruOrder) {
				t.Fatalf("step %d: LRULen()=%d model=%d", step, s.LRULen(), len(lruOrder))
			}
			for ptr, rq := range model {
				h, d, ok := s.LookupByPointer(ptr)
				if !ok || d.QueueID() != rq.queueID {
					t.Fatalf("step %d: LookupByPointer mismatch", step)
				}
				if int(d.HotLen()) != len(rq.items) {
					t.Fatalf("step %d: HotLen=%d want %d", step, d.HotLen(), len(rq.items))
				}
				var gotAll []HotItem
				_ = s.ForEachHot(h, func(it HotItem) bool {
					gotAll = append(gotAll, it)
					return true
				})
				if len(gotAll) != len(rq.items) {
					t.Fatalf("step %d: ForEachHot len=%d want %d", step, len(gotAll), len(rq.items))
				}
				for i := range rq.items {
					if gotAll[i] != rq.items[i] {
						t.Fatalf("step %d: ForEachHot item %d mismatch", step, i)
					}
					if gotAll[i].MutSeq() != rq.mutSeqs[gotAll[i].ItemKey] {
						t.Fatalf("step %d: MutSeq mismatch", step)
					}
				}
				if fl, ok := s.ColdFloorMS(h); !ok || fl != rq.coldFloor {
					t.Fatalf("step %d: ColdFloorMS=(%d,%v) want %d", step, fl, ok, rq.coldFloor)
				}
				if rq.coldCount > 0 {
					cMin, cSeq, ok := s.ColdMeta(h)
					if !ok || cMin != rq.coldMinAt || cSeq != rq.coldSeq {
						t.Fatalf("step %d: ColdMeta mismatch", step)
					}
				}
			}
		}
	}

	// Drain every active queue and reclaim idle pages.
	for _, ptr := range activeKeys {
		rq := model[ptr]
		h := handleFor(rq)
		for _, want := range rq.items {
			got, ok, err := s.PopHot(h)
			if err != nil || !ok || got != want {
				t.Fatalf("final drain pop mismatch: got=%+v ok=%v err=%v", got, ok, err)
			}
		}
		if rq.coldCount > 0 {
			_ = s.SetColdState(h, 0, EmptyWatermarkMS, 0)
		}
		_ = s.SetColdFloorMS(h, EmptyWatermarkMS)
		if err := s.Release(h); err != nil {
			t.Fatalf("final drain Release: %v", err)
		}
	}
	s.ReclaimIdlePages()
	if st := s.Stats(); st.Queues != 0 || st.TotalAccountedBytes() != 0 || s.LRULen() != 0 {
		t.Fatalf("post-drain non-zero state: %+v lru=%d", st, s.LRULen())
	}
	runtime.KeepAlive(s)
}
