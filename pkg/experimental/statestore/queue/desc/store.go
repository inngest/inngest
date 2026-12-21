package desc

import (
	"math"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// descPageSize is 64 descriptors per page (64 * 128B = 8 KiB, exact 1 Go span).
	descPageSize        = 64
	descSparseThreshold = descPageSize / 4

	// gen32Modulus is the count of non-zero uint32 generation values [1..2^32-1].
	gen32Modulus uint64 = 0xFFFFFFFF
)

// descPage is a fixed-size, pointer-free page of 64 Descriptors (8 KiB).
type descPage [descPageSize]Descriptor

type descPageMeta struct {
	freeRing  [descPageSize]uint8
	baseGen   uint64
	prev      int32
	next      int32
	ringHead  uint8
	ringCount uint8
	used      uint8
	state     pageListState
}

// StoreStats reports explicit memory accounting and live object counts for Store.
type StoreStats struct {
	Queues             uint32
	DescPages          uint32
	DescPageBytes      int64
	SingletonItems     uint32
	SingletonPages     uint32
	SingletonPageBytes int64
	SmallChunks        uint32
	SmallPages         uint32
	SmallPageBytes     int64
	DeepPages          uint32
	DeepPageBytes      int64
	DeepIndexBytes     int64
	PtrIndexBytes      int64
	IDIndexBytes       int64
	Scopes             uint32
	ScopePages         uint32
	ScopePageBytes     int64
	ScopeIndexBytes    int64
	SideTableEntries   uint32
	SideTableBytes     int64
	IdlePages          uint32
}

// TotalAccountedBytes returns the sum of all explicitly accounted memory pools.
func (s StoreStats) TotalAccountedBytes() int64 {
	return s.DescPageBytes +
		s.SingletonPageBytes +
		s.SmallPageBytes +
		s.DeepPageBytes +
		s.DeepIndexBytes +
		s.PtrIndexBytes +
		s.IDIndexBytes +
		s.ScopePageBytes +
		s.ScopeIndexBytes +
		s.SideTableBytes
}

// Store owns 64-slot Descriptor pages, interned ScopePaths, pointer-free lookup
// indices, depth-adaptive item pages, an intrusive slot-index LRU, and lazy
// pointer-free side tables for a single partition stripe.
//
// Store is not safe for concurrent use without external synchronization; one
// Store per stripe is synchronized by its stripe lock.
type Store struct {
	pages       []*descPage
	meta        []descPageMeta
	partialHead int32
	idleHead    int32
	nilHead     int32
	liveCount   uint32
	livePages   uint32
	idlePages   uint32
	idleReserve uint32

	// Monotonic uint64 generation watermarks prevent ABA handle collisions even
	// after an empty descriptor page is released and later reallocated.
	maxGenIssued  uint64
	minNewPageGen uint64

	scopes   scopeTable
	ptrIndex slotIndex
	idIndex  slotIndex

	singleton singletonPool
	small     smallChunkPool
	deep      deepPagePool
	deepIdx   deepIdxPool
	sides     sideTables

	// Intrusive pointer-free LRU storing 1-based slot+1 indices (0 = empty).
	lruHead uint32
	lruTail uint32
	lruLen  uint32
}

// NewStore creates an empty descriptor Store with DefaultIdlePageReserve idle
// pages retained per pool and zero initial heap allocations.
func NewStore() *Store {
	return &Store{
		partialHead:   -1,
		idleHead:      -1,
		nilHead:       -1,
		idleReserve:   DefaultIdlePageReserve,
		minNewPageGen: 1,
		scopes:        newScopeTable(DefaultIdlePageReserve),
		singleton:     newSingletonPool(DefaultIdlePageReserve),
		small:         newSmallChunkPool(DefaultIdlePageReserve),
		deep:          newDeepPagePool(DefaultIdlePageReserve),
		deepIdx:       newDeepIdxPool(DefaultIdlePageReserve),
	}
}

// Len returns the number of live queues in the Store.
func (s *Store) Len() uint32 {
	return s.liveCount
}

// Stats returns explicit byte accounting across all Store pools and indices.
func (s *Store) Stats() StoreStats {
	descBytes := int64(s.livePages)*int64(unsafe.Sizeof(descPage{})) +
		int64(cap(s.pages))*int64(unsafe.Sizeof((*descPage)(nil))) +
		int64(cap(s.meta))*int64(unsafe.Sizeof(descPageMeta{}))
	idlePages := s.idlePages + s.scopes.idlePages + s.singleton.idlePages + s.small.idlePages + uint32(len(s.deep.idlePages))
	return StoreStats{
		Queues:             s.liveCount,
		DescPages:          s.livePages,
		DescPageBytes:      descBytes,
		SingletonItems:     s.singleton.liveSlots,
		SingletonPages:     s.singleton.livePages,
		SingletonPageBytes: s.singleton.bytes(),
		SmallChunks:        s.small.liveChunks,
		SmallPages:         s.small.livePages,
		SmallPageBytes:     s.small.bytes(),
		DeepPages:          s.deep.livePages,
		DeepPageBytes:      s.deep.bytes(),
		DeepIndexBytes:     s.deepIdx.bytes(),
		PtrIndexBytes:      s.ptrIndex.bytes(),
		IDIndexBytes:       s.idIndex.bytes(),
		Scopes:             s.scopes.len(),
		ScopePages:         s.scopes.livePages,
		ScopePageBytes:     s.scopes.pageBytes(),
		ScopeIndexBytes:    s.scopes.indexBytes(),
		SideTableEntries:   s.sides.entries(),
		SideTableBytes:     s.sides.approxBytes(),
		IdlePages:          idlePages,
	}
}

// ReclaimIdlePages drops all idle reserved pages across every pool and releases
// empty hash index arrays back to nil. Call during explicit memory reclamation
// or after full drain to return retained memory to Go's runtime.
func (s *Store) ReclaimIdlePages() {
	for s.idleHead != -1 {
		idx := s.idleHead
		s.unlinkDescIdle(idx)
		s.idlePages--
		s.pages[idx] = nil
		s.livePages--
		s.minNewPageGen = s.maxGenIssued + 1
		s.linkDescNil(idx)
	}
	s.trimTrailingDescNil()
	s.ptrIndex.reclaim()
	s.idIndex.reclaim()
	s.scopes.reclaimIdle()
	s.singleton.reclaimIdle()
	s.small.reclaimIdle()
	s.deep.reclaimIdle()
	s.deepIdx.reclaimIdle()
}

// CompactPages incrementally relocates up to maxMoves live entries from sparse
// pages (<= 25% full) onto lower-index partial pages across descriptor,
// singleton, small-chunk, and scope pools, updating ptrIndex, idIndex,
// intrusive LRU links, side-table slot keys, and descriptor generations.
//
// Because compaction changes a descriptor's physical slot and invalidates its
// previous QueueHandle, callers must retain durable QueueID values across
// compaction boundaries and re-resolve handles via LookupByID or
// LookupByPointer.
func (s *Store) CompactPages(maxMoves int) int {
	if maxMoves <= 0 {
		return 0
	}
	moved := 0
	moved += s.compactDescPages(maxMoves - moved)
	if moved < maxMoves {
		moved += s.compactSingletonPages(maxMoves - moved)
	}
	if moved < maxMoves {
		moved += s.compactSmallPages(maxMoves - moved)
	}
	if moved < maxMoves {
		moved += s.compactScopePages(maxMoves - moved)
	}
	return moved
}

func (s *Store) activateDescPage(pg int32) {
	m := &s.meta[pg]
	switch m.state {
	case pageStateIdle:
		s.unlinkDescIdle(pg)
		s.idlePages--
		s.linkDescPartial(pg)
	case pageStateNil:
		s.unlinkDescNil(pg)
		s.pages[pg] = new(descPage)
		s.livePages++
		initDescPageMeta(m, s.minNewPageGen)
		s.linkDescPartial(pg)
	}
}

func (s *Store) findDescCompactionTarget(start, limit int) (int, bool) {
	for i := start; i < limit; i++ {
		if s.meta[i].state == pageStatePartial && s.meta[i].used > 0 && s.meta[i].used < descPageSize {
			return i, true
		}
	}
	for i := 0; i < limit; i++ {
		if s.meta[i].state == pageStateIdle || s.meta[i].state == pageStateNil {
			s.activateDescPage(int32(i))
			return i, true
		}
	}
	return -1, false
}

