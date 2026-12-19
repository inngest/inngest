package engine

import (
	"math"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

const emptyColdTailMaxMS int64 = math.MinInt64

const (
	// DefaultMaxKHot caps hot DRAM HeadWindow items retained per pointer when
	// below DRAM pressure (512). Paired with DefaultQueueArenaMaxBytes (1 GiB),
	// holds 16 full 32-item claim batches per pointer in DRAM to absorb moderate
	// single-bucket bursts without spilling, while adaptive K_hot shrinks toward
	// 0 above 75% arena utilization under high L4/L5 pointer cardinality.
	// Higher: fewer cold refills on deep single-pointer backlogs, at the cost of
	// faster off-heap arena fill when many pointers are concurrently busy.
	// Lower: tighter per-pointer DRAM share, at the cost of earlier cold spills
	// and refill IOPS on hot heavy-hitter pointers.
	DefaultMaxKHot = 512
	// DefaultMinKHot is the lower bound adaptive K_hot shrinks to under DRAM
	// pressure for standalone Tables when AllowZeroMinKHot is false (16).
	// Production cluster shards enable AllowZeroMinKHot with MinKHot=0 so idle
	// ready pointers can spill completely to cold storage.
	// Higher: keeps more items resident per pointer during pressure, at the cost
	// of pinning DRAM across many pointers and risking arena exhaustion.
	// Lower: allows deeper eviction under pressure, at the cost of cold-refill
	// latency when evicted pointers are next claimed.
	DefaultMinKHot = 16
	// DefaultMaxHotDRAMBytes is the standalone hot DRAM watermark (1 GiB,
	// matching DefaultQueueArenaMaxBytes) above 75% of which adaptive K_hot
	// smoothly shrinks from MaxKHot to MinKHot. In cluster mode, SetArenaMaxBytes
	// overrides this to match the shard's dynamically rebalanced arena cap.
	// Higher: delays adaptive K_hot shrinking (fewer cold spills), at the cost
	// of higher off-heap arena usage before pressure relief begins.
	// Lower: begins spilling earlier to protect arena headroom, at the cost of
	// extra cold spill/refill IOPS under moderate load.
	DefaultMaxHotDRAMBytes = 1 << 30

	// Compact B-tree geometry (degree 16 => up to 31 keys per node).
	hwDegree   = 16
	hwMaxItems = 2*hwDegree - 1
	hwMinItems = hwDegree - 1

	// hwInlineCap is the number of sorted entries stored inline inside
	// headWindow before promoting to a pooled hwNode B-tree.
	hwInlineCap = 4

	// hwDemoteThreshold is the entry count at or below which a single-leaf
	// B-tree root demotes back to inline storage, preventing 4<->5 churn.
	hwDemoteThreshold = 2

	// hwInlineByIDMax is the threshold up to which headWindow avoids allocating
	// the byID map and scans its single root leaf inline. Must stay strictly
	// below hwMaxItems so root is guaranteed to be a single leaf whenever byID == nil.
	hwInlineByIDMax = 8
)

var hwNodePool = sync.Pool{
	New: func() any {
		return new(hwNode)
	},
}

func allocHWNode(leaf bool) *hwNode {
	n := hwNodePool.Get().(*hwNode)
	n.leaf = leaf
	return n
}

func freeHWNode(n *hwNode) {
	if n == nil {
		return
	}
	*n = hwNode{}
	hwNodePool.Put(n)
}

// hotEntry is a pointer-free entry stored in a pointer's HeadWindow B-tree or
// L0 timing wheel. All variable-length bytes (ItemID, ConstraintKeys, Payload)
// reside off-heap in Arena at ArenaHandle.
type hotEntry struct {
	AtMS                int64
	ItemIDHash          queue.ItemKey
	GroupID             [16]byte
	EnqueueLSN          uint64
	LastMutLSN          uint64
	Flags               uint16
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries uint32
	ArenaHandle         ArenaHandle
	EncodedLen          uint32
}

// mutLSN returns the WAL LSN of the latest mutation affecting e (defaulting to
// EnqueueLSN when LastMutLSN is zero). All cold spills gate on mutLSN <= persistedCommitLSN.
func (e hotEntry) mutLSN() uint64 {
	if e.LastMutLSN > e.EnqueueLSN {
		return e.LastMutLSN
	}
	return e.EnqueueLSN
}

func hotEntryLess(a, b hotEntry) bool {
	if a.AtMS != b.AtMS {
		return a.AtMS < b.AtMS
	}
	return a.ItemIDHash.Less(b.ItemIDHash)
}

func hotEntryCompareKey(a hotEntry, atMS int64, itemIDHash queue.ItemKey) int {
	if a.AtMS < atMS {
		return -1
	}
	if a.AtMS > atMS {
		return 1
	}
	return a.ItemIDHash.Compare(itemIDHash)
}

// computeAdaptiveKHot shrinks K_hot smoothly from maxK down to minK once hot
// DRAM usage exceeds 75% of maxBytes.
func computeAdaptiveKHot(usedBytes, maxBytes int64, minK, maxK int) int {
	if minK < 0 {
		minK = 0
	}
	if maxK < minK {
		maxK = minK
	}
	if maxBytes <= 0 {
		return maxK
	}
	thresh := (maxBytes * 3) / 4
	if usedBytes <= thresh {
		return maxK
	}
	if usedBytes >= maxBytes {
		return minK
	}
	span := maxBytes - thresh
	if span <= 0 {
		return minK
	}
	over := usedBytes - thresh
	// Linear interpolation from maxK at 75% to minK at 100%.
	k := maxK - int((int64(maxK-minK)*over)/span)
	if k < minK {
		return minK
	}
	return k
}

type hwNode struct {
	leaf     bool
	n        int
	items    [hwMaxItems]hotEntry
	children [hwMaxItems + 1]*hwNode
}

// headWindow is a per-pointer compact B-tree ordered by (AtMS, ItemIDHash)
// paired with inline sorted storage for shallow buckets (<= hwInlineCap items),
// an O(1) ItemIDHash -> AtMS lookup map above hwInlineByIDMax, cold-tail floor
// tracking for the Priority Flood Guard, and coldTailMaxAtMS tracking to
// guarantee NormalColdFIFO remains strictly non-decreasing in AtMS.
//
// Storage invariants:
//   - root == nil iff operating in inline mode (including empty).
//   - When root == nil: byID == nil, count == int(inlineLen), inline[:inlineLen]
//     is strictly sorted by hotEntryLess, and inline[inlineLen:] is zeroed.
//   - When root != nil: inlineLen == 0 and inline is zeroed.
type headWindow struct {
	root            *hwNode
	byID            map[queue.ItemKey]int64
	count           int
	coldFloorMS     int64
	coldTailMaxAtMS int64
	inline          [hwInlineCap]hotEntry
	inlineLen       uint8
}

func newHeadWindow() headWindow {
	return headWindow{
		coldFloorMS:     coldqueue.EmptyWatermarkMS,
		coldTailMaxAtMS: emptyColdTailMaxMS,
	}
}

func (hw *headWindow) Len() int {
	return hw.count
}

func (hw *headWindow) maybeDemote() {
	if hw.count == 0 {
		if hw.root != nil {
			freeHWNode(hw.root)
			hw.root = nil
		}
		hw.byID = nil
		hw.inlineLen = 0
		return
	}
	if hw.root != nil && hw.root.leaf && hw.count <= hwDemoteThreshold {
		n := hw.root.n
		copy(hw.inline[:n], hw.root.items[:n])
		hw.inlineLen = uint8(n)
		freeHWNode(hw.root)
		hw.root = nil
		hw.byID = nil
	}
}

func (hw *headWindow) HasID(itemIDHash queue.ItemKey) bool {
	if hw.count == 0 {
		return false
	}
	if hw.root == nil {
		for i := 0; i < int(hw.inlineLen); i++ {
			if hw.inline[i].ItemIDHash == itemIDHash {
				return true
			}
		}
		return false
	}
	if hw.byID != nil {
		_, ok := hw.byID[itemIDHash]
		return ok
	}
	if hw.root.leaf {
		for i := 0; i < hw.root.n; i++ {
			if hw.root.items[i].ItemIDHash == itemIDHash {
				return true
			}
		}
	}
	return false
}

func (hw *headWindow) GetByID(itemIDHash queue.ItemKey) (hotEntry, bool) {
	if hw.count == 0 {
		return hotEntry{}, false
	}
	if hw.root == nil {
		for i := 0; i < int(hw.inlineLen); i++ {
			if hw.inline[i].ItemIDHash == itemIDHash {
				return hw.inline[i], true
			}
		}
		return hotEntry{}, false
	}
	if hw.byID != nil {
		atMS, ok := hw.byID[itemIDHash]
		if !ok {
			return hotEntry{}, false
		}
		return hw.root.find(atMS, itemIDHash)
	}
	if hw.root.leaf {
		for i := 0; i < hw.root.n; i++ {
			if hw.root.items[i].ItemIDHash == itemIDHash {
				return hw.root.items[i], true
			}
		}
	}
	return hotEntry{}, false
}

// Insert adds e in ascending (AtMS, ItemIDHash) order. Returns false if an
// entry with the same ItemIDHash already exists.
func (hw *headWindow) Insert(e hotEntry) bool {
	if hw.root == nil {
		n := int(hw.inlineLen)
		for i := 0; i < n; i++ {
			if hw.inline[i].ItemIDHash == e.ItemIDHash {
				return false
			}
		}
		if n < hwInlineCap {
			pos := 0
			for pos < n && hotEntryLess(hw.inline[pos], e) {
				pos++
			}
			copy(hw.inline[pos+1:n+1], hw.inline[pos:n])
			hw.inline[pos] = e
			hw.inlineLen++
			hw.count++
			return true
		}
		// Promote inline entries into a single-leaf B-tree root before inserting the 5th item.
		root := allocHWNode(true)
		copy(root.items[:hwInlineCap], hw.inline[:hwInlineCap])
		root.n = hwInlineCap
		hw.inline = [hwInlineCap]hotEntry{}
		hw.inlineLen = 0
		hw.root = root
		hw.root.insertNonFull(e)
		hw.count++
		return true
	}

	if hw.byID != nil {
		if _, exists := hw.byID[e.ItemIDHash]; exists {
			return false
		}
	} else if hw.root.leaf {
		for i := 0; i < hw.root.n; i++ {
			if hw.root.items[i].ItemIDHash == e.ItemIDHash {
				return false
			}
		}
		if hw.count >= hwInlineByIDMax {
			hw.byID = make(map[queue.ItemKey]int64, hwInlineByIDMax*2)
			for i := 0; i < hw.root.n; i++ {
				hw.byID[hw.root.items[i].ItemIDHash] = hw.root.items[i].AtMS
			}
		}
	}
	if hw.root.n == hwMaxItems {
		newRoot := allocHWNode(false)
		newRoot.children[0] = hw.root
		newRoot.splitChild(0)
		hw.root = newRoot
	}
	hw.root.insertNonFull(e)
	if hw.byID != nil {
		hw.byID[e.ItemIDHash] = e.AtMS
	}
	hw.count++
	return true
}

// DeleteByID removes the entry with itemIDHash.
func (hw *headWindow) DeleteByID(itemIDHash queue.ItemKey) (hotEntry, bool) {
	if hw.count == 0 {
		return hotEntry{}, false
	}
	if hw.root == nil {
		n := int(hw.inlineLen)
		for i := 0; i < n; i++ {
			if hw.inline[i].ItemIDHash == itemIDHash {
				e := hw.inline[i]
				copy(hw.inline[i:n-1], hw.inline[i+1:n])
				hw.inline[n-1] = hotEntry{}
				hw.inlineLen--
				hw.count--
				return e, true
			}
		}
		return hotEntry{}, false
	}
	if hw.byID == nil {
		if !hw.root.leaf {
			return hotEntry{}, false
		}
		n := hw.root
		for i := 0; i < n.n; i++ {
			if n.items[i].ItemIDHash == itemIDHash {
				e := n.items[i]
				copy(n.items[i:n.n-1], n.items[i+1:n.n])
				n.items[n.n-1] = hotEntry{}
				n.n--
				hw.count--
				hw.maybeDemote()
				return e, true
			}
		}
		return hotEntry{}, false
	}
	atMS, ok := hw.byID[itemIDHash]
	if !ok {
		return hotEntry{}, false
	}
	e, removed := hw.deleteKey(atMS, itemIDHash)
	if removed {
		delete(hw.byID, itemIDHash)
		hw.count--
		hw.maybeDemote()
	}
	return e, removed
}

func (hw *headWindow) deleteKey(atMS int64, itemIDHash queue.ItemKey) (hotEntry, bool) {
	if hw.root == nil {
		return hotEntry{}, false
	}
	e, ok := hw.root.remove(atMS, itemIDHash)
	if !ok {
		return hotEntry{}, false
	}
	if hw.root.n == 0 {
		oldRoot := hw.root
		if hw.root.leaf {
			hw.root = nil
		} else {
			hw.root = hw.root.children[0]
		}
		freeHWNode(oldRoot)
	}
	return e, true
}

// PeekMin returns the earliest (AtMS, ItemIDHash) entry.
func (hw *headWindow) PeekMin() (hotEntry, bool) {
	if hw.count == 0 {
		return hotEntry{}, false
	}
	if hw.root == nil {
		return hw.inline[0], true
	}
	cur := hw.root
	for !cur.leaf {
		cur = cur.children[0]
	}
	return cur.items[0], true
}

// PopMin removes and returns the earliest entry.
func (hw *headWindow) PopMin() (hotEntry, bool) {
	if hw.count == 0 {
		return hotEntry{}, false
	}
	if hw.root == nil {
		n := int(hw.inlineLen)
		e := hw.inline[0]
		copy(hw.inline[:n-1], hw.inline[1:n])
		hw.inline[n-1] = hotEntry{}
		hw.inlineLen--
		hw.count--
		return e, true
	}
	e, ok := hw.PeekMin()
	if !ok {
		return hotEntry{}, false
	}
	return hw.DeleteByID(e.ItemIDHash)
}

// PeekMax returns the latest (largest AtMS, ItemIDHash) entry.
func (hw *headWindow) PeekMax() (hotEntry, bool) {
	if hw.count == 0 {
		return hotEntry{}, false
	}
	if hw.root == nil {
		return hw.inline[hw.inlineLen-1], true
	}
	cur := hw.root
	for !cur.leaf {
		cur = cur.children[cur.n]
	}
	return cur.items[cur.n-1], true
}

// PopMax removes and returns the latest (largest AtMS, ItemIDHash) entry.
func (hw *headWindow) PopMax() (hotEntry, bool) {
	if hw.count == 0 {
		return hotEntry{}, false
	}
	if hw.root == nil {
		last := int(hw.inlineLen) - 1
		e := hw.inline[last]
		hw.inline[last] = hotEntry{}
		hw.inlineLen--
		hw.count--
		return e, true
	}
	e, ok := hw.PeekMax()
	if !ok {
		return hotEntry{}, false
	}
	return hw.DeleteByID(e.ItemIDHash)
}

// PeekDue appends up to limit entries with AtMS <= maxAtMS in ascending order,
// skipping entries where skip(itemIDHash) returns true.
func (hw *headWindow) PeekDue(limit int, maxAtMS int64, skip func(queue.ItemKey) bool, dst []hotEntry) []hotEntry {
	if hw.count == 0 || limit <= 0 {
		return dst
	}
	hw.ForEach(func(e hotEntry) bool {
		if e.AtMS > maxAtMS {
			return false
		}
		if skip != nil && skip(e.ItemIDHash) {
			return true
		}
		dst = append(dst, e)
		return len(dst) < limit
	})
	return dst
}

// PopEvictableTail pops up to maxCount tail entries (largest AtMS first) whose
// max(EnqueueLSN, LastMutLSN) <= maxLSN so only persisted-committed mutations
// ever spill to cold.
func (hw *headWindow) PopEvictableTail(maxCount int, maxLSN uint64, dst []hotEntry) []hotEntry {
	return hw.PopEvictableTailFiltered(maxCount, maxLSN, nil, dst)
}

// PopEvictableTailFiltered behaves like PopEvictableTail while skipping any
// entry for which skip(e.ItemIDHash) returns true (e.g. primary-local volatile
// provisional reservations kept hot until ConfirmLease).
func (hw *headWindow) PopEvictableTailFiltered(maxCount int, maxLSN uint64, skip func(queue.ItemKey) bool, dst []hotEntry) []hotEntry {
	if hw.count == 0 || maxCount <= 0 {
		return dst
	}
	if hw.root == nil {
		popped := 0
		for i := int(hw.inlineLen) - 1; i >= 0 && popped < maxCount; i-- {
			e := hw.inline[i]
			if e.mutLSN() <= maxLSN && (skip == nil || !skip(e.ItemIDHash)) {
				n := int(hw.inlineLen)
				copy(hw.inline[i:n-1], hw.inline[i+1:n])
				hw.inline[n-1] = hotEntry{}
				hw.inlineLen--
				hw.count--
				dst = append(dst, e)
				popped++
			}
		}
		return dst
	}
	// Collect eligible tail keys in reverse order.
	var toDelete []hotEntry
	hw.root.forEachReverse(func(e hotEntry) bool {
		if e.mutLSN() <= maxLSN && (skip == nil || !skip(e.ItemIDHash)) {
			toDelete = append(toDelete, e)
			if len(toDelete) >= maxCount {
				return false
			}
		}
		return true
	})
	for _, e := range toDelete {
		if popped, ok := hw.DeleteByID(e.ItemIDHash); ok {
			dst = append(dst, popped)
		}
	}
	return dst
}

// PopEvictableTailAfter pops up to maxCount persisted tail entries (largest
// AtMS first) that sort strictly after minAtMS (or strictly after
// (minAtMS, minID) when hasMinID is true). Entries at or before that boundary
// are preserved so self-spilling for Arena headroom never evicts an item
// earlier than the cold head being loaded.
func (hw *headWindow) PopEvictableTailAfter(maxCount int, maxLSN uint64, minAtMS int64, minID queue.ItemKey, hasMinID bool, dst []hotEntry) []hotEntry {
	return hw.PopEvictableTailAfterFiltered(maxCount, maxLSN, minAtMS, minID, hasMinID, nil, dst)
}

// PopEvictableTailAfterFiltered behaves like PopEvictableTailAfter while
// skipping any entry for which skip(e.ItemIDHash) returns true.
func (hw *headWindow) PopEvictableTailAfterFiltered(maxCount int, maxLSN uint64, minAtMS int64, minID queue.ItemKey, hasMinID bool, skip func(queue.ItemKey) bool, dst []hotEntry) []hotEntry {
	if hw.count == 0 || maxCount <= 0 {
		return dst
	}
	if hw.root == nil {
		popped := 0
		for i := int(hw.inlineLen) - 1; i >= 0 && popped < maxCount; i-- {
			e := hw.inline[i]
			if e.AtMS < minAtMS {
				break
			}
			if e.AtMS == minAtMS {
				if !hasMinID || !minID.Less(e.ItemIDHash) {
					break
				}
			}
			if e.mutLSN() <= maxLSN && (skip == nil || !skip(e.ItemIDHash)) {
				n := int(hw.inlineLen)
				copy(hw.inline[i:n-1], hw.inline[i+1:n])
				hw.inline[n-1] = hotEntry{}
				hw.inlineLen--
				hw.count--
				dst = append(dst, e)
				popped++
			}
		}
		return dst
	}
	var toDelete []hotEntry
	hw.root.forEachReverse(func(e hotEntry) bool {
		if e.AtMS < minAtMS {
			return false
		}
		if e.AtMS == minAtMS {
			if !hasMinID || !minID.Less(e.ItemIDHash) {
				return false
			}
		}
		if e.mutLSN() <= maxLSN && (skip == nil || !skip(e.ItemIDHash)) {
			toDelete = append(toDelete, e)
			if len(toDelete) >= maxCount {
				return false
			}
		}
		return true
	})
	for _, e := range toDelete {
		if popped, ok := hw.DeleteByID(e.ItemIDHash); ok {
			dst = append(dst, popped)
		}
	}
	return dst
}

// UpdateByID mutates non-key fields of the entry matching itemIDHash in place.
// Callers must NOT modify AtMS or ItemIDHash.
func (hw *headWindow) UpdateByID(itemIDHash queue.ItemKey, fn func(*hotEntry)) bool {
	if hw.count == 0 {
		return false
	}
	if hw.root == nil {
		for i := 0; i < int(hw.inlineLen); i++ {
			if hw.inline[i].ItemIDHash == itemIDHash {
				fn(&hw.inline[i])
				return true
			}
		}
		return false
	}
	if hw.byID == nil {
		for i := 0; i < hw.root.n; i++ {
			if hw.root.items[i].ItemIDHash == itemIDHash {
				fn(&hw.root.items[i])
				return true
			}
		}
		return false
	}
	atMS, ok := hw.byID[itemIDHash]
	if !ok {
		return false
	}
	return hw.root.update(atMS, itemIDHash, fn)
}

// ForEach visits every entry in ascending (AtMS, ItemIDHash) order until fn
// returns false.
func (hw *headWindow) ForEach(fn func(hotEntry) bool) {
	if hw.count == 0 {
		return
	}
	if hw.root == nil {
		for i := 0; i < int(hw.inlineLen); i++ {
			if !fn(hw.inline[i]) {
				return
			}
		}
		return
	}
	hw.root.forEach(fn)
}

// ForEachReverse visits every entry in descending (AtMS, ItemIDHash) order
// until fn returns false.
func (hw *headWindow) ForEachReverse(fn func(hotEntry) bool) {
	if hw.count == 0 {
		return
	}
	if hw.root == nil {
		for i := int(hw.inlineLen) - 1; i >= 0; i-- {
			if !fn(hw.inline[i]) {
				return
			}
		}
		return
	}
	hw.root.forEachReverse(fn)
}

func (n *hwNode) find(atMS int64, itemIDHash queue.ItemKey) (hotEntry, bool) {
	i := n.search(atMS, itemIDHash)
	if i < n.n && hotEntryCompareKey(n.items[i], atMS, itemIDHash) == 0 {
		return n.items[i], true
	}
	if n.leaf {
		return hotEntry{}, false
	}
	return n.children[i].find(atMS, itemIDHash)
}

func (n *hwNode) update(atMS int64, itemIDHash queue.ItemKey, fn func(*hotEntry)) bool {
	i := n.search(atMS, itemIDHash)
	if i < n.n && hotEntryCompareKey(n.items[i], atMS, itemIDHash) == 0 {
		fn(&n.items[i])
		return true
	}
	if n.leaf {
		return false
	}
	return n.children[i].update(atMS, itemIDHash, fn)
}

func (n *hwNode) search(atMS int64, itemIDHash queue.ItemKey) int {
	lo, hi := 0, n.n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if hotEntryCompareKey(n.items[mid], atMS, itemIDHash) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func (n *hwNode) splitChild(i int) {
	y := n.children[i]
	z := allocHWNode(y.leaf)
	z.n = hwMinItems
	copy(z.items[:hwMinItems], y.items[hwDegree:hwMaxItems])
	if !y.leaf {
		copy(z.children[:hwDegree], y.children[hwDegree:hwMaxItems+1])
		clear(y.children[hwDegree : hwMaxItems+1])
	}
	mid := y.items[hwMinItems]
	clear(y.items[hwMinItems:hwMaxItems])
	y.n = hwMinItems

	copy(n.children[i+2:n.n+2], n.children[i+1:n.n+1])
	n.children[i+1] = z
	copy(n.items[i+1:n.n+1], n.items[i:n.n])
	n.items[i] = mid
	n.n++
}

func (n *hwNode) insertNonFull(e hotEntry) {
	i := n.search(e.AtMS, e.ItemIDHash)
	if n.leaf {
		copy(n.items[i+1:n.n+1], n.items[i:n.n])
		n.items[i] = e
		n.n++
		return
	}
	if n.children[i].n == hwMaxItems {
		n.splitChild(i)
		if hotEntryLess(n.items[i], e) {
			i++
		}
	}
	n.children[i].insertNonFull(e)
}

func (n *hwNode) remove(atMS int64, itemIDHash queue.ItemKey) (hotEntry, bool) {
	i := n.search(atMS, itemIDHash)
	found := i < n.n && hotEntryCompareKey(n.items[i], atMS, itemIDHash) == 0

	if n.leaf {
		if !found {
			return hotEntry{}, false
		}
		e := n.items[i]
		copy(n.items[i:n.n-1], n.items[i+1:n.n])
		n.items[n.n-1] = hotEntry{}
		n.n--
		return e, true
	}

	if found {
		e := n.items[i]
		if n.children[i].n >= hwDegree {
			pred := n.children[i].maxItem()
			n.items[i] = pred
			n.children[i].remove(pred.AtMS, pred.ItemIDHash)
			return e, true
		}
		if n.children[i+1].n >= hwDegree {
			succ := n.children[i+1].minItem()
			n.items[i] = succ
			n.children[i+1].remove(succ.AtMS, succ.ItemIDHash)
			return e, true
		}
		n.mergeChildren(i)
		return n.children[i].remove(atMS, itemIDHash)
	}

	child := n.children[i]
	if child.n == hwMinItems {
		if i > 0 && n.children[i-1].n >= hwDegree {
			n.borrowFromPrev(i)
		} else if i < n.n && n.children[i+1].n >= hwDegree {
			n.borrowFromNext(i)
		} else {
			if i == n.n {
				i--
			}
			n.mergeChildren(i)
		}
	}
	return n.children[i].remove(atMS, itemIDHash)
}

func (n *hwNode) minItem() hotEntry {
	cur := n
	for !cur.leaf {
		cur = cur.children[0]
	}
	return cur.items[0]
}

func (n *hwNode) maxItem() hotEntry {
	cur := n
	for !cur.leaf {
		cur = cur.children[cur.n]
	}
	return cur.items[cur.n-1]
}

func (n *hwNode) borrowFromPrev(i int) {
	child := n.children[i]
	sibling := n.children[i-1]

	copy(child.items[1:child.n+1], child.items[:child.n])
	child.items[0] = n.items[i-1]
	if !child.leaf {
		copy(child.children[1:child.n+2], child.children[:child.n+1])
		child.children[0] = sibling.children[sibling.n]
		sibling.children[sibling.n] = nil
	}
	n.items[i-1] = sibling.items[sibling.n-1]
	sibling.items[sibling.n-1] = hotEntry{}
	child.n++
	sibling.n--
}

func (n *hwNode) borrowFromNext(i int) {
	child := n.children[i]
	sibling := n.children[i+1]

	child.items[child.n] = n.items[i]
	if !child.leaf {
		child.children[child.n+1] = sibling.children[0]
		copy(sibling.children[:sibling.n], sibling.children[1:sibling.n+1])
		sibling.children[sibling.n] = nil
	}
	n.items[i] = sibling.items[0]
	copy(sibling.items[:sibling.n-1], sibling.items[1:sibling.n])
	sibling.items[sibling.n-1] = hotEntry{}
	child.n++
	sibling.n--
}

func (n *hwNode) mergeChildren(i int) {
	child := n.children[i]
	sibling := n.children[i+1]

	child.items[hwMinItems] = n.items[i]
	copy(child.items[hwDegree:hwDegree+sibling.n], sibling.items[:sibling.n])
	if !child.leaf {
		copy(child.children[hwDegree:hwDegree+sibling.n+1], sibling.children[:sibling.n+1])
	}
	child.n += sibling.n + 1

	copy(n.items[i:n.n-1], n.items[i+1:n.n])
	n.items[n.n-1] = hotEntry{}
	copy(n.children[i+1:n.n], n.children[i+2:n.n+1])
	n.children[n.n] = nil
	n.n--
	freeHWNode(sibling)
}

func (n *hwNode) forEach(fn func(hotEntry) bool) bool {
	for i := 0; i < n.n; i++ {
		if !n.leaf {
			if !n.children[i].forEach(fn) {
				return false
			}
		}
		if !fn(n.items[i]) {
			return false
		}
	}
	if !n.leaf {
		return n.children[n.n].forEach(fn)
	}
	return true
}

func (n *hwNode) forEachReverse(fn func(hotEntry) bool) bool {
	if !n.leaf {
		if !n.children[n.n].forEachReverse(fn) {
			return false
		}
	}
	for i := n.n - 1; i >= 0; i-- {
		if !fn(n.items[i]) {
			return false
		}
		if !n.leaf {
			if !n.children[i].forEachReverse(fn) {
				return false
			}
		}
	}
	return true
}
