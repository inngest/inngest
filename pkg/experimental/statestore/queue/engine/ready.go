package engine

import (
	"bytes"
	"cmp"
	"fmt"
	"math"
	"slices"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
)

// packQID validates and returns the canonical 64-bit stripe-tagged QueueID.
// desc.EncodeQueueID already packs the 56-bit monotonic sequence in bits 8..63
// and the 8-bit stripe index in bits 0..7, so lookups jump directly to
// p.stripes[stripeIdx] in O(1) without losing any sequence bits.
func packQID(stripeIdx int, qid uint64) uint64 {
	assertInvariant(stripeIdx >= 0 && stripeIdx < queue.StripeCount, "stripeIdx out of range")
	assertInvariant(qid != 0 && desc.QueueIDSeqNum(qid) > 0, "qid must have non-zero sequence")
	assertInvariant(int(desc.QueueIDStripe(qid)) == stripeIdx, "qid stripe tag mismatch")
	return qid
}

// unpackQID extracts the stripe index and QueueID from a packed QueueID.
func unpackQID(packed uint64) (stripeIdx int, qid uint64) {
	assertInvariant(packed != 0, "zero packedQID")
	return int(desc.QueueIDStripe(packed)), packed
}

// ReadySink receives synchronous pointer readiness lifecycle notifications
// decoupled from legacy queue/engine.ReadyHub. Implementations must not call
// back into Partition while executing a callback and must not block.
type ReadySink interface {
	OnPointerReady(ptr queue.PointerKey, minAtMS int64, count int64)
	OnPointerEmpty(ptr queue.PointerKey)
	OnPointerParked(ptr queue.PointerKey, wakeAtMS int64)
	OnPointerUnparked(ptr queue.PointerKey, minAtMS int64, count int64)
}

// ReadyEventSink is an optional extension of ReadySink that receives full
// ReadyEvent payloads (including AwaitingConfirm, ProvisionalCount,
// ProvisionalLeaseUntilMS, and Priority) for ready, awaiting-confirm, and
// unpark transitions.
type ReadyEventSink interface {
	ReadySink
	OnPointerEvent(ev queue.ReadyEvent)
}

// ReadyScopeControlSink is an optional extension of ReadySink invoked
// off-lock after Apply commits scope priority mutations (including Enqueue
// PriorityHint) so ReadyHub weights stay synchronized even on
// ErrMutationOutcomeUnknown or deferred apply.
type ReadyScopeControlSink interface {
	OnScopePriorityChanged(level uint8, scopeID [16]byte, ptr queue.PointerKey)
}

type readyNotificationKind uint8

const (
	notifyReady readyNotificationKind = iota + 1
	notifyAwaitingConfirm
	notifyEmpty
	notifyParked
	notifyUnparked
	notifyParkExpiredLag
	notifyScopePriorityChanged
)

type readyNotification struct {
	kind       readyNotificationKind
	ptr        queue.PointerKey
	minAtMS    int64
	count      int64
	wakeAtMS   int64
	scopeLevel uint8
	scopeID    [16]byte
	event      queue.ReadyEvent
}

type scopeKey struct {
	level   uint8
	scopeID [16]byte
}

type scopePriorityEntry struct {
	priority uint16
	version  uint64
	explicit bool
}

type scopePauseEntry struct {
	paused  bool
	version uint64
}

type bulkCancelRule struct {
	ScopeL4 [16]byte
	StartMS int64
	EndMS   int64
	MaxSeq  uint64
	WALSeq  uint64
}

type scopeCancelEntry struct {
	seq    uint64
	walSeq uint64
}

// itemPtrIndex maps live hot ItemKeys to their packed QueueID under a leaf
// ranked RWMutex so pointerless lookups jump directly to the owning stripe in O(1).
type itemPtrIndex struct {
	mu lockrank.RWMutex[lockrank.QueueTombLeaf]
	m  map[queue.ItemKey]uint64
}

func newItemPtrIndex() *itemPtrIndex {
	return &itemPtrIndex{
		m: make(map[queue.ItemKey]uint64),
	}
}

func (idx *itemPtrIndex) Get(key queue.ItemKey) (uint64, bool) {
	idx.mu.RLock()
	packed, ok := idx.m[key]
	idx.mu.RUnlock()
	return packed, ok
}

func (idx *itemPtrIndex) Set(key queue.ItemKey, packedQID uint64) {
	if packedQID == 0 {
		return
	}
	idx.mu.Lock()
	idx.m[key] = packedQID
	idx.mu.Unlock()
}

func (idx *itemPtrIndex) Delete(key queue.ItemKey) {
	idx.mu.Lock()
	if len(idx.m) > 0 {
		delete(idx.m, key)
		if len(idx.m) == 0 {
			idx.m = make(map[queue.ItemKey]uint64)
		}
	}
	idx.mu.Unlock()
}

func (idx *itemPtrIndex) Clear() {
	idx.mu.Lock()
	if len(idx.m) > 0 {
		idx.m = make(map[queue.ItemKey]uint64)
	}
	idx.mu.Unlock()
}

func (idx *itemPtrIndex) Len() int {
	idx.mu.RLock()
	n := len(idx.m)
	idx.mu.RUnlock()
	return n
}

type itemCancelEntry struct {
	seq        uint64
	shadowOnly bool
}

type groupPtrEntry struct {
	firstQID   uint64
	firstCount uint32
	overflow   map[uint64]uint32 // nil for single-pointer groups
}

type ptrGroupEntry struct {
	firstGroup [16]byte
	hasFirst   bool
	overflow   map[[16]byte]struct{} // nil for single-group pointers
}

type scopePtrEntry struct {
	firstQID uint64
	hasFirst bool
	overflow map[uint64]struct{} // nil for singleton scopes
}

type groupQIDCount struct {
	qid   uint64
	count uint32
}

const (
	// removedItemsRetainSeqWindow, maxRemovedItemsEntries, and
	// removedItemsRetainTTLSec deterministically bound tracker.removedItems on
	// steady-state workloads and drain idle entries to zero map buckets on the
	// replicated WAL clock without depending on local checkpoint timing or
	// replica-local tiering.
	removedItemsRetainSeqWindow uint64 = 4096
	maxRemovedItemsEntries             = 4096
	removedItemsRetainTTLSec    uint32 = 30 * 60

	// defaultFIFOIdleTTLSec retains empty FIFO pointer membership across
	// descriptor release, lazy cancels, and failovers while allowing idle
	// ephemeral FIFO keys to be reclaimed post-drain (Rule #2).
	defaultFIFOIdleTTLSec  uint32 = 30 * 60
	maxTrackedFIFOPointers        = 65536
)

type removedItemEntry struct {
	enqSeq      uint64
	removeSeq   uint64
	removeAtSec uint32
}

type removedQueueEntry struct {
	key         queue.ItemKey
	removeSeq   uint64
	removeAtSec uint32
}

func fifoExpireSec(nowMS, atMS, leaseExpMS int64) uint32 {
	base := msToSec(nowMS)
	if s := msToSec(atMS); s > base {
		base = s
	}
	if s := msToSec(leaseExpMS); s > base {
		base = s
	}
	if base > math.MaxUint32-defaultFIFOIdleTTLSec {
		return math.MaxUint32
	}
	return base + defaultFIFOIdleTTLSec
}

type prioritySnapshot struct {
	scopePriorities   map[scopeKey]uint16
	pointerPriorities map[queue.PointerKey]uint16
}

// trackerStore tracks cancel tombstones, refcounted group-to-pointer routing
// hints, scope priorities, and scope pause flags under lockrank.QueueTracker.
type trackerStore struct {
	mu lockrank.Mutex[lockrank.QueueTracker]

	prioSnap atomic.Pointer[prioritySnapshot]

	hasAnyCancelsAtomic       atomic.Bool
	hasAnyItemCancelAtomic    atomic.Bool
	hasAnyPointerCancelAtomic atomic.Bool
	hasAnyGroupOrBulkAtomic   atomic.Bool
	hasAnyRemovedItemAtomic   atomic.Bool
	removedFloorSeqAtomic     atomic.Uint64
	hasAnyPauseAtomic         atomic.Bool
	hasAnyFIFOAtomic          atomic.Bool

	itemCancels         map[queue.ItemKey]itemCancelEntry
	removedFloorSeq     uint64
	removedItems        map[queue.ItemKey]removedItemEntry
	removedQueue        []removedQueueEntry
	removedQueueHead    int
	groupCancels        map[[16]byte]scopeCancelEntry
	pointerCancels      map[queue.PointerKey]scopeCancelEntry
	bulkCancels         []bulkCancelRule
	groupPtrs           map[[16]byte]groupPtrEntry
	ptrGroups           map[uint64]ptrGroupEntry
	scopePtrs           map[[16]byte]scopePtrEntry
	dirtyColdCancelQIDs map[uint64]struct{}
	scopePriorities     map[scopeKey]scopePriorityEntry
	pointerPriorities   map[queue.PointerKey]scopePriorityEntry
	scopePauses         map[scopeKey]scopePauseEntry
	// fifoPointers persists FIFO pointer membership outside releasable
	// descriptors (A9) so empty descriptor release on one replica never
	// causes Leader/Follower disagreement while another holds lazy-canceled
	// cold rows. Values store the deterministic replicated idle expiry
	// timestamp (unix seconds) so drained ephemeral FIFO keys return to
	// baseline post-drain instead of growing monotonically forever.
	// fifoHeap orders entries deterministically by (expSec, canonical ptr)
	// for O(log N) replicated over-cap eviction in markFIFO and O(1) idle
	// checkpoint checks.
	fifoPointers map[queue.PointerKey]uint32
	fifoHeap     []fifoExpireCandidate

	// Incremental 128-bit additive digests over pauses, priorities, and FIFO
	// pointers (guarded by mu).
	metaDigest logicalDigest
	fifoDigest logicalDigest
}

