package kvstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// confEnv is one store under the conformance suite with the clock that
// sets its time.
type confEnv struct {
	s   kvAPI
	clk *fakeClock
}

// committingStore calls Commit on its Table after every operation, so the
// next operation reads from the engine and not from the overlay.
type committingStore struct {
	*Table
	log *fakeLog
	t   testing.TB
}

func (c *committingStore) sync() {
	if err := c.Table.Commit(c.log.committedLSN()); err != nil {
		c.t.Fatalf("Commit: %v", err)
	}
	if n := c.Table.OverlayBytes(); n != 0 {
		c.t.Fatalf("overlay uses %d bytes after Commit", n)
	}
}

func (c *committingStore) Set(ctx context.Context, req SetReq) (Meta, error) {
	defer c.sync()
	return c.Table.Set(ctx, req)
}

func (c *committingStore) Delete(ctx context.Context, req DeleteReq) error {
	defer c.sync()
	return c.Table.Delete(ctx, req)
}

func (c *committingStore) Extend(ctx context.Context, k Key, ttl time.Duration) error {
	defer c.sync()
	return c.Table.Extend(ctx, k, ttl)
}

func (c *committingStore) Push(ctx context.Context, req PushReq) (bool, error) {
	defer c.sync()
	return c.Table.Push(ctx, req)
}

func (c *committingStore) Remove(ctx context.Context, req RemoveReq) error {
	defer c.sync()
	return c.Table.Remove(ctx, req)
}

func (c *committingStore) Clear(ctx context.Context, k Key) error {
	defer c.sync()
	return c.Table.Clear(ctx, k)
}

func TestConformanceModel(t *testing.T) {
	runConformance(t, func(t *testing.T) confEnv {
		clk := newFakeClock(1_000_000)
		return confEnv{
			s: &modelStore{
				m:   newModel(),
				clk: clk,
			},
			clk: clk,
		}
	})
}

// TestConformanceTableOverlay never calls Commit, so every read answers
// from the overlay.
func TestConformanceTableOverlay(t *testing.T) {
	runConformance(t, func(t *testing.T) confEnv {
		clk := newFakeClock(1_000_000)
		tbl, _, _ := newTestTable(t, clk)
		return confEnv{
			s:   tbl,
			clk: clk,
		}
	})
}

// TestConformanceTableEngine calls Commit after every write, so every read
// answers from the engine.
func TestConformanceTableEngine(t *testing.T) {
	runConformance(t, func(t *testing.T) confEnv {
		clk := newFakeClock(1_000_000)
		tbl, _, log := newTestTable(t, clk)
		return confEnv{
			s: &committingStore{
				Table: tbl,
				log:   log,
				t:     t,
			},
			clk: clk,
		}
	})
}

func runConformance(t *testing.T, newEnv func(t *testing.T) confEnv) {
	cases := []struct {
		name string
		fn   func(*testing.T, confEnv)
	}{
		{"MissingValue", confMissingValue},
		{"Versions", confVersions},
		{"Expected", confExpected},
		{"ValueExpiry", confValueExpiry},
		{"SetWithoutTTLRemovesExpiry", confSetWithoutTTL},
		{"Extend", confExtend},
		{"ValueBytes", confValueBytes},
		{"ValueTooLarge", confValueTooLarge},
		{"Kinds", confKinds},
		{"InvalidKeys", confInvalidKeys},
		{"ListOrder", confListOrder},
		{"ListValueBytes", confListValueBytes},
		{"ListDuplicate", confListDuplicate},
		{"ListOverwrite", confListOverwrite},
		{"ListMaxItems", confListMaxItems},
		{"ListMaxBytes", confListMaxBytes},
		{"ListPeekMaxSeq", confListPeekMaxSeq},
		{"ListRemove", confListRemove},
		{"ListRemoveExpiry", confListRemoveExpiry},
		{"ListEmptyIsDeleted", confListEmptyIsDeleted},
		{"ListClear", confListClear},
		{"ListExpiry", confListExpiry},
		{"ListItemIDs", confListItemIDs},
		{"ListTooLarge", confListTooLarge},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.fn(t, newEnv(t))
		})
	}
}

var bg = context.Background()

func mustSet(t *testing.T, s kvAPI, req SetReq) Meta {
	t.Helper()
	meta, err := s.Set(bg, req)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	return meta
}

func mustGet(t *testing.T, s kvAPI, k Key) (Meta, []byte) {
	t.Helper()
	meta, val, err := s.Get(bg, k, nil)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return meta, val
}

func wantErr(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error %v, want %v", got, want)
	}
}

func wantNotFound(t *testing.T, s kvAPI, k Key) {
	t.Helper()
	meta, val, err := s.Get(bg, k, nil)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get error %v, want ErrNotFound", err)
	}
	if meta != (Meta{}) || len(val) != 0 {
		t.Fatalf("Get of a missing key returned meta %+v and %d bytes", meta, len(val))
	}
}

