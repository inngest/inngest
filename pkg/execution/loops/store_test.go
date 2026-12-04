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

func newStore(t testing.TB, opts ...StoreOpt) (Store, *miniredis.Miniredis) {
	t.Helper()
	r := miniredis.RunT(t)
	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{r.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	t.Cleanup(rc.Close)
	return NewStore(kvredis.New(rc, ""), opts...), r
}

// requireTTL checks that the kv entry at key expires want from now.
func requireTTL(t *testing.T, r *miniredis.Miniredis, key string, want time.Duration) {
	t.Helper()
	require.InDelta(t, want.Seconds(), r.TTL(key).Seconds(), 5)
}

func testID() ID {
	return ID{
		Tenant:     domain.NewTenant(uuid.New(), uuid.New()),
		FunctionID: uuid.New(),
		Key:        "app-1",
	}
}

func TestInstanceID(t *testing.T) {
	id := testID()
	require.Equal(t, id.InstanceID(), id.InstanceID())

	other := id
	other.Key = "app-2"
	require.NotEqual(t, id.InstanceID(), other.InstanceID())

	fn := id
	fn.FunctionID = uuid.New()
	require.NotEqual(t, id.InstanceID(), fn.InstanceID())

	k := id.kvKey()
	require.NoError(t, k.Validate())
	require.Equal(t, Namespace, k.Namespace)
	require.Len(t, k.Key, 32)
}

func TestOpenCreatesOnce(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t)
	id := testID()

	snap, err := s.Open(ctx, id)
	require.NoError(t, err)
	require.Equal(t, id, snap.ID)
	require.NotEqual(t, ulid.ULID{}, snap.LoopID)
	require.Nil(t, snap.State)
	require.Nil(t, snap.LastRunID)
	require.Equal(t, int64(0), snap.Counter)
	require.WithinDuration(t, time.Now(), snap.UpdatedAt, time.Minute)
	require.WithinDuration(t, time.Now().Add(OpenTTL), snap.ExpiresAt, time.Minute)
	requireTTL(t, r, id.kvKey().String(), OpenTTL+ExpiredTTL)
	loopID := snap.LoopID

	// a second open keeps the first loop id.
	again, err := s.Open(ctx, id)
	require.NoError(t, err)
	require.Equal(t, snap, again)

	// a commit preserves the loop id.
	run := ulid.Make()
	committed, err := s.Commit(ctx, Commit{
		ID:      id,
		RunID:   run,
		LoopID:  snap.LoopID,
		Counter: snap.Counter,
		State:   json.RawMessage(`{"n":1}`),
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), committed.Counter)
	require.Equal(t, loopID, committed.LoopID)

	// a commit with a mismatched loop id conflicts.
	_, err = s.Commit(ctx, Commit{
		ID:      id,
		RunID:   ulid.Make(),
		LoopID:  ulid.Make(),
		Counter: committed.Counter,
		State:   json.RawMessage(`{"n":99}`),
	})
	require.ErrorIs(t, err, ErrConflict)

	// a commit with unchanged state preserves the loop id.
	committed, err = s.Commit(ctx, Commit{
		ID:      id,
		RunID:   ulid.Make(),
		Counter: committed.Counter,
	})
	require.NoError(t, err)
	require.Equal(t, loopID, committed.LoopID)

	// a commit without a loop id preserves it from the record as well.
	committed, err = s.Commit(ctx, Commit{
		ID:      id,
		RunID:   ulid.Make(),
		Counter: committed.Counter,
		State:   json.RawMessage(`{"n":2}`),
	})
	require.NoError(t, err)
	require.Equal(t, loopID, committed.LoopID)
	require.JSONEq(t, `{"n":2}`, string(committed.State))

	// open on an existing instance returns it unchanged.
	again, err = s.Open(ctx, id)
	require.NoError(t, err)
	require.Equal(t, committed, again)

	// an end with a mismatched loop id conflicts.
	wrongEnd := committed
	wrongEnd.LoopID = ulid.Make()
	require.ErrorIs(t, s.End(ctx, wrongEnd), ErrConflict)

	// an end and a new open gives a new loop id.
	require.NoError(t, s.End(ctx, committed))
	fresh, err := s.Open(ctx, id)
	require.NoError(t, err)
	require.NotEqual(t, ulid.ULID{}, fresh.LoopID)
	require.NotEqual(t, loopID, fresh.LoopID)
	require.Equal(t, int64(0), fresh.Counter)
}

