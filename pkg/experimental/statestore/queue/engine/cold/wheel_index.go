package coldqueue

import (
	"fmt"
	"sync"
)

const (
	// Compact B-tree geometry (degree 16 => 15..31 keys per non-root node),
	// matching queue/engine/head_window.go with zero external dependencies.
	wheelTreeDegree  = 16
	wheelTreeMaxKeys = 2*wheelTreeDegree - 1
	wheelTreeMinKeys = wheelTreeDegree - 1
)

var wheelSecNodePool = sync.Pool{
	New: func() any {
		return new(wheelSecNode)
	},
}

func allocWheelSecNode(leaf bool) *wheelSecNode {
	n := wheelSecNodePool.Get().(*wheelSecNode)
	n.leaf = leaf
	return n
}

func freeWheelSecNode(n *wheelSecNode) {
	if n == nil {
		return
	}
	*n = wheelSecNode{}
	wheelSecNodePool.Put(n)
}

type wheelLevelKey struct {
	vshard VShardID
	level  uint8
}

type wheelSecNode struct {
	leaf     bool
	n        int
	keys     [wheelTreeMaxKeys]int64
	children [wheelTreeMaxKeys + 1]*wheelSecNode
}

// wheelSecTree is a compact in-memory ordered B-tree storing unique int64
// bucketTimeSec values in ascending order for a single (vshard, level).
type wheelSecTree struct {
	root  *wheelSecNode
	count int
}

// Len returns the number of keys stored in the tree.
func (t *wheelSecTree) Len() int {
	return t.count
}

// Insert inserts sec into the tree in O(log B). Returns false if sec is already present.
func (t *wheelSecTree) Insert(sec int64) bool {
	if t.root == nil {
		t.root = allocWheelSecNode(true)
		t.root.keys[0] = sec
		t.root.n = 1
		t.count = 1
		return true
	}
	if t.root.n == wheelTreeMaxKeys {
		newRoot := allocWheelSecNode(false)
		newRoot.children[0] = t.root
		newRoot.splitChild(0)
		t.root = newRoot
	}
	if !t.root.insertNonFull(sec) {
		return false
	}
	t.count++
	return true
}

// Delete removes sec from the tree in O(log B). Returns false if sec was not present.
func (t *wheelSecTree) Delete(sec int64) bool {
	if t.root == nil || t.count == 0 {
		return false
	}
	removed := t.root.remove(sec)
	// Always collapse an empty root even when removed is false, since top-down
	// merging during a miss on a 1-key root can reduce root.n from 1 to 0.
	if t.root.n == 0 {
		oldRoot := t.root
		if t.root.leaf {
			t.root = nil
		} else {
			t.root = t.root.children[0]
		}
		freeWheelSecNode(oldRoot)
	}
	if removed {
		t.count--
	}
	return removed
}

// Min returns the smallest key in the tree in O(log B).
func (t *wheelSecTree) Min() (int64, bool) {
	if t.root == nil || t.count == 0 {
		return 0, false
	}
	return t.root.minKey(), true
}

// NextAtOrAfter returns the smallest key in [minSec, maxSec] in O(log B),
// or (0, false) if no such key exists.
func (t *wheelSecTree) NextAtOrAfter(minSec, maxSec int64) (int64, bool) {
	if t.root == nil || t.count == 0 || minSec > maxSec {
		return 0, false
	}
	var candidate int64
	found := false
	cur := t.root
	for cur != nil {
		i := cur.search(minSec)
		if i < cur.n {
			if cur.keys[i] == minSec {
				return minSec, true
			}
			candidate = cur.keys[i]
			found = true
		}
		if cur.leaf {
			break
		}
		cur = cur.children[i]
	}
	if found && candidate <= maxSec {
		return candidate, true
	}
	return 0, false
}

