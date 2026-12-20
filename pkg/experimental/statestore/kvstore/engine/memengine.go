package engine

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// MemSnapshotListItem aliases LogicalSnapshotListItem for MemEngine logical snapshots.
type MemSnapshotListItem = LogicalSnapshotListItem

// MemSnapshotEntry aliases LogicalSnapshotEntry for MemEngine logical snapshots.
type MemSnapshotEntry = LogicalSnapshotEntry

var errMemEngineClosed = fmt.Errorf("statestore/kvstore: memory engine is closed: %w", ErrClosed)

// memEntry is both records of one key.  val is never changed after Apply
// stores it, so Get returns it without a copy.
type memEntry struct {
	meta kvstore.Meta
	val  []byte
}

type memListItem struct {
	id  string
	val []byte
}

type memListID struct {
	seq    uint64
	valLen uint32
}

type memList struct {
	items map[uint64]memListItem
	byID  map[string]memListID
}

func (l *memList) clone() *memList {
	return &memList{
		items: maps.Clone(l.items),
		byID:  maps.Clone(l.byID),
	}
}

type memUndoKind uint8

const (
	undoLiveKey memUndoKind = iota
	undoListItem
	undoListClear
)

// memUndo records the prior state of one mutation of an Apply so an error
// mid-batch leaves the engine unchanged.
type memUndo struct {
	kind    memUndoKind
	key     kvstore.Key
	old     memEntry
	had     bool
	seq     uint64
	oldItem memListItem
	hadItem bool
	id      string
	oldID   memListID
	hadID   bool
	hadList bool
	oldList *memList
}

// MemEngine is an Engine on Go maps.  it is the reference for other engines
// in tests and it runs under the simulation.  Apply changes what reads see.
// Flush makes the applied state durable.  Crash drops every change that was
// applied after the last Flush, as a process crash does to an engine that
// buffers writes.
type MemEngine struct {
	mu      sync.RWMutex
	live    map[kvstore.Key]memEntry
	durable map[kvstore.Key]memEntry
	// dirty contains the keys that live and durable can differ on.
	dirty          map[kvstore.Key]struct{}
	liveLists      map[kvstore.Key]*memList
	durableLists   map[kvstore.Key]*memList
	dirtyLists     map[kvstore.Key]struct{}
	applied        uint64
	flushed        uint64
	livePartSeq    partition.PartitionSeq
	durablePartSeq partition.PartitionSeq
	closed         bool
	undo           []memUndo
}

var (
	_ Engine               = (*MemEngine)(nil)
	_ PartitionSeqEngine   = (*MemEngine)(nil)
	_ PartitionSnapshotter = (*MemEngine)(nil)
	_ ListMetaScanner      = (*MemEngine)(nil)
	_ ListSnapshotter      = (*MemEngine)(nil)
	_ RangeSnapshotter     = (*MemEngine)(nil)
)

// NewMemEngine returns an empty engine with applied LSN zero.
func NewMemEngine() *MemEngine {
	return &MemEngine{
		live:         make(map[kvstore.Key]memEntry),
		durable:      make(map[kvstore.Key]memEntry),
		dirty:        make(map[kvstore.Key]struct{}),
		liveLists:    make(map[kvstore.Key]*memList),
		durableLists: make(map[kvstore.Key]*memList),
		dirtyLists:   make(map[kvstore.Key]struct{}),
	}
}

// Apply writes the mutations and sets the applied LSN to lsn.  it copies
// each value, so the caller can use its buffers again.  it stores the meta
// of a mutation as it is given.  an lsn at or below the applied LSN, an
// unknown op, or an OpSetMeta for a KindValue key with no record returns an
// error and changes nothing.
func (e *MemEngine) Apply(muts []Mutation, lsn uint64) error {
	return e.apply(muts, lsn, 0, false)
}

