package desc

import (
	"math/bits"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// descPageSize is chosen so sizeof(descPage) = 1024 * 128B = 131,072B
	// (exact 128 KiB = 16 * 8 KiB spans, zero internal Go span fragmentation).
	descPageSize  = 1024
	descMaskWords = descPageSize / 64

	// gen32Modulus is the count of non-zero uint32 generation values [1..2^32-1].
	gen32Modulus uint64 = 0xFFFFFFFF
)

// descPage is a fixed-size, non-relocating, pointer-free page of 1024 Descriptors.
type descPage [descPageSize]Descriptor

type descPageMeta struct {
	freeMask [descMaskWords]uint64
	baseGen  uint64
	prev     int32
	next     int32
	used     uint16
	state    pageListState
}

// StoreStats reports exact accounted memory and live object counts for Store.
type StoreStats struct {
	Queues           uint32
	DescPages        uint32
	DescPageBytes    int64
	SmallChunks      uint32
	SmallPages       uint32
	SmallPageBytes   int64
	DeepPages        uint32
	DeepPageBytes    int64
	PtrIndexBytes    int64
	IDIndexBytes     int64
	Scopes           uint32
	ScopePages       uint32
	ScopePageBytes   int64
	ScopeIndexBytes  int64
	SideTableEntries uint32
	SideTableBytes   int64
}

// TotalAccountedBytes returns the sum of all explicitly accounted memory pools.
func (s StoreStats) TotalAccountedBytes() int64 {
	return s.DescPageBytes +
		s.SmallPageBytes +
		s.DeepPageBytes +
		s.PtrIndexBytes +
		s.IDIndexBytes +
		s.ScopePageBytes +
		s.ScopeIndexBytes +
		s.SideTableBytes
}

// Store owns fixed-size non-relocating Descriptor pages, interned ScopePaths,
// pointer-free lookup indices, depth-adaptive item pages, an intrusive
// slot-index LRU, and lazy side-tables.
//
// Store is not safe for concurrent use without external synchronization.
type Store struct {
	pages       []*descPage
	meta        []descPageMeta
	partialHead int32
	nilHead     int32
	liveCount   uint32
	livePages   uint32

	// Monotonic uint64 generation watermarks prevent ABA handle collisions even
	// after an empty descriptor page is released and later reallocated, without
	// any signed modular wraparound comparison.
	maxGenIssued  uint64
	minNewPageGen uint64

	scopes   scopeTable
	ptrIndex slotIndex
	idIndex  slotIndex

	small smallChunkPool
	deep  deepPagePool
	sides sideTables

	// Intrusive pointer-free LRU storing 1-based slot+1 indices (0 = empty).
	lruHead uint32
	lruTail uint32
	lruLen  uint32
}

// NewStore creates an empty descriptor Store with zero heap allocations.
func NewStore() *Store {
	return &Store{
		partialHead:   -1,
		nilHead:       -1,
		minNewPageGen: 1,
		scopes:        newScopeTable(),
		small:         newSmallChunkPool(),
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
	return StoreStats{
		Queues:           s.liveCount,
		DescPages:        s.livePages,
		DescPageBytes:    descBytes,
		SmallChunks:      s.small.liveChunks,
		SmallPages:       s.small.livePages,
		SmallPageBytes:   s.small.bytes(),
		DeepPages:        s.deep.livePages,
		DeepPageBytes:    s.deep.bytes(),
		PtrIndexBytes:    s.ptrIndex.bytes(),
		IDIndexBytes:     s.idIndex.bytes(),
		Scopes:           s.scopes.len(),
		ScopePages:       s.scopes.livePages,
		ScopePageBytes:   s.scopes.pageBytes(),
		ScopeIndexBytes:  s.scopes.indexBytes(),
		SideTableEntries: s.sides.entries(),
		SideTableBytes:   s.sides.approxBytes(),
	}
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
		return d != nil && d.QueueID == queueID
	}); exists {
		return InvalidHandle, nil, ErrDuplicateQueueID
	}

	if existingScope, ok := s.scopes.lookup(ptr.Scope); ok {
		ptrHash := hashPtrParts(existingScope, ptr.BucketVer, ptr.BucketID, ptr.KeyHash)
		if _, exists := s.ptrIndex.lookup(ptrHash, func(slot uint32) bool {
			d := s.descPtr(slot)
			return d != nil &&
				d.QueueID != 0 &&
				d.ScopeHandle == existingScope &&
				d.BucketVer == ptr.BucketVer &&
				d.BucketID == ptr.BucketID &&
				d.KeyHash == ptr.KeyHash
		}); exists {
			return InvalidHandle, nil, ErrDuplicatePointer
		}
	}

	scopeHandle := s.scopes.intern(ptr.Scope)
	ptrHash := hashPtrParts(scopeHandle, ptr.BucketVer, ptr.BucketID, ptr.KeyHash)

	slot, d := s.allocDescSlot()
	gen := d.Gen
	*d = Descriptor{
		QueueID:          queueID,
		BucketID:         ptr.BucketID,
		KeyHash:          ptr.KeyHash,
		ColdWheelMinAtMS: EmptyWatermarkMS,
		ScopeHandle:      scopeHandle,
		BucketVer:        ptr.BucketVer,
		Gen:              gen,
		State:            StateEmpty,
	}

	s.ptrIndex.insert(ptrHash, slot)
	s.idIndex.insert(idHash, slot)
	s.liveCount++

	return makeHandle(slot, gen), d, nil
}

