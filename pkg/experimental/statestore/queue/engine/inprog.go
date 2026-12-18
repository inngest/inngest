package engine

import (
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// InProgEntry tracks one actively leased queue item in DRAM.
type InProgEntry struct {
	Pointer             queue.PointerKey
	ItemIDHash          queue.ItemKey
	GroupID             [16]byte
	AtMS                int64
	EnqueueLSN          uint64
	LastMutLSN          uint64
	Flags               uint16
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries uint32
	ArenaHandle         ArenaHandle
	EncodedLen          uint32
	LeaseToken          uint64
	LeaseVersion        uint32
	ClaimedAtMS         int64
	LeaseExpiresAtMS    int64
	OwnerID             [16]byte
	ClientIDLen         uint8
	ClientID            [queue.MaxClientIDBytes]byte
	Provisional         bool

	heapIdx int          // 0-based index in inProgStore.expHeap, or -1 if not present
	ptrPrev *InProgEntry // intrusive doubly-linked list for inProgStore.byPtrHead[Pointer]
	ptrNext *InProgEntry // intrusive doubly-linked list for inProgStore.byPtrHead[Pointer]
}

// clientKey is a fixed-size, comparable, zero-allocation key for per-client
// active lease and death tracking.
type clientKey struct {
	buf [queue.MaxClientIDBytes]byte
	n   uint8
}

func clientKeyFromString(s string) clientKey {
	var k clientKey
	n := min(len(s), queue.MaxClientIDBytes)
	copy(k.buf[:n], s[:n])
	k.n = uint8(n)
	return k
}

func (k clientKey) isEmpty() bool {
	return k.n == 0
}

func (k clientKey) String() string {
	if k.n == 0 {
		return ""
	}
	return string(k.buf[:k.n])
}

func (e *InProgEntry) clientKey() clientKey {
	return clientKey{buf: e.ClientID, n: e.ClientIDLen}
}

func (e *InProgEntry) clientIDString() string {
	if e.ClientIDLen == 0 {
		return ""
	}
	return string(e.ClientID[:e.ClientIDLen])
}

func setFixedClientID(dst *[queue.MaxClientIDBytes]byte, src []byte) uint8 {
	n := min(len(src), queue.MaxClientIDBytes)
	copy(dst[:n], src[:n])
	clear(dst[n:])
	return uint8(n)
}

// ExpiredLease is the pure read result of DetectExpiredLeases.
type ExpiredLease struct {
	Pointer          queue.PointerKey
	ItemIDHash       queue.ItemKey
	GroupID          [16]byte
	LeaseToken       uint64
	LeaseVersion     uint32
	LeaseExpiresAtMS int64
	AtMS             int64
	EnqueueLSN       uint64
	LastMutLSN       uint64
	Attempt          uint32
	Provisional      bool
	ClientID         string
}

// inProgStore manages InProgMap + an intrusive expiry min-heap + an intrusive
// per-pointer doubly-linked list under QueueInProg.
// Maintaining an exact min-heap ordered by (LeaseExpiresAtMS, ItemIDHash) lets
// DetectExpiredLeases return nil in O(1) whenever no lease is due and visit
// only expired leases in O(k) when leases are due.
// Maintaining per-pointer intrusive doubly-linked lists in byPtrHead lets
// RemoveByPointer and ProvisionalStatsForPointer run in O(leases_on_ptr)
// instead of scanning all active leases on the shard.
type inProgStore struct {
	mu lockrank.Mutex[lockrank.QueueInProg]

	byID      map[queue.ItemKey]*InProgEntry
	byPtrHead map[queue.PointerKey]*InProgEntry
	expHeap   []*InProgEntry
}

func newInProgStore() *inProgStore {
	return &inProgStore{
		byID:      make(map[queue.ItemKey]*InProgEntry),
		byPtrHead: make(map[queue.PointerKey]*InProgEntry),
	}
}

func copyEntryValue(e *InProgEntry) InProgEntry {
	cp := *e
	cp.ptrPrev = nil
	cp.ptrNext = nil
	return cp
}

func (s *inProgStore) linkByPtrLocked(e *InProgEntry) {
	head := s.byPtrHead[e.Pointer]
	e.ptrPrev = nil
	e.ptrNext = head
	if head != nil {
		head.ptrPrev = e
	}
	s.byPtrHead[e.Pointer] = e
}

func (s *inProgStore) unlinkByPtrLocked(e *InProgEntry) {
	prev := e.ptrPrev
	next := e.ptrNext
	if prev != nil {
		prev.ptrNext = next
	} else if s.byPtrHead[e.Pointer] == e {
		if next != nil {
			s.byPtrHead[e.Pointer] = next
		} else {
			delete(s.byPtrHead, e.Pointer)
		}
	}
	if next != nil {
		next.ptrPrev = prev
	}
	e.ptrPrev = nil
	e.ptrNext = nil
}

func inProgHeapLess(a, b *InProgEntry) bool {
	if a.LeaseExpiresAtMS != b.LeaseExpiresAtMS {
		return a.LeaseExpiresAtMS < b.LeaseExpiresAtMS
	}
	return a.ItemIDHash.Less(b.ItemIDHash)
}

func (s *inProgStore) heapSwapLocked(i, j int) {
	s.expHeap[i], s.expHeap[j] = s.expHeap[j], s.expHeap[i]
	s.expHeap[i].heapIdx = i
	s.expHeap[j].heapIdx = j
}

func (s *inProgStore) heapUpLocked(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if !inProgHeapLess(s.expHeap[i], s.expHeap[p]) {
			break
		}
		s.heapSwapLocked(i, p)
		i = p
	}
}

