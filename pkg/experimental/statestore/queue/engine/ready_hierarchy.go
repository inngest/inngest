package engine

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

var zeroScopeID [16]byte

// l1GroupKey identifies a root tenant node in ReadyHub's L1 -> L2 -> L3 -> L4
// -> L5 hierarchy. When a pointer leaves Scope.L1 empty (zero), its L4 scope ID
// is promoted as a synthetic L1 root so unscoped/legacy pointers retain
// independent per-L4 fairness and never collide with a real L1 UUID.
type l1GroupKey struct {
	id        [16]byte
	synthetic bool
}

type l2GroupKey struct {
	l1 l1GroupKey
	l2 [16]byte
}

type l3GroupKey struct {
	l2 l2GroupKey
	l3 [16]byte
}

type l4GroupKey struct {
	l3 l3GroupKey
	l4 [16]byte
}

func effectiveL1Key(scope queue.ScopePath) l1GroupKey {
	if scope.L1 != zeroScopeID {
		return l1GroupKey{id: scope.L1}
	}
	return l1GroupKey{id: scope.L4, synthetic: true}
}

func scopePathKeys(scope queue.ScopePath) (l1GroupKey, l2GroupKey, l3GroupKey, l4GroupKey) {
	k1 := effectiveL1Key(scope)
	k2 := l2GroupKey{l1: k1, l2: scope.L2}
	k3 := l3GroupKey{l2: k2, l3: scope.L3}
	k4 := l4GroupKey{l3: k3, l4: scope.L4}
	return k1, k2, k3, k4
}

func scopeIDHiLo(id [16]byte) (uint64, uint64) {
	return binary.BigEndian.Uint64(id[:8]), binary.BigEndian.Uint64(id[8:])
}

// scopeNode is implemented by every hierarchy group (*l1ReadyGroup,
// *l2ReadyGroup, *l3ReadyGroup, *l4ReadyGroup) for uniform O(1) lookup,
// scoped selection, subtree iteration, and weight/pause propagation.
type scopeNode interface {
	tierKey() readyTreeKey
	tierMinAtMS() int64
	tierWeight() uint64
	earliestEntry() *readyEntry
	selectWeighted(cutoffMS int64, rng *rand.Rand) *readyEntry
	forEachEntry(fn func(*readyEntry) bool) bool
	forEachEntryReverse(fn func(*readyEntry) bool) bool
}

// tierChild adds comparable to scopeNode for use as the type parameter of
// tierGroup[C] and readyWeightTree[C].
type tierChild interface {
	comparable
	scopeNode
}

// tierGroup[C] holds selectable child groups for one L1, L2, or L3 scope node
// using the same 3-tier storage progression as l4ReadyGroup:
//   - len == 1: stored inline in solo (zero extra allocations).
//   - small != nil (2 <= len <= readyGroupSmallMax): compact sorted slice.
//   - tree != nil (len > readyGroupSmallDemote): weight-augmented B+Tree.
type tierGroup[C tierChild] struct {
	level          uint8
	id             [16]byte
	synthetic      bool // true only for L1 nodes synthesized from L4 when Scope.L1 == zero
	hi             uint64
	lo             uint64
	minAtMS        int64
	earliestWeight uint16 // cached resolved weight of earliestEntry() so upward reconciliation never misses compensating len*weight changes
	treeWeight     uint64

	hasSolo bool
	solo    C
	small   []C
	tree    *readyWeightTree[C]
}

type l3ReadyGroup struct {
	tierGroup[*l4ReadyGroup]
	key    l3GroupKey
	parent *l2ReadyGroup
}

type l2ReadyGroup struct {
	tierGroup[*l3ReadyGroup]
	key    l2GroupKey
	parent *l1ReadyGroup
}

type l1ReadyGroup struct {
	tierGroup[*l2ReadyGroup]
	key l1GroupKey
}

func (g *tierGroup[C]) tierKey() readyTreeKey {
	return readyTreeKey{minAt: g.minAtMS, hi: g.hi, lo: g.lo}
}

func (g *tierGroup[C]) tierMinAtMS() int64 {
	return g.minAtMS
}

func (g *tierGroup[C]) tierWeight() uint64 {
	return g.treeWeight
}

func (g *tierGroup[C]) len() int {
	if g.tree != nil {
		return g.tree.len()
	}
	if len(g.small) > 0 {
		return len(g.small)
	}
	if g.hasSolo {
		return 1
	}
	return 0
}

