package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// ============================================================================
// Failed ClaimBatch after cold refill + concurrent checkpoint/cancel
// during queue.pop.after_detach MUST preserve all checkpointed jobs on
// abrupt power loss and NEVER double-decrement cold block liveItems.
// ============================================================================

func TestFailedClaimAfterRefillPreservesCheckpointedJobsOnPowerLoss(t *testing.T) {
	ctx := context.Background()
	env := openRealEnv(t, 1001, nil, func(o *ShardOptions) {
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
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("p1-1-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*10),
			Payload: []byte(fmt.Sprintf("payload-%d", i)),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	tbl.DrainAsyncSpills()
	if tbl.Stats().ColdItemCount != 4 {
		t.Fatalf("expected 4 cold items, got %d", tbl.Stats().ColdItemCount)
	}
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("initial FlushAndCheckpoint: %v", err)
	}

	// Claim and ack item 1 so HeadWindow is empty and next ClaimBatch MUST refill from cold.
	env.clk.Advance(time.Second)
	c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w1"})
	if err != nil || len(c1.Items) != 1 || string(c1.Items[0].ItemID) != "p1-1-1" {
		t.Fatalf("Claim 1: items=%+v err=%v", c1.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c1.Items[0].ItemIDHash, LeaseToken: c1.Items[0].LeaseToken}); err != nil {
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
				if err := tbl.CancelItem(ctx, queue.CancelItemReq{
					Pointer:    ptr,
					ItemIDHash: queue.HashItemID([]byte("p1-1-2")),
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
				_, _, _, _ = env.sh.Fence()
			}
		}
	})
	defer sim.SetPointHook(nil)

	_, claimErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2, ClientID: "w1"})
	if !errors.Is(claimErr, queue.ErrFenced) {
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
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w2"})
		if err != nil {
			t.Fatalf("ClaimBatch post-crash: %v", err)
		}
		if len(resp.Items) == 0 {
			t.Fatalf("lost items on power loss: got %v, want [p1-1-3 p1-1-4 p1-1-5]", got)
		}
		it := resp.Items[0]
		got = append(got, string(it.ItemID))
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
			t.Fatalf("Ack post-crash: %v", err)
		}
	}
	want := []string{"p1-1-3", "p1-1-4", "p1-1-5"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("post-crash order mismatch: got %v, want %v", got, want)
		}
	}
	if resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5}); err != nil || len(resp.Items) != 0 {
		t.Fatalf("unexpected extra items: %+v err=%v", resp.Items, err)
	}
	st := tbl.Stats()
	if st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
		t.Fatalf("non-zero state at quiescence: %+v", st)
	}
}

// ============================================================================
// Drained cold lane -> re-append new items -> checkpoint -> power loss
// -> recover MUST emit every re-appended item without stale PopOffset
// skipping them or resurrecting drained items.
// ============================================================================

func TestDrainedLaneReappendCheckpointRecover(t *testing.T) {
	ctx := context.Background()
	env := openRealEnv(t, 1003, nil, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	ptr := makePtr(3, 0, 3001)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// batch 1: enqueue 5 items (4 spill to cold) and drain ALL 5 completely!
	for i := 1; i <= 5; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("w1-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*10),
			Payload: []byte("firstBatch"),
		}); err != nil {
			t.Fatalf("Enqueue w1-%d: %v", i, err)
		}
	}
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint %v", err)
	}
	env.clk.Advance(time.Second)
	for i := 0; i < 5; i++ {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp.Items) != 1 {
			t.Fatalf("drain w1 step %d: items=%d err=%v", i, len(resp.Items), err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: resp.Items[0].ItemIDHash, LeaseToken: resp.Items[0].LeaseToken}); err != nil {
			t.Fatalf("ack w1 step %d: %v", i, err)
		}
	}
	if tbl.Stats().BacklogSize != 0 || tbl.Stats().ColdItemCount != 0 {
		t.Fatalf("expected fully drained lane, got %+v", tbl.Stats())
	}

	// batch 2: re-append 5 fresh items to the SAME pointer, checkpoint, power-loss crash, reopen!
	now2 := env.clk.NowMS()
	for i := 1; i <= 5; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("w2-%d", i)),
			GroupID: gid,
			AtMS:    now2 + int64(i*10),
			Payload: []byte(fmt.Sprintf("secondBatch-%d", i)),
		}); err != nil {
			t.Fatalf("Enqueue w2-%d: %v", i, err)
		}
	}
	tbl.DrainAsyncSpills()
	if tbl.Stats().ColdItemCount != 4 {
		t.Fatalf("expected 4 cold items in batch 2, got %d", tbl.Stats().ColdItemCount)
	}
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint %v", err)
	}

	env.crashAndReopen(ctx)
	tbl = env.sh.Table()
	env.clk.Advance(time.Second)

	var got []string
	for len(got) < 5 {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil {
			t.Fatalf("ClaimBatch batch 2 post-crash: %v", err)
		}
		if len(resp.Items) == 0 {
			t.Fatalf("batch 2 items lost after drained-lane reappend recovery: got %v", got)
		}
		it := resp.Items[0]
		got = append(got, string(it.ItemID))
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
			t.Fatalf("Ack %v", err)
		}
	}
	for i := 1; i <= 5; i++ {
		want := fmt.Sprintf("w2-%d", i)
		if got[i-1] != want {
			t.Fatalf("batch 2 item[%d]=%s, want %s (all=%v)", i-1, got[i-1], want, got)
		}
	}
	if resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5}); err != nil || len(resp.Items) != 0 {
		t.Fatalf("drained batch 1 resurrected or extra items present: %+v err=%v", resp.Items, err)
	}
}

