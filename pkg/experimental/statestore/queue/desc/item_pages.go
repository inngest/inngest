package desc

import (
	"math/bits"
	"unsafe"
)

const (
	// smallChunkCap is the maximum hot item count stored in StateSmall.
	// Queues with 2..16 items use one fixed 384-byte chunk; >16 promotes to StateDeep.
	smallChunkCap      = 16
	smallChunksPerPage = 256
	smallMaskWords     = smallChunksPerPage / 64

	// deepPageCap is chosen so sizeof(deepPage) = 84*24 + 16 = 2032 bytes,
	// fitting into Go's 2048-byte size class with <0.8% overhead and zero pointers.
	deepPageCap = 84
)

type smallChunk [smallChunkCap]ItemRef

// smallPage is a fixed-size, pointer-free page of 256 smallChunks.
// Size = 256 * 16 * 24 = 98,304 bytes = exact 12 * 8 KiB spans (zero waste).
type smallPage [smallChunksPerPage]smallChunk

type smallPageMeta struct {
	freeMask [smallMaskWords]uint64
	prev     int32
	next     int32
	used     uint16
	state    pageListState
}

type smallChunkPool struct {
	pages       []*smallPage
	meta        []smallPageMeta
	partialHead int32
	nilHead     int32
	liveChunks  uint32
	livePages   uint32
}

func newSmallChunkPool() smallChunkPool {
	return smallChunkPool{
		partialHead: -1,
		nilHead:     -1,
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
	} else if p.nilHead != -1 {
		pg = p.nilHead
		p.unlinkNil(pg)
		p.pages[pg] = new(smallPage)
		p.livePages++
		m := &p.meta[pg]
		for i := range m.freeMask {
			m.freeMask[i] = ^uint64(0)
		}
		m.used = 0
		p.linkPartial(pg)
	} else {
		pg = int32(len(p.pages))
		p.pages = append(p.pages, new(smallPage))
		p.livePages++
		var m smallPageMeta
		for i := range m.freeMask {
			m.freeMask[i] = ^uint64(0)
		}
		m.prev = -1
		m.next = -1
		p.meta = append(p.meta, m)
		p.linkPartial(pg)
	}

	m := &p.meta[pg]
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
	p.liveChunks++
	if m.used == smallChunksPerPage {
		p.unlinkPartial(pg)
		m.state = pageStateFull
	}
	return uint32(pg), off, &p.pages[pg][off]
}

func (p *smallChunkPool) get(pageIdx, slotIdx uint32) *smallChunk {
	return &p.pages[pageIdx][slotIdx]
}

