package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ============================================================================
// 3. GetItem across HeadWindow, l0Wheel, InProg, and Cold
// ============================================================================

func TestGetItem_AllTiers(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
	})
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(1, 2, 3, 4, 1, 7)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Missing item -> ErrNotFound.
	if _, err := tbl.GetItem(ctx, queue.HashItemID([]byte("missing"))); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("GetItem(missing) err = %v, want ErrNotFound", err)
	}

	// Enqueue 4 immediate items so items 3 & 4 spill to Cold (K_hot=2).
	var hashes [4]queue.ItemKey
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("imm-%d", i)
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:        ptr,
			ItemID:         []byte(id),
			GroupID:        gid,
			AtMS:           now + int64(i*10),
			Flags:          uint16(10 + i),
			ConstraintKeys: []byte(fmt.Sprintf("ck-%d", i)),
			Payload:        []byte(fmt.Sprintf("payload-%d", i)),
		})
		if err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
		hashes[i] = r.ItemIDHash
	}
	// Enqueue 1 L0 item (at now + 20s).
	l0Resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("l0-item"),
		GroupID: gid,
		AtMS:    now + 20_000,
		Flags:   77,
		Payload: []byte("l0-payload"),
	})
	if err != nil {
		t.Fatalf("Enqueue l0-item: %v", err)
	}

	// Spill tail to cold via SpillAndCheckpoint.
	tbl.SetPersistedCommitLSN(log.LastLSN())
	if _, _, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}

	// Claim imm-0 so it moves to InProg.
	clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LeaseTTLMS:  15_000,
		ClientID:    "worker-1",
		Provisional: true,
	})
	if err != nil || len(clm.Items) != 1 || clm.Items[0].ItemIDHash != hashes[0] {
		t.Fatalf("ClaimBatch: items=%+v err=%v", clm.Items, err)
	}

	// Check InProg item.
	gotInProg, err := tbl.GetItem(ctx, hashes[0])
	if err != nil {
		t.Fatalf("GetItem(InProg): %v", err)
	}
	if gotInProg.Location != queue.ItemLocInProg || !gotInProg.InProgress || !gotInProg.Provisional ||
		gotInProg.LeaseToken != clm.Items[0].LeaseToken || gotInProg.ClientID != "worker-1" ||
		!bytes.Equal(gotInProg.Payload, []byte("payload-0")) {
		t.Fatalf("GetItem(InProg) unexpected: %+v", gotInProg)
	}

	// Check Hot item (imm-1).
	gotHot, err := tbl.GetItem(ctx, hashes[1])
	if err != nil {
		t.Fatalf("GetItem(Hot): %v", err)
	}
	if gotHot.Location != queue.ItemLocHot || gotHot.InProgress || gotHot.Flags != 11 ||
		!bytes.Equal(gotHot.ItemID, []byte("imm-1")) ||
		!bytes.Equal(gotHot.ConstraintKeys, []byte("ck-1")) ||
		!bytes.Equal(gotHot.Payload, []byte("payload-1")) {
		t.Fatalf("GetItem(Hot) unexpected: %+v", gotHot)
	}

	// Check L0 item.
	gotL0, err := tbl.GetItem(ctx, l0Resp.ItemIDHash)
	if err != nil {
		t.Fatalf("GetItem(L0): %v", err)
	}
	if gotL0.Location != queue.ItemLocL0 || gotL0.AtMS != now+20_000 || gotL0.Flags != 77 ||
		!bytes.Equal(gotL0.Payload, []byte("l0-payload")) {
		t.Fatalf("GetItem(L0) unexpected: %+v", gotL0)
	}

	// Check Cold item (imm-3, spilled past K_hot=2).
	gotCold, err := tbl.GetItem(ctx, hashes[3])
	if err != nil {
		t.Fatalf("GetItem(Cold): %v", err)
	}
	if gotCold.Location != queue.ItemLocCold || gotCold.Flags != 13 ||
		!bytes.Equal(gotCold.ItemID, []byte("imm-3")) ||
		!bytes.Equal(gotCold.ConstraintKeys, []byte("ck-3")) ||
		!bytes.Equal(gotCold.Payload, []byte("payload-3")) {
		t.Fatalf("GetItem(Cold) unexpected: %+v", gotCold)
	}

	// Cancel cold item -> GetItem must return ErrNotFound!
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: hashes[3], GroupID: gid}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	if _, err := tbl.GetItem(ctx, hashes[3]); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("GetItem(canceled cold) err = %v, want ErrNotFound", err)
	}
}

