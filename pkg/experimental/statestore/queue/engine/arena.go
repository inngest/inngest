package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// arenaSlabSize is the fixed 4 MiB mmap granularity of the off-heap slab pool.
	arenaSlabSize = 4 << 20

	// arenaNumClasses is the number of size-classed off-heap slab pools:
	// 4 KiB, 16 KiB, 64 KiB, 256 KiB.
	arenaNumClasses = 4

	// arenaJumboClass identifies an exact page-rounded off-heap mmap allocation
	// larger than 256 KiB (up to MaxItemPayloadBytes + item header).
	arenaJumboClass = arenaNumClasses

	// InvalidArenaHandle is the zero sentinel ArenaHandle.
	InvalidArenaHandle ArenaHandle = 0

	// Handle bit layout (64 bits):
	//   [classPlus1:4][slabIdx:20][chunkIdx:10][tag:30]
	// classPlus1 in [1..5], ensuring every valid handle is non-zero.
	arenaTagBits   = 30
	arenaChunkBits = 10
	arenaSlabBits  = 20

	arenaTagMask   = (uint64(1) << arenaTagBits) - 1
	arenaChunkMask = (uint64(1) << arenaChunkBits) - 1
	arenaSlabMask  = (uint64(1) << arenaSlabBits) - 1
	arenaClassMask = uint64(0xF)

	arenaChunkShift = arenaTagBits
	arenaSlabShift  = arenaTagBits + arenaChunkBits
	arenaClassShift = arenaTagBits + arenaChunkBits + arenaSlabBits

	arenaChunkAllocBit uint32 = 1 << 31
	arenaChunkTagMask  uint32 = (uint32(1) << arenaTagBits) - 1

	// packedItemHeaderLen is the header stored at the front of an arena chunk:
	// [itemIDLen:2][ckLen:4][payloadLen:4] = 10 bytes.
	packedItemHeaderLen = 2 + 4 + 4
)

var (
	// arenaClassSizes defines the 4 off-heap chunk size classes.
	arenaClassSizes = [arenaNumClasses]int{
		4 << 10,   // Class 0: 4 KiB   (1024 chunks / 4 MiB slab)
		16 << 10,  // Class 1: 16 KiB  (256 chunks / 4 MiB slab)
		64 << 10,  // Class 2: 64 KiB  (64 chunks / 4 MiB slab)
		256 << 10, // Class 3: 256 KiB (16 chunks / 4 MiB slab)
	}

	arenaChunksPerSlab = [arenaNumClasses]uint16{
		1024,
		256,
		64,
		16,
	}

	errArenaInvalidHandle = errors.New("statestore/queue: invalid or stale arena handle")
	errArenaTooLarge      = errors.New("statestore/queue: item exceeds arena maximum size")
	errArenaClosed        = errors.New("statestore/queue: arena closed")
	errArenaOutOfMemory   = queue.ErrArenaFull
)

// ArenaHandle is a pointer-free 64-bit tagged handle referencing an off-heap
// chunk in an Arena. Zero is InvalidArenaHandle.
type ArenaHandle uint64

func encodeArenaHandle(class int, slabIdx uint32, chunkIdx uint16, tag uint32) ArenaHandle {
	return ArenaHandle(
		(uint64(class+1)&arenaClassMask)<<arenaClassShift |
			(uint64(slabIdx)&arenaSlabMask)<<arenaSlabShift |
			(uint64(chunkIdx)&arenaChunkMask)<<arenaChunkShift |
			(uint64(tag) & arenaTagMask),
	)
}

func decodeArenaHandle(h ArenaHandle) (class int, slabIdx uint32, chunkIdx uint16, tag uint32, ok bool) {
	if h == InvalidArenaHandle {
		return 0, 0, 0, 0, false
	}
	v := uint64(h)
	cp1 := int((v >> arenaClassShift) & arenaClassMask)
	if cp1 < 1 || cp1 > arenaJumboClass+1 {
		return 0, 0, 0, 0, false
	}
	class = cp1 - 1
	slabIdx = uint32((v >> arenaSlabShift) & arenaSlabMask)
	chunkIdx = uint16((v >> arenaChunkShift) & arenaChunkMask)
	tag = uint32(v & arenaTagMask)
	return class, slabIdx, chunkIdx, tag, tag != 0
}

func arenaClassForSize(size int) int {
	for i, sz := range arenaClassSizes {
		if size <= sz {
			return i
		}
	}
	return arenaJumboClass
}

