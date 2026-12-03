package engine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/oklog/ulid/v2"
)

var (
	// ErrIdemFull is returned when an off-heap idempotency stripe is full of
	// unexpired entries and cannot accept a new key without violating 24h
	// idempotency / tombstone guarantees.
	ErrIdemFull = errors.New("statestore/engine: idempotency store full (all slots hold unexpired entries)")

	// ErrClaimFull is returned when an off-heap finalization claim stripe is
	// full of unexpired claims and cannot accept a new claim without violating
	// single-finalizer guarantees.
	ErrClaimFull = errors.New("statestore/engine: finalization claim store full (all slots hold unexpired claims)")
)

// AuxStats reports point-in-time occupancy, capacity, and fail-closed
// rejection counts for an off-heap auxiliary store (idemStore or claimStore).
type AuxStats struct {
	LiveEntries  int64
	Capacity     int64
	RejectedFull uint64
}

const (
	numAuxStripes  = 1024
	auxStripes     = numAuxStripes
	auxStripeBits  = 10 // log2(numAuxStripes)
	auxStripeMask  = numAuxStripes - 1
	auxMaxSweepPop = 8

	// defaultAuxMaxEntries is the default capacity for idemStore and claimStore
	// (~25 MiB virtual anonymous mmap, demand-paged so untouched pages use 0 RSS).
	defaultAuxMaxEntries = 1 << 18 // 262,144
	maxAuxEntries        = 1 << 28 // ~268M upper bound against int overflow

	// Domain separation tags:
	// - Input domain bytes distinguish every key namespace before hashing.
	// - 2-bit output tags in digest[0] (bits 0..1) make the explicit (SHA-256),
	//   implicit (xxhash), and deleted-run (xxhash) key domains mathematically
	//   disjoint with 126 uniform hash bits.
	auxDomainIdemExplicit  byte = 0x01
	auxDomainIdemImplicit  byte = 0x02
	auxDomainClaimExplicit byte = 0x03
	auxDomainClaimImplicit byte = 0x04
	domainDeletedRun       byte = 0x05

	auxDigestTagMask       byte = 0xFC
	auxDigestTagExplicit   byte = 0x00
	auxDigestTagImplicit   byte = 0x01
	auxDigestTagDeletedRun byte = 0x02

	// Stack buffer size for zero-allocation key digesting:
	// 1B domain + 16B accountID + up to 256B key string.
	auxDigestStackBufSize = 1 + 16 + 256
)

// digestExplicitKey computes a deterministic, collision-free 128-bit digest for
// an explicit key: SHA-256(domain || accountID[16] || keyBytes)[:16] with
// 2-bit domain tag 0x00 in digest[0].
// Zero heap allocations for keys up to 256 bytes.
func digestExplicitKey(domain byte, accountID uuid.UUID, key string) [16]byte {
	needed := 1 + 16 + len(key)
	var sum [32]byte
	if needed <= auxDigestStackBufSize {
		var buf [auxDigestStackBufSize]byte
		buf[0] = domain
		copy(buf[1:17], accountID[:])
		copy(buf[17:needed], key)
		sum = sha256.Sum256(buf[:needed])
	} else {
		buf := make([]byte, needed)
		buf[0] = domain
		copy(buf[1:17], accountID[:])
		copy(buf[17:], key)
		sum = sha256.Sum256(buf)
	}
	var out [16]byte
	copy(out[:], sum[:16])
	out[0] = (out[0] & auxDigestTagMask) | auxDigestTagExplicit
	return out
}

// digestImplicitKey computes a deterministic, fast 128-bit digest for an
// empty-key run namespace using 2-pass xxhash.Sum64 over
// (domain || accountID[16] || fnID[16] || runID[16]) with 2-bit domain tag
// 0x01 in digest[0]. Always zero heap allocations.
func digestImplicitKey(domain byte, accountID uuid.UUID, fnID uuid.UUID, runID ulid.ULID) [16]byte {
	var buf [1 + 16 + 16 + 16]byte
	buf[0] = domain
	copy(buf[1:17], accountID[:])
	copy(buf[17:33], fnID[:])
	copy(buf[33:49], runID[:])
	h1 := xxhash.Sum64(buf[:])
	buf[0] = domain ^ 0x80
	h2 := xxhash.Sum64(buf[:])
	var out [16]byte
	binary.LittleEndian.PutUint64(out[0:8], h1)
	binary.LittleEndian.PutUint64(out[8:16], h2)
	out[0] = (out[0] & auxDigestTagMask) | auxDigestTagImplicit
	return out
}

// digestDeletedRunKey computes a deterministic, fast 128-bit digest for a 24h
// deleted-run tombstone marker using 2-pass xxhash.Sum64 over
// (domain || runID[16]) with 2-bit domain tag 0x02 in digest[0].
// Always zero heap allocations.
func digestDeletedRunKey(domain byte, runID ulid.ULID) [16]byte {
	var buf [1 + 16]byte
	buf[0] = domain
	copy(buf[1:17], runID[:])
	h1 := xxhash.Sum64(buf[:])
	buf[0] = domain ^ 0x80
	h2 := xxhash.Sum64(buf[:])
	var out [16]byte
	binary.LittleEndian.PutUint64(out[0:8], h1)
	binary.LittleEndian.PutUint64(out[8:16], h2)
	out[0] = (out[0] & auxDigestTagMask) | auxDigestTagDeletedRun
	return out
}

func auxStripeIndex(digest [16]byte) int {
	h := binary.LittleEndian.Uint64(digest[8:16])
	return int(h & auxStripeMask)
}

func auxBucketIndex(digest [16]byte, bucketMask uint32) uint32 {
	h := binary.LittleEndian.Uint64(digest[8:16])
	return uint32(h>>auxStripeBits) & bucketMask
}

// auxStripeLayout computes per-stripe slot and bucket counts (with 5-sigma
// balls-into-bins headroom to absorb hash skew across 1024 stripes) and total
// page-aligned mmap size for a 64-byte slot store.
func auxStripeLayout(maxEntries int) (slotsPerStripe int, bucketsPerStripe int, slotsBytes int, totalBytes int, err error) {
	if maxEntries < 0 {
		return 0, 0, 0, 0, fmt.Errorf("engine: invalid aux store capacity %d", maxEntries)
	}
	if maxEntries == 0 {
		maxEntries = defaultAuxMaxEntries
	}
	if maxEntries > maxAuxEntries {
		return 0, 0, 0, 0, fmt.Errorf("engine: aux store capacity %d exceeds max %d", maxEntries, maxAuxEntries)
	}

	mean := float64(maxEntries) / float64(numAuxStripes)
	// Add 5-sigma balls-into-bins headroom so normal hash skew across 1024
	// stripes does not cause premature capacity rejections before maxEntries is
	// reached, while keeping small test capacities (e.g. 64) compact.
	headroom := int(math.Ceil(5.0 * math.Sqrt(mean)))
	slotsPerStripe = int(math.Ceil(mean)) + headroom
	if slotsPerStripe < 4 {
		slotsPerStripe = 4
	}
	if slotsPerStripe > math.MaxInt/2 || uint64(slotsPerStripe) >= uint64(NilSlot) {
		return 0, 0, 0, 0, fmt.Errorf("engine: aux slotsPerStripe %d overflows bounds", slotsPerStripe)
	}

	// Load factor <= 0.5 for fast intrusive bucket chains.
	bucketsPerStripe = nextPow2(slotsPerStripe * 2)
	if bucketsPerStripe == 0 {
		return 0, 0, 0, 0, fmt.Errorf("engine: aux bucketsPerStripe overflows signed int")
	}

	if slotsPerStripe > math.MaxInt/numAuxStripes || bucketsPerStripe > math.MaxInt/numAuxStripes {
		return 0, 0, 0, 0, fmt.Errorf("engine: aux store size overflow")
	}
	totalSlots := numAuxStripes * slotsPerStripe
	totalBuckets := numAuxStripes * bucketsPerStripe
	if totalSlots <= 0 || totalBuckets <= 0 {
		return 0, 0, 0, 0, fmt.Errorf("engine: aux store size overflow")
	}

	if totalSlots > math.MaxInt/64 || totalBuckets > math.MaxInt/4 {
		return 0, 0, 0, 0, fmt.Errorf("engine: aux mmap size overflow")
	}
	slotsBytes = totalSlots * 64
	bucketsBytes := totalBuckets * 4
	if slotsBytes > math.MaxInt-bucketsBytes {
		return 0, 0, 0, 0, fmt.Errorf("engine: aux mmap size overflow")
	}
	rawBytes := slotsBytes + bucketsBytes
	if rawBytes <= 0 || rawBytes > math.MaxInt-4095 {
		return 0, 0, 0, 0, fmt.Errorf("engine: aux mmap size overflow")
	}
	totalBytes = (rawBytes + 4095) &^ 4095
	return slotsPerStripe, bucketsPerStripe, slotsBytes, totalBytes, nil
}

// --- Off-heap Idempotency Store ---

// idemKey is a 128-bit domain-separated digest uniquely identifying an explicit
// Config.Idempotency key (domain 0x01: accountID + key), an implicit empty-key
// run tombstone entry (domain 0x02: accountID + fnID + runID), or a 24h
// deleted-run tombstone marker (domain 0x05: runID). The namespaces are
// strictly disjoint so keys can never collide across domains.
type idemKey [16]byte

func explicitIdemKey(accountID uuid.UUID, key string) idemKey {
	return idemKey(digestExplicitKey(auxDomainIdemExplicit, accountID, key))
}

func implicitIdemKey(accountID uuid.UUID, fnID uuid.UUID, runID ulid.ULID) idemKey {
	return idemKey(digestImplicitKey(auxDomainIdemImplicit, accountID, fnID, runID))
}

func deletedRunIdemKey(runID ulid.ULID) idemKey {
	return idemKey(digestDeletedRunKey(domainDeletedRun, runID))
}

