package queue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
)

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
// P1 #1: Interrupted cold refill (cross-lane error AND partial-pop error)
//        MUST register every already-popped item in inTransitCold/HeadWindow
//        before returning error so subsequent checkpoint + WAL reclaim + crash
//        preserves ALL 3 checkpointed jobs with exact backlog.
// ============================================================================

func TestP1_Round2_1_InterruptedColdRefillPreservesPoppedItemsOnPowerLoss(t *testing.T) {
	t.Run("lane0_popped_then_lane1_io_error", func(t *testing.T) {
		ctx := context.Background()
		env := openRealP1Env(t, 2101, nil, func(o *ShardOptions) {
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
			if _, err := tbl.Enqueue(ctx, EnqueueReq{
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
		c0, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w0"})
		if err != nil || len(c0.Items) != 1 || string(c0.Items[0].ItemID) != "r2-1-j0" {
			t.Fatalf("Claim j0: items=%+v err=%v", c0.Items, err)
		}
		if err := tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash: c0.Items[0].ItemIDHash,
			LeaseToken: c0.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("Ack j0: %v", err)
		}
		if err := tbl.CancelItem(ctx, CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: HashItemID([]byte("r2-1-j1b")),
			GroupID:    gid,
		}); err != nil {
			t.Fatalf("Cancel j1b: %v", err)
		}

		if st := tbl.Stats(); st.BacklogSize != 3 || st.ColdItemCount != 3 || st.HotItemCount != 0 {
			t.Fatalf("expected 3 cold jobs before checkpoint, got %+v", st)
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
		injectedErr := errors.New("injected lane1 cold read error")
		var injected atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.pop.after_detach" && injected.CompareAndSwap(false, true) {
				env.coldFS.InjectReadError(injectedErr, 1)
			}
		})
		defer sim.SetPointHook(nil)

		_, claimErr := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 3, ClientID: "w1"})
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

		if st := tbl.Stats(); st.BacklogSize != 3 || st.InProgCount != 0 {
			t.Fatalf("expected exact BacklogSize=3 InProgCount=0 after crash, got %+v", st)
		}
		clm, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 5, ClientID: "w2"})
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
		env := openRealP1Env(t, 2102, nil, func(o *ShardOptions) {
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = true
		})
		injectedErr := errors.New("injected mid-popfifo segment error")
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
			if _, err := tbl.Enqueue(ctx, EnqueueReq{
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
		c0, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w0"})
		if err != nil || len(c0.Items) != 1 || string(c0.Items[0].ItemID) != "r2-1b-j0" {
			t.Fatalf("Claim j0: items=%+v err=%v", c0.Items, err)
		}
		if err := tbl.AckLease(ctx, AckLeaseReq{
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
		_, claimErr := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 3, ClientID: "w1"})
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
		clm, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 5, ClientID: "w2"})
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
// P1 #2: Snapshot taken after volatile cold refill MUST still transfer ALL
//        checkpointed jobs to a follower.
// ============================================================================