// partialErrColdWrapper wraps a real ColdQueueStore and injects an error on a
// targeted PopFIFO call AFTER the underlying store has already popped items,
// deterministically exercising interrupted multi-segment PopFIFO error returns.
type partialErrColdWrapper struct {
	coldqueue.ColdQueueStore
	injectErrOnCall atomic.Int32
	popCalls        atomic.Int32
	injectedErr     error
}

func (w *partialErrColdWrapper) PopFIFO(
	ctx context.Context,
	vshard coldqueue.VShardID,
	ptr coldqueue.PointerHash,
	lane coldqueue.LaneID,
	maxItems int,
	maxBytes int64,
	isCanceled coldqueue.ItemTombstoneCheck,
	dst *[]coldqueue.ColdItem,
) (coldqueue.PopStats, error) {
	call := w.popCalls.Add(1)
	if target := w.injectErrOnCall.Load(); target > 0 && call == target {
		// Pop 1 item cleanly from the real cold store, then return an error as
		// if reading the 2nd segment failed mid-PopFIFO.
		st, err := w.ColdQueueStore.PopFIFO(ctx, vshard, ptr, lane, 1, maxBytes, isCanceled, dst)
		if err != nil {
			return st, err
		}
		return st, w.injectedErr
	}
	return w.ColdQueueStore.PopFIFO(ctx, vshard, ptr, lane, maxItems, maxBytes, isCanceled, dst)
}

func (w *partialErrColdWrapper) ReloadSnapshotFiles(ctx context.Context) error {
	if p, ok := w.ColdQueueStore.(coldqueue.InstallPhasedColdStore); ok {
		return p.ReloadSnapshotFiles(ctx)
	}
	return w.ColdQueueStore.ResetFromSnapshot(ctx)
}

func (w *partialErrColdWrapper) CompleteSnapshotInstall() error {
	if p, ok := w.ColdQueueStore.(coldqueue.InstallPhasedColdStore); ok {
		return p.CompleteSnapshotInstall()
	}
	return nil
}

// ============================================================================
// Interrupted cold refill (cross-lane error AND partial-pop error)
// MUST register every already-popped item in inTransitCold/HeadWindow
// before returning error so subsequent checkpoint + WAL reclaim + crash
// preserves ALL 3 checkpointed jobs with exact backlog.
// ============================================================================

