package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestScopeFilterWildcardColdRefLaneAndProvisionalExtendLease verifies the
// envMatchesScopeFilter wildcard L2, the cold ref lane flag, and downward
// provisional ExtendLease.
func TestScopeFilterWildcardColdRefLaneAndProvisionalExtendLease(t *testing.T) {
	// envMatchesScopeFilter treats zero L2 as wildcard for L3 and L4.
	var zero [16]byte
	l1 := [16]byte{1}
	l2 := [16]byte{2}
	k := envScopeKey{L1: l1, L2: l2}
	if !envMatchesScopeFilter(k, queue.ScopePath{L1: l1, L2: zero, L3: [16]byte{3}}, queue.ScopeLevelL3) {
		t.Fatal("envMatchesScopeFilter(ScopeLevelL3) should treat zero L2 as wildcard")
	}
	if !envMatchesScopeFilter(k, queue.ScopePath{L1: zero, L2: zero, L4: [16]byte{4}}, queue.ScopeLevelL4) {
		t.Fatal("envMatchesScopeFilter(ScopeLevelL4) should treat zero L1 and L2 as wildcard")
	}
	if envMatchesScopeFilter(k, queue.ScopePath{L1: l1, L2: [16]byte{9}, L4: [16]byte{4}}, queue.ScopeLevelL4) {
		t.Fatal("envMatchesScopeFilter(ScopeLevelL4) should reject mismatched non-zero L2")
	}

	// ColdIndex distinguishes FIFO (IsWheel=false) from timing-wheel
	// (IsWheel=true) entries even when a wheel entry resides in a 0x11 shared slab block.
	idx := NewMemColdIndex()
	defer func() { _ = idx.Close() }()
	kFIFO := coldqueue.ItemKeyFromUint64(1)
	kWheelSlab := coldqueue.ItemKeyFromUint64(2)
	kWheelDed := coldqueue.ItemKeyFromUint64(3)
	if err := idx.PutBatch(1, []ColdIndexEntry{
		{
			ItemIDHash: kFIFO,
			ColdLoc:    coldqueue.ColdLocHint{BlockID: 1, BlockEpoch: 1, BlockType: coldqueue.BlockTypeFIFODedicated, Valid: true},
			IsWheel:    false,
		},
		{
			ItemIDHash: kWheelSlab,
			ColdLoc:    coldqueue.ColdLocHint{BlockID: 2, BlockEpoch: 1, BlockType: coldqueue.BlockTypeFIFOSharedSlab, Valid: true},
			IsWheel:    true,
		},
		{
			ItemIDHash: kWheelDed,
			ColdLoc:    coldqueue.ColdLocHint{BlockID: 3, BlockEpoch: 1, BlockType: coldqueue.BlockTypeWheelBucket, Valid: true},
			IsWheel:    true,
		},
	}); err != nil {
		t.Fatalf("ColdIndex.PutBatch: %v", err)
	}
	if got, ok, err := idx.GetItem(kFIFO, 1, nil); err != nil || !ok || got.IsWheel {
		t.Fatalf("FIFO entry must have IsWheel=false: ok=%v isWheel=%v err=%v", ok, got.IsWheel, err)
	}
	if got, ok, err := idx.GetItem(kWheelSlab, 1, nil); err != nil || !ok || !got.IsWheel || got.ColdLoc.BlockType != coldqueue.BlockTypeFIFOSharedSlab {
		t.Fatalf("wheel shared-slab entry must preserve IsWheel=true: ok=%v got=%+v err=%v", ok, got, err)
	}
	if got, ok, err := idx.GetItem(kWheelDed, 1, nil); err != nil || !ok || !got.IsWheel || got.ColdLoc.BlockType != coldqueue.BlockTypeWheelBucket {
		t.Fatalf("wheel dedicated entry must preserve IsWheel=true: ok=%v got=%+v err=%v", ok, got, err)
	}

	// Volatile provisional leases reject ExtendLease(Confirm: false) with ErrInvalidLease,
	// and recompute exact ProvisionalLeaseUntilMS across confirms.
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptr := makePtr(5, 6, 7)
	for i := 0; i < 2; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("prov-%d", i)),
			GroupID: makeGroupIDWithTS(clk.NowMS(), uint64(i+1)),
			AtMS:    clk.NowMS(),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	cl0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "w-prov",
	})
	if err != nil || len(cl0.Items) != 1 {
		t.Fatalf("ClaimBatch 0: err=%v len=%d", err, len(cl0.Items))
	}
	cl1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LeaseTTLMS:  12_000,
		Provisional: true,
		ClientID:    "w-prov",
	})
	if err != nil || len(cl1.Items) != 1 {
		t.Fatalf("ClaimBatch 1: err=%v len=%d", err, len(cl1.Items))
	}
	wantHigh := clk.NowMS() + 12_000
	if lp := tbl.ListPointers(queue.ScopePath{}, 0); len(lp) != 1 || lp[0].ProvisionalLeaseUntilMS != wantHigh {
		t.Fatalf("ProvisionalLeaseUntilMS = %+v, want %d", lp, wantHigh)
	}
	// ExtendLease without Confirm on an unconfirmed volatile lease must reject with ErrInvalidLease.
	if err := tbl.ExtendLease(ctx, queue.ExtendLeaseReq{
		ItemIDHash:    cl0.Items[0].ItemIDHash,
		LeaseToken:    cl0.Items[0].LeaseToken,
		NewLeaseTTLMS: 30_000,
		ClientID:      "w-prov",
	}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("ExtendLease(Confirm=false) on volatile lease: got %v, want ErrInvalidLease", err)
	}
	// Confirm item 1 (the longer TTL) -> ProvisionalLeaseUntilMS drops to exact remaining item 0 expiry (+5s).
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: cl1.Items[0].ItemIDHash,
		LeaseToken: cl1.Items[0].LeaseToken,
		LeaseTTLMS: 30_000,
		ClientID:   "w-prov",
	}); err != nil {
		t.Fatalf("ConfirmLease item 1: %v", err)
	}
	wantSole := clk.NowMS() + 5_000
	if lp := tbl.ListPointers(queue.ScopePath{}, 0); len(lp) != 1 || lp[0].ProvisionalLeaseUntilMS != wantSole {
		t.Fatalf("ProvisionalLeaseUntilMS after confirming longer item = %+v, want %d", lp, wantSole)
	}
	// Confirming the last provisional lease immediately clears ProvisionalLeaseUntilMS to 0.
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: cl0.Items[0].ItemIDHash,
		LeaseToken: cl0.Items[0].LeaseToken,
		LeaseTTLMS: 30_000,
		ClientID:   "w-prov",
	}); err != nil {
		t.Fatalf("ConfirmLease item 0: %v", err)
	}
	if lp := tbl.ListPointers(queue.ScopePath{}, 0); len(lp) != 1 || lp[0].ProvisionalLeaseUntilMS != 0 || lp[0].ProvisionalCount != 0 {
		t.Fatalf("ProvisionalLeaseUntilMS after confirming all provisional = %+v, want 0", lp)
	}
}