// VerifyInvariants validates all B-tree structural and ordering invariants.
func (t *wheelSecTree) VerifyInvariants() error {
	if t.root == nil {
		if t.count != 0 {
			return fmt.Errorf("wheelSecTree: nil root with count=%d", t.count)
		}
		return nil
	}
	if t.count <= 0 {
		return fmt.Errorf("wheelSecTree: non-nil root with count=%d", t.count)
	}
	visited := 0
	leafDepth := -1
	var check func(n *wheelSecNode, depth int, hasMin bool, minBound int64, hasMax bool, maxBound int64) error
	check = func(n *wheelSecNode, depth int, hasMin bool, minBound int64, hasMax bool, maxBound int64) error {
		if n == nil {
			return fmt.Errorf("wheelSecTree: nil child at depth %d", depth)
		}
		if depth == 0 {
			if n.n < 1 || n.n > wheelTreeMaxKeys {
				return fmt.Errorf("wheelSecTree: root n=%d out of [1,%d]", n.n, wheelTreeMaxKeys)
			}
		} else {
			if n.n < wheelTreeMinKeys || n.n > wheelTreeMaxKeys {
				return fmt.Errorf("wheelSecTree: node at depth %d has n=%d out of [%d,%d]", depth, n.n, wheelTreeMinKeys, wheelTreeMaxKeys)
			}
		}
		for i := 0; i < n.n; i++ {
			k := n.keys[i]
			if i > 0 && k <= n.keys[i-1] {
				return fmt.Errorf("wheelSecTree: unsorted/duplicate keys at depth %d idx %d: %d <= %d", depth, i, k, n.keys[i-1])
			}
			if hasMin && k <= minBound {
				return fmt.Errorf("wheelSecTree: key %d <= minBound %d at depth %d", k, minBound, depth)
			}
			if hasMax && k >= maxBound {
				return fmt.Errorf("wheelSecTree: key %d >= maxBound %d at depth %d", k, maxBound, depth)
			}
			visited++
		}
		if n.leaf {
			if leafDepth == -1 {
				leafDepth = depth
			} else if leafDepth != depth {
				return fmt.Errorf("wheelSecTree: uneven leaf depths %d vs %d", leafDepth, depth)
			}
			for i := 0; i < len(n.children); i++ {
				if n.children[i] != nil {
					return fmt.Errorf("wheelSecTree: leaf at depth %d has non-nil child[%d]", depth, i)
				}
			}
			return nil
		}
		for i := 0; i <= n.n; i++ {
			cHasMin, cMin := hasMin, minBound
			cHasMax, cMax := hasMax, maxBound
			if i > 0 {
				cHasMin, cMin = true, n.keys[i-1]
			}
			if i < n.n {
				cHasMax, cMax = true, n.keys[i]
			}
			if err := check(n.children[i], depth+1, cHasMin, cMin, cHasMax, cMax); err != nil {
				return err
			}
		}
		for i := n.n + 1; i < len(n.children); i++ {
			if n.children[i] != nil {
				return fmt.Errorf("wheelSecTree: internal node at depth %d has stray non-nil child[%d]", depth, i)
			}
		}
		return nil
	}
	if err := check(t.root, 0, false, 0, false, 0); err != nil {
		return err
	}
	if visited != t.count {
		return fmt.Errorf("wheelSecTree: visited=%d != count=%d", visited, t.count)
	}
	return nil
}

