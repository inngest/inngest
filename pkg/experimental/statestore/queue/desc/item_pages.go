package desc

import (
	"math/bits"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// singletonPageSize is 64 HotItems per page (64 * 72B = 4608B, zero pointers).
	singletonPageSize        = 64
	singletonSparseThreshold = singletonPageSize / 4

	// smallChunkCap is the maximum hot item count stored in StateSmall.
	// 16 * 72B = 1152B per chunk; 7 chunks per page = 8064B (fits 1 exact 8 KiB Go span).
	smallChunkCap        = 16
	smallChunksPerPage   = 7
	smallFullFreeMask    = (uint8(1) << smallChunksPerPage) - 1
	smallSparseThreshold = 2

	// deepDemoteThreshold is the hysteresis count at or below which StateDeep
	// demotes back to StateSmall, preventing oscillation across 16 <-> 17.
	deepDemoteThreshold = 8

	// deepPageCap is 56 HotItems per page (56 * 72B = 4032B, fits Go's 4 KiB size class).
	deepPageCap = 56

	// deepByIDMinCap is the initial open-addressed byID table capacity for StateDeep.
	deepByIDMinCap = 32
	// deepByIDMaxIdleCap caps backing slices retained in the idle buffer reserve.
	deepByIDMaxIdleCap = 128
)

// singletonPage is a 4608-byte pointer-free page of 64 HotItems for StateSingleton.
type singletonPage [singletonPageSize]HotItem

type singletonPageMeta struct {
	freeMask uint64
	prev     int32
	next     int32
	used     uint16
	state    pageListState
}

type singletonPool struct {
	pages       []*singletonPage
	meta        []singletonPageMeta
	partialHead int32
	idleHead    int32
	nilHead     int32
	liveSlots   uint32
	livePages   uint32
	idlePages   uint32
	idleReserve uint32
}

func newSingletonPool(idleReserve uint32) singletonPool {
	return singletonPool{
		partialHead: -1,
		idleHead:    -1,
		nilHead:     -1,
		idleReserve: idleReserve,
	}
}

func (p *singletonPool) bytes() int64 {
	return int64(p.livePages)*int64(unsafe.Sizeof(singletonPage{})) +
		int64(cap(p.pages))*int64(unsafe.Sizeof((*singletonPage)(nil))) +
		int64(cap(p.meta))*int64(unsafe.Sizeof(singletonPageMeta{}))
}

func (p *singletonPool) alloc() (pageIdx uint32, slotIdx uint32, item *HotItem) {
	var pg int32
	if p.partialHead != -1 {
		pg = p.partialHead
	} else if p.idleHead != -1 {
		pg = p.idleHead
		p.unlinkIdle(pg)
		p.idlePages--
		p.linkPartial(pg)
	} else if p.nilHead != -1 {
		pg = p.nilHead
		p.unlinkNil(pg)
		p.pages[pg] = new(singletonPage)
		p.livePages++
		m := &p.meta[pg]
		m.freeMask = ^uint64(0)
		m.used = 0
		p.linkPartial(pg)
	} else {
		pg = int32(len(p.pages))
		p.pages = append(p.pages, new(singletonPage))
		p.livePages++
		p.meta = append(p.meta, singletonPageMeta{
			freeMask: ^uint64(0),
			prev:     -1,
			next:     -1,
		})
		p.linkPartial(pg)
	}
	return p.allocOnPage(pg)
}

// activatePage promotes an idle or nil singleton page slot into partial state
// so compaction can relocate sparse high-index items into empty low-index pages.
func (p *singletonPool) activatePage(pg int32) {
	m := &p.meta[pg]
	switch m.state {
	case pageStateIdle:
		p.unlinkIdle(pg)
		p.idlePages--
		p.linkPartial(pg)
	case pageStateNil:
		p.unlinkNil(pg)
		p.pages[pg] = new(singletonPage)
		p.livePages++
		m.freeMask = ^uint64(0)
		m.used = 0
		p.linkPartial(pg)
	}
}

func (p *singletonPool) allocOnPage(pg int32) (uint32, uint32, *HotItem) {
	m := &p.meta[pg]
	bit := uint32(bits.TrailingZeros64(m.freeMask))
	m.freeMask &^= uint64(1) << bit
	m.used++
	p.liveSlots++
	if m.used == singletonPageSize {
		p.unlinkPartial(pg)
		m.state = pageStateFull
	}
	return uint32(pg), bit, &p.pages[pg][bit]
}

func (p *singletonPool) get(pageIdx, slotIdx uint32) *HotItem {
	return &p.pages[pageIdx][slotIdx]
}

