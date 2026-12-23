package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func testHierPtr(l1, l2, l3, l4 uint32, bucket uint64) queue.PointerKey {
	var s queue.ScopePath
	if l1 != 0 {
		binary.BigEndian.PutUint32(s.L1[12:], l1)
	}
	if l2 != 0 {
		binary.BigEndian.PutUint32(s.L2[12:], l2)
	}
	if l3 != 0 {
		binary.BigEndian.PutUint32(s.L3[12:], l3)
	}
	if l4 != 0 {
		binary.BigEndian.PutUint32(s.L4[12:], l4)
	}
	return queue.PointerKey{
		Scope:    s,
		BucketID: bucket,
	}
}

func TestReadyHub_L1TenantFairnessWhaleVsSmall(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	// Default L1Cap=1 gives strict 1:1 per-tenant share on the weighted lane even
	// when Tenant 1 has 1,000 due functions and Tenant 2 has 1 due function.
	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()

	for fn := uint32(1); fn <= 1_000; fn++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testHierPtr(1, 1, 1, fn, 1),
			MinAtMS:  nowMS - 10,
			Count:    1,
			Priority: 100,
		})
	}
	smallPtr := testHierPtr(2, 1, 1, 1, 1)
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:     queue.ReadyEventReady,
		Pointer:  smallPtr,
		MinAtMS:  nowMS - 5,
		Count:    1,
		Priority: 100,
	})

	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}

	const totalPicks = 20_000
	whaleWeighted := 0
	smallWeighted := 0
	for range totalPicks {
		seq := hub.SelectSeq()
		ptr, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok {
			t.Fatal("SelectNext returned ok=false")
		}
		if seq%queue.EarliestDuePickInterval == 0 {
			continue
		}
		if ptr == smallPtr {
			smallWeighted++
		} else {
			whaleWeighted++
		}
	}
	smallShare := float64(smallWeighted) / float64(whaleWeighted+smallWeighted)
	if math.Abs(smallShare-0.50) > 0.025 {
		t.Fatalf("L1Cap=1 small-tenant weighted share = %.4f (%d/%d), want ~0.50", smallShare, smallWeighted, whaleWeighted+smallWeighted)
	}
}

func TestReadyHub_ZeroL1UnscopedFallbackIndependentPerL4(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 14, 5, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()

	// Unscoped (L1 == 0) functions must promote L4 as synthetic roots so they
	// remain independent from each other and never collide with a real L1 whose
	// bytes equal their L4.
	realL1 := testHierPtr(42, 1, 1, 1, 1)
	synthL1A := testHierPtr(0, 0, 0, 42, 1) // L4 == 42, L1 == 0 (same bytes as realL1.L1)
	synthL1B := testHierPtr(0, 0, 0, 43, 1)

	for _, p := range []queue.PointerKey{realL1, synthL1A, synthL1B} {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  p,
			MinAtMS:  nowMS,
			Count:    1,
			Priority: 100,
		})
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}

	hits := map[queue.PointerKey]int{}
	weighted := 0
	for range 12_000 {
		seq := hub.SelectSeq()
		p, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok {
			t.Fatal("SelectNext returned ok=false")
		}
		if seq%queue.EarliestDuePickInterval == 0 {
			continue
		}
		hits[p]++
		weighted++
	}
	for _, p := range []queue.PointerKey{realL1, synthL1A, synthL1B} {
		share := float64(hits[p]) / float64(weighted)
		if math.Abs(share-1.0/3.0) > 0.025 {
			t.Fatalf("pointer %+v weighted share = %.4f, want ~0.333", p, share)
		}
	}
}

