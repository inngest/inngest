package coldqueue

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func TestColdItemPreFilter_DecodeColdItemStreamFiltered(t *testing.T) {
	ptr := PointerHashFromUint64(9001)
	const total = 40
	orig := make([]ColdItem, total)
	var stream []byte
	for i := range total {
		it := makeTestItem(uint64(i+1), ptr, 1000+int64(i), 1000, uint64(i+1), 256)
		orig[i] = it
		var err error
		stream, err = encodeColdItem(stream, it)
		if err != nil {
			t.Fatalf("encodeColdItem(%d): %v", i, err)
		}
	}

	// Single-key filter matching an item after skipCount.
	got, err := decodeColdItemStreamFiltered(stream, 5, singleKeyFilter(orig[17].ItemIDHash))
	if err != nil {
		t.Fatalf("single match: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("single match len=%d, want 1", len(got))
	}
	assertItemsEqual(t, got[0], orig[17])

	// Single-key filter targeting an item before skipCount returns 0 matches.
	got, err = decodeColdItemStreamFiltered(stream, 10, singleKeyFilter(orig[3].ItemIDHash))
	if err != nil {
		t.Fatalf("skipped match: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("skipped match len=%d, want 0", len(got))
	}

	// Multi-key filter matching 3 items.
	byKey := map[ItemKey][]int{
		orig[7].ItemIDHash:  {0},
		orig[20].ItemIDHash: {1},
		orig[39].ItemIDHash: {2},
	}
	got, err = decodeColdItemStreamFiltered(stream, 5, keySetFilter(byKey))
	if err != nil {
		t.Fatalf("multi match: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("multi match len=%d, want 3", len(got))
	}
	assertItemsEqual(t, got[0], orig[7])
	assertItemsEqual(t, got[1], orig[20])
	assertItemsEqual(t, got[2], orig[39])

	// Zero-match filter must do 0 heap allocations.
	missFilter := singleKeyFilter(ItemKeyFromUint64(999_999))
	allocs := testing.AllocsPerRun(50, func() {
		res, derr := decodeColdItemStreamFiltered(stream, 5, missFilter)
		if derr != nil || len(res) != 0 {
			t.Fatalf("0-match: len=%d err=%v", len(res), derr)
		}
	})
	if allocs != 0 {
		t.Fatalf("0-match decodeColdItemStreamFiltered allocs=%.1f, want 0", allocs)
	}

	// Corrupted non-matching record (payload bit flip after skipCount) MUST still return ErrCorruptData.
	corruptPayload := append([]byte(nil), stream...)
	// Flip a byte inside record ~25 (non-matching for orig[17]).
	recSize := len(stream) / total
	corruptPayload[25*recSize+ItemRecordHeaderSize+10] ^= 0xFF
	if _, err := decodeColdItemStreamFiltered(corruptPayload, 5, singleKeyFilter(orig[17].ItemIDHash)); !errors.Is(err, ErrCorruptData) {
		t.Fatalf("corrupted non-matching payload err=%v, want ErrCorruptData", err)
	}

	// Corrupted ItemIDHash in a record MUST still be caught by skipColdItem CRC.
	corruptHash := append([]byte(nil), stream...)
	corruptHash[17*recSize+8] ^= 0x01
	if _, err := decodeColdItemStreamFiltered(corruptHash, 5, singleKeyFilter(orig[17].ItemIDHash)); !errors.Is(err, ErrCorruptData) {
		t.Fatalf("corrupted ItemIDHash err=%v, want ErrCorruptData", err)
	}

	// Truncated trailing header MUST return ErrCorruptData.
	truncated := append(append([]byte(nil), stream...), make([]byte, 16)...)
	if _, err := decodeColdItemStreamFiltered(truncated, 0, missFilter); !errors.Is(err, ErrCorruptData) {
		t.Fatalf("truncated trailing header err=%v, want ErrCorruptData", err)
	}
}

// appendDedicatedOnly puts all items directly into a single dedicated 0x10 block
// (with no preceding 0x11 shared-slab segment). When sealToDisk is true, the
// dedicated RAM buffer is flushed and sealed so subsequent reads exercise
// readDiskDedicatedChunk from disk rather than RAM.
func appendDedicatedOnly(tb testing.TB, s *ODirectFIFOWheelStore, vshard VShardID, ptr PointerHash, now int64, items []ColdItem, sealToDisk bool) []ColdLocHint {
	tb.Helper()
	ctx := context.Background()
	// Seed 1 item (~1.1 KiB >= PromoteThresholdBytes=1) so FlushUpTo writes one 0x11
	// shared slot without spilling into 0x10; subsequent items then start at index 0
	// of a fresh dedicated 0x10 block (consumedIdx == 0).
	seed := []ColdItem{makeTestItem(10_000_000, ptr, now-1000, now-1000, 1, 1024)}
	if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, false, seed); err != nil {
		tb.Fatalf("AppendFIFO(seed): %v", err)
	}
	if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		tb.Fatalf("FlushUpTo(seed): %v", err)
	}
	// Now tier2Bytes > 0 so all items go directly into a fresh dedicated 0x10 RAM buffer.
	hints, err := s.AppendFIFO(vshard, ptr, LaneNormal, false, items)
	if err != nil {
		tb.Fatalf("AppendFIFO(items): %v", err)
	}
	// Drain and retire the seed shared-slab slot so only the dedicated block remains.
	var drained []ColdItem
	if _, err := s.PopFIFO(ctx, vshard, ptr, LaneNormal, len(seed), 0, nil, &drained); err != nil || len(drained) != len(seed) {
		tb.Fatalf("PopFIFO(seed): len=%d err=%v", len(drained), err)
	}
	if sealToDisk {
		s.mu.Lock()
		st := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: LaneNormal}]
		if st == nil || st.dedicated == nil {
			s.mu.Unlock()
			tb.Fatalf("expected active dedicated buffer before sealing")
		}
		if err := s.flushDedicatedLocked(st.dedicated, true); err != nil {
			s.mu.Unlock()
			tb.Fatalf("flushDedicatedLocked(seal): %v", err)
		}
		s.mu.Unlock()
	}
	return hints
}

