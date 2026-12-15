package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// SlabSize is the fixed 4 MB slab granularity of the off-heap arena.
	SlabSize = 4 << 20 // 4 MiB

	// DefaultArenaBytes is the default slab arena size (512 MiB virtual anonymous
	// mmap, demand-paged with zero physical RSS until touched, sized to store
	// DefaultMaxRuns = 131,072 small runs).
	DefaultArenaBytes = 512 << 20

	// MaxArenaBytes is the maximum supported slab arena size in bytes
	// ((handleSlabMask + 1) * SlabSize = 4 TiB).
	MaxArenaBytes int64 = int64(handleSlabMask+1) * int64(SlabSize)

	// NumSizeClasses is the number of slab size classes (4 KB .. 4 MB).
	NumSizeClasses = 6

	// MaxChunksPerSlab is the maximum chunks in a 4 MB slab (4 MB / 4 KB = 1024).
	MaxChunksPerSlab = SlabSize / (4 << 10)

	// InvalidHandle is the zero sentinel SlabHandle.
	InvalidHandle SlabHandle = 0

	// Handle bit layout (64 bits):
	//   [classPlus1:4][slabIdx:20][chunkIdx:10][gen:30]
	// classPlus1 is in [1..6], guaranteeing every valid handle is non-zero.
	handleGenBits   = 30
	handleChunkBits = 10
	handleSlabBits  = 20

	handleGenMask   = (uint64(1) << handleGenBits) - 1
	handleChunkMask = (uint64(1) << handleChunkBits) - 1
	handleSlabMask  = (uint64(1) << handleSlabBits) - 1
	handleClassMask = uint64(0xF)

	handleChunkShift = handleGenBits
	handleSlabShift  = handleGenBits + handleChunkBits
	handleClassShift = handleGenBits + handleChunkBits + handleSlabBits

	// chunkMeta bit layout (32 bits):
	//   [allocated:1][reserved:1][gen:30]
	chunkMetaAllocBit uint32 = 1 << 31
	chunkMetaGenMask  uint32 = (uint32(1) << handleGenBits) - 1

	freeListNil uint16 = 0xFFFF
	slabListNil int32  = -1

	// freeChunkMagic sits in bytes [0:4] of a freed chunk alongside its
	// intrusive nextFreeIdx in bytes [4:6] and zero reserved bytes [6:8].
	// Bytes [8:] are poison-filled when PoisonOnFree is enabled.
	freeChunkMagic uint32 = 0xF2EEB10C

	// Two-level sharded per-class local cache geometry.
	// Classes 0..3 (4 KB, 16 KB, 64 KB, 256 KB) use 16 cache-line-padded local
	// caches refilling/spilling in batches of up to 32 chunks to the central
	// classPool.
	numLocalCaches      = 16
	numCachedClasses    = 4
	localCacheBatch     = 32
	localCacheCap       = localCacheBatch * 2
	numLifecycleStripes = 128
	lifecycleStripeMask = numLifecycleStripes - 1
)

var (
	// ErrOutOfMemory is returned when no 4 MB slab is available in the arena.
	ErrOutOfMemory = errors.New("engine: slab arena out of memory")
	// ErrChunkTooLarge is returned when a single chunk request exceeds SlabSize.
	ErrChunkTooLarge = errors.New("engine: chunk size exceeds 4 MB slab limit")
	// ErrInvalidSize is returned when a negative allocation or arena size is requested.
	ErrInvalidSize = errors.New("engine: invalid negative size")
	// ErrInvalidHandle is returned on stale, corrupt, or double-freed handles.
	ErrInvalidHandle = errors.New("engine: invalid or stale slab handle")
	// ErrArenaClosed is returned when operating on a closed allocator or engine.
	ErrArenaClosed = errors.New("engine: slab arena closed")
	// ErrCorruptFreeChunk indicates a write-after-free or corrupt free-list header.
	ErrCorruptFreeChunk = errors.New("engine: freed slab chunk corrupted (write-after-free)")
)

// SizeClasses defines the 6 off-heap chunk sizes (4 KB .. 4 MB).
var SizeClasses = [NumSizeClasses]int{
	4 << 10,   // Class 0: 4 KB   (1024 chunks/slab)
	16 << 10,  // Class 1: 16 KB  (256 chunks/slab)
	64 << 10,  // Class 2: 64 KB  (64 chunks/slab)
	256 << 10, // Class 3: 256 KB (16 chunks/slab)
	1 << 20,   // Class 4: 1 MB   (4 chunks/slab)
	4 << 20,   // Class 5: 4 MB   (1 chunk/slab)
}

var chunksPerSlab = [NumSizeClasses]uint16{
	1024,
	256,
	64,
	16,
	4,
	1,
}

// SlabHandle is an opaque 64-bit generational reference to a chunk in a
// SlabAllocator. Zero is always InvalidHandle.
type SlabHandle uint64

func encodeHandle(class int, slabIdx uint32, chunkIdx uint16, gen uint32) SlabHandle {
	return SlabHandle(
		(uint64(class+1)&handleClassMask)<<handleClassShift |
			(uint64(slabIdx)&handleSlabMask)<<handleSlabShift |
			(uint64(chunkIdx)&handleChunkMask)<<handleChunkShift |
			(uint64(gen) & handleGenMask),
	)
}

func decodeHandle(h SlabHandle) (class int, slabIdx uint32, chunkIdx uint16, gen uint32, ok bool) {
	if h == InvalidHandle {
		return 0, 0, 0, 0, false
	}
	v := uint64(h)
	cp1 := int((v >> handleClassShift) & handleClassMask)
	if cp1 < 1 || cp1 > NumSizeClasses {
		return 0, 0, 0, 0, false
	}
	class = cp1 - 1
	slabIdx = uint32((v >> handleSlabShift) & handleSlabMask)
	chunkIdx = uint16((v >> handleChunkShift) & handleChunkMask)
	gen = uint32(v & handleGenMask)
	return class, slabIdx, chunkIdx, gen, gen != 0
}

// Class returns the size class index [0..5] of h, or -1 if invalid.
func (h SlabHandle) Class() int {
	c, _, _, _, ok := decodeHandle(h)
	if !ok {
		return -1
	}
	return c
}

// Size returns the chunk capacity in bytes for h, or 0 if invalid.
func (h SlabHandle) Size() int {
	c := h.Class()
	if c < 0 {
		return 0
	}
	return SizeClasses[c]
}

// ClassForSize returns the smallest size class index that can fit size bytes,
// or -1 if size < 0 or size > SlabSize.
func ClassForSize(size int) int {
	if size < 0 {
		return -1
	}
	for i, sz := range SizeClasses {
		if size <= sz {
			return i
		}
	}
	return -1
}

type slabDesc struct {
	class       atomic.Int32 // -1 = free pool, 0..5 = assigned size class
	quarantined atomic.Bool  // true once quarantined due to corrupt central free list
	liveCount   uint16
	bumpIdx     uint16
	freeHead    uint16
	inPartial   bool
	released    bool // true while on free list after madviseDontNeed
	lastClass   int8 // -1 = never assigned, 0..5 = previous size class for reassignment tracking
	// poisonedBytes tracks the contiguous byte prefix [0:poisonedBytes] of this
	// slab that was previously freed and poison-filled (0xDEADBEEF) when
	// poisonOnFree is enabled. Written on slab empty before pushFreeSlab and
	// read on slab assign after popFreeSlab (synchronized via centralMu).
	poisonedBytes int
	prevSlab      int32
	nextSlab      int32
}

type paddedRWMutex struct {
	mu sync.RWMutex
	_  [64 - unsafe.Sizeof(sync.RWMutex{})]byte
}

// Compile-time assertion: paddedRWMutex MUST be exactly 64 bytes (1 cache line).
var _ [64]byte = [unsafe.Sizeof(paddedRWMutex{})]byte{}

