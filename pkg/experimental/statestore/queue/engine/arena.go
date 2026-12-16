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
	// arenaSlabSize is the 4 MiB mmap granularity used by the 4 KiB..256 KiB
	// user-data off-heap slab classes. Smaller user-data classes (256 B, 512 B,
	// 1 KiB) use 1024-chunk slabs (256 KiB, 512 KiB, 1 MiB) so every class fits
	// within the 10-bit chunkIdx handle field.
	arenaSlabSize = 4 << 20

	// arenaMaxWarmEmptySlabsPerClass retains up to 4 empty slabs per size class
	// during ReclaimEmptySlabs to amortize mmap/munmap syscalls while still
	// releasing mapped memory when payload size distributions shift.
	// Higher: fewer mmap page faults across traffic waves, at the cost of higher
	// idle RSS per size class (up to 16 MiB/class for 4 MiB classes).
	// Lower: quicker RSS return to the OS, at the cost of more mmap/munmap churn.
	arenaMaxWarmEmptySlabsPerClass = 4

	// arenaFinalizeSlabSize is the 64 KiB mmap granularity of the dedicated
	// finalize off-heap slab pool (1024 chunks of 64 bytes per slab).
	arenaFinalizeSlabSize      = 64 << 10
	arenaFinalizeChunkSize     = 64
	arenaFinalizeChunksPerSlab = 1024

	// MinFinalizePoolMaxBytes is the minimum positive cap (1 slot = 64 bytes)
	// accepted for FinalizePoolMaxBytes.
	MinFinalizePoolMaxBytes int64 = arenaFinalizeChunkSize

	// DefaultFinalizePoolMaxBytes caps the dedicated 64-byte off-heap finalize
	// slab pool per shard (16 MiB = 262,144 concurrent live payload-free F jobs),
	// isolated from ArenaMaxBytes so user payload pressure cannot starve run
	// finalization; cluster nodes scale it within the 5% node finalize budget.
	// Higher: absorbs larger wide-cancel finalize bursts in DRAM without
	// spilling pending finalizes to ColdIndex, at the cost of more off-heap RAM.
	// Lower: tighter off-heap finalize footprint, at the cost of earlier pending-
	// finalize spills to ColdIndex during massive cancellations.
	DefaultFinalizePoolMaxBytes int64 = 16 << 20

	// DefaultQueueArenaMaxBytes caps per-shard off-heap user-data arena memory
	// (1 GiB), matching cluster.DefaultPerShardMaxQueueArenaBytes. Slabs are
	// allocated lazily on demand and cluster memory rebalancing scales each shard
	// down automatically on dense or small-RAM nodes, while giving sparse high-RAM
	// nodes enough hot headroom to pair with DefaultMaxKHot (512) without
	// premature cold spills.
	// Higher: fewer cold spills and refills per shard, at the cost of higher
	// per-shard off-heap mmap footprint.
	// Lower: tighter per-shard off-heap RAM ceiling, at the cost of more
	// frequent cold spills and read-back IOPS.
	DefaultQueueArenaMaxBytes int64 = 1 << 30

	// arenaNumUserClasses is the number of user-data size-classed off-heap slab
	// pools: 256 B, 512 B, 1 KiB, 4 KiB, 16 KiB, 64 KiB, 256 KiB.
	arenaNumUserClasses = 7

	// arenaFinalizeClass is the dedicated 64-byte off-heap slab class for
	// payload-free queue-generated finalize jobs F.
	arenaFinalizeClass = arenaNumUserClasses

	// arenaNumClasses is the total number of slab-backed classes (7 user-data
	// classes plus the dedicated 64-byte finalize class).
	arenaNumClasses = arenaNumUserClasses + 1

	// arenaJumboClass identifies an exact page-rounded off-heap mmap allocation
	// larger than 256 KiB (up to MaxItemPayloadBytes + item header).
	arenaJumboClass = arenaNumClasses

	// InvalidArenaHandle is the zero sentinel ArenaHandle.
	InvalidArenaHandle ArenaHandle = 0

	// Handle bit layout (64 bits):
	//   [classPlus1:4][slabIdx:20][chunkIdx:10][tag:30]
	// classPlus1 in [1..9], ensuring every valid handle is non-zero.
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
	// arenaClassSizes defines the chunk byte size for every slab-backed class
	// (classes 0..6 for user data, class 7 for payload-free finalize jobs).
	arenaClassSizes = [arenaNumClasses]int{
		256,                    // Class 0: 256 B   (1024 chunks / 256 KiB slab)
		512,                    // Class 1: 512 B   (1024 chunks / 512 KiB slab)
		1 << 10,                // Class 2: 1 KiB   (1024 chunks / 1 MiB slab)
		4 << 10,                // Class 3: 4 KiB   (1024 chunks / 4 MiB slab)
		16 << 10,               // Class 4: 16 KiB  (256 chunks / 4 MiB slab)
		64 << 10,               // Class 5: 64 KiB  (64 chunks / 4 MiB slab)
		256 << 10,              // Class 6: 256 KiB (16 chunks / 4 MiB slab)
		arenaFinalizeChunkSize, // Class 7: 64 B    (1024 chunks / 64 KiB slab)
	}

	arenaSlabSizes = [arenaNumClasses]int{
		256 << 10,
		512 << 10,
		1 << 20,
		arenaSlabSize,
		arenaSlabSize,
		arenaSlabSize,
		arenaSlabSize,
		arenaFinalizeSlabSize,
	}

	arenaChunksPerSlab = [arenaNumClasses]uint16{
		1024,
		1024,
		1024,
		1024,
		256,
		64,
		16,
		arenaFinalizeChunksPerSlab,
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

func chunkSizeForClass(class int) int {
	return arenaClassSizes[class]
}

func slabSizeForClass(class int) int {
	return arenaSlabSizes[class]
}

func arenaClassForSize(size int) int {
	for i := 0; i < arenaNumUserClasses; i++ {
		if size <= arenaClassSizes[i] {
			return i
		}
	}
	return arenaJumboClass
}

type arenaSlab struct {
	class    int
	data     []byte // class-sized anonymous mmap (zero Go GC pointers)
	meta     []uint32
	freeList []uint16
	// initTag is the highest tag previously issued on this slabIdx before it
	// was reclaimed and reused (0 for a fresh slabIdx). maxTag tracks the
	// farthest tag issued by this slab relative to initTag so reclaimed slots
	// never collide with stale handles.
	initTag uint32
	maxTag  uint32
}

type arenaJumbo struct {
	data []byte
	tag  uint32
	used bool
}

// Arena is a self-contained off-heap mmap slab allocator with 7 user-data size
// classes (256 B, 512 B, 1 KiB, 4 KiB, 16 KiB, 64 KiB, 256 KiB), jumbo fallback,
// and an independent 64-byte slab pool for payload-free finalize jobs. Stored
// item bytes live entirely outside the Go heap (zero GC scanning).
type Arena struct {
	mu                   sync.RWMutex
	maxBytes             int64
	reservedApplyCeiling int64 // guarded by mu: temporary ceiling covering pre-shrink reserved bytes
	finalizeMaxBytes     int64
	poisonOnFree         bool
	closed               bool

	slabs        [arenaNumClasses][]*arenaSlab
	nonEmpty     [arenaNumClasses][]int    // slab indices with >= 1 free chunk
	freeSlabIdx  [arenaNumClasses][]int    // reclaimed nil slab indices available for reuse
	reclaimedTag [arenaNumClasses][]uint32 // highest tag issued per slabIdx prior to reclaim

	jumbos    []arenaJumbo
	freeJumbo []int

	allocChunks       atomic.Int64
	allocBytes        atomic.Int64
	reservedBytes     atomic.Int64
	finalizeChunks    atomic.Int64
	finalizeAllocated atomic.Int64
	mappedBytes       atomic.Int64
}

// NewArena constructs an off-heap Arena using DefaultFinalizePoolMaxBytes for
// the dedicated finalize pool. If maxBytes <= 0, no hard upper bound is
// enforced on user-data allocations beyond virtual memory; poisonOnFree enables
// sys.PoisonFill on every freed chunk to surface use-after-free bugs in tests
// and simulations.
func NewArena(maxBytes int64, poisonOnFree bool) *Arena {
	return NewArenaWithFinalizePool(maxBytes, DefaultFinalizePoolMaxBytes, poisonOnFree)
}

// NewArenaWithFinalizePool constructs an off-heap Arena with explicit user-data
// and finalize pool caps. For finalizeMaxBytes: 0 uses
// DefaultFinalizePoolMaxBytes (16 MiB), negative disables the finalize pool cap
// (unlimited), and positive sets an exact byte cap.
func NewArenaWithFinalizePool(maxBytes, finalizeMaxBytes int64, poisonOnFree bool) *Arena {
	if finalizeMaxBytes == 0 {
		finalizeMaxBytes = DefaultFinalizePoolMaxBytes
	} else if finalizeMaxBytes < 0 {
		finalizeMaxBytes = 0
	} else if finalizeMaxBytes < arenaFinalizeChunkSize {
		finalizeMaxBytes = arenaFinalizeChunkSize
	}
	return &Arena{
		maxBytes:         maxBytes,
		finalizeMaxBytes: finalizeMaxBytes,
		poisonOnFree:     poisonOnFree,
	}
}

// AllocatedChunks returns the exact number of currently live user-data chunks.
func (a *Arena) AllocatedChunks() int64 {
	return a.allocChunks.Load()
}

// AllocatedBytes returns the exact number of currently allocated user-data chunk bytes.
func (a *Arena) AllocatedBytes() int64 {
	return a.allocBytes.Load()
}

// MappedBytes returns the total anonymous off-heap bytes currently mapped by
// the arena across all user-data slabs, finalize slabs, and live jumbo chunks.
func (a *Arena) MappedBytes() int64 {
	return a.mappedBytes.Load()
}

// FinalizeMaxBytes returns the configured finalize pool cap in bytes (0 = unlimited).
func (a *Arena) FinalizeMaxBytes() int64 {
	return atomic.LoadInt64(&a.finalizeMaxBytes)
}

// SetFinalizeMaxBytes dynamically updates the dedicated 64-byte finalize pool
// cap in bytes (<= 0 disables the cap; positive values below
// arenaFinalizeChunkSize clamp to arenaFinalizeChunkSize).
func (a *Arena) SetFinalizeMaxBytes(maxBytes int64) {
	if maxBytes <= 0 {
		maxBytes = 0
	} else if maxBytes < arenaFinalizeChunkSize {
		maxBytes = arenaFinalizeChunkSize
	}
	a.mu.Lock()
	atomic.StoreInt64(&a.finalizeMaxBytes, maxBytes)
	a.mu.Unlock()
}

// FinalizeAllocatedChunks returns the exact number of currently live finalize chunks.
func (a *Arena) FinalizeAllocatedChunks() int64 {
	return a.finalizeChunks.Load()
}

// FinalizeAllocatedBytes returns the exact off-heap bytes currently allocated
// in the dedicated 64-byte finalize slab pool.
func (a *Arena) FinalizeAllocatedBytes() int64 {
	return a.finalizeAllocated.Load()
}

// FinalizeAvailableBytes returns the remaining finalize pool bytes available
// below finalizeMaxBytes (or math.MaxInt64 when unlimited).
func (a *Arena) FinalizeAvailableBytes() int64 {
	maxBytes := atomic.LoadInt64(&a.finalizeMaxBytes)
	if maxBytes <= 0 {
		return math.MaxInt64
	}
	used := a.finalizeAllocated.Load()
	if used >= maxBytes {
		return 0
	}
	return maxBytes - used
}

// arenaChunkBytes returns the exact off-heap capacity bytes consumed by one
// user-data packed item of size bytes.
func arenaChunkBytes(sz int) int64 {
	if sz <= 0 {
		sz = 1
	}
	class := arenaClassForSize(sz)
	if class == arenaJumboClass {
		return int64((sz + 4095) &^ 4095)
	}
	return int64(chunkSizeForClass(class))
}

// ReservedBytes returns the off-heap capacity bytes currently pre-reserved by
// in-flight primary writes before apply.
func (a *Arena) ReservedBytes() int64 {
	return a.reservedBytes.Load()
}

// MaxBytes returns the configured off-heap user-data capacity cap in bytes
// (<= 0 means unbounded).
func (a *Arena) MaxBytes() int64 {
	return atomic.LoadInt64(&a.maxBytes)
}

// OverLimitBytes returns the number of currently allocated off-heap user-data
// bytes exceeding maxBytes, or 0 when unbounded or within cap.
func (a *Arena) OverLimitBytes() int64 {
	if a == nil {
		return 0
	}
	maxBytes := atomic.LoadInt64(&a.maxBytes)
	if maxBytes <= 0 {
		return 0
	}
	over := a.allocBytes.Load() - maxBytes
	if over <= 0 {
		return 0
	}
	return over
}

// SetMaxBytes dynamically updates the off-heap user-data capacity cap in bytes
// (<= 0 disables the cap). Existing live slabs and allocations are untouched
// and drain naturally via spill/ack while new reservations and
// AllocPackedItemRespectingReserved enforce the updated cap immediately.
// Any already-reserved bytes from in-flight primary writes retain a temporary
// apply ceiling until all reservations drain so committed WAL records never
// fail apply with ErrArenaFull after a dynamic shrink.
func (a *Arena) SetMaxBytes(maxBytes int64) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	a.mu.Lock()
	if maxBytes == 0 {
		a.reservedApplyCeiling = 0
	} else if reserved := a.reservedBytes.Load(); reserved > 0 {
		if need := a.allocBytes.Load() + reserved; need > maxBytes && need > a.reservedApplyCeiling {
			a.reservedApplyCeiling = need
		}
	} else {
		a.reservedApplyCeiling = 0
	}
	atomic.StoreInt64(&a.maxBytes, maxBytes)
	a.mu.Unlock()
}

