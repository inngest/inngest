package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"sync"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

func TestArenaSizeClassesAndSlabBoundaries(t *testing.T) {
	t.Run("exact_class_boundaries_and_jumbo", func(t *testing.T) {
		a := NewArena(0, true)
		defer func() { _ = a.Close() }()

		cases := []struct {
			name          string
			payloadLen    int
			wantClass     int
			wantBytes     int64
			useMaxPayload bool
		}{
			{name: "zero_payload", payloadLen: 0, wantClass: 0, wantBytes: 256},
			{name: "packed_255", payloadLen: 255 - packedItemHeaderLen - 2, wantClass: 0, wantBytes: 256},
			{name: "packed_256", payloadLen: 256 - packedItemHeaderLen - 2, wantClass: 0, wantBytes: 256},
			{name: "packed_257", payloadLen: 257 - packedItemHeaderLen - 2, wantClass: 1, wantBytes: 512},
			{name: "packed_511", payloadLen: 511 - packedItemHeaderLen - 2, wantClass: 1, wantBytes: 512},
			{name: "packed_512", payloadLen: 512 - packedItemHeaderLen - 2, wantClass: 1, wantBytes: 512},
			{name: "packed_513", payloadLen: 513 - packedItemHeaderLen - 2, wantClass: 2, wantBytes: 1 << 10},
			{name: "packed_1023", payloadLen: 1023 - packedItemHeaderLen - 2, wantClass: 2, wantBytes: 1 << 10},
			{name: "packed_1024", payloadLen: 1024 - packedItemHeaderLen - 2, wantClass: 2, wantBytes: 1 << 10},
			{name: "packed_1025", payloadLen: 1025 - packedItemHeaderLen - 2, wantClass: 3, wantBytes: 2 << 10},
			{name: "packed_2048", payloadLen: 2048 - packedItemHeaderLen - 2, wantClass: 3, wantBytes: 2 << 10},
			{name: "packed_2049", payloadLen: 2049 - packedItemHeaderLen - 2, wantClass: 4, wantBytes: 4 << 10},
			{name: "packed_4095", payloadLen: 4095 - packedItemHeaderLen - 2, wantClass: 4, wantBytes: 4 << 10},
			{name: "packed_4096", payloadLen: 4096 - packedItemHeaderLen - 2, wantClass: 4, wantBytes: 4 << 10},
			{name: "packed_4097", payloadLen: 4097 - packedItemHeaderLen - 2, wantClass: 5, wantBytes: 16 << 10},
			{name: "packed_16KiB", payloadLen: (16 << 10) - packedItemHeaderLen - 2, wantClass: 5, wantBytes: 16 << 10},
			{name: "packed_16KiB_plus_1", payloadLen: (16 << 10) + 1 - packedItemHeaderLen - 2, wantClass: 6, wantBytes: 64 << 10},
			{name: "packed_64KiB", payloadLen: (64 << 10) - packedItemHeaderLen - 2, wantClass: 6, wantBytes: 64 << 10},
			{name: "packed_64KiB_plus_1", payloadLen: (64 << 10) + 1 - packedItemHeaderLen - 2, wantClass: 7, wantBytes: 256 << 10},
			{name: "packed_256KiB", payloadLen: (256 << 10) - packedItemHeaderLen - 2, wantClass: 7, wantBytes: 256 << 10},
			{name: "packed_256KiB_plus_1_jumbo", payloadLen: (256 << 10) + 1 - packedItemHeaderLen - 2, wantClass: arenaJumboClass, wantBytes: (256 << 10) + 4096},
			{name: "max_item_payload_jumbo", payloadLen: queue.MaxItemPayloadBytes, wantClass: arenaJumboClass, wantBytes: int64((packedItemHeaderLen + 2 + queue.MaxItemPayloadBytes + 4095) &^ 4095), useMaxPayload: true},
		}

		id := []byte("id")
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pl := bytes.Repeat([]byte{byte(tc.wantClass + 1)}, tc.payloadLen)
				h, encLen, err := a.AllocPackedItem(id, nil, pl)
				if err != nil {
					t.Fatalf("AllocPackedItem(%d): %v", tc.payloadLen, err)
				}
				class, _, _, _, ok := decodeArenaHandle(h)
				if !ok || class != tc.wantClass {
					t.Fatalf("decoded class=%d ok=%v, want %d", class, ok, tc.wantClass)
				}
				if got := a.AllocatedBytes(); got != tc.wantBytes {
					t.Fatalf("AllocatedBytes=%d, want %d", got, tc.wantBytes)
				}
				if got := arenaChunkBytes(int(encLen)); got != tc.wantBytes {
					t.Fatalf("arenaChunkBytes(%d)=%d, want %d", encLen, got, tc.wantBytes)
				}
				gotID, gotCK, gotPL, err := a.ReadPackedItemCopy(h, encLen)
				if err != nil {
					t.Fatalf("ReadPackedItemCopy: %v", err)
				}
				if !bytes.Equal(gotID, id) || len(gotCK) != 0 || !bytes.Equal(gotPL, pl) {
					t.Fatalf("roundtrip mismatch: id=%q ck=%d plLen=%d", gotID, len(gotCK), len(gotPL))
				}
				if err := a.Free(h); err != nil {
					t.Fatalf("Free: %v", err)
				}
				if a.AllocatedBytes() != 0 || a.AllocatedChunks() != 0 {
					t.Fatalf("expected 0 allocated after Free, got bytes=%d chunks=%d", a.AllocatedBytes(), a.AllocatedChunks())
				}
			})
		}
	})

	t.Run("small_classes_1025_slab_boundary_and_poison", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			class      int
			packedLen  int
			chunkBytes int64
		}{
			{name: "class0_256B", class: 0, packedLen: 200, chunkBytes: 256},
			{name: "class1_512B", class: 1, packedLen: 450, chunkBytes: 512},
			{name: "class2_1KiB", class: 2, packedLen: 900, chunkBytes: 1 << 10},
			{name: "class3_2KiB", class: 3, packedLen: 1400, chunkBytes: 2 << 10},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a := NewArena(0, true)
				defer func() { _ = a.Close() }()

				const totalAllocs = 1025 // slab 0 chunks [0..1023] + slab 1 chunk [0]
				handles := make([]ArenaHandle, totalAllocs)
				encLens := make([]uint32, totalAllocs)
				payloadLen := tc.packedLen - packedItemHeaderLen - 8
				pl := bytes.Repeat([]byte("z"), payloadLen)

				for i := 0; i < totalAllocs; i++ {
					id := []byte(fmt.Sprintf("k-%06d", i))
					h, encLen, err := a.AllocPackedItem(id, nil, pl)
					if err != nil {
						t.Fatalf("AllocPackedItem(%d): %v", i, err)
					}
					class, slabIdx, chunkIdx, tag, ok := decodeArenaHandle(h)
					if !ok || class != tc.class || slabIdx != uint32(i/1024) || chunkIdx != uint16(i%1024) || tag != 1 {
						t.Fatalf("alloc %d decoded=(c=%d s=%d ch=%d tag=%d ok=%v), want (%d,%d,%d,1)",
							i, class, slabIdx, chunkIdx, tag, ok, tc.class, i/1024, i%1024)
					}
					handles[i] = h
					encLens[i] = encLen
				}

				if got := a.AllocatedBytes(); got != int64(totalAllocs)*tc.chunkBytes {
					t.Fatalf("AllocatedBytes=%d, want %d", got, int64(totalAllocs)*tc.chunkBytes)
				}
				if got := a.AllocatedChunks(); got != totalAllocs {
					t.Fatalf("AllocatedChunks=%d, want %d", got, totalAllocs)
				}
				a.mu.RLock()
				slabCount := len(a.slabs[tc.class])
				a.mu.RUnlock()
				if slabCount != 2 {
					t.Fatalf("slabCount=%d, want 2", slabCount)
				}

				// Free chunk 1023 of slab 0 and chunk 0 of slab 1 -> verify poison + stale rejection.
				for _, idx := range []int{1023, 1024} {
					h := handles[idx]
					_, slabIdx, chunkIdx, _, _ := decodeArenaHandle(h)
					if err := a.Free(h); err != nil {
						t.Fatalf("Free(%d): %v", idx, err)
					}
					if _, _, _, err := a.ReadPackedItemCopy(h, encLens[idx]); !errors.Is(err, errArenaInvalidHandle) {
						t.Fatalf("stale ReadPackedItemCopy(%d)=%v, want errArenaInvalidHandle", idx, err)
					}
					a.mu.RLock()
					off := int(chunkIdx) * int(tc.chunkBytes)
					raw := a.slabs[tc.class][slabIdx].data[off : off+int(tc.chunkBytes)]
					for pos := 0; pos < len(raw); pos += 4 {
						if got := binary.BigEndian.Uint32(raw[pos : pos+4]); got != 0xDEADBEEF {
							a.mu.RUnlock()
							t.Fatalf("slot %d offset %d not poisoned: got %#x", idx, pos, got)
						}
					}
					a.mu.RUnlock()
					handles[idx] = InvalidArenaHandle
				}

				for _, h := range handles {
					if h != InvalidArenaHandle {
						if err := a.Free(h); err != nil {
							t.Fatalf("cleanup Free: %v", err)
						}
					}
				}
				if a.AllocatedBytes() != 0 || a.AllocatedChunks() != 0 {
					t.Fatalf("expected 0 allocated after cleanup, got bytes=%d chunks=%d", a.AllocatedBytes(), a.AllocatedChunks())
				}
			})
		}
	})
}

