package cold

import (
	"encoding/binary"
	"errors"
	"runtime"
	"sort"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

func makeTestRunID(i uint64) ulid.ULID {
	var id ulid.ULID
	binary.BigEndian.PutUint64(id[0:8], i+1)
	binary.BigEndian.PutUint64(id[8:16], (i+1)*0x9e3779b97f4a7c15)
	return id
}

func TestColdRunBlockIndexBasicAndGrowth(t *testing.T) {
	var idx coldRunBlockIndex
	defer func() { _ = idx.close() }()

	// Zero-value reads and removes are safe and return empty results.
	r0 := makeTestRunID(0)
	if idx.has(r0) {
		t.Fatal("zero-value index should not report has=true")
	}
	if got := idx.blockIDs(r0, nil); len(got) != 0 {
		t.Fatalf("zero-value blockIDs = %v, want empty", got)
	}
	if idx.remove(r0, 1) {
		t.Fatal("zero-value remove should return false")
	}
	if idx.allocatedBytes() != 0 {
		t.Fatalf("zero-value allocatedBytes = %d, want 0", idx.allocatedBytes())
	}

	// Start with tiny capacity to force multiple doublings.
	if err := idx.init(4); err != nil {
		t.Fatalf("init(4): %v", err)
	}
	if idx.cap != 4 {
		t.Fatalf("cap = %d, want 4", idx.cap)
	}

	// Insert 1000 runs across multiple blocks, plus duplicates.
	const numRuns = 1000
	for i := uint64(0); i < numRuns; i++ {
		id := makeTestRunID(i)
		b1 := uint32(i%17) + 1
		b2 := uint32(i%17) + 100
		if err := idx.add(id, b1); err != nil {
			t.Fatalf("add(%d, %d): %v", i, b1, err)
		}
		// Duplicate add must be deduplicated.
		if err := idx.add(id, b1); err != nil {
			t.Fatalf("dup add(%d, %d): %v", i, b1, err)
		}
		if err := idx.add(id, b2); err != nil {
			t.Fatalf("add(%d, %d): %v", i, b2, err)
		}
	}
	if idx.len() != numRuns*2 {
		t.Fatalf("len = %d, want %d", idx.len(), numRuns*2)
	}

	// Verify every run has both blocks and no unknown run exists.
	var scratch []uint32
	for i := uint64(0); i < numRuns; i++ {
		id := makeTestRunID(i)
		if !idx.has(id) {
			t.Fatalf("missing run %d", i)
		}
		scratch = idx.blockIDs(id, scratch[:0])
		sort.Slice(scratch, func(a, b int) bool { return scratch[a] < scratch[b] })
		want1 := uint32(i%17) + 1
		want2 := uint32(i%17) + 100
		if len(scratch) != 2 || scratch[0] != want1 || scratch[1] != want2 {
			t.Fatalf("run %d blockIDs = %v, want [%d %d]", i, scratch, want1, want2)
		}
	}
	if idx.has(makeTestRunID(numRuns + 999)) {
		t.Fatal("unexpected hit for absent runID")
	}

	// Remove half of the pairs, verify free list reuse does NOT grow the mapping.
	capBefore := idx.cap
	bytesBefore := idx.allocatedBytes()
	for i := uint64(0); i < numRuns; i++ {
		id := makeTestRunID(i)
		b1 := uint32(i%17) + 1
		if !idx.remove(id, b1) {
			t.Fatalf("remove(%d, %d) returned false", i, b1)
		}
		// Second remove of same pair returns false.
		if idx.remove(id, b1) {
			t.Fatalf("duplicate remove(%d, %d) returned true", i, b1)
		}
		// Still has b2.
		if !idx.has(id) {
			t.Fatalf("run %d lost b2 after removing b1", i)
		}
	}
	if idx.len() != numRuns {
		t.Fatalf("len after half remove = %d, want %d", idx.len(), numRuns)
	}

	// Re-insert numRuns new pairs -> must reuse freed slots without growing.
	for i := uint64(0); i < numRuns; i++ {
		id := makeTestRunID(numRuns + i)
		if err := idx.add(id, 500); err != nil {
			t.Fatalf("reuse add(%d): %v", i, err)
		}
	}
	if idx.cap != capBefore || idx.allocatedBytes() != bytesBefore {
		t.Fatalf("free-list reuse grew index: cap %d->%d, bytes %d->%d",
			capBefore, idx.cap, bytesBefore, idx.allocatedBytes())
	}

	// Remove remaining entries for original runs -> has() must become false.
	for i := uint64(0); i < numRuns; i++ {
		id := makeTestRunID(i)
		b2 := uint32(i%17) + 100
		if !idx.remove(id, b2) {
			t.Fatalf("remove(%d, %d) returned false", i, b2)
		}
		if idx.has(id) {
			t.Fatalf("run %d still reported has=true after all blocks removed", i)
		}
	}

	// Reset and close idempotency.
	if err := idx.reset(16); err != nil {
		t.Fatalf("reset(16): %v", err)
	}
	if idx.len() != 0 || idx.cap != 16 {
		t.Fatalf("after reset(16): len=%d cap=%d", idx.len(), idx.cap)
	}
	if err := idx.close(); err != nil {
		t.Fatalf("close #1: %v", err)
	}
	if err := idx.close(); err != nil {
		t.Fatalf("close #2 (idempotent): %v", err)
	}
	if idx.allocatedBytes() != 0 || idx.len() != 0 {
		t.Fatalf("after close: allocatedBytes=%d len=%d", idx.allocatedBytes(), idx.len())
	}

	// Lazy re-init after close.
	if err := idx.add(r0, 42); err != nil {
		t.Fatalf("add after close: %v", err)
	}
	if !idx.has(r0) || idx.len() != 1 {
		t.Fatalf("state after re-add: has=%v len=%d", idx.has(r0), idx.len())
	}
}

func TestColdTombBlockIndexSemanticsAndGrowth(t *testing.T) {
	var idx coldTombBlockIndex
	defer func() { _ = idx.close() }()

	r0 := makeTestRunID(0)
	if idx.maxGen(r0) != 0 {
		t.Fatalf("zero-value maxGen = %d, want 0", idx.maxGen(r0))
	}
	if idx.remove(r0, 1) {
		t.Fatal("zero-value remove should return false")
	}

	if err := idx.init(4); err != nil {
		t.Fatalf("init(4): %v", err)
	}

	// Upsert monotonic max(gen) per (runID, blockID) and multi-block maxGen.
	if err := idx.upsert(r0, 10, 5); err != nil {
		t.Fatal(err)
	}
	if err := idx.upsert(r0, 10, 3); err != nil { // lower gen must not overwrite
		t.Fatal(err)
	}
	if got := idx.maxGen(r0); got != 5 {
		t.Fatalf("maxGen after lower upsert = %d, want 5", got)
	}
	if idx.len() != 1 {
		t.Fatalf("len after same-block upsert = %d, want 1", idx.len())
	}
	if err := idx.upsert(r0, 10, 9); err != nil { // higher gen updates in place
		t.Fatal(err)
	}
	if got := idx.maxGen(r0); got != 9 {
		t.Fatalf("maxGen after higher upsert = %d, want 9", got)
	}
	if err := idx.upsert(r0, 20, 14); err != nil {
		t.Fatal(err)
	}
	if err := idx.upsert(r0, 30, 7); err != nil {
		t.Fatal(err)
	}
	if idx.len() != 3 || idx.maxGen(r0) != 14 {
		t.Fatalf("multi-block state: len=%d maxGen=%d, want 3, 14", idx.len(), idx.maxGen(r0))
	}

	// Check forEach visits all 3 entries and respects early stop.
	seen := make(map[uint32]uint32)
	idx.forEach(r0, func(blockID uint32, gen uint32) bool {
		seen[blockID] = gen
		return true
	})
	if len(seen) != 3 || seen[10] != 9 || seen[20] != 14 || seen[30] != 7 {
		t.Fatalf("forEach visited %v, want {10:9 20:14 30:7}", seen)
	}
	visits := 0
	idx.forEach(r0, func(uint32, uint32) bool {
		visits++
		return false
	})
	if visits != 1 {
		t.Fatalf("forEach early stop visited %d entries, want 1", visits)
	}

	// Remove highest-gen block -> maxGen falls back to 9.
	if !idx.remove(r0, 20) {
		t.Fatal("remove(r0, 20) returned false")
	}
	if got := idx.maxGen(r0); got != 9 {
		t.Fatalf("maxGen after removing block 20 = %d, want 9", got)
	}
	if !idx.remove(r0, 10) || !idx.remove(r0, 30) {
		t.Fatal("failed removing remaining blocks")
	}
	if idx.maxGen(r0) != 0 || idx.len() != 0 {
		t.Fatalf("after removing all: maxGen=%d len=%d", idx.maxGen(r0), idx.len())
	}

	// Multi-doubling growth + free-list reuse.
	const n = 600
	for i := uint64(0); i < n; i++ {
		if err := idx.upsert(makeTestRunID(i+1), uint32(i%11)+1, uint32(i+1)); err != nil {
			t.Fatalf("upsert(%d): %v", i, err)
		}
	}
	if idx.len() != n {
		t.Fatalf("len = %d, want %d", idx.len(), n)
	}
	for i := uint64(0); i < n; i++ {
		if got := idx.maxGen(makeTestRunID(i + 1)); got != uint32(i+1) {
			t.Fatalf("maxGen(%d) = %d, want %d", i+1, got, i+1)
		}
	}

	// Close idempotency & reset(0).
	if err := idx.reset(0); err != nil {
		t.Fatalf("reset(0): %v", err)
	}
	if idx.allocatedBytes() != 0 || idx.len() != 0 {
		t.Fatalf("after reset(0): allocatedBytes=%d len=%d", idx.allocatedBytes(), idx.len())
	}
	if err := idx.close(); err != nil {
		t.Fatalf("close #1: %v", err)
	}
	if err := idx.close(); err != nil {
		t.Fatalf("close #2: %v", err)
	}
}

func TestColdStoreDefragRetirePrunesOffHeapIndices(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7701))
	st, err := Open(fs)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	r1 := makeTestRunID(1)
	r2 := makeTestRunID(2)
	loc1, err := st.WriteRun(&ColdRunData{
		RunID:       r1,
		Generation:  1,
		MetaBytes:   []byte("meta"),
		EventsBytes: []byte("event"),
	})
	if err != nil {
		t.Fatalf("WriteRun: %v", err)
	}
	// Delete r1 and flush tombstone into the same active block before sealing.
	if _, _, err := st.DeleteRun(r1, 1, loc1); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	// Also write r2 into a second block so we confirm only block 1 is pruned.
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}
	if _, err := st.WriteRun(&ColdRunData{
		RunID:       r2,
		Generation:  1,
		MetaBytes:   []byte("meta2"),
		EventsBytes: []byte("event2"),
	}); err != nil {
		t.Fatalf("WriteRun(r2): %v", err)
	}

	// Defrag Block 1 -> normal recycle prunes r1 from runBlockIdx and tombBlockIdx.
	_, err = st.DefragOneBlock(DefragCallbacks{
		IsLive:            func(ulid.ULID, uint32, ColdLoc) bool { return false },
		IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return false },
	})
	if err != nil {
		t.Fatalf("DefragOneBlock: %v", err)
	}
	if st.HasOnDiskBlocks(r1) {
		t.Fatal("r1 still present in runBlockIdx after defrag recycle")
	}
	if got := st.MaxTombstoneGen(r1); got != 0 {
		t.Fatalf("r1 MaxTombstoneGen = %d after defrag recycle, want 0", got)
	}
	if !st.HasOnDiskBlocks(r2) {
		t.Fatal("r2 unexpectedly removed from runBlockIdx")
	}

	// Verify the permanent-retire path (newEpoch >= MaxBlockGen) inside
	// recycleClaimedBlock also prunes both runBlockIdx and tombBlockIdx.
	r3 := makeTestRunID(3)
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(2): %v", err)
	}
	st.mu.Lock()
	var b2Slot *blockSlot
	for _, m := range st.blocks {
		if m.State == BlockSealed {
			b2Slot = m
			break
		}
	}
	if b2Slot == nil {
		st.mu.Unlock()
		t.Fatal("expected sealed block for r2")
	}
	if err := st.recordTombstoneBatchLocked(b2Slot.BlockID, []TombstoneEntry{{RunID: r3, Generation: 7}}); err != nil {
		st.mu.Unlock()
		t.Fatalf("recordTombstoneBatchLocked(r3): %v", err)
	}
	b2Slot.BlockEpoch = MaxBlockGen - 1
	b2Slot.recycling = true
	st.mu.Unlock()

	if _, err := st.recycleClaimedBlock(b2Slot, []ulid.ULID{r2}, []ulid.ULID{r3}); err != nil {
		t.Fatalf("recycleClaimedBlock(retire): %v", err)
	}
	if st.HasOnDiskBlocks(r2) {
		t.Fatal("r2 still present in runBlockIdx after permanent block retire")
	}
	if got := st.MaxTombstoneGen(r3); got != 0 {
		t.Fatalf("r3 MaxTombstoneGen = %d after permanent block retire, want 0", got)
	}

	// Verify Wipe releases off-heap mappings cleanly.
	if err := st.Wipe(); err != nil {
		t.Fatalf("Wipe: %v", err)
	}
	st.mu.RLock()
	runBytes := st.runBlockIdx.allocatedBytes()
	tombBytes := st.tombBlockIdx.allocatedBytes()
	st.mu.RUnlock()
	if runBytes != 0 || tombBytes != 0 {
		t.Fatalf("after Wipe: runBytes=%d tombBytes=%d, want 0, 0", runBytes, tombBytes)
	}
}

