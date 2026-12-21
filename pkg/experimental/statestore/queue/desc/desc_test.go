package desc

import (
	"encoding/binary"
	"errors"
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

func TestDescriptorLayoutAndZeroPointers(t *testing.T) {
	if got := unsafe.Sizeof(Descriptor{}); got != 128 {
		t.Fatalf("unsafe.Sizeof(Descriptor{}) = %d, want 128", got)
	}
	var sampleDesc Descriptor
	if got := unsafe.Sizeof(sampleDesc.ReadyEventSeq); got != 8 {
		t.Fatalf("ReadyEventSeq size = %d, want 8 (uint64)", got)
	}
	if got := unsafe.Sizeof(sampleDesc.EvictPinCount); got != 4 {
		t.Fatalf("EvictPinCount size = %d, want 4 (uint32)", got)
	}
	sampleDesc.ReadyEventSeq = (uint64(1) << 40) + 7
	sampleDesc.EvictPinCount = (uint32(1) << 20) + 3
	if sampleDesc.ReadyEventSeq != (uint64(1)<<40)+7 || sampleDesc.EvictPinCount != (uint32(1)<<20)+3 {
		t.Fatalf("unexpected widened field values: %+v", sampleDesc)
	}
	if got := unsafe.Sizeof(ItemRef{}); got != 24 {
		t.Fatalf("unsafe.Sizeof(ItemRef{}) = %d, want 24", got)
	}
	if got := unsafe.Sizeof(indexEntry{}); got != 8 {
		t.Fatalf("unsafe.Sizeof(indexEntry{}) = %d, want 8", got)
	}
	if got := unsafe.Sizeof(scopeEntry{}); got != 72 {
		t.Fatalf("unsafe.Sizeof(scopeEntry{}) = %d, want 72", got)
	}

	// Verify exact 8 KiB span alignment for fixed-size slab pages.
	if got := unsafe.Sizeof(descPage{}); got%8192 != 0 {
		t.Fatalf("descPage size %d is not a multiple of 8 KiB", got)
	}
	if got := unsafe.Sizeof(scopePage{}); got%8192 != 0 {
		t.Fatalf("scopePage size %d is not a multiple of 8 KiB", got)
	}
	if got := unsafe.Sizeof(smallPage{}); got%8192 != 0 {
		t.Fatalf("smallPage size %d is not a multiple of 8 KiB", got)
	}

	// Verify zero Go pointers inside all hot off-GC-scan types so runtime
	// allocates their backing pages in noscan spans.
	for _, sample := range []any{
		Descriptor{},
		descPage{},
		ItemRef{},
		smallChunk{},
		smallPage{},
		deepPage{},
		indexEntry{},
		scopeEntry{},
		scopePage{},
	} {
		rt := reflect.TypeOf(sample)
		if typeContainsPointer(rt) {
			t.Fatalf("type %s contains Go pointers; must be pointer-free", rt)
		}
	}
}

func TestFiveStateTransitionsAndOrdering(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(1)
	ptr := makeTestPtr(1, 2, 3, 4, 100)

	h, d, err := s.Create(ptr, seq.Next())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if d.State != StateEmpty || d.HotLen() != 0 {
		t.Fatalf("initial state=%s hotLen=%d, want empty/0", d.State, d.HotLen())
	}

	// Empty -> Singleton.
	if err := s.PushHot(h, ItemRef{AtMS: 500, ItemIDHash: 1, PayloadRef: 10}); err != nil {
		t.Fatal(err)
	}
	if d.State != StateSingleton || d.HotLen() != 1 {
		t.Fatalf("after 1 push: state=%s hotLen=%d", d.State, d.HotLen())
	}
	if minAt, ok := d.HotMinAtMS(); !ok || minAt != 500 {
		t.Fatalf("singleton minAt=%d ok=%v", minAt, ok)
	}

	// Singleton -> Small (2..16 items), including out-of-order AtMS and FIFO ties.
	if err := s.PushHot(h, ItemRef{AtMS: 300, ItemIDHash: 2, PayloadRef: 20}); err != nil {
		t.Fatal(err)
	}
	if d.State != StateSmall || d.HotLen() != 2 {
		t.Fatalf("after 2 pushes: state=%s hotLen=%d", d.State, d.HotLen())
	}
	if minAt, ok := d.HotMinAtMS(); !ok || minAt != 300 {
		t.Fatalf("small minAt=%d ok=%v", minAt, ok)
	}

	for i := 3; i <= 16; i++ {
		at := int64(400 + (i%3)*100) // repeated AtMS to verify FIFO tie-breaking
		if err := s.PushHot(h, ItemRef{AtMS: at, ItemIDHash: uint64(i), PayloadRef: uint64(i * 10)}); err != nil {
			t.Fatal(err)
		}
		if d.State != StateSmall || d.HotLen() != uint32(i) {
			t.Fatalf("after %d pushes: state=%s hotLen=%d", i, d.State, d.HotLen())
		}
	}
	if st := s.Stats(); st.SmallChunks != 1 || st.DeepPages != 0 {
		t.Fatalf("small stats: chunks=%d deepPages=%d", st.SmallChunks, st.DeepPages)
	}

	// Small -> Deep (17th item, spanning multiple deep pages up to 200 items).
	for i := 17; i <= 200; i++ {
		at := int64(200 + ((200-i)%17)*50)
		if err := s.PushHot(h, ItemRef{AtMS: at, ItemIDHash: uint64(i), PayloadRef: uint64(i * 10)}); err != nil {
			t.Fatal(err)
		}
		if d.State != StateDeep || d.HotLen() != uint32(i) {
			t.Fatalf("after %d pushes: state=%s hotLen=%d", i, d.State, d.HotLen())
		}
	}
	if st := s.Stats(); st.SmallChunks != 0 || st.SmallPages != 0 || st.DeepPages == 0 {
		t.Fatalf("deep stats: smallChunks=%d smallPages=%d deepPages=%d", st.SmallChunks, st.SmallPages, st.DeepPages)
	}

	// Attach cold state while in Deep so draining all hot items transitions
	// Singleton -> ColdOnly instead of Empty.
	if err := s.SetColdState(h, 7, 9999, 42); err != nil {
		t.Fatal(err)
	}
	if cmAt, cmSeq, ok := s.ColdMeta(h); !ok || cmAt != 9999 || cmSeq != 42 {
		t.Fatalf("ColdMeta while deep = (%d, %d, %v)", cmAt, cmSeq, ok)
	}

	// Pop all 200 items, verifying monotonic AtMS, FIFO ties, and Deep -> Small -> Singleton -> ColdOnly.
	var prevAt int64 = -1
	seen := make(map[uint64]bool, 200)
	var sawSmallDemote, sawSingletonDemote bool
	for popped := 1; popped <= 200; popped++ {
		peek, ok := s.PeekHot(h)
		if !ok {
			t.Fatalf("PeekHot failed at pop %d", popped)
		}
		item, ok := s.PopHot(h)
		if !ok || item != peek {
			t.Fatalf("PopHot=%+v ok=%v, peek=%+v", item, ok, peek)
		}
		if item.AtMS < prevAt {
			t.Fatalf("out-of-order pop at %d: %d < %d", popped, item.AtMS, prevAt)
		}
		if seen[item.ItemIDHash] {
			t.Fatalf("duplicate item %d popped", item.ItemIDHash)
		}
		seen[item.ItemIDHash] = true
		prevAt = item.AtMS

		rem := uint32(200 - popped)
		if d.HotLen() != rem {
			t.Fatalf("rem=%d got HotLen=%d", rem, d.HotLen())
		}
		switch {
		case rem > 16:
			if d.State != StateDeep {
				t.Fatalf("rem=%d state=%s, want deep", rem, d.State)
			}
		case rem >= 2:
			if d.State != StateSmall {
				t.Fatalf("rem=%d state=%s, want small", rem, d.State)
			}
			sawSmallDemote = true
		case rem == 1:
			if d.State != StateSingleton {
				t.Fatalf("rem=%d state=%s, want singleton", rem, d.State)
			}
			sawSingletonDemote = true
		case rem == 0:
			if d.State != StateColdOnly {
				t.Fatalf("rem=0 with coldCount=7: state=%s, want cold_only", d.State)
			}
		}
	}
	if !sawSmallDemote || !sawSingletonDemote {
		t.Fatalf("expected Deep->Small->Singleton demotions")
	}
	if st := s.Stats(); st.SmallPages != 0 || st.DeepPages != 0 {
		t.Fatalf("expected all item pages freed: small=%d deep=%d", st.SmallPages, st.DeepPages)
	}

	// Verify ColdOnly preserved ColdMinAtMS and ColdHeadSeq cleanly in Inline.
	if cmAt, cmSeq, ok := d.ColdOnlyMeta(); !ok || cmAt != 9999 || cmSeq != 42 {
		t.Fatalf("ColdOnlyMeta = (%d, %d, %v), want (9999, 42, true)", cmAt, cmSeq, ok)
	}
	// Release must fail closed while ColdCount > 0.
	if err := s.Release(h); !errors.Is(err, ErrQueueNotEmpty) {
		t.Fatalf("Release in StateColdOnly: got %v, want ErrQueueNotEmpty", err)
	}

	// ColdOnly -> Empty.
	if err := s.SetColdState(h, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	if d.State != StateEmpty || d.ColdCount != 0 {
		t.Fatalf("after clearing cold: state=%s coldCount=%d", d.State, d.ColdCount)
	}
	if err := s.Release(h); err != nil {
		t.Fatalf("Release after empty: %v", err)
	}
	if s.Len() != 0 {
		t.Fatalf("Store.Len() = %d, want 0", s.Len())
	}
}

func TestStaleHandleFencingAndReleaseGuards(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(10)

	// Invalid inputs.
	if _, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 1), 0); !errors.Is(err, ErrInvalidQueueID) {
		t.Fatalf("Create(id=0): got %v, want ErrInvalidQueueID", err)
	}
	if _, ok := s.Resolve(InvalidHandle); ok {
		t.Fatal("Resolve(InvalidHandle) succeeded")
	}
	if err := s.Release(InvalidHandle); !errors.Is(err, ErrInvalidHandle) {
		t.Fatalf("Release(InvalidHandle): got %v, want ErrInvalidHandle", err)
	}

	ptr1 := makeTestPtr(1, 1, 1, 1, 1)
	id1 := seq.Next()
	h1, d1, err := s.Create(ptr1, id1)
	if err != nil {
		t.Fatal(err)
	}
	if d1.ColdWheelMinAtMS != EmptyWatermarkMS {
		t.Fatalf("initial ColdWheelMinAtMS = %d, want EmptyWatermarkMS (%d)", d1.ColdWheelMinAtMS, EmptyWatermarkMS)
	}

	// Duplicate pointer and duplicate QueueID must fail cleanly without leaking scope refs.
	if _, _, err := s.Create(ptr1, seq.Next()); !errors.Is(err, ErrDuplicatePointer) {
		t.Fatalf("duplicate pointer: got %v, want ErrDuplicatePointer", err)
	}
	if _, _, err := s.Create(makeTestPtr(2, 2, 2, 2, 2), id1); !errors.Is(err, ErrDuplicateQueueID) {
		t.Fatalf("duplicate id: got %v, want ErrDuplicateQueueID", err)
	}

	// Test every single active guard on Release (fail closed with ErrQueueNotEmpty).
	t.Run("HotLen", func(t *testing.T) {
		if err := s.PushHot(h1, ItemRef{AtMS: 1, ItemIDHash: 1}); err != nil {
			t.Fatal(err)
		}
		if err := s.Release(h1); !errors.Is(err, ErrQueueNotEmpty) {
			t.Fatalf("got %v, want ErrQueueNotEmpty", err)
		}
		_, _ = s.PopHot(h1)
	})
	t.Run("L0Count", func(t *testing.T) {
		d1.L0Count = 1
		if err := s.Release(h1); !errors.Is(err, ErrQueueNotEmpty) {
			t.Fatalf("got %v, want ErrQueueNotEmpty", err)
		}
		d1.L0Count = 0
	})
	t.Run("ColdCount", func(t *testing.T) {
		d1.ColdCount = 1
		if err := s.Release(h1); !errors.Is(err, ErrQueueNotEmpty) {
			t.Fatalf("got %v, want ErrQueueNotEmpty", err)
		}
		d1.ColdCount = 0
	})
	t.Run("ColdWheelCount", func(t *testing.T) {
		d1.ColdWheelCount = 1
		if err := s.Release(h1); !errors.Is(err, ErrQueueNotEmpty) {
			t.Fatalf("got %v, want ErrQueueNotEmpty", err)
		}
		d1.ColdWheelCount = 0
	})
	t.Run("InProgCount", func(t *testing.T) {
		d1.InProgCount = 1
		if err := s.Release(h1); !errors.Is(err, ErrQueueNotEmpty) {
			t.Fatalf("got %v, want ErrQueueNotEmpty", err)
		}
		d1.InProgCount = 0
	})
	t.Run("ProvisionalCount", func(t *testing.T) {
		d1.ProvisionalCount = 1
		if err := s.Release(h1); !errors.Is(err, ErrQueueNotEmpty) {
			t.Fatalf("got %v, want ErrQueueNotEmpty", err)
		}
		d1.ProvisionalCount = 0
	})
	t.Run("EvictPinCount", func(t *testing.T) {
		d1.EvictPinCount = 1
		if err := s.Release(h1); !errors.Is(err, ErrQueueNotEmpty) {
			t.Fatalf("got %v, want ErrQueueNotEmpty", err)
		}
		d1.EvictPinCount = 0
	})

	// Create a second queue on the same page so releasing h1 reuses the live slot
	// without freeing the page, verifying in-page generation increment.
	hKeep, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 2), seq.Next())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Release(h1); err != nil {
		t.Fatalf("Release(h1): %v", err)
	}
	if _, ok := s.Resolve(h1); ok {
		t.Fatal("stale handle h1 resolved after Release")
	}

	h2, _, err := s.Create(ptr1, seq.Next())
	if err != nil {
		t.Fatal(err)
	}
	slot1, _ := h1.Slot()
	slot2, _ := h2.Slot()
	if slot1 != slot2 {
		t.Fatalf("expected slot reuse: slot1=%d slot2=%d", slot1, slot2)
	}
	if h2.Gen() <= h1.Gen() {
		t.Fatalf("expected generation increment on reuse: gen1=%d gen2=%d", h1.Gen(), h2.Gen())
	}
	if _, ok := s.Resolve(h1); ok {
		t.Fatal("stale handle h1 resolved after slot reuse")
	}
	if _, ok := s.Resolve(h2); !ok {
		t.Fatal("fresh handle h2 failed Resolve")
	}

	// Now drain the entire page (releasing both h2 and hKeep) so the page itself
	// is freed and later reallocated, verifying ABA fencing across page release.
	if err := s.Release(h2); err != nil {
		t.Fatal(err)
	}
	if err := s.Release(hKeep); err != nil {
		t.Fatal(err)
	}
	if st := s.Stats(); st.DescPages != 0 || st.Scopes != 0 {
		t.Fatalf("expected full page release: %+v", st)
	}

	h3, _, err := s.Create(ptr1, seq.Next())
	if err != nil {
		t.Fatal(err)
	}
	if h3.Gen() <= h2.Gen() {
		t.Fatalf("expected monotonic generation across page reallocation: gen2=%d gen3=%d", h2.Gen(), h3.Gen())
	}
	if _, ok := s.Resolve(h1); ok {
		t.Fatal("stale h1 resolved after page reallocation")
	}
	if _, ok := s.Resolve(h2); ok {
		t.Fatal("stale h2 resolved after page reallocation")
	}
	if _, ok := s.Resolve(h3); !ok {
		t.Fatal("fresh h3 failed Resolve")
	}
}