func newTrackerStore() *trackerStore {
	return &trackerStore{
		itemCancels:         make(map[queue.ItemKey]itemCancelEntry),
		removedItems:        make(map[queue.ItemKey]removedItemEntry),
		groupCancels:        make(map[[16]byte]scopeCancelEntry),
		pointerCancels:      make(map[queue.PointerKey]scopeCancelEntry),
		groupPtrs:           make(map[[16]byte]groupPtrEntry),
		ptrGroups:           make(map[uint64]ptrGroupEntry),
		scopePtrs:           make(map[[16]byte]scopePtrEntry),
		dirtyColdCancelQIDs: make(map[uint64]struct{}),
		scopePriorities:     make(map[scopeKey]scopePriorityEntry),
		pointerPriorities:   make(map[queue.PointerKey]scopePriorityEntry),
		scopePauses:         make(map[scopeKey]scopePauseEntry),
		fifoPointers:        make(map[queue.PointerKey]uint32),
	}
}

func (t *trackerStore) refreshAtomicFlagsLocked() {
	hasItem := len(t.itemCancels) > 0
	hasPtr := len(t.pointerCancels) > 0
	hasGrpOrBulk := len(t.groupCancels) > 0 || len(t.bulkCancels) > 0
	t.hasAnyItemCancelAtomic.Store(hasItem)
	t.hasAnyPointerCancelAtomic.Store(hasPtr)
	t.hasAnyGroupOrBulkAtomic.Store(hasGrpOrBulk)
	t.hasAnyCancelsAtomic.Store(hasItem || hasPtr || hasGrpOrBulk)
	t.hasAnyRemovedItemAtomic.Store(len(t.removedItems) > 0)
	t.removedFloorSeqAtomic.Store(t.removedFloorSeq)
	t.hasAnyPauseAtomic.Store(len(t.scopePauses) > 0)
	t.hasAnyFIFOAtomic.Store(len(t.fifoPointers) > 0)
}

func fifoCandidateLess(a, b fifoExpireCandidate) bool {
	if a.expSec != b.expSec {
		return a.expSec < b.expSec
	}
	var ba, bb [queue.PointerKeyWireLen]byte
	a.ptr.EncodeCanonical(&ba)
	b.ptr.EncodeCanonical(&bb)
	return bytes.Compare(ba[:], bb[:]) < 0
}

func (t *trackerStore) fifoHeapPushLocked(c fifoExpireCandidate) {
	t.fifoHeap = append(t.fifoHeap, c)
	i := len(t.fifoHeap) - 1
	for i > 0 {
		parent := (i - 1) / 2
		if !fifoCandidateLess(t.fifoHeap[i], t.fifoHeap[parent]) {
			break
		}
		t.fifoHeap[i], t.fifoHeap[parent] = t.fifoHeap[parent], t.fifoHeap[i]
		i = parent
	}
}

func (t *trackerStore) fifoHeapPopLocked() fifoExpireCandidate {
	last := len(t.fifoHeap) - 1
	top := t.fifoHeap[0]
	t.fifoHeap[0] = t.fifoHeap[last]
	t.fifoHeap[last] = fifoExpireCandidate{}
	t.fifoHeap = t.fifoHeap[:last]
	t.fifoHeapSiftDownLocked(0)
	return top
}

func (t *trackerStore) fifoHeapSiftDownLocked(i int) {
	n := len(t.fifoHeap)
	for {
		left := 2*i + 1
		if left >= n {
			break
		}
		smallest := left
		if right := left + 1; right < n && fifoCandidateLess(t.fifoHeap[right], t.fifoHeap[left]) {
			smallest = right
		}
		if !fifoCandidateLess(t.fifoHeap[smallest], t.fifoHeap[i]) {
			break
		}
		t.fifoHeap[i], t.fifoHeap[smallest] = t.fifoHeap[smallest], t.fifoHeap[i]
		i = smallest
	}
}

func (t *trackerStore) rebuildFIFOHeapLocked() {
	if len(t.fifoPointers) == 0 {
		t.fifoHeap = nil
		return
	}
	h := make([]fifoExpireCandidate, 0, len(t.fifoPointers))
	for ptr, expSec := range t.fifoPointers {
		h = append(h, fifoExpireCandidate{ptr: ptr, expSec: expSec})
	}
	t.fifoHeap = h
	for i := len(t.fifoHeap)/2 - 1; i >= 0; i-- {
		t.fifoHeapSiftDownLocked(i)
	}
}

func (t *trackerStore) maybeCompactFIFOHeapLocked() {
	if len(t.fifoPointers) == 0 {
		t.fifoHeap = nil
		return
	}
	if len(t.fifoHeap) > max(len(t.fifoPointers)*2, 1024) {
		t.rebuildFIFOHeapLocked()
	}
}

func (t *trackerStore) markFIFO(ptr queue.PointerKey, expireAtSec uint32) {
	if expireAtSec == 0 {
		expireAtSec = defaultFIFOIdleTTLSec
	}
	t.mu.Lock()
	cur, ok := t.fifoPointers[ptr]
	if !ok {
		// Deterministic replicated over-cap eviction ordered strictly by
		// (expSec, canonical ptr) so all replicas evict the exact same entry
		// independently of Checkpoint timing or Go map iteration order.
		for len(t.fifoPointers) >= maxTrackedFIFOPointers && len(t.fifoHeap) > 0 {
			minCand := t.fifoHeapPopLocked()
			if liveExp, exists := t.fifoPointers[minCand.ptr]; !exists || liveExp != minCand.expSec {
				continue
			}
			delete(t.fifoPointers, minCand.ptr)
			t.fifoDigest.sub(fifoPointerDigest(minCand.ptr.PointerHash(), minCand.expSec))
		}
		t.fifoPointers[ptr] = expireAtSec
		t.fifoDigest.add(fifoPointerDigest(ptr.PointerHash(), expireAtSec))
		t.fifoHeapPushLocked(fifoExpireCandidate{ptr: ptr, expSec: expireAtSec})
		t.maybeCompactFIFOHeapLocked()
	} else if expireAtSec > cur {
		t.fifoDigest.sub(fifoPointerDigest(ptr.PointerHash(), cur))
		t.fifoPointers[ptr] = expireAtSec
		t.fifoDigest.add(fifoPointerDigest(ptr.PointerHash(), expireAtSec))
		t.fifoHeapPushLocked(fifoExpireCandidate{ptr: ptr, expSec: expireAtSec})
		t.maybeCompactFIFOHeapLocked()
	}
	t.hasAnyFIFOAtomic.Store(len(t.fifoPointers) > 0)
	t.mu.Unlock()
}

func (t *trackerStore) touchFIFOIfMarked(ptr queue.PointerKey, expireAtSec uint32) {
	if expireAtSec == 0 || !t.hasAnyFIFOAtomic.Load() {
		return
	}
	t.mu.Lock()
	if cur, ok := t.fifoPointers[ptr]; ok && expireAtSec > cur {
		t.fifoDigest.sub(fifoPointerDigest(ptr.PointerHash(), cur))
		t.fifoPointers[ptr] = expireAtSec
		t.fifoDigest.add(fifoPointerDigest(ptr.PointerHash(), expireAtSec))
		t.fifoHeapPushLocked(fifoExpireCandidate{ptr: ptr, expSec: expireAtSec})
		t.maybeCompactFIFOHeapLocked()
	}
	t.mu.Unlock()
}

// isFIFOAt evaluates FIFO membership deterministically on the replicated clock
// nowSec (msToSec(lastAppliedNowMS)) so whether Checkpoint() pruned expired
// entries beforehand never alters Primary, Follower, or Crash-Replay decisions.
func (t *trackerStore) isFIFOAt(ptr queue.PointerKey, nowSec uint32) bool {
	if !t.hasAnyFIFOAtomic.Load() {
		return false
	}
	t.mu.Lock()
	expSec, ok := t.fifoPointers[ptr]
	t.mu.Unlock()
	return ok && expSec > nowSec
}

