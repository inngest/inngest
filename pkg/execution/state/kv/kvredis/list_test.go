package kvredis

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/inngest/inngest/pkg/execution/state/kv"
	"github.com/inngest/inngest/pkg/execution/state/kv/kvtest"
	"github.com/stretchr/testify/require"
)

const listPrefix = "kv:"

func testItem(n int) kv.Item {
	return kv.Item{
		ID:    fmt.Sprintf("item-%d", n),
		Value: json.RawMessage(fmt.Sprintf(`{"n":%d}`, n)),
	}
}

// listFields returns every field of the list hash, or nil when the hash is
// missing.  a test compares two results to check that a call wrote nothing.
func listFields(t *testing.T, r *miniredis.Miniredis, key string) map[string]string {
	t.Helper()
	if !r.Exists(key) {
		return nil
	}
	names, err := r.HKeys(key)
	require.NoError(t, err)
	out := map[string]string{}
	for _, name := range names {
		out[name] = r.HGet(key, name)
	}
	return out
}

// push calls Push and returns only the error.  a test that checks whether
// the item was added calls Push itself.
func push(s kv.ListStore, k kv.Key, it kv.Item, opts ...kv.Option) error {
	_, err := s.Push(context.Background(), k, it, opts...)
	return err
}

func TestListContract(t *testing.T) {
	kvtest.RunListStore(t, func(t *testing.T) kv.ListStore {
		s, _ := newStore(t, listPrefix)
		return s
	})
}

func listIDs(t *testing.T, s *Store, k kv.Key) []string {
	t.Helper()
	got, err := s.Peek(context.Background(), k, 0)
	require.NoError(t, err)
	out := []string{}
	for _, it := range got {
		out = append(out, it.ID)
	}
	return out
}

func requireListItems(t *testing.T, want, got []kv.Item) {
	t.Helper()
	require.Len(t, got, len(want))
	var prevSeq uint64
	for i := range want {
		require.Equal(t, want[i].ID, got[i].ID)
		require.Equal(t, want[i].Value, got[i].Value)
		require.Greater(t, got[i].Seq, prevSeq)
		prevSeq = got[i].Seq
	}
}

func TestListPushPeek(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, listPrefix)
	k := testKey()
	rk := s.listKey(k)

	// more than 9 items, so the order is by number and not by text.
	var pushed []kv.Item
	for i := range 12 {
		it := testItem(i)
		require.NoError(t, push(s, k, it, kv.WithTTL(time.Hour)))
		pushed = append(pushed, it)
	}

	all, err := s.Peek(ctx, k, 0)
	require.NoError(t, err)
	requireListItems(t, pushed, all)

	first, err := s.Peek(ctx, k, 2)
	require.NoError(t, err)
	require.Equal(t, all[:2], first)

	neg, err := s.Peek(ctx, k, -1)
	require.NoError(t, err)
	require.Equal(t, all, neg)

	more, err := s.Peek(ctx, k, 20)
	require.NoError(t, err)
	require.Equal(t, all, more)

	// a peek does not write.
	before := listFields(t, r, rk)
	beforeTTL := r.TTL(rk)
	r.FastForward(time.Minute)
	_, err = s.Peek(ctx, k, 0)
	require.NoError(t, err)
	require.Equal(t, before, listFields(t, r, rk))
	require.Equal(t, beforeTTL-time.Minute, r.TTL(rk))
}

func TestListValueBytes(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, listPrefix)
	k := testKey()

	// the stored bytes are the pushed bytes, with white space, HTML
	// characters, and ':' as they were.  an empty value is stored too.
	items := []kv.Item{
		{
			ID:    "a",
			Value: json.RawMessage("{ \"html\": \"<a href=\\\"x:y\\\">&</a>\",\n \"n\": 1 }"),
		},
		{
			ID:    "b",
			Value: json.RawMessage{},
		},
		{
			ID:    "c",
			Value: json.RawMessage{0, 255, ':', 0},
		},
	}
	for _, it := range items {
		require.NoError(t, push(s, k, it))
	}
	got, err := s.Peek(ctx, k, 0)
	require.NoError(t, err)
	requireListItems(t, items, got)
}