func (s *inProgStore) heapDownLocked(i int) bool {
	i0 := i
	n := len(s.expHeap)
	for {
		left := 2*i + 1
		if left >= n {
			break
		}
		smallest := left
		if right := left + 1; right < n && inProgHeapLess(s.expHeap[right], s.expHeap[left]) {
			smallest = right
		}
		if !inProgHeapLess(s.expHeap[smallest], s.expHeap[i]) {
			break
		}
		s.heapSwapLocked(i, smallest)
		i = smallest
	}
	return i > i0
}

func (s *inProgStore) heapPushLocked(e *InProgEntry) {
	idx := len(s.expHeap)
	e.heapIdx = idx
	s.expHeap = append(s.expHeap, e)
	s.heapUpLocked(idx)
}

func (s *inProgStore) heapRemoveLocked(e *InProgEntry) {
	idx := e.heapIdx
	n := len(s.expHeap)
	if idx < 0 || idx >= n || s.expHeap[idx] != e {
		e.heapIdx = -1
		return
	}
	last := n - 1
	if idx != last {
		s.heapSwapLocked(idx, last)
	}
	s.expHeap[last] = nil
	s.expHeap = s.expHeap[:last]
	e.heapIdx = -1
	if idx < len(s.expHeap) {
		if !s.heapDownLocked(idx) {
			s.heapUpLocked(idx)
		}
	}
}

func (s *inProgStore) heapFixLocked(e *InProgEntry) {
	idx := e.heapIdx
	if idx < 0 || idx >= len(s.expHeap) || s.expHeap[idx] != e {
		return
	}
	if !s.heapDownLocked(idx) {
		s.heapUpLocked(idx)
	}
}

// Put inserts or replaces an active lease in InProgMap, the expiry min-heap,
// and the per-pointer intrusive list.
func (s *inProgStore) Put(e *InProgEntry) (prev *InProgEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, exists := s.byID[e.ItemIDHash]; exists {
		s.heapRemoveLocked(old)
		s.unlinkByPtrLocked(old)
		prev = old
	}
	s.byID[e.ItemIDHash] = e
	s.heapPushLocked(e)
	s.linkByPtrLocked(e)
	return prev
}

