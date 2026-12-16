package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

func dirValKey(t *testing.T, tenantByte byte, ns, dir, name string) kvstore.Key {
	t.Helper()
	k, err := kvstore.NewDirKey(testTenant(tenantByte), kvstore.KindValue, ns, dir, name)
	if err != nil {
		t.Fatalf("NewDirKey(%q, %q, %q): %v", ns, dir, name, err)
	}
	return k
}

func rangeAllPages(t *testing.T, tbl *Table, req kvstore.RangeReq) ([]kvstore.Entry, int) {
	t.Helper()
	var all []kvstore.Entry
	pages := 0
	for {
		pages++
		if pages > 1000 {
			t.Fatalf("rangeAllPages exceeded 1000 pages (cursor=%q)", req.After)
		}
		resp, err := tbl.Range(bg, req)
		if err != nil {
			t.Fatalf("Range(page=%d, after=%q): %v", pages, req.After, err)
		}
		all = append(all, resp.Entries...)
		if !resp.HasMore {
			if resp.NextCursor != "" {
				t.Fatalf("page %d: HasMore=false but NextCursor=%q", pages, resp.NextCursor)
			}
			return all, pages
		}
		if resp.NextCursor == "" {
			t.Fatalf("page %d: HasMore=true but NextCursor is empty", pages)
		}
		req.After = resp.NextCursor
	}
}

func TestRangeValidation(t *testing.T) {
	tbl, _, _ := newTestTable(t, newFakeClock(1000))
	tenant := testTenant(1)

	badKeyReqs := []struct {
		name string
		req  kvstore.RangeReq
	}{
		{"zero kind", kvstore.RangeReq{Tenant: tenant, Kind: 0, Namespace: "ns", Directory: "d"}},
		{"list kind", kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindList, Namespace: "ns", Directory: "d"}},
		{"empty dir", kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: ""}},
		{"bad dir char", kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "a/b"}},
		{"dir too long", kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: strings.Repeat("d", kvstore.MaxDirectoryLen+1)}},
		{"bad ns", kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns:bad", Directory: "d"}},
		{"empty ns", kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "", Directory: "d"}},
	}
	for _, tc := range badKeyReqs {
		_, err := tbl.Range(bg, tc.req)
		if !errors.Is(err, kvstore.ErrInvalidKey) {
			t.Errorf("%s: got err %v, want ErrInvalidKey", tc.name, err)
		}
	}

	badArgReqs := []struct {
		name string
		req  kvstore.RangeReq
	}{
		{"bad prefix", kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "d", Prefix: "a/b"}},
		{"bad start", kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "d", Start: "a b"}},
		{"bad end", kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "d", End: "a.b"}},
		{"bad after", kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "d", After: strings.Repeat("a", kvstore.MaxNameLen+1)}},
		{"negative limit", kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "d", Limit: -1}},
		{"negative maxBytes", kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "d", MaxBytes: -1}},
	}
	for _, tc := range badArgReqs {
		_, err := tbl.Range(bg, tc.req)
		if !errors.Is(err, kvstore.ErrInvalidArg) {
			t.Errorf("%s: got err %v, want ErrInvalidArg", tc.name, err)
		}
	}

	// Empty ranges return empty result without error.
	mustSet(t, tbl, kvstore.SetReq{Key: dirValKey(t, 1, "ns", "d", "m"), Value: []byte("v")})
	emptyReqs := []kvstore.RangeReq{
		{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "d", Start: "m", End: "m"},
		{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "d", Start: "z", End: "a"},
		{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "d", Prefix: "a", Start: "b"},
		{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "d", End: "m", After: "m"},
		{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "d", Start: "m", After: "m", Reverse: true},
	}
	for i, req := range emptyReqs {
		resp, err := tbl.Range(bg, req)
		if err != nil {
			t.Fatalf("emptyReq[%d]: unexpected err %v", i, err)
		}
		if len(resp.Entries) != 0 || resp.HasMore || resp.NextCursor != "" {
			t.Fatalf("emptyReq[%d]: got %+v, want empty", i, resp)
		}
	}
}

