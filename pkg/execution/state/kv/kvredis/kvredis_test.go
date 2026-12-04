package kvredis

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/state/kv"
	"github.com/inngest/inngest/pkg/execution/state/kv/kvtest"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

func newStore(t testing.TB, prefix string) (*Store, *miniredis.Miniredis) {
	t.Helper()
	r := miniredis.RunT(t)
	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{r.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	t.Cleanup(rc.Close)
	return New(rc, prefix), r
}

func testKey() kv.Key {
	return kv.Key{
		Tenant:    domain.NewTenant(uuid.New(), uuid.New()),
		Namespace: "steps",
		Key:       "step-1",
	}
}

func TestStoreContract(t *testing.T) {
	kvtest.RunStore(t, func(t *testing.T) kv.Store {
		s, _ := newStore(t, "kv:")
		return s
	})
}

func TestStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, "kv:")
	key := testKey()
	value := json.RawMessage(`{"a":1}`)

	_, err := s.Get(ctx, key)
	require.ErrorIs(t, err, kv.ErrNotFound)

	out, err := s.Set(ctx, kv.Entry{Key: key, Value: value})
	require.NoError(t, err)
	require.Equal(t, key, out.Key)
	require.Equal(t, value, out.Value)
	require.Greater(t, out.Version, int64(0))
	require.True(t, out.ExpiresAt.IsZero())

	raw := r.HGet("kv:"+key.String(), fieldData)
	require.Equal(t, string(value), raw)
	require.Equal(t, strconv.FormatInt(out.Version, 10), r.HGet("kv:"+key.String(), fieldVersion))

	got, err := s.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, key, got.Key)
	require.Equal(t, value, got.Value)
	require.Equal(t, out.Version, got.Version)
	require.True(t, got.ExpiresAt.IsZero())

	out2, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`2`)})
	require.NoError(t, err)
	require.Equal(t, out.Version+1, out2.Version)

	require.NoError(t, s.Delete(ctx, key))
	_, err = s.Get(ctx, key)
	require.ErrorIs(t, err, kv.ErrNotFound)

	// deleting a missing key is fine.
	require.NoError(t, s.Delete(ctx, key))

	// recreating after delete gets a strictly higher version than before.
	out3, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`3`)})
	require.NoError(t, err)
	require.Greater(t, out3.Version, out2.Version)
}

func TestStoreMonotonicAcrossWorkersAndClockSkew(t *testing.T) {
	ctx := context.Background()
	w1, r := newStore(t, "kv:")
	rc2, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{r.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	t.Cleanup(rc2.Close)
	w2 := New(rc2, "kv:")

	now := time.Now().UTC().Truncate(time.Millisecond)
	r.SetTime(now)
	key := testKey()
	rk := w1.redisKey(key)

	e1, err := w1.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`1`)})
	require.NoError(t, err)
	prev := e1.Version
	for range 10 {
		e, err := w1.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`2`)}, kv.WithExpected(prev))
		require.NoError(t, err)
		prev = e.Version
	}

	// another worker deletes the key; only the version tombstone remains with a bounded TTL.
	require.NoError(t, w2.Delete(ctx, key, kv.WithExpected(prev)))
	require.Equal(t, tombstoneTTL, r.TTL(rk))
	require.Empty(t, r.HGet(rk, fieldData))
	require.Equal(t, strconv.FormatInt(prev, 10), r.HGet(rk, fieldVersion))

	// tombstoned key behaves as missing for Get, Extend, and CAS checks.
	_, err = w2.Get(ctx, key)
	require.ErrorIs(t, err, kv.ErrNotFound)
	require.ErrorIs(t, w2.Extend(ctx, key, now.Add(time.Hour)), kv.ErrNotFound)
	_, err = w1.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`stale`)}, kv.WithExpected(prev))
	require.ErrorIs(t, err, kv.ErrConflict)
	require.ErrorIs(t, w1.Delete(ctx, key, kv.WithExpected(prev)), kv.ErrConflict)

	// even if redis time steps backwards before recreate, the version advances past the tombstone.
	r.SetTime(now.Add(-time.Minute))
	e2, err := w2.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`3`)}, kv.WithExpected(0))
	require.NoError(t, err)
	require.Greater(t, e2.Version, prev)
	require.Zero(t, r.TTL(rk))

	// writing with an already-past expiry still advances the tombstoned version.
	ePast, err := w1.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`4`)}, kv.WithExpiresAt(now.Add(-2*time.Minute)))
	require.NoError(t, err)
	require.Greater(t, ePast.Version, e2.Version)
	_, err = w2.Get(ctx, key)
	require.ErrorIs(t, err, kv.ErrNotFound)
	e3, err := w2.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`5`)}, kv.WithExpected(0))
	require.NoError(t, err)
	require.Greater(t, e3.Version, ePast.Version)

	// tombstone self-cleans after tombstoneTTL and a later recreate still moves forward.
	require.NoError(t, w1.Delete(ctx, key, kv.WithExpected(e3.Version)))
	r.SetTime(now.Add(tombstoneTTL + time.Second))
	r.FastForward(tombstoneTTL + time.Second)
	require.False(t, r.Exists(rk))
	e4, err := w2.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`6`)}, kv.WithExpected(0))
	require.NoError(t, err)
	require.Greater(t, e4.Version, e3.Version)
}

