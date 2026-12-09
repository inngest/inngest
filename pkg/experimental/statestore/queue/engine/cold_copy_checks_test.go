package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// coldCopyStats counts what checkColdCopies saw in one call.
type coldCopyStats struct {
	// ColdRefs is the number of live cold index entries that the check read
	// back from the store.
	ColdRefs int
	// Located is the number of those entries that carry a ColdLocHint.
	Located int
	// Blocks is the number of live blocks that at least one located FIFO entry
	// names.
	Blocks int
	// StaleHints is the number of located entries whose hinted block is freed
	// or reused. The item can be in another block after DefragStepItems or
	// wheel cascade, so ReadItemAt verifies its current physical copy.
	StaleHints int
	// ExcessBlocks and ExcessItems count blocks whose LiveItems is above the
	// number of live entries that name them (e.g., dead/superseded copies
	// awaiting lazy skip/trim/defrag).
	ExcessBlocks int
	ExcessItems  int64
}

func (s coldCopyStats) String() string {
	return fmt.Sprintf("coldRefs=%d located=%d blocks=%d staleHints=%d excessBlocks=%d excessItems=%d",
		s.ColdRefs, s.Located, s.Blocks, s.StaleHints, s.ExcessBlocks, s.ExcessItems)
}

type coldCopyBlockKey struct {
	id    uint32
	epoch uint64
}

// checkColdCopies checks the cold store against the live cold entries in
// tbl.coldIdx (filtered by tracker, inTransitCold, ptrReg, pendingIdxDeletes,
// and tombstones). Every live cold item must be readable from the store at its
// current MutLSN, store LiveItems must not fall below the number of live cold
// entries, and no live block may have LiveItems below the number of live FIFO
// entries that name it. Call it between operations, when no refill or WAL
// apply runs.
func checkColdCopies(ctx context.Context, tbl *Table) (coldCopyStats, error) {
	var stats coldCopyStats
	if tbl == nil || tbl.cold == nil || tbl.coldIdx == nil {
		return stats, nil
	}
	tbl.coldGateMu.Lock()
	defer tbl.coldGateMu.Unlock()

	entries, err := coldCopyIndexEntriesLocked(tbl)
	if err != nil {
		return stats, err
	}
	stats.ColdRefs = len(entries)
	_, isFake := tbl.cold.(*fakeColdQueueStore)
	var odirectEntries []ColdIndexEntry
	var shallowEntries []ColdIndexEntry
	byBlock := map[coldCopyBlockKey][]ColdIndexEntry{}
	for _, e := range entries {
		if e.IsShallow {
			shallowEntries = append(shallowEntries, e)
			continue
		}
		odirectEntries = append(odirectEntries, e)
		if e.ColdLoc.Valid {
			stats.Located++
			// In ODirectFIFOWheelStore, wheel items may cascade to a lower
			// wheel level while their original 0x11 shared block remains live
			// for another slot; FIFO items never leave a still-live block.
			if isFake || !e.IsWheel {
				k := coldCopyBlockKey{
					id:    e.ColdLoc.BlockID,
					epoch: e.ColdLoc.BlockEpoch,
				}
				byBlock[k] = append(byBlock[k], e)
			}
		}
	}

	if len(shallowEntries) > 0 {
		if err := checkShallowColdCopiesLocked(tbl, shallowEntries); err != nil {
			return stats, err
		}
	}

	switch cold := tbl.cold.(type) {
	case *fakeColdQueueStore:
		if err := checkFakeColdCopies(cold, tbl.vshard, odirectEntries, byBlock, &stats); err != nil {
			return stats, err
		}
	case *coldqueue.ODirectFIFOWheelStore:
		if err := checkStoreColdCopies(ctx, cold, tbl.vshard, odirectEntries, byBlock, &stats); err != nil {
			return stats, err
		}
	default:
		return stats, fmt.Errorf("checkColdCopies: cold store %T has no block inspection", tbl.cold)
	}
	return stats, nil
}

