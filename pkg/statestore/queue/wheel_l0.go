package queue

import (
	"github.com/inngest/inngest/pkg/statestore/internal/lockrank"
)

const (
	// L0ImmediateHorizonMS is the 5-second immediate horizon below which items
	// go directly into HeadWindow rather than the L0 wheel.
	L0ImmediateHorizonMS int64 = 5_000

	// L0MaxHorizonMS is the 60-second horizon covered by the 60 x 1s DRAM L0 wheel.
	L0MaxHorizonMS int64 = 60_000

	// l0SlotCount is the number of 1-second buckets in the DRAM L0 timing wheel.
	l0SlotCount = 60

	// l0IndexFarFuture and l0IndexInTransit are sentinel index values in l0Wheel.index.
	l0IndexFarFuture = -1
	l0IndexInTransit = -2

	// DefaultL0SlotMaxBytes is the default per-1s-slot DRAM byte cap before L0
	// spills overflow entries into ColdQueueStore.PutFuture.
	DefaultL0SlotMaxBytes int64 = 4 << 20

	// DefaultMaxParkTTLMS is the hard safety cap on bucket parking duration so
	// missed wakeups never strand a non-empty bucket.
	DefaultMaxParkTTLMS int64 = 5_000
)

// l0Entry is a future-scheduled item held in the DRAM L0 wheel or far-future
// DRAM staging list until due or spilled into ColdQueueStore.PutFuture.
type l0Entry struct {
	Pointer PointerKey
	Entry   hotEntry
	// farFuture is true when AtMS > NowMS + L0MaxHorizonMS at enqueue time
	// (candidate for spilling to ColdQueueStore.PutFuture once persisted-committed).
	farFuture bool
}

type l0Slot struct {
	entries []l0Entry
	bytes   int64
}

type parkEntry struct {
	Pointer  PointerKey
	WakeAtMS int64
}

type l0Loc struct {
	slot int // [0..59] for wheel, l0IndexFarFuture (-1) for farFuture, l0IndexInTransit (-2) for inTransit
	pos  int // index within slots[slot].entries or farFuture (unused for inTransit)
}

// l0Wheel implements the 60 x 1s DRAM L0 timing wheel (5s..60s) with per-slot
// byte-cap overflow tracking plus the parked-bucket wakeup wheel enforcing
// MaxParkTTLMS.
type l0Wheel struct {
	mu lockrank.Mutex[lockrank.QueueWheel]

	slotMaxBytes int64
	maxParkTTLMS int64

	slots     [l0SlotCount]l0Slot
	farFuture []l0Entry          // items > 60s ahead or slot-overflow awaiting cold spill / promotion
	inTransit map[uint64]l0Entry // items detached by CollectDue* awaiting HeadWindow handoff
	// index maps ItemIDHash -> exact (slot, pos) for O(1) lookup and swap-remove.
	index map[uint64]l0Loc
	// byPtr indexes ItemIDHashes belonging to each PointerKey (including
	// farFuture and inTransit) so per-pointer operations are O(ptr's L0 items)
	// instead of scanning the entire shard wheel. Empty maps are deleted.
	byPtr map[PointerKey]map[uint64]struct{}
	count int64

	// Parked buckets indexed by PointerKey for O(1) update/unpark + scan for expiry.
	parked map[PointerKey]int64
}

func newL0Wheel(slotMaxBytes, maxParkTTLMS int64) *l0Wheel {
	if slotMaxBytes <= 0 {
		slotMaxBytes = DefaultL0SlotMaxBytes
	}
	if maxParkTTLMS <= 0 {
		maxParkTTLMS = DefaultMaxParkTTLMS
	}
	return &l0Wheel{
		slotMaxBytes: slotMaxBytes,
		maxParkTTLMS: maxParkTTLMS,
		inTransit:    make(map[uint64]l0Entry),
		index:        make(map[uint64]l0Loc),
		byPtr:        make(map[PointerKey]map[uint64]struct{}),
		parked:       make(map[PointerKey]int64),
	}
}

func l0SlotIndex(atMS int64) int {
	sec := atMS / 1000
	idx := int(sec % l0SlotCount)
	if idx < 0 {
		idx += l0SlotCount
	}
	return idx
}

