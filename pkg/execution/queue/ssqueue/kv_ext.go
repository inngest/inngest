package ssqueue

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/oklog/ulid/v2"
)

// ErrKVConflict is returned by KVBackend.Put / KVBackend.Delete when an
// expected-version precondition fails.
var ErrKVConflict = errors.New("ssqueue: kv version conflict")

// KVEntry is one live value retrieved from KVBackend.
type KVEntry struct {
	Value       []byte
	Version     uint64
	ExpiresAtMS int64 // 0 means no expiry
}

// KVBackend is the minimal CAS + millisecond-TTL key-value surface used by
// ssqueue for DebounceOperations, SingletonOperations, RoleLease, ShardLease,
// and MigrationLocker.
//
// It is satisfied in-process by MemKV (with optional file persistence for
// NewEmbedded(dir)) and by KVStoreBackend wrapping pkg/statestore/kvstore.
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

// KVListBackend is an optional extension of KVBackend providing durable list
// operations used by level-triggered reconcilers (e.g. singleton lock tracking
// on "sgl:active"). Implemented by MemKV, kvStoreBackend, and clusterKVBackend.
type KVListBackend interface {
	ListPush(ctx context.Context, listKey string, entry []byte) error
	ListPeek(ctx context.Context, listKey string, limit int) ([][]byte, error)
	ListRemove(ctx context.Context, listKey string, entry []byte) error
}

// -----------------------------------------------------------------------------
// MemKV: zero-dependency clock-aware KVBackend with optional JSON persistence.
// -----------------------------------------------------------------------------

type memKVRecord struct {
	Value       []byte `json:"v"`
	Version     uint64 `json:"ver"`
	ExpiresAtMS int64  `json:"exp,omitempty"`
}

// MemKV is an in-memory, thread-safe KVBackend backed by sys.Clock. When
// opened with a non-empty filePath, mutations persist atomically on Close.
type MemKV struct {
	mu       sync.Mutex
	clk      sys.Clock
	filePath string
	nextVer  uint64
	entries  map[string]memKVRecord
	lists    map[string][][]byte
}

var (
	_ KVBackend     = (*MemKV)(nil)
	_ KVListBackend = (*MemKV)(nil)
)

// NewMemKV creates an in-memory KVBackend.
func NewMemKV(clk sys.Clock) *MemKV {
	if clk == nil {
		clk = sys.NewRealClock()
	}
	return &MemKV{
		clk:     clk,
		entries: make(map[string]memKVRecord),
		lists:   make(map[string][][]byte),
	}
}

// OpenFileMemKV opens a MemKV backed by an atomic JSON snapshot file in dir.
func OpenFileMemKV(dir string, clk sys.Clock) (*MemKV, error) {
	kv := NewMemKV(clk)
	if dir == "" {
		return kv, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("ssqueue: mkdir kv dir: %w", err)
	}
	kv.filePath = filepath.Join(dir, "kv.json")
	raw, err := os.ReadFile(kv.filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return kv, nil
		}
		return nil, fmt.Errorf("ssqueue: read kv snapshot: %w", err)
	}
	if len(raw) == 0 {
		return kv, nil
	}
	var snap struct {
		NextVer uint64                 `json:"next_ver"`
		Entries map[string]memKVRecord `json:"entries"`
		Lists   map[string][][]byte    `json:"lists,omitempty"`
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, fmt.Errorf("ssqueue: decode kv snapshot: %w", err)
	}
	kv.nextVer = snap.NextVer
	if snap.Entries != nil {
		kv.entries = snap.Entries
	}
	if snap.Lists != nil {
		kv.lists = snap.Lists
	}
	return kv, nil
}

func (m *MemKV) isExpiredLocked(rec memKVRecord, nowMS int64) bool {
	return rec.ExpiresAtMS > 0 && rec.ExpiresAtMS <= nowMS
}

func (m *MemKV) Get(_ context.Context, key string) (KVEntry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.entries[key]
	if !ok {
		return KVEntry{}, false, nil
	}
	if m.isExpiredLocked(rec, m.clk.NowMS()) {
		delete(m.entries, key)
		return KVEntry{}, false, nil
	}
	cp := make([]byte, len(rec.Value))
	copy(cp, rec.Value)
	return KVEntry{
		Value:       cp,
		Version:     rec.Version,
		ExpiresAtMS: rec.ExpiresAtMS,
	}, true, nil
}