func checkShallowColdCopiesLocked(tbl *Table, shallowEntries []ColdIndexEntry) error {
	checkedPtrs := make(map[coldqueue.PointerHash]struct{})
	for _, e := range shallowEntries {
		got, found, err := tbl.readShallowFIFOItemUnderColdGateLocked(e.PointerHash, e.ItemIDHash, e.EnqueueLSN, e.MutLSN, e.AtMS)
		if err != nil {
			return fmt.Errorf("cold copy check: read shallow item %x: %w", e.ItemIDHash, err)
		}
		if !found || coldItemMutLSN(&got) != e.MutLSN {
			return fmt.Errorf("cold copy check: cold index names shallow FIFO item %x (enqLSN=%d mutLSN=%d atMS=%d) but 'q' has no matching live copy (found=%v copyMutLSN=%d)",
				e.ItemIDHash, e.EnqueueLSN, e.MutLSN, e.AtMS, found, coldItemMutLSN(&got))
		}
		if _, done := checkedPtrs[e.PointerHash]; !done {
			checkedPtrs[e.PointerHash] = struct{}{}
			if !tbl.odirectFIFOEmptyLocked(e.PointerHash) {
				return fmt.Errorf("cold copy check: pointer %x has live shallow 'q' items while ODirect FIFO lanes are non-empty", e.PointerHash)
			}
		}
	}
	return nil
}