func TestArenaReclaimEmptySlabsAndStaleHandles(t *testing.T) {
	a := NewArena(0, true)
	defer func() { _ = a.Close() }()

	// Allocate 6 full slabs of class 0 (256 B chunks, 1024 chunks/slab, 256 KiB/slab).
	const slabsToMap = arenaMaxWarmEmptySlabsPerClass + 2 // 6 slabs
	const perSlab = 1024
	const total = slabsToMap * perSlab
	slabBytes := int64(slabSizeForClass(0))

	handles := make([]ArenaHandle, total)
	encLens := make([]uint32, total)
	for i := 0; i < total; i++ {
		h, encLen, err := a.AllocPackedItem([]byte("reclaim"), nil, []byte("payload"))
		if err != nil {
			t.Fatalf("AllocPackedItem(%d): %v", i, err)
		}
		handles[i] = h
		encLens[i] = encLen
	}
	if got := a.MappedBytes(); got != int64(slabsToMap)*slabBytes {
		t.Fatalf("MappedBytes=%d, want %d", got, int64(slabsToMap)*slabBytes)
	}

	// Capture handles from slabs 4 and 5 (the surplus slabs that will be reclaimed).
	staleSlab4 := handles[4*perSlab]
	staleSlab4Len := encLens[4*perSlab]
	staleSlab5 := handles[5*perSlab+17]
	staleSlab5Len := encLens[5*perSlab+17]

	for _, h := range handles {
		if err := a.Free(h); err != nil {
			t.Fatalf("Free: %v", err)
		}
	}

	// Bounded reclaim step (maxUnmaps=1) unmaps 1 slab.
	if got := a.ReclaimEmptySlabs(1); got != 1 {
		t.Fatalf("ReclaimEmptySlabs(1)=%d, want 1", got)
	}
	if got := a.MappedBytes(); got != int64(slabsToMap-1)*slabBytes {
		t.Fatalf("MappedBytes after 1 unmap=%d, want %d", got, int64(slabsToMap-1)*slabBytes)
	}

	// Second call reclaims remaining surplus slab, retaining arenaMaxWarmEmptySlabsPerClass warm slabs.
	if got := a.ReclaimEmptySlabs(16); got != 1 {
		t.Fatalf("ReclaimEmptySlabs(16)=%d, want 1", got)
	}
	if got := a.MappedBytes(); got != int64(arenaMaxWarmEmptySlabsPerClass)*slabBytes {
		t.Fatalf("MappedBytes after full reclaim=%d, want %d", got, int64(arenaMaxWarmEmptySlabsPerClass)*slabBytes)
	}
	if got := a.ReclaimEmptySlabs(16); got != 0 {
		t.Fatalf("idempotent ReclaimEmptySlabs=%d, want 0", got)
	}

	// Stale handles targeting unmapped nil slabs MUST safely return errArenaInvalidHandle (never panic).
	for _, st := range []struct {
		h ArenaHandle
		l uint32
	}{
		{staleSlab4, staleSlab4Len},
		{staleSlab5, staleSlab5Len},
	} {
		if _, _, _, err := a.ReadPackedItemCopy(st.h, st.l); !errors.Is(err, errArenaInvalidHandle) {
			t.Fatalf("ReadPackedItemCopy on reclaimed slab=%v, want errArenaInvalidHandle", err)
		}
		if _, err := a.Read(st.h, int(st.l)); !errors.Is(err, errArenaInvalidHandle) {
			t.Fatalf("Read on reclaimed slab=%v, want errArenaInvalidHandle", err)
		}
		if err := a.Free(st.h); !errors.Is(err, errArenaInvalidHandle) {
			t.Fatalf("Free on reclaimed slab=%v, want errArenaInvalidHandle", err)
		}
	}

	// Re-allocating 6 slabs MUST reuse the 2 nil slab slots without growing len(slabs[0]),
	// and stale handles from the prior incarnation of slabs 4 and 5 must STILL fail validation!
	reHandles := make([]ArenaHandle, total)
	for i := 0; i < total; i++ {
		h, _, err := a.AllocPackedItem([]byte("reused"), nil, []byte("new-payload"))
		if err != nil {
			t.Fatalf("re-AllocPackedItem(%d): %v", i, err)
		}
		reHandles[i] = h
	}
	a.mu.RLock()
	slabsLen := len(a.slabs[0])
	freeSlotLen := len(a.freeSlabIdx[0])
	a.mu.RUnlock()
	if slabsLen != slabsToMap || freeSlotLen != 0 {
		t.Fatalf("expected reused slab slots without growth: len(slabs[0])=%d freeSlabIdx=%d, want %d/0",
			slabsLen, freeSlotLen, slabsToMap)
	}
	if _, _, _, err := a.ReadPackedItemCopy(staleSlab4, staleSlab4Len); !errors.Is(err, errArenaInvalidHandle) {
		t.Fatalf("stale handle from prior slab 4 incarnation succeeded after slot reuse: %v", err)
	}
	if _, _, _, err := a.ReadPackedItemCopy(staleSlab5, staleSlab5Len); !errors.Is(err, errArenaInvalidHandle) {
		t.Fatalf("stale handle from prior slab 5 incarnation succeeded after slot reuse: %v", err)
	}
	for _, h := range reHandles {
		if err := a.Free(h); err != nil {
			t.Fatalf("cleanup re-Free: %v", err)
		}
	}
}