func wantMeta(t *testing.T, got Meta, version uint64, exp int64, valueLen int) {
	t.Helper()
	want := Meta{
		Version:     version,
		ExpiresAtMS: exp,
		ValueLen:    uint32(valueLen),
	}
	if got != want {
		t.Fatalf("meta %+v, want %+v", got, want)
	}
}

func mustPush(t *testing.T, s kvAPI, req PushReq) bool {
	t.Helper()
	added, err := s.Push(bg, req)
	if err != nil {
		t.Fatalf("Push %s: %v", req.Item.ID, err)
	}
	return added
}

func mustPeek(t *testing.T, s kvAPI, k Key, limit int, maxSeq uint64) []Item {
	t.Helper()
	items, err := s.Peek(bg, k, limit, maxSeq)
	if err != nil {
		t.Fatalf("Peek: %v", err)
	}
	return items
}

func mustStat(t *testing.T, s kvAPI, k Key) ListStat {
	t.Helper()
	st, err := s.Stat(bg, k)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	return st
}

func mustRemove(t *testing.T, s kvAPI, req RemoveReq) {
	t.Helper()
	if err := s.Remove(bg, req); err != nil {
		t.Fatalf("Remove: %v", err)
	}
}

// wantItems compares ids, arrival numbers and value bytes.  a nil value
// and an empty value are equal.
func wantItems(t *testing.T, got, want []Item) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d items %v, want %d %v", len(got), itemIDs(got), len(want), itemIDs(want))
	}
	for i := range want {
		if got[i].ID != want[i].ID || got[i].Seq != want[i].Seq || !bytes.Equal(got[i].Value, want[i].Value) {
			t.Fatalf("item %d is %s seq %d with %d bytes, want %s seq %d with %d bytes",
				i, got[i].ID, got[i].Seq, len(got[i].Value), want[i].ID, want[i].Seq, len(want[i].Value))
		}
	}
}

func itemIDs(items []Item) []string {
	out := make([]string, len(items))
	for i := range items {
		out[i] = items[i].ID
	}
	return out
}

func testItem(n int) Item {
	return Item{
		ID:    fmt.Sprintf("item-%d", n),
		Value: fmt.Appendf(nil, `{"n":%d}`, n),
	}
}

// seqItem returns testItem(n) with the arrival number a store gives it.
func seqItem(n int, seq uint64) Item {
	it := testItem(n)
	it.Seq = seq
	return it
}

func confMissingValue(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	wantNotFound(t, e.s, k)
	if err := e.s.Delete(bg, DeleteReq{Key: k}); err != nil {
		t.Fatalf("Delete of a missing key: %v", err)
	}
	if err := e.s.Delete(bg, DeleteReq{Key: k, Expected: new(uint64(0))}); err != nil {
		t.Fatalf("Delete with expected 0 of a missing key: %v", err)
	}
	wantErr(t, e.s.Delete(bg, DeleteReq{Key: k, Expected: new(uint64(1))}), ErrConflict)

	// Extend does not create the key.
	wantErr(t, e.s.Extend(bg, k, time.Hour), ErrNotFound)
	wantNotFound(t, e.s, k)
}