func TestOpenUsesTenantTTL(t *testing.T) {
	ctx := context.Background()
	id := testID()
	other := id
	other.Tenant = domain.NewTenant(id.Tenant.AccountID(), uuid.New())
	defaultID := testID()
	negativeID := testID()
	ttls := map[domain.Tenant]time.Duration{
		id.Tenant:         4 * time.Hour,
		other.Tenant:      48 * time.Hour,
		negativeID.Tenant: -time.Second,
	}
	s, r := newStore(t, WithOpenTTL(func(_ context.Context, tenant domain.Tenant) time.Duration {
		return ttls[tenant]
	}))

	for _, tt := range []struct {
		id  ID
		ttl time.Duration
	}{
		{id: id, ttl: 4 * time.Hour},
		{id: other, ttl: 48 * time.Hour},
		{id: defaultID, ttl: OpenTTL},
		{id: negativeID, ttl: OpenTTL},
	} {
		snap, err := s.Open(ctx, tt.id)
		require.NoError(t, err)
		require.Equal(t, tt.ttl, snap.ExpiresAt.Sub(snap.UpdatedAt))
		requireTTL(t, r, tt.id.kvKey().String(), tt.ttl+ExpiredTTL)
	}

	current, err := s.Load(ctx, id)
	require.NoError(t, err)
	ttls[id.Tenant] = time.Hour
	loaded, err := s.Open(ctx, id)
	require.NoError(t, err)
	require.Equal(t, current, loaded)

	require.NoError(t, s.End(ctx, current))
	fresh, err := s.Open(ctx, id)
	require.NoError(t, err)
	require.NotEqual(t, current.LoopID, fresh.LoopID)
	require.Equal(t, time.Hour, fresh.ExpiresAt.Sub(fresh.UpdatedAt))
}

