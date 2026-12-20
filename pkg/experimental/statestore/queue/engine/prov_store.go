package engine

import (
	"container/heap"
	"crypto/rand"
	"encoding/binary"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// provEntry holds one primary-local volatile provisional reservation in DRAM.
// The underlying item remains in ps.hw until ConfirmLease commits OpClaim
// (Confirm: true) to the WAL, or the reservation is released by Unclaim,
// Scavenge, cancel/mutate, or primary fence/failover.
type provEntry struct {
	Pointer             queue.PointerKey
	ItemIDHash          queue.ItemKey
	GroupID             [16]byte
	AtMS                int64
	EnqueueLSN          uint64
	ExpectedMutLSN      uint64
	Flags               uint16
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries uint32
	LeaseToken          uint64
	ClaimedAtMS         int64
	LeaseExpiresAtMS    int64
	OwnerID             [16]byte
	ClientIDLen         uint8
	ClientID            [queue.MaxClientIDBytes]byte
	Sequential          bool
	LookaheadMS         int64
}

func (e *provEntry) clientIDString() string {
	if e.ClientIDLen == 0 {
		return ""
	}
	return string(e.ClientID[:e.ClientIDLen])
}

// provReservation keeps the heap position out of the copies returned to callers.
type provReservation struct {
	provEntry
	heapIdx int
}

type provExpiryHeap []*provReservation

func (h provExpiryHeap) Len() int { return len(h) }

func (h provExpiryHeap) Less(i, j int) bool {
	if h[i].LeaseExpiresAtMS != h[j].LeaseExpiresAtMS {
		return h[i].LeaseExpiresAtMS < h[j].LeaseExpiresAtMS
	}
	return h[i].ItemIDHash.Less(h[j].ItemIDHash)
}

func (h provExpiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIdx, h[j].heapIdx = i, j
}

func (h *provExpiryHeap) Push(x any) {
	e := x.(*provReservation)
	e.heapIdx = len(*h)
	*h = append(*h, e)
}

func (h *provExpiryHeap) Pop() any {
	last := len(*h) - 1
	e := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	e.heapIdx = -1
	return e
}

// provStore tracks primary-local volatile provisional reservations under its
// own strict leaf lock rank (QueueProv). Callers that also lock a stripe must
// always acquire QueueStripe before QueueProv.
type provStore struct {
	mu lockrank.TimedMutex[lockrank.QueueProv]

	byID    map[queue.ItemKey]*provReservation
	byPtr   map[queue.PointerKey]map[queue.ItemKey]struct{}
	expHeap provExpiryHeap
	count   atomic.Int64

	prefix   uint64
	lastTerm uint64
	termTag  uint8
	nextSeq  uint64
}

func randomVolatileSeq() uint64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	seq := binary.LittleEndian.Uint64(b[:]) & queue.LeaseTokenVolatileSeqMask
	if seq == 0 {
		seq = 1
	}
	return seq
}

func newProvStore(prefix uint64, initTerm uint64) *provStore {
	// Keep construction pure (no RNG calls) so NewTable/RestoreFromCheckpoint/
	// RebuildFromWAL satisfy apply-purity static checks; nextSeq is lazily
	// seeded with randomVolatileSeq() on the first primary-local Reserve().
	tag := uint8(initTerm)
	if tag == 0 {
		tag = 1
	}
	return &provStore{
		byID:     make(map[queue.ItemKey]*provReservation),
		byPtr:    make(map[queue.PointerKey]map[queue.ItemKey]struct{}),
		prefix:   prefix & queue.LeaseTokenShardMask,
		lastTerm: initTerm,
		termTag:  tag,
		nextSeq:  0,
	}
}

// Len returns the number of active volatile reservations (lock-free fast path).
func (s *provStore) Len() int64 {
	if s == nil {
		return 0
	}
	return s.count.Load()
}

// SetTerm advances the 8-bit volatile term tag and reseeds the per-term
// sequence counter so tokens issued after promotion cannot collide with
// pre-failover volatile tokens.
func (s *provStore) SetTerm(term uint64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Reset nextSeq to 0 so the next primary-local Reserve() lazily seeds a
	// fresh random offset off the deterministic apply/restore call graph.
	s.nextSeq = 0
	if term > 0 && term != s.lastTerm {
		nextTag := uint8(term)
		if nextTag == 0 {
			nextTag = 1
		}
		if nextTag == s.termTag {
			nextTag++
			if nextTag == 0 {
				nextTag = 1
			}
		}
		s.termTag = nextTag
		s.lastTerm = term
		return
	}
	// Even when called with term == 0 or an unchanged term (e.g. local reset),
	// rotate termTag so newly minted tokens stay distinct from prior ones.
	s.termTag++
	if s.termTag == 0 {
		s.termTag = 1
	}
}