// ============================================================================
// 4. Non-Destructive PeekPointer, ScopeStats, and ReadyPointers
// ============================================================================

func TestPeekPointer_ScopeStats_ReadyPointers(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
	})
	defer func() { _ = tbl.Close() }()

	now := clk.NowMS()
	ptr1 := makeScopedPtr(1, 2, 3, 4, 1, 10)
	ptr2 := makeScopedPtr(1, 2, 3, 5, 1, 20)
	gid := makeGroupIDWithTS(now, 1)

	// Enqueue 4 immediate items on ptr1 (at now+0, now+100, now+200, now+300) + 1 L0 item (now+20s).
	for i := 0; i < 4; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr1,
			ItemID:  []byte(fmt.Sprintf("p1-imm-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*100),
			Payload: []byte(fmt.Sprintf("pl-%d", i)),
		}); err != nil {
			t.Fatalf("Enqueue p1-imm-%d: %v", i, err)
		}
	}
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr1,
		ItemID:  []byte("p1-l0"),
		GroupID: gid,
		AtMS:    now + 20_000,
		Payload: []byte("pl-l0"),
	}); err != nil {
		t.Fatalf("Enqueue p1-l0: %v", err)
	}

	// Spill tail of ptr1 to Cold so ptr1 spans Hot + L0 + Cold!
	tbl.SetPersistedCommitLSN(log.LastLSN())
	if _, _, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}

	// Verify PeekPointer merges Hot + Cold + L0 in exact ascending (AtMS, ItemIDHash) order, non-destructively!
	statsBefore := tbl.Stats()
	allPeek, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{
		Pointer:  ptr1,
		MaxItems: 10,
	})
	if err != nil {
		t.Fatalf("PeekPointer(all): %v", err)
	}
	if len(allPeek) != 5 {
		t.Fatalf("PeekPointer(all) len = %d, want 5", len(allPeek))
	}
	wantAt := []int64{now, now + 100, now + 200, now + 300, now + 20_000}
	for i, w := range wantAt {
		if allPeek[i].AtMS != w {
			t.Fatalf("PeekPointer[%d].AtMS = %d, want %d", i, allPeek[i].AtMS, w)
		}
	}
	// Non-destructive check.
	statsAfter := tbl.Stats()
	if statsBefore.BacklogSize != statsAfter.BacklogSize ||
		statsBefore.HotItemCount != statsAfter.HotItemCount ||
		statsBefore.L0ItemCount != statsAfter.L0ItemCount ||
		statsBefore.ColdItemCount != statsAfter.ColdItemCount {
		t.Fatalf("PeekPointer mutated stats: before=%+v after=%+v", statsBefore, statsAfter)
	}

	// Test [FromMS, UntilMS] filtering + MaxItems cap.
	rangePeek, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{
		Pointer:  ptr1,
		FromMS:   now + 100,
		UntilMS:  now + 300,
		MaxItems: 2,
	})
	if err != nil {
		t.Fatalf("PeekPointer(range): %v", err)
	}
	if len(rangePeek) != 2 || rangePeek[0].AtMS != now+100 || rangePeek[1].AtMS != now+200 {
		t.Fatalf("PeekPointer(range) = %+v, want [now+100, now+200]", rangePeek)
	}

	// Claim 1 item on ptr1 -> InProg, and enqueue 2 items on ptr2 then park ptr2!
	clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr1, MaxItems: 1})
	if err != nil || len(clm.Items) != 1 {
		t.Fatalf("ClaimBatch ptr1: len=%d err=%v", len(clm.Items), err)
	}
	for i := 0; i < 2; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte(fmt.Sprintf("p2-%d", i)),
			GroupID: gid,
			AtMS:    now,
		}); err != nil {
			t.Fatalf("Enqueue p2-%d: %v", i, err)
		}
	}
	if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr2, TTLMS: 3000}); err != nil {
		t.Fatalf("ParkBucket ptr2: %v", err)
	}

	// ScopeStats at L4 (ptr1 only): 1 inProg, 1 L0 future, 2 cold, 1 future-hot (now+100 > now), 0 parked, 1 pointer.
	stL4 := tbl.ScopeStats(ptr1.Scope, queue.ScopeLevelL4)
	if stL4.PointerCount != 1 || stL4.InProgCount != 1 || stL4.ParkedCount != 0 ||
		stL4.ReadyCount+stL4.FutureCount+stL4.ColdCount != 4 {
		t.Fatalf("ScopeStats(L4 ptr1) = %+v", stL4)
	}

	// ScopeStats at L3 (covers BOTH ptr1 and ptr2): 2 pointers, 1 parked pointer, 1 inProg, 2 ready (ptr2) + 4 remaining on ptr1.
	stL3 := tbl.ScopeStats(ptr1.Scope, queue.ScopeLevelL3)
	if stL3.PointerCount != 2 || stL3.ParkedCount != 1 || stL3.InProgCount != 1 ||
		stL3.ReadyCount+stL3.FutureCount+stL3.ColdCount != 6 {
		t.Fatalf("ScopeStats(L3) = %+v", stL3)
	}

	// ReadyPointers MUST include ptr1 (unparked) and EXCLUDE ptr2 (parked)!
	ready := tbl.ReadyPointers()
	if len(ready) != 1 || ready[0].Pointer != ptr1 || ready[0].Count != 4 || ready[0].Priority != queue.DefaultScopePriority {
		t.Fatalf("ReadyPointers = %+v, want only ptr1 with count=4 prio=100", ready)
	}
}

