package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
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

func (c *committingStore) Set(ctx context.Context, req kvstore.SetReq) (kvstore.Meta, error) {
	defer c.sync()
	return c.Table.Set(ctx, req)
}

func (c *committingStore) Delete(ctx context.Context, req kvstore.DeleteReq) error {
	defer c.sync()
	return c.Table.Delete(ctx, req)
}

func (c *committingStore) Extend(ctx context.Context, k kvstore.Key, expiresAtMS int64) error {
	defer c.sync()
	return c.Table.Extend(ctx, k, expiresAtMS)
}

func (c *committingStore) Push(ctx context.Context, req kvstore.PushReq) (bool, error) {
	defer c.sync()
	return c.Table.Push(ctx, req)
}

func (c *committingStore) Remove(ctx context.Context, req kvstore.RemoveReq) error {
	defer c.sync()
	return c.Table.Remove(ctx, req)
}

func (c *committingStore) Clear(ctx context.Context, k kvstore.Key) error {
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

// periodicCommitStore commits every 2 writes so reads and writes continuously
// merge overlay records with committed engine records.
type periodicCommitStore struct {
	*Table
	log   *fakeLog
	t     testing.TB
	count int
}

func (p *periodicCommitStore) tick() {
	p.count++
	if p.count%2 == 0 {
		if err := p.Table.Commit(p.log.committedLSN()); err != nil {
			p.t.Fatalf("Commit: %v", err)
		}
	}
}

func (p *periodicCommitStore) Set(ctx context.Context, req kvstore.SetReq) (kvstore.Meta, error) {
	defer p.tick()
	return p.Table.Set(ctx, req)
}

func (p *periodicCommitStore) Delete(ctx context.Context, req kvstore.DeleteReq) error {
	defer p.tick()
	return p.Table.Delete(ctx, req)
}

func (p *periodicCommitStore) Extend(ctx context.Context, k kvstore.Key, expiresAtMS int64) error {
	defer p.tick()
	return p.Table.Extend(ctx, k, expiresAtMS)
}

func (p *periodicCommitStore) Push(ctx context.Context, req kvstore.PushReq) (bool, error) {
	defer p.tick()
	return p.Table.Push(ctx, req)
}

func (p *periodicCommitStore) Remove(ctx context.Context, req kvstore.RemoveReq) error {
	defer p.tick()
	return p.Table.Remove(ctx, req)
}

func (p *periodicCommitStore) Clear(ctx context.Context, k kvstore.Key) error {
	defer p.tick()
	return p.Table.Clear(ctx, k)
}

func TestConformanceTableMixedOverlayEngine(t *testing.T) {
	runConformance(t, func(t *testing.T) confEnv {
		clk := newFakeClock(1_000_000)
		tbl, _, log := newTestTable(t, clk)
		return confEnv{
			s: &periodicCommitStore{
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
		{"AbsoluteExpiry", confAbsoluteExpiry},
		{"DeleteExpectedExpiry", confDeleteExpectedExpiry},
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
		{"ListAbsoluteExpiry", confListAbsoluteExpiry},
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

func mustSet(t *testing.T, s kvAPI, req kvstore.SetReq) kvstore.Meta {
	t.Helper()
	meta, err := s.Set(bg, req)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	return meta
}

func mustGet(t *testing.T, s kvAPI, k kvstore.Key) (kvstore.Meta, []byte) {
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

func wantNotFound(t *testing.T, s kvAPI, k kvstore.Key) {
	t.Helper()
	meta, val, err := s.Get(bg, k, nil)
	if !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatalf("Get error %v, want ErrNotFound", err)
	}
	if meta != (kvstore.Meta{}) || len(val) != 0 {
		t.Fatalf("Get of a missing key returned meta %+v and %d bytes", meta, len(val))
	}
}

func wantMeta(t *testing.T, got kvstore.Meta, version uint64, exp int64, valueLen int) {
	t.Helper()
	want := kvstore.Meta{
		Version:     version,
		ExpiresAtMS: exp,
		ValueLen:    uint32(valueLen),
	}
	if got != want {
		t.Fatalf("meta %+v, want %+v", got, want)
	}
}

func mustPush(t *testing.T, s kvAPI, req kvstore.PushReq) bool {
	t.Helper()
	added, err := s.Push(bg, req)
	if err != nil {
		t.Fatalf("Push %s: %v", req.Item.ID, err)
	}
	return added
}

func mustPeek(t *testing.T, s kvAPI, k kvstore.Key, limit int, maxSeq uint64) []kvstore.Item {
	t.Helper()
	items, err := s.Peek(bg, k, limit, maxSeq)
	if err != nil {
		t.Fatalf("Peek: %v", err)
	}
	return items
}

func mustStat(t *testing.T, s kvAPI, k kvstore.Key) kvstore.ListStat {
	t.Helper()
	st, err := s.Stat(bg, k)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	return st
}

func mustRemove(t *testing.T, s kvAPI, req kvstore.RemoveReq) {
	t.Helper()
	if err := s.Remove(bg, req); err != nil {
		t.Fatalf("Remove: %v", err)
	}
}

// wantItems compares ids, arrival numbers and value bytes.  a nil value
// and an empty value are equal.
func wantItems(t *testing.T, got, want []kvstore.Item) {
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

func itemIDs(items []kvstore.Item) []string {
	out := make([]string, len(items))
	for i := range items {
		out[i] = items[i].ID
	}
	return out
}

func testItem(n int) kvstore.Item {
	return kvstore.Item{
		ID:    fmt.Sprintf("item-%d", n),
		Value: fmt.Appendf(nil, `{"n":%d}`, n),
	}
}

// seqItem returns testItem(n) with the arrival number a store gives it.
func seqItem(n int, seq uint64) kvstore.Item {
	it := testItem(n)
	it.Seq = seq
	return it
}

func confMissingValue(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	wantNotFound(t, e.s, k)
	if err := e.s.Delete(bg, kvstore.DeleteReq{Key: k}); err != nil {
		t.Fatalf("Delete of a missing key: %v", err)
	}
	if err := e.s.Delete(bg, kvstore.DeleteReq{Key: k, Expected: new(uint64(0))}); err != nil {
		t.Fatalf("Delete with expected 0 of a missing key: %v", err)
	}
	wantErr(t, e.s.Delete(bg, kvstore.DeleteReq{Key: k, Expected: new(uint64(1))}), kvstore.ErrConflict)

	// Extend does not create the key.
	wantErr(t, e.s.Extend(bg, k, e.clk.NowMS()+time.Hour.Milliseconds()), kvstore.ErrNotFound)
	wantNotFound(t, e.s, k)
}

func confVersions(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	m1 := mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("one")})
	if m1.Version < 1 {
		t.Fatalf("first version %d, want >= 1", m1.Version)
	}
	wantMeta(t, m1, m1.Version, 0, 3)

	m2 := mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("two!")})
	wantMeta(t, m2, m1.Version+1, 0, 4)
	meta, val := mustGet(t, e.s, k)
	wantMeta(t, meta, m2.Version, 0, 4)
	if string(val) != "two!" {
		t.Fatalf("value %q", val)
	}

	// Get appends to the buffer it is given.
	_, val, err := e.s.Get(bg, k, []byte("head-"))
	if err != nil || string(val) != "head-two!" {
		t.Fatalf("Get into a buffer returned %q, %v", val, err)
	}

	// a key that was deleted and recreated gets a strictly higher version so
	// versions never repeat across deletes.
	if err := e.s.Delete(bg, kvstore.DeleteReq{Key: k}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	wantNotFound(t, e.s, k)
	m3 := mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("three")})
	if m3.Version <= m2.Version {
		t.Fatalf("version after delete %d did not increase past %d", m3.Version, m2.Version)
	}
	wantMeta(t, m3, m3.Version, 0, 5)

	// another key gets a non-zero version without changing k.
	k2 := valueKey(t, 2, "a")
	m4 := mustSet(t, e.s, kvstore.SetReq{Key: k2, Value: []byte("x")})
	if m4.Version < 1 {
		t.Fatalf("k2 version %d, want >= 1", m4.Version)
	}
	wantMeta(t, m4, m4.Version, 0, 1)
	meta, _ = mustGet(t, e.s, k)
	wantMeta(t, meta, m3.Version, 0, 5)
}

func confExpected(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	wantMeta(t, mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("v1"), Expected: new(uint64(0))}), 1, 0, 2)

	_, err := e.s.Set(bg, kvstore.SetReq{Key: k, Value: []byte("no"), Expected: new(uint64(0))})
	wantErr(t, err, kvstore.ErrConflict)
	_, err = e.s.Set(bg, kvstore.SetReq{Key: k, Value: []byte("no"), Expected: new(uint64(2))})
	wantErr(t, err, kvstore.ErrConflict)
	meta, val := mustGet(t, e.s, k)
	wantMeta(t, meta, 1, 0, 2)
	if string(val) != "v1" {
		t.Fatalf("a conflict changed the value to %q", val)
	}

	wantMeta(t, mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("v2"), Expected: new(uint64(1))}), 2, 0, 2)
	_, err = e.s.Set(bg, kvstore.SetReq{Key: k, Value: []byte("no"), Expected: new(uint64(1))})
	wantErr(t, err, kvstore.ErrConflict)

	wantErr(t, e.s.Delete(bg, kvstore.DeleteReq{Key: k, Expected: new(uint64(1))}), kvstore.ErrConflict)
	wantErr(t, e.s.Delete(bg, kvstore.DeleteReq{Key: k, Expected: new(uint64(0))}), kvstore.ErrConflict)
	meta, _ = mustGet(t, e.s, k)
	wantMeta(t, meta, 2, 0, 2)
	if err := e.s.Delete(bg, kvstore.DeleteReq{Key: k, Expected: new(uint64(2))}); err != nil {
		t.Fatalf("Delete with the right version: %v", err)
	}
	wantNotFound(t, e.s, k)

	// a missing key has version 0 for a write that expects a version.
	_, err = e.s.Set(bg, kvstore.SetReq{Key: k, Value: []byte("no"), Expected: new(uint64(2))})
	wantErr(t, err, kvstore.ErrConflict)
	wantNotFound(t, e.s, k)
}