func (s *Store) compactDescPages(maxMoves int) int {
	if maxMoves <= 0 || len(s.pages) < 2 {
		return 0
	}
	moved := 0
	lo := 0
	hi := len(s.pages) - 1
	for moved < maxMoves && hi > 0 {
		for hi > 0 && !(s.meta[hi].state == pageStatePartial && s.meta[hi].used > 0 && s.meta[hi].used <= descSparseThreshold) {
			hi--
		}
		if hi == 0 {
			break
		}
		target, ok := s.findDescCompactionTarget(lo, hi)
		if !ok {
			break
		}
		lo = target
		srcPg := s.pages[hi]
		for off := uint32(0); off < descPageSize && moved < maxMoves; off++ {
			src := &srcPg[off]
			if src.queueID == 0 {
				continue
			}
			if lo >= hi || !(s.meta[lo].state == pageStatePartial && s.meta[lo].used < descPageSize) {
				target, ok = s.findDescCompactionTarget(lo, hi)
				if !ok {
					return moved
				}
				lo = target
			}
			oldSlot := uint32(hi)*descPageSize + off
			newSlot, dst := s.allocDescSlotOnPage(int32(lo))
			dstGen := dst.gen
			srcGen := src.gen

			*dst = *src
			dst.gen = dstGen

			ptrHash := hashPtrParts(dst.scopeHandle, dst.bucketVer, dst.bucketID, dst.keyHash)
			idHash := hashQueueID(dst.queueID)
			okPtr := s.ptrIndex.updateSlot(ptrHash, oldSlot, newSlot)
			okID := s.idIndex.updateSlot(idHash, oldSlot, newSlot)
			assertInvariant(okPtr, "CompactPages: ptrIndex missing old slot")
			assertInvariant(okID, "CompactPages: idIndex missing old slot")

			if dst.flags&flagLRULinked != 0 {
				newID := newSlot + 1
				if dst.lruPrev != 0 {
					s.descPtr(dst.lruPrev - 1).lruNext = newID
				} else {
					s.lruHead = newID
				}
				if dst.lruNext != 0 {
					s.descPtr(dst.lruNext - 1).lruPrev = newID
				} else {
					s.lruTail = newID
				}
			}
			if dst.flags&flagHasSideData != 0 {
				s.sides.moveSlot(oldSlot, newSlot)
			}

			nextG32 := nextGen32(srcGen)
			s.noteGen64(pageSlotGen64(s.meta[hi].baseGen, nextG32))
			*src = Descriptor{gen: nextG32}
			s.freeDescSlot(oldSlot)
			moved++

			if hi >= len(s.pages) || s.pages[hi] == nil || s.meta[hi].used == 0 {
				break
			}
		}
		if hi >= len(s.pages) {
			hi = len(s.pages) - 1
		} else if s.meta[hi].used == 0 || s.meta[hi].state != pageStatePartial {
			hi--
		}
	}
	return moved
}

func (s *Store) findSingletonCompactionTarget(start, limit int) (int, bool) {
	for i := start; i < limit; i++ {
		if s.singleton.meta[i].state == pageStatePartial && s.singleton.meta[i].used > 0 && s.singleton.meta[i].used < singletonPageSize {
			return i, true
		}
	}
	for i := 0; i < limit; i++ {
		if s.singleton.meta[i].state == pageStateIdle || s.singleton.meta[i].state == pageStateNil {
			s.singleton.activatePage(int32(i))
			return i, true
		}
	}
	return -1, false
}

func (s *Store) compactSingletonPages(maxMoves int) int {
	if maxMoves <= 0 || len(s.singleton.pages) < 2 {
		return 0
	}
	hi := len(s.singleton.pages) - 1
	for hi > 0 && !(s.singleton.meta[hi].state == pageStatePartial && s.singleton.meta[hi].used > 0 && s.singleton.meta[hi].used <= singletonSparseThreshold) {
		hi--
	}
	if hi == 0 {
		return 0
	}
	hasTarget := false
	for i := 0; i < hi; i++ {
		st := s.singleton.meta[i].state
		if (st == pageStatePartial && s.singleton.meta[i].used > 0 && s.singleton.meta[i].used < singletonPageSize) ||
			st == pageStateIdle || st == pageStateNil {
			hasTarget = true
			break
		}
	}
	if !hasTarget {
		return 0
	}

	lo := 0
	moved := 0
	for pIdx := range s.pages {
		pg := s.pages[pIdx]
		if pg == nil || s.meta[pIdx].used == 0 {
			continue
		}
		for off := 0; off < descPageSize && moved < maxMoves; off++ {
			d := &pg[off]
			if d.queueID == 0 || d.state != StateSingleton {
				continue
			}
			atMS, srcPg, srcOff, keyPrefix := decodeSingleton(d.inline)
			if int(srcPg) == 0 || int(srcPg) >= len(s.singleton.pages) || s.singleton.meta[srcPg].used > singletonSparseThreshold {
				continue
			}
			target := lo
			if target >= int(srcPg) || !(s.singleton.meta[target].state == pageStatePartial && s.singleton.meta[target].used < singletonPageSize) {
				var ok bool
				target, ok = s.findSingletonCompactionTarget(lo, int(srcPg))
				if !ok {
					continue
				}
				lo = target
			}
			dstPg, dstOff, dstItem := s.singleton.allocOnPage(int32(target))
			*dstItem = *s.singleton.get(srcPg, srcOff)
			d.inline = encodeSingleton(atMS, dstPg, dstOff, keyPrefix)
			s.singleton.free(srcPg, srcOff)
			moved++
		}
		if moved >= maxMoves {
			break
		}
	}
	return moved
}

func (s *Store) findSmallCompactionTarget(start, limit int) (int, bool) {
	for i := start; i < limit; i++ {
		if s.small.meta[i].state == pageStatePartial && s.small.meta[i].used > 0 && s.small.meta[i].used < smallChunksPerPage {
			return i, true
		}
	}
	for i := 0; i < limit; i++ {
		if s.small.meta[i].state == pageStateIdle || s.small.meta[i].state == pageStateNil {
			s.small.activatePage(int32(i))
			return i, true
		}
	}
	return -1, false
}

func (s *Store) compactSmallPages(maxMoves int) int {
	if maxMoves <= 0 || len(s.small.pages) < 2 {
		return 0
	}
	hi := len(s.small.pages) - 1
	for hi > 0 && !(s.small.meta[hi].state == pageStatePartial && s.small.meta[hi].used > 0 && s.small.meta[hi].used <= smallSparseThreshold) {
		hi--
	}
	if hi == 0 {
		return 0
	}
	hasTarget := false
	for i := 0; i < hi; i++ {
		st := s.small.meta[i].state
		if (st == pageStatePartial && s.small.meta[i].used > 0 && s.small.meta[i].used < smallChunksPerPage) ||
			st == pageStateIdle || st == pageStateNil {
			hasTarget = true
			break
		}
	}
	if !hasTarget {
		return 0
	}

	lo := 0
	moved := 0
	for pIdx := range s.pages {
		pg := s.pages[pIdx]
		if pg == nil || s.meta[pIdx].used == 0 {
			continue
		}
		for off := 0; off < descPageSize && moved < maxMoves; off++ {
			d := &pg[off]
			if d.queueID == 0 || d.state != StateSmall {
				continue
			}
			minAtMS, srcPg, srcOff, length := decodeSmall(d.inline)
			if int(srcPg) == 0 || int(srcPg) >= len(s.small.pages) || s.small.meta[srcPg].used > smallSparseThreshold {
				continue
			}
			target := lo
			if target >= int(srcPg) || !(s.small.meta[target].state == pageStatePartial && s.small.meta[target].used < smallChunksPerPage) {
				var ok bool
				target, ok = s.findSmallCompactionTarget(lo, int(srcPg))
				if !ok {
					continue
				}
				lo = target
			}
			dstPg, dstOff, dstChunk := s.small.allocOnPage(int32(target))
			*dstChunk = *s.small.get(srcPg, srcOff)
			d.inline = encodeSmall(minAtMS, dstPg, dstOff, length)
			s.small.free(srcPg, srcOff)
			moved++
		}
		if moved >= maxMoves {
			break
		}
	}
	return moved
}

func (s *Store) compactScopePages(maxMoves int) int {
	if maxMoves <= 0 || !s.scopes.hasSparseCompactionWork() {
		return 0
	}
	remap := make(map[uint32]uint32)
	moved := s.scopes.compactSparse(maxMoves, remap)
	if moved == 0 {
		return 0
	}
	for pIdx := range s.pages {
		pg := s.pages[pIdx]
		if pg == nil || s.meta[pIdx].used == 0 {
			continue
		}
		baseSlot := uint32(pIdx) * descPageSize
		for off := uint32(0); off < descPageSize; off++ {
			d := &pg[off]
			if d.queueID == 0 {
				continue
			}
			newHandle, ok := remap[d.scopeHandle]
			if !ok {
				continue
			}
			// Follow strictly-decreasing remap chains if a page was moved
			// twice within the same compaction pass.
			for next, chained := remap[newHandle]; chained; next, chained = remap[newHandle] {
				newHandle = next
			}
			slot := baseSlot + off
			oldPtrHash := hashPtrParts(d.scopeHandle, d.bucketVer, d.bucketID, d.keyHash)
			okDel := s.ptrIndex.delete(oldPtrHash, slot, true)
			assertInvariant(okDel, "compactScopePages: ptrIndex missing descriptor")
			d.scopeHandle = newHandle
			newPtrHash := hashPtrParts(newHandle, d.bucketVer, d.bucketID, d.keyHash)
			s.ptrIndex.insert(newPtrHash, slot)
		}
	}
	return moved
}

