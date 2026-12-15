package cold

import (
	"fmt"
	"os"
	"unsafe"

	"github.com/cespare/xxhash/v2"
	"github.com/oklog/ulid/v2"
)

const coldIndexNilSlot uint32 = 0xFFFFFFFF

const (
	coldIndexMinCap         = 4
	coldIndexDefaultInitCap = 256
	// maxColdIndexCap keeps 1.25x bucket counts below coldIndexNilSlot and
	// region byte lengths safely within int64.
	maxColdIndexCap = 1 << 28
)

// coldRunBlockEntry is a 24-byte pointer-free off-heap entry mapping a runID to
// one non-recycled standard cold blockID.
type coldRunBlockEntry struct {
	runID    [16]byte
	blockID  uint32
	nextSlot uint32 // 0xFFFFFFFF = nil
}

// Compile-time size assertion: exact 24 bytes, pointer-free.
var _ [24]byte = [unsafe.Sizeof(coldRunBlockEntry{})]byte{}

// coldTombBlockEntry is a 28-byte pointer-free off-heap entry storing the
// maximum tombstone generation for (runID, blockID).
type coldTombBlockEntry struct {
	runID    [16]byte
	blockID  uint32
	gen      uint32
	nextSlot uint32 // 0xFFFFFFFF = nil
}

// Compile-time size assertion: exact 28 bytes, pointer-free.
var _ [28]byte = [unsafe.Sizeof(coldTombBlockEntry{})]byte{}

func coldIndexBucket(runID [16]byte, numBuckets uint32) uint32 {
	h := xxhash.Sum64(runID[:])
	return uint32((uint64(uint32(h>>32)) * uint64(numBuckets)) >> 32)
}

func alignUpOSPage64(n int64) int64 {
	ps := int64(os.Getpagesize())
	if ps <= 0 {
		ps = 4096
	}
	rem := n % ps
	if rem == 0 {
		return n
	}
	return n + (ps - rem)
}

func coldIndexRegionLayout(capacity int, entrySize int) (capU32, numBuckets uint32, entriesBytes, totalBytes int, err error) {
	if capacity < coldIndexMinCap {
		capacity = coldIndexMinCap
	}
	if capacity > maxColdIndexCap {
		return 0, 0, 0, 0, fmt.Errorf("cold: index capacity %d exceeds max %d", capacity, maxColdIndexCap)
	}
	extraBuckets := int64(capacity) / 4
	if extraBuckets < 1 {
		extraBuckets = 1
	}
	numBuckets64 := int64(capacity) + extraBuckets
	entriesBytes64 := int64(capacity) * int64(entrySize)
	bucketsBytes64 := numBuckets64 * 4
	totalBytes64 := alignUpOSPage64(entriesBytes64 + bucketsBytes64)
	if totalBytes64 <= 0 || int64(int(totalBytes64)) != totalBytes64 {
		return 0, 0, 0, 0, fmt.Errorf("cold: index region size overflow for capacity %d", capacity)
	}
	return uint32(capacity), uint32(numBuckets64), int(entriesBytes64), int(totalBytes64), nil
}

// coldRunBlockIndex is a growable off-heap mmap hash table storing unique
// (runID, blockID) pairs for all non-recycled standard cold blocks.
//
// Layout inside region: [entries (cap * 24 B) | buckets (numBuckets * 4 B)],
// rounded up to the OS page size. Zero-value is valid and allocates lazily on
// the first add (or eagerly via init / reset). Callers must serialize access
// externally (Store owns s.mu).
type coldRunBlockIndex struct {
	region     []byte
	entries    []coldRunBlockEntry
	buckets    []uint32
	cap        uint32
	numBuckets uint32
	bumpSlot   uint32
	freeHead   uint32
	count      uint32
}