type arenaSlab struct {
	class    int
	data     []byte // 4 MiB anonymous mmap (zero Go GC pointers)
	meta     []uint32
	freeList []uint16
}

type arenaJumbo struct {
	data []byte
	tag  uint32
	used bool
}

// Arena is a self-contained off-heap mmap slab allocator with 4 size classes
// (4 KiB, 16 KiB, 64 KiB, 256 KiB) plus jumbo fallback. Stored item bytes live
// entirely outside the Go heap (zero GC scanning).
type Arena struct {
	mu           sync.RWMutex
	maxBytes     int64
	poisonOnFree bool
	closed       bool

	slabs    [arenaNumClasses][]*arenaSlab
	nonEmpty [arenaNumClasses][]int // slab indices with >= 1 free chunk

	jumbos    []arenaJumbo
	freeJumbo []int

	allocChunks      atomic.Int64
	allocBytes       atomic.Int64
	reservedBytes    atomic.Int64
	finalizeReserved atomic.Int64
	mappedBytes      atomic.Int64
}

// NewArena constructs an off-heap Arena. If maxBytes <= 0, no hard upper bound
// is enforced beyond virtual memory; poisonOnFree enables sys.PoisonFill on
// every freed chunk to surface use-after-free bugs in tests and simulations.
func NewArena(maxBytes int64, poisonOnFree bool) *Arena {
	return &Arena{
		maxBytes:     maxBytes,
		poisonOnFree: poisonOnFree,
	}
}

// AllocatedChunks returns the exact number of currently live chunks.
func (a *Arena) AllocatedChunks() int64 {
	return a.allocChunks.Load()
}

// AllocatedBytes returns the exact number of currently allocated chunk bytes.
func (a *Arena) AllocatedBytes() int64 {
	return a.allocBytes.Load()
}

// arenaChunkBytes returns the exact off-heap capacity bytes consumed by one
// packed item of size bytes.
func arenaChunkBytes(sz int) int64 {
	if sz <= 0 {
		sz = 1
	}
	class := arenaClassForSize(sz)
	if class == arenaJumboClass {
		return int64((sz + 4095) &^ 4095)
	}
	return int64(arenaClassSizes[class])
}

// ReservedBytes returns the off-heap capacity bytes currently pre-reserved by
// in-flight primary writes before apply.
func (a *Arena) ReservedBytes() int64 {
	return a.reservedBytes.Load()
}

// FinalizeReservedBytes returns the off-heap capacity bytes permanently
// reserved for pending queue-generated finalize jobs F (one chunk per tracked
// FinalizeOnEmpty run that is not yet Finalizing).
func (a *Arena) FinalizeReservedBytes() int64 {
	return a.finalizeReserved.Load()
}

// AvailableBytes returns the remaining off-heap capacity bytes available below
// maxBytes (or math.MaxInt64 when unbounded).
func (a *Arena) AvailableBytes() int64 {
	if a.maxBytes <= 0 {
		return math.MaxInt64
	}
	used := a.allocBytes.Load() + a.reservedBytes.Load() + a.finalizeReserved.Load()
	if used >= a.maxBytes {
		return 0
	}
	return a.maxBytes - used
}

// TryReserveFinalizeBytes atomically reserves delta bytes for a newly tracked
// FinalizeOnEmpty run if allocBytes + finalizeReserved + delta <= maxBytes
// (when maxBytes > 0).  returns false without mutating state if full.
func (a *Arena) TryReserveFinalizeBytes(delta int64) bool {
	if delta <= 0 {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return false
	}
	if a.maxBytes > 0 && a.allocBytes.Load()+a.finalizeReserved.Load()+delta > a.maxBytes {
		return false
	}
	a.finalizeReserved.Add(delta)
	return true
}

// AddFinalizeReserved adjusts finalizeReserved by delta unconditionally (used
// for a re-arm right after freeing F's chunk, or rollback on aborted apply).
func (a *Arena) AddFinalizeReserved(delta int64) {
	if delta == 0 {
		return
	}
	a.mu.Lock()
	a.finalizeReserved.Add(delta)
	a.mu.Unlock()
}

// SetFinalizeReserved sets finalizeReserved directly (used by Restore/Clear).
func (a *Arena) SetFinalizeReserved(n int64) {
	a.mu.Lock()
	a.finalizeReserved.Store(n)
	a.mu.Unlock()
}