func TestArenaSubMinimumCapReturnsErrArenaFull(t *testing.T) {
	for _, capBytes := range []int64{1, 64, 128, 255} {
		a := NewArena(capBytes, true)
		if _, _, err := a.Alloc(1); !errors.Is(err, queue.ErrArenaFull) {
			_ = a.Close()
			t.Fatalf("cap=%d Alloc(1)=%v, want ErrArenaFull", capBytes, err)
		}
		if _, _, err := a.AllocPackedItem([]byte("x"), nil, nil); !errors.Is(err, queue.ErrArenaFull) {
			_ = a.Close()
			t.Fatalf("cap=%d AllocPackedItem=%v, want ErrArenaFull", capBytes, err)
		}
		if _, ok := a.ReservePacked(10); ok {
			_ = a.Close()
			t.Fatalf("cap=%d ReservePacked(10) succeeded, want false", capBytes)
		}
		if a.AllocatedBytes() != 0 || a.MappedBytes() != 0 {
			_ = a.Close()
			t.Fatalf("cap=%d leaked allocations: alloc=%d mapped=%d", capBytes, a.AllocatedBytes(), a.MappedBytes())
		}
		_ = a.Close()
	}
}

func TestArenaHotDensityFourMiB(t *testing.T) {
	ctx := context.Background()
	const fourMiB = 4 << 20
	tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.Cold = nil
		o.MaxHotDRAMBytes = fourMiB
		o.ArenaMaxBytes = fourMiB
		o.MaxKHot = 10_000
		o.MinKHot = 10_000
	})

	now := clk.NowMS()
	ptr := makePtr(9, 1, 9001)
	gid := makeGroupIDWithTS(now, 1)
	payload := bytes.Repeat([]byte("d"), 400) // packed len = 10 + 10 + 400 = 420 B -> Class 1 (512 B)

	const targetMin = 7500
	enqueued := 0
	for i := 0; i < 9000; i++ {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("hd-%07d", i)),
			GroupID: gid,
			AtMS:    now,
			Payload: payload,
		})
		if errors.Is(err, queue.ErrArenaFull) {
			break
		}
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		enqueued++
	}
	if enqueued < targetMin {
		t.Fatalf("concurrently hot 400B items in 4 MiB arena = %d, want >= %d", enqueued, targetMin)
	}
	st := tbl.Stats()
	if st.HotItemCount != int64(enqueued) || st.AllocatedHotChunks != int64(enqueued) {
		t.Fatalf("unexpected stats: %+v (enqueued=%d)", st, enqueued)
	}
	if got := tbl.ArenaAllocatedBytes(); got > fourMiB {
		t.Fatalf("ArenaAllocatedBytes=%d exceeds %d", got, fourMiB)
	}
}

func assertHeadWindowInvariants(t *testing.T, hw *headWindow) {
	t.Helper()
	if hw.root == nil {
		if hw.byID != nil {
			t.Fatalf("inline headWindow has non-nil byID map")
		}
		if hw.count != int(hw.inlineLen) {
			t.Fatalf("inline headWindow count=%d != inlineLen=%d", hw.count, hw.inlineLen)
		}
		if int(hw.inlineLen) > hwInlineCap {
			t.Fatalf("inlineLen=%d > hwInlineCap=%d", hw.inlineLen, hwInlineCap)
		}
		for i := 1; i < int(hw.inlineLen); i++ {
			if !hotEntryLess(hw.inline[i-1], hw.inline[i]) {
				t.Fatalf("inline entries out of order at %d: %+v >= %+v", i, hw.inline[i-1], hw.inline[i])
			}
		}
		var zero hotEntry
		for i := int(hw.inlineLen); i < hwInlineCap; i++ {
			if hw.inline[i] != zero {
				t.Fatalf("vacated inline slot %d not zeroed", i)
			}
		}
	} else {
		if hw.inlineLen != 0 {
			t.Fatalf("tree headWindow has non-zero inlineLen=%d", hw.inlineLen)
		}
		var zero hotEntry
		for i := 0; i < hwInlineCap; i++ {
			if hw.inline[i] != zero {
				t.Fatalf("inline slot %d not zeroed while in tree mode", i)
			}
		}
		if hw.count == 0 {
			t.Fatalf("empty headWindow has non-nil root")
		}
	}
}