// TestDeterministicQueueIDParity verifies pure-function deterministic QueueID
// assignment across two independent replicas applying the same sequence of
// multi-enqueue batches (where one PartitionSeq creates multiple distinct
// queues). Live PartitionSeq replication wiring happens in Phase 5.
func TestDeterministicQueueIDParity(t *testing.T) {
	type batchOp struct {
		partitionSeq uint64
		ptrs         []queue.PointerKey
	}
	batches := []batchOp{
		{partitionSeq: 1, ptrs: []queue.PointerKey{makeTestPtr(1, 1, 1, 1, 1), makeTestPtr(1, 1, 1, 1, 2), makeTestPtr(2, 2, 2, 2, 1)}},
		{partitionSeq: 2, ptrs: []queue.PointerKey{makeTestPtr(1, 1, 1, 1, 2), makeTestPtr(3, 3, 3, 3, 9)}},
		{partitionSeq: 3, ptrs: []queue.PointerKey{makeTestPtr(4, 4, 4, 4, 1), makeTestPtr(4, 4, 4, 4, 2), makeTestPtr(4, 4, 4, 4, 3)}},
	}

	applyBatches := func() (*Store, map[queue.PointerKey]uint64) {
		st := NewStore()
		seq := NewQueueIDSeq(1)
		assigned := make(map[queue.PointerKey]uint64)
		for _, b := range batches {
			_ = b.partitionSeq // one PartitionSeq may create multiple distinct QueueIDs
			for _, ptr := range b.ptrs {
				if _, d, ok := st.LookupByPointer(ptr); ok {
					assigned[ptr] = d.QueueID
					continue
				}
				id := seq.Next()
				if _, _, err := st.Create(ptr, id); err != nil {
					t.Fatalf("Create: %v", err)
				}
				assigned[ptr] = id
			}
		}
		return st, assigned
	}

	primary, primaryIDs := applyBatches()
	follower, followerIDs := applyBatches()

	if len(primaryIDs) != 7 {
		t.Fatalf("expected 7 distinct queues, got %d", len(primaryIDs))
	}
	for ptr, pID := range primaryIDs {
		fID, ok := followerIDs[ptr]
		if !ok || pID != fID {
			t.Fatalf("parity mismatch for %+v: primary=%d follower=%d ok=%v", ptr, pID, fID, ok)
		}
		_, pd, ok := primary.LookupByID(pID)
		if !ok {
			t.Fatalf("primary LookupByID(%d) missing", pID)
		}
		gotPtr, ok := primary.PointerKeyFor(pd)
		if !ok || gotPtr != ptr {
			t.Fatalf("PointerKeyFor mismatch: got %+v want %+v", gotPtr, ptr)
		}
		if _, _, ok := follower.LookupByID(fID); !ok {
			t.Fatalf("follower LookupByID(%d) missing", fID)
		}
	}

	// Verify AdvanceTo after recovery skips already-assigned IDs cleanly.
	recoveredSeq := NewQueueIDSeq(1)
	for _, id := range primaryIDs {
		recoveredSeq.AdvanceTo(id)
	}
	if next := recoveredSeq.Next(); next != 8 {
		t.Fatalf("recoveredSeq.Next() = %d, want 8", next)
	}
}

