package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	memBTreeDegree      = 16
	memBTreeMinKeys     = memBTreeDegree - 1
	memBTreeMaxKeys     = 2*memBTreeDegree - 1
	memBTreeMaxChildren = 2 * memBTreeDegree
)

type memBTreeNode[K, V any] struct {
	leaf     bool
	n        int
	keys     [memBTreeMaxKeys]K
	vals     [memBTreeMaxKeys]V
	children [memBTreeMaxChildren]*memBTreeNode[K, V]
}

// memBTree is a compact, zero-dependency generic B-tree providing O(log M)
// point lookup, insertion, deletion, and forward range iteration. Vacated node
// slots are zeroed immediately so deleted entries never retain references.
type memBTree[K, V any] struct {
	cmp    func(a, b K) int
	root   *memBTreeNode[K, V]
	length int
}

func newMemBTree[K, V any](cmp func(a, b K) int) *memBTree[K, V] {
	return &memBTree[K, V]{cmp: cmp}
}

func (t *memBTree[K, V]) Len() int {
	if t == nil {
		return 0
	}
	return t.length
}

func (t *memBTree[K, V]) Clear() {
	if t == nil {
		return
	}
	t.root = nil
	t.length = 0
}

func (t *memBTree[K, V]) find(x *memBTreeNode[K, V], k K) (int, bool) {
	lo, hi := 0, x.n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		c := t.cmp(x.keys[mid], k)
		if c < 0 {
			lo = mid + 1
		} else if c > 0 {
			hi = mid
		} else {
			return mid, true
		}
	}
	return lo, false
}

func (t *memBTree[K, V]) Get(k K) (V, bool) {
	var zero V
	if t == nil {
		return zero, false
	}
	x := t.root
	for x != nil {
		i, found := t.find(x, k)
		if found {
			return x.vals[i], true
		}
		if x.leaf {
			return zero, false
		}
		x = x.children[i]
	}
	return zero, false
}

func (t *memBTree[K, V]) splitChild(parent *memBTreeNode[K, V], i int) {
	full := parent.children[i]
	right := &memBTreeNode[K, V]{
		leaf: full.leaf,
		n:    memBTreeMinKeys,
	}
	copy(right.keys[:memBTreeMinKeys], full.keys[memBTreeMinKeys+1:memBTreeMaxKeys])
	copy(right.vals[:memBTreeMinKeys], full.vals[memBTreeMinKeys+1:memBTreeMaxKeys])
	if !full.leaf {
		copy(right.children[:memBTreeDegree], full.children[memBTreeMinKeys+1:memBTreeMaxChildren])
	}

	medK := full.keys[memBTreeMinKeys]
	medV := full.vals[memBTreeMinKeys]

	var zeroK K
	var zeroV V
	for j := memBTreeMinKeys; j < memBTreeMaxKeys; j++ {
		full.keys[j] = zeroK
		full.vals[j] = zeroV
	}
	if !full.leaf {
		for j := memBTreeMinKeys + 1; j < memBTreeMaxChildren; j++ {
			full.children[j] = nil
		}
	}
	full.n = memBTreeMinKeys

	copy(parent.keys[i+1:parent.n+1], parent.keys[i:parent.n])
	copy(parent.vals[i+1:parent.n+1], parent.vals[i:parent.n])
	copy(parent.children[i+2:parent.n+2], parent.children[i+1:parent.n+1])
	parent.keys[i] = medK
	parent.vals[i] = medV
	parent.children[i+1] = right
	parent.n++
}

// Set inserts (k, v) or replaces the existing value for k.
// Returns true iff an existing entry for k was replaced.
func (t *memBTree[K, V]) Set(k K, v V) bool {
	if t.root == nil {
		root := &memBTreeNode[K, V]{leaf: true, n: 1}
		root.keys[0] = k
		root.vals[0] = v
		t.root = root
		t.length = 1
		return false
	}
	if t.root.n == memBTreeMaxKeys {
		newRoot := &memBTreeNode[K, V]{leaf: false, n: 0}
		newRoot.children[0] = t.root
		t.splitChild(newRoot, 0)
		t.root = newRoot
	}
	x := t.root
	for {
		i, found := t.find(x, k)
		if found {
			x.vals[i] = v
			return true
		}
		if x.leaf {
			copy(x.keys[i+1:x.n+1], x.keys[i:x.n])
			copy(x.vals[i+1:x.n+1], x.vals[i:x.n])
			x.keys[i] = k
			x.vals[i] = v
			x.n++
			t.length++
			return false
		}
		if x.children[i].n == memBTreeMaxKeys {
			t.splitChild(x, i)
			c := t.cmp(k, x.keys[i])
			if c == 0 {
				x.vals[i] = v
				return true
			}
			if c > 0 {
				i++
			}
		}
		x = x.children[i]
	}
}

func (t *memBTree[K, V]) borrowFromLeft(parent *memBTreeNode[K, V], i int) {
	child := parent.children[i]
	left := parent.children[i-1]

	copy(child.keys[1:child.n+1], child.keys[0:child.n])
	copy(child.vals[1:child.n+1], child.vals[0:child.n])
	if !child.leaf {
		copy(child.children[1:child.n+2], child.children[0:child.n+1])
		child.children[0] = left.children[left.n]
		left.children[left.n] = nil
	}
	child.keys[0] = parent.keys[i-1]
	child.vals[0] = parent.vals[i-1]
	child.n++

	parent.keys[i-1] = left.keys[left.n-1]
	parent.vals[i-1] = left.vals[left.n-1]

	var zeroK K
	var zeroV V
	left.keys[left.n-1] = zeroK
	left.vals[left.n-1] = zeroV
	left.n--
}

func (t *memBTree[K, V]) borrowFromRight(parent *memBTreeNode[K, V], i int) {
	child := parent.children[i]
	right := parent.children[i+1]

	child.keys[child.n] = parent.keys[i]
	child.vals[child.n] = parent.vals[i]
	if !child.leaf {
		child.children[child.n+1] = right.children[0]
	}
	child.n++

	parent.keys[i] = right.keys[0]
	parent.vals[i] = right.vals[0]

	copy(right.keys[0:right.n-1], right.keys[1:right.n])
	copy(right.vals[0:right.n-1], right.vals[1:right.n])
	if !right.leaf {
		copy(right.children[0:right.n], right.children[1:right.n+1])
		right.children[right.n] = nil
	}
	var zeroK K
	var zeroV V
	right.keys[right.n-1] = zeroK
	right.vals[right.n-1] = zeroV
	right.n--
}

func (t *memBTree[K, V]) mergeChildren(parent *memBTreeNode[K, V], i int) {
	left := parent.children[i]
	right := parent.children[i+1]

	left.keys[left.n] = parent.keys[i]
	left.vals[left.n] = parent.vals[i]
	copy(left.keys[left.n+1:left.n+1+right.n], right.keys[0:right.n])
	copy(left.vals[left.n+1:left.n+1+right.n], right.vals[0:right.n])
	if !left.leaf {
		copy(left.children[left.n+1:left.n+2+right.n], right.children[0:right.n+1])
	}
	left.n += 1 + right.n

	copy(parent.keys[i:parent.n-1], parent.keys[i+1:parent.n])
	copy(parent.vals[i:parent.n-1], parent.vals[i+1:parent.n])
	copy(parent.children[i+1:parent.n], parent.children[i+2:parent.n+1])
	var zeroK K
	var zeroV V
	parent.keys[parent.n-1] = zeroK
	parent.vals[parent.n-1] = zeroV
	parent.children[parent.n] = nil
	parent.n--
}

func (t *memBTree[K, V]) deleteMax(x *memBTreeNode[K, V]) (K, V) {
	for {
		if x.leaf {
			k := x.keys[x.n-1]
			v := x.vals[x.n-1]
			var zeroK K
			var zeroV V
			x.keys[x.n-1] = zeroK
			x.vals[x.n-1] = zeroV
			x.n--
			return k, v
		}
		lastIdx := x.n
		child := x.children[lastIdx]
		if child.n == memBTreeMinKeys {
			if x.children[lastIdx-1].n >= memBTreeDegree {
				t.borrowFromLeft(x, lastIdx)
			} else {
				t.mergeChildren(x, lastIdx-1)
				child = x.children[lastIdx-1]
			}
		}
		x = child
	}
}

func (t *memBTree[K, V]) deleteMin(x *memBTreeNode[K, V]) (K, V) {
	for {
		if x.leaf {
			k := x.keys[0]
			v := x.vals[0]
			copy(x.keys[0:x.n-1], x.keys[1:x.n])
			copy(x.vals[0:x.n-1], x.vals[1:x.n])
			var zeroK K
			var zeroV V
			x.keys[x.n-1] = zeroK
			x.vals[x.n-1] = zeroV
			x.n--
			return k, v
		}
		child := x.children[0]
		if child.n == memBTreeMinKeys {
			if x.children[1].n >= memBTreeDegree {
				t.borrowFromRight(x, 0)
			} else {
				t.mergeChildren(x, 0)
				child = x.children[0]
			}
		}
		x = child
	}
}

func (t *memBTree[K, V]) deleteFrom(x *memBTreeNode[K, V], k K) bool {
	for {
		i, found := t.find(x, k)
		if found {
			if x.leaf {
				copy(x.keys[i:x.n-1], x.keys[i+1:x.n])
				copy(x.vals[i:x.n-1], x.vals[i+1:x.n])
				var zeroK K
				var zeroV V
				x.keys[x.n-1] = zeroK
				x.vals[x.n-1] = zeroV
				x.n--
				return true
			}
			left := x.children[i]
			right := x.children[i+1]
			if left.n >= memBTreeDegree {
				predK, predV := t.deleteMax(left)
				x.keys[i] = predK
				x.vals[i] = predV
				return true
			}
			if right.n >= memBTreeDegree {
				succK, succV := t.deleteMin(right)
				x.keys[i] = succK
				x.vals[i] = succV
				return true
			}
			t.mergeChildren(x, i)
			x = left
			continue
		}
		if x.leaf {
			return false
		}
		child := x.children[i]
		if child.n == memBTreeMinKeys {
			if i > 0 && x.children[i-1].n >= memBTreeDegree {
				t.borrowFromLeft(x, i)
			} else if i < x.n && x.children[i+1].n >= memBTreeDegree {
				t.borrowFromRight(x, i)
			} else if i < x.n {
				t.mergeChildren(x, i)
				child = x.children[i]
			} else {
				t.mergeChildren(x, i-1)
				child = x.children[i-1]
			}
		}
		x = child
	}
}

// Delete removes k from the tree and returns true iff k was present.
func (t *memBTree[K, V]) Delete(k K) bool {
	if t == nil || t.root == nil {
		return false
	}
	deleted := t.deleteFrom(t.root, k)
	if t.root.n == 0 {
		if t.root.leaf {
			t.root = nil
		} else {
			t.root = t.root.children[0]
		}
	}
	if deleted {
		t.length--
	}
	return deleted
}

type memBTreeFrame[K, V any] struct {
	node *memBTreeNode[K, V]
	idx  int
}

type memBTreeIter[K, V any] struct {
	tree  *memBTree[K, V]
	stack [16]memBTreeFrame[K, V]
	depth int
}

func (it *memBTreeIter[K, V]) init(tree *memBTree[K, V]) {
	it.tree = tree
	it.depth = 0
}

func (it *memBTreeIter[K, V]) Valid() bool {
	return it.depth > 0
}

func (it *memBTreeIter[K, V]) Key() K {
	f := it.stack[it.depth-1]
	return f.node.keys[f.idx]
}

func (it *memBTreeIter[K, V]) Value() V {
	f := it.stack[it.depth-1]
	return f.node.vals[f.idx]
}

func (it *memBTreeIter[K, V]) SeekFirst() bool {
	it.depth = 0
	if it.tree == nil || it.tree.root == nil {
		return false
	}
	x := it.tree.root
	for {
		it.stack[it.depth] = memBTreeFrame[K, V]{node: x, idx: 0}
		it.depth++
		if x.leaf {
			return true
		}
		x = x.children[0]
	}
}