func (p *singletonPool) free(pageIdx, slotIdx uint32) {
	pg := int32(pageIdx)
	p.pages[pg][slotIdx] = HotItem{}
	m := &p.meta[pg]
	m.freeMask |= uint64(1) << slotIdx
	m.used--
	p.liveSlots--
	if m.state == pageStateFull {
		p.linkPartial(pg)
	}
	if m.used == 0 {
		p.unlinkPartial(pg)
		if p.idlePages < p.idleReserve {
			p.linkIdle(pg)
			p.idlePages++
		} else {
			p.pages[pg] = nil
			p.livePages--
			p.linkNil(pg)
			p.trimTrailingNil()
		}
	}
}

func (p *singletonPool) reclaimIdle() {
	for p.idleHead != -1 {
		idx := p.idleHead
		p.unlinkIdle(idx)
		p.idlePages--
		p.pages[idx] = nil
		p.livePages--
		p.linkNil(idx)
	}
	p.trimTrailingNil()
}

func (p *singletonPool) trimTrailingNil() {
	for n := len(p.pages); n > 0 && p.pages[n-1] == nil; n = len(p.pages) {
		idx := int32(n - 1)
		p.unlinkNil(idx)
		p.pages = p.pages[:n-1]
		p.meta = p.meta[:n-1]
	}
	if len(p.pages) == 0 {
		p.pages = nil
		p.meta = nil
		return
	}
	if cap(p.pages) >= 64 && len(p.pages)*4 <= cap(p.pages) {
		newPages := make([]*singletonPage, len(p.pages))
		copy(newPages, p.pages)
		p.pages = newPages

		newMeta := make([]singletonPageMeta, len(p.meta))
		copy(newMeta, p.meta)
		p.meta = newMeta
	}
}

func (p *singletonPool) linkPartial(idx int32) {
	m := &p.meta[idx]
	m.prev = -1
	m.next = p.partialHead
	m.state = pageStatePartial
	if p.partialHead != -1 {
		p.meta[p.partialHead].prev = idx
	}
	p.partialHead = idx
}

func (p *singletonPool) unlinkPartial(idx int32) {
	m := &p.meta[idx]
	if m.prev != -1 {
		p.meta[m.prev].next = m.next
	} else {
		p.partialHead = m.next
	}
	if m.next != -1 {
		p.meta[m.next].prev = m.prev
	}
	m.prev = -1
	m.next = -1
}

func (p *singletonPool) linkIdle(idx int32) {
	m := &p.meta[idx]
	m.prev = -1
	m.next = p.idleHead
	m.state = pageStateIdle
	if p.idleHead != -1 {
		p.meta[p.idleHead].prev = idx
	}
	p.idleHead = idx
}

func (p *singletonPool) unlinkIdle(idx int32) {
	m := &p.meta[idx]
	if m.prev != -1 {
		p.meta[m.prev].next = m.next
	} else {
		p.idleHead = m.next
	}
	if m.next != -1 {
		p.meta[m.next].prev = m.prev
	}
	m.prev = -1
	m.next = -1
}

func (p *singletonPool) linkNil(idx int32) {
	m := &p.meta[idx]
	m.prev = -1
	m.next = p.nilHead
	m.state = pageStateNil
	if p.nilHead != -1 {
		p.meta[p.nilHead].prev = idx
	}
	p.nilHead = idx
}

func (p *singletonPool) unlinkNil(idx int32) {
	m := &p.meta[idx]
	if m.prev != -1 {
		p.meta[m.prev].next = m.next
	} else {
		p.nilHead = m.next
	}
	if m.next != -1 {
		p.meta[m.next].prev = m.prev
	}
	m.prev = -1
	m.next = -1
}

// smallChunk holds 2..16 HotItems sorted strictly by HotItemLess in contiguous
// slots [0:length] (1152 bytes, zero pointers).
type smallChunk [smallChunkCap]HotItem

// smallPage is an 8064-byte pointer-free page of 7 smallChunks (fits 1 Go 8 KiB span).
type smallPage [smallChunksPerPage]smallChunk

type smallPageMeta struct {
	prev     int32
	next     int32
	freeMask uint8
	used     uint8
	state    pageListState
}

type smallChunkPool struct {
	pages       []*smallPage
	meta        []smallPageMeta
	partialHead int32
	idleHead    int32
	nilHead     int32
	liveChunks  uint32
	livePages   uint32
	idlePages   uint32
	idleReserve uint32
}

func newSmallChunkPool(idleReserve uint32) smallChunkPool {
	return smallChunkPool{
		partialHead: -1,
		idleHead:    -1,
		nilHead:     -1,
		idleReserve: idleReserve,
	}
}

