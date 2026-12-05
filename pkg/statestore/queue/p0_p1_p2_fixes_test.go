package queue

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

type recordingReadyObserver struct {
	mu     sync.Mutex
	events []ReadyEvent
}

func (o *recordingReadyObserver) OnPointerReady(ptr PointerKey, minAtMS int64, count int64) {}
func (o *recordingReadyObserver) OnPointerEmpty(ptr PointerKey)                              {}
func (o *recordingReadyObserver) OnPointerParked(ptr PointerKey, wakeAtMS int64)             {}

func (o *recordingReadyObserver) OnReadyEvent(ev ReadyEvent) {
	o.mu.Lock()
	o.events = append(o.events, ev)
	o.mu.Unlock()
}

func (o *recordingReadyObserver) snapshot() []ReadyEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]ReadyEvent, len(o.events))
	copy(out, o.events)
	return out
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
	enq, err := sh1.Table().Enqueue(ctx, EnqueueReq{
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
	clm, err := sh1.Table().ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(clm.Items) != 1 {
		t.Fatalf("ClaimBatch: len=%d err=%v", len(clm.Items), err)
	}
	if clm.Items[0].Attempt != 4 {
		t.Fatalf("claimed Attempt = %d, want 4", clm.Items[0].Attempt)
	}

	// 2. Requeue with Attempt == nil (backward-compatible default increment: 4 -> 5).
	if err := sh1.Table().Requeue(ctx, RequeueReq{
		ItemIDHash: enq.ItemIDHash,
		LeaseToken: clm.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("Requeue(nil Attempt): %v", err)
	}
	clm2, err := sh1.Table().ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(clm2.Items) != 1 {
		t.Fatalf("ClaimBatch 2: len=%d err=%v", len(clm2.Items), err)
	}
	if clm2.Items[0].Attempt != 5 {
		t.Fatalf("claimed Attempt after nil Requeue = %d, want 5", clm2.Items[0].Attempt)
	}

	// 3. Requeue with explicit Attempt = 9 (and ReplacePayload).
	explicit9 := uint32(9)
	if err := sh1.Table().Requeue(ctx, RequeueReq{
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
	if _, err := sh1.Table().Enqueue(ctx, EnqueueReq{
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
	got, err := sh2.Table().ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 10_000})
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

	// 5. Explicit Attempt=0 on provisional lease requeue sets Attempt=0.
	clmProv, err := sh2.Table().Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-prov-attempt"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
		Attempt: 3,
	})
	if err != nil {
		t.Fatalf("Enqueue prov: %v", err)
	}
	cp, err := sh2.Table().ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, Provisional: true})
	if err != nil || len(cp.Items) != 1 {
		t.Fatalf("ClaimBatch prov: len=%d err=%v", len(cp.Items), err)
	}
	zero := uint32(0)
	if err := sh2.Table().Requeue(ctx, RequeueReq{
		ItemIDHash: clmProv.ItemIDHash,
		LeaseToken: cp.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
		Attempt:    &zero,
	}); err != nil {
		t.Fatalf("Requeue prov Attempt=0: %v", err)
	}
	cp2, err := sh2.Table().ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000})
	if err != nil || len(cp2.Items) != 1 || cp2.Items[0].Attempt != 0 {
		t.Fatalf("after explicit Attempt=0 requeue: len=%d attempt=%d err=%v", len(cp2.Items), cp2.Items[0].Attempt, err)
	}
}

// ============================================================================
// 2. ListPointers across ALL pointer states and ScopePath levels
// ============================================================================

