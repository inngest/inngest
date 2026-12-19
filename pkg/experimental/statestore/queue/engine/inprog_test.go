package engine

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// verifyInvariants checks exact bijective equivalence between byID, expHeap,
// and byPtrHead, heap ordering, doubly-linked list symmetry, cycle freedom,
// bucket-key matching, and absence of empty head buckets.
func (s *inProgStore) verifyInvariants() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.expHeap) != len(s.byID) {
		return fmt.Errorf("expHeap len %d != byID len %d", len(s.expHeap), len(s.byID))
	}

	for i, e := range s.expHeap {
		if e == nil {
			return fmt.Errorf("expHeap[%d] is nil", i)
		}
		if e.heapIdx != i {
			return fmt.Errorf("expHeap[%d] has heapIdx=%d", i, e.heapIdx)
		}
		if got, ok := s.byID[e.ItemIDHash]; !ok || got != e {
			return fmt.Errorf("expHeap[%d] item %s missing or mismatched in byID", i, e.ItemIDHash)
		}
		if i > 0 {
			p := (i - 1) / 2
			if inProgHeapLess(e, s.expHeap[p]) {
				return fmt.Errorf("heap property violated at child=%d (exp=%d) < parent=%d (exp=%d)",
					i, e.LeaseExpiresAtMS, p, s.expHeap[p].LeaseExpiresAtMS)
			}
		}
	}

	for id, e := range s.byID {
		if e == nil {
			return fmt.Errorf("byID[%s] is nil", id)
		}
		if e.ItemIDHash != id {
			return fmt.Errorf("byID key %s != entry.ItemIDHash %s", id, e.ItemIDHash)
		}
		if e.heapIdx < 0 || e.heapIdx >= len(s.expHeap) || s.expHeap[e.heapIdx] != e {
			return fmt.Errorf("byID[%s] has invalid heapIdx=%d", id, e.heapIdx)
		}
	}

	seen := make(map[*InProgEntry]struct{}, len(s.byID))
	totalListNodes := 0
	for ptr, head := range s.byPtrHead {
		if head == nil {
			return fmt.Errorf("byPtrHead[%+v] has nil head entry", ptr)
		}
		if head.ptrPrev != nil {
			return fmt.Errorf("byPtrHead[%+v] head %s has non-nil ptrPrev", ptr, head.ItemIDHash)
		}
		var prev *InProgEntry
		for cur := head; cur != nil; cur = cur.ptrNext {
			totalListNodes++
			if totalListNodes > len(s.byID) {
				return fmt.Errorf("cycle or extra nodes detected in byPtrHead[%+v]", ptr)
			}
			if _, dup := seen[cur]; dup {
				return fmt.Errorf("entry %s appears multiple times in byPtrHead", cur.ItemIDHash)
			}
			seen[cur] = struct{}{}
			if cur.Pointer != ptr {
				return fmt.Errorf("entry %s in bucket %+v has Pointer=%+v", cur.ItemIDHash, ptr, cur.Pointer)
			}
			if cur.ptrPrev != prev {
				return fmt.Errorf("entry %s in bucket %+v has broken ptrPrev symmetry", cur.ItemIDHash, ptr)
			}
			if got, ok := s.byID[cur.ItemIDHash]; !ok || got != cur {
				return fmt.Errorf("entry %s in byPtrHead[%+v] missing or mismatched in byID", cur.ItemIDHash, ptr)
			}
			prev = cur
		}
	}

	if totalListNodes != len(s.byID) {
		return fmt.Errorf("byPtrHead total nodes %d != byID len %d", totalListNodes, len(s.byID))
	}
	return nil
}

func makeTestPtr(id uint64) queue.PointerKey {
	return queue.PointerKey{
		BucketVer: 1,
		BucketID:  id,
		KeyHash:   id * 0x9e3779b97f4a7c15,
	}
}

func makeTestItemKey(id uint64) queue.ItemKey {
	var k queue.ItemKey
	binary.BigEndian.PutUint64(k[0:8], id)
	binary.BigEndian.PutUint64(k[8:16], ^id)
	return k
}

