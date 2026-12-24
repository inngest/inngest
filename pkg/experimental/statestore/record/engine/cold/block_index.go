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

// coldRunSegEntry is a 32-byte pointer-free off-heap entry mapping a runID to
// one non-recycled coldlog segID.
type coldRunSegEntry struct {
	runID    [16]byte
	segID    uint64
	nextSlot uint32 // 0xFFFFFFFF = nil
	_        uint32
}

// Compile-time size assertion: exact 32 bytes, pointer-free.
var _ [32]byte = [unsafe.Sizeof(coldRunSegEntry{})]byte{}

// coldTombSegEntry is a 32-byte pointer-free off-heap entry storing the
// maximum tombstone generation for (runID, segID).
type coldTombSegEntry struct {
	runID    [16]byte
	segID    uint64
	gen      uint32
	nextSlot uint32 // 0xFFFFFFFF = nil
}

// Compile-time size assertion: exact 32 bytes, pointer-free.
var _ [32]byte = [unsafe.Sizeof(coldTombSegEntry{})]byte{}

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

// coldRunSegIndex is a growable off-heap mmap hash table storing unique
// (runID, segID) pairs for all non-recycled coldlog segments.
//
// Layout inside region: [entries (cap * 32 B) | buckets (numBuckets * 4 B)],
// rounded up to the OS page size. Zero-value is valid and allocates lazily on
// the first add (or eagerly via init / reset). Callers must serialize access
// externally (Store owns s.mu).
type coldRunSegIndex struct {
	region     []byte
	entries    []coldRunSegEntry
	buckets    []uint32
	cap        uint32
	numBuckets uint32
	bumpSlot   uint32
	freeHead   uint32
	count      uint32
}

