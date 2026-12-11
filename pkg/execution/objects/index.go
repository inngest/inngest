package objects

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/state/kv"
	"github.com/oklog/ulid/v2"
)

const (
	// ScopeIndexNamespace is the kv namespace that prefixes every per-scope
	// object index hash.
	ScopeIndexNamespace = "object_scope_idx"
)

var (
	// ErrScopeIndexFull means the scope index has reached MaxObjectsPerScope or
	// MaxObjectScopeIndexBytes.
	ErrScopeIndexFull = errors.New("object: scope index full")
)

// IndexEntry is the externally readable summary of one active scoped object
// instance stored in a scope index.
type IndexEntry struct {
	ObjectID   ulid.ULID       `json:"object_id"`
	FunctionID uuid.UUID       `json:"fn_id"`
	Scope      string          `json:"scope"`
	Key        ObjectKey       `json:"key"`
	Card       json.RawMessage `json:"card,omitempty"`
	UpdatedAt  time.Time       `json:"updated_at"`
	ExpiresAt  time.Time       `json:"expires_at,omitzero"`
}

// IsExpired reports whether the entry has an expiry at or before now.
func (e IndexEntry) IsExpired(now time.Time) bool {
	return !e.ExpiresAt.IsZero() && !e.ExpiresAt.After(now)
}

// ListFilter narrows a scope index query.
type ListFilter struct {
	Tenant domain.Tenant
	// Scope is the sub-tenant scope to query.  Required for the KV-backed index.
	Scope string
	// FunctionID, when non-nil, returns only objects belonging to this function.
	FunctionID *uuid.UUID
	// Key, when non-empty, returns only objects with this exact key.
	Key string
	// KeyPrefix, when non-empty, returns only objects whose key starts with KeyPrefix.
	KeyPrefix string
	// Limit caps the number of returned entries.  Zero or negative means no limit.
	Limit int
	// Now overrides the current time used for expiry filtering.  Zero uses time.Now().UTC().
	Now time.Time
}

// Index stores a queryable secondary index of active scoped object instances.
// The interface is storage-agnostic so a SQL implementation can later replace
// or complement the Redis KV-backed index without changing callers.
type Index interface {
	// Upsert adds or updates the index entry for a scoped object instance.
	// An entry with an empty Scope is a no-op and returns nil.
	Upsert(ctx context.Context, tenant domain.Tenant, entry IndexEntry) error
	// Delete removes the index entry for objectID from scope.
	// An empty scope or zero objectID is a no-op and returns nil.
	Delete(ctx context.Context, tenant domain.Tenant, scope string, objectID ulid.ULID) error
	// List returns active (non-expired) object instances matching filter.
	List(ctx context.Context, filter ListFilter) ([]IndexEntry, error)
}

type kvIndex struct {
	lists kv.ListStore
}

// NewIndex returns an Index backed by a kv.ListStore (one Redis hash per
// (tenant, scope), keyed by ObjectID so stale cleanups of ended instances never
// remove a newer instance of the same (fn, scope, key)).
func NewIndex(lists kv.ListStore) Index {
	return &kvIndex{lists: lists}
}

// scopeIndexKVKey returns the kv key for one (tenant, scope) index hash.
// The scope is hashed with uuid5(envID, scope) into 32 hex characters so any
// scope string fits kv.MaxPartLen and passes key validation.
func scopeIndexKVKey(tenant domain.Tenant, scope string) kv.Key {
	id := uuid.NewSHA1(tenant.EnvID(), []byte(scope))
	return kv.Key{
		Tenant:    tenant,
		Namespace: ScopeIndexNamespace,
		Key:       hex.EncodeToString(id[:]),
	}
}

