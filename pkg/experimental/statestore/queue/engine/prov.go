package engine

import (
	"container/heap"
	"crypto/rand"
	"encoding/binary"
	"math"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
)

// provEntry tracks one primary-local volatile provisional reservation in DRAM
// prior to ConfirmLease. Cold reservations never allocate hot Arena bytes.
type provEntry struct {
	QueueID             uint64
	Pointer             queue.PointerKey
	ItemKey             queue.ItemKey
	EnqueueSeq          uint64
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
	ItemID              []byte
	ConstraintKeys      []byte
	HotHandle           ArenaHandle // 0 for cold items
	IsCold              bool
}

type provNode struct {
	entry   provEntry
	heapIdx int
}

type provExpiryHeap []*provNode

func (h provExpiryHeap) Len() int { return len(h) }

func (h provExpiryHeap) Less(i, j int) bool {
	if h[i].entry.LeaseExpiresAtMS != h[j].entry.LeaseExpiresAtMS {
		return h[i].entry.LeaseExpiresAtMS < h[j].entry.LeaseExpiresAtMS
	}
	return h[i].entry.ItemKey.Less(h[j].entry.ItemKey)
}

func (h provExpiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIdx = i
	h[j].heapIdx = j
}

func (h *provExpiryHeap) Push(x any) {
	n := x.(*provNode)
	n.heapIdx = len(*h)
	*h = append(*h, n)
}

func (h *provExpiryHeap) Pop() any {
	last := len(*h) - 1
	n := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	n.heapIdx = -1
	return n
}

// provStore tracks primary-local volatile provisional reservations under
// lockrank.QueueProv (strict leaf below QueueStripe/QueueInProg/QueueTracker).
type provStore struct {
	mu      lockrank.Mutex[lockrank.QueueProv]
	byID    map[queue.ItemKey]*provNode
	byPtr   map[queue.PointerKey]map[queue.ItemKey]*provNode
	expHeap provExpiryHeap
	count   atomic.Int64

	// these keys keep concurrent claims from reading the same cold records.
	// they are not leases.  only ReserveIf or WAL apply grants a lease.
	reading map[uint64]map[queue.ItemKey]struct{}
	readGen atomic.Uint64

	termTag uint8
	nextSeq uint64
}

func newProvStore(initTerm uint64) *provStore {
	tag := uint8(initTerm)
	if tag == 0 {
		tag = 1
	}
	return &provStore{
		byID:    make(map[queue.ItemKey]*provNode),
		reading: make(map[uint64]map[queue.ItemKey]struct{}),
		byPtr:   make(map[queue.PointerKey]map[queue.ItemKey]*provNode),
		termTag: tag,
	}
}

func randomLocalVolatileSeq() uint64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	// Keep generated sequences within the 35-bit legacy wire mask so v2
	// volatile tokens also round-trip losslessly through legacy uint64
	// shard-prefixed wire RPCs until the wire protocol carries LogicalLeaseToken.
	seq := binary.LittleEndian.Uint64(b[:]) & queue.LeaseTokenVolatileSeqMask
	if seq == 0 {
		seq = 1
	}
	return seq
}

func (s *provStore) Len() int64 {
	return s.count.Load()
}

func (s *provStore) SetTerm(term uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSeq = 0
	nextTag := uint8(term)
	if nextTag == 0 || nextTag == s.termTag {
		nextTag = s.termTag + 1
		if nextTag == 0 {
			nextTag = 1
		}
	}
	s.termTag = nextTag
}

// SetShardTerm pins the volatile provisional lease token's 8-bit term tag to
// a deterministic non-zero tag derived from the authoritative shard/group Raft
// term (1..255), so a promoted follower in term T+1 always issues a distinct
// term tag from the previous primary in term T.
func (s *provStore) SetShardTerm(term uint64) {
	if term == 0 {
		return
	}
	tag := uint8((term-1)%255) + 1
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSeq = 0
	s.termTag = tag
}

func (s *provStore) allocVolatileTokenLocked(partID partition.PartitionID, epoch partition.OwnershipEpoch) (queue.LogicalLeaseToken, error) {
	if s.nextSeq == 0 {
		s.nextSeq = randomLocalVolatileSeq()
	} else {
		s.nextSeq = (s.nextSeq + 1) & queue.LeaseTokenVolatileSeqMask
		if s.nextSeq == 0 {
			s.nextSeq = 1
		}
	}
	localTok, err := queue.FormatLocalVolatileToken(s.termTag, s.nextSeq)
	if err != nil {
		return queue.LogicalLeaseToken{}, err
	}
	return queue.LogicalLeaseToken{
		PartitionID:    partID,
		OwnershipEpoch: epoch,
		Token:          localTok,
	}, nil
}

func (s *provStore) IsReserved(key queue.ItemKey) bool {
	if s.count.Load() == 0 {
		return false
	}
	s.mu.Lock()
	_, ok := s.byID[key]
	s.mu.Unlock()
	return ok
}