func idemKeyForRun(accountID uuid.UUID, fnID uuid.UUID, runID ulid.ULID, key string) idemKey {
	if key != "" {
		return explicitIdemKey(accountID, key)
	}
	return implicitIdemKey(accountID, fnID, runID)
}

// idemEntry is a 64-byte (single cache line), pointer-free off-heap slot stored
// inside idemStore's contiguous anonymous mmap region.
type idemEntry struct {
	keyDigest   [16]byte  // 0..16
	runID       ulid.ULID // 16..32 ([16]byte, zero pointers)
	expiresAtMS int64     // 32..40
	walLSN      uint64    // 40..48 (WAL LSN backing this entry/tombstone; 0 if none/cold)
	nextBucket  uint32    // 48..52 (NilSlot = end of bucket chain / free list)
	fifoPrev    uint32    // 52..56 (0 = nil, else slotIdx+1)
	fifoNext    uint32    // 56..60 (0 = nil, else slotIdx+1)
	occupied    bool      // 60
	isTombstone bool      // 61
	_           [2]byte   // 62..64
}

// Compile-time assertion: idemEntry MUST be exactly 64 bytes (1 cache line).
var _ [64]byte = [unsafe.Sizeof(idemEntry{})]byte{}

type idemStripe struct {
	mu         sync.Mutex
	owner      *idemStore
	slots      []idemEntry          // slice into idemStore.mmapRegion
	buckets    []uint32             // stores slotIdx+1 (0 = empty), backed by mmapRegion
	entries    map[idemKey]struct{} // ALWAYS nil; zero-alloc compile-compat shim for delete(st.entries, k)
	bucketMask uint32
	bumpSlot   uint32
	freeHead   uint32 // intrusive free list via slots[slot].nextBucket (NilSlot = empty)
	fifoHead   uint32 // oldest entry slot (NilSlot = empty)
	fifoTail   uint32 // newest entry slot (NilSlot = empty)
	liveCount  atomic.Uint32
	_          [32]byte // cache-line padding to prevent false sharing
}

// Compile-time assertion: idemStripe MUST be a multiple of 64 bytes.
var _ [0]byte = [unsafe.Sizeof(idemStripe{}) % 64]byte{}

// idemStore is an off-heap mmap-backed fixed-slot hash table partitioned across
// 1024 cache-line-padded lock stripes with zero Go heap pointers per entry.
type idemStore struct {
	closeMu      sync.Mutex
	mmapRegion   []byte
	stripes      [numAuxStripes]idemStripe
	capacity     int
	rejectedFull atomic.Uint64
	closed       atomic.Bool
}

// newIdemStore allocates an off-heap idemStore with defaultAuxMaxEntries capacity.
func newIdemStore() *idemStore {
	s, err := newIdemStoreWithCap(defaultAuxMaxEntries)
	if err != nil {
		panic(err)
	}
	return s
}

// newIdemStoreWithCap allocates an off-heap idemStore sized for at least
// maxEntries entries (with 5-sigma per-stripe headroom) backed by a single
// contiguous anonymous mmap region.
func newIdemStoreWithCap(maxEntries int) (*idemStore, error) {
	slotsPerStripe, bucketsPerStripe, slotsBytes, totalBytes, err := auxStripeLayout(maxEntries)
	if err != nil {
		return nil, err
	}

	region, err := mmapAnon(totalBytes)
	if err != nil {
		return nil, fmt.Errorf("engine: mmap idem store (%d bytes): %w", totalBytes, err)
	}

	totalSlots := numAuxStripes * slotsPerStripe
	totalBuckets := numAuxStripes * bucketsPerStripe
	allSlots := unsafe.Slice((*idemEntry)(unsafe.Pointer(&region[0])), totalSlots)
	allBuckets := unsafe.Slice((*uint32)(unsafe.Pointer(&region[slotsBytes])), totalBuckets)

	s := &idemStore{
		mmapRegion: region,
		capacity:   totalSlots,
	}
	for i := 0; i < numAuxStripes; i++ {
		sStart := i * slotsPerStripe
		bStart := i * bucketsPerStripe
		s.stripes[i] = idemStripe{
			owner:      s,
			slots:      allSlots[sStart : sStart+slotsPerStripe],
			buckets:    allBuckets[bStart : bStart+bucketsPerStripe],
			bucketMask: uint32(bucketsPerStripe - 1),
			freeHead:   NilSlot,
			fifoHead:   NilSlot,
			fifoTail:   NilSlot,
		}
	}
	return s, nil
}

// Close unmaps the idemStore anonymous mmap region after acquiring every
// stripe's lock so all in-flight operations complete safely. It is idempotent.
func (s *idemStore) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()

	if s.closed.Load() {
		return nil
	}
	s.closed.Store(true)

	for i := range s.stripes {
		s.stripes[i].mu.Lock()
	}
	for i := range s.stripes {
		s.stripes[i].slots = nil
		s.stripes[i].buckets = nil
		s.stripes[i].bumpSlot = 0
		s.stripes[i].freeHead = NilSlot
		s.stripes[i].fifoHead = NilSlot
		s.stripes[i].fifoTail = NilSlot
		s.stripes[i].liveCount.Store(0)
	}
	err := munmapAnon(s.mmapRegion)
	s.mmapRegion = nil
	for i := range s.stripes {
		s.stripes[i].mu.Unlock()
	}
	return err
}

// PreFault eagerly faults all off-heap mmap pages backing idemStore into RSS
// to avoid first-touch minor page-fault latency spikes during hot operations.
// Safe to call concurrently with operations or Close(); no-op after Close().
func (s *idemStore) PreFault() {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()

	if s.closed.Load() || len(s.mmapRegion) == 0 {
		return
	}
	for i := range s.stripes {
		s.stripes[i].mu.Lock()
	}
	prefaultPages(s.mmapRegion)
	for i := range s.stripes {
		s.stripes[i].mu.Unlock()
	}
}

// Capacity returns the total number of off-heap slots across all stripes.
func (s *idemStore) Capacity() int {
	return s.capacity
}

// RejectedFull returns the number of inserts rejected because the target stripe
// was full of unexpired entries.
func (s *idemStore) RejectedFull() uint64 {
	return s.rejectedFull.Load()
}

// Stats returns a point-in-time snapshot of idemStore occupancy, capacity, and
// fail-closed rejection counts.
func (s *idemStore) Stats() AuxStats {
	var live int64
	for i := range s.stripes {
		live += int64(s.stripes[i].liveCount.Load())
	}
	return AuxStats{
		LiveEntries:  live,
		Capacity:     int64(s.capacity),
		RejectedFull: s.rejectedFull.Load(),
	}
}

// LiveCount returns the current number of occupied entries across all stripes.
func (s *idemStore) LiveCount() int64 {
	return s.Stats().LiveEntries
}

func (s *idemStore) stripeForKey(k idemKey) *idemStripe {
	return &s.stripes[auxStripeIndex(k)]
}

// lockStripe locks the stripe owning an explicit idempotency key and returns
// both the locked stripe and its key. Callers must unlock st.mu.
func (s *idemStore) lockStripe(accountID uuid.UUID, key string) (*idemStripe, idemKey) {
	ik := explicitIdemKey(accountID, key)
	st := s.stripeForKey(ik)
	st.mu.Lock()
	return st, ik
}

// lockEmptyStripe locks the stripe owning the empty-key (Config.Idempotency == "")
// 24h tombstone namespace for (accountID, fnID, runID). Callers must unlock st.mu.
func (s *idemStore) lockEmptyStripe(accountID uuid.UUID, fnID uuid.UUID, runID ulid.ULID) (*idemStripe, idemKey) {
	ik := implicitIdemKey(accountID, fnID, runID)
	st := s.stripeForKey(ik)
	st.mu.Lock()
	return st, ik
}

// lockStripeForRun locks the stripe for either the explicit key (when key != "")
// or the implicit empty-key namespace (when key == ""). Callers must unlock st.mu.
func (s *idemStore) lockStripeForRun(accountID uuid.UUID, fnID uuid.UUID, runID ulid.ULID, key string) (*idemStripe, idemKey) {
	ik := idemKeyForRun(accountID, fnID, runID, key)
	st := s.stripeForKey(ik)
	st.mu.Lock()
	return st, ik
}

// lockedIdemStripes holds one or more idemStripe locks acquired in strictly
// ascending stripe-index order to prevent AB-BA lock inversions.
type lockedIdemStripes struct {
	inline [8]*idemStripe
	extra  []*idemStripe
	n      int
}

func (l *lockedIdemStripes) unlock() {
	for i := l.n - 1; i >= 0; i-- {
		if i < len(l.inline) {
			l.inline[i].mu.Unlock()
		} else {
			l.extra[i-len(l.inline)].mu.Unlock()
		}
	}
	l.n = 0
	l.extra = nil
}

// lockStripesSorted locks the unique stripes owning keys in strictly ascending
// stripe-index order. Zero heap allocations for <= 8 keys.
func (s *idemStore) lockStripesSorted(keys []idemKey) lockedIdemStripes {
	var res lockedIdemStripes
	if len(keys) == 0 {
		return res
	}
	if len(keys) == 1 {
		st := s.stripeForKey(keys[0])
		st.mu.Lock()
		res.inline[0] = st
		res.n = 1
		return res
	}
	var stackIdx [8]int
	var idxs []int
	if len(keys) <= len(stackIdx) {
		idxs = stackIdx[:len(keys)]
	} else {
		idxs = make([]int, len(keys))
	}
	for i, k := range keys {
		idxs[i] = auxStripeIndex(k)
	}
	// Insertion sort (tiny N; zero allocations).
	for i := 1; i < len(idxs); i++ {
		v := idxs[i]
		j := i - 1
		for j >= 0 && idxs[j] > v {
			idxs[j+1] = idxs[j]
			j--
		}
		idxs[j+1] = v
	}
	prev := -1
	for _, idx := range idxs {
		if idx == prev {
			continue
		}
		prev = idx
		st := &s.stripes[idx]
		st.mu.Lock()
		if res.n < len(res.inline) {
			res.inline[res.n] = st
		} else {
			res.extra = append(res.extra, st)
		}
		res.n++
	}
	return res
}

