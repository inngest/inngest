package engine

import (
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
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

	// DefaultMaxL0PromoteBatch caps the number of L0 entries detached and
	// promoted per Table.PromoteDue call so large timer bursts cannot stall
	// maintenance ticks or foreground commits.
	DefaultMaxL0PromoteBatch = 4096

	// DefaultMaxParkTTLMS is the hard safety cap on bucket parking duration so
	// missed wakeups never strand a non-empty bucket.
	DefaultMaxParkTTLMS int64 = 5_000
)

// l0Entry is a future-scheduled item stored in the DRAM L0 wheel or far-future
// DRAM staging list until due or spilled into ColdQueueStore.PutFuture.
type l0Entry struct {
	Pointer queue.PointerKey
	Entry   hotEntry
	// farFuture is true when AtMS > NowMS + L0MaxHorizonMS at enqueue time
	// (candidate for spilling to ColdQueueStore.PutFuture once persisted-committed).
	farFuture bool
}

type l0Slot struct {
	entries []l0Entry
	bytes   int64
	// minAtMS is a conservative lower bound on entries[*].Entry.AtMS
	// (math.MaxInt64 when empty), allowing CollectDueL0Limit to skip non-due
	// slots in O(1). Recomputed exactly when a slot is scanned to completion.
	minAtMS int64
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
	farFuture []l0Entry                 // min-heap by Entry.AtMS of items > 60s ahead or slot-overflow awaiting cold spill / promotion
	inTransit map[queue.ItemKey]l0Entry // items detached by CollectDue* awaiting HeadWindow handoff
	// index maps ItemIDHash -> exact (slot, pos) for O(1) lookup and swap-remove.
	index map[queue.ItemKey]l0Loc
	// byPtr indexes ItemIDHashes belonging to each PointerKey (including
	// farFuture and inTransit) so per-pointer operations are O(ptr's L0 items)
	// instead of scanning the entire shard wheel. Empty maps are deleted.
	byPtr map[queue.PointerKey]map[queue.ItemKey]struct{}
	count int64

	// Parked buckets indexed by PointerKey + expiry min-heap + L4 group scope.
	parked parkedIndex
}

func newL0Wheel(slotMaxBytes, maxParkTTLMS int64) *l0Wheel {
	if slotMaxBytes <= 0 {
		slotMaxBytes = DefaultL0SlotMaxBytes
	}
	if maxParkTTLMS <= 0 {
		maxParkTTLMS = DefaultMaxParkTTLMS
	}
	w := &l0Wheel{
		slotMaxBytes: slotMaxBytes,
		maxParkTTLMS: maxParkTTLMS,
		inTransit:    make(map[queue.ItemKey]l0Entry),
		index:        make(map[queue.ItemKey]l0Loc),
		byPtr:        make(map[queue.PointerKey]map[queue.ItemKey]struct{}),
	}
	for s := 0; s < l0SlotCount; s++ {
		w.slots[s].minAtMS = math.MaxInt64
	}
	return w
}

func l0SlotIndex(atMS int64) int {
	sec := atMS / 1000
	idx := int(sec % l0SlotCount)
	if idx < 0 {
		idx += l0SlotCount
	}
	return idx
}

func (w *l0Wheel) addByPtrLocked(ptr queue.PointerKey, id queue.ItemKey) {
	m := w.byPtr[ptr]
	if m == nil {
		m = make(map[queue.ItemKey]struct{}, 4)
		w.byPtr[ptr] = m
	}
	m[id] = struct{}{}
}

func (w *l0Wheel) delByPtrLocked(ptr queue.PointerKey, id queue.ItemKey) {
	m := w.byPtr[ptr]
	if m == nil {
		return
	}
	delete(m, id)
	if len(m) == 0 {
		delete(w.byPtr, ptr)
	}
}

func (w *l0Wheel) getByLocLocked(id queue.ItemKey, lc l0Loc) (l0Entry, bool) {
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

func (w *l0Wheel) farFutureSwapLocked(i, j int) {
	a, b := w.farFuture[i], w.farFuture[j]
	w.farFuture[i], w.farFuture[j] = b, a
	w.index[b.Entry.ItemIDHash] = l0Loc{slot: l0IndexFarFuture, pos: i}
	w.index[a.Entry.ItemIDHash] = l0Loc{slot: l0IndexFarFuture, pos: j}
}

func (w *l0Wheel) farFutureSiftUpLocked(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if w.farFuture[i].Entry.AtMS >= w.farFuture[p].Entry.AtMS {
			break
		}
		w.farFutureSwapLocked(i, p)
		i = p
	}
}

