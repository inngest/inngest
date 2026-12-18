package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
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

	// Concurrent resync loop: hammers Table.SyncReadyHub(hub) under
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

func testReadyHubPtrID(scopeID uint32, bucketID uint64) queue.PointerKey {
	var l1, l2, l4 [16]byte
	l1[0] = 1
	l2[0] = 2
	binary.BigEndian.PutUint32(l4[12:16], scopeID)
	return queue.PointerKey{
		Scope:    queue.ScopePath{L1: l1, L2: l2, L4: l4},
		BucketID: bucketID,
	}
}

func testReadyHubScopeIndex(l4 [16]byte) int {
	return int(binary.BigEndian.Uint32(l4[12:16]))
}

func TestReadyHub_TenThousandScopesNoTopNStarvation(t *testing.T) {
	const (
		numScopes = 10_000
		oldTopN   = 32
		// 300k picks -> 225k weighted picks (22.5 expected weighted picks per scope;
		// P(any scope gets 0 picks) = 10000 * e^-22.5 < 2e-6).
		totalPicks = 300_000
	)
	baseTime := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHub(clk, oldTopN, 4)
	defer hub.Close()

	nowMS := clk.NowMS()
	for i := range numScopes {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testReadyHubPtrID(uint32(i), 1),
			MinAtMS:  nowMS - int64(numScopes-i), // scope 0 earliest, scope 9999 latest
			Count:    1,
			Priority: 100,
		})
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after seed: %v", err)
	}

	weightedCounts := make([]int, numScopes)
	weightedTotal := 0
	beyondOldTopNWeighted := 0
	beyondDefaultTopNWeighted := 0

	for pick := range totalPicks {
		ptr, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok {
			t.Fatalf("pick %d: SelectNext returned ok=false", pick)
		}
		if pick == 0 {
			// Exhaustively verify weighted lookup boundaries across all 10,000 due L4 scopes.
			hub.mu.Lock()
			_, _, k3, _ := scopePathKeys(testReadyHubPtrID(0, 1).Scope)
			l3g := hub.l3Groups[k3]
			var ordered []*l4ReadyGroup
			l3g.tree.forEach(func(g *l4ReadyGroup) bool {
				ordered = append(ordered, g)
				return true
			})
			for i, wantG := range ordered {
				lo := uint64(i) * 100
				hi := lo + 99
				if got := l3g.tree.findByWeight(lo); got != wantG {
					hub.mu.Unlock()
					t.Fatalf("findByWeight(%d) returned %x, want %x", lo, got.l4, wantG.l4)
				}
				if got := l3g.tree.findByWeight(hi); got != wantG {
					hub.mu.Unlock()
					t.Fatalf("findByWeight(%d) returned %x, want %x", hi, got.l4, wantG.l4)
				}
			}
			hub.mu.Unlock()
		}
		if pick%queue.EarliestDuePickInterval == 0 {
			if got := testReadyHubScopeIndex(ptr.Scope.L4); got != 0 {
				t.Fatalf("pick %d (earliest-due lane): got scope %d, want 0", pick, got)
			}
			continue
		}
		idx := testReadyHubScopeIndex(ptr.Scope.L4)
		weightedCounts[idx]++
		weightedTotal++
		if idx >= oldTopN {
			beyondOldTopNWeighted++
		}
		if idx >= queue.DefaultReadySelectorTopN {
			beyondDefaultTopNWeighted++
		}
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after picks: %v", err)
	}

	unselected := 0
	for i, c := range weightedCounts {
		if c == 0 {
			unselected++
			if unselected <= 5 {
				t.Errorf("scope %d received 0 weighted picks out of %d", i, weightedTotal)
			}
		}
	}
	if unselected > 0 {
		t.Fatalf("%d/%d scopes starved (0 weighted picks)", unselected, numScopes)
	}

	// Verify scopes beyond oldTopN (99.68%) and DefaultReadySelectorTopN (98.72%)
	// receive their proportional share of weighted picks instead of starving.
	wantBeyondOld := float64(numScopes-oldTopN) / float64(numScopes)
	gotBeyondOld := float64(beyondOldTopNWeighted) / float64(weightedTotal)
	if math.Abs(gotBeyondOld-wantBeyondOld) > 0.005 {
		t.Fatalf("beyond-old-TopN weighted share = %.4f, want %.4f (±0.005)", gotBeyondOld, wantBeyondOld)
	}
	wantBeyondDefault := float64(numScopes-queue.DefaultReadySelectorTopN) / float64(numScopes)
	gotBeyondDefault := float64(beyondDefaultTopNWeighted) / float64(weightedTotal)
	if math.Abs(gotBeyondDefault-wantBeyondDefault) > 0.005 {
		t.Fatalf("beyond-DefaultTopN weighted share = %.4f, want %.4f (±0.005)", gotBeyondDefault, wantBeyondDefault)
	}
}

func TestReadyHub_WeightedDistributionAcrossFullDueSet(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHub(clk, 16, 4)
	defer hub.Close()

	nowMS := clk.NowMS()
	// 500 scopes across 4 tiers; highest-weight tier sits at indices 400..499
	// (strictly past DefaultReadySelectorTopN=128 and configured TopN=16).
	// Total weight:
	// - Tier 0 (0..99):   100 * (10 * 1) =  1,000 ( 3.33%)
	// - Tier 1 (100..299): 200 * (20 * 1) =  4,000 (13.33%)
	// - Tier 2 (300..399): 100 * (25 * 4) = 10,000 (33.33%, 6 ptrs capped at scopeCap=4)
	// - Tier 3 (400..499): 100 * (150 * 1) = 15,000 (50.00%)
	for i := range 100 {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind: queue.ReadyEventReady, Pointer: testReadyHubPtrID(uint32(i), 1),
			MinAtMS: nowMS - 10_000 + int64(i), Count: 1, Priority: 10,
		})
	}
	for i := 100; i < 300; i++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind: queue.ReadyEventReady, Pointer: testReadyHubPtrID(uint32(i), 1),
			MinAtMS: nowMS - 10_000 + int64(i), Count: 1, Priority: 20,
		})
	}
	for i := 300; i < 400; i++ {
		for b := uint64(1); b <= 6; b++ {
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind: queue.ReadyEventReady, Pointer: testReadyHubPtrID(uint32(i), b),
				MinAtMS: nowMS - 10_000 + int64(i), Count: 1, Priority: 25,
			})
		}
	}
	for i := 400; i < 500; i++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind: queue.ReadyEventReady, Pointer: testReadyHubPtrID(uint32(i), 1),
			MinAtMS: nowMS - 10_000 + int64(i), Count: 1, Priority: 150,
		})
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}

	const totalPicks = 40_000
	var tierPicks [4]int
	weightedTotal := 0
	for pick := range totalPicks {
		ptr, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok {
			t.Fatalf("pick %d: ok=false", pick)
		}
		if pick%queue.EarliestDuePickInterval == 0 {
			continue
		}
		weightedTotal++
		idx := testReadyHubScopeIndex(ptr.Scope.L4)
		switch {
		case idx < 100:
			tierPicks[0]++
		case idx < 300:
			tierPicks[1]++
		case idx < 400:
			tierPicks[2]++
		default:
			tierPicks[3]++
		}
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after picks: %v", err)
	}

	wantShares := [4]float64{1.0 / 30.0, 4.0 / 30.0, 10.0 / 30.0, 15.0 / 30.0}
	for tier, want := range wantShares {
		got := float64(tierPicks[tier]) / float64(weightedTotal)
		if math.Abs(got-want) > 0.015 {
			t.Errorf("tier %d weighted share = %.4f (%d/%d), want %.4f (±0.015)",
				tier, got, tierPicks[tier], weightedTotal, want)
		}
	}

	// Verify out-of-band Table.SetScopePriority immediately updates due Fenwick
	// weights for already-due scopes (L4, Pointer, and L1 levels).
	ctx := context.Background()
	ll := NewLocalLog()
	tblHub := NewReadyHub(clk, 16, 4)
	defer tblHub.Close()
	tbl, err := NewTable(TableOptions{
		VShard:   1,
		Log:      ll,
		Clock:    clk,
		Observer: tblHub,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)
	tblHub.SetPriorityResolver(tbl.ResolvePriority)

	pA := testReadyHubPtrID(1, 1)
	pB := testReadyHubPtrID(2, 1)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: pA, ItemID: []byte("a"), AtMS: nowMS - 200, Payload: []byte("p")}); err != nil {
		t.Fatalf("Enqueue A: %v", err)
	}
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: pB, ItemID: []byte("b"), AtMS: nowMS - 100, Payload: []byte("p")}); err != nil {
		t.Fatalf("Enqueue B: %v", err)
	}
	// Promote both into the due Fenwick tree.
	if _, _, _, _, ok := tblHub.SelectNext(nowMS, 0); !ok {
		t.Fatal("expected initial SelectNext ok=true")
	}
	if err := tblHub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants before SetScopePriority: %v", err)
	}

	// Boost pB via L4 priority AFTER it is already in dueTree.
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level: queue.ScopeLevelL4, ScopeID: pB.Scope.L4, Priority: 900, Version: 1, Explicit: true,
	}); err != nil {
		t.Fatalf("SetScopePriority L4: %v", err)
	}
	if err := tblHub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after SetScopePriority L4: %v", err)
	}

	bWeighted := 0
	totalWeighted := 0
	for range 4000 {
		seqBefore := tblHub.SelectSeq()
		gotPtr, _, _, _, ok := tblHub.SelectNext(nowMS, 0)
		if !ok {
			t.Fatal("expected SelectNext ok=true")
		}
		if seqBefore%queue.EarliestDuePickInterval == 0 {
			continue
		}
		totalWeighted++
		if gotPtr == pB {
			bWeighted++
		}
	}
	// Expected pB share: 900 / (100 + 900) = 0.90.
	gotBShare := float64(bWeighted) / float64(totalWeighted)
	if math.Abs(gotBShare-0.90) > 0.03 {
		t.Fatalf("pB weighted share after live SetScopePriority = %.4f (%d/%d), want ~0.90", gotBShare, bWeighted, totalWeighted)
	}

	// Update L1 priority (affects pA since pB has an L4 override) and verify invariants.
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level: queue.ScopeLevelL1, ScopeID: pA.Scope.L1, Priority: 900, Version: 1, Explicit: true,
	}); err != nil {
		t.Fatalf("SetScopePriority L1: %v", err)
	}
	if err := tblHub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after SetScopePriority L1: %v", err)
	}
}

func TestReadyHub_FuturePromotionDemotionAndCutoffEdgeCases(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHub(clk, 16, 4)
	defer hub.Close()

	baseMS := clk.NowMS()
	pMultiEarly := testReadyHubPtrID(1, 1)
	pMultiLate := testReadyHubPtrID(1, 2)
	p100 := testReadyHubPtrID(2, 1)
	p200 := testReadyHubPtrID(3, 1)
	p300 := testReadyHubPtrID(4, 1)
	p500 := testReadyHubPtrID(5, 1)

	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: pMultiEarly, MinAtMS: baseMS + 50, Count: 1, Priority: 100})
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: pMultiLate, MinAtMS: baseMS + 400, Count: 1, Priority: 100})
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: p100, MinAtMS: baseMS + 100, Count: 1, Priority: 100})
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: p200, MinAtMS: baseMS + 200, Count: 1, Priority: 100})
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: p300, MinAtMS: baseMS + 300, Count: 1, Priority: 100})
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: p500, MinAtMS: baseMS + 500, Count: 1, Priority: 100})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants initial: %v", err)
	}

	// 1. Nothing due at baseMS (lookahead=0): nextWakeMS = baseMS+50.
	if hub.HasDueWork(baseMS, 0) {
		t.Fatal("expected HasDueWork(baseMS, 0) = false")
	}
	if !hub.HasDueWork(baseMS, 50) {
		t.Fatal("expected HasDueWork(baseMS, 50) = true")
	}
	_, _, wakeMS, _, ok := hub.SelectNext(baseMS, 0)
	if ok || wakeMS != baseMS+50 {
		t.Fatalf("SelectNext(baseMS, 0) = (ok=%v, wakeMS=%d), want (false, %d)", ok, wakeMS, baseMS+50)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after empty select: %v", err)
	}

	// 2. Lookahead=100 promotes ONLY pMultiEarly (+50) and p100 (+100).
	// Future scopes (+200, +300, +500) and pMultiLate (+400) must NEVER be selected.
	seen := make(map[queue.PointerKey]int)
	for range 200 {
		ptr, _, _, _, ok := hub.SelectNext(baseMS, 100)
		if !ok {
			t.Fatal("expected SelectNext(baseMS, 100) ok=true")
		}
		if ptr != pMultiEarly && ptr != p100 {
			t.Fatalf("selected future pointer %+v at cutoff baseMS+100", ptr)
		}
		seen[ptr]++
	}
	if seen[pMultiEarly] == 0 || seen[p100] == 0 {
		t.Fatalf("expected both due pointers to be selected, got %+v", seen)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after lookahead=100: %v", err)
	}

	// 3. Smaller lookahead (cutoffMS shrinks from baseMS+100 back to baseMS):
	// previously promoted scopes must demote cleanly back to futureHeap.
	_, _, wakeMS, _, ok = hub.SelectNext(baseMS, 0)
	if ok || wakeMS != baseMS+50 {
		t.Fatalf("SelectNext after cutoff shrink = (ok=%v, wakeMS=%d), want (false, %d)", ok, wakeMS, baseMS+50)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after cutoff shrink: %v", err)
	}

	// 4. Advance to baseMS+150: scope 1 (+50/+400) and scope 2 (+100) are due.
	// Remove pMultiEarly -> scope 1's minAtMS jumps to baseMS+400 (> cutoff),
	// so scope 1 MUST demote to futureHeap immediately!
	if _, _, _, _, ok := hub.SelectNext(baseMS+150, 0); !ok {
		t.Fatal("expected due work at baseMS+150")
	}
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: pMultiEarly})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after scope 1 demotion: %v", err)
	}
	for range 50 {
		ptr, _, _, _, ok := hub.SelectNext(baseMS+150, 0)
		if !ok || ptr != p100 {
			t.Fatalf("SelectNext at baseMS+150 after pMultiEarly empty = (%+v, ok=%v), want p100", ptr, ok)
		}
	}

	// 5. Move p100's minAtMS into the future via UpdateMinAtIfVersion -> demotes;
	// next due becomes p200 (+200).
	_, _, _, ver100, ok := hub.SelectNext(baseMS+150, 0)
	if !ok {
		t.Fatal("expected p100")
	}
	if !hub.UpdateMinAtIfVersion(p100, baseMS+600, 1, ver100) {
		t.Fatal("UpdateMinAtIfVersion failed")
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after UpdateMinAtIfVersion demotion: %v", err)
	}
	_, _, wakeMS, _, ok = hub.SelectNext(baseMS+150, 0)
	if ok || wakeMS != baseMS+200 {
		t.Fatalf("SelectNext after p100 moved to +600 = (ok=%v, wakeMS=%d), want (false, %d)", ok, wakeMS, baseMS+200)
	}
	// With lookahead=25, wakeMS subtracts lookaheadMS -> baseMS+175.
	_, _, wakeMS, _, ok = hub.SelectNext(baseMS+150, 25)
	if ok || wakeMS != baseMS+175 {
		t.Fatalf("SelectNext(baseMS+150, 25) = (ok=%v, wakeMS=%d), want (false, %d)", ok, wakeMS, baseMS+175)
	}

	// 6. Non-monotonic nowMS: advance to baseMS+350 (promotes p200 & p300),
	// then step backwards to baseMS+250 (must demote p300, only pick p200).
	for range 20 {
		ptr, _, _, _, ok := hub.SelectNext(baseMS+350, 0)
		if !ok || (ptr != p200 && ptr != p300) {
			t.Fatalf("unexpected select at baseMS+350: (%+v, ok=%v)", ptr, ok)
		}
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants at baseMS+350: %v", err)
	}
	for range 40 {
		ptr, _, _, _, ok := hub.SelectNext(baseMS+250, 0)
		if !ok || ptr != p200 {
			t.Fatalf("after clock step back to baseMS+250: got (%+v, ok=%v), want p200 only", ptr, ok)
		}
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after clock step back: %v", err)
	}
	// HasDueWork with smaller cutoff than lastCutoffMS checks dueMinHeap[0] accurately.
	if hub.HasDueWork(baseMS+199, 0) {
		t.Fatal("HasDueWork(baseMS+199, 0) must be false when earliest due is baseMS+200")
	}
	if !hub.HasDueWork(baseMS+200, 0) {
		t.Fatal("HasDueWork(baseMS+200, 0) must be true when earliest due is baseMS+200")
	}
}