// ReserveBytes atomically pre-reserves needed bytes against maxBytes so
// concurrent primary writers cannot both pass preflight and cause head-of-line
// ErrArenaFull stalls during commit drain.
func (a *Arena) ReserveBytes(needed int64) (int64, bool) {
	if a.maxBytes <= 0 || needed <= 0 {
		return 0, true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0, false
	}
	if a.allocBytes.Load()+a.reservedBytes.Load()+a.finalizeReserved.Load()+needed > a.maxBytes {
		return 0, false
	}
	a.reservedBytes.Add(needed)
	return needed, true
}

// ReservePacked atomically pre-reserves chunk bytes for sizes against maxBytes.
func (a *Arena) ReservePacked(sizes ...int) (int64, bool) {
	if a.maxBytes <= 0 || len(sizes) == 0 {
		return 0, true
	}
	var needed int64
	for _, sz := range sizes {
		needed += arenaChunkBytes(sz)
	}
	return a.ReserveBytes(needed)
}

// ReleaseReserved releases bytes previously acquired via ReservePacked/ReserveBytes.
func (a *Arena) ReleaseReserved(n int64) {
	if n <= 0 {
		return
	}
	a.reservedBytes.Add(-n)
}

// Alloc reserves a chunk of at least size bytes and returns its handle and a
// writable slice of length size backed by off-heap mmap memory.
func (a *Arena) Alloc(size int) (ArenaHandle, []byte, error) {
	return a.alloc(size, false)
}

func (a *Arena) alloc(size int, respectReserved bool) (ArenaHandle, []byte, error) {
	if size < 0 {
		return InvalidArenaHandle, nil, queue.ErrInvalidArg
	}
	maxAllowed := queue.MaxItemPayloadBytes + queue.MaxConstraintKeysBytes + queue.MaxItemIDBytes + packedItemHeaderLen
	if size > maxAllowed {
		return InvalidArenaHandle, nil, errArenaTooLarge
	}
	if size == 0 {
		size = 1
	}

	class := arenaClassForSize(size)

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return InvalidArenaHandle, nil, errArenaClosed
	}

	if class == arenaJumboClass {
		return a.allocJumboLocked(size, respectReserved)
	}
	return a.allocClassLocked(class, size, respectReserved)
}

func (a *Arena) allocClassLocked(class, size int, respectReserved bool) (ArenaHandle, []byte, error) {
	return a.allocClassWithLimitLocked(class, size, respectReserved, false)
}

func (a *Arena) allocClassWithLimitLocked(class, size int, respectReserved bool, consumeFinalizeReserve bool) (ArenaHandle, []byte, error) {
	chunkSize := arenaClassSizes[class]
	if !consumeFinalizeReserve {
		used := a.allocBytes.Load() + a.finalizeReserved.Load()
		if respectReserved {
			used += a.reservedBytes.Load()
		}
		if a.maxBytes > 0 && used+int64(chunkSize) > a.maxBytes {
			return InvalidArenaHandle, nil, errArenaOutOfMemory
		}
	}

	var slabIdx int
	var sl *arenaSlab
	for len(a.nonEmpty[class]) > 0 {
		last := len(a.nonEmpty[class]) - 1
		idx := a.nonEmpty[class][last]
		cand := a.slabs[class][idx]
		if len(cand.freeList) > 0 {
			slabIdx = idx
			sl = cand
			break
		}
		a.nonEmpty[class] = a.nonEmpty[class][:last]
	}

	if sl == nil {
		if len(a.slabs[class]) >= int(arenaSlabMask) {
			return InvalidArenaHandle, nil, errArenaOutOfMemory
		}
		mem, err := mmapAnon(arenaSlabSize)
		if err != nil {
			return InvalidArenaHandle, nil, err
		}
		n := int(arenaChunksPerSlab[class])
		free := make([]uint16, n)
		for i := 0; i < n; i++ {
			// Reverse order so chunk 0 allocates first.
			free[i] = uint16(n - 1 - i)
		}
		sl = &arenaSlab{
			class:    class,
			data:     mem,
			meta:     make([]uint32, n),
			freeList: free,
		}
		slabIdx = len(a.slabs[class])
		a.slabs[class] = append(a.slabs[class], sl)
		a.nonEmpty[class] = append(a.nonEmpty[class], slabIdx)
		a.mappedBytes.Add(arenaSlabSize)
	}

	flLast := len(sl.freeList) - 1
	chunkIdx := sl.freeList[flLast]
	sl.freeList = sl.freeList[:flLast]
	if len(sl.freeList) == 0 {
		// Pop from nonEmpty list if it is at the top.
		if n := len(a.nonEmpty[class]); n > 0 && a.nonEmpty[class][n-1] == slabIdx {
			a.nonEmpty[class] = a.nonEmpty[class][:n-1]
		}
	}

	prevTag := sl.meta[chunkIdx] & arenaChunkTagMask
	nextTag := (prevTag + 1) & arenaChunkTagMask
	if nextTag == 0 {
		nextTag = 1
	}
	sl.meta[chunkIdx] = arenaChunkAllocBit | nextTag

	off := int(chunkIdx) * chunkSize
	buf := sl.data[off : off+size : off+chunkSize]

	a.allocChunks.Add(1)
	a.allocBytes.Add(int64(chunkSize))
	if consumeFinalizeReserve {
		a.finalizeReserved.Add(-int64(chunkSize))
	}
	return encodeArenaHandle(class, uint32(slabIdx), chunkIdx, nextTag), buf, nil
}