func (p *smallChunkPool) free(pageIdx, slotIdx uint32) {
	pg := int32(pageIdx)
	p.pages[pg][slotIdx] = smallChunk{}
	m := &p.meta[pg]
	m.freeMask[slotIdx/64] |= uint64(1) << (slotIdx % 64)
	m.used--
	p.liveChunks--
	if m.state == pageStateFull {
		p.linkPartial(pg)
	}
	if m.used == 0 {
		p.unlinkPartial(pg)
		p.pages[pg] = nil
		p.livePages--
		p.linkNil(pg)
		p.trimTrailingNil()
	}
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

// deepPage is a pointer-free doubly-linked ring page for StateDeep queues.
type deepPage struct {
	items    [deepPageCap]ItemRef
	prevPage uint32 // 1-based pageID, 0 = none
	nextPage uint32 // 1-based pageID, 0 = none
	head     uint16 // ring start offset in [0..deepPageCap-1]
	count    uint16 // live item count in [0..deepPageCap]
	_        uint32
}

func (dp *deepPage) at(logical int) ItemRef {
	return dp.items[(int(dp.head)+logical)%deepPageCap]
}

func (dp *deepPage) first() ItemRef {
	return dp.items[dp.head]
}

func (dp *deepPage) last() ItemRef {
	return dp.items[(int(dp.head)+int(dp.count)-1)%deepPageCap]
}

func (dp *deepPage) tailOff() uint16 {
	return uint16((int(dp.head) + int(dp.count)) % deepPageCap)
}

func (dp *deepPage) appendItem(item ItemRef) {
	idx := (int(dp.head) + int(dp.count)) % deepPageCap
	dp.items[idx] = item
	dp.count++
}

// insertSorted inserts item into dp (which must have count < deepPageCap) in
// non-decreasing AtMS order with FIFO tie-breaking for equal AtMS.
func (dp *deepPage) insertSorted(item ItemRef) {
	n := int(dp.count)
	if n == 0 || item.AtMS >= dp.last().AtMS {
		dp.appendItem(item)
		return
	}
	// Find first logical index with AtMS > item.AtMS to preserve FIFO ties.
	pos := 0
	for pos < n && dp.at(pos).AtMS <= item.AtMS {
		pos++
	}
	if pos == 0 {
		dp.head = uint16((int(dp.head) + deepPageCap - 1) % deepPageCap)
		dp.items[dp.head] = item
		dp.count++
		return
	}
	for k := n; k > pos; k-- {
		dst := (int(dp.head) + k) % deepPageCap
		src := (int(dp.head) + k - 1) % deepPageCap
		dp.items[dst] = dp.items[src]
	}
	dp.items[(int(dp.head)+pos)%deepPageCap] = item
	dp.count++
}

type deepPagePool struct {
	pages     []*deepPage
	freeIDs   []uint32 // 1-based pageIDs of middle nil slots
	livePages uint32
}

func (p *deepPagePool) bytes() int64 {
	return int64(p.livePages)*int64(unsafe.Sizeof(deepPage{})) +
		int64(cap(p.pages))*int64(unsafe.Sizeof((*deepPage)(nil))) +
		int64(cap(p.freeIDs))*int64(unsafe.Sizeof(uint32(0)))
}

func (p *deepPagePool) alloc() (uint32, *deepPage) {
	for len(p.freeIDs) > 0 {
		n := len(p.freeIDs) - 1
		id := p.freeIDs[n]
		p.freeIDs = p.freeIDs[:n]
		if int(id) <= len(p.pages) && p.pages[id-1] == nil {
			dp := new(deepPage)
			p.pages[id-1] = dp
			p.livePages++
			return id, dp
		}
	}
	dp := new(deepPage)
	p.pages = append(p.pages, dp)
	p.livePages++
	return uint32(len(p.pages)), dp
}

func (p *deepPagePool) get(id uint32) *deepPage {
	return p.pages[id-1]
}

func (p *deepPagePool) free(id uint32) {
	if id == 0 || int(id) > len(p.pages) || p.pages[id-1] == nil {
		return
	}
	p.pages[id-1] = nil
	p.livePages--
	if p.livePages == 0 {
		p.pages = nil
		p.freeIDs = nil
		return
	}
	if int(id) == len(p.pages) {
		for n := len(p.pages); n > 0 && p.pages[n-1] == nil; n = len(p.pages) {
			p.pages = p.pages[:n-1]
		}
		if len(p.freeIDs) > len(p.pages) {
			p.pruneFreeIDs()
		}
		p.maybeCompact()
		return
	}
	p.freeIDs = append(p.freeIDs, id)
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
		if len(p.freeIDs) > 0 {
			p.pruneFreeIDs()
		}
	}
}

// Inline union encoding helpers for all 5 depth-adaptive states.

func encodeSingleton(item ItemRef) [3]uint64 {
	return [3]uint64{uint64(item.AtMS), item.ItemIDHash, item.PayloadRef}
}

func decodeSingleton(in [3]uint64) ItemRef {
	return ItemRef{
		AtMS:       int64(in[0]),
		ItemIDHash: in[1],
		PayloadRef: in[2],
	}
}

func encodeSmall(minAtMS int64, pageIdx, slotIdx uint32, head, length uint16) [3]uint64 {
	return [3]uint64{
		uint64(minAtMS),
		uint64(pageIdx)<<32 | uint64(slotIdx),
		uint64(head)<<16 | uint64(length),
	}
}

func decodeSmall(in [3]uint64) (minAtMS int64, pageIdx, slotIdx uint32, head, length uint16) {
	minAtMS = int64(in[0])
	pageIdx = uint32(in[1] >> 32)
	slotIdx = uint32(in[1])
	head = uint16(in[2] >> 16)
	length = uint16(in[2])
	return
}

func encodeDeep(minAtMS int64, headPage, tailPage, totalLen uint32, headOff, tailOff uint16) [3]uint64 {
	return [3]uint64{
		uint64(minAtMS),
		uint64(headPage)<<32 | uint64(tailPage),
		uint64(totalLen)<<32 | uint64(headOff)<<16 | uint64(tailOff),
	}
}