func confVersions(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	wantMeta(t, mustSet(t, e.s, SetReq{Key: k, Value: []byte("one")}), 1, 0, 3)
	wantMeta(t, mustSet(t, e.s, SetReq{Key: k, Value: []byte("two!")}), 2, 0, 4)
	meta, val := mustGet(t, e.s, k)
	wantMeta(t, meta, 2, 0, 4)
	if string(val) != "two!" {
		t.Fatalf("value %q", val)
	}

	// Get appends to the buffer it is given.
	_, val, err := e.s.Get(bg, k, []byte("head-"))
	if err != nil || string(val) != "head-two!" {
		t.Fatalf("Get into a buffer returned %q, %v", val, err)
	}

	// a key that was deleted starts at version 1 again.
	if err := e.s.Delete(bg, DeleteReq{Key: k}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	wantNotFound(t, e.s, k)
	wantMeta(t, mustSet(t, e.s, SetReq{Key: k, Value: []byte("three")}), 1, 0, 5)

	// another key has its own versions.
	k2 := valueKey(t, 2, "a")
	wantMeta(t, mustSet(t, e.s, SetReq{Key: k2, Value: []byte("x")}), 1, 0, 1)
	meta, _ = mustGet(t, e.s, k)
	wantMeta(t, meta, 1, 0, 5)
}

func confExpected(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	wantMeta(t, mustSet(t, e.s, SetReq{Key: k, Value: []byte("v1"), Expected: new(uint64(0))}), 1, 0, 2)

	_, err := e.s.Set(bg, SetReq{Key: k, Value: []byte("no"), Expected: new(uint64(0))})
	wantErr(t, err, ErrConflict)
	_, err = e.s.Set(bg, SetReq{Key: k, Value: []byte("no"), Expected: new(uint64(2))})
	wantErr(t, err, ErrConflict)
	meta, val := mustGet(t, e.s, k)
	wantMeta(t, meta, 1, 0, 2)
	if string(val) != "v1" {
		t.Fatalf("a conflict changed the value to %q", val)
	}

	wantMeta(t, mustSet(t, e.s, SetReq{Key: k, Value: []byte("v2"), Expected: new(uint64(1))}), 2, 0, 2)
	_, err = e.s.Set(bg, SetReq{Key: k, Value: []byte("no"), Expected: new(uint64(1))})
	wantErr(t, err, ErrConflict)

	wantErr(t, e.s.Delete(bg, DeleteReq{Key: k, Expected: new(uint64(1))}), ErrConflict)
	wantErr(t, e.s.Delete(bg, DeleteReq{Key: k, Expected: new(uint64(0))}), ErrConflict)
	meta, _ = mustGet(t, e.s, k)
	wantMeta(t, meta, 2, 0, 2)
	if err := e.s.Delete(bg, DeleteReq{Key: k, Expected: new(uint64(2))}); err != nil {
		t.Fatalf("Delete with the right version: %v", err)
	}
	wantNotFound(t, e.s, k)

	// a missing key has version 0 for a write that expects a version.
	_, err = e.s.Set(bg, SetReq{Key: k, Value: []byte("no"), Expected: new(uint64(2))})
	wantErr(t, err, ErrConflict)
	wantNotFound(t, e.s, k)
}

func confValueExpiry(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	now := e.clk.ms.Load()
	wantMeta(t, mustSet(t, e.s, SetReq{Key: k, Value: []byte("v"), TTL: time.Second}), 1, now+1000, 1)
	mustSet(t, e.s, SetReq{Key: k, Value: []byte("v"), TTL: time.Second})

	e.clk.advance(999 * time.Millisecond)
	meta, _ := mustGet(t, e.s, k)
	wantMeta(t, meta, 2, now+1000, 1)

	// at the expiry time the key reads as missing and has version 0.
	e.clk.advance(time.Millisecond)
	wantNotFound(t, e.s, k)
	wantErr(t, e.s.Extend(bg, k, time.Hour), ErrNotFound)
	wantErr(t, e.s.Delete(bg, DeleteReq{Key: k, Expected: new(uint64(2))}), ErrConflict)
	_, err := e.s.Set(bg, SetReq{Key: k, Value: []byte("w"), Expected: new(uint64(2))})
	wantErr(t, err, ErrConflict)
	if err := e.s.Delete(bg, DeleteReq{Key: k}); err != nil {
		t.Fatalf("Delete of an expired key: %v", err)
	}

	// a Set on an expired key is a first write.
	wantMeta(t, mustSet(t, e.s, SetReq{Key: k, Value: []byte("new"), Expected: new(uint64(0))}), 1, 0, 3)
	meta, val := mustGet(t, e.s, k)
	wantMeta(t, meta, 1, 0, 3)
	if string(val) != "new" {
		t.Fatalf("value %q", val)
	}

	// a TTL under one millisecond is no expiry.
	wantMeta(t, mustSet(t, e.s, SetReq{Key: k, Value: []byte("x"), TTL: time.Microsecond}), 2, 0, 1)
}

func confSetWithoutTTL(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	now := e.clk.ms.Load()
	wantMeta(t, mustSet(t, e.s, SetReq{Key: k, Value: []byte("v"), TTL: time.Second}), 1, now+1000, 1)
	wantMeta(t, mustSet(t, e.s, SetReq{Key: k, Value: []byte("v")}), 2, 0, 1)
	e.clk.advance(time.Hour)
	meta, _ := mustGet(t, e.s, k)
	wantMeta(t, meta, 2, 0, 1)
}

func confExtend(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	now := e.clk.ms.Load()

	// a key with no expiry keeps none.
	mustSet(t, e.s, SetReq{Key: k, Value: []byte("val")})
	if err := e.s.Extend(bg, k, time.Hour); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	meta, _ := mustGet(t, e.s, k)
	wantMeta(t, meta, 1, 0, 3)

	mustSet(t, e.s, SetReq{Key: k, Value: []byte("val"), TTL: 10 * time.Second})

	// an earlier or equal expiry changes nothing.
	for _, ttl := range []time.Duration{time.Second, 10 * time.Second, 0, -time.Second} {
		if err := e.s.Extend(bg, k, ttl); err != nil {
			t.Fatalf("Extend %v: %v", ttl, err)
		}
		meta, _ = mustGet(t, e.s, k)
		wantMeta(t, meta, 2, now+10_000, 3)
	}

	// a later expiry moves it.  the version and the value stay.
	e.clk.advance(4 * time.Second)
	if err := e.s.Extend(bg, k, 10*time.Second); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	meta, val := mustGet(t, e.s, k)
	wantMeta(t, meta, 2, now+14_000, 3)
	if string(val) != "val" {
		t.Fatalf("Extend changed the value to %q", val)
	}

	// a write with the version from before the Extend does not conflict.
	e.clk.advance(7 * time.Second)
	wantMeta(t, mustSet(t, e.s, SetReq{Key: k, Value: []byte("val2"), Expected: new(uint64(2)), TTL: time.Second}), 3, now+12_000, 4)
	if err := e.s.Extend(bg, k, 2*time.Second); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	if err := e.s.Extend(bg, k, 3*time.Second); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	meta, val = mustGet(t, e.s, k)
	wantMeta(t, meta, 3, now+14_000, 4)
	if string(val) != "val2" {
		t.Fatalf("value %q", val)
	}

	e.clk.advance(3 * time.Second)
	wantErr(t, e.s.Extend(bg, k, time.Hour), ErrNotFound)
	wantNotFound(t, e.s, k)
}

func confValueBytes(t *testing.T, e confEnv) {
	vals := [][]byte{
		{},
		{0},
		{0, 255, ':', 0},
		bytes.Repeat([]byte{0xAB}, 300),
		bytes.Repeat([]byte("0123456789abcdef"), 4096),
	}
	for i, v := range vals {
		k := valueKey(t, 1, fmt.Sprintf("k%d", i))
		wantMeta(t, mustSet(t, e.s, SetReq{Key: k, Value: v}), 1, 0, len(v))
	}
	for i, v := range vals {
		k := valueKey(t, 1, fmt.Sprintf("k%d", i))
		meta, got := mustGet(t, e.s, k)
		wantMeta(t, meta, 1, 0, len(v))
		if !bytes.Equal(got, v) {
			t.Fatalf("value %d has other bytes", i)
		}
	}

	// the store keeps its own copy of the bytes.
	k := valueKey(t, 1, "own")
	buf := []byte("first")
	mustSet(t, e.s, SetReq{Key: k, Value: buf})
	copy(buf, "XXXXX")
	if _, got := mustGet(t, e.s, k); string(got) != "first" {
		t.Fatalf("the store shares the caller's buffer, value %q", got)
	}
}

func confValueTooLarge(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	big := make([]byte, MaxValueBytes+1)
	_, err := e.s.Set(bg, SetReq{Key: k, Value: big})
	wantErr(t, err, ErrTooLarge)
	wantNotFound(t, e.s, k)

	big[MaxValueBytes-1] = 7
	wantMeta(t, mustSet(t, e.s, SetReq{Key: k, Value: big[:MaxValueBytes]}), 1, 0, MaxValueBytes)
	meta, got := mustGet(t, e.s, k)
	wantMeta(t, meta, 1, 0, MaxValueBytes)
	if !bytes.Equal(got, big[:MaxValueBytes]) {
		t.Fatalf("the largest value has other bytes")
	}
}

func confKinds(t *testing.T, e confEnv) {
	vk := valueKey(t, 1, "same")
	lk := listKey(t, 1, "same")

	// the same names in two kinds are two entries.
	mustSet(t, e.s, SetReq{Key: vk, Value: []byte("value")})
	if !mustPush(t, e.s, PushReq{Key: lk, Item: testItem(1)}) {
		t.Fatalf("Push returned false")
	}
	if _, val := mustGet(t, e.s, vk); string(val) != "value" {
		t.Fatalf("value %q", val)
	}
	wantItems(t, mustPeek(t, e.s, lk, 0, 0), []Item{seqItem(1, 1)})
	if err := e.s.Delete(bg, DeleteReq{Key: vk}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	wantItems(t, mustPeek(t, e.s, lk, 0, 0), []Item{seqItem(1, 1)})
	mustSet(t, e.s, SetReq{Key: vk, Value: []byte("value")})
	if err := e.s.Clear(bg, lk); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if _, val := mustGet(t, e.s, vk); string(val) != "value" {
		t.Fatalf("value %q", val)
	}

	// a value operation refuses a list key, and a list operation refuses a
	// value key.
	_, _, err := e.s.Get(bg, lk, nil)
	wantErr(t, err, ErrInvalidKey)
	_, err = e.s.Set(bg, SetReq{Key: lk, Value: []byte("x")})
	wantErr(t, err, ErrInvalidKey)
	wantErr(t, e.s.Delete(bg, DeleteReq{Key: lk}), ErrInvalidKey)
	wantErr(t, e.s.Extend(bg, lk, time.Hour), ErrInvalidKey)

	_, err = e.s.Push(bg, PushReq{Key: vk, Item: testItem(1)})
	wantErr(t, err, ErrInvalidKey)
	_, err = e.s.Peek(bg, vk, 0, 0)
	wantErr(t, err, ErrInvalidKey)
	wantErr(t, e.s.Remove(bg, RemoveReq{Key: vk, IDs: []string{"a"}}), ErrInvalidKey)
	wantErr(t, e.s.Clear(bg, vk), ErrInvalidKey)
	_, err = e.s.Stat(bg, vk)
	wantErr(t, err, ErrInvalidKey)
}

func confInvalidKeys(t *testing.T, e confEnv) {
	var zero Key
	_, _, err := e.s.Get(bg, zero, nil)
	wantErr(t, err, ErrInvalidKey)
	_, err = e.s.Set(bg, SetReq{Key: zero})
	wantErr(t, err, ErrInvalidKey)

	// a key that NewKey did not build can have lengths past the arrays.
	bad := valueKey(t, 1, "a")
	bad.NSLen = MaxPartLen + 1
	_, err = e.s.Set(bg, SetReq{Key: bad})
	wantErr(t, err, ErrInvalidKey)
	bad = listKey(t, 1, "a")
	bad.NameLen = 0
	_, err = e.s.Push(bg, PushReq{Key: bad, Item: testItem(1)})
	wantErr(t, err, ErrInvalidKey)
}

func confListOrder(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")

	// a missing list has no items and the zero stat.
	if items := mustPeek(t, e.s, k, 0, 0); len(items) != 0 {
		t.Fatalf("a missing list has %d items", len(items))
	}
	if st := mustStat(t, e.s, k); st != (ListStat{}) {
		t.Fatalf("stat of a missing list %+v", st)
	}

	var want []Item
	var size uint64
	for i := range 12 {
		if !mustPush(t, e.s, PushReq{Key: k, Item: testItem(i)}) {
			t.Fatalf("Push %d returned false", i)
		}
		want = append(want, seqItem(i, uint64(i+1)))
		size += uint64(len(testItem(i).Value))
	}
	wantItems(t, mustPeek(t, e.s, k, 0, 0), want)
	wantItems(t, mustPeek(t, e.s, k, 2, 0), want[:2])
	wantItems(t, mustPeek(t, e.s, k, -1, 0), want)
	wantItems(t, mustPeek(t, e.s, k, 20, 0), want)

	want2 := ListStat{
		Count:   12,
		Bytes:   size,
		LastSeq: 12,
	}
	if st := mustStat(t, e.s, k); st != want2 {
		t.Fatalf("stat %+v, want %+v", st, want2)
	}
}

func confListValueBytes(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	items := []Item{
		{ID: "json", Seq: 1, Value: []byte("{ \"z\": 1,\n  \"a\" : \"<a href=\\\"x:y\\\">&</a>\" }")},
		{ID: "nul", Seq: 2, Value: []byte(`{"s":"a\u0000b"}`)},
		{ID: "binary", Seq: 3, Value: []byte{0, 255, ':', 0}},
		{ID: "empty", Seq: 4, Value: []byte{}},
		{ID: "long", Seq: 5, Value: bytes.Repeat([]byte{9}, 5000)},
		{ID: "0123456789abcdef0123456789abcdef", Seq: 6, Value: []byte("max id")},
	}
	for _, it := range items {
		if !mustPush(t, e.s, PushReq{Key: k, Item: it}) {
			t.Fatalf("Push %s returned false", it.ID)
		}
	}
	wantItems(t, mustPeek(t, e.s, k, 0, 0), items)

	// the store keeps its own copy of the bytes, and so does the caller of
	// Peek.
	buf := []byte("first")
	mustPush(t, e.s, PushReq{Key: listKey(t, 1, "own"), Item: Item{ID: "a", Value: buf}})
	copy(buf, "XXXXX")
	got := mustPeek(t, e.s, listKey(t, 1, "own"), 0, 0)
	wantItems(t, got, []Item{{ID: "a", Seq: 1, Value: []byte("first")}})
	copy(got[0].Value, "YYYYY")
	wantItems(t, mustPeek(t, e.s, listKey(t, 1, "own"), 0, 0), []Item{{ID: "a", Seq: 1, Value: []byte("first")}})
}

func confListDuplicate(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	now := e.clk.ms.Load()
	a, b := testItem(1), testItem(2)
	mustPush(t, e.s, PushReq{Key: k, Item: a, TTL: time.Hour})
	mustPush(t, e.s, PushReq{Key: k, Item: b, TTL: time.Hour})

	// the same ID with other bytes is a duplicate.  the first bytes stay,
	// and the expiry does not change.
	dup := a
	dup.Value = []byte(`{"other":true}`)
	e.clk.advance(time.Minute)
	if mustPush(t, e.s, PushReq{Key: k, Item: a}) || mustPush(t, e.s, PushReq{Key: k, Item: dup, TTL: 2 * time.Hour}) {
		t.Fatalf("a duplicate push returned true")
	}
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{seqItem(1, 1), seqItem(2, 2)})
	if st := mustStat(t, e.s, k); st.ExpiresAtMS != now+3_600_000 || st.LastSeq != 2 {
		t.Fatalf("a duplicate push changed the stat to %+v", st)
	}

	// after a remove, the same ID goes to the end with a new arrival number.
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{a.ID}})
	if !mustPush(t, e.s, PushReq{Key: k, Item: a}) {
		t.Fatalf("Push after Remove returned false")
	}
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{seqItem(2, 2), seqItem(1, 3)})
}

