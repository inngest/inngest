package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// ============================================================================
// Requeue LastMutLSN safe spill gating + stale cold copy "v1" NEVER
// reverts "v2" + PinSnapshot rejects LSN ahead of hot checkpoint +
// Table.Truncate & LocalLog.TruncateTo floor guard.
// ============================================================================

func TestRequeueLastMutLSNSafeSpill_SnapshotLSN_And_TruncateFloor(t *testing.T) {
	ctx := context.Background()

	t.Run("requeue_lastMutLSN_spill_gate_and_stale_v1_never_reverts_v2", func(t *testing.T) {
		env := openRealEnv(t, 1007, nil, func(o *ShardOptions) {
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = false // control PersistCommit explicitly!
		})
		tbl := env.sh.Table()
		ptr := makePtr(5, 0, 5001)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// 1. Enqueue "a" (LSN 1) and "x" with payload "v1" (LSN 2).
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("a"), GroupID: gid, AtMS: now + 10, Payload: []byte("pa"),
		}); err != nil {
			t.Fatalf("Enqueue a: %v", err)
		}
		rx, err := tbl.Enqueue(ctx, queue.EnqueueReq{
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
		ca, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(ca.Items) != 1 || string(ca.Items[0].ItemID) != "a" {
			t.Fatalf("Claim a: %+v err=%v", ca.Items, err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: ca.Items[0].ItemIDHash, LeaseToken: ca.Items[0].LeaseToken}); err != nil {
			t.Fatalf("Ack a: %v", err)
		}
		cx, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(cx.Items) != 1 || string(cx.Items[0].ItemID) != "x" || string(cx.Items[0].Payload) != "v1" {
			t.Fatalf("Claim x(v1): %+v err=%v", cx.Items, err)
		}
		// Enqueue "b" (AtMS = now+5) BEFORE Requeue so that when Requeue(v2)
		// runs next (with AutoPersist=false), Requeue(v2)'s own LSN is NOT
		// piggybacked as a prior committed LSN by a subsequent WAL append!
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("b"), GroupID: gid, AtMS: now + 5, Payload: []byte("pb"),
		}); err != nil {
			t.Fatalf("Enqueue b: %v", err)
		}
		if err := tbl.Requeue(ctx, queue.RequeueReq{
			ItemIDHash:     cx.Items[0].ItemIDHash,
			LeaseToken:     cx.Items[0].LeaseToken,
			NewAtMS:        now + 50,
			ReplacePayload: true,
			Payload:        []byte("v2"),
		}); err != nil {
			t.Fatalf("Requeue x(v2): %v", err)
		}

		// Now hw.Len()==2 with "b" (now+5, LSN 6 <= PersistedCommitLSN 6) ahead
		// of "x" (now+50, LSN 7 > PersistedCommitLSN 6). Even forcing kHot=0
		// spill MUST keep unpersisted x(v2) hot while allowing persisted "b" to
		// spill.
		if err := tbl.spillPointerUpTo(ptr, 0, tbl.Stats().PersistedCommitLSN); err != nil {
			t.Fatalf("spillPointerUpTo(persisted): %v", err)
		}
		tbl.DrainAsyncSpills()
		stats := tbl.Stats()
		if stats.PersistedCommitLSN >= stats.CommittedLSN {
			t.Fatalf("precondition failed: expected Requeue LSN unpersisted, stats=%+v", stats)
		}
		if stats.HotItemCount != 1 {
			t.Fatalf("unpersisted Requeue(v2) illegally spilled to cold! stats=%+v", stats)
		}
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		xStillHot := st.ptrs[ptr].hw.HasID(cx.Items[0].ItemIDHash)
		st.mu.Unlock()
		if !xStillHot {
			t.Fatalf("expected unpersisted x(v2) to remain hot in head window, stats=%+v", stats)
		}

		// 3. Now persist up to Requeue's LSN, spill x("v2", LastMutLSN=requeueLSN) to cold,
		//    AND deliberately inject a stale cold copy of x("v1", LastMutLSN=rx.LSN)
		//    ahead of it in LanePriority (simulating an old cold copy from an unconsumed
		//    block!). Claiming x MUST discard stale "v1" and return "v2", both live
		//    and after crash recovery!
		if err := env.sh.PersistCommit(stats.CommittedLSN); err != nil {
			t.Fatalf("PersistCommit(requeue): %v", err)
		}
		if err := tbl.spillPointerUpTo(ptr, 0, stats.CommittedLSN); err != nil {
			t.Fatalf("spillPointerUpTo(committed): %v", err)
		}
		if tbl.Stats().HotItemCount != 0 || tbl.Stats().ColdItemCount != 2 {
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
		cb, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(cb.Items) != 1 || string(cb.Items[0].ItemID) != "b" {
			t.Fatalf("Claim b post-crash: %+v err=%v", cb.Items, err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cb.Items[0].ItemIDHash, LeaseToken: cb.Items[0].LeaseToken}); err != nil {
			t.Fatalf("Ack b: %v", err)
		}
		cx2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(cx2.Items) != 1 || string(cx2.Items[0].ItemID) != "x" {
			t.Fatalf("Claim x post-crash: %+v err=%v", cx2.Items, err)
		}
		if string(cx2.Items[0].Payload) != "v2" {
			t.Fatalf("stale cold copy reverted payload! got %q, want %q", string(cx2.Items[0].Payload), "v2")
		}
	})

	t.Run("pin_snapshot_rejects_lsn_ahead_of_hot_checkpoint", func(t *testing.T) {
		env := openRealEnv(t, 1008, nil, func(o *ShardOptions) {
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = true
		})
		tbl := env.sh.Table()
		ptr := makePtr(5, 0, 5002)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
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
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("snap-2"), GroupID: gid, AtMS: now + 20, Payload: []byte("2"),
		}); err != nil {
			t.Fatalf("Enqueue 2: %v", err)
		}
		r3, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("snap-3"), GroupID: gid, AtMS: now + 30, Payload: []byte("3"),
		})
		if err != nil {
			t.Fatalf("Enqueue 3: %v", err)
		}
		tbl.DrainAsyncSpills()
		if err := env.cold.FlushUpTo(ctx, env.sh.vshard, r3.LSN); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}

		// PinSnapshotWithHandle(r3.LSN) MUST fail with ErrSnapshotTooNew because
		// hot checkpoint is still at ckpt1 < r3.LSN!
		if _, _, _, _, err := env.sh.PinSnapshotWithHandle(r3.LSN); !errors.Is(err, coldqueue.ErrSnapshotTooNew) {
			t.Fatalf("expected ErrSnapshotTooNew for minSnapLSN=%d > hotCkptLSN=%d, got %v", r3.LSN, ckpt1, err)
		}
		// PinSnapshotWithHandle(ckpt1) with a concurrent spill (coldMax > hotCkptLSN
		// and coldMax <= durableLSN) cuts a checkpoint under coldGateMu instead of
		// flaking with ErrSnapshotTooNew!
		_, actualLSN, files, unpin, err := env.sh.PinSnapshotWithHandle(ckpt1)
		if err != nil {
			t.Fatalf("PinSnapshotWithHandle(ckpt1) with concurrent spill: %v", err)
		}
		defer unpin()
		if actualLSN != r3.LSN || len(files) == 0 {
			t.Fatalf("unexpected pin result: actualLSN=%d (want %d) files=%d", actualLSN, r3.LSN, len(files))
		}
	})

	t.Run("table_and_locallog_truncate_floor_guard", func(t *testing.T) {
		tbl, log, clk, _, _ := newTestTable(t)
		ptr := makePtr(5, 0, 5003)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 3)

		// Commit & persist LSN 1 and LSN 2.
		r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("t-1"), GroupID: gid, AtMS: now, Payload: []byte("1")})
		if err != nil {
			t.Fatalf("Enqueue 1: %v", err)
		}
		r2, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("t-2"), GroupID: gid, AtMS: now, Payload: []byte("2")})
		if err != nil {
			t.Fatalf("Enqueue 2: %v", err)
		}

		// Stage uncommitted LSN 3.
		log.AutoCommit = false
		log.AutoPersist = false
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("t-3-uncommitted"), GroupID: gid, AtMS: now, Payload: []byte("3")}); err != nil {
			t.Fatalf("Enqueue uncommitted 3: %v", err)
		}
		if tbl.Stats().OverlayBytes == 0 {
			t.Fatalf("expected uncommitted record in overlay")
		}

		// TruncateStrict below floor (r2.LSN) MUST fail with ErrTruncateBelowCommitted!
		if err := tbl.TruncateStrict(r1.LSN); !errors.Is(err, queue.ErrTruncateBelowCommitted) {
			t.Fatalf("Table.TruncateStrict below floor: got %v, want ErrTruncateBelowCommitted", err)
		}
		if err := log.TruncateToStrict(r1.LSN); !errors.Is(err, queue.ErrTruncateBelowCommitted) {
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
// Max payload (3 MiB) + max ConstraintKeys (65,535 B) spill to cold
// + >5 MiB multi-block 0x13 checkpoint + ReclaimWAL + crash/recover
// + ClaimBatch wire-cap batching!
// ============================================================================

func TestMaxPayloadSpillAndMultiBlockCheckpointReclaim(t *testing.T) {
	ctx := context.Background()
	env := openRealEnv(t, 1009, func(o *coldqueue.Options) {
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
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("too-big-pl"), GroupID: gid, AtMS: now,
		Payload: make([]byte, queue.MaxItemPayloadBytes+1),
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("expected ErrInvalidArg for >MaxItemPayloadBytes, got %v", err)
	}
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("too-big-ck"), GroupID: gid, AtMS: now,
		ConstraintKeys: make([]byte, queue.MaxConstraintKeysBytes+1),
		Payload:        []byte("x"),
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("expected ErrInvalidArg for >MaxConstraintKeysBytes, got %v", err)
	}

	// 2. Enqueue 3 items at MAXIMUM size (3 MiB payload + 65,535 B ConstraintKeys):
	//    2 stay hot (~6.1 MiB -> triggers >5 MiB multi-block 0x13 checkpoint!),
	//    1 spills to cold (fits cleanly in dedicated 0x10 4 MiB block!).
	maxCK := bytes.Repeat([]byte{0x5A}, queue.MaxConstraintKeysBytes)
	pl1 := bytes.Repeat([]byte{0x11}, queue.MaxItemPayloadBytes)
	pl2 := bytes.Repeat([]byte{0x22}, queue.MaxItemPayloadBytes)
	pl3 := bytes.Repeat([]byte{0x33}, queue.MaxItemPayloadBytes)
	payloads := [][]byte{pl1, pl2, pl3}

	for i, pl := range payloads {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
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
	tbl.DrainAsyncSpills()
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
	var claimed []queue.ClaimedItem
	for len(claimed) < 3 {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 10})
		if err != nil {
			t.Fatalf("ClaimBatch max-size: %v", err)
		}
		if len(resp.Items) == 0 {
			t.Fatalf("lost max-size item after multi-block checkpoint recovery: got %d/3", len(claimed))
		}
		for _, it := range resp.Items {
			claimed = append(claimed, it)
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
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
// Out-of-order cold spill exact order (10, 30, 50, 40, 45, 35) on REAL
// ODirectFIFOWheelStore with K_hot=1 -> exact claim order
// [10, 30, 35, 40, 45, 50], plus retry counters surviving spill & crash!
// ============================================================================

func TestOutOfOrderColdSpillExactOrder_10_30_50_40_45_35_AndRetryCounters(t *testing.T) {
	ctx := context.Background()
	env := openRealEnv(t, 1014, nil, func(o *ShardOptions) {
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
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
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
	cProv, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer: ptr, MaxItems: 1, Provisional: true, LeaseTTLMS: 100, ClientID: "c1",
	})
	if err != nil || len(cProv.Items) != 1 || string(cProv.Items[0].ItemID) != "at-10" {
		t.Fatalf("Claim provisional at-10: %+v err=%v", cProv.Items, err)
	}
	env.clk.Advance(200 * time.Millisecond)
	if sc, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10}); err != nil || sc.ProvisionalRequeued != 1 {
		t.Fatalf("provisional Scavenge: %+v err=%v", sc, err)
	}

	// Claim confirmed, expire, and scavenge -> ScavengeCount=1, Attempt=0; then requeue back to base+10.
	cConf, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer: ptr, MaxItems: 1, Provisional: false, LeaseTTLMS: 100, ClientID: "c2",
	})
	if err != nil || len(cConf.Items) != 1 || string(cConf.Items[0].ItemID) != "at-10" {
		t.Fatalf("Claim confirmed at-10: %+v err=%v", cConf.Items, err)
	}
	if cConf.Items[0].ProvisionalExpiries != 1 || cConf.Items[0].Attempt != 0 || cConf.Items[0].ScavengeCount != 0 {
		t.Fatalf("unexpected counters after provisional scavenge: %+v", cConf.Items[0])
	}
	env.clk.Advance(200 * time.Millisecond)
	if sc, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10}); err != nil || sc.ConfirmedRequeued != 1 {
		t.Fatalf("confirmed Scavenge: %+v err=%v", sc, err)
	}
	// Claim at-10 and requeue it back to base+10 (Attempt stays 0, ScavengeCount=1, ProvisionalExpiries=1).
	env.clk.Advance(time.Second)
	cRe, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(cRe.Items) != 1 {
		t.Fatalf("Claim for requeue: %+v err=%v", cRe.Items, err)
	}
	// Note: since clock advanced past all items, find at-10 if another item came earlier;
	// at-10's scavenged AtMS was base+410 > base+50, so let's verify retry counters on a
	// dedicated pointer for clean isolation of both exact order AND retry persistence!
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: ptr,
		Items:   []queue.AckLeaseReq{{ItemIDHash: cRe.Items[0].ItemIDHash, LeaseToken: cRe.Items[0].LeaseToken}},
	}); err != nil {
		t.Fatalf("UnclaimAndPark: %v", err)
	}

	// Fresh isolated pointer for exact [10, 30, 50, 40, 45, 35] -> [10, 30, 35, 40, 45, 50] test!
	ptrOrd := makePtr(9, 0, 9002)
	baseOrd := env.clk.NowMS()
	for _, off := range offsets {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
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
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrRetry, ItemID: []byte("retry-job"), GroupID: gid, AtMS: baseOrd + 10, Payload: []byte("rj"),
	}); err != nil {
		t.Fatalf("Enqueue retry-job: %v", err)
	}
	env.clk.Advance(50 * time.Millisecond)
	rc1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrRetry, MaxItems: 1, Provisional: true, LeaseTTLMS: 50, ClientID: "r1"})
	if err != nil || len(rc1.Items) != 1 {
		t.Fatalf("Claim retry-job prov: %v", err)
	}
	env.clk.Advance(100 * time.Millisecond)
	if sc, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10}); err != nil || sc.ProvisionalRequeued != 1 {
		t.Fatalf("Scavenge retry-job prov: %+v err=%v", sc, err)
	}
	rc2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrRetry, MaxItems: 1, Provisional: false, LeaseTTLMS: 50, ClientID: "r2"})
	if err != nil || len(rc2.Items) != 1 {
		t.Fatalf("Claim retry-job conf: %v", err)
	}
	env.clk.Advance(100 * time.Millisecond)
	if sc, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10}); err != nil || sc.ConfirmedRequeued != 1 {
		t.Fatalf("Scavenge retry-job conf: %+v err=%v", sc, err)
	}
	// Push retry-job to cold by enqueuing an earlier item on ptrRetry (with K_hot=1)!
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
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
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrOrd, MaxItems: 1})
		if err != nil {
			t.Fatalf("ClaimBatch ptrOrd: %v", err)
		}
		if len(resp.Items) != 1 {
			t.Fatalf("expected item on ptrOrd, got %d (collected %v)", len(resp.Items), gotOrd)
		}
		it := resp.Items[0]
		gotOrd = append(gotOrd, it.AtMS-baseOrd)
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
			t.Fatalf("Ack ptrOrd: %v", err)
		}
	}
	for i := range wantOrd {
		if gotOrd[i] != wantOrd[i] {
			t.Fatalf("out-of-order cold spill claim order mismatch: got %v, want %v", gotOrd, wantOrd)
		}
	}

	// Verify retry counters on ptrRetry survived cold spill AND crash recovery!
	var foundRetry *queue.ClaimedItem
	for i := 0; i < 2; i++ {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrRetry, MaxItems: 1})
		if err != nil || len(resp.Items) != 1 {
			t.Fatalf("ClaimBatch ptrRetry[%d]: items=%d err=%v", i, len(resp.Items), err)
		}
		it := resp.Items[0]
		if string(it.ItemID) == "retry-job" {
			cp := it
			foundRetry = &cp
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
			t.Fatalf("Ack ptrRetry: %v", err)
		}
	}
	if foundRetry == nil {
		t.Fatalf("retry-job lost after cold spill + crash recovery")
	}
	if foundRetry.Attempt != 0 || foundRetry.ScavengeCount != 1 || foundRetry.ProvisionalExpiries != 1 {
		t.Fatalf("retry counters did not survive cold spill + crash: Attempt=%d ScavengeCount=%d ProvisionalExpiries=%d (want 0/1/1)",
			foundRetry.Attempt, foundRetry.ScavengeCount, foundRetry.ProvisionalExpiries)
	}
}

