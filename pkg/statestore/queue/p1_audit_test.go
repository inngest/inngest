package queue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// openRealP1Env creates a real *wal.WAL + real *coldqueue.ODirectFIFOWheelStore
// + *Shard on deterministic SimFS instances with 4096-byte O_DIRECT alignment
// enforced, plus a reopen helper that simulates abrupt power loss via
// SimFS.Crash(PowerLossDropAll) without calling Close().
type realP1Env struct {
	t        *testing.T
	walFS    *sim.SimFS
	coldFS   *sim.SimFS
	clk      *sim.SimClock
	w        *wal.WAL
	cold     *coldqueue.ODirectFIFOWheelStore
	sh       *Shard
	coldOpts coldqueue.Options
	shOpts   ShardOptions
}

func openRealP1Env(
	t *testing.T,
	seed uint64,
	mutCold func(*coldqueue.Options),
	mutShard func(*ShardOptions),
) *realP1Env {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(seed*19 + 3))
	coldFS := sim.NewSimFS(sim.NewRand(seed*37 + 5))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	cOpts := coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       256 << 10,
	}
	if mutCold != nil {
		mutCold(&cOpts)
	}
	cold, err := coldqueue.Open(cOpts)
	if err != nil {
		_ = w.Close()
		t.Fatalf("coldqueue.Open: %v", err)
	}

	sOpts := ShardOptions{
		ShardID:                 11,
		VShard:                  11,
		WAL:                     w,
		Cold:                    cold,
		Clock:                   clk,
		MaxKHot:                 2,
		MinKHot:                 1,
		L0SlotMaxBytes:          1024,
		DefaultProvisionalTTLMS: 1000,
		DefaultLeaseTTLMS:       5000,
		PoisonOnFree:            true,
		AutoPersist:             true,
	}
	if mutShard != nil {
		mutShard(&sOpts)
	}
	sh, err := OpenShard(ctx, sOpts)
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		t.Fatalf("OpenShard: %v", err)
	}

	env := &realP1Env{
		t:        t,
		walFS:    walFS,
		coldFS:   coldFS,
		clk:      clk,
		w:        w,
		cold:     cold,
		sh:       sh,
		coldOpts: cOpts,
		shOpts:   sOpts,
	}
	t.Cleanup(func() {
		if env.sh != nil {
			_ = env.sh.Close()
		}
		if env.cold != nil {
			_ = env.cold.Close()
		}
		if env.w != nil {
			_ = env.w.Close()
		}
	})
	return env
}

// crashAndReopen simulates abrupt power loss (NO Close() of WAL or Cold!)
// followed by full recovery from durable SimFS state.
func (e *realP1Env) crashAndReopen(ctx context.Context) {
	e.t.Helper()
	e.walFS.Crash(sim.PowerLossDropAll)
	e.coldFS.Crash(sim.PowerLossDropAll)

	// Close old Go handles best-effort (releasing off-heap mmaps only; SimFS
	// already dropped unsynced pages on Crash).
	if e.sh != nil {
		if tbl := e.sh.Table(); tbl != nil {
			_ = tbl.Close()
		}
	}
	e.sh = nil
	e.cold = nil
	e.w = nil

	w, err := wal.Open(e.walFS, wal.WithClock(e.clk), wal.WithPerShardLSN(true))
	if err != nil {
		e.t.Fatalf("reopen wal.Open: %v", err)
	}
	cOpts := e.coldOpts
	cOpts.FS = e.coldFS
	cOpts.Clock = e.clk
	cold, err := coldqueue.Open(cOpts)
	if err != nil {
		_ = w.Close()
		e.t.Fatalf("reopen coldqueue.Open: %v", err)
	}
	sOpts := e.shOpts
	sOpts.WAL = w
	sOpts.Cold = cold
	sOpts.Clock = e.clk
	sh, err := OpenShard(ctx, sOpts)
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		e.t.Fatalf("reopen OpenShard: %v", err)
	}
	e.w = w
	e.cold = cold
	e.sh = sh
}

// ============================================================================
// P1 #1: Failed ClaimBatch after cold refill + concurrent checkpoint/cancel
//        during queue.pop.after_detach MUST preserve all checkpointed jobs on
//        abrupt power loss and NEVER double-decrement cold block liveItems.
// ============================================================================

func TestP1_1_FailedClaimAfterRefillPreservesCheckpointedJobsOnPowerLoss(t *testing.T) {
	ctx := context.Background()
	env := openRealP1Env(t, 1001, nil, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	ptr := makePtr(1, 0, 1001)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Enqueue 5 items: 1 stays hot (AtMS+10), 4 spill to cold (AtMS+20..+50).
	for i := 1; i <= 5; i++ {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("p1-1-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*10),
			Payload: []byte(fmt.Sprintf("payload-%d", i)),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	if tbl.Stats().ColdItemCount != 4 {
		t.Fatalf("expected 4 cold items, got %d", tbl.Stats().ColdItemCount)
	}
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("initial FlushAndCheckpoint: %v", err)
	}

	// Claim and ack item 1 so HeadWindow is empty and next ClaimBatch MUST refill from cold.
	env.clk.Advance(time.Second)
	c1, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w1"})
	if err != nil || len(c1.Items) != 1 || string(c1.Items[0].ItemID) != "p1-1-1" {
		t.Fatalf("Claim 1: items=%+v err=%v", c1.Items, err)
	}
	if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: c1.Items[0].ItemIDHash, LeaseToken: c1.Items[0].LeaseToken}); err != nil {
		t.Fatalf("Ack 1: %v", err)
	}

	// Hook 1: during queue.pop.after_detach (after PopFIFO popped items 2..3 into
	// inTransitCold and cleared jobFlagHasColdLoc):
	//   - Cancel item 2 (verifies NO double-decrement of cold block liveItems!),
	//   - Run FlushAndCheckpoint (captures detached item 3 in HeadItems!).
	// Hook 2: during queue.claim.before_stage, fence the shard so ClaimBatch FAILS
	// after refill detached items from cold!
	var popHookFired, claimHookFired atomic.Bool
	sim.SetPointHook(func(point string) {
		switch point {
		case "queue.pop.after_detach":
			if popHookFired.CompareAndSwap(false, true) {
				if err := tbl.CancelItem(ctx, CancelItemReq{
					Pointer:    ptr,
					ItemIDHash: HashItemID([]byte("p1-1-2")),
					GroupID:    gid,
				}); err != nil {
					t.Errorf("CancelItem during pop.after_detach: %v", err)
				}
				if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
					t.Errorf("FlushAndCheckpoint during pop.after_detach: %v", err)
				}
			}
		case "queue.claim.before_stage":
			if claimHookFired.CompareAndSwap(false, true) {
				env.sh.Fence()
			}
		}
	})
	defer sim.SetPointHook(nil)

	_, claimErr := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 2, ClientID: "w1"})
	if !errors.Is(claimErr, ErrFenced) {
		t.Fatalf("expected ErrFenced on fenced ClaimBatch after refill, got %v", claimErr)
	}
	sim.SetPointHook(nil)
	if !popHookFired.Load() || !claimHookFired.Load() {
		t.Fatalf("expected both hooks to fire: pop=%v claim=%v", popHookFired.Load(), claimHookFired.Load())
	}

	// Abrupt power loss immediately after the failed ClaimBatch!
	env.crashAndReopen(ctx)
	tbl = env.sh.Table()

	// Items 3, 4, 5 MUST all survive power loss and be claimable in exact order
	// (item 1 acked, item 2 canceled).
	var got []string
	for len(got) < 3 {
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w2"})
		if err != nil {
			t.Fatalf("ClaimBatch post-crash: %v", err)
		}
		if len(resp.Items) == 0 {
			t.Fatalf("lost items on power loss: got %v, want [p1-1-3 p1-1-4 p1-1-5]", got)
		}
		it := resp.Items[0]
		got = append(got, string(it.ItemID))
		if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
			t.Fatalf("Ack post-crash: %v", err)
		}
	}
	want := []string{"p1-1-3", "p1-1-4", "p1-1-5"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("post-crash order mismatch: got %v, want %v", got, want)
		}
	}
	if resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 5}); err != nil || len(resp.Items) != 0 {
		t.Fatalf("unexpected extra items: %+v err=%v", resp.Items, err)
	}
	st := tbl.Stats()
	if st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
		t.Fatalf("non-zero state at quiescence: %+v", st)
	}
}