func (w *l0Wheel) addByPtrLocked(ptr PointerKey, id uint64) {
	m := w.byPtr[ptr]
	if m == nil {
		m = make(map[uint64]struct{}, 4)
		w.byPtr[ptr] = m
	}
	m[id] = struct{}{}
}

func (w *l0Wheel) delByPtrLocked(ptr PointerKey, id uint64) {
	m := w.byPtr[ptr]
	if m == nil {
		return
	}
	delete(m, id)
	if len(m) == 0 {
		delete(w.byPtr, ptr)
	}
}

func (w *l0Wheel) getByLocLocked(id uint64, lc l0Loc) (l0Entry, bool) {
	switch lc.slot {
	case l0IndexInTransit:
		ent, ok := w.inTransit[id]
		return ent, ok
	case l0IndexFarFuture:
		if lc.pos >= 0 && lc.pos < len(w.farFuture) && w.farFuture[lc.pos].Entry.ItemIDHash == id {
			return w.farFuture[lc.pos], true
		}
		return l0Entry{}, false
	default:
		if lc.slot >= 0 && lc.slot < l0SlotCount {
			sl := &w.slots[lc.slot]
			if lc.pos >= 0 && lc.pos < len(sl.entries) && sl.entries[lc.pos].Entry.ItemIDHash == id {
				return sl.entries[lc.pos], true
			}
		}
		return l0Entry{}, false
	}
}

// removeFromStorageLocked swap-removes id from its current bucket (slot,
// farFuture, or inTransit) in O(1), keeping w.index[movedID].pos accurate.
// Caller is responsible for updating w.index[id], w.byPtr, and w.count.
func (w *l0Wheel) removeFromStorageLocked(id uint64, lc l0Loc) (l0Entry, bool) {
	switch lc.slot {
	case l0IndexInTransit:
		ent, exists := w.inTransit[id]
		if !exists {
			return l0Entry{}, false
		}
		delete(w.inTransit, id)
		return ent, true
	case l0IndexFarFuture:
		if lc.pos < 0 || lc.pos >= len(w.farFuture) || w.farFuture[lc.pos].Entry.ItemIDHash != id {
			return l0Entry{}, false
		}
		ent := w.farFuture[lc.pos]
		last := len(w.farFuture) - 1
		if lc.pos != last {
			moved := w.farFuture[last]
			w.farFuture[lc.pos] = moved
			w.index[moved.Entry.ItemIDHash] = l0Loc{slot: l0IndexFarFuture, pos: lc.pos}
		}
		w.farFuture[last] = l0Entry{}
		w.farFuture = w.farFuture[:last]
		return ent, true
	default:
		if lc.slot < 0 || lc.slot >= l0SlotCount {
			return l0Entry{}, false
		}
		sl := &w.slots[lc.slot]
		if lc.pos < 0 || lc.pos >= len(sl.entries) || sl.entries[lc.pos].Entry.ItemIDHash != id {
			return l0Entry{}, false
		}
		ent := sl.entries[lc.pos]
		sl.bytes -= int64(ent.Entry.EncodedLen) + 64
		if sl.bytes < 0 {
			sl.bytes = 0
		}
		last := len(sl.entries) - 1
		if lc.pos != last {
			moved := sl.entries[last]
			sl.entries[lc.pos] = moved
			w.index[moved.Entry.ItemIDHash] = l0Loc{slot: lc.slot, pos: lc.pos}
		}
		sl.entries[last] = l0Entry{}
		sl.entries = sl.entries[:last]
		return ent, true
	}
}

// Add inserts an entry into the L0 wheel (or far-future overflow list if
// farFuture is true or the target 1s slot exceeds slotMaxBytes).
// Returns (added, slotOverflowed).
func (w *l0Wheel) Add(ptr PointerKey, e hotEntry, farFuture bool) (added bool, overflowed bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if _, exists := w.index[e.ItemIDHash]; exists {
		return false, false
	}
	itemBytes := int64(e.EncodedLen) + 64
	if farFuture {
		pos := len(w.farFuture)
		w.farFuture = append(w.farFuture, l0Entry{Pointer: ptr, Entry: e, farFuture: true})
		w.index[e.ItemIDHash] = l0Loc{slot: l0IndexFarFuture, pos: pos}
		w.addByPtrLocked(ptr, e.ItemIDHash)
		w.count++
		return true, true
	}

	idx := l0SlotIndex(e.AtMS)
	sl := &w.slots[idx]
	if sl.bytes+itemBytes > w.slotMaxBytes && len(sl.entries) > 0 {
		pos := len(w.farFuture)
		w.farFuture = append(w.farFuture, l0Entry{Pointer: ptr, Entry: e, farFuture: true})
		w.index[e.ItemIDHash] = l0Loc{slot: l0IndexFarFuture, pos: pos}
		w.addByPtrLocked(ptr, e.ItemIDHash)
		w.count++
		return true, true
	}
	pos := len(sl.entries)
	sl.entries = append(sl.entries, l0Entry{Pointer: ptr, Entry: e})
	sl.bytes += itemBytes
	w.index[e.ItemIDHash] = l0Loc{slot: idx, pos: pos}
	w.addByPtrLocked(ptr, e.ItemIDHash)
	w.count++
	return true, false
}