func TestColdItemPreFilter_ReadItemsBatch_DedicatedDisk(t *testing.T) {
	ctx := context.Background()

	// Build a flushed dedicated 0x10 block spanning > 3 windows (> 192 pages, > 768 KiB).
	s, fs, clk := openTestStore(t, 9101, func(opts *Options) {
		opts.PromoteThresholdBytes = 1
	})
	now := clk.NowMS()
	ptr := PointerHashFromUint64(91010)
	const n = 900
	items := make([]ColdItem, n)
	for i := range n {
		items[i] = makeTestItem(uint64(i+1), ptr, now+int64(i), now, uint64(1000+i), 1024)
	}
	// Duplicate ItemIDHash with higher LastMutLSN placed in a later window.
	dupOrigIdx := 10
	dupNewerIdx := 750
	items[dupNewerIdx] = items[dupOrigIdx]
	items[dupNewerIdx].LastMutLSN = uint64(1000 + n + 500)
	items[dupNewerIdx].Payload = []byte("newer-mutated-payload-in-later-window")

	hints := appendDedicatedOnly(t, s, 1, ptr, now, items, true)

	// Verify dedicated 0x10 block spans multiple 64-page windows.
	if hints[0].BlockType != BlockTypeFIFODedicated || hints[n-1].SlotOrPage < 150 {
		t.Fatalf("expected multi-window dedicated block, first=%+v last=%+v", hints[0], hints[n-1])
	}

	makeReq := func(idx int, mutLSN uint64, hint ColdLocHint) ReadItemReq {
		it := items[idx]
		return ReadItemReq{
			Ptr:        ptr,
			ItemIDHash: it.ItemIDHash,
			EnqueueLSN: it.EnqueueLSN,
			MutLSN:     mutLSN,
			AtMS:       it.AtMS,
			Hint:       hint,
		}
	}

	t.Run("single_match", func(t *testing.T) {
		res, err := s.ReadItemsBatch(ctx, 1, []ReadItemReq{
			makeReq(300, items[300].EnqueueLSN, hints[300]),
		})
		if err != nil || len(res) != 1 || !res[0].Found {
			t.Fatalf("single_match: res=%+v err=%v", res, err)
		}
		assertItemsEqual(t, res[0].Item, items[300])
	})

	t.Run("multi_match_same_window_and_multi_window", func(t *testing.T) {
		// Indices 100 and 120 share a 64-page window; index 820 is in a distant window.
		reqs := []ReadItemReq{
			makeReq(100, items[100].EnqueueLSN, hints[100]),
			makeReq(120, items[120].EnqueueLSN, hints[120]),
			makeReq(820, items[820].EnqueueLSN, hints[820]),
		}
		res, err := s.ReadItemsBatch(ctx, 1, reqs)
		if err != nil {
			t.Fatalf("ReadItemsBatch: %v", err)
		}
		for i, wantIdx := range []int{100, 120, 820} {
			if !res[i].Found {
				t.Fatalf("req %d (idx %d) not found", i, wantIdx)
			}
			assertItemsEqual(t, res[i].Item, items[wantIdx])
		}
	})

	t.Run("isolated_hint_pages_bounded_read", func(t *testing.T) {
		// Two hints >= 64 pages apart: each should trigger an isolated 4-page read.
		before := s.Stats().BytesRead
		reqs := []ReadItemReq{
			makeReq(20, items[20].EnqueueLSN, hints[20]),
			makeReq(800, items[800].EnqueueLSN, hints[800]),
		}
		if hints[800].SlotOrPage-hints[20].SlotOrPage < maxChunkPages {
			t.Fatalf("hints too close: %d vs %d", hints[20].SlotOrPage, hints[800].SlotOrPage)
		}
		res, err := s.ReadItemsBatch(ctx, 1, reqs)
		if err != nil {
			t.Fatalf("ReadItemsBatch: %v", err)
		}
		gotRead := s.Stats().BytesRead - before
		if !res[0].Found || !res[1].Found {
			t.Fatalf("expected both found, got %+v", res)
		}
		assertItemsEqual(t, res[0].Item, items[20])
		assertItemsEqual(t, res[1].Item, items[800])
		// Two 4-page isolated reads = 8 pages (32 KiB), far less than two 64-page windows (512 KiB).
		if gotRead > 16*PageSize {
			t.Fatalf("isolated hints read %d bytes, want <= %d", gotRead, 16*PageSize)
		}
	})

	t.Run("zero_match_multi_window_fallback", func(t *testing.T) {
		// Two absent keys with no hints force multi-window scan across the entire block.
		reqs := []ReadItemReq{
			{Ptr: ptr, ItemIDHash: ItemKeyFromUint64(999_001), EnqueueLSN: 1, MutLSN: 1, AtMS: now},
			{Ptr: ptr, ItemIDHash: ItemKeyFromUint64(999_002), EnqueueLSN: 2, MutLSN: 2, AtMS: now},
		}
		res, err := s.ReadItemsBatch(ctx, 1, reqs)
		if err != nil {
			t.Fatalf("ReadItemsBatch(0-match): %v", err)
		}
		if len(res) != 2 || res[0].Found || res[1].Found {
			t.Fatalf("expected both not found, got %+v", res)
		}
	})

	t.Run("duplicate_item_id_higher_last_mut_lsn", func(t *testing.T) {
		// 1) MutLSN == 0 (unknown): must scan entire block and pick dupNewerIdx (higher LastMutLSN).
		reqsUnknown := []ReadItemReq{
			makeReq(dupOrigIdx, 0, ColdLocHint{}),
			makeReq(500, 0, ColdLocHint{}),
		}
		res, err := s.ReadItemsBatch(ctx, 1, reqsUnknown)
		if err != nil {
			t.Fatalf("ReadItemsBatch(dup MutLSN=0): %v", err)
		}
		if !res[0].Found || !res[1].Found {
			t.Fatalf("expected both found: %+v", res)
		}
		assertItemsEqual(t, res[0].Item, items[dupNewerIdx])
		assertItemsEqual(t, res[1].Item, items[500])

		// 2) MutLSN == newer LastMutLSN with stale hint pointing to older copy:
		// must reject older copy on hinted page and find newer copy in later window!
		reqsKnown := []ReadItemReq{
			makeReq(dupOrigIdx, items[dupNewerIdx].LastMutLSN, hints[dupOrigIdx]),
			makeReq(500, items[500].EnqueueLSN, hints[500]),
		}
		res, err = s.ReadItemsBatch(ctx, 1, reqsKnown)
		if err != nil {
			t.Fatalf("ReadItemsBatch(dup MutLSN=newer): %v", err)
		}
		if !res[0].Found || !res[1].Found {
			t.Fatalf("expected both found: %+v", res)
		}
		assertItemsEqual(t, res[0].Item, items[dupNewerIdx])
		assertItemsEqual(t, res[1].Item, items[500])
	})

	t.Run("corrupted_non_matching_record_detected", func(t *testing.T) {
		// Corrupt a byte on a page inside the 64-page window containing hints[100]..hints[120],
		// specifically on a page between them (non-matching record).
		file := blockFileName(hints[100].BlockID)
		corruptPage := int64(hints[110].SlotOrPage)
		fs.InjectBitRot(file, corruptPage*PageSize+PageFrameSize+ItemRecordHeaderSize+32, 1)
		defer fs.ClearBitRot(file)

		reqs := []ReadItemReq{
			makeReq(100, items[100].EnqueueLSN, hints[100]),
			makeReq(120, items[120].EnqueueLSN, hints[120]),
		}
		_, err := s.ReadItemsBatch(ctx, 1, reqs)
		if !errors.Is(err, ErrCorruptData) {
			t.Fatalf("expected ErrCorruptData on corrupted non-matching record, got %v", err)
		}
	})
}

