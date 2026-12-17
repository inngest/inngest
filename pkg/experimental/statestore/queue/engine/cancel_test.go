package engine

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// ============================================================================
// Cancel after DefragStep + BlockID reuse with bumped BlockEpoch MUST
// NOT decrement or free the recycled block containing another pointer's job!
// ============================================================================

func TestCancelAfterDefragAndBlockReusePreservesOtherPointerJob(t *testing.T) {
	ctx := context.Background()
	env := openRealEnv(t, 1002, func(o *coldqueue.Options) {
		// Low promote threshold so heavy pointers get dedicated 0x10 blocks
		// immediately (returning valid BlockID + BlockEpoch ColdLocHints).
		o.PromoteThresholdBytes = 8 << 10
		o.MaxStagingBytes = 64 << 10
	}, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	now := env.clk.NowMS()
	p1 := makePtr(2, 0, 2001)
	gid1 := makeGroupIDWithTS(now, 10)

	// 1. Enqueue 14 items on p1 (4 KiB each): first 2 trigger promotion to a
	//    dedicated 0x10 block, remaining 11 land directly in that dedicated 0x10
	//    block with valid (BlockID, BlockEpoch) hints!
	p1Payload := bytes.Repeat([]byte("A"), 4096)
	for i := 0; i < 14; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: p1,
			ItemID:  []byte(fmt.Sprintf("p1-item-%02d", i)),
			GroupID: gid1,
			AtMS:    now + int64(i*10),
			Payload: p1Payload,
		}); err != nil {
			t.Fatalf("Enqueue p1-%02d: %v", i, err)
		}
	}
	ckpt1, err := env.sh.FlushAndCheckpoint(ctx)
	if err != nil {
		t.Fatalf("FlushAndCheckpoint 1: %v", err)
	}
	// Pin + unpin seals active blocks so oldBlockID transitions to BlockStateSealed.
	_, _, _, unpin, err := env.sh.PinSnapshotWithHandle(ckpt1)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle(seal): %v", err)
	}
	unpin()

	// Find the dedicated 0x10 block containing p1's spilled items (with valid BlockID & BlockEpoch).
	byGrp, err := tbl.ItemsByGroup(ctx, gid1)
	if err != nil {
		t.Fatalf("ItemsByGroup(gid1): %v", err)
	}
	byBlock := make(map[uint32][]queue.GroupJobSummary)
	for _, s := range byGrp.Items {
		if s.ColdLoc.Valid && s.ColdLoc.BlockType == coldqueue.BlockTypeFIFODedicated {
			byBlock[s.ColdLoc.BlockID] = append(byBlock[s.ColdLoc.BlockID], s)
		}
	}
	var oldBlockID uint32
	var oldBlockEpoch uint64
	var blockItems []queue.GroupJobSummary
	for bid, list := range byBlock {
		if len(list) > len(blockItems) {
			oldBlockID = bid
			oldBlockEpoch = list[0].ColdLoc.BlockEpoch
			blockItems = list
		}
	}
	if oldBlockID == 0 || oldBlockEpoch == 0 || len(blockItems) < 11 {
		t.Fatalf("expected dedicated 0x10 block with >=11 items, got id=%d epoch=%d count=%d", oldBlockID, oldBlockEpoch, len(blockItems))
	}

	// a single survivor fits in a shared slot.  its old hint names a block
	// that can belong to another pointer after the checkpoint.
	survivor := blockItems[0]
	for _, s := range blockItems[1:] {
		if err := tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    p1,
			ItemIDHash: s.ItemIDHash,
			GroupID:    gid1,
		}); err != nil {
			t.Fatalf("CancelItem %x: %v", s.ItemIDHash, err)
		}
	}
	maintStats, err := tbl.MaintainCold(ctx, env.clk.NowMS(), 0, 0)
	if err != nil {
		t.Fatalf("MaintainCold: %v", err)
	}
	if maintStats.DefragReclaimed == 0 {
		t.Fatalf("expected MaintainCold to reclaim sparse dedicated block oldBlockID=%d, stats=%+v", oldBlockID, maintStats)
	}
	// Commit a superseding checkpoint so oldBlockID is physically recycled onto freeBlocks!
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint after DefragStep: %v", err)
	}

	// 3. Spill jobs on fresh pointers until ODirectFIFOWheelStore pops recycled
	//    oldBlockID from its FIFO freeBlocks list with a strictly higher
	//    BlockEpoch > oldBlockEpoch!
	p2Payload := bytes.Repeat([]byte("B"), 10<<10)
	var reusedPtr queue.PointerKey
	var reusedGID [16]byte
	reusedSameIDWithHigherEpoch := false
	for k := 0; k < 4 && !reusedSameIDWithHigherEpoch; k++ {
		candPtr := makePtr(2, 0, uint64(2002+k))
		candGID := makeGroupIDWithTS(now, uint64(20+k))
		for i := 0; i < 4; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: candPtr,
				ItemID:  []byte(fmt.Sprintf("p2-%d-item-%d", k, i)),
				GroupID: candGID,
				AtMS:    now + int64(i*10),
				Payload: p2Payload,
			}); err != nil {
				t.Fatalf("Enqueue p2-%d-%d: %v", k, i, err)
			}
		}
		byGrpCand, err := tbl.ItemsByGroup(ctx, candGID)
		if err != nil {
			t.Fatalf("ItemsByGroup(cand %d): %v", k, err)
		}
		for _, s := range byGrpCand.Items {
			if s.ColdLoc.Valid && s.ColdLoc.BlockID == oldBlockID && s.ColdLoc.BlockEpoch > oldBlockEpoch {
				reusedSameIDWithHigherEpoch = true
				reusedPtr = candPtr
				reusedGID = candGID
				break
			}
		}
	}
	if !reusedSameIDWithHigherEpoch {
		t.Fatalf("expected recycled BlockID=%d (oldEpoch=%d) to be reused with higher epoch", oldBlockID, oldBlockEpoch)
	}
	_ = reusedGID
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint 2: %v", err)
	}

	ent, _, found := tbl.lookupLiveColdItem(survivor.ItemIDHash)
	if !found || ent.IsWheel || !ent.ColdLoc.Valid || ent.ColdLoc.BlockType != coldqueue.BlockTypeFIFOSharedSlab {
		t.Fatalf("missing shared FIFO location after defrag, got %+v", ent)
	}
	// a reader can still hold the old hint when the block is reused.
	got, ok, err := env.cold.ReadItemAt(ctx, tbl.vshard, ent.PointerHash, ent.ItemIDHash, ent.EnqueueLSN, ent.MutLSN, ent.AtMS, survivor.ColdLoc)
	if err != nil || !ok || !bytes.Equal(got.Payload, p1Payload) {
		t.Fatalf("stale hint read after block reuse, found=%t err=%v", ok, err)
	}
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    p1,
		ItemIDHash: survivor.ItemIDHash,
		GroupID:    gid1,
	}); err != nil {
		t.Fatalf("CancelItem survivor: %v", err)
	}

	// 5. Crash & recover, then claim ALL 4 items on reusedPtr and verify payloads intact!
	env.crashAndReopen(ctx)
	tbl = env.sh.Table()
	env.clk.Advance(time.Second)

	var gotP2 []string
	for len(gotP2) < 4 {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: reusedPtr, MaxItems: 1})
		if err != nil {
			t.Fatalf("ClaimBatch reusedPtr: %v", err)
		}
		if len(resp.Items) == 0 {
			t.Fatalf("reusedPtr lost cold job after stale-epoch cancel! got=%v", gotP2)
		}
		it := resp.Items[0]
		if !bytes.Equal(it.Payload, p2Payload) {
			t.Fatalf("reusedPtr payload corrupted for %s", string(it.ItemID))
		}
		gotP2 = append(gotP2, string(it.ItemID))
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
			t.Fatalf("Ack reusedPtr: %v", err)
		}
	}
}