func TestRangeBoundsIsolationAndPagination(t *testing.T) {
	clk := newFakeClock(1000)
	tbl, _, log := newTestTable(t, clk)
	tenant := testTenant(1)

	// Seed target directory plus adjacent directories, flat keys, other namespace,
	// other tenant, and KindList to verify strict isolation.
	names := []string{"a", "a-", "a0", "a:1", "a:2", "ab", "b", "c"}
	for i, name := range names {
		val := []byte(fmt.Sprintf("val-%s", name))
		if name == "a-" {
			val = nil // empty value
		}
		mustSet(t, tbl, kvstore.SetReq{
			Key:   dirValKey(t, 1, "ns", "dir:1", name),
			Value: val,
		})
		if i == 3 {
			// Commit half so both engine and overlay hold entries simultaneously.
			mustCommit(t, tbl, log.last())
		}
	}
	// Distractor entries that must never leak into dir:1.
	distractors := []kvstore.Key{
		valueKey(t, 1, "a"),
		dirValKey(t, 1, "ns", "dir", "a"),
		dirValKey(t, 1, "ns", "dir:", "a"),
		dirValKey(t, 1, "ns", "dir:10", "a"),
		dirValKey(t, 1, "ns", "dir:1:sub", "a"),
		dirValKey(t, 1, "ns", "dir:2", "a"),
		dirValKey(t, 1, "ns2", "dir:1", "a"),
		dirValKey(t, 2, "ns", "dir:1", "a"),
	}
	for _, dk := range distractors {
		mustSet(t, tbl, kvstore.SetReq{Key: dk, Value: []byte("distractor")})
	}
	lk, err := kvstore.NewDirKey(tenant, kvstore.KindList, "ns", "dir:1", "a")
	if err != nil {
		t.Fatalf("NewDirKey list: %v", err)
	}
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: testItem(1)})

	check := func(desc string, req kvstore.RangeReq, wantNames []string) {
		t.Helper()
		for _, limit := range []int{1, 2, 3, 100} {
			r := req
			r.Limit = limit
			entries, _ := rangeAllPages(t, tbl, r)
			gotNames := make([]string, len(entries))
			for i, e := range entries {
				gotNames[i] = e.Key.PartName()
				if e.Key.Directory() != "dir:1" || e.Key.Namespace() != "ns" || e.Key.Tenant != tenant {
					t.Fatalf("%s (limit=%d): leaked key %+v", desc, limit, e.Key)
				}
				if req.KeysOnly {
					if e.Value != nil {
						t.Fatalf("%s (limit=%d): KeysOnly entry %q has non-nil value", desc, limit, e.Key.PartName())
					}
					wantLen := uint32(len("val-" + e.Key.PartName()))
					if e.Key.PartName() == "a-" {
						wantLen = 0
					}
					if e.Meta.ValueLen != wantLen {
						t.Fatalf("%s (limit=%d): KeysOnly %q Meta.ValueLen=%d, want %d", desc, limit, e.Key.PartName(), e.Meta.ValueLen, wantLen)
					}
				} else {
					var wantVal []byte
					if e.Key.PartName() != "a-" {
						wantVal = []byte("val-" + e.Key.PartName())
					}
					if !bytes.Equal(e.Value, wantVal) {
						t.Fatalf("%s (limit=%d): %q value=%q, want %q", desc, limit, e.Key.PartName(), e.Value, wantVal)
					}
				}
			}
			if !slices.Equal(gotNames, wantNames) {
				t.Fatalf("%s (limit=%d): got %v, want %v", desc, limit, gotNames, wantNames)
			}
		}
	}

	base := kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "dir:1"}
	rev := func(in []string) []string {
		out := slices.Clone(in)
		slices.Reverse(out)
		return out
	}

	check("all forward", base, names)
	rBase := base
	rBase.Reverse = true
	check("all reverse", rBase, rev(names))

	kBase := base
	kBase.KeysOnly = true
	check("all keysOnly forward", kBase, names)
	krBase := rBase
	krBase.KeysOnly = true
	check("all keysOnly reverse", krBase, rev(names))

	pReq := base
	pReq.Prefix = "a:"
	check("prefix a: forward", pReq, []string{"a:1", "a:2"})
	pReq.Reverse = true
	check("prefix a: reverse", pReq, []string{"a:2", "a:1"})

	seReq := base
	seReq.Start = "a-"
	seReq.End = "ab"
	check("start/end [a-, ab) forward", seReq, []string{"a-", "a0", "a:1", "a:2"})
	seReq.Reverse = true
	check("start/end [a-, ab) reverse", seReq, []string{"a:2", "a:1", "a0", "a-"})

	comb := base
	comb.Prefix = "a"
	comb.Start = "a0"
	comb.End = "ab"
	check("prefix+start+end forward", comb, []string{"a0", "a:1", "a:2"})
	comb.Reverse = true
	check("prefix+start+end reverse", comb, []string{"a:2", "a:1", "a0"})
}