// Get returns a value copy of the active lease for itemIDHash if present.
func (s *inProgStore) Get(itemIDHash queue.ItemKey) (InProgEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok {
		return InProgEntry{}, false
	}
	return copyEntryValue(e), true
}

// WithEntry invokes fn with a value copy of the active lease for itemIDHash
// while QueueInProg is locked so concurrent AckLease/Cancel/Requeue cannot remove
// the entry or free its ArenaHandle before fn finishes reading from the arena.
func (s *inProgStore) WithEntry(itemIDHash queue.ItemKey, fn func(InProgEntry)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok {
		return false
	}
	fn(copyEntryValue(e))
	return true
}

// WithValidatedEntry invokes fn with QueueInProg locked if itemIDHash is
// actively leased with leaseToken.
func (s *inProgStore) WithValidatedEntry(itemIDHash queue.ItemKey, leaseToken uint64, fn func(InProgEntry)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok || e.LeaseToken != leaseToken {
		return false
	}
	fn(copyEntryValue(e))
	return true
}

// Validate checks that itemIDHash is leased with leaseToken and returns a copy.
func (s *inProgStore) Validate(itemIDHash queue.ItemKey, leaseToken uint64) (InProgEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok || e.LeaseToken != leaseToken {
		return InProgEntry{}, false
	}
	return copyEntryValue(e), true
}

// Extend updates an active lease's expiry, LastMutLSN, LeaseVersion, and
// provisional/confirmed state if leaseToken matches.
func (s *inProgStore) Extend(itemIDHash queue.ItemKey, leaseToken uint64, newExpiresAtMS int64, confirm bool, lsn uint64) (found bool, matched bool, ptr queue.PointerKey, wasProvisional bool, stillProvisional bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok {
		return false, false, queue.PointerKey{}, false, false
	}
	if e.LeaseToken != leaseToken {
		return true, false, e.Pointer, e.Provisional, e.Provisional
	}
	wasProvisional = e.Provisional
	e.LeaseExpiresAtMS = newExpiresAtMS
	e.LeaseVersion++
	if lsn > e.LastMutLSN {
		e.LastMutLSN = lsn
	}
	if confirm {
		e.Provisional = false
	}
	s.heapFixLocked(e)
	return true, true, e.Pointer, wasProvisional, e.Provisional
}

// Mutate updates an active lease in place under QueueInProg (for unleased
// MutateItemByID updates to Attempt/Payload/LastMutLSN). Returns false if not found.
// Callers must not change ItemIDHash or LeaseExpiresAtMS; if Pointer changes,
// the per-pointer intrusive list is relinked automatically.
func (s *inProgStore) Mutate(itemIDHash queue.ItemKey, fn func(*InProgEntry)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok {
		return false
	}
	oldPtr := e.Pointer
	fn(e)
	if e.Pointer != oldPtr {
		newPtr := e.Pointer
		e.Pointer = oldPtr
		s.unlinkByPtrLocked(e)
		e.Pointer = newPtr
		s.linkByPtrLocked(e)
	}
	return true
}

// Remove deletes itemIDHash if leaseToken matches (or if requireToken is false).
// Returns (entry, found, tokenMatched).
func (s *inProgStore) Remove(itemIDHash queue.ItemKey, leaseToken uint64, requireToken bool) (*InProgEntry, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok {
		return nil, false, false
	}
	if requireToken && e.LeaseToken != leaseToken {
		return nil, true, false
	}
	delete(s.byID, itemIDHash)
	s.heapRemoveLocked(e)
	s.unlinkByPtrLocked(e)
	return e, true, true
}

// RemoveByPointer deletes and returns all in-progress entries belonging to ptr
// in O(leases_on_ptr) time.
func (s *inProgStore) RemoveByPointer(ptr queue.PointerKey) []*InProgEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	head := s.byPtrHead[ptr]
	if head == nil {
		return nil
	}
	delete(s.byPtrHead, ptr)
	var removed []*InProgEntry
	for e := head; e != nil; {
		next := e.ptrNext
		e.ptrPrev = nil
		e.ptrNext = nil
		delete(s.byID, e.ItemIDHash)
		s.heapRemoveLocked(e)
		removed = append(removed, e)
		e = next
	}
	return removed
}