// Has reports whether itemIDHash is currently in L0 or far-future DRAM staging.
func (w *l0Wheel) Has(itemIDHash uint64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.index[itemIDHash]
	return ok
}

// Get returns a copy of the L0 entry for itemIDHash if present (including
// far-future and in-transit entries).
func (w *l0Wheel) Get(itemIDHash uint64) (l0Entry, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	lc, ok := w.index[itemIDHash]
	if !ok {
		return l0Entry{}, false
	}
	return w.getByLocLocked(itemIDHash, lc)
}

// PeekForPointer returns a non-destructive snapshot of all L0 entries belonging
// to ptr whose AtMS lies within [fromMS, untilMS] (0 = unbounded).
func (w *l0Wheel) PeekForPointer(ptr PointerKey, fromMS, untilMS int64) []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	ids := w.byPtr[ptr]
	if len(ids) == 0 {
		return nil
	}
	out := make([]l0Entry, 0, len(ids))
	for id := range ids {
		lc, ok := w.index[id]
		if !ok {
			continue
		}
		ent, exists := w.getByLocLocked(id, lc)
		if !exists {
			continue
		}
		if fromMS != 0 && ent.Entry.AtMS < fromMS {
			continue
		}
		if untilMS != 0 && ent.Entry.AtMS > untilMS {
			continue
		}
		out = append(out, ent)
	}
	return out
}

// Remove deletes itemIDHash from L0 (including in-transit entries) in O(1) if
// present and returns its entry.
func (w *l0Wheel) Remove(itemIDHash uint64) (l0Entry, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	lc, ok := w.index[itemIDHash]
	if !ok {
		return l0Entry{}, false
	}
	delete(w.index, itemIDHash)
	ent, removed := w.removeFromStorageLocked(itemIDHash, lc)
	if !removed {
		return l0Entry{}, false
	}
	w.delByPtrLocked(ent.Pointer, itemIDHash)
	w.count--
	return ent, true
}

// HasEarlierForPointer reports whether L0 (including far-future and in-transit)
// holds any item for ptr strictly earlier than (atMS, itemIDHash).
func (w *l0Wheel) HasEarlierForPointer(ptr PointerKey, atMS int64, itemIDHash uint64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hasEarlierForPointerLocked(ptr, atMS, itemIDHash)
}

func (w *l0Wheel) hasEarlierForPointerLocked(ptr PointerKey, atMS int64, itemIDHash uint64) bool {
	ids := w.byPtr[ptr]
	if len(ids) == 0 {
		return false
	}
	for id := range ids {
		lc, ok := w.index[id]
		if !ok {
			continue
		}
		if ent, ok := w.getByLocLocked(id, lc); ok && hotEntryCompareKey(ent.Entry, atMS, itemIDHash) < 0 {
			return true
		}
	}
	return false
}

// RemoveIf atomically validates and deletes itemIDHash from L0 only when match
// returns true (and, if sequential is true, no earlier item for the same
// pointer exists in L0).
func (w *l0Wheel) RemoveIf(itemIDHash uint64, sequential bool, match func(l0Entry) bool) (l0Entry, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	lc, ok := w.index[itemIDHash]
	if !ok {
		return l0Entry{}, false
	}
	ent, exists := w.getByLocLocked(itemIDHash, lc)
	if !exists || (match != nil && !match(ent)) {
		return l0Entry{}, false
	}
	if sequential && w.hasEarlierForPointerLocked(ent.Pointer, ent.Entry.AtMS, ent.Entry.ItemIDHash) {
		return l0Entry{}, false
	}
	delete(w.index, itemIDHash)
	w.removeFromStorageLocked(itemIDHash, lc)
	w.delByPtrLocked(ent.Pointer, itemIDHash)
	w.count--
	return ent, true
}