func TestListPointers_AllStatesAndScopeLevels(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	ptrHot := makeScopedPtr(1, 10, 100, 1, 1, 1)
	ptrL0Only := makeScopedPtr(1, 10, 100, 2, 1, 2)
	ptrParked := makeScopedPtr(1, 10, 101, 3, 1, 3)
	ptrPaused := makeScopedPtr(1, 20, 200, 4, 1, 4)
	ptrSeqBusy := makeScopedPtr(2, 30, 210, 5, 1, 5)
	ptrProv := makeScopedPtr(2, 30, 210, 6, 1, 6)

	// Hot pointer.
	if _, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptrHot, ItemID: []byte("hot"), GroupID: gid, AtMS: now}); err != nil {
		t.Fatalf("enqueue hot: %v", err)
	}
	// L0-only future pointer (beyond L0ImmediateHorizonMS).
	futureAt := now + L0ImmediateHorizonMS + 60_000
	if _, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptrL0Only, ItemID: []byte("l0"), GroupID: gid, AtMS: futureAt}); err != nil {
		t.Fatalf("enqueue l0: %v", err)
	}
	// Parked pointer.
	enqPark, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptrParked, ItemID: []byte("park"), GroupID: gid, AtMS: now})
	if err != nil {
		t.Fatalf("enqueue park: %v", err)
	}
	clmPark, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrParked, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(clmPark.Items) != 1 {
		t.Fatalf("claim park: len=%d err=%v", len(clmPark.Items), err)
	}
	if err := tbl.UnclaimAndPark(ctx, UnclaimAndParkReq{
		Pointer:      ptrParked,
		Items:        []AckLeaseReq{{ItemIDHash: enqPark.ItemIDHash, LeaseToken: clmPark.Items[0].LeaseToken}},
		ParkWakeAtMS: now + 3_000,
	}); err != nil {
		t.Fatalf("UnclaimAndPark: %v", err)
	}
	// Paused pointer.
	if _, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptrPaused, ItemID: []byte("paused"), GroupID: gid, AtMS: now}); err != nil {
		t.Fatalf("enqueue paused: %v", err)
	}
	if err := tbl.PauseScope(ctx, PauseScopeReq{Level: ScopeLevelL4, ScopeID: ptrPaused.Scope.L4}); err != nil {
		t.Fatalf("PauseScope: %v", err)
	}
	// Sequential-busy pointer.
	if _, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptrSeqBusy, ItemID: []byte("seq"), GroupID: gid, AtMS: now}); err != nil {
		t.Fatalf("enqueue seq: %v", err)
	}
	if clmSeq, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrSeqBusy, MaxItems: 1, LeaseTTLMS: 10_000, Sequential: true}); err != nil || len(clmSeq.Items) != 1 {
		t.Fatalf("claim seq: len=%d err=%v", len(clmSeq.Items), err)
	}
	// Provisional-held pointer.
	if _, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptrProv, ItemID: []byte("prov"), GroupID: gid, AtMS: now}); err != nil {
		t.Fatalf("enqueue prov: %v", err)
	}
	if clmProv, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrProv, MaxItems: 1, LeaseTTLMS: 7_000, Provisional: true}); err != nil || len(clmProv.Items) != 1 {
		t.Fatalf("claim prov: len=%d err=%v", len(clmProv.Items), err)
	}

	// level == 0 returns ALL 6 active pointers!
	all := tbl.ListPointers(ScopePath{}, 0)
	if len(all) != 6 {
		t.Fatalf("ListPointers(level=0) len = %d, want 6", len(all))
	}
	byPtr := make(map[PointerKey]PointerSummary, len(all))
	for _, s := range all {
		byPtr[s.Pointer] = s
	}

	if s := byPtr[ptrHot]; s.HotCount != 1 || s.Paused || s.Parked || s.Sequential {
		t.Fatalf("ptrHot summary unexpected: %+v", s)
	}
	if s := byPtr[ptrL0Only]; s.L0Count != 1 || s.HotCount != 0 || s.MinAtMS != futureAt {
		t.Fatalf("ptrL0Only summary unexpected: %+v", s)
	}
	if s := byPtr[ptrParked]; !s.Parked || s.ParkWakeAtMS != now+3_000 || s.HotCount != 1 {
		t.Fatalf("ptrParked summary unexpected: %+v", s)
	}
	if s := byPtr[ptrPaused]; !s.Paused || s.HotCount != 1 {
		t.Fatalf("ptrPaused summary unexpected: %+v", s)
	}
	if s := byPtr[ptrSeqBusy]; !s.Sequential || s.InProgCount != 1 {
		t.Fatalf("ptrSeqBusy summary unexpected: %+v", s)
	}
	if s := byPtr[ptrProv]; s.ProvisionalCount != 1 || !s.AwaitingConfirm || s.HoldUntilMS != now+7_000 {
		t.Fatalf("ptrProv summary unexpected: %+v", s)
	}

	// Scope level filtering: L1=1 -> 4 pointers; L2=10 -> 3 pointers; L3=100 -> 2 pointers; L4=ptrHot.L4 -> 1 pointer.
	if got := tbl.ListPointers(ptrHot.Scope, ScopeLevelL1); len(got) != 4 {
		t.Fatalf("ListPointers(L1=1) len = %d, want 4", len(got))
	}
	if got := tbl.ListPointers(ptrHot.Scope, ScopeLevelL2); len(got) != 3 {
		t.Fatalf("ListPointers(L2=10) len = %d, want 3", len(got))
	}
	if got := tbl.ListPointers(ptrHot.Scope, ScopeLevelL3); len(got) != 2 {
		t.Fatalf("ListPointers(L3=100) len = %d, want 2", len(got))
	}
	if got := tbl.ListPointers(ptrHot.Scope, ScopeLevelL4); len(got) != 1 || got[0].Pointer != ptrHot {
		t.Fatalf("ListPointers(L4=ptrHot) unexpected: %+v", got)
	}
}

// ============================================================================
// 3. Provisional hold tracking across ALL lifecycle transitions & ReadyObserver
// ============================================================================

