package loops

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/state/kv/kvredis"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

func newTestIndex(t testing.TB) (Index, *miniredis.Miniredis) {
	t.Helper()
	r := miniredis.RunT(t)
	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{r.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	t.Cleanup(rc.Close)
	return NewIndex(kvredis.New(rc, "")), r
}

func TestScopedInstanceID(t *testing.T) {
	tenant := domain.NewTenant(uuid.New(), uuid.New())
	fnID := uuid.New()

	unscoped := NewID(tenant, fnID, "pr-42")
	scopedA := NewScopedID(tenant, fnID, "user-a", "pr-42")
	scopedB := NewScopedID(tenant, fnID, "user-b", "pr-42")

	// unscoped stays identical to NewScopedID with empty scope.
	require.Equal(t, unscoped.InstanceID(), NewScopedID(tenant, fnID, "", "pr-42").InstanceID())
	// different scopes with the same key get distinct instance IDs.
	require.NotEqual(t, scopedA.InstanceID(), scopedB.InstanceID())
	require.NotEqual(t, unscoped.InstanceID(), scopedA.InstanceID())

	// null bytes in scope or key must not cause delimiter collisions.
	require.NotEqual(t,
		NewScopedID(tenant, fnID, "a", "b\x00c").InstanceID(),
		NewScopedID(tenant, fnID, "a\x00b", "c").InstanceID(),
	)
	require.NotEqual(t,
		NewID(tenant, fnID, "a\x00b").InstanceID(),
		NewScopedID(tenant, fnID, "a", "b").InstanceID(),
	)
}

func TestInputFromEventScope(t *testing.T) {
	ctx := context.Background()
	loopCfg := inngest.Loop{
		Kind:  "agent",
		Scope: "event.data.user_id",
		Key:   "event.data.pr_id",
	}

	t.Run("trigger evaluates scope and key", func(t *testing.T) {
		in, err := InputFromEvent(ctx, loopCfg, map[string]any{
			"name": "pr/opened",
			"data": map[string]any{"user_id": "u_123", "pr_id": "pr-42"},
		})
		require.NoError(t, err)
		require.Equal(t, Input{
			Kind:  InputEvent,
			Scope: "u_123",
			Key:   "pr-42",
		}, in)
	})

	t.Run("trigger missing scope returns ErrNoScope", func(t *testing.T) {
		_, err := InputFromEvent(ctx, loopCfg, map[string]any{
			"name": "pr/opened",
			"data": map[string]any{"pr_id": "pr-42"},
		})
		require.ErrorIs(t, err, ErrNoScope)
	})

	t.Run("internal event carries scope", func(t *testing.T) {
		loopID := ulid.Make()
		evt := WithEventScope(NewWakeEvent("pr-42", "check", loopID), "u_123")
		in, err := InputFromEvent(ctx, loopCfg, evt.Map())
		require.NoError(t, err)
		require.Equal(t, Input{
			Kind:   InputWake,
			Scope:  "u_123",
			Key:    "pr-42",
			ID:     "check",
			LoopID: loopID,
		}, in)
	})

	t.Run("internal event missing required scope fails", func(t *testing.T) {
		evt := NewTickEvent("pr-42", ulid.Make())
		_, err := InputFromEvent(ctx, loopCfg, evt.Map())
		require.Error(t, err)
		require.Contains(t, err.Error(), "has no scope")
	})
}

func TestStoreCardCommitPreserveAndClear(t *testing.T) {
	ctx := context.Background()
	r := miniredis.RunT(t)
	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{r.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	t.Cleanup(rc.Close)

	s := NewStore(kvredis.New(rc, ""))
	id := NewScopedID(domain.NewTenant(uuid.New(), uuid.New()), uuid.New(), "u_1", "pr-1")

	snap, err := s.Open(ctx, id)
	require.NoError(t, err)
	require.Nil(t, snap.Card)

	// Commit sets card.
	snap, err = s.Commit(ctx, Commit{
		ID:      id,
		RunID:   ulid.Make(),
		LoopID:  snap.LoopID,
		Counter: snap.Counter,
		State:   json.RawMessage(`{"step":1}`),
		Card:    json.RawMessage(`{"status":"working"}`),
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"status":"working"}`, string(snap.Card))

	// Commit with nil Card preserves existing card.
	snap, err = s.Commit(ctx, Commit{
		ID:      id,
		RunID:   ulid.Make(),
		LoopID:  snap.LoopID,
		Counter: snap.Counter,
		State:   json.RawMessage(`{"step":2}`),
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"status":"working"}`, string(snap.Card))

	// Commit with "null" clears card.
	snap, err = s.Commit(ctx, Commit{
		ID:      id,
		RunID:   ulid.Make(),
		LoopID:  snap.LoopID,
		Counter: snap.Counter,
		State:   json.RawMessage(`{"step":3}`),
		Card:    json.RawMessage(`null`),
	})
	require.NoError(t, err)
	require.Nil(t, snap.Card)
}

func TestScopeIndexUpsertListFilterAndDelete(t *testing.T) {
	ctx := context.Background()
	idx, _ := newTestIndex(t)
	tenant := domain.NewTenant(uuid.New(), uuid.New())
	fnA := uuid.New()
	fnB := uuid.New()
	now := time.Now().UTC().Truncate(time.Millisecond)

	loopA1 := ulid.Make()
	loopA2 := ulid.Make()
	loopB1 := ulid.Make()
	loopOtherUser := ulid.Make()
	loopExpired := ulid.Make()

	require.NoError(t, idx.Upsert(ctx, tenant, IndexEntry{
		LoopID:     loopA1,
		FunctionID: fnA,
		Scope:      "u_123",
		Key:        "pr-1",
		Card:       json.RawMessage(`{"status":"reviewing"}`),
		UpdatedAt:  now,
		ExpiresAt:  now.Add(time.Hour),
	}))
	require.NoError(t, idx.Upsert(ctx, tenant, IndexEntry{
		LoopID:     loopA2,
		FunctionID: fnA,
		Scope:      "u_123",
		Key:        "pr-2",
		Card:       json.RawMessage(`{"status":"waiting"}`),
		UpdatedAt:  now,
		ExpiresAt:  now.Add(time.Hour),
	}))
	require.NoError(t, idx.Upsert(ctx, tenant, IndexEntry{
		LoopID:     loopB1,
		FunctionID: fnB,
		Scope:      "u_123",
		Key:        "task-9",
		Card:       json.RawMessage(`{"status":"idle"}`),
		UpdatedAt:  now,
		ExpiresAt:  now.Add(time.Hour),
	}))
	// Different scope must be isolated.
	require.NoError(t, idx.Upsert(ctx, tenant, IndexEntry{
		LoopID:     loopOtherUser,
		FunctionID: fnA,
		Scope:      "u_999",
		Key:        "pr-1",
		Card:       json.RawMessage(`{"status":"secret"}`),
		UpdatedAt:  now,
		ExpiresAt:  now.Add(time.Hour),
	}))
	// Expired entry must be filtered out on List.
	require.NoError(t, idx.Upsert(ctx, tenant, IndexEntry{
		LoopID:     loopExpired,
		FunctionID: fnA,
		Scope:      "u_123",
		Key:        "pr-old",
		UpdatedAt:  now.Add(-2 * time.Hour),
		ExpiresAt:  now.Add(-time.Minute),
	}))

	// Empty scope returns ErrScopeRequired.
	_, err := idx.List(ctx, ListFilter{Tenant: tenant})
	require.ErrorIs(t, err, ErrScopeRequired)

	// List all active in u_123 (excludes u_999 and expired).
	got, err := idx.List(ctx, ListFilter{Tenant: tenant, Scope: "u_123", Now: now})
	require.NoError(t, err)
	require.Len(t, got, 3)

	// Filter by FunctionID.
	got, err = idx.List(ctx, ListFilter{Tenant: tenant, Scope: "u_123", FunctionID: &fnA, Now: now})
	require.NoError(t, err)
	require.Len(t, got, 2)

	// Filter by KeyPrefix.
	got, err = idx.List(ctx, ListFilter{Tenant: tenant, Scope: "u_123", KeyPrefix: "pr-", Now: now})
	require.NoError(t, err)
	require.Len(t, got, 2)

	// Filter by exact Key.
	got, err = idx.List(ctx, ListFilter{Tenant: tenant, Scope: "u_123", Key: "task-9", Now: now})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, loopB1, got[0].LoopID)

	// Limit caps results.
	got, err = idx.List(ctx, ListFilter{Tenant: tenant, Scope: "u_123", Limit: 1, Now: now})
	require.NoError(t, err)
	require.Len(t, got, 1)

	// Upsert overwrites card in place without duplicating the entry.
	require.NoError(t, idx.Upsert(ctx, tenant, IndexEntry{
		LoopID:     loopA1,
		FunctionID: fnA,
		Scope:      "u_123",
		Key:        "pr-1",
		Card:       json.RawMessage(`{"status":"approved"}`),
		UpdatedAt:  now.Add(time.Minute),
		ExpiresAt:  now.Add(2 * time.Hour),
	}))
	got, err = idx.List(ctx, ListFilter{Tenant: tenant, Scope: "u_123", Key: "pr-1", Now: now})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.JSONEq(t, `{"status":"approved"}`, string(got[0].Card))

	// Delete removes only the specified LoopID; a newer LoopID for the same key stays.
	newLoopA1 := ulid.Make()
	require.NoError(t, idx.Upsert(ctx, tenant, IndexEntry{
		LoopID:     newLoopA1,
		FunctionID: fnA,
		Scope:      "u_123",
		Key:        "pr-1",
		Card:       json.RawMessage(`{"status":"reopened"}`),
		UpdatedAt:  now.Add(2 * time.Minute),
		ExpiresAt:  now.Add(3 * time.Hour),
	}))
	require.NoError(t, idx.Delete(ctx, tenant, "u_123", loopA1))
	got, err = idx.List(ctx, ListFilter{Tenant: tenant, Scope: "u_123", Key: "pr-1", Now: now})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, newLoopA1, got[0].LoopID)
}