func (p *smallChunkPool) bytes() int64 {
	return int64(p.livePages)*int64(unsafe.Sizeof(smallPage{})) +
		int64(cap(p.pages))*int64(unsafe.Sizeof((*smallPage)(nil))) +
		int64(cap(p.meta))*int64(unsafe.Sizeof(smallPageMeta{}))
}

func (p *smallChunkPool) alloc() (pageIdx uint32, slotIdx uint32, chunk *smallChunk) {
	var pg int32
	if p.partialHead != -1 {
		pg = p.partialHead
	} else if p.idleHead != -1 {
		pg = p.idleHead
		p.unlinkIdle(pg)
		p.idlePages--
		p.linkPartial(pg)
	} else if p.nilHead != -1 {
		pg = p.nilHead
		p.unlinkNil(pg)
		p.pages[pg] = new(smallPage)
		p.livePages++
		m := &p.meta[pg]
		m.freeMask = smallFullFreeMask
		m.used = 0
		p.linkPartial(pg)
	} else {
		pg = int32(len(p.pages))
		p.pages = append(p.pages, new(smallPage))
		p.livePages++
		p.meta = append(p.meta, smallPageMeta{
			prev:     -1,
			next:     -1,
			freeMask: smallFullFreeMask,
		})
		p.linkPartial(pg)
	}
	return p.allocOnPage(pg)
}

// activatePage promotes an idle or nil small-chunk page slot into partial state
// so compaction can relocate sparse high-index chunks into empty low-index pages.
func (p *smallChunkPool) activatePage(pg int32) {
	m := &p.meta[pg]
	switch m.state {
	case pageStateIdle:
		p.unlinkIdle(pg)
		p.idlePages--
		p.linkPartial(pg)
	case pageStateNil:
		p.unlinkNil(pg)
		p.pages[pg] = new(smallPage)
		p.livePages++
		m.freeMask = smallFullFreeMask
		m.used = 0
		p.linkPartial(pg)
	}
}

func (p *smallChunkPool) allocOnPage(pg int32) (uint32, uint32, *smallChunk) {
	m := &p.meta[pg]
	bit := uint32(bits.TrailingZeros8(m.freeMask))
	m.freeMask &^= uint8(1) << bit
	m.used++
	p.liveChunks++
	if m.used == smallChunksPerPage {
		p.unlinkPartial(pg)
		m.state = pageStateFull
	}
	return uint32(pg), bit, &p.pages[pg][bit]
}

func (p *smallChunkPool) get(pageIdx, slotIdx uint32) *smallChunk {
	return &p.pages[pageIdx][slotIdx]
}

func (p *smallChunkPool) free(pageIdx, slotIdx uint32) {
	pg := int32(pageIdx)
	p.pages[pg][slotIdx] = smallChunk{}
	m := &p.meta[pg]
	m.freeMask |= uint8(1) << slotIdx
	m.used--
	p.liveChunks--
	if m.state == pageStateFull {
		p.linkPartial(pg)
	}
	if m.used == 0 {
		p.unlinkPartial(pg)
		if p.idlePages < p.idleReserve {
			p.linkIdle(pg)
			p.idlePages++
		} else {
			p.pages[pg] = nil
			p.livePages--
			p.linkNil(pg)
			p.trimTrailingNil()
		}
	}
}

func (p *smallChunkPool) reclaimIdle() {
	for p.idleHead != -1 {
		idx := p.idleHead
		p.unlinkIdle(idx)
		p.idlePages--
		p.pages[idx] = nil
		p.livePages--
		p.linkNil(idx)
	}
	p.trimTrailingNil()
}

func (p *smallChunkPool) trimTrailingNil() {
	for n := len(p.pages); n > 0 && p.pages[n-1] == nil; n = len(p.pages) {
		idx := int32(n - 1)
		p.unlinkNil(idx)
		p.pages = p.pages[:n-1]
		p.meta = p.meta[:n-1]
	}
	if len(p.pages) == 0 {
		p.pages = nil
		p.meta = nil
		return
	}
	if cap(p.pages) >= 64 && len(p.pages)*4 <= cap(p.pages) {
		newPages := make([]*smallPage, len(p.pages))
		copy(newPages, p.pages)
		p.pages = newPages

		newMeta := make([]smallPageMeta, len(p.meta))
		copy(newMeta, p.meta)
		p.meta = newMeta
	}
}