func TestReadyHub_FenwickDynamicMutationsAndSwapRemove(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHub(clk, 8, 4)
	defer hub.Close()

	nowMS := clk.NowMS()

	// Seed 16 due scopes with distinct weights so every Fenwick cell is non-uniform.
	const initialN = 16
	for i := range initialN {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testReadyHubPtrID(uint32(i), 1),
			MinAtMS:  nowMS - int64(initialN-i),
			Count:    1,
			Priority: uint16((i + 1) * 17),
		})
	}
	// Promote all 16 into dueTree.
	if _, _, _, _, ok := hub.SelectNext(nowMS, 0); !ok {
		t.Fatal("expected SelectNext ok=true")
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants initial dueTree: %v", err)
	}

	// Explicit removal edge cases: remove first, middle, last, then drain all.
	removeAtIdx := func(targetIdx int) {
		hub.mu.Lock()
		var target *readyEntry
		i := 0
		hub.l1Tree.forEach(func(l1g *l1ReadyGroup) bool {
			return l1g.forEachEntry(func(e *readyEntry) bool {
				if i == targetIdx {
					target = e
					return false
				}
				i++
				return true
			})
		})
		ptr := target.ptr
		hub.mu.Unlock()
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: ptr})
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants after removing idx=%d: %v", targetIdx, err)
		}
	}
	removeAtIdx(0)                // first element
	removeAtIdx(7)                // middle element
	removeAtIdx(initialN - 2 - 1) // last element
	for hub.Len() > 0 {
		removeAtIdx(0) // repeatedly remove head down to empty
	}
	if hub.HasDueWork(nowMS, 0) {
		t.Fatal("expected HasDueWork=false when empty")
	}

	// Re-insert and walk scopeCap boundary 1->5->0 while checking invariants every step.
	for b := uint64(1); b <= 5; b++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind: queue.ReadyEventReady, Pointer: testReadyHubPtrID(100, b),
			MinAtMS: nowMS - int64(10-b), Count: 1, Priority: uint16(50 + b*10),
		})
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants after add bucket %d: %v", b, err)
		}
	}
	for b := uint64(1); b <= 5; b++ {
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: testReadyHubPtrID(100, b)})
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants after remove bucket %d: %v", b, err)
		}
	}

	// Deterministic randomized stress: mix inserts, updates, removals, deferrals,
	// priority changes, cutoff advances & retreats, and SelectNext calls.
	rng := rand.New(rand.NewPCG(0x1234abcd, 0x5678ef01))
	const numScopes = 64
	const bucketsPerScope = 5
	for step := range 2000 {
		scopeID := uint32(rng.IntN(numScopes))
		bucketID := uint64(rng.IntN(bucketsPerScope) + 1)
		ptr := testReadyHubPtrID(scopeID, bucketID)
		op := rng.IntN(100)
		switch {
		case op < 35:
			// Ready upsert (mix of due and future timestamps and priorities).
			offset := int64(rng.IntN(400) - 200)
			prio := uint16(rng.IntN(500) + 1)
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind:     queue.ReadyEventReady,
				Pointer:  ptr,
				MinAtMS:  nowMS + offset,
				Count:    int64(rng.IntN(10) + 1),
				Priority: prio,
			})
		case op < 55:
			// Remove.
			hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: ptr})
		case op < 65:
			// Transient defer.
			hub.DeferTransient(ptr, nowMS+int64(rng.IntN(100)+1))
		case op < 75:
			// Release expired deferrals.
			hub.ReleaseExpiredDeferrals(nowMS + int64(rng.IntN(150)))
		default:
			// SelectNext with varying nowMS/lookaheadMS (including backward jitter).
			callNow := nowMS + int64(rng.IntN(300)-150)
			lookahead := int64(rng.IntN(80))
			gotPtr, _, _, _, ok := hub.SelectNext(callNow, lookahead)
			if ok {
				hub.mu.Lock()
				e := hub.ready[gotPtr]
				gotMin := e.minAtMS
				hub.mu.Unlock()
				if gotMin > callNow+lookahead {
					t.Fatalf("step %d: selected pointer with minAtMS=%d > cutoff=%d", step, gotMin, callNow+lookahead)
				}
			}
		}
		if step%25 == 0 {
			if err := hub.VerifyInvariants(); err != nil {
				t.Fatalf("step %d: VerifyInvariants: %v", step, err)
			}
		}
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("final VerifyInvariants: %v", err)
	}
}

func TestReadyHub_OpenShardLiveSetScopePriorityForwardsThroughAdapter(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 16, 0, 0, 0, time.UTC))
	fs := sim.NewSimFS(sim.NewRand(0xBEEF))
	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	hub := NewReadyHub(clk, 16, 4)
	defer hub.Close()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:  1,
		VShard:   1,
		WAL:      w,
		Clock:    clk,
		Observer: hub,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	tbl := sh.Table()
	if err := tbl.SyncReadyHubErr(hub); err != nil {
		t.Fatalf("SyncReadyHubErr: %v", err)
	}

	nowMS := clk.NowMS()
	pA := testReadyHubPtrID(1, 1)
	pB := testReadyHubPtrID(2, 1)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pA,
		ItemID:  []byte("shard-prio-a"),
		AtMS:    nowMS - 200,
		Payload: []byte("a"),
	}); err != nil {
		t.Fatalf("Enqueue A: %v", err)
	}
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pB,
		ItemID:  []byte("shard-prio-b"),
		AtMS:    nowMS - 100,
		Payload: []byte("b"),
	}); err != nil {
		t.Fatalf("Enqueue B: %v", err)
	}

	// Promote both due scopes into dueTree.
	if _, _, _, _, ok := hub.SelectNext(nowMS, 0); !ok {
		t.Fatal("expected initial SelectNext ok=true")
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants before SetScopePriority: %v", err)
	}

	// Live SetScopePriority must forward through adapterTableObserver to ReadyHub.
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelL4,
		ScopeID:  pB.Scope.L4,
		Priority: 900,
		Version:  1,
		Explicit: true,
	}); err != nil {
		t.Fatalf("SetScopePriority L4: %v", err)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after live SetScopePriority: %v", err)
	}

	bWeighted := 0
	totalWeighted := 0
	for range 4000 {
		seqBefore := hub.SelectSeq()
		gotPtr, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok {
			t.Fatal("expected SelectNext ok=true")
		}
		if seqBefore%queue.EarliestDuePickInterval == 0 {
			continue
		}
		totalWeighted++
		if gotPtr == pB {
			bWeighted++
		}
	}
	// Expected pB share: 900 / (100 + 900) = 0.90.
	gotBShare := float64(bWeighted) / float64(totalWeighted)
	if math.Abs(gotBShare-0.90) > 0.03 {
		t.Fatalf("OpenShard live SetScopePriority: pB weighted share = %.4f (%d/%d), want ~0.90", gotBShare, bWeighted, totalWeighted)
	}
}

func BenchmarkReadyHubSelectNext(b *testing.B) {
	for _, numScopes := range []int{100, 1_000, 10_000} {
		b.Run(fmt.Sprintf("G=%d", numScopes), func(b *testing.B) {
			baseTime := time.Date(2026, 12, 16, 16, 0, 0, 0, time.UTC)
			clk := sim.NewSimClock(baseTime)
			hub := NewReadyHub(clk, 0, 4)
			defer hub.Close()

			nowMS := clk.NowMS()
			for i := range numScopes {
				hub.OnReadyEvent(queue.ReadyEvent{
					Kind:     queue.ReadyEventReady,
					Pointer:  testReadyHubPtrID(uint32(i), 1),
					MinAtMS:  nowMS - int64(numScopes-i),
					Count:    1,
					Priority: uint16(50 + (i % 200)),
				})
			}
			// Warm up the due-now Fenwick tree before timing steady-state SelectNext.
			if _, _, _, _, ok := hub.SelectNext(nowMS, 0); !ok {
				b.Fatal("warmup SelectNext returned ok=false")
			}

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				_, _, _, _, ok := hub.SelectNext(nowMS, 0)
				if !ok {
					b.Fatal("SelectNext returned ok=false")
				}
			}
		})
	}
}

func TestReadyHub_IntraL4NoScopeCapStarvation(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 17, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	const (
		numBuckets = 500
		scopeCap   = 16
		totalPicks = 60_000
	)
	hub := NewReadyHub(clk, 0, scopeCap)
	defer hub.Close()

	nowMS := clk.NowMS()
	for b := uint64(1); b <= numBuckets; b++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testReadyHubPtrID(1, b),
			MinAtMS:  nowMS - 100, // all 500 due at the exact same AtMS
			Count:    1,
			Priority: 100,
		})
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after seed: %v", err)
	}

	// Capture deterministic earliestEntry before picking.
	hub.mu.Lock()
	g := hub.rawL4Groups[testReadyHubPtrID(1, 1).Scope.L4].solo
	earliestPtr := g.earliestEntry().ptr
	hub.mu.Unlock()

	weightedCounts := make([]int, numBuckets)
	weightedTotal := 0
	beyondScopeCapWeighted := 0

	for pick := range totalPicks {
		ptr, prio, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok {
			t.Fatalf("pick %d: SelectNext returned ok=false", pick)
		}
		if prio != 100 {
			t.Fatalf("pick %d: prio = %d, want 100", pick, prio)
		}
		if pick%queue.EarliestDuePickInterval == 0 {
			if ptr != earliestPtr {
				t.Fatalf("pick %d (earliest-due lane): got %+v, want earliest %+v", pick, ptr, earliestPtr)
			}
			continue
		}
		idx := int(ptr.BucketID - 1)
		weightedCounts[idx]++
		weightedTotal++
		if idx >= scopeCap {
			beyondScopeCapWeighted++
		}
	}

	// Verify all numBuckets entries live in g.ptrs with exact total weight.
	hub.mu.Lock()
	if g.solo != nil || g.ptrs == nil {
		hub.mu.Unlock()
		t.Fatal("multi-bucket L4 must use inner B+Tree (ptrs != nil, solo == nil)")
	}
	if g.ptrs.len() != numBuckets {
		gotLen := g.ptrs.len()
		hub.mu.Unlock()
		t.Fatalf("g.ptrs.len() = %d, want %d", gotLen, numBuckets)
	}
	if gotW := g.ptrs.prefixWeight(nowMS); gotW != uint64(numBuckets)*100 {
		hub.mu.Unlock()
		t.Fatalf("g.ptrs.prefixWeight(nowMS) = %d, want %d", gotW, uint64(numBuckets)*100)
	}
	hub.mu.Unlock()

	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after picks: %v", err)
	}

	unselected := 0
	for i, c := range weightedCounts {
		if c == 0 {
			unselected++
			if unselected <= 5 {
				t.Errorf("bucket %d received 0 weighted picks out of %d", i+1, weightedTotal)
			}
		}
	}
	if unselected > 0 {
		t.Fatalf("%d/%d L5 buckets starved (0 weighted picks)", unselected, numBuckets)
	}

	wantBeyond := float64(numBuckets-scopeCap) / float64(numBuckets)
	gotBeyond := float64(beyondScopeCapWeighted) / float64(weightedTotal)
	if math.Abs(gotBeyond-wantBeyond) > 0.01 {
		t.Fatalf("buckets #%d..#%d weighted share = %.4f, want %.4f (±0.01)", scopeCap+1, numBuckets, gotBeyond, wantBeyond)
	}
}

