package engine

import (
	"context"
	"runtime"
	"strings"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

// writeSource identifies the record that decided a write.  Truncate can
// reuse its LSN while a caller waits for the record to commit.
type writeSource struct {
	lsn, gen uint64
}

// confirm checks an answer that staged nothing.  once the source commits,
// later writes cannot change the answer at that point in the log.
func (t *Table) confirm(ctx context.Context, src writeSource) (again bool, err error) {
	if src.lsn > t.committed.Load() && src.gen == t.truncateGen.Load() {
		if err := t.log.WaitCommitted(ctx, src.lsn); err != nil {
			return false, err
		}
	}
	return src.gen != t.truncateGen.Load(), nil
}

// metaRead tracks one read while the stripe is unlocked.  Apply can remove
// every record before the reader returns, so copy the result of each write
// instead of keeping a pointer to a pooled record.
type metaRead struct {
	key  kvstore.Key
	meta kvstore.Meta
	op   Op

	items []listLookup
	index map[string]int
	small [4]listLookup
}

var metaReadPool = sync.Pool{New: func() any { return new(metaRead) }}

func (m *metaRead) release() {
	*m = metaRead{}
	metaReadPool.Put(m)
}

// metaWatch records changes for one key while readers use the engine.
// a batch can delete thousands of IDs.  update each ID once even when
// many readers need the same change.
type metaWatch struct {
	key              kvstore.Key
	next             *metaWatch
	meta             kvstore.Meta
	op               Op
	version, cleared uint64
	users            int
	single           *metaRead
	shared           map[string]*watchedItem
}

type watchedItem struct {
	users   int
	version uint64
	change  listItemState
}

var metaWatchPool = sync.Pool{New: func() any { return new(metaWatch) }}

func (w *metaWatch) addItems(m *metaRead) {
	for i := range m.items {
		id := m.items[i].id
		item := w.shared[id]
		if item == nil {
			// the next reader can outlive the request that supplied the ID.
			item = &watchedItem{}
			w.shared[strings.Clone(id)] = item
		}
		item.users++
	}
}

func (st *stripe) watchLocked(m *metaRead) *metaWatch {
	if st.readers == nil {
		st.readers = make(map[uint64]*metaWatch)
	}
	h := m.key.KeyHash()
	for w := st.readers[h]; w != nil; w = w.next {
		if w.key != m.key {
			continue
		}
		if w.single != nil {
			w.shared = make(map[string]*watchedItem, max(len(w.single.items), len(m.items)))
			w.addItems(w.single)
			w.single = nil
		}
		w.addItems(m)
		w.users++
		return w
	}
	w := metaWatchPool.Get().(*metaWatch)
	w.key, w.next, w.users, w.single = m.key, st.readers[h], 1, m
	st.readers[h] = w
	return w
}

// unwatchLocked copies only changes after this reader started.  a list
// deletion hides earlier changes even when a later write recreates it.
func (st *stripe) unwatchLocked(w *metaWatch, m *metaRead, start uint64) {
	if w.version != start {
		m.meta, m.op = w.meta, w.op
	}
	for i := range m.items {
		item := &m.items[i]
		if w.shared != nil {
			v := w.shared[item.id]
			if v.version > start {
				item.change, item.version = v.change, v.version
			}
			v.users--
			if v.users == 0 {
				delete(w.shared, item.id)
			}
		}
		if w.cleared > start && w.cleared > item.version {
			item.change = listItemState{known: true}
		}
	}
	w.users--
	if w.users != 0 {
		return
	}
	h := w.key.KeyHash()
	if st.readers[h] == w {
		if w.next == nil {
			delete(st.readers, h)
		} else {
			st.readers[h] = w.next
		}
	} else {
		prev := st.readers[h]
		for prev.next != w {
			prev = prev.next
		}
		prev.next = w.next
	}
	*w = metaWatch{}
	metaWatchPool.Put(w)
}

func (st *stripe) recordWrite(r *rec) {
	for w := st.readers[r.keyHash]; w != nil; w = w.next {
		if w.key != r.key {
			continue
		}
		w.version++
		w.meta, w.op = r.meta, r.op
		switch r.op {
		case OpDeleteListItems, OpDelete:
			w.cleared = w.version
		case OpPutListItem, OpDeleteListItem:
			if w.single != nil {
				if item := w.single.lookup(r); item != nil {
					item.change, item.version = itemFromRecord(r), w.version
				}
			} else if item := w.shared[string(r.itemID[:r.itemIDLen])]; item != nil {
				item.change, item.version = itemFromRecord(r), w.version
			}
		}
		return
	}
}

// readMetaLocked keeps the reader registered until it owns the stripe
// again.  a panic leaves no lock or reader for the caller to release.
func (st *stripe) readMetaLocked(m *metaRead, read func() error) error {
	w := st.watchLocked(m)
	start := w.version
	st.mu.Unlock()
	done := false
	defer func() {
		st.mu.Lock()
		st.unwatchLocked(w, m, start)
		if !done {
			st.mu.Unlock()
		}
	}()
	err := read()
	done = true
	return err
}

// newestLocked returns the newest staged state with the stripe locked.
// only Truncate can roll back a change copied by recordWrite.
func (t *Table) newestLocked(ctx context.Context, st *stripe, k *kvstore.Key) (writeSource, kvstore.Meta, bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return writeSource{}, kvstore.Meta{}, false, err
		}
		src := writeSource{gen: t.truncateGen.Load()}
		if src.gen&1 != 0 {
			st.mu.Unlock()
			runtime.Gosched()
			st.mu.Lock()
			continue
		}
		if r := st.getLocked(k); r != nil {
			src.lsn = r.lsn
			return src, r.meta, r.op != OpDelete, nil
		}
		meta, ok, err := t.readColdMetaLocked(st, k)
		if err != nil {
			return writeSource{}, kvstore.Meta{}, false, err
		}
		if src.gen != t.truncateGen.Load() {
			continue
		}
		if r := st.getLocked(k); r != nil {
			src.lsn = r.lsn
		}
		return src, meta, ok, ctx.Err()
	}
}