func TestInterruptedColdRefillPreservesPoppedItemsOnPowerLoss(t *testing.T) {
	t.Run("lane0_popped_then_lane1_io_error", func(t *testing.T) {
		ctx := context.Background()
		env := openRealEnv(t, 2101, nil, func(o *ShardOptions) {
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = true
		})
		tbl := env.sh.Table()
		ptr := makePtr(1, 0, 2101)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Enqueue j0 (hot), j2 & j3 (spill to LaneNormal), then j1 & j1b
		// (AtMS < j3, exceeding 2*kHot Priority Flood Guard so j1 & j1b spill
		// to LanePriority, leaving ONLY j0 in HeadWindow).
		for _, spec := range []struct {
			id   string
			at   int64
			body string
		}{
			{"r2-1-j0", now + 5, "payload-0"},
			{"r2-1-j2", now + 30, "payload-2"},
			{"r2-1-j3", now + 40, "payload-3"},
			{"r2-1-j1", now + 20, "payload-1"},
			{"r2-1-j1b", now + 25, "payload-1b"},
		} {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(spec.id),
				GroupID: gid,
				AtMS:    spec.at,
				Payload: []byte(spec.body),
			}); err != nil {
				t.Fatalf("Enqueue(%s): %v", spec.id, err)
			}
		}

		// Claim & ack j0 (MaxItems: 1, no refill triggered since j0 < coldFloorMS)
		// and cancel j1b so HeadWindow is empty and EXACTLY 3 live jobs remain in
		// cold across BOTH lanes: j1 in LanePriority (Lane 0), j2 & j3 in LaneNormal (Lane 1).
		env.clk.Advance(time.Second)
		c0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w0"})
		if err != nil || len(c0.Items) != 1 || string(c0.Items[0].ItemID) != "r2-1-j0" {
			t.Fatalf("Claim j0: items=%+v err=%v", c0.Items, err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: c0.Items[0].ItemIDHash,
			LeaseToken: c0.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("Ack j0: %v", err)
		}
		if err := tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: queue.HashItemID([]byte("r2-1-j1b")),
			GroupID:    gid,
		}); err != nil {
			t.Fatalf("Cancel j1b: %v", err)
		}

		if _, err := tbl.GetItem(ctx, queue.HashItemID([]byte("r2-1-j1b"))); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("expected canceled j1b to return ErrNotFound, got %v", err)
		}
		if st := tbl.Stats(); st.BacklogSize != 4 || st.ColdItemCount != 4 || st.HotItemCount != 0 {
			t.Fatalf("expected 4 physical cold jobs (3 live + 1 lazy-canceled) before refill, got %+v", st)
		}
		if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("initial FlushAndCheckpoint: %v", err)
		}

		ptrHash := ptr.PointerHash()
		if wm0 := env.cold.ColdWatermarkMS(env.shOpts.VShard, ptrHash, coldqueue.LanePriority); wm0 == coldqueue.EmptyWatermarkMS {
			t.Fatalf("expected LanePriority non-empty before refill")
		}
		if wm1 := env.cold.ColdWatermarkMS(env.shOpts.VShard, ptrHash, coldqueue.LaneNormal); wm1 == coldqueue.EmptyWatermarkMS {
			t.Fatalf("expected LaneNormal non-empty before refill")
		}

		// Inject a cold read error immediately after Lane 0's pop detaches j1, so
		// Lane 1's subsequent PopFIFO fails while ClaimBatch is canceled/aborted.
		injectedErr := fmt.Errorf("injected lane1 cold read error: %w", ErrColdIndexDraining)
		var injected atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.pop.after_detach" && injected.CompareAndSwap(false, true) {
				env.coldFS.InjectReadError(injectedErr, 1)
			}
		})
		defer sim.SetPointHook(nil)

		_, claimErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 3, ClientID: "w1"})
		sim.SetPointHook(nil)
		if !errors.Is(claimErr, injectedErr) {
			t.Fatalf("expected injected cold read error from ClaimBatch, got %v", claimErr)
		}
		if !injected.Load() {
			t.Fatalf("expected queue.pop.after_detach hook to fire")
		}

		// Checkpoint + reclaim WAL right after the interrupted refill, then power
		// loss! If j1 had been discarded on Lane 1's error, FlushAndCheckpoint +
		// ReclaimWAL would permanently lose j1.
		if err := env.sh.ReclaimWAL(ctx); err != nil {
			t.Fatalf("ReclaimWAL after interrupted refill: %v", err)
		}
		env.crashAndReopen(ctx)
		tbl = env.sh.Table()

		// the refill pops j1 and skips the canceled j1b in one coldGateMu lock
		// before the injected error, so no canceled item stays in cold.
		if st := tbl.Stats(); st.BacklogSize != 3 || st.HotItemCount != 1 || st.ColdItemCount != 2 || st.InProgCount != 0 {
			t.Fatalf("expected BacklogSize=3 (1 hot + 2 live cold) InProgCount=0 after crash, got %+v", st)
		}
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5, ClientID: "w2"})
		if err != nil {
			t.Fatalf("post-crash ClaimBatch: %v", err)
		}
		if len(clm.Items) != 3 {
			t.Fatalf("expected all 3 jobs preserved after crash, got %d (%+v)", len(clm.Items), clm.Items)
		}
		wantIDs := []string{"r2-1-j1", "r2-1-j2", "r2-1-j3"}
		wantPayloads := []string{"payload-1", "payload-2", "payload-3"}
		for i := range wantIDs {
			if string(clm.Items[i].ItemID) != wantIDs[i] || string(clm.Items[i].Payload) != wantPayloads[i] {
				t.Fatalf("item %d mismatch: got (%s, %s) want (%s, %s)",
					i, clm.Items[i].ItemID, clm.Items[i].Payload, wantIDs[i], wantPayloads[i])
			}
		}
	})

	t.Run("partial_popfifo_error_preserves_popped_item", func(t *testing.T) {
		ctx := context.Background()
		env := openRealEnv(t, 2102, nil, func(o *ShardOptions) {
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = true
		})
		injectedErr := fmt.Errorf("injected mid-popfifo segment error: %w", ErrColdIndexDraining)
		wrap := &partialErrColdWrapper{
			ColdQueueStore: env.cold,
			injectedErr:    injectedErr,
		}
		tbl := env.sh.Table()
		tbl.cold = wrap

		ptr := makePtr(1, 0, 2102)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		// Enqueue 4 items, claim & ack first so 3 items sit in cold LaneNormal.
		for i := 0; i < 4; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("r2-1b-j%d", i)),
				GroupID: gid,
				AtMS:    now + int64((i+1)*10),
				Payload: []byte(fmt.Sprintf("body-%d", i)),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		env.clk.Advance(time.Second)
		c0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w0"})
		if err != nil || len(c0.Items) != 1 || string(c0.Items[0].ItemID) != "r2-1b-j0" {
			t.Fatalf("Claim j0: items=%+v err=%v", c0.Items, err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: c0.Items[0].ItemIDHash,
			LeaseToken: c0.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("Ack j0: %v", err)
		}
		if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint: %v", err)
		}

		// Force PopFIFO call #1 to pop 1 item from cold and still return injectedErr.
		wrap.popCalls.Store(0)
		wrap.injectErrOnCall.Store(1)
		_, claimErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 3, ClientID: "w1"})
		wrap.injectErrOnCall.Store(0)
		if !errors.Is(claimErr, injectedErr) {
			t.Fatalf("expected injected partial-PopFIFO error, got %v", claimErr)
		}
		// The popped item MUST already have been inserted into HeadWindow (1 hot + 2 cold).
		if st := tbl.Stats(); st.BacklogSize != 3 || st.HotItemCount != 1 || st.ColdItemCount != 2 {
			t.Fatalf("expected 1 hot + 2 cold after partial PopFIFO error, got %+v", st)
		}

		// Checkpoint + reclaim WAL + abrupt crash + reopen -> ALL 3 jobs intact!
		if err := env.sh.ReclaimWAL(ctx); err != nil {
			t.Fatalf("ReclaimWAL: %v", err)
		}
		env.crashAndReopen(ctx)
		tbl = env.sh.Table()

		if st := tbl.Stats(); st.BacklogSize != 3 || st.InProgCount != 0 {
			t.Fatalf("expected BacklogSize=3 after crash, got %+v", st)
		}
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5, ClientID: "w2"})
		if err != nil || len(clm.Items) != 3 {
			t.Fatalf("post-crash ClaimBatch: len=%d err=%v", len(clm.Items), err)
		}
		for i := 0; i < 3; i++ {
			wantID := fmt.Sprintf("r2-1b-j%d", i+1)
			if string(clm.Items[i].ItemID) != wantID {
				t.Fatalf("item %d: got %s want %s", i, clm.Items[i].ItemID, wantID)
			}
		}
	})
}