// ApplyWithPartitionSeq atomically writes muts, advances the physical applied
// GroupLSN to groupLSN, and records the partition-local logical PartitionSeq.
// Control-record catch-up calls with len(muts) == 0 preserve partSeq without
// requiring it to strictly increase.
func (e *MemEngine) ApplyWithPartitionSeq(muts []Mutation, groupLSN uint64, partSeq partition.PartitionSeq) error {
	return e.apply(muts, groupLSN, partSeq, true)
}

func (e *MemEngine) apply(muts []Mutation, lsn uint64, partSeq partition.PartitionSeq, withPartSeq bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errMemEngineClosed
	}
	if lsn <= e.applied {
		return fmt.Errorf("statestore/kvstore: apply of LSN %d at applied LSN %d", lsn, e.applied)
	}
	if withPartSeq {
		if len(muts) > 0 {
			if !partSeq.Valid() {
				return fmt.Errorf("statestore/kvstore: apply at LSN %d with invalid PartitionSeq: %w", lsn, partition.ErrInvalidPartitionSeq)
			}
			if partSeq <= e.livePartSeq {
				return fmt.Errorf("statestore/kvstore: apply of PartitionSeq %d at or below applied PartitionSeq %d: %w", partSeq, e.livePartSeq, partition.ErrNonMonotonicSeq)
			}
		} else if partSeq < e.livePartSeq {
			return fmt.Errorf("statestore/kvstore: apply of PartitionSeq %d below applied PartitionSeq %d: %w", partSeq, e.livePartSeq, partition.ErrNonMonotonicSeq)
		}
	}

	e.undo = e.undo[:0]
	var err error
	for i := range muts {
		m := &muts[i]
		switch m.Op {
		case OpPut:
			old, had := e.live[m.Key]
			e.live[m.Key] = memEntry{
				meta: m.Meta,
				val:  bytes.Clone(m.Value),
			}
			e.undo = append(e.undo, memUndo{
				kind: undoLiveKey,
				key:  m.Key,
				old:  old,
				had:  had,
			})
		case OpDelete:
			old, had := e.live[m.Key]
			delete(e.live, m.Key)
			e.undo = append(e.undo, memUndo{
				kind: undoLiveKey,
				key:  m.Key,
				old:  old,
				had:  had,
			})
		case OpSetMeta:
			old, had := e.live[m.Key]
			if m.Key.Kind == kvstore.KindValue && !had {
				err = fmt.Errorf("statestore/kvstore: meta write at LSN %d for a key with no record", lsn)
			} else {
				e.live[m.Key] = memEntry{
					meta: m.Meta,
					val:  old.val,
				}
				e.undo = append(e.undo, memUndo{
					kind: undoLiveKey,
					key:  m.Key,
					old:  old,
					had:  had,
				})
			}
		case OpPutListItem:
			if m.Key.Kind != kvstore.KindList || m.ItemSeq == 0 {
				err = fmt.Errorf("statestore/kvstore: invalid list item put at LSN %d", lsn)
				break
			}
			ml := e.liveLists[m.Key]
			hadList := ml != nil
			if !hadList {
				ml = &memList{
					items: make(map[uint64]memListItem),
					byID:  make(map[string]memListID),
				}
				e.liveLists[m.Key] = ml
			}
			oldItem, hadItem := ml.items[m.ItemSeq]
			var idStr string
			var oldID memListID
			var hadID bool
			if m.ItemIDLen > 0 {
				idStr = string(m.ItemID[:m.ItemIDLen])
				oldID, hadID = ml.byID[idStr]
				ml.byID[idStr] = memListID{
					seq:    m.ItemSeq,
					valLen: uint32(len(m.Value)),
				}
			}
			ml.items[m.ItemSeq] = memListItem{
				id:  idStr,
				val: bytes.Clone(m.Value),
			}
			e.undo = append(e.undo, memUndo{
				kind:    undoListItem,
				key:     m.Key,
				seq:     m.ItemSeq,
				oldItem: oldItem,
				hadItem: hadItem,
				id:      idStr,
				oldID:   oldID,
				hadID:   hadID,
				hadList: hadList,
			})
		case OpDeleteListItem:
			if m.Key.Kind != kvstore.KindList || m.ItemSeq == 0 {
				err = fmt.Errorf("statestore/kvstore: invalid list item delete at LSN %d", lsn)
				break
			}
			ml := e.liveLists[m.Key]
			if ml == nil {
				continue
			}
			oldItem, hadItem := ml.items[m.ItemSeq]
			delete(ml.items, m.ItemSeq)
			var idStr string
			var oldID memListID
			var hadID bool
			if m.ItemIDLen > 0 {
				idStr = string(m.ItemID[:m.ItemIDLen])
				oldID, hadID = ml.byID[idStr]
				delete(ml.byID, idStr)
			}
			e.undo = append(e.undo, memUndo{
				kind:    undoListItem,
				key:     m.Key,
				seq:     m.ItemSeq,
				oldItem: oldItem,
				hadItem: hadItem,
				id:      idStr,
				oldID:   oldID,
				hadID:   hadID,
				hadList: true,
			})
		case OpDeleteListItems:
			if m.Key.Kind != kvstore.KindList {
				err = fmt.Errorf("statestore/kvstore: invalid list items delete at LSN %d", lsn)
				break
			}
			oldList := e.liveLists[m.Key]
			delete(e.liveLists, m.Key)
			e.undo = append(e.undo, memUndo{
				kind:    undoListClear,
				key:     m.Key,
				oldList: oldList,
			})
		default:
			err = fmt.Errorf("statestore/kvstore: unknown op %d at LSN %d", m.Op, lsn)
		}
		if err != nil {
			break
		}
	}

	if err != nil {
		for i := len(e.undo) - 1; i >= 0; i-- {
			u := &e.undo[i]
			switch u.kind {
			case undoLiveKey:
				if u.had {
					e.live[u.key] = u.old
				} else {
					delete(e.live, u.key)
				}
			case undoListClear:
				if u.oldList != nil {
					e.liveLists[u.key] = u.oldList
				} else {
					delete(e.liveLists, u.key)
				}
			case undoListItem:
				if !u.hadList {
					delete(e.liveLists, u.key)
					continue
				}
				ml := e.liveLists[u.key]
				if u.hadItem {
					ml.items[u.seq] = u.oldItem
				} else {
					delete(ml.items, u.seq)
				}
				if u.id != "" {
					if u.hadID {
						ml.byID[u.id] = u.oldID
					} else {
						delete(ml.byID, u.id)
					}
				}
			}
		}
	} else {
		for i := range e.undo {
			u := &e.undo[i]
			switch u.kind {
			case undoLiveKey:
				e.dirty[u.key] = struct{}{}
			case undoListItem, undoListClear:
				e.dirtyLists[u.key] = struct{}{}
				if ml := e.liveLists[u.key]; ml != nil && len(ml.items) == 0 && len(ml.byID) == 0 {
					delete(e.liveLists, u.key)
				}
			}
		}
		e.applied = lsn
		if withPartSeq {
			e.livePartSeq = partSeq
		}
	}
	clear(e.undo)
	e.undo = e.undo[:0]
	return err
}