func TestReadyHub_IntraL4HeterogeneousPointerPriority(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 16, 17, 30, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	ll := NewLocalLog()
	hub := NewReadyHub(clk, 0, 16)
	defer hub.Close()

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
	hub.SetPriorityResolver(tbl.ResolvePriority)

	nowMS := clk.NowMS()
	const numBuckets = 100
	ptrs := make([]queue.PointerKey, numBuckets)
	for i := range numBuckets {
		ptrs[i] = testReadyHubPtrID(7, uint64(i+1))
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrs[i],
			ItemID:  []byte(fmt.Sprintf("item-%d", i)),
			AtMS:    nowMS - 100,
			Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	// Warm up both earliest-due (seq=0) and weighted pick (seq=1) to sync duePtrs.
	for range 2 {
		if _, _, _, _, ok := hub.SelectNext(nowMS, 0); !ok {
			t.Fatal("initial SelectNext returned ok=false")
		}
	}
	l4 := ptrs[0].Scope.L4
	hub.mu.Lock()
	g := hub.rawL4Groups[l4].solo
	if g.ptrs == nil || g.ptrs.totalWeight() != uint64(numBuckets)*uint64(queue.DefaultScopePriority) {
		hub.mu.Unlock()
		t.Fatalf("expected initial inner B+Tree totalWeight=%d", uint64(numBuckets)*uint64(queue.DefaultScopePriority))
	}
	hub.mu.Unlock()
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants uniform: %v", err)
	}

	// Edge case: pointer override numerically equal to current default weight,
	// followed by an L4 priority change must diverge cleanly (ptr[0]=100, others=200).
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level: queue.ScopeLevelPointer, Pointer: ptrs[0], Priority: queue.DefaultScopePriority, Version: 1, Explicit: true,
	}); err != nil {
		t.Fatalf("SetScopePriority ptr[0]=default: %v", err)
	}
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level: queue.ScopeLevelL4, ScopeID: l4, Priority: 200, Version: 1, Explicit: true,
	}); err != nil {
		t.Fatalf("SetScopePriority L4=200: %v", err)
	}
	hub.mu.Lock()
	wantDiverged := uint64(queue.DefaultScopePriority) + uint64(numBuckets-1)*200
	if gotW := g.ptrs.totalWeight(); gotW != wantDiverged {
		hub.mu.Unlock()
		t.Fatalf("after equal-value pointer + L4=200: totalWeight=%d, want %d", gotW, wantDiverged)
	}
	hub.mu.Unlock()
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after equal-value pointer + L4 diverge: %v", err)
	}

	// Reset L4 back to 100 and boost 10 pointers (indices 0..9) to 900.
	// Expected weights: 10*900 = 9,000 (50%) vs 90*100 = 9,000 (50%).
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level: queue.ScopeLevelL4, ScopeID: l4, Priority: 100, Version: 2, Explicit: true,
	}); err != nil {
		t.Fatalf("SetScopePriority L4=100: %v", err)
	}
	for i := range 10 {
		ver := uint64(1)
		if i == 0 {
			ver = 2
		}
		if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
			Level: queue.ScopeLevelPointer, Pointer: ptrs[i], Priority: 900, Version: ver, Explicit: true,
		}); err != nil {
			t.Fatalf("SetScopePriority ptr[%d]=900: %v", i, err)
		}
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after 10 pointer overrides: %v", err)
	}

	// Exhaustively verify weighted lookup boundaries across all due entries in g.
	hub.mu.Lock()
	var acc uint64
	g.ptrs.forEach(func(e *readyEntry) bool {
		lo := acc
		hi := acc + uint64(e.treeWeight) - 1
		if got := g.ptrs.findByWeight(lo); got != e {
			hub.mu.Unlock()
			t.Fatalf("findByWeight(%d) returned bucket %d, want %d", lo, got.ptr.BucketID, e.ptr.BucketID)
		}
		if got := g.ptrs.findByWeight(hi); got != e {
			hub.mu.Unlock()
			t.Fatalf("findByWeight(%d) returned bucket %d, want %d", hi, got.ptr.BucketID, e.ptr.BucketID)
		}
		acc += uint64(e.treeWeight)
		return true
	})
	if acc != 18_000 || g.ptrs.totalWeight() != 18_000 {
		hub.mu.Unlock()
		t.Fatalf("g.ptrs.totalWeight = %d (sum=%d), want 18000", g.ptrs.totalWeight(), acc)
	}
	hub.mu.Unlock()

	sampleRatio := func(picks int) (boostedShare float64, minBucketCount int) {
		counts := make([]int, numBuckets)
		boosted := 0
		weighted := 0
		for range picks {
			seqBefore := hub.SelectSeq()
			ptr, _, _, _, ok := hub.SelectNext(nowMS, 0)
			if !ok {
				t.Fatal("SelectNext returned ok=false")
			}
			if seqBefore%queue.EarliestDuePickInterval == 0 {
				continue
			}
			idx := int(ptr.BucketID - 1)
			counts[idx]++
			weighted++
			if idx < 10 {
				boosted++
			}
		}
		minCount := counts[0]
		for _, c := range counts[1:] {
			if c < minCount {
				minCount = c
			}
		}
		return float64(boosted) / float64(weighted), minCount
	}

	share, minCnt := sampleRatio(40_000)
	if math.Abs(share-0.50) > 0.015 {
		t.Fatalf("boosted share (900 vs 100) = %.4f, want 0.50 (±0.015)", share)
	}
	if minCnt == 0 {
		t.Fatal("some default-priority bucket received 0 picks")
	}

	// Live L4 priority change to 300: 10*900 = 9,000 (25%) vs 90*300 = 27,000 (75%).
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level: queue.ScopeLevelL4, ScopeID: l4, Priority: 300, Version: 3, Explicit: true,
	}); err != nil {
		t.Fatalf("SetScopePriority L4=300: %v", err)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after L4=300: %v", err)
	}
	share, minCnt = sampleRatio(40_000)
	if math.Abs(share-0.25) > 0.015 {
		t.Fatalf("boosted share after L4=300 = %.4f, want 0.25 (±0.015)", share)
	}
	if minCnt == 0 {
		t.Fatal("some bucket received 0 picks after L4=300")
	}

	// Clear all 10 pointer overrides and update L4 priority -> must collapse dueBit back to nil.
	for i := range 10 {
		ver := uint64(2)
		if i == 0 {
			ver = 3
		}
		if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
			Level: queue.ScopeLevelPointer, Pointer: ptrs[i], Priority: 0, Version: ver, Explicit: true,
		}); err != nil {
			t.Fatalf("clear pointer override %d: %v", i, err)
		}
	}
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level: queue.ScopeLevelL4, ScopeID: l4, Priority: 250, Version: 4, Explicit: true,
	}); err != nil {
		t.Fatalf("SetScopePriority L4=250: %v", err)
	}
	hub.mu.Lock()
	if gotW := g.ptrs.totalWeight(); gotW != uint64(numBuckets)*250 {
		hub.mu.Unlock()
		t.Fatalf("after clearing overrides & L4=250: totalWeight=%d, want %d", gotW, uint64(numBuckets)*250)
	}
	hub.mu.Unlock()
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after collapse: %v", err)
	}

	// L1 priority change and resolver clearing must preserve invariants.
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level: queue.ScopeLevelL1, ScopeID: ptrs[0].Scope.L1, Priority: 400, Version: 1, Explicit: true,
	}); err != nil {
		t.Fatalf("SetScopePriority L1=400: %v", err)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after L1=400: %v", err)
	}
	hub.SetPriorityResolver(nil)
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after SetPriorityResolver(nil): %v", err)
	}
}

func TestReadyHub_IntraL4FuturePromotionDemotionAndEviction(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:              clk,
		ScopeCap:           4,
		MaxEntriesPerScope: 32,
	})
	defer hub.Close()

	baseMS := clk.NowMS()
	l4 := testReadyHubPtrID(42, 1).Scope.L4

	// Insert 30 staggered entries (+10, +20, ..., +300) with heterogeneous priorities.
	for i := 1; i <= 30; i++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testReadyHubPtrID(42, uint64(i)),
			MinAtMS:  baseMS + int64(i*10),
			Count:    1,
			Priority: uint16(50 + (i%5)*50),
		})
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants initial: %v", err)
	}

	countDue := func(g *l4ReadyGroup, cutoffMS int64) int {
		n := 0
		g.forEachEntry(func(e *readyEntry) bool {
			if e.minAtMS <= cutoffMS {
				n++
			}
			return true
		})
		return n
	}

	// 1. Cutoff baseMS+100 selects only from the 10 due entries (+10..+100); +110..+300 remain future.
	for range 200 {
		ptr, _, _, _, ok := hub.SelectNext(baseMS+100, 0)
		if !ok {
			t.Fatal("SelectNext(baseMS+100) returned ok=false")
		}
		if ptr.BucketID > 10 {
			t.Fatalf("selected future bucket %d at cutoff +100", ptr.BucketID)
		}
	}
	hub.mu.Lock()
	g := hub.rawL4Groups[l4].solo
	if dueN := countDue(g, baseMS+100); dueN != 10 || g.len() != 30 {
		hub.mu.Unlock()
		t.Fatalf("at +100: due=%d total=%d, want 10/30", dueN, g.len())
	}
	hub.mu.Unlock()
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants at +100: %v", err)
	}

	// 2. Advance cutoff to +200 -> 20 due, 10 future.
	for range 50 {
		ptr, _, _, _, ok := hub.SelectNext(baseMS+200, 0)
		if !ok || ptr.BucketID > 20 {
			t.Fatalf("SelectNext(baseMS+200) = (bucket=%d, ok=%v), want <=20", ptr.BucketID, ok)
		}
	}
	hub.mu.Lock()
	if dueN := countDue(g, baseMS+200); dueN != 20 || g.len() != 30 {
		hub.mu.Unlock()
		t.Fatalf("at +200: due=%d total=%d, want 20/30", dueN, g.len())
	}
	hub.mu.Unlock()
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants at +200: %v", err)
	}

	// 3. Shrink cutoff back to +50 -> only buckets 1..5 are eligible.
	for range 200 {
		ptr, _, _, _, ok := hub.SelectNext(baseMS+50, 0)
		if !ok {
			t.Fatal("SelectNext(baseMS+50) returned ok=false")
		}
		if ptr.BucketID > 5 {
			t.Fatalf("selected future bucket %d after cutoff shrank to +50", ptr.BucketID)
		}
	}
	hub.mu.Lock()
	if dueN := countDue(g, baseMS+50); dueN != 5 || g.len() != 30 {
		hub.mu.Unlock()
		t.Fatalf("at +50: due=%d total=%d, want 5/30", dueN, g.len())
	}
	hub.mu.Unlock()
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants at +50: %v", err)
	}

	// 4. Shrink cutoff below all entries (+0), then advance to +30 -> only buckets 1..3 due.
	_, _, wakeMS, _, ok := hub.SelectNext(baseMS, 0)
	if ok || wakeMS != baseMS+10 {
		t.Fatalf("SelectNext(baseMS) = (ok=%v, wake=%d), want (false, %d)", ok, wakeMS, baseMS+10)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants at +0: %v", err)
	}
	for range 50 {
		ptr, _, _, _, ok := hub.SelectNext(baseMS+30, 0)
		if !ok || ptr.BucketID > 3 {
			t.Fatalf("SelectNext(baseMS+30) = (bucket=%d, ok=%v), want <=3", ptr.BucketID, ok)
		}
	}
	hub.mu.Lock()
	if dueN := countDue(g, baseMS+30); dueN != 3 || g.len() != 30 {
		hub.mu.Unlock()
		t.Fatalf("at +30: due=%d total=%d, want 3/30", dueN, g.len())
	}
	hub.mu.Unlock()
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants at +30: %v", err)
	}

	// 5. Remove all 3 due entries -> prefixWeight at +30 must drop to 0 cleanly.
	for b := uint64(1); b <= 3; b++ {
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: testReadyHubPtrID(42, b)})
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants after removing due bucket %d: %v", b, err)
		}
	}
	hub.mu.Lock()
	if pw := g.ptrs.prefixWeight(baseMS + 30); pw != 0 || g.len() != 27 {
		hub.mu.Unlock()
		t.Fatalf("after draining buckets 1..3: prefixWeight(+30)=%d len=%d, want 0/27", pw, g.len())
	}
	hub.mu.Unlock()

	// 6. Trigger per-scope eviction via ptrsMax by inserting 10 earlier due entries
	// (current count = 27, cap = 32 -> 5 latest future entries +260..+300 evicted).
	for b := uint64(101); b <= 110; b++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testReadyHubPtrID(42, b),
			MinAtMS:  baseMS + int64(b-100), // +1..+10
			Count:    1,
			Priority: uint16(100 + (b%3)*50),
		})
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants after cap insert %d: %v", b, err)
		}
	}
	if !hub.IsOverflowed() {
		t.Fatal("expected IsOverflowed=true after per-scope eviction")
	}
	if hub.Len() != 32 {
		t.Fatalf("hub.Len() = %d, want 32", hub.Len())
	}
	// Promote everything through +150 into duePtrs, then shrink MaxEntriesPerScope to 10
	// so ptrsMax evicts both future and due entries cleanly.
	for range 10 {
		if _, _, _, _, ok := hub.SelectNext(baseMS+150, 0); !ok {
			t.Fatal("SelectNext(baseMS+150) returned ok=false")
		}
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants before SetLimits(0, 10): %v", err)
	}
	hub.SetLimits(0, 10)
	if hub.Len() != 10 {
		t.Fatalf("hub.Len() after SetLimits(0, 10) = %d, want 10", hub.Len())
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after SetLimits(0, 10): %v", err)
	}
}

func TestReadyHub_IntraL4MixedAncestorsScopePriorityChange(t *testing.T) {
	// Regression test: pointers sharing L4 == 0 across distinct L1 scopes
	// collapse into the same l4ReadyGroup. Changing priority on a non-earliest
	// pointer's L1 scope must still refresh the group's cached due weights and
	// materialize the per-L4 Fenwick tree cleanly.
	baseTime := time.Date(2026, 12, 16, 18, 45, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	hub := NewReadyHub(clk, 0, 16)
	defer hub.Close()

	l1A := [16]byte{0x0A}
	l1B := [16]byte{0x0B}
	p1 := queue.PointerKey{Scope: queue.ScopePath{L1: l1A}, BucketID: 1}
	p2 := queue.PointerKey{Scope: queue.ScopePath{L1: l1B}, BucketID: 2}

	sc := newScopeControl()
	hub.SetPriorityResolver(sc.ResolvePriority)

	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: p1, MinAtMS: nowMS - 200, Count: 1, Priority: 100})
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: p2, MinAtMS: nowMS - 100, Count: 1, Priority: 100})

	// Run 2 selects so seq=0 (earliest-due) and seq=1 (weighted) sync duePtrs.
	for range 2 {
		if _, _, _, _, ok := hub.SelectNext(nowMS, 0); !ok {
			t.Fatal("SelectNext returned ok=false")
		}
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants before L1 priority change: %v", err)
	}

	// Raise L1=B priority to 500 (p1 is earliest with L1=A, p2 has L1=B).
	sc.ApplySetPriority(queue.ScopeLevelL1, l1B, queue.PointerKey{}, 500, 1, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelL1, l1B, queue.PointerKey{})

	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after L1=B priority change: %v", err)
	}

	// Verify weighted picks reflect 5:1 ratio (500 vs 100) and return prio=500 for p2.
	const totalPicks = 2400
	counts := map[queue.PointerKey]int{}
	for range totalPicks {
		ptr, prio, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok {
			t.Fatal("SelectNext returned ok=false")
		}
		if ptr == p2 && prio != 500 {
			t.Fatalf("p2 returned prio=%d, want 500", prio)
		}
		counts[ptr]++
	}
	// Earliest-due (25% = 600) picks p1; weighted (75% = 1800) gives p2 ~1500, p1 ~300 -> p2 ~1500 vs p1 ~900.
	if counts[p2] < 1300 || counts[p2] > 1700 {
		t.Fatalf("unexpected mixed-ancestor L1 weighted distribution: p1=%d p2=%d (want p2 around 1500)", counts[p1], counts[p2])
	}
}