func TestColdStore500KRunsLowGoHeap(t *testing.T) {
	const (
		numRuns      = 500_000
		numBlocks    = 500
		numTombRuns  = 100_000
		runsPerBlock = numRuns / numBlocks
	)

	fs := sim.NewSimFS(sim.NewRand(7702))
	st, err := Open(fs)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Baseline Go heap before populating 500K cold runs + 100K tombstones.
	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	st.mu.Lock()
	if err := st.runBlockIdx.reset(numRuns); err != nil {
		st.mu.Unlock()
		t.Fatalf("runBlockIdx.reset: %v", err)
	}
	if err := st.tombBlockIdx.reset(numTombRuns); err != nil {
		st.mu.Unlock()
		t.Fatalf("tombBlockIdx.reset: %v", err)
	}
	for b := uint32(1); b <= numBlocks; b++ {
		st.blocks[b] = &blockSlot{
			BlockMeta: BlockMeta{
				BlockID:    b,
				State:      BlockSealed,
				BlockEpoch: uint64(b) + 10,
			},
		}
	}
	for i := uint64(0); i < numRuns; i++ {
		bid := uint32(i/runsPerBlock) + 1
		if err := st.recordRunBlockLocked(makeTestRunID(i), bid); err != nil {
			st.mu.Unlock()
			t.Fatalf("recordRunBlockLocked(%d): %v", i, err)
		}
	}
	// Put a second block on every 10,000th run to exercise multi-block refs.
	for i := uint64(0); i < numRuns; i += 10_000 {
		bid2 := uint32((i/runsPerBlock+1)%numBlocks) + 1
		if err := st.recordRunBlockLocked(makeTestRunID(i), bid2); err != nil {
			st.mu.Unlock()
			t.Fatalf("recordRunBlockLocked multi(%d): %v", i, err)
		}
	}
	var batch [125]TombstoneEntry
	for i := uint64(0); i < numTombRuns; {
		n := 0
		bid := uint32(i%numBlocks) + 1
		for n < len(batch) && i < numTombRuns {
			batch[n] = TombstoneEntry{
				RunID:      makeTestRunID(i),
				Generation: uint32(i%1000) + 1,
			}
			n++
			i++
		}
		if err := st.recordTombstoneBatchLocked(bid, batch[:n]); err != nil {
			st.mu.Unlock()
			t.Fatalf("recordTombstoneBatchLocked: %v", err)
		}
	}
	runMmapBytes := st.runBlockIdx.allocatedBytes()
	tombMmapBytes := st.tombBlockIdx.allocatedBytes()
	st.mu.Unlock()

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	var heapInuseDelta int64
	if after.HeapInuse > before.HeapInuse {
		heapInuseDelta = int64(after.HeapInuse - before.HeapInuse)
	}
	t.Logf("500K runs + 100K tombstones: Go HeapInuse=%d MiB (before=%d MiB, delta=%d KiB), HeapAlloc=%d MiB, off-heap runIdx=%d MiB tombIdx=%d MiB",
		after.HeapInuse/(1<<20), before.HeapInuse/(1<<20), heapInuseDelta/1024,
		after.HeapAlloc/(1<<20), runMmapBytes/(1<<20), tombMmapBytes/(1<<20))

	// Off-heap storage must keep Go HeapInuse strictly below 50 MiB.
	const maxHeapInuse = 50 << 20
	if after.HeapInuse >= maxHeapInuse {
		t.Fatalf("Go HeapInuse = %d MiB >= 50 MiB limit for 500K cold runs", after.HeapInuse/(1<<20))
	}

	// Verify O(1) exact lookups via public Store API.
	for _, idx := range []uint64{0, 1, 999, 10_000, 123_456, 250_000, numRuns - 1} {
		id := makeTestRunID(idx)
		if !st.HasOnDiskBlocks(id) {
			t.Fatalf("HasOnDiskBlocks(%d) = false, want true", idx)
		}
		refs := st.RunBlockRefs(id)
		wantBID := uint32(idx/runsPerBlock) + 1
		if idx%10_000 == 0 {
			wantBID2 := uint32((idx/runsPerBlock+1)%numBlocks) + 1
			if wantBID > wantBID2 {
				wantBID, wantBID2 = wantBID2, wantBID
			}
			if len(refs) != 2 ||
				refs[0] != (BlockRef{BlockID: wantBID, BlockEpoch: uint64(wantBID) + 10}) ||
				refs[1] != (BlockRef{BlockID: wantBID2, BlockEpoch: uint64(wantBID2) + 10}) {
				t.Fatalf("RunBlockRefs(%d) = %+v, want blocks %d and %d", idx, refs, wantBID, wantBID2)
			}
		} else {
			want := BlockRef{BlockID: wantBID, BlockEpoch: uint64(wantBID) + 10}
			if len(refs) != 1 || refs[0] != want {
				t.Fatalf("RunBlockRefs(%d) = %+v, want [%+v]", idx, refs, want)
			}
		}
		wantTomb := uint32(0)
		if idx < numTombRuns {
			wantTomb = uint32(idx%1000) + 1
		}
		if got := st.MaxTombstoneGen(id); got != wantTomb {
			t.Fatalf("MaxTombstoneGen(%d) = %d, want %d", idx, got, wantTomb)
		}
	}
	if st.HasOnDiskBlocks(makeTestRunID(numRuns + 1)) {
		t.Fatal("HasOnDiskBlocks returned true for non-existent run")
	}

	// Verify Close releases all off-heap mmap memory cleanly.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st.mu.RLock()
	remRun := st.runBlockIdx.allocatedBytes()
	remTomb := st.tombBlockIdx.allocatedBytes()
	st.mu.RUnlock()
	if remRun != 0 || remTomb != 0 {
		t.Fatalf("after Close: runMmap=%d tombMmap=%d, want 0, 0", remRun, remTomb)
	}
}

