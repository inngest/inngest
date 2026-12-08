package ssqueue

import (
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/inngest/inngest/pkg/execution/queue"
	kvclient "github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue/kv"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/oklog/ulid/v2"
)

// ErrKVConflict reports a failed expected-version check.
var ErrKVConflict = kvclient.ErrKVConflict

// KVEntry is one live value retrieved from KVBackend.
type KVEntry = kvclient.KVEntry

// KVBackend stores debounce data, leases, and migration locks for the queue.
// expiration frees a key for reuse.  version checks let a worker update a
// key only if it still has the value the worker read.
type KVBackend interface {
	Get(ctx context.Context, key string) (KVEntry, bool, error)
	// Put writes value at key.
	//   expectedVersion < 0: unconditional upsert
	//   expectedVersion == 0: create-if-absent (NX), fails with ErrKVConflict if live
	//   expectedVersion > 0: compare-and-swap against exact version
	// ttl <= 0 clears any expiration.
	Put(ctx context.Context, key string, value []byte, ttl time.Duration, expectedVersion int64) (uint64, error)
	// Delete removes key.
	//   expectedVersion < 0: unconditional delete
	//   expectedVersion == 0: fails with ErrKVConflict if live (no-op if absent)
	//   expectedVersion > 0: compare-and-swap against exact version
	Delete(ctx context.Context, key string, expectedVersion int64) error
	Close() error
}

// KVClient is an alias for KVBackend for parity with NewCluster(qClient, kvClient).
type KVClient = KVBackend

// -----------------------------------------------------------------------------
// Key helpers
// -----------------------------------------------------------------------------

func kvKeyDebouncePointer(scope queue.Scope, key string) string {
	return fmt.Sprintf("dbc:ptr:%s:%s", scope.FunctionID.String(), key)
}

func kvKeyDebounceItem(scope queue.Scope, id ulid.ULID) string {
	return fmt.Sprintf("dbc:item:%s:%s", scope.FunctionID.String(), id.String())
}

func kvKeyDebounceMigrating(scope queue.Scope, id ulid.ULID) string {
	return fmt.Sprintf("dbc:mig:%s:%s", scope.FunctionID.String(), id.String())
}

func kvKeyRoleLease(key string) string {
	return "lease:role:" + key
}

func kvKeyShardLease(key string) string {
	return "lease:shard:" + key
}

func kvKeyMigrationLock(scope queue.Scope) string {
	return "mig:lock:" + scope.FunctionID.String()
}

// -----------------------------------------------------------------------------
// Post-dequeue idempotency helpers (atomic seenRing capped at 30m)
// -----------------------------------------------------------------------------

func (s *Shard) idempotencyTTLMSForItem(ctx context.Context, item queue.QueueItem) int64 {
	ttl := s.opts.idempotencyTTL
	if item.IdempotencyPeriod != nil {
		ttl = *item.IdempotencyPeriod
	} else if s.qopts != nil && s.qopts.IdempotencyTTLFunc != nil {
		ttl = s.qopts.IdempotencyTTLFunc(ctx, item)
	}
	if ttl <= 0 {
		return 0
	}
	return min(ttl.Milliseconds(), queueengine.MaxSeenRingTTLMS)
}

// -----------------------------------------------------------------------------
// DebounceOperations (all 10 methods)
// -----------------------------------------------------------------------------

const maxKVRetries = 16