func (a *Arena) allocJumboLocked(size int, respectReserved bool) (ArenaHandle, []byte, error) {
	// Round up to 4 KiB page boundary.
	mapped := (size + 4095) &^ 4095
	used := a.allocBytes.Load() + a.finalizeReserved.Load()
	if respectReserved {
		used += a.reservedBytes.Load()
	}
	if a.maxBytes > 0 && used+int64(mapped) > a.maxBytes {
		return InvalidArenaHandle, nil, errArenaOutOfMemory
	}
	mem, err := mmapAnon(mapped)
	if err != nil {
		return InvalidArenaHandle, nil, err
	}

	var idx int
	var tag uint32
	if n := len(a.freeJumbo); n > 0 {
		idx = a.freeJumbo[n-1]
		a.freeJumbo = a.freeJumbo[:n-1]
		tag = (a.jumbos[idx].tag + 1) & arenaChunkTagMask
		if tag == 0 {
			tag = 1
		}
		a.jumbos[idx] = arenaJumbo{data: mem, tag: tag, used: true}
	} else {
		if len(a.jumbos) >= int(arenaSlabMask) {
			_ = munmapAnon(mem)
			return InvalidArenaHandle, nil, errArenaOutOfMemory
		}
		idx = len(a.jumbos)
		tag = 1
		a.jumbos = append(a.jumbos, arenaJumbo{data: mem, tag: tag, used: true})
	}

	a.allocChunks.Add(1)
	a.allocBytes.Add(int64(mapped))
	a.mappedBytes.Add(int64(mapped))
	return encodeArenaHandle(arenaJumboClass, uint32(idx), 0, tag), mem[:size:mapped], nil
}

// Read returns a slice view of the first length bytes stored in h.
// Returns errArenaInvalidHandle on stale, freed, or invalid handles.
// Callers must ensure h cannot be freed concurrently while the returned slice
// is accessed; prefer ReadPackedItemCopy for safe concurrent reads.
func (a *Arena) Read(h ArenaHandle, length int) ([]byte, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.readLocked(h, length)
}

func (a *Arena) readLocked(h ArenaHandle, length int) ([]byte, error) {
	class, slabIdx, chunkIdx, tag, ok := decodeArenaHandle(h)
	if !ok {
		return nil, errArenaInvalidHandle
	}
	if a.closed {
		return nil, errArenaClosed
	}
	if class == arenaJumboClass {
		if int(slabIdx) >= len(a.jumbos) {
			return nil, errArenaInvalidHandle
		}
		jb := &a.jumbos[slabIdx]
		if !jb.used || jb.tag != tag || length < 0 || length > len(jb.data) {
			return nil, errArenaInvalidHandle
		}
		return jb.data[:length:length], nil
	}
	if int(slabIdx) >= len(a.slabs[class]) {
		return nil, errArenaInvalidHandle
	}
	sl := a.slabs[class][slabIdx]
	if int(chunkIdx) >= len(sl.meta) {
		return nil, errArenaInvalidHandle
	}
	m := sl.meta[chunkIdx]
	if m&arenaChunkAllocBit == 0 || (m&arenaChunkTagMask) != tag {
		return nil, errArenaInvalidHandle
	}
	chunkSize := arenaClassSizes[class]
	if length < 0 || length > chunkSize {
		return nil, errArenaInvalidHandle
	}
	off := int(chunkIdx) * chunkSize
	return sl.data[off : off+length : off+length], nil
}

