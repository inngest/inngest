package kvstore

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sync"
)

var errMemEngineClosed = errors.New("statestore/kvstore: memory engine is closed")

// memEntry is both records of one key.  val is never changed after Apply
// stores it, so Get returns it without a copy.
type memEntry struct {
	meta Meta
	val  []byte
}

// memUndo is the entry a key had before one mutation of an Apply.
type memUndo struct {
	key Key
	old memEntry
	had bool
}

// MemEngine is an Engine on Go maps.  it is the reference for other engines
// in tests and it runs under the simulation.  Apply changes what reads see.
// Flush makes the applied state durable.  Crash drops every change that was
// applied after the last Flush, as a process crash does to an engine that
// buffers writes.
type MemEngine struct {
	mu      sync.RWMutex
	live    map[Key]memEntry
	durable map[Key]memEntry
	// dirty contains the keys that live and durable can differ on.
	dirty   map[Key]struct{}
	applied uint64
	flushed uint64
	closed  bool
	undo    []memUndo
}

// NewMemEngine returns an empty engine with applied LSN zero.
func NewMemEngine() *MemEngine {
	return &MemEngine{
		live:    make(map[Key]memEntry),
		durable: make(map[Key]memEntry),
		dirty:   make(map[Key]struct{}),
	}
}

// Apply writes the mutations and sets the applied LSN to lsn.  it copies
// each value, so the caller can use its buffers again.  it stores the meta
// of a mutation as it is given.  an lsn at or below the applied LSN, an
// unknown op, or an OpSetMeta for a key with no record returns an error and
// changes nothing.
func (e *MemEngine) Apply(muts []Mutation, lsn uint64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errMemEngineClosed
	}
	if lsn <= e.applied {
		return fmt.Errorf("statestore/kvstore: apply of LSN %d at applied LSN %d", lsn, e.applied)
	}

	e.undo = e.undo[:0]
	var err error
	for i := range muts {
		m := &muts[i]
		old, had := e.live[m.Key]
		switch m.Op {
		case OpPut:
			e.live[m.Key] = memEntry{
				meta: m.Meta,
				val:  bytes.Clone(m.Value),
			}
		case OpDelete:
			delete(e.live, m.Key)
		case OpSetMeta:
			if !had {
				err = fmt.Errorf("statestore/kvstore: meta write at LSN %d for a key with no record", lsn)
			} else {
				e.live[m.Key] = memEntry{
					meta: m.Meta,
					val:  old.val,
				}
			}
		default:
			err = fmt.Errorf("statestore/kvstore: unknown op %d at LSN %d", m.Op, lsn)
		}
		if err != nil {
			break
		}
		e.undo = append(e.undo, memUndo{
			key: m.Key,
			old: old,
			had: had,
		})
	}

	if err != nil {
		for i := len(e.undo) - 1; i >= 0; i-- {
			u := &e.undo[i]
			if u.had {
				e.live[u.key] = u.old
			} else {
				delete(e.live, u.key)
			}
		}
	} else {
		for i := range e.undo {
			e.dirty[e.undo[i].key] = struct{}{}
		}
		e.applied = lsn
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
	e.flushed = e.applied
	return e.flushed, nil
}

// Crash drops every mutation that was applied after the last Flush and sets
// the applied LSN back to the flushed LSN.  tests call it in place of a
// process crash.  the engine can be used again after it.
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
	e.applied = e.flushed
}

func (e *MemEngine) GetMeta(k Key) (Meta, bool, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return Meta{}, false, errMemEngineClosed
	}
	ent, ok := e.live[k]
	return ent.meta, ok, nil
}

func (e *MemEngine) Get(k Key) (Meta, Pinned, bool, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return Meta{}, Pinned{}, false, errMemEngineClosed
	}
	ent, ok := e.live[k]
	if !ok {
		return Meta{}, Pinned{}, false, nil
	}
	return ent.meta, NewPinned(ent.val, nil), true, nil
}

// memScanRow is one meta record of a scan with its position in key order.
type memScanRow struct {
	pos  []byte
	key  Key
	meta Meta
}

// ScanMeta sorts every key after the cursor on each call.  that is slow for
// a large engine and correct for a test.  the key order is the order of the
// bytes that appendMemScanPos writes.  fn runs after the engine lock is
// released, so it can call the engine.
func (e *MemEngine) ScanMeta(cursor []byte, limit int, fn func(Key, Meta) bool) ([]byte, error) {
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

// appendMemScanPos appends the bytes that order k in a scan.
func appendMemScanPos(dst []byte, k *Key) []byte {
	dst = append(dst, k.Tenant[:]...)
	dst = append(dst, byte(k.Kind), k.NSLen)
	dst = append(dst, k.NS[:]...)
	dst = append(dst, k.NameLen)
	dst = append(dst, k.Name[:]...)
	return dst
}

// Close makes every later call return an error.
func (e *MemEngine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	return nil
}
