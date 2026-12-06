package queue

import (
	"encoding/binary"
	"fmt"
	"sync/atomic"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/statestore/coldqueue"
)

const (
	// Off-heap mmap slot layouts for fixed-slot tombstone tables:
	//   CanceledGroups:   [0:state][1..8:pad][8..24:groupID][24..32:cancelLSN][32..40:epoch] = 40B
	//   CanceledItems:    [0:state][1..8:pad][8..24:itemKey][24..32:cancelLSN][32..40:epoch] = 40B
	//   CanceledPointers: [0:state][1..8:pad][8..16:ptrHash][16..24:cancelLSN][24..32:epoch] = 32B
	tombGroupSlotSize = 40
	tombKey16SlotSize = 40
	tombU64SlotSize   = 32
	tombInitialSlots  = 512
	tombSlotEmpty     = uint8(0)
	tombSlotOccupied  = uint8(1)
	tombSlotDeleted   = uint8(2)
)

// GroupTombstone records a canceled GroupID for lazy cold skipping and replay.
type GroupTombstone struct {
	GroupID   [16]byte
	CancelLSN uint64
	Epoch     uint64
}

// ItemTombstone records a canceled 128-bit ItemKey.
type ItemTombstone struct {
	Key       ItemKey
	CancelLSN uint64
	Epoch     uint64
}

// U64Tombstone records a canceled PointerHash.
type U64Tombstone struct {
	Key       uint64
	CancelLSN uint64
	Epoch     uint64
}

// BulkCancelRule records a time-range cancellation scoped to GroupScope (Scope.L4).
type BulkCancelRule struct {
	GroupScope [16]byte
	StartMS    int64
	EndMS      int64
	CancelLSN  uint64
	Epoch      uint64
}

// offheapGroupTombTable is an off-heap mmap open-addressed table for CanceledGroups.
type offheapGroupTombTable struct {
	tbl      *mmapTable
	occupied int
	deleted  int
}

func newOffheapGroupTombTable(slots int) (*offheapGroupTombTable, error) {
	tbl, err := newMmapTable(slots, tombGroupSlotSize)
	if err != nil {
		return nil, err
	}
	return &offheapGroupTombTable{tbl: tbl}, nil
}

func (m *offheapGroupTombTable) maybeGrow() error {
	if (m.occupied+m.deleted)*100 < m.tbl.slots*65 {
		return nil
	}
	newSlots := m.tbl.slots * 2
	if m.occupied*100 < m.tbl.slots*30 {
		newSlots = m.tbl.slots
	}
	next, err := newMmapTable(newSlots, tombGroupSlotSize)
	if err != nil {
		return fmt.Errorf("statestore/queue: grow group tombstone table (%d slots): %w", newSlots, err)
	}
	old := m.tbl
	mask := uint64(newSlots - 1)
	for i := 0; i < old.slots; i++ {
		src := old.slot(i)
		if src[0] != tombSlotOccupied {
			continue
		}
		var gid [16]byte
		copy(gid[:], src[8:24])
		idx := int(xxhash.Sum64(gid[:]) & mask)
		for {
			dst := next.slot(idx)
			if dst[0] == tombSlotEmpty {
				copy(dst, src)
				break
			}
			idx = (idx + 1) & int(mask)
		}
	}
	m.tbl = next
	m.deleted = 0
	_ = old.close()
	return nil
}

func (m *offheapGroupTombTable) find(groupID [16]byte) (idx int, found bool) {
	mask := uint64(m.tbl.slots - 1)
	start := int(xxhash.Sum64(groupID[:]) & mask)
	firstTomb := -1
	for step := 0; step < m.tbl.slots; step++ {
		i := (start + step) & int(mask)
		sl := m.tbl.slot(i)
		switch sl[0] {
		case tombSlotEmpty:
			if firstTomb >= 0 {
				return firstTomb, false
			}
			return i, false
		case tombSlotDeleted:
			if firstTomb < 0 {
				firstTomb = i
			}
		case tombSlotOccupied:
			if string(sl[8:24]) == string(groupID[:]) {
				return i, true
			}
		}
	}
	if firstTomb >= 0 {
		return firstTomb, false
	}
	return -1, false
}