func TestLoadMissing(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	id := testID()

	_, err := s.Load(ctx, id)
	require.ErrorIs(t, err, ErrNotFound)

	snap, err := s.Open(ctx, id)
	require.NoError(t, err)
	loaded, err := s.Load(ctx, id)
	require.NoError(t, err)
	require.Equal(t, snap, loaded)

	require.NoError(t, s.End(ctx, snap))
	_, err = s.Load(ctx, id)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestCommit(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	id := testID()

	snap, err := s.Open(ctx, id)
	require.NoError(t, err)

	run1 := ulid.Make()
	c1, err := s.Commit(ctx, Commit{
		ID:      id,
		RunID:   run1,
		Counter: snap.Counter,
		State:   json.RawMessage(`{"n":1}`),
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), c1.Counter)
	require.JSONEq(t, `{"n":1}`, string(c1.State))
	require.NotNil(t, c1.LastRunID)
	require.Equal(t, run1, *c1.LastRunID)
	require.WithinDuration(t, time.Now(), c1.UpdatedAt, time.Minute)
	require.False(t, c1.UpdatedAt.Before(snap.UpdatedAt))

	loaded, err := s.Load(ctx, id)
	require.NoError(t, err)
	require.Equal(t, c1, loaded)

	// an unchanged commit bumps the counter and keeps the state.
	run2 := ulid.Make()
	c2, err := s.Commit(ctx, Commit{
		ID:      id,
		RunID:   run2,
		Counter: c1.Counter,
	})
	require.NoError(t, err)
	require.Equal(t, int64(2), c2.Counter)
	require.JSONEq(t, `{"n":1}`, string(c2.State))
	require.Equal(t, run2, *c2.LastRunID)

	loaded, err = s.Load(ctx, id)
	require.NoError(t, err)
	require.Equal(t, c2, loaded)
}

func TestCommitSameRunRetry(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	id := testID()

	snap, err := s.Open(ctx, id)
	require.NoError(t, err)

	run := ulid.Make()
	c := Commit{
		ID:      id,
		RunID:   run,
		Counter: snap.Counter,
		State:   json.RawMessage(`{"n":1}`),
	}
	first, err := s.Commit(ctx, c)
	require.NoError(t, err)

	second, err := s.Commit(ctx, c)
	require.NoError(t, err)
	require.Equal(t, first, second)

	// the retry of an unchanged commit is also a no-op.
	c.State = nil
	third, err := s.Commit(ctx, c)
	require.NoError(t, err)
	require.Equal(t, first, third)

	// a retry after another run committed is a conflict.
	other := ulid.Make()
	_, err = s.Commit(ctx, Commit{
		ID:      id,
		RunID:   other,
		Counter: first.Counter,
		State:   json.RawMessage(`{"n":2}`),
	})
	require.NoError(t, err)
	_, err = s.Commit(ctx, c)
	require.ErrorIs(t, err, ErrConflict)
}

func TestCommitStaleCounter(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	id := testID()

	snap, err := s.Open(ctx, id)
	require.NoError(t, err)

	_, err = s.Commit(ctx, Commit{
		ID:      id,
		RunID:   ulid.Make(),
		Counter: snap.Counter + 1,
		State:   json.RawMessage(`{"n":1}`),
	})
	require.ErrorIs(t, err, ErrConflict)

	_, err = s.Commit(ctx, Commit{
		ID:      id,
		RunID:   ulid.Make(),
		Counter: snap.Counter + 1,
	})
	require.ErrorIs(t, err, ErrConflict)

	loaded, err := s.Load(ctx, id)
	require.NoError(t, err)
	require.Equal(t, snap, loaded)

	// a commit to an ended instance is a conflict, not a create.
	require.NoError(t, s.End(ctx, snap))
	_, err = s.Commit(ctx, Commit{
		ID:      id,
		RunID:   ulid.Make(),
		Counter: snap.Counter,
		State:   json.RawMessage(`{"n":1}`),
	})
	require.ErrorIs(t, err, ErrConflict)
	_, err = s.Load(ctx, id)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestEndStaleCounter(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	id := testID()

	snap, err := s.Open(ctx, id)
	require.NoError(t, err)

	committed, err := s.Commit(ctx, Commit{
		ID:      id,
		RunID:   ulid.Make(),
		Counter: snap.Counter,
		State:   json.RawMessage(`{"n":1}`),
	})
	require.NoError(t, err)

	require.ErrorIs(t, s.End(ctx, snap), ErrConflict)
	_, err = s.Load(ctx, id)
	require.NoError(t, err)

	require.NoError(t, s.End(ctx, committed))
	_, err = s.Load(ctx, id)
	require.ErrorIs(t, err, ErrNotFound)

	// ending twice reports the record as gone.
	require.ErrorIs(t, s.End(ctx, committed), ErrNotFound)
}

func TestEndMissing(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	id := testID()

	require.ErrorIs(t, s.End(ctx, Snapshot{
		ID:      id,
		Counter: 0,
	}), ErrNotFound)
	require.ErrorIs(t, s.End(ctx, Snapshot{
		ID:      id,
		Counter: 3,
	}), ErrNotFound)
}

func TestCommitTTL(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t)
	id := testID()
	key := id.kvKey().String()

	snap, err := s.Open(ctx, id)
	require.NoError(t, err)
	requireTTL(t, r, key, OpenTTL+ExpiredTTL)

	expires := time.Now().Add(time.Hour)
	c1, err := s.Commit(ctx, Commit{
		ID:        id,
		RunID:     ulid.Make(),
		Counter:   snap.Counter,
		State:     json.RawMessage(`{"n":1}`),
		ExpiresAt: expires,
	})
	require.NoError(t, err)
	require.True(t, expires.Equal(c1.ExpiresAt))
	requireTTL(t, r, key, time.Hour+ExpiredTTL)
	require.False(t, c1.IsExpired(time.Now()))
	require.True(t, c1.IsExpired(expires))
	require.True(t, c1.IsExpired(expires.Add(time.Second)))

	// a commit without an expiry stores zero and never expires.
	c2, err := s.Commit(ctx, Commit{
		ID:      id,
		RunID:   ulid.Make(),
		Counter: c1.Counter,
	})
	require.NoError(t, err)
	require.True(t, c2.ExpiresAt.IsZero())
	require.Zero(t, r.TTL(key))
	require.False(t, c2.IsExpired(time.Now().Add(365*24*time.Hour)))

	// an expired record stays in the store until ExpiredTTL after its
	// expiry.
	c3, err := s.Commit(ctx, Commit{
		ID:        id,
		RunID:     ulid.Make(),
		Counter:   c2.Counter,
		ExpiresAt: time.Now().Add(time.Minute),
	})
	require.NoError(t, err)
	require.Equal(t, int64(3), c3.Counter)
	r.FastForward(2 * time.Minute)
	loaded, err := s.Load(ctx, id)
	require.NoError(t, err)
	require.Equal(t, c3, loaded)
	require.True(t, loaded.IsExpired(time.Now().Add(2*time.Minute)))
	r.FastForward(ExpiredTTL)
	_, err = s.Load(ctx, id)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestExpire(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	id := testID()

	snap, err := s.Open(ctx, id)
	require.NoError(t, err)

	// a record that is not expired yet stays.
	require.ErrorIs(t, s.Expire(ctx, snap, time.Now()), ErrConflict)
	_, err = s.Load(ctx, id)
	require.NoError(t, err)

	// Expire fails with ErrConflict if a Touch extended ExpiresAt.
	touchedAt := time.Now().Add(2 * OpenTTL)
	require.NoError(t, s.Touch(ctx, id, touchedAt))
	require.ErrorIs(t, s.Expire(ctx, snap, time.Now().Add(OpenTTL+time.Minute)), ErrConflict)

	loaded, err := s.Load(ctx, id)
	require.NoError(t, err)
	require.True(t, touchedAt.Equal(loaded.ExpiresAt))

	// Expire fails with ErrConflict if loop id or counter doesn't match.
	wrongLoopID := loaded
	wrongLoopID.LoopID = ulid.Make()
	expired := touchedAt.Add(time.Minute)
	require.ErrorIs(t, s.Expire(ctx, wrongLoopID, expired), ErrConflict)

	wrongCounter := loaded
	wrongCounter.Counter++
	require.ErrorIs(t, s.Expire(ctx, wrongCounter, expired), ErrConflict)

	// a record with no expiry never expires.
	noExpiry := loaded
	noExpiry.ExpiresAt = time.Time{}
	require.ErrorIs(t, s.Expire(ctx, noExpiry, expired), ErrConflict)

	// Expire succeeds when loop id, counter, and ExpiresAt all match.
	require.NoError(t, s.Expire(ctx, loaded, expired))
	_, err = s.Load(ctx, id)
	require.ErrorIs(t, err, ErrNotFound)

	// expiring a missing record returns ErrNotFound.
	require.ErrorIs(t, s.Expire(ctx, loaded, expired), ErrNotFound)
}

func TestTouch(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t)
	id := testID()
	key := id.kvKey().String()

	snap, err := s.Open(ctx, id)
	require.NoError(t, err)
	run := ulid.Make()
	committed, err := s.Commit(ctx, Commit{
		ID:        id,
		RunID:     run,
		LoopID:    snap.LoopID,
		Counter:   snap.Counter,
		State:     json.RawMessage(`{"n":1}`),
		ExpiresAt: time.Now().Add(time.Minute),
	})
	require.NoError(t, err)

	// a touch moves the stored expiry and leaves the counter and state as they are.
	expires := time.Now().Add(time.Hour)
	require.NoError(t, s.Touch(ctx, id, expires))
	requireTTL(t, r, key, time.Hour+ExpiredTTL)
	loaded, err := s.Load(ctx, id)
	require.NoError(t, err)
	require.True(t, expires.Equal(loaded.ExpiresAt))
	require.Equal(t, committed.Counter, loaded.Counter)
	require.Equal(t, committed.State, loaded.State)
	require.Equal(t, committed.UpdatedAt, loaded.UpdatedAt)

	// an earlier expiry changes nothing.
	require.NoError(t, s.Touch(ctx, id, time.Now().Add(time.Minute)))
	loaded, err = s.Load(ctx, id)
	require.NoError(t, err)
	require.True(t, expires.Equal(loaded.ExpiresAt))

	// a commit on the counter from before the touch is the next commit.
	next, err := s.Commit(ctx, Commit{
		ID:      id,
		RunID:   ulid.Make(),
		Counter: committed.Counter,
	})
	require.NoError(t, err)
	require.Equal(t, committed.Counter+1, next.Counter)

	// a touch on a record with no expiry leaves it as no expiry.
	require.NoError(t, s.Touch(ctx, id, expires))
	loaded, err = s.Load(ctx, id)
	require.NoError(t, err)
	require.True(t, loaded.ExpiresAt.IsZero())

	// a touch on a record that is gone does not create it.
	require.NoError(t, s.End(ctx, next))
	require.ErrorIs(t, s.Touch(ctx, id, expires), ErrNotFound)
	_, err = s.Load(ctx, id)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestTouchOpened(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t)
	id := testID()
	key := id.kvKey().String()

	// a record with no commit stays at counter 0 with its null state.
	snap, err := s.Open(ctx, id)
	require.NoError(t, err)
	expires := time.Now().Add(2 * OpenTTL)
	require.NoError(t, s.Touch(ctx, id, expires))
	requireTTL(t, r, key, 2*OpenTTL+ExpiredTTL)

	loaded, err := s.Load(ctx, id)
	require.NoError(t, err)
	require.Equal(t, snap.Counter, loaded.Counter)
	require.Equal(t, snap.LoopID, loaded.LoopID)
	require.Nil(t, loaded.State)
	require.True(t, expires.Equal(loaded.ExpiresAt))
}

func TestExpiresAt(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	id := testID()

	snap, err := s.Open(ctx, id)
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(OpenTTL), snap.ExpiresAt, time.Minute)
	loaded, err := s.Load(ctx, id)
	require.NoError(t, err)
	require.Equal(t, snap, loaded)

	// a commit stores the commit's expiry.
	expires := time.Now().Add(time.Hour)
	c1, err := s.Commit(ctx, Commit{
		ID:        id,
		RunID:     ulid.Make(),
		Counter:   snap.Counter,
		State:     json.RawMessage(`{"n":1}`),
		ExpiresAt: expires,
	})
	require.NoError(t, err)
	require.True(t, expires.Equal(c1.ExpiresAt))
	loaded, err = s.Load(ctx, id)
	require.NoError(t, err)
	require.Equal(t, c1, loaded)

	// a touch updates the stored expiry in utc.
	touched := time.Now().Add(2 * time.Hour)
	require.NoError(t, s.Touch(ctx, id, touched))
	loaded, err = s.Load(ctx, id)
	require.NoError(t, err)
	require.True(t, touched.Equal(loaded.ExpiresAt))
	require.Equal(t, time.UTC, loaded.ExpiresAt.Location())
	require.Equal(t, c1.Counter, loaded.Counter)

	// a commit with no expiry stores zero.
	c2, err := s.Commit(ctx, Commit{
		ID:      id,
		RunID:   ulid.Make(),
		Counter: c1.Counter,
	})
	require.NoError(t, err)
	require.True(t, c2.ExpiresAt.IsZero())
	loaded, err = s.Load(ctx, id)
	require.NoError(t, err)
	require.Equal(t, c2, loaded)

	// an expiry in another location is stored in utc.
	local := time.Now().In(time.FixedZone("x", 3*60*60)).Add(time.Hour)
	c3, err := s.Commit(ctx, Commit{
		ID:        id,
		RunID:     ulid.Make(),
		Counter:   c2.Counter,
		ExpiresAt: local,
	})
	require.NoError(t, err)
	require.True(t, local.Equal(c3.ExpiresAt))
	require.Equal(t, time.UTC, c3.ExpiresAt.Location())
	loaded, err = s.Load(ctx, id)
	require.NoError(t, err)
	require.Equal(t, c3, loaded)
}