func (w *l0Wheel) farFutureSiftDownLocked(i int) bool {
	start := i
	n := len(w.farFuture)
	for {
		left := 2*i + 1
		if left >= n {
			break
		}
		smallest := left
		if right := left + 1; right < n && w.farFuture[right].Entry.AtMS < w.farFuture[left].Entry.AtMS {
			smallest = right
		}
		if w.farFuture[i].Entry.AtMS <= w.farFuture[smallest].Entry.AtMS {
			break
		}
		w.farFutureSwapLocked(i, smallest)
		i = smallest
	}
	return i > start
}

func (w *l0Wheel) farFutureHeapPushLocked(ent l0Entry) {
	pos := len(w.farFuture)
	w.farFuture = append(w.farFuture, ent)
	w.index[ent.Entry.ItemIDHash] = l0Loc{slot: l0IndexFarFuture, pos: pos}
	w.farFutureSiftUpLocked(pos)
}

func (w *l0Wheel) farFutureHeapRemoveAtLocked(pos int) l0Entry {
	ent := w.farFuture[pos]
	last := len(w.farFuture) - 1
	if pos != last {
		moved := w.farFuture[last]
		w.farFuture[pos] = moved
		w.index[moved.Entry.ItemIDHash] = l0Loc{slot: l0IndexFarFuture, pos: pos}
	}
	w.farFuture[last] = l0Entry{}
	w.farFuture = w.farFuture[:last]
	if pos < len(w.farFuture) {
		if !w.farFutureSiftDownLocked(pos) {
			w.farFutureSiftUpLocked(pos)
		}
	}
	return ent
}

func (w *l0Wheel) farFutureHeapInitLocked() {
	n := len(w.farFuture)
	for i := n/2 - 1; i >= 0; i-- {
		w.farFutureSiftDownLocked(i)
	}
}

// removeFromStorageLocked removes id from its current bucket (slot in O(1),
// farFuture heap in O(log F), or inTransit in O(1)), keeping w.index[movedID].pos
// accurate. Caller is responsible for updating w.index[id], w.byPtr, and w.count.
func (w *l0Wheel) removeFromStorageLocked(id queue.ItemKey, lc l0Loc) (l0Entry, bool) {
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
		return w.farFutureHeapRemoveAtLocked(lc.pos), true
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
		if len(sl.entries) == 0 {
			sl.minAtMS = math.MaxInt64
		}
		return ent, true
	}
}

// Add inserts an entry into the L0 wheel (or far-future overflow heap if
// farFuture is true or the target 1s slot exceeds slotMaxBytes).
// Returns (added, slotOverflowed).
func (w *l0Wheel) Add(ptr queue.PointerKey, e hotEntry, farFuture bool) (added bool, overflowed bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if _, exists := w.index[e.ItemIDHash]; exists {
		return false, false
	}
	itemBytes := int64(e.EncodedLen) + 64
	if farFuture {
		w.farFutureHeapPushLocked(l0Entry{Pointer: ptr, Entry: e, farFuture: true})
		w.addByPtrLocked(ptr, e.ItemIDHash)
		w.count++
		return true, true
	}

	idx := l0SlotIndex(e.AtMS)
	sl := &w.slots[idx]
	if sl.bytes+itemBytes > w.slotMaxBytes && len(sl.entries) > 0 {
		w.farFutureHeapPushLocked(l0Entry{Pointer: ptr, Entry: e, farFuture: true})
		w.addByPtrLocked(ptr, e.ItemIDHash)
		w.count++
		return true, true
	}
	pos := len(sl.entries)
	if pos == 0 || e.AtMS < sl.minAtMS {
		sl.minAtMS = e.AtMS
	}
	sl.entries = append(sl.entries, l0Entry{Pointer: ptr, Entry: e})
	sl.bytes += itemBytes
	w.index[e.ItemIDHash] = l0Loc{slot: idx, pos: pos}
	w.addByPtrLocked(ptr, e.ItemIDHash)
	w.count++
	return true, false
}