func TestColdItemPreFilter_ReadItemsBatch_DedicatedRAMUnflushed(t *testing.T) {
	ctx := context.Background()

	// Keep all items in an open unflushed dedicated RAM buffer spanning >2 RAM windows (>512 KiB).
	s, _, clk := openTestStore(t, 9102, func(opts *Options) {
		opts.PromoteThresholdBytes = 1
	})
	now := clk.NowMS()
	ptr := PointerHashFromUint64(91020)
	const n = 600
	items := make([]ColdItem, n)
	for i := range n {
		items[i] = makeTestItem(uint64(i+1), ptr, now+int64(i), now, uint64(1000+i), 1024)
	}
	// Duplicate ItemIDHash with higher LastMutLSN in a later RAM window.
	items[520] = items[15]
	items[520].LastMutLSN = uint64(1000 + n + 900)
	items[520].Payload = []byte("ram-newer-copy")

	hints := appendDedicatedOnly(t, s, 1, ptr, now, items, false)
	// Do NOT seal — verify buffer is still open in RAM so all reads come from RAM (0 disk I/O).
	s.mu.Lock()
	st := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]
	if st == nil || st.dedicated == nil || st.dedicated.detached || st.dedicated.buf == nil {
		s.mu.Unlock()
		t.Fatalf("expected active dedicated RAM buffer")
	}
	db := st.dedicated
	s.mu.Unlock()

	if hints[n-1].SlotOrPage < 130 {
		t.Fatalf("expected >2 RAM windows (>=130 pages), got last page %d", hints[n-1].SlotOrPage)
	}

	makeReq := func(idx int, mutLSN uint64, hint ColdLocHint) ReadItemReq {
		it := items[idx]
		return ReadItemReq{
			Ptr:        ptr,
			ItemIDHash: it.ItemIDHash,
			EnqueueLSN: it.EnqueueLSN,
			MutLSN:     mutLSN,
			AtMS:       it.AtMS,
			Hint:       hint,
		}
	}

	beforeBytes := s.Stats().BytesRead

	// 1. Single match in RAM.
	res, err := s.ReadItemsBatch(ctx, 1, []ReadItemReq{makeReq(50, items[50].EnqueueLSN, hints[50])})
	if err != nil || !res[0].Found {
		t.Fatalf("RAM single match: res=%+v err=%v", res, err)
	}
	assertItemsEqual(t, res[0].Item, items[50])

	// 2. Multi-match spanning >2 RAM windows (unhinted fallback exercises multi-window nextIdx advance!).
	res, err = s.ReadItemsBatch(ctx, 1, []ReadItemReq{
		makeReq(5, items[5].EnqueueLSN, ColdLocHint{}),
		makeReq(300, items[300].EnqueueLSN, ColdLocHint{}),
		makeReq(590, items[590].EnqueueLSN, ColdLocHint{}),
	})
	if err != nil {
		t.Fatalf("RAM multi-window match: %v", err)
	}
	for i, idx := range []int{5, 300, 590} {
		if !res[i].Found {
			t.Fatalf("RAM item %d (idx %d) not found", i, idx)
		}
		assertItemsEqual(t, res[i].Item, items[idx])
	}

	// 3. Zero-match spanning all RAM windows.
	res, err = s.ReadItemsBatch(ctx, 1, []ReadItemReq{
		{Ptr: ptr, ItemIDHash: ItemKeyFromUint64(888_001), EnqueueLSN: 1, MutLSN: 1, AtMS: now},
		{Ptr: ptr, ItemIDHash: ItemKeyFromUint64(888_002), EnqueueLSN: 2, MutLSN: 2, AtMS: now},
	})
	if err != nil || res[0].Found || res[1].Found {
		t.Fatalf("RAM 0-match: res=%+v err=%v", res, err)
	}

	// 4. Duplicate ItemIDHash with MutLSN == 0 picks higher LastMutLSN in later RAM window.
	res, err = s.ReadItemsBatch(ctx, 1, []ReadItemReq{
		makeReq(15, 0, ColdLocHint{}),
		makeReq(400, 0, ColdLocHint{}),
	})
	if err != nil || !res[0].Found || !res[1].Found {
		t.Fatalf("RAM dup match: res=%+v err=%v", res, err)
	}
	assertItemsEqual(t, res[0].Item, items[520])
	assertItemsEqual(t, res[1].Item, items[400])

	if s.Stats().BytesRead != beforeBytes {
		t.Fatalf("unflushed RAM reads unexpectedly performed disk I/O: +%d bytes", s.Stats().BytesRead-beforeBytes)
	}

	// 5. Corrupted non-matching record inside open dedicated RAM buffer MUST be detected.
	s.mu.Lock()
	corruptPage := int(hints[25].SlotOrPage)
	corruptOff := (corruptPage-1)*PageSize + PageFrameSize + ItemRecordHeaderSize + 16
	db.buf[corruptOff] ^= 0xFF
	s.mu.Unlock()

	_, err = s.ReadItemsBatch(ctx, 1, []ReadItemReq{
		makeReq(5, items[5].EnqueueLSN, hints[5]),
		makeReq(40, items[40].EnqueueLSN, hints[40]),
	})
	if !errors.Is(err, ErrCorruptData) {
		t.Fatalf("corrupted non-matching RAM record err=%v, want ErrCorruptData", err)
	}
}

