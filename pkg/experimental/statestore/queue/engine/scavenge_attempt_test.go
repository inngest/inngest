package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// scavengeOnce claims the item on ptr with a lease of leaseMS, lets the lease
// expire and runs Scavenge.
func scavengeOnce(t *testing.T, tbl *Table, clk *sim.SimClock, ptr queue.PointerKey, provisional bool) queue.ScavengeResp {
	t.Helper()
	ctx := context.Background()
	c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		Provisional: provisional,
		LeaseTTLMS:  1000,
		ClientID:    "dying-worker",
	})
	if err != nil || len(c.Items) != 1 {
		t.Fatalf("ClaimBatch: items=%d err=%v", len(c.Items), err)
	}
	clk.Advance(1500 * time.Millisecond)
	resp, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
	if err != nil {
		t.Fatalf("Scavenge: %v", err)
	}
	return resp
}

func enqueueScavengeItem(t *testing.T, tbl *Table, clk *sim.SimClock, ptr queue.PointerKey, id string) queue.ItemKey {
	t.Helper()
	r, err := tbl.Enqueue(context.Background(), queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte(id),
		GroupID: makeGroupIDWithTS(clk.NowMS(), ptr.KeyHash),
		AtMS:    clk.NowMS(),
		Payload: []byte("work"),
	})
	if err != nil {
		t.Fatalf("Enqueue %s: %v", id, err)
	}
	return r.ItemIDHash
}

// TestConfirmedScavengeKeepsAttempt checks that a confirmed lease that expires
// and is scavenged raises ScavengeCount and leaves Attempt unchanged.
func TestConfirmedScavengeKeepsAttempt(t *testing.T) {
	tbl, _, clk, _, _ := newTestTable(t)
	ptr := makePtr(41, 0, 4100)
	h := enqueueScavengeItem(t, tbl, clk, ptr, "lost-lease")

	resp := scavengeOnce(t, tbl, clk, ptr, false)
	if resp.ConfirmedRequeued != 1 {
		t.Fatalf("Scavenge resp %+v, want ConfirmedRequeued=1", resp)
	}
	got, err := tbl.GetItem(context.Background(), h)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	if got.Attempt != 0 || got.ScavengeCount != 1 {
		t.Fatalf("after confirmed scavenge got Attempt=%d ScavengeCount=%d, want Attempt=0 ScavengeCount=1",
			got.Attempt, got.ScavengeCount)
	}
}