// stripedRWMutex shards reader-side lifecycle locking across 128 cache-line-padded
// RWMutexes so concurrent Alloc/Free/Slice operations never bounce a single shared
// reader-count cache line. Close acquires all 128 write locks in ascending order
// 0..127 before unmapping the arena.
type stripedRWMutex struct {
	stripes [numLifecycleStripes]paddedRWMutex
}

func (m *stripedRWMutex) RLock(stripe uint32) {
	m.stripes[stripe&lifecycleStripeMask].mu.RLock()
}

func (m *stripedRWMutex) RUnlock(stripe uint32) {
	m.stripes[stripe&lifecycleStripeMask].mu.RUnlock()
}

func (m *stripedRWMutex) LockAll() {
	for i := range m.stripes {
		m.stripes[i].mu.Lock()
	}
}

func (m *stripedRWMutex) UnlockAll() {
	for i := len(m.stripes) - 1; i >= 0; i-- {
		m.stripes[i].mu.Unlock()
	}
}

type paddedUint32 struct {
	v atomic.Uint32
	_ [64 - unsafe.Sizeof(atomic.Uint32{})]byte
}

// Compile-time assertion: paddedUint32 MUST be exactly 64 bytes (1 cache line).
var _ [64]byte = [unsafe.Sizeof(paddedUint32{})]byte{}

type paddedSlabCounters struct {
	chunks atomic.Int64
	bytes  atomic.Int64
	_      [48]byte
}

// Compile-time assertion: paddedSlabCounters MUST be exactly 64 bytes (1 cache line).
var _ [64]byte = [unsafe.Sizeof(paddedSlabCounters{})]byte{}

type classPool struct {
	mu            sync.Mutex
	partialHead   int32
	assignedSlabs atomic.Int32
	hasPartial    atomic.Bool
	_             [44]byte // pad to exact 64B cache-line boundary
}

// Compile-time assertion: classPool MUST be an exact multiple of 64 bytes.
var _ [0]byte = [unsafe.Sizeof(classPool{}) % 64]byte{}

// cachedChunk contains an unallocated chunk reserved by a sharded localClassCache.
// Its slab's liveCount includes cached chunks so the slab cannot be reassigned
// while any of its chunks reside in a local cache; allocatedChunks does NOT
// include cached chunks so utilization counters remain exact.
type cachedChunk struct {
	slabIdx     uint32
	poisonEnd   uint32 // when poisonOnFree, bytes [poisonStart:poisonEnd] must match PoisonPattern
	chunkIdx    uint16
	poisonStart uint8
	_           uint8
}

type localClassCache struct {
	mu    sync.Mutex
	count atomic.Int32
	n     int32
	items [localCacheCap]cachedChunk
	_     [48]byte // pad to 64B cache-line boundary (832B = 13*64B)
}

// Compile-time assertion: localClassCache MUST be an exact multiple of 64 bytes.
var _ [0]byte = [unsafe.Sizeof(localClassCache{}) % 64]byte{}

// emptiedSlab records a slab that just reached liveCount == 0 under cp.mu so
// header poisoning and pushFreeSlab can happen outside cp.mu.
type emptiedSlab struct {
	slabIdx int32
	oldBump uint16
}

// SlabConfig configures a SlabAllocator constructed via NewSlabAllocatorWithConfig.
type SlabConfig struct {
	// ArenaBytes is the minimum anonymous mmap arena size (rounded up to 4 MB;
	// 0 defaults to SlabSize).
	ArenaBytes int
	// PoisonOnFree fills freed chunks with sim.PoisonPattern (0xDEADBEEF) and
	// verifies the pattern on reallocation to catch write-after-free bugs.
	PoisonOnFree bool
	// MaxOverflowBytes bounds the total slab bytes assignable to overflow size
	// classes (Class 4: 1 MB, Class 5: 4 MB). Zero defaults to 50% of the arena
	// when ArenaBytes >= 16 MiB (unlimited for smaller arenas); negative values
	// explicitly disable the cap.
	MaxOverflowBytes int64
}

// SlabStats captures a snapshot of slab allocator utilization.
type SlabStats struct {
	TotalSlabs         int
	FreeSlabs          int
	CorruptSlabs       int
	ReleasedSlabs      int
	AllocatedChunks    int64
	AllocatedBytes     int64
	ClassSlabs         [NumSizeClasses]int
	ReassignmentsCount int64
}

// SlabAllocator manages a single contiguous anonymous mmap arena partitioned
// into 4 MB slabs across 6 size classes (4 KB .. 4 MB). Empty slabs return to
// a user-space free-slab pool and reassign across size classes without calling
// munmap or madvise(MADV_DONTNEED) on the hot path.
//
// Lock ordering (strictly acyclic):
//
//	lifecycleMu (stripe RLock, or Close LockAll 0..127) -> localClassCache.mu (never held across classPool.mu)
//	lifecycleMu (stripe RLock, or Close LockAll 0..127) -> classPool.mu -> centralMu
type SlabAllocator struct {
	lifecycleMu stripedRWMutex

	arena     []byte
	metaMmap  []byte
	chunkMeta []atomic.Uint32 // backed by metaMmap (0 Go heap)

	numSlabs     int
	slabs        []slabDesc
	poisonOnFree bool
	closed       atomic.Bool

	centralMu              lockrank.Mutex[lockrank.RunSlab]
	freeSlabHead           int32
	freeSlabTail           int32
	freeSlabCount          int
	releasedSlabs          int
	overflowSlabs          int
	maxOverflowBytes       int64
	autoOverflowCap        bool
	maxActiveSlabs         atomic.Int64
	reassignments          atomic.Int64
	corruptSlabs           atomic.Int64
	freeSlabsAtomic        atomic.Int32
	overflowSlabsAtomic    atomic.Int32
	maxOverflowBytesAtomic atomic.Int64
	exhaustedClassMask     atomic.Uint32

	classes     [NumSizeClasses]classPool
	localCaches [numCachedClasses][numLocalCaches]localClassCache
	shardHint   [numCachedClasses]paddedUint32

	counters [numLifecycleStripes]paddedSlabCounters
}

// ValidateArenaBytes validates arenaBytes against the slab allocator's bounds
// (0 selects DefaultArenaBytes).
func ValidateArenaBytes(arenaBytes int) error {
	if arenaBytes < 0 {
		return fmt.Errorf("engine: negative arenaBytes %d: %w", arenaBytes, record.ErrInvalidArg)
	}
	if arenaBytes == 0 {
		return nil
	}
	eff := arenaBytes
	if eff < SlabSize {
		eff = SlabSize
	}
	numSlabs := (eff-1)/SlabSize + 1
	if numSlabs > int(handleSlabMask)+1 {
		return fmt.Errorf("engine: arena slabs %d exceeds max %d (max %d bytes): %w", numSlabs, handleSlabMask+1, MaxArenaBytes, record.ErrInvalidArg)
	}
	return nil
}

// NewSlabAllocator creates an anonymous mmap arena of at least arenaBytes
// (rounded up to a multiple of 4 MB).
func NewSlabAllocator(arenaBytes int, poisonOnFree bool) (*SlabAllocator, error) {
	return NewSlabAllocatorWithConfig(SlabConfig{
		ArenaBytes:   arenaBytes,
		PoisonOnFree: poisonOnFree,
	})
}

