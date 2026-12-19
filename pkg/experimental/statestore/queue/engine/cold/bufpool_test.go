package coldqueue

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func TestColdBufPoolBucketsAndGrowth(t *testing.T) {
	cases := []struct {
		size    int
		wantIdx int
		wantCap int
		wantOK  bool
	}{
		{0, 0, 16 << 10, true},
		{1, 0, 16 << 10, true},
		{16 << 10, 0, 16 << 10, true},
		{(16 << 10) + 1, 1, 32 << 10, true},
		{SharedSlotSize, 2, 64 << 10, true},
		{int(maxChunkPages) * PageSize, 4, 256 << 10, true},
		{DataPagesPerBlock * PageSize, 8, 4 << 20, true},
		{BlockSize, 8, 4 << 20, true},
		{BlockSize + 1, -1, 0, false},
	}
	for _, tc := range cases {
		idx, c, ok := coldBufBucketForSize(tc.size)
		if idx != tc.wantIdx || c != tc.wantCap || ok != tc.wantOK {
			t.Fatalf("coldBufBucketForSize(%d) = (%d, %d, %v), want (%d, %d, %v)",
				tc.size, idx, c, ok, tc.wantIdx, tc.wantCap, tc.wantOK)
		}
	}

	// Verify appendColdBuf grows across power-of-2 buckets preserving data.
	p := getColdBufZeroLen(16 << 10)
	defer func() { putColdBuf(p) }()

	chunk := bytes.Repeat([]byte{0x5A}, 10<<10)
	var expected []byte
	for i := 0; i < 8; i++ {
		p = appendColdBuf(p, chunk)
		expected = append(expected, chunk...)
	}
	if !bytes.Equal(*p, expected) {
		t.Fatalf("appendColdBuf data mismatch (len=%d, want=%d)", len(*p), len(expected))
	}
	if cap(*p) != 128<<10 {
		t.Fatalf("appendColdBuf cap = %d, want %d", cap(*p), 128<<10)
	}

	// Oversized buffer falls back cleanly without panicking on putColdBuf.
	big := getColdBuf(BlockSize + PageSize)
	if len(*big) != BlockSize+PageSize {
		t.Fatalf("oversized len = %d, want %d", len(*big), BlockSize+PageSize)
	}
	putColdBuf(big)
}

