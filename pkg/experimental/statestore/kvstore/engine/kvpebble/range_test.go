package kvpebble

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

type rangeFakeClock struct {
	ms atomic.Int64
}

func newRangeFakeClock(ms int64) *rangeFakeClock {
	c := &rangeFakeClock{}
	c.ms.Store(ms)
	return c
}

func (c *rangeFakeClock) Now() time.Time                         { return time.UnixMilli(c.ms.Load()) }
func (c *rangeFakeClock) NowMS() int64                           { return c.ms.Load() }
func (c *rangeFakeClock) MonoNow() time.Duration                 { return time.Duration(c.ms.Load()) * time.Millisecond }
func (c *rangeFakeClock) AfterFunc(time.Duration, func()) sys.Timer { panic("unused") }
func (c *rangeFakeClock) advance(d time.Duration)                { c.ms.Add(d.Milliseconds()) }

type rangeTestLog struct {
	mu      sync.Mutex
	next    uint64
	stalled bool
	onWait  func(lsn uint64) error
}

var errRangeLogStalled = errors.New("rangeTestLog: stalled")

func (l *rangeTestLog) Stage([]byte) (kvengine.Staged, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.next++
	return kvengine.Staged{LSN: l.next}, nil
}

func (l *rangeTestLog) Finish(context.Context, kvengine.Staged) error {
	l.mu.Lock()
	stalled := l.stalled
	l.mu.Unlock()
	if stalled {
		return errRangeLogStalled
	}
	return nil
}

func (l *rangeTestLog) WaitCommitted(_ context.Context, lsn uint64) error {
	l.mu.Lock()
	fn := l.onWait
	l.mu.Unlock()
	if fn != nil {
		return fn(lsn)
	}
	return nil
}

func (l *rangeTestLog) last() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.next
}

func mustDirKey(t testing.TB, tenantByte byte, kind kvstore.Kind, ns, dir, name string) kvstore.Key {
	t.Helper()
	var tenant [32]byte
	tenant[0] = tenantByte
	k, err := kvstore.NewDirKey(tenant, kind, ns, dir, name)
	require.NoError(t, err)
	return k
}

func TestPebbleScanRangeBoundsAndOrder(t *testing.T) {
	e := mustOpen(t, Options{
		Dir:   "shard",
		FS:    vfs.NewMem(),
		Cache: testCache(t),
	})
	defer func() { require.NoError(t, e.Close()) }()

	var tenant [32]byte
	tenant[0] = 1
	dirKey, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, "ns", "dir:main")
	require.NoError(t, err)

	// Populate target directory with prefix-tricky names and an empty value,
	// plus adjacent directories and flat keys that must never leak.
	names := []string{"a", "a-", "a0", "a:1", "ab", "b"}
	var muts []kvengine.Mutation
	for i, name := range names {
		var val []byte
		if name != "a-" {
			val = []byte("v-" + name)
		}
		k := mustDirKey(t, 1, kvstore.KindValue, "ns", "dir:main", name)
		muts = append(muts, kvengine.Mutation{
			Op:    kvengine.OpPut,
			Key:   k,
			Meta:  kvstore.Meta{Version: uint64(i + 1), ValueLen: uint32(len(val))},
			Value: val,
		})
	}
	// Adjacent dirs, flat keys, and KindList keys in the EXACT same (Tenant, Namespace, Directory).
	for _, extra := range []kvstore.Key{
		mustDirKey(t, 1, kvstore.KindValue, "ns", "", "a"),
		mustDirKey(t, 1, kvstore.KindValue, "ns", "dir", "a"),
		mustDirKey(t, 1, kvstore.KindValue, "ns", "dir:mai", "a"),
		mustDirKey(t, 1, kvstore.KindValue, "ns", "dir:main-", "a"),
		mustDirKey(t, 1, kvstore.KindValue, "ns", "dir:main0", "a"),
		mustDirKey(t, 1, kvstore.KindValue, "ns", "dir:main:sub", "a"),
		mustDirKey(t, 1, kvstore.KindValue, "ns", "dir:maio", "a"),
		mustDirKey(t, 1, kvstore.KindValue, "ns2", "dir:main", "a"),
		mustDirKey(t, 2, kvstore.KindValue, "ns", "dir:main", "a"),
	} {
		muts = append(muts, kvengine.Mutation{
			Op:    kvengine.OpPut,
			Key:   extra,
			Meta:  kvstore.Meta{Version: 99, ValueLen: 4},
			Value: []byte("leak"),
		})
	}
	for _, listName := range []string{"a", "a0", "b"} {
		lk := mustDirKey(t, 1, kvstore.KindList, "ns", "dir:main", listName)
		pm := kvengine.Mutation{
			Op:      kvengine.OpPutListItem,
			Key:     lk,
			ItemSeq: 1,
			Value:   []byte("list-leak"),
		}
		pm.SetItemID("item1")
		muts = append(muts,
			pm,
			kvengine.Mutation{
				Op:   kvengine.OpSetMeta,
				Key:  lk,
				Meta: kvstore.Meta{Version: 1, Count: 1, Bytes: 9, LastSeq: 1},
			},
		)
	}
	require.NoError(t, e.Apply(muts, 1))

	snap, err := e.NewRangeSnapshot()
	require.NoError(t, err)
	defer func() { require.NoError(t, snap.Close()) }()

	cases := []struct {
		name           string
		lower          string
		upper          string
		lowerExclusive bool
		want           []string
	}{
		{"all", "", "", false, []string{"a", "a-", "a0", "a:1", "ab", "b"}},
		{"lower a upper ab", "a", "ab", false, []string{"a", "a-", "a0", "a:1"}},
		{"lower a exclusive upper ab", "a", "ab", true, []string{"a-", "a0", "a:1"}},
		{"lower a exclusive upper a-", "a", "a-", true, nil},
		{"lower a upper a", "a", "a", false, nil},
		{"lower a exclusive upper a", "a", "a", true, nil},
		{"lower a upper a0", "a", "a0", false, []string{"a", "a-"}},
		{"lower ab upper empty", "ab", "", false, []string{"ab", "b"}},
		{"lower ab exclusive upper empty", "ab", "", true, []string{"b"}},
		{"lower b exclusive upper empty", "b", "", true, nil},
		{"lower a- upper b", "a-", "b", false, []string{"a-", "a0", "a:1", "ab"}},
		{"lower z upper empty", "z", "", false, nil},
	}

	for _, tc := range cases {
		for _, reverse := range []bool{false, true} {
			for _, keysOnly := range []bool{false, true} {
				var gotNames []string
				err := snap.ScanRange(dirKey, tc.lower, tc.upper, tc.lowerExclusive, keysOnly, reverse, nil, func(name string, meta kvstore.Meta, val []byte) bool {
					gotNames = append(gotNames, name)
					if keysOnly {
						require.Nil(t, val)
					} else if name == "a-" {
						require.Empty(t, val)
					} else {
						require.Equal(t, []byte("v-"+name), val)
					}
					return true
				})
				require.NoError(t, err)
				want := slices.Clone(tc.want)
				if reverse {
					slices.Reverse(want)
				}
				require.Equal(t, want, gotNames, "%s rev=%v ko=%v", tc.name, reverse, keysOnly)
			}
		}
	}
}

