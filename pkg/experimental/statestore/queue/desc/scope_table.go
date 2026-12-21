package desc

import (
	"math/bits"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// scopePageSize is chosen so sizeof(scopePage) = 1024 * 72B = 73,728B,
	// an exact multiple of Go's 8 KiB span size (9 * 8 KiB) with zero waste.
	scopePageSize  = 1024
	scopeMaskWords = scopePageSize / 64
)

// scopeEntry is a 72-byte pointer-free interned ScopePath slot.
type scopeEntry struct {
	scope    queue.ScopePath
	refCount uint32
	hash     uint32
}

// scopePage is a fixed-size, non-relocating, pointer-free page of scopeEntry.
type scopePage [scopePageSize]scopeEntry

type pageListState uint8

const (
	pageStateNil pageListState = iota
	pageStatePartial
	pageStateFull
)

type scopePageMeta struct {
	freeMask [scopeMaskWords]uint64
	prev     int32
	next     int32
	used     uint16
	state    pageListState
}

// scopeTable interns 64-byte queue.ScopePath values into refcounted 32-bit
// ScopeHandles stored in non-relocating pointer-free pages. Entries are
// evicted as soon as refCount reaches 0 and empty pages are released.
type scopeTable struct {
	pages       []*scopePage
	meta        []scopePageMeta
	index       slotIndex
	partialHead int32
	nilHead     int32
	liveCount   uint32
	livePages   uint32
}

func newScopeTable() scopeTable {
	return scopeTable{
		partialHead: -1,
		nilHead:     -1,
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
// its 1-based ScopeHandle.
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
// reaches zero, releasing the backing page if empty.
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
	*e = scopeEntry{}
	st.index.delete(h, slot)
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

func (st *scopeTable) entryPtr(slot uint32) *scopeEntry {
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
	} else if st.nilHead != -1 {
		pageIdx = st.nilHead
		st.unlinkNil(pageIdx)
		st.pages[pageIdx] = new(scopePage)
		st.livePages++
		m := &st.meta[pageIdx]
		for i := range m.freeMask {
			m.freeMask[i] = ^uint64(0)
		}
		m.used = 0
		st.linkPartial(pageIdx)
	} else {
		pageIdx = int32(len(st.pages))
		st.pages = append(st.pages, new(scopePage))
		st.livePages++
		var m scopePageMeta
		for i := range m.freeMask {
			m.freeMask[i] = ^uint64(0)
		}
		m.prev = -1
		m.next = -1
		st.meta = append(st.meta, m)
		st.linkPartial(pageIdx)
	}

	m := &st.meta[pageIdx]
	var off uint32
	for w := range m.freeMask {
		if m.freeMask[w] != 0 {
			bit := uint32(bits.TrailingZeros64(m.freeMask[w]))
			m.freeMask[w] &^= uint64(1) << bit
			off = uint32(w)*64 + bit
			break
		}
	}
	m.used++
	if m.used == scopePageSize {
		st.unlinkPartial(pageIdx)
		m.state = pageStateFull
	}
	return uint32(pageIdx)*scopePageSize + off
}

func (st *scopeTable) freeSlot(slot uint32) {
	pageIdx := int32(slot / scopePageSize)
	off := slot % scopePageSize
	m := &st.meta[pageIdx]
	m.freeMask[off/64] |= uint64(1) << (off % 64)
	m.used--
	if m.state == pageStateFull {
		st.linkPartial(pageIdx)
	}
	if m.used == 0 {
		st.unlinkPartial(pageIdx)
		st.pages[pageIdx] = nil
		st.livePages--
		st.linkNil(pageIdx)
		st.trimTrailingNil()
	}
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