func TestLazySideTablesAndIntrusiveLRU(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(1)

	handles := make([]QueueHandle, 4)
	for i := range handles {
		h, d, err := s.Create(makeTestPtr(1, 1, 1, 1, uint64(i+1)), seq.Next())
		if err != nil {
			t.Fatal(err)
		}
		if d.HasSideData() || d.IsLRULinked() {
			t.Fatalf("fresh descriptor should not have side data or LRU flags")
		}
		handles[i] = h
	}

	// Verify 0 side-table bytes before any side-table is touched.
	if st := s.Stats(); st.SideTableEntries != 0 || st.SideTableBytes != 0 {
		t.Fatalf("expected 0 side-table bytes when unused, got %+v", st)
	}

	// Populate all 4 side-tables on handles[0].
	h0 := handles[0]
	d0, _ := s.Resolve(h0)
	if err := s.SetLeaseSide(h0, LeaseSide{ProvisionalLeaseUntilMS: 1000, LastReadyLeaseUntilMS: 2000}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetParkSide(h0, ParkSide{WakeAtMS: 3000, LastUnparkedAtMS: 2500}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTelemetrySide(h0, TelemetrySide{HasExecEMA: true, EMAExecMS: 42.5, AckWinIdx: 10, AckWinCur: 5, AckWinPrev: 3, LastAckMS: 4000}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSketchSide(h0, SketchSide{FirstRawKeyHash: 99, FirstKeyCount: 4, FirstKeySample: []byte("k"), HeavyHitters: "opaque"}); err != nil {
		t.Fatal(err)
	}
	if !d0.HasSideData() {
		t.Fatal("expected HasSideData true")
	}

	if v, ok := s.GetLeaseSide(h0); !ok || v.ProvisionalLeaseUntilMS != 1000 || v.LastReadyLeaseUntilMS != 2000 {
		t.Fatalf("GetLeaseSide = %+v %v", v, ok)
	}
	if v, ok := s.GetParkSide(h0); !ok || v.WakeAtMS != 3000 || v.LastUnparkedAtMS != 2500 {
		t.Fatalf("GetParkSide = %+v %v", v, ok)
	}
	if v, ok := s.GetTelemetrySide(h0); !ok || !v.HasExecEMA || v.EMAExecMS != 42.5 || v.AckWinCur != 5 {
		t.Fatalf("GetTelemetrySide = %+v %v", v, ok)
	}
	if v, ok := s.GetSketchSide(h0); !ok || v.FirstRawKeyHash != 99 || string(v.FirstKeySample) != "k" {
		t.Fatalf("GetSketchSide = %+v %v", v, ok)
	}

	// Clearing 3 of 4 keeps HasSideData true; clearing the 4th clears it and nils all maps.
	_ = s.ClearLeaseSide(h0)
	_ = s.ClearParkSide(h0)
	_ = s.ClearTelemetrySide(h0)
	if !d0.HasSideData() {
		t.Fatal("expected HasSideData still true while sketch remains")
	}
	_ = s.ClearSketchSide(h0)
	if d0.HasSideData() {
		t.Fatal("expected HasSideData false when all side entries removed")
	}
	if st := s.Stats(); st.SideTableEntries != 0 || st.SideTableBytes != 0 {
		t.Fatalf("expected 0 side-table bytes after clearing, got %+v", st)
	}

	// Intrusive LRU touch/order/unlink/release.
	for _, h := range handles {
		if !s.TouchLRU(h) {
			t.Fatalf("TouchLRU failed for %v", h)
		}
	}
	// Order head -> tail: [3, 2, 1, 0].
	if s.LRULen() != 4 {
		t.Fatalf("LRULen = %d, want 4", s.LRULen())
	}
	if tail, _, ok := s.PeekLRUTail(); !ok || tail != handles[0] {
		t.Fatalf("tail=%v ok=%v, want handles[0]=%v", tail, ok, handles[0])
	}
	// Touch handles[0] -> moves to head: [0, 3, 2, 1].
	s.TouchLRU(handles[0])
	if head, _, _ := s.PeekLRUHead(); head != handles[0] {
		t.Fatalf("head=%v, want handles[0]", head)
	}
	if tail, _, _ := s.PeekLRUTail(); tail != handles[1] {
		t.Fatalf("tail=%v, want handles[1]", tail)
	}
	// Unlink middle element handles[2] -> [0, 3, 1].
	if !s.UnlinkLRU(handles[2]) {
		t.Fatal("UnlinkLRU(handles[2]) failed")
	}
	if s.LRULen() != 3 {
		t.Fatalf("LRULen = %d, want 3", s.LRULen())
	}
	// Releasing handles[1] with side data cleans up both LRU and side data automatically.
	_ = s.SetParkSide(handles[1], ParkSide{WakeAtMS: 123})
	if err := s.Release(handles[1]); err != nil {
		t.Fatal(err)
	}
	if s.LRULen() != 2 {
		t.Fatalf("LRULen after Release = %d, want 2", s.LRULen())
	}
	if tail, _, _ := s.PeekLRUTail(); tail != handles[3] {
		t.Fatalf("tail after Release = %v, want handles[3]", tail)
	}
	if st := s.Stats(); st.SideTableEntries != 0 || st.SideTableBytes != 0 {
		t.Fatalf("expected side-table cleaned up on Release: %+v", st)
	}
}

func TestPageReleaseAndFullDrainMemoryReturn(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(1)

	const numQueues = 20_000
	handles := make([]QueueHandle, numQueues)
	for i := 0; i < numQueues; i++ {
		h, _, err := s.Create(makeTestPtr(uint64(i+1), uint64(i+1), 1, 1, uint64(i+1)), seq.Next())
		if err != nil {
			t.Fatal(err)
		}
		handles[i] = h
		// Exercise Singleton, Small, and Deep pages.
		nItems := 1
		if i%50 == 0 {
			nItems = 20
		} else if i%10 == 0 {
			nItems = 5
		}
		for k := 0; k < nItems; k++ {
			if err := s.PushHot(h, ItemRef{AtMS: int64(k * 10), ItemIDHash: uint64(i*100 + k)}); err != nil {
				t.Fatal(err)
			}
		}
		if i%25 == 0 {
			_ = s.SetLeaseSide(h, LeaseSide{ProvisionalLeaseUntilMS: 5000})
		}
		s.TouchLRU(h)
	}

	loaded := s.Stats()
	if loaded.Queues != numQueues || loaded.DescPages == 0 || loaded.SmallPages == 0 || loaded.DeepPages == 0 || loaded.ScopePages == 0 {
		t.Fatalf("unexpected loaded stats: %+v", loaded)
	}

	// Drain every queue in reverse / mixed order to exercise middle page nil-linking and trimming.
	for i := numQueues - 1; i >= 0; i-- {
		h := handles[i]
		for {
			if _, ok := s.PopHot(h); !ok {
				break
			}
		}
		if err := s.Release(h); err != nil {
			t.Fatalf("Release(%d): %v", i, err)
		}
	}

	drained := s.Stats()
	if drained.Queues != 0 ||
		drained.DescPages != 0 ||
		drained.SmallChunks != 0 ||
		drained.SmallPages != 0 ||
		drained.DeepPages != 0 ||
		drained.Scopes != 0 ||
		drained.ScopePages != 0 ||
		drained.SideTableEntries != 0 ||
		drained.TotalAccountedBytes() != 0 ||
		s.LRULen() != 0 {
		t.Fatalf("expected 0 retained state and 0 accounted bytes on full drain, got %+v lru=%d", drained, s.LRULen())
	}

	runtime.GC()
	runtime.GC()
	runtime.KeepAlive(s)
}

func TestRandomizedDifferentialAgainstReferenceModel(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	s := NewStore()
	seq := NewQueueIDSeq(1)

	type refItem struct {
		ref ItemRef
		ord uint64
	}
	type refQueue struct {
		ptr       queue.PointerKey
		queueID   uint64
		handle    QueueHandle
		items     []refItem
		coldCount uint32
		coldMinAt int64
		coldSeq   uint64
		lease     *LeaseSide
		park      *ParkSide
		telemetry *TelemetrySide
		sketch    *SketchSide
		inLRU     bool
	}

	model := make(map[queue.PointerKey]*refQueue)
	var activeKeys []queue.PointerKey
	var lruOrder []queue.PointerKey // index 0 = head (MRU), last = tail (LRU)
	var itemOrd uint64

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

	const totalOps = 6000
	for step := 0; step < totalOps; step++ {
		op := rng.Intn(100)
		switch {
		case op < 18 || len(activeKeys) == 0:
			// Create a new queue (sometimes sharing a ScopePath with existing queues).
			tenant := uint64(rng.Intn(40) + 1)
			bucket := uint64(rng.Intn(500) + 1)
			ptr := makeTestPtr(tenant, tenant, 1, tenant%10+1, bucket)
			if _, exists := model[ptr]; exists {
				if _, _, err := s.Create(ptr, seq.Peek()); !errors.Is(err, ErrDuplicatePointer) {
					t.Fatalf("step %d: expected ErrDuplicatePointer, got %v", step, err)
				}
				continue
			}
			id := seq.Next()
			h, d, err := s.Create(ptr, id)
			if err != nil {
				t.Fatalf("step %d: Create: %v", step, err)
			}
			if d.QueueID != id {
				t.Fatalf("step %d: QueueID=%d want %d", step, d.QueueID, id)
			}
			model[ptr] = &refQueue{ptr: ptr, queueID: id, handle: h}
			activeKeys = append(activeKeys, ptr)

		case op < 55:
			// Push 1..4 hot items with random (including out-of-order and tied) AtMS.
			ptr := activeKeys[rng.Intn(len(activeKeys))]
			rq := model[ptr]
			burst := 1 + rng.Intn(4)
			for b := 0; b < burst; b++ {
				itemOrd++
				item := ItemRef{
					AtMS:       int64(rng.Intn(25) * 10),
					ItemIDHash: itemOrd,
					PayloadRef: itemOrd * 13,
				}
				if err := s.PushHot(rq.handle, item); err != nil {
					t.Fatalf("step %d: PushHot: %v", step, err)
				}
				rq.items = append(rq.items, refItem{ref: item, ord: itemOrd})
				sort.Slice(rq.items, func(i, j int) bool {
					if rq.items[i].ref.AtMS != rq.items[j].ref.AtMS {
						return rq.items[i].ref.AtMS < rq.items[j].ref.AtMS
					}
					return rq.items[i].ord < rq.items[j].ord
				})
			}

		case op < 78:
			// Peek + Pop hot item.
			ptr := activeKeys[rng.Intn(len(activeKeys))]
			rq := model[ptr]
			peek, pOK := s.PeekHot(rq.handle)
			got, ok := s.PopHot(rq.handle)
			if len(rq.items) == 0 {
				if pOK || ok {
					t.Fatalf("step %d: expected empty peek/pop, got %v/%v", step, pOK, ok)
				}
			} else {
				want := rq.items[0].ref
				rq.items = rq.items[1:]
				if !pOK || !ok || peek != want || got != want {
					t.Fatalf("step %d: peek=%+v(%v) pop=%+v(%v) want=%+v", step, peek, pOK, got, ok, want)
				}
			}

		case op < 85:
			// Update cold state.
			ptr := activeKeys[rng.Intn(len(activeKeys))]
			rq := model[ptr]
			if rng.Intn(2) == 0 {
				rq.coldCount = uint32(1 + rng.Intn(50))
				rq.coldMinAt = int64(rng.Intn(1000))
				rq.coldSeq = uint64(step + 1)
			} else {
				rq.coldCount = 0
				rq.coldMinAt = 0
				rq.coldSeq = 0
			}
			if err := s.SetColdState(rq.handle, rq.coldCount, rq.coldMinAt, rq.coldSeq); err != nil {
				t.Fatalf("step %d: SetColdState: %v", step, err)
			}

		case op < 91:
			// Mutate or clear lazy side-tables.
			ptr := activeKeys[rng.Intn(len(activeKeys))]
			rq := model[ptr]
			switch rng.Intn(4) {
			case 0:
				if rq.lease == nil {
					v := LeaseSide{ProvisionalLeaseUntilMS: int64(step), LastReadyLeaseUntilMS: int64(step + 5)}
					rq.lease = &v
					_ = s.SetLeaseSide(rq.handle, v)
				} else {
					rq.lease = nil
					_ = s.ClearLeaseSide(rq.handle)
				}
			case 1:
				if rq.park == nil {
					v := ParkSide{WakeAtMS: int64(step * 2)}
					rq.park = &v
					_ = s.SetParkSide(rq.handle, v)
				} else {
					rq.park = nil
					_ = s.ClearParkSide(rq.handle)
				}
			case 2:
				if rq.telemetry == nil {
					v := TelemetrySide{HasExecEMA: true, EMAExecMS: float64(step)}
					rq.telemetry = &v
					_ = s.SetTelemetrySide(rq.handle, v)
				} else {
					rq.telemetry = nil
					_ = s.ClearTelemetrySide(rq.handle)
				}
			case 3:
				if rq.sketch == nil {
					v := SketchSide{FirstRawKeyHash: uint64(step), FirstKeyCount: 1}
					rq.sketch = &v
					_ = s.SetSketchSide(rq.handle, v)
				} else {
					rq.sketch = nil
					_ = s.ClearSketchSide(rq.handle)
				}
			}

		case op < 95:
			// LRU touch or unlink.
			ptr := activeKeys[rng.Intn(len(activeKeys))]
			rq := model[ptr]
			if !rq.inLRU || rng.Intn(3) != 0 {
				if !s.TouchLRU(rq.handle) {
					t.Fatalf("step %d: TouchLRU failed", step)
				}
				rq.inLRU = true
				touchLRU(ptr)
			} else {
				if !s.UnlinkLRU(rq.handle) {
					t.Fatalf("step %d: UnlinkLRU failed", step)
				}
				rq.inLRU = false
				removeLRU(ptr)
			}

		default:
			// Attempt Release (if non-empty, verify ErrQueueNotEmpty; if empty, release and remove).
			idx := rng.Intn(len(activeKeys))
			ptr := activeKeys[idx]
			rq := model[ptr]
			err := s.Release(rq.handle)
			if len(rq.items) > 0 || rq.coldCount > 0 {
				if !errors.Is(err, ErrQueueNotEmpty) {
					t.Fatalf("step %d: expected ErrQueueNotEmpty, got %v", step, err)
				}
			} else {
				if err != nil {
					t.Fatalf("step %d: Release empty queue failed: %v", step, err)
				}
				if _, ok := s.Resolve(rq.handle); ok {
					t.Fatalf("step %d: released handle still resolved", step)
				}
				if rq.inLRU {
					removeLRU(ptr)
				}
				delete(model, ptr)
				activeKeys[idx] = activeKeys[len(activeKeys)-1]
				activeKeys = activeKeys[:len(activeKeys)-1]
			}
		}

		// Periodically cross-check the entire Store against the reference model.
		if step%250 == 0 || step == totalOps-1 {
			if int(s.Len()) != len(model) {
				t.Fatalf("step %d: Store.Len()=%d model=%d", step, s.Len(), len(model))
			}
			if int(s.LRULen()) != len(lruOrder) {
				t.Fatalf("step %d: LRULen()=%d model=%d", step, s.LRULen(), len(lruOrder))
			}
			if len(lruOrder) > 0 {
				headH, _, ok := s.PeekLRUHead()
				if !ok || headH != model[lruOrder[0]].handle {
					t.Fatalf("step %d: LRU head mismatch", step)
				}
				tailH, _, ok := s.PeekLRUTail()
				if !ok || tailH != model[lruOrder[len(lruOrder)-1]].handle {
					t.Fatalf("step %d: LRU tail mismatch", step)
				}
			}
			for ptr, rq := range model {
				hPtr, dPtr, ok := s.LookupByPointer(ptr)
				if !ok || hPtr != rq.handle {
					t.Fatalf("step %d: LookupByPointer mismatch for %+v", step, ptr)
				}
				hID, _, ok := s.LookupByID(rq.queueID)
				if !ok || hID != rq.handle {
					t.Fatalf("step %d: LookupByID mismatch for %d", step, rq.queueID)
				}
				if int(dPtr.HotLen()) != len(rq.items) {
					t.Fatalf("step %d: HotLen=%d want %d", step, dPtr.HotLen(), len(rq.items))
				}
				if dPtr.ColdCount != rq.coldCount {
					t.Fatalf("step %d: ColdCount=%d want %d", step, dPtr.ColdCount, rq.coldCount)
				}
				// Verify exact state classification.
				switch {
				case len(rq.items) == 0 && rq.coldCount == 0:
					if dPtr.State != StateEmpty {
						t.Fatalf("step %d: state=%s want empty", step, dPtr.State)
					}
				case len(rq.items) == 0 && rq.coldCount > 0:
					if dPtr.State != StateColdOnly {
						t.Fatalf("step %d: state=%s want cold_only", step, dPtr.State)
					}
				case len(rq.items) == 1:
					if dPtr.State != StateSingleton {
						t.Fatalf("step %d: state=%s want singleton", step, dPtr.State)
					}
				case len(rq.items) <= smallChunkCap:
					if dPtr.State != StateSmall {
						t.Fatalf("step %d: state=%s want small", step, dPtr.State)
					}
				default:
					if dPtr.State != StateDeep {
						t.Fatalf("step %d: state=%s want deep", step, dPtr.State)
					}
				}
				if rq.coldCount > 0 {
					cMin, cSeq, ok := s.ColdMeta(rq.handle)
					if !ok || cMin != rq.coldMinAt || cSeq != rq.coldSeq {
						t.Fatalf("step %d: ColdMeta=(%d,%d,%v) want (%d,%d,true)", step, cMin, cSeq, ok, rq.coldMinAt, rq.coldSeq)
					}
				}
				if v, ok := s.GetLeaseSide(rq.handle); (rq.lease != nil) != ok || (ok && v != *rq.lease) {
					t.Fatalf("step %d: LeaseSide mismatch", step)
				}
				if v, ok := s.GetParkSide(rq.handle); (rq.park != nil) != ok || (ok && v != *rq.park) {
					t.Fatalf("step %d: ParkSide mismatch", step)
				}
				if v, ok := s.GetTelemetrySide(rq.handle); (rq.telemetry != nil) != ok || (ok && v != *rq.telemetry) {
					t.Fatalf("step %d: TelemetrySide mismatch", step)
				}
			}
		}
	}

	// Drain every remaining queue and confirm exact ordering + zero bytes retained.
	for _, ptr := range activeKeys {
		rq := model[ptr]
		for _, want := range rq.items {
			got, ok := s.PopHot(rq.handle)
			if !ok || got != want.ref {
				t.Fatalf("final drain pop mismatch: got %+v(%v) want %+v", got, ok, want.ref)
			}
		}
		if rq.coldCount > 0 {
			if err := s.SetColdState(rq.handle, 0, 0, 0); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Release(rq.handle); err != nil {
			t.Fatalf("final drain Release: %v", err)
		}
	}
	if st := s.Stats(); st.Queues != 0 || st.TotalAccountedBytes() != 0 || s.LRULen() != 0 {
		t.Fatalf("post-drain non-zero state: %+v lru=%d", st, s.LRULen())
	}
}

// TestGenerationNeverRewindsPastHalfRange is a regression test for P1-2:
// touching or releasing slots on a live gen=1 page when maxGenIssued has
// already advanced past 0x80000002 must never rewind maxGenIssued or
// minNewPageGen.
func TestGenerationNeverRewindsPastHalfRange(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(1)

	h1, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 1), seq.Next())
	if err != nil {
		t.Fatal(err)
	}
	if h1.Gen() != 1 {
		t.Fatalf("h1.Gen() = %d, want 1", h1.Gen())
	}

	// Simulate global generation watermarks having advanced past 0x80000002
	// while page 0 (baseGen = 1) remains live.
	const highGen uint64 = 0x80000005
	s.maxGenIssued = highGen
	s.minNewPageGen = highGen + 1

	// Allocate another slot on live gen=1 page 0.
	h2, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 2), seq.Next())
	if err != nil {
		t.Fatal(err)
	}
	if h2.Gen() != 1 {
		t.Fatalf("h2.Gen() = %d, want 1 on existing gen=1 page", h2.Gen())
	}
	if s.maxGenIssued < highGen || s.minNewPageGen < highGen+1 {
		t.Fatalf("watermarks rewound after alloc on gen=1 page: maxGenIssued=%#x minNewPageGen=%#x", s.maxGenIssued, s.minNewPageGen)
	}

	// Release h2 (in-page release on gen=1 page 0).
	if err := s.Release(h2); err != nil {
		t.Fatal(err)
	}
	if s.maxGenIssued < highGen || s.minNewPageGen < highGen+1 {
		t.Fatalf("watermarks rewound after in-page release: maxGenIssued=%#x minNewPageGen=%#x", s.maxGenIssued, s.minNewPageGen)
	}

	// Reallocate the freed slot (gen=2) on page 0 and release both slots to free page 0.
	h3, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 3), seq.Next())
	if err != nil {
		t.Fatal(err)
	}
	if h3.Gen() != 2 {
		t.Fatalf("h3.Gen() = %d, want 2", h3.Gen())
	}
	if err := s.Release(h3); err != nil {
		t.Fatal(err)
	}
	if err := s.Release(h1); err != nil {
		t.Fatal(err)
	}
	if s.maxGenIssued < highGen || s.minNewPageGen != highGen+1 {
		t.Fatalf("watermarks rewound after freeing gen=1 page: maxGenIssued=%#x minNewPageGen=%#x", s.maxGenIssued, s.minNewPageGen)
	}

	// Fresh page allocated after draining page 0 must pick up highGen+1.
	h4, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 4), seq.Next())
	if err != nil {
		t.Fatal(err)
	}
	if wantGen := gen32(highGen + 1); h4.Gen() != wantGen {
		t.Fatalf("h4.Gen() = %#x, want %#x", h4.Gen(), wantGen)
	}
	if _, ok := s.Resolve(h1); ok {
		t.Fatal("stale h1 resolved after high-gen page reallocation")
	}
	if _, ok := s.Resolve(h2); ok {
		t.Fatal("stale h2 resolved after high-gen page reallocation")
	}
	if _, ok := s.Resolve(h3); ok {
		t.Fatal("stale h3 resolved after high-gen page reallocation")
	}
}

