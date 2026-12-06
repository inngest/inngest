package queue

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// These tests cover a cold item that a mutate moves out of its block and that
// later spills again.  The old copy stays in the block.  PopFIFO and
// AdvanceWheel must skip it without a LiveItems decrement, because the mutate
// already decremented the block.  A second decrement frees the block while
// another item in it is unread, and that item is lost.

func openStaleCopyShard(t *testing.T, kHot int, promoteBytes, stagingBytes int64) (*Shard, *Table, *sim.SimClock, *coldqueue.ODirectFIFOWheelStore) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(4242))
	coldFS := sim.NewSimFS(sim.NewRand(4243))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	cq, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: promoteBytes,
		MaxStagingBytes:       stagingBytes,
	})
	if err != nil {
		_ = w.Close()
		t.Fatalf("coldqueue.Open: %v", err)
	}
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     1,
		VShard:      1,
		WAL:         w,
		Cold:        cq,
		Clock:       clk,
		AutoPersist: true,
		MaxKHot:     kHot,
		MinKHot:     kHot,
	})
	if err != nil {
		_ = cq.Close()
		_ = w.Close()
		t.Fatalf("OpenShard: %v", err)
	}
	t.Cleanup(func() {
		_ = sh.Close()
		_ = cq.Close()
		_ = w.Close()
	})
	return sh, sh.Table(), clk, cq
}

func staleCopyRef(tbl *Table, id ItemKey) (JobRef, bool) {
	tbl.trackerMu.Lock()
	defer tbl.trackerMu.Unlock()
	r, _, ok := tbl.tracker.GetByItem(id)
	return r, ok
}

func staleCopyEnqueue(t *testing.T, tbl *Table, ptr PointerKey, name string, n int, atMS, stepMS int64, payload []byte) []ItemKey {
	t.Helper()
	ctx := context.Background()
	gid := makeGroupIDWithTS(atMS, 1)
	ids := make([]ItemKey, n)
	for i := 0; i < n; i++ {
		r, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("%s-%03d", name, i)),
			GroupID: gid,
			AtMS:    atMS + int64(i)*stepMS,
			Payload: payload,
		})
		if err != nil {
			t.Fatalf("Enqueue %s-%03d: %v", name, i, err)
		}
		ids[i] = r.ItemIDHash
	}
	return ids
}

// staleCopyDrain claims and acks every ready item of ptr and counts each claim
// in got by item ID.
func staleCopyDrain(t *testing.T, tbl *Table, ptr PointerKey, got map[string]int) {
	t.Helper()
	ctx := context.Background()
	idle := 0
	for iter := 0; iter < 2000 && idle <= 5; iter++ {
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: 3,
		})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(resp.Items) == 0 {
			idle++
			continue
		}
		idle = 0
		for _, it := range resp.Items {
			got[string(it.ItemID)]++
			if err := tbl.AckLease(ctx, AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
		}
	}
}

func staleCopyExpect(t *testing.T, got map[string]int, name string, n int, skip map[int]bool) {
	t.Helper()
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("%s-%03d", name, i)
		want := 1
		if skip[i] {
			want = 0
		}
		if got[id] != want {
			t.Errorf("item %s claimed %d times, want %d", id, got[id], want)
		}
	}
}

// A rescheduled item leaves its old copy in a dedicated 0x10 block and spills
// again.  Draining the pointer must still return every item in that block.
func TestColdStaleCopy_DedicatedBlockKeepsBlockmatesAfterRescheduleAndRespill(t *testing.T) {
	ctx := context.Background()
	sh, tbl, clk, _ := openStaleCopyShard(t, 2, 64<<10, 256<<10)
	ptr := makeScopedPtr(3, 4, 5, 6, 1, 9)
	base := clk.NowMS()
	payload := bytes.Repeat([]byte("p"), 4096)
	const n = 60
	ids := make([]ItemKey, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, staleCopyEnqueue(t, tbl, ptr, fmt.Sprintf("item%03d", i), 1, base+int64(i)*10, 0, payload)...)
		if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint: %v", err)
		}
	}
	const victim = 40
	ref, ok := staleCopyRef(tbl, ids[victim])
	if !ok || ref.StateFlags&jobFlagHasColdLoc == 0 || ref.ColdBlkType != coldqueue.BlockTypeFIFODedicated {
		t.Fatalf("victim is not in a dedicated cold block: ok=%v flags=%08b type=%#x", ok, ref.StateFlags, ref.ColdBlkType)
	}

	clk.Advance(2 * time.Second)
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash:   ids[victim],
		HasAtMS:      true,
		NewAtMS:      base + 1900,
		UnleasedOnly: true,
	}); err != nil {
		t.Fatalf("MutateItemByID: %v", err)
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if ref, _ := staleCopyRef(tbl, ids[victim]); ref.StateFlags&jobFlagInCold == 0 {
		t.Fatalf("victim did not spill again: flags=%08b", ref.StateFlags)
	}

	got := map[string]int{}
	staleCopyDrain(t, tbl, ptr, got)
	for i := 0; i < n; i++ {
		staleCopyExpect(t, got, fmt.Sprintf("item%03d", i), 1, nil)
	}
	if st := tbl.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 {
		t.Fatalf("items left after drain: %+v", st)
	}
}