func TestPebbleScanRangeKeysOnlyReadsNoBlobValues(t *testing.T) {
	const keys, size = 32, 1 << 20
	var tenant [32]byte
	tenant[0] = 7
	dirKey, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, "ns", "blobs")
	require.NoError(t, err)

	scanBytes := func(t *testing.T, disableSep, reverse bool) int64 {
		fs := &readCountFS{FS: vfs.NewMem()}
		opts := Options{
			Dir:                    "shard",
			FS:                     fs,
			Cache:                  testCache(t),
			DisableValueSeparation: disableSep,
		}
		e := mustOpen(t, opts)
		for i := 0; i < keys; i++ {
			k := mustDirKey(t, 7, kvstore.KindValue, "ns", "blobs", fmt.Sprintf("k-%03d", i))
			val := fillBytes(rand.New(rand.NewPCG(uint64(i), 2)), size)
			require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, val)}, uint64(i+1)))
		}
		_, err := e.Flush()
		require.NoError(t, err)
		require.NoError(t, e.Close())

		opts.Cache = testCache(t)
		e = mustOpen(t, opts)
		defer func() { require.NoError(t, e.Close()) }()

		snap, err := e.NewRangeSnapshot()
		require.NoError(t, err)
		defer func() { require.NoError(t, snap.Close()) }()

		before := fs.bytes.Load()
		count := 0
		require.NoError(t, snap.ScanRange(dirKey, "", "", false, true, reverse, nil, func(_ string, meta kvstore.Meta, val []byte) bool {
			require.Nil(t, val)
			require.EqualValues(t, size, meta.ValueLen)
			count++
			return true
		}))
		require.Equal(t, keys, count)
		return fs.bytes.Load() - before
	}

	for _, reverse := range []bool{false, true} {
		on := scanBytes(t, false, reverse)
		off := scanBytes(t, true, reverse)
		t.Logf("reverse=%v keysOnly scan read %d bytes with blob separation vs %d bytes without", reverse, on, off)
		require.Less(t, on, int64(256<<10))
		require.Greater(t, off, int64(keys*size))
	}
}

