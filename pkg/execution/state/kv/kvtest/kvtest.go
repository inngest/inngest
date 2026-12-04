package kvtest

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/state/kv"
	"github.com/stretchr/testify/require"
)

// RunStore runs the kv.Store contract against the store that newStore returns.
func RunStore(t *testing.T, newStore func(t *testing.T) kv.Store) {
	tests := map[string]func(*testing.T, kv.Store){
		"RoundTrip":             storeRoundTrip,
		"MonotonicVersion":      storeMonotonicVersion,
		"CreateOnly":            storeCreateOnly,
		"ExpectedVersion":       storeExpectedVersion,
		"ExpiresAtAndExtend":    storeExpiresAtAndExtend,
		"DeleteExpectedExpiry":  storeDeleteExpectedExpiry,
		"WithExpiresAtPriority": storeWithExpiresAtPriority,
	}
	for name, fn := range tests {
		t.Run(name, func(t *testing.T) {
			fn(t, newStore(t))
		})
	}
}

func newStoreKey() kv.Key {
	return kv.Key{
		Tenant:    domain.NewTenant(uuid.New(), uuid.New()),
		Namespace: "store",
		Key:       "key-1",
	}
}

func storeRoundTrip(t *testing.T, s kv.Store) {
	ctx := context.Background()
	k := newStoreKey()
	val := json.RawMessage(`{"a":1}`)

	_, err := s.Get(ctx, k)
	require.ErrorIs(t, err, kv.ErrNotFound)

	set1, err := s.Set(ctx, kv.Entry{Key: k, Value: val})
	require.NoError(t, err)
	require.Equal(t, k, set1.Key)
	require.Equal(t, val, set1.Value)
	require.Greater(t, set1.Version, int64(0))
	require.True(t, set1.ExpiresAt.IsZero())

	got, err := s.Get(ctx, k)
	require.NoError(t, err)
	require.Equal(t, set1, got)

	set2, err := s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`2`)})
	require.NoError(t, err)
	require.Greater(t, set2.Version, set1.Version)

	require.NoError(t, s.Delete(ctx, k))
	_, err = s.Get(ctx, k)
	require.ErrorIs(t, err, kv.ErrNotFound)
	require.NoError(t, s.Delete(ctx, k))
}

func storeMonotonicVersion(t *testing.T, s kv.Store) {
	ctx := context.Background()
	k := newStoreKey()

	prev := int64(0)
	for range 5 {
		e, err := s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`1`)}, kv.WithExpected(0))
		require.NoError(t, err)
		require.Greater(t, e.Version, prev)
		prev = e.Version

		// bump several times before deleting so recreate does not collide with
		// an earlier version of the key.
		for range 5 {
			e, err = s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`2`)}, kv.WithExpected(prev))
			require.NoError(t, err)
			require.Greater(t, e.Version, prev)
			prev = e.Version
		}
		require.NoError(t, s.Delete(ctx, k, kv.WithExpected(prev)))
		time.Sleep(time.Millisecond)
	}
}

func storeCreateOnly(t *testing.T, s kv.Store) {
	ctx := context.Background()
	k := newStoreKey()

	e, err := s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`1`)}, kv.WithExpected(0))
	require.NoError(t, err)
	require.Greater(t, e.Version, int64(0))

	_, err = s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`2`)}, kv.WithExpected(0))
	require.ErrorIs(t, err, kv.ErrConflict)

	got, err := s.Get(ctx, k)
	require.NoError(t, err)
	require.Equal(t, json.RawMessage(`1`), got.Value)
	require.Equal(t, e.Version, got.Version)
}

func storeExpectedVersion(t *testing.T, s kv.Store) {
	ctx := context.Background()
	k := newStoreKey()

	_, err := s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`1`)}, kv.WithExpected(1))
	require.ErrorIs(t, err, kv.ErrConflict)

	e1, err := s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`1`)})
	require.NoError(t, err)
	e2, err := s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`2`)}, kv.WithExpected(e1.Version))
	require.NoError(t, err)
	require.Greater(t, e2.Version, e1.Version)

	_, err = s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`3`)}, kv.WithExpected(e1.Version))
	require.ErrorIs(t, err, kv.ErrConflict)
}

