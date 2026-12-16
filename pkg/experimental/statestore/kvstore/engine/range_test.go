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

func TestRangeUncommittedWaitScope(t *testing.T) {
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
	key := func(name string) kvstore.Key { return dirValKey(t, 1, "ns", "wscope", name) }

	// Committed baseline keys across prefixes/ranges.
	mustSet(t, tbl, kvstore.SetReq{Key: key("a:1"), Value: []byte("v-a1"), TTL: time.Hour})
	mustSet(t, tbl, kvstore.SetReq{Key: key("b:1"), Value: []byte("v-b1"), TTL: time.Hour})
	mustSet(t, tbl, kvstore.SetReq{Key: key("d:1"), Value: []byte("v-d1"), TTL: time.Hour})
	mustSet(t, tbl, kvstore.SetReq{Key: key("e:1"), Value: []byte("v-e1"), TTL: time.Hour})
	mustSet(t, tbl, kvstore.SetReq{Key: key("m:1"), Value: []byte("v-m1"), TTL: time.Hour})
	mustCommit(t, tbl, log.last())
	// Also keep one committed key in the overlay so both fast and overlay paths are covered.
	mustSet(t, tbl, kvstore.SetReq{Key: key("a:2"), Value: []byte("v-a2"), TTL: time.Hour})
	tbl.AdvanceCommit(log.last())

	// Stall log and stage uncommitted writes:
	// - "b:2" OpPut (inside [b:0, c:0) / Prefix "b:")
	// - "z:9" OpPut (outside [a:0, m:0) and outside Prefix "a:" / "b:")
	// - "c:0" OpPut (exact exclusive End of [b:0, c:0))
	// - "d:1" OpDelete (uncommitted delete)
	// - "e:1" OpSetMeta via Extend (uncommitted meta update)
	log.mu.Lock()
	log.stalled = true
	log.mu.Unlock()
	var b2LSN, d1DelLSN, e1ExtLSN uint64
	for _, name := range []string{"b:2", "z:9", "c:0"} {
		if _, err := tbl.Set(bg, kvstore.SetReq{Key: key(name), Value: []byte("uncommitted-" + name)}); !errors.Is(err, errLogStalled) {
			t.Fatalf("Set(%s) = %v, want errLogStalled", name, err)
		}
		if name == "b:2" {
			b2LSN = log.last()
		}
	}
	if err := tbl.Delete(bg, kvstore.DeleteReq{Key: key("d:1")}); !errors.Is(err, errLogStalled) {
		t.Fatalf("Delete(d:1) = %v, want errLogStalled", err)
	}
	d1DelLSN = log.last()
	if err := tbl.Extend(bg, key("e:1"), clk.NowMS()+2*time.Hour.Milliseconds()); !errors.Is(err, errLogStalled) {
		t.Fatalf("Extend(e:1) = %v, want errLogStalled", err)
	}
	e1ExtLSN = log.last()

	var waitCalls atomic.Int32
	var waitedLSN atomic.Uint64
	log.mu.Lock()
	log.onWait = func(lsn uint64) error {
		waitCalls.Add(1)
		waitedLSN.Store(lsn)
		return errLogStalled
	}
	log.mu.Unlock()

	noWaitCases := []struct {
		name      string
		req       kvstore.RangeReq
		wantNames []string
	}{
		{
			name: "prefix disjoint from uncommitted keys (with committed overlay)",
			req: kvstore.RangeReq{
				Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "wscope",
				Prefix: "a:",
			},
			wantNames: []string{"a:1", "a:2"},
		},
		{
			name: "start/end disjoint from uncommitted keys",
			req: kvstore.RangeReq{
				Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "wscope",
				Start: "m:0", End: "n:0",
			},
			wantNames: []string{"m:1"},
		},
		{
			name: "end boundary excludes uncommitted key at exact End",
			req: kvstore.RangeReq{
				Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "wscope",
				Start: "a:0", End: "b:2",
			},
			wantNames: []string{"a:1", "a:2", "b:1"},
		},
		{
			name: "forward after skips uncommitted key at or before After",
			req: kvstore.RangeReq{
				Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "wscope",
				Start: "b:0", End: "c:0", After: "b:2",
			},
			wantNames: nil,
		},
		{
			name: "reverse after skips uncommitted key at or after After",
			req: kvstore.RangeReq{
				Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "wscope",
				Start: "a:0", End: "z:9", After: "b:2", Reverse: true,
			},
			wantNames: []string{"b:1", "a:2", "a:1"},
		},
	}

	for _, tc := range noWaitCases {
		t.Run(tc.name, func(t *testing.T) {
			waitCalls.Store(0)
			waitedLSN.Store(0)
			resp, err := tbl.Range(bg, tc.req)
			if err != nil {
				t.Fatalf("Range: unexpected err %v", err)
			}
			if waitCalls.Load() != 0 {
				t.Fatalf("expected 0 WaitCommitted calls, got %d (lsn=%d)", waitCalls.Load(), waitedLSN.Load())
			}
			var got []string
			for _, e := range resp.Entries {
				got = append(got, e.Key.PartName())
			}
			if !slices.Equal(got, tc.wantNames) {
				t.Fatalf("got %v, want %v", got, tc.wantNames)
			}
		})
	}

	// Ranges intersecting uncommitted OpPut ("b:2"), OpDelete ("d:1"), or
	// OpSetMeta ("e:1") must wait ONLY on that intersecting key's LSN (never on
	// higher out-of-bounds uncommitted LSNs).
	for _, tc := range []struct {
		name    string
		req     kvstore.RangeReq
		wantLSN uint64
	}{
		{
			name: "in-bounds OpPut at exact Start",
			req: kvstore.RangeReq{
				Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "wscope",
				Start: "b:2", End: "c:0",
			},
			wantLSN: b2LSN,
		},
		{
			name: "in-bounds OpDelete",
			req: kvstore.RangeReq{
				Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "wscope",
				Prefix: "d:",
			},
			wantLSN: d1DelLSN,
		},
		{
			name: "in-bounds OpSetMeta",
			req: kvstore.RangeReq{
				Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "wscope",
				Prefix: "e:",
			},
			wantLSN: e1ExtLSN,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waitCalls.Store(0)
			waitedLSN.Store(0)
			_, err := tbl.Range(bg, tc.req)
			if !errors.Is(err, errLogStalled) {
				t.Fatalf("got err %v, want errLogStalled", err)
			}
			if waitCalls.Load() != 1 || waitedLSN.Load() != tc.wantLSN {
				t.Fatalf("WaitCommitted called %d times with lsn=%d, want 1 time with lsn=%d", waitCalls.Load(), waitedLSN.Load(), tc.wantLSN)
			}
		})
	}
}