func (t *trackerStore) isFIFO(ptr queue.PointerKey) bool {
	return t.isFIFOAt(ptr, 0)
}

func (t *trackerStore) deleteExpiredFIFO(ptr queue.PointerKey, nowSec uint32) {
	if !t.hasAnyFIFOAtomic.Load() {
		return
	}
	t.mu.Lock()
	if expSec, ok := t.fifoPointers[ptr]; ok && expSec <= nowSec {
		delete(t.fifoPointers, ptr)
		t.fifoDigest.sub(fifoPointerDigest(ptr.PointerHash(), expSec))
		if len(t.fifoPointers) == 0 {
			t.fifoPointers = make(map[queue.PointerKey]uint32)
			t.fifoHeap = nil
			t.fifoDigest = logicalDigest{}
			t.hasAnyFIFOAtomic.Store(false)
		}
	}
	t.mu.Unlock()
}

type fifoExpireCandidate struct {
	ptr    queue.PointerKey
	expSec uint32
}

// pruneIdleFIFOPointers removes expired (expSec <= nowSec) FIFO pointers that
// have no live sequential descriptor. Over-cap eviction happens deterministically
// inside replicated markFIFO; Checkpoint only reclaims expired entries on the
// replicated clock (msToSec(lastAppliedNowMS)). hasLiveFIFO is invoked strictly
// off tracker.mu so callers may acquire stripe locks without violating lockrank.
func (t *trackerStore) pruneIdleFIFOPointers(
	nowSec uint32,
	hasLiveFIFO func(queue.PointerKey) bool,
) bool {
	if !t.hasAnyFIFOAtomic.Load() {
		return false
	}

	var candidates []fifoExpireCandidate
	t.mu.Lock()
	// O(1) idle fast path: drop stale heap tops and exit immediately if the
	// earliest live expiry is still strictly in the future.
	for len(t.fifoHeap) > 0 {
		top := t.fifoHeap[0]
		liveExp, exists := t.fifoPointers[top.ptr]
		if !exists || liveExp != top.expSec {
			t.fifoHeapPopLocked()
			continue
		}
		if top.expSec > nowSec {
			t.mu.Unlock()
			return false
		}
		break
	}
	for ptr, expSec := range t.fifoPointers {
		if expSec <= nowSec {
			candidates = append(candidates, fifoExpireCandidate{ptr: ptr, expSec: expSec})
		}
	}
	t.mu.Unlock()

	if len(candidates) == 0 {
		return false
	}

	var toDelete []fifoExpireCandidate
	for _, c := range candidates {
		if hasLiveFIFO(c.ptr) {
			continue
		}
		toDelete = append(toDelete, c)
	}
	if len(toDelete) == 0 {
		return false
	}

	pruned := false
	t.mu.Lock()
	for _, c := range toDelete {
		cur, ok := t.fifoPointers[c.ptr]
		if !ok {
			continue
		}
		if cur <= nowSec {
			delete(t.fifoPointers, c.ptr)
			t.fifoDigest.sub(fifoPointerDigest(c.ptr.PointerHash(), cur))
			pruned = true
		}
	}
	if len(t.fifoPointers) == 0 {
		t.fifoPointers = make(map[queue.PointerKey]uint32)
		t.fifoHeap = nil
		t.fifoDigest = logicalDigest{}
		t.hasAnyFIFOAtomic.Store(false)
	} else if pruned {
		t.maybeCompactFIFOHeapLocked()
	}
	t.mu.Unlock()
	return pruned
}

func (t *trackerStore) hasAnyCancels() bool {
	return t.hasAnyCancelsAtomic.Load()
}

func groupTimestampMS(gid [16]byte) int64 {
	return int64(uint64(gid[0])<<40 |
		uint64(gid[1])<<32 |
		uint64(gid[2])<<24 |
		uint64(gid[3])<<16 |
		uint64(gid[4])<<8 |
		uint64(gid[5]))
}

func (t *trackerStore) addPtrGroupLocked(packedQID uint64, groupID [16]byte) {
	e, ok := t.ptrGroups[packedQID]
	if !ok || !e.hasFirst {
		t.ptrGroups[packedQID] = ptrGroupEntry{firstGroup: groupID, hasFirst: true}
		return
	}
	if e.firstGroup == groupID {
		return
	}
	if e.overflow == nil {
		e.overflow = make(map[[16]byte]struct{})
	}
	e.overflow[groupID] = struct{}{}
	t.ptrGroups[packedQID] = e
}

func (t *trackerStore) removePtrGroupLocked(packedQID uint64, groupID [16]byte) {
	e, ok := t.ptrGroups[packedQID]
	if !ok {
		return
	}
	if e.hasFirst && e.firstGroup == groupID {
		if len(e.overflow) > 0 {
			var prom [16]byte
			for gid := range e.overflow {
				prom = gid
				break
			}
			delete(e.overflow, prom)
			if len(e.overflow) == 0 {
				e.overflow = nil
			}
			e.firstGroup = prom
			t.ptrGroups[packedQID] = e
			return
		}
		delete(t.ptrGroups, packedQID)
		return
	}
	if e.overflow != nil {
		delete(e.overflow, groupID)
		if len(e.overflow) == 0 {
			e.overflow = nil
			t.ptrGroups[packedQID] = e
		}
	}
}

func (t *trackerStore) deleteGroupQIDLocked(groupID [16]byte, packedQID uint64) {
	e, ok := t.groupPtrs[groupID]
	if !ok {
		return
	}
	if e.firstQID == packedQID {
		if len(e.overflow) > 0 {
			var promQID uint64
			var promCnt uint32
			for q, c := range e.overflow {
				promQID, promCnt = q, c
				break
			}
			delete(e.overflow, promQID)
			if len(e.overflow) == 0 {
				e.overflow = nil
			}
			e.firstQID = promQID
			e.firstCount = promCnt
			t.groupPtrs[groupID] = e
			return
		}
		delete(t.groupPtrs, groupID)
		return
	}
	if e.overflow != nil {
		delete(e.overflow, packedQID)
		if len(e.overflow) == 0 {
			e.overflow = nil
			t.groupPtrs[groupID] = e
		}
	}
}

func (t *trackerStore) addScopePtrLocked(scopeL4 [16]byte, packedQID uint64) (addedNew bool) {
	e, ok := t.scopePtrs[scopeL4]
	if !ok || !e.hasFirst {
		t.scopePtrs[scopeL4] = scopePtrEntry{firstQID: packedQID, hasFirst: true}
		return true
	}
	if e.firstQID == packedQID {
		return false
	}
	if e.overflow == nil {
		e.overflow = make(map[uint64]struct{})
	}
	if _, exists := e.overflow[packedQID]; exists {
		return false
	}
	e.overflow[packedQID] = struct{}{}
	t.scopePtrs[scopeL4] = e
	return true
}

func (t *trackerStore) removeScopePtrLocked(scopeL4 [16]byte, packedQID uint64) {
	e, ok := t.scopePtrs[scopeL4]
	if !ok {
		return
	}
	if e.hasFirst && e.firstQID == packedQID {
		if len(e.overflow) > 0 {
			var prom uint64
			for q := range e.overflow {
				prom = q
				break
			}
			delete(e.overflow, prom)
			if len(e.overflow) == 0 {
				e.overflow = nil
			}
			e.firstQID = prom
			t.scopePtrs[scopeL4] = e
			return
		}
		delete(t.scopePtrs, scopeL4)
		return
	}
	if e.overflow != nil {
		delete(e.overflow, packedQID)
		if len(e.overflow) == 0 {
			e.overflow = nil
			t.scopePtrs[scopeL4] = e
		}
	}
}

func (t *trackerStore) setGroupPtrCountLocked(groupID [16]byte, packedQID uint64, count uint32) {
	if groupID == ([16]byte{}) || packedQID == 0 || count == 0 {
		return
	}
	e, ok := t.groupPtrs[groupID]
	if !ok || e.firstCount == 0 {
		t.groupPtrs[groupID] = groupPtrEntry{firstQID: packedQID, firstCount: count}
		t.addPtrGroupLocked(packedQID, groupID)
		return
	}
	if e.firstQID == packedQID {
		e.firstCount = count
		t.groupPtrs[groupID] = e
		return
	}
	if e.overflow == nil {
		e.overflow = make(map[uint64]uint32)
	}
	if _, exists := e.overflow[packedQID]; !exists {
		t.addPtrGroupLocked(packedQID, groupID)
	}
	e.overflow[packedQID] = count
	t.groupPtrs[groupID] = e
}

func (t *trackerStore) noteScopePointer(packedQID uint64, scopeL4 [16]byte) (addedNew bool) {
	if packedQID == 0 {
		return false
	}
	t.mu.Lock()
	addedNew = t.addScopePtrLocked(scopeL4, packedQID)
	t.mu.Unlock()
	return addedNew
}

