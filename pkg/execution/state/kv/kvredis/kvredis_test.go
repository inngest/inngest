package kvredis

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strconv"
	"strings"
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
	flat := testKey()
	require.Equal(t, "kv:"+flat.String(), s.redisKey(flat))
	require.Equal(t, "kv:"+flat.String()+listSuffix, s.listKey(flat))

	dir := kv.Key{
		Tenant:    flat.Tenant,
		Namespace: "ns",
		Directory: "foo",
		Key:       "list",
	}
	wantDir := "kv:" + flat.Tenant.String() + "/ns#foo/list"
	require.Equal(t, wantDir, s.redisKey(dir))
	require.Equal(t, wantDir+listSuffix, s.listKey(dir))

	maxKey := kv.Key{
		Tenant:    flat.Tenant,
		Namespace: strings.Repeat("n", kv.MaxNamespaceLen),
		Directory: strings.Repeat("d", kv.MaxDirectoryLen),
		Key:       strings.Repeat("k", kv.MaxKeyLen),
	}
	require.NoError(t, maxKey.Validate())
	require.Len(t, s.redisKey(maxKey), len(s.prefix)+kv.MaxTextLen)
	require.Len(t, s.listKey(maxKey), len(s.prefix)+kv.MaxTextLen+len(listSuffix))

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{name: "flat_value", fn: func() { _ = s.redisKey(flat) }},
		{name: "flat_list", fn: func() { _ = s.listKey(flat) }},
		{name: "dir_value", fn: func() { _ = s.redisKey(dir) }},
		{name: "dir_list", fn: func() { _ = s.listKey(dir) }},
		{name: "max_dir_value", fn: func() { _ = s.redisKey(maxKey) }},
		{name: "max_dir_list", fn: func() { _ = s.listKey(maxKey) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, 1.0, testing.AllocsPerRun(100, tc.fn))
		})
	}
}

func TestStoreDirectoryColonsAndMaxLength(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, "{kv}:")
	tenant := domain.NewTenant(uuid.New(), uuid.New())

	cases := []struct {
		name string
		key  kv.Key
	}{
		{
			name: "colons_in_directory_and_key",
			key: kv.Key{
				Tenant:    tenant,
				Namespace: "ns_1",
				Directory: "acct:env:dir-1",
				Key:       "item:sub:key-2",
			},
		},
		{
			name: "colons_with_list_key_name",
			key: kv.Key{
				Tenant:    tenant,
				Namespace: "ns_1",
				Directory: "foo:bar",
				Key:       "list",
			},
		},
		{
			name: "max_len_directory_and_key",
			key: kv.Key{
				Tenant:    tenant,
				Namespace: strings.Repeat("n", kv.MaxNamespaceLen),
				Directory: "d:" + strings.Repeat("a", kv.MaxDirectoryLen-2),
				Key:       "k:" + strings.Repeat("b", kv.MaxKeyLen-2),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, tc.key.Validate())
			val := json.RawMessage(`{"ok":true}`)
			exp1 := time.Now().Add(time.Minute).UTC().Truncate(time.Millisecond)
			exp2 := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)

			set, err := s.Set(ctx, kv.Entry{Key: tc.key, Value: val}, kv.WithExpiresAt(exp1))
			require.NoError(t, err)
			require.Equal(t, exp1, set.ExpiresAt)

			got, err := s.Get(ctx, tc.key)
			require.NoError(t, err)
			require.Equal(t, val, got.Value)
			require.Equal(t, set.Version, got.Version)
			require.Equal(t, exp1, got.ExpiresAt)

			require.NoError(t, s.Extend(ctx, tc.key, exp2))
			got, err = s.Get(ctx, tc.key)
			require.NoError(t, err)
			require.Equal(t, set.Version, got.Version)
			require.Equal(t, exp2, got.ExpiresAt)

			require.NoError(t, s.Delete(ctx, tc.key, kv.WithExpected(set.Version)))
			_, err = s.Get(ctx, tc.key)
			require.ErrorIs(t, err, kv.ErrNotFound)
		})
	}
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