func TestRangeDifferentialMemVsPebble(t *testing.T) {
	ctx := context.Background()
	clk := newRangeFakeClock(100_000)

	memEng := kvengine.NewMemEngine()
	memLog := &rangeTestLog{}
	memTbl, err := kvengine.NewTable(kvengine.TableOptions{
		Engine: memEng,
		Log:    memLog,
		Clock:  clk,
	})
	require.NoError(t, err)

	pebEng := mustOpen(t, Options{
		Dir:   "shard",
		FS:    vfs.NewMem(),
		Cache: testCache(t),
	})
	defer func() { require.NoError(t, pebEng.Close()) }()
	pebLog := &rangeTestLog{}
	pebTbl, err := kvengine.NewTable(kvengine.TableOptions{
		Engine: pebEng,
		Log:    pebLog,
		Clock:  clk,
	})
	require.NoError(t, err)

	var tenant [32]byte
	tenant[0] = 1

	setBoth := func(req kvstore.SetReq) {
		m1, err1 := memTbl.Set(ctx, req)
		m2, err2 := pebTbl.Set(ctx, req)
		require.Equal(t, err1, err2)
		require.Equal(t, m1, m2)
	}
	delBoth := func(req kvstore.DeleteReq) {
		err1 := memTbl.Delete(ctx, req)
		err2 := pebTbl.Delete(ctx, req)
		require.Equal(t, err1, err2)
	}
	extendBoth := func(k kvstore.Key, exp int64) {
		err1 := memTbl.Extend(ctx, k, exp)
		err2 := pebTbl.Extend(ctx, k, exp)
		require.Equal(t, err1, err2)
	}
	commitBoth := func(lsn uint64) {
		require.NoError(t, memTbl.Commit(lsn))
		require.NoError(t, pebTbl.Commit(lsn))
	}
	advanceBoth := func(lsn uint64) {
		memTbl.AdvanceCommit(lsn)
		pebTbl.AdvanceCommit(lsn)
	}
	truncateBoth := func(lsn uint64) {
		memTbl.Truncate(lsn)
		pebTbl.Truncate(lsn)
	}

	assertRangeEqual := func(desc string, req kvstore.RangeReq) {
		t.Helper()
		for page := 1; page <= 200; page++ {
			r1, err1 := memTbl.Range(ctx, req)
			r2, err2 := pebTbl.Range(ctx, req)
			require.Equal(t, err1, err2, "%s page %d err", desc, page)
			require.Equal(t, r1, r2, "%s page %d resp", desc, page)
			if err1 != nil || !r1.HasMore {
				return
			}
			req.After = r1.NextCursor
		}
		t.Fatalf("%s: pagination exceeded 200 pages", desc)
	}

	checkMatrix := func(stage string) {
		t.Helper()
		base := kvstore.RangeReq{Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "app:orders"}
		queries := []struct {
			name string
			req  kvstore.RangeReq
		}{
			{"all-fwd", base},
			{"all-rev", func() kvstore.RangeReq { r := base; r.Reverse = true; return r }()},
			{"page2-fwd", func() kvstore.RangeReq { r := base; r.Limit = 2; return r }()},
			{"page2-rev", func() kvstore.RangeReq { r := base; r.Limit = 2; r.Reverse = true; return r }()},
			{"keysOnly-fwd", func() kvstore.RangeReq { r := base; r.Limit = 3; r.KeysOnly = true; return r }()},
			{"keysOnly-rev", func() kvstore.RangeReq { r := base; r.Limit = 3; r.KeysOnly = true; r.Reverse = true; return r }()},
			{"prefix-colon-fwd", func() kvstore.RangeReq { r := base; r.Prefix = "ord:2026:"; r.Limit = 2; return r }()},
			{"prefix-colon-rev", func() kvstore.RangeReq { r := base; r.Prefix = "ord:2026:"; r.Limit = 2; r.Reverse = true; return r }()},
			{"bounds-fwd", func() kvstore.RangeReq { r := base; r.Start = "a-"; r.End = "ord:2026:z"; r.Limit = 2; return r }()},
			{"bounds-rev", func() kvstore.RangeReq { r := base; r.Start = "a-"; r.End = "ord:2026:z"; r.Limit = 2; r.Reverse = true; return r }()},
			{"maxBytes-small-fwd", func() kvstore.RangeReq { r := base; r.MaxBytes = 150; return r }()},
			{"maxBytes-small-rev", func() kvstore.RangeReq { r := base; r.MaxBytes = 150; r.Reverse = true; return r }()},
		}
		for _, q := range queries {
			assertRangeEqual(stage+"/"+q.name, q.req)
		}
	}

	key := func(name string) kvstore.Key { return mustDirKey(t, 1, kvstore.KindValue, "ns", "app:orders", name) }

	// Seed flat keys, adjacent directories, and KindList keys in the EXACT same
	// (Tenant, Namespace, Directory) as distractors to prove strict isolation.
	setBoth(kvstore.SetReq{Key: mustKey(t, 1, kvstore.KindValue, "ns", "a"), Value: []byte("flat")})
	setBoth(kvstore.SetReq{Key: mustDirKey(t, 1, kvstore.KindValue, "ns", "app:order", "a"), Value: []byte("adj1")})
	setBoth(kvstore.SetReq{Key: mustDirKey(t, 1, kvstore.KindValue, "ns", "app:orders:2", "a"), Value: []byte("adj2")})
	setBoth(kvstore.SetReq{Key: mustDirKey(t, 1, kvstore.KindValue, "ns", "app:orders0", "a"), Value: []byte("adj3")})
	for _, listName := range []string{"a", "ord:2026:01", "z"} {
		lk := mustDirKey(t, 1, kvstore.KindList, "ns", "app:orders", listName)
		ok1, err1 := memTbl.Push(ctx, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "i1", Value: []byte("list-distractor")}})
		ok2, err2 := pebTbl.Push(ctx, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "i1", Value: []byte("list-distractor")}})
		require.NoError(t, err1)
		require.NoError(t, err2)
		require.True(t, ok1)
		require.True(t, ok2)
	}

	// Stage 1: Writes all in overlay (before Apply).
	setBoth(kvstore.SetReq{Key: key("a"), Value: []byte("val-a"), TTL: 10 * time.Second})
	setBoth(kvstore.SetReq{Key: key("a-"), Value: nil, TTL: 10 * time.Second}) // empty value
	setBoth(kvstore.SetReq{Key: key("a0"), Value: bytes.Repeat([]byte("0"), 400), TTL: 2 * time.Second})
	setBoth(kvstore.SetReq{Key: key("ab"), Value: []byte("val-ab"), TTL: 10 * time.Second})
	setBoth(kvstore.SetReq{Key: key("ord:2026:01"), Value: []byte("order-1"), TTL: 10 * time.Second})
	setBoth(kvstore.SetReq{Key: key("ord:2026:02"), Value: []byte("order-2"), TTL: 10 * time.Second})
	setBoth(kvstore.SetReq{Key: key("ord:2026:03"), Value: []byte("order-3"), TTL: 2 * time.Second})
	setBoth(kvstore.SetReq{Key: key("z"), Value: bytes.Repeat([]byte("z"), 300), TTL: 10 * time.Second})
	advanceBoth(memLog.last())
	checkMatrix("stage1-overlay-only")

	// Stage 2: Partial Apply (half in engine, half in overlay).
	halfLSN := memLog.last() - 4
	commitBoth(halfLSN)
	checkMatrix("stage2-partial-apply")

	// Stage 3: Full Apply, then overlay overwrites, deletes, extends (engine value + overlay value).
	fullLSN := memLog.last()
	commitBoth(fullLSN)
	checkMatrix("stage3-engine-only")

	setBoth(kvstore.SetReq{Key: key("a"), Value: []byte("val-a-v2"), TTL: 20 * time.Second})
	delBoth(kvstore.DeleteReq{Key: key("ab")})
	extendBoth(key("ord:2026:01"), clk.NowMS()+60_000) // OpSetMeta on engine-only value
	setBoth(kvstore.SetReq{Key: key("ord:2026:04"), Value: []byte("order-4"), TTL: 10 * time.Second})
	extendBoth(key("ord:2026:04"), clk.NowMS()+90_000) // OpSetMeta on overlay value
	advanceBoth(memLog.last())
	checkMatrix("stage4-mixed-mutations-before-expiry")

	// Stage 5: Advance clock so 2s TTL keys expire while extended/10s keys stay live.
	clk.advance(3 * time.Second)
	checkMatrix("stage5-after-expiry")

	// Stage 6: Truncate back to fullLSN (reverts stage 4 overlay mutations).
	truncateBoth(fullLSN)
	checkMatrix("stage6-after-truncate")

	// Stage 7: 5,000 expired keys followed by live keys (tests maxRangeExpiredScan cap).
	expKey := func(name string) kvstore.Key { return mustDirKey(t, 1, kvstore.KindValue, "ns", "exp:cap", name) }
	setBoth(kvstore.SetReq{Key: expKey("00-live"), Value: []byte("first"), TTL: time.Hour})
	for i := range 5000 {
		setBoth(kvstore.SetReq{Key: expKey(fmt.Sprintf("e-%05d", i)), Value: []byte("x"), TTL: time.Second})
		if (i+1)%1000 == 0 {
			commitBoth(memLog.last())
		}
	}
	setBoth(kvstore.SetReq{Key: expKey("zz-live"), Value: []byte("last"), TTL: time.Hour})
	advanceBoth(memLog.last())
	clk.advance(5 * time.Second)
	assertRangeEqual("stage7-expired-cap-fwd", kvstore.RangeReq{
		Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "exp:cap", Limit: 10,
	})
	assertRangeEqual("stage7-expired-cap-rev", kvstore.RangeReq{
		Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "exp:cap", Limit: 10, Reverse: true,
	})

	// Stage 8: Linearizability wait on uncommitted write on both engines.
	linKey := func(name string) kvstore.Key { return mustDirKey(t, 1, kvstore.KindValue, "ns", "lin:diff", name) }
	setBoth(kvstore.SetReq{Key: linKey("k1"), Value: []byte("v1")})
	commitBoth(memLog.last())

	memLog.mu.Lock()
	memLog.stalled = true
	memLog.onWait = func(lsn uint64) error {
		memTbl.AdvanceCommit(lsn)
		return nil
	}
	memLog.mu.Unlock()
	pebLog.mu.Lock()
	pebLog.stalled = true
	pebLog.onWait = func(lsn uint64) error {
		pebTbl.AdvanceCommit(lsn)
		return nil
	}
	pebLog.mu.Unlock()

	_, err = memTbl.Set(ctx, kvstore.SetReq{Key: linKey("k2"), Value: []byte("v2")})
	require.ErrorIs(t, err, errRangeLogStalled)
	_, err = pebTbl.Set(ctx, kvstore.SetReq{Key: linKey("k2"), Value: []byte("v2")})
	require.ErrorIs(t, err, errRangeLogStalled)

	assertRangeEqual("stage8-linearizable-wait", kvstore.RangeReq{
		Tenant: tenant, Kind: kvstore.KindValue, Namespace: "ns", Directory: "lin:diff",
	})
}