func (idx *coldRunSegIndex) init(initialCap int) error {
	if len(idx.region) > 0 {
		if err := idx.close(); err != nil {
			return err
		}
	}
	capU32, numBuckets, entriesBytes, totalBytes, err := coldIndexRegionLayout(initialCap, int(unsafe.Sizeof(coldRunSegEntry{})))
	if err != nil {
		return err
	}
	region, err := mmapAnon(totalBytes)
	if err != nil {
		return err
	}
	entries := unsafe.Slice((*coldRunSegEntry)(unsafe.Pointer(&region[0])), capU32)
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

func (idx *coldRunSegIndex) grow() error {
	curCap := int(idx.cap)
	if curCap >= maxColdIndexCap {
		return fmt.Errorf("cold: index capacity %d reached max %d", curCap, maxColdIndexCap)
	}
	newCap := curCap * 2
	if newCap <= curCap || newCap > maxColdIndexCap {
		newCap = maxColdIndexCap
	}
	capU32, numBuckets, entriesBytes, totalBytes, err := coldIndexRegionLayout(newCap, int(unsafe.Sizeof(coldRunSegEntry{})))
	if err != nil {
		return err
	}
	newRegion, err := mmapAnon(totalBytes)
	if err != nil {
		return err
	}
	newEntries := unsafe.Slice((*coldRunSegEntry)(unsafe.Pointer(&newRegion[0])), capU32)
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

func (idx *coldRunSegIndex) add(runID ulid.ULID, segID uint64) error {
	if idx.cap == 0 {
		if err := idx.init(coldIndexDefaultInitCap); err != nil {
			return err
		}
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		if e.runID == runID && e.segID == segID {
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

	idx.entries[slot] = coldRunSegEntry{
		runID:    runID,
		segID:    segID,
		nextSlot: idx.buckets[b],
	}
	idx.buckets[b] = slot
	idx.count++
	return nil
}

func (idx *coldRunSegIndex) remove(runID ulid.ULID, segID uint64) bool {
	if idx.count == 0 || idx.numBuckets == 0 {
		return false
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	prev := coldIndexNilSlot
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		next := e.nextSlot
		if e.runID == runID && e.segID == segID {
			if prev == coldIndexNilSlot {
				idx.buckets[b] = next
			} else {
				idx.entries[prev].nextSlot = next
			}
			idx.entries[s] = coldRunSegEntry{nextSlot: idx.freeHead}
			idx.freeHead = s
			idx.count--
			return true
		}
		prev = s
		s = next
	}
	return false
}

func (idx *coldRunSegIndex) has(runID ulid.ULID) bool {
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

func (idx *coldRunSegIndex) segIDs(runID ulid.ULID, dst []uint64) []uint64 {
	if idx.count == 0 || idx.numBuckets == 0 {
		return dst
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		if e.runID == runID {
			dst = append(dst, e.segID)
		}
		s = e.nextSlot
	}
	return dst
}

func (idx *coldRunSegIndex) len() int {
	return int(idx.count)
}

func (idx *coldRunSegIndex) allocatedBytes() int64 {
	return int64(len(idx.region))
}

func (idx *coldRunSegIndex) reset(initialCap int) error {
	if err := idx.close(); err != nil {
		return err
	}
	if initialCap <= 0 {
		return nil
	}
	return idx.init(initialCap)
}

func (idx *coldRunSegIndex) close() error {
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

// coldTombSegIndex is a growable off-heap mmap hash table storing the maximum
// durable tombstone generation per (runID, segID) across non-recycled segments.
type coldTombSegIndex struct {
	region     []byte
	entries    []coldTombSegEntry
	buckets    []uint32
	cap        uint32
	numBuckets uint32
	bumpSlot   uint32
	freeHead   uint32
	count      uint32
}

func (idx *coldTombSegIndex) init(initialCap int) error {
	if len(idx.region) > 0 {
		if err := idx.close(); err != nil {
			return err
		}
	}
	capU32, numBuckets, entriesBytes, totalBytes, err := coldIndexRegionLayout(initialCap, int(unsafe.Sizeof(coldTombSegEntry{})))
	if err != nil {
		return err
	}
	region, err := mmapAnon(totalBytes)
	if err != nil {
		return err
	}
	entries := unsafe.Slice((*coldTombSegEntry)(unsafe.Pointer(&region[0])), capU32)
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

func (idx *coldTombSegIndex) grow() error {
	curCap := int(idx.cap)
	if curCap >= maxColdIndexCap {
		return fmt.Errorf("cold: index capacity %d reached max %d", curCap, maxColdIndexCap)
	}
	newCap := curCap * 2
	if newCap <= curCap || newCap > maxColdIndexCap {
		newCap = maxColdIndexCap
	}
	capU32, numBuckets, entriesBytes, totalBytes, err := coldIndexRegionLayout(newCap, int(unsafe.Sizeof(coldTombSegEntry{})))
	if err != nil {
		return err
	}
	newRegion, err := mmapAnon(totalBytes)
	if err != nil {
		return err
	}
	newEntries := unsafe.Slice((*coldTombSegEntry)(unsafe.Pointer(&newRegion[0])), capU32)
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

func (idx *coldTombSegIndex) upsert(runID ulid.ULID, segID uint64, gen uint32) error {
	if idx.cap == 0 {
		if err := idx.init(coldIndexDefaultInitCap); err != nil {
			return err
		}
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		if e.runID == runID && e.segID == segID {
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

	idx.entries[slot] = coldTombSegEntry{
		runID:    runID,
		segID:    segID,
		gen:      gen,
		nextSlot: idx.buckets[b],
	}
	idx.buckets[b] = slot
	idx.count++
	return nil
}

func (idx *coldTombSegIndex) remove(runID ulid.ULID, segID uint64) bool {
	if idx.count == 0 || idx.numBuckets == 0 {
		return false
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	prev := coldIndexNilSlot
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		next := e.nextSlot
		if e.runID == runID && e.segID == segID {
			if prev == coldIndexNilSlot {
				idx.buckets[b] = next
			} else {
				idx.entries[prev].nextSlot = next
			}
			idx.entries[s] = coldTombSegEntry{nextSlot: idx.freeHead}
			idx.freeHead = s
			idx.count--
			return true
		}
		prev = s
		s = next
	}
	return false
}

func (idx *coldTombSegIndex) maxGenOK(runID ulid.ULID) (uint32, bool) {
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

func (idx *coldTombSegIndex) maxGen(runID ulid.ULID) uint32 {
	m, _ := idx.maxGenOK(runID)
	return m
}

func (idx *coldTombSegIndex) forEach(runID ulid.ULID, fn func(segID uint64, gen uint32) bool) {
	if idx.count == 0 || idx.numBuckets == 0 {
		return
	}
	b := coldIndexBucket(runID, idx.numBuckets)
	for s := idx.buckets[b]; s != coldIndexNilSlot; {
		e := &idx.entries[s]
		if e.runID == runID {
			if !fn(e.segID, e.gen) {
				return
			}
		}
		s = e.nextSlot
	}
}

func (idx *coldTombSegIndex) forEachUniqueInBucket(b uint32, fn func(runID ulid.ULID, maxGen uint32) error) error {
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

func (idx *coldTombSegIndex) forEachUnique(fn func(runID ulid.ULID, maxGen uint32) error) error {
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

func (idx *coldTombSegIndex) len() int {
	return int(idx.count)
}

func (idx *coldTombSegIndex) allocatedBytes() int64 {
	return int64(len(idx.region))
}

func (idx *coldTombSegIndex) reset(initialCap int) error {
	if err := idx.close(); err != nil {
		return err
	}
	if initialCap <= 0 {
		return nil
	}
	return idx.init(initialCap)
}

func (idx *coldTombSegIndex) close() error {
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
	segID        uint64
	pageOff      uint16
	pageCnt      uint16
	recordType   RecordType
	isOversized  bool
	alignedBytes uint64
	generation   uint32
	summary      Summary
}

func (c recCand) newerThan(other recCand) bool {
	if c.generation != other.generation {
		return c.generation > other.generation
	}
	if c.segID != other.segID {
		return c.segID > other.segID
	}
	return c.pageOff > other.pageOff
}

const (
	coldRecCandNilSlot    uint32 = 0x3FFFFFFF
	coldRecCandNextMask   uint32 = 0x3FFFFFFF
	coldRecCandDeletedBit uint32 = 1 << 31
)

// coldRecCandEntry is a 56-byte pointer-free off-heap entry storing the best
// recovery candidate for a runID during Store.Recover / Store.RecoverInto.
type coldRecCandEntry struct {
	runID        [16]byte // [0..16)
	loc          ColdLoc  // [16..24) embeds segID, pageOff, pageCnt, isManifest, isOversized
	alignedBytes uint64   // [24..32)
	summary      Summary  // [32..48) 16 B
	generation   uint32   // [48..52)
	nextAndFlags uint32   // [52..56) [deleted:1][reserved:1][nextSlot:30]
}

// Compile-time size assertion: exact 56 bytes, pointer-free.
var _ [56]byte = [unsafe.Sizeof(coldRecCandEntry{})]byte{}

func (e *coldRecCandEntry) setCand(rc recCand, nextSlot uint32) {
	e.loc = EncodeColdLoc(
		rc.segID,
		rc.pageOff,
		rc.pageCnt,
		rc.recordType == RecManifest,
		rc.isOversized,
	)
	e.alignedBytes = rc.alignedBytes
	e.summary = rc.summary
	e.generation = rc.generation
	e.nextAndFlags = nextSlot & coldRecCandNextMask
}

func (e *coldRecCandEntry) toRecCand() recCand {
	segID, pageOff, pageCnt, isMan, isOver := DecodeColdLoc(e.loc)
	rt := RecNormalRun
	if isMan {
		rt = RecManifest
	}
	return recCand{
		segID:        segID,
		pageOff:      pageOff,
		pageCnt:      pageCnt,
		recordType:   rt,
		isOversized:  isOver,
		alignedBytes: e.alignedBytes,
		generation:   e.generation,
		summary:      e.summary,
	}
}

// coldRecCandIndex is a temporary growable off-heap mmap hash table storing the
// winning recovery candidate per runID during Recover / RecoverInto.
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

func (idx *coldRecCandIndex) allocatedBytes() int64 {
	return int64(len(idx.region))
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
