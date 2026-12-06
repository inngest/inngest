package queue

import (
	"encoding/binary"
	"fmt"
	"math"
	"sync/atomic"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/internal/lockrank"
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

// Key16LSN records an ItemKey -> maxDeadLSN entry in coldSuperseded.
type Key16LSN struct {
	Key ItemKey
	LSN uint64
}

// tombstoneSnapshot captures a point-in-time copy of all tombstone tables,
// bulk cancel rules, and superseded-item LSN watermarks for checkpointing.
type tombstoneSnapshot struct {
	EpochSeq   uint64
	Groups     []GroupTombstone
	Items      []ItemTombstone
	Pointers   []U64Tombstone
	Rules      []BulkCancelRule
	Superseded []Key16LSN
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
	if m.tbl == nil {
		return ErrClosed
	}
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
	if m.tbl == nil {
		return -1, false
	}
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
	if m.tbl == nil {
		return false, ErrClosed
	}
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
	if m.tbl == nil || m.occupied == 0 {
		return 0, false
	}
	idx, found := m.find(groupID)
	if !found {
		return 0, false
	}
	sl := m.tbl.slot(idx)
	return binary.LittleEndian.Uint64(sl[24:32]), true
}

func (m *offheapGroupTombTable) GC(safeLSN uint64) int {
	if m.tbl == nil || m.occupied == 0 || safeLSN == 0 {
		return 0
	}
	removed := 0
	for i := 0; i < m.tbl.slots; i++ {
		sl := m.tbl.slot(i)
		if sl[0] != tombSlotOccupied {
			continue
		}
		cancelLSN := binary.LittleEndian.Uint64(sl[24:32])
		if cancelLSN < safeLSN {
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
	if m.tbl == nil || m.occupied == 0 {
		return nil
	}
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
	if m.tbl != nil {
		m.tbl.clearAll()
	}
	m.occupied = 0
	m.deleted = 0
}

func (m *offheapGroupTombTable) Close() error {
	if m.tbl == nil {
		return nil
	}
	err := m.tbl.close()
	m.tbl = nil
	m.occupied = 0
	m.deleted = 0
	return err
}

// offheapKey16TombTable is an off-heap mmap open-addressed table for
// CanceledItems and coldSuperseded keyed by 128-bit ItemKey.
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
	if m.tbl == nil {
		return ErrClosed
	}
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
	if m.tbl == nil {
		return -1, false
	}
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
	if m.tbl == nil {
		return false, ErrClosed
	}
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
	if m.tbl == nil || m.occupied == 0 {
		return 0, false
	}
	idx, found := m.find(key)
	if !found {
		return 0, false
	}
	sl := m.tbl.slot(idx)
	return binary.LittleEndian.Uint64(sl[24:32]), true
}

func (m *offheapKey16TombTable) GetWithMeta(key ItemKey) (cancelLSN, meta uint64, ok bool) {
	if m.tbl == nil || m.occupied == 0 {
		return 0, 0, false
	}
	idx, found := m.find(key)
	if !found {
		return 0, 0, false
	}
	sl := m.tbl.slot(idx)
	return binary.LittleEndian.Uint64(sl[24:32]), binary.LittleEndian.Uint64(sl[32:40]), true
}

func (m *offheapKey16TombTable) GC(safeLSN uint64) int {
	if m.tbl == nil || m.occupied == 0 || safeLSN == 0 {
		return 0
	}
	removed := 0
	for i := 0; i < m.tbl.slots; i++ {
		sl := m.tbl.slot(i)
		if sl[0] != tombSlotOccupied {
			continue
		}
		cancelLSN := binary.LittleEndian.Uint64(sl[24:32])
		if cancelLSN < safeLSN {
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
	if m.tbl == nil || m.occupied == 0 {
		return nil
	}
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

func (m *offheapKey16TombTable) SnapshotKey16LSN() []Key16LSN {
	if m.tbl == nil || m.occupied == 0 {
		return nil
	}
	out := make([]Key16LSN, 0, m.occupied)
	for i := 0; i < m.tbl.slots; i++ {
		sl := m.tbl.slot(i)
		if sl[0] != tombSlotOccupied {
			continue
		}
		var e Key16LSN
		copy(e.Key[:], sl[8:24])
		e.LSN = binary.LittleEndian.Uint64(sl[24:32])
		out = append(out, e)
	}
	return out
}

func (m *offheapKey16TombTable) Clear() {
	if m.tbl != nil {
		m.tbl.clearAll()
	}
	m.occupied = 0
	m.deleted = 0
}

func (m *offheapKey16TombTable) Close() error {
	if m.tbl == nil {
		return nil
	}
	err := m.tbl.close()
	m.tbl = nil
	m.occupied = 0
	m.deleted = 0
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
	if m.tbl == nil {
		return ErrClosed
	}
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
	if m.tbl == nil {
		return -1, false
	}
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
	if m.tbl == nil {
		return false, ErrClosed
	}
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
	if m.tbl == nil || m.occupied == 0 {
		return 0, false
	}
	idx, found := m.find(key)
	if !found {
		return 0, false
	}
	sl := m.tbl.slot(idx)
	return binary.LittleEndian.Uint64(sl[16:24]), true
}

func (m *offheapU64TombTable) GC(safeLSN uint64) int {
	if m.tbl == nil || m.occupied == 0 || safeLSN == 0 {
		return 0
	}
	removed := 0
	for i := 0; i < m.tbl.slots; i++ {
		sl := m.tbl.slot(i)
		if sl[0] != tombSlotOccupied {
			continue
		}
		cancelLSN := binary.LittleEndian.Uint64(sl[16:24])
		if cancelLSN < safeLSN {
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
	if m.tbl == nil || m.occupied == 0 {
		return nil
	}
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
	if m.tbl != nil {
		m.tbl.clearAll()
	}
	m.occupied = 0
	m.deleted = 0
}

func (m *offheapU64TombTable) Close() error {
	if m.tbl == nil {
		return nil
	}
	err := m.tbl.close()
	m.tbl = nil
	m.occupied = 0
	m.deleted = 0
	return err
}

// tombstoneStore contains all off-heap cancellation tables, BulkCancelRules,
// and coldSuperseded watermarks. All methods are self-synchronized via the
// strict leaf lock mu (QueueTombLeaf), readable safely from coldqueue
// callbacks without acquiring Table.trackerMu. HasAny() and MaxDeadLSN() are
// lock-free atomic reads.
type tombstoneStore struct {
	mu            lockrank.RWMutex[lockrank.QueueTombLeaf]
	canceledCount atomic.Int64  // fast-path 0 ns skip when 0
	maxDeadLSN    atomic.Uint64 // monotonic highest cancel/superseded LSN

	groups     *offheapGroupTombTable
	items      *offheapKey16TombTable
	pointers   *offheapU64TombTable
	superseded *offheapKey16TombTable // ItemKey -> maxDeadLSN
	rules      []BulkCancelRule
	epochSeq   uint64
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
	sup, err := newOffheapKey16TombTable(tombInitialSlots)
	if err != nil {
		_ = g.Close()
		_ = it.Close()
		_ = pt.Close()
		return nil, err
	}
	return &tombstoneStore{
		groups:     g,
		items:      it,
		pointers:   pt,
		superseded: sup,
	}, nil
}

// HasAny is a lock-free fast-path check; when false, callers skip tombstone
// and superseded lookups completely (~0 ns).
func (ts *tombstoneStore) HasAny() bool {
	return ts.canceledCount.Load() > 0
}

// MaxDeadLSN returns the highest LSN recorded across all tombstones, bulk
// cancel rules, and superseded entries since the last Clear/Restore.
func (ts *tombstoneStore) MaxDeadLSN() uint64 {
	return ts.maxDeadLSN.Load()
}

func (ts *tombstoneStore) raiseMaxDeadLSN(lsn uint64) {
	for {
		cur := ts.maxDeadLSN.Load()
		if lsn <= cur {
			return
		}
		if ts.maxDeadLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (ts *tombstoneStore) recomputeCount() {
	total := int64(ts.groups.occupied + ts.items.occupied + ts.pointers.occupied + len(ts.rules) + ts.superseded.occupied)
	ts.canceledCount.Store(total)
}

func (ts *tombstoneStore) AddGroup(groupID [16]byte, cancelLSN uint64) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	nextEpoch := ts.epochSeq + 1
	inserted, err := ts.groups.Put(groupID, cancelLSN, nextEpoch)
	if err != nil {
		return err
	}
	ts.epochSeq = nextEpoch
	ts.raiseMaxDeadLSN(cancelLSN)
	if inserted {
		ts.recomputeCount()
	}
	return nil
}

func (ts *tombstoneStore) AddItem(itemIDHash ItemKey, cancelLSN uint64) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	nextEpoch := ts.epochSeq + 1
	inserted, err := ts.items.Put(itemIDHash, cancelLSN, nextEpoch)
	if err != nil {
		return err
	}
	ts.epochSeq = nextEpoch
	ts.raiseMaxDeadLSN(cancelLSN)
	if inserted {
		ts.recomputeCount()
	}
	return nil
}

func (ts *tombstoneStore) AddPointer(ptrHash coldqueue.PointerHash, cancelLSN uint64) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	nextEpoch := ts.epochSeq + 1
	inserted, err := ts.pointers.Put(uint64(ptrHash), cancelLSN, nextEpoch)
	if err != nil {
		return err
	}
	ts.epochSeq = nextEpoch
	ts.raiseMaxDeadLSN(cancelLSN)
	if inserted {
		ts.recomputeCount()
	}
	return nil
}

func (ts *tombstoneStore) AddBulkRule(rule BulkCancelRule) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.groups.tbl == nil {
		return
	}
	ts.epochSeq++
	if rule.Epoch == 0 {
		rule.Epoch = ts.epochSeq
	} else if rule.Epoch > ts.epochSeq {
		ts.epochSeq = rule.Epoch
	}
	ts.rules = append(ts.rules, rule)
	ts.raiseMaxDeadLSN(rule.CancelLSN)
	ts.recomputeCount()
}

// AddSuperseded records that any cold copy of itemKey with effectiveMutLSN <=
// maxDeadLSN is stale and must be ignored/dropped. A maxDeadLSN of 0 is a no-op
// because no live item has EnqueueLSN == 0.
func (ts *tombstoneStore) AddSuperseded(itemKey ItemKey, maxDeadLSN uint64) error {
	return ts.AddSupersededAt(itemKey, maxDeadLSN, maxDeadLSN)
}

// AddSupersededAt records that any cold copy of itemKey with effectiveMutLSN <=
// maxDeadLSN is stale as of WAL commit commitLSN. Storing commitLSN in the slot's
// metadata field allows IsColdItemDeadUpTo to ignore unpersisted mutations (such
// as AddSupersededAt(k, lsn-1, lsn) when persistedCommitLSN == lsn-1).
func (ts *tombstoneStore) AddSupersededAt(itemKey ItemKey, maxDeadLSN, commitLSN uint64) error {
	if maxDeadLSN == 0 {
		return nil
	}
	if commitLSN < maxDeadLSN {
		commitLSN = maxDeadLSN
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	inserted, err := ts.superseded.Put(itemKey, maxDeadLSN, commitLSN)
	if err != nil {
		return err
	}
	ts.raiseMaxDeadLSN(commitLSN)
	if inserted {
		ts.recomputeCount()
	}
	return nil
}

// IsGroupCanceled reports whether groupID is currently tombstoned.
func (ts *tombstoneStore) IsGroupCanceled(groupID [16]byte) (uint64, bool) {
	if !ts.HasAny() {
		return 0, false
	}
	ts.mu.RLock()
	lsn, ok := ts.groups.Get(groupID)
	ts.mu.RUnlock()
	return lsn, ok
}

// IsItemCanceled reports whether itemIDHash is currently tombstoned.
func (ts *tombstoneStore) IsItemCanceled(itemIDHash ItemKey) (uint64, bool) {
	if !ts.HasAny() {
		return 0, false
	}
	ts.mu.RLock()
	lsn, ok := ts.items.Get(itemIDHash)
	ts.mu.RUnlock()
	return lsn, ok
}

// IsPointerCanceled reports whether ptrHash is currently tombstoned.
func (ts *tombstoneStore) IsPointerCanceled(ptrHash coldqueue.PointerHash) (uint64, bool) {
	if !ts.HasAny() {
		return 0, false
	}
	ts.mu.RLock()
	lsn, ok := ts.pointers.Get(uint64(ptrHash))
	ts.mu.RUnlock()
	return lsn, ok
}

// IsSuperseded reports whether an item copy with effectiveMutLSN has been
// superseded by a newer mutation or deletion.
func (ts *tombstoneStore) IsSuperseded(itemKey ItemKey, effectiveMutLSN uint64) bool {
	if !ts.HasAny() {
		return false
	}
	ts.mu.RLock()
	sLSN, ok := ts.superseded.Get(itemKey)
	ts.mu.RUnlock()
	return ok && effectiveMutLSN <= sLSN
}

func (ts *tombstoneStore) isColdItemCanceledLocked(groupScope [16]byte, ptrHash coldqueue.PointerHash, groupID [16]byte, itemIDHash ItemKey, enqueueLSN uint64) bool {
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

// IsColdItemCanceled checks all tombstone tables and BulkCancelRules for an
// item popped from ColdQueueStore.
func (ts *tombstoneStore) IsColdItemCanceled(groupScope [16]byte, ptrHash coldqueue.PointerHash, groupID [16]byte, itemIDHash ItemKey, enqueueLSN uint64) bool {
	if !ts.HasAny() {
		return false
	}
	ts.mu.RLock()
	dead := ts.isColdItemCanceledLocked(groupScope, ptrHash, groupID, itemIDHash, enqueueLSN)
	ts.mu.RUnlock()
	return dead
}

// IsColdItemDead checks both cancellation tombstones/rules (against enqueueLSN)
// and superseded watermarks (against effectiveMutLSN) in a single RLock.
func (ts *tombstoneStore) IsColdItemDead(groupScope [16]byte, ptrHash coldqueue.PointerHash, groupID [16]byte, itemKey ItemKey, enqueueLSN, effectiveMutLSN uint64) bool {
	if !ts.HasAny() {
		return false
	}
	ts.mu.RLock()
	dead := ts.isColdItemCanceledLocked(groupScope, ptrHash, groupID, itemKey, enqueueLSN)
	if !dead {
		if sLSN, ok := ts.superseded.Get(itemKey); ok && effectiveMutLSN <= sLSN {
			dead = true
		}
	}
	ts.mu.RUnlock()
	return dead
}

// IsColdItemDeadUpTo checks both cancellation tombstones/rules (against
// enqueueLSN) and superseded watermarks (against effectiveMutLSN), considering
// ONLY entries committed at LSN <= maxTombLSN. Cold maintenance paths pass
// persistedCommitLSN so unpersisted commits never cause premature physical
// deletion from ColdQueueStore.
func (ts *tombstoneStore) IsColdItemDeadUpTo(groupScope [16]byte, ptrHash coldqueue.PointerHash, groupID [16]byte, itemKey ItemKey, enqueueLSN, effectiveMutLSN, maxTombLSN uint64) bool {
	if maxTombLSN == 0 || !ts.HasAny() {
		return false
	}
	ts.mu.RLock()
	dead := false
	if cLSN, ok := ts.groups.Get(groupID); ok && cLSN <= maxTombLSN && enqueueLSN <= cLSN {
		dead = true
	}
	if !dead {
		if cLSN, ok := ts.items.Get(itemKey); ok && cLSN <= maxTombLSN && enqueueLSN <= cLSN {
			dead = true
		}
	}
	if !dead {
		if cLSN, ok := ts.pointers.Get(uint64(ptrHash)); ok && cLSN <= maxTombLSN && enqueueLSN <= cLSN {
			dead = true
		}
	}
	if !dead && len(ts.rules) > 0 {
		tsMS := coldqueue.GroupTimestampMS(groupID)
		for i := range ts.rules {
			r := &ts.rules[i]
			if r.GroupScope == groupScope && r.CancelLSN <= maxTombLSN && enqueueLSN <= r.CancelLSN && tsMS >= r.StartMS && tsMS <= r.EndMS {
				dead = true
				break
			}
		}
	}
	if !dead {
		if sLSN, commitLSN, ok := ts.superseded.GetWithMeta(itemKey); ok {
			effCommit := max(sLSN, commitLSN)
			if effCommit <= maxTombLSN && effectiveMutLSN <= sLSN {
				dead = true
			}
		}
	}
	ts.mu.RUnlock()
	return dead
}

// Snapshot returns a deep copy of all tombstone tables, bulk rules, and
// superseded watermarks under a single RLock.
func (ts *tombstoneStore) Snapshot() tombstoneSnapshot {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	var rules []BulkCancelRule
	if len(ts.rules) > 0 {
		rules = make([]BulkCancelRule, len(ts.rules))
		copy(rules, ts.rules)
	}
	return tombstoneSnapshot{
		EpochSeq:   ts.epochSeq,
		Groups:     ts.groups.Snapshot(),
		Items:      ts.items.Snapshot(),
		Pointers:   ts.pointers.Snapshot(),
		Rules:      rules,
		Superseded: ts.superseded.SnapshotKey16LSN(),
	}
}

// Restore clears existing state and populates all tombstone tables, bulk rules,
// and superseded watermarks from snap.
func (ts *tombstoneStore) Restore(snap tombstoneSnapshot) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.clearLocked()
	for _, gt := range snap.Groups {
		if _, err := ts.groups.Put(gt.GroupID, gt.CancelLSN, gt.Epoch); err != nil {
			ts.clearLocked()
			return err
		}
		ts.raiseMaxDeadLSN(gt.CancelLSN)
	}
	for _, it := range snap.Items {
		if _, err := ts.items.Put(it.Key, it.CancelLSN, it.Epoch); err != nil {
			ts.clearLocked()
			return err
		}
		ts.raiseMaxDeadLSN(it.CancelLSN)
	}
	for _, pt := range snap.Pointers {
		if _, err := ts.pointers.Put(pt.Key, pt.CancelLSN, pt.Epoch); err != nil {
			ts.clearLocked()
			return err
		}
		ts.raiseMaxDeadLSN(pt.CancelLSN)
	}
	if len(snap.Rules) > 0 {
		ts.rules = append(ts.rules[:0], snap.Rules...)
		for i := range ts.rules {
			ts.raiseMaxDeadLSN(ts.rules[i].CancelLSN)
		}
	}
	for _, s := range snap.Superseded {
		if s.LSN == 0 {
			continue
		}
		if _, err := ts.superseded.Put(s.Key, s.LSN, 0); err != nil {
			ts.clearLocked()
			return err
		}
		ts.raiseMaxDeadLSN(s.LSN)
	}
	ts.epochSeq = snap.EpochSeq
	ts.recomputeCount()
	return nil
}

// Counts returns the current occupied entry count for each tombstone table,
// bulk rules, and superseded watermarks.
func (ts *tombstoneStore) Counts() (groups, items, pointers, rules, superseded int64) {
	ts.mu.RLock()
	groups = int64(ts.groups.occupied)
	items = int64(ts.items.occupied)
	pointers = int64(ts.pointers.occupied)
	rules = int64(len(ts.rules))
	superseded = int64(ts.superseded.occupied)
	ts.mu.RUnlock()
	return
}

// GC removes tombstones, BulkCancelRules, and superseded entries strictly older
// than the minimum non-zero LSN bound across live cold segments, retained WAL
// segments, and active catchup snapshots.
func (ts *tombstoneStore) GC(minLiveColdSegLSN, walOldestRetainedLSN, minCatchupSnapLSN uint64) int {
	return ts.GCWithBounds(minLiveColdSegLSN, walOldestRetainedLSN, minCatchupSnapLSN, 0)
}

// GCWithBounds performs LSN-based tombstone GC with an optional tighter bound
// maxPointerRuleSafeLSN for pointer tombstones and BulkCancelRules. When
// maxPointerRuleSafeLSN == math.MaxUint64, pointer tombstones and bulk rules
// are preserved (e.g. while unscrubbed cold drops still depend on them).
func (ts *tombstoneStore) GCWithBounds(minLiveColdSegLSN, walOldestRetainedLSN, minCatchupSnapLSN, maxPointerRuleSafeLSN uint64) int {
	ts.mu.Lock()
	defer ts.mu.Unlock()

	// walOldestRetainedLSN is required so tombstones are never dropped while WAL
	// records that could still be replayed (or canceled groups that haven't been
	// reclaimed past) remain active. When minLiveColdSegLSN == 0 (cold store is
	// completely empty), safeLSN is bounded by walOldestRetainedLSN and
	// minCatchupSnapLSN.
	if walOldestRetainedLSN == 0 {
		return 0
	}
	safeLSN := walOldestRetainedLSN
	if minCatchupSnapLSN > 0 && minCatchupSnapLSN < safeLSN {
		safeLSN = minCatchupSnapLSN
	}
	if minLiveColdSegLSN > 0 && minLiveColdSegLSN < safeLSN {
		safeLSN = minLiveColdSegLSN
	}
	if safeLSN == 0 {
		return 0
	}

	removed := ts.groups.GC(safeLSN)
	removed += ts.items.GC(safeLSN)
	removed += ts.superseded.GC(safeLSN)

	if maxPointerRuleSafeLSN != math.MaxUint64 {
		prSafe := safeLSN
		if maxPointerRuleSafeLSN > 0 && maxPointerRuleSafeLSN < prSafe {
			prSafe = maxPointerRuleSafeLSN
		}
		removed += ts.pointers.GC(prSafe)
		if len(ts.rules) > 0 {
			n := 0
			for i := range ts.rules {
				r := ts.rules[i]
				if r.CancelLSN < prSafe {
					removed++
				} else {
					ts.rules[n] = r
					n++
				}
			}
			ts.rules = ts.rules[:n]
		}
	}

	ts.recomputeCount()
	return removed
}

func (ts *tombstoneStore) clearLocked() {
	ts.groups.Clear()
	ts.items.Clear()
	ts.pointers.Clear()
	ts.superseded.Clear()
	ts.rules = ts.rules[:0]
	ts.epochSeq = 0
	ts.maxDeadLSN.Store(0)
	ts.canceledCount.Store(0)
}

func (ts *tombstoneStore) Clear() {
	ts.mu.Lock()
	ts.clearLocked()
	ts.mu.Unlock()
}

func (ts *tombstoneStore) Close() error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.rules = nil
	ts.canceledCount.Store(0)
	e1 := ts.groups.Close()
	e2 := ts.items.Close()
	e3 := ts.pointers.Close()
	e4 := ts.superseded.Close()
	if e1 != nil {
		return e1
	}
	if e2 != nil {
		return e2
	}
	if e3 != nil {
		return e3
	}
	return e4
}