func (n *wheelSecNode) search(sec int64) int {
	lo, hi := 0, n.n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if n.keys[mid] < sec {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func (n *wheelSecNode) splitChild(i int) {
	y := n.children[i]
	z := allocWheelSecNode(y.leaf)
	z.n = wheelTreeMinKeys
	copy(z.keys[:wheelTreeMinKeys], y.keys[wheelTreeDegree:wheelTreeMaxKeys])
	if !y.leaf {
		copy(z.children[:wheelTreeDegree], y.children[wheelTreeDegree:wheelTreeMaxKeys+1])
		clear(y.children[wheelTreeDegree : wheelTreeMaxKeys+1])
	}
	mid := y.keys[wheelTreeMinKeys]
	clear(y.keys[wheelTreeMinKeys:wheelTreeMaxKeys])
	y.n = wheelTreeMinKeys

	copy(n.children[i+2:n.n+2], n.children[i+1:n.n+1])
	n.children[i+1] = z
	copy(n.keys[i+1:n.n+1], n.keys[i:n.n])
	n.keys[i] = mid
	n.n++
}

func (n *wheelSecNode) insertNonFull(sec int64) bool {
	i := n.search(sec)
	if i < n.n && n.keys[i] == sec {
		return false
	}
	if n.leaf {
		copy(n.keys[i+1:n.n+1], n.keys[i:n.n])
		n.keys[i] = sec
		n.n++
		return true
	}
	if n.children[i].n == wheelTreeMaxKeys {
		n.splitChild(i)
		if sec == n.keys[i] {
			return false
		}
		if sec > n.keys[i] {
			i++
		}
	}
	return n.children[i].insertNonFull(sec)
}

func (n *wheelSecNode) remove(sec int64) bool {
	i := n.search(sec)
	found := i < n.n && n.keys[i] == sec

	if n.leaf {
		if !found {
			return false
		}
		copy(n.keys[i:n.n-1], n.keys[i+1:n.n])
		n.keys[n.n-1] = 0
		n.n--
		return true
	}

	if found {
		if n.children[i].n >= wheelTreeDegree {
			pred := n.children[i].maxKey()
			n.keys[i] = pred
			return n.children[i].remove(pred)
		}
		if n.children[i+1].n >= wheelTreeDegree {
			succ := n.children[i+1].minKey()
			n.keys[i] = succ
			return n.children[i+1].remove(succ)
		}
		n.mergeChildren(i)
		return n.children[i].remove(sec)
	}

	child := n.children[i]
	if child.n == wheelTreeMinKeys {
		if i > 0 && n.children[i-1].n >= wheelTreeDegree {
			n.borrowFromPrev(i)
		} else if i < n.n && n.children[i+1].n >= wheelTreeDegree {
			n.borrowFromNext(i)
		} else {
			if i == n.n {
				i--
			}
			n.mergeChildren(i)
		}
	}
	return n.children[i].remove(sec)
}

func (n *wheelSecNode) minKey() int64 {
	cur := n
	for !cur.leaf {
		cur = cur.children[0]
	}
	return cur.keys[0]
}

func (n *wheelSecNode) maxKey() int64 {
	cur := n
	for !cur.leaf {
		cur = cur.children[cur.n]
	}
	return cur.keys[cur.n-1]
}

func (n *wheelSecNode) borrowFromPrev(i int) {
	child := n.children[i]
	sibling := n.children[i-1]

	copy(child.keys[1:child.n+1], child.keys[:child.n])
	child.keys[0] = n.keys[i-1]
	if !child.leaf {
		copy(child.children[1:child.n+2], child.children[:child.n+1])
		child.children[0] = sibling.children[sibling.n]
		sibling.children[sibling.n] = nil
	}
	n.keys[i-1] = sibling.keys[sibling.n-1]
	sibling.keys[sibling.n-1] = 0
	child.n++
	sibling.n--
}

func (n *wheelSecNode) borrowFromNext(i int) {
	child := n.children[i]
	sibling := n.children[i+1]

	child.keys[child.n] = n.keys[i]
	if !child.leaf {
		child.children[child.n+1] = sibling.children[0]
		copy(sibling.children[:sibling.n], sibling.children[1:sibling.n+1])
		sibling.children[sibling.n] = nil
	}
	n.keys[i] = sibling.keys[0]
	copy(sibling.keys[:sibling.n-1], sibling.keys[1:sibling.n])
	sibling.keys[sibling.n-1] = 0
	child.n++
	sibling.n--
}

func (n *wheelSecNode) mergeChildren(i int) {
	child := n.children[i]
	sibling := n.children[i+1]

	child.keys[wheelTreeMinKeys] = n.keys[i]
	copy(child.keys[wheelTreeDegree:wheelTreeDegree+sibling.n], sibling.keys[:sibling.n])
	if !child.leaf {
		copy(child.children[wheelTreeDegree:wheelTreeDegree+sibling.n+1], sibling.children[:sibling.n+1])
	}
	child.n += sibling.n + 1

	copy(n.keys[i:n.n-1], n.keys[i+1:n.n])
	n.keys[n.n-1] = 0
	copy(n.children[i+1:n.n], n.children[i+2:n.n+1])
	n.children[n.n] = nil
	n.n--
	freeWheelSecNode(sibling)
}

func (s *ODirectFIFOWheelStore) wheelIndexInsertLocked(vshard VShardID, level uint8, bucketSec int64) {
	if s.wheelIndex == nil {
		s.wheelIndex = make(map[wheelLevelKey]*wheelSecTree)
	}
	lk := wheelLevelKey{vshard: vshard, level: level}
	tr := s.wheelIndex[lk]
	if tr == nil {
		tr = &wheelSecTree{}
		s.wheelIndex[lk] = tr
	}
	tr.Insert(bucketSec)
}

func (s *ODirectFIFOWheelStore) wheelIndexDeleteLocked(vshard VShardID, level uint8, bucketSec int64) {
	lk := wheelLevelKey{vshard: vshard, level: level}
	tr := s.wheelIndex[lk]
	if tr == nil {
		return
	}
	tr.Delete(bucketSec)
	if tr.Len() == 0 {
		delete(s.wheelIndex, lk)
	}
}

func (s *ODirectFIFOWheelStore) wheelIndexNextLocked(vshard VShardID, level uint8, minSec, maxSec int64) (int64, bool) {
	tr := s.wheelIndex[wheelLevelKey{vshard: vshard, level: level}]
	if tr == nil {
		return 0, false
	}
	return tr.NextAtOrAfter(minSec, maxSec)
}

func (s *ODirectFIFOWheelStore) rebuildWheelIndexLocked() {
	s.wheelIndex = make(map[wheelLevelKey]*wheelSecTree)
	for wk := range s.wheel {
		s.wheelIndexInsertLocked(wk.vshard, wk.level, wk.bucketTimeSec)
	}
}