func BenchmarkReadyHubSelectNextIntraL4(b *testing.B) {
	for _, numBuckets := range []int{16, 200, 2_500} {
		for _, mode := range []string{"uniform", "heterogeneous"} {
			b.Run(fmt.Sprintf("K=%d/%s", numBuckets, mode), func(b *testing.B) {
				baseTime := time.Date(2026, 12, 16, 18, 30, 0, 0, time.UTC)
				clk := sim.NewSimClock(baseTime)
				hub := NewReadyHub(clk, 0, 16)
				defer hub.Close()

				nowMS := clk.NowMS()
				for i := range numBuckets {
					prio := uint16(100)
					if mode == "heterogeneous" {
						prio = uint16(50 + (i%10)*50)
					}
					hub.OnReadyEvent(queue.ReadyEvent{
						Kind:     queue.ReadyEventReady,
						Pointer:  testReadyHubPtrID(1, uint64(i+1)),
						MinAtMS:  nowMS - 100,
						Count:    1,
						Priority: prio,
					})
				}
				// Warm up both seq=0 (earliest-due) and seq=1 (weighted, syncs duePtrs/dueBit).
				for range 2 {
					if _, _, _, _, ok := hub.SelectNext(nowMS, 0); !ok {
						b.Fatal("warmup SelectNext returned ok=false")
					}
				}

				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					_, _, _, _, ok := hub.SelectNext(nowMS, 0)
					if !ok {
						b.Fatal("SelectNext returned ok=false")
					}
				}
			})
		}
	}
}

func TestReadyHub_EmptyStateMemoryReclamationAndRepeatedBursts(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()

	nowMS := clk.NowMS()
	const burstN = readyHubReclaimThreshold + 1000

	// 1. Repeated burst -> select -> full drain -> empty reclamation -> refill cycles.
	for cycle := range 3 {
		dueAt := nowMS + int64((cycle+1)*10_000)
		for i := range burstN {
			ptr := testReadyHubPtrID(uint32(i+1), 1)
			ev := queue.ReadyEvent{
				Kind:     queue.ReadyEventReady,
				Pointer:  ptr,
				MinAtMS:  dueAt,
				Count:    1,
				Priority: uint16(100 + (i % 100)),
			}
			// Mix in some deferred entries on odd cycles.
			if cycle == 1 && i%10 == 0 {
				ev.AwaitingConfirm = true
				ev.ProvisionalLeaseUntilMS = dueAt + 500
			}
			hub.OnReadyEvent(ev)
		}
		if hub.Len() != burstN {
			t.Fatalf("cycle %d: Len()=%d, want %d", cycle, hub.Len(), burstN)
		}
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("cycle %d after fill: VerifyInvariants: %v", cycle, err)
		}

		// Promote and pick a few items.
		for range 16 {
			if _, _, _, _, ok := hub.SelectNext(dueAt, 0); !ok {
				t.Fatalf("cycle %d: expected due work at %d", cycle, dueAt)
			}
		}

		// Drain every single entry via Empty events.
		for i := range burstN {
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind:    queue.ReadyEventEmpty,
				Pointer: testReadyHubPtrID(uint32(i+1), 1),
			})
		}
		if hub.Len() != 0 {
			t.Fatalf("cycle %d after drain: Len()=%d, want 0", cycle, hub.Len())
		}
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("cycle %d after drain: VerifyInvariants: %v", cycle, err)
		}

		hub.mu.Lock()
		if hub.peakReadyLen != 0 {
			got := hub.peakReadyLen
			hub.mu.Unlock()
			t.Fatalf("cycle %d: peakReadyLen=%d after empty drain, want 0", cycle, got)
		}
		if cap(hub.selectableMaxHeap) != 0 || cap(hub.deferredHeap) != 0 || cap(hub.deferredMaxHeap) != 0 {
			cSel, cDef, cDefMax := cap(hub.selectableMaxHeap), cap(hub.deferredHeap), cap(hub.deferredMaxHeap)
			hub.mu.Unlock()
			t.Fatalf("cycle %d: slices not reclaimed after drain: selectableMax=%d deferred=%d deferredMax=%d",
				cycle, cSel, cDef, cDefMax)
		}
		hub.mu.Unlock()

		// Empty hub must return ok=false, nextWake=0 cleanly.
		if _, _, wake, _, ok := hub.SelectNext(dueAt, 0); ok || wake != 0 {
			t.Fatalf("cycle %d empty SelectNext = (ok=%v, wake=%d), want (false, 0)", cycle, ok, wake)
		}
	}

	// 2. SyncReadyBounded small reset after a large burst must also reclaim cleanly
	// and preserve exact state for the surviving seeded entries.
	dueAt := nowMS + 50_000
	for i := range burstN {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testReadyHubPtrID(uint32(i+1), 1),
			MinAtMS:  dueAt,
			Count:    1,
			Priority: 100,
		})
	}
	if _, _, _, _, ok := hub.SelectNext(dueAt, 0); !ok {
		t.Fatal("expected due work before SyncReadyBounded reset")
	}

	keep1 := testReadyHubPtrID(999_001, 1)
	keep2 := testReadyHubPtrID(999_002, 1)
	hub.SyncReady([]queue.ReadyEvent{
		{Kind: queue.ReadyEventReady, Pointer: keep1, MinAtMS: dueAt, Count: 1, Priority: 200},
		{Kind: queue.ReadyEventReady, Pointer: keep2, MinAtMS: dueAt + 500, Count: 1, Priority: 150, AwaitingConfirm: true, ProvisionalLeaseUntilMS: dueAt + 1000},
	})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("after SyncReady reset: VerifyInvariants: %v", err)
	}
	if hub.Len() != 2 {
		t.Fatalf("after SyncReady reset: Len()=%d, want 2", hub.Len())
	}
	hub.mu.Lock()
	if cap(hub.selectableMaxHeap) >= burstN {
		c := cap(hub.selectableMaxHeap)
		hub.mu.Unlock()
		t.Fatalf("SyncReady small reset retained oversized selectableMaxHeap cap=%d", c)
	}
	hub.mu.Unlock()

	gotPtr, gotPrio, _, _, ok := hub.SelectNext(dueAt, 0)
	if !ok || gotPtr != keep1 || gotPrio != 200 {
		t.Fatalf("SelectNext after SyncReady reset = (%+v, %d, ok=%v), want keep1/200", gotPtr, gotPrio, ok)
	}
}

func TestReadyHub_SoloToTreeTransitionsAndPrefixCache(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()

	nowMS := clk.NowMS()
	ptr := func(b uint64) queue.PointerKey { return testReadyHubPtrID(99, b) }
	l4 := ptr(1).Scope.L4

	// 1 entry -> solo mode (small == nil, ptrs == nil).
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: ptr(1), MinAtMS: nowMS, Count: 1, Priority: 100})
	hub.mu.Lock()
	g := hub.rawL4Groups[l4].solo
	if g.solo == nil || g.small != nil || g.ptrs != nil {
		hub.mu.Unlock()
		t.Fatalf("1 entry: want solo only, got solo=%v small=%v ptrs=%v", g.solo != nil, g.small != nil, g.ptrs != nil)
	}
	hub.mu.Unlock()
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants 1 entry: %v", err)
	}

	// 1 -> 2..8: compact sorted small slice (no B+Tree leaf allocation!).
	for b := uint64(2); b <= readyGroupSmallMax; b++ {
		minAt := nowMS
		if b == readyGroupSmallMax {
			minAt = nowMS + 500 // 1 future entry to keep cutoff strictly inside
		}
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: ptr(b), MinAtMS: minAt, Count: 1, Priority: uint16(100 + b*10)})
	}
	hub.mu.Lock()
	if g.solo != nil || len(g.small) != readyGroupSmallMax || g.ptrs != nil {
		hub.mu.Unlock()
		t.Fatalf("8 entries: want small tier len=%d, got solo=%v small=%d ptrs=%v",
			readyGroupSmallMax, g.solo != nil, len(g.small), g.ptrs != nil)
	}
	hub.mu.Unlock()
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants small tier: %v", err)
	}
	// Weighted selection in small tier must never pick the future bucket.
	for range 32 {
		got, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok || got == ptr(readyGroupSmallMax) {
			t.Fatalf("small tier SelectNext picked future or failed: got=%+v ok=%v", got, ok)
		}
	}

	// 8 -> 9: promotes to inner B+Tree (small == nil, ptrs != nil).
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: ptr(9), MinAtMS: nowMS, Count: 1, Priority: 300})
	hub.mu.Lock()
	if g.solo != nil || g.small != nil || g.ptrs == nil || g.ptrs.len() != 9 {
		hub.mu.Unlock()
		t.Fatalf("9 entries: want ptrs B+Tree len=9")
	}
	hub.mu.Unlock()

	// Run weighted SelectNext at cutoff=nowMS -> MUST populate g.ptrs prefixWeight cache!
	for range 8 {
		got, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok || got == ptr(readyGroupSmallMax) {
			t.Fatalf("ptrs tier SelectNext picked future or failed: got=%+v ok=%v", got, ok)
		}
	}
	hub.mu.Lock()
	if !g.ptrs.hasCachedPrefix || g.ptrs.cachedCutoffMS != nowMS {
		hub.mu.Unlock()
		t.Fatalf("expected g.ptrs prefixWeight cache populated at cutoff=%d (has=%v cut=%d)",
			nowMS, g.ptrs.hasCachedPrefix, g.ptrs.cachedCutoffMS)
	}
	hub.mu.Unlock()

	// Mutating an entry's priority/timestamp via OnReadyEvent MUST invalidate the inner prefix cache!
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: ptr(2), MinAtMS: nowMS, Count: 1, Priority: 777})
	hub.mu.Lock()
	if g.ptrs.hasCachedPrefix {
		hub.mu.Unlock()
		t.Fatal("OnReadyEvent weight update did not invalidate inner g.ptrs prefixWeight cache")
	}
	hub.mu.Unlock()
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after ptrs weight update: %v", err)
	}

	// Drain 9 -> 5 (above readyGroupSmallDemote=4): hysteresis keeps ptrs tier!
	for b := uint64(9); b >= 6; b-- {
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: ptr(b)})
	}
	hub.mu.Lock()
	if g.ptrs == nil || g.small != nil || g.solo != nil || g.ptrs.len() != 5 {
		hub.mu.Unlock()
		t.Fatalf("at 5 entries: hysteresis should keep ptrs tier (ptrs=%v small=%v solo=%v)", g.ptrs != nil, g.small != nil, g.solo != nil)
	}
	hub.mu.Unlock()

	// Drain 5 -> 4 (<= readyGroupSmallDemote): demotes cleanly to small tier!
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: ptr(5)})
	hub.mu.Lock()
	if g.ptrs != nil || len(g.small) != 4 || g.solo != nil {
		hub.mu.Unlock()
		t.Fatalf("at 4 entries: expected demotion to small tier (ptrs=%v small=%d solo=%v)", g.ptrs != nil, len(g.small), g.solo != nil)
	}
	hub.mu.Unlock()
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after demote to small: %v", err)
	}

	// Drain 4 -> 1: demotes cleanly back to solo!
	for b := uint64(4); b >= 2; b-- {
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: ptr(b)})
	}
	hub.mu.Lock()
	if g.solo == nil || g.solo.ptr != ptr(1) || g.small != nil || g.ptrs != nil {
		hub.mu.Unlock()
		t.Fatalf("at 1 entry: expected solo=ptr(1), got solo=%v small=%v ptrs=%v", g.solo, g.small != nil, g.ptrs != nil)
	}
	hub.mu.Unlock()
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after demote to solo: %v", err)
	}
}

func TestReadyHub_LookaheadInt64OverflowSafety(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()

	nowMS := clk.NowMS()
	pDue := testReadyHubPtrID(1, 1)
	pFar := testReadyHubPtrID(2, 1)
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: pDue, MinAtMS: nowMS, Count: 1, Priority: 100})
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: pFar, MinAtMS: math.MaxInt64, Count: 1, Priority: 100})

	// Huge positive lookahead must saturate to MaxInt64, not wrap negative.
	if !hub.HasDueWork(nowMS, math.MaxInt64) {
		t.Fatal("HasDueWork(nowMS, MaxInt64) wrapped negative")
	}
	if _, _, _, _, ok := hub.SelectNext(nowMS, math.MaxInt64); !ok {
		t.Fatal("SelectNext(nowMS, MaxInt64) wrapped negative and returned ok=false")
	}

	// Negative lookahead against MinInt64+10 must saturate to MinInt64, not wrap positive.
	if hub.HasDueWork(math.MinInt64+10, -100) {
		t.Fatal("HasDueWork(MinInt64+10, -100) wrapped positive")
	}
	if _, _, _, _, ok := hub.SelectNext(math.MinInt64+10, -100); ok {
		t.Fatal("SelectNext(MinInt64+10, -100) wrapped positive and selected future work")
	}

	// Remove pDue so only pFar (MaxInt64) remains; negative lookahead must not overflow nextWakeMS to 1.
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: pDue})
	_, _, nextWake, _, ok := hub.SelectNext(nowMS, -500)
	if ok || nextWake != math.MaxInt64 {
		t.Fatalf("SelectNext(nowMS, -500) with MaxInt64 item = (ok=%v, nextWake=%d), want (false, MaxInt64)", ok, nextWake)
	}
}