// TestInternalFlagBitsProtected is a regression test for P2-2: SetFlag and
// ClearFlag must never mutate Store-owned flagLRULinked or flagHasSideData bits.
func TestInternalFlagBitsProtected(t *testing.T) {
	s := NewStore()
	h, d, err := s.Create(makeTestPtr(1, 1, 1, 1, 1), 1)
	if err != nil {
		t.Fatal(err)
	}

	// SetFlag(0xFF) must set all caller-controlled flags but leave internal bits clear.
	d.SetFlag(0xFF)
	if d.IsLRULinked() || d.HasSideData() {
		t.Fatalf("SetFlag(0xFF) corrupted internal bits: flags=%#02x", d.Flags)
	}
	if !d.HasFlag(FlagSequential | FlagParked | FlagIsReady | FlagLastReadyAwaiting | FlagColdMetaLoaded | FlagCancelClearedSeq) {
		t.Fatalf("SetFlag(0xFF) did not set caller flags: flags=%#02x", d.Flags)
	}

	// Link into LRU and attach side data via Store methods.
	if !s.TouchLRU(h) {
		t.Fatal("TouchLRU failed")
	}
	if err := s.SetParkSide(h, ParkSide{WakeAtMS: 42}); err != nil {
		t.Fatal(err)
	}
	if !d.IsLRULinked() || !d.HasSideData() {
		t.Fatalf("expected internal bits set by Store: lru=%v side=%v", d.IsLRULinked(), d.HasSideData())
	}

	// ClearFlag(0xFF) must clear all caller flags while preserving Store-owned internal bits.
	d.ClearFlag(0xFF)
	if !d.IsLRULinked() || !d.HasSideData() {
		t.Fatalf("ClearFlag(0xFF) corrupted internal bits: flags=%#02x", d.Flags)
	}
	if d.Flags&^internalFlagMask != 0 {
		t.Fatalf("ClearFlag(0xFF) left caller bits set: flags=%#02x", d.Flags)
	}
}