func (idx *coldRunBlockIndex) init(initialCap int) error {
	if len(idx.region) > 0 {
		if err := idx.close(); err != nil {
			return err
		}
	}
	capU32, numBuckets, entriesBytes, totalBytes, err := coldIndexRegionLayout(initialCap, int(unsafe.Sizeof(coldRunBlockEntry{})))
	if err != nil {
		return err
	}
	region, err := mmapAnon(totalBytes)
	if err != nil {
		return err
	}
	entries := unsafe.Slice((*coldRunBlockEntry)(unsafe.Pointer(&region[0])), capU32)
	buckets := unsafe.Slice((*uint32)(unsafe.Pointer(&region[entriesBytes])), numBuckets)
	for i := range buckets {
		buckets[i] = coldIndexNilSlot
	}
	idx.region = region
	idx.entries = entries
	idx.buckets = buckets
	idx.cap = capU32
	idx.numBuckets = numBuckets
	idx.bumpSlot = 0
	idx.freeHead = coldIndexNilSlot
	idx.count = 0
	return nil
}

// grow doubles capacity when freeHead == coldIndexNilSlot && bumpSlot == cap.
// Because every slot in [0, cap) is live at that point, entries can be copied
// verbatim and re-linked into freshly sized Lemire buckets.
func (idx *coldRunBlockIndex) grow() error {
	curCap := int(idx.cap)
	if curCap >= maxColdIndexCap {
		return fmt.Errorf("cold: index capacity %d reached max %d", curCap, maxColdIndexCap)
	}
	newCap := curCap * 2
	if newCap <= curCap || newCap > maxColdIndexCap {
		newCap = maxColdIndexCap
	}
	capU32, numBuckets, entriesBytes, totalBytes, err := coldIndexRegionLayout(newCap, int(unsafe.Sizeof(coldRunBlockEntry{})))
	if err != nil {
		return err
	}
	newRegion, err := mmapAnon(totalBytes)
	if err != nil {
		return err
	}
	newEntries := unsafe.Slice((*coldRunBlockEntry)(unsafe.Pointer(&newRegion[0])), capU32)
	newBuckets := unsafe.Slice((*uint32)(unsafe.Pointer(&newRegion[entriesBytes])), numBuckets)
	for i := range newBuckets {
		newBuckets[i] = coldIndexNilSlot
	}

	copy(newEntries[:idx.bumpSlot], idx.entries[:idx.bumpSlot])
	for s := uint32(0); s < idx.bumpSlot; s++ {
		e := &newEntries[s]
		b := coldIndexBucket(e.runID, numBuckets)
		e.nextSlot = newBuckets[b]
		newBuckets[b] = s
	}

	oldRegion := idx.region
	idx.region = newRegion
	idx.entries = newEntries
	idx.buckets = newBuckets
	idx.cap = capU32
	idx.numBuckets = numBuckets
	_ = munmapAnon(oldRegion)
	return nil
}

func (idx *coldRunBlockIndex) add(runID ulid.ULID, blockID uint32) error {
	if idx.cap == 0 {
		if err := idx.init(coldIndexDefaultInitCap); err != nil {
			return err
		}
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		if e.runID == runID && e.blockID == blockID {
			return nil
		}
		s = e.nextSlot
	}

	var slot uint32
	if idx.freeHead != coldIndexNilSlot {
		slot = idx.freeHead
		idx.freeHead = idx.entries[slot].nextSlot
	} else {
		if idx.bumpSlot == idx.cap {
			if err := idx.grow(); err != nil {
				return err
			}
			b = coldIndexBucket(runID, idx.numBuckets)
		}
		slot = idx.bumpSlot
		idx.bumpSlot++
	}

	idx.entries[slot] = coldRunBlockEntry{
		runID:    runID,
		blockID:  blockID,
		nextSlot: idx.buckets[b],
	}
	idx.buckets[b] = slot
	idx.count++
	return nil
}

func (idx *coldRunBlockIndex) remove(runID ulid.ULID, blockID uint32) bool {
	if idx.count == 0 || idx.numBuckets == 0 {
		return false
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	prev := coldIndexNilSlot
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		next := e.nextSlot
		if e.runID == runID && e.blockID == blockID {
			if prev == coldIndexNilSlot {
				idx.buckets[b] = next
			} else {
				idx.entries[prev].nextSlot = next
			}
			idx.entries[s] = coldRunBlockEntry{nextSlot: idx.freeHead}
			idx.freeHead = s
			idx.count--
			return true
		}
		prev = s
		s = next
	}
	return false
}

