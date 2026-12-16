package engine

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func TestWakeGroupFastPath_ZeroWALWhenNotParked(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxParkTTLMS = 5000
	})
	t0 := clk.NowMS()

	ptrA := makePtr(1, 1, 100)
	ptrB := makePtr(2, 1, 200)
	unknownPtr := makePtr(9, 1, 900)
	gidA := makeGroupIDWithTS(t0, 1)
	gidB := makeGroupIDWithTS(t0, 2)

	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptrA, ItemID: []byte("a1"), GroupID: gidA, AtMS: t0, Payload: []byte("a1")}); err != nil {
		t.Fatalf("Enqueue a1: %v", err)
	}
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptrB, ItemID: []byte("b1"), GroupID: gidB, AtMS: t0, Payload: []byte("b1")}); err != nil {
		t.Fatalf("Enqueue b1: %v", err)
	}

	assertNoWALAdvance := func(label string, fn func() error) {
		t.Helper()
		beforeApplied := tbl.AppliedLSN()
		beforeLast := tbl.lastLSN.Load()
		if err := fn(); err != nil {
			t.Fatalf("%s: unexpected error: %v", label, err)
		}
		if got := tbl.AppliedLSN(); got != beforeApplied {
			t.Fatalf("%s: AppliedLSN advanced from %d to %d (expected 0 WAL writes)", label, beforeApplied, got)
		}
		if got := tbl.lastLSN.Load(); got != beforeLast {
			t.Fatalf("%s: LastLSN advanced from %d to %d (expected 0 WAL writes)", label, beforeLast, got)
		}
	}

	// Nothing is parked yet: GroupScope and Pointer WakeGroup must write 0 WAL records.
	assertNoWALAdvance("WakeGroup(scopeA) idle", func() error {
		return tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptrA.Scope.L4})
	})
	assertNoWALAdvance("WakeGroup(scopeB) idle", func() error {
		return tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptrB.Scope.L4})
	})
	assertNoWALAdvance("WakeGroup(unknownScope) idle", func() error {
		return tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: unknownPtr.Scope.L4})
	})
	assertNoWALAdvance("WakeGroup(&ptrA) idle", func() error {
		return tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptrA.Scope.L4, Pointer: &ptrA})
	})
	assertNoWALAdvance("WakeGroup(&unknownPtr) idle", func() error {
		return tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: unknownPtr.Scope.L4, Pointer: &unknownPtr})
	})

	// Park ptrA via ParkBucket.
	if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrA, TTLMS: 3000}); err != nil {
		t.Fatalf("ParkBucket(ptrA): %v", err)
	}
	if !tbl.l0.HasAnyParked() || !tbl.l0.HasParkedByGroupScope(ptrA.Scope.L4) {
		t.Fatalf("expected ptrA scope parked in l0")
	}
	if tbl.l0.HasParkedByGroupScope(ptrB.Scope.L4) {
		t.Fatalf("expected ptrB scope NOT parked in l0")
	}

	// Unrelated scopeB and ptrB still take the zero-WAL fast path while ptrA is parked.
	assertNoWALAdvance("WakeGroup(scopeB) while ptrA parked", func() error {
		return tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptrB.Scope.L4})
	})
	assertNoWALAdvance("WakeGroup(&ptrB) while ptrA parked", func() error {
		return tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptrB.Scope.L4, Pointer: &ptrB})
	})

	// WakeGroup(scopeA) must write OpUnparkBucket and unpark ptrA.
	lsnBeforeWake := tbl.AppliedLSN()
	if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptrA.Scope.L4}); err != nil {
		t.Fatalf("WakeGroup(scopeA) parked: %v", err)
	}
	if got := tbl.AppliedLSN(); got != lsnBeforeWake+1 {
		t.Fatalf("WakeGroup(scopeA) parked: AppliedLSN=%d, want %d", got, lsnBeforeWake+1)
	}
	if tbl.l0.HasAnyParked() || tbl.l0.HasParkedByGroupScope(ptrA.Scope.L4) {
		t.Fatalf("expected ptrA unparked after WakeGroup(scopeA)")
	}

	// Subsequent WakeGroup calls must write 0 WAL records again.
	assertNoWALAdvance("WakeGroup(scopeA) post-unpark", func() error {
		return tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptrA.Scope.L4})
	})
	assertNoWALAdvance("WakeGroup(&ptrA) post-unpark", func() error {
		return tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptrA.Scope.L4, Pointer: &ptrA})
	})

	// Claim and UnclaimAndPark ptrA, then wake by Pointer.
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrA, MaxItems: 1})
	if err != nil || cl.Parked || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch(ptrA): %+v err=%v", cl, err)
	}
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer:   ptrA,
		Items:     []queue.AckLeaseReq{{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken}},
		ParkTTLMS: 3000,
	}); err != nil {
		t.Fatalf("UnclaimAndPark(ptrA): %v", err)
	}

	// Verify parked before wake.
	clParked, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrA, MaxItems: 1})
	if err != nil || !clParked.Parked || len(clParked.Items) != 0 {
		t.Fatalf("expected ptrA parked, got %+v err=%v", clParked, err)
	}

	lsnBeforePtrWake := tbl.AppliedLSN()
	if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptrA.Scope.L4, Pointer: &ptrA}); err != nil {
		t.Fatalf("WakeGroup(&ptrA) parked: %v", err)
	}
	if got := tbl.AppliedLSN(); got != lsnBeforePtrWake+1 {
		t.Fatalf("WakeGroup(&ptrA) parked: AppliedLSN=%d, want %d", got, lsnBeforePtrWake+1)
	}

	// Verify unparked and claimable.
	clAfter, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrA, MaxItems: 1})
	if err != nil || clAfter.Parked || len(clAfter.Items) != 1 {
		t.Fatalf("ClaimBatch(ptrA) after pointer wake: %+v err=%v", clAfter, err)
	}

	// Subsequent WakeGroup writes 0 WAL records.
	assertNoWALAdvance("WakeGroup(&ptrA) after pointer unpark", func() error {
		return tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptrA.Scope.L4, Pointer: &ptrA})
	})
	assertNoWALAdvance("WakeGroup(scopeA) after pointer unpark", func() error {
		return tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptrA.Scope.L4})
	})
}