// TestScavengeDropLimit checks the confirmed scavenge that raises ScavengeCount
// to ScavengeDropLimit.
func TestScavengeDropLimit(t *testing.T) {
	ctx := context.Background()

	t.Run("OneBelowLimitRequeues", func(t *testing.T) {
		tbl, _, clk, _, _ := newTestTable(t)
		ptr := makePtr(42, 0, 4200)
		h := enqueueScavengeItem(t, tbl, clk, ptr, "below-limit")
		for i := 0; i < ScavengeDropLimit-1; i++ {
			if resp := scavengeOnce(t, tbl, clk, ptr, false); resp.ConfirmedRequeued != 1 || resp.ScavengeDropped != 0 {
				t.Fatalf("scavenge %d resp %+v, want one requeue", i+1, resp)
			}
		}
		got, err := tbl.GetItem(ctx, h)
		if err != nil {
			t.Fatalf("GetItem after %d scavenges: %v", ScavengeDropLimit-1, err)
		}
		if got.ScavengeCount != ScavengeDropLimit-1 || got.Attempt != 0 {
			t.Fatalf("got ScavengeCount=%d Attempt=%d, want %d and 0", got.ScavengeCount, got.Attempt, ScavengeDropLimit-1)
		}
		if n := tbl.Stats().ScavengeDropped; n != 0 {
			t.Fatalf("Stats().ScavengeDropped = %d, want 0", n)
		}
	})

	t.Run("AtLimitDrops", func(t *testing.T) {
		tbl, _, clk, _, _ := newTestTable(t)
		ptr := makePtr(43, 0, 4300)
		h := enqueueScavengeItem(t, tbl, clk, ptr, "poison")
		for i := 0; i < ScavengeDropLimit-1; i++ {
			scavengeOnce(t, tbl, clk, ptr, false)
		}
		resp := scavengeOnce(t, tbl, clk, ptr, false)
		if resp.ScavengeDropped != 1 || resp.Requeued != 0 || resp.ConfirmedRequeued != 0 {
			t.Fatalf("scavenge %d resp %+v, want ScavengeDropped=1 and no requeue", ScavengeDropLimit, resp)
		}
		if _, err := tbl.GetItem(ctx, h); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("GetItem after drop err=%v, want ErrNotFound", err)
		}
		st := tbl.Stats()
		if st.ScavengeDropped != 1 || st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("Stats after drop %+v, want ScavengeDropped=1 and no live item", st)
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("poison"),
			GroupID: makeGroupIDWithTS(clk.NowMS(), 1),
			AtMS:    clk.NowMS(),
			Payload: []byte("work"),
		}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
			t.Fatalf("re-enqueue of dropped ID err=%v, want ErrIdempotentDuplicate", err)
		}
	})

	t.Run("ProvisionalExpiriesDoNotCount", func(t *testing.T) {
		tbl, _, clk, _, _ := newTestTable(t)
		ptr := makePtr(44, 0, 4400)
		h := enqueueScavengeItem(t, tbl, clk, ptr, "slow-starter")
		for i := 0; i < ScavengeDropLimit+5; i++ {
			if resp := scavengeOnce(t, tbl, clk, ptr, true); resp.ProvisionalRequeued != 1 {
				t.Fatalf("provisional scavenge %d resp %+v, want one provisional requeue", i+1, resp)
			}
		}
		got, err := tbl.GetItem(ctx, h)
		if err != nil {
			t.Fatalf("GetItem: %v", err)
		}
		if got.ScavengeCount != 0 || got.Attempt != 0 || got.ProvisionalExpiries != ScavengeDropLimit+5 {
			t.Fatalf("got ScavengeCount=%d Attempt=%d ProvisionalExpiries=%d, want 0, 0 and %d",
				got.ScavengeCount, got.Attempt, got.ProvisionalExpiries, ScavengeDropLimit+5)
		}
	})
}

