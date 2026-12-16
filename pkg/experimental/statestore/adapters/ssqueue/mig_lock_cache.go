package ssqueue

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

const defaultMigrationLockCacheMaxEntries = 4096

type migLockCacheEntry struct {
	lockUntil *time.Time // nil means unlocked
	fetchedAt time.Time
	expiresAt time.Time
}

// migrationLockCache is a bounded, thread-safe short-TTL cache for
// IsMigrationLocked KV lookups shared across scanner loops within a Shard.Run.
//
// Time is supplied explicitly by the caller (via s.clock.Now()) so SimClock
// tests are deterministic. Lookup errors are never stored (fail-closed), and
// any cached lockUntil that has already expired (!lockUntil.After(now)) is
// treated as a cache miss.
type migrationLockCache struct {
	mu         sync.RWMutex
	ttl        time.Duration
	maxEntries int
	entries    map[uuid.UUID]migLockCacheEntry
}

func newMigrationLockCache(ttl time.Duration, maxEntries int) *migrationLockCache {
	if ttl <= 0 {
		return nil
	}
	if maxEntries <= 0 {
		maxEntries = defaultMigrationLockCacheMaxEntries
	}
	return &migrationLockCache{
		ttl:        ttl,
		maxEntries: maxEntries,
		entries:    make(map[uuid.UUID]migLockCacheEntry),
	}
}

func (c *migrationLockCache) get(fnID uuid.UUID, now time.Time) (*time.Time, bool) {
	if c == nil || c.ttl <= 0 {
		return nil, false
	}
	c.mu.RLock()
	e, ok := c.entries[fnID]
	c.mu.RUnlock()
	if !ok || !now.Before(e.expiresAt) {
		return nil, false
	}
	if e.lockUntil != nil && !e.lockUntil.After(now) {
		return nil, false
	}
	if e.lockUntil != nil {
		cp := *e.lockUntil
		return &cp, true
	}
	return nil, true
}

func (c *migrationLockCache) set(fnID uuid.UUID, lockUntil *time.Time, fetchedAt time.Time) {
	if c == nil || c.ttl <= 0 {
		return
	}
	// Never cache an already-expired lockUntil; let the next check re-query KV.
	if lockUntil != nil && !lockUntil.After(fetchedAt) {
		return
	}

	expiresAt := fetchedAt.Add(c.ttl)
	var storedUntil *time.Time
	if lockUntil != nil {
		cp := *lockUntil
		storedUntil = &cp
		if cp.Before(expiresAt) {
			expiresAt = cp
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, exists := c.entries[fnID]; exists {
		// Guard against stale overwrites: a slower earlier RPC must never
		// overwrite a fresher observation.
		if fetchedAt.Before(existing.fetchedAt) {
			return
		}
	} else if len(c.entries) >= c.maxEntries {
		for k, v := range c.entries {
			if !fetchedAt.Before(v.expiresAt) || (v.lockUntil != nil && !v.lockUntil.After(fetchedAt)) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.maxEntries {
			clear(c.entries)
		}
	}
	c.entries[fnID] = migLockCacheEntry{
		lockUntil: storedUntil,
		fetchedAt: fetchedAt,
		expiresAt: expiresAt,
	}
}