// coldCopyIndexEntriesLocked returns the live cold entries in tbl.coldIdx,
// sorted by ItemIDHash. Caller locks tbl.coldGateMu.
func coldCopyIndexEntriesLocked(tbl *Table) ([]ColdIndexEntry, error) {
	if tbl.coldIdx == nil || tbl.coldItemCount.Load() <= 0 {
		return nil, nil
	}

	var pendingDelEpoch map[queue.ItemKey]uint64
	if len(tbl.pendingIdxDeletes) > 0 {
		pendingDelEpoch = make(map[queue.ItemKey]uint64)
		for _, b := range tbl.pendingIdxDeletes {
			for _, k := range b.keys {
				if b.upToEpoch > pendingDelEpoch[k.ItemIDHash] {
					pendingDelEpoch[k.ItemIDHash] = b.upToEpoch
				}
			}
		}
	}

	maxValid, aborted := tbl.coldIdxReadState()
	if maxValid == 0 {
		return nil, nil
	}

	var raw []ColdIndexEntry
	switch idx := tbl.coldIdx.(type) {
	case *MemColdIndex:
		idx.mu.Lock()
		if idx.closed {
			idx.mu.Unlock()
			return nil, ErrColdIndexClosed
		}
		for _, byEpoch := range idx.items {
			if best, ok := resolveMemColdEntry(byEpoch, maxValid, aborted); ok {
				raw = append(raw, best)
			}
		}
		idx.mu.Unlock()

	case *PebbleColdIndex:
		idx.mu.RLock()
		if idx.closed || idx.db == nil {
			idx.mu.RUnlock()
			return nil, ErrColdIndexClosed
		}
		it, err := idx.db.NewIter(nil)
		if err != nil {
			idx.mu.RUnlock()
			return nil, err
		}
		var curKey queue.ItemKey
		hasCur := false
		acceptedCur := false
		deletedAllCur := false
		var maxDeletedMutCur uint64
		for ok := it.SeekGE([]byte{coldIdxPrefixItem}); ok; ok = it.Next() {
			pk := it.Key()
			if len(pk) == 0 || pk[0] != coldIdxPrefixItem {
				break
			}
			if len(pk) != coldIdxItemKeyLen {
				_ = it.Close()
				idx.mu.RUnlock()
				return nil, fmt.Errorf("checkColdCopies: unexpected Pebble item key length %d", len(pk))
			}
			var itemKey queue.ItemKey
			copy(itemKey[:], pk[1:17])
			if !hasCur || itemKey != curKey {
				curKey = itemKey
				hasCur = true
				acceptedCur = false
				deletedAllCur = false
				maxDeletedMutCur = 0
			}
			if acceptedCur || deletedAllCur {
				continue
			}
			ep := ^binary.BigEndian.Uint64(pk[17:25])
			if !IsValidColdIdxEpoch(ep, maxValid, aborted) {
				continue
			}
			val, valErr := it.ValueAndErr()
			if valErr != nil {
				_ = it.Close()
				idx.mu.RUnlock()
				return nil, valErr
			}
			ent, decErr := decodeColdIdxItemVal(itemKey, ep, val)
			if decErr != nil {
				_ = it.Close()
				idx.mu.RUnlock()
				return nil, decErr
			}
			if ent.deleted {
				if ent.MutLSN == 0 {
					deletedAllCur = true
				} else if ent.MutLSN > maxDeletedMutCur {
					maxDeletedMutCur = ent.MutLSN
				}
				continue
			}
			if maxDeletedMutCur > 0 && ent.MutLSN <= maxDeletedMutCur {
				continue
			}
			raw = append(raw, ent)
			acceptedCur = true
		}
		iterErr := it.Error()
		closeErr := it.Close()
		idx.mu.RUnlock()
		if iterErr != nil {
			return nil, iterErr
		}
		if closeErr != nil {
			return nil, closeErr
		}

	default:
		return nil, fmt.Errorf("checkColdCopies: cold index %T has no scan support", tbl.coldIdx)
	}

	sort.Slice(raw, func(i, j int) bool { return raw[i].ItemIDHash.Less(raw[j].ItemIDHash) })

	// Pre-resolve any evicted pointers via ColdIndex 'h' strictly off trackerMu.
	evictedPtrKeys := make(map[coldqueue.PointerHash]queue.PointerKey)
	for _, ent := range raw {
		if _, ok := tbl.ptrReg.Lookup(ent.PointerHash); ok {
			continue
		}
		if _, cached := evictedPtrKeys[ent.PointerHash]; cached {
			continue
		}
		if ptr, ok, err := tbl.coldIdx.GetPointerKey(ent.PointerHash, maxValid, aborted); err == nil && ok {
			evictedPtrKeys[ent.PointerHash] = ptr
		}
	}

	tbl.trackerMu.Lock()
	defer tbl.trackerMu.Unlock()

	entries := make([]ColdIndexEntry, 0, len(raw))
	for _, ent := range raw {
		if maxDel := pendingDelEpoch[ent.ItemIDHash]; maxDel > 0 && ent.SpillEpoch <= maxDel {
			continue
		}
		if tbl.tracker.HasItem(ent.ItemIDHash) {
			continue
		}
		if _, moving := tbl.inTransitCold[ent.ItemIDHash]; moving {
			continue
		}
		ptr, ok := tbl.ptrReg.Lookup(ent.PointerHash)
		if !ok {
			ptr, ok = evictedPtrKeys[ent.PointerHash]
			if !ok {
				continue
			}
		}
		if tbl.tombstones.IsColdItemDead(ptr.Scope.L4, ent.PointerHash, ent.GroupID, ent.ItemIDHash, ent.EnqueueLSN, ent.MutLSN) {
			continue
		}
		entries = append(entries, ent)
	}
	return entries, nil
}