func TestDecodeColdItemSingleSlabThreeIndexSlicing(t *testing.T) {
	ptr := PointerHashFromUint64(42)
	orig := makeTestItem(1, ptr, 1000, 1000, 7, 128)
	orig.ItemID = []byte("item-alpha-001")
	orig.ConstraintKeys = []byte("ck-beta-002")
	orig.Payload = []byte("payload-gamma-003-secret-data")

	encoded, err := encodeColdItem(nil, orig)
	if err != nil {
		t.Fatalf("encodeColdItem: %v", err)
	}
	src := append([]byte(nil), encoded...)

	got, n, err := decodeColdItem(src)
	if err != nil {
		t.Fatalf("decodeColdItem: %v", err)
	}
	if n != len(encoded) {
		t.Fatalf("consumed = %d, want %d", n, len(encoded))
	}
	assertItemsEqual(t, got, orig)

	// 1. Verify 3-index slicing sets cap == len on every field.
	if cap(got.ItemID) != len(got.ItemID) {
		t.Fatalf("cap(ItemID) = %d, want %d", cap(got.ItemID), len(got.ItemID))
	}
	if cap(got.ConstraintKeys) != len(got.ConstraintKeys) {
		t.Fatalf("cap(ConstraintKeys) = %d, want %d", cap(got.ConstraintKeys), len(got.ConstraintKeys))
	}
	if cap(got.Payload) != len(got.Payload) {
		t.Fatalf("cap(Payload) = %d, want %d", cap(got.Payload), len(got.Payload))
	}

	// 2. Verify append on ItemID or ConstraintKeys cannot overwrite adjacent fields.
	_ = append(got.ItemID, []byte("-OVERWRITE-ATTEMPT-12345")...)
	_ = append(got.ConstraintKeys, []byte("-OVERWRITE-ATTEMPT-67890")...)
	if !bytes.Equal(got.ConstraintKeys, orig.ConstraintKeys) {
		t.Fatalf("ConstraintKeys corrupted after append to ItemID: got %q, want %q", got.ConstraintKeys, orig.ConstraintKeys)
	}
	if !bytes.Equal(got.Payload, orig.Payload) {
		t.Fatalf("Payload corrupted after append to ItemID/ConstraintKeys: got %q, want %q", got.Payload, orig.Payload)
	}

	// 3. Verify mutating src never aliases returned ColdItem slices.
	for i := range src {
		src[i] = 0xFF
	}
	if !bytes.Equal(got.ItemID, orig.ItemID) ||
		!bytes.Equal(got.ConstraintKeys, orig.ConstraintKeys) ||
		!bytes.Equal(got.Payload, orig.Payload) {
		t.Fatalf("decoded ColdItem aliased input src buffer")
	}

	// 4. Verify empty fields decode as nil.
	empty := ColdItem{
		ItemIDHash:  HashItemKey([]byte("empty")),
		PointerHash: ptr,
		AtMS:        2000,
		EnqueueLSN:  9,
	}
	encEmpty, err := encodeColdItem(nil, empty)
	if err != nil {
		t.Fatalf("encodeColdItem empty: %v", err)
	}
	gotEmpty, _, err := decodeColdItem(encEmpty)
	if err != nil {
		t.Fatalf("decodeColdItem empty: %v", err)
	}
	if gotEmpty.ItemID != nil || gotEmpty.ConstraintKeys != nil || gotEmpty.Payload != nil {
		t.Fatalf("expected nil empty slices, got id=%v ck=%v payload=%v", gotEmpty.ItemID, gotEmpty.ConstraintKeys, gotEmpty.Payload)
	}

	// 5. Verify decodeColdItem uses exactly 1 allocation for non-empty items.
	allocs := testing.AllocsPerRun(100, func() {
		it, _, derr := decodeColdItem(encoded)
		if derr != nil || len(it.Payload) != len(orig.Payload) {
			t.Fatalf("unexpected decode error: %v", derr)
		}
	})
	if allocs > 1 {
		t.Fatalf("decodeColdItem allocs = %.1f, want <= 1", allocs)
	}
}

func TestDecodeColdItemStreamFromSkipAndCorruption(t *testing.T) {
	ptr := PointerHashFromUint64(99)
	const total = 40
	var stream []byte
	offsets := make([]int, total)
	want := make([]ColdItem, total)
	for i := 0; i < total; i++ {
		want[i] = makeTestItem(uint64(i+1), ptr, int64(1000+i), 1000, uint64(i+1), 64+(i%5)*32)
		offsets[i] = len(stream)
		var err error
		stream, err = encodeColdItem(stream, want[i])
		if err != nil {
			t.Fatalf("encodeColdItem %d: %v", i, err)
		}
	}

	for _, skip := range []int{0, 1, 7, total / 2, total - 1, total, total + 5} {
		got, err := decodeColdItemStreamFrom(stream, skip)
		if err != nil {
			t.Fatalf("decodeColdItemStreamFrom(skip=%d): %v", skip, err)
		}
		var exp []ColdItem
		if skip < total {
			exp = want[skip:]
		}
		if len(got) != len(exp) {
			t.Fatalf("skip=%d: got %d items, want %d", skip, len(got), len(exp))
		}
		for i := range exp {
			assertItemsEqual(t, got[i], exp[i])
		}
	}

	// Skipping all items must perform 0 heap allocations.
	allocs := testing.AllocsPerRun(100, func() {
		got, err := decodeColdItemStreamFrom(stream, total)
		if err != nil || len(got) != 0 {
			t.Fatalf("unexpected err=%v len=%d", err, len(got))
		}
	})
	if allocs != 0 {
		t.Fatalf("decodeColdItemStreamFrom(skip=all) allocs = %.1f, want 0", allocs)
	}

	// Corruption in a skipped record (< skipCount) must still return ErrCorruptData.
	corruptSkipped := append([]byte(nil), stream...)
	corruptSkipped[offsets[3]+ItemRecordHeaderSize] ^= 0xFF
	if _, err := decodeColdItemStreamFrom(corruptSkipped, 10); !errors.Is(err, ErrCorruptData) {
		t.Fatalf("expected ErrCorruptData on corrupt skipped item, got %v", err)
	}

	// Corruption in a non-skipped record (>= skipCount) must return ErrCorruptData.
	corruptLive := append([]byte(nil), stream...)
	corruptLive[offsets[15]+ItemRecordHeaderSize] ^= 0xFF
	if _, err := decodeColdItemStreamFrom(corruptLive, 10); !errors.Is(err, ErrCorruptData) {
		t.Fatalf("expected ErrCorruptData on corrupt live item, got %v", err)
	}
}