func makeTestEntry(ptrID, itemID uint64, expMS int64, _ bool) *InProgEntry {
	return &InProgEntry{
		Pointer:          makeTestPtr(ptrID),
		ItemIDHash:       makeTestItemKey(itemID),
		LeaseToken:       itemID + 1000,
		LeaseVersion:     1,
		LeaseExpiresAtMS: expMS,
		heapIdx:          -1,
	}
}

func assertDetached(t *testing.T, e *InProgEntry) {
	t.Helper()
	if e.ptrPrev != nil || e.ptrNext != nil || e.heapIdx != -1 {
		t.Fatalf("removed entry %s not detached: ptrPrev=%p ptrNext=%p heapIdx=%d",
			e.ItemIDHash, e.ptrPrev, e.ptrNext, e.heapIdx)
	}
}

func assertInvariants(t *testing.T, s *inProgStore) {
	t.Helper()
	if err := s.verifyInvariants(); err != nil {
		t.Fatalf("inProgStore invariant violation: %v", err)
	}
}

func TestInProgByPtrInsertRemove(t *testing.T) {
	s := newInProgStore()
	assertInvariants(t, s)

	// Single-entry insert and remove.
	e1 := makeTestEntry(1, 1, 1000, true)
	if prev := s.Put(e1); prev != nil {
		t.Fatalf("expected nil prev, got %+v", prev)
	}
	assertInvariants(t, s)

	// Value copies must never leak intrusive list pointers.
	if cp, ok := s.Get(e1.ItemIDHash); !ok || cp.ptrPrev != nil || cp.ptrNext != nil {
		t.Fatalf("Get copy invalid: ok=%v ptrPrev=%p ptrNext=%p", ok, cp.ptrPrev, cp.ptrNext)
	}

	rem, found, matched := s.Remove(e1.ItemIDHash, e1.LeaseToken, true)
	if !found || !matched || rem != e1 {
		t.Fatalf("Remove single failed: found=%v matched=%v rem=%p", found, matched, rem)
	}
	assertDetached(t, rem)
	assertInvariants(t, s)
	if len(s.byPtrHead) != 0 {
		t.Fatalf("expected empty byPtrHead after removing sole entry, got %d", len(s.byPtrHead))
	}

	// Re-inserting a previously removed entry must work cleanly.
	s.Put(rem)
	assertInvariants(t, s)
	rem, _, _ = s.Remove(rem.ItemIDHash, 0, false)
	assertDetached(t, rem)
	assertInvariants(t, s)

	// Multi-entry insert/remove: head, middle, tail across multiple pointers.
	// List order on ptr 10 after inserting a, b, c, d is: d <-> c <-> b <-> a.
	a := makeTestEntry(10, 101, 2000, false)
	b := makeTestEntry(10, 102, 1500, true)
	c := makeTestEntry(10, 103, 2500, false)
	d := makeTestEntry(10, 104, 1800, true)
	other1 := makeTestEntry(20, 201, 1200, true)
	other2 := makeTestEntry(20, 202, 3000, false)

	for _, e := range []*InProgEntry{a, b, c, d, other1, other2} {
		s.Put(e)
		assertInvariants(t, s)
	}

	// Verify Snapshot and WithEntry/Validate copies clear intrusive pointers.
	for _, cp := range s.Snapshot() {
		if cp.ptrPrev != nil || cp.ptrNext != nil {
			t.Fatalf("Snapshot copy leaked intrusive pointers for %s", cp.ItemIDHash)
		}
	}
	s.WithEntry(b.ItemIDHash, func(cp InProgEntry) {
		if cp.ptrPrev != nil || cp.ptrNext != nil {
			t.Fatalf("WithEntry copy leaked intrusive pointers")
		}
	})
	if cp, ok := s.Validate(c.ItemIDHash, c.LeaseToken); !ok || cp.ptrPrev != nil || cp.ptrNext != nil {
		t.Fatalf("Validate copy leaked intrusive pointers")
	}

	// Token mismatch must be a no-op.
	if rem, found, matched := s.Remove(b.ItemIDHash, b.LeaseToken+1, true); rem != nil || !found || matched {
		t.Fatalf("expected token mismatch, got rem=%p found=%v matched=%v", rem, found, matched)
	}
	assertInvariants(t, s)

	// Remove middle (b).
	rem, found, matched = s.Remove(b.ItemIDHash, b.LeaseToken, true)
	if !found || !matched || rem != b {
		t.Fatalf("remove middle failed")
	}
	assertDetached(t, rem)
	assertInvariants(t, s)

	// Remove head (d).
	rem, found, matched = s.Remove(d.ItemIDHash, d.LeaseToken, true)
	if !found || !matched || rem != d {
		t.Fatalf("remove head failed")
	}
	assertDetached(t, rem)
	assertInvariants(t, s)

	// Remove tail (a).
	rem, found, matched = s.Remove(a.ItemIDHash, a.LeaseToken, true)
	if !found || !matched || rem != a {
		t.Fatalf("remove tail failed")
	}
	assertDetached(t, rem)
	assertInvariants(t, s)

	// Remove last remaining node on ptr 10 (c).
	rem, found, matched = s.Remove(c.ItemIDHash, c.LeaseToken, true)
	if !found || !matched || rem != c {
		t.Fatalf("remove last failed")
	}
	assertDetached(t, rem)
	assertInvariants(t, s)

	if _, ok := s.byPtrHead[makeTestPtr(10)]; ok {
		t.Fatalf("ptr 10 bucket should be deleted once empty")
	}
	if s.Len() != 2 {
		t.Fatalf("expected 2 entries left on ptr 20, got %d", s.Len())
	}
}