func TestP1_Round2_2_SnapshotAfterVolatileRefillTransfersAllCheckpointedJobs(t *testing.T) {
	ctx := context.Background()
	leader := openRealP1Env(t, 2201, nil, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := leader.sh.Table()
	ptr := makePtr(1, 0, 2201)
	now := leader.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Enqueue 3 jobs, claim & ack job 0 so HeadWindow is empty and jobs 1 & 2
	// are both stored in cold storage before checkpoint.
	for i := 0; i < 3; i++ {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("r2-2-j%d", i)),
			GroupID: gid,
			AtMS:    now + int64((i+1)*10),
			Payload: []byte(fmt.Sprintf("snap-payload-%d", i)),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	leader.clk.Advance(time.Second)
	c0, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w0"})
	if err != nil || len(c0.Items) != 1 || string(c0.Items[0].ItemID) != "r2-2-j0" {
		t.Fatalf("Claim j0: items=%+v err=%v", c0.Items, err)
	}
	if err := tbl.AckLease(ctx, AckLeaseReq{
		ItemIDHash: c0.Items[0].ItemIDHash,
		LeaseToken: c0.Items[0].LeaseToken,
	}); err != nil {
		t.Fatalf("Ack j0: %v", err)
	}

	ckptLSN, err := leader.sh.FlushAndCheckpoint(ctx)
	if err != nil || ckptLSN == 0 {
		t.Fatalf("FlushAndCheckpoint: lsn=%d err=%v", ckptLSN, err)
	}
	if st := tbl.Stats(); st.BacklogSize != 2 || st.ColdItemCount != 2 {
		t.Fatalf("expected 2 cold checkpointed jobs, got %+v", st)
	}

	// Perform a volatile cold refill (popping 1 job from cold into hot DRAM
	// WITHOUT writing a new checkpoint).
	if err := tbl.refillPointerFromCold(ctx, ptr, 1, 1); err != nil {
		t.Fatalf("refillPointerFromCold: %v", err)
	}
	if st := tbl.Stats(); st.HotItemCount != 1 || st.ColdItemCount != 1 {
		t.Fatalf("expected 1 hot + 1 cold after volatile refill, got %+v", st)
	}

	// Pin snapshot on leader and install onto follower.
	pinID, actualLSN, files, unpin, err := leader.sh.PinSnapshotWithHandle(ckptLSN)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle(%d): %v", ckptLSN, err)
	}
	defer unpin()
	if actualLSN != ckptLSN || len(files) == 0 {
		t.Fatalf("unexpected pin result: actualLSN=%d want=%d files=%d", actualLSN, ckptLSN, len(files))
	}

	follower := openRealP1Env(t, 2202, nil, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	if err := follower.sh.WipeForInstall(); err != nil {
		t.Fatalf("follower.WipeForInstall: %v", err)
	}
	buf := make([]byte, 64<<10)
	for _, sf := range files {
		for off := int64(0); off < sf.Size; {
			n, rerr := leader.sh.ReadSnapshotChunkForPin(pinID, sf.Name, off, buf)
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				t.Fatalf("ReadSnapshotChunkForPin(%s): %v", sf.Name, rerr)
			}
			if n > 0 {
				if werr := follower.sh.WriteSnapshotChunk(sf.Name, off, buf[:n]); werr != nil {
					t.Fatalf("WriteSnapshotChunk(%s): %v", sf.Name, werr)
				}
				off += int64(n)
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
		}
		if err := follower.sh.FinalizeSnapshotFile(sf.Name); err != nil {
			t.Fatalf("FinalizeSnapshotFile(%s): %v", sf.Name, err)
		}
	}

	if err := follower.sh.ResetFromSnapshot(ctx, 2, actualLSN, 0xCAFE); err != nil {
		t.Fatalf("follower.ResetFromSnapshot: %v", err)
	}
	follower.sh.Unfence()

	follower.clk.Advance(time.Second)
	fTbl := follower.sh.Table()
	if st := fTbl.Stats(); st.BacklogSize != 2 {
		t.Fatalf("expected follower BacklogSize=2, got %+v", st)
	}
	clm, err := fTbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 5, ClientID: "fw"})
	if err != nil {
		t.Fatalf("follower ClaimBatch: %v", err)
	}
	if len(clm.Items) != 2 {
		t.Fatalf("expected follower to claim BOTH checkpointed jobs, got %d (%+v)", len(clm.Items), clm.Items)
	}
	if string(clm.Items[0].ItemID) != "r2-2-j1" || string(clm.Items[0].Payload) != "snap-payload-1" ||
		string(clm.Items[1].ItemID) != "r2-2-j2" || string(clm.Items[1].Payload) != "snap-payload-2" {
		t.Fatalf("follower claimed unexpected jobs: %+v", clm.Items)
	}
}

// ============================================================================
// P1 #3: Strict Shard.ResetFromSnapshot:
//        (a) Rejects ResetFromSnapshot without WipeForInstall AND rejects an
//            empty transfer at snapLSN=12 while keeping NeedsCatchup=true.
//        (b) Valid transfer + injected WAL reset error fails, keeps
//            coldqueue.install.inprogress on disk, and reopens NeedsCatchup=true.
// ============================================================================