func TestReadyHub_MaxEntriesPerL1AndDynamicToggle(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 14, 10, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:           clk,
		MaxEntries:      100,
		MaxEntriesPerL1: 5,
	})
	defer hub.Close()

	// Tenant 1 floods 20 functions; per-L1 cap keeps only the 5 earliest.
	for fn := uint32(1); fn <= 20; fn++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testHierPtr(1, 1, 1, fn, 1),
			MinAtMS:  nowMS + int64(fn*10),
			Count:    1,
			Priority: 100,
		})
	}
	// Tenant 2 adds 3 functions — must be admitted unaffected by Tenant 1's cap.
	for fn := uint32(1); fn <= 3; fn++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testHierPtr(2, 1, 1, fn, 1),
			MinAtMS:  nowMS + int64(fn*100),
			Count:    1,
			Priority: 100,
		})
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after L1 cap flood: %v", err)
	}
	if got := hub.Len(); got != 8 {
		t.Fatalf("hub.Len() = %d, want 8 (5 from L1=1 + 3 from L1=2)", got)
	}
	// Verify Tenant 1 retained fn=1..5 (earliest), evicted fn=6..20.
	hub.mu.Lock()
	for fn := uint32(1); fn <= 5; fn++ {
		if _, ok := hub.ready[testHierPtr(1, 1, 1, fn, 1)]; !ok {
			hub.mu.Unlock()
			t.Fatalf("expected Tenant 1 earliest fn=%d to remain resident", fn)
		}
	}
	hub.mu.Unlock()

	// Add a deferred entry to Tenant 2 (within cap=5), then fill Tenant 2 past cap with
	// claimable entries and verify the deferred entry is evicted before claimable ones.
	defPtr := testHierPtr(2, 1, 1, 99, 1)
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:                    queue.ReadyEventReady,
		Pointer:                 defPtr,
		MinAtMS:                 nowMS,
		Count:                   1,
		Priority:                100,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: nowMS + 5_000,
	})
	for fn := uint32(4); fn <= 6; fn++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testHierPtr(2, 1, 1, fn, 1),
			MinAtMS:  nowMS + int64(fn*100),
			Count:    1,
			Priority: 100,
		})
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after deferred eviction: %v", err)
	}
	hub.mu.Lock()
	if _, stillPresent := hub.ready[defPtr]; stillPresent {
		hub.mu.Unlock()
		t.Fatal("expected deferred entry to be evicted before claimable entries at L1 cap")
	}
	hub.mu.Unlock()

	// Dynamically tighten L1 limit to 2, then disable (0), then re-enable (1).
	hub.SetL1Limit(2)
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after SetL1Limit(2): %v", err)
	}
	if got := hub.Len(); got != 4 {
		t.Fatalf("hub.Len() after SetL1Limit(2) = %d, want 4", got)
	}

	hub.SetL1Limit(0)
	for fn := uint32(100); fn < 110; fn++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testHierPtr(1, 1, 1, fn, 1),
			MinAtMS:  nowMS + int64(fn),
			Count:    1,
			Priority: 100,
		})
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after SetL1Limit(0): %v", err)
	}

	hub.SetL1Limit(1)
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after SetL1Limit(1): %v", err)
	}
	if got := hub.Len(); got != 2 {
		t.Fatalf("hub.Len() after SetL1Limit(1) = %d, want 2 (1 per L1)", got)
	}
}