type recordingReadyObserver struct {
	mu     sync.Mutex
	events []queue.ReadyEvent
}

func (o *recordingReadyObserver) OnPointerReady(ptr queue.PointerKey, minAtMS int64, count int64) {}
func (o *recordingReadyObserver) OnPointerEmpty(ptr queue.PointerKey)                             {}
func (o *recordingReadyObserver) OnPointerParked(ptr queue.PointerKey, wakeAtMS int64)            {}

func (o *recordingReadyObserver) OnReadyEvent(ev queue.ReadyEvent) {
	o.mu.Lock()
	o.events = append(o.events, ev)
	o.mu.Unlock()
}

func (o *recordingReadyObserver) snapshot() []queue.ReadyEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]queue.ReadyEvent, len(o.events))
	copy(out, o.events)
	return out
}

// ============================================================================
// 3. Provisional lease tracking across ALL lifecycle transitions & ReadyObserver
// ============================================================================

func TestProvisionalLeaseTracking_AllTransitionsAndReadyObserver(t *testing.T) {
	ctx := context.Background()
	obs := &recordingReadyObserver{}
	tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.Observer = obs
	})
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(5, 6, 7, 8, 1, 55)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	checkProv := func(label string, wantCount int64, wantAwaiting bool, wantLeaseUntil int64) {
		t.Helper()
		if vs := tbl.VerifyWatchdogInvariants(clk.NowMS()); len(vs) > 0 {
			t.Fatalf("%s: VerifyWatchdogInvariants violations: %+v", label, vs)
		}
		summaries := tbl.ListPointers(ptr.Scope, queue.ScopeLevelL4)
		var got queue.PointerSummary
		if len(summaries) > 0 {
			got = summaries[0]
		}
		if got.ProvisionalCount != wantCount || got.AwaitingConfirm != wantAwaiting || got.ProvisionalLeaseUntilMS != wantLeaseUntil {
			t.Fatalf("%s: summary=(count=%d awaiting=%v leaseUntil=%d), want (%d, %v, %d)",
				label, got.ProvisionalCount, got.AwaitingConfirm, got.ProvisionalLeaseUntilMS,
				wantCount, wantAwaiting, wantLeaseUntil)
		}
	}

	enqueueAndProvClaim := func(id string, ttlMS int64) queue.ClaimedItem {
		t.Helper()
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte(id), GroupID: gid, AtMS: clk.NowMS()}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
		c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: ttlMS, Provisional: true})
		if err != nil || len(c.Items) != 1 {
			t.Fatalf("ClaimBatch prov %s: len=%d err=%v", id, len(c.Items), err)
		}
		return c.Items[0]
	}

	// A. Two simultaneous provisional claims -> conservative upper-bound ProvisionalLeaseUntilMS
	//    while provisionalCount > 0 (O(1), no full-shard inProg scan), clearing to 0
	//    immediately once the last provisional lease confirms!
	now := clk.NowMS()
	p1 := enqueueAndProvClaim("p-confirm-1", 5_000)
	checkProv("after prov1", 1, true, now+5_000)

	p2 := enqueueAndProvClaim("p-confirm-2", 9_000)
	checkProv("after prov2", 2, true, now+9_000)

	// Confirm p2 -> provisionalCount drops 2 -> 1 and ProvisionalLeaseUntilMS recomputes
	// exact remaining max expiry (now+5s) from t.prov.
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: p2.ItemIDHash, LeaseToken: p2.LeaseToken, LeaseTTLMS: 30_000}); err != nil {
		t.Fatalf("ConfirmLease p2: %v", err)
	}
	checkProv("after confirm p2", 1, true, now+5_000)

	// ExtendLease(Confirm=true) on p1 -> transitions 1 -> 0 and immediately clears ProvisionalLeaseUntilMS to 0!
	if err := tbl.ExtendLease(ctx, queue.ExtendLeaseReq{ItemIDHash: p1.ItemIDHash, LeaseToken: p1.LeaseToken, NewLeaseTTLMS: 30_000, Confirm: true}); err != nil {
		t.Fatalf("ExtendLease confirm p1: %v", err)
	}
	checkProv("after extend confirm p1", 0, false, 0)

	// Clean up p1 & p2.
	_ = tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: p1.ItemIDHash, LeaseToken: p1.LeaseToken})
	_ = tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: p2.ItemIDHash, LeaseToken: p2.LeaseToken})

	// B. Decision 1: AckLease / CommitLease / Requeue / ExtendLease(Confirm=false) directly
	//    on an unconfirmed volatile provisional lease must reject with ErrInvalidLease
	//    without dropping the reservation.
	pGuard := enqueueAndProvClaim("p-decision1", 4_000)
	checkProv("before decision1 checks", 1, true, clk.NowMS()+4_000)
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: pGuard.ItemIDHash, LeaseToken: pGuard.LeaseToken}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("AckLease prov: got %v, want ErrInvalidLease", err)
	}
	if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{ItemIDHash: pGuard.ItemIDHash, LeaseToken: pGuard.LeaseToken},
	}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("CommitLease prov: got %v, want ErrInvalidLease", err)
	}
	if err := tbl.Requeue(ctx, queue.RequeueReq{ItemIDHash: pGuard.ItemIDHash, LeaseToken: pGuard.LeaseToken, NewAtMS: clk.NowMS()}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("Requeue prov: got %v, want ErrInvalidLease", err)
	}
	if err := tbl.ExtendLease(ctx, queue.ExtendLeaseReq{ItemIDHash: pGuard.ItemIDHash, LeaseToken: pGuard.LeaseToken, NewLeaseTTLMS: 10_000}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("ExtendLease(Confirm=false) prov: got %v, want ErrInvalidLease", err)
	}
	checkProv("after decision1 checks (still reserved)", 1, true, clk.NowMS()+4_000)
	// Confirm then ack to clean up.
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: pGuard.ItemIDHash, LeaseToken: pGuard.LeaseToken, LeaseTTLMS: 30_000}); err != nil {
		t.Fatalf("ConfirmLease pGuard: %v", err)
	}
	checkProv("after confirm pGuard", 0, false, 0)
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: pGuard.ItemIDHash, LeaseToken: pGuard.LeaseToken}); err != nil {
		t.Fatalf("AckLease pGuard: %v", err)
	}

	// D. UnclaimAndPark on provisional lease.
	pPark := enqueueAndProvClaim("p-park", 4_000)
	checkProv("before unclaim", 1, true, clk.NowMS()+4_000)
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer:      ptr,
		Items:        []queue.AckLeaseReq{{ItemIDHash: pPark.ItemIDHash, LeaseToken: pPark.LeaseToken}},
		ParkWakeAtMS: clk.NowMS() + 1_000,
	}); err != nil {
		t.Fatalf("UnclaimAndPark prov: %v", err)
	}
	checkProv("after unclaim", 0, false, 0)
	clk.Advance(2 * time.Second)
	_, _ = tbl.PromoteDue(ctx, clk.NowMS())
	// Drain pPark.
	if cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000}); err == nil && len(cl.Items) == 1 {
		_ = tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken})
	}

	// F. Scavenge expiry on provisional lease.
	_ = enqueueAndProvClaim("p-scav", 2_000)
	checkProv("before scavenge", 1, true, clk.NowMS()+2_000)
	clk.Advance(3 * time.Second)
	if _, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 100}); err != nil {
		t.Fatalf("Scavenge: %v", err)
	}
	checkProv("after scavenge", 0, false, 0)
	if cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000}); err == nil && len(cl.Items) == 1 {
		_ = tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken})
	}

	// G. CancelItem on provisional lease.
	pCancel := enqueueAndProvClaim("p-cancel", 4_000)
	checkProv("before cancelItem", 1, true, clk.NowMS()+4_000)
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: pCancel.ItemIDHash, GroupID: gid}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	checkProv("after cancelItem", 0, false, 0)

	// H. MutateItemByID(Delete=true) on provisional lease.
	pMutDel := enqueueAndProvClaim("p-mutdel", 4_000)
	checkProv("before mutate delete", 1, true, clk.NowMS()+4_000)
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{ItemIDHash: pMutDel.ItemIDHash, Delete: true}); err != nil {
		t.Fatalf("MutateItemByID delete: %v", err)
	}
	checkProv("after mutate delete", 0, false, 0)

	// I. CancelPointer on provisional lease.
	_ = enqueueAndProvClaim("p-cancelptr", 4_000)
	checkProv("before cancelPtr", 1, true, clk.NowMS()+4_000)
	if err := tbl.CancelPointer(ctx, ptr); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	checkProv("after cancelPtr", 0, false, 0)

	// J. Verify ReadyEventObserver observed both AwaitingConfirm=true and AwaitingConfirm=false transitions!
	evs := obs.snapshot()
	var sawTrue, sawFalse bool
	for _, ev := range evs {
		if ev.Pointer != ptr {
			continue
		}
		if ev.AwaitingConfirm && ev.ProvisionalCount > 0 && ev.ProvisionalLeaseUntilMS > 0 {
			sawTrue = true
		}
		if sawTrue && !ev.AwaitingConfirm && ev.ProvisionalCount == 0 && ev.ProvisionalLeaseUntilMS == 0 {
			sawFalse = true
		}
	}
	if !sawTrue || !sawFalse {
		t.Fatalf("ReadyEventObserver missing provisional transitions: sawTrue=%v sawFalse=%v (total events=%d)", sawTrue, sawFalse, len(evs))
	}
}