func confListOverwrite(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	now := e.clk.ms.Load()
	a, b := testItem(1), testItem(2)
	mustPush(t, e.s, PushReq{Key: k, Item: a, Overwrite: true, MaxItems: 2})
	mustPush(t, e.s, PushReq{Key: k, Item: b, Overwrite: true, MaxItems: 2})

	// a replacement keeps the position and the arrival number, and
	// MaxItems is not checked.  it sets the expiry.
	updated := Item{ID: a.ID, Seq: 1, Value: []byte(`{"n":1,"updated":true}`)}
	if !mustPush(t, e.s, PushReq{Key: k, Item: updated, Overwrite: true, MaxItems: 2, TTL: time.Hour}) {
		t.Fatalf("an overwrite returned false")
	}
	if !mustPush(t, e.s, PushReq{Key: k, Item: updated, Overwrite: true, MaxItems: 1, TTL: time.Hour}) {
		t.Fatalf("an overwrite past MaxItems returned false")
	}
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{updated, seqItem(2, 2)})
	want := ListStat{
		Count:       2,
		Bytes:       uint64(len(updated.Value) + len(b.Value)),
		LastSeq:     2,
		ExpiresAtMS: now + 3_600_000,
	}
	if st := mustStat(t, e.s, k); st != want {
		t.Fatalf("stat %+v, want %+v", st, want)
	}

	// MaxBytes is checked against the new total.
	maxBytes := int64(len(updated.Value) + len(b.Value))
	tooBig := Item{ID: a.ID, Value: append([]byte(`{"pad":"xx","n":1}`), updated.Value...)}
	_, err := e.s.Push(bg, PushReq{Key: k, Item: tooBig, Overwrite: true, MaxBytes: maxBytes})
	wantErr(t, err, ErrFull)
	if st := mustStat(t, e.s, k); st != want {
		t.Fatalf("a full push changed the stat to %+v", st)
	}

	// a smaller value gives bytes back, and the push without a TTL removes
	// the expiry.
	smaller := Item{ID: a.ID, Seq: 1, Value: []byte(`{}`)}
	mustPush(t, e.s, PushReq{Key: k, Item: smaller, Overwrite: true, MaxBytes: maxBytes})
	biggerB := Item{ID: b.ID, Seq: 2, Value: []byte(`{"n":2,"extra":"fits"}`)}
	mustPush(t, e.s, PushReq{Key: k, Item: biggerB, Overwrite: true, MaxBytes: maxBytes})
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{smaller, biggerB})
	want = ListStat{
		Count:   2,
		Bytes:   uint64(len(smaller.Value) + len(biggerB.Value)),
		LastSeq: 2,
	}
	if st := mustStat(t, e.s, k); st != want {
		t.Fatalf("stat %+v, want %+v", st, want)
	}
}

