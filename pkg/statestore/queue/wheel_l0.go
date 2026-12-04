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

// l0Wheel implements the 60 x 1s DRAM L0 timing wheel (5s..60s) with per-slot
// byte-cap overflow tracking plus the parked-bucket wakeup wheel enforcing
// MaxParkTTLMS.
type l0Wheel struct {
	mu lockrank.Mutex[lockrank.QueueWheel]

	slotMaxBytes int64
	maxParkTTLMS int64

	slots     [l0SlotCount]l0Slot
	farFuture []l0Entry           // items > 60s ahead or slot-overflow awaiting cold spill / promotion
	inTransit map[uint64]l0Entry  // items detached by CollectDue* awaiting HeadWindow handoff
	// index maps ItemIDHash -> slot index ([0..59] for wheel, -1 for farFuture, -2 for inTransit)
	index map[uint64]int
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
		index:        make(map[uint64]int),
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
		w.farFuture = append(w.farFuture, l0Entry{Pointer: ptr, Entry: e, farFuture: true})
		w.index[e.ItemIDHash] = -1
		w.count++
		return true, true
	}

	idx := l0SlotIndex(e.AtMS)
	sl := &w.slots[idx]
	if sl.bytes+itemBytes > w.slotMaxBytes && len(sl.entries) > 0 {
		w.farFuture = append(w.farFuture, l0Entry{Pointer: ptr, Entry: e, farFuture: true})
		w.index[e.ItemIDHash] = -1
		w.count++
		return true, true
	}
	sl.entries = append(sl.entries, l0Entry{Pointer: ptr, Entry: e})
	sl.bytes += itemBytes
	w.index[e.ItemIDHash] = idx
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

// Remove deletes itemIDHash from L0 (including in-transit entries) if present
// and returns its entry.
func (w *l0Wheel) Remove(itemIDHash uint64) (l0Entry, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	idx, ok := w.index[itemIDHash]
	if !ok {
		return l0Entry{}, false
	}
	delete(w.index, itemIDHash)
	if idx == l0IndexInTransit {
		ent, exists := w.inTransit[itemIDHash]
		if !exists {
			return l0Entry{}, false
		}
		delete(w.inTransit, itemIDHash)
		w.count--
		return ent, true
	}
	if idx == l0IndexFarFuture {
		for i := range w.farFuture {
			if w.farFuture[i].Entry.ItemIDHash == itemIDHash {
				ent := w.farFuture[i]
				last := len(w.farFuture) - 1
				w.farFuture[i] = w.farFuture[last]
				w.farFuture[last] = l0Entry{}
				w.farFuture = w.farFuture[:last]
				w.count--
				return ent, true
			}
		}
		return l0Entry{}, false
	}
	sl := &w.slots[idx]
	for i := range sl.entries {
		if sl.entries[i].Entry.ItemIDHash == itemIDHash {
			ent := sl.entries[i]
			itemBytes := int64(ent.Entry.EncodedLen) + 64
			sl.bytes -= itemBytes
			if sl.bytes < 0 {
				sl.bytes = 0
			}
			last := len(sl.entries) - 1
			sl.entries[i] = sl.entries[last]
			sl.entries[last] = l0Entry{}
			sl.entries = sl.entries[:last]
			w.count--
			return ent, true
		}
	}
	return l0Entry{}, false
}

// HasEarlierForPointer reports whether L0 (including far-future and in-transit)
// holds any item for ptr strictly earlier than (atMS, itemIDHash).
func (w *l0Wheel) HasEarlierForPointer(ptr PointerKey, atMS int64, itemIDHash uint64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hasEarlierForPointerLocked(ptr, atMS, itemIDHash)
}