func TestStoreEmptyValue(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, "")
	key := testKey()

	set, err := s.Set(ctx, kv.Entry{Key: key})
	require.NoError(t, err)
	require.Greater(t, set.Version, int64(0))

	got, err := s.Get(ctx, key)
	require.NoError(t, err)
	require.Empty(t, got.Value)
	require.Equal(t, set.Version, got.Version)
}

func TestStoreCreateOnly(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, "")
	key := testKey()

	out, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`1`)}, kv.WithExpected(0))
	require.NoError(t, err)
	require.Greater(t, out.Version, int64(0))

	_, err = s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`2`)}, kv.WithExpected(0))
	require.ErrorIs(t, err, kv.ErrConflict)

	got, err := s.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, json.RawMessage(`1`), got.Value)
	require.Equal(t, out.Version, got.Version)
}

func TestStoreExpectedVersion(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, "")
	key := testKey()

	// a missing key is at version 0, so expecting anything else conflicts.
	_, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`1`)}, kv.WithExpected(1))
	require.ErrorIs(t, err, kv.ErrConflict)

	out1, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`1`)})
	require.NoError(t, err)
	require.Greater(t, out1.Version, int64(0))

	out2, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`2`)}, kv.WithExpected(out1.Version))
	require.NoError(t, err)
	require.Equal(t, out1.Version+1, out2.Version)

	_, err = s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`3`)}, kv.WithExpected(out1.Version))
	require.ErrorIs(t, err, kv.ErrConflict)

	got, err := s.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, json.RawMessage(`2`), got.Value)
	require.Equal(t, out2.Version, got.Version)
}

func TestStoreTTL(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, "")
	now := time.Now().UTC().Truncate(time.Millisecond)
	r.SetTime(now)
	key := testKey()

	set, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`1`)}, kv.WithTTL(time.Minute))
	require.NoError(t, err)
	require.Equal(t, time.Minute, r.TTL(key.String()))
	require.Equal(t, now.Add(time.Minute), set.ExpiresAt)
	require.Equal(t, strconv.FormatInt(set.ExpiresAt.UnixMilli(), 10), r.HGet(key.String(), fieldExpiresAt))

	r.FastForward(30 * time.Second)
	got, err := s.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, set.ExpiresAt, got.ExpiresAt)

	r.FastForward(31 * time.Second)
	_, err = s.Get(ctx, key)
	require.ErrorIs(t, err, kv.ErrNotFound)

	// a set without a ttl removes an earlier ttl.
	_, err = s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`1`)}, kv.WithTTL(time.Minute))
	require.NoError(t, err)
	persisted, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`2`)})
	require.NoError(t, err)
	require.True(t, persisted.ExpiresAt.IsZero())
	require.Zero(t, r.TTL(key.String()))
	r.FastForward(2 * time.Minute)
	got, err = s.Get(ctx, key)
	require.NoError(t, err)
	require.True(t, got.ExpiresAt.IsZero())
}

func TestStoreExtend(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, "")
	key := testKey()

	t1 := time.Now().Add(time.Minute).UTC().Truncate(time.Millisecond)
	t2 := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)

	// a missing key is not created.
	require.ErrorIs(t, s.Extend(ctx, key, t2), kv.ErrNotFound)
	require.False(t, r.Exists(key.String()))

	set, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`1`)}, kv.WithExpiresAt(t1))
	require.NoError(t, err)
	require.Equal(t, t1, set.ExpiresAt)

	// a later expiry replaces the one the key has.  the value and the
	// version stay the same.
	require.NoError(t, s.Extend(ctx, key, t2))
	require.InDelta(t, time.Hour.Seconds(), r.TTL(key.String()).Seconds(), 5)
	got, err := s.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, set.Version, got.Version)
	require.Equal(t, json.RawMessage(`1`), got.Value)
	require.Equal(t, t2, got.ExpiresAt)

	// an earlier expiry changes nothing.
	require.NoError(t, s.Extend(ctx, key, t1))
	got, err = s.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, t2, got.ExpiresAt)

	// the key lives past the expiry it had before the extend.
	r.FastForward(2 * time.Minute)
	_, err = s.Get(ctx, key)
	require.NoError(t, err)

	// a compare and set on the version from before the extend still
	// applies.
	_, err = s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`2`)}, kv.WithExpected(set.Version))
	require.NoError(t, err)

	// a key without an expiry keeps none.
	require.Zero(t, r.TTL(key.String()))
	require.NoError(t, s.Extend(ctx, key, t2))
	require.Zero(t, r.TTL(key.String()))

	bad := key
	bad.Namespace = "a/b"
	require.ErrorIs(t, s.Extend(ctx, bad, t2), kv.ErrInvalidNamespace)
}