func TestPebbleRangeBlobReadAvoidance(t *testing.T) {
	ctx := context.Background()
	const blobSize = 1 << 20 // 1 MiB -> value-separated into .blob files

	var tenant [32]byte
	tenant[0] = 9

	fs := &readCountFS{FS: vfs.NewMem()}
	opts := Options{
		Dir:   "shard",
		FS:    fs,
		Cache: testCache(t),
	}
	e := mustOpen(t, opts)
	clk := newRangeFakeClock(10_000)

	// Write 9 keys with 1 MiB blob values and flush to SSTables + blob files.
	type spec struct {
		name string
		ttl  time.Duration
	}
	specs := []spec{
		{"00-after", time.Hour},
		{"01-expired-a", time.Second},
		{"02-expired-b", time.Second},
		{"03-shadowed-put", time.Hour},
		{"04-shadowed-del", time.Hour},
		{"05-live-1", time.Hour},
		{"06-live-2", time.Hour},
		{"07-probe-limit-plus-1", time.Hour},
		{"08-extra", time.Hour},
	}
	for i, sp := range specs {
		k := mustDirKey(t, 9, kvstore.KindValue, "ns", "avoid", sp.name)
		val := fillBytes(rand.New(rand.NewPCG(uint64(i+1), 99)), blobSize)
		m := put(k, uint64(i+1), val)
		m.Meta.ExpiresAtMS = clk.NowMS() + sp.ttl.Milliseconds()
		require.NoError(t, e.Apply([]kvengine.Mutation{m}, uint64(i+1)))
	}
	_, err := e.Flush()
	require.NoError(t, err)
	require.NoError(t, e.Close())

	// Reopen with a fresh empty block cache so any blob read hits readCountFS.
	opts.Cache = testCache(t)
	e = mustOpen(t, opts)
	defer func() { require.NoError(t, e.Close()) }()

	log := &rangeTestLog{next: e.AppliedLSN()}
	tbl, err := kvengine.NewTable(kvengine.TableOptions{
		Engine: e,
		Log:    log,
		Clock:  clk,
	})
	require.NoError(t, err)

	// Stage overlay mutations: overwrite 03-shadowed-put and delete 04-shadowed-del.
	_, err = tbl.Set(ctx, kvstore.SetReq{
		Key:   mustDirKey(t, 9, kvstore.KindValue, "ns", "avoid", "03-shadowed-put"),
		Value: []byte("overlay-small"),
		TTL:   time.Hour,
	})
	require.NoError(t, err)
	require.NoError(t, tbl.Delete(ctx, kvstore.DeleteReq{
		Key: mustDirKey(t, 9, kvstore.KindValue, "ns", "avoid", "04-shadowed-del"),
	}))
	tbl.AdvanceCommit(log.last())

	// Expire 01-expired-a and 02-expired-b.
	clk.advance(5 * time.Second)

	// Forward Range with After="00-after", Limit=3:
	// - "00-after" skipped by LowerBound (lowerExclusive=true) -> 0 blob read
	// - "01-expired-a", "02-expired-b" skipped by wantValue -> 0 blob reads
	// - "03-shadowed-put", "04-shadowed-del" shadowed in overlay -> 0 blob reads
	// - "05-live-1", "06-live-2" emitted from engine -> 2 blob reads
	// - "07-probe-limit-plus-1" hits limit=3 in wantValue -> 0 blob read
	beforeReads := e.ValueReads()
	beforeBytes := fs.bytes.Load()
	resp, err := tbl.Range(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "ns",
		Directory: "avoid",
		After:     "00-after",
		Limit:     3,
	})
	require.NoError(t, err)
	require.True(t, resp.HasMore)
	require.Equal(t, "06-live-2", resp.NextCursor)
	require.Len(t, resp.Entries, 3)
	require.Equal(t, "03-shadowed-put", resp.Entries[0].Key.PartName())
	require.Equal(t, []byte("overlay-small"), resp.Entries[0].Value)
	require.Equal(t, "05-live-1", resp.Entries[1].Key.PartName())
	require.Len(t, resp.Entries[1].Value, blobSize)
	require.Equal(t, "06-live-2", resp.Entries[2].Key.PartName())
	require.Len(t, resp.Entries[2].Value, blobSize)

	gotReads := e.ValueReads() - beforeReads
	gotBytes := fs.bytes.Load() - beforeBytes
	require.EqualValues(t, 2, gotReads, "only the 2 emitted engine keys may read blobs")
	// 2 blobs = 2 MiB + small SSTable blocks; reading the 6 skipped blobs would be >8 MiB.
	require.Less(t, gotBytes, int64(3*blobSize), "skipped keys must not read blob files")

	// Also verify MaxBytes probe stops before reading the next 1 MiB blob:
	// With MaxBytes = 1.2 MiB, "03-shadowed-put" (small) + "05-live-1" (1 MiB) fit,
	// and "06-live-2" (1 MiB) exceeds MaxBytes so its blob is NOT read.
	beforeReads = e.ValueReads()
	resp2, err := tbl.Range(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "ns",
		Directory: "avoid",
		After:     "00-after",
		MaxBytes:  blobSize + 200<<10,
	})
	require.NoError(t, err)
	require.True(t, resp2.HasMore)
	require.Equal(t, "05-live-1", resp2.NextCursor)
	require.Len(t, resp2.Entries, 2)
	require.EqualValues(t, 1, e.ValueReads()-beforeReads, "MaxBytes-exceeding probe key must not read blob")

	// Reverse Range with After="08-extra", Limit=2 skips "08-extra" (UpperBound)
	// and skips "05-live-1" (limit+1 probe): reads only "07-probe-limit-plus-1" and "06-live-2".
	beforeReads = e.ValueReads()
	respRev, err := tbl.Range(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "ns",
		Directory: "avoid",
		After:     "08-extra",
		Limit:     2,
		Reverse:   true,
	})
	require.NoError(t, err)
	require.True(t, respRev.HasMore)
	require.Equal(t, "06-live-2", respRev.NextCursor)
	require.Len(t, respRev.Entries, 2)
	require.Equal(t, "07-probe-limit-plus-1", respRev.Entries[0].Key.PartName())
	require.Equal(t, "06-live-2", respRev.Entries[1].Key.PartName())
	require.EqualValues(t, 2, e.ValueReads()-beforeReads, "reverse scan must not read blobs for After or limit+1 probe")
}

