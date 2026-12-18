package engine

import (
	"math"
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

	// Maintain a deterministic slice of live items (no Go map iteration nondeterminism).
	var live []*btTestItem
	keyFn := func(x *btTestItem) readyTreeKey { return x.key }
	wFn := func(x *btTestItem) uint64 { return x.w }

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
			live = append(live, it)
			tr.insert(k, it, it.w)
		case op < 80:
			idx := rng.IntN(len(live))
			it := live[idx]
			it.w = uint64(1 + rng.IntN(1000))
			if !tr.updateWeight(it.key, it.w) {
				t.Fatalf("step %d: updateWeight failed for live key", step)
			}
		default:
			idx := rng.IntN(len(live))
			it := live[idx]
			if !tr.delete(it.key) {
				t.Fatalf("step %d: delete failed for live key", step)
			}
			live[idx] = live[len(live)-1]
			live = live[:len(live)-1]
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
			if gotPW > 0 {
				picked := tr.findByWeight(rng.Uint64N(gotPW))
				if picked.key.minAt > cutoff {
					t.Fatalf("step %d: findByWeight returned minAt=%d > cutoff=%d", step, picked.key.minAt, cutoff)
				}
			}
			if err := tr.verify(keyFn, wFn); err != nil {
				t.Fatalf("step %d: verify: %v", step, err)
			}
		}
	}

	// Drain completely to 0 exercising front, back, and middle deletes + queries during drain.
	for i := 0; len(live) > 0; i++ {
		var pick int
		switch i % 3 {
		case 0:
			pick = 0
		case 1:
			pick = len(live) - 1
		default:
			pick = len(live) / 2
		}
		it := live[pick]
		live[pick] = live[len(live)-1]
		live = live[:len(live)-1]
		if !tr.delete(it.key) {
			t.Fatalf("drain step %d: delete failed", i)
		}
		if i%200 == 0 || len(live) < 40 {
			if len(live) > 0 {
				minIt, okMin := tr.min()
				maxIt, okMax := tr.max()
				if !okMin || !okMax || minIt.key.minAt > maxIt.key.minAt {
					t.Fatalf("drain step %d: invalid min/max (%v,%v)", i, okMin, okMax)
				}
				midCutoff := minIt.key.minAt + (maxIt.key.minAt-minIt.key.minAt)/2
				pw := tr.prefixWeight(midCutoff)
				if pw == 0 {
					t.Fatalf("drain step %d: expected non-zero prefixWeight at %d", i, midCutoff)
				}
				if got := tr.findByWeight(pw - 1); got.key.minAt > midCutoff {
					t.Fatalf("drain step %d: findByWeight returned minAt=%d > %d", i, got.key.minAt, midCutoff)
				}
			}
			if err := tr.verify(keyFn, wFn); err != nil {
				t.Fatalf("drain step %d (rem=%d): verify: %v", i, len(live), err)
			}
		}
	}

	if tr.len() != 0 || tr.rootLeaf != nil || tr.rootInternal != nil || tr.leftmost != nil || tr.rightmost != nil {
		t.Fatalf("tree not fully empty after drain: len=%d", tr.len())
	}
}