func (s *Shard) DebounceCreate(ctx context.Context, scope queue.Scope, key string, debounceID ulid.ULID, item []byte, ttl time.Duration) (*ulid.ULID, error) {
	ptrKey := kvKeyDebouncePointer(scope, key)
	itemKey := kvKeyDebounceItem(scope, debounceID)

	// Fast check if pointer already exists to avoid writing an unused item.
	if existing, ok, err := s.kv.Get(ctx, ptrKey); err != nil {
		return nil, fmt.Errorf("error checking debounce pointer: %w", err)
	} else if ok {
		parsed, err := ulid.Parse(string(existing.Value))
		if err != nil {
			return nil, fmt.Errorf("invalid existing debounce ID %q: %w", string(existing.Value), err)
		}
		return &parsed, nil
	}

	if _, err := s.kv.Put(ctx, itemKey, item, 0, -1); err != nil {
		return nil, fmt.Errorf("error writing debounce item: %w", err)
	}

	_, err := s.kv.Put(ctx, ptrKey, []byte(debounceID.String()), ttl, 0)
	if err == nil {
		return nil, nil
	}
	if !errors.Is(err, ErrKVConflict) {
		return nil, fmt.Errorf("error creating debounce pointer: %w", err)
	}

	// Lost race: remove our unused item and return the winner's debounce ID.
	_ = s.kv.Delete(ctx, itemKey, -1)
	existing, ok, err := s.kv.Get(ctx, ptrKey)
	if err != nil {
		return nil, fmt.Errorf("error reading conflicting debounce pointer: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("debounce pointer disappeared during create race")
	}
	parsed, err := ulid.Parse(string(existing.Value))
	if err != nil {
		return nil, fmt.Errorf("invalid existing debounce ID %q: %w", string(existing.Value), err)
	}
	return &parsed, nil
}

type debounceMetaJSON struct {
	Event struct {
		Timestamp int64 `json:"ts"`
	} `json:"e"`
	Timeout int64 `json:"t"`
}

func (s *Shard) DebounceUpdate(
	ctx context.Context,
	scope queue.Scope,
	key string,
	debounceID ulid.ULID,
	item []byte,
	ttl time.Duration,
	jobID string,
	now time.Time,
	eventTimestamp int64,
) (int64, queue.DebounceUpdateStatus, error) {
	ptrKey := kvKeyDebouncePointer(scope, key)
	itemKey := kvKeyDebounceItem(scope, debounceID)

	var existingMeta debounceMetaJSON
	var hasExisting bool
	var eventIsOutOfOrder bool
	if ent, ok, err := s.kv.Get(ctx, itemKey); err != nil {
		return 0, 0, fmt.Errorf("error loading existing debounce item: %w", err)
	} else if ok {
		hasExisting = true
		if err := json.Unmarshal(ent.Value, &existingMeta); err == nil {
			if existingMeta.Event.Timestamp > eventTimestamp {
				eventIsOutOfOrder = true
			}
		}
	}

	ttlSec := int64(ttl.Seconds())
	if ttlSec <= 0 && ttl > 0 {
		ttlSec = 1
	}

	// Preserve max timeout cap when existing item has a timeout set.
	applyTimeoutCap := func(raw []byte) (int64, []byte) {
		cappedSec := ttlSec
		out := raw
		if hasExisting && existingMeta.Timeout > 0 {
			nextTTLMS := now.UnixMilli() + cappedSec*1000
			if nextTTLMS > existingMeta.Timeout {
				cappedSec = (existingMeta.Timeout - now.UnixMilli()) / 1000
				if cappedSec <= 0 {
					cappedSec = 1
				}
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err == nil && m != nil {
				m["t"] = existingMeta.Timeout
				if enc, err := json.Marshal(m); err == nil {
					out = enc
				}
			}
		}
		return cappedSec, out
	}

	// Inspect the debounce timeout queue item (if present and whether leased)
	// using server-authoritative InProgress rather than comparing the executor's
	// local clock against a server-stamped lease expiry.
	stored, loadErr := s.client.GetItem(ctx, stqueue.GetItemReq{
		ItemIDHash: ItemIDHash(jobID),
		GroupScope: s.groupScopeForScope(scope, ""),
	})
	exists := loadErr == nil
	if loadErr != nil && !errors.Is(loadErr, stqueue.ErrNotFound) {
		return 0, 0, fmt.Errorf("error loading debounce timeout job: %w", loadErr)
	}
	if !exists {
		cappedSec, updatedItem := applyTimeoutCap(item)
		ptrTTL := time.Duration(cappedSec) * time.Second
		if ptrTTL <= 0 {
			ptrTTL = ttl
		}
		if _, err := s.kv.Put(ctx, ptrKey, []byte(debounceID.String()), ptrTTL, -1); err != nil {
			return 0, 0, fmt.Errorf("error updating debounce pointer: %w", err)
		}
		if !eventIsOutOfOrder {
			if _, err := s.kv.Put(ctx, itemKey, updatedItem, 0, -1); err != nil {
				return 0, 0, fmt.Errorf("error updating debounce item: %w", err)
			}
		}
		return cappedSec, queue.DebounceUpdateNotFound, nil
	}

	if eventIsOutOfOrder {
		return 0, queue.DebounceUpdateOutOfOrder, nil
	}

	if stored.InProgress || stored.Location == stqueue.ItemLocInProg {
		return 0, queue.DebounceUpdateInProgress, nil
	}

	cappedSec, updatedItem := applyTimeoutCap(item)
	ptrTTL := time.Duration(cappedSec) * time.Second
	if ptrTTL <= 0 {
		ptrTTL = ttl
	}
	if _, err := s.kv.Put(ctx, ptrKey, []byte(debounceID.String()), ptrTTL, -1); err != nil {
		return 0, 0, fmt.Errorf("error updating debounce pointer: %w", err)
	}
	if _, err := s.kv.Put(ctx, itemKey, updatedItem, 0, -1); err != nil {
		return 0, 0, fmt.Errorf("error updating debounce item: %w", err)
	}
	return cappedSec, queue.DebounceUpdateOK, nil
}

func (s *Shard) DebounceStartExecution(ctx context.Context, scope queue.Scope, key string, newDebounceID, debounceID ulid.ULID) (queue.DebounceStartStatus, error) {
	if _, migrating, err := s.kv.Get(ctx, kvKeyDebounceMigrating(scope, debounceID)); err != nil {
		return 0, err
	} else if migrating {
		return queue.DebounceStartMigrating, nil
	}

	ptrKey := kvKeyDebouncePointer(scope, key)
	for range maxKVRetries {
		ent, ok, err := s.kv.Get(ctx, ptrKey)
		if err != nil {
			return 0, err
		}
		if !ok || string(ent.Value) != debounceID.String() {
			return queue.DebounceStartStarted, nil
		}
		_, err = s.kv.Put(ctx, ptrKey, []byte(newDebounceID.String()), 0, int64(ent.Version))
		if err == nil {
			return queue.DebounceStartStarted, nil
		}
		if !errors.Is(err, ErrKVConflict) {
			return 0, err
		}
	}
	return queue.DebounceStartStarted, nil
}

func (s *Shard) DebouncePrepareMigration(ctx context.Context, scope queue.Scope, key string, fakeDebounceID ulid.ULID) (*ulid.ULID, int64, time.Duration, error) {
	ptrKey := kvKeyDebouncePointer(scope, key)

	for range maxKVRetries {
		ptrEnt, ok, err := s.kv.Get(ctx, ptrKey)
		if err != nil {
			return nil, 0, 0, err
		}
		if !ok {
			return nil, 0, 0, nil
		}
		existingID, err := ulid.Parse(string(ptrEnt.Value))
		if err != nil {
			return nil, 0, 0, fmt.Errorf("invalid debounce pointer %q: %w", string(ptrEnt.Value), err)
		}
		itemEnt, ok, err := s.kv.Get(ctx, kvKeyDebounceItem(scope, existingID))
		if err != nil {
			return nil, 0, 0, err
		}
		if !ok {
			return nil, 0, 0, nil
		}

		var meta debounceMetaJSON
		_ = json.Unmarshal(itemEnt.Value, &meta)

		var remTTL time.Duration
		if ptrEnt.ExpiresAtMS > 0 {
			if remMS := ptrEnt.ExpiresAtMS - s.clock.NowMS(); remMS > 0 {
				remTTL = time.Duration(remMS) * time.Millisecond
			}
		}

		if _, err := s.kv.Put(ctx, ptrKey, []byte(fakeDebounceID.String()), remTTL, int64(ptrEnt.Version)); err != nil {
			if errors.Is(err, ErrKVConflict) {
				continue
			}
			return nil, 0, 0, err
		}

		if _, err := s.kv.Put(ctx, kvKeyDebounceMigrating(scope, existingID), []byte("1"), 0, -1); err != nil {
			return nil, 0, 0, err
		}

		var timeoutMS int64
		if meta.Timeout > 0 {
			timeoutMS = meta.Timeout
		}
		return &existingID, timeoutMS, remTTL, nil
	}
	return nil, 0, 0, ErrKVConflict
}

func (s *Shard) DebounceGetItem(ctx context.Context, scope queue.Scope, debounceID ulid.ULID) ([]byte, error) {
	ent, ok, err := s.kv.Get(ctx, kvKeyDebounceItem(scope, debounceID))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, queue.ErrDebounceNotFound
	}
	return ent.Value, nil
}

func (s *Shard) DebounceDeleteItems(ctx context.Context, scope queue.Scope, debounceIDs ...ulid.ULID) error {
	for _, id := range debounceIDs {
		if err := s.kv.Delete(ctx, kvKeyDebounceItem(scope, id), -1); err != nil {
			return fmt.Errorf("error deleting debounce item %s: %w", id, err)
		}
	}
	return nil
}

func (s *Shard) DebounceDeleteMigratingFlag(ctx context.Context, scope queue.Scope, debounceID ulid.ULID) error {
	if err := s.kv.Delete(ctx, kvKeyDebounceMigrating(scope, debounceID), -1); err != nil {
		return fmt.Errorf("error deleting debounce migrating flag %s: %w", debounceID, err)
	}
	return nil
}

func (s *Shard) DebounceGetPointer(ctx context.Context, scope queue.Scope, key string) (string, error) {
	ent, ok, err := s.kv.Get(ctx, kvKeyDebouncePointer(scope, key))
	if err != nil {
		return "", err
	}
	if !ok {
		return "", queue.ErrDebounceNotFound
	}
	return string(ent.Value), nil
}

func (s *Shard) DebounceSetPointer(ctx context.Context, scope queue.Scope, key string, debounceID ulid.ULID, ttl time.Duration) error {
	if _, err := s.kv.Put(ctx, kvKeyDebouncePointer(scope, key), []byte(debounceID.String()), ttl, -1); err != nil {
		return fmt.Errorf("error setting debounce pointer: %w", err)
	}
	return nil
}

func (s *Shard) DebounceDeletePointer(ctx context.Context, scope queue.Scope, key string) error {
	if err := s.kv.Delete(ctx, kvKeyDebouncePointer(scope, key), -1); err != nil {
		return fmt.Errorf("error deleting debounce pointer: %w", err)
	}
	return nil
}

// -----------------------------------------------------------------------------
// SingletonOperations (atomic WAL-replicated on the queue shard)
// -----------------------------------------------------------------------------

func (s *Shard) singletonScopeL4(ctx context.Context, scope queue.Scope) [16]byte {
	if s.opts.bucketFn != nil {
		ptr, _ := s.pointerKeyForItem(ctx, syntheticItemForScope(scope, ""))
		return ptr.Scope.L4
	}
	return [16]byte(scope.FunctionID)
}

func (s *Shard) SingletonGetRunID(ctx context.Context, scope queue.Scope, key string) (*ulid.ULID, error) {
	gid, found, err := s.client.GetSingleton(ctx, s.singletonScopeL4(ctx, scope), stqueue.HashSingletonKey(key))
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	id := ulid.ULID(gid)
	return &id, nil
}

func (s *Shard) SingletonReleaseRunID(ctx context.Context, scope queue.Scope, key string) (*ulid.ULID, error) {
	prevGID, released, err := s.client.ReleaseSingleton(ctx, stqueue.ReleaseSingletonReq{
		ScopeL4: s.singletonScopeL4(ctx, scope),
		KeyHash: stqueue.HashSingletonKey(key),
	})
	if err != nil {
		return nil, err
	}
	if !released {
		return nil, nil
	}
	id := ulid.ULID(prevGID)
	return &id, nil
}

func freshCheckCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	base := ctx
	if base == nil {
		base = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(base), 5*time.Second)
}