func TestReadyHub_MultiLeafRotationScopeEvictionAndSimClockRetreat(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	const scopeLimit = 64 // > readyBTMaxLeaf (32), forces multi-leaf inner B+Tree
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:              clk,
		ScopeCap:           4,
		MaxEntriesPerScope: scopeLimit,
	})
	defer hub.Close()

	nowMS := clk.NowMS()
	l4 := testReadyHubPtrID(77, 1).Scope.L4

	// Fill scope 77 to cap (64 buckets across timestamps nowMS+10..nowMS+640).
	for b := uint64(1); b <= scopeLimit; b++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testReadyHubPtrID(77, b),
			MinAtMS:  nowMS + int64(b*10),
			Count:    1,
			Priority: 100,
		})
	}
	hub.mu.Lock()
	g := hub.rawL4Groups[l4].solo
	if g.ptrs == nil || g.ptrs.rootInternal == nil {
		hub.mu.Unlock()
		t.Fatal("expected multi-leaf inner B+Tree for 64-bucket scope")
	}
	hub.mu.Unlock()

	// Rotating admission of due candidates at scope cap must walk multi-leaf inner B+Tree
	// in reverse order, protect inRotationQueue entries, and evict latest non-rotation entries.
	rotEvents := make([]queue.ReadyEvent, 8)
	for i := range rotEvents {
		rotEvents[i] = queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testReadyHubPtrID(77, uint64(1000+i)),
			MinAtMS:  nowMS + int64(500+i), // earlier than latest entries (+570..+640)
			Count:    1,
			Priority: 100,
		}
	}
	if seeded := hub.SeedOverflowReady(rotEvents, true, nowMS+600); seeded != len(rotEvents) {
		t.Fatalf("SeedOverflowReady seeded=%d, want %d", seeded, len(rotEvents))
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after multi-leaf rotate seed: %v", err)
	}

	// Non-rotating admission of an earlier entry must skip the rotating entries near the tail
	// and evict the latest non-rotating entry across leaf boundaries.
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:     queue.ReadyEventReady,
		Pointer:  testReadyHubPtrID(77, 2000),
		MinAtMS:  nowMS + 5,
		Count:    1,
		Priority: 100,
	})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after non-rotating eviction skipping rotation entries: %v", err)
	}
	hub.mu.Lock()
	for i := range rotEvents {
		e, ok := hub.ready[rotEvents[i].Pointer]
		if !ok || !e.inRotationQueue {
			hub.mu.Unlock()
			t.Fatalf("rotating entry %d was evicted by non-rotating arrival", i)
		}
	}
	hub.mu.Unlock()

	// Exercise SimClock jump forward and retreat backward across multi-leaf inner B+Tree.
	for _, cut := range []int64{nowMS + 600, nowMS + 100, nowMS + 350, nowMS + 50, nowMS} {
		for range 10 {
			ptr, _, _, _, ok := hub.SelectNext(cut, 0)
			if ok {
				hub.mu.Lock()
				minAt := hub.ready[ptr].minAtMS
				hub.mu.Unlock()
				if minAt > cut {
					t.Fatalf("SelectNext(%d) returned entry with minAt=%d", cut, minAt)
				}
			}
		}
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants after cutoff=%d: %v", cut, err)
		}
	}
}

func TestReadyHub_SelectNextBoundedDeferralRelease(t *testing.T) {
	t.Run("BurstOf500DueExpiredDeferrals", func(t *testing.T) {
		baseTime := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
		clk := sim.NewSimClock(baseTime)
		hub := NewReadyHub(clk, 0, 4)
		defer hub.Close()

		nowMS := clk.NowMS()
		const total = 500
		for i := range total {
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind:                    queue.ReadyEventReady,
				Pointer:                 testReadyHubPtrID(uint32(i+1), 1),
				MinAtMS:                 nowMS - 100,
				Count:                   1,
				Priority:                100,
				AwaitingConfirm:         true,
				ProvisionalLeaseUntilMS: nowMS - int64(total-i),
			})
		}
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants after seeding 500 deferrals: %v", err)
		}

		expectedBatches := (total + readyHubSelectDeferralReleaseBatch - 1) / readyHubSelectDeferralReleaseBatch
		remaining := total
		for call := 1; call <= expectedBatches; call++ {
			ptr, _, nextWake, _, ok := hub.SelectNext(nowMS, 0)
			if !ok {
				t.Fatalf("SelectNext call %d returned ok=false (nextWake=%d), want due pick", call, nextWake)
			}
			if ptr == (queue.PointerKey{}) {
				t.Fatalf("SelectNext call %d returned zero pointer", call)
			}
			released := min(remaining, readyHubSelectDeferralReleaseBatch)
			remaining -= released

			hub.mu.Lock()
			gotDef := len(hub.deferred)
			gotSel := hub.selectableCount
			hub.mu.Unlock()
			if gotDef != remaining {
				t.Fatalf("after SelectNext call %d: deferred=%d, want %d", call, gotDef, remaining)
			}
			if gotSel != total-remaining {
				t.Fatalf("after SelectNext call %d: selectable=%d, want %d", call, gotSel, total-remaining)
			}
			if err := hub.VerifyInvariants(); err != nil {
				t.Fatalf("VerifyInvariants after SelectNext call %d: %v", call, err)
			}
		}
	})

	t.Run("FutureFirstBatchThenDueAndNonPositiveDeadlines", func(t *testing.T) {
		baseTime := time.Date(2026, 12, 18, 18, 5, 0, 0, time.UTC)
		clk := sim.NewSimClock(baseTime)
		hub := NewReadyHub(clk, 0, 4)
		defer hub.Close()

		nowMS := clk.NowMS()
		const futureCount = readyHubSelectDeferralReleaseBatch + 72 // 200 future pointers
		for i := range futureCount {
			// Include non-positive deadlines (0 and negative) so even if a remaining
			// expired deferral has deadline <= 0, nextWakeMS is strictly > 0 and <= nowMS.
			dl := int64(0)
			if i == 0 {
				dl = -5
			}
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind:                    queue.ReadyEventReady,
				Pointer:                 testReadyHubPtrID(uint32(i+1), 1),
				MinAtMS:                 nowMS + 60_000,
				Count:                   1,
				Priority:                100,
				AwaitingConfirm:         true,
				ProvisionalLeaseUntilMS: dl,
			})
		}
		duePtr := testReadyHubPtrID(9999, 1)
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:                    queue.ReadyEventReady,
			Pointer:                 duePtr,
			MinAtMS:                 nowMS - 10,
			Count:                   1,
			Priority:                100,
			AwaitingConfirm:         true,
			ProvisionalLeaseUntilMS: nowMS - 1,
		})

		// First SelectNext releases only the first 128 future pointers (all deadline <= 0),
		// leaving remaining expired deferrals with deadline == 0 -> nextWakeMS clamped to 1 (<= nowMS).
		_, _, nextWake, _, ok := hub.SelectNext(nowMS, 0)
		if ok {
			t.Fatal("first SelectNext unexpectedly found due work in first 128 future deferrals")
		}
		if nextWake <= 0 || nextWake > nowMS {
			t.Fatalf("first SelectNext nextWakeMS = %d, want in [1, %d]", nextWake, nowMS)
		}
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants after batch 1: %v", err)
		}

		// WaitForReady must return nil immediately while expired deferrals remain (must not park).
		if err := hub.WaitForReady(context.Background(), 0, nextWake, time.Hour); err != nil {
			t.Fatalf("WaitForReady with remaining expired deferrals = %v, want immediate nil", err)
		}

		// Second SelectNext releases the remaining 73 deferrals and picks duePtr.
		gotPtr, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok || gotPtr != duePtr {
			t.Fatalf("second SelectNext = (%+v, ok=%v), want (%+v, true)", gotPtr, ok, duePtr)
		}
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants after batch 2: %v", err)
		}
	})

	t.Run("ReleaseExpiredDeferralsStillDrainsAll", func(t *testing.T) {
		baseTime := time.Date(2026, 12, 18, 18, 10, 0, 0, time.UTC)
		clk := sim.NewSimClock(baseTime)
		hub := NewReadyHub(clk, 0, 4)
		defer hub.Close()

		nowMS := clk.NowMS()
		const total = 500
		for i := range total {
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind:                    queue.ReadyEventReady,
				Pointer:                 testReadyHubPtrID(uint32(i+1), 1),
				MinAtMS:                 nowMS - 10,
				Count:                   1,
				Priority:                100,
				AwaitingConfirm:         true,
				ProvisionalLeaseUntilMS: nowMS - 1,
			})
		}
		hub.ReleaseExpiredDeferrals(nowMS)
		hub.mu.Lock()
		gotDef := len(hub.deferred)
		gotSel := hub.selectableCount
		hub.mu.Unlock()
		if gotDef != 0 || gotSel != total {
			t.Fatalf("after ReleaseExpiredDeferrals: deferred=%d selectable=%d, want 0 and %d", gotDef, gotSel, total)
		}
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants: %v", err)
		}
	})
}

func TestReadyHub_WakeOneIfDue(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 18, 20, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()

	nowMS := clk.NowMS()

	// 1. Fast path with zero local waiters and no wakeSink is a safe no-op.
	hub.WakeOneIfDue(nowMS, 0, true)
	hub.WakeOneIfDue(nowMS, 0, false)

	parkWaiter := func() chan error {
		ch := make(chan error, 1)
		go func() {
			ch <- hub.WaitForReady(context.Background(), 0, 0, time.Hour)
		}()
		deadline := time.Now().Add(2 * time.Second)
		for hub.WaiterCount() < 1 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if hub.WaiterCount() < 1 {
			t.Fatalf("waiter did not park; WaiterCount=%d", hub.WaiterCount())
		}
		return ch
	}

	// 2. With a parked waiter and no due work: force=false does NOT wake, force=true DOES wake.
	wCh := parkWaiter()
	hub.WakeOneIfDue(nowMS, 0, false)
	select {
	case err := <-wCh:
		t.Fatalf("WakeOneIfDue(force=false) unexpectedly woke waiter with no due work: %v", err)
	case <-time.After(15 * time.Millisecond):
	}
	if hub.WaiterCount() != 1 {
		t.Fatalf("WaiterCount = %d, want 1", hub.WaiterCount())
	}
	hub.WakeOneIfDue(nowMS, 0, true)
	select {
	case err := <-wCh:
		if err != nil {
			t.Fatalf("WakeOneIfDue(force=true) err = %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WakeOneIfDue(force=true) did not wake parked waiter")
	}

	// 3. With due selectable work present: force=false wakes waiter.
	futurePtr := testReadyHubPtrID(1, 1)
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:    queue.ReadyEventReady,
		Pointer: futurePtr,
		MinAtMS: nowMS + 500,
		Count:   1,
	})
	wCh = parkWaiter()
	hub.WakeOneIfDue(nowMS, 0, false) // still future at nowMS
	select {
	case err := <-wCh:
		t.Fatalf("WakeOneIfDue woke waiter for future work: %v", err)
	case <-time.After(15 * time.Millisecond):
	}
	hub.WakeOneIfDue(nowMS+500, 0, false) // now due at nowMS+500
	select {
	case err := <-wCh:
		if err != nil {
			t.Fatalf("WakeOneIfDue(due) err = %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WakeOneIfDue did not wake waiter when work became due")
	}
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: futurePtr})

	// 4. With only an expired deferral present: force=false wakes waiter so it can release & claim.
	defPtr := testReadyHubPtrID(2, 1)
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:                    queue.ReadyEventReady,
		Pointer:                 defPtr,
		MinAtMS:                 nowMS + 100,
		Count:                   1,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: nowMS + 100,
	})
	wCh = parkWaiter()
	clk.Advance(100 * time.Millisecond)
	hub.WakeOneIfDue(clk.NowMS(), 0, false)
	select {
	case err := <-wCh:
		if err != nil {
			t.Fatalf("WakeOneIfDue(expired deferral) err = %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WakeOneIfDue did not wake waiter for expired deferral")
	}
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: defPtr})

	// 5. External wakeSink: always signals when due/force (even if externalWaiterCheck
	// reports false) so ClaimWorkNode callers in their Snapshot() -> Wait()
	// scan-to-park window never miss a sequence bump.
	var sinkWakes atomic.Int64
	var extHasWaiters atomic.Bool
	hub.SetWakeSink(func(wake int) {
		if wake != 0 {
			sinkWakes.Add(1)
		}
	})
	hub.SetExternalWaiterCheck(extHasWaiters.Load)

	// force=false without due work does not wake wakeSink.
	hub.WakeOneIfDue(clk.NowMS(), 0, false)
	if got := sinkWakes.Load(); got != 0 {
		t.Fatalf("sinkWakes with no due work = %d, want 0", got)
	}
	// force=true signals wakeSink even while externalWaiterCheck=false (scan-to-park safety).
	hub.WakeOneIfDue(clk.NowMS(), 0, true)
	if got := sinkWakes.Load(); got != 1 {
		t.Fatalf("sinkWakes with force=true = %d, want 1", got)
	}

	// externalWaiterCheck=true -> force=false without due work still does not wake; force=true wakes again.
	extHasWaiters.Store(true)
	hub.WakeOneIfDue(clk.NowMS(), 0, false)
	if got := sinkWakes.Load(); got != 1 {
		t.Fatalf("sinkWakes with no due work = %d, want 1", got)
	}
	hub.WakeOneIfDue(clk.NowMS(), 0, true)
	if got := sinkWakes.Load(); got != 2 {
		t.Fatalf("sinkWakes with external waiter + force=true = %d, want 2", got)
	}

	// Resyncing suppresses wakeSink signals.
	hub.SetResyncing(true)
	hub.WakeOneIfDue(clk.NowMS(), 0, true)
	if got := sinkWakes.Load(); got != 2 {
		t.Fatalf("sinkWakes while resyncing = %d, want 2", got)
	}
	hub.SetResyncing(false)
	// SetResyncing(false) broadcasts (-1) to wakeSink; reset counter to test nil externalWaiterCheck.
	sinkWakes.Store(0)
	hub.SetExternalWaiterCheck(nil)
	hub.WakeOneIfDue(clk.NowMS(), 0, true)
	if got := sinkWakes.Load(); got != 1 {
		t.Fatalf("sinkWakes with wakeSink and nil externalWaiterCheck = %d, want 1", got)
	}

	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}
}

