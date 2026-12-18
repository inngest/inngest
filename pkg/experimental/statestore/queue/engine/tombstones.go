package engine

import (
	"encoding/binary"
	"fmt"
	"math"
	"sync/atomic"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/zeebo/xxh3"
)

const (
	// Off-heap mmap slot layouts for fixed-slot tombstone tables:
	//   CanceledGroups:   [0:state][1..8:pad][8..24:groupID][24..32:cancelLSN][32..40:epoch] = 40B
	//   CanceledItems:    [0:state][1..8:pad][8..24:itemKey][24..32:cancelLSN][32..40:epoch] = 40B
	//   CanceledPointers: [0:state][1..8:pad][8..24:ptrHash][24..32:cancelLSN][32..40:epoch] = 40B
	tombGroupSlotSize = 40
	tombKey16SlotSize = 40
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
	Key       queue.ItemKey
	CancelLSN uint64
	Epoch     uint64
}

// PointerTombstone records a canceled 128-bit PointerHash.
type PointerTombstone struct {
	Key       coldqueue.PointerHash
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
	Key queue.ItemKey
	LSN uint64
}

// tombstoneSnapshot captures a point-in-time copy of all tombstone tables,
// bulk cancel rules, and superseded-item LSN watermarks for checkpointing.
type tombstoneSnapshot struct {
	EpochSeq   uint64
	Groups     []GroupTombstone
	Items      []ItemTombstone
	Pointers   []PointerTombstone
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
		return queue.ErrClosed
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
		return false, queue.ErrClosed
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
// CanceledItems, CanceledPointers, and coldSuperseded keyed by 16-byte hashes.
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

func (m *offheapKey16TombTable) rehash(newSlots int) error {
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
		idx := int(xxh3.Hash(src[8:24]) & mask)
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

func (m *offheapKey16TombTable) maybeGrow() error {
	if m.tbl == nil {
		return queue.ErrClosed
	}
	if (m.occupied+m.deleted)*100 < m.tbl.slots*65 {
		return nil
	}
	newSlots := m.tbl.slots * 2
	if m.occupied*100 < m.tbl.slots*30 {
		newSlots = m.tbl.slots
	}
	return m.rehash(newSlots)
}

func (m *offheapKey16TombTable) EnsureCapacity(extra int) error {
	if m.tbl == nil {
		return queue.ErrClosed
	}
	if extra <= 0 {
		return nil
	}
	for (m.occupied+m.deleted+extra)*100 >= m.tbl.slots*65 {
		newSlots := m.tbl.slots * 2
		if (m.occupied+extra)*100 < m.tbl.slots*30 {
			newSlots = m.tbl.slots
		}
		if err := m.rehash(newSlots); err != nil {
			return err
		}
	}
	return nil
}

func (m *offheapKey16TombTable) find(key [16]byte) (idx int, found bool) {
	if m.tbl == nil {
		return -1, false
	}
	mask := uint64(m.tbl.slots - 1)
	start := int(xxh3.Hash(key[:]) & mask)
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

func (m *offheapKey16TombTable) Put(key [16]byte, cancelLSN, epoch uint64) (inserted bool, err error) {
	if m.tbl == nil {
		return false, queue.ErrClosed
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

func (m *offheapKey16TombTable) Get(key [16]byte) (cancelLSN uint64, ok bool) {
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

func (m *offheapKey16TombTable) GetWithMeta(key [16]byte) (cancelLSN, meta uint64, ok bool) {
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

func (m *offheapKey16TombTable) Delete(key [16]byte) bool {
	if m.tbl == nil || m.occupied == 0 {
		return false
	}
	idx, found := m.find(key)
	if !found {
		return false
	}
	sl := m.tbl.slot(idx)
	clear(sl)
	sl[0] = tombSlotDeleted
	m.occupied--
	m.deleted++
	return true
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

// GCByEffectiveCommitLSN purges superseded entries only when max(maxDeadLSN,
// commitLSN) < safeLSN, matching IsColdItemDeadUpTo's effCommit predicate so a
// claim/mutate entry recorded via AddSupersededAt(k, lsn-1, lsn) is never GC'd
// before trimming at safeTrimLSN >= lsn has observed it.
func (m *offheapKey16TombTable) GCByEffectiveCommitLSN(safeLSN uint64) int {
	if m.tbl == nil || m.occupied == 0 || safeLSN == 0 {
		return 0
	}
	removed := 0
	for i := 0; i < m.tbl.slots; i++ {
		sl := m.tbl.slot(i)
		if sl[0] != tombSlotOccupied {
			continue
		}
		maxDeadLSN := binary.LittleEndian.Uint64(sl[24:32])
		commitLSN := binary.LittleEndian.Uint64(sl[32:40])
		if max(maxDeadLSN, commitLSN) < safeLSN {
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

func (m *offheapKey16TombTable) SnapshotPointers() []PointerTombstone {
	if m.tbl == nil || m.occupied == 0 {
		return nil
	}
	out := make([]PointerTombstone, 0, m.occupied)
	for i := 0; i < m.tbl.slots; i++ {
		sl := m.tbl.slot(i)
		if sl[0] != tombSlotOccupied {
			continue
		}
		var pt PointerTombstone
		copy(pt.Key[:], sl[8:24])
		pt.CancelLSN = binary.LittleEndian.Uint64(sl[24:32])
		pt.Epoch = binary.LittleEndian.Uint64(sl[32:40])
		out = append(out, pt)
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

// tombstoneStore contains all off-heap cancellation tables, BulkCancelRules,
// and coldSuperseded watermarks. All methods are self-synchronized via the
// strict leaf lock mu (QueueTombLeaf), readable safely from coldqueue
// callbacks without acquiring Table.trackerMu. HasAny() and MaxDeadLSN() are
// lock-free atomic reads.
type tombstoneStore struct {
	mu            lockrank.RWMutex[lockrank.QueueTombLeaf]
	canceledCount atomic.Int64  // fast-path 0 ns skip when 0
	maxDeadLSN    atomic.Uint64 // monotonic highest cancel/superseded LSN
	cancelEpoch   atomic.Uint64 // monotonic bump on every cancel tombstone write/restore/clear

	groups     *offheapGroupTombTable
	items      *offheapKey16TombTable
	pointers   *offheapKey16TombTable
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
	pt, err := newOffheapKey16TombTable(tombInitialSlots)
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
	ts := &tombstoneStore{
		groups:     g,
		items:      it,
		pointers:   pt,
		superseded: sup,
	}
	ts.cancelEpoch.Store(1)
	return ts, nil
}

// CancelEpoch returns a monotonic counter bumped whenever a cancel tombstone
// is written, restored, or cleared. Callers must sample CancelEpoch() BEFORE
// reading tombstones in pre-checks so any concurrent cancel invalidates the sample.
func (ts *tombstoneStore) CancelEpoch() uint64 {
	return ts.cancelEpoch.Load()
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
	ts.cancelEpoch.Add(1)
	return nil
}

func (ts *tombstoneStore) AddItem(itemIDHash queue.ItemKey, cancelLSN uint64) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	nextEpoch := ts.epochSeq + 1
	inserted, err := ts.items.Put([16]byte(itemIDHash), cancelLSN, nextEpoch)
	if err != nil {
		return err
	}
	ts.epochSeq = nextEpoch
	ts.raiseMaxDeadLSN(cancelLSN)
	if inserted {
		ts.recomputeCount()
	}
	ts.cancelEpoch.Add(1)
	return nil
}

// EnsurePointerCapacity pre-grows the pointer tombstone table so at least extra
// new pointer tombstones can be inserted without failing.
func (ts *tombstoneStore) EnsurePointerCapacity(extra int) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.pointers.EnsureCapacity(extra)
}

func (ts *tombstoneStore) AddPointer(ptrHash coldqueue.PointerHash, cancelLSN uint64) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	nextEpoch := ts.epochSeq + 1
	inserted, err := ts.pointers.Put([16]byte(ptrHash), cancelLSN, nextEpoch)
	if err != nil {
		return err
	}
	ts.epochSeq = nextEpoch
	ts.raiseMaxDeadLSN(cancelLSN)
	if inserted {
		ts.recomputeCount()
	}
	ts.cancelEpoch.Add(1)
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
	ts.cancelEpoch.Add(1)
}

// AddSuperseded records that any cold copy of itemKey with effectiveMutLSN <=
// maxDeadLSN is stale and must be ignored/dropped. A maxDeadLSN of 0 is a no-op
// because no live item has EnqueueLSN == 0.
func (ts *tombstoneStore) AddSuperseded(itemKey queue.ItemKey, maxDeadLSN uint64) error {
	return ts.AddSupersededAt(itemKey, maxDeadLSN, maxDeadLSN)
}

// AddSupersededAt records that any cold copy of itemKey with effectiveMutLSN <=
// maxDeadLSN is stale as of WAL commit commitLSN. Storing commitLSN in the slot's
// metadata field allows IsColdItemDeadUpTo to ignore unpersisted mutations (such
// as AddSupersededAt(k, lsn-1, lsn) when persistedCommitLSN == lsn-1).
func (ts *tombstoneStore) AddSupersededAt(itemKey queue.ItemKey, maxDeadLSN, commitLSN uint64) error {
	if maxDeadLSN == 0 {
		return nil
	}
	if commitLSN < maxDeadLSN {
		commitLSN = maxDeadLSN
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	inserted, err := ts.superseded.Put([16]byte(itemKey), maxDeadLSN, commitLSN)
	if err != nil {
		return err
	}
	ts.raiseMaxDeadLSN(commitLSN)
	if inserted {
		ts.recomputeCount()
	}
	return nil
}

// EnsureSupersededCapacity pre-grows the coldSuperseded table so at least extra
// new entries can be inserted without failing during an atomic apply phase.
func (ts *tombstoneStore) EnsureSupersededCapacity(extra int) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.superseded.EnsureCapacity(extra)
}

// SupersedeItem replaces an ItemTombstone at or below maxSupersedeLSN with a
// coldSuperseded watermark at the same LSN.  cold copies from before the
// cancellation stay dead, and the new item is not blocked by IsItemCanceled.
func (ts *tombstoneStore) SupersedeItem(itemKey queue.ItemKey, maxSupersedeLSN uint64) error {
	if maxSupersedeLSN == 0 || !ts.HasAny() {
		return nil
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	cancelLSN, ok := ts.items.Get([16]byte(itemKey))
	if !ok || cancelLSN > maxSupersedeLSN {
		return nil
	}
	if cancelLSN > 0 {
		if _, err := ts.superseded.Put([16]byte(itemKey), cancelLSN, cancelLSN); err != nil {
			return err
		}
		ts.raiseMaxDeadLSN(cancelLSN)
	}
	ts.items.Delete([16]byte(itemKey))
	ts.recomputeCount()
	return nil
}

// IsBulkRuleCanceledAfter reports whether a BulkCancelRule matching
// (groupScope, groupID) committed strictly after minCancelLSN cancels an item
// with the given enqueueLSN.
func (ts *tombstoneStore) IsBulkRuleCanceledAfter(groupScope [16]byte, groupID [16]byte, enqueueLSN, minCancelLSN uint64) bool {
	if !ts.HasAny() {
		return false
	}
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	if len(ts.rules) == 0 {
		return false
	}
	tsMS := coldqueue.GroupTimestampMS(groupID)
	for i := range ts.rules {
		r := &ts.rules[i]
		if r.GroupScope == groupScope && r.CancelLSN > minCancelLSN && enqueueLSN <= r.CancelLSN && tsMS >= r.StartMS && tsMS <= r.EndMS {
			return true
		}
	}
	return false
}

// a zero epoch keeps older cold copies hidden after an accepted enqueue
// reopens a group or pointer.  a later cancellation sets a new epoch.
func (ts *tombstoneStore) blocksEnqueue(m *Mutation) bool {
	if !ts.HasAny() {
		return false
	}
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	if _, ok := ts.items.Get(m.ItemIDHash); ok {
		return true
	}
	if idx, ok := ts.groups.find(m.GroupID); ok && binary.LittleEndian.Uint64(ts.groups.tbl.slot(idx)[32:40]) != 0 {
		return true
	}
	_, epoch, ok := ts.pointers.GetWithMeta(m.Pointer.PointerHash())
	return ok && epoch != 0
}

func (ts *tombstoneStore) blocksMove(e *InProgEntry, target queue.PointerKey) bool {
	if !ts.HasAny() {
		return false
	}
	ts.mu.RLock()
	_, epoch, ok := ts.pointers.GetWithMeta(target.PointerHash())
	ts.mu.RUnlock()
	return (ok && epoch != 0) || (target.Scope.L4 != e.Pointer.Scope.L4 &&
		ts.IsBulkRuleCanceledAfter(target.Scope.L4, e.GroupID, e.EnqueueLSN, 0))
}

// reopen clears admission checks only after the replacement commits.  a
// follower can still need the cancellation LSN to skip old cold items.
func (ts *tombstoneStore) reopen(group *[16]byte, ptr coldqueue.PointerHash, through uint64) {
	if through == 0 || !ts.HasAny() {
		return
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if group != nil {
		if i, ok := ts.groups.find(*group); ok {
			slot := ts.groups.tbl.slot(i)
			if binary.LittleEndian.Uint64(slot[24:32]) <= through {
				clear(slot[32:40])
			}
		}
	}
	if i, ok := ts.pointers.find(ptr); ok {
		slot := ts.pointers.tbl.slot(i)
		if binary.LittleEndian.Uint64(slot[24:32]) <= through {
			clear(slot[32:40])
		}
	}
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
func (ts *tombstoneStore) IsItemCanceled(itemIDHash queue.ItemKey) (uint64, bool) {
	if !ts.HasAny() {
		return 0, false
	}
	ts.mu.RLock()
	lsn, ok := ts.items.Get([16]byte(itemIDHash))
	ts.mu.RUnlock()
	return lsn, ok
}

// IsPointerCanceled reports whether ptrHash is currently tombstoned.
func (ts *tombstoneStore) IsPointerCanceled(ptrHash coldqueue.PointerHash) (uint64, bool) {
	if !ts.HasAny() {
		return 0, false
	}
	ts.mu.RLock()
	lsn, ok := ts.pointers.Get([16]byte(ptrHash))
	ts.mu.RUnlock()
	return lsn, ok
}

// IsSuperseded reports whether an item copy with effectiveMutLSN has been
// superseded by a newer mutation or deletion.
func (ts *tombstoneStore) IsSuperseded(itemKey queue.ItemKey, effectiveMutLSN uint64) bool {
	if !ts.HasAny() {
		return false
	}
	ts.mu.RLock()
	sLSN, ok := ts.superseded.Get([16]byte(itemKey))
	ts.mu.RUnlock()
	return ok && effectiveMutLSN <= sLSN
}

func (ts *tombstoneStore) isColdItemCanceledLocked(groupScope [16]byte, ptrHash coldqueue.PointerHash, groupID [16]byte, itemIDHash queue.ItemKey, enqueueLSN, effectiveMutLSN uint64) bool {
	// queue-generated finalize jobs F are immune to all cancellation tombstones
	// (group, item, pointer, and bulk rules) even if F spills to cold.
	if isFinalizeJob(0, queue.PointerKey{}, groupID, itemIDHash) {
		return false
	}
	if cLSN, ok := ts.groups.Get(groupID); ok && enqueueLSN <= cLSN {
		return true
	}
	if cLSN, ok := ts.items.Get([16]byte(itemIDHash)); ok && enqueueLSN <= cLSN {
		return true
	}
	// a move keeps the original item and group.  only the destination
	// pointer and its bulk rules use the LSN of the newer copy.
	if cLSN, ok := ts.pointers.Get([16]byte(ptrHash)); ok && max(enqueueLSN, effectiveMutLSN) <= cLSN {
		return true
	}
	if len(ts.rules) > 0 {
		tsMS := coldqueue.GroupTimestampMS(groupID)
		for i := range ts.rules {
			r := &ts.rules[i]
			if r.GroupScope == groupScope && max(enqueueLSN, effectiveMutLSN) <= r.CancelLSN && tsMS >= r.StartMS && tsMS <= r.EndMS {
				return true
			}
		}
	}
	return false
}

// IsColdItemCanceled checks all tombstone tables and BulkCancelRules for an
// item popped from ColdQueueStore.
func (ts *tombstoneStore) IsColdItemCanceled(groupScope [16]byte, ptrHash coldqueue.PointerHash, groupID [16]byte, itemIDHash queue.ItemKey, enqueueLSN, effectiveMutLSN uint64) bool {
	if !ts.HasAny() {
		return false
	}
	ts.mu.RLock()
	dead := ts.isColdItemCanceledLocked(groupScope, ptrHash, groupID, itemIDHash, enqueueLSN, effectiveMutLSN)
	ts.mu.RUnlock()
	return dead
}

// IsColdItemDead checks both cancellation tombstones/rules (against enqueueLSN)
// and superseded watermarks (against effectiveMutLSN) in a single RLock.
func (ts *tombstoneStore) IsColdItemDead(groupScope [16]byte, ptrHash coldqueue.PointerHash, groupID [16]byte, itemKey queue.ItemKey, enqueueLSN, effectiveMutLSN uint64) bool {
	if !ts.HasAny() {
		return false
	}
	ts.mu.RLock()
	dead := ts.isColdItemCanceledLocked(groupScope, ptrHash, groupID, itemKey, enqueueLSN, effectiveMutLSN)
	if !dead {
		if sLSN, ok := ts.superseded.Get([16]byte(itemKey)); ok && effectiveMutLSN <= sLSN {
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
func (ts *tombstoneStore) IsColdItemDeadUpTo(groupScope [16]byte, ptrHash coldqueue.PointerHash, groupID [16]byte, itemKey queue.ItemKey, enqueueLSN, effectiveMutLSN, maxTombLSN uint64) bool {
	if maxTombLSN == 0 || !ts.HasAny() {
		return false
	}
	ts.mu.RLock()
	dead := false
	if !isFinalizeJob(0, queue.PointerKey{}, groupID, itemKey) {
		if cLSN, ok := ts.groups.Get(groupID); ok && cLSN <= maxTombLSN && enqueueLSN <= cLSN {
			dead = true
		}
		if !dead {
			if cLSN, ok := ts.items.Get([16]byte(itemKey)); ok && cLSN <= maxTombLSN && enqueueLSN <= cLSN {
				dead = true
			}
		}
		if !dead {
			if cLSN, ok := ts.pointers.Get([16]byte(ptrHash)); ok && cLSN <= maxTombLSN && max(enqueueLSN, effectiveMutLSN) <= cLSN {
				dead = true
			}
		}
		if !dead && len(ts.rules) > 0 {
			tsMS := coldqueue.GroupTimestampMS(groupID)
			for i := range ts.rules {
				r := &ts.rules[i]
				if r.GroupScope == groupScope && r.CancelLSN <= maxTombLSN && max(enqueueLSN, effectiveMutLSN) <= r.CancelLSN && tsMS >= r.StartMS && tsMS <= r.EndMS {
					dead = true
					break
				}
			}
		}
	}
	if !dead {
		if sLSN, commitLSN, ok := ts.superseded.GetWithMeta([16]byte(itemKey)); ok {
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
		Pointers:   ts.pointers.SnapshotPointers(),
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
		if _, err := ts.items.Put([16]byte(it.Key), it.CancelLSN, it.Epoch); err != nil {
			ts.clearLocked()
			return err
		}
		ts.raiseMaxDeadLSN(it.CancelLSN)
	}
	for _, pt := range snap.Pointers {
		if _, err := ts.pointers.Put([16]byte(pt.Key), pt.CancelLSN, pt.Epoch); err != nil {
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
		if _, err := ts.superseded.Put([16]byte(s.Key), s.LSN, 0); err != nil {
			ts.clearLocked()
			return err
		}
		ts.raiseMaxDeadLSN(s.LSN)
	}
	ts.epochSeq = snap.EpochSeq
	ts.recomputeCount()
	ts.cancelEpoch.Add(1)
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
	removed += ts.superseded.GCByEffectiveCommitLSN(safeLSN)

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
	ts.cancelEpoch.Add(1)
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