func TestReadyHub_SelectNextForScopeAllLevelsAndIsolation(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 14, 20, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()

	// Tenant 1: Env 10 -> App 100 -> Fn 1000 (due), Fn 1001 (future +5000ms)
	//           Env 11 -> App 110 -> Fn 1100 (due)
	// Tenant 2: Env 20 -> App 200 -> Fn 2000 (due, globally earliest)
	p1_10_100_1000 := testHierPtr(1, 10, 100, 1000, 1)
	p1_10_100_1001 := testHierPtr(1, 10, 100, 1001, 1)
	p1_11_110_1100 := testHierPtr(1, 11, 110, 1100, 1)
	p2_20_200_2000 := testHierPtr(2, 20, 200, 2000, 1)

	add := func(p queue.PointerKey, at int64, prio uint16) {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  p,
			MinAtMS:  at,
			Count:    1,
			Priority: prio,
		})
	}
	add(p1_10_100_1000, nowMS-20, 100)
	add(p1_10_100_1001, nowMS+5_000, 100)
	add(p1_11_110_1100, nowMS-10, 100)
	add(p2_20_200_2000, nowMS-500, 100)

	// L1=1 filter must ONLY return Tenant 1 pointers (never Tenant 2's globally earlier pointer).
	fL1 := queue.ScopeFilter{Level: queue.ScopeLevelL1, ScopeID: p1_10_100_1000.Scope.L1}
	seen := map[queue.PointerKey]int{}
	for range 200 {
		ptr, _, _, _, ok := hub.SelectNextForScope(fL1, nowMS, 0)
		if !ok {
			t.Fatal("SelectNextForScope(L1=1) returned ok=false")
		}
		if ptr.Scope.L1 != p1_10_100_1000.Scope.L1 {
			t.Fatalf("SelectNextForScope(L1=1) leaked pointer from another L1: %+v", ptr)
		}
		seen[ptr]++
	}
	if seen[p1_10_100_1000] == 0 || seen[p1_11_110_1100] == 0 || seen[p1_10_100_1001] != 0 {
		t.Fatalf("unexpected L1=1 selection counts: %+v", seen)
	}

	// L2=10 filter must ONLY return Env 10's due pointer.
	fL2 := queue.ScopeFilter{Level: queue.ScopeLevelL2, ScopeID: p1_10_100_1000.Scope.L2}
	for range 20 {
		ptr, _, _, _, ok := hub.SelectNextForScope(fL2, nowMS, 0)
		if !ok || ptr != p1_10_100_1000 {
			t.Fatalf("SelectNextForScope(L2=10) got (%+v, %v), want %+v", ptr, ok, p1_10_100_1000)
		}
	}

	// L3=110 filter must ONLY return App 110's due pointer.
	fL3 := queue.ScopeFilter{Level: queue.ScopeLevelL3, ScopeID: p1_11_110_1100.Scope.L3}
	ptr, _, _, _, ok := hub.SelectNextForScope(fL3, nowMS, 0)
	if !ok || ptr != p1_11_110_1100 {
		t.Fatalf("SelectNextForScope(L3=110) got (%+v, %v), want %+v", ptr, ok, p1_11_110_1100)
	}

	// L4=1001 is future-only (+5000ms): must return ok=false with exact scoped nextWakeMS,
	// unaffected by Tenant 2's due work or any other tenant's timers.
	fL4Future := queue.ScopeFilter{Level: queue.ScopeLevelL4, ScopeID: p1_10_100_1001.Scope.L4}
	if hub.HasDueWorkForScope(fL4Future, nowMS, 0) {
		t.Fatal("expected HasDueWorkForScope(L4=1001) == false")
	}
	_, _, wakeMS, _, ok := hub.SelectNextForScope(fL4Future, nowMS, 0)
	if ok || wakeMS != nowMS+5_000 {
		t.Fatalf("SelectNextForScope(future L4) got (ok=%v, wake=%d), want (false, %d)", ok, wakeMS, nowMS+5_000)
	}

	// Scoped deferral isolation: flood Tenant 2 with 300 expired deferrals at nowMS-100,
	// and put 1 expired deferral on Tenant 1 at nowMS-1. SelectNextForScope(L1=1) must
	// immediately release Tenant 1's deferral without being blocked by Tenant 2's storm.
	for fn := uint32(3000); fn < 3300; fn++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:                    queue.ReadyEventReady,
			Pointer:                 testHierPtr(2, 20, 200, fn, 1),
			MinAtMS:                 nowMS - 10,
			Count:                   1,
			Priority:                100,
			AwaitingConfirm:         true,
			ProvisionalLeaseUntilMS: nowMS - 100,
		})
	}
	t1Def := testHierPtr(1, 10, 100, 1999, 1)
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:                    queue.ReadyEventReady,
		Pointer:                 t1Def,
		MinAtMS:                 nowMS - 10,
		Count:                   1,
		Priority:                100,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: nowMS - 1,
	})
	fL4Def := queue.ScopeFilter{Level: queue.ScopeLevelL4, ScopeID: t1Def.Scope.L4}
	gotPtr, _, _, _, ok := hub.SelectNextForScope(fL4Def, nowMS, 0)
	if !ok || gotPtr != t1Def {
		t.Fatalf("SelectNextForScope(L4 deferred) got (%+v, %v), want %+v", gotPtr, ok, t1Def)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}
}