func (m *offheapGroupTombTable) Put(groupID [16]byte, cancelLSN, epoch uint64) (inserted bool, err error) {
	if err := m.maybeGrow(); err != nil {
		return false, err
	}
	idx, found := m.find(groupID)
	if idx < 0 {
		return false, fmt.Errorf("statestore/queue: group tombstone table full")
	}
	sl := m.tbl.slot(idx)
	if found {
		oldLSN := binary.LittleEndian.Uint64(sl[24:32])
		if cancelLSN > oldLSN {
			binary.LittleEndian.PutUint64(sl[24:32], cancelLSN)
		}
		oldEpoch := binary.LittleEndian.Uint64(sl[32:40])
		if epoch > oldEpoch {
			binary.LittleEndian.PutUint64(sl[32:40], epoch)
		}
		return false, nil
	}
	if sl[0] == tombSlotDeleted {
		m.deleted--
	}
	sl[0] = tombSlotOccupied
	copy(sl[8:24], groupID[:])
	binary.LittleEndian.PutUint64(sl[24:32], cancelLSN)
	binary.LittleEndian.PutUint64(sl[32:40], epoch)
	m.occupied++
	return true, nil
}

func (m *offheapGroupTombTable) Get(groupID [16]byte) (cancelLSN uint64, ok bool) {
	if m.occupied == 0 {
		return 0, false
	}
	idx, found := m.find(groupID)
	if !found {
		return 0, false
	}
	sl := m.tbl.slot(idx)
	return binary.LittleEndian.Uint64(sl[24:32]), true
}

func (m *offheapGroupTombTable) GC(safeLSN, minLiveBlockEpoch uint64) int {
	if m.occupied == 0 {
		return 0
	}
	removed := 0
	for i := 0; i < m.tbl.slots; i++ {
		sl := m.tbl.slot(i)
		if sl[0] != tombSlotOccupied {
			continue
		}
		cancelLSN := binary.LittleEndian.Uint64(sl[24:32])
		epoch := binary.LittleEndian.Uint64(sl[32:40])
		if cancelLSN < safeLSN && epoch < minLiveBlockEpoch {
			clear(sl)
			sl[0] = tombSlotDeleted
			m.occupied--
			m.deleted++
			removed++
		}
	}
	return removed
}

func (m *offheapGroupTombTable) Snapshot() []GroupTombstone {
	out := make([]GroupTombstone, 0, m.occupied)
	for i := 0; i < m.tbl.slots; i++ {
		sl := m.tbl.slot(i)
		if sl[0] != tombSlotOccupied {
			continue
		}
		var gt GroupTombstone
		copy(gt.GroupID[:], sl[8:24])
		gt.CancelLSN = binary.LittleEndian.Uint64(sl[24:32])
		gt.Epoch = binary.LittleEndian.Uint64(sl[32:40])
		out = append(out, gt)
	}
	return out
}

func (m *offheapGroupTombTable) Clear() {
	m.tbl.clearAll()
	m.occupied = 0
	m.deleted = 0
}

func (m *offheapGroupTombTable) Close() error {
	if m.tbl == nil {
		return nil
	}
	err := m.tbl.close()
	m.tbl = nil
	return err
}

// offheapKey16TombTable is an off-heap mmap open-addressed table for
// CanceledItems keyed by 128-bit ItemKey.
type offheapKey16TombTable struct {
	tbl      *mmapTable
	occupied int
	deleted  int
}

func newOffheapKey16TombTable(slots int) (*offheapKey16TombTable, error) {
	tbl, err := newMmapTable(slots, tombKey16SlotSize)
	if err != nil {
		return nil, err
	}
	return &offheapKey16TombTable{tbl: tbl}, nil
}

func (m *offheapKey16TombTable) maybeGrow() error {
	if (m.occupied+m.deleted)*100 < m.tbl.slots*65 {
		return nil
	}
	newSlots := m.tbl.slots * 2
	if m.occupied*100 < m.tbl.slots*30 {
		newSlots = m.tbl.slots
	}
	next, err := newMmapTable(newSlots, tombKey16SlotSize)
	if err != nil {
		return fmt.Errorf("statestore/queue: grow key16 tombstone table (%d slots): %w", newSlots, err)
	}
	old := m.tbl
	mask := uint64(newSlots - 1)
	for i := 0; i < old.slots; i++ {
		src := old.slot(i)
		if src[0] != tombSlotOccupied {
			continue
		}
		var k ItemKey
		copy(k[:], src[8:24])
		idx := int(k.Hash64() & mask)
		for {
			dst := next.slot(idx)
			if dst[0] == tombSlotEmpty {
				copy(dst, src)
				break
			}
			idx = (idx + 1) & int(mask)
		}
	}
	m.tbl = next
	m.deleted = 0
	_ = old.close()
	return nil
}