// AppliedLSN returns the LSN of the last Apply that reads can see.
func (e *MemEngine) AppliedLSN() uint64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.applied
}

// AppliedPartitionSeq returns the partition-local logical PartitionSeq of the
// last ApplyWithPartitionSeq or ImportLogicalSnapshot that reads can see.
func (e *MemEngine) AppliedPartitionSeq() partition.PartitionSeq {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.livePartSeq
}

// Flush makes the applied state the state that survives Crash.
func (e *MemEngine) Flush() (uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return 0, errMemEngineClosed
	}
	for k := range e.dirty {
		if ent, ok := e.live[k]; ok {
			e.durable[k] = ent
		} else {
			delete(e.durable, k)
		}
	}
	clear(e.dirty)
	for k := range e.dirtyLists {
		if ml, ok := e.liveLists[k]; ok && (len(ml.items) > 0 || len(ml.byID) > 0) {
			e.durableLists[k] = ml.clone()
		} else {
			delete(e.durableLists, k)
		}
	}
	clear(e.dirtyLists)
	e.flushed = e.applied
	e.durablePartSeq = e.livePartSeq
	return e.flushed, nil
}

// Crash drops every mutation that was applied after the last Flush and sets
// the applied LSN and PartitionSeq back to their flushed watermarks.  tests
// call it in place of a process crash.  the engine can be used again after it.
func (e *MemEngine) Crash() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for k := range e.dirty {
		if ent, ok := e.durable[k]; ok {
			e.live[k] = ent
		} else {
			delete(e.live, k)
		}
	}
	clear(e.dirty)
	for k := range e.dirtyLists {
		if ml, ok := e.durableLists[k]; ok {
			e.liveLists[k] = ml.clone()
		} else {
			delete(e.liveLists, k)
		}
	}
	clear(e.dirtyLists)
	e.applied = e.flushed
	e.livePartSeq = e.durablePartSeq
}