// NewSlabAllocatorWithConfig creates an anonymous mmap arena configured by cfg.
func NewSlabAllocatorWithConfig(cfg SlabConfig) (*SlabAllocator, error) {
	if cfg.ArenaBytes < 0 {
		return nil, ErrInvalidSize
	}
	arenaBytes := cfg.ArenaBytes
	if arenaBytes < SlabSize {
		arenaBytes = SlabSize
	}
	// Overflow-safe ceiling division (arenaBytes >= SlabSize > 0).
	numSlabs := (arenaBytes-1)/SlabSize + 1
	if numSlabs > int(handleSlabMask)+1 {
		return nil, fmt.Errorf("engine: arena slabs %d exceeds max %d", numSlabs, handleSlabMask+1)
	}
	alignedBytes := numSlabs * SlabSize

	var maxOverflowBytes int64
	autoOverflowCap := false
	switch {
	case cfg.MaxOverflowBytes < 0:
		// Explicitly unlimited.
		maxOverflowBytes = 0
	case cfg.MaxOverflowBytes == 0:
		// Default to 50% cap on arenas >= 16 MiB (at least 4 slabs) so 1 MB / 4 MB
		// overflow classes cannot starve small classes; tiny arenas stay unlimited.
		autoOverflowCap = true
		if alignedBytes >= 16<<20 {
			maxOverflowBytes = int64(alignedBytes) / 2
		}
	default:
		maxOverflowBytes = cfg.MaxOverflowBytes
	}

	arena, err := mmapAnon(alignedBytes)
	if err != nil {
		return nil, fmt.Errorf("engine: mmap slab arena (%d bytes): %w", alignedBytes, err)
	}

	metaSlots := numSlabs * MaxChunksPerSlab
	metaBytes := metaSlots * 4
	metaMmap, err := mmapAnon(metaBytes)
	if err != nil {
		_ = munmapAnon(arena)
		return nil, fmt.Errorf("engine: mmap chunk metadata (%d bytes): %w", metaBytes, err)
	}

	chunkMeta := unsafe.Slice((*atomic.Uint32)(unsafe.Pointer(&metaMmap[0])), metaSlots)

	slabs := make([]slabDesc, numSlabs)
	for i := 0; i < numSlabs; i++ {
		slabs[i].class.Store(-1)
		slabs[i].lastClass = -1
		slabs[i].freeHead = freeListNil
		if i > 0 {
			slabs[i].prevSlab = int32(i - 1)
		} else {
			slabs[i].prevSlab = slabListNil
		}
		if i+1 < numSlabs {
			slabs[i].nextSlab = int32(i + 1)
		} else {
			slabs[i].nextSlab = slabListNil
		}
	}

	sa := &SlabAllocator{
		arena:            arena,
		metaMmap:         metaMmap,
		chunkMeta:        chunkMeta,
		numSlabs:         numSlabs,
		slabs:            slabs,
		poisonOnFree:     cfg.PoisonOnFree,
		freeSlabHead:     0,
		freeSlabTail:     int32(numSlabs - 1),
		freeSlabCount:    numSlabs,
		maxOverflowBytes: maxOverflowBytes,
		autoOverflowCap:  autoOverflowCap,
	}
	sa.maxActiveSlabs.Store(int64(numSlabs))
	sa.freeSlabsAtomic.Store(int32(numSlabs))
	sa.maxOverflowBytesAtomic.Store(maxOverflowBytes)
	for i := range sa.classes {
		sa.classes[i].partialHead = slabListNil
	}
	return sa, nil
}

// SetMaxActiveBytes dynamically adjusts the active slab budget without
// remapping the virtual arena. maxBytes is rounded down to a multiple of
// SlabSize and clamped to [SlabSize, ArenaBytes()]; values <= 0 reset the cap
// to the full arena capacity. When overflow limits are auto-derived, the
// overflow cap is scaled to stay <= 50% of active bytes.
func (s *SlabAllocator) SetMaxActiveBytes(maxBytes int64) {
	var targetSlabs int64
	if maxBytes <= 0 {
		targetSlabs = int64(s.numSlabs)
	} else {
		targetSlabs = maxBytes / int64(SlabSize)
		if targetSlabs < 1 {
			targetSlabs = 1
		}
		if targetSlabs > int64(s.numSlabs) {
			targetSlabs = int64(s.numSlabs)
		}
	}
	activeBytes := targetSlabs * int64(SlabSize)

	s.centralMu.Lock()
	s.maxActiveSlabs.Store(targetSlabs)
	if s.autoOverflowCap {
		var newMaxOv int64
		if activeBytes >= 2*int64(SlabSize) {
			newMaxOv = activeBytes / 2
		}
		s.maxOverflowBytes = newMaxOv
		s.maxOverflowBytesAtomic.Store(newMaxOv)
	}
	if s.freeSlabCount > 0 && int64(s.activeSlabsLocked()) < targetSlabs {
		clearMask := uint32((1 << numCachedClasses) - 1)
		if s.maxOverflowBytes == 0 || int64(s.overflowSlabs+1)*int64(SlabSize) <= s.maxOverflowBytes {
			clearMask = uint32((1 << NumSizeClasses) - 1)
		}
		if s.exhaustedClassMask.Load()&clearMask != 0 {
			s.exhaustedClassMask.And(^clearMask)
		}
	}
	s.centralMu.Unlock()
}

// MaxActiveBytes returns the current active slab cap in bytes.
func (s *SlabAllocator) MaxActiveBytes() int64 {
	return s.maxActiveSlabs.Load() * int64(SlabSize)
}

// MaxOverflowBytes returns the current overflow slab cap in bytes (0 = unlimited).
func (s *SlabAllocator) MaxOverflowBytes() int64 {
	return s.maxOverflowBytesAtomic.Load()
}

// OverLimitBytes returns the active slab bytes currently above MaxActiveBytes()
// (0 when active slabs are at or below the soft cap).
func (s *SlabAllocator) OverLimitBytes() int64 {
	over := s.activeSlabs() - s.maxActiveSlabs.Load()
	if over <= 0 {
		return 0
	}
	return over * int64(SlabSize)
}

// SetMaxOverflowBytes bounds the total slab bytes that may be assigned to
// overflow size classes (Class 4: 1 MB, Class 5: 4 MB). Values <= 0 disable
// the overflow cap so all arena slabs remain eligible.
func (s *SlabAllocator) SetMaxOverflowBytes(maxBytes int64) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	s.centralMu.Lock()
	s.autoOverflowCap = false
	s.maxOverflowBytes = maxBytes
	s.maxOverflowBytesAtomic.Store(maxBytes)
	if s.freeSlabCount > 0 && int64(s.activeSlabsLocked()) < s.maxActiveSlabs.Load() &&
		(maxBytes == 0 || int64(s.overflowSlabs+1)*int64(SlabSize) <= maxBytes) {
		const overflowMask = uint32(((1 << NumSizeClasses) - 1) &^ ((1 << numCachedClasses) - 1))
		if s.exhaustedClassMask.Load()&overflowMask != 0 {
			s.exhaustedClassMask.And(^overflowMask)
		}
	}
	s.centralMu.Unlock()
}

// Close unmaps the anonymous mmap arena and metadata region after all in-flight
// allocator operations complete. It is idempotent and safe to call concurrently.
func (s *SlabAllocator) Close() error {
	s.lifecycleMu.LockAll()
	defer s.lifecycleMu.UnlockAll()

	if s.closed.Load() {
		return nil
	}
	s.drainLocalCachesLocked()
	s.closed.Store(true)

	var firstErr error
	if err := munmapAnon(s.arena); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := munmapAnon(s.metaMmap); err != nil && firstErr == nil {
		firstErr = err
	}
	s.arena = nil
	s.metaMmap = nil
	s.chunkMeta = nil
	return firstErr
}

// DrainLocalCaches flushes all sharded per-class local free caches back to
// their central classPools so empty slabs return to the free-slab pool.
func (s *SlabAllocator) DrainLocalCaches() {
	s.lifecycleMu.RLock(0)
	defer s.lifecycleMu.RUnlock(0)
	if s.closed.Load() {
		return
	}
	s.drainLocalCachesLocked()
}

func (s *SlabAllocator) drainLocalCachesLocked() {
	var buf [localCacheCap]cachedChunk
	for class := 0; class < numCachedClasses; class++ {
		for shard := 0; shard < numLocalCaches; shard++ {
			lc := &s.localCaches[class][shard]
			if lc.count.Load() == 0 {
				continue
			}
			lc.mu.Lock()
			n := int(lc.n)
			if n > 0 {
				copy(buf[:n], lc.items[:n])
				lc.n = 0
				lc.count.Store(0)
			}
			lc.mu.Unlock()
			if n > 0 {
				s.returnBatchToCentral(class, buf[:n], true)
			}
		}
	}
}