// Resolve validates h against the slot's live status and 32-bit generation.
// Returns (nil, false) on zero, out-of-range, freed, or stale handles.
func (s *Store) Resolve(h QueueHandle) (*Descriptor, bool) {
	slot, ok := h.Slot()
	if !ok {
		return nil, false
	}
	d := s.descPtr(slot)
	if d == nil || d.QueueID == 0 || d.Gen != h.Gen() {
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
			d.QueueID != 0 &&
			d.ScopeHandle == scopeHandle &&
			d.BucketVer == ptr.BucketVer &&
			d.BucketID == ptr.BucketID &&
			d.KeyHash == ptr.KeyHash
	})
	if !found {
		return InvalidHandle, nil, false
	}
	d := s.descPtr(slot)
	return makeHandle(slot, d.Gen), d, true
}

// LookupByID resolves a durable QueueID to its live QueueHandle and Descriptor.
func (s *Store) LookupByID(queueID uint64) (QueueHandle, *Descriptor, bool) {
	if queueID == 0 {
		return InvalidHandle, nil, false
	}
	idHash := hashQueueID(queueID)
	slot, found := s.idIndex.lookup(idHash, func(slot uint32) bool {
		d := s.descPtr(slot)
		return d != nil && d.QueueID == queueID
	})
	if !found {
		return InvalidHandle, nil, false
	}
	d := s.descPtr(slot)
	return makeHandle(slot, d.Gen), d, true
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
	if d == nil || d.QueueID == 0 {
		return queue.PointerKey{}, false
	}
	scope, ok := s.scopes.get(d.ScopeHandle)
	if !ok {
		return queue.PointerKey{}, false
	}
	return queue.PointerKey{
		Scope:     scope,
		BucketVer: d.BucketVer,
		BucketID:  d.BucketID,
		KeyHash:   d.KeyHash,
	}, true
}

// Release frees the Descriptor slot, indices, interned scope reference, LRU
// links, and any lazy side-table entries for h.
//
// Release fails closed with ErrQueueNotEmpty if HotLen > 0, ColdCount > 0,
// ColdWheelCount > 0, L0Count > 0, InProgCount > 0, ProvisionalCount > 0, or
// EvictPinCount > 0.
func (s *Store) Release(h QueueHandle) error {
	slot, ok := h.Slot()
	if !ok {
		return ErrInvalidHandle
	}
	d := s.descPtr(slot)
	if d == nil || d.QueueID == 0 || d.Gen != h.Gen() {
		return ErrInvalidHandle
	}
	if !d.CanRelease() {
		return ErrQueueNotEmpty
	}

	if d.Flags&flagLRULinked != 0 {
		s.unlinkLRUSlot(d)
	}
	if d.Flags&flagHasSideData != 0 {
		s.sides.deleteAll(slot)
	}

	ptrHash := hashPtrParts(d.ScopeHandle, d.BucketVer, d.BucketID, d.KeyHash)
	idHash := hashQueueID(d.QueueID)
	s.ptrIndex.delete(ptrHash, slot)
	s.idIndex.delete(idHash, slot)
	s.scopes.release(d.ScopeHandle)

	pageIdx := slot / descPageSize
	nextG32 := nextGen32(d.Gen)
	slotNextG64 := pageSlotGen64(s.meta[pageIdx].baseGen, nextG32)
	s.noteGen64(slotNextG64)
	*d = Descriptor{Gen: nextG32}

	s.liveCount--
	s.freeDescSlot(slot)
	return nil
}

