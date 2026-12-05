package queue

import (
	"encoding/binary"
	"fmt"
	"sync"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/statestore/coldqueue"
)

const (
	jobFlagInHot      uint8 = 1 << 0
	jobFlagInL0       uint8 = 1 << 1
	jobFlagInCold     uint8 = 1 << 2
	jobFlagInProg     uint8 = 1 << 3
	jobFlagHasColdLoc uint8 = 1 << 4
	jobFlagCanceled   uint8 = 1 << 5
	jobFlagInColdFIFO uint8 = 1 << 6

	// Off-heap mmap slot layout for GroupJobTracker:
	//   [0]       state (0=empty, 1=occupied, 2=tombstone)
	//   [1]       inlineCount (0..2)
	//   [2..4]    reserved
	//   [4..8]    overflowIdx (0 = none, else 1-based index into overflow slice)
	//   [8..24]   groupID [16]byte
	//   [24..80]  job0 (56 bytes)
	//   [80..136] job1 (56 bytes)
	// Total = 136 bytes per slot (pointer-free, zero Go GC scanning).
	trackerSlotSize      = 136
	trackerJobRefBytes   = 56
	trackerJobRefBytesV1 = 40
	trackerJob0Off       = 24
	trackerJob1Off       = 80

	trackerSlotEmpty    uint8 = 0
	trackerSlotOccupied uint8 = 1
	trackerSlotDeleted  uint8 = 2

	trackerInitialSlots = 1024
)

// JobRef is a fixed-size, pointer-free reference to one live queue item tracked
// by GroupJobTracker.
type JobRef struct {
	ItemIDHash     uint64
	PointerHash    coldqueue.PointerHash
	AtMS           int64
	EnqueueLSN     uint64
	LastMutLSN     uint64
	ColdBlockEpoch uint64
	ColdBlockID    uint32
	ColdSlot       uint16
	ColdBlkType    coldqueue.BlockType
	StateFlags     uint8
}

func (r JobRef) mutLSN() uint64 {
	if r.LastMutLSN > r.EnqueueLSN {
		return r.LastMutLSN
	}
	return r.EnqueueLSN
}

func encodeJobRef(dst []byte, ref JobRef) {
	binary.LittleEndian.PutUint64(dst[0:8], ref.ItemIDHash)
	binary.LittleEndian.PutUint64(dst[8:16], uint64(ref.PointerHash))
	binary.LittleEndian.PutUint64(dst[16:24], uint64(ref.AtMS))
	binary.LittleEndian.PutUint64(dst[24:32], ref.EnqueueLSN)
	binary.LittleEndian.PutUint64(dst[32:40], ref.LastMutLSN)
	binary.LittleEndian.PutUint64(dst[40:48], ref.ColdBlockEpoch)
	binary.LittleEndian.PutUint32(dst[48:52], ref.ColdBlockID)
	binary.LittleEndian.PutUint16(dst[52:54], ref.ColdSlot)
	dst[54] = byte(ref.ColdBlkType)
	dst[55] = ref.StateFlags
}

func decodeJobRef(src []byte) JobRef {
	return JobRef{
		ItemIDHash:     binary.LittleEndian.Uint64(src[0:8]),
		PointerHash:    coldqueue.PointerHash(binary.LittleEndian.Uint64(src[8:16])),
		AtMS:           int64(binary.LittleEndian.Uint64(src[16:24])),
		EnqueueLSN:     binary.LittleEndian.Uint64(src[24:32]),
		LastMutLSN:     binary.LittleEndian.Uint64(src[32:40]),
		ColdBlockEpoch: binary.LittleEndian.Uint64(src[40:48]),
		ColdBlockID:    binary.LittleEndian.Uint32(src[48:52]),
		ColdSlot:       binary.LittleEndian.Uint16(src[52:54]),
		ColdBlkType:    coldqueue.BlockType(src[54]),
		StateFlags:     src[55],
	}
}