// Create allocates a new empty Descriptor for ptr with the caller-supplied
// durable queueID. ColdWheelMinAtMS is initialized to EmptyWatermarkMS.
// Fails if queueID == 0 or if ptr or queueID already exists.
func (s *Store) Create(ptr queue.PointerKey, queueID uint64) (QueueHandle, *Descriptor, error) {
	if queueID == 0 {
		return InvalidHandle, nil, ErrInvalidQueueID
	}

	idHash := hashQueueID(queueID)
	if _, exists := s.idIndex.lookup(idHash, func(slot uint32) bool {
		d := s.descPtr(slot)
		return d != nil && d.queueID == queueID
	}); exists {
		return InvalidHandle, nil, ErrDuplicateQueueID
	}

	if existingScope, ok := s.scopes.lookup(ptr.Scope); ok {
		ptrHash := hashPtrParts(existingScope, ptr.BucketVer, ptr.BucketID, ptr.KeyHash)
		if _, exists := s.ptrIndex.lookup(ptrHash, func(slot uint32) bool {
			d := s.descPtr(slot)
			return d != nil &&
				d.queueID != 0 &&
				d.scopeHandle == existingScope &&
				d.bucketVer == ptr.BucketVer &&
				d.bucketID == ptr.BucketID &&
				d.keyHash == ptr.KeyHash
		}); exists {
			return InvalidHandle, nil, ErrDuplicatePointer
		}
	}

	scopeHandle := s.scopes.intern(ptr.Scope)
	ptrHash := hashPtrParts(scopeHandle, ptr.BucketVer, ptr.BucketID, ptr.KeyHash)

	slot, d := s.allocDescSlot()
	gen := d.gen
	*d = Descriptor{
		queueID:          queueID,
		bucketID:         ptr.BucketID,
		keyHash:          ptr.KeyHash,
		coldWheelMinAtMS: EmptyWatermarkMS,
		scopeHandle:      scopeHandle,
		bucketVer:        ptr.BucketVer,
		gen:              gen,
		state:            StateEmpty,
	}

	s.ptrIndex.insert(ptrHash, slot)
	s.idIndex.insert(idHash, slot)
	s.liveCount++

	return makeHandle(slot, gen), d, nil
}

// Resolve validates h against the slot's live status and 32-bit generation.
// Returns (nil, false) on zero, out-of-range, freed, compacted, or stale handles.
func (s *Store) Resolve(h QueueHandle) (*Descriptor, bool) {
	slot, ok := h.Slot()
	if !ok {
		return nil, false
	}
	d := s.descPtr(slot)
	if d == nil || d.queueID == 0 || d.gen != h.Gen() {
		return nil, false
	}
	return d, true
}

// LookupByPointer resolves ptr to its live QueueHandle and Descriptor.
func (s *Store) LookupByPointer(ptr queue.PointerKey) (QueueHandle, *Descriptor, bool) {
	scopeHandle, ok := s.scopes.lookup(ptr.Scope)
	if !ok {
		return InvalidHandle, nil, false
	}
	ptrHash := hashPtrParts(scopeHandle, ptr.BucketVer, ptr.BucketID, ptr.KeyHash)
	slot, found := s.ptrIndex.lookup(ptrHash, func(slot uint32) bool {
		d := s.descPtr(slot)
		return d != nil &&
			d.queueID != 0 &&
			d.scopeHandle == scopeHandle &&
			d.bucketVer == ptr.BucketVer &&
			d.bucketID == ptr.BucketID &&
			d.keyHash == ptr.KeyHash
	})
	if !found {
		return InvalidHandle, nil, false
	}
	d := s.descPtr(slot)
	return makeHandle(slot, d.gen), d, true
}

// LookupByID resolves a durable QueueID to its live QueueHandle and Descriptor.
func (s *Store) LookupByID(queueID uint64) (QueueHandle, *Descriptor, bool) {
	if queueID == 0 {
		return InvalidHandle, nil, false
	}
	idHash := hashQueueID(queueID)
	slot, found := s.idIndex.lookup(idHash, func(slot uint32) bool {
		d := s.descPtr(slot)
		return d != nil && d.queueID == queueID
	})
	if !found {
		return InvalidHandle, nil, false
	}
	d := s.descPtr(slot)
	return makeHandle(slot, d.gen), d, true
}

// PointerKey reconstructs the full 84-byte queue.PointerKey for h.
func (s *Store) PointerKey(h QueueHandle) (queue.PointerKey, bool) {
	d, ok := s.Resolve(h)
	if !ok {
		return queue.PointerKey{}, false
	}
	return s.PointerKeyFor(d)
}

// PointerKeyFor reconstructs the full 84-byte queue.PointerKey for a live Descriptor.
func (s *Store) PointerKeyFor(d *Descriptor) (queue.PointerKey, bool) {
	if d == nil || d.queueID == 0 {
		return queue.PointerKey{}, false
	}
	scope, ok := s.scopes.get(d.scopeHandle)
	if !ok {
		return queue.PointerKey{}, false
	}
	return queue.PointerKey{
		Scope:     scope,
		BucketVer: d.bucketVer,
		BucketID:  d.bucketID,
		KeyHash:   d.keyHash,
	}, true
}

// Release frees the Descriptor slot, indices, interned scope reference, LRU
// links, and any lazy side-table entries for h.
//
// Release fails closed with ErrQueueNotEmpty if HotLen > 0, ColdCount > 0,
// ColdWheelCount > 0, L0Count > 0, InProgCount > 0, ProvisionalCount > 0, or
// EvictPinCount > 0.
func (s *Store) Release(h QueueHandle) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	if !d.CanRelease() {
		return ErrQueueNotEmpty
	}
	s.destroySlot(slot, d)
	return nil
}

// EvictColdOnly unloads an idle StateColdOnly queue (HotLen == 0, L0Count == 0,
// InProgCount == 0, ProvisionalCount == 0, EvictPinCount == 0, ColdCount > 0)
// from DRAM, freeing its descriptor slot while returning EvictedColdMeta for
// cold persistence.
func (s *Store) EvictColdOnly(h QueueHandle) (EvictedColdMeta, error) {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return EvictedColdMeta{}, err
	}
	if !d.CanEvictColdOnly() {
		return EvictedColdMeta{}, ErrQueueNotColdOnly
	}
	ptr, ok := s.PointerKeyFor(d)
	assertInvariant(ok, "EvictColdOnly: missing scope entry for live descriptor")
	meta := EvictedColdMeta{
		Pointer:          ptr,
		QueueID:          d.queueID,
		ColdCount:        d.coldCount,
		ColdWheelCount:   d.coldWheelCount,
		ColdWheelMinAtMS: d.coldWheelMinAtMS,
		ColdMinAtMS:      int64(d.inline[0]),
		ColdHeadSeq:      d.inline[1],
		ColdFloorMS:      int64(d.inline[2]),
		Flags:            d.flags &^ internalFlagMask,
	}
	s.destroySlot(slot, d)
	return meta, nil
}

// RestoreColdOnly rehydrates an evicted StateColdOnly queue from meta with its
// exact preserved QueueID, cold counts, cold watermarks, and caller flags.
func (s *Store) RestoreColdOnly(meta EvictedColdMeta) (QueueHandle, error) {
	if meta.QueueID == 0 {
		return InvalidHandle, ErrInvalidQueueID
	}
	if meta.ColdCount == 0 {
		return InvalidHandle, ErrQueueNotColdOnly
	}
	h, d, err := s.Create(meta.Pointer, meta.QueueID)
	if err != nil {
		return InvalidHandle, err
	}
	d.coldCount = meta.ColdCount
	d.coldWheelCount = meta.ColdWheelCount
	if meta.ColdWheelCount == 0 {
		d.coldWheelMinAtMS = EmptyWatermarkMS
	} else {
		d.coldWheelMinAtMS = meta.ColdWheelMinAtMS
	}
	d.flags = meta.Flags &^ internalFlagMask
	d.state = StateColdOnly
	d.inline = encodeColdOnly(meta.ColdMinAtMS, meta.ColdHeadSeq, meta.ColdFloorMS)
	return h, nil
}

func (s *Store) destroySlot(slot uint32, d *Descriptor) {
	if d.flags&flagLRULinked != 0 {
		s.unlinkLRUSlot(d)
	}
	if d.flags&flagHasSideData != 0 {
		s.sides.deleteAll(slot)
	}

	ptrHash := hashPtrParts(d.scopeHandle, d.bucketVer, d.bucketID, d.keyHash)
	idHash := hashQueueID(d.queueID)
	s.ptrIndex.delete(ptrHash, slot, s.idleReserve > 0)
	s.idIndex.delete(idHash, slot, s.idleReserve > 0)
	s.scopes.release(d.scopeHandle)

	pageIdx := slot / descPageSize
	nextG32 := nextGen32(d.gen)
	slotNextG64 := pageSlotGen64(s.meta[pageIdx].baseGen, nextG32)
	s.noteGen64(slotNextG64)
	*d = Descriptor{gen: nextG32}

	s.liveCount--
	s.freeDescSlot(slot)
}

// Hot head-window operations (strict deterministic (AtMS, ItemKey) ordering).