func confValueExpiry(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	now := e.clk.ms.Load()
	wantMeta(t, mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("v"), TTL: time.Second}), 1, now+1000, 1)
	mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("v"), TTL: time.Second})

	e.clk.advance(999 * time.Millisecond)
	meta, _ := mustGet(t, e.s, k)
	wantMeta(t, meta, 2, now+1000, 1)

	// at the expiry time the key reads as missing and has version 0.
	e.clk.advance(time.Millisecond)
	wantNotFound(t, e.s, k)
	wantErr(t, e.s.Extend(bg, k, e.clk.NowMS()+time.Hour.Milliseconds()), kvstore.ErrNotFound)
	wantErr(t, e.s.Delete(bg, kvstore.DeleteReq{Key: k, Expected: new(uint64(2))}), kvstore.ErrConflict)
	_, err := e.s.Set(bg, kvstore.SetReq{Key: k, Value: []byte("w"), Expected: new(uint64(2))})
	wantErr(t, err, kvstore.ErrConflict)
	if err := e.s.Delete(bg, kvstore.DeleteReq{Key: k}); err != nil {
		t.Fatalf("Delete of an expired key: %v", err)
	}

	// a Set on an expired key creates a new entry with a strictly higher version.
	m3 := mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("new"), Expected: new(uint64(0))})
	if m3.Version <= 2 {
		t.Fatalf("version after expiry %d did not increase past 2", m3.Version)
	}
	wantMeta(t, m3, m3.Version, 0, 3)
	meta, val := mustGet(t, e.s, k)
	wantMeta(t, meta, m3.Version, 0, 3)
	if string(val) != "new" {
		t.Fatalf("value %q", val)
	}

	// a positive sub-millisecond TTL clamps to 1 ms instead of becoming permanent.
	now = e.clk.ms.Load()
	wantMeta(t, mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("x"), TTL: time.Microsecond}), m3.Version+1, now+1, 1)
	e.clk.advance(time.Millisecond)
	wantNotFound(t, e.s, k)
}

