package desc

import (
	"math/bits"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// scopePageSize is 64 interned ScopePath slots per page (64 * 72B = 4608B).
	scopePageSize        = 64
	scopeSparseThreshold = scopePageSize / 4
)

// scopeSlot is a 72-byte pointer-free interned ScopePath slot.
type scopeSlot struct {
	scope    queue.ScopePath
	refCount uint32
	hash     uint32
}

// scopePage is a fixed-size, pointer-free page of 64 scopeSlots.
type scopePage [scopePageSize]scopeSlot

type pageListState uint8

const (
	pageStateNil pageListState = iota
	pageStateIdle
	pageStatePartial
	pageStateFull
)

type scopePageMeta struct {
	freeMask uint64
	prev     int32
	next     int32
	used     uint16
	state    pageListState
}

// scopeTable interns 64-byte queue.ScopePath values into refcounted 32-bit
// scope handles stored in 64-slot pointer-free pages. Up to idleReserve empty
// pages are kept warm to avoid allocations across empty/active churn.
type scopeTable struct {
	pages       []*scopePage
	meta        []scopePageMeta
	index       slotIndex
	partialHead int32
	idleHead    int32
	nilHead     int32
	liveCount   uint32
	livePages   uint32
	idlePages   uint32
	idleReserve uint32
}

func newScopeTable(idleReserve uint32) scopeTable {
	return scopeTable{
		partialHead: -1,
		idleHead:    -1,
		nilHead:     -1,
		idleReserve: idleReserve,
	}
}

func (st *scopeTable) len() uint32 {
	return st.liveCount
}

func (st *scopeTable) pageBytes() int64 {
	return int64(st.livePages)*int64(unsafe.Sizeof(scopePage{})) +
		int64(cap(st.pages))*int64(unsafe.Sizeof((*scopePage)(nil))) +
		int64(cap(st.meta))*int64(unsafe.Sizeof(scopePageMeta{}))
}

func (st *scopeTable) indexBytes() int64 {
	return st.index.bytes()
}

func (st *scopeTable) lookup(scope queue.ScopePath) (uint32, bool) {
	h := hashScopePath(scope)
	slot, ok := st.index.lookup(h, func(slot uint32) bool {
		e := st.entryPtr(slot)
		return e != nil && e.refCount > 0 && e.scope == scope
	})
	if !ok {
		return 0, false
	}
	return slot + 1, true
}

// intern increments the refcount of scope (inserting it if absent) and returns
// its 1-based scope handle.
func (st *scopeTable) intern(scope queue.ScopePath) uint32 {
	h := hashScopePath(scope)
	if slot, ok := st.index.lookup(h, func(slot uint32) bool {
		e := st.entryPtr(slot)
		return e != nil && e.refCount > 0 && e.scope == scope
	}); ok {
		st.entryPtr(slot).refCount++
		return slot + 1
	}

	slot := st.allocSlot()
	e := st.entryPtr(slot)
	e.scope = scope
	e.refCount = 1
	e.hash = h
	st.index.insert(h, slot)
	st.liveCount++
	return slot + 1
}

// release decrements the refcount for handle and evicts the entry when it
// reaches zero, parking or releasing the backing page when empty.
func (st *scopeTable) release(handle uint32) {
	if handle == 0 {
		return
	}
	slot := handle - 1
	e := st.entryPtr(slot)
	if e == nil || e.refCount == 0 {
		return
	}
	e.refCount--
	if e.refCount > 0 {
		return
	}
	h := e.hash
	*e = scopeSlot{}
	st.index.delete(h, slot, st.idleReserve > 0)
	st.liveCount--
	st.freeSlot(slot)
}

func (st *scopeTable) get(handle uint32) (queue.ScopePath, bool) {
	if handle == 0 {
		return queue.ScopePath{}, false
	}
	e := st.entryPtr(handle - 1)
	if e == nil || e.refCount == 0 {
		return queue.ScopePath{}, false
	}
	return e.scope, true
}

func (st *scopeTable) entryPtr(slot uint32) *scopeSlot {
	pageIdx := int(slot / scopePageSize)
	if pageIdx >= len(st.pages) {
		return nil
	}
	pg := st.pages[pageIdx]
	if pg == nil {
		return nil
	}
	return &pg[slot%scopePageSize]
}

