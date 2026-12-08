package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func testReadyHubPtr(scopeByte byte, bucketID uint64) queue.PointerKey {
	var l1, l2, l4 [16]byte
	l1[0] = 1
	l2[0] = 2
	l4[0] = scopeByte
	return queue.PointerKey{
		Scope:    queue.ScopePath{L1: l1, L2: l2, L4: l4},
		BucketID: bucketID,
	}
}

func TestReadyHub_EventsSyncAndDeferredRelease(t *testing.T) {
	baseTime := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHub(clk, 0, 0)
	defer hub.Close()

	nowMS := clk.NowMS()
	p1 := testReadyHubPtr(1, 1)
	p2 := testReadyHubPtr(2, 1)
	p3 := testReadyHubPtr(3, 1)

	// 1. OnReadyEvent (Ready, Empty, Parked) + priority resolution.
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:     queue.ReadyEventReady,
		Pointer:  p1,
		MinAtMS:  nowMS,
		Count:    2,
		Priority: 250,
	})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}
	if !hub.HasDueWork(nowMS, 0) {
		t.Fatal("expected HasDueWork=true after ReadyEventReady")
	}
	gotPtr, gotPrio, _, snapVer, ok := hub.SelectNext(nowMS, 0)
	if !ok || gotPtr != p1 || gotPrio != 250 {
		t.Fatalf("SelectNext = (%v, %d, ok=%v), want (%v, 250, true)", gotPtr, gotPrio, ok, p1)
	}
	if hub.SelectSeq() != 1 {
		t.Fatalf("SelectSeq = %d, want 1", hub.SelectSeq())
	}

	// Empty removes pointer cleanly.
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: p1})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after empty: %v", err)
	}
	if hub.HasDueWork(nowMS, 0) {
		t.Fatal("expected HasDueWork=false after ReadyEventEmpty")
	}
	if hub.EvictIfVersion(p1, snapVer) {
		t.Fatal("EvictIfVersion on already-empty pointer should return false")
	}

	// 2. SyncReady replaces ready set including AwaitingConfirm deferral.
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: p3, MinAtMS: nowMS, Count: 1})
	hub.SyncReady([]queue.ReadyEvent{
		{
			Kind:                    queue.ReadyEventReady,
			Pointer:                 p1,
			MinAtMS:                 nowMS,
			Count:                   1,
			AwaitingConfirm:         true,
			ProvisionalLeaseUntilMS: nowMS + 500,
		},
		{
			Kind:     queue.ReadyEventReady,
			Pointer:  p2,
			MinAtMS:  nowMS + 1000,
			Count:    1,
			Priority: 150,
		},
	})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after SyncReady: %v", err)
	}
	if !hub.IsAwaitingConfirm(p1) {
		t.Fatal("expected p1 to be awaitingConfirm after SyncReady")
	}
	// p3 must have been cleared by SyncReady; p1 is deferred; p2 is 1000ms in future.
	_, _, nextWakeMS, _, ok := hub.SelectNext(nowMS, 0)
	if ok {
		t.Fatal("expected no immediately due pointer")
	}
	if nextWakeMS != nowMS+500 {
		t.Fatalf("nextWakeMS = %d, want %d (earliest deferral)", nextWakeMS, nowMS+500)
	}

	// 3. WaitForReady uses sys.Clock (not wall clock): a 10-minute timeout fires
	// immediately when SimClock advances by 10 minutes.
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- hub.WaitForReady(context.Background(), 0, 0, 10*time.Minute)
	}()
	deadline := time.Now().Add(time.Second)
	for hub.WaiterCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if hub.WaiterCount() != 1 {
		t.Fatalf("WaiterCount = %d, want 1", hub.WaiterCount())
	}

	// Advance SimClock by 500ms and call ReleaseExpiredDeferrals -> releases p1 and wakes waiter!
	clk.Advance(500 * time.Millisecond)
	hub.ReleaseExpiredDeferrals(clk.NowMS())
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("WaitForReady returned %v, want nil wake on ReleaseExpiredDeferrals", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitForReady did not wake after ReleaseExpiredDeferrals")
	}
	if hub.IsAwaitingConfirm(p1) {
		t.Fatal("expected p1 awaitingConfirm=false after ReleaseExpiredDeferrals")
	}
	gotPtr, _, _, _, ok = hub.SelectNext(clk.NowMS(), 0)
	if !ok || gotPtr != p1 {
		t.Fatalf("SelectNext after deferral release = (%v, ok=%v), want p1", gotPtr, ok)
	}

	// Remove p1 & p2, then verify WaitForReady times out via SimClock.Advance (10m) with zero wall wait.
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventParked, Pointer: p1})
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: p2})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}

	timeoutCh := make(chan error, 1)
	go func() {
		timeoutCh <- hub.WaitForReady(context.Background(), 0, 0, 10*time.Minute)
	}()
	deadline = time.Now().Add(time.Second)
	for hub.WaiterCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	clk.Advance(10 * time.Minute)
	select {
	case err := <-timeoutCh:
		if !errors.Is(err, ErrWaitTimeout) {
			t.Fatalf("WaitForReady err = %v, want ErrWaitTimeout", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitForReady did not time out on SimClock.Advance(10m)")
	}
}

func TestReadyHub_WakeAllAndAbortCh(t *testing.T) {
	baseTime := time.Date(2026, 12, 6, 13, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHub(clk, 0, 0)
	defer hub.Close()

	// 1. Pre-closed abortCh returns ErrWaitAborted immediately without parking.
	closedAbort := make(chan struct{})
	close(closedAbort)
	if err := hub.WaitForReadyWithAbort(context.Background(), closedAbort, 0, 0, time.Hour); !errors.Is(err, ErrWaitAborted) {
		t.Fatalf("WaitForReadyWithAbort(closed) = %v, want ErrWaitAborted", err)
	}
	if hub.WaiterCount() != 0 {
		t.Fatalf("WaiterCount = %d, want 0", hub.WaiterCount())
	}

	// 2. WakeAll wakes all parked waiters simultaneously.
	const numWaiters = 8
	errs := make(chan error, numWaiters)
	for range numWaiters {
		go func() {
			errs <- hub.WaitForReadyWithAbort(context.Background(), nil, 0, 0, time.Hour)
		}()
	}
	deadline := time.Now().Add(time.Second)
	for hub.WaiterCount() < numWaiters && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if hub.WaiterCount() != numWaiters {
		t.Fatalf("WaiterCount = %d, want %d", hub.WaiterCount(), numWaiters)
	}

	hub.WakeAll()
	for i := range numWaiters {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatalf("waiter %d got err %v, want nil", i, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("waiter %d did not wake on WakeAll", i)
		}
	}

	// 3. Closing abortCh + WakeAll (Fence sequence) wakes every waiter with ErrWaitAborted.
	fenceCh := make(chan struct{})
	abortErrs := make(chan error, numWaiters)
	for range numWaiters {
		go func() {
			abortErrs <- hub.WaitForReadyWithAbort(context.Background(), fenceCh, 0, 0, time.Hour)
		}()
	}
	deadline = time.Now().Add(time.Second)
	for hub.WaiterCount() < numWaiters && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if hub.WaiterCount() != numWaiters {
		t.Fatalf("WaiterCount = %d, want %d", hub.WaiterCount(), numWaiters)
	}

	close(fenceCh)
	hub.WakeAll()
	for i := range numWaiters {
		select {
		case err := <-abortErrs:
			if !errors.Is(err, ErrWaitAborted) {
				t.Fatalf("waiter %d got err %v, want ErrWaitAborted", i, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("waiter %d did not wake on closed abortCh", i)
		}
	}

	// 4. Close wakes parked waiters with ErrClosed.
	closeErrCh := make(chan error, 1)
	go func() {
		closeErrCh <- hub.WaitForReady(context.Background(), 0, 0, time.Hour)
	}()
	deadline = time.Now().Add(time.Second)
	for hub.WaiterCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	hub.Close()
	select {
	case err := <-closeErrCh:
		if !errors.Is(err, queue.ErrClosed) {
			t.Fatalf("WaitForReady after Close = %v, want ErrClosed", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitForReady did not wake on Close")
	}
}

func TestReadyHub_SetResyncing(t *testing.T) {
	baseTime := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHub(clk, 0, 0)
	defer hub.Close()

	nowMS := clk.NowMS()
	stalePtr := testReadyHubPtr(1, 1)
	freshPtr := testReadyHubPtr(2, 1)

	// Seed a stale pointer before resync begins.
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: stalePtr, MinAtMS: nowMS, Count: 1})
	if !hub.HasDueWork(nowMS, 0) {
		t.Fatal("expected HasDueWork=true before resync")
	}

	// ResyncDoneCh is already closed when not resyncing.
	select {
	case <-hub.ResyncDoneCh():
	default:
		t.Fatal("expected ResyncDoneCh to be closed when not resyncing")
	}

	// Enter resyncing state: stale ready state must not be served and waiters must park.
	hub.SetResyncing(true)
	if !hub.IsResyncing() {
		t.Fatal("expected IsResyncing=true")
	}
	resyncCh := hub.ResyncDoneCh()
	select {
	case <-resyncCh:
		t.Fatal("expected ResyncDoneCh to be open while resyncing")
	default:
	}
	if hub.HasDueWork(nowMS, 0) {
		t.Fatal("HasDueWork must be false while resyncing")
	}
	if _, _, _, _, ok := hub.SelectNext(nowMS, 0); ok {
		t.Fatal("SelectNext must return ok=false while resyncing")
	}

	const numWaiters = 4
	waitErrs := make(chan error, numWaiters)
	for range numWaiters {
		go func() {
			waitErrs <- hub.WaitForReadyWithAbort(context.Background(), nil, 0, 0, time.Hour)
		}()
	}
	deadline := time.Now().Add(time.Second)
	for hub.WaiterCount() < numWaiters && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if hub.WaiterCount() != numWaiters {
		t.Fatalf("WaiterCount = %d, want %d (waiters must not spin on stale pointers during resync)", hub.WaiterCount(), numWaiters)
	}

	// SyncReady replaces stalePtr with freshPtr while still resyncing; waiters stay parked until SetResyncing(false).
	hub.SyncReady([]queue.ReadyEvent{
		{Kind: queue.ReadyEventReady, Pointer: freshPtr, MinAtMS: nowMS, Count: 1},
	})
	select {
	case err := <-waitErrs:
		t.Fatalf("waiter woke prematurely during resync (err=%v)", err)
	default:
	}

	// Clearing resyncing closes ResyncDoneCh and wakes every parked waiter.
	hub.SetResyncing(false)
	if hub.IsResyncing() {
		t.Fatal("expected IsResyncing=false after clear")
	}
	select {
	case <-resyncCh:
	default:
		t.Fatal("expected ResyncDoneCh to close when SetResyncing(false) completes")
	}
	for i := range numWaiters {
		select {
		case err := <-waitErrs:
			if err != nil {
				t.Fatalf("waiter %d err = %v, want nil", i, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("waiter %d did not wake when SetResyncing(false) cleared flag", i)
		}
	}

	gotPtr, _, _, _, ok := hub.SelectNext(nowMS, 0)
	if !ok || gotPtr != freshPtr {
		t.Fatalf("SelectNext after resync = (%v, ok=%v), want freshPtr", gotPtr, ok)
	}
}

func TestReadyHub_TableSyncReadyHubConcurrent(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHub(clk, 64, 4)
	defer hub.Close()

	ll := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:   1,
		Log:      ll,
		Clock:    clk,
		Observer: hub,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)

	// Set a custom priority override and a paused scope to verify SyncReadyHub
	// binds ResolvePriority and excludes paused pointers.
	pausedPtr := testReadyHubPtr(250, 1)
	if err := tbl.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: pausedPtr.Scope.L4}); err != nil {
		t.Fatalf("PauseScope: %v", err)
	}
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pausedPtr,
		ItemID:  []byte("paused-item"),
		AtMS:    clk.NowMS(),
		Payload: []byte("p"),
	}); err != nil {
		t.Fatalf("Enqueue paused: %v", err)
	}

	highPrioScope := testReadyHubPtr(1, 1).Scope.L4
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelL4,
		ScopeID:  highPrioScope,
		Priority: 777,
		Version:  1,
		Explicit: true,
	}); err != nil {
		t.Fatalf("SetScopePriority: %v", err)
	}

	const (
		numWorkers    = 4
		ptrsPerWorker = 40
		totalLivePtrs = numWorkers * ptrsPerWorker
	)
	expectedPtrs := make(map[queue.PointerKey]struct{}, totalLivePtrs)
	for w := range numWorkers {
		for i := range ptrsPerWorker {
			expectedPtrs[testReadyHubPtr(byte(w+1), uint64(i+1))] = struct{}{}
		}
	}

	var stopResync atomic.Bool
	var resyncCount atomic.Int64
	var wg sync.WaitGroup

	// Concurrent D6 resync loop: hammers Table.SyncReadyHub(hub) under
	// coldGateMu [17] -> cmu [18] -> QueueStripe [19] / QueueReady [36]
	// while writers concurrently enqueue and emit ReadyEvents under cmu [18] -> QueueReady [36].
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stopResync.Load() {
			hub.SetResyncing(true)
			tbl.SyncReadyHub(hub)
			hub.SetResyncing(false)
			resyncCount.Add(1)
		}
	}()

	// Concurrent reader/waiter hammering SelectNext + WaitForReadyWithAbort.
	abortCh := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stopResync.Load() {
			_, _, _, _, ok := hub.SelectNext(clk.NowMS(), 0)
			if !ok {
				_ = hub.WaitForReadyWithAbort(ctx, abortCh, 0, 0, 5*time.Millisecond)
			}
		}
	}()

	// Concurrent Enqueue writers across totalLivePtrs distinct pointers.
	var writeWg sync.WaitGroup
	errCh := make(chan error, totalLivePtrs)
	for w := range numWorkers {
		writeWg.Add(1)
		go func(worker int) {
			defer writeWg.Done()
			for i := range ptrsPerWorker {
				ptr := testReadyHubPtr(byte(worker+1), uint64(i+1))
				if _, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(fmt.Sprintf("item-%d-%d", worker, i)),
					AtMS:    clk.NowMS(),
					Payload: []byte("payload"),
				}); enqErr != nil {
					errCh <- enqErr
					return
				}
			}
		}(w)
	}

	writeWg.Wait()
	stopResync.Store(true)
	close(abortCh)
	hub.WakeAll()
	wg.Wait()
	close(errCh)

	for enqErr := range errCh {
		t.Fatalf("concurrent Enqueue error: %v", enqErr)
	}
	if resyncCount.Load() == 0 {
		// Ensure at least one SyncReadyHub ran even on very fast runs.
		tbl.SyncReadyHub(hub)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after concurrent resync: %v", err)
	}

	// Verify priority resolver was bound by SyncReadyHub.
	if got := hub.EffectivePriority(testReadyHubPtr(1, 1)); got != 777 {
		t.Fatalf("EffectivePriority = %d, want 777", got)
	}

	// WITHOUT running any extra SyncReadyHub after writers finished, drain all
	// pointers from hub and prove ZERO ready events were lost and pausedPtr is absent.
	found := make(map[queue.PointerKey]struct{}, totalLivePtrs)
	for {
		ptr, _, _, ver, ok := hub.SelectNext(clk.NowMS(), 0)
		if !ok {
			break
		}
		if ptr == pausedPtr {
			t.Fatalf("paused pointer %+v leaked into ReadyHub", ptr)
		}
		found[ptr] = struct{}{}
		if !hub.EvictIfVersion(ptr, ver) {
			t.Fatalf("EvictIfVersion failed for %+v", ptr)
		}
	}

	if len(found) != len(expectedPtrs) {
		t.Fatalf("ReadyHub has %d pointers after concurrent Enqueue+SyncReadyHub, want %d (lost %d ready events)",
			len(found), len(expectedPtrs), len(expectedPtrs)-len(found))
	}
	for ptr := range expectedPtrs {
		if _, ok := found[ptr]; !ok {
			t.Fatalf("missing pointer %+v in ReadyHub after concurrent Enqueue+SyncReadyHub", ptr)
		}
	}
}