func TestHeadWindowInlineAllocsAndHysteresis(t *testing.T) {
	// 1. Verify 0 heap allocations for 1..4 item insert/peek/get/pop cycles.
	for n := 1; n <= hwInlineCap; n++ {
		entries := make([]hotEntry, n)
		for i := 0; i < n; i++ {
			entries[i] = hotEntry{
				AtMS:       int64((n - i) * 10),
				ItemIDHash: coldqueue.ItemKeyFromUint64(uint64(i + 1)),
			}
		}
		hw := newHeadWindow()
		allocs := testing.AllocsPerRun(200, func() {
			for i := 0; i < n; i++ {
				hw.Insert(entries[i])
			}
			_, _ = hw.PeekMin()
			_, _ = hw.PeekMax()
			_, _ = hw.GetByID(entries[0].ItemIDHash)
			for i := 0; i < n; i++ {
				_, _ = hw.PopMin()
			}
		})
		if allocs != 0 {
			t.Fatalf("%d-item inline headWindow cycle allocs = %.1f, want 0", n, allocs)
		}
		if hw.root != nil || hw.byID != nil || hw.inlineLen != 0 || hw.Len() != 0 {
			t.Fatalf("after %d-item inline drain: root=%v byID=%v inlineLen=%d len=%d",
				n, hw.root != nil, hw.byID != nil, hw.inlineLen, hw.Len())
		}
	}

	// 2. Verify promote at 5, zero thrash on 4<->3, and demote at 2.
	hw := newHeadWindow()
	mk := func(id uint64, atMS int64) hotEntry {
		return hotEntry{AtMS: atMS, ItemIDHash: coldqueue.ItemKeyFromUint64(id)}
	}
	for i := uint64(1); i <= 4; i++ {
		if !hw.Insert(mk(i, int64(i*100))) {
			t.Fatalf("Insert %d failed", i)
		}
		if hw.root != nil || hw.byID != nil {
			t.Fatalf("expected inline mode at count=%d", i)
		}
		assertHeadWindowInvariants(t, &hw)
	}

	// 5th item promotes to B-tree root (still no byID map below hwInlineByIDMax).
	if !hw.Insert(mk(5, 500)) {
		t.Fatal("Insert 5 failed")
	}
	if hw.root == nil || hw.byID != nil || hw.inlineLen != 0 {
		t.Fatalf("expected promoted single-leaf root at count=5: root=%v byID=%v inlineLen=%d",
			hw.root != nil, hw.byID != nil, hw.inlineLen)
	}
	assertHeadWindowInvariants(t, &hw)

	// Oscillate between 5 -> 4 -> 3 -> 4 -> 3 -> 4: root stays non-nil (zero demote/promote thrash).
	if _, ok := hw.DeleteByID(coldqueue.ItemKeyFromUint64(5)); !ok {
		t.Fatal("Delete 5 failed")
	}
	rootRef := hw.root
	if rootRef == nil {
		t.Fatal("unexpected demote at count=4")
	}
	for step := 0; step < 20; step++ {
		if _, ok := hw.DeleteByID(coldqueue.ItemKeyFromUint64(4)); !ok {
			t.Fatalf("step %d delete 4 failed", step)
		}
		if hw.root != rootRef {
			t.Fatalf("step %d: root changed at count=3 (thrash)", step)
		}
		if !hw.Insert(mk(4, 400)) {
			t.Fatalf("step %d re-insert 4 failed", step)
		}
		if hw.root != rootRef {
			t.Fatalf("step %d: root changed at count=4 (thrash)", step)
		}
	}

	// Dropping from 3 -> 2 demotes back to inline storage!
	_, _ = hw.DeleteByID(coldqueue.ItemKeyFromUint64(4))
	if hw.root == nil {
		t.Fatal("unexpected demote at count=3")
	}
	_, _ = hw.DeleteByID(coldqueue.ItemKeyFromUint64(3))
	if hw.root != nil || hw.byID != nil || hw.inlineLen != 2 || hw.Len() != 2 {
		t.Fatalf("expected demote to inline at count=2: root=%v byID=%v inlineLen=%d len=%d",
			hw.root != nil, hw.byID != nil, hw.inlineLen, hw.Len())
	}
	assertHeadWindowInvariants(t, &hw)

	// Grow past hwInlineByIDMax so byID is allocated, then drain back to 2 -> demotes and clears byID!
	for i := uint64(3); i <= 16; i++ {
		if !hw.Insert(mk(i, int64(i*100))) {
			t.Fatalf("Insert %d failed", i)
		}
	}
	if hw.root == nil || hw.byID == nil {
		t.Fatal("expected tree + byID at count=16")
	}
	for hw.Len() > hwDemoteThreshold {
		if _, ok := hw.PopMax(); !ok {
			t.Fatal("PopMax failed")
		}
	}
	if hw.root != nil || hw.byID != nil || hw.inlineLen != hwDemoteThreshold {
		t.Fatalf("expected demote with nil byID at count=%d: root=%v byID=%v inlineLen=%d",
			hwDemoteThreshold, hw.root != nil, hw.byID != nil, hw.inlineLen)
	}
	assertHeadWindowInvariants(t, &hw)

	// Drain to 0.
	for hw.Len() > 0 {
		if _, ok := hw.PopMin(); !ok {
			t.Fatal("PopMin failed")
		}
	}
	assertHeadWindowInvariants(t, &hw)
}