func (st *scopeTable) allocSlot() uint32 {
	var pageIdx int32
	if st.partialHead != -1 {
		pageIdx = st.partialHead
	} else if st.idleHead != -1 {
		pageIdx = st.idleHead
		st.unlinkIdle(pageIdx)
		st.idlePages--
		st.linkPartial(pageIdx)
	} else if st.nilHead != -1 {
		pageIdx = st.nilHead
		st.unlinkNil(pageIdx)
		st.pages[pageIdx] = new(scopePage)
		st.livePages++
		m := &st.meta[pageIdx]
		m.freeMask = ^uint64(0)
		m.used = 0
		st.linkPartial(pageIdx)
	} else {
		pageIdx = int32(len(st.pages))
		st.pages = append(st.pages, new(scopePage))
		st.livePages++
		st.meta = append(st.meta, scopePageMeta{
			freeMask: ^uint64(0),
			prev:     -1,
			next:     -1,
		})
		st.linkPartial(pageIdx)
	}
	return st.allocOnPage(pageIdx)
}

func (st *scopeTable) allocOnPage(pageIdx int32) uint32 {
	m := &st.meta[pageIdx]
	bit := uint32(bits.TrailingZeros64(m.freeMask))
	m.freeMask &^= uint64(1) << bit
	m.used++
	if m.used == scopePageSize {
		st.unlinkPartial(pageIdx)
		m.state = pageStateFull
	}
	return uint32(pageIdx)*scopePageSize + bit
}

func (st *scopeTable) freeSlot(slot uint32) {
	pageIdx := int32(slot / scopePageSize)
	off := slot % scopePageSize
	m := &st.meta[pageIdx]
	m.freeMask |= uint64(1) << off
	m.used--
	if m.state == pageStateFull {
		st.linkPartial(pageIdx)
	}
	if m.used == 0 {
		st.unlinkPartial(pageIdx)
		if st.idlePages < st.idleReserve {
			st.linkIdle(pageIdx)
			st.idlePages++
		} else {
			st.pages[pageIdx] = nil
			st.livePages--
			st.linkNil(pageIdx)
			st.trimTrailingNil()
		}
	}
}

func (st *scopeTable) reclaimIdle() {
	for st.idleHead != -1 {
		idx := st.idleHead
		st.unlinkIdle(idx)
		st.idlePages--
		st.pages[idx] = nil
		st.livePages--
		st.linkNil(idx)
	}
	st.trimTrailingNil()
	st.index.reclaim()
}

// activatePage promotes an idle or nil scope page slot into partial state so
// compaction can relocate sparse high-index scopes into empty low-index pages.
func (st *scopeTable) activatePage(pg int32) {
	m := &st.meta[pg]
	switch m.state {
	case pageStateIdle:
		st.unlinkIdle(pg)
		st.idlePages--
		st.linkPartial(pg)
	case pageStateNil:
		st.unlinkNil(pg)
		st.pages[pg] = new(scopePage)
		st.livePages++
		m.freeMask = ^uint64(0)
		m.used = 0
		st.linkPartial(pg)
	}
}

// findCompactionTarget returns the lowest partial page index < limit, or falls
// back to promoting the lowest idle/nil page index < limit when no partial
// page exists below limit.
func (st *scopeTable) findCompactionTarget(start, limit int) (int, bool) {
	for i := start; i < limit; i++ {
		if st.meta[i].state == pageStatePartial && st.meta[i].used > 0 && st.meta[i].used < scopePageSize {
			return i, true
		}
	}
	for i := 0; i < limit; i++ {
		if st.meta[i].state == pageStateIdle || st.meta[i].state == pageStateNil {
			st.activatePage(int32(i))
			return i, true
		}
	}
	return -1, false
}