func decodeJobRefV1(src []byte) JobRef {
	enq := binary.LittleEndian.Uint64(src[24:32])
	return JobRef{
		ItemIDHash:  binary.LittleEndian.Uint64(src[0:8]),
		PointerHash: coldqueue.PointerHash(binary.LittleEndian.Uint64(src[8:16])),
		AtMS:        int64(binary.LittleEndian.Uint64(src[16:24])),
		EnqueueLSN:  enq,
		LastMutLSN:  enq,
		ColdBlockID: binary.LittleEndian.Uint32(src[32:36]),
		ColdSlot:    binary.LittleEndian.Uint16(src[36:38]),
		ColdBlkType: coldqueue.BlockType(src[38]),
		StateFlags:  src[39],
	}
}

type coldLiveEntry struct {
	ptrHash    coldqueue.PointerHash
	enqueueLSN uint64
	mutLSN     uint64
}

// groupJobTracker is an off-heap mmap open-addressed hash table mapping
// GroupID [16]byte -> inline 2×JobRef + overflow for groups with > 2 live jobs.
//
// All methods (except IsLiveColdItem, which uses the leaf coldLiveMu lock)
// must be called while holding Table.trackerMu (QueueTracker).
type groupJobTracker struct {
	tbl       *mmapTable
	occupied  int
	deleted   int
	overflows [][]JobRef // 1-based indexed by overflowIdx stored in mmap slot
	freeOvf   []uint32

	// itemToGroup enables O(1) lookup of GroupID from ItemIDHash (for CancelItem
	// when caller omits GroupID, and state-transition updates).
	itemToGroup map[uint64][16]byte
	// ptrByHash maps active PointerHash -> PointerKey so CancelGroup/BulkCancel
	// and ItemsByGroup can resolve stripes and full PointerKeys in O(1).
	// Entries are reference-counted by ptrRefCount and pruned when 0 live jobs
	// remain on the pointer.
	ptrByHash   map[coldqueue.PointerHash]PointerKey
	ptrRefCount map[coldqueue.PointerHash]int64

	// coldLive mirrors the exact set of tracked items with jobFlagInCold set,
	// guarded by a strict leaf RWMutex (never acquires any other lock) so
	// ColdQueueStore TombstoneCheck callbacks evaluate liveness in O(1) with
	// zero full-shard scan, zero allocations, and zero lockrank inversions.
	coldLiveMu sync.RWMutex
	coldLive   map[uint64]coldLiveEntry
}

func newGroupJobTracker() (*groupJobTracker, error) {
	tbl, err := newMmapTable(trackerInitialSlots, trackerSlotSize)
	if err != nil {
		return nil, err
	}
	return &groupJobTracker{
		tbl:         tbl,
		itemToGroup: make(map[uint64][16]byte),
		ptrByHash:   make(map[coldqueue.PointerHash]PointerKey),
		ptrRefCount: make(map[coldqueue.PointerHash]int64),
		coldLive:    make(map[uint64]coldLiveEntry),
	}, nil
}

func (g *groupJobTracker) RegisterPointer(ptr PointerKey) {
	g.ptrByHash[ptr.PointerHash()] = ptr
}

func (g *groupJobTracker) UnregisterPointerIfUnused(ptr PointerKey) {
	h := ptr.PointerHash()
	if g.ptrRefCount[h] <= 0 {
		delete(g.ptrRefCount, h)
		delete(g.ptrByHash, h)
	}
}

func (g *groupJobTracker) incPtrRefLocked(h coldqueue.PointerHash) {
	g.ptrRefCount[h]++
}

func (g *groupJobTracker) decPtrRefLocked(h coldqueue.PointerHash) {
	c := g.ptrRefCount[h]
	if c <= 1 {
		delete(g.ptrRefCount, h)
		delete(g.ptrByHash, h)
		return
	}
	g.ptrRefCount[h] = c - 1
}

