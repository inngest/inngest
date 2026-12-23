package engine

import (
	"container/heap"
	"math"
	"slices"
	"sync/atomic"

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
	// ProvToken optionally records the original uint64 volatile provisional token
	// when this confirmed lease originated from OpConfirmLease so batch RPCs
	// (ConfirmLeaseBatch retry, AckLeaseBatch, UnclaimAndPark) carrying the
	// caller's uint64 token validate identically across replicas and failovers.
	ProvToken        uint64
	ClaimedAtMS      int64
	LeaseExpiresAtMS int64
	ClientID         string
	HotHandle        ArenaHandle // 0 for cold items
	IsCold           bool
	// BodyDirty is true when an in-place metadata mutation (such as
	// MutateItemByID with ResetAttempt) updated InProgEntry fields without
	// rewriting the backing Arena/coldlog body, so subsequent UnclaimAndPark
	// or Requeue must carry the full body into the WAL.
	BodyDirty bool
	// Primary-local cached ItemID and ConstraintKeys populated at Claim/Confirm
	// time so Requeue(ReplacePayload: true) skips reading old cold payloads.
	CachedItemID         []byte
	CachedConstraintKeys []byte
	HasCachedMeta        bool
	// SkipGroupRemove is set for transient recovery-only inProg leases whose
	// earlier OpEnqueue was skipped via a future tombstone and therefore never
	// incremented tracker.groupPtrs.
	SkipGroupRemove bool
	// RecoveryPreDeleted is true when applyClaimLocked reconstructed this cold
	// lease without decrementing ColdCount because Pebble already deleted or
	// rewrote the item ahead of checkpoint.bin.
	RecoveryPreDeleted bool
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
	digest  logicalDigest
	count   atomic.Int64
}

func newInProgStore() *inProgStore {
	return &inProgStore{
		byID:    make(map[queue.ItemKey]*inProgNode),
		byPtr:   make(map[queue.PointerKey]map[queue.ItemKey]*inProgNode),
		byGroup: make(map[[16]byte]map[queue.ItemKey]*inProgNode),
	}
}

func (s *inProgStore) Len() int {
	return int(s.count.Load())
}

func (s *inProgStore) Contains(key queue.ItemKey) bool {
	if s.count.Load() == 0 {
		return false
	}
	s.mu.Lock()
	_, ok := s.byID[key]
	s.mu.Unlock()
	return ok
}

