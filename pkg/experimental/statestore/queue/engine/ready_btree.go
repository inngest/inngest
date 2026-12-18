package engine

import "fmt"

const (
	readyBTMaxLeaf     = 32
	readyBTMinLeaf     = readyBTMaxLeaf / 2
	readyBTMaxInternal = 32
	readyBTMinInternal = readyBTMaxInternal / 2
)

// readyTreeKey is the 3-word strict total order key for readyWeightTree.
//
// INVARIANT (selection prefix order): minAt MUST remain the primary sort field.
// Weighted selection at cutoffMS relies on {entry : entry.minAt <= cutoffMS}
// forming a contiguous prefix of the tree's in-order leaf sequence, so
// prefixWeight(cutoffMS) and findByWeight(target < dueWeight) select strictly
// from due entries without moving items across cutoff transitions.
//
// For outer L4 groups, (hi, lo) is big-endian l4 [16]byte, matching
// bytes.Compare(a.l4[:], b.l4[:]). For inner pseudo-L5 entries, hi is
// PointerKey.RouteHash() and lo is a monotonic per-entry entryID assigned at
// creation; re-created entries receive a fresh entryID, so their 64-bit hash
// collision tie-break order can differ from prior incarnations (harmless since
// hash collisions are negligible and equal-timestamp entries are symmetric).
type readyTreeKey struct {
	minAt int64
	hi    uint64
	lo    uint64
}

func (a readyTreeKey) less(b readyTreeKey) bool {
	if a.minAt != b.minAt {
		return a.minAt < b.minAt
	}
	if a.hi != b.hi {
		return a.hi < b.hi
	}
	return a.lo < b.lo
}

func (a readyTreeKey) eq(b readyTreeKey) bool {
	return a.minAt == b.minAt && a.hi == b.hi && a.lo == b.lo
}

type readyBTLeaf[V comparable] struct {
	n           int
	totalWeight uint64
	prev        *readyBTLeaf[V]
	next        *readyBTLeaf[V]

	minAt  [readyBTMaxLeaf]int64
	hi     [readyBTMaxLeaf]uint64
	lo     [readyBTMaxLeaf]uint64
	weight [readyBTMaxLeaf]uint64
	vals   [readyBTMaxLeaf]V
}

type readyBTInternal[V comparable] struct {
	childIsLeaf bool
	n           int
	totalWeight uint64

	// sep[i] is the exact minimum key of child i+1 (for 0 <= i < n-1).
	sepMinAt     [readyBTMaxInternal - 1]int64
	sepHi        [readyBTMaxInternal - 1]uint64
	sepLo        [readyBTMaxInternal - 1]uint64
	childWeight  [readyBTMaxInternal]uint64
	leafChildren [readyBTMaxInternal]*readyBTLeaf[V]
	intChildren  [readyBTMaxInternal]*readyBTInternal[V]
}

// readyWeightTree is a fanout-32 weight-augmented B+Tree ordered by
// readyTreeKey (primary key: minAt). Every node maintains its exact subtree
// weight sum, enabling O(log N) prefixWeight(cutoffMS), O(log N) weighted
// sampling over due entries with zero cutoff-transition transfers, O(1)
// min/max lookups, and O(1)/step forward/reverse leaf scans.
type readyWeightTree[V comparable] struct {
	rootLeaf     *readyBTLeaf[V]
	rootInternal *readyBTInternal[V]
	leftmost     *readyBTLeaf[V]
	rightmost    *readyBTLeaf[V]
	count        int

	// Prefix-weight cache keyed on (ver, cutoffMS). Every mutating method MUST
	// call bumpVer() so stale cached sums can never be served.
	ver             uint64
	hasCachedPrefix bool
	cachedVer       uint64
	cachedCutoffMS  int64
	cachedDueWeight uint64
}

func (t *readyWeightTree[V]) bumpVer() {
	t.ver++
	t.hasCachedPrefix = false
}

func (t *readyWeightTree[V]) len() int {
	return t.count
}

func (t *readyWeightTree[V]) totalWeight() uint64 {
	if t.rootInternal != nil {
		return t.rootInternal.totalWeight
	}
	if t.rootLeaf != nil {
		return t.rootLeaf.totalWeight
	}
	return 0
}

func (t *readyWeightTree[V]) min() (V, bool) {
	if t.leftmost == nil || t.leftmost.n == 0 {
		var zero V
		return zero, false
	}
	return t.leftmost.vals[0], true
}

func (t *readyWeightTree[V]) max() (V, bool) {
	if t.rightmost == nil || t.rightmost.n == 0 {
		var zero V
		return zero, false
	}
	return t.rightmost.vals[t.rightmost.n-1], true
}

func (t *readyWeightTree[V]) clear() {
	t.rootLeaf = nil
	t.rootInternal = nil
	t.leftmost = nil
	t.rightmost = nil
	t.count = 0
	t.bumpVer()
}

func leafMinKey[V comparable](lf *readyBTLeaf[V]) readyTreeKey {
	return readyTreeKey{minAt: lf.minAt[0], hi: lf.hi[0], lo: lf.lo[0]}
}

func internalMinKey[V comparable](nd *readyBTInternal[V]) readyTreeKey {
	cur := nd
	for !cur.childIsLeaf {
		cur = cur.intChildren[0]
	}
	return leafMinKey(cur.leafChildren[0])
}