// ============================================================================
// P1 #2: Cancel after DefragStep + BlockID reuse with bumped BlockEpoch MUST
//        NOT decrement or free the recycled block holding another pointer's job!
// ============================================================================

func TestP1_2_CancelAfterDefragAndBlockReusePreservesOtherPointerJob(t *testing.T) {
	ctx := context.Background()
	env := openRealP1Env(t, 1002, func(o *coldqueue.Options) {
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
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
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

	// Find the dedicated 0x10 block holding p1's spilled items (with valid BlockID & BlockEpoch).
	byGrp, err := tbl.ItemsByGroup(ctx, gid1)
	if err != nil {
		t.Fatalf("ItemsByGroup(gid1): %v", err)
	}
	byBlock := make(map[uint32][]GroupJobSummary)
	for _, s := range byGrp.Items {
		if s.ColdLoc.Valid && s.ColdLoc.BlockType == coldqueue.BlockTypeFIFODedicated {
			byBlock[s.ColdLoc.BlockID] = append(byBlock[s.ColdLoc.BlockID], s)
		}
	}
	var oldBlockID uint32
	var oldBlockEpoch uint64
	var blockItems []GroupJobSummary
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

	// 2. Cancel all items in oldBlockID EXCEPT blockItems[0] so live ratio < 10%
	//    (1 * 10 < len(blockItems)), then run DefragStep:
	//    blockItems[0] is relocated to a NEW block and oldBlockID is freed &
	//    recycled onto the free list (while GroupJobTracker STILL holds the stale
	//    ColdLocHint (oldBlockID, oldBlockEpoch) for blockItems[0]!).
	survivor := blockItems[0]
	for _, s := range blockItems[1:] {
		if err := tbl.CancelItem(ctx, CancelItemReq{
			Pointer:    p1,
			ItemIDHash: s.ItemIDHash,
			GroupID:    gid1,
		}); err != nil {
			t.Fatalf("CancelItem %x: %v", s.ItemIDHash, err)
		}
	}
	reclaimed, err := env.cold.DefragStep(ctx, env.clk.NowMS(), tbl.makeColdTombstoneCheck())
	if err != nil {
		t.Fatalf("DefragStep: %v", err)
	}
	if reclaimed == 0 {
		t.Fatalf("expected DefragStep to reclaim sparse dedicated block oldBlockID=%d, reclaimed=0", oldBlockID)
	}
	// Commit a superseding checkpoint so oldBlockID is physically recycled onto freeBlocks!
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint after DefragStep: %v", err)
	}

	// 3. Spill jobs on fresh pointers until ODirectFIFOWheelStore pops recycled
	//    oldBlockID from its FIFO freeBlocks list with a strictly higher
	//    BlockEpoch > oldBlockEpoch!
	p2Payload := bytes.Repeat([]byte("B"), 10<<10)
	var reusedPtr PointerKey
	var reusedGID [16]byte
	reusedSameIDWithHigherEpoch := false
	for k := 0; k < 4 && !reusedSameIDWithHigherEpoch; k++ {
		candPtr := makePtr(2, 0, uint64(2002+k))
		candGID := makeGroupIDWithTS(now, uint64(20+k))
		for i := 0; i < 4; i++ {
			if _, err := tbl.Enqueue(ctx, EnqueueReq{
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

	// 4. Cancel p1's survivor (whose JobRef still holds stale (oldBlockID, oldBlockEpoch))!
	//    Epoch-fenced DecrementBlockLiveItems MUST ignore the stale epoch and
	//    NEVER decrement or free reusedPtr's recycled block!
	if err := tbl.CancelItem(ctx, CancelItemReq{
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
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: reusedPtr, MaxItems: 1})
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
		if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
			t.Fatalf("Ack reusedPtr: %v", err)
		}
	}
}

// ============================================================================
// P1 #3: Drained cold lane -> re-append new items -> checkpoint -> power loss
//        -> recover MUST emit every re-appended item without stale PopOffset
//        skipping them or resurrecting drained items.
// ============================================================================

func TestP1_3_DrainedLaneReappendCheckpointRecover(t *testing.T) {
	ctx := context.Background()
	env := openRealP1Env(t, 1003, nil, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	ptr := makePtr(3, 0, 3001)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Wave 1: enqueue 5 items (4 spill to cold) and drain ALL 5 completely!
	for i := 1; i <= 5; i++ {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("w1-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*10),
			Payload: []byte("wave1"),
		}); err != nil {
			t.Fatalf("Enqueue w1-%d: %v", i, err)
		}
	}
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint wave 1: %v", err)
	}
	env.clk.Advance(time.Second)
	for i := 0; i < 5; i++ {
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp.Items) != 1 {
			t.Fatalf("drain w1 step %d: items=%d err=%v", i, len(resp.Items), err)
		}
		if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: resp.Items[0].ItemIDHash, LeaseToken: resp.Items[0].LeaseToken}); err != nil {
			t.Fatalf("ack w1 step %d: %v", i, err)
		}
	}
	if tbl.Stats().BacklogSize != 0 || tbl.Stats().ColdItemCount != 0 {
		t.Fatalf("expected fully drained lane, got %+v", tbl.Stats())
	}

	// Wave 2: re-append 5 fresh items to the SAME pointer, checkpoint, power-loss crash, reopen!
	now2 := env.clk.NowMS()
	for i := 1; i <= 5; i++ {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("w2-%d", i)),
			GroupID: gid,
			AtMS:    now2 + int64(i*10),
			Payload: []byte(fmt.Sprintf("wave2-%d", i)),
		}); err != nil {
			t.Fatalf("Enqueue w2-%d: %v", i, err)
		}
	}
	if tbl.Stats().ColdItemCount != 4 {
		t.Fatalf("expected 4 cold items in wave 2, got %d", tbl.Stats().ColdItemCount)
	}
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint wave 2: %v", err)
	}

	env.crashAndReopen(ctx)
	tbl = env.sh.Table()
	env.clk.Advance(time.Second)

	var got []string
	for len(got) < 5 {
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil {
			t.Fatalf("ClaimBatch wave 2 post-crash: %v", err)
		}
		if len(resp.Items) == 0 {
			t.Fatalf("wave 2 items lost after drained-lane reappend recovery: got %v", got)
		}
		it := resp.Items[0]
		got = append(got, string(it.ItemID))
		if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
			t.Fatalf("Ack wave 2: %v", err)
		}
	}
	for i := 1; i <= 5; i++ {
		want := fmt.Sprintf("w2-%d", i)
		if got[i-1] != want {
			t.Fatalf("wave 2 item[%d]=%s, want %s (all=%v)", i-1, got[i-1], want, got)
		}
	}
	if resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 5}); err != nil || len(resp.Items) != 0 {
		t.Fatalf("drained wave 1 resurrected or extra items present: %+v err=%v", resp.Items, err)
	}
}

// ============================================================================
// P1 #4: L0 promotion concurrent Checkpoint & Cancel during queue.l0.after_detach,
//        plus Cold wheel AdvanceWheel ErrArenaFull preserving wheel segment.
// ============================================================================