// RemoveByPointer removes and returns all L0 entries belonging to ptr in
// O(ptr's L0 items) time.
func (w *l0Wheel) RemoveByPointer(ptr PointerKey) []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	ids := w.byPtr[ptr]
	if len(ids) == 0 {
		return nil
	}
	removed := make([]l0Entry, 0, len(ids))
	for id := range ids {
		lc, ok := w.index[id]
		if !ok {
			continue
		}
		delete(w.index, id)
		if ent, ok := w.removeFromStorageLocked(id, lc); ok {
			removed = append(removed, ent)
			w.count--
		}
	}
	delete(w.byPtr, ptr)
	return removed
}

// RemoveMatchingForPointer atomically removes and returns all L0 entries
// belonging to ptr matching pred in O(ptr's L0 items) time.
func (w *l0Wheel) RemoveMatchingForPointer(ptr PointerKey, pred func(l0Entry) bool) []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	ids := w.byPtr[ptr]
	if len(ids) == 0 {
		return nil
	}
	var removed []l0Entry
	for id := range ids {
		lc, ok := w.index[id]
		if !ok {
			continue
		}
		ent, exists := w.getByLocLocked(id, lc)
		if !exists || !pred(ent) {
			continue
		}
		delete(w.index, id)
		w.removeFromStorageLocked(id, lc)
		delete(ids, id)
		w.count--
		removed = append(removed, ent)
	}
	if len(ids) == 0 {
		delete(w.byPtr, ptr)
	}
	return removed
}

// RemoveMatching atomically removes and returns all L0 entries matching pred
// under a single QueueWheel lock without temporarily removing unrelated items.
func (w *l0Wheel) RemoveMatching(pred func(l0Entry) bool) []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	var removed []l0Entry
	for s := 0; s < l0SlotCount; s++ {
		sl := &w.slots[s]
		n := 0
		for i := range sl.entries {
			ent := sl.entries[i]
			if pred(ent) {
				removed = append(removed, ent)
				delete(w.index, ent.Entry.ItemIDHash)
				w.delByPtrLocked(ent.Pointer, ent.Entry.ItemIDHash)
				sl.bytes -= int64(ent.Entry.EncodedLen) + 64
				w.count--
			} else {
				sl.entries[n] = ent
				w.index[ent.Entry.ItemIDHash] = l0Loc{slot: s, pos: n}
				n++
			}
		}
		clear(sl.entries[n:])
		sl.entries = sl.entries[:n]
		if sl.bytes < 0 {
			sl.bytes = 0
		}
	}
	n := 0
	for i := range w.farFuture {
		ent := w.farFuture[i]
		if pred(ent) {
			removed = append(removed, ent)
			delete(w.index, ent.Entry.ItemIDHash)
			w.delByPtrLocked(ent.Pointer, ent.Entry.ItemIDHash)
			w.count--
		} else {
			w.farFuture[n] = ent
			w.index[ent.Entry.ItemIDHash] = l0Loc{slot: l0IndexFarFuture, pos: n}
			n++
		}
	}
	clear(w.farFuture[n:])
	w.farFuture = w.farFuture[:n]
	for id, ent := range w.inTransit {
		if pred(ent) {
			removed = append(removed, ent)
			delete(w.inTransit, id)
			delete(w.index, id)
			w.delByPtrLocked(ent.Pointer, id)
			w.count--
		}
	}
	return removed
}

// TakeInTransit atomically claims an in-transit entry previously detached by
// CollectDueL0 / CollectDueForPointer so it can be inserted into HeadWindow.
// Returns (zero, false) if a concurrent cancel or claim already removed it.
func (w *l0Wheel) TakeInTransit(itemIDHash uint64) (l0Entry, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	ent, ok := w.inTransit[itemIDHash]
	if !ok {
		return l0Entry{}, false
	}
	delete(w.inTransit, itemIDHash)
	delete(w.index, itemIDHash)
	w.delByPtrLocked(ent.Pointer, itemIDHash)
	w.count--
	return ent, true
}

