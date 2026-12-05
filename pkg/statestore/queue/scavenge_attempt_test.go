package queue

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// scavengeOnce claims the item on ptr with a lease of leaseMS, lets the lease
// expire and runs Scavenge.
func scavengeOnce(t *testing.T, tbl *Table, clk *sim.SimClock, ptr PointerKey, provisional bool) ScavengeResp {
	t.Helper()
	ctx := context.Background()
	c, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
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
	resp, err := tbl.Scavenge(ctx, ScavengeReq{MaxItems: 10})
	if err != nil {
		t.Fatalf("Scavenge: %v", err)
	}
	return resp
}

func enqueueScavengeItem(t *testing.T, tbl *Table, clk *sim.SimClock, ptr PointerKey, id string) uint64 {
	t.Helper()
	r, err := tbl.Enqueue(context.Background(), EnqueueReq{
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
		if _, err := tbl.GetItem(ctx, h); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetItem after drop err=%v, want ErrNotFound", err)
		}
		st := tbl.Stats()
		if st.ScavengeDropped != 1 || st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("Stats after drop %+v, want ScavengeDropped=1 and no live item", st)
		}
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("poison"),
			GroupID: makeGroupIDWithTS(clk.NowMS(), 1),
			AtMS:    clk.NowMS(),
			Payload: []byte("work"),
		}); !errors.Is(err, ErrIdempotentDuplicate) {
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
	if _, err := tbl.GetItem(ctx, hDrop); !errors.Is(err, ErrNotFound) {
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

	if _, err := tbl2.GetItem(ctx, hDrop); !errors.Is(err, ErrNotFound) {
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
	if _, err := tbl2.Enqueue(ctx, EnqueueReq{
		Pointer: ptrDrop,
		ItemID:  []byte("replay-poison"),
		GroupID: makeGroupIDWithTS(clk.NowMS(), 2),
		AtMS:    clk.NowMS(),
		Payload: []byte("work"),
	}); !errors.Is(err, ErrIdempotentDuplicate) {
		t.Fatalf("after replay re-enqueue of dropped ID err=%v, want ErrIdempotentDuplicate", err)
	}
}