func leafSearch[V comparable](lf *readyBTLeaf[V], k readyTreeKey) int {
	lo, hi := 0, lf.n
	for lo < hi {
		mid := (lo + hi) >> 1
		mk := readyTreeKey{minAt: lf.minAt[mid], hi: lf.hi[mid], lo: lf.lo[mid]}
		if mk.less(k) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func internalSearch[V comparable](nd *readyBTInternal[V], k readyTreeKey) int {
	lo, hi := 0, nd.n-1
	for lo < hi {
		mid := (lo + hi) >> 1
		sk := readyTreeKey{minAt: nd.sepMinAt[mid], hi: nd.sepHi[mid], lo: nd.sepLo[mid]}
		if k.less(sk) {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}

func (t *readyWeightTree[V]) insert(k readyTreeKey, v V, w uint64) {
	t.bumpVer()
	if t.count == 0 {
		lf := &readyBTLeaf[V]{n: 1, totalWeight: w}
		lf.minAt[0] = k.minAt
		lf.hi[0] = k.hi
		lf.lo[0] = k.lo
		lf.weight[0] = w
		lf.vals[0] = v
		t.rootLeaf = lf
		t.leftmost = lf
		t.rightmost = lf
		t.count = 1
		return
	}

	if t.rootLeaf != nil {
		rightLeaf, sep, inserted := t.insertIntoLeaf(t.rootLeaf, k, v, w)
		if inserted {
			t.count++
		}
		if rightLeaf != nil {
			root := &readyBTInternal[V]{
				childIsLeaf: true,
				n:           2,
				totalWeight: t.rootLeaf.totalWeight + rightLeaf.totalWeight,
			}
			root.leafChildren[0] = t.rootLeaf
			root.leafChildren[1] = rightLeaf
			root.childWeight[0] = t.rootLeaf.totalWeight
			root.childWeight[1] = rightLeaf.totalWeight
			root.sepMinAt[0] = sep.minAt
			root.sepHi[0] = sep.hi
			root.sepLo[0] = sep.lo
			t.rootInternal = root
			t.rootLeaf = nil
		}
		return
	}

	rightInt, sep, inserted := t.insertIntoInternal(t.rootInternal, k, v, w)
	if inserted {
		t.count++
	}
	if rightInt != nil {
		root := &readyBTInternal[V]{
			childIsLeaf: false,
			n:           2,
			totalWeight: t.rootInternal.totalWeight + rightInt.totalWeight,
		}
		root.intChildren[0] = t.rootInternal
		root.intChildren[1] = rightInt
		root.childWeight[0] = t.rootInternal.totalWeight
		root.childWeight[1] = rightInt.totalWeight
		root.sepMinAt[0] = sep.minAt
		root.sepHi[0] = sep.hi
		root.sepLo[0] = sep.lo
		t.rootInternal = root
	}
}

func (t *readyWeightTree[V]) insertIntoLeaf(lf *readyBTLeaf[V], k readyTreeKey, v V, w uint64) (*readyBTLeaf[V], readyTreeKey, bool) {
	pos := leafSearch(lf, k)
	if pos < lf.n && lf.minAt[pos] == k.minAt && lf.hi[pos] == k.hi && lf.lo[pos] == k.lo {
		diff := w - lf.weight[pos]
		lf.weight[pos] = w
		lf.vals[pos] = v
		lf.totalWeight += diff
		return nil, readyTreeKey{}, false
	}
	if lf.n < readyBTMaxLeaf {
		for i := lf.n; i > pos; i-- {
			lf.minAt[i] = lf.minAt[i-1]
			lf.hi[i] = lf.hi[i-1]
			lf.lo[i] = lf.lo[i-1]
			lf.weight[i] = lf.weight[i-1]
			lf.vals[i] = lf.vals[i-1]
		}
		lf.minAt[pos] = k.minAt
		lf.hi[pos] = k.hi
		lf.lo[pos] = k.lo
		lf.weight[pos] = w
		lf.vals[pos] = v
		lf.n++
		lf.totalWeight += w
		return nil, readyTreeKey{}, true
	}

	var tmpMin [readyBTMaxLeaf + 1]int64
	var tmpHi [readyBTMaxLeaf + 1]uint64
	var tmpLo [readyBTMaxLeaf + 1]uint64
	var tmpW [readyBTMaxLeaf + 1]uint64
	var tmpV [readyBTMaxLeaf + 1]V

	copy(tmpMin[:pos], lf.minAt[:pos])
	copy(tmpHi[:pos], lf.hi[:pos])
	copy(tmpLo[:pos], lf.lo[:pos])
	copy(tmpW[:pos], lf.weight[:pos])
	copy(tmpV[:pos], lf.vals[:pos])

	tmpMin[pos] = k.minAt
	tmpHi[pos] = k.hi
	tmpLo[pos] = k.lo
	tmpW[pos] = w
	tmpV[pos] = v

	copy(tmpMin[pos+1:], lf.minAt[pos:lf.n])
	copy(tmpHi[pos+1:], lf.hi[pos:lf.n])
	copy(tmpLo[pos+1:], lf.lo[pos:lf.n])
	copy(tmpW[pos+1:], lf.weight[pos:lf.n])
	copy(tmpV[pos+1:], lf.vals[pos:lf.n])

	total := readyBTMaxLeaf + 1
	mid := total / 2
	r := &readyBTLeaf[V]{n: total - mid}

	lf.n = mid
	var lw, rw uint64
	for i := range mid {
		lf.minAt[i] = tmpMin[i]
		lf.hi[i] = tmpHi[i]
		lf.lo[i] = tmpLo[i]
		lf.weight[i] = tmpW[i]
		lf.vals[i] = tmpV[i]
		lw += tmpW[i]
	}
	var zero V
	for i := mid; i < readyBTMaxLeaf; i++ {
		lf.vals[i] = zero
	}
	for i := range r.n {
		r.minAt[i] = tmpMin[mid+i]
		r.hi[i] = tmpHi[mid+i]
		r.lo[i] = tmpLo[mid+i]
		r.weight[i] = tmpW[mid+i]
		r.vals[i] = tmpV[mid+i]
		rw += tmpW[mid+i]
	}
	lf.totalWeight = lw
	r.totalWeight = rw

	// Link r immediately after lf in the doubly-linked leaf chain.
	r.prev = lf
	r.next = lf.next
	if lf.next != nil {
		lf.next.prev = r
	} else {
		t.rightmost = r
	}
	lf.next = r

	return r, leafMinKey(r), true
}

func (t *readyWeightTree[V]) insertIntoInternal(nd *readyBTInternal[V], k readyTreeKey, v V, w uint64) (*readyBTInternal[V], readyTreeKey, bool) {
	idx := internalSearch(nd, k)

	if nd.childIsLeaf {
		oldW := nd.childWeight[idx]
		childRight, childSep, ins := t.insertIntoLeaf(nd.leafChildren[idx], k, v, w)
		newW := nd.leafChildren[idx].totalWeight
		nd.childWeight[idx] = newW
		nd.totalWeight += newW - oldW
		if childRight == nil {
			return nil, readyTreeKey{}, ins
		}
		if nd.n < readyBTMaxInternal {
			for i := nd.n; i > idx+1; i-- {
				nd.leafChildren[i] = nd.leafChildren[i-1]
				nd.childWeight[i] = nd.childWeight[i-1]
			}
			for i := nd.n - 1; i > idx; i-- {
				nd.sepMinAt[i] = nd.sepMinAt[i-1]
				nd.sepHi[i] = nd.sepHi[i-1]
				nd.sepLo[i] = nd.sepLo[i-1]
			}
			nd.leafChildren[idx+1] = childRight
			nd.childWeight[idx+1] = childRight.totalWeight
			nd.sepMinAt[idx] = childSep.minAt
			nd.sepHi[idx] = childSep.hi
			nd.sepLo[idx] = childSep.lo
			nd.n++
			nd.totalWeight += childRight.totalWeight
			return nil, readyTreeKey{}, ins
		}

		// Split leaf-parent internal node.
		var tmpC [readyBTMaxInternal + 1]*readyBTLeaf[V]
		var tmpCW [readyBTMaxInternal + 1]uint64
		var tmpSM [readyBTMaxInternal]int64
		var tmpSH [readyBTMaxInternal]uint64
		var tmpSL [readyBTMaxInternal]uint64

		copy(tmpC[:idx+1], nd.leafChildren[:idx+1])
		copy(tmpCW[:idx+1], nd.childWeight[:idx+1])
		tmpC[idx+1] = childRight
		tmpCW[idx+1] = childRight.totalWeight
		copy(tmpC[idx+2:], nd.leafChildren[idx+1:nd.n])
		copy(tmpCW[idx+2:], nd.childWeight[idx+1:nd.n])

		copy(tmpSM[:idx], nd.sepMinAt[:idx])
		copy(tmpSH[:idx], nd.sepHi[:idx])
		copy(tmpSL[:idx], nd.sepLo[:idx])
		tmpSM[idx] = childSep.minAt
		tmpSH[idx] = childSep.hi
		tmpSL[idx] = childSep.lo
		copy(tmpSM[idx+1:], nd.sepMinAt[idx:nd.n-1])
		copy(tmpSH[idx+1:], nd.sepHi[idx:nd.n-1])
		copy(tmpSL[idx+1:], nd.sepLo[idx:nd.n-1])

		totalC := readyBTMaxInternal + 1
		mid := totalC / 2
		r := &readyBTInternal[V]{childIsLeaf: true, n: totalC - mid}
		nd.n = mid
		var lw, rw uint64
		for i := range mid {
			nd.leafChildren[i] = tmpC[i]
			nd.childWeight[i] = tmpCW[i]
			lw += tmpCW[i]
		}
		for i := range mid - 1 {
			nd.sepMinAt[i] = tmpSM[i]
			nd.sepHi[i] = tmpSH[i]
			nd.sepLo[i] = tmpSL[i]
		}
		for i := mid; i < readyBTMaxInternal; i++ {
			nd.leafChildren[i] = nil
		}
		for i := range r.n {
			r.leafChildren[i] = tmpC[mid+i]
			r.childWeight[i] = tmpCW[mid+i]
			rw += tmpCW[mid+i]
		}
		for i := range r.n - 1 {
			r.sepMinAt[i] = tmpSM[mid+i]
			r.sepHi[i] = tmpSH[mid+i]
			r.sepLo[i] = tmpSL[mid+i]
		}
		nd.totalWeight = lw
		r.totalWeight = rw
		promoted := readyTreeKey{minAt: tmpSM[mid-1], hi: tmpSH[mid-1], lo: tmpSL[mid-1]}
		return r, promoted, ins
	}

	// Internal node with internal children.
	oldW := nd.childWeight[idx]
	childRight, childSep, ins := t.insertIntoInternal(nd.intChildren[idx], k, v, w)
	newW := nd.intChildren[idx].totalWeight
	nd.childWeight[idx] = newW
	nd.totalWeight += newW - oldW
	if childRight == nil {
		return nil, readyTreeKey{}, ins
	}
	if nd.n < readyBTMaxInternal {
		for i := nd.n; i > idx+1; i-- {
			nd.intChildren[i] = nd.intChildren[i-1]
			nd.childWeight[i] = nd.childWeight[i-1]
		}
		for i := nd.n - 1; i > idx; i-- {
			nd.sepMinAt[i] = nd.sepMinAt[i-1]
			nd.sepHi[i] = nd.sepHi[i-1]
			nd.sepLo[i] = nd.sepLo[i-1]
		}
		nd.intChildren[idx+1] = childRight
		nd.childWeight[idx+1] = childRight.totalWeight
		nd.sepMinAt[idx] = childSep.minAt
		nd.sepHi[idx] = childSep.hi
		nd.sepLo[idx] = childSep.lo
		nd.n++
		nd.totalWeight += childRight.totalWeight
		return nil, readyTreeKey{}, ins
	}

	var tmpC [readyBTMaxInternal + 1]*readyBTInternal[V]
	var tmpCW [readyBTMaxInternal + 1]uint64
	var tmpSM [readyBTMaxInternal]int64
	var tmpSH [readyBTMaxInternal]uint64
	var tmpSL [readyBTMaxInternal]uint64

	copy(tmpC[:idx+1], nd.intChildren[:idx+1])
	copy(tmpCW[:idx+1], nd.childWeight[:idx+1])
	tmpC[idx+1] = childRight
	tmpCW[idx+1] = childRight.totalWeight
	copy(tmpC[idx+2:], nd.intChildren[idx+1:nd.n])
	copy(tmpCW[idx+2:], nd.childWeight[idx+1:nd.n])

	copy(tmpSM[:idx], nd.sepMinAt[:idx])
	copy(tmpSH[:idx], nd.sepHi[:idx])
	copy(tmpSL[:idx], nd.sepLo[:idx])
	tmpSM[idx] = childSep.minAt
	tmpSH[idx] = childSep.hi
	tmpSL[idx] = childSep.lo
	copy(tmpSM[idx+1:], nd.sepMinAt[idx:nd.n-1])
	copy(tmpSH[idx+1:], nd.sepHi[idx:nd.n-1])
	copy(tmpSL[idx+1:], nd.sepLo[idx:nd.n-1])

	totalC := readyBTMaxInternal + 1
	mid := totalC / 2
	r := &readyBTInternal[V]{childIsLeaf: false, n: totalC - mid}
	nd.n = mid
	var lw, rw uint64
	for i := range mid {
		nd.intChildren[i] = tmpC[i]
		nd.childWeight[i] = tmpCW[i]
		lw += tmpCW[i]
	}
	for i := range mid - 1 {
		nd.sepMinAt[i] = tmpSM[i]
		nd.sepHi[i] = tmpSH[i]
		nd.sepLo[i] = tmpSL[i]
	}
	for i := mid; i < readyBTMaxInternal; i++ {
		nd.intChildren[i] = nil
	}
	for i := range r.n {
		r.intChildren[i] = tmpC[mid+i]
		r.childWeight[i] = tmpCW[mid+i]
		rw += tmpCW[mid+i]
	}
	for i := range r.n - 1 {
		r.sepMinAt[i] = tmpSM[mid+i]
		r.sepHi[i] = tmpSH[mid+i]
		r.sepLo[i] = tmpSL[mid+i]
	}
	nd.totalWeight = lw
	r.totalWeight = rw
	promoted := readyTreeKey{minAt: tmpSM[mid-1], hi: tmpSH[mid-1], lo: tmpSL[mid-1]}
	return r, promoted, ins
}

func (t *readyWeightTree[V]) updateWeight(k readyTreeKey, newW uint64) bool {
	if t.count == 0 {
		return false
	}
	if t.rootLeaf != nil {
		pos := leafSearch(t.rootLeaf, k)
		if pos >= t.rootLeaf.n || t.rootLeaf.minAt[pos] != k.minAt || t.rootLeaf.hi[pos] != k.hi || t.rootLeaf.lo[pos] != k.lo {
			return false
		}
		diff := newW - t.rootLeaf.weight[pos]
		if diff == 0 {
			return true
		}
		t.rootLeaf.weight[pos] = newW
		t.rootLeaf.totalWeight += diff
		t.bumpVer()
		return true
	}

	var path [16]*readyBTInternal[V]
	var cidx [16]int
	depth := 0
	cur := t.rootInternal
	for {
		idx := internalSearch(cur, k)
		path[depth] = cur
		cidx[depth] = idx
		depth++
		if cur.childIsLeaf {
			lf := cur.leafChildren[idx]
			pos := leafSearch(lf, k)
			if pos >= lf.n || lf.minAt[pos] != k.minAt || lf.hi[pos] != k.hi || lf.lo[pos] != k.lo {
				return false
			}
			diff := newW - lf.weight[pos]
			if diff == 0 {
				return true
			}
			lf.weight[pos] = newW
			lf.totalWeight += diff
			for d := depth - 1; d >= 0; d-- {
				p := path[d]
				p.childWeight[cidx[d]] += diff
				p.totalWeight += diff
			}
			t.bumpVer()
			return true
		}
		cur = cur.intChildren[idx]
	}
}

func (t *readyWeightTree[V]) delete(k readyTreeKey) bool {
	if t.count == 0 {
		return false
	}
	if t.rootLeaf != nil {
		if !deleteFromLeaf(t.rootLeaf, k) {
			return false
		}
		t.count--
		t.bumpVer()
		if t.rootLeaf.n == 0 {
			t.rootLeaf = nil
			t.leftmost = nil
			t.rightmost = nil
		}
		return true
	}

	if !t.deleteFromInternal(t.rootInternal, k) {
		return false
	}
	t.count--
	t.bumpVer()
	if t.rootInternal.n == 1 {
		if t.rootInternal.childIsLeaf {
			t.rootLeaf = t.rootInternal.leafChildren[0]
			t.rootInternal = nil
		} else {
			t.rootInternal = t.rootInternal.intChildren[0]
		}
	}
	return true
}

func deleteFromLeaf[V comparable](lf *readyBTLeaf[V], k readyTreeKey) bool {
	pos := leafSearch(lf, k)
	if pos >= lf.n || lf.minAt[pos] != k.minAt || lf.hi[pos] != k.hi || lf.lo[pos] != k.lo {
		return false
	}
	lf.totalWeight -= lf.weight[pos]
	for i := pos; i < lf.n-1; i++ {
		lf.minAt[i] = lf.minAt[i+1]
		lf.hi[i] = lf.hi[i+1]
		lf.lo[i] = lf.lo[i+1]
		lf.weight[i] = lf.weight[i+1]
		lf.vals[i] = lf.vals[i+1]
	}
	var zero V
	lf.vals[lf.n-1] = zero
	lf.n--
	return true
}

func (t *readyWeightTree[V]) deleteFromInternal(nd *readyBTInternal[V], k readyTreeKey) bool {
	idx := internalSearch(nd, k)

	if nd.childIsLeaf {
		child := nd.leafChildren[idx]
		oldW := nd.childWeight[idx]
		if !deleteFromLeaf(child, k) {
			return false
		}
		newW := child.totalWeight
		nd.childWeight[idx] = newW
		nd.totalWeight += newW - oldW
		if idx > 0 && child.n > 0 {
			mk := leafMinKey(child)
			nd.sepMinAt[idx-1] = mk.minAt
			nd.sepHi[idx-1] = mk.hi
			nd.sepLo[idx-1] = mk.lo
		}
		if child.n >= readyBTMinLeaf {
			return true
		}

		// Borrow from left leaf sibling.
		if idx > 0 {
			left := nd.leafChildren[idx-1]
			if left.n > readyBTMinLeaf {
				for i := child.n; i > 0; i-- {
					child.minAt[i] = child.minAt[i-1]
					child.hi[i] = child.hi[i-1]
					child.lo[i] = child.lo[i-1]
					child.weight[i] = child.weight[i-1]
					child.vals[i] = child.vals[i-1]
				}
				li := left.n - 1
				w := left.weight[li]
				child.minAt[0] = left.minAt[li]
				child.hi[0] = left.hi[li]
				child.lo[0] = left.lo[li]
				child.weight[0] = w
				child.vals[0] = left.vals[li]
				var zero V
				left.vals[li] = zero
				left.n--
				left.totalWeight -= w
				child.n++
				child.totalWeight += w
				nd.childWeight[idx-1] = left.totalWeight
				nd.childWeight[idx] = child.totalWeight
				nd.sepMinAt[idx-1] = child.minAt[0]
				nd.sepHi[idx-1] = child.hi[0]
				nd.sepLo[idx-1] = child.lo[0]
				return true
			}
		}

		// Borrow from right leaf sibling.
		if idx < nd.n-1 {
			right := nd.leafChildren[idx+1]
			if right.n > readyBTMinLeaf {
				w := right.weight[0]
				child.minAt[child.n] = right.minAt[0]
				child.hi[child.n] = right.hi[0]
				child.lo[child.n] = right.lo[0]
				child.weight[child.n] = w
				child.vals[child.n] = right.vals[0]
				child.n++
				child.totalWeight += w
				for i := range right.n - 1 {
					right.minAt[i] = right.minAt[i+1]
					right.hi[i] = right.hi[i+1]
					right.lo[i] = right.lo[i+1]
					right.weight[i] = right.weight[i+1]
					right.vals[i] = right.vals[i+1]
				}
				var zero V
				right.vals[right.n-1] = zero
				right.n--
				right.totalWeight -= w
				nd.childWeight[idx] = child.totalWeight
				nd.childWeight[idx+1] = right.totalWeight
				nd.sepMinAt[idx] = right.minAt[0]
				nd.sepHi[idx] = right.hi[0]
				nd.sepLo[idx] = right.lo[0]
				return true
			}
		}

		// Merge leaf with sibling (always merge right into left).
		mergeIdx := idx
		if idx == nd.n-1 {
			mergeIdx = idx - 1
		}
		left := nd.leafChildren[mergeIdx]
		right := nd.leafChildren[mergeIdx+1]
		for i := range right.n {
			dst := left.n + i
			left.minAt[dst] = right.minAt[i]
			left.hi[dst] = right.hi[i]
			left.lo[dst] = right.lo[i]
			left.weight[dst] = right.weight[i]
			left.vals[dst] = right.vals[i]
		}
		left.n += right.n
		left.totalWeight += right.totalWeight

		// Unlink right from the doubly-linked leaf chain.
		left.next = right.next
		if right.next != nil {
			right.next.prev = left
		} else {
			t.rightmost = left
		}
		right.prev = nil
		right.next = nil

		nd.childWeight[mergeIdx] = left.totalWeight
		for i := mergeIdx + 1; i < nd.n-1; i++ {
			nd.leafChildren[i] = nd.leafChildren[i+1]
			nd.childWeight[i] = nd.childWeight[i+1]
		}
		for i := mergeIdx; i < nd.n-2; i++ {
			nd.sepMinAt[i] = nd.sepMinAt[i+1]
			nd.sepHi[i] = nd.sepHi[i+1]
			nd.sepLo[i] = nd.sepLo[i+1]
		}
		nd.leafChildren[nd.n-1] = nil
		nd.n--
		return true
	}

	// Internal node with internal children.
	child := nd.intChildren[idx]
	oldW := nd.childWeight[idx]
	if !t.deleteFromInternal(child, k) {
		return false
	}
	newW := child.totalWeight
	nd.childWeight[idx] = newW
	nd.totalWeight += newW - oldW
	if idx > 0 && child.n > 0 {
		mk := internalMinKey(child)
		nd.sepMinAt[idx-1] = mk.minAt
		nd.sepHi[idx-1] = mk.hi
		nd.sepLo[idx-1] = mk.lo
	}
	if child.n >= readyBTMinInternal {
		return true
	}

	// Borrow from left internal sibling.
	if idx > 0 {
		left := nd.intChildren[idx-1]
		if left.n > readyBTMinInternal {
			for i := child.n; i > 0; i-- {
				if child.childIsLeaf {
					child.leafChildren[i] = child.leafChildren[i-1]
				} else {
					child.intChildren[i] = child.intChildren[i-1]
				}
				child.childWeight[i] = child.childWeight[i-1]
			}
			for i := child.n - 1; i > 0; i-- {
				child.sepMinAt[i] = child.sepMinAt[i-1]
				child.sepHi[i] = child.sepHi[i-1]
				child.sepLo[i] = child.sepLo[i-1]
			}
			child.sepMinAt[0] = nd.sepMinAt[idx-1]
			child.sepHi[0] = nd.sepHi[idx-1]
			child.sepLo[0] = nd.sepLo[idx-1]
			li := left.n - 1
			w := left.childWeight[li]
			if child.childIsLeaf {
				child.leafChildren[0] = left.leafChildren[li]
				left.leafChildren[li] = nil
			} else {
				child.intChildren[0] = left.intChildren[li]
				left.intChildren[li] = nil
			}
			child.childWeight[0] = w
			nd.sepMinAt[idx-1] = left.sepMinAt[li-1]
			nd.sepHi[idx-1] = left.sepHi[li-1]
			nd.sepLo[idx-1] = left.sepLo[li-1]
			left.n--
			left.totalWeight -= w
			child.n++
			child.totalWeight += w
			nd.childWeight[idx-1] = left.totalWeight
			nd.childWeight[idx] = child.totalWeight
			return true
		}
	}

	// Borrow from right internal sibling.
	if idx < nd.n-1 {
		right := nd.intChildren[idx+1]
		if right.n > readyBTMinInternal {
			w := right.childWeight[0]
			child.sepMinAt[child.n-1] = nd.sepMinAt[idx]
			child.sepHi[child.n-1] = nd.sepHi[idx]
			child.sepLo[child.n-1] = nd.sepLo[idx]
			if child.childIsLeaf {
				child.leafChildren[child.n] = right.leafChildren[0]
			} else {
				child.intChildren[child.n] = right.intChildren[0]
			}
			child.childWeight[child.n] = w
			child.n++
			child.totalWeight += w
			nd.sepMinAt[idx] = right.sepMinAt[0]
			nd.sepHi[idx] = right.sepHi[0]
			nd.sepLo[idx] = right.sepLo[0]
			for i := range right.n - 1 {
				if right.childIsLeaf {
					right.leafChildren[i] = right.leafChildren[i+1]
				} else {
					right.intChildren[i] = right.intChildren[i+1]
				}
				right.childWeight[i] = right.childWeight[i+1]
			}
			for i := range right.n - 2 {
				right.sepMinAt[i] = right.sepMinAt[i+1]
				right.sepHi[i] = right.sepHi[i+1]
				right.sepLo[i] = right.sepLo[i+1]
			}
			if right.childIsLeaf {
				right.leafChildren[right.n-1] = nil
			} else {
				right.intChildren[right.n-1] = nil
			}
			right.n--
			right.totalWeight -= w
			nd.childWeight[idx] = child.totalWeight
			nd.childWeight[idx+1] = right.totalWeight
			return true
		}
	}

	// Merge internal sibling (right into left).
	mergeIdx := idx
	if idx == nd.n-1 {
		mergeIdx = idx - 1
	}
	left := nd.intChildren[mergeIdx]
	right := nd.intChildren[mergeIdx+1]
	left.sepMinAt[left.n-1] = nd.sepMinAt[mergeIdx]
	left.sepHi[left.n-1] = nd.sepHi[mergeIdx]
	left.sepLo[left.n-1] = nd.sepLo[mergeIdx]
	for i := range right.n {
		if left.childIsLeaf {
			left.leafChildren[left.n+i] = right.leafChildren[i]
		} else {
			left.intChildren[left.n+i] = right.intChildren[i]
		}
		left.childWeight[left.n+i] = right.childWeight[i]
	}
	for i := range right.n - 1 {
		left.sepMinAt[left.n+i] = right.sepMinAt[i]
		left.sepHi[left.n+i] = right.sepHi[i]
		left.sepLo[left.n+i] = right.sepLo[i]
	}
	left.n += right.n
	left.totalWeight += right.totalWeight

	nd.childWeight[mergeIdx] = left.totalWeight
	for i := mergeIdx + 1; i < nd.n-1; i++ {
		nd.intChildren[i] = nd.intChildren[i+1]
		nd.childWeight[i] = nd.childWeight[i+1]
	}
	for i := mergeIdx; i < nd.n-2; i++ {
		nd.sepMinAt[i] = nd.sepMinAt[i+1]
		nd.sepHi[i] = nd.sepHi[i+1]
		nd.sepLo[i] = nd.sepLo[i+1]
	}
	nd.intChildren[nd.n-1] = nil
	nd.n--
	return true
}

// prefixWeight returns the exact sum of weights of all entries with
// key.minAt <= cutoffMS. Relies on the minAt-primary sort invariant so all due
// entries occupy a contiguous prefix of the tree.
func (t *readyWeightTree[V]) prefixWeight(cutoffMS int64) uint64 {
	if t.count == 0 {
		return 0
	}
	if cutoffMS < t.leftmost.minAt[0] {
		return 0
	}
	if cutoffMS >= t.rightmost.minAt[t.rightmost.n-1] {
		return t.totalWeight()
	}
	if t.hasCachedPrefix && t.cachedVer == t.ver && t.cachedCutoffMS == cutoffMS {
		return t.cachedDueWeight
	}

	var acc uint64
	var lf *readyBTLeaf[V]
	if t.rootLeaf != nil {
		lf = t.rootLeaf
	} else {
		cur := t.rootInternal
		for {
			// Every entry in child i is strictly less than sep[i], so if
			// sepMinAt[i] <= cutoffMS then all entries in child i have
			// minAt <= cutoffMS and can be summed in O(1).
			i := 0
			nSep := cur.n - 1
			for i < nSep && cur.sepMinAt[i] <= cutoffMS {
				acc += cur.childWeight[i]
				i++
			}
			if cur.childIsLeaf {
				lf = cur.leafChildren[i]
				break
			}
			cur = cur.intChildren[i]
		}
	}
	for i := 0; i < lf.n && lf.minAt[i] <= cutoffMS; i++ {
		acc += lf.weight[i]
	}
	t.hasCachedPrefix = true
	t.cachedVer = t.ver
	t.cachedCutoffMS = cutoffMS
	t.cachedDueWeight = acc
	return acc
}

// findByWeight returns the first entry in key order whose cumulative weight
// strictly exceeds target (0 <= target < totalWeight). When target is drawn
// from [0, prefixWeight(cutoffMS)) and all weights are >= 1, the returned
// entry is guaranteed to have key.minAt <= cutoffMS.
func (t *readyWeightTree[V]) findByWeight(target uint64) V {
	if t.count == 0 {
		var zero V
		return zero
	}
	var lf *readyBTLeaf[V]
	if t.rootLeaf != nil {
		lf = t.rootLeaf
	} else {
		cur := t.rootInternal
		for {
			idx := cur.n - 1
			for i := range cur.n - 1 {
				w := cur.childWeight[i]
				if target < w {
					idx = i
					break
				}
				target -= w
			}
			if cur.childIsLeaf {
				lf = cur.leafChildren[idx]
				break
			}
			cur = cur.intChildren[idx]
		}
	}
	for i := range lf.n - 1 {
		w := lf.weight[i]
		if target < w {
			return lf.vals[i]
		}
		target -= w
	}
	return lf.vals[lf.n-1]
}

// refreshWeights recomputes every leaf entry's weight in-place via fn and
// updates all internal subtree sums bottom-up in O(N) with zero allocations.
func (t *readyWeightTree[V]) refreshWeights(fn func(V) uint64) {
	if t.count == 0 {
		return
	}
	if t.rootLeaf != nil {
		refreshLeafWeights(t.rootLeaf, fn)
		t.bumpVer()
		return
	}
	refreshInternalWeights(t.rootInternal, fn)
	t.bumpVer()
}

func refreshLeafWeights[V comparable](lf *readyBTLeaf[V], fn func(V) uint64) uint64 {
	var sum uint64
	for i := range lf.n {
		w := fn(lf.vals[i])
		lf.weight[i] = w
		sum += w
	}
	lf.totalWeight = sum
	return sum
}

func refreshInternalWeights[V comparable](nd *readyBTInternal[V], fn func(V) uint64) uint64 {
	var sum uint64
	if nd.childIsLeaf {
		for i := range nd.n {
			w := refreshLeafWeights(nd.leafChildren[i], fn)
			nd.childWeight[i] = w
			sum += w
		}
	} else {
		for i := range nd.n {
			w := refreshInternalWeights(nd.intChildren[i], fn)
			nd.childWeight[i] = w
			sum += w
		}
	}
	nd.totalWeight = sum
	return sum
}

// forEach visits every entry in ascending key order until fn returns false.
func (t *readyWeightTree[V]) forEach(fn func(V) bool) {
	for lf := t.leftmost; lf != nil; lf = lf.next {
		for i := range lf.n {
			if !fn(lf.vals[i]) {
				return
			}
		}
	}
}

// forEachReverse visits every entry in descending key order until fn returns
// false. Used for O(rotCap) scope-eviction scans without mutating the index.
func (t *readyWeightTree[V]) forEachReverse(fn func(V) bool) {
	for lf := t.rightmost; lf != nil; lf = lf.prev {
		for i := lf.n - 1; i >= 0; i-- {
			if !fn(lf.vals[i]) {
				return
			}
		}
	}
}

// forEachDue visits every entry with key.minAt <= cutoffMS in ascending key
// order, passing the entry and its indexed weight, until fn returns false.
func (t *readyWeightTree[V]) forEachDue(cutoffMS int64, fn func(V, uint64) bool) {
	for lf := t.leftmost; lf != nil; lf = lf.next {
		for i := range lf.n {
			if lf.minAt[i] > cutoffMS {
				return
			}
			if !fn(lf.vals[i], lf.weight[i]) {
				return
			}
		}
	}
}

// verify exhaustively checks all structural, ordering, prefix-partition,
// weight-sum, leaf-chain, and prefix-cache invariants in O(N). Intended for
// tests and VerifyInvariants — never call on production hot paths.
func (t *readyWeightTree[V]) verify(wantKey func(V) readyTreeKey, wantWeight func(V) uint64) error {
	if t.count == 0 {
		if t.rootLeaf != nil || t.rootInternal != nil || t.leftmost != nil || t.rightmost != nil {
			return fmt.Errorf("readyWeightTree: count=0 but pointers non-nil (rootLeaf=%v rootInt=%v left=%v right=%v)",
				t.rootLeaf != nil, t.rootInternal != nil, t.leftmost != nil, t.rightmost != nil)
		}
		return nil
	}
	if (t.rootLeaf != nil) == (t.rootInternal != nil) {
		return fmt.Errorf("readyWeightTree: rootLeaf (%v) and rootInternal (%v) must be mutually exclusive",
			t.rootLeaf != nil, t.rootInternal != nil)
	}

	var (
		totalEntries int
		leaves       []*readyBTLeaf[V]
		prevKey      readyTreeKey
		hasPrev      bool
		cachedSum    uint64
		checkCache   = t.hasCachedPrefix && t.cachedVer == t.ver
	)

	verifyLeaf := func(lf *readyBTLeaf[V], isRoot bool) (uint64, readyTreeKey, error) {
		if lf == nil {
			return 0, readyTreeKey{}, fmt.Errorf("readyWeightTree: nil leaf")
		}
		if isRoot {
			if lf.n < 1 || lf.n > readyBTMaxLeaf {
				return 0, readyTreeKey{}, fmt.Errorf("readyWeightTree: root leaf n=%d out of [1,%d]", lf.n, readyBTMaxLeaf)
			}
		} else if lf.n < readyBTMinLeaf || lf.n > readyBTMaxLeaf {
			return 0, readyTreeKey{}, fmt.Errorf("readyWeightTree: leaf n=%d out of [%d,%d]", lf.n, readyBTMinLeaf, readyBTMaxLeaf)
		}
		var sum uint64
		for i := range lf.n {
			k := readyTreeKey{minAt: lf.minAt[i], hi: lf.hi[i], lo: lf.lo[i]}
			if wantKey != nil {
				wk := wantKey(lf.vals[i])
				if !k.eq(wk) {
					return 0, readyTreeKey{}, fmt.Errorf("readyWeightTree: leaf[%d] key %+v != want %+v", i, k, wk)
				}
			}
			// Explicit check of the minAt-primary prefix invariant.
			if hasPrev {
				if k.minAt < prevKey.minAt {
					return 0, readyTreeKey{}, fmt.Errorf("readyWeightTree: minAt prefix order violated (%d < %d)", k.minAt, prevKey.minAt)
				}
				if !prevKey.less(k) {
					return 0, readyTreeKey{}, fmt.Errorf("readyWeightTree: strict key order violated (%+v >= %+v)", prevKey, k)
				}
			}
			prevKey = k
			hasPrev = true

			w := lf.weight[i]
			if w == 0 {
				return 0, readyTreeKey{}, fmt.Errorf("readyWeightTree: zero weight at leaf[%d]", i)
			}
			if wantWeight != nil {
				if ww := wantWeight(lf.vals[i]); w != ww {
					return 0, readyTreeKey{}, fmt.Errorf("readyWeightTree: leaf[%d] weight=%d, want %d", i, w, ww)
				}
			}
			sum += w
			if checkCache && k.minAt <= t.cachedCutoffMS {
				cachedSum += w
			}
			totalEntries++
		}
		if sum != lf.totalWeight {
			return 0, readyTreeKey{}, fmt.Errorf("readyWeightTree: leaf totalWeight=%d, want %d", lf.totalWeight, sum)
		}
		var zero V
		for i := lf.n; i < readyBTMaxLeaf; i++ {
			if lf.vals[i] != zero {
				return 0, readyTreeKey{}, fmt.Errorf("readyWeightTree: leaf unused slot %d retains non-zero value", i)
			}
		}
		leaves = append(leaves, lf)
		return sum, leafMinKey(lf), nil
	}

	var verifyInternal func(nd *readyBTInternal[V], isRoot bool, depth int) (uint64, readyTreeKey, int, error)
	verifyInternal = func(nd *readyBTInternal[V], isRoot bool, depth int) (uint64, readyTreeKey, int, error) {
		if nd == nil {
			return 0, readyTreeKey{}, 0, fmt.Errorf("readyWeightTree: nil internal node")
		}
		minN := readyBTMinInternal
		if isRoot {
			minN = 2
		}
		if nd.n < minN || nd.n > readyBTMaxInternal {
			return 0, readyTreeKey{}, 0, fmt.Errorf("readyWeightTree: internal n=%d out of [%d,%d]", nd.n, minN, readyBTMaxInternal)
		}
		var (
			sum       uint64
			firstKey  readyTreeKey
			leafDepth = -1
		)
		for i := range nd.n {
			var (
				cw  uint64
				ck  readyTreeKey
				ld  int
				err error
			)
			if nd.childIsLeaf {
				cw, ck, err = verifyLeaf(nd.leafChildren[i], false)
				ld = depth + 1
			} else {
				cw, ck, ld, err = verifyInternal(nd.intChildren[i], false, depth+1)
			}
			if err != nil {
				return 0, readyTreeKey{}, 0, err
			}
			if cw != nd.childWeight[i] {
				return 0, readyTreeKey{}, 0, fmt.Errorf("readyWeightTree: internal childWeight[%d]=%d, want %d", i, nd.childWeight[i], cw)
			}
			if i == 0 {
				firstKey = ck
				leafDepth = ld
			} else {
				if ld != leafDepth {
					return 0, readyTreeKey{}, 0, fmt.Errorf("readyWeightTree: unbalanced leaf depths (%d vs %d)", ld, leafDepth)
				}
				sk := readyTreeKey{minAt: nd.sepMinAt[i-1], hi: nd.sepHi[i-1], lo: nd.sepLo[i-1]}
				if !sk.eq(ck) {
					return 0, readyTreeKey{}, 0, fmt.Errorf("readyWeightTree: sep[%d]=%+v != child min %+v", i-1, sk, ck)
				}
			}
			sum += cw
		}
		if sum != nd.totalWeight {
			return 0, readyTreeKey{}, 0, fmt.Errorf("readyWeightTree: internal totalWeight=%d, want %d", nd.totalWeight, sum)
		}
		for i := range readyBTMaxInternal {
			if nd.childIsLeaf {
				if nd.intChildren[i] != nil {
					return 0, readyTreeKey{}, 0, fmt.Errorf("readyWeightTree: leaf-parent internal retains intChildren[%d]", i)
				}
				if i >= nd.n && nd.leafChildren[i] != nil {
					return 0, readyTreeKey{}, 0, fmt.Errorf("readyWeightTree: internal unused leafChildren[%d] non-nil", i)
				}
			} else {
				if nd.leafChildren[i] != nil {
					return 0, readyTreeKey{}, 0, fmt.Errorf("readyWeightTree: internal-parent retains leafChildren[%d]", i)
				}
				if i >= nd.n && nd.intChildren[i] != nil {
					return 0, readyTreeKey{}, 0, fmt.Errorf("readyWeightTree: internal unused intChildren[%d] non-nil", i)
				}
			}
		}
		return sum, firstKey, leafDepth, nil
	}

	if t.rootLeaf != nil {
		if _, _, err := verifyLeaf(t.rootLeaf, true); err != nil {
			return err
		}
	} else {
		if _, _, _, err := verifyInternal(t.rootInternal, true, 0); err != nil {
			return err
		}
	}

	if totalEntries != t.count {
		return fmt.Errorf("readyWeightTree: counted %d entries != count %d", totalEntries, t.count)
	}
	if len(leaves) == 0 || t.leftmost != leaves[0] || t.rightmost != leaves[len(leaves)-1] {
		return fmt.Errorf("readyWeightTree: leftmost/rightmost leaf pointer mismatch")
	}
	for i, lf := range leaves {
		var wantPrev, wantNext *readyBTLeaf[V]
		if i > 0 {
			wantPrev = leaves[i-1]
		}
		if i < len(leaves)-1 {
			wantNext = leaves[i+1]
		}
		if lf.prev != wantPrev || lf.next != wantNext {
			return fmt.Errorf("readyWeightTree: leaf chain broken at leaf %d", i)
		}
	}
	if checkCache && t.cachedDueWeight != cachedSum {
		return fmt.Errorf("readyWeightTree: stale cachedDueWeight=%d != actual %d at cutoff=%d",
			t.cachedDueWeight, cachedSum, t.cachedCutoffMS)
	}
	return nil
}
