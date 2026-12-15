package engine

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// These tests cover a cold item that a mutate moves out of its block and that
// later spills again. The old copy stays in the block as a superseded copy.
// PopFIFO and AdvanceWheel must skip it cleanly and manage BlockMeta.LiveItems
// without ever freeing the block while another live item in it is unread.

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

func staleCopyRef(tbl *Table, id queue.ItemKey) (JobRef, bool) {
	tbl.trackerMu.Lock()
	defer tbl.trackerMu.Unlock()
	r, _, ok := tbl.tracker.GetByItem(id)
	return r, ok
}

func staleCopyEnqueue(t *testing.T, tbl *Table, ptr queue.PointerKey, name string, n int, atMS, stepMS int64, payload []byte) []queue.ItemKey {
	t.Helper()
	ctx := context.Background()
	gid := makeGroupIDWithTS(atMS, 1)
	ids := make([]queue.ItemKey, n)
	for i := 0; i < n; i++ {
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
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
func staleCopyDrain(t *testing.T, tbl *Table, ptr queue.PointerKey, got map[string]int) {
	t.Helper()
	ctx := context.Background()
	idle := 0
	for iter := 0; iter < 2000 && idle <= 5; iter++ {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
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
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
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
	ids := make([]queue.ItemKey, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, staleCopyEnqueue(t, tbl, ptr, fmt.Sprintf("item%03d", i), 1, base+int64(i)*10, 0, payload)...)
		if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint: %v", err)
		}
	}
	const victim = 40
	ent, ok := coldCopyEntryOf(tbl, ids[victim])
	if !ok || !ent.ColdLoc.Valid || ent.ColdLoc.BlockType != coldqueue.BlockTypeFIFODedicated {
		t.Fatalf("victim is not in a dedicated cold block: ok=%v loc=%+v", ok, ent.ColdLoc)
	}

	clk.Advance(2 * time.Second)
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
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
	if _, ok := coldCopyEntryOf(tbl, ids[victim]); !ok {
		t.Fatalf("victim did not spill again into cold")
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
func claimAndRequeueAll(t *testing.T, tbl *Table, ptr queue.PointerKey, n int) {
	t.Helper()
	ctx := context.Background()
	type lease struct {
		id  queue.ItemKey
		tok uint64
		at  int64
	}
	var ls []lease
	for iter := 0; iter < 20*n && len(ls) < n; iter++ {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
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
		if err := tbl.Requeue(ctx, queue.RequeueReq{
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
	var vent ColdIndexEntry
	for i, id := range idsA {
		if e, ok := coldCopyEntryOf(tbl, id); ok && e.ColdLoc.Valid && e.ColdLoc.BlockType == coldqueue.BlockTypeFIFOSharedSlab {
			victim, vent = i, e
			break
		}
	}
	if victim < 0 {
		t.Fatalf("no pointer A item has a shared slab location hint")
	}

	clk.Advance(time.Second)
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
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
		if e, ok := coldCopyEntryOf(tbl, id); ok && e.ColdLoc.Valid && e.ColdLoc.BlockID == vent.ColdLoc.BlockID && e.ColdLoc.BlockEpoch == vent.ColdLoc.BlockEpoch {
			inSlab = append(inSlab, i)
		}
	}
	if len(inSlab) < 2 {
		t.Fatalf("pointer B has %d items in the victim slab, want at least 2", len(inSlab))
	}
	deleted := map[int]bool{}
	for _, i := range inSlab[:len(inSlab)-1] {
		if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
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
func promoteAndDrain(t *testing.T, tbl *Table, clk *sim.SimClock, ptr queue.PointerKey, got map[string]int) {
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
	xe, xok := coldCopyEntryOf(tbl, x)
	ye, yok := coldCopyEntryOf(tbl, y)
	if !xok || !yok || !xe.ColdLoc.Valid || !ye.ColdLoc.Valid || xe.ColdLoc.BlockID != ye.ColdLoc.BlockID {
		t.Fatalf("X and Y are not in one wheel block: X ok=%v loc=%+v, Y ok=%v loc=%+v",
			xok, xe.ColdLoc, yok, ye.ColdLoc)
	}

	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   x,
		ResetAttempt: true,
		UnleasedOnly: true,
	}); err != nil {
		t.Fatalf("MutateItemByID: %v", err)
	}
	if _, _, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}
	if xe, xok = coldCopyEntryOf(tbl, x); !xok || !xe.ColdLoc.Valid || xe.ColdLoc.BlockID == ye.ColdLoc.BlockID {
		t.Fatalf("X did not spill to a new block: ok=%v loc=%+v", xok, xe.ColdLoc)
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
	vent, vok := coldCopyEntryOf(tbl, idsP[victim])
	if !vok || !vent.ColdLoc.Valid || vent.ColdLoc.BlockType != coldqueue.BlockTypeFIFOSharedSlab {
		t.Fatalf("victim is not in a shared slab: ok=%v loc=%+v", vok, vent.ColdLoc)
	}
	var inSlab []int
	for i, id := range idsQ {
		if e, ok := coldCopyEntryOf(tbl, id); ok && e.ColdLoc.Valid && e.ColdLoc.BlockID == vent.ColdLoc.BlockID && e.ColdLoc.BlockEpoch == vent.ColdLoc.BlockEpoch {
			inSlab = append(inSlab, i)
		}
	}
	if len(inSlab) < 2 {
		t.Fatalf("Q has %d items in the victim slab, want at least 2", len(inSlab))
	}

	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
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
		if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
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

// The leader mutates X while X is hot. After a crash, the restore from the
// checkpoint puts X back in its cold block (backed by a durable PebbleColdIndex),
// so replay applies the mutate as a cold mutate and supersedes the old copy. X
// then spills again. Draining the pointer must still return every item in the
// old block.
func TestColdStaleCopy_CrashReplayOfHotMutateKeepsBlockmates(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(7301*19 + 3))
	coldFS := sim.NewSimFS(sim.NewRand(7301*37 + 5))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	coldIdxFS := vfs.NewMem()
	coldIdxCache := pebble.NewCache(2 << 20)
	defer coldIdxCache.Unref()

	var (
		w       *wal.WAL
		cq      *coldqueue.ODirectFIFOWheelStore
		coldIdx *PebbleColdIndex
		sh      *Shard
	)
	openStack := func() {
		t.Helper()
		var err error
		w, err = wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		cq, err = coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
		})
		if err != nil {
			_ = w.Close()
			t.Fatalf("coldqueue.Open: %v", err)
		}
		coldIdx, err = OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/coldidx",
			FS:            coldIdxFS,
			Cache:         coldIdxCache,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			_ = cq.Close()
			_ = w.Close()
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		sh, err = OpenShard(ctx, ShardOptions{
			ShardID:                 11,
			VShard:                  11,
			WAL:                     w,
			Cold:                    cq,
			ColdIndex:               coldIdx,
			Clock:                   clk,
			MaxKHot:                 2,
			MinKHot:                 2,
			L0SlotMaxBytes:          1024,
			DefaultProvisionalTTLMS: 1000,
			DefaultLeaseTTLMS:       5000,
			PoisonOnFree:            true,
			AutoPersist:             true,
		})
		if err != nil {
			_ = coldIdx.Close()
			_ = cq.Close()
			_ = w.Close()
			t.Fatalf("OpenShard: %v", err)
		}
	}
	openStack()
	defer func() {
		if sh != nil {
			_ = sh.Close()
		}
		if coldIdx != nil {
			_ = coldIdx.Close()
		}
		if cq != nil {
			_ = cq.Close()
		}
		if w != nil {
			_ = w.Close()
		}
	}()

	tbl := sh.Table()
	ptr := makeScopedPtr(3, 4, 5, 6, 1, 41)
	base := clk.NowMS()
	payload := bytes.Repeat([]byte("p"), 4096)
	const n = 60
	ids := make([]queue.ItemKey, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, staleCopyEnqueue(t, tbl, ptr, fmt.Sprintf("item%03d", i), 1, base+int64(i)*10, 0, payload)...)
		if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint: %v", err)
		}
	}
	coldAtCheckpoint := map[queue.ItemKey]bool{}
	for _, id := range ids {
		if e, ok := coldCopyEntryOf(tbl, id); ok && e.ColdLoc.Valid {
			coldAtCheckpoint[id] = true
		}
	}
	if len(coldAtCheckpoint) == 0 {
		t.Fatalf("expected hinted cold items at checkpoint")
	}

	// Claim and ack items one at a time until a claim refills a hinted item
	// from its cold block into the head window.
	clk.Advance(2 * time.Second)
	got := map[string]int{}
	victim := -1
	for iter := 0; iter < n && victim < 0; iter++ {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: 1,
		})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		for _, it := range resp.Items {
			got[string(it.ItemID)]++
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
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
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   ids[victim],
		HasAtMS:      true,
		NewAtMS:      base + 1900,
		UnleasedOnly: true,
	}); err != nil {
		t.Fatalf("MutateItemByID: %v", err)
	}

	// Simulate abrupt power loss on WAL and coldqueue, close Pebble handle to
	// release LOCK on memFS, and reopen from durable state.
	walFS.Crash(sim.PowerLossDropAll)
	coldFS.Crash(sim.PowerLossDropAll)
	_ = tbl.Close()
	_ = coldIdx.Close()
	sh, tbl, cq, w, coldIdx = nil, nil, nil, nil, nil

	openStack()
	tbl = sh.Table()
	if r, ok := staleCopyRef(tbl, ids[victim]); !ok || r.StateFlags&jobFlagInHot == 0 {
		t.Fatalf("victim is not hot after replay: ok=%v flags=%08b", ok, r.StateFlags)
	}
	if _, inCold := coldCopyEntryOf(tbl, ids[victim]); inCold {
		t.Fatalf("victim is still reported cold after replay")
	}
	// Fill the head window with items due before the victim so the next
	// checkpoint spills the victim again.
	const extra = 3
	staleCopyEnqueue(t, tbl, ptr, "extra", extra, base+1000, 10, payload)
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if _, ok := coldCopyEntryOf(tbl, ids[victim]); !ok {
		t.Fatalf("victim did not spill again into cold")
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

// Two far-future wheel items share one 0x11 shared wheel block (separate from
// the 0x11 shared FIFO block containing a cold FIFO item).  When PromoteDue
// cascades the earlier wheel item to L0 (still future, not yet due), the
// shared wheel block must retain its far-future blockmate slot, and canceling
// the cascaded wheel item later must not free the shared wheel block out from
// under its unread blockmate (nor disturb the separate FIFO block). Once the
// FIFO item drains, the canceled cascaded wheel item is swept, and the second
// wheel item drains on schedule, all counts and blocks converge to 0.
func TestColdStaleCopy_WheelCascadeUpdatesLocHintAndKeepsSharedBlockmate(t *testing.T) {
	ctx := context.Background()
	sh, tbl, clk, cq := openStaleCopyShard(t, 2, 64<<10, 256<<10)
	ptrFIFO := makeScopedPtr(3, 4, 5, 6, 1, 77)
	ptrWheel := makeScopedPtr(3, 4, 5, 6, 1, 78)
	ptrWheel2 := makeScopedPtr(3, 4, 5, 6, 1, 79)
	base := clk.NowMS()
	payload := bytes.Repeat([]byte("w"), 512)

	// Enqueue 3 immediate items on ptrFIFO (2 stay hot, 1 spills to cold FIFO
	// shared 0x11 pool) and 2 far-future items in distinct L1 buckets on
	// ptrWheel / ptrWheel2 (sharing one 0x11 wheel block).
	fifoIDs := staleCopyEnqueue(t, tbl, ptrFIFO, "F", 3, base, 10, payload)
	// Put W 75s in the future so it spills into an L1 (60s) bucket and stays
	// >5s in the future when that L1 bucket cascades into L0.
	wheelID := staleCopyEnqueue(t, tbl, ptrWheel, "W", 1, base+75_000, 0, payload)[0]
	// Put W2 195s in the future (a later L1 bucket) so W2 shares the 0x11
	// wheel block with W and remains untouched when W cascades and is canceled.
	wheelID2 := staleCopyEnqueue(t, tbl, ptrWheel2, "W2", 1, base+195_000, 0, payload)[0]

	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}

	if _, ok := coldCopyEntryOf(tbl, fifoIDs[2]); !ok {
		t.Fatalf("cold FIFO item missing from ColdIndex")
	}
	if _, ok := coldCopyEntryOf(tbl, wheelID); !ok {
		t.Fatalf("cold wheel item W missing from ColdIndex")
	}
	if _, ok := coldCopyEntryOf(tbl, wheelID2); !ok {
		t.Fatalf("cold wheel item W2 missing from ColdIndex")
	}
	if cs := cq.Stats(); cs.SharedSlabBlocks != 2 || cs.LiveSlots != 3 || cs.LiveItems != 3 {
		t.Fatalf("expected 2 shared 0x11 blocks (1 FIFO slot + 2 wheel slots) with 3 live items, got %+v", cs)
	}

	// Advance into the L1 bucket containing W while keeping W > 5s in the future
	// so AdvanceWheel cascades W from the shared 0x11 wheel block into L0
	// without promoting W to hot, keeping W2's slot live in the shared wheel block.
	clk.Advance(60 * time.Second)
	if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("PromoteDue: %v", err)
	}
	if _, err := checkColdCopies(ctx, tbl); err != nil {
		t.Fatalf("post-cascade checkColdCopies: %v", err)
	}
	if _, ok := coldCopyEntryOf(tbl, wheelID); !ok {
		t.Fatalf("W is no longer cold after cascade")
	}
	if gi, err := tbl.GetItem(ctx, wheelID); err != nil || gi.Location != queue.ItemLocCold {
		t.Fatalf("GetItem(W) after cascade: err=%v loc=%v, want cold", err, gi.Location)
	}
	if gi, err := tbl.GetItem(ctx, wheelID2); err != nil || gi.Location != queue.ItemLocCold {
		t.Fatalf("GetItem(W2) after cascade: err=%v loc=%v, want cold", err, gi.Location)
	}
	if cs := cq.Stats(); cs.SharedSlabBlocks != 2 || cs.LiveSlots != 2 {
		t.Fatalf("expected FIFO 0x11 block (1 slot) and shared wheel 0x11 block (1 W2 slot) to stay live after cascade, got %+v", cs)
	}

	// Cancel W after cascade: must not free the shared 0x11 wheel block out from
	// under W2 or disturb the FIFO block.
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    ptrWheel,
		ItemIDHash: wheelID,
		GroupID:    makeGroupIDWithTS(base+75_000, 1),
	}); err != nil {
		t.Fatalf("CancelItem W: %v", err)
	}
	if _, err := checkColdCopies(ctx, tbl); err != nil {
		t.Fatalf("post-cancel checkColdCopies: %v", err)
	}
	if cs := cq.Stats(); cs.SharedSlabBlocks != 2 || cs.LiveSlots != 2 {
		t.Fatalf("shared 0x11 blocks were disturbed by CancelItem(W): %+v", cs)
	}
	if gi, err := tbl.GetItem(ctx, wheelID2); err != nil || gi.Location != queue.ItemLocCold {
		t.Fatalf("GetItem(W2) after CancelItem(W): err=%v loc=%v, want cold", err, gi.Location)
	}

	got := map[string]int{}
	staleCopyDrain(t, tbl, ptrFIFO, got)
	staleCopyExpect(t, got, "F", 3, nil)

	// Advance past W's due time and sweep the canceled cascaded wheel item; W2
	// must remain intact in its shared 0x11 wheel block.
	clk.Advance(20 * time.Second)
	if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("post-drain PromoteDue: %v", err)
	}
	if _, err := sh.MaintainCold(ctx, clk.NowMS(), 0); err != nil {
		t.Fatalf("post-drain MaintainCold: %v", err)
	}
	if gi, err := tbl.GetItem(ctx, wheelID2); err != nil || gi.Location != queue.ItemLocCold {
		t.Fatalf("GetItem(W2) after sweeping W: err=%v loc=%v, want cold", err, gi.Location)
	}

	// Advance past W2's due time, promote + drain W2, and verify full quiescence.
	clk.Advance(120 * time.Second)
	if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("W2 PromoteDue: %v", err)
	}
	staleCopyDrain(t, tbl, ptrWheel2, got)
	staleCopyExpect(t, got, "W2", 1, nil)
	if _, err := sh.MaintainCold(ctx, clk.NowMS(), 0); err != nil {
		t.Fatalf("final MaintainCold: %v", err)
	}
	if st := tbl.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 {
		t.Fatalf("items left after drain: %+v", st)
	}
	if cs := cq.Stats(); cs.LiveItems != 0 || cs.SharedSlabBlocks != 0 || cs.AllocatedStagingSlabs != 0 {
		t.Fatalf("cold store not quiescent after drain: %+v", cs)
	}
}