func TestPooledReadNoAliasingAndPartialPops(t *testing.T) {
	ctx := context.Background()
	fs := newHookFS(707)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	s, err := Open(Options{
		FS:                    fs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 128 << 10, // keep small ptrs on 0x11 shared slabs, large on 0x10
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// 1. Tier-1 Shared Slab (0x11): append 60 items across 2 pointers, flush to disk,
	//    then pop sequentially in small batches (5 at a time) checking zero aliasing.
	ptrA := PointerHashFromUint64(101)
	ptrB := PointerHashFromUint64(102)
	wantA := make([]ColdItem, 60)
	wantB := make([]ColdItem, 60)
	for i := 0; i < 60; i++ {
		wantA[i] = makeTestItem(uint64(1000+i), ptrA, int64(2000+i), 2000, uint64(i+1), 400)
		wantB[i] = makeTestItem(uint64(2000+i), ptrB, int64(2000+i), 2000, uint64(i+1), 400)
	}
	if _, err := s.AppendFIFO(1, ptrA, LaneNormal, false, wantA); err != nil {
		t.Fatalf("AppendFIFO ptrA: %v", err)
	}
	if _, err := s.AppendFIFO(1, ptrB, LaneNormal, false, wantB); err != nil {
		t.Fatalf("AppendFIFO ptrB: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, 1000); err != nil {
		t.Fatalf("FlushUpTo shared: %v", err)
	}

	// Interleave partial pops of ptrA and ptrB so pooled 64 KiB slotBufs are reused across them.
	var gotA, gotB []ColdItem
	for len(gotA) < len(wantA) || len(gotB) < len(wantB) {
		if len(gotA) < len(wantA) {
			if _, err := s.PopFIFO(ctx, 1, ptrA, LaneNormal, 5, 0, nil, &gotA); err != nil {
				t.Fatalf("PopFIFO ptrA: %v", err)
			}
		}
		if len(gotB) < len(wantB) {
			if _, err := s.PopFIFO(ctx, 1, ptrB, LaneNormal, 7, 0, nil, &gotB); err != nil {
				t.Fatalf("PopFIFO ptrB: %v", err)
			}
		}
	}
	if len(gotA) != len(wantA) || len(gotB) != len(wantB) {
		t.Fatalf("pop counts gotA=%d/%d gotB=%d/%d", len(gotA), len(wantA), len(gotB), len(wantB))
	}
	for i := range wantA {
		assertItemsEqual(t, gotA[i], wantA[i])
	}
	for i := range wantB {
		assertItemsEqual(t, gotB[i], wantB[i])
	}

	// 2. Tier-2 Dedicated Block (0x10): append enough items to promote & span >20 pages,
	//    seal to disk, and run concurrent partial pops across multiple pointers under -race.
	const numPtrs = 4
	const itemsPerPtr = 120
	wantDed := make([][]ColdItem, numPtrs)
	for p := 0; p < numPtrs; p++ {
		ptr := PointerHashFromUint64(uint64(500 + p))
		wantDed[p] = make([]ColdItem, itemsPerPtr)
		for i := 0; i < itemsPerPtr; i++ {
			wantDed[p][i] = makeTestItem(uint64(10000*p+i+1), ptr, int64(5000+i), 5000, uint64(i+1), 1500)
		}
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, wantDed[p]); err != nil {
			t.Fatalf("AppendFIFO ded ptr %d: %v", p, err)
		}
	}
	// Seal all active dedicated buffers so PopFIFO reads from disk via readDiskDedicatedChunk.
	s.mu.Lock()
	var dbs []*dedicatedBuf
	for db := s.dedicatedHead; db != nil; db = db.lruNext {
		dbs = append(dbs, db)
	}
	for _, db := range dbs {
		if err := s.flushDedicatedLocked(db, true); err != nil {
			s.mu.Unlock()
			t.Fatalf("flushDedicatedLocked: %v", err)
		}
	}
	s.mu.Unlock()
	if err := s.FlushUpTo(ctx, 1, 100000); err != nil {
		t.Fatalf("FlushUpTo ded: %v", err)
	}

	gotDed := make([][]ColdItem, numPtrs)
	var wg sync.WaitGroup
	errs := make(chan error, numPtrs)
	for p := 0; p < numPtrs; p++ {
		p := p
		wg.Add(1)
		go func() {
			defer wg.Done()
			ptr := PointerHashFromUint64(uint64(500 + p))
			for {
				ps, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 3+(p%4), 0, nil, &gotDed[p])
				if err != nil {
					errs <- err
					return
				}
				if ps.ColdEmpty {
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent PopFIFO: %v", err)
	}
	for p := 0; p < numPtrs; p++ {
		if len(gotDed[p]) != len(wantDed[p]) {
			t.Fatalf("ptr %d popped %d items, want %d", p, len(gotDed[p]), len(wantDed[p]))
		}
		for i := range wantDed[p] {
			assertItemsEqual(t, gotDed[p][i], wantDed[p][i])
		}
	}
}

func TestDedicatedBufPoolPoisonedNoStaleDiskLeak(t *testing.T) {
	ctx := context.Background()
	fs := newHookFS(808)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	// Poison the 64 KiB, 128 KiB, and 256 KiB pool buckets with 0xAA bytes so any
	// unzeroed tail in dedicatedBuf.buf would immediately show up on disk.
	poisonBuckets := []int{64 << 10, 128 << 10, 256 << 10}
	for _, sz := range poisonBuckets {
		for i := 0; i < 4; i++ {
			b := make([]byte, sz)
			for j := range b {
				b[j] = 0xAA
			}
			putColdBuf(&b)
		}
	}

	s, err := Open(Options{
		FS:                    fs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 1, // promote immediately on 2nd batch or large item
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	ptr := PointerHashFromUint64(777)
	// First item > SharedSlotPayloadCap forces immediate 0x10 dedicated block allocation
	// AND growth from 64 KiB -> 128 KiB -> 256 KiB while leaving a partial last page!
	item1 := makeTestItem(1, ptr, 1000, 1000, 1, 70<<10) // ~18 pages, partial tail on page 18
	if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{item1}); err != nil {
		t.Fatalf("AppendFIFO item1: %v", err)
	}
	// Incremental partial flush (seal=false) flushes partial page 18 and advances curPage to 19.
	if err := s.FlushUpTo(ctx, 1, 1); err != nil {
		t.Fatalf("FlushUpTo 1: %v", err)
	}

	// Second item spans >16 more pages (forcing ensurePageCapacity into 256 KiB poisoned bucket)
	// and leaves another partial last page when sealed.
	item2 := makeTestItem(2, ptr, 1001, 1000, 2, 80<<10)
	if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{item2}); err != nil {
		t.Fatalf("AppendFIFO item2: %v", err)
	}

	s.mu.Lock()
	st := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]
	if st == nil || st.dedicated == nil {
		s.mu.Unlock()
		t.Fatalf("expected active dedicatedBuf")
	}
	blockID := st.dedicated.blockID
	blockEpoch := st.dedicated.blockEpoch
	if err := s.flushDedicatedLocked(st.dedicated, true); err != nil {
		s.mu.Unlock()
		t.Fatalf("flushDedicatedLocked(seal=true): %v", err)
	}
	usedPages := s.blocks[blockID].UsedPages
	s.mu.Unlock()

	// Inspect raw on-disk pages directly and verify EVERY unused tail byte is 0x00!
	f, err := fs.Open(blockFileName(blockID))
	if err != nil {
		t.Fatalf("Open block file: %v", err)
	}
	defer f.Close()

	partialPagesChecked := 0
	pageBuf := make([]byte, PageSize)
	for p := uint16(1); p <= usedPages; p++ {
		if _, err := f.Pread(pageBuf, int64(p)*PageSize); err != nil {
			t.Fatalf("Pread page %d: %v", p, err)
		}
		frame, err := decodePageFrame(pageBuf, blockEpoch, p)
		if err != nil {
			t.Fatalf("decodePageFrame page %d: %v", p, err)
		}
		tailStart := PageFrameSize + int(frame.ValidBytes)
		if tailStart < PageSize {
			partialPagesChecked++
			for off := tailStart; off < PageSize; off++ {
				if pageBuf[off] != 0 {
					t.Fatalf("page %d leaked non-zero stale byte 0x%02x at offset %d (ValidBytes=%d)",
						p, pageBuf[off], off, frame.ValidBytes)
				}
			}
		}
	}
	if partialPagesChecked < 2 {
		t.Fatalf("expected at least 2 partial pages checked, got %d", partialPagesChecked)
	}

	// Verify items pop back cleanly.
	var got []ColdItem
	if _, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 10, 0, nil, &got); err != nil {
		t.Fatalf("PopFIFO: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("popped %d items, want 2", len(got))
	}
	assertItemsEqual(t, got[0], item1)
	assertItemsEqual(t, got[1], item2)
}

func TestDedicatedBufDetachDuringOffLockFlushNoRace(t *testing.T) {
	ctx := context.Background()
	fs := newHookFS(909)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	s, err := Open(Options{
		FS:     fs,
		Clock:  clk,
		SyncIO: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	ptr := PointerHashFromUint64(888)
	item := makeTestItem(1, ptr, 1000, 1000, 1, 70<<10) // forces dedicated block
	if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{item}); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}

	s.mu.Lock()
	st := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]
	db := st.dedicated
	blockName := blockFileName(db.blockID)
	s.mu.Unlock()

	enteredWrite := make(chan struct{})
	releaseWrite := make(chan struct{})
	var once sync.Once
	fs.mu.Lock()
	fs.onWriteAt = func(name string, p []byte, off int64) error {
		if name == blockName && off == PageSize {
			once.Do(func() {
				close(enteredWrite)
				<-releaseWrite
			})
		}
		return nil
	}
	fs.mu.Unlock()

	flushErr := make(chan error, 1)
	go func() {
		flushErr <- s.FlushUpTo(ctx, 1, 1)
	}()

	<-enteredWrite

	// While flushDedicatedLocked is paused mid-Pwrite, drop the pointer so
	// retireSegLocked -> detachDedicatedLocked runs while db.flushing == true.
	if _, err := s.DropPointerFIFO(1, ptr, 0); err != nil {
		t.Fatalf("DropPointerFIFO: %v", err)
	}

	// Verify db is detached AND its bufPtr is STILL retained (not returned to pool yet)
	// while the off-lock Pwrite is reading writeSlice.
	s.mu.Lock()
	if !db.detached || !db.flushing || db.bufPtr == nil {
		s.mu.Unlock()
		t.Fatalf("expected detached=true flushing=true bufPtr!=nil during off-lock flush, got detached=%v flushing=%v bufPtr=%v",
			db.detached, db.flushing, db.bufPtr != nil)
	}
	s.mu.Unlock()

	// Unblock Pwrite; flushDedicatedLocked must now release db.bufPtr cleanly.
	close(releaseWrite)
	if err := <-flushErr; err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	s.mu.Lock()
	if db.flushing || db.bufPtr != nil || db.buf != nil {
		s.mu.Unlock()
		t.Fatalf("expected bufPtr==nil buf==nil after off-lock flush completed, got flushing=%v bufPtr=%v buf=%v",
			db.flushing, db.bufPtr != nil, db.buf != nil)
	}
	s.mu.Unlock()
}

func BenchmarkDecodeColdItemStreamFrom(b *testing.B) {
	ptr := PointerHashFromUint64(1)
	const nItems = 200
	var stream []byte
	for i := 0; i < nItems; i++ {
		it := makeTestItem(uint64(i+1), ptr, int64(1000+i), 1000, uint64(i+1), 200)
		var err error
		stream, err = encodeColdItem(stream, it)
		if err != nil {
			b.Fatalf("encodeColdItem: %v", err)
		}
	}

	for _, tc := range []struct {
		name string
		skip int
	}{
		{"skip_0", 0},
		{"skip_100", 100},
		{"skip_190", 190},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				items, err := decodeColdItemStreamFrom(stream, tc.skip)
				if err != nil || len(items) != nItems-tc.skip {
					b.Fatalf("unexpected err=%v len=%d", err, len(items))
				}
			}
		})
	}
}

