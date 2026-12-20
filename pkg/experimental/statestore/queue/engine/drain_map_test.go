package engine

import (
	"hash/maphash"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

func TestDrainMapSparseAndEmpty(t *testing.T) {
	var m drainMap[int, int]
	const n = 32768
	for i := range n {
		m.put(i, i)
		m.put(i, -i)
	}
	if m.count != n || len(m.buckets) == 0 {
		t.Fatalf("inserted %d keys into %d buckets", m.count, len(m.buckets))
	}
	for i := range n {
		if i%16 == 0 {
			continue
		}
		m.remove(i)
		m.remove(i)
	}
	checkDrainBuckets(t, &m)
	if m.count != n/16 {
		t.Fatalf("remaining keys = %d", m.count)
	}
	for i := 0; i < n; i += 16 {
		if v, ok := m.get(i); !ok || v != -i {
			t.Fatalf("missing key %d", i)
		}
		m.remove(i)
	}
	if m.count != 0 || m.buckets != nil || m.entries != nil {
		t.Fatal("retained empty map")
	}
	m.put(10, 200)
	if v, ok := m.get(10); !ok || v != 200 {
		t.Fatal("map cannot be reused")
	}
}

func TestDrainStripePreservesReadyOrderAndLRU(t *testing.T) {
	st := stripe{ptrs: make(map[queue.PointerKey]*pointerState)}
	const n = 8 * maxShrinkCopy
	for i := range n {
		p := perfTestPointer(uint64(i))
		st.insertPointerLocked(newPointerState(p), uint64(i+1))
		st.addReadyLocked(p)
	}
	first := st.ptrs[perfTestPointer(0)]
	st.touchPointerLRULocked(first, n+1)
	for i := 1; i < n; i++ {
		p := perfTestPointer(uint64(i))
		ps := st.ptrs[p]
		if ps == nil {
			t.Fatalf("lost pointer %d", i)
		}
		st.removePointerLocked(ps)
		st.removeReadyLocked(p)
		if len(st.ptrs) > maxShrinkCopy && st.ptrPeak != n {
			t.Fatal("copied over budget")
		}
		if len(st.ptrs) == maxShrinkCopy {
			if st.ptrPeak != maxShrinkCopy || cap(st.readyList) != maxShrinkCopy {
				t.Fatal("sparse stripe did not shrink")
			}
			for j, key := range st.readyList {
				if idx, ok := st.readyIdx[key]; !ok || idx != j || st.ptrs[key] == nil {
					t.Fatalf("ready index %d missing", j)
				}
			}
		}
	}
	if st.lruHead != first || st.lruTail != first || st.lruCount != 1 || st.readyList[0] != first.ptr {
		t.Fatal("lost surviving pointer")
	}
	st.removeReadyLocked(first.ptr)
	st.removePointerLocked(first)
	if st.ptrPeak > 8 || cap(st.readyList) > 8 || len(st.ptrs) != 0 || len(st.readyIdx) != 0 {
		t.Fatal("retained drained stripe")
	}
}

func TestDrainPointerRegistryScope(t *testing.T) {
	r := newPointerRegistry()
	p := perfTestPointer(1)
	scope := p.Scope.L4
	r.Register(p)
	r.Register(p)
	other := p
	other.BucketID++
	r.Unregister(other)
	if got := r.PointersByGroupScope(scope); len(got) != 1 || got[0] != p {
		t.Fatal("singleton lost")
	}
	const n = 2048
	for i := 1; i <= n; i++ {
		other.BucketID = uint64(i + 1)
		r.Register(other)
	}
	if got := r.PointersByGroupScope(scope); len(got) != n+1 {
		t.Fatalf("got %d pointers", len(got))
	}
	for i := 1; i <= n; i++ {
		other.BucketID = uint64(i + 1)
		r.Unregister(other)
	}
	if got := r.PointersByGroupScope(scope); len(got) != 1 || got[0] != p {
		t.Fatal("scope lost after partial drain")
	}
	if set, ok := r.scopeToPtrs.get(scope); !ok || set.extra != nil {
		t.Fatal("retained scope map after partial drain")
	}
	if got, ok := r.Lookup(p.PointerHash()); !ok || got != p {
		t.Fatal("missing pointer hash after partial drain")
	}
	r.Unregister(p)
	if r.scopeToPtrs.count != 0 || r.ptrByHash.count != 0 || r.ptrByHash.buckets != nil {
		t.Fatal("retained drained registry")
	}
	r.Register(p)
	r.Clear()
	if _, ok := r.Lookup(p.PointerHash()); ok || r.PointersByGroupScope(scope) != nil {
		t.Fatal("registry clear retained pointer")
	}
}

func checkDrainBuckets(t *testing.T, m *drainMap[int, int]) {
	t.Helper()
	if m.buckets == nil {
		if m.count != len(m.entries) || m.peak > maxShrinkCopy || shouldShrink(m.count, m.peak) {
			t.Fatalf("leaf count=%d entries=%d peak=%d", m.count, len(m.entries), m.peak)
		}
		return
	}
	total := 0
	for i := range m.buckets {
		checkDrainBuckets(t, &m.buckets[i])
		total += m.buckets[i].count
	}
	if m.entries != nil || total != m.count || m.count <= maxShrinkCopy/4 {
		t.Fatalf("branch count=%d total=%d entries=%d", m.count, total, len(m.entries))
	}
}

func TestDrainMapPartialAndRefill(t *testing.T) {
	var m drainMap[int, int]
	const n = 400 * maxShrinkCopy
	for i := range n {
		m.put(i, i)
	}
	checkDrainBuckets(t, &m)
	for round := range 2 {
		for i := range n {
			if i%5 != round {
				m.remove(i)
			}
		}
		checkDrainBuckets(t, &m)
		if m.count != n/5 {
			t.Fatalf("remaining count = %d", m.count)
		}
		for i := range n {
			v, ok := m.get(i)
			if ok != (i%5 == round) || ok && v != i+round {
				t.Fatalf("round %d key %d got %d present=%v", round, i, v, ok)
			}
			m.put(i, i+round+1)
		}
		checkDrainBuckets(t, &m)
	}
}

func TestDrainMapSharedHashPrefix(t *testing.T) {
	var m drainMap[int, int]
	keys := make([]int, 0, maxShrinkCopy+1)
	for i := 0; len(keys) < cap(keys); i++ {
		if maphash.Comparable(drainSeed, i)&63 == 0 {
			keys = append(keys, i)
			m.put(i, i)
		}
	}
	checkDrainBuckets(t, &m)
	for _, key := range keys[1:] {
		m.remove(key)
	}
	if m.buckets != nil || m.count != 1 || m.entries[keys[0]] != keys[0] {
		t.Fatal("shared hash prefix retained buckets or lost a key")
	}
}

func TestDrainPointerRegistryPairChurn(t *testing.T) {
	r := newPointerRegistry()
	first := perfTestPointer(1)
	second := first
	second.BucketID++
	third := second
	third.BucketID++
	scope := first.Scope.L4
	r.Register(first)
	for i := range 20 {
		r.Register(second)
		r.Register(first)
		r.Register(second)
		r.Unregister(third)
		if got := r.PointersByGroupScope(scope); len(got) != 2 || got[0] != first || got[1] != second {
			t.Fatalf("round %d lost a sibling", i)
		}
		if set, _ := r.scopeToPtrs.get(scope); set.extra.many != nil {
			t.Fatal("pair allocated a map")
		}
		if i%3 == 0 {
			r.Register(third)
			r.Unregister(third)
		}
		r.Unregister(first)
		r.Unregister(first)
		if set, ok := r.scopeToPtrs.get(scope); !ok || set.extra != nil || set.single != second {
			t.Fatalf("round %d did not restore singleton", i)
		}
		first, second = second, first
	}
}