func TestPebbleRangeWithWireLimitZeroBlobReads(t *testing.T) {
	ctx := context.Background()
	const valSize = 512 << 10 // 512 KiB -> value-separated into .blob file
	var tenant [32]byte
	tenant[0] = 11

	fs := &readCountFS{FS: vfs.NewMem()}
	opts := Options{
		Dir:   "shard",
		FS:    fs,
		Cache: testCache(t),
	}
	e := mustOpen(t, opts)
	k1 := mustDirKey(t, 11, kvstore.KindValue, "ns", "wire", "a")
	k2 := mustDirKey(t, 11, kvstore.KindValue, "ns", "wire", "b")
	val1 := fillBytes(rand.New(rand.NewPCG(1, 11)), valSize)
	val2 := fillBytes(rand.New(rand.NewPCG(2, 11)), valSize)
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k1, 1, val1), put(k2, 2, val2)}, 1))
	_, err := e.Flush()
	require.NoError(t, err)
	require.NoError(t, e.Close())

	opts.Cache = testCache(t)
	e = mustOpen(t, opts)
	defer func() { require.NoError(t, e.Close()) }()

	tbl, err := kvengine.NewTable(kvengine.TableOptions{
		Engine: e,
		Log:    &rangeTestLog{next: e.AppliedLSN()},
		Clock:  newRangeFakeClock(1000),
	})
	require.NoError(t, err)

	for _, reverse := range []bool{false, true} {
		beforeReads := e.ValueReads()
		beforeBytes := fs.bytes.Load()
		_, err := tbl.RangeWithWireLimit(ctx, kvstore.RangeReq{
			Tenant:    tenant,
			Kind:      kvstore.KindValue,
			Namespace: "ns",
			Directory: "wire",
			Reverse:   reverse,
		}, 64<<10)
		require.ErrorIs(t, err, kvstore.ErrTooLarge, "reverse=%v", reverse)
		require.EqualValues(t, 0, e.ValueReads()-beforeReads, "reverse=%v oversized 1st entry must do 0 value reads", reverse)
		require.Less(t, fs.bytes.Load()-beforeBytes, int64(128<<10), "reverse=%v must not read 512 KiB blob file", reverse)
	}

	// Same request without wire limit (bulk lane) succeeds and reads both blobs.
	beforeReads := e.ValueReads()
	resp, err := tbl.Range(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "ns",
		Directory: "wire",
	})
	require.NoError(t, err)
	require.Len(t, resp.Entries, 2)
	require.Equal(t, val1, resp.Entries[0].Value)
	require.Equal(t, val2, resp.Entries[1].Value)
	require.EqualValues(t, 2, e.ValueReads()-beforeReads)
}