func TestColdItemPreFilter_ReadItemsBatch_SharedSlabAndStagingRAM(t *testing.T) {
	ctx := context.Background()

	s, fs, clk := openTestStore(t, 9103, func(opts *Options) {
		opts.PromoteThresholdBytes = 256 << 10
	})
	now := clk.NowMS()
	ptrDisk := PointerHashFromUint64(91031)
	ptrRAM := PointerHashFromUint64(91032)

	// 1. Flushed 64 KiB shared slab slot (0x11) with 48 items + a duplicate with higher LastMutLSN.
	const nDisk = 48
	diskItems := make([]ColdItem, nDisk)
	for i := range nDisk {
		diskItems[i] = makeTestItem(uint64(i+1), ptrDisk, now+int64(i), now, uint64(i+1), 1024)
	}
	diskItems[40] = diskItems[5]
	diskItems[40].LastMutLSN = 9000
	diskItems[40].Payload = []byte("shared-slab-newer-copy")

	if _, err := s.AppendFIFO(1, ptrDisk, LaneNormal, false, diskItems); err != nil {
		t.Fatalf("AppendFIFO(disk): %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	// Grab the actual flushed shared-slab hint from metadata.
	s.mu.Lock()
	seg := s.fifos[ptrLaneKey{vshard: 1, ptr: ptrDisk, lane: LaneNormal}].segs[0]
	sharedHint := ColdLocHint{
		Valid:      true,
		BlockID:    seg.blockID,
		BlockEpoch: seg.blockEpoch,
		BlockType:  seg.blockType,
		SlotOrPage: seg.slotIdx,
	}
	s.mu.Unlock()
	if sharedHint.BlockType != BlockTypeFIFOSharedSlab {
		t.Fatalf("expected shared slab 0x11, got %v", sharedHint.BlockType)
	}

	// Single match on shared slab.
	res, err := s.ReadItemsBatch(ctx, 1, []ReadItemReq{{
		Ptr: ptrDisk, ItemIDHash: diskItems[20].ItemIDHash,
		EnqueueLSN: diskItems[20].EnqueueLSN, MutLSN: diskItems[20].EnqueueLSN,
		AtMS: diskItems[20].AtMS, Hint: sharedHint,
	}})
	if err != nil || !res[0].Found {
		t.Fatalf("shared single: res=%+v err=%v", res, err)
	}
	assertItemsEqual(t, res[0].Item, diskItems[20])

	// Multi-match + duplicate ItemIDHash (MutLSN=0) + 0-match on shared slab.
	res, err = s.ReadItemsBatch(ctx, 1, []ReadItemReq{
		{Ptr: ptrDisk, ItemIDHash: diskItems[5].ItemIDHash, EnqueueLSN: diskItems[5].EnqueueLSN, MutLSN: 0, AtMS: diskItems[5].AtMS},
		{Ptr: ptrDisk, ItemIDHash: diskItems[30].ItemIDHash, EnqueueLSN: diskItems[30].EnqueueLSN, MutLSN: diskItems[30].EnqueueLSN, AtMS: diskItems[30].AtMS, Hint: sharedHint},
		{Ptr: ptrDisk, ItemIDHash: ItemKeyFromUint64(777_777), EnqueueLSN: 1, MutLSN: 1, AtMS: now, Hint: sharedHint},
	})
	if err != nil {
		t.Fatalf("shared multi: %v", err)
	}
	if !res[0].Found || !res[1].Found || res[2].Found {
		t.Fatalf("shared multi found flags unexpected: %+v", res)
	}
	assertItemsEqual(t, res[0].Item, diskItems[40])
	assertItemsEqual(t, res[1].Item, diskItems[30])

	// 2. Unflushed Tier-1 RAM staging slab.
	const nRAM = 20
	ramItems := make([]ColdItem, nRAM)
	for i := range nRAM {
		ramItems[i] = makeTestItem(uint64(100+i), ptrRAM, now+int64(i), now, uint64(100+i), 512)
	}
	if _, err := s.AppendFIFO(1, ptrRAM, LaneNormal, false, ramItems); err != nil {
		t.Fatalf("AppendFIFO(ram): %v", err)
	}
	res, err = s.ReadItemsBatch(ctx, 1, []ReadItemReq{
		{Ptr: ptrRAM, ItemIDHash: ramItems[2].ItemIDHash, EnqueueLSN: ramItems[2].EnqueueLSN, MutLSN: ramItems[2].EnqueueLSN, AtMS: ramItems[2].AtMS},
		{Ptr: ptrRAM, ItemIDHash: ramItems[18].ItemIDHash, EnqueueLSN: ramItems[18].EnqueueLSN, MutLSN: ramItems[18].EnqueueLSN, AtMS: ramItems[18].AtMS},
		{Ptr: ptrRAM, ItemIDHash: ItemKeyFromUint64(777_888), EnqueueLSN: 1, MutLSN: 1, AtMS: now},
	})
	if err != nil {
		t.Fatalf("staging RAM batch: %v", err)
	}
	if !res[0].Found || !res[1].Found || res[2].Found {
		t.Fatalf("staging RAM found flags unexpected: %+v", res)
	}
	assertItemsEqual(t, res[0].Item, ramItems[2])
	assertItemsEqual(t, res[1].Item, ramItems[18])

	// 3. Corrupted non-matching record inside the 64 KiB shared slab MUST return ErrCorruptData.
	file := blockFileName(sharedHint.BlockID)
	slotOff := int64(PageSize) + int64(sharedHint.SlotOrPage)*SharedSlotSize
	// Corrupt record ~25 (non-matching when looking up diskItems[2]).
	recSize := int64(ItemRecordOverhead + 1024 + len(diskItems[0].ItemID))
	fs.InjectBitRot(file, slotOff+SlotHeaderSize+25*recSize+ItemRecordHeaderSize+16, 1)
	defer fs.ClearBitRot(file)

	_, err = s.ReadItemsBatch(ctx, 1, []ReadItemReq{
		{Ptr: ptrDisk, ItemIDHash: diskItems[2].ItemIDHash, EnqueueLSN: diskItems[2].EnqueueLSN, MutLSN: diskItems[2].EnqueueLSN, AtMS: diskItems[2].AtMS, Hint: sharedHint},
		{Ptr: ptrDisk, ItemIDHash: diskItems[3].ItemIDHash, EnqueueLSN: diskItems[3].EnqueueLSN, MutLSN: diskItems[3].EnqueueLSN, AtMS: diskItems[3].AtMS, Hint: sharedHint},
	})
	if !errors.Is(err, ErrCorruptData) {
		t.Fatalf("corrupted non-matching shared slab record err=%v, want ErrCorruptData", err)
	}
}

func TestPopFIFO_SharedSlabAndStagingStreaming(t *testing.T) {
	ctx := context.Background()

	for _, onDisk := range []bool{false, true} {
		name := "staging_ram"
		if onDisk {
			name = "shared_slab_disk"
		}
		t.Run(name, func(t *testing.T) {
			s, fs, clk := openTestStore(t, 9104, func(opts *Options) {
				opts.PromoteThresholdBytes = 256 << 10
			})
			now := clk.NowMS()
			ptr := PointerHashFromUint64(91040)

			const n = 50
			items := make([]ColdItem, n)
			for i := range n {
				// Non-monotonic AtMS so nextMinAtMS depends on scanning trailing items!
				atMS := now + int64((n-i)*10)
				items[i] = makeTestItem(uint64(i+1), ptr, atMS, now, uint64(i+1), 512)
			}
			if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, items); err != nil {
				t.Fatalf("AppendFIFO: %v", err)
			}
			if onDisk {
				if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
					t.Fatalf("FlushUpTo: %v", err)
				}
			}

			// 1. Pop 1 item with isCanceled == nil -> exact watermark from trailing items.
			var popped []ColdItem
			st1, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 1, 0, nil, &popped)
			if err != nil {
				t.Fatalf("PopFIFO(1): %v", err)
			}
			if st1.ItemsPopped != 1 || len(popped) != 1 {
				t.Fatalf("PopFIFO(1): stats=%+v len=%d", st1, len(popped))
			}
			assertItemsEqual(t, popped[0], items[0])
			wantMin := items[n-1].AtMS
			if st1.NewWatermarkMS != wantMin {
				t.Fatalf("watermark after pop 1 = %d, want %d", st1.NewWatermarkMS, wantMin)
			}

			// 2. Pop 3 items with isCanceled skipping items[1] and items[3].
			canceled := map[ItemKey]bool{
				items[1].ItemIDHash: true,
				items[3].ItemIDHash: true,
			}
			popped = popped[:0]
			st2, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 3, 0, func(it *ColdItem) bool {
				return canceled[it.ItemIDHash]
			}, &popped)
			if err != nil {
				t.Fatalf("PopFIFO(3, canceled): %v", err)
			}
			if st2.ItemsPopped != 3 || st2.ItemsSkipped != 2 || len(st2.SkippedKeys) != 2 {
				t.Fatalf("PopFIFO(3, canceled): stats=%+v", st2)
			}
			assertItemsEqual(t, popped[0], items[2])
			assertItemsEqual(t, popped[1], items[4])
			assertItemsEqual(t, popped[2], items[5])
			if st2.NewWatermarkMS != wantMin {
				t.Fatalf("watermark after pop 3 = %d, want %d", st2.NewWatermarkMS, wantMin)
			}

			// 3. Pop with maxBytes allowing exactly 2 items.
			recBytes := int64(ItemRecordOverhead + len(items[6].ItemID) + len(items[6].ConstraintKeys) + len(items[6].Payload))
			popped = popped[:0]
			st3, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 10, recBytes*2+10, nil, &popped)
			if err != nil {
				t.Fatalf("PopFIFO(maxBytes): %v", err)
			}
			if st3.ItemsPopped != 2 || len(popped) != 2 {
				t.Fatalf("PopFIFO(maxBytes): popped=%d, want 2", st3.ItemsPopped)
			}
			assertItemsEqual(t, popped[0], items[6])
			assertItemsEqual(t, popped[1], items[7])

			// 4. Corrupt a trailing unpopped item -> PopFIFO MUST return ErrCorruptData
			// and MUST NOT advance consumedIdx, append to dst, or leave slab.popping stuck!
			if onDisk {
				s.mu.Lock()
				seg := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}].segs[0]
				origConsumed := seg.consumedIdx
				file := blockFileName(seg.blockID)
				slotOff := int64(PageSize) + int64(seg.slotIdx)*SharedSlotSize
				s.mu.Unlock()

				// Flip a byte in the last item (~item 45).
				fs.InjectBitRot(file, slotOff+SlotHeaderSize+45*recBytes+ItemRecordHeaderSize+16, 1)
				popped = popped[:0]
				_, err = s.PopFIFO(ctx, 1, ptr, LaneNormal, 1, 0, nil, &popped)
				if !errors.Is(err, ErrCorruptData) {
					t.Fatalf("corrupted trailing record err=%v, want ErrCorruptData", err)
				}
				if len(popped) != 0 {
					t.Fatalf("corrupted pop appended %d items, want 0", len(popped))
				}
				s.mu.Lock()
				afterConsumed := seg.consumedIdx
				s.mu.Unlock()
				if afterConsumed != origConsumed {
					t.Fatalf("corrupted pop advanced consumedIdx from %d to %d", origConsumed, afterConsumed)
				}
				fs.ClearBitRot(file)
			} else {
				s.mu.Lock()
				slab := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}].staging
				origConsumed := slab.consumedIdx
				corruptOff := SlotHeaderSize + int(45*recBytes) + ItemRecordHeaderSize + 16
				slab.buf[corruptOff] ^= 0xFF
				s.mu.Unlock()

				popped = popped[:0]
				_, err = s.PopFIFO(ctx, 1, ptr, LaneNormal, 1, 0, nil, &popped)
				if !errors.Is(err, ErrCorruptData) {
					t.Fatalf("corrupted staging trailing record err=%v, want ErrCorruptData", err)
				}
				if len(popped) != 0 {
					t.Fatalf("corrupted staging pop appended %d items, want 0", len(popped))
				}
				s.mu.Lock()
				afterConsumed := slab.consumedIdx
				stillPopping := slab.popping
				slab.buf[corruptOff] ^= 0xFF
				s.mu.Unlock()
				if afterConsumed != origConsumed {
					t.Fatalf("corrupted staging pop advanced consumedIdx from %d to %d", origConsumed, afterConsumed)
				}
				if stillPopping {
					t.Fatalf("corrupted staging pop left slab.popping=true")
				}
			}

			// 5. Drain remaining items and verify ColdEmpty.
			popped = popped[:0]
			stFinal, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 100, 0, nil, &popped)
			if err != nil {
				t.Fatalf("PopFIFO(drain): %v", err)
			}
			if !stFinal.ColdEmpty || len(popped) != n-8 {
				t.Fatalf("drain: empty=%v len=%d want %d", stFinal.ColdEmpty, len(popped), n-8)
			}
			for i, it := range popped {
				assertItemsEqual(t, it, items[8+i])
			}
		})
	}
}