func decodeDeep(in [3]uint64) (minAtMS int64, headPage, tailPage, totalLen uint32, headOff, tailOff uint16) {
	minAtMS = int64(in[0])
	headPage = uint32(in[1] >> 32)
	tailPage = uint32(in[1])
	totalLen = uint32(in[2] >> 32)
	headOff = uint16(in[2] >> 16)
	tailOff = uint16(in[2])
	return
}

func encodeColdOnly(coldMinAtMS int64, coldHeadSeq uint64) [3]uint64 {
	return [3]uint64{uint64(coldMinAtMS), coldHeadSeq, 0}
}

// smallChunkInsert inserts item into chunk (length < smallChunkCap) in
// non-decreasing AtMS order with FIFO tie-breaking.
func smallChunkInsert(c *smallChunk, head, length uint16, item ItemRef) (newHead, newLen uint16, minAtMS int64) {
	const mask = smallChunkCap - 1
	lastIdx := (head + length - 1) & mask
	if item.AtMS >= c[lastIdx].AtMS {
		c[(head+length)&mask] = item
		return head, length + 1, c[head].AtMS
	}
	pos := uint16(0)
	for pos < length && c[(head+pos)&mask].AtMS <= item.AtMS {
		pos++
	}
	if pos == 0 {
		newHead = (head + smallChunkCap - 1) & mask
		c[newHead] = item
		return newHead, length + 1, item.AtMS
	}
	for k := length; k > pos; k-- {
		c[(head+k)&mask] = c[(head+k-1)&mask]
	}
	c[(head+pos)&mask] = item
	return head, length + 1, c[head].AtMS
}

// deepInsertItem inserts item into a StateDeep linked page chain in
// non-decreasing AtMS order with FIFO tie-breaking.
func (p *deepPagePool) insertItem(headPageID, tailPageID uint32, item ItemRef) (newHeadID, newTailID uint32, minAtMS int64, headOff, tailOff uint16) {
	newHeadID = headPageID
	newTailID = tailPageID

	tp := p.get(tailPageID)
	// Fast path: monotonic AtMS / FIFO append at tail.
	if item.AtMS >= tp.last().AtMS {
		if tp.count < deepPageCap {
			tp.appendItem(item)
		} else {
			newID, np := p.alloc()
			np.prevPage = tailPageID
			tp.nextPage = newID
			np.appendItem(item)
			newTailID = newID
			tp = np
		}
		hp := p.get(newHeadID)
		return newHeadID, newTailID, hp.first().AtMS, hp.head, tp.tailOff()
	}

	// Out-of-order AtMS: walk backward from tailPage to locate the rightmost
	// page where item belongs while preserving FIFO tie-breaking.
	curID := tailPageID
	cur := tp
	for cur.prevPage != 0 {
		if item.AtMS >= cur.first().AtMS {
			break
		}
		prevID := cur.prevPage
		prev := p.get(prevID)
		if item.AtMS >= prev.last().AtMS {
			if prev.count < deepPageCap {
				prev.appendItem(item)
				hp := p.get(newHeadID)
				tp = p.get(newTailID)
				return newHeadID, newTailID, hp.first().AtMS, hp.head, tp.tailOff()
			}
			break
		}
		curID = prevID
		cur = prev
	}

	// Split cur if full before inserting.
	if cur.count == deepPageCap {
		rightID, right := p.alloc()
		const half = deepPageCap / 2
		for k := 0; k < deepPageCap-half; k++ {
			right.items[k] = cur.at(half + k)
			cur.items[(int(cur.head)+half+k)%deepPageCap] = ItemRef{}
		}
		right.head = 0
		right.count = deepPageCap - half
		cur.count = half

		right.prevPage = curID
		right.nextPage = cur.nextPage
		if cur.nextPage != 0 {
			p.get(cur.nextPage).prevPage = rightID
		} else {
			newTailID = rightID
		}
		cur.nextPage = rightID

		if item.AtMS >= right.first().AtMS {
			cur = right
		}
	}

	cur.insertSorted(item)
	hp := p.get(newHeadID)
	tp = p.get(newTailID)
	return newHeadID, newTailID, hp.first().AtMS, hp.head, tp.tailOff()
}