func TestReadyHub_OnScopePriorityChangedBatchL1L2L3(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 18, 30, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	sc := newScopeControl()
	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()
	hub.SetPriorityResolver(sc.ResolvePriority)

	nowMS := clk.NowMS()
	makePtr := func(l1ID, l2ID, l3ID, l4ID uint32, bucket uint64) queue.PointerKey {
		var l1, l2, l3, l4 [16]byte
		binary.BigEndian.PutUint32(l1[12:], l1ID)
		binary.BigEndian.PutUint32(l2[12:], l2ID)
		binary.BigEndian.PutUint32(l3[12:], l3ID)
		if l4ID != 0 {
			binary.BigEndian.PutUint32(l4[12:], l4ID)
		}
		return queue.PointerKey{
			Scope:    queue.ScopePath{L1: l1, L2: l2, L3: l3, L4: l4},
			BucketID: bucket,
		}
	}
	scopeID := func(id uint32) [16]byte {
		var b [16]byte
		binary.BigEndian.PutUint32(b[12:], id)
		return b
	}

	// Tenant A (L1=1, L2=10, L3=100): 10 L4 groups (<= readyHubPriorityBatchThreshold),
	// spanning solo (1), small (3), and inner B+Tree (10) tiers.
	for i := uint32(1); i <= 10; i++ {
		buckets := uint64(1)
		if i == 2 {
			buckets = 3
		} else if i == 3 {
			buckets = 10
		}
		for b := uint64(1); b <= buckets; b++ {
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind:     queue.ReadyEventReady,
				Pointer:  makePtr(1, 10, 100, i, b),
				MinAtMS:  nowMS - 10,
				Count:    1,
				Priority: 100,
			})
		}
	}

	// Tenant B (L1=2, L2=20, L3=200 & 201): 120 L4 groups (> readyHubPriorityBatchThreshold,
	// forcing a multi-leaf outer groupTree) spanning solo, small, and inner B+Tree tiers.
	for i := uint32(1); i <= 120; i++ {
		l3 := uint32(200)
		if i > 60 {
			l3 = 201
		}
		buckets := uint64(1)
		if i%20 == 0 {
			buckets = 3
		} else if i%30 == 0 {
			buckets = 10
		}
		for b := uint64(1); b <= buckets; b++ {
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind:     queue.ReadyEventReady,
				Pointer:  makePtr(2, 20, l3, 1000+i, b),
				MinAtMS:  nowMS - 10,
				Count:    1,
				Priority: 100,
			})
		}
	}

	// Mixed-ancestor group (L4=0) with entries from both Tenant A and Tenant B.
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:     queue.ReadyEventReady,
		Pointer:  makePtr(1, 10, 100, 0, 1),
		MinAtMS:  nowMS - 20,
		Count:    1,
		Priority: 100,
	})
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:     queue.ReadyEventReady,
		Pointer:  makePtr(2, 20, 200, 0, 2),
		MinAtMS:  nowMS - 5,
		Count:    1,
		Priority: 100,
	})

	// Add 1 future sentinel so groupTree.prefixWeight populates its prefix cache.
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:     queue.ReadyEventReady,
		Pointer:  makePtr(9, 90, 900, 9999, 1),
		MinAtMS:  nowMS + 60_000,
		Count:    1,
		Priority: 100,
	})

	hub.mu.Lock()
	_, _, k3B200, _ := scopePathKeys(makePtr(2, 20, 200, 1001, 1).Scope)
	if hub.l3Groups[k3B200].tree == nil || hub.l3Groups[k3B200].tree.rootInternal == nil {
		hub.mu.Unlock()
		t.Fatal("expected multi-leaf L3->L4 tree for 60 L4 groups in L3=200")
	}
	hub.mu.Unlock()

	// Prime the prefixWeight cache via weighted SelectNext.
	for range queue.EarliestDuePickInterval + 1 {
		if _, _, _, _, ok := hub.SelectNext(nowMS, 0); !ok {
			t.Fatal("SelectNext returned ok=false")
		}
	}

	// 1. Small batch (<= 16 groups): L1 change on Tenant A (10 groups + mixed L4=0).
	sc.ApplySetPriority(queue.ScopeLevelL1, scopeID(1), queue.PointerKey{}, 250, 1, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelL1, scopeID(1), queue.PointerKey{})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after Tenant A L1 change (<=16): %v", err)
	}

	// 2. Large batch (> 16 groups): L1 change on Tenant B (120 groups + mixed L4=0).
	sc.ApplySetPriority(queue.ScopeLevelL1, scopeID(2), queue.PointerKey{}, 40, 2, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelL1, scopeID(2), queue.PointerKey{})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after Tenant B L1 change (>16): %v", err)
	}

	// Re-prime prefix cache, then apply L2 and L3 changes on Tenant B (>16 groups each).
	for range queue.EarliestDuePickInterval + 1 {
		hub.SelectNext(nowMS, 0)
	}
	sc.ApplySetPriority(queue.ScopeLevelL2, scopeID(20), queue.PointerKey{}, 25, 3, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelL2, scopeID(20), queue.PointerKey{})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after Tenant B L2 change (>16): %v", err)
	}

	sc.ApplySetPriority(queue.ScopeLevelL3, scopeID(200), queue.PointerKey{}, 10, 4, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelL3, scopeID(200), queue.PointerKey{})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after Tenant B L3=200 change (>16): %v", err)
	}

	// Verify exact strict level-local weights in Tenant B:
	// - Unset L4 groups remain at DefaultScopePriority (100) without inheriting L2/L3.
	// - L3=200 has unit weight 10 (treeWeight = 10 * l3Cap(4) = 40), while unset L3=201 has unit weight 100 (treeWeight = 400).
	// - L2=20 has unit weight 25 (treeWeight = 25 * l2Cap(1) = 25).
	// - Leaf EffectivePriority still resolves hierarchically (L3=10 / L2=25).
	hub.mu.Lock()
	g200 := hub.rawL4Groups[scopeID(1001)].solo
	g201 := hub.rawL4Groups[scopeID(1061)].solo
	l3B200 := g200.parent
	l3B201 := g201.parent
	l2B20 := l3B200.parent
	if g200.treeWeight != uint64(queue.DefaultScopePriority) || g201.treeWeight != uint64(queue.DefaultScopePriority) {
		w200, w201 := g200.treeWeight, g201.treeWeight
		hub.mu.Unlock()
		t.Fatalf("unset L4 solo group treeWeights = (%d, %d), want (%d, %d)", w200, w201, queue.DefaultScopePriority, queue.DefaultScopePriority)
	}
	if l3B200.treeWeight != 40 || l3B201.treeWeight != 400 || l2B20.treeWeight != 25 {
		wL3_200, wL3_201, wL2_20 := l3B200.treeWeight, l3B201.treeWeight, l2B20.treeWeight
		hub.mu.Unlock()
		t.Fatalf("Tenant B strict tier weights = (l3_200=%d, l3_201=%d, l2_20=%d), want (40, 400, 25)", wL3_200, wL3_201, wL2_20)
	}
	hub.mu.Unlock()
	if got := hub.EffectivePriority(makePtr(2, 20, 200, 1001, 1)); got != 10 {
		t.Fatalf("EffectivePriority(L3=200 leaf) = %d, want 10", got)
	}
	if got := hub.EffectivePriority(makePtr(2, 20, 201, 1061, 1)); got != 25 {
		t.Fatalf("EffectivePriority(L3=201 leaf) = %d, want 25", got)
	}

	// 3. Boost Tenant A L3=100 (<= 16 groups) to 5000. Under strict level-local
	// priority resolution, L3=100's tier weight updates to 5000*l3Cap(4)=20000
	// WITHOUT distorting unset L4 weights (100) or escalating Tenant A's L1
	// weight (250), and Tenant B's L2=25/L3=10 overrides do NOT drag Tenant B's
	// L1 weight below 40.
	sc.ApplySetPriority(queue.ScopeLevelL3, scopeID(100), queue.PointerKey{}, 5000, 5, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelL3, scopeID(100), queue.PointerKey{})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after Tenant A L3 boost: %v", err)
	}

	hub.mu.Lock()
	gA1 := hub.rawL4Groups[scopeID(1)].solo
	l3A100 := gA1.parent
	l1A := hub.l1Groups[l1GroupKey{id: scopeID(1)}]
	l1B := hub.l1Groups[l1GroupKey{id: scopeID(2)}]
	if gA1.treeWeight != uint64(queue.DefaultScopePriority) || l3A100.treeWeight != 20_000 || l1A.treeWeight != 250 || l1B.treeWeight != 40 {
		wA1, wL3A, wL1A, wL1B := gA1.treeWeight, l3A100.treeWeight, l1A.treeWeight, l1B.treeWeight
		hub.mu.Unlock()
		t.Fatalf("unexpected strict per-tier weights: gA1=%d (want %d), l3A100=%d (want 20000), l1A=%d (want 250), l1B=%d (want 40)",
			wA1, queue.DefaultScopePriority, wL3A, wL1A, wL1B)
	}
	hub.mu.Unlock()

	tenantAHits := 0
	weightedCalls := 0
	for range 2000 {
		seq := hub.SelectSeq()
		ptr, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok {
			t.Fatal("SelectNext returned ok=false")
		}
		if seq%queue.EarliestDuePickInterval == 0 {
			continue
		}
		weightedCalls++
		if ptr.Scope.L1 == scopeID(1) {
			tenantAHits++
		}
	}
	// Under strict per-tier L1 fairness (L1Cap=1), Tenant A (L1=250) vs
	// Tenant B (L1=40) gives 250 / (250 + 40) = 86.2% of weighted picks.
	if share := float64(tenantAHits) / float64(weightedCalls); share < 0.81 || share > 0.91 {
		t.Fatalf("Tenant A weighted pick share = %.3f (%d/%d), want ~0.862 [0.81, 0.91]", share, tenantAHits, weightedCalls)
	}
}

func TestReadyHub_StrictPerTierPriorityNoDownwardLeakage(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	makePtr := func(l1, l2, l3, l4 uint32, bucket uint64) queue.PointerKey {
		var s1, s2, s3, s4 [16]byte
		binary.BigEndian.PutUint32(s1[12:], l1)
		binary.BigEndian.PutUint32(s2[12:], l2)
		binary.BigEndian.PutUint32(s3[12:], l3)
		binary.BigEndian.PutUint32(s4[12:], l4)
		return queue.PointerKey{
			Scope:    queue.ScopePath{L1: s1, L2: s2, L3: s3, L4: s4},
			BucketID: bucket,
		}
	}

	// Subtest 1: Free-tier escalation immunity.
	// Free L1 (150) with L4=1000 and Pointer=1000 overrides must stay at L1 weight 150
	// and never outrank Paying L1 (350).
	t.Run("FreeTierEscalationImmunity", func(t *testing.T) {
		sc := newScopeControl()
		hub := NewReadyHub(clk, 0, 4)
		defer hub.Close()
		hub.SetPriorityResolver(sc.ResolvePriority)
		hub.SetScopePriorityResolver(sc.ResolveScopePriority)

		payingPtr := makePtr(1, 10, 100, 1000, 1)
		freePtr := makePtr(2, 20, 200, 2000, 1)
		freePtr2 := makePtr(2, 20, 200, 2000, 2)

		sc.ApplySetPriority(queue.ScopeLevelL1, payingPtr.Scope.L1, queue.PointerKey{}, queue.PriorityAccountPro, 1, true)
		sc.ApplySetPriority(queue.ScopeLevelL1, freePtr.Scope.L1, queue.PointerKey{}, queue.PriorityAccountFree, 1, true)
		// Free tenant attempts to escalate via L4 and Pointer overrides to 1000.
		sc.ApplySetPriority(queue.ScopeLevelL4, freePtr.Scope.L4, queue.PointerKey{}, 1000, 1, true)
		sc.ApplySetPriority(queue.ScopeLevelPointer, [16]byte{}, freePtr, 1000, 1, true)

		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: payingPtr, MinAtMS: nowMS - 10, Count: 1})
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: freePtr, MinAtMS: nowMS - 10, Count: 1})
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: freePtr2, MinAtMS: nowMS - 10, Count: 1})

		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants: %v", err)
		}
		hub.mu.Lock()
		wPay := hub.l1Groups[l1GroupKey{id: payingPtr.Scope.L1}].treeWeight
		wFree := hub.l1Groups[l1GroupKey{id: freePtr.Scope.L1}].treeWeight
		hub.mu.Unlock()
		if wPay != uint64(queue.PriorityAccountPro) || wFree != uint64(queue.PriorityAccountFree) {
			t.Fatalf("L1 weights = (paying=%d, free=%d), want (%d, %d)", wPay, wFree, queue.PriorityAccountPro, queue.PriorityAccountFree)
		}

		payW, totW := 0, 0
		for range 8000 {
			seq := hub.SelectSeq()
			p, _, _, _, ok := hub.SelectNext(nowMS, 0)
			if !ok {
				t.Fatal("SelectNext returned ok=false")
			}
			if seq%queue.EarliestDuePickInterval == 0 {
				continue
			}
			totW++
			if p.Scope.L1 == payingPtr.Scope.L1 {
				payW++
			}
		}
		// Expected paying weighted share: 350 / (350 + 150) = 70.00%.
		got := float64(payW) / float64(totW)
		wantPay := float64(queue.PriorityAccountPro) / float64(queue.PriorityAccountPro+queue.PriorityAccountFree)
		if math.Abs(got-wantPay) > 0.03 {
			t.Fatalf("paying weighted share = %.4f, want ~%.4f", got, wantPay)
		}
	})

	// Subtest 2: Paying self-starvation immunity + Prod vs Preview 4:1 within account.
	// Paying L1 (350) has an older Preview env (L2=100) with a backfill fn (L4=10)
	// alongside a newer Prod env (L2=400). Paying L1 must retain weight 350 vs Free L1 (150),
	// and inside Paying L1, Prod must beat Preview 4:1 (80.0%).
	t.Run("PayingSelfStarvationImmunityAndProdVsPreview", func(t *testing.T) {
		sc := newScopeControl()
		hub := NewReadyHub(clk, 0, 4)
		defer hub.Close()
		hub.SetPriorityResolver(sc.ResolvePriority)
		hub.SetScopePriorityResolver(sc.ResolveScopePriority)

		prodPtr := makePtr(1, 11, 101, 1001, 1)
		previewBackfillPtr := makePtr(1, 12, 102, 1002, 1)
		freePtr := makePtr(2, 21, 201, 2001, 1)

		sc.ApplySetPriority(queue.ScopeLevelL1, prodPtr.Scope.L1, queue.PointerKey{}, queue.PriorityAccountPro, 1, true)
		sc.ApplySetPriority(queue.ScopeLevelL2, prodPtr.Scope.L2, queue.PointerKey{}, queue.PriorityEnvProduction, 1, true)
		sc.ApplySetPriority(queue.ScopeLevelL2, previewBackfillPtr.Scope.L2, queue.PointerKey{}, queue.PriorityEnvPreview, 1, true)
		sc.ApplySetPriority(queue.ScopeLevelL4, previewBackfillPtr.Scope.L4, queue.PointerKey{}, 10, 1, true)
		sc.ApplySetPriority(queue.ScopeLevelL1, freePtr.Scope.L1, queue.PointerKey{}, queue.PriorityAccountFree, 1, true)

		// Preview backfill is older than Prod and Free so it is earliestEntry() of Paying L1.
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: previewBackfillPtr, MinAtMS: nowMS - 5_000, Count: 1})
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: prodPtr, MinAtMS: nowMS - 10, Count: 1})
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: freePtr, MinAtMS: nowMS - 10, Count: 1})

		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants: %v", err)
		}
		hub.mu.Lock()
		wPay := hub.l1Groups[l1GroupKey{id: prodPtr.Scope.L1}].treeWeight
		hub.mu.Unlock()
		if wPay != uint64(queue.PriorityAccountPro) {
			t.Fatalf("paying L1 weight = %d, want %d (must not be dragged down by older L2=50/L4=10)", wPay, queue.PriorityAccountPro)
		}

		payW, prodW, previewW, totW := 0, 0, 0, 0
		for range 12_000 {
			seq := hub.SelectSeq()
			p, _, _, _, ok := hub.SelectNext(nowMS, 0)
			if !ok {
				t.Fatal("SelectNext returned ok=false")
			}
			if seq%queue.EarliestDuePickInterval == 0 {
				continue
			}
			totW++
			if p.Scope.L1 == prodPtr.Scope.L1 {
				payW++
				if p.Scope.L2 == prodPtr.Scope.L2 {
					prodW++
				} else {
					previewW++
				}
			}
		}
		gotPay := float64(payW) / float64(totW)
		wantPay := float64(queue.PriorityAccountPro) / float64(queue.PriorityAccountPro+queue.PriorityAccountFree)
		if math.Abs(gotPay-wantPay) > 0.025 {
			t.Fatalf("paying weighted share = %.4f, want ~%.4f", gotPay, wantPay)
		}
		gotProdWithinPay := float64(prodW) / float64(prodW+previewW)
		wantProd := float64(queue.PriorityEnvProduction) / float64(queue.PriorityEnvProduction+queue.PriorityEnvPreview)
		if math.Abs(gotProdWithinPay-wantProd) > 0.025 {
			t.Fatalf("prod share within paying L1 = %.4f (prod=%d preview=%d), want ~%.4f (4:1)", gotProdWithinPay, prodW, previewW, wantProd)
		}
	})
}

