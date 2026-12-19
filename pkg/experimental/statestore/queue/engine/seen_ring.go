package engine

import (
	"cmp"
	"encoding/binary"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// MaxSeenRingTTLMS is the hard upper bound (30 minutes) on post-dequeue
	// idempotency retention in seenRing so DRAM usage stays strictly bounded.
	// Callers needing longer deduplication windows must manage them externally.
	MaxSeenRingTTLMS int64 = 30 * 60 * 1000

	// MaxSeenRingEntries is the hard deterministic cap on live entries retained
	// in a shard's seenRing. When exceeded, the oldest minute bucket(s) are
	// deterministically evicted before inserting new entries.
	MaxSeenRingEntries = 1_000_000
)

// seenRingEntry is one serialized post-ack idempotency entry stored in a 0x13
// checkpoint payload.
type seenRingEntry struct {
	ItemIDHash queue.ItemKey
	ExpSec     uint32
}

// seenRing is a pointer-free (noscan) 1-minute time-bucketed post-ack
// idempotency ring. All methods are 100% clockless (taking nowSec explicitly)
// so Apply / Replay / RestoreFromCheckpoint remain strictly deterministic.
//
// seenRing.mu is a strict leaf RWMutex (never acquires any other lock).
type seenRing struct {
	mu               sync.RWMutex
	nonEmpty         atomic.Bool
	maxSeenSecAtomic atomic.Uint32 // mirrors maxSeenSec for lock-free Prune fast-path
	lastPrunedMinKey atomic.Uint32 // invariant: every bucket mk in buckets satisfies mk >= lastPrunedMinKey

	maxEntries int
	maxSeenSec uint32

	// buckets maps minuteKey (expSec / 60) -> (itemIDHash -> expSec).
	// Both inner maps and itemExp contain only scalar integers (noscan in Go GC).
	buckets map[uint32]map[queue.ItemKey]uint32
	itemExp map[queue.ItemKey]uint32
}

func newSeenRing() *seenRing {
	return &seenRing{
		maxEntries: MaxSeenRingEntries,
		buckets:    make(map[uint32]map[queue.ItemKey]uint32),
		itemExp:    make(map[queue.ItemKey]uint32),
	}
}

func msToSec(ms int64) uint32 {
	if ms <= 0 {
		return 0
	}
	return uint32(ms / 1000)
}

func seenExpirySec(nowMS, ttlMS int64) (uint32, bool) {
	if ttlMS <= 0 {
		return 0, false
	}
	if ttlMS > MaxSeenRingTTLMS {
		ttlMS = MaxSeenRingTTLMS
	}
	expMS := nowMS + ttlMS
	if expMS <= 0 {
		return 0, false
	}
	return uint32((expMS + 999) / 1000), true
}

// Add records itemIDHash as seen until expSec (unix seconds, exclusive),
// prunes expired minute buckets strictly earlier than maxSeenSec/60, and
// deterministically evicts the oldest minute bucket(s) if at maxEntries.
func (r *seenRing) Add(itemIDHash queue.ItemKey, expSec uint32, nowSec uint32) {
	r.mu.Lock()
	if nowSec > r.maxSeenSec {
		r.maxSeenSec = nowSec
		r.maxSeenSecAtomic.Store(nowSec)
	}
	r.pruneLocked(r.maxSeenSec)
	if expSec <= nowSec {
		r.mu.Unlock()
		return
	}
	if oldExp, exists := r.itemExp[itemIDHash]; exists {
		if oldExp >= expSec {
			r.mu.Unlock()
			return
		}
		oldMK := oldExp / 60
		newMK := expSec / 60
		if oldMK != newMK {
			if b := r.buckets[oldMK]; b != nil {
				delete(b, itemIDHash)
				if len(b) == 0 {
					delete(r.buckets, oldMK)
				}
			}
		}
	} else {
		r.evictOldestIfFullLocked()
	}
	mk := expSec / 60
	b := r.buckets[mk]
	if b == nil {
		b = make(map[queue.ItemKey]uint32)
		r.buckets[mk] = b
		if len(r.buckets) == 1 {
			curMK := r.maxSeenSec / 60
			if mk >= curMK {
				r.lastPrunedMinKey.Store(curMK)
			} else {
				r.lastPrunedMinKey.Store(mk)
			}
		} else if mk < r.lastPrunedMinKey.Load() {
			r.lastPrunedMinKey.Store(mk)
		}
	}
	b[itemIDHash] = expSec
	r.itemExp[itemIDHash] = expSec
	r.nonEmpty.Store(true)
	r.mu.Unlock()
}