func confAbsoluteExpiry(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "abs")
	now := e.clk.ms.Load()

	// Negative ExpiresAtMS is rejected.
	_, err := e.s.Set(bg, kvstore.SetReq{Key: k, Value: []byte("bad"), ExpiresAtMS: -1})
	wantErr(t, err, statestore.ErrInvalidArg)
	wantNotFound(t, e.s, k)

	// Positive ExpiresAtMS sets exact expiry and takes precedence over TTL.
	exp := now + 5_000
	m := mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("v1"), TTL: time.Hour, ExpiresAtMS: exp})
	wantMeta(t, m, m.Version, exp, 2)
	gotMeta, gotVal := mustGet(t, e.s, k)
	wantMeta(t, gotMeta, m.Version, exp, 2)
	if string(gotVal) != "v1" {
		t.Fatalf("value %q", gotVal)
	}

	// Still live 1ms before expiry, missing at expiry.
	e.clk.advance(4_999 * time.Millisecond)
	mustGet(t, e.s, k)
	e.clk.advance(time.Millisecond)
	wantNotFound(t, e.s, k)

	// ExpiresAtMS == 0 falls back to TTL, and both 0 clears expiry.
	now = e.clk.ms.Load()
	m2 := mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("v2"), TTL: 2 * time.Second})
	wantMeta(t, m2, m2.Version, now+2_000, 2)
	m3 := mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("v3")})
	wantMeta(t, m3, m2.Version+1, 0, 2)
}

func confDeleteExpectedExpiry(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "del-exp")
	now := e.clk.ms.Load()

	// Missing key has effective expiry 0.
	wantErr(t, e.s.Delete(bg, kvstore.DeleteReq{Key: k, ExpectedExpiresAtMS: new(now + 1000)}), kvstore.ErrConflict)
	if err := e.s.Delete(bg, kvstore.DeleteReq{Key: k, ExpectedExpiresAtMS: new(int64(0))}); err != nil {
		t.Fatalf("Delete missing key with ExpectedExpiresAtMS=0: %v", err)
	}

	m := mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("v1"), ExpiresAtMS: now + 10_000})
	// Wrong expiry conflicts without deleting.
	wantErr(t, e.s.Delete(bg, kvstore.DeleteReq{Key: k, ExpectedExpiresAtMS: new(now + 9_000)}), kvstore.ErrConflict)
	wantErr(t, e.s.Delete(bg, kvstore.DeleteReq{Key: k, Expected: new(m.Version), ExpectedExpiresAtMS: new(int64(0))}), kvstore.ErrConflict)
	mustGet(t, e.s, k)

	// Extend moves expiry without changing version; a conditional Delete using
	// the pre-Extend expiry conflicts instead of deleting the extended key.
	e.clk.advance(5_000 * time.Millisecond)
	if err := e.s.Extend(bg, k, now+25_000); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	wantErr(t, e.s.Delete(bg, kvstore.DeleteReq{
		Key:                 k,
		Expected:            new(m.Version),
		ExpectedExpiresAtMS: new(m.ExpiresAtMS),
	}), kvstore.ErrConflict)
	afterExt, _ := mustGet(t, e.s, k)
	wantMeta(t, afterExt, m.Version, now+25_000, 2)

	// Matching both version and extended expiry deletes cleanly.
	if err := e.s.Delete(bg, kvstore.DeleteReq{
		Key:                 k,
		Expected:            new(afterExt.Version),
		ExpectedExpiresAtMS: new(afterExt.ExpiresAtMS),
	}); err != nil {
		t.Fatalf("Delete with matching version and expiry: %v", err)
	}
	wantNotFound(t, e.s, k)

	// Key with no expiry (ExpiresAtMS == 0).
	mNoExp := mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("forever")})
	wantErr(t, e.s.Delete(bg, kvstore.DeleteReq{Key: k, ExpectedExpiresAtMS: new(now + 1000)}), kvstore.ErrConflict)
	if err := e.s.Delete(bg, kvstore.DeleteReq{Key: k, Expected: new(mNoExp.Version), ExpectedExpiresAtMS: new(int64(0))}); err != nil {
		t.Fatalf("Delete no-expiry key with ExpectedExpiresAtMS=0: %v", err)
	}
	wantNotFound(t, e.s, k)
}

func confSetWithoutTTL(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	now := e.clk.ms.Load()
	wantMeta(t, mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("v"), TTL: time.Second}), 1, now+1000, 1)
	wantMeta(t, mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("v")}), 2, 0, 1)
	e.clk.advance(time.Hour)
	meta, _ := mustGet(t, e.s, k)
	wantMeta(t, meta, 2, 0, 1)
}