func (st *idemStripe) fifoLinkTailLocked(slot uint32) {
	e := &st.slots[slot]
	e.fifoPrev = 0
	e.fifoNext = 0
	if st.fifoTail == NilSlot {
		st.fifoHead = slot
		st.fifoTail = slot
	} else {
		e.fifoPrev = st.fifoTail + 1
		st.slots[st.fifoTail].fifoNext = slot + 1
		st.fifoTail = slot
	}
}

// fifoInsertByExpiryLocked inserts an unlinked slot into st's FIFO list in
// ascending expiresAtMS order (O(1) fast path when already >= tail).
func (st *idemStripe) fifoInsertByExpiryLocked(slot uint32) {
	e := &st.slots[slot]
	e.fifoPrev = 0
	e.fifoNext = 0
	if st.fifoTail == NilSlot {
		st.fifoHead = slot
		st.fifoTail = slot
		return
	}
	if st.slots[st.fifoTail].expiresAtMS <= e.expiresAtMS {
		e.fifoPrev = st.fifoTail + 1
		st.slots[st.fifoTail].fifoNext = slot + 1
		st.fifoTail = slot
		return
	}
	cur := st.fifoTail
	for cur != NilSlot && st.slots[cur].expiresAtMS > e.expiresAtMS {
		prevEnc := st.slots[cur].fifoPrev
		if prevEnc == 0 {
			cur = NilSlot
		} else {
			cur = prevEnc - 1
		}
	}
	if cur == NilSlot {
		oldHead := st.fifoHead
		e.fifoNext = oldHead + 1
		st.slots[oldHead].fifoPrev = slot + 1
		st.fifoHead = slot
		return
	}
	nextEnc := st.slots[cur].fifoNext
	e.fifoPrev = cur + 1
	e.fifoNext = nextEnc
	st.slots[cur].fifoNext = slot + 1
	if nextEnc != 0 {
		st.slots[nextEnc-1].fifoPrev = slot + 1
	} else {
		st.fifoTail = slot
	}
}

func (st *idemStripe) fifoUnlinkLocked(slot uint32) {
	e := &st.slots[slot]
	prevEnc := e.fifoPrev
	nextEnc := e.fifoNext
	if prevEnc != 0 {
		st.slots[prevEnc-1].fifoNext = nextEnc
	} else if st.fifoHead == slot {
		if nextEnc != 0 {
			st.fifoHead = nextEnc - 1
		} else {
			st.fifoHead = NilSlot
		}
	}
	if nextEnc != 0 {
		st.slots[nextEnc-1].fifoPrev = prevEnc
	} else if st.fifoTail == slot {
		if prevEnc != 0 {
			st.fifoTail = prevEnc - 1
		} else {
			st.fifoTail = NilSlot
		}
	}
	e.fifoPrev = 0
	e.fifoNext = 0
}

func (st *idemStripe) findSlotLocked(digest [16]byte) uint32 {
	if len(st.buckets) == 0 {
		return NilSlot
	}
	b := auxBucketIndex(digest, st.bucketMask)
	cur := st.buckets[b]
	for cur != 0 {
		slot := cur - 1
		e := &st.slots[slot]
		if e.occupied && e.keyDigest == digest {
			return slot
		}
		if e.nextBucket == NilSlot {
			break
		}
		cur = e.nextBucket + 1
	}
	return NilSlot
}

func (st *idemStripe) bucketInsertLocked(slot uint32, digest [16]byte) {
	b := auxBucketIndex(digest, st.bucketMask)
	oldHead := st.buckets[b]
	if oldHead == 0 {
		st.slots[slot].nextBucket = NilSlot
	} else {
		st.slots[slot].nextBucket = oldHead - 1
	}
	st.buckets[b] = slot + 1
}

func (st *idemStripe) bucketUnlinkLocked(slot uint32, digest [16]byte) {
	b := auxBucketIndex(digest, st.bucketMask)
	prev := NilSlot
	cur := st.buckets[b]
	for cur != 0 {
		s := cur - 1
		next := st.slots[s].nextBucket
		if s == slot {
			if prev == NilSlot {
				if next == NilSlot {
					st.buckets[b] = 0
				} else {
					st.buckets[b] = next + 1
				}
			} else {
				st.slots[prev].nextBucket = next
			}
			st.slots[slot].nextBucket = NilSlot
			return
		}
		prev = s
		if next == NilSlot {
			break
		}
		cur = next + 1
	}
}

func (st *idemStripe) freeSlotLocked(slot uint32) {
	e := &st.slots[slot]
	if !e.occupied {
		return
	}
	st.bucketUnlinkLocked(slot, e.keyDigest)
	st.fifoUnlinkLocked(slot)
	*e = idemEntry{nextBucket: st.freeHead}
	st.freeHead = slot
	if c := st.liveCount.Load(); c > 0 {
		st.liveCount.Store(c - 1)
	}
}

// unlinkLocked removes ent from the stripe's hash chain, FIFO list, and
// returns its slot to the free list. Preserves source compatibility with
// callers that invoke st.unlinkLocked(existing) followed by delete(st.entries, k).
func (st *idemStripe) unlinkLocked(ent *idemEntry) {
	if ent == nil || len(st.slots) == 0 {
		return
	}
	base := uintptr(unsafe.Pointer(&st.slots[0]))
	ptr := uintptr(unsafe.Pointer(ent))
	const stride = unsafe.Sizeof(idemEntry{})
	if ptr < base {
		return
	}
	diff := ptr - base
	if diff%stride != 0 {
		return
	}
	slot := uint32(diff / stride)
	if int(slot) >= len(st.slots) {
		return
	}
	st.freeSlotLocked(slot)
}

func (st *idemStripe) deleteLocked(k idemKey) bool {
	if len(st.slots) == 0 {
		return false
	}
	slot := st.findSlotLocked(k)
	if slot == NilSlot {
		return false
	}
	st.freeSlotLocked(slot)
	return true
}

func (st *idemStripe) allocSlotLocked(nowMS int64) (uint32, bool) {
	if len(st.slots) == 0 {
		return NilSlot, false
	}
	if st.freeHead != NilSlot {
		slot := st.freeHead
		st.freeHead = st.slots[slot].nextBucket
		st.slots[slot] = idemEntry{nextBucket: NilSlot}
		return slot, true
	}
	if int(st.bumpSlot) < len(st.slots) {
		slot := st.bumpSlot
		st.bumpSlot++
		st.slots[slot] = idemEntry{nextBucket: NilSlot}
		return slot, true
	}
	// Both bump and free list are exhausted: sweep ALL expired entries at the
	// FIFO head (uncapped) to reclaim every genuinely expired slot before
	// rejecting. NEVER evict an unexpired entry.
	if nowMS > 0 {
		st.sweepAllExpiredLocked(nowMS)
	}
	if st.freeHead != NilSlot {
		slot := st.freeHead
		st.freeHead = st.slots[slot].nextBucket
		st.slots[slot] = idemEntry{nextBucket: NilSlot}
		return slot, true
	}
	if st.owner != nil {
		st.owner.rejectedFull.Add(1)
	}
	return NilSlot, false
}

// sweepExpiredLocked pops at most maxPop expired entries from the FIFO head in
// strict O(1). Because TTL is fixed (24h), entries are ordered by expiresAtMS
// and scanning stops at the first non-expired head entry.
func (st *idemStripe) sweepExpiredLocked(nowMS int64, maxPop int) int {
	if len(st.slots) == 0 {
		return 0
	}
	popped := 0
	for popped < maxPop && st.fifoHead != NilSlot {
		slot := st.fifoHead
		if nowMS < st.slots[slot].expiresAtMS {
			break
		}
		st.freeSlotLocked(slot)
		popped++
	}
	return popped
}

// sweepAllExpiredLocked pops every expired entry from the FIFO head without
// cap (used when the stripe is out of free/bump slots).
func (st *idemStripe) sweepAllExpiredLocked(nowMS int64) int {
	if len(st.slots) == 0 {
		return 0
	}
	popped := 0
	for st.fifoHead != NilSlot {
		slot := st.fifoHead
		if nowMS < st.slots[slot].expiresAtMS {
			break
		}
		st.freeSlotLocked(slot)
		popped++
	}
	return popped
}

func (st *idemStripe) getActiveLocked(k idemKey, nowMS int64) *idemEntry {
	if len(st.slots) == 0 {
		return nil
	}
	slot := st.findSlotLocked(k)
	if slot == NilSlot {
		return nil
	}
	ent := &st.slots[slot]
	if nowMS >= ent.expiresAtMS {
		st.freeSlotLocked(slot)
		return nil
	}
	return ent
}

// tryPutLocked sweeps up to auxMaxSweepPop expired entries in O(1), replaces
// any existing entry for k, or allocates a free/expired slot for a fresh 24h
// entry. On the normal monotonic clock path the slot is appended to the FIFO
// tail; if a backward wall-clock step yields an earlier expiry than the tail,
// it inserts by ascending expiresAtMS so FIFO expiry scans remain sorted. If
// the stripe is full of unexpired entries, it sweeps all expired head entries
// and fails closed with ErrIdemFull without evicting any unexpired entry.
func (st *idemStripe) tryPutLocked(k idemKey, runID ulid.ULID, isTombstone bool, nowMS int64) (*idemEntry, error) {
	if len(st.slots) == 0 {
		return nil, ErrArenaClosed
	}
	st.sweepExpiredLocked(nowMS, auxMaxSweepPop)
	expiresAtMS := nowMS + consts.FunctionIdempotencyPeriod.Milliseconds()
	if existingSlot := st.findSlotLocked(k); existingSlot != NilSlot {
		st.fifoUnlinkLocked(existingSlot)
		ent := &st.slots[existingSlot]
		ent.runID = runID
		ent.isTombstone = isTombstone
		ent.expiresAtMS = expiresAtMS
		if st.fifoTail != NilSlot && expiresAtMS < st.slots[st.fifoTail].expiresAtMS {
			st.fifoInsertByExpiryLocked(existingSlot)
		} else {
			st.fifoLinkTailLocked(existingSlot)
		}
		return ent, nil
	}
	slot, ok := st.allocSlotLocked(nowMS)
	if !ok {
		return nil, ErrIdemFull
	}
	ent := &st.slots[slot]
	ent.keyDigest = k
	ent.runID = runID
	ent.expiresAtMS = expiresAtMS
	ent.occupied = true
	ent.isTombstone = isTombstone
	st.bucketInsertLocked(slot, k)
	if st.fifoTail != NilSlot && expiresAtMS < st.slots[st.fifoTail].expiresAtMS {
		st.fifoInsertByExpiryLocked(slot)
	} else {
		st.fifoLinkTailLocked(slot)
	}
	st.liveCount.Store(st.liveCount.Load() + 1)
	return ent, nil
}