// effectiveApplyMaxBytesLocked returns the effective user-data cap for
// non-forced apply allocations (respectReserved == false), honoring any
// pre-shrink reservation ceiling while reserved bytes remain in flight.
func (a *Arena) effectiveApplyMaxBytesLocked() int64 {
	maxBytes := atomic.LoadInt64(&a.maxBytes)
	if maxBytes <= 0 {
		return 0
	}
	if a.reservedBytes.Load() > 0 && a.reservedApplyCeiling > maxBytes {
		return a.reservedApplyCeiling
	}
	return maxBytes
}

// AvailableBytes returns the remaining off-heap user-data capacity bytes
// available below maxBytes (or math.MaxInt64 when unbounded).
func (a *Arena) AvailableBytes() int64 {
	maxBytes := atomic.LoadInt64(&a.maxBytes)
	if maxBytes <= 0 {
		return math.MaxInt64
	}
	used := a.allocBytes.Load() + a.reservedBytes.Load()
	if used >= maxBytes {
		return 0
	}
	return maxBytes - used
}

// ReserveBytes atomically pre-reserves needed bytes against maxBytes so
// concurrent primary writers cannot both pass preflight and cause head-of-line
// ErrArenaFull stalls during commit drain.
func (a *Arena) ReserveBytes(needed int64) (int64, bool) {
	if needed <= 0 || atomic.LoadInt64(&a.maxBytes) <= 0 {
		return 0, true
	}
	// RLock lets concurrent Enqueue reservations proceed in parallel via CAS
	// while remaining mutually exclusive with SetMaxBytes, Close, and Alloc.
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed {
		return 0, false
	}
	maxBytes := atomic.LoadInt64(&a.maxBytes)
	if maxBytes <= 0 {
		return 0, true
	}
	for {
		cur := a.reservedBytes.Load()
		if a.allocBytes.Load()+cur+needed > maxBytes {
			return 0, false
		}
		if a.reservedBytes.CompareAndSwap(cur, cur+needed) {
			return needed, true
		}
	}
}