// TestScavengeDropLimitSurvivesCrashReplay checkpoints halfway, drops one item
// at ScavengeDropLimit and keeps a second item one scavenge below it, then
// cuts power.  the restore from the checkpoint plus the WAL replay must give
// the same result.
func TestScavengeDropLimitSurvivesCrashReplay(t *testing.T) {
	ctx := context.Background()
	walFS, coldFS, clk, w, _, cold, sh := openTestShardEnv(t, 4501, false, func(o *ShardOptions) {
		o.AutoPersist = true
	})
	tbl := sh.Table()
	ptrDrop := makePtr(45, 0, 4501)
	ptrKeep := makePtr(45, 0, 4502)
	hDrop := enqueueScavengeItem(t, tbl, clk, ptrDrop, "replay-poison")
	hKeep := enqueueScavengeItem(t, tbl, clk, ptrKeep, "replay-survivor")

	for i := 0; i < ScavengeDropLimit; i++ {
		if i == ScavengeDropLimit/2 {
			if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
				t.Fatalf("FlushAndCheckpoint: %v", err)
			}
		}
		scavengeOnce(t, tbl, clk, ptrDrop, false)
		if i < ScavengeDropLimit-1 {
			scavengeOnce(t, tbl, clk, ptrKeep, false)
		}
	}
	if _, err := tbl.GetItem(ctx, hDrop); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("before crash GetItem(drop) err=%v, want ErrNotFound", err)
	}

	walFS.Crash(sim.PowerLossDropAll)
	coldFS.Crash(sim.PowerLossDropAll)
	_ = w
	_ = cold

	w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open reopen: %v", err)
	}
	t.Cleanup(func() { _ = w2.Close() })
	cold2, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open reopen: %v", err)
	}
	t.Cleanup(func() { _ = cold2.Close() })
	sh2, err := OpenShard(ctx, ShardOptions{
		ShardID: 7,
		VShard:  7,
		WAL:     w2,
		Cold:    cold2,
		Clock:   clk,
	})
	if err != nil {
		t.Fatalf("OpenShard reopen: %v", err)
	}
	t.Cleanup(func() { _ = sh2.Close() })
	tbl2 := sh2.Table()

	if _, err := tbl2.GetItem(ctx, hDrop); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("after replay GetItem(drop) err=%v, want ErrNotFound", err)
	}
	got, err := tbl2.GetItem(ctx, hKeep)
	if err != nil {
		t.Fatalf("after replay GetItem(keep): %v", err)
	}
	if got.ScavengeCount != ScavengeDropLimit-1 || got.Attempt != 0 {
		t.Fatalf("after replay keep item ScavengeCount=%d Attempt=%d, want %d and 0",
			got.ScavengeCount, got.Attempt, ScavengeDropLimit-1)
	}
	if st := tbl2.Stats(); st.BacklogSize != 1 || st.InProgCount != 0 {
		t.Fatalf("after replay Stats %+v, want one queued item", st)
	}
	if _, err := tbl2.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrDrop,
		ItemID:  []byte("replay-poison"),
		GroupID: makeGroupIDWithTS(clk.NowMS(), 2),
		AtMS:    clk.NowMS(),
		Payload: []byte("work"),
	}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("after replay re-enqueue of dropped ID err=%v, want ErrIdempotentDuplicate", err)
	}
}

// ============================================================================
// 1. First-class Attempt metadata on Enqueue & Requeue (WAL + Checkpoint)
// ============================================================================

