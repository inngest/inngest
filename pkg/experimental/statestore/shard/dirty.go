package shard

import (
	"math/bits"
	"sync"
	"sync/atomic"
)

const (
	// dirtyFastLimit is the exclusive upper bound for the lock-free 2-level
	// atomic bitmap fast path (65,536 shards = 1,024 uint64 words = 8 KiB).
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

// DirtySet tracks shards with pending work (WAL reclaim, commit persistence,
// sweeps, or maintenance) with zero global lock on the MarkDirty write fast
// path.
//
// Shard IDs in [0, 65536) use a lock-free two-level atomic bitmap: repeated
// MarkDirty calls on an already-dirty shard perform a single atomic load with
// zero writes or contention, and TakeDirty visits only dirty words via the
// 16-word summary bitmap. Shard IDs >= 65536 fall back to 64 sharded stripes.
//
// The zero value of DirtySet is ready for use.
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

// MarkDirty marks shardID as having pending work. Safe for concurrent calls
// from arbitrary goroutines without taking a global lock.
func (d *DirtySet) MarkDirty(shardID uint32) {
	if shardID < dirtyFastLimit {
		wIdx := shardID >> 6
		bit := uint64(1) << (shardID & 63)
		sIdx := wIdx >> 6
		sBit := uint64(1) << (wIdx & 63)
		// Fast check: avoid atomic RMWs when both the shard bit and its summary
		// bit are already visible (checking summary too ensures MarkDirty never
		// returns before TakeDirty can observe the bit).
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

// TakeDirty atomically drains all currently dirty shard IDs, appending them to
// dst and returning the extended slice. Only non-zero bitmap words (and
// non-empty overflow stripes when overflowCount > 0) are visited.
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

// Remove clears shardID from the dirty set (for example when a shard closes or
// is removed from the node).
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

// Len returns the instantaneous count of dirty shards in d.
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