func TestRangeOverlayEngineMergeAndTruncate(t *testing.T) {
	clk := newFakeClock(10_000)
	tbl, _, log := newTestTable(t, clk)
	tenant := testTenant(1)
	key := func(name string) kvstore.Key { return dirValKey(t, 1, "ns", "merge", name) }

	// Seed engine entries via Commit.
	mustSet(t, tbl, kvstore.SetReq{Key: key("k1"), Value: []byte("eng-1"), TTL: 10 * time.Second})
	mustSet(t, tbl, kvstore.SetReq{Key: key("k2"), Value: []byte("eng-2"), TTL: 10 * time.Second})
	mustSet(t, tbl, kvstore.SetReq{Key: key("k3"), Value: []byte("eng-3"), TTL: 10 * time.Second})
	mustSet(t, tbl, kvstore.SetReq{Key: key("k4"), Value: []byte("eng-4"), TTL: 2 * time.Second}) // will expire
	mustSet(t, tbl, kvstore.SetReq{Key: key("k5"), Value: []byte("eng-5"), TTL: 10 * time.Second})
	mustCommit(t, tbl, log.last())

	// Overlay mutations on top of committed engine state:
	// k1: overwritten in overlay
	mustSet(t, tbl, kvstore.SetReq{Key: key("k1"), Value: []byte("ov-1"), TTL: 20 * time.Second})
	// k2: deleted in overlay (masks engine)
	if err := tbl.Delete(bg, kvstore.DeleteReq{Key: key("k2")}); err != nil {
		t.Fatalf("Delete(k2): %v", err)
	}
	// k3: extended (OpSetMeta) in overlay while value lives ONLY in engine!
	if err := tbl.Extend(bg, key("k3"), clk.NowMS()+30_000); err != nil {
		t.Fatalf("Extend(k3): %v", err)
	}
	// k6: new key only in overlay, then extended (OpSetMeta on top of overlay OpPut)
	mustSet(t, tbl, kvstore.SetReq{Key: key("k6"), Value: []byte("ov-6"), TTL: 10 * time.Second})
	if err := tbl.Extend(bg, key("k6"), clk.NowMS()+40_000); err != nil {
		t.Fatalf("Extend(k6): %v", err)
	}
	// k5: overwritten with short TTL so advancing clock expires overlay even though engine had long TTL
	mustSet(t, tbl, kvstore.SetReq{Key: key("k5"), Value: []byte("ov-5-short"), TTL: 1 * time.Second})

	// Advance clock by 3s: k4 (engine 2s TTL) and k5 (overlay 1s TTL) expire; k1, k3, k6 stay live!
	clk.advance(3 * time.Second)

	req := kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "merge"}
	checkMerged := func(reverse, keysOnly bool) {
		r := req
		r.Reverse = reverse
		r.KeysOnly = keysOnly
		resp, err := tbl.Range(bg, r)
		if err != nil {
			t.Fatalf("Range(rev=%v, ko=%v): %v", reverse, keysOnly, err)
		}
		want := []struct {
			name string
			val  string
			exp  int64
		}{
			{"k1", "ov-1", 30_000},
			{"k3", "eng-3", 40_000},
			{"k6", "ov-6", 50_000},
		}
		if reverse {
			slices.Reverse(want)
		}
		if len(resp.Entries) != len(want) {
			t.Fatalf("rev=%v ko=%v: got %d entries, want %d", reverse, keysOnly, len(resp.Entries), len(want))
		}
		for i, w := range want {
			e := resp.Entries[i]
			if e.Key.PartName() != w.name {
				t.Fatalf("rev=%v ko=%v [%d]: name=%q, want %q", reverse, keysOnly, i, e.Key.PartName(), w.name)
			}
			if e.Meta.ExpiresAtMS != w.exp {
				t.Fatalf("rev=%v ko=%v [%d]: exp=%d, want %d", reverse, keysOnly, i, e.Meta.ExpiresAtMS, w.exp)
			}
			if e.Meta.ValueLen != uint32(len(w.val)) {
				t.Fatalf("rev=%v ko=%v [%d]: ValueLen=%d, want %d", reverse, keysOnly, i, e.Meta.ValueLen, len(w.val))
			}
			if keysOnly {
				if e.Value != nil {
					t.Fatalf("keysOnly had non-nil value")
				}
			} else if string(e.Value) != w.val {
				t.Fatalf("rev=%v [%d]: val=%q, want %q", reverse, i, e.Value, w.val)
			}
		}
	}
	checkMerged(false, false)
	checkMerged(false, true)
	checkMerged(true, false)
	checkMerged(true, true)

	// Truncate back to engine's committed LSN (5): drops all overlay mutations!
	tbl.Truncate(5)
	// Now k1=eng-1, k2=eng-2, k3=eng-3, k5=eng-5 are live (k4 expired at 2s; k6 gone).
	resp, err := tbl.Range(bg, req)
	if err != nil {
		t.Fatalf("Range after Truncate: %v", err)
	}
	gotNames := make([]string, len(resp.Entries))
	for i, e := range resp.Entries {
		gotNames[i] = e.Key.PartName()
	}
	if !slices.Equal(gotNames, []string{"k1", "k2", "k3", "k5"}) {
		t.Fatalf("after Truncate got %v, want [k1 k2 k3 k5]", gotNames)
	}
}