func (s *provStore) allocTokenLocked() uint64 {
	if s.nextSeq == 0 {
		s.nextSeq = randomVolatileSeq()
	} else {
		s.nextSeq = (s.nextSeq + 1) & queue.LeaseTokenVolatileSeqMask
		if s.nextSeq == 0 {
			s.nextSeq = 1
		}
	}
	return queue.FormatVolatileLeaseToken(s.prefix, s.termTag, s.nextSeq)
}

// Reserve allocates a term-tagged volatile token and records e if ItemIDHash
// is not already reserved. Returns the assigned token and true on success.
func (s *provStore) Reserve(e provEntry) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.byID[e.ItemIDHash]; exists {
		return 0, false
	}
	tok := s.allocTokenLocked()
	e.LeaseToken = tok
	r := &provReservation{provEntry: e}
	s.byID[e.ItemIDHash] = r
	heap.Push(&s.expHeap, r)
	set := s.byPtr[e.Pointer]
	if set == nil {
		set = make(map[queue.ItemKey]struct{}, 4)
		s.byPtr[e.Pointer] = set
	}
	set[e.ItemIDHash] = struct{}{}
	s.count.Store(int64(len(s.byID)))
	return tok, true
}

// Has reports whether itemIDHash currently holds a volatile reservation.
func (s *provStore) Has(itemIDHash queue.ItemKey) bool {
	if s == nil || s.count.Load() == 0 {
		return false
	}
	s.mu.Lock()
	_, ok := s.byID[itemIDHash]
	s.mu.Unlock()
	return ok
}