func TestPebbleRangeMaxLengthKeyAndBounds(t *testing.T) {
	ctx := context.Background()
	var tenant [32]byte
	for i := range tenant {
		tenant[i] = byte(0xaa ^ i)
	}

	maxNS := strings.Repeat("n", kvstore.MaxNamespaceLen)
	maxDir := strings.Repeat("d", kvstore.MaxDirectoryLen)
	prefix127 := strings.Repeat("k", kvstore.MaxNameLen-1)
	nameA := prefix127 + "a"
	nameB := prefix127 + "b"
	nameC := prefix127 + "c"
	require.Len(t, maxNS, kvstore.MaxNamespaceLen)
	require.Len(t, maxDir, kvstore.MaxDirectoryLen)
	require.Len(t, nameA, kvstore.MaxNameLen)

	fs := vfs.NewMem()
	opts := Options{Dir: "shard", FS: fs, Cache: testCache(t)}
	e := mustOpen(t, opts)
	clk := newRangeFakeClock(50_000)
	log := &rangeTestLog{}
	tbl, err := kvengine.NewTable(kvengine.TableOptions{Engine: e, Log: log, Clock: clk})
	require.NoError(t, err)

	mkKey := func(name string) kvstore.Key {
		k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, maxNS, maxDir, name)
		require.NoError(t, err)
		return k
	}
	for _, name := range []string{nameA, nameB, nameC} {
		_, err := tbl.Set(ctx, kvstore.SetReq{Key: mkKey(name), Value: []byte("v-" + name[len(name)-1:])})
		require.NoError(t, err)
	}
	require.NoError(t, tbl.Commit(log.last()))
	_, err = e.Flush()
	require.NoError(t, err)
	require.NoError(t, e.Close())

	// Reopen and verify Range with max-length Prefix, Start, End, After bounds,
	// both forward and reverse, KeysOnly true and false, plus ScanMeta.
	opts.Cache = testCache(t)
	e = mustOpen(t, opts)
	defer func() { require.NoError(t, e.Close()) }()
	tbl, err = kvengine.NewTable(kvengine.TableOptions{Engine: e, Log: &rangeTestLog{next: e.AppliedLSN()}, Clock: clk})
	require.NoError(t, err)

	// ScanMeta round-trips max-length keys.
	scanned := scanAll(t, e, 1)
	require.Len(t, scanned, 3)
	for _, name := range []string{nameA, nameB, nameC} {
		require.Contains(t, scanned, mkKey(name))
	}

	// Range with max-length Prefix (127B), Start (128B), End (128B), After (128B).
	for _, keysOnly := range []bool{false, true} {
		// [nameA, nameC) with Prefix=prefix127, After=nameA -> only nameB
		resp, err := tbl.Range(ctx, kvstore.RangeReq{
			Tenant:    tenant,
			Kind:      kvstore.KindValue,
			Namespace: maxNS,
			Directory: maxDir,
			Prefix:    prefix127,
			Start:     nameA,
			End:       nameC,
			After:     nameA,
			KeysOnly:  keysOnly,
		})
		require.NoError(t, err)
		require.False(t, resp.HasMore)
		require.Len(t, resp.Entries, 1)
		require.Equal(t, mkKey(nameB), resp.Entries[0].Key)
		if keysOnly {
			require.Nil(t, resp.Entries[0].Value)
			require.EqualValues(t, 3, resp.Entries[0].Meta.ValueLen)
		} else {
			require.Equal(t, []byte("v-b"), resp.Entries[0].Value)
		}

		// Exact 128B Prefix=nameB -> only nameB (forward & reverse)
		for _, reverse := range []bool{false, true} {
			respExact, err := tbl.Range(ctx, kvstore.RangeReq{
				Tenant:    tenant,
				Kind:      kvstore.KindValue,
				Namespace: maxNS,
				Directory: maxDir,
				Prefix:    nameB,
				KeysOnly:  keysOnly,
				Reverse:   reverse,
			})
			require.NoError(t, err)
			require.Len(t, respExact.Entries, 1)
			require.Equal(t, mkKey(nameB), respExact.Entries[0].Key)
		}

		// Reverse pagination with Limit=1 using 128B NextCursor -> nameC, nameB, nameA
		var got []string
		after := ""
		for range 5 {
			r, err := tbl.Range(ctx, kvstore.RangeReq{
				Tenant:    tenant,
				Kind:      kvstore.KindValue,
				Namespace: maxNS,
				Directory: maxDir,
				After:     after,
				Limit:     1,
				Reverse:   true,
				KeysOnly:  keysOnly,
			})
			require.NoError(t, err)
			for _, ent := range r.Entries {
				got = append(got, ent.Key.PartName())
			}
			if !r.HasMore {
				break
			}
			after = r.NextCursor
		}
		require.Equal(t, []string{nameC, nameB, nameA}, got)
	}
}