func TestP1_Round2_3_SnapshotInstallRejectsEmptyAtLSN12AndPreservesMarkerOnWALError(t *testing.T) {
	ctx := context.Background()

	t.Run("reject_without_wipe_and_reject_empty_at_lsn12", func(t *testing.T) {
		follower := openRealP1Env(t, 2301, nil, nil)

		// Calling ResetFromSnapshot without active WipeForInstall MUST fail.
		if err := follower.sh.ResetFromSnapshot(ctx, 1, 0, 0); err == nil {
			t.Fatalf("expected error calling ResetFromSnapshot without WipeForInstall")
		}

		// Begin install, transfer NO snapshot files, then attempt ResetFromSnapshot(snapLSN=12).
		if err := follower.sh.WipeForInstall(); err != nil {
			t.Fatalf("WipeForInstall: %v", err)
		}
		if err := follower.sh.ResetFromSnapshot(ctx, 2, 12, 0x1234); err == nil {
			t.Fatalf("expected error on empty transfer with snapLSN=12")
		}
		if !follower.sh.NeedsCatchup() || !follower.cold.HasInstallMarker() || !follower.cold.NeedsCatchup() {
			t.Fatalf("expected NeedsCatchup=true and install marker intact after rejected empty transfer (sh=%v marker=%v cold=%v)",
				follower.sh.NeedsCatchup(), follower.cold.HasInstallMarker(), follower.cold.NeedsCatchup())
		}
	})

	t.Run("preserve_marker_and_catchup_on_wal_reset_error", func(t *testing.T) {
		leader := openRealP1Env(t, 2302, nil, func(o *ShardOptions) {
			o.AutoPersist = true
		})
		ptr := makePtr(1, 0, 2302)
		now := leader.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)
		for i := 1; i <= 2; i++ {
			if _, err := leader.sh.Table().Enqueue(ctx, EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("r2-3-j%d", i)),
				GroupID: gid,
				AtMS:    now + int64(i*10),
				Payload: []byte("valid-snap"),
			}); err != nil {
				t.Fatalf("leader Enqueue %d: %v", i, err)
			}
		}
		ckptLSN, err := leader.sh.FlushAndCheckpoint(ctx)
		if err != nil || ckptLSN == 0 {
			t.Fatalf("leader FlushAndCheckpoint: lsn=%d err=%v", ckptLSN, err)
		}
		pinID, actualLSN, files, unpin, err := leader.sh.PinSnapshotWithHandle(ckptLSN)
		if err != nil {
			t.Fatalf("PinSnapshotWithHandle: %v", err)
		}
		defer unpin()

		follower := openRealP1Env(t, 2303, nil, nil)
		if err := follower.sh.WipeForInstall(); err != nil {
			t.Fatalf("follower WipeForInstall: %v", err)
		}
		buf := make([]byte, 64<<10)
		for _, sf := range files {
			for off := int64(0); off < sf.Size; {
				n, rerr := leader.sh.ReadSnapshotChunkForPin(pinID, sf.Name, off, buf)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					t.Fatalf("ReadSnapshotChunkForPin: %v", rerr)
				}
				if n > 0 {
					if werr := follower.sh.WriteSnapshotChunk(sf.Name, off, buf[:n]); werr != nil {
						t.Fatalf("WriteSnapshotChunk: %v", werr)
					}
					off += int64(n)
				}
				if errors.Is(rerr, io.EOF) {
					break
				}
			}
			if err := follower.sh.FinalizeSnapshotFile(sf.Name); err != nil {
				t.Fatalf("FinalizeSnapshotFile: %v", err)
			}
		}

		// Inject WAL write + sync errors so AppendShardReset / PersistCommittedLSN fails.
		walErr := errors.New("injected wal reset io failure")
		follower.walFS.InjectWriteError(walErr, 8)
		follower.walFS.InjectSyncError(walErr, 8)

		resetErr := follower.sh.ResetFromSnapshot(ctx, 3, actualLSN, 0xBEEF)
		// Clear injected errors for reopen.
		follower.walFS.InjectWriteError(nil, 0)
		follower.walFS.InjectSyncError(nil, 0)

		if resetErr == nil {
			t.Fatalf("expected ResetFromSnapshot to fail on WAL reset error")
		}
		if !follower.cold.HasInstallMarker() {
			t.Fatalf("expected coldqueue.install.inprogress to remain on disk after WAL reset failure")
		}
		if !follower.sh.NeedsCatchup() || !follower.cold.NeedsCatchup() {
			t.Fatalf("expected NeedsCatchup=true after WAL reset failure (sh=%v cold=%v)",
				follower.sh.NeedsCatchup(), follower.cold.NeedsCatchup())
		}

		// Crash & reopen: install marker MUST still be on disk and reopen with NeedsCatchup=true!
		follower.crashAndReopen(ctx)
		if !follower.sh.NeedsCatchup() || !follower.sh.IsFenced() || !follower.cold.HasInstallMarker() || !follower.cold.NeedsCatchup() {
			t.Fatalf("expected NeedsCatchup=true, IsFenced=true, HasInstallMarker=true after reopen (sh=%v fenced=%v marker=%v cold=%v)",
				follower.sh.NeedsCatchup(), follower.sh.IsFenced(), follower.cold.HasInstallMarker(), follower.cold.NeedsCatchup())
		}
	})
}