func TestHeadWindowDifferentialOracle(t *testing.T) {
	rng := rand.New(rand.NewSource(20261213))
	hw := newHeadWindow()
	var ref []hotEntry
	inRef := make(map[queue.ItemKey]struct{})

	sortRef := func() {
		sort.Slice(ref, func(i, j int) bool {
			return hotEntryLess(ref[i], ref[j])
		})
	}
	removeRefID := func(id queue.ItemKey) (hotEntry, bool) {
		for i, e := range ref {
			if e.ItemIDHash == id {
				ref = append(ref[:i], ref[i+1:]...)
				delete(inRef, id)
				return e, true
			}
		}
		return hotEntry{}, false
	}

	const totalOps = 100_000
	var nextID uint64 = 1
	for op := 0; op < totalOps; op++ {
		// Bias pool size to cross inline (0..4), single-leaf (5..8), byID (9..31), and multi-node (>31).
		choice := rng.Intn(100)
		switch {
		case choice < 38: // Insert (new or duplicate)
			var id queue.ItemKey
			if len(ref) > 0 && rng.Intn(10) == 0 {
				id = ref[rng.Intn(len(ref))].ItemIDHash
			} else {
				id = coldqueue.ItemKeyFromUint64(nextID)
				nextID++
			}
			e := hotEntry{
				AtMS:       int64(rng.Intn(200)),
				ItemIDHash: id,
				EnqueueLSN: uint64(rng.Intn(50) + 1),
				LastMutLSN: uint64(rng.Intn(60) + 1),
				EncodedLen: uint32(100 + rng.Intn(500)),
			}
			got := hw.Insert(e)
			_, existed := inRef[id]
			want := !existed
			if got != want {
				t.Fatalf("op %d Insert: got=%v want=%v", op, got, want)
			}
			if want {
				ref = append(ref, e)
				inRef[id] = struct{}{}
				sortRef()
			}
		case choice < 54: // DeleteByID (hit or miss)
			var id queue.ItemKey
			if len(ref) > 0 && rng.Intn(5) != 0 {
				id = ref[rng.Intn(len(ref))].ItemIDHash
			} else {
				id = coldqueue.ItemKeyFromUint64(nextID + 999_999)
			}
			gotE, gotOK := hw.DeleteByID(id)
			wantE, wantOK := removeRefID(id)
			if gotOK != wantOK || (wantOK && gotE != wantE) {
				t.Fatalf("op %d DeleteByID: got=(%+v,%v) want=(%+v,%v)", op, gotE, gotOK, wantE, wantOK)
			}
		case choice < 66: // PopMin
			gotE, gotOK := hw.PopMin()
			var wantE hotEntry
			wantOK := len(ref) > 0
			if wantOK {
				wantE = ref[0]
				ref = ref[1:]
				delete(inRef, wantE.ItemIDHash)
			}
			if gotOK != wantOK || (wantOK && gotE != wantE) {
				t.Fatalf("op %d PopMin: got=(%+v,%v) want=(%+v,%v)", op, gotE, gotOK, wantE, wantOK)
			}
		case choice < 76: // PopMax
			gotE, gotOK := hw.PopMax()
			var wantE hotEntry
			wantOK := len(ref) > 0
			if wantOK {
				wantE = ref[len(ref)-1]
				ref = ref[:len(ref)-1]
				delete(inRef, wantE.ItemIDHash)
			}
			if gotOK != wantOK || (wantOK && gotE != wantE) {
				t.Fatalf("op %d PopMax: got=(%+v,%v) want=(%+v,%v)", op, gotE, gotOK, wantE, wantOK)
			}
		case choice < 84: // PeekMin / PeekMax / GetByID / HasID
			gotMin, gotMinOK := hw.PeekMin()
			if gotMinOK != (len(ref) > 0) || (gotMinOK && gotMin != ref[0]) {
				t.Fatalf("op %d PeekMin mismatch", op)
			}
			gotMax, gotMaxOK := hw.PeekMax()
			if gotMaxOK != (len(ref) > 0) || (gotMaxOK && gotMax != ref[len(ref)-1]) {
				t.Fatalf("op %d PeekMax mismatch", op)
			}
			if len(ref) > 0 {
				pick := ref[rng.Intn(len(ref))]
				if !hw.HasID(pick.ItemIDHash) {
					t.Fatalf("op %d HasID false for present item", op)
				}
				gotE, ok := hw.GetByID(pick.ItemIDHash)
				if !ok || gotE != pick {
					t.Fatalf("op %d GetByID mismatch: got=(%+v,%v) want=%+v", op, gotE, ok, pick)
				}
			}
		case choice < 90: // PopEvictableTail / PopEvictableTailAfter
			maxCount := 1 + rng.Intn(4)
			maxLSN := uint64(rng.Intn(60) + 1)
			if rng.Intn(2) == 0 {
				got := hw.PopEvictableTail(maxCount, maxLSN, nil)
				var want []hotEntry
				for i := len(ref) - 1; i >= 0 && len(want) < maxCount; i-- {
					if ref[i].mutLSN() <= maxLSN {
						want = append(want, ref[i])
					}
				}
				for _, w := range want {
					removeRefID(w.ItemIDHash)
				}
				if len(got) != len(want) {
					t.Fatalf("op %d PopEvictableTail len=%d want=%d", op, len(got), len(want))
				}
				for i := range want {
					if got[i] != want[i] {
						t.Fatalf("op %d PopEvictableTail[%d]=%+v want=%+v", op, i, got[i], want[i])
					}
				}
			} else {
				minAtMS := int64(rng.Intn(200))
				hasMinID := rng.Intn(2) == 0
				var minID queue.ItemKey
				if hasMinID && len(ref) > 0 {
					minID = ref[rng.Intn(len(ref))].ItemIDHash
				}
				got := hw.PopEvictableTailAfter(maxCount, maxLSN, minAtMS, minID, hasMinID, nil)
				var want []hotEntry
				for i := len(ref) - 1; i >= 0 && len(want) < maxCount; i-- {
					e := ref[i]
					if e.AtMS < minAtMS {
						break
					}
					if e.AtMS == minAtMS {
						if !hasMinID || !minID.Less(e.ItemIDHash) {
							break
						}
					}
					if e.mutLSN() <= maxLSN {
						want = append(want, e)
					}
				}
				for _, w := range want {
					removeRefID(w.ItemIDHash)
				}
				if len(got) != len(want) {
					t.Fatalf("op %d PopEvictableTailAfter len=%d want=%d", op, len(got), len(want))
				}
				for i := range want {
					if got[i] != want[i] {
						t.Fatalf("op %d PopEvictableTailAfter[%d]=%+v want=%+v", op, i, got[i], want[i])
					}
				}
			}
		case choice < 95: // ForEach & ForEachReverse (full or early-stop)
			stopAt := rng.Intn(len(ref) + 2)
			var fwd []hotEntry
			hw.ForEach(func(e hotEntry) bool {
				fwd = append(fwd, e)
				return len(fwd) < stopAt
			})
			wantFwd := min(len(ref), max(1, stopAt))
			if len(ref) == 0 {
				wantFwd = 0
			}
			if len(fwd) != wantFwd {
				t.Fatalf("op %d ForEach len=%d want=%d", op, len(fwd), wantFwd)
			}
			for i := range fwd {
				if fwd[i] != ref[i] {
					t.Fatalf("op %d ForEach[%d] mismatch", op, i)
				}
			}
			var rev []hotEntry
			hw.ForEachReverse(func(e hotEntry) bool {
				rev = append(rev, e)
				return len(rev) < stopAt
			})
			if len(rev) != wantFwd {
				t.Fatalf("op %d ForEachReverse len=%d want=%d", op, len(rev), wantFwd)
			}
			for i := range rev {
				if rev[i] != ref[len(ref)-1-i] {
					t.Fatalf("op %d ForEachReverse[%d] mismatch", op, i)
				}
			}
		default: // Periodic drain-to-0 burst to force repeated inline<->tree transitions
			for len(ref) > 2 {
				gotE, ok := hw.PopMin()
				if !ok || gotE != ref[0] {
					t.Fatalf("op %d drain mismatch", op)
				}
				delete(inRef, ref[0].ItemIDHash)
				ref = ref[1:]
			}
		}

		if hw.Len() != len(ref) {
			t.Fatalf("op %d Len=%d want=%d", op, hw.Len(), len(ref))
		}
		if op%500 == 0 {
			assertHeadWindowInvariants(t, &hw)
		}
	}
	assertHeadWindowInvariants(t, &hw)
}