// -----------------------------------------------------------------------------
// RoleLease, ShardLease, ReleaseShardLease
// -----------------------------------------------------------------------------

func (s *Shard) RoleLease(ctx context.Context, key string, duration time.Duration, existingLeaseID ...*ulid.ULID) (*ulid.ULID, error) {
	if duration > queue.RoleLeaseMax {
		return nil, queue.ErrRoleLeaseExceedsLimits
	}

	now := s.clock.Now()
	nowMS := now.UnixMilli()
	newLeaseID, err := ulid.New(ulid.Timestamp(now.Add(duration)), crand.Reader)
	if err != nil {
		return nil, err
	}

	var existingStr string
	if len(existingLeaseID) > 0 && existingLeaseID[0] != nil {
		existingStr = existingLeaseID[0].String()
	}

	kvKey := kvKeyRoleLease(key)
	for range maxKVRetries {
		ent, ok, err := s.kv.Get(ctx, kvKey)
		if err != nil {
			return nil, fmt.Errorf("error reading role lease: %w", err)
		}
		if !ok {
			_, err := s.kv.Put(ctx, kvKey, []byte(newLeaseID.String()), 0, 0)
			if err == nil {
				return &newLeaseID, nil
			}
			if errors.Is(err, ErrKVConflict) {
				continue
			}
			return nil, err
		}

		curStr := string(ent.Value)
		curParsed, parseErr := ulid.Parse(curStr)
		expired := parseErr == nil && int64(curParsed.Time()) < nowMS
		if expired || (existingStr != "" && curStr == existingStr) {
			_, err := s.kv.Put(ctx, kvKey, []byte(newLeaseID.String()), 0, int64(ent.Version))
			if err == nil {
				return &newLeaseID, nil
			}
			if errors.Is(err, ErrKVConflict) {
				continue
			}
			return nil, err
		}
		return nil, queue.ErrRoleAlreadyLeased
	}
	return nil, queue.ErrRoleAlreadyLeased
}