func TestPopColdItemStream_Direct(t *testing.T) {
	ptr := PointerHashFromUint64(91050)
	const total = 40
	orig := make([]ColdItem, total)
	var stream []byte
	for i := range total {
		atMS := int64(2000 - i*10)
		it := makeTestItem(uint64(i+1), ptr, atMS, 1000, uint64(i+1), 256)
		orig[i] = it
		var err error
		stream, err = encodeColdItem(stream, it)
		if err != nil {
			t.Fatalf("encodeColdItem(%d): %v", i, err)
		}
	}
	recSize := len(stream) / total

	// 1. alreadyPopped >= maxItems must stop immediately with 0 items popped,
	// 0 heap allocations, and exact nextMinAtMS over remaining unconsumed records.
	allocs := testing.AllocsPerRun(50, func() {
		res, err := popColdItemStream(stream, 5, LaneNormal, EmptyWatermarkMS, 3, 0, 3, 0, nil)
		if err != nil {
			t.Fatalf("alreadyPopped>=maxItems err: %v", err)
		}
		if len(res.items) != 0 || res.newConsumedIdx != 5 || res.nextMinAtMS != orig[total-1].AtMS {
			t.Fatalf("unexpected res: len=%d consumed=%d min=%d", len(res.items), res.newConsumedIdx, res.nextMinAtMS)
		}
	})
	if allocs != 0 {
		t.Fatalf("popColdItemStream(alreadyPopped>=maxItems) allocs=%.1f, want 0", allocs)
	}

	// 2. Popping 1 item from 40-item stream allocates only for that 1 item
	// (0 allocs for the 34 trailing records).
	pop1Allocs := testing.AllocsPerRun(50, func() {
		res, err := popColdItemStream(stream, 5, LaneNormal, EmptyWatermarkMS, 1, 0, 0, 0, nil)
		if err != nil || len(res.items) != 1 || res.nextMinAtMS != orig[total-1].AtMS {
			t.Fatalf("pop1 res=%+v err=%v", res, err)
		}
	})
	if pop1Allocs > 2 {
		t.Fatalf("popColdItemStream(pop 1 of 40) allocs=%.1f, want <= 2", pop1Allocs)
	}

	// 3. Corrupted skipped prefix (idx < consumedIdx) MUST return ErrCorruptData.
	corruptPrefix := append([]byte(nil), stream...)
	corruptPrefix[2*recSize+ItemRecordHeaderSize+8] ^= 0xFF
	if _, err := popColdItemStream(corruptPrefix, 5, LaneNormal, EmptyWatermarkMS, 1, 0, 0, 0, nil); !errors.Is(err, ErrCorruptData) {
		t.Fatalf("corrupted skipped prefix err=%v, want ErrCorruptData", err)
	}

	// 4. Corrupted trailing record after stopped == true MUST return ErrCorruptData
	// for both isCanceled == nil and isCanceled != nil.
	corruptTail := append([]byte(nil), stream...)
	corruptTail[30*recSize+ItemRecordHeaderSize+8] ^= 0xFF
	if _, err := popColdItemStream(corruptTail, 5, LaneNormal, EmptyWatermarkMS, 1, 0, 0, 0, nil); !errors.Is(err, ErrCorruptData) {
		t.Fatalf("corrupted tail (isCanceled=nil) err=%v, want ErrCorruptData", err)
	}
	if _, err := popColdItemStream(corruptTail, 5, LaneNormal, EmptyWatermarkMS, 1, 0, 0, 0, func(*ColdItem) bool { return false }); !errors.Is(err, ErrCorruptData) {
		t.Fatalf("corrupted tail (isCanceled!=nil) err=%v, want ErrCorruptData", err)
	}
}