func TestP1_4_L0PromotionConcurrentCheckpointAndCancel(t *testing.T) {
	ctx := context.Background()

	t.Run("checkpoint_during_l0_after_detach_survives_power_loss", func(t *testing.T) {
		env := openRealP1Env(t, 1004, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(4, 0, 4001)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Enqueue into L0 (20s in the future -> inside 5s..60s DRAM L0 wheel).
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("l0-ckpt-item"),
			GroupID: gid,
			AtMS:    now + 20_000,
			Payload: []byte("must-survive"),
		}); err != nil {
			t.Fatalf("Enqueue L0: %v", err)
		}
		if tbl.Stats().L0ItemCount != 1 {
			t.Fatalf("expected item in L0, got stats=%+v", tbl.Stats())
		}

		// Advance clock so item is due and run FlushAndCheckpoint INSIDE queue.l0.after_detach!
		env.clk.Advance(20 * time.Second)
		var hookFired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.l0.after_detach" && hookFired.CompareAndSwap(false, true) {
				if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
					t.Errorf("FlushAndCheckpoint during l0.after_detach: %v", err)
				}
			}
		})
		promoted, err := tbl.PromoteDue(ctx, env.clk.NowMS())
		sim.SetPointHook(nil)
		if err != nil || promoted != 1 || !hookFired.Load() {
			t.Fatalf("PromoteDue: promoted=%d hookFired=%v err=%v", promoted, hookFired.Load(), err)
		}

		// Power-loss crash and reopen from the checkpoint written mid-detach!
		env.crashAndReopen(ctx)
		tbl = env.sh.Table()
		if _, err := tbl.PromoteDue(ctx, env.clk.NowMS()); err != nil {
			t.Fatalf("post-crash PromoteDue: %v", err)
		}
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp.Items) != 1 || string(resp.Items[0].ItemID) != "l0-ckpt-item" {
			t.Fatalf("L0 item lost across checkpoint during l0.after_detach: items=%+v err=%v", resp.Items, err)
		}
	})

	t.Run("cancel_during_l0_after_detach_no_double_free_or_resurrection", func(t *testing.T) {
		env := openRealP1Env(t, 1005, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(4, 0, 4002)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("l0-cancel-item"),
			GroupID: gid,
			AtMS:    now + 20_000,
			Payload: []byte("cancel-me"),
		}); err != nil {
			t.Fatalf("Enqueue L0: %v", err)
		}
		env.clk.Advance(20 * time.Second)
		var hookFired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.l0.after_detach" && hookFired.CompareAndSwap(false, true) {
				if err := tbl.CancelItem(ctx, CancelItemReq{
					Pointer:    ptr,
					ItemIDHash: HashItemID([]byte("l0-cancel-item")),
					GroupID:    gid,
				}); err != nil {
					t.Errorf("CancelItem during l0.after_detach: %v", err)
				}
			}
		})
		promoted, err := tbl.PromoteDue(ctx, env.clk.NowMS())
		sim.SetPointHook(nil)
		if err != nil || promoted != 0 || !hookFired.Load() {
			t.Fatalf("PromoteDue after cancel: promoted=%d hookFired=%v err=%v", promoted, hookFired.Load(), err)
		}
		st := tbl.Stats()
		if st.BacklogSize != 0 || st.L0ItemCount != 0 || st.HotItemCount != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("expected clean zero state after cancel during l0.after_detach, got %+v", st)
		}
	})

	t.Run("cold_wheel_advance_arena_full_does_not_drop_segment", func(t *testing.T) {
		// 1-chunk arena (4 KiB): far-future item spills to cold wheel, then a hot
		// blocker fills the single arena chunk so AdvanceWheel hits ErrArenaFull
		// and MUST preserve the wheel segment for retry after blocker is acked!
		env := openRealP1Env(t, 1006, nil, func(o *ShardOptions) {
			o.ArenaMaxBytes = 4 << 10 // exactly 1 chunk of 4 KiB
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = true
		})
		tbl := env.sh.Table()
		ptr := makePtr(4, 0, 4003)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 3)

		// Enqueue far-future item (+120s -> > L0MaxHorizonMS -> spills to cold wheel on checkpoint).
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("wheel-future-1"),
			GroupID: gid,
			AtMS:    now + 120_000,
			Payload: []byte("preserve-me"),
		}); err != nil {
			t.Fatalf("Enqueue far-future: %v", err)
		}
		if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint (spill to wheel): %v", err)
		}
		if tbl.Stats().ColdItemCount != 1 || tbl.Stats().AllocatedHotChunks != 0 {
			t.Fatalf("expected far-future item spilled to cold wheel: stats=%+v", tbl.Stats())
		}

		// Fill the single 4 KiB arena chunk with a hot blocker item.
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("hot-blocker"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("blk"),
		}); err != nil {
			t.Fatalf("Enqueue hot-blocker: %v", err)
		}

		// Advance clock past +120s so wheel-future-1 is due; PromoteDue MUST fail
		// with ErrArenaFull and MUST NOT consume/drop the cold wheel segment!
		env.clk.Advance(125 * time.Second)
		if _, err := tbl.PromoteDue(ctx, env.clk.NowMS()); !errors.Is(err, ErrArenaFull) {
			t.Fatalf("expected ErrArenaFull from PromoteDue when arena full, got %v", err)
		}
		if tbl.Stats().ColdItemCount != 1 {
			t.Fatalf("wheel item count corrupted on ErrArenaFull: %+v", tbl.Stats())
		}

		// Claim + ack hot-blocker to free the 4 KiB chunk.
		clm, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(clm.Items) != 1 || string(clm.Items[0].ItemID) != "hot-blocker" {
			t.Fatalf("Claim hot-blocker: items=%+v err=%v", clm.Items, err)
		}
		if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: clm.Items[0].ItemIDHash, LeaseToken: clm.Items[0].LeaseToken}); err != nil {
			t.Fatalf("Ack hot-blocker: %v", err)
		}

		// Retry PromoteDue: wheel-future-1 MUST still be in the cold wheel and promote cleanly!
		promoted, err := tbl.PromoteDue(ctx, env.clk.NowMS())
		if err != nil || promoted != 1 {
			t.Fatalf("retry PromoteDue failed (wheel segment dropped on prior ErrArenaFull!): promoted=%d err=%v", promoted, err)
		}
		clm2, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(clm2.Items) != 1 || string(clm2.Items[0].ItemID) != "wheel-future-1" || string(clm2.Items[0].Payload) != "preserve-me" {
			t.Fatalf("Claim wheel-future-1: items=%+v err=%v", clm2.Items, err)
		}
	})
}

// ============================================================================
// P1 #5: Requeue LastMutLSN safe spill gating + stale cold copy "v1" NEVER
//        reverts "v2" + PinSnapshot rejects LSN ahead of hot checkpoint +
//        Table.Truncate & LocalLog.TruncateTo floor guard.
// ============================================================================

