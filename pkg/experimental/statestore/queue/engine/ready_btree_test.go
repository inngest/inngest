package engine

import (
	"math/rand/v2"
	"slices"
	"testing"
)

type btTestItem struct {
	key readyTreeKey
	w   uint64
}

func TestReadyWeightTree_PrefixWeightCacheInvalidation(t *testing.T) {
	var tr readyWeightTree[*btTestItem]

	items := make([]*btTestItem, 0, 200)
	for i := range 200 {
		// Timestamps 100..299 so cutoff=200 sits strictly inside the tree
		// (avoiding min/max O(1) shortcuts and exercising the prefix cache).
		it := &btTestItem{
			key: readyTreeKey{minAt: int64(100 + i), hi: uint64(i + 1), lo: uint64(i + 1)},
			w:   uint64(10 + (i % 7)),
		}
		items = append(items, it)
		tr.insert(it.key, it, it.w)
	}

	brutePrefix := func(cutoff int64) uint64 {
		var s uint64
		for _, it := range items {
			if it != nil && it.key.minAt <= cutoff {
				s += it.w
			}
		}
		return s
	}

	const cutoff = int64(200)

	check := func(label string) {
		t.Helper()
		want := brutePrefix(cutoff)
		got := tr.prefixWeight(cutoff)
		if got != want {
			t.Fatalf("%s: prefixWeight(%d) = %d, want %d", label, cutoff, got, want)
		}
		if err := tr.verify(func(x *btTestItem) readyTreeKey { return x.key }, func(x *btTestItem) uint64 { return x.w }); err != nil {
			t.Fatalf("%s: verify: %v", label, err)
		}
	}

	// Prime cache at cutoff=200.
	check("initial")
	if !tr.hasCachedPrefix || tr.cachedCutoffMS != cutoff {
		t.Fatalf("expected prefix cache primed at cutoff=%d", cutoff)
	}

	// 1. Insert new entry <= cutoff.
	insDue := &btTestItem{key: readyTreeKey{minAt: 150, hi: 999_001, lo: 1}, w: 777}
	items = append(items, insDue)
	tr.insert(insDue.key, insDue, insDue.w)
	if tr.hasCachedPrefix {
		t.Fatal("insert must invalidate prefix cache")
	}
	check("after insert <= cutoff")

	// 2. Insert duplicate key overwrite with different weight.
	insDue.w = 333
	tr.insert(insDue.key, insDue, insDue.w)
	if tr.hasCachedPrefix {
		t.Fatal("duplicate insert overwrite must invalidate prefix cache")
	}
	check("after duplicate insert overwrite")

	// 3. updateWeight on entry <= cutoff.
	items[10].w = 555
	if !tr.updateWeight(items[10].key, items[10].w) {
		t.Fatal("updateWeight returned false")
	}
	if tr.hasCachedPrefix {
		t.Fatal("updateWeight must invalidate prefix cache")
	}
	check("after updateWeight <= cutoff")

	// 4. delete entry <= cutoff.
	delKey := items[20].key
	items[20] = nil
	if !tr.delete(delKey) {
		t.Fatal("delete returned false")
	}
	if tr.hasCachedPrefix {
		t.Fatal("delete must invalidate prefix cache")
	}
	check("after delete <= cutoff")

	// 5. refreshWeights across the entire tree.
	for _, it := range items {
		if it != nil {
			it.w += 25
		}
	}
	tr.refreshWeights(func(it *btTestItem) uint64 { return it.w })
	if tr.hasCachedPrefix {
		t.Fatal("refreshWeights must invalidate prefix cache")
	}
	check("after refreshWeights")

	// 6. clear resets tree and invalidates cache.
	tr.clear()
	if tr.hasCachedPrefix || tr.len() != 0 || tr.prefixWeight(cutoff) != 0 {
		t.Fatalf("after clear: hasCache=%v len=%d prefix=%d", tr.hasCachedPrefix, tr.len(), tr.prefixWeight(cutoff))
	}
	if err := tr.verify(nil, nil); err != nil {
		t.Fatalf("after clear verify: %v", err)
	}
}