func TestProvisionalHoldTracking_AllTransitionsAndReadyObserver(t *testing.T) {
	ctx := context.Background()
	obs := &recordingReadyObserver{}
	tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.Observer = obs
	})
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(5, 6, 7, 8, 1, 55)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	checkProv := func(label string, wantCount int64, wantAwaiting bool, wantHold int64) {
		t.Helper()
		if vs := tbl.VerifyWatchdogInvariants(clk.NowMS()); len(vs) > 0 {
			t.Fatalf("%s: VerifyWatchdogInvariants violations: %+v", label, vs)
		}
		summaries := tbl.ListPointers(ptr.Scope, ScopeLevelL4)
		var got PointerSummary
		if len(summaries) > 0 {
			got = summaries[0]
		}
		if got.ProvisionalCount != wantCount || got.AwaitingConfirm != wantAwaiting || got.HoldUntilMS != wantHold {
			t.Fatalf("%s: summary=(count=%d awaiting=%v hold=%d), want (%d, %v, %d)",
				label, got.ProvisionalCount, got.AwaitingConfirm, got.HoldUntilMS,
				wantCount, wantAwaiting, wantHold)
		}
	}

	enqueueAndProvClaim := func(id string, ttlMS int64) ClaimedItem {
		t.Helper()
		if _, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptr, ItemID: []byte(id), GroupID: gid, AtMS: clk.NowMS()}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
		c, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: ttlMS, Provisional: true})
		if err != nil || len(c.Items) != 1 {
			t.Fatalf("ClaimBatch prov %s: len=%d err=%v", id, len(c.Items), err)
		}
		return c.Items[0]
	}

	// A. Two simultaneous provisional claims -> conservative upper-bound HoldUntilMS
	//    while provisionalCount > 0 (O(1), no full-shard inProg scan), clearing to 0
	//    immediately once the last provisional lease confirms!
	now := clk.NowMS()
	p1 := enqueueAndProvClaim("p-confirm-1", 5_000)
	checkProv("after prov1", 1, true, now+5_000)

	p2 := enqueueAndProvClaim("p-confirm-2", 9_000)
	checkProv("after prov2", 2, true, now+9_000)

	// Confirm p2 -> provisionalCount drops 2 -> 1 while HoldUntilMS stays at the
	// batch's conservative upper bound (now+9s) in O(1) without scanning inProg.
	if err := tbl.ConfirmLease(ctx, ConfirmLeaseReq{ItemIDHash: p2.ItemIDHash, LeaseToken: p2.LeaseToken, LeaseTTLMS: 30_000}); err != nil {
		t.Fatalf("ConfirmLease p2: %v", err)
	}
	checkProv("after confirm p2", 1, true, now+9_000)

	// ExtendLease(Confirm=true) on p1 -> transitions 1 -> 0 and immediately clears HoldUntilMS to 0!
	if err := tbl.ExtendLease(ctx, ExtendLeaseReq{ItemIDHash: p1.ItemIDHash, LeaseToken: p1.LeaseToken, NewLeaseTTLMS: 30_000, Confirm: true}); err != nil {
		t.Fatalf("ExtendLease confirm p1: %v", err)
	}
	checkProv("after extend confirm p1", 0, false, 0)

	// Clean up p1 & p2.
	_ = tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: p1.ItemIDHash, LeaseToken: p1.LeaseToken})
	_ = tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: p2.ItemIDHash, LeaseToken: p2.LeaseToken})

	// B. AckLease directly on provisional lease.
	pAck := enqueueAndProvClaim("p-ack", 4_000)
	checkProv("before ack", 1, true, clk.NowMS()+4_000)
	if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: pAck.ItemIDHash, LeaseToken: pAck.LeaseToken}); err != nil {
		t.Fatalf("AckLease prov: %v", err)
	}
	checkProv("after ack", 0, false, 0)

	// C. CommitLease directly on provisional lease.
	pCommit := enqueueAndProvClaim("p-commit", 4_000)
	checkProv("before commit", 1, true, clk.NowMS()+4_000)
	if _, err := tbl.CommitLease(ctx, CommitLeaseReq{
		Ack: AckLeaseReq{ItemIDHash: pCommit.ItemIDHash, LeaseToken: pCommit.LeaseToken},
	}); err != nil {
		t.Fatalf("CommitLease prov: %v", err)
	}
	checkProv("after commit", 0, false, 0)

	// D. UnclaimAndPark on provisional lease.
	pPark := enqueueAndProvClaim("p-park", 4_000)
	checkProv("before unclaim", 1, true, clk.NowMS()+4_000)
	if err := tbl.UnclaimAndPark(ctx, UnclaimAndParkReq{
		Pointer:      ptr,
		Items:        []AckLeaseReq{{ItemIDHash: pPark.ItemIDHash, LeaseToken: pPark.LeaseToken}},
		ParkWakeAtMS: clk.NowMS() + 1_000,
	}); err != nil {
		t.Fatalf("UnclaimAndPark prov: %v", err)
	}
	checkProv("after unclaim", 0, false, 0)
	clk.Advance(2 * time.Second)
	_, _ = tbl.PromoteDue(ctx, clk.NowMS())
	// Drain pPark.
	if cl, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000}); err == nil && len(cl.Items) == 1 {
		_ = tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken})
	}

	// E. Requeue on provisional lease.
	pReq := enqueueAndProvClaim("p-req", 4_000)
	checkProv("before requeue", 1, true, clk.NowMS()+4_000)
	if err := tbl.Requeue(ctx, RequeueReq{ItemIDHash: pReq.ItemIDHash, LeaseToken: pReq.LeaseToken, NewAtMS: clk.NowMS()}); err != nil {
		t.Fatalf("Requeue prov: %v", err)
	}
	checkProv("after requeue", 0, false, 0)
	if cl, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000}); err == nil && len(cl.Items) == 1 {
		_ = tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken})
	}

	// F. Scavenge expiry on provisional lease.
	_ = enqueueAndProvClaim("p-scav", 2_000)
	checkProv("before scavenge", 1, true, clk.NowMS()+2_000)
	clk.Advance(3 * time.Second)
	if _, err := tbl.Scavenge(ctx, ScavengeReq{MaxItems: 100}); err != nil {
		t.Fatalf("Scavenge: %v", err)
	}
	checkProv("after scavenge", 0, false, 0)
	if cl, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000}); err == nil && len(cl.Items) == 1 {
		_ = tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken})
	}

	// G. CancelItem on provisional lease.
	pCancel := enqueueAndProvClaim("p-cancel", 4_000)
	checkProv("before cancelItem", 1, true, clk.NowMS()+4_000)
	if err := tbl.CancelItem(ctx, CancelItemReq{Pointer: ptr, ItemIDHash: pCancel.ItemIDHash, GroupID: gid}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	checkProv("after cancelItem", 0, false, 0)

	// H. MutateItemByID(Delete=true) on provisional lease.
	pMutDel := enqueueAndProvClaim("p-mutdel", 4_000)
	checkProv("before mutate delete", 1, true, clk.NowMS()+4_000)
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{ItemIDHash: pMutDel.ItemIDHash, Delete: true}); err != nil {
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
		if ev.AwaitingConfirm && ev.ProvisionalCount > 0 && ev.HoldUntilMS > 0 {
			sawTrue = true
		}
		if sawTrue && !ev.AwaitingConfirm && ev.ProvisionalCount == 0 && ev.HoldUntilMS == 0 {
			sawFalse = true
		}
	}
	if !sawTrue || !sawFalse {
		t.Fatalf("ReadyEventObserver missing provisional transitions: sawTrue=%v sawFalse=%v (total events=%d)", sawTrue, sawFalse, len(evs))
	}
}