func (s *Shard) ShardLease(ctx context.Context, key string, duration time.Duration, maxLeases int, existingLeaseID ...*ulid.ULID) (*ulid.ULID, error) {
	if duration > queue.ShardLeaseMax {
		return nil, queue.ErrShardLeaseExceedsLimits
	}

	now := s.clock.Now()
	nowMS := now.UnixMilli()
	newLeaseID, err := ulid.New(ulid.Timestamp(now.Add(duration)), crand.Reader)
	if err != nil {
		return nil, err
	}

	var existingStr string
	if len(existingLeaseID) > 0 && existingLeaseID[0] != nil {
		existingStr = existingLeaseID[0].String()
	}

	kvKey := kvKeyShardLease(key)
	for range maxKVRetries {
		ent, ok, err := s.kv.Get(ctx, kvKey)
		if err != nil {
			return nil, fmt.Errorf("error reading shard leases: %w", err)
		}

		var members []string
		expectedVer := int64(0)
		if ok {
			expectedVer = int64(ent.Version)
			_ = json.Unmarshal(ent.Value, &members)
		}

		if existingStr != "" {
			foundIdx := -1
			for i, m := range members {
				if m == existingStr {
					foundIdx = i
					break
				}
			}
			if foundIdx < 0 {
				return nil, queue.ErrShardLeaseNotFound
			}
			members[foundIdx] = newLeaseID.String()
			raw, _ := json.Marshal(members)
			if _, err := s.kv.Put(ctx, kvKey, raw, 0, expectedVer); err != nil {
				if errors.Is(err, ErrKVConflict) {
					continue
				}
				return nil, err
			}
			return &newLeaseID, nil
		}

		// Clean expired leases before checking maxLeases.
		valid := make([]string, 0, len(members)+1)
		for _, m := range members {
			parsed, err := ulid.Parse(m)
			if err == nil && int64(parsed.Time()) >= nowMS {
				valid = append(valid, m)
			}
		}
		if len(valid) >= maxLeases {
			return nil, queue.ErrAllShardsAlreadyLeased
		}
		valid = append(valid, newLeaseID.String())
		raw, _ := json.Marshal(valid)
		if _, err := s.kv.Put(ctx, kvKey, raw, 0, expectedVer); err != nil {
			if errors.Is(err, ErrKVConflict) {
				continue
			}
			return nil, err
		}
		return &newLeaseID, nil
	}
	return nil, queue.ErrAllShardsAlreadyLeased
}