// ExportLogicalSnapshot exports a deterministic, deep-copied logical snapshot
// of all live keys and list items alongside the current AppliedPartitionSeq
// (independent of physical GroupLSN). Returns ErrClosed if the engine is closed.
func (e *MemEngine) ExportLogicalSnapshot() (partition.PartitionSeq, []MemSnapshotEntry, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return 0, nil, errMemEngineClosed
	}
	type sortRow struct {
		pos   []byte
		entry MemSnapshotEntry
	}
	rows := make([]sortRow, 0, len(e.live))
	for k, ent := range e.live {
		snap := MemSnapshotEntry{
			Key:   k,
			Meta:  ent.meta,
			Value: bytes.Clone(ent.val),
		}
		if k.Kind == kvstore.KindList {
			if ml := e.liveLists[k]; ml != nil && len(ml.items) > 0 {
				items := make([]MemSnapshotListItem, 0, len(ml.items))
				for seq, it := range ml.items {
					items = append(items, MemSnapshotListItem{
						Seq:   seq,
						ID:    it.id,
						Value: bytes.Clone(it.val),
					})
				}
				slices.SortFunc(items, func(a, b MemSnapshotListItem) int {
					return cmp.Compare(a.Seq, b.Seq)
				})
				snap.Items = items
			}
		}
		rows = append(rows, sortRow{
			pos:   appendMemScanPos(nil, &k),
			entry: snap,
		})
	}
	slices.SortFunc(rows, func(a, b sortRow) int {
		return bytes.Compare(a.pos, b.pos)
	})
	entries := make([]MemSnapshotEntry, len(rows))
	for i := range rows {
		entries[i] = rows[i].entry
	}
	return e.livePartSeq, entries, nil
}