func (t *Table) readColdMetaLocked(st *stripe, k *kvstore.Key) (meta kvstore.Meta, ok bool, err error) {
	m := metaReadPool.Get().(*metaRead)
	defer m.release()
	m.key = *k
	err = st.readMetaLocked(m, func() error {
		var e error
		meta, ok, e = t.eng.GetMeta(*k)
		return e
	})
	if m.op != 0 {
		meta, ok = m.meta, m.op != OpDelete
	}
	return
}

type listItemState struct {
	seq          uint64
	size         uint32
	found, known bool
}

// the reader owns base during the engine scan.  writers own change and
// version under the stripe lock until the scan ends.
type listLookup struct {
	id           string
	base, change listItemState
	version      uint64
}

func itemFromRecord(r *rec) listItemState {
	return listItemState{seq: r.itemSeq, size: uint32(len(r.val)), found: r.op == OpPutListItem, known: true}
}

func newListRead(k *kvstore.Key, ids []string) *metaRead {
	m := metaReadPool.Get().(*metaRead)
	m.key = *k
	m.items = m.small[:0]
	if len(ids) > len(m.small) {
		m.items = make([]listLookup, 0, len(ids))
		m.index = make(map[string]int, len(ids))
	}
	for _, id := range ids {
		if m.find(id) != nil {
			continue
		}
		if m.index != nil {
			m.index[id] = len(m.items)
		}
		m.items = append(m.items, listLookup{id: id})
	}
	return m
}

func (m *metaRead) find(id string) *listLookup {
	if m.index != nil {
		if i, ok := m.index[id]; ok {
			return &m.items[i]
		}
		return nil
	}
	for i := range m.items {
		if m.items[i].id == id {
			return &m.items[i]
		}
	}
	return nil
}

func (m *metaRead) lookup(r *rec) *listLookup {
	return m.find(string(r.itemID[:r.itemIDLen]))
}

// resolveLocked visits the newest record for each requested ID.  older
// records and engine rows cannot cross a list deletion.
func (m *metaRead) resolveLocked(r *rec) (needEngine bool) {
	left := len(m.items)
	for ; r != nil && left != 0; r = r.older {
		switch r.op {
		case OpDeleteListItems, OpDelete:
			return false
		case OpPutListItem, OpDeleteListItem:
			if item := m.lookup(r); item != nil && !item.base.known {
				item.base = itemFromRecord(r)
				left--
			}
		}
	}
	return left != 0
}

// newestListLocked reads each missing ID once.  a change staged during the
// scan replaces that ID even if Apply already removed it from the overlay.
func (t *Table) newestListLocked(ctx context.Context, st *stripe, m *metaRead) (writeSource, kvstore.Meta, bool, int64, error) {
	for {
		src, meta, ok, err := t.newestLocked(ctx, st, &m.key)
		now := t.clock.NowMS()
		if err != nil || !ok || expired(meta.ExpiresAtMS, now) {
			return src, meta, ok, now, err
		}
		m.op = 0
		for i := range m.items {
			m.items[i] = listLookup{id: m.items[i].id}
		}
		if !m.resolveLocked(st.getLocked(&m.key)) {
			return src, meta, ok, now, nil
		}
		err = st.readMetaLocked(m, func() error {
			for i := range m.items {
				item := &m.items[i]
				if item.base.known {
					continue
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				seq, size, found, err := t.eng.GetListItemSeq(m.key, item.id)
				if err != nil {
					return err
				}
				item.base = listItemState{seq: seq, size: size, found: found, known: true}
			}
			return ctx.Err()
		})
		if err != nil {
			return writeSource{}, kvstore.Meta{}, false, 0, err
		}
		if src.gen != t.truncateGen.Load() {
			continue
		}
		src.lsn = 0
		if r := st.getLocked(&m.key); r != nil {
			src.lsn = r.lsn
		}
		if m.op != 0 {
			meta, ok = m.meta, m.op != OpDelete
			for i := range m.items {
				item := &m.items[i]
				if item.change.known {
					item.base = item.change
				}
			}
		}
		return src, meta, ok, t.clock.NowMS(), nil
	}
}