func (w *l0Wheel) hasEarlierForPointerLocked(ptr PointerKey, atMS int64, itemIDHash uint64) bool {
	if w.count == 0 {
		return false
	}
	for s := 0; s < l0SlotCount; s++ {
		for _, ent := range w.slots[s].entries {
			if ent.Pointer == ptr && hotEntryCompareKey(ent.Entry, atMS, itemIDHash) < 0 {
				return true
			}
		}
	}
	for _, ent := range w.farFuture {
		if ent.Pointer == ptr && hotEntryCompareKey(ent.Entry, atMS, itemIDHash) < 0 {
			return true
		}
	}
	for _, ent := range w.inTransit {
		if ent.Pointer == ptr && hotEntryCompareKey(ent.Entry, atMS, itemIDHash) < 0 {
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
	idx, ok := w.index[itemIDHash]
	if !ok {
		return l0Entry{}, false
	}
	if idx == l0IndexInTransit {
		ent, exists := w.inTransit[itemIDHash]
		if !exists || (match != nil && !match(ent)) {
			return l0Entry{}, false
		}
		if sequential && w.hasEarlierForPointerLocked(ent.Pointer, ent.Entry.AtMS, ent.Entry.ItemIDHash) {
			return l0Entry{}, false
		}
		delete(w.index, itemIDHash)
		delete(w.inTransit, itemIDHash)
		w.count--
		return ent, true
	}
	if idx == l0IndexFarFuture {
		for i := range w.farFuture {
			if w.farFuture[i].Entry.ItemIDHash == itemIDHash {
				ent := w.farFuture[i]
				if match != nil && !match(ent) {
					return l0Entry{}, false
				}
				if sequential && w.hasEarlierForPointerLocked(ent.Pointer, ent.Entry.AtMS, ent.Entry.ItemIDHash) {
					return l0Entry{}, false
				}
				delete(w.index, itemIDHash)
				last := len(w.farFuture) - 1
				w.farFuture[i] = w.farFuture[last]
				w.farFuture[last] = l0Entry{}
				w.farFuture = w.farFuture[:last]
				w.count--
				return ent, true
			}
		}
		return l0Entry{}, false
	}
	sl := &w.slots[idx]
	for i := range sl.entries {
		if sl.entries[i].Entry.ItemIDHash == itemIDHash {
			ent := sl.entries[i]
			if match != nil && !match(ent) {
				return l0Entry{}, false
			}
			if sequential && w.hasEarlierForPointerLocked(ent.Pointer, ent.Entry.AtMS, ent.Entry.ItemIDHash) {
				return l0Entry{}, false
			}
			delete(w.index, itemIDHash)
			itemBytes := int64(ent.Entry.EncodedLen) + 64
			sl.bytes -= itemBytes
			if sl.bytes < 0 {
				sl.bytes = 0
			}
			last := len(sl.entries) - 1
			sl.entries[i] = sl.entries[last]
			sl.entries[last] = l0Entry{}
			sl.entries = sl.entries[:last]
			w.count--
			return ent, true
		}
	}
	return l0Entry{}, false
}

// RemoveByPointer removes and returns all L0 entries belonging to ptr.
func (w *l0Wheel) RemoveByPointer(ptr PointerKey) []l0Entry {
	return w.RemoveMatching(func(ent l0Entry) bool {
		return ent.Pointer == ptr
	})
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
				sl.bytes -= int64(ent.Entry.EncodedLen) + 64
				w.count--
			} else {
				sl.entries[n] = ent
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
			w.count--
		} else {
			w.farFuture[n] = ent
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
				w.index[ent.Entry.ItemIDHash] = l0IndexInTransit
				sl.bytes -= int64(ent.Entry.EncodedLen) + 64
			} else {
				sl.entries[n] = ent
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
				w.index[ent.Entry.ItemIDHash] = l0IndexInTransit
			} else {
				w.farFuture[n] = ent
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
func (w *l0Wheel) CollectDueForPointer(ptr PointerKey, horizonMS int64) []l0Entry {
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
			if ent.Pointer == ptr && ent.Entry.AtMS <= horizonMS {
				due = append(due, ent)
				w.inTransit[ent.Entry.ItemIDHash] = ent
				w.index[ent.Entry.ItemIDHash] = l0IndexInTransit
				sl.bytes -= int64(ent.Entry.EncodedLen) + 64
			} else {
				sl.entries[n] = ent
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
			if ent.Pointer == ptr && ent.Entry.AtMS <= horizonMS {
				due = append(due, ent)
				w.inTransit[ent.Entry.ItemIDHash] = ent
				w.index[ent.Entry.ItemIDHash] = l0IndexInTransit
			} else {
				w.farFuture[n] = ent
				n++
			}
		}
		clear(w.farFuture[n:])
		w.farFuture = w.farFuture[:n]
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
			w.index[ent.Entry.ItemIDHash] = l0IndexInTransit
		} else {
			w.farFuture[n] = ent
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
	w.farFuture = append(w.farFuture, ent)
	w.index[ent.Entry.ItemIDHash] = l0IndexFarFuture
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
			w.count--
		} else {
			w.farFuture[n] = ent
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