func TestRangeMaxBytesAndAtLeastOneEntry(t *testing.T) {
	tbl, _, log := newTestTable(t, newFakeClock(1000))
	tenant := testTenant(1)

	mustSet(t, tbl, kvstore.SetReq{Key: dirValKey(t, 1, "ns", "bytes", "a"), Value: bytes.Repeat([]byte("a"), 2000)})
	mustSet(t, tbl, kvstore.SetReq{Key: dirValKey(t, 1, "ns", "bytes", "b"), Value: bytes.Repeat([]byte("b"), 200)})
	mustSet(t, tbl, kvstore.SetReq{Key: dirValKey(t, 1, "ns", "bytes", "c"), Value: bytes.Repeat([]byte("c"), 200)})
	mustSet(t, tbl, kvstore.SetReq{Key: dirValKey(t, 1, "ns", "bytes", "d"), Value: bytes.Repeat([]byte("d"), 200)})
	mustCommit(t, tbl, log.last())

	// MaxBytes = 500 is smaller than "a" (~2088B), so "a" alone is returned on page 1
	// (always-at-least-one-entry), and "b","c","d" split across subsequent pages.
	req := kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "ns",
		Directory: "bytes",
		MaxBytes:  500,
	}
	p1, err := tbl.Range(bg, req)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if len(p1.Entries) != 1 || p1.Entries[0].Key.PartName() != "a" || !p1.HasMore || p1.NextCursor != "a" {
		t.Fatalf("page 1 = len:%d hasMore:%v cursor:%q", len(p1.Entries), p1.HasMore, p1.NextCursor)
	}

	all, pages := rangeAllPages(t, tbl, req)
	if pages < 3 {
		t.Fatalf("expected >= 3 pages with MaxBytes=500, got %d", pages)
	}
	gotNames := make([]string, len(all))
	for i, e := range all {
		gotNames[i] = e.Key.PartName()
	}
	if !slices.Equal(gotNames, []string{"a", "b", "c", "d"}) {
		t.Fatalf("paginated names = %v, want [a b c d]", gotNames)
	}
}

func TestRangeMaxExpiredScanCap(t *testing.T) {
	clk := newFakeClock(1000)
	tbl, _, log := newTestTable(t, clk)
	tenant := testTenant(1)
	key := func(name string) kvstore.Key { return dirValKey(t, 1, "ns", "expdir", name) }

	// 2 live keys at the start, 5000 expired keys in the middle, 2 live keys at the end.
	mustSet(t, tbl, kvstore.SetReq{Key: key("a0"), Value: []byte("live-a0"), TTL: time.Hour})
	mustSet(t, tbl, kvstore.SetReq{Key: key("a1"), Value: []byte("live-a1"), TTL: time.Hour})
	for i := range 5000 {
		mustSet(t, tbl, kvstore.SetReq{
			Key:   key(fmt.Sprintf("e%05d", i)),
			Value: []byte("x"),
			TTL:   time.Second,
		})
		if (i+1)%500 == 0 {
			mustCommit(t, tbl, log.last())
		}
	}
	mustSet(t, tbl, kvstore.SetReq{Key: key("z0"), Value: []byte("live-z0"), TTL: time.Hour})
	mustSet(t, tbl, kvstore.SetReq{Key: key("z1"), Value: []byte("live-z1"), TTL: time.Hour})
	// Leave z0, z1 in overlay while e* are in engine!

	clk.advance(5 * time.Second)

	for _, reverse := range []bool{false, true} {
		req := kvstore.RangeReq{
			Tenant:    tenant,
			Kind:      kvstore.KindValue,
			Namespace: "ns",
			Directory: "expdir",
			Limit:     10,
			Reverse:   reverse,
		}
		// Page 1 must stop at maxRangeExpiredScan with HasMore=true and advance cursor past scanned expired keys.
		p1, err := tbl.Range(bg, req)
		if err != nil {
			t.Fatalf("reverse=%v page1: %v", reverse, err)
		}
		if !p1.HasMore || p1.NextCursor == "" {
			t.Fatalf("reverse=%v page1 expected HasMore=true and non-empty NextCursor, got %+v", reverse, p1)
		}
		if len(p1.Entries) != 2 {
			t.Fatalf("reverse=%v page1 len=%d, want 2", reverse, len(p1.Entries))
		}

		all, pages := rangeAllPages(t, tbl, req)
		if pages != 2 {
			t.Fatalf("reverse=%v expected 2 pages across 5000 expired keys, got %d", reverse, pages)
		}
		got := make([]string, len(all))
		for i, e := range all {
			got[i] = e.Key.PartName()
		}
		want := []string{"a0", "a1", "z0", "z1"}
		if reverse {
			slices.Reverse(want)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("reverse=%v got %v, want %v", reverse, got, want)
		}
	}
}

func TestRangeLinearizabilitySingleWait(t *testing.T) {
	clk := newFakeClock(1000)
	eng := NewMemEngine()
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{
		Engine: eng,
		Log:    log,
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	tenant := testTenant(1)
	k1 := dirValKey(t, 1, "ns", "lin", "k1")
	k2 := dirValKey(t, 1, "ns", "lin", "k2")

	// Commit k1 first.
	mustSet(t, tbl, kvstore.SetReq{Key: k1, Value: []byte("v1")})
	mustCommit(t, tbl, log.last())

	// Stage k2 while log is stalled (uncommitted in overlay at LSN 2).
	log.mu.Lock()
	log.stalled = true
	log.mu.Unlock()
	if _, err := tbl.Set(bg, kvstore.SetReq{Key: k2, Value: []byte("v2")}); !errors.Is(err, errLogStalled) {
		t.Fatalf("Set(k2) = %v, want errLogStalled", err)
	}

	var waitCalls atomic.Int32
	var waitedLSN atomic.Uint64
	log.mu.Lock()
	log.onWait = func(lsn uint64) error {
		waitCalls.Add(1)
		waitedLSN.Store(lsn)
		// Commit LSN 2 when Range waits for it, and simultaneously stage an
		// uncommitted LSN 3 to prove Range waits at most once!
		log.mu.Lock()
		log.committed = lsn
		log.mu.Unlock()
		tbl.AdvanceCommit(lsn)
		k3 := dirValKey(t, 1, "ns", "lin", "k3")
		_, _ = tbl.Set(bg, kvstore.SetReq{Key: k3, Value: []byte("v3-uncommitted")})
		return nil
	}
	log.mu.Unlock()

	resp, err := tbl.Range(bg, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "ns",
		Directory: "lin",
	})
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	if waitCalls.Load() != 1 || waitedLSN.Load() != 2 {
		t.Fatalf("WaitCommitted called %d times (lsn=%d), want 1 time (lsn=2)", waitCalls.Load(), waitedLSN.Load())
	}
	got := make([]string, len(resp.Entries))
	for i, e := range resp.Entries {
		got[i] = e.Key.PartName()
	}
	if !slices.Equal(got, []string{"k1", "k2"}) {
		t.Fatalf("Range observed %v, want [k1 k2] (committed LSN 2, not uncommitted LSN 3)", got)
	}
}

