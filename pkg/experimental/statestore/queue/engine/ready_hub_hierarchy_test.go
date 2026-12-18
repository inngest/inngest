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