func TestL0WheelTenThousandPointersZeroInnerMapsAndCompact(t *testing.T) {
	w := newL0Wheel(DefaultL0SlotMaxBytes, DefaultMaxParkTTLMS)
	const (
		totalPtrs  = 10_000
		drainCount = 9_000
		baseMS     = int64(1_700_000_000_000)
	)

	ptrs := make([]queue.PointerKey, totalPtrs)
	keys := make([]queue.ItemKey, totalPtrs)
	for i := 0; i < totalPtrs; i++ {
		ptrs[i] = makePtr(1, uint64(i/256), uint64(i+1))
		keys[i] = testL0ItemKey(uint64(i + 1))
		atMS := baseMS + 10_000 + int64(i%45)*1000
		added, _ := w.Add(ptrs[i], hotEntry{
			AtMS:       atMS,
			ItemIDHash: keys[i],
			EnqueueLSN: uint64(i + 1),
			EncodedLen: 128,
		}, i%10 == 0) // mix wheel slots + farFuture heap
		if !added {
			t.Fatalf("Add(%d) returned false", i)
		}
	}
	assertL0WheelInvariants(t, w)

	// Verify 0 allocations on addLocked + removeLocked for distinct pointers once
	// slab/maps are sized (owning w.mu outside AllocsPerRun so -tags lockrank
	// mutex instrumentation does not distort the allocation count).
	probePtr := makePtr(99, 1, 1)
	probeKey := testL0ItemKey(999_999)
	probeEntry := hotEntry{AtMS: baseMS + 15_000, ItemIDHash: probeKey, EnqueueLSN: 999_999, EncodedLen: 64}
	w.mu.Lock()
	w.addLocked(probePtr, probeEntry, false)
	w.removeLocked(probeKey)
	allocs := testing.AllocsPerRun(200, func() {
		w.addLocked(probePtr, probeEntry, false)
		w.removeLocked(probeKey)
	})
	w.mu.Unlock()
	if allocs != 0 {
		t.Fatalf("per-pointer addLocked+removeLocked allocs = %.1f, want 0 (no inner map allocation)", allocs)
	}

	// Verify HasEarlierForPointer on a multi-item pointer.
	multiPtr := ptrs[totalPtrs-1]
	extraKey := testL0ItemKey(888_888)
	added, _ := w.Add(multiPtr, hotEntry{
		AtMS:       baseMS + 5_000, // strictly earlier than ptrs[totalPtrs-1]'s initial item
		ItemIDHash: extraKey,
		EnqueueLSN: 888_888,
		EncodedLen: 64,
	}, false)
	if !added {
		t.Fatal("Add extra earlier item failed")
	}
	origEnt, ok := w.Get(keys[totalPtrs-1])
	if !ok {
		t.Fatal("Get original item failed")
	}
	if !w.HasEarlierForPointer(multiPtr, origEnt.Entry.AtMS, origEnt.Entry.ItemIDHash) {
		t.Fatal("HasEarlierForPointer returned false when earlier item exists")
	}
	if w.HasEarlierForPointer(multiPtr, baseMS+5_000, extraKey) {
		t.Fatal("HasEarlierForPointer returned true for earliest item")
	}
	// Remove extra item cleanly before draining.
	if _, ok := w.Remove(extraKey); !ok {
		t.Fatal("Remove extraKey failed")
	}

	// Drain 9,000 items via RemoveByPointer and RemoveMatchingForPointer.
	for i := 0; i < drainCount; i++ {
		if i%2 == 0 {
			removed := w.RemoveByPointer(ptrs[i])
			if len(removed) != 1 || removed[0].Entry.ItemIDHash != keys[i] {
				t.Fatalf("RemoveByPointer(%d) got %d items", i, len(removed))
			}
		} else {
			removed := w.RemoveMatchingForPointer(ptrs[i], func(ent l0Entry) bool {
				return ent.Entry.ItemIDHash == keys[i]
			})
			if len(removed) != 1 {
				t.Fatalf("RemoveMatchingForPointer(%d) got %d items", i, len(removed))
			}
		}
	}

	// Detach 50 of the remaining 1,000 items into inTransit BEFORE CompactIfSparse
	// to prove compaction preserves both live and inTransit entries!
	inTransitDue := w.CollectDueL0Limit(baseMS+60_000, 50)
	if len(inTransitDue) != 50 {
		t.Fatalf("CollectDueL0Limit got %d, want 50", len(inTransitDue))
	}
	assertL0WheelInvariants(t, w)

	if !w.CompactIfSparse() {
		t.Fatal("CompactIfSparse returned false with 1,000/10,000 utilization")
	}
	w.mu.Lock()
	compactedLen := len(w.nodes)
	inTransitCnt := w.inTransitCount
	w.mu.Unlock()
	if compactedLen > 2048 || compactedLen != totalPtrs-drainCount {
		t.Fatalf("len(w.nodes) after CompactIfSparse = %d, want %d (<= 2048)", compactedLen, totalPtrs-drainCount)
	}
	if inTransitCnt != 50 {
		t.Fatalf("inTransitCount after CompactIfSparse = %d, want 50", inTransitCnt)
	}
	assertL0WheelInvariants(t, w)

	// Verify all 1,000 remaining items (including all 50 inTransit) are 100% intact.
	for i := drainCount; i < totalPtrs; i++ {
		if !w.Has(keys[i]) {
			t.Fatalf("remaining item %d missing after CompactIfSparse", i)
		}
		got, ok := w.Get(keys[i])
		if !ok || got.Pointer != ptrs[i] || got.Entry.ItemIDHash != keys[i] {
			t.Fatalf("remaining item %d corrupted after CompactIfSparse: %+v ok=%v", i, got, ok)
		}
	}
	// Take half of inTransit, put back the other half to L0.
	for i, ent := range inTransitDue {
		if i < 25 {
			if _, ok := w.TakeInTransit(ent.Entry.ItemIDHash); !ok {
				t.Fatalf("TakeInTransit(%d) failed after CompactIfSparse", i)
			}
		} else {
			if !w.PutBackInTransitToL0(ent) {
				t.Fatalf("PutBackInTransitToL0(%d) failed after CompactIfSparse", i)
			}
		}
	}
	assertL0WheelInvariants(t, w)
}