func TestMonotonicSpillNormalLaneAndEffectiveWatermark(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sfs := sim.NewSimFS(sim.NewRand(303))
	sfs.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    sfs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
	})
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
		MaxKHot: 64,
		MinKHot: 16,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr := perfTestPtr(1, 1, 1, 3, 3)
	gid := makeGroupIDWithTS(now, 1)
	const nItems = 2000
	payload := bytes.Repeat([]byte("m"), 512)

	// Enqueue 2,000 strictly monotonic items (with a bulk spill after PersistedCommitLSN jumps).
	log.AutoPersist = false
	for i := 0; i < nItems; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("mono-%05d", i)),
			AtMS:    now - int64(nItems-i),
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	// Bulk spill all excess at once (tests descending PopEvictableTail reversal).
	if _, _, err := tbl.SpillAndCheckpoint(ctx, tbl.appliedLSN.Load()); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}

	// LanePriority MUST remain completely empty on a monotonic burst!
	wmPrio := cold.ColdWatermarkMS(1, ptr.PointerHash(), coldqueue.LanePriority)
	if wmPrio != coldqueue.EmptyWatermarkMS {
		t.Fatalf("expected LanePriority to be empty on monotonic burst, got watermark %d", wmPrio)
	}
	wmNorm := cold.ColdWatermarkMS(1, ptr.PointerHash(), coldqueue.LaneNormal)
	if wmNorm == coldqueue.EmptyWatermarkMS {
		t.Fatalf("expected LaneNormal to contain spilled monotonic burst")
	}

	// Drain all 2,000 items in batches of 32 and verify strict ascending order
	// and bounded read amplification (no 192x single-item pop blowup).
	var lastAt int64 = -1
	drained := 0
	for {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 10_000})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			if it.AtMS < lastAt {
				t.Fatalf("out-of-order claim: got %d after %d", it.AtMS, lastAt)
			}
			lastAt = it.AtMS
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
			drained++
		}
	}
	if drained != nItems {
		t.Fatalf("drained=%d want %d", drained, nItems)
	}
	logicalBytes := int64(nItems) * int64(len(payload)+10)
	readBytes := cold.Stats().BytesRead
	if readBytes > 10*logicalBytes {
		t.Fatalf("excessive cold read amplification on monotonic drain: read=%d logical=%d (%.1fx)",
			readBytes, logicalBytes, float64(readBytes)/float64(logicalBytes))
	}
}