func TestTable_PriorityHooksEndToEnd(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 18, 20, 15, 0, 0, time.UTC))
	ll := NewLocalLog()
	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()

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
	if err := tbl.SyncReadyHubErr(hub); err != nil {
		t.Fatalf("SyncReadyHubErr: %v", err)
	}

	makePtr := func(l1, l2, l3, l4 uint32) queue.PointerKey {
		var s1, s2, s3, s4 [16]byte
		binary.BigEndian.PutUint32(s1[12:], l1)
		binary.BigEndian.PutUint32(s2[12:], l2)
		binary.BigEndian.PutUint32(s3[12:], l3)
		binary.BigEndian.PutUint32(s4[12:], l4)
		return queue.PointerKey{
			Scope:    queue.ScopePath{L1: s1, L2: s2, L3: s3, L4: s4},
			BucketID: 1,
		}
	}

	nowMS := clk.NowMS()
	entProd := makePtr(1, 11, 101, 1001)
	entPreview := makePtr(1, 12, 102, 1002)
	freeFn := makePtr(2, 21, 201, 2001)

	for i, p := range []queue.PointerKey{entProd, entPreview, freeFn} {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: p,
			ItemID:  []byte(fmt.Sprintf("item-%d", i)),
			AtMS:    nowMS - 10,
			Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	// Apply recommended priority hooks end-to-end through Table -> ReadyHub.
	if err := tbl.SetScopePriority(ctx, queue.SetAccountPriorityReq(entProd.Scope.L1, queue.PriorityAccountEnterprise, 1)); err != nil {
		t.Fatalf("SetAccountPriorityReq enterprise: %v", err)
	}
	if err := tbl.SetScopePriority(ctx, queue.SetAccountPriorityReq(freeFn.Scope.L1, queue.PriorityAccountFree, 1)); err != nil {
		t.Fatalf("SetAccountPriorityReq free: %v", err)
	}
	if err := tbl.SetScopePriority(ctx, queue.SetProductionEnvPriorityReq(entProd.Scope.L2, 1)); err != nil {
		t.Fatalf("SetProductionEnvPriorityReq: %v", err)
	}
	if err := tbl.SetScopePriority(ctx, queue.SetPreviewEnvPriorityReq(entPreview.Scope.L2, 1)); err != nil {
		t.Fatalf("SetPreviewEnvPriorityReq: %v", err)
	}

	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}
	if got := tbl.ResolveScopePriority(queue.ScopeLevelL1, entProd.Scope); got != queue.PriorityAccountEnterprise {
		t.Fatalf("ResolveScopePriority(L1, ent) = %d, want %d", got, queue.PriorityAccountEnterprise)
	}
	if got := tbl.ResolveScopePriority(queue.ScopeLevelL2, entProd.Scope); got != queue.PriorityEnvProduction {
		t.Fatalf("ResolveScopePriority(L2, entProd) = %d, want %d", got, queue.PriorityEnvProduction)
	}
	if got := tbl.ResolveScopePriority(queue.ScopeLevelL2, entPreview.Scope); got != queue.PriorityEnvPreview {
		t.Fatalf("ResolveScopePriority(L2, entPreview) = %d, want %d", got, queue.PriorityEnvPreview)
	}

	entProdHits, entPrevHits, freeHits := 0, 0, 0
	for range 8000 {
		seq := hub.SelectSeq()
		p, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok {
			t.Fatal("SelectNext returned ok=false")
		}
		if seq%queue.EarliestDuePickInterval == 0 {
			continue
		}
		switch p {
		case entProd:
			entProdHits++
		case entPreview:
			entPrevHits++
		case freeFn:
			freeHits++
		}
	}
	entTotal := entProdHits + entPrevHits
	entShare := float64(entTotal) / float64(entTotal+freeHits)
	// Enterprise (500) vs Free (150) => 500/650 = 76.92%.
	wantEntShare := float64(queue.PriorityAccountEnterprise) / float64(queue.PriorityAccountEnterprise+queue.PriorityAccountFree)
	if math.Abs(entShare-wantEntShare) > 0.025 {
		t.Fatalf("enterprise weighted share = %.4f, want ~%.4f", entShare, wantEntShare)
	}
	prodShare := float64(entProdHits) / float64(entTotal)
	// Prod (400) vs Preview (100) => 400/500 = 80.00% (4:1).
	wantProdShare := float64(queue.PriorityEnvProduction) / float64(queue.PriorityEnvProduction+queue.PriorityEnvPreview)
	if math.Abs(prodShare-wantProdShare) > 0.025 {
		t.Fatalf("prod weighted share within enterprise = %.4f, want ~%.4f", prodShare, wantProdShare)
	}

	// Verify tunable PriorityProfile normalization and partial override builders.
	customProfile := (queue.PriorityProfile{
		AccountEnterprise: 900,
		EnvProduction:     800,
	}).Normalized()
	if customProfile.AccountEnterprise != 900 ||
		customProfile.AccountPro != queue.PriorityAccountPro ||
		customProfile.AccountFree != queue.PriorityAccountFree ||
		customProfile.EnvProduction != 800 ||
		customProfile.EnvPreview != queue.PriorityEnvPreview {
		t.Fatalf("unexpected normalized PriorityProfile: %+v", customProfile)
	}
	if err := tbl.SetScopePriority(ctx, customProfile.EnterpriseAccountPriorityReq(entProd.Scope.L1, 2)); err != nil {
		t.Fatalf("custom EnterpriseAccountPriorityReq: %v", err)
	}
	if err := tbl.SetScopePriority(ctx, customProfile.ProductionEnvPriorityReq(entProd.Scope.L2, 2)); err != nil {
		t.Fatalf("custom ProductionEnvPriorityReq: %v", err)
	}
	if got := tbl.ResolveScopePriority(queue.ScopeLevelL1, entProd.Scope); got != 900 {
		t.Fatalf("custom ResolveScopePriority(L1) = %d, want 900", got)
	}
	if got := tbl.ResolveScopePriority(queue.ScopeLevelL2, entProd.Scope); got != 800 {
		t.Fatalf("custom ResolveScopePriority(L2) = %d, want 800", got)
	}
}

func TestProbeOverflowIntoHub_DRAMPerL1Quota(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 18, 20, 20, 0, 0, time.UTC))
	ll := NewLocalLog()

	// Bounded hub with MaxEntries=16, MaxEntriesPerScope=4, MaxEntriesPerL1=4.
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         16,
		MaxEntriesPerScope: 4,
		MaxEntriesPerL1:    4,
	})
	defer hub.Close()

	tbl, err := NewTable(TableOptions{
		VShard: 1,
		Log:    ll,
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)

	makePtr := func(l1, l4 uint32) queue.PointerKey {
		var s1, s2, s3, s4 [16]byte
		binary.BigEndian.PutUint32(s1[12:], l1)
		s2[15] = 1
		s3[15] = 1
		binary.BigEndian.PutUint32(s4[12:], l4)
		return queue.PointerKey{
			Scope:    queue.ScopePath{L1: s1, L2: s2, L3: s3, L4: s4},
			BucketID: 1,
		}
	}

	nowMS := clk.NowMS()
	// Enqueue 40 distinct L4 functions for whale L1=1 (all individually under MaxEntriesPerScope=4),
	// followed by 2 functions for small tenant L1=2.
	for fn := uint32(1); fn <= 40; fn++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: makePtr(1, fn),
			ItemID:  []byte(fmt.Sprintf("whale-%d", fn)),
			AtMS:    nowMS - 100,
			Payload: []byte("w"),
		}); err != nil {
			t.Fatalf("Enqueue whale %d: %v", fn, err)
		}
	}
	small1 := makePtr(2, 1001)
	small2 := makePtr(2, 1002)
	for i, p := range []queue.PointerKey{small1, small2} {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: p,
			ItemID:  []byte(fmt.Sprintf("small-%d", i)),
			AtMS:    nowMS - 50,
			Payload: []byte("s"),
		}); err != nil {
			t.Fatalf("Enqueue small %d: %v", i, err)
		}
	}

	// Mark hub as DRAM-overflowed with an empty ready set so ProbeOverflowIntoHub
	// runs a single rotating DRAM pass. Without the per-L1 quota in runDRAMScan,
	// whale L1=1's 40 distinct L4s would fill all targetDue=8 slots before reaching L1=2.
	hub.SyncReadyBounded(nil, true, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)
	res, err := tbl.ProbeOverflowIntoHub(hub, nowMS, 0, true)
	if err != nil {
		t.Fatalf("ProbeOverflowIntoHub: %v", err)
	}
	if res.Seeded == 0 {
		t.Fatal("expected ProbeOverflowIntoHub to seed entries")
	}

	hub.mu.Lock()
	_, hasSmall1 := hub.ready[small1]
	_, hasSmall2 := hub.ready[small2]
	whaleCount := hub.l1TotalCount[l1GroupKey{id: makePtr(1, 1).Scope.L1}]
	hub.mu.Unlock()
	if !hasSmall1 && !hasSmall2 {
		t.Fatalf("small tenant L1=2 was crowded out of single rotating DRAM probe (whaleCount=%d, foundDue=%d, seeded=%d)",
			whaleCount, res.FoundDue, res.Seeded)
	}
	if whaleCount > 4 {
		t.Fatalf("whaleCount = %d, exceeds MaxEntriesPerL1=4", whaleCount)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}
}