func TestProvisionalHoldTracking_CheckpointRestore(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(9101))
	coldFS := sim.NewSimFS(sim.NewRand(9102))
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
	ptr := makeScopedPtr(9, 8, 7, 6, 1, 1)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	if _, err := sh1.Table().Enqueue(ctx, EnqueueReq{Pointer: ptr, ItemID: []byte("prov-ckpt"), GroupID: gid, AtMS: clk.NowMS()}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	clm, err := sh1.Table().ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 12_000, Provisional: true})
	if err != nil || len(clm.Items) != 1 {
		t.Fatalf("ClaimBatch: len=%d err=%v", len(clm.Items), err)
	}
	wantHold := clk.NowMS() + 12_000
	if _, err := sh1.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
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
	if vs := sh2.Table().VerifyWatchdogInvariants(clk.NowMS()); len(vs) > 0 {
		t.Fatalf("VerifyWatchdogInvariants after restore: %+v", vs)
	}
	list := sh2.ListPointers(ptr.Scope, ScopeLevelL4)
	if len(list) != 1 || list[0].ProvisionalCount != 1 || !list[0].AwaitingConfirm || list[0].HoldUntilMS != wantHold {
		t.Fatalf("restored pointer summary unexpected: %+v (want hold=%d)", list, wantHold)
	}
}

// ============================================================================
// 4. seenRing bounded eviction, Snapshot pruning, & MutateItemByID(Delete+TTL)
// ============================================================================

