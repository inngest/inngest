package engine

import (
	"bytes"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

const rangeIndexThreshold = 64

// dirNode indexes one pending name in an AVL tree.  maxLSN lets Range
// wait for the entire interval even if the page ends at the first name.
// only the stripe lock protects the records in this tree.
type dirNode struct {
	head        *rec
	left, right *dirNode
	maxLSN      uint64
	height      int
}

func (n *dirNode) depth() int {
	if n == nil {
		return 0
	}
	return n.height
}

func (n *dirNode) update() {
	n.height = 1 + max(n.left.depth(), n.right.depth())
	n.maxLSN = n.head.lsn
	if n.left != nil {
		n.maxLSN = max(n.maxLSN, n.left.maxLSN)
	}
	if n.right != nil {
		n.maxLSN = max(n.maxLSN, n.right.maxLSN)
	}
}

func (n *dirNode) rotateLeft() *dirNode {
	r := n.right
	n.right, r.left = r.left, n
	n.update()
	r.update()
	return r
}

func (n *dirNode) rotateRight() *dirNode {
	l := n.left
	n.left, l.right = l.right, n
	n.update()
	l.update()
	return l
}

func (n *dirNode) name() string {
	k := &n.head.key
	return bytesAsString(k.Name[:k.NameLen])
}

// detach clears links before another record uses the pool slot.
func (n *dirNode) detach() {
	if n == nil {
		return
	}
	n.left.detach()
	n.right.detach()
	*n = dirNode{}
}

// replace moves the links to the new head.  the old head can return
// to the pool as soon as the stripe unlocks.
func (n *dirNode) replace(head *rec) *dirNode {
	left, right := n.left, n.right
	*n = dirNode{}
	head.dirNode = dirNode{head: head, left: left, right: right}
	return &head.dirNode
}

func (n *dirNode) put(name string, head *rec) *dirNode {
	if n == nil {
		if head == nil {
			return nil
		}
		head.dirNode = dirNode{head: head, maxLSN: head.lsn, height: 1}
		return &head.dirNode
	}
	switch key := n.name(); {
	case name < key:
		n.left = n.left.put(name, head)
	case name > key:
		n.right = n.right.put(name, head)
	case head != nil:
		n = n.replace(head)
	case n.left == nil || n.right == nil:
		child := n.left
		if child == nil {
			child = n.right
		}
		*n = dirNode{}
		return child
	default:
		next := n.right
		for next.left != nil {
			next = next.left
		}
		successor := next.head
		n.right = n.right.put(next.name(), nil)
		n = n.replace(successor)
	}
	n.update()
	switch n.left.depth() - n.right.depth() {
	case 2:
		if n.left.right.depth() > n.left.left.depth() {
			n.left = n.left.rotateLeft()
		}
		return n.rotateRight()
	case -2:
		if n.right.left.depth() > n.right.right.depth() {
			n.right = n.right.rotateRight()
		}
		return n.rotateLeft()
	}
	return n
}

// zeroPadding keeps full key comparisons consistent with the WAL.
// the WAL stores only the bytes within each part's length.
func zeroPadding(k *kvstore.Key) bool {
	var zero kvstore.Key
	return bytes.Equal(k.NS[k.NSLen:], zero.NS[k.NSLen:]) &&
		bytes.Equal(k.Dir[k.DirLen:], zero.Dir[k.DirLen:]) &&
		bytes.Equal(k.Name[k.NameLen:], zero.Name[k.NameLen:])
}

// setDirHead updates the index before the old record returns to its pool.
// a RouteHash collision keeps both directories on the full key lookup path.
func (st *stripe) setDirHead(k *kvstore.Key, dh uint64, head *rec) {
	if k.Kind != kvstore.KindValue {
		if root := st.ordered[dh]; root != nil {
			root.detach()
			delete(st.ordered, dh)
		}
		return
	}
	first := st.dirRecs[dh]
	root := st.ordered[dh]
	if root != nil {
		if first == nil || first.dirSize < rangeIndexThreshold/2 || !sameDir(k, &root.head.key) {
			root.detach()
			delete(st.ordered, dh)
			return
		}
		if next := root.put(bytesAsString(k.Name[:k.NameLen]), head); next != nil {
			st.ordered[dh] = next
		} else {
			delete(st.ordered, dh)
		}
		return
	}
	if first == nil || first.dirSize != rangeIndexThreshold {
		return
	}
	for p := first; p != nil; p = p.dirNext {
		if !sameDir(k, &p.key) {
			root.detach()
			return
		}
		root = root.put(bytesAsString(p.key.Name[:p.key.NameLen]), p)
	}
	if st.ordered == nil {
		st.ordered = make(map[uint64]*dirNode)
	}
	st.ordered[dh] = root
}

type dirBounds struct {
	lower, upper string
	exclusive    bool
}

func (b dirBounds) below(name string) bool {
	return name < b.lower || b.exclusive && name == b.lower
}

// highest returns the greatest pending LSN in the interval.  after a
// split at an included name only one bound applies on each side.
func (n *dirNode) highest(b dirBounds) uint64 {
	if n == nil {
		return 0
	}
	if b.lower == "" && b.upper == "" {
		return n.maxLSN
	}
	name := n.name()
	if b.below(name) {
		return n.right.highest(b)
	}
	if b.upper != "" && name >= b.upper {
		return n.left.highest(b)
	}
	return max(n.head.lsn, n.left.highest(dirBounds{lower: b.lower, exclusive: b.exclusive}), n.right.highest(dirBounds{upper: b.upper}))
}

func (n *dirNode) scan(b dirBounds, reverse bool, visit func(*rec) bool) bool {
	if n == nil {
		return true
	}
	name := n.name()
	if b.below(name) {
		return n.right.scan(b, reverse, visit)
	}
	if b.upper != "" && name >= b.upper {
		return n.left.scan(b, reverse, visit)
	}
	first, last := n.left, n.right
	if reverse {
		first, last = last, first
	}
	return first.scan(b, reverse, visit) && visit(n.head) && last.scan(b, reverse, visit)
}
