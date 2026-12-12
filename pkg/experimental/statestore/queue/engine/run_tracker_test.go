package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func newFinalizeTestTable(t *testing.T, withCold bool, arenaMaxBytes int64) (*Table, *LocalLog, *sim.SimClock, *coldqueue.ODirectFIFOWheelStore) {
	t.Helper()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	var cold *coldqueue.ODirectFIFOWheelStore
	var coldStore coldqueue.ColdQueueStore
	if withCold {
		fs := sim.NewSimFS(sim.NewRand(9191))
		fs.SetRequireAlignedIO(coldqueue.PageSize)
		var err error
		cold, err = coldqueue.Open(coldqueue.Options{
			FS:     fs,
			Clock:  clk,
			SyncIO: true,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		coldStore = cold
		t.Cleanup(func() { _ = cold.Close() })
	}
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:        1,
		Log:           log,
		Clock:         clk,
		Cold:          coldStore,
		ArenaMaxBytes: arenaMaxBytes,
		MaxKHot:       2,
		MinKHot:       1,
		PoisonOnFree:  true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	t.Cleanup(func() { _ = tbl.Close() })
	return tbl, log, clk, cold
}

func makeUint64ScopeID(v uint64) [16]byte {
	var out [16]byte
	binary.LittleEndian.PutUint64(out[0:8], v)
	out[15] = 0xEE
	return out
}

func makeFullScope(acct, env, app, fn uint64) queue.ScopePath {
	return queue.ScopePath{
		L1: makeUint64ScopeID(acct),
		L2: makeUint64ScopeID(env),
		L3: makeUint64ScopeID(app),
		L4: makeUint64ScopeID(fn),
	}
}

func makeRunTestPtr(scope queue.ScopePath, bucketID uint64) queue.PointerKey {
	return queue.PointerKey{
		Scope:     scope,
		BucketVer: 1,
		BucketID:  bucketID,
		KeyHash:   bucketID,
	}
}

// ============================================================================
// 1. unit tests for runTracker zero-GC-scan slab + intrusive DLLs
// ============================================================================

func TestRunTrackerNoscanAndFlatSizes(t *testing.T) {
	// verify every slab struct is 100% scalar (zero Go pointers) so Go's GC
	// allocates slabs as noscan and never scans them.
	assertNoPointers := func(name string, typ reflect.Type) {
		t.Helper()
		var walk func(reflect.Type, string)
		walk = func(rt reflect.Type, path string) {
			switch rt.Kind() {
			case reflect.Ptr, reflect.UnsafePointer, reflect.Slice, reflect.Map,
				reflect.Chan, reflect.Func, reflect.Interface, reflect.String:
				t.Fatalf("%s.%s has pointer-bearing kind %s (breaks noscan guarantee)", name, path, rt.Kind())
			case reflect.Array:
				walk(rt.Elem(), path+"[]")
			case reflect.Struct:
				for i := 0; i < rt.NumField(); i++ {
					f := rt.Field(i)
					walk(f.Type, path+"."+f.Name)
				}
			}
		}
		walk(typ, name)
	}

	assertNoPointers("scopeSlot", reflect.TypeOf(scopeSlot{}))
	assertNoPointers("ptrSlot", reflect.TypeOf(ptrSlot{}))
	assertNoPointers("trackedRun", reflect.TypeOf(trackedRun{}))
	assertNoPointers("itemNode", reflect.TypeOf(itemNode{}))
	assertNoPointers("singletonLockSlot", reflect.TypeOf(singletonLockSlot{}))

	if sz := unsafe.Sizeof(trackedRun{}); sz > 48 {
		t.Fatalf("trackedRun size = %d B, want <= 48 B (plan target 44 B)", sz)
	}
	if sz := unsafe.Sizeof(itemNode{}); sz > 40 {
		t.Fatalf("itemNode size = %d B, want <= 40 B (plan target 40 B)", sz)
	}
	t.Logf("slab sizes (all noscan): trackedRun=%dB itemNode=%dB scopeSlot=%dB ptrSlot=%dB singletonLockSlot=%dB",
		unsafe.Sizeof(trackedRun{}),
		unsafe.Sizeof(itemNode{}),
		unsafe.Sizeof(scopeSlot{}),
		unsafe.Sizeof(ptrSlot{}),
		unsafe.Sizeof(singletonLockSlot{}),
	)
}

func TestRunTrackerUnitMembershipAndCompaction(t *testing.T) {
	rt := newRunTracker()
	sc := makeFullScope(1, 2, 3, 4)
	otherSc := makeFullScope(1, 2, 3, 99)
	p1 := makeRunTestPtr(sc, 1).PointerHash()
	p2 := makeRunTestPtr(sc, 2).PointerHash()
	pOther := makeRunTestPtr(otherSc, 1).PointerHash()

	run1 := makeGroupIDWithTS(1000, 1)
	i1 := queue.HashItemID([]byte("r1-i1"))
	i2 := queue.HashItemID([]byte("r1-i2"))
	iSys := queue.HashItemID([]byte("r1-sys"))

	// opt-in is idempotent.
	if !rt.OnConfirmFinalizeOnEmpty(run1, sc, p1, i1) {
		t.Fatal("first OnConfirmFinalizeOnEmpty must return true")
	}
	if rt.OnConfirmFinalizeOnEmpty(run1, sc, p1, i1) {
		t.Fatal("second OnConfirmFinalizeOnEmpty must return false (idempotent)")
	}
	if rt.UnfinalizedCount() != 1 {
		t.Fatalf("want unfinalizedCount=1, got %d", rt.UnfinalizedCount())
	}

	// Same-L4 follow-up job counts automatically; different-L4 system job does NOT count.
	rt.OnEnqueue(singletonLockKey{}, false, false, run1, i2, sc, p2)
	rt.OnEnqueue(singletonLockKey{}, false, false, run1, iSys, otherSc, pOther)
	ins := rt.InspectRun(sc.L4, run1)
	if !ins.Tracked || ins.NormalJobs != 2 || ins.Finalizing || ins.HasSingleton {
		t.Fatalf("unexpected InspectRun: %+v", ins)
	}
	if err := rt.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}

	// move i2 from p2 to p1 (NormalJobs unchanged).
	rt.OnItemMoved(i2, p1)
	if ins := rt.InspectRun(sc.L4, run1); ins.NormalJobs != 2 {
		t.Fatalf("move must not change NormalJobs: %+v", ins)
	}
	if err := rt.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after move: %v", err)
	}

	// idempotent removal of unknown item does nothing.
	if specs := rt.OnItemRemoved(iSys); len(specs) != 0 {
		t.Fatalf("removing uncounted item must not trigger finalize: %+v", specs)
	}

	// CancelPointer on p1 removes BOTH i1 and i2 -> triggers exactly one F!
	specs := rt.OnCancelPointer(p1)
	if len(specs) != 1 || specs[0].GroupID != run1 || specs[0].Scope != sc {
		t.Fatalf("expected 1 FinalizeSpec for run1, got %+v", specs)
	}
	if rt.UnfinalizedCount() != 0 {
		t.Fatalf("expected unfinalizedCount=0 after Finalizing, got %d", rt.UnfinalizedCount())
	}
	if ins := rt.InspectRun(sc.L4, run1); !ins.Tracked || ins.NormalJobs != 0 || !ins.Finalizing {
		t.Fatalf("expected Tracked=true NormalJobs=0 Finalizing=true, got %+v", ins)
	}

	// Ack F at NormalJobs=0 untracks run1 cleanly.
	if rearmed, reEnq := rt.OnFinalizeAcked(run1); rearmed || reEnq != nil {
		t.Fatalf("OnFinalizeAcked at NormalJobs=0 must not rearm or re-enqueue, got rearmed=%v reEnq=%+v", rearmed, reEnq)
	}
	if ins := rt.InspectRun(sc.L4, run1); ins.Tracked {
		t.Fatalf("expected run1 untracked, got %+v", ins)
	}
	if err := rt.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after ack: %v", err)
	}

	// burst growth & CompactIfSparse shrink test (> 1024 peak -> 1 active -> compact).
	const burstN = 2000
	gids := make([][16]byte, burstN)
	items := make([]queue.ItemKey, burstN)
	for i := 0; i < burstN; i++ {
		gids[i] = makeGroupIDWithTS(2000+int64(i), uint64(i+1))
		items[i] = queue.HashItemID([]byte(fmt.Sprintf("burst-%d", i)))
		rt.OnConfirmFinalizeOnEmpty(gids[i], sc, p1, items[i])
	}
	if cap(rt.runs) < burstN {
		t.Fatalf("expected cap(runs) >= %d, got %d", burstN, cap(rt.runs))
	}
	for i := 1; i < burstN; i++ {
		rt.OnItemRemoved(items[i])
		rt.OnFinalizeAcked(gids[i])
	}
	rt.CompactIfSparse()
	if cap(rt.runs) >= burstN {
		t.Fatalf("expected CompactIfSparse to shrink cap(runs) below %d, got %d", burstN, cap(rt.runs))
	}
	if ins := rt.InspectRun(sc.L4, gids[0]); !ins.Tracked || ins.NormalJobs != 1 {
		t.Fatalf("surviving run must remain intact after CompactIfSparse: %+v", ins)
	}
	if err := rt.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after CompactIfSparse: %v", err)
	}
}

func TestRunTrackerSnapshotRestoreAndCorruptRejection(t *testing.T) {
	rt := newRunTracker()
	sc := makeFullScope(10, 20, 30, 40)
	p1 := makeRunTestPtr(sc, 1).PointerHash()
	p2 := makeRunTestPtr(sc, 2).PointerHash()

	runFin := makeGroupIDWithTS(1000, 1)
	runFinalizing := makeGroupIDWithTS(1000, 2)
	runBoth := makeGroupIDWithTS(1000, 3)
	runSglOnly := makeGroupIDWithTS(1000, 4)

	rt.OnConfirmFinalizeOnEmpty(runFin, sc, p1, queue.HashItemID([]byte("fin-1")))
	rt.OnEnqueue(singletonLockKey{}, false, false, runFin, queue.HashItemID([]byte("fin-2")), sc, p2)

	iF := queue.HashItemID([]byte("finalizing-1"))
	rt.OnConfirmFinalizeOnEmpty(runFinalizing, sc, p1, iF)
	rt.OnItemRemoved(iF) // Finalizing=true, NormalJobs=0

	lkBoth := singletonLockKey{ScopeL4: sc.L4, KeyHash: queue.HashSingletonKey("k-both")}
	iBoth := queue.HashItemID([]byte("both-1"))
	rt.OnEnqueue(lkBoth, true, true, runBoth, iBoth, sc, p1)
	rt.OnConfirmFinalizeOnEmpty(runBoth, sc, p1, iBoth)

	lkOnly := singletonLockKey{ScopeL4: sc.L4, KeyHash: queue.HashSingletonKey("k-only")}
	rt.OnEnqueue(lkOnly, true, true, runSglOnly, queue.HashItemID([]byte("only-1")), sc, p2)

	snap := rt.Snapshot()
	rt2 := newRunTracker()
	if err := rt2.Restore(snap); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !rt.Equal(rt2) {
		t.Fatalf("restored runTracker not equal:\nwant=%+v\ngot=%+v", snap, rt2.Snapshot())
	}
	if err := rt2.VerifyInvariants(); err != nil {
		t.Fatalf("rt2 VerifyInvariants: %v", err)
	}
	if rt2.UnfinalizedCount() != 2 { // runFin + runBoth
		t.Fatalf("want unfinalizedCount=2, got %d", rt2.UnfinalizedCount())
	}

	// corrupt snapshots must be rejected without leaving partial state.
	badCases := [][]RunTrackerSnapshotEntry{
		{{GroupID: runFin, Scope: sc}},                                                   // no tracking flags
		{{GroupID: runFin, Scope: sc, FinalizeOnEmpty: true, Items: nil}},                // non-finalizing with 0 items
		{{GroupID: runFin, Scope: sc, HasSingleton: true, SingletonKey: lkOnly.KeyHash}}, // singleton with 0 items
		{snap[0], snap[0]}, // duplicate groupID
	}
	for idx, bc := range badCases {
		probe := newRunTracker()
		if err := probe.Restore(bc); err == nil {
			t.Fatalf("bad case %d: expected Restore error, got nil", idx)
		}
		if probe.runActive != 0 || len(probe.runIdx) != 0 {
			t.Fatalf("bad case %d: failed Restore left partial state", idx)
		}
	}
}

// ============================================================================
// 2. End-to-End Table Scenario Tests
// ============================================================================