// ImportLogicalSnapshot replaces the engine's live and durable state with a
// logical partition snapshot at partSeq, resetting physical GroupLSN (applied
// and flushed) to 0 so the destination group can apply new records starting
// from its own GroupLSN space while preserving logical PartitionSeq continuity.
func (e *MemEngine) ImportLogicalSnapshot(partSeq partition.PartitionSeq, entries []MemSnapshotEntry) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errMemEngineClosed
	}
	if len(entries) > 0 && !partSeq.Valid() {
		return fmt.Errorf("statestore/kvstore: import logical snapshot with %d entries requires valid PartitionSeq: %w", len(entries), partition.ErrInvalidPartitionSeq)
	}
	for i := range entries {
		ent := &entries[i]
		if ent.Key.Kind == kvstore.KindList {
			for j := range ent.Items {
				if ent.Items[j].Seq == 0 {
					return fmt.Errorf("statestore/kvstore: import logical snapshot list item with zero sequence: %w", kvstore.ErrInvalidArg)
				}
			}
		}
	}
	clear(e.live)
	clear(e.durable)
	clear(e.dirty)
	clear(e.liveLists)
	clear(e.durableLists)
	clear(e.dirtyLists)
	e.applied = 0
	e.flushed = 0
	e.livePartSeq = partSeq
	e.durablePartSeq = partSeq
	for i := range entries {
		ent := &entries[i]
		me := memEntry{
			meta: ent.Meta,
			val:  bytes.Clone(ent.Value),
		}
		e.live[ent.Key] = me
		e.durable[ent.Key] = me
		if ent.Key.Kind == kvstore.KindList && len(ent.Items) > 0 {
			ml := &memList{
				items: make(map[uint64]memListItem, len(ent.Items)),
				byID:  make(map[string]memListID, len(ent.Items)),
			}
			for j := range ent.Items {
				it := &ent.Items[j]
				iv := bytes.Clone(it.Value)
				ml.items[it.Seq] = memListItem{
					id:  it.ID,
					val: iv,
				}
				if it.ID != "" {
					ml.byID[it.ID] = memListID{
						seq:    it.Seq,
						valLen: uint32(len(iv)),
					}
				}
			}
			e.liveLists[ent.Key] = ml
			e.durableLists[ent.Key] = ml.clone()
		}
	}
	return nil
}

func (e *MemEngine) GetMeta(k kvstore.Key) (kvstore.Meta, bool, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return kvstore.Meta{}, false, errMemEngineClosed
	}
	ent, ok := e.live[k]
	return ent.meta, ok, nil
}

func (e *MemEngine) Get(k kvstore.Key) (kvstore.Meta, Pinned, bool, error) {
	return e.GetWithMaxBytes(k, -1)
}

func (e *MemEngine) GetWithMaxBytes(k kvstore.Key, maxValBytes int) (kvstore.Meta, Pinned, bool, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return kvstore.Meta{}, Pinned{}, false, errMemEngineClosed
	}
	ent, ok := e.live[k]
	if !ok {
		return kvstore.Meta{}, Pinned{}, false, nil
	}
	valLen := ent.meta.ValueLen
	if valLen == 0 && len(ent.val) > 0 {
		valLen = uint32(len(ent.val))
	}
	if maxValBytes >= 0 && uint64(valLen) > uint64(maxValBytes) {
		return ent.meta, Pinned{}, true, kvstore.ErrTooLarge
	}
	return ent.meta, NewPinned(ent.val, nil), true, nil
}

func (e *MemEngine) GetListItemSeq(k kvstore.Key, itemID string) (uint64, uint32, bool, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return 0, 0, false, errMemEngineClosed
	}
	ml := e.liveLists[k]
	if ml == nil {
		return 0, 0, false, nil
	}
	entry, ok := ml.byID[itemID]
	return entry.seq, entry.valLen, ok, nil
}

type memListScanRow struct {
	seq uint64
	id  string
	val []byte
}

type memListSnapshot struct {
	rows []memListScanRow
}

func (s *memListSnapshot) ScanListItems(_ kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	if maxSeq == 0 || minSeq > maxSeq {
		return nil
	}
	for i := range s.rows {
		row := &s.rows[i]
		if row.seq < minSeq {
			continue
		}
		if row.seq > maxSeq {
			break
		}
		if !fn(row.seq, row.id, row.val) {
			break
		}
	}
	return nil
}

func (s *memListSnapshot) Close() error { return nil }

func (e *MemEngine) NewListSnapshot(k kvstore.Key) (ListSnapshot, error) {
	e.mu.RLock()
	if e.closed {
		e.mu.RUnlock()
		return nil, errMemEngineClosed
	}
	ml := e.liveLists[k]
	var rows []memListScanRow
	if ml != nil && len(ml.items) > 0 {
		rows = make([]memListScanRow, 0, len(ml.items))
		for seq, it := range ml.items {
			rows = append(rows, memListScanRow{
				seq: seq,
				id:  it.id,
				val: it.val,
			})
		}
	}
	e.mu.RUnlock()
	slices.SortFunc(rows, func(a, b memListScanRow) int {
		return cmp.Compare(a.seq, b.seq)
	})
	return &memListSnapshot{rows: rows}, nil
}