// ============================================================================
// Cold refill honors reserved arena bytes (never steals bytes reserved
// by staged Enqueue), and waitOverlayOutcome surfaces blocked apply
// errors (ErrArenaFull) to callers rather than silent nil.
// ============================================================================

func TestRefillHonorsReservedArenaAndBlockedApplySurfacesError(t *testing.T) {
	ctx := context.Background()

	t.Run("refill_honors_reserved_arena_bytes", func(t *testing.T) {
		// Exactly two Class-0 chunks.
		oneChunk := int64(arenaClassSizes[0])
		env := openRealEnv(t, 2501, nil, func(o *ShardOptions) {
			o.ArenaMaxBytes = 2 * oneChunk
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = true
		})
		tbl := env.sh.Table()
		ptr := makePtr(1, 0, 2501)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Enqueue item 1 (stays hot: 4 KiB allocated) and item 2 (spills to cold
		// after occupying 4 KiB temporarily, leaving 4 KiB allocated + 1 cold).
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("r2-5-hot1"),
			GroupID: gid,
			AtMS:    now + 10,
			Payload: []byte("hot-1"),
		}); err != nil {
			t.Fatalf("Enqueue hot1: %v", err)
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("r2-5-cold1"),
			GroupID: gid,
			AtMS:    now + 20,
			Payload: []byte("cold-1"),
		}); err != nil {
			t.Fatalf("Enqueue cold1: %v", err)
		}
		if st := tbl.Stats(); st.HotItemCount != 1 || st.ColdItemCount != 1 || tbl.arena.AllocatedBytes() != oneChunk {
			t.Fatalf("unexpected pre-stage state: stats=%+v alloc=%d", st, tbl.arena.AllocatedBytes())
		}

		// Switch shard to test stage-only mode so the next Enqueue stages & keeps its
		// 1-chunk arena reservation BEFORE committing (1 chunk allocated + 1 chunk reserved).
		setTestStageOnly(env.sh, true)
		defer setTestStageOnly(env.sh, false)
		stagedResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("r2-5-staged2"),
			GroupID: gid,
			AtMS:    now + 30,
			Payload: []byte("staged-2"),
		})
		if err != nil {
			t.Fatalf("staged Enqueue: %v", err)
		}
		if tbl.arena.ReservedBytes() != oneChunk {
			t.Fatalf("expected %d bytes reserved by staged Enqueue, got %d", oneChunk, tbl.arena.ReservedBytes())
		}

		// Trigger cold refill while the 1-chunk reservation is active: refill MUST
		// NOT steal the reserved chunk!
		if err := tbl.refillPointerFromCold(ctx, ptr, 2, 1); err != nil {
			t.Fatalf("refillPointerFromCold: %v", err)
		}
		if st := tbl.Stats(); st.HotItemCount != 1 || st.ColdItemCount != 1 || tbl.arena.AllocatedBytes() != oneChunk {
			t.Fatalf("refill stole reserved arena bytes! stats=%+v alloc=%d reserved=%d",
				st, tbl.arena.AllocatedBytes(), tbl.arena.ReservedBytes())
		}

		// Commit the staged Enqueue: MUST succeed cleanly using its own 4 KiB reservation!
		env.sh.AdvanceCommit(stagedResp.LSN)
		if err := tbl.Apply(stagedResp.LSN); err != nil {
			t.Fatalf("Apply staged Enqueue failed: %v", err)
		}
		if tbl.LastApplyError() != nil {
			t.Fatalf("unexpected LastApplyError: %v", tbl.LastApplyError())
		}
		if st := tbl.Stats(); st.HotItemCount != 2 || st.ColdItemCount != 1 || tbl.arena.ReservedBytes() != 0 {
			t.Fatalf("expected 2 hot + 1 cold + 0 reserved after commit, got %+v reserved=%d",
				st, tbl.arena.ReservedBytes())
		}
	})

	t.Run("blocked_apply_surfaces_error_via_waitOverlayOutcome", func(t *testing.T) {
		// 1 Class-0 chunk max.
		clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
		ll := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			Log:           ll,
			Clock:         clk,
			ArenaMaxBytes: int64(arenaClassSizes[0]),
			PoisonOnFree:  true,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		ll.BindTable(tbl)

		ptr := makePtr(1, 0, 2502)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		// Fill the single 4 KiB chunk.
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("fill-1"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("a"),
		}); err != nil {
			t.Fatalf("Enqueue fill-1: %v", err)
		}

		// Inject a committed replicated Enqueue at LSN 2 that blocks on ErrArenaFull.
		nextLSN := tbl.lastLSN.Load() + 1
		ll.SetBaseLSN(nextLSN)
		replPayload := AppendMutations(nil, []Mutation{{
			Op:         OpEnqueue,
			Pointer:    ptr,
			GroupID:    gid,
			ItemIDHash: queue.HashItemID([]byte("blocked-repl")),
			ItemID:     []byte("blocked-repl"),
			AtMS:       now + 1,
			NowMS:      now,
			Payload:    []byte("b"),
		}})
		if err := tbl.AddReplicated(nextLSN, replPayload); err != nil {
			t.Fatalf("AddReplicated: %v", err)
		}
		tbl.AdvanceCommit(nextLSN)
		if !errors.Is(tbl.LastApplyError(), queue.ErrArenaFull) {
			t.Fatalf("expected LastApplyError=ErrArenaFull, got %v", tbl.LastApplyError())
		}

		// callers whose records commit behind the blocked head get outcome
		// unknown, never a silent nil or 0 claimed jobs.
		if err := tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: queue.HashItemID([]byte("fill-1")),
			GroupID:    gid,
		}); !postCommitUnknownWith(err, queue.ErrArenaFull) {
			t.Fatalf("expected CancelItem behind blocked apply to return outcome unknown, got %v", err)
		}
		if _, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: 1,
			ClientID: "w1",
		}); !postCommitUnknownWith(err, queue.ErrArenaFull) {
			t.Fatalf("expected ClaimBatch behind blocked apply to return outcome unknown, got %v", err)
		}
	})
}