func TestListPushDuplicate(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, listPrefix)
	k := testKey()
	rk := s.listKey(k)

	it := testItem(1)
	require.NoError(t, push(s, k, it))
	require.NoError(t, push(s, k, testItem(2)))
	before := listFields(t, r, rk)

	added, err := s.Push(ctx, k, it)
	require.NoError(t, err)
	require.False(t, added)
	require.Equal(t, before, listFields(t, r, rk))

	// the same ID with other bytes is still a duplicate.
	dup := it
	dup.Value = json.RawMessage(`{"other":true}`)
	added, err = s.Push(ctx, k, dup)
	require.NoError(t, err)
	require.False(t, added)
	require.Equal(t, before, listFields(t, r, rk))

	got, err := s.Peek(ctx, k, 0)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, it.ID, got[0].ID)
	require.Equal(t, it.Value, got[0].Value)
}

func TestListMaxItems(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, listPrefix)
	k := testKey()
	rk := s.listKey(k)
	limit := kv.WithMaxItems(3)

	for i := range 3 {
		require.NoError(t, push(s, k, testItem(i), limit))
	}
	before := listFields(t, r, rk)

	require.ErrorIs(t, push(s, k, testItem(99), limit), kv.ErrFull)
	require.Equal(t, before, listFields(t, r, rk))

	// an item that is already in a full list is not an error.
	require.NoError(t, push(s, k, testItem(0), limit))
	require.Equal(t, before, listFields(t, r, rk))

	// a remove makes room for one more item.
	require.NoError(t, s.Remove(ctx, k, []string{testItem(0).ID}))
	require.NoError(t, push(s, k, testItem(100), limit))
	require.ErrorIs(t, push(s, k, testItem(101), limit), kv.ErrFull)

	// a push with no limit adds to a list that is past the limit of an
	// earlier push.
	require.NoError(t, push(s, k, testItem(102)))
	require.Len(t, listIDs(t, s, k), 4)
}

func TestListMaxBytes(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, listPrefix)
	k := testKey()
	rk := s.listKey(k)

	// count values of this size are exactly the limit.
	const count = 4
	const size = 1024 * 1024
	limit := kv.WithMaxBytes(count * size)
	n := 0
	big := func() kv.Item {
		n++
		return kv.Item{
			ID:    fmt.Sprintf("big-%d", n),
			Value: json.RawMessage(strings.Repeat("a", size)),
		}
	}
	small := kv.Item{
		ID:    "small",
		Value: json.RawMessage(`1`),
	}
	first := big()
	require.NoError(t, push(s, k, first, limit))
	for range count - 1 {
		require.NoError(t, push(s, k, big(), limit))
	}
	require.Equal(t, strconv.Itoa(count*size), r.HGet(rk, fieldSize))
	before := listFields(t, r, rk)

	require.ErrorIs(t, push(s, k, big(), limit), kv.ErrFull)
	require.ErrorIs(t, push(s, k, small, limit), kv.ErrFull)
	require.Equal(t, before, listFields(t, r, rk))

	// a remove gives the bytes of the item back.
	require.NoError(t, s.Remove(ctx, k, []string{first.ID}))
	require.Equal(t, strconv.Itoa((count-1)*size), r.HGet(rk, fieldSize))
	require.NoError(t, push(s, k, big(), limit))
	require.ErrorIs(t, push(s, k, small, limit), kv.ErrFull)
}