// TestReadyWeightTree_Height4SplitBorrowMergeAndAdversarialPatterns explicitly
// exercises height >= 4 internal-internal splits, borrows, merges, root
// collapse, and refreshInternalWeights across front-only, back-only, and
// deterministic random drains.
func TestReadyWeightTree_Height4SplitBorrowMergeAndAdversarialPatterns(t *testing.T) {
	const N = 30_000 // guarantees height 4 with fanout 32
	keyFn := func(x *btTestItem) readyTreeKey { return x.key }
	wFn := func(x *btTestItem) uint64 { return x.w }

	for _, drainMode := range []string{"front_only", "back_only", "random"} {
		t.Run(drainMode, func(t *testing.T) {
			var tr readyWeightTree[*btTestItem]
			rng := rand.New(rand.NewPCG(0x4444_0001, uint64(len(drainMode))))

			items := make([]*btTestItem, N)
			for i := range N {
				var minAt int64
				switch drainMode {
				case "front_only":
					minAt = int64(i / 10) // ascending with ties
				case "back_only":
					minAt = int64((N - i) / 10) // descending with ties
				default:
					minAt = int64(rng.IntN(500) * 10)
				}
				it := &btTestItem{
					key: readyTreeKey{minAt: minAt, hi: rng.Uint64(), lo: uint64(i + 1)},
					w:   uint64(10 + (i % 200)),
				}
				items[i] = it
				tr.insert(it.key, it, it.w)
			}

			// Assert height >= 4 so !childIsLeaf internal-internal paths are genuinely exercised.
			if tr.rootInternal == nil || tr.rootInternal.childIsLeaf {
				t.Fatalf("expected height >= 4 rootInternal, got rootInternal=%v childIsLeaf=%v",
					tr.rootInternal != nil, tr.rootInternal != nil && tr.rootInternal.childIsLeaf)
			}
			child0 := tr.rootInternal.intChildren[0]
			if child0 == nil || child0.childIsLeaf {
				t.Fatalf("expected height >= 4 (root->internal->internal->leaf), got height 3")
			}

			// Exercise refreshInternalWeights through !childIsLeaf recursion.
			for _, it := range items {
				it.w += 7
			}
			tr.refreshWeights(func(it *btTestItem) uint64 { return it.w })

			if err := tr.verify(keyFn, wFn); err != nil {
				t.Fatalf("height-4 verify after insert+refresh: %v", err)
			}

			// Verify prefixWeight & findByWeight at height 4.
			minIt, _ := tr.min()
			maxIt, _ := tr.max()
			midCutoff := minIt.key.minAt + (maxIt.key.minAt-minIt.key.minAt)/2
			var wantMid uint64
			for _, it := range items {
				if it.key.minAt <= midCutoff {
					wantMid += it.w
				}
			}
			if gotMid := tr.prefixWeight(midCutoff); gotMid != wantMid {
				t.Fatalf("height-4 prefixWeight(%d)=%d, want %d", midCutoff, gotMid, wantMid)
			}
			if wantMid > 0 {
				if p := tr.findByWeight(0); p != minIt {
					t.Fatalf("findByWeight(0) mismatch at height 4")
				}
				if p := tr.findByWeight(wantMid - 1); p.key.minAt > midCutoff {
					t.Fatalf("findByWeight(wantMid-1) returned minAt=%d > %d", p.key.minAt, midCutoff)
				}
			}

			// Drain all N entries to 0 in the chosen adversarial order.
			if drainMode == "random" {
				rng.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
			}
			for step := range N {
				var target *btTestItem
				switch drainMode {
				case "front_only":
					target, _ = tr.min()
				case "back_only":
					target, _ = tr.max()
				default:
					target = items[step]
				}
				if !tr.delete(target.key) {
					t.Fatalf("%s step %d: delete failed", drainMode, step)
				}
				if step == 5_000 || step == 15_000 || step == 25_000 || step == N-1 {
					if err := tr.verify(keyFn, wFn); err != nil {
						t.Fatalf("%s step %d: verify failed: %v", drainMode, step, err)
					}
				}
			}
			if tr.len() != 0 || tr.rootLeaf != nil || tr.rootInternal != nil || tr.leftmost != nil || tr.rightmost != nil {
				t.Fatalf("%s: tree not cleanly empty after draining %d entries", drainMode, N)
			}
		})
	}
}

func TestReadyWeightTree_EdgeCasesAndExtremeKeys(t *testing.T) {
	var tr readyWeightTree[*btTestItem]

	// Empty tree guards (must never panic).
	if got := tr.findByWeight(0); got != nil {
		t.Fatalf("empty findByWeight(0) = %v, want nil", got)
	}
	if tr.delete(readyTreeKey{minAt: 1, hi: 1, lo: 1}) {
		t.Fatal("delete on empty tree returned true")
	}
	if tr.updateWeight(readyTreeKey{minAt: 1, hi: 1, lo: 1}, 10) {
		t.Fatal("updateWeight on empty tree returned true")
	}

	// Extreme int64 keys: math.MinInt64 and math.MaxInt64.
	itMin := &btTestItem{key: readyTreeKey{minAt: math.MinInt64, hi: 0, lo: 1}, w: 100}
	itZero := &btTestItem{key: readyTreeKey{minAt: 0, hi: 5, lo: 2}, w: 200}
	itMax := &btTestItem{key: readyTreeKey{minAt: math.MaxInt64, hi: math.MaxUint64, lo: math.MaxUint64}, w: 300}
	tr.insert(itMax.key, itMax, itMax.w)
	tr.insert(itMin.key, itMin, itMin.w)
	tr.insert(itZero.key, itZero, itZero.w)

	// Non-existent delete/update and zero-diff updateWeight.
	if tr.delete(readyTreeKey{minAt: 123, hi: 9, lo: 9}) {
		t.Fatal("delete of missing key returned true")
	}
	if tr.updateWeight(readyTreeKey{minAt: 123, hi: 9, lo: 9}, 50) {
		t.Fatal("updateWeight of missing key returned true")
	}
	if !tr.updateWeight(itZero.key, itZero.w) {
		t.Fatal("zero-diff updateWeight returned false")
	}

	if got := tr.prefixWeight(math.MinInt64); got != 100 {
		t.Fatalf("prefixWeight(MinInt64) = %d, want 100", got)
	}
	if got := tr.prefixWeight(0); got != 300 {
		t.Fatalf("prefixWeight(0) = %d, want 300", got)
	}
	if got := tr.prefixWeight(math.MaxInt64); got != 600 {
		t.Fatalf("prefixWeight(MaxInt64) = %d, want 600", got)
	}
	// Out-of-range target must clamp cleanly without uint64 underflow panic.
	if got := tr.findByWeight(math.MaxUint64); got != itMax {
		t.Fatalf("findByWeight(MaxUint64) = %v, want itMax", got)
	}
	if err := tr.verify(func(x *btTestItem) readyTreeKey { return x.key }, func(x *btTestItem) uint64 { return x.w }); err != nil {
		t.Fatalf("verify extreme keys: %v", err)
	}
}