func TestInProgPutOverwrite(t *testing.T) {
	s := newInProgStore()

	e1 := makeTestEntry(1, 10, 1000, true)
	e2 := makeTestEntry(1, 11, 2000, false)
	s.Put(e1)
	s.Put(e2)
	assertInvariants(t, s)

	// Overwrite existing ItemIDHash on the SAME pointer.
	e1Same := makeTestEntry(1, 10, 3000, false)
	prev := s.Put(e1Same)
	if prev != e1 {
		t.Fatalf("expected prev=%p, got %p", e1, prev)
	}
	assertDetached(t, prev)
	assertInvariants(t, s)

	// Overwrite existing ItemIDHash on a DIFFERENT pointer.
	e1Diff := makeTestEntry(2, 10, 4000, true)
	prev = s.Put(e1Diff)
	if prev != e1Same {
		t.Fatalf("expected prev=%p, got %p", e1Same, prev)
	}
	assertDetached(t, prev)
	assertInvariants(t, s)

	// Overwrite sole entry on ptr 2 with a different pointer (ptr 3),
	// verifying ptr 2 bucket is deleted.
	e1Move := makeTestEntry(3, 10, 5000, true)
	prev = s.Put(e1Move)
	if prev != e1Diff {
		t.Fatalf("expected prev=%p, got %p", e1Diff, prev)
	}
	assertDetached(t, prev)
	assertInvariants(t, s)
	if _, ok := s.byPtrHead[makeTestPtr(2)]; ok {
		t.Fatalf("expected ptr 2 bucket to be deleted after overwrite moved item to ptr 3")
	}

	// Re-putting the exact same *InProgEntry pointer must stay valid.
	e1Move.LeaseExpiresAtMS = 6000
	prev = s.Put(e1Move)
	if prev != e1Move {
		t.Fatalf("expected prev=%p, got %p", e1Move, prev)
	}
	assertInvariants(t, s)
}

func TestInProgMutate(t *testing.T) {
	s := newInProgStore()
	e1 := makeTestEntry(1, 10, 1000, true)
	e2 := makeTestEntry(1, 11, 2000, false)
	s.Put(e1)
	s.Put(e2)

	// Mutate non-pointer fields.
	ok := s.Mutate(e1.ItemIDHash, func(e *InProgEntry) {
		e.Attempt = 3
		e.LastMutLSN = 99
	})
	if !ok {
		t.Fatalf("expected Mutate to return true")
	}
	assertInvariants(t, s)

	// Mutate Pointer field (defensive relink).
	ok = s.Mutate(e1.ItemIDHash, func(e *InProgEntry) {
		e.Pointer = makeTestPtr(99)
	})
	if !ok {
		t.Fatalf("expected Mutate to return true")
	}
	assertInvariants(t, s)

	if removed := s.RemoveByPointer(makeTestPtr(1)); len(removed) != 1 || removed[0] != e2 {
		t.Fatalf("expected 1 remaining entry (e2) on ptr 1 after pointer mutation, got %+v", removed)
	}
	if removed := s.RemoveByPointer(makeTestPtr(99)); len(removed) != 1 || removed[0].LeaseExpiresAtMS != 1000 {
		t.Fatalf("expected 1 entry (exp=1000) on ptr 99 after pointer mutation, got %+v", removed)
	}
}