func TestListRemove(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, listPrefix)
	k := testKey()
	rk := s.listKey(k)

	var pushed []string
	for i := range 5 {
		it := testItem(i)
		require.NoError(t, push(s, k, it))
		pushed = append(pushed, it.ID)
	}

	// removing some ids keeps the rest in order.  an id that is given twice
	// is removed once.
	require.NoError(t, s.Remove(ctx, k, []string{pushed[3], pushed[0], pushed[3]}))
	require.Equal(t, []string{pushed[1], pushed[2], pushed[4]}, listIDs(t, s, k))

	// removing ids that are gone writes nothing.
	before := listFields(t, r, rk)
	require.NoError(t, s.Remove(ctx, k, []string{pushed[3], pushed[0], "other"}))
	require.NoError(t, s.Remove(ctx, k, nil))
	require.Equal(t, before, listFields(t, r, rk))

	// removing the rest deletes the key so Stat returns zero.
	require.NoError(t, s.Remove(ctx, k, []string{pushed[1], pushed[2], pushed[4]}))
	require.Empty(t, listIDs(t, s, k))
	require.False(t, r.Exists(rk))
	st, err := s.Stat(ctx, k)
	require.NoError(t, err)
	require.Equal(t, kv.ListStat{}, st)

	// a remove that is done again on an empty list writes nothing.
	require.NoError(t, s.Remove(ctx, k, pushed))
	require.False(t, r.Exists(rk))
}

// TestListOrderAfterRemove checks that an item that is pushed after a remove
// goes to the end, and that an item that is pushed again after it was
// removed goes to the end too.
func TestListOrderAfterRemove(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, listPrefix)
	k := testKey()
	i1, i2, i3 := testItem(1), testItem(2), testItem(3)

	require.NoError(t, push(s, k, i1))
	require.NoError(t, push(s, k, i2))
	require.NoError(t, s.Remove(ctx, k, []string{i1.ID}))
	require.NoError(t, push(s, k, i3))
	require.Equal(t, []string{i2.ID, i3.ID}, listIDs(t, s, k))

	require.NoError(t, push(s, k, i1))
	require.Equal(t, []string{i2.ID, i3.ID, i1.ID}, listIDs(t, s, k))

	// a list that was emptied takes new items.
	require.NoError(t, s.Remove(ctx, k, []string{i1.ID, i2.ID, i3.ID}))
	require.NoError(t, push(s, k, i2))
	require.Equal(t, []string{i2.ID}, listIDs(t, s, k))
}

func TestListMissing(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, listPrefix)
	k := testKey()

	got, err := s.Peek(ctx, k, 0)
	require.NoError(t, err)
	require.Empty(t, got)
	require.NoError(t, s.Remove(ctx, k, []string{"a"}))
	require.NoError(t, s.Clear(ctx, k))
	require.False(t, r.Exists(s.listKey(k)))
}

func TestListClear(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, listPrefix)
	k := testKey()
	rk := s.listKey(k)

	require.NoError(t, push(s, k, testItem(1)))
	require.True(t, r.Exists(rk))

	require.NoError(t, s.Clear(ctx, k))
	require.False(t, r.Exists(rk))
	require.Empty(t, listIDs(t, s, k))

	// a push after a clear starts a new list.
	require.NoError(t, push(s, k, testItem(2)))
	require.Equal(t, []string{testItem(2).ID}, listIDs(t, s, k))
}