func TestKVIsolation(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	id := testID()

	_, err := s.Open(ctx, id)
	require.NoError(t, err)

	other := id
	other.Key = "app-2"
	_, err = s.Load(ctx, other)
	require.ErrorIs(t, err, ErrNotFound)

	require.NotEqual(t, id.kvKey(), other.kvKey())
}

func TestEvaluateKey(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		expr string
		evt  map[string]any
		want string
		err  error
	}{
		{
			name: "string",
			expr: "event.data.id",
			evt:  map[string]any{"data": map[string]any{"id": "user-1"}},
			want: "user-1",
		},
		{
			name: "number prints with %v",
			expr: "event.data.id",
			evt:  map[string]any{"data": map[string]any{"id": 42}},
			want: "42",
		},
		{
			name: "missing field",
			expr: "event.data.id",
			evt:  map[string]any{"data": map[string]any{}},
			err:  ErrNoKey,
		},
		{
			name: "null field",
			expr: "event.data.id",
			evt:  map[string]any{"data": map[string]any{"id": nil}},
			err:  ErrNoKey,
		},
		{
			name: "empty string",
			expr: "event.data.id",
			evt:  map[string]any{"data": map[string]any{"id": ""}},
			err:  ErrNoKey,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := EvaluateKey(ctx, tt.expr, tt.evt)
			if tt.err != nil {
				require.ErrorIs(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestNewLoopEvents(t *testing.T) {
	loopID := ulid.Make()
	tick := NewTickEvent("user-1", loopID)
	require.Equal(t, EventTick, tick.Name)
	require.Equal(t, map[string]any{
		"key":     "user-1",
		"loop_id": loopID.String(),
	}, tick.Data)
	_, err := ulid.Parse(tick.ID)
	require.NoError(t, err)
	require.WithinDuration(t, time.Now(), time.UnixMilli(tick.Timestamp), 5*time.Second)
	require.True(t, tick.IsInternal())

	wake := NewWakeEvent("user-1", "wake-1", loopID)
	require.Equal(t, EventWake, wake.Name)
	require.Equal(t, map[string]any{
		"key":     "user-1",
		"id":      "wake-1",
		"loop_id": loopID.String(),
	}, wake.Data)
	_, err = ulid.Parse(wake.ID)
	require.NoError(t, err)
	require.NotEqual(t, tick.ID, wake.ID)
	require.WithinDuration(t, time.Now(), time.UnixMilli(wake.Timestamp), 5*time.Second)
	require.True(t, wake.IsInternal())

	// two events for the same key have different ids.
	require.NotEqual(t, tick.ID, NewTickEvent("user-1", loopID).ID)
	require.NotEqual(t, wake.ID, NewWakeEvent("user-1", "wake-1", loopID).ID)
}

func TestInputFromEvent(t *testing.T) {
	ctx := context.Background()
	loop := inngest.Loop{
		Kind: "loop",
		Key:  "event.data.id",
	}
	loopID := ulid.Make()
	// stored is a wake event the way run state returns it, decoded from
	// JSON.
	raw, err := json.Marshal(NewWakeEvent("user-1", "wake-1", loopID))
	require.NoError(t, err)
	stored := map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &stored))
	tests := []struct {
		name    string
		evt     map[string]any
		want    Input
		wantErr error
		wantMsg string
	}{
		{
			name: "trigger uses the key expression",
			evt: map[string]any{
				"name": "app/user.created",
				"data": map[string]any{"id": "user-1"},
			},
			want: Input{
				Kind: InputEvent,
				Key:  "user-1",
			},
		},
		{
			name: "trigger without the key field",
			evt: map[string]any{
				"name": "app/user.created",
				"data": map[string]any{},
			},
			wantErr: ErrNoKey,
		},
		{
			name: "tick reads the key and the loop id from data",
			evt:  NewTickEvent("user-1", loopID).Map(),
			want: Input{
				Kind:   InputTick,
				Key:    "user-1",
				LoopID: loopID,
			},
		},
		{
			name: "wake reads the key, the id, and the loop id from data",
			evt:  NewWakeEvent("user-1", "wake-1", loopID).Map(),
			want: Input{
				Kind:   InputWake,
				Key:    "user-1",
				ID:     "wake-1",
				LoopID: loopID,
			},
		},
		{
			name: "wake event read back from run state",
			evt:  stored,
			want: Input{
				Kind:   InputWake,
				Key:    "user-1",
				ID:     "wake-1",
				LoopID: loopID,
			},
		},
		{
			name: "tick without a loop id has a zero loop id",
			evt: map[string]any{
				"name": EventTick,
				"data": map[string]any{"key": "user-1"},
			},
			want: Input{
				Kind: InputTick,
				Key:  "user-1",
			},
		},
		{
			name: "tick with an invalid loop id has a zero loop id",
			evt: map[string]any{
				"name": EventTick,
				"data": map[string]any{
					"key":     "user-1",
					"loop_id": "not-a-loop-id",
				},
			},
			want: Input{
				Kind: InputTick,
				Key:  "user-1",
			},
		},
		{
			name: "tick without a key",
			evt: map[string]any{
				"name": EventTick,
				"data": map[string]any{"id": "user-1"},
			},
			wantMsg: "has no key",
		},
		{
			name: "wake without an id",
			evt: map[string]any{
				"name": EventWake,
				"data": map[string]any{"key": "user-1"},
			},
			wantMsg: "has no wake id",
		},
		{
			name: "inbox reads the key, the inbox id, and the loop id from data",
			evt:  NewInboxEvent("user-1", "orders", loopID).Map(),
			want: Input{
				Kind:   InputSubscription,
				Key:    "user-1",
				ID:     "orders",
				LoopID: loopID,
			},
		},
		{
			name: "inbox without an id",
			evt: map[string]any{
				"name": EventInbox,
				"data": map[string]any{"key": "user-1"},
			},
			wantMsg: "has no inbox id",
		},
		{
			name: "expired reads the key, the inbox id, and the loop id from data",
			evt:  NewExpiredEvent("user-1", "orders", loopID).Map(),
			want: Input{
				Kind:   InputExpired,
				Key:    "user-1",
				ID:     "orders",
				LoopID: loopID,
			},
		},
		{
			name: "expired without an id",
			evt: map[string]any{
				"name": EventExpired,
				"data": map[string]any{"key": "user-1"},
			},
			wantMsg: "has no inbox id",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := InputFromEvent(ctx, loop, tt.evt)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			if tt.wantMsg != "" {
				require.ErrorContains(t, err, tt.wantMsg)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