// ReleaseIdleSlabs drains local caches and advises excess free 4 MB slabs
// beyond keepFreeSlabs back to the OS via madviseDontNeed, returning the number
// of slabs newly advised. Already-released slabs are skipped so repeated calls
// do not re-advise them. Must be called off the hot path (never inside Free).
func (s *SlabAllocator) ReleaseIdleSlabs(keepFreeSlabs int) int {
	s.lifecycleMu.RLock(0)
	defer s.lifecycleMu.RUnlock(0)
	if s.closed.Load() {
		return 0
	}
	if keepFreeSlabs < 0 {
		keepFreeSlabs = 0
	}

	s.drainLocalCachesLocked()

	released := 0
	for iter := 0; iter < s.numSlabs; iter++ {
		// Detach one eligible unreleased free slab beyond keepFreeSlabs under
		// centralMu so concurrent Alloc cannot allocate it while madvise runs.
		s.centralMu.Lock()
		target := slabListNil
		kept := 0
		for cur := s.freeSlabHead; cur != slabListNil; cur = s.slabs[cur].nextSlab {
			if kept < keepFreeSlabs {
				kept++
				continue
			}
			if !s.slabs[cur].released {
				target = cur
				break
			}
		}
		if target != slabListNil {
			s.unlinkFreeSlabLocked(target)
		}
		s.centralMu.Unlock()

		if target == slabListNil {
			break
		}

		off := int(target) * SlabSize
		if err := madviseDontNeed(s.arena[off : off+SlabSize]); err != nil {
			s.centralMu.Lock()
			s.pushFreeSlabHeadLocked(target)
			s.centralMu.Unlock()
			break
		}

		// The OS may zero advised pages (immediately on Linux MADV_DONTNEED or
		// lazily on Darwin/BSD MADV_FREE), so clear poisonedBytes to prevent
		// false ErrCorruptFreeChunk when this slab is later reused.
		s.slabs[target].poisonedBytes = 0
		s.slabs[target].released = true

		s.centralMu.Lock()
		s.releasedSlabs++
		s.pushFreeSlabTailLocked(target)
		s.centralMu.Unlock()
		released++
	}
	return released
}

// AllocatedChunks returns the exact count of currently live allocated chunks.
func (s *SlabAllocator) AllocatedChunks() int64 {
	var total int64
	for i := range s.counters {
		total += s.counters[i].chunks.Load()
	}
	return total
}

// AllocatedBytes returns the sum of chunk sizes currently allocated.
func (s *SlabAllocator) AllocatedBytes() int64 {
	var total int64
	for i := range s.counters {
		total += s.counters[i].bytes.Load()
	}
	return total
}

// ArenaBytes returns the total byte capacity of the anonymous mmap slab arena.
func (s *SlabAllocator) ArenaBytes() int64 {
	return int64(s.numSlabs) * SlabSize
}

// FreeSlabs returns a lock-free snapshot of completely free 4 MB slabs ready
// for immediate assignment to any eligible size class.
func (s *SlabAllocator) FreeSlabs() int {
	return int(s.freeSlabsAtomic.Load())
}

// ExhaustedClassMask returns a lock-free bitmask of size classes [0..5] that
// recently returned ErrOutOfMemory and still lack a free chunk or slab.
func (s *SlabAllocator) ExhaustedClassMask() uint32 {
	return s.exhaustedClassMask.Load()
}

// ClassNeedsFlush reports (lock-free) whether size class c currently cannot
// allocate a chunk without flushing hot runs to free a slab or chunk.
func (s *SlabAllocator) ClassNeedsFlush(class int) bool {
	if class < 0 || class >= NumSizeClasses {
		return false
	}
	bit := uint32(1) << uint(class)
	freeSlabs := int(s.freeSlabsAtomic.Load())
	activeSlabs := int64(s.numSlabs - freeSlabs)
	canPopFree := freeSlabs > 0 && activeSlabs < s.maxActiveSlabs.Load()
	if canPopFree && class >= numCachedClasses {
		maxOv := s.maxOverflowBytesAtomic.Load()
		if maxOv > 0 && int64(s.overflowSlabsAtomic.Load()+1)*int64(SlabSize) > maxOv {
			canPopFree = false
		}
	}
	hasCapacity := canPopFree || s.classes[class].hasPartial.Load()
	if !hasCapacity && class < numCachedClasses {
		for shard := range s.localCaches[class] {
			if s.localCaches[class][shard].count.Load() > 0 {
				hasCapacity = true
				break
			}
		}
	}
	if hasCapacity {
		// Self-heal any stale OOM bit left behind by an unlocked Or race or a
		// local-cache Free that did not spill back to central.
		if s.exhaustedClassMask.Load()&bit != 0 {
			s.exhaustedClassMask.And(^bit)
		}
		return false
	}
	return true
}

// HasExhaustedClass reports (lock-free) whether any size class recently hit
// ErrOutOfMemory without recovering or any active class has filled all of its
// assigned slabs with no free slab available to grow into.
func (s *SlabAllocator) HasExhaustedClass() bool {
	mask := s.exhaustedClassMask.Load()
	for class := 0; class < NumSizeClasses; class++ {
		if mask&(uint32(1)<<uint(class)) != 0 || s.classes[class].assignedSlabs.Load() > 0 {
			if s.ClassNeedsFlush(class) {
				return true
			}
		}
	}
	return false
}

// NeedsPressureFlush reports (lock-free) whether total slab utilization exceeds
// highWaterMark * MaxActiveBytes(), active slabs exceed maxActiveSlabs, or any
// size class is exhausted and requires slab reclamation.
func (s *SlabAllocator) NeedsPressureFlush(highWaterMark float64) bool {
	if s.HasExhaustedClass() || s.activeSlabs() > s.maxActiveSlabs.Load() {
		return true
	}
	if highWaterMark > 0 {
		threshold := int64(float64(s.MaxActiveBytes()) * highWaterMark)
		if s.AllocatedBytes() > threshold {
			return true
		}
	}
	return false
}

// Stats returns a non-destructive snapshot of arena utilization without
// draining per-class local caches.
func (s *SlabAllocator) Stats() SlabStats {
	s.lifecycleMu.RLock(0)
	defer s.lifecycleMu.RUnlock(0)
	if s.closed.Load() {
		return SlabStats{TotalSlabs: s.numSlabs}
	}

	var st SlabStats
	st.TotalSlabs = s.numSlabs
	for i := range s.counters {
		st.AllocatedChunks += s.counters[i].chunks.Load()
		st.AllocatedBytes += s.counters[i].bytes.Load()
	}
	st.ReassignmentsCount = s.reassignments.Load()
	st.CorruptSlabs = int(s.corruptSlabs.Load())

	s.centralMu.Lock()
	st.FreeSlabs = s.freeSlabCount
	st.ReleasedSlabs = s.releasedSlabs
	s.centralMu.Unlock()

	for i := range s.slabs {
		if s.slabs[i].quarantined.Load() {
			continue
		}
		c := s.slabs[i].class.Load()
		if c >= 0 && int(c) < NumSizeClasses {
			st.ClassSlabs[c]++
		}
	}
	return st
}

// alloc allocates a chunk large enough to fit size bytes and returns its
// generational handle along with a writable slice backed by the mmap arena.
// size == 0 allocates a Class 0 (4 KB) chunk; negative sizes return ErrInvalidSize.
func (s *SlabAllocator) Alloc(size int) (SlabHandle, []byte, error) {
	if size < 0 {
		return InvalidHandle, nil, ErrInvalidSize
	}
	class := ClassForSize(size)
	if class < 0 {
		return InvalidHandle, nil, ErrChunkTooLarge
	}
	return s.AllocClass(class)
}

// AllocForce allocates a chunk large enough to fit size bytes, bypassing the
// soft maxActiveSlabs and maxOverflowBytes caps so follower apply, WAL replay,
// catch-up, and snapshot install can consume any remaining mapped slab in the
// arena instead of stalling with ErrOutOfMemory.
func (s *SlabAllocator) AllocForce(size int) (SlabHandle, []byte, error) {
	if size < 0 {
		return InvalidHandle, nil, ErrInvalidSize
	}
	class := ClassForSize(size)
	if class < 0 {
		return InvalidHandle, nil, ErrChunkTooLarge
	}
	return s.AllocClassForce(class)
}