type hookRangeEngine struct {
	*MemEngine
	onNewSnap func(inner func() (RangeSnapshot, error)) (RangeSnapshot, error)
}

func (e *hookRangeEngine) NewRangeSnapshot() (RangeSnapshot, error) {
	if e.onNewSnap != nil {
		return e.onNewSnap(e.MemEngine.NewRangeSnapshot)
	}
	return e.MemEngine.NewRangeSnapshot()
}

func TestRangeOffLockNewRangeSnapshot(t *testing.T) {
	for _, withOverlay := range []bool{false, true} {
		name := "engine_only"
		if withOverlay {
			name = "with_overlay"
		}
		t.Run(name, func(t *testing.T) {
			clk := newFakeClock(1000)
			base := NewMemEngine()
			log := newFakeLog()

			entered := make(chan struct{})
			release := make(chan struct{})
			var hookOnce sync.Once
			eng := &hookRangeEngine{
				MemEngine: base,
				onNewSnap: func(inner func() (RangeSnapshot, error)) (RangeSnapshot, error) {
					hookOnce.Do(func() {
						close(entered)
						<-release
					})
					return inner()
				},
			}
			tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
			if err != nil {
				t.Fatalf("NewTable: %v", err)
			}

			k1 := dirValKey(t, 1, "ns", "offlock", "k1")
			k2 := dirValKey(t, 1, "ns", "offlock", "k2")
			mustSet(t, tbl, kvstore.SetReq{Key: k1, Value: []byte("v1")})
			if !withOverlay {
				mustCommit(t, tbl, log.last())
			} else {
				tbl.AdvanceCommit(log.last())
			}

			rangeDone := make(chan error, 1)
			go func() {
				_, rErr := tbl.Range(bg, kvstore.RangeReq{
					Tenant: testTenant(1), Kind: kvstore.KindValue, Namespace: "ns", Directory: "offlock",
				})
				rangeDone <- rErr
			}()

			<-entered

			// While Range is parked inside NewRangeSnapshot, concurrent Set and Get
			// on the EXACT same directory (same stripe!) must complete without blocking.
			opDone := make(chan error, 1)
			go func() {
				if _, sErr := tbl.Set(bg, kvstore.SetReq{Key: k2, Value: []byte("v2")}); sErr != nil {
					opDone <- sErr
					return
				}
				tbl.AdvanceCommit(log.last())
				_, val, gErr := tbl.Get(bg, k2, nil)
				if gErr != nil {
					opDone <- gErr
					return
				}
				if string(val) != "v2" {
					opDone <- fmt.Errorf("Get(k2) = %q, want v2", val)
					return
				}
				opDone <- nil
			}()

			select {
			case err := <-opDone:
				if err != nil {
					close(release)
					t.Fatalf("concurrent Set/Get on same stripe failed: %v", err)
				}
			case <-time.After(2 * time.Second):
				close(release)
				t.Fatal("concurrent Set/Get on same stripe deadlocked: st.mu was held across NewRangeSnapshot")
			}

			close(release)
			if err := <-rangeDone; err != nil {
				t.Fatalf("Range: %v", err)
			}
		})
	}
}