func TestColdRecCandIndexBasicAndGrowth(t *testing.T) {
	var idx coldRecCandIndex
	defer func() { _ = idx.close() }()

	r0 := makeTestRunID(0)
	if _, ok := idx.lookup(r0); ok {
		t.Fatal("zero-value lookup should return false")
	}
	if _, _, ok := idx.get(r0); ok {
		t.Fatal("zero-value get should return false")
	}
	if idx.hasLive(r0) {
		t.Fatal("zero-value hasLive should return false")
	}
	if idx.liveLen() != 0 || idx.allocatedBytes() != 0 {
		t.Fatalf("zero-value state: liveLen=%d allocatedBytes=%d", idx.liveLen(), idx.allocatedBytes())
	}
	if err := idx.forEachLive(func(uint32, ulid.ULID, recCand) error {
		t.Fatal("zero-value forEachLive should not visit anything")
		return nil
	}); err != nil {
		t.Fatalf("zero-value forEachLive: %v", err)
	}

	if err := idx.init(4); err != nil {
		t.Fatalf("init(4): %v", err)
	}
	if idx.cap != 4 {
		t.Fatalf("cap = %d, want 4", idx.cap)
	}

	makeCand := func(i uint64) recCand {
		var sum Summary
		binary.LittleEndian.PutUint64(sum[0:8], i+100)
		binary.LittleEndian.PutUint64(sum[8:16], ^i)
		rt := RecNormalRun
		if i%2 == 1 {
			rt = RecManifest
		}
		return recCand{
			blockID:    uint32(i%500) + 1,
			blockEpoch: uint64(MaxBlockGen) + i + 7, // > 23-bit to test full 64-bit blockEpoch preservation
			pageOff:    uint16(i%1000) + 1,
			pageCnt:    uint16(i%64) + 1,
			recordType: rt,
			hasSeq:     i%3 == 0,
			generation: uint32(i) + 1,
			writeSeq:   (i + 1) * 997,
			summary:    sum,
		}
	}

	const numRuns = 1000
	for i := uint64(0); i < numRuns; i++ {
		if err := idx.insert(makeTestRunID(i), makeCand(i)); err != nil {
			t.Fatalf("insert(%d): %v", i, err)
		}
	}
	if idx.liveLen() != numRuns {
		t.Fatalf("liveLen = %d, want %d", idx.liveLen(), numRuns)
	}

	// Verify exact field-for-field roundtrip and pre-encoded ColdLoc.
	for i := uint64(0); i < numRuns; i++ {
		id := makeTestRunID(i)
		want := makeCand(i)
		slot, got, ok := idx.get(id)
		if !ok {
			t.Fatalf("missing run %d", i)
		}
		if got != want {
			t.Fatalf("run %d got %+v, want %+v", i, got, want)
		}
		wantLoc := EncodeColdLoc(want.blockID, want.pageOff, want.pageCnt, want.recordType == RecManifest, epochToBlockGen(want.blockEpoch))
		if e := idx.entryAt(slot); e.loc != wantLoc {
			t.Fatalf("run %d entry.loc = %#x, want %#x", i, e.loc, wantLoc)
		}
	}
	if idx.hasLive(makeTestRunID(numRuns + 42)) {
		t.Fatal("unexpected hit for absent runID")
	}

	// Update every even run in place (flipping recordType and hasSeq), and
	// mark every 3rd run deleted.
	deleted := make(map[uint64]bool)
	updated := make(map[uint64]recCand)
	for i := uint64(0); i < numRuns; i++ {
		id := makeTestRunID(i)
		slot, ok := idx.lookup(id)
		if !ok {
			t.Fatalf("lookup(%d) failed", i)
		}
		if i%2 == 0 {
			rc := makeCand(i)
			rc.recordType = RecManifest
			rc.hasSeq = !rc.hasSeq
			rc.generation += 5000
			rc.writeSeq += 12345
			rc.summary[0] ^= 0xFF
			idx.updateAt(slot, rc)
			updated[i] = rc
		}
		if i%3 == 0 {
			idx.markDeletedAt(slot)
			// Second markDeletedAt must be idempotent.
			idx.markDeletedAt(slot)
			deleted[i] = true
		}
	}
	wantLive := numRuns - len(deleted)
	if idx.liveLen() != wantLive {
		t.Fatalf("liveLen after deletes = %d, want %d", idx.liveLen(), wantLive)
	}

	// Verify forEachLive visits only non-deleted runs with exact values.
	visited := make(map[ulid.ULID]recCand, wantLive)
	if err := idx.forEachLive(func(slot uint32, runID ulid.ULID, rc recCand) error {
		if _, dup := visited[runID]; dup {
			t.Fatalf("duplicate visit for %s", runID)
		}
		visited[runID] = rc
		return nil
	}); err != nil {
		t.Fatalf("forEachLive: %v", err)
	}
	if len(visited) != wantLive {
		t.Fatalf("forEachLive visited %d, want %d", len(visited), wantLive)
	}
	for i := uint64(0); i < numRuns; i++ {
		id := makeTestRunID(i)
		if deleted[i] {
			if idx.hasLive(id) {
				t.Fatalf("deleted run %d still reported hasLive=true", i)
			}
			if _, ok := visited[id]; ok {
				t.Fatalf("deleted run %d appeared in forEachLive", i)
			}
			continue
		}
		want := makeCand(i)
		if u, ok := updated[i]; ok {
			want = u
		}
		if got := visited[id]; got != want {
			t.Fatalf("live run %d got %+v, want %+v", i, got, want)
		}
	}

	// Verify early error stops forEachLive immediately.
	sentinelErr := errors.New("stop")
	visits := 0
	if err := idx.forEachLive(func(uint32, ulid.ULID, recCand) error {
		visits++
		return sentinelErr
	}); !errors.Is(err, sentinelErr) || visits != 1 {
		t.Fatalf("forEachLive early stop: err=%v visits=%d, want sentinelErr, 1", err, visits)
	}

	// Revive a deleted entry via insert and force grow() to verify deleted-slot compaction.
	revivedCand := makeCand(0)
	revivedCand.generation = 99999
	if err := idx.insert(makeTestRunID(0), revivedCand); err != nil {
		t.Fatalf("revive insert(0): %v", err)
	}
	delete(deleted, 0)
	updated[0] = revivedCand
	for i := uint64(numRuns); i < numRuns*3; i++ {
		if err := idx.insert(makeTestRunID(i), makeCand(i)); err != nil {
			t.Fatalf("growth insert(%d): %v", i, err)
		}
	}
	if _, got, ok := idx.get(makeTestRunID(0)); !ok || got != revivedCand {
		t.Fatalf("revived run 0 after grow: ok=%v got=%+v", ok, got)
	}
	if idx.hasLive(makeTestRunID(3)) {
		t.Fatal("deleted run 3 resurrected unexpectedly after grow")
	}

	// Reset and close idempotency + lazy re-init.
	if err := idx.reset(16); err != nil {
		t.Fatalf("reset(16): %v", err)
	}
	if idx.liveLen() != 0 || idx.cap != 16 {
		t.Fatalf("after reset(16): liveLen=%d cap=%d", idx.liveLen(), idx.cap)
	}
	if err := idx.close(); err != nil {
		t.Fatalf("close #1: %v", err)
	}
	if err := idx.close(); err != nil {
		t.Fatalf("close #2: %v", err)
	}
	if idx.allocatedBytes() != 0 || idx.liveLen() != 0 {
		t.Fatalf("after close: allocatedBytes=%d liveLen=%d", idx.allocatedBytes(), idx.liveLen())
	}
	if err := idx.insert(r0, makeCand(0)); err != nil {
		t.Fatalf("lazy re-init insert: %v", err)
	}
	if !idx.hasLive(r0) || idx.liveLen() != 1 {
		t.Fatalf("after lazy re-init: hasLive=%v liveLen=%d", idx.hasLive(r0), idx.liveLen())
	}
}

