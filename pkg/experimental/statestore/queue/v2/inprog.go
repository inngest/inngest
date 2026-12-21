package queuev2

import (
	"container/heap"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// InProgEntry tracks one actively leased queue item in DRAM using strictly
// logical identity. It never stores physical coldlog PayloadRefs so followers
// replay lease state with zero cold payload reads and zero exact-index probes.
type InProgEntry struct {
	QueueID             uint64
	Pointer             queue.PointerKey
	ItemKey             queue.ItemKey
	EnqueueSeq          uint64
	LastMutSeq          uint64
	GroupID             [16]byte
	AtMS                int64
	Flags               uint16
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries uint32
	EncodedLen          uint32
	Token               queue.LogicalLeaseToken
	ClaimedAtMS         int64
	LeaseExpiresAtMS    int64
	ClientID            string
	HotHandle           ArenaHandle // 0 for cold items
	IsCold              bool
}

type inProgNode struct {
	entry   InProgEntry
	heapIdx int
}

type inProgExpiryHeap []*inProgNode

func (h inProgExpiryHeap) Len() int { return len(h) }

func (h inProgExpiryHeap) Less(i, j int) bool {
	if h[i].entry.LeaseExpiresAtMS != h[j].entry.LeaseExpiresAtMS {
		return h[i].entry.LeaseExpiresAtMS < h[j].entry.LeaseExpiresAtMS
	}
	return h[i].entry.ItemKey.Less(h[j].entry.ItemKey)
}

func (h inProgExpiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIdx = i
	h[j].heapIdx = j
}

func (h *inProgExpiryHeap) Push(x any) {
	n := x.(*inProgNode)
	n.heapIdx = len(*h)
	*h = append(*h, n)
}

func (h *inProgExpiryHeap) Pop() any {
	last := len(*h) - 1
	n := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	n.heapIdx = -1
	return n
}

// inProgStore manages replicated active leases guarded by lockrank.QueueInProg.
type inProgStore struct {
	mu      lockrank.Mutex[lockrank.QueueInProg]
	byID    map[queue.ItemKey]*inProgNode
	byPtr   map[queue.PointerKey]map[queue.ItemKey]*inProgNode
	byGroup map[[16]byte]map[queue.ItemKey]*inProgNode
	expHeap inProgExpiryHeap
}

func newInProgStore() *inProgStore {
	return &inProgStore{
		byID:    make(map[queue.ItemKey]*inProgNode),
		byPtr:   make(map[queue.PointerKey]map[queue.ItemKey]*inProgNode),
		byGroup: make(map[[16]byte]map[queue.ItemKey]*inProgNode),
	}
}

func (s *inProgStore) Len() int {
	s.mu.Lock()
	n := len(s.byID)
	s.mu.Unlock()
	return n
}

func (s *inProgStore) Contains(key queue.ItemKey) bool {
	s.mu.Lock()
	_, ok := s.byID[key]
	s.mu.Unlock()
	return ok
}

func (s *inProgStore) Get(key queue.ItemKey) (InProgEntry, bool) {
	s.mu.Lock()
	n, ok := s.byID[key]
	if !ok {
		s.mu.Unlock()
		return InProgEntry{}, false
	}
	e := n.entry
	s.mu.Unlock()
	return e, true
}

func (s *inProgStore) Validate(key queue.ItemKey, tok queue.LogicalLeaseToken) (InProgEntry, bool) {
	s.mu.Lock()
	n, ok := s.byID[key]
	if !ok || n.entry.Token != tok {
		s.mu.Unlock()
		return InProgEntry{}, false
	}
	e := n.entry
	s.mu.Unlock()
	return e, true
}

func (s *inProgStore) CountByPointer(ptr queue.PointerKey) int {
	s.mu.Lock()
	n := len(s.byPtr[ptr])
	s.mu.Unlock()
	return n
}

func (s *inProgStore) Put(e InProgEntry) (prev InProgEntry, replaced bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if old, ok := s.byID[e.ItemKey]; ok {
		prev = old.entry
		replaced = true
		s.deleteNodeLocked(old)
	}
	n := &inProgNode{entry: e, heapIdx: -1}
	s.byID[e.ItemKey] = n
	pm := s.byPtr[e.Pointer]
	if pm == nil {
		pm = make(map[queue.ItemKey]*inProgNode)
		s.byPtr[e.Pointer] = pm
	}
	pm[e.ItemKey] = n
	if e.GroupID != ([16]byte{}) {
		gm := s.byGroup[e.GroupID]
		if gm == nil {
			gm = make(map[queue.ItemKey]*inProgNode)
			s.byGroup[e.GroupID] = gm
		}
		gm[e.ItemKey] = n
	}
	heap.Push(&s.expHeap, n)
	return prev, replaced
}

func (s *inProgStore) Extend(key queue.ItemKey, tok queue.LogicalLeaseToken, newExpiresAtMS int64, lastMutSeq uint64) (InProgEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n, ok := s.byID[key]
	if !ok || n.entry.Token != tok {
		return InProgEntry{}, false
	}
	n.entry.LeaseExpiresAtMS = newExpiresAtMS
	if lastMutSeq > n.entry.LastMutSeq {
		n.entry.LastMutSeq = lastMutSeq
	}
	heap.Fix(&s.expHeap, n.heapIdx)
	return n.entry, true
}

func (s *inProgStore) Remove(key queue.ItemKey) (InProgEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n, ok := s.byID[key]
	if !ok {
		return InProgEntry{}, false
	}
	e := n.entry
	s.deleteNodeLocked(n)
	return e, true
}

func (s *inProgStore) RemoveIfToken(key queue.ItemKey, tok queue.LogicalLeaseToken) (InProgEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n, ok := s.byID[key]
	if !ok || n.entry.Token != tok {
		return InProgEntry{}, false
	}
	e := n.entry
	s.deleteNodeLocked(n)
	return e, true
}

func (s *inProgStore) RemoveByGroup(groupID [16]byte, maxSeq uint64) []InProgEntry {
	if groupID == ([16]byte{}) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	gm := s.byGroup[groupID]
	if len(gm) == 0 {
		return nil
	}
	var removed []InProgEntry
	for _, n := range gm {
		if maxSeq == 0 || n.entry.EnqueueSeq <= maxSeq {
			removed = append(removed, n.entry)
		}
	}
	for i := range removed {
		if n, ok := s.byID[removed[i].ItemKey]; ok {
			s.deleteNodeLocked(n)
		}
	}
	return removed
}

func (s *inProgStore) RemoveByBulkCancel(scopeL4 [16]byte, startMS, endMS int64, maxSeq uint64) []InProgEntry {
	s.mu.Lock()
	defer s.mu.Unlock()

	fullRange := startMS <= 0 && endMS == math.MaxInt64
	var removed []InProgEntry
	for _, n := range s.byID {
		if n.entry.Pointer.Scope.L4 != scopeL4 {
			continue
		}
		if maxSeq > 0 && n.entry.EnqueueSeq > maxSeq {
			continue
		}
		if !fullRange && n.entry.GroupID == ([16]byte{}) {
			continue
		}
		ts := groupTimestampMS(n.entry.GroupID)
		if ts >= startMS && ts <= endMS {
			removed = append(removed, n.entry)
		}
	}
	for i := range removed {
		if n, ok := s.byID[removed[i].ItemKey]; ok {
			s.deleteNodeLocked(n)
		}
	}
	return removed
}

// DetectExpired returns up to maxItems leases with LeaseExpiresAtMS <= nowMS
// in ascending (LeaseExpiresAtMS, ItemKey) order without removing them.
func (s *inProgStore) DetectExpired(nowMS int64, maxItems int) []InProgEntry {
	if maxItems <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.expHeap) == 0 || s.expHeap[0].entry.LeaseExpiresAtMS > nowMS {
		return nil
	}

	// Pop expired nodes into result and push them back to preserve O(k log n)
	// exact order without mutating live leases before Scavenge commits.
	popped := make([]*inProgNode, 0, min(maxItems, len(s.expHeap)))
	for len(s.expHeap) > 0 && len(popped) < maxItems && s.expHeap[0].entry.LeaseExpiresAtMS <= nowMS {
		n := heap.Pop(&s.expHeap).(*inProgNode)
		popped = append(popped, n)
	}
	out := make([]InProgEntry, len(popped))
	for i, n := range popped {
		out[i] = n.entry
		heap.Push(&s.expHeap, n)
	}
	return out
}