// CollectDueL0 detaches all L0 entries with AtMS <= horizonMS into inTransit
// until TakeInTransit completes HeadWindow handoff (or Cancel removes them).
// Pure relative to horizonMS (reads no clock).
func (w *l0Wheel) CollectDueL0(horizonMS int64) []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.count == 0 {
		return nil
	}
	var due []l0Entry
	for s := 0; s < l0SlotCount; s++ {
		sl := &w.slots[s]
		if len(sl.entries) == 0 {
			continue
		}
		n := 0
		for i := range sl.entries {
			ent := sl.entries[i]
			if ent.Entry.AtMS <= horizonMS {
				due = append(due, ent)
				w.inTransit[ent.Entry.ItemIDHash] = ent
				w.index[ent.Entry.ItemIDHash] = l0Loc{slot: l0IndexInTransit}
				sl.bytes -= int64(ent.Entry.EncodedLen) + 64
			} else {
				sl.entries[n] = ent
				w.index[ent.Entry.ItemIDHash] = l0Loc{slot: s, pos: n}
				n++
			}
		}
		clear(sl.entries[n:])
		sl.entries = sl.entries[:n]
		if sl.bytes < 0 {
			sl.bytes = 0
		}
	}
	if len(w.farFuture) > 0 {
		n := 0
		for i := range w.farFuture {
			ent := w.farFuture[i]
			if ent.Entry.AtMS <= horizonMS {
				due = append(due, ent)
				w.inTransit[ent.Entry.ItemIDHash] = ent
				w.index[ent.Entry.ItemIDHash] = l0Loc{slot: l0IndexInTransit}
			} else {
				w.farFuture[n] = ent
				w.index[ent.Entry.ItemIDHash] = l0Loc{slot: l0IndexFarFuture, pos: n}
				n++
			}
		}
		clear(w.farFuture[n:])
		w.farFuture = w.farFuture[:n]
	}
	return due
}

// CollectDueForPointer detaches all L0 entries belonging to ptr whose
// AtMS <= horizonMS into inTransit until TakeInTransit completes handoff.
// Scans only ptr's indexed entries in O(ptr's L0 items) time.
func (w *l0Wheel) CollectDueForPointer(ptr PointerKey, horizonMS int64) []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	ids := w.byPtr[ptr]
	if len(ids) == 0 {
		return nil
	}
	var due []l0Entry
	for id := range ids {
		lc, ok := w.index[id]
		if !ok || lc.slot == l0IndexInTransit {
			continue
		}
		ent, exists := w.getByLocLocked(id, lc)
		if !exists || ent.Entry.AtMS > horizonMS {
			continue
		}
		if detached, ok := w.removeFromStorageLocked(id, lc); ok {
			w.inTransit[id] = detached
			w.index[id] = l0Loc{slot: l0IndexInTransit}
			due = append(due, detached)
		}
	}
	return due
}

// CollectSpillableFuture moves up to maxItems entries from the far-future /
// overflow list whose max(EnqueueLSN, LastMutLSN) <= persistedCommitLSN into
// inTransit (WITHOUT deleting from index or decrementing count) so concurrent
// checkpoints and cancels still observe them until ColdQueueStore.PutFuture
// succeeds and TakeInTransit completes the handoff.
func (w *l0Wheel) CollectSpillableFuture(maxItems int, persistedCommitLSN uint64) []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.farFuture) == 0 || maxItems <= 0 {
		return nil
	}
	var out []l0Entry
	n := 0
	for i := range w.farFuture {
		ent := w.farFuture[i]
		if len(out) < maxItems && ent.Entry.mutLSN() <= persistedCommitLSN {
			out = append(out, ent)
			w.inTransit[ent.Entry.ItemIDHash] = ent
			w.index[ent.Entry.ItemIDHash] = l0Loc{slot: l0IndexInTransit}
		} else {
			w.farFuture[n] = ent
			w.index[ent.Entry.ItemIDHash] = l0Loc{slot: l0IndexFarFuture, pos: n}
			n++
		}
	}
	clear(w.farFuture[n:])
	w.farFuture = w.farFuture[:n]
	return out
}

// PutBackInTransit returns an entry previously detached by CollectSpillableFuture
// back into farFuture if it is still inTransit (i.e. not removed by Cancel).
func (w *l0Wheel) PutBackInTransit(ent l0Entry) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.inTransit[ent.Entry.ItemIDHash]; !ok {
		return false
	}
	delete(w.inTransit, ent.Entry.ItemIDHash)
	pos := len(w.farFuture)
	w.farFuture = append(w.farFuture, ent)
	w.index[ent.Entry.ItemIDHash] = l0Loc{slot: l0IndexFarFuture, pos: pos}
	return true
}