func TestStoreMonotonicVersionFrozenAndBackwardClock(t *testing.T) {
	for _, prefix := range []string{"{kv}:", "kv:", ""} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			ctx := context.Background()
			s, r := newStore(t, prefix)
			base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
			r.SetTime(base)
			key := testKey()

			// Set -> Delete -> Set under a frozen clock must never reuse a version.
			e1, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`"first"`)})
			require.NoError(t, err)
			require.Equal(t, prefix+seqKeySuffix, s.seqKey())
			require.True(t, r.Exists(s.seqKey()))
			require.Zero(t, r.TTL(s.seqKey()))

			require.NoError(t, s.Delete(ctx, key))
			require.True(t, r.Exists(s.seqKey()))
			require.Zero(t, r.TTL(s.seqKey()))

			e2, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`"second"`)})
			require.NoError(t, err)
			require.Greater(t, e2.Version, e1.Version)

			// A stale CAS using the pre-delete version must conflict rather than overwrite.
			_, err = s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`"stale"`)}, kv.WithExpected(e1.Version))
			require.ErrorIs(t, err, kv.ErrConflict)
			got, err := s.Get(ctx, key)
			require.NoError(t, err)
			require.Equal(t, json.RawMessage(`"second"`), got.Value)
			require.Equal(t, e2.Version, got.Version)

			// Stepping the Redis clock backwards before Delete -> Set still produces a higher version.
			r.SetTime(base.Add(-time.Hour))
			require.NoError(t, s.Delete(ctx, key))
			e3, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`"third"`)})
			require.NoError(t, err)
			require.Greater(t, e3.Version, e2.Version)
			_, err = s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`"stale"`)}, kv.WithExpected(e2.Version))
			require.ErrorIs(t, err, kv.ErrConflict)

			// Rapid burst pushes cur well above nowUs; deleting and recreating with a
			// frozen or backward clock must still advance strictly past the burst.
			r.SetTime(base)
			burst := e3
			for range 50 {
				burst, err = s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`"burst"`)}, kv.WithExpected(burst.Version))
				require.NoError(t, err)
			}
			require.NoError(t, s.Delete(ctx, key))
			afterBurst, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`"after-burst"`)})
			require.NoError(t, err)
			require.Greater(t, afterBurst.Version, burst.Version)
			_, err = s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`"stale"`)}, kv.WithExpected(burst.Version))
			require.ErrorIs(t, err, kv.ErrConflict)

			// Recreating after TTL expiry must not reuse versions and must leave the
			// store counter key persistent without an expiry.
			expiring, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`"ttl"`)}, kv.WithTTL(time.Second))
			require.NoError(t, err)
			require.Greater(t, expiring.Version, afterBurst.Version)
			r.FastForward(2 * time.Second)
			_, err = s.Get(ctx, key)
			require.ErrorIs(t, err, kv.ErrNotFound)
			require.True(t, r.Exists(s.seqKey()))
			require.Zero(t, r.TTL(s.seqKey()))

			r.SetTime(base.Add(-2 * time.Hour))
			afterExpire, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`"reborn"`)})
			require.NoError(t, err)
			require.Greater(t, afterExpire.Version, expiring.Version)
			_, err = s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`"stale"`)}, kv.WithExpected(expiring.Version))
			require.ErrorIs(t, err, kv.ErrConflict)
		})
	}
}

func TestHasHashTagAndScriptKeys(t *testing.T) {
	require.True(t, hasHashTag("{kv}:"))
	require.True(t, hasHashTag("a{kv}b:"))
	require.True(t, hasHashTag("{kv}{other}:"))
	require.False(t, hasHashTag(""))
	require.False(t, hasHashTag("kv:"))
	require.False(t, hasHashTag("{}:"))
	require.False(t, hasHashTag("{kv"))

	tagged := New(nil, "{kv}:")
	keys, arg := tagged.scriptKeys("{kv}:k")
	require.Equal(t, []string{"{kv}:k", "{kv}:#seq"}, keys)
	require.Empty(t, arg)

	untagged := New(nil, "kv:")
	keys, arg = untagged.scriptKeys("kv:k")
	require.Equal(t, []string{"kv:k"}, keys)
	require.Equal(t, "kv:#seq", arg)
}