func (m *MemKV) Put(_ context.Context, key string, value []byte, ttl time.Duration, expectedVersion int64) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	nowMS := m.clk.NowMS()
	cur, exists := m.entries[key]
	if exists && m.isExpiredLocked(cur, nowMS) {
		delete(m.entries, key)
		exists = false
	}

	if expectedVersion == 0 && exists {
		return 0, ErrKVConflict
	}
	if expectedVersion > 0 && (!exists || cur.Version != uint64(expectedVersion)) {
		return 0, ErrKVConflict
	}

	m.nextVer++
	var expMS int64
	if ttl > 0 {
		expMS = nowMS + ttl.Milliseconds()
		if expMS <= nowMS {
			expMS = nowMS + 1
		}
	}
	cp := make([]byte, len(value))
	copy(cp, value)
	m.entries[key] = memKVRecord{
		Value:       cp,
		Version:     m.nextVer,
		ExpiresAtMS: expMS,
	}
	return m.nextVer, nil
}

func (m *MemKV) Delete(_ context.Context, key string, expectedVersion int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	nowMS := m.clk.NowMS()
	cur, exists := m.entries[key]
	if exists && m.isExpiredLocked(cur, nowMS) {
		delete(m.entries, key)
		exists = false
	}
	if expectedVersion == 0 && exists {
		return ErrKVConflict
	}
	if expectedVersion > 0 && (!exists || cur.Version != uint64(expectedVersion)) {
		return ErrKVConflict
	}
	delete(m.entries, key)
	return nil
}

func (m *MemKV) ListPush(_ context.Context, listKey string, entry []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lists == nil {
		m.lists = make(map[string][][]byte)
	}
	for _, cur := range m.lists[listKey] {
		if bytes.Equal(cur, entry) {
			return nil
		}
	}
	m.lists[listKey] = append(m.lists[listKey], bytes.Clone(entry))
	return nil
}

func (m *MemKV) ListPeek(_ context.Context, listKey string, limit int) ([][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.lists[listKey]
	if len(items) == 0 {
		return nil, nil
	}
	n := len(items)
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([][]byte, n)
	for i := range n {
		out[i] = bytes.Clone(items[i])
	}
	return out, nil
}

func (m *MemKV) ListRemove(_ context.Context, listKey string, entry []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.lists[listKey]
	if len(items) == 0 {
		return nil
	}
	kept := items[:0]
	for _, cur := range items {
		if bytes.Equal(cur, entry) {
			continue
		}
		kept = append(kept, cur)
	}
	if len(kept) == 0 {
		delete(m.lists, listKey)
	} else {
		m.lists[listKey] = kept
	}
	return nil
}

func (m *MemKV) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.filePath == "" {
		return nil
	}
	nowMS := m.clk.NowMS()
	live := make(map[string]memKVRecord, len(m.entries))
	for k, v := range m.entries {
		if !m.isExpiredLocked(v, nowMS) {
			live[k] = v
		}
	}
	raw, err := json.Marshal(struct {
		NextVer uint64                 `json:"next_ver"`
		Entries map[string]memKVRecord `json:"entries"`
		Lists   map[string][][]byte    `json:"lists,omitempty"`
	}{
		NextVer: m.nextVer,
		Entries: live,
		Lists:   m.lists,
	})
	if err != nil {
		return err
	}
	tmp := m.filePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, m.filePath)
}

// -----------------------------------------------------------------------------
// KVStoreBackend: adapter from pkg/statestore/kvstore.Table to KVBackend.
// -----------------------------------------------------------------------------

type kvStoreBackend struct {
	tbl *kvstore.Table
}

var (
	_ KVBackend     = (*kvStoreBackend)(nil)
	_ KVListBackend = (*kvStoreBackend)(nil)
)

// NewKVStoreBackend adapts a pkg/statestore/kvstore.Table to KVBackend.
func NewKVStoreBackend(tbl *kvstore.Table) KVBackend {
	return &kvStoreBackend{tbl: tbl}
}

func kvStoreKey(logical string) kvstore.Key {
	tenant := sha256.Sum256([]byte(logical))
	k, _ := kvstore.NewKey(tenant, kvstore.KindValue, "ssq", "v")
	return k
}