func TestSeenRing_BoundedEvictionAndMutateDeleteIdempotency(t *testing.T) {
	// 1. Direct unit test of deterministic oldest-bucket eviction and Snapshot pruning.
	r := newSeenRing()
	r.maxEntries = 4
	r.Add(1, 120, 60) // bucket 2
	r.Add(2, 125, 60) // bucket 2
	r.Add(3, 180, 60) // bucket 3
	r.Add(4, 240, 60) // bucket 4
	if r.Len() != 4 {
		t.Fatalf("Len = %d, want 4", r.Len())
	}
	// Adding 5th entry deterministically evicts oldest minute bucket (bucket 2: items 1 and 2).
	r.Add(5, 300, 60) // bucket 5
	if r.Contains(1, 60) || r.Contains(2, 60) {
		t.Fatalf("expected oldest bucket (items 1,2) evicted")
	}
	if !r.Contains(3, 60) || !r.Contains(4, 60) || !r.Contains(5, 60) {
		t.Fatalf("expected newer items 3,4,5 retained")
	}
	// Snapshot after replicated Prune(200) drops expired item 3 (expSec=180 <= 200).
	r.Prune(200)
	snap, maxSec := r.Snapshot()
	if len(snap) != 2 || maxSec != 200 {
		t.Fatalf("Snapshot() after Prune(200) len = %d maxSec = %d, want 2, 200 (items 4,5)", len(snap), maxSec)
	}
	// MaxSeenRingTTLMS must be 30 minutes.
	if MaxSeenRingTTLMS != 30*60*1000 {
		t.Fatalf("MaxSeenRingTTLMS = %d, want %d", MaxSeenRingTTLMS, 30*60*1000)
	}

	// 2. MutateItemByID(Delete=true, IdempotencyTTLMS) records ONLY when item existed.
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(1, 2, 3, 4, 1, 1)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	missingHash := HashItemID([]byte("never-existed"))
	err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash:       missingHash,
		Delete:           true,
		IdempotencyTTLMS: 60_000,
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("MutateItemByID(missing) err = %v, want ErrNotFound", err)
	}
	// Must NOT have poisoned seenRing!
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("never-existed"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("Enqueue after ErrNotFound delete failed (seenRing poisoned!): %v", err)
	}

	// Now delete the existing item with IdempotencyTTLMS -> MUST record in seenRing!
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash:       missingHash,
		Delete:           true,
		IdempotencyTTLMS: 60_000,
	}); err != nil {
		t.Fatalf("MutateItemByID(existing) err = %v", err)
	}
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("never-existed"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
	}); !errors.Is(err, ErrIdempotentDuplicate) {
		t.Fatalf("Enqueue after existing delete with TTL: err = %v, want ErrIdempotentDuplicate", err)
	}
}

// ============================================================================
// 5. Checkpoint v4 bounds checking and malformed Explicit flag rejection
// ============================================================================

func TestCheckpointV4_BoundsAndMalformedRejection(t *testing.T) {
	base := ckptSnapshot{
		NextLeaseToken: 10,
	}
	raw := encodeCheckpointPayload(&base)
	// Sanity: valid empty v4 checkpoint decodes cleanly.
	if _, err := decodeCheckpointPayload(raw); err != nil {
		t.Fatalf("decode valid base: %v", err)
	}

	// 1. Corrupt SeenEntries count (last 12 bytes are: SeenCount(4) + ScopePrioCount(4) + PausedCount(4)).
	corruptSeen := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint32(corruptSeen[len(corruptSeen)-12:len(corruptSeen)-8], 0x7fffffff)
	if _, err := decodeCheckpointPayload(corruptSeen); err == nil {
		t.Fatalf("expected error on huge SeenEntries count")
	}

	// 2. Corrupt ScopePriorities count.
	corruptPrio := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint32(corruptPrio[len(corruptPrio)-8:len(corruptPrio)-4], 0x7fffffff)
	if _, err := decodeCheckpointPayload(corruptPrio); err == nil {
		t.Fatalf("expected error on huge ScopePriorities count")
	}

	// 3. Corrupt PausedScopes count.
	corruptPaused := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint32(corruptPaused[len(corruptPaused)-4:], 0x7fffffff)
	if _, err := decodeCheckpointPayload(corruptPaused); err == nil {
		t.Fatalf("expected error on huge PausedScopes count")
	}

	// 4. Reject Explicit byte > 1 in ScopePriorities.
	withPrio := base
	withPrio.ScopePriorities = []ckptScopePriority{{
		Level:    ScopeLevelL4,
		ScopeID:  makeScopeID(7),
		Priority: 100,
		Version:  1,
		Explicit: true,
	}}
	rawPrio := encodeCheckpointPayload(&withPrio)
	// Layout at end: Level(1)+Priority(2)+Version(8)+Explicit(1)+ScopeID(16) + PausedCount(4).
	expIdx := len(rawPrio) - 4 - 16 - 1
	if rawPrio[expIdx] != 1 {
		t.Fatalf("unexpected Explicit byte offset: got %d, want 1", rawPrio[expIdx])
	}
	rawPrio[expIdx] = 2
	if _, err := decodeCheckpointPayload(rawPrio); err == nil {
		t.Fatalf("expected error on ScopePriority Explicit=2")
	}
}

// ============================================================================
// 6. ScopeControl stale version rejection, zero ScopeID guard, & failed Enqueue
// ============================================================================