// RemoveMatching atomically deletes and returns all in-progress entries
// matching pred under a single QueueInProg lock, never exposing transient
// removal of unrelated live leases.
func (s *inProgStore) RemoveMatching(pred func(*InProgEntry) bool) []*InProgEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	var removed []*InProgEntry
	for id, e := range s.byID {
		if pred(e) {
			delete(s.byID, id)
			s.heapRemoveLocked(e)
			s.unlinkByPtrLocked(e)
			removed = append(removed, e)
		}
	}
	return removed
}

// DetectExpiredLeases is a pure read (no state mutation, no clock read) that
// returns up to maxItems leases whose LeaseExpiresAtMS <= nowMS.
func (s *inProgStore) DetectExpiredLeases(nowMS int64, maxItems int) []ExpiredLease {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.expHeap)
	if n == 0 || maxItems <= 0 || s.expHeap[0].LeaseExpiresAtMS > nowMS {
		return nil
	}
	var out []ExpiredLease
	var stackBuf [64]int
	stack := append(stackBuf[:0], 0)
	for len(stack) > 0 && len(out) < maxItems {
		idx := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		e := s.expHeap[idx]
		if e.LeaseExpiresAtMS > nowMS {
			continue
		}
		out = append(out, ExpiredLease{
			Pointer:          e.Pointer,
			ItemIDHash:       e.ItemIDHash,
			GroupID:          e.GroupID,
			LeaseToken:       e.LeaseToken,
			LeaseVersion:     e.LeaseVersion,
			LeaseExpiresAtMS: e.LeaseExpiresAtMS,
			AtMS:             e.AtMS,
			EnqueueLSN:       e.EnqueueLSN,
			LastMutLSN:       e.LastMutLSN,
			Attempt:          e.Attempt,
			Provisional:      e.Provisional,
			ClientID:         e.clientIDString(),
		})
		right := 2*idx + 2
		if right < n && s.expHeap[right].LeaseExpiresAtMS <= nowMS {
			stack = append(stack, right)
		}
		left := 2*idx + 1
		if left < n && s.expHeap[left].LeaseExpiresAtMS <= nowMS {
			stack = append(stack, left)
		}
	}
	return out
}

// Snapshot returns value copies of all currently leased items (for checkpoints).
func (s *inProgStore) Snapshot() []InProgEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]InProgEntry, 0, len(s.byID))
	for _, e := range s.byID {
		out = append(out, copyEntryValue(e))
	}
	return out
}

// Clear empties the store and returns all removed entries so caller can free
// their ArenaHandles.
func (s *inProgStore) Clear() []*InProgEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*InProgEntry, 0, len(s.byID))
	for _, e := range s.byID {
		e.heapIdx = -1
		e.ptrPrev = nil
		e.ptrNext = nil
		out = append(out, e)
	}
	clear(s.byID)
	clear(s.byPtrHead)
	clear(s.expHeap)
	s.expHeap = s.expHeap[:0]
	return out
}

// ProvisionalStatsForPointer returns the exact number of active provisional
// leases and their maximum LeaseExpiresAtMS for ptr in O(leases_on_ptr) time.
func (s *inProgStore) ProvisionalStatsForPointer(ptr queue.PointerKey) (count int64, maxExpMS int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for e := s.byPtrHead[ptr]; e != nil; e = e.ptrNext {
		if e.Provisional {
			count++
			if e.LeaseExpiresAtMS > maxExpMS {
				maxExpMS = e.LeaseExpiresAtMS
			}
		}
	}
	return count, maxExpMS
}

// Len returns the number of currently active leases.
func (s *inProgStore) Len() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(len(s.byID))
}