func TestReadyHub_WaitForReadyForScopeNoSpuriousCrossTenantWakes(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 14, 30, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()

	t1Ptr := testHierPtr(1, 10, 100, 1000, 1)
	t2Ptr := testHierPtr(2, 20, 200, 2000, 1)
	fT1 := queue.ScopeFilter{Level: queue.ScopeLevelL1, ScopeID: t1Ptr.Scope.L1}
	fT1L4 := queue.ScopeFilter{Level: queue.ScopeLevelL4, ScopeID: t1Ptr.Scope.L4}

	wokeL1 := make(chan error, 1)
	wokeL4 := make(chan error, 1)
	go func() {
		wokeL1 <- hub.WaitForReadyForScope(context.Background(), fT1, nil, nowMS, 0, 0, 5*time.Second)
	}()
	go func() {
		wokeL4 <- hub.WaitForReadyForScope(context.Background(), fT1L4, nil, nowMS, 0, 0, 5*time.Second)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for hub.ScopedWaiterCount() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for scoped waiters (got %d)", hub.ScopedWaiterCount())
		}
		time.Sleep(time.Millisecond)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants with scoped waiters: %v", err)
	}

	// Ready events for Tenant 2 must NOT wake Tenant 1's scoped waiters.
	for b := uint64(1); b <= 20; b++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  testHierPtr(2, 20, 200, 2000, b),
			MinAtMS:  nowMS,
			Count:    1,
			Priority: 100,
		})
	}
	select {
	case err := <-wokeL1:
		t.Fatalf("Tenant 1 L1 waiter spuriously woken by Tenant 2 event: %v", err)
	case err := <-wokeL4:
		t.Fatalf("Tenant 1 L4 waiter spuriously woken by Tenant 2 event: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	if got := hub.ScopedWaiterCount(); got != 2 {
		t.Fatalf("ScopedWaiterCount after unrelated tenant events = %d, want 2", got)
	}

	// Now push a ready event for Tenant 1 (matching both L1 and L4 waiters).
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:     queue.ReadyEventReady,
		Pointer:  t1Ptr,
		MinAtMS:  nowMS,
		Count:    1,
		Priority: 100,
	})
	for _, ch := range []chan error{wokeL1, wokeL4} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("scoped waiter returned error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Tenant 1 scoped waiter to wake")
		}
	}

	// Verify WakeOneIfDueForScope does not wake when not due, and wakes once due.
	t3Ptr := testHierPtr(3, 30, 300, 3000, 1)
	fT3 := queue.ScopeFilter{Level: queue.ScopeLevelL1, ScopeID: t3Ptr.Scope.L1}
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:     queue.ReadyEventReady,
		Pointer:  t3Ptr,
		MinAtMS:  nowMS + 500,
		Count:    1,
		Priority: 100,
	})
	wokeCascade := make(chan error, 1)
	go func() {
		wokeCascade <- hub.WaitForReadyForScope(context.Background(), fT3, nil, nowMS, 0, 0, 5*time.Second)
	}()
	deadline = time.Now().Add(2 * time.Second)
	for hub.ScopedWaiterCount() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for cascade scoped waiter")
		}
		time.Sleep(time.Millisecond)
	}
	hub.WakeOneIfDueForScope(fT3, nowMS, 0, false)
	select {
	case err := <-wokeCascade:
		t.Fatalf("WakeOneIfDueForScope woke waiter before item was due: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	hub.WakeOneIfDueForScope(fT3, nowMS+500, 0, false)
	select {
	case err := <-wokeCascade:
		if err != nil {
			t.Fatalf("cascade scoped waiter returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WakeOneIfDueForScope did not wake parked scoped waiter")
	}
	_ = t2Ptr

	// Close must unblock any remaining scoped waiter with queue.ErrClosed.
	wokeClose := make(chan error, 1)
	go func() {
		fOther := queue.ScopeFilter{Level: queue.ScopeLevelL1, ScopeID: testHierPtr(99, 1, 1, 1, 1).Scope.L1}
		wokeClose <- hub.WaitForReadyForScope(context.Background(), fOther, nil, nowMS, 0, 0, 5*time.Second)
	}()
	deadline = time.Now().Add(2 * time.Second)
	for hub.ScopedWaiterCount() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for close scoped waiter")
		}
		time.Sleep(time.Millisecond)
	}
	hub.Close()
	select {
	case err := <-wokeClose:
		if !errors.Is(err, queue.ErrClosed) {
			t.Fatalf("expected queue.ErrClosed on Close, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not wake parked scoped waiter")
	}
}

func TestReadyHub_DualL4AndL1RotationEvictionNoDanglingRotPrev(t *testing.T) {
	// Regression test for Critical Finding #1: when both MaxEntriesPerScope (L4)
	// and MaxEntriesPerL1 evict distinct entries and l1Victim == l4Victim.rotPrev,
	// rotPrev must advance past l1Victim before insertRotationAfterLocked runs.
	baseTime := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         10,
		MaxEntriesPerScope: 2,
		MaxEntriesPerL1:    1,
	})
	defer hub.Close()

	// Seed v1 (L1=A, L4=shared) then v2 (L1=B, L4=shared) into rotation FIFO: v1 <-> v2.
	v1 := testHierPtr(1, 1, 1, 77, 1)
	v2 := testHierPtr(2, 1, 1, 77, 2)
	eNew := testHierPtr(1, 1, 1, 77, 3)

	hub.SeedOverflowReady([]queue.ReadyEvent{
		{Kind: queue.ReadyEventReady, Pointer: v1, MinAtMS: nowMS - 10, Count: 1, Priority: 100},
		{Kind: queue.ReadyEventReady, Pointer: v2, MinAtMS: nowMS - 5, Count: 1, Priority: 100},
	}, true, nowMS)
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after initial rotation seed: %v", err)
	}

	// Admit eNew (L1=A, L4=shared, earlier minAt): l4Victim=v2 (L1=B), l1Victim=v1 (L1=A, == v2.rotPrev).
	hub.SeedOverflowReady([]queue.ReadyEvent{
		{Kind: queue.ReadyEventReady, Pointer: eNew, MinAtMS: nowMS - 50, Count: 1, Priority: 100},
	}, true, nowMS)
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after dual L4+L1 rotation eviction: %v", err)
	}

	// Also verify with a preceding node v0 in the rotation FIFO: v0 <-> v1 <-> v2.
	hub2 := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         10,
		MaxEntriesPerScope: 2,
		MaxEntriesPerL1:    1,
	})
	defer hub2.Close()
	v0 := testHierPtr(3, 1, 1, 88, 1)
	hub2.SeedOverflowReady([]queue.ReadyEvent{
		{Kind: queue.ReadyEventReady, Pointer: v0, MinAtMS: nowMS - 20, Count: 1, Priority: 100},
		{Kind: queue.ReadyEventReady, Pointer: v1, MinAtMS: nowMS - 10, Count: 1, Priority: 100},
		{Kind: queue.ReadyEventReady, Pointer: v2, MinAtMS: nowMS - 5, Count: 1, Priority: 100},
	}, true, nowMS)
	hub2.SeedOverflowReady([]queue.ReadyEvent{
		{Kind: queue.ReadyEventReady, Pointer: eNew, MinAtMS: nowMS - 50, Count: 1, Priority: 100},
	}, true, nowMS)
	if err := hub2.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants with v0 predecessor: %v", err)
	}
}