func kvStoreListKey(logical string) kvstore.Key {
	tenant := sha256.Sum256([]byte(logical))
	k, _ := kvstore.NewKey(tenant, kvstore.KindList, "ssq", "l")
	return k
}

// kvStoreListItemID derives a deterministic 32-char lowercase hex item ID that
// always satisfies kvstore.ValidPart (length <= MaxPartLen == 32, [0-9a-f]).
func kvStoreListItemID(entry []byte) string {
	sum := sha256.Sum256(entry)
	return hex.EncodeToString(sum[:16])
}

func (k *kvStoreBackend) Get(ctx context.Context, key string) (KVEntry, bool, error) {
	meta, val, err := k.tbl.Get(ctx, kvStoreKey(key), nil)
	if err != nil {
		if errors.Is(err, kvstore.ErrNotFound) {
			return KVEntry{}, false, nil
		}
		return KVEntry{}, false, err
	}
	return KVEntry{
		Value:       val,
		Version:     meta.Version,
		ExpiresAtMS: meta.ExpiresAtMS,
	}, true, nil
}

func (k *kvStoreBackend) Put(ctx context.Context, key string, value []byte, ttl time.Duration, expectedVersion int64) (uint64, error) {
	req := kvstore.SetReq{
		Key:   kvStoreKey(key),
		Value: value,
		TTL:   ttl,
	}
	if expectedVersion >= 0 {
		ev := uint64(expectedVersion)
		req.Expected = &ev
	}
	meta, err := k.tbl.Set(ctx, req)
	if err != nil {
		if errors.Is(err, kvstore.ErrConflict) {
			return 0, ErrKVConflict
		}
		return 0, err
	}
	return meta.Version, nil
}

func (k *kvStoreBackend) Delete(ctx context.Context, key string, expectedVersion int64) error {
	req := kvstore.DeleteReq{Key: kvStoreKey(key)}
	if expectedVersion >= 0 {
		ev := uint64(expectedVersion)
		req.Expected = &ev
	}
	err := k.tbl.Delete(ctx, req)
	if errors.Is(err, kvstore.ErrConflict) {
		return ErrKVConflict
	}
	return err
}

func (k *kvStoreBackend) ListPush(ctx context.Context, listKey string, entry []byte) error {
	_, err := k.tbl.Push(ctx, kvstore.PushReq{
		Key: kvStoreListKey(listKey),
		Item: kvstore.Item{
			ID:    kvStoreListItemID(entry),
			Value: entry,
		},
	})
	return err
}

func (k *kvStoreBackend) ListPeek(ctx context.Context, listKey string, limit int) ([][]byte, error) {
	items, err := k.tbl.Peek(ctx, kvStoreListKey(listKey), limit, kvstore.NoMaxSeq)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, len(items))
	for i := range items {
		out[i] = items[i].Value
	}
	return out, nil
}

func (k *kvStoreBackend) ListRemove(ctx context.Context, listKey string, entry []byte) error {
	return k.tbl.Remove(ctx, kvstore.RemoveReq{
		Key: kvStoreListKey(listKey),
		IDs: []string{kvStoreListItemID(entry)},
	})
}

func (k *kvStoreBackend) Close() error { return nil }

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

const (
	kvKeySingletonActive        = "sgl:active"
	singletonReconcilePeekLimit = 256
)

func kvKeySingleton(key string) string {
	return "sgl:lock:" + key
}