func (it *memBTreeIter[K, V]) SeekGE(target K) bool {
	it.depth = 0
	if it.tree == nil || it.tree.root == nil {
		return false
	}
	x := it.tree.root
	for {
		i, found := it.tree.find(x, target)
		it.stack[it.depth] = memBTreeFrame[K, V]{node: x, idx: i}
		it.depth++
		if found {
			return true
		}
		if x.leaf {
			if i < x.n {
				return true
			}
			for it.depth > 0 && it.stack[it.depth-1].idx >= it.stack[it.depth-1].node.n {
				it.depth--
			}
			return it.depth > 0
		}
		x = x.children[i]
	}
}

func (it *memBTreeIter[K, V]) SeekGT(target K) bool {
	if !it.SeekGE(target) {
		return false
	}
	if it.tree.cmp(it.Key(), target) == 0 {
		return it.Next()
	}
	return true
}

func (it *memBTreeIter[K, V]) Next() bool {
	if it.depth == 0 {
		return false
	}
	top := &it.stack[it.depth-1]
	if !top.node.leaf {
		child := top.node.children[top.idx+1]
		top.idx++
		for {
			it.stack[it.depth] = memBTreeFrame[K, V]{node: child, idx: 0}
			it.depth++
			if child.leaf {
				return true
			}
			child = child.children[0]
		}
	}
	top.idx++
	if top.idx < top.node.n {
		return true
	}
	for it.depth > 0 && it.stack[it.depth-1].idx >= it.stack[it.depth-1].node.n {
		it.depth--
	}
	return it.depth > 0
}

// verifyInvariants validates all B-tree structural invariants: balanced leaf
// depth, min/max occupancy, strict key ordering across node boundaries,
// nil-cleared unused child pointers, exact item count, and iterator ordering.
func (t *memBTree[K, V]) verifyInvariants() error {
	if t == nil {
		return nil
	}
	if t.root == nil {
		if t.length != 0 {
			return fmt.Errorf("memBTree: nil root with length %d", t.length)
		}
		return nil
	}
	leafDepth := -1
	counted := 0
	var check func(x *memBTreeNode[K, V], depth int, hasLo bool, lo K, hasHi bool, hi K) error
	check = func(x *memBTreeNode[K, V], depth int, hasLo bool, lo K, hasHi bool, hi K) error {
		if x == nil {
			return fmt.Errorf("memBTree: unexpected nil child at depth %d", depth)
		}
		if depth == 0 {
			if x.n < 1 || x.n > memBTreeMaxKeys {
				return fmt.Errorf("memBTree: root key count %d out of [1, %d]", x.n, memBTreeMaxKeys)
			}
		} else {
			if x.n < memBTreeMinKeys || x.n > memBTreeMaxKeys {
				return fmt.Errorf("memBTree: node key count %d out of [%d, %d] at depth %d", x.n, memBTreeMinKeys, memBTreeMaxKeys, depth)
			}
		}
		for i := 0; i < x.n; i++ {
			if i > 0 && t.cmp(x.keys[i-1], x.keys[i]) >= 0 {
				return fmt.Errorf("memBTree: non-ascending keys in node at depth %d index %d", depth, i)
			}
			if hasLo && t.cmp(x.keys[i], lo) <= 0 {
				return fmt.Errorf("memBTree: key <= lower bound at depth %d index %d", depth, i)
			}
			if hasHi && t.cmp(x.keys[i], hi) >= 0 {
				return fmt.Errorf("memBTree: key >= upper bound at depth %d index %d", depth, i)
			}
		}
		counted += x.n
		if x.leaf {
			if leafDepth == -1 {
				leafDepth = depth
			} else if leafDepth != depth {
				return fmt.Errorf("memBTree: unbalanced leaf depth %d != %d", depth, leafDepth)
			}
			for j := 0; j < memBTreeMaxChildren; j++ {
				if x.children[j] != nil {
					return fmt.Errorf("memBTree: leaf has non-nil child slot %d", j)
				}
			}
			return nil
		}
		for j := x.n + 1; j < memBTreeMaxChildren; j++ {
			if x.children[j] != nil {
				return fmt.Errorf("memBTree: internal node has leaked child pointer at slot %d (n=%d)", j, x.n)
			}
		}
		for j := 0; j <= x.n; j++ {
			cHasLo, cLo := hasLo, lo
			cHasHi, cHi := hasHi, hi
			if j > 0 {
				cHasLo = true
				cLo = x.keys[j-1]
			}
			if j < x.n {
				cHasHi = true
				cHi = x.keys[j]
			}
			if err := check(x.children[j], depth+1, cHasLo, cLo, cHasHi, cHi); err != nil {
				return err
			}
		}
		return nil
	}
	var zeroK K
	if err := check(t.root, 0, false, zeroK, false, zeroK); err != nil {
		return err
	}
	if counted != t.length {
		return fmt.Errorf("memBTree: counted %d items != length %d", counted, t.length)
	}
	var it memBTreeIter[K, V]
	it.init(t)
	iterCount := 0
	var prev K
	for ok := it.SeekFirst(); ok; ok = it.Next() {
		if iterCount > 0 && t.cmp(prev, it.Key()) >= 0 {
			return fmt.Errorf("memBTree: iterator order violated at item %d", iterCount)
		}
		prev = it.Key()
		iterCount++
	}
	if iterCount != t.length {
		return fmt.Errorf("memBTree: iterator visited %d items != length %d", iterCount, t.length)
	}
	return nil
}

func compareEpochDesc(a, b uint64) int {
	if a > b {
		return -1
	}
	if a < b {
		return 1
	}
	return 0
}

type memMVCCVer[V any] struct {
	epoch   uint64
	val     V
	deleted bool
}

// memOrderedMVCC maintains a B-tree of logical keys mapping to per-key
// descending-epoch MVCC B-trees so point lookups, single-version deletions,
// key removals, bounded paginated scans, and bounded scrubs run in
// O(log N + log V) without slice shifts or full-stack compaction.
type memOrderedMVCC[K comparable, V any] struct {
	cmp       func(a, b K) int
	tree      *memBTree[K, *memBTree[uint64, memMVCCVer[V]]]
	totalVers int
}

func newMemOrderedMVCC[K comparable, V any](cmp func(a, b K) int) memOrderedMVCC[K, V] {
	return memOrderedMVCC[K, V]{
		cmp:  cmp,
		tree: newMemBTree[K, *memBTree[uint64, memMVCCVer[V]]](cmp),
	}
}

func (o *memOrderedMVCC[K, V]) lenKeys() int {
	if o.tree == nil {
		return 0
	}
	return o.tree.Len()
}

func (o *memOrderedMVCC[K, V]) hasEpoch(k K, ep uint64) bool {
	if o.tree == nil {
		return false
	}
	vers, ok := o.tree.Get(k)
	if !ok || vers == nil {
		return false
	}
	_, found := vers.Get(ep)
	return found
}

// hasNonAbortedVersionBetween reports whether k has any non-aborted version at
// an epoch strictly in (afterEpoch, beforeEpoch).
func (o *memOrderedMVCC[K, V]) hasNonAbortedVersionBetween(k K, afterEpoch, beforeEpoch uint64, aborted []EpochRange) bool {
	if o.tree == nil || beforeEpoch <= afterEpoch+1 {
		return false
	}
	vers, ok := o.tree.Get(k)
	if !ok || vers == nil {
		return false
	}
	var it memBTreeIter[uint64, memMVCCVer[V]]
	it.init(vers)
	for ok := it.SeekGE(beforeEpoch - 1); ok; ok = it.Next() {
		ep := it.Key()
		if ep <= afterEpoch {
			return false
		}
		if !IsEpochAborted(ep, aborted) {
			return true
		}
	}
	return false
}

func (o *memOrderedMVCC[K, V]) put(k K, ep uint64, val V, deleted bool) {
	if o.tree == nil {
		o.tree = newMemBTree[K, *memBTree[uint64, memMVCCVer[V]]](o.cmp)
	}
	vers, exists := o.tree.Get(k)
	if !exists || vers == nil {
		vers = newMemBTree[uint64, memMVCCVer[V]](compareEpochDesc)
		vers.Set(ep, memMVCCVer[V]{epoch: ep, val: val, deleted: deleted})
		o.tree.Set(k, vers)
		o.totalVers++
		return
	}
	if replaced := vers.Set(ep, memMVCCVer[V]{epoch: ep, val: val, deleted: deleted}); !replaced {
		o.totalVers++
	}
}

func (o *memOrderedMVCC[K, V]) putBulk(k K, ep uint64, val V, deleted bool) {
	o.put(k, ep, val, deleted)
}

func (o *memOrderedMVCC[K, V]) rebuildSorted() {}

func (o *memOrderedMVCC[K, V]) resolve(k K, maxValidEpoch uint64, aborted []EpochRange) (V, uint64, bool) {
	var zero V
	if maxValidEpoch == 0 || o.tree == nil {
		return zero, 0, false
	}
	vers, ok := o.tree.Get(k)
	if !ok || vers == nil || vers.Len() == 0 {
		return zero, 0, false
	}
	var it memBTreeIter[uint64, memMVCCVer[V]]
	it.init(vers)
	for ok := it.SeekGE(maxValidEpoch); ok; ok = it.Next() {
		v := it.Value()
		if !IsValidColdIdxEpoch(v.epoch, maxValidEpoch, aborted) {
			continue
		}
		if v.deleted {
			return zero, 0, false
		}
		return v.val, v.epoch, true
	}
	return zero, 0, false
}

func (o *memOrderedMVCC[K, V]) deleteUpTo(k K, maxEpoch uint64) {
	if o.tree == nil {
		return
	}
	vers, ok := o.tree.Get(k)
	if !ok || vers == nil || vers.Len() == 0 {
		return
	}
	var it memBTreeIter[uint64, memMVCCVer[V]]
	it.init(vers)
	var toDelete []uint64
	for ok := it.SeekGE(maxEpoch); ok; ok = it.Next() {
		toDelete = append(toDelete, it.Key())
	}
	if len(toDelete) == 0 {
		return
	}
	if len(toDelete) == vers.Len() {
		o.totalVers -= vers.Len()
		o.tree.Delete(k)
		return
	}
	for _, ep := range toDelete {
		if vers.Delete(ep) {
			o.totalVers--
		}
	}
	if vers.Len() == 0 {
		o.tree.Delete(k)
	}
}

func (o *memOrderedMVCC[K, V]) deleteEpochs(k K, toDelete []uint64) {
	if len(toDelete) == 0 || o.tree == nil {
		return
	}
	vers, ok := o.tree.Get(k)
	if !ok || vers == nil || vers.Len() == 0 {
		return
	}
	for _, ep := range toDelete {
		if vers.Delete(ep) {
			o.totalVers--
		}
	}
	if vers.Len() == 0 {
		o.tree.Delete(k)
	}
}

func (o *memOrderedMVCC[K, V]) totalVersions() int {
	return o.totalVers
}

func (o *memOrderedMVCC[K, V]) verifyInvariants() error {
	if o.tree == nil {
		if o.totalVers != 0 {
			return fmt.Errorf("memOrderedMVCC: nil tree with totalVers %d", o.totalVers)
		}
		return nil
	}
	if err := o.tree.verifyInvariants(); err != nil {
		return err
	}
	sumVers := 0
	var kIt memBTreeIter[K, *memBTree[uint64, memMVCCVer[V]]]
	kIt.init(o.tree)
	for ok := kIt.SeekFirst(); ok; ok = kIt.Next() {
		vers := kIt.Value()
		if vers == nil || vers.Len() == 0 {
			return fmt.Errorf("memOrderedMVCC: key has empty version tree")
		}
		if err := vers.verifyInvariants(); err != nil {
			return err
		}
		var vIt memBTreeIter[uint64, memMVCCVer[V]]
		vIt.init(vers)
		var prevEp uint64
		first := true
		for vOK := vIt.SeekFirst(); vOK; vOK = vIt.Next() {
			ep := vIt.Key()
			v := vIt.Value()
			if ep != v.epoch {
				return fmt.Errorf("memOrderedMVCC: version key %d != value epoch %d", ep, v.epoch)
			}
			if !first && prevEp <= ep {
				return fmt.Errorf("memOrderedMVCC: epochs not strictly descending (%d <= %d)", prevEp, ep)
			}
			prevEp = ep
			first = false
		}
		sumVers += vers.Len()
	}
	if sumVers != o.totalVers {
		return fmt.Errorf("memOrderedMVCC: summed versions %d != totalVers %d", sumVers, o.totalVers)
	}
	return nil
}

