package engine

import (
	"bytes"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// parkedEntry tracks one parked pointer inside parkedIndex's intrusive min-heap.
type parkedEntry struct {
	ptr       queue.PointerKey
	routeHash uint64
	wakeAtMS  int64
	heapIdx   int
}

// parkedIndex maintains parked pointers with:
//   - byPtr for O(1) lookup, update, and removal,
//   - an intrusive min-heap ordered by (wakeAtMS, routeHash, PointerKey) for
//     O(1) zero-alloc idle expiry checks and O(K log K) earliest-K collection,
//   - byScopeL4 for O(scope's parked pointers) WakeGroup lookup.
//
// callers must own l0Wheel.mu.
type parkedIndex struct {
	byPtr     map[queue.PointerKey]*parkedEntry
	heap      []*parkedEntry
	byScopeL4 map[[16]byte]map[queue.PointerKey]struct{}
}

func parkedEntryLess(a, b *parkedEntry) bool {
	if a.wakeAtMS != b.wakeAtMS {
		return a.wakeAtMS < b.wakeAtMS
	}
	if a.routeHash != b.routeHash {
		return a.routeHash < b.routeHash
	}
	return pointerKeyLess(a.ptr, b.ptr)
}

func pointerKeyLess(a, b queue.PointerKey) bool {
	if a.BucketID != b.BucketID {
		return a.BucketID < b.BucketID
	}
	if a.KeyHash != b.KeyHash {
		return a.KeyHash < b.KeyHash
	}
	if a.BucketVer != b.BucketVer {
		return a.BucketVer < b.BucketVer
	}
	if c := bytes.Compare(a.Scope.L4[:], b.Scope.L4[:]); c != 0 {
		return c < 0
	}
	if c := bytes.Compare(a.Scope.L3[:], b.Scope.L3[:]); c != 0 {
		return c < 0
	}
	if c := bytes.Compare(a.Scope.L2[:], b.Scope.L2[:]); c != 0 {
		return c < 0
	}
	return bytes.Compare(a.Scope.L1[:], b.Scope.L1[:]) < 0
}

func (p *parkedIndex) heapSwap(i, j int) {
	p.heap[i], p.heap[j] = p.heap[j], p.heap[i]
	p.heap[i].heapIdx = i
	p.heap[j].heapIdx = j
}

func (p *parkedIndex) heapUp(i int) {
	for i > 0 {
		parent := (i - 1) / 2
		if !parkedEntryLess(p.heap[i], p.heap[parent]) {
			break
		}
		p.heapSwap(i, parent)
		i = parent
	}
}

func (p *parkedIndex) heapDown(i int) bool {
	i0 := i
	n := len(p.heap)
	for {
		left := 2*i + 1
		if left >= n {
			break
		}
		smallest := left
		if right := left + 1; right < n && parkedEntryLess(p.heap[right], p.heap[left]) {
			smallest = right
		}
		if !parkedEntryLess(p.heap[smallest], p.heap[i]) {
			break
		}
		p.heapSwap(i, smallest)
		i = smallest
	}
	return i > i0
}

func (p *parkedIndex) heapPush(e *parkedEntry) {
	idx := len(p.heap)
	e.heapIdx = idx
	p.heap = append(p.heap, e)
	p.heapUp(idx)
}

func (p *parkedIndex) heapRemove(e *parkedEntry) {
	idx := e.heapIdx
	n := len(p.heap)
	if idx < 0 || idx >= n || p.heap[idx] != e {
		e.heapIdx = -1
		return
	}
	last := n - 1
	if idx != last {
		p.heapSwap(idx, last)
	}
	p.heap[last] = nil
	p.heap = p.heap[:last]
	e.heapIdx = -1
	if idx < len(p.heap) {
		if !p.heapDown(idx) {
			p.heapUp(idx)
		}
	}
}

func (p *parkedIndex) heapFix(e *parkedEntry) {
	idx := e.heapIdx
	if idx < 0 || idx >= len(p.heap) || p.heap[idx] != e {
		return
	}
	if !p.heapDown(idx) {
		p.heapUp(idx)
	}
}

// Set inserts or updates ptr's wakeup deadline in O(log P).
func (p *parkedIndex) Set(ptr queue.PointerKey, wakeAtMS int64) {
	if e, exists := p.byPtr[ptr]; exists {
		if e.wakeAtMS == wakeAtMS {
			return
		}
		e.wakeAtMS = wakeAtMS
		p.heapFix(e)
		return
	}
	if p.byPtr == nil {
		p.byPtr = make(map[queue.PointerKey]*parkedEntry)
	}
	if p.byScopeL4 == nil {
		p.byScopeL4 = make(map[[16]byte]map[queue.PointerKey]struct{})
	}
	e := &parkedEntry{
		ptr:       ptr,
		routeHash: ptr.RouteHash(),
		wakeAtMS:  wakeAtMS,
		heapIdx:   -1,
	}
	p.byPtr[ptr] = e
	p.heapPush(e)
	sm := p.byScopeL4[ptr.Scope.L4]
	if sm == nil {
		sm = make(map[queue.PointerKey]struct{}, 1)
		p.byScopeL4[ptr.Scope.L4] = sm
	}
	sm[ptr] = struct{}{}
}

// Delete removes ptr from the index, min-heap, and L4 scope index in O(log P).
func (p *parkedIndex) Delete(ptr queue.PointerKey) bool {
	e, exists := p.byPtr[ptr]
	if !exists {
		return false
	}
	delete(p.byPtr, ptr)
	p.heapRemove(e)
	if sm := p.byScopeL4[ptr.Scope.L4]; sm != nil {
		delete(sm, ptr)
		if len(sm) == 0 {
			delete(p.byScopeL4, ptr.Scope.L4)
		}
	}
	return true
}

// CollectExpired returns parked pointers with wakeAtMS <= nowMS without
// mutating the index (pure read).
//
// Fast path: returns nil in O(1) with 0 allocations when no pointer has expired.
// When maxItems <= 0, collects all expired pointers in O(K) via heap traversal.
// When maxItems > 0, collects up to the earliest maxItems expired pointers in
// O(K log K) using an auxiliary index min-heap without mutating p.heap.
func (p *parkedIndex) CollectExpired(nowMS int64, maxItems int) []queue.PointerKey {
	n := len(p.heap)
	if n == 0 || p.heap[0].wakeAtMS > nowMS {
		return nil
	}
	if maxItems <= 0 {
		var out []queue.PointerKey
		var stackBuf [64]int
		stack := append(stackBuf[:0], 0)
		for len(stack) > 0 {
			idx := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			e := p.heap[idx]
			if e.wakeAtMS > nowMS {
				continue
			}
			out = append(out, e.ptr)
			right := 2*idx + 2
			if right < n && p.heap[right].wakeAtMS <= nowMS {
				stack = append(stack, right)
			}
			left := 2*idx + 1
			if left < n && p.heap[left].wakeAtMS <= nowMS {
				stack = append(stack, left)
			}
		}
		return out
	}

	var auxBuf [64]int
	aux := append(auxBuf[:0], 0)
	var out []queue.PointerKey
	for len(aux) > 0 && len(out) < maxItems {
		idx := aux[0]
		last := len(aux) - 1
		if last > 0 {
			aux[0] = aux[last]
			aux = aux[:last]
			i := 0
			for {
				l := 2*i + 1
				if l >= last {
					break
				}
				smallest := l
				if r := l + 1; r < last && parkedEntryLess(p.heap[aux[r]], p.heap[aux[l]]) {
					smallest = r
				}
				if !parkedEntryLess(p.heap[aux[smallest]], p.heap[aux[i]]) {
					break
				}
				aux[i], aux[smallest] = aux[smallest], aux[i]
				i = smallest
			}
		} else {
			aux = aux[:0]
		}

		out = append(out, p.heap[idx].ptr)
		if len(out) == maxItems {
			break
		}

		if left := 2*idx + 1; left < n && p.heap[left].wakeAtMS <= nowMS {
			aux = p.auxHeapPush(aux, left)
		}
		if right := 2*idx + 2; right < n && p.heap[right].wakeAtMS <= nowMS {
			aux = p.auxHeapPush(aux, right)
		}
	}
	return out
}

func (p *parkedIndex) auxHeapPush(aux []int, heapIdx int) []int {
	i := len(aux)
	aux = append(aux, heapIdx)
	for i > 0 {
		parent := (i - 1) / 2
		if !parkedEntryLess(p.heap[aux[i]], p.heap[aux[parent]]) {
			break
		}
		aux[i], aux[parent] = aux[parent], aux[i]
		i = parent
	}
	return aux
}

// ByGroupScope returns all parked pointers whose Scope.L4 == groupScope in
// O(scope's parked pointers) time.
func (p *parkedIndex) ByGroupScope(groupScope [16]byte) []queue.PointerKey {
	sm := p.byScopeL4[groupScope]
	if len(sm) == 0 {
		return nil
	}
	out := make([]queue.PointerKey, 0, len(sm))
	for ptr := range sm {
		out = append(out, ptr)
	}
	return out
}

// HasByGroupScope reports whether any pointer with Scope.L4 == groupScope is
// currently parked, in O(1) time with zero allocations.
func (p *parkedIndex) HasByGroupScope(groupScope [16]byte) bool {
	return len(p.byScopeL4[groupScope]) > 0
}

// Len returns the number of currently parked pointers.
func (p *parkedIndex) Len() int64 {
	return int64(len(p.byPtr))
}

// Clear removes all entries from the parked index.
func (p *parkedIndex) Clear() {
	for _, e := range p.heap {
		e.heapIdx = -1
	}
	clear(p.heap)
	p.heap = p.heap[:0]
	clear(p.byPtr)
	clear(p.byScopeL4)
}