// PushHot inserts item into the queue's hot storage in non-decreasing AtMS
// order with FIFO tie-breaking for equal AtMS, automatically transitioning
// Empty/ColdOnly -> Singleton -> Small -> Deep.
func (s *Store) PushHot(h QueueHandle, item ItemRef) error {
	slot, ok := h.Slot()
	if !ok {
		return ErrInvalidHandle
	}
	d := s.descPtr(slot)
	if d == nil || d.QueueID == 0 || d.Gen != h.Gen() {
		return ErrInvalidHandle
	}

	switch d.State {
	case StateEmpty:
		d.Inline = encodeSingleton(item)
		d.State = StateSingleton

	case StateColdOnly:
		// Preserve ColdMinAtMS / ColdHeadSeq lazily while hot items are present.
		s.sides.coldMeta.set(slot, coldMetaSide{
			minAtMS: int64(d.Inline[0]),
			headSeq: d.Inline[1],
		})
		d.Flags |= flagHasSideData
		d.Inline = encodeSingleton(item)
		d.State = StateSingleton

	case StateSingleton:
		existing := decodeSingleton(d.Inline)
		pageIdx, slotIdx, chunk := s.small.alloc()
		if item.AtMS < existing.AtMS {
			chunk[0] = item
			chunk[1] = existing
		} else {
			chunk[0] = existing
			chunk[1] = item
		}
		d.Inline = encodeSmall(chunk[0].AtMS, pageIdx, slotIdx, 0, 2)
		d.State = StateSmall

	case StateSmall:
		_, pageIdx, slotIdx, head, length := decodeSmall(d.Inline)
		chunk := s.small.get(pageIdx, slotIdx)
		if length < smallChunkCap {
			newHead, newLen, minAtMS := smallChunkInsert(chunk, head, length, item)
			d.Inline = encodeSmall(minAtMS, pageIdx, slotIdx, newHead, newLen)
		} else {
			// Promote StateSmall (16) -> StateDeep (17).
			dpID, dp := s.deep.alloc()
			const mask = smallChunkCap - 1
			for k := uint16(0); k < length; k++ {
				dp.items[k] = chunk[(head+k)&mask]
			}
			dp.head = 0
			dp.count = length
			s.small.free(pageIdx, slotIdx)

			dp.insertSorted(item)
			d.Inline = encodeDeep(dp.first().AtMS, dpID, dpID, uint32(length)+1, dp.head, dp.tailOff())
			d.State = StateDeep
		}

	case StateDeep:
		_, headPage, tailPage, totalLen, _, _ := decodeDeep(d.Inline)
		newHead, newTail, minAtMS, headOff, tailOff := s.deep.insertItem(headPage, tailPage, item)
		d.Inline = encodeDeep(minAtMS, newHead, newTail, totalLen+1, headOff, tailOff)
	}

	return nil
}

// PeekHot returns the minimum-AtMS (FIFO tie-broken) hot item without removing it.
func (s *Store) PeekHot(h QueueHandle) (ItemRef, bool) {
	d, ok := s.Resolve(h)
	if !ok {
		return ItemRef{}, false
	}
	switch d.State {
	case StateSingleton:
		return decodeSingleton(d.Inline), true
	case StateSmall:
		_, pageIdx, slotIdx, head, _ := decodeSmall(d.Inline)
		return s.small.get(pageIdx, slotIdx)[head], true
	case StateDeep:
		_, headPage, _, _, headOff, _ := decodeDeep(d.Inline)
		return s.deep.get(headPage).items[headOff], true
	default:
		return ItemRef{}, false
	}
}