func BenchmarkPopFIFOSharedSlabPartial(b *testing.B) {
	ctx := context.Background()
	ptr := PointerHashFromUint64(42)
	const nItems = 150 // fits in a single 64 KiB 0x11 shared slot
	items := make([]ColdItem, nItems)
	for i := 0; i < nItems; i++ {
		items[i] = makeTestItem(uint64(i+1), ptr, int64(1000+i), 1000, uint64(i+1), 256)
	}

	fs := sim.NewSimFS(sim.NewRand(1))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	s, err := Open(Options{
		FS:                    fs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 1 << 20, // keep on 0x11 shared slab
	})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer s.Close()

	var dst []ColdItem
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, items); err != nil {
			b.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, uint64(nItems)); err != nil {
			b.Fatalf("FlushUpTo: %v", err)
		}
		b.StartTimer()

		popped := 0
		for popped < nItems {
			dst = dst[:0]
			ps, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 10, 0, nil, &dst)
			if err != nil {
				b.Fatalf("PopFIFO: %v", err)
			}
			popped += ps.ItemsPopped
			if ps.ColdEmpty {
				break
			}
		}
	}
}

func BenchmarkPopFIFODedicatedPartial(b *testing.B) {
	ctx := context.Background()
	ptr := PointerHashFromUint64(43)
	const nItems = 200 // spans ~18 pages in a sealed 0x10 dedicated block
	items := make([]ColdItem, nItems)
	for i := 0; i < nItems; i++ {
		items[i] = makeTestItem(uint64(i+1), ptr, int64(1000+i), 1000, uint64(i+1), 256)
	}

	fs := sim.NewSimFS(sim.NewRand(2))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	s, err := Open(Options{
		FS:                    fs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 1, // force 0x10 dedicated block
	})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer s.Close()

	var dst []ColdItem
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, items); err != nil {
			b.Fatalf("AppendFIFO: %v", err)
		}
		s.mu.Lock()
		if st := s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]; st != nil && st.dedicated != nil {
			if err := s.flushDedicatedLocked(st.dedicated, true); err != nil {
				s.mu.Unlock()
				b.Fatalf("flushDedicatedLocked: %v", err)
			}
		}
		s.mu.Unlock()
		b.StartTimer()

		popped := 0
		for popped < nItems {
			dst = dst[:0]
			ps, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 10, 0, nil, &dst)
			if err != nil {
				b.Fatalf("PopFIFO: %v", err)
			}
			popped += ps.ItemsPopped
			if ps.ColdEmpty {
				break
			}
		}
	}
}