func TestPebbleRangeExtendEngineKeyPreservesValueLenKeysOnly(t *testing.T) {
	ctx := context.Background()
	var tenant [32]byte
	tenant[0] = 13

	fs := vfs.NewMem()
	opts := Options{Dir: "shard", FS: fs, Cache: testCache(t)}
	e := mustOpen(t, opts)
	clk := newRangeFakeClock(10_000)
	log := &rangeTestLog{}
	tbl, err := kvengine.NewTable(kvengine.TableOptions{Engine: e, Log: log, Clock: clk})
	require.NoError(t, err)

	valA := bytes.Repeat([]byte("A"), 24<<10) // >16 KiB -> blob separated
	valB := bytes.Repeat([]byte("B"), 32<<10)
	kA := mustDirKey(t, 13, kvstore.KindValue, "ns", "extdir", "a")
	kB := mustDirKey(t, 13, kvstore.KindValue, "ns", "extdir", "b")

	_, err = tbl.Set(ctx, kvstore.SetReq{Key: kA, Value: valA, TTL: 10 * time.Second})
	require.NoError(t, err)
	_, err = tbl.Set(ctx, kvstore.SetReq{Key: kB, Value: valB, TTL: 10 * time.Second})
	require.NoError(t, err)
	require.NoError(t, tbl.Commit(log.last()))
	_, err = e.Flush()
	require.NoError(t, err)

	// Extend kA in overlay (OpSetMeta on an engine-resident key).
	newExp := clk.NowMS() + (2 * time.Hour).Milliseconds()
	require.NoError(t, tbl.Extend(ctx, kA, newExp))
	tbl.AdvanceCommit(log.last())

	checkKeysOnly := func(stage string, tbl *kvengine.Table, e *Engine) {
		t.Helper()
		for _, reverse := range []bool{false, true} {
			beforeReads := e.ValueReads()
			resp, err := tbl.Range(ctx, kvstore.RangeReq{
				Tenant:    tenant,
				Kind:      kvstore.KindValue,
				Namespace: "ns",
				Directory: "extdir",
				KeysOnly:  true,
				Reverse:   reverse,
			})
			require.NoError(t, err, "%s reverse=%v", stage, reverse)
			require.EqualValues(t, 0, e.ValueReads()-beforeReads, "%s reverse=%v keysOnly must read 0 blobs", stage, reverse)
			require.Len(t, resp.Entries, 2)
			byName := map[string]kvstore.Entry{}
			for _, ent := range resp.Entries {
				require.Nil(t, ent.Value)
				byName[ent.Key.PartName()] = ent
			}
			require.EqualValues(t, len(valA), byName["a"].Meta.ValueLen, "%s reverse=%v extended key ValueLen", stage, reverse)
			require.Equal(t, newExp, byName["a"].Meta.ExpiresAtMS)
			require.EqualValues(t, len(valB), byName["b"].Meta.ValueLen, "%s reverse=%v non-extended key ValueLen", stage, reverse)
		}
	}

	// Before committing OpSetMeta (overlay + engine merge).
	checkKeysOnly("overlay-extend", tbl, e)

	// Commit OpSetMeta into Pebble, flush, close, and reopen.
	require.NoError(t, tbl.Commit(log.last()))
	_, err = e.Flush()
	require.NoError(t, err)
	require.NoError(t, e.Close())

	opts.Cache = testCache(t)
	e2 := mustOpen(t, opts)
	defer func() { require.NoError(t, e2.Close()) }()
	tbl2, err := kvengine.NewTable(kvengine.TableOptions{Engine: e2, Log: &rangeTestLog{next: e2.AppliedLSN()}, Clock: clk})
	require.NoError(t, err)

	// After committing OpSetMeta and reopening Pebble.
	checkKeysOnly("reopen-after-extend", tbl2, e2)
}