func (m *offheapKey16TombTable) find(key ItemKey) (idx int, found bool) {
	mask := uint64(m.tbl.slots - 1)
	start := int(key.Hash64() & mask)
	firstTomb := -1
	for step := 0; step < m.tbl.slots; step++ {
		i := (start + step) & int(mask)
		sl := m.tbl.slot(i)
		switch sl[0] {
		case tombSlotEmpty:
			if firstTomb >= 0 {
				return firstTomb, false
			}
			return i, false
		case tombSlotDeleted:
			if firstTomb < 0 {
				firstTomb = i
			}
		case tombSlotOccupied:
			if string(sl[8:24]) == string(key[:]) {
				return i, true
			}
		}
	}
	if firstTomb >= 0 {
		return firstTomb, false
	}
	return -1, false
}

func (m *offheapKey16TombTable) Put(key ItemKey, cancelLSN, epoch uint64) (inserted bool, err error) {
	if err := m.maybeGrow(); err != nil {
		return false, err
	}
	idx, found := m.find(key)
	if idx < 0 {
		return false, fmt.Errorf("statestore/queue: key16 tombstone table full")
	}
	sl := m.tbl.slot(idx)
	if found {
		oldLSN := binary.LittleEndian.Uint64(sl[24:32])
		if cancelLSN > oldLSN {
			binary.LittleEndian.PutUint64(sl[24:32], cancelLSN)
		}
		oldEpoch := binary.LittleEndian.Uint64(sl[32:40])
		if epoch > oldEpoch {
			binary.LittleEndian.PutUint64(sl[32:40], epoch)
		}
		return false, nil
	}
	if sl[0] == tombSlotDeleted {
		m.deleted--
	}
	sl[0] = tombSlotOccupied
	copy(sl[8:24], key[:])
	binary.LittleEndian.PutUint64(sl[24:32], cancelLSN)
	binary.LittleEndian.PutUint64(sl[32:40], epoch)
	m.occupied++
	return true, nil
}

func (m *offheapKey16TombTable) Get(key ItemKey) (cancelLSN uint64, ok bool) {
	if m.occupied == 0 {
		return 0, false
	}
	idx, found := m.find(key)
	if !found {
		return 0, false
	}
	sl := m.tbl.slot(idx)
	return binary.LittleEndian.Uint64(sl[24:32]), true
}

func (m *offheapKey16TombTable) GC(safeLSN, minLiveBlockEpoch uint64) int {
	if m.occupied == 0 {
		return 0
	}
	removed := 0
	for i := 0; i < m.tbl.slots; i++ {
		sl := m.tbl.slot(i)
		if sl[0] != tombSlotOccupied {
			continue
		}
		cancelLSN := binary.LittleEndian.Uint64(sl[24:32])
		epoch := binary.LittleEndian.Uint64(sl[32:40])
		if cancelLSN < safeLSN && epoch < minLiveBlockEpoch {
			clear(sl)
			sl[0] = tombSlotDeleted
			m.occupied--
			m.deleted++
			removed++
		}
	}
	return removed
}

func (m *offheapKey16TombTable) Snapshot() []ItemTombstone {
	out := make([]ItemTombstone, 0, m.occupied)
	for i := 0; i < m.tbl.slots; i++ {
		sl := m.tbl.slot(i)
		if sl[0] != tombSlotOccupied {
			continue
		}
		var it ItemTombstone
		copy(it.Key[:], sl[8:24])
		it.CancelLSN = binary.LittleEndian.Uint64(sl[24:32])
		it.Epoch = binary.LittleEndian.Uint64(sl[32:40])
		out = append(out, it)
	}
	return out
}

func (m *offheapKey16TombTable) Clear() {
	m.tbl.clearAll()
	m.occupied = 0
	m.deleted = 0
}

