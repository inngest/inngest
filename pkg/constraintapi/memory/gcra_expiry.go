package memory

import (
	"sort"
	"sync"
	"sync/atomic"
)

// gcraDrainWalkLimit is the largest second gap drain walks sequentially via
// direct map lookups.  In steady state housekeeping runs every 5s (gap <= 5),
// so drain does O(1) lookups regardless of how many future buckets exist
// (e.g., 86,400 buckets for 24h rate limits).  Large fake-clock jumps in tests
// fall back to ranging over populated buckets.
const gcraDrainWalkLimit = 1024

// gcraExpiryBucket holds the cell keys scheduled for expiry check in one
// second.  drained is set once the sweeper removes the bucket or marks an
// orphaned empty bucket at/below swept.
type gcraExpiryBucket struct {
	mu      sync.Mutex
	drained bool
	keys    []cellKey
}

// gcraExpiryIndex tracks GCRA cell keys by expiry second so housekeeping is
// O(expired) rather than scanning every live cell in Manager.gcra.
//
// Each gcraCell stores its active bucket tag (sec + 1, or 0 when unindexed) in
// gcraCell.indexedBucket.  Hot keys updated repeatedly while still live incur
// zero expiry-index writes; when their scheduled bucket eventually drains,
// reapGCRA re-schedules live cells once at their current expiresAt.
type gcraExpiryIndex struct {
	buckets sync.Map // int64 second -> *gcraExpiryBucket
	swept   atomic.Int64
}

func newGCRAExpiryIndex(nowMS int64) *gcraExpiryIndex {
	e := &gcraExpiryIndex{}
	e.swept.Store(nowMS/1000 - 1)
	return e
}

func (e *gcraExpiryIndex) bucket(sec int64) *gcraExpiryBucket {
	if v, ok := e.buckets.Load(sec); ok {
		return v.(*gcraExpiryBucket)
	}
	v, _ := e.buckets.LoadOrStore(sec, &gcraExpiryBucket{})
	return v.(*gcraExpiryBucket)
}

func (e *gcraExpiryIndex) advanceSwept(sec int64) {
	for {
		cur := e.swept.Load()
		if cur >= sec || e.swept.CompareAndSwap(cur, sec) {
			return
		}
	}
}

// schedule ensures c has a queued check at or before bucket(expiresAtMS).
// When c is already indexed at an earlier or equal undrained bucket, schedule
// returns immediately with one atomic load and no locks.
func (e *gcraExpiryIndex) schedule(c *gcraCell, key cellKey, expiresAtMS int64) {
	sec := max(expiresAtMS/1000, 0)
	for {
		if first := e.swept.Load() + 1; sec < first {
			sec = first
		}
		tag := sec + 1
		cur := c.indexedBucket.Load()
		if cur != 0 && cur <= tag {
			return
		}
		if !c.alive() {
			return
		}
		b := e.bucket(sec)
		b.mu.Lock()
		if b.drained || sec <= e.swept.Load() {
			empty := len(b.keys) == 0
			if empty {
				b.drained = true
			}
			b.mu.Unlock()
			if empty {
				e.buckets.CompareAndDelete(sec, b)
			}
			sec++
			continue
		}
		if !c.indexedBucket.CompareAndSwap(cur, tag) {
			b.mu.Unlock()
			continue
		}
		b.keys = append(b.keys, key)
		b.mu.Unlock()
		return
	}
}

func (e *gcraExpiryIndex) drainBucket(sec int64, b *gcraExpiryBucket, fn func(sec int64, key cellKey)) {
	b.mu.Lock()
	b.drained = true
	keys := b.keys
	b.keys = nil
	b.mu.Unlock()
	for _, key := range keys {
		fn(sec, key)
	}
}

// drain removes every bucket through nowMS/1000 - 1 and calls fn for each
// queued key.  Callers serialize drain via Manager.hkMu.
func (e *gcraExpiryIndex) drain(nowMS int64, fn func(sec int64, key cellKey)) {
	last := nowMS/1000 - 1
	prev := e.swept.Load()
	if prev >= last {
		return
	}
	e.advanceSwept(last)

	if last-prev <= gcraDrainWalkLimit {
		for sec := prev + 1; sec <= last; sec++ {
			v, ok := e.buckets.LoadAndDelete(sec)
			if !ok {
				continue
			}
			e.drainBucket(sec, v.(*gcraExpiryBucket), fn)
		}
		return
	}

	var secs []int64
	e.buckets.Range(func(k, _ any) bool {
		if sec := k.(int64); sec <= last {
			secs = append(secs, sec)
		}
		return true
	})
	sort.Slice(secs, func(i, j int) bool { return secs[i] < secs[j] })
	for _, sec := range secs {
		v, ok := e.buckets.LoadAndDelete(sec)
		if !ok {
			continue
		}
		e.drainBucket(sec, v.(*gcraExpiryBucket), fn)
	}
}

// bucketCount is for tests.
func (e *gcraExpiryIndex) bucketCount() int {
	n := 0
	e.buckets.Range(func(any, any) bool { n++; return true })
	return n
}

// reapGCRA drops expired GCRA cells whose scheduled expiry bucket has passed,
// and re-schedules cells whose TAT was extended past nowMS.  Caller holds
// m.hkMu.
func (m *Manager) reapGCRA(nowMS int64) {
	m.gcraExpiry.drain(nowMS, func(sec int64, key cellKey) {
		v, ok := m.gcra.Load(key)
		if !ok {
			return
		}
		c := v.(*gcraCell)
		tag := sec + 1
		if !c.indexedBucket.CompareAndSwap(tag, 0) {
			return
		}
		for {
			// Skip applyMu when the cell is already known to be dead or still
			// live (re-indexing a live cell does not retire its version).
			if st := c.state.Load(); st == deadGCRA {
				return
			} else if st != nil && st.expiresAt > nowMS {
				m.gcraExpiry.schedule(c, key, st.expiresAt)
				return
			}
			m.applyMu.Lock()
			killed := c.kill(nowMS)
			m.applyMu.Unlock()
			if killed {
				if m.gcra.CompareAndDelete(key, c) {
					m.liveGCRA.Add(-1)
				}
				return
			}
		}
	})
}