func TestPopFIFO_EdgeCases_SharedSlabAndStaging(t *testing.T) {
	ctx := context.Background()

	t.Run("maxBytes_smaller_than_first_item_single_and_multi_segment", func(t *testing.T) {
		s, _, clk := openTestStore(t, 9106, func(opts *Options) {
			opts.PromoteThresholdBytes = 256 << 10
		})
		now := clk.NowMS()
		ptr := PointerHashFromUint64(91061)

		// Segment 1 (flushed shared slab): 1 item of ~1100B.
		seg1 := makeTestItem(1, ptr, now+10, now, 1, 1024)
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{seg1}); err != nil {
			t.Fatalf("AppendFIFO(seg1): %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo(seg1): %v", err)
		}
		// Segment 2 (staging RAM): 2 items of ~1100B each.
		seg2a := makeTestItem(2, ptr, now+20, now, 2, 1024)
		seg2b := makeTestItem(3, ptr, now+30, now, 3, 1024)
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{seg2a, seg2b}); err != nil {
			t.Fatalf("AppendFIFO(seg2): %v", err)
		}

		// maxBytes = 100 (< 1 item size): must pop seg1 (alreadyPopped==0 -> forward progress),
		// then stop BEFORE consuming seg2a (alreadyPopped==1 > 0 -> byteBudgetHit)!
		var popped []ColdItem
		st, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 10, 100, nil, &popped)
		if err != nil {
			t.Fatalf("PopFIFO(tiny maxBytes): %v", err)
		}
		if st.ItemsPopped != 1 || len(popped) != 1 {
			t.Fatalf("expected 1 item popped, got stats=%+v len=%d", st, len(popped))
		}
		assertItemsEqual(t, popped[0], seg1)
		if st.ColdEmpty || st.NewWatermarkMS != seg2a.AtMS {
			t.Fatalf("unexpected remaining state: empty=%v wm=%d want %d", st.ColdEmpty, st.NewWatermarkMS, seg2a.AtMS)
		}

		// Next PopFIFO with tiny maxBytes=100 pops seg2a (1st live item of staging) and leaves seg2b.
		popped = popped[:0]
		st2, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 10, 100, nil, &popped)
		if err != nil {
			t.Fatalf("PopFIFO(tiny maxBytes #2): %v", err)
		}
		if st2.ItemsPopped != 1 || len(popped) != 1 {
			t.Fatalf("expected 1 item popped from staging, got stats=%+v len=%d", st2, len(popped))
		}
		assertItemsEqual(t, popped[0], seg2a)
		if st2.ColdEmpty || st2.NewWatermarkMS != seg2b.AtMS {
			t.Fatalf("unexpected remaining staging state: empty=%v wm=%d want %d", st2.ColdEmpty, st2.NewWatermarkMS, seg2b.AtMS)
		}
	})

	t.Run("lane_priority_stopAtMS_boundary_and_canceled_above_stopAtMS", func(t *testing.T) {
		s, _, clk := openTestStore(t, 9107, func(opts *Options) {
			opts.PromoteThresholdBytes = 256 << 10
		})
		now := clk.NowMS()
		ptr := PointerHashFromUint64(91071)

		// Segment 1 (flushed 0x11 shared slab on LanePriority): items at AtMS 100, 200, 300 (canceled), 400.
		s1Items := []ColdItem{
			makeTestItem(1, ptr, now+100, now, 1, 256),
			makeTestItem(2, ptr, now+200, now, 2, 256),
			makeTestItem(3, ptr, now+300, now, 3, 256), // will be canceled
			makeTestItem(4, ptr, now+400, now, 4, 256),
		}
		if _, err := s.AppendFIFO(1, ptr, LanePriority, false, s1Items); err != nil {
			t.Fatalf("AppendFIFO(s1): %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo(s1): %v", err)
		}
		// Staging slab (LanePriority): item at AtMS 200 (sets stopAtMS = now+200 when popping s1!)
		// and item at AtMS 500.
		stagingItems := []ColdItem{
			makeTestItem(5, ptr, now+200, now, 5, 256),
			makeTestItem(6, ptr, now+500, now, 6, 256),
		}
		if _, err := s.AppendFIFO(1, ptr, LanePriority, false, stagingItems); err != nil {
			t.Fatalf("AppendFIFO(staging): %v", err)
		}

		// Pop 3 items with item 3 (AtMS=300 > stopAtMS=200) canceled:
		// - Iteration 1 picks s1 (minAtMS=100, stopAtMS=200): pops item 1 (100 <= 200),
		//   pops item 2 (200 == stopAtMS, MUST be popped!), skips canceled item 3 (300 > 200,
		//   canceled MUST still be skipped before stopAtMS break!), stops at item 4 (400 > 200).
		// - Iteration 2 picks staging (minAtMS=200, stopAtMS=400): pops item 5 (200 <= 400).
		var popped []ColdItem
		st, err := s.PopFIFO(ctx, 1, ptr, LanePriority, 3, 0, func(it *ColdItem) bool {
			return it.ItemIDHash == s1Items[2].ItemIDHash
		}, &popped)
		if err != nil {
			t.Fatalf("PopFIFO(LanePriority): %v", err)
		}
		if st.ItemsPopped != 3 || st.ItemsSkipped != 1 || len(popped) != 3 {
			t.Fatalf("LanePriority pop stats=%+v len=%d, want popped=3 skipped=1", st, len(popped))
		}
		assertItemsEqual(t, popped[0], s1Items[0])
		assertItemsEqual(t, popped[1], s1Items[1])
		assertItemsEqual(t, popped[2], stagingItems[0])
		if st.NewWatermarkMS != s1Items[3].AtMS {
			t.Fatalf("watermark=%d, want %d (item 4)", st.NewWatermarkMS, s1Items[3].AtMS)
		}
	})

	t.Run("reentrant_isCanceled_disk_shared_and_staging_ram", func(t *testing.T) {
		for _, onDisk := range []bool{false, true} {
			s, _, clk := openTestStore(t, 9108, func(opts *Options) {
				opts.PromoteThresholdBytes = 256 << 10
			})
			now := clk.NowMS()
			ptr := PointerHashFromUint64(91081)
			items := []ColdItem{
				makeTestItem(1, ptr, now+10, now, 1, 256),
				makeTestItem(2, ptr, now+20, now, 2, 256),
				makeTestItem(3, ptr, now+30, now, 3, 256),
			}
			if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, items); err != nil {
				t.Fatalf("AppendFIFO: %v", err)
			}
			if onDisk {
				if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
					t.Fatalf("FlushUpTo: %v", err)
				}
			}

			callbacks := 0
			var popped []ColdItem
			st, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 2, 0, func(it *ColdItem) bool {
				callbacks++
				// Reentrant store reads MUST NOT deadlock on s.mu or activeOffLockIO.
				_ = s.Stats()
				wm := s.ColdWatermarkMS(1, ptr, LaneNormal)
				if wm == EmptyWatermarkMS {
					t.Errorf("unexpected empty watermark inside isCanceled")
				}
				return it.ItemIDHash == items[0].ItemIDHash
			}, &popped)
			if err != nil {
				t.Fatalf("PopFIFO(onDisk=%v): %v", onDisk, err)
			}
			if callbacks != 3 || st.ItemsSkipped != 1 || st.ItemsPopped != 2 {
				t.Fatalf("onDisk=%v callbacks=%d stats=%+v", onDisk, callbacks, st)
			}
		}
	})
}