// PopSpillableFuture pops up to maxItems entries from the far-future / overflow
// list whose max(EnqueueLSN, LastMutLSN) <= persistedCommitLSN.
func (w *l0Wheel) PopSpillableFuture(maxItems int, persistedCommitLSN uint64) []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.farFuture) == 0 || maxItems <= 0 {
		return nil
	}
	var out []l0Entry
	n := 0
	for i := range w.farFuture {
		ent := w.farFuture[i]
		if len(out) < maxItems && ent.Entry.mutLSN() <= persistedCommitLSN {
			out = append(out, ent)
			delete(w.index, ent.Entry.ItemIDHash)
			w.delByPtrLocked(ent.Pointer, ent.Entry.ItemIDHash)
			w.count--
		} else {
			w.farFuture[n] = ent
			w.index[ent.Entry.ItemIDHash] = l0Loc{slot: l0IndexFarFuture, pos: n}
			n++
		}
	}
	clear(w.farFuture[n:])
	w.farFuture = w.farFuture[:n]
	return out
}

// SnapshotEntries returns a shallow copy of all entries currently held in L0,
// far-future DRAM staging, and in-transit promotion handoff (used for
// checkpoint serialization).
func (w *l0Wheel) SnapshotEntries() []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]l0Entry, 0, w.count)
	for s := 0; s < l0SlotCount; s++ {
		out = append(out, w.slots[s].entries...)
	}
	out = append(out, w.farFuture...)
	for _, ent := range w.inTransit {
		out = append(out, ent)
	}
	return out
}

// Clear drops all L0, in-transit, and parked entries (returning removed entries
// so caller can free ArenaHandles).
func (w *l0Wheel) Clear() []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []l0Entry
	for s := 0; s < l0SlotCount; s++ {
		out = append(out, w.slots[s].entries...)
		w.slots[s].entries = nil
		w.slots[s].bytes = 0
	}
	out = append(out, w.farFuture...)
	w.farFuture = nil
	for _, ent := range w.inTransit {
		out = append(out, ent)
	}
	clear(w.inTransit)
	clear(w.index)
	clear(w.byPtr)
	w.count = 0
	clear(w.parked)
	return out
}

// Len returns total items held in L0 + far-future DRAM staging.
func (w *l0Wheel) Len() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.count
}

// SetParked records or updates a parked bucket wakeup deadline.
func (w *l0Wheel) SetParked(ptr PointerKey, wakeAtMS int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.parked[ptr] = wakeAtMS
}

// ClearParked removes ptr from the parked wakeup map.
func (w *l0Wheel) ClearParked(ptr PointerKey) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.parked[ptr]
	if ok {
		delete(w.parked, ptr)
	}
	return ok
}

// CollectExpiredParks returns all parked pointers whose WakeAtMS <= nowMS
// without mutating state (pure read relative to nowMS).
func (w *l0Wheel) CollectExpiredParks(nowMS int64) []PointerKey {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.parked) == 0 {
		return nil
	}
	var expired []PointerKey
	for ptr, wakeAtMS := range w.parked {
		if wakeAtMS <= nowMS {
			expired = append(expired, ptr)
		}
	}
	return expired
}

// ParkedByGroupScope returns all parked pointers whose Scope.L4 == groupScope.
func (w *l0Wheel) ParkedByGroupScope(groupScope [16]byte) []PointerKey {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.parked) == 0 {
		return nil
	}
	var out []PointerKey
	for ptr := range w.parked {
		if ptr.Scope.L4 == groupScope {
			out = append(out, ptr)
		}
	}
	return out
}

// SnapshotParked returns all parked (PointerKey, WakeAtMS) pairs.
func (w *l0Wheel) SnapshotParked() []parkEntry {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]parkEntry, 0, len(w.parked))
	for ptr, wakeAtMS := range w.parked {
		out = append(out, parkEntry{Pointer: ptr, WakeAtMS: wakeAtMS})
	}
	return out
}

// ParkedCount returns the number of currently parked pointers.
func (w *l0Wheel) ParkedCount() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return int64(len(w.parked))
}