// Has reports whether itemIDHash is currently in L0 or far-future DRAM staging.
func (w *l0Wheel) Has(itemIDHash queue.ItemKey) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.index[itemIDHash]
	return ok
}

// Get returns a copy of the L0 entry for itemIDHash if present (including
// far-future and in-transit entries).
func (w *l0Wheel) Get(itemIDHash queue.ItemKey) (l0Entry, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	lc, ok := w.index[itemIDHash]
	if !ok {
		return l0Entry{}, false
	}
	return w.getByLocLocked(itemIDHash, lc)
}

// WithEntry invokes fn with a copy of the L0 entry for itemIDHash while
// QueueWheel is locked so concurrent Remove/Cancel cannot free its ArenaHandle
// before fn finishes inspecting it.
func (w *l0Wheel) WithEntry(itemIDHash queue.ItemKey, fn func(l0Entry)) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	lc, ok := w.index[itemIDHash]
	if !ok {
		return false
	}
	ent, exists := w.getByLocLocked(itemIDHash, lc)
	if !exists {
		return false
	}
	fn(ent)
	return true
}

// PeekForPointer returns a non-destructive snapshot of all L0 entries belonging
// to ptr whose AtMS lies within [fromMS, untilMS] (0 = unbounded).
func (w *l0Wheel) PeekForPointer(ptr queue.PointerKey, fromMS, untilMS int64) []l0Entry {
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
func (w *l0Wheel) Remove(itemIDHash queue.ItemKey) (l0Entry, bool) {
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
// contains any item for ptr strictly earlier than (atMS, itemIDHash).
func (w *l0Wheel) HasEarlierForPointer(ptr queue.PointerKey, atMS int64, itemIDHash queue.ItemKey) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hasEarlierForPointerLocked(ptr, atMS, itemIDHash)
}

func (w *l0Wheel) hasEarlierForPointerLocked(ptr queue.PointerKey, atMS int64, itemIDHash queue.ItemKey) bool {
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
func (w *l0Wheel) RemoveIf(itemIDHash queue.ItemKey, sequential bool, match func(l0Entry) bool) (l0Entry, bool) {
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
func (w *l0Wheel) RemoveByPointer(ptr queue.PointerKey) []l0Entry {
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
func (w *l0Wheel) RemoveMatchingForPointer(ptr queue.PointerKey, pred func(l0Entry) bool) []l0Entry {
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
		minAt := int64(math.MaxInt64)
		for i := range sl.entries {
			ent := sl.entries[i]
			if pred(ent) {
				removed = append(removed, ent)
				delete(w.index, ent.Entry.ItemIDHash)
				w.delByPtrLocked(ent.Pointer, ent.Entry.ItemIDHash)
				sl.bytes -= int64(ent.Entry.EncodedLen) + 64
				w.count--
			} else {
				if ent.Entry.AtMS < minAt {
					minAt = ent.Entry.AtMS
				}
				sl.entries[n] = ent
				w.index[ent.Entry.ItemIDHash] = l0Loc{slot: s, pos: n}
				n++
			}
		}
		clear(sl.entries[n:])
		sl.entries = sl.entries[:n]
		sl.minAtMS = minAt
		if sl.bytes < 0 {
			sl.bytes = 0
		}
	}
	n := 0
	ffRemoved := false
	for i := range w.farFuture {
		ent := w.farFuture[i]
		if pred(ent) {
			removed = append(removed, ent)
			delete(w.index, ent.Entry.ItemIDHash)
			w.delByPtrLocked(ent.Pointer, ent.Entry.ItemIDHash)
			w.count--
			ffRemoved = true
		} else {
			w.farFuture[n] = ent
			w.index[ent.Entry.ItemIDHash] = l0Loc{slot: l0IndexFarFuture, pos: n}
			n++
		}
	}
	clear(w.farFuture[n:])
	w.farFuture = w.farFuture[:n]
	if ffRemoved {
		w.farFutureHeapInitLocked()
	}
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
func (w *l0Wheel) TakeInTransit(itemIDHash queue.ItemKey) (l0Entry, bool) {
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

// TakeInTransitBatch atomically claims all ids that are still present in
// inTransit under a single QueueWheel lock, appending claimed entries to dst.
// Any id concurrently canceled or already claimed is skipped.
func (w *l0Wheel) TakeInTransitBatch(ids []queue.ItemKey, dst []l0Entry) []l0Entry {
	if len(ids) == 0 {
		return dst
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range ids {
		ent, ok := w.inTransit[id]
		if !ok {
			continue
		}
		delete(w.inTransit, id)
		delete(w.index, id)
		w.delByPtrLocked(ent.Pointer, id)
		w.count--
		dst = append(dst, ent)
	}
	return dst
}

// CollectDueL0 detaches all L0 entries with AtMS <= horizonMS into inTransit
// until TakeInTransit completes HeadWindow handoff (or Cancel removes them).
// Pure relative to horizonMS (reads no clock).
func (w *l0Wheel) CollectDueL0(horizonMS int64) []l0Entry {
	return w.CollectDueL0Limit(horizonMS, 0)
}

// CollectDueL0Limit detaches up to maxItems (unlimited when maxItems <= 0)
// L0 entries with AtMS <= horizonMS into inTransit until TakeInTransit
// completes HeadWindow handoff (or Cancel removes them).
// Pure relative to horizonMS (reads no clock).
func (w *l0Wheel) CollectDueL0Limit(horizonMS int64, maxItems int) []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.count == 0 {
		return nil
	}
	var due []l0Entry
	for s := 0; s < l0SlotCount; s++ {
		if maxItems > 0 && len(due) >= maxItems {
			return due
		}
		sl := &w.slots[s]
		if len(sl.entries) == 0 || sl.minAtMS > horizonMS {
			continue
		}
		minAt := int64(math.MaxInt64)
		stoppedEarly := false
		for i := 0; i < len(sl.entries); {
			if maxItems > 0 && len(due) >= maxItems {
				stoppedEarly = true
				break
			}
			ent := sl.entries[i]
			if ent.Entry.AtMS <= horizonMS {
				due = append(due, ent)
				w.inTransit[ent.Entry.ItemIDHash] = ent
				w.index[ent.Entry.ItemIDHash] = l0Loc{slot: l0IndexInTransit}
				sl.bytes -= int64(ent.Entry.EncodedLen) + 64
				last := len(sl.entries) - 1
				if i != last {
					moved := sl.entries[last]
					sl.entries[i] = moved
					w.index[moved.Entry.ItemIDHash] = l0Loc{slot: s, pos: i}
				}
				sl.entries[last] = l0Entry{}
				sl.entries = sl.entries[:last]
			} else {
				if ent.Entry.AtMS < minAt {
					minAt = ent.Entry.AtMS
				}
				i++
			}
		}
		if sl.bytes < 0 {
			sl.bytes = 0
		}
		if len(sl.entries) == 0 {
			sl.minAtMS = math.MaxInt64
		} else if !stoppedEarly {
			sl.minAtMS = minAt
		}
		if stoppedEarly {
			return due
		}
	}
	for len(w.farFuture) > 0 && w.farFuture[0].Entry.AtMS <= horizonMS {
		if maxItems > 0 && len(due) >= maxItems {
			break
		}
		ent := w.farFutureHeapRemoveAtLocked(0)
		due = append(due, ent)
		w.inTransit[ent.Entry.ItemIDHash] = ent
		w.index[ent.Entry.ItemIDHash] = l0Loc{slot: l0IndexInTransit}
	}
	return due
}

// CollectDueForPointer detaches all L0 entries belonging to ptr whose
// AtMS <= horizonMS into inTransit until TakeInTransit completes handoff.
// Scans only ptr's indexed entries in O(ptr's L0 items) time.
func (w *l0Wheel) CollectDueForPointer(ptr queue.PointerKey, horizonMS int64) []l0Entry {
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
		// finalize jobs F never spill.  see spillPointerUpToLocked.
		if len(out) < maxItems && ent.Entry.mutLSN() <= persistedCommitLSN && !queue.IsFinalizePointer(ent.Pointer) {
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
	if len(out) > 0 {
		w.farFutureHeapInitLocked()
	}
	return out
}

// PutBackInTransit returns an entry previously detached by CollectSpillableFuture
// back into farFuture if it is still inTransit (i.e. not removed by Cancel).
func (w *l0Wheel) PutBackInTransit(ent l0Entry) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	cur, ok := w.inTransit[ent.Entry.ItemIDHash]
	if !ok {
		return false
	}
	delete(w.inTransit, ent.Entry.ItemIDHash)
	cur.farFuture = true
	w.farFutureHeapPushLocked(cur)
	return true
}

// PutBackInTransitToL0 returns an unclaimed in-transit entry previously detached
// by CollectDueL0Limit back to its L0 slot (or farFuture heap if ent.farFuture
// is true or the target slot would exceed slotMaxBytes) if still inTransit.
func (w *l0Wheel) PutBackInTransitToL0(ent l0Entry) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.putBackInTransitToL0Locked(ent)
}

// PutBackInTransitToL0Batch returns a slice of unclaimed in-transit entries
// back to their L0 slots or farFuture heap under a single QueueWheel lock.
func (w *l0Wheel) PutBackInTransitToL0Batch(entries []l0Entry) int {
	if len(entries) == 0 {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	returned := 0
	for i := range entries {
		if w.putBackInTransitToL0Locked(entries[i]) {
			returned++
		}
	}
	return returned
}

func (w *l0Wheel) putBackInTransitToL0Locked(ent l0Entry) bool {
	cur, ok := w.inTransit[ent.Entry.ItemIDHash]
	if !ok {
		return false
	}
	delete(w.inTransit, ent.Entry.ItemIDHash)
	if cur.farFuture {
		w.farFutureHeapPushLocked(cur)
		return true
	}
	idx := l0SlotIndex(cur.Entry.AtMS)
	sl := &w.slots[idx]
	itemBytes := int64(cur.Entry.EncodedLen) + 64
	if sl.bytes+itemBytes > w.slotMaxBytes && len(sl.entries) > 0 {
		cur.farFuture = true
		w.farFutureHeapPushLocked(cur)
		return true
	}
	pos := len(sl.entries)
	if pos == 0 || cur.Entry.AtMS < sl.minAtMS {
		sl.minAtMS = cur.Entry.AtMS
	}
	sl.entries = append(sl.entries, cur)
	sl.bytes += itemBytes
	w.index[cur.Entry.ItemIDHash] = l0Loc{slot: idx, pos: pos}
	return true
}

// SnapshotEntries returns a shallow copy of all entries currently stored in L0,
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
		w.slots[s].minAtMS = math.MaxInt64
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
	w.parked.Clear()
	return out
}

// Len returns total items stored in L0 + far-future DRAM staging.
func (w *l0Wheel) Len() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.count
}

// SetParked records or updates a parked bucket wakeup deadline.
func (w *l0Wheel) SetParked(ptr queue.PointerKey, wakeAtMS int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.parked.Set(ptr, wakeAtMS)
}

// ClearParked removes ptr from the parked wakeup index.
func (w *l0Wheel) ClearParked(ptr queue.PointerKey) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.parked.Delete(ptr)
}

// CollectExpiredParks returns all parked pointers whose WakeAtMS <= nowMS
// without mutating state (pure read relative to nowMS).
func (w *l0Wheel) CollectExpiredParks(nowMS int64) []queue.PointerKey {
	return w.CollectExpiredParksLimit(nowMS, 0)
}

// CollectExpiredParksLimit returns up to maxItems earliest parked pointers
// whose WakeAtMS <= nowMS (all if maxItems <= 0) without mutating state
// (pure read relative to nowMS).
func (w *l0Wheel) CollectExpiredParksLimit(nowMS int64, maxItems int) []queue.PointerKey {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.parked.CollectExpired(nowMS, maxItems)
}

// ParkedByGroupScope returns all parked pointers whose Scope.L4 == groupScope.
func (w *l0Wheel) ParkedByGroupScope(groupScope [16]byte) []queue.PointerKey {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.parked.ByGroupScope(groupScope)
}

// ParkedCount returns the number of currently parked pointers.
func (w *l0Wheel) ParkedCount() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.parked.Len()
}