// Get returns a copy of the volatile reservation for itemIDHash if present.
func (s *provStore) Get(itemIDHash queue.ItemKey) (provEntry, bool) {
	if s == nil || s.count.Load() == 0 {
		return provEntry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok {
		return provEntry{}, false
	}
	return e.provEntry, true
}

// Validate returns the reservation if itemIDHash is reserved with leaseToken.
func (s *provStore) Validate(itemIDHash queue.ItemKey, leaseToken uint64) (provEntry, bool) {
	e, ok := s.Get(itemIDHash)
	if !ok || e.LeaseToken != leaseToken {
		return provEntry{}, false
	}
	return e, true
}

func (s *provStore) deleteLocked(itemIDHash queue.ItemKey) (provEntry, bool) {
	e, ok := s.byID[itemIDHash]
	if !ok {
		return provEntry{}, false
	}
	heap.Remove(&s.expHeap, e.heapIdx)
	delete(s.byID, itemIDHash)
	if set := s.byPtr[e.Pointer]; set != nil {
		delete(set, itemIDHash)
		if len(set) == 0 {
			delete(s.byPtr, e.Pointer)
		}
	}
	s.count.Store(int64(len(s.byID)))
	return e.provEntry, true
}

// Delete removes any volatile reservation for itemIDHash regardless of token.
func (s *provStore) Delete(itemIDHash queue.ItemKey) (provEntry, bool) {
	if s == nil || s.count.Load() == 0 {
		return provEntry{}, false
	}
	s.mu.Lock()
	e, ok := s.deleteLocked(itemIDHash)
	s.mu.Unlock()
	return e, ok
}

// DeleteIfPointer removes the volatile reservation for itemIDHash only if it
// belongs to ptr, preventing a stale cross-pointer operation from corrupting
// another pointer's provisionalCount.
func (s *provStore) DeleteIfPointer(itemIDHash queue.ItemKey, ptr queue.PointerKey) (provEntry, bool) {
	if s == nil || s.count.Load() == 0 {
		return provEntry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok || e.Pointer != ptr {
		return provEntry{}, false
	}
	return s.deleteLocked(itemIDHash)
}

// DeleteIfToken removes the volatile reservation for itemIDHash only if its
// token matches leaseToken.
func (s *provStore) DeleteIfToken(itemIDHash queue.ItemKey, leaseToken uint64) (provEntry, bool) {
	if s == nil || s.count.Load() == 0 {
		return provEntry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok || e.LeaseToken != leaseToken {
		return provEntry{}, false
	}
	return s.deleteLocked(itemIDHash)
}

// DeleteIfTokenAndPointer removes the volatile reservation for itemIDHash only
// if both its token and pointer match.
func (s *provStore) DeleteIfTokenAndPointer(itemIDHash queue.ItemKey, leaseToken uint64, ptr queue.PointerKey) (provEntry, bool) {
	if s == nil || s.count.Load() == 0 {
		return provEntry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok || e.LeaseToken != leaseToken || e.Pointer != ptr {
		return provEntry{}, false
	}
	return s.deleteLocked(itemIDHash)
}

// DeleteIfExpired removes the volatile reservation for itemIDHash only if its
// token matches leaseToken and LeaseExpiresAtMS <= nowMS.
func (s *provStore) DeleteIfExpired(itemIDHash queue.ItemKey, leaseToken uint64, nowMS int64) (provEntry, bool) {
	if s == nil || s.count.Load() == 0 {
		return provEntry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok || e.LeaseToken != leaseToken || e.LeaseExpiresAtMS > nowMS {
		return provEntry{}, false
	}
	return s.deleteLocked(itemIDHash)
}

// DeletePointer removes all volatile reservations belonging to ptr.
func (s *provStore) DeletePointer(ptr queue.PointerKey) []provEntry {
	if s == nil || s.count.Load() == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	set := s.byPtr[ptr]
	if len(set) == 0 {
		return nil
	}
	removed := make([]provEntry, 0, len(set))
	for id := range set {
		if e, ok := s.byID[id]; ok {
			removed = append(removed, e.provEntry)
			heap.Remove(&s.expHeap, e.heapIdx)
			delete(s.byID, id)
		}
	}
	delete(s.byPtr, ptr)
	s.count.Store(int64(len(s.byID)))
	return removed
}

// CountForPointer returns the number of active volatile reservations on ptr.
func (s *provStore) CountForPointer(ptr queue.PointerKey) int64 {
	if s == nil || s.count.Load() == 0 {
		return 0
	}
	s.mu.Lock()
	n := int64(len(s.byPtr[ptr]))
	s.mu.Unlock()
	return n
}

// MaxExpiryForPointer returns the maximum LeaseExpiresAtMS across active
// volatile reservations on ptr (or 0 if none).
func (s *provStore) MaxExpiryForPointer(ptr queue.PointerKey) int64 {
	if s == nil || s.count.Load() == 0 {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	set := s.byPtr[ptr]
	var maxExp int64
	for id := range set {
		if e, ok := s.byID[id]; ok && e.LeaseExpiresAtMS > maxExp {
			maxExp = e.LeaseExpiresAtMS
		}
	}
	return maxExp
}

// CollectExpired copies expired reservations so Scavenge can lock the
// stripe before it checks the token again in DeleteIfExpired.
func (s *provStore) CollectExpired(nowMS int64, maxItems int) []provEntry {
	if s == nil || s.count.Load() == 0 {
		return nil
	}
	if maxItems <= 0 {
		maxItems = 256
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.expHeap)
	if n == 0 || s.expHeap[0].LeaseExpiresAtMS > nowMS {
		return nil
	}
	var batch [256]int
	matches := earliestExpired(batch[:0], n, maxItems, s.expHeap.Less, func(i int) bool {
		return s.expHeap[i].LeaseExpiresAtMS <= nowMS
	})
	out := make([]provEntry, len(matches))
	for i, index := range matches {
		out[i] = s.expHeap[index].provEntry
	}
	return out
}

// ListPointers returns the distinct pointers currently holding volatile
// reservations.
func (s *provStore) ListPointers() []queue.PointerKey {
	if s == nil || s.count.Load() == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.byPtr) == 0 {
		return nil
	}
	out := make([]queue.PointerKey, 0, len(s.byPtr))
	for ptr := range s.byPtr {
		out = append(out, ptr)
	}
	return out
}

// Clear drops every volatile reservation in DRAM (used during checkpoint
// restore and table close after stripes have been reset).
func (s *provStore) Clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	clear(s.byID)
	clear(s.byPtr)
	s.expHeap = nil
	s.count.Store(0)
	s.mu.Unlock()
}