func TestVolatileProvisional_ZeroWAL_ConfirmAcrossPark_AndSequentialPreserve(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(9, 8, 7, 6, 1, 1)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	for i := range 3 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("vol-%d", i)),
			GroupID: gid,
			AtMS:    clk.NowMS(),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	// 1. Volatile ClaimBatch(Provisional: true) advances WAL LSN by 0.
	lsn0 := tbl.AppliedLSN()
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    3,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "w1",
	})
	if err != nil || len(cl.Items) != 3 {
		t.Fatalf("ClaimBatch prov: len=%d err=%v", len(cl.Items), err)
	}
	if got := tbl.AppliedLSN(); got != lsn0 {
		t.Fatalf("volatile ClaimBatch wrote WAL: LSN %d -> %d", lsn0, got)
	}
	for i, it := range cl.Items {
		if !queue.IsVolatileLeaseToken(it.LeaseToken) {
			t.Fatalf("item[%d] token %#x missing volatile bit", i, it.LeaseToken)
		}
	}

	// 2. Volatile UnclaimAndPark with no park advances WAL LSN by 0.
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: ptr,
		Items:   []queue.AckLeaseReq{{ItemIDHash: cl.Items[2].ItemIDHash, LeaseToken: cl.Items[2].LeaseToken}},
	}); err != nil {
		t.Fatalf("UnclaimAndPark no-park: %v", err)
	}
	if got := tbl.AppliedLSN(); got != lsn0 {
		t.Fatalf("volatile UnclaimAndPark(no park) wrote WAL: LSN %d -> %d", lsn0, got)
	}

	// 3. Re-claim item 2 and let it expire via Scavenge -> 0 WAL advance.
	cl2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LeaseTTLMS:  1_000,
		Provisional: true,
		ClientID:    "w1",
	})
	if err != nil || len(cl2.Items) != 1 || cl2.Items[0].ItemIDHash != cl.Items[2].ItemIDHash {
		t.Fatalf("re-claim item 2: len=%d err=%v", len(cl2.Items), err)
	}
	clk.Advance(2 * time.Second)
	scav, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
	if err != nil || scav.Requeued != 1 {
		t.Fatalf("volatile Scavenge: resp=%+v err=%v", scav, err)
	}
	if got := tbl.AppliedLSN(); got != lsn0 {
		t.Fatalf("volatile Scavenge wrote WAL: LSN %d -> %d", lsn0, got)
	}

	// 4. ConfirmLease writes exactly 1 WAL record and succeeds even if pointer was concurrently parked!
	//    Park the pointer while cl.Items[0] is still provisionally held.
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer:      ptr,
		ParkWakeAtMS: clk.NowMS() + 60_000,
	}); err != nil {
		t.Fatalf("park pointer: %v", err)
	}
	lsnAfterPark := tbl.AppliedLSN()
	if lsnAfterPark != lsn0+1 {
		t.Fatalf("park pointer WAL advance: %d -> %d, want +1", lsn0, lsnAfterPark)
	}
	// ConfirmLease(cl.Items[0]) must succeed across the park (OpClaim{Confirm: true} skips ps.parked)
	// and write exactly 1 WAL record.
	cResp, err := tbl.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
			LeaseTTLMS: 30_000,
			ClientID:   "w1",
		}},
	})
	if err != nil || len(cResp.Results) != 1 || cResp.Results[0].Err != nil {
		t.Fatalf("ConfirmLeaseBatch across park: resp=%+v err=%v", cResp, err)
	}
	if got := tbl.AppliedLSN(); got != lsnAfterPark+1 {
		t.Fatalf("ConfirmLeaseBatch WAL advance: %d -> %d, want +1", lsnAfterPark, got)
	}
	firstExp := cResp.Results[0].LeaseExpiresAtMS
	// Idempotent retry of ConfirmLeaseBatch writes 0 WAL records and returns the same expiry.
	lsnAfterConfirm := tbl.AppliedLSN()
	cRetry, err := tbl.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
			LeaseTTLMS: 30_000,
			ClientID:   "w1",
		}},
	})
	if err != nil || len(cRetry.Results) != 1 || cRetry.Results[0].Err != nil || cRetry.Results[0].LeaseExpiresAtMS != firstExp {
		t.Fatalf("idempotent ConfirmLeaseBatch retry: resp=%+v err=%v wantExp=%d", cRetry, err, firstExp)
	}
	if got := tbl.AppliedLSN(); got != lsnAfterConfirm {
		t.Fatalf("idempotent ConfirmLeaseBatch retry wrote WAL: %d -> %d", lsnAfterConfirm, got)
	}

	// 5. Sequential pointer confirm preservation:
	//    Item B (AtMS=200) is provisionally reserved; earlier item A (AtMS=100) arrives;
	//    ConfirmLease(B) must succeed (matching pre-volatile behavior), and ClaimBatch
	//    must NOT claim A while B is in-progress until B is acked.
	seqPtr := makeScopedPtr(9, 8, 7, 6, 1, 2)
	baseMS := clk.NowMS()
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:    seqPtr,
		ItemID:     []byte("seq-B"),
		GroupID:    gid,
		AtMS:       baseMS - 100,
		Sequential: true,
	}); err != nil {
		t.Fatalf("Enqueue seq-B: %v", err)
	}
	seqClaim, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     seqPtr,
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "w-seq",
	})
	if err != nil || len(seqClaim.Items) != 1 {
		t.Fatalf("ClaimBatch seq-B: len=%d err=%v", len(seqClaim.Items), err)
	}
	// Enqueue an earlier item A while B is provisionally held.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:    seqPtr,
		ItemID:     []byte("seq-A"),
		GroupID:    gid,
		AtMS:       baseMS - 200,
		Sequential: true,
	}); err != nil {
		t.Fatalf("Enqueue seq-A: %v", err)
	}
	// Another worker trying to claim seqPtr while B is provisionally reserved gets 0 items.
	if blocked, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: seqPtr, MaxItems: 1, LeaseTTLMS: 5_000}); err != nil || len(blocked.Items) != 0 {
		t.Fatalf("ClaimBatch while seq-B provisionally reserved: len=%d err=%v (want 0)", len(blocked.Items), err)
	}
	// ConfirmLease(seq-B) must succeed despite seq-A having earlier AtMS.
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: seqClaim.Items[0].ItemIDHash,
		LeaseToken: seqClaim.Items[0].LeaseToken,
		LeaseTTLMS: 30_000,
		ClientID:   "w-seq",
	}); err != nil {
		t.Fatalf("ConfirmLease seq-B with earlier seq-A present: %v", err)
	}
	// While seq-B is confirmed in-progress, seq-A still cannot be claimed.
	if blocked, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: seqPtr, MaxItems: 1, LeaseTTLMS: 5_000}); err != nil || len(blocked.Items) != 0 {
		t.Fatalf("ClaimBatch while seq-B confirmed in-progress: len=%d err=%v (want 0)", len(blocked.Items), err)
	}
	// Ack seq-B -> seq-A becomes claimable.
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: seqClaim.Items[0].ItemIDHash,
		LeaseToken: seqClaim.Items[0].LeaseToken,
	}); err != nil {
		t.Fatalf("AckLease seq-B: %v", err)
	}
	nextClaim, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: seqPtr, MaxItems: 1, LeaseTTLMS: 5_000})
	if err != nil || len(nextClaim.Items) != 1 || string(nextClaim.Items[0].ItemID) != "seq-A" {
		t.Fatalf("ClaimBatch after ack seq-B: items=%+v err=%v", nextClaim.Items, err)
	}
}

