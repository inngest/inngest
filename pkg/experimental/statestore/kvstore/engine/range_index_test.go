package engine

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

func TestRangeIndexLifecycle(t *testing.T) {
	clk := newFakeClock(1_700_000_000_000)
	tbl, _, log := newTestTable(t, clk)
	key := func(i int) kvstore.Key {
		return dirValKey(t, 1, "ns", "dir", fmt.Sprintf("k%03d", i))
	}
	k := key(0)
	st := tbl.stripeOf(&k)
	dh := k.RouteHash()
	rng := rand.New(rand.NewPCG(44, 71))
	for i := range 257 {
		if _, err := tbl.Set(bg, kvstore.SetReq{Key: key(i), Value: []byte("engine"), TTL: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tbl.Commit(log.last()); err != nil {
		t.Fatal(err)
	}
	for _, i := range rng.Perm(257) {
		k := key(i)
		var err error
		switch i % 5 {
		case 0:
			err = tbl.Delete(bg, kvstore.DeleteReq{Key: k})
		case 1:
			err = tbl.Extend(bg, k, clk.NowMS()+2*time.Hour.Milliseconds())
		case 2:
			_, err = tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("new")})
		case 3:
			_, err = tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("expired"), TTL: time.Second})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	clk.advance(time.Minute)
	tbl.AdvanceCommit(log.last())
	cut := log.last()
	req := kvstore.RangeReq{Tenant: k.Tenant, Kind: k.Kind, Namespace: "ns", Directory: "dir", Limit: 7, Start: "k012", End: "k244"}
	compare := func() {
		t.Helper()
		root := st.ordered[dh]
		if root == nil {
			t.Fatal("missing ordered index")
		}
		for _, reverse := range []bool{false, true} {
			for _, keysOnly := range []bool{false, true} {
				req.Reverse, req.KeysOnly = reverse, keysOnly
				got, pages := rangeAllPages(t, tbl, req)
				delete(st.ordered, dh)
				want, wantPages := rangeAllPages(t, tbl, req)
				st.ordered[dh] = root
				if pages != wantPages || !reflect.DeepEqual(got, want) {
					t.Fatalf("reverse=%t keysOnly=%t got %d entries in %d pages, want %d in %d", reverse, keysOnly, len(got), pages, len(want), wantPages)
				}
			}
		}
	}
	compare()
	log.stalled = true
	for _, i := range []int{12, 239, 246, 11} {
		_, err := tbl.Set(bg, kvstore.SetReq{Key: key(i), Value: []byte("pending")})
		if !errors.Is(err, errLogStalled) {
			t.Fatal(err)
		}
	}
	var wait uint64
	log.onWait = func(lsn uint64) error { wait = lsn; return errLogStalled }
	req.Reverse, req.After, req.Limit = false, "k012", 1
	if _, err := tbl.Range(bg, req); !errors.Is(err, errLogStalled) || wait != cut+2 {
		t.Fatalf("wait=%d want=%d err=%v", wait, cut+2, err)
	}
	log.truncateTo(cut)
	tbl.Truncate(cut)
	req.Limit = 10
	compare()
	if err := tbl.Apply(cut - 73); err != nil {
		t.Fatal(err)
	}
	compare()
	if err := tbl.Apply(cut - 12); err != nil {
		t.Fatal(err)
	}
	if st.ordered[dh] != nil || st.dirRecs[dh].dirSize != 12 {
		t.Fatal("expected small linked directory")
	}
	for r := st.dirRecs[dh]; r != nil; r = r.dirNext {
		if r.dirNode != (dirNode{}) {
			t.Fatal("demoted directory retained tree links")
		}
	}
	if err := tbl.Apply(cut); err != nil {
		t.Fatal(err)
	}
	if len(st.ordered) != 0 || len(st.dirRecs) != 0 {
		t.Fatal("drained directory retained")
	}
}

func TestRangeIndexPaddedKeys(t *testing.T) {
	clk := newFakeClock(1_700_000_000_000)
	tbl, _, log := newTestTable(t, clk)
	k := dirValKey(t, 1, "ns", "dir", "k000")
	check := func() {
		t.Helper()
		for _, part := range []string{"namespace", "directory", "name"} {
			key := k
			switch part {
			case "namespace":
				key.NS[key.NSLen] = 1
			case "directory":
				key.Dir[key.DirLen] = 1
			case "name":
				key.Name[key.NameLen] = 1
			}
			var absent uint64
			_, err := tbl.Set(bg, kvstore.SetReq{Key: key, Value: []byte("wrong"), Expected: &absent})
			wantErr(t, err, kvstore.ErrInvalidKey)
			_, _, err = tbl.Get(bg, key, nil)
			wantErr(t, err, kvstore.ErrInvalidKey)
			wantErr(t, tbl.Delete(bg, kvstore.DeleteReq{Key: key}), kvstore.ErrInvalidKey)
			wantErr(t, tbl.Extend(bg, key, clk.NowMS()+100), kvstore.ErrInvalidKey)
		}
	}
	for i := range rangeIndexThreshold {
		key := dirValKey(t, 1, "ns", "dir", fmt.Sprintf("k%03d", i))
		mustSet(t, tbl, kvstore.SetReq{Key: key, Value: []byte("original")})
		if i == 0 || i+1 == rangeIndexThreshold {
			check()
		}
	}
	if log.last() != rangeIndexThreshold {
		t.Fatalf("staged %d records", log.last())
	}
	replay, _, _ := newTestTable(t, clk)
	for _, record := range log.recs {
		if err := replay.AddReplicated(record.lsn, record.payload); err != nil {
			t.Fatal(err)
		}
	}
	req := kvstore.RangeReq{Tenant: k.Tenant, Kind: k.Kind, Namespace: "ns", Directory: "dir"}
	tbl.AdvanceCommit(log.last())
	replay.AdvanceCommit(log.last())
	got, _ := rangeAllPages(t, tbl, req)
	want, _ := rangeAllPages(t, replay, req)
	if len(got) != rangeIndexThreshold || !reflect.DeepEqual(got, want) {
		t.Fatalf("primary has %d rows and replay has %d rows", len(got), len(want))
	}
}

type rangeScanClock struct {
	*fakeClock
	step, now time.Duration
}

func (c *rangeScanClock) MonoNow() time.Duration {
	c.now += c.step
	return c.now
}

func TestRangeIndexDeletedCursor(t *testing.T) {
	for _, tc := range []struct {
		name        string
		width, span int
		step        time.Duration
	}{
		{"bytes", kvstore.MaxNameLen, maxRangeDeletedBytes / (1 + kvstore.MaxNameLen), 0},
		{"count", 5, maxRangeDeletedScan, 0},
		{"time", 5, 64, maxRangeDeletedTime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &rangeScanClock{fakeClock: newFakeClock(1000), step: tc.step}
			tbl, _, log := newTestTable(t, clk)
			key := func(i int) kvstore.Key {
				return dirValKey(t, 1, "ns", "dir", fmt.Sprintf("%0*d", tc.width, i))
			}
			put := func(i int) {
				mustSet(t, tbl, kvstore.SetReq{Key: key(i), Value: []byte("value")})
			}
			// even names have engine values hidden by pending deletes.
			// odd names surround both cuts in the engine and overlay.
			n := tc.span
			last := 6*n - 2
			for i := 0; i <= last; i += 2 {
				put(i)
			}
			for _, i := range []int{2*n - 3, 2*n - 1, 4*n - 1, 4*n + 1} {
				put(i)
			}
			if err := tbl.Commit(log.last()); err != nil {
				t.Fatal(err)
			}
			for i := 0; i <= last; i += 2 {
				if err := tbl.Delete(bg, kvstore.DeleteReq{Key: key(i)}); err != nil {
					t.Fatal(err)
				}
			}
			put(1)
			put(last - 1)
			tbl.AdvanceCommit(log.last())

			req := kvstore.RangeReq{Tenant: testTenant(1), Kind: kvstore.KindValue, Namespace: "ns", Directory: "dir"}
			want := []int{1, 2*n - 3, 2*n - 1, 4*n - 1, 4*n + 1, last - 1}
			for _, reverse := range []bool{false, true} {
				req.Reverse = reverse
				cut := 2*n - 2
				if reverse {
					cut = 4 * n
					slices.Reverse(want)
				}
				for _, keysOnly := range []bool{false, true} {
					req.KeysOnly = keysOnly
					req.Limit = 10
					resp, err := tbl.Range(bg, req)
					if err != nil || !resp.HasMore || resp.NextCursor != key(cut).PartName() || len(resp.Entries) != 2 {
						t.Fatalf("reverse=%t keysOnly=%t cursor=%q rows=%d err=%v", reverse, keysOnly, resp.NextCursor, len(resp.Entries), err)
					}
					for _, limit := range []int{1, 10} {
						req.Limit = limit
						got, _ := rangeAllPages(t, tbl, req)
						if len(got) != len(want) {
							t.Fatalf("got %d entries, want %d", len(got), len(want))
						}
						for j, i := range want {
							if got[j].Key != key(i) || !keysOnly && string(got[j].Value) != "value" {
								t.Fatalf("entry %d got %q, want %q", j, got[j].Key.PartName(), key(i).PartName())
							}
						}
					}
				}
			}
			for _, i := range want {
				if err := tbl.Delete(bg, kvstore.DeleteReq{Key: key(i)}); err != nil {
					t.Fatal(err)
				}
			}
			tbl.AdvanceCommit(log.last())
			for _, reverse := range []bool{false, true} {
				req.Reverse = reverse
				req.Limit = 1
				_, err := tbl.RangeWithWireLimit(bg, req, rangeWireHeaderBytes+tc.width-1)
				wantErr(t, err, kvstore.ErrTooLarge)
				resp, err := tbl.RangeWithWireLimit(bg, req, rangeWireHeaderBytes+tc.width)
				if err != nil || len(resp.Entries) != 0 || !resp.HasMore || len(resp.NextCursor) != tc.width {
					t.Fatalf("empty page reverse=%t cursor=%q rows=%d err=%v", reverse, resp.NextCursor, len(resp.Entries), err)
				}
				if all, pages := rangeAllPages(t, tbl, req); len(all) != 0 || pages != 4 {
					t.Fatalf("empty scan got %d rows in %d pages", len(all), pages)
				}
			}
		})
	}
}