func (r *seenRing) evictOldestIfFullLocked() {
	if r.maxEntries <= 0 || len(r.itemExp) < r.maxEntries {
		return
	}
	for len(r.itemExp) >= r.maxEntries && len(r.buckets) > 0 {
		var oldestMK uint32
		first := true
		for mk := range r.buckets {
			if first || mk < oldestMK {
				oldestMK = mk
				first = false
			}
		}
		b := r.buckets[oldestMK]
		for id, exp := range b {
			if cur, ok := r.itemExp[id]; ok && cur == exp {
				delete(r.itemExp, id)
			}
		}
		delete(r.buckets, oldestMK)
	}
	if len(r.itemExp) == 0 {
		r.itemExp = make(map[queue.ItemKey]uint32)
		r.buckets = make(map[uint32]map[queue.ItemKey]uint32)
	}
}

// Contains reports whether itemIDHash is currently retained in the ring at nowSec.
func (r *seenRing) Contains(itemIDHash queue.ItemKey, nowSec uint32) bool {
	if !r.nonEmpty.Load() {
		return false
	}
	r.mu.RLock()
	exp, ok := r.itemExp[itemIDHash]
	r.mu.RUnlock()
	return ok && exp > nowSec
}

// Prune drops all minute buckets strictly earlier than nowSec/60 in O(1)
// bucket iterations (at most ~31 buckets for MaxSeenRingTTLMS). Fast-paths
// without locking when empty or when nowSec <= maxSeenSec and curMK was already pruned.
func (r *seenRing) Prune(nowSec uint32) {
	if !r.nonEmpty.Load() {
		return
	}
	maxSec := r.maxSeenSecAtomic.Load()
	if nowSec <= maxSec && maxSec/60 <= r.lastPrunedMinKey.Load() {
		return
	}
	r.mu.Lock()
	if nowSec > r.maxSeenSec {
		r.maxSeenSec = nowSec
		r.maxSeenSecAtomic.Store(nowSec)
	}
	r.pruneLocked(r.maxSeenSec)
	r.mu.Unlock()
}

func (r *seenRing) pruneLocked(nowSec uint32) {
	if len(r.buckets) == 0 {
		if len(r.itemExp) > 0 {
			r.itemExp = make(map[queue.ItemKey]uint32)
		}
		r.lastPrunedMinKey.Store(0)
		r.nonEmpty.Store(false)
		return
	}
	curMK := nowSec / 60
	if curMK <= r.lastPrunedMinKey.Load() {
		return
	}
	prunedAny := false
	for mk, b := range r.buckets {
		if mk < curMK {
			for id, exp := range b {
				if cur, ok := r.itemExp[id]; ok && cur == exp {
					delete(r.itemExp, id)
				}
			}
			delete(r.buckets, mk)
			prunedAny = true
		}
	}
	if len(r.itemExp) == 0 {
		if prunedAny {
			r.itemExp = make(map[queue.ItemKey]uint32)
			r.buckets = make(map[uint32]map[queue.ItemKey]uint32)
		}
		r.lastPrunedMinKey.Store(0)
		r.nonEmpty.Store(false)
		return
	}
	r.lastPrunedMinKey.Store(curMK)
	r.nonEmpty.Store(true)
}