// PopHot removes and returns the minimum-AtMS (FIFO tie-broken) hot item,
// automatically demoting Deep -> Small -> Singleton -> ColdOnly/Empty and
// releasing empty item pages.
func (s *Store) PopHot(h QueueHandle) (ItemRef, bool) {
	slot, ok := h.Slot()
	if !ok {
		return ItemRef{}, false
	}
	d := s.descPtr(slot)
	if d == nil || d.QueueID == 0 || d.Gen != h.Gen() {
		return ItemRef{}, false
	}

	switch d.State {
	case StateSingleton:
		out := decodeSingleton(d.Inline)
		if d.ColdCount > 0 {
			cm, _ := s.sides.coldMeta.get(slot)
			s.sides.coldMeta.del(slot)
			s.refreshSideFlag(slot, d)
			d.Inline = encodeColdOnly(cm.minAtMS, cm.headSeq)
			d.State = StateColdOnly
		} else {
			if d.Flags&flagHasSideData != 0 {
				s.sides.coldMeta.del(slot)
				s.refreshSideFlag(slot, d)
			}
			d.Inline = [3]uint64{}
			d.State = StateEmpty
		}
		return out, true

	case StateSmall:
		_, pageIdx, slotIdx, head, length := decodeSmall(d.Inline)
		chunk := s.small.get(pageIdx, slotIdx)
		out := chunk[head]
		chunk[head] = ItemRef{}
		head = (head + 1) & (smallChunkCap - 1)
		length--
		if length == 1 {
			rem := chunk[head]
			s.small.free(pageIdx, slotIdx)
			d.Inline = encodeSingleton(rem)
			d.State = StateSingleton
		} else {
			d.Inline = encodeSmall(chunk[head].AtMS, pageIdx, slotIdx, head, length)
		}
		return out, true

	case StateDeep:
		_, headPage, tailPage, totalLen, _, _ := decodeDeep(d.Inline)
		hp := s.deep.get(headPage)
		out := hp.items[hp.head]
		hp.items[hp.head] = ItemRef{}
		hp.head = uint16((int(hp.head) + 1) % deepPageCap)
		hp.count--
		totalLen--

		if hp.count == 0 {
			nextID := hp.nextPage
			s.deep.free(headPage)
			headPage = nextID
			if headPage != 0 {
				s.deep.get(headPage).prevPage = 0
			} else {
				tailPage = 0
			}
		}

		if totalLen == smallChunkCap {
			// Demote StateDeep -> StateSmall and free all remaining deep pages.
			pageIdx, slotIdx, chunk := s.small.alloc()
			written := 0
			for curID := headPage; curID != 0; {
				cur := s.deep.get(curID)
				nextID := cur.nextPage
				for k := 0; k < int(cur.count); k++ {
					chunk[written] = cur.at(k)
					written++
				}
				s.deep.free(curID)
				curID = nextID
			}
			d.Inline = encodeSmall(chunk[0].AtMS, pageIdx, slotIdx, 0, smallChunkCap)
			d.State = StateSmall
		} else {
			hp = s.deep.get(headPage)
			tp := s.deep.get(tailPage)
			d.Inline = encodeDeep(hp.first().AtMS, headPage, tailPage, totalLen, hp.head, tp.tailOff())
		}
		return out, true

	default:
		return ItemRef{}, false
	}
}

// SetColdState updates ColdCount, ColdMinAtMS, and ColdHeadSeq for h,
// transitioning between StateEmpty and StateColdOnly when HotLen == 0.
func (s *Store) SetColdState(h QueueHandle, coldCount uint32, coldMinAtMS int64, coldHeadSeq uint64) error {
	slot, ok := h.Slot()
	if !ok {
		return ErrInvalidHandle
	}
	d := s.descPtr(slot)
	if d == nil || d.QueueID == 0 || d.Gen != h.Gen() {
		return ErrInvalidHandle
	}

	d.ColdCount = coldCount
	if d.HotLen() == 0 {
		if coldCount > 0 {
			d.Inline = encodeColdOnly(coldMinAtMS, coldHeadSeq)
			d.State = StateColdOnly
		} else {
			d.Inline = [3]uint64{}
			d.State = StateEmpty
		}
		s.sides.coldMeta.del(slot)
		s.refreshSideFlag(slot, d)
		return nil
	}

	if coldCount > 0 {
		s.sides.coldMeta.set(slot, coldMetaSide{minAtMS: coldMinAtMS, headSeq: coldHeadSeq})
		d.Flags |= flagHasSideData
	} else {
		s.sides.coldMeta.del(slot)
		s.refreshSideFlag(slot, d)
	}
	return nil
}