func (g *tierGroup[C]) earliestChild() (C, bool) {
	if g.tree != nil {
		return g.tree.min()
	}
	if len(g.small) > 0 {
		return g.small[0], true
	}
	if g.hasSolo {
		return g.solo, true
	}
	var zero C
	return zero, false
}

func (g *tierGroup[C]) earliestEntry() *readyEntry {
	c, ok := g.earliestChild()
	if !ok {
		return nil
	}
	return c.earliestEntry()
}

func (g *tierGroup[C]) smallSearch(k readyTreeKey) int {
	lo, hi := 0, len(g.small)
	for lo < hi {
		mid := (lo + hi) >> 1
		if g.small[mid].tierKey().less(k) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func (g *tierGroup[C]) smallInsertSorted(c C) {
	pos := g.smallSearch(c.tierKey())
	var zero C
	g.small = append(g.small, zero)
	copy(g.small[pos+1:], g.small[pos:])
	g.small[pos] = c
}

func (g *tierGroup[C]) addChild(c C) {
	if g.tree == nil && g.small == nil && !g.hasSolo {
		g.solo = c
		g.hasSolo = true
		return
	}
	if g.hasSolo {
		old := g.solo
		var zero C
		g.solo = zero
		g.hasSolo = false
		if c.tierKey().less(old.tierKey()) {
			g.small = []C{c, old}
		} else {
			g.small = []C{old, c}
		}
		return
	}
	if g.small != nil {
		if len(g.small) < readyGroupSmallMax {
			g.smallInsertSorted(c)
			return
		}
		tr := &readyWeightTree[C]{}
		for _, prev := range g.small {
			tr.insert(prev.tierKey(), prev, prev.tierWeight())
		}
		tr.insert(c.tierKey(), c, c.tierWeight())
		g.small = nil
		g.tree = tr
		return
	}
	g.tree.insert(c.tierKey(), c, c.tierWeight())
}

func (g *tierGroup[C]) reconcileChild(oldKey readyTreeKey, c C) {
	if g.hasSolo {
		return
	}
	newKey := c.tierKey()
	if g.small != nil {
		if !oldKey.eq(newKey) {
			for pos, x := range g.small {
				if x == c {
					last := len(g.small) - 1
					copy(g.small[pos:], g.small[pos+1:])
					var zero C
					g.small[last] = zero
					g.small = g.small[:last]
					break
				}
			}
			g.smallInsertSorted(c)
		}
		return
	}
	if g.tree == nil {
		return
	}
	if !oldKey.eq(newKey) {
		g.tree.delete(oldKey)
		g.tree.insert(newKey, c, c.tierWeight())
		return
	}
	g.tree.updateWeight(newKey, c.tierWeight())
}

func (g *tierGroup[C]) removeChild(oldKey readyTreeKey, c C) {
	if g.hasSolo {
		if g.solo == c {
			var zero C
			g.solo = zero
			g.hasSolo = false
		}
		return
	}
	if g.small != nil {
		for pos, x := range g.small {
			if x == c {
				last := len(g.small) - 1
				copy(g.small[pos:], g.small[pos+1:])
				var zero C
				g.small[last] = zero
				g.small = g.small[:last]
				break
			}
		}
		if len(g.small) == 1 {
			g.solo = g.small[0]
			g.hasSolo = true
			g.small = nil
		} else if len(g.small) == 0 {
			g.small = nil
		}
		return
	}
	if g.tree != nil {
		g.tree.delete(oldKey)
		n := g.tree.len()
		if n == 0 {
			g.tree = nil
		} else if n == 1 {
			rem, _ := g.tree.min()
			g.tree = nil
			g.solo = rem
			g.hasSolo = true
		} else if n <= readyGroupSmallDemote {
			small := make([]C, 0, n)
			g.tree.forEach(func(x C) bool {
				small = append(small, x)
				return true
			})
			g.tree = nil
			g.small = small
		}
	}
}

func (g *tierGroup[C]) selectWeighted(cutoffMS int64, rng *rand.Rand) *readyEntry {
	if g.hasSolo {
		return g.solo.selectWeighted(cutoffMS, rng)
	}
	if g.small != nil {
		var dueW uint64
		dueN := 0
		for _, c := range g.small {
			if c.tierMinAtMS() > cutoffMS {
				break
			}
			dueW += c.tierWeight()
			dueN++
		}
		if dueN <= 1 {
			return g.small[0].selectWeighted(cutoffMS, rng)
		}
		target := rng.Uint64N(dueW)
		for i := range dueN - 1 {
			w := g.small[i].tierWeight()
			if target < w {
				return g.small[i].selectWeighted(cutoffMS, rng)
			}
			target -= w
		}
		return g.small[dueN-1].selectWeighted(cutoffMS, rng)
	}
	dueW := g.tree.prefixWeight(cutoffMS)
	chosen := g.tree.findByWeight(rng.Uint64N(dueW))
	return chosen.selectWeighted(cutoffMS, rng)
}

func (g *tierGroup[C]) forEachChild(fn func(C) bool) bool {
	if g.tree != nil {
		stopped := false
		g.tree.forEach(func(c C) bool {
			if !fn(c) {
				stopped = true
				return false
			}
			return true
		})
		return !stopped
	}
	if len(g.small) > 0 {
		for _, c := range g.small {
			if !fn(c) {
				return false
			}
		}
		return true
	}
	if g.hasSolo {
		return fn(g.solo)
	}
	return true
}

func (g *tierGroup[C]) forEachChildReverse(fn func(C) bool) bool {
	if g.tree != nil {
		stopped := false
		g.tree.forEachReverse(func(c C) bool {
			if !fn(c) {
				stopped = true
				return false
			}
			return true
		})
		return !stopped
	}
	if len(g.small) > 0 {
		for i := len(g.small) - 1; i >= 0; i-- {
			if !fn(g.small[i]) {
				return false
			}
		}
		return true
	}
	if g.hasSolo {
		return fn(g.solo)
	}
	return true
}

func (g *tierGroup[C]) forEachEntry(fn func(*readyEntry) bool) bool {
	return g.forEachChild(func(c C) bool {
		return c.forEachEntry(fn)
	})
}

func (g *tierGroup[C]) forEachEntryReverse(fn func(*readyEntry) bool) bool {
	return g.forEachChildReverse(func(c C) bool {
		return c.forEachEntryReverse(fn)
	})
}

func (g *tierGroup[C]) refreshChildWeights() {
	if g.tree != nil {
		g.tree.refreshWeights(func(c C) uint64 {
			return c.tierWeight()
		})
	}
}

func (g *tierGroup[C]) verifyChildren(label string, checkChild func(C) error) error {
	n := g.len()
	if n == 0 {
		return fmt.Errorf("readyHub: empty %s still indexed", label)
	}
	if n == 1 {
		if !g.hasSolo || g.small != nil || g.tree != nil {
			return fmt.Errorf("readyHub: %s len=1 must use solo (hasSolo=%v small=%v tree=%v)", label, g.hasSolo, g.small != nil, g.tree != nil)
		}
		if err := checkChild(g.solo); err != nil {
			return err
		}
	} else if g.small != nil {
		if g.hasSolo || g.tree != nil {
			return fmt.Errorf("readyHub: %s small tier must be exclusive", label)
		}
		if len(g.small) < 2 || len(g.small) > readyGroupSmallMax {
			return fmt.Errorf("readyHub: %s small len=%d out of [2,%d]", label, len(g.small), readyGroupSmallMax)
		}
		var prevKey readyTreeKey
		for i, c := range g.small {
			if i > 0 && !prevKey.less(c.tierKey()) {
				return fmt.Errorf("readyHub: %s small order violated at %d", label, i)
			}
			prevKey = c.tierKey()
			if err := checkChild(c); err != nil {
				return err
			}
		}
	} else {
		if g.hasSolo || g.tree == nil || g.tree.len() <= readyGroupSmallDemote {
			return fmt.Errorf("readyHub: %s len=%d must use tree", label, n)
		}
		if err := g.tree.verify(
			func(c C) readyTreeKey { return c.tierKey() },
			func(c C) uint64 { return c.tierWeight() },
		); err != nil {
			return fmt.Errorf("readyHub: %s tree: %w", label, err)
		}
		var childErr error
		g.tree.forEach(func(c C) bool {
			if err := checkChild(c); err != nil {
				childErr = err
				return false
			}
			return true
		})
		if childErr != nil {
			return childErr
		}
	}
	earliest, ok := g.earliestChild()
	if !ok || g.minAtMS != earliest.tierMinAtMS() {
		return fmt.Errorf("readyHub: %s minAtMS (%d) != earliest child", label, g.minAtMS)
	}
	return nil
}

// scopeTargetList holds the hierarchy node(s) indexed under a single
// (ScopeLevel, ScopeID) pair in ReadyHub.byScope without allocating a slice in
// the common unique-UUID case (1 path per scope ID).
type scopeTargetList struct {
	solo  scopeNode
	extra []scopeNode
}

func (l *scopeTargetList) add(c scopeNode) {
	if l.solo == nil && len(l.extra) == 0 {
		l.solo = c
		return
	}
	if l.solo != nil {
		if l.solo == c {
			return
		}
		l.extra = []scopeNode{l.solo, c}
		l.solo = nil
		return
	}
	for _, x := range l.extra {
		if x == c {
			return
		}
	}
	l.extra = append(l.extra, c)
}

func (l *scopeTargetList) remove(c scopeNode) bool {
	if l.solo != nil {
		if l.solo == c {
			l.solo = nil
			return true
		}
		return false
	}
	for i, x := range l.extra {
		if x == c {
			last := len(l.extra) - 1
			l.extra[i] = l.extra[last]
			l.extra[last] = nil
			l.extra = l.extra[:last]
			if len(l.extra) == 1 {
				l.solo = l.extra[0]
				l.extra = nil
			} else if len(l.extra) == 0 {
				l.extra = nil
			}
			return l.solo == nil && len(l.extra) == 0
		}
	}
	return len(l.extra) == 0
}

func (l scopeTargetList) len() int {
	if l.solo != nil {
		return 1
	}
	return len(l.extra)
}

func (l scopeTargetList) forEach(fn func(scopeNode) bool) {
	if l.solo != nil {
		fn(l.solo)
		return
	}
	for _, c := range l.extra {
		if !fn(c) {
			return
		}
	}
}

// l4GroupList holds all *l4ReadyGroup instances sharing a raw Scope.L4 ID
// (length 1 in the canonical case, >1 only if distinct ancestors share an L4).
type l4GroupList struct {
	solo  *l4ReadyGroup
	extra []*l4ReadyGroup
}

func (l *l4GroupList) add(g *l4ReadyGroup) {
	if l.solo == nil && len(l.extra) == 0 {
		l.solo = g
		return
	}
	if l.solo != nil {
		if l.solo == g {
			return
		}
		l.extra = []*l4ReadyGroup{l.solo, g}
		l.solo = nil
		return
	}
	for _, x := range l.extra {
		if x == g {
			return
		}
	}
	l.extra = append(l.extra, g)
}

func (l *l4GroupList) remove(g *l4ReadyGroup) bool {
	if l.solo != nil {
		if l.solo == g {
			l.solo = nil
			return true
		}
		return false
	}
	for i, x := range l.extra {
		if x == g {
			last := len(l.extra) - 1
			l.extra[i] = l.extra[last]
			l.extra[last] = nil
			l.extra = l.extra[:last]
			if len(l.extra) == 1 {
				l.solo = l.extra[0]
				l.extra = nil
			} else if len(l.extra) == 0 {
				l.extra = nil
			}
			return l.solo == nil && len(l.extra) == 0
		}
	}
	return len(l.extra) == 0
}

func (l l4GroupList) len() int {
	if l.solo != nil {
		return 1
	}
	return len(l.extra)
}

func (l l4GroupList) totalEntries() int {
	if l.solo != nil {
		return l.solo.len()
	}
	n := 0
	for _, g := range l.extra {
		n += g.len()
	}
	return n
}

func (l l4GroupList) forEach(fn func(*l4ReadyGroup) bool) {
	if l.solo != nil {
		fn(l.solo)
		return
	}
	for _, g := range l.extra {
		if !fn(g) {
			return
		}
	}
}

// l1SelectableMaxHeap is an intrusive typed max-heap of selectable entries
// within a single effective L1 tenant, maintained lazily only when
// ReadyHub.maxEntriesPerL1 > 0.
type l1SelectableMaxHeap []*readyEntry

func l1SelectableMaxLess(a, b *readyEntry) bool {
	if a.minAtMS != b.minAtMS {
		return a.minAtMS > b.minAtMS
	}
	if a.routeHash != b.routeHash {
		return a.routeHash > b.routeHash
	}
	return a.entryID > b.entryID
}

func (h *l1SelectableMaxHeap) swap(i, j int) {
	s := *h
	s[i], s[j] = s[j], s[i]
	s[i].l1SelMaxIdx = i
	s[j].l1SelMaxIdx = j
}

func (h *l1SelectableMaxHeap) siftUp(i int) {
	s := *h
	for i > 0 {
		p := (i - 1) / 2
		if !l1SelectableMaxLess(s[i], s[p]) {
			break
		}
		h.swap(i, p)
		i = p
	}
}

func (h *l1SelectableMaxHeap) siftDown(i int) bool {
	s := *h
	n := len(s)
	i0 := i
	for {
		left := 2*i + 1
		if left >= n {
			break
		}
		best := left
		if right := left + 1; right < n && l1SelectableMaxLess(s[right], s[left]) {
			best = right
		}
		if !l1SelectableMaxLess(s[best], s[i]) {
			break
		}
		h.swap(i, best)
		i = best
	}
	return i > i0
}

func (h *l1SelectableMaxHeap) push(e *readyEntry) {
	e.l1SelMaxIdx = len(*h)
	*h = append(*h, e)
	h.siftUp(e.l1SelMaxIdx)
}

func (h *l1SelectableMaxHeap) pop() *readyEntry {
	s := *h
	if len(s) == 0 {
		return nil
	}
	top := s[0]
	h.remove(top)
	return top
}

func (h *l1SelectableMaxHeap) fix(e *readyEntry) {
	idx := e.l1SelMaxIdx
	s := *h
	if idx < 0 || idx >= len(s) || s[idx] != e {
		return
	}
	if !h.siftDown(idx) {
		h.siftUp(idx)
	}
}

func (h *l1SelectableMaxHeap) remove(e *readyEntry) {
	idx := e.l1SelMaxIdx
	s := *h
	n := len(s)
	if idx < 0 || idx >= n || s[idx] != e {
		e.l1SelMaxIdx = -1
		return
	}
	last := n - 1
	if idx != last {
		h.swap(idx, last)
	}
	s[last] = nil
	*h = s[:last]
	e.l1SelMaxIdx = -1
	if idx < len(*h) {
		if !h.siftDown(idx) {
			h.siftUp(idx)
		}
	}
}

// l1DeferredMaxHeap is an intrusive typed max-heap of deferred entries within
// a single effective L1 tenant, maintained lazily only when
// ReadyHub.maxEntriesPerL1 > 0.
type l1DeferredMaxHeap []*readyEntry

func l1DeferredMaxLess(a, b *readyEntry) bool {
	return deferredEntryLessMin(b, a)
}

func (h *l1DeferredMaxHeap) swap(i, j int) {
	s := *h
	s[i], s[j] = s[j], s[i]
	s[i].l1DefMaxIdx = i
	s[j].l1DefMaxIdx = j
}

func (h *l1DeferredMaxHeap) siftUp(i int) {
	s := *h
	for i > 0 {
		p := (i - 1) / 2
		if !l1DeferredMaxLess(s[i], s[p]) {
			break
		}
		h.swap(i, p)
		i = p
	}
}

func (h *l1DeferredMaxHeap) siftDown(i int) bool {
	s := *h
	n := len(s)
	i0 := i
	for {
		left := 2*i + 1
		if left >= n {
			break
		}
		best := left
		if right := left + 1; right < n && l1DeferredMaxLess(s[right], s[left]) {
			best = right
		}
		if !l1DeferredMaxLess(s[best], s[i]) {
			break
		}
		h.swap(i, best)
		i = best
	}
	return i > i0
}

func (h *l1DeferredMaxHeap) push(e *readyEntry) {
	e.l1DefMaxIdx = len(*h)
	*h = append(*h, e)
	h.siftUp(e.l1DefMaxIdx)
}

func (h *l1DeferredMaxHeap) fix(e *readyEntry) {
	idx := e.l1DefMaxIdx
	s := *h
	if idx < 0 || idx >= len(s) || s[idx] != e {
		return
	}
	if !h.siftDown(idx) {
		h.siftUp(idx)
	}
}

func (h *l1DeferredMaxHeap) remove(e *readyEntry) {
	idx := e.l1DefMaxIdx
	s := *h
	n := len(s)
	if idx < 0 || idx >= n || s[idx] != e {
		e.l1DefMaxIdx = -1
		return
	}
	last := n - 1
	if idx != last {
		h.swap(idx, last)
	}
	s[last] = nil
	*h = s[:last]
	e.l1DefMaxIdx = -1
	if idx < len(*h) {
		if !h.siftDown(idx) {
			h.siftUp(idx)
		}
	}
}