func TestListTTL(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, listPrefix)
	now := time.Now().UTC().Truncate(time.Millisecond)
	r.SetTime(now)
	k := testKey()
	rk := s.listKey(k)
	ttl := kv.WithTTL(24 * time.Hour)

	require.NoError(t, push(s, k, testItem(1), ttl))
	require.Equal(t, 24*time.Hour, r.TTL(rk))
	st, err := s.Stat(ctx, k)
	require.NoError(t, err)
	require.Equal(t, now.Add(24*time.Hour), st.ExpiresAt)
	require.Equal(t, strconv.FormatInt(st.ExpiresAt.UnixMilli(), 10), r.HGet(rk, fieldExp))

	r.FastForward(time.Hour)
	require.NoError(t, push(s, k, testItem(2), ttl))
	require.Equal(t, 24*time.Hour, r.TTL(rk))

	r.FastForward(time.Hour)
	require.NoError(t, s.Remove(ctx, k, []string{testItem(1).ID}, ttl))
	require.Equal(t, 24*time.Hour, r.TTL(rk))

	// a push and a remove that write nothing leave the ttl as it is.
	r.FastForward(time.Hour)
	require.NoError(t, push(s, k, testItem(2), ttl))
	require.NoError(t, s.Remove(ctx, k, []string{"other"}, ttl))
	require.Equal(t, 23*time.Hour, r.TTL(rk))

	// a write without a ttl removes the expiry.
	require.NoError(t, push(s, k, testItem(3)))
	require.Equal(t, time.Duration(0), r.TTL(rk))
	require.NoError(t, push(s, k, testItem(4), ttl))
	require.NoError(t, s.Remove(ctx, k, []string{testItem(4).ID}))
	require.Equal(t, time.Duration(0), r.TTL(rk))
}

// TestListAndValue checks that a list and a value under the same key do not
// change each other.
func TestListAndValue(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, listPrefix)
	k := testKey()
	value := json.RawMessage(`{"a":1}`)

	set, err := s.Set(ctx, kv.Entry{
		Key:   k,
		Value: value,
	})
	require.NoError(t, err)
	require.Empty(t, listIDs(t, s, k))

	require.NoError(t, push(s, k, testItem(1)))
	got, err := s.Get(ctx, k)
	require.NoError(t, err)
	require.Equal(t, value, got.Value)
	require.Equal(t, set.Version, got.Version)

	require.NoError(t, s.Delete(ctx, k))
	require.Equal(t, []string{testItem(1).ID}, listIDs(t, s, k))

	_, err = s.Set(ctx, kv.Entry{
		Key:   k,
		Value: value,
	})
	require.NoError(t, err)
	require.NoError(t, s.Clear(ctx, k))
	_, err = s.Get(ctx, k)
	require.NoError(t, err)

	// another key has another list.
	other := k
	other.Key = "step-2"
	require.NoError(t, push(s, k, testItem(1)))
	require.Empty(t, listIDs(t, s, other))
}