func TestInProgRemoveByPointer(t *testing.T) {
	s := newInProgStore()

	// Non-existent pointer returns nil.
	if removed := s.RemoveByPointer(makeTestPtr(999)); removed != nil {
		t.Fatalf("expected nil for missing pointer, got %d entries", len(removed))
	}

	// Single lease on target pointer.
	single := makeTestEntry(5, 1, 1000, true)
	s.Put(single)
	removed := s.RemoveByPointer(makeTestPtr(5))
	if len(removed) != 1 || removed[0] != single {
		t.Fatalf("expected 1 removed entry, got %d", len(removed))
	}
	assertDetached(t, removed[0])
	assertInvariants(t, s)

	// Many leases on target pointer mixed with thousands of other pointers' leases.
	const noiseCount = 3000
	const targetCount = 25
	targetPtr := makeTestPtr(42)

	wantTarget := make(map[queue.ItemKey]struct{}, targetCount)
	var nextItem uint64 = 10
	for i := 0; i < noiseCount; i++ {
		ptrID := uint64(100 + i%500)
		s.Put(makeTestEntry(ptrID, nextItem, int64(1000+i), i%2 == 0))
		nextItem++
	}
	for i := 0; i < targetCount; i++ {
		e := makeTestEntry(42, nextItem, int64(5000+i*10), i%3 == 0)
		wantTarget[e.ItemIDHash] = struct{}{}
		s.Put(e)
		nextItem++
	}
	assertInvariants(t, s)

	removed = s.RemoveByPointer(targetPtr)
	if len(removed) != targetCount {
		t.Fatalf("RemoveByPointer returned %d entries, want %d", len(removed), targetCount)
	}
	for _, e := range removed {
		assertDetached(t, e)
		if e.Pointer != targetPtr {
			t.Fatalf("removed entry has wrong pointer %+v", e.Pointer)
		}
		if _, ok := wantTarget[e.ItemIDHash]; !ok {
			t.Fatalf("unexpected removed item %s", e.ItemIDHash)
		}
		delete(wantTarget, e.ItemIDHash)
	}
	if len(wantTarget) != 0 {
		t.Fatalf("missing %d target items from RemoveByPointer", len(wantTarget))
	}
	if s.Len() != noiseCount {
		t.Fatalf("expected %d remaining entries, got %d", noiseCount, s.Len())
	}
	assertInvariants(t, s)

	// Calling RemoveByPointer again is a no-op.
	if again := s.RemoveByPointer(targetPtr); len(again) != 0 {
		t.Fatalf("expected 0 entries on repeat RemoveByPointer, got %d", len(again))
	}
}