func TestP1_5_RequeueLastMutLSNSafeSpill_SnapshotLSN_And_TruncateFloor(t *testing.T) {
	ctx := context.Background()

	t.Run("requeue_lastMutLSN_spill_gate_and_stale_v1_never_reverts_v2", func(t *testing.T) {
		env := openRealP1Env(t, 1007, nil, func(o *ShardOptions) {
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = false // control PersistCommit explicitly!
		})
		tbl := env.sh.Table()
		ptr := makePtr(5, 0, 5001)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// 1. Enqueue "a" (LSN 1) and "x" with payload "v1" (LSN 2).
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr, ItemID: []byte("a"), GroupID: gid, AtMS: now + 10, Payload: []byte("pa"),
		}); err != nil {
			t.Fatalf("Enqueue a: %v", err)
		}
		rx, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr, ItemID: []byte("x"), GroupID: gid, AtMS: now + 20, Payload: []byte("v1"),
		})
		if err != nil {
			t.Fatalf("Enqueue x: %v", err)
		}
		// Persist up to LSN 2 and spill "x" ("v1", LastMutLSN=2) to cold.
		if err := env.sh.PersistCommit(rx.LSN); err != nil {
			t.Fatalf("PersistCommit(2): %v", err)
		}
		tbl.maybeSpillPointer(ptr)
		if err := env.cold.FlushUpTo(ctx, env.sh.vshard, rx.LSN); err != nil {
			t.Fatalf("FlushUpTo(2): %v", err)
		}
		if tbl.Stats().ColdItemCount != 1 {
			t.Fatalf("expected x(v1) spilled to cold, stats=%+v", tbl.Stats())
		}

		// 2. Claim "a" and ack, then claim "x" and Requeue with ReplacePayload="v2"
		//    WITHOUT persisting the Requeue LSN!
		env.clk.Advance(time.Second)
		ca, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(ca.Items) != 1 || string(ca.Items[0].ItemID) != "a" {
			t.Fatalf("Claim a: %+v err=%v", ca.Items, err)
		}
		if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: ca.Items[0].ItemIDHash, LeaseToken: ca.Items[0].LeaseToken}); err != nil {
			t.Fatalf("Ack a: %v", err)
		}
		cx, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(cx.Items) != 1 || string(cx.Items[0].ItemID) != "x" || string(cx.Items[0].Payload) != "v1" {
			t.Fatalf("Claim x(v1): %+v err=%v", cx.Items, err)
		}
		if err := tbl.Requeue(ctx, RequeueReq{
			ItemIDHash:     cx.Items[0].ItemIDHash,
			LeaseToken:     cx.Items[0].LeaseToken,
			NewAtMS:        now + 50,
			ReplacePayload: true,
			Payload:        []byte("v2"),
		}); err != nil {
			t.Fatalf("Requeue x(v2): %v", err)
		}

		// Enqueue "b" (AtMS = now+5 < x's AtMS=now+50) so hw.Len()==2 > K_hot=1,
		// triggering maybeSpillPointer. Because x.LastMutLSN > persistedCommitLSN (2),
		// x MUST NOT spill to cold yet!
		rb, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr, ItemID: []byte("b"), GroupID: gid, AtMS: now + 5, Payload: []byte("pb"),
		})
		if err != nil {
			t.Fatalf("Enqueue b: %v", err)
		}
		if tbl.Stats().ColdItemCount != 0 {
			t.Fatalf("unpersisted Requeue(v2) illegally spilled to cold! stats=%+v", tbl.Stats())
		}

		// 3. Now persist up to rb.LSN, spill x("v2", LastMutLSN=requeueLSN) to cold,
		//    AND deliberately inject a stale cold copy of x("v1", LastMutLSN=rx.LSN)
		//    ahead of it in LanePriority (simulating an old cold copy from an unconsumed
		//    block!). Claiming x MUST discard stale "v1" and return "v2", both live
		//    and after crash recovery!
		if err := env.sh.PersistCommit(rb.LSN); err != nil {
			t.Fatalf("PersistCommit(rb): %v", err)
		}
		tbl.maybeSpillPointer(ptr)
		if tbl.Stats().ColdItemCount != 1 {
			t.Fatalf("expected x(v2) spilled to cold after PersistCommit, stats=%+v", tbl.Stats())
		}
		if _, err := env.cold.AppendFIFO(env.sh.vshard, ptr.PointerHash(), coldqueue.LanePriority, false, []coldqueue.ColdItem{{
			ItemIDHash:  cx.Items[0].ItemIDHash,
			GroupID:     gid,
			PointerHash: ptr.PointerHash(),
			AtMS:        now + 15, // earlier than v2 so PopFIFO encounters stale v1 FIRST!
			EnqueueLSN:  rx.LSN,
			LastMutLSN:  rx.LSN, // stale! < requeue LSN
			ItemID:      []byte("x"),
			Payload:     []byte("v1"),
		}}); err != nil {
			t.Fatalf("inject stale v1 cold copy: %v", err)
		}
		if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint: %v", err)
		}

		// Crash & reopen so both the stale v1 cold copy and fresh v2 cold copy exist on disk!
		env.crashAndReopen(ctx)
		tbl = env.sh.Table()

		// Claim "b" then "x": MUST return "v2", NEVER reverting to stale "v1"!
		cb, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(cb.Items) != 1 || string(cb.Items[0].ItemID) != "b" {
			t.Fatalf("Claim b post-crash: %+v err=%v", cb.Items, err)
		}
		if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: cb.Items[0].ItemIDHash, LeaseToken: cb.Items[0].LeaseToken}); err != nil {
			t.Fatalf("Ack b: %v", err)
		}
		cx2, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(cx2.Items) != 1 || string(cx2.Items[0].ItemID) != "x" {
			t.Fatalf("Claim x post-crash: %+v err=%v", cx2.Items, err)
		}
		if string(cx2.Items[0].Payload) != "v2" {
			t.Fatalf("stale cold copy reverted payload! got %q, want %q", string(cx2.Items[0].Payload), "v2")
		}
	})

	t.Run("pin_snapshot_rejects_lsn_ahead_of_hot_checkpoint", func(t *testing.T) {
		env := openRealP1Env(t, 1008, nil, func(o *ShardOptions) {
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = true
		})
		tbl := env.sh.Table()
		ptr := makePtr(5, 0, 5002)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		r1, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr, ItemID: []byte("snap-1"), GroupID: gid, AtMS: now + 10, Payload: []byte("1"),
		})
		if err != nil {
			t.Fatalf("Enqueue 1: %v", err)
		}
		ckpt1, err := env.sh.FlushAndCheckpoint(ctx)
		if err != nil || ckpt1 != r1.LSN {
			t.Fatalf("FlushAndCheckpoint 1: lsn=%d err=%v", ckpt1, err)
		}

		// Enqueue 2 more items so item 3 spills to cold (advancing cold.MaxPersistedLSN
		// past ckpt1 WITHOUT writing a new 0x13 hot checkpoint!).
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr, ItemID: []byte("snap-2"), GroupID: gid, AtMS: now + 20, Payload: []byte("2"),
		}); err != nil {
			t.Fatalf("Enqueue 2: %v", err)
		}
		r3, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr, ItemID: []byte("snap-3"), GroupID: gid, AtMS: now + 30, Payload: []byte("3"),
		})
		if err != nil {
			t.Fatalf("Enqueue 3: %v", err)
		}
		if err := env.cold.FlushUpTo(ctx, env.sh.vshard, r3.LSN); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}

		// PinSnapshotWithHandle(r3.LSN) MUST fail with ErrSnapshotTooNew because
		// hot checkpoint is still at ckpt1 < r3.LSN!
		if _, _, _, _, err := env.sh.PinSnapshotWithHandle(r3.LSN); !errors.Is(err, coldqueue.ErrSnapshotTooNew) {
			t.Fatalf("expected ErrSnapshotTooNew for minSnapLSN=%d > hotCkptLSN=%d, got %v", r3.LSN, ckpt1, err)
		}
		// Even PinSnapshotWithHandle(ckpt1) MUST reject while cold persisted LSN > hotCkptLSN!
		if _, _, _, _, err := env.sh.PinSnapshotWithHandle(ckpt1); !errors.Is(err, coldqueue.ErrSnapshotTooNew) {
			t.Fatalf("expected ErrSnapshotTooNew when coldMax > hotCkptLSN, got %v", err)
		}

		// After FlushAndCheckpoint advances hotCkptLSN to r3.LSN, pinning succeeds!
		ckpt2, err := env.sh.FlushAndCheckpoint(ctx)
		if err != nil || ckpt2 != r3.LSN {
			t.Fatalf("FlushAndCheckpoint 2: lsn=%d err=%v", ckpt2, err)
		}
		_, actualLSN, files, unpin, err := env.sh.PinSnapshotWithHandle(r3.LSN)
		if err != nil {
			t.Fatalf("PinSnapshotWithHandle after checkpoint: %v", err)
		}
		defer unpin()
		if actualLSN != r3.LSN || len(files) == 0 {
			t.Fatalf("unexpected pin result: actualLSN=%d files=%d", actualLSN, len(files))
		}
	})

	t.Run("table_and_locallog_truncate_floor_guard", func(t *testing.T) {
		tbl, log, clk, _, _ := newTestTable(t)
		ptr := makePtr(5, 0, 5003)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 3)

		// Commit & persist LSN 1 and LSN 2.
		r1, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptr, ItemID: []byte("t-1"), GroupID: gid, AtMS: now, Payload: []byte("1")})
		if err != nil {
			t.Fatalf("Enqueue 1: %v", err)
		}
		r2, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptr, ItemID: []byte("t-2"), GroupID: gid, AtMS: now, Payload: []byte("2")})
		if err != nil {
			t.Fatalf("Enqueue 2: %v", err)
		}

		// Stage uncommitted LSN 3.
		log.AutoCommit = false
		log.AutoPersist = false
		if _, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptr, ItemID: []byte("t-3-uncommitted"), GroupID: gid, AtMS: now, Payload: []byte("3")}); err != nil {
			t.Fatalf("Enqueue uncommitted 3: %v", err)
		}
		if tbl.Stats().OverlayBytes == 0 {
			t.Fatalf("expected uncommitted record in overlay")
		}

		// TruncateStrict below floor (r2.LSN) MUST fail with ErrTruncateBelowCommitted!
		if err := tbl.TruncateStrict(r1.LSN); !errors.Is(err, ErrTruncateBelowCommitted) {
			t.Fatalf("Table.TruncateStrict below floor: got %v, want ErrTruncateBelowCommitted", err)
		}
		if err := log.TruncateToStrict(r1.LSN); !errors.Is(err, ErrTruncateBelowCommitted) {
			t.Fatalf("LocalLog.TruncateToStrict below floor: got %v, want ErrTruncateBelowCommitted", err)
		}

		// Non-strict Truncate(0) clamps to floor (r2.LSN): drops uncommitted LSN 3
		// without EVER lowering CommittedLSN, AppliedLSN, PersistedCommitLSN, or LastLSN!
		log.TruncateTo(0)
		st := tbl.Stats()
		if st.CommittedLSN != r2.LSN || st.AppliedLSN != r2.LSN || st.PersistedCommitLSN != r2.LSN {
			t.Fatalf("Truncate lowered watermarks below floor %d: %+v", r2.LSN, st)
		}
		if st.OverlayBytes != 0 || st.BacklogSize != 2 {
			t.Fatalf("expected uncommitted record dropped and 2 committed items intact: %+v", st)
		}
		if log.LastLSN() != r2.LSN {
			t.Fatalf("LocalLog.LastLSN=%d, want clamped floor %d", log.LastLSN(), r2.LSN)
		}
	})
}

