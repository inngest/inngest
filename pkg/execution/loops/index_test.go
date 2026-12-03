package loops

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/event"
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

	t.Run("trigger with empty scope returns ErrNoScope", func(t *testing.T) {
		_, err := InputFromEvent(ctx, loopCfg, map[string]any{
			"name": "pr/opened",
			"data": map[string]any{"user_id": "", "pr_id": "pr-42"},
		})
		require.ErrorIs(t, err, ErrNoScope)
	})

	// an instance created before the function had a scope keeps ticking with
	// the empty scope it was created with.
	loopID := ulid.Make()
	for name, tc := range map[string]struct {
		evt  event.Event
		kind string
		id   string
	}{
		"tick":    {NewTickEvent("pr-42", loopID), InputTick, ""},
		"wake":    {NewWakeEvent("pr-42", "w1", loopID), InputWake, "w1"},
		"inbox":   {NewInboxEvent("pr-42", "i1", loopID), InputSubscription, "i1"},
		"expired": {NewExpiredEvent("pr-42", "i1", loopID), InputExpired, "i1"},
	} {
		t.Run("internal "+name+" without scope keeps empty scope", func(t *testing.T) {
			in, err := InputFromEvent(ctx, loopCfg, tc.evt.Map())
			require.NoError(t, err)
			require.Equal(t, Input{
				Kind:   tc.kind,
				Key:    "pr-42",
				ID:     tc.id,
				LoopID: loopID,
			}, in)
		})
	}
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

func fillScopeIndex(t *testing.T, idx Index, tenant domain.Tenant, scope string, n int, card json.RawMessage, expiresAt time.Time) []ulid.ULID {
	t.Helper()
	ids := make([]ulid.ULID, 0, n)
	for i := 0; i < n; i++ {
		id := ulid.Make()
		ids = append(ids, id)
		require.NoError(t, idx.Upsert(context.Background(), tenant, IndexEntry{
			LoopID:     id,
			FunctionID: uuid.New(),
			Scope:      scope,
			Key:        "k",
			Card:       card,
			UpdatedAt:  time.Now().UTC(),
			ExpiresAt:  expiresAt,
		}))
	}
	return ids
}

func listIDs(t *testing.T, idx Index, tenant domain.Tenant, scope string, now time.Time) map[ulid.ULID]bool {
	t.Helper()
	got, err := idx.List(context.Background(), ListFilter{Tenant: tenant, Scope: scope, Now: now})
	require.NoError(t, err)
	out := map[ulid.ULID]bool{}
	for _, e := range got {
		out[e.LoopID] = true
	}
	return out
}

func TestScopeIndexUpsertSweepsExpiredWhenFull(t *testing.T) {
	ctx := context.Background()
	tenant := domain.NewTenant(uuid.New(), uuid.New())
	// Entries are expired relative to real time, as the sweep uses the wall clock.
	past := time.Now().UTC().Add(-time.Hour)
	future := time.Now().UTC().Add(time.Hour)

	t.Run("item cap", func(t *testing.T) {
		idx, _ := newTestIndex(t)
		expired := fillScopeIndex(t, idx, tenant, "u_1", consts.MaxLoopsPerScope, nil, past)

		fresh := ulid.Make()
		require.NoError(t, idx.Upsert(ctx, tenant, IndexEntry{
			LoopID: fresh, FunctionID: uuid.New(), Scope: "u_1", Key: "new",
			UpdatedAt: time.Now().UTC(), ExpiresAt: future,
		}))

		// Nothing expired remains: a live-only List would hide them anyway, so
		// check with a Now before the expiry to expose any leftovers.
		got := listIDs(t, idx, tenant, "u_1", past.Add(-time.Minute))
		require.Equal(t, map[ulid.ULID]bool{fresh: true}, got)
		for _, id := range expired {
			require.False(t, got[id])
		}
	})

	t.Run("byte cap", func(t *testing.T) {
		idx, _ := newTestIndex(t)
		card := json.RawMessage(`"` + strings.Repeat("x", 600*1024) + `"`)
		// 6 entries fit under the 4MiB cap; a 7th does not.
		expired := fillScopeIndex(t, idx, tenant, "u_1", 6, card, past)

		fresh := ulid.Make()
		require.NoError(t, idx.Upsert(ctx, tenant, IndexEntry{
			LoopID: fresh, FunctionID: uuid.New(), Scope: "u_1", Key: "new",
			Card: card, UpdatedAt: time.Now().UTC(), ExpiresAt: future,
		}))

		got := listIDs(t, idx, tenant, "u_1", past.Add(-time.Minute))
		require.Equal(t, map[ulid.ULID]bool{fresh: true}, got)
		for _, id := range expired {
			require.False(t, got[id])
		}
	})

	t.Run("live entries are kept and index stays full", func(t *testing.T) {
		idx, _ := newTestIndex(t)
		live := fillScopeIndex(t, idx, tenant, "u_1", consts.MaxLoopsPerScope, nil, future)

		err := idx.Upsert(ctx, tenant, IndexEntry{
			LoopID: ulid.Make(), FunctionID: uuid.New(), Scope: "u_1", Key: "new",
			UpdatedAt: time.Now().UTC(), ExpiresAt: future,
		})
		require.ErrorIs(t, err, ErrScopeIndexFull)

		got := listIDs(t, idx, tenant, "u_1", time.Now().UTC())
		require.Len(t, got, len(live))
		for _, id := range live {
			require.True(t, got[id])
		}
	})
}