func TestReadyHub_StrictLevelLocalNoPriorityInversion(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 21, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	makePtr := func(l1, l2, l3, l4 uint32, bucket uint64) queue.PointerKey {
		var s1, s2, s3, s4 [16]byte
		binary.BigEndian.PutUint32(s1[12:], l1)
		binary.BigEndian.PutUint32(s2[12:], l2)
		binary.BigEndian.PutUint32(s3[12:], l3)
		binary.BigEndian.PutUint32(s4[12:], l4)
		return queue.PointerKey{
			Scope:    queue.ScopePath{L1: s1, L2: s2, L3: s3, L4: s4},
			BucketID: bucket,
		}
	}

	// (1) Enterprise (L1=500) + Prod (L2=400) + unset Preview env ->
	// Prod must beat unset Preview 4:1 (80%/20%), NOT invert to 400/(400+500)=44.4%.
	t.Run("EnterpriseProdBeatsUnsetPreview4To1", func(t *testing.T) {
		sc := newScopeControl()
		hub := NewReadyHub(clk, 0, 4)
		defer hub.Close()
		hub.SetPriorityResolvers(sc.ResolvePriority, sc.ResolveScopePriority)

		prodPtr := makePtr(1, 11, 101, 1001, 1)
		unsetPreviewPtr := makePtr(1, 12, 102, 1002, 1)

		sc.ApplySetPriority(queue.ScopeLevelL1, prodPtr.Scope.L1, queue.PointerKey{}, queue.PriorityAccountEnterprise, 1, true)
		sc.ApplySetPriority(queue.ScopeLevelL2, prodPtr.Scope.L2, queue.PointerKey{}, queue.PriorityEnvProduction, 1, true)
		// unsetPreviewPtr.Scope.L2 is intentionally unset.

		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: prodPtr, MinAtMS: nowMS - 10, Count: 1})
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: unsetPreviewPtr, MinAtMS: nowMS - 10, Count: 1})

		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants: %v", err)
		}
		_, k2Prod, _, _ := scopePathKeys(prodPtr.Scope)
		_, k2Prev, _, _ := scopePathKeys(unsetPreviewPtr.Scope)
		hub.mu.Lock()
		wProd := hub.l2Groups[k2Prod].treeWeight
		wPrev := hub.l2Groups[k2Prev].treeWeight
		hub.mu.Unlock()
		if wProd != uint64(queue.PriorityEnvProduction) || wPrev != uint64(queue.DefaultScopePriority) {
			t.Fatalf("L2 weights = (prod=%d, unsetPreview=%d), want (%d, %d)",
				wProd, wPrev, queue.PriorityEnvProduction, queue.DefaultScopePriority)
		}

		prodW, prevW := 0, 0
		for range 12_000 {
			seq := hub.SelectSeq()
			p, _, _, _, ok := hub.SelectNext(nowMS, 0)
			if !ok {
				t.Fatal("SelectNext returned ok=false")
			}
			if seq%queue.EarliestDuePickInterval == 0 {
				continue
			}
			if p == prodPtr {
				prodW++
			} else if p == unsetPreviewPtr {
				prevW++
			}
		}
		gotProd := float64(prodW) / float64(prodW+prevW)
		if math.Abs(gotProd-0.80) > 0.025 {
			t.Fatalf("Enterprise Prod vs unset Preview weighted share = %.4f (prod=%d prev=%d), want ~0.80 (4:1, not inverted to 0.44)",
				gotProd, prodW, prevW)
		}
	})

	// (2) Inside Prod (L2=400), L4 boost (200) must beat unset sibling L4 (100)
	// 2:1 (66.7%/33.3%), NOT get demoted to 200/(200+400)=33.3%.
	t.Run("L4BoostInsideProdBeatsUnsetSibling2To1", func(t *testing.T) {
		sc := newScopeControl()
		hub := NewReadyHub(clk, 0, 4)
		defer hub.Close()
		hub.SetPriorityResolvers(sc.ResolvePriority, sc.ResolveScopePriority)

		boostPtr := makePtr(1, 11, 101, 1001, 1)
		unsetSiblingPtr := makePtr(1, 11, 101, 1002, 1)

		sc.ApplySetPriority(queue.ScopeLevelL1, boostPtr.Scope.L1, queue.PointerKey{}, queue.PriorityAccountEnterprise, 1, true)
		sc.ApplySetPriority(queue.ScopeLevelL2, boostPtr.Scope.L2, queue.PointerKey{}, queue.PriorityEnvProduction, 1, true)
		sc.ApplySetPriority(queue.ScopeLevelL4, boostPtr.Scope.L4, queue.PointerKey{}, 200, 1, true)
		// unsetSiblingPtr.Scope.L4 is intentionally unset.

		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: boostPtr, MinAtMS: nowMS - 10, Count: 1})
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: unsetSiblingPtr, MinAtMS: nowMS - 10, Count: 1})

		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants: %v", err)
		}
		_, _, _, k4Boost := scopePathKeys(boostPtr.Scope)
		_, _, _, k4Sibling := scopePathKeys(unsetSiblingPtr.Scope)
		hub.mu.Lock()
		wBoost := hub.l4Groups[k4Boost].treeWeight
		wSibling := hub.l4Groups[k4Sibling].treeWeight
		hub.mu.Unlock()
		if wBoost != 200 || wSibling != uint64(queue.DefaultScopePriority) {
			t.Fatalf("L4 weights = (boost=%d, unsetSibling=%d), want (200, %d)",
				wBoost, wSibling, queue.DefaultScopePriority)
		}

		boostW, siblingW := 0, 0
		for range 12_000 {
			seq := hub.SelectSeq()
			p, _, _, _, ok := hub.SelectNext(nowMS, 0)
			if !ok {
				t.Fatal("SelectNext returned ok=false")
			}
			if seq%queue.EarliestDuePickInterval == 0 {
				continue
			}
			if p == boostPtr {
				boostW++
			} else if p == unsetSiblingPtr {
				siblingW++
			}
		}
		gotBoost := float64(boostW) / float64(boostW+siblingW)
		if math.Abs(gotBoost-(2.0/3.0)) > 0.025 {
			t.Fatalf("L4 boost (200) vs unset sibling inside Prod (400) share = %.4f (boost=%d sibling=%d), want ~0.6667 (2:1, not demoted to 0.3333)",
				gotBoost, boostW, siblingW)
		}
	})
}

func TestReadyHub_SetAllLimitsPreservesSmallTenants(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 21, 5, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	makePtr := func(l1, l4 uint32, bucket uint64) queue.PointerKey {
		var s1, s2, s3, s4 [16]byte
		binary.BigEndian.PutUint32(s1[12:], l1)
		s2[15] = 1
		s3[15] = 1
		binary.BigEndian.PutUint32(s4[12:], l4)
		return queue.PointerKey{
			Scope:    queue.ScopePath{L1: s1, L2: s2, L3: s3, L4: s4},
			BucketID: bucket,
		}
	}

	// Start unbounded and populate a Whale tenant (20 older entries across 20 distinct L4s)
	// alongside a Small tenant (4 newer entries across 4 distinct L4s).
	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()

	whaleL1 := makePtr(1, 1, 1).Scope.L1
	smallL1 := makePtr(2, 1, 1).Scope.L1

	for fn := uint32(1); fn <= 20; fn++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:    queue.ReadyEventReady,
			Pointer: makePtr(1, fn, 1),
			MinAtMS: nowMS - 1_000 + int64(fn), // older than Small
			Count:   1,
		})
	}
	smallPtrs := make([]queue.PointerKey, 0, 4)
	for fn := uint32(1); fn <= 4; fn++ {
		p := makePtr(2, 100+fn, 1)
		smallPtrs = append(smallPtrs, p)
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:    queue.ReadyEventReady,
			Pointer: p,
			MinAtMS: nowMS - 10 + int64(fn), // newer than Whale
			Count:   1,
		})
	}
	if hub.Len() != 24 {
		t.Fatalf("initial Len = %d, want 24", hub.Len())
	}

	// Atomically tighten to maxEntries=10, maxPerScope=4, maxPerL1=6.
	// Trimming L4 -> L1 -> Global must trim Whale from 20 -> 6 BEFORE global cap runs,
	// leaving total=10 and preserving 100% of Small's 4 newer entries.
	hub.SetAllLimits(10, 4, 6)

	if hub.MaxEntries() != 10 || hub.MaxEntriesPerScope() != 4 || hub.MaxEntriesPerL1() != 6 {
		t.Fatalf("limits = (%d, %d, %d), want (10, 4, 6)",
			hub.MaxEntries(), hub.MaxEntriesPerScope(), hub.MaxEntriesPerL1())
	}
	if hub.Len() != 10 {
		t.Fatalf("Len after SetAllLimits = %d, want 10", hub.Len())
	}
	hub.mu.Lock()
	whaleCount := hub.l1TotalCount[l1GroupKey{id: whaleL1}]
	smallCount := hub.l1TotalCount[l1GroupKey{id: smallL1}]
	for _, p := range smallPtrs {
		if _, ok := hub.ready[p]; !ok {
			hub.mu.Unlock()
			t.Fatalf("Small tenant pointer %+v was evicted by SetAllLimits; whale should have been trimmed first", p)
		}
	}
	hub.mu.Unlock()
	if whaleCount != 6 || smallCount != 4 {
		t.Fatalf("post-SetAllLimits counts = (whale=%d, small=%d), want (6, 4)", whaleCount, smallCount)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after SetAllLimits: %v", err)
	}
}

func TestReadyHub_ZeroBucketIDPointerNoScopeLeakage(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 21, 10, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	sc := newScopeControl()
	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()
	// Bind ONLY the leaf pointer resolver (no ScopePriorityResolver) to exercise
	// ReadyHub.scopeWeightLocked's sentinel fallback path.
	hub.SetPriorityResolver(sc.ResolvePriority)
	ptrBound, scopeBound := hub.HasPriorityResolvers()
	if !ptrBound || scopeBound {
		t.Fatalf("HasPriorityResolvers = (%v, %v), want (true, false)", ptrBound, scopeBound)
	}

	var l4A, l4B [16]byte
	l4A[15] = 1
	l4B[15] = 2

	// Synthetic L1 (L1=L2=L3=zero) with BucketID=0, BucketVer=0, KeyHash=0.
	pZero := queue.PointerKey{Scope: queue.ScopePath{L4: l4A}, BucketID: 0}
	pOther := queue.PointerKey{Scope: queue.ScopePath{L4: l4A}, BucketID: 1}
	pSibling := queue.PointerKey{Scope: queue.ScopePath{L4: l4B}, BucketID: 0}

	// Make pZero the earliestEntry() of l4A so any scopeWeightLocked collision
	// would leak directly into l4A and its synthetic L1 root.
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: pZero, MinAtMS: nowMS - 20, Count: 1})
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: pOther, MinAtMS: nowMS - 10, Count: 1})
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: pSibling, MinAtMS: nowMS - 10, Count: 1})

	// Set a ScopeLevelPointer override of 500 on pZero (BucketID=0).
	sc.ApplySetPriority(queue.ScopeLevelPointer, [16]byte{}, pZero, 500, 1, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelPointer, [16]byte{}, pZero)

	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after zero-BucketID pointer override: %v", err)
	}

	k1A, _, _, k4A := scopePathKeys(pZero.Scope)
	k1B, _, _, _ := scopePathKeys(pSibling.Scope)
	hub.mu.Lock()
	wL4A := hub.l4Groups[k4A].treeWeight
	wL1A := hub.l1Groups[k1A].treeWeight
	wL1B := hub.l1Groups[k1B].treeWeight
	leafZeroW := hub.entryWeightLocked(hub.ready[pZero])
	leafOtherW := hub.entryWeightLocked(hub.ready[pOther])
	hub.mu.Unlock()

	if leafZeroW != 500 || leafOtherW != queue.DefaultScopePriority {
		t.Fatalf("leaf weights = (pZero=%d, pOther=%d), want (500, %d)",
			leafZeroW, leafOtherW, queue.DefaultScopePriority)
	}
	// Zero leakage: l4A unit weight must stay 100 (treeWeight = 100 * 2 = 200),
	// and synthetic l1A must stay 100 (NOT 500).
	wantL4W := uint64(queue.DefaultScopePriority) * 2
	if wL4A != wantL4W {
		t.Fatalf("l4A.treeWeight = %d, want %d (zero-BucketID pointer override leaked to L4)", wL4A, wantL4W)
	}
	if wL1A != uint64(queue.DefaultScopePriority) || wL1B != uint64(queue.DefaultScopePriority) {
		t.Fatalf("synthetic L1 weights = (l1A=%d, l1B=%d), want (%d, %d) (zero-BucketID pointer override leaked to synthetic L1)",
			wL1A, wL1B, queue.DefaultScopePriority, queue.DefaultScopePriority)
	}

	// Verify selection ratios: 50/50 across synthetic L1s (l4A vs l4B), and
	// 500:100 (83.3%/16.7%) between pZero and pOther inside l4A.
	aZeroW, aOtherW, bW := 0, 0, 0
	for range 12_000 {
		seq := hub.SelectSeq()
		p, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok {
			t.Fatal("SelectNext returned ok=false")
		}
		if seq%queue.EarliestDuePickInterval == 0 {
			continue
		}
		switch p {
		case pZero:
			aZeroW++
		case pOther:
			aOtherW++
		case pSibling:
			bW++
		}
	}
	aTotal := aZeroW + aOtherW
	gotL1A := float64(aTotal) / float64(aTotal+bW)
	if math.Abs(gotL1A-0.50) > 0.025 {
		t.Fatalf("synthetic L1 share for l4A = %.4f (a=%d b=%d), want ~0.50 (no pointer->L1 leakage)", gotL1A, aTotal, bW)
	}
	gotZeroInA := float64(aZeroW) / float64(aTotal)
	wantZeroInA := 500.0 / 600.0
	if math.Abs(gotZeroInA-wantZeroInA) > 0.025 {
		t.Fatalf("intra-L4 share for pZero = %.4f (zero=%d other=%d), want ~%.4f", gotZeroInA, aZeroW, aOtherW, wantZeroInA)
	}

	// Clear the pointer override and verify invariants stay clean.
	sc.ApplySetPriority(queue.ScopeLevelPointer, [16]byte{}, pZero, 0, 2, true)
	hub.OnScopePriorityChanged(queue.ScopeLevelPointer, [16]byte{}, pZero)
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after clearing zero-BucketID pointer override: %v", err)
	}
}

func BenchmarkReadyHubSelectNextBurst(b *testing.B) {
	for _, numScopes := range []int{1_000, 10_000, 50_000, 100_000} {
		b.Run(fmt.Sprintf("G=%d", numScopes), func(b *testing.B) {
			baseTime := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
			clk := sim.NewSimClock(baseTime)
			hub := NewReadyHub(clk, 0, 4)
			defer hub.Close()

			nowMS := clk.NowMS()
			dueAt := nowMS + 10_000
			rng := rand.New(rand.NewPCG(0x20261218, uint64(numScopes)))
			for i := range numScopes {
				var l1, l2, l4 [16]byte
				l1[0] = 1
				l2[0] = 2
				binary.BigEndian.PutUint64(l4[:8], rng.Uint64())
				binary.BigEndian.PutUint64(l4[8:], rng.Uint64())
				hub.OnReadyEvent(queue.ReadyEvent{
					Kind:     queue.ReadyEventReady,
					Pointer:  queue.PointerKey{Scope: queue.ScopePath{L1: l1, L2: l2, L4: l4}, BucketID: 1},
					MinAtMS:  dueAt,
					Count:    1,
					Priority: uint16(50 + (i % 200)),
				})
			}
			// Add 1 far-future sentinel so prefixWeight walks the tree on every cutoff jump.
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind:     queue.ReadyEventReady,
				Pointer:  testReadyHubPtrID(0xFFFFFFFF, 1),
				MinAtMS:  dueAt + 1_000_000,
				Count:    1,
				Priority: 100,
			})

			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				// Alternate across the burst boundary (dueAt-1 <-> dueAt) so every
				// due call exercises a fresh burst cutoff transition.
				hub.SelectNext(dueAt-1, 0)
				_, _, _, _, ok := hub.SelectNext(dueAt+int64(i%2), 0)
				if !ok {
					b.Fatal("SelectNext returned ok=false")
				}
			}
		})
	}
}