func confExtend(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	now := e.clk.ms.Load()

	// a key with no expiry keeps none.
	mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("val")})
	if err := e.s.Extend(bg, k, now+time.Hour.Milliseconds()); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	meta, _ := mustGet(t, e.s, k)
	wantMeta(t, meta, 1, 0, 3)

	// negative expiresAtMS is rejected.
	wantErr(t, e.s.Extend(bg, k, -1), statestore.ErrInvalidArg)

	mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("val"), TTL: 10 * time.Second})

	// an earlier or equal expiry changes nothing.
	for _, exp := range []int64{now + 1_000, now + 10_000, 0} {
		if err := e.s.Extend(bg, k, exp); err != nil {
			t.Fatalf("Extend %d: %v", exp, err)
		}
		meta, _ = mustGet(t, e.s, k)
		wantMeta(t, meta, 2, now+10_000, 3)
	}

	// a later expiry moves it.  the version and the value stay.
	e.clk.advance(4 * time.Second)
	if err := e.s.Extend(bg, k, now+14_000); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	meta, val := mustGet(t, e.s, k)
	wantMeta(t, meta, 2, now+14_000, 3)
	if string(val) != "val" {
		t.Fatalf("Extend changed the value to %q", val)
	}

	// a write with the version from before the Extend does not conflict.
	e.clk.advance(7 * time.Second)
	wantMeta(t, mustSet(t, e.s, kvstore.SetReq{Key: k, Value: []byte("val2"), Expected: new(uint64(2)), TTL: time.Second}), 3, now+12_000, 4)
	if err := e.s.Extend(bg, k, now+13_000); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	if err := e.s.Extend(bg, k, now+14_000); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	meta, val = mustGet(t, e.s, k)
	wantMeta(t, meta, 3, now+14_000, 4)
	if string(val) != "val2" {
		t.Fatalf("value %q", val)
	}

	e.clk.advance(3 * time.Second)
	wantErr(t, e.s.Extend(bg, k, e.clk.NowMS()+time.Hour.Milliseconds()), kvstore.ErrNotFound)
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
	vers := make([]uint64, len(vals))
	for i, v := range vals {
		k := valueKey(t, 1, fmt.Sprintf("k%d", i))
		m := mustSet(t, e.s, kvstore.SetReq{Key: k, Value: v})
		if m.Version < 1 {
			t.Fatalf("key %d version %d, want >= 1", i, m.Version)
		}
		vers[i] = m.Version
		wantMeta(t, m, vers[i], 0, len(v))
	}
	for i, v := range vals {
		k := valueKey(t, 1, fmt.Sprintf("k%d", i))
		meta, got := mustGet(t, e.s, k)
		wantMeta(t, meta, vers[i], 0, len(v))
		if !bytes.Equal(got, v) {
			t.Fatalf("value %d has other bytes", i)
		}
	}

	// the store keeps its own copy of the bytes.
	k := valueKey(t, 1, "own")
	buf := []byte("first")
	mustSet(t, e.s, kvstore.SetReq{Key: k, Value: buf})
	copy(buf, "XXXXX")
	if _, got := mustGet(t, e.s, k); string(got) != "first" {
		t.Fatalf("the store shares the caller's buffer, value %q", got)
	}
}

func confValueTooLarge(t *testing.T, e confEnv) {
	k := valueKey(t, 1, "a")
	big := make([]byte, kvstore.MaxValueBytes+1)
	_, err := e.s.Set(bg, kvstore.SetReq{Key: k, Value: big})
	wantErr(t, err, kvstore.ErrTooLarge)
	wantNotFound(t, e.s, k)

	big[kvstore.MaxValueBytes-1] = 7
	wantMeta(t, mustSet(t, e.s, kvstore.SetReq{Key: k, Value: big[:kvstore.MaxValueBytes]}), 1, 0, kvstore.MaxValueBytes)
	meta, got := mustGet(t, e.s, k)
	wantMeta(t, meta, 1, 0, kvstore.MaxValueBytes)
	if !bytes.Equal(got, big[:kvstore.MaxValueBytes]) {
		t.Fatalf("the largest value has other bytes")
	}
}