// Free releases h back to the arena. When PoisonOnFree is enabled, the freed
// chunk is overwritten with sys.PoisonFill (0xDEADBEEF) before reuse.
func (a *Arena) Free(h ArenaHandle) error {
	if h == InvalidArenaHandle {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	return a.freeLocked(h)
}

func (a *Arena) validateHandleLocked(h ArenaHandle) (class int, chunkBytes int64, ok bool) {
	class, slabIdx, chunkIdx, tag, valid := decodeArenaHandle(h)
	if !valid {
		return 0, 0, false
	}
	if class == arenaJumboClass {
		if int(slabIdx) >= len(a.jumbos) {
			return 0, 0, false
		}
		jb := &a.jumbos[slabIdx]
		if !jb.used || jb.tag != tag {
			return 0, 0, false
		}
		return class, int64(len(jb.data)), true
	}
	if int(slabIdx) >= len(a.slabs[class]) {
		return 0, 0, false
	}
	sl := a.slabs[class][slabIdx]
	if int(chunkIdx) >= len(sl.meta) {
		return 0, 0, false
	}
	m := sl.meta[chunkIdx]
	if m&arenaChunkAllocBit == 0 || (m&arenaChunkTagMask) != tag {
		return 0, 0, false
	}
	return class, int64(arenaClassSizes[class]), true
}

func (a *Arena) freeLocked(h ArenaHandle) error {
	if h == InvalidArenaHandle {
		return nil
	}
	class, slabIdx, chunkIdx, tag, ok := decodeArenaHandle(h)
	if !ok {
		return errArenaInvalidHandle
	}
	if class == arenaJumboClass {
		if int(slabIdx) >= len(a.jumbos) {
			return errArenaInvalidHandle
		}
		jb := &a.jumbos[slabIdx]
		if !jb.used || jb.tag != tag {
			return errArenaInvalidHandle
		}
		sz := int64(len(jb.data))
		if a.poisonOnFree {
			sys.PoisonFill(jb.data)
		}
		_ = munmapAnon(jb.data)
		jb.data = nil
		jb.used = false
		a.freeJumbo = append(a.freeJumbo, int(slabIdx))
		a.allocChunks.Add(-1)
		a.allocBytes.Add(-sz)
		a.mappedBytes.Add(-sz)
		return nil
	}
	if int(slabIdx) >= len(a.slabs[class]) {
		return errArenaInvalidHandle
	}
	sl := a.slabs[class][slabIdx]
	if int(chunkIdx) >= len(sl.meta) {
		return errArenaInvalidHandle
	}
	m := sl.meta[chunkIdx]
	if m&arenaChunkAllocBit == 0 || (m&arenaChunkTagMask) != tag {
		return errArenaInvalidHandle
	}
	chunkSize := arenaClassSizes[class]
	off := int(chunkIdx) * chunkSize
	if a.poisonOnFree {
		sys.PoisonFill(sl.data[off : off+chunkSize])
	}
	// Clear allocated bit while keeping tag so stale handles fail validation.
	sl.meta[chunkIdx] = tag
	wasEmpty := len(sl.freeList) == 0
	sl.freeList = append(sl.freeList, chunkIdx)
	if wasEmpty {
		a.nonEmpty[class] = append(a.nonEmpty[class], int(slabIdx))
	}
	a.allocChunks.Add(-1)
	a.allocBytes.Add(-int64(chunkSize))
	return nil
}

func (a *Arena) hasFreeSlabChunkLocked(class int) bool {
	for len(a.nonEmpty[class]) > 0 {
		last := len(a.nonEmpty[class]) - 1
		idx := a.nonEmpty[class][last]
		if len(a.slabs[class][idx].freeList) > 0 {
			return true
		}
		a.nonEmpty[class] = a.nonEmpty[class][:last]
	}
	return false
}

func (a *Arena) ensureSlabChunkLocked(class int) error {
	if a.hasFreeSlabChunkLocked(class) {
		return nil
	}
	if len(a.slabs[class]) >= int(arenaSlabMask) {
		return errArenaOutOfMemory
	}
	mem, err := mmapAnon(arenaSlabSize)
	if err != nil {
		return err
	}
	n := int(arenaChunksPerSlab[class])
	free := make([]uint16, n)
	for i := 0; i < n; i++ {
		free[i] = uint16(n - 1 - i)
	}
	sl := &arenaSlab{
		class:    class,
		data:     mem,
		meta:     make([]uint32, n),
		freeList: free,
	}
	slabIdx := len(a.slabs[class])
	a.slabs[class] = append(a.slabs[class], sl)
	a.nonEmpty[class] = append(a.nonEmpty[class], slabIdx)
	a.mappedBytes.Add(arenaSlabSize)
	return nil
}

// ReallocPackedItem atomically replaces oldHandle with a newly packed
// (itemID, constraintKeys, payload) chunk.
//
// It first attempts allocation while oldHandle remains live. If maxBytes
// capacity is tight, ReallocPackedItem keeps a.mu locked continuously across checking
// whether freeing oldHandle provides sufficient capacity, pre-mapping any new
// slab/jumbo backing memory, freeing oldHandle, and allocating the new chunk.
// No concurrent goroutine can steal the freed chunk, and if capacity is still
// insufficient (or any error occurs), oldHandle is NEVER freed and remains
// 100% valid.
func (a *Arena) ReallocPackedItem(oldHandle ArenaHandle, _ uint32, itemID, constraintKeys, payload []byte) (ArenaHandle, uint32, error) {
	total := packedItemHeaderLen + len(itemID) + len(constraintKeys) + len(payload)
	maxAllowed := queue.MaxItemPayloadBytes + queue.MaxConstraintKeysBytes + queue.MaxItemIDBytes + packedItemHeaderLen
	if total > maxAllowed {
		return InvalidArenaHandle, 0, errArenaTooLarge
	}
	allocSize := total
	if allocSize == 0 {
		allocSize = 1
	}
	newClass := arenaClassForSize(allocSize)

	packInto := func(dst []byte) {
		binary.LittleEndian.PutUint16(dst[0:2], uint16(len(itemID)))
		binary.LittleEndian.PutUint32(dst[2:6], uint32(len(constraintKeys)))
		binary.LittleEndian.PutUint32(dst[6:10], uint32(len(payload)))
		off := packedItemHeaderLen
		copy(dst[off:], itemID)
		off += len(itemID)
		copy(dst[off:], constraintKeys)
		off += len(constraintKeys)
		copy(dst[off:], payload)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return InvalidArenaHandle, 0, errArenaClosed
	}

	var oldClass int
	var oldChunkBytes int64
	if oldHandle != InvalidArenaHandle {
		var ok bool
		oldClass, oldChunkBytes, ok = a.validateHandleLocked(oldHandle)
		if !ok {
			return InvalidArenaHandle, 0, errArenaInvalidHandle
		}
	}

	// Fast path: allocate replacement while oldHandle is still live.
	var nh ArenaHandle
	var dst []byte
	var err error
	if newClass == arenaJumboClass {
		nh, dst, err = a.allocJumboLocked(allocSize, false)
	} else {
		nh, dst, err = a.allocClassLocked(newClass, allocSize, false)
	}
	if err == nil {
		packInto(dst)
		if oldHandle != InvalidArenaHandle {
			_ = a.freeLocked(oldHandle)
		}
		return nh, uint32(total), nil
	}
	if !errors.Is(err, errArenaOutOfMemory) || oldHandle == InvalidArenaHandle {
		return InvalidArenaHandle, 0, err
	}

	// Atomic in-place capacity reuse under a.mu: verify freeing oldHandle
	// yields enough headroom and pre-allocate any backing mmap BEFORE freeing
	// oldHandle so failure leaves oldHandle 100% intact.
	newChunkBytes := arenaChunkBytes(allocSize)
	if a.maxBytes > 0 && a.allocBytes.Load()+a.finalizeReserved.Load()-oldChunkBytes+newChunkBytes > a.maxBytes {
		return InvalidArenaHandle, 0, errArenaOutOfMemory
	}

	if newClass == arenaJumboClass {
		mapped := (allocSize + 4095) &^ 4095
		if len(a.freeJumbo) == 0 && len(a.jumbos) >= int(arenaSlabMask) {
			return InvalidArenaHandle, 0, errArenaOutOfMemory
		}
		mem, mmapErr := mmapAnon(mapped)
		if mmapErr != nil {
			return InvalidArenaHandle, 0, mmapErr
		}
		_ = a.freeLocked(oldHandle)
		var idx int
		var tag uint32
		if n := len(a.freeJumbo); n > 0 {
			idx = a.freeJumbo[n-1]
			a.freeJumbo = a.freeJumbo[:n-1]
			tag = (a.jumbos[idx].tag + 1) & arenaChunkTagMask
			if tag == 0 {
				tag = 1
			}
			a.jumbos[idx] = arenaJumbo{data: mem, tag: tag, used: true}
		} else {
			idx = len(a.jumbos)
			tag = 1
			a.jumbos = append(a.jumbos, arenaJumbo{data: mem, tag: tag, used: true})
		}
		a.allocChunks.Add(1)
		a.allocBytes.Add(int64(mapped))
		a.mappedBytes.Add(int64(mapped))
		packInto(mem[:allocSize:mapped])
		return encodeArenaHandle(arenaJumboClass, uint32(idx), 0, tag), uint32(total), nil
	}

	if newClass != oldClass {
		if prepErr := a.ensureSlabChunkLocked(newClass); prepErr != nil {
			return InvalidArenaHandle, 0, prepErr
		}
	}
	_ = a.freeLocked(oldHandle)
	nh, dst, err = a.allocClassLocked(newClass, allocSize, false)
	if err != nil {
		return InvalidArenaHandle, 0, err
	}
	packInto(dst)
	return nh, uint32(total), nil
}

// AllocPackedItem packs (itemID, constraintKeys, payload) contiguously into
// one off-heap chunk with zero Go-heap payload retention. Used by committed
// apply paths that already reserved their bytes (or during checkpoint restore).
func (a *Arena) AllocPackedItem(itemID, constraintKeys, payload []byte) (ArenaHandle, uint32, error) {
	return a.allocPackedItem(itemID, constraintKeys, payload, false)
}

// AllocPackedItemRespectingReserved packs (itemID, constraintKeys, payload)
// into one off-heap chunk ONLY IF allocatedBytes + reservedBytes + needed <=
// maxBytes, ensuring volatile cold refills and wheel promotions never steal
// capacity reserved by staged Enqueue/CommitLease/Requeue writes.
func (a *Arena) AllocPackedItemRespectingReserved(itemID, constraintKeys, payload []byte) (ArenaHandle, uint32, error) {
	return a.allocPackedItem(itemID, constraintKeys, payload, true)
}

// AllocPackedFinalizeItem atomically consumes one pre-reserved finalize chunk
// from finalizeReserved and packs a payload-free finalize job F into the arena.
// because its bytes were reserved on FinalizeOnEmpty opt-in (or on a re-arm),
// this bypasses the normal maxBytes headroom check.
func (a *Arena) AllocPackedFinalizeItem(itemID []byte) (ArenaHandle, uint32, error) {
	total := packedItemHeaderLen + len(itemID)
	class := arenaClassForSize(total)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return InvalidArenaHandle, 0, errArenaClosed
	}
	h, dst, err := a.allocClassWithLimitLocked(class, total, false, true)
	if err != nil {
		return InvalidArenaHandle, 0, err
	}
	binary.LittleEndian.PutUint16(dst[0:2], uint16(len(itemID)))
	binary.LittleEndian.PutUint32(dst[2:6], 0)
	binary.LittleEndian.PutUint32(dst[6:10], 0)
	copy(dst[packedItemHeaderLen:], itemID)
	return h, uint32(total), nil
}