func TestScopeControl_StalePriorityVersionAndZeroScopePause(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	// 1. Stale non-explicit priority hint (version < cur.Version) MUST be rejected.
	sc := newScopeControl()
	sid := makeScopeID(42)
	if !sc.ApplySetPriority(ScopeLevelL4, sid, PointerKey{}, 500, 10, false) {
		t.Fatalf("initial non-explicit priority should succeed")
	}
	if sc.ApplySetPriority(ScopeLevelL4, sid, PointerKey{}, 100, 5, false) {
		t.Fatalf("stale non-explicit priority (ver 5 < cur 10) must be rejected")
	}
	ptr := PointerKey{Scope: ScopePath{L1: makeScopeID(1), L2: makeScopeID(2), L4: sid}}
	if got := sc.ResolvePriority(ptr); got != 500 {
		t.Fatalf("ResolvePriority = %d, want 500", got)
	}

	// 2. Zero ScopeID rejected in PauseScope / UnpauseScope.
	if err := tbl.PauseScope(ctx, PauseScopeReq{Level: ScopeLevelL3, ScopeID: [16]byte{}}); err == nil {
		t.Fatalf("PauseScope with zero ScopeID must fail")
	}
	if err := tbl.UnpauseScope(ctx, PauseScopeReq{Level: ScopeLevelL3, ScopeID: [16]byte{}}); err == nil {
		t.Fatalf("UnpauseScope with zero ScopeID must fail")
	}
	// IsPointerPaused skips zero ScopeIDs.
	if sc.IsPointerPaused(PointerKey{}) {
		t.Fatalf("zero pointer must not be paused")
	}

	// 3. Failed Enqueue (ErrDuplicateItem) MUST NOT apply piggybacked PriorityHint!
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer:            ptr,
		ItemID:             []byte("dup-prio"),
		GroupID:            gid,
		AtMS:               clk.NowMS(),
		PriorityHint:       100,
		PriorityVersion:    1,
		PriorityScopeLevel: ScopeLevelL4,
	}); err != nil {
		t.Fatalf("first Enqueue: %v", err)
	}
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer:            ptr,
		ItemID:             []byte("dup-prio"),
		GroupID:            gid,
		AtMS:               clk.NowMS(),
		PriorityHint:       999,
		PriorityVersion:    2,
		PriorityScopeLevel: ScopeLevelL4,
	}); !errors.Is(err, ErrDuplicateItem) {
		t.Fatalf("duplicate Enqueue err = %v, want ErrDuplicateItem", err)
	}
	if got := tbl.ResolvePriority(ptr); got != 100 {
		t.Fatalf("ResolvePriority after failed Enqueue = %d, want 100 (piggyback leaked!)", got)
	}
}

// ============================================================================
// 7. CommitLease preserves bucket telemetry & 0ms ack decays emaExecMS
// ============================================================================

func TestCommitLeasePreservesTelemetry_AndZeroMSAckDecaysEMA(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(1, 2, 3, 4, 1, 77)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	// Enqueue + Claim + 100ms Ack to seed emaExecMS = 100ms.
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer:    ptr,
		ItemID:     []byte("t-1"),
		GroupID:    gid,
		AtMS:       clk.NowMS(),
		RawKeyHash: 111,
		KeySample:  []byte("k1"),
	}); err != nil {
		t.Fatalf("Enqueue t-1: %v", err)
	}
	c1, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(c1.Items) != 1 {
		t.Fatalf("Claim t-1: len=%d err=%v", len(c1.Items), err)
	}
	clk.Advance(100 * time.Millisecond)

	// CommitLease acking the ONLY item on ptr while enqueueing successor t-2 to SAME ptr!
	// pointerState MUST NOT be pruned between ack and enqueue, preserving emaExecMS & telemetry!
	if _, err := tbl.CommitLease(ctx, CommitLeaseReq{
		Ack: AckLeaseReq{ItemIDHash: c1.Items[0].ItemIDHash, LeaseToken: c1.Items[0].LeaseToken},
		Next: []EnqueueReq{{
			Pointer:    ptr,
			ItemID:     []byte("t-2"),
			GroupID:    gid,
			AtMS:       clk.NowMS(),
			RawKeyHash: 222,
			KeySample:  []byte("k2"),
		}},
	}); err != nil {
		t.Fatalf("CommitLease: %v", err)
	}
	bi1, ok := tbl.InspectBucket(ptr)
	if !ok {
		t.Fatalf("InspectBucket after CommitLease returned false")
	}
	if math.Abs(bi1.MeanExecTimeMS-100.0) > 1.0 {
		t.Fatalf("MeanExecTimeMS after CommitLease = %.2f, want ~100.0 (telemetry was pruned!)", bi1.MeanExecTimeMS)
	}
	if bi1.CompletionRate <= 0 {
		t.Fatalf("CompletionRate after CommitLease = %.4f, want > 0", bi1.CompletionRate)
	}

	// Now claim t-2 and ack at 0ms (without advancing clock) -> emaExecMS MUST decay below 100ms!
	c2, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(c2.Items) != 1 {
		t.Fatalf("Claim t-2: len=%d err=%v", len(c2.Items), err)
	}
	// Keep one more item on ptr so pointerState stays live for inspection after 0ms ack.
	if _, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptr, ItemID: []byte("t-3"), GroupID: gid, AtMS: clk.NowMS()}); err != nil {
		t.Fatalf("Enqueue t-3: %v", err)
	}
	if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: c2.Items[0].ItemIDHash, LeaseToken: c2.Items[0].LeaseToken}); err != nil {
		t.Fatalf("0ms AckLease: %v", err)
	}
	bi2, ok := tbl.InspectBucket(ptr)
	if !ok {
		t.Fatalf("InspectBucket after 0ms ack returned false")
	}
	if !(bi2.MeanExecTimeMS < bi1.MeanExecTimeMS) {
		t.Fatalf("0ms ack did not decay MeanExecTimeMS: before=%.2f after=%.2f", bi1.MeanExecTimeMS, bi2.MeanExecTimeMS)
	}
}