// TestFlatListAndDirectoryValueNoCollision is a regression test for the Redis
// key collision between a flat list {T, "ns", "", "foo"} and a directory value
// {T, "ns", "foo", "list"}.
func TestFlatListAndDirectoryValueNoCollision(t *testing.T) {
	for _, prefix := range []string{"", "kv:", "{kv}:"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			ctx := context.Background()
			s, r := newStore(t, prefix)
			now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
			r.SetTime(now)

			tenant := testKey().Tenant
			flatListKey := kv.Key{Tenant: tenant, Namespace: "ns", Directory: "", Key: "foo"}
			dirValKey := kv.Key{Tenant: tenant, Namespace: "ns", Directory: "foo", Key: "list"}

			// Verify exact Redis keys are disjoint from each other and from seqKey.
			require.Equal(t, prefix+tenant.String()+"/ns/foo/list", s.listKey(flatListKey))
			require.Equal(t, prefix+tenant.String()+"/ns#foo/list", s.redisKey(dirValKey))
			require.NotEqual(t, s.listKey(flatListKey), s.redisKey(dirValKey))
			require.NotEqual(t, s.seqKey(), s.redisKey(dirValKey))
			require.NotEqual(t, s.seqKey(), s.listKey(flatListKey))

			listExp := now.Add(10 * time.Minute)
			valExp1 := now.Add(20 * time.Minute)
			valExp2 := now.Add(40 * time.Minute)

			// Write flat list first, then directory value.
			it1 := testItem(1)
			it2 := testItem(2)
			added, err := s.Push(ctx, flatListKey, it1, kv.WithExpiresAt(listExp))
			require.NoError(t, err)
			require.True(t, added)
			added, err = s.Push(ctx, flatListKey, it2, kv.WithExpiresAt(listExp))
			require.NoError(t, err)
			require.True(t, added)

			val1 := json.RawMessage(`{"dir":"foo","key":"list"}`)
			set, err := s.Set(ctx, kv.Entry{Key: dirValKey, Value: val1}, kv.WithExpiresAt(valExp1))
			require.NoError(t, err)
			require.Equal(t, valExp1, set.ExpiresAt)

			// Both are readable and uncorrupted.
			items, err := s.Peek(ctx, flatListKey, 0)
			require.NoError(t, err)
			requireListItems(t, []kv.Item{it1, it2}, items)

			st, err := s.Stat(ctx, flatListKey)
			require.NoError(t, err)
			require.Equal(t, 2, st.Count)
			require.Equal(t, int64(len(it1.Value)+len(it2.Value)), st.Bytes)
			require.Equal(t, listExp, st.ExpiresAt)

			got, err := s.Get(ctx, dirValKey)
			require.NoError(t, err)
			require.Equal(t, val1, got.Value)
			require.Equal(t, set.Version, got.Version)
			require.Equal(t, valExp1, got.ExpiresAt)

			// Extending directory value must not change flat list expiry or contents.
			require.NoError(t, s.Extend(ctx, dirValKey, valExp2))
			got, err = s.Get(ctx, dirValKey)
			require.NoError(t, err)
			require.Equal(t, valExp2, got.ExpiresAt)
			require.Equal(t, set.Version, got.Version)

			st, err = s.Stat(ctx, flatListKey)
			require.NoError(t, err)
			require.Equal(t, 2, st.Count)
			require.Equal(t, listExp, st.ExpiresAt)

			// Removing an item from flat list must not affect directory value.
			require.NoError(t, s.Remove(ctx, flatListKey, []string{it1.ID}, kv.WithExpiresAt(listExp)))
			items, err = s.Peek(ctx, flatListKey, 0)
			require.NoError(t, err)
			requireListItems(t, []kv.Item{it2}, items)

			got, err = s.Get(ctx, dirValKey)
			require.NoError(t, err)
			require.Equal(t, val1, got.Value)
			require.Equal(t, set.Version, got.Version)
			require.Equal(t, valExp2, got.ExpiresAt)

			// Clearing flat list must not delete directory value.
			require.NoError(t, s.Clear(ctx, flatListKey))
			st, err = s.Stat(ctx, flatListKey)
			require.NoError(t, err)
			require.Equal(t, kv.ListStat{}, st)

			got, err = s.Get(ctx, dirValKey)
			require.NoError(t, err)
			require.Equal(t, val1, got.Value)
			require.Equal(t, set.Version, got.Version)

			// Re-push flat list, then delete directory value; flat list must survive.
			it3 := testItem(3)
			added, err = s.Push(ctx, flatListKey, it3)
			require.NoError(t, err)
			require.True(t, added)

			require.NoError(t, s.Delete(ctx, dirValKey, kv.WithExpected(set.Version)))
			_, err = s.Get(ctx, dirValKey)
			require.ErrorIs(t, err, kv.ErrNotFound)

			items, err = s.Peek(ctx, flatListKey, 0)
			require.NoError(t, err)
			requireListItems(t, []kv.Item{it3}, items)
		})
	}
}