func TestColdTombBlockIndexForEachUniqueAndMaxGenOK(t *testing.T) {
	var idx coldTombBlockIndex
	defer func() { _ = idx.close() }()

	// Zero-value safety.
	rZero := makeTestRunID(0)
	if gen, ok := idx.maxGenOK(rZero); ok || gen != 0 {
		t.Fatalf("zero-value maxGenOK = (%d, %v), want (0, false)", gen, ok)
	}
	if err := idx.forEachUnique(func(ulid.ULID, uint32) error {
		t.Fatal("zero-value forEachUnique should not visit anything")
		return nil
	}); err != nil {
		t.Fatalf("zero-value forEachUnique: %v", err)
	}

	if err := idx.init(8); err != nil {
		t.Fatalf("init(8): %v", err)
	}

	// Verify gen == 0 is distinguished from absent runID and deduplicated across blocks.
	if err := idx.upsert(rZero, 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := idx.upsert(rZero, 2, 0); err != nil {
		t.Fatal(err)
	}
	if gen, ok := idx.maxGenOK(rZero); !ok || gen != 0 {
		t.Fatalf("gen==0 maxGenOK = (%d, %v), want (0, true)", gen, ok)
	}
	if gen, ok := idx.maxGenOK(makeTestRunID(999999)); ok || gen != 0 {
		t.Fatalf("absent maxGenOK = (%d, %v), want (0, false)", gen, ok)
	}

	// Insert 500 distinct runs across 3 blocks each with varied generation ordering
	// so bucket chains contain both duplicates of the same runID and colliding runIDs.
	const numRuns = 500
	wantMax := make(map[ulid.ULID]uint32, numRuns+1)
	wantMax[rZero] = 0
	for i := uint64(1); i <= numRuns; i++ {
		id := makeTestRunID(i)
		g1 := uint32(i % 17)
		g2 := uint32((i * 7) % 100)
		g3 := uint32((i * 3) % 50)
		if err := idx.upsert(id, 10, g1); err != nil {
			t.Fatal(err)
		}
		if err := idx.upsert(id, 20, g2); err != nil {
			t.Fatal(err)
		}
		if err := idx.upsert(id, 30, g3); err != nil {
			t.Fatal(err)
		}
		m := max(g1, max(g2, g3))
		wantMax[id] = m
		if got, ok := idx.maxGenOK(id); !ok || got != m {
			t.Fatalf("maxGenOK(%d) = (%d, %v), want (%d, true)", i, got, ok, m)
		}
	}

	gotUnique := make(map[ulid.ULID]uint32, len(wantMax))
	if err := idx.forEachUnique(func(runID ulid.ULID, maxGen uint32) error {
		if _, dup := gotUnique[runID]; dup {
			t.Fatalf("forEachUnique emitted duplicate runID %s", runID)
		}
		gotUnique[runID] = maxGen
		return nil
	}); err != nil {
		t.Fatalf("forEachUnique: %v", err)
	}
	if len(gotUnique) != len(wantMax) {
		t.Fatalf("forEachUnique count = %d, want %d", len(gotUnique), len(wantMax))
	}
	for id, want := range wantMax {
		got, ok := gotUnique[id]
		if !ok || got != want {
			t.Fatalf("forEachUnique[%s] = (%d, %v), want (%d, true)", id, got, ok, want)
		}
	}

	// Verify early error stops iteration cleanly.
	sentinelErr := errors.New("abort")
	visits := 0
	if err := idx.forEachUnique(func(ulid.ULID, uint32) error {
		visits++
		return sentinelErr
	}); !errors.Is(err, sentinelErr) || visits != 1 {
		t.Fatalf("forEachUnique early stop: err=%v visits=%d, want sentinelErr, 1", err, visits)
	}

	// Verify zero Go heap allocations during forEachUnique.
	var checksum uint64
	allocs := testing.AllocsPerRun(5, func() {
		_ = idx.forEachUnique(func(runID ulid.ULID, maxGen uint32) error {
			checksum += uint64(maxGen) + uint64(runID[0])
			return nil
		})
	})
	if allocs != 0 {
		t.Fatalf("forEachUnique allocs = %.1f, want 0 (checksum=%d)", allocs, checksum)
	}
}

func TestRecoverIntoLowGoHeap(t *testing.T) {
	const (
		numRuns      = 50_000
		numTombRuns  = 10_000
		numMultiTomb = 1_000
		numRevived   = 500
		batchSize    = 256
	)

	fs := sim.NewSimFS(sim.NewRand(7709))
	st, err := Open(fs, WithSyncIO(false))
	if err != nil {
		t.Fatalf("Open(write): %v", err)
	}

	meta := make([]byte, 64)
	evts := make([]byte, 64)
	locs := make([]ColdLoc, numRuns)
	batch := make([]*ColdRunData, 0, batchSize)
	for i := 0; i < numRuns; i++ {
		var sum Summary
		binary.LittleEndian.PutUint64(sum[0:8], uint64(i))
		binary.LittleEndian.PutUint64(sum[8:16], 1) // generation tag
		batch = append(batch, &ColdRunData{
			RunID:       makeTestRunID(uint64(i)),
			Generation:  1,
			Summary:     sum,
			MetaBytes:   meta,
			EventsBytes: evts,
		})
		if len(batch) == batchSize || i == numRuns-1 {
			start := i - len(batch) + 1
			written, err := st.WriteRunsBatch(batch)
			if err != nil {
				t.Fatalf("WriteRunsBatch: %v", err)
			}
			copy(locs[start:], written)
			batch = batch[:0]
		}
	}

	// Delete runs [0..numTombRuns) at gen=1 and flush tombstones into sealed blocks.
	for i := 0; i < numTombRuns; i++ {
		if _, _, err := st.DeleteRun(makeTestRunID(uint64(i)), 1, locs[i]); err != nil {
			t.Fatalf("DeleteRun(%d, gen=1): %v", i, err)
		}
		if (i+1)%2000 == 0 {
			if _, err := st.FlushTombstones(); err != nil {
				t.Fatalf("FlushTombstones: %v", err)
			}
		}
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(final): %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(1): %v", err)
	}

	// Write a second block with gen=2 updates + higher-gen tombstones (gen=2)
	// for [0..numMultiTomb) to exercise multi-block tombstone deduplication, plus
	// resurrected gen=3 runs for [0..numRevived) which must recover as LIVE and
	// NOT as dead tombstones.
	gen2Locs := make([]ColdLoc, numMultiTomb)
	for i := 0; i < numMultiTomb; i++ {
		var sum Summary
		binary.LittleEndian.PutUint64(sum[0:8], uint64(i))
		binary.LittleEndian.PutUint64(sum[8:16], 2)
		batch = append(batch, &ColdRunData{
			RunID:       makeTestRunID(uint64(i)),
			Generation:  2,
			Summary:     sum,
			MetaBytes:   meta,
			EventsBytes: evts,
		})
		if len(batch) == batchSize || i == numMultiTomb-1 {
			start := i - len(batch) + 1
			written, err := st.WriteRunsBatch(batch)
			if err != nil {
				t.Fatalf("WriteRunsBatch(gen=2): %v", err)
			}
			copy(gen2Locs[start:], written)
			batch = batch[:0]
		}
	}
	for i := 0; i < numMultiTomb; i++ {
		if _, _, err := st.DeleteRun(makeTestRunID(uint64(i)), 2, gen2Locs[i]); err != nil {
			t.Fatalf("DeleteRun(%d, gen=2): %v", i, err)
		}
	}
	gen2Locs = nil
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(gen=2): %v", err)
	}
	for i := 0; i < numRevived; i++ {
		var sum Summary
		binary.LittleEndian.PutUint64(sum[0:8], uint64(i))
		binary.LittleEndian.PutUint64(sum[8:16], 3) // revived gen=3 tag
		batch = append(batch, &ColdRunData{
			RunID:       makeTestRunID(uint64(i)),
			Generation:  3,
			Summary:     sum,
			MetaBytes:   meta,
			EventsBytes: evts,
		})
		if len(batch) == batchSize || i == numRevived-1 {
			if _, err := st.WriteRunsBatch(batch); err != nil {
				t.Fatalf("WriteRunsBatch(revived): %v", err)
			}
			batch = batch[:0]
		}
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(2): %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close(write): %v", err)
	}
	locs = nil
	batch = nil

	// Reopen and measure Go heap delta across streaming RecoverInto.
	st2, err := Open(fs, WithSyncIO(false))
	if err != nil {
		t.Fatalf("Open(recover): %v", err)
	}
	defer func() { _ = st2.Close() }()

	// Pre-allocate compact verification arrays before baseline GC so callback
	// accounting adds zero Go heap pressure during RecoverInto.
	liveSeen := make([]uint8, numRuns)
	deadTombGen := make([]uint8, numRuns)
	var liveCount, deadTombCount int
	var peakHeapInuse uint64

	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	stats, err := st2.RecoverInto(
		func(rr RecoveredRun) error {
			if liveCount == 0 {
				// Sample Go HeapInuse at peak while bestByRun is still live
				// and populated with all 50K candidates.
				runtime.GC()
				var peak runtime.MemStats
				runtime.ReadMemStats(&peak)
				peakHeapInuse = peak.HeapInuse
			}
			idx := binary.BigEndian.Uint64(rr.RunID[0:8]) - 1
			if idx >= numRuns {
				t.Errorf("unexpected live runID index %d", idx)
				return nil
			}
			if liveSeen[idx] != 0 {
				t.Errorf("duplicate live run %d", idx)
			}
			wantGen := uint32(1)
			if idx < numRevived {
				wantGen = 3
			}
			if rr.Generation != wantGen {
				t.Errorf("live run %d gen = %d, want %d", idx, rr.Generation, wantGen)
			}
			if gotIdx := binary.LittleEndian.Uint64(rr.Summary[0:8]); gotIdx != idx {
				t.Errorf("live run %d summary idx = %d", idx, gotIdx)
			}
			if gotTag := binary.LittleEndian.Uint64(rr.Summary[8:16]); gotTag != uint64(wantGen) {
				t.Errorf("live run %d summary tag = %d, want %d", idx, gotTag, wantGen)
			}
			liveSeen[idx] = uint8(rr.Generation)
			liveCount++
			return nil
		},
		func(runID ulid.ULID, gen uint32) error {
			idx := binary.BigEndian.Uint64(runID[0:8]) - 1
			if idx >= numRuns {
				t.Errorf("unexpected dead tomb runID index %d", idx)
				return nil
			}
			if deadTombGen[idx] != 0 {
				t.Errorf("duplicate dead tombstone for run %d", idx)
			}
			deadTombGen[idx] = uint8(gen)
			deadTombCount++
			return nil
		},
	)
	if err != nil {
		t.Fatalf("RecoverInto: %v", err)
	}

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	var heapInuseDelta, peakDelta int64
	if after.HeapInuse > before.HeapInuse {
		heapInuseDelta = int64(after.HeapInuse - before.HeapInuse)
	}
	if peakHeapInuse > before.HeapInuse {
		peakDelta = int64(peakHeapInuse - before.HeapInuse)
	}
	totalAllocDelta := after.TotalAlloc - before.TotalAlloc
	t.Logf("RecoverInto(50K runs, 10K tombstones): peak HeapInuse delta=%d KiB, post HeapInuse delta=%d KiB, TotalAlloc delta=%d KiB, Live=%d, Tombs=%d",
		peakDelta/1024, heapInuseDelta/1024, totalAllocDelta/1024, stats.LiveRunsCount, stats.TombstonesCount)

	// Off-heap bestByRun (unmapped on return) + zero-alloc tombstone streaming must
	// keep both peak and retained Go HeapInuse deltas strictly below 8 MiB.
	const maxHeapInuseDelta = 8 << 20
	if peakDelta >= maxHeapInuseDelta {
		t.Fatalf("RecoverInto peak Go HeapInuse delta = %d KiB >= 8 MiB limit", peakDelta/1024)
	}
	if heapInuseDelta >= maxHeapInuseDelta {
		t.Fatalf("RecoverInto post Go HeapInuse delta = %d KiB >= 8 MiB limit", heapInuseDelta/1024)
	}

	// Verify 100% exact recovery results.
	wantLiveCount := numRuns - numTombRuns + numRevived
	wantDeadTombCount := numTombRuns - numRevived
	if stats.LiveRunsCount != wantLiveCount || liveCount != wantLiveCount {
		t.Fatalf("live count: stats=%d callback=%d, want %d", stats.LiveRunsCount, liveCount, wantLiveCount)
	}
	if stats.TombstonesCount != numTombRuns {
		t.Fatalf("stats.TombstonesCount = %d, want %d", stats.TombstonesCount, numTombRuns)
	}
	if deadTombCount != wantDeadTombCount {
		t.Fatalf("dead tombstones emitted = %d, want %d", deadTombCount, wantDeadTombCount)
	}

	for i := 0; i < numRuns; i++ {
		switch {
		case i < numRevived:
			if liveSeen[i] != 3 || deadTombGen[i] != 0 {
				t.Fatalf("revived run %d: liveSeen=%d deadTombGen=%d, want 3, 0", i, liveSeen[i], deadTombGen[i])
			}
		case i < numMultiTomb:
			if liveSeen[i] != 0 || deadTombGen[i] != 2 {
				t.Fatalf("multi-tomb run %d: liveSeen=%d deadTombGen=%d, want 0, 2", i, liveSeen[i], deadTombGen[i])
			}
		case i < numTombRuns:
			if liveSeen[i] != 0 || deadTombGen[i] != 1 {
				t.Fatalf("tomb run %d: liveSeen=%d deadTombGen=%d, want 0, 1", i, liveSeen[i], deadTombGen[i])
			}
		default:
			if liveSeen[i] != 1 || deadTombGen[i] != 0 {
				t.Fatalf("live run %d: liveSeen=%d deadTombGen=%d, want 1, 0", i, liveSeen[i], deadTombGen[i])
			}
		}
	}
}