func TestRangeOffLockSnapshotRetryOnApplyUnlink(t *testing.T) {
	t.Run("committed_write_applied_and_unlinked_during_snapshot", func(t *testing.T) {
		clk := newFakeClock(1000)
		base := NewMemEngine()
		log := newFakeLog()
		var tbl *Table
		var snapCalls atomic.Int32

		k1 := dirValKey(t, 1, "ns", "retry", "k1")
		k2 := dirValKey(t, 1, "ns", "retry", "k2")

		eng := &hookRangeEngine{
			MemEngine: base,
			onNewSnap: func(inner func() (RangeSnapshot, error)) (RangeSnapshot, error) {
				call := snapCalls.Add(1)
				snap, err := inner()
				if err != nil || call != 1 {
					return snap, err
				}
				// After snap #1 is captured (missing k2), stage, commit, and
				// Apply k2 so k2 is unlinked from st.dirRecs before Phase 2.
				if _, sErr := tbl.Set(bg, kvstore.SetReq{Key: k2, Value: []byte("v2")}); sErr != nil {
					_ = snap.Close()
					return nil, sErr
				}
				if cErr := tbl.Commit(log.last()); cErr != nil {
					_ = snap.Close()
					return nil, cErr
				}
				return snap, nil
			},
		}
		var err error
		tbl, err = NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}

		// Keep k1 committed in overlay so Range enters Phase 2.
		mustSet(t, tbl, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		tbl.AdvanceCommit(log.last())

		resp, err := tbl.Range(bg, kvstore.RangeReq{
			Tenant: testTenant(1), Kind: kvstore.KindValue, Namespace: "ns", Directory: "retry",
		})
		if err != nil {
			t.Fatalf("Range: %v", err)
		}
		if tbl.rangeSnapRetries.Load() != 1 || snapCalls.Load() != 2 {
			t.Fatalf("retries=%d snapCalls=%d, want 1 and 2", tbl.rangeSnapRetries.Load(), snapCalls.Load())
		}
		got := make([]string, len(resp.Entries))
		for i, e := range resp.Entries {
			got[i] = e.Key.PartName()
		}
		if !slices.Equal(got, []string{"k1", "k2"}) {
			t.Fatalf("Range got %v, want [k1 k2]", got)
		}
	})

	t.Run("op_put_under_op_set_meta_unlinked_during_snapshot", func(t *testing.T) {
		clk := newFakeClock(1000)
		base := NewMemEngine()
		log := newFakeLog()
		var tbl *Table
		var snapCalls atomic.Int32
		var putLSN uint64

		k1 := dirValKey(t, 1, "ns", "retrymeta", "k1")

		eng := &hookRangeEngine{
			MemEngine: base,
			onNewSnap: func(inner func() (RangeSnapshot, error)) (RangeSnapshot, error) {
				call := snapCalls.Add(1)
				snap, err := inner()
				if err != nil || call != 1 {
					return snap, err
				}
				// Apply ONLY the older OpPut (putLSN) after snap #1 was captured,
				// unlinking OpPut from underneath OpSetMeta (r.newer != nil!).
				if cErr := tbl.Commit(putLSN); cErr != nil {
					_ = snap.Close()
					return nil, cErr
				}
				return snap, nil
			},
		}
		var err error
		tbl, err = NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}

		// Stage OpPut (LSN 1) and OpSetMeta (LSN 2) in overlay, both committed but unapplied.
		mustSet(t, tbl, kvstore.SetReq{Key: k1, Value: []byte("v1-meta"), TTL: 10 * time.Second})
		putLSN = log.last()
		if err := tbl.Extend(bg, k1, clk.NowMS()+60_000); err != nil {
			t.Fatalf("Extend: %v", err)
		}
		tbl.AdvanceCommit(log.last())

		resp, err := tbl.Range(bg, kvstore.RangeReq{
			Tenant: testTenant(1), Kind: kvstore.KindValue, Namespace: "ns", Directory: "retrymeta",
		})
		if err != nil {
			t.Fatalf("Range: %v", err)
		}
		if tbl.rangeSnapRetries.Load() != 1 || snapCalls.Load() != 2 {
			t.Fatalf("retries=%d snapCalls=%d, want 1 and 2", tbl.rangeSnapRetries.Load(), snapCalls.Load())
		}
		if len(resp.Entries) != 1 || string(resp.Entries[0].Value) != "v1-meta" || resp.Entries[0].Meta.ExpiresAtMS != 61_000 {
			t.Fatalf("Range got %+v, want k1=v1-meta exp=61000", resp.Entries)
		}
	})
}