func (t *trackerStore) addGroupItem(packedQID uint64, scopeL4 [16]byte, groupID [16]byte) (addedNew bool) {
	if packedQID == 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if groupID != ([16]byte{}) {
		e, ok := t.groupPtrs[groupID]
		if !ok || e.firstCount == 0 {
			t.groupPtrs[groupID] = groupPtrEntry{firstQID: packedQID, firstCount: 1}
			addedNew = true
			t.addPtrGroupLocked(packedQID, groupID)
		} else if e.firstQID == packedQID {
			if e.firstCount < math.MaxUint32 {
				e.firstCount++
				t.groupPtrs[groupID] = e
			}
		} else {
			if e.overflow == nil {
				e.overflow = make(map[uint64]uint32)
			}
			prev := e.overflow[packedQID]
			if prev == 0 {
				addedNew = true
				t.addPtrGroupLocked(packedQID, groupID)
			}
			if prev < math.MaxUint32 {
				e.overflow[packedQID] = prev + 1
			}
			t.groupPtrs[groupID] = e
		}
	}
	if t.addScopePtrLocked(scopeL4, packedQID) {
		addedNew = true
	}
	return addedNew
}

func (t *trackerStore) removeGroupItem(packedQID uint64, groupID [16]byte) {
	if groupID == ([16]byte{}) || packedQID == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	e, ok := t.groupPtrs[groupID]
	if !ok {
		return
	}
	if e.firstQID == packedQID {
		if e.firstCount > 1 {
			e.firstCount--
			t.groupPtrs[groupID] = e
			return
		}
		if len(e.overflow) > 0 {
			var promQID uint64
			var promCnt uint32
			for q, c := range e.overflow {
				promQID, promCnt = q, c
				break
			}
			delete(e.overflow, promQID)
			if len(e.overflow) == 0 {
				e.overflow = nil
			}
			e.firstQID = promQID
			e.firstCount = promCnt
			t.groupPtrs[groupID] = e
		} else {
			delete(t.groupPtrs, groupID)
		}
		t.removePtrGroupLocked(packedQID, groupID)
		return
	}
	if e.overflow == nil {
		return
	}
	cnt, exists := e.overflow[packedQID]
	if !exists {
		return
	}
	if cnt <= 1 {
		delete(e.overflow, packedQID)
		if len(e.overflow) == 0 {
			e.overflow = nil
			t.groupPtrs[groupID] = e
		}
		t.removePtrGroupLocked(packedQID, groupID)
		return
	}
	e.overflow[packedQID] = cnt - 1
}

func (t *trackerStore) removeGroupQIDs(groupID [16]byte, packedQIDs []uint64) {
	if groupID == ([16]byte{}) || len(packedQIDs) == 0 {
		return
	}
	t.mu.Lock()
	for _, qid := range packedQIDs {
		if qid == 0 {
			continue
		}
		t.deleteGroupQIDLocked(groupID, qid)
		t.removePtrGroupLocked(qid, groupID)
	}
	t.mu.Unlock()
}

func (t *trackerStore) removeGroupsMatchingBulkCancel(packedQID uint64, startMS, endMS int64) {
	if packedQID == 0 {
		return
	}
	fullRange := startMS <= 0 && endMS == math.MaxInt64
	t.mu.Lock()
	defer t.mu.Unlock()

	e, ok := t.ptrGroups[packedQID]
	if !ok || !e.hasFirst {
		return
	}
	matches := func(gid [16]byte) bool {
		if fullRange {
			return true
		}
		ts := groupTimestampMS(gid)
		return ts >= startMS && ts <= endMS
	}
	if e.overflow != nil {
		for gid := range e.overflow {
			if matches(gid) {
				delete(e.overflow, gid)
				t.deleteGroupQIDLocked(gid, packedQID)
			}
		}
		if len(e.overflow) == 0 {
			e.overflow = nil
		}
	}
	if matches(e.firstGroup) {
		t.deleteGroupQIDLocked(e.firstGroup, packedQID)
		if len(e.overflow) > 0 {
			var prom [16]byte
			for gid := range e.overflow {
				prom = gid
				break
			}
			delete(e.overflow, prom)
			if len(e.overflow) == 0 {
				e.overflow = nil
			}
			e.firstGroup = prom
			t.ptrGroups[packedQID] = e
		} else {
			delete(t.ptrGroups, packedQID)
		}
	} else {
		t.ptrGroups[packedQID] = e
	}
}

func (t *trackerStore) releasePointer(packedQID uint64, scopeL4 [16]byte) {
	if packedQID == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	delete(t.dirtyColdCancelQIDs, packedQID)
	t.removeScopePtrLocked(scopeL4, packedQID)
	if e, ok := t.ptrGroups[packedQID]; ok {
		if e.hasFirst {
			t.deleteGroupQIDLocked(e.firstGroup, packedQID)
		}
		for gid := range e.overflow {
			t.deleteGroupQIDLocked(gid, packedQID)
		}
		delete(t.ptrGroups, packedQID)
	}
}

func (t *trackerStore) markDirtyColdCancelQID(packedQID uint64) {
	if packedQID == 0 {
		return
	}
	t.mu.Lock()
	t.dirtyColdCancelQIDs[packedQID] = struct{}{}
	t.mu.Unlock()
}

func (t *trackerStore) markDirtyColdCancelQIDs(packedQIDs []uint64) {
	if len(packedQIDs) == 0 {
		return
	}
	t.mu.Lock()
	for _, qid := range packedQIDs {
		if qid != 0 {
			t.dirtyColdCancelQIDs[qid] = struct{}{}
		}
	}
	t.mu.Unlock()
}

func (t *trackerStore) clearDirtyColdCancelQID(packedQID uint64) {
	if packedQID == 0 {
		return
	}
	t.mu.Lock()
	delete(t.dirtyColdCancelQIDs, packedQID)
	t.mu.Unlock()
}

func (t *trackerStore) hasDirtyColdCancelQIDs() bool {
	t.mu.Lock()
	n := len(t.dirtyColdCancelQIDs)
	t.mu.Unlock()
	return n > 0
}

