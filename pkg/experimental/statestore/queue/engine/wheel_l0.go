package engine

import (
	"math"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// L0ImmediateHorizonMS is the 5-second lookahead threshold below which items
	// enqueue directly into a pointer's HeadWindow instead of the L0 wheel,
	// avoiding an extra L0->HeadWindow promotion hop for imminent work.
	// Higher: fewer L0 promotions for short retries, at the cost of more
	// non-due items sitting in HeadWindow and competing for K_hot slots.
	// Lower: keeps HeadWindow tightly focused on due items, at the cost of more
	// L0 wheel churn for 1-5s delayed retries.
	L0ImmediateHorizonMS int64 = 5_000

	// L0MaxHorizonMS is the 60-second horizon covered by the 60 × 1s DRAM L0
	// timing wheel; items scheduled further ahead spill directly to the cold
	// timing wheel once persisted-committed.
	// Higher: avoids cold wheel writes for medium-delay timers, at the cost of
	// higher DRAM arena consumption for non-imminent items.
	// Lower: offloads delayed items to cold storage sooner, at the cost of extra
	// cold wheel write/cascade IOPS for sub-minute retries.
	L0MaxHorizonMS int64 = 60_000

	// l0SlotCount is the number of 1-second buckets in the DRAM L0 timing wheel.
	l0SlotCount = 60

	// l0IndexFarFuture and l0IndexInTransit are sentinel slot values on l0Node.
	l0IndexFarFuture int16 = -1
	l0IndexInTransit int16 = -2

	// l0CompactMinNodes is the minimum slab length before CompactIfSparse
	// reclaims sparse backing storage.
	l0CompactMinNodes = 4096

	// DefaultL0SlotMaxBytes caps DRAM bytes stored in any single 1-second L0
	// wheel slot (4 MiB) before overflow entries route to ColdQueueStore.PutFuture.
	// Prevents thundering-herd scheduled spikes targeting one timestamp from
	// blowing out the hot arena (worst-case 60 slots × 4 MiB = 240 MiB).
	// Higher: absorbs larger same-second scheduled spikes in DRAM without cold
	// round-trips, at the cost of higher peak arena usage during spikes.
	// Lower: spills scheduled bursts to cold sooner, at the cost of extra cold
	// wheel write/read IOPS on bursty second boundaries.
	DefaultL0SlotMaxBytes int64 = 4 << 20

	// DefaultMaxL0PromoteBatch caps how many due L0 entries one Table.PromoteDue
	// call detaches and promotes (4,096) so massive timer bursts cannot stall
	// leader maintenance ticks or foreground commits.
	// Higher: drains giant same-second timer spikes in fewer leader ticks, at
	// the cost of longer per-tick lock holds and tail-latency spikes.
	// Lower: smoother foreground latency during timer storms, at the cost of
	// taking more 50ms leader intervals to promote a large due spike.
	DefaultMaxL0PromoteBatch = 4096

	// DefaultMaxParkTTLMS is the hard upper bound on bucket parking duration
	// (5s) so missed wakeups or clock edge cases can never strand a non-empty
	// parked pointer indefinitely.
	// Higher: fewer periodic unpark checks for long-paused concurrency buckets,
	// at the cost of longer recovery delay if an explicit wake is missed.
	// Lower: faster safety-net re-checks, at the cost of more redundant unpark
	// wakeups when buckets are legitimately rate-limited.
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

// l0Node is a pointer-free slab node stored in l0Wheel.nodes using 1-based
// uint32 node indices (0 = null) so all per-pointer membership lists, wheel
// slots, far-future heap entries, and in-transit handoffs avoid per-pointer
// inner maps and Go GC pointer scanning.
type l0Node struct {
	entry    l0Entry
	pos      int32  // index within slots[slot].entries or farFuture (unused when inTransit)
	ptrPrev  uint32 // 1-based previous nodeIdx in byPtrHead[entry.Pointer] list (0 = head)
	ptrNext  uint32 // 1-based next nodeIdx in byPtrHead[entry.Pointer] list (0 = tail)
	nextFree uint32 // 1-based next nodeIdx on free list when !active (0 = end)
	slot     int16  // [0..59] for wheel, l0IndexFarFuture (-1), or l0IndexInTransit (-2)
	active   bool
}

type l0Slot struct {
	entries []uint32 // 1-based nodeIdx references into l0Wheel.nodes
	bytes   int64
	// minAtMS is a conservative lower bound on entries[*].Entry.AtMS
	// (math.MaxInt64 when empty), allowing CollectDueL0Limit to skip non-due
	// slots in O(1). Recomputed exactly when a slot is scanned to completion.
	minAtMS int64
}

type l0HeapRef struct {
	atMS    int64
	nodeIdx uint32
}

// l0Wheel implements the 60 x 1s DRAM L0 timing wheel (5s..60s) with per-slot
// byte-cap overflow tracking plus the parked-bucket wakeup wheel enforcing
// MaxParkTTLMS.
type l0Wheel struct {
	mu lockrank.Mutex[lockrank.QueueWheel]

	slotMaxBytes int64
	maxParkTTLMS int64

	nodes          []l0Node
	freeHead       uint32
	activeNodes    int
	inTransitCount int

	slots     [l0SlotCount]l0Slot
	farFuture []l0HeapRef // min-heap by atMS of items > 60s ahead or slot-overflow awaiting cold spill / promotion
	// index maps ItemIDHash -> 1-based nodeIdx in nodes (zero Go pointers / GC-noscan).
	index map[queue.ItemKey]uint32
	// byPtrHead maps PointerKey -> 1-based head nodeIdx of an intrusive
	// doubly-linked list across nodes (including farFuture and inTransit) so
	// per-pointer operations are O(ptr's L0 items) with zero inner maps.
	byPtrHead map[queue.PointerKey]uint32
	count     int64

	// Parked buckets indexed by PointerKey + expiry min-heap + L4 group scope.
	parked      parkedIndex
	parkedCount atomic.Int64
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
		index:        make(map[queue.ItemKey]uint32),
		byPtrHead:    make(map[queue.PointerKey]uint32),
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

func (w *l0Wheel) allocNodeLocked(ent l0Entry) uint32 {
	var idx uint32
	if w.freeHead != 0 {
		idx = w.freeHead
		nd := &w.nodes[idx-1]
		w.freeHead = nd.nextFree
		*nd = l0Node{
			entry:  ent,
			active: true,
		}
	} else {
		w.nodes = append(w.nodes, l0Node{
			entry:  ent,
			active: true,
		})
		idx = uint32(len(w.nodes))
	}
	w.activeNodes++
	return idx
}

func (w *l0Wheel) freeNodeLocked(idx uint32) {
	nd := &w.nodes[idx-1]
	*nd = l0Node{
		nextFree: w.freeHead,
	}
	w.freeHead = idx
	w.activeNodes--
}

func (w *l0Wheel) linkByPtrLocked(idx uint32) {
	nd := &w.nodes[idx-1]
	ptr := nd.entry.Pointer
	oldHead := w.byPtrHead[ptr]
	nd.ptrPrev = 0
	nd.ptrNext = oldHead
	if oldHead != 0 {
		w.nodes[oldHead-1].ptrPrev = idx
	}
	w.byPtrHead[ptr] = idx
}

func (w *l0Wheel) unlinkByPtrLocked(idx uint32) {
	nd := &w.nodes[idx-1]
	prev := nd.ptrPrev
	next := nd.ptrNext
	if prev != 0 {
		w.nodes[prev-1].ptrNext = next
	} else {
		if next != 0 {
			w.byPtrHead[nd.entry.Pointer] = next
		} else {
			delete(w.byPtrHead, nd.entry.Pointer)
		}
	}
	if next != 0 {
		w.nodes[next-1].ptrPrev = prev
	}
	nd.ptrPrev = 0
	nd.ptrNext = 0
}

func (w *l0Wheel) farFutureSwapLocked(i, j int) {
	a, b := w.farFuture[i], w.farFuture[j]
	w.farFuture[i], w.farFuture[j] = b, a
	w.nodes[b.nodeIdx-1].pos = int32(i)
	w.nodes[a.nodeIdx-1].pos = int32(j)
}

func (w *l0Wheel) farFutureSiftUpLocked(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if w.farFuture[i].atMS >= w.farFuture[p].atMS {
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
		if right := left + 1; right < n && w.farFuture[right].atMS < w.farFuture[left].atMS {
			smallest = right
		}
		if w.farFuture[i].atMS <= w.farFuture[smallest].atMS {
			break
		}
		w.farFutureSwapLocked(i, smallest)
		i = smallest
	}
	return i > start
}

func (w *l0Wheel) farFutureHeapPushLocked(idx uint32) {
	nd := &w.nodes[idx-1]
	pos := len(w.farFuture)
	w.farFuture = append(w.farFuture, l0HeapRef{atMS: nd.entry.Entry.AtMS, nodeIdx: idx})
	nd.slot = l0IndexFarFuture
	nd.pos = int32(pos)
	w.farFutureSiftUpLocked(pos)
}

func (w *l0Wheel) farFutureHeapRemoveAtLocked(pos int) uint32 {
	ref := w.farFuture[pos]
	last := len(w.farFuture) - 1
	if pos != last {
		moved := w.farFuture[last]
		w.farFuture[pos] = moved
		w.nodes[moved.nodeIdx-1].pos = int32(pos)
	}
	w.farFuture[last] = l0HeapRef{}
	w.farFuture = w.farFuture[:last]
	if pos < len(w.farFuture) {
		if !w.farFutureSiftDownLocked(pos) {
			w.farFutureSiftUpLocked(pos)
		}
	}
	return ref.nodeIdx
}

func (w *l0Wheel) farFutureHeapInitLocked() {
	n := len(w.farFuture)
	for i := n/2 - 1; i >= 0; i-- {
		w.farFutureSiftDownLocked(i)
	}
}

// removeFromStorageLocked detaches node idx from its current storage bucket
// (slot in O(1), farFuture heap in O(log F), or inTransit in O(1)), keeping
// every moved node's pos accurate. Caller is responsible for updating
// w.index, w.byPtrHead, node lifetime, and w.count.
func (w *l0Wheel) removeFromStorageLocked(idx uint32) bool {
	nd := &w.nodes[idx-1]
	switch nd.slot {
	case l0IndexInTransit:
		w.inTransitCount--
		return true
	case l0IndexFarFuture:
		pos := int(nd.pos)
		if pos < 0 || pos >= len(w.farFuture) || w.farFuture[pos].nodeIdx != idx {
			return false
		}
		w.farFutureHeapRemoveAtLocked(pos)
		return true
	default:
		slot := int(nd.slot)
		if slot < 0 || slot >= l0SlotCount {
			return false
		}
		sl := &w.slots[slot]
		pos := int(nd.pos)
		if pos < 0 || pos >= len(sl.entries) || sl.entries[pos] != idx {
			return false
		}
		sl.bytes -= int64(nd.entry.Entry.EncodedLen) + 64
		if sl.bytes < 0 {
			sl.bytes = 0
		}
		last := len(sl.entries) - 1
		if pos != last {
			moved := sl.entries[last]
			sl.entries[pos] = moved
			w.nodes[moved-1].pos = int32(pos)
		}
		sl.entries[last] = 0
		sl.entries = sl.entries[:last]
		if len(sl.entries) == 0 {
			sl.minAtMS = math.MaxInt64
		}
		return true
	}
}

func (w *l0Wheel) deleteNodeLocked(idx uint32) l0Entry {
	ent := w.nodes[idx-1].entry
	delete(w.index, ent.Entry.ItemIDHash)
	w.removeFromStorageLocked(idx)
	w.unlinkByPtrLocked(idx)
	w.freeNodeLocked(idx)
	w.count--
	return ent
}

// Add inserts an entry into the L0 wheel (or far-future overflow heap if
// farFuture is true or the target 1s slot exceeds slotMaxBytes).
// Returns (added, slotOverflowed).
func (w *l0Wheel) Add(ptr queue.PointerKey, e hotEntry, farFuture bool) (added bool, overflowed bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.addLocked(ptr, e, farFuture)
}

func (w *l0Wheel) addLocked(ptr queue.PointerKey, e hotEntry, farFuture bool) (added bool, overflowed bool) {
	if _, exists := w.index[e.ItemIDHash]; exists {
		return false, false
	}
	itemBytes := int64(e.EncodedLen) + 64
	if farFuture {
		idx := w.allocNodeLocked(l0Entry{Pointer: ptr, Entry: e, farFuture: true})
		w.farFutureHeapPushLocked(idx)
		w.index[e.ItemIDHash] = idx
		w.linkByPtrLocked(idx)
		w.count++
		return true, true
	}

	slotIdx := l0SlotIndex(e.AtMS)
	sl := &w.slots[slotIdx]
	if sl.bytes+itemBytes > w.slotMaxBytes && len(sl.entries) > 0 {
		idx := w.allocNodeLocked(l0Entry{Pointer: ptr, Entry: e, farFuture: true})
		w.farFutureHeapPushLocked(idx)
		w.index[e.ItemIDHash] = idx
		w.linkByPtrLocked(idx)
		w.count++
		return true, true
	}
	idx := w.allocNodeLocked(l0Entry{Pointer: ptr, Entry: e})
	pos := len(sl.entries)
	if pos == 0 || e.AtMS < sl.minAtMS {
		sl.minAtMS = e.AtMS
	}
	sl.entries = append(sl.entries, idx)
	sl.bytes += itemBytes
	w.nodes[idx-1].slot = int16(slotIdx)
	w.nodes[idx-1].pos = int32(pos)
	w.index[e.ItemIDHash] = idx
	w.linkByPtrLocked(idx)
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
	idx, ok := w.index[itemIDHash]
	if !ok {
		return l0Entry{}, false
	}
	return w.nodes[idx-1].entry, true
}

// WithEntry invokes fn with a copy of the L0 entry for itemIDHash while
// QueueWheel is locked so concurrent Remove/Cancel cannot free its ArenaHandle
// before fn finishes inspecting it.
func (w *l0Wheel) WithEntry(itemIDHash queue.ItemKey, fn func(l0Entry)) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	idx, ok := w.index[itemIDHash]
	if !ok {
		return false
	}
	fn(w.nodes[idx-1].entry)
	return true
}

// PeekForPointer returns a non-destructive snapshot of all L0 entries belonging
// to ptr whose AtMS lies within [fromMS, untilMS] (0 = unbounded).
func (w *l0Wheel) PeekForPointer(ptr queue.PointerKey, fromMS, untilMS int64) []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	cur := w.byPtrHead[ptr]
	if cur == 0 {
		return nil
	}
	var out []l0Entry
	for cur != 0 {
		nd := &w.nodes[cur-1]
		ent := nd.entry
		cur = nd.ptrNext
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
	return w.removeLocked(itemIDHash)
}

func (w *l0Wheel) removeLocked(itemIDHash queue.ItemKey) (l0Entry, bool) {
	idx, ok := w.index[itemIDHash]
	if !ok {
		return l0Entry{}, false
	}
	return w.deleteNodeLocked(idx), true
}

// HasEarlierForPointer reports whether L0 (including far-future and in-transit)
// contains any item for ptr strictly earlier than (atMS, itemIDHash).
func (w *l0Wheel) HasEarlierForPointer(ptr queue.PointerKey, atMS int64, itemIDHash queue.ItemKey) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hasEarlierForPointerLocked(ptr, atMS, itemIDHash)
}