type countingInspectionColdStore struct {
	*fakeColdQueueStore
	readItemCalls atomic.Int64
	peekFIFOCalls atomic.Int64
}

func (c *countingInspectionColdStore) ReadItemAt(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, itemIDHash queue.ItemKey, enqueueLSN uint64, mutLSN uint64, atMS int64, hint coldqueue.ColdLocHint) (coldqueue.ColdItem, bool, error) {
	c.readItemCalls.Add(1)
	return c.fakeColdQueueStore.ReadItemAt(ctx, vshard, ptr, itemIDHash, enqueueLSN, mutLSN, atMS, hint)
}

func (c *countingInspectionColdStore) PeekFIFO(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID,
	fromMS, untilMS int64, maxItems int, isCanceled func(item coldqueue.ColdItem) bool) ([]coldqueue.ColdItem, error) {
	c.peekFIFOCalls.Add(1)
	return c.fakeColdQueueStore.PeekFIFO(ctx, vshard, ptr, lane, fromMS, untilMS, maxItems, isCanceled)
}

func TestColdInspection_MockInterfaceAndConcurrency(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	log := NewLocalLog()
	coldMock := &countingInspectionColdStore{fakeColdQueueStore: newFakeColdQueueStore()}

	tbl, err := NewTable(TableOptions{
		VShard:  1,
		Log:     log,
		Clock:   clk,
		Cold:    coldMock,
		MaxKHot: 2,
		MinKHot: 2,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	defer func() {
		_ = tbl.Close()
		_ = coldMock.Close()
	}()

	now := clk.NowMS()
	ptr := makeScopedPtr(7, 8, 9, 10, 1, 42)
	gid := makeGroupIDWithTS(now, 1)

	var hashes [5]queue.ItemKey
	for i := 0; i < 5; i++ {
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("ci-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*10),
			Payload: []byte(fmt.Sprintf("val-%d", i)),
		})
		if err != nil {
			t.Fatalf("Enqueue ci-%d: %v", i, err)
		}
		hashes[i] = r.ItemIDHash
	}
	tbl.SetPersistedCommitLSN(log.LastLSN())
	if _, _, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}

	// Verify GetItem invokes coldInspectionStore.ReadItemAt on a cold item.
	got, err := tbl.GetItem(ctx, hashes[4])
	if err != nil || got.Location != queue.ItemLocCold || !bytes.Equal(got.Payload, []byte("val-4")) {
		t.Fatalf("GetItem(cold): got=%+v err=%v", got, err)
	}
	if coldMock.readItemCalls.Load() != 1 {
		t.Fatalf("readItemCalls = %d, want 1", coldMock.readItemCalls.Load())
	}

	// Verify PeekPointer invokes PeekFIFO on both LanePriority and LaneNormal.
	peeked, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptr, MaxItems: 10})
	if err != nil || len(peeked) != 5 {
		t.Fatalf("PeekPointer: len=%d err=%v", len(peeked), err)
	}
	if coldMock.peekFIFOCalls.Load() != 2 {
		t.Fatalf("peekFIFOCalls = %d, want 2 (LanePriority + LaneNormal)", coldMock.peekFIFOCalls.Load())
	}

	// Concurrent reads + scope controls + mutations under -race -tags lockrank!
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			_, _ = tbl.GetItem(ctx, hashes[i%5])
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			_, _ = tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptr, MaxItems: 5})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			_ = tbl.ScopeStats(ptr.Scope, queue.ScopeLevelL1)
			_ = tbl.ReadyPointers()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_ = tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
				Level:    queue.ScopeLevelL4,
				ScopeID:  ptr.Scope.L4,
				Priority: uint16(100 + i),
				Version:  uint64(i + 1),
				Explicit: true,
			})
			_ = tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
				ItemIDHash: hashes[0],
				HasAtMS:    true,
				NewAtMS:    now + int64(i),
			})
		}
	}()
	wg.Wait()
}