func TestStoreConditionalDelete(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, "")
	key := testKey()

	// a missing key is at version 0.
	require.ErrorIs(t, s.Delete(ctx, key, kv.WithExpected(1)), kv.ErrConflict)
	require.NoError(t, s.Delete(ctx, key, kv.WithExpected(0)))

	e1, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`1`)})
	require.NoError(t, err)
	e2, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`2`)})
	require.NoError(t, err)

	require.ErrorIs(t, s.Delete(ctx, key, kv.WithExpected(e1.Version)), kv.ErrConflict)
	_, err = s.Get(ctx, key)
	require.NoError(t, err)

	require.NoError(t, s.Delete(ctx, key, kv.WithExpected(e2.Version)))
	_, err = s.Get(ctx, key)
	require.ErrorIs(t, err, kv.ErrNotFound)
}

func TestStoreValidatesBeforeRedis(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, "")
	bad := kv.Key{
		Tenant:    domain.NewTenant(uuid.New(), uuid.New()),
		Namespace: "a/b",
		Key:       "k",
	}

	_, err := s.Get(ctx, bad)
	require.ErrorIs(t, err, kv.ErrInvalidNamespace)
	_, err = s.Set(ctx, kv.Entry{Key: bad, Value: json.RawMessage(`1`)})
	require.ErrorIs(t, err, kv.ErrInvalidNamespace)
	require.ErrorIs(t, s.Delete(ctx, bad), kv.ErrInvalidNamespace)

	require.Empty(t, r.Keys())
}

func TestRedisKeyAllocs(t *testing.T) {
	s := &Store{prefix: "kv:"}
	key := testKey()
	require.Equal(t, "kv:"+key.String(), s.redisKey(key))
	require.Equal(t, 1.0, testing.AllocsPerRun(100, func() {
		_ = s.redisKey(key)
	}))
}

func BenchmarkStoreGet(b *testing.B) {
	ctx := context.Background()
	s, _ := newStore(b, "kv:")
	key := testKey()
	_, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`{"a":1}`)})
	require.NoError(b, err)

	b.ReportAllocs()
	for b.Loop() {
		if _, err := s.Get(ctx, key); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStoreSet(b *testing.B) {
	ctx := context.Background()
	s, _ := newStore(b, "kv:")
	e := kv.Entry{Key: testKey(), Value: json.RawMessage(`{"a":1}`)}

	b.ReportAllocs()
	for b.Loop() {
		if _, err := s.Set(ctx, e); err != nil {
			b.Fatal(err)
		}
	}
}

type recordingHook struct {
	ops []kv.Operation
}

func (h *recordingHook) OnOperation(ctx context.Context, op kv.Operation) {
	h.ops = append(h.ops, op)
}

func TestStoreInstrumented(t *testing.T) {
	ctx := context.Background()
	inner, _ := newStore(t, "kv:")
	hook := &recordingHook{}
	s := kv.Instrument(inner, hook)
	key := testKey()
	value := json.RawMessage(`{"a":1,"b":2}`)

	_, err := s.Get(ctx, key)
	require.ErrorIs(t, err, kv.ErrNotFound)

	set, err := s.Set(ctx, kv.Entry{Key: key, Value: value}, kv.WithExpected(0))
	require.NoError(t, err)

	_, err = s.Set(ctx, kv.Entry{Key: key, Value: value}, kv.WithExpected(0))
	require.ErrorIs(t, err, kv.ErrConflict)

	got, err := s.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, value, got.Value)

	require.NoError(t, s.Delete(ctx, key, kv.WithExpected(set.Version)))

	bad := kv.Key{
		Tenant:    key.Tenant,
		Namespace: "a/b",
		Key:       "k",
	}
	_, err = s.Get(ctx, bad)
	require.ErrorIs(t, err, kv.ErrInvalidNamespace)

	n := int64(len(value))
	want := []kv.Operation{
		{Tenant: key.Tenant, Namespace: key.Namespace, Op: kv.OpGet, Result: kv.ResultNotFound},
		{Tenant: key.Tenant, Namespace: key.Namespace, Op: kv.OpSet, Result: kv.ResultOK, Bytes: n},
		{Tenant: key.Tenant, Namespace: key.Namespace, Op: kv.OpSet, Result: kv.ResultConflict},
		{Tenant: key.Tenant, Namespace: key.Namespace, Op: kv.OpGet, Result: kv.ResultOK, Bytes: n},
		{Tenant: key.Tenant, Namespace: key.Namespace, Op: kv.OpDelete, Result: kv.ResultOK},
		{Tenant: key.Tenant, Namespace: "a/b", Op: kv.OpGet, Result: kv.ResultError},
	}
	require.Equal(t, want, hook.ops)
}