func (s *provStore) CountByPointer(ptr queue.PointerKey) int {
	if s.count.Load() == 0 {
		return 0
	}
	s.mu.Lock()
	n := len(s.byPtr[ptr])
	s.mu.Unlock()
	return n
}

func (s *provStore) CopyKeysByPointer(ptr queue.PointerKey, dst map[queue.ItemKey]struct{}) map[queue.ItemKey]struct{} {
	if s.count.Load() == 0 {
		return dst
	}
	s.mu.Lock()
	pm := s.byPtr[ptr]
	if len(pm) > 0 {
		if dst == nil {
			dst = make(map[queue.ItemKey]struct{}, len(pm))
		}
		for k := range pm {
			dst[k] = struct{}{}
		}
	}
	s.mu.Unlock()
	return dst
}

func (s *provStore) CountsByPointer(ptr queue.PointerKey) (hotProv, coldProv int64) {
	s.mu.Lock()
	for _, n := range s.byPtr[ptr] {
		if n.entry.IsCold {
			coldProv++
		} else {
			hotProv++
		}
	}
	s.mu.Unlock()
	return hotProv, coldProv
}

func (s *provStore) TotalHotColdCounts() (hotProv, coldProv int64) {
	s.mu.Lock()
	for _, n := range s.byID {
		if n.entry.IsCold {
			coldProv++
		} else {
			hotProv++
		}
	}
	s.mu.Unlock()
	return hotProv, coldProv
}

func (s *provStore) MaxExpiryForPointer(ptr queue.PointerKey) int64 {
	s.mu.Lock()
	var maxExp int64
	for _, n := range s.byPtr[ptr] {
		if n.entry.LeaseExpiresAtMS > maxExp {
			maxExp = n.entry.LeaseExpiresAtMS
		}
	}
	s.mu.Unlock()
	return maxExp
}

func (s *provStore) DeleteIfRawToken(key queue.ItemKey, rawTok uint64) (provEntry, bool) {
	if rawTok == 0 {
		return provEntry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.byID[key]
	if !ok || n.entry.Token.Token != rawTok {
		return provEntry{}, false
	}
	e := n.entry
	s.deleteNodeLocked(n)
	return e, true
}

func (s *provStore) DeleteByPointer(ptr queue.PointerKey) []provEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	pm := s.byPtr[ptr]
	if len(pm) == 0 {
		return nil
	}
	removed := make([]provEntry, 0, len(pm))
	for _, n := range pm {
		removed = append(removed, n.entry)
	}
	for i := range removed {
		if n, ok := s.byID[removed[i].ItemKey]; ok {
			s.deleteNodeLocked(n)
		}
	}
	return removed
}

func (s *provStore) Lookup(key queue.ItemKey) (provEntry, bool) {
	s.mu.Lock()
	n, ok := s.byID[key]
	if !ok {
		s.mu.Unlock()
		return provEntry{}, false
	}
	e := n.entry
	s.mu.Unlock()
	return e, true
}

func (s *provStore) Reserve(partID partition.PartitionID, epoch partition.OwnershipEpoch, e provEntry) (queue.LogicalLeaseToken, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.byID[e.ItemKey]; exists {
		return queue.LogicalLeaseToken{}, false, nil
	}
	tok, err := s.allocVolatileTokenLocked(partID, epoch)
	if err != nil {
		return queue.LogicalLeaseToken{}, false, err
	}
	e.Token = tok
	n := &provNode{entry: e, heapIdx: -1}
	s.byID[e.ItemKey] = n
	pm := s.byPtr[e.Pointer]
	if pm == nil {
		pm = make(map[queue.ItemKey]*provNode)
		s.byPtr[e.Pointer] = pm
	}
	pm[e.ItemKey] = n
	heap.Push(&s.expHeap, n)
	s.count.Store(int64(len(s.byID)))
	return tok, true, nil
}

func (s *provStore) Delete(key queue.ItemKey) (provEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n, ok := s.byID[key]
	if !ok {
		return provEntry{}, false
	}
	e := n.entry
	s.deleteNodeLocked(n)
	return e, true
}

func (s *provStore) DeleteIfToken(key queue.ItemKey, tok queue.LogicalLeaseToken) (provEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n, ok := s.byID[key]
	if !ok || n.entry.Token != tok {
		return provEntry{}, false
	}
	e := n.entry
	s.deleteNodeLocked(n)
	return e, true
}