func TestFinalizeScenario_20ParallelSteps(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 0)

	sc := makeFullScope(1, 2, 3, 101)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	runID := makeGroupIDWithTS(clk.NowMS(), 1)
	fSize := finalizeArenaAllocBytes()

	// Enqueue Start with FinalizeOnEmpty.
	startResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrStep,
		ItemID:          []byte("start"),
		GroupID:         runID,
		AtMS:            clk.NowMS(),
		Payload:         []byte("start-pl"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue start: %v", err)
	}
	// queued Start must NOT be tracked yet!
	if ins := tbl.InspectRun(sc.L4, runID); ins.Tracked || tbl.ReservedFinalizeBytes() != 0 {
		t.Fatalf("queued Start must not be tracked: ins=%+v res=%d", ins, tbl.ReservedFinalizeBytes())
	}

	// Provisional claim -> still not tracked!
	clStart, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptrStep,
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  2000,
		ClientID:    "w1",
	})
	if err != nil || len(clStart.Items) != 1 {
		t.Fatalf("ClaimBatch start: items=%d err=%v", len(clStart.Items), err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); ins.Tracked {
		t.Fatalf("provisional Start must not be tracked: %+v", ins)
	}

	// ConfirmLease opts the run in.
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: startResp.ItemIDHash,
		LeaseToken: clStart.Items[0].LeaseToken,
		LeaseTTLMS: 10_000,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("ConfirmLease start: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 1 || ins.Finalizing {
		t.Fatalf("after ConfirmLease want Tracked=true NormalJobs=1, got %+v", ins)
	}
	if got := tbl.ReservedFinalizeBytes(); got != 0 {
		t.Fatalf("want ReservedFinalizeBytes=0, got %d", got)
	}
	if got := tbl.FinalizePoolAllocatedBytes(); got != 0 {
		t.Fatalf("want FinalizePoolAllocatedBytes=0 before F, got %d", got)
	}

	// Enqueue 20 parallel steps + 1 system job on a different L4 (must NOT count!).
	const fanout = 20
	for i := 0; i < fanout; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: makeRunTestPtr(sc, uint64(10+i)),
			ItemID:  []byte(fmt.Sprintf("step-%d", i)),
			GroupID: runID,
			AtMS:    clk.NowMS(),
			Payload: []byte("step"),
		}); err != nil {
			t.Fatalf("Enqueue step %d: %v", i, err)
		}
	}
	sysScope := makeFullScope(1, 2, 3, 9999)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: makeRunTestPtr(sysScope, 1),
		ItemID:  []byte("sys-promote"),
		GroupID: runID,
		AtMS:    clk.NowMS(),
		Payload: []byte("sys"),
	}); err != nil {
		t.Fatalf("Enqueue sys job: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); ins.NormalJobs != 1+fanout {
		t.Fatalf("want NormalJobs=%d (system job excluded), got %+v", 1+fanout, ins)
	}

	// Ack Start -> NormalJobs drops to 20, no F yet.
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: startResp.ItemIDHash,
		LeaseToken: clStart.Items[0].LeaseToken,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("AckLease start: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); ins.NormalJobs != fanout || ins.Finalizing {
		t.Fatalf("want NormalJobs=%d Finalizing=false, got %+v", fanout, ins)
	}

	// claim & ack first 19 parallel steps -> still no F!
	for i := 0; i < fanout-1; i++ {
		p := makeRunTestPtr(sc, uint64(10+i))
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: p, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("ClaimBatch step %d: items=%d err=%v", i, len(cl.Items), err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, ClientID: "w1"}); err != nil {
			t.Fatalf("AckLease step %d: %v", i, err)
		}
	}
	if ins := tbl.InspectRun(sc.L4, runID); ins.NormalJobs != 1 || ins.Finalizing {
		t.Fatalf("after 19/20 steps want NormalJobs=1 Finalizing=false, got %+v", ins)
	}
	clNoF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
	if err != nil || len(clNoF.Items) != 0 {
		t.Fatalf("F must not exist yet: items=%d err=%v", len(clNoF.Items), err)
	}

	// Ack 20th step -> F enqueued atomically!
	pLast := makeRunTestPtr(sc, uint64(10+fanout-1))
	clLast, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: pLast, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
	if err != nil || len(clLast.Items) != 1 {
		t.Fatalf("ClaimBatch last step: items=%d err=%v", len(clLast.Items), err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clLast.Items[0].ItemIDHash, LeaseToken: clLast.Items[0].LeaseToken, ClientID: "w1"}); err != nil {
		t.Fatalf("AckLease last step: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 0 || !ins.Finalizing {
		t.Fatalf("after 20/20 steps want Tracked=true NormalJobs=0 Finalizing=true, got %+v", ins)
	}
	if tbl.ReservedFinalizeBytes() != 0 {
		t.Fatalf("ReservedFinalizeBytes must stay 0, got %d", tbl.ReservedFinalizeBytes())
	}
	if got := tbl.FinalizePoolAllocatedBytes(); got != fSize {
		t.Fatalf("FinalizePoolAllocatedBytes when F enqueued = %d, want %d", got, fSize)
	}

	// claim & verify F (empty payload, ItemFlagFinalize, FinalizeItemID, FinalizePointer).
	clF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
	if err != nil || len(clF.Items) != 1 {
		t.Fatalf("ClaimBatch F: items=%d err=%v", len(clF.Items), err)
	}
	fi := clF.Items[0]
	if fi.Flags&queue.ItemFlagFinalize == 0 || fi.GroupID != runID || len(fi.Payload) != 0 || fi.ItemIDHash != queue.FinalizeItemKey(runID) {
		t.Fatalf("unexpected F claimed item: %+v", fi)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: fi.ItemIDHash, LeaseToken: fi.LeaseToken, ClientID: "w1", IdempotencyTTLMS: 60_000}); err != nil {
		t.Fatalf("AckLease F: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); ins.Tracked {
		t.Fatalf("expected run untracked after F ack, got %+v", ins)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants: %v", err)
	}
}

func TestFinalizeScenario_SleepingRun(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, true, 0)

	sc := makeFullScope(2, 2, 3, 102)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	runID := makeGroupIDWithTS(clk.NowMS(), 2)

	startResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrStep,
		ItemID:          []byte("sleep-start"),
		GroupID:         runID,
		AtMS:            clk.NowMS(),
		Payload:         []byte("s"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue start: %v", err)
	}
	clStart, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, Provisional: true, LeaseTTLMS: 2000, ClientID: "w1"})
	if err != nil || len(clStart.Items) != 1 {
		t.Fatalf("ClaimBatch start: %v", err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, LeaseTTLMS: 10_000, ClientID: "w1"}); err != nil {
		t.Fatalf("ConfirmLease: %v", err)
	}

	// CommitLease acks Start and enqueues a far-future sleep job (+2 hours -> L0 far-future).
	sleepAt := clk.NowMS() + int64((2 * time.Hour).Milliseconds())
	if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, ClientID: "w1"},
		Next: []queue.EnqueueReq{{
			Pointer: ptrStep,
			ItemID:  []byte("sleep-wake"),
			GroupID: runID,
			AtMS:    sleepAt,
			Payload: []byte("wake"),
		}},
	}); err != nil {
		t.Fatalf("CommitLease -> sleep: %v", err)
	}

	// spill sleep job to Cold Timing Wheel!
	if err := tbl.spillFutureUpTo(tbl.Stats().PersistedCommitLSN); err != nil {
		t.Fatalf("spillFutureUpTo: %v", err)
	}
	if st := tbl.Stats(); st.ColdItemCount != 1 {
		t.Fatalf("expected sleep job in cold wheel, got %+v", st)
	}
	// Run must stay tracked with NormalJobs=1, Finalizing=false while sleeping!
	if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 1 || ins.Finalizing {
		t.Fatalf("sleeping run must have NormalJobs=1 Finalizing=false, got %+v", ins)
	}

	// Advance clock 2h, promote from cold wheel, claim & ack sleep job -> F enqueued!
	clk.Advance(2 * time.Hour)
	if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("PromoteDue: %v", err)
	}
	clWake, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
	if err != nil || len(clWake.Items) != 1 {
		t.Fatalf("ClaimBatch sleep-wake: items=%d err=%v", len(clWake.Items), err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clWake.Items[0].ItemIDHash, LeaseToken: clWake.Items[0].LeaseToken, ClientID: "w1"}); err != nil {
		t.Fatalf("AckLease sleep-wake: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 0 || !ins.Finalizing {
		t.Fatalf("expected Finalizing=true after sleep wake ack, got %+v", ins)
	}
	clF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
	if err != nil || len(clF.Items) != 1 {
		t.Fatalf("ClaimBatch F: items=%d err=%v", len(clF.Items), err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clF.Items[0].ItemIDHash, LeaseToken: clF.Items[0].LeaseToken, ClientID: "w1"}); err != nil {
		t.Fatalf("AckLease F: %v", err)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants: %v", err)
	}
}

// TestFinalizeScenario_20ConfirmedExpiryScavengeDropSingleF verifies:
//   - multiple provisional lease expiries & scavenges do NOT track the run,
//     do NOT increment ScavengeCount, and do NOT drop the Start job.
//   - confirming the Start lease 20 times (ScavengeDropLimit) and letting each
//     confirmed lease expire & scavenge:
//   - 1st confirm opts the run in (Tracked=true, NormalJobs=1, Finalizing=false).
//   - Confirmed expiries 1..19 requeue while keeping NormalJobs=1 and Finalizing=false.
//   - 20th confirmed expiry scavenge-drops Start and atomically enqueues
//     EXACTLY ONE F (NormalJobs=0, Finalizing=true).
//   - claiming & acking F untracks the run and returns ReservedFinalizeBytes to 0.
func TestFinalizeScenario_20ConfirmedExpiryScavengeDropSingleF(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 0)

	sc := makeFullScope(3, 2, 3, 103)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	runID := makeGroupIDWithTS(clk.NowMS(), 3)
	fSize := finalizeArenaAllocBytes()

	startResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrStep,
		ItemID:          []byte("scav-start"),
		GroupID:         runID,
		AtMS:            clk.NowMS(),
		Payload:         []byte("start"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue start: %v", err)
	}

	// Phase 1: 3 provisional expiries & scavenges -> NOT tracked, ScavengeCount == 0, NOT dropped!
	for p := 0; p < 3; p++ {
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     ptrStep,
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  1000,
			ClientID:    "w-prov",
		})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("provisional claim %d: items=%d err=%v", p, len(cl.Items), err)
		}
		if cl.Items[0].ScavengeCount != 0 {
			t.Fatalf("provisional claim %d: want ScavengeCount=0, got %d", p, cl.Items[0].ScavengeCount)
		}
		if ins := tbl.InspectRun(sc.L4, runID); ins.Tracked {
			t.Fatalf("provisional claim %d must not track run: %+v", p, ins)
		}
		clk.Advance(2 * time.Second)
		sr, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
		if err != nil || sr.ProvisionalRequeued != 1 || sr.ScavengeDropped != 0 {
			t.Fatalf("provisional scavenge %d: resp=%+v err=%v", p, sr, err)
		}
		if ins := tbl.InspectRun(sc.L4, runID); ins.Tracked || tbl.ReservedFinalizeBytes() != 0 {
			t.Fatalf("after provisional scavenge %d must remain untracked: ins=%+v res=%d", p, ins, tbl.ReservedFinalizeBytes())
		}
	}

	// Phase 2: 20 confirmed leases (ScavengeDropLimit = 20) each expiring & scavenging!
	for c := 1; c <= ScavengeDropLimit; c++ {
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     ptrStep,
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  1000,
			ClientID:    "w-conf",
		})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("claim %d/%d: items=%d err=%v", c, ScavengeDropLimit, len(cl.Items), err)
		}
		if cl.Items[0].ScavengeCount != uint32(c-1) {
			t.Fatalf("claim %d: want ScavengeCount=%d, got %d", c, c-1, cl.Items[0].ScavengeCount)
		}
		if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
			ItemIDHash: startResp.ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
			LeaseTTLMS: 2000,
			ClientID:   "w-conf",
		}); err != nil {
			t.Fatalf("ConfirmLease %d: %v", c, err)
		}
		if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 1 || ins.Finalizing {
			t.Fatalf("after ConfirmLease %d: want Tracked=true NormalJobs=1 Finalizing=false, got %+v", c, ins)
		}
		if got := tbl.ReservedFinalizeBytes(); got != 0 {
			t.Fatalf("after ConfirmLease %d: want ReservedFinalizeBytes=0, got %d", c, got)
		}

		clk.Advance(3 * time.Second)
		sr, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
		if err != nil {
			t.Fatalf("Scavenge %d: %v", c, err)
		}
		if c < ScavengeDropLimit {
			if sr.ConfirmedRequeued != 1 || sr.ScavengeDropped != 0 {
				t.Fatalf("scavenge %d/%d: want ConfirmedRequeued=1 ScavengeDropped=0, got %+v", c, ScavengeDropLimit, sr)
			}
			if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 1 || ins.Finalizing {
				t.Fatalf("after scavenge %d/%d: want NormalJobs=1 Finalizing=false, got %+v", c, ScavengeDropLimit, ins)
			}
			// no F enqueued yet!
			clNoF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-fin"})
			if err != nil || len(clNoF.Items) != 0 {
				t.Fatalf("scavenge %d/%d: F must not be enqueued yet: items=%d err=%v", c, ScavengeDropLimit, len(clNoF.Items), err)
			}
		} else {
			if sr.ScavengeDropped != 1 || sr.ConfirmedRequeued != 0 {
				t.Fatalf("20th scavenge: want ScavengeDropped=1, got %+v", sr)
			}
			if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 0 || !ins.Finalizing {
				t.Fatalf("after 20th scavenge: want Tracked=true NormalJobs=0 Finalizing=true, got %+v", ins)
			}
			if got := tbl.ReservedFinalizeBytes(); got != 0 {
				t.Fatalf("after 20th scavenge: want ReservedFinalizeBytes=0, got %d", got)
			}
			if got := tbl.FinalizePoolAllocatedBytes(); got != fSize {
				t.Fatalf("after 20th scavenge: want FinalizePoolAllocatedBytes=%d, got %d", fSize, got)
			}
		}
		if err := tbl.VerifyRunTrackerInvariants(); err != nil {
			t.Fatalf("VerifyRunTrackerInvariants after cycle %d: %v", c, err)
		}
	}

	// claim & Ack the single F -> untracks run cleanly!
	clF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 10, LeaseTTLMS: 5000, ClientID: "w-fin"})
	if err != nil || len(clF.Items) != 1 || clF.Items[0].ItemIDHash != queue.FinalizeItemKey(runID) {
		t.Fatalf("expected exactly 1 F after 20th scavenge drop, got items=%+v err=%v", clF.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: clF.Items[0].ItemIDHash,
		LeaseToken: clF.Items[0].LeaseToken,
		ClientID:   "w-fin",
	}); err != nil {
		t.Fatalf("AckLease F: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); ins.Tracked {
		t.Fatalf("expected run untracked after F ack, got %+v", ins)
	}
	if got := tbl.ReservedFinalizeBytes(); got != 0 {
		t.Fatalf("expected ReservedFinalizeBytes=0 after F ack, got %d", got)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("final VerifyRunTrackerInvariants: %v", err)
	}
}