// ============================================================================
// 8. TelemetrySnapshot filtering, zero-depth gating, & MergeTopKSnapshots
// ============================================================================

func TestTelemetrySnapshot_FilterScopeZeroDepthGatingAndBurndownMerge(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptrA := makeScopedPtr(1, 10, 100, 1, 1, 1)
	ptrB := makeScopedPtr(2, 20, 200, 2, 1, 2)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	// Enqueue 1 item on ptrA (claimed so backlog=0, inProg=1 -> 0-depth bucket!).
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer:    ptrA,
		ItemID:     []byte("a-1"),
		GroupID:    gid,
		AtMS:       clk.NowMS(),
		RawKeyHash: 101,
		KeySample:  []byte("key-a"),
	}); err != nil {
		t.Fatalf("Enqueue a-1: %v", err)
	}
	if _, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrA, MaxItems: 1, LeaseTTLMS: 10_000}); err != nil {
		t.Fatalf("Claim a-1: %v", err)
	}

	// Enqueue 2 items on ptrB (backlog=2).
	for i := 0; i < 2; i++ {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer:    ptrB,
			ItemID:     []byte("b-" + string(rune('1'+i))),
			GroupID:    gid,
			AtMS:       clk.NowMS(),
			RawKeyHash: uint64(200 + i),
			KeySample:  []byte("key-b"),
		}); err != nil {
			t.Fatalf("Enqueue b-%d: %v", i, err)
		}
	}

	// Unfiltered snapshot: ptrA has backlog==0 so it MUST NOT appear in TopBucketsByDepth or TopBucketsByBurndown.
	snapAll := tbl.TelemetrySnapshot(clk.NowMS(), TopKOptions{TopN: 10})
	for _, b := range snapAll.TopBucketsByDepth {
		if b.Pointer == ptrA {
			t.Fatalf("zero-depth ptrA leaked into TopBucketsByDepth: %+v", b)
		}
	}
	for _, b := range snapAll.TopBucketsByBurndown {
		if b.Pointer == ptrA {
			t.Fatalf("zero-depth ptrA leaked into TopBucketsByBurndown: %+v", b)
		}
	}

	// Filtered snapshot for ptrB's L2 scope MUST exclude ptrA from ALL sections (TopHotKeys, EnvLittlesLaw, FunctionLittlesLaw).
	scopeB := ptrB.Scope
	snapB := tbl.TelemetrySnapshot(clk.NowMS(), TopKOptions{
		TopN:        10,
		FilterScope: &scopeB,
		FilterLevel: ScopeLevelL2,
	})
	for _, hk := range snapB.TopHotKeys {
		if hk.Pointer.Scope.L2 != ptrB.Scope.L2 {
			t.Fatalf("unmatched scope leaked into TopHotKeys: %+v", hk)
		}
	}
	for _, e := range snapB.EnvLittlesLaw {
		if e.Scope.L2 != ptrB.Scope.L2 {
			t.Fatalf("unmatched env leaked into EnvLittlesLaw: %+v", e)
		}
	}
	for _, f := range snapB.FunctionLittlesLaw {
		if f.Scope.L4 != ptrB.Scope.L4 {
			t.Fatalf("unmatched fn leaked into FunctionLittlesLaw: %+v", f)
		}
	}

	// MergeTopKSnapshots burndown recomputation when shard1 has BurndownKnown=false and shard2 has BurndownKnown=true.
	merged := MergeTopKSnapshots(
		TopKSnapshot{
			TopBucketsByBurndown: []BucketRankingEntry{{
				Pointer:        ptrB,
				Depth:          50,
				CompletionRate: 0,
				BurndownKnown:  false,
				BurndownSource: "unknown",
			}},
		},
		TopKSnapshot{
			TopBucketsByBurndown: []BucketRankingEntry{{
				Pointer:        ptrB,
				Depth:          50,
				CompletionRate: 10.0,
				EstBurndownSec: 5.0,
				BurndownKnown:  true,
				BurndownSource: "rolling_ack_rate",
			}},
		},
	)
	if len(merged.TopBucketsByBurndown) != 1 {
		t.Fatalf("merged TopBucketsByBurndown len = %d, want 1", len(merged.TopBucketsByBurndown))
	}
	got := merged.TopBucketsByBurndown[0]
	if !got.BurndownKnown || math.Abs(got.EstBurndownSec-10.0) > 0.01 || got.BurndownSource != "rolling_ack_rate" {
		t.Fatalf("merged burndown = %+v, want known=true est=10.0 src=rolling_ack_rate", got)
	}
}