func compareBytes16(a, b [16]byte) int {
	return bytes.Compare(a[:], b[:])
}

func compareItemKey(a, b queue.ItemKey) int {
	return a.Compare(b)
}

func compareSingletonLockKey(a, b ColdSingletonLockKey) int {
	if c := bytes.Compare(a.ScopeL4[:], b.ScopeL4[:]); c != 0 {
		return c
	}
	return bytes.Compare(a.KeyHash[:], b.KeyHash[:])
}

func compareRunPtrKey(a, b ColdRunPtrKey) int {
	if c := a.PointerHash.Compare(b.PointerHash); c != 0 {
		return c
	}
	return bytes.Compare(a.GroupID[:], b.GroupID[:])
}

func compareRunScopeTSKey(a, b ColdRunScopeTSKey) int {
	if c := bytes.Compare(a.ScopeL4[:], b.ScopeL4[:]); c != 0 {
		return c
	}
	return compareRunScopeTSSlot(a.GroupTS, a.GroupID, b.GroupTS, b.GroupID)
}

func comparePendingFinSlotKey(a, b coldPendingFinSlotKey) int {
	return comparePendingFinSlot(a.EnqueueLSN, a.GroupID, b.EnqueueLSN, b.GroupID)
}

func comparePendingFinScopeKey(a, b coldPendingFinScopeKey) int {
	if c := bytes.Compare(a.ScopeL4[:], b.ScopeL4[:]); c != 0 {
		return c
	}
	return comparePendingFinScopeSlot(a.AtMS, a.ItemIDHash, a.EnqueueLSN, b.AtMS, b.ItemIDHash, b.EnqueueLSN)
}

func (m *MemColdIndex) resetRunIndexesLocked() {
	m.runs = newMemOrderedMVCC[[16]byte, ColdRunMeta](compareBytes16)
	m.singletonLocks = newMemOrderedMVCC[ColdSingletonLockKey, [16]byte](compareSingletonLockKey)
	m.runItems = newMemOrderedMVCC[queue.ItemKey, [16]byte](compareItemKey)
	m.runPtrs = newMemOrderedMVCC[ColdRunPtrKey, struct{}](compareRunPtrKey)
	m.runScopeTS = newMemOrderedMVCC[ColdRunScopeTSKey, struct{}](compareRunScopeTSKey)
	m.pendingFins = newMemOrderedMVCC[coldPendingFinSlotKey, ColdPendingFinalize](comparePendingFinSlotKey)
	m.pendingFinItems = newMemOrderedMVCC[queue.ItemKey, ColdPendingFinalize](compareItemKey)
	m.pendingFinScopes = newMemOrderedMVCC[coldPendingFinScopeKey, ColdPendingFinalize](comparePendingFinScopeKey)
}

func (m *MemColdIndex) clearRunIndexesLocked() {
	m.runs = memOrderedMVCC[[16]byte, ColdRunMeta]{}
	m.singletonLocks = memOrderedMVCC[ColdSingletonLockKey, [16]byte]{}
	m.runItems = memOrderedMVCC[queue.ItemKey, [16]byte]{}
	m.runPtrs = memOrderedMVCC[ColdRunPtrKey, struct{}]{}
	m.runScopeTS = memOrderedMVCC[ColdRunScopeTSKey, struct{}]{}
	m.pendingFins = memOrderedMVCC[coldPendingFinSlotKey, ColdPendingFinalize]{}
	m.pendingFinItems = memOrderedMVCC[queue.ItemKey, ColdPendingFinalize]{}
	m.pendingFinScopes = memOrderedMVCC[coldPendingFinScopeKey, ColdPendingFinalize]{}
}