// PushHot inserts item into the queue's hot window in deterministic ascending
// (AtMS, ItemKey) order, automatically transitioning Empty/ColdOnly ->
// Singleton -> Small -> Deep. Returns ErrDuplicateItem if an item with the
// same 128-bit ItemKey is already present in the queue.
func (s *Store) PushHot(h QueueHandle, item HotItem) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}

	switch d.state {
	case StateEmpty:
		pg, off, dst := s.singleton.alloc()
		*dst = item
		d.inline = encodeSingleton(item.AtMS, pg, off, itemKeyPrefix64(item.ItemKey))
		d.state = StateSingleton

	case StateColdOnly:
		s.sides.coldMeta.set(slot, coldMetaSide{
			minAtMS:     int64(d.inline[0]),
			headSeq:     d.inline[1],
			coldFloorMS: int64(d.inline[2]),
		})
		d.flags |= flagHasSideData
		pg, off, dst := s.singleton.alloc()
		*dst = item
		d.inline = encodeSingleton(item.AtMS, pg, off, itemKeyPrefix64(item.ItemKey))
		d.state = StateSingleton

	case StateSingleton:
		_, sPg, sOff, _ := decodeSingleton(d.inline)
		existing := *s.singleton.get(sPg, sOff)
		if existing.ItemKey == item.ItemKey {
			return ErrDuplicateItem
		}
		cPg, cOff, chunk := s.small.alloc()
		if HotItemLess(item, existing) {
			chunk[0] = item
			chunk[1] = existing
		} else {
			chunk[0] = existing
			chunk[1] = item
		}
		s.singleton.free(sPg, sOff)
		d.inline = encodeSmall(chunk[0].AtMS, cPg, cOff, 2)
		d.state = StateSmall

	case StateSmall:
		_, cPg, cOff, length := decodeSmall(d.inline)
		chunk := s.small.get(cPg, cOff)
		if smallChunkFindByKey(chunk, length, item.ItemKey) >= 0 {
			return ErrDuplicateItem
		}
		if length < smallChunkCap {
			newLen := smallChunkInsert(chunk, length, item)
			d.inline = encodeSmall(chunk[0].AtMS, cPg, cOff, newLen)
		} else {
			// Promote StateSmall (16) -> StateDeep (17).
			dpID, dp, dm := s.deep.alloc()
			idxID, byID := s.deepIdx.alloc()
			copy(dp[:length], chunk[:length])
			dm.count = length
			for k := uint16(0); k < length; k++ {
				byID.insert(hashItemKey32(dp[k].ItemKey), dpID, dp[k].AtMS)
			}
			s.small.free(cPg, cOff)

			deepPageInsertSorted(dp, dm, item)
			byID.insert(hashItemKey32(item.ItemKey), dpID, item.AtMS)
			d.inline = encodeDeep(dp[0].AtMS, dpID, dpID, uint32(length)+1, idxID)
			d.state = StateDeep
		}

	case StateDeep:
		_, headPage, tailPage, totalLen, idxID := decodeDeep(d.inline)
		byID := s.deepIdx.get(idxID)
		if _, _, exists := byID.find(&s.deep, hashItemKey32(item.ItemKey), item.ItemKey); exists {
			return ErrDuplicateItem
		}
		newHead, newTail, minAtMS := s.deep.insertItem(headPage, tailPage, byID, item)
		d.inline = encodeDeep(minAtMS, newHead, newTail, totalLen+1, idxID)
	}

	return nil
}

// PeekHot returns the minimum (AtMS, ItemKey) hot item without removing it.
func (s *Store) PeekHot(h QueueHandle) (HotItem, bool, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return HotItem{}, false, err
	}
	switch d.state {
	case StateSingleton:
		_, pg, off, _ := decodeSingleton(d.inline)
		return *s.singleton.get(pg, off), true, nil
	case StateSmall:
		_, pg, off, _ := decodeSmall(d.inline)
		return s.small.get(pg, off)[0], true, nil
	case StateDeep:
		_, headPage, _, _, _ := decodeDeep(d.inline)
		hp, _ := s.deep.get(headPage)
		return hp[0], true, nil
	default:
		return HotItem{}, false, nil
	}
}

// PeekDue returns the earliest hot item if its AtMS <= cutoffMS. When the
// queue is empty or its earliest item is after cutoffMS, this hits only the
// Descriptor's inline AtMS cache without reading any item page.
func (s *Store) PeekDue(h QueueHandle, cutoffMS int64) (HotItem, bool, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return HotItem{}, false, err
	}
	if d.HotLen() == 0 || int64(d.inline[0]) > cutoffMS {
		return HotItem{}, false, nil
	}
	switch d.state {
	case StateSingleton:
		_, pg, off, _ := decodeSingleton(d.inline)
		return *s.singleton.get(pg, off), true, nil
	case StateSmall:
		_, pg, off, _ := decodeSmall(d.inline)
		return s.small.get(pg, off)[0], true, nil
	case StateDeep:
		_, headPage, _, _, _ := decodeDeep(d.inline)
		hp, _ := s.deep.get(headPage)
		return hp[0], true, nil
	default:
		return HotItem{}, false, nil
	}
}

// PeekDueBatch appends up to limit hot items with AtMS <= cutoffMS in
// ascending (AtMS, ItemKey) order, skipping items where skip returns true.
func (s *Store) PeekDueBatch(h QueueHandle, limit int, cutoffMS int64, skip func(queue.ItemKey) bool, out []HotItem) ([]HotItem, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return out, err
	}
	if limit <= 0 || d.HotLen() == 0 || int64(d.inline[0]) > cutoffMS {
		return out, nil
	}
	collected := 0
	s.forEachHotDesc(d, func(it HotItem) bool {
		if it.AtMS > cutoffMS {
			return false
		}
		if skip != nil && skip(it.ItemKey) {
			return true
		}
		out = append(out, it)
		collected++
		return collected < limit
	})
	return out, nil
}

// PeekMax returns the largest (AtMS, ItemKey) hot item in O(1) without removing it.
func (s *Store) PeekMax(h QueueHandle) (HotItem, bool, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return HotItem{}, false, err
	}
	switch d.state {
	case StateSingleton:
		_, pg, off, _ := decodeSingleton(d.inline)
		return *s.singleton.get(pg, off), true, nil
	case StateSmall:
		_, pg, off, length := decodeSmall(d.inline)
		return s.small.get(pg, off)[length-1], true, nil
	case StateDeep:
		_, _, tailPage, _, _ := decodeDeep(d.inline)
		tp, tm := s.deep.get(tailPage)
		return tp[tm.count-1], true, nil
	default:
		return HotItem{}, false, nil
	}
}

// PopHot removes and returns the minimum (AtMS, ItemKey) hot item,
// automatically demoting Deep -> Small (at <= 8 items) -> Singleton ->
// ColdOnly/Empty and recycling freed item pages.
func (s *Store) PopHot(h QueueHandle) (HotItem, bool, error) {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return HotItem{}, false, err
	}

	switch d.state {
	case StateSingleton:
		_, pg, off, _ := decodeSingleton(d.inline)
		out := *s.singleton.get(pg, off)
		s.singleton.free(pg, off)
		s.transitionHotEmpty(slot, d)
		return out, true, nil

	case StateSmall:
		_, pg, off, length := decodeSmall(d.inline)
		chunk := s.small.get(pg, off)
		out, newLen := smallChunkDeleteAt(chunk, length, 0)
		if newLen == 1 {
			rem := chunk[0]
			s.small.free(pg, off)
			sPg, sOff, dst := s.singleton.alloc()
			*dst = rem
			d.inline = encodeSingleton(rem.AtMS, sPg, sOff, itemKeyPrefix64(rem.ItemKey))
			d.state = StateSingleton
		} else {
			d.inline = encodeSmall(chunk[0].AtMS, pg, off, newLen)
		}
		return out, true, nil

	case StateDeep:
		_, headPage, tailPage, totalLen, idxID := decodeDeep(d.inline)
		hp, hm := s.deep.get(headPage)
		byID := s.deepIdx.get(idxID)
		out := deepPageDeleteAt(hp, hm, 0)
		okDel := byID.delete(hashItemKey32(out.ItemKey), headPage, out.AtMS)
		assertInvariant(okDel, "PopHot: deepByID missing head item")
		totalLen--

		if hm.count == 0 {
			nextID := hm.nextPage
			s.deep.free(headPage)
			headPage = nextID
			if headPage != 0 {
				s.deep.meta[headPage-1].prevPage = 0
			} else {
				tailPage = 0
			}
		}

		s.finishDeepAfterRemoval(slot, d, headPage, tailPage, totalLen, idxID)
		return out, true, nil

	default:
		return HotItem{}, false, nil
	}
}

// GetByID returns the hot item with key, using direct inline prefix check for
// StateSingleton, L1 contiguous scan for StateSmall, and O(1) deepByID lookup
// for StateDeep.
func (s *Store) GetByID(h QueueHandle, key queue.ItemKey) (HotItem, bool, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return HotItem{}, false, err
	}
	switch d.state {
	case StateSingleton:
		_, pg, off, keyPrefix := decodeSingleton(d.inline)
		if keyPrefix != itemKeyPrefix64(key) {
			return HotItem{}, false, nil
		}
		it := *s.singleton.get(pg, off)
		if it.ItemKey != key {
			return HotItem{}, false, nil
		}
		return it, true, nil

	case StateSmall:
		_, pg, off, length := decodeSmall(d.inline)
		chunk := s.small.get(pg, off)
		if idx := smallChunkFindByKey(chunk, length, key); idx >= 0 {
			return chunk[idx], true, nil
		}
		return HotItem{}, false, nil

	case StateDeep:
		_, _, _, _, idxID := decodeDeep(d.inline)
		byID := s.deepIdx.get(idxID)
		pageID, pos, ok := byID.find(&s.deep, hashItemKey32(key), key)
		if !ok {
			return HotItem{}, false, nil
		}
		dp, _ := s.deep.get(pageID)
		return dp[pos], true, nil

	default:
		return HotItem{}, false, nil
	}
}

// HasID reports whether key exists in the queue's hot window.
func (s *Store) HasID(h QueueHandle, key queue.ItemKey) (bool, error) {
	_, ok, err := s.GetByID(h, key)
	return ok, err
}