func (g *groupJobTracker) setColdLive(itemIDHash uint64, ptrHash coldqueue.PointerHash, enqueueLSN uint64, mutLSN uint64) {
	g.coldLiveMu.Lock()
	g.coldLive[itemIDHash] = coldLiveEntry{ptrHash: ptrHash, enqueueLSN: enqueueLSN, mutLSN: mutLSN}
	g.coldLiveMu.Unlock()
}

func (g *groupJobTracker) delColdLive(itemIDHash uint64) {
	g.coldLiveMu.Lock()
	delete(g.coldLive, itemIDHash)
	g.coldLiveMu.Unlock()
}

// IsLiveColdItem reports in O(1) (0 allocs, leaf RLock) whether itemIDHash is
// currently tracked as a live cold item with matching enqueueLSN (and matching
// ptrHash when filterPtr is true).
func (g *groupJobTracker) IsLiveColdItem(filterPtr bool, ptrHash coldqueue.PointerHash, itemIDHash uint64, enqueueLSN uint64) bool {
	g.coldLiveMu.RLock()
	ent, ok := g.coldLive[itemIDHash]
	g.coldLiveMu.RUnlock()
	if !ok || ent.enqueueLSN != enqueueLSN {
		return false
	}
	if filterPtr && ent.ptrHash != ptrHash {
		return false
	}
	return true
}

// IsLiveColdItemMut reports in O(1) (0 allocs, leaf RLock) whether itemIDHash
// is currently tracked as a live cold item with matching enqueueLSN,
// itemMutLSN >= tracked mutLSN, and matching ptrHash when filterPtr is true.
func (g *groupJobTracker) IsLiveColdItemMut(filterPtr bool, ptrHash coldqueue.PointerHash, itemIDHash uint64, enqueueLSN uint64, itemMutLSN uint64) bool {
	g.coldLiveMu.RLock()
	ent, ok := g.coldLive[itemIDHash]
	g.coldLiveMu.RUnlock()
	if !ok || ent.enqueueLSN != enqueueLSN || itemMutLSN < ent.mutLSN {
		return false
	}
	if filterPtr && ent.ptrHash != ptrHash {
		return false
	}
	return true
}

func (g *groupJobTracker) LookupPointer(h coldqueue.PointerHash) (PointerKey, bool) {
	p, ok := g.ptrByHash[h]
	return p, ok
}

func (g *groupJobTracker) PointersByGroupScope(scope [16]byte) []PointerKey {
	var out []PointerKey
	for _, p := range g.ptrByHash {
		if p.Scope.L4 == scope {
			out = append(out, p)
		}
	}
	return out
}

func hashGroupID(id [16]byte) uint64 {
	return xxhash.Sum64(id[:])
}