func TestWakeGroupFastPath_UnappliedStagedParkTruncateAndRestore(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxParkTTLMS = 5000
	})
	t0 := clk.NowMS()
	ptr := makePtr(3, 1, 300)
	gid := makeGroupIDWithTS(t0, 3)

	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("item-1"), GroupID: gid, AtMS: t0, Payload: []byte("p")}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// 1. Staged-but-unapplied OpParkBucket (caller returns FinishErr / ctx cancel):
	// pendingParkCount returns to 0, but AppliedLSN() < maxStagedParkLSN, so
	// WakeGroup MUST stage OpUnparkBucket instead of skipping WAL.
	log.AutoCommit = false
	log.AutoPersist = false
	log.FinishErr = context.DeadlineExceeded

	err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 3000})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded from ParkBucket, got %v", err)
	}
	if tbl.pendingParkCount.Load() != 0 {
		t.Fatalf("pendingParkCount=%d, want 0", tbl.pendingParkCount.Load())
	}
	parkLSN := tbl.lastLSN.Load()
	if tbl.maxStagedParkLSN.Load() < parkLSN || tbl.AppliedLSN() >= tbl.maxStagedParkLSN.Load() {
		t.Fatalf("expected AppliedLSN(%d) < maxStagedParkLSN(%d) >= parkLSN(%d)",
			tbl.AppliedLSN(), tbl.maxStagedParkLSN.Load(), parkLSN)
	}

	// Allow WakeGroup to stage (still uncommitted).
	log.FinishErr = nil
	lastBeforeWake := tbl.lastLSN.Load()
	if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); err != nil {
		t.Fatalf("WakeGroup while park unapplied: %v", err)
	}
	wakeLSN := tbl.lastLSN.Load()
	if wakeLSN <= lastBeforeWake {
		t.Fatalf("WakeGroup wrongly took fast path while staged park LSN %d was unapplied (lastLSN=%d)", parkLSN, wakeLSN)
	}

	// Commit both staged records in WAL order: Park applies, then Wake unparks it!
	log.CommitUpTo(wakeLSN, true)
	if tbl.l0.HasParkedByGroupScope(ptr.Scope.L4) {
		t.Fatalf("pointer remained parked after committed Park(%d)+Wake(%d)", parkLSN, wakeLSN)
	}
	log.AutoCommit = true
	log.AutoPersist = true
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || cl.Parked || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch after Park+Wake commit: %+v err=%v", cl, err)
	}

	// 2. Truncate drops uncommitted OpParkBucket and clamps maxStagedParkLSN so
	// WakeGroup resumes taking the zero-WAL fast path.
	log.AutoCommit = false
	log.AutoPersist = false
	log.FinishErr = context.DeadlineExceeded
	_ = tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 3000})
	log.FinishErr = nil
	if tbl.maxStagedParkLSN.Load() <= tbl.AppliedLSN() {
		t.Fatalf("expected maxStagedParkLSN > AppliedLSN before Truncate")
	}
	log.TruncateTo(tbl.AppliedLSN())
	if tbl.maxStagedParkLSN.Load() > tbl.AppliedLSN() {
		t.Fatalf("Truncate did not clamp maxStagedParkLSN (%d) <= AppliedLSN (%d)",
			tbl.maxStagedParkLSN.Load(), tbl.AppliedLSN())
	}

	log.AutoCommit = true
	log.AutoPersist = true
	appliedBefore := tbl.AppliedLSN()
	if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); err != nil {
		t.Fatalf("WakeGroup after Truncate: %v", err)
	}
	if tbl.AppliedLSN() != appliedBefore {
		t.Fatalf("WakeGroup after Truncate wrote WAL: AppliedLSN %d -> %d", appliedBefore, tbl.AppliedLSN())
	}

	// 3. pendingParkCount > 0 forces slow path even when AppliedLSN >= maxStagedParkLSN.
	tbl.pendingParkCount.Add(1)
	appliedBefore = tbl.AppliedLSN()
	if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); err != nil {
		tbl.pendingParkCount.Add(-1)
		t.Fatalf("WakeGroup with pendingParkCount>0: %v", err)
	}
	tbl.pendingParkCount.Add(-1)
	if tbl.AppliedLSN() != appliedBefore+1 {
		t.Fatalf("WakeGroup with pendingParkCount>0 skipped WAL: AppliedLSN=%d, want %d",
			tbl.AppliedLSN(), appliedBefore+1)
	}

	// 4. RestoreFromCheckpoint preserves parked state and resets maxStagedParkLSN cleanly.
	if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 3000}); err != nil {
		t.Fatalf("ParkBucket before checkpoint: %v", err)
	}
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.AppliedLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	tbl2, log2, _, _, _ := newTestTable(t)
	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	log2.SetBaseLSN(ckpt.CheckpointLSN)
	if tbl2.maxStagedParkLSN.Load() != 0 {
		t.Fatalf("RestoreFromCheckpoint left maxStagedParkLSN=%d, want 0", tbl2.maxStagedParkLSN.Load())
	}
	// Restored parked pointer MUST still be woken via WAL.
	beforeRestoreWake := tbl2.AppliedLSN()
	if err := tbl2.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); err != nil {
		t.Fatalf("WakeGroup after RestoreFromCheckpoint: %v", err)
	}
	if tbl2.AppliedLSN() != beforeRestoreWake+1 {
		t.Fatalf("WakeGroup after RestoreFromCheckpoint did not wake parked pointer: LSN %d -> %d",
			beforeRestoreWake, tbl2.AppliedLSN())
	}
	// Subsequent WakeGroup on restored table writes 0 WAL records.
	beforeIdle := tbl2.AppliedLSN()
	if err := tbl2.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); err != nil {
		t.Fatalf("WakeGroup idle after RestoreFromCheckpoint: %v", err)
	}
	if tbl2.AppliedLSN() != beforeIdle {
		t.Fatalf("WakeGroup idle after RestoreFromCheckpoint wrote WAL: LSN %d -> %d",
			beforeIdle, tbl2.AppliedLSN())
	}
}