// compactSparse relocates up to maxMoves scope entries from high-index sparse
// pages (used <= scopeSparseThreshold) onto lower-index partial pages (or onto
// the lowest empty low-index page if no lower partial page exists), writing
// oldHandle -> newHandle mappings into remap.
func (st *scopeTable) compactSparse(maxMoves int, remap map[uint32]uint32) int {
	if maxMoves <= 0 || len(st.pages) < 2 {
		return 0
	}
	moved := 0
	lo := 0
	hi := len(st.pages) - 1
	for moved < maxMoves && hi > 0 {
		for hi > 0 && !(st.meta[hi].state == pageStatePartial && st.meta[hi].used > 0 && st.meta[hi].used <= scopeSparseThreshold) {
			hi--
		}
		if hi == 0 {
			break
		}
		target, ok := st.findCompactionTarget(lo, hi)
		if !ok {
			break
		}
		lo = target
		srcPg := st.pages[hi]
		for off := uint32(0); off < scopePageSize && moved < maxMoves; off++ {
			if srcPg[off].refCount == 0 {
				continue
			}
			if lo >= hi || !(st.meta[lo].state == pageStatePartial && st.meta[lo].used < scopePageSize) {
				target, ok = st.findCompactionTarget(lo, hi)
				if !ok {
					return moved
				}
				lo = target
			}
			oldSlot := uint32(hi)*scopePageSize + off
			newSlot := st.allocOnPage(int32(lo))
			entry := srcPg[off]
			st.pages[lo][newSlot%scopePageSize] = entry
			st.index.updateSlot(entry.hash, oldSlot, newSlot)
			srcPg[off] = scopeSlot{}
			st.freeSlot(oldSlot)
			remap[oldSlot+1] = newSlot + 1
			moved++
			if hi >= len(st.pages) || st.pages[hi] == nil || st.meta[hi].used == 0 {
				break
			}
		}
		if hi >= len(st.pages) {
			hi = len(st.pages) - 1
		} else if st.meta[hi].used == 0 || st.meta[hi].state != pageStatePartial {
			hi--
		}
	}
	return moved
}

func (st *scopeTable) hasSparseCompactionWork() bool {
	hi := len(st.pages) - 1
	for hi > 0 && !(st.meta[hi].state == pageStatePartial && st.meta[hi].used > 0 && st.meta[hi].used <= scopeSparseThreshold) {
		hi--
	}
	if hi <= 0 {
		return false
	}
	for i := 0; i < hi; i++ {
		stState := st.meta[i].state
		if (stState == pageStatePartial && st.meta[i].used > 0 && st.meta[i].used < scopePageSize) ||
			stState == pageStateIdle || stState == pageStateNil {
			return true
		}
	}
	return false
}

func (st *scopeTable) trimTrailingNil() {
	for n := len(st.pages); n > 0 && st.pages[n-1] == nil; n = len(st.pages) {
		idx := int32(n - 1)
		st.unlinkNil(idx)
		st.pages = st.pages[:n-1]
		st.meta = st.meta[:n-1]
	}
	if len(st.pages) == 0 {
		st.pages = nil
		st.meta = nil
		return
	}
	if cap(st.pages) >= 64 && len(st.pages)*4 <= cap(st.pages) {
		newPages := make([]*scopePage, len(st.pages))
		copy(newPages, st.pages)
		st.pages = newPages

		newMeta := make([]scopePageMeta, len(st.meta))
		copy(newMeta, st.meta)
		st.meta = newMeta
	}
}

func (st *scopeTable) linkPartial(idx int32) {
	m := &st.meta[idx]
	m.prev = -1
	m.next = st.partialHead
	m.state = pageStatePartial
	if st.partialHead != -1 {
		st.meta[st.partialHead].prev = idx
	}
	st.partialHead = idx
}

func (st *scopeTable) unlinkPartial(idx int32) {
	m := &st.meta[idx]
	if m.prev != -1 {
		st.meta[m.prev].next = m.next
	} else {
		st.partialHead = m.next
	}
	if m.next != -1 {
		st.meta[m.next].prev = m.prev
	}
	m.prev = -1
	m.next = -1
}

func (st *scopeTable) linkIdle(idx int32) {
	m := &st.meta[idx]
	m.prev = -1
	m.next = st.idleHead
	m.state = pageStateIdle
	if st.idleHead != -1 {
		st.meta[st.idleHead].prev = idx
	}
	st.idleHead = idx
}

func (st *scopeTable) unlinkIdle(idx int32) {
	m := &st.meta[idx]
	if m.prev != -1 {
		st.meta[m.prev].next = m.next
	} else {
		st.idleHead = m.next
	}
	if m.next != -1 {
		st.meta[m.next].prev = m.prev
	}
	m.prev = -1
	m.next = -1
}

func (st *scopeTable) linkNil(idx int32) {
	m := &st.meta[idx]
	m.prev = -1
	m.next = st.nilHead
	m.state = pageStateNil
	if st.nilHead != -1 {
		st.meta[st.nilHead].prev = idx
	}
	st.nilHead = idx
}

func (st *scopeTable) unlinkNil(idx int32) {
	m := &st.meta[idx]
	if m.prev != -1 {
		st.meta[m.prev].next = m.next
	} else {
		st.nilHead = m.next
	}
	if m.next != -1 {
		st.meta[m.next].prev = m.prev
	}
	m.prev = -1
	m.next = -1
}