func checkStoreColdCopies(
	ctx context.Context,
	cold *coldqueue.ODirectFIFOWheelStore,
	vshard coldqueue.VShardID,
	entries []ColdIndexEntry,
	byBlock map[coldCopyBlockKey][]ColdIndexEntry,
	stats *coldCopyStats,
) error {
	for _, e := range entries {
		got, found, err := cold.ReadItemAt(ctx, vshard, e.PointerHash, e.ItemIDHash, e.EnqueueLSN, e.MutLSN, e.AtMS, e.ColdLoc)
		if err != nil {
			return fmt.Errorf("cold copy check: ReadItemAt item %x: %w", e.ItemIDHash, err)
		}
		if !found || coldItemMutLSN(&got) != e.MutLSN {
			return fmt.Errorf("cold copy check: cold index names cold item %x (enqLSN=%d mutLSN=%d block=%d/%d type=%#x) but the store has no copy at that mutLSN (found=%v copyMutLSN=%d)",
				e.ItemIDHash, e.EnqueueLSN, e.MutLSN, e.ColdLoc.BlockID, e.ColdLoc.BlockEpoch, e.ColdLoc.BlockType, found, coldItemMutLSN(&got))
		}
	}
	if storeLive := cold.Stats().LiveItems; storeLive < int64(len(entries)) {
		return fmt.Errorf("cold copy check: store LiveItems=%d below %d live cold index entries", storeLive, len(entries))
	}
	return checkColdCopyBlocks(byBlock, stats, func(k coldCopyBlockKey) (int32, bool) {
		return cold.BlockLiveItems(k.id, k.epoch)
	})
}

func checkFakeColdCopies(
	cold *fakeColdQueueStore,
	vshard coldqueue.VShardID,
	entries []ColdIndexEntry,
	byBlock map[coldCopyBlockKey][]ColdIndexEntry,
	stats *coldCopyStats,
) error {
	cold.mu.Lock()
	defer cold.mu.Unlock()
	type copyKey struct {
		item   queue.ItemKey
		enqLSN uint64
		mutLSN uint64
	}
	stored := map[copyKey]bool{}
	add := func(ent fakeColdEntry) {
		if blk := cold.blocks[ent.blockID]; blk != nil && blk.freed {
			return
		}
		stored[copyKey{
			item:   ent.item.ItemIDHash,
			enqLSN: ent.item.EnqueueLSN,
			mutLSN: coldItemMutLSN(&ent.item),
		}] = true
	}
	for k, list := range cold.fifos {
		if k.vshard != vshard {
			continue
		}
		for _, ent := range list {
			add(ent)
		}
	}
	for _, ent := range cold.future[vshard] {
		add(ent)
	}
	for _, e := range entries {
		if !stored[copyKey{
			item:   e.ItemIDHash,
			enqLSN: e.EnqueueLSN,
			mutLSN: e.MutLSN,
		}] {
			return fmt.Errorf("cold copy check: cold index names cold item %x (enqLSN=%d mutLSN=%d block=%d/%d) but the fake store has no unread copy at that mutLSN in a live block",
				e.ItemIDHash, e.EnqueueLSN, e.MutLSN, e.ColdLoc.BlockID, e.ColdLoc.BlockEpoch)
		}
	}
	return checkColdCopyBlocks(byBlock, stats, func(k coldCopyBlockKey) (int32, bool) {
		blk := cold.blocks[k.id]
		if blk == nil || blk.freed || blk.epoch != k.epoch {
			return 0, false
		}
		return blk.liveItems, true
	})
}

// checkColdCopyBlocks compares the LiveItems of each block with the live cold
// index entries that name it.
func checkColdCopyBlocks(byBlock map[coldCopyBlockKey][]ColdIndexEntry, stats *coldCopyStats, liveItems func(coldCopyBlockKey) (int32, bool)) error {
	keys := make([]coldCopyBlockKey, 0, len(byBlock))
	for k := range byBlock {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].id != keys[j].id {
			return keys[i].id < keys[j].id
		}
		return keys[i].epoch < keys[j].epoch
	})
	for _, k := range keys {
		named := byBlock[k]
		live, ok := liveItems(k)
		if !ok {
			stats.StaleHints += len(named)
			continue
		}
		stats.Blocks++
		if int(live) < len(named) {
			return fmt.Errorf("cold copy check: block %d epoch %d has LiveItems=%d but %d cold index entries name it (first item %x mutLSN=%d)",
				k.id, k.epoch, live, len(named), named[0].ItemIDHash, named[0].MutLSN)
		}
		if int(live) > len(named) {
			stats.ExcessBlocks++
			stats.ExcessItems += int64(int(live) - len(named))
		}
	}
	return nil
}