func (m *offheapKey16TombTable) Close() error {
	if m.tbl == nil {
		return nil
	}
	err := m.tbl.close()
	m.tbl = nil
	return err
}

// offheapU64TombTable is an off-heap mmap open-addressed table for
// CanceledPointers.
type offheapU64TombTable struct {
	tbl      *mmapTable
	occupied int
	deleted  int
}

func newOffheapU64TombTable(slots int) (*offheapU64TombTable, error) {
	tbl, err := newMmapTable(slots, tombU64SlotSize)
	if err != nil {
		return nil, err
	}
	return &offheapU64TombTable{tbl: tbl}, nil
}

func mixU64(k uint64) uint64 {
	k ^= k >> 33
	k *= 0xff51afd7ed558ccd
	k ^= k >> 33
	k *= 0xc4ceb9fe1a85ec53
	k ^= k >> 33
	return k
}

func (m *offheapU64TombTable) maybeGrow() error {
	if (m.occupied+m.deleted)*100 < m.tbl.slots*65 {
		return nil
	}
	newSlots := m.tbl.slots * 2
	if m.occupied*100 < m.tbl.slots*30 {
		newSlots = m.tbl.slots
	}
	next, err := newMmapTable(newSlots, tombU64SlotSize)
	if err != nil {
		return fmt.Errorf("statestore/queue: grow u64 tombstone table (%d slots): %w", newSlots, err)
	}
	old := m.tbl
	mask := uint64(newSlots - 1)
	for i := 0; i < old.slots; i++ {
		src := old.slot(i)
		if src[0] != tombSlotOccupied {
			continue
		}
		k := binary.LittleEndian.Uint64(src[8:16])
		idx := int(mixU64(k) & mask)
		for {
			dst := next.slot(idx)
			if dst[0] == tombSlotEmpty {
				copy(dst, src)
				break
			}
			idx = (idx + 1) & int(mask)
		}
	}
	m.tbl = next
	m.deleted = 0
	_ = old.close()
	return nil
}

func (m *offheapU64TombTable) find(key uint64) (idx int, found bool) {
	mask := uint64(m.tbl.slots - 1)
	start := int(mixU64(key) & mask)
	firstTomb := -1
	for step := 0; step < m.tbl.slots; step++ {
		i := (start + step) & int(mask)
		sl := m.tbl.slot(i)
		switch sl[0] {
		case tombSlotEmpty:
			if firstTomb >= 0 {
				return firstTomb, false
			}
			return i, false
		case tombSlotDeleted:
			if firstTomb < 0 {
				firstTomb = i
			}
		case tombSlotOccupied:
			if binary.LittleEndian.Uint64(sl[8:16]) == key {
				return i, true
			}
		}
	}
	if firstTomb >= 0 {
		return firstTomb, false
	}
	return -1, false
}

func (m *offheapU64TombTable) Put(key, cancelLSN, epoch uint64) (inserted bool, err error) {
	if err := m.maybeGrow(); err != nil {
		return false, err
	}
	idx, found := m.find(key)
	if idx < 0 {
		return false, fmt.Errorf("statestore/queue: u64 tombstone table full")
	}
	sl := m.tbl.slot(idx)
	if found {
		oldLSN := binary.LittleEndian.Uint64(sl[16:24])
		if cancelLSN > oldLSN {
			binary.LittleEndian.PutUint64(sl[16:24], cancelLSN)
		}
		oldEpoch := binary.LittleEndian.Uint64(sl[24:32])
		if epoch > oldEpoch {
			binary.LittleEndian.PutUint64(sl[24:32], epoch)
		}
		return false, nil
	}
	if sl[0] == tombSlotDeleted {
		m.deleted--
	}
	sl[0] = tombSlotOccupied
	binary.LittleEndian.PutUint64(sl[8:16], key)
	binary.LittleEndian.PutUint64(sl[16:24], cancelLSN)
	binary.LittleEndian.PutUint64(sl[24:32], epoch)
	m.occupied++
	return true, nil
}

func (m *offheapU64TombTable) Get(key uint64) (cancelLSN uint64, ok bool) {
	if m.occupied == 0 {
		return 0, false
	}
	idx, found := m.find(key)
	if !found {
		return 0, false
	}
	sl := m.tbl.slot(idx)
	return binary.LittleEndian.Uint64(sl[16:24]), true
}