// ============================================================================
// P1 #6: Tight arena concurrent Enqueues MUST NOT deadlock AckLease;
//        CommitLease duplicate successors; Requeue(ReplacePayload) in 1-chunk
//        arena; UnclaimAndPark validation; RestoreFromCheckpoint watermark guard.
// ============================================================================

func TestP1_6_TightArenaConcurrentEnqueueNoSilentDropAndCommitLeaseDuplicateSuccessors(t *testing.T) {
	ctx := context.Background()

	t.Run("concurrent_enqueues_pre_reserve_no_ack_deadlock", func(t *testing.T) {
		tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
			o.Cold = nil
			o.ArenaMaxBytes = 8 << 10 // exactly 2 x 4 KiB chunks
		})
		ptr := makePtr(6, 0, 6001)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Occupy 1 chunk with item-0 and claim it (remains 1 chunk in InProg).
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr, ItemID: []byte("item-0"), GroupID: gid, AtMS: now, Payload: []byte("0"),
		}); err != nil {
			t.Fatalf("Enqueue item-0: %v", err)
		}
		clm, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(clm.Items) != 1 {
			t.Fatalf("Claim item-0: %v", err)
		}

		// Launch 8 concurrent Enqueues competing for the single remaining 4 KiB chunk!
		const N = 8
		var wg sync.WaitGroup
		var okCount, fullCount, otherErr atomic.Int32
		startCh := make(chan struct{})
		for i := 0; i < N; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCh
				_, err := tbl.Enqueue(ctx, EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(fmt.Sprintf("race-%d", idx)),
					GroupID: gid,
					AtMS:    now,
					Payload: []byte("p"),
				})
				switch {
				case err == nil:
					okCount.Add(1)
				case errors.Is(err, ErrArenaFull):
					fullCount.Add(1)
				default:
					otherErr.Add(1)
				}
			}(i)
		}
		close(startCh)
		wg.Wait()

		if okCount.Load() != 1 || fullCount.Load() != N-1 || otherErr.Load() != 0 {
			t.Fatalf("concurrent tight-arena enqueues: ok=%d full=%d other=%d (want 1/%d/0)",
				okCount.Load(), fullCount.Load(), otherErr.Load(), N-1)
		}
		if tbl.LastApplyError() != nil {
			t.Fatalf("expected nil LastApplyError (no head-of-line stall), got %v", tbl.LastApplyError())
		}
		if tbl.arena.ReservedBytes() != 0 {
			t.Fatalf("leaked arena reservation: %d", tbl.arena.ReservedBytes())
		}

		// AckLease on item-0 MUST succeed immediately (zero head-of-line deadlock!).
		if err := tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash: clm.Items[0].ItemIDHash,
			LeaseToken: clm.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("AckLease blocked behind full arena: %v", err)
		}
	})

	t.Run("commitLease_dup_successors_requeue_1chunk_and_unclaim_validation", func(t *testing.T) {
		tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
			o.Cold = nil
			o.ArenaMaxBytes = 4 << 10 // 1 chunk of 4 KiB
		})
		ptrA := makePtr(6, 0, 6002)
		ptrB := makePtr(6, 0, 6003)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptrA, ItemID: []byte("only-1"), GroupID: gid, AtMS: now, Payload: []byte("old"),
		}); err != nil {
			t.Fatalf("Enqueue only-1: %v", err)
		}
		clm, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrA, MaxItems: 1})
		if err != nil || len(clm.Items) != 1 {
			t.Fatalf("Claim only-1: %v", err)
		}
		le := clm.Items[0]

		// Duplicate successors in CommitLease rejected atomically without acking P.
		if _, err := tbl.CommitLease(ctx, CommitLeaseReq{
			Ack: AckLeaseReq{ItemIDHash: le.ItemIDHash, LeaseToken: le.LeaseToken},
			Next: []EnqueueReq{
				{Pointer: ptrA, ItemID: []byte("dup-s"), GroupID: gid, AtMS: now, Payload: []byte("x")},
				{Pointer: ptrA, ItemID: []byte("dup-s"), GroupID: gid, AtMS: now, Payload: []byte("y")},
			},
		}); !errors.Is(err, ErrDuplicateItem) {
			t.Fatalf("expected ErrDuplicateItem on duplicate CommitLease successors, got %v", err)
		}

		// UnclaimAndPark with mismatched Pointer or duplicate ItemIDHash rejected with ErrInvalidArg.
		if err := tbl.UnclaimAndPark(ctx, UnclaimAndParkReq{
			Pointer: ptrB,
			Items:   []AckLeaseReq{{ItemIDHash: le.ItemIDHash, LeaseToken: le.LeaseToken}},
		}); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("expected ErrInvalidArg on mismatched UnclaimAndPark pointer, got %v", err)
		}
		if err := tbl.UnclaimAndPark(ctx, UnclaimAndParkReq{
			Pointer: ptrA,
			Items: []AckLeaseReq{
				{ItemIDHash: le.ItemIDHash, LeaseToken: le.LeaseToken},
				{ItemIDHash: le.ItemIDHash, LeaseToken: le.LeaseToken},
			},
		}); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("expected ErrInvalidArg on duplicate UnclaimAndPark item, got %v", err)
		}

		// Oversized Requeue(ReplacePayload) exceeding 4 KiB arena rejected at preflight with ErrArenaFull.
		if err := tbl.Requeue(ctx, RequeueReq{
			ItemIDHash:     le.ItemIDHash,
			LeaseToken:     le.LeaseToken,
			NewAtMS:        now,
			ReplacePayload: true,
			Payload:        bytes.Repeat([]byte("X"), 8<<10),
		}); !errors.Is(err, ErrArenaFull) {
			t.Fatalf("expected ErrArenaFull on oversized Requeue payload, got %v", err)
		}

		// Same-class Requeue(ReplacePayload) inside a 1-chunk arena SUCCEEDS by reusing old chunk space!
		if err := tbl.Requeue(ctx, RequeueReq{
			ItemIDHash:     le.ItemIDHash,
			LeaseToken:     le.LeaseToken,
			NewAtMS:        now,
			ReplacePayload: true,
			Payload:        []byte("replaced-in-1-chunk"),
		}); err != nil {
			t.Fatalf("Requeue(ReplacePayload) in 1-chunk arena failed: %v", err)
		}
		clm2, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrA, MaxItems: 1})
		if err != nil || len(clm2.Items) != 1 || string(clm2.Items[0].Payload) != "replaced-in-1-chunk" {
			t.Fatalf("expected replaced payload, got %+v err=%v", clm2.Items, err)
		}

		// Requeue(NewPointer) onto a canceled target pointer MUST NOT resurrect!
		if err := tbl.CancelPointer(ctx, ptrB); err != nil {
			t.Fatalf("CancelPointer(ptrB): %v", err)
		}
		if err := tbl.Requeue(ctx, RequeueReq{
			ItemIDHash: clm2.Items[0].ItemIDHash,
			LeaseToken: clm2.Items[0].LeaseToken,
			NewAtMS:    now,
			NewPointer: &ptrB,
		}); err != nil {
			t.Fatalf("Requeue onto canceled ptrB: %v", err)
		}
		if tbl.Stats().BacklogSize != 0 || tbl.Stats().InProgCount != 0 {
			t.Fatalf("Requeue(NewPointer) resurrected item onto canceled pointer: %+v", tbl.Stats())
		}
	})

	t.Run("restore_checkpoint_arena_full_does_not_advance_watermarks", func(t *testing.T) {
		src, _, clk, _, _ := newTestTable(t)
		ptr := makePtr(6, 0, 6004)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 4)
		for i := 0; i < 2; i++ {
			if _, err := src.Enqueue(ctx, EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("ck-%d", i)), GroupID: gid, AtMS: now, Payload: []byte("p"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		ckpt, wrote, err := src.SpillAndCheckpoint(ctx, src.Stats().AppliedLSN)
		if err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
		}

		dst, _, _, _, _ := newTestTable(t, func(o *TableOptions) {
			o.Cold = nil
			o.ArenaMaxBytes = 4 << 10 // only 1 chunk -> cannot fit 2 items
		})
		if err := dst.RestoreFromCheckpoint(ckpt); !errors.Is(err, ErrArenaFull) {
			t.Fatalf("expected ErrArenaFull on RestoreFromCheckpoint, got %v", err)
		}
		st := dst.Stats()
		if st.CheckpointLSN != 0 || st.AppliedLSN != 0 || st.CommittedLSN != 0 || st.PersistedCommitLSN != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("failed RestoreFromCheckpoint advanced watermarks or leaked chunks: %+v", st)
		}
	})
}