// TestPointerReadiness_ColdWheelOnlyClearsIsReady verifies that
// when a pointer drains its hot items leaving only Cold Wheel items,
// ps.isReady and ReadyPointerCount drop to false/0 while ListPointers reports
// ColdWheelCount and the exact Cold Wheel MinAtMS.
func TestPointerReadiness_ColdWheelOnlyClearsIsReady(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	fs := sim.NewSimFS(sim.NewRand(77))
	fs.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk, Cold: cold})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptr := makePtr(11, 22, 33)
	nowMS := clk.NowMS()
	farAt := nowMS + L0MaxHorizonMS + 3_600_000 // +1h beyond L0 max horizon -> Cold Wheel

	// 1. Enqueue 1 due item + 1 far-future item.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("due-item"),
		GroupID: makeGroupIDWithTS(nowMS, 1),
		AtMS:    nowMS,
		Payload: []byte("due"),
	}); err != nil {
		t.Fatalf("Enqueue due: %v", err)
	}
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("wheel-item"),
		GroupID: makeGroupIDWithTS(nowMS, 2),
		AtMS:    farAt,
		Payload: []byte("wheel"),
	}); err != nil {
		t.Fatalf("Enqueue wheel: %v", err)
	}

	// Spill far-future item to Cold Timing Wheel via SpillAndCheckpoint.
	applied := tbl.Stats().AppliedLSN
	tbl.SetPersistedCommitLSN(applied)
	if _, ok, err := tbl.SpillAndCheckpoint(ctx, applied); err != nil || !ok {
		t.Fatalf("SpillAndCheckpoint: ok=%v err=%v", ok, err)
	}
	if st := tbl.Stats(); st.ReadyPointerCount != 1 || st.ColdItemCount != 1 {
		t.Fatalf("expected ReadyPointerCount=1 ColdItemCount=1, got %+v", st)
	}

	// 2. Claim & ack the due item so ONLY the Cold Wheel item remains.
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w1"})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: err=%v len=%d", err, len(cl.Items))
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: cl.Items[0].ItemIDHash,
		LeaseToken: cl.Items[0].LeaseToken,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}

	// ReadyPointerCount MUST be 0 (not leaked!) and ReadyPointers() empty.
	if st := tbl.Stats(); st.ReadyPointerCount != 0 {
		t.Fatalf("ReadyPointerCount leaked on ColdWheel-only pointer: got %d, want 0", st.ReadyPointerCount)
	}
	if rp := tbl.ReadyPointers(); len(rp) != 0 {
		t.Fatalf("ReadyPointers() returned %d entries on ColdWheel-only pointer, want 0", len(rp))
	}

	// ListPointers MUST still list the pointer with ColdWheelCount=1 and MinAtMS=farAt!
	listed := tbl.ListPointers(queue.ScopePath{}, 0)
	if len(listed) != 1 {
		t.Fatalf("ListPointers returned %d pointers, want 1", len(listed))
	}
	if listed[0].ColdCount != 1 || listed[0].ColdWheelCount != 1 || listed[0].MinAtMS != farAt {
		t.Fatalf("ListPointers ColdWheel summary mismatch: %+v (want ColdCount=1 ColdWheelCount=1 MinAtMS=%d)", listed[0], farAt)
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
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptrHot, ItemID: []byte("hot"), GroupID: gid, AtMS: now}); err != nil {
		t.Fatalf("enqueue hot: %v", err)
	}
	// L0-only future pointer (beyond L0ImmediateHorizonMS).
	futureAt := now + L0ImmediateHorizonMS + 60_000
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptrL0Only, ItemID: []byte("l0"), GroupID: gid, AtMS: futureAt}); err != nil {
		t.Fatalf("enqueue l0: %v", err)
	}
	// Parked pointer.
	enqPark, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptrParked, ItemID: []byte("park"), GroupID: gid, AtMS: now})
	if err != nil {
		t.Fatalf("enqueue park: %v", err)
	}
	clmPark, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrParked, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(clmPark.Items) != 1 {
		t.Fatalf("claim park: len=%d err=%v", len(clmPark.Items), err)
	}
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer:      ptrParked,
		Items:        []queue.AckLeaseReq{{ItemIDHash: enqPark.ItemIDHash, LeaseToken: clmPark.Items[0].LeaseToken}},
		ParkWakeAtMS: now + 3_000,
	}); err != nil {
		t.Fatalf("UnclaimAndPark: %v", err)
	}
	// Paused pointer.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptrPaused, ItemID: []byte("paused"), GroupID: gid, AtMS: now}); err != nil {
		t.Fatalf("enqueue paused: %v", err)
	}
	if err := tbl.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: ptrPaused.Scope.L4}); err != nil {
		t.Fatalf("PauseScope: %v", err)
	}
	// Sequential-busy pointer.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptrSeqBusy, ItemID: []byte("seq"), GroupID: gid, AtMS: now}); err != nil {
		t.Fatalf("enqueue seq: %v", err)
	}
	if clmSeq, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrSeqBusy, MaxItems: 1, LeaseTTLMS: 10_000, Sequential: true}); err != nil || len(clmSeq.Items) != 1 {
		t.Fatalf("claim seq: len=%d err=%v", len(clmSeq.Items), err)
	}
	// Provisionally leased pointer.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptrProv, ItemID: []byte("prov"), GroupID: gid, AtMS: now}); err != nil {
		t.Fatalf("enqueue prov: %v", err)
	}
	if clmProv, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrProv, MaxItems: 1, LeaseTTLMS: 7_000, Provisional: true}); err != nil || len(clmProv.Items) != 1 {
		t.Fatalf("claim prov: len=%d err=%v", len(clmProv.Items), err)
	}

	// level == 0 returns ALL 6 active pointers!
	all := tbl.ListPointers(queue.ScopePath{}, 0)
	if len(all) != 6 {
		t.Fatalf("ListPointers(level=0) len = %d, want 6", len(all))
	}
	byPtr := make(map[queue.PointerKey]queue.PointerSummary, len(all))
	for _, s := range all {
		byPtr[s.Pointer] = s
	}

	if s := byPtr[ptrHot]; s.HotCount != 1 || s.Paused || s.Parked || s.Sequential {
		t.Fatalf("ptrHot summary unexpected: %+v", s)
	}
	if s := byPtr[ptrL0Only]; s.L0Count != 1 || s.HotCount != 0 || s.MinAtMS != futureAt {
		t.Fatalf("ptrL0Only summary unexpected: %+v", s)
	}
	if s := byPtr[ptrParked]; !s.Parked || s.ParkWakeAtMS != now+3_000 || s.HotCount+s.ColdCount != 1 {
		t.Fatalf("ptrParked summary unexpected: %+v", s)
	}
	if s := byPtr[ptrPaused]; !s.Paused || s.HotCount != 1 {
		t.Fatalf("ptrPaused summary unexpected: %+v", s)
	}
	if s := byPtr[ptrSeqBusy]; !s.Sequential || s.InProgCount != 1 {
		t.Fatalf("ptrSeqBusy summary unexpected: %+v", s)
	}
	if s := byPtr[ptrProv]; s.ProvisionalCount != 1 || !s.AwaitingConfirm || s.ProvisionalLeaseUntilMS != now+7_000 {
		t.Fatalf("ptrProv summary unexpected: %+v", s)
	}

	// Scope level filtering: L1=1 -> 4 pointers; L2=10 -> 3 pointers; L3=100 -> 2 pointers; L4=ptrHot.L4 -> 1 pointer.
	if got := tbl.ListPointers(ptrHot.Scope, queue.ScopeLevelL1); len(got) != 4 {
		t.Fatalf("ListPointers(L1=1) len = %d, want 4", len(got))
	}
	if got := tbl.ListPointers(ptrHot.Scope, queue.ScopeLevelL2); len(got) != 3 {
		t.Fatalf("ListPointers(L2=10) len = %d, want 3", len(got))
	}
	if got := tbl.ListPointers(ptrHot.Scope, queue.ScopeLevelL3); len(got) != 2 {
		t.Fatalf("ListPointers(L3=100) len = %d, want 2", len(got))
	}
	if got := tbl.ListPointers(ptrHot.Scope, queue.ScopeLevelL4); len(got) != 1 || got[0].Pointer != ptrHot {
		t.Fatalf("ListPointers(L4=ptrHot) unexpected: %+v", got)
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
	ids := make([]queue.ItemKey, 6)
	for i := 0; i < 6; i++ {
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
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
	if err != nil || insp2.Item.Location != queue.ItemLocCold {
		t.Fatalf("item 2 expected ItemLocCold: loc=%d err=%v", insp2.Item.Location, err)
	}
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{ItemIDHash: ids[2], Delete: true}); err != nil {
		t.Fatalf("MutateItemByID delete item 2: %v", err)
	}

	// Inspect item 3 (still in Cold FIFO): MUST skip deleted item 2 via coldDirty -> Position == 2 (behind only items 0 and 1)!
	insp3, err := tbl.InspectItem(ctx, ids[3])
	if err != nil {
		t.Fatalf("InspectItem(3): %v", err)
	}
	if insp3.Item.Location != queue.ItemLocCold || insp3.Position != 2 {
		t.Fatalf("InspectItem(3) after deleting cold item 2: loc=%d pos=%d, want Cold/2", insp3.Item.Location, insp3.Position)
	}

	// Enqueue a far-future Cold Wheel item and an L0 item before it; verify L0 position excludes Cold Wheel item!
	farWheelAt := base + L0MaxHorizonMS + 60_000
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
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
	if _, err := sh.MaintainCold(ctx, clk.NowMS(), 0); err != nil {
		t.Fatalf("MaintainCold trim deleted cold item 2: %v", err)
	}
	l0At := base + L0ImmediateHorizonMS + 10_000
	l0Resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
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
	if inspL0.Item.Location != queue.ItemLocL0 || inspL0.Position != 5 {
		t.Fatalf("InspectItem(l0) with cold wheel item: loc=%d pos=%d, want L0/5", inspL0.Item.Location, inspL0.Position)
	}

	// Enqueue a Hot item with AtMS > coldFloorMS while coldCount > 0 -> PositionExact MUST be false!
	lateHot, err := tbl.Enqueue(ctx, queue.EnqueueReq{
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
	if inspLateHot.Item.Location == queue.ItemLocHot && inspLateHot.PositionExact {
		t.Fatalf("ItemLocHot with AtMS > coldFloorMS must have PositionExact=false")
	}
}