func confKinds(t *testing.T, e confEnv) {
	vk := valueKey(t, 1, "same")
	lk := listKey(t, 1, "same")

	// the same names in two kinds are two entries.
	mustSet(t, e.s, kvstore.SetReq{Key: vk, Value: []byte("value")})
	if !mustPush(t, e.s, kvstore.PushReq{Key: lk, Item: testItem(1)}) {
		t.Fatalf("Push returned false")
	}
	if _, val := mustGet(t, e.s, vk); string(val) != "value" {
		t.Fatalf("value %q", val)
	}
	lkSeq := mustStat(t, e.s, lk).LastSeq
	if lkSeq == 0 {
		t.Fatalf("expected non-zero LastSeq")
	}
	wantItems(t, mustPeek(t, e.s, lk, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(1, lkSeq)})
	if err := e.s.Delete(bg, kvstore.DeleteReq{Key: vk}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	wantItems(t, mustPeek(t, e.s, lk, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(1, lkSeq)})
	mustSet(t, e.s, kvstore.SetReq{Key: vk, Value: []byte("value")})
	if err := e.s.Clear(bg, lk); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if _, val := mustGet(t, e.s, vk); string(val) != "value" {
		t.Fatalf("value %q", val)
	}

	// a value operation refuses a list key, and a list operation refuses a
	// value key.
	_, _, err := e.s.Get(bg, lk, nil)
	wantErr(t, err, kvstore.ErrInvalidKey)
	_, err = e.s.Set(bg, kvstore.SetReq{Key: lk, Value: []byte("x")})
	wantErr(t, err, kvstore.ErrInvalidKey)
	wantErr(t, e.s.Delete(bg, kvstore.DeleteReq{Key: lk}), kvstore.ErrInvalidKey)
	wantErr(t, e.s.Extend(bg, lk, e.clk.NowMS()+time.Hour.Milliseconds()), kvstore.ErrInvalidKey)

	_, err = e.s.Push(bg, kvstore.PushReq{Key: vk, Item: testItem(1)})
	wantErr(t, err, kvstore.ErrInvalidKey)
	_, err = e.s.Peek(bg, vk, 0, kvstore.NoMaxSeq)
	wantErr(t, err, kvstore.ErrInvalidKey)
	_, err = e.s.Peek(bg, vk, 0, 0)
	wantErr(t, err, kvstore.ErrInvalidKey)
	wantErr(t, e.s.Remove(bg, kvstore.RemoveReq{Key: vk, IDs: []string{"a"}}), kvstore.ErrInvalidKey)
	wantErr(t, e.s.Clear(bg, vk), kvstore.ErrInvalidKey)
	_, err = e.s.Stat(bg, vk)
	wantErr(t, err, kvstore.ErrInvalidKey)
}

func confInvalidKeys(t *testing.T, e confEnv) {
	var zero kvstore.Key
	_, _, err := e.s.Get(bg, zero, nil)
	wantErr(t, err, kvstore.ErrInvalidKey)
	_, err = e.s.Set(bg, kvstore.SetReq{Key: zero})
	wantErr(t, err, kvstore.ErrInvalidKey)

	// a key that NewKey did not build can have lengths past the arrays.
	bad := valueKey(t, 1, "a")
	bad.NSLen = kvstore.MaxPartLen + 1
	_, err = e.s.Set(bg, kvstore.SetReq{Key: bad})
	wantErr(t, err, kvstore.ErrInvalidKey)
	bad = listKey(t, 1, "a")
	bad.NameLen = 0
	_, err = e.s.Push(bg, kvstore.PushReq{Key: bad, Item: testItem(1)})
	wantErr(t, err, kvstore.ErrInvalidKey)
}

func confListOrder(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")

	// a missing list has no items and the zero stat.
	if items := mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq); len(items) != 0 {
		t.Fatalf("a missing list has %d items", len(items))
	}
	if st := mustStat(t, e.s, k); st != (kvstore.ListStat{}) {
		t.Fatalf("stat of a missing list %+v", st)
	}

	var want []kvstore.Item
	var size uint64
	for i := range 12 {
		if !mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(i)}) {
			t.Fatalf("Push %d returned false", i)
		}
		want = append(want, seqItem(i, uint64(i+1)))
		size += uint64(len(testItem(i).Value))
	}
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), want)
	wantItems(t, mustPeek(t, e.s, k, 2, kvstore.NoMaxSeq), want[:2])
	wantItems(t, mustPeek(t, e.s, k, -1, kvstore.NoMaxSeq), want)
	wantItems(t, mustPeek(t, e.s, k, 20, kvstore.NoMaxSeq), want)

	want2 := kvstore.ListStat{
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
	items := []kvstore.Item{
		{ID: "json", Seq: 1, Value: []byte("{ \"z\": 1,\n  \"a\" : \"<a href=\\\"x:y\\\">&</a>\" }")},
		{ID: "nul", Seq: 2, Value: []byte(`{"s":"a\u0000b"}`)},
		{ID: "binary", Seq: 3, Value: []byte{0, 255, ':', 0}},
		{ID: "empty", Seq: 4, Value: []byte{}},
		{ID: "long", Seq: 5, Value: bytes.Repeat([]byte{9}, 5000)},
		{ID: "0123456789abcdef0123456789abcdef", Seq: 6, Value: []byte("max id")},
	}
	for _, it := range items {
		if !mustPush(t, e.s, kvstore.PushReq{Key: k, Item: it}) {
			t.Fatalf("Push %s returned false", it.ID)
		}
	}
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), items)

	// the store keeps its own copy of the bytes, and so does the caller of
	// Peek.
	ownKey := listKey(t, 1, "own")
	buf := []byte("first")
	mustPush(t, e.s, kvstore.PushReq{Key: ownKey, Item: kvstore.Item{ID: "a", Value: buf}})
	ownSeq := mustStat(t, e.s, ownKey).LastSeq
	if ownSeq <= 6 {
		t.Fatalf("expected ownSeq > 6, got %d", ownSeq)
	}
	copy(buf, "XXXXX")
	got := mustPeek(t, e.s, ownKey, 0, kvstore.NoMaxSeq)
	wantItems(t, got, []kvstore.Item{{ID: "a", Seq: ownSeq, Value: []byte("first")}})
	copy(got[0].Value, "YYYYY")
	wantItems(t, mustPeek(t, e.s, ownKey, 0, kvstore.NoMaxSeq), []kvstore.Item{{ID: "a", Seq: ownSeq, Value: []byte("first")}})
}

func confListDuplicate(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	now := e.clk.ms.Load()
	a, b := testItem(1), testItem(2)
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: a, TTL: time.Hour})
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: b, TTL: time.Hour})

	// the same ID with other bytes is a duplicate.  the first bytes stay,
	// and the expiry does not change.
	dup := a
	dup.Value = []byte(`{"other":true}`)
	e.clk.advance(time.Minute)
	if mustPush(t, e.s, kvstore.PushReq{Key: k, Item: a}) || mustPush(t, e.s, kvstore.PushReq{Key: k, Item: dup, TTL: 2 * time.Hour}) {
		t.Fatalf("a duplicate push returned true")
	}
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(1, 1), seqItem(2, 2)})
	if st := mustStat(t, e.s, k); st.ExpiresAtMS != now+3_600_000 || st.LastSeq != 2 {
		t.Fatalf("a duplicate push changed the stat to %+v", st)
	}

	// after a remove, the same ID goes to the end with a strictly higher arrival number.
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{a.ID}})
	if !mustPush(t, e.s, kvstore.PushReq{Key: k, Item: a}) {
		t.Fatalf("Push after Remove returned false")
	}
	seqAfter := mustStat(t, e.s, k).LastSeq
	if seqAfter <= 2 {
		t.Fatalf("arrival number after Remove+Push %d did not increase past 2", seqAfter)
	}
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(2, 2), seqItem(1, seqAfter)})
}

