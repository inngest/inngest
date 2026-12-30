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
// O(expired) rather than scanning every live entry in Manager.gcra.
//
// Each gcraEntry stores its active bucket tag (sec + 1, or 0 when unindexed)
// in gcraEntry.indexedBucket.  Hot keys updated repeatedly while still live
// incur zero expiry-index writes; when their scheduled bucket eventually
// drains, reapGCRA re-schedules live entries once at their current expiresAt.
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

// schedule ensures key has a queued check at or before bucket(expiresAtMS).
// Lock order: gcraExpiryBucket.mu -> gcraShard.mu.
func (e *gcraExpiryIndex) schedule(t *gcraTable, key cellKey, expiresAtMS int64) {
	sec := max(expiresAtMS/1000, 0)
	sh := t.shard(key)
	for {
		if first := e.swept.Load() + 1; sec < first {
			sec = first
		}
		tag := sec + 1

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

		sh.mu.Lock()
		entry, ok := sh.m[key]
		if !ok || (entry.indexedBucket != 0 && entry.indexedBucket <= tag) {
			sh.mu.Unlock()
			b.mu.Unlock()
			return
		}
		entry.indexedBucket = tag
		sh.m[key] = entry
		sh.mu.Unlock()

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

// reapGCRA drops expired GCRA entries whose scheduled expiry bucket has
// passed, and re-schedules entries whose TAT was extended past nowMS.
// Caller holds m.hkMu.
func (m *Manager) reapGCRA(nowMS int64) {
	m.gcraExpiry.drain(nowMS, func(sec int64, key cellKey) {
		tag := sec + 1
		sh := m.gcra.shard(key)

		// Fast path without applyMu: ignore stale tags and re-index still-live
		// entries (re-indexing does not retire an entry's version).
		sh.mu.Lock()
		entry, ok := sh.m[key]
		if !ok || entry.indexedBucket != tag {
			sh.mu.Unlock()
			return
		}
		if entry.expiresAt > nowMS {
			entry.indexedBucket = 0
			sh.m[key] = entry
			exp := entry.expiresAt
			sh.mu.Unlock()
			m.gcraExpiry.schedule(&m.gcra, key, exp)
			return
		}
		sh.mu.Unlock()

		// Retire expired entries only between Apply batches so an older RecTAT
		// in the same batch cannot revive an expired cell's key.
		m.applyMu.Lock()
		sh.mu.Lock()
		entry, ok = sh.m[key]
		var reSched int64
		if ok && entry.indexedBucket == tag {
			if entry.expiresAt <= nowMS {
				delete(sh.m, key)
				if len(sh.m) == 0 {
					sh.m = nil
				}
				m.gcra.live.Add(-1)
			} else {
				entry.indexedBucket = 0
				sh.m[key] = entry
				reSched = entry.expiresAt
			}
		}
		sh.mu.Unlock()
		m.applyMu.Unlock()

		if reSched > 0 {
			m.gcraExpiry.schedule(&m.gcra, key, reSched)
		}
	})
}
