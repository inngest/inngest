package engine

import (
	"context"
	"math/rand/v2"
	"sort"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

func assertParkedIndexInvariants(t *testing.T, p *parkedIndex) {
	t.Helper()
	if len(p.heap) != len(p.byPtr) {
		t.Fatalf("len(heap)=%d != len(byPtr)=%d", len(p.heap), len(p.byPtr))
	}
	for i, e := range p.heap {
		if e.heapIdx != i {
			t.Fatalf("heap[%d].heapIdx = %d, want %d", i, e.heapIdx, i)
		}
		if got := p.byPtr[e.ptr]; got != e {
			t.Fatalf("byPtr[%v] != heap[%d]", e.ptr, i)
		}
		if i > 0 {
			parent := (i - 1) / 2
			if parkedEntryLess(p.heap[i], p.heap[parent]) {
				t.Fatalf("min-heap invariant violated at %d (wake=%d) < parent %d (wake=%d)",
					i, p.heap[i].wakeAtMS, parent, p.heap[parent].wakeAtMS)
			}
		}
	}
	scopeTotal := 0
	for scope, m := range p.byScopeL4 {
		if len(m) == 0 {
			t.Fatalf("empty inner map left in byScopeL4 for scope %x", scope)
		}
		for ptr := range m {
			if ptr.Scope.L4 != scope {
				t.Fatalf("pointer %v indexed under wrong L4 scope %x", ptr, scope)
			}
			if _, ok := p.byPtr[ptr]; !ok {
				t.Fatalf("pointer %v in byScopeL4 missing from byPtr", ptr)
			}
		}
		scopeTotal += len(m)
	}
	if scopeTotal != len(p.byPtr) {
		t.Fatalf("byScopeL4 total=%d != len(byPtr)=%d", scopeTotal, len(p.byPtr))
	}
}

func TestParkedHeap_OrderingAndUpdates(t *testing.T) {
	var idx parkedIndex
	ptrs := make([]queue.PointerKey, 12)
	for i := range ptrs {
		ptrs[i] = makePtr(1, uint64(i%3+1), uint64(i+1))
	}

	// Insert in descending wakeAtMS order.
	for i, ptr := range ptrs {
		idx.Set(ptr, int64(1000-i*50))
		assertParkedIndexInvariants(t, &idx)
	}
	if got := idx.Len(); got != int64(len(ptrs)) {
		t.Fatalf("Len() = %d, want %d", got, len(ptrs))
	}

	// Update-in-place: move an item with latest wakeAtMS to become the earliest.
	idx.Set(ptrs[0], 10)
	assertParkedIndexInvariants(t, &idx)
	if idx.heap[0].ptr != ptrs[0] || idx.heap[0].wakeAtMS != 10 {
		t.Fatalf("expected ptrs[0]@10 at heap root, got %v@%d", idx.heap[0].ptr, idx.heap[0].wakeAtMS)
	}

	// Update-in-place: move root to become the latest.
	idx.Set(ptrs[0], 5000)
	assertParkedIndexInvariants(t, &idx)
	if idx.heap[0].ptr == ptrs[0] {
		t.Fatalf("ptrs[0]@5000 should no longer be at heap root")
	}

	// No-op update with identical wakeAtMS.
	idx.Set(ptrs[5], idx.byPtr[ptrs[5]].wakeAtMS)
	assertParkedIndexInvariants(t, &idx)
	if got := idx.Len(); got != int64(len(ptrs)) {
		t.Fatalf("Len() after updates = %d, want %d", got, len(ptrs))
	}
}

func TestParkedHeap_DeletePositions(t *testing.T) {
	var idx parkedIndex
	if idx.Delete(makePtr(2, 1, 999)) {
		t.Fatal("Delete on empty index returned true")
	}

	const n = 25
	ptrs := make([]queue.PointerKey, n)
	for i := range n {
		ptrs[i] = makePtr(2, uint64(i%4+1), uint64(i+1))
		idx.Set(ptrs[i], int64(100+i*10))
	}
	assertParkedIndexInvariants(t, &idx)

	// Delete head (index 0).
	headPtr := idx.heap[0].ptr
	if !idx.Delete(headPtr) {
		t.Fatal("Delete(head) returned false")
	}
	if idx.Delete(headPtr) {
		t.Fatal("second Delete(head) returned true")
	}
	assertParkedIndexInvariants(t, &idx)

	// Delete tail (last slice element).
	tailPtr := idx.heap[len(idx.heap)-1].ptr
	if !idx.Delete(tailPtr) {
		t.Fatal("Delete(tail) returned false")
	}
	assertParkedIndexInvariants(t, &idx)

	// Delete middle elements (triggering both sift-down and sift-up paths).
	midPtr := idx.heap[len(idx.heap)/2].ptr
	if !idx.Delete(midPtr) {
		t.Fatal("Delete(mid) returned false")
	}
	assertParkedIndexInvariants(t, &idx)

	// Drain remaining elements.
	for len(idx.heap) > 0 {
		target := idx.heap[len(idx.heap)/2].ptr
		if !idx.Delete(target) {
			t.Fatalf("Delete(%v) returned false", target)
		}
		assertParkedIndexInvariants(t, &idx)
	}
	if idx.Len() != 0 {
		t.Fatalf("Len() after draining = %d, want 0", idx.Len())
	}
	if len(idx.byScopeL4) != 0 {
		t.Fatalf("byScopeL4 not empty after draining: %d", len(idx.byScopeL4))
	}
}

func TestParkedHeap_Clear(t *testing.T) {
	w := newL0Wheel(DefaultL0SlotMaxBytes, DefaultMaxParkTTLMS)
	for i := 0; i < 16; i++ {
		w.SetParked(makePtr(3, uint64(i%3+1), uint64(i+1)), int64(100+i))
	}
	if got := w.ParkedCount(); got != 16 {
		t.Fatalf("ParkedCount() = %d, want 16", got)
	}

	w.Clear()
	if got := w.ParkedCount(); got != 0 {
		t.Fatalf("ParkedCount() after Clear = %d, want 0", got)
	}
	if exp := w.CollectExpiredParks(1000); len(exp) != 0 {
		t.Fatalf("CollectExpiredParks after Clear = %d, want 0", len(exp))
	}
	if sc := w.ParkedByGroupScope(makePtr(3, 1, 1).Scope.L4); len(sc) != 0 {
		t.Fatalf("ParkedByGroupScope after Clear = %d, want 0", len(sc))
	}
	assertParkedIndexInvariants(t, &w.parked)

	// Reuse after Clear works cleanly.
	p := makePtr(3, 1, 42)
	w.SetParked(p, 500)
	if got := w.ParkedCount(); got != 1 {
		t.Fatalf("ParkedCount() after reuse = %d, want 1", got)
	}
	assertParkedIndexInvariants(t, &w.parked)
}

func TestParkedHeap_CollectExpiredPureRead(t *testing.T) {
	w := newL0Wheel(DefaultL0SlotMaxBytes, DefaultMaxParkTTLMS)
	for i := 0; i < 20; i++ {
		w.SetParked(makePtr(4, 1, uint64(i+1)), int64(100+i*10))
	}

	// None expired yet.
	if got := w.CollectExpiredParks(99); got != nil {
		t.Fatalf("CollectExpiredParks(99) = %v, want nil", got)
	}

	// 6 entries have wakeAtMS <= 150 (100, 110, 120, 130, 140, 150).
	first := w.CollectExpiredParks(150)
	second := w.CollectExpiredParks(150)
	if len(first) != 6 || len(second) != 6 {
		t.Fatalf("len(first)=%d len(second)=%d, want 6", len(first), len(second))
	}
	if w.ParkedCount() != 20 {
		t.Fatalf("CollectExpiredParks mutated ParkedCount: got %d, want 20", w.ParkedCount())
	}

	set1 := make(map[queue.PointerKey]struct{}, len(first))
	for _, p := range first {
		set1[p] = struct{}{}
	}
	for _, p := range second {
		if _, ok := set1[p]; !ok {
			t.Fatalf("second CollectExpiredParks returned pointer %v missing from first", p)
		}
	}
	assertParkedIndexInvariants(t, &w.parked)
}

func TestParkedHeap_CollectExpiredLimitEarliest(t *testing.T) {
	w := newL0Wheel(DefaultL0SlotMaxBytes, DefaultMaxParkTTLMS)

	// Insert 100 pointers with scrambled wake times: 0..99 -> wakeAt = 1000 + wake*5.
	type pair struct {
		ptr  queue.PointerKey
		wake int64
	}
	items := make([]pair, 100)
	for i := range items {
		items[i] = pair{
			ptr:  makePtr(5, uint64(i%5+1), uint64(i+1)),
			wake: 1000 + int64(i)*5,
		}
	}
	rng := rand.New(rand.NewPCG(42, 7))
	shuffled := append([]pair(nil), items...)
	rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
	for _, it := range shuffled {
		w.SetParked(it.ptr, it.wake)
	}
	assertParkedIndexInvariants(t, &w.parked)

	// nowMS = 1245 expires items[0..49] (50 items).
	const nowMS int64 = 1245

	for _, limit := range []int{1, 5, 17, 50, 80} {
		wantN := min(limit, 50)
		got1 := w.CollectExpiredParksLimit(nowMS, limit)
		got2 := w.CollectExpiredParksLimit(nowMS, limit)
		if len(got1) != wantN || len(got2) != wantN {
			t.Fatalf("limit=%d: len(got1)=%d len(got2)=%d, want %d", limit, len(got1), len(got2), wantN)
		}
		for i := range wantN {
			if got1[i] != items[i].ptr {
				t.Fatalf("limit=%d: got1[%d]=%v, want earliest %v (wake=%d)", limit, i, got1[i], items[i].ptr, items[i].wake)
			}
			if got2[i] != got1[i] {
				t.Fatalf("limit=%d: second pure read differed at [%d]", limit, i)
			}
		}
		if w.ParkedCount() != 100 {
			t.Fatalf("limit=%d: CollectExpiredParksLimit mutated count to %d", limit, w.ParkedCount())
		}
		assertParkedIndexInvariants(t, &w.parked)
	}

	// Non-positive limit returns all 50 expired pointers.
	all := w.CollectExpiredParksLimit(nowMS, 0)
	if len(all) != 50 {
		t.Fatalf("limit=0: got %d expired, want 50", len(all))
	}
	neg := w.CollectExpiredParksLimit(nowMS, -3)
	if len(neg) != 50 {
		t.Fatalf("limit=-3: got %d expired, want 50", len(neg))
	}
}

func TestParkedHeap_CollectExpiredNoneDueZeroAllocs(t *testing.T) {
	var idx parkedIndex
	const nowMS int64 = 1_700_000_000_000
	for i := uint64(1); i <= 1000; i++ {
		idx.Set(makePtr(6, i%16+1, i), nowMS+1_000+int64(i))
	}

	// Test parkedIndex directly so -tags lockrank mutex instrumentation does not
	// distort the allocation count.
	allocsBounded := testing.AllocsPerRun(100, func() {
		if got := idx.CollectExpired(nowMS, 4096); got != nil {
			t.Fatalf("expected nil, got %d", len(got))
		}
	})
	if allocsBounded != 0 {
		t.Fatalf("idle CollectExpired(bounded) allocs = %.1f, want 0", allocsBounded)
	}
	allocsUnbounded := testing.AllocsPerRun(100, func() {
		if got := idx.CollectExpired(nowMS, 0); got != nil {
			t.Fatalf("expected nil, got %d", len(got))
		}
	})
	if allocsUnbounded != 0 {
		t.Fatalf("idle CollectExpired(unbounded) allocs = %.1f, want 0", allocsUnbounded)
	}
}

func TestParkedHeap_ByGroupScope(t *testing.T) {
	w := newL0Wheel(DefaultL0SlotMaxBytes, DefaultMaxParkTTLMS)
	scopeA := makeScopedPtr(1, 2, 3, 0xAA, 1, 1).Scope.L4
	scopeB := makeScopedPtr(1, 2, 3, 0xBB, 1, 1).Scope.L4
	scopeEmpty := makeScopedPtr(1, 2, 3, 0xCC, 1, 1).Scope.L4

	// Empty lookup returns nil.
	if got := w.ParkedByGroupScope(scopeEmpty); got != nil {
		t.Fatalf("empty ParkedByGroupScope = %v, want nil", got)
	}

	// Single pointer in scopeA.
	pA1 := makeScopedPtr(1, 2, 3, 0xAA, 1, 1)
	w.SetParked(pA1, 100)
	gotA := w.ParkedByGroupScope(scopeA)
	if len(gotA) != 1 || gotA[0] != pA1 {
		t.Fatalf("single ParkedByGroupScope(A) = %v, want [%v]", gotA, pA1)
	}

	// Multi-pointer in scopeA + separate pointer in scopeB.
	pA2 := makeScopedPtr(1, 2, 3, 0xAA, 2, 2)
	pA3 := makeScopedPtr(1, 2, 3, 0xAA, 3, 3)
	pB1 := makeScopedPtr(1, 2, 3, 0xBB, 1, 1)
	w.SetParked(pA2, 200)
	w.SetParked(pA3, 300)
	w.SetParked(pB1, 150)

	gotA = w.ParkedByGroupScope(scopeA)
	if len(gotA) != 3 {
		t.Fatalf("multi ParkedByGroupScope(A) len = %d, want 3", len(gotA))
	}
	gotB := w.ParkedByGroupScope(scopeB)
	if len(gotB) != 1 || gotB[0] != pB1 {
		t.Fatalf("ParkedByGroupScope(B) = %v, want [%v]", gotB, pB1)
	}

	// Deleting one pointer in scopeA leaves the other two.
	if !w.ClearParked(pA2) {
		t.Fatal("ClearParked(pA2) returned false")
	}
	gotA = w.ParkedByGroupScope(scopeA)
	if len(gotA) != 2 {
		t.Fatalf("after deleting pA2, ParkedByGroupScope(A) len = %d, want 2", len(gotA))
	}

	// Deleting remaining pointers in scopeA removes the inner scope map completely.
	w.ClearParked(pA1)
	w.ClearParked(pA3)
	if got := w.ParkedByGroupScope(scopeA); got != nil {
		t.Fatalf("after draining scopeA, ParkedByGroupScope(A) = %v, want nil", got)
	}
	if _, exists := w.parked.byScopeL4[scopeA]; exists {
		t.Fatal("empty inner scope map for scopeA was not deleted")
	}
	assertParkedIndexInvariants(t, &w.parked)
}

func TestParkedHeap_RandomizedInvariants(t *testing.T) {
	var idx parkedIndex
	ref := make(map[queue.PointerKey]int64)
	rng := rand.New(rand.NewPCG(12345, 67890))

	ptrs := make([]queue.PointerKey, 64)
	for i := range ptrs {
		ptrs[i] = makeScopedPtr(1, 2, 3, byte(i%8), uint64(i+1), uint64(i+1))
	}

	for step := 0; step < 500; step++ {
		ptr := ptrs[rng.IntN(len(ptrs))]
		switch rng.IntN(10) {
		case 0, 1, 2, 3, 4:
			wake := int64(rng.IntN(50))
			idx.Set(ptr, wake)
			ref[ptr] = wake
		case 5, 6, 7:
			got := idx.Delete(ptr)
			_, want := ref[ptr]
			delete(ref, ptr)
			if got != want {
				t.Fatalf("step %d: Delete=%v want %v", step, got, want)
			}
		case 8:
			nowMS := int64(rng.IntN(55))
			limit := rng.IntN(15)
			got := idx.CollectExpired(nowMS, limit)

			var expected []*parkedEntry
			for p, w := range ref {
				if w <= nowMS {
					expected = append(expected, &parkedEntry{ptr: p, routeHash: p.RouteHash(), wakeAtMS: w})
				}
			}
			sort.Slice(expected, func(i, j int) bool {
				return parkedEntryLess(expected[i], expected[j])
			})
			if limit > 0 {
				wantN := min(limit, len(expected))
				if len(got) != wantN {
					t.Fatalf("step %d: CollectExpired(now=%d, limit=%d) len=%d want %d", step, nowMS, limit, len(got), wantN)
				}
				for i := range wantN {
					if got[i] != expected[i].ptr {
						t.Fatalf("step %d: got[%d]=%v want %v", step, i, got[i], expected[i].ptr)
					}
				}
			} else {
				if len(got) != len(expected) {
					t.Fatalf("step %d: CollectExpired(now=%d, limit=0) len=%d want %d", step, nowMS, len(got), len(expected))
				}
			}
		case 9:
			scope := ptr.Scope.L4
			got := idx.ByGroupScope(scope)
			wantCount := 0
			for p := range ref {
				if p.Scope.L4 == scope {
					wantCount++
				}
			}
			if len(got) != wantCount {
				t.Fatalf("step %d: ByGroupScope len=%d want %d", step, len(got), wantCount)
			}
		}
		assertParkedIndexInvariants(t, &idx)
	}
}

func TestParked_TableUnparkExpiredLimit(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	const totalParked = 100
	const perCallLimit = 30
	now := clk.NowMS()

	// Park 100 pointers with distinct staggered wake times so earliest-first
	// ordering across bounded UnparkExpiredLimit calls can be verified.
	ptrs := make([]queue.PointerKey, totalParked)
	for i := 0; i < totalParked; i++ {
		ptr := makePtr(77, uint64(i/10+1), uint64(i+1))
		ptrs[i] = ptr
		if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{
			Pointer:  ptr,
			WakeAtMS: now + 1000 + int64(i)*10,
		}); err != nil {
			t.Fatalf("ParkBucket %d: %v", i, err)
		}
	}
	if got := tbl.Stats().ParkedPointerCount; got != totalParked {
		t.Fatalf("ParkedPointerCount = %d, want %d", got, totalParked)
	}

	// Advance past all wake times.
	clk.Advance(5 * time.Second)
	nowMS := clk.NowMS()

	// Verify pure-read Table.CollectExpiredParksLimit returns earliest 10.
	preview := tbl.CollectExpiredParksLimit(nowMS, 10)
	if len(preview) != 10 {
		t.Fatalf("CollectExpiredParksLimit(10) len = %d, want 10", len(preview))
	}
	for i := range 10 {
		if preview[i] != ptrs[i] {
			t.Fatalf("preview[%d] = %v, want earliest %v", i, preview[i], ptrs[i])
		}
	}

	// Drain in bounded calls of 30 until empty: 30 + 30 + 30 + 10 = 100.
	wantPerCall := []int{30, 30, 30, 10, 0}
	totalUnparked := 0
	for callIdx, want := range wantPerCall {
		lsnBefore := log.LastLSN()
		n, err := tbl.UnparkExpiredLimit(ctx, nowMS, perCallLimit)
		if err != nil {
			t.Fatalf("call %d UnparkExpiredLimit: %v", callIdx, err)
		}
		if n != want {
			t.Fatalf("call %d UnparkExpiredLimit = %d, want %d", callIdx, n, want)
		}
		totalUnparked += n

		gotWALRecs := log.LastLSN() - lsnBefore
		wantWALRecs := uint64(0)
		if want > 0 {
			wantWALRecs = 1
		}
		if gotWALRecs != wantWALRecs {
			t.Fatalf("call %d staged %d WAL records, want %d", callIdx, gotWALRecs, wantWALRecs)
		}

		wantRem := int64(totalParked - totalUnparked)
		if gotRem := tbl.Stats().ParkedPointerCount; gotRem != wantRem {
			t.Fatalf("call %d ParkedPointerCount = %d, want %d", callIdx, gotRem, wantRem)
		}
		// Remaining earliest pointer should be ptrs[totalUnparked] if any remain.
		if wantRem > 0 {
			next := tbl.CollectExpiredParksLimit(nowMS, 1)
			if len(next) != 1 || next[0] != ptrs[totalUnparked] {
				t.Fatalf("call %d next earliest parked = %v, want %v", callIdx, next, ptrs[totalUnparked])
			}
		}
	}
	if rem := tbl.CollectExpiredParks(nowMS); len(rem) != 0 {
		t.Fatalf("CollectExpiredParks after drain = %d, want 0", len(rem))
	}
}