func TestWakeGroupFastPath_ConcurrentParkAndWakeLinearizable(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxParkTTLMS = 5000
	})
	t0 := clk.NowMS()

	ptrs := []queue.PointerKey{
		makePtr(4, 1, 401),
		makePtr(4, 1, 402),
		makePtr(5, 1, 501),
	}
	for i, ptr := range ptrs {
		gid := makeGroupIDWithTS(t0, uint64(i+1))
		for j := range 4 {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte{byte('a' + i), byte('0' + j)},
				GroupID: gid,
				AtMS:    t0,
				Payload: []byte("x"),
			}); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
		}
	}

	const iters = 150
	var wg sync.WaitGroup

	// Parkers using ParkBucket.
	for i := range ptrs {
		ptr := ptrs[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iters {
				_ = tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 2000})
			}
		}()
	}

	// Claim + UnclaimAndPark workers.
	for i := range ptrs {
		ptr := ptrs[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iters {
				cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
				if err != nil || len(cl.Items) == 0 {
					continue
				}
				_ = tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
					Pointer: ptr,
					Items: []queue.AckLeaseReq{{
						ItemIDHash: cl.Items[0].ItemIDHash,
						LeaseToken: cl.Items[0].LeaseToken,
					}},
					ParkTTLMS: 2000,
				})
			}
		}()
	}

	// Concurrent WakeGroup callers (both GroupScope and Pointer modes).
	for i := range ptrs {
		ptr := ptrs[i]
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range iters {
				if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); err != nil {
					t.Errorf("WakeGroup(scope): %v", err)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range iters {
				p := ptr
				if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: p.Scope.L4, Pointer: &p}); err != nil {
					t.Errorf("WakeGroup(ptr): %v", err)
				}
			}
		}()
	}

	wg.Wait()

	if tbl.pendingParkCount.Load() != 0 {
		t.Fatalf("pendingParkCount leaked: %d", tbl.pendingParkCount.Load())
	}

	// Final wake for every scope must leave all pointers unparked and claimable.
	for _, ptr := range ptrs {
		if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); err != nil {
			t.Fatalf("final WakeGroup: %v", err)
		}
	}
	if tbl.l0.HasAnyParked() {
		t.Fatalf("expected 0 parked pointers after final wakes, got %d", tbl.l0.ParkedCount())
	}

	// Verify subsequent wakes write 0 WAL records.
	before := tbl.AppliedLSN()
	for _, ptr := range ptrs {
		p := ptr
		if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: p.Scope.L4}); err != nil {
			t.Fatalf("post-wake WakeGroup(scope): %v", err)
		}
		if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: p.Scope.L4, Pointer: &p}); err != nil {
			t.Fatalf("post-wake WakeGroup(ptr): %v", err)
		}
	}
	if got := tbl.AppliedLSN(); got != before {
		t.Fatalf("post-quiescence WakeGroup wrote WAL: AppliedLSN %d -> %d", before, got)
	}

	// Advance clock slightly and confirm items are claimable (none stranded parked).
	clk.Advance(10 * time.Millisecond)
	for _, ptr := range ptrs {
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if cl.Parked {
			t.Fatalf("pointer %+v remained parked after final WakeGroup", ptr)
		}
	}
}