func confListMaxItems(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	for i := range 3 {
		mustPush(t, e.s, PushReq{Key: k, Item: testItem(i), MaxItems: 3})
	}
	_, err := e.s.Push(bg, PushReq{Key: k, Item: testItem(99), MaxItems: 3})
	wantErr(t, err, ErrFull)

	// an item that is in a full list is a duplicate, not an error.
	if mustPush(t, e.s, PushReq{Key: k, Item: testItem(0), MaxItems: 3}) {
		t.Fatalf("a duplicate push returned true")
	}
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{seqItem(0, 1), seqItem(1, 2), seqItem(2, 3)})

	// a push with no limit is not bound by the limit of an earlier push.
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(3)})

	// a remove makes room.  the refused push did not use an arrival number.
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{testItem(0).ID, testItem(1).ID}})
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(100), MaxItems: 3})
	_, err = e.s.Push(bg, PushReq{Key: k, Item: testItem(101), MaxItems: 3})
	wantErr(t, err, ErrFull)
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{seqItem(2, 3), seqItem(3, 4), seqItem(100, 5)})
}

func confListMaxBytes(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	const count = 4
	const size = 1024
	big := func(n int) Item {
		return Item{
			ID:    fmt.Sprintf("big-%d", n),
			Value: bytes.Repeat([]byte{'a'}, size),
		}
	}
	small := Item{ID: "small", Value: []byte(`1`)}

	// count values of this size are exactly the limit.
	for i := range count {
		mustPush(t, e.s, PushReq{Key: k, Item: big(i), MaxBytes: count * size})
	}
	_, err := e.s.Push(bg, PushReq{Key: k, Item: big(count), MaxBytes: count * size})
	wantErr(t, err, ErrFull)
	_, err = e.s.Push(bg, PushReq{Key: k, Item: small, MaxBytes: count * size})
	wantErr(t, err, ErrFull)
	if st := mustStat(t, e.s, k); st.Count != count || st.Bytes != count*size {
		t.Fatalf("stat %+v", st)
	}

	// MaxBytes counts values only, so an empty value fits.
	mustPush(t, e.s, PushReq{Key: k, Item: Item{ID: "empty"}, MaxBytes: count * size})

	// a remove gives the bytes of the item back.
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{big(0).ID}})
	mustPush(t, e.s, PushReq{Key: k, Item: big(count + 1), MaxBytes: count * size})
	_, err = e.s.Push(bg, PushReq{Key: k, Item: small, MaxBytes: count * size})
	wantErr(t, err, ErrFull)
}