// coldCopyCheckEvery returns how often an oracle runs checkColdCopies, in
// steps. QUEUE_COLD_COPY_CHECK_EVERY sets it. 0 turns the check off.
func coldCopyCheckEvery() int {
	if v := os.Getenv("QUEUE_COLD_COPY_CHECK_EVERY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return 1
}

// requireColdCopies runs checkColdCopies at the steps that
// coldCopyCheckEvery selects and fails t on the first error.
func requireColdCopies(t testing.TB, ctx context.Context, tbl *Table, step int) {
	t.Helper()
	every := coldCopyCheckEvery()
	if every == 0 || step%every != 0 {
		return
	}
	if _, err := checkColdCopies(ctx, tbl); err != nil {
		t.Fatalf("step %d: %v", step, err)
	}
}

// requireColdCopiesAt runs checkColdCopies once at a point that label names,
// such as the quiescence drain, unless QUEUE_COLD_COPY_CHECK_EVERY is 0.
func requireColdCopiesAt(t testing.TB, ctx context.Context, tbl *Table, label string) {
	t.Helper()
	if coldCopyCheckEvery() == 0 {
		return
	}
	if _, err := checkColdCopies(ctx, tbl); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
}

// oracleBudget returns the seeds and the step count for one randomized
// oracle. QUEUE_ORACLE_LONG=1 runs seeds 1 to 40 for 1000 steps each.
// QUEUE_ORACLE_SEEDS=n runs seeds 1 to n, and QUEUE_ORACLE_STEPS=n sets the
// step count. Without them the oracle runs the seeds and steps it passes in.
func oracleBudget(seeds []int64, steps int) ([]int64, int) {
	n := 0
	if os.Getenv("QUEUE_ORACLE_LONG") == "1" {
		n, steps = 40, 1000
	}
	if v := os.Getenv("QUEUE_ORACLE_SEEDS"); v != "" {
		if x, err := strconv.Atoi(v); err == nil && x > 0 {
			n = x
		}
	}
	if v := os.Getenv("QUEUE_ORACLE_STEPS"); v != "" {
		if x, err := strconv.Atoi(v); err == nil && x > 0 {
			steps = x
		}
	}
	if n > 0 {
		seeds = make([]int64, n)
		for i := range seeds {
			seeds[i] = int64(i + 1)
		}
	}
	return seeds, steps
}

// enablePlacementBuggify turns on the coldqueue placement points for one
// test. Those points seal 0x10, 0x11, and 0x12 blocks and flush staging slabs
// early, so a later copy of an item lands in a different block from its older
// copy. Buggify state is global, so a test that calls this must not run in
// parallel with other tests.
func enablePlacementBuggify(t testing.TB, seed int64) {
	t.Helper()
	t.Cleanup(sim.EnableBuggify(uint64(seed)))
}

// enableOraclePlacementBuggify turns the placement points on for one run of a
// randomized real-store oracle when QUEUE_PLACEMENT_BUGGIFY=1. Without them a
// mutated item spills again into the same open block in most runs, and a
// decrement for its stale copy frees no block early.
func enableOraclePlacementBuggify(t testing.TB, seed int64) {
	t.Helper()
	if os.Getenv("QUEUE_PLACEMENT_BUGGIFY") != "1" {
		return
	}
	enablePlacementBuggify(t, seed)
}

// coldCopyEntryOf returns the live ColdIndexEntry for id if id is currently in
// the cold tier (not in Hot/L0/InProg, not inTransitCold, not masked by a
// pending ColdIndex delete, and not dead in tombstones).
func coldCopyEntryOf(tbl *Table, id queue.ItemKey) (ColdIndexEntry, bool) {
	if tbl == nil || tbl.coldIdx == nil {
		return ColdIndexEntry{}, false
	}
	tbl.coldGateMu.Lock()
	defer tbl.coldGateMu.Unlock()

	tbl.trackerMu.Lock()
	if tbl.tracker.HasItem(id) {
		tbl.trackerMu.Unlock()
		return ColdIndexEntry{}, false
	}
	if _, moving := tbl.inTransitCold[id]; moving {
		tbl.trackerMu.Unlock()
		return ColdIndexEntry{}, false
	}
	tbl.trackerMu.Unlock()

	ent, _, ok := tbl.lookupLiveColdItem(id)
	if !ok {
		return ColdIndexEntry{}, false
	}
	for _, b := range tbl.pendingIdxDeletes {
		if ent.SpillEpoch > b.upToEpoch {
			continue
		}
		for _, k := range b.keys {
			if k.ItemIDHash == id {
				return ColdIndexEntry{}, false
			}
		}
	}
	return ent, true
}

// requireNewBlockForX fails t unless X and Y are cold in different blocks.
func requireNewBlockForX(t *testing.T, tbl *Table, x, y queue.ItemKey) {
	t.Helper()
	xe, xok := coldCopyEntryOf(tbl, x)
	ye, yok := coldCopyEntryOf(tbl, y)
	if !xok || !yok || !xe.ColdLoc.Valid || !ye.ColdLoc.Valid ||
		(xe.ColdLoc.BlockID == ye.ColdLoc.BlockID && xe.ColdLoc.BlockEpoch == ye.ColdLoc.BlockEpoch) {
		t.Fatalf("X did not spill again to a new block: X ok=%v loc=%+v, Y ok=%v loc=%+v",
			xok, xe.ColdLoc, yok, ye.ColdLoc)
	}
}

func openColdCopyCheckShard(t *testing.T, kHot int) (*Shard, *Table, *sim.SimClock, *coldqueue.ODirectFIFOWheelStore) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(5151))
	coldFS := sim.NewSimFS(sim.NewRand(5152))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                  coldFS,
		Clock:               clk,
		SyncIO:              true,
		MaxDedicatedBuffers: 1,
	})
	if err != nil {
		_ = w.Close()
		t.Fatalf("coldqueue.Open: %v", err)
	}
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     1,
		VShard:      1,
		WAL:         w,
		Cold:        cold,
		Clock:       clk,
		AutoPersist: true,
		MaxKHot:     kHot,
		MinKHot:     kHot,
	})
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		t.Fatalf("OpenShard: %v", err)
	}
	t.Cleanup(func() {
		_ = sh.Close()
		_ = cold.Close()
		_ = w.Close()
	})
	return sh, sh.Table(), clk, cold
}