func TestColdItemPreFilter_ReadItemsBatch_EdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("duplicate_item_id_mixed_mutLSN_in_single_batch", func(t *testing.T) {
		s, _, clk := openTestStore(t, 9109, func(opts *Options) {
			opts.PromoteThresholdBytes = 1
		})
		now := clk.NowMS()
		ptr := PointerHashFromUint64(91091)
		const n = 220
		items := make([]ColdItem, n)
		for i := range n {
			items[i] = makeTestItem(uint64(i+1), ptr, now+int64(i), now, uint64(1000+i), 1024)
		}
		// Place a newer copy of items[10] later in the dedicated block.
		items[180] = items[10]
		items[180].LastMutLSN = 5000
		items[180].Payload = []byte("newer-mixed-batch-copy")

		hints := appendDedicatedOnly(t, s, 1, ptr, now, items, true)

		// Single batch containing THREE requests for the SAME ItemIDHash:
		// req 0 has MutLSN == 0 (unknown -> fallback scans full block, must pick LastMutLSN=5000)
		// req 1 has MutLSN == 5000 (known -> hinted to newer copy, must pick LastMutLSN=5000)
		// req 2 has MutLSN == old EnqueueLSN (known -> shares 64-page window with req 1, sees newer copy >= MutLSN first)
		reqs := []ReadItemReq{
			{Ptr: ptr, ItemIDHash: items[10].ItemIDHash, EnqueueLSN: items[10].EnqueueLSN, MutLSN: 0, AtMS: items[10].AtMS},
			{Ptr: ptr, ItemIDHash: items[10].ItemIDHash, EnqueueLSN: items[10].EnqueueLSN, MutLSN: 5000, AtMS: items[10].AtMS, Hint: hints[180]},
			{Ptr: ptr, ItemIDHash: items[10].ItemIDHash, EnqueueLSN: items[10].EnqueueLSN, MutLSN: items[10].EnqueueLSN, AtMS: items[10].AtMS, Hint: hints[10]},
		}
		res, err := s.ReadItemsBatch(ctx, 1, reqs)
		if err != nil {
			t.Fatalf("ReadItemsBatch: %v", err)
		}
		if len(res) != 3 || !res[0].Found || !res[1].Found || !res[2].Found {
			t.Fatalf("expected all 3 found: %+v", res)
		}
		assertItemsEqual(t, res[0].Item, items[180])
		assertItemsEqual(t, res[1].Item, items[180])
		assertItemsEqual(t, res[2].Item, items[180])
	})

	t.Run("mid_scan_defrag_restart_preserves_filter_and_clears_stale_match", func(t *testing.T) {
		hfs := newHookFS(9110)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		s, err := Open(Options{
			FS:                    hfs,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 1,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = s.Close() }()

		now := clk.NowMS()
		ptr := PointerHashFromUint64(91101)
		// Build a sealed dedicated 0x10 block spanning > 3 windows (~950 KiB).
		const n = 900
		items := make([]ColdItem, n)
		for i := range n {
			items[i] = makeTestItem(uint64(i+1), ptr, now+int64(i), now, uint64(1000+i), 1024)
		}
		appendDedicatedOnly(t, s, 1, ptr, now, items, true)

		// Defrag drops items[0..599] (including items[5] in old Window 1) and keeps
		// items[600..899] (~330 KiB, spanning 2 windows in the replacement block so
		// replacement Window 1 has 0 matching items -> visit(nil, true) clears the
		// stale match for items[5], and replacement Window 2 finds items[880] with
		// the preserved filter!).
		const liveFrom = 600
		liveSet := make(map[ItemKey]bool, n-liveFrom)
		for i := liveFrom; i < n; i++ {
			liveSet[items[i].ItemIDHash] = true
		}

		started := make(chan struct{})
		resume := make(chan struct{})
		finished := make(chan struct{})
		var out []ReadItemResult
		var readErr error
		launched := false

		ds, err := s.DefragStepItems(ctx, DefragOptions{
			NowMS:      now + 10_000,
			MaxDeadLSN: math.MaxUint64,
		}, func(it *ColdItem) bool {
			if !launched && it.ItemIDHash == items[5].ItemIDHash {
				launched = true
				hfs.mu.Lock()
				hfs.onReadAt = func(string, []byte, int64) error {
					hfs.mu.Lock()
					hfs.onReadAt = nil
					hfs.mu.Unlock()
					close(started)
					<-resume
					return nil
				}
				hfs.mu.Unlock()
				go func() {
					defer close(finished)
					reqs := []ReadItemReq{
						{Ptr: ptr, ItemIDHash: items[5].ItemIDHash, EnqueueLSN: items[5].EnqueueLSN, MutLSN: items[5].EnqueueLSN, AtMS: items[5].AtMS},
						{Ptr: ptr, ItemIDHash: items[880].ItemIDHash, EnqueueLSN: items[880].EnqueueLSN, MutLSN: items[880].EnqueueLSN, AtMS: items[880].AtMS},
					}
					out, readErr = s.ReadItemsBatch(ctx, 1, reqs)
				}()
				select {
				case <-started:
				case <-finished:
					t.Fatalf("ReadItemsBatch finished before disk read hook, err=%v", readErr)
				}
			}
			return !liveSet[it.ItemIDHash]
		})
		close(resume)
		if err != nil {
			t.Fatalf("DefragStepItems: %v", err)
		}
		if !launched {
			t.Fatalf("expected defrag to visit items[5] and launch ReadItemsBatch")
		}
		<-finished
		if readErr != nil {
			t.Fatalf("ReadItemsBatch: %v", readErr)
		}
		if s.InspectionStats().Restarts < 1 {
			t.Fatalf("expected Restarts >= 1, got stats=%+v ds=%+v", s.InspectionStats(), ds)
		}
		if len(out) != 2 || out[0].Found || !out[1].Found {
			t.Fatalf("unexpected restart result: out=%+v stats=%+v", out, s.InspectionStats())
		}
		assertItemsEqual(t, out[1].Item, items[880])
	})
}

