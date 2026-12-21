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
}

type coldAckTombstone struct {
	enqueueSeq uint64
	ackOpSeq   uint64
}

// trackerStore holds cancel tombstones, group-to-pointer routing hints, scope
// priorities, and scope pause flags under lockrank.QueueTracker.
type trackerStore struct {
	mu lockrank.Mutex[lockrank.QueueTracker]

	itemCancels       map[queue.ItemKey]uint64
	coldAckTombstones map[queue.ItemKey]coldAckTombstone
	groupCancels      map[[16]byte]uint64
	pointerCancels    map[queue.PointerKey]uint64
	bulkCancels       []bulkCancelRule
	groupPtrs         map[[16]byte]map[queue.PointerKey]struct{}
	scopePtrs         map[[16]byte]map[queue.PointerKey]struct{}
	scopePriorities   map[scopeKey]scopePriorityEntry
	pointerPriorities map[queue.PointerKey]scopePriorityEntry
	scopePauses       map[scopeKey]scopePauseEntry
}

func newTrackerStore() *trackerStore {
	return &trackerStore{
		itemCancels:       make(map[queue.ItemKey]uint64),
		coldAckTombstones: make(map[queue.ItemKey]coldAckTombstone),
		groupCancels:      make(map[[16]byte]uint64),
		pointerCancels:    make(map[queue.PointerKey]uint64),
		groupPtrs:         make(map[[16]byte]map[queue.PointerKey]struct{}),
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

func (t *trackerStore) notePointer(ptr queue.PointerKey, groupID [16]byte) (addedNew bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if groupID != ([16]byte{}) {
		m := t.groupPtrs[groupID]
		if m == nil {
			m = make(map[queue.PointerKey]struct{})
			t.groupPtrs[groupID] = m
		}
		if _, exists := m[ptr]; !exists {
			m[ptr] = struct{}{}
			addedNew = true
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
	t.mu.Lock()
	if seq > t.itemCancels[key] {
		t.itemCancels[key] = seq
	}
	t.mu.Unlock()
}

func (t *trackerStore) addGroupCancel(groupID [16]byte, seq uint64) {
	if groupID == ([16]byte{}) {
		return
	}
	t.mu.Lock()
	if seq > t.groupCancels[groupID] {
		t.groupCancels[groupID] = seq
	}
	t.mu.Unlock()
}

func (t *trackerStore) addBulkCancel(rule bulkCancelRule) {
	t.mu.Lock()
	t.bulkCancels = append(t.bulkCancels, rule)
	t.mu.Unlock()
}

func (t *trackerStore) addPointerCancel(ptr queue.PointerKey, seq uint64) {
	if queue.IsFinalizePointer(ptr) {
		return
	}
	t.mu.Lock()
	if seq > t.pointerCancels[ptr] {
		t.pointerCancels[ptr] = seq
	}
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
	seq, ok := t.pointerCancels[ptr]
	t.mu.Unlock()
	return ok && enqueueSeq <= seq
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

	if seq, ok := t.itemCancels[itemKey]; ok && enqueueSeq <= seq {
		return true
	}
	if groupID != ([16]byte{}) {
		if seq, ok := t.groupCancels[groupID]; ok && enqueueSeq <= seq {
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

	if seq, ok := t.itemCancels[itemKey]; ok && enqueueSeq <= seq && seq <= opSeq {
		return true
	}
	if groupID != ([16]byte{}) {
		if seq, ok := t.groupCancels[groupID]; ok && enqueueSeq <= seq {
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

func (t *trackerStore) itemCancelSeq(itemKey queue.ItemKey) (uint64, bool) {
	t.mu.Lock()
	seq, ok := t.itemCancels[itemKey]
	t.mu.Unlock()
	return seq, ok
}

func (t *trackerStore) isItemTombstoned(itemKey queue.ItemKey, enqueueSeq uint64) bool {
	t.mu.Lock()
	cSeq, cOK := t.itemCancels[itemKey]
	aEnt, aOK := t.coldAckTombstones[itemKey]
	t.mu.Unlock()
	return (cOK && enqueueSeq <= cSeq) || (aOK && enqueueSeq <= aEnt.enqueueSeq)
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
	cSeq, cOK := t.itemCancels[itemKey]
	aEnt, aOK := t.coldAckTombstones[itemKey]
	t.mu.Unlock()
	return (cOK && enqueueSeq <= cSeq && cSeq > opSeq) ||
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