// A refill reads two items. W sits behind the stale copy of X and Y in X's
// old 0x10 block, so skipping the stale copy must not free the block before W
// is read. checkColdCopies runs after every step.
func TestColdCopyCheck_RealStoreStaleCopyRoute(t *testing.T) {
	ctx := context.Background()
	sh, tbl, clk, _ := openColdCopyCheckShard(t, 2)
	check := func(step string) {
		t.Helper()
		if _, err := checkColdCopies(ctx, tbl); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}
	largePayload := bytes.Repeat([]byte("c"), coldqueue.SharedSlotPayloadCap+1024)
	ptrA := makeScopedPtr(3, 4, 5, 6, 1, 91)
	ptrB := makeScopedPtr(3, 4, 5, 6, 1, 92)
	base := clk.NowMS()
	ids := map[string]queue.ItemKey{}
	seq := uint64(0)
	enqueue := func(ptr queue.PointerKey, name string, atMS int64) {
		t.Helper()
		seq++
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(name),
			GroupID: makeGroupIDWithTS(atMS, seq),
			AtMS:    atMS,
			Payload: largePayload,
		})
		if err != nil {
			t.Fatalf("Enqueue %s: %v", name, err)
		}
		ids[name] = r.ItemIDHash
		check("enqueue " + name)
	}
	for i, n := range []string{"H1", "H2", "X", "Y", "W"} {
		enqueue(ptrA, n, base+int64(i)*10)
	}
	// The third item of ptrB spills and seals the open 0x10 block of ptrA.
	for i, n := range []string{"G1", "G2", "Z"} {
		enqueue(ptrB, n, base+int64(i)*10)
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	clk.Advance(time.Second)
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   ids["X"],
		HasAtMS:      true,
		NewAtMS:      base + 500,
		UnleasedOnly: true,
	}); err != nil {
		t.Fatalf("MutateItemByID X: %v", err)
	}
	check("mutate X")
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("second FlushAndCheckpoint: %v", err)
	}
	check("second spill")
	requireNewBlockForX(t, tbl, ids["X"], ids["Y"])

	got := map[string]int{}
	for _, ptr := range []queue.PointerKey{ptrA, ptrB} {
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  ptr,
				MaxItems: 1,
			})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			it := resp.Items[0]
			got[string(it.ItemID)]++
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
			check("claim " + string(it.ItemID))
		}
	}
	for name := range ids {
		if got[name] != 1 {
			t.Errorf("item %s claimed %d times, want 1", name, got[name])
		}
	}
	if st := tbl.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 {
		t.Fatalf("items left after drain: %+v", st)
	}
}