// BenchmarkReadItemsBatch compares filtered ReadItemsBatch against an
// unfiltered decode baseline on a 256 KiB dedicated window (~200 items, looking
// up 2 items), a 64 KiB shared slab slot, and an unflushed dedicated RAM window.
func BenchmarkReadItemsBatch(b *testing.B) {
	ctx := context.Background()

	b.Run("DedicatedDisk256KiB_Filtered", func(b *testing.B) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		sfs := sim.NewSimFS(sim.NewRand(9201))
		sfs.SetRequireAlignedIO(PageSize)
		s, err := Open(Options{FS: sfs, Clock: clk, SyncIO: true, PromoteThresholdBytes: 1})
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		defer func() { _ = s.Close() }()

		now := clk.NowMS()
		ptr := PointerHashFromUint64(9201)
		// ~200 items × ~1250B = ~250 KiB (fits in 1 × 64-page / 256 KiB window).
		const n = 220
		items := make([]ColdItem, n)
		for i := range n {
			items[i] = makeTestItem(uint64(i+1), ptr, now+int64(i), now, uint64(1000+i), 1100)
		}
		hints := appendDedicatedOnly(b, s, 1, ptr, now, items, true)
		// Pick 2 items ~40 pages apart so both resolve in one 64-page (256 KiB) window.
		reqs := []ReadItemReq{
			{Ptr: ptr, ItemIDHash: items[5].ItemIDHash, EnqueueLSN: items[5].EnqueueLSN, MutLSN: items[5].EnqueueLSN, AtMS: items[5].AtMS, Hint: hints[5]},
			{Ptr: ptr, ItemIDHash: items[150].ItemIDHash, EnqueueLSN: items[150].EnqueueLSN, MutLSN: items[150].EnqueueLSN, AtMS: items[150].AtMS, Hint: hints[150]},
		}

		b.ReportAllocs()
		b.ResetTimer()
		beforeRead := s.Stats().BytesRead
		for b.Loop() {
			res, rerr := s.ReadItemsBatch(ctx, 1, reqs)
			if rerr != nil || len(res) != 2 || !res[0].Found || !res[1].Found {
				b.Fatalf("ReadItemsBatch: res=%+v err=%v", res, rerr)
			}
		}
		if s.Stats().BytesRead == beforeRead {
			b.Fatalf("expected disk reads in DedicatedDisk256KiB_Filtered")
		}
	})

	b.Run("DedicatedDisk256KiB_UnfilteredBaseline", func(b *testing.B) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		sfs := sim.NewSimFS(sim.NewRand(9201))
		sfs.SetRequireAlignedIO(PageSize)
		s, err := Open(Options{FS: sfs, Clock: clk, SyncIO: true, PromoteThresholdBytes: 1})
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		defer func() { _ = s.Close() }()

		now := clk.NowMS()
		ptr := PointerHashFromUint64(9201)
		const n = 220
		items := make([]ColdItem, n)
		for i := range n {
			items[i] = makeTestItem(uint64(i+1), ptr, now+int64(i), now, uint64(1000+i), 1100)
		}
		hints := appendDedicatedOnly(b, s, 1, ptr, now, items, true)
		s.mu.Lock()
		seg := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}].segs[0]
		blockID, blockEpoch, usedPages := seg.blockID, seg.blockEpoch, seg.usedPages
		s.mu.Unlock()
		startPage := hints[5].SlotOrPage
		wantA, wantB := items[5].ItemIDHash, items[150].ItemIDHash

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			decoded, _, _, _, _, _, rerr := s.readDiskDedicatedChunk(
				blockID, blockEpoch, usedPages, startPage, 0, 0,
				dedicatedReadLimits{maxBytes: PagePayloadCapacity},
			)
			if rerr != nil {
				b.Fatalf("readDiskDedicatedChunk: %v", rerr)
			}
			found := 0
			for i := range decoded {
				if decoded[i].ItemIDHash == wantA || decoded[i].ItemIDHash == wantB {
					found++
				}
			}
			if found != 2 {
				b.Fatalf("found=%d, want 2", found)
			}
		}
	})

	b.Run("SharedSlab64KiB_Filtered", func(b *testing.B) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		sfs := sim.NewSimFS(sim.NewRand(9202))
		sfs.SetRequireAlignedIO(PageSize)
		s, err := Open(Options{FS: sfs, Clock: clk, SyncIO: true, PromoteThresholdBytes: 256 << 10})
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		defer func() { _ = s.Close() }()

		now := clk.NowMS()
		ptr := PointerHashFromUint64(9202)
		const n = 50
		items := make([]ColdItem, n)
		for i := range n {
			items[i] = makeTestItem(uint64(i+1), ptr, now+int64(i), now, uint64(i+1), 1024)
		}
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, items); err != nil {
			b.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			b.Fatalf("FlushUpTo: %v", err)
		}
		s.mu.Lock()
		seg := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}].segs[0]
		hint := ColdLocHint{Valid: true, BlockID: seg.blockID, BlockEpoch: seg.blockEpoch, BlockType: seg.blockType, SlotOrPage: seg.slotIdx}
		s.mu.Unlock()

		reqs := []ReadItemReq{
			{Ptr: ptr, ItemIDHash: items[5].ItemIDHash, EnqueueLSN: items[5].EnqueueLSN, MutLSN: items[5].EnqueueLSN, AtMS: items[5].AtMS, Hint: hint},
			{Ptr: ptr, ItemIDHash: items[40].ItemIDHash, EnqueueLSN: items[40].EnqueueLSN, MutLSN: items[40].EnqueueLSN, AtMS: items[40].AtMS, Hint: hint},
		}

		b.ReportAllocs()
		b.ResetTimer()
		beforeRead := s.Stats().BytesRead
		for b.Loop() {
			res, rerr := s.ReadItemsBatch(ctx, 1, reqs)
			if rerr != nil || len(res) != 2 || !res[0].Found || !res[1].Found {
				b.Fatalf("ReadItemsBatch: res=%+v err=%v", res, rerr)
			}
		}
		if s.Stats().BytesRead == beforeRead {
			b.Fatalf("expected disk reads in SharedSlab64KiB_Filtered")
		}
	})

	b.Run("SharedSlab64KiB_UnfilteredBaseline", func(b *testing.B) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		sfs := sim.NewSimFS(sim.NewRand(9202))
		sfs.SetRequireAlignedIO(PageSize)
		s, err := Open(Options{FS: sfs, Clock: clk, SyncIO: true, PromoteThresholdBytes: 256 << 10})
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		defer func() { _ = s.Close() }()

		now := clk.NowMS()
		ptr := PointerHashFromUint64(9202)
		const n = 50
		items := make([]ColdItem, n)
		for i := range n {
			items[i] = makeTestItem(uint64(i+1), ptr, now+int64(i), now, uint64(i+1), 1024)
		}
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, items); err != nil {
			b.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			b.Fatalf("FlushUpTo: %v", err)
		}
		s.mu.Lock()
		seg := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}].segs[0]
		blockID, blockEpoch, slotIdx := seg.blockID, seg.blockEpoch, seg.slotIdx
		s.mu.Unlock()
		wantA, wantB := items[5].ItemIDHash, items[40].ItemIDHash

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			decoded, _, rerr := s.readDiskSegmentItemsFrom(blockID, blockEpoch, BlockTypeFIFOSharedSlab, slotIdx, 0, 0)
			if rerr != nil {
				b.Fatalf("readDiskSegmentItemsFrom: %v", rerr)
			}
			found := 0
			for i := range decoded {
				if decoded[i].ItemIDHash == wantA || decoded[i].ItemIDHash == wantB {
					found++
				}
			}
			if found != 2 {
				b.Fatalf("found=%d, want 2", found)
			}
		}
	})

	b.Run("DedicatedRAM256KiB_Filtered", func(b *testing.B) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		sfs := sim.NewSimFS(sim.NewRand(9203))
		sfs.SetRequireAlignedIO(PageSize)
		s, err := Open(Options{FS: sfs, Clock: clk, SyncIO: true, PromoteThresholdBytes: 1})
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		defer func() { _ = s.Close() }()

		now := clk.NowMS()
		ptr := PointerHashFromUint64(9203)
		const n = 220
		items := make([]ColdItem, n)
		for i := range n {
			items[i] = makeTestItem(uint64(i+1), ptr, now+int64(i), now, uint64(1000+i), 1100)
		}
		hints := appendDedicatedOnly(b, s, 1, ptr, now, items, false)
		reqs := []ReadItemReq{
			{Ptr: ptr, ItemIDHash: items[5].ItemIDHash, EnqueueLSN: items[5].EnqueueLSN, MutLSN: items[5].EnqueueLSN, AtMS: items[5].AtMS, Hint: hints[5]},
			{Ptr: ptr, ItemIDHash: items[150].ItemIDHash, EnqueueLSN: items[150].EnqueueLSN, MutLSN: items[150].EnqueueLSN, AtMS: items[150].AtMS, Hint: hints[150]},
		}

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			res, rerr := s.ReadItemsBatch(ctx, 1, reqs)
			if rerr != nil || len(res) != 2 || !res[0].Found || !res[1].Found {
				b.Fatalf("ReadItemsBatch(RAM): res=%+v err=%v", res, rerr)
			}
		}
	})

	b.Run("DedicatedRAM256KiB_UnfilteredBaseline", func(b *testing.B) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		sfs := sim.NewSimFS(sim.NewRand(9203))
		sfs.SetRequireAlignedIO(PageSize)
		s, err := Open(Options{FS: sfs, Clock: clk, SyncIO: true, PromoteThresholdBytes: 1})
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		defer func() { _ = s.Close() }()

		now := clk.NowMS()
		ptr := PointerHashFromUint64(9203)
		const n = 220
		items := make([]ColdItem, n)
		for i := range n {
			items[i] = makeTestItem(uint64(i+1), ptr, now+int64(i), now, uint64(1000+i), 1100)
		}
		hints := appendDedicatedOnly(b, s, 1, ptr, now, items, false)
		s.mu.Lock()
		db := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}].dedicated
		s.mu.Unlock()
		startPage := hints[5].SlotOrPage
		wantA, wantB := items[5].ItemIDHash, items[150].ItemIDHash

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			s.mu.Lock()
			chunk, cerr := snapshotDedicatedRAMChunkLocked(db, startPage, 0, 0, 0, 0, false)
			s.mu.Unlock()
			if cerr != nil {
				b.Fatalf("snapshotDedicatedRAMChunkLocked: %v", cerr)
			}
			decoded, _, _, _, _, rerr := decodeDedicatedRAMChunk(chunk)
			if rerr != nil {
				b.Fatalf("decodeDedicatedRAMChunk: %v", rerr)
			}
			found := 0
			for i := range decoded {
				if decoded[i].ItemIDHash == wantA || decoded[i].ItemIDHash == wantB {
					found++
				}
			}
			if found != 2 {
				b.Fatalf("found=%d, want 2", found)
			}
		}
	})
}

func BenchmarkPopFIFO_SharedSlab64KiB_Pop1(b *testing.B) {
	ptr := PointerHashFromUint64(9204)
	const n = 50
	var stream []byte
	for i := range n {
		it := makeTestItem(uint64(i+1), ptr, 1000+int64(i), 1000, uint64(i+1), 1024)
		var err error
		stream, err = encodeColdItem(stream, it)
		if err != nil {
			b.Fatalf("encodeColdItem: %v", err)
		}
	}

	b.Run("Streaming_popColdItemStream", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			res, err := popColdItemStream(stream, 0, LaneNormal, EmptyWatermarkMS, 1, 0, 0, 0, nil)
			if err != nil || len(res.items) != 1 || res.nextMinAtMS != 1001 {
				b.Fatalf("popColdItemStream: len=%d min=%d err=%v", len(res.items), res.nextMinAtMS, err)
			}
		}
	})

	b.Run("Unbounded_decodeColdItemStreamFrom", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			items, err := decodeColdItemStreamFrom(stream, 0)
			if err != nil || len(items) != n {
				b.Fatalf("decodeColdItemStreamFrom: len=%d err=%v", len(items), err)
			}
		}
	})
}