// AllocHint allocates a chunk large enough to fit size bytes, routing both
// lifecycle stripe locking and per-class local cache sharding directly via hint
// (e.g. RunIndex sprig index) to eliminate cross-core cache-line bouncing.
func (s *SlabAllocator) AllocHint(size int, hint uint32) (SlabHandle, []byte, error) {
	if size < 0 {
		return InvalidHandle, nil, ErrInvalidSize
	}
	class := ClassForSize(size)
	if class < 0 {
		return InvalidHandle, nil, ErrChunkTooLarge
	}
	return s.AllocClassHint(class, hint)
}

// AllocHintForce behaves like AllocHint while bypassing the soft maxActiveSlabs
// and maxOverflowBytes limits (up to mapped arena capacity).
func (s *SlabAllocator) AllocHintForce(size int, hint uint32) (SlabHandle, []byte, error) {
	if size < 0 {
		return InvalidHandle, nil, ErrInvalidSize
	}
	class := ClassForSize(size)
	if class < 0 {
		return InvalidHandle, nil, ErrChunkTooLarge
	}
	return s.AllocClassHintForce(class, hint)
}

// AllocClass allocates a chunk of the specified size class [0..5].
func (s *SlabAllocator) AllocClass(class int) (SlabHandle, []byte, error) {
	if class < 0 || class >= NumSizeClasses {
		return InvalidHandle, nil, ErrChunkTooLarge
	}
	if class < numCachedClasses {
		hint := s.shardHint[class].v.Load()
		return s.allocClassInternal(class, hint, true, false)
	}
	return s.allocClassInternal(class, uint32(class), false, false)
}

// AllocClassForce behaves like AllocClass while bypassing the soft
// maxActiveSlabs and maxOverflowBytes limits (up to mapped arena capacity).
func (s *SlabAllocator) AllocClassForce(class int) (SlabHandle, []byte, error) {
	if class < 0 || class >= NumSizeClasses {
		return InvalidHandle, nil, ErrChunkTooLarge
	}
	if class < numCachedClasses {
		hint := s.shardHint[class].v.Load()
		return s.allocClassInternal(class, hint, true, true)
	}
	return s.allocClassInternal(class, uint32(class), false, true)
}

// AllocClassHint allocates a chunk of the specified size class [0..5], routing
// lifecycle stripe locking and local cache sharding directly via hint with zero
// shared hint writes.
func (s *SlabAllocator) AllocClassHint(class int, hint uint32) (SlabHandle, []byte, error) {
	if class < 0 || class >= NumSizeClasses {
		return InvalidHandle, nil, ErrChunkTooLarge
	}
	return s.allocClassInternal(class, hint, false, false)
}

// AllocClassHintForce behaves like AllocClassHint while bypassing the soft
// maxActiveSlabs and maxOverflowBytes limits (up to mapped arena capacity).
func (s *SlabAllocator) AllocClassHintForce(class int, hint uint32) (SlabHandle, []byte, error) {
	if class < 0 || class >= NumSizeClasses {
		return InvalidHandle, nil, ErrChunkTooLarge
	}
	return s.allocClassInternal(class, hint, false, true)
}

func (s *SlabAllocator) allocClassInternal(class int, hint uint32, updateHint bool, force bool) (SlabHandle, []byte, error) {
	s.lifecycleMu.RLock(hint)
	defer s.lifecycleMu.RUnlock(hint)
	if s.closed.Load() {
		return InvalidHandle, nil, ErrArenaClosed
	}

	var (
		item cachedChunk
		ok   bool
	)

	if class < numCachedClasses {
		for {
			item, ok = s.popLocalCache(class, hint)
			if !ok {
				break
			}
			if s.slabs[item.slabIdx].quarantined.Load() {
				s.dropQuarantinedChunk(class, int32(item.slabIdx))
				continue
			}
			break
		}
		if !ok {
			var batch [localCacheBatch]cachedChunk
			n, err := s.popBatchFromCentral(class, batch[:], force)
			if errors.Is(err, ErrOutOfMemory) {
				// Reclaim any chunks stranded in local caches across all classes before failing.
				s.drainLocalCachesLocked()
				n, err = s.popBatchFromCentral(class, batch[:], force)
			}
			if err != nil {
				if errors.Is(err, ErrOutOfMemory) {
					s.exhaustedClassMask.Or(uint32(1) << uint(class))
				}
				return InvalidHandle, nil, err
			}
			item = batch[0]
			if n > 1 {
				s.pushLocalBatch(class, batch[1:n], hint, updateHint)
			}
		}
	} else {
		var one [1]cachedChunk
		_, err := s.popBatchFromCentral(class, one[:], force)
		if errors.Is(err, ErrOutOfMemory) {
			s.drainLocalCachesLocked()
			_, err = s.popBatchFromCentral(class, one[:], force)
		}
		if err != nil {
			if errors.Is(err, ErrOutOfMemory) {
				s.exhaustedClassMask.Or(uint32(1) << uint(class))
			}
			return InvalidHandle, nil, err
		}
		item = one[0]
	}

	chunkSize := SizeClasses[class]
	off := int(item.slabIdx)*SlabSize + int(item.chunkIdx)*chunkSize
	chunk := s.arena[off : off+chunkSize]

	// Verify poison pattern OUTSIDE all allocator locks so large chunks never
	// stall concurrent threads.
	if s.poisonOnFree && item.poisonEnd > uint32(item.poisonStart) {
		if !sys.IsPoisoned(chunk[item.poisonStart:item.poisonEnd]) {
			// Return chunk without bumping allocatedChunks so liveCount stays exact
			// and the corrupted payload remains detectable on subsequent attempts.
			// For central returns, ensurePoisoned=true fills any unpoisoned tail
			// [max(8, poisonEnd):chunkSize] before empty-slab return updates
			// sd.poisonedBytes so healthy future chunks never hit spurious WAF.
			if class < numCachedClasses {
				s.pushLocalSingle(class, item, hint, updateHint)
			} else {
				s.returnBatchToCentral(class, []cachedChunk{item}, true)
			}
			return InvalidHandle, nil, ErrCorruptFreeChunk
		}
	}

	// Clear the 8-byte intrusive free-list header before exposing the chunk.
	clear(chunk[:8])

	// Bump per-chunk generation and set allocated bit.
	metaIdx := int(item.slabIdx)*MaxChunksPerSlab + int(item.chunkIdx)
	oldMeta := s.chunkMeta[metaIdx].Load()
	gen := (oldMeta & chunkMetaGenMask) + 1
	if gen > chunkMetaGenMask || gen == 0 {
		gen = 1
	}
	s.chunkMeta[metaIdx].Store(chunkMetaAllocBit | gen)

	c := &s.counters[hint&lifecycleStripeMask]
	c.chunks.Add(1)
	c.bytes.Add(int64(chunkSize))

	if !force {
		if bit := uint32(1) << uint(class); s.exhaustedClassMask.Load()&bit != 0 {
			s.exhaustedClassMask.And(^bit)
		}
	}

	return encodeHandle(class, item.slabIdx, item.chunkIdx, gen), chunk, nil
}

// Slice resolves a live SlabHandle to its underlying mmap slice without
// acquiring per-class locks or allocating on the Go heap.  Callers owning the
// returned slice across concurrent Close() should coordinate via a higher-level
// lifecycle lock (such as Engine.lifecycleMu).
func (s *SlabAllocator) Slice(h SlabHandle) ([]byte, error) {
	hint := uint32(h>>handleChunkShift) ^ uint32(h>>handleSlabShift)
	return s.SliceHint(h, hint)
}

// SliceHint resolves a live SlabHandle to its underlying mmap slice using hint
// to select the striped lifecycle read lock.
func (s *SlabAllocator) SliceHint(h SlabHandle, hint uint32) ([]byte, error) {
	s.lifecycleMu.RLock(hint)
	defer s.lifecycleMu.RUnlock(hint)
	return s.sliceHintLocked(h)
}