func TestReadyHub_UpwardReconcileCompensatingLenAndPriority(t *testing.T) {
	// Regression test for High Finding #2: when inserting or removing an entry
	// simultaneously swaps earliestEntry() at the same minAtMS with a compensating
	// priority (200 * 1 == 100 * 2), L4 treeWeight is unchanged, yet parent tiers
	// (L3, L2, L1, l1Tree) MUST still update their weights from 200 -> 100 (and back).
	baseTime := time.Date(2026, 12, 18, 16, 5, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()

	// Find two buckets in the same L4 with distinct routeHash order.
	pLo := testHierPtr(1, 1, 1, 1, 1)
	pHi := testHierPtr(1, 1, 1, 1, 2)
	if pLo.RouteHash() > pHi.RouteHash() {
		pLo, pHi = pHi, pLo
	}

	// Step 1: insert pHi with prio=200 (L4 len=1, L4=L3=L2=L1 weight=200).
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: pHi, MinAtMS: nowMS, Count: 1, Priority: 200})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants step 1: %v", err)
	}

	// Step 2: insert pLo with same minAtMS and prio=100 (L4 len=2, L4 weight=100*2=200 unchanged,
	// but earliestEntry switched to pLo so L3/L2/L1 must update to 100!).
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: pLo, MinAtMS: nowMS, Count: 1, Priority: 100})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after compensating insert (200*1 == 100*2): %v", err)
	}

	// Step 3: remove pLo (L4 len=1, L4 weight=200*1=200 unchanged, but L3/L2/L1 must revert to 200!).
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: pLo})
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after compensating remove (100*2 == 200*1): %v", err)
	}
}