func confListOverwrite(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	now := e.clk.ms.Load()
	a, b := testItem(1), testItem(2)
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: a, Overwrite: true, MaxItems: 2})
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: b, Overwrite: true, MaxItems: 2})

	// a replacement keeps the position and the arrival number, and
	// MaxItems is not checked.  it sets the expiry.
	updated := kvstore.Item{ID: a.ID, Seq: 1, Value: []byte(`{"n":1,"updated":true}`)}
	if !mustPush(t, e.s, kvstore.PushReq{Key: k, Item: updated, Overwrite: true, MaxItems: 2, TTL: time.Hour}) {
		t.Fatalf("an overwrite returned false")
	}
	if !mustPush(t, e.s, kvstore.PushReq{Key: k, Item: updated, Overwrite: true, MaxItems: 1, TTL: time.Hour}) {
		t.Fatalf("an overwrite past MaxItems returned false")
	}
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{updated, seqItem(2, 2)})
	want := kvstore.ListStat{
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
	tooBig := kvstore.Item{ID: a.ID, Value: append([]byte(`{"pad":"xx","n":1}`), updated.Value...)}
	_, err := e.s.Push(bg, kvstore.PushReq{Key: k, Item: tooBig, Overwrite: true, MaxBytes: maxBytes})
	wantErr(t, err, kvstore.ErrFull)
	if st := mustStat(t, e.s, k); st != want {
		t.Fatalf("a full push changed the stat to %+v", st)
	}

	// a smaller value gives bytes back, and the push without a TTL removes
	// the expiry.
	smaller := kvstore.Item{ID: a.ID, Seq: 1, Value: []byte(`{}`)}
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: smaller, Overwrite: true, MaxBytes: maxBytes})
	biggerB := kvstore.Item{ID: b.ID, Seq: 2, Value: []byte(`{"n":2,"extra":"fits"}`)}
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: biggerB, Overwrite: true, MaxBytes: maxBytes})
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{smaller, biggerB})
	want = kvstore.ListStat{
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
		mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(i), MaxItems: 3})
	}
	_, err := e.s.Push(bg, kvstore.PushReq{Key: k, Item: testItem(99), MaxItems: 3})
	wantErr(t, err, kvstore.ErrFull)

	// an item that is in a full list is a duplicate, not an error.
	if mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(0), MaxItems: 3}) {
		t.Fatalf("a duplicate push returned true")
	}
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(0, 1), seqItem(1, 2), seqItem(2, 3)})

	// a push with no limit is not bound by the limit of an earlier push.
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(3)})

	// a remove makes room.  the refused push did not use an arrival number.
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{testItem(0).ID, testItem(1).ID}})
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(100), MaxItems: 3})
	seq100 := mustStat(t, e.s, k).LastSeq
	if seq100 <= 4 {
		t.Fatalf("expected seq100 > 4, got %d", seq100)
	}
	_, err = e.s.Push(bg, kvstore.PushReq{Key: k, Item: testItem(101), MaxItems: 3})
	wantErr(t, err, kvstore.ErrFull)
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(2, 3), seqItem(3, 4), seqItem(100, seq100)})
}

func confListMaxBytes(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	const count = 4
	const size = 1024
	big := func(n int) kvstore.Item {
		return kvstore.Item{
			ID:    fmt.Sprintf("big-%d", n),
			Value: bytes.Repeat([]byte{'a'}, size),
		}
	}
	small := kvstore.Item{ID: "small", Value: []byte(`1`)}

	// count values of this size are exactly the limit.
	for i := range count {
		mustPush(t, e.s, kvstore.PushReq{Key: k, Item: big(i), MaxBytes: count * size})
	}
	_, err := e.s.Push(bg, kvstore.PushReq{Key: k, Item: big(count), MaxBytes: count * size})
	wantErr(t, err, kvstore.ErrFull)
	_, err = e.s.Push(bg, kvstore.PushReq{Key: k, Item: small, MaxBytes: count * size})
	wantErr(t, err, kvstore.ErrFull)
	if st := mustStat(t, e.s, k); st.Count != count || st.Bytes != count*size {
		t.Fatalf("stat %+v", st)
	}

	// MaxBytes counts values only, so an empty value fits.
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "empty"}, MaxBytes: count * size})

	// a remove gives the bytes of the item back.
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{big(0).ID}})
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: big(count + 1), MaxBytes: count * size})
	_, err = e.s.Push(bg, kvstore.PushReq{Key: k, Item: small, MaxBytes: count * size})
	wantErr(t, err, kvstore.ErrFull)
}

func confListPeekMaxSeq(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	for i := range 5 {
		mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(i)})
	}
	all := []kvstore.Item{seqItem(0, 1), seqItem(1, 2), seqItem(2, 3), seqItem(3, 4), seqItem(4, 5)}
	if items := mustPeek(t, e.s, k, 0, 0); len(items) != 0 {
		t.Fatalf("Peek(maxSeq=0) returned %d items, want 0", len(items))
	}
	wantItems(t, mustPeek(t, e.s, k, 0, 3), all[:3])
	wantItems(t, mustPeek(t, e.s, k, 2, 3), all[:2])
	wantItems(t, mustPeek(t, e.s, k, 4, 3), all[:3])
	wantItems(t, mustPeek(t, e.s, k, 0, 5), all)
	wantItems(t, mustPeek(t, e.s, k, 0, 99), all)
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), all)

	// items that arrive after the bound was taken are not returned, and
	// an overwrite keeps the arrival number.
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(5)})
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{testItem(1).ID}})
	upd := kvstore.Item{ID: testItem(2).ID, Seq: 3, Value: []byte("new")}
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: upd, Overwrite: true})
	wantItems(t, mustPeek(t, e.s, k, 0, 5), []kvstore.Item{all[0], upd, all[3], all[4]})
	wantItems(t, mustPeek(t, e.s, k, 0, 3), []kvstore.Item{all[0], upd})
	wantItems(t, mustPeek(t, e.s, k, 0, 2), []kvstore.Item{all[0]})
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{all[0], upd, all[3], all[4], seqItem(5, 6)})
	if items := mustPeek(t, e.s, k, 0, 0); len(items) != 0 {
		t.Fatalf("Peek(maxSeq=0) returned %d items, want 0", len(items))
	}
}