// sliceHintLocked resolves h while the caller already owns s.lifecycleMu.RLock.
func (s *SlabAllocator) sliceHintLocked(h SlabHandle) ([]byte, error) {
	if s.closed.Load() {
		return nil, ErrArenaClosed
	}
	class, slabIdx, chunkIdx, gen, ok := decodeHandle(h)
	if !ok || int(slabIdx) >= s.numSlabs || chunkIdx >= chunksPerSlab[class] {
		return nil, ErrInvalidHandle
	}
	if s.slabs[slabIdx].class.Load() != int32(class) {
		return nil, ErrInvalidHandle
	}
	metaIdx := int(slabIdx)*MaxChunksPerSlab + int(chunkIdx)
	if s.chunkMeta[metaIdx].Load() != (chunkMetaAllocBit | gen) {
		return nil, ErrInvalidHandle
	}
	chunkSize := SizeClasses[class]
	off := int(slabIdx)*SlabSize + int(chunkIdx)*chunkSize
	return s.arena[off : off+chunkSize], nil
}

// Free returns a chunk to its class's sharded local cache (classes 0..3) or
// directly to its slab's intrusive free list (classes 4..5). Poison-filling runs
// outside all mutex locks. When a slab's liveCount reaches zero, the entire
// 4 MB slab returns to the free-slab pool for user-space reassignment.
func (s *SlabAllocator) Free(h SlabHandle) error {
	if c := h.Class(); c >= 0 && c < numCachedClasses {
		hint := s.shardHint[c].v.Load()
		return s.freeInternal(h, hint, true)
	}
	hint := uint32(h>>handleChunkShift) ^ uint32(h>>handleSlabShift)
	return s.freeInternal(h, hint, false)
}

// FreeHint returns a chunk using hint to route lifecycle stripe locking and
// per-class local cache sharding directly without touching shared shardHint state.
func (s *SlabAllocator) FreeHint(h SlabHandle, hint uint32) error {
	return s.freeInternal(h, hint, false)
}

func (s *SlabAllocator) freeInternal(h SlabHandle, hint uint32, updateHint bool) error {
	s.lifecycleMu.RLock(hint)
	defer s.lifecycleMu.RUnlock(hint)
	return s.freeInternalLocked(h, hint, updateHint)
}

// freeInternalLocked returns h to the allocator while the caller already owns
// s.lifecycleMu.RLock(hint).
func (s *SlabAllocator) freeInternalLocked(h SlabHandle, hint uint32, updateHint bool) error {
	if s.closed.Load() {
		return ErrArenaClosed
	}
	class, slabIdx, chunkIdx, gen, ok := decodeHandle(h)
	if !ok || int(slabIdx) >= s.numSlabs || chunkIdx >= chunksPerSlab[class] {
		return ErrInvalidHandle
	}
	if s.slabs[slabIdx].class.Load() != int32(class) {
		return ErrInvalidHandle
	}

	// Atomically claim exclusive ownership of this chunk (catches concurrent
	// double-free without locking cp.mu).  Keeping gen intact ensures the next
	// allocation bumps it monotonically.
	metaIdx := int(slabIdx)*MaxChunksPerSlab + int(chunkIdx)
	if !s.chunkMeta[metaIdx].CompareAndSwap(chunkMetaAllocBit|gen, gen) {
		return ErrInvalidHandle
	}

	chunkSize := SizeClasses[class]
	c := &s.counters[hint&lifecycleStripeMask]
	c.chunks.Add(-1)
	c.bytes.Add(-int64(chunkSize))

	if s.slabs[slabIdx].quarantined.Load() {
		// Drop chunks belonging to a quarantined slab cleanly without caching
		// them locally or re-linking the slab into central/free pools.
		s.dropQuarantinedChunk(class, int32(slabIdx))
		return nil
	}

	off := int(slabIdx)*SlabSize + int(chunkIdx)*chunkSize
	chunk := s.arena[off : off+chunkSize]

	var item cachedChunk
	item.slabIdx = slabIdx
	item.chunkIdx = chunkIdx
	if class < numCachedClasses {
		if s.poisonOnFree {
			// Poison-fill the FULL chunk [0:chunkSize] OUTSIDE all mutex locks so
			// write-after-free in bytes [0:8] is detected while cached locally.
			// When later spilled to central, returnBatchToCentral writes the 8B
			// intrusive header at [0:8] while keeping [8:chunkSize] poisoned.
			sys.PoisonFill(chunk)
			item.poisonStart = 0
			item.poisonEnd = uint32(chunkSize)
		}
		s.pushLocalSingle(class, item, hint, updateHint)
		return nil
	}

	if s.poisonOnFree {
		// Classes 4..5 link directly onto the central intrusive free list whose
		// 8-byte header occupies [0:8]; poison [8:chunkSize] outside locks.
		sys.PoisonFill(chunk[8:])
		item.poisonStart = 8
		item.poisonEnd = uint32(chunkSize)
	}
	s.returnBatchToCentral(class, []cachedChunk{item}, false)
	return nil
}

func (s *SlabAllocator) popLocalCache(class int, hint uint32) (cachedChunk, bool) {
	start := int(hint) & (numLocalCaches - 1)
	for i := 0; i < numLocalCaches; i++ {
		idx := (start + i) & (numLocalCaches - 1)
		lc := &s.localCaches[class][idx]
		if lc.count.Load() == 0 {
			continue
		}
		if !lc.mu.TryLock() {
			continue
		}
		if lc.n > 0 {
			lc.n--
			item := lc.items[lc.n]
			lc.count.Store(lc.n)
			lc.mu.Unlock()
			return item, true
		}
		lc.mu.Unlock()
	}
	return cachedChunk{}, false
}

func (s *SlabAllocator) pushLocalSingle(class int, item cachedChunk, hint uint32, updateHint bool) {
	start := int(hint) & (numLocalCaches - 1)
	chosen := -1
	for i := 0; i < numLocalCaches; i++ {
		idx := (start + i) & (numLocalCaches - 1)
		if s.localCaches[class][idx].mu.TryLock() {
			chosen = idx
			break
		}
	}
	if chosen < 0 {
		chosen = start
		s.localCaches[class][chosen].mu.Lock()
	}

	lc := &s.localCaches[class][chosen]
	var spill [localCacheBatch]cachedChunk
	spillN := 0
	if lc.n == localCacheCap {
		// Spill oldest bottom batch to central so the most recently freed chunk
		// stays hot at the LIFO top of the local cache.
		copy(spill[:localCacheBatch], lc.items[:localCacheBatch])
		copy(lc.items[:localCacheCap-localCacheBatch], lc.items[localCacheBatch:localCacheCap])
		lc.n = localCacheCap - localCacheBatch
		spillN = localCacheBatch
	}
	lc.items[lc.n] = item
	lc.n++
	lc.count.Store(lc.n)
	lc.mu.Unlock()

	if updateHint && chosen != start {
		s.shardHint[class].v.Store(uint32(chosen))
	}
	if spillN > 0 {
		s.returnBatchToCentral(class, spill[:spillN], true)
	}
}

func (s *SlabAllocator) pushLocalBatch(class int, items []cachedChunk, hint uint32, updateHint bool) {
	if len(items) == 0 {
		return
	}
	start := int(hint) & (numLocalCaches - 1)
	chosen := -1
	for i := 0; i < numLocalCaches; i++ {
		idx := (start + i) & (numLocalCaches - 1)
		if s.localCaches[class][idx].mu.TryLock() {
			chosen = idx
			break
		}
	}
	if chosen < 0 {
		chosen = start
		s.localCaches[class][chosen].mu.Lock()
	}

	lc := &s.localCaches[class][chosen]
	space := int(localCacheCap - lc.n)
	take := len(items)
	if take > space {
		take = space
	}
	if take > 0 {
		copy(lc.items[lc.n:int(lc.n)+take], items[:take])
		lc.n += int32(take)
		lc.count.Store(lc.n)
	}
	lc.mu.Unlock()

	if updateHint && chosen != start {
		s.shardHint[class].v.Store(uint32(chosen))
	}
	if take < len(items) {
		s.returnBatchToCentral(class, items[take:], true)
	}
}