func TestReadyHub_ScopedWaiterWakesOnDeferralReleaseSeedAndCapReject(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 16, 10, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()

	// 1. Scoped waiter wakes when global SelectNext releases an expired deferral for its scope.
	pA := testHierPtr(1, 10, 100, 1000, 1)
	pB := testHierPtr(2, 20, 200, 2000, 1)
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:                    queue.ReadyEventReady,
		Pointer:                 pA,
		MinAtMS:                 nowMS + 100,
		Count:                   1,
		Priority:                100,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: nowMS + 100,
	})
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:                    queue.ReadyEventReady,
		Pointer:                 pB,
		MinAtMS:                 nowMS + 50,
		Count:                   1,
		Priority:                100,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: nowMS + 100,
	})

	fA := queue.ScopeFilter{Level: queue.ScopeLevelL4, ScopeID: pA.Scope.L4}
	wokeA := make(chan error, 1)
	go func() {
		wokeA <- hub.WaitForReadyForScope(context.Background(), fA, nil, nowMS, 0, 0, 5*time.Second)
	}()
	for hub.ScopedWaiterCount() < 1 {
		time.Sleep(time.Millisecond)
	}
	// Global SelectNext at nowMS+100 releases BOTH pB and pA and returns pB; pA's scoped waiter must wake!
	clk.Advance(100 * time.Millisecond)
	if _, _, _, _, ok := hub.SelectNext(clk.NowMS(), 0); !ok {
		t.Fatal("SelectNext returned ok=false")
	}
	select {
	case err := <-wokeA:
		if err != nil {
			t.Fatalf("scoped waiter after deferral release err=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("scoped waiter did not wake when SelectNext released its expired deferral")
	}

	// 2. Scoped waiter wakes when SeedOverflowReady moves an existing future pointer earlier.
	pFuture := testHierPtr(3, 30, 300, 3000, 1)
	curNow := clk.NowMS()
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:     queue.ReadyEventReady,
		Pointer:  pFuture,
		MinAtMS:  curNow + 60_000,
		Count:    1,
		Priority: 100,
		EventSeq: 1,
	})
	fFuture := queue.ScopeFilter{Level: queue.ScopeLevelL4, ScopeID: pFuture.Scope.L4}
	wokeF := make(chan error, 1)
	go func() {
		wokeF <- hub.WaitForReadyForScope(context.Background(), fFuture, nil, curNow, 0, 0, 5*time.Second)
	}()
	for hub.ScopedWaiterCount() < 1 {
		time.Sleep(time.Millisecond)
	}
	hub.SeedOverflowReady([]queue.ReadyEvent{{
		Kind:     queue.ReadyEventReady,
		Pointer:  pFuture,
		MinAtMS:  curNow,
		Count:    1,
		Priority: 100,
		EventSeq: 2,
	}}, false, curNow)
	select {
	case err := <-wokeF:
		if err != nil {
			t.Fatalf("scoped waiter after SeedOverflowReady earlier update err=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("scoped waiter did not wake when SeedOverflowReady moved existing pointer earlier")
	}
}

func TestReadyHub_ScopeFilterValidationAndIndependentSelectSeqAndDurationOverflow(t *testing.T) {
	// 1. ScopeFilter.Valid rejects zero ScopeID for L1..L3 and accepts L4 (zero or non-zero).
	if (queue.ScopeFilter{Level: queue.ScopeLevelL1}).Valid() {
		t.Fatal("expected L1 with zero ScopeID to be invalid")
	}
	if (queue.ScopeFilter{Level: queue.ScopeLevelL2}).Valid() {
		t.Fatal("expected L2 with zero ScopeID to be invalid")
	}
	if (queue.ScopeFilter{Level: queue.ScopeLevelL3}).Valid() {
		t.Fatal("expected L3 with zero ScopeID to be invalid")
	}
	if !(queue.ScopeFilter{Level: queue.ScopeLevelL4}).Valid() {
		t.Fatal("expected L4 with zero ScopeID to be valid")
	}

	// 2. SelectNextForScope does not advance global SelectSeq (prevents 25/75 phase lock).
	baseTime := time.Date(2026, 12, 18, 16, 15, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()
	hub := NewReadyHub(clk, 0, 4)
	defer hub.Close()

	p := testHierPtr(1, 1, 1, 1, 1)
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: p, MinAtMS: nowMS, Count: 1, Priority: 100})
	beforeSeq := hub.SelectSeq()
	f := queue.ScopeFilter{Level: queue.ScopeLevelL1, ScopeID: p.Scope.L1}
	for range 8 {
		if _, _, _, _, ok := hub.SelectNextForScope(f, nowMS, 0); !ok {
			t.Fatal("SelectNextForScope returned ok=false")
		}
	}
	if got := hub.SelectSeq(); got != beforeSeq {
		t.Fatalf("SelectNextForScope mutated global SelectSeq: got %d, want %d", got, beforeSeq)
	}

	// 3. msDeltaToDuration never overflows to negative / 1ms on far-future wakeAtMS.
	if d := msDeltaToDuration(math.MaxInt64, nowMS); d != time.Duration(math.MaxInt64) {
		t.Fatalf("msDeltaToDuration(MaxInt64, nowMS) = %v, want MaxInt64", d)
	}
	if d := msDeltaToDuration(nowMS-500, nowMS); d != time.Millisecond {
		t.Fatalf("msDeltaToDuration(past, nowMS) = %v, want 1ms", d)
	}
}