// putLocked sweeps up to auxMaxSweepPop expired entries in O(1), replaces any
// existing entry for k, inserts a fresh 24h entry, and links it to the FIFO tail.
// Returns nil if the store is closed or the stripe is full of unexpired entries
// (never evicts an unexpired entry). Callers needing the sentinel error should
// use tryPutLocked.
func (st *idemStripe) putLocked(k idemKey, runID ulid.ULID, isTombstone bool, nowMS int64) *idemEntry {
	ent, err := st.tryPutLocked(k, runID, isTombstone, nowMS)
	if err != nil {
		return nil
	}
	return ent
}

// tombstoneLocked marks an active entry matching (k, runID) as tombstoned while
// preserving its original 24h expiry timestamp and FIFO position.
func (st *idemStripe) tombstoneLocked(k idemKey, runID ulid.ULID, nowMS int64) bool {
	ok, _ := st.tombstoneWithLSNLocked(k, runID, nowMS, 0)
	return ok
}

func (st *idemStripe) tombstoneWithLSNLocked(k idemKey, runID ulid.ULID, nowMS int64, walLSN uint64) (bool, int64) {
	if len(st.slots) == 0 {
		return false, 0
	}
	st.sweepExpiredLocked(nowMS, auxMaxSweepPop)
	if ent := st.getActiveLocked(k, nowMS); ent != nil && ent.runID == runID {
		ent.isTombstone = true
		if walLSN > 0 {
			ent.walLSN = walLSN
		}
		return true, ent.expiresAtMS
	}
	return false, 0
}

// tombstoneLocked marks an active explicit-key entry as tombstoned while the
// caller holds st.mu (enabling atomic idemStripe.mu -> sprig.mu Delete).
func (s *idemStore) tombstoneLocked(st *idemStripe, accountID uuid.UUID, key string, runID ulid.ULID, nowMS int64) bool {
	if key == "" {
		return false
	}
	return st.tombstoneLocked(explicitIdemKey(accountID, key), runID, nowMS)
}

// tombstoneEmptyLocked marks an active empty-key entry as tombstoned while the
// caller holds st.mu (enabling atomic idemStripe.mu -> sprig.mu Delete).
func (s *idemStore) tombstoneEmptyLocked(st *idemStripe, accountID uuid.UUID, fnID uuid.UUID, runID ulid.ULID, nowMS int64) bool {
	return st.tombstoneLocked(implicitIdemKey(accountID, fnID, runID), runID, nowMS)
}

// tombstoneKeyLocked marks an active entry for ik as tombstoned while the
// caller holds st.mu.
func (s *idemStore) tombstoneKeyLocked(st *idemStripe, ik idemKey, runID ulid.ULID, nowMS int64) bool {
	return st.tombstoneLocked(ik, runID, nowMS)
}

// hasFreeSlotLocked reports whether st can accommodate needNew newly allocated
// slots (sweeping all expired head entries if needed) WITHOUT incrementing
// rejectedFull. Caller must hold st.mu.
func (st *idemStripe) hasFreeSlotLocked(needNew int, nowMS int64) bool {
	if needNew <= 0 {
		return true
	}
	if len(st.slots) == 0 {
		return false
	}
	avail := len(st.slots) - int(st.liveCount.Load())
	if avail >= needNew {
		return true
	}
	st.sweepAllExpiredLocked(nowMS)
	avail = len(st.slots) - int(st.liveCount.Load())
	return avail >= needNew
}

// ensureTombstoneKeyLocked guarantees an unexpired 24h tombstone for ik while
// the caller holds st.mu:
//   - If ik exists and is unexpired: if existing.runID == runID, sets
//     existing.isTombstone = true while preserving expiresAtMS and FIFO order.
//     If existing.runID != runID, leaves the other run's entry untouched.
//   - If ik does not exist (e.g., a migrated run never created via Create on
//     this node): inserts a fresh 24h tombstone via tryPutLocked, failing
//     closed with ErrIdemFull if the stripe holds only unexpired entries.
func (s *idemStore) ensureTombstoneKeyLocked(st *idemStripe, ik idemKey, runID ulid.ULID, nowMS int64) error {
	_, err := s.ensureTombstoneKeyWithLSNLocked(st, ik, runID, nowMS, 0)
	return err
}

func (s *idemStore) ensureTombstoneKeyWithLSNLocked(st *idemStripe, ik idemKey, runID ulid.ULID, nowMS int64, walLSN uint64) (int64, error) {
	return s.ensureTombstoneKeyWithExpAndLSNLocked(st, ik, runID, 0, nowMS, walLSN)
}

func (s *idemStore) ensureTombstoneKeyWithExpAndLSNLocked(st *idemStripe, ik idemKey, runID ulid.ULID, expiresAtMS int64, nowMS int64, walLSN uint64) (int64, error) {
	if s.closed.Load() || len(st.slots) == 0 {
		return 0, ErrArenaClosed
	}
	st.sweepExpiredLocked(nowMS, auxMaxSweepPop)
	if existingSlot := st.findSlotLocked(ik); existingSlot != NilSlot {
		existing := &st.slots[existingSlot]
		if nowMS < existing.expiresAtMS {
			if existing.runID == runID {
				// a key that is already a tombstone keeps the walLSN of its older
				// record.  a truncate can still remove the new record, so a WAL
				// reclaim keeps the older record or spills the tombstone to the
				// aux spill store.
				if walLSN > 0 && (!existing.isTombstone || existing.walLSN == 0) {
					existing.walLSN = walLSN
				}
				existing.isTombstone = true
				if expiresAtMS > 0 && expiresAtMS < existing.expiresAtMS {
					existing.expiresAtMS = expiresAtMS
					st.fifoUnlinkLocked(existingSlot)
					st.fifoInsertByExpiryLocked(existingSlot)
				}
				return existing.expiresAtMS, nil
			}
			return 0, nil
		}
		st.freeSlotLocked(existingSlot)
	}
	if expiresAtMS <= 0 {
		expiresAtMS = nowMS + consts.FunctionIdempotencyPeriod.Milliseconds()
	}
	if nowMS >= expiresAtMS {
		return 0, nil
	}
	slot, ok := st.allocSlotLocked(nowMS)
	if !ok {
		return 0, ErrIdemFull
	}
	ent := &st.slots[slot]
	ent.keyDigest = ik
	ent.runID = runID
	ent.expiresAtMS = expiresAtMS
	ent.walLSN = walLSN
	ent.occupied = true
	ent.isTombstone = true
	st.bucketInsertLocked(slot, ik)
	st.fifoInsertByExpiryLocked(slot)
	st.liveCount.Store(st.liveCount.Load() + 1)
	return ent.expiresAtMS, nil
}

// recordDeletedRun records a 24h deleted-run tombstone marker under
// domainDeletedRun so Create can detect and refuse resurrection of a deleted
// run in O(1) off-heap even after RunIndex's 5-minute tombstone expires or if
// Migrate changed the run's idempotency key. Callers must NOT hold any
// idemStripe.mu when calling recordDeletedRun.
func (s *idemStore) recordDeletedRun(runID ulid.ULID, nowMS int64) error {
	return s.recordDeletedRunWithLSN(runID, nowMS, 0)
}

func (s *idemStore) recordDeletedRunWithLSN(runID ulid.ULID, nowMS int64, walLSN uint64) error {
	if s.closed.Load() {
		return ErrArenaClosed
	}
	dk := deletedRunIdemKey(runID)
	st := s.stripeForKey(dk)
	st.mu.Lock()
	defer st.mu.Unlock()
	if s.closed.Load() || len(st.slots) == 0 {
		return ErrArenaClosed
	}
	st.sweepExpiredLocked(nowMS, auxMaxSweepPop)
	if existing := st.getActiveLocked(dk, nowMS); existing != nil && existing.runID == runID {
		existing.isTombstone = true
		if walLSN > 0 {
			existing.walLSN = walLSN
		}
		return nil
	}
	ent, err := st.tryPutLocked(dk, runID, true, nowMS)
	if err != nil {
		return err
	}
	if walLSN > 0 {
		ent.walLSN = walLSN
	}
	return nil
}

// isRunDeleted reports in O(1) off-heap whether runID has an unexpired 24h
// deleted-run tombstone marker. Callers must NOT hold any idemStripe.mu when
// calling isRunDeleted.
func (s *idemStore) isRunDeleted(runID ulid.ULID, nowMS int64) bool {
	if s.closed.Load() {
		return false
	}
	dk := deletedRunIdemKey(runID)
	st := s.stripeForKey(dk)
	st.mu.Lock()
	defer st.mu.Unlock()
	if s.closed.Load() || len(st.slots) == 0 {
		return false
	}
	st.sweepExpiredLocked(nowMS, auxMaxSweepPop)
	ent := st.getActiveLocked(dk, nowMS)
	return ent != nil && ent.isTombstone && ent.runID == runID
}

func (s *idemStore) lookup(accountID uuid.UUID, key string, nowMS int64) *statev2.IdempotencyEntry {
	ent, _ := s.lookupWithLSN(accountID, key, nowMS)
	return ent
}