func TestRangeConcurrentWritesAndApply(t *testing.T) {
	tbl, _, stop := newBlockingTable(t, TableOptions{ApplyBatchBytes: 128})
	defer stop()
	tenant := testTenant(1)

	ctx, cancel := context.WithCancel(bg)
	defer cancel()

	var wg sync.WaitGroup
	// Concurrent writers updating keys in the directory while the background
	// commit loop in newBlockingTable continuously commits and applies batches.
	for w := range 2 {
		wg.Add(1)
		go func(writerID int) {
			defer wg.Done()
			for i := range 150 {
				name := fmt.Sprintf("k%03d", (writerID*16+i)%32)
				k := dirValKey(t, 1, "ns", "conc", name)
				switch i % 5 {
				case 0:
					if err := tbl.Delete(ctx, kvstore.DeleteReq{Key: k}); err != nil {
						t.Errorf("writer %d Delete(%s): %v", writerID, name, err)
						return
					}
				case 1:
					err := tbl.Extend(ctx, k, tbl.clock.NowMS()+int64((2+i)*int(time.Hour/time.Millisecond)))
					if err != nil && !errors.Is(err, kvstore.ErrNotFound) {
						t.Errorf("writer %d Extend(%s): %v", writerID, name, err)
						return
					}
				default:
					val := []byte(fmt.Sprintf("v-%s-%d-%d", name, writerID, i))
					if _, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: val, TTL: time.Hour}); err != nil {
						t.Errorf("writer %d Set(%s): %v", writerID, name, err)
						return
					}
				}
			}
		}(w)
	}

	// Concurrent Range readers (forward, reverse, keysOnly, full) verifying
	// strict key order, valid values, and monotonic per-key versions.
	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			reverse := id%2 == 1
			keysOnly := id >= 2
			maxVer := make(map[string]uint64, 32)
			for range 120 {
				resp, err := tbl.Range(ctx, kvstore.RangeReq{
					Tenant:    tenant,
					Kind:      kvstore.KindValue,
					Namespace: "ns",
					Directory: "conc",
					Limit:     32,
					Reverse:   reverse,
					KeysOnly:  keysOnly,
				})
				if err != nil {
					t.Errorf("reader %d: %v", id, err)
					return
				}
				for i, e := range resp.Entries {
					name := e.Key.PartName()
					if e.Key.Tenant != tenant || e.Key.Namespace() != "ns" || e.Key.Directory() != "conc" {
						t.Errorf("reader %d: unexpected key %+v", id, e.Key)
						return
					}
					if e.Meta.Version == 0 {
						t.Errorf("reader %d: %q has zero version", id, name)
						return
					}
					if prev := maxVer[name]; e.Meta.Version < prev {
						t.Errorf("reader %d: %q version went backwards: %d < %d", id, name, e.Meta.Version, prev)
						return
					}
					maxVer[name] = e.Meta.Version
					if keysOnly {
						if e.Value != nil {
							t.Errorf("reader %d: keysOnly %q has non-nil value", id, name)
							return
						}
						if e.Meta.ValueLen == 0 {
							t.Errorf("reader %d: keysOnly %q has zero ValueLen", id, name)
							return
						}
					} else {
						wantPrefix := "v-" + name + "-"
						if !strings.HasPrefix(string(e.Value), wantPrefix) {
							t.Errorf("reader %d: %q has corrupt value %q (want prefix %q)", id, name, e.Value, wantPrefix)
							return
						}
						if int(e.Meta.ValueLen) != len(e.Value) {
							t.Errorf("reader %d: %q ValueLen=%d != len=%d", id, name, e.Meta.ValueLen, len(e.Value))
							return
						}
					}
					if i > 0 {
						prevName := resp.Entries[i-1].Key.PartName()
						if reverse {
							if prevName <= name {
								t.Errorf("reverse order violated: %q <= %q", prevName, name)
								return
							}
						} else {
							if prevName >= name {
								t.Errorf("forward order violated: %q >= %q", prevName, name)
								return
							}
						}
					}
				}
			}
		}(r)
	}

	wg.Wait()
}