func (p *smallChunkPool) linkPartial(idx int32) {
	m := &p.meta[idx]
	m.prev = -1
	m.next = p.partialHead
	m.state = pageStatePartial
	if p.partialHead != -1 {
		p.meta[p.partialHead].prev = idx
	}
	p.partialHead = idx
}

func (p *smallChunkPool) unlinkPartial(idx int32) {
	m := &p.meta[idx]
	if m.prev != -1 {
		p.meta[m.prev].next = m.next
	} else {
		p.partialHead = m.next
	}
	if m.next != -1 {
		p.meta[m.next].prev = m.prev
	}
	m.prev = -1
	m.next = -1
}

func (p *smallChunkPool) linkIdle(idx int32) {
	m := &p.meta[idx]
	m.prev = -1
	m.next = p.idleHead
	m.state = pageStateIdle
	if p.idleHead != -1 {
		p.meta[p.idleHead].prev = idx
	}
	p.idleHead = idx
}

func (p *smallChunkPool) unlinkIdle(idx int32) {
	m := &p.meta[idx]
	if m.prev != -1 {
		p.meta[m.prev].next = m.next
	} else {
		p.idleHead = m.next
	}
	if m.next != -1 {
		p.meta[m.next].prev = m.prev
	}
	m.prev = -1
	m.next = -1
}

func (p *smallChunkPool) linkNil(idx int32) {
	m := &p.meta[idx]
	m.prev = -1
	m.next = p.nilHead
	m.state = pageStateNil
	if p.nilHead != -1 {
		p.meta[p.nilHead].prev = idx
	}
	p.nilHead = idx
}

func (p *smallChunkPool) unlinkNil(idx int32) {
	m := &p.meta[idx]
	if m.prev != -1 {
		p.meta[m.prev].next = m.next
	} else {
		p.nilHead = m.next
	}
	if m.next != -1 {
		p.meta[m.next].prev = m.prev
	}
	m.prev = -1
	m.next = -1
}

// Sorted contiguous smallChunk helpers (length in [1..16]).

func smallChunkFindByKey(c *smallChunk, length uint16, key queue.ItemKey) int {
	for i := 0; i < int(length); i++ {
		if c[i].ItemKey == key {
			return i
		}
	}
	return -1
}

func smallChunkInsert(c *smallChunk, length uint16, item HotItem) uint16 {
	n := int(length)
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if HotItemLess(c[mid], item) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	copy(c[lo+1:n+1], c[lo:n])
	c[lo] = item
	return length + 1
}

func smallChunkDeleteAt(c *smallChunk, length uint16, idx int) (HotItem, uint16) {
	n := int(length)
	out := c[idx]
	copy(c[idx:n-1], c[idx+1:n])
	c[n-1] = HotItem{}
	return out, length - 1
}

// deepPage is a 4032-byte pointer-free page of 56 sorted HotItems for StateDeep.
// Page links and live item counts live in parallel deepPageMeta entries so
// deepPage aligns cleanly to Go's 4096-byte size class.
type deepPage [deepPageCap]HotItem

type deepPageMeta struct {
	prevPage uint32 // 1-based pageID, 0 = none
	nextPage uint32 // 1-based pageID, 0 = none
	count    uint16 // live items in dp[0:count], strictly sorted by HotItemLess
	_        uint16
}