// SnapshotUnsorted returns a lossless copy of all entries currently in the ring
// plus maxSeenSec in map order.  restore does not depend on the order, and
// sorting a large ring delays claims that wait for coldGateMu.
func (r *seenRing) SnapshotUnsorted() ([]seenRingEntry, uint32) {
	r.mu.RLock()
	cutoff := r.maxSeenSec
	if len(r.itemExp) == 0 {
		r.mu.RUnlock()
		return nil, cutoff
	}
	out := make([]seenRingEntry, 0, len(r.itemExp))
	for id, exp := range r.itemExp {
		out = append(out, seenRingEntry{ItemIDHash: id, ExpSec: exp})
	}
	r.mu.RUnlock()
	return out, cutoff
}

func sortSeenRingEntries(entries []seenRingEntry) {
	if len(entries) <= 1 {
		return
	}
	// big endian keeps the checkpoint keys in the byte order used by ItemKey.Less.
	slices.SortFunc(entries, func(a, b seenRingEntry) int {
		if c := cmp.Compare(binary.BigEndian.Uint64(a.ItemIDHash[:8]), binary.BigEndian.Uint64(b.ItemIDHash[:8])); c != 0 {
			return c
		}
		return cmp.Compare(binary.BigEndian.Uint64(a.ItemIDHash[8:]), binary.BigEndian.Uint64(b.ItemIDHash[8:]))
	})
}

// Snapshot returns a deterministic, lossless copy of all entries currently in
// the ring plus maxSeenSec for 0x13 checkpointing. Never reads a wall clock
// and never mutates the ring so restored replicas preserve exact capacity and
// bucket eviction behavior.
func (r *seenRing) Snapshot() ([]seenRingEntry, uint32) {
	out, cutoff := r.SnapshotUnsorted()
	sortSeenRingEntries(out)
	return out, cutoff
}

// Restore loads entries and maxSeenSec from a 0x13 checkpoint deterministically (clockless).
func (r *seenRing) Restore(entries []seenRingEntry, maxSeenSec uint32) {
	r.mu.Lock()
	r.buckets = make(map[uint32]map[queue.ItemKey]uint32)
	r.itemExp = make(map[queue.ItemKey]uint32)
	r.maxSeenSec = maxSeenSec
	r.lastPrunedMinKey.Store(0)
	r.maxSeenSecAtomic.Store(maxSeenSec)
	for _, ent := range entries {
		if ent.ExpSec == 0 {
			continue
		}
		if cur, ok := r.itemExp[ent.ItemIDHash]; ok && cur >= ent.ExpSec {
			continue
		}
		if _, exists := r.itemExp[ent.ItemIDHash]; !exists {
			r.evictOldestIfFullLocked()
		}
		mk := ent.ExpSec / 60
		b := r.buckets[mk]
		if b == nil {
			b = make(map[queue.ItemKey]uint32)
			r.buckets[mk] = b
		}
		b[ent.ItemIDHash] = ent.ExpSec
		r.itemExp[ent.ItemIDHash] = ent.ExpSec
	}
	r.nonEmpty.Store(len(r.itemExp) > 0)
	r.mu.Unlock()
}

// Clear empties the ring and returns freed map buckets to GC.
func (r *seenRing) Clear() {
	r.mu.Lock()
	r.buckets = make(map[uint32]map[queue.ItemKey]uint32)
	r.itemExp = make(map[queue.ItemKey]uint32)
	r.maxSeenSec = 0
	r.maxSeenSecAtomic.Store(0)
	r.lastPrunedMinKey.Store(0)
	r.nonEmpty.Store(false)
	r.mu.Unlock()
}

// Len returns the number of entries currently in the ring.
func (r *seenRing) Len() int {
	if !r.nonEmpty.Load() {
		return 0
	}
	r.mu.RLock()
	n := len(r.itemExp)
	r.mu.RUnlock()
	return n
}