func (m *offheapU64TombTable) GC(safeLSN, minLiveBlockEpoch uint64) int {
	if m.occupied == 0 {
		return 0
	}
	removed := 0
	for i := 0; i < m.tbl.slots; i++ {
		sl := m.tbl.slot(i)
		if sl[0] != tombSlotOccupied {
			continue
		}
		cancelLSN := binary.LittleEndian.Uint64(sl[16:24])
		epoch := binary.LittleEndian.Uint64(sl[24:32])
		if cancelLSN < safeLSN && epoch < minLiveBlockEpoch {
			clear(sl)
			sl[0] = tombSlotDeleted
			m.occupied--
			m.deleted++
			removed++
		}
	}
	return removed
}

func (m *offheapU64TombTable) Snapshot() []U64Tombstone {
	out := make([]U64Tombstone, 0, m.occupied)
	for i := 0; i < m.tbl.slots; i++ {
		sl := m.tbl.slot(i)
		if sl[0] != tombSlotOccupied {
			continue
		}
		out = append(out, U64Tombstone{
			Key:       binary.LittleEndian.Uint64(sl[8:16]),
			CancelLSN: binary.LittleEndian.Uint64(sl[16:24]),
			Epoch:     binary.LittleEndian.Uint64(sl[24:32]),
		})
	}
	return out
}

func (m *offheapU64TombTable) Clear() {
	m.tbl.clearAll()
	m.occupied = 0
	m.deleted = 0
}

func (m *offheapU64TombTable) Close() error {
	if m.tbl == nil {
		return nil
	}
	err := m.tbl.close()
	m.tbl = nil
	return err
}

// tombstoneStore contains all off-heap cancellation tables and BulkCancelRules.
// Mutating/reading methods must be called under Table.trackerMu (QueueTracker),
// except HasAny() which is a 0-ns lock-free atomic check.
type tombstoneStore struct {
	canceledCount atomic.Int64 // fast-path 0 ns skip when 0

	groups   *offheapGroupTombTable
	items    *offheapKey16TombTable
	pointers *offheapU64TombTable
	rules    []BulkCancelRule
	epochSeq uint64
}

func newTombstoneStore() (*tombstoneStore, error) {
	g, err := newOffheapGroupTombTable(tombInitialSlots)
	if err != nil {
		return nil, err
	}
	it, err := newOffheapKey16TombTable(tombInitialSlots)
	if err != nil {
		_ = g.Close()
		return nil, err
	}
	pt, err := newOffheapU64TombTable(tombInitialSlots)
	if err != nil {
		_ = g.Close()
		_ = it.Close()
		return nil, err
	}
	return &tombstoneStore{
		groups:   g,
		items:    it,
		pointers: pt,
	}, nil
}

// HasAny is a lock-free fast-path check; when false, callers skip tombstone
// lookups completely (~0 ns).
func (ts *tombstoneStore) HasAny() bool {
	return ts.canceledCount.Load() > 0
}

func (ts *tombstoneStore) recomputeCount() {
	total := int64(ts.groups.occupied + ts.items.occupied + ts.pointers.occupied + len(ts.rules))
	ts.canceledCount.Store(total)
}

func (ts *tombstoneStore) AddGroup(groupID [16]byte, cancelLSN uint64) error {
	nextEpoch := ts.epochSeq + 1
	inserted, err := ts.groups.Put(groupID, cancelLSN, nextEpoch)
	if err != nil {
		return err
	}
	ts.epochSeq = nextEpoch
	if inserted {
		ts.recomputeCount()
	}
	return nil
}

func (ts *tombstoneStore) AddItem(itemIDHash ItemKey, cancelLSN uint64) error {
	nextEpoch := ts.epochSeq + 1
	inserted, err := ts.items.Put(itemIDHash, cancelLSN, nextEpoch)
	if err != nil {
		return err
	}
	ts.epochSeq = nextEpoch
	if inserted {
		ts.recomputeCount()
	}
	return nil
}

