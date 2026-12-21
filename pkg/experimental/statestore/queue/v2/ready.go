package queuev2

import (
	"math"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	"github.com/zeebo/xxh3"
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

type readyNotificationKind uint8

const (
	notifyReady readyNotificationKind = iota + 1
	notifyEmpty
	notifyParked
	notifyUnparked
)

type readyNotification struct {
	kind     readyNotificationKind
	ptr      queue.PointerKey
	minAtMS  int64
	count    int64
	wakeAtMS int64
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

type coldAckTombstone struct {
	enqueueSeq uint64
	ackOpSeq   uint64
}

type coldRewriteMarker struct {
	enqueueSeq   uint64
	rewriteOpSeq uint64
	srcQID       uint64
	dstQID       uint64
	pending      bool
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
	delete(idx.m, key)
	idx.mu.Unlock()
}

func (idx *itemPtrIndex) Clear() {
	idx.mu.Lock()
	clear(idx.m)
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

// trackerStore tracks cancel tombstones, refcounted group-to-pointer routing
// hints, scope priorities, and scope pause flags under lockrank.QueueTracker.
type trackerStore struct {
	mu lockrank.Mutex[lockrank.QueueTracker]

	hasAnyCancelsAtomic       atomic.Bool
	hasAnyItemOrAckAtomic     atomic.Bool
	hasAnyPointerCancelAtomic atomic.Bool
	hasAnyGroupOrBulkAtomic   atomic.Bool
	hasAnyPauseAtomic         atomic.Bool
	hasAnyRecoveryMetaAtomic  atomic.Bool

	itemCancels              map[queue.ItemKey]itemCancelEntry
	coldAckTombstones        map[queue.ItemKey]coldAckTombstone
	coldRewriteMarkers       map[queue.ItemKey]coldRewriteMarker
	recoveryMaterializedCold map[queue.ItemKey]uint64
	futureGroupHashCancels   map[uint64]uint64
	futureQIDCancels         map[uint64]uint64
	groupCancels             map[[16]byte]scopeCancelEntry
	pointerCancels           map[queue.PointerKey]scopeCancelEntry
	bulkCancels              []bulkCancelRule
	groupPtrs                map[[16]byte]groupPtrEntry
	ptrGroups                map[uint64]ptrGroupEntry
	scopePtrs                map[[16]byte]scopePtrEntry
	dirtyColdCancelQIDs      map[uint64]struct{}
	scopePriorities          map[scopeKey]scopePriorityEntry
	pointerPriorities        map[queue.PointerKey]scopePriorityEntry
	scopePauses              map[scopeKey]scopePauseEntry
}

func newTrackerStore() *trackerStore {
	return &trackerStore{
		itemCancels:              make(map[queue.ItemKey]itemCancelEntry),
		coldAckTombstones:        make(map[queue.ItemKey]coldAckTombstone),
		coldRewriteMarkers:       make(map[queue.ItemKey]coldRewriteMarker),
		recoveryMaterializedCold: make(map[queue.ItemKey]uint64),
		futureGroupHashCancels:   make(map[uint64]uint64),
		futureQIDCancels:         make(map[uint64]uint64),
		groupCancels:             make(map[[16]byte]scopeCancelEntry),
		pointerCancels:           make(map[queue.PointerKey]scopeCancelEntry),
		groupPtrs:                make(map[[16]byte]groupPtrEntry),
		ptrGroups:                make(map[uint64]ptrGroupEntry),
		scopePtrs:                make(map[[16]byte]scopePtrEntry),
		dirtyColdCancelQIDs:      make(map[uint64]struct{}),
		scopePriorities:          make(map[scopeKey]scopePriorityEntry),
		pointerPriorities:        make(map[queue.PointerKey]scopePriorityEntry),
		scopePauses:              make(map[scopeKey]scopePauseEntry),
	}
}

func (t *trackerStore) refreshAtomicFlagsLocked() {
	hasItemOrAck := len(t.itemCancels) > 0 || len(t.coldAckTombstones) > 0
	hasPtr := len(t.pointerCancels) > 0
	hasGrpOrBulk := len(t.groupCancels) > 0 || len(t.bulkCancels) > 0
	t.hasAnyItemOrAckAtomic.Store(hasItemOrAck)
	t.hasAnyPointerCancelAtomic.Store(hasPtr)
	t.hasAnyGroupOrBulkAtomic.Store(hasGrpOrBulk)
	t.hasAnyCancelsAtomic.Store(hasItemOrAck || hasPtr || hasGrpOrBulk)
	t.hasAnyPauseAtomic.Store(len(t.scopePauses) > 0)
	t.hasAnyRecoveryMetaAtomic.Store(len(t.coldRewriteMarkers) > 0 ||
		len(t.recoveryMaterializedCold) > 0 ||
		len(t.futureGroupHashCancels) > 0 ||
		len(t.futureQIDCancels) > 0)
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

func groupIDHash64(gid [16]byte) uint64 {
	if gid == ([16]byte{}) {
		return 0
	}
	h := xxh3.Hash(gid[:])
	if h == 0 {
		return 1
	}
	return h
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

func (t *trackerStore) addItemCancelWithShadow(key queue.ItemKey, seq uint64, shadowOnly bool) {
	t.mu.Lock()
	cur, ok := t.itemCancels[key]
	if !ok || seq > cur.seq {
		t.itemCancels[key] = itemCancelEntry{seq: seq, shadowOnly: shadowOnly}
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

func (t *trackerStore) isPointerCanceled(ptr queue.PointerKey) bool {
	if queue.IsFinalizePointer(ptr) || !t.hasAnyPointerCancelAtomic.Load() {
		return false
	}
	t.mu.Lock()
	_, ok := t.pointerCancels[ptr]
	t.mu.Unlock()
	return ok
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

func (t *trackerStore) isGroupHashCanceledAt(gHash, enqueueSeq uint64) bool {
	if gHash == 0 || !t.hasAnyGroupOrBulkAtomic.Load() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for gid, ent := range t.groupCancels {
		if enqueueSeq <= ent.seq && groupIDHash64(gid) == gHash {
			return true
		}
	}
	return false
}

// filterColdCandidatesMeta filters coldItems in a single tracker.mu hold,
// returning surviving cold items and whether post-decode payload inspection is
// still required for time-windowed BulkCancel or zero-GroupIDHash items.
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
	hasWindowedBulk := false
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
				hasWindowedBulk = true
			}
		}
	}
	hasGroupCancels := !isFinPtr && len(t.groupCancels) > 0

	for _, ci := range coldItems {
		if aEnt, aOK := t.coldAckTombstones[ci.ItemKey]; aOK && ci.EnqueueSeq <= aEnt.enqueueSeq {
			continue
		}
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
			if hasGroupCancels && ci.GroupIDHash != 0 {
				canceled := false
				for gid, ent := range t.groupCancels {
					if ci.EnqueueSeq <= ent.seq && groupIDHash64(gid) == ci.GroupIDHash {
						canceled = true
						break
					}
				}
				if canceled {
					continue
				}
			}
			if hasWindowedBulk || (hasGroupCancels && ci.GroupIDHash == 0) {
				needPayloadCancelCheck = true
			}
		}
		dst = append(dst, ci)
	}
	return dst, needPayloadCancelCheck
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

func (t *trackerStore) addColdAckTombstone(itemKey queue.ItemKey, enqueueSeq, ackOpSeq uint64) {
	if ackOpSeq < enqueueSeq {
		ackOpSeq = enqueueSeq
	}
	t.mu.Lock()
	cur := t.coldAckTombstones[itemKey]
	if enqueueSeq > cur.enqueueSeq {
		cur.enqueueSeq = enqueueSeq
	}
	if ackOpSeq > cur.ackOpSeq {
		cur.ackOpSeq = ackOpSeq
	}
	t.coldAckTombstones[itemKey] = cur
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) collectPrunableColdAcksUpTo(maxSeq uint64) []queue.ItemKey {
	if maxSeq == 0 || !t.hasAnyItemOrAckAtomic.Load() {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var pruned []queue.ItemKey
	for k, ent := range t.coldAckTombstones {
		if ent.enqueueSeq <= maxSeq && ent.ackOpSeq <= maxSeq {
			pruned = append(pruned, k)
		}
	}
	return pruned
}

func (t *trackerStore) deletePrunedColdAcks(keys []queue.ItemKey, maxSeq uint64) {
	if len(keys) == 0 {
		return
	}
	t.mu.Lock()
	for _, k := range keys {
		if ent, ok := t.coldAckTombstones[k]; ok && ent.enqueueSeq <= maxSeq && ent.ackOpSeq <= maxSeq {
			delete(t.coldAckTombstones, k)
		}
	}
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) pruneColdAckTombstonesUpTo(maxSeq uint64) []queue.ItemKey {
	if maxSeq == 0 || !t.hasAnyItemOrAckAtomic.Load() {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var pruned []queue.ItemKey
	for k, ent := range t.coldAckTombstones {
		if ent.enqueueSeq <= maxSeq && ent.ackOpSeq <= maxSeq {
			delete(t.coldAckTombstones, k)
			pruned = append(pruned, k)
		}
	}
	if len(pruned) > 0 {
		t.refreshAtomicFlagsLocked()
	}
	return pruned
}

func (t *trackerStore) collectPrunableItemCancelsUpTo(maxSeq uint64, noLiveCold bool) ([]queue.ItemKey, bool) {
	if maxSeq == 0 || !t.hasAnyItemOrAckAtomic.Load() {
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
	if maxSeq == 0 || !t.hasAnyItemOrAckAtomic.Load() {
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

func (t *trackerStore) pruneScopeCancelsUpTo(maxSeq, minInProgEnqSeq uint64, noLiveCold bool) bool {
	if maxSeq == 0 || !noLiveCold {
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
	for gid, ent := range t.groupCancels {
		if canPrune(ent.seq) {
			delete(t.groupCancels, gid)
			prunedAny = true
		}
	}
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
	if prunedAny {
		t.refreshAtomicFlagsLocked()
	}
	return prunedAny
}

func (t *trackerStore) itemCancelSeq(itemKey queue.ItemKey) (uint64, bool) {
	if !t.hasAnyItemOrAckAtomic.Load() {
		return 0, false
	}
	t.mu.Lock()
	ent, ok := t.itemCancels[itemKey]
	t.mu.Unlock()
	return ent.seq, ok
}

func (t *trackerStore) isItemTombstoned(itemKey queue.ItemKey, enqueueSeq uint64) bool {
	if !t.hasAnyItemOrAckAtomic.Load() {
		return false
	}
	t.mu.Lock()
	cEnt, cOK := t.itemCancels[itemKey]
	aEnt, aOK := t.coldAckTombstones[itemKey]
	t.mu.Unlock()
	return (cOK && enqueueSeq <= cEnt.seq) || (aOK && enqueueSeq <= aEnt.enqueueSeq)
}

func (t *trackerStore) isColdAckTombstoned(itemKey queue.ItemKey, enqueueSeq uint64) bool {
	if !t.hasAnyItemOrAckAtomic.Load() {
		return false
	}
	t.mu.Lock()
	aEnt, aOK := t.coldAckTombstones[itemKey]
	t.mu.Unlock()
	return aOK && enqueueSeq <= aEnt.enqueueSeq
}

func (t *trackerStore) isColdAckTombstonedBeforeOrAt(itemKey queue.ItemKey, enqueueSeq, opSeq uint64) bool {
	if !t.hasAnyItemOrAckAtomic.Load() {
		return false
	}
	t.mu.Lock()
	aEnt, aOK := t.coldAckTombstones[itemKey]
	t.mu.Unlock()
	return aOK && enqueueSeq <= aEnt.enqueueSeq && aEnt.ackOpSeq <= opSeq
}

func (t *trackerStore) isFutureRecoveryTombstoned(itemKey queue.ItemKey, enqueueSeq, opSeq uint64) bool {
	if !t.hasAnyItemOrAckAtomic.Load() {
		return false
	}
	t.mu.Lock()
	cEnt, cOK := t.itemCancels[itemKey]
	aEnt, aOK := t.coldAckTombstones[itemKey]
	t.mu.Unlock()
	return (cOK && enqueueSeq <= cEnt.seq && cEnt.seq > opSeq) ||
		(aOK && enqueueSeq <= aEnt.enqueueSeq && aEnt.ackOpSeq > opSeq)
}

func (t *trackerStore) isItemTombstonedForPointer(ptr queue.PointerKey, itemKey queue.ItemKey, enqueueSeq uint64) bool {
	if !t.hasAnyItemOrAckAtomic.Load() {
		return false
	}
	if queue.IsFinalizePointer(ptr) {
		return t.isColdAckTombstoned(itemKey, enqueueSeq)
	}
	return t.isItemTombstoned(itemKey, enqueueSeq)
}

func (t *trackerStore) isGroupCanceled(groupID [16]byte) bool {
	if groupID == ([16]byte{}) || !t.hasAnyGroupOrBulkAtomic.Load() {
		return false
	}
	t.mu.Lock()
	_, ok := t.groupCancels[groupID]
	t.mu.Unlock()
	return ok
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
	if !t.hasAnyItemOrAckAtomic.Load() {
		return false
	}
	t.mu.Lock()
	_, ok := t.itemCancels[itemKey]
	t.mu.Unlock()
	return ok
}

func (t *trackerStore) isItemCanceledAt(itemKey queue.ItemKey, enqueueSeq uint64) bool {
	if !t.hasAnyItemOrAckAtomic.Load() {
		return false
	}
	t.mu.Lock()
	ent, ok := t.itemCancels[itemKey]
	t.mu.Unlock()
	return ok && enqueueSeq <= ent.seq
}

func (t *trackerStore) mergeColdRewriteQIDs(itemKey queue.ItemKey, enqueueSeq, srcQID, dstQID uint64) (uint64, uint64) {
	if !t.hasAnyRecoveryMetaAtomic.Load() {
		return srcQID, dstQID
	}
	t.mu.Lock()
	if cur, exists := t.coldRewriteMarkers[itemKey]; exists && cur.enqueueSeq == enqueueSeq {
		if srcQID == 0 && cur.srcQID != 0 {
			srcQID = cur.srcQID
		}
		if dstQID == 0 && cur.dstQID != 0 {
			dstQID = cur.dstQID
		}
	}
	t.mu.Unlock()
	return srcQID, dstQID
}

func (t *trackerStore) recordColdRewriteMarker(itemKey queue.ItemKey, enqueueSeq, rewriteOpSeq, srcQID, dstQID uint64, pending bool) {
	if rewriteOpSeq < enqueueSeq {
		rewriteOpSeq = enqueueSeq
	}
	t.mu.Lock()
	cur, exists := t.coldRewriteMarkers[itemKey]
	if !exists || rewriteOpSeq >= cur.rewriteOpSeq {
		if srcQID == 0 && exists {
			srcQID = cur.srcQID
		}
		if dstQID == 0 && exists && rewriteOpSeq == cur.rewriteOpSeq {
			dstQID = cur.dstQID
		}
		t.coldRewriteMarkers[itemKey] = coldRewriteMarker{
			enqueueSeq:   max(cur.enqueueSeq, enqueueSeq),
			rewriteOpSeq: rewriteOpSeq,
			srcQID:       srcQID,
			dstQID:       dstQID,
			pending:      pending,
		}
	}
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) isColdRewritePending(itemKey queue.ItemKey, enqueueSeq, opSeq uint64) bool {
	if !t.hasAnyRecoveryMetaAtomic.Load() {
		return false
	}
	t.mu.Lock()
	m, ok := t.coldRewriteMarkers[itemKey]
	t.mu.Unlock()
	return ok && m.pending && enqueueSeq <= m.enqueueSeq && m.rewriteOpSeq >= opSeq
}

func (t *trackerStore) isFutureColdRewritten(itemKey queue.ItemKey, enqueueSeq, ckptSeq uint64) bool {
	if !t.hasAnyRecoveryMetaAtomic.Load() {
		return false
	}
	t.mu.Lock()
	m, ok := t.coldRewriteMarkers[itemKey]
	t.mu.Unlock()
	return ok && m.pending && enqueueSeq <= m.enqueueSeq && m.rewriteOpSeq > ckptSeq
}

func (t *trackerStore) clearColdRewritePending(itemKey queue.ItemKey, enqueueSeq uint64) {
	if !t.hasAnyRecoveryMetaAtomic.Load() {
		return
	}
	t.mu.Lock()
	if m, ok := t.coldRewriteMarkers[itemKey]; ok && m.pending && enqueueSeq <= m.enqueueSeq {
		m.pending = false
		t.coldRewriteMarkers[itemKey] = m
	}
	t.mu.Unlock()
}

func (t *trackerStore) collectPrunableColdRewritesUpTo(maxSeq uint64) []queue.ItemKey {
	if maxSeq == 0 || !t.hasAnyRecoveryMetaAtomic.Load() {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var pruned []queue.ItemKey
	for k, m := range t.coldRewriteMarkers {
		if m.rewriteOpSeq <= maxSeq {
			pruned = append(pruned, k)
		}
	}
	return pruned
}

func (t *trackerStore) deletePrunedColdRewrites(keys []queue.ItemKey, maxSeq uint64) {
	if len(keys) == 0 {
		return
	}
	t.mu.Lock()
	for _, k := range keys {
		if m, ok := t.coldRewriteMarkers[k]; ok && m.rewriteOpSeq <= maxSeq {
			delete(t.coldRewriteMarkers, k)
		}
	}
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) markRecoveryMaterializedCold(itemKey queue.ItemKey, enqueueSeq uint64) {
	t.mu.Lock()
	if enqueueSeq > t.recoveryMaterializedCold[itemKey] {
		t.recoveryMaterializedCold[itemKey] = enqueueSeq
	}
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) consumeRecoveryMaterializedCold(itemKey queue.ItemKey, enqueueSeq uint64) bool {
	if !t.hasAnyRecoveryMetaAtomic.Load() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if seq, ok := t.recoveryMaterializedCold[itemKey]; ok && seq == enqueueSeq {
		delete(t.recoveryMaterializedCold, itemKey)
		t.refreshAtomicFlagsLocked()
		return true
	}
	return false
}

func (t *trackerStore) addFutureGroupHashCancel(gHash, seq uint64) {
	if gHash == 0 || seq == 0 {
		return
	}
	t.mu.Lock()
	if seq > t.futureGroupHashCancels[gHash] {
		t.futureGroupHashCancels[gHash] = seq
	}
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) addFutureQIDCancel(qid, seq uint64) {
	if qid == 0 || seq == 0 {
		return
	}
	t.mu.Lock()
	if seq > t.futureQIDCancels[qid] {
		t.futureQIDCancels[qid] = seq
	}
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) isFutureScopeCanceled(qid uint64, groupID [16]byte, enqueueSeq, opSeq uint64) bool {
	if !t.hasAnyRecoveryMetaAtomic.Load() {
		return false
	}
	gHash := groupIDHash64(groupID)
	t.mu.Lock()
	defer t.mu.Unlock()
	if qid != 0 {
		if seq, ok := t.futureQIDCancels[qid]; ok && enqueueSeq <= seq && seq > opSeq {
			return true
		}
	}
	if gHash != 0 {
		if seq, ok := t.futureGroupHashCancels[gHash]; ok && enqueueSeq <= seq && seq > opSeq {
			return true
		}
	}
	return false
}

func (t *trackerStore) clearRecoveryMeta() {
	t.mu.Lock()
	clear(t.recoveryMaterializedCold)
	clear(t.futureGroupHashCancels)
	clear(t.futureQIDCancels)
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) pruneRecoveryMetaUpTo(maxSeq uint64) {
	if !t.hasAnyRecoveryMetaAtomic.Load() {
		return
	}
	t.mu.Lock()
	for k, seq := range t.recoveryMaterializedCold {
		if seq <= maxSeq {
			delete(t.recoveryMaterializedCold, k)
		}
	}
	for k, seq := range t.futureGroupHashCancels {
		if seq <= maxSeq {
			delete(t.futureGroupHashCancels, k)
		}
	}
	for k, seq := range t.futureQIDCancels {
		if seq <= maxSeq {
			delete(t.futureQIDCancels, k)
		}
	}
	t.refreshAtomicFlagsLocked()
	t.mu.Unlock()
}

func (t *trackerStore) setScopePriority(level uint8, scopeID [16]byte, ptr queue.PointerKey, priority uint16, version uint64, explicit bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if level == queue.ScopeLevelPointer {
		cur, exists := t.pointerPriorities[ptr]
		if exists && version > 0 && version < cur.version {
			return
		}
		if exists && cur.explicit && !explicit && version <= cur.version {
			return
		}
		if priority == 0 {
			delete(t.pointerPriorities, ptr)
			return
		}
		t.pointerPriorities[ptr] = scopePriorityEntry{priority: priority, version: version, explicit: explicit}
		return
	}

	k := scopeKey{level: level, scopeID: scopeID}
	cur, exists := t.scopePriorities[k]
	if exists && version > 0 && version < cur.version {
		return
	}
	if exists && cur.explicit && !explicit && version <= cur.version {
		return
	}
	if priority == 0 {
		delete(t.scopePriorities, k)
		return
	}
	t.scopePriorities[k] = scopePriorityEntry{priority: priority, version: version, explicit: explicit}
}

func (t *trackerStore) resolvePriority(ptr queue.PointerKey) uint16 {
	t.mu.Lock()
	defer t.mu.Unlock()

	if e, ok := t.pointerPriorities[ptr]; ok && e.priority > 0 {
		return e.priority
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
		if e, ok := t.scopePriorities[k]; ok && e.priority > 0 {
			return e.priority
		}
	}
	return queue.DefaultScopePriority
}

func (t *trackerStore) setScopePaused(level uint8, scopeID [16]byte, paused bool, version uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()

	k := scopeKey{level: level, scopeID: scopeID}
	cur, exists := t.scopePauses[k]
	if exists && version > 0 && version < cur.version {
		return
	}
	if !paused && version == 0 {
		delete(t.scopePauses, k)
		t.refreshAtomicFlagsLocked()
		return
	}
	t.scopePauses[k] = scopePauseEntry{paused: paused, version: version}
	t.refreshAtomicFlagsLocked()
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