func TestRangeIndexBoundedWait(t *testing.T) {
	rng := rand.New(rand.NewPCG(91, 36))
	var root *dirNode
	pending := make(map[string]*rec)
	name := func(i int) string { return fmt.Sprintf("k%03d", i) }
	check := func() {
		t.Helper()
		for range 5 {
			a, b := rng.IntN(256), rng.IntN(256)
			bounds := dirBounds{lower: name(min(a, b)), upper: name(max(a, b)), exclusive: rng.IntN(2) == 1}
			if a%2 == 0 {
				bounds.lower = ""
			}
			if b%2 == 0 {
				bounds.upper = ""
			}
			var want uint64
			for key, r := range pending {
				if key >= bounds.lower && (!bounds.exclusive || key != bounds.lower) && (bounds.upper == "" || key < bounds.upper) {
					want = max(want, r.lsn)
				}
			}
			if got := root.highest(bounds); got != want {
				t.Fatalf("bounds %+v got %d want %d", bounds, got, want)
			}
		}
	}
	for i := range 768 {
		key := name(rng.IntN(256))
		r := &rec{key: dirValKey(t, 1, "ns", "dir", key), lsn: uint64(i + 1)}
		root = root.put(key, r)
		if old := pending[key]; old != nil && old.dirNode != (dirNode{}) {
			t.Fatal("replaced record retained tree links")
		}
		if r.dirNode.head != r {
			t.Fatal("index node not stored in the pending record")
		}
		pending[key] = r
		check()
	}
	for _, i := range rng.Perm(256) {
		key := name(i)
		if pending[key] != nil {
			root = root.put(key, nil)
			if pending[key].dirNode != (dirNode{}) {
				t.Fatal("deleted record retained tree links")
			}
			delete(pending, key)
			check()
		}
	}
	if root != nil {
		t.Fatal("index retained names")
	}
}