// ============================================================================
// P1 #4: Stale claim validation:
//        (a) Requeue 6s into future with new payload "v2" before claim applies
//        (b) Move job to another pointer / L0 before claim applies
//        (c) Sequential pointer: enqueue earlier item at=5 before staged claim
//            for at=10 applies
// ============================================================================

func TestP1_Round2_4_StaleClaimCannotLeaseEarlyOldPayloadMovedToL0OrSkipSequentialHead(t *testing.T) {
	ctx := context.Background()

	t.Run("requeue_future_with_new_payload_v2", func(t *testing.T) {
		env := openRealP1Env(t, 2401, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(1, 0, 2401)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("r2-4a-job"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("v1"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}

		var fired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.claim.before_stage" && fired.CompareAndSwap(false, true) {
				// Competing worker claims the job and requeues it 6s into the
				// future (moving it into L0) with updated payload "v2".
				c2, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w2"})
				if err != nil || len(c2.Items) != 1 {
					t.Errorf("competing ClaimBatch: items=%+v err=%v", c2.Items, err)
					return
				}
				if err := tbl.Requeue(ctx, RequeueReq{
					ItemIDHash:     c2.Items[0].ItemIDHash,
					LeaseToken:     c2.Items[0].LeaseToken,
					NewAtMS:        now + 6000,
					ReplacePayload: true,
					Payload:        []byte("v2"),
					ClientID:       "w2",
				}); err != nil {
					t.Errorf("competing Requeue: %v", err)
				}
			}
		})
		defer sim.SetPointHook(nil)

		c1, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w1"})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("stale ClaimBatch: %v", err)
		}
		if !fired.Load() {
			t.Fatalf("expected queue.claim.before_stage hook to fire")
		}
		if len(c1.Items) != 0 {
			t.Fatalf("stale claim MUST NOT lease requeued future job or return old v1 payload, got %+v", c1.Items)
		}
		if st := tbl.Stats(); st.InProgCount != 0 || st.BacklogSize != 1 {
			t.Fatalf("expected InProgCount=0 BacklogSize=1, got %+v", st)
		}

		// Advance 6s -> job becomes due and MUST return live payload "v2".
		env.clk.Advance(6 * time.Second)
		c3, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w3"})
		if err != nil || len(c3.Items) != 1 {
			t.Fatalf("future ClaimBatch: items=%+v err=%v", c3.Items, err)
		}
		if string(c3.Items[0].Payload) != "v2" {
			t.Fatalf("expected live payload v2, got %q", c3.Items[0].Payload)
		}
	})

	t.Run("move_to_another_pointer_and_l0", func(t *testing.T) {
		env := openRealP1Env(t, 2402, nil, nil)
		tbl := env.sh.Table()
		ptrA := makePtr(1, 0, 2402)
		ptrB := makePtr(2, 0, 2402)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptrA,
			ItemID:  []byte("r2-4b-job"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("move-me"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}

		var fired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.claim.before_stage" && fired.CompareAndSwap(false, true) {
				c2, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrA, MaxItems: 1, ClientID: "w2"})
				if err != nil || len(c2.Items) != 1 {
					t.Errorf("competing ClaimBatch: items=%+v err=%v", c2.Items, err)
					return
				}
				if err := tbl.Requeue(ctx, RequeueReq{
					ItemIDHash: c2.Items[0].ItemIDHash,
					LeaseToken: c2.Items[0].LeaseToken,
					NewPointer: &ptrB,
					NewAtMS:    now + 6000, // moves to ptrB AND into L0
					ClientID:   "w2",
				}); err != nil {
					t.Errorf("competing move Requeue: %v", err)
				}
			}
		})
		defer sim.SetPointHook(nil)

		c1, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrA, MaxItems: 1, ClientID: "w1"})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("stale ClaimBatch on ptrA: %v", err)
		}
		if !fired.Load() {
			t.Fatalf("expected queue.claim.before_stage hook to fire")
		}
		if len(c1.Items) != 0 {
			t.Fatalf("stale claim on ptrA MUST NOT steal job moved to ptrB/L0, got %+v", c1.Items)
		}

		// Advance 6s and claim on ptrB -> job MUST be intact and claimable on ptrB!
		env.clk.Advance(6 * time.Second)
		cB, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrB, MaxItems: 1, ClientID: "wb"})
		if err != nil || len(cB.Items) != 1 || string(cB.Items[0].ItemID) != "r2-4b-job" || cB.Items[0].Pointer != ptrB {
			t.Fatalf("expected job claimable on ptrB, got %+v err=%v", cB.Items, err)
		}
	})

	t.Run("sequential_pointer_cannot_skip_earlier_head", func(t *testing.T) {
		env := openRealP1Env(t, 2403, nil, nil)
		tbl := env.sh.Table()
		ptrSeq := makePtr(3, 0, 2403)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 3)

		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer:    ptrSeq,
			ItemID:     []byte("seq-at-10"),
			GroupID:    gid,
			AtMS:       now + 10,
			Payload:    []byte("p10"),
			Sequential: true,
		}); err != nil {
			t.Fatalf("Enqueue at=10: %v", err)
		}
		env.clk.Advance(20 * time.Millisecond)

		var fired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.claim.before_stage" && fired.CompareAndSwap(false, true) {
				if _, err := tbl.Enqueue(ctx, EnqueueReq{
					Pointer:    ptrSeq,
					ItemID:     []byte("seq-at-5"),
					GroupID:    gid,
					AtMS:       now + 5,
					Payload:    []byte("p5"),
					Sequential: true,
				}); err != nil {
					t.Errorf("concurrent Enqueue at=5: %v", err)
				}
			}
		})
		defer sim.SetPointHook(nil)

		c1, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptrSeq,
			MaxItems:   1,
			Sequential: true,
			ClientID:   "w1",
		})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("stale sequential ClaimBatch: %v", err)
		}
		if !fired.Load() {
			t.Fatalf("expected queue.claim.before_stage hook to fire")
		}
		if len(c1.Items) != 0 {
			t.Fatalf("staged claim for at=10 MUST NOT skip newly arrived earlier item at=5, got %+v", c1.Items)
		}

		// Next claim MUST lease at=5 first, then after ack lease at=10.
		cFirst, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrSeq, MaxItems: 1, Sequential: true, ClientID: "w2"})
		if err != nil || len(cFirst.Items) != 1 || string(cFirst.Items[0].ItemID) != "seq-at-5" {
			t.Fatalf("expected seq-at-5 first, got %+v err=%v", cFirst.Items, err)
		}
		if err := tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash: cFirst.Items[0].ItemIDHash,
			LeaseToken: cFirst.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("Ack seq-at-5: %v", err)
		}
		cSecond, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrSeq, MaxItems: 1, Sequential: true, ClientID: "w2"})
		if err != nil || len(cSecond.Items) != 1 || string(cSecond.Items[0].ItemID) != "seq-at-10" {
			t.Fatalf("expected seq-at-10 second, got %+v err=%v", cSecond.Items, err)
		}
	})
}