func (m *MemColdIndex) prepareRunBatchLocked(spillEpoch uint64, batch *ColdSpillBatch) (*coldRunBatchPlan, error) {
	if len(batch.Runs) == 0 && len(batch.UpdateRuns) == 0 && len(batch.RetireRuns) == 0 &&
		len(batch.PendingFinalizes) == 0 && len(batch.RetirePendingFinalizes) == 0 {
		return nil, nil
	}

	view := coldRunViewLookup{
		getRun: func(groupID [16]byte) (ColdRunMeta, bool, error) {
			r, ep, ok := m.runs.resolve(groupID, batch.RunView.MaxValidEpoch, batch.RunView.Aborted)
			if !ok {
				return ColdRunMeta{}, false, nil
			}
			r = cloneColdRunMeta(r)
			r.SpillEpoch = ep
			return r, true, nil
		},
		getLock: func(scopeL4, keyHash [16]byte) ([16]byte, bool, error) {
			gid, _, ok := m.singletonLocks.resolve(ColdSingletonLockKey{ScopeL4: scopeL4, KeyHash: keyHash}, batch.RunView.MaxValidEpoch, batch.RunView.Aborted)
			return gid, ok, nil
		},
		getRunByItem: func(itemKey queue.ItemKey) ([16]byte, bool, error) {
			gid, _, ok := m.runItems.resolve(itemKey, batch.RunView.MaxValidEpoch, batch.RunView.Aborted)
			return gid, ok, nil
		},
		getFinByItem: func(itemKey queue.ItemKey) (ColdPendingFinalize, bool, error) {
			pf, ep, ok := m.pendingFinItems.resolve(itemKey, batch.RunView.MaxValidEpoch, batch.RunView.Aborted)
			if !ok {
				return ColdPendingFinalize{}, false, nil
			}
			pf.SpillEpoch = ep
			return pf, true, nil
		},
		hasInterveningRun: func(groupID [16]byte, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			return m.runs.hasNonAbortedVersionBetween(groupID, afterEpoch, beforeEpoch, aborted), nil
		},
		hasInterveningLock: func(key ColdSingletonLockKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			return m.singletonLocks.hasNonAbortedVersionBetween(key, afterEpoch, beforeEpoch, aborted), nil
		},
		hasInterveningItem: func(itemKey queue.ItemKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			return m.runItems.hasNonAbortedVersionBetween(itemKey, afterEpoch, beforeEpoch, aborted), nil
		},
		hasInterveningPtr: func(key ColdRunPtrKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			return m.runPtrs.hasNonAbortedVersionBetween(key, afterEpoch, beforeEpoch, aborted), nil
		},
		hasInterveningScopeTS: func(key ColdRunScopeTSKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			return m.runScopeTS.hasNonAbortedVersionBetween(key, afterEpoch, beforeEpoch, aborted), nil
		},
		hasInterveningFin: func(key coldPendingFinSlotKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			return m.pendingFins.hasNonAbortedVersionBetween(key, afterEpoch, beforeEpoch, aborted), nil
		},
		hasInterveningFinItem: func(itemKey queue.ItemKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			return m.pendingFinItems.hasNonAbortedVersionBetween(itemKey, afterEpoch, beforeEpoch, aborted), nil
		},
		hasInterveningFinScope: func(key coldPendingFinScopeKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			return m.pendingFinScopes.hasNonAbortedVersionBetween(key, afterEpoch, beforeEpoch, aborted), nil
		},
	}

	plan, err := buildColdRunBatchPlan(spillEpoch, m.maxWrittenEpoch, batch, view)
	if err != nil || plan == nil {
		return nil, err
	}

	// Pre-validate same-epoch DB collisions across all 7 families before mutating anything.
	if spillEpoch <= m.maxWrittenEpoch {
		for i := range plan.liveRuns {
			if m.runs.hasEpoch(plan.liveRuns[i].GroupID, spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.retireRuns {
			if m.runs.hasEpoch(plan.retireRuns[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.liveLocks {
			if m.singletonLocks.hasEpoch(plan.liveLocks[i].Key, spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to singleton lock key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.retireLocks {
			if m.singletonLocks.hasEpoch(plan.retireLocks[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to singleton lock key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.liveItems {
			if m.runItems.hasEpoch(plan.liveItems[i].ItemIDHash, spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run item key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.retireItems {
			if m.runItems.hasEpoch(plan.retireItems[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run item key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.livePtrs {
			if m.runPtrs.hasEpoch(plan.livePtrs[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run pointer key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.retirePtrs {
			if m.runPtrs.hasEpoch(plan.retirePtrs[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run pointer key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.liveScopeTS {
			if m.runScopeTS.hasEpoch(plan.liveScopeTS[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run scope-ts key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.retireScopeTS {
			if m.runScopeTS.hasEpoch(plan.retireScopeTS[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run scope-ts key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		var zero16 [16]byte
		for i := range plan.livePendingFin {
			pf := &plan.livePendingFin[i]
			finItemKey := queue.FinalizeItemKey(pf.GroupID)
			fk := coldPendingFinSlotKey{EnqueueLSN: pf.EnqueueLSN, GroupID: pf.GroupID}
			xk := coldPendingFinScopeKey{ScopeL4: pf.Scope.L4, AtMS: pf.AtMS, ItemIDHash: finItemKey, EnqueueLSN: pf.EnqueueLSN}
			if m.pendingFins.hasEpoch(fk, spillEpoch) ||
				m.pendingFinItems.hasEpoch(finItemKey, spillEpoch) ||
				m.pendingFinScopes.hasEpoch(xk, spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to pending finalize key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.retirePending {
			pk := plan.retirePending[i]
			finItemKey := queue.FinalizeItemKey(pk.GroupID)
			fk := coldPendingFinSlotKey{EnqueueLSN: pk.EnqueueLSN, GroupID: pk.GroupID}
			if m.pendingFins.hasEpoch(fk, spillEpoch) || m.pendingFinItems.hasEpoch(finItemKey, spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to pending finalize key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
			if pk.ScopeL4 != zero16 && pk.HasAtMS {
				xk := coldPendingFinScopeKey{ScopeL4: pk.ScopeL4, AtMS: pk.AtMS, ItemIDHash: finItemKey, EnqueueLSN: pk.EnqueueLSN}
				if m.pendingFinScopes.hasEpoch(xk, spillEpoch) {
					return nil, fmt.Errorf("statestore/queue: duplicate write to pending finalize key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
				}
			}
		}
	}

	return plan, nil
}

func (m *MemColdIndex) applyRunBatchLocked(spillEpoch uint64, plan *coldRunBatchPlan) {
	if plan == nil {
		return
	}
	for i := range plan.liveRuns {
		r := cloneColdRunMeta(plan.liveRuns[i])
		r.SpillEpoch = spillEpoch
		m.runs.put(r.GroupID, spillEpoch, r, false)
	}
	for i := range plan.retireRuns {
		m.runs.put(plan.retireRuns[i], spillEpoch, ColdRunMeta{}, true)
	}
	for i := range plan.liveLocks {
		ll := &plan.liveLocks[i]
		m.singletonLocks.put(ll.Key, spillEpoch, ll.GroupID, false)
	}
	for i := range plan.retireLocks {
		m.singletonLocks.put(plan.retireLocks[i], spillEpoch, [16]byte{}, true)
	}
	for i := range plan.liveItems {
		li := &plan.liveItems[i]
		m.runItems.put(li.ItemIDHash, spillEpoch, li.GroupID, false)
	}
	for i := range plan.retireItems {
		m.runItems.put(plan.retireItems[i], spillEpoch, [16]byte{}, true)
	}
	for i := range plan.livePtrs {
		m.runPtrs.put(plan.livePtrs[i], spillEpoch, struct{}{}, false)
	}
	for i := range plan.retirePtrs {
		m.runPtrs.put(plan.retirePtrs[i], spillEpoch, struct{}{}, true)
	}
	for i := range plan.liveScopeTS {
		m.runScopeTS.put(plan.liveScopeTS[i], spillEpoch, struct{}{}, false)
	}
	for i := range plan.retireScopeTS {
		m.runScopeTS.put(plan.retireScopeTS[i], spillEpoch, struct{}{}, true)
	}
	var zero16 [16]byte
	for i := range plan.livePendingFin {
		pf := plan.livePendingFin[i]
		pf.SpillEpoch = spillEpoch
		finItemKey := queue.FinalizeItemKey(pf.GroupID)
		fk := coldPendingFinSlotKey{EnqueueLSN: pf.EnqueueLSN, GroupID: pf.GroupID}
		xk := coldPendingFinScopeKey{ScopeL4: pf.Scope.L4, AtMS: pf.AtMS, ItemIDHash: finItemKey, EnqueueLSN: pf.EnqueueLSN}
		m.pendingFins.put(fk, spillEpoch, pf, false)
		m.pendingFinItems.put(finItemKey, spillEpoch, pf, false)
		m.pendingFinScopes.put(xk, spillEpoch, pf, false)
	}
	for i := range plan.retirePending {
		pk := plan.retirePending[i]
		finItemKey := queue.FinalizeItemKey(pk.GroupID)
		fk := coldPendingFinSlotKey{EnqueueLSN: pk.EnqueueLSN, GroupID: pk.GroupID}
		m.pendingFins.put(fk, spillEpoch, ColdPendingFinalize{}, true)
		m.pendingFinItems.put(finItemKey, spillEpoch, ColdPendingFinalize{}, true)
		if pk.ScopeL4 != zero16 && pk.HasAtMS {
			xk := coldPendingFinScopeKey{ScopeL4: pk.ScopeL4, AtMS: pk.AtMS, ItemIDHash: finItemKey, EnqueueLSN: pk.EnqueueLSN}
			m.pendingFinScopes.put(xk, spillEpoch, ColdPendingFinalize{}, true)
		}
	}
}

func deleteScopedMemVersions[K comparable, V any](
	o *memOrderedMVCC[K, V],
	key K,
	maxSpillEpoch uint64,
	matches func(V) bool,
) {
	if o.tree == nil {
		return
	}
	vers, ok := o.tree.Get(key)
	if !ok || vers == nil || vers.Len() == 0 {
		return
	}
	var it memBTreeIter[uint64, memMVCCVer[V]]
	it.init(vers)
	var sub []memMVCCVer[V]
	for ok := it.SeekGE(maxSpillEpoch); ok; ok = it.Next() {
		sub = append(sub, it.Value())
	}
	if len(sub) == 0 {
		return
	}
	var toDelete []uint64
	hasOlderUnmatchedLive := false
	for j := len(sub) - 1; j >= 0; j-- {
		if sub[j].deleted {
			if !hasOlderUnmatchedLive {
				toDelete = append(toDelete, sub[j].epoch)
			}
			continue
		}
		if matches(sub[j].val) {
			toDelete = append(toDelete, sub[j].epoch)
		} else {
			hasOlderUnmatchedLive = true
		}
	}
	o.deleteEpochs(key, toDelete)
}

// DeleteRunKeys physically purges 't', 'l', 'u', 'v', 'w', 'f', and derived 'k'
// records with spillEpoch <= maxSpillEpoch without modifying MaxWrittenEpoch.
// 'l', 'u', and derived 'k' purges are owner/LSN-scoped and retain delete
// markers whenever an older unmatched live version remains beneath them.
// Callers queuing deferred purges should also cap maxSpillEpoch at the original
// retireEpoch (not a later checkpoint epoch) so same-GroupID re-evictions at
// newer epochs remain protected.
func (m *MemColdIndex) DeleteRunKeys(maxSpillEpoch uint64, keys ColdRunDeleteKeys) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	if err := validateColdRunDeleteKeys(&keys); err != nil {
		return err
	}
	if maxSpillEpoch == 0 {
		return nil
	}
	for _, gid := range keys.Runs {
		m.runs.deleteUpTo(gid, maxSpillEpoch)
	}
	lTargets := groupSingletonLockDeleteTargets(keys.SingletonLocks)
	for i := range lTargets {
		tgt := &lTargets[i]
		deleteScopedMemVersions(&m.singletonLocks, tgt.key, maxSpillEpoch, tgt.matches)
	}
	uTargets := groupRunItemDeleteTargets(keys.Items)
	for i := range uTargets {
		tgt := &uTargets[i]
		deleteScopedMemVersions(&m.runItems, tgt.itemKey, maxSpillEpoch, tgt.matches)
	}
	for _, vk := range keys.Ptrs {
		m.runPtrs.deleteUpTo(vk, maxSpillEpoch)
	}
	for _, wk := range keys.ScopeTS {
		m.runScopeTS.deleteUpTo(wk, maxSpillEpoch)
	}
	var zero16 [16]byte
	var xTargets []coldPendingFinScopeKey
	for _, fk := range keys.PendingFinalizes {
		if fk.ScopeL4 != zero16 && (fk.HasAtMS || fk.AtMS != 0) {
			xTargets = append(xTargets, coldPendingFinScopeKey{
				ScopeL4:    fk.ScopeL4,
				AtMS:       fk.AtMS,
				ItemIDHash: queue.FinalizeItemKey(fk.GroupID),
				EnqueueLSN: fk.EnqueueLSN,
			})
		}
		m.pendingFins.deleteUpTo(coldPendingFinSlotKey{EnqueueLSN: fk.EnqueueLSN, GroupID: fk.GroupID}, maxSpillEpoch)
	}
	kTargets := groupPendingFinalizeDeleteTargets(keys.PendingFinalizes)
	for i := range kTargets {
		tgt := &kTargets[i]
		deleteScopedMemVersions(&m.pendingFinItems, tgt.itemKey, maxSpillEpoch, func(pf ColdPendingFinalize) bool {
			if tgt.matches(pf.EnqueueLSN) {
				if pf.Scope.L4 != zero16 {
					xTargets = append(xTargets, coldPendingFinScopeKey{
						ScopeL4:    pf.Scope.L4,
						AtMS:       pf.AtMS,
						ItemIDHash: tgt.itemKey,
						EnqueueLSN: pf.EnqueueLSN,
					})
				}
				return true
			}
			return false
		})
	}
	for _, xk := range xTargets {
		m.pendingFinScopes.deleteUpTo(xk, maxSpillEpoch)
	}
	return nil
}

// GetColdRun returns the live evicted run record ('t') for groupID under
// (maxValidEpoch, aborted).
func (m *MemColdIndex) GetColdRun(groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) (ColdRunMeta, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdRunMeta{}, false, ErrColdIndexClosed
	}
	r, ep, ok := m.runs.resolve(groupID, maxValidEpoch, aborted)
	if !ok {
		return ColdRunMeta{}, false, nil
	}
	r = cloneColdRunMeta(r)
	r.SpillEpoch = ep
	return r, true, nil
}

// GetColdSingletonLock returns the owning GroupID for an evicted singleton
// lock ('l') under (maxValidEpoch, aborted).
func (m *MemColdIndex) GetColdSingletonLock(scopeL4, keyHash [16]byte, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return [16]byte{}, false, ErrColdIndexClosed
	}
	gid, _, ok := m.singletonLocks.resolve(ColdSingletonLockKey{ScopeL4: scopeL4, KeyHash: keyHash}, maxValidEpoch, aborted)
	return gid, ok, nil
}

// GetColdRunByItem returns the owning GroupID for an evicted run item ('u')
// under (maxValidEpoch, aborted).
func (m *MemColdIndex) GetColdRunByItem(itemIDHash queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return [16]byte{}, false, ErrColdIndexClosed
	}
	gid, _, ok := m.runItems.resolve(itemIDHash, maxValidEpoch, aborted)
	return gid, ok, nil
}

// GetColdPendingFinalize returns the live pending-finalize record ('f') for
// (enqueueLSN, groupID) under (maxValidEpoch, aborted).
func (m *MemColdIndex) GetColdPendingFinalize(enqueueLSN uint64, groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdPendingFinalize{}, false, ErrColdIndexClosed
	}
	pf, ep, ok := m.pendingFins.resolve(coldPendingFinSlotKey{EnqueueLSN: enqueueLSN, GroupID: groupID}, maxValidEpoch, aborted)
	if !ok {
		return ColdPendingFinalize{}, false, nil
	}
	pf.SpillEpoch = ep
	return pf, true, nil
}

// GetColdPendingFinalizeByItemKey returns the live pending-finalize record ('k')
// for itemKey (queue.FinalizeItemKey(groupID)) under (maxValidEpoch, aborted).
func (m *MemColdIndex) GetColdPendingFinalizeByItemKey(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdPendingFinalize{}, false, ErrColdIndexClosed
	}
	pf, ep, ok := m.pendingFinItems.resolve(itemKey, maxValidEpoch, aborted)
	if !ok {
		return ColdPendingFinalize{}, false, nil
	}
	pf.SpillEpoch = ep
	return pf, true, nil
}

// ListColdRunsByPointer scans 'v' in O(log N + MaxPhysicalKeys) using the
// B-tree-ordered runPtrs index.
func (m *MemColdIndex) ListColdRunsByPointer(opts ColdRunByPointerListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunByPointerListResult, error) {
	if err := validateColdRunByPointerListOptions(&opts); err != nil {
		return ColdRunByPointerListResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdRunByPointerListResult{}, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 || m.runPtrs.lenKeys() == 0 {
		return ColdRunByPointerListResult{}, nil
	}

	resumingSlotAtEpoch := opts.HasCursor && opts.HasEpochCursor && opts.BeforeEpoch > 1
	var kIt memBTreeIter[ColdRunPtrKey, *memBTree[uint64, memMVCCVer[struct{}]]]
	kIt.init(m.runPtrs.tree)
	var hasKey bool
	if opts.HasCursor {
		cursorKey := ColdRunPtrKey{PointerHash: opts.PointerHash, GroupID: opts.AfterGroupID}
		if resumingSlotAtEpoch {
			hasKey = kIt.SeekGE(cursorKey)
		} else {
			hasKey = kIt.SeekGT(cursorKey)
		}
	} else {
		hasKey = kIt.SeekGE(ColdRunPtrKey{PointerHash: opts.PointerHash})
	}

	maxPhys := opts.MaxPhysicalKeys
	var (
		res               ColdRunByPointerListResult
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompGID       [16]byte
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterGroupID = opts.AfterGroupID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for ; hasKey; hasKey = kIt.Next() {
		k := kIt.Key()
		if k.PointerHash != opts.PointerHash {
			break
		}
		vers := kIt.Value()
		if vers == nil || vers.Len() == 0 {
			continue
		}
		var vIt memBTreeIter[uint64, memMVCCVer[struct{}]]
		vIt.init(vers)
		var hasVer bool
		if resumingSlotAtEpoch && k.GroupID == opts.AfterGroupID {
			hasVer = vIt.SeekGT(opts.BeforeEpoch)
		} else {
			hasVer = vIt.SeekFirst()
		}
		if !hasVer {
			continue
		}

		if hasCur && k.GroupID != curGID {
			hasLastCompleted = true
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
		}

		for ; hasVer; hasVer = vIt.Next() {
			if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
				res.HitPhysicalBudget = true
				res.HasMore = true
				if hasCur && !resolvedCur {
					if lastExaminedEpoch > 1 {
						res.HasNextCursor = true
						res.NextAfterGroupID = curGID
						res.HasNextEpochCursor = true
						res.NextBeforeEpoch = lastExaminedEpoch
					} else {
						hasLastCompleted = true
						lastCompGID = curGID
						setNextCursor()
					}
				} else {
					setNextCursor()
				}
				return res, nil
			}
			res.PhysicalKeysExamined++
			if !hasCur || k.GroupID != curGID {
				curGID = k.GroupID
				hasCur = true
				resolvedCur = false
				lastExaminedEpoch = 0
			}
			if resolvedCur {
				continue
			}
			v := vIt.Value()
			lastExaminedEpoch = v.epoch
			if !IsValidColdIdxEpoch(v.epoch, maxValidEpoch, aborted) {
				continue
			}
			resolvedCur = true
			if v.deleted {
				hasLastCompleted = true
				lastCompGID = k.GroupID
				continue
			}
			if len(res.Entries) == opts.Limit {
				res.HasMore = true
				setNextCursor()
				return res, nil
			}
			res.Entries = append(res.Entries, ColdRunByPointerEntry{
				PointerHash: k.PointerHash,
				GroupID:     k.GroupID,
				SpillEpoch:  v.epoch,
			})
			hasLastCompleted = true
			lastCompGID = k.GroupID
		}
	}
	return res, nil
}

// ListColdRunsByScopeTS scans 'w' in O(log N + MaxPhysicalKeys) using the
// B-tree-ordered runScopeTS index.
func (m *MemColdIndex) ListColdRunsByScopeTS(opts ColdRunByScopeTSListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunByScopeTSListResult, error) {
	if err := validateColdRunByScopeTSListOptions(&opts); err != nil {
		return ColdRunByScopeTSListResult{}, err
	}
	if opts.HasStartMS && opts.HasEndMS && opts.StartMS > opts.EndMS {
		return ColdRunByScopeTSListResult{}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdRunByScopeTSListResult{}, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 || m.runScopeTS.lenKeys() == 0 {
		return ColdRunByScopeTSListResult{}, nil
	}

	resumingSlotAtEpoch := opts.HasCursor && opts.HasEpochCursor && opts.BeforeEpoch > 1
	var kIt memBTreeIter[ColdRunScopeTSKey, *memBTree[uint64, memMVCCVer[struct{}]]]
	kIt.init(m.runScopeTS.tree)
	var hasKey bool
	if opts.HasCursor {
		if opts.HasStartMS && opts.AfterGroupTS < opts.StartMS {
			hasKey = kIt.SeekGE(ColdRunScopeTSKey{ScopeL4: opts.ScopeL4, GroupTS: opts.StartMS})
		} else {
			cursorKey := ColdRunScopeTSKey{ScopeL4: opts.ScopeL4, GroupTS: opts.AfterGroupTS, GroupID: opts.AfterGroupID}
			if resumingSlotAtEpoch {
				hasKey = kIt.SeekGE(cursorKey)
			} else {
				hasKey = kIt.SeekGT(cursorKey)
			}
		}
	} else if opts.HasStartMS {
		hasKey = kIt.SeekGE(ColdRunScopeTSKey{ScopeL4: opts.ScopeL4, GroupTS: opts.StartMS})
	} else {
		// Lowest possible GroupTS is math.MinInt64.
		hasKey = kIt.SeekGE(ColdRunScopeTSKey{ScopeL4: opts.ScopeL4, GroupTS: -1 << 63})
	}

	maxPhys := opts.MaxPhysicalKeys
	var (
		res               ColdRunByScopeTSListResult
		curTS             int64
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompTS        int64
		lastCompGID       [16]byte
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterGroupTS = lastCompTS
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterGroupTS = opts.AfterGroupTS
			res.NextAfterGroupID = opts.AfterGroupID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for ; hasKey; hasKey = kIt.Next() {
		k := kIt.Key()
		if k.ScopeL4 != opts.ScopeL4 {
			break
		}
		if opts.HasEndMS && k.GroupTS > opts.EndMS {
			break
		}
		if opts.HasStartMS && k.GroupTS < opts.StartMS {
			continue
		}
		vers := kIt.Value()
		if vers == nil || vers.Len() == 0 {
			continue
		}
		var vIt memBTreeIter[uint64, memMVCCVer[struct{}]]
		vIt.init(vers)
		var hasVer bool
		if resumingSlotAtEpoch && k.GroupTS == opts.AfterGroupTS && k.GroupID == opts.AfterGroupID {
			hasVer = vIt.SeekGT(opts.BeforeEpoch)
		} else {
			hasVer = vIt.SeekFirst()
		}
		if !hasVer {
			continue
		}

		if hasCur && (k.GroupTS != curTS || k.GroupID != curGID) {
			hasLastCompleted = true
			lastCompTS = curTS
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
		}

		for ; hasVer; hasVer = vIt.Next() {
			if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
				res.HitPhysicalBudget = true
				res.HasMore = true
				if hasCur && !resolvedCur {
					if lastExaminedEpoch > 1 {
						res.HasNextCursor = true
						res.NextAfterGroupTS = curTS
						res.NextAfterGroupID = curGID
						res.HasNextEpochCursor = true
						res.NextBeforeEpoch = lastExaminedEpoch
					} else {
						hasLastCompleted = true
						lastCompTS = curTS
						lastCompGID = curGID
						setNextCursor()
					}
				} else {
					setNextCursor()
				}
				return res, nil
			}
			res.PhysicalKeysExamined++
			if !hasCur || k.GroupTS != curTS || k.GroupID != curGID {
				curTS = k.GroupTS
				curGID = k.GroupID
				hasCur = true
				resolvedCur = false
				lastExaminedEpoch = 0
			}
			if resolvedCur {
				continue
			}
			v := vIt.Value()
			lastExaminedEpoch = v.epoch
			if !IsValidColdIdxEpoch(v.epoch, maxValidEpoch, aborted) {
				continue
			}
			resolvedCur = true
			if v.deleted {
				hasLastCompleted = true
				lastCompTS = k.GroupTS
				lastCompGID = k.GroupID
				continue
			}
			if len(res.Entries) == opts.Limit {
				res.HasMore = true
				setNextCursor()
				return res, nil
			}
			res.Entries = append(res.Entries, ColdRunByScopeTSEntry{
				ScopeL4:    k.ScopeL4,
				GroupTS:    k.GroupTS,
				GroupID:    k.GroupID,
				SpillEpoch: v.epoch,
			})
			hasLastCompleted = true
			lastCompTS = k.GroupTS
			lastCompGID = k.GroupID
		}
	}
	return res, nil
}

// ListColdRunsAll scans 't' in O(log N + MaxPhysicalKeys) using the
// B-tree-ordered runs index.
func (m *MemColdIndex) ListColdRunsAll(opts ColdRunListAllOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunListAllResult, error) {
	if err := validateColdRunListAllOptions(&opts); err != nil {
		return ColdRunListAllResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdRunListAllResult{}, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 || m.runs.lenKeys() == 0 {
		return ColdRunListAllResult{}, nil
	}

	resumingSlotAtEpoch := opts.HasCursor && opts.HasEpochCursor && opts.BeforeEpoch > 1
	var kIt memBTreeIter[[16]byte, *memBTree[uint64, memMVCCVer[ColdRunMeta]]]
	kIt.init(m.runs.tree)
	var hasKey bool
	if opts.HasCursor {
		if resumingSlotAtEpoch {
			hasKey = kIt.SeekGE(opts.AfterGroupID)
		} else {
			hasKey = kIt.SeekGT(opts.AfterGroupID)
		}
	} else {
		hasKey = kIt.SeekFirst()
	}

	maxPhys := opts.MaxPhysicalKeys
	var (
		res               ColdRunListAllResult
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompGID       [16]byte
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterGroupID = opts.AfterGroupID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for ; hasKey; hasKey = kIt.Next() {
		gid := kIt.Key()
		vers := kIt.Value()
		if vers == nil || vers.Len() == 0 {
			continue
		}
		var vIt memBTreeIter[uint64, memMVCCVer[ColdRunMeta]]
		vIt.init(vers)
		var hasVer bool
		if resumingSlotAtEpoch && gid == opts.AfterGroupID {
			hasVer = vIt.SeekGT(opts.BeforeEpoch)
		} else {
			hasVer = vIt.SeekFirst()
		}
		if !hasVer {
			continue
		}

		if hasCur && gid != curGID {
			hasLastCompleted = true
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
		}

		for ; hasVer; hasVer = vIt.Next() {
			if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
				res.HitPhysicalBudget = true
				res.HasMore = true
				if hasCur && !resolvedCur {
					if lastExaminedEpoch > 1 {
						res.HasNextCursor = true
						res.NextAfterGroupID = curGID
						res.HasNextEpochCursor = true
						res.NextBeforeEpoch = lastExaminedEpoch
					} else {
						hasLastCompleted = true
						lastCompGID = curGID
						setNextCursor()
					}
				} else {
					setNextCursor()
				}
				return res, nil
			}
			res.PhysicalKeysExamined++
			if !hasCur || gid != curGID {
				curGID = gid
				hasCur = true
				resolvedCur = false
				lastExaminedEpoch = 0
			}
			if resolvedCur {
				continue
			}
			v := vIt.Value()
			lastExaminedEpoch = v.epoch
			if !IsValidColdIdxEpoch(v.epoch, maxValidEpoch, aborted) {
				continue
			}
			resolvedCur = true
			if v.deleted {
				hasLastCompleted = true
				lastCompGID = gid
				continue
			}
			if len(res.Runs) == opts.Limit {
				res.HasMore = true
				setNextCursor()
				return res, nil
			}
			meta := cloneColdRunMeta(v.val)
			meta.SpillEpoch = v.epoch
			res.Runs = append(res.Runs, meta)
			hasLastCompleted = true
			lastCompGID = gid
		}
	}
	return res, nil
}

// ListColdPendingFinalizes scans 'f' in O(log N + MaxPhysicalKeys) using the
// B-tree-ordered pendingFins index.
func (m *MemColdIndex) ListColdPendingFinalizes(opts ColdPendingFinalizeListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error) {
	if err := validateColdPendingFinalizeListOptions(&opts); err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdPendingFinalizeListResult{}, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 || m.pendingFins.lenKeys() == 0 {
		return ColdPendingFinalizeListResult{}, nil
	}

	resumingSlotAtEpoch := opts.HasCursor && opts.HasEpochCursor && opts.BeforeEpoch > 1
	var kIt memBTreeIter[coldPendingFinSlotKey, *memBTree[uint64, memMVCCVer[ColdPendingFinalize]]]
	kIt.init(m.pendingFins.tree)
	var hasKey bool
	if opts.HasCursor {
		cursorKey := coldPendingFinSlotKey{EnqueueLSN: opts.AfterEnqueueLSN, GroupID: opts.AfterGroupID}
		if resumingSlotAtEpoch {
			hasKey = kIt.SeekGE(cursorKey)
		} else {
			hasKey = kIt.SeekGT(cursorKey)
		}
	} else {
		hasKey = kIt.SeekFirst()
	}

	maxPhys := opts.MaxPhysicalKeys
	var (
		res               ColdPendingFinalizeListResult
		curLSN            uint64
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompLSN       uint64
		lastCompGID       [16]byte
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterEnqueueLSN = lastCompLSN
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterEnqueueLSN = opts.AfterEnqueueLSN
			res.NextAfterGroupID = opts.AfterGroupID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for ; hasKey; hasKey = kIt.Next() {
		k := kIt.Key()
		vers := kIt.Value()
		if vers == nil || vers.Len() == 0 {
			continue
		}
		var vIt memBTreeIter[uint64, memMVCCVer[ColdPendingFinalize]]
		vIt.init(vers)
		var hasVer bool
		if resumingSlotAtEpoch && k.EnqueueLSN == opts.AfterEnqueueLSN && k.GroupID == opts.AfterGroupID {
			hasVer = vIt.SeekGT(opts.BeforeEpoch)
		} else {
			hasVer = vIt.SeekFirst()
		}
		if !hasVer {
			continue
		}

		if hasCur && (k.EnqueueLSN != curLSN || k.GroupID != curGID) {
			hasLastCompleted = true
			lastCompLSN = curLSN
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
		}

		for ; hasVer; hasVer = vIt.Next() {
			if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
				res.HitPhysicalBudget = true
				res.HasMore = true
				if hasCur && !resolvedCur {
					if lastExaminedEpoch > 1 {
						res.HasNextCursor = true
						res.NextAfterEnqueueLSN = curLSN
						res.NextAfterGroupID = curGID
						res.HasNextEpochCursor = true
						res.NextBeforeEpoch = lastExaminedEpoch
					} else {
						hasLastCompleted = true
						lastCompLSN = curLSN
						lastCompGID = curGID
						setNextCursor()
					}
				} else {
					setNextCursor()
				}
				return res, nil
			}
			res.PhysicalKeysExamined++
			if !hasCur || k.EnqueueLSN != curLSN || k.GroupID != curGID {
				curLSN = k.EnqueueLSN
				curGID = k.GroupID
				hasCur = true
				resolvedCur = false
				lastExaminedEpoch = 0
			}
			if resolvedCur {
				continue
			}
			v := vIt.Value()
			lastExaminedEpoch = v.epoch
			if !IsValidColdIdxEpoch(v.epoch, maxValidEpoch, aborted) {
				continue
			}
			resolvedCur = true
			if v.deleted {
				hasLastCompleted = true
				lastCompLSN = k.EnqueueLSN
				lastCompGID = k.GroupID
				continue
			}
			if len(res.Entries) == opts.Limit {
				res.HasMore = true
				setNextCursor()
				return res, nil
			}
			pf := v.val
			pf.SpillEpoch = v.epoch
			res.Entries = append(res.Entries, pf)
			hasLastCompleted = true
			lastCompLSN = k.EnqueueLSN
			lastCompGID = k.GroupID
		}
	}
	return res, nil
}

func (m *MemColdIndex) resolvePendingFinFromItemKeyLocked(itemKey queue.ItemKey, enqueueLSN uint64, maxValidEpoch uint64) (ColdPendingFinalize, bool) {
	if m.pendingFinItems.tree == nil {
		return ColdPendingFinalize{}, false
	}
	vers, ok := m.pendingFinItems.tree.Get(itemKey)
	if !ok || vers == nil || vers.Len() == 0 {
		return ColdPendingFinalize{}, false
	}
	var vIt memBTreeIter[uint64, memMVCCVer[ColdPendingFinalize]]
	vIt.init(vers)
	for ok := vIt.SeekGE(maxValidEpoch); ok; ok = vIt.Next() {
		v := vIt.Value()
		if !v.deleted && v.val.EnqueueLSN == enqueueLSN {
			return v.val, true
		}
	}
	return ColdPendingFinalize{}, false
}

// ListColdPendingFinalizesByScope scans 'x' in O(log N + MaxPhysicalKeys) using
// the B-tree-ordered pendingFinScopes index for opts.Scope.L4 in ascending
// (AtMS, FinalizeItemKey, EnqueueLSN) order and filters exact Scope (L1..L3).
func (m *MemColdIndex) ListColdPendingFinalizesByScope(opts ColdPendingFinalizeScopeListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error) {
	if err := validateColdPendingFinalizeScopeListOptions(&opts); err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdPendingFinalizeListResult{}, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 || m.pendingFinScopes.lenKeys() == 0 {
		return ColdPendingFinalizeListResult{}, nil
	}

	var zero16 [16]byte
	var zeroItem queue.ItemKey
	afterAtMS := opts.AfterAtMS
	afterItemKey := opts.AfterItemIDHash
	afterLSN := opts.AfterEnqueueLSN
	afterGID := opts.AfterGroupID
	if opts.HasCursor && !opts.HasAfterAtMS && afterItemKey == zeroItem && afterGID != zero16 {
		afterItemKey = queue.FinalizeItemKey(afterGID)
		if pf, found := m.resolvePendingFinFromItemKeyLocked(afterItemKey, afterLSN, maxValidEpoch); found {
			afterAtMS = pf.AtMS
		}
	}

	resumingSlotAtEpoch := opts.HasCursor && opts.HasEpochCursor && opts.BeforeEpoch > 1
	var kIt memBTreeIter[coldPendingFinScopeKey, *memBTree[uint64, memMVCCVer[ColdPendingFinalize]]]
	kIt.init(m.pendingFinScopes.tree)
	var hasKey bool
	if opts.HasCursor {
		cursorKey := coldPendingFinScopeKey{ScopeL4: opts.Scope.L4, AtMS: afterAtMS, ItemIDHash: afterItemKey, EnqueueLSN: afterLSN}
		if resumingSlotAtEpoch {
			hasKey = kIt.SeekGE(cursorKey)
		} else {
			hasKey = kIt.SeekGT(cursorKey)
		}
	} else if opts.HasFromMS {
		hasKey = kIt.SeekGE(coldPendingFinScopeKey{ScopeL4: opts.Scope.L4, AtMS: opts.FromMS})
	} else {
		hasKey = kIt.SeekGE(coldPendingFinScopeKey{ScopeL4: opts.Scope.L4, AtMS: math.MinInt64})
	}

	maxPhys := opts.MaxPhysicalKeys
	var (
		res               ColdPendingFinalizeListResult
		curAtMS           int64
		curItemKey        queue.ItemKey
		curLSN            uint64
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompAtMS      int64
		lastCompItemKey   queue.ItemKey
		lastCompLSN       uint64
		lastCompGID       [16]byte
	)
	finalizeCursor := func() {
		if res.HasNextCursor && res.NextAfterGroupID == zero16 && res.NextAfterItemIDHash != zeroItem {
			if pf, found := m.resolvePendingFinFromItemKeyLocked(res.NextAfterItemIDHash, res.NextAfterEnqueueLSN, maxValidEpoch); found {
				res.NextAfterGroupID = pf.GroupID
			}
		}
	}
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterAtMS = lastCompAtMS
			res.NextAfterItemIDHash = lastCompItemKey
			res.NextAfterEnqueueLSN = lastCompLSN
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterAtMS = afterAtMS
			res.NextAfterItemIDHash = afterItemKey
			res.NextAfterEnqueueLSN = afterLSN
			res.NextAfterGroupID = afterGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
		finalizeCursor()
	}

	for ; hasKey; hasKey = kIt.Next() {
		k := kIt.Key()
		if k.ScopeL4 != opts.Scope.L4 {
			break
		}
		if opts.HasFromMS && k.AtMS < opts.FromMS {
			continue
		}
		if opts.HasUntilMS && k.AtMS > opts.UntilMS {
			break
		}
		vers := kIt.Value()
		if vers == nil || vers.Len() == 0 {
			continue
		}
		var vIt memBTreeIter[uint64, memMVCCVer[ColdPendingFinalize]]
		vIt.init(vers)
		var hasVer bool
		if resumingSlotAtEpoch && k.AtMS == afterAtMS && k.ItemIDHash == afterItemKey && k.EnqueueLSN == afterLSN {
			hasVer = vIt.SeekGT(opts.BeforeEpoch)
		} else {
			hasVer = vIt.SeekFirst()
		}
		if !hasVer {
			continue
		}

		if hasCur && (k.AtMS != curAtMS || k.ItemIDHash != curItemKey || k.EnqueueLSN != curLSN) {
			hasLastCompleted = true
			lastCompAtMS = curAtMS
			lastCompItemKey = curItemKey
			lastCompLSN = curLSN
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
			curGID = zero16
		}

		for ; hasVer; hasVer = vIt.Next() {
			if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
				res.HitPhysicalBudget = true
				res.HasMore = true
				if hasCur && !resolvedCur {
					if lastExaminedEpoch > 1 {
						res.HasNextCursor = true
						res.NextAfterAtMS = curAtMS
						res.NextAfterItemIDHash = curItemKey
						res.NextAfterEnqueueLSN = curLSN
						res.NextAfterGroupID = curGID
						res.HasNextEpochCursor = true
						res.NextBeforeEpoch = lastExaminedEpoch
						finalizeCursor()
					} else {
						hasLastCompleted = true
						lastCompAtMS = curAtMS
						lastCompItemKey = curItemKey
						lastCompLSN = curLSN
						lastCompGID = curGID
						setNextCursor()
					}
				} else {
					setNextCursor()
				}
				return res, nil
			}
			res.PhysicalKeysExamined++
			if !hasCur || k.AtMS != curAtMS || k.ItemIDHash != curItemKey || k.EnqueueLSN != curLSN {
				curAtMS = k.AtMS
				curItemKey = k.ItemIDHash
				curLSN = k.EnqueueLSN
				curGID = zero16
				hasCur = true
				resolvedCur = false
				lastExaminedEpoch = 0
			}
			if resolvedCur {
				continue
			}
			v := vIt.Value()
			lastExaminedEpoch = v.epoch
			if !IsValidColdIdxEpoch(v.epoch, maxValidEpoch, aborted) {
				continue
			}
			resolvedCur = true
			if v.deleted {
				hasLastCompleted = true
				lastCompAtMS = k.AtMS
				lastCompItemKey = k.ItemIDHash
				lastCompLSN = k.EnqueueLSN
				lastCompGID = zero16
				continue
			}
			pf := v.val
			curGID = pf.GroupID
			if pf.Scope != opts.Scope {
				hasLastCompleted = true
				lastCompAtMS = k.AtMS
				lastCompItemKey = k.ItemIDHash
				lastCompLSN = k.EnqueueLSN
				lastCompGID = pf.GroupID
				continue
			}
			if len(res.Entries) == opts.Limit {
				res.HasMore = true
				setNextCursor()
				return res, nil
			}
			pf.SpillEpoch = v.epoch
			res.Entries = append(res.Entries, pf)
			hasLastCompleted = true
			lastCompAtMS = k.AtMS
			lastCompItemKey = k.ItemIDHash
			lastCompLSN = k.EnqueueLSN
			lastCompGID = pf.GroupID
		}
	}
	return res, nil
}

// scrubMemOrderedMVCCPhase runs crash-safe bounded scrub on one memOrderedMVCC
// index in O(log N + maxKeys*log V), matching scrubPebbleRunPhase's
// marker-retention semantics.
func scrubMemOrderedMVCCPhase[K comparable, V any](
	ctx context.Context,
	o *memOrderedMVCC[K, V],
	nextKey []byte,
	encodePrefix func(k K) []byte,
	encodeWithEpoch func(k K, ep uint64) []byte,
	decodeCursor func(nextKey []byte) (K, uint64, bool, error),
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	stats *ColdIndexScrubStats,
) (hitBudget bool, outNextKey []byte, err error) {
	if o.lenKeys() == 0 {
		return false, nil, nil
	}

	var kIt memBTreeIter[K, *memBTree[uint64, memMVCCVer[V]]]
	kIt.init(o.tree)

	var cursorKey K
	var cursorMaxEp uint64
	hasCursorEp := false
	var hasKey bool
	if len(nextKey) > 0 {
		var dErr error
		cursorKey, cursorMaxEp, hasCursorEp, dErr = decodeCursor(nextKey)
		if dErr != nil {
			return false, nil, dErr
		}
		hasKey = kIt.SeekGE(cursorKey)
	} else {
		hasKey = kIt.SeekFirst()
	}

	for hasKey {
		if err := ctx.Err(); err != nil {
			return false, nil, err
		}
		k := kIt.Key()
		vers := kIt.Value()
		if vers == nil || vers.Len() == 0 {
			o.tree.Delete(k)
			hasKey = kIt.SeekGT(k)
			continue
		}

		var vIt memBTreeIter[uint64, memMVCCVer[V]]
		vIt.init(vers)
		var hasVer bool
		if hasCursorEp && k == cursorKey {
			hasVer = vIt.SeekGE(cursorMaxEp)
		} else {
			hasVer = vIt.SeekFirst()
		}
		hasCursorEp = false

		sawValidInRange := false
		hasRetainedDelete := false
		var retainedDeleteEpoch uint64
		var olderDeletes []uint64
		stoppedMidGroup := false

		for hasVer {
			stats.Scanned++
			v := vIt.Value()
			if v.epoch > maxEpoch {
				if stats.Scanned >= maxKeys {
					return true, encodeWithEpoch(k, maxEpoch), nil
				}
				hasVer = vIt.Next()
				continue
			}

			if IsEpochAborted(v.epoch, aborted) {
				olderDeletes = append(olderDeletes, v.epoch)
			} else if sawValidInRange {
				olderDeletes = append(olderDeletes, v.epoch)
			} else {
				sawValidInRange = true
				if v.deleted {
					hasRetainedDelete = true
					retainedDeleteEpoch = v.epoch
				}
			}

			// Mid-group bounded stop: retain retainedDeleteEpoch if older versions remain.
			if stats.Scanned >= maxKeys && len(olderDeletes) > 0 {
				if vIt.Next() {
					o.deleteEpochs(k, olderDeletes)
					stats.Deleted += len(olderDeletes)
					return true, encodeWithEpoch(k, maxEpoch), nil
				}
				stoppedMidGroup = true
				break
			}
			hasVer = vIt.Next()
		}

		// Group complete: delete olderDeletes AND retainedDeleteEpoch together.
		if hasRetainedDelete {
			olderDeletes = append(olderDeletes, retainedDeleteEpoch)
		}
		removedEntireKey := false
		if len(olderDeletes) > 0 {
			beforeLen := o.lenKeys()
			o.deleteEpochs(k, olderDeletes)
			stats.Deleted += len(olderDeletes)
			removedEntireKey = o.lenKeys() < beforeLen
		}
		if stats.Scanned >= maxKeys || stoppedMidGroup {
			if kIt.SeekGT(k) {
				return true, encodePrefix(kIt.Key()), nil
			}
			return false, nil, nil
		}
		if removedEntireKey {
			hasKey = kIt.SeekGT(k)
		} else {
			hasKey = kIt.Next()
		}
	}
	return false, nil, nil
}

func (m *MemColdIndex) scrubRunPhasesLocked(
	ctx context.Context,
	nextPhase uint8,
	nextKey []byte,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	stats *ColdIndexScrubStats,
) (uint8, []byte, error) {
	if nextPhase == coldIdxScrubPhaseRun && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.runs, nextKey,
			func(gid [16]byte) []byte {
				b := make([]byte, 1+16)
				b[0] = coldIdxPrefixRun
				copy(b[1:17], gid[:])
				return b
			},
			func(gid [16]byte, ep uint64) []byte {
				var b [coldIdxRunKeyLen]byte
				encodeColdIdxRunKey(&b, gid, ep)
				return b[:]
			},
			func(nk []byte) ([16]byte, uint64, bool, error) {
				if (len(nk) != 1+16 && len(nk) != coldIdxRunKeyLen) || nk[0] != coldIdxPrefixRun {
					return [16]byte{}, 0, false, fmt.Errorf("%w: invalid run scrub cursor", ErrColdIndexCorrupt)
				}
				var gid [16]byte
				copy(gid[:], nk[1:17])
				if len(nk) == coldIdxRunKeyLen {
					return gid, ^binary.BigEndian.Uint64(nk[17:25]), true, nil
				}
				return gid, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhaseSingletonLock
		nextKey = nil
	}

	if nextPhase == coldIdxScrubPhaseSingletonLock && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.singletonLocks, nextKey,
			func(lk ColdSingletonLockKey) []byte {
				b := make([]byte, 1+16+16)
				b[0] = coldIdxPrefixSingletonLock
				copy(b[1:17], lk.ScopeL4[:])
				copy(b[17:33], lk.KeyHash[:])
				return b
			},
			func(lk ColdSingletonLockKey, ep uint64) []byte {
				var b [coldIdxSingletonLockKeyLen]byte
				encodeColdIdxSingletonLockKey(&b, lk.ScopeL4, lk.KeyHash, ep)
				return b[:]
			},
			func(nk []byte) (ColdSingletonLockKey, uint64, bool, error) {
				if (len(nk) != 1+16+16 && len(nk) != coldIdxSingletonLockKeyLen) || nk[0] != coldIdxPrefixSingletonLock {
					return ColdSingletonLockKey{}, 0, false, fmt.Errorf("%w: invalid singleton lock scrub cursor", ErrColdIndexCorrupt)
				}
				var lk ColdSingletonLockKey
				copy(lk.ScopeL4[:], nk[1:17])
				copy(lk.KeyHash[:], nk[17:33])
				if len(nk) == coldIdxSingletonLockKeyLen {
					return lk, ^binary.BigEndian.Uint64(nk[33:41]), true, nil
				}
				return lk, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhaseRunItem
		nextKey = nil
	}

	if nextPhase == coldIdxScrubPhaseRunItem && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.runItems, nextKey,
			func(ik queue.ItemKey) []byte {
				b := make([]byte, 1+16)
				b[0] = coldIdxPrefixRunItem
				copy(b[1:17], ik[:])
				return b
			},
			func(ik queue.ItemKey, ep uint64) []byte {
				var b [coldIdxRunItemKeyLen]byte
				encodeColdIdxRunItemKey(&b, ik, ep)
				return b[:]
			},
			func(nk []byte) (queue.ItemKey, uint64, bool, error) {
				if (len(nk) != 1+16 && len(nk) != coldIdxRunItemKeyLen) || nk[0] != coldIdxPrefixRunItem {
					return queue.ItemKey{}, 0, false, fmt.Errorf("%w: invalid run item scrub cursor", ErrColdIndexCorrupt)
				}
				var ik queue.ItemKey
				copy(ik[:], nk[1:17])
				if len(nk) == coldIdxRunItemKeyLen {
					return ik, ^binary.BigEndian.Uint64(nk[17:25]), true, nil
				}
				return ik, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhaseRunPtr
		nextKey = nil
	}

	if nextPhase == coldIdxScrubPhaseRunPtr && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.runPtrs, nextKey,
			func(vk ColdRunPtrKey) []byte {
				b := make([]byte, 1+16+16)
				b[0] = coldIdxPrefixRunPtr
				copy(b[1:17], vk.PointerHash[:])
				copy(b[17:33], vk.GroupID[:])
				return b
			},
			func(vk ColdRunPtrKey, ep uint64) []byte {
				var b [coldIdxRunPtrKeyLen]byte
				encodeColdIdxRunPtrKey(&b, vk.PointerHash, vk.GroupID, ep)
				return b[:]
			},
			func(nk []byte) (ColdRunPtrKey, uint64, bool, error) {
				if (len(nk) != 1+16+16 && len(nk) != coldIdxRunPtrKeyLen) || nk[0] != coldIdxPrefixRunPtr {
					return ColdRunPtrKey{}, 0, false, fmt.Errorf("%w: invalid run pointer scrub cursor", ErrColdIndexCorrupt)
				}
				var vk ColdRunPtrKey
				copy(vk.PointerHash[:], nk[1:17])
				copy(vk.GroupID[:], nk[17:33])
				if len(nk) == coldIdxRunPtrKeyLen {
					return vk, ^binary.BigEndian.Uint64(nk[33:41]), true, nil
				}
				return vk, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhaseRunScopeTS
		nextKey = nil
	}

	if nextPhase == coldIdxScrubPhaseRunScopeTS && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.runScopeTS, nextKey,
			func(wk ColdRunScopeTSKey) []byte {
				b := make([]byte, 1+16+8+16)
				b[0] = coldIdxPrefixRunScopeTS
				copy(b[1:17], wk.ScopeL4[:])
				encodeOrderInt64(b[17:25], wk.GroupTS)
				copy(b[25:41], wk.GroupID[:])
				return b
			},
			func(wk ColdRunScopeTSKey, ep uint64) []byte {
				var b [coldIdxRunScopeTSKeyLen]byte
				encodeColdIdxRunScopeTSKey(&b, wk.ScopeL4, wk.GroupTS, wk.GroupID, ep)
				return b[:]
			},
			func(nk []byte) (ColdRunScopeTSKey, uint64, bool, error) {
				if (len(nk) != 1+16+8+16 && len(nk) != coldIdxRunScopeTSKeyLen) || nk[0] != coldIdxPrefixRunScopeTS {
					return ColdRunScopeTSKey{}, 0, false, fmt.Errorf("%w: invalid run scope-ts scrub cursor", ErrColdIndexCorrupt)
				}
				var wk ColdRunScopeTSKey
				copy(wk.ScopeL4[:], nk[1:17])
				wk.GroupTS = decodeOrderInt64(nk[17:25])
				copy(wk.GroupID[:], nk[25:41])
				if len(nk) == coldIdxRunScopeTSKeyLen {
					return wk, ^binary.BigEndian.Uint64(nk[41:49]), true, nil
				}
				return wk, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhasePendingFin
		nextKey = nil
	}

	if nextPhase == coldIdxScrubPhasePendingFin && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.pendingFins, nextKey,
			func(fk coldPendingFinSlotKey) []byte {
				b := make([]byte, 1+8+16)
				b[0] = coldIdxPrefixPendingFin
				binary.BigEndian.PutUint64(b[1:9], fk.EnqueueLSN)
				copy(b[9:25], fk.GroupID[:])
				return b
			},
			func(fk coldPendingFinSlotKey, ep uint64) []byte {
				var b [coldIdxPendingFinKeyLen]byte
				encodeColdIdxPendingFinKey(&b, fk.EnqueueLSN, fk.GroupID, ep)
				return b[:]
			},
			func(nk []byte) (coldPendingFinSlotKey, uint64, bool, error) {
				if (len(nk) != 1+8+16 && len(nk) != coldIdxPendingFinKeyLen) || nk[0] != coldIdxPrefixPendingFin {
					return coldPendingFinSlotKey{}, 0, false, fmt.Errorf("%w: invalid pending finalize scrub cursor", ErrColdIndexCorrupt)
				}
				var fk coldPendingFinSlotKey
				fk.EnqueueLSN = binary.BigEndian.Uint64(nk[1:9])
				copy(fk.GroupID[:], nk[9:25])
				if len(nk) == coldIdxPendingFinKeyLen {
					return fk, ^binary.BigEndian.Uint64(nk[25:33]), true, nil
				}
				return fk, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhasePendingFinItem
		nextKey = nil
	}

	if nextPhase == coldIdxScrubPhasePendingFinItem && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.pendingFinItems, nextKey,
			func(ik queue.ItemKey) []byte {
				b := make([]byte, 1+16)
				b[0] = coldIdxPrefixPendingFinItem
				copy(b[1:17], ik[:])
				return b
			},
			func(ik queue.ItemKey, ep uint64) []byte {
				var b [coldIdxPendingFinItemKeyLen]byte
				encodeColdIdxPendingFinItemKey(&b, ik, ep)
				return b[:]
			},
			func(nk []byte) (queue.ItemKey, uint64, bool, error) {
				if (len(nk) != 1+16 && len(nk) != coldIdxPendingFinItemKeyLen) || nk[0] != coldIdxPrefixPendingFinItem {
					return queue.ItemKey{}, 0, false, fmt.Errorf("%w: invalid pending finalize item scrub cursor", ErrColdIndexCorrupt)
				}
				var ik queue.ItemKey
				copy(ik[:], nk[1:17])
				if len(nk) == coldIdxPendingFinItemKeyLen {
					return ik, ^binary.BigEndian.Uint64(nk[17:25]), true, nil
				}
				return ik, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhasePendingFinScope
		nextKey = nil
	}

	if nextPhase == coldIdxScrubPhasePendingFinScope && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.pendingFinScopes, nextKey,
			func(xk coldPendingFinScopeKey) []byte {
				b := make([]byte, 1+16+8+16+8)
				b[0] = coldIdxPrefixPendingFinScope
				copy(b[1:17], xk.ScopeL4[:])
				encodeOrderInt64(b[17:25], xk.AtMS)
				copy(b[25:41], xk.ItemIDHash[:])
				binary.BigEndian.PutUint64(b[41:49], xk.EnqueueLSN)
				return b
			},
			func(xk coldPendingFinScopeKey, ep uint64) []byte {
				var b [coldIdxPendingFinScopeKeyLen]byte
				encodeColdIdxPendingFinScopeKey(&b, xk.ScopeL4, xk.AtMS, xk.ItemIDHash, xk.EnqueueLSN, ep)
				return b[:]
			},
			func(nk []byte) (coldPendingFinScopeKey, uint64, bool, error) {
				if (len(nk) != 1+16+8+16+8 && len(nk) != coldIdxPendingFinScopeKeyLen) || nk[0] != coldIdxPrefixPendingFinScope {
					return coldPendingFinScopeKey{}, 0, false, fmt.Errorf("%w: invalid pending finalize scope scrub cursor", ErrColdIndexCorrupt)
				}
				var xk coldPendingFinScopeKey
				copy(xk.ScopeL4[:], nk[1:17])
				xk.AtMS = decodeOrderInt64(nk[17:25])
				copy(xk.ItemIDHash[:], nk[25:41])
				xk.EnqueueLSN = binary.BigEndian.Uint64(nk[41:49])
				if len(nk) == coldIdxPendingFinScopeKeyLen {
					return xk, ^binary.BigEndian.Uint64(nk[49:57]), true, nil
				}
				return xk, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhaseCutBinding
		nextKey = nil
	}

	return nextPhase, nextKey, nil
}

func (m *MemColdIndex) appendRunSnapshotSectionsLocked(buf []byte) []byte {
	// 't' runs
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.runs.totalVersions()))
	var runValScratch []byte
	var tKIt memBTreeIter[[16]byte, *memBTree[uint64, memMVCCVer[ColdRunMeta]]]
	tKIt.init(m.runs.tree)
	for ok := tKIt.SeekFirst(); ok; ok = tKIt.Next() {
		gid := tKIt.Key()
		var vIt memBTreeIter[uint64, memMVCCVer[ColdRunMeta]]
		vIt.init(tKIt.Value())
		for vOK := vIt.SeekFirst(); vOK; vOK = vIt.Next() {
			v := vIt.Value()
			buf = append(buf, gid[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			runValScratch = encodeColdIdxRunVal(runValScratch, &v.val, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(runValScratch)))
			buf = append(buf, runValScratch...)
		}
	}

	// 'l' singleton locks
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.singletonLocks.totalVersions()))
	var ownerVal [coldIdxSingletonLockLiveValLen]byte
	var lKIt memBTreeIter[ColdSingletonLockKey, *memBTree[uint64, memMVCCVer[[16]byte]]]
	lKIt.init(m.singletonLocks.tree)
	for ok := lKIt.SeekFirst(); ok; ok = lKIt.Next() {
		lk := lKIt.Key()
		var vIt memBTreeIter[uint64, memMVCCVer[[16]byte]]
		vIt.init(lKIt.Value())
		for vOK := vIt.SeekFirst(); vOK; vOK = vIt.Next() {
			v := vIt.Value()
			buf = append(buf, lk.ScopeL4[:]...)
			buf = append(buf, lk.KeyHash[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			enc := encodeColdIdxOwnerVal(&ownerVal, v.val, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(enc)))
			buf = append(buf, enc...)
		}
	}

	// 'u' run items
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.runItems.totalVersions()))
	var uKIt memBTreeIter[queue.ItemKey, *memBTree[uint64, memMVCCVer[[16]byte]]]
	uKIt.init(m.runItems.tree)
	for ok := uKIt.SeekFirst(); ok; ok = uKIt.Next() {
		ik := uKIt.Key()
		var vIt memBTreeIter[uint64, memMVCCVer[[16]byte]]
		vIt.init(uKIt.Value())
		for vOK := vIt.SeekFirst(); vOK; vOK = vIt.Next() {
			v := vIt.Value()
			buf = append(buf, ik[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			enc := encodeColdIdxOwnerVal(&ownerVal, v.val, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(enc)))
			buf = append(buf, enc...)
		}
	}

	// 'v' pointer-to-run
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.runPtrs.totalVersions()))
	var presVal [1]byte
	var vKIt memBTreeIter[ColdRunPtrKey, *memBTree[uint64, memMVCCVer[struct{}]]]
	vKIt.init(m.runPtrs.tree)
	for ok := vKIt.SeekFirst(); ok; ok = vKIt.Next() {
		vk := vKIt.Key()
		var vIt memBTreeIter[uint64, memMVCCVer[struct{}]]
		vIt.init(vKIt.Value())
		for vOK := vIt.SeekFirst(); vOK; vOK = vIt.Next() {
			v := vIt.Value()
			buf = append(buf, vk.PointerHash[:]...)
			buf = append(buf, vk.GroupID[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			enc := encodeColdIdxPresenceVal(&presVal, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(enc)))
			buf = append(buf, enc...)
		}
	}

	// 'w' scope-ts-to-run
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.runScopeTS.totalVersions()))
	var wKIt memBTreeIter[ColdRunScopeTSKey, *memBTree[uint64, memMVCCVer[struct{}]]]
	wKIt.init(m.runScopeTS.tree)
	for ok := wKIt.SeekFirst(); ok; ok = wKIt.Next() {
		wk := wKIt.Key()
		var vIt memBTreeIter[uint64, memMVCCVer[struct{}]]
		vIt.init(wKIt.Value())
		for vOK := vIt.SeekFirst(); vOK; vOK = vIt.Next() {
			v := vIt.Value()
			buf = append(buf, wk.ScopeL4[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, uint64(wk.GroupTS))
			buf = append(buf, wk.GroupID[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			enc := encodeColdIdxPresenceVal(&presVal, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(enc)))
			buf = append(buf, enc...)
		}
	}

	// 'f' pending finalizes
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.pendingFins.totalVersions()))
	var finVal [coldIdxPendingFinLiveValLen]byte
	var fKIt memBTreeIter[coldPendingFinSlotKey, *memBTree[uint64, memMVCCVer[ColdPendingFinalize]]]
	fKIt.init(m.pendingFins.tree)
	for ok := fKIt.SeekFirst(); ok; ok = fKIt.Next() {
		fk := fKIt.Key()
		var vIt memBTreeIter[uint64, memMVCCVer[ColdPendingFinalize]]
		vIt.init(fKIt.Value())
		for vOK := vIt.SeekFirst(); vOK; vOK = vIt.Next() {
			v := vIt.Value()
			buf = binary.LittleEndian.AppendUint64(buf, fk.EnqueueLSN)
			buf = append(buf, fk.GroupID[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			enc := encodeColdIdxPendingFinVal(&finVal, &v.val, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(enc)))
			buf = append(buf, enc...)
		}
	}

	// 'k' pending finalize reverse index
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.pendingFinItems.totalVersions()))
	var finKVal [coldIdxPendingFinItemLiveValLen]byte
	var kKIt memBTreeIter[queue.ItemKey, *memBTree[uint64, memMVCCVer[ColdPendingFinalize]]]
	kKIt.init(m.pendingFinItems.tree)
	for ok := kKIt.SeekFirst(); ok; ok = kKIt.Next() {
		ik := kKIt.Key()
		var vIt memBTreeIter[uint64, memMVCCVer[ColdPendingFinalize]]
		vIt.init(kKIt.Value())
		for vOK := vIt.SeekFirst(); vOK; vOK = vIt.Next() {
			v := vIt.Value()
			buf = append(buf, ik[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			enc := encodeColdIdxPendingFinItemVal(&finKVal, &v.val, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(enc)))
			buf = append(buf, enc...)
		}
	}

	// 'x' scope-indexed pending finalizes
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.pendingFinScopes.totalVersions()))
	var xKIt memBTreeIter[coldPendingFinScopeKey, *memBTree[uint64, memMVCCVer[ColdPendingFinalize]]]
	xKIt.init(m.pendingFinScopes.tree)
	for ok := xKIt.SeekFirst(); ok; ok = xKIt.Next() {
		xk := xKIt.Key()
		var vIt memBTreeIter[uint64, memMVCCVer[ColdPendingFinalize]]
		vIt.init(xKIt.Value())
		for vOK := vIt.SeekFirst(); vOK; vOK = vIt.Next() {
			v := vIt.Value()
			buf = append(buf, xk.ScopeL4[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, uint64(xk.AtMS))
			buf = append(buf, xk.ItemIDHash[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, xk.EnqueueLSN)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			enc := encodeColdIdxPendingFinItemVal(&finKVal, &v.val, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(enc)))
			buf = append(buf, enc...)
		}
	}

	return buf
}

func decodeMemRunSnapshotSections(payload []byte, off int, out *decodedMemColdIndexSnapshot) (int, error) {
	// 't' runs
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated run count", ErrColdIndexCorrupt)
	}
	tCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range tCount {
		if len(payload)-off < 16+8+4 {
			return 0, fmt.Errorf("%w: truncated run record header", ErrColdIndexCorrupt)
		}
		var gid [16]byte
		copy(gid[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated run record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		meta, isDel, err := decodeColdIdxRunVal(gid, ep, payload[off:off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.runs.putBulk(gid, ep, meta, isDel)
	}
	out.runs.rebuildSorted()

	// 'l' singleton locks
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated singleton lock count", ErrColdIndexCorrupt)
	}
	lCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range lCount {
		if len(payload)-off < 16+16+8+4 {
			return 0, fmt.Errorf("%w: truncated singleton lock record header", ErrColdIndexCorrupt)
		}
		var lk ColdSingletonLockKey
		copy(lk.ScopeL4[:], payload[off:off+16])
		off += 16
		copy(lk.KeyHash[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated singleton lock record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		gid, isDel, err := decodeColdIdxOwnerVal(payload[off : off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.singletonLocks.putBulk(lk, ep, gid, isDel)
	}
	out.singletonLocks.rebuildSorted()

	// 'u' run items
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated run item count", ErrColdIndexCorrupt)
	}
	uCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range uCount {
		if len(payload)-off < 16+8+4 {
			return 0, fmt.Errorf("%w: truncated run item record header", ErrColdIndexCorrupt)
		}
		var ik queue.ItemKey
		copy(ik[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated run item record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		gid, isDel, err := decodeColdIdxOwnerVal(payload[off : off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.runItems.putBulk(ik, ep, gid, isDel)
	}
	out.runItems.rebuildSorted()

	// 'v' pointer-to-run
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated run pointer count", ErrColdIndexCorrupt)
	}
	vCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range vCount {
		if len(payload)-off < 16+16+8+4 {
			return 0, fmt.Errorf("%w: truncated run pointer record header", ErrColdIndexCorrupt)
		}
		var vk ColdRunPtrKey
		copy(vk.PointerHash[:], payload[off:off+16])
		off += 16
		copy(vk.GroupID[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated run pointer record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		isDel, err := decodeColdIdxPresenceVal(payload[off : off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.runPtrs.putBulk(vk, ep, struct{}{}, isDel)
	}
	out.runPtrs.rebuildSorted()

	// 'w' scope-ts-to-run
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated run scope-ts count", ErrColdIndexCorrupt)
	}
	wCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range wCount {
		if len(payload)-off < 16+8+16+8+4 {
			return 0, fmt.Errorf("%w: truncated run scope-ts record header", ErrColdIndexCorrupt)
		}
		var wk ColdRunScopeTSKey
		copy(wk.ScopeL4[:], payload[off:off+16])
		off += 16
		wk.GroupTS = int64(binary.LittleEndian.Uint64(payload[off : off+8]))
		off += 8
		copy(wk.GroupID[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated run scope-ts record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		isDel, err := decodeColdIdxPresenceVal(payload[off : off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.runScopeTS.putBulk(wk, ep, struct{}{}, isDel)
	}
	out.runScopeTS.rebuildSorted()

	// 'f' pending finalizes
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated pending finalize count", ErrColdIndexCorrupt)
	}
	fCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range fCount {
		if len(payload)-off < 8+16+8+4 {
			return 0, fmt.Errorf("%w: truncated pending finalize record header", ErrColdIndexCorrupt)
		}
		var fk coldPendingFinSlotKey
		fk.EnqueueLSN = binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		copy(fk.GroupID[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated pending finalize record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		pf, isDel, err := decodeColdIdxPendingFinVal(fk.EnqueueLSN, fk.GroupID, ep, payload[off:off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.pendingFins.putBulk(fk, ep, pf, isDel)
	}
	out.pendingFins.rebuildSorted()

	// 'k' pending finalize reverse index
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated pending finalize item count", ErrColdIndexCorrupt)
	}
	kCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range kCount {
		if len(payload)-off < 16+8+4 {
			return 0, fmt.Errorf("%w: truncated pending finalize item record header", ErrColdIndexCorrupt)
		}
		var ik queue.ItemKey
		copy(ik[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated pending finalize item record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		pf, isDel, err := decodeColdIdxPendingFinItemVal(ik, ep, payload[off:off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.pendingFinItems.putBulk(ik, ep, pf, isDel)
	}
	out.pendingFinItems.rebuildSorted()

	// 'x' scope-indexed pending finalizes
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated pending finalize scope count", ErrColdIndexCorrupt)
	}
	xCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range xCount {
		if len(payload)-off < 16+8+16+8+8+4 {
			return 0, fmt.Errorf("%w: truncated pending finalize scope record header", ErrColdIndexCorrupt)
		}
		var xk coldPendingFinScopeKey
		copy(xk.ScopeL4[:], payload[off:off+16])
		off += 16
		xk.AtMS = int64(binary.LittleEndian.Uint64(payload[off : off+8]))
		off += 8
		copy(xk.ItemIDHash[:], payload[off:off+16])
		off += 16
		xk.EnqueueLSN = binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated pending finalize scope record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		pf, isDel, err := decodeColdIdxPendingFinItemVal(xk.ItemIDHash, ep, payload[off:off+vLen])
		if err != nil {
			return 0, err
		}
		if !isDel && (pf.Scope.L4 != xk.ScopeL4 || pf.AtMS != xk.AtMS || pf.EnqueueLSN != xk.EnqueueLSN) {
			return 0, fmt.Errorf("%w: pending finalize scope snapshot key/value mismatch", ErrColdIndexCorrupt)
		}
		off += vLen
		out.pendingFinScopes.putBulk(xk, ep, pf, isDel)
	}
	out.pendingFinScopes.rebuildSorted()

	return off, nil
}