func (s *Shard) ReleaseShardLease(ctx context.Context, key string, existingLeaseID ulid.ULID) error {
	kvKey := kvKeyShardLease(key)
	target := existingLeaseID.String()

	for range maxKVRetries {
		ent, ok, err := s.kv.Get(ctx, kvKey)
		if err != nil {
			return fmt.Errorf("error reading shard leases for release: %w", err)
		}
		if !ok {
			return nil
		}
		var members []string
		_ = json.Unmarshal(ent.Value, &members)
		next := make([]string, 0, len(members))
		found := false
		for _, m := range members {
			if m == target {
				found = true
				continue
			}
			next = append(next, m)
		}
		if !found {
			return nil
		}
		raw, _ := json.Marshal(next)
		if _, err := s.kv.Put(ctx, kvKey, raw, 0, int64(ent.Version)); err != nil {
			if errors.Is(err, ErrKVConflict) {
				continue
			}
			return err
		}
		return nil
	}
	return nil
}

// -----------------------------------------------------------------------------
// MigrationLocker (SetFunctionMigrate, IsMigrationLocked)
// -----------------------------------------------------------------------------

func (s *Shard) SetFunctionMigrate(ctx context.Context, scope queue.Scope, migrateLockUntil *time.Time) error {
	key := kvKeyMigrationLock(scope)
	if migrateLockUntil == nil {
		return s.kv.Delete(ctx, key, -1)
	}
	ttl := migrateLockUntil.Sub(s.clock.Now())
	if ttl <= 0 {
		return s.kv.Delete(ctx, key, -1)
	}
	lockID, err := ulid.New(ulid.Timestamp(*migrateLockUntil), crand.Reader)
	if err != nil {
		return fmt.Errorf("could not generate migration lock ID: %w", err)
	}
	_, err = s.kv.Put(ctx, key, []byte(lockID.String()), ttl, -1)
	return err
}

func (s *Shard) IsMigrationLocked(ctx context.Context, scope queue.Scope) (*time.Time, error) {
	if s.kv == nil {
		return nil, nil
	}
	ent, ok, err := s.kv.Get(ctx, kvKeyMigrationLock(scope))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	parsed, err := ulid.Parse(string(ent.Value))
	if err != nil {
		return nil, fmt.Errorf("invalid migration lock format: %w", err)
	}
	t := parsed.Timestamp()
	if !t.After(s.clock.Now()) {
		return nil, nil
	}
	return &t, nil
}
