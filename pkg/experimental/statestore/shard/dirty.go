package shard

import (
	"math/bits"
	"sync"
	"sync/atomic"
)

const (
	// dirtyFastLimit bounds the memory reserved for shard IDs on each node.
	dirtyFastLimit   = 1 << 16
	dirtyWordCount   = dirtyFastLimit / 64 // 1024 words
	dirtySummaryLen  = dirtyWordCount / 64 // 16 summary words
	dirtyOverflowLen = 64                  // sharded stripes for shardID >= dirtyFastLimit
)

type dirtyOverflowStripe struct {
	mu  sync.Mutex
	ids map[uint32]struct{}
	_   [40]byte // pad to avoid false sharing across stripes
}

// DirtySet lets a node visit shards with pending work without scanning every
// mounted shard.  its zero value is ready for use.
type DirtySet struct {
	summary       [dirtySummaryLen]atomic.Uint64
	words         [dirtyWordCount]atomic.Uint64
	overflowCount atomic.Int64
	overflow      [dirtyOverflowLen]dirtyOverflowStripe
}

// NewDirtySet returns an initialized empty DirtySet.
func NewDirtySet() *DirtySet {
	return &DirtySet{}
}

// MarkDirty requests a visit to shardID.  concurrent requests can share one
// visit.
func (d *DirtySet) MarkDirty(shardID uint32) {
	if shardID < dirtyFastLimit {
		wIdx := shardID >> 6
		bit := uint64(1) << (shardID & 63)
		sIdx := wIdx >> 6
		sBit := uint64(1) << (wIdx & 63)
		// TakeDirty clears the summary before it drains the word.  check
		// both bits so a mark cannot disappear between those operations.
		if d.words[wIdx].Load()&bit != 0 && d.summary[sIdx].Load()&sBit != 0 {
			return
		}
		d.words[wIdx].Or(bit)
		if d.summary[sIdx].Load()&sBit == 0 {
			d.summary[sIdx].Or(sBit)
		}
		return
	}

	st := &d.overflow[shardID&(dirtyOverflowLen-1)]
	st.mu.Lock()
	if st.ids == nil {
		st.ids = make(map[uint32]struct{}, 4)
	}
	if _, exists := st.ids[shardID]; !exists {
		st.ids[shardID] = struct{}{}
		d.overflowCount.Add(1)
	}
	st.mu.Unlock()
}

// TakeDirty appends pending shard IDs to dst and clears their marks.  a caller
// must mark a shard again if it still needs work.
func (d *DirtySet) TakeDirty(dst []uint32) []uint32 {
	for sIdx := range d.summary {
		if d.summary[sIdx].Load() == 0 {
			continue
		}
		sm := d.summary[sIdx].Swap(0)
		baseWord := uint32(sIdx) << 6
		for sm != 0 {
			tz := uint32(bits.TrailingZeros64(sm))
			sm &= sm - 1
			wIdx := baseWord + tz
			w := d.words[wIdx].Swap(0)
			baseID := wIdx << 6
			for w != 0 {
				bit := uint32(bits.TrailingZeros64(w))
				w &= w - 1
				dst = append(dst, baseID+bit)
			}
		}
	}

	if d.overflowCount.Load() > 0 {
		for i := range d.overflow {
			st := &d.overflow[i]
			st.mu.Lock()
			if n := len(st.ids); n > 0 {
				for id := range st.ids {
					dst = append(dst, id)
				}
				clear(st.ids)
				d.overflowCount.Add(-int64(n))
			}
			st.mu.Unlock()
		}
	}
	return dst
}

// Remove clears a shard's mark when it leaves the node.
func (d *DirtySet) Remove(shardID uint32) {
	if shardID < dirtyFastLimit {
		wIdx := shardID >> 6
		bit := uint64(1) << (shardID & 63)
		if d.words[wIdx].Load()&bit != 0 {
			d.words[wIdx].And(^bit)
		}
		return
	}

	st := &d.overflow[shardID&(dirtyOverflowLen-1)]
	st.mu.Lock()
	if _, exists := st.ids[shardID]; exists {
		delete(st.ids, shardID)
		d.overflowCount.Add(-1)
	}
	st.mu.Unlock()
}

// Len counts marked shards.  a concurrent drain can change the count during
// the scan.
func (d *DirtySet) Len() int {
	n := 0
	for i := range d.words {
		if w := d.words[i].Load(); w != 0 {
			n += bits.OnesCount64(w)
		}
	}
	if oc := d.overflowCount.Load(); oc > 0 {
		n += int(oc)
	}
	return n
}