func TestProvisionalWindowAIMD_PipeliningAndResets(t *testing.T) {
	ctx := context.Background()
	var hub *ReadyHub
	tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		hub = NewReadyHub(o.Clock, 0, 16)
		o.Observer = hub
		o.MaxKHot = 512
	})
	defer func() {
		_ = tbl.Close()
		hub.Close()
	}()

	ptr := makeScopedPtr(11, 12, 13, 14, 1, 77)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	for i := range 400 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("aimd-%d", i)),
			GroupID: gid,
			AtMS:    clk.NowMS(),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	confirmBatch := func(items []queue.ClaimedItem) {
		t.Helper()
		reqs := make([]queue.ConfirmLeaseReq, len(items))
		for i, it := range items {
			reqs[i] = queue.ConfirmLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				LeaseTTLMS: 30_000,
			}
		}
		resp, err := tbl.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{Items: reqs})
		if err != nil {
			t.Fatalf("ConfirmLeaseBatch: %v", err)
		}
		for i, r := range resp.Results {
			if r.Err != nil {
				t.Fatalf("ConfirmLeaseBatch[%d]: %v", i, r.Err)
			}
		}
	}

	// 1. Fresh bucket starts at provLimit = 1: first provisional batch immediately defers.
	b1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 5_000, Provisional: true})
	if err != nil || len(b1.Items) != 32 {
		t.Fatalf("ClaimBatch b1: len=%d err=%v", len(b1.Items), err)
	}
	if !hub.IsAwaitingConfirm(ptr) {
		t.Fatal("fresh bucket must defer in ReadyHub on first provisional batch (provLimit=1)")
	}
	if _, _, _, _, ok := hub.SelectNext(clk.NowMS(), 0); ok {
		t.Fatal("fresh bucket with active provisional batch must not be selectable")
	}

	// 2. Clean ConfirmLeaseBatch grows provLimit from 1 -> 33: next 32-item batch
	//    stays selectable (provisionalCount 32 < 33) so a 2nd executor can pipeline!
	confirmBatch(b1.Items)
	if hub.IsAwaitingConfirm(ptr) {
		t.Fatal("bucket should be selectable immediately after confirming b1")
	}

	b2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 5_000, Provisional: true})
	if err != nil || len(b2.Items) != 32 {
		t.Fatalf("ClaimBatch b2: len=%d err=%v", len(b2.Items), err)
	}
	if hub.IsAwaitingConfirm(ptr) {
		t.Fatal("after 32 clean confirms (provLimit=33), 32 in-flight provisional items must NOT defer bucket")
	}
	if gotPtr, _, _, _, ok := hub.SelectNext(clk.NowMS(), 0); !ok || gotPtr != ptr {
		t.Fatalf("pipelined 2nd executor SelectNext=(%v, %v), want (%v, true)", gotPtr, ok, ptr)
	}

	// 3. Second concurrent batch pushes provisionalCount to 64 >= 33 -> now defers until confirms land.
	b3, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 5_000, Provisional: true})
	if err != nil || len(b3.Items) != 32 {
		t.Fatalf("ClaimBatch b3: len=%d err=%v", len(b3.Items), err)
	}
	if !hub.IsAwaitingConfirm(ptr) {
		t.Fatal("provisionalCount=64 >= provLimit=33 must defer bucket")
	}

	// Confirming b2 drops provisionalCount 64 -> 32 and grows provLimit 33 -> 65 -> immediately un-defers!
	confirmBatch(b2.Items)
	if hub.IsAwaitingConfirm(ptr) {
		t.Fatal("after confirming b2 (provisionalCount=32 < provLimit=65), bucket must immediately un-defer")
	}

	// 4. OpUnclaim snaps provLimit immediately back to 1; since b3 still has 31
	//    provisional items in flight, bucket immediately re-defers!
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: ptr,
		Items:   []queue.AckLeaseReq{{ItemIDHash: b3.Items[0].ItemIDHash, LeaseToken: b3.Items[0].LeaseToken}},
	}); err != nil {
		t.Fatalf("Unclaim b3[0]: %v", err)
	}
	if !hub.IsAwaitingConfirm(ptr) {
		t.Fatal("OpUnclaim must snap provLimit back to 1 and immediately defer while remaining provisional leases exist")
	}

	// Confirm remaining b3 items (31 items -> provLimit grows 1 -> 32), then test ParkBucket reset.
	confirmBatch(b3.Items[1:])
	if hub.IsAwaitingConfirm(ptr) {
		t.Fatal("bucket should be selectable after confirming remaining b3 items")
	}

	// 5. ParkBucket + UnparkBucket resets provLimit back to 1 so post-park probe is strict single-batch.
	if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, WakeAtMS: clk.NowMS() + 1_000}); err != nil {
		t.Fatalf("ParkBucket: %v", err)
	}
	clk.Advance(2 * time.Second)
	if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("PromoteDue: %v", err)
	}
	b4, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 2_000, Provisional: true})
	if err != nil || len(b4.Items) != 1 {
		t.Fatalf("ClaimBatch b4: len=%d err=%v", len(b4.Items), err)
	}
	if !hub.IsAwaitingConfirm(ptr) {
		t.Fatal("post-park bucket must reset provLimit=1 and defer on 1st provisional item")
	}

	// 6. Confirm b4 (provLimit 1 -> 2), claim 2 items, let 1 expire via Scavenge -> resets provLimit back to 1!
	confirmBatch(b4.Items)
	b5, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 1_000, Provisional: true})
	if err != nil || len(b5.Items) != 1 {
		t.Fatalf("ClaimBatch b5: len=%d err=%v", len(b5.Items), err)
	}
	if hub.IsAwaitingConfirm(ptr) {
		t.Fatal("with provLimit=2 and 1 provisional item, bucket should not defer")
	}
	clk.Advance(2 * time.Second)
	if _, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10}); err != nil {
		t.Fatalf("Scavenge: %v", err)
	}
	// Next single provisional claim after provisional expiry scavenge must defer again (provLimit == 1).
	b6, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, Provisional: true})
	if err != nil || len(b6.Items) != 1 {
		t.Fatalf("ClaimBatch b6: len=%d err=%v", len(b6.Items), err)
	}
	if !hub.IsAwaitingConfirm(ptr) {
		t.Fatal("provisional scavenge expiry must reset provLimit=1 so next provisional claim defers")
	}

	// 7. Verify cap at DefaultMaxProvisionalWindow (256).
	confirmBatch(b6.Items)
	for range 10 {
		b, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 5_000, Provisional: true})
		if err != nil {
			t.Fatalf("ClaimBatch ramp: %v", err)
		}
		if len(b.Items) == 0 {
			break
		}
		confirmBatch(b.Items)
	}
	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	gotLimit := st.ptrs[ptr].provLimit
	st.mu.Unlock()
	if gotLimit != DefaultMaxProvisionalWindow {
		t.Fatalf("provLimit=%d, want cap %d", gotLimit, DefaultMaxProvisionalWindow)
	}

	// 8. FIFO sequential queues must NEVER grow provLimit > 1 or allow concurrent provisional claims.
	seqPtr := makeScopedPtr(11, 12, 13, 14, 1, 78)
	for i := range 5 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    seqPtr,
			ItemID:     []byte(fmt.Sprintf("seq-aimd-%d", i)),
			GroupID:    gid,
			AtMS:       clk.NowMS(),
			Sequential: true,
		}); err != nil {
			t.Fatalf("Enqueue seq %d: %v", i, err)
		}
	}
	for i := range 3 {
		sb, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: seqPtr, MaxItems: 4, LeaseTTLMS: 5_000, Provisional: true})
		if err != nil || len(sb.Items) != 1 {
			t.Fatalf("sequential ClaimBatch %d: len=%d err=%v (want 1)", i, len(sb.Items), err)
		}
		confirmBatch(sb.Items)
		// Still in-progress (confirmed, not acked): sequential bucket must not yield a 2nd item.
		sb2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: seqPtr, MaxItems: 4, LeaseTTLMS: 5_000, Provisional: true})
		if err != nil || len(sb2.Items) != 0 {
			t.Fatalf("sequential ClaimBatch while in-prog %d: len=%d err=%v (want 0)", i, len(sb2.Items), err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: sb.Items[0].ItemIDHash, LeaseToken: sb.Items[0].LeaseToken}); err != nil {
			t.Fatalf("AckLease seq %d: %v", i, err)
		}
	}
	seqSt := tbl.stripeOf(seqPtr)
	seqSt.mu.Lock()
	seqLimit := seqSt.ptrs[seqPtr].effectiveProvLimitLocked()
	seqSt.mu.Unlock()
	if seqLimit != 1 {
		t.Fatalf("sequential bucket effectiveProvLimitLocked=%d, want 1", seqLimit)
	}

	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}
}