func (t *trackerStore) peekDirtyColdCancelBatch(limit int) []uint64 {
	if limit <= 0 {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.dirtyColdCancelQIDs) == 0 {
		return nil
	}
	n := min(limit, len(t.dirtyColdCancelQIDs))
	out := make([]uint64, 0, n)
	for qid := range t.dirtyColdCancelQIDs {
		out = append(out, qid)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func (t *trackerStore) groupPtrCountFor(groupID [16]byte, packedQID uint64) uint32 {
	if groupID == ([16]byte{}) || packedQID == 0 {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.groupPtrs[groupID]
	if !ok {
		return 0
	}
	if e.firstQID == packedQID {
		return e.firstCount
	}
	if e.overflow != nil {
		return e.overflow[packedQID]
	}
	return 0
}

func (t *trackerStore) qidsAndCountsForGroup(groupID [16]byte) []groupQIDCount {
	if groupID == ([16]byte{}) {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.groupPtrs[groupID]
	if !ok || e.firstCount == 0 {
		return nil
	}
	out := make([]groupQIDCount, 0, 1+len(e.overflow))
	out = append(out, groupQIDCount{qid: e.firstQID, count: e.firstCount})
	for qid, cnt := range e.overflow {
		out = append(out, groupQIDCount{qid: qid, count: cnt})
	}
	return out
}

func (t *trackerStore) appendQIDsForGroup(dst []uint64, groupID [16]byte) []uint64 {
	if groupID == ([16]byte{}) {
		return dst
	}
	t.mu.Lock()
	if e, ok := t.groupPtrs[groupID]; ok && e.firstCount > 0 {
		dst = append(dst, e.firstQID)
		for qid := range e.overflow {
			dst = append(dst, qid)
		}
	}
	t.mu.Unlock()
	return dst
}

func (t *trackerStore) qidsForGroup(groupID [16]byte) []uint64 {
	return t.appendQIDsForGroup(nil, groupID)
}

func (t *trackerStore) appendQIDsForScope(dst []uint64, scopeL4 [16]byte) []uint64 {
	t.mu.Lock()
	if e, ok := t.scopePtrs[scopeL4]; ok && e.hasFirst {
		dst = append(dst, e.firstQID)
		for qid := range e.overflow {
			dst = append(dst, qid)
		}
	}
	t.mu.Unlock()
	return dst
}

func (t *trackerStore) qidsForScope(scopeL4 [16]byte) []uint64 {
	return t.appendQIDsForScope(nil, scopeL4)
}

func (t *trackerStore) addItemCancel(key queue.ItemKey, seq uint64) {
	t.addItemCancelWithShadow(key, seq, false)
}

func (t *trackerStore) addRemovedItem(key queue.ItemKey, enqSeq, removeSeq uint64, nowSec uint32) {
	if enqSeq == 0 {
		return
	}
	t.mu.Lock()
	if enqSeq <= t.removedFloorSeq {
		t.mu.Unlock()
		return
	}
	cur, ok := t.removedItems[key]
	if !ok || enqSeq > cur.enqSeq || removeSeq > cur.removeSeq || nowSec > cur.removeAtSec {
		nextEnq := max(cur.enqSeq, enqSeq)
		nextRem := max(cur.removeSeq, removeSeq)
		nextSec := max(cur.removeAtSec, nowSec)
		t.removedItems[key] = removedItemEntry{enqSeq: nextEnq, removeSeq: nextRem, removeAtSec: nextSec}
		t.removedQueue = append(t.removedQueue, removedQueueEntry{key: key, removeSeq: nextRem, removeAtSec: nextSec})
	}
	t.pruneRemovedQueueLocked(removeSeq, nowSec, true)
	t.mu.Unlock()
}

func (t *trackerStore) pruneRemovedQueueLocked(currentOpSeq uint64, nowSec uint32, enforceCap bool) bool {
	pruned := false
	for t.removedQueueHead < len(t.removedQueue) {
		head := t.removedQueue[t.removedQueueHead]
		ent, exists := t.removedItems[head.key]
		if !exists || ent.removeSeq != head.removeSeq || ent.removeAtSec != head.removeAtSec {
			t.removedQueueHead++
			continue
		}
		overCap := enforceCap && len(t.removedItems) > maxRemovedItemsEntries
		overWindow := currentOpSeq > head.removeSeq && currentOpSeq-head.removeSeq > removedItemsRetainSeqWindow
		overTTL := head.removeAtSec > 0 && nowSec > head.removeAtSec && nowSec-head.removeAtSec >= removedItemsRetainTTLSec
		if !overCap && !overWindow && !overTTL {
			break
		}
		delete(t.removedItems, head.key)
		t.removedQueueHead++
		pruned = true
	}
	if t.removedQueueHead >= 1024 && t.removedQueueHead*2 >= len(t.removedQueue) {
		rem := len(t.removedQueue) - t.removedQueueHead
		copy(t.removedQueue[:rem], t.removedQueue[t.removedQueueHead:])
		clear(t.removedQueue[rem:])
		t.removedQueue = t.removedQueue[:rem]
		t.removedQueueHead = 0
	}
	if len(t.removedItems) == 0 {
		t.removedItems = make(map[queue.ItemKey]removedItemEntry)
		t.removedQueue = nil
		t.removedQueueHead = 0
	}
	t.hasAnyRemovedItemAtomic.Store(len(t.removedItems) > 0)
	return pruned
}

// pruneRemovedItems deterministically drops removedItems entries that have
// already expired under the replicated seq window or replicated idle TTL,
// reallocating the map to zero buckets when empty. Because isItemRemovedAt
// enforces the exact same seq-window and TTL bounds, running pruneRemovedItems
// at any Checkpoint or ApplyEnvelope boundary preserves 100% Primary, Follower,
// and Crash-Replay parity and never wipes post-capture entries.
func (t *trackerStore) pruneRemovedItems(currentOpSeq uint64, nowSec uint32) bool {
	if !t.hasAnyRemovedItemAtomic.Load() {
		return false
	}
	t.mu.Lock()
	pruned := t.pruneRemovedQueueLocked(currentOpSeq, nowSec, false)
	t.mu.Unlock()
	return pruned
}

func (t *trackerStore) isItemRemovedAt(key queue.ItemKey, enqSeq, opSeq uint64, nowSec uint32) bool {
	if enqSeq == 0 {
		return false
	}
	if floor := t.removedFloorSeqAtomic.Load(); floor > 0 && enqSeq <= floor {
		return true
	}
	if !t.hasAnyRemovedItemAtomic.Load() {
		return false
	}
	t.mu.Lock()
	ent, ok := t.removedItems[key]
	t.mu.Unlock()
	if !ok || enqSeq > ent.enqSeq {
		return false
	}
	if opSeq > ent.removeSeq && opSeq-ent.removeSeq > removedItemsRetainSeqWindow {
		return false
	}
	if ent.removeAtSec > 0 && nowSec > ent.removeAtSec && nowSec-ent.removeAtSec >= removedItemsRetainTTLSec {
		return false
	}
	return true
}

func (t *trackerStore) rebuildRemovedQueueLocked() {
	if len(t.removedItems) == 0 {
		t.removedQueue = nil
		t.removedQueueHead = 0
		return
	}
	q := make([]removedQueueEntry, 0, len(t.removedItems))
	for k, ent := range t.removedItems {
		q = append(q, removedQueueEntry{key: k, removeSeq: ent.removeSeq, removeAtSec: ent.removeAtSec})
	}
	slices.SortFunc(q, func(a, b removedQueueEntry) int {
		if a.removeSeq != b.removeSeq {
			return cmp.Compare(a.removeSeq, b.removeSeq)
		}
		if a.removeAtSec != b.removeAtSec {
			return cmp.Compare(a.removeAtSec, b.removeAtSec)
		}
		return bytes.Compare(a.key[:], b.key[:])
	})
	t.removedQueue = q
	t.removedQueueHead = 0
}

func (t *trackerStore) addItemCancelWithShadow(key queue.ItemKey, seq uint64, shadowOnly bool) {
	t.mu.Lock()
	cur, ok := t.itemCancels[key]
	if !ok || seq > cur.seq {
		// a shadow cancel leaves its cold row in the index.  a later cancel of the
		// same ID must keep the mark, or a checkpoint prunes the record and the
		// first job runs.
		t.itemCancels[key] = itemCancelEntry{
			seq:        seq,
			shadowOnly: shadowOnly || cur.shadowOnly,
		}
	} else if seq == cur.seq && shadowOnly {
		cur.shadowOnly = true
		t.itemCancels[key] = cur
	}
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) markItemCancelShadowOnly(key queue.ItemKey, seq uint64) {
	t.mu.Lock()
	if cur, ok := t.itemCancels[key]; ok && cur.seq == seq {
		cur.shadowOnly = true
		t.itemCancels[key] = cur
	}
	t.mu.Unlock()
}

func (t *trackerStore) addGroupCancel(groupID [16]byte, seq, walSeq uint64) {
	if groupID == ([16]byte{}) {
		return
	}
	t.mu.Lock()
	cur := t.groupCancels[groupID]
	if seq > cur.seq {
		cur.seq = seq
	}
	if walSeq > cur.walSeq {
		cur.walSeq = walSeq
	}
	t.groupCancels[groupID] = cur
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) addBulkCancel(rule bulkCancelRule) {
	t.mu.Lock()
	t.bulkCancels = append(t.bulkCancels, rule)
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) addPointerCancel(ptr queue.PointerKey, seq, walSeq uint64) {
	if queue.IsFinalizePointer(ptr) {
		return
	}
	t.mu.Lock()
	cur := t.pointerCancels[ptr]
	if seq > cur.seq {
		cur.seq = seq
	}
	if walSeq > cur.walSeq {
		cur.walSeq = walSeq
	}
	t.pointerCancels[ptr] = cur
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) isPointerCanceledAt(ptr queue.PointerKey, enqueueSeq uint64) bool {
	if queue.IsFinalizePointer(ptr) || !t.hasAnyPointerCancelAtomic.Load() {
		return false
	}
	t.mu.Lock()
	ent, ok := t.pointerCancels[ptr]
	t.mu.Unlock()
	return ok && enqueueSeq <= ent.seq
}

func (t *trackerStore) isPointerCanceledAtOp(ptr queue.PointerKey, enqueueSeq, opSeq uint64) bool {
	if queue.IsFinalizePointer(ptr) || !t.hasAnyPointerCancelAtomic.Load() {
		return false
	}
	t.mu.Lock()
	ent, ok := t.pointerCancels[ptr]
	t.mu.Unlock()
	return ok && enqueueSeq <= ent.seq && ent.seq <= opSeq
}

// filterColdCandidatesMeta filters coldItems in a single tracker.mu hold using
// exact 16-byte GroupID matching for both groupCancels and time-windowed
// BulkCancel rules (zero coldlog payload reads required).
func (t *trackerStore) filterColdCandidatesMeta(
	ptr queue.PointerKey,
	coldItems []coldstore.ColdItem,
	dst []coldstore.ColdItem,
) (kept []coldstore.ColdItem, needPayloadCancelCheck bool) {
	if len(coldItems) == 0 {
		return dst, false
	}
	if !t.hasAnyCancelsAtomic.Load() {
		return append(dst, coldItems...), false
	}
	isFinPtr := queue.IsFinalizePointer(ptr)

	t.mu.Lock()
	defer t.mu.Unlock()

	var ptrCancelSeq uint64
	if !isFinPtr {
		if ent, ok := t.pointerCancels[ptr]; ok {
			ptrCancelSeq = ent.seq
		}
	}

	var fullRangeBulkSeq uint64
	var windowedBulkBuf [4]bulkCancelRule
	windowedBulk := windowedBulkBuf[:0]
	if !isFinPtr && len(t.bulkCancels) > 0 {
		for _, r := range t.bulkCancels {
			if r.ScopeL4 != ptr.Scope.L4 {
				continue
			}
			if r.StartMS <= 0 && r.EndMS == math.MaxInt64 {
				if r.MaxSeq > fullRangeBulkSeq {
					fullRangeBulkSeq = r.MaxSeq
				}
			} else {
				windowedBulk = append(windowedBulk, r)
			}
		}
	}
	hasGroupCancels := !isFinPtr && len(t.groupCancels) > 0

	for _, ci := range coldItems {
		isFinItem := isFinPtr || ci.Flags&queue.ItemFlagFinalize != 0
		if !isFinItem {
			if cEnt, cOK := t.itemCancels[ci.ItemKey]; cOK && ci.EnqueueSeq <= cEnt.seq {
				continue
			}
			if ptrCancelSeq > 0 && ci.EnqueueSeq <= ptrCancelSeq {
				continue
			}
			if fullRangeBulkSeq > 0 && ci.EnqueueSeq <= fullRangeBulkSeq {
				continue
			}
			if hasGroupCancels && ci.GroupID != ([16]byte{}) {
				if ent, ok := t.groupCancels[ci.GroupID]; ok && ci.EnqueueSeq <= ent.seq {
					continue
				}
			}
			if len(windowedBulk) > 0 && ci.GroupID != ([16]byte{}) {
				ts := groupTimestampMS(ci.GroupID)
				winCanceled := false
				for _, r := range windowedBulk {
					if ci.EnqueueSeq <= r.MaxSeq && ts >= r.StartMS && ts <= r.EndMS {
						winCanceled = true
						break
					}
				}
				if winCanceled {
					continue
				}
			}
		}
		dst = append(dst, ci)
	}
	return dst, false
}

func (t *trackerStore) isFullRangeBulkCanceled(scopeL4 [16]byte, enqueueSeq uint64) bool {
	if !t.hasAnyGroupOrBulkAtomic.Load() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, r := range t.bulkCancels {
		if r.ScopeL4 == scopeL4 && r.StartMS <= 0 && r.EndMS == math.MaxInt64 && enqueueSeq <= r.MaxSeq {
			return true
		}
	}
	return false
}

func (t *trackerStore) hasWindowedBulkCancelForScopeAt(scopeL4 [16]byte, enqueueSeq uint64) bool {
	if !t.hasAnyGroupOrBulkAtomic.Load() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, r := range t.bulkCancels {
		if r.ScopeL4 == scopeL4 && enqueueSeq <= r.MaxSeq && !(r.StartMS <= 0 && r.EndMS == math.MaxInt64) {
			return true
		}
	}
	return false
}

func (t *trackerStore) counts() (canceledGroups, canceledItems, canceledPointers, bulkCancelRules int64) {
	t.mu.Lock()
	canceledGroups = int64(len(t.groupCancels))
	canceledItems = int64(len(t.itemCancels))
	canceledPointers = int64(len(t.pointerCancels))
	bulkCancelRules = int64(len(t.bulkCancels))
	t.mu.Unlock()
	return
}

func (t *trackerStore) isCanceled(itemKey queue.ItemKey, groupID [16]byte, scopeL4 [16]byte, enqueueSeq uint64) bool {
	if !t.hasAnyCancelsAtomic.Load() {
		return false
	}
	if groupID != ([16]byte{}) && queue.IsFinalizeItemKey(groupID, itemKey) {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if ent, ok := t.itemCancels[itemKey]; ok && enqueueSeq <= ent.seq {
		return true
	}
	if groupID != ([16]byte{}) {
		if ent, ok := t.groupCancels[groupID]; ok && enqueueSeq <= ent.seq {
			return true
		}
	}
	if len(t.bulkCancels) > 0 {
		ts := groupTimestampMS(groupID)
		for _, r := range t.bulkCancels {
			if r.ScopeL4 != scopeL4 || enqueueSeq > r.MaxSeq {
				continue
			}
			fullRange := r.StartMS <= 0 && r.EndMS == math.MaxInt64
			if !fullRange && groupID == ([16]byte{}) {
				continue
			}
			if ts >= r.StartMS && ts <= r.EndMS {
				return true
			}
		}
	}
	return false
}

func (t *trackerStore) isCanceledAtOp(itemKey queue.ItemKey, groupID [16]byte, scopeL4 [16]byte, enqueueSeq, opSeq uint64) bool {
	if !t.hasAnyCancelsAtomic.Load() {
		return false
	}
	if groupID != ([16]byte{}) && queue.IsFinalizeItemKey(groupID, itemKey) {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if ent, ok := t.itemCancels[itemKey]; ok && enqueueSeq <= ent.seq && ent.seq <= opSeq {
		return true
	}
	if groupID != ([16]byte{}) {
		if ent, ok := t.groupCancels[groupID]; ok && enqueueSeq <= ent.seq && ent.seq <= opSeq {
			return true
		}
	}
	if len(t.bulkCancels) > 0 {
		ts := groupTimestampMS(groupID)
		for _, r := range t.bulkCancels {
			if r.ScopeL4 != scopeL4 || enqueueSeq > r.MaxSeq || r.MaxSeq > opSeq {
				continue
			}
			fullRange := r.StartMS <= 0 && r.EndMS == math.MaxInt64
			if !fullRange && groupID == ([16]byte{}) {
				continue
			}
			if ts >= r.StartMS && ts <= r.EndMS {
				return true
			}
		}
	}
	return false
}

func (t *trackerStore) hasBulkCancelForScopeAt(scopeL4 [16]byte, enqueueSeq uint64) bool {
	if !t.hasAnyGroupOrBulkAtomic.Load() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, r := range t.bulkCancels {
		if r.ScopeL4 == scopeL4 && enqueueSeq <= r.MaxSeq {
			return true
		}
	}
	return false
}

func (t *trackerStore) isBulkCanceled(scopeL4 [16]byte, groupID [16]byte, enqueueSeq uint64) bool {
	if !t.hasAnyGroupOrBulkAtomic.Load() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.bulkCancels) == 0 {
		return false
	}
	ts := groupTimestampMS(groupID)
	for _, r := range t.bulkCancels {
		if r.ScopeL4 != scopeL4 || enqueueSeq > r.MaxSeq {
			continue
		}
		fullRange := r.StartMS <= 0 && r.EndMS == math.MaxInt64
		if !fullRange && groupID == ([16]byte{}) {
			continue
		}
		if ts >= r.StartMS && ts <= r.EndMS {
			return true
		}
	}
	return false
}

func (t *trackerStore) hasGroupOrBulkCancelsForScope(scopeL4 [16]byte) bool {
	if !t.hasAnyGroupOrBulkAtomic.Load() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.groupCancels) > 0 {
		return true
	}
	for _, r := range t.bulkCancels {
		if r.ScopeL4 == scopeL4 {
			return true
		}
	}
	return false
}

func (t *trackerStore) collectPrunableItemCancelsUpTo(maxSeq uint64, noLiveCold bool) ([]queue.ItemKey, bool) {
	if maxSeq == 0 || !t.hasAnyItemCancelAtomic.Load() {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var pruned []queue.ItemKey
	anyShadow := false
	for k, ent := range t.itemCancels {
		if ent.seq <= maxSeq && (!ent.shadowOnly || noLiveCold) {
			pruned = append(pruned, k)
			if ent.shadowOnly {
				anyShadow = true
			}
		}
	}
	return pruned, anyShadow
}

func (t *trackerStore) deletePrunedItemCancels(keys []queue.ItemKey, maxSeq uint64, noLiveCold bool) {
	if len(keys) == 0 {
		return
	}
	t.mu.Lock()
	for _, k := range keys {
		if ent, ok := t.itemCancels[k]; ok && ent.seq <= maxSeq && (!ent.shadowOnly || noLiveCold) {
			delete(t.itemCancels, k)
		}
	}
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) pruneItemCancelsUpTo(maxSeq uint64, noLiveCold bool) []queue.ItemKey {
	if maxSeq == 0 || !t.hasAnyItemCancelAtomic.Load() {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var pruned []queue.ItemKey
	for k, ent := range t.itemCancels {
		if ent.seq <= maxSeq && (!ent.shadowOnly || noLiveCold) {
			delete(t.itemCancels, k)
			pruned = append(pruned, k)
		}
	}
	if len(pruned) > 0 {
		t.refreshAtomicFlagsLocked()
	}
	return pruned
}

func (t *trackerStore) pruneScopeCancelsUpTo(maxSeq, minInProgEnqSeq uint64, noLiveCold bool, inProgGroupMinSeq map[[16]byte]uint64) bool {
	if maxSeq == 0 {
		return false
	}
	if !t.hasAnyGroupOrBulkAtomic.Load() && !t.hasAnyPointerCancelAtomic.Load() {
		return false
	}
	canPrune := func(cancelSeq uint64) bool {
		if cancelSeq > maxSeq {
			return false
		}
		return minInProgEnqSeq == 0 || cancelSeq < minInProgEnqSeq
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	prunedAny := false
	// Under Single-Cut + 0x78 exact group index, CommitCheckpointCut eagerly
	// sweeps every pre-cut [0x78|GroupID] row and Apply(CancelGroup) already
	// removed matching hot/inProg items, so groupCancels <= maxSeq can be
	// pruned unconditionally even while unrelated cold or leased jobs remain
	// (only pinned if an active inProg lease for the SAME group has seq <= ent.seq).
	for gid, ent := range t.groupCancels {
		if ent.seq > maxSeq {
			continue
		}
		if minSeq, hasIP := inProgGroupMinSeq[gid]; hasIP && minSeq <= ent.seq {
			continue
		}
		delete(t.groupCancels, gid)
		prunedAny = true
	}
	if len(t.groupCancels) == 0 && prunedAny {
		t.groupCancels = make(map[[16]byte]scopeCancelEntry)
	}
	if noLiveCold {
		for ptr, ent := range t.pointerCancels {
			if canPrune(ent.seq) {
				delete(t.pointerCancels, ptr)
				prunedAny = true
			}
		}
		if len(t.bulkCancels) > 0 {
			keep := t.bulkCancels[:0]
			for _, r := range t.bulkCancels {
				if canPrune(r.MaxSeq) {
					prunedAny = true
					continue
				}
				keep = append(keep, r)
			}
			if len(keep) == 0 {
				t.bulkCancels = nil
			} else {
				t.bulkCancels = keep
			}
		}
	}
	if prunedAny {
		t.refreshAtomicFlagsLocked()
	}
	return prunedAny
}

func (t *trackerStore) itemCancelSeq(itemKey queue.ItemKey) (uint64, bool) {
	if !t.hasAnyItemCancelAtomic.Load() {
		return 0, false
	}
	t.mu.Lock()
	ent, ok := t.itemCancels[itemKey]
	t.mu.Unlock()
	return ent.seq, ok
}

func (t *trackerStore) isGroupCanceledAt(groupID [16]byte, enqueueSeq uint64) bool {
	if groupID == ([16]byte{}) || !t.hasAnyGroupOrBulkAtomic.Load() {
		return false
	}
	t.mu.Lock()
	ent, ok := t.groupCancels[groupID]
	t.mu.Unlock()
	return ok && enqueueSeq <= ent.seq
}

func (t *trackerStore) hasItemCancel(itemKey queue.ItemKey) bool {
	if !t.hasAnyItemCancelAtomic.Load() {
		return false
	}
	t.mu.Lock()
	_, ok := t.itemCancels[itemKey]
	t.mu.Unlock()
	return ok
}

func (t *trackerStore) isItemCanceledAt(itemKey queue.ItemKey, enqueueSeq uint64) bool {
	if !t.hasAnyItemCancelAtomic.Load() {
		return false
	}
	t.mu.Lock()
	ent, ok := t.itemCancels[itemKey]
	t.mu.Unlock()
	return ok && enqueueSeq <= ent.seq
}

func (t *trackerStore) isItemTombstonedForPointer(ptr queue.PointerKey, itemKey queue.ItemKey, enqueueSeq uint64) bool {
	if queue.IsFinalizePointer(ptr) {
		return false
	}
	return t.isItemCanceledAt(itemKey, enqueueSeq)
}

func (t *trackerStore) setScopePriority(level uint8, scopeID [16]byte, ptr queue.PointerKey, priority uint16, version uint64, explicit bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	if level == queue.ScopeLevelPointer {
		cur, exists := t.pointerPriorities[ptr]
		if exists && version > 0 && version < cur.version {
			return false
		}
		if exists && cur.explicit && !explicit && version <= cur.version {
			return false
		}
		prevPrio := uint16(0)
		if exists {
			prevPrio = cur.priority
			ptrHash := ptr.PointerHash()
			t.metaDigest.sub(pointerPriorityDigest(ptrHash, cur))
		}
		if priority == 0 {
			delete(t.pointerPriorities, ptr)
			t.publishPrioritySnapshotLocked()
			return prevPrio != 0
		}
		ptrHash := ptr.PointerHash()
		next := scopePriorityEntry{priority: priority, version: version, explicit: explicit}
		t.pointerPriorities[ptr] = next
		t.metaDigest.add(pointerPriorityDigest(ptrHash, next))
		t.publishPrioritySnapshotLocked()
		return prevPrio != priority
	}

	k := scopeKey{level: level, scopeID: scopeID}
	cur, exists := t.scopePriorities[k]
	if exists && version > 0 && version < cur.version {
		return false
	}
	if exists && cur.explicit && !explicit && version <= cur.version {
		return false
	}
	prevPrio := uint16(0)
	if exists {
		prevPrio = cur.priority
		t.metaDigest.sub(scopePriorityDigest(k, cur))
	}
	if priority == 0 {
		delete(t.scopePriorities, k)
		t.publishPrioritySnapshotLocked()
		return prevPrio != 0
	}
	next := scopePriorityEntry{priority: priority, version: version, explicit: explicit}
	t.scopePriorities[k] = next
	t.metaDigest.add(scopePriorityDigest(k, next))
	t.publishPrioritySnapshotLocked()
	return prevPrio != priority
}

func (t *trackerStore) publishPrioritySnapshotLocked() {
	if len(t.scopePriorities) == 0 && len(t.pointerPriorities) == 0 {
		t.prioSnap.Store(nil)
		return
	}
	snap := &prioritySnapshot{}
	if len(t.scopePriorities) > 0 {
		snap.scopePriorities = make(map[scopeKey]uint16, len(t.scopePriorities))
		for k, e := range t.scopePriorities {
			if e.priority > 0 {
				snap.scopePriorities[k] = e.priority
			}
		}
	}
	if len(t.pointerPriorities) > 0 {
		snap.pointerPriorities = make(map[queue.PointerKey]uint16, len(t.pointerPriorities))
		for ptr, e := range t.pointerPriorities {
			if e.priority > 0 {
				snap.pointerPriorities[ptr] = e.priority
			}
		}
	}
	t.prioSnap.Store(snap)
}

func (t *trackerStore) resolveExplicitPriority(ptr queue.PointerKey) (uint16, bool) {
	snap := t.prioSnap.Load()
	if snap == nil {
		return 0, false
	}
	if p, ok := snap.pointerPriorities[ptr]; ok && p > 0 {
		return p, true
	}
	levels := [4]scopeKey{
		{level: queue.ScopeLevelL4, scopeID: ptr.Scope.L4},
		{level: queue.ScopeLevelL3, scopeID: ptr.Scope.L3},
		{level: queue.ScopeLevelL2, scopeID: ptr.Scope.L2},
		{level: queue.ScopeLevelL1, scopeID: ptr.Scope.L1},
	}
	for _, k := range levels {
		if k.scopeID == ([16]byte{}) && k.level != queue.ScopeLevelL4 {
			continue
		}
		if p, ok := snap.scopePriorities[k]; ok && p > 0 {
			return p, true
		}
	}
	return 0, false
}

func (t *trackerStore) resolvePriority(ptr queue.PointerKey) uint16 {
	if p, ok := t.resolveExplicitPriority(ptr); ok {
		return p
	}
	return queue.DefaultScopePriority
}

func (t *trackerStore) resolveExplicitScopePriority(level uint8, scope queue.ScopePath) (uint16, bool) {
	var zeroScope [16]byte
	id := scopeIDAtLevel(scope, level)
	if id == zeroScope {
		return 0, false
	}
	snap := t.prioSnap.Load()
	if snap == nil {
		return 0, false
	}
	if p, ok := snap.scopePriorities[scopeKey{level: level, scopeID: id}]; ok && p > 0 {
		return p, true
	}
	return 0, false
}

func (t *trackerStore) resolveScopePriority(level uint8, scope queue.ScopePath) uint16 {
	var zeroScope [16]byte
	defaultPrio := queue.DefaultScopePriority
	id := scopeIDAtLevel(scope, level)
	if level == queue.ScopeLevelL1 && id != zeroScope {
		defaultPrio = queue.PriorityAccountFree
	}
	if p, ok := t.resolveExplicitScopePriority(level, scope); ok {
		return p
	}
	return defaultPrio
}

func (t *trackerStore) setScopePaused(level uint8, scopeID [16]byte, paused bool, version uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	k := scopeKey{level: level, scopeID: scopeID}
	cur, exists := t.scopePauses[k]
	if exists && version > 0 && version < cur.version {
		return false
	}
	prevPaused := exists && cur.paused
	if exists {
		t.metaDigest.sub(scopePauseDigest(k, cur))
	}
	if !paused && version == 0 {
		delete(t.scopePauses, k)
		t.refreshAtomicFlagsLocked()
		return prevPaused != paused
	}
	next := scopePauseEntry{paused: paused, version: version}
	t.scopePauses[k] = next
	t.metaDigest.add(scopePauseDigest(k, next))
	t.refreshAtomicFlagsLocked()
	return prevPaused != paused
}

func (t *trackerStore) isScopePaused(level uint8, scopeID [16]byte) bool {
	if !t.hasAnyPauseAtomic.Load() {
		return false
	}
	t.mu.Lock()
	e, ok := t.scopePauses[scopeKey{level: level, scopeID: scopeID}]
	t.mu.Unlock()
	return ok && e.paused
}

func (t *trackerStore) isPointerPaused(ptr queue.PointerKey) bool {
	if queue.IsFinalizePointer(ptr) || !t.hasAnyPauseAtomic.Load() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if len(t.scopePauses) == 0 {
		return false
	}
	levels := [4]scopeKey{
		{level: queue.ScopeLevelL1, scopeID: ptr.Scope.L1},
		{level: queue.ScopeLevelL2, scopeID: ptr.Scope.L2},
		{level: queue.ScopeLevelL3, scopeID: ptr.Scope.L3},
		{level: queue.ScopeLevelL4, scopeID: ptr.Scope.L4},
	}
	for _, k := range levels {
		if k.scopeID == ([16]byte{}) && k.level != queue.ScopeLevelL4 {
			continue
		}
		if e, ok := t.scopePauses[k]; ok && e.paused {
			return true
		}
	}
	return false
}

// recomputeDigestLocked rebuilds metaDigest and fifoDigest from scratch after
// RestoreFromCheckpoint replaces tracker maps directly. Caller holds t.mu.
func (t *trackerStore) recomputeDigestLocked() {
	var md, fd logicalDigest
	for k, e := range t.scopePauses {
		md.add(scopePauseDigest(k, e))
	}
	for k, e := range t.scopePriorities {
		md.add(scopePriorityDigest(k, e))
	}
	for ptr, e := range t.pointerPriorities {
		md.add(pointerPriorityDigest(ptr.PointerHash(), e))
	}
	for ptr, expSec := range t.fifoPointers {
		fd.add(fifoPointerDigest(ptr.PointerHash(), expSec))
	}
	t.metaDigest = md
	t.fifoDigest = fd
}

// DigestAt returns the O(1) incremental 128-bit digest of pauses, priorities,
// and logically active (expSec > nowSec) FIFO pointers, so replica-local
// Checkpoint pruning of expired idle FIFO entries never causes false drift.
func (t *trackerStore) DigestAt(nowSec uint32) logicalDigest {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.metaDigest
	out.add(t.fifoDigest)
	if len(t.fifoPointers) == 0 || len(t.fifoHeap) == 0 {
		return out
	}
	// Fast O(1) path when the earliest live FIFO expiry is still active.
	for len(t.fifoHeap) > 0 {
		top := t.fifoHeap[0]
		liveExp, exists := t.fifoPointers[top.ptr]
		if !exists || liveExp != top.expSec {
			t.fifoHeapPopLocked()
			continue
		}
		if top.expSec > nowSec {
			return out
		}
		break
	}
	// Subtract expired-but-unpruned FIFO entries (O(k log N) where k is the
	// number of expired entries waiting for local checkpoint prune).
	var popped []fifoExpireCandidate
	for len(t.fifoHeap) > 0 {
		top := t.fifoHeap[0]
		liveExp, exists := t.fifoPointers[top.ptr]
		if !exists || liveExp != top.expSec {
			t.fifoHeapPopLocked()
			continue
		}
		if top.expSec > nowSec {
			break
		}
		c := t.fifoHeapPopLocked()
		if len(popped) > 0 && popped[len(popped)-1] == c {
			continue
		}
		out.sub(fifoPointerDigest(c.ptr.PointerHash(), c.expSec))
		popped = append(popped, c)
	}
	for _, c := range popped {
		t.fifoHeapPushLocked(c)
	}
	return out
}

// RecomputeDigestAt recomputes the tracker's logical digest from scratch for
// verification against DigestAt.
func (t *trackerStore) RecomputeDigestAt(nowSec uint32) logicalDigest {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out logicalDigest
	for k, e := range t.scopePauses {
		out.add(scopePauseDigest(k, e))
	}
	for k, e := range t.scopePriorities {
		out.add(scopePriorityDigest(k, e))
	}
	for ptr, e := range t.pointerPriorities {
		out.add(pointerPriorityDigest(ptr.PointerHash(), e))
	}
	for ptr, expSec := range t.fifoPointers {
		if expSec > nowSec {
			out.add(fifoPointerDigest(ptr.PointerHash(), expSec))
		}
	}
	return out
}

// VerifyDigest verifies that incremental metaDigest and fifoDigest match a
// fresh full recompute over the underlying maps.
func (t *trackerStore) VerifyDigest() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	var md, fd logicalDigest
	for k, e := range t.scopePauses {
		md.add(scopePauseDigest(k, e))
	}
	for k, e := range t.scopePriorities {
		md.add(scopePriorityDigest(k, e))
	}
	for ptr, e := range t.pointerPriorities {
		md.add(pointerPriorityDigest(ptr.PointerHash(), e))
	}
	for ptr, expSec := range t.fifoPointers {
		fd.add(fifoPointerDigest(ptr.PointerHash(), expSec))
	}
	if t.metaDigest != md {
		return fmt.Errorf("queue/engine: tracker metaDigest mismatch: inc=%016x%016x rec=%016x%016x",
			t.metaDigest[0], t.metaDigest[1], md[0], md[1])
	}
	if t.fifoDigest != fd {
		return fmt.Errorf("queue/engine: tracker fifoDigest mismatch: inc=%016x%016x rec=%016x%016x",
			t.fifoDigest[0], t.fifoDigest[1], fd[0], fd[1])
	}
	return nil
}

func (t *trackerStore) snapshotLogicalMeta(nowSec uint32) (
	pauses []LogicalScopePauseSnapshot,
	scopePrios []LogicalScopePrioritySnapshot,
	ptrPrios []LogicalPointerPrioritySnapshot,
	fifoPtrs []LogicalFIFOPointerSnapshot,
) {
	t.mu.Lock()
	if len(t.scopePauses) > 0 {
		pauses = make([]LogicalScopePauseSnapshot, 0, len(t.scopePauses))
		for k, e := range t.scopePauses {
			pauses = append(pauses, LogicalScopePauseSnapshot{
				Level:   k.level,
				ScopeID: k.scopeID,
				Paused:  e.paused,
				Version: e.version,
			})
		}
	}
	if len(t.scopePriorities) > 0 {
		scopePrios = make([]LogicalScopePrioritySnapshot, 0, len(t.scopePriorities))
		for k, e := range t.scopePriorities {
			scopePrios = append(scopePrios, LogicalScopePrioritySnapshot{
				Level:    k.level,
				ScopeID:  k.scopeID,
				Priority: e.priority,
				Version:  e.version,
				Explicit: e.explicit,
			})
		}
	}
	if len(t.pointerPriorities) > 0 {
		ptrPrios = make([]LogicalPointerPrioritySnapshot, 0, len(t.pointerPriorities))
		for ptr, e := range t.pointerPriorities {
			ptrPrios = append(ptrPrios, LogicalPointerPrioritySnapshot{
				PointerHash: ptr.PointerHash(),
				Priority:    e.priority,
				Version:     e.version,
				Explicit:    e.explicit,
			})
		}
	}
	if len(t.fifoPointers) > 0 {
		fifoPtrs = make([]LogicalFIFOPointerSnapshot, 0, len(t.fifoPointers))
		for ptr, expSec := range t.fifoPointers {
			if expSec > nowSec {
				fifoPtrs = append(fifoPtrs, LogicalFIFOPointerSnapshot{
					PointerHash: ptr.PointerHash(),
					ExpireAtSec: expSec,
				})
			}
		}
	}
	t.mu.Unlock()

	slices.SortFunc(pauses, func(a, b LogicalScopePauseSnapshot) int {
		if c := cmp.Compare(a.Level, b.Level); c != 0 {
			return c
		}
		return bytes.Compare(a.ScopeID[:], b.ScopeID[:])
	})
	slices.SortFunc(scopePrios, func(a, b LogicalScopePrioritySnapshot) int {
		if c := cmp.Compare(a.Level, b.Level); c != 0 {
			return c
		}
		return bytes.Compare(a.ScopeID[:], b.ScopeID[:])
	})
	slices.SortFunc(ptrPrios, func(a, b LogicalPointerPrioritySnapshot) int {
		return bytes.Compare(a.PointerHash[:], b.PointerHash[:])
	})
	slices.SortFunc(fifoPtrs, func(a, b LogicalFIFOPointerSnapshot) int {
		return bytes.Compare(a.PointerHash[:], b.PointerHash[:])
	})
	return pauses, scopePrios, ptrPrios, fifoPtrs
}