func TestL0WheelDifferentialOracle(t *testing.T) {
	rng := rand.New(rand.NewSource(20261214))
	// Small slotMaxBytes so both wheel slots and farFuture overflow heap are heavily exercised.
	w := newL0Wheel(512, DefaultMaxParkTTLMS)

	type refEntry struct {
		ent       l0Entry
		inTransit bool
	}
	ref := make(map[queue.ItemKey]*refEntry)

	const (
		numPtrs  = 64
		baseMS   = int64(1_700_000_000_000)
		totalOps = 100_000
	)
	ptrs := make([]queue.PointerKey, numPtrs)
	for i := 0; i < numPtrs; i++ {
		ptrs[i] = makePtr(2, uint64(i/8), uint64(i+1))
	}

	var activeKeys []queue.ItemKey
	removeFromActiveKeys := func(id queue.ItemKey) {
		delete(ref, id)
	}
	pickAnyKey := func() (queue.ItemKey, bool) {
		for len(activeKeys) > 0 {
			i := rng.Intn(len(activeKeys))
			k := activeKeys[i]
			if _, ok := ref[k]; ok {
				return k, true
			}
			activeKeys[i] = activeKeys[len(activeKeys)-1]
			activeKeys = activeKeys[:len(activeKeys)-1]
		}
		return queue.ItemKey{}, false
	}

	var nextID uint64 = 1
	for op := 0; op < totalOps; op++ {
		choice := rng.Intn(100)
		switch {
		case choice < 34: // Add (new or duplicate)
			ptr := ptrs[rng.Intn(numPtrs)]
			var id queue.ItemKey
			if k, ok := pickAnyKey(); ok && rng.Intn(12) == 0 {
				id = k
			} else {
				id = testL0ItemKey(nextID)
				nextID++
			}
			farFuture := rng.Intn(4) == 0
			atMS := baseMS + int64(rng.Intn(120))*1000 + int64(rng.Intn(1000))
			ent := hotEntry{
				AtMS:       atMS,
				ItemIDHash: id,
				EnqueueLSN: uint64(rng.Intn(100) + 1),
				EncodedLen: uint32(64 + rng.Intn(256)),
			}
			gotAdded, gotOverflow := w.Add(ptr, ent, farFuture)
			_, existed := ref[id]
			if gotAdded != !existed {
				t.Fatalf("op %d Add: gotAdded=%v want=%v", op, gotAdded, !existed)
			}
			if gotAdded {
				ref[id] = &refEntry{
					ent: l0Entry{Pointer: ptr, Entry: ent, farFuture: farFuture || gotOverflow},
				}
				activeKeys = append(activeKeys, id)
			}

		case choice < 46: // Remove
			id, ok := pickAnyKey()
			if !ok {
				id = testL0ItemKey(nextID + 777_777)
			}
			gotEnt, gotOK := w.Remove(id)
			re, wantOK := ref[id]
			if gotOK != wantOK {
				t.Fatalf("op %d Remove: gotOK=%v wantOK=%v", op, gotOK, wantOK)
			}
			if wantOK {
				if gotEnt.Entry != re.ent.Entry || gotEnt.Pointer != re.ent.Pointer {
					t.Fatalf("op %d Remove entry mismatch", op)
				}
				removeFromActiveKeys(id)
			}

		case choice < 56: // RemoveIf(sequential=true/false)
			id, ok := pickAnyKey()
			if !ok {
				continue
			}
			seq := rng.Intn(2) == 0
			allowMatch := rng.Intn(4) != 0
			gotEnt, gotOK := w.RemoveIf(id, seq, func(l0Entry) bool { return allowMatch })

			re := ref[id]
			wantOK := allowMatch
			if wantOK && seq {
				for _, other := range ref {
					if other.ent.Pointer == re.ent.Pointer &&
						hotEntryCompareKey(other.ent.Entry, re.ent.Entry.AtMS, re.ent.Entry.ItemIDHash) < 0 {
						wantOK = false
						break
					}
				}
			}
			if gotOK != wantOK {
				t.Fatalf("op %d RemoveIf(seq=%v,match=%v): gotOK=%v wantOK=%v", op, seq, allowMatch, gotOK, wantOK)
			}
			if wantOK {
				if gotEnt.Entry != re.ent.Entry {
					t.Fatalf("op %d RemoveIf entry mismatch", op)
				}
				removeFromActiveKeys(id)
			}

		case choice < 64: // CollectDueL0Limit
			horizon := baseMS + int64(rng.Intn(130))*1000
			limit := 1 + rng.Intn(16)
			due := w.CollectDueL0Limit(horizon, limit)
			if len(due) > limit {
				t.Fatalf("op %d CollectDueL0Limit returned %d > limit %d", op, len(due), limit)
			}
			for _, ent := range due {
				re, ok := ref[ent.Entry.ItemIDHash]
				if !ok || re.inTransit || ent.Entry.AtMS > horizon {
					t.Fatalf("op %d CollectDueL0Limit returned invalid item (ok=%v inTransit=%v atMS=%d horizon=%d)",
						op, ok, ok && re.inTransit, ent.Entry.AtMS, horizon)
				}
				re.inTransit = true
			}

		case choice < 70: // CollectDueForPointer
			ptr := ptrs[rng.Intn(numPtrs)]
			horizon := baseMS + int64(rng.Intn(130))*1000
			due := w.CollectDueForPointer(ptr, horizon)
			wantDue := 0
			for _, re := range ref {
				if re.ent.Pointer == ptr && !re.inTransit && re.ent.Entry.AtMS <= horizon {
					wantDue++
				}
			}
			if len(due) != wantDue {
				t.Fatalf("op %d CollectDueForPointer got %d want %d", op, len(due), wantDue)
			}
			for _, ent := range due {
				re := ref[ent.Entry.ItemIDHash]
				if re == nil || re.inTransit || re.ent.Pointer != ptr || ent.Entry.AtMS > horizon {
					t.Fatalf("op %d CollectDueForPointer invalid item", op)
				}
				re.inTransit = true
			}

		case choice < 78: // TakeInTransit or PutBackInTransit / PutBackInTransitToL0
			id, ok := pickAnyKey()
			if !ok {
				continue
			}
			re := ref[id]
			sub := rng.Intn(3)
			if sub == 0 {
				gotEnt, gotOK := w.TakeInTransit(id)
				if gotOK != re.inTransit {
					t.Fatalf("op %d TakeInTransit: gotOK=%v want=%v", op, gotOK, re.inTransit)
				}
				if gotOK {
					if gotEnt.Entry != re.ent.Entry {
						t.Fatalf("op %d TakeInTransit entry mismatch", op)
					}
					removeFromActiveKeys(id)
				}
			} else if sub == 1 {
				gotOK := w.PutBackInTransit(re.ent)
				if gotOK != re.inTransit {
					t.Fatalf("op %d PutBackInTransit: gotOK=%v want=%v", op, gotOK, re.inTransit)
				}
				if gotOK {
					re.inTransit = false
					re.ent.farFuture = true
				}
			} else {
				gotOK := w.PutBackInTransitToL0(re.ent)
				if gotOK != re.inTransit {
					t.Fatalf("op %d PutBackInTransitToL0: gotOK=%v want=%v", op, gotOK, re.inTransit)
				}
				if gotOK {
					re.inTransit = false
				}
			}

		case choice < 83: // RemoveByPointer
			ptr := ptrs[rng.Intn(numPtrs)]
			removed := w.RemoveByPointer(ptr)
			want := 0
			for id, re := range ref {
				if re.ent.Pointer == ptr {
					want++
					delete(ref, id)
				}
			}
			if len(removed) != want {
				t.Fatalf("op %d RemoveByPointer got %d want %d", op, len(removed), want)
			}

		case choice < 88: // RemoveMatchingForPointer
			ptr := ptrs[rng.Intn(numPtrs)]
			cutoffLSN := uint64(rng.Intn(100) + 1)
			removed := w.RemoveMatchingForPointer(ptr, func(ent l0Entry) bool {
				return ent.Entry.EnqueueLSN <= cutoffLSN
			})
			want := 0
			for id, re := range ref {
				if re.ent.Pointer == ptr && re.ent.Entry.EnqueueLSN <= cutoffLSN {
					want++
					delete(ref, id)
				}
			}
			if len(removed) != want {
				t.Fatalf("op %d RemoveMatchingForPointer got %d want %d", op, len(removed), want)
			}

		case choice < 92: // PeekForPointer & HasEarlierForPointer
			ptr := ptrs[rng.Intn(numPtrs)]
			fromMS := baseMS + int64(rng.Intn(60))*1000
			untilMS := fromMS + int64(rng.Intn(60))*1000
			got := w.PeekForPointer(ptr, fromMS, untilMS)
			want := 0
			for _, re := range ref {
				if re.ent.Pointer == ptr && re.ent.Entry.AtMS >= fromMS && re.ent.Entry.AtMS <= untilMS {
					want++
				}
			}
			if len(got) != want {
				t.Fatalf("op %d PeekForPointer got %d want %d", op, len(got), want)
			}
			probeAt := baseMS + int64(rng.Intn(120))*1000
			probeKey := testL0ItemKey(uint64(rng.Intn(100) + 1))
			gotEarlier := w.HasEarlierForPointer(ptr, probeAt, probeKey)
			wantEarlier := false
			for _, re := range ref {
				if re.ent.Pointer == ptr && hotEntryCompareKey(re.ent.Entry, probeAt, probeKey) < 0 {
					wantEarlier = true
					break
				}
			}
			if gotEarlier != wantEarlier {
				t.Fatalf("op %d HasEarlierForPointer got %v want %v", op, gotEarlier, wantEarlier)
			}

		case choice < 96: // CollectSpillableFuture
			persistedLSN := uint64(rng.Intn(100) + 1)
			spilled := w.CollectSpillableFuture(8, persistedLSN)
			for _, ent := range spilled {
				re, ok := ref[ent.Entry.ItemIDHash]
				if !ok || re.inTransit || ent.Entry.mutLSN() > persistedLSN {
					t.Fatalf("op %d CollectSpillableFuture returned invalid item", op)
				}
				re.inTransit = true
			}

		case choice < 98: // RemoveMatching (global)
			cutoffLSN := uint64(rng.Intn(15) + 1)
			removed := w.RemoveMatching(func(ent l0Entry) bool {
				return ent.Entry.EnqueueLSN <= cutoffLSN
			})
			want := 0
			for id, re := range ref {
				if re.ent.Entry.EnqueueLSN <= cutoffLSN {
					want++
					delete(ref, id)
				}
			}
			if len(removed) != want {
				t.Fatalf("op %d RemoveMatching got %d want %d", op, len(removed), want)
			}

		default: // CompactIfSparse + SnapshotEntries check
			w.CompactIfSparse()
			snap := w.SnapshotEntries()
			if len(snap) != len(ref) {
				t.Fatalf("op %d SnapshotEntries len=%d want=%d", op, len(snap), len(ref))
			}
			for _, ent := range snap {
				re, ok := ref[ent.Entry.ItemIDHash]
				if !ok || re.ent.Entry != ent.Entry {
					t.Fatalf("op %d SnapshotEntries mismatch", op)
				}
			}
			assertL0WheelInvariants(t, w)
		}

		if w.Len() != int64(len(ref)) {
			t.Fatalf("op %d Len=%d want=%d", op, w.Len(), len(ref))
		}
	}
	w.CompactIfSparse()
	assertL0WheelInvariants(t, w)
}