// ============================================================================
// P1 #7: Max payload (3 MiB) + max ConstraintKeys (65,535 B) spill to cold
//        + >5 MiB multi-block 0x13 checkpoint + ReclaimWAL + crash/recover
//        + ClaimBatch wire-cap batching!
// ============================================================================

func TestP1_7_MaxPayloadSpillAndMultiBlockCheckpointReclaim(t *testing.T) {
	ctx := context.Background()
	env := openRealP1Env(t, 1009, func(o *coldqueue.Options) {
		o.PromoteThresholdBytes = 64 << 10
		o.MaxStagingBytes = 256 << 10
	}, func(o *ShardOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	ptr := makePtr(7, 0, 7001)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// 1. Oversized Payload (> 3 MiB) and oversized ConstraintKeys (> 65535 B) MUST be rejected.
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr, ItemID: []byte("too-big-pl"), GroupID: gid, AtMS: now,
		Payload: make([]byte, MaxItemPayloadBytes+1),
	}); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("expected ErrInvalidArg for >MaxItemPayloadBytes, got %v", err)
	}
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr, ItemID: []byte("too-big-ck"), GroupID: gid, AtMS: now,
		ConstraintKeys: make([]byte, MaxConstraintKeysBytes+1),
		Payload:        []byte("x"),
	}); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("expected ErrInvalidArg for >MaxConstraintKeysBytes, got %v", err)
	}

	// 2. Enqueue 3 items at MAXIMUM size (3 MiB payload + 65,535 B ConstraintKeys):
	//    2 stay hot (~6.1 MiB -> triggers >5 MiB multi-block 0x13 checkpoint!),
	//    1 spills to cold (fits cleanly in dedicated 0x10 4 MiB block!).
	maxCK := bytes.Repeat([]byte{0x5A}, MaxConstraintKeysBytes)
	pl1 := bytes.Repeat([]byte{0x11}, MaxItemPayloadBytes)
	pl2 := bytes.Repeat([]byte{0x22}, MaxItemPayloadBytes)
	pl3 := bytes.Repeat([]byte{0x33}, MaxItemPayloadBytes)
	payloads := [][]byte{pl1, pl2, pl3}

	for i, pl := range payloads {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer:        ptr,
			ItemID:         []byte(fmt.Sprintf("max-%d", i+1)),
			GroupID:        gid,
			AtMS:           now + int64((i+1)*10),
			ConstraintKeys: maxCK,
			Payload:        pl,
		}); err != nil {
			t.Fatalf("Enqueue max-%d: %v", i+1, err)
		}
	}
	if tbl.Stats().ColdItemCount != 1 || tbl.Stats().HotItemCount != 2 {
		t.Fatalf("expected 2 hot + 1 cold max-size items, got %+v", tbl.Stats())
	}

	// 3. FlushAndCheckpoint (> 6 MiB multi-block 0x13 checkpoint!) + ReclaimWAL.
	ckptLSN, err := env.sh.FlushAndCheckpoint(ctx)
	if err != nil || ckptLSN == 0 {
		t.Fatalf("FlushAndCheckpoint(>5 MiB): lsn=%d err=%v", ckptLSN, err)
	}
	if err := env.sh.ReclaimWAL(ctx); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}

	// 4. Abrupt power loss + reopen -> verify ALL 3 items byte-for-byte!
	env.crashAndReopen(ctx)
	tbl = env.sh.Table()
	env.clk.Advance(time.Second)

	// ClaimBatch with huge MaxItems on large payloads succeeds cleanly (capped by wire budget).
	var claimed []ClaimedItem
	for len(claimed) < 3 {
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 10})
		if err != nil {
			t.Fatalf("ClaimBatch max-size: %v", err)
		}
		if len(resp.Items) == 0 {
			t.Fatalf("lost max-size item after multi-block checkpoint recovery: got %d/3", len(claimed))
		}
		for _, it := range resp.Items {
			claimed = append(claimed, it)
			if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("Ack max-size: %v", err)
			}
		}
	}
	for i, it := range claimed {
		wantID := fmt.Sprintf("max-%d", i+1)
		if string(it.ItemID) != wantID {
			t.Fatalf("item[%d] ID=%s, want %s", i, string(it.ItemID), wantID)
		}
		if !bytes.Equal(it.ConstraintKeys, maxCK) {
			t.Fatalf("item[%d] ConstraintKeys mismatch (len=%d)", i, len(it.ConstraintKeys))
		}
		if !bytes.Equal(it.Payload, payloads[i]) {
			t.Fatalf("item[%d] Payload mismatch (len=%d)", i, len(it.Payload))
		}
	}

	// Final checkpoint & reclaim -> verify 0 leaked hot chunks and 0 live cold items!
	if err := env.sh.ReclaimWAL(ctx); err != nil {
		t.Fatalf("final ReclaimWAL: %v", err)
	}
	st := tbl.Stats()
	if st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
		t.Fatalf("non-zero queue state at quiescence: %+v", st)
	}
	if cs := env.cold.Stats(); cs.LiveItems != 0 {
		t.Fatalf("non-zero cold LiveItems at quiescence: %+v", cs)
	}
}

// ============================================================================
// P1 #8: ConfirmLease / ExtendLease vs Scavenge (BOTH WAL orders via hook),
//        and Fresh ParkBucket vs expired ClaimBatch / UnparkExpired (BOTH WAL
//        orders via hook)!
// ============================================================================