func TestFinalizeScenario_FImmunityCancelDeleteScavengePause(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 0)

	sc := makeFullScope(4, 2, 3, 104)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	runID := makeGroupIDWithTS(clk.NowMS(), 4)
	fKey := queue.FinalizeItemKey(runID)

	startResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrStep,
		ItemID:          []byte("imm-start"),
		GroupID:         runID,
		AtMS:            clk.NowMS(),
		Payload:         []byte("s"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	clStart, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, Provisional: true, LeaseTTLMS: 2000, ClientID: "w1"})
	if err != nil || len(clStart.Items) != 1 {
		t.Fatalf("ClaimBatch: %v", err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, LeaseTTLMS: 5000, ClientID: "w1"}); err != nil {
		t.Fatalf("ConfirmLease: %v", err)
	}

	// CancelGroup empties normal jobs and atomically enqueues F!
	if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: runID, GroupScope: sc.L4}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 0 || !ins.Finalizing {
		t.Fatalf("after CancelGroup want Finalizing=true, got %+v", ins)
	}

	// attack live queued F with EVERY cancel/delete op -> F MUST survive ALL of them!
	if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: runID, GroupScope: sc.L4}); err != nil {
		t.Fatalf("second CancelGroup: %v", err)
	}
	if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{GroupScope: sc.L4, StartMS: clk.NowMS() - 10_000, EndMS: clk.NowMS() + 10_000}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: ptrFin, ItemIDHash: fKey, GroupID: runID}); err != nil {
		t.Fatalf("CancelItem F: %v", err)
	}
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: fKey}); err != nil {
		t.Fatalf("CancelItem F (no ptr/gid): %v", err)
	}
	if err := tbl.CancelPointer(ctx, ptrFin); err != nil {
		t.Fatalf("CancelPointer F: %v", err)
	}
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{ItemIDHash: fKey, Delete: true, IdempotencyTTLMS: 60_000}); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("MutateItemByID(Delete) on F must skip (ErrNotFound), got %v", err)
	}

	// Pause BOTH L4 (function) AND L1 (account) while F is queued!
	if err := tbl.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: sc.L4}); err != nil {
		t.Fatalf("PauseScope L4: %v", err)
	}
	if err := tbl.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL1, ScopeID: sc.L1}); err != nil {
		t.Fatalf("PauseScope L1: %v", err)
	}
	// watchdog must confirm F's pointer is STILL ready despite L1 & L4 pause!
	if viols := tbl.VerifyWatchdogInvariants(clk.NowMS()); len(viols) != 0 {
		t.Fatalf("watchdog violations while paused: %+v", viols)
	}
	if tbl.scopeCtrl.IsPointerPaused(ptrFin) {
		t.Fatal("FinalizePointer must never report IsPointerPaused == true")
	}
	if !tbl.scopeCtrl.IsPointerPaused(ptrStep) {
		t.Fatal("step pointer must be paused")
	}

	// claim F while BOTH L1 & L4 are paused, extend its lease (even with group tombstone!),
	// and scavenge it 25 times (> ScavengeDropLimit = 20) -> F MUST NEVER drop!
	for i := 0; i < ScavengeDropLimit+5; i++ {
		clF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 1000, ClientID: "w-fin"})
		if err != nil || len(clF.Items) != 1 || clF.Items[0].ItemIDHash != fKey {
			t.Fatalf("ClaimBatch F attempt %d: items=%+v err=%v", i, clF.Items, err)
		}
		if i == 0 {
			// extending F's lease on a canceled group must succeed (NOT ErrCanceled!).
			if err := tbl.ExtendLease(ctx, queue.ExtendLeaseReq{
				ItemIDHash:    fKey,
				LeaseToken:    clF.Items[0].LeaseToken,
				NewLeaseTTLMS: 1000,
				ClientID:      "w-fin",
			}); err != nil {
				t.Fatalf("ExtendLease on F for canceled group failed: %v", err)
			}
			// CancelGroup while F is InProg must also skip F!
			if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: runID, GroupScope: sc.L4}); err != nil {
				t.Fatalf("CancelGroup while F inProg: %v", err)
			}
		}
		clk.Advance(2 * time.Second)
		sr, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
		if err != nil || sr.ConfirmedRequeued != 1 || sr.ScavengeDropped != 0 || sr.DroppedCanceled != 0 {
			t.Fatalf("Scavenge F %d: want ConfirmedRequeued=1 ScavengeDropped=0 DroppedCanceled=0, got %+v err=%v", i, sr, err)
		}
	}

	// finally claim & ack F cleanly!
	clF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-fin"})
	if err != nil || len(clF.Items) != 1 {
		t.Fatalf("final ClaimBatch F: items=%d err=%v", len(clF.Items), err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: fKey, LeaseToken: clF.Items[0].LeaseToken, ClientID: "w-fin"}); err != nil {
		t.Fatalf("final AckLease F: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); ins.Tracked {
		t.Fatalf("expected run untracked, got %+v", ins)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants: %v", err)
	}
}

func TestFinalizeScenario_ColdSpilledLastItemAndColdSpilledF(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, cold := newFinalizeTestTable(t, true, 0)

	sc := makeFullScope(5, 2, 3, 105)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	runID := makeGroupIDWithTS(clk.NowMS(), 5)
	runID2 := makeGroupIDWithTS(clk.NowMS(), 6)

	// start run1 and run2 and opt both in.
	var tok1, tok2 uint64
	for idx, gid := range [][16]byte{runID, runID2} {
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:         ptrStep,
			ItemID:          []byte(fmt.Sprintf("cold-start-%d", idx)),
			GroupID:         gid,
			AtMS:            clk.NowMS(),
			Payload:         []byte("s"),
			FinalizeOnEmpty: true,
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", idx, err)
		}
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, Provisional: true, LeaseTTLMS: 2000, ClientID: "w1"})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("Claim %d: %v", idx, err)
		}
		if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: resp.ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, LeaseTTLMS: 10_000, ClientID: "w1"}); err != nil {
			t.Fatalf("Confirm %d: %v", idx, err)
		}
		if idx == 0 {
			tok1 = cl.Items[0].LeaseToken
		} else {
			tok2 = cl.Items[0].LeaseToken
		}
	}

	// Enqueue 3 extra steps for run1, spill tail to cold, then CancelPointer on ptrStep!
	for i := 0; i < 3; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrStep,
			ItemID:  []byte(fmt.Sprintf("cold-step-%d", i)),
			GroupID: runID,
			AtMS:    clk.NowMS() + int64(10+i),
			Payload: []byte("step"),
		}); err != nil {
			t.Fatalf("Enqueue cold step %d: %v", i, err)
		}
	}
	if err := tbl.spillPointerUpTo(ptrStep, 1, tbl.Stats().PersistedCommitLSN); err != nil {
		t.Fatalf("spill ptrStep: %v", err)
	}
	if err := cold.FlushUpTo(ctx, 1, tbl.Stats().PersistedCommitLSN); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if tbl.Stats().ColdItemCount == 0 {
		t.Fatal("expected cold items on ptrStep")
	}

	// Ack run1's Start and run2's Start:
	// - run2 reaches 0 -> F(run2) enqueued
	// - run1 still has 3 steps (hot+cold), then CancelPointer(ptrStep) clears all 3 -> F(run1) enqueued!
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: queue.HashItemID([]byte("cold-start-0")), LeaseToken: tok1, ClientID: "w1"}); err != nil {
		t.Fatalf("Ack run1 start: %v", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: queue.HashItemID([]byte("cold-start-1")), LeaseToken: tok2, ClientID: "w1"}); err != nil {
		t.Fatalf("Ack run2 start: %v", err)
	}
	if err := tbl.CancelPointer(ctx, ptrStep); err != nil {
		t.Fatalf("CancelPointer ptrStep: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); !ins.Finalizing || ins.NormalJobs != 0 {
		t.Fatalf("run1 should be Finalizing after CancelPointer on cold+hot steps: %+v", ins)
	}

	// Now spill F(run1) or F(run2) to COLD on ptrFin (MaxKHot=2, MinKHot=1 -> spill to kHot=1)!
	if err := tbl.spillPointerUpTo(ptrFin, 1, tbl.Stats().PersistedCommitLSN); err != nil {
		t.Fatalf("spill ptrFin: %v", err)
	}
	if err := cold.FlushUpTo(ctx, 1, tbl.Stats().PersistedCommitLSN); err != nil {
		t.Fatalf("FlushUpTo ptrFin: %v", err)
	}

	// install group tombstone AND bulk cancel rule while one F is physically in coldqueue!
	if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: runID, GroupScope: sc.L4}); err != nil {
		t.Fatalf("CancelGroup run1 while F in cold: %v", err)
	}
	if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: runID2, GroupScope: sc.L4}); err != nil {
		t.Fatalf("CancelGroup run2 while F in cold: %v", err)
	}
	if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{GroupScope: sc.L4, StartMS: clk.NowMS() - 10_000, EndMS: clk.NowMS() + 10_000}); err != nil {
		t.Fatalf("BulkCancel while F in cold: %v", err)
	}

	// Run MaintainCold (TrimDeadHead) -> MUST NOT trim cold F!
	if _, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0); err != nil {
		t.Fatalf("MaintainCold: %v", err)
	}

	// claim BOTH F jobs (refilling the cold one from ODirectFIFOWheelStore) and ack both!
	claimedF := make(map[[16]byte]bool)
	for len(claimedF) < 2 {
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 2, LeaseTTLMS: 5000, ClientID: "w-fin"})
		if err != nil {
			t.Fatalf("ClaimBatch ptrFin: %v", err)
		}
		if len(cl.Items) == 0 {
			t.Fatalf("cold F was lost! claimed only %d/2", len(claimedF))
		}
		for _, it := range cl.Items {
			claimedF[it.GroupID] = true
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken, ClientID: "w-fin"}); err != nil {
				t.Fatalf("AckLease F: %v", err)
			}
		}
	}
	if !claimedF[runID] || !claimedF[runID2] {
		t.Fatalf("missing F for run1 or run2: %+v", claimedF)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants: %v", err)
	}
}

func TestFinalizeScenario_Step3RearmNoSeenRingCollision(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 0)

	sc := makeFullScope(6, 2, 3, 106)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	runID := makeGroupIDWithTS(clk.NowMS(), 6)
	fSize := finalizeArenaAllocBytes()

	startResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrStep,
		ItemID:          []byte("s3-start"),
		GroupID:         runID,
		AtMS:            clk.NowMS(),
		Payload:         []byte("s"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	clStart, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, Provisional: true, LeaseTTLMS: 2000, ClientID: "w1"})
	if err != nil || len(clStart.Items) != 1 {
		t.Fatalf("Claim: %v", err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, LeaseTTLMS: 5000, ClientID: "w1"}); err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	// Ack Start before enqueuing next step (ordering-contract violation) -> F1 enqueued.
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, ClientID: "w1"}); err != nil {
		t.Fatalf("Ack Start: %v", err)
	}
	if got := tbl.FinalizePoolAllocatedBytes(); got != fSize {
		t.Fatalf("while F1 live want FinalizePoolAllocatedBytes=%d, got %d", fSize, got)
	}

	// late step arrives while F1 is live.
	lateResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrStep,
		ItemID:  []byte("s3-late"),
		GroupID: runID,
		AtMS:    clk.NowMS(),
		Payload: []byte("late"),
	})
	if err != nil {
		t.Fatalf("Enqueue late: %v", err)
	}

	// claim & Ack F1 WITH IdempotencyTTLMS -> the run re-arms without adding F to seenRing!
	clF1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-fin"})
	if err != nil || len(clF1.Items) != 1 {
		t.Fatalf("Claim F1: %v", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash:       clF1.Items[0].ItemIDHash,
		LeaseToken:       clF1.Items[0].LeaseToken,
		ClientID:         "w-fin",
		IdempotencyTTLMS: 60_000,
	}); err != nil {
		t.Fatalf("Ack F1: %v", err)
	}
	if tbl.FinalizeRearmCount() != 1 {
		t.Fatalf("want FinalizeRearmCount=1, got %d", tbl.FinalizeRearmCount())
	}
	if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 1 || ins.Finalizing {
		t.Fatalf("after Step 3 want Tracked=true NormalJobs=1 Finalizing=false, got %+v", ins)
	}
	if got := tbl.ReservedFinalizeBytes(); got != 0 {
		t.Fatalf("after Step 3 want ReservedFinalizeBytes=0, got %d", got)
	}
	if got := tbl.FinalizePoolAllocatedBytes(); got != 0 {
		t.Fatalf("after Step 3 rearm want FinalizePoolAllocatedBytes=0, got %d", got)
	}
	if tbl.seenRing.Contains(queue.FinalizeItemKey(runID), msToSec(clk.NowMS())) {
		t.Fatal("F must NEVER be added to seenRing")
	}

	// Now claim & ack late step -> second F MUST enqueue cleanly with same FinalizeID!
	clLate, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
	if err != nil || len(clLate.Items) != 1 || clLate.Items[0].ItemIDHash != lateResp.ItemIDHash {
		t.Fatalf("Claim late: %v", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: lateResp.ItemIDHash, LeaseToken: clLate.Items[0].LeaseToken, ClientID: "w1"}); err != nil {
		t.Fatalf("Ack late: %v", err)
	}
	clF2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-fin"})
	if err != nil || len(clF2.Items) != 1 || clF2.Items[0].ItemIDHash != queue.FinalizeItemKey(runID) {
		t.Fatalf("second F must succeed after Step 3 re-arm: items=%+v err=%v", clF2.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clF2.Items[0].ItemIDHash, LeaseToken: clF2.Items[0].LeaseToken, ClientID: "w-fin"}); err != nil {
		t.Fatalf("Ack F2: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); ins.Tracked || tbl.ReservedFinalizeBytes() != 0 {
		t.Fatalf("expected clean untracked state after F2 ack: ins=%+v res=%d", ins, tbl.ReservedFinalizeBytes())
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants: %v", err)
	}
}

func TestFinalizeScenario_BulkCancel10KRunsNearArenaLimit(t *testing.T) {
	ctx := context.Background()
	const numRuns = 10_000
	fSize := finalizeArenaAllocBytes()
	userChunkSize := int64(arenaClassSizes[0])
	// exact user-data arena budget: numRuns Start items + 1 extra normal Start.
	// Armed FinalizeOnEmpty runs reserve 0 bytes of user-data Arena capacity.
	arenaLimit := int64(numRuns+1) * userChunkSize
	tbl, _, clk, _ := newFinalizeTestTable(t, false, arenaLimit)

	sc := makeFullScope(7, 2, 3, 107)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	baseMS := clk.NowMS()

	// Enqueue, claim, and confirm 10,000 FinalizeOnEmpty runs in batches.
	const batch = 250
	for start := 0; start < numRuns; start += batch {
		for i := start; i < start+batch; i++ {
			gid := makeGroupIDWithTS(baseMS, uint64(i+1))
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer:         ptrStep,
				ItemID:          []byte(fmt.Sprintf("bulk10k-%d", i)),
				GroupID:         gid,
				AtMS:            baseMS,
				Payload:         []byte("p"),
				FinalizeOnEmpty: true,
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     ptrStep,
			MaxItems:    batch,
			Provisional: true,
			LeaseTTLMS:  60_000,
			ClientID:    "w-bulk",
		})
		if err != nil || len(cl.Items) != batch {
			t.Fatalf("ClaimBatch batch %d: len=%d err=%v", start, len(cl.Items), err)
		}
		for _, it := range cl.Items {
			if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				LeaseTTLMS: 60_000,
				ClientID:   "w-bulk",
			}); err != nil {
				t.Fatalf("ConfirmLease %x: %v", it.ItemIDHash, err)
			}
		}
	}

	if got := tbl.ReservedFinalizeBytes(); got != 0 {
		t.Fatalf("want ReservedFinalizeBytes=0, got %d", got)
	}

	// Enqueue one more FinalizeOnEmpty Start (takes the last remaining 4 KiB chunk!).
	extraGID := makeGroupIDWithTS(baseMS+100_000, 999999)
	extraResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrStep,
		ItemID:          []byte("extra-start"),
		GroupID:         extraGID,
		AtMS:            baseMS,
		Payload:         []byte("p"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue extra-start: %v", err)
	}

	// Now user-data arena is 100% full (AllocatedBytes == ArenaMaxBytes)!
	// 1) Normal Enqueue MUST fail with ErrArenaFull!
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrStep,
		ItemID:  []byte("over-limit"),
		GroupID: makeGroupIDWithTS(baseMS+100_000, 1000001),
		AtMS:    baseMS,
		Payload: []byte("p"),
	}); !errors.Is(err, queue.ErrArenaFull) {
		t.Fatalf("normal Enqueue at limit must return ErrArenaFull, got %v", err)
	}

	// 2) ConfirmLease on extra-start SUCCEEDS even at 100% full user-data Arena
	//    because armed runs reserve 0 bytes of user-data Arena capacity!
	clExtra, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, Provisional: true, LeaseTTLMS: 10_000, ClientID: "w-extra"})
	if err != nil || len(clExtra.Items) != 1 || clExtra.Items[0].ItemIDHash != extraResp.ItemIDHash {
		t.Fatalf("Claim extra-start: items=%d err=%v", len(clExtra.Items), err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: extraResp.ItemIDHash,
		LeaseToken: clExtra.Items[0].LeaseToken,
		LeaseTTLMS: 60_000,
		ClientID:   "w-extra",
	}); err != nil {
		t.Fatalf("ConfirmLease at user-data ArenaMaxBytes must succeed, got %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, extraGID); !ins.Tracked || ins.NormalJobs != 1 {
		t.Fatalf("ConfirmLease must track extra run: %+v", ins)
	}

	// 3) Single BulkCancel empties ALL 10,000 runs right at user-data ArenaMaxBytes ->
	//    ALL 10,000 F jobs MUST enqueue atomically into the 64-byte finalize pool with ZERO ErrArenaFull!
	if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: sc.L4,
		StartMS:    baseMS - 1,
		EndMS:      baseMS + 1,
	}); err != nil {
		t.Fatalf("BulkCancel 10K runs: %v", err)
	}
	if got := tbl.FinalizePoolAllocatedBytes(); got != int64(numRuns)*fSize {
		t.Fatalf("after BulkCancel 10K want FinalizePoolAllocatedBytes=%d, got %d", int64(numRuns)*fSize, got)
	}
	if st := tbl.Stats(); st.HotItemCount != numRuns {
		t.Fatalf("expected %d F jobs in HeadWindow, got HotItemCount=%d", numRuns, st.HotItemCount)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants after 10K BulkCancel: %v", err)
	}

	// spot-claim a batch of F jobs to confirm they are live and claimable.
	clF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 100, LeaseTTLMS: 5000, ClientID: "w-fin"})
	if err != nil || len(clF.Items) != 100 {
		t.Fatalf("ClaimBatch 100 F jobs: len=%d err=%v", len(clF.Items), err)
	}
}