// X, Y, and W share one wheel block of the fake store. A ResetAttempt mutate
// moves X out and X spills to a new block. Promoting the stale copy of X must
// not free the old block while Y and W are not yet due.
func TestColdCopyCheck_FakeStoreWheelRoute(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
	})
	check := func(step string) {
		t.Helper()
		if _, err := checkColdCopies(ctx, tbl); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}
	spill := func() {
		if _, _, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN); err != nil {
			t.Fatalf("SpillAndCheckpoint: %v", err)
		}
	}
	ptr := makeScopedPtr(3, 4, 5, 6, 1, 94)
	base := clk.NowMS()
	ids := map[string]queue.ItemKey{}
	for i, n := range []string{"X", "Y", "W"} {
		atMS := base + 10*60_000 + int64(i)*10*60_000
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(n),
			GroupID: makeGroupIDWithTS(atMS, uint64(i+1)),
			AtMS:    atMS,
			Payload: []byte("payload"),
		})
		if err != nil {
			t.Fatalf("Enqueue %s: %v", n, err)
		}
		ids[n] = r.ItemIDHash
	}
	spill()
	check("first spill")
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   ids["X"],
		ResetAttempt: true,
		UnleasedOnly: true,
	}); err != nil {
		t.Fatalf("MutateItemByID: %v", err)
	}
	check("mutate X")
	spill()
	check("second spill")
	requireNewBlockForX(t, tbl, ids["X"], ids["Y"])
	got := map[string]int{}
	for round := 0; round < 3; round++ {
		clk.Advance(10*time.Minute + time.Second)
		if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
			t.Fatalf("PromoteDue: %v", err)
		}
		check(fmt.Sprintf("promote round %d", round))
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  ptr,
				MaxItems: 1,
			})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			it := resp.Items[0]
			got[string(it.ItemID)]++
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
			check("claim " + string(it.ItemID))
		}
	}
	for n := range ids {
		if got[n] != 1 {
			t.Errorf("item %s claimed %d times, want 1", n, got[n])
		}
	}
}