func storeExpiresAtAndExtend(t *testing.T, s kv.Store) {
	ctx := context.Background()
	k := newStoreKey()
	t1 := time.Now().Add(time.Minute).UTC().Truncate(time.Millisecond)
	t2 := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)

	// missing key returns ErrNotFound and is not created.
	require.ErrorIs(t, s.Extend(ctx, k, t2), kv.ErrNotFound)
	_, err := s.Get(ctx, k)
	require.ErrorIs(t, err, kv.ErrNotFound)

	set1, err := s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`1`)}, kv.WithExpiresAt(t1))
	require.NoError(t, err)
	require.Equal(t, t1, set1.ExpiresAt)

	got, err := s.Get(ctx, k)
	require.NoError(t, err)
	require.Equal(t, set1, got)

	// extending later updates expiry without changing version or value.
	require.NoError(t, s.Extend(ctx, k, t2))
	got, err = s.Get(ctx, k)
	require.NoError(t, err)
	require.Equal(t, set1.Version, got.Version)
	require.Equal(t, json.RawMessage(`1`), got.Value)
	require.Equal(t, t2, got.ExpiresAt)

	// extending earlier or equal is a no-op.
	require.NoError(t, s.Extend(ctx, k, t1))
	require.NoError(t, s.Extend(ctx, k, t2))
	got, err = s.Get(ctx, k)
	require.NoError(t, err)
	require.Equal(t, t2, got.ExpiresAt)

	// compare and set on pre-extend version still succeeds.
	set2, err := s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`2`)}, kv.WithExpected(set1.Version))
	require.NoError(t, err)
	require.True(t, set2.ExpiresAt.IsZero())

	// extending a key with no expiry is a no-op.
	require.NoError(t, s.Extend(ctx, k, t2))
	got, err = s.Get(ctx, k)
	require.NoError(t, err)
	require.True(t, got.ExpiresAt.IsZero())
}

func storeDeleteExpectedExpiry(t *testing.T, s kv.Store) {
	ctx := context.Background()
	k := newStoreKey()
	t1 := time.Now().Add(time.Minute).UTC().Truncate(time.Millisecond)
	t2 := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)

	// missing key has version 0 and zero expiry.
	require.ErrorIs(t, s.Delete(ctx, k, kv.WithExpectedExpiresAt(t1)), kv.ErrConflict)
	require.NoError(t, s.Delete(ctx, k, kv.WithExpectedExpiresAt(time.Time{})))

	e, err := s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`1`)}, kv.WithExpiresAt(t1))
	require.NoError(t, err)

	// extending moves expiry, so deleting with the old expiry conflicts even
	// when the version still matches.
	require.NoError(t, s.Extend(ctx, k, t2))
	require.ErrorIs(t, s.Delete(ctx, k, kv.WithExpected(e.Version), kv.WithExpectedExpiresAt(t1)), kv.ErrConflict)
	require.ErrorIs(t, s.Delete(ctx, k, kv.WithExpected(e.Version), kv.WithExpectedExpiresAt(time.Time{})), kv.ErrConflict)

	// deleting with the matching version and updated expiry succeeds.
	require.NoError(t, s.Delete(ctx, k, kv.WithExpected(e.Version), kv.WithExpectedExpiresAt(t2)))
	_, err = s.Get(ctx, k)
	require.ErrorIs(t, err, kv.ErrNotFound)

	// deleting a key with no expiry checks zero expiry.
	eNoExp, err := s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`2`)})
	require.NoError(t, err)
	require.ErrorIs(t, s.Delete(ctx, k, kv.WithExpected(eNoExp.Version), kv.WithExpectedExpiresAt(t1)), kv.ErrConflict)
	require.NoError(t, s.Delete(ctx, k, kv.WithExpected(eNoExp.Version), kv.WithExpectedExpiresAt(time.Time{})))
}

func storeWithExpiresAtPriority(t *testing.T, s kv.Store) {
	ctx := context.Background()
	k := newStoreKey()
	abs := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Millisecond)

	e, err := s.Set(ctx, kv.Entry{Key: k, Value: json.RawMessage(`1`)}, kv.WithTTL(time.Minute), kv.WithExpiresAt(abs))
	require.NoError(t, err)
	require.Equal(t, abs, e.ExpiresAt)

	got, err := s.Get(ctx, k)
	require.NoError(t, err)
	require.Equal(t, abs, got.ExpiresAt)
}