func TestFinalizeScenario_CombinedSingletonAndCheckpointParity(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, cold := newFinalizeTestTable(t, true, 0)

	sc := makeFullScope(8, 2, 3, 108)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	sglKey := queue.HashSingletonKey("combined-k1")
	run1 := makeGroupIDWithTS(clk.NowMS(), 1)
	run2 := makeGroupIDWithTS(clk.NowMS(), 2)

	// 1. Enqueue Start with BOTH HasSingletonKey AND FinalizeOnEmpty!
	startResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptrStep,
		ItemID:           []byte("comb-start-1"),
		GroupID:          run1,
		AtMS:             clk.NowMS(),
		Payload:          []byte("s1"),
		SingletonKeyHash: sglKey,
		HasSingletonKey:  true,
		TrackSingleton:   true,
		FinalizeOnEmpty:  true,
	})
	if err != nil {
		t.Fatalf("Enqueue comb-start-1: %v", err)
	}
	// already tracked by singleton (NormalJobs=1, HasSingleton=true), ReservedFinalizeBytes=0 until ConfirmLease!
	if ins := tbl.InspectRun(sc.L4, run1); !ins.Tracked || ins.NormalJobs != 1 || !ins.HasSingleton || ins.Finalizing {
		t.Fatalf("after singleton Enqueue: %+v", ins)
	}
	if tbl.ReservedFinalizeBytes() != 0 {
		t.Fatalf("before ConfirmLease want ReservedFinalizeBytes=0, got %d", tbl.ReservedFinalizeBytes())
	}

	// ConfirmLease promotes the existing singleton entry WITHOUT double-counting Start!
	cl1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, Provisional: true, LeaseTTLMS: 2000, ClientID: "w1"})
	if err != nil || len(cl1.Items) != 1 {
		t.Fatalf("Claim comb-start-1: %v", err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: cl1.Items[0].LeaseToken, LeaseTTLMS: 10_000, ClientID: "w1"}); err != nil {
		t.Fatalf("Confirm comb-start-1: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, run1); !ins.Tracked || ins.NormalJobs != 1 || !ins.HasSingleton || ins.Finalizing {
		t.Fatalf("after ConfirmLease must not double-count Start: %+v", ins)
	}
	if tbl.ReservedFinalizeBytes() != 0 {
		t.Fatalf("want ReservedFinalizeBytes=0, got %d", tbl.ReservedFinalizeBytes())
	}

	// Checkpoint & Restore round-trip parity BEFORE Ack!
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	snapBefore := tbl.RunTrackerSnapshot()
	sglBefore := tbl.SingletonSnapshot()

	log2 := NewLocalLog()
	tbl2, err := NewTable(TableOptions{VShard: 1, Log: log2, Clock: clk, Cold: cold, PoisonOnFree: true})
	if err != nil {
		t.Fatalf("NewTable tbl2: %v", err)
	}
	defer func() { _ = tbl2.Close() }()
	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	if !RunTrackerSnapshotsEqual(snapBefore, tbl2.RunTrackerSnapshot()) {
		t.Fatalf("checkpoint/restore RunTrackerSnapshot mismatch:\nbefore=%+v\nafter=%+v", snapBefore, tbl2.RunTrackerSnapshot())
	}
	if !SingletonSnapshotsEqual(sglBefore, tbl2.SingletonSnapshot()) {
		t.Fatalf("checkpoint/restore SingletonSnapshot mismatch")
	}
	if tbl2.ReservedFinalizeBytes() != 0 {
		t.Fatalf("restored ReservedFinalizeBytes=%d, want 0", tbl2.ReservedFinalizeBytes())
	}
	if err := tbl2.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("tbl2 VerifyRunTrackerInvariants: %v", err)
	}

	// ack run1's Start.
	//   - singleton lock releases IMMEDIATELY (even while F is live!)
	//   - run2 can immediately acquire sglKey!
	//   - run1 stays tracked with Finalizing=true until F(run1) is acked!
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: cl1.Items[0].LeaseToken, ClientID: "w1"}); err != nil {
		t.Fatalf("Ack run1 start: %v", err)
	}
	if _, held, err := tbl.GetSingletonRunID(sc.L4, sglKey); err != nil || held {
		t.Fatalf("singleton lock MUST release immediately when NormalJobs hits 0, decoupled from F (err=%v)", err)
	}
	if ins := tbl.InspectRun(sc.L4, run1); !ins.Tracked || ins.NormalJobs != 0 || !ins.Finalizing || ins.HasSingleton {
		t.Fatalf("after Ack run1 want Finalizing=true HasSingleton=false, got %+v", ins)
	}

	// replacement run2 acquires sglKey while F(run1) is still queued!
	r2Resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptrStep,
		ItemID:           []byte("comb-start-2"),
		GroupID:          run2,
		AtMS:             clk.NowMS(),
		Payload:          []byte("s2"),
		SingletonKeyHash: sglKey,
		HasSingletonKey:  true,
		TrackSingleton:   true,
		FinalizeOnEmpty:  true,
	})
	if err != nil {
		t.Fatalf("Enqueue run2 while F(run1) live: %v", err)
	}
	if owner, held, err := tbl.GetSingletonRunID(sc.L4, sglKey); err != nil || !held || owner != run2 {
		t.Fatalf("want sglKey held by run2, got held=%v owner=%x err=%v", held, owner, err)
	}
	// Confirm run2, then ReleaseSingleton on run2 -> singleton lock released, FinalizeOnEmpty preserved!
	cl2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, Provisional: true, LeaseTTLMS: 2000, ClientID: "w2"})
	if err != nil || len(cl2.Items) != 1 {
		t.Fatalf("Claim run2: %v", err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: r2Resp.ItemIDHash, LeaseToken: cl2.Items[0].LeaseToken, LeaseTTLMS: 10_000, ClientID: "w2"}); err != nil {
		t.Fatalf("Confirm run2: %v", err)
	}
	if prev, rel, err := tbl.ReleaseSingleton(ctx, queue.ReleaseSingletonReq{ScopeL4: sc.L4, KeyHash: sglKey, ExpectedGroupID: run2}); err != nil || !rel || prev != run2 {
		t.Fatalf("ReleaseSingleton run2: prev=%x rel=%v err=%v", prev, rel, err)
	}
	if ins := tbl.InspectRun(sc.L4, run2); !ins.Tracked || ins.NormalJobs != 1 || ins.HasSingleton {
		t.Fatalf("ReleaseSingleton on FinalizeOnEmpty run must keep run tracked: %+v", ins)
	}

	// Ack F(run1) -> run1 untracked; Ack run2 + F(run2) -> all clean!
	clF1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-fin"})
	if err != nil || len(clF1.Items) != 1 || clF1.Items[0].GroupID != run1 {
		t.Fatalf("Claim F(run1): %+v err=%v", clF1.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clF1.Items[0].ItemIDHash, LeaseToken: clF1.Items[0].LeaseToken, ClientID: "w-fin"}); err != nil {
		t.Fatalf("Ack F(run1): %v", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: r2Resp.ItemIDHash, LeaseToken: cl2.Items[0].LeaseToken, ClientID: "w2"}); err != nil {
		t.Fatalf("Ack run2: %v", err)
	}
	clF2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-fin"})
	if err != nil || len(clF2.Items) != 1 || clF2.Items[0].GroupID != run2 {
		t.Fatalf("Claim F(run2): %+v err=%v", clF2.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clF2.Items[0].ItemIDHash, LeaseToken: clF2.Items[0].LeaseToken, ClientID: "w-fin"}); err != nil {
		t.Fatalf("Ack F(run2): %v", err)
	}
	if tbl.ReservedFinalizeBytes() != 0 || len(tbl.RunTrackerSnapshot()) != 0 {
		t.Fatalf("expected empty tracker at quiescence: res=%d snap=%+v", tbl.ReservedFinalizeBytes(), tbl.RunTrackerSnapshot())
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("final VerifyRunTrackerInvariants: %v", err)
	}
}

// ============================================================================
// run tracker regressions
// ============================================================================

// ValidateCommitLease and applyCommitLeaseLocked agree on when a successor
// keeps a run active, so validation and apply transfer singleton locks in
// the same order.
//
//   - (a) G1 (!FinalizeOnEmpty) owns (L4, K); CommitLease(I1, [S1(G1, L4, untracked), S2(G2, L4, HasSingletonKey: K)])
//     releases G1's lock first so G2 acquires (L4, K) and G3 is rejected with ErrSingletonExists.
//   - (b) G1 (!FinalizeOnEmpty) owns (L4, K); CommitLease(I1, [S1(G1, L4_other, TrackSingleton: true), S2(G2, L4, HasSingletonKey: K)])
//     does NOT falsely reject G2, and transfers (L4, K) cleanly to G2.
func TestAuditP0_1_CommitLeaseKeepAliveUnified(t *testing.T) {
	ctx := context.Background()

	t.Run("untracked_same_L4_successor_transfers_lock", func(t *testing.T) {
		tbl, _, clk, _ := newFinalizeTestTable(t, false, 0)
		sc := makeFullScope(10, 1, 1, 501)
		ptr := makeRunTestPtr(sc, 1)
		kHash := queue.HashSingletonKey("sgl-p01-a")

		g1 := makeGroupIDWithTS(clk.NowMS(), 1)
		g2 := makeGroupIDWithTS(clk.NowMS(), 2)
		g3 := makeGroupIDWithTS(clk.NowMS(), 3)

		r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:          ptr,
			ItemID:           []byte("p01a-i1"),
			GroupID:          g1,
			AtMS:             clk.NowMS(),
			Payload:          []byte("i1"),
			SingletonKeyHash: kHash,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		})
		if err != nil {
			t.Fatalf("Enqueue I1: %v", err)
		}
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("Claim I1: items=%d err=%v", len(cl.Items), err)
		}

		if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{ItemIDHash: r1.ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, ClientID: "w1"},
			Next: []queue.EnqueueReq{
				{
					Pointer: ptr,
					ItemID:  []byte("p01a-s1-untracked"),
					GroupID: g1,
					AtMS:    clk.NowMS(),
					Payload: []byte("s1"),
				},
				{
					Pointer:          ptr,
					ItemID:           []byte("p01a-s2-g2"),
					GroupID:          g2,
					AtMS:             clk.NowMS(),
					Payload:          []byte("s2"),
					SingletonKeyHash: kHash,
					HasSingletonKey:  true,
					TrackSingleton:   true,
				},
			},
		}); err != nil {
			t.Fatalf("CommitLease should succeed and transfer lock to G2: %v", err)
		}

		owner, held, err := tbl.GetSingletonRunID(sc.L4, kHash)
		if err != nil || !held || owner != g2 {
			t.Fatalf("want (L4, K) held by G2=%x, got held=%v owner=%x err=%v", g2, held, owner, err)
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:          ptr,
			ItemID:           []byte("p01a-g3"),
			GroupID:          g3,
			AtMS:             clk.NowMS(),
			Payload:          []byte("g3"),
			SingletonKeyHash: kHash,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		}); !errors.Is(err, queue.ErrSingletonExists) {
			t.Fatalf("expected ErrSingletonExists for G3, got %v", err)
		}
		if err := tbl.VerifyRunTrackerInvariants(); err != nil {
			t.Fatalf("VerifyRunTrackerInvariants: %v", err)
		}
	})

	t.Run("different_L4_track_singleton_successor_transfers_lock", func(t *testing.T) {
		tbl, _, clk, _ := newFinalizeTestTable(t, false, 0)
		sc := makeFullScope(10, 1, 1, 502)
		scOther := makeFullScope(10, 1, 1, 9502)
		ptr := makeRunTestPtr(sc, 1)
		ptrOther := makeRunTestPtr(scOther, 1)
		kHash := queue.HashSingletonKey("sgl-p01-b")

		g1 := makeGroupIDWithTS(clk.NowMS(), 11)
		g2 := makeGroupIDWithTS(clk.NowMS(), 12)
		g3 := makeGroupIDWithTS(clk.NowMS(), 13)

		r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:          ptr,
			ItemID:           []byte("p01b-i1"),
			GroupID:          g1,
			AtMS:             clk.NowMS(),
			Payload:          []byte("i1"),
			SingletonKeyHash: kHash,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		})
		if err != nil {
			t.Fatalf("Enqueue I1: %v", err)
		}
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("Claim I1: items=%d err=%v", len(cl.Items), err)
		}

		if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{ItemIDHash: r1.ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, ClientID: "w1"},
			Next: []queue.EnqueueReq{
				{
					Pointer:        ptrOther,
					ItemID:         []byte("p01b-s1-other-l4"),
					GroupID:        g1,
					AtMS:           clk.NowMS(),
					Payload:        []byte("s1"),
					TrackSingleton: true,
				},
				{
					Pointer:          ptr,
					ItemID:           []byte("p01b-s2-g2"),
					GroupID:          g2,
					AtMS:             clk.NowMS(),
					Payload:          []byte("s2"),
					SingletonKeyHash: kHash,
					HasSingletonKey:  true,
					TrackSingleton:   true,
				},
			},
		}); err != nil {
			t.Fatalf("CommitLease should NOT falsely reject G2: %v", err)
		}

		owner, held, err := tbl.GetSingletonRunID(sc.L4, kHash)
		if err != nil || !held || owner != g2 {
			t.Fatalf("want (L4, K) held by G2=%x, got held=%v owner=%x err=%v", g2, held, owner, err)
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:          ptr,
			ItemID:           []byte("p01b-g3"),
			GroupID:          g3,
			AtMS:             clk.NowMS(),
			Payload:          []byte("g3"),
			SingletonKeyHash: kHash,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		}); !errors.Is(err, queue.ErrSingletonExists) {
			t.Fatalf("expected ErrSingletonExists for G3, got %v", err)
		}
		if err := tbl.VerifyRunTrackerInvariants(); err != nil {
			t.Fatalf("VerifyRunTrackerInvariants: %v", err)
		}
	})
}