func (idx *coldRunBlockIndex) has(runID ulid.ULID) bool {
	if idx.count == 0 || idx.numBuckets == 0 {
		return false
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		if e.runID == runID {
			return true
		}
		s = e.nextSlot
	}
	return false
}

func (idx *coldRunBlockIndex) blockIDs(runID ulid.ULID, dst []uint32) []uint32 {
	if idx.count == 0 || idx.numBuckets == 0 {
		return dst
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		if e.runID == runID {
			dst = append(dst, e.blockID)
		}
		s = e.nextSlot
	}
	return dst
}

func (idx *coldRunBlockIndex) len() int {
	return int(idx.count)
}

func (idx *coldRunBlockIndex) allocatedBytes() int64 {
	return int64(len(idx.region))
}

func (idx *coldRunBlockIndex) reset(initialCap int) error {
	if err := idx.close(); err != nil {
		return err
	}
	if initialCap <= 0 {
		return nil
	}
	return idx.init(initialCap)
}

func (idx *coldRunBlockIndex) close() error {
	var err error
	if len(idx.region) > 0 {
		err = munmapAnon(idx.region)
	}
	idx.region = nil
	idx.entries = nil
	idx.buckets = nil
	idx.cap = 0
	idx.numBuckets = 0
	idx.bumpSlot = 0
	idx.freeHead = coldIndexNilSlot
	idx.count = 0
	return err
}

// coldTombBlockIndex is a growable off-heap mmap hash table storing the maximum
// durable tombstone generation per (runID, blockID) across non-recycled blocks.
//
// Layout inside region: [entries (cap * 28 B) | buckets (numBuckets * 4 B)],
// rounded up to the OS page size. Zero-value is valid and allocates lazily on
// the first upsert (or eagerly via init / reset). Callers must serialize access
// externally (Store owns s.mu).
type coldTombBlockIndex struct {
	region     []byte
	entries    []coldTombBlockEntry
	buckets    []uint32
	cap        uint32
	numBuckets uint32
	bumpSlot   uint32
	freeHead   uint32
	count      uint32
}

func (idx *coldTombBlockIndex) init(initialCap int) error {
	if len(idx.region) > 0 {
		if err := idx.close(); err != nil {
			return err
		}
	}
	capU32, numBuckets, entriesBytes, totalBytes, err := coldIndexRegionLayout(initialCap, int(unsafe.Sizeof(coldTombBlockEntry{})))
	if err != nil {
		return err
	}
	region, err := mmapAnon(totalBytes)
	if err != nil {
		return err
	}
	entries := unsafe.Slice((*coldTombBlockEntry)(unsafe.Pointer(&region[0])), capU32)
	buckets := unsafe.Slice((*uint32)(unsafe.Pointer(&region[entriesBytes])), numBuckets)
	for i := range buckets {
		buckets[i] = coldIndexNilSlot
	}
	idx.region = region
	idx.entries = entries
	idx.buckets = buckets
	idx.cap = capU32
	idx.numBuckets = numBuckets
	idx.bumpSlot = 0
	idx.freeHead = coldIndexNilSlot
	idx.count = 0
	return nil
}

func (idx *coldTombBlockIndex) grow() error {
	curCap := int(idx.cap)
	if curCap >= maxColdIndexCap {
		return fmt.Errorf("cold: index capacity %d reached max %d", curCap, maxColdIndexCap)
	}
	newCap := curCap * 2
	if newCap <= curCap || newCap > maxColdIndexCap {
		newCap = maxColdIndexCap
	}
	capU32, numBuckets, entriesBytes, totalBytes, err := coldIndexRegionLayout(newCap, int(unsafe.Sizeof(coldTombBlockEntry{})))
	if err != nil {
		return err
	}
	newRegion, err := mmapAnon(totalBytes)
	if err != nil {
		return err
	}
	newEntries := unsafe.Slice((*coldTombBlockEntry)(unsafe.Pointer(&newRegion[0])), capU32)
	newBuckets := unsafe.Slice((*uint32)(unsafe.Pointer(&newRegion[entriesBytes])), numBuckets)
	for i := range newBuckets {
		newBuckets[i] = coldIndexNilSlot
	}

	copy(newEntries[:idx.bumpSlot], idx.entries[:idx.bumpSlot])
	for s := uint32(0); s < idx.bumpSlot; s++ {
		e := &newEntries[s]
		b := coldIndexBucket(e.runID, numBuckets)
		e.nextSlot = newBuckets[b]
		newBuckets[b] = s
	}

	oldRegion := idx.region
	idx.region = newRegion
	idx.entries = newEntries
	idx.buckets = newBuckets
	idx.cap = capU32
	idx.numBuckets = numBuckets
	_ = munmapAnon(oldRegion)
	return nil
}