func TestRangeOverlayRefPinNoLeakAndIsolation(t *testing.T) {
	clk := newFakeClock(10_000)
	base := NewMemEngine()
	log := newFakeLog()
	var tbl *Table
	var triggerCommitMidScan atomic.Bool
	var injectScanErr atomic.Bool
	scanBoom := errors.New("injected scan error")

	eng := &hookRangeEngine{
		MemEngine: base,
		onNewSnap: func(inner func() (RangeSnapshot, error)) (RangeSnapshot, error) {
			snap, err := inner()
			if err != nil {
				return nil, err
			}
			return &midScanHookSnapshot{
				RangeSnapshot: snap,
				beforeScan: func() error {
					if injectScanErr.Load() {
						return scanBoom
					}
					if triggerCommitMidScan.Swap(false) {
						return tbl.Commit(log.last())
					}
					return nil
				},
			}, nil
		},
	}

	var err error
	tbl, err = NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	tenant := testTenant(1)
	key := func(name string) kvstore.Key { return dirValKey(t, 1, "ns", "pin", name) }
	baseReq := kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "pin"}

	// Seed an engine entry for "k1" first so "k1" exercises the ScanRange
	// overlay-shadowing callback while "k2"/"k3" exercise visitOverlayOnly.
	mustSet(t, tbl, kvstore.SetReq{Key: key("k1"), Value: bytes.Repeat([]byte("0"), 4096), TTL: time.Hour})
	mustCommit(t, tbl, log.last())

	// Seed overlay entries: live values (k1 shadows engine), extended value, and expired value.
	mustSet(t, tbl, kvstore.SetReq{Key: key("k1"), Value: bytes.Repeat([]byte("A"), 4096), TTL: time.Hour})
	mustSet(t, tbl, kvstore.SetReq{Key: key("k2"), Value: bytes.Repeat([]byte("B"), 4096), TTL: time.Hour})
	mustSet(t, tbl, kvstore.SetReq{Key: key("k3"), Value: bytes.Repeat([]byte("C"), 4096), TTL: time.Hour})
	if err := tbl.Extend(bg, key("k3"), clk.NowMS()+2*time.Hour.Milliseconds()); err != nil {
		t.Fatalf("Extend(k3): %v", err)
	}
	mustSet(t, tbl, kvstore.SetReq{Key: key("k4-exp"), Value: bytes.Repeat([]byte("E"), 4096), TTL: time.Second})
	tbl.AdvanceCommit(log.last())
	clk.advance(5 * time.Second)

	// 1. Limit=1 early stop + value mutation isolation.
	limReq := baseReq
	limReq.Limit = 1
	resp, err := tbl.Range(bg, limReq)
	if err != nil {
		t.Fatalf("Range(Limit=1): %v", err)
	}
	if len(resp.Entries) != 1 || !bytes.Equal(resp.Entries[0].Value, bytes.Repeat([]byte("A"), 4096)) {
		t.Fatalf("Range(Limit=1) unexpected entry")
	}
	// Mutating the returned slice must NOT corrupt the overlay record's buffer.
	resp.Entries[0].Value[0] = 'X'
	_, gotVal, err := tbl.Get(bg, key("k1"), nil)
	if err != nil || gotVal[0] != 'A' {
		t.Fatalf("overlay buffer corrupted by caller mutation: err=%v first=%q", err, gotVal[:1])
	}

	// 2. RangeWithWireLimit ErrTooLarge abort must not leak pinned refs.
	if _, err := tbl.RangeWithWireLimit(bg, baseReq, 512); !errors.Is(err, kvstore.ErrTooLarge) {
		t.Fatalf("RangeWithWireLimit(512): got %v, want ErrTooLarge", err)
	}

	// 3. ScanRange error must not leak pinned refs.
	injectScanErr.Store(true)
	if _, err := tbl.Range(bg, baseReq); !errors.Is(err, scanBoom) {
		t.Fatalf("Range(scanErr): got %v, want scanBoom", err)
	}
	injectScanErr.Store(false)

	// 4. Commit/unlink ALL overlay records mid-scan while Range holds pinned valRecs:
	// Range must still return intact values AND release every ref so OverlayBytes()==0.
	triggerCommitMidScan.Store(true)
	resp, err = tbl.Range(bg, baseReq)
	if err != nil {
		t.Fatalf("Range(mid-scan commit): %v", err)
	}
	if len(resp.Entries) != 3 {
		t.Fatalf("Range(mid-scan commit) len=%d, want 3", len(resp.Entries))
	}
	if !bytes.Equal(resp.Entries[0].Value, bytes.Repeat([]byte("A"), 4096)) ||
		!bytes.Equal(resp.Entries[1].Value, bytes.Repeat([]byte("B"), 4096)) ||
		!bytes.Equal(resp.Entries[2].Value, bytes.Repeat([]byte("C"), 4096)) {
		t.Fatalf("Range(mid-scan commit) values corrupted")
	}
	if got := tbl.OverlayBytes(); got != 0 {
		t.Fatalf("OverlayBytes() = %d after mid-scan Commit + Range, want 0 (ref leak!)", got)
	}

	// 5. collectErr (OpSetMeta on top of OpDelete) must release any pinned refs
	// already collected in the same Phase 2 pass. Link live records both before
	// and after bad1 so at least one record is visited and ref-pinned before
	// bad1 triggers collectErr regardless of dirRecs list order (LIFO).
	mustSet(t, tbl, kvstore.SetReq{Key: key("ok0"), Value: bytes.Repeat([]byte("O"), 4096), TTL: time.Hour})
	badKey := key("bad1")
	delPayload := AppendMutation(nil, Mutation{Op: OpDelete, Key: badKey})
	metaPayload := AppendMutation(nil, Mutation{Op: OpSetMeta, Key: badKey, Meta: kvstore.Meta{Version: 99, ExpiresAtMS: clk.NowMS() + time.Hour.Milliseconds()}})
	s1, err := log.Stage(delPayload)
	if err != nil {
		t.Fatalf("Stage delete: %v", err)
	}
	if err := tbl.AddReplicated(s1.LSN, delPayload); err != nil {
		t.Fatalf("AddReplicated delete: %v", err)
	}
	s2, err := log.Stage(metaPayload)
	if err != nil {
		t.Fatalf("Stage meta: %v", err)
	}
	if err := tbl.AddReplicated(s2.LSN, metaPayload); err != nil {
		t.Fatalf("AddReplicated meta: %v", err)
	}
	mustSet(t, tbl, kvstore.SetReq{Key: key("ok1"), Value: bytes.Repeat([]byte("P"), 4096), TTL: time.Hour})
	tbl.AdvanceCommit(log.last())
	if _, err := tbl.Range(bg, baseReq); !errors.Is(err, errOverlayState) {
		t.Fatalf("Range(collectErr): got %v, want errOverlayState", err)
	}
	tbl.Truncate(s1.LSN - 1)
	if err := tbl.Commit(s1.LSN - 1); err != nil {
		t.Fatalf("Commit ok0: %v", err)
	}
	if got := tbl.OverlayBytes(); got != 0 {
		t.Fatalf("OverlayBytes() = %d after collectErr cleanup, want 0 (ref leak!)", got)
	}
}