// the run tracker rejects singleton locks for another L4 scope and preserves
// tracked runs during checkpoint restore and compaction.
//
//   - acquiring a singleton lock for an already-tracked run under a different
//     Scope.L4 is rejected with ErrInvalidArg in both NormalJobs > 0 and
//     Finalizing == true / NormalJobs == 0 states, across Enqueue & CommitLease.
//   - OnEnqueue itself guards Scope.L4 before allocLockLocked.
//   - Checkpoint round-trip and CompactIfSparse preserve all tracked runs
//     transactionally (even if restoreLocked fails on corrupt state).
func TestAuditP0_2_MismatchedScopeL4SingletonAndTransactionalCompact(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _ := newFinalizeTestTable(t, false, 0)

	scA := makeFullScope(11, 1, 1, 601)
	scB := makeFullScope(11, 1, 1, 602)
	ptrA := makeRunTestPtr(scA, 1)
	ptrB := makeRunTestPtr(scB, 1)
	g := makeGroupIDWithTS(clk.NowMS(), 21)
	kB := queue.HashSingletonKey("sgl-mismatch-b")

	// track G under L4_A with FinalizeOnEmpty=true, LockIdx==0, NormalJobs==1.
	startResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrA,
		ItemID:          []byte("p02-start"),
		GroupID:         g,
		AtMS:            clk.NowMS(),
		Payload:         []byte("start"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue start: %v", err)
	}
	clStart, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrA, MaxItems: 1, Provisional: true, LeaseTTLMS: 2000, ClientID: "w1"})
	if err != nil || len(clStart.Items) != 1 {
		t.Fatalf("Claim start: items=%d err=%v", len(clStart.Items), err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, LeaseTTLMS: 10_000, ClientID: "w1"}); err != nil {
		t.Fatalf("ConfirmLease: %v", err)
	}

	// case 1: NormalJobs > 0, LockIdx == 0 -> Enqueue with L4_B + HasSingletonKey rejected!
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptrB,
		ItemID:           []byte("p02-bad-enq-active"),
		GroupID:          g,
		AtMS:             clk.NowMS(),
		Payload:          []byte("bad"),
		SingletonKeyHash: kB,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("expected ErrInvalidArg for mismatched Scope.L4 singleton (NormalJobs>0), got %v", err)
	}

	// case 2: CommitLease on G (FinalizeOnEmpty=true, NormalJobs==1) with Next on L4_B + HasSingletonKey rejected!
	if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, ClientID: "w1"},
		Next: []queue.EnqueueReq{{
			Pointer:          ptrB,
			ItemID:           []byte("p02-bad-commit-next"),
			GroupID:          g,
			AtMS:             clk.NowMS(),
			Payload:          []byte("bad"),
			SingletonKeyHash: kB,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		}},
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("expected ErrInvalidArg for mismatched Scope.L4 in CommitLease, got %v", err)
	}

	// Ack Start -> G enters Finalizing=true, NormalJobs=0.
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, ClientID: "w1"}); err != nil {
		t.Fatalf("Ack start: %v", err)
	}
	if ins := tbl.InspectRun(scA.L4, g); !ins.Tracked || ins.NormalJobs != 0 || !ins.Finalizing {
		t.Fatalf("expected Finalizing=true NormalJobs=0, got %+v", ins)
	}

	// case 3: Finalizing == true, NormalJobs == 0 -> Enqueue with L4_B + HasSingletonKey rejected!
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptrB,
		ItemID:           []byte("p02-bad-enq-finalizing"),
		GroupID:          g,
		AtMS:             clk.NowMS(),
		Payload:          []byte("bad"),
		SingletonKeyHash: kB,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("expected ErrInvalidArg for mismatched Scope.L4 singleton (Finalizing=true), got %v", err)
	}

	// direct defense-in-depth check on runTracker.OnEnqueue.
	tbl.runs.OnEnqueue(singletonLockKey{ScopeL4: scB.L4, KeyHash: kB}, true, true, g, queue.HashItemID([]byte("direct-bad")), scB, ptrB.PointerHash())
	if _, held, err := tbl.GetSingletonRunID(scB.L4, kB); err != nil || held {
		t.Fatalf("OnEnqueue must not allocate lock for mismatched Scope.L4 (err=%v)", err)
	}

	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants: %v", err)
	}

	// Checkpoint/restore round-trip must succeed cleanly.
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	tbl2, err := NewTable(TableOptions{VShard: 1, Log: NewLocalLog(), Clock: clk, PoisonOnFree: true})
	if err != nil {
		t.Fatalf("NewTable tbl2: %v", err)
	}
	defer func() { _ = tbl2.Close() }()
	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	if err := tbl2.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("tbl2 VerifyRunTrackerInvariants: %v", err)
	}

	// transactional CompactIfSparse: corrupt entry must NOT wipe surviving runs.
	rt := newRunTracker()
	const burstN = 1200
	gids := make([][16]byte, burstN)
	items := make([]queue.ItemKey, burstN)
	for i := 0; i < burstN; i++ {
		gids[i] = makeGroupIDWithTS(3000+int64(i), uint64(i+1))
		items[i] = queue.HashItemID([]byte(fmt.Sprintf("p02-burst-%d", i)))
		rt.OnConfirmFinalizeOnEmpty(gids[i], scA, ptrA.PointerHash(), items[i])
	}
	for i := 2; i < burstN; i++ {
		rt.OnItemRemoved(items[i])
		rt.OnFinalizeAcked(gids[i])
	}
	// inject a deliberately corrupt flag combination on gids[1] so restoreLocked returns an error.
	rt.mu.Lock()
	badRun := rt.runAt(rt.runIdx[gids[1]])
	badRun.FinalizeOnEmpty = false
	badRun.Finalizing = true
	rt.unfinalizedCount--
	rt.mu.Unlock()

	rt.CompactIfSparse()
	if ins := rt.InspectRun(scA.L4, gids[0]); !ins.Tracked || ins.NormalJobs != 1 {
		t.Fatalf("transactional CompactIfSparse wiped valid run gids[0] on restore error: %+v", ins)
	}
	if rt.runActive != 2 {
		t.Fatalf("transactional CompactIfSparse lost active runs on restore error: got runActive=%d, want 2", rt.runActive)
	}
	// Fix corruption and verify CompactIfSparse now succeeds and shrinks cleanly.
	rt.mu.Lock()
	badRun.FinalizeOnEmpty = true
	rt.mu.Unlock()
	rt.CompactIfSparse()
	if cap(rt.runs) >= burstN {
		t.Fatalf("expected CompactIfSparse to shrink cap(runs) below %d, got %d", burstN, cap(rt.runs))
	}
	if ins := rt.InspectRun(scA.L4, gids[0]); !ins.Tracked || ins.NormalJobs != 1 {
		t.Fatalf("gids[0] missing after successful CompactIfSparse: %+v", ins)
	}
	if err := rt.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after CompactIfSparse: %v", err)
	}
}

// ItemFlagFinalize and FinalizePointer are protected across Enqueue,
// CommitLease, Table.Requeue,
// applyRequeueLocked, and reinsertFromInProgLocked.
func TestAuditP0_3_ProtectFinalizeFlagAndPointer(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 0)

	sc := makeFullScope(12, 1, 1, 701)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrStep2 := makeRunTestPtr(sc, 2)
	ptrFin := queue.FinalizePointer(sc)
	runID := makeGroupIDWithTS(clk.NowMS(), 31)

	// 1. direct Enqueue onto FinalizePointer -> ErrInvalidArg.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrFin,
		ItemID:  []byte("p03-direct-fin"),
		GroupID: runID,
		AtMS:    clk.NowMS(),
		Payload: []byte("bad"),
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("direct Enqueue onto FinalizePointer: want ErrInvalidArg, got %v", err)
	}

	// 2. normal tracked FinalizeOnEmpty item: Requeue with ItemFlagFinalize stripped &
	//    Requeue with NewPointer=FinalizePointer rejected.
	startResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrStep,
		ItemID:          []byte("p03-start"),
		GroupID:         runID,
		AtMS:            clk.NowMS(),
		Payload:         []byte("start"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue start: %v", err)
	}
	clStart, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, Provisional: true, LeaseTTLMS: 2000, ClientID: "w1"})
	if err != nil || len(clStart.Items) != 1 {
		t.Fatalf("Claim start: items=%d err=%v", len(clStart.Items), err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, LeaseTTLMS: 10_000, ClientID: "w1"}); err != nil {
		t.Fatalf("ConfirmLease: %v", err)
	}

	// CommitLease targeting FinalizePointer -> ErrInvalidArg.
	if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, ClientID: "w1"},
		Next: []queue.EnqueueReq{{
			Pointer: ptrFin,
			ItemID:  []byte("p03-commit-fin"),
			GroupID: runID,
			AtMS:    clk.NowMS(),
			Payload: []byte("bad"),
		}},
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("CommitLease targeting FinalizePointer: want ErrInvalidArg, got %v", err)
	}

	// Requeue normal item with NewPointer = FinalizePointer -> ErrInvalidArg.
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: startResp.ItemIDHash,
		LeaseToken: clStart.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
		NewPointer: &ptrFin,
		ClientID:   "w1",
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("Requeue normal item to FinalizePointer: want ErrInvalidArg, got %v", err)
	}

	// Requeue normal item with Flags = ItemFlagFinalize -> flag stripped, AckLease triggers F!
	badFlags := queue.ItemFlagFinalize | queue.ItemFlagFinalizeOnEmpty
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: startResp.ItemIDHash,
		LeaseToken: clStart.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
		Flags:      &badFlags,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("Requeue normal item with ItemFlagFinalize: %v", err)
	}
	clStart2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
	if err != nil || len(clStart2.Items) != 1 {
		t.Fatalf("re-claim start: items=%d err=%v", len(clStart2.Items), err)
	}
	if clStart2.Items[0].Flags&queue.ItemFlagFinalize != 0 {
		t.Fatalf("ItemFlagFinalize was not stripped on Requeue: flags=0x%x", clStart2.Items[0].Flags)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart2.Items[0].LeaseToken, ClientID: "w1"}); err != nil {
		t.Fatalf("Ack start2: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 0 || !ins.Finalizing {
		t.Fatalf("expected F triggered after acking requeued normal item, got %+v", ins)
	}

	// 3. Requeue F with non-finalize NewPointer -> ErrInvalidArg, F stays on FinalizePointer!
	clF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-fin"})
	if err != nil || len(clF.Items) != 1 {
		t.Fatalf("Claim F: items=%d err=%v", len(clF.Items), err)
	}
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: clF.Items[0].ItemIDHash,
		LeaseToken: clF.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
		NewPointer: &ptrStep2,
		ClientID:   "w-fin",
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("Requeue F to non-finalize pointer: want ErrInvalidArg, got %v", err)
	}
	// Requeue F cleanly (same pointer, Flags=0) -> ItemFlagFinalize preserved and stays on ptrFin!
	zeroFlags := uint16(0)
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: clF.Items[0].ItemIDHash,
		LeaseToken: clF.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
		Flags:      &zeroFlags,
		ClientID:   "w-fin",
	}); err != nil {
		t.Fatalf("Requeue F on same pointer: %v", err)
	}
	clF2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-fin"})
	if err != nil || len(clF2.Items) != 1 || clF2.Items[0].Flags&queue.ItemFlagFinalize == 0 {
		t.Fatalf("F must remain on FinalizePointer with ItemFlagFinalize preserved: items=%+v err=%v", clF2.Items, err)
	}

	// defense-in-depth WAL replay check: raw OpRequeue trying to move F off FinalizePointer
	// must keep F on FinalizePointer with ItemFlagFinalize intact.
	tbl.cmu.Lock()
	rawMoveF := Mutation{
		Op:         OpRequeue,
		ItemIDHash: clF2.Items[0].ItemIDHash,
		LeaseToken: clF2.Items[0].LeaseToken,
		AtMS:       clk.NowMS(),
		NowMS:      clk.NowMS(),
		HasPointer: true,
		Pointer:    ptrStep2,
		HasFlags:   true,
		Flags:      0,
	}
	if err := tbl.applyRequeueLocked(tbl.AppliedLSN()+1, &rawMoveF, nil); err != nil {
		tbl.cmu.Unlock()
		t.Fatalf("applyRequeueLocked defense-in-depth for F: %v", err)
	}
	tbl.cmu.Unlock()
	clF3, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-fin"})
	if err != nil || len(clF3.Items) != 1 || clF3.Items[0].Flags&queue.ItemFlagFinalize == 0 {
		t.Fatalf("WAL replay OpRequeue must never move F off FinalizePointer: items=%+v err=%v", clF3.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clF3.Items[0].ItemIDHash, LeaseToken: clF3.Items[0].LeaseToken, ClientID: "w-fin"}); err != nil {
		t.Fatalf("Ack F: %v", err)
	}

	// 4. Zero-GroupID item Requeue.  a change of ItemFlagFinalizeOnEmpty is
	// rejected, and ItemFlagFinalize is stripped.
	zeroResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrStep,
		ItemID:  []byte("p03-zero-gid"),
		GroupID: [16]byte{},
		AtMS:    clk.NowMS(),
		Payload: []byte("z"),
	})
	if err != nil {
		t.Fatalf("Enqueue zero-GroupID item: %v", err)
	}
	clZero, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
	if err != nil || len(clZero.Items) != 1 {
		t.Fatalf("Claim zero-GroupID item: items=%d err=%v", len(clZero.Items), err)
	}
	bothBadFlags := queue.ItemFlagFinalize | queue.ItemFlagFinalizeOnEmpty
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: zeroResp.ItemIDHash,
		LeaseToken: clZero.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
		Flags:      &bothBadFlags,
		ClientID:   "w1",
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("Requeue zero-GroupID item with FinalizeOnEmpty: err=%v, want ErrInvalidArg", err)
	}
	finOnly := queue.ItemFlagFinalize
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: zeroResp.ItemIDHash,
		LeaseToken: clZero.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
		Flags:      &finOnly,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("Requeue zero-GroupID item: %v", err)
	}
	clZero2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
	if err != nil || len(clZero2.Items) != 1 {
		t.Fatalf("re-claim zero-GroupID item: items=%d err=%v", len(clZero2.Items), err)
	}
	if clZero2.Items[0].Flags&(queue.ItemFlagFinalize|queue.ItemFlagFinalizeOnEmpty) != 0 {
		t.Fatalf("zero-GroupID Requeue must strip ItemFlagFinalize and ItemFlagFinalizeOnEmpty, got flags=0x%x", clZero2.Items[0].Flags)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: zeroResp.ItemIDHash, LeaseToken: clZero2.Items[0].LeaseToken, ClientID: "w1"}); err != nil {
		t.Fatalf("Ack zero-GroupID item: %v", err)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants: %v", err)
	}
}