func TestInProgRemoveMatching(t *testing.T) {
	s := newInProgStore()

	// Ptr 1 has 4 entries (two with Flags=1, two with Flags=0).
	// Ptr 2 has 2 entries (both Flags=1).
	// Ptr 3 has 2 entries (both Flags=0).
	mark := func(e *InProgEntry, flag uint16) *InProgEntry {
		e.Flags = flag
		return e
	}
	s.Put(mark(makeTestEntry(1, 1, 1000, false), 1))
	s.Put(mark(makeTestEntry(1, 2, 1100, false), 0))
	s.Put(mark(makeTestEntry(1, 3, 1200, false), 1))
	s.Put(mark(makeTestEntry(1, 4, 1300, false), 0))
	s.Put(mark(makeTestEntry(2, 5, 1400, false), 1))
	s.Put(mark(makeTestEntry(2, 6, 1500, false), 1))
	s.Put(mark(makeTestEntry(3, 7, 1600, false), 0))
	s.Put(mark(makeTestEntry(3, 8, 1700, false), 0))
	assertInvariants(t, s)

	// Partial removal on ptr 1 + full removal on ptr 2 + zero removal on ptr 3.
	removed := s.RemoveMatching(func(e *InProgEntry) bool {
		return e.Flags == 1
	})
	if len(removed) != 4 {
		t.Fatalf("expected 4 removed flagged entries, got %d", len(removed))
	}
	for _, e := range removed {
		assertDetached(t, e)
		if e.Flags != 1 {
			t.Fatalf("removed unflagged entry %s", e.ItemIDHash)
		}
	}
	assertInvariants(t, s)
	if _, ok := s.byPtrHead[makeTestPtr(2)]; ok {
		t.Fatalf("ptr 2 bucket should be removed after full removal")
	}
	if s.Len() != 4 {
		t.Fatalf("expected 4 remaining entries, got %d", s.Len())
	}

	// Zero matches leaves state untouched.
	if none := s.RemoveMatching(func(e *InProgEntry) bool { return e.Flags == 1 }); len(none) != 0 {
		t.Fatalf("expected 0 removed entries, got %d", len(none))
	}
	assertInvariants(t, s)
}

func TestInProgExtendAndRemove(t *testing.T) {
	s := newInProgStore()
	ptr1 := makeTestPtr(1)

	e1 := makeTestEntry(1, 1, 1000, false)
	e3 := makeTestEntry(1, 3, 2500, false)
	s.Put(e1)
	s.Put(e3)
	assertInvariants(t, s)

	found, matched, ptr := s.Extend(e1.ItemIDHash, e1.LeaseToken, 4000, 10)
	if !found || !matched || ptr != ptr1 {
		t.Fatalf("unexpected Extend result: found=%v matched=%v ptr=%v", found, matched, ptr)
	}
	assertInvariants(t, s)

	rem, found, matched := s.Remove(e3.ItemIDHash, e3.LeaseToken, true)
	if !found || !matched || rem != e3 {
		t.Fatalf("Remove e3 failed")
	}
	assertDetached(t, rem)
	assertInvariants(t, s)
}

func TestInProgClear(t *testing.T) {
	s := newInProgStore()
	for i := uint64(0); i < 20; i++ {
		s.Put(makeTestEntry(i%4, i+1, int64(1000+i*10), i%2 == 0))
	}
	assertInvariants(t, s)

	cleared := s.Clear()
	if len(cleared) != 20 {
		t.Fatalf("Clear returned %d entries, want 20", len(cleared))
	}
	for _, e := range cleared {
		assertDetached(t, e)
	}
	assertInvariants(t, s)
	if s.Len() != 0 || len(s.byPtrHead) != 0 || len(s.expHeap) != 0 {
		t.Fatalf("store not empty after Clear: len=%d byPtrHead=%d expHeap=%d",
			s.Len(), len(s.byPtrHead), len(s.expHeap))
	}

	// Store remains usable after Clear (including reusing cleared entries).
	s.Put(cleared[0])
	assertInvariants(t, s)
	if s.Len() != 1 {
		t.Fatalf("expected len 1 after re-Put, got %d", s.Len())
	}
}