// claimAndRequeueAll claims every item of ptr and requeues it at its own AtMS.
// The next checkpoint then spills all of them in one batch, which gives each
// item a location hint in a shared 0x11 slab.
func claimAndRequeueAll(t *testing.T, tbl *Table, ptr PointerKey, n int) {
	t.Helper()
	ctx := context.Background()
	type lease struct {
		id  ItemKey
		tok uint64
		at  int64
	}
	var ls []lease
	for iter := 0; iter < 20*n && len(ls) < n; iter++ {
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: 8,
		})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		for _, it := range resp.Items {
			ls = append(ls, lease{
				id:  it.ItemIDHash,
				tok: it.LeaseToken,
				at:  it.AtMS,
			})
		}
	}
	if len(ls) != n {
		t.Fatalf("claimed %d of %d items", len(ls), n)
	}
	for _, l := range ls {
		if err := tbl.Requeue(ctx, RequeueReq{
			ItemIDHash: l.id,
			LeaseToken: l.tok,
			NewAtMS:    l.at,
		}); err != nil {
			t.Fatalf("Requeue: %v", err)
		}
	}
}

// Pointer A's rescheduled item leaves its old copy in a 0x11 slab that also
// contains pointer B's items.  After A drains and B deletes all but one of its
// items in the slab, B's last item must still be claimable.
func TestColdStaleCopy_SharedSlabKeepsOtherPointerItems(t *testing.T) {
	ctx := context.Background()
	const n = 24
	sh, tbl, clk, _ := openStaleCopyShard(t, 2, 64<<10, 8<<20)
	ptrA := makeScopedPtr(3, 4, 5, 6, 1, 11)
	ptrB := makeScopedPtr(3, 4, 5, 6, 1, 12)
	base := clk.NowMS()
	payload := bytes.Repeat([]byte("p"), 4096)
	idsA := staleCopyEnqueue(t, tbl, ptrA, "A", n, base, 10, payload)
	idsB := staleCopyEnqueue(t, tbl, ptrB, "B", n, base, 10, payload)
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	clk.Advance(time.Second)
	claimAndRequeueAll(t, tbl, ptrA, n)
	claimAndRequeueAll(t, tbl, ptrB, n)
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}

	victim := -1
	var vref JobRef
	for i, id := range idsA {
		if r, ok := staleCopyRef(tbl, id); ok && r.StateFlags&jobFlagHasColdLoc != 0 && r.ColdBlkType == coldqueue.BlockTypeFIFOSharedSlab {
			victim, vref = i, r
			break
		}
	}
	if victim < 0 {
		t.Fatalf("no pointer A item has a shared slab location hint")
	}

	clk.Advance(time.Second)
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash:   idsA[victim],
		HasAtMS:      true,
		NewAtMS:      base + 1900,
		UnleasedOnly: true,
	}); err != nil {
		t.Fatalf("MutateItemByID: %v", err)
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	gotA := map[string]int{}
	staleCopyDrain(t, tbl, ptrA, gotA)

	var inSlab []int
	for i, id := range idsB {
		if r, ok := staleCopyRef(tbl, id); ok && r.StateFlags&jobFlagHasColdLoc != 0 && r.ColdBlockID == vref.ColdBlockID && r.ColdBlockEpoch == vref.ColdBlockEpoch {
			inSlab = append(inSlab, i)
		}
	}
	if len(inSlab) < 2 {
		t.Fatalf("pointer B has %d items in the victim slab, want at least 2", len(inSlab))
	}
	deleted := map[int]bool{}
	for _, i := range inSlab[:len(inSlab)-1] {
		if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
			ItemIDHash:   idsB[i],
			Delete:       true,
			UnleasedOnly: true,
		}); err != nil {
			t.Fatalf("delete B-%03d: %v", i, err)
		}
		deleted[i] = true
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	gotB := map[string]int{}
	staleCopyDrain(t, tbl, ptrB, gotB)
	staleCopyExpect(t, gotA, "A", n, nil)
	staleCopyExpect(t, gotB, "B", n, deleted)
}