func (g *groupJobTracker) maybeGrowLocked() error {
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

// Upsert inserts or updates ref for groupID, propagating any off-heap mmap
// growth error instead of silently dropping entries.
func (g *groupJobTracker) Upsert(groupID [16]byte, ref JobRef) error {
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
		g.incPtrRefLocked(ref.PointerHash)
		if ref.StateFlags&jobFlagInCold != 0 {
			g.setColdLive(ref.ItemIDHash, ref.PointerHash, ref.EnqueueLSN, ref.mutLSN())
		}
		return nil
	}

	inlineN := int(sl[1])
	for k := 0; k < inlineN; k++ {
		off := trackerJob0Off + k*trackerJobRefBytes
		cur := decodeJobRef(sl[off : off+trackerJobRefBytes])
		if cur.ItemIDHash == ref.ItemIDHash {
			encodeJobRef(sl[off:off+trackerJobRefBytes], ref)
			if cur.PointerHash != ref.PointerHash {
				g.decPtrRefLocked(cur.PointerHash)
				g.incPtrRefLocked(ref.PointerHash)
			}
			wasCold := cur.StateFlags&jobFlagInCold != 0
			isCold := ref.StateFlags&jobFlagInCold != 0
			if isCold {
				g.setColdLive(ref.ItemIDHash, ref.PointerHash, ref.EnqueueLSN, ref.mutLSN())
			} else if wasCold {
				g.delColdLive(ref.ItemIDHash)
			}
			return nil
		}
	}
	ovfIdx := binary.LittleEndian.Uint32(sl[4:8])
	if ovfIdx > 0 {
		list := g.overflows[ovfIdx-1]
		for k := range list {
			if list[k].ItemIDHash == ref.ItemIDHash {
				cur := list[k]
				list[k] = ref
				if cur.PointerHash != ref.PointerHash {
					g.decPtrRefLocked(cur.PointerHash)
					g.incPtrRefLocked(ref.PointerHash)
				}
				wasCold := cur.StateFlags&jobFlagInCold != 0
				isCold := ref.StateFlags&jobFlagInCold != 0
				if isCold {
					g.setColdLive(ref.ItemIDHash, ref.PointerHash, ref.EnqueueLSN, ref.mutLSN())
				} else if wasCold {
					g.delColdLive(ref.ItemIDHash)
				}
				return nil
			}
		}
	}

	// Not found yet: append to inline slot if room, else overflow.
	if inlineN < 2 {
		off := trackerJob0Off + inlineN*trackerJobRefBytes
		encodeJobRef(sl[off:off+trackerJobRefBytes], ref)
		sl[1] = uint8(inlineN + 1)
		g.incPtrRefLocked(ref.PointerHash)
		if ref.StateFlags&jobFlagInCold != 0 {
			g.setColdLive(ref.ItemIDHash, ref.PointerHash, ref.EnqueueLSN, ref.mutLSN())
		}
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
	g.incPtrRefLocked(ref.PointerHash)
	if ref.StateFlags&jobFlagInCold != 0 {
		g.setColdLive(ref.ItemIDHash, ref.PointerHash, ref.EnqueueLSN, ref.mutLSN())
	}
	return nil
}

// GetByItem returns the JobRef and GroupID for itemIDHash if tracked.
func (g *groupJobTracker) GetByItem(itemIDHash uint64) (JobRef, [16]byte, bool) {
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
func (g *groupJobTracker) UpdateItem(itemIDHash uint64, fn func(*JobRef)) bool {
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
			oldPtrHash := cur.PointerHash
			oldFlags := cur.StateFlags
			oldLSN := cur.EnqueueLSN
			oldMutLSN := cur.mutLSN()
			fn(&cur)
			encodeJobRef(sl[off:off+trackerJobRefBytes], cur)
			if cur.PointerHash != oldPtrHash {
				g.decPtrRefLocked(oldPtrHash)
				g.incPtrRefLocked(cur.PointerHash)
			}
			wasCold := oldFlags&jobFlagInCold != 0
			isCold := cur.StateFlags&jobFlagInCold != 0
			if isCold && (!wasCold || cur.PointerHash != oldPtrHash || cur.EnqueueLSN != oldLSN || cur.mutLSN() != oldMutLSN) {
				g.setColdLive(cur.ItemIDHash, cur.PointerHash, cur.EnqueueLSN, cur.mutLSN())
			} else if wasCold && !isCold {
				g.delColdLive(cur.ItemIDHash)
			}
			return true
		}
	}
	ovfIdx := binary.LittleEndian.Uint32(sl[4:8])
	if ovfIdx > 0 {
		list := g.overflows[ovfIdx-1]
		for k := range list {
			if list[k].ItemIDHash == itemIDHash {
				oldPtrHash := list[k].PointerHash
				oldFlags := list[k].StateFlags
				oldLSN := list[k].EnqueueLSN
				oldMutLSN := list[k].mutLSN()
				fn(&list[k])
				cur := list[k]
				if cur.PointerHash != oldPtrHash {
					g.decPtrRefLocked(oldPtrHash)
					g.incPtrRefLocked(cur.PointerHash)
				}
				wasCold := oldFlags&jobFlagInCold != 0
				isCold := cur.StateFlags&jobFlagInCold != 0
				if isCold && (!wasCold || cur.PointerHash != oldPtrHash || cur.EnqueueLSN != oldLSN || cur.mutLSN() != oldMutLSN) {
					g.setColdLive(cur.ItemIDHash, cur.PointerHash, cur.EnqueueLSN, cur.mutLSN())
				} else if wasCold && !isCold {
					g.delColdLive(cur.ItemIDHash)
				}
				return true
			}
		}
	}
	return false
}