func (s *idemStore) lookupWithLSN(accountID uuid.UUID, key string, nowMS int64) (*statev2.IdempotencyEntry, uint64) {
	if key == "" || s.closed.Load() {
		return nil, 0
	}
	st, ik := s.lockStripe(accountID, key)
	defer st.mu.Unlock()
	if s.closed.Load() || len(st.slots) == 0 {
		return nil, 0
	}
	st.sweepExpiredLocked(nowMS, auxMaxSweepPop)
	ent := st.getActiveLocked(ik, nowMS)
	if ent == nil {
		return nil, 0
	}
	return &statev2.IdempotencyEntry{
		RunID:       ent.runID,
		IsTombstone: ent.isTombstone,
	}, ent.walLSN
}

// seedClaim inserts a live explicit idempotency entry pointing to runID without
// creating the run in RunIndex (used for phantom-claim recovery tests).
func (s *idemStore) seedClaim(accountID uuid.UUID, key string, runID ulid.ULID, nowMS int64) {
	if key == "" || s.closed.Load() {
		return
	}
	st, ik := s.lockStripe(accountID, key)
	defer st.mu.Unlock()
	if s.closed.Load() || len(st.slots) == 0 {
		return
	}
	st.putLocked(ik, runID, false, nowMS)
}

// restoreKeyWithLSN restores an idempotency entry (explicit, implicit, or
// deleted-run) with an exact original expiresAtMS during cold/WAL recovery.
// When recordNowMS > 0 (from the WAL record timestamp, never the local clock),
// entries already expired at recordNowMS may be swept/replaced; when
// recordNowMS == 0, no expiry sweeping is performed. Existing tombstones for
// the same runID are never downgraded to live entries.
func (s *idemStore) restoreKeyWithLSN(ik idemKey, runID ulid.ULID, isTombstone bool, expiresAtMS int64, walLSN uint64, recordNowMS int64) error {
	if s.closed.Load() || expiresAtMS <= 0 {
		return nil
	}
	st := s.stripeForKey(ik)
	st.mu.Lock()
	defer st.mu.Unlock()
	if s.closed.Load() || len(st.slots) == 0 {
		return ErrArenaClosed
	}
	if recordNowMS > 0 {
		st.sweepExpiredLocked(recordNowMS, auxMaxSweepPop)
	}
	if existingSlot := st.findSlotLocked(ik); existingSlot != NilSlot {
		ent := &st.slots[existingSlot]
		if ent.runID == runID {
			if recordNowMS == 0 || recordNowMS < ent.expiresAtMS {
				// a key that is already a tombstone keeps the walLSN of its older
				// record.  a restart replays records above the commit point, and
				// a truncate can still remove them.
				keepLSN := ent.isTombstone && ent.walLSN > 0
				upgraded := isTombstone && !ent.isTombstone
				if upgraded {
					ent.isTombstone = true
				}
				updateExpiry := false
				if upgraded {
					// Upgrading a live key to a tombstone must never extend
					// its original 24h expiry window.
					updateExpiry = expiresAtMS < ent.expiresAtMS
				} else if ent.isTombstone == isTombstone {
					if (ent.walLSN == 0 && walLSN > 0) || expiresAtMS < ent.expiresAtMS {
						updateExpiry = expiresAtMS != ent.expiresAtMS
					}
				}
				if walLSN > ent.walLSN && !keepLSN {
					ent.walLSN = walLSN
				}
				if updateExpiry {
					ent.expiresAtMS = expiresAtMS
					st.fifoUnlinkLocked(existingSlot)
					st.fifoInsertByExpiryLocked(existingSlot)
				}
				return nil
			}
			st.freeSlotLocked(existingSlot)
		} else if (recordNowMS > 0 && recordNowMS >= ent.expiresAtMS) || (recordNowMS == 0 && expiresAtMS > ent.expiresAtMS) {
			st.freeSlotLocked(existingSlot)
		} else {
			// Do not overwrite another unexpired/newer run's active key.
			return nil
		}
	}
	slot, ok := st.allocSlotLocked(recordNowMS)
	if !ok {
		return ErrIdemFull
	}
	ent := &st.slots[slot]
	ent.keyDigest = ik
	ent.runID = runID
	ent.expiresAtMS = expiresAtMS
	ent.walLSN = walLSN
	ent.occupied = true
	ent.isTombstone = isTombstone
	st.bucketInsertLocked(slot, ik)
	st.fifoInsertByExpiryLocked(slot)
	st.liveCount.Store(st.liveCount.Load() + 1)
	return nil
}

// collectTombstonesBeforeLSN returns all unexpired idempotency tombstones
// whose backing WAL LSN is non-zero and strictly below cutoffLSN.
func (s *idemStore) collectTombstonesBeforeLSN(cutoffLSN uint64, nowMS int64) []walCheckpointIdem {
	if s.closed.Load() || cutoffLSN == 0 {
		return nil
	}
	var out []walCheckpointIdem
	for i := range s.stripes {
		st := &s.stripes[i]
		if st.liveCount.Load() == 0 {
			continue
		}
		st.mu.Lock()
		if len(st.slots) > 0 {
			st.sweepAllExpiredLocked(nowMS)
			cur := st.fifoHead
			for cur != NilSlot {
				e := &st.slots[cur]
				if e.occupied && e.isTombstone && nowMS < e.expiresAtMS && e.walLSN > 0 && e.walLSN < cutoffLSN {
					out = append(out, walCheckpointIdem{
						KeyDigest:   idemKey(e.keyDigest),
						RunID:       e.runID,
						ExpiresAtMS: e.expiresAtMS,
						IsTombstone: e.isTombstone,
						WALLSN:      e.walLSN,
					})
				}
				if e.fifoNext == 0 {
					break
				}
				cur = e.fifoNext - 1
			}
		}
		st.mu.Unlock()
	}
	return out
}

// minTombstoneLSN returns the smallest non-zero backing WAL LSN among
// unexpired idempotency tombstones strictly below cutoffLSN, or cutoffLSN if
// none exist.
func (s *idemStore) minTombstoneLSN(cutoffLSN uint64, nowMS int64) uint64 {
	if s.closed.Load() || cutoffLSN == 0 {
		return cutoffLSN
	}
	minLSN := cutoffLSN
	for i := range s.stripes {
		st := &s.stripes[i]
		if st.liveCount.Load() == 0 {
			continue
		}
		st.mu.Lock()
		if len(st.slots) > 0 {
			st.sweepAllExpiredLocked(nowMS)
			cur := st.fifoHead
			for cur != NilSlot {
				e := &st.slots[cur]
				if e.occupied && e.isTombstone && nowMS < e.expiresAtMS && e.walLSN > 0 && e.walLSN < minLSN {
					minLSN = e.walLSN
				}
				if e.fifoNext == 0 {
					break
				}
				cur = e.fifoNext - 1
			}
		}
		st.mu.Unlock()
	}
	return minLSN
}

// collectSnapshotIdemEntries snapshots all unexpired hot idempotency entries
// (live and tombstoned) whose walLSN is 0 or <= maxLSN (or all unexpired
// entries when maxLSN == 0) for catchup snapshot persistence to auxSpill.
func (s *idemStore) collectSnapshotIdemEntries(maxLSN uint64, nowMS int64) []spilledIdemEntry {
	if s.closed.Load() {
		return nil
	}
	var out []spilledIdemEntry
	for i := range s.stripes {
		st := &s.stripes[i]
		if st.liveCount.Load() == 0 {
			continue
		}
		st.mu.Lock()
		if len(st.slots) > 0 {
			st.sweepAllExpiredLocked(nowMS)
			cur := st.fifoHead
			for cur != NilSlot {
				e := &st.slots[cur]
				if e.occupied && nowMS < e.expiresAtMS && (maxLSN == 0 || e.walLSN == 0 || e.walLSN <= maxLSN) {
					out = append(out, spilledIdemEntry{
						Key:         e.keyDigest,
						RunID:       e.runID,
						ExpiresAtMS: e.expiresAtMS,
						IsTombstone: e.isTombstone,
					})
				}
				if e.fifoNext == 0 {
					break
				}
				cur = e.fifoNext - 1
			}
		}
		st.mu.Unlock()
	}
	return out
}

// advanceCheckpointedLSN advances walLSN to newLSN for each tombstoned entry
// still present in idemStore with an older walLSN.
func (s *idemStore) advanceCheckpointedLSN(entries []walCheckpointIdem, newLSN uint64) {
	if s.closed.Load() || len(entries) == 0 || newLSN == 0 {
		return
	}
	for _, item := range entries {
		st := s.stripeForKey(item.KeyDigest)
		st.mu.Lock()
		if len(st.slots) > 0 {
			if slot := st.findSlotLocked(item.KeyDigest); slot != NilSlot {
				e := &st.slots[slot]
				if e.occupied && e.isTombstone && e.runID == item.RunID && e.walLSN < newLSN {
					e.walLSN = newLSN
				}
			}
		}
		st.mu.Unlock()
	}
}

// --- Off-heap Token-fenced FinalizationClaim Store ---

// claimKey is a 128-bit domain-separated digest matching Redis
// Identifier.IdempotencyKey() scoping:
//   - Explicit Config.Idempotency != "": domain 0x03 (accountID, key) — NO fnID.
//   - Empty Config.Idempotency == "": domain 0x04 (accountID, fnID, runID) — disjoint
//     from any explicit key even if explicit key equals RunID.String().
type claimKey [16]byte

func explicitClaimKey(accountID uuid.UUID, key string) claimKey {
	return claimKey(digestExplicitKey(auxDomainClaimExplicit, accountID, key))
}

func implicitClaimKey(accountID uuid.UUID, fnID uuid.UUID, runID ulid.ULID) claimKey {
	return claimKey(digestImplicitKey(auxDomainClaimImplicit, accountID, fnID, runID))
}