// When the finalize slab pool is at FinalizePoolMaxBytes (1-slot pool), every
// finalize-producing operation (AckLease, CancelItem, CancelGroup,
// CancelPointer, BulkCancel, MutateItemByID(Delete)) stages overflow F jobs in
// pendingFinalizes without stalling apply, keeps all invariants intact, and
// drains every F job cleanly once pool slots are freed.
func TestFinalizeAllocFallbackStagesPendingWithoutStalling(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log,
		Clock:                clk,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize, // exact 1-slot pool (64 B)
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	sc := makeFullScope(13, 1, 1, 801)
	ptrMain := makeRunTestPtr(sc, 1)
	ptrCancelPtr := makeRunTestPtr(sc, 2)
	ptrBulk := makeRunTestPtr(sc, 3)
	ptrFin := queue.FinalizePointer(sc)
	baseMS := clk.NowMS()

	armRun := func(ptr queue.PointerKey, gid [16]byte, itemID string) (queue.ItemKey, uint64) {
		t.Helper()
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:         ptr,
			ItemID:          []byte(itemID),
			GroupID:         gid,
			AtMS:            baseMS,
			Payload:         []byte("start"),
			FinalizeOnEmpty: true,
		})
		if err != nil {
			t.Fatalf("Enqueue %s: %v", itemID, err)
		}
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  2000,
			ClientID:    "w1",
		})
		if err != nil || len(cl.Items) != 1 || cl.Items[0].ItemIDHash != resp.ItemIDHash {
			t.Fatalf("Claim %s: items=%+v err=%v", itemID, cl.Items, err)
		}
		if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
			ItemIDHash: resp.ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
			LeaseTTLMS: 30_000,
			ClientID:   "w1",
		}); err != nil {
			t.Fatalf("ConfirmLease %s: %v", itemID, err)
		}
		return resp.ItemIDHash, cl.Items[0].LeaseToken
	}

	// Pin the single 64-byte finalize pool slot with an already-materialized F.
	pinGID := makeGroupIDWithTS(baseMS, 1)
	pinKey, pinTok := armRun(ptrMain, pinGID, "pin-start")
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: pinKey, LeaseToken: pinTok, ClientID: "w1"}); err != nil {
		t.Fatalf("AckLease pin: %v", err)
	}
	if tbl.FinalizePoolAllocatedBytes() != arenaFinalizeChunkSize || tbl.PendingFinalizeCount() != 0 {
		t.Fatalf("after pin: pool=%d pending=%d, want 64 / 0", tbl.FinalizePoolAllocatedBytes(), tbl.PendingFinalizeCount())
	}

	checkPending := func(opName string, gid [16]byte, wantPending int) {
		t.Helper()
		if err := tbl.LastApplyError(); err != nil {
			t.Fatalf("%s: LastApplyError = %v", opName, err)
		}
		if ins := tbl.InspectRun(sc.L4, gid); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 0 {
			t.Fatalf("%s: InspectRun = %+v, want Finalizing=true NormalJobs=0", opName, ins)
		}
		if got := tbl.PendingFinalizeCount(); got != wantPending {
			t.Fatalf("%s: PendingFinalizeCount = %d, want %d", opName, got, wantPending)
		}
		if got := tbl.FinalizePoolAllocatedBytes(); got != arenaFinalizeChunkSize {
			t.Fatalf("%s: FinalizePoolAllocatedBytes = %d, want %d", opName, got, arenaFinalizeChunkSize)
		}
		if err := tbl.VerifyRunTrackerInvariants(); err != nil {
			t.Fatalf("%s: VerifyRunTrackerInvariants: %v", opName, err)
		}
		if err := tbl.CheckRunTrackerAgainstTable(ctx); err != nil {
			t.Fatalf("%s: CheckRunTrackerAgainstTable: %v", opName, err)
		}
	}

	expectedGIDs := map[[16]byte]int{pinGID: 0}

	// 1. AckLease while 1-slot pool is full -> stages pending F.
	ackGID := makeGroupIDWithTS(baseMS, 2)
	expectedGIDs[ackGID] = 0
	ackKey, ackTok := armRun(ptrMain, ackGID, "op-ack")
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: ackKey, LeaseToken: ackTok, ClientID: "w1"}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}
	checkPending("AckLease", ackGID, 1)

	// 2. CancelItem while 1-slot pool is full -> stages pending F.
	cancelItemGID := makeGroupIDWithTS(baseMS, 3)
	expectedGIDs[cancelItemGID] = 0
	ciKey, _ := armRun(ptrMain, cancelItemGID, "op-cancel-item")
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: ptrMain, GroupID: cancelItemGID, ItemIDHash: ciKey}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	checkPending("CancelItem", cancelItemGID, 2)

	// 3. CancelGroup while 1-slot pool is full -> stages pending F.
	cancelGroupGID := makeGroupIDWithTS(baseMS, 4)
	expectedGIDs[cancelGroupGID] = 0
	_, _ = armRun(ptrMain, cancelGroupGID, "op-cancel-group")
	if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: cancelGroupGID}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	checkPending("CancelGroup", cancelGroupGID, 3)

	// 4. CancelPointer while 1-slot pool is full -> stages pending F.
	cancelPtrGID := makeGroupIDWithTS(baseMS, 5)
	expectedGIDs[cancelPtrGID] = 0
	_, _ = armRun(ptrCancelPtr, cancelPtrGID, "op-cancel-pointer")
	if err := tbl.CancelPointer(ctx, ptrCancelPtr); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	checkPending("CancelPointer", cancelPtrGID, 4)

	// 5. BulkCancel while 1-slot pool is full -> stages pending F.
	bulkTS := baseMS + 50_000
	bulkGID := makeGroupIDWithTS(bulkTS, 6)
	expectedGIDs[bulkGID] = 0
	_, _ = armRun(ptrBulk, bulkGID, "op-bulk-cancel")
	if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: sc.L4,
		StartMS:    bulkTS - 1,
		EndMS:      bulkTS + 1,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	checkPending("BulkCancel", bulkGID, 5)

	// 6. MutateItemByID(Delete) while 1-slot pool is full -> stages pending F.
	mutateDelGID := makeGroupIDWithTS(baseMS, 7)
	expectedGIDs[mutateDelGID] = 0
	mdKey, _ := armRun(ptrMain, mutateDelGID, "op-mutate-delete")
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: mdKey,
		Delete:     true,
	}); err != nil {
		t.Fatalf("MutateItemByID(Delete): %v", err)
	}
	checkPending("MutateItemByID(Delete)", mutateDelGID, 6)

	// Drain all 7 finalize jobs (1 initially hot + 6 pending) via ClaimBatch + AckLease.
	drained := 0
	for drained < len(expectedGIDs) {
		clF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptrFin,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "w-drain",
		})
		if err != nil || len(clF.Items) != 1 {
			t.Fatalf("ClaimBatch F at drained=%d: items=%+v err=%v", drained, clF.Items, err)
		}
		f := clF.Items[0]
		if _, ok := expectedGIDs[f.GroupID]; !ok {
			t.Fatalf("unexpected finalize GroupID %x", f.GroupID)
		}
		expectedGIDs[f.GroupID]++
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: f.ItemIDHash,
			LeaseToken: f.LeaseToken,
			ClientID:   "w-drain",
		}); err != nil {
			t.Fatalf("AckLease F %x: %v", f.GroupID, err)
		}
		drained++
	}
	for gid, cnt := range expectedGIDs {
		if cnt != 1 {
			t.Fatalf("run %x finalized %d times, want 1", gid, cnt)
		}
	}
	if tbl.PendingFinalizeCount() != 0 || tbl.FinalizePoolAllocatedBytes() != 0 || len(tbl.RunTrackerSnapshot()) != 0 {
		t.Fatalf("expected clean quiescence: pending=%d pool=%d runs=%d",
			tbl.PendingFinalizeCount(), tbl.FinalizePoolAllocatedBytes(), len(tbl.RunTrackerSnapshot()))
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("final VerifyRunTrackerInvariants: %v", err)
	}
	if err := tbl.CheckRunTrackerAgainstTable(ctx); err != nil {
		t.Fatalf("final CheckRunTrackerAgainstTable: %v", err)
	}
}

// Restore and VerifyInvariants reject Finalizing with FinalizeOnEmpty unset.
// OnFinalizeAcked leaves that run unarmed.
func TestAuditP1_2_RejectFinalizingWithoutFinalizeOnEmpty(t *testing.T) {
	sc := makeFullScope(14, 1, 1, 901)
	p1 := makeRunTestPtr(sc, 1).PointerHash()
	gid := makeGroupIDWithTS(5000, 51)
	i1 := queue.HashItemID([]byte("p12-item-1"))

	// Restore must reject Finalizing=true, FinalizeOnEmpty=false (0 items or >0 items) with errBadCheckpoint.
	badSnaps := [][]RunTrackerSnapshotEntry{
		{{GroupID: gid, Scope: sc, FinalizeOnEmpty: false, Finalizing: true}},
		{{GroupID: gid, Scope: sc, FinalizeOnEmpty: false, Finalizing: true, Items: []RunTrackerSnapshotItem{{ItemIDHash: i1, PointerHash: p1}}}},
	}
	for idx, snap := range badSnaps {
		rt := newRunTracker()
		err := rt.Restore(snap)
		if !errors.Is(err, errBadCheckpoint) {
			t.Fatalf("bad snap %d: want errBadCheckpoint, got %v", idx, err)
		}
		if rt.runActive != 0 || rt.unfinalizedCount != 0 {
			t.Fatalf("bad snap %d: failed Restore left partial state (runActive=%d unfin=%d)", idx, rt.runActive, rt.unfinalizedCount)
		}
	}

	// VerifyInvariants must reject Finalizing=true, FinalizeOnEmpty=false,
	// and OnFinalizeAcked must NOT rearm or increment unfinalizedCount.
	rt := newRunTracker()
	rt.OnConfirmFinalizeOnEmpty(gid, sc, p1, i1)
	// calling OnFinalizeAcked while !Finalizing must be a safe no-op.
	if rearmed, reEnq := rt.OnFinalizeAcked(gid); rearmed || reEnq != nil {
		t.Fatalf("OnFinalizeAcked when !Finalizing must return false/nil, got %v %+v", rearmed, reEnq)
	}
	if ins := rt.InspectRun(sc.L4, gid); !ins.Tracked || ins.NormalJobs != 1 || ins.Finalizing {
		t.Fatalf("OnFinalizeAcked when !Finalizing mutated run: %+v", ins)
	}

	// corrupt run into Finalizing=true, FinalizeOnEmpty=false (NormalJobs=1, LockIdx=0).
	rt.mu.Lock()
	rt.updateRunLocked(rt.runIdx[gid], func(run *trackedRun) {
		run.FinalizeOnEmpty = false
		run.Finalizing = true
	})
	rt.foeCount--
	rt.unfinalizedCount = 0
	rt.mu.Unlock()

	if err := rt.VerifyInvariants(); err == nil {
		t.Fatal("VerifyInvariants must reject Finalizing && !FinalizeOnEmpty")
	}
	if rearmed, reEnq := rt.OnFinalizeAcked(gid); rearmed || reEnq != nil {
		t.Fatalf("OnFinalizeAcked on Finalizing && !FinalizeOnEmpty must NOT rearm or re-enqueue, got %v %+v", rearmed, reEnq)
	}
	if rt.UnfinalizedCount() != 0 {
		t.Fatalf("unfinalizedCount must stay 0, got %d", rt.UnfinalizedCount())
	}
	if ins := rt.InspectRun(sc.L4, gid); ins.Tracked {
		t.Fatalf("orphaned run with !FinalizeOnEmpty && LockIdx==0 should be freed by OnFinalizeAcked, got %+v", ins)
	}
	if err := rt.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after cleanup: %v", err)
	}
}