func (e *MemEngine) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	e.mu.RLock()
	if e.closed {
		e.mu.RUnlock()
		return errMemEngineClosed
	}
	if maxSeq == 0 || minSeq > maxSeq {
		e.mu.RUnlock()
		return nil
	}
	ml := e.liveLists[k]
	if ml == nil || len(ml.items) == 0 {
		e.mu.RUnlock()
		return nil
	}
	rows := make([]memListScanRow, 0, len(ml.items))
	for seq, it := range ml.items {
		if seq < minSeq || seq > maxSeq {
			continue
		}
		rows = append(rows, memListScanRow{
			seq: seq,
			id:  it.id,
			val: it.val,
		})
	}
	e.mu.RUnlock()

	slices.SortFunc(rows, func(a, b memListScanRow) int {
		return cmp.Compare(a.seq, b.seq)
	})
	for i := range rows {
		if !fn(rows[i].seq, rows[i].id, rows[i].val) {
			break
		}
	}
	return nil
}

// ScanListWithMeta reads k's meta record and scans its items in [minSeq, maxSeq]
// from the same committed state under one RLock acquisition.
func (e *MemEngine) ScanListWithMeta(
	k kvstore.Key,
	minSeq, maxSeq uint64,
	checkMeta func(kvstore.Meta) bool,
	fn func(seq uint64, itemID string, val []byte) bool,
) (kvstore.Meta, bool, error) {
	e.mu.RLock()
	if e.closed {
		e.mu.RUnlock()
		return kvstore.Meta{}, false, errMemEngineClosed
	}
	ent, ok := e.live[k]
	if !ok {
		e.mu.RUnlock()
		return kvstore.Meta{}, false, nil
	}
	meta := ent.meta
	if checkMeta != nil && !checkMeta(meta) {
		e.mu.RUnlock()
		return meta, true, nil
	}
	if maxSeq == 0 || minSeq > maxSeq {
		e.mu.RUnlock()
		return meta, true, nil
	}
	ml := e.liveLists[k]
	if ml == nil || len(ml.items) == 0 {
		e.mu.RUnlock()
		return meta, true, nil
	}
	rows := make([]memListScanRow, 0, len(ml.items))
	for seq, it := range ml.items {
		if seq < minSeq || seq > maxSeq {
			continue
		}
		rows = append(rows, memListScanRow{
			seq: seq,
			id:  it.id,
			val: it.val,
		})
	}
	e.mu.RUnlock()

	slices.SortFunc(rows, func(a, b memListScanRow) int {
		return cmp.Compare(a.seq, b.seq)
	})
	for i := range rows {
		if !fn(rows[i].seq, rows[i].id, rows[i].val) {
			break
		}
	}
	return meta, true, nil
}

// memScanRow is one meta record of a scan with its position in key order.
type memScanRow struct {
	pos  []byte
	key  kvstore.Key
	meta kvstore.Meta
}

// ScanMeta sorts every key after the cursor on each call.  that is slow for
// a large engine and correct for a test.  the key order is the order of the
// bytes that appendMemScanPos writes.  fn runs after the engine lock is
// released, so it can call the engine.
func (e *MemEngine) ScanMeta(cursor []byte, limit int, fn func(kvstore.Key, kvstore.Meta) bool) ([]byte, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("statestore/kvstore: scan limit %d", limit)
	}
	e.mu.RLock()
	if e.closed {
		e.mu.RUnlock()
		return nil, errMemEngineClosed
	}
	rows := make([]memScanRow, 0, len(e.live))
	for k, ent := range e.live {
		pos := appendMemScanPos(nil, &k)
		if cursor != nil && bytes.Compare(pos, cursor) <= 0 {
			continue
		}
		rows = append(rows, memScanRow{
			pos:  pos,
			key:  k,
			meta: ent.meta,
		})
	}
	e.mu.RUnlock()

	slices.SortFunc(rows, func(a, b memScanRow) int {
		return bytes.Compare(a.pos, b.pos)
	})
	for i := range rows {
		more := fn(rows[i].key, rows[i].meta)
		if i == len(rows)-1 {
			break
		}
		if !more || i+1 == limit {
			return rows[i].pos, nil
		}
	}
	return nil, nil
}