func claimKeyForMetadata(md statev2.Metadata) claimKey {
	if md.Config.Idempotency != "" {
		return explicitClaimKey(md.ID.Tenant.AccountID, md.Config.Idempotency)
	}
	return implicitClaimKey(md.ID.Tenant.AccountID, md.ID.FunctionID, md.ID.RunID)
}

// claimEntry is a 64-byte (single cache line), pointer-free off-heap slot
// stored inside claimStore's contiguous anonymous mmap region.
type claimEntry struct {
	keyDigest       [16]byte // 0..16
	token           uint64   // 16..24
	expiresAtMS     int64    // 24..32
	walLSN          uint64   // 32..40 (WAL LSN backing this active claim; 0 if none)
	nextBucket      uint32   // 40..44 (NilSlot = end of bucket chain / free list)
	fifoPrev        uint32   // 44..48 (0 = nil, else slotIdx+1)
	fifoNext        uint32   // 48..52 (0 = nil, else slotIdx+1)
	occupied        bool     // 52
	spilling        bool     // 53 (in-flight spill to auxSpillStore; Release defers slot free)
	released        bool     // 54 (released while spilling/overridePending; spiller must emit IsReleased:true)
	overridePending uint8    // 55 (in-flight IsReleased override writes; Release defers slot free while > 0)
	everSpilled     bool     // 56 (claim was mirrored to auxSpillStore while remaining hot)
	releasePending  bool     // 57 (Release waits for its WAL record; the claim stays active)
	_               [6]byte  // 58..64
}

// Compile-time assertion: claimEntry MUST be exactly 64 bytes (1 cache line).
var _ [64]byte = [unsafe.Sizeof(claimEntry{})]byte{}

type claimStripe struct {
	mu         sync.Mutex
	owner      *claimStore
	slots      []claimEntry // slice into claimStore.mmapRegion
	buckets    []uint32     // stores slotIdx+1 (0 = empty), backed by mmapRegion
	bucketMask uint32
	bumpSlot   uint32
	freeHead   uint32 // intrusive free list via slots[slot].nextBucket (NilSlot = empty)
	fifoHead   uint32 // oldest entry slot (NilSlot = empty)
	fifoTail   uint32 // newest entry slot (NilSlot = empty)
	liveCount  atomic.Uint32
	_          [40]byte // cache-line padding to prevent false sharing
}

// Compile-time assertion: claimStripe MUST be a multiple of 64 bytes.
var _ [0]byte = [unsafe.Sizeof(claimStripe{}) % 64]byte{}

// claimStore is an off-heap mmap-backed fixed-slot hash table partitioned
// across 1024 cache-line-padded lock stripes with zero Go heap pointers per claim.
type claimStore struct {
	closeMu      sync.Mutex
	mmapRegion   []byte
	stripes      [numAuxStripes]claimStripe
	capacity     int
	claimTTLMS   int64
	nextToken    atomic.Uint64
	rejectedFull atomic.Uint64
	closed       atomic.Bool
}

// newClaimStore allocates an off-heap claimStore with defaultAuxMaxEntries capacity.
func newClaimStore() *claimStore {
	s, err := newClaimStoreWithCap(defaultAuxMaxEntries)
	if err != nil {
		panic(err)
	}
	return s
}

// newClaimStoreWithCap allocates an off-heap claimStore sized for at least
// maxEntries claims (with 5-sigma per-stripe headroom) backed by a single
// contiguous anonymous mmap region.
func newClaimStoreWithCap(maxEntries int) (*claimStore, error) {
	slotsPerStripe, bucketsPerStripe, slotsBytes, totalBytes, err := auxStripeLayout(maxEntries)
	if err != nil {
		return nil, err
	}

	region, err := mmapAnon(totalBytes)
	if err != nil {
		return nil, fmt.Errorf("engine: mmap claim store (%d bytes): %w", totalBytes, err)
	}

	totalSlots := numAuxStripes * slotsPerStripe
	totalBuckets := numAuxStripes * bucketsPerStripe
	allSlots := unsafe.Slice((*claimEntry)(unsafe.Pointer(&region[0])), totalSlots)
	allBuckets := unsafe.Slice((*uint32)(unsafe.Pointer(&region[slotsBytes])), totalBuckets)

	s := &claimStore{
		mmapRegion: region,
		capacity:   totalSlots,
		claimTTLMS: consts.FunctionIdempotencyPeriod.Milliseconds(),
	}
	for i := 0; i < numAuxStripes; i++ {
		sStart := i * slotsPerStripe
		bStart := i * bucketsPerStripe
		s.stripes[i] = claimStripe{
			owner:      s,
			slots:      allSlots[sStart : sStart+slotsPerStripe],
			buckets:    allBuckets[bStart : bStart+bucketsPerStripe],
			bucketMask: uint32(bucketsPerStripe - 1),
			freeHead:   NilSlot,
			fifoHead:   NilSlot,
			fifoTail:   NilSlot,
		}
	}
	return s, nil
}

// Close unmaps the claimStore anonymous mmap region after acquiring every
// stripe's lock so all in-flight operations complete safely. It is idempotent.
func (s *claimStore) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()

	if s.closed.Load() {
		return nil
	}
	s.closed.Store(true)

	for i := range s.stripes {
		s.stripes[i].mu.Lock()
	}
	for i := range s.stripes {
		s.stripes[i].slots = nil
		s.stripes[i].buckets = nil
		s.stripes[i].bumpSlot = 0
		s.stripes[i].freeHead = NilSlot
		s.stripes[i].fifoHead = NilSlot
		s.stripes[i].fifoTail = NilSlot
		s.stripes[i].liveCount.Store(0)
	}
	err := munmapAnon(s.mmapRegion)
	s.mmapRegion = nil
	for i := range s.stripes {
		s.stripes[i].mu.Unlock()
	}
	return err
}

// PreFault eagerly faults all off-heap mmap pages backing claimStore into RSS
// to avoid first-touch minor page-fault latency spikes during hot operations.
// Safe to call concurrently with operations or Close(); no-op after Close().
func (s *claimStore) PreFault() {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()

	if s.closed.Load() || len(s.mmapRegion) == 0 {
		return
	}
	for i := range s.stripes {
		s.stripes[i].mu.Lock()
	}
	prefaultPages(s.mmapRegion)
	for i := range s.stripes {
		s.stripes[i].mu.Unlock()
	}
}

// Capacity returns the total number of off-heap slots across all stripes.
func (s *claimStore) Capacity() int {
	return s.capacity
}

// RejectedFull returns the number of claims rejected because the target stripe
// was full of unexpired claims.
func (s *claimStore) RejectedFull() uint64 {
	return s.rejectedFull.Load()
}

// Stats returns a point-in-time snapshot of claimStore occupancy, capacity, and
// fail-closed rejection counts.
func (s *claimStore) Stats() AuxStats {
	var live int64
	for i := range s.stripes {
		live += int64(s.stripes[i].liveCount.Load())
	}
	return AuxStats{
		LiveEntries:  live,
		Capacity:     int64(s.capacity),
		RejectedFull: s.rejectedFull.Load(),
	}
}

// LiveCount returns the current number of occupied claims across all stripes.
func (s *claimStore) LiveCount() int64 {
	return s.Stats().LiveEntries
}

// advanceNextToken ensures nextToken is at least minToken so post-recovery
// claims never collide with tokens recovered from WAL or auxSpillStore.
func (s *claimStore) advanceNextToken(minToken uint64) {
	for {
		cur := s.nextToken.Load()
		if minToken <= cur {
			return
		}
		if s.nextToken.CompareAndSwap(cur, minToken) {
			return
		}
	}
}

// hasFreeSlotLocked reports whether st can accommodate needNew newly allocated
// slots (sweeping all expired head claims if needed) WITHOUT incrementing
// rejectedFull. Caller must hold st.mu.
func (st *claimStripe) hasFreeSlotLocked(needNew int, nowMS int64) bool {
	if needNew <= 0 {
		return true
	}
	if len(st.slots) == 0 {
		return false
	}
	avail := len(st.slots) - int(st.liveCount.Load())
	if avail >= needNew {
		return true
	}
	st.sweepAllExpiredLocked(nowMS)
	avail = len(st.slots) - int(st.liveCount.Load())
	return avail >= needNew
}

func (s *claimStore) stripeFor(k claimKey) *claimStripe {
	return &s.stripes[auxStripeIndex(k)]
}

func (st *claimStripe) fifoLinkTailLocked(slot uint32) {
	e := &st.slots[slot]
	e.fifoPrev = 0
	e.fifoNext = 0
	if st.fifoTail == NilSlot {
		st.fifoHead = slot
		st.fifoTail = slot
	} else {
		e.fifoPrev = st.fifoTail + 1
		st.slots[st.fifoTail].fifoNext = slot + 1
		st.fifoTail = slot
	}
}

func (st *claimStripe) fifoInsertByExpiryLocked(slot uint32) {
	e := &st.slots[slot]
	e.fifoPrev = 0
	e.fifoNext = 0
	if st.fifoTail == NilSlot {
		st.fifoHead = slot
		st.fifoTail = slot
		return
	}
	if st.slots[st.fifoTail].expiresAtMS <= e.expiresAtMS {
		e.fifoPrev = st.fifoTail + 1
		st.slots[st.fifoTail].fifoNext = slot + 1
		st.fifoTail = slot
		return
	}
	cur := st.fifoTail
	for cur != NilSlot && st.slots[cur].expiresAtMS > e.expiresAtMS {
		prevEnc := st.slots[cur].fifoPrev
		if prevEnc == 0 {
			cur = NilSlot
		} else {
			cur = prevEnc - 1
		}
	}
	if cur == NilSlot {
		oldHead := st.fifoHead
		e.fifoNext = oldHead + 1
		st.slots[oldHead].fifoPrev = slot + 1
		st.fifoHead = slot
		return
	}
	nextEnc := st.slots[cur].fifoNext
	e.fifoPrev = cur + 1
	e.fifoNext = nextEnc
	st.slots[cur].fifoNext = slot + 1
	if nextEnc != 0 {
		st.slots[nextEnc-1].fifoPrev = slot + 1
	} else {
		st.fifoTail = slot
	}
}