func TestP1_8_RenewalVsScavenge_And_FreshParkVsExpiredUnparkClaim(t *testing.T) {
	ctx := context.Background()

	t.Run("confirm_lease_before_scavenge_fences_stale_scavenge_even_with_same_expiry", func(t *testing.T) {
		env := openRealP1Env(t, 1010, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(8, 0, 8001)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr, ItemID: []byte("prov-1"), GroupID: gid, AtMS: now, Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		clm, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer: ptr, MaxItems: 1, Provisional: true, LeaseTTLMS: 1000, ClientID: "w1",
		})
		if err != nil || len(clm.Items) != 1 {
			t.Fatalf("ClaimBatch: %v", err)
		}
		le := clm.Items[0]

		// Advance clock to expiry; Scavenge detects provisional expiry and pauses
		// at queue.scavenge.before_stage where ConfirmLease commits FIRST!
		env.clk.Advance(1000 * time.Millisecond)
		var hookFired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.scavenge.before_stage" && hookFired.CompareAndSwap(false, true) {
				if err := tbl.ConfirmLease(ctx, ConfirmLeaseReq{
					ItemIDHash: le.ItemIDHash,
					LeaseToken: le.LeaseToken,
					LeaseTTLMS: 5000,
					ClientID:   "w1",
				}); err != nil {
					t.Errorf("ConfirmLease during scavenge.before_stage: %v", err)
				}
			}
		})
		scavResp, err := tbl.Scavenge(ctx, ScavengeReq{MaxItems: 10})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("Scavenge: %v", err)
		}
		if !hookFired.Load() {
			t.Fatalf("expected scavenge hook to fire")
		}
		if scavResp.Requeued != 0 || scavResp.ProvisionalRequeued != 0 {
			t.Fatalf("stale Scavenge evicted confirmed lease! resp=%+v", scavResp)
		}
		// Lease MUST still be active & confirmed, and AckLease MUST succeed!
		if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: le.ItemIDHash, LeaseToken: le.LeaseToken}); err != nil {
			t.Fatalf("AckLease after fenced Scavenge: %v", err)
		}
	})

	t.Run("scavenge_before_confirm_rejects_stale_confirm", func(t *testing.T) {
		env := openRealP1Env(t, 1011, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(8, 0, 8002)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr, ItemID: []byte("prov-2"), GroupID: gid, AtMS: now, Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		clm, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer: ptr, MaxItems: 1, Provisional: true, LeaseTTLMS: 1000, ClientID: "w1",
		})
		if err != nil || len(clm.Items) != 1 {
			t.Fatalf("ClaimBatch: %v", err)
		}
		le := clm.Items[0]

		env.clk.Advance(1500 * time.Millisecond)
		scavResp, err := tbl.Scavenge(ctx, ScavengeReq{MaxItems: 10})
		if err != nil || scavResp.ProvisionalRequeued != 1 {
			t.Fatalf("Scavenge: resp=%+v err=%v", scavResp, err)
		}
		if err := tbl.ConfirmLease(ctx, ConfirmLeaseReq{
			ItemIDHash: le.ItemIDHash,
			LeaseToken: le.LeaseToken,
			LeaseTTLMS: 5000,
			ClientID:   "w1",
		}); !errors.Is(err, ErrInvalidLease) {
			t.Fatalf("expected ErrInvalidLease after Scavenge won, got %v", err)
		}
	})

	t.Run("fresh_park_before_expired_claim_unpark_preserves_fresh_park", func(t *testing.T) {
		env := openRealP1Env(t, 1012, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(8, 0, 8003)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 3)

		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr, ItemID: []byte("parked-1"), GroupID: gid, AtMS: now, Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if err := tbl.ParkBucket(ctx, ParkBucketReq{Pointer: ptr, TTLMS: 1000}); err != nil {
			t.Fatalf("ParkBucket initial: %v", err)
		}

		// Advance clock past initial park (1000ms). ClaimBatch observes expired park,
		// builds [OpUnparkBucket(ConditionalOnExpiry:true, NowMS:now+1000), OpClaim],
		// and pauses at queue.claim.before_stage while a FRESH ParkBucket(+4000ms) commits!
		env.clk.Advance(1000 * time.Millisecond)
		freshWake := env.clk.NowMS() + 4000
		var hookFired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.claim.before_stage" && hookFired.CompareAndSwap(false, true) {
				if err := tbl.ParkBucket(ctx, ParkBucketReq{Pointer: ptr, WakeAtMS: freshWake}); err != nil {
					t.Errorf("fresh ParkBucket during claim.before_stage: %v", err)
				}
			}
		})
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if !hookFired.Load() {
			t.Fatalf("expected claim.before_stage hook to fire")
		}
		if len(resp.Items) != 0 || !resp.Parked || resp.WakeAtMS != freshWake {
			t.Fatalf("expired ClaimBatch wiped out fresh ParkBucket! resp=%+v want Parked=true WakeAtMS=%d", resp, freshWake)
		}

		// Also verify UnparkExpired with stale nowMS does NOT wipe out the fresh park!
		if _, err := tbl.UnparkExpired(ctx, env.clk.NowMS()); err != nil {
			t.Fatalf("UnparkExpired: %v", err)
		}
		resp2, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp2.Items) != 0 || !resp2.Parked || resp2.WakeAtMS != freshWake {
			t.Fatalf("fresh park did not survive: resp2=%+v err=%v", resp2, err)
		}

		// Once clock reaches freshWake, ClaimBatch succeeds cleanly!
		env.clk.Advance(4000 * time.Millisecond)
		resp3, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp3.Items) != 1 || string(resp3.Items[0].ItemID) != "parked-1" {
			t.Fatalf("ClaimBatch after freshWake: resp=%+v err=%v", resp3, err)
		}
	})

	t.Run("expired_claim_before_fresh_park_claims_then_parks", func(t *testing.T) {
		env := openRealP1Env(t, 1013, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(8, 0, 8004)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 4)

		for i := 1; i <= 2; i++ {
			if _, err := tbl.Enqueue(ctx, EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("pk2-%d", i)), GroupID: gid, AtMS: now + int64(i), Payload: []byte("p"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		if err := tbl.ParkBucket(ctx, ParkBucketReq{Pointer: ptr, TTLMS: 1000}); err != nil {
			t.Fatalf("ParkBucket: %v", err)
		}
		env.clk.Advance(1000 * time.Millisecond)

		// Order 2: ClaimBatch(1) commits first -> claims pk2-1, then fresh ParkBucket parks pk2-2.
		resp1, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp1.Items) != 1 || string(resp1.Items[0].ItemID) != "pk2-1" {
			t.Fatalf("ClaimBatch first: %+v err=%v", resp1, err)
		}
		if err := tbl.ParkBucket(ctx, ParkBucketReq{Pointer: ptr, TTLMS: 4000}); err != nil {
			t.Fatalf("fresh ParkBucket second: %v", err)
		}
		resp2, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp2.Items) != 0 || !resp2.Parked {
			t.Fatalf("expected pointer parked for pk2-2: resp=%+v err=%v", resp2, err)
		}
	})
}

// ============================================================================
// P1 #9: Out-of-order cold spill exact order (10, 30, 50, 40, 45, 35) on REAL
//        ODirectFIFOWheelStore with K_hot=1 -> exact claim order
//        [10, 30, 35, 40, 45, 50], plus retry counters surviving spill & crash!
// ============================================================================