// runTracker.addItemLocked moves an existing itemHash to another run while
// keeping the old run valid in each state checked by VerifyInvariants.
func TestAuditP1_3_AddItemCrossRunDetachKeepsInvariants(t *testing.T) {
	sc := makeFullScope(15, 1, 1, 1001)
	p1 := makeRunTestPtr(sc, 1).PointerHash()
	p2 := makeRunTestPtr(sc, 2).PointerHash()
	sharedHash := queue.HashItemID([]byte("p13-shared-hash"))
	otherHash := queue.HashItemID([]byte("p13-other-hash"))

	t.Run("old_singleton_only_single_item", func(t *testing.T) {
		rt := newRunTracker()
		g1 := makeGroupIDWithTS(6000, 1)
		g2 := makeGroupIDWithTS(6000, 2)
		lk1 := singletonLockKey{ScopeL4: sc.L4, KeyHash: queue.HashSingletonKey("k1")}
		lk2 := singletonLockKey{ScopeL4: sc.L4, KeyHash: queue.HashSingletonKey("k2")}

		rt.OnEnqueue(lk1, true, true, g1, sharedHash, sc, p1)
		rt.OnEnqueue(lk2, true, true, g2, sharedHash, sc, p2)

		if err := rt.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants failed: %v", err)
		}
		if _, held := rt.GetRunID(lk1); held {
			t.Fatal("old singleton-only run's lock must be released when its last item is detached")
		}
		if ins := rt.InspectRun(sc.L4, g1); ins.Tracked {
			t.Fatalf("old singleton-only run should be freed, got %+v", ins)
		}
		if ins := rt.InspectRun(sc.L4, g2); !ins.Tracked || ins.NormalJobs != 1 || !ins.HasSingleton {
			t.Fatalf("new run g2 should own detached item: %+v", ins)
		}
	})

	t.Run("old_finalize_on_empty_single_item", func(t *testing.T) {
		rt := newRunTracker()
		g1 := makeGroupIDWithTS(6000, 3)
		g2 := makeGroupIDWithTS(6000, 4)

		var corrupt []error
		rt.onCorrupt = func(_ uint8, _ [16]byte, err error) { corrupt = append(corrupt, err) }
		rt.OnConfirmFinalizeOnEmpty(g1, sc, p1, sharedHash)
		rt.OnConfirmFinalizeOnEmpty(g2, sc, p2, sharedHash)

		// the old run has no F, so it stays tracked for repair and the
		// tracker check reports it.
		if len(corrupt) != 1 {
			t.Fatalf("want one corruption report, got %v", corrupt)
		}
		if ins := rt.InspectRun(sc.L4, g1); !ins.Tracked || ins.NormalJobs != 0 || ins.Finalizing {
			t.Fatalf("old run should stay tracked with no jobs: %+v", ins)
		}
		if err := rt.VerifyInvariants(); err == nil {
			t.Fatal("VerifyInvariants must report the old run with no jobs and no F")
		}
		if rt.UnfinalizedCount() != 2 {
			t.Fatalf("want unfinalizedCount=2, got %d", rt.UnfinalizedCount())
		}
	})

	t.Run("old_finalizing_with_arrived_item_and_lock", func(t *testing.T) {
		rt := newRunTracker()
		g1 := makeGroupIDWithTS(6000, 5)
		g2 := makeGroupIDWithTS(6000, 6)
		lk1 := singletonLockKey{ScopeL4: sc.L4, KeyHash: queue.HashSingletonKey("k1-fin")}
		lk2 := singletonLockKey{ScopeL4: sc.L4, KeyHash: queue.HashSingletonKey("k2-fin")}

		rt.OnConfirmFinalizeOnEmpty(g1, sc, p1, otherHash)
		rt.OnItemRemoved(otherHash) // g1 is now Finalizing=true, NormalJobs=0
		rt.OnEnqueue(lk1, true, true, g1, sharedHash, sc, p1)
		rt.OnEnqueue(lk2, true, true, g2, sharedHash, sc, p2)

		if err := rt.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants failed: %v", err)
		}
		if ins := rt.InspectRun(sc.L4, g1); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 0 || ins.HasSingleton {
			t.Fatalf("old finalizing run should stay Finalizing=true with lock released: %+v", ins)
		}
	})

	t.Run("old_run_with_two_items", func(t *testing.T) {
		rt := newRunTracker()
		g1 := makeGroupIDWithTS(6000, 7)
		g2 := makeGroupIDWithTS(6000, 8)

		rt.OnConfirmFinalizeOnEmpty(g1, sc, p1, sharedHash)
		rt.OnEnqueue(singletonLockKey{}, false, false, g1, otherHash, sc, p1)
		rt.OnConfirmFinalizeOnEmpty(g2, sc, p2, sharedHash)

		if err := rt.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants failed: %v", err)
		}
		if ins := rt.InspectRun(sc.L4, g1); !ins.Tracked || ins.NormalJobs != 1 {
			t.Fatalf("old run should retain remaining item: %+v", ins)
		}
	})
}

// ParkBucket and UnclaimAndPark skip FinalizePointer, so workers can still
// claim the finalize job immediately.
func TestAuditT2P1_2_ParkBucketExemptsFinalizePointer(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 0)

	sc := makeFullScope(16, 1, 1, 1101)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	runID := makeGroupIDWithTS(clk.NowMS(), 61)

	startResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrStep,
		ItemID:          []byte("park-start"),
		GroupID:         runID,
		AtMS:            clk.NowMS(),
		Payload:         []byte("s"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	clStart, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, Provisional: true, LeaseTTLMS: 2000, ClientID: "w1"})
	if err != nil || len(clStart.Items) != 1 {
		t.Fatalf("Claim start: items=%d err=%v", len(clStart.Items), err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, LeaseTTLMS: 5000, ClientID: "w1"}); err != nil {
		t.Fatalf("ConfirmLease: %v", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, ClientID: "w1"}); err != nil {
		t.Fatalf("Ack start: %v", err)
	}

	// ParkBucket on FinalizePointer must be a no-op -> F remains immediately claimable.
	if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrFin, TTLMS: 60_000}); err != nil {
		t.Fatalf("ParkBucket on FinalizePointer: %v", err)
	}
	clF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-fin"})
	if err != nil || len(clF.Items) != 1 || clF.Items[0].ItemIDHash != queue.FinalizeItemKey(runID) {
		t.Fatalf("F must remain immediately claimable after ParkBucket: items=%+v err=%v", clF.Items, err)
	}

	// UnclaimAndPark on FinalizePointer must unclaim F WITHOUT parking ptrFin!
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: ptrFin,
		Items: []queue.AckLeaseReq{{
			ItemIDHash: clF.Items[0].ItemIDHash,
			LeaseToken: clF.Items[0].LeaseToken,
			ClientID:   "w-fin",
		}},
		RequeueAtMS: clk.NowMS(),
		ParkTTLMS:   60_000,
		ClientID:    "w-fin",
	}); err != nil {
		t.Fatalf("UnclaimAndPark on FinalizePointer: %v", err)
	}
	clF2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-fin"})
	if err != nil || len(clF2.Items) != 1 || clF2.Items[0].ItemIDHash != queue.FinalizeItemKey(runID) {
		t.Fatalf("F must remain immediately claimable after UnclaimAndPark: items=%+v err=%v", clF2.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clF2.Items[0].ItemIDHash, LeaseToken: clF2.Items[0].LeaseToken, ClientID: "w-fin"}); err != nil {
		t.Fatalf("Ack F: %v", err)
	}
}

// these cases cover arena close, the adaptive hot-item limit, and cold finalize
// jobs during cancellation.
//   - Arena.Close() resets FinalizeAllocatedBytes and FinalizeAllocatedChunks to 0.
//   - Table.AdaptiveKHot() depends strictly on user-data Arena.AllocatedBytes()
//     and is unaffected by live finalize pool allocations.
//   - CancelItem with zero Pointer & zero GroupID on a cold-spilled F
//     does NOT pollute tombstones.items.
func TestArenaCloseAdaptiveKHotColdCancelF(t *testing.T) {
	ctx := context.Background()

	// Arena.Close() resets finalizeAllocated and finalizeChunks.
	fSize := finalizeArenaAllocBytes()
	a := NewArenaWithFinalizePool(40<<10, fSize*10, false)
	for i := 0; i < 3; i++ {
		idBuf := queue.FinalizeItemIDBuf(makeGroupIDWithTS(1000, uint64(i+1)))
		if _, _, err := a.AllocPackedFinalizeItem(idBuf[:]); err != nil {
			t.Fatalf("AllocPackedFinalizeItem %d: %v", i, err)
		}
	}
	if got := a.FinalizeAllocatedBytes(); got != fSize*3 {
		t.Fatalf("want FinalizeAllocatedBytes=%d, got %d", fSize*3, got)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Arena.Close: %v", err)
	}
	if got := a.FinalizeAllocatedBytes(); got != 0 {
		t.Fatalf("Arena.Close must reset finalizeAllocated to 0, got %d", got)
	}
	if got := a.FinalizeAllocatedChunks(); got != 0 {
		t.Fatalf("Arena.Close must reset finalizeChunks to 0, got %d", got)
	}

	// AdaptiveKHot ignores finalize pool allocations and depends only on user-data AllocatedBytes().
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	logK := NewLocalLog()
	tblK, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  logK,
		Clock:                clk,
		MaxHotDRAMBytes:      fSize * 10,
		FinalizePoolMaxBytes: fSize * 10,
		MinKHot:              1,
		MaxKHot:              64,
	})
	if err != nil {
		t.Fatalf("NewTable tblK: %v", err)
	}
	logK.BindTable(tblK)
	defer func() { _ = tblK.Close() }()
	baseK := tblK.AdaptiveKHot()
	for i := 0; i < 10; i++ {
		idBuf := queue.FinalizeItemIDBuf(makeGroupIDWithTS(1000, uint64(100+i)))
		if _, _, err := tblK.arena.AllocPackedFinalizeItem(idBuf[:]); err != nil {
			t.Fatalf("AllocPackedFinalizeItem %d: %v", i, err)
		}
	}
	afterFinK := tblK.AdaptiveKHot()
	if afterFinK != baseK {
		t.Fatalf("AdaptiveKHot must be unaffected by finalize pool allocations: base=%d after=%d", baseK, afterFinK)
	}

	// CancelItem(zero Pointer, zero GroupID) on cold-spilled F must not pollute tombstones.items.
	tbl, _, clk2, _ := newFinalizeTestTable(t, true, 0)
	sc := makeFullScope(17, 1, 1, 1201)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	runID := makeGroupIDWithTS(clk2.NowMS(), 71)
	fKey := queue.FinalizeItemKey(runID)

	startResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrStep,
		ItemID:          []byte("p23-start"),
		GroupID:         runID,
		AtMS:            clk2.NowMS(),
		Payload:         []byte("s"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	clStart, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, Provisional: true, LeaseTTLMS: 2000, ClientID: "w1"})
	if err != nil || len(clStart.Items) != 1 {
		t.Fatalf("Claim start: items=%d err=%v", len(clStart.Items), err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, LeaseTTLMS: 5000, ClientID: "w1"}); err != nil {
		t.Fatalf("ConfirmLease: %v", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, ClientID: "w1"}); err != nil {
		t.Fatalf("Ack start: %v", err)
	}

	// a spill of the finalize pointer leaves F in the arena.
	if err := tbl.spillPointerUpTo(ptrFin, 0, tbl.Stats().PersistedCommitLSN); err != nil {
		t.Fatalf("spillPointerUpTo ptrFin: %v", err)
	}
	if st := tbl.Stats(); st.ColdItemCount != 0 || st.HotItemCount != 1 {
		t.Fatalf("expected F to stay hot after a spill: %+v", st)
	}

	// CancelItem with zero Pointer & zero GroupID must detect F and skip tombstones.AddItem!
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: fKey}); err != nil {
		t.Fatalf("CancelItem on cold F: %v", err)
	}
	if _, canceled := tbl.tombstones.IsItemCanceled(fKey); canceled {
		t.Fatal("CancelItem(zero Pointer, zero GroupID) on cold F polluted tombstones.items")
	}

	// F must still be claimable & ackable cleanly.
	clF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-fin"})
	if err != nil || len(clF.Items) != 1 || clF.Items[0].ItemIDHash != fKey {
		t.Fatalf("cold F must remain claimable after CancelItem: items=%+v err=%v", clF.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: fKey, LeaseToken: clF.Items[0].LeaseToken, ClientID: "w-fin"}); err != nil {
		t.Fatalf("Ack cold F: %v", err)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants: %v", err)
	}
}

// ============================================================================
// 3. memory benchmark (exact bytes/run & bytes/item at 10K & 100K)
// ============================================================================

func BenchmarkRunTrackerMemory(b *testing.B) {
	cases := []struct {
		name        string
		runs        int
		itemsPerRun int
		numFuncs    int
		numPtrs     int
	}{
		{name: "10K_runs_x2_items", runs: 10_000, itemsPerRun: 2, numFuncs: 64, numPtrs: 256},
		{name: "100K_runs_x3_items", runs: 100_000, itemsPerRun: 3, numFuncs: 256, numPtrs: 1024},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			scopes := make([]queue.ScopePath, tc.numFuncs)
			for i := range scopes {
				scopes[i] = makeFullScope(1, 1, 1, uint64(i+1))
			}
			ptrs := make([]coldqueue.PointerHash, tc.numPtrs)
			for i := range ptrs {
				ptrs[i] = makeRunTestPtr(scopes[i%tc.numFuncs], uint64(i+1)).PointerHash()
			}
			gids := make([][16]byte, tc.runs)
			keys := make([]queue.ItemKey, tc.runs*tc.itemsPerRun)
			for r := 0; r < tc.runs; r++ {
				gids[r] = makeGroupIDWithTS(1_700_000_000_000+int64(r), uint64(r+1))
				for k := 0; k < tc.itemsPerRun; k++ {
					keys[r*tc.itemsPerRun+k] = coldqueue.ItemKeyFromUint64(uint64(r*tc.itemsPerRun + k + 1))
				}
			}

			var liveHeapBytes uint64
			var keep *runTracker
			b.ResetTimer()
			for iter := 0; iter < b.N; iter++ {
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)

				rt := newRunTracker()
				for r := 0; r < tc.runs; r++ {
					sc := scopes[r%tc.numFuncs]
					ph0 := ptrs[r%tc.numPtrs]
					base := r * tc.itemsPerRun
					rt.OnConfirmFinalizeOnEmpty(gids[r], sc, ph0, keys[base])
					for k := 1; k < tc.itemsPerRun; k++ {
						rt.OnEnqueue(singletonLockKey{}, false, false, gids[r], keys[base+k], sc, ptrs[(r+k)%tc.numPtrs])
					}
				}

				runtime.GC()
				runtime.ReadMemStats(&after)
				keep = rt
				if after.HeapAlloc > before.HeapAlloc {
					liveHeapBytes = after.HeapAlloc - before.HeapAlloc
				}
			}
			b.StopTimer()
			runtime.KeepAlive(keep)

			totalItems := tc.runs * tc.itemsPerRun
			b.ReportMetric(float64(liveHeapBytes)/float64(tc.runs), "live_B/run")
			b.ReportMetric(float64(liveHeapBytes)/float64(totalItems), "live_B/item")
			b.ReportMetric(float64(liveHeapBytes)/(1024*1024), "live_MiB")
		})
	}
}