func TestRangeIndexKindListCollisionAndNilPut(t *testing.T) {
	// Deleting from nil or absent keys must not panic.
	var nilRoot *dirNode
	if got := nilRoot.put("absent", nil); got != nil {
		t.Fatalf("nilRoot.put(absent, nil) = %v, want nil", got)
	}
	r0 := &rec{key: dirValKey(t, 1, "ns", "dir", "k0"), lsn: 1}
	root := nilRoot.put("k0", r0)
	root = root.put("absent", nil)
	if root == nil || root.head != r0 {
		t.Fatalf("deleting absent key mutated tree: %v", root)
	}
	if root = root.put("k0", nil); root != nil {
		t.Fatalf("deleting last key left root %v", root)
	}

	// Simulate a promoted KindValue directory colliding on RouteHash with a
	// KindList key: setDirHead must demote and never leak a dh -> nil entry.
	var st stripe
	st.recs = make(map[uint64]*rec)
	valKey0 := dirValKey(t, 1, "ns", "dir", "k000")
	dh := valKey0.RouteHash()

	valRecs := make([]*rec, rangeIndexThreshold)
	for i := range rangeIndexThreshold {
		r := &rec{key: dirValKey(t, 1, "ns", "dir", fmt.Sprintf("k%03d", i)), lsn: uint64(i + 1)}
		st.linkLocked(r)
		valRecs[i] = r
	}
	if st.ordered[dh] == nil {
		t.Fatal("expected KindValue directory to promote at threshold")
	}

	// Force a KindList record onto the same dirHash bucket to simulate a RouteHash collision.
	listKey := dirValKey(t, 1, "ns", "dir", "list-0")
	listKey.Kind = kvstore.KindList
	listRec := &rec{key: listKey, lsn: 1000, dirHash: dh}
	dhead := st.dirRecs[dh]
	listRec.dirSize = dhead.dirSize + 1
	listRec.dirNext = dhead
	dhead.dirPrev = listRec
	st.dirRecs[dh] = listRec
	st.setDirHead(&listRec.key, dh, listRec)

	if _, exists := st.ordered[dh]; exists {
		t.Fatal("KindList collision must demote and delete st.ordered[dh]")
	}
	for _, r := range valRecs {
		if r.dirNode != (dirNode{}) {
			t.Fatal("demoted record retained tree links")
		}
	}

	// Also verify deleting the last remaining key in st.ordered removes the map entry.
	single := &rec{key: valKey0, lsn: 1001}
	single.dirSize = rangeIndexThreshold
	st.dirRecs[dh] = single
	st.ordered = map[uint64]*dirNode{dh: (*dirNode)(nil).put("k000", single)}
	st.setDirHead(&valKey0, dh, nil)
	if _, exists := st.ordered[dh]; exists {
		t.Fatal("deleting last key in st.ordered must remove the map entry, not store nil")
	}
}