// ============================================================================
// ClaimBatch with six 3 MiB cold jobs under 16 MiB refill cap completes
// promptly without hanging on t.cmu and drains all 6 jobs cleanly.
// ============================================================================

func TestClaimBatchWithSix3MiBColdJobsUnder16MiBCapCompletesPromptly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := openRealEnv(t, 2601, func(co *coldqueue.Options) {
		co.MaxStagingBytes = 32 << 20
	}, func(so *ShardOptions) {
		so.MaxKHot = 1
		so.MinKHot = 1
		so.AutoPersist = true
		so.OverlayBytes = 64 << 20
		so.MaxHotDRAMBytes = 256 << 20
	})
	tbl := env.sh.Table()
	ptr := makePtr(1, 0, 2601)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Enqueue 1 tiny sentinel job so all six 3 MiB jobs spill directly into cold.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("r2-6-sentinel"),
		GroupID: gid,
		AtMS:    now,
		Payload: []byte("tiny"),
	}); err != nil {
		t.Fatalf("Enqueue sentinel: %v", err)
	}

	const numBig = 6
	for i := 0; i < numBig; i++ {
		pl := bytes.Repeat([]byte{byte('A' + i)}, queue.MaxItemPayloadBytes)
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("r2-6-big-%d", i)),
			GroupID: gid,
			AtMS:    now + int64((i+1)*10),
			Payload: pl,
		}); err != nil {
			t.Fatalf("Enqueue big %d: %v", i, err)
		}
	}

	// Claim & ack sentinel so HeadWindow is empty and all 6 x 3 MiB jobs are in cold.
	env.clk.Advance(time.Second)
	cs, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "ws"})
	if err != nil || len(cs.Items) != 1 || string(cs.Items[0].ItemID) != "r2-6-sentinel" {
		t.Fatalf("Claim sentinel: items=%+v err=%v", cs.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: cs.Items[0].ItemIDHash,
		LeaseToken: cs.Items[0].LeaseToken,
	}); err != nil {
		t.Fatalf("Ack sentinel: %v", err)
	}

	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if st := tbl.Stats(); st.ColdItemCount != numBig || st.HotItemCount != 0 {
		t.Fatalf("expected 6 cold 3 MiB jobs, got %+v", st)
	}

	// Drain all 6 jobs via ClaimBatch(MaxItems: 6) and verify exact order + payload.
	var gotIDs []string
	for len(gotIDs) < numBig {
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: numBig,
			ClientID: "wb",
		})
		if err != nil {
			t.Fatalf("ClaimBatch (drained %d/%d): %v", len(gotIDs), numBig, err)
		}
		if len(clm.Items) == 0 {
			t.Fatalf("ClaimBatch returned 0 items with %d/%d drained (stats=%+v)", len(gotIDs), numBig, tbl.Stats())
		}
		for _, it := range clm.Items {
			idx := len(gotIDs)
			wantID := fmt.Sprintf("r2-6-big-%d", idx)
			if string(it.ItemID) != wantID {
				t.Fatalf("item %d: got %s want %s", idx, it.ItemID, wantID)
			}
			if len(it.Payload) != queue.MaxItemPayloadBytes || it.Payload[0] != byte('A'+idx) || it.Payload[queue.MaxItemPayloadBytes-1] != byte('A'+idx) {
				t.Fatalf("item %d payload corrupt: len=%d first=%x", idx, len(it.Payload), it.Payload[0])
			}
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}); err != nil {
				t.Fatalf("AckLease %s: %v", it.ItemID, err)
			}
			gotIDs = append(gotIDs, string(it.ItemID))
		}
	}

	if st := tbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 0 || st.ColdItemCount != 0 {
		t.Fatalf("expected completely drained queue, got %+v", st)
	}
}