func (idx *coldTombBlockIndex) upsert(runID ulid.ULID, blockID uint32, gen uint32) error {
	if idx.cap == 0 {
		if err := idx.init(coldIndexDefaultInitCap); err != nil {
			return err
		}
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		if e.runID == runID && e.blockID == blockID {
			if gen > e.gen {
				e.gen = gen
			}
			return nil
		}
		s = e.nextSlot
	}

	var slot uint32
	if idx.freeHead != coldIndexNilSlot {
		slot = idx.freeHead
		idx.freeHead = idx.entries[slot].nextSlot
	} else {
		if idx.bumpSlot == idx.cap {
			if err := idx.grow(); err != nil {
				return err
			}
			b = coldIndexBucket(runID, idx.numBuckets)
		}
		slot = idx.bumpSlot
		idx.bumpSlot++
	}

	idx.entries[slot] = coldTombBlockEntry{
		runID:    runID,
		blockID:  blockID,
		gen:      gen,
		nextSlot: idx.buckets[b],
	}
	idx.buckets[b] = slot
	idx.count++
	return nil
}

func (idx *coldTombBlockIndex) remove(runID ulid.ULID, blockID uint32) bool {
	if idx.count == 0 || idx.numBuckets == 0 {
		return false
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	prev := coldIndexNilSlot
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		next := e.nextSlot
		if e.runID == runID && e.blockID == blockID {
			if prev == coldIndexNilSlot {
				idx.buckets[b] = next
			} else {
				idx.entries[prev].nextSlot = next
			}
			idx.entries[s] = coldTombBlockEntry{nextSlot: idx.freeHead}
			idx.freeHead = s
			idx.count--
			return true
		}
		prev = s
		s = next
	}
	return false
}

func (idx *coldTombBlockIndex) maxGenOK(runID ulid.ULID) (uint32, bool) {
	if idx.count == 0 || idx.numBuckets == 0 {
		return 0, false
	}
	var m uint32
	found := false
	b := coldIndexBucket(runID, idx.numBuckets)
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		if e.runID == runID {
			if !found || e.gen > m {
				m = e.gen
			}
			found = true
		}
		s = e.nextSlot
	}
	return m, found
}

func (idx *coldTombBlockIndex) maxGen(runID ulid.ULID) uint32 {
	m, _ := idx.maxGenOK(runID)
	return m
}

func (idx *coldTombBlockIndex) forEach(runID ulid.ULID, fn func(blockID uint32, gen uint32) bool) {
	if idx.count == 0 || idx.numBuckets == 0 {
		return
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		if e.runID == runID {
			if !fn(e.blockID, e.gen) {
				return
			}
		}
		s = e.nextSlot
	}
}

// forEachUniqueInBucket emits each distinct runID in bucket b exactly once with
// its maximum tombstone generation across all entries in that bucket chain.
// Because every entry for the same runID hashes to the same bucket b, deduping
// against earlier nodes in the same short chain requires O(1) extra memory and
// zero Go heap allocations.
func (idx *coldTombBlockIndex) forEachUniqueInBucket(b uint32, fn func(runID ulid.ULID, maxGen uint32) error) error {
	head := idx.buckets[b]
	for s := head; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		dup := false
		for prev := head; prev != s; {
			pe := &idx.entries[prev]
			if pe.runID == e.runID {
				dup = true
				break
			}
			prev = pe.nextSlot
		}
		if !dup {
			maxG := e.gen
			for tail := e.nextSlot; tail != coldIndexNilSlot; {
				te := &idx.entries[tail]
				if te.runID == e.runID && te.gen > maxG {
					maxG = te.gen
				}
				tail = te.nextSlot
			}
			if err := fn(ulid.ULID(e.runID), maxG); err != nil {
				return err
			}
		}
		s = e.nextSlot
	}
	return nil
}