// DeleteByID removes and returns the hot item matching key, automatically
// updating watermarks and demoting storage states when counts cross thresholds.
func (s *Store) DeleteByID(h QueueHandle, key queue.ItemKey) (HotItem, bool, error) {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return HotItem{}, false, err
	}

	switch d.state {
	case StateSingleton:
		_, pg, off, keyPrefix := decodeSingleton(d.inline)
		if keyPrefix != itemKeyPrefix64(key) {
			return HotItem{}, false, nil
		}
		it := *s.singleton.get(pg, off)
		if it.ItemKey != key {
			return HotItem{}, false, nil
		}
		s.singleton.free(pg, off)
		s.transitionHotEmpty(slot, d)
		return it, true, nil

	case StateSmall:
		_, pg, off, length := decodeSmall(d.inline)
		chunk := s.small.get(pg, off)
		idx := smallChunkFindByKey(chunk, length, key)
		if idx < 0 {
			return HotItem{}, false, nil
		}
		out, newLen := smallChunkDeleteAt(chunk, length, idx)
		if newLen == 1 {
			rem := chunk[0]
			s.small.free(pg, off)
			sPg, sOff, dst := s.singleton.alloc()
			*dst = rem
			d.inline = encodeSingleton(rem.AtMS, sPg, sOff, itemKeyPrefix64(rem.ItemKey))
			d.state = StateSingleton
		} else {
			d.inline = encodeSmall(chunk[0].AtMS, pg, off, newLen)
		}
		return out, true, nil

	case StateDeep:
		_, headPage, tailPage, totalLen, idxID := decodeDeep(d.inline)
		byID := s.deepIdx.get(idxID)
		keyHash := hashItemKey32(key)
		pageID, pos, ok := byID.find(&s.deep, keyHash, key)
		if !ok {
			return HotItem{}, false, nil
		}
		dp, dm := s.deep.get(pageID)
		out := deepPageDeleteAt(dp, dm, pos)
		okDel := byID.delete(keyHash, pageID, out.AtMS)
		assertInvariant(okDel, "DeleteByID: deepByID missing located item")
		totalLen--

		if dm.count == 0 {
			headPage, tailPage = s.unlinkAndFreeDeepPage(pageID, headPage, tailPage)
		}
		s.finishDeepAfterRemoval(slot, d, headPage, tailPage, totalLen, idxID)
		return out, true, nil

	default:
		return HotItem{}, false, nil
	}
}

// UpdateByID locates the hot item matching key and invokes fn on it. If fn
// changes AtMS, the item is repositioned to maintain strict (AtMS, ItemKey)
// ascending order and Descriptor.HotMinAtMS is updated. ItemKey itself is
// immutable and preserved across fn.
func (s *Store) UpdateByID(h QueueHandle, key queue.ItemKey, fn func(*HotItem)) (bool, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return false, err
	}

	switch d.state {
	case StateSingleton:
		_, pg, off, keyPrefix := decodeSingleton(d.inline)
		if keyPrefix != itemKeyPrefix64(key) {
			return false, nil
		}
		ptr := s.singleton.get(pg, off)
		if ptr.ItemKey != key {
			return false, nil
		}
		if fn != nil {
			updated := *ptr
			fn(&updated)
			assertInvariant(updated.ItemKey == key, "UpdateByID: caller mutated ItemKey")
			updated.ItemKey = key
			*ptr = updated
			d.inline = encodeSingleton(updated.AtMS, pg, off, keyPrefix)
		}
		return true, nil

	case StateSmall:
		_, pg, off, length := decodeSmall(d.inline)
		chunk := s.small.get(pg, off)
		idx := smallChunkFindByKey(chunk, length, key)
		if idx < 0 {
			return false, nil
		}
		if fn == nil {
			return true, nil
		}
		oldAtMS := chunk[idx].AtMS
		updated := chunk[idx]
		fn(&updated)
		assertInvariant(updated.ItemKey == key, "UpdateByID: caller mutated ItemKey")
		updated.ItemKey = key
		if updated.AtMS == oldAtMS {
			chunk[idx] = updated
		} else {
			_, remLen := smallChunkDeleteAt(chunk, length, idx)
			newLen := smallChunkInsert(chunk, remLen, updated)
			d.inline = encodeSmall(chunk[0].AtMS, pg, off, newLen)
		}
		return true, nil

	case StateDeep:
		_, headPage, tailPage, totalLen, idxID := decodeDeep(d.inline)
		byID := s.deepIdx.get(idxID)
		keyHash := hashItemKey32(key)
		pageID, pos, ok := byID.find(&s.deep, keyHash, key)
		if !ok {
			return false, nil
		}
		if fn == nil {
			return true, nil
		}
		dp, dm := s.deep.get(pageID)
		oldAtMS := dp[pos].AtMS
		updated := dp[pos]
		fn(&updated)
		assertInvariant(updated.ItemKey == key, "UpdateByID: caller mutated ItemKey")
		updated.ItemKey = key
		if updated.AtMS == oldAtMS {
			dp[pos] = updated
			return true, nil
		}
		okDel := byID.delete(keyHash, pageID, oldAtMS)
		assertInvariant(okDel, "UpdateByID: deepByID missing updated item")
		deepPageDeleteAt(dp, dm, pos)
		if dm.count == 0 {
			headPage, tailPage = s.unlinkAndFreeDeepPage(pageID, headPage, tailPage)
		}
		newHead, newTail, minAtMS := s.deep.insertItem(headPage, tailPage, byID, updated)
		d.inline = encodeDeep(minAtMS, newHead, newTail, totalLen, idxID)
		return true, nil

	default:
		return false, nil
	}
}

// PopEvictableTail pops up to maxItems highest (AtMS, ItemKey) tail items whose
// LastMutSeq <= maxLastMutSeq. When hasCursor is true, only items sorting
// strictly below (cursorAtMS, cursorKey) are eligible, supporting resumable
// tail-to-head cold spills. Returned items are appended to out in descending
// (AtMS, ItemKey) order.
func (s *Store) PopEvictableTail(
	h QueueHandle,
	maxItems int,
	maxLastMutSeq uint64,
	cursorAtMS int64,
	cursorKey queue.ItemKey,
	hasCursor bool,
	out []HotItem,
) ([]HotItem, error) {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return out, err
	}
	if maxItems <= 0 || d.HotLen() == 0 {
		return out, nil
	}

	switch d.state {
	case StateSingleton:
		_, pg, off, _ := decodeSingleton(d.inline)
		it := *s.singleton.get(pg, off)
		if hasCursor && hotItemCompareKey(it, cursorAtMS, cursorKey) >= 0 {
			return out, nil
		}
		if it.MutSeq() > maxLastMutSeq {
			return out, nil
		}
		s.singleton.free(pg, off)
		s.transitionHotEmpty(slot, d)
		return append(out, it), nil

	case StateSmall:
		_, pg, off, length := decodeSmall(d.inline)
		chunk := s.small.get(pg, off)
		popped := 0
		for i := int(length) - 1; i >= 0 && popped < maxItems; i-- {
			it := chunk[i]
			if hasCursor && hotItemCompareKey(it, cursorAtMS, cursorKey) >= 0 {
				continue
			}
			if it.MutSeq() > maxLastMutSeq {
				continue
			}
			var removed HotItem
			removed, length = smallChunkDeleteAt(chunk, length, i)
			out = append(out, removed)
			popped++
		}
		if popped == 0 {
			return out, nil
		}
		switch length {
		case 0:
			s.small.free(pg, off)
			s.transitionHotEmpty(slot, d)
		case 1:
			rem := chunk[0]
			s.small.free(pg, off)
			sPg, sOff, dst := s.singleton.alloc()
			*dst = rem
			d.inline = encodeSingleton(rem.AtMS, sPg, sOff, itemKeyPrefix64(rem.ItemKey))
			d.state = StateSingleton
		default:
			d.inline = encodeSmall(chunk[0].AtMS, pg, off, length)
		}
		return out, nil

	case StateDeep:
		_, headPage, tailPage, totalLen, idxID := decodeDeep(d.inline)
		byID := s.deepIdx.get(idxID)
		popped := 0
		for curID := tailPage; curID != 0 && popped < maxItems; {
			dp, dm := s.deep.get(curID)
			prevID := dm.prevPage
			if hasCursor && hotItemCompareKey(dp[0], cursorAtMS, cursorKey) >= 0 {
				curID = prevID
				continue
			}
			for i := int(dm.count) - 1; i >= 0 && popped < maxItems; i-- {
				it := dp[i]
				if hasCursor && hotItemCompareKey(it, cursorAtMS, cursorKey) >= 0 {
					continue
				}
				if it.MutSeq() > maxLastMutSeq {
					continue
				}
				removed := deepPageDeleteAt(dp, dm, i)
				okDel := byID.delete(hashItemKey32(removed.ItemKey), curID, removed.AtMS)
				assertInvariant(okDel, "PopEvictableTail: deepByID missing item")
				out = append(out, removed)
				totalLen--
				popped++
			}
			if dm.count == 0 {
				headPage, tailPage = s.unlinkAndFreeDeepPage(curID, headPage, tailPage)
			}
			curID = prevID
		}
		if popped > 0 {
			s.finishDeepAfterRemoval(slot, d, headPage, tailPage, totalLen, idxID)
		}
		return out, nil

	default:
		return out, nil
	}
}

// ForEachHot visits all hot items in strict ascending (AtMS, ItemKey) order
// until fn returns false.
func (s *Store) ForEachHot(h QueueHandle, fn func(HotItem) bool) error {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	if fn == nil || d.HotLen() == 0 {
		return nil
	}
	s.forEachHotDesc(d, fn)
	return nil
}