// TestDirectoryListAndValueCoexistence checks that directory-scoped lists and
// values coexist cleanly on the same key, with colons in directory/key, and at
// maximum directory (64B) and key (128B) lengths.
func TestDirectoryListAndValueCoexistence(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, "{kv}:")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	r.SetTime(now)
	tenant := testKey().Tenant

	cases := []struct {
		name string
		key  kv.Key
	}{
		{
			name: "directory_value_and_list_same_key",
			key: kv.Key{
				Tenant:    tenant,
				Namespace: "ns",
				Directory: "foo",
				Key:       "bar",
			},
		},
		{
			name: "directory_with_colons",
			key: kv.Key{
				Tenant:    tenant,
				Namespace: "ns",
				Directory: "org:proj:dir-1",
				Key:       "fn:run:key-2",
			},
		},
		{
			name: "max_length_directory_and_key",
			key: kv.Key{
				Tenant:    tenant,
				Namespace: strings.Repeat("n", kv.MaxNamespaceLen),
				Directory: "dir:" + strings.Repeat("d", kv.MaxDirectoryLen-4),
				Key:       "key:" + strings.Repeat("k", kv.MaxKeyLen-4),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, tc.key.Validate())
			require.NotEqual(t, s.redisKey(tc.key), s.listKey(tc.key))

			val := json.RawMessage(`{"kind":"value"}`)
			valExp := now.Add(time.Hour)
			listExp := now.Add(30 * time.Minute)

			set, err := s.Set(ctx, kv.Entry{Key: tc.key, Value: val}, kv.WithExpiresAt(valExp))
			require.NoError(t, err)
			require.Empty(t, listIDs(t, s, tc.key))

			it1 := testItem(1)
			it2 := testItem(2)
			require.NoError(t, push(s, tc.key, it1, kv.WithExpiresAt(listExp)))
			require.NoError(t, push(s, tc.key, it2, kv.WithExpiresAt(listExp)))

			// Value is untouched by list pushes.
			got, err := s.Get(ctx, tc.key)
			require.NoError(t, err)
			require.Equal(t, val, got.Value)
			require.Equal(t, set.Version, got.Version)
			require.Equal(t, valExp, got.ExpiresAt)

			// List is untouched by value extend and delete.
			require.NoError(t, s.Extend(ctx, tc.key, now.Add(2*time.Hour)))
			require.NoError(t, s.Delete(ctx, tc.key, kv.WithExpected(set.Version)))
			_, err = s.Get(ctx, tc.key)
			require.ErrorIs(t, err, kv.ErrNotFound)

			items, err := s.Peek(ctx, tc.key, 0)
			require.NoError(t, err)
			requireListItems(t, []kv.Item{it1, it2}, items)
			st, err := s.Stat(ctx, tc.key)
			require.NoError(t, err)
			require.Equal(t, 2, st.Count)
			require.Equal(t, listExp, st.ExpiresAt)

			// Value is untouched by list remove and clear.
			set2, err := s.Set(ctx, kv.Entry{Key: tc.key, Value: val})
			require.NoError(t, err)
			require.Greater(t, set2.Version, set.Version)

			require.NoError(t, s.Remove(ctx, tc.key, []string{it1.ID}))
			require.Equal(t, []string{it2.ID}, listIDs(t, s, tc.key))
			require.NoError(t, s.Clear(ctx, tc.key))
			require.Empty(t, listIDs(t, s, tc.key))

			got, err = s.Get(ctx, tc.key)
			require.NoError(t, err)
			require.Equal(t, val, got.Value)
			require.Equal(t, set2.Version, got.Version)
		})
	}
}

func TestListValidatesBeforeRedis(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, listPrefix)
	k := testKey()

	bad := k
	bad.Namespace = "has/slash"
	require.ErrorIs(t, push(s, bad, testItem(1)), kv.ErrInvalidNamespace)
	_, err := s.Peek(ctx, bad, 0)
	require.ErrorIs(t, err, kv.ErrInvalidNamespace)
	_, err = s.PeekUpTo(ctx, bad, 1, 0)
	require.ErrorIs(t, err, kv.ErrInvalidNamespace)
	_, err = s.Stat(ctx, bad)
	require.ErrorIs(t, err, kv.ErrInvalidNamespace)
	require.ErrorIs(t, s.Remove(ctx, bad, []string{"a"}), kv.ErrInvalidNamespace)
	require.ErrorIs(t, s.Clear(ctx, bad), kv.ErrInvalidNamespace)

	// a counter field name is not a valid item id, so no call can read or
	// write a counter as an item.
	for _, id := range []string{"", fieldSeq, fieldSize, fieldExp, "a:b", strings.Repeat("x", kv.MaxPartLen+1)} {
		it := kv.Item{
			ID:    id,
			Value: json.RawMessage(`1`),
		}
		require.ErrorIs(t, push(s, k, it), kv.ErrInvalidItemID)
		require.ErrorIs(t, s.Remove(ctx, k, []string{"a", id}), kv.ErrInvalidItemID)
	}
	require.Empty(t, r.Keys())
}

