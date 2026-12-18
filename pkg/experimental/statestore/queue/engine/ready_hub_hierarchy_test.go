package engine

import (
	"encoding/binary"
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