func TestInProgRandomizedStress(t *testing.T) {
	rng := rand.New(rand.NewSource(20261218))
	s := newInProgStore()

	type refEntry struct {
		ptr   queue.PointerKey
		token uint64
		expMS int64
		flag  uint16
	}
	ref := make(map[queue.ItemKey]refEntry)

	const (
		numPtrs  = 16
		numItems = 64
		steps    = 4000
	)
	ptrs := make([]queue.PointerKey, numPtrs)
	for i := range ptrs {
		ptrs[i] = makeTestPtr(uint64(i + 1))
	}
	items := make([]queue.ItemKey, numItems)
	for i := range items {
		items[i] = makeTestItemKey(uint64(i + 1))
	}

	var nextToken uint64 = 1

	for step := 0; step < steps; step++ {
		op := rng.Intn(100)
		switch {
		case op < 35: // Put (new or overwrite same/different pointer)
			itemKey := items[rng.Intn(numItems)]
			ptr := ptrs[rng.Intn(numPtrs)]
			expMS := int64(100 + rng.Intn(5000))
			flag := uint16(rng.Intn(2))
			tok := nextToken
			nextToken++
			e := &InProgEntry{
				Pointer:          ptr,
				ItemIDHash:       itemKey,
				LeaseToken:       tok,
				LeaseVersion:     1,
				LeaseExpiresAtMS: expMS,
				Flags:            flag,
				heapIdx:          -1,
			}
			_, hadOld := ref[itemKey]
			prev := s.Put(e)
			if hadOld && prev == nil {
				t.Fatalf("step %d: Put overwrite returned nil prev", step)
			}
			if !hadOld && prev != nil {
				t.Fatalf("step %d: Put fresh returned non-nil prev", step)
			}
			if prev != nil {
				assertDetached(t, prev)
			}
			ref[itemKey] = refEntry{ptr: ptr, token: tok, expMS: expMS, flag: flag}

		case op < 55: // Remove
			itemKey := items[rng.Intn(numItems)]
			requireToken := rng.Intn(2) == 0
			re, exists := ref[itemKey]
			tok := re.token
			wrongTok := false
			if exists && requireToken && rng.Intn(3) == 0 {
				tok++
				wrongTok = true
			}
			rem, found, matched := s.Remove(itemKey, tok, requireToken)
			if found != exists {
				t.Fatalf("step %d: Remove found=%v want %v", step, found, exists)
			}
			if exists && wrongTok {
				if matched || rem != nil {
					t.Fatalf("step %d: Remove with wrong token unexpectedly matched", step)
				}
			} else if exists {
				if !matched || rem == nil {
					t.Fatalf("step %d: Remove expected match", step)
				}
				assertDetached(t, rem)
				delete(ref, itemKey)
			}

		case op < 70: // Extend
			itemKey := items[rng.Intn(numItems)]
			re, exists := ref[itemKey]
			tok := re.token
			wrongTok := exists && rng.Intn(4) == 0
			if wrongTok {
				tok++
			}
			newExp := int64(100 + rng.Intn(5000))
			found, matched, gotPtr := s.Extend(itemKey, tok, newExp, uint64(step+1))
			if found != exists {
				t.Fatalf("step %d: Extend found=%v want %v", step, found, exists)
			}
			if exists {
				if gotPtr != re.ptr {
					t.Fatalf("step %d: Extend ptr mismatch", step)
				}
				if wrongTok {
					if matched {
						t.Fatalf("step %d: Extend wrong token matched", step)
					}
				} else {
					if !matched {
						t.Fatalf("step %d: Extend expected match", step)
					}
					re.expMS = newExp
					ref[itemKey] = re
				}
			}

		case op < 78: // Mutate (occasionally moving pointer)
			itemKey := items[rng.Intn(numItems)]
			re, exists := ref[itemKey]
			movePtr := rng.Intn(3) == 0
			newPtr := ptrs[rng.Intn(numPtrs)]
			ok := s.Mutate(itemKey, func(e *InProgEntry) {
				e.Attempt++
				if movePtr {
					e.Pointer = newPtr
				}
			})
			if ok != exists {
				t.Fatalf("step %d: Mutate ok=%v want %v", step, ok, exists)
			}
			if exists && movePtr {
				re.ptr = newPtr
				ref[itemKey] = re
			}

		case op < 86: // RemoveByPointer
			ptr := ptrs[rng.Intn(numPtrs)]
			removed := s.RemoveByPointer(ptr)
			want := make(map[queue.ItemKey]struct{})
			for k, re := range ref {
				if re.ptr == ptr {
					want[k] = struct{}{}
				}
			}
			if len(removed) != len(want) {
				t.Fatalf("step %d: RemoveByPointer returned %d, want %d", step, len(removed), len(want))
			}
			for _, e := range removed {
				assertDetached(t, e)
				if _, ok := want[e.ItemIDHash]; !ok {
					t.Fatalf("step %d: RemoveByPointer removed unexpected item %s", step, e.ItemIDHash)
				}
				delete(ref, e.ItemIDHash)
			}

		case op < 95: // RemoveMatching
			cutoff := int64(100 + rng.Intn(5000))
			onlyFlag := rng.Intn(2) == 0
			removed := s.RemoveMatching(func(e *InProgEntry) bool {
				if onlyFlag && e.Flags != 1 {
					return false
				}
				return e.LeaseExpiresAtMS <= cutoff
			})
			want := make(map[queue.ItemKey]struct{})
			for k, re := range ref {
				if onlyFlag && re.flag != 1 {
					continue
				}
				if re.expMS <= cutoff {
					want[k] = struct{}{}
				}
			}
			if len(removed) != len(want) {
				t.Fatalf("step %d: RemoveMatching returned %d, want %d", step, len(removed), len(want))
			}
			for _, e := range removed {
				assertDetached(t, e)
				if _, ok := want[e.ItemIDHash]; !ok {
					t.Fatalf("step %d: RemoveMatching removed unexpected item %s", step, e.ItemIDHash)
				}
				delete(ref, e.ItemIDHash)
			}

		default: // Clear
			cleared := s.Clear()
			if len(cleared) != len(ref) {
				t.Fatalf("step %d: Clear returned %d, want %d", step, len(cleared), len(ref))
			}
			for _, e := range cleared {
				assertDetached(t, e)
			}
			clear(ref)
		}

		if s.Len() != int64(len(ref)) {
			t.Fatalf("step %d: Len()=%d want %d", step, s.Len(), len(ref))
		}
		assertInvariants(t, s)
	}
}