func (s *Store) forEachHotDesc(d *Descriptor, fn func(HotItem) bool) {
	switch d.state {
	case StateSingleton:
		_, pg, off, _ := decodeSingleton(d.inline)
		fn(*s.singleton.get(pg, off))
	case StateSmall:
		_, pg, off, length := decodeSmall(d.inline)
		chunk := s.small.get(pg, off)
		for i := uint16(0); i < length; i++ {
			if !fn(chunk[i]) {
				return
			}
		}
	case StateDeep:
		_, headPage, _, _, _ := decodeDeep(d.inline)
		for curID := headPage; curID != 0; {
			dp, dm := s.deep.get(curID)
			for i := uint16(0); i < dm.count; i++ {
				if !fn(dp[i]) {
					return
				}
			}
			curID = dm.nextPage
		}
	}
}

func (s *Store) transitionHotEmpty(slot uint32, d *Descriptor) {
	if d.coldCount > 0 {
		cm, found := s.sides.coldMeta.get(slot)
		minAtMS := EmptyWatermarkMS
		headSeq := uint64(0)
		floorMS := EmptyWatermarkMS
		if found {
			minAtMS = cm.minAtMS
			headSeq = cm.headSeq
			floorMS = cm.coldFloorMS
		}
		if d.flags&flagHasSideData != 0 {
			s.sides.coldMeta.del(slot)
			s.refreshSideFlag(slot, d)
		}
		d.inline = encodeColdOnly(minAtMS, headSeq, floorMS)
		d.state = StateColdOnly
		return
	}
	if d.flags&flagHasSideData != 0 {
		if cm, found := s.sides.coldMeta.get(slot); found {
			if cm.coldFloorMS == EmptyWatermarkMS {
				s.sides.coldMeta.del(slot)
				s.refreshSideFlag(slot, d)
			} else {
				// Preserve non-empty cold floor even when coldCount == 0.
				cm.minAtMS = EmptyWatermarkMS
				cm.headSeq = 0
				s.sides.coldMeta.set(slot, cm)
			}
		}
	}
	d.inline = [3]uint64{}
	d.state = StateEmpty
}

func (s *Store) unlinkAndFreeDeepPage(pageID, headPage, tailPage uint32) (uint32, uint32) {
	_, dm := s.deep.get(pageID)
	prevID := dm.prevPage
	nextID := dm.nextPage
	if prevID != 0 {
		s.deep.meta[prevID-1].nextPage = nextID
	} else {
		headPage = nextID
	}
	if nextID != 0 {
		s.deep.meta[nextID-1].prevPage = prevID
	} else {
		tailPage = prevID
	}
	s.deep.free(pageID)
	return headPage, tailPage
}

func (s *Store) finishDeepAfterRemoval(slot uint32, d *Descriptor, headPage, tailPage, totalLen, idxID uint32) {
	if totalLen == 0 {
		for curID := headPage; curID != 0; {
			_, dm := s.deep.get(curID)
			nextID := dm.nextPage
			s.deep.free(curID)
			curID = nextID
		}
		s.deepIdx.free(idxID)
		s.transitionHotEmpty(slot, d)
		return
	}
	if totalLen == 1 {
		hp, _ := s.deep.get(headPage)
		rem := hp[0]
		for curID := headPage; curID != 0; {
			_, dm := s.deep.get(curID)
			nextID := dm.nextPage
			s.deep.free(curID)
			curID = nextID
		}
		s.deepIdx.free(idxID)
		sPg, sOff, dst := s.singleton.alloc()
		*dst = rem
		d.inline = encodeSingleton(rem.AtMS, sPg, sOff, itemKeyPrefix64(rem.ItemKey))
		d.state = StateSingleton
		return
	}
	if totalLen <= deepDemoteThreshold {
		// Hysteresis demotion: StateDeep -> StateSmall at <= 8 items, releasing
		// all deep pages and the deepByID index immediately.
		cPg, cOff, chunk := s.small.alloc()
		written := 0
		for curID := headPage; curID != 0; {
			dp, dm := s.deep.get(curID)
			nextID := dm.nextPage
			copy(chunk[written:written+int(dm.count)], dp[:dm.count])
			written += int(dm.count)
			s.deep.free(curID)
			curID = nextID
		}
		assertInvariant(written == int(totalLen), "finishDeepAfterRemoval: demotion count mismatch")
		s.deepIdx.free(idxID)
		d.inline = encodeSmall(chunk[0].AtMS, cPg, cOff, uint16(totalLen))
		d.state = StateSmall
		return
	}
	hp, _ := s.deep.get(headPage)
	d.inline = encodeDeep(hp[0].AtMS, headPage, tailPage, totalLen, idxID)
}

// Checked/saturating counter, flag, ready-state, and cold-state mutators.

// AddInProg adds delta to InProgCount, saturating and returning
// ErrCounterOverflow on uint32 overflow (panics under -tags=invariants).
func (s *Store) AddInProg(h QueueHandle, delta uint32) (uint32, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return 0, err
	}
	if delta > math.MaxUint32-d.inProgCount {
		assertInvariant(false, "AddInProg uint32 overflow")
		d.inProgCount = math.MaxUint32
		return d.inProgCount, ErrCounterOverflow
	}
	d.inProgCount += delta
	return d.inProgCount, nil
}

// SubInProg subtracts delta from InProgCount, saturating at 0 and returning
// ErrCounterUnderflow on underflow (panics under -tags=invariants).
func (s *Store) SubInProg(h QueueHandle, delta uint32) (uint32, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return 0, err
	}
	if delta > d.inProgCount {
		assertInvariant(false, "SubInProg underflow")
		d.inProgCount = 0
		return 0, ErrCounterUnderflow
	}
	d.inProgCount -= delta
	return d.inProgCount, nil
}

// AddProvisional adds delta to ProvisionalCount, saturating and returning
// ErrCounterOverflow on uint16 overflow (panics under -tags=invariants).
func (s *Store) AddProvisional(h QueueHandle, delta uint16) (uint16, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return 0, err
	}
	if delta > math.MaxUint16-d.provisionalCount {
		assertInvariant(false, "AddProvisional uint16 overflow")
		d.provisionalCount = math.MaxUint16
		return d.provisionalCount, ErrCounterOverflow
	}
	d.provisionalCount += delta
	return d.provisionalCount, nil
}

// SubProvisional subtracts delta from ProvisionalCount, saturating at 0 and
// returning ErrCounterUnderflow on underflow (panics under -tags=invariants).
func (s *Store) SubProvisional(h QueueHandle, delta uint16) (uint16, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return 0, err
	}
	if delta > d.provisionalCount {
		assertInvariant(false, "SubProvisional underflow")
		d.provisionalCount = 0
		return 0, ErrCounterUnderflow
	}
	d.provisionalCount -= delta
	return d.provisionalCount, nil
}

// PinEvict increments EvictPinCount by 1, saturating and returning
// ErrCounterOverflow on uint32 overflow (panics under -tags=invariants).
func (s *Store) PinEvict(h QueueHandle) (uint32, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return 0, err
	}
	if d.evictPinCount == math.MaxUint32 {
		assertInvariant(false, "PinEvict uint32 overflow")
		return d.evictPinCount, ErrCounterOverflow
	}
	d.evictPinCount++
	return d.evictPinCount, nil
}

// UnpinEvict decrements EvictPinCount by 1, saturating at 0 and returning
// ErrCounterUnderflow on underflow (panics under -tags=invariants).
func (s *Store) UnpinEvict(h QueueHandle) (uint32, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return 0, err
	}
	if d.evictPinCount == 0 {
		assertInvariant(false, "UnpinEvict underflow")
		return 0, ErrCounterUnderflow
	}
	d.evictPinCount--
	return d.evictPinCount, nil
}

// AddL0 adds delta to L0Count, saturating and returning ErrCounterOverflow on
// uint32 overflow (panics under -tags=invariants).
func (s *Store) AddL0(h QueueHandle, delta uint32) (uint32, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return 0, err
	}
	if delta > math.MaxUint32-d.l0Count {
		assertInvariant(false, "AddL0 uint32 overflow")
		d.l0Count = math.MaxUint32
		return d.l0Count, ErrCounterOverflow
	}
	d.l0Count += delta
	return d.l0Count, nil
}

// SubL0 subtracts delta from L0Count, saturating at 0 and returning
// ErrCounterUnderflow on underflow (panics under -tags=invariants).
func (s *Store) SubL0(h QueueHandle, delta uint32) (uint32, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return 0, err
	}
	if delta > d.l0Count {
		assertInvariant(false, "SubL0 underflow")
		d.l0Count = 0
		return 0, ErrCounterUnderflow
	}
	d.l0Count -= delta
	return d.l0Count, nil
}

// SetProvLimit updates the provisional reservation limit for h.
func (s *Store) SetProvLimit(h QueueHandle, limit uint16) error {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	d.provLimit = limit
	return nil
}

// SetFlag sets caller-controlled flag bits on h. Internal Store bits are masked out.
func (s *Store) SetFlag(h QueueHandle, flag uint16) error {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	d.flags |= flag &^ internalFlagMask
	return nil
}

// ClearFlag clears caller-controlled flag bits on h. Internal Store bits are preserved.
func (s *Store) ClearFlag(h QueueHandle, flag uint16) error {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	d.flags &^= flag &^ internalFlagMask
	return nil
}

// SetReadyState atomically updates LastReadyMinAt, ReadyEventSeq, FlagIsReady,
// and FlagLastReadyAwaiting on h.
func (s *Store) SetReadyState(h QueueHandle, lastReadyMinAt int64, readyEventSeq uint64, isReady bool, awaiting bool) error {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	d.lastReadyMinAt = lastReadyMinAt
	d.readyEventSeq = readyEventSeq
	if isReady {
		d.flags |= FlagIsReady
	} else {
		d.flags &^= FlagIsReady
	}
	if awaiting {
		d.flags |= FlagLastReadyAwaiting
	} else {
		d.flags &^= FlagLastReadyAwaiting
	}
	return nil
}