func (st *claimStripe) fifoUnlinkLocked(slot uint32) {
	e := &st.slots[slot]
	prevEnc := e.fifoPrev
	nextEnc := e.fifoNext
	if prevEnc != 0 {
		st.slots[prevEnc-1].fifoNext = nextEnc
	} else if st.fifoHead == slot {
		if nextEnc != 0 {
			st.fifoHead = nextEnc - 1
		} else {
			st.fifoHead = NilSlot
		}
	}
	if nextEnc != 0 {
		st.slots[nextEnc-1].fifoPrev = prevEnc
	} else if st.fifoTail == slot {
		if prevEnc != 0 {
			st.fifoTail = prevEnc - 1
		} else {
			st.fifoTail = NilSlot
		}
	}
	e.fifoPrev = 0
	e.fifoNext = 0
}

func (st *claimStripe) findSlotLocked(digest [16]byte) uint32 {
	if len(st.buckets) == 0 {
		return NilSlot
	}
	b := auxBucketIndex(digest, st.bucketMask)
	cur := st.buckets[b]
	for cur != 0 {
		slot := cur - 1
		e := &st.slots[slot]
		if e.occupied && e.keyDigest == digest {
			return slot
		}
		if e.nextBucket == NilSlot {
			break
		}
		cur = e.nextBucket + 1
	}
	return NilSlot
}

func (st *claimStripe) bucketInsertLocked(slot uint32, digest [16]byte) {
	b := auxBucketIndex(digest, st.bucketMask)
	oldHead := st.buckets[b]
	if oldHead == 0 {
		st.slots[slot].nextBucket = NilSlot
	} else {
		st.slots[slot].nextBucket = oldHead - 1
	}
	st.buckets[b] = slot + 1
}

func (st *claimStripe) bucketUnlinkLocked(slot uint32, digest [16]byte) {
	b := auxBucketIndex(digest, st.bucketMask)
	prev := NilSlot
	cur := st.buckets[b]
	for cur != 0 {
		s := cur - 1
		next := st.slots[s].nextBucket
		if s == slot {
			if prev == NilSlot {
				if next == NilSlot {
					st.buckets[b] = 0
				} else {
					st.buckets[b] = next + 1
				}
			} else {
				st.slots[prev].nextBucket = next
			}
			st.slots[slot].nextBucket = NilSlot
			return
		}
		prev = s
		if next == NilSlot {
			break
		}
		cur = next + 1
	}
}

func (st *claimStripe) freeSlotLocked(slot uint32) {
	e := &st.slots[slot]
	if !e.occupied {
		return
	}
	st.bucketUnlinkLocked(slot, e.keyDigest)
	st.fifoUnlinkLocked(slot)
	*e = claimEntry{nextBucket: st.freeHead}
	st.freeHead = slot
	if c := st.liveCount.Load(); c > 0 {
		st.liveCount.Store(c - 1)
	}
}

func (st *claimStripe) allocSlotLocked(nowMS int64) (uint32, bool) {
	if len(st.slots) == 0 {
		return NilSlot, false
	}
	if st.freeHead != NilSlot {
		slot := st.freeHead
		st.freeHead = st.slots[slot].nextBucket
		st.slots[slot] = claimEntry{nextBucket: NilSlot}
		return slot, true
	}
	if int(st.bumpSlot) < len(st.slots) {
		slot := st.bumpSlot
		st.bumpSlot++
		st.slots[slot] = claimEntry{nextBucket: NilSlot}
		return slot, true
	}
	// Both bump and free list are exhausted: sweep ALL expired claims at the
	// FIFO head (uncapped) to reclaim every genuinely expired slot before
	// rejecting. NEVER evict an unexpired claim.
	if nowMS > 0 {
		st.sweepAllExpiredLocked(nowMS)
	}
	if st.freeHead != NilSlot {
		slot := st.freeHead
		st.freeHead = st.slots[slot].nextBucket
		st.slots[slot] = claimEntry{nextBucket: NilSlot}
		return slot, true
	}
	if st.owner != nil {
		st.owner.rejectedFull.Add(1)
	}
	return NilSlot, false
}

// sweepExpiredLocked pops at most maxPop expired claims from the FIFO head in
// strict O(1).
func (st *claimStripe) sweepExpiredLocked(nowMS int64, maxPop int) int {
	if len(st.slots) == 0 {
		return 0
	}
	popped := 0
	for popped < maxPop && st.fifoHead != NilSlot {
		slot := st.fifoHead
		if nowMS < st.slots[slot].expiresAtMS {
			break
		}
		st.freeSlotLocked(slot)
		popped++
	}
	return popped
}

// sweepAllExpiredLocked pops every expired claim from the FIFO head without
// cap (used when the stripe is out of free/bump slots).
func (st *claimStripe) sweepAllExpiredLocked(nowMS int64) int {
	if len(st.slots) == 0 {
		return 0
	}
	popped := 0
	for st.fifoHead != NilSlot {
		slot := st.fifoHead
		if nowMS < st.slots[slot].expiresAtMS {
			break
		}
		st.freeSlotLocked(slot)
		popped++
	}
	return popped
}

// tryPutLocked replaces an existing claim for k in place or allocates a
// free/expired slot for a new claim. If the stripe is full of unexpired
// claims, it sweeps all expired head claims and fails closed with ErrClaimFull
// without evicting any unexpired claim.
func (st *claimStripe) tryPutLocked(k claimKey, token uint64, expiresAtMS int64, nowMS int64) (*claimEntry, error) {
	if len(st.slots) == 0 {
		return nil, ErrArenaClosed
	}
	if existingSlot := st.findSlotLocked(k); existingSlot != NilSlot {
		st.fifoUnlinkLocked(existingSlot)
		ent := &st.slots[existingSlot]
		if ent.spilling {
			ent.overridePending++
			ent.spilling = false
		}
		ent.token = token
		ent.expiresAtMS = expiresAtMS
		ent.released = false
		ent.releasePending = false
		ent.everSpilled = false
		st.fifoLinkTailLocked(existingSlot)
		return ent, nil
	}
	slot, ok := st.allocSlotLocked(nowMS)
	if !ok {
		return nil, ErrClaimFull
	}
	ent := &st.slots[slot]
	ent.keyDigest = k
	ent.token = token
	ent.expiresAtMS = expiresAtMS
	ent.occupied = true
	st.bucketInsertLocked(slot, k)
	st.fifoLinkTailLocked(slot)
	st.liveCount.Store(st.liveCount.Load() + 1)
	return ent, nil
}

// putLocked delegates to tryPutLocked and returns nil if the store is closed
// or the stripe is full of unexpired claims (never evicts an unexpired claim).
func (st *claimStripe) putLocked(k claimKey, token uint64, expiresAtMS int64, nowMS int64) *claimEntry {
	ent, err := st.tryPutLocked(k, token, expiresAtMS, nowMS)
	if err != nil {
		return nil
	}
	return ent
}

// tryClaim attempts to acquire a 24h token-fenced finalization claim for md.
// Returns (Claimed()==false, nil) if another unexpired claim already holds the
// key, (Claimed()==false, ErrClaimFull) if the stripe is full of unexpired
// claims (fail closed; never evicts), or (Claimed()==false, ErrArenaClosed) if
// the store has been closed.
func (s *claimStore) tryClaim(md statev2.Metadata, nowMS int64) (statev2.FinalizationClaim, error) {
	return s.tryClaimWithHooks(md, nowMS, nil, nil)
}

// tryClaimWithHooks acquires a 24h token-fenced finalization claim, invoking
// beforeCommit (if non-nil) before mutating the claim stripe (e.g., to persist
// RecClaimFinalization to the WAL and return its LSN) and beforeRelease (if
// non-nil) before deleting the claim on Release (e.g., to persist
// RecReleaseFinalization).
func (s *claimStore) tryClaimWithHooks(
	md statev2.Metadata,
	nowMS int64,
	beforeCommit func(ck claimKey, token uint64, expiresAtMS int64) (uint64, error),
	beforeRelease func(ck claimKey, token uint64) error,
) (statev2.FinalizationClaim, error) {
	if s.closed.Load() {
		return statev2.FinalizationClaim{}, ErrArenaClosed
	}
	ck := claimKeyForMetadata(md)
	st := s.stripeFor(ck)
	st.mu.Lock()
	if s.closed.Load() || len(st.slots) == 0 {
		st.mu.Unlock()
		return statev2.FinalizationClaim{}, ErrArenaClosed
	}
	st.sweepExpiredLocked(nowMS, auxMaxSweepPop)
	ttlMS := s.claimTTLMS
	if ttlMS <= 0 {
		ttlMS = consts.FunctionIdempotencyPeriod.Milliseconds()
	}
	expiresAtMS := nowMS + ttlMS
	if existingSlot := st.findSlotLocked(ck); existingSlot != NilSlot {
		if !st.slots[existingSlot].released && nowMS < st.slots[existingSlot].expiresAtMS {
			st.mu.Unlock()
			return statev2.NewFinalizationClaim(false, nil), nil
		}
		token := s.nextToken.Add(1)
		var walLSN uint64
		if beforeCommit != nil {
			var err error
			walLSN, err = beforeCommit(ck, token, expiresAtMS)
			if err != nil {
				st.mu.Unlock()
				return statev2.FinalizationClaim{}, err
			}
		}
		st.fifoUnlinkLocked(existingSlot)
		ent := &st.slots[existingSlot]
		if ent.spilling {
			ent.overridePending++
			ent.spilling = false
		}
		ent.token = token
		ent.expiresAtMS = expiresAtMS
		ent.walLSN = walLSN
		ent.released = false
		ent.releasePending = false
		ent.everSpilled = false
		st.fifoLinkTailLocked(existingSlot)
		st.mu.Unlock()
		return s.newClaimHandleWithHook(st, ck, token, beforeRelease), nil
	}
	// Pre-check slot availability BEFORE calling beforeCommit so ErrClaimFull
	// never appends a phantom WAL record.
	if st.freeHead == NilSlot && int(st.bumpSlot) >= len(st.slots) {
		st.sweepAllExpiredLocked(nowMS)
		if st.freeHead == NilSlot {
			if st.owner != nil {
				st.owner.rejectedFull.Add(1)
			}
			st.mu.Unlock()
			return statev2.FinalizationClaim{}, ErrClaimFull
		}
	}
	token := s.nextToken.Add(1)
	var walLSN uint64
	if beforeCommit != nil {
		var err error
		walLSN, err = beforeCommit(ck, token, expiresAtMS)
		if err != nil {
			st.mu.Unlock()
			return statev2.FinalizationClaim{}, err
		}
	}
	ent, err := st.tryPutLocked(ck, token, expiresAtMS, nowMS)
	if err != nil {
		st.mu.Unlock()
		return statev2.FinalizationClaim{}, err
	}
	ent.walLSN = walLSN
	st.mu.Unlock()
	return s.newClaimHandleWithHook(st, ck, token, beforeRelease), nil
}