func TestListInstrumented(t *testing.T) {
	ctx := context.Background()
	inner, _ := newStore(t, listPrefix)
	var ops []kv.Operation
	s := kv.InstrumentList(inner, kv.HookFunc(func(_ context.Context, op kv.Operation) {
		ops = append(ops, op)
	}))
	k := testKey()
	it := testItem(1)

	require.NoError(t, push(s, k, it, kv.WithMaxItems(1)))
	require.NoError(t, push(s, k, it, kv.WithMaxItems(1)))
	require.ErrorIs(t, push(s, k, testItem(2), kv.WithMaxItems(1)), kv.ErrFull)
	st, err := s.Stat(ctx, k)
	require.NoError(t, err)
	require.Equal(t, 1, st.Count)
	_, err = s.Peek(ctx, k, 0)
	require.NoError(t, err)
	_, err = s.PeekUpTo(ctx, k, st.LastSeq, 0)
	require.NoError(t, err)
	require.NoError(t, s.Remove(ctx, k, []string{it.ID}))
	require.NoError(t, s.Clear(ctx, k))

	n := int64(len(it.Value))
	want := []kv.Operation{
		{
			Op:     kv.OpPush,
			Result: kv.ResultOK,
			Bytes:  n,
		},
		{
			Op:     kv.OpPush,
			Result: kv.ResultDuplicate,
		},
		{
			Op:     kv.OpPush,
			Result: kv.ResultFull,
		},
		{
			Op:     kv.OpStat,
			Result: kv.ResultOK,
		},
		{
			Op:     kv.OpPeek,
			Result: kv.ResultOK,
			Bytes:  n,
		},
		{
			Op:     kv.OpPeekUpTo,
			Result: kv.ResultOK,
			Bytes:  n,
		},
		{
			Op:     kv.OpRemove,
			Result: kv.ResultOK,
		},
		{
			Op:     kv.OpClear,
			Result: kv.ResultOK,
		},
	}
	for i := range want {
		want[i].Tenant = k.Tenant
		want[i].Namespace = k.Namespace
	}
	require.Equal(t, want, ops)
}