// A block LiveItems count below the live cold entries naming it, and a block
// freed under a live cold item, must both fail checkColdCopies.
func TestColdCopyCheck_ReportsLowBlockCountAndFreedBlock(t *testing.T) {
	t.Run("FakeStoreLowLiveItemsAndFreedBlock", func(t *testing.T) {
		ctx := context.Background()
		tbl, _, clk, cold, _ := newTestTable(t, func(o *TableOptions) {
			o.MaxKHot = 2
			o.MinKHot = 2
		})
		ptr := makeScopedPtr(3, 4, 5, 6, 1, 93)
		base := clk.NowMS()
		var xID queue.ItemKey
		// Enqueue 3 future items into L0 so SpillAndCheckpoint spills all 3 in
		// one PutFuture batch into a single fakeColdQueueStore block.
		for i, n := range []string{"X", "Y", "W"} {
			atMS := base + 10*60_000 + int64(i)*10*60_000
			r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(n),
				GroupID: makeGroupIDWithTS(atMS, uint64(i+1)),
				AtMS:    atMS,
				Payload: []byte("payload"),
			})
			if err != nil {
				t.Fatalf("Enqueue %s: %v", n, err)
			}
			if n == "X" {
				xID = r.ItemIDHash
			}
		}
		if _, _, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN); err != nil {
			t.Fatalf("SpillAndCheckpoint: %v", err)
		}
		stats, err := checkColdCopies(ctx, tbl)
		if err != nil {
			t.Fatalf("clean state: %v", err)
		}
		if stats.ColdRefs != 3 || stats.Blocks != 1 {
			t.Fatalf("want 3 cold refs in 1 block, got %s", stats)
		}
		xe, ok := coldCopyEntryOf(tbl, xID)
		if !ok || !xe.ColdLoc.Valid {
			t.Fatalf("X missing cold loc: ok=%v loc=%+v", ok, xe.ColdLoc)
		}
		cold.mu.Lock()
		cold.blocks[xe.ColdLoc.BlockID].liveItems--
		cold.mu.Unlock()
		if _, err := checkColdCopies(ctx, tbl); err == nil || !strings.Contains(err.Error(), "LiveItems=2 but 3 cold index entries") {
			t.Fatalf("low LiveItems: want a block count error, got %v", err)
		}
		cold.mu.Lock()
		cold.blocks[xe.ColdLoc.BlockID].liveItems = 0
		cold.blocks[xe.ColdLoc.BlockID].freed = true
		cold.mu.Unlock()
		if _, err := checkColdCopies(ctx, tbl); err == nil || !strings.Contains(err.Error(), "no unread copy at that mutLSN") {
			t.Fatalf("freed block: want a missing copy error, got %v", err)
		}
	})

	t.Run("RealStoreFreedBlock", func(t *testing.T) {
		ctx := context.Background()
		_, tbl, clk, cold := openColdCopyCheckShard(t, 2)
		largePayload := bytes.Repeat([]byte("c"), coldqueue.SharedSlotPayloadCap+1024)
		ptr := makeScopedPtr(3, 4, 5, 6, 1, 95)
		base := clk.NowMS()
		for i, n := range []string{"H1", "H2", "X", "Y", "W"} {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(n),
				GroupID: makeGroupIDWithTS(base+int64(i)*10, uint64(i+1)),
				AtMS:    base + int64(i)*10,
				Payload: largePayload,
			}); err != nil {
				t.Fatalf("Enqueue %s: %v", n, err)
			}
		}
		stats, err := checkColdCopies(ctx, tbl)
		if err != nil {
			t.Fatalf("clean state: %v", err)
		}
		if stats.ColdRefs != 3 || stats.Blocks != 1 {
			t.Fatalf("want 3 cold refs in 1 block, got %s", stats)
		}
		// Drop the pointer FIFO directly on cold behind Table's back to simulate
		// a block freed while ColdIndex still names live items in it.
		if _, err := cold.DropPointerFIFO(1, ptr.PointerHash(), math.MaxUint64); err != nil {
			t.Fatalf("DropPointerFIFO: %v", err)
		}
		if _, err := checkColdCopies(ctx, tbl); err == nil || !strings.Contains(err.Error(), "no copy at that mutLSN") {
			t.Fatalf("freed block: want a missing copy error, got %v", err)
		}
	})
}