func TestAIMDProvisionalWindowEdgeCases(t *testing.T) {
	ctx := context.Background()

	// 1. Scavenged canceled provisional lease (OpAckLease{IsScavenge: true})
	//    must reset provLimit back to 1, and CancelPointer must reset provLimit.
	t.Run("scavenged_canceled_provisional_and_cancel_pointer", func(t *testing.T) {
		var hub *ReadyHub
		tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
			hub = NewReadyHub(o.Clock, 0, 16)
			o.Observer = hub
			o.MaxKHot = 512
		})
		defer func() {
			_ = tbl.Close()
			hub.Close()
		}()

		ptr := makeScopedPtr(21, 22, 23, 24, 1, 91)
		gid := makeGroupIDWithTS(clk.NowMS(), 91)
		for i := range 20 {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("scav-cancel-%d", i)),
				GroupID: gid,
				AtMS:    clk.NowMS(),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}

		// Grow provLimit from 1 -> 5 via 4 clean confirms.
		b1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 5_000, Provisional: true})
		if err != nil || len(b1.Items) != 4 {
			t.Fatalf("ClaimBatch b1: len=%d err=%v", len(b1.Items), err)
		}
		for _, it := range b1.Items {
			if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken, LeaseTTLMS: 30_000}); err != nil {
				t.Fatalf("ConfirmLease: %v", err)
			}
		}

		// Claim 2 provisional items with staggered TTLs so only b2a expires during Scavenge
		// (provisionalCount=2 < provLimit=5 -> not awaiting).
		b2a, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 1_000, Provisional: true})
		if err != nil || len(b2a.Items) != 1 {
			t.Fatalf("ClaimBatch b2a: len=%d err=%v", len(b2a.Items), err)
		}
		b2b, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 20_000, Provisional: true})
		if err != nil || len(b2b.Items) != 1 {
			t.Fatalf("ClaimBatch b2b: len=%d err=%v", len(b2b.Items), err)
		}
		if hub.IsAwaitingConfirm(ptr) {
			t.Fatal("expected bucket selectable with provisionalCount=2 < provLimit=5")
		}

		// Advance past b2a expiry: volatile Scavenge releases b2a in DRAM and resets provLimit=1.
		clk.Advance(2 * time.Second)
		scavResp, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
		if err != nil {
			t.Fatalf("Scavenge: %v", err)
		}
		if scavResp.Requeued != 1 {
			t.Fatalf("Scavenge Requeued=%d, want 1", scavResp.Requeued)
		}
		// provLimit must snap back to 1; since b2b is still provisional (count=1 >= 1),
		// ReadyHub must immediately defer the bucket.
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		ps := st.ptrs[ptr]
		var gotLimit int64
		if ps != nil {
			gotLimit = ps.provLimit
		}
		st.mu.Unlock()
		if ps == nil {
			t.Fatal("pointer state unexpectedly pruned")
		}
		if gotLimit != 1 {
			t.Fatalf("scavenged provisional lease must reset provLimit=1, got %d", gotLimit)
		}
		if !hub.IsAwaitingConfirm(ptr) {
			t.Fatal("bucket must defer after scavenged provisional lease snapped provLimit=1 with remaining provisional lease")
		}

		// Confirm b2b (provLimit -> 2), then verify CancelPointer resets provLimit=1.
		if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: b2b.Items[0].ItemIDHash, LeaseToken: b2b.Items[0].LeaseToken, LeaseTTLMS: 20_000}); err != nil {
			t.Fatalf("ConfirmLease b2b: %v", err)
		}
		st.mu.Lock()
		ps = st.ptrs[ptr]
		gotLimit = 0
		if ps != nil {
			gotLimit = ps.provLimit
		}
		st.mu.Unlock()
		if gotLimit != 2 {
			t.Fatalf("expected provLimit=2 before CancelPointer, got %d", gotLimit)
		}
		if err := tbl.CancelPointer(ctx, ptr); err != nil {
			t.Fatalf("CancelPointer: %v", err)
		}
		st.mu.Lock()
		ps = st.ptrs[ptr]
		gotLimit = 0
		if ps != nil {
			gotLimit = ps.provLimit
		}
		st.mu.Unlock()
		if ps != nil && gotLimit != 1 {
			t.Fatalf("CancelPointer must reset provLimit=1, got %d", gotLimit)
		}
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants: %v", err)
		}
	})

	// 2. Requeue with ReplacePayload failing ErrArenaFull must roll back provLimit.
	t.Run("requeue_replace_payload_rollback_preserves_prov_limit", func(t *testing.T) {
		var hub *ReadyHub
		tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
			hub = NewReadyHub(o.Clock, 0, 16)
			o.Observer = hub
			o.ArenaMaxBytes = 256 << 10
		})
		defer func() {
			_ = tbl.Close()
			hub.Close()
		}()

		ptr := makeScopedPtr(21, 22, 23, 24, 1, 92)
		gid := makeGroupIDWithTS(clk.NowMS(), 92)
		for i := range 10 {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("rb-%d", i)),
				GroupID: gid,
				AtMS:    clk.NowMS(),
				Payload: []byte("small"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}

		// Grow provLimit from 1 -> 5.
		b1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 5_000, Provisional: true})
		if err != nil || len(b1.Items) != 4 {
			t.Fatalf("ClaimBatch b1: len=%d err=%v", len(b1.Items), err)
		}
		for _, it := range b1.Items {
			if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken, LeaseTTLMS: 30_000}); err != nil {
				t.Fatalf("ConfirmLease: %v", err)
			}
		}

		// Claim 2 provisional items (provisionalCount=2 < provLimit=5 -> selectable).
		b2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 5_000, Provisional: true})
		if err != nil || len(b2.Items) != 2 {
			t.Fatalf("ClaimBatch b2: len=%d err=%v", len(b2.Items), err)
		}

		// Attempt a Requeue on a confirmed lease (b1[0]) with a payload larger than the
		// entire 256 KiB arena -> ErrArenaFull.
		huge := make([]byte, 512<<10)
		rqErr := tbl.Requeue(ctx, queue.RequeueReq{
			ItemIDHash:     b1.Items[0].ItemIDHash,
			LeaseToken:     b1.Items[0].LeaseToken,
			NewAtMS:        clk.NowMS(),
			ReplacePayload: true,
			Payload:        huge,
		})
		if rqErr == nil {
			t.Fatal("expected Requeue with oversized payload to fail")
		}

		// provLimit must be restored to 5 and ReadyHub must remain un-deferred!
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		gotLimit := st.ptrs[ptr].provLimit
		gotProv := st.ptrs[ptr].provisionalCount
		st.mu.Unlock()
		if gotLimit != 5 || gotProv != 2 {
			t.Fatalf("after failed Requeue rollback: provLimit=%d provisionalCount=%d, want 5, 2", gotLimit, gotProv)
		}
		if hub.IsAwaitingConfirm(ptr) {
			t.Fatal("failed Requeue rollback must not desync ReadyHub into awaitingConfirm")
		}
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants: %v", err)
		}
	})

	// 3. Unhydrated cold-evicted delta transitions (!coldMetaLoaded && !canBeReady):
	//    - AckLease dropping provisionalCount below provLimit (still > 0) un-defers ReadyHub + wakes external ready
	//    - OpUnclaim/Requeue to L0 snapping provLimit=1 while provisionalCount >= 1 defers existing ReadyHub entry
	//    - Metadata-only delta does NOT admit a phantom entry when pointer is absent from ReadyHub
	t.Run("unhydrated_delta_awaiting_transitions", func(t *testing.T) {
		var hub *ReadyHub
		tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
			hub = NewReadyHub(o.Clock, 0, 16)
			o.Observer = hub
			o.MaxKHot = 512
		})
		defer func() {
			_ = tbl.Close()
			hub.Close()
		}()

		ptr := makeScopedPtr(21, 22, 23, 24, 1, 93)
		gid := makeGroupIDWithTS(clk.NowMS(), 93)
		for i := range 6 {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("uh-%d", i)),
				GroupID: gid,
				AtMS:    clk.NowMS(),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}

		// Grow provLimit from 1 -> 3 via 2 confirms, then claim all remaining 4 items provisionally
		// so hot backlog becomes 0 (canBeReady == false) while provisionalCount == 4 >= provLimit (3).
		b1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 5_000, Provisional: true})
		if err != nil || len(b1.Items) != 2 {
			t.Fatalf("ClaimBatch b1: len=%d err=%v", len(b1.Items), err)
		}
		for _, it := range b1.Items {
			if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken, LeaseTTLMS: 30_000}); err != nil {
				t.Fatalf("ConfirmLease: %v", err)
			}
		}
		b2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 5_000, Provisional: true})
		if err != nil || len(b2.Items) != 4 {
			t.Fatalf("ClaimBatch b2: len=%d err=%v", len(b2.Items), err)
		}

		// Simulate unhydrated cold-evicted delta: coldMetaLoaded=false, hot empty,
		// and ReadyHub holding the evicted cold base entry as deferred.
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		ps := st.ptrs[ptr]
		ps.coldMetaLoaded = false
		st.mu.Unlock()
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:                    queue.ReadyEventReady,
			Pointer:                 ptr,
			MinAtMS:                 clk.NowMS(),
			Count:                   100,
			Priority:                queue.DefaultScopePriority,
			ProvisionalCount:        4,
			AwaitingConfirm:         true,
			ProvisionalLeaseUntilMS: clk.NowMS() + 5_000,
			EventSeq:                tbl.readyGen.Add(1),
		})
		if !hub.IsAwaitingConfirm(ptr) {
			t.Fatal("precondition: ReadyHub entry should be deferred")
		}

		// Confirm 2 provisional items -> provisionalCount drops 4 -> 2 (< provLimit) while still > 0!
		// Must un-defer the ReadyHub entry immediately and bump externalGen.
		extBefore := hub.ExternalGen()
		if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: b2.Items[0].ItemIDHash, LeaseToken: b2.Items[0].LeaseToken, LeaseTTLMS: 30_000}); err != nil {
			t.Fatalf("ConfirmLease b2[0]: %v", err)
		}
		if hub.IsAwaitingConfirm(ptr) {
			t.Fatal("after ConfirmLease b2[0] (provisionalCount=3 < provLimit=4), must un-defer ReadyHub")
		}
		if hub.ExternalGen() == extBefore {
			t.Fatal("unhydrated delta awaitingConfirm true->false must call NotifyExternalReady")
		}

		// Now UnclaimAndPark b2[1] (no park):
		// provLimit snaps 4 -> 1 while b2[2..3] are still provisional (count=2 >= 1) -> must defer ReadyHub!
		if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
			Pointer: ptr,
			Items:   []queue.AckLeaseReq{{ItemIDHash: b2.Items[1].ItemIDHash, LeaseToken: b2.Items[1].LeaseToken}},
		}); err != nil {
			t.Fatalf("UnclaimAndPark b2[1]: %v", err)
		}
		if !hub.IsAwaitingConfirm(ptr) {
			t.Fatal("unhydrated delta UnclaimAndPark snapping provLimit=1 with remaining provisional leases must defer ReadyHub")
		}

		// Verify metadata-only delta never admits a phantom entry if pointer is absent from ReadyHub.
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: ptr, EventSeq: tbl.readyGen.Add(1)})
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:                    queue.ReadyEventReady,
			Pointer:                 ptr,
			MinAtMS:                 math.MaxInt64,
			Count:                   0,
			Priority:                queue.DefaultScopePriority,
			ProvisionalCount:        1,
			AwaitingConfirm:         true,
			ProvisionalLeaseUntilMS: clk.NowMS() + 5_000,
			IsDelta:                 true,
			EventSeq:                tbl.readyGen.Add(1),
		})
		if hub.Len() != 0 {
			t.Fatalf("metadata-only IsDelta with MinAtMS=MaxInt64 must not admit phantom entry, got hub.Len()=%d", hub.Len())
		}
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants: %v", err)
		}
	})
}