func (ts *tombstoneStore) AddPointer(ptrHash coldqueue.PointerHash, cancelLSN uint64) error {
	nextEpoch := ts.epochSeq + 1
	inserted, err := ts.pointers.Put(uint64(ptrHash), cancelLSN, nextEpoch)
	if err != nil {
		return err
	}
	ts.epochSeq = nextEpoch
	if inserted {
		ts.recomputeCount()
	}
	return nil
}

func (ts *tombstoneStore) AddBulkRule(rule BulkCancelRule) {
	ts.epochSeq++
	if rule.Epoch == 0 {
		rule.Epoch = ts.epochSeq
	} else if rule.Epoch > ts.epochSeq {
		ts.epochSeq = rule.Epoch
	}
	ts.rules = append(ts.rules, rule)
	ts.recomputeCount()
}

// IsGroupCanceled reports whether groupID is currently tombstoned.
func (ts *tombstoneStore) IsGroupCanceled(groupID [16]byte) (uint64, bool) {
	return ts.groups.Get(groupID)
}

// IsItemCanceled reports whether itemIDHash is currently tombstoned.
func (ts *tombstoneStore) IsItemCanceled(itemIDHash ItemKey) (uint64, bool) {
	return ts.items.Get(itemIDHash)
}

// IsPointerCanceled reports whether ptrHash is currently tombstoned.
func (ts *tombstoneStore) IsPointerCanceled(ptrHash coldqueue.PointerHash) (uint64, bool) {
	return ts.pointers.Get(uint64(ptrHash))
}

// IsColdItemCanceled checks all tombstone tables and BulkCancelRules for an
// item popped from ColdQueueStore.
func (ts *tombstoneStore) IsColdItemCanceled(groupScope [16]byte, ptrHash coldqueue.PointerHash, groupID [16]byte, itemIDHash ItemKey, enqueueLSN uint64) bool {
	if cLSN, ok := ts.groups.Get(groupID); ok && enqueueLSN <= cLSN {
		return true
	}
	if cLSN, ok := ts.items.Get(itemIDHash); ok && enqueueLSN <= cLSN {
		return true
	}
	if cLSN, ok := ts.pointers.Get(uint64(ptrHash)); ok && enqueueLSN <= cLSN {
		return true
	}
	if len(ts.rules) > 0 {
		tsMS := coldqueue.GroupTimestampMS(groupID)
		for i := range ts.rules {
			r := &ts.rules[i]
			if r.GroupScope == groupScope && enqueueLSN <= r.CancelLSN && tsMS >= r.StartMS && tsMS <= r.EndMS {
				return true
			}
		}
	}
	return false
}

// GC removes tombstones and BulkCancelRules that are strictly older than all
// live cold blocks, retained WAL segments, and active catchup snapshots.
func (ts *tombstoneStore) GC(minLiveBlockEpoch, walOldestRetainedLSN, minCatchupSnapLSN uint64) int {
	safeLSN := walOldestRetainedLSN
	if minCatchupSnapLSN > 0 && (safeLSN == 0 || minCatchupSnapLSN < safeLSN) {
		safeLSN = minCatchupSnapLSN
	}
	if safeLSN == 0 || minLiveBlockEpoch == 0 {
		return 0
	}
	removed := ts.groups.GC(safeLSN, minLiveBlockEpoch)
	removed += ts.items.GC(safeLSN, minLiveBlockEpoch)
	removed += ts.pointers.GC(safeLSN, minLiveBlockEpoch)

	if len(ts.rules) > 0 {
		n := 0
		for i := range ts.rules {
			r := ts.rules[i]
			if r.CancelLSN < safeLSN && r.Epoch < minLiveBlockEpoch {
				removed++
			} else {
				ts.rules[n] = r
				n++
			}
		}
		ts.rules = ts.rules[:n]
	}
	ts.recomputeCount()
	return removed
}

func (ts *tombstoneStore) Clear() {
	ts.groups.Clear()
	ts.items.Clear()
	ts.pointers.Clear()
	ts.rules = ts.rules[:0]
	ts.epochSeq = 0
	ts.canceledCount.Store(0)
}

func (ts *tombstoneStore) Close() error {
	e1 := ts.groups.Close()
	e2 := ts.items.Close()
	e3 := ts.pointers.Close()
	if e1 != nil {
		return e1
	}
	if e2 != nil {
		return e2
	}
	return e3
}