func TestRangeTruncateInvalidatesKnownAcrossWaitCommitted(t *testing.T) {
	clk := newFakeClock(1000)
	eng := NewMemEngine()
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	tenant := testTenant(1)
	key := func(name string) kvstore.Key { return dirValKey(t, 1, "ns", "truncknown", name) }

	// Commit k1 at LSN 1.
	mustSet(t, tbl, kvstore.SetReq{Key: key("k1"), Value: []byte("committed-k1")})
	mustCommit(t, tbl, log.last())
	baseLSN := log.last()

	// Stall log and stage uncommitted k2 at LSN 2..5 so wait=5 > baseLSN.
	log.mu.Lock()
	log.stalled = true
	log.mu.Unlock()
	for i := range 4 {
		if _, err := tbl.Set(bg, kvstore.SetReq{Key: key(fmt.Sprintf("k%d", i+2)), Value: []byte("old-uncommitted")}); !errors.Is(err, errLogStalled) {
			t.Fatalf("Set: %v", err)
		}
	}

	// Simulate a Truncate(baseLSN) + reused uncommitted poison LSN occurring
	// while Range is in WaitCommitted (finding #1 Trace A).
	var calls atomic.Int32
	log.mu.Lock()
	log.onWait = func(lsn uint64) error {
		if calls.Add(1) == 1 {
			tbl.Truncate(baseLSN)
			log.truncateTo(baseLSN)
			// Stage a new uncommitted poison write at reused LSN baseLSN+1 (< old wait=5).
			_, _ = tbl.Set(bg, kvstore.SetReq{Key: key("poison"), Value: []byte("uncommitted-poison")})
			return nil
		}
		// Second wait is for the newly staged poison LSN; fail it so Range does not read it.
		return errLogTruncated
	}
	log.mu.Unlock()

	resp, err := tbl.Range(bg, kvstore.RangeReq{
		Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "truncknown",
	})
	if !errors.Is(err, errLogTruncated) {
		t.Fatalf("Range after Truncate+reused uncommitted LSN: got resp=%+v err=%v, want errLogTruncated (must NOT return uncommitted poison)", resp, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected Range to re-validate and wait on post-truncate LSN (2 calls), got %d", calls.Load())
	}
}

func TestRangeTruncateInvalidatesKnownAcrossDirUnlinkRetry(t *testing.T) {
	clk := newFakeClock(1000)
	base := NewMemEngine()
	log := newFakeLog()
	var tbl *Table

	tenant := testTenant(1)
	key := func(name string) kvstore.Key { return dirValKey(t, 1, "ns", "truncretry", name) }

	var snapCalls atomic.Int32
	var applyLSN uint64
	eng := &hookRangeEngine{
		MemEngine: base,
		onNewSnap: func(inner func() (RangeSnapshot, error)) (RangeSnapshot, error) {
			snap, err := inner()
			if err != nil {
				return nil, err
			}
			if snapCalls.Add(1) != 1 {
				return snap, nil
			}
			// Apply LSN 2 (k2) while keeping truncateGen unchanged so Phase 2
			// specifically takes the dirUnlinkGen retry branch (keeping known=5).
			if err := tbl.Apply(applyLSN); err != nil {
				_ = snap.Close()
				return nil, err
			}
			// Right after Phase 2 hits dirUnlinkGen mismatch and unlocks st.mu,
			// it calls snap.Close() before retrying Phase 1. Run Truncate and
			// stage a reused uncommitted poison LSN <= old known=5 here (Trace B).
			return &midScanHookSnapshot{
				RangeSnapshot: snap,
				onClose: func() {
					tbl.Truncate(applyLSN)
					log.truncateTo(applyLSN)
					_, _ = tbl.Set(bg, kvstore.SetReq{Key: key("poison"), Value: []byte("uncommitted-poison")})
				},
			}, nil
		},
	}

	var err error
	tbl, err = NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}

	// Commit k1 at LSN 1.
	mustSet(t, tbl, kvstore.SetReq{Key: key("k1"), Value: []byte("committed-k1")})
	mustCommit(t, tbl, log.last())

	// Stall log and stage uncommitted k2..k5 at LSNs 2..5.
	log.mu.Lock()
	log.stalled = true
	log.mu.Unlock()
	for i := range 4 {
		if _, err := tbl.Set(bg, kvstore.SetReq{Key: key(fmt.Sprintf("k%d", i+2)), Value: []byte(fmt.Sprintf("v%d", i+2))}); !errors.Is(err, errLogStalled) {
			t.Fatalf("Set: %v", err)
		}
		if i == 0 {
			applyLSN = log.last() // LSN 2 (k2)
		}
	}

	var waitCalls atomic.Int32
	var secondWaitLSN atomic.Uint64
	log.mu.Lock()
	log.onWait = func(lsn uint64) error {
		if waitCalls.Add(1) == 1 {
			// Commit only up to applyLSN (2) without applying so k2 stays in
			// overlay for tbl.Apply(applyLSN) during snap #1 while LSNs > 2
			// remain truncatable, and return nil so Range establishes known=5.
			log.mu.Lock()
			log.committed = applyLSN
			log.mu.Unlock()
			tbl.AdvanceCommit(applyLSN)
			return nil
		}
		secondWaitLSN.Store(lsn)
		return errLogTruncated
	}
	log.mu.Unlock()

	resp, err := tbl.Range(bg, kvstore.RangeReq{
		Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "truncretry",
	})
	if !errors.Is(err, errLogTruncated) {
		t.Fatalf("Range after dirUnlinkGen retry + Truncate + reused LSN: got resp=%+v err=%v, want errLogTruncated", resp, err)
	}
	if tbl.rangeSnapRetries.Load() != 1 {
		t.Fatalf("rangeSnapRetries = %d, want 1", tbl.rangeSnapRetries.Load())
	}
	if waitCalls.Load() != 2 || secondWaitLSN.Load() != applyLSN+1 {
		t.Fatalf("waitCalls=%d secondWaitLSN=%d, want 2 and %d", waitCalls.Load(), secondWaitLSN.Load(), applyLSN+1)
	}
}