// ============================================================================
// P1 #5: Cold refill honors reserved arena bytes (never steals bytes reserved
//        by staged Enqueue), and waitOverlayOutcome surfaces blocked apply
//        errors (ErrArenaFull) to callers rather than silent nil.
// ============================================================================

func TestP1_Round2_5_RefillHonorsReservedArenaAndBlockedApplySurfacesError(t *testing.T) {
	ctx := context.Background()

	t.Run("refill_honors_reserved_arena_bytes", func(t *testing.T) {
		// 8 KiB arena = exactly two 4 KiB chunks.
		env := openRealP1Env(t, 2501, nil, func(o *ShardOptions) {
			o.ArenaMaxBytes = 8 << 10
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
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("r2-5-hot1"),
			GroupID: gid,
			AtMS:    now + 10,
			Payload: []byte("hot-1"),
		}); err != nil {
			t.Fatalf("Enqueue hot1: %v", err)
		}
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("r2-5-cold1"),
			GroupID: gid,
			AtMS:    now + 20,
			Payload: []byte("cold-1"),
		}); err != nil {
			t.Fatalf("Enqueue cold1: %v", err)
		}
		if st := tbl.Stats(); st.HotItemCount != 1 || st.ColdItemCount != 1 || tbl.arena.AllocatedBytes() != 4<<10 {
			t.Fatalf("unexpected pre-stage state: stats=%+v alloc=%d", st, tbl.arena.AllocatedBytes())
		}

		// Switch shard to StageOnly so the next Enqueue stages & holds its 4 KiB
		// arena reservation BEFORE committing (4 KiB allocated + 4 KiB reserved = 8 KiB).
		env.sh.SetStageOnly(true)
		stagedResp, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("r2-5-staged2"),
			GroupID: gid,
			AtMS:    now + 30,
			Payload: []byte("staged-2"),
		})
		if err != nil {
			t.Fatalf("staged Enqueue: %v", err)
		}
		if tbl.arena.ReservedBytes() != 4<<10 {
			t.Fatalf("expected 4 KiB reserved by staged Enqueue, got %d", tbl.arena.ReservedBytes())
		}

		// Trigger cold refill while the 4 KiB reservation is active: refill MUST
		// NOT steal the reserved 4 KiB chunk!
		if err := tbl.refillPointerFromCold(ctx, ptr, 2, 1); err != nil {
			t.Fatalf("refillPointerFromCold: %v", err)
		}
		if st := tbl.Stats(); st.HotItemCount != 1 || st.ColdItemCount != 1 || tbl.arena.AllocatedBytes() != 4<<10 {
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
		// 4 KiB arena = 1 chunk max.
		clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
		ll := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			Log:           ll,
			Clock:         clk,
			ArenaMaxBytes: 4 << 10,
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
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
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
			ItemIDHash: HashItemID([]byte("blocked-repl")),
			ItemID:     []byte("blocked-repl"),
			AtMS:       now + 1,
			NowMS:      now,
			Payload:    []byte("b"),
		}})
		if err := tbl.AddReplicated(nextLSN, replPayload); err != nil {
			t.Fatalf("AddReplicated: %v", err)
		}
		tbl.AdvanceCommit(nextLSN)
		if !errors.Is(tbl.LastApplyError(), ErrArenaFull) {
			t.Fatalf("expected LastApplyError=ErrArenaFull, got %v", tbl.LastApplyError())
		}

		// Subsequent callers whose records commit behind the blocked head MUST
		// receive ErrArenaFull (never silent nil / 0 claimed items!).
		if err := tbl.CancelItem(ctx, CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: HashItemID([]byte("fill-1")),
			GroupID:    gid,
		}); !errors.Is(err, ErrArenaFull) {
			t.Fatalf("expected CancelItem behind blocked apply to return ErrArenaFull, got %v", err)
		}
		if _, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: 1,
			ClientID: "w1",
		}); !errors.Is(err, ErrArenaFull) {
			t.Fatalf("expected ClaimBatch behind blocked apply to return ErrArenaFull, got %v", err)
		}
	})
}