func (s *provStore) DeleteByGroup(groupID [16]byte) []provEntry {
	if groupID == ([16]byte{}) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var removed []provEntry
	for _, n := range s.byID {
		if n.entry.Flags&queue.ItemFlagFinalize != 0 || queue.IsFinalizePointer(n.entry.Pointer) {
			continue
		}
		if n.entry.GroupID == groupID {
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

func (s *provStore) ReserveIf(partID partition.PartitionID, epoch partition.OwnershipEpoch, allow func() bool, e provEntry) (queue.LogicalLeaseToken, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if allow != nil && !allow() {
		return queue.LogicalLeaseToken{}, false, nil
	}
	if _, exists := s.byID[e.ItemKey]; exists {
		return queue.LogicalLeaseToken{}, false, nil
	}
	tok, err := s.allocVolatileTokenLocked(partID, epoch)
	if err != nil {
		return queue.LogicalLeaseToken{}, false, err
	}
	e.Token = tok
	n := &provNode{entry: e, heapIdx: -1}
	s.byID[e.ItemKey] = n
	pm := s.byPtr[e.Pointer]
	if pm == nil {
		pm = make(map[queue.ItemKey]*provNode)
		s.byPtr[e.Pointer] = pm
	}
	pm[e.ItemKey] = n
	heap.Push(&s.expHeap, n)
	s.count.Store(int64(len(s.byID)))
	return tok, true, nil
}

func (s *provStore) DeleteByBulkCancel(scopeL4 [16]byte, startMS, endMS int64, maxSeq uint64) []provEntry {
	s.mu.Lock()
	defer s.mu.Unlock()

	fullRange := startMS <= 0 && endMS == math.MaxInt64
	var removed []provEntry
	for _, n := range s.byID {
		if n.entry.Flags&queue.ItemFlagFinalize != 0 || queue.IsFinalizePointer(n.entry.Pointer) {
			continue
		}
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

// HasExpired reports in O(1) time whether at least one provisional reservation
// has LeaseExpiresAtMS <= nowMS.
func (s *provStore) HasExpired(nowMS int64) bool {
	_, expired := s.oldestExpiredAgeMS(nowMS)
	return expired
}

func (s *provStore) oldestExpiredAgeMS(nowMS int64) (int64, bool) {
	if s.count.Load() == 0 {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.expHeap) == 0 || s.expHeap[0].entry.LeaseExpiresAtMS > nowMS {
		return 0, false
	}
	return nowMS - s.expHeap[0].entry.LeaseExpiresAtMS, true
}

func (s *provStore) PopExpired(nowMS int64, limit int) []provEntry {
	if limit <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []provEntry
	for len(s.expHeap) > 0 && len(out) < limit && s.expHeap[0].entry.LeaseExpiresAtMS <= nowMS {
		n := s.expHeap[0]
		out = append(out, n.entry)
		s.deleteNodeLocked(n)
	}
	return out
}

func (s *provStore) ClearAll() []provEntry {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]provEntry, 0, len(s.byID))
	for _, n := range s.byID {
		out = append(out, n.entry)
	}
	clear(s.byID)
	clear(s.byPtr)
	clear(s.reading)
	s.readGen.Add(1)
	s.expHeap = nil
	s.count.Store(0)
	return out
}

func (s *provStore) deleteNodeLocked(n *provNode) {
	delete(s.byID, n.entry.ItemKey)
	if pm := s.byPtr[n.entry.Pointer]; pm != nil {
		delete(pm, n.entry.ItemKey)
		if len(pm) == 0 {
			delete(s.byPtr, n.entry.Pointer)
		}
	}
	if n.heapIdx >= 0 && n.heapIdx < len(s.expHeap) {
		heap.Remove(&s.expHeap, n.heapIdx)
	}
	s.count.Store(int64(len(s.byID)))
}

func (s *provStore) readingCount(qid uint64) int {
	s.mu.Lock()
	n := len(s.reading[qid])
	s.mu.Unlock()
	return n
}

// selectColdReads requires a sorted list of cold items from a parallel queue.
// check both lease maps together so a confirmation cannot move a key
// between checks.  compact the private scan result before reading payloads.
func (p *Partition) selectColdReads(qid, gen uint64, items []coldstore.ColdItem, limit int) ([]coldstore.ColdItem, bool) {
	p.inProg.mu.Lock()
	defer p.inProg.mu.Unlock()
	s := p.prov
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readGen.Load() != gen {
		return nil, false
	}
	reading := s.reading[qid]
	selected := items[:0]
	busy := false
	for _, item := range items {
		key := item.ItemKey
		if s.byID[key] != nil || p.inProg.byID[key] != nil {
			continue
		}
		if _, exists := reading[key]; exists {
			busy = true
			continue
		}
		if reading == nil {
			reading = make(map[queue.ItemKey]struct{})
			s.reading[qid] = reading
		}
		reading[key] = struct{}{}
		selected = append(selected, item)
		if len(selected) == limit {
			break
		}
	}
	return selected, busy && len(selected) == 0
}

func (s *provStore) releaseColdReads(qid, gen uint64, items []coldstore.ColdItem) {
	if len(items) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// a role change clears the map.  a late read must leave the new
	// primary's keys in place even when the queue ID is unchanged.
	if s.readGen.Load() != gen {
		return
	}
	reading := s.reading[qid]
	for _, item := range items {
		delete(reading, item.ItemKey)
	}
	if len(reading) == 0 {
		delete(s.reading, qid)
	}
}