// ReservePacked atomically pre-reserves chunk bytes for sizes against maxBytes.
func (a *Arena) ReservePacked(sizes ...int) (int64, bool) {
	if len(sizes) == 0 || atomic.LoadInt64(&a.maxBytes) <= 0 {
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
	if a.reservedBytes.Add(-n) <= 0 {
		a.mu.Lock()
		if a.reservedBytes.Load() <= 0 {
			a.reservedApplyCeiling = 0
		}
		a.mu.Unlock()
	}
}

// Alloc reserves a chunk of at least size bytes and returns its handle and a
// writable slice of length size backed by off-heap mmap memory.
func (a *Arena) Alloc(size int) (ArenaHandle, []byte, error) {
	return a.alloc(size, false)
}

func (a *Arena) alloc(size int, respectReserved bool) (ArenaHandle, []byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.allocLocked(size, respectReserved, false)
}

func (a *Arena) allocLocked(size int, respectReserved, force bool) (ArenaHandle, []byte, error) {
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
	if a.closed {
		return InvalidArenaHandle, nil, errArenaClosed
	}

	if class == arenaJumboClass {
		return a.allocJumboLocked(size, respectReserved, force)
	}
	return a.allocClassLocked(class, size, respectReserved, force)
}

func (a *Arena) allocClassLocked(class, size int, respectReserved, force bool) (ArenaHandle, []byte, error) {
	chunkSize := chunkSizeForClass(class)
	if !force {
		used := a.allocBytes.Load()
		var maxBytes int64
		if respectReserved {
			used += a.reservedBytes.Load()
			maxBytes = atomic.LoadInt64(&a.maxBytes)
		} else {
			maxBytes = a.effectiveApplyMaxBytesLocked()
		}
		if maxBytes > 0 && used+int64(chunkSize) > maxBytes {
			return InvalidArenaHandle, nil, errArenaOutOfMemory
		}
	}
	h, buf, err := a.allocSlabChunkLocked(class, size)
	if err != nil {
		return InvalidArenaHandle, nil, err
	}
	a.allocChunks.Add(1)
	a.allocBytes.Add(int64(chunkSize))
	return h, buf, nil
}

func (a *Arena) allocFinalizeLocked(size int, force bool) (ArenaHandle, []byte, error) {
	chunkSize := chunkSizeForClass(arenaFinalizeClass)
	if size > chunkSize {
		return InvalidArenaHandle, nil, errArenaTooLarge
	}
	finalizeMaxBytes := atomic.LoadInt64(&a.finalizeMaxBytes)
	if !force && finalizeMaxBytes > 0 && a.finalizeAllocated.Load()+int64(chunkSize) > finalizeMaxBytes {
		return InvalidArenaHandle, nil, errArenaOutOfMemory
	}
	h, buf, err := a.allocSlabChunkLocked(arenaFinalizeClass, size)
	if err != nil {
		return InvalidArenaHandle, nil, err
	}
	a.finalizeChunks.Add(1)
	a.finalizeAllocated.Add(int64(chunkSize))
	return h, buf, nil
}

func (a *Arena) mapNewSlabLocked(class int) (int, *arenaSlab, error) {
	if len(a.freeSlabIdx[class]) == 0 && len(a.slabs[class]) >= int(arenaSlabMask) {
		return 0, nil, errArenaOutOfMemory
	}
	slabSize := slabSizeForClass(class)
	mem, err := mmapAnon(slabSize)
	if err != nil {
		return 0, nil, err
	}
	n := int(arenaChunksPerSlab[class])
	free := make([]uint16, n)
	for i := 0; i < n; i++ {
		// Reverse order so chunk 0 allocates first.
		free[i] = uint16(n - 1 - i)
	}
	var slabIdx int
	var initTag uint32
	if freeN := len(a.freeSlabIdx[class]); freeN > 0 {
		slabIdx = a.freeSlabIdx[class][freeN-1]
		a.freeSlabIdx[class] = a.freeSlabIdx[class][:freeN-1]
		initTag = a.reclaimedTag[class][slabIdx]
	} else {
		slabIdx = len(a.slabs[class])
		a.slabs[class] = append(a.slabs[class], nil)
		a.reclaimedTag[class] = append(a.reclaimedTag[class], 0)
	}
	sl := &arenaSlab{
		class:    class,
		data:     mem,
		meta:     make([]uint32, n),
		freeList: free,
		initTag:  initTag,
		maxTag:   initTag,
	}
	a.slabs[class][slabIdx] = sl
	a.nonEmpty[class] = append(a.nonEmpty[class], slabIdx)
	a.mappedBytes.Add(int64(slabSize))
	return slabIdx, sl, nil
}

func (a *Arena) allocSlabChunkLocked(class, size int) (ArenaHandle, []byte, error) {
	chunkSize := chunkSizeForClass(class)

	var slabIdx int
	var sl *arenaSlab
	for len(a.nonEmpty[class]) > 0 {
		last := len(a.nonEmpty[class]) - 1
		idx := a.nonEmpty[class][last]
		cand := a.slabs[class][idx]
		if cand != nil && len(cand.freeList) > 0 {
			slabIdx = idx
			sl = cand
			break
		}
		a.nonEmpty[class] = a.nonEmpty[class][:last]
	}

	if sl == nil {
		var err error
		slabIdx, sl, err = a.mapNewSlabLocked(class)
		if err != nil {
			return InvalidArenaHandle, nil, err
		}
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
	if prevTag == 0 {
		prevTag = sl.initTag
	}
	nextTag := (prevTag + 1) & arenaChunkTagMask
	if nextTag == 0 {
		nextTag = 1
	}
	sl.meta[chunkIdx] = arenaChunkAllocBit | nextTag
	if ((nextTag - sl.initTag) & arenaChunkTagMask) > ((sl.maxTag - sl.initTag) & arenaChunkTagMask) {
		sl.maxTag = nextTag
	}

	off := int(chunkIdx) * chunkSize
	buf := sl.data[off : off+size : off+chunkSize]
	return encodeArenaHandle(class, uint32(slabIdx), chunkIdx, nextTag), buf, nil
}

func (a *Arena) allocJumboLocked(size int, respectReserved, force bool) (ArenaHandle, []byte, error) {
	// Round up to 4 KiB page boundary.
	mapped := (size + 4095) &^ 4095
	if !force {
		used := a.allocBytes.Load()
		var maxBytes int64
		if respectReserved {
			used += a.reservedBytes.Load()
			maxBytes = atomic.LoadInt64(&a.maxBytes)
		} else {
			maxBytes = a.effectiveApplyMaxBytesLocked()
		}
		if maxBytes > 0 && used+int64(mapped) > maxBytes {
			return InvalidArenaHandle, nil, errArenaOutOfMemory
		}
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
	if sl == nil || int(chunkIdx) >= len(sl.meta) {
		return nil, errArenaInvalidHandle
	}
	m := sl.meta[chunkIdx]
	if m&arenaChunkAllocBit == 0 || (m&arenaChunkTagMask) != tag {
		return nil, errArenaInvalidHandle
	}
	chunkSize := chunkSizeForClass(class)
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
	if sl == nil || int(chunkIdx) >= len(sl.meta) {
		return 0, 0, false
	}
	m := sl.meta[chunkIdx]
	if m&arenaChunkAllocBit == 0 || (m&arenaChunkTagMask) != tag {
		return 0, 0, false
	}
	return class, int64(chunkSizeForClass(class)), true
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
	if sl == nil || int(chunkIdx) >= len(sl.meta) {
		return errArenaInvalidHandle
	}
	m := sl.meta[chunkIdx]
	if m&arenaChunkAllocBit == 0 || (m&arenaChunkTagMask) != tag {
		return errArenaInvalidHandle
	}
	chunkSize := chunkSizeForClass(class)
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
	if class == arenaFinalizeClass {
		a.finalizeChunks.Add(-1)
		a.finalizeAllocated.Add(-int64(chunkSize))
	} else {
		a.allocChunks.Add(-1)
		a.allocBytes.Add(-int64(chunkSize))
	}
	return nil
}

// ReclaimEmptySlabs unmaps completely empty slabs beyond
// arenaMaxWarmEmptySlabsPerClass per class, bounded to at most maxUnmaps slabs
// per call (unlimited when maxUnmaps <= 0). Reclaimed slab indices are recorded
// in freeSlabIdx for reuse without growing slabs[class] unboundedly, and stale
// handles targeting reclaimed slabs safely return errArenaInvalidHandle.
func (a *Arena) ReclaimEmptySlabs(maxUnmaps int) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0
	}
	unmapped := 0
	for c := 0; c < arenaNumClasses; c++ {
		if maxUnmaps > 0 && unmapped >= maxUnmaps {
			break
		}
		fullChunks := int(arenaChunksPerSlab[c])
		slabSize := int64(slabSizeForClass(c))
		warmEmpty := 0
		reclaimedAny := false
		for idx, sl := range a.slabs[c] {
			if sl == nil || len(sl.freeList) != fullChunks {
				continue
			}
			if warmEmpty < arenaMaxWarmEmptySlabsPerClass {
				warmEmpty++
				continue
			}
			if maxUnmaps > 0 && unmapped >= maxUnmaps {
				break
			}
			if err := munmapAnon(sl.data); err != nil {
				continue
			}
			sl.data = nil
			a.reclaimedTag[c][idx] = sl.maxTag
			a.slabs[c][idx] = nil
			a.freeSlabIdx[c] = append(a.freeSlabIdx[c], idx)
			a.mappedBytes.Add(-slabSize)
			unmapped++
			reclaimedAny = true
		}
		if reclaimedAny {
			dst := a.nonEmpty[c][:0]
			for _, idx := range a.nonEmpty[c] {
				if idx >= 0 && idx < len(a.slabs[c]) && a.slabs[c][idx] != nil && len(a.slabs[c][idx].freeList) > 0 {
					dst = append(dst, idx)
				}
			}
			a.nonEmpty[c] = dst
		}
	}
	return unmapped
}

func (a *Arena) hasFreeSlabChunkLocked(class int) bool {
	for len(a.nonEmpty[class]) > 0 {
		last := len(a.nonEmpty[class]) - 1
		idx := a.nonEmpty[class][last]
		if cand := a.slabs[class][idx]; cand != nil && len(cand.freeList) > 0 {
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
	_, _, err := a.mapNewSlabLocked(class)
	return err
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
func (a *Arena) ReallocPackedItem(oldHandle ArenaHandle, oldEncodedLen uint32, itemID, constraintKeys, payload []byte) (ArenaHandle, uint32, error) {
	return a.reallocPackedItem(oldHandle, oldEncodedLen, itemID, constraintKeys, payload, false)
}

// ReallocPackedItemForce atomically replaces oldHandle with a newly packed
// (itemID, constraintKeys, payload) chunk ignoring maxBytes. Used by forced
// follower/replay/post-shrink apply paths so committed payload replacements
// never stall behind a smaller local arena cap.
func (a *Arena) ReallocPackedItemForce(oldHandle ArenaHandle, oldEncodedLen uint32, itemID, constraintKeys, payload []byte) (ArenaHandle, uint32, error) {
	return a.reallocPackedItem(oldHandle, oldEncodedLen, itemID, constraintKeys, payload, true)
}

func (a *Arena) reallocPackedItem(oldHandle ArenaHandle, _ uint32, itemID, constraintKeys, payload []byte, force bool) (ArenaHandle, uint32, error) {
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
		if oldClass == arenaFinalizeClass {
			return InvalidArenaHandle, 0, queue.ErrInvalidArg
		}
	}

	// Fast path: allocate replacement while oldHandle is still live.
	var nh ArenaHandle
	var dst []byte
	var err error
	if newClass == arenaJumboClass {
		nh, dst, err = a.allocJumboLocked(allocSize, false, force)
	} else {
		nh, dst, err = a.allocClassLocked(newClass, allocSize, false, force)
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
	// oldHandle so failure leaves oldHandle 100% intact. Non-growing
	// replacements (newChunkBytes <= oldChunkBytes) never increase live bytes
	// and are always permitted even if maxBytes was dynamically shrunk below
	// current live allocations.
	newChunkBytes := arenaChunkBytes(allocSize)
	if !force && newChunkBytes > oldChunkBytes {
		effectiveMax := a.effectiveApplyMaxBytesLocked()
		if effectiveMax > 0 && a.allocBytes.Load()-oldChunkBytes+newChunkBytes > effectiveMax {
			return InvalidArenaHandle, 0, errArenaOutOfMemory
		}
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
	nh, dst, err = a.allocClassLocked(newClass, allocSize, false, force || newChunkBytes <= oldChunkBytes)
	if err != nil {
		return InvalidArenaHandle, 0, err
	}
	packInto(dst)
	return nh, uint32(total), nil
}

// AllocPackedItem packs (itemID, constraintKeys, payload) contiguously into
// one off-heap chunk with zero Go-heap payload retention. Used by committed
// apply paths that already reserved their bytes.
func (a *Arena) AllocPackedItem(itemID, constraintKeys, payload []byte) (ArenaHandle, uint32, error) {
	return a.allocPackedItem(itemID, constraintKeys, payload, false, false)
}

// AllocPackedItemForce packs (itemID, constraintKeys, payload) contiguously
// into one off-heap chunk ignoring maxBytes. Used for checkpoint restoration
// and follower snapshot install so dynamic ArenaMaxBytes shrinking never blocks
// recovery; excess live bytes drain naturally via spill/ack while subsequent
// non-forced allocations enforce maxBytes.
func (a *Arena) AllocPackedItemForce(itemID, constraintKeys, payload []byte) (ArenaHandle, uint32, error) {
	return a.allocPackedItem(itemID, constraintKeys, payload, false, true)
}

// AllocPackedItemRespectingReserved packs (itemID, constraintKeys, payload)
// into one off-heap chunk ONLY IF allocatedBytes + reservedBytes + needed <=
// maxBytes, ensuring volatile cold refills and wheel promotions never steal
// capacity reserved by staged Enqueue/CommitLease/Requeue writes.
func (a *Arena) AllocPackedItemRespectingReserved(itemID, constraintKeys, payload []byte) (ArenaHandle, uint32, error) {
	return a.allocPackedItem(itemID, constraintKeys, payload, true, false)
}

// AllocPackedFinalizeItem allocates one 64-byte chunk from the dedicated
// finalize slab class (enforcing finalizeMaxBytes) and packs a payload-free
// finalize job F. Returns errArenaOutOfMemory (queue.ErrArenaFull) if the
// finalize pool is at cap.
func (a *Arena) AllocPackedFinalizeItem(itemID []byte) (ArenaHandle, uint32, error) {
	return a.allocPackedFinalizeItem(itemID, false)
}

// AllocPackedFinalizeItemForce allocates one 64-byte chunk from the dedicated
// finalize slab class ignoring finalizeMaxBytes. Used only for committed
// follower OpClaim(F) replay when every finalize pool slot is already leased
// inProg and for checkpoint restoration, so replay and restore never stall.
func (a *Arena) AllocPackedFinalizeItemForce(itemID []byte) (ArenaHandle, uint32, error) {
	return a.allocPackedFinalizeItem(itemID, true)
}

func (a *Arena) allocPackedFinalizeItem(itemID []byte, force bool) (ArenaHandle, uint32, error) {
	total := packedItemHeaderLen + len(itemID)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return InvalidArenaHandle, 0, errArenaClosed
	}
	h, dst, err := a.allocFinalizeLocked(total, force)
	if err != nil {
		return InvalidArenaHandle, 0, err
	}
	binary.LittleEndian.PutUint16(dst[0:2], uint16(len(itemID)))
	binary.LittleEndian.PutUint32(dst[2:6], 0)
	binary.LittleEndian.PutUint32(dst[6:10], 0)
	copy(dst[packedItemHeaderLen:], itemID)
	return h, uint32(total), nil
}

func (a *Arena) allocPackedItem(itemID, constraintKeys, payload []byte, respectReserved, force bool) (ArenaHandle, uint32, error) {
	total := packedItemHeaderLen + len(itemID) + len(constraintKeys) + len(payload)
	a.mu.Lock()
	defer a.mu.Unlock()
	h, dst, err := a.allocLocked(total, respectReserved, force)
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
			if sl == nil || sl.data == nil {
				continue
			}
			if err := munmapAnon(sl.data); err != nil && firstErr == nil {
				firstErr = err
			}
			sl.data = nil
		}
		a.slabs[c] = nil
		a.nonEmpty[c] = nil
		a.freeSlabIdx[c] = nil
		a.reclaimedTag[c] = nil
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
	a.reservedApplyCeiling = 0
	a.finalizeChunks.Store(0)
	a.finalizeAllocated.Store(0)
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