// promoteAndDrain runs PromoteDue at the current clock and drains ptr.
func promoteAndDrain(t *testing.T, tbl *Table, clk *sim.SimClock, ptr PointerKey, got map[string]int) {
	t.Helper()
	for round := 0; round < 5; round++ {
		if _, err := tbl.PromoteDue(context.Background(), clk.NowMS()); err != nil {
			t.Fatalf("PromoteDue: %v", err)
		}
		staleCopyDrain(t, tbl, ptr, got)
	}
}

// X and Y share one wheel block.  A ResetAttempt mutate moves X out of the
// block and X spills again.  Promoting X's old copy must not free the block
// before Y is due.
func TestColdStaleCopy_WheelResetAttemptKeepsBlockmate(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, cold, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
	})
	ptr := makeScopedPtr(1, 2, 3, 4, 1, 100)
	base := clk.NowMS()
	payload := []byte("payload")
	x := staleCopyEnqueue(t, tbl, ptr, "X", 1, base+10*60_000, 0, payload)[0]
	y := staleCopyEnqueue(t, tbl, ptr, "Y", 1, base+20*60_000, 0, payload)[0]
	if _, _, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}
	xr, _ := staleCopyRef(tbl, x)
	yr, _ := staleCopyRef(tbl, y)
	if xr.StateFlags&jobFlagHasColdLoc == 0 || yr.StateFlags&jobFlagHasColdLoc == 0 || xr.ColdBlockID != yr.ColdBlockID {
		t.Fatalf("X and Y are not in one wheel block: X flags=%08b blk=%d, Y flags=%08b blk=%d",
			xr.StateFlags, xr.ColdBlockID, yr.StateFlags, yr.ColdBlockID)
	}

	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash:   x,
		ResetAttempt: true,
		UnleasedOnly: true,
	}); err != nil {
		t.Fatalf("MutateItemByID: %v", err)
	}
	if _, _, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}
	if xr, _ = staleCopyRef(tbl, x); xr.StateFlags&jobFlagInCold == 0 || xr.ColdBlockID == yr.ColdBlockID {
		t.Fatalf("X did not spill to a new block: flags=%08b blk=%d", xr.StateFlags, xr.ColdBlockID)
	}

	got := map[string]int{}
	clk.Advance(10*time.Minute + time.Second)
	promoteAndDrain(t, tbl, clk, ptr, got)
	if got["X-000"] != 1 {
		t.Fatalf("X claimed %d times, want 1", got["X-000"])
	}
	clk.Advance(10 * time.Minute)
	promoteAndDrain(t, tbl, clk, ptr, got)
	staleCopyExpect(t, got, "X", 1, nil)
	staleCopyExpect(t, got, "Y", 1, nil)
	if cold.blocksFreedTotal == 0 {
		t.Fatalf("no cold block was freed after the drain")
	}
}

// P's rescheduled item leaves its old copy in a 0x11 slab whose other slot is
// Q's later wheel bucket.  After P is promoted and Q deletes all but one of
// its items in the slab, Q's last item must still be promoted.
func TestColdStaleCopy_WheelSlabKeepsLaterBucketItems(t *testing.T) {
	ctx := context.Background()
	const n = 20
	sh, tbl, clk, _ := openStaleCopyShard(t, 2, 64<<10, 256<<10)
	p := makeScopedPtr(3, 4, 5, 6, 1, 31)
	q := makeScopedPtr(3, 4, 5, 6, 1, 32)
	base := clk.NowMS()
	payload := bytes.Repeat([]byte("p"), 4096)
	idsP := staleCopyEnqueue(t, tbl, p, "P", n, base+10*60_000, 10, payload)
	idsQ := staleCopyEnqueue(t, tbl, q, "Q", n, base+20*60_000, 10, payload)
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	const victim = 5
	vref, _ := staleCopyRef(tbl, idsP[victim])
	if vref.StateFlags&jobFlagHasColdLoc == 0 || vref.ColdBlkType != coldqueue.BlockTypeFIFOSharedSlab {
		t.Fatalf("victim is not in a shared slab: flags=%08b type=%#x", vref.StateFlags, vref.ColdBlkType)
	}
	var inSlab []int
	for i, id := range idsQ {
		if r, ok := staleCopyRef(tbl, id); ok && r.StateFlags&jobFlagHasColdLoc != 0 && r.ColdBlockID == vref.ColdBlockID && r.ColdBlockEpoch == vref.ColdBlockEpoch {
			inSlab = append(inSlab, i)
		}
	}
	if len(inSlab) < 2 {
		t.Fatalf("Q has %d items in the victim slab, want at least 2", len(inSlab))
	}

	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash:   idsP[victim],
		ResetAttempt: true,
		UnleasedOnly: true,
	}); err != nil {
		t.Fatalf("MutateItemByID: %v", err)
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	gotP := map[string]int{}
	clk.Advance(10*time.Minute + 5*time.Second)
	promoteAndDrain(t, tbl, clk, p, gotP)

	for _, i := range inSlab[:len(inSlab)-1] {
		if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
			ItemIDHash:   idsQ[i],
			Delete:       true,
			UnleasedOnly: true,
		}); err != nil {
			t.Fatalf("delete Q-%03d: %v", i, err)
		}
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	gotQ := map[string]int{}
	clk.Advance(10*time.Minute + 5*time.Second)
	promoteAndDrain(t, tbl, clk, q, gotQ)
	staleCopyExpect(t, gotP, "P", n, nil)
	last := fmt.Sprintf("Q-%03d", inSlab[len(inSlab)-1])
	if gotQ[last] != 1 {
		t.Fatalf("%s claimed %d times, want 1", last, gotQ[last])
	}
}

