package engine

import (
	"encoding/binary"
	"fmt"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

const (
	jobFlagInHot    uint8 = 1 << 0
	jobFlagInL0     uint8 = 1 << 1
	jobFlagInProg   uint8 = 1 << 2
	jobFlagCanceled uint8 = 1 << 3

	// Off-heap mmap slot layout for GroupJobTracker (Hot + L0 + InProg only):
	//   [0]        state (0=empty, 1=occupied, 2=tombstone)
	//   [1]        inlineCount (0..2)
	//   [2..4]     reserved
	//   [4..8]     overflowIdx (0 = none, else 1-based index into overflow slice)
	//   [8..24]    groupID [16]byte
	//   [24..88]   job0 (64 bytes, 8-byte aligned)
	//   [88..152]  job1 (64 bytes, 8-byte aligned)
	// Total = 152 bytes per slot (pointer-free, zero Go GC scanning).
	trackerSlotSize    = 152
	trackerJobRefBytes = 64
	trackerJob0Off     = 24
	trackerJob1Off     = 88

	trackerSlotEmpty    uint8 = 0
	trackerSlotOccupied uint8 = 1
	trackerSlotDeleted  uint8 = 2

	trackerInitialSlots = 1024
)

// JobRef is a fixed-size, pointer-free reference to one live Hot, L0, or
// InProg queue item tracked by GroupJobTracker.
type JobRef struct {
	ItemIDHash  queue.ItemKey
	PointerHash coldqueue.PointerHash
	AtMS        int64
	EnqueueLSN  uint64
	LastMutLSN  uint64
	StateFlags  uint8
}

func (r JobRef) mutLSN() uint64 {
	if r.LastMutLSN > r.EnqueueLSN {
		return r.LastMutLSN
	}
	return r.EnqueueLSN
}

func encodeJobRef(dst []byte, ref JobRef) {
	copy(dst[0:16], ref.ItemIDHash[:])
	copy(dst[16:32], ref.PointerHash[:])
	binary.LittleEndian.PutUint64(dst[32:40], uint64(ref.AtMS))
	binary.LittleEndian.PutUint64(dst[40:48], ref.EnqueueLSN)
	binary.LittleEndian.PutUint64(dst[48:56], ref.LastMutLSN)
	dst[56] = ref.StateFlags
	clear(dst[57:64])
}

func decodeJobRef(src []byte) JobRef {
	var ref JobRef
	copy(ref.ItemIDHash[:], src[0:16])
	copy(ref.PointerHash[:], src[16:32])
	ref.AtMS = int64(binary.LittleEndian.Uint64(src[32:40]))
	ref.EnqueueLSN = binary.LittleEndian.Uint64(src[40:48])
	ref.LastMutLSN = binary.LittleEndian.Uint64(src[48:56])
	ref.StateFlags = src[56]
	return ref
}

// groupJobTracker is an off-heap mmap open-addressed hash table mapping
// GroupID [16]byte -> inline 2×JobRef + overflow for groups with > 2 live
// Hot/L0/InProg jobs.
//
// All methods must be called while Table.trackerMu is locked (QueueTracker).
type groupJobTracker struct {
	tbl       *mmapTable
	occupied  int
	deleted   int
	overflows [][]JobRef // 1-based indexed by overflowIdx stored in mmap slot
	freeOvf   []uint32

	// itemToGroup enables O(1) lookup of GroupID from ItemIDHash (for CancelItem
	// when caller omits GroupID, existence checks, and state-transition updates).
	itemToGroup map[queue.ItemKey][16]byte
}

func newGroupJobTracker() (*groupJobTracker, error) {
	tbl, err := newMmapTable(trackerInitialSlots, trackerSlotSize)
	if err != nil {
		return nil, err
	}
	return &groupJobTracker{
		tbl:         tbl,
		itemToGroup: make(map[queue.ItemKey][16]byte),
	}, nil
}

func hashGroupID(id [16]byte) uint64 {
	return xxhash.Sum64(id[:])
}

func (g *groupJobTracker) maybeGrowLocked() error {
	if g.tbl == nil {
		return queue.ErrClosed
	}
	// Grow when occupied+deleted exceeds 65% of slots.
	if (g.occupied+g.deleted)*100 < g.tbl.slots*65 {
		return nil
	}
	newSlots := g.tbl.slots * 2
	if g.occupied*100 < g.tbl.slots*30 {
		// Rehash in place at same size to reclaim deleted tombstones.
		newSlots = g.tbl.slots
	}
	return g.rehashLocked(newSlots)
}

func (g *groupJobTracker) rehashLocked(newSlots int) error {
	newTbl, err := newMmapTable(newSlots, trackerSlotSize)
	if err != nil {
		return fmt.Errorf("statestore/queue: grow group job tracker (%d slots): %w", newSlots, err)
	}
	oldTbl := g.tbl
	mask := uint64(newSlots - 1)
	for i := 0; i < oldTbl.slots; i++ {
		src := oldTbl.slot(i)
		if src[0] != trackerSlotOccupied {
			continue
		}
		var gid [16]byte
		copy(gid[:], src[8:24])
		idx := int(hashGroupID(gid) & mask)
		for {
			dst := newTbl.slot(idx)
			if dst[0] == trackerSlotEmpty {
				copy(dst, src)
				break
			}
			idx = (idx + 1) & int(mask)
		}
	}
	g.tbl = newTbl
	g.deleted = 0
	_ = oldTbl.close()
	return nil
}

// EnsureCapacity pre-grows the off-heap mmap table so at least extra new groups
// can be inserted without failing mid-mutation.
func (g *groupJobTracker) EnsureCapacity(extra int) error {
	if g.tbl == nil {
		return queue.ErrClosed
	}
	if extra <= 0 {
		return nil
	}
	for (g.occupied+g.deleted+extra)*100 >= g.tbl.slots*65 {
		newSlots := g.tbl.slots * 2
		if (g.occupied+extra)*100 < g.tbl.slots*30 {
			newSlots = g.tbl.slots
		}
		if err := g.rehashLocked(newSlots); err != nil {
			return err
		}
	}
	return nil
}

func (g *groupJobTracker) findSlotLocked(groupID [16]byte) (idx int, found bool, firstTomb int) {
	if g.tbl == nil {
		return -1, false, -1
	}
	mask := uint64(g.tbl.slots - 1)
	start := int(hashGroupID(groupID) & mask)
	firstTomb = -1
	for step := 0; step < g.tbl.slots; step++ {
		i := (start + step) & int(mask)
		sl := g.tbl.slot(i)
		st := sl[0]
		if st == trackerSlotEmpty {
			if firstTomb >= 0 {
				return firstTomb, false, firstTomb
			}
			return i, false, -1
		}
		if st == trackerSlotDeleted {
			if firstTomb < 0 {
				firstTomb = i
			}
			continue
		}
		if string(sl[8:24]) == string(groupID[:]) {
			return i, true, firstTomb
		}
	}
	if firstTomb >= 0 {
		return firstTomb, false, firstTomb
	}
	return -1, false, -1
}

// HasItem reports whether itemIDHash is currently tracked in Hot, L0, or InProg.
func (g *groupJobTracker) HasItem(itemIDHash queue.ItemKey) bool {
	if g.tbl == nil || g.itemToGroup == nil {
		return false
	}
	_, ok := g.itemToGroup[itemIDHash]
	return ok
}

// HasGroup reports in O(1) without allocating whether groupID currently has
// any live Hot, L0, or InProg jobs tracked.
func (g *groupJobTracker) HasGroup(groupID [16]byte) bool {
	if g.tbl == nil || g.occupied == 0 {
		return false
	}
	_, found, _ := g.findSlotLocked(groupID)
	return found
}

// Upsert inserts or updates ref for groupID, propagating any off-heap mmap
// growth error instead of silently dropping entries.
func (g *groupJobTracker) Upsert(groupID [16]byte, ref JobRef) error {
	if g.tbl == nil {
		return queue.ErrClosed
	}
	if err := g.maybeGrowLocked(); err != nil {
		return err
	}
	idx, found, _ := g.findSlotLocked(groupID)
	if idx < 0 {
		return fmt.Errorf("statestore/queue: group job tracker table full")
	}
	g.itemToGroup[ref.ItemIDHash] = groupID
	sl := g.tbl.slot(idx)
	if !found {
		if sl[0] == trackerSlotDeleted {
			g.deleted--
		}
		clear(sl)
		sl[0] = trackerSlotOccupied
		sl[1] = 1
		copy(sl[8:24], groupID[:])
		encodeJobRef(sl[trackerJob0Off:trackerJob0Off+trackerJobRefBytes], ref)
		g.occupied++
		return nil
	}

	inlineN := int(sl[1])
	for k := 0; k < inlineN; k++ {
		off := trackerJob0Off + k*trackerJobRefBytes
		cur := decodeJobRef(sl[off : off+trackerJobRefBytes])
		if cur.ItemIDHash == ref.ItemIDHash {
			encodeJobRef(sl[off:off+trackerJobRefBytes], ref)
			return nil
		}
	}
	ovfIdx := binary.LittleEndian.Uint32(sl[4:8])
	if ovfIdx > 0 {
		list := g.overflows[ovfIdx-1]
		for k := range list {
			if list[k].ItemIDHash == ref.ItemIDHash {
				list[k] = ref
				return nil
			}
		}
	}

	// Not found yet: append to inline slot if room, else overflow.
	if inlineN < 2 {
		off := trackerJob0Off + inlineN*trackerJobRefBytes
		encodeJobRef(sl[off:off+trackerJobRefBytes], ref)
		sl[1] = uint8(inlineN + 1)
		return nil
	}
	if ovfIdx == 0 {
		if n := len(g.freeOvf); n > 0 {
			ovfIdx = g.freeOvf[n-1]
			g.freeOvf = g.freeOvf[:n-1]
			g.overflows[ovfIdx-1] = append(g.overflows[ovfIdx-1][:0], ref)
		} else {
			g.overflows = append(g.overflows, []JobRef{ref})
			ovfIdx = uint32(len(g.overflows))
		}
		binary.LittleEndian.PutUint32(sl[4:8], ovfIdx)
	} else {
		g.overflows[ovfIdx-1] = append(g.overflows[ovfIdx-1], ref)
	}
	return nil
}

// GetByItem returns the JobRef and GroupID for itemIDHash if tracked.
func (g *groupJobTracker) GetByItem(itemIDHash queue.ItemKey) (JobRef, [16]byte, bool) {
	if g.tbl == nil || g.itemToGroup == nil {
		return JobRef{}, [16]byte{}, false
	}
	gid, ok := g.itemToGroup[itemIDHash]
	if !ok {
		return JobRef{}, [16]byte{}, false
	}
	idx, found, _ := g.findSlotLocked(gid)
	if !found {
		return JobRef{}, [16]byte{}, false
	}
	sl := g.tbl.slot(idx)
	inlineN := int(sl[1])
	for k := 0; k < inlineN; k++ {
		off := trackerJob0Off + k*trackerJobRefBytes
		cur := decodeJobRef(sl[off : off+trackerJobRefBytes])
		if cur.ItemIDHash == itemIDHash {
			return cur, gid, true
		}
	}
	ovfIdx := binary.LittleEndian.Uint32(sl[4:8])
	if ovfIdx > 0 {
		for _, cur := range g.overflows[ovfIdx-1] {
			if cur.ItemIDHash == itemIDHash {
				return cur, gid, true
			}
		}
	}
	return JobRef{}, [16]byte{}, false
}

// UpdateItem updates an existing JobRef in place via fn.
func (g *groupJobTracker) UpdateItem(itemIDHash queue.ItemKey, fn func(*JobRef)) bool {
	if g.tbl == nil || g.itemToGroup == nil {
		return false
	}
	gid, ok := g.itemToGroup[itemIDHash]
	if !ok {
		return false
	}
	idx, found, _ := g.findSlotLocked(gid)
	if !found {
		return false
	}
	sl := g.tbl.slot(idx)
	inlineN := int(sl[1])
	for k := 0; k < inlineN; k++ {
		off := trackerJob0Off + k*trackerJobRefBytes
		cur := decodeJobRef(sl[off : off+trackerJobRefBytes])
		if cur.ItemIDHash == itemIDHash {
			fn(&cur)
			encodeJobRef(sl[off:off+trackerJobRefBytes], cur)
			return true
		}
	}
	ovfIdx := binary.LittleEndian.Uint32(sl[4:8])
	if ovfIdx > 0 {
		list := g.overflows[ovfIdx-1]
		for k := range list {
			if list[k].ItemIDHash == itemIDHash {
				fn(&list[k])
				return true
			}
		}
	}
	return false
}

// RemoveItem removes one JobRef by itemIDHash and returns it.
func (g *groupJobTracker) RemoveItem(itemIDHash queue.ItemKey) (JobRef, [16]byte, bool) {
	if g.tbl == nil || g.itemToGroup == nil {
		return JobRef{}, [16]byte{}, false
	}
	gid, ok := g.itemToGroup[itemIDHash]
	if !ok {
		return JobRef{}, [16]byte{}, false
	}
	delete(g.itemToGroup, itemIDHash)
	idx, found, _ := g.findSlotLocked(gid)
	if !found {
		return JobRef{}, [16]byte{}, false
	}
	sl := g.tbl.slot(idx)
	inlineN := int(sl[1])
	ovfIdx := binary.LittleEndian.Uint32(sl[4:8])

	for k := 0; k < inlineN; k++ {
		off := trackerJob0Off + k*trackerJobRefBytes
		cur := decodeJobRef(sl[off : off+trackerJobRefBytes])
		if cur.ItemIDHash == itemIDHash {
			// Fill hole from overflow if present, else shift inline1 -> inline0.
			if ovfIdx > 0 && len(g.overflows[ovfIdx-1]) > 0 {
				list := g.overflows[ovfIdx-1]
				last := len(list) - 1
				encodeJobRef(sl[off:off+trackerJobRefBytes], list[last])
				list = list[:last]
				g.overflows[ovfIdx-1] = list
				if len(list) == 0 {
					binary.LittleEndian.PutUint32(sl[4:8], 0)
					g.freeOvf = append(g.freeOvf, ovfIdx)
				}
			} else {
				if k == 0 && inlineN == 2 {
					copy(sl[trackerJob0Off:trackerJob0Off+trackerJobRefBytes], sl[trackerJob1Off:trackerJob1Off+trackerJobRefBytes])
				}
				inlineN--
				sl[1] = uint8(inlineN)
				if inlineN == 0 {
					clear(sl)
					sl[0] = trackerSlotDeleted
					g.occupied--
					g.deleted++
				}
			}
			return cur, gid, true
		}
	}

	if ovfIdx > 0 {
		list := g.overflows[ovfIdx-1]
		for k := range list {
			if list[k].ItemIDHash == itemIDHash {
				cur := list[k]
				last := len(list) - 1
				list[k] = list[last]
				list = list[:last]
				g.overflows[ovfIdx-1] = list
				if len(list) == 0 {
					binary.LittleEndian.PutUint32(sl[4:8], 0)
					g.freeOvf = append(g.freeOvf, ovfIdx)
				}
				return cur, gid, true
			}
		}
	}
	return JobRef{}, [16]byte{}, false
}

// GetGroup returns all live Hot/L0/InProg JobRefs for groupID in O(1).
func (g *groupJobTracker) GetGroup(groupID [16]byte) []JobRef {
	if g.tbl == nil {
		return nil
	}
	idx, found, _ := g.findSlotLocked(groupID)
	if !found {
		return nil
	}
	sl := g.tbl.slot(idx)
	inlineN := int(sl[1])
	ovfIdx := binary.LittleEndian.Uint32(sl[4:8])
	total := inlineN
	if ovfIdx > 0 {
		total += len(g.overflows[ovfIdx-1])
	}
	out := make([]JobRef, 0, total)
	for k := 0; k < inlineN; k++ {
		off := trackerJob0Off + k*trackerJobRefBytes
		out = append(out, decodeJobRef(sl[off:off+trackerJobRefBytes]))
	}
	if ovfIdx > 0 {
		out = append(out, g.overflows[ovfIdx-1]...)
	}
	return out
}

// RemoveGroup removes and returns all Hot/L0/InProg JobRefs belonging to groupID.
func (g *groupJobTracker) RemoveGroup(groupID [16]byte) []JobRef {
	if g.tbl == nil {
		return nil
	}
	idx, found, _ := g.findSlotLocked(groupID)
	if !found {
		return nil
	}
	sl := g.tbl.slot(idx)
	inlineN := int(sl[1])
	ovfIdx := binary.LittleEndian.Uint32(sl[4:8])
	out := make([]JobRef, 0, inlineN)
	for k := 0; k < inlineN; k++ {
		off := trackerJob0Off + k*trackerJobRefBytes
		ref := decodeJobRef(sl[off : off+trackerJobRefBytes])
		delete(g.itemToGroup, ref.ItemIDHash)
		out = append(out, ref)
	}
	if ovfIdx > 0 {
		for _, ref := range g.overflows[ovfIdx-1] {
			delete(g.itemToGroup, ref.ItemIDHash)
			out = append(out, ref)
		}
		g.overflows[ovfIdx-1] = g.overflows[ovfIdx-1][:0]
		g.freeOvf = append(g.freeOvf, ovfIdx)
	}
	clear(sl)
	sl[0] = trackerSlotDeleted
	g.occupied--
	g.deleted++
	return out
}

// Clear resets all entries in the off-heap mmap table without unmapping it.
func (g *groupJobTracker) Clear() {
	if g.tbl != nil {
		g.tbl.clearAll()
	}
	g.occupied = 0
	g.deleted = 0
	g.overflows = g.overflows[:0]
	g.freeOvf = g.freeOvf[:0]
	clear(g.itemToGroup)
}

// Close unmaps the off-heap mmap table.
func (g *groupJobTracker) Close() error {
	if g.tbl == nil {
		return nil
	}
	err := g.tbl.close()
	g.tbl = nil
	g.occupied = 0
	g.deleted = 0
	g.overflows = nil
	g.freeOvf = nil
	g.itemToGroup = nil
	return err
}