func TestRangeContextCancelDuringUnlinkRetry(t *testing.T) {
	clk := newFakeClock(1000)
	base := NewMemEngine()
	log := newFakeLog()
	var tbl *Table

	ctx, cancel := context.WithCancel(bg)
	defer cancel()

	k1 := dirValKey(t, 1, "ns", "cancelretry", "k1")
	k2 := dirValKey(t, 1, "ns", "cancelretry", "k2")

	eng := &hookRangeEngine{
		MemEngine: base,
		onNewSnap: func(inner func() (RangeSnapshot, error)) (RangeSnapshot, error) {
			snap, err := inner()
			if err != nil {
				return nil, err
			}
			// Trigger a dirUnlinkGen bump and cancel ctx before Phase 2 checks it.
			if _, sErr := tbl.Set(bg, kvstore.SetReq{Key: k2, Value: []byte("v2")}); sErr != nil {
				_ = snap.Close()
				return nil, sErr
			}
			if cErr := tbl.Commit(log.last()); cErr != nil {
				_ = snap.Close()
				return nil, cErr
			}
			cancel()
			return snap, nil
		},
	}
	var err error
	tbl, err = NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	mustSet(t, tbl, kvstore.SetReq{Key: k1, Value: []byte("v1")})
	tbl.AdvanceCommit(log.last())

	_, err = tbl.Range(ctx, kvstore.RangeReq{
		Tenant: testTenant(1), Kind: kvstore.KindValue, Namespace: "ns", Directory: "cancelretry",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Range with cancelled ctx during retry: got %v, want context.Canceled", err)
	}
	if tbl.rangeSnapRetries.Load() != 1 {
		t.Fatalf("rangeSnapRetries = %d, want 1", tbl.rangeSnapRetries.Load())
	}
}

func TestRangeContextCancelDuringTruncateRetry(t *testing.T) {
	clk := newFakeClock(1000)
	base := NewMemEngine()
	log := newFakeLog()
	var tbl *Table

	ctx, cancel := context.WithCancel(bg)
	defer cancel()

	k1 := dirValKey(t, 1, "ns", "canceltrunc", "k1")

	eng := &hookRangeEngine{
		MemEngine: base,
		onNewSnap: func(inner func() (RangeSnapshot, error)) (RangeSnapshot, error) {
			snap, err := inner()
			if err != nil {
				return nil, err
			}
			// Trigger a truncateGen bump and cancel ctx before Phase 2 checks it.
			tbl.Truncate(0)
			cancel()
			return snap, nil
		},
	}
	var err error
	tbl, err = NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	mustSet(t, tbl, kvstore.SetReq{Key: k1, Value: []byte("v1")})
	tbl.AdvanceCommit(log.last())

	_, err = tbl.Range(ctx, kvstore.RangeReq{
		Tenant: testTenant(1), Kind: kvstore.KindValue, Namespace: "ns", Directory: "canceltrunc",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Range with cancelled ctx during truncate retry: got %v, want context.Canceled", err)
	}
}

func TestRangeSeqlockOddTruncateGen(t *testing.T) {
	clk := newFakeClock(1000)
	tbl, _, log := newTestTable(t, clk)
	tenant := testTenant(1)

	k1Keep := dirValKey(t, 1, "ns", "seqlock-d1", "keep")
	k1Drop := dirValKey(t, 1, "ns", "seqlock-d1", "drop")
	st1 := tbl.stripeOf(&k1Keep)

	// Pick a second directory on a distinct stripe so we can park Truncate
	// mid-unlink while Range acquires st1.mu.
	var (
		k2Park kvstore.Key
		st2    *stripe
	)
	for i := 0; ; i++ {
		cand := dirValKey(t, 1, "ns", fmt.Sprintf("seqlock-d2-%d", i), "park")
		if st := tbl.stripeOf(&cand); st != st1 {
			k2Park = cand
			st2 = st
			break
		}
	}

	// Commit k1Keep into the engine as the post-truncate baseline.
	mustSet(t, tbl, kvstore.SetReq{Key: k1Keep, Value: []byte("kept")})
	baseLSN := log.last()
	mustCommit(t, tbl, baseLSN)

	// Stage unapplied records on st2 (first, so Truncate blocks on st2 before
	// unlinking st1) and st1.
	mustSet(t, tbl, kvstore.SetReq{Key: k2Park, Value: []byte("park")})
	mustSet(t, tbl, kvstore.SetReq{Key: k1Drop, Value: []byte("dropped")})
	tbl.AdvanceCommit(log.last())

	// Hold st2.mu in a dedicated goroutine (so the test goroutine never holds
	// two KVStripe locks under -tags=lockrank) and launch Truncate(baseLSN) so
	// it sets truncateGen odd and blocks inside unlinkRun on st2.
	st2Locked := make(chan struct{})
	unlockSt2 := make(chan struct{})
	st2Done := make(chan struct{})
	var unlockOnce sync.Once
	releaseSt2 := func() {
		unlockOnce.Do(func() {
			close(unlockSt2)
			<-st2Done
		})
	}
	defer releaseSt2()
	go func() {
		defer close(st2Done)
		st2.mu.Lock()
		close(st2Locked)
		<-unlockSt2
		st2.mu.Unlock()
	}()
	<-st2Locked

	truncDone := make(chan struct{})
	go func() {
		defer close(truncDone)
		tbl.Truncate(baseLSN)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for tbl.truncateGen.Load()&1 == 0 {
		if time.Now().After(deadline) {
			releaseSt2()
			<-truncDone
			t.Fatal("timed out waiting for Truncate to set truncateGen odd")
		}
		time.Sleep(time.Millisecond)
	}

	req := kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "ns",
		Directory: "seqlock-d1",
	}

	// 1. Cancelled context must exit immediately from the truncGen&1 != 0 guard.
	cancelledCtx, cancel := context.WithCancel(bg)
	cancel()
	if _, err := tbl.Range(cancelledCtx, req); !errors.Is(err, context.Canceled) {
		releaseSt2()
		<-truncDone
		t.Fatalf("Range(cancelledCtx) during odd truncateGen: got %v, want context.Canceled", err)
	}

	// 2. Live Range on st1 must wait/yield through odd truncateGen and observe
	// only the post-truncate committed state once Truncate completes.
	type rangeRes struct {
		resp kvstore.RangeResp
		err  error
	}
	rangeDone := make(chan rangeRes, 1)
	go func() {
		resp, err := tbl.Range(bg, req)
		rangeDone <- rangeRes{resp: resp, err: err}
	}()

	// Give Range a moment to observe the odd truncateGen before unblocking Truncate.
	time.Sleep(2 * time.Millisecond)
	releaseSt2()

	<-truncDone
	if gen := tbl.truncateGen.Load(); gen&1 != 0 {
		t.Fatalf("truncateGen = %d after Truncate, want even", gen)
	}

	res := <-rangeDone
	if res.err != nil {
		t.Fatalf("Range after Truncate: %v", res.err)
	}
	if len(res.resp.Entries) != 1 || res.resp.Entries[0].Key.PartName() != "keep" {
		t.Fatalf("Range observed %+v, want only [keep]", res.resp.Entries)
	}
}

type midScanHookSnapshot struct {
	RangeSnapshot
	beforeScan func() error
	onClose    func()
}

func (s *midScanHookSnapshot) Close() error {
	err := s.RangeSnapshot.Close()
	if s.onClose != nil {
		s.onClose()
	}
	return err
}

func (s *midScanHookSnapshot) ScanRange(
	dirKey kvstore.Key,
	lower, upper string,
	lowerExclusive, keysOnly, reverse bool,
	wantValue func(name string, meta kvstore.Meta) bool,
	fn func(name string, meta kvstore.Meta, val []byte) bool,
) error {
	if s.beforeScan != nil {
		if err := s.beforeScan(); err != nil {
			return err
		}
	}
	return s.RangeSnapshot.ScanRange(dirKey, lower, upper, lowerExclusive, keysOnly, reverse, wantValue, fn)
}