// forEachUnique visits every distinct runID present in idx exactly once with
// its maximum tombstone generation across all blocks, using zero extra memory.
func (idx *coldTombBlockIndex) forEachUnique(fn func(runID ulid.ULID, maxGen uint32) error) error {
	if idx.count == 0 || idx.numBuckets == 0 {
		return nil
	}
	for b := uint32(0); b < idx.numBuckets; b++ {
		if idx.buckets[b] == coldIndexNilSlot {
			continue
		}
		if err := idx.forEachUniqueInBucket(b, fn); err != nil {
			return err
		}
	}
	return nil
}

func (idx *coldTombBlockIndex) len() int {
	return int(idx.count)
}

func (idx *coldTombBlockIndex) allocatedBytes() int64 {
	return int64(len(idx.region))
}

func (idx *coldTombBlockIndex) reset(initialCap int) error {
	if err := idx.close(); err != nil {
		return err
	}
	if initialCap <= 0 {
		return nil
	}
	return idx.init(initialCap)
}

func (idx *coldTombBlockIndex) close() error {
	var err error
	if len(idx.region) > 0 {
		err = munmapAnon(idx.region)
	}
	idx.region = nil
	idx.entries = nil
	idx.buckets = nil
	idx.cap = 0
	idx.numBuckets = 0
	idx.bumpSlot = 0
	idx.freeHead = coldIndexNilSlot
	idx.count = 0
	return err
}

// recCand contains a candidate live run record discovered during startup recovery
// (always RecNormalRun or RecManifest).
type recCand struct {
	blockID    uint32
	blockEpoch uint64
	pageOff    uint16
	pageCnt    uint16
	recordType RecordType
	hasSeq     bool
	generation uint32
	writeSeq   uint64
	summary    Summary
}

const (
	coldRecCandNilSlot    uint32 = 0x3FFFFFFF
	coldRecCandNextMask   uint32 = 0x3FFFFFFF
	coldRecCandHasSeqBit  uint32 = 1 << 30
	coldRecCandDeletedBit uint32 = 1 << 31
)

// coldRecCandEntry is a 64-byte (1 cache line) pointer-free off-heap entry
// storing the best recovery candidate for a runID during Store.Recover /
// Store.RecoverInto.
type coldRecCandEntry struct {
	runID        [16]byte // [0..16)
	loc          ColdLoc  // [16..24) embeds blockID, pageOff, pageCnt, isManifest, blockGen
	blockEpoch   uint64   // [24..32)
	writeSeq     uint64   // [32..40)
	summary      Summary  // [40..56) 16 B
	generation   uint32   // [56..60)
	nextAndFlags uint32   // [60..64) [deleted:1][hasSeq:1][nextSlot:30] (coldRecCandNilSlot = 0x3FFFFFFF)
}

// Compile-time size assertion: exact 64 bytes (1 cache line), pointer-free.
var _ [64]byte = [unsafe.Sizeof(coldRecCandEntry{})]byte{}

func (e *coldRecCandEntry) setCand(rc recCand, nextSlot uint32) {
	e.loc = EncodeColdLoc(
		rc.blockID,
		rc.pageOff,
		rc.pageCnt,
		rc.recordType == RecManifest,
		epochToBlockGen(rc.blockEpoch),
	)
	e.blockEpoch = rc.blockEpoch
	e.writeSeq = rc.writeSeq
	e.summary = rc.summary
	e.generation = rc.generation
	flags := nextSlot & coldRecCandNextMask
	if rc.hasSeq {
		flags |= coldRecCandHasSeqBit
	}
	e.nextAndFlags = flags
}