func TestMaintainColdReclaimsEmptyArenaSlabsAndCompactsL0(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.Cold = nil
		o.MaxKHot = 10_000
		o.MinKHot = 10_000
	})
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// 1. Allocate 6 slabs of class 0 via 6*1024 future L0 items (also pushes l0.nodes >= 4096).
	const totalItems = (arenaMaxWarmEmptySlabsPerClass + 2) * 1024 // 6,144
	ptr := makePtr(12, 1, 1201)
	for i := 0; i < totalItems; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("mc-%05d", i)),
			GroupID: gid,
			AtMS:    now + 30_000 + int64(i%1000),
			Payload: []byte("small"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	mappedBefore := tbl.arena.MappedBytes()
	if mappedBefore < int64(arenaMaxWarmEmptySlabsPerClass+2)*int64(slabSizeForClass(0)) {
		t.Fatalf("unexpected mappedBefore=%d", mappedBefore)
	}

	// Cancel pointer -> frees all 6,144 arena chunks and drains l0 to 0 active nodes.
	if err := tbl.CancelPointer(ctx, ptr); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}

	// MaintainCold runs off cmu and reclaims surplus empty arena slabs + compacts sparse l0.nodes!
	if _, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0); err != nil {
		t.Fatalf("MaintainCold: %v", err)
	}
	mappedAfter := tbl.arena.MappedBytes()
	wantMapped := int64(arenaMaxWarmEmptySlabsPerClass) * int64(slabSizeForClass(0))
	if mappedAfter != wantMapped {
		t.Fatalf("MappedBytes after MaintainCold = %d, want %d (before=%d)", mappedAfter, wantMapped, mappedBefore)
	}
	tbl.l0.mu.Lock()
	l0NodesLen := len(tbl.l0.nodes)
	tbl.l0.mu.Unlock()
	if l0NodesLen != 0 {
		t.Fatalf("expected l0.nodes compacted to 0 after MaintainCold, got %d", l0NodesLen)
	}
}

func TestArenaAllocPackedItemConcurrentClose(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 200<<10)
	itemID := []byte("concurrent-close-item")
	ck := []byte("ck")
	for round := 0; round < 32; round++ {
		a := NewArena(0, false)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 16; i++ {
					h, _, err := a.AllocPackedItem(itemID, ck, payload)
					if err != nil {
						return
					}
					_ = a.Free(h)
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_ = a.Close()
		}()
		close(start)
		wg.Wait()
	}
}
