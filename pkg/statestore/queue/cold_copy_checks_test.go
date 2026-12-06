package queue

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
)

// coldCopyStats counts what checkColdCopies saw in one call.
type coldCopyStats struct {
	// ColdRefs is the number of tracker refs in the cold tier that the check
	// read back from the store.
	ColdRefs int
	// Located is the number of those refs that name a block.
	Located int
	// Blocks is the number of live blocks that at least one ref names.
	Blocks int
	// StaleHints is the number of refs whose block is freed or reused.  the
	// item can be in another block after DefragStep, so only the read checks it.
	StaleHints int
	// ExcessBlocks and ExcessItems count blocks whose LiveItems is above the
	// number of refs that name them.  the extra count keeps a block alive after
	// its last item is read, but loses no item.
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

// checkColdCopies checks the cold store under the tracker of tbl.  every item
// that the tracker calls cold must be readable from the store at its current
// mutLSN, and no block may have a LiveItems count below the number of tracker
// refs that name it.  a lower count frees the block while one of those items
// is unread, and the tracker then names an item that is gone.  call it between
// operations, when no refill or WAL apply runs.
func checkColdCopies(ctx context.Context, tbl *Table) (coldCopyStats, error) {
	var stats coldCopyStats
	if tbl == nil || tbl.cold == nil {
		return stats, nil
	}
	tbl.coldGateMu.Lock()
	defer tbl.coldGateMu.Unlock()

	refs := coldCopyTrackerRefs(tbl)
	stats.ColdRefs = len(refs)
	byBlock := map[coldCopyBlockKey][]JobRef{}
	for _, r := range refs {
		if r.StateFlags&jobFlagHasColdLoc != 0 {
			stats.Located++
			k := coldCopyBlockKey{
				id:    r.ColdBlockID,
				epoch: r.ColdBlockEpoch,
			}
			byBlock[k] = append(byBlock[k], r)
		}
	}

	switch cold := tbl.cold.(type) {
	case *fakeColdQueueStore:
		if err := checkFakeColdCopies(cold, tbl.vshard, refs, byBlock, &stats); err != nil {
			return stats, err
		}
	case *coldqueue.ODirectFIFOWheelStore:
		if err := checkStoreColdCopies(ctx, cold, tbl.vshard, refs, byBlock, &stats); err != nil {
			return stats, err
		}
	default:
		return stats, fmt.Errorf("checkColdCopies: cold store %T has no block inspection", tbl.cold)
	}
	return stats, nil
}

// coldCopyTrackerRefs returns the tracker refs in the cold tier, sorted by
// item.  it skips canceled items and items that a refill is moving, because
// the store may already have dropped their copies.
func coldCopyTrackerRefs(tbl *Table) []JobRef {
	tbl.trackerMu.Lock()
	defer tbl.trackerMu.Unlock()
	g := tbl.tracker
	g.coldLiveMu.RLock()
	ids := make([]ItemKey, 0, len(g.coldLive))
	for id := range g.coldLive {
		ids = append(ids, id)
	}
	g.coldLiveMu.RUnlock()
	sort.Slice(ids, func(i, j int) bool { return ids[i].Less(ids[j]) })

	refs := make([]JobRef, 0, len(ids))
	for _, id := range ids {
		r, gid, ok := g.GetByItem(id)
		if !ok || r.StateFlags&jobFlagInCold == 0 || r.StateFlags&jobFlagCanceled != 0 {
			continue
		}
		if _, moving := tbl.inTransitCold[id]; moving {
			continue
		}
		if tbl.tombstones.HasAny() {
			ptr, _ := g.LookupPointer(r.PointerHash)
			if tbl.tombstones.IsColdItemCanceled(ptr.Scope.L4, r.PointerHash, gid, id, r.EnqueueLSN) {
				continue
			}
		}
		refs = append(refs, r)
	}
	return refs
}

func coldCopyHint(r JobRef) coldqueue.ColdLocHint {
	if r.StateFlags&jobFlagHasColdLoc == 0 {
		return coldqueue.ColdLocHint{}
	}
	return coldqueue.ColdLocHint{
		BlockID:    r.ColdBlockID,
		BlockEpoch: r.ColdBlockEpoch,
		SlotOrPage: r.ColdSlot,
		BlockType:  r.ColdBlkType,
		Valid:      true,
	}
}

func checkStoreColdCopies(
	ctx context.Context,
	cold *coldqueue.ODirectFIFOWheelStore,
	vshard coldqueue.VShardID,
	refs []JobRef,
	byBlock map[coldCopyBlockKey][]JobRef,
	stats *coldCopyStats,
) error {
	for _, r := range refs {
		got, found, err := cold.ReadItemAt(ctx, vshard, r.PointerHash, r.ItemIDHash, r.EnqueueLSN, r.mutLSN(), r.AtMS, coldCopyHint(r))
		if err != nil {
			return fmt.Errorf("cold copy check: ReadItemAt item %x: %w", r.ItemIDHash, err)
		}
		if !found || coldItemMutLSN(&got) != r.mutLSN() {
			return fmt.Errorf("cold copy check: tracker names cold item %x (enqLSN=%d mutLSN=%d block=%d/%d type=%#x) but the store has no copy at that mutLSN (found=%v copyMutLSN=%d)",
				r.ItemIDHash, r.EnqueueLSN, r.mutLSN(), r.ColdBlockID, r.ColdBlockEpoch, r.ColdBlkType, found, coldItemMutLSN(&got))
		}
	}
	return checkColdCopyBlocks(byBlock, stats, func(k coldCopyBlockKey) (int32, bool) {
		return cold.BlockLiveItems(k.id, k.epoch)
	})
}

func checkFakeColdCopies(
	cold *fakeColdQueueStore,
	vshard coldqueue.VShardID,
	refs []JobRef,
	byBlock map[coldCopyBlockKey][]JobRef,
	stats *coldCopyStats,
) error {
	cold.mu.Lock()
	defer cold.mu.Unlock()
	type copyKey struct {
		item   ItemKey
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
	for _, r := range refs {
		if !stored[copyKey{
			item:   r.ItemIDHash,
			enqLSN: r.EnqueueLSN,
			mutLSN: r.mutLSN(),
		}] {
			return fmt.Errorf("cold copy check: tracker names cold item %x (enqLSN=%d mutLSN=%d block=%d/%d) but the fake store has no unread copy at that mutLSN in a live block",
				r.ItemIDHash, r.EnqueueLSN, r.mutLSN(), r.ColdBlockID, r.ColdBlockEpoch)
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

// checkColdCopyBlocks compares the LiveItems of each block with the tracker
// refs that name it.
func checkColdCopyBlocks(byBlock map[coldCopyBlockKey][]JobRef, stats *coldCopyStats, liveItems func(coldCopyBlockKey) (int32, bool)) error {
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
			return fmt.Errorf("cold copy check: block %d epoch %d has LiveItems=%d but %d tracker refs name it (first item %x mutLSN=%d)",
				k.id, k.epoch, live, len(named), named[0].ItemIDHash, named[0].mutLSN())
		}
		if int(live) > len(named) {
			stats.ExcessBlocks++
			stats.ExcessItems += int64(int(live) - len(named))
		}
	}
	return nil
}

// coldCopyCheckEvery returns how often an oracle runs checkColdCopies, in
// steps.  QUEUE_COLD_COPY_CHECK_EVERY sets it.  0 turns the check off.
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
// oracle.  QUEUE_ORACLE_LONG=1 runs seeds 1 to 40 for 1000 steps each.
// QUEUE_ORACLE_SEEDS=n runs seeds 1 to n, and QUEUE_ORACLE_STEPS=n sets the
// step count.  without them the oracle runs the seeds and steps it passes in.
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
// test.  those points seal 0x10, 0x11, and 0x12 blocks and flush staging slabs
// early, so a later copy of an item lands in a different block from its older
// copy.  buggify state is global, so a test that calls this must not run in
// parallel with other tests.
func enablePlacementBuggify(t testing.TB, seed int64) {
	t.Helper()
	t.Cleanup(sim.EnableBuggify(uint64(seed)))
}

// enableOraclePlacementBuggify turns the placement points on for one run of a
// randomized real-store oracle when QUEUE_PLACEMENT_BUGGIFY=1.  without them a
// mutated item spills again into the same open block in most runs, and a
// decrement for its stale copy frees no block early.
func enableOraclePlacementBuggify(t testing.TB, seed int64) {
	t.Helper()
	if os.Getenv("QUEUE_PLACEMENT_BUGGIFY") != "1" {
		return
	}
	enablePlacementBuggify(t, seed)
}

func coldCopyRefOf(tbl *Table, id ItemKey) (JobRef, bool) {
	tbl.trackerMu.Lock()
	defer tbl.trackerMu.Unlock()
	r, _, ok := tbl.tracker.GetByItem(id)
	return r, ok
}

// requireNewBlockForX fails t unless X and Y are cold in different blocks.
func requireNewBlockForX(t *testing.T, tbl *Table, x, y ItemKey) {
	t.Helper()
	xr, _ := coldCopyRefOf(tbl, x)
	yr, _ := coldCopyRefOf(tbl, y)
	if xr.StateFlags&jobFlagHasColdLoc == 0 || yr.StateFlags&jobFlagHasColdLoc == 0 ||
		(xr.ColdBlockID == yr.ColdBlockID && xr.ColdBlockEpoch == yr.ColdBlockEpoch) {
		t.Fatalf("X did not spill again to a new block: X flags=%08b blk=%d/%d, Y flags=%08b blk=%d/%d",
			xr.StateFlags, xr.ColdBlockID, xr.ColdBlockEpoch, yr.StateFlags, yr.ColdBlockID, yr.ColdBlockEpoch)
	}
}

// a refill reads two items.  W sits behind the stale copy of X and Y in X's
// old 0x10 block, so a decrement for the stale copy frees the block before W
// is read.  the check must fail at the claim that pops the stale copy.
func TestColdCopyCheck_RealStoreStaleCopyRoute(t *testing.T) {
	h := newCCHarness(t, 2, 8, 4)
	ctx := context.Background()
	check := func(step string) {
		t.Helper()
		if _, err := checkColdCopies(ctx, h.tbl); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}
	ptrA := makeScopedPtr(3, 4, 5, 6, 1, 91)
	ptrB := makeScopedPtr(3, 4, 5, 6, 1, 92)
	base := h.clk.NowMS()
	for i, n := range []string{"H1", "H2", "X", "Y", "W"} {
		h.enqueue(ptrA, false, n, base+int64(i)*10)
		check("enqueue " + n)
	}
	// the third item of ptrB spills and seals the open 0x10 block of ptrA.
	for i, n := range []string{"G1", "G2", "Z"} {
		h.enqueue(ptrB, true, n, base+int64(i)*10)
		check("enqueue " + n)
	}
	h.checkpoint()
	h.clk.Advance(time.Second)
	h.mutate("X", MutateItemByIDReq{
		HasAtMS: true,
		NewAtMS: base + 500,
	})
	check("mutate X")
	h.checkpoint()
	check("second spill")
	requireNewBlockForX(t, h.tbl, h.item("X").hash, h.item("Y").hash)
	for _, ptr := range []PointerKey{ptrA, ptrB} {
		for h.claimAck(ptr) {
			check("claim")
		}
	}
	for _, it := range h.items {
		if !it.done {
			t.Errorf("item %s was never claimed", it.name)
		}
	}
}

// X, Y, and W share one wheel block of the fake store.  a ResetAttempt mutate
// moves X out and X spills to a new block.  the check must fail when the
// wheel promotes the stale copy of X and decrements the old block, while Y
// and W are not yet due.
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
	ids := map[string]ItemKey{}
	for i, n := range []string{"X", "Y", "W"} {
		atMS := base + 10*60_000 + int64(i)*10*60_000
		r, err := tbl.Enqueue(ctx, EnqueueReq{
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
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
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
			resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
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
			if err := tbl.AckLease(ctx, AckLeaseReq{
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

// a decrement below the tracker refs that name a block, and a block freed
// under a cold item, must both fail the check.
func TestColdCopyCheck_ReportsLowBlockCountAndFreedBlock(t *testing.T) {
	h := newCCHarness(t, 2, 5, 4)
	ctx := context.Background()
	ptr := makeScopedPtr(3, 4, 5, 6, 1, 93)
	base := h.clk.NowMS()
	for i, n := range []string{"H1", "H2", "X", "Y", "W"} {
		h.enqueue(ptr, false, n, base+int64(i)*10)
	}
	stats, err := checkColdCopies(ctx, h.tbl)
	if err != nil {
		t.Fatalf("clean state: %v", err)
	}
	if stats.ColdRefs != 3 || stats.Blocks != 1 {
		t.Fatalf("want 3 cold refs in 1 block, got %s", stats)
	}
	k := h.blockOrder[0]
	h.cold.DecrementBlockLiveItems(k.id, k.epoch, 1)
	if _, err := checkColdCopies(ctx, h.tbl); err == nil || !strings.Contains(err.Error(), "LiveItems=2 but 3 tracker refs") {
		t.Fatalf("low LiveItems: want a block count error, got %v", err)
	}
	h.cold.DecrementBlockLiveItems(k.id, k.epoch, 2)
	if _, err := checkColdCopies(ctx, h.tbl); err == nil || !strings.Contains(err.Error(), "no copy at that mutLSN") {
		t.Fatalf("freed block: want a missing copy error, got %v", err)
	}
}