// ============================================================================
// 9. InspectItem: coldDirty after MutateItemByID(Delete), ColdWheel exclusion,
//    and Hot behind earlier cold floor -> PositionExact=false
// ============================================================================

func TestInspectItem_ColdDirtyMutateDelete_ColdWheelExclusion_AndHotColdFloor(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(9201))
	coldFS := sim.NewSimFS(sim.NewRand(9202))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()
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
	defer func() { _ = cq.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     1,
		VShard:      1,
		WAL:         w,
		Cold:        cq,
		Clock:       clk,
		AutoPersist: true,
		MaxKHot:     2,
		MinKHot:     2,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()
	tbl := sh.Table()

	ptr := makeScopedPtr(3, 4, 5, 6, 1, 9)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	base := clk.NowMS()

	// Enqueue 6 immediate items (K=2 -> 2 stay Hot, 4 spill to Cold FIFO after FlushAndCheckpoint).
	ids := make([]uint64, 6)
	for i := 0; i < 6; i++ {
		r, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte{byte('a' + i)},
			GroupID: gid,
			AtMS:    base + int64(i)*10,
			Payload: []byte("payload"),
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		ids[i] = r.ItemIDHash
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}

	// Verify item 2 is in Cold FIFO, then delete it via MutateItemByID(Delete=true) (no tombstone!).
	insp2, err := tbl.InspectItem(ctx, ids[2])
	if err != nil || insp2.Item.Location != ItemLocCold {
		t.Fatalf("item 2 expected ItemLocCold: loc=%d err=%v", insp2.Item.Location, err)
	}
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{ItemIDHash: ids[2], Delete: true}); err != nil {
		t.Fatalf("MutateItemByID delete item 2: %v", err)
	}

	// Inspect item 3 (still in Cold FIFO): MUST skip deleted item 2 via coldDirty -> Position == 2 (behind only items 0 and 1)!
	insp3, err := tbl.InspectItem(ctx, ids[3])
	if err != nil {
		t.Fatalf("InspectItem(3): %v", err)
	}
	if insp3.Item.Location != ItemLocCold || insp3.Position != 2 {
		t.Fatalf("InspectItem(3) after deleting cold item 2: loc=%d pos=%d, want Cold/2", insp3.Item.Location, insp3.Position)
	}

	// Enqueue a far-future Cold Wheel item and an L0 item before it; verify L0 position excludes Cold Wheel item!
	farWheelAt := base + L0MaxHorizonMS + 60_000
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("wheel-item"),
		GroupID: gid,
		AtMS:    farWheelAt,
		Payload: []byte("w"),
	}); err != nil {
		t.Fatalf("Enqueue wheel-item: %v", err)
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint wheel: %v", err)
	}
	l0At := base + L0ImmediateHorizonMS + 10_000
	l0Resp, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("l0-item"),
		GroupID: gid,
		AtMS:    l0At,
		Payload: []byte("l"),
	})
	if err != nil {
		t.Fatalf("Enqueue l0-item: %v", err)
	}
	inspL0, err := tbl.InspectItem(ctx, l0Resp.ItemIDHash)
	if err != nil {
		t.Fatalf("InspectItem(l0): %v", err)
	}
	// Remaining live immediate items: 0,1 (Hot) + 3,4,5 (Cold FIFO) = 5 items ahead (NOT 6 with wheel-item!).
	if inspL0.Item.Location != ItemLocL0 || inspL0.Position != 5 {
		t.Fatalf("InspectItem(l0) with cold wheel item: loc=%d pos=%d, want L0/5", inspL0.Item.Location, inspL0.Position)
	}

	// Enqueue a Hot item with AtMS > coldFloorMS while coldCount > 0 -> PositionExact MUST be false!
	lateHot, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("late-hot"),
		GroupID: gid,
		AtMS:    base + 100, // > coldFloorMS (base+30)
		Payload: []byte("h"),
	})
	if err != nil {
		t.Fatalf("Enqueue late-hot: %v", err)
	}
	inspLateHot, err := tbl.InspectItem(ctx, lateHot.ItemIDHash)
	if err != nil {
		t.Fatalf("InspectItem(late-hot): %v", err)
	}
	if inspLateHot.Item.Location == ItemLocHot && inspLateHot.PositionExact {
		t.Fatalf("ItemLocHot with AtMS > coldFloorMS must have PositionExact=false")
	}
}