// The leader mutates X while X is hot.  After a crash, the restore from the
// checkpoint puts X back in its cold block, so replay applies the mutate as a
// cold mutate and decrements the block.  X then spills again.  Draining the
// pointer must still return every item in the old block.
func TestColdStaleCopy_CrashReplayOfHotMutateKeepsBlockmates(t *testing.T) {
	ctx := context.Background()
	env := openRealEnv(t, 7301, nil, func(o *ShardOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
	})
	tbl := env.sh.Table()
	ptr := makeScopedPtr(3, 4, 5, 6, 1, 41)
	base := env.clk.NowMS()
	payload := bytes.Repeat([]byte("p"), 4096)
	const n = 60
	ids := make([]ItemKey, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, staleCopyEnqueue(t, tbl, ptr, fmt.Sprintf("item%03d", i), 1, base+int64(i)*10, 0, payload)...)
		if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint: %v", err)
		}
	}
	coldAtCheckpoint := map[ItemKey]bool{}
	for _, id := range ids {
		if r, ok := staleCopyRef(tbl, id); ok && r.StateFlags&jobFlagInCold != 0 && r.StateFlags&jobFlagHasColdLoc != 0 {
			coldAtCheckpoint[id] = true
		}
	}

	// Claim and ack items one at a time until a claim refills a hinted item
	// from its cold block into the head window.
	env.clk.Advance(2 * time.Second)
	got := map[string]int{}
	victim := -1
	for iter := 0; iter < n && victim < 0; iter++ {
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: 1,
		})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		for _, it := range resp.Items {
			got[string(it.ItemID)]++
			if err := tbl.AckLease(ctx, AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
		}
		for i, id := range ids {
			if !coldAtCheckpoint[id] {
				continue
			}
			if r, ok := staleCopyRef(tbl, id); ok && r.StateFlags&jobFlagInHot != 0 {
				victim = i
				break
			}
		}
	}
	if victim < 0 {
		t.Fatalf("no hinted cold item moved to hot")
	}
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash:   ids[victim],
		HasAtMS:      true,
		NewAtMS:      base + 1900,
		UnleasedOnly: true,
	}); err != nil {
		t.Fatalf("MutateItemByID: %v", err)
	}

	env.crashAndReopen(ctx)
	tbl = env.sh.Table()
	if r, ok := staleCopyRef(tbl, ids[victim]); !ok || r.StateFlags&jobFlagInCold != 0 {
		t.Fatalf("victim is still cold after replay: ok=%v flags=%08b", ok, r.StateFlags)
	}
	// Fill the head window with items due before the victim so the next
	// checkpoint spills the victim again.
	const extra = 3
	staleCopyEnqueue(t, tbl, ptr, "extra", extra, base+1000, 10, payload)
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if r, _ := staleCopyRef(tbl, ids[victim]); r.StateFlags&jobFlagInCold == 0 {
		t.Fatalf("victim did not spill again: flags=%08b", r.StateFlags)
	}

	staleCopyDrain(t, tbl, ptr, got)
	for i := 0; i < n; i++ {
		staleCopyExpect(t, got, fmt.Sprintf("item%03d", i), 1, nil)
	}
	staleCopyExpect(t, got, "extra", extra, nil)
	if st := tbl.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 {
		t.Fatalf("items left after drain: %+v", st)
	}
}