func BenchmarkColdRunBlockIndex500K(b *testing.B) {
	const numRuns = 500_000
	var idx coldRunBlockIndex
	if err := idx.init(numRuns); err != nil {
		b.Fatalf("init: %v", err)
	}
	defer func() { _ = idx.close() }()

	for i := uint64(0); i < numRuns; i++ {
		if err := idx.add(makeTestRunID(i), uint32(i%500)+1); err != nil {
			b.Fatalf("add(%d): %v", i, err)
		}
	}

	b.Run("Has", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if !idx.has(makeTestRunID(uint64(i) % numRuns)) {
				b.Fatal("unexpected miss")
			}
		}
	})

	b.Run("BlockIDs", func(b *testing.B) {
		b.ReportAllocs()
		var buf [8]uint32
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			got := idx.blockIDs(makeTestRunID(uint64(i)%numRuns), buf[:0])
			if len(got) != 1 {
				b.Fatalf("len(blockIDs) = %d, want 1", len(got))
			}
		}
	})
}

// TestColdStoreAbandonAfterCrashReleasesMmapsAndPreservesDisk is a regression
// test for MEDIUM #10: AbandonAfterCrash must unmap runBlockIdx/tombBlockIdx
// and close open handles WITHOUT flushing pending tombstones or touching disk.
func TestColdStoreAbandonAfterCrashReleasesMmapsAndPreservesDisk(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7710))
	st, err := Open(fs)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	r1 := makeTestRunID(1)
	r2 := makeTestRunID(2)
	locs, err := st.WriteRunsBatch([]*ColdRunData{
		{RunID: r1, Generation: 1, MetaBytes: []byte("m1"), EventsBytes: []byte("e1")},
		{RunID: r2, Generation: 1, MetaBytes: []byte("m2"), EventsBytes: []byte("e2")},
	})
	if err != nil {
		t.Fatalf("WriteRunsBatch: %v", err)
	}
	if _, _, err := st.DeleteRun(r1, 2, locs[0]); err != nil {
		t.Fatalf("DeleteRun(r1): %v", err)
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	// Buffer a second tombstone that MUST NOT be flushed to disk on AbandonAfterCrash.
	if _, _, err := st.DeleteRun(r2, 2, locs[1]); err != nil {
		t.Fatalf("DeleteRun(r2): %v", err)
	}

	st.mu.RLock()
	hasRunMmap := st.runBlockIdx.region != nil
	hasTombMmap := st.tombBlockIdx.region != nil
	st.mu.RUnlock()
	if !hasRunMmap || !hasTombMmap {
		t.Fatalf("expected non-nil block index regions before AbandonAfterCrash (run=%v tomb=%v)", hasRunMmap, hasTombMmap)
	}

	// Snapshot disk state before AbandonAfterCrash.
	snapshotFiles := func() map[string][]byte {
		names, listErr := fs.List()
		if listErr != nil {
			t.Fatalf("fs.List: %v", listErr)
		}
		out := make(map[string][]byte, len(names))
		for _, name := range names {
			f, openErr := fs.Open(name)
			if openErr != nil {
				t.Fatalf("fs.Open(%s): %v", name, openErr)
			}
			sz, szErr := f.Size()
			if szErr != nil {
				_ = f.Close()
				t.Fatalf("Size(%s): %v", name, szErr)
			}
			buf := make([]byte, sz)
			if sz > 0 {
				if _, rErr := f.Pread(buf, 0); rErr != nil {
					_ = f.Close()
					t.Fatalf("Pread(%s): %v", name, rErr)
				}
			}
			_ = f.Close()
			out[name] = buf
		}
		return out
	}
	before := snapshotFiles()

	st.AbandonAfterCrash()

	st.mu.RLock()
	closed := st.closed
	runRegion := st.runBlockIdx.region
	tombRegion := st.tombBlockIdx.region
	st.mu.RUnlock()
	if !closed || runRegion != nil || tombRegion != nil {
		t.Fatalf("after AbandonAfterCrash: closed=%v runRegionNil=%v tombRegionNil=%v",
			closed, runRegion == nil, tombRegion == nil)
	}

	after := snapshotFiles()
	if len(before) != len(after) {
		t.Fatalf("disk file count changed: before=%d after=%d", len(before), len(after))
	}
	for name, b := range before {
		a, ok := after[name]
		if !ok || string(a) != string(b) {
			t.Fatalf("disk file %s modified by AbandonAfterCrash", name)
		}
	}

	// Reopening must recover r2 as still live (unflushed tombstone was NOT written).
	st2, err := Open(fs)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = st2.Close() }()
	res, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if _, ok := res.LiveRuns[r2]; !ok {
		t.Fatalf("expected r2 to still be live after AbandonAfterCrash")
	}
}

