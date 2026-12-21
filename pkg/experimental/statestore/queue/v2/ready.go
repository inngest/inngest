package queuev2

import (
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/zeebo/xxh3"
)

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

// itemPtrIndex maps live hot ItemKeys to their current PointerKey under a leaf
// ranked RWMutex so pointerless lookups avoid scanning all 256 stripes.
type itemPtrIndex struct {
	mu lockrank.RWMutex[lockrank.QueueTombLeaf]
	m  map[queue.ItemKey]queue.PointerKey
}

func newItemPtrIndex() *itemPtrIndex {
	return &itemPtrIndex{
		m: make(map[queue.ItemKey]queue.PointerKey),
	}
}

func (idx *itemPtrIndex) Get(key queue.ItemKey) (queue.PointerKey, bool) {
	idx.mu.RLock()
	ptr, ok := idx.m[key]
	idx.mu.RUnlock()
	return ptr, ok
}

func (idx *itemPtrIndex) Set(key queue.ItemKey, ptr queue.PointerKey) {
	idx.mu.Lock()
	idx.m[key] = ptr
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

// trackerStore holds cancel tombstones, refcounted group-to-pointer routing
// hints, scope priorities, and scope pause flags under lockrank.QueueTracker.
type trackerStore struct {
	mu lockrank.Mutex[lockrank.QueueTracker]

	itemCancels       map[queue.ItemKey]itemCancelEntry
	coldAckTombstones map[queue.ItemKey]coldAckTombstone
	groupCancels      map[[16]byte]scopeCancelEntry
	pointerCancels    map[queue.PointerKey]scopeCancelEntry
	bulkCancels       []bulkCancelRule
	groupPtrs         map[[16]byte]map[queue.PointerKey]uint32
	ptrGroups         map[queue.PointerKey]map[[16]byte]struct{}
	scopePtrs         map[[16]byte]map[queue.PointerKey]struct{}
	scopePriorities   map[scopeKey]scopePriorityEntry
	pointerPriorities map[queue.PointerKey]scopePriorityEntry
	scopePauses       map[scopeKey]scopePauseEntry
}

func newTrackerStore() *trackerStore {
	return &trackerStore{
		itemCancels:       make(map[queue.ItemKey]itemCancelEntry),
		coldAckTombstones: make(map[queue.ItemKey]coldAckTombstone),
		groupCancels:      make(map[[16]byte]scopeCancelEntry),
		pointerCancels:    make(map[queue.PointerKey]scopeCancelEntry),
		groupPtrs:         make(map[[16]byte]map[queue.PointerKey]uint32),
		ptrGroups:         make(map[queue.PointerKey]map[[16]byte]struct{}),
		scopePtrs:         make(map[[16]byte]map[queue.PointerKey]struct{}),
		scopePriorities:   make(map[scopeKey]scopePriorityEntry),
		pointerPriorities: make(map[queue.PointerKey]scopePriorityEntry),
		scopePauses:       make(map[scopeKey]scopePauseEntry),
	}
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

func (t *trackerStore) noteScopePointer(ptr queue.PointerKey) (addedNew bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	sm := t.scopePtrs[ptr.Scope.L4]
	if sm == nil {
		sm = make(map[queue.PointerKey]struct{})
		t.scopePtrs[ptr.Scope.L4] = sm
	}
	if _, exists := sm[ptr]; !exists {
		sm[ptr] = struct{}{}
		addedNew = true
	}
	return addedNew
}

func (t *trackerStore) addGroupItem(ptr queue.PointerKey, groupID [16]byte) (addedNew bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if groupID != ([16]byte{}) {
		m := t.groupPtrs[groupID]
		if m == nil {
			m = make(map[queue.PointerKey]uint32)
			t.groupPtrs[groupID] = m
		}
		prev := m[ptr]
		if prev == 0 {
			addedNew = true
			pg := t.ptrGroups[ptr]
			if pg == nil {
				pg = make(map[[16]byte]struct{})
				t.ptrGroups[ptr] = pg
			}
			pg[groupID] = struct{}{}
		}
		if prev < math.MaxUint32 {
			m[ptr] = prev + 1
		}
	}
	sm := t.scopePtrs[ptr.Scope.L4]
	if sm == nil {
		sm = make(map[queue.PointerKey]struct{})
		t.scopePtrs[ptr.Scope.L4] = sm
	}
	if _, exists := sm[ptr]; !exists {
		sm[ptr] = struct{}{}
		addedNew = true
	}
	return addedNew
}

func (t *trackerStore) removeGroupItem(ptr queue.PointerKey, groupID [16]byte) {
	if groupID == ([16]byte{}) {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	m := t.groupPtrs[groupID]
	if m == nil {
		return
	}
	cnt := m[ptr]
	if cnt <= 1 {
		delete(m, ptr)
		if len(m) == 0 {
			delete(t.groupPtrs, groupID)
		}
		if pg := t.ptrGroups[ptr]; pg != nil {
			delete(pg, groupID)
			if len(pg) == 0 {
				delete(t.ptrGroups, ptr)
			}
		}
		return
	}
	m[ptr] = cnt - 1
}

func (t *trackerStore) removeGroupNonFinalize(groupID [16]byte) {
	if groupID == ([16]byte{}) {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	m := t.groupPtrs[groupID]
	if len(m) == 0 {
		return
	}
	for ptr := range m {
		if queue.IsFinalizePointer(ptr) {
			continue
		}
		delete(m, ptr)
		if pg := t.ptrGroups[ptr]; pg != nil {
			delete(pg, groupID)
			if len(pg) == 0 {
				delete(t.ptrGroups, ptr)
			}
		}
	}
	if len(m) == 0 {
		delete(t.groupPtrs, groupID)
	}
}

func (t *trackerStore) removeGroupsMatchingBulkCancel(ptr queue.PointerKey, startMS, endMS int64) {
	if queue.IsFinalizePointer(ptr) {
		return
	}
	fullRange := startMS <= 0 && endMS == math.MaxInt64
	t.mu.Lock()
	defer t.mu.Unlock()

	pg := t.ptrGroups[ptr]
	if len(pg) == 0 {
		return
	}
	for gid := range pg {
		if !fullRange {
			ts := groupTimestampMS(gid)
			if ts < startMS || ts > endMS {
				continue
			}
		}
		delete(pg, gid)
		if gm := t.groupPtrs[gid]; gm != nil {
			delete(gm, ptr)
			if len(gm) == 0 {
				delete(t.groupPtrs, gid)
			}
		}
	}
	if len(pg) == 0 {
		delete(t.ptrGroups, ptr)
	}
}

func (t *trackerStore) releasePointer(ptr queue.PointerKey) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if sm := t.scopePtrs[ptr.Scope.L4]; sm != nil {
		delete(sm, ptr)
		if len(sm) == 0 {
			delete(t.scopePtrs, ptr.Scope.L4)
		}
	}
	if pg := t.ptrGroups[ptr]; pg != nil {
		for gid := range pg {
			if gm := t.groupPtrs[gid]; gm != nil {
				delete(gm, ptr)
				if len(gm) == 0 {
					delete(t.groupPtrs, gid)
				}
			}
		}
		delete(t.ptrGroups, ptr)
	}
}

type groupPtrCount struct {
	ptr   queue.PointerKey
	count uint32
}

func (t *trackerStore) pointersAndCountsForGroup(groupID [16]byte) []groupPtrCount {
	if groupID == ([16]byte{}) {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	m := t.groupPtrs[groupID]
	if len(m) == 0 {
		return nil
	}
	out := make([]groupPtrCount, 0, len(m))
	for ptr, cnt := range m {
		out = append(out, groupPtrCount{ptr: ptr, count: cnt})
	}
	return out
}

func (t *trackerStore) pointersForGroup(groupID [16]byte) []queue.PointerKey {
	if groupID == ([16]byte{}) {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	m := t.groupPtrs[groupID]
	if len(m) == 0 {
		return nil
	}
	out := make([]queue.PointerKey, 0, len(m))
	for ptr := range m {
		out = append(out, ptr)
	}
	return out
}

func (t *trackerStore) pointersForScope(scopeL4 [16]byte) []queue.PointerKey {
	t.mu.Lock()
	defer t.mu.Unlock()
	m := t.scopePtrs[scopeL4]
	if len(m) == 0 {
		return nil
	}
	out := make([]queue.PointerKey, 0, len(m))
	for ptr := range m {
		out = append(out, ptr)
	}
	return out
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
	t.mu.Unlock()
}

func (t *trackerStore) addBulkCancel(rule bulkCancelRule) {
	t.mu.Lock()
	t.bulkCancels = append(t.bulkCancels, rule)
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
	t.mu.Unlock()
}

func (t *trackerStore) isPointerCanceled(ptr queue.PointerKey) bool {
	if queue.IsFinalizePointer(ptr) {
		return false
	}
	t.mu.Lock()
	_, ok := t.pointerCancels[ptr]
	t.mu.Unlock()
	return ok
}

func (t *trackerStore) isPointerCanceledAt(ptr queue.PointerKey, enqueueSeq uint64) bool {
	if queue.IsFinalizePointer(ptr) {
		return false
	}
	t.mu.Lock()
	ent, ok := t.pointerCancels[ptr]
	t.mu.Unlock()
	return ok && enqueueSeq <= ent.seq
}

func (t *trackerStore) isGroupHashCanceledAt(gHash, enqueueSeq uint64) bool {
	if gHash == 0 {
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
	if groupID != ([16]byte{}) && queue.IsFinalizeItemKey(groupID, itemKey) {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if ent, ok := t.itemCancels[itemKey]; ok && enqueueSeq <= ent.seq && ent.seq <= opSeq {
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

func (t *trackerStore) hasBulkCancelForScopeAt(scopeL4 [16]byte, enqueueSeq uint64) bool {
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
	t.mu.Unlock()
}

func (t *trackerStore) collectPrunableColdAcksUpTo(maxSeq uint64) []queue.ItemKey {
	if maxSeq == 0 {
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
	t.mu.Unlock()
}

func (t *trackerStore) pruneColdAckTombstonesUpTo(maxSeq uint64) []queue.ItemKey {
	if maxSeq == 0 {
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
	return pruned
}

func (t *trackerStore) collectPrunableItemCancelsUpTo(maxSeq uint64, noLiveCold bool) ([]queue.ItemKey, bool) {
	if maxSeq == 0 {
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
	t.mu.Unlock()
}

func (t *trackerStore) pruneItemCancelsUpTo(maxSeq uint64, noLiveCold bool) []queue.ItemKey {
	if maxSeq == 0 {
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
	return pruned
}

func (t *trackerStore) pruneScopeCancelsUpTo(maxSeq, minInProgEnqSeq uint64, noLiveCold bool) bool {
	if maxSeq == 0 || !noLiveCold {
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
	return prunedAny
}

func (t *trackerStore) itemCancelSeq(itemKey queue.ItemKey) (uint64, bool) {
	t.mu.Lock()
	ent, ok := t.itemCancels[itemKey]
	t.mu.Unlock()
	return ent.seq, ok
}

func (t *trackerStore) isItemTombstoned(itemKey queue.ItemKey, enqueueSeq uint64) bool {
	t.mu.Lock()
	cEnt, cOK := t.itemCancels[itemKey]
	aEnt, aOK := t.coldAckTombstones[itemKey]
	t.mu.Unlock()
	return (cOK && enqueueSeq <= cEnt.seq) || (aOK && enqueueSeq <= aEnt.enqueueSeq)
}

func (t *trackerStore) isColdAckTombstoned(itemKey queue.ItemKey, enqueueSeq uint64) bool {
	t.mu.Lock()
	aEnt, aOK := t.coldAckTombstones[itemKey]
	t.mu.Unlock()
	return aOK && enqueueSeq <= aEnt.enqueueSeq
}

func (t *trackerStore) isColdAckTombstonedBeforeOrAt(itemKey queue.ItemKey, enqueueSeq, opSeq uint64) bool {
	t.mu.Lock()
	aEnt, aOK := t.coldAckTombstones[itemKey]
	t.mu.Unlock()
	return aOK && enqueueSeq <= aEnt.enqueueSeq && aEnt.ackOpSeq <= opSeq
}

func (t *trackerStore) isFutureRecoveryTombstoned(itemKey queue.ItemKey, enqueueSeq, opSeq uint64) bool {
	t.mu.Lock()
	cEnt, cOK := t.itemCancels[itemKey]
	aEnt, aOK := t.coldAckTombstones[itemKey]
	t.mu.Unlock()
	return (cOK && enqueueSeq <= cEnt.seq && cEnt.seq > opSeq) ||
		(aOK && enqueueSeq <= aEnt.enqueueSeq && aEnt.ackOpSeq > opSeq)
}

func (t *trackerStore) isItemTombstonedForPointer(ptr queue.PointerKey, itemKey queue.ItemKey, enqueueSeq uint64) bool {
	if queue.IsFinalizePointer(ptr) {
		return t.isColdAckTombstoned(itemKey, enqueueSeq)
	}
	return t.isItemTombstoned(itemKey, enqueueSeq)
}

func (t *trackerStore) isGroupCanceled(groupID [16]byte) bool {
	if groupID == ([16]byte{}) {
		return false
	}
	t.mu.Lock()
	_, ok := t.groupCancels[groupID]
	t.mu.Unlock()
	return ok
}

func (t *trackerStore) hasItemCancel(itemKey queue.ItemKey) bool {
	t.mu.Lock()
	_, ok := t.itemCancels[itemKey]
	t.mu.Unlock()
	return ok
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
		return
	}
	t.scopePauses[k] = scopePauseEntry{paused: paused, version: version}
}

func (t *trackerStore) isScopePaused(level uint8, scopeID [16]byte) bool {
	t.mu.Lock()
	e, ok := t.scopePauses[scopeKey{level: level, scopeID: scopeID}]
	t.mu.Unlock()
	return ok && e.paused
}

func (t *trackerStore) isPointerPaused(ptr queue.PointerKey) bool {
	if queue.IsFinalizePointer(ptr) {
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