func TestAttemptFirstClassMetadata_EnqueueRequeueReplayAndCheckpoint(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(9001))
	coldFS := sim.NewSimFS(sim.NewRand(9002))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	openShard := func() (*Shard, *wal.WAL, *coldqueue.ODirectFIFOWheelStore) {
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		cq, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:     1,
			VShard:      1,
			WAL:         w,
			Cold:        cq,
			Clock:       clk,
			AutoPersist: true,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		return sh, w, cq
	}

	sh1, w1, cq1 := openShard()
	ptr := makeScopedPtr(1, 2, 3, 4, 10, 100)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	// 1. Enqueue with explicit Attempt=4.
	enq, err := sh1.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-attempt"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
		Attempt: 4,
		Payload: []byte("v1"),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// Claim and verify Attempt==4.
	clm, err := sh1.Table().ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(clm.Items) != 1 {
		t.Fatalf("ClaimBatch: len=%d err=%v", len(clm.Items), err)
	}
	if clm.Items[0].Attempt != 4 {
		t.Fatalf("claimed Attempt = %d, want 4", clm.Items[0].Attempt)
	}

	// 2. Requeue with Attempt == nil (backward-compatible default increment: 4 -> 5).
	if err := sh1.Table().Requeue(ctx, queue.RequeueReq{
		ItemIDHash: enq.ItemIDHash,
		LeaseToken: clm.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("Requeue(nil Attempt): %v", err)
	}
	clm2, err := sh1.Table().ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(clm2.Items) != 1 {
		t.Fatalf("ClaimBatch 2: len=%d err=%v", len(clm2.Items), err)
	}
	if clm2.Items[0].Attempt != 5 {
		t.Fatalf("claimed Attempt after nil Requeue = %d, want 5", clm2.Items[0].Attempt)
	}

	// 3. Requeue with explicit Attempt = 9 (and ReplacePayload).
	explicit9 := uint32(9)
	if err := sh1.Table().Requeue(ctx, queue.RequeueReq{
		ItemIDHash:     enq.ItemIDHash,
		LeaseToken:     clm2.Items[0].LeaseToken,
		NewAtMS:        clk.NowMS(),
		Attempt:        &explicit9,
		ReplacePayload: true,
		Payload:        []byte("v2"),
	}); err != nil {
		t.Fatalf("Requeue(Attempt=9): %v", err)
	}

	// 4. Also enqueue a second item with Attempt=2, checkpoint, then reopen and verify WAL + checkpoint recovery.
	if _, err := sh1.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if _, err := sh1.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-attempt-wal"),
		GroupID: gid,
		AtMS:    clk.NowMS() + 10,
		Attempt: 2,
		Payload: []byte("w1"),
	}); err != nil {
		t.Fatalf("Enqueue wal item: %v", err)
	}

	_ = sh1.Close()
	_ = cq1.Close()
	_ = w1.Close()

	sh2, w2, cq2 := openShard()
	defer func() {
		_ = sh2.Close()
		_ = cq2.Close()
		_ = w2.Close()
	}()

	clk.Advance(20 * time.Millisecond)
	got, err := sh2.Table().ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 10_000})
	if err != nil || len(got.Items) != 2 {
		t.Fatalf("ClaimBatch after reopen: len=%d err=%v", len(got.Items), err)
	}
	if string(got.Items[0].ItemID) != "item-attempt" || got.Items[0].Attempt != 9 || string(got.Items[0].Payload) != "v2" {
		t.Fatalf("item 0 after reopen: id=%q attempt=%d payload=%q, want item-attempt/9/v2",
			got.Items[0].ItemID, got.Items[0].Attempt, got.Items[0].Payload)
	}
	if string(got.Items[1].ItemID) != "item-attempt-wal" || got.Items[1].Attempt != 2 {
		t.Fatalf("item 1 after reopen: id=%q attempt=%d, want item-attempt-wal/2",
			got.Items[1].ItemID, got.Items[1].Attempt)
	}

	// 5. Explicit Attempt=0 on confirmed lease requeue sets Attempt=0; unconfirmed
	//    volatile provisional leases must be confirmed before Requeue.
	clmProv, err := sh2.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-prov-attempt"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
		Attempt: 3,
	})
	if err != nil {
		t.Fatalf("Enqueue prov: %v", err)
	}
	cp, err := sh2.Table().ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, Provisional: true})
	if err != nil || len(cp.Items) != 1 {
		t.Fatalf("ClaimBatch prov: len=%d err=%v", len(cp.Items), err)
	}
	zero := uint32(0)
	if err := sh2.Table().Requeue(ctx, queue.RequeueReq{
		ItemIDHash: clmProv.ItemIDHash,
		LeaseToken: cp.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
		Attempt:    &zero,
	}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("Requeue unconfirmed prov: got %v, want ErrInvalidLease", err)
	}
	if err := sh2.Table().ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: clmProv.ItemIDHash,
		LeaseToken: cp.Items[0].LeaseToken,
		LeaseTTLMS: 10_000,
	}); err != nil {
		t.Fatalf("ConfirmLease prov: %v", err)
	}
	if err := sh2.Table().Requeue(ctx, queue.RequeueReq{
		ItemIDHash: clmProv.ItemIDHash,
		LeaseToken: cp.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
		Attempt:    &zero,
	}); err != nil {
		t.Fatalf("Requeue confirmed Attempt=0: %v", err)
	}
	cp2, err := sh2.Table().ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000})
	if err != nil || len(cp2.Items) != 1 || cp2.Items[0].Attempt != 0 {
		t.Fatalf("after explicit Attempt=0 requeue: len=%d attempt=%d err=%v", len(cp2.Items), cp2.Items[0].Attempt, err)
	}
}