// BumpStateRev increments StateRev by 1 and returns the new revision.
func (s *Store) BumpStateRev(h QueueHandle) (uint64, error) {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return 0, err
	}
	d.stateRev++
	return d.stateRev, nil
}

// SetColdWheelState updates ColdWheelCount and ColdWheelMinAtMS on h. When
// coldWheelCount == 0, ColdWheelMinAtMS is normalized to EmptyWatermarkMS.
func (s *Store) SetColdWheelState(h QueueHandle, coldWheelCount uint32, coldWheelMinAtMS int64) error {
	_, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	d.coldWheelCount = coldWheelCount
	if coldWheelCount == 0 {
		d.coldWheelMinAtMS = EmptyWatermarkMS
	} else {
		d.coldWheelMinAtMS = coldWheelMinAtMS
	}
	return nil
}

// SetColdState updates ColdCount, ColdMinAtMS, and ColdHeadSeq for h,
// transitioning between StateEmpty and StateColdOnly when HotLen == 0 while
// preserving any recorded ColdFloorMS.
func (s *Store) SetColdState(h QueueHandle, coldCount uint32, coldMinAtMS int64, coldHeadSeq uint64) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}

	floorMS := EmptyWatermarkMS
	if d.state == StateColdOnly {
		floorMS = int64(d.inline[2])
	} else if cm, found := s.sides.coldMeta.get(slot); found {
		floorMS = cm.coldFloorMS
	}

	d.coldCount = coldCount
	if d.HotLen() == 0 {
		if coldCount > 0 {
			d.inline = encodeColdOnly(coldMinAtMS, coldHeadSeq, floorMS)
			d.state = StateColdOnly
			if d.flags&flagHasSideData != 0 {
				s.sides.coldMeta.del(slot)
				s.refreshSideFlag(slot, d)
			}
		} else {
			d.inline = [3]uint64{}
			d.state = StateEmpty
			if floorMS != EmptyWatermarkMS {
				s.sides.coldMeta.set(slot, coldMetaSide{
					minAtMS:     EmptyWatermarkMS,
					headSeq:     0,
					coldFloorMS: floorMS,
				})
				d.flags |= flagHasSideData
			} else if d.flags&flagHasSideData != 0 {
				s.sides.coldMeta.del(slot)
				s.refreshSideFlag(slot, d)
			}
		}
		return nil
	}

	if coldCount > 0 {
		s.sides.coldMeta.set(slot, coldMetaSide{
			minAtMS:     coldMinAtMS,
			headSeq:     coldHeadSeq,
			coldFloorMS: floorMS,
		})
		d.flags |= flagHasSideData
	} else if floorMS != EmptyWatermarkMS {
		s.sides.coldMeta.set(slot, coldMetaSide{
			minAtMS:     EmptyWatermarkMS,
			headSeq:     0,
			coldFloorMS: floorMS,
		})
		d.flags |= flagHasSideData
	} else if d.flags&flagHasSideData != 0 {
		s.sides.coldMeta.del(slot)
		s.refreshSideFlag(slot, d)
	}
	return nil
}

// ColdMeta returns (coldMinAtMS, coldHeadSeq, true) when cold items are
// present (in StateColdOnly or lazily recorded via SetColdState while hot).
// Returns (EmptyWatermarkMS, 0, false) if ColdCount == 0 or no cold metadata
// was recorded.
func (s *Store) ColdMeta(h QueueHandle) (int64, uint64, bool) {
	slot, d, err := s.resolveSlot(h)
	if err != nil || d.coldCount == 0 {
		return EmptyWatermarkMS, 0, false
	}
	if d.state == StateColdOnly {
		return int64(d.inline[0]), d.inline[1], true
	}
	cm, found := s.sides.coldMeta.get(slot)
	if !found {
		return EmptyWatermarkMS, 0, false
	}
	return cm.minAtMS, cm.headSeq, true
}

// SetColdFloorMS updates the Priority Flood Guard cold floor timestamp for h
// (stored inline in StateColdOnly, or lazily in coldMetaSide otherwise). Pass
// EmptyWatermarkMS to clear the cold floor and reclaim side-table memory.
func (s *Store) SetColdFloorMS(h QueueHandle, floorMS int64) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	if d.state == StateColdOnly {
		d.inline[2] = uint64(floorMS)
		return nil
	}
	cm, found := s.sides.coldMeta.get(slot)
	if floorMS == EmptyWatermarkMS && d.coldCount == 0 {
		if found {
			s.sides.coldMeta.del(slot)
			s.refreshSideFlag(slot, d)
		}
		return nil
	}
	if !found {
		cm = coldMetaSide{minAtMS: EmptyWatermarkMS, headSeq: 0}
	}
	cm.coldFloorMS = floorMS
	s.sides.coldMeta.set(slot, cm)
	d.flags |= flagHasSideData
	return nil
}

// ColdFloorMS returns the recorded cold floor timestamp for h across all five
// queue states, defaulting to EmptyWatermarkMS when unset.
func (s *Store) ColdFloorMS(h QueueHandle) (int64, bool) {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return EmptyWatermarkMS, false
	}
	if d.state == StateColdOnly {
		return int64(d.inline[2]), true
	}
	if d.flags&flagHasSideData != 0 {
		if cm, found := s.sides.coldMeta.get(slot); found {
			return cm.coldFloorMS, true
		}
	}
	return EmptyWatermarkMS, true
}

// Intrusive slot-index LRU (zero Go pointers, O(1) touch/unlink/evict).

// LRULen returns the number of descriptors currently linked in the LRU list.
func (s *Store) LRULen() uint32 {
	return s.lruLen
}

// TouchLRU moves h to the most-recently-used head of the intrusive LRU list.
func (s *Store) TouchLRU(h QueueHandle) bool {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return false
	}
	id := slot + 1
	if d.flags&flagLRULinked != 0 {
		if s.lruHead == id {
			return true
		}
		s.unlinkLRUSlot(d)
	}
	d.lruPrev = 0
	d.lruNext = s.lruHead
	if s.lruHead != 0 {
		s.descPtr(s.lruHead - 1).lruPrev = id
	} else {
		s.lruTail = id
	}
	s.lruHead = id
	d.flags |= flagLRULinked
	s.lruLen++
	return true
}

// UnlinkLRU removes h from the intrusive LRU list if linked.
func (s *Store) UnlinkLRU(h QueueHandle) bool {
	_, d, err := s.resolveSlot(h)
	if err != nil || d.flags&flagLRULinked == 0 {
		return false
	}
	s.unlinkLRUSlot(d)
	return true
}

// PeekLRUTail returns the least-recently-used descriptor handle (eviction candidate).
func (s *Store) PeekLRUTail() (QueueHandle, *Descriptor, bool) {
	if s.lruTail == 0 {
		return InvalidHandle, nil, false
	}
	slot := s.lruTail - 1
	d := s.descPtr(slot)
	return makeHandle(slot, d.gen), d, true
}

// PeekLRUHead returns the most-recently-used descriptor handle.
func (s *Store) PeekLRUHead() (QueueHandle, *Descriptor, bool) {
	if s.lruHead == 0 {
		return InvalidHandle, nil, false
	}
	slot := s.lruHead - 1
	d := s.descPtr(slot)
	return makeHandle(slot, d.gen), d, true
}

func (s *Store) unlinkLRUSlot(d *Descriptor) {
	if d.lruPrev != 0 {
		s.descPtr(d.lruPrev - 1).lruNext = d.lruNext
	} else {
		s.lruHead = d.lruNext
	}
	if d.lruNext != 0 {
		s.descPtr(d.lruNext - 1).lruPrev = d.lruPrev
	} else {
		s.lruTail = d.lruPrev
	}
	d.lruPrev = 0
	d.lruNext = 0
	d.flags &^= flagLRULinked
	s.lruLen--
}

// Lazy pointer-free side-table accessors.

// GetLeaseSide returns the lazy LeaseSide entry for h, if set.
func (s *Store) GetLeaseSide(h QueueHandle) (LeaseSide, bool) {
	slot, d, err := s.resolveSlot(h)
	if err != nil || d.flags&flagHasSideData == 0 {
		return LeaseSide{}, false
	}
	return s.sides.lease.get(slot)
}

// SetLeaseSide attaches or updates the lazy LeaseSide entry for h.
func (s *Store) SetLeaseSide(h QueueHandle, v LeaseSide) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.lease.set(slot, v)
	d.flags |= flagHasSideData
	return nil
}

// ClearLeaseSide removes the lazy LeaseSide entry for h.
func (s *Store) ClearLeaseSide(h QueueHandle) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.lease.del(slot)
	s.refreshSideFlag(slot, d)
	return nil
}

// GetParkSide returns the lazy ParkSide entry for h, if set.
func (s *Store) GetParkSide(h QueueHandle) (ParkSide, bool) {
	slot, d, err := s.resolveSlot(h)
	if err != nil || d.flags&flagHasSideData == 0 {
		return ParkSide{}, false
	}
	return s.sides.park.get(slot)
}

// SetParkSide attaches or updates the lazy ParkSide entry for h.
func (s *Store) SetParkSide(h QueueHandle, v ParkSide) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.park.set(slot, v)
	d.flags |= flagHasSideData
	return nil
}