// hasDifferentLiveToken reports whether ck currently holds an active
// hot claim with a token different from token without consulting the local clock.
func (s *claimStore) hasDifferentLiveToken(ck claimKey, token uint64) bool {
	if s.closed.Load() {
		return false
	}
	st := s.stripeFor(ck)
	st.mu.Lock()
	defer st.mu.Unlock()
	if s.closed.Load() || len(st.slots) == 0 {
		return false
	}
	slot := st.findSlotLocked(ck)
	if slot == NilSlot {
		return false
	}
	ent := &st.slots[slot]
	return ent.occupied && !ent.released && ent.token != token
}

// replayClaim installs a persisted finalization claim during WAL replay,
// maintaining ascending expiresAtMS FIFO order without reading the local clock.
// Existing WAL files can have a second record for the same token, which renews
// the claim. While that record is above commitLSN the claim keeps its older
// walLSN, which a truncate of the record needs.
func (s *claimStore) replayClaim(ck claimKey, token uint64, expiresAtMS int64, walLSN uint64, commitLSN uint64) error {
	if s.closed.Load() {
		return ErrArenaClosed
	}
	// Advance nextToken past replayed tokens so post-recovery claims never collide.
	s.advanceNextToken(token)
	if expiresAtMS <= 0 {
		return nil
	}
	st := s.stripeFor(ck)
	st.mu.Lock()
	defer st.mu.Unlock()
	if s.closed.Load() || len(st.slots) == 0 {
		return ErrArenaClosed
	}
	if existingSlot := st.findSlotLocked(ck); existingSlot != NilSlot {
		st.fifoUnlinkLocked(existingSlot)
		ent := &st.slots[existingSlot]
		renew := ent.token == token && !ent.released
		ent.token = token
		ent.expiresAtMS = expiresAtMS
		ent.spilling = false
		ent.released = false
		ent.releasePending = false
		ent.overridePending = 0
		ent.everSpilled = false
		if walLSN > ent.walLSN && (!renew || walLSN <= commitLSN) {
			ent.walLSN = walLSN
		}
		st.fifoInsertByExpiryLocked(existingSlot)
		return nil
	}
	slot, ok := st.allocSlotLocked(0)
	if !ok {
		return ErrClaimFull
	}
	ent := &st.slots[slot]
	ent.keyDigest = ck
	ent.token = token
	ent.expiresAtMS = expiresAtMS
	ent.walLSN = walLSN
	ent.occupied = true
	st.bucketInsertLocked(slot, ck)
	st.fifoInsertByExpiryLocked(slot)
	st.liveCount.Store(st.liveCount.Load() + 1)
	return nil
}

// collectExpiringBeforeLSN returns all unexpired active claims whose backing
// WAL LSN is non-zero and strictly below cutoffLSN.
func (s *claimStore) collectExpiringBeforeLSN(cutoffLSN uint64, nowMS int64) []walCheckpointClaim {
	if s.closed.Load() || cutoffLSN == 0 {
		return nil
	}
	var out []walCheckpointClaim
	for i := range s.stripes {
		st := &s.stripes[i]
		if st.liveCount.Load() == 0 {
			continue
		}
		st.mu.Lock()
		if len(st.slots) > 0 {
			st.sweepAllExpiredLocked(nowMS)
			cur := st.fifoHead
			for cur != NilSlot {
				e := &st.slots[cur]
				if e.occupied && !e.released && nowMS < e.expiresAtMS && e.walLSN > 0 && e.walLSN < cutoffLSN {
					out = append(out, walCheckpointClaim{
						KeyDigest:   claimKey(e.keyDigest),
						Token:       e.token,
						ExpiresAtMS: e.expiresAtMS,
					})
				}
				if e.fifoNext == 0 {
					break
				}
				cur = e.fifoNext - 1
			}
		}
		st.mu.Unlock()
	}
	return out
}

// minActiveClaimLSN returns the smallest non-zero backing WAL LSN among
// unexpired active claims strictly below cutoffLSN, or cutoffLSN if none exist.
func (s *claimStore) minActiveClaimLSN(cutoffLSN uint64, nowMS int64) uint64 {
	if s.closed.Load() || cutoffLSN == 0 {
		return cutoffLSN
	}
	minLSN := cutoffLSN
	for i := range s.stripes {
		st := &s.stripes[i]
		if st.liveCount.Load() == 0 {
			continue
		}
		st.mu.Lock()
		if len(st.slots) > 0 {
			st.sweepAllExpiredLocked(nowMS)
			cur := st.fifoHead
			for cur != NilSlot {
				e := &st.slots[cur]
				if e.occupied && !e.released && nowMS < e.expiresAtMS && e.walLSN > 0 && e.walLSN < minLSN {
					minLSN = e.walLSN
				}
				if e.fifoNext == 0 {
					break
				}
				cur = e.fifoNext - 1
			}
		}
		st.mu.Unlock()
	}
	return minLSN
}

// collectSnapshotClaimEntries snapshots all unexpired hot finalization claims
// whose walLSN is 0 or <= maxLSN (or all unexpired claims when maxLSN == 0)
// for catchup snapshot persistence to auxSpill.
func (s *claimStore) collectSnapshotClaimEntries(maxLSN uint64, nowMS int64) []spilledClaimEntry {
	if s.closed.Load() {
		return nil
	}
	var out []spilledClaimEntry
	for i := range s.stripes {
		st := &s.stripes[i]
		if st.liveCount.Load() == 0 {
			continue
		}
		st.mu.Lock()
		if len(st.slots) > 0 {
			st.sweepAllExpiredLocked(nowMS)
			cur := st.fifoHead
			for cur != NilSlot {
				e := &st.slots[cur]
				if e.occupied && !e.released && nowMS < e.expiresAtMS && (maxLSN == 0 || e.walLSN == 0 || e.walLSN <= maxLSN) {
					out = append(out, spilledClaimEntry{
						Key:         e.keyDigest,
						Token:       e.token,
						ExpiresAtMS: e.expiresAtMS,
						IsReleased:  false,
					})
				}
				if e.fifoNext == 0 {
					break
				}
				cur = e.fifoNext - 1
			}
		}
		st.mu.Unlock()
	}
	return out
}

// advanceCheckpointedLSN advances walLSN to newLSN for each checkpointed claim
// still active with matching token and older walLSN.
func (s *claimStore) advanceCheckpointedLSN(entries []walCheckpointClaim, newLSN uint64) {
	if s.closed.Load() || len(entries) == 0 || newLSN == 0 {
		return
	}
	for _, item := range entries {
		st := s.stripeFor(item.KeyDigest)
		st.mu.Lock()
		if len(st.slots) > 0 {
			if slot := st.findSlotLocked(item.KeyDigest); slot != NilSlot {
				e := &st.slots[slot]
				if e.occupied && e.token == item.Token && e.walLSN < newLSN {
					e.walLSN = newLSN
				}
			}
		}
		st.mu.Unlock()
	}
}

// replayRelease applies a persisted token-fenced claim release during WAL replay.
// with pending set the release record is not committed, and the claim stays
// active with releasePending the same as during a live release.
func (s *claimStore) replayRelease(ck claimKey, token uint64, pending bool) {
	if s.closed.Load() {
		return
	}
	st := s.stripeFor(ck)
	st.mu.Lock()
	defer st.mu.Unlock()
	if s.closed.Load() || len(st.slots) == 0 {
		return
	}
	if slot := st.findSlotLocked(ck); slot != NilSlot && st.slots[slot].token == token {
		if pending {
			st.slots[slot].releasePending = true
			return
		}
		st.freeSlotLocked(slot)
	}
}

// claim is a backwards-compatible wrapper around tryClaim that fails closed
// (Claimed()==false) on ErrClaimFull or ErrArenaClosed. Callers that propagate
// errors (such as Engine.ClaimFinalization) should call tryClaim.
func (s *claimStore) claim(md statev2.Metadata, nowMS int64) statev2.FinalizationClaim {
	c, err := s.tryClaim(md, nowMS)
	if err != nil {
		return statev2.NewFinalizationClaim(false, nil)
	}
	return c
}

func (s *claimStore) newClaimHandleWithHook(
	st *claimStripe,
	ck claimKey,
	token uint64,
	beforeRelease func(ck claimKey, token uint64) error,
) statev2.FinalizationClaim {
	release := func(_ context.Context) error {
		st.mu.Lock()
		defer st.mu.Unlock()
		if s.closed.Load() || len(st.slots) == 0 {
			return nil
		}
		// Token-fenced compare-and-delete: a late Release never clobbers a newer claim.
		if slot := st.findSlotLocked(ck); slot != NilSlot && st.slots[slot].token == token {
			if beforeRelease != nil {
				if err := beforeRelease(ck, token); err != nil {
					return err
				}
			}
			st.freeSlotLocked(slot)
		}
		return nil
	}
	return statev2.NewFinalizationClaim(true, release)
}