func (e *coldRecCandEntry) toRecCand() recCand {
	blockID, pageOff, pageCnt, isMan, _ := DecodeColdLoc(e.loc)
	rt := RecNormalRun
	if isMan {
		rt = RecManifest
	}
	return recCand{
		blockID:    blockID,
		blockEpoch: e.blockEpoch,
		pageOff:    pageOff,
		pageCnt:    pageCnt,
		recordType: rt,
		hasSeq:     (e.nextAndFlags & coldRecCandHasSeqBit) != 0,
		generation: e.generation,
		writeSeq:   e.writeSeq,
		summary:    e.summary,
	}
}

// coldRecCandIndex is a temporary growable off-heap mmap hash table storing the
// winning recovery candidate per runID during Recover / RecoverInto.
//
// Layout inside region: [entries (cap * 64 B) | buckets (numBuckets * 4 B)],
// rounded up to the OS page size. Zero-value is valid and allocates lazily on
// the first insert (or eagerly via init / reset). Callers MUST defer close()
// so the temporary mapping is always released before recovery returns.
type coldRecCandIndex struct {
	region     []byte
	entries    []coldRecCandEntry
	buckets    []uint32
	cap        uint32
	numBuckets uint32
	bumpSlot   uint32
	liveCount  uint32
}

func (idx *coldRecCandIndex) init(initialCap int) error {
	if len(idx.region) > 0 {
		if err := idx.close(); err != nil {
			return err
		}
	}
	capU32, numBuckets, entriesBytes, totalBytes, err := coldIndexRegionLayout(initialCap, int(unsafe.Sizeof(coldRecCandEntry{})))
	if err != nil {
		return err
	}
	region, err := mmapAnon(totalBytes)
	if err != nil {
		return err
	}
	entries := unsafe.Slice((*coldRecCandEntry)(unsafe.Pointer(&region[0])), capU32)
	buckets := unsafe.Slice((*uint32)(unsafe.Pointer(&region[entriesBytes])), numBuckets)
	for i := range buckets {
		buckets[i] = coldRecCandNilSlot
	}
	idx.region = region
	idx.entries = entries
	idx.buckets = buckets
	idx.cap = capU32
	idx.numBuckets = numBuckets
	idx.bumpSlot = 0
	idx.liveCount = 0
	return nil
}

// grow doubles capacity and compacts live (non-deleted) entries into freshly
// sized Lemire buckets.
func (idx *coldRecCandIndex) grow() error {
	curCap := int(idx.cap)
	if curCap >= maxColdIndexCap {
		return fmt.Errorf("cold: index capacity %d reached max %d", curCap, maxColdIndexCap)
	}
	newCap := curCap * 2
	if newCap <= curCap || newCap > maxColdIndexCap {
		newCap = maxColdIndexCap
	}
	capU32, numBuckets, entriesBytes, totalBytes, err := coldIndexRegionLayout(newCap, int(unsafe.Sizeof(coldRecCandEntry{})))
	if err != nil {
		return err
	}
	newRegion, err := mmapAnon(totalBytes)
	if err != nil {
		return err
	}
	newEntries := unsafe.Slice((*coldRecCandEntry)(unsafe.Pointer(&newRegion[0])), capU32)
	newBuckets := unsafe.Slice((*uint32)(unsafe.Pointer(&newRegion[entriesBytes])), numBuckets)
	for i := range newBuckets {
		newBuckets[i] = coldRecCandNilSlot
	}

	var dst uint32
	for s := uint32(0); s < idx.bumpSlot; s++ {
		src := &idx.entries[s]
		if (src.nextAndFlags & coldRecCandDeletedBit) != 0 {
			continue
		}
		e := &newEntries[dst]
		*e = *src
		b := coldIndexBucket(e.runID, numBuckets)
		flags := e.nextAndFlags &^ coldRecCandNextMask
		e.nextAndFlags = flags | (newBuckets[b] & coldRecCandNextMask)
		newBuckets[b] = dst
		dst++
	}

	oldRegion := idx.region
	idx.region = newRegion
	idx.entries = newEntries
	idx.buckets = newBuckets
	idx.cap = capU32
	idx.numBuckets = numBuckets
	idx.bumpSlot = dst
	_ = munmapAnon(oldRegion)
	return nil
}