// TestRecoverPresizeBoundedWithSparseFreeBlocks is a regression test for MEDIUM
// #11: when a cold store has a dense sealed standard block followed by many
// empty/free/uncommitted block files, presizeRunMaps must cap its initial
// capacity conservatively and never overflow or abort RecoverInto.
func TestRecoverPresizeBoundedWithSparseFreeBlocks(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7711))
	st, err := Open(fs)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Write 50 small runs into block 1 and seal it.
	batch := make([]*ColdRunData, 50)
	for i := range batch {
		batch[i] = &ColdRunData{
			RunID:       makeTestRunID(uint64(i + 1)),
			Generation:  1,
			MetaBytes:   []byte("meta"),
			EventsBytes: []byte("evts"),
		}
	}
	if _, err := st.WriteRunsBatch(batch); err != nil {
		t.Fatalf("WriteRunsBatch: %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Create 2,000 empty/uncommitted block files so entryHint * remainingBlocks
	// would be 100,000+ if uncapped (and verify recovery succeeds with bounded cap).
	for bid := uint32(10); bid < 2010; bid++ {
		f, cErr := fs.Open(blockFileName(bid))
		if cErr != nil {
			t.Fatalf("Open block %d: %v", bid, cErr)
		}
		_ = f.Close()
	}

	st2, err := Open(fs)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = st2.Close() }()

	liveCount := 0
	if _, err := st2.RecoverInto(
		func(RecoveredRun) error {
			liveCount++
			return nil
		},
		func(ulid.ULID, uint32) error { return nil },
	); err != nil {
		t.Fatalf("RecoverInto failed on sparse/free-heavy store: %v", err)
	}
	if liveCount != 50 {
		t.Fatalf("RecoverInto liveCount = %d, want 50", liveCount)
	}
	st2.mu.RLock()
	runCap := st2.runBlockIdx.cap
	st2.mu.RUnlock()
	if runCap > (1 << 20) {
		t.Fatalf("runBlockIdx.cap = %d exceeds bounded presize cap", runCap)
	}
}