func TestReadyHub_RandomizedL1CapTogglePauseAndScopedSelectInvariants(t *testing.T) {
	// Randomized stress test exercising the combination of MaxEntriesPerL1,
	// MaxEntriesPerScope, MaxEntries, SetL1Limit dynamic toggles (0 <-> >0),
	// rotation queue transfers, L1==0 synthetic roots, shared L4 mixed ancestors,
	// L1/L2/L3/L4 pauses, compensating same-minAtMS priorities, and SelectNextForScope.
	baseTime := time.Date(2026, 12, 18, 16, 30, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	nowMS := clk.NowMS()

	sc := newScopeControl()
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:              clk,
		ScopeCap:           4,
		MaxEntries:         40,
		MaxEntriesPerScope: 8,
		MaxEntriesPerL1:    10,
	})
	defer hub.Close()
	hub.SetPriorityResolver(sc.ResolvePriority)

	var pool []queue.PointerKey
	for l1 := uint32(0); l1 <= 4; l1++ { // includes L1 == 0 synthetic roots
		for l2 := uint32(0); l2 <= 2; l2++ {
			for l4 := uint32(0); l4 <= 3; l4++ { // includes L4 == 0 shared across L1s
				for b := uint64(1); b <= 3; b++ {
					pool = append(pool, testHierPtr(l1, l2, 1+(l4%2), l4, b))
				}
			}
		}
	}

	// Deterministic LCG for reproducible SimClock stress testing.
	var seed uint64 = 0xCAFEBABE12345678
	nextN := func(n int) int {
		seed = seed*6364136223846793005 + 1442695040888963407
		return int((seed >> 33) % uint64(n))
	}

	var eventSeq uint64 = 1
	var prioVer uint64 = 1
	for step := range 1_500 {
		op := nextN(100)
		ptr := pool[nextN(len(pool))]
		switch {
		case op < 35:
			// Ready event (mix of same-minAtMS compensating priorities and deferred).
			eventSeq++
			minAt := nowMS + int64((nextN(5)-2)*10)
			prio := uint16(100)
			if nextN(2) == 0 {
				prio = 200
			}
			awaitConf := nextN(5) == 0
			ev := queue.ReadyEvent{
				Kind:                    queue.ReadyEventReady,
				Pointer:                 ptr,
				MinAtMS:                 minAt,
				Count:                   1,
				Priority:                prio,
				EventSeq:                eventSeq,
				AwaitingConfirm:         awaitConf,
				ProvisionalLeaseUntilMS: nowMS + int64(nextN(60)-10),
			}
			if nextN(3) == 0 {
				hub.SeedOverflowReady([]queue.ReadyEvent{ev}, true, nowMS)
			} else {
				hub.OnReadyEvent(ev)
			}
		case op < 48:
			hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: ptr})
		case op < 58:
			hub.SelectNext(nowMS, int64(nextN(20)))
		case op < 70:
			// Scoped select across L1..L4 and verify strict scope isolation.
			lvl := uint8(1 + nextN(4))
			sid := scopeIDAtLevel(ptr.Scope, lvl)
			f := queue.ScopeFilter{Level: lvl, ScopeID: sid}
			if gotPtr, _, _, _, ok := hub.SelectNextForScope(f, nowMS, int64(nextN(20))); ok {
				if !pointerMatchesScope(gotPtr, lvl, sid) {
					t.Fatalf("step %d: SelectNextForScope(lvl=%d id=%x) leaked %+v", step, lvl, sid, gotPtr)
				}
			}
		case op < 78:
			// Dynamic SetL1Limit toggle including 0 -> >0 -> 0.
			limits := []int{0, 1, 4, 10, 0}
			hub.SetL1Limit(limits[nextN(len(limits))])
		case op < 86:
			// Pause / unpause across L1..L4.
			lvl := uint8(1 + nextN(4))
			sid := scopeIDAtLevel(ptr.Scope, lvl)
			eventSeq++
			kind := queue.ReadyEventScopePaused
			if nextN(2) == 0 {
				kind = queue.ReadyEventScopeUnpaused
			}
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind:       kind,
				ScopeLevel: lvl,
				ScopeID:    sid,
				EventSeq:   eventSeq,
			})
		case op < 94:
			// Priority mutation across L1..L4 and Pointer.
			prioVer++
			lvl := uint8(1 + nextN(5))
			newPrio := uint16(50 + nextN(5)*50)
			if lvl == queue.ScopeLevelPointer {
				sc.ApplySetPriority(lvl, [16]byte{}, ptr, newPrio, prioVer, true)
				hub.OnScopePriorityChanged(lvl, [16]byte{}, ptr)
			} else {
				sid := scopeIDAtLevel(ptr.Scope, lvl)
				sc.ApplySetPriority(lvl, sid, queue.PointerKey{}, newPrio, prioVer, true)
				hub.OnScopePriorityChanged(lvl, sid, queue.PointerKey{})
			}
		default:
			clk.Advance(time.Duration(1+nextN(25)) * time.Millisecond)
			nowMS = clk.NowMS()
		}

		if step%10 == 0 || step == 1_499 {
			if err := hub.VerifyInvariants(); err != nil {
				t.Fatalf("step %d: VerifyInvariants failed: %v", step, err)
			}
		}
	}
}