func confListPeekMaxSeq(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	for i := range 5 {
		mustPush(t, e.s, PushReq{Key: k, Item: testItem(i)})
	}
	all := []Item{seqItem(0, 1), seqItem(1, 2), seqItem(2, 3), seqItem(3, 4), seqItem(4, 5)}
	wantItems(t, mustPeek(t, e.s, k, 0, 3), all[:3])
	wantItems(t, mustPeek(t, e.s, k, 2, 3), all[:2])
	wantItems(t, mustPeek(t, e.s, k, 4, 3), all[:3])
	wantItems(t, mustPeek(t, e.s, k, 0, 5), all)
	wantItems(t, mustPeek(t, e.s, k, 0, 99), all)

	// items that arrive after the bound was taken are not returned, and
	// an overwrite keeps the arrival number.
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(5)})
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{testItem(1).ID}})
	upd := Item{ID: testItem(2).ID, Seq: 3, Value: []byte("new")}
	mustPush(t, e.s, PushReq{Key: k, Item: upd, Overwrite: true})
	wantItems(t, mustPeek(t, e.s, k, 0, 5), []Item{all[0], upd, all[3], all[4]})
	wantItems(t, mustPeek(t, e.s, k, 0, 3), []Item{all[0], upd})
	wantItems(t, mustPeek(t, e.s, k, 0, 2), []Item{all[0]})
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{all[0], upd, all[3], all[4], seqItem(5, 6)})
}