func TestRangeConcurrentTruncate(t *testing.T) {
	clk := newFakeClock(1_700_000_000_000)
	eng := NewMemEngine()
	log := newFakeLog()
	log.blocking = true
	tbl, err := NewTable(TableOptions{
		Engine:          eng,
		Log:             log,
		Clock:           clk,
		ApplyBatchBytes: 64,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	tenant := testTenant(1)
	key := func(i int) kvstore.Key {
		return dirValKey(t, 1, "ns", "trunc", fmt.Sprintf("k%02d", i))
	}

	encodePut := func(k kvstore.Key, ver uint64, val string) []byte {
		return AppendMutation(nil, Mutation{
			Op:  OpPut,
			Key: k,
			Meta: kvstore.Meta{
				Version:     ver,
				ExpiresAtMS: clk.NowMS() + time.Hour.Milliseconds(),
				ValueLen:    uint32(len(val)),
			},
			Value: []byte(val),
		})
	}

	// Seed 8 committed entries in engine.
	var committed uint64
	for i := range 8 {
		val := fmt.Sprintf("committed-0-k%02d", i)
		p := encodePut(key(i), uint64(i+1), val)
		s, err := log.Stage(p)
		if err != nil {
			t.Fatalf("Stage seed: %v", err)
		}
		if err := tbl.AddReplicated(s.LSN, p); err != nil {
			t.Fatalf("AddReplicated seed: %v", err)
		}
		committed = s.LSN
	}
	log.commitTo(committed)
	mustCommit(t, tbl, committed)

	var stop atomic.Bool
	var wg sync.WaitGroup
	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			reverse := id%2 == 1
			keysOnly := id >= 2
			for !stop.Load() {
				resp, err := tbl.Range(bg, kvstore.RangeReq{
					Tenant:    tenant,
					Kind:      kvstore.KindValue,
					Namespace: "ns",
					Directory: "trunc",
					Reverse:   reverse,
					KeysOnly:  keysOnly,
				})
				if errors.Is(err, errLogTruncated) {
					continue
				}
				if err != nil {
					t.Errorf("reader %d: %v", id, err)
					return
				}
				for i, e := range resp.Entries {
					if !keysOnly {
						if strings.Contains(string(e.Value), "poison") {
							t.Errorf("reader %d observed truncated uncommitted value %q for %q", id, e.Value, e.Key.PartName())
							return
						}
						if !strings.HasPrefix(string(e.Value), "committed-") {
							t.Errorf("reader %d unexpected value %q for %q", id, e.Value, e.Key.PartName())
							return
						}
					}
					if i > 0 {
						a, b := resp.Entries[i-1].Key.PartName(), e.Key.PartName()
						if (reverse && a <= b) || (!reverse && a >= b) {
							t.Errorf("reader %d ordering violated: %q vs %q (reverse=%v)", id, a, b, reverse)
							return
						}
					}
				}
			}
		}(r)
	}

	// Repeatedly replicate uncommitted poison entries and truncate them back to
	// committed, interleaved with real committed updates.
	for round := uint64(1); round <= 60; round++ {
		for i := range 4 {
			k := key(int(round+uint64(i)) % 12)
			p := encodePut(k, committed+100+round*10+uint64(i), fmt.Sprintf("poison-%d-%d", round, i))
			s, err := log.Stage(p)
			if err != nil {
				t.Fatalf("Stage poison: %v", err)
			}
			if err := tbl.AddReplicated(s.LSN, p); err != nil {
				t.Fatalf("AddReplicated poison: %v", err)
			}
		}
		// Drop the uncommitted poison records before committing.
		tbl.Truncate(committed)
		log.truncateTo(committed)

		// Stage and commit a real update.
		k := key(int(round) % 10)
		p := encodePut(k, committed+1, fmt.Sprintf("committed-%d-%s", round, k.PartName()))
		s, err := log.Stage(p)
		if err != nil {
			t.Fatalf("Stage commit: %v", err)
		}
		if err := tbl.AddReplicated(s.LSN, p); err != nil {
			t.Fatalf("AddReplicated commit: %v", err)
		}
		committed = s.LSN
		log.commitTo(committed)
		if round%3 == 0 {
			mustCommit(t, tbl, committed)
		} else {
			tbl.AdvanceCommit(committed)
		}
	}

	stop.Store(true)
	wg.Wait()
	mustCommit(t, tbl, committed)
}