func TestColdTombstoneCheckO1AndConsistency(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sfs := sim.NewSimFS(sim.NewRand(101))
	sfs.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{FS: sfs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:  1,
		Log:     log,
		Clock:   clk,
		Cold:    cold,
		MaxKHot: 8,
		MinKHot: 4,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr := perfTestPtr(1, 1, 1, 7, 7)
	gidKeep := makeGroupIDWithTS(now, 1)
	gidCancel := makeGroupIDWithTS(now, 2)

	var keepIDs []queue.ItemKey
	var cancelItemID queue.ItemKey
	for i := 0; i < 64; i++ {
		gid := gidKeep
		if i%2 == 1 {
			gid = gidCancel
		}
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("cold-item-%03d", i)),
			AtMS:    now + int64(i),
			Payload: []byte("payload"),
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		if i == 20 {
			cancelItemID = resp.ItemIDHash
		} else if i%2 == 0 {
			keepIDs = append(keepIDs, resp.ItemIDHash)
		}
	}

	if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gidCancel}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: cancelItemID, GroupID: gidKeep}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}

	clk.Advance(time.Second)
	var claimed []queue.ItemKey
	for {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 16, LeaseTTLMS: 5000})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			claimed = append(claimed, it.ItemIDHash)
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
		}
	}
	if len(claimed) != len(keepIDs) {
		t.Fatalf("claimed %d items, want %d", len(claimed), len(keepIDs))
	}
	for i := range keepIDs {
		if claimed[i] != keepIDs[i] {
			t.Fatalf("claimed[%d]=%x want %x", i, claimed[i], keepIDs[i])
		}
	}
	if st := tbl.Stats(); st.ColdItemCount != 0 || st.BacklogSize != 0 || st.HotItemCount != 0 || st.InProgCount != 0 {
		t.Fatalf("expected empty table after full drain, got %+v", st)
	}
	if _, _, ok := tbl.lookupLiveColdItem(cancelItemID); ok {
		t.Fatalf("expected canceled item %x not to be live in cold index", cancelItemID)
	}
	for _, id := range keepIDs {
		if _, _, ok := tbl.lookupLiveColdItem(id); ok {
			t.Fatalf("expected drained item %x not to be live in cold index", id)
		}
	}
}