func TestRefillNormPoppedMaxAtMSNoTOCTOUOutOfOrder(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coldFS := sim.NewSimFS(sim.NewRand(1101))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:  1,
		Log:     log,
		Clock:   clk,
		Cold:    cold,
		MaxKHot: 1,
		MinKHot: 1,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	base := clk.NowMS()
	ptr := perfTestPtr(1, 1, 1, 77, 77)
	gid := makeGroupIDWithTS(base, 1)

	// Seed monotonic items: 900 stays hot, 1000 and 2000 spill into LaneNormal.
	for _, tc := range []struct {
		id   string
		atMS int64
	}{
		{"item-900", base + 900},
		{"item-1000", base + 1000},
		{"item-2000", base + 2000},
	} {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(tc.id),
			AtMS:    tc.atMS,
			Payload: []byte(tc.id),
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", tc.id, err)
		}
	}

	// Advance clock so all items are due. Claim & ack 900 (no refill needed
	// since 900 < coldFloorMS=1000 and MaxItems=1), leaving HeadWindow empty
	// and LaneNormal = [1000, 2000].
	clk.Advance(5 * time.Second)
	c0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(c0.Items) != 1 || string(c0.Items[0].ItemID) != "item-900" {
		t.Fatalf("initial ClaimBatch: items=%+v err=%v", c0.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c0.Items[0].ItemIDHash, LeaseToken: c0.Items[0].LeaseToken}); err != nil {
		t.Fatalf("AckLease 900: %v", err)
	}

	// Hook G1's first queue.pop.after_detach (after G1 pops 1000 with
	// normPoppedMax=1000, newWM1=2000). Inside the hook, G2 drains 1000 & 2000
	// so LaneNormal empties, spills earlier 500 & 600 into LaneNormal, and
	// leaves 700 in hot HeadWindow.
	var hookFired atomic.Bool
	var hookErr atomic.Value
	sim.SetPointHook(func(point string) {
		if point == "queue.pop.after_detach" && hookFired.CompareAndSwap(false, true) {
			// G2 claims & acks 1000 (from inTransitCold) and 2000 (draining LaneNormal).
			for _, want := range []string{"item-1000", "item-2000"} {
				cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
				if err != nil || len(cl.Items) != 1 || string(cl.Items[0].ItemID) != want {
					hookErr.Store(fmt.Errorf("G2 drain %s: items=%+v err=%v", want, cl.Items, err))
					return
				}
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken}); err != nil {
					hookErr.Store(fmt.Errorf("G2 ack %s: %w", want, err))
					return
				}
			}
			// Now LaneNormal is completely empty. Enqueue 400 (hot), 500 & 600
			// (spilled into fresh LaneNormal), claim & ack 400, and enqueue 700
			// into hot HeadWindow so hot=[700] and LaneNormal=[500, 600].
			for _, tc := range []struct {
				id   string
				atMS int64
			}{
				{"item-400", base + 400},
				{"item-500", base + 500},
				{"item-600", base + 600},
			} {
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					GroupID: gid,
					ItemID:  []byte(tc.id),
					AtMS:    tc.atMS,
					Payload: []byte(tc.id),
				}); err != nil {
					hookErr.Store(fmt.Errorf("G2 enqueue %s: %w", tc.id, err))
					return
				}
			}
			cl400, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
			if err != nil || len(cl400.Items) != 1 || string(cl400.Items[0].ItemID) != "item-400" {
				hookErr.Store(fmt.Errorf("G2 claim 400: items=%+v err=%v", cl400.Items, err))
				return
			}
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cl400.Items[0].ItemIDHash, LeaseToken: cl400.Items[0].LeaseToken}); err != nil {
				hookErr.Store(fmt.Errorf("G2 ack 400: %w", err))
				return
			}
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte("item-700"),
				AtMS:    base + 700,
				Payload: []byte("item-700"),
			}); err != nil {
				hookErr.Store(fmt.Errorf("G2 enqueue 700: %w", err))
				return
			}
		}
	})
	defer sim.SetPointHook(nil)

	// G1 runs refillPointerFromCold (which yields at after_detach and then
	// resumes with stale local state). With the fix, G1 must NOT clobber
	// ps.hw.coldFloorMS or ps.normPoppedMaxAtMS with stale 2000 / 1000!
	if err := tbl.refillPointerFromCold(ctx, ptr, 1, 1); err != nil {
		t.Fatalf("G1 refillPointerFromCold: %v", err)
	}
	if !hookFired.Load() {
		t.Fatal("expected queue.pop.after_detach hook to fire")
	}
	if v := hookErr.Load(); v != nil {
		t.Fatalf("G2 hook failed: %v", v)
	}

	// Next ClaimBatch MUST claim AtMS=base+500 FIRST, then 600, then 700!
	wantOrder := []struct {
		id   string
		atMS int64
	}{
		{"item-500", base + 500},
		{"item-600", base + 600},
		{"item-700", base + 700},
	}
	for _, want := range wantOrder {
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
		if err != nil {
			t.Fatalf("ClaimBatch expecting %s: %v", want.id, err)
		}
		if len(cl.Items) != 1 || string(cl.Items[0].ItemID) != want.id || cl.Items[0].AtMS != want.atMS {
			t.Fatalf("OUT-OF-ORDER ClaimBatch: got %+v, want id=%s atMS=%d", cl.Items, want.id, want.atMS)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken}); err != nil {
			t.Fatalf("AckLease %s: %v", want.id, err)
		}
	}
}

// popRecordColdWrapper records the lane and the items of every PopFIFO call
// while record is true.  when gate is set, gates gets the gate value of each
// call, so calls with the same value ran in the same coldGateMu lock.
type popRecordColdWrapper struct {
	coldqueue.ColdQueueStore
	record atomic.Bool
	calls  []string
	gate   func() uint64
	gates  []uint64
}

func (w *popRecordColdWrapper) PopFIFO(
	ctx context.Context,
	vshard coldqueue.VShardID,
	ptr coldqueue.PointerHash,
	lane coldqueue.LaneID,
	maxItems int,
	maxBytes int64,
	isCanceled coldqueue.ItemTombstoneCheck,
	dst *[]coldqueue.ColdItem,
) (coldqueue.PopStats, error) {
	first := len(*dst)
	st, err := w.ColdQueueStore.PopFIFO(ctx, vshard, ptr, lane, maxItems, maxBytes, isCanceled, dst)
	if w.record.Load() {
		name := "normal"
		if lane == coldqueue.LanePriority {
			name = "priority"
		}
		call := fmt.Sprintf("%s:skipped=%d", name, st.ItemsSkipped)
		for _, ci := range (*dst)[first:] {
			call += " " + string(ci.ItemID)
		}
		w.calls = append(w.calls, call)
		if w.gate != nil {
			w.gates = append(w.gates, w.gate())
		}
	}
	return st, err
}