// rollbackCentralPopExcludingLocked restores any previously popped chunks
// belonging to healthy slabs back onto their free lists under cp.mu. Chunks
// belonging to corruptSlabIdx are NOT pushed back onto its corrupt free list;
// only its liveCount is decremented so live accounting remains accurate.
func (s *SlabAllocator) rollbackCentralPopExcludingLocked(corruptSlabIdx int32, class int, popped []cachedChunk) {
	chunkSize := SizeClasses[class]
	for i := len(popped) - 1; i >= 0; i-- {
		sIdx := int32(popped[i].slabIdx)
		sd := &s.slabs[sIdx]
		if sIdx == corruptSlabIdx {
			if sd.liveCount > 0 {
				sd.liveCount--
			}
			continue
		}
		cIdx := popped[i].chunkIdx
		off := int(sIdx)*SlabSize + int(cIdx)*chunkSize
		chunk := s.arena[off : off+chunkSize]
		binary.LittleEndian.PutUint32(chunk[0:4], freeChunkMagic)
		binary.LittleEndian.PutUint16(chunk[4:6], sd.freeHead)
		binary.LittleEndian.PutUint16(chunk[6:8], 0)
		sd.freeHead = cIdx
		sd.liveCount--
	}
}

// quarantineSlabLocked permanently unlinks a slab whose central free list is
// corrupt so it is never allocated from again and never returned to the free
// slab pool.
func (s *SlabAllocator) quarantineSlabLocked(cp *classPool, slabIdx int32) {
	sd := &s.slabs[slabIdx]
	if sd.inPartial {
		s.unlinkPartialLocked(cp, slabIdx)
	}
	sd.freeHead = freeListNil
	if !sd.quarantined.Swap(true) {
		s.corruptSlabs.Add(1)
		cp.assignedSlabs.Add(-1)
	}
}

func (s *SlabAllocator) dropQuarantinedChunk(class int, slabIdx int32) {
	cp := &s.classes[class]
	cp.mu.Lock()
	sd := &s.slabs[slabIdx]
	if sd.liveCount > 0 {
		sd.liveCount--
	}
	cp.mu.Unlock()
}

// popBatchFromCentral reserves between 1 and len(dst) chunks from class's
// central pool under cp.mu. Free-list headers are bounds-checked before
// advancing sd.freeHead; if any node in the batch fails validation, any
// previously popped valid chunks from healthy slabs are rolled back, the
// corrupt slab is permanently quarantined (unlinked from cp.partialHead), and
// ErrCorruptFreeChunk is returned so the next allocation moves on immediately
// to a healthy slab. Full payload poison verification happens outside cp.mu.
func (s *SlabAllocator) popBatchFromCentral(class int, dst []cachedChunk, force bool) (int, error) {
	cp := &s.classes[class]
	cp.mu.Lock()

	slabIdx := cp.partialHead
	if slabIdx == slabListNil {
		var ok bool
		slabIdx, ok = s.popFreeSlab(class, force)
		if !ok {
			cp.mu.Unlock()
			return 0, ErrOutOfMemory
		}
		sd := &s.slabs[slabIdx]
		if sd.lastClass >= 0 && int(sd.lastClass) != class {
			s.reassignments.Add(1)
		}
		sd.liveCount = 0
		sd.bumpIdx = 0
		sd.freeHead = freeListNil
		sd.prevSlab = slabListNil
		sd.nextSlab = slabListNil
		sd.inPartial = true
		sd.class.Store(int32(class))
		cp.partialHead = slabIdx
		cp.hasPartial.Store(true)
		cp.assignedSlabs.Add(1)
	}

	sd := &s.slabs[slabIdx]
	chunkSize := SizeClasses[class]
	maxChunks := chunksPerSlab[class]
	want := len(dst)
	if want == 0 {
		cp.mu.Unlock()
		return 0, nil
	}

	n := 0
	for n < want && sd.liveCount < maxChunks {
		var item cachedChunk
		item.slabIdx = uint32(slabIdx)

		if sd.freeHead != freeListNil {
			chunkIdx := sd.freeHead
			corrupt := chunkIdx >= maxChunks
			var nextIdx uint16
			if !corrupt {
				off := int(slabIdx)*SlabSize + int(chunkIdx)*chunkSize
				chunk := s.arena[off : off+chunkSize]
				magic := binary.LittleEndian.Uint32(chunk[0:4])
				nextIdx = binary.LittleEndian.Uint16(chunk[4:6])
				reserved := binary.LittleEndian.Uint16(chunk[6:8])
				if magic != freeChunkMagic || reserved != 0 || (nextIdx != freeListNil && nextIdx >= maxChunks) {
					corrupt = true
				}
			}
			if corrupt {
				if n > 0 {
					s.rollbackCentralPopExcludingLocked(slabIdx, class, dst[:n])
				}
				s.quarantineSlabLocked(cp, slabIdx)
				cp.mu.Unlock()
				return 0, ErrCorruptFreeChunk
			}
			sd.freeHead = nextIdx
			item.chunkIdx = chunkIdx
			if s.poisonOnFree {
				item.poisonStart = 8
				item.poisonEnd = uint32(chunkSize)
			}
		} else {
			if sd.bumpIdx >= maxChunks {
				break
			}
			chunkIdx := sd.bumpIdx
			sd.bumpIdx++
			item.chunkIdx = chunkIdx
			if s.poisonOnFree && sd.poisonedBytes > 0 {
				chunkOff := int(chunkIdx) * chunkSize
				if chunkOff < sd.poisonedBytes {
					end := chunkOff + chunkSize
					if end > sd.poisonedBytes {
						end = sd.poisonedBytes
					}
					item.poisonStart = 0
					item.poisonEnd = uint32(end - chunkOff)
				}
			}
		}

		sd.liveCount++
		dst[n] = item
		n++
	}

	if sd.liveCount == maxChunks && sd.inPartial {
		s.unlinkPartialLocked(cp, slabIdx)
	}
	cp.mu.Unlock()

	if n == 0 {
		return 0, ErrOutOfMemory
	}
	return n, nil
}

