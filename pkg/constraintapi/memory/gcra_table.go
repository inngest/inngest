package memory

import (
	"sync"
	"sync/atomic"
)

// gcraShards is the number of mutex-sharded maps in gcraTable.  64 shards
// give high write concurrency per shard Manager while costing only ~4 KiB
// statically per Manager (empty shard maps stay nil until first insert).
const gcraShards = 64

// gcraState is a value copy of a rate-limit or throttle state returned to
// callers for WAL logging without heap allocation.
type gcraState struct {
	tat       float64
	expiresAt int64
	version   uint64
}

// tatVersionShift leaves 20 bits below the millisecond clock, so a version
// taken from the clock is above every version written in an earlier
// millisecond.
const tatVersionShift = 20

// nextTATVersion is the version of a state stored at nowMS over oldVersion.
// It is above oldVersion and above the version of any state a dropped entry
// had, because an entry is dropped only after its state expired.
func nextTATVersion(oldVersion uint64, hasOld bool, nowMS int64) uint64 {
	v := uint64(nowMS) << tatVersionShift
	if hasOld && oldVersion >= v {
		v = oldVersion + 1
	}
	return v
}

// gcraEntry is one rate-limit or throttle TAT state stored by value inside
// gcraTable.  It contains no pointers, so Go allocates map buckets as noscan
// and the garbage collector never scans GCRA entries.
type gcraEntry struct {
	tat           float64
	expiresAt     int64
	version       uint64
	indexedBucket int64 // sec+1 in gcraExpiryIndex, or 0 when unindexed
}

type gcraShard struct {
	mu sync.Mutex
	m  map[cellKey]gcraEntry
	_  [48]byte
}

// gcraTable stores every rate-limit and throttle TAT state for one Manager in
// pointer-free sharded Go maps.  The zero value is ready to use.
//
// Lock ordering with Manager and gcraExpiryIndex is strictly:
//
//	hkMu -> applyMu -> gcraExpiryBucket.mu -> gcraShard.mu
type gcraTable struct {
	shards [gcraShards]gcraShard
	live   atomic.Int64
}

func (t *gcraTable) shard(key cellKey) *gcraShard {
	return &t.shards[key.a&(gcraShards-1)]
}

// len returns the number of stored entries in O(1).
func (t *gcraTable) len() int64 {
	return max(t.live.Load(), 0)
}

// load returns the stored TAT and whether it is present at nowMS.
func (t *gcraTable) load(key cellKey, nowMS int64) (tat float64, present bool) {
	sh := t.shard(key)
	sh.mu.Lock()
	e, ok := sh.m[key]
	sh.mu.Unlock()
	if !ok || e.expiresAt <= nowMS {
		return 0, false
	}
	return e.tat, true
}

// peek returns the stored TAT, expiry, and whether it is present at nowMS.
func (t *gcraTable) peek(key cellKey, nowMS int64) (tat float64, expiresAtMS int64, present bool) {
	sh := t.shard(key)
	sh.mu.Lock()
	e, ok := sh.m[key]
	sh.mu.Unlock()
	if !ok || e.expiresAt <= nowMS {
		return 0, 0, false
	}
	return e.tat, e.expiresAt, true
}

// update runs f on the current TAT under the shard lock and writes the new
// state when f returns store == true.  Hot updates that keep or extend
// expiresAt incur zero expiry-index work; newly created entries or entries
// whose expiry shrank earlier than their indexed bucket are scheduled after
// releasing the shard lock.
func (t *gcraTable) update(
	key cellKey,
	nowMS int64,
	expiry *gcraExpiryIndex,
	f func(tat float64, present bool) (newTAT float64, store bool, ttlSec int64),
) (stored gcraState, didStore bool) {
	sh := t.shard(key)
	sh.mu.Lock()
	e, ok := sh.m[key]
	var curTAT float64
	present := ok && e.expiresAt > nowMS
	if present {
		curTAT = e.tat
	}
	newTAT, store, ttlSec := f(curTAT, present)
	if !store {
		sh.mu.Unlock()
		return gcraState{}, false
	}

	nextExp := nowMS + ttlSec*1000
	nextVer := nextTATVersion(e.version, ok, nowMS)
	e.tat = newTAT
	e.expiresAt = nextExp
	e.version = nextVer
	if !ok {
		if sh.m == nil {
			sh.m = make(map[cellKey]gcraEntry)
		}
		t.live.Add(1)
	}
	sh.m[key] = e

	needSched := expiry != nil && (!ok || e.indexedBucket == 0 || max(nextExp/1000, 0)+1 < e.indexedBucket)
	sh.mu.Unlock()

	if needSched {
		expiry.schedule(t, key, nextExp)
	}
	return gcraState{
		tat:       newTAT,
		expiresAt: nextExp,
		version:   nextVer,
	}, true
}

// apply stores a replicated state when its version is greater than the one
// currently stored.  Replicated states land directly in their true expiry
// bucket so state transfers do not re-index on the next housekeeping tick.
func (t *gcraTable) apply(key cellKey, tat float64, expiresAt int64, version uint64, expiry *gcraExpiryIndex) {
	sh := t.shard(key)
	sh.mu.Lock()
	e, ok := sh.m[key]
	if ok && e.version >= version {
		needSched := expiry != nil && e.indexedBucket == 0
		schedExp := e.expiresAt
		sh.mu.Unlock()
		if needSched {
			expiry.schedule(t, key, schedExp)
		}
		return
	}

	e.tat = tat
	e.expiresAt = expiresAt
	e.version = version
	if !ok {
		if sh.m == nil {
			sh.m = make(map[cellKey]gcraEntry)
		}
		t.live.Add(1)
	}
	sh.m[key] = e

	needSched := expiry != nil && (!ok || e.indexedBucket == 0 || max(expiresAt/1000, 0)+1 < e.indexedBucket)
	sh.mu.Unlock()

	if needSched {
		expiry.schedule(t, key, expiresAt)
	}
}

// each visits every stored entry across all shards.  Used by Export under
// Freeze.
func (t *gcraTable) each(fn func(key cellKey, e gcraEntry)) {
	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.Lock()
		for k, e := range sh.m {
			fn(k, e)
		}
		sh.mu.Unlock()
	}
}