func kvKeySingletonRun(runID ulid.ULID) string {
	return "sgl:run:" + runID.String()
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
	return min(ttl.Milliseconds(), stqueue.MaxSeenRingTTLMS)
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
// SingletonOperations + level-triggered enqueue/dequeue/reconcile lifecycle
// -----------------------------------------------------------------------------

// formatSingletonLockValue encodes sgl:lock:<key> as "runID|acquiredAtMS|emptySinceMS".
func formatSingletonLockValue(runID ulid.ULID, acquiredAtMS, emptySinceMS int64) []byte {
	return []byte(fmt.Sprintf("%s|%d|%d", runID.String(), acquiredAtMS, emptySinceMS))
}

// parseSingletonLockValue parses "runID|acquiredAtMS|emptySinceMS" with full
// backward compatibility for legacy "runID" and "runID|acquiredAtMS" values.
func parseSingletonLockValue(raw []byte) (runID ulid.ULID, acquiredAtMS, emptySinceMS int64, err error) {
	parts := strings.SplitN(string(raw), "|", 3)
	runID, err = ulid.Parse(parts[0])
	if err != nil {
		return ulid.ULID{}, 0, 0, err
	}
	if len(parts) >= 2 && parts[1] != "" {
		if v, perr := strconv.ParseInt(parts[1], 10, 64); perr == nil {
			acquiredAtMS = v
		}
	}
	if len(parts) >= 3 && parts[2] != "" {
		if v, perr := strconv.ParseInt(parts[2], 10, 64); perr == nil {
			emptySinceMS = v
		}
	}
	return runID, acquiredAtMS, emptySinceMS, nil
}

type singletonActiveRecord struct {
	Key          string `json:"k"`
	RunID        string `json:"r"`
	AcquiredAtMS int64  `json:"a"`
}

func sglActiveEntry(key string, runID ulid.ULID, acquiredAtMS int64) []byte {
	b, _ := json.Marshal(singletonActiveRecord{
		Key:          key,
		RunID:        runID.String(),
		AcquiredAtMS: acquiredAtMS,
	})
	return b
}

func parseSingletonActiveEntry(raw []byte) (singletonActiveRecord, bool) {
	var rec singletonActiveRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Key == "" || rec.RunID == "" {
		return singletonActiveRecord{}, false
	}
	return rec, true
}

func (s *Shard) pushSingletonActiveBestEffort(ctx context.Context, key string, runID ulid.ULID, acquiredAtMS int64) {
	lb, ok := s.kv.(KVListBackend)
	if !ok {
		return
	}
	_ = lb.ListPush(ctx, kvKeySingletonActive, sglActiveEntry(key, runID, acquiredAtMS))
}

func (s *Shard) removeSingletonActiveBestEffort(ctx context.Context, key string, runID ulid.ULID, acquiredAtMS int64) {
	lb, ok := s.kv.(KVListBackend)
	if !ok {
		return
	}
	_ = lb.ListRemove(ctx, kvKeySingletonActive, sglActiveEntry(key, runID, acquiredAtMS))
}

func (s *Shard) deleteRunKeyIfMatches(ctx context.Context, runKey, expectedKey string) {
	ent, ok, err := s.kv.Get(ctx, runKey)
	if err != nil || !ok {
		return
	}
	if string(ent.Value) != expectedKey {
		return
	}
	_ = s.kv.Delete(ctx, runKey, int64(ent.Version))
}

func (s *Shard) SingletonGetRunID(ctx context.Context, _ queue.Scope, key string) (*ulid.ULID, error) {
	ent, ok, err := s.kv.Get(ctx, kvKeySingleton(key))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	parsed, _, _, err := parseSingletonLockValue(ent.Value)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func (s *Shard) SingletonReleaseRunID(ctx context.Context, _ queue.Scope, key string) (*ulid.ULID, error) {
	lockKey := kvKeySingleton(key)
	for range maxKVRetries {
		ent, ok, err := s.kv.Get(ctx, lockKey)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
		if err := s.kv.Delete(ctx, lockKey, int64(ent.Version)); err != nil {
			if errors.Is(err, ErrKVConflict) {
				continue
			}
			return nil, err
		}
		parsed, acquiredAtMS, _, err := parseSingletonLockValue(ent.Value)
		if err != nil {
			return nil, err
		}
		_ = s.kv.Delete(ctx, kvKeySingletonRun(parsed), -1)
		s.removeSingletonActiveBestEffort(ctx, key, parsed, acquiredAtMS)
		return &parsed, nil
	}
	return nil, ErrKVConflict
}

// acquireSingleton acquires the TTL-0 singleton lock for key on behalf of runID.
// Returns (acquiredNew=true, acquiredAtMS, nil) when newly acquired,
// (false, existingAcquiredAtMS, nil) when already owned by the same runID, or
// ErrQueueItemSingletonExists when owned by another run.
func (s *Shard) acquireSingleton(ctx context.Context, key string, runID ulid.ULID) (bool, int64, error) {
	lockKey := kvKeySingleton(key)
	runKey := kvKeySingletonRun(runID)
	nowMS := s.clock.NowMS()
	lockVal := formatSingletonLockValue(runID, nowMS, 0)

	ver, err := s.kv.Put(ctx, lockKey, lockVal, 0, 0)
	if err == nil {
		// Record durable tracking entry on sgl:active before writing runKey so
		// even a crash or transient delete failure on runKey setup leaves the
		// TTL-0 lock discoverable by ReconcileSingletons.
		if lb, ok := s.kv.(KVListBackend); ok {
			if listErr := lb.ListPush(ctx, kvKeySingletonActive, sglActiveEntry(key, runID, nowMS)); listErr != nil {
				checkCtx, cancelCheck := freshCheckCtx(ctx)
				defer cancelCheck()
				_ = s.kv.Delete(checkCtx, lockKey, int64(ver))
				return false, 0, listErr
			}
		}
		if _, runErr := s.kv.Put(ctx, runKey, []byte(key), 0, -1); runErr != nil {
			checkCtx, cancelCheck := freshCheckCtx(ctx)
			defer cancelCheck()
			if delErr := s.kv.Delete(checkCtx, lockKey, int64(ver)); delErr == nil || errors.Is(delErr, ErrKVConflict) {
				s.removeSingletonActiveBestEffort(checkCtx, key, runID, nowMS)
			}
			return false, 0, runErr
		}
		return true, nowMS, nil
	}
	if !errors.Is(err, ErrKVConflict) {
		// Ambiguous error (e.g. transport drop, timeout, or
		// ErrMutationOutcomeUnknown): the TTL-0 NX Put may have committed on
		// the KV primary or may commit later on a promoted follower. NEVER
		// delete lockKey blindly inline — push a durable tracking record onto
		// sgl:active (best-effort) so ReconcileSingletons cleans it up safely
		// after two agreeing passes separated by reconcileGrace if the run
		// never enqueued.
		if !errors.Is(err, statestore.ErrInvalidArg) && !errors.Is(err, stqueue.ErrInvalidArg) {
			checkCtx, cancelCheck := freshCheckCtx(ctx)
			defer cancelCheck()
			s.pushSingletonActiveBestEffort(checkCtx, key, runID, nowMS)
		}
		return false, 0, err
	}

	ent, ok, err := s.kv.Get(ctx, lockKey)
	if err != nil {
		return false, 0, err
	}
	if ok {
		existingRunID, existingAcqMS, _, parseErr := parseSingletonLockValue(ent.Value)
		if parseErr == nil && existingRunID == runID {
			_, _ = s.kv.Put(ctx, runKey, []byte(key), 0, -1)
			s.pushSingletonActiveBestEffort(ctx, key, runID, existingAcqMS)
			return false, existingAcqMS, nil
		}
	}
	return false, 0, queue.ErrQueueItemSingletonExists
}

func freshCheckCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	base := ctx
	if base == nil {
		base = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(base), 5*time.Second)
}

func (s *Shard) rollbackSingleton(ctx context.Context, key string, runID ulid.ULID, acquiredAtMS int64) {
	if s.kv == nil {
		return
	}
	checkCtx, cancel := freshCheckCtx(ctx)
	defer cancel()

	lockKey := kvKeySingleton(key)
	lockCleared := false
	removedAcqMS := acquiredAtMS
	for attempt := range maxKVRetries {
		ent, ok, err := s.kv.Get(checkCtx, lockKey)
		if err == nil {
			if !ok {
				lockCleared = true
				break
			}
			lockRunID, lockAcqMS, _, parseErr := parseSingletonLockValue(ent.Value)
			if parseErr != nil || lockRunID != runID {
				lockCleared = true
				break
			}
			delErr := s.kv.Delete(checkCtx, lockKey, int64(ent.Version))
			if delErr == nil {
				lockCleared = true
				removedAcqMS = lockAcqMS
				break
			}
			if errors.Is(delErr, ErrKVConflict) {
				continue
			}
		}
		if attempt+1 < maxKVRetries {
			select {
			case <-checkCtx.Done():
				return
			case <-time.After(time.Duration(attempt+1) * 20 * time.Millisecond):
			}
		}
	}
	// Only delete the reverse runKey mapping and sgl:active entry AFTER lockKey
	// is confirmed gone (or held by a different run). Keeping runKey and
	// sgl:active intact on transient lockKey delete failure allows
	// ReconcileSingletons to recover and release the lock cleanly.
	if !lockCleared {
		return
	}
	_ = s.kv.Delete(checkCtx, kvKeySingletonRun(runID), -1)
	s.removeSingletonActiveBestEffort(checkCtx, key, runID, acquiredAtMS)
	if removedAcqMS != acquiredAtMS {
		s.removeSingletonActiveBestEffort(checkCtx, key, runID, removedAcqMS)
	}
}

func (s *Shard) maybeReleaseSingletonForRun(ctx context.Context, scope queue.Scope, runID ulid.ULID) {
	var zero ulid.ULID
	if s.kv == nil || runID == zero {
		return
	}
	checkCtx, cancel := freshCheckCtx(ctx)
	defer cancel()

	runKey := kvKeySingletonRun(runID)
	var (
		ent KVEntry
		ok  bool
		err error
	)
	for attempt := range maxKVRetries {
		ent, ok, err = s.kv.Get(checkCtx, runKey)
		if err == nil {
			break
		}
		if attempt+1 < maxKVRetries {
			select {
			case <-checkCtx.Done():
				return
			case <-time.After(time.Duration(attempt+1) * 20 * time.Millisecond):
			}
		}
	}
	if err != nil || !ok {
		return
	}

	var outstanding int
	for attempt := range maxKVRetries {
		outstanding, err = s.OutstandingJobCount(checkCtx, scope, runID)
		if err == nil {
			break
		}
		if attempt+1 < maxKVRetries {
			select {
			case <-checkCtx.Done():
				return
			case <-time.After(time.Duration(attempt+1) * 20 * time.Millisecond):
			}
		}
	}
	if err != nil || outstanding > 0 {
		return
	}

	sglKey := string(ent.Value)
	lockKey := kvKeySingleton(sglKey)
	runStr := runID.String()

	// Delete lockKey FIRST with bounded retries. Never delete runKey or
	// sgl:active while lockKey might still be held by this run — otherwise a
	// transient delete failure strands a TTL-0 singleton lock.
	lockCleared := false
	var removedAcqMS int64
	var haveRemovedAcqMS bool
	for attempt := range maxKVRetries {
		lockEnt, lockOK, getErr := s.kv.Get(checkCtx, lockKey)
		if getErr == nil {
			if !lockOK {
				lockCleared = true
				break
			}
			lockRunID, lockAcqMS, _, parseErr := parseSingletonLockValue(lockEnt.Value)
			if parseErr != nil || lockRunID != runID {
				lockCleared = true
				break
			}
			delErr := s.kv.Delete(checkCtx, lockKey, int64(lockEnt.Version))
			if delErr == nil {
				lockCleared = true
				removedAcqMS = lockAcqMS
				haveRemovedAcqMS = true
				break
			}
			// On CAS conflict, re-read on the next iteration to check if
			// another goroutine already released or replaced the lock.
			if errors.Is(delErr, ErrKVConflict) {
				continue
			}
		}
		if attempt+1 < maxKVRetries {
			select {
			case <-checkCtx.Done():
				return
			case <-time.After(time.Duration(attempt+1) * 20 * time.Millisecond):
			}
		}
	}
	if !lockCleared {
		s.opts.log.Error("ssqueue: failed to release singleton lock after retries; retaining runKey and sgl:active for reconciler recovery",
			"run_id", runStr,
			"singleton_key", sglKey,
		)
		return
	}

	for attempt := range maxKVRetries {
		if delErr := s.kv.Delete(checkCtx, runKey, -1); delErr == nil {
			break
		}
		if attempt+1 < maxKVRetries {
			select {
			case <-checkCtx.Done():
				return
			case <-time.After(time.Duration(attempt+1) * 20 * time.Millisecond):
			}
		}
	}
	if haveRemovedAcqMS {
		s.removeSingletonActiveBestEffort(checkCtx, sglKey, runID, removedAcqMS)
	}
}

// ReconcileSingletons runs one level-triggered pass over the durable sgl:active
// tracking list using two-source, two-pass agreement separated by
// singletonReconcileGrace:
//
//  1. Source A (WithSingletonRunStateChecker, if configured) and Source B
//     (OutstandingJobCount across all queue shards) MUST both confirm the run
//     is finished/absent with 0 outstanding jobs; any error fails closed.
//  2. If either source observes activity, any previously recorded emptySinceMS
//     on sgl:lock:<key> is CAS-reset to 0.
//  3. Pass 1 (emptySinceMS == 0): CAS-records emptySinceMS = nowMS in KV
//     without deleting, so Pass 1 -> Pass 2 survives pod crashes and handoffs.
//  4. Pass 2 (emptySinceMS > 0 && nowMS - emptySinceMS >= graceMS): CAS-deletes
//     sgl:lock:<key> FIRST, then cleans up sgl:run:<runID> and sgl:active.
func (s *Shard) ReconcileSingletons(ctx context.Context) (int, error) {
	if s.kv == nil {
		return 0, nil
	}
	lb, ok := s.kv.(KVListBackend)
	if !ok {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	entries, err := lb.ListPeek(ctx, kvKeySingletonActive, singletonReconcilePeekLimit)
	if err != nil {
		return 0, err
	}
	if len(entries) == 0 {
		return 0, nil
	}

	graceMS := s.opts.singletonReconcileGrace.Milliseconds()
	released := 0

	for _, rawEntry := range entries {
		if err := ctx.Err(); err != nil {
			return released, err
		}
		rec, ok := parseSingletonActiveEntry(rawEntry)
		if !ok {
			_ = lb.ListRemove(ctx, kvKeySingletonActive, rawEntry)
			continue
		}
		runID, err := ulid.Parse(rec.RunID)
		if err != nil {
			_ = lb.ListRemove(ctx, kvKeySingletonActive, rawEntry)
			continue
		}

		lockKey := kvKeySingleton(rec.Key)
		runKey := kvKeySingletonRun(runID)

		// Step 1: Inspect sgl:lock:<key>. Fail closed on KV errors.
		lockEnt, lockOK, err := s.kv.Get(ctx, lockKey)
		if err != nil {
			continue
		}
		if !lockOK {
			s.deleteRunKeyIfMatches(ctx, runKey, rec.Key)
			_ = lb.ListRemove(ctx, kvKeySingletonActive, rawEntry)
			continue
		}
		lockRunID, acquiredAtMS, emptySinceMS, parseErr := parseSingletonLockValue(lockEnt.Value)
		if parseErr != nil || lockRunID != runID {
			s.deleteRunKeyIfMatches(ctx, runKey, rec.Key)
			_ = lb.ListRemove(ctx, kvKeySingletonActive, rawEntry)
			continue
		}

		// Step 2: Consult BOTH sources; any error fails closed.
		runFinishedOrAbsent := true
		if s.opts.singletonRunStateChecker != nil {
			var stateErr error
			runFinishedOrAbsent, stateErr = s.opts.singletonRunStateChecker(ctx, runID)
			if stateErr != nil {
				continue
			}
		}
		outstanding, countErr := s.OutstandingJobCount(ctx, queue.Scope{}, runID)
		if countErr != nil {
			continue
		}

		// Step 3: Activity observed on either source -> reset emptySinceMS if set and keep lock held.
		if !runFinishedOrAbsent || outstanding > 0 {
			if emptySinceMS != 0 {
				_, _ = s.kv.Put(ctx, lockKey, formatSingletonLockValue(runID, acquiredAtMS, 0), 0, int64(lockEnt.Version))
			}
			continue
		}

		// Step 4: Both sources agree (runFinishedOrAbsent && outstanding == 0).
		nowMS := s.clock.NowMS()
		if emptySinceMS == 0 {
			// Pass 1: Persist emptySinceMS via CAS and do NOT delete yet.
			markMS := nowMS
			if markMS <= 0 {
				markMS = 1
			}
			_, _ = s.kv.Put(ctx, lockKey, formatSingletonLockValue(runID, acquiredAtMS, markMS), 0, int64(lockEnt.Version))
			continue
		}

		// Pass 2: Enforce full reconcileGrace window since Pass 1.
		if nowMS-emptySinceMS < graceMS {
			continue
		}

		// CAS-delete sgl:lock:<key> FIRST; only clean up sgl:run and sgl:active once confirmed deleted.
		if delErr := s.kv.Delete(ctx, lockKey, int64(lockEnt.Version)); delErr != nil {
			continue
		}
		s.deleteRunKeyIfMatches(ctx, runKey, rec.Key)
		_ = lb.ListRemove(ctx, kvKeySingletonActive, rawEntry)
		released++
	}
	return released, nil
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