func TestDualLaneRefillPopsUnderOneColdGateLock(t *testing.T) {
	ctx := context.Background()
	env := openRealEnv(t, 2801, nil, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	wrap := &popRecordColdWrapper{ColdQueueStore: env.cold}
	tbl.cold = wrap

	ptr := makePtr(1, 0, 2801)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// hot-5 stays hot.  the norm items spill in order to LaneNormal.  the prio
	// items are earlier than the LaneNormal tail, so they spill to LanePriority.
	for _, spec := range []struct {
		id string
		at int64
	}{
		{"hot-5", now + 5},
		{"norm-20-cancel", now + 20},
		{"norm-40", now + 40},
		{"norm-60", now + 60},
		{"norm-80", now + 80},
		{"prio-30", now + 30},
		{"prio-50", now + 50},
		{"prio-55", now + 55},
		{"prio-70", now + 70},
	} {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(spec.id),
			GroupID: gid,
			AtMS:    spec.at,
			Payload: []byte(spec.id),
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", spec.id, err)
		}
	}
	tbl.DrainAsyncSpills()

	// claim and ack hot-5 so the head window is empty.  hot-5 is before both
	// cold lanes, so this claim does not refill.
	env.clk.Advance(time.Second)
	c0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w0"})
	if err != nil || len(c0.Items) != 1 || string(c0.Items[0].ItemID) != "hot-5" {
		t.Fatalf("Claim hot-5: items=%+v err=%v", c0.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: c0.Items[0].ItemIDHash,
		LeaseToken: c0.Items[0].LeaseToken,
	}); err != nil {
		t.Fatalf("Ack hot-5: %v", err)
	}
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    ptr,
		ItemIDHash: queue.HashItemID([]byte("norm-20-cancel")),
		GroupID:    gid,
	}); err != nil {
		t.Fatalf("CancelItem norm-20-cancel: %v", err)
	}

	ptrHash := ptr.PointerHash()
	wm0 := env.cold.ColdWatermarkMS(env.shOpts.VShard, ptrHash, coldqueue.LanePriority)
	wm1 := env.cold.ColdWatermarkMS(env.shOpts.VShard, ptrHash, coldqueue.LaneNormal)
	if wm0 != now+30 || wm1 != now+20 || tbl.Stats().HotItemCount != 0 {
		t.Fatalf("expected wm0=%d wm1=%d hot=0, got wm0=%d wm1=%d stats=%+v",
			now+30, now+20, wm0, wm1, tbl.Stats())
	}

	// a refill for 6 items stops at the item budget while both lanes still
	// contain items.
	gateBefore := tbl.ColdGateStats().Phases[ColdGateWaitRefill].Count
	wrap.record.Store(true)
	if err := tbl.refillPointerFromCold(ctx, ptr, 6, 6); err != nil {
		t.Fatalf("refillPointerFromCold: %v", err)
	}
	wrap.record.Store(false)
	if n := tbl.ColdGateStats().Phases[ColdGateWaitRefill].Count - gateBefore; n != 1 {
		t.Fatalf("expected the refill to lock coldGateMu once, got %d", n)
	}

	// each call pops 1 item from the lane with the earlier watermark.  the
	// first call skips the canceled LaneNormal head and pops norm-40, which
	// raises the LaneNormal watermark to 60 for the next calls.
	wantCalls := []string{
		"normal:skipped=1 norm-40",
		"priority:skipped=0 prio-30",
		"priority:skipped=0 prio-50",
		"priority:skipped=0 prio-55",
		"normal:skipped=0 norm-60",
		"priority:skipped=0 prio-70",
	}
	if fmt.Sprint(wrap.calls) != fmt.Sprint(wantCalls) {
		t.Fatalf("PopFIFO calls:\n got %q\nwant %q", wrap.calls, wantCalls)
	}

	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	hwLen, coldFloor, normPoppedMax := ps.hw.Len(), ps.hw.coldFloorMS, ps.normPoppedMaxAtMS
	st.mu.Unlock()
	if hwLen != 6 || coldFloor != now+80 || normPoppedMax != now+60 {
		t.Fatalf("expected hw=6 coldFloorMS=%d normPoppedMaxAtMS=%d, got hw=%d coldFloorMS=%d normPoppedMaxAtMS=%d",
			now+80, now+60, hwLen, coldFloor, normPoppedMax)
	}

	var got []string
	for {
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w1"})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(clm.Items) == 0 {
			break
		}
		got = append(got, string(clm.Items[0].ItemID))
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: clm.Items[0].ItemIDHash,
			LeaseToken: clm.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("Ack %s: %v", clm.Items[0].ItemID, err)
		}
	}
	want := []string{"prio-30", "norm-40", "prio-50", "prio-55", "norm-60", "prio-70", "norm-80"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("claim order: got %v want %v", got, want)
	}
}