// returnBatchToCentral returns one or more unallocated chunks to class's
// central pool. When ensurePoisoned is true and poisonOnFree is enabled, any
// unpoisoned tail [max(8, item.poisonEnd) : chunkSize] of virgin or partially
// poisoned chunks is poison-filled outside cp.mu before being linked onto
// sd.freeHead and before empty-slab return advances sd.poisonedBytes.
func (s *SlabAllocator) returnBatchToCentral(class int, items []cachedChunk, ensurePoisoned bool) {
	if len(items) == 0 {
		return
	}
	chunkSize := SizeClasses[class]

	if ensurePoisoned && s.poisonOnFree {
		for i := range items {
			if s.slabs[items[i].slabIdx].quarantined.Load() {
				continue
			}
			if items[i].poisonEnd < uint32(chunkSize) {
				off := int(items[i].slabIdx)*SlabSize + int(items[i].chunkIdx)*chunkSize
				fillStart := int(items[i].poisonEnd)
				if fillStart < 8 {
					fillStart = 8
				}
				sys.PoisonFill(s.arena[off+fillStart : off+chunkSize])
				items[i].poisonStart = 8
				items[i].poisonEnd = uint32(chunkSize)
			}
		}
	}

	var emptiedBuf [localCacheCap]emptiedSlab
	emptied := emptiedBuf[:0]

	cp := &s.classes[class]
	cp.mu.Lock()
	returnedToPartial := false
	for _, item := range items {
		slabIdx := int32(item.slabIdx)
		sd := &s.slabs[slabIdx]
		if sd.quarantined.Load() {
			if sd.liveCount > 0 {
				sd.liveCount--
			}
			continue
		}
		off := int(slabIdx)*SlabSize + int(item.chunkIdx)*chunkSize
		chunk := s.arena[off : off+chunkSize]

		binary.LittleEndian.PutUint32(chunk[0:4], freeChunkMagic)
		binary.LittleEndian.PutUint16(chunk[4:6], sd.freeHead)
		binary.LittleEndian.PutUint16(chunk[6:8], 0)
		sd.freeHead = item.chunkIdx

		sd.liveCount--
		if sd.liveCount == 0 {
			if sd.inPartial {
				s.unlinkPartialLocked(cp, slabIdx)
			}
			oldBump := sd.bumpIdx
			sd.bumpIdx = 0
			sd.freeHead = freeListNil
			sd.lastClass = int8(class)
			sd.class.Store(-1)
			cp.assignedSlabs.Add(-1)
			emptied = append(emptied, emptiedSlab{slabIdx: slabIdx, oldBump: oldBump})
		} else {
			if !sd.inPartial {
				s.linkPartialLocked(cp, slabIdx)
			}
			returnedToPartial = true
		}
	}
	cp.mu.Unlock()
	if returnedToPartial {
		if bit := uint32(1) << uint(class); s.exhaustedClassMask.Load()&bit != 0 {
			s.exhaustedClassMask.And(^bit)
		}
	}

	for _, es := range emptied {
		sd := &s.slabs[es.slabIdx]
		if s.poisonOnFree && es.oldBump > 0 {
			// Every chunk in [0..oldBump-1] already has [8:chunkSize] poisoned;
			// overwrite only the 8-byte free-list headers with PoisonPattern so
			// [0 : oldBump*chunkSize] is contiguously poisoned for reuse in any
			// size class without disturbing any write-after-free corruption in [8:].
			slabBase := int(es.slabIdx) * SlabSize
			for c := uint16(0); c < es.oldBump; c++ {
				hOff := slabBase + int(c)*chunkSize
				sys.PoisonFill(s.arena[hOff : hOff+8])
			}
			usedBytes := int(es.oldBump) * chunkSize
			if usedBytes > sd.poisonedBytes {
				sd.poisonedBytes = usedBytes
			}
		}
		s.pushFreeSlab(es.slabIdx, class)
	}
}

// rawChunkForTest returns the raw arena bytes for a decoded handle even after
// free, used only by unit tests verifying PoisonOnFree.
func (s *SlabAllocator) rawChunkForTest(h SlabHandle) []byte {
	s.lifecycleMu.RLock(0)
	defer s.lifecycleMu.RUnlock(0)
	if s.closed.Load() {
		return nil
	}
	class, slabIdx, chunkIdx, _, ok := decodeHandle(h)
	if !ok || int(slabIdx) >= s.numSlabs || chunkIdx >= chunksPerSlab[class] {
		return nil
	}
	chunkSize := SizeClasses[class]
	off := int(slabIdx)*SlabSize + int(chunkIdx)*chunkSize
	return s.arena[off : off+chunkSize]
}

func (s *SlabAllocator) unlinkFreeSlabLocked(idx int32) {
	sd := &s.slabs[idx]
	if sd.prevSlab != slabListNil {
		s.slabs[sd.prevSlab].nextSlab = sd.nextSlab
	} else {
		s.freeSlabHead = sd.nextSlab
	}
	if sd.nextSlab != slabListNil {
		s.slabs[sd.nextSlab].prevSlab = sd.prevSlab
	} else {
		s.freeSlabTail = sd.prevSlab
	}
	sd.prevSlab = slabListNil
	sd.nextSlab = slabListNil
	s.freeSlabCount--
	s.freeSlabsAtomic.Store(int32(s.freeSlabCount))
}

func (s *SlabAllocator) pushFreeSlabHeadLocked(idx int32) {
	sd := &s.slabs[idx]
	sd.prevSlab = slabListNil
	sd.nextSlab = s.freeSlabHead
	if s.freeSlabHead != slabListNil {
		s.slabs[s.freeSlabHead].prevSlab = idx
	} else {
		s.freeSlabTail = idx
	}
	s.freeSlabHead = idx
	s.freeSlabCount++
	s.freeSlabsAtomic.Store(int32(s.freeSlabCount))
}

func (s *SlabAllocator) pushFreeSlabTailLocked(idx int32) {
	sd := &s.slabs[idx]
	sd.nextSlab = slabListNil
	sd.prevSlab = s.freeSlabTail
	if s.freeSlabTail != slabListNil {
		s.slabs[s.freeSlabTail].nextSlab = idx
	} else {
		s.freeSlabHead = idx
	}
	s.freeSlabTail = idx
	s.freeSlabCount++
	s.freeSlabsAtomic.Store(int32(s.freeSlabCount))
}

func (s *SlabAllocator) activeSlabsLocked() int {
	return s.numSlabs - s.freeSlabCount
}

func (s *SlabAllocator) activeSlabs() int64 {
	return int64(s.numSlabs) - int64(s.freeSlabsAtomic.Load())
}

func (s *SlabAllocator) popFreeSlab(class int, force bool) (int32, bool) {
	s.centralMu.Lock()
	defer s.centralMu.Unlock()
	return s.popFreeSlabLocked(class, force)
}

func (s *SlabAllocator) popFreeSlabLocked(class int, force bool) (int32, bool) {
	if !force {
		if int64(s.activeSlabsLocked()) >= s.maxActiveSlabs.Load() {
			return slabListNil, false
		}
		if class >= numCachedClasses && s.maxOverflowBytes > 0 {
			if int64(s.overflowSlabs+1)*int64(SlabSize) > s.maxOverflowBytes {
				return slabListNil, false
			}
		}
	}
	if s.freeSlabHead == slabListNil {
		return slabListNil, false
	}
	idx := s.freeSlabHead
	s.unlinkFreeSlabLocked(idx)
	if s.slabs[idx].released {
		s.slabs[idx].released = false
		if s.releasedSlabs > 0 {
			s.releasedSlabs--
		}
	}
	if class >= numCachedClasses {
		s.overflowSlabs++
		s.overflowSlabsAtomic.Store(int32(s.overflowSlabs))
	}
	return idx, true
}

func (s *SlabAllocator) pushFreeSlab(idx int32, fromClass int) {
	s.centralMu.Lock()
	if fromClass >= numCachedClasses && s.overflowSlabs > 0 {
		s.overflowSlabs--
		s.overflowSlabsAtomic.Store(int32(s.overflowSlabs))
	}
	s.pushFreeSlabHeadLocked(idx)
	if int64(s.activeSlabsLocked()) < s.maxActiveSlabs.Load() {
		clearMask := uint32((1 << numCachedClasses) - 1)
		if s.maxOverflowBytes == 0 || int64(s.overflowSlabs+1)*int64(SlabSize) <= s.maxOverflowBytes {
			clearMask = uint32((1 << NumSizeClasses) - 1)
		}
		if s.exhaustedClassMask.Load()&clearMask != 0 {
			s.exhaustedClassMask.And(^clearMask)
		}
	}
	s.centralMu.Unlock()
}

func (s *SlabAllocator) linkPartialLocked(cp *classPool, idx int32) {
	sd := &s.slabs[idx]
	sd.prevSlab = slabListNil
	sd.nextSlab = cp.partialHead
	if cp.partialHead != slabListNil {
		s.slabs[cp.partialHead].prevSlab = idx
	}
	cp.partialHead = idx
	cp.hasPartial.Store(true)
	sd.inPartial = true
}

func (s *SlabAllocator) unlinkPartialLocked(cp *classPool, idx int32) {
	sd := &s.slabs[idx]
	if sd.prevSlab != slabListNil {
		s.slabs[sd.prevSlab].nextSlab = sd.nextSlab
	} else {
		cp.partialHead = sd.nextSlab
		cp.hasPartial.Store(cp.partialHead != slabListNil)
	}
	if sd.nextSlab != slabListNil {
		s.slabs[sd.nextSlab].prevSlab = sd.prevSlab
	}
	sd.prevSlab = slabListNil
	sd.nextSlab = slabListNil
	sd.inPartial = false
}