func (idx *kvIndex) Upsert(ctx context.Context, tenant domain.Tenant, entry IndexEntry) error {
	if entry.Scope == "" {
		return nil
	}
	if entry.ObjectID == (ulid.ULID{}) {
		return ErrNoObjectID
	}
	entry.UpdatedAt = entry.UpdatedAt.UTC()
	if !entry.ExpiresAt.IsZero() {
		entry.ExpiresAt = entry.ExpiresAt.UTC()
	}
	if string(entry.Card) == "null" {
		entry.Card = nil
	}
	val, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("object: encoding scope index entry: %w", err)
	}

	ttl := consts.MaxObjectIdleTTL + ExpiredTTL
	if !entry.ExpiresAt.IsZero() {
		if d := time.Until(entry.ExpiresAt.Add(ExpiredTTL)); d > ttl {
			ttl = d
		}
	}

	key := scopeIndexKVKey(tenant, entry.Scope)
	push := func() error {
		_, err := idx.lists.Push(
			ctx,
			key,
			kv.Item{
				ID:    entry.ObjectID.String(),
				Value: val,
			},
			kv.WithOverwrite(),
			kv.WithMaxItems(consts.MaxObjectsPerScope),
			kv.WithMaxBytes(consts.MaxObjectScopeIndexBytes),
			kv.WithTTL(ttl),
		)
		return err
	}

	err = push()
	if !errors.Is(err, kv.ErrFull) {
		return err
	}

	// Expired entries are normally removed by the expiry job; if that job was
	// lost they would hold slots forever, so sweep them and retry once.
	swept, err := idx.sweepExpired(ctx, key, time.Now().UTC())
	if err != nil {
		return err
	}
	if swept == 0 {
		return ErrScopeIndexFull
	}
	if err = push(); errors.Is(err, kv.ErrFull) {
		return ErrScopeIndexFull
	}
	return err
}

// sweepExpired removes expired entries and returns how many it removed.
// Not atomic: an object renewing at this instant can lose its entry until its next commit rewrites it.
func (idx *kvIndex) sweepExpired(ctx context.Context, key kv.Key, now time.Time) (int, error) {
	items, err := idx.lists.Peek(ctx, key, 0)
	if err != nil {
		return 0, err
	}
	var ids []string
	for _, it := range items {
		var e IndexEntry
		if err := json.Unmarshal(it.Value, &e); err != nil {
			continue
		}
		if e.IsExpired(now) {
			ids = append(ids, it.ID)
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if err := idx.lists.Remove(ctx, key, ids, kv.WithTTL(consts.MaxObjectIdleTTL+ExpiredTTL)); err != nil {
		return 0, err
	}
	return len(ids), nil
}

func (idx *kvIndex) Delete(ctx context.Context, tenant domain.Tenant, scope string, objectID ulid.ULID) error {
	if scope == "" || objectID == (ulid.ULID{}) {
		return nil
	}
	return idx.lists.Remove(
		ctx,
		scopeIndexKVKey(tenant, scope),
		[]string{objectID.String()},
		kv.WithTTL(consts.MaxObjectIdleTTL+ExpiredTTL),
	)
}

func (idx *kvIndex) List(ctx context.Context, filter ListFilter) ([]IndexEntry, error) {
	if filter.Scope == "" {
		return nil, ErrScopeRequired
	}
	now := filter.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	items, err := idx.lists.Peek(ctx, scopeIndexKVKey(filter.Tenant, filter.Scope), 0)
	if err != nil {
		return nil, err
	}
	out := make([]IndexEntry, 0, len(items))
	for _, it := range items {
		var entry IndexEntry
		if err := json.Unmarshal(it.Value, &entry); err != nil {
			return nil, fmt.Errorf("object: decoding scope index entry %q: %w", it.ID, err)
		}
		if entry.IsExpired(now) {
			continue
		}
		if filter.FunctionID != nil && entry.FunctionID != *filter.FunctionID {
			continue
		}
		if filter.Key != "" && entry.Key != filter.Key {
			continue
		}
		if filter.KeyPrefix != "" && !strings.HasPrefix(entry.Key, filter.KeyPrefix) {
			continue
		}
		out = append(out, entry)
		if filter.Limit > 0 && len(out) == filter.Limit {
			break
		}
	}
	return out, nil
}
