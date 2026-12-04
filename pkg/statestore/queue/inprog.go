package queue

import (
	"github.com/inngest/inngest/pkg/statestore/internal/lockrank"
)

const (
	// DefaultProvisionalTTLMS is the default 2-second TTL for provisional claims.
	DefaultProvisionalTTLMS int64 = 2_000

	// DefaultLeaseTTLMS is the default 20-second TTL for confirmed leases.
	DefaultLeaseTTLMS int64 = 20_000

	// inProgTickMS is the 100ms granularity of the InProgWheel.
	inProgTickMS int64 = 100

	// inProgWheelSlots is 600 × 100ms = 60 seconds of ring buckets.
	inProgWheelSlots = 600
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

	wheelSlot int // [0..inProgWheelSlots-1] or -1 for overflow
	wheelPos  int // index within its bucket slice for O(1) swap-remove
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

// inProgStore manages InProgMap + the 100ms DRAM InProgWheel under QueueInProg.
type inProgStore struct {
	mu lockrank.Mutex[lockrank.QueueInProg]

	byID     map[uint64]*InProgEntry
	slots    [inProgWheelSlots][]*InProgEntry
	overflow []*InProgEntry
}

func newInProgStore() *inProgStore {
	return &inProgStore{
		byID: make(map[uint64]*InProgEntry),
	}
}

func inProgSlotFor(expiresAtMS int64) int {
	tick := expiresAtMS / inProgTickMS
	s := int(tick % inProgWheelSlots)
	if s < 0 {
		s += inProgWheelSlots
	}
	return s
}

func (s *inProgStore) addToWheelLocked(e *InProgEntry) {
	slot := inProgSlotFor(e.LeaseExpiresAtMS)
	e.wheelSlot = slot
	e.wheelPos = len(s.slots[slot])
	s.slots[slot] = append(s.slots[slot], e)
}

func (s *inProgStore) removeFromWheelLocked(e *InProgEntry) {
	slot := e.wheelSlot
	pos := e.wheelPos
	if slot < 0 {
		if pos >= 0 && pos < len(s.overflow) && s.overflow[pos] == e {
			last := len(s.overflow) - 1
			if pos != last {
				moved := s.overflow[last]
				s.overflow[pos] = moved
				moved.wheelPos = pos
			}
			s.overflow[last] = nil
			s.overflow = s.overflow[:last]
		}
		e.wheelPos = -1
		return
	}
	b := s.slots[slot]
	if pos >= 0 && pos < len(b) && b[pos] == e {
		last := len(b) - 1
		if pos != last {
			moved := b[last]
			b[pos] = moved
			moved.wheelPos = pos
		}
		b[last] = nil
		s.slots[slot] = b[:last]
	}
	e.wheelPos = -1
}

// Put inserts or replaces an active lease in InProgMap and InProgWheel.
func (s *inProgStore) Put(e *InProgEntry) (prev *InProgEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, exists := s.byID[e.ItemIDHash]; exists {
		s.removeFromWheelLocked(old)
		prev = old
	}
	s.byID[e.ItemIDHash] = e
	s.addToWheelLocked(e)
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
	s.removeFromWheelLocked(e)
	e.LeaseExpiresAtMS = newExpiresAtMS
	e.LeaseVersion++
	if lsn > e.LastMutLSN {
		e.LastMutLSN = lsn
	}
	if confirm {
		e.Provisional = false
	}
	s.addToWheelLocked(e)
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
	s.removeFromWheelLocked(e)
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
			s.removeFromWheelLocked(e)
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
	if len(s.byID) == 0 || maxItems <= 0 {
		return nil
	}
	var out []ExpiredLease
	for i := 0; i < inProgWheelSlots; i++ {
		for _, e := range s.slots[i] {
			if e.LeaseExpiresAtMS <= nowMS {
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
				if len(out) >= maxItems {
					return out
				}
			}
		}
	}
	for _, e := range s.overflow {
		if e.LeaseExpiresAtMS <= nowMS {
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
			if len(out) >= maxItems {
				return out
			}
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
		out = append(out, e)
	}
	clear(s.byID)
	for i := 0; i < inProgWheelSlots; i++ {
		clear(s.slots[i])
		s.slots[i] = s.slots[i][:0]
	}
	clear(s.overflow)
	s.overflow = s.overflow[:0]
	return out
}

// Len returns the number of currently active leases.
func (s *inProgStore) Len() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(len(s.byID))
}