func confListRemove(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")

	// a missing list is not an error.
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{"a"}})
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k})

	for i := range 5 {
		mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(i)})
	}
	// unknown ids and an id that is given twice are ignored.
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{testItem(1).ID, "unknown", testItem(3).ID, testItem(1).ID}})
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(0, 1), seqItem(2, 3), seqItem(4, 5)})
	want := kvstore.ListStat{
		Count:   3,
		Bytes:   uint64(len(testItem(0).Value) + len(testItem(2).Value) + len(testItem(4).Value)),
		LastSeq: 5,
	}
	if st := mustStat(t, e.s, k); st != want {
		t.Fatalf("stat %+v, want %+v", st, want)
	}

	// a second remove of the same ids changes nothing.
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{testItem(1).ID, testItem(3).ID}})
	if st := mustStat(t, e.s, k); st != want {
		t.Fatalf("stat %+v, want %+v", st, want)
	}

	// the last arrival number does not go down when the last item goes.
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{testItem(4).ID}})
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(9)})
	seq9 := mustStat(t, e.s, k).LastSeq
	if seq9 <= 5 {
		t.Fatalf("expected seq9 > 5, got %d", seq9)
	}
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(0, 1), seqItem(2, 3), seqItem(9, seq9)})
}

func confListRemoveExpiry(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	now := e.clk.ms.Load()
	for i := range 4 {
		mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(i), TTL: time.Hour})
	}

	// a remove that removes nothing does not change the expiry.
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{"unknown"}})
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{"unknown"}, TTL: 2 * time.Hour})
	if st := mustStat(t, e.s, k); st.ExpiresAtMS != now+3_600_000 {
		t.Fatalf("expiry %d after a remove of nothing, want %d", st.ExpiresAtMS, now+3_600_000)
	}

	// a remove that removes an item sets the expiry from its TTL.
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{testItem(0).ID}, TTL: 2 * time.Hour})
	if st := mustStat(t, e.s, k); st.ExpiresAtMS != now+7_200_000 {
		t.Fatalf("expiry %d, want %d", st.ExpiresAtMS, now+7_200_000)
	}

	// without a TTL it removes the expiry.
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{testItem(1).ID}})
	if st := mustStat(t, e.s, k); st.ExpiresAtMS != 0 || st.Count != 2 {
		t.Fatalf("stat %+v", st)
	}
	e.clk.advance(3 * time.Hour)
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(2, 3), seqItem(3, 4)})
}

func confListEmptyIsDeleted(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(1)})
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(2)})
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{testItem(1).ID}})
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{testItem(2).ID}, TTL: time.Hour})

	// the list is gone with its counters.
	if st := mustStat(t, e.s, k); st != (kvstore.ListStat{}) {
		t.Fatalf("stat of an emptied list %+v", st)
	}
	if items := mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq); len(items) != 0 {
		t.Fatalf("an emptied list has %d items", len(items))
	}

	// a recreated list never repeats an earlier arrival number.
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(3)})
	st3 := mustStat(t, e.s, k)
	if st3.LastSeq <= 2 {
		t.Fatalf("arrival number after empty %d did not increase past 2", st3.LastSeq)
	}
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(3, st3.LastSeq)})
	want := kvstore.ListStat{
		Count:   1,
		Bytes:   uint64(len(testItem(3).Value)),
		LastSeq: st3.LastSeq,
	}
	if st3 != want {
		t.Fatalf("stat %+v, want %+v", st3, want)
	}

	// one remove of every item deletes the list too.
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(4)})
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{testItem(3).ID, testItem(4).ID}})
	if st := mustStat(t, e.s, k); st != (kvstore.ListStat{}) {
		t.Fatalf("stat of an emptied list %+v", st)
	}
}

func confListClear(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	if err := e.s.Clear(bg, k); err != nil {
		t.Fatalf("Clear of a missing list: %v", err)
	}
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(1)})
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(2)})
	oldLastSeq := mustStat(t, e.s, k).LastSeq
	if err := e.s.Clear(bg, k); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if items := mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq); len(items) != 0 {
		t.Fatalf("a cleared list has %d items", len(items))
	}
	if st := mustStat(t, e.s, k); st != (kvstore.ListStat{}) {
		t.Fatalf("stat of a cleared list %+v", st)
	}

	// the item that was cleared is not a duplicate in the new list, and its
	// arrival number is strictly higher than before the clear.
	if !mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(2)}) {
		t.Fatalf("Push after Clear returned false")
	}
	newSeq := mustStat(t, e.s, k).LastSeq
	if newSeq <= oldLastSeq {
		t.Fatalf("arrival number after Clear %d did not increase past %d", newSeq, oldLastSeq)
	}
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(2, newSeq)})
}

func confListExpiry(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	now := e.clk.ms.Load()
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(1), TTL: time.Second})
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(2), TTL: time.Second})
	stBefore := mustStat(t, e.s, k)
	if stBefore.ExpiresAtMS != now+1000 || stBefore.Count != 2 {
		t.Fatalf("stat %+v", stBefore)
	}

	// an expired list reads as missing, and its items do not count.
	e.clk.advance(time.Second)
	if items := mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq); len(items) != 0 {
		t.Fatalf("an expired list has %d items", len(items))
	}
	if st := mustStat(t, e.s, k); st != (kvstore.ListStat{}) {
		t.Fatalf("stat of an expired list %+v", st)
	}
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{testItem(1).ID}})
	if err := e.s.Clear(bg, k); err != nil {
		t.Fatalf("Clear of an expired list: %v", err)
	}

	// a push to an expired list starts a new list without resurrecting old
	// items and with a strictly higher arrival number.
	if !mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(2), MaxItems: 1, TTL: time.Second}) {
		t.Fatalf("Push to an expired list returned false")
	}
	stAfter := mustStat(t, e.s, k)
	if stAfter.LastSeq <= stBefore.LastSeq {
		t.Fatalf("arrival number after expiry %d did not increase past %d", stAfter.LastSeq, stBefore.LastSeq)
	}
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(2, stAfter.LastSeq)})

	// a push without a TTL removes the expiry.
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(3)})
	e.clk.advance(time.Hour)
	stFinal := mustStat(t, e.s, k)
	if stFinal.LastSeq <= stAfter.LastSeq {
		t.Fatalf("arrival number %d did not increase past %d", stFinal.LastSeq, stAfter.LastSeq)
	}
	want := kvstore.ListStat{
		Count:   2,
		Bytes:   uint64(len(testItem(2).Value) + len(testItem(3).Value)),
		LastSeq: stFinal.LastSeq,
	}
	if stFinal != want {
		t.Fatalf("stat %+v, want %+v", stFinal, want)
	}
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(2, stAfter.LastSeq), seqItem(3, stFinal.LastSeq)})
}