func TestReadyWeightTree_DuplicateMinAtSubtreeBoundariesAndFindByWeight(t *testing.T) {
	var tr readyWeightTree[*btTestItem]
	rng := rand.New(rand.NewPCG(0xBEEF, 0xCAFE))

	// Create 2,000 items where timestamp 200 alone has 1,400 ties spanning ~60 leaves
	// and multiple internal nodes (height 3).
	var all []*btTestItem
	add := func(minAt int64, count int) {
		for range count {
			it := &btTestItem{
				key: readyTreeKey{minAt: minAt, hi: rng.Uint64(), lo: rng.Uint64()},
				w:   uint64(1 + rng.IntN(500)),
			}
			all = append(all, it)
			tr.insert(it.key, it, it.w)
		}
	}
	add(100, 150)
	add(200, 1400)
	add(300, 250)
	add(400, 200)

	if err := tr.verify(func(x *btTestItem) readyTreeKey { return x.key }, func(x *btTestItem) uint64 { return x.w }); err != nil {
		t.Fatalf("verify: %v", err)
	}

	// Check exact prefixWeight across every boundary (ascending and descending).
	for _, cutoff := range []int64{50, 99, 100, 101, 199, 200, 201, 299, 300, 399, 400, 500, 200, 100, 50} {
		var want uint64
		for _, it := range all {
			if it.key.minAt <= cutoff {
				want += it.w
			}
		}
		if got := tr.prefixWeight(cutoff); got != want {
			t.Fatalf("prefixWeight(%d) = %d, want %d", cutoff, got, want)
		}
	}

	// Sort all by key and check findByWeight exact boundaries for every single entry.
	slices.SortFunc(all, func(a, b *btTestItem) int {
		if a.key.less(b.key) {
			return -1
		}
		if b.key.less(a.key) {
			return 1
		}
		return 0
	})
	var acc uint64
	for i, it := range all {
		lo := acc
		hi := acc + it.w - 1
		if got := tr.findByWeight(lo); got != it {
			t.Fatalf("findByWeight(lo=%d) at idx %d got %+v, want %+v", lo, i, got.key, it.key)
		}
		if got := tr.findByWeight(hi); got != it {
			t.Fatalf("findByWeight(hi=%d) at idx %d got %+v, want %+v", hi, i, got.key, it.key)
		}
		acc += it.w
	}

	// Verify forEach and forEachReverse match sorted order exactly.
	var fwd, rev []*btTestItem
	tr.forEach(func(it *btTestItem) bool { fwd = append(fwd, it); return true })
	tr.forEachReverse(func(it *btTestItem) bool { rev = append(rev, it); return true })
	if len(fwd) != len(all) || len(rev) != len(all) {
		t.Fatalf("forEach=%d forEachReverse=%d want %d", len(fwd), len(rev), len(all))
	}
	for i := range all {
		if fwd[i] != all[i] {
			t.Fatalf("forEach[%d] mismatch", i)
		}
		if rev[i] != all[len(all)-1-i] {
			t.Fatalf("forEachReverse[%d] mismatch", i)
		}
	}
}

func TestReadyWeightTree_StressInsertDeleteBorrowMergeToEmpty(t *testing.T) {
	var tr readyWeightTree[*btTestItem]
	rng := rand.New(rand.NewPCG(0x12345678, 0x9abcdef0))

	live := make(map[readyTreeKey]*btTestItem)
	keyFn := func(x *btTestItem) readyTreeKey { return x.key }
	wFn := func(x *btTestItem) uint64 { return x.w }

	// Phase 1: Grow to > 3,000 items (height 3) with mixed random ops.
	for step := range 6000 {
		op := rng.IntN(100)
		switch {
		case op < 60 || len(live) == 0:
			k := readyTreeKey{
				minAt: int64(rng.IntN(50) * 10),
				hi:    rng.Uint64(),
				lo:    uint64(step + 1),
			}
			it := &btTestItem{key: k, w: uint64(1 + rng.IntN(1000))}
			live[k] = it
			tr.insert(k, it, it.w)
		case op < 80:
			// Update random live entry weight.
			for k, it := range live {
				it.w = uint64(1 + rng.IntN(1000))
				if !tr.updateWeight(k, it.w) {
					t.Fatalf("step %d: updateWeight failed for live key", step)
				}
				break
			}
		default:
			// Delete random live entry.
			for k := range live {
				if !tr.delete(k) {
					t.Fatalf("step %d: delete failed for live key", step)
				}
				delete(live, k)
				break
			}
		}

		if step%250 == 0 {
			cutoff := int64(rng.IntN(55) * 10)
			gotPW := tr.prefixWeight(cutoff)
			var wantPW uint64
			for _, it := range live {
				if it.key.minAt <= cutoff {
					wantPW += it.w
				}
			}
			if gotPW != wantPW {
				t.Fatalf("step %d: prefixWeight(%d)=%d, want %d", step, cutoff, gotPW, wantPW)
			}
			if err := tr.verify(keyFn, wFn); err != nil {
				t.Fatalf("step %d: verify: %v", step, err)
			}
		}
	}

	// Phase 2: Drain completely to 0 (exercises leaf borrows, internal borrows, merges, and root collapse).
	var keys []readyTreeKey
	for k := range live {
		keys = append(keys, k)
	}
	// Delete alternating from front, back, and middle to stress every rebalance branch.
	i := 0
	for len(keys) > 0 {
		var pick int
		switch i % 3 {
		case 0:
			pick = 0
		case 1:
			pick = len(keys) - 1
		default:
			pick = len(keys) / 2
		}
		k := keys[pick]
		keys[pick] = keys[len(keys)-1]
		keys = keys[:len(keys)-1]
		if !tr.delete(k) {
			t.Fatalf("drain step %d: delete failed", i)
		}
		delete(live, k)
		if i%200 == 0 || len(keys) < 40 {
			if err := tr.verify(keyFn, wFn); err != nil {
				t.Fatalf("drain step %d (rem=%d): verify: %v", i, len(keys), err)
			}
		}
		i++
	}

	if tr.len() != 0 || tr.rootLeaf != nil || tr.rootInternal != nil || tr.leftmost != nil || tr.rightmost != nil {
		t.Fatalf("tree not fully empty after drain: len=%d", tr.len())
	}
}