func TestPebbleSweepAndScanMetaDirectoryKeys(t *testing.T) {
	ctx := context.Background()
	e := memEngine(t, Options{MemTableBytes: 256 << 10})
	clk := newRangeFakeClock(20_000)
	log := &rangeTestLog{}
	tbl, err := kvengine.NewTable(kvengine.TableOptions{Engine: e, Log: log, Clock: clk})
	require.NoError(t, err)

	flatExp := mustKey(t, 1, kvstore.KindValue, "ns", "flat-exp")
	flatLive := mustKey(t, 1, kvstore.KindValue, "ns", "flat-live")
	dirValExp1 := mustDirKey(t, 1, kvstore.KindValue, "ns", "dir:alpha", "exp-1")
	dirValExp2 := mustDirKey(t, 2, kvstore.KindValue, "ns", "dir:beta", "exp-2")
	dirValLive := mustDirKey(t, 1, kvstore.KindValue, "ns", "dir:alpha", "live-1")
	dirListExp := mustDirKey(t, 1, kvstore.KindList, "ns", "dir:alpha", "list-exp")
	dirListLive := mustDirKey(t, 2, kvstore.KindList, "ns", "dir:beta", "list-live")

	_, err = tbl.Set(ctx, kvstore.SetReq{Key: flatExp, Value: []byte("fe"), TTL: 2 * time.Second})
	require.NoError(t, err)
	_, err = tbl.Set(ctx, kvstore.SetReq{Key: flatLive, Value: []byte("fl"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = tbl.Set(ctx, kvstore.SetReq{Key: dirValExp1, Value: []byte("de1"), TTL: 2 * time.Second})
	require.NoError(t, err)
	_, err = tbl.Set(ctx, kvstore.SetReq{Key: dirValExp2, Value: []byte("de2"), TTL: 2 * time.Second})
	require.NoError(t, err)
	_, err = tbl.Set(ctx, kvstore.SetReq{Key: dirValLive, Value: []byte("dl"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = tbl.Push(ctx, kvstore.PushReq{Key: dirListExp, Item: kvstore.Item{ID: "i1", Value: []byte("li1")}, TTL: 2 * time.Second})
	require.NoError(t, err)
	_, err = tbl.Push(ctx, kvstore.PushReq{Key: dirListLive, Item: kvstore.Item{ID: "i2", Value: []byte("li2")}, TTL: time.Hour})
	require.NoError(t, err)

	require.NoError(t, tbl.Commit(log.last()))
	_, err = e.Flush()
	require.NoError(t, err)

	// ScanMeta with SweepStartCursor wrap-around must visit all 7 keys (flat + dir, Value + List).
	for _, seed := range []uint64{0, 1, 777, kvstore.SlotCount / 2, kvstore.SlotCount - 1} {
		seen := make(map[kvstore.Key]int)
		cursor := kvengine.SweepStartCursor(seed)
		for pass := range 2 {
			if pass == 1 {
				cursor = nil
			}
			for {
				next, err := e.ScanMeta(cursor, 2, func(k kvstore.Key, _ kvstore.Meta) bool {
					seen[k]++
					return true
				})
				require.NoError(t, err)
				if next == nil {
					break
				}
				cursor = next
			}
		}
		require.Len(t, seen, 7, "seed=%d must cover all flat and directory keys", seed)
	}

	// Advance clock and Sweep with wrap-around starting from SweepStartCursor.
	clk.advance(5 * time.Second)
	totalDeleted := 0
	cursor := kvengine.SweepStartCursor(9999)
	for pass := range 2 {
		if pass == 1 {
			cursor = nil
		}
		for {
			next, del, err := tbl.Sweep(ctx, cursor, 2)
			require.NoError(t, err)
			totalDeleted += del
			if next == nil {
				break
			}
			cursor = next
		}
	}
	require.NoError(t, tbl.Commit(log.last()))
	require.Equal(t, 4, totalDeleted)

	// Only the 3 live keys remain in Pebble; expired directory list items & ID index are gone.
	remaining := scanAll(t, e, 10)
	require.Len(t, remaining, 3)
	require.Contains(t, remaining, flatLive)
	require.Contains(t, remaining, dirValLive)
	require.Contains(t, remaining, dirListLive)

	_, _, ok, err := e.GetListItemSeq(dirListExp, "i1")
	require.NoError(t, err)
	require.False(t, ok, "expired directory list ID index must be deleted")
	var leftoverItems int
	require.NoError(t, e.ScanListItems(dirListExp, 0, kvstore.NoMaxSeq, func(uint64, string, []byte) bool {
		leftoverItems++
		return true
	}))
	require.Zero(t, leftoverItems, "expired directory list items must be deleted")

	// Live directory list item is intact.
	seq, valLen, ok, err := e.GetListItemSeq(dirListLive, "i2")
	require.NoError(t, err)
	require.True(t, ok)
	require.Positive(t, seq)
	require.EqualValues(t, len("li2"), valLen)
	var liveItems []kvstore.Item
	require.NoError(t, e.ScanListItems(dirListLive, 0, kvstore.NoMaxSeq, func(s uint64, id string, val []byte) bool {
		liveItems = append(liveItems, kvstore.Item{ID: id, Seq: s, Value: bytes.Clone(val)})
		return true
	}))
	require.Equal(t, []kvstore.Item{{ID: "i2", Seq: seq, Value: []byte("li2")}}, liveItems)
}