func TestRangeMaxBytesClampedToWireLimit(t *testing.T) {
	tbl, _, log := newTestTable(t, newFakeClock(1000))
	tenant := testTenant(1)

	// Write 4 entries of 1.5 MiB each (total 6 MiB > kvstore.MaxRangeWireBytes=4 MiB).
	payload := bytes.Repeat([]byte("m"), 1536<<10)
	for i := range 4 {
		mustSet(t, tbl, kvstore.SetReq{
			Key:   dirValKey(t, 1, "ns", "clamp", fmt.Sprintf("k%d", i)),
			Value: payload,
		})
	}
	mustCommit(t, tbl, log.last())

	// Request MaxBytes far above MaxRangeWireBytes: server must clamp to 4 MiB,
	// so page 1 returns at most 2 entries (~3 MiB), never all 4 (~6 MiB).
	req := kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "ns",
		Directory: "clamp",
		MaxBytes:  kvstore.MaxRangeWireBytes * 4,
	}
	p1, err := tbl.Range(bg, req)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	if len(p1.Entries) != 2 || !p1.HasMore || p1.NextCursor != "k1" {
		t.Fatalf("page 1 = len:%d hasMore:%v cursor:%q, want len:2 hasMore:true cursor:k1",
			len(p1.Entries), p1.HasMore, p1.NextCursor)
	}

	all, pages := rangeAllPages(t, tbl, req)
	if pages != 2 || len(all) != 4 {
		t.Fatalf("all pages = %d entries across %d pages, want 4 entries across 2 pages", len(all), pages)
	}
}

func TestRangeWithWireLimit(t *testing.T) {
	tbl, _, log := newTestTable(t, newFakeClock(1000))
	tenant := testTenant(1)
	dirKey, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, "ns", "wlim")
	if err != nil {
		t.Fatalf("DirRouteKey: %v", err)
	}

	vA := bytes.Repeat([]byte("a"), 4096)
	vB := bytes.Repeat([]byte("b"), 4096)
	vC := bytes.Repeat([]byte("c"), 128)
	mustSet(t, tbl, kvstore.SetReq{Key: dirValKey(t, 1, "ns", "wlim", "a"), Value: vA})
	mustSet(t, tbl, kvstore.SetReq{Key: dirValKey(t, 1, "ns", "wlim", "b"), Value: vB})
	mustCommit(t, tbl, log.last())
	// Leave "c" in overlay so both engine and overlay paths are exercised.
	mustSet(t, tbl, kvstore.SetReq{Key: dirValKey(t, 1, "ns", "wlim", "c"), Value: vC})

	base := kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "wlim"}

	// 1. Tiny maxWireBytes smaller than header aborts immediately with ErrTooLarge.
	if _, err := tbl.RangeWithWireLimit(bg, base, rangeWireHeaderBytes-1); !errors.Is(err, kvstore.ErrTooLarge) {
		t.Fatalf("tiny maxWireBytes: got %v, want ErrTooLarge", err)
	}

	// 2. Oversized 1st entry (forward) or 2nd entry (reverse, where "c" is 128B
	//    and "b" is 4096B) aborts with ErrTooLarge (even though Range succeeds).
	for _, reverse := range []bool{false, true} {
		req := base
		req.Reverse = reverse
		if _, err := tbl.RangeWithWireLimit(bg, req, 2048); !errors.Is(err, kvstore.ErrTooLarge) {
			t.Fatalf("reverse=%v 2 KiB wire limit: got %v, want ErrTooLarge", reverse, err)
		}
	}

	// 3. 1st entry fits maxWireBytes, 2nd entry fits MaxBytes (default 4 MiB)
	//    but pushes wire total over maxWireBytes -> aborts with ErrTooLarge.
	oneEntryWire := rangeWireHeaderBytes + rangeWireEntryBytes(&dirKey, 1, len(vA))
	if _, err := tbl.RangeWithWireLimit(bg, base, oneEntryWire+500); !errors.Is(err, kvstore.ErrTooLarge) {
		t.Fatalf("2nd entry over maxWireBytes: got %v, want ErrTooLarge", err)
	}

	// 4. When MaxBytes stops pagination after 1st entry AND 1st entry + NextCursor
	//    fits maxWireBytes, RangeWithWireLimit succeeds with HasMore=true!
	paginated := base
	paginated.MaxBytes = 5000 // fits "a" (~4180B), stops before "b" (~4180B)
	resp, err := tbl.RangeWithWireLimit(bg, paginated, oneEntryWire+len("a"))
	if err != nil {
		t.Fatalf("paginated fit: %v", err)
	}
	if len(resp.Entries) != 1 || resp.Entries[0].Key.PartName() != "a" || !resp.HasMore || resp.NextCursor != "a" {
		t.Fatalf("paginated fit resp = %+v", resp)
	}

	// 5. Same paginated request with maxWireBytes == oneEntryWire (no room for NextCursor "a"):
	//    must abort with ErrTooLarge instead of exceeding maxWireBytes.
	if _, err := tbl.RangeWithWireLimit(bg, paginated, oneEntryWire); !errors.Is(err, kvstore.ErrTooLarge) {
		t.Fatalf("cursor pushes over maxWireBytes: got %v, want ErrTooLarge", err)
	}

	// 6. KeysOnly uses metadata-only wire size (excludes 4 KiB values), so a 1 KiB
	//    wire limit succeeds for all 3 entries, while a tight 150B limit aborts.
	koReq := base
	koReq.KeysOnly = true
	resp, err = tbl.RangeWithWireLimit(bg, koReq, 1024)
	if err != nil {
		t.Fatalf("keysOnly 1 KiB wire limit: %v", err)
	}
	if len(resp.Entries) != 3 {
		t.Fatalf("keysOnly len = %d, want 3", len(resp.Entries))
	}
	if _, err := tbl.RangeWithWireLimit(bg, koReq, 150); !errors.Is(err, kvstore.ErrTooLarge) {
		t.Fatalf("keysOnly tight wire limit: got %v, want ErrTooLarge", err)
	}
}