// ClearParkSide removes the lazy ParkSide entry for h.
func (s *Store) ClearParkSide(h QueueHandle) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.park.del(slot)
	s.refreshSideFlag(slot, d)
	return nil
}

// GetTelemetrySide returns the lazy TelemetrySide entry for h, if set.
func (s *Store) GetTelemetrySide(h QueueHandle) (TelemetrySide, bool) {
	slot, d, err := s.resolveSlot(h)
	if err != nil || d.flags&flagHasSideData == 0 {
		return TelemetrySide{}, false
	}
	return s.sides.telemetry.get(slot)
}

// SetTelemetrySide attaches or updates the lazy TelemetrySide entry for h.
func (s *Store) SetTelemetrySide(h QueueHandle, v TelemetrySide) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.telemetry.set(slot, v)
	d.flags |= flagHasSideData
	return nil
}

// ClearTelemetrySide removes the lazy TelemetrySide entry for h.
func (s *Store) ClearTelemetrySide(h QueueHandle) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.telemetry.del(slot)
	s.refreshSideFlag(slot, d)
	return nil
}

// GetSketchSide returns the lazy SketchSide entry for h, if set.
func (s *Store) GetSketchSide(h QueueHandle) (SketchSide, bool) {
	slot, d, err := s.resolveSlot(h)
	if err != nil || d.flags&flagHasSideData == 0 {
		return SketchSide{}, false
	}
	return s.sides.sketch.get(slot)
}

// SetSketchSide attaches or updates the lazy pointer-free SketchSide entry for h.
func (s *Store) SetSketchSide(h QueueHandle, v SketchSide) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.sketch.set(slot, v)
	d.flags |= flagHasSideData
	return nil
}

// ClearSketchSide removes the lazy SketchSide entry for h.
func (s *Store) ClearSketchSide(h QueueHandle) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.sketch.del(slot)
	s.refreshSideFlag(slot, d)
	return nil
}

func (s *Store) resolveSlot(h QueueHandle) (uint32, *Descriptor, error) {
	slot, ok := h.Slot()
	if !ok {
		return 0, nil, ErrInvalidHandle
	}
	d := s.descPtr(slot)
	if d == nil || d.queueID == 0 || d.gen != h.Gen() {
		return 0, nil, ErrInvalidHandle
	}
	return slot, d, nil
}

func (s *Store) refreshSideFlag(slot uint32, d *Descriptor) {
	if !s.sides.hasAny(slot) {
		d.flags &^= flagHasSideData
	}
}

// Descriptor page management (64-slot 8 KiB noscan pages with FIFO free-slot ring).

func (s *Store) descPtr(slot uint32) *Descriptor {
	pageIdx := int(slot / descPageSize)
	if pageIdx >= len(s.pages) {
		return nil
	}
	pg := s.pages[pageIdx]
	if pg == nil {
		return nil
	}
	return &pg[slot%descPageSize]
}

func initDescPageMeta(m *descPageMeta, baseGen uint64) {
	for i := 0; i < descPageSize; i++ {
		m.freeRing[i] = uint8(i)
	}
	m.baseGen = baseGen
	m.ringHead = 0
	m.ringCount = descPageSize
	m.used = 0
	m.prev = -1
	m.next = -1
}

func (s *Store) allocDescSlot() (uint32, *Descriptor) {
	var pageIdx int32
	if s.partialHead != -1 {
		pageIdx = s.partialHead
	} else if s.idleHead != -1 {
		pageIdx = s.idleHead
		s.unlinkDescIdle(pageIdx)
		s.idlePages--
		s.linkDescPartial(pageIdx)
	} else if s.nilHead != -1 {
		pageIdx = s.nilHead
		s.unlinkDescNil(pageIdx)
		s.pages[pageIdx] = new(descPage)
		s.livePages++
		initDescPageMeta(&s.meta[pageIdx], s.minNewPageGen)
		s.linkDescPartial(pageIdx)
	} else {
		pageIdx = int32(len(s.pages))
		s.pages = append(s.pages, new(descPage))
		s.livePages++
		var m descPageMeta
		initDescPageMeta(&m, s.minNewPageGen)
		s.meta = append(s.meta, m)
		s.linkDescPartial(pageIdx)
	}
	return s.allocDescSlotOnPage(pageIdx)
}

func (s *Store) allocDescSlotOnPage(pageIdx int32) (uint32, *Descriptor) {
	m := &s.meta[pageIdx]
	assertInvariant(m.ringCount > 0, "allocDescSlotOnPage: free ring empty")
	off := uint32(m.freeRing[m.ringHead])
	m.ringHead = (m.ringHead + 1) & (descPageSize - 1)
	m.ringCount--
	m.used++
	if m.used == descPageSize {
		s.unlinkDescPartial(pageIdx)
		m.state = pageStateFull
	}

	d := &s.pages[pageIdx][off]
	if d.gen == 0 {
		d.gen = gen32(m.baseGen)
		s.noteGen64(m.baseGen)
	} else {
		s.noteGen64(pageSlotGen64(m.baseGen, d.gen))
	}
	return uint32(pageIdx)*descPageSize + off, d
}

func (s *Store) freeDescSlot(slot uint32) {
	pageIdx := int32(slot / descPageSize)
	off := uint8(slot % descPageSize)
	m := &s.meta[pageIdx]
	tail := (m.ringHead + m.ringCount) & (descPageSize - 1)
	m.freeRing[tail] = off
	m.ringCount++
	m.used--
	if m.state == pageStateFull {
		s.linkDescPartial(pageIdx)
	}
	if m.used == 0 {
		s.unlinkDescPartial(pageIdx)
		if s.idlePages < s.idleReserve {
			s.linkDescIdle(pageIdx)
			s.idlePages++
		} else {
			s.pages[pageIdx] = nil
			s.livePages--
			s.minNewPageGen = s.maxGenIssued + 1
			s.linkDescNil(pageIdx)
			s.trimTrailingDescNil()
		}
	}
}

func (s *Store) trimTrailingDescNil() {
	for n := len(s.pages); n > 0 && s.pages[n-1] == nil; n = len(s.pages) {
		idx := int32(n - 1)
		s.unlinkDescNil(idx)
		s.pages = s.pages[:n-1]
		s.meta = s.meta[:n-1]
	}
	if len(s.pages) == 0 {
		s.pages = nil
		s.meta = nil
		return
	}
	if cap(s.pages) >= 64 && len(s.pages)*4 <= cap(s.pages) {
		newPages := make([]*descPage, len(s.pages))
		copy(newPages, s.pages)
		s.pages = newPages

		newMeta := make([]descPageMeta, len(s.meta))
		copy(newMeta, s.meta)
		s.meta = newMeta
	}
}

func (s *Store) linkDescPartial(idx int32) {
	m := &s.meta[idx]
	m.prev = -1
	m.next = s.partialHead
	m.state = pageStatePartial
	if s.partialHead != -1 {
		s.meta[s.partialHead].prev = idx
	}
	s.partialHead = idx
}

func (s *Store) unlinkDescPartial(idx int32) {
	m := &s.meta[idx]
	if m.prev != -1 {
		s.meta[m.prev].next = m.next
	} else {
		s.partialHead = m.next
	}
	if m.next != -1 {
		s.meta[m.next].prev = m.prev
	}
	m.prev = -1
	m.next = -1
}

func (s *Store) linkDescIdle(idx int32) {
	m := &s.meta[idx]
	m.prev = -1
	m.next = s.idleHead
	m.state = pageStateIdle
	if s.idleHead != -1 {
		s.meta[s.idleHead].prev = idx
	}
	s.idleHead = idx
}

func (s *Store) unlinkDescIdle(idx int32) {
	m := &s.meta[idx]
	if m.prev != -1 {
		s.meta[m.prev].next = m.next
	} else {
		s.idleHead = m.next
	}
	if m.next != -1 {
		s.meta[m.next].prev = m.prev
	}
	m.prev = -1
	m.next = -1
}

func (s *Store) linkDescNil(idx int32) {
	m := &s.meta[idx]
	m.prev = -1
	m.next = s.nilHead
	m.state = pageStateNil
	if s.nilHead != -1 {
		s.meta[s.nilHead].prev = idx
	}
	s.nilHead = idx
}

func (s *Store) unlinkDescNil(idx int32) {
	m := &s.meta[idx]
	if m.prev != -1 {
		s.meta[m.prev].next = m.next
	} else {
		s.nilHead = m.next
	}
	if m.next != -1 {
		s.meta[m.next].prev = m.prev
	}
	m.prev = -1
	m.next = -1
}

// gen32 maps a positive monotonic uint64 generation into [1..0xFFFFFFFF],
// skipping 0 so every valid QueueHandle has a non-zero generation.
func gen32(g64 uint64) uint32 {
	if g64 == 0 {
		return 1
	}
	return uint32((g64-1)%gen32Modulus) + 1
}

func nextGen32(g uint32) uint32 {
	g++
	if g == 0 {
		g = 1
	}
	return g
}

// pageSlotGen64 reconstructs the monotonic uint64 generation of a slot on a
// page allocated at baseGen.
func pageSlotGen64(baseGen uint64, slotGen uint32) uint64 {
	base32 := gen32(baseGen)
	var dist uint64
	if slotGen >= base32 {
		dist = uint64(slotGen - base32)
	} else {
		dist = uint64(uint32(gen32Modulus)-base32) + uint64(slotGen)
	}
	return baseGen + dist
}

func (s *Store) noteGen64(g64 uint64) {
	if g64 > s.maxGenIssued {
		s.maxGenIssued = g64
	}
}