func confListRemove(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")

	// a missing list is not an error.
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{"a"}})
	mustRemove(t, e.s, RemoveReq{Key: k})

	for i := range 5 {
		mustPush(t, e.s, PushReq{Key: k, Item: testItem(i)})
	}
	// unknown ids and an id that is given twice are ignored.
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{testItem(1).ID, "unknown", testItem(3).ID, testItem(1).ID}})
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{seqItem(0, 1), seqItem(2, 3), seqItem(4, 5)})
	want := ListStat{
		Count:   3,
		Bytes:   uint64(len(testItem(0).Value) + len(testItem(2).Value) + len(testItem(4).Value)),
		LastSeq: 5,
	}
	if st := mustStat(t, e.s, k); st != want {
		t.Fatalf("stat %+v, want %+v", st, want)
	}

	// a second remove of the same ids changes nothing.
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{testItem(1).ID, testItem(3).ID}})
	if st := mustStat(t, e.s, k); st != want {
		t.Fatalf("stat %+v, want %+v", st, want)
	}

	// the last arrival number does not go down when the last item goes.
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{testItem(4).ID}})
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(9)})
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{seqItem(0, 1), seqItem(2, 3), seqItem(9, 6)})
}

func confListRemoveExpiry(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	now := e.clk.ms.Load()
	for i := range 4 {
		mustPush(t, e.s, PushReq{Key: k, Item: testItem(i), TTL: time.Hour})
	}

	// a remove that removes nothing does not change the expiry.
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{"unknown"}})
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{"unknown"}, TTL: 2 * time.Hour})
	if st := mustStat(t, e.s, k); st.ExpiresAtMS != now+3_600_000 {
		t.Fatalf("expiry %d after a remove of nothing, want %d", st.ExpiresAtMS, now+3_600_000)
	}

	// a remove that removes an item sets the expiry from its TTL.
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{testItem(0).ID}, TTL: 2 * time.Hour})
	if st := mustStat(t, e.s, k); st.ExpiresAtMS != now+7_200_000 {
		t.Fatalf("expiry %d, want %d", st.ExpiresAtMS, now+7_200_000)
	}

	// without a TTL it removes the expiry.
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{testItem(1).ID}})
	if st := mustStat(t, e.s, k); st.ExpiresAtMS != 0 || st.Count != 2 {
		t.Fatalf("stat %+v", st)
	}
	e.clk.advance(3 * time.Hour)
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{seqItem(2, 3), seqItem(3, 4)})
}

func confListEmptyIsDeleted(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(1)})
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(2)})
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{testItem(1).ID}})
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{testItem(2).ID}, TTL: time.Hour})

	// the list is gone with its counters.
	if st := mustStat(t, e.s, k); st != (ListStat{}) {
		t.Fatalf("stat of an emptied list %+v", st)
	}
	if items := mustPeek(t, e.s, k, 0, 0); len(items) != 0 {
		t.Fatalf("an emptied list has %d items", len(items))
	}

	// a new list starts its arrival numbers at 1.
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(3)})
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{seqItem(3, 1)})
	want := ListStat{
		Count:   1,
		Bytes:   uint64(len(testItem(3).Value)),
		LastSeq: 1,
	}
	if st := mustStat(t, e.s, k); st != want {
		t.Fatalf("stat %+v, want %+v", st, want)
	}

	// one remove of every item deletes the list too.
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(4)})
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{testItem(3).ID, testItem(4).ID}})
	if st := mustStat(t, e.s, k); st != (ListStat{}) {
		t.Fatalf("stat of an emptied list %+v", st)
	}
}