// TestFinalizeB1_AckRaceReenqueuesF2Directly verifies this ack race sequence.
//  1. F_1 is live, and an ordering violation enqueues job J.
//  2. F_1's handler claims F_1, inspects the run, sees NormalJobs == 1, and skips finalizing.
//  3. J is acked first (NormalJobs drops to 0, Finalizing stays true, no new F yet).
//  4. F_1's ack applies at NormalJobs == 0 with the arena closed, so a new
//     allocation would fail.  because F_2 reuses F_1's arena handle directly, AckLease(F_1)
//     cannot fail, keeps the run tracked, increments FinalizeRearmCount, and immediately
//     enqueues F_2 on FinalizePointer.
//  5. claiming and acking F_2 at NormalJobs == 0 untracks the run cleanly.
func TestFinalizeB1_AckRaceReenqueuesF2Directly(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 0)

	sc := makeFullScope(17, 1, 1, 951)
	ptrStep := makeRunTestPtr(sc, 1)
	finPtr := queue.FinalizePointer(sc)
	runID := makeGroupIDWithTS(clk.NowMS(), 101)
	finKey := queue.FinalizeItemKey(runID)

	// start -> ConfirmLease -> Ack -> enqueues F_1.
	startResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrStep,
		ItemID:          []byte("b1-start"),
		GroupID:         runID,
		AtMS:            clk.NowMS(),
		Payload:         []byte("start"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue start: %v", err)
	}
	clStart, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, Provisional: true, LeaseTTLMS: 2000, ClientID: "w1"})
	if err != nil || len(clStart.Items) != 1 {
		t.Fatalf("Claim start: items=%d err=%v", len(clStart.Items), err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, LeaseTTLMS: 10_000, ClientID: "w1"}); err != nil {
		t.Fatalf("ConfirmLease: %v", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, ClientID: "w1"}); err != nil {
		t.Fatalf("Ack start: %v", err)
	}

	// step 1: F_1 is live; ordering violation enqueues J.
	jResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrStep,
		ItemID:  []byte("b1-job-j"),
		GroupID: runID,
		AtMS:    clk.NowMS(),
		Payload: []byte("j"),
	})
	if err != nil {
		t.Fatalf("Enqueue J: %v", err)
	}
	snap := tbl.runs.Snapshot()
	if len(snap) != 1 || !snap[0].Finalizing || !snap[0].SawEnqueueWhileFinalizing {
		t.Fatalf("expected Finalizing=true SawEnqueueWhileFinalizing=true after J enqueue, got %+v", snap)
	}

	// step 2: F_1 is claimed; handler inspects and sees NormalJobs == 1 (skips finalizing).
	clF1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "wf1"})
	if err != nil || len(clF1.Items) != 1 || clF1.Items[0].ItemIDHash != finKey {
		t.Fatalf("Claim F1: items=%+v err=%v", clF1.Items, err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); ins.NormalJobs != 1 || !ins.Finalizing {
		t.Fatalf("F1 handler expected NormalJobs=1 Finalizing=true, got %+v", ins)
	}

	// step 3: J is claimed and acked BEFORE F_1's ack applies.
	clJ, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "wj"})
	if err != nil || len(clJ.Items) != 1 {
		t.Fatalf("Claim J: items=%d err=%v", len(clJ.Items), err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: jResp.ItemIDHash, LeaseToken: clJ.Items[0].LeaseToken, ClientID: "wj"}); err != nil {
		t.Fatalf("Ack J: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 0 {
		t.Fatalf("after J ack expected Tracked=true Finalizing=true NormalJobs=0, got %+v", ins)
	}
	snap = tbl.runs.Snapshot()
	if len(snap) != 1 || !snap[0].SawEnqueueWhileFinalizing {
		t.Fatalf("SawEnqueueWhileFinalizing must survive J ack until F1 acks, got %+v", snap)
	}

	// step 4: Close the arena before AckLease(F_1) to prove F_2 reuses F_1's
	// ArenaHandle directly without allocating (cannot fail!).
	tbl.arena.mu.Lock()
	tbl.arena.closed = true
	tbl.arena.mu.Unlock()

	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: finKey,
		LeaseToken: clF1.Items[0].LeaseToken,
		ClientID:   "wf1",
	}); err != nil {
		tbl.arena.mu.Lock()
		tbl.arena.closed = false
		tbl.arena.mu.Unlock()
		t.Fatalf("B1 AckLease(F1) must succeed via direct handle reuse even with closed arena: %v", err)
	}
	tbl.arena.mu.Lock()
	tbl.arena.closed = false
	tbl.arena.mu.Unlock()

	if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 0 {
		t.Fatalf("B1 fix: expected run STILL tracked & Finalizing=true after F1 ack, got %+v", ins)
	}
	if got := tbl.FinalizeRearmCount(); got != 1 {
		t.Fatalf("expected FinalizeRearmCount=1 after B1 re-enqueue, got %d", got)
	}
	if got := tbl.ReservedFinalizeBytes(); got != 0 {
		t.Fatalf("expected ReservedFinalizeBytes=0 while F2 is live, got %d", got)
	}
	snap = tbl.runs.Snapshot()
	if len(snap) != 1 || snap[0].SawEnqueueWhileFinalizing {
		t.Fatalf("SawEnqueueWhileFinalizing must be cleared when F2 is enqueued, got %+v", snap)
	}
	if err := tbl.runs.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after B1 F2 enqueue: %v", err)
	}

	// step 5: F_2 is immediately claimable on FinalizePointer, observes 0 jobs,
	// and acking F_2 cleanly untracks the run!
	clF2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "wf2"})
	if err != nil || len(clF2.Items) != 1 || clF2.Items[0].ItemIDHash != finKey {
		t.Fatalf("Claim F2: items=%+v err=%v", clF2.Items, err)
	}
	if gotID := string(clF2.Items[0].ItemID); gotID != string(queue.FinalizeItemID(runID)) {
		t.Fatalf("F2 reused handle ItemID mismatch: got %q want %q", gotID, string(queue.FinalizeItemID(runID)))
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: finKey,
		LeaseToken: clF2.Items[0].LeaseToken,
		ClientID:   "wf2",
	}); err != nil {
		t.Fatalf("Ack F2: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); ins.Tracked {
		t.Fatalf("expected run untracked after F2 ack, got %+v", ins)
	}
	if got := tbl.FinalizeRearmCount(); got != 1 {
		t.Fatalf("expected FinalizeRearmCount unchanged at 1 after F2 ack, got %d", got)
	}
	if err := tbl.runs.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after F2 ack: %v", err)
	}
}

// TestFinalizeB1_SawEnqueueOnlyOnRealAddAndTrackerChecks verifies Point 2 & Point 3:
//   - only a genuine new insert into itemToIdx sets SawEnqueueWhileFinalizing
//     (never duplicate enqueue, OnItemMoved, Requeue, or Unclaim).
//   - SawEnqueueWhileFinalizing round-trips through 0x13 checkpoints (bit 3).
//   - Equal / RunTrackerSnapshotsEqual compares SawEnqueueWhileFinalizing.
//   - VerifyInvariants and Restore reject SawEnqueueWhileFinalizing && !Finalizing.
func TestFinalizeB1_SawEnqueueOnlyOnRealAddAndTrackerChecks(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 0)

	sc := makeFullScope(18, 1, 1, 961)
	ptrA := makeRunTestPtr(sc, 1)
	ptrB := makeRunTestPtr(sc, 2)
	finPtr := queue.FinalizePointer(sc)
	runID := makeGroupIDWithTS(clk.NowMS(), 102)
	finKey := queue.FinalizeItemKey(runID)

	// start -> Confirm -> Ack -> F_1 live.
	startResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrA,
		ItemID:          []byte("p2-start"),
		GroupID:         runID,
		AtMS:            clk.NowMS(),
		Payload:         []byte("start"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue start: %v", err)
	}
	clStart, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrA, MaxItems: 1, Provisional: true, LeaseTTLMS: 2000, ClientID: "w1"})
	if err != nil || len(clStart.Items) != 1 {
		t.Fatalf("Claim start: %v", err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: startResp.ItemIDHash, LeaseToken: clStart.Items[0].LeaseToken, LeaseTTLMS: 10_000, ClientID: "w1"}); err != nil {
		t.Fatalf("ConfirmLease: %v", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash:       startResp.ItemIDHash,
		LeaseToken:       clStart.Items[0].LeaseToken,
		ClientID:         "w1",
		IdempotencyTTLMS: 60_000,
	}); err != nil {
		t.Fatalf("Ack start: %v", err)
	}

	// duplicate enqueue of already-acked start (rejected by seenRing) must NOT set bit.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA,
		ItemID:  []byte("p2-start"),
		GroupID: runID,
		AtMS:    clk.NowMS(),
		Payload: []byte("dup"),
	}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("expected ErrIdempotentDuplicate, got %v", err)
	}
	if snap := tbl.runs.Snapshot(); len(snap) != 1 || snap[0].SawEnqueueWhileFinalizing {
		t.Fatalf("duplicate enqueue must not set SawEnqueueWhileFinalizing, got %+v", snap)
	}

	// direct tracker test: duplicate addItemLocked on same run, OnItemMoved,
	// Requeue / Unclaim (no OnEnqueue), and 0x13 checkpoint round-trip.
	rt := newRunTracker()
	i1 := queue.HashItemID([]byte("p2-i1"))
	i2 := queue.HashItemID([]byte("p2-i2"))
	rt.OnConfirmFinalizeOnEmpty(runID, sc, ptrA.PointerHash(), i1)
	if specs := rt.OnItemRemoved(i1); len(specs) != 1 {
		t.Fatalf("expected F spec, got %+v", specs)
	}
	// real add of i2 while Finalizing -> sets bit.
	rt.OnEnqueue(singletonLockKey{}, false, false, runID, i2, sc, ptrA.PointerHash())
	snap1 := rt.Snapshot()
	if len(snap1) != 1 || !snap1[0].SawEnqueueWhileFinalizing {
		t.Fatalf("expected SawEnqueueWhileFinalizing=true after real add, got %+v", snap1)
	}

	// Clear the bit artificially to test that duplicate OnEnqueue of i2 (same
	// itemHash already in itemToIdx on runID) and OnItemMoved do NOT set it!
	rt.mu.Lock()
	rt.runAt(rt.runIdx[runID]).SawEnqueueWhileFinalizing = false
	rt.mu.Unlock()

	rt.OnEnqueue(singletonLockKey{}, false, false, runID, i2, sc, ptrB.PointerHash())
	rt.OnItemMoved(i2, ptrA.PointerHash())
	snapNoBit := rt.Snapshot()
	if len(snapNoBit) != 1 || snapNoBit[0].SawEnqueueWhileFinalizing {
		t.Fatalf("duplicate OnEnqueue / OnItemMoved must NOT set SawEnqueueWhileFinalizing, got %+v", snapNoBit)
	}

	// Equal / RunTrackerSnapshotsEqual must distinguish SawEnqueueWhileFinalizing.
	if RunTrackerSnapshotsEqual(snap1, snapNoBit) {
		t.Fatal("RunTrackerSnapshotsEqual must return false when SawEnqueueWhileFinalizing differs")
	}

	// 0x13 checkpoint encode/decode + Restore round-trip preserves SawEnqueueWhileFinalizing (bit 3).
	ck := &ckptSnapshot{
		TrackedRuns: snap1,
	}
	raw := encodeCheckpointPayload(ck)
	dec, err := decodeCheckpointPayload(raw)
	if err != nil {
		t.Fatalf("decodeCheckpointPayload: %v", err)
	}
	if !RunTrackerSnapshotsEqual(snap1, dec.TrackedRuns) {
		t.Fatalf("0x13 checkpoint round-trip mismatch: got %+v want %+v", dec.TrackedRuns, snap1)
	}
	rtRestored := newRunTracker()
	if err := rtRestored.Restore(dec.TrackedRuns); err != nil {
		t.Fatalf("Restore valid SawEnqueueWhileFinalizing snapshot: %v", err)
	}
	if err := rtRestored.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants on restored snapshot: %v", err)
	}
	if !RunTrackerSnapshotsEqual(rtRestored.Snapshot(), snap1) {
		t.Fatalf("restored snapshot mismatch: got %+v want %+v", rtRestored.Snapshot(), snap1)
	}

	// Restore & VerifyInvariants MUST reject SawEnqueueWhileFinalizing && !Finalizing.
	badSnap := []RunTrackerSnapshotEntry{{
		GroupID:                   runID,
		Scope:                     sc,
		FinalizeOnEmpty:           true,
		Finalizing:                false,
		SawEnqueueWhileFinalizing: true,
		Items:                     []RunTrackerSnapshotItem{{ItemIDHash: i2, PointerHash: ptrA.PointerHash()}},
	}}
	rtBad := newRunTracker()
	if err := rtBad.Restore(badSnap); !errors.Is(err, errBadCheckpoint) {
		t.Fatalf("Restore must reject SawEnqueueWhileFinalizing && !Finalizing with errBadCheckpoint, got %v", err)
	}
	rt2 := newRunTracker()
	rt2.OnConfirmFinalizeOnEmpty(runID, sc, ptrA.PointerHash(), i1)
	rt2.mu.Lock()
	rt2.runAt(rt2.runIdx[runID]).SawEnqueueWhileFinalizing = true
	rt2.mu.Unlock()
	if err := rt2.VerifyInvariants(); err == nil {
		t.Fatal("VerifyInvariants must fail when SawEnqueueWhileFinalizing=true while Finalizing=false")
	}

	// a requeue or unclaim of F itself must not set SawEnqueueWhileFinalizing.
	clF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "wf"})
	if err != nil || len(clF.Items) != 1 || clF.Items[0].ItemIDHash != finKey {
		t.Fatalf("Claim F: items=%+v err=%v", clF.Items, err)
	}
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: finKey,
		LeaseToken: clF.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
		ClientID:   "wf",
	}); err != nil {
		t.Fatalf("Requeue F: %v", err)
	}
	if snap := tbl.runs.Snapshot(); len(snap) != 1 || snap[0].SawEnqueueWhileFinalizing {
		t.Fatalf("Requeue of F must not set SawEnqueueWhileFinalizing, got %+v", snap)
	}
	clF2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "wf"})
	if err != nil || len(clF2.Items) != 1 {
		t.Fatalf("Claim F after Requeue: items=%+v err=%v", clF2.Items, err)
	}
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: finPtr,
		Items:   []queue.AckLeaseReq{{ItemIDHash: finKey, LeaseToken: clF2.Items[0].LeaseToken, ClientID: "wf"}},
	}); err != nil {
		t.Fatalf("UnclaimAndPark F: %v", err)
	}
	if snap := tbl.runs.Snapshot(); len(snap) != 1 || snap[0].SawEnqueueWhileFinalizing {
		t.Fatalf("Unclaim of F must not set SawEnqueueWhileFinalizing, got %+v", snap)
	}
	// final ack untracks cleanly with 0 rearms!
	clF3, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "wf"})
	if err != nil || len(clF3.Items) != 1 {
		t.Fatalf("Claim F after Unclaim: %v", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: finKey, LeaseToken: clF3.Items[0].LeaseToken, ClientID: "wf"}); err != nil {
		t.Fatalf("Ack F: %v", err)
	}
	if tbl.FinalizeRearmCount() != 0 {
		t.Fatalf("expected 0 rearms with no real enqueue while finalizing, got %d", tbl.FinalizeRearmCount())
	}
	if ins := tbl.InspectRun(sc.L4, runID); ins.Tracked {
		t.Fatalf("expected run untracked cleanly, got %+v", ins)
	}
}