// ColdMeta returns (coldMinAtMS, coldHeadSeq, true) when cold metadata is
// present (in StateColdOnly or lazily recorded via SetColdState while hot).
// Returns (0, 0, false) if ColdCount == 0 or no cold metadata was recorded.
func (s *Store) ColdMeta(h QueueHandle) (int64, uint64, bool) {
	slot, ok := h.Slot()
	if !ok {
		return 0, 0, false
	}
	d := s.descPtr(slot)
	if d == nil || d.QueueID == 0 || d.Gen != h.Gen() || d.ColdCount == 0 {
		return 0, 0, false
	}
	if d.State == StateColdOnly {
		return int64(d.Inline[0]), d.Inline[1], true
	}
	cm, found := s.sides.coldMeta.get(slot)
	if !found {
		return 0, 0, false
	}
	return cm.minAtMS, cm.headSeq, true
}

// Intrusive slot-index LRU (zero Go pointers, O(1) touch/unlink/evict).

// LRULen returns the number of descriptors currently linked in the LRU list.
func (s *Store) LRULen() uint32 {
	return s.lruLen
}

// TouchLRU moves h to the most-recently-used head of the intrusive LRU list.
func (s *Store) TouchLRU(h QueueHandle) bool {
	slot, ok := h.Slot()
	if !ok {
		return false
	}
	d := s.descPtr(slot)
	if d == nil || d.QueueID == 0 || d.Gen != h.Gen() {
		return false
	}
	id := slot + 1
	if d.Flags&flagLRULinked != 0 {
		if s.lruHead == id {
			return true
		}
		s.unlinkLRUSlot(d)
	}
	d.LRUPrev = 0
	d.LRUNext = s.lruHead
	if s.lruHead != 0 {
		s.descPtr(s.lruHead - 1).LRUPrev = id
	} else {
		s.lruTail = id
	}
	s.lruHead = id
	d.Flags |= flagLRULinked
	s.lruLen++
	return true
}

// UnlinkLRU removes h from the intrusive LRU list if linked.
func (s *Store) UnlinkLRU(h QueueHandle) bool {
	slot, ok := h.Slot()
	if !ok {
		return false
	}
	d := s.descPtr(slot)
	if d == nil || d.QueueID == 0 || d.Gen != h.Gen() || d.Flags&flagLRULinked == 0 {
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
	return makeHandle(slot, d.Gen), d, true
}

// PeekLRUHead returns the most-recently-used descriptor handle.
func (s *Store) PeekLRUHead() (QueueHandle, *Descriptor, bool) {
	if s.lruHead == 0 {
		return InvalidHandle, nil, false
	}
	slot := s.lruHead - 1
	d := s.descPtr(slot)
	return makeHandle(slot, d.Gen), d, true
}

func (s *Store) unlinkLRUSlot(d *Descriptor) {
	if d.LRUPrev != 0 {
		s.descPtr(d.LRUPrev - 1).LRUNext = d.LRUNext
	} else {
		s.lruHead = d.LRUNext
	}
	if d.LRUNext != 0 {
		s.descPtr(d.LRUNext - 1).LRUPrev = d.LRUPrev
	} else {
		s.lruTail = d.LRUPrev
	}
	d.LRUPrev = 0
	d.LRUNext = 0
	d.Flags &^= flagLRULinked
	s.lruLen--
}

// Lazy side-table accessors.

func (s *Store) GetLeaseSide(h QueueHandle) (LeaseSide, bool) {
	slot, ok := h.Slot()
	if !ok {
		return LeaseSide{}, false
	}
	d := s.descPtr(slot)
	if d == nil || d.QueueID == 0 || d.Gen != h.Gen() || d.Flags&flagHasSideData == 0 {
		return LeaseSide{}, false
	}
	return s.sides.lease.get(slot)
}

func (s *Store) SetLeaseSide(h QueueHandle, v LeaseSide) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.lease.set(slot, v)
	d.Flags |= flagHasSideData
	return nil
}

func (s *Store) ClearLeaseSide(h QueueHandle) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.lease.del(slot)
	s.refreshSideFlag(slot, d)
	return nil
}

func (s *Store) GetParkSide(h QueueHandle) (ParkSide, bool) {
	slot, ok := h.Slot()
	if !ok {
		return ParkSide{}, false
	}
	d := s.descPtr(slot)
	if d == nil || d.QueueID == 0 || d.Gen != h.Gen() || d.Flags&flagHasSideData == 0 {
		return ParkSide{}, false
	}
	return s.sides.park.get(slot)
}