func TestDualLaneRefillCapsPopCallsPerColdGateLock(t *testing.T) {
	ctx := context.Background()
	env := openRealEnv(t, 2802, nil, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	wrap := &popRecordColdWrapper{
		ColdQueueStore: env.cold,
		gate: func() uint64 {
			return tbl.ColdGateStats().Phases[ColdGateWaitRefill].Count
		},
	}
	tbl.cold = wrap

	ptr := makePtr(1, 0, 2802)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	type laneItem struct {
		id       string
		at       int64
		canceled bool
	}
	// LaneNormal gets norm items at 10, 20, ... and 2 of every 3 are
	// canceled.  LanePriority gets prio items at 15, 25, ... which are
	// earlier than the LaneNormal tail.
	const nNorm = 3 * maxDualLanePopCalls
	const nPrio = 2 * maxDualLanePopCalls
	var norm, prio []laneItem
	for i := 1; i <= nNorm; i++ {
		norm = append(norm, laneItem{
			id:       fmt.Sprintf("norm-%04d", i*10),
			at:       now + int64(i*10),
			canceled: i%3 != 0,
		})
	}
	for i := 1; i <= nPrio; i++ {
		prio = append(prio, laneItem{
			id: fmt.Sprintf("prio-%04d", i*10+5),
			at: now + int64(i*10+5),
		})
	}
	enq := func(id string, at int64) {
		t.Helper()
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			GroupID: gid,
			AtMS:    at,
			Payload: []byte(id),
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
	}
	enq("hot-1", now+1)
	for _, it := range norm {
		enq(it.id, it.at)
	}
	for _, it := range prio {
		enq(it.id, it.at)
	}
	tbl.DrainAsyncSpills()

	env.clk.Advance(time.Hour)
	c0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w0"})
	if err != nil || len(c0.Items) != 1 || string(c0.Items[0].ItemID) != "hot-1" {
		t.Fatalf("Claim hot-1: items=%+v err=%v", c0.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: c0.Items[0].ItemIDHash,
		LeaseToken: c0.Items[0].LeaseToken,
	}); err != nil {
		t.Fatalf("Ack hot-1: %v", err)
	}
	canceled := 0
	for _, it := range norm {
		if !it.canceled {
			continue
		}
		canceled++
		if err := tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: queue.HashItemID([]byte(it.id)),
			GroupID:    gid,
		}); err != nil {
			t.Fatalf("CancelItem %s: %v", it.id, err)
		}
	}
	if canceled <= maxDualLanePopCalls {
		t.Fatalf("expected more than %d canceled LaneNormal items, got %d", maxDualLanePopCalls, canceled)
	}
	ptrHash := ptr.PointerHash()
	wm0 := env.cold.ColdWatermarkMS(env.shOpts.VShard, ptrHash, coldqueue.LanePriority)
	wm1 := env.cold.ColdWatermarkMS(env.shOpts.VShard, ptrHash, coldqueue.LaneNormal)
	if wm0 != prio[0].at || wm1 != norm[0].at {
		t.Fatalf("expected wm0=%d wm1=%d, got wm0=%d wm1=%d", prio[0].at, norm[0].at, wm0, wm1)
	}

	// model the one-item-at-a-time lane rule.  a lane watermark includes
	// canceled items that are not yet popped.  a LaneNormal call skips the
	// canceled head items and pops the next live item.
	var wantCalls []string
	ni, pi := 0, 0
	normPoppedMax := emptyColdTailMaxMS
	for ni < len(norm) && pi < len(prio) {
		effWM1 := max(norm[ni].at, normPoppedMax)
		if prio[pi].at <= effWM1 {
			wantCalls = append(wantCalls, "priority:skipped=0 "+prio[pi].id)
			pi++
			continue
		}
		skipped := 0
		for ni < len(norm) && norm[ni].canceled {
			skipped++
			ni++
		}
		call := fmt.Sprintf("normal:skipped=%d", skipped)
		if ni < len(norm) {
			call += " " + norm[ni].id
			normPoppedMax = max(normPoppedMax, norm[ni].at)
			ni++
		}
		wantCalls = append(wantCalls, call)
	}
	var tailPop []string
	live := 0
	for _, it := range norm {
		if !it.canceled {
			live++
		}
	}
	live += len(prio)

	wrap.record.Store(true)
	if err := tbl.refillPointerFromCold(ctx, ptr, live, live); err != nil {
		t.Fatalf("refillPointerFromCold: %v", err)
	}
	wrap.record.Store(false)

	// the calls after the model ends pop the lane that is left as one batch.
	if len(wrap.calls) < len(wantCalls) {
		t.Fatalf("expected at least %d PopFIFO calls, got %d: %q", len(wantCalls), len(wrap.calls), wrap.calls)
	}
	for i := range wantCalls {
		if wrap.calls[i] != wantCalls[i] {
			t.Fatalf("PopFIFO call %d: got %q want %q", i, wrap.calls[i], wantCalls[i])
		}
	}
	tailPop = wrap.calls[len(wantCalls):]
	perLock := map[uint64]int{}
	for i := range wantCalls {
		perLock[wrap.gates[i]]++
	}
	sawFullLock := false
	for gate, n := range perLock {
		if n > maxDualLanePopCalls {
			t.Fatalf("coldGateMu lock %d ran %d dual-lane PopFIFO calls, want at most %d", gate, n, maxDualLanePopCalls)
		}
		if n == maxDualLanePopCalls {
			sawFullLock = true
		}
	}
	if !sawFullLock || len(perLock) < 2 {
		t.Fatalf("expected the cap to split the dual-lane calls over more than 1 lock, got %v", perLock)
	}

	var want []string
	for _, it := range norm {
		if !it.canceled {
			want = append(want, it.id)
		}
	}
	for _, it := range prio {
		want = append(want, it.id)
	}
	sort.Slice(want, func(i, j int) bool {
		return want[i][5:] < want[j][5:]
	})
	var got []string
	for {
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w1"})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(clm.Items) == 0 {
			break
		}
		got = append(got, string(clm.Items[0].ItemID))
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: clm.Items[0].ItemIDHash,
			LeaseToken: clm.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("Ack %s: %v", clm.Items[0].ItemID, err)
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("claim order:\n got %v\nwant %v\ntail pops %q", got, want, tailPop)
	}
}
