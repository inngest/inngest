package queue

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// TestWheelSlabItemPromotesAfterRestore spills far-future items to one cold
// wheel bucket in one batch.  the batch fills the wheel staging slab, so the
// first items get a BlockTypeFIFOSharedSlab hint.  after a checkpoint, a power
// cut and a restore, PromoteDue must make every item claimable.
func TestWheelSlabItemPromotesAfterRestore(t *testing.T) {
	ctx := context.Background()
	walFS, coldFS, clk, _, _, _, sh := openTestShardEnv(t, 4601, false, func(o *ShardOptions) {
		o.AutoPersist = true
	})
	tbl := sh.Table()
	ptr := makePtr(46, 0, 4601)
	atMS := clk.NowMS() + 10*60*1000
	payload := make([]byte, 4000)
	const n = 20
	for i := 0; i < n; i++ {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("wheel-%02d", i)),
			GroupID: makeGroupIDWithTS(clk.NowMS(), uint64(i+1)),
			AtMS:    atMS,
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}

	slabWheelRefs := 0
	tbl.trackerMu.Lock()
	for _, cr := range tbl.tracker.collectColdRefsLocked() {
		if cr.Ref.StateFlags&jobFlagInColdFIFO == 0 &&
			cr.Ref.StateFlags&jobFlagHasColdLoc != 0 &&
			cr.Ref.ColdBlkType == coldqueue.BlockTypeFIFOSharedSlab {
			slabWheelRefs++
		}
	}
	tbl.trackerMu.Unlock()
	if slabWheelRefs == 0 {
		t.Fatalf("no cold wheel ref has a shared slab hint, so the test does not cover the restore")
	}

	walFS.Crash(sim.PowerLossDropAll)
	coldFS.Crash(sim.PowerLossDropAll)
	w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open reopen: %v", err)
	}
	t.Cleanup(func() { _ = w2.Close() })
	cold2, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       256 << 10,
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
	requireColdCopiesAt(t, ctx, tbl2, "after restore")

	clk.Advance(10*60*time.Second + time.Second)
	if _, err := tbl2.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("PromoteDue: %v", err)
	}
	claimed := 0
	for round := 0; round < n+1; round++ {
		c, err := tbl2.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: n,
		})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(c.Items) == 0 {
			break
		}
		for _, it := range c.Items {
			if err := tbl2.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
			claimed++
		}
		if _, err := tbl2.PromoteDue(ctx, clk.NowMS()); err != nil {
			t.Fatalf("PromoteDue: %v", err)
		}
	}
	if claimed != n {
		t.Fatalf("claimed %d of %d wheel items after restore (%d had a shared slab hint)", claimed, n, slabWheelRefs)
	}
	requireColdCopiesAt(t, ctx, tbl2, "after drain")
}