func (s *inProgStore) SnapshotAll() []InProgEntry {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]InProgEntry, 0, len(s.byID))
	for _, n := range s.byID {
		out = append(out, n.entry)
	}
	return out
}

func (s *inProgStore) Clear() []InProgEntry {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]InProgEntry, 0, len(s.byID))
	for _, n := range s.byID {
		out = append(out, n.entry)
	}
	clear(s.byID)
	clear(s.byPtr)
	clear(s.byGroup)
	s.expHeap = nil
	return out
}

func (s *inProgStore) deleteNodeLocked(n *inProgNode) {
	delete(s.byID, n.entry.ItemKey)
	if pm := s.byPtr[n.entry.Pointer]; pm != nil {
		delete(pm, n.entry.ItemKey)
		if len(pm) == 0 {
			delete(s.byPtr, n.entry.Pointer)
		}
	}
	if n.entry.GroupID != ([16]byte{}) {
		if gm := s.byGroup[n.entry.GroupID]; gm != nil {
			delete(gm, n.entry.ItemKey)
			if len(gm) == 0 {
				delete(s.byGroup, n.entry.GroupID)
			}
		}
	}
	if n.heapIdx >= 0 && n.heapIdx < len(s.expHeap) {
		heap.Remove(&s.expHeap, n.heapIdx)
	}
}