type gatedTestLog struct {
	*LocalLog
	gateErr atomic.Pointer[error]
	onFinish func(Staged)
}

func (g *gatedTestLog) checkPrimaryWrite() error {
	if ep := g.gateErr.Load(); ep != nil {
		return *ep
	}
	return nil
}

func (g *gatedTestLog) Finish(ctx context.Context, s Staged) error {
	if g.onFinish != nil {
		g.onFinish(s)
	}
	return g.LocalLog.Finish(ctx, s)
}

func TestWakeGroupFastPath_WriteGateFencingPtrOwnerSeqAndImmediatePendingRelease(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
	baseLog := NewLocalLog()
	gLog := &gatedTestLog{LocalLog: baseLog}
	tbl, err := NewTable(TableOptions{
		VShard:       1,
		Clock:        clk,
		Log:          gLog,
		MaxParkTTLMS: 5000,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	t.Cleanup(func() { _ = tbl.Close() })
	baseLog.BindTable(tbl)

	ptr := makePtr(7, 1, 701)
	gid := makeGroupIDWithTS(clk.NowMS(), 7)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-1"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
		Payload: []byte("p"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// 1. Write-gate fencing: when runtimeWriteGate rejects writes (fenced primary,
	// follower, needs-catchup), WakeGroup MUST return the gate error even when
	// nothing is parked (must never silently return nil on the zero-WAL fast path).
	for _, wantErr := range []error{queue.ErrFenced, coldqueue.ErrNeedsCatchup} {
		errCopy := wantErr
		gLog.gateErr.Store(&errCopy)

		before := tbl.AppliedLSN()
		if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); !errors.Is(err, wantErr) {
			t.Fatalf("WakeGroup(scope) under gate error %v: got %v", wantErr, err)
		}
		if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4, Pointer: &ptr}); !errors.Is(err, wantErr) {
			t.Fatalf("WakeGroup(ptr) under gate error %v: got %v", wantErr, err)
		}
		if tbl.AppliedLSN() != before {
			t.Fatalf("fenced WakeGroup advanced LSN from %d to %d", before, tbl.AppliedLSN())
		}
	}
	gLog.gateErr.Store(nil)

	// Unfenced idle WakeGroup takes the zero-WAL fast path.
	beforeIdle := tbl.AppliedLSN()
	if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); err != nil {
		t.Fatalf("unfenced WakeGroup: %v", err)
	}
	if tbl.AppliedLSN() != beforeIdle {
		t.Fatalf("unfenced idle WakeGroup wrote WAL: %d -> %d", beforeIdle, tbl.AppliedLSN())
	}

	// 2. ptrOwnerSeq odd (simulating concurrent RestoreFromCheckpoint):
	// WakeGroup must NOT take the zero-WAL fast path.
	tbl.ptrOwnerSeq.Add(1)
	beforeOdd := tbl.AppliedLSN()
	if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); err != nil {
		tbl.ptrOwnerSeq.Add(1)
		t.Fatalf("WakeGroup with odd ptrOwnerSeq: %v", err)
	}
	tbl.ptrOwnerSeq.Add(1)
	if tbl.AppliedLSN() != beforeOdd+1 {
		t.Fatalf("WakeGroup with odd ptrOwnerSeq skipped WAL: %d -> %d", beforeOdd, tbl.AppliedLSN())
	}

	// 3. pendingParkCount is decremented immediately after staging (before Finish),
	// while maxStagedParkLSN still guards linearizability until apply.
	var pendingDuringFinish atomic.Int64
	var maxStagedDuringFinish atomic.Uint64
	gLog.onFinish = func(s Staged) {
		pendingDuringFinish.Store(tbl.pendingParkCount.Load())
		maxStagedDuringFinish.Store(tbl.maxStagedParkLSN.Load())
	}
	if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 3000}); err != nil {
		t.Fatalf("ParkBucket: %v", err)
	}
	if pendingDuringFinish.Load() != 0 {
		t.Fatalf("ParkBucket held pendingParkCount=%d across Finish, want 0", pendingDuringFinish.Load())
	}
	if maxStagedDuringFinish.Load() == 0 {
		t.Fatalf("ParkBucket did not publish maxStagedParkLSN before Finish")
	}
	if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); err != nil {
		t.Fatalf("WakeGroup: %v", err)
	}

	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: %+v err=%v", cl, err)
	}
	pendingDuringFinish.Store(-1)
	maxStagedDuringFinish.Store(0)
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer:   ptr,
		Items:     []queue.AckLeaseReq{{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken}},
		ParkTTLMS: 3000,
	}); err != nil {
		t.Fatalf("UnclaimAndPark: %v", err)
	}
	if pendingDuringFinish.Load() != 0 {
		t.Fatalf("UnclaimAndPark held pendingParkCount=%d across Finish, want 0", pendingDuringFinish.Load())
	}
	if maxStagedDuringFinish.Load() < tbl.AppliedLSN() {
		t.Fatalf("UnclaimAndPark did not publish maxStagedParkLSN=%d >= AppliedLSN=%d before Finish",
			maxStagedDuringFinish.Load(), tbl.AppliedLSN())
	}
}