func (s *Store) SetParkSide(h QueueHandle, v ParkSide) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.park.set(slot, v)
	d.Flags |= flagHasSideData
	return nil
}

func (s *Store) ClearParkSide(h QueueHandle) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.park.del(slot)
	s.refreshSideFlag(slot, d)
	return nil
}

func (s *Store) GetTelemetrySide(h QueueHandle) (TelemetrySide, bool) {
	slot, ok := h.Slot()
	if !ok {
		return TelemetrySide{}, false
	}
	d := s.descPtr(slot)
	if d == nil || d.QueueID == 0 || d.Gen != h.Gen() || d.Flags&flagHasSideData == 0 {
		return TelemetrySide{}, false
	}
	return s.sides.telemetry.get(slot)
}

func (s *Store) SetTelemetrySide(h QueueHandle, v TelemetrySide) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.telemetry.set(slot, v)
	d.Flags |= flagHasSideData
	return nil
}

func (s *Store) ClearTelemetrySide(h QueueHandle) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.telemetry.del(slot)
	s.refreshSideFlag(slot, d)
	return nil
}

func (s *Store) GetSketchSide(h QueueHandle) (SketchSide, bool) {
	slot, ok := h.Slot()
	if !ok {
		return SketchSide{}, false
	}
	d := s.descPtr(slot)
	if d == nil || d.QueueID == 0 || d.Gen != h.Gen() || d.Flags&flagHasSideData == 0 {
		return SketchSide{}, false
	}
	return s.sides.sketch.get(slot)
}

func (s *Store) SetSketchSide(h QueueHandle, v SketchSide) error {
	slot, d, err := s.resolveSlot(h)
	if err != nil {
		return err
	}
	s.sides.sketch.set(slot, v)
	d.Flags |= flagHasSideData
	return nil
}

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
	if d == nil || d.QueueID == 0 || d.Gen != h.Gen() {
		return 0, nil, ErrInvalidHandle
	}
	return slot, d, nil
}

func (s *Store) refreshSideFlag(slot uint32, d *Descriptor) {
	if !s.sides.hasAny(slot) {
		d.Flags &^= flagHasSideData
	}
}

// Descriptor page management (non-relocating fixed-size noscan pages).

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

func (s *Store) allocDescSlot() (uint32, *Descriptor) {
	var pageIdx int32
	if s.partialHead != -1 {
		pageIdx = s.partialHead
	} else if s.nilHead != -1 {
		pageIdx = s.nilHead
		s.unlinkDescNil(pageIdx)
		s.pages[pageIdx] = new(descPage)
		s.livePages++
		m := &s.meta[pageIdx]
		for i := range m.freeMask {
			m.freeMask[i] = ^uint64(0)
		}
		m.baseGen = s.minNewPageGen
		m.used = 0
		s.linkDescPartial(pageIdx)
	} else {
		pageIdx = int32(len(s.pages))
		s.pages = append(s.pages, new(descPage))
		s.livePages++
		var m descPageMeta
		for i := range m.freeMask {
			m.freeMask[i] = ^uint64(0)
		}
		m.baseGen = s.minNewPageGen
		m.prev = -1
		m.next = -1
		s.meta = append(s.meta, m)
		s.linkDescPartial(pageIdx)
	}

	m := &s.meta[pageIdx]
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
	if m.used == descPageSize {
		s.unlinkDescPartial(pageIdx)
		m.state = pageStateFull
	}

	d := &s.pages[pageIdx][off]
	if d.Gen == 0 {
		d.Gen = gen32(m.baseGen)
		s.noteGen64(m.baseGen)
	} else {
		s.noteGen64(pageSlotGen64(m.baseGen, d.Gen))
	}
	return uint32(pageIdx)*descPageSize + off, d
}

func (s *Store) freeDescSlot(slot uint32) {
	pageIdx := int32(slot / descPageSize)
	off := slot % descPageSize
	m := &s.meta[pageIdx]
	m.freeMask[off/64] |= uint64(1) << (off % 64)
	m.used--
	if m.state == pageStateFull {
		s.linkDescPartial(pageIdx)
	}
	if m.used == 0 {
		s.unlinkDescPartial(pageIdx)
		s.pages[pageIdx] = nil
		s.livePages--
		s.minNewPageGen = s.maxGenIssued + 1
		s.linkDescNil(pageIdx)
		s.trimTrailingDescNil()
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