func (a *Arena) allocPackedItem(itemID, constraintKeys, payload []byte, respectReserved bool) (ArenaHandle, uint32, error) {
	total := packedItemHeaderLen + len(itemID) + len(constraintKeys) + len(payload)
	h, dst, err := a.alloc(total, respectReserved)
	if err != nil {
		return InvalidArenaHandle, 0, err
	}
	binary.LittleEndian.PutUint16(dst[0:2], uint16(len(itemID)))
	binary.LittleEndian.PutUint32(dst[2:6], uint32(len(constraintKeys)))
	binary.LittleEndian.PutUint32(dst[6:10], uint32(len(payload)))
	off := packedItemHeaderLen
	copy(dst[off:], itemID)
	off += len(itemID)
	copy(dst[off:], constraintKeys)
	off += len(constraintKeys)
	copy(dst[off:], payload)
	return h, uint32(total), nil
}

// PackedItemIDMatches reports whether the stored ItemID in chunk h matches
// itemID. If len(itemID) == 0, or the stored ItemID is empty, or h cannot be
// read, it returns true (falling back to ItemKey equality).
func (a *Arena) PackedItemIDMatches(h ArenaHandle, encodedLen uint32, itemID []byte) bool {
	if len(itemID) == 0 || h == InvalidArenaHandle {
		return true
	}
	a.mu.RLock()
	raw, err := a.readLocked(h, int(encodedLen))
	if err != nil {
		a.mu.RUnlock()
		return true
	}
	idSlice, _, _, err := unpackItemSlices(raw)
	if err != nil || len(idSlice) == 0 {
		a.mu.RUnlock()
		return true
	}
	eq := bytes.Equal(idSlice, itemID)
	a.mu.RUnlock()
	return eq
}