func TestReadyHub_IgnoresOutOfOrderReadyEventsByEventSeq(t *testing.T) {
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	hub := NewReadyHub(clk, 0, 16)
	defer hub.Close()

	ptr := makeScopedPtr(31, 32, 33, 34, 1, 99)
	now := clk.NowMS()

	// Newer event admits pointer as selectable (not awaiting confirm).
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:            queue.ReadyEventReady,
		Pointer:         ptr,
		MinAtMS:         now,
		Count:           1,
		Priority:        queue.DefaultScopePriority,
		AwaitingConfirm: false,
		EventSeq:        10,
	})
	if hub.Len() != 1 || hub.IsAwaitingConfirm(ptr) {
		t.Fatalf("expected admitted selectable pointer, len=%d awaiting=%v", hub.Len(), hub.IsAwaitingConfirm(ptr))
	}

	// Out-of-order stale Empty (EventSeq=5 < 10) must be ignored.
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:     queue.ReadyEventEmpty,
		Pointer:  ptr,
		EventSeq: 5,
	})
	if hub.Len() != 1 {
		t.Fatalf("stale ReadyEventEmpty(seq=5) evicted seq=10 entry, len=%d", hub.Len())
	}

	// Out-of-order stale Ready with AwaitingConfirm=true (EventSeq=8 < 10) must be ignored.
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:                    queue.ReadyEventReady,
		Pointer:                 ptr,
		MinAtMS:                 now,
		Count:                   1,
		Priority:                queue.DefaultScopePriority,
		ProvisionalCount:        1,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: now + 5_000,
		EventSeq:                8,
	})
	if hub.IsAwaitingConfirm(ptr) {
		t.Fatal("stale ReadyEventReady(seq=8, AwaitingConfirm=true) overwrote seq=10 selectable state")
	}

	// Newer Empty (EventSeq=11 > 10) must evict cleanly.
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:     queue.ReadyEventEmpty,
		Pointer:  ptr,
		EventSeq: 11,
	})
	if hub.Len() != 0 {
		t.Fatalf("newer ReadyEventEmpty(seq=11) did not evict entry, len=%d", hub.Len())
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}
}