func TestSweepAndScanMetaDirectoryKeys(t *testing.T) {
	clk := newFakeClock(10_000)
	tbl, eng, log := newTestTable(t, clk)

	// Mix flat keys and non-empty directory keys (both KindValue and KindList),
	// some expired and some live.
	flatExp := valueKey(t, 1, "flat-exp")
	flatLive := valueKey(t, 1, "flat-live")
	dirValExp1 := dirValKey(t, 1, "ns", "dir:a", "exp-1")
	dirValExp2 := dirValKey(t, 2, "ns", "dir:b", "exp-2")
	dirValLive := dirValKey(t, 1, "ns", "dir:a", "live-1")
	dirListExp, err := kvstore.NewDirKey(testTenant(1), kvstore.KindList, "ns", "dir:a", "list-exp")
	if err != nil {
		t.Fatalf("NewDirKey: %v", err)
	}
	dirListLive, err := kvstore.NewDirKey(testTenant(2), kvstore.KindList, "ns", "dir:b", "list-live")
	if err != nil {
		t.Fatalf("NewDirKey: %v", err)
	}

	mustSet(t, tbl, kvstore.SetReq{Key: flatExp, Value: []byte("fe"), TTL: 2 * time.Second})
	mustSet(t, tbl, kvstore.SetReq{Key: flatLive, Value: []byte("fl"), TTL: time.Hour})
	mustSet(t, tbl, kvstore.SetReq{Key: dirValExp1, Value: []byte("de1"), TTL: 2 * time.Second})
	mustSet(t, tbl, kvstore.SetReq{Key: dirValExp2, Value: []byte("de2"), TTL: 2 * time.Second})
	mustSet(t, tbl, kvstore.SetReq{Key: dirValLive, Value: []byte("dl"), TTL: time.Hour})
	mustPush(t, tbl, kvstore.PushReq{Key: dirListExp, Item: testItem(1), TTL: 2 * time.Second})
	mustPush(t, tbl, kvstore.PushReq{Key: dirListLive, Item: testItem(2), TTL: time.Hour})
	mustCommit(t, tbl, log.last())

	// Verify ScanMeta with SweepStartCursor wrap-around visits all 7 keys.
	for _, seed := range []uint64{0, 42, kvstore.SlotCount / 2, kvstore.SlotCount - 1} {
		seen := make(map[kvstore.Key]int)
		cursor := SweepStartCursor(seed)
		for pass := range 2 {
			if pass == 1 {
				cursor = nil
			}
			for {
				next, err := eng.ScanMeta(cursor, 2, func(k kvstore.Key, _ kvstore.Meta) bool {
					seen[k]++
					return true
				})
				if err != nil {
					t.Fatalf("ScanMeta(seed=%d, pass=%d): %v", seed, pass, err)
				}
				if next == nil {
					break
				}
				cursor = next
			}
		}
		if len(seen) != 7 {
			t.Fatalf("seed=%d wrap-around saw %d keys, want 7", seed, len(seen))
		}
	}

	// Advance past 2s TTL and sweep starting from a non-zero SweepStartCursor with wrap-around.
	clk.advance(5 * time.Second)
	totalDeleted := 0
	cursor := SweepStartCursor(12345)
	for pass := range 2 {
		if pass == 1 {
			cursor = nil
		}
		for {
			next, del, err := tbl.Sweep(bg, cursor, 2)
			if err != nil {
				t.Fatalf("Sweep(pass=%d): %v", pass, err)
			}
			totalDeleted += del
			if next == nil {
				break
			}
			cursor = next
		}
	}
	mustCommit(t, tbl, log.last())

	if totalDeleted != 4 {
		t.Fatalf("Sweep deleted %d keys, want 4 (flatExp, dirValExp1, dirValExp2, dirListExp)", totalDeleted)
	}
	// Verify engine contains only the 3 live keys and Range sees only dirValLive in dir:a.
	remaining := dumpEngine(t, eng)
	if len(remaining) != 3 {
		t.Fatalf("remaining engine keys = %d, want 3", len(remaining))
	}
	for _, live := range []kvstore.Key{flatLive, dirValLive, dirListLive} {
		if _, ok := remaining[live]; !ok {
			t.Fatalf("live key %+v missing after sweep", live)
		}
	}
	resp, err := tbl.Range(bg, kvstore.RangeReq{
		Tenant:    testTenant(1),
		Kind:      kvstore.KindValue,
		Namespace: "ns",
		Directory: "dir:a",
	})
	if err != nil {
		t.Fatalf("Range after sweep: %v", err)
	}
	if len(resp.Entries) != 1 || resp.Entries[0].Key != dirValLive {
		t.Fatalf("Range after sweep = %+v, want only dirValLive", resp.Entries)
	}
}