func buildBenchInProgStore(noiseCount int, targetPtrs []queue.PointerKey, perTarget int) (*inProgStore, [][]*InProgEntry) {
	s := newInProgStore()
	var nextItem uint64 = 1
	for i := 0; i < noiseCount; i++ {
		ptrID := uint64(10000 + i%5000)
		s.Put(makeTestEntry(ptrID, nextItem, int64(100000+i), i%2 == 0))
		nextItem++
	}
	targetGroups := make([][]*InProgEntry, len(targetPtrs))
	for gi, ptr := range targetPtrs {
		group := make([]*InProgEntry, perTarget)
		for j := 0; j < perTarget; j++ {
			e := &InProgEntry{
				Pointer:          ptr,
				ItemIDHash:       makeTestItemKey(nextItem),
				LeaseToken:       nextItem + 1,
				LeaseVersion:     1,
				LeaseExpiresAtMS: int64(50000 + j*1000),
				heapIdx:          -1,
			}
			nextItem++
			s.Put(e)
			group[j] = e
		}
		targetGroups[gi] = group
	}
	return s, targetGroups
}

func BenchmarkInProgRemoveByPointer_4Leases_50kNoise(b *testing.B) {
	const batch = 1024
	targetPtrs := make([]queue.PointerKey, batch)
	for i := range targetPtrs {
		targetPtrs[i] = makeTestPtr(uint64(i + 1))
	}
	s, targetGroups := buildBenchInProgStore(50_000, targetPtrs, 4)

	b.ReportAllocs()
	b.ResetTimer()
	var sink int
	for i := 0; i < b.N; i++ {
		idx := i & (batch - 1)
		if idx == 0 && i > 0 {
			b.StopTimer()
			for _, g := range targetGroups {
				for _, e := range g {
					s.Put(e)
				}
			}
			b.StartTimer()
		}
		removed := s.RemoveByPointer(targetPtrs[idx])
		sink += len(removed)
	}
	if sink == 0 && b.N > 0 {
		b.Fatalf("unexpected zero sink")
	}
}

func BenchmarkInProgRemoveByPointer_Empty_50kNoise(b *testing.B) {
	missingPtr := makeTestPtr(999_999)
	s, _ := buildBenchInProgStore(50_000, nil, 0)

	b.ReportAllocs()
	b.ResetTimer()
	var sink int
	for i := 0; i < b.N; i++ {
		sink += len(s.RemoveByPointer(missingPtr))
	}
	if sink != 0 {
		b.Fatalf("unexpected non-zero sink: %d", sink)
	}
}