func TestClaimWorkReplayCache_RecordIfGenAndVerifyBeforeRecordRollback(t *testing.T) {
	ctx := context.Background()
	var hub *ReadyHub
	tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		hub = NewReadyHub(o.Clock, 0, 16)
		o.Observer = hub
	})
	defer func() {
		_ = tbl.Close()
		hub.Close()
	}()

	replay := NewClaimWorkReplayCache(16)
	ptr := makeScopedPtr(41, 42, 43, 44, 1, 7)
	now := clk.NowMS()
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		GroupID: makeGroupIDWithTS(now, 1),
		ItemID:  []byte("cw-rollback-1"),
		AtMS:    now,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// RecordIfGen must refuse to store after Clear() bumps clearGen.
	gen0 := replay.Gen()
	replay.Clear()
	if replay.RecordIfGen(gen0, ClaimWorkNonceKey{OwnerID: [16]byte{1}, Seq: 1}, queue.ClaimWorkResp{
		Pointer: ptr,
		Items:   []queue.ClaimedItem{{ItemIDHash: queue.HashItemID([]byte("x")), LeaseToken: 1, LeaseExpiresAtMS: now + 5_000}},
	}, now+5_000, now) {
		t.Fatal("RecordIfGen succeeded after Clear()")
	}
	if replay.Len() != 0 {
		t.Fatalf("replay.Len() = %d after rejected RecordIfGen, want 0", replay.Len())
	}

	// VerifyBeforeRecord failure must roll back volatile reservation and leave Replay unpoisoned.
	req := queue.ClaimWorkReq{
		OwnerID:     [16]byte{9},
		Seq:         42,
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
		MaxWait:     50 * time.Millisecond,
	}
	_, err := RunClaimWork(ctx, ClaimWorkDeps{
		Clock:              clk,
		Hub:                hub,
		WithTable:          func(fn func(*Table) error) error { return fn(tbl) },
		Replay:             replay,
		VerifyBeforeRecord: func() error { return queue.ErrFenced },
	}, req)
	if !errors.Is(err, queue.ErrFenced) {
		t.Fatalf("RunClaimWork with failing VerifyBeforeRecord: got %v, want ErrFenced", err)
	}
	if tbl.prov.Len() != 0 {
		t.Fatalf("prov.Len() = %d after VerifyBeforeRecord rollback, want 0", tbl.prov.Len())
	}
	if replay.Len() != 0 {
		t.Fatalf("replay.Len() = %d after VerifyBeforeRecord rollback, want 0", replay.Len())
	}

	// Retry with same nonce succeeds cleanly once primary check passes.
	resp, err := RunClaimWork(ctx, ClaimWorkDeps{
		Clock:     clk,
		Hub:       hub,
		WithTable: func(fn func(*Table) error) error { return fn(tbl) },
		Replay:    replay,
	}, req)
	if err != nil || len(resp.Items) != 1 {
		t.Fatalf("retry RunClaimWork: len=%d err=%v", len(resp.Items), err)
	}
	if replay.Len() != 1 {
		t.Fatalf("replay.Len() = %d after clean claim, want 1", replay.Len())
	}
}