// TestPopHotCleansOrphanedColdMeta and TestColdMetaReturnsFalseWhenMissing
// verify P2-3 consistency between PopHot, ColdCount, and ColdMeta.
func TestPopHotCleansOrphanedColdMeta(t *testing.T) {
	s := NewStore()
	h, d, err := s.Create(makeTestPtr(1, 1, 1, 1, 1), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PushHot(h, ItemRef{AtMS: 100, ItemIDHash: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetColdState(h, 3, 500, 9); err != nil {
		t.Fatal(err)
	}
	if !d.HasSideData() || s.Stats().SideTableEntries != 1 {
		t.Fatalf("expected coldMetaSide populated: hasSide=%v entries=%d", d.HasSideData(), s.Stats().SideTableEntries)
	}

	// Caller directly clears d.ColdCount = 0 before popping the last hot item.
	d.ColdCount = 0
	if _, ok := s.PopHot(h); !ok {
		t.Fatal("PopHot failed")
	}
	if d.State != StateEmpty {
		t.Fatalf("state=%s, want empty", d.State)
	}
	if d.HasSideData() || s.Stats().SideTableEntries != 0 {
		t.Fatalf("PopHot leaked orphaned coldMetaSide: hasSide=%v entries=%d", d.HasSideData(), s.Stats().SideTableEntries)
	}
}

func TestColdMetaReturnsFalseWhenMissing(t *testing.T) {
	s := NewStore()
	h, d, err := s.Create(makeTestPtr(1, 1, 1, 1, 1), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PushHot(h, ItemRef{AtMS: 100, ItemIDHash: 1}); err != nil {
		t.Fatal(err)
	}
	// Caller increments ColdCount directly without calling SetColdState.
	d.ColdCount = 2
	if minAt, headSeq, ok := s.ColdMeta(h); ok || minAt != 0 || headSeq != 0 {
		t.Fatalf("ColdMeta on missing coldMetaSide = (%d, %d, %v), want (0, 0, false)", minAt, headSeq, ok)
	}
}