// RemoveItem removes one JobRef by itemIDHash and returns it.
func (g *groupJobTracker) RemoveItem(itemIDHash uint64) (JobRef, [16]byte, bool) {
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
			g.decPtrRefLocked(cur.PointerHash)
			if cur.StateFlags&jobFlagInCold != 0 {
				g.delColdLive(cur.ItemIDHash)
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
				g.decPtrRefLocked(cur.PointerHash)
				if cur.StateFlags&jobFlagInCold != 0 {
					g.delColdLive(cur.ItemIDHash)
				}
				return cur, gid, true
			}
		}
	}
	return JobRef{}, [16]byte{}, false
}

// GetGroup returns all live JobRefs for groupID in O(1).
func (g *groupJobTracker) GetGroup(groupID [16]byte) []JobRef {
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

// RemoveGroup removes and returns all JobRefs belonging to groupID.
func (g *groupJobTracker) RemoveGroup(groupID [16]byte) []JobRef {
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
		g.decPtrRefLocked(ref.PointerHash)
		if ref.StateFlags&jobFlagInCold != 0 {
			g.delColdLive(ref.ItemIDHash)
		}
		out = append(out, ref)
	}
	if ovfIdx > 0 {
		for _, ref := range g.overflows[ovfIdx-1] {
			delete(g.itemToGroup, ref.ItemIDHash)
			g.decPtrRefLocked(ref.PointerHash)
			if ref.StateFlags&jobFlagInCold != 0 {
				g.delColdLive(ref.ItemIDHash)
			}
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

// RemoveMatchingCold removes and returns all cold JobRefs matching pred
// (used by OpBulkCancel and OpCancelPointer to decrement coldCount exactly once).
func (g *groupJobTracker) RemoveMatchingCold(pred func(groupID [16]byte, ref JobRef) bool) []JobRef {
	var toRemove []uint64
	for i := 0; i < g.tbl.slots; i++ {
		sl := g.tbl.slot(i)
		if sl[0] != trackerSlotOccupied {
			continue
		}
		var gid [16]byte
		copy(gid[:], sl[8:24])
		inlineN := int(sl[1])
		for k := 0; k < inlineN; k++ {
			off := trackerJob0Off + k*trackerJobRefBytes
			ref := decodeJobRef(sl[off : off+trackerJobRefBytes])
			if ref.StateFlags&jobFlagInCold != 0 && pred(gid, ref) {
				toRemove = append(toRemove, ref.ItemIDHash)
			}
		}
		ovfIdx := binary.LittleEndian.Uint32(sl[4:8])
		if ovfIdx > 0 {
			for _, ref := range g.overflows[ovfIdx-1] {
				if ref.StateFlags&jobFlagInCold != 0 && pred(gid, ref) {
					toRemove = append(toRemove, ref.ItemIDHash)
				}
			}
		}
	}
	if len(toRemove) == 0 {
		return nil
	}
	out := make([]JobRef, 0, len(toRemove))
	for _, id := range toRemove {
		if ref, _, ok := g.RemoveItem(id); ok {
			out = append(out, ref)
		}
	}
	return out
}

// isColdWheelRef reports whether a tracked cold JobRef resides in the Cold
// Timing Wheel rather than a Cold FIFO lane.  only jobFlagInColdFIFO tells them
// apart.  a wheel item flushed from a wheel staging slab has a
// BlockTypeFIFOSharedSlab hint, and counting it as FIFO keeps PromoteDue from
// making it hot.
func isColdWheelRef(ref JobRef) bool {
	return ref.StateFlags&jobFlagInCold != 0 && ref.StateFlags&jobFlagInColdFIFO == 0
}

// ColdWheelRefsByPointer returns all live cold timer-wheel (non-FIFO) JobRefs
// belonging to ptrHash whose AtMS falls within [fromMS, untilMS] (0 bounds are
// open), sorted by (AtMS, ItemIDHash). Caller holds trackerMu.
func (g *groupJobTracker) ColdWheelRefsByPointer(ptrHash coldqueue.PointerHash, fromMS, untilMS int64) []JobRef {
	var out []JobRef
	for i := 0; i < g.tbl.slots; i++ {
		sl := g.tbl.slot(i)
		if sl[0] != trackerSlotOccupied {
			continue
		}
		inlineN := int(sl[1])
		for k := 0; k < inlineN; k++ {
			off := trackerJob0Off + k*trackerJobRefBytes
			ref := decodeJobRef(sl[off : off+trackerJobRefBytes])
			if ref.PointerHash == ptrHash &&
				isColdWheelRef(ref) &&
				(fromMS == 0 || ref.AtMS >= fromMS) &&
				(untilMS == 0 || ref.AtMS <= untilMS) {
				out = append(out, ref)
			}
		}
		ovfIdx := binary.LittleEndian.Uint32(sl[4:8])
		if ovfIdx > 0 {
			for _, ref := range g.overflows[ovfIdx-1] {
				if ref.PointerHash == ptrHash &&
					isColdWheelRef(ref) &&
					(fromMS == 0 || ref.AtMS >= fromMS) &&
					(untilMS == 0 || ref.AtMS <= untilMS) {
					out = append(out, ref)
				}
			}
		}
	}
	return out
}

// ColdWheelMinAtByPointers computes the minimum AtMS across all live Cold
// Timing Wheel items for each PointerHash in targets in a single table scan.
// Caller holds trackerMu.
func (g *groupJobTracker) ColdWheelMinAtByPointers(targets map[coldqueue.PointerHash]struct{}) map[coldqueue.PointerHash]int64 {
	if len(targets) == 0 {
		return nil
	}
	out := make(map[coldqueue.PointerHash]int64, len(targets))
	consider := func(ref JobRef) {
		if !isColdWheelRef(ref) {
			return
		}
		if _, wanted := targets[ref.PointerHash]; !wanted {
			return
		}
		if prev, ok := out[ref.PointerHash]; !ok || ref.AtMS < prev {
			out[ref.PointerHash] = ref.AtMS
		}
	}
	for i := 0; i < g.tbl.slots; i++ {
		sl := g.tbl.slot(i)
		if sl[0] != trackerSlotOccupied {
			continue
		}
		inlineN := int(sl[1])
		for k := 0; k < inlineN; k++ {
			off := trackerJob0Off + k*trackerJobRefBytes
			consider(decodeJobRef(sl[off : off+trackerJobRefBytes]))
		}
		ovfIdx := binary.LittleEndian.Uint32(sl[4:8])
		if ovfIdx > 0 {
			for _, ref := range g.overflows[ovfIdx-1] {
				consider(ref)
			}
		}
	}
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
	clear(g.ptrByHash)
	clear(g.ptrRefCount)
	g.coldLiveMu.Lock()
	clear(g.coldLive)
	g.coldLiveMu.Unlock()
}

// Close unmaps the off-heap mmap table.
func (g *groupJobTracker) Close() error {
	if g.tbl == nil {
		return nil
	}
	err := g.tbl.close()
	g.tbl = nil
	return err
}