func TestP1_9_OutOfOrderColdSpillExactOrder_10_30_50_40_45_35_AndRetryCounters(t *testing.T) {
	ctx := context.Background()
	env := openRealP1Env(t, 1014, nil, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	ptr := makePtr(9, 0, 9001)
	base := env.clk.NowMS()
	gid := makeGroupIDWithTS(base, 1)

	// 1. Enqueue in exact out-of-order sequence: 10, 30, 50, 40, 45, 35.
	offsets := []int64{10, 30, 50, 40, 45, 35}
	for _, off := range offsets {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("at-%02d", off)),
			GroupID: gid,
			AtMS:    base + off,
			Payload: []byte(fmt.Sprintf("p-%02d", off)),
		}); err != nil {
			t.Fatalf("Enqueue at-%02d: %v", off, err)
		}
	}
	if tbl.Stats().ColdItemCount == 0 {
		t.Fatalf("expected out-of-order items spilled to cold with K_hot=1")
	}

	// 2. Also create retry counters on at-10 (provisional expiry + confirmed scavenge),
	//    requeue it at base+10, push it to cold via an earlier sentinel at base+5,
	//    checkpoint, crash, and reopen!
	env.clk.Advance(10 * time.Millisecond)
	cProv, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
		Pointer: ptr, MaxItems: 1, Provisional: true, LeaseTTLMS: 100, ClientID: "c1",
	})
	if err != nil || len(cProv.Items) != 1 || string(cProv.Items[0].ItemID) != "at-10" {
		t.Fatalf("Claim provisional at-10: %+v err=%v", cProv.Items, err)
	}
	env.clk.Advance(200 * time.Millisecond)
	if sc, err := tbl.Scavenge(ctx, ScavengeReq{MaxItems: 10}); err != nil || sc.ProvisionalRequeued != 1 {
		t.Fatalf("provisional Scavenge: %+v err=%v", sc, err)
	}

	// Claim confirmed, expire, and scavenge -> ScavengeCount=1, Attempt=1; then requeue back to base+10.
	cConf, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
		Pointer: ptr, MaxItems: 1, Provisional: false, LeaseTTLMS: 100, ClientID: "c2",
	})
	if err != nil || len(cConf.Items) != 1 || string(cConf.Items[0].ItemID) != "at-10" {
		t.Fatalf("Claim confirmed at-10: %+v err=%v", cConf.Items, err)
	}
	if cConf.Items[0].ProvisionalExpiries != 1 || cConf.Items[0].Attempt != 0 || cConf.Items[0].ScavengeCount != 0 {
		t.Fatalf("unexpected counters after provisional scavenge: %+v", cConf.Items[0])
	}
	env.clk.Advance(200 * time.Millisecond)
	if sc, err := tbl.Scavenge(ctx, ScavengeReq{MaxItems: 10}); err != nil || sc.ConfirmedRequeued != 1 {
		t.Fatalf("confirmed Scavenge: %+v err=%v", sc, err)
	}
	// Claim at-10 and requeue it back to base+10 (Attempt becomes 2, ScavengeCount=1, ProvisionalExpiries=1).
	env.clk.Advance(time.Second)
	cRe, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(cRe.Items) != 1 {
		t.Fatalf("Claim for requeue: %+v err=%v", cRe.Items, err)
	}
	// Note: since clock advanced past all items, find at-10 if another item came earlier;
	// at-10's scavenged AtMS was base+410 > base+50, so let's verify retry counters on a
	// dedicated pointer for clean isolation of both exact order AND retry persistence!
	if err := tbl.UnclaimAndPark(ctx, UnclaimAndParkReq{
		Pointer: ptr,
		Items:   []AckLeaseReq{{ItemIDHash: cRe.Items[0].ItemIDHash, LeaseToken: cRe.Items[0].LeaseToken}},
	}); err != nil {
		t.Fatalf("UnclaimAndPark: %v", err)
	}

	// Fresh isolated pointer for exact [10, 30, 50, 40, 45, 35] -> [10, 30, 35, 40, 45, 50] test!
	ptrOrd := makePtr(9, 0, 9002)
	baseOrd := env.clk.NowMS()
	for _, off := range offsets {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptrOrd,
			ItemID:  []byte(fmt.Sprintf("ord-%02d", off)),
			GroupID: gid,
			AtMS:    baseOrd + off,
			Payload: []byte(fmt.Sprintf("v-%02d", off)),
		}); err != nil {
			t.Fatalf("Enqueue ord-%02d: %v", off, err)
		}
	}

	// Dedicated pointer for retry counter cold-spill + crash persistence:
	ptrRetry := makePtr(9, 0, 9003)
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptrRetry, ItemID: []byte("retry-job"), GroupID: gid, AtMS: baseOrd + 10, Payload: []byte("rj"),
	}); err != nil {
		t.Fatalf("Enqueue retry-job: %v", err)
	}
	env.clk.Advance(50 * time.Millisecond)
	rc1, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrRetry, MaxItems: 1, Provisional: true, LeaseTTLMS: 50, ClientID: "r1"})
	if err != nil || len(rc1.Items) != 1 {
		t.Fatalf("Claim retry-job prov: %v", err)
	}
	env.clk.Advance(100 * time.Millisecond)
	if sc, err := tbl.Scavenge(ctx, ScavengeReq{MaxItems: 10}); err != nil || sc.ProvisionalRequeued != 1 {
		t.Fatalf("Scavenge retry-job prov: %+v err=%v", sc, err)
	}
	rc2, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrRetry, MaxItems: 1, Provisional: false, LeaseTTLMS: 50, ClientID: "r2"})
	if err != nil || len(rc2.Items) != 1 {
		t.Fatalf("Claim retry-job conf: %v", err)
	}
	env.clk.Advance(100 * time.Millisecond)
	if sc, err := tbl.Scavenge(ctx, ScavengeReq{MaxItems: 10}); err != nil || sc.ConfirmedRequeued != 1 {
		t.Fatalf("Scavenge retry-job conf: %+v err=%v", sc, err)
	}
	// Push retry-job to cold by enqueuing an earlier item on ptrRetry (with K_hot=1)!
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptrRetry, ItemID: []byte("retry-earlier"), GroupID: gid, AtMS: baseOrd, Payload: []byte("e"),
	}); err != nil {
		t.Fatalf("Enqueue retry-earlier: %v", err)
	}

	// Checkpoint, abrupt power loss, reopen!
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	env.crashAndReopen(ctx)
	tbl = env.sh.Table()
	env.clk.Advance(time.Second)

	// Verify EXACT non-decreasing claim order on ptrOrd: 10, 30, 35, 40, 45, 50!
	wantOrd := []int64{10, 30, 35, 40, 45, 50}
	var gotOrd []int64
	for len(gotOrd) < len(wantOrd) {
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrOrd, MaxItems: 1})
		if err != nil {
			t.Fatalf("ClaimBatch ptrOrd: %v", err)
		}
		if len(resp.Items) != 1 {
			t.Fatalf("expected item on ptrOrd, got %d (collected %v)", len(resp.Items), gotOrd)
		}
		it := resp.Items[0]
		gotOrd = append(gotOrd, it.AtMS-baseOrd)
		if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
			t.Fatalf("Ack ptrOrd: %v", err)
		}
	}
	for i := range wantOrd {
		if gotOrd[i] != wantOrd[i] {
			t.Fatalf("out-of-order cold spill claim order mismatch: got %v, want %v", gotOrd, wantOrd)
		}
	}

	// Verify retry counters on ptrRetry survived cold spill AND crash recovery!
	var foundRetry *ClaimedItem
	for i := 0; i < 2; i++ {
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrRetry, MaxItems: 1})
		if err != nil || len(resp.Items) != 1 {
			t.Fatalf("ClaimBatch ptrRetry[%d]: items=%d err=%v", i, len(resp.Items), err)
		}
		it := resp.Items[0]
		if string(it.ItemID) == "retry-job" {
			cp := it
			foundRetry = &cp
		}
		if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
			t.Fatalf("Ack ptrRetry: %v", err)
		}
	}
	if foundRetry == nil {
		t.Fatalf("retry-job lost after cold spill + crash recovery")
	}
	if foundRetry.Attempt != 1 || foundRetry.ScavengeCount != 1 || foundRetry.ProvisionalExpiries != 1 {
		t.Fatalf("retry counters did not survive cold spill + crash: Attempt=%d ScavengeCount=%d ProvisionalExpiries=%d (want 1/1/1)",
			foundRetry.Attempt, foundRetry.ScavengeCount, foundRetry.ProvisionalExpiries)
	}
}