func TestVolatileClaimBatch_ExpiredParkSequentialPreservesGuards(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	seqPtr := makeScopedPtr(51, 52, 53, 54, 1, 88)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	for i := range 2 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    seqPtr,
			GroupID:    gid,
			ItemID:     []byte(fmt.Sprintf("seq-unpark-%d", i)),
			AtMS:       clk.NowMS(),
			Sequential: true,
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	// Claim & confirm item 0 so sequential pointer has inProgCount=1.
	c0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: seqPtr, MaxItems: 1, LeaseTTLMS: 30_000, Provisional: true})
	if err != nil || len(c0.Items) != 1 {
		t.Fatalf("ClaimBatch 0: len=%d err=%v", len(c0.Items), err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: c0.Items[0].ItemIDHash,
		LeaseToken: c0.Items[0].LeaseToken,
		LeaseTTLMS: 30_000,
	}); err != nil {
		t.Fatalf("ConfirmLease 0: %v", err)
	}

	// Park the pointer, then advance past park expiry so ClaimBatch(Provisional:true)
	// exercises the needUnpark -> re-loop path while inProgCount == 1.
	if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: seqPtr, WakeAtMS: clk.NowMS() + 1_000}); err != nil {
		t.Fatalf("ParkBucket: %v", err)
	}
	clk.Advance(2 * time.Second)
	c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: seqPtr, MaxItems: 1, LeaseTTLMS: 10_000, Provisional: true})
	if err != nil {
		t.Fatalf("ClaimBatch while sequential inProg after expired park: %v", err)
	}
	if len(c1.Items) != 0 {
		t.Fatalf("sequential pointer claimed %d items while item 0 still in-progress after unpark", len(c1.Items))
	}

	// Ack item 0 -> now item 1 is claimable.
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c0.Items[0].ItemIDHash, LeaseToken: c0.Items[0].LeaseToken}); err != nil {
		t.Fatalf("AckLease 0: %v", err)
	}
	c2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: seqPtr, MaxItems: 1, LeaseTTLMS: 10_000, Provisional: true})
	if err != nil || len(c2.Items) != 1 {
		t.Fatalf("ClaimBatch 1 after ack: len=%d err=%v", len(c2.Items), err)
	}
}