func (idx *coldRecCandIndex) lookup(runID ulid.ULID) (uint32, bool) {
	if idx.liveCount == 0 || idx.numBuckets == 0 {
		return 0, false
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	for s := idx.buckets[b]; s != coldRecCandNilSlot; {
		e := &idx.entries[s]
		if e.runID == runID {
			if (e.nextAndFlags & coldRecCandDeletedBit) != 0 {
				return 0, false
			}
			return s, true
		}
		s = e.nextAndFlags & coldRecCandNextMask
	}
	return 0, false
}

func (idx *coldRecCandIndex) entryAt(slot uint32) *coldRecCandEntry {
	return &idx.entries[slot]
}

func (idx *coldRecCandIndex) get(runID ulid.ULID) (uint32, recCand, bool) {
	slot, ok := idx.lookup(runID)
	if !ok {
		return 0, recCand{}, false
	}
	return slot, idx.entries[slot].toRecCand(), true
}

func (idx *coldRecCandIndex) insert(runID ulid.ULID, rc recCand) error {
	if idx.cap == 0 {
		if err := idx.init(coldIndexDefaultInitCap); err != nil {
			return err
		}
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	for s := idx.buckets[b]; s != coldRecCandNilSlot; {
		e := &idx.entries[s]
		if e.runID == runID {
			wasDeleted := (e.nextAndFlags & coldRecCandDeletedBit) != 0
			next := e.nextAndFlags & coldRecCandNextMask
			e.setCand(rc, next)
			if wasDeleted {
				idx.liveCount++
			}
			return nil
		}
		s = e.nextAndFlags & coldRecCandNextMask
	}

	if idx.bumpSlot == idx.cap {
		if err := idx.grow(); err != nil {
			return err
		}
		b = coldIndexBucket(runID, idx.numBuckets)
	}
	slot := idx.bumpSlot
	idx.bumpSlot++

	e := &idx.entries[slot]
	e.runID = runID
	e.setCand(rc, idx.buckets[b])
	idx.buckets[b] = slot
	idx.liveCount++
	return nil
}

func (idx *coldRecCandIndex) updateAt(slot uint32, rc recCand) {
	e := &idx.entries[slot]
	wasDeleted := (e.nextAndFlags & coldRecCandDeletedBit) != 0
	next := e.nextAndFlags & coldRecCandNextMask
	e.setCand(rc, next)
	if wasDeleted {
		idx.liveCount++
	}
}

func (idx *coldRecCandIndex) markDeletedAt(slot uint32) {
	e := &idx.entries[slot]
	if (e.nextAndFlags & coldRecCandDeletedBit) == 0 {
		e.nextAndFlags |= coldRecCandDeletedBit
		idx.liveCount--
	}
}

func (idx *coldRecCandIndex) liveLen() int {
	return int(idx.liveCount)
}

func (idx *coldRecCandIndex) hasLive(runID ulid.ULID) bool {
	_, ok := idx.lookup(runID)
	return ok
}

func (idx *coldRecCandIndex) forEachLive(fn func(slot uint32, runID ulid.ULID, rc recCand) error) error {
	if idx.liveCount == 0 {
		return nil
	}
	for s := uint32(0); s < idx.bumpSlot; s++ {
		e := &idx.entries[s]
		if (e.nextAndFlags & coldRecCandDeletedBit) != 0 {
			continue
		}
		if err := fn(s, ulid.ULID(e.runID), e.toRecCand()); err != nil {
			return err
		}
	}
	return nil
}

func (idx *coldRecCandIndex) allocatedBytes() int64 {
	return int64(len(idx.region))
}

func (idx *coldRecCandIndex) reset(initialCap int) error {
	if err := idx.close(); err != nil {
		return err
	}
	if initialCap <= 0 {
		return nil
	}
	return idx.init(initialCap)
}

func (idx *coldRecCandIndex) close() error {
	var err error
	if len(idx.region) > 0 {
		err = munmapAnon(idx.region)
	}
	idx.region = nil
	idx.entries = nil
	idx.buckets = nil
	idx.cap = 0
	idx.numBuckets = 0
	idx.bumpSlot = 0
	idx.liveCount = 0
	return err
}
