package desc

import (
	"encoding/binary"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	indexMinCap = 16
)

// indexSlot is an 8-byte pointer-free open-addressed hash table slot.
// hashTag stores the low 32 bits of the key's mixed hash (used both as a fast
// mismatch filter and as the exact home-bucket hash for backward-shift
// deletion and table resize). slotPlus1 == 0 marks an empty slot.
type indexSlot struct {
	hashTag   uint32
	slotPlus1 uint32
}

// slotIndex is a compact, pointer-free, open-addressed linear-probing hash
// table using backward-shift deletion (zero tombstones). When keepMin is true,
// an empty table retains a minimum-sized indexMinCap slice to avoid allocations
// across empty/active hot cycles; reclaim() drops empty tables back to nil.
type slotIndex struct {
	entries []indexSlot
	count   uint32
}

func (idx *slotIndex) len() uint32 {
	return idx.count
}

func (idx *slotIndex) bytes() int64 {
	return int64(cap(idx.entries)) * int64(unsafe.Sizeof(indexSlot{}))
}

func (idx *slotIndex) lookup(hash uint32, match func(slot uint32) bool) (uint32, bool) {
	n := uint32(len(idx.entries))
	if n == 0 {
		return 0, false
	}
	mask := n - 1
	pos := hash & mask
	for {
		e := idx.entries[pos]
		if e.slotPlus1 == 0 {
			return 0, false
		}
		if e.hashTag == hash {
			slot := e.slotPlus1 - 1
			if match(slot) {
				return slot, true
			}
		}
		pos = (pos + 1) & mask
	}
}

func (idx *slotIndex) insert(hash uint32, slot uint32) {
	if len(idx.entries) == 0 {
		idx.entries = make([]indexSlot, indexMinCap)
	} else if uint64(idx.count+1)*4 >= uint64(len(idx.entries))*3 {
		idx.resize(len(idx.entries) * 2)
	}
	mask := uint32(len(idx.entries) - 1)
	pos := hash & mask
	for idx.entries[pos].slotPlus1 != 0 {
		pos = (pos + 1) & mask
	}
	idx.entries[pos] = indexSlot{
		hashTag:   hash,
		slotPlus1: slot + 1,
	}
	idx.count++
}

func (idx *slotIndex) updateSlot(hash uint32, oldSlot, newSlot uint32) bool {
	n := uint32(len(idx.entries))
	if n == 0 {
		return false
	}
	mask := n - 1
	target := oldSlot + 1
	pos := hash & mask
	for {
		e := idx.entries[pos]
		if e.slotPlus1 == 0 {
			return false
		}
		if e.hashTag == hash && e.slotPlus1 == target {
			idx.entries[pos].slotPlus1 = newSlot + 1
			return true
		}
		pos = (pos + 1) & mask
	}
}

func (idx *slotIndex) delete(hash uint32, slot uint32, keepMin bool) bool {
	n := uint32(len(idx.entries))
	if n == 0 {
		return false
	}
	mask := n - 1
	target := slot + 1
	pos := hash & mask
	for {
		e := idx.entries[pos]
		if e.slotPlus1 == 0 {
			return false
		}
		if e.hashTag == hash && e.slotPlus1 == target {
			idx.deleteAt(pos, mask)
			idx.count--
			idx.maybeShrink(keepMin)
			return true
		}
		pos = (pos + 1) & mask
	}
}

// deleteAt removes the entry at i and shifts subsequent entries in the probe
// cluster backward to preserve the linear-probing invariant without tombstones.
func (idx *slotIndex) deleteAt(i uint32, mask uint32) {
	entries := idx.entries
	j := i
	for {
		j = (j + 1) & mask
		e := entries[j]
		if e.slotPlus1 == 0 {
			entries[i] = indexSlot{}
			return
		}
		home := e.hashTag & mask
		if ((i - home) & mask) < ((j - home) & mask) {
			entries[i] = e
			i = j
		}
	}
}

func (idx *slotIndex) maybeShrink(keepMin bool) {
	if idx.count == 0 {
		if !keepMin {
			idx.entries = nil
		} else if len(idx.entries) > indexMinCap {
			idx.entries = make([]indexSlot, indexMinCap)
		}
		return
	}
	curCap := len(idx.entries)
	if curCap <= indexMinCap {
		return
	}
	// Shrink when load factor drops to <= 12.5%, halving down to a target load
	// factor around 25% to avoid grow/shrink oscillation.
	if uint64(idx.count)*8 <= uint64(curCap) {
		newCap := curCap / 2
		for newCap > indexMinCap && uint64(idx.count)*4 <= uint64(newCap/2) {
			newCap /= 2
		}
		idx.resize(newCap)
	}
}

func (idx *slotIndex) reclaim() {
	if idx.count == 0 {
		idx.entries = nil
	}
}

func (idx *slotIndex) resize(newCap int) {
	old := idx.entries
	next := make([]indexSlot, newCap)
	mask := uint32(newCap - 1)
	for _, e := range old {
		if e.slotPlus1 == 0 {
			continue
		}
		pos := e.hashTag & mask
		for next[pos].slotPlus1 != 0 {
			pos = (pos + 1) & mask
		}
		next[pos] = e
	}
	idx.entries = next
}

// mix64 applies the splitmix64 avalanche finalizer.
func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

func hashQueueID(id uint64) uint32 {
	return uint32(mix64(id))
}

func hashPtrParts(scopeHandle uint32, bucketVer uint32, bucketID uint64, keyHash uint64) uint32 {
	h := mix64(uint64(scopeHandle)<<32 | uint64(bucketVer))
	h = mix64(h ^ bucketID)
	h = mix64(h ^ keyHash)
	return uint32(h)
}

func hashScopePath(s queue.ScopePath) uint32 {
	h := mix64(binary.LittleEndian.Uint64(s.L1[0:8]) ^ 0x9e3779b97f4a7c15)
	h = mix64(h ^ binary.LittleEndian.Uint64(s.L1[8:16]))
	h = mix64(h ^ binary.LittleEndian.Uint64(s.L2[0:8]))
	h = mix64(h ^ binary.LittleEndian.Uint64(s.L2[8:16]))
	h = mix64(h ^ binary.LittleEndian.Uint64(s.L3[0:8]))
	h = mix64(h ^ binary.LittleEndian.Uint64(s.L3[8:16]))
	h = mix64(h ^ binary.LittleEndian.Uint64(s.L4[0:8]))
	h = mix64(h ^ binary.LittleEndian.Uint64(s.L4[8:16]))
	return uint32(h)
}

func hashItemKey32(k queue.ItemKey) uint32 {
	h := mix64(binary.LittleEndian.Uint64(k[0:8]) ^ 0x9e3779b97f4a7c15)
	h = mix64(h ^ binary.LittleEndian.Uint64(k[8:16]))
	return uint32(h)
}

func itemKeyPrefix64(k queue.ItemKey) uint64 {
	return binary.LittleEndian.Uint64(k[0:8])
}