// ============================================================================
// P1 #6: ClaimBatch with six 3 MiB cold jobs under 16 MiB refill cap completes
//        promptly without hanging on t.cmu and drains all 6 jobs cleanly.
// ============================================================================

func TestP1_Round2_6_ClaimBatchWithSix3MiBColdJobsUnder16MiBCapCompletesPromptly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := openRealP1Env(t, 2601, func(co *coldqueue.Options) {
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
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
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
		pl := bytes.Repeat([]byte{byte('A' + i)}, MaxItemPayloadBytes)
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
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
	cs, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "ws"})
	if err != nil || len(cs.Items) != 1 || string(cs.Items[0].ItemID) != "r2-6-sentinel" {
		t.Fatalf("Claim sentinel: items=%+v err=%v", cs.Items, err)
	}
	if err := tbl.AckLease(ctx, AckLeaseReq{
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
		clm, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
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
			if len(it.Payload) != MaxItemPayloadBytes || it.Payload[0] != byte('A'+idx) || it.Payload[MaxItemPayloadBytes-1] != byte('A'+idx) {
				t.Fatalf("item %d payload corrupt: len=%d first=%x", idx, len(it.Payload), it.Payload[0])
			}
			if err := tbl.AckLease(ctx, AckLeaseReq{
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

// ============================================================================
// Oracle Bug #2 + Oracle Note #3:
//   - Dual-lane cold merge with canceled head in LaneNormal + earlier item in
//     LanePriority AND ClaimBatch refill when min(wm0, wm1) < head.AtMS.
//   - Scavenge batch containing ONLY canceled-while-in-flight OpAckLease
//     succeeds cleanly with Requeued=0, DroppedCanceled=0 when CancelItem
//     already removed the lease before ApplyScavenge.
// ============================================================================

func TestP1_Round2_OracleBug2AndNote3_DualLaneOrderAndScavengeCanceledAck(t *testing.T) {
	ctx := context.Background()

	t.Run("dual_lane_canceled_head_never_skips_earlier_priority_item", func(t *testing.T) {
		env := openRealP1Env(t, 2701, nil, func(o *ShardOptions) {
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = true
		})
		tbl := env.sh.Table()
		ptr := makePtr(1, 0, 2701)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Build state where:
		//  - LaneNormal has [at+20 (will be canceled), at+40 (live)]
		//  - LanePriority has [at+30 (live), at+35 (live)]
		//  - HeadWindow has [at+50 (live)] (hw.Len() == kHot == 1, head.AtMS = now+50!)
		for _, spec := range []struct {
			id string
			at int64
		}{
			{"hot-temp-0", now + 5},
			{"norm-20-cancel", now + 20},
			{"norm-40", now + 40},
			{"prio-30", now + 30},
			{"prio-35", now + 35},
		} {
			if _, err := tbl.Enqueue(ctx, EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(spec.id),
				GroupID: gid,
				AtMS:    spec.at,
				Payload: []byte(spec.id),
			}); err != nil {
				t.Fatalf("Enqueue %s: %v", spec.id, err)
			}
		}
		// Claim & ack hot-temp-0 (MaxItems: 1, no refill triggered since at+5 < min(wm0, wm1))
		// so HeadWindow is empty, then enqueue hot-50 (hw.Len()==1, head.AtMS=now+50 > min(wm0, wm1)!).
		env.clk.Advance(time.Second)
		cTmp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "wt"})
		if err != nil || len(cTmp.Items) != 1 || string(cTmp.Items[0].ItemID) != "hot-temp-0" {
			t.Fatalf("Claim hot-temp-0: items=%+v err=%v", cTmp.Items, err)
		}
		if err := tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash: cTmp.Items[0].ItemIDHash,
			LeaseToken: cTmp.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("Ack hot-temp-0: %v", err)
		}
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("hot-50"),
			GroupID: gid,
			AtMS:    now + 50,
			Payload: []byte("hot-50"),
		}); err != nil {
			t.Fatalf("Enqueue hot-50: %v", err)
		}
		// Verify exact dual-lane + hot layout before canceling norm-20-cancel.
		ptrHash := ptr.PointerHash()
		wm0 := env.cold.ColdWatermarkMS(env.shOpts.VShard, ptrHash, coldqueue.LanePriority)
		wm1 := env.cold.ColdWatermarkMS(env.shOpts.VShard, ptrHash, coldqueue.LaneNormal)
		if wm0 != now+30 || wm1 != now+20 || tbl.Stats().HotItemCount != 1 {
			t.Fatalf("expected wm0=%d wm1=%d hot=1, got wm0=%d wm1=%d stats=%+v",
				now+30, now+20, wm0, wm1, tbl.Stats())
		}
		// Cancel norm-20-cancel in LaneNormal.
		if err := tbl.CancelItem(ctx, CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: HashItemID([]byte("norm-20-cancel")),
			GroupID:    gid,
		}); err != nil {
			t.Fatalf("CancelItem norm-20-cancel: %v", err)
		}

		// Claim 1 item at a time: MUST observe exact global order prio-30 -> prio-35 -> norm-40 -> hot-50!
		wantOrder := []string{"prio-30", "prio-35", "norm-40", "hot-50"}
		for i, want := range wantOrder {
			clm, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w1"})
			if err != nil || len(clm.Items) != 1 {
				t.Fatalf("claim %d (%s): items=%+v err=%v", i, want, clm.Items, err)
			}
			if string(clm.Items[0].ItemID) != want {
				t.Fatalf("claim %d order violation: got %s want %s", i, clm.Items[0].ItemID, want)
			}
			if err := tbl.AckLease(ctx, AckLeaseReq{
				ItemIDHash: clm.Items[0].ItemIDHash,
				LeaseToken: clm.Items[0].LeaseToken,
			}); err != nil {
				t.Fatalf("Ack %s: %v", want, err)
			}
		}
	})

	t.Run("scavenge_only_canceled_ack_lease_succeeds_cleanly", func(t *testing.T) {
		env := openRealP1Env(t, 2702, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(1, 0, 2702)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("scav-cancel-1"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		c1, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 1000,
			ClientID:   "w1",
		})
		if err != nil || len(c1.Items) != 1 {
			t.Fatalf("ClaimBatch: items=%+v err=%v", c1.Items, err)
		}
		// Expire the lease.
		env.clk.Advance(2 * time.Second)

		// During queue.scavenge.before_stage, cancel the item so its tombstone
		// is installed AND its lease is removed from inProg BEFORE Scavenge
		// builds/stages its OpAckLease{IsScavenge: true} batch!
		var fired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.scavenge.before_stage" && fired.CompareAndSwap(false, true) {
				if err := tbl.CancelItem(ctx, CancelItemReq{
					Pointer:    ptr,
					ItemIDHash: c1.Items[0].ItemIDHash,
					GroupID:    gid,
				}); err != nil {
					t.Errorf("CancelItem during scavenge.before_stage: %v", err)
				}
			}
		})
		defer sim.SetPointHook(nil)

		resp, err := tbl.Scavenge(ctx, ScavengeReq{MaxItems: 10})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("Scavenge with canceled-while-in-flight OpAckLease MUST succeed cleanly, got err=%v", err)
		}
		if !fired.Load() {
			t.Fatalf("expected queue.scavenge.before_stage hook to fire")
		}
		if resp.Requeued != 0 || resp.DroppedCanceled != 0 {
			t.Fatalf("expected Requeued=0 DroppedCanceled=0, got %+v", resp)
		}
	})
}
