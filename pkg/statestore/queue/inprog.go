package queue

import (
	"github.com/inngest/inngest/pkg/statestore/internal/lockrank"
)

const (
	// DefaultProvisionalTTLMS is the default 2-second TTL for provisional claims.
	DefaultProvisionalTTLMS int64 = 2_000

	// DefaultLeaseTTLMS is the default 20-second TTL for confirmed leases.
	DefaultLeaseTTLMS int64 = 20_000
)

// InProgEntry tracks one actively leased queue item in DRAM.
type InProgEntry struct {
	Pointer             PointerKey
	ItemIDHash          uint64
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
	ClientID            [MaxClientIDBytes]byte
	Provisional         bool

	heapIdx int // 0-based index in inProgStore.expHeap, or -1 if not present
}

func (e *InProgEntry) clientIDString() string {
	if e.ClientIDLen == 0 {
		return ""
	}
	return string(e.ClientID[:e.ClientIDLen])
}

func setFixedClientID(dst *[MaxClientIDBytes]byte, src []byte) uint8 {
	n := min(len(src), MaxClientIDBytes)
	copy(dst[:n], src[:n])
	return uint8(n)
}

// ExpiredLease is the pure read result of DetectExpiredLeases.
type ExpiredLease struct {
	Pointer          PointerKey
	ItemIDHash       uint64
	GroupID          [16]byte
	LeaseToken       uint64
	LeaseVersion     uint32
	LeaseExpiresAtMS int64
	AtMS             int64
	EnqueueLSN       uint64
	Attempt          uint32
	Provisional      bool
	ClientID         string
}

// inProgStore manages InProgMap + an intrusive expiry min-heap under QueueInProg.
// Maintaining an exact min-heap ordered by (LeaseExpiresAtMS, ItemIDHash) lets
// DetectExpiredLeases return nil in O(1) whenever no lease is due and visit
// only expired leases in O(k) when leases are due.
type inProgStore struct {
	mu lockrank.Mutex[lockrank.QueueInProg]

	byID    map[uint64]*InProgEntry
	expHeap []*InProgEntry
}

func newInProgStore() *inProgStore {
	return &inProgStore{
		byID: make(map[uint64]*InProgEntry),
	}
}

func inProgHeapLess(a, b *InProgEntry) bool {
	if a.LeaseExpiresAtMS != b.LeaseExpiresAtMS {
		return a.LeaseExpiresAtMS < b.LeaseExpiresAtMS
	}
	return a.ItemIDHash < b.ItemIDHash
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

// Put inserts or replaces an active lease in InProgMap and the expiry min-heap.
func (s *inProgStore) Put(e *InProgEntry) (prev *InProgEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, exists := s.byID[e.ItemIDHash]; exists {
		s.heapRemoveLocked(old)
		prev = old
	}
	s.byID[e.ItemIDHash] = e
	s.heapPushLocked(e)
	return prev
}

// Get returns a value copy of the active lease for itemIDHash if present.
func (s *inProgStore) Get(itemIDHash uint64) (InProgEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok {
		return InProgEntry{}, false
	}
	return *e, true
}

// Validate checks that itemIDHash is leased with leaseToken and returns a copy.
func (s *inProgStore) Validate(itemIDHash, leaseToken uint64) (InProgEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok || e.LeaseToken != leaseToken {
		return InProgEntry{}, false
	}
	return *e, true
}

// Extend updates an active lease's expiry, LastMutLSN, LeaseVersion, and
// provisional/confirmed state if leaseToken matches.
func (s *inProgStore) Extend(itemIDHash, leaseToken uint64, newExpiresAtMS int64, confirm bool, lsn uint64) (bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[itemIDHash]
	if !ok {
		return false, false
	}
	if e.LeaseToken != leaseToken {
		return true, false
	}
	e.LeaseExpiresAtMS = newExpiresAtMS
	e.LeaseVersion++
	if lsn > e.LastMutLSN {
		e.LastMutLSN = lsn
	}
	if confirm {
		e.Provisional = false
	}
	s.heapFixLocked(e)
	return true, true
}

// Remove deletes itemIDHash if leaseToken matches (or if requireToken is false).
// Returns (entry, found, tokenMatched).
func (s *inProgStore) Remove(itemIDHash, leaseToken uint64, requireToken bool) (*InProgEntry, bool, bool) {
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
	return e, true, true
}

// RemoveByPointer deletes and returns all in-progress entries belonging to ptr.
func (s *inProgStore) RemoveByPointer(ptr PointerKey) []*InProgEntry {
	return s.RemoveMatching(func(e *InProgEntry) bool {
		return e.Pointer == ptr
	})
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
		out = append(out, *e)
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
		out = append(out, e)
	}
	clear(s.byID)
	clear(s.expHeap)
	s.expHeap = s.expHeap[:0]
	return out
}

// Len returns the number of currently active leases.
func (s *inProgStore) Len() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(len(s.byID))
}