type memRangeRow struct {
	name string
	meta kvstore.Meta
	val  []byte
}

type memRangeSnapshot struct {
	live map[kvstore.Key]memEntry
}

func (s *memRangeSnapshot) ScanRange(
	dirKey kvstore.Key,
	lower, upper string,
	lowerExclusive, keysOnly, reverse bool,
	wantValue func(name string, meta kvstore.Meta) bool,
	fn func(name string, meta kvstore.Meta, val []byte) bool,
) error {
	if lower != "" && upper != "" && lower >= upper {
		return nil
	}
	var rows []memRangeRow
	for k, ent := range s.live {
		if k.Tenant != dirKey.Tenant || k.Kind != dirKey.Kind ||
			k.NSLen != dirKey.NSLen || k.DirLen != dirKey.DirLen ||
			!bytes.Equal(k.NS[:k.NSLen], dirKey.NS[:dirKey.NSLen]) ||
			!bytes.Equal(k.Dir[:k.DirLen], dirKey.Dir[:dirKey.DirLen]) {
			continue
		}
		name := string(k.Name[:k.NameLen])
		if lower != "" {
			if lowerExclusive {
				if name <= lower {
					continue
				}
			} else if name < lower {
				continue
			}
		}
		if upper != "" && name >= upper {
			continue
		}
		var val []byte
		if !keysOnly {
			val = ent.val
		}
		rows = append(rows, memRangeRow{
			name: name,
			meta: ent.meta,
			val:  val,
		})
	}
	slices.SortFunc(rows, func(a, b memRangeRow) int {
		if reverse {
			return cmp.Compare(b.name, a.name)
		}
		return cmp.Compare(a.name, b.name)
	})
	for i := range rows {
		val := rows[i].val
		if !keysOnly && wantValue != nil && !wantValue(rows[i].name, rows[i].meta) {
			val = nil
		}
		if !fn(rows[i].name, rows[i].meta, val) {
			break
		}
	}
	return nil
}

func (s *memRangeSnapshot) Close() error { return nil }

// NewRangeSnapshot returns an immutable point-in-time snapshot of live entries
// so ScanRange can run off-lock safely.
func (e *MemEngine) NewRangeSnapshot() (RangeSnapshot, error) {
	e.mu.RLock()
	if e.closed {
		e.mu.RUnlock()
		return nil, errMemEngineClosed
	}
	snap := maps.Clone(e.live)
	e.mu.RUnlock()
	return &memRangeSnapshot{live: snap}, nil
}

// appendMemScanPos appends the bytes that order k in a scan, prefixed by slot
// and kind to match the physical engine order and SweepStartCursor.
func appendMemScanPos(dst []byte, k *kvstore.Key) []byte {
	dst = binary.BigEndian.AppendUint16(dst, k.Slot())
	dst = append(dst, byte(k.Kind))
	dst = append(dst, k.Tenant[:]...)
	dst = append(dst, k.NS[:k.NSLen]...)
	dst = append(dst, 0)
	dst = append(dst, k.Dir[:k.DirLen]...)
	dst = append(dst, 0)
	dst = append(dst, k.Name[:k.NameLen]...)
	dst = append(dst, 0)
	return dst
}

// Close makes every later call return an error.
func (e *MemEngine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	return nil
}