func (w *l0Wheel) hasEarlierForPointerLocked(ptr queue.PointerKey, atMS int64, itemIDHash queue.ItemKey) bool {
	for cur := w.byPtrHead[ptr]; cur != 0; cur = w.nodes[cur-1].ptrNext {
		if hotEntryCompareKey(w.nodes[cur-1].entry.Entry, atMS, itemIDHash) < 0 {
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
	idx, ok := w.index[itemIDHash]
	if !ok {
		return l0Entry{}, false
	}
	ent := w.nodes[idx-1].entry
	if match != nil && !match(ent) {
		return l0Entry{}, false
	}
	if sequential && w.hasEarlierForPointerLocked(ent.Pointer, ent.Entry.AtMS, ent.Entry.ItemIDHash) {
		return l0Entry{}, false
	}
	return w.deleteNodeLocked(idx), true
}

// RemoveByPointer removes and returns all L0 entries belonging to ptr in
// O(ptr's L0 items) time.
func (w *l0Wheel) RemoveByPointer(ptr queue.PointerKey) []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	cur := w.byPtrHead[ptr]
	if cur == 0 {
		return nil
	}
	var removed []l0Entry
	for cur != 0 {
		next := w.nodes[cur-1].ptrNext
		removed = append(removed, w.deleteNodeLocked(cur))
		cur = next
	}
	return removed
}

// RemoveMatchingForPointer atomically removes and returns all L0 entries
// belonging to ptr matching pred in O(ptr's L0 items) time.
func (w *l0Wheel) RemoveMatchingForPointer(ptr queue.PointerKey, pred func(l0Entry) bool) []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	cur := w.byPtrHead[ptr]
	if cur == 0 {
		return nil
	}
	var removed []l0Entry
	for cur != 0 {
		next := w.nodes[cur-1].ptrNext
		if pred(w.nodes[cur-1].entry) {
			removed = append(removed, w.deleteNodeLocked(cur))
		}
		cur = next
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
		for _, idx := range sl.entries {
			ent := w.nodes[idx-1].entry
			if pred(ent) {
				removed = append(removed, ent)
				delete(w.index, ent.Entry.ItemIDHash)
				w.unlinkByPtrLocked(idx)
				w.freeNodeLocked(idx)
				sl.bytes -= int64(ent.Entry.EncodedLen) + 64
				w.count--
			} else {
				if ent.Entry.AtMS < minAt {
					minAt = ent.Entry.AtMS
				}
				sl.entries[n] = idx
				w.nodes[idx-1].pos = int32(n)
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
	for _, ref := range w.farFuture {
		idx := ref.nodeIdx
		ent := w.nodes[idx-1].entry
		if pred(ent) {
			removed = append(removed, ent)
			delete(w.index, ent.Entry.ItemIDHash)
			w.unlinkByPtrLocked(idx)
			w.freeNodeLocked(idx)
			w.count--
			ffRemoved = true
		} else {
			w.farFuture[n] = ref
			w.nodes[idx-1].pos = int32(n)
			n++
		}
	}
	clear(w.farFuture[n:])
	w.farFuture = w.farFuture[:n]
	if ffRemoved {
		w.farFutureHeapInitLocked()
	}
	if w.inTransitCount > 0 {
		for i := range w.nodes {
			nd := &w.nodes[i]
			if !nd.active || nd.slot != l0IndexInTransit {
				continue
			}
			if pred(nd.entry) {
				removed = append(removed, w.deleteNodeLocked(uint32(i+1)))
				if w.inTransitCount == 0 {
					break
				}
			}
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
	idx, ok := w.index[itemIDHash]
	if !ok || w.nodes[idx-1].slot != l0IndexInTransit {
		return l0Entry{}, false
	}
	return w.deleteNodeLocked(idx), true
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
		idx, ok := w.index[id]
		if !ok || w.nodes[idx-1].slot != l0IndexInTransit {
			continue
		}
		dst = append(dst, w.deleteNodeLocked(idx))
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
			idx := sl.entries[i]
			nd := &w.nodes[idx-1]
			if nd.entry.Entry.AtMS <= horizonMS {
				due = append(due, nd.entry)
				sl.bytes -= int64(nd.entry.Entry.EncodedLen) + 64
				last := len(sl.entries) - 1
				if i != last {
					moved := sl.entries[last]
					sl.entries[i] = moved
					w.nodes[moved-1].pos = int32(i)
				}
				sl.entries[last] = 0
				sl.entries = sl.entries[:last]
				nd.slot = l0IndexInTransit
				nd.pos = 0
				w.inTransitCount++
			} else {
				if nd.entry.Entry.AtMS < minAt {
					minAt = nd.entry.Entry.AtMS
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
	for len(w.farFuture) > 0 && w.farFuture[0].atMS <= horizonMS {
		if maxItems > 0 && len(due) >= maxItems {
			break
		}
		idx := w.farFutureHeapRemoveAtLocked(0)
		nd := &w.nodes[idx-1]
		due = append(due, nd.entry)
		nd.slot = l0IndexInTransit
		nd.pos = 0
		w.inTransitCount++
	}
	return due
}

// CollectDueForPointer detaches all L0 entries belonging to ptr whose
// AtMS <= horizonMS into inTransit until TakeInTransit completes handoff.
// Scans only ptr's indexed entries in O(ptr's L0 items) time.
func (w *l0Wheel) CollectDueForPointer(ptr queue.PointerKey, horizonMS int64) []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	cur := w.byPtrHead[ptr]
	if cur == 0 {
		return nil
	}
	var due []l0Entry
	for cur != 0 {
		nd := &w.nodes[cur-1]
		next := nd.ptrNext
		if nd.slot != l0IndexInTransit && nd.entry.Entry.AtMS <= horizonMS {
			if w.removeFromStorageLocked(cur) {
				nd.slot = l0IndexInTransit
				nd.pos = 0
				w.inTransitCount++
				due = append(due, nd.entry)
			}
		}
		cur = next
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
	for _, ref := range w.farFuture {
		nd := &w.nodes[ref.nodeIdx-1]
		// finalize jobs F never spill.  see spillPointerUpToLocked.
		if len(out) < maxItems && nd.entry.Entry.mutLSN() <= persistedCommitLSN && !queue.IsFinalizePointer(nd.entry.Pointer) {
			out = append(out, nd.entry)
			nd.slot = l0IndexInTransit
			nd.pos = 0
			w.inTransitCount++
		} else {
			w.farFuture[n] = ref
			nd.pos = int32(n)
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
	idx, ok := w.index[ent.Entry.ItemIDHash]
	if !ok {
		return false
	}
	nd := &w.nodes[idx-1]
	if nd.slot != l0IndexInTransit {
		return false
	}
	w.inTransitCount--
	nd.entry.farFuture = true
	w.farFutureHeapPushLocked(idx)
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
	idx, ok := w.index[ent.Entry.ItemIDHash]
	if !ok {
		return false
	}
	nd := &w.nodes[idx-1]
	if nd.slot != l0IndexInTransit {
		return false
	}
	w.inTransitCount--
	if nd.entry.farFuture {
		w.farFutureHeapPushLocked(idx)
		return true
	}
	slotIdx := l0SlotIndex(nd.entry.Entry.AtMS)
	sl := &w.slots[slotIdx]
	itemBytes := int64(nd.entry.Entry.EncodedLen) + 64
	if sl.bytes+itemBytes > w.slotMaxBytes && len(sl.entries) > 0 {
		nd.entry.farFuture = true
		w.farFutureHeapPushLocked(idx)
		return true
	}
	pos := len(sl.entries)
	if pos == 0 || nd.entry.Entry.AtMS < sl.minAtMS {
		sl.minAtMS = nd.entry.Entry.AtMS
	}
	sl.entries = append(sl.entries, idx)
	sl.bytes += itemBytes
	nd.slot = int16(slotIdx)
	nd.pos = int32(pos)
	return true
}

// CompactIfSparse shrinks the internal node slab and backing maps/slices when
// slab utilization drops below 25% above l0CompactMinNodes, preserving all live
// wheel slots, farFuture min-heap order, in-transit entries, and per-pointer
// linked lists atomically under QueueWheel.
func (w *l0Wheel) CompactIfSparse() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.nodes) < l0CompactMinNodes || w.activeNodes*4 >= len(w.nodes) {
		return false
	}
	if w.activeNodes == 0 {
		w.nodes = nil
		w.freeHead = 0
		w.farFuture = nil
		for s := 0; s < l0SlotCount; s++ {
			w.slots[s].entries = nil
			w.slots[s].bytes = 0
			w.slots[s].minAtMS = math.MaxInt64
		}
		w.index = make(map[queue.ItemKey]uint32)
		w.byPtrHead = make(map[queue.PointerKey]uint32)
		return true
	}

	remap := make([]uint32, len(w.nodes)+1)
	newCap := w.activeNodes
	if newCap < 64 {
		newCap = 64
	}
	newNodes := make([]l0Node, 0, newCap)
	for i := range w.nodes {
		nd := w.nodes[i]
		if !nd.active {
			continue
		}
		newIdx := uint32(len(newNodes) + 1)
		remap[i+1] = newIdx
		newNodes = append(newNodes, nd)
	}

	for i := range newNodes {
		if newNodes[i].ptrPrev != 0 {
			newNodes[i].ptrPrev = remap[newNodes[i].ptrPrev]
		}
		if newNodes[i].ptrNext != 0 {
			newNodes[i].ptrNext = remap[newNodes[i].ptrNext]
		}
		newNodes[i].nextFree = 0
	}

	for s := 0; s < l0SlotCount; s++ {
		sl := &w.slots[s]
		if len(sl.entries) == 0 {
			sl.entries = nil
			continue
		}
		if cap(sl.entries) >= 1024 && len(sl.entries)*4 < cap(sl.entries) {
			fresh := make([]uint32, len(sl.entries))
			for i, oldIdx := range sl.entries {
				fresh[i] = remap[oldIdx]
			}
			sl.entries = fresh
		} else {
			for i, oldIdx := range sl.entries {
				sl.entries[i] = remap[oldIdx]
			}
		}
	}

	if len(w.farFuture) == 0 {
		w.farFuture = nil
	} else if cap(w.farFuture) >= 1024 && len(w.farFuture)*4 < cap(w.farFuture) {
		fresh := make([]l0HeapRef, len(w.farFuture))
		for i, ref := range w.farFuture {
			fresh[i] = l0HeapRef{atMS: ref.atMS, nodeIdx: remap[ref.nodeIdx]}
		}
		w.farFuture = fresh
	} else {
		for i := range w.farFuture {
			w.farFuture[i].nodeIdx = remap[w.farFuture[i].nodeIdx]
		}
	}

	newIndex := make(map[queue.ItemKey]uint32, len(newNodes))
	for i := range newNodes {
		newIndex[newNodes[i].entry.Entry.ItemIDHash] = uint32(i + 1)
	}
	newByPtr := make(map[queue.PointerKey]uint32, len(w.byPtrHead))
	for ptr, oldHead := range w.byPtrHead {
		if oldHead != 0 {
			newByPtr[ptr] = remap[oldHead]
		}
	}

	w.nodes = newNodes
	w.freeHead = 0
	w.index = newIndex
	w.byPtrHead = newByPtr
	return true
}

// SnapshotEntries returns a shallow copy of all entries currently stored in L0,
// far-future DRAM staging, and in-transit promotion handoff (used for
// checkpoint serialization).
func (w *l0Wheel) SnapshotEntries() []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]l0Entry, 0, w.count)
	for i := range w.nodes {
		if w.nodes[i].active {
			out = append(out, w.nodes[i].entry)
		}
	}
	return out
}

// Clear drops all L0, in-transit, and parked entries (returning removed entries
// so caller can free ArenaHandles).
func (w *l0Wheel) Clear() []l0Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []l0Entry
	if w.count > 0 {
		out = make([]l0Entry, 0, w.count)
		for i := range w.nodes {
			if w.nodes[i].active {
				out = append(out, w.nodes[i].entry)
			}
		}
	}
	for s := 0; s < l0SlotCount; s++ {
		w.slots[s].entries = nil
		w.slots[s].bytes = 0
		w.slots[s].minAtMS = math.MaxInt64
	}
	w.farFuture = nil
	w.nodes = nil
	w.freeHead = 0
	w.activeNodes = 0
	w.inTransitCount = 0
	clear(w.index)
	clear(w.byPtrHead)
	w.count = 0
	w.parked.Clear()
	w.parkedCount.Store(0)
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
	w.parkedCount.Store(w.parked.Len())
}

// ClearParked removes ptr from the parked wakeup index.
func (w *l0Wheel) ClearParked(ptr queue.PointerKey) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	ok := w.parked.Delete(ptr)
	w.parkedCount.Store(w.parked.Len())
	return ok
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

// HasAnyParked reports whether any pointer is currently parked.
func (w *l0Wheel) HasAnyParked() bool {
	return w.parkedCount.Load() > 0
}

// HasParkedByGroupScope reports whether any pointer whose Scope.L4 == groupScope
// is currently parked, in O(1) time with zero allocations.
func (w *l0Wheel) HasParkedByGroupScope(groupScope [16]byte) bool {
	if w.parkedCount.Load() == 0 {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.parked.HasByGroupScope(groupScope)
}

// ParkedCount returns the number of currently parked pointers.
func (w *l0Wheel) ParkedCount() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.parked.Len()
}