func TestListMonotonicSeqFrozenAndBackwardClock(t *testing.T) {
	for _, prefix := range []string{"{kv}:", "kv:", ""} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			ctx := context.Background()
			s, r := newStore(t, prefix)
			base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
			r.SetTime(base)
			k := testKey()
			rk := s.listKey(k)

			// Push -> Remove-all (deleting the empty list) -> Push with a frozen clock.
			require.NoError(t, push(s, k, testItem(1)))
			st1, err := s.Stat(ctx, k)
			require.NoError(t, err)
			seq1 := st1.LastSeq
			require.Greater(t, seq1, uint64(0))
			require.True(t, r.Exists(s.seqKey()))
			require.Zero(t, r.TTL(s.seqKey()))

			require.NoError(t, s.Remove(ctx, k, []string{testItem(1).ID}))
			require.False(t, r.Exists(rk))
			require.True(t, r.Exists(s.seqKey()))
			require.Zero(t, r.TTL(s.seqKey()))

			require.NoError(t, push(s, k, testItem(2)))
			items2, err := s.Peek(ctx, k, 0)
			require.NoError(t, err)
			require.Len(t, items2, 1)
			require.Greater(t, items2[0].Seq, seq1)
			bounded, err := s.PeekUpTo(ctx, k, seq1, 0)
			require.NoError(t, err)
			require.Empty(t, bounded)

			// Stepping the Redis clock backwards before Clear -> Push must still advance Seq.
			r.SetTime(base.Add(-time.Hour))
			require.NoError(t, s.Clear(ctx, k))
			require.False(t, r.Exists(rk))
			require.True(t, r.Exists(s.seqKey()))

			require.NoError(t, push(s, k, testItem(3)))
			items3, err := s.Peek(ctx, k, 0)
			require.NoError(t, err)
			require.Len(t, items3, 1)
			require.Greater(t, items3[0].Seq, items2[0].Seq)
			bounded, err = s.PeekUpTo(ctx, k, items2[0].Seq, 0)
			require.NoError(t, err)
			require.Empty(t, bounded)

			// Rapid burst pushes curSeq well past nowUs; emptying and recreating under a
			// frozen clock must still produce strictly higher arrival numbers.
			r.SetTime(base)
			require.NoError(t, s.Clear(ctx, k))
			burstIDs := make([]string, 0, 50)
			for i := range 50 {
				it := testItem(100 + i)
				require.NoError(t, push(s, k, it))
				burstIDs = append(burstIDs, it.ID)
			}
			stBurst, err := s.Stat(ctx, k)
			require.NoError(t, err)
			require.NoError(t, s.Remove(ctx, k, burstIDs))
			require.False(t, r.Exists(rk))

			require.NoError(t, push(s, k, testItem(200)))
			afterBurst, err := s.Peek(ctx, k, 0)
			require.NoError(t, err)
			require.Len(t, afterBurst, 1)
			require.Greater(t, afterBurst[0].Seq, stBurst.LastSeq)
			bounded, err = s.PeekUpTo(ctx, k, stBurst.LastSeq, 0)
			require.NoError(t, err)
			require.Empty(t, bounded)

			// Expiring a list via TTL must leave the counter key intact without TTL.
			require.NoError(t, push(s, k, testItem(201), kv.WithTTL(time.Second)))
			stExp, err := s.Stat(ctx, k)
			require.NoError(t, err)
			r.FastForward(2 * time.Second)
			stGone, err := s.Stat(ctx, k)
			require.NoError(t, err)
			require.Equal(t, kv.ListStat{}, stGone)
			require.True(t, r.Exists(s.seqKey()))
			require.Zero(t, r.TTL(s.seqKey()))

			r.SetTime(base.Add(-2 * time.Hour))
			require.NoError(t, push(s, k, testItem(202)))
			afterExpire, err := s.Peek(ctx, k, 0)
			require.NoError(t, err)
			require.Len(t, afterExpire, 1)
			require.Greater(t, afterExpire[0].Seq, stExp.LastSeq)
			bounded, err = s.PeekUpTo(ctx, k, stExp.LastSeq, 0)
			require.NoError(t, err)
			require.Empty(t, bounded)
		})
	}
}

func TestListMonotonicSeqUpgradeFromExistingList(t *testing.T) {
	ctx := context.Background()
	s, r := newStore(t, "{kv}:")
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	r.SetTime(base)
	k := testKey()
	rk := s.listKey(k)

	// Simulate a list written before the store-wide counter key existed, whose
	// arrival number was already pushed above nowUs by a burst.
	preExisting := uint64(base.UnixMicro() + 500)
	preStr := strconv.FormatUint(preExisting, 10)
	r.HSet(rk, fieldSeq, preStr, fieldSize, "1", "item-0", preStr+":1")
	require.False(t, r.Exists(s.seqKey()))

	require.NoError(t, push(s, k, testItem(1)))
	st1, err := s.Stat(ctx, k)
	require.NoError(t, err)
	require.Greater(t, st1.LastSeq, preExisting)

	require.NoError(t, s.Clear(ctx, k))
	require.NoError(t, push(s, k, testItem(2)))
	items, err := s.Peek(ctx, k, 0)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Greater(t, items[0].Seq, st1.LastSeq)
	bounded, err := s.PeekUpTo(ctx, k, st1.LastSeq, 0)
	require.NoError(t, err)
	require.Empty(t, bounded)
}