// ReadPackedItemCopy copies (itemID, constraintKeys, payload) out of an
// off-heap chunk into freshly allocated slices safe to return to callers.
// Keeps a.mu.RLock across both validation and byte copy so concurrent Free/
// munmapAnon/Close cannot unmap or overwrite the backing memory mid-copy.
func (a *Arena) ReadPackedItemCopy(h ArenaHandle, encodedLen uint32) (itemID, constraintKeys, payload []byte, err error) {
	a.mu.RLock()
	raw, err := a.readLocked(h, int(encodedLen))
	if err != nil {
		a.mu.RUnlock()
		return nil, nil, nil, err
	}
	idSlice, ckSlice, plSlice, err := unpackItemSlices(raw)
	if err != nil {
		a.mu.RUnlock()
		return nil, nil, nil, err
	}
	if len(idSlice) > 0 {
		itemID = make([]byte, len(idSlice))
		copy(itemID, idSlice)
	}
	if len(ckSlice) > 0 {
		constraintKeys = make([]byte, len(ckSlice))
		copy(constraintKeys, ckSlice)
	}
	if len(plSlice) > 0 {
		payload = make([]byte, len(plSlice))
		copy(payload, plSlice)
	}
	a.mu.RUnlock()
	return itemID, constraintKeys, payload, nil
}