func confListClear(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	if err := e.s.Clear(bg, k); err != nil {
		t.Fatalf("Clear of a missing list: %v", err)
	}
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(1)})
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(2)})
	if err := e.s.Clear(bg, k); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if items := mustPeek(t, e.s, k, 0, 0); len(items) != 0 {
		t.Fatalf("a cleared list has %d items", len(items))
	}
	if st := mustStat(t, e.s, k); st != (ListStat{}) {
		t.Fatalf("stat of a cleared list %+v", st)
	}

	// the item that was cleared is not a duplicate in the new list.
	if !mustPush(t, e.s, PushReq{Key: k, Item: testItem(2)}) {
		t.Fatalf("Push after Clear returned false")
	}
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{seqItem(2, 1)})
}

func confListExpiry(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	now := e.clk.ms.Load()
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(1), TTL: time.Second})
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(2), TTL: time.Second})
	if st := mustStat(t, e.s, k); st.ExpiresAtMS != now+1000 || st.Count != 2 {
		t.Fatalf("stat %+v", st)
	}

	// an expired list reads as missing, and its items do not count.
	e.clk.advance(time.Second)
	if items := mustPeek(t, e.s, k, 0, 0); len(items) != 0 {
		t.Fatalf("an expired list has %d items", len(items))
	}
	if st := mustStat(t, e.s, k); st != (ListStat{}) {
		t.Fatalf("stat of an expired list %+v", st)
	}
	mustRemove(t, e.s, RemoveReq{Key: k, IDs: []string{testItem(1).ID}})
	if err := e.s.Clear(bg, k); err != nil {
		t.Fatalf("Clear of an expired list: %v", err)
	}

	// a push to an expired list starts a new list.
	if !mustPush(t, e.s, PushReq{Key: k, Item: testItem(2), MaxItems: 1, TTL: time.Second}) {
		t.Fatalf("Push to an expired list returned false")
	}
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{seqItem(2, 1)})

	// a push without a TTL removes the expiry.
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(3)})
	e.clk.advance(time.Hour)
	want := ListStat{
		Count:   2,
		Bytes:   uint64(len(testItem(2).Value) + len(testItem(3).Value)),
		LastSeq: 2,
	}
	if st := mustStat(t, e.s, k); st != want {
		t.Fatalf("stat %+v, want %+v", st, want)
	}
}

func confListItemIDs(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	mustPush(t, e.s, PushReq{Key: k, Item: testItem(1)})
	for _, id := range []string{"", "a/b", "a b", "a#b", "0123456789abcdef0123456789abcdefX", "a\x00"} {
		_, err := e.s.Push(bg, PushReq{Key: k, Item: Item{ID: id}})
		wantErr(t, err, ErrInvalidKey)
		wantErr(t, e.s.Remove(bg, RemoveReq{Key: k, IDs: []string{testItem(1).ID, id}}), ErrInvalidKey)
	}
	wantItems(t, mustPeek(t, e.s, k, 0, 0), []Item{seqItem(1, 1)})
}

func confListTooLarge(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")

	// one item larger than the cap is refused before the list is read.
	_, err := e.s.Push(bg, PushReq{Key: k, Item: Item{ID: "huge", Value: make([]byte, MaxValueBytes+1)}})
	wantErr(t, err, ErrTooLarge)

	// four values of a quarter of the cap fit as values, but the list
	// with its directory does not.  the caller's limits do not change that.
	quarter := make([]byte, MaxValueBytes/4)
	for i := range 3 {
		mustPush(t, e.s, PushReq{Key: k, Item: Item{ID: fmt.Sprintf("q%d", i), Value: quarter}})
	}
	_, err = e.s.Push(bg, PushReq{Key: k, Item: Item{ID: "q3", Value: quarter}})
	wantErr(t, err, ErrTooLarge)
	_, err = e.s.Push(bg, PushReq{Key: k, Item: Item{ID: "q3", Value: quarter}, MaxBytes: 1 << 40, MaxItems: 100})
	wantErr(t, err, ErrTooLarge)
	_, err = e.s.Push(bg, PushReq{Key: k, Item: Item{ID: "q0", Value: make([]byte, MaxValueBytes/2)}, Overwrite: true})
	wantErr(t, err, ErrTooLarge)

	want := ListStat{
		Count:   3,
		Bytes:   uint64(3 * len(quarter)),
		LastSeq: 3,
	}
	if st := mustStat(t, e.s, k); st != want {
		t.Fatalf("stat %+v, want %+v", st, want)
	}

	// a value that fills the list to exactly the cap fits.
	room := MaxValueBytes - (listHeadLen + 4*listEntryLen(2) + 3*len(quarter))
	mustPush(t, e.s, PushReq{Key: k, Item: Item{ID: "q3", Value: make([]byte, room)}})
	_, err = e.s.Push(bg, PushReq{Key: k, Item: Item{ID: "q4"}})
	wantErr(t, err, ErrTooLarge)
}