func (s *inProgStore) Get(key queue.ItemKey) (InProgEntry, bool) {
	if s.count.Load() == 0 {
		return InProgEntry{}, false
	}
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

func (s *inProgStore) ValidateRawToken(key queue.ItemKey, rawTok uint64) (InProgEntry, bool) {
	if rawTok == 0 {
		return InProgEntry{}, false
	}
	s.mu.Lock()
	n, ok := s.byID[key]
	if !ok || (n.entry.Token.Token != rawTok && (n.entry.ProvToken == 0 || n.entry.ProvToken != rawTok)) {
		s.mu.Unlock()
		return InProgEntry{}, false
	}
	e := n.entry
	s.mu.Unlock()
	return e, true
}

func (s *inProgStore) Mutate(key queue.ItemKey, fn func(*InProgEntry)) (InProgEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.byID[key]
	if !ok {
		return InProgEntry{}, false
	}
	if fn != nil {
		oldDigest := inProgEntryDigest(&n.entry)
		oldExp := n.entry.LeaseExpiresAtMS
		fn(&n.entry)
		s.digest.sub(oldDigest)
		s.digest.add(inProgEntryDigest(&n.entry))
		if n.entry.LeaseExpiresAtMS != oldExp && n.heapIdx >= 0 && n.heapIdx < len(s.expHeap) {
			heap.Fix(&s.expHeap, n.heapIdx)
		}
	}
	return n.entry, true
}

func (s *inProgStore) ByGroup(groupID [16]byte) []InProgEntry {
	if groupID == ([16]byte{}) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	gm := s.byGroup[groupID]
	if len(gm) == 0 {
		return nil
	}
	out := make([]InProgEntry, 0, len(gm))
	for _, n := range gm {
		out = append(out, n.entry)
	}
	return out
}

func (s *inProgStore) RemoveByPointer(ptr queue.PointerKey) []InProgEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	pm := s.byPtr[ptr]
	if len(pm) == 0 {
		return nil
	}
	removed := make([]InProgEntry, 0, len(pm))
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

func (s *inProgStore) CountByPointer(ptr queue.PointerKey) int {
	if s.count.Load() == 0 {
		return 0
	}
	s.mu.Lock()
	n := len(s.byPtr[ptr])
	s.mu.Unlock()
	return n
}

func (s *inProgStore) CopyKeysByPointer(ptr queue.PointerKey, dst map[queue.ItemKey]struct{}) map[queue.ItemKey]struct{} {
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

func (s *inProgStore) Put(e InProgEntry) (prev InProgEntry, replaced bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if old, ok := s.byID[e.ItemKey]; ok {
		prev = old.entry
		replaced = true
		s.unlinkNodeLocked(old)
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
	s.digest.add(inProgEntryDigest(&n.entry))
	s.count.Store(int64(len(s.byID)))
	return prev, replaced
}

func (s *inProgStore) SetCachedMeta(key queue.ItemKey, tok queue.LogicalLeaseToken, itemID, constraintKeys []byte) {
	s.mu.Lock()
	if n, ok := s.byID[key]; ok && n.entry.Token == tok {
		n.entry.CachedItemID = slices.Clone(itemID)
		n.entry.CachedConstraintKeys = slices.Clone(constraintKeys)
		n.entry.HasCachedMeta = true
	}
	s.mu.Unlock()
}

func (s *inProgStore) MinEnqueueSeq() uint64 {
	s.mu.Lock()
	var minSeq uint64
	for _, n := range s.byID {
		if n.entry.EnqueueSeq > 0 && (minSeq == 0 || n.entry.EnqueueSeq < minSeq) {
			minSeq = n.entry.EnqueueSeq
		}
	}
	s.mu.Unlock()
	return minSeq
}

func (s *inProgStore) ClearCachedMetaAll() {
	s.mu.Lock()
	for _, n := range s.byID {
		n.entry.CachedItemID = nil
		n.entry.CachedConstraintKeys = nil
		n.entry.HasCachedMeta = false
	}
	s.mu.Unlock()
}

func (s *inProgStore) Extend(key queue.ItemKey, tok queue.LogicalLeaseToken, newExpiresAtMS int64, lastMutSeq uint64) (InProgEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n, ok := s.byID[key]
	if !ok || n.entry.Token != tok {
		return InProgEntry{}, false
	}
	oldDigest := inProgEntryDigest(&n.entry)
	n.entry.LeaseExpiresAtMS = newExpiresAtMS
	if lastMutSeq > n.entry.LastMutSeq {
		n.entry.LastMutSeq = lastMutSeq
	}
	s.digest.sub(oldDigest)
	s.digest.add(inProgEntryDigest(&n.entry))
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
		if n.entry.Flags&queue.ItemFlagFinalize != 0 || queue.IsFinalizePointer(n.entry.Pointer) {
			continue
		}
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

// HasExpired reports in O(1) time whether at least one confirmed lease has
// LeaseExpiresAtMS <= nowMS.
func (s *inProgStore) HasExpired(nowMS int64) bool {
	_, expired := s.oldestExpiredAgeMS(nowMS)
	return expired
}

func (s *inProgStore) oldestExpiredAgeMS(nowMS int64) (int64, bool) {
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

// DetectExpired returns the oldest expired leases and reports whether more
// are due.  keep the leases in the heap until their WAL records apply.
func (s *inProgStore) DetectExpired(nowMS int64, maxItems int) ([]InProgEntry, bool) {
	if maxItems <= 0 {
		return nil, s.HasExpired(nowMS)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.expHeap) == 0 || s.expHeap[0].entry.LeaseExpiresAtMS > nowMS {
		return nil, false
	}

	// Pop expired nodes into result and push them back to preserve O(k log n)
	// exact order without mutating live leases before Scavenge commits.
	popped := make([]*inProgNode, 0, min(maxItems, len(s.expHeap)))
	for len(s.expHeap) > 0 && len(popped) < maxItems && s.expHeap[0].entry.LeaseExpiresAtMS <= nowMS {
		n := heap.Pop(&s.expHeap).(*inProgNode)
		popped = append(popped, n)
	}
	more := len(s.expHeap) > 0 && s.expHeap[0].entry.LeaseExpiresAtMS <= nowMS
	out := make([]InProgEntry, len(popped))
	for i, n := range popped {
		out[i] = n.entry
		heap.Push(&s.expHeap, n)
	}
	return out, more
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
	s.digest = logicalDigest{}
	s.count.Store(0)
	return out
}

func (s *inProgStore) Digest() logicalDigest {
	s.mu.Lock()
	d := s.digest
	s.mu.Unlock()
	return d
}

func (s *inProgStore) RecomputeDigest() logicalDigest {
	s.mu.Lock()
	var d logicalDigest
	for _, n := range s.byID {
		d.add(inProgEntryDigest(&n.entry))
	}
	s.mu.Unlock()
	return d
}

func (s *inProgStore) unlinkNodeLocked(n *inProgNode) {
	s.digest.sub(inProgEntryDigest(&n.entry))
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

func (s *inProgStore) deleteNodeLocked(n *inProgNode) {
	s.unlinkNodeLocked(n)
	s.count.Store(int64(len(s.byID)))
}