// A FIFO item and a far-future wheel item share one 0x11 shared block. When
// PromoteDue cascades the wheel item to L0 (still future, not yet due), its
// tracker location hint must move off the shared block so (a) LiveItems never
// drops below tracker refs naming the block and (b) canceling the cascaded
// wheel item later does not double-decrement and free the shared block out from
// under the unread FIFO item.
func TestColdStaleCopy_WheelCascadeUpdatesLocHintAndKeepsSharedBlockmate(t *testing.T) {
	ctx := context.Background()
	sh, tbl, clk, _ := openStaleCopyShard(t, 2, 64<<10, 256<<10)
	ptrFIFO := makeScopedPtr(3, 4, 5, 6, 1, 77)
	ptrWheel := makeScopedPtr(3, 4, 5, 6, 1, 78)
	base := clk.NowMS()
	payload := bytes.Repeat([]byte("w"), 512)

	// Enqueue 3 immediate items on ptrFIFO (2 stay hot, 1 spills to cold FIFO
	// staging) and 1 far-future item on ptrWheel (lands in L1 wheel staging).
	fifoIDs := staleCopyEnqueue(t, tbl, ptrFIFO, "F", 3, base, 10, payload)
	// Put W 75s in the future so it spills into an L1 (60s) bucket and stays
	// >5s in the future when that L1 bucket cascades into L0.
	wheelID := staleCopyEnqueue(t, tbl, ptrWheel, "W", 1, base+75_000, 0, payload)[0]

	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}

	fRef, ok := staleCopyRef(tbl, fifoIDs[2])
	if !ok || fRef.StateFlags&jobFlagHasColdLoc == 0 || fRef.ColdBlkType != coldqueue.BlockTypeFIFOSharedSlab {
		t.Fatalf("cold FIFO item missing 0x11 hint: ok=%v flags=%08b type=%#x", ok, fRef.StateFlags, fRef.ColdBlkType)
	}
	wRef, ok := staleCopyRef(tbl, wheelID)
	if !ok || wRef.StateFlags&jobFlagHasColdLoc == 0 || wRef.ColdBlkType != coldqueue.BlockTypeFIFOSharedSlab {
		t.Fatalf("cold wheel item missing 0x11 hint: ok=%v flags=%08b type=%#x", ok, wRef.StateFlags, wRef.ColdBlkType)
	}
	if fRef.ColdBlockID != wRef.ColdBlockID || fRef.ColdBlockEpoch != wRef.ColdBlockEpoch {
		t.Fatalf("FIFO (%d/%d) and wheel (%d/%d) did not share a 0x11 block",
			fRef.ColdBlockID, fRef.ColdBlockEpoch, wRef.ColdBlockID, wRef.ColdBlockEpoch)
	}
	sharedBlkID, sharedBlkEpoch := fRef.ColdBlockID, fRef.ColdBlockEpoch

	// Advance into the L1 bucket containing W while keeping W > 5s in the future
	// so AdvanceWheel cascades W from the shared 0x11 block into L0 without
	// promoting W to hot.
	clk.Advance(60 * time.Second)
	if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("PromoteDue: %v", err)
	}
	if _, err := checkColdCopies(ctx, tbl); err != nil {
		t.Fatalf("post-cascade checkColdCopies: %v", err)
	}
	wAfter, ok := staleCopyRef(tbl, wheelID)
	if !ok || wAfter.StateFlags&jobFlagInCold == 0 {
		t.Fatalf("W is no longer cold after cascade: ok=%v flags=%08b", ok, wAfter.StateFlags)
	}
	if wAfter.StateFlags&jobFlagHasColdLoc != 0 && wAfter.ColdBlockID == sharedBlkID && wAfter.ColdBlockEpoch == sharedBlkEpoch {
		t.Fatalf("W still names old shared block %d/%d after wheel cascade", sharedBlkID, sharedBlkEpoch)
	}

	// Cancel W after cascade: must not double-decrement or free sharedBlkID.
	if err := tbl.CancelItem(ctx, CancelItemReq{
		Pointer:    ptrWheel,
		ItemIDHash: wheelID,
		GroupID:    makeGroupIDWithTS(base+75_000, 1),
	}); err != nil {
		t.Fatalf("CancelItem W: %v", err)
	}
	if _, err := checkColdCopies(ctx, tbl); err != nil {
		t.Fatalf("post-cancel checkColdCopies: %v", err)
	}

	got := map[string]int{}
	staleCopyDrain(t, tbl, ptrFIFO, got)
	staleCopyExpect(t, got, "F", 3, nil)
	if st := tbl.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 {
		t.Fatalf("items left after drain: %+v", st)
	}
}