// unpackItemSlices returns zero-copy sub-slices of raw for (itemID, ck, payload).
func unpackItemSlices(raw []byte) (itemID, constraintKeys, payload []byte, err error) {
	if len(raw) < packedItemHeaderLen {
		return nil, nil, nil, fmt.Errorf("statestore/queue: truncated packed item (%d bytes)", len(raw))
	}
	idLen := int(binary.LittleEndian.Uint16(raw[0:2]))
	ckLen := int(binary.LittleEndian.Uint32(raw[2:6]))
	plLen := int(binary.LittleEndian.Uint32(raw[6:10]))
	if packedItemHeaderLen+idLen+ckLen+plLen != len(raw) {
		return nil, nil, nil, fmt.Errorf("statestore/queue: corrupt packed item lengths")
	}
	off := packedItemHeaderLen
	itemID = raw[off : off+idLen : off+idLen]
	off += idLen
	constraintKeys = raw[off : off+ckLen : off+ckLen]
	off += ckLen
	payload = raw[off : off+plLen : off+plLen]
	return itemID, constraintKeys, payload, nil
}

// Close unmaps all off-heap memory slabs and jumbo mappings owned by the arena.
func (a *Arena) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	var firstErr error
	for c := 0; c < arenaNumClasses; c++ {
		for _, sl := range a.slabs[c] {
			if err := munmapAnon(sl.data); err != nil && firstErr == nil {
				firstErr = err
			}
			sl.data = nil
		}
		a.slabs[c] = nil
		a.nonEmpty[c] = nil
	}
	for i := range a.jumbos {
		if a.jumbos[i].data != nil {
			if err := munmapAnon(a.jumbos[i].data); err != nil && firstErr == nil {
				firstErr = err
			}
			a.jumbos[i].data = nil
			a.jumbos[i].used = false
		}
	}
	a.jumbos = nil
	a.freeJumbo = nil
	a.allocChunks.Store(0)
	a.allocBytes.Store(0)
	a.reservedBytes.Store(0)
	a.finalizeReserved.Store(0)
	a.mappedBytes.Store(0)
	return firstErr
}

// mmapTable is a fixed-slot off-heap byte array backed by mmapAnon (zero Go GC
// pointers), used by GroupJobTracker and Tombstones open-addressed tables.
type mmapTable struct {
	data     []byte
	slots    int
	slotSize int
}

func newMmapTable(slots, slotSize int) (*mmapTable, error) {
	if slots <= 0 || slotSize <= 0 {
		return nil, queue.ErrInvalidArg
	}
	total := slots * slotSize
	// Round up to 4 KiB page boundary for clean mmap/munmap.
	mapped := (total + 4095) &^ 4095
	b, err := mmapAnon(mapped)
	if err != nil {
		return nil, err
	}
	return &mmapTable{
		data:     b,
		slots:    slots,
		slotSize: slotSize,
	}, nil
}

func (m *mmapTable) slot(idx int) []byte {
	off := idx * m.slotSize
	return m.data[off : off+m.slotSize : off+m.slotSize]
}

func (m *mmapTable) clearAll() {
	if m == nil || len(m.data) == 0 {
		return
	}
	clear(m.data[:m.slots*m.slotSize])
}

func (m *mmapTable) close() error {
	if m == nil || m.data == nil {
		return nil
	}
	err := munmapAnon(m.data)
	m.data = nil
	m.slots = 0
	return err
}