func deepPageSearch(dp *deepPage, count uint16, atMS int64, key queue.ItemKey) int {
	lo, hi := 0, int(count)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if hotItemCompareKey(dp[mid], atMS, key) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func deepPageInsertSorted(dp *deepPage, m *deepPageMeta, item HotItem) {
	n := int(m.count)
	if n == 0 || HotItemLess(dp[n-1], item) {
		dp[n] = item
		m.count++
		return
	}
	pos := deepPageSearch(dp, m.count, item.AtMS, item.ItemKey)
	copy(dp[pos+1:n+1], dp[pos:n])
	dp[pos] = item
	m.count++
}

func deepPageDeleteAt(dp *deepPage, m *deepPageMeta, pos int) HotItem {
	n := int(m.count)
	out := dp[pos]
	copy(dp[pos:n-1], dp[pos+1:n])
	dp[n-1] = HotItem{}
	m.count--
	return out
}

type deepPagePool struct {
	pages       []*deepPage
	meta        []deepPageMeta
	freeIDs     []uint32
	idlePages   []*deepPage
	livePages   uint32
	idleReserve uint32
}

func newDeepPagePool(idleReserve uint32) deepPagePool {
	return deepPagePool{idleReserve: idleReserve}
}

func (p *deepPagePool) bytes() int64 {
	totalPages := int64(p.livePages) + int64(len(p.idlePages))
	return totalPages*int64(unsafe.Sizeof(deepPage{})) +
		int64(cap(p.pages))*int64(unsafe.Sizeof((*deepPage)(nil))) +
		int64(cap(p.meta))*int64(unsafe.Sizeof(deepPageMeta{})) +
		int64(cap(p.freeIDs))*int64(unsafe.Sizeof(uint32(0))) +
		int64(cap(p.idlePages))*int64(unsafe.Sizeof((*deepPage)(nil)))
}

func (p *deepPagePool) acquirePage() *deepPage {
	if n := len(p.idlePages); n > 0 {
		dp := p.idlePages[n-1]
		p.idlePages[n-1] = nil
		p.idlePages = p.idlePages[:n-1]
		return dp
	}
	return new(deepPage)
}

func (p *deepPagePool) alloc() (uint32, *deepPage, *deepPageMeta) {
	for len(p.freeIDs) > 0 {
		n := len(p.freeIDs) - 1
		id := p.freeIDs[n]
		p.freeIDs = p.freeIDs[:n]
		if int(id) <= len(p.pages) && p.pages[id-1] == nil {
			dp := p.acquirePage()
			p.pages[id-1] = dp
			p.meta[id-1] = deepPageMeta{}
			p.livePages++
			return id, dp, &p.meta[id-1]
		}
	}
	dp := p.acquirePage()
	p.pages = append(p.pages, dp)
	p.meta = append(p.meta, deepPageMeta{})
	p.livePages++
	id := uint32(len(p.pages))
	return id, dp, &p.meta[id-1]
}

func (p *deepPagePool) get(id uint32) (*deepPage, *deepPageMeta) {
	return p.pages[id-1], &p.meta[id-1]
}

func (p *deepPagePool) free(id uint32) {
	if id == 0 || int(id) > len(p.pages) || p.pages[id-1] == nil {
		return
	}
	dp := p.pages[id-1]
	p.pages[id-1] = nil
	p.meta[id-1] = deepPageMeta{}
	p.livePages--

	if uint32(len(p.idlePages)) < p.idleReserve {
		clear(dp[:])
		p.idlePages = append(p.idlePages, dp)
	}

	if p.livePages == 0 {
		if p.idleReserve == 0 {
			p.pages = nil
			p.meta = nil
			p.freeIDs = nil
		} else {
			p.pages = p.pages[:0]
			p.meta = p.meta[:0]
			p.freeIDs = p.freeIDs[:0]
		}
		return
	}
	if int(id) == len(p.pages) {
		for n := len(p.pages); n > 0 && p.pages[n-1] == nil; n = len(p.pages) {
			p.pages = p.pages[:n-1]
			p.meta = p.meta[:n-1]
		}
		if len(p.freeIDs) > len(p.pages) {
			p.pruneFreeIDs()
		}
		p.maybeCompact()
		return
	}
	p.freeIDs = append(p.freeIDs, id)
}

func (p *deepPagePool) reclaimIdle() {
	for i := range p.idlePages {
		p.idlePages[i] = nil
	}
	p.idlePages = nil
	if p.livePages == 0 {
		p.pages = nil
		p.meta = nil
		p.freeIDs = nil
		return
	}
	p.pruneFreeIDs()
	p.maybeCompact()
}

func (p *deepPagePool) pruneFreeIDs() {
	kept := p.freeIDs[:0]
	for _, id := range p.freeIDs {
		if int(id) <= len(p.pages) && p.pages[id-1] == nil {
			kept = append(kept, id)
		}
	}
	if len(kept) == 0 {
		p.freeIDs = nil
		return
	}
	if cap(kept) >= 64 && len(kept)*4 <= cap(kept) {
		newFree := make([]uint32, len(kept))
		copy(newFree, kept)
		p.freeIDs = newFree
		return
	}
	p.freeIDs = kept
}

func (p *deepPagePool) maybeCompact() {
	if cap(p.pages) >= 64 && len(p.pages)*4 <= cap(p.pages) {
		newPages := make([]*deepPage, len(p.pages))
		copy(newPages, p.pages)
		p.pages = newPages

		newMeta := make([]deepPageMeta, len(p.meta))
		copy(newMeta, p.meta)
		p.meta = newMeta

		if len(p.freeIDs) > 0 {
			p.pruneFreeIDs()
		}
	}
}

// deepByIDEntry is a 16-byte pointer-free open-addressed hash slot mapping a
// StateDeep item's key hash to its current (pageID, atMS). Intra-page shifts do
// not require updating deepByID; only page splits and AtMS changes touch it.
type deepByIDEntry struct {
	hashTag uint32
	pageID  uint32 // 1-based deepPage ID; 0 = empty
	atMS    int64
}

type deepByID struct {
	entries []deepByIDEntry
	count   uint32
}

func (idx *deepByID) insert(hash uint32, pageID uint32, atMS int64) {
	if len(idx.entries) == 0 {
		idx.entries = make([]deepByIDEntry, deepByIDMinCap)
	} else if uint64(idx.count+1)*4 >= uint64(len(idx.entries))*3 {
		idx.resize(len(idx.entries) * 2)
	}
	mask := uint32(len(idx.entries) - 1)
	pos := hash & mask
	for idx.entries[pos].pageID != 0 {
		pos = (pos + 1) & mask
	}
	idx.entries[pos] = deepByIDEntry{
		hashTag: hash,
		pageID:  pageID,
		atMS:    atMS,
	}
	idx.count++
}

func (idx *deepByID) find(pool *deepPagePool, hash uint32, key queue.ItemKey) (pageID uint32, pos int, ok bool) {
	n := uint32(len(idx.entries))
	if n == 0 {
		return 0, -1, false
	}
	mask := n - 1
	p := hash & mask
	for {
		e := idx.entries[p]
		if e.pageID == 0 {
			return 0, -1, false
		}
		if e.hashTag == hash {
			dp, m := pool.get(e.pageID)
			i := deepPageSearch(dp, m.count, e.atMS, key)
			if i < int(m.count) && dp[i].ItemKey == key {
				return e.pageID, i, true
			}
		}
		p = (p + 1) & mask
	}
}

func (idx *deepByID) updatePage(hash uint32, oldPageID uint32, atMS int64, newPageID uint32) {
	n := uint32(len(idx.entries))
	if n == 0 {
		return
	}
	mask := n - 1
	p := hash & mask
	for {
		e := idx.entries[p]
		if e.pageID == 0 {
			return
		}
		if e.hashTag == hash && e.pageID == oldPageID && e.atMS == atMS {
			idx.entries[p].pageID = newPageID
			return
		}
		p = (p + 1) & mask
	}
}

func (idx *deepByID) delete(hash uint32, pageID uint32, atMS int64) bool {
	n := uint32(len(idx.entries))
	if n == 0 {
		return false
	}
	mask := n - 1
	p := hash & mask
	for {
		e := idx.entries[p]
		if e.pageID == 0 {
			return false
		}
		if e.hashTag == hash && e.pageID == pageID && e.atMS == atMS {
			idx.deleteAt(p, mask)
			idx.count--
			idx.maybeShrink()
			return true
		}
		p = (p + 1) & mask
	}
}

func (idx *deepByID) deleteAt(i uint32, mask uint32) {
	entries := idx.entries
	j := i
	for {
		j = (j + 1) & mask
		e := entries[j]
		if e.pageID == 0 {
			entries[i] = deepByIDEntry{}
			return
		}
		home := e.hashTag & mask
		if ((i - home) & mask) < ((j - home) & mask) {
			entries[i] = e
			i = j
		}
	}
}

func (idx *deepByID) maybeShrink() {
	curCap := len(idx.entries)
	if curCap <= deepByIDMinCap || idx.count == 0 {
		return
	}
	if uint64(idx.count)*8 <= uint64(curCap) {
		newCap := curCap / 2
		for newCap > deepByIDMinCap && uint64(idx.count)*4 <= uint64(newCap/2) {
			newCap /= 2
		}
		idx.resize(newCap)
	}
}

func (idx *deepByID) resize(newCap int) {
	old := idx.entries
	next := make([]deepByIDEntry, newCap)
	mask := uint32(newCap - 1)
	for _, e := range old {
		if e.pageID == 0 {
			continue
		}
		p := e.hashTag & mask
		for next[p].pageID != 0 {
			p = (p + 1) & mask
		}
		next[p] = e
	}
	idx.entries = next
}

// deepIdxPool manages lazy pointer-free deepByID tables by 1-based indexID and
// caches up to idleReserve small backing slices so Small <-> Deep oscillation
// allocates 0 bytes after warm-up.
type deepIdxPool struct {
	tables      []deepByID
	freeIDs     []uint32
	idleBufs    [][]deepByIDEntry
	liveTables  uint32
	idleReserve uint32
}

func newDeepIdxPool(idleReserve uint32) deepIdxPool {
	return deepIdxPool{idleReserve: idleReserve}
}

func (p *deepIdxPool) alloc() (uint32, *deepByID) {
	var buf []deepByIDEntry
	if n := len(p.idleBufs); n > 0 {
		buf = p.idleBufs[n-1]
		p.idleBufs[n-1] = nil
		p.idleBufs = p.idleBufs[:n-1]
	} else {
		buf = make([]deepByIDEntry, deepByIDMinCap)
	}

	for len(p.freeIDs) > 0 {
		n := len(p.freeIDs) - 1
		id := p.freeIDs[n]
		p.freeIDs = p.freeIDs[:n]
		if int(id) <= len(p.tables) && p.tables[id-1].entries == nil {
			p.tables[id-1] = deepByID{entries: buf}
			p.liveTables++
			return id, &p.tables[id-1]
		}
	}
	p.tables = append(p.tables, deepByID{entries: buf})
	p.liveTables++
	id := uint32(len(p.tables))
	return id, &p.tables[id-1]
}

func (p *deepIdxPool) get(id uint32) *deepByID {
	return &p.tables[id-1]
}

func (p *deepIdxPool) free(id uint32) {
	if id == 0 || int(id) > len(p.tables) || p.tables[id-1].entries == nil {
		return
	}
	buf := p.tables[id-1].entries
	p.tables[id-1] = deepByID{}
	p.liveTables--

	if uint32(len(p.idleBufs)) < p.idleReserve && len(buf) <= deepByIDMaxIdleCap {
		clear(buf)
		p.idleBufs = append(p.idleBufs, buf)
	}

	if p.liveTables == 0 {
		if p.idleReserve == 0 {
			p.tables = nil
			p.freeIDs = nil
		} else {
			p.tables = p.tables[:0]
			p.freeIDs = p.freeIDs[:0]
		}
		return
	}
	if int(id) == len(p.tables) {
		for n := len(p.tables); n > 0 && p.tables[n-1].entries == nil; n = len(p.tables) {
			p.tables = p.tables[:n-1]
		}
		p.maybeCompact()
		return
	}
	p.freeIDs = append(p.freeIDs, id)
}

func (p *deepIdxPool) reclaimIdle() {
	for i := range p.idleBufs {
		p.idleBufs[i] = nil
	}
	p.idleBufs = nil
	if p.liveTables == 0 {
		p.tables = nil
		p.freeIDs = nil
		return
	}
	p.maybeCompact()
}

func (p *deepIdxPool) maybeCompact() {
	if cap(p.tables) >= 64 && len(p.tables)*4 <= cap(p.tables) {
		next := make([]deepByID, len(p.tables))
		copy(next, p.tables)
		p.tables = next
	}
	if len(p.freeIDs) > len(p.tables) {
		kept := p.freeIDs[:0]
		for _, id := range p.freeIDs {
			if int(id) <= len(p.tables) && p.tables[id-1].entries == nil {
				kept = append(kept, id)
			}
		}
		if len(kept) == 0 {
			p.freeIDs = nil
		} else if cap(kept) >= 64 && len(kept)*4 <= cap(kept) {
			newFree := make([]uint32, len(kept))
			copy(newFree, kept)
			p.freeIDs = newFree
		} else {
			p.freeIDs = kept
		}
	}
}

func (p *deepIdxPool) bytes() int64 {
	var entryBytes int64
	const esz = int64(unsafe.Sizeof(deepByIDEntry{}))
	for i := range p.tables {
		entryBytes += int64(cap(p.tables[i].entries)) * esz
	}
	for i := range p.idleBufs {
		entryBytes += int64(cap(p.idleBufs[i])) * esz
	}
	return entryBytes +
		int64(cap(p.tables))*int64(unsafe.Sizeof(deepByID{})) +
		int64(cap(p.freeIDs))*int64(unsafe.Sizeof(uint32(0))) +
		int64(cap(p.idleBufs))*int64(unsafe.Sizeof([]deepByIDEntry(nil)))
}

// deepInsertItem inserts item (already verified non-duplicate) into a StateDeep
// doubly-linked page chain in strict (AtMS, ItemKey) ascending order, updating
// byID on insertion and on any page split.
func (p *deepPagePool) insertItem(headPageID, tailPageID uint32, byID *deepByID, item HotItem) (newHeadID, newTailID uint32, minAtMS int64) {
	newHeadID = headPageID
	newTailID = tailPageID
	itemHash := hashItemKey32(item.ItemKey)

	if headPageID == 0 {
		id, dp, m := p.alloc()
		dp[0] = item
		m.count = 1
		byID.insert(itemHash, id, item.AtMS)
		return id, id, item.AtMS
	}

	tp, tm := p.get(tailPageID)
	// Fast path: monotonic append at tail.
	if HotItemLess(tp[tm.count-1], item) {
		if tm.count < deepPageCap {
			tp[tm.count] = item
			tm.count++
			byID.insert(itemHash, tailPageID, item.AtMS)
		} else {
			newID, np, nm := p.alloc()
			nm.prevPage = tailPageID
			p.meta[tailPageID-1].nextPage = newID
			np[0] = item
			nm.count = 1
			newTailID = newID
			byID.insert(itemHash, newID, item.AtMS)
		}
		hp, _ := p.get(newHeadID)
		return newHeadID, newTailID, hp[0].AtMS
	}

	// Out-of-order insert: walk backward from tailPage to locate target page.
	curID := tailPageID
	cur, cm := tp, tm
	for cm.prevPage != 0 {
		if !HotItemLess(item, cur[0]) {
			break
		}
		prevID := cm.prevPage
		prev, pm := p.get(prevID)
		if !HotItemLess(item, prev[pm.count-1]) {
			if pm.count < deepPageCap {
				prev[pm.count] = item
				pm.count++
				byID.insert(itemHash, prevID, item.AtMS)
				hp, _ := p.get(newHeadID)
				return newHeadID, newTailID, hp[0].AtMS
			}
			break
		}
		curID = prevID
		cur, cm = prev, pm
	}

	// Split cur into two half-full pages if full before inserting.
	if cm.count == deepPageCap {
		rightID, right, rm := p.alloc()
		// Re-fetch cur/cm in case p.alloc() grew p.meta slice.
		cur, cm = p.get(curID)
		const half = deepPageCap / 2
		copy(right[:deepPageCap-half], cur[half:deepPageCap])
		clear(cur[half:deepPageCap])
		rm.count = deepPageCap - half
		cm.count = half

		rm.prevPage = curID
		rm.nextPage = cm.nextPage
		if cm.nextPage != 0 {
			p.meta[cm.nextPage-1].prevPage = rightID
		} else {
			newTailID = rightID
		}
		cm.nextPage = rightID

		for k := uint16(0); k < rm.count; k++ {
			moved := right[k]
			byID.updatePage(hashItemKey32(moved.ItemKey), curID, moved.AtMS, rightID)
		}

		if !HotItemLess(item, right[0]) {
			curID = rightID
			cur, cm = right, rm
		}
	}

	deepPageInsertSorted(cur, cm, item)
	byID.insert(itemHash, curID, item.AtMS)
	hp, _ := p.get(newHeadID)
	return newHeadID, newTailID, hp[0].AtMS
}

// Inline [3]uint64 union encoding helpers for all 5 depth-adaptive states.

func encodeSingleton(atMS int64, pageIdx, slotIdx uint32, keyPrefix uint64) [3]uint64 {
	return [3]uint64{
		uint64(atMS),
		uint64(pageIdx)<<32 | uint64(slotIdx),
		keyPrefix,
	}
}

func decodeSingleton(in [3]uint64) (atMS int64, pageIdx, slotIdx uint32, keyPrefix uint64) {
	atMS = int64(in[0])
	pageIdx = uint32(in[1] >> 32)
	slotIdx = uint32(in[1])
	keyPrefix = in[2]
	return
}

func encodeSmall(minAtMS int64, pageIdx, slotIdx uint32, length uint16) [3]uint64 {
	return [3]uint64{
		uint64(minAtMS),
		uint64(pageIdx)<<32 | uint64(slotIdx),
		uint64(length),
	}
}

func decodeSmall(in [3]uint64) (minAtMS int64, pageIdx, slotIdx uint32, length uint16) {
	minAtMS = int64(in[0])
	pageIdx = uint32(in[1] >> 32)
	slotIdx = uint32(in[1])
	length = uint16(in[2])
	return
}

func encodeDeep(minAtMS int64, headPage, tailPage, totalLen, idxID uint32) [3]uint64 {
	return [3]uint64{
		uint64(minAtMS),
		uint64(headPage)<<32 | uint64(tailPage),
		uint64(totalLen)<<32 | uint64(idxID),
	}
}

func decodeDeep(in [3]uint64) (minAtMS int64, headPage, tailPage, totalLen, idxID uint32) {
	minAtMS = int64(in[0])
	headPage = uint32(in[1] >> 32)
	tailPage = uint32(in[1])
	totalLen = uint32(in[2] >> 32)
	idxID = uint32(in[2])
	return
}

func encodeColdOnly(coldMinAtMS int64, coldHeadSeq uint64, coldFloorMS int64) [3]uint64 {
	return [3]uint64{uint64(coldMinAtMS), coldHeadSeq, uint64(coldFloorMS)}
}