func TestStoreMonotonicVersionUpgradeFromExistingKey(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, "{kv}:")
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	r.SetTime(base)
	key := testKey()

	// Simulate a key written before the store-wide counter key existed, whose
	// version was already pushed above nowUs by a burst.
	preExisting := base.UnixMicro() + 500
	r.HSet(s.redisKey(key), fieldVersion, strconv.FormatInt(preExisting, 10), fieldData, `"legacy"`)
	require.False(t, r.Exists(s.seqKey()))

	updated, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`"next"`)}, kv.WithExpected(preExisting))
	require.NoError(t, err)
	require.Greater(t, updated.Version, preExisting)

	require.NoError(t, s.Delete(ctx, key))
	recreated, err := s.Set(ctx, kv.Entry{Key: key, Value: json.RawMessage(`"recreated"`)})
	require.NoError(t, err)
	require.Greater(t, recreated.Version, updated.Version)
}

func TestLuaScriptsReplicateCommandsBeforeTime(t *testing.T) {
	scripts := map[string]string{
		"setScript":    setScriptSrc,
		"deleteScript": deleteScriptSrc,
		"extendScript": extendScriptSrc,
		"pushScript":   pushScriptSrc,
		"removeScript": removeScriptSrc,
		"statScript":   statScriptSrc,
	}

	// Ensure every rueidis.NewLuaScript* declaration in the package is covered above.
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	discovered := map[string]struct{}{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			for i, val := range spec.Values {
				call, ok := val.(*ast.CallExpr)
				if !ok {
					continue
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || !strings.HasPrefix(sel.Sel.Name, "NewLuaScript") {
					continue
				}
				if i < len(spec.Names) {
					discovered[spec.Names[i].Name] = struct{}{}
				}
			}
			return true
		})
	}
	require.Len(t, discovered, len(scripts), "all package Lua scripts must be registered in this test")
	for name := range discovered {
		require.Contains(t, scripts, name)
	}

	timeCallRe := regexp.MustCompile(`(?i)redis\.p?call\(\s*['"]TIME['"]`)
	writeCallRe := regexp.MustCompile(`(?i)redis\.p?call\(\s*['"](SET|MSET|HSET|HDEL|DEL|UNLINK|HINCRBY|INCR|DECR|PEXPIREAT|EXPIREAT|PEXPIRE|EXPIRE|PERSIST|LPUSH|RPUSH|SADD|SREM|ZADD|ZREM)['"]`)
	replicateCallRe := regexp.MustCompile(`redis\.replicate_commands\s*\(\s*\)`)

	var checkedMutatingTimeScripts []string
	for name, src := range scripts {
		timeLoc := timeCallRe.FindStringIndex(src)
		writeLoc := writeCallRe.FindStringIndex(src)
		if timeLoc == nil || writeLoc == nil {
			continue
		}
		checkedMutatingTimeScripts = append(checkedMutatingTimeScripts, name)

		// Redis 5.x/6.x rejects write commands after non-deterministic commands
		// such as TIME unless redis.replicate_commands() is called before both
		// TIME and the first write command.
		repLoc := replicateCallRe.FindStringIndex(src)
		require.NotNil(t, repLoc, "%s calls TIME with writes and must invoke redis.replicate_commands()", name)
		require.Less(t, repLoc[0], timeLoc[0], "%s must call redis.replicate_commands() before TIME", name)
		require.Less(t, repLoc[0], writeLoc[0], "%s must call redis.replicate_commands() before any write command", name)
	}

	require.ElementsMatch(t, []string{"setScript", "pushScript", "removeScript"}, checkedMutatingTimeScripts)
}