func confListAbsoluteExpiry(t *testing.T, e confEnv) {
	k := listKey(t, 1, "abs")
	now := e.clk.ms.Load()

	// negative ExpiresAtMS is rejected on Push and Remove.
	_, err := e.s.Push(bg, kvstore.PushReq{Key: k, Item: testItem(1), ExpiresAtMS: -1})
	wantErr(t, err, statestore.ErrInvalidArg)
	wantErr(t, e.s.Remove(bg, kvstore.RemoveReq{Key: k, IDs: []string{testItem(1).ID}, ExpiresAtMS: -1}), statestore.ErrInvalidArg)
	wantErr(t, e.s.Remove(bg, kvstore.RemoveReq{Key: k, ExpiresAtMS: -1}), statestore.ErrInvalidArg)

	// positive ExpiresAtMS takes precedence over TTL on Push.
	absPush := now + 5000
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(1), TTL: time.Hour, ExpiresAtMS: absPush})
	if st := mustStat(t, e.s, k); st.ExpiresAtMS != absPush {
		t.Fatalf("Push ExpiresAtMS = %d, want %d", st.ExpiresAtMS, absPush)
	}
	// duplicate Push does not change expiry.
	if mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(1), ExpiresAtMS: now + 9000}) {
		t.Fatalf("duplicate Push returned true")
	}
	if st := mustStat(t, e.s, k); st.ExpiresAtMS != absPush {
		t.Fatalf("duplicate Push changed ExpiresAtMS to %d, want %d", st.ExpiresAtMS, absPush)
	}

	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(2), ExpiresAtMS: absPush})

	// Remove of unknown ID does not change expiry.
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{"unknown"}, ExpiresAtMS: now + 9000})
	if st := mustStat(t, e.s, k); st.ExpiresAtMS != absPush {
		t.Fatalf("no-op Remove changed ExpiresAtMS to %d, want %d", st.ExpiresAtMS, absPush)
	}

	// positive ExpiresAtMS takes precedence over TTL on Remove.
	absRem := now + 8000
	mustRemove(t, e.s, kvstore.RemoveReq{Key: k, IDs: []string{testItem(1).ID}, TTL: time.Hour, ExpiresAtMS: absRem})
	if st := mustStat(t, e.s, k); st.ExpiresAtMS != absRem || st.Count != 1 {
		t.Fatalf("Remove ExpiresAtMS stat = %+v, want exp=%d count=1", st, absRem)
	}

	// expires right at absRem.
	e.clk.advance(7999 * time.Millisecond)
	if st := mustStat(t, e.s, k); st.Count != 1 {
		t.Fatalf("expired early: %+v", st)
	}
	e.clk.advance(time.Millisecond)
	if st := mustStat(t, e.s, k); st != (kvstore.ListStat{}) {
		t.Fatalf("did not expire at absRem: %+v", st)
	}
}

func confListItemIDs(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")
	mustPush(t, e.s, kvstore.PushReq{Key: k, Item: testItem(1)})
	for _, id := range []string{"", "a/b", "a b", "a#b", "0123456789abcdef0123456789abcdefX", "a\x00"} {
		_, err := e.s.Push(bg, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: id}})
		wantErr(t, err, kvstore.ErrInvalidKey)
		wantErr(t, e.s.Remove(bg, kvstore.RemoveReq{Key: k, IDs: []string{testItem(1).ID, id}}), kvstore.ErrInvalidKey)
	}
	wantItems(t, mustPeek(t, e.s, k, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(1, 1)})
}

func confListTooLarge(t *testing.T, e confEnv) {
	k := listKey(t, 1, "l")

	// one item larger than the cap is refused before the list is read.
	_, err := e.s.Push(bg, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "huge", Value: make([]byte, kvstore.MaxValueBytes+1)}})
	wantErr(t, err, kvstore.ErrTooLarge)

	// an item of exactly MaxValueBytes fits, and a list has no whole-list cap
	// beyond the caller's MaxItems/MaxBytes.
	full := make([]byte, kvstore.MaxValueBytes)
	full[kvstore.MaxValueBytes-1] = 0x5A
	if !mustPush(t, e.s, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "max1", Value: full}}) {
		t.Fatalf("Push of MaxValueBytes item returned false")
	}
	half := make([]byte, kvstore.MaxValueBytes/2)
	if !mustPush(t, e.s, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "half", Value: half}}) {
		t.Fatalf("second item past whole-list MaxValueBytes returned false")
	}
	// an overwrite above MaxValueBytes is refused.
	_, err = e.s.Push(bg, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "half", Value: make([]byte, kvstore.MaxValueBytes+1)}, Overwrite: true})
	wantErr(t, err, kvstore.ErrTooLarge)

	want := kvstore.ListStat{
		Count:   2,
		Bytes:   uint64(len(full) + len(half)),
		LastSeq: 2,
	}
	if st := mustStat(t, e.s, k); st != want {
		t.Fatalf("stat %+v, want %+v", st, want)
	}
}
