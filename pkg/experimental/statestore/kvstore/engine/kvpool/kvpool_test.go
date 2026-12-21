package kvpool

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

// --- Test helpers ---

type fakeClock struct {
	mu    sync.Mutex
	nowMS int64
}

func newFakeClock(nowMS int64) *fakeClock {
	return &fakeClock{nowMS: nowMS}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	ms := c.nowMS
	c.mu.Unlock()
	return time.UnixMilli(ms)
}

func (c *fakeClock) NowMS() int64 {
	c.mu.Lock()
	ms := c.nowMS
	c.mu.Unlock()
	return ms
}

func (c *fakeClock) MonoNow() time.Duration {
	return time.Duration(c.NowMS()) * time.Millisecond
}

func (c *fakeClock) AfterFunc(d time.Duration, fn func()) sys.Timer {
	return time.AfterFunc(d, fn)
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.nowMS += d.Milliseconds()
	c.mu.Unlock()
}

type controllableLog struct {
	mu      sync.Mutex
	nextLSN uint64
	records map[uint64][]byte
}

func newControllableLog(startAfterLSN uint64) *controllableLog {
	return &controllableLog{
		nextLSN: startAfterLSN,
		records: make(map[uint64][]byte),
	}
}

func (l *controllableLog) Stage(payload []byte) (kvengine.Staged, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nextLSN++
	lsn := l.nextLSN
	l.records[lsn] = bytes.Clone(payload)
	return kvengine.Staged{LSN: lsn}, nil
}

func (l *controllableLog) Finish(context.Context, kvengine.Staged) error { return nil }
func (l *controllableLog) WaitCommitted(context.Context, uint64) error   { return nil }
func (l *controllableLog) lastLSN() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.nextLSN
}

func makeTenant(id byte) [32]byte {
	var t [32]byte
	t[0] = id
	t[31] = id
	return t
}

func valueKey(t *testing.T, tenant byte, ns, name string) kvstore.Key {
	t.Helper()
	k, err := kvstore.NewKey(makeTenant(tenant), kvstore.KindValue, ns, name)
	require.NoError(t, err)
	return k
}

func dirKey(t *testing.T, tenant byte, ns, dir, name string) kvstore.Key {
	t.Helper()
	k, err := kvstore.NewDirKey(makeTenant(tenant), kvstore.KindValue, ns, dir, name)
	require.NoError(t, err)
	return k
}

func listKey(t *testing.T, tenant byte, ns, name string) kvstore.Key {
	t.Helper()
	k, err := kvstore.NewKey(makeTenant(tenant), kvstore.KindList, ns, name)
	require.NoError(t, err)
	return k
}

type backendKind int

const (
	backendPebbleMemFS backendKind = iota
	backendPebbleDisk
	backendMemPool
)

type testPoolEnv struct {
	kind     backendKind
	name     string
	pool     *pebblepool.Pool
	memPool  *pebblepool.MemPool
	cache    *pebble.Cache
	crashFS  *vfs.MemFS
	dir      string
	cleanupF func()
}

func newTestPoolEnv(t *testing.T, kind backendKind) *testPoolEnv {
	t.Helper()
	switch kind {
	case backendPebbleMemFS:
		fs := vfs.NewCrashableMem()
		cache := pebble.NewCache(16 << 20)
		p, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:                "/kvpool-test",
			FS:                 fs,
			Class:              pebblepool.ClassKV,
			NumDBs:             1,
			Cache:              cache,
			MemTableBytes:      1 << 20,
			TinyIngestMaxBytes: 4 << 10,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		env := &testPoolEnv{
			kind:    kind,
			name:    "pebble_crashmem",
			pool:    p,
			cache:   cache,
			crashFS: fs,
			dir:     "/kvpool-test",
		}
		env.cleanupF = func() {
			if env.pool != nil {
				_ = env.pool.Close()
				env.pool = nil
			}
			if env.cache != nil {
				env.cache.Unref()
				env.cache = nil
			}
		}
		t.Cleanup(env.cleanupF)
		return env

	case backendPebbleDisk:
		dir := t.TempDir()
		cache := pebble.NewCache(16 << 20)
		p, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:                dir,
			Class:              pebblepool.ClassKV,
			NumDBs:             1,
			Cache:              cache,
			MemTableBytes:      1 << 20,
			TinyIngestMaxBytes: 4 << 10,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		env := &testPoolEnv{
			kind:  kind,
			name:  "pebble_disk",
			pool:  p,
			cache: cache,
			dir:   dir,
		}
		env.cleanupF = func() {
			if env.pool != nil {
				_ = env.pool.Close()
				env.pool = nil
			}
			if env.cache != nil {
				env.cache.Unref()
				env.cache = nil
			}
		}
		t.Cleanup(env.cleanupF)
		return env

	case backendMemPool:
		mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 4<<10, nil)
		require.NoError(t, err)
		env := &testPoolEnv{
			kind:    kind,
			name:    "mempool",
			memPool: mp,
		}
		env.cleanupF = func() {
			if env.memPool != nil {
				_ = env.memPool.Close()
				env.memPool = nil
			}
		}
		t.Cleanup(env.cleanupF)
		return env

	default:
		t.Fatalf("unknown backendKind %d", kind)
		return nil
	}
}

func (e *testPoolEnv) createEngine(t *testing.T, groupID uint32, partID partition.PartitionID, epoch uint64) *Engine {
	t.Helper()
	ctx := context.Background()
	if e.pool != nil {
		h, err := e.pool.CreatePartition(ctx, groupID, partID, epoch)
		require.NoError(t, err)
		eng, err := New(h)
		require.NoError(t, err)
		return eng
	}
	h, err := e.memPool.CreatePartition(ctx, groupID, partID, epoch)
	require.NoError(t, err)
	eng, err := NewMem(h)
	require.NoError(t, err)
	return eng
}

func (e *testPoolEnv) openEngine(t *testing.T, groupID uint32, partID partition.PartitionID) (*Engine, error) {
	t.Helper()
	if e.pool != nil {
		h, err := e.pool.OpenPartition(groupID, partID)
		if err != nil {
			return nil, err
		}
		return New(h)
	}
	h, err := e.memPool.OpenPartition(groupID, partID)
	if err != nil {
		return nil, err
	}
	return NewMem(h)
}

func (e *testPoolEnv) readGroupMeta(t *testing.T, groupID uint32) (pebblepool.GroupMeta, bool) {
	t.Helper()
	if e.pool != nil {
		gm, ok, err := e.pool.DBForGroup(groupID).ReadGroupMeta(groupID)
		require.NoError(t, err)
		return gm, ok
	}
	gm, ok, err := e.memPool.DBForGroup(groupID).ReadGroupMeta(groupID)
	require.NoError(t, err)
	return gm, ok
}

func (e *testPoolEnv) importPartition(
	t *testing.T,
	ctx context.Context,
	groupID uint32,
	partID partition.PartitionID,
	meta pebblepool.PartitionMeta,
	entries []pebblepool.Entry,
) pebblepool.ImportStats {
	t.Helper()
	iter := pebblepool.NewSliceEntryIterator(entries)
	if e.pool != nil {
		st, err := pebblepool.ImportPartition(ctx, e.pool.DBForGroup(groupID), groupID, partID, meta, iter)
		require.NoError(t, err)
		return st
	}
	st, err := pebblepool.ImportMemPartition(ctx, e.memPool.DBForGroup(groupID), groupID, partID, meta, iter)
	require.NoError(t, err)
	return st
}

func (e *testPoolEnv) runReclaimOnce(t *testing.T, ctx context.Context, compact bool) pebblepool.ReclaimStats {
	t.Helper()
	if e.pool != nil {
		st, err := e.pool.RunReclaimOnce(ctx, compact)
		require.NoError(t, err)
		return st
	}
	st, err := e.memPool.RunReclaimOnce(ctx, compact)
	require.NoError(t, err)
	return st
}

func (e *testPoolEnv) pinnedCount(groupID uint32) int64 {
	if e.pool != nil {
		return e.pool.DBForGroup(groupID).PinnedCount()
	}
	return e.memPool.DBForGroup(groupID).PinnedCount()
}

func allBackends() []backendKind {
	return []backendKind{backendPebbleMemFS, backendPebbleDisk, backendMemPool}
}

func crashBackends() []backendKind {
	return []backendKind{backendPebbleMemFS, backendMemPool}
}

// --- Unit tests for logical key/meta codec ---

func TestKeyCodecAndMetaEncoding(t *testing.T) {
	kVal := valueKey(t, 7, "ns1", "alpha")
	kDir := dirKey(t, 7, "ns1", "dirA", "beta")
	kList := listKey(t, 9, "ns2", "events")

	for _, tc := range []kvstore.Key{kVal, kDir, kList} {
		var buf [maxKeyLen]byte
		n := encodeKeyPrefix(buf[:], tc)
		buf[n] = suffixMeta
		got, suf, err := decodeKey(buf[:n+1])
		require.NoError(t, err)
		require.Equal(t, suffixMeta, suf)
		require.Equal(t, tc, got)

		buf[n] = suffixValue
		got, suf, err = decodeKey(buf[:n+1])
		require.NoError(t, err)
		require.Equal(t, suffixValue, suf)
		require.Equal(t, tc, got)
	}

	// SweepStartCursor must decode cleanly as a valid suffixMeta cursor.
	for _, seed := range []uint64{0, 1, 4095, 4096, 123456789, math.MaxUint64} {
		cur := kvengine.SweepStartCursor(seed)
		_, suf, err := decodeKey(cur)
		require.NoError(t, err, "seed=%d", seed)
		require.Equal(t, suffixMeta, suf, "seed=%d", seed)
	}

	// Meta 40B LE encoding roundtrip.
	wantMeta := kvstore.Meta{
		Version:     0x1122334455667788,
		ExpiresAtMS: 1700000000123,
		ValueLen:    65537,
		Count:       42,
		Bytes:       999999,
		LastSeq:     777,
	}
	var mbuf [metaLen]byte
	require.Equal(t, 40, len(mbuf))
	encodeMeta(&mbuf, wantMeta)
	gotMeta, err := decodeMeta(mbuf[:])
	require.NoError(t, err)
	require.Equal(t, wantMeta, gotMeta)

	_, err = decodeMeta(mbuf[:39])
	require.ErrorIs(t, err, errBadMeta)

	// ListID 12B BE encoding roundtrip.
	var lbuf [listIDValLen]byte
	require.Equal(t, 12, len(lbuf))
	encodeListIDValue(&lbuf, 9876543210, 4096)
	seq, vlen, err := decodeListIDValue(lbuf[:])
	require.NoError(t, err)
	require.Equal(t, uint64(9876543210), seq)
	require.Equal(t, uint32(4096), vlen)

	_, _, err = decodeListIDValue(lbuf[:11])
	require.ErrorIs(t, err, errBadListSeq)
}

// --- Full engine contract suite across ClassKV & MemPool ---

func TestEngineContractSuite(t *testing.T) {
	// Constructor nil guards.
	_, err := New(nil)
	require.ErrorIs(t, err, pebblepool.ErrInvalidConfig)
	_, err = NewMem(nil)
	require.ErrorIs(t, err, pebblepool.ErrInvalidConfig)

	for _, kind := range allBackends() {
		env := newTestPoolEnv(t, kind)
		t.Run(env.name, func(t *testing.T) {
			testEngineApplyAndPartitionSeq(t, env)
			testEngineControlMeta(t, env)
			testEngineGetAndMaxBytes(t, env)
			testEngineListAndSnapshots(t, env)
			testEngineRangeSnapshot(t, env)
			testEngineScanMetaAndSweepCursor(t, env)
			testEngineCloseDrainAndIdempotency(t, env)
		})
	}
}

func testEngineApplyAndPartitionSeq(t *testing.T, env *testPoolEnv) {
	const (
		gid = uint32(10)
		pid = partition.PartitionID(101)
	)
	eng := env.createEngine(t, gid, pid, 1)
	defer func() { require.NoError(t, eng.Close()) }()

	require.Equal(t, gid, eng.GroupID())
	require.Equal(t, pid, eng.PartitionID())
	require.Greater(t, eng.Incarnation(), uint64(0))
	require.Equal(t, uint64(0), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(0), eng.AppliedPartitionSeq())

	k1 := valueKey(t, 1, "ns", "k1")
	k2 := valueKey(t, 1, "ns", "k2")

	// Reject non-empty mutation with PartitionSeq == 0.
	err := eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpPut, Key: k1, Meta: kvstore.Meta{Version: 1, ValueLen: 2}, Value: []byte("v1")},
	}, 1, 0)
	require.ErrorIs(t, err, partition.ErrInvalidPartitionSeq)
	require.Equal(t, uint64(0), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(0), eng.AppliedPartitionSeq())

	// Control-record catchup (len(muts) == 0) with PartitionSeq == 0 succeeds.
	require.NoError(t, eng.ApplyWithPartitionSeq(nil, 5, 0))
	require.Equal(t, uint64(5), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(0), eng.AppliedPartitionSeq())
	gm, ok := env.readGroupMeta(t, gid)
	require.True(t, ok)
	require.Equal(t, uint64(5), gm.AppliedGroupLSN)

	// Reject duplicate or lower GroupLSN.
	require.Error(t, eng.ApplyWithPartitionSeq(nil, 5, 0))
	require.Error(t, eng.ApplyWithPartitionSeq(nil, 4, 0))

	// Apply batch 1 at GroupLSN=10, PartitionSeq=1.
	require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpPut, Key: k1, Meta: kvstore.Meta{Version: 1, ValueLen: 2}, Value: []byte("v1")},
	}, 10, 1))
	require.Equal(t, uint64(10), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(1), eng.AppliedPartitionSeq())
	require.Equal(t, uint64(10), eng.Meta().AppliedGroupLSN)
	require.Equal(t, uint64(1), eng.Meta().AppliedPartitionSeq)
	gm, ok = env.readGroupMeta(t, gid)
	require.True(t, ok)
	require.Equal(t, uint64(10), gm.AppliedGroupLSN)

	// Reject non-monotonic PartitionSeq for len(muts) > 0.
	err = eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpPut, Key: k2, Meta: kvstore.Meta{Version: 2, ValueLen: 2}, Value: []byte("v2")},
	}, 11, 1)
	require.ErrorIs(t, err, partition.ErrNonMonotonicSeq)
	require.Equal(t, uint64(10), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(1), eng.AppliedPartitionSeq())

	// Reject regressive PartitionSeq for len(muts) == 0.
	err = eng.ApplyWithPartitionSeq(nil, 11, 0)
	require.ErrorIs(t, err, partition.ErrNonMonotonicSeq)
	require.Equal(t, uint64(10), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(1), eng.AppliedPartitionSeq())

	// Mid-batch error must leave both storage and cached watermarks unchanged.
	err = eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpPut, Key: k2, Meta: kvstore.Meta{Version: 2, ValueLen: 2}, Value: []byte("v2")},
		{Op: kvengine.Op(99), Key: k2},
	}, 12, 2)
	require.Error(t, err)
	require.Equal(t, uint64(10), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(1), eng.AppliedPartitionSeq())
	_, found, gerr := eng.GetMeta(k2)
	require.NoError(t, gerr)
	require.False(t, found)

	// Control catchup preserves PartitionSeq=1 while advancing GroupLSN to 15.
	require.NoError(t, eng.ApplyWithPartitionSeq(nil, 15, 1))
	require.Equal(t, uint64(15), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(1), eng.AppliedPartitionSeq())

	// OpSetMeta + OpDelete via ApplyWithPartitionSeq.
	require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpSetMeta, Key: k1, Meta: kvstore.Meta{Version: 1, ExpiresAtMS: 99999, ValueLen: 2}},
	}, 16, 2))
	m, found, err := eng.GetMeta(k1)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, int64(99999), m.ExpiresAtMS)

	require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpDelete, Key: k1},
	}, 17, 3))
	_, found, err = eng.GetMeta(k1)
	require.NoError(t, err)
	require.False(t, found)

	// Flush & FlushContext.
	flushed, err := eng.Flush()
	require.NoError(t, err)
	require.Equal(t, uint64(17), flushed)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	flushed2, err := eng.FlushContext(canceledCtx)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, uint64(17), flushed2)

	require.NoError(t, eng.BackgroundError())
	_ = eng.HealthStats()
	_ = eng.CompactionStats()
	require.Equal(t, int64(0), env.pinnedCount(gid))
}

func testEngineControlMeta(t *testing.T, env *testPoolEnv) {
	const (
		gid = uint32(11)
		pid = partition.PartitionID(102)
	)
	eng := env.createEngine(t, gid, pid, 2)
	defer func() { require.NoError(t, eng.Close()) }()

	k1 := valueKey(t, 1, "ns", "ctrl")
	require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpPut, Key: k1, Meta: kvstore.Meta{Version: 1, ValueLen: 1}, Value: []byte("x")},
	}, 20, 5))

	// Update ownership epoch without touching groupLSN (groupLSN == 0).
	require.NoError(t, eng.ApplyControlMeta(pebblepool.PartitionMeta{
		OwnershipEpoch: 3,
	}, 0))
	m := eng.Meta()
	require.Equal(t, pebblepool.StateActive, m.State)
	require.Equal(t, uint64(3), m.OwnershipEpoch)
	require.Equal(t, uint64(20), m.AppliedGroupLSN)
	require.Equal(t, uint64(5), m.AppliedPartitionSeq)

	// Atomically freeze and advance groupLSN to 25.
	require.NoError(t, eng.ApplyControlMeta(pebblepool.PartitionMeta{
		State:       pebblepool.StateFrozen,
		FrozenAtSeq: 5,
		FrozenEpoch: 3,
	}, 25))
	m = eng.Meta()
	require.Equal(t, pebblepool.StateFrozen, m.State)
	require.Equal(t, uint64(5), m.FrozenAtSeq)
	require.Equal(t, uint64(3), m.FrozenEpoch)
	require.Equal(t, uint64(25), m.AppliedGroupLSN)
	require.Equal(t, uint64(5), m.AppliedPartitionSeq)
	require.Equal(t, uint64(25), eng.AppliedLSN())
	gm, ok := env.readGroupMeta(t, gid)
	require.True(t, ok)
	require.Equal(t, uint64(25), gm.AppliedGroupLSN)

	// Reject regressive groupLSN or PartitionSeq or StateDeleted.
	require.Error(t, eng.ApplyControlMeta(pebblepool.PartitionMeta{}, 24))
	require.ErrorIs(t, eng.ApplyControlMeta(pebblepool.PartitionMeta{AppliedPartitionSeq: 4}, 0), partition.ErrNonMonotonicSeq)
	require.ErrorIs(t, eng.ApplyControlMeta(pebblepool.PartitionMeta{State: pebblepool.StateDeleted}, 0), pebblepool.ErrInvalidMeta)
}

func testEngineGetAndMaxBytes(t *testing.T, env *testPoolEnv) {
	const (
		gid = uint32(12)
		pid = partition.PartitionID(103)
	)
	eng := env.createEngine(t, gid, pid, 1)
	defer func() { require.NoError(t, eng.Close()) }()

	kBig := valueKey(t, 1, "ns", "big")
	kEmpty := valueKey(t, 1, "ns", "empty")
	kMiss := valueKey(t, 1, "ns", "missing")
	payload := bytes.Repeat([]byte("A"), 20<<10) // >= 16 KiB triggers Pebble value separation

	require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpPut, Key: kBig, Meta: kvstore.Meta{Version: 1, ValueLen: uint32(len(payload))}, Value: payload},
		{Op: kvengine.OpPut, Key: kEmpty, Meta: kvstore.Meta{Version: 2, ValueLen: 0}, Value: nil},
	}, 1, 1))
	_, err := eng.Flush()
	require.NoError(t, err)

	// Missing key.
	_, pin, ok, err := eng.Get(kMiss)
	require.NoError(t, err)
	require.False(t, ok)
	pin.Release()

	// Oversized check MUST NOT read suffixValue blob.
	readsBefore := eng.ValueReads()
	meta, pin, ok, err := eng.GetWithMaxBytes(kBig, 1024)
	require.ErrorIs(t, err, kvstore.ErrTooLarge)
	require.True(t, ok)
	require.Equal(t, uint32(len(payload)), meta.ValueLen)
	require.Nil(t, pin.Bytes)
	require.Equal(t, readsBefore, eng.ValueReads(), "GetWithMaxBytes must not read value blob when ValueLen > maxValBytes")

	// maxValBytes == 0 rejects non-empty value without reading blob.
	meta, _, ok, err = eng.GetWithMaxBytes(kBig, 0)
	require.ErrorIs(t, err, kvstore.ErrTooLarge)
	require.True(t, ok)
	require.Equal(t, readsBefore, eng.ValueReads())

	// maxValBytes == 0 succeeds for 0-byte value.
	meta, pin, ok, err = eng.GetWithMaxBytes(kEmpty, 0)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint32(0), meta.ValueLen)
	require.Empty(t, pin.Bytes)
	require.Equal(t, 0, cap(pin.Bytes))
	pin.Release()
	// Double release must be safe.
	pin.Release()

	// Exact fit succeeds and returns 3-index bounded slice.
	meta, pin, ok, err = eng.GetWithMaxBytes(kBig, len(payload))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, payload, pin.Bytes)
	require.Equal(t, len(pin.Bytes), cap(pin.Bytes), "returned Pinned slice must be 3-index bounded")
	pin.Release()

	require.Equal(t, int64(0), env.pinnedCount(gid))
}

func testEngineListAndSnapshots(t *testing.T, env *testPoolEnv) {
	const (
		gid = uint32(13)
		pid = partition.PartitionID(104)
	)
	eng := env.createEngine(t, gid, pid, 1)
	defer func() { require.NoError(t, eng.Close()) }()

	kList := listKey(t, 2, "ns", "items")
	kNeighbor := listKey(t, 2, "ns", "items2")

	var m1, m2, m3, mNeighbor kvengine.Mutation
	m1 = kvengine.Mutation{Op: kvengine.OpPutListItem, Key: kList, ItemSeq: 1, Value: []byte("one")}
	m1.SetItemID("id1")
	m2 = kvengine.Mutation{Op: kvengine.OpPutListItem, Key: kList, ItemSeq: 2, Value: []byte("two")}
	m2.SetItemID("id2")
	m3 = kvengine.Mutation{Op: kvengine.OpPutListItem, Key: kList, ItemSeq: 3, Value: []byte("three")}
	mNeighbor = kvengine.Mutation{Op: kvengine.OpPutListItem, Key: kNeighbor, ItemSeq: 1, Value: []byte("keep")}
	mNeighbor.SetItemID("keep1")

	require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpSetMeta, Key: kList, Meta: kvstore.Meta{Version: 1, Count: 3, Bytes: 11, LastSeq: 3}},
		m1, m2, m3,
		{Op: kvengine.OpSetMeta, Key: kNeighbor, Meta: kvstore.Meta{Version: 2, Count: 1, Bytes: 4, LastSeq: 1}},
		mNeighbor,
	}, 1, 1))

	// GetListItemSeq lookups.
	seq, vlen, ok, err := eng.GetListItemSeq(kList, "id2")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(2), seq)
	require.Equal(t, uint32(3), vlen)

	_, _, ok, err = eng.GetListItemSeq(kList, "missing")
	require.NoError(t, err)
	require.False(t, ok)

	_, _, ok, err = eng.GetListItemSeq(kList, string(bytes.Repeat([]byte("x"), kvstore.MaxItemIDLen+5)))
	require.NoError(t, err)
	require.False(t, ok)

	// Open ListSnapshot BEFORE modifying list.
	snap, err := eng.NewListSnapshot(kList)
	require.NoError(t, err)
	require.Equal(t, int64(1), env.pinnedCount(gid))

	// Remove item 2 and add item 4 after snapshot cut.
	del2 := kvengine.Mutation{Op: kvengine.OpDeleteListItem, Key: kList, ItemSeq: 2}
	del2.SetItemID("id2")
	add4 := kvengine.Mutation{Op: kvengine.OpPutListItem, Key: kList, ItemSeq: 4, Value: []byte("four")}
	add4.SetItemID("id4")
	require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpSetMeta, Key: kList, Meta: kvstore.Meta{Version: 3, Count: 3, Bytes: 12, LastSeq: 4}},
		del2, add4,
	}, 2, 2))

	// Snapshot must still see [1, 2, 3].
	var snapSeqs []uint64
	require.NoError(t, snap.ScanListItems(kList, 1, kvstore.NoMaxSeq, func(seq uint64, itemID string, val []byte) bool {
		require.Equal(t, len(val), cap(val))
		snapSeqs = append(snapSeqs, seq)
		return true
	}))
	require.Equal(t, []uint64{1, 2, 3}, snapSeqs)
	require.NoError(t, snap.Close())
	require.NoError(t, snap.Close()) // idempotent
	require.ErrorIs(t, snap.ScanListItems(kList, 1, 10, func(uint64, string, []byte) bool { return true }), pebblepool.ErrClosed)

	// Live ScanListWithMeta sees [1, 3, 4] and supports checkMeta rejection.
	meta, found, err := eng.ScanListWithMeta(kList, 1, kvstore.NoMaxSeq, func(m kvstore.Meta) bool {
		return false
	}, func(uint64, string, []byte) bool {
		t.Fatal("fn must not be called when checkMeta returns false")
		return false
	})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint64(4), meta.LastSeq)

	var liveSeqs []uint64
	meta, found, err = eng.ScanListWithMeta(kList, 2, 4, nil, func(seq uint64, itemID string, val []byte) bool {
		liveSeqs = append(liveSeqs, seq)
		return true
	})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []uint64{3, 4}, liveSeqs)

	// OpDeleteListItems deletes strictly kList's items/IDs without touching kList's meta or kNeighbor!
	require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpDeleteListItems, Key: kList},
	}, 3, 3))
	_, found, err = eng.GetMeta(kList)
	require.NoError(t, err)
	require.True(t, found, "OpDeleteListItems must not delete list header meta")
	_, _, ok, err = eng.GetListItemSeq(kList, "id1")
	require.NoError(t, err)
	require.False(t, ok)

	var remaining []uint64
	require.NoError(t, eng.ScanListItems(kList, 1, kvstore.NoMaxSeq, func(seq uint64, _ string, _ []byte) bool {
		remaining = append(remaining, seq)
		return true
	}))
	require.Empty(t, remaining)

	// kNeighbor must remain untouched.
	var neighborSeqs []uint64
	require.NoError(t, eng.ScanListItems(kNeighbor, 1, kvstore.NoMaxSeq, func(seq uint64, _ string, _ []byte) bool {
		neighborSeqs = append(neighborSeqs, seq)
		return true
	}))
	require.Equal(t, []uint64{1}, neighborSeqs)
	require.Equal(t, int64(0), env.pinnedCount(gid))
}

func testEngineRangeSnapshot(t *testing.T, env *testPoolEnv) {
	const (
		gid = uint32(14)
		pid = partition.PartitionID(105)
	)
	eng := env.createEngine(t, gid, pid, 1)
	defer func() { require.NoError(t, eng.Close()) }()

	names := []string{"a", "ab", "b", "c", "d"}
	muts := make([]kvengine.Mutation, 0, len(names)+2)
	for i, name := range names {
		val := []byte("val-" + name)
		muts = append(muts, kvengine.Mutation{
			Op:    kvengine.OpPut,
			Key:   dirKey(t, 3, "ns", "dir1", name),
			Meta:  kvstore.Meta{Version: uint64(i + 1), ValueLen: uint32(len(val))},
			Value: val,
		})
	}
	// Adjacent directory and flat key that must never appear in dir1 scans.
	muts = append(muts,
		kvengine.Mutation{Op: kvengine.OpPut, Key: dirKey(t, 3, "ns", "dir2", "a"), Meta: kvstore.Meta{Version: 10, ValueLen: 2}, Value: []byte("d2")},
		kvengine.Mutation{Op: kvengine.OpPut, Key: valueKey(t, 3, "ns", "a"), Meta: kvstore.Meta{Version: 11, ValueLen: 4}, Value: []byte("flat")},
	)
	require.NoError(t, eng.ApplyWithPartitionSeq(muts, 1, 1))

	snap, err := eng.NewRangeSnapshot()
	require.NoError(t, err)
	defer func() { require.NoError(t, snap.Close()) }()

	dirRef := dirKey(t, 3, "ns", "dir1", "a")

	// Forward inclusive [a, d).
	var got []string
	require.NoError(t, snap.ScanRange(dirRef, "a", "d", false, false, false, nil, func(name string, m kvstore.Meta, val []byte) bool {
		require.Equal(t, "val-"+name, string(val))
		require.Equal(t, len(val), cap(val))
		got = append(got, name)
		return true
	}))
	require.Equal(t, []string{"a", "ab", "b", "c"}, got)

	// Forward lowerExclusive (a, "") must include "ab"!
	got = got[:0]
	require.NoError(t, snap.ScanRange(dirRef, "a", "", true, false, false, nil, func(name string, m kvstore.Meta, val []byte) bool {
		require.Equal(t, "val-"+name, string(val))
		got = append(got, name)
		return true
	}))
	require.Equal(t, []string{"ab", "b", "c", "d"}, got)

	// Reverse full directory with wantValue skipping "b" and "d" (no value read for skipped keys).
	readsBefore := eng.ValueReads()
	got = got[:0]
	require.NoError(t, snap.ScanRange(dirRef, "", "", false, false, true, func(name string, _ kvstore.Meta) bool {
		return name != "b" && name != "d"
	}, func(name string, _ kvstore.Meta, val []byte) bool {
		if name == "b" || name == "d" {
			require.Nil(t, val)
		} else {
			require.Equal(t, "val-"+name, string(val))
		}
		got = append(got, name)
		return true
	}))
	require.Equal(t, []string{"d", "c", "b", "ab", "a"}, got)
	require.Equal(t, int64(3), eng.ValueReads()-readsBefore, "reverse wantValue must skip value reads for rejected keys")

	// KeysOnly forward and reverse must perform ZERO value reads.
	readsBefore = eng.ValueReads()
	got = got[:0]
	require.NoError(t, snap.ScanRange(dirRef, "", "", false, true, false, nil, func(name string, _ kvstore.Meta, val []byte) bool {
		require.Nil(t, val)
		got = append(got, name)
		return true
	}))
	require.Equal(t, names, got)
	got = got[:0]
	require.NoError(t, snap.ScanRange(dirRef, "", "", false, true, true, nil, func(name string, _ kvstore.Meta, val []byte) bool {
		require.Nil(t, val)
		got = append(got, name)
		return true
	}))
	require.Equal(t, []string{"d", "c", "b", "ab", "a"}, got)
	require.Equal(t, readsBefore, eng.ValueReads(), "keysOnly scans must not read value records")

	require.NoError(t, snap.Close())
	require.ErrorIs(t, snap.ScanRange(dirRef, "", "", false, true, false, nil, func(string, kvstore.Meta, []byte) bool { return true }), pebblepool.ErrClosed)
	require.Equal(t, int64(0), env.pinnedCount(gid))
}

func testEngineScanMetaAndSweepCursor(t *testing.T, env *testPoolEnv) {
	const (
		gid = uint32(15)
		pid = partition.PartitionID(106)
	)
	eng := env.createEngine(t, gid, pid, 1)
	defer func() { require.NoError(t, eng.Close()) }()

	wantKeys := make(map[kvstore.Key]uint64)
	var muts []kvengine.Mutation
	for i := 0; i < 20; i++ {
		k := valueKey(t, byte(i+1), "ns", fmt.Sprintf("k%02d", i))
		ver := uint64(i + 1)
		wantKeys[k] = ver
		muts = append(muts, kvengine.Mutation{
			Op:    kvengine.OpPut,
			Key:   k,
			Meta:  kvstore.Meta{Version: ver, ValueLen: 1},
			Value: []byte("v"),
		})
	}
	// Include a list with items to ensure ScanMeta skips list items/IDs cleanly.
	kl := listKey(t, 50, "ns", "lst")
	wantKeys[kl] = 100
	li := kvengine.Mutation{Op: kvengine.OpPutListItem, Key: kl, ItemSeq: 1, Value: []byte("x")}
	li.SetItemID("item1")
	muts = append(muts,
		kvengine.Mutation{Op: kvengine.OpSetMeta, Key: kl, Meta: kvstore.Meta{Version: 100, Count: 1, Bytes: 1, LastSeq: 1}},
		li,
	)
	require.NoError(t, eng.ApplyWithPartitionSeq(muts, 1, 1))

	// Invalid limit and invalid cursor rejected.
	_, err := eng.ScanMeta(nil, 0, func(kvstore.Key, kvstore.Meta) bool { return true })
	require.Error(t, err)
	_, err = eng.ScanMeta([]byte("bad"), 10, func(kvstore.Key, kvstore.Meta) bool { return true })
	require.Error(t, err)

	// Paginated full scan with limit=3.
	seen := make(map[kvstore.Key]uint64)
	var cur []byte
	for {
		next, serr := eng.ScanMeta(cur, 3, func(k kvstore.Key, m kvstore.Meta) bool {
			seen[k] = m.Version
			return true
		})
		require.NoError(t, serr)
		if next == nil {
			break
		}
		require.Equal(t, len(next), cap(next))
		cur = next
	}
	require.Equal(t, wantKeys, seen)

	// Start from SweepStartCursor(seed) and wrap around to cover all keys.
	seenWrap := make(map[kvstore.Key]uint64)
	cur = kvengine.SweepStartCursor(12345)
	wrapped := false
	for {
		next, serr := eng.ScanMeta(cur, 5, func(k kvstore.Key, m kvstore.Meta) bool {
			seenWrap[k] = m.Version
			return true
		})
		require.NoError(t, serr)
		if next == nil {
			if wrapped {
				break
			}
			wrapped = true
			cur = nil
			continue
		}
		cur = next
	}
	require.Equal(t, wantKeys, seenWrap)
	require.Equal(t, int64(0), env.pinnedCount(gid))
}

func testEngineCloseDrainAndIdempotency(t *testing.T, env *testPoolEnv) {
	const (
		gid = uint32(16)
		pid = partition.PartitionID(107)
	)
	eng := env.createEngine(t, gid, pid, 1)
	k1 := valueKey(t, 1, "ns", "drain")
	require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpPut, Key: k1, Meta: kvstore.Meta{Version: 1, ValueLen: 2}, Value: []byte("ok")},
	}, 1, 1))

	// Hold a RangeSnapshot open while calling Close() in a goroutine; Close()
	// must block until the snapshot closes.
	snap, err := eng.NewRangeSnapshot()
	require.NoError(t, err)

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- eng.Close()
	}()

	select {
	case err := <-closeDone:
		t.Fatalf("Close returned prematurely while snapshot was open: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	require.NoError(t, snap.Close())
	require.NoError(t, <-closeDone)

	// Close is idempotent.
	require.NoError(t, eng.Close())

	// Post-close calls return ErrClosed.
	require.ErrorIs(t, eng.Apply(nil, 2), pebblepool.ErrClosed)
	_, _, err = eng.GetMeta(k1)
	require.ErrorIs(t, err, pebblepool.ErrClosed)
	_, _, _, err = eng.Get(k1)
	require.ErrorIs(t, err, pebblepool.ErrClosed)
	_, err = eng.NewListSnapshot(k1)
	require.ErrorIs(t, err, pebblepool.ErrClosed)
	_, err = eng.NewRangeSnapshot()
	require.ErrorIs(t, err, pebblepool.ErrClosed)
	_, err = eng.Flush()
	require.ErrorIs(t, err, pebblepool.ErrClosed)

	// Close must NOT have hidden or deleted partition data; reopen succeeds.
	reopened, err := env.openEngine(t, gid, pid)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Close()) }()
	m, found, err := reopened.GetMeta(k1)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint64(1), m.Version)
	require.Equal(t, int64(0), env.pinnedCount(gid))
}

// --- Adversarial review regression tests ---

func TestRegression_WrongWorkloadClassRejected(t *testing.T) {
	ctx := context.Background()

	// Pebble ClassQueue pool rejected by New().
	cache := pebble.NewCache(8 << 20)
	defer cache.Unref()
	qPool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:                "/qpool",
		FS:                 vfs.NewCrashableMem(),
		Class:              pebblepool.ClassQueue,
		NumDBs:             1,
		Cache:              cache,
		MemTableBytes:      1 << 20,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, qPool.Close()) }()
	qh, err := qPool.CreatePartition(ctx, 1, 1, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, qh.Close()) }()
	_, err = New(qh)
	require.ErrorIs(t, err, pebblepool.ErrInvalidConfig)

	// MemPool ClassQueue rejected by NewMem().
	qMem, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, qMem.Close()) }()
	qmh, err := qMem.CreatePartition(ctx, 1, 1, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, qmh.Close()) }()
	_, err = NewMem(qmh)
	require.ErrorIs(t, err, pebblepool.ErrInvalidConfig)
}

func TestRegression_SameGroupWatermarkMonotonicAndControlMeta(t *testing.T) {
	for _, kind := range allBackends() {
		env := newTestPoolEnv(t, kind)
		t.Run(env.name, func(t *testing.T) {
			const gid = uint32(99)
			e1 := env.createEngine(t, gid, 1, 2)
			e2 := env.createEngine(t, gid, 2, 2)
			defer func() {
				require.NoError(t, e1.Close())
				require.NoError(t, e2.Close())
			}()

			k1 := valueKey(t, 1, "ns", "k1")
			k2 := valueKey(t, 1, "ns", "k2")

			// P2 advances [0x00][gid] to 20.
			require.NoError(t, e2.ApplyWithPartitionSeq([]kvengine.Mutation{
				{Op: kvengine.OpPut, Key: k2, Meta: kvstore.Meta{Version: 1, ValueLen: 2}, Value: []byte("p2")},
			}, 20, 1))
			gm, ok := env.readGroupMeta(t, gid)
			require.True(t, ok)
			require.Equal(t, uint64(20), gm.AppliedGroupLSN)

			// P1 applies at lower LSN=10: [0x01][gid][1] gets 10, [0x00][gid] MUST NOT regress!
			require.NoError(t, e1.ApplyWithPartitionSeq([]kvengine.Mutation{
				{Op: kvengine.OpPut, Key: k1, Meta: kvstore.Meta{Version: 1, ValueLen: 2}, Value: []byte("p1")},
			}, 10, 1))
			require.Equal(t, uint64(10), e1.AppliedLSN())
			gm, ok = env.readGroupMeta(t, gid)
			require.True(t, ok)
			require.Equal(t, uint64(20), gm.AppliedGroupLSN, "[0x00][groupID] must never regress below 20")

			// P1 ApplyControlMeta at groupLSN=10 (equal to P1's curLSN, below group 20)
			// must not regress [0x00][gid].
			require.NoError(t, e1.ApplyControlMeta(pebblepool.PartitionMeta{
				State:       pebblepool.StateFrozen,
				FrozenAtSeq: 1,
				FrozenEpoch: 2,
			}, 10))
			gm, ok = env.readGroupMeta(t, gid)
			require.True(t, ok)
			require.Equal(t, uint64(20), gm.AppliedGroupLSN)

			// Subsequent control update while frozen MUST preserve FrozenAtSeq and FrozenEpoch!
			require.NoError(t, e1.ApplyControlMeta(pebblepool.PartitionMeta{
				OwnershipEpoch: 3,
			}, 25))
			m1 := e1.Meta()
			require.Equal(t, pebblepool.StateFrozen, m1.State)
			require.Equal(t, uint64(1), m1.FrozenAtSeq, "FrozenAtSeq must be preserved across updates while frozen")
			require.Equal(t, uint64(2), m1.FrozenEpoch, "FrozenEpoch must be preserved across updates while frozen")
			require.Equal(t, uint64(3), m1.OwnershipEpoch)
			require.Equal(t, uint64(25), m1.AppliedGroupLSN)
			gm, ok = env.readGroupMeta(t, gid)
			require.True(t, ok)
			require.Equal(t, uint64(25), gm.AppliedGroupLSN)

			// OwnershipEpoch regression must be rejected.
			require.ErrorIs(t, e1.ApplyControlMeta(pebblepool.PartitionMeta{
				OwnershipEpoch: 2,
			}, 0), pebblepool.ErrInvalidMeta)

			// groupLSN == 0 with divergent meta.AppliedGroupLSN must be rejected.
			require.ErrorIs(t, e1.ApplyControlMeta(pebblepool.PartitionMeta{
				AppliedGroupLSN: 50,
			}, 0), pebblepool.ErrInvalidMeta)
			require.Equal(t, uint64(25), e1.AppliedLSN())

			// Unfreezing (StateActive) clears FrozenAtSeq / FrozenEpoch when zero.
			require.NoError(t, e1.ApplyControlMeta(pebblepool.PartitionMeta{
				State: pebblepool.StateActive,
			}, 0))
			m1 = e1.Meta()
			require.Equal(t, pebblepool.StateActive, m1.State)
			require.Equal(t, uint64(0), m1.FrozenAtSeq)
			require.Equal(t, uint64(0), m1.FrozenEpoch)

			// Concurrent sibling Apply in the same group never regresses [0x00][gid].
			var wg sync.WaitGroup
			wg.Go(func() {
				for i := uint64(1); i <= 20; i++ {
					_ = e1.ApplyWithPartitionSeq(nil, 25+i*2, 1)
				}
			})
			wg.Go(func() {
				for i := uint64(1); i <= 20; i++ {
					_ = e2.ApplyWithPartitionSeq(nil, 25+i*2+1, 1)
				}
			})
			wg.Wait()
			gm, ok = env.readGroupMeta(t, gid)
			require.True(t, ok)
			require.Equal(t, uint64(25+20*2+1), gm.AppliedGroupLSN)
		})
	}
}

func TestRegression_ConcurrentCloseAndSnapshotRaces(t *testing.T) {
	for _, kind := range crashBackends() {
		env := newTestPoolEnv(t, kind)
		t.Run(env.name, func(t *testing.T) {
			const (
				gid = uint32(71)
				pid = partition.PartitionID(701)
			)
			eng := env.createEngine(t, gid, pid, 1)

			kDir := dirKey(t, 1, "ns", "d", "a")
			kList := listKey(t, 1, "ns", "l")
			li := kvengine.Mutation{Op: kvengine.OpPutListItem, Key: kList, ItemSeq: 1, Value: []byte("v1")}
			li.SetItemID("id1")
			require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
				{Op: kvengine.OpPut, Key: kDir, Meta: kvstore.Meta{Version: 1, ValueLen: 2}, Value: []byte("ok")},
				{Op: kvengine.OpSetMeta, Key: kList, Meta: kvstore.Meta{Version: 2, Count: 1, Bytes: 2, LastSeq: 1}},
				li,
			}, 1, 1))

			// 1. Concurrent RangeSnapshot.ScanRange vs RangeSnapshot.Close under -race.
			for iter := 0; iter < 15; iter++ {
				rsnap, err := eng.NewRangeSnapshot()
				require.NoError(t, err)
				var rwg sync.WaitGroup
				rwg.Go(func() {
					_ = rsnap.ScanRange(kDir, "", "", false, false, false, nil, func(string, kvstore.Meta, []byte) bool {
						return true
					})
				})
				rwg.Go(func() {
					_ = rsnap.Close()
				})
				rwg.Wait()
				require.NoError(t, rsnap.Close())
			}

			// 2. Concurrent ListSnapshot.ScanListItems vs ListSnapshot.Close under -race.
			for iter := 0; iter < 15; iter++ {
				lsnap, err := eng.NewListSnapshot(kList)
				require.NoError(t, err)
				var lwg sync.WaitGroup
				lwg.Go(func() {
					_ = lsnap.ScanListItems(kList, 1, kvstore.NoMaxSeq, func(uint64, string, []byte) bool {
						return true
					})
				})
				lwg.Go(func() {
					_ = lsnap.Close()
				})
				lwg.Wait()
				require.NoError(t, lsnap.Close())
			}

			// 3. Concurrent Engine.Close() callers MUST BOTH block until snapshot drains!
			holdSnap, err := eng.NewRangeSnapshot()
			require.NoError(t, err)
			c1 := make(chan error, 1)
			c2 := make(chan error, 1)
			go func() { c1 <- eng.Close() }()
			time.Sleep(15 * time.Millisecond)
			go func() { c2 <- eng.Close() }()

			select {
			case err := <-c1:
				t.Fatalf("first Close returned early: %v", err)
			case err := <-c2:
				t.Fatalf("second Close returned early before drain completed: %v", err)
			case <-time.After(30 * time.Millisecond):
			}

			require.NoError(t, holdSnap.Close())
			require.NoError(t, <-c1)
			require.NoError(t, <-c2)
			require.Equal(t, int64(0), env.pinnedCount(gid))
		})
	}
}

type panicInjectBackend struct {
	partitionBackend
	panicNewSnapshot bool
	panicIterClose   bool
}

type panicCloseIter struct {
	poolIter
}

func (p *panicCloseIter) Close() error {
	_ = p.poolIter.Close()
	panic("injected iter.Close panic")
}

func (p *panicInjectBackend) NewSnapshot() (poolSnapshot, error) {
	if p.panicNewSnapshot {
		panic("injected NewSnapshot panic")
	}
	return p.partitionBackend.NewSnapshot()
}

func (p *panicInjectBackend) NewIter(lowerLogical, upperLogical []byte) (poolIter, error) {
	it, err := p.partitionBackend.NewIter(lowerLogical, upperLogical)
	if err != nil {
		return nil, err
	}
	if p.panicIterClose {
		return &panicCloseIter{poolIter: it}, nil
	}
	return it, nil
}

func TestRegression_PanicSafetyNoSnapWGOrPinLeak(t *testing.T) {
	ctx := context.Background()
	env := newTestPoolEnv(t, backendPebbleMemFS)
	const (
		gid = uint32(72)
		pid = partition.PartitionID(702)
	)
	h, err := env.pool.CreatePartition(ctx, gid, pid, 1)
	require.NoError(t, err)

	pb := &panicInjectBackend{partitionBackend: &pebbleBackend{h: h}}
	eng, err := newEngine(pb)
	require.NoError(t, err)

	kDir := dirKey(t, 1, "ns", "d", "a")
	kList := listKey(t, 1, "ns", "l")
	li := kvengine.Mutation{Op: kvengine.OpPutListItem, Key: kList, ItemSeq: 1, Value: []byte("v1")}
	li.SetItemID("id1")
	require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpPut, Key: kDir, Meta: kvstore.Meta{Version: 1, ValueLen: 2}, Value: []byte("ok")},
		{Op: kvengine.OpSetMeta, Key: kList, Meta: kvstore.Meta{Version: 2, Count: 1, Bytes: 2, LastSeq: 1}},
		li,
	}, 1, 1))

	// 1. User callback panics must unwind cleanly without leaking snapWG or pins.
	require.Panics(t, func() {
		_, _ = eng.ScanMeta(nil, 10, func(kvstore.Key, kvstore.Meta) bool { panic("scanMeta panic") })
	})
	require.Panics(t, func() {
		_ = eng.ScanListItems(kList, 1, 10, func(uint64, string, []byte) bool { panic("scanList panic") })
	})
	require.Panics(t, func() {
		_, _, _ = eng.ScanListWithMeta(kList, 1, 10, func(kvstore.Meta) bool { panic("checkMeta panic") }, nil)
	})
	require.Panics(t, func() {
		_, _ = eng.ExportSnapshot(ctx, func([]byte, []byte) error { panic("export panic") })
	})
	rsnap, err := eng.NewRangeSnapshot()
	require.NoError(t, err)
	require.Panics(t, func() {
		_ = rsnap.ScanRange(kDir, "", "", false, false, false, nil, func(string, kvstore.Meta, []byte) bool {
			panic("scanRange panic")
		})
	})
	require.NoError(t, rsnap.Close())

	// 2. Backend panics in NewSnapshot() and iter.Close() must not leak snapWG.
	pb.panicNewSnapshot = true
	require.Panics(t, func() { _, _ = eng.NewListSnapshot(kList) })
	require.Panics(t, func() { _, _ = eng.NewRangeSnapshot() })
	pb.panicNewSnapshot = false

	pb.panicIterClose = true
	require.Panics(t, func() { _, _, _, _ = eng.GetWithMaxBytes(kDir, 1) })
	pb.panicIterClose = false

	// Engine.Close() must complete immediately (no leaked snapWG) with 0 DB pins!
	closeDone := make(chan error, 1)
	go func() { closeDone <- eng.Close() }()
	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Engine.Close deadlocked after recovered panics (snapWG leaked)")
	}
	require.Equal(t, int64(0), env.pinnedCount(gid))
}

// --- Full kvengine.Table integration tests with UsePartitionEnvelope: true ---

func TestTableIntegration_UsePartitionEnvelope(t *testing.T) {
	ctx := context.Background()
	for _, kind := range allBackends() {
		env := newTestPoolEnv(t, kind)
		t.Run(env.name, func(t *testing.T) {
			const (
				gid = uint32(1)
				pid = partition.PartitionID(201)
			)
			eng := env.createEngine(t, gid, pid, 1)
			defer func() { require.NoError(t, eng.Close()) }()

			clk := newFakeClock(100_000)
			log := newControllableLog(0)
			tbl, err := kvengine.NewTable(kvengine.TableOptions{
				Engine:               eng,
				Log:                  log,
				Clock:                clk,
				PartitionID:          pid,
				OwnershipEpoch:       1,
				UsePartitionEnvelope: true,
			})
			require.NoError(t, err)

			// 1. Set, Get, GetViewWithMaxBytes, Extend, CAS, Delete.
			k1 := valueKey(t, 1, "app", "k1")
			m1, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("hello-world")})
			require.NoError(t, err)
			require.Equal(t, uint64(1), m1.Version)

			// CAS conflict & CAS success.
			badVer := m1.Version + 99
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("bad"), Expected: &badVer})
			require.ErrorIs(t, err, kvstore.ErrConflict)

			wantVer := m1.Version
			m2, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("updated-val"), Expected: &wantVer, TTL: time.Second})
			require.NoError(t, err)
			require.Greater(t, m2.Version, m1.Version)

			require.NoError(t, tbl.Commit(log.lastLSN()))

			gotMeta, gotVal, err := tbl.Get(ctx, k1, nil)
			require.NoError(t, err)
			require.Equal(t, "updated-val", string(gotVal))
			require.Equal(t, m2.Version, gotMeta.Version)

			// GetViewWithMaxBytes rejects oversized committed value without reading blob.
			readsBefore := eng.ValueReads()
			err = tbl.GetViewWithMaxBytes(ctx, k1, 4, func(kvstore.Meta, []byte) error {
				t.Fatal("callback must not run on ErrTooLarge")
				return nil
			})
			require.ErrorIs(t, err, kvstore.ErrTooLarge)
			require.Equal(t, readsBefore, eng.ValueReads())

			// Extend + Delete.
			require.NoError(t, tbl.Extend(ctx, k1, clk.NowMS()+5000))
			require.NoError(t, tbl.Commit(log.lastLSN()))
			gotMeta, _, err = tbl.Get(ctx, k1, nil)
			require.NoError(t, err)
			require.Equal(t, clk.NowMS()+5000, gotMeta.ExpiresAtMS)

			require.NoError(t, tbl.Delete(ctx, kvstore.DeleteReq{Key: k1}))
			require.NoError(t, tbl.Commit(log.lastLSN()))
			_, _, err = tbl.Get(ctx, k1, nil)
			require.ErrorIs(t, err, kvstore.ErrNotFound)

			// 2. Directory Range: committed + overlay + tombstones + forward/reverse/paginated.
			dirNames := []string{"k01", "k02", "k03", "k04", "k05", "k06"}
			for _, name := range dirNames {
				_, err := tbl.Set(ctx, kvstore.SetReq{
					Key:   dirKey(t, 1, "app", "d1", name),
					Value: []byte("v-" + name),
				})
				require.NoError(t, err)
			}
			require.NoError(t, tbl.Commit(log.lastLSN()))

			// Interleave overlay tombstone (k03) and overlay overwrite (k04) and overlay insert (k03b).
			require.NoError(t, tbl.Delete(ctx, kvstore.DeleteReq{Key: dirKey(t, 1, "app", "d1", "k03")}))
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: dirKey(t, 1, "app", "d1", "k04"), Value: []byte("v-k04-new")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: dirKey(t, 1, "app", "d1", "k03b"), Value: []byte("v-k03b")})
			require.NoError(t, err)

			// Forward paginated scan (Limit=2).
			var fwdNames []string
			var pageCursor string
			for {
				resp, rerr := tbl.Range(ctx, kvstore.RangeReq{
					Tenant:    makeTenant(1),
					Kind:      kvstore.KindValue,
					Namespace: "app",
					Directory: "d1",
					After:     pageCursor,
					Limit:     2,
				})
				require.NoError(t, rerr)
				for _, e := range resp.Entries {
					name := string(e.Key.Name[:e.Key.NameLen])
					fwdNames = append(fwdNames, name)
					if name == "k04" {
						require.Equal(t, "v-k04-new", string(e.Value))
					}
				}
				if !resp.HasMore {
					break
				}
				pageCursor = resp.NextCursor
			}
			require.Equal(t, []string{"k01", "k02", "k03b", "k04", "k05", "k06"}, fwdNames)

			// Reverse paginated scan (Limit=2).
			var revNames []string
			pageCursor = ""
			for {
				resp, rerr := tbl.Range(ctx, kvstore.RangeReq{
					Tenant:    makeTenant(1),
					Kind:      kvstore.KindValue,
					Namespace: "app",
					Directory: "d1",
					After:     pageCursor,
					Limit:     2,
					Reverse:   true,
				})
				require.NoError(t, rerr)
				for _, e := range resp.Entries {
					revNames = append(revNames, string(e.Key.Name[:e.Key.NameLen]))
				}
				if !resp.HasMore {
					break
				}
				pageCursor = resp.NextCursor
			}
			require.Equal(t, []string{"k06", "k05", "k04", "k03b", "k02", "k01"}, revNames)

			require.NoError(t, tbl.Commit(log.lastLSN()))

			// 3. List operations: Push, Peek, Remove, Stat, Clear.
			kl := listKey(t, 1, "app", "queue")
			for i := 0; i < 5; i++ {
				pushed, perr := tbl.Push(ctx, kvstore.PushReq{
					Key:  kl,
					Item: kvstore.Item{ID: fmt.Sprintf("i%d", i), Value: []byte(fmt.Sprintf("val%d", i))},
				})
				require.NoError(t, perr)
				require.True(t, pushed)
			}
			require.NoError(t, tbl.Commit(log.lastLSN()))

			items, err := tbl.Peek(ctx, kl, 10, kvstore.NoMaxSeq)
			require.NoError(t, err)
			require.Len(t, items, 5)
			require.Equal(t, "i0", items[0].ID)
			require.Equal(t, "i4", items[4].ID)

			require.NoError(t, tbl.Remove(ctx, kvstore.RemoveReq{Key: kl, IDs: []string{"i1", "i3"}}))
			require.NoError(t, tbl.Commit(log.lastLSN()))

			st, err := tbl.Stat(ctx, kl)
			require.NoError(t, err)
			require.Equal(t, uint32(3), st.Count)

			require.NoError(t, tbl.Clear(ctx, kl))
			require.NoError(t, tbl.Commit(log.lastLSN()))
			st, err = tbl.Stat(ctx, kl)
			require.NoError(t, err)
			require.Equal(t, uint32(0), st.Count)

			// 4. SweepBatch with SweepStartCursor + full-sweep TTL hint clearing.
			for i := 0; i < 10; i++ {
				_, err := tbl.Set(ctx, kvstore.SetReq{
					Key:   valueKey(t, byte(i+2), "ttl", fmt.Sprintf("exp-%d", i)),
					Value: []byte("tmp"),
					TTL:   2 * time.Second,
				})
				require.NoError(t, err)
			}
			require.NoError(t, tbl.Commit(log.lastLSN()))
			require.True(t, tbl.HasSweepableData())

			clk.Advance(5 * time.Second)

			// Seeded sweep + wrap-around deletes all expired keys.
			cur := kvengine.SweepStartCursor(99999)
			totalDeleted := 0
			wrapped := false
			for {
				next, _, deleted, serr := tbl.SweepBatch(ctx, cur, 4)
				require.NoError(t, serr)
				totalDeleted += deleted
				if next == nil {
					if wrapped {
						break
					}
					wrapped = true
					cur = nil
					continue
				}
				cur = next
			}
			require.Equal(t, 10, totalDeleted)
			require.NoError(t, tbl.Commit(log.lastLSN()))

			// One clean full sweep (cursor == nil -> next == nil) with zero TTL keys
			// remaining must clear HasSweepableData() via cursor-continuity tracking.
			cur = nil
			for {
				next, _, _, serr := tbl.SweepBatch(ctx, cur, 3)
				require.NoError(t, serr)
				if next == nil {
					break
				}
				cur = next
			}
			require.False(t, tbl.HasSweepableData(), "full sweep with no remaining TTL keys must clear ttlState hint")
			require.Equal(t, int64(0), env.pinnedCount(gid))
		})
	}
}

// --- Multi-partition isolation inside ONE pebblepool-kv DB ---

func TestMultiPartitionIsolation_ConcurrentTableOps(t *testing.T) {
	ctx := context.Background()
	for _, kind := range allBackends() {
		env := newTestPoolEnv(t, kind)
		t.Run(env.name, func(t *testing.T) {
			type partSpec struct {
				groupID uint32
				partID  partition.PartitionID
			}
			specs := []partSpec{
				{groupID: 1, partID: 1},
				{groupID: 1, partID: 2},
				{groupID: 2, partID: 3},
				{groupID: 2, partID: 4},
			}

			engines := make([]*Engine, len(specs))
			tables := make([]*kvengine.Table, len(specs))
			logs := make([]*controllableLog, len(specs))
			clocks := make([]*fakeClock, len(specs))

			for i, sp := range specs {
				eng := env.createEngine(t, sp.groupID, sp.partID, 1)
				engines[i] = eng
				logs[i] = newControllableLog(uint64(sp.groupID) * 1000)
				clocks[i] = newFakeClock(50_000)
				tbl, err := kvengine.NewTable(kvengine.TableOptions{
					Engine:               eng,
					Log:                  logs[i],
					Clock:                clocks[i],
					PartitionID:          sp.partID,
					OwnershipEpoch:       1,
					UsePartitionEnvelope: true,
				})
				require.NoError(t, err)
				tables[i] = tbl
			}
			defer func() {
				for _, eng := range engines {
					require.NoError(t, eng.Close())
				}
			}()

			// Run concurrent operations using IDENTICAL keys across all 4 partitions.
			const keysPerPart = 30
			var wg sync.WaitGroup
			errCh := make(chan error, len(specs))
			for idx := range specs {
				idx := idx
				wg.Go(func() {
					tbl := tables[idx]
					log := logs[idx]
					clk := clocks[idx]
					tag := fmt.Sprintf("p%d", specs[idx].partID)

					for i := 0; i < keysPerPart; i++ {
						k := dirKey(t, 1, "shared", "dir", fmt.Sprintf("k%02d", i))
						if _, err := tbl.Set(ctx, kvstore.SetReq{
							Key:   k,
							Value: []byte(fmt.Sprintf("%s-v%02d", tag, i)),
						}); err != nil {
							errCh <- err
							return
						}
						if i%5 == 0 {
							if err := tbl.Commit(log.lastLSN()); err != nil {
								errCh <- err
								return
							}
						}
					}

					// Push list items on identical list key.
					kl := listKey(t, 1, "shared", "list")
					for i := 0; i < 10; i++ {
						if _, err := tbl.Push(ctx, kvstore.PushReq{
							Key:  kl,
							Item: kvstore.Item{ID: fmt.Sprintf("id%d", i), Value: []byte(fmt.Sprintf("%s-item%d", tag, i))},
						}); err != nil {
							errCh <- err
							return
						}
					}

					// TTL key swept only on this partition.
					kTTL := valueKey(t, 1, "shared", "ephemeral")
					if _, err := tbl.Set(ctx, kvstore.SetReq{
						Key:   kTTL,
						Value: []byte(tag + "-ttl"),
						TTL:   time.Second,
					}); err != nil {
						errCh <- err
						return
					}
					if err := tbl.Commit(log.lastLSN()); err != nil {
						errCh <- err
						return
					}

					// Concurrent Range forward + reverse.
					fwd, err := tbl.Range(ctx, kvstore.RangeReq{
						Tenant: makeTenant(1), Kind: kvstore.KindValue, Namespace: "shared", Directory: "dir", Limit: 100,
					})
					if err != nil {
						errCh <- err
						return
					}
					if len(fwd.Entries) != keysPerPart {
						errCh <- fmt.Errorf("part %s: range len=%d want %d", tag, len(fwd.Entries), keysPerPart)
						return
					}
					for i, e := range fwd.Entries {
						want := fmt.Sprintf("%s-v%02d", tag, i)
						if string(e.Value) != want {
							errCh <- fmt.Errorf("part %s: cross-partition leak at %s: got %q want %q", tag, string(e.Key.Name[:e.Key.NameLen]), string(e.Value), want)
							return
						}
					}

					// Sweep expired key.
					clk.Advance(3 * time.Second)
					if _, _, err := tbl.Sweep(ctx, nil, 100); err != nil {
						errCh <- err
						return
					}
					if err := tbl.Commit(log.lastLSN()); err != nil {
						errCh <- err
						return
					}
				})
			}
			wg.Wait()
			close(errCh)
			for err := range errCh {
				require.NoError(t, err)
			}

			// Verify every partition sees ONLY its own values & list items.
			for idx, sp := range specs {
				tag := fmt.Sprintf("p%d", sp.partID)
				tbl := tables[idx]

				resp, err := tbl.Range(ctx, kvstore.RangeReq{
					Tenant: makeTenant(1), Kind: kvstore.KindValue, Namespace: "shared", Directory: "dir", Limit: 100, Reverse: true,
				})
				require.NoError(t, err)
				require.Len(t, resp.Entries, keysPerPart)
				for i, e := range resp.Entries {
					wantIdx := keysPerPart - 1 - i
					require.Equal(t, fmt.Sprintf("%s-v%02d", tag, wantIdx), string(e.Value))
				}

				items, err := tbl.Peek(ctx, listKey(t, 1, "shared", "list"), 20, kvstore.NoMaxSeq)
				require.NoError(t, err)
				require.Len(t, items, 10)
				for i, it := range items {
					require.Equal(t, fmt.Sprintf("%s-item%d", tag, i), string(it.Value))
				}

				_, _, err = tbl.Get(ctx, valueKey(t, 1, "shared", "ephemeral"), nil)
				require.ErrorIs(t, err, kvstore.ErrNotFound)
			}

			for _, eng := range engines {
				_, err := eng.Flush()
				require.NoError(t, err)
			}
			require.Equal(t, int64(0), env.pinnedCount(1))
			require.Equal(t, int64(0), env.pinnedCount(2))
		})
	}
}

// --- Same-node live migration: (G1, P1) -> (G2, P1) on SAME DB ---

func TestSameNodeLiveMigration_G1ToG2_HideAndReclaim(t *testing.T) {
	ctx := context.Background()
	for _, kind := range allBackends() {
		env := newTestPoolEnv(t, kind)
		t.Run(env.name, func(t *testing.T) {
			const (
				g1        = uint32(1)
				g2        = uint32(2)
				partID    = partition.PartitionID(42)
				srcEpoch  = partition.OwnershipEpoch(3)
				dstEpoch  = partition.OwnershipEpoch(4)
				srcBaseGL = uint64(900_000_000)
			)

			clk := newFakeClock(10_000)

			// 1. Populate (G1, P1) at GroupLSN >= 900_000_000, PartitionSeq = 1..50.
			srcEng := env.createEngine(t, g1, partID, uint64(srcEpoch))
			srcLog := newControllableLog(srcBaseGL)
			srcTbl, err := kvengine.NewTable(kvengine.TableOptions{
				Engine:               srcEng,
				Log:                  srcLog,
				Clock:                clk,
				PartitionID:          partID,
				OwnershipEpoch:       srcEpoch,
				UsePartitionEnvelope: true,
			})
			require.NoError(t, err)
			srcTbl.SetLastLSN(srcBaseGL)

			kPerm := valueKey(t, 1, "ns", "perm")
			kTTL := valueKey(t, 1, "ns", "ttl-migrated")
			kList := listKey(t, 1, "ns", "events")
			kListCleared := listKey(t, 1, "ns", "cleared")

			var ops uint64
			// 1..10: Set + overwrite permanent key.
			for i := 0; i < 10; i++ {
				m, serr := srcTbl.Set(ctx, kvstore.SetReq{
					Key:   kPerm,
					Value: []byte(fmt.Sprintf("perm-v%d", i)),
				})
				require.NoError(t, serr)
				ops++
				require.Equal(t, ops, m.Version)
			}
			// 11..12: TTL key + Extend.
			_, err = srcTbl.Set(ctx, kvstore.SetReq{Key: kTTL, Value: []byte("temp-val"), TTL: 5 * time.Second})
			require.NoError(t, err)
			ops++
			require.NoError(t, srcTbl.Extend(ctx, kTTL, clk.NowMS()+10_000))
			ops++

			// 13..22: 10 directory keys (large enough to exercise SST ingest path > 4 KiB).
			for i := 0; i < 10; i++ {
				_, err := srcTbl.Set(ctx, kvstore.SetReq{
					Key:   dirKey(t, 1, "ns", "items", fmt.Sprintf("d%02d", i)),
					Value: bytes.Repeat([]byte{byte('a' + i)}, 600),
				})
				require.NoError(t, err)
				ops++
			}

			// 23..42: 20 list items.
			for i := 0; i < 20; i++ {
				pushed, perr := srcTbl.Push(ctx, kvstore.PushReq{
					Key:  kList,
					Item: kvstore.Item{ID: fmt.Sprintf("e%02d", i), Value: []byte(fmt.Sprintf("ev-%02d", i))},
				})
				require.NoError(t, perr)
				require.True(t, pushed)
				ops++
			}

			// 43..44: Push + Clear kListCleared.
			_, err = srcTbl.Push(ctx, kvstore.PushReq{Key: kListCleared, Item: kvstore.Item{ID: "gone", Value: []byte("x")}})
			require.NoError(t, err)
			ops++
			require.NoError(t, srcTbl.Clear(ctx, kListCleared))
			ops++

			// 45..50: 6 more permanent keys.
			for i := 0; i < 6; i++ {
				_, err := srcTbl.Set(ctx, kvstore.SetReq{
					Key:   valueKey(t, 2, "ns", fmt.Sprintf("extra-%d", i)),
					Value: []byte(fmt.Sprintf("extra-val-%d", i)),
				})
				require.NoError(t, err)
				ops++
			}
			require.Equal(t, uint64(50), ops)

			require.NoError(t, srcTbl.Commit(srcLog.lastLSN()))
			flushedLSN, err := srcEng.Flush()
			require.NoError(t, err)
			require.Equal(t, srcBaseGL+50, flushedLSN)
			require.Equal(t, partition.PartitionSeq(50), srcEng.AppliedPartitionSeq())

			// 2. Freeze (G1, P1) atomically via ApplyControlMeta.
			require.NoError(t, srcEng.ApplyControlMeta(pebblepool.PartitionMeta{
				State:       pebblepool.StateFrozen,
				FrozenAtSeq: 50,
				FrozenEpoch: uint64(srcEpoch),
			}, srcBaseGL+51))
			_, err = srcEng.Flush()
			require.NoError(t, err)

			// 3. ExportSnapshot from (G1, P1).
			var exported []pebblepool.Entry
			expMeta, err := srcEng.ExportSnapshot(ctx, func(k, v []byte) error {
				exported = append(exported, pebblepool.Entry{
					Key:   bytes.Clone(k),
					Value: bytes.Clone(v),
				})
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, pebblepool.StateFrozen, expMeta.State)
			require.Equal(t, uint64(50), expMeta.AppliedPartitionSeq)
			require.Equal(t, uint64(50), expMeta.FrozenAtSeq)
			require.NotEmpty(t, exported)

			// 4. Import into (G2, P1) on the SAME DB at GroupLSN = 0, PartitionSeq = 50.
			importMeta := pebblepool.PartitionMeta{
				State:               pebblepool.StateActive,
				AppliedGroupLSN:     0,
				AppliedPartitionSeq: expMeta.AppliedPartitionSeq,
				OwnershipEpoch:      uint64(dstEpoch),
			}
			impStats := env.importPartition(t, ctx, g2, partID, importMeta, exported)
			require.Equal(t, uint64(len(exported)), impStats.Keys)
			require.Greater(t, impStats.Incarnation, srcEng.Incarnation())

			// 5. Open kvengine.Table on (G2, P1) with GroupLSN starting at 0.
			dstEng, err := env.openEngine(t, g2, partID)
			require.NoError(t, err)
			defer func() { require.NoError(t, dstEng.Close()) }()
			require.Equal(t, uint64(0), dstEng.AppliedLSN())
			require.Equal(t, partition.PartitionSeq(50), dstEng.AppliedPartitionSeq())

			dstLog := newControllableLog(0)
			dstTbl, err := kvengine.NewTable(kvengine.TableOptions{
				Engine:               dstEng,
				Log:                  dstLog,
				Clock:                clk,
				PartitionID:          partID,
				OwnershipEpoch:       dstEpoch,
				UsePartitionEnvelope: true,
			})
			require.NoError(t, err)
			require.True(t, dstTbl.HasSweepableData(), "migrated partition with keys must seed TTL sweep hint")

			// Verify all migrated keys, directory entries, list items, and cleared list.
			meta, val, err := dstTbl.Get(ctx, kPerm, nil)
			require.NoError(t, err)
			require.Equal(t, "perm-v9", string(val))
			require.Equal(t, uint64(10), meta.Version)

			meta, val, err = dstTbl.Get(ctx, kTTL, nil)
			require.NoError(t, err)
			require.Equal(t, "temp-val", string(val))
			require.Equal(t, clk.NowMS()+10_000, meta.ExpiresAtMS)

			dirResp, err := dstTbl.Range(ctx, kvstore.RangeReq{
				Tenant: makeTenant(1), Kind: kvstore.KindValue, Namespace: "ns", Directory: "items", Limit: 50,
			})
			require.NoError(t, err)
			require.Len(t, dirResp.Entries, 10)
			for i, e := range dirResp.Entries {
				require.Equal(t, bytes.Repeat([]byte{byte('a' + i)}, 600), e.Value)
			}

			items, err := dstTbl.Peek(ctx, kList, 50, kvstore.NoMaxSeq)
			require.NoError(t, err)
			require.Len(t, items, 20)
			require.Equal(t, "e00", items[0].ID)
			require.Equal(t, "e19", items[19].ID)

			clearedStat, err := dstTbl.Stat(ctx, kListCleared)
			require.NoError(t, err)
			require.Equal(t, uint32(0), clearedStat.Count)

			// 6. New writes on (G2, P1) MUST get Version > 50 (never regressing to GroupLSN=1!).
			kNew := valueKey(t, 1, "ns", "post-migration")
			newMeta, err := dstTbl.Set(ctx, kvstore.SetReq{Key: kNew, Value: []byte("fresh")})
			require.NoError(t, err)
			require.Equal(t, uint64(51), newMeta.Version)
			require.Equal(t, uint64(1), dstLog.lastLSN())

			pushed, err := dstTbl.Push(ctx, kvstore.PushReq{
				Key:  kList,
				Item: kvstore.Item{ID: "e20", Value: []byte("ev-20")},
			})
			require.NoError(t, err)
			require.True(t, pushed)

			require.NoError(t, dstTbl.Commit(dstLog.lastLSN()))
			require.Equal(t, uint64(2), dstEng.AppliedLSN())
			require.Equal(t, partition.PartitionSeq(52), dstEng.AppliedPartitionSeq())

			// Migrated TTL key expires and is swept on (G2, P1).
			clk.Advance(15 * time.Second)
			_, deleted, err := dstTbl.Sweep(ctx, nil, 100)
			require.NoError(t, err)
			require.Equal(t, 1, deleted)
			require.NoError(t, dstTbl.Commit(dstLog.lastLSN()))
			_, _, err = dstTbl.Get(ctx, kTTL, nil)
			require.ErrorIs(t, err, kvstore.ErrNotFound)

			// 7. Hide and physically reclaim (G1, P1); verify (G2, P1) is 100% intact!
			require.NoError(t, srcEng.HideAndScheduleReclaim(ctx))
			require.NoError(t, srcEng.Close())

			recStats := env.runReclaimOnce(t, ctx, true)
			require.Equal(t, 1, recStats.Reclaimed)

			_, err = env.openEngine(t, g1, partID)
			require.ErrorIs(t, err, pebblepool.ErrPartitionNotFound)

			// (G2, P1) still has every migrated + newly written key & list item!
			meta, val, err = dstTbl.Get(ctx, kPerm, nil)
			require.NoError(t, err)
			require.Equal(t, "perm-v9", string(val))
			require.Equal(t, uint64(10), meta.Version)

			meta, val, err = dstTbl.Get(ctx, kNew, nil)
			require.NoError(t, err)
			require.Equal(t, "fresh", string(val))
			require.Equal(t, uint64(51), meta.Version)

			items, err = dstTbl.Peek(ctx, kList, 50, kvstore.NoMaxSeq)
			require.NoError(t, err)
			require.Len(t, items, 21)
			require.Equal(t, "e20", items[20].ID)

			_, err = dstEng.Flush()
			require.NoError(t, err)
			require.Equal(t, int64(0), env.pinnedCount(g1))
			require.Equal(t, int64(0), env.pinnedCount(g2))
		})
	}
}

// --- Bounce-back migration (G1 -> G2 -> G1) + Crash recovery ---

func TestBounceBackMigration_G1ToG2ToG1_AndCrashRecovery(t *testing.T) {
	ctx := context.Background()
	for _, kind := range crashBackends() {
		env := newTestPoolEnv(t, kind)
		t.Run(env.name, func(t *testing.T) {
			const (
				g1     = uint32(1)
				g2     = uint32(2)
				partID = partition.PartitionID(77)
			)
			clk := newFakeClock(20_000)

			// Phase 1: Populate (G1, P1) at GroupLSN=100_000, PartitionSeq=1..10.
			eng1 := env.createEngine(t, g1, partID, 1)
			inc1 := eng1.Incarnation()
			log1 := newControllableLog(100_000)
			tbl1, err := kvengine.NewTable(kvengine.TableOptions{
				Engine: eng1, Log: log1, Clock: clk,
				PartitionID: partID, OwnershipEpoch: 1, UsePartitionEnvelope: true,
			})
			require.NoError(t, err)
			tbl1.SetLastLSN(100_000)

			for i := 1; i <= 10; i++ {
				_, err := tbl1.Set(ctx, kvstore.SetReq{
					Key:   valueKey(t, 1, "bounce", fmt.Sprintf("k%02d", i)),
					Value: []byte(fmt.Sprintf("g1-v%02d", i)),
				})
				require.NoError(t, err)
			}
			require.NoError(t, tbl1.Commit(log1.lastLSN()))
			_, err = eng1.Flush()
			require.NoError(t, err)

			// Phase 2: Migrate G1 -> G2, hide & reclaim G1.
			var snap1 []pebblepool.Entry
			m1, err := eng1.ExportSnapshot(ctx, func(k, v []byte) error {
				snap1 = append(snap1, pebblepool.Entry{Key: bytes.Clone(k), Value: bytes.Clone(v)})
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, uint64(10), m1.AppliedPartitionSeq)

			st2 := env.importPartition(t, ctx, g2, partID, pebblepool.PartitionMeta{
				State:               pebblepool.StateActive,
				AppliedGroupLSN:     0,
				AppliedPartitionSeq: m1.AppliedPartitionSeq,
				OwnershipEpoch:      2,
			}, snap1)
			require.Greater(t, st2.Incarnation, inc1)

			require.NoError(t, eng1.HideAndScheduleReclaim(ctx))
			require.NoError(t, eng1.Close())
			env.runReclaimOnce(t, ctx, true)

			// Write PartitionSeq 11..20 on (G2, P1).
			eng2, err := env.openEngine(t, g2, partID)
			require.NoError(t, err)
			inc2 := eng2.Incarnation()
			log2 := newControllableLog(0)
			tbl2, err := kvengine.NewTable(kvengine.TableOptions{
				Engine: eng2, Log: log2, Clock: clk,
				PartitionID: partID, OwnershipEpoch: 2, UsePartitionEnvelope: true,
			})
			require.NoError(t, err)
			for i := 11; i <= 20; i++ {
				_, err := tbl2.Set(ctx, kvstore.SetReq{
					Key:   valueKey(t, 1, "bounce", fmt.Sprintf("k%02d", i)),
					Value: []byte(fmt.Sprintf("g2-v%02d", i)),
				})
				require.NoError(t, err)
			}
			require.NoError(t, tbl2.Commit(log2.lastLSN()))
			_, err = eng2.Flush()
			require.NoError(t, err)

			// Phase 3: Bounce back G2 -> G1 on the SAME DB, hide & reclaim G2.
			var snap2 []pebblepool.Entry
			m2, err := eng2.ExportSnapshot(ctx, func(k, v []byte) error {
				snap2 = append(snap2, pebblepool.Entry{Key: bytes.Clone(k), Value: bytes.Clone(v)})
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, uint64(20), m2.AppliedPartitionSeq)

			st3 := env.importPartition(t, ctx, g1, partID, pebblepool.PartitionMeta{
				State:               pebblepool.StateActive,
				AppliedGroupLSN:     0,
				AppliedPartitionSeq: m2.AppliedPartitionSeq,
				OwnershipEpoch:      3,
			}, snap2)
			require.Greater(t, st3.Incarnation, inc2)

			require.NoError(t, eng2.HideAndScheduleReclaim(ctx))
			require.NoError(t, eng2.Close())
			env.runReclaimOnce(t, ctx, true)

			// Write flushed PartitionSeq 21..25 and UNFLUSHED 26..28 on bounced-back (G1, P1).
			eng3, err := env.openEngine(t, g1, partID)
			require.NoError(t, err)
			inc3 := eng3.Incarnation()
			require.Equal(t, st3.Incarnation, inc3)
			log3 := newControllableLog(0)
			tbl3, err := kvengine.NewTable(kvengine.TableOptions{
				Engine: eng3, Log: log3, Clock: clk,
				PartitionID: partID, OwnershipEpoch: 3, UsePartitionEnvelope: true,
			})
			require.NoError(t, err)

			for i := 21; i <= 25; i++ {
				_, err := tbl3.Set(ctx, kvstore.SetReq{
					Key:   valueKey(t, 1, "bounce", fmt.Sprintf("k%02d", i)),
					Value: []byte(fmt.Sprintf("g1-back-flushed-%02d", i)),
				})
				require.NoError(t, err)
			}
			require.NoError(t, tbl3.Commit(log3.lastLSN()))
			flushed3, err := eng3.Flush()
			require.NoError(t, err)
			require.Equal(t, uint64(5), flushed3)

			// Unflushed writes 26..28 before abrupt crash!
			for i := 26; i <= 28; i++ {
				_, err := tbl3.Set(ctx, kvstore.SetReq{
					Key:   valueKey(t, 1, "bounce", fmt.Sprintf("k%02d", i)),
					Value: []byte(fmt.Sprintf("g1-back-unflushed-%02d", i)),
				})
				require.NoError(t, err)
			}
			require.NoError(t, tbl3.Commit(log3.lastLSN()))
			require.Equal(t, partition.PartitionSeq(28), eng3.AppliedPartitionSeq())

			// Phase 4: Crash and recover!
			var recEng *Engine
			if env.pool != nil {
				crashedFS := env.crashFS.CrashClone(vfs.CrashCloneCfg{})
				require.NoError(t, eng3.Close())
				require.NoError(t, env.pool.Close())
				env.pool = nil

				cache2 := pebble.NewCache(16 << 20)
				defer cache2.Unref()
				p2, err := pebblepool.Open(pebblepool.PoolConfig{
					Dir:                env.dir,
					FS:                 crashedFS,
					Class:              pebblepool.ClassKV,
					NumDBs:             1,
					Cache:              cache2,
					MemTableBytes:      1 << 20,
					TinyIngestMaxBytes: 4 << 10,
					DisableAutoReclaim: true,
				})
				require.NoError(t, err)
				defer func() { require.NoError(t, p2.Close()) }()

				_, err = p2.OpenPartition(g2, partID)
				require.ErrorIs(t, err, pebblepool.ErrPartitionNotFound)

				hRec, err := p2.OpenPartition(g1, partID)
				require.NoError(t, err)
				recEng, err = New(hRec)
				require.NoError(t, err)
			} else {
				require.NoError(t, env.memPool.DBForGroup(g1).Crash())
				_ = eng3.Close()

				_, err = env.openEngine(t, g2, partID)
				require.ErrorIs(t, err, pebblepool.ErrPartitionNotFound)

				recEng, err = env.openEngine(t, g1, partID)
				require.NoError(t, err)
			}
			defer func() { require.NoError(t, recEng.Close()) }()

			// Verify recovered state: flushed 1..25 intact, unflushed 26..28 rolled back!
			require.Equal(t, inc3, recEng.Incarnation())
			require.Equal(t, uint64(5), recEng.AppliedLSN())
			require.Equal(t, partition.PartitionSeq(25), recEng.AppliedPartitionSeq())
			require.Equal(t, uint64(3), recEng.Meta().OwnershipEpoch)

			recLog := newControllableLog(recEng.AppliedLSN())
			recTbl, err := kvengine.NewTable(kvengine.TableOptions{
				Engine: recEng, Log: recLog, Clock: clk,
				PartitionID: partID, OwnershipEpoch: 3, UsePartitionEnvelope: true,
			})
			require.NoError(t, err)

			for i := 1; i <= 10; i++ {
				_, v, gerr := recTbl.Get(ctx, valueKey(t, 1, "bounce", fmt.Sprintf("k%02d", i)), nil)
				require.NoError(t, gerr)
				require.Equal(t, fmt.Sprintf("g1-v%02d", i), string(v))
			}
			for i := 11; i <= 20; i++ {
				_, v, gerr := recTbl.Get(ctx, valueKey(t, 1, "bounce", fmt.Sprintf("k%02d", i)), nil)
				require.NoError(t, gerr)
				require.Equal(t, fmt.Sprintf("g2-v%02d", i), string(v))
			}
			for i := 21; i <= 25; i++ {
				_, v, gerr := recTbl.Get(ctx, valueKey(t, 1, "bounce", fmt.Sprintf("k%02d", i)), nil)
				require.NoError(t, gerr)
				require.Equal(t, fmt.Sprintf("g1-back-flushed-%02d", i), string(v))
			}
			for i := 26; i <= 28; i++ {
				_, _, gerr := recTbl.Get(ctx, valueKey(t, 1, "bounce", fmt.Sprintf("k%02d", i)), nil)
				require.ErrorIs(t, gerr, kvstore.ErrNotFound, "unflushed key k%02d must be rolled back on crash", i)
			}

			// New write after crash recovery continues cleanly at PartitionSeq=26!
			m26, err := recTbl.Set(ctx, kvstore.SetReq{
				Key:   valueKey(t, 1, "bounce", "k26"),
				Value: []byte("post-crash-26"),
			})
			require.NoError(t, err)
			require.Equal(t, uint64(26), m26.Version)
			require.NoError(t, recTbl.Commit(recLog.lastLSN()))
			require.Equal(t, partition.PartitionSeq(26), recEng.AppliedPartitionSeq())
		})
	}
}

// --- Concurrent reader + Apply + HideAndScheduleReclaim stress test ---

func TestConcurrentReadsApplyAndHide_NoPinLeak(t *testing.T) {
	ctx := context.Background()
	for _, kind := range crashBackends() {
		env := newTestPoolEnv(t, kind)
		t.Run(env.name, func(t *testing.T) {
			const (
				gid = uint32(5)
				pid = partition.PartitionID(555)
			)
			eng := env.createEngine(t, gid, pid, 1)

			// Seed initial keys.
			var seedMuts []kvengine.Mutation
			for i := 0; i < 10; i++ {
				seedMuts = append(seedMuts, kvengine.Mutation{
					Op:    kvengine.OpPut,
					Key:   dirKey(t, 1, "ns", "d", fmt.Sprintf("k%02d", i)),
					Meta:  kvstore.Meta{Version: 1, ValueLen: 4},
					Value: []byte("seed"),
				})
			}
			require.NoError(t, eng.ApplyWithPartitionSeq(seedMuts, 1, 1))

			var stop atomic.Bool
			var wg sync.WaitGroup

			// Concurrent readers (Get, GetMeta, ScanMeta, NewRangeSnapshot).
			for r := 0; r < 4; r++ {
				wg.Go(func() {
					dirRef := dirKey(t, 1, "ns", "d", "k00")
					for !stop.Load() {
						_, pin, ok, err := eng.Get(dirRef)
						if err == nil && ok {
							pin.Release()
						}
						if snap, err := eng.NewRangeSnapshot(); err == nil {
							_ = snap.ScanRange(dirRef, "", "", false, false, false, nil, func(string, kvstore.Meta, []byte) bool {
								return true
							})
							_ = snap.Close()
						}
						_, _ = eng.ScanMeta(nil, 5, func(kvstore.Key, kvstore.Meta) bool { return true })
					}
				})
			}

			// Concurrent writer applying sequential batches until hidden.
			wg.Go(func() {
				var lsn uint64 = 1
				var seq partition.PartitionSeq = 1
				for !stop.Load() {
					lsn++
					seq++
					err := eng.ApplyWithPartitionSeq([]kvengine.Mutation{
						{
							Op:    kvengine.OpPut,
							Key:   dirKey(t, 1, "ns", "d", fmt.Sprintf("k%02d", lsn%10)),
							Meta:  kvstore.Meta{Version: uint64(seq), ValueLen: 4},
							Value: []byte("live"),
						},
					}, lsn, seq)
					if err != nil {
						return
					}
				}
			})

			time.Sleep(25 * time.Millisecond)
			require.NoError(t, eng.HideAndScheduleReclaim(ctx))
			stop.Store(true)
			wg.Wait()
			require.NoError(t, eng.Close())

			st := env.runReclaimOnce(t, ctx, true)
			require.Equal(t, 1, st.Reclaimed)
			require.Equal(t, int64(0), env.pinnedCount(gid))
		})
	}
}

// TestHardeningH1_LegacyApplyAdvancesPartitionSeqAndRejectsFrozen verifies P1-4:
//   - Legacy 2-arg Engine.Apply advances AppliedPartitionSeq monotonically when
//     len(muts) > 0 instead of leaving AppliedPartitionSeq == 0.
//   - Engine.Apply and Engine.ApplyWithPartitionSeq reject StateFrozen with
//     pebblepool.ErrPartitionFrozen.
func TestHardeningH1_LegacyApplyAdvancesPartitionSeqAndRejectsFrozen(t *testing.T) {
	for _, kind := range []backendKind{backendPebbleMemFS, backendMemPool} {
		env := newTestPoolEnv(t, kind)
		t.Run(env.name, func(t *testing.T) {
			eng := env.createEngine(t, 70, 700, 3)
			defer func() { require.NoError(t, eng.Close()) }()

			k1 := valueKey(t, 1, "ns", "legacy-1")
			k2 := valueKey(t, 1, "ns", "legacy-2")

			// Empty control-only legacy Apply keeps AppliedPartitionSeq == 0.
			require.NoError(t, eng.Apply(nil, 1))
			require.Equal(t, uint64(1), eng.AppliedLSN())
			require.Equal(t, partition.PartitionSeq(0), eng.AppliedPartitionSeq())

			// Legacy Apply with mutations advances AppliedPartitionSeq monotonically.
			require.NoError(t, eng.Apply([]kvengine.Mutation{
				{Op: kvengine.OpPut, Key: k1, Meta: kvstore.Meta{Version: 1, ValueLen: 2}, Value: []byte("v1")},
			}, 5))
			seq1 := eng.AppliedPartitionSeq()
			require.GreaterOrEqual(t, uint64(seq1), uint64(5))
			require.Equal(t, uint64(seq1), eng.Meta().AppliedPartitionSeq)

			require.NoError(t, eng.Apply([]kvengine.Mutation{
				{Op: kvengine.OpPut, Key: k2, Meta: kvstore.Meta{Version: 2, ValueLen: 2}, Value: []byte("v2")},
			}, 6))
			seq2 := eng.AppliedPartitionSeq()
			require.Greater(t, seq2, seq1)
			require.Equal(t, uint64(seq2), eng.Meta().AppliedPartitionSeq)

			// Freeze partition via ApplyControlMeta.
			require.NoError(t, eng.ApplyControlMeta(pebblepool.PartitionMeta{
				State:       pebblepool.StateFrozen,
				FrozenAtSeq: uint64(seq2),
				FrozenEpoch: 3,
			}, 7))

			// Both Apply and ApplyWithPartitionSeq MUST reject StateFrozen.
			err := eng.Apply([]kvengine.Mutation{
				{Op: kvengine.OpPut, Key: k1, Meta: kvstore.Meta{Version: 3, ValueLen: 3}, Value: []byte("bad")},
			}, 8)
			require.ErrorIs(t, err, pebblepool.ErrPartitionFrozen)

			err = eng.ApplyWithPartitionSeq([]kvengine.Mutation{
				{Op: kvengine.OpPut, Key: k1, Meta: kvstore.Meta{Version: 3, ValueLen: 3}, Value: []byte("bad")},
			}, 8, seq2+1)
			require.ErrorIs(t, err, pebblepool.ErrPartitionFrozen)

			// Unfreeze with bumped epoch re-enables ApplyWithPartitionSeq.
			require.NoError(t, eng.ApplyControlMeta(pebblepool.PartitionMeta{
				State:          pebblepool.StateActive,
				OwnershipEpoch: 4,
			}, 8))
			require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
				{Op: kvengine.OpPut, Key: k1, Meta: kvstore.Meta{Version: 4, ValueLen: 4}, Value: []byte("good")},
			}, 9, seq2+1))
		})
	}
}

// TestHardeningH1_CachedGroupLSNAndZeroAllocs verifies P2-25 and P2-26:
//   - kvpool.Get and kvpool.GetMeta perform <= 1 heap allocation per call.
//   - CachedGroupAppliedLSN stays coherent across Apply, ApplyControlMeta,
//     and SetGroupAppliedLSN without per-write Pebble reads.
func TestHardeningH1_CachedGroupLSNAndZeroAllocs(t *testing.T) {
	env := newTestPoolEnv(t, backendPebbleMemFS)
	const (
		gid = uint32(71)
		pid = partition.PartitionID(701)
	)
	eng := env.createEngine(t, gid, pid, 1)
	defer func() { require.NoError(t, eng.Close()) }()

	k := valueKey(t, 1, "ns", "hot-key")
	val := bytes.Repeat([]byte("z"), 128)
	require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpPut, Key: k, Meta: kvstore.Meta{Version: 1, ValueLen: uint32(len(val))}, Value: val},
	}, 10, 1))
	_, err := eng.Flush()
	require.NoError(t, err)

	// Verify cached group LSN matches persisted [0x00][gid] and tracks SetGroupAppliedLSN.
	db := env.pool.DBForGroup(gid)
	cached, err := db.CachedGroupAppliedLSN(gid)
	require.NoError(t, err)
	require.Equal(t, uint64(10), cached)

	require.NoError(t, db.SetGroupAppliedLSN(gid, 0))
	cached, err = db.CachedGroupAppliedLSN(gid)
	require.NoError(t, err)
	require.Equal(t, uint64(0), cached)

	require.NoError(t, eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpPut, Key: k, Meta: kvstore.Meta{Version: 2, ValueLen: uint32(len(val))}, Value: val},
	}, 15, 2))
	cached, err = db.CachedGroupAppliedLSN(gid)
	require.NoError(t, err)
	require.Equal(t, uint64(15), cached)
	_, err = eng.Flush()
	require.NoError(t, err)

	// Warm up sync.Pool and Pebble block cache.
	for range 16 {
		_, pin, ok, gerr := eng.Get(k)
		require.NoError(t, gerr)
		require.True(t, ok)
		pin.Release()
		_, ok, gerr = eng.GetMeta(k)
		require.NoError(t, gerr)
		require.True(t, ok)
	}

	// Skip strict alloc count assertions under -race, -tags=invariants, or
	// -tags=lockrank (each adds runtime instrumentation allocations).
	if !raceEnabled && !invariantsEnabled && !lockrank.Enabled {
		getAllocs := testing.AllocsPerRun(200, func() {
			_, pin, ok, gerr := eng.Get(k)
			if gerr != nil || !ok {
				t.Fatalf("Get failed: ok=%v err=%v", ok, gerr)
			}
			pin.Release()
		})
		metaAllocs := testing.AllocsPerRun(200, func() {
			_, ok, gerr := eng.GetMeta(k)
			if gerr != nil || !ok {
				t.Fatalf("GetMeta failed: ok=%v err=%v", ok, gerr)
			}
		})
		t.Logf("kvpool allocs/op: Get=%.2f GetMeta=%.2f", getAllocs, metaAllocs)
		require.LessOrEqual(t, getAllocs, 1.0, "kvpool.Get must perform <= 1 alloc/op")
		require.LessOrEqual(t, metaAllocs, 1.0, "kvpool.GetMeta must perform <= 1 alloc/op")
	}
}

func BenchmarkEngineGet(b *testing.B) {
	ctx := context.Background()
	cache := pebble.NewCache(64 << 20)
	defer cache.Unref()
	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:                b.TempDir(),
		Class:              pebblepool.ClassKV,
		NumDBs:             1,
		Cache:              cache,
		DisableAutoReclaim: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = pool.Close() }()

	h, err := pool.CreatePartition(ctx, 1, 1, 1)
	if err != nil {
		b.Fatal(err)
	}
	eng, err := New(h)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	k, err := kvstore.NewKey([32]byte{1}, kvstore.KindValue, "ns", "bench-key")
	if err != nil {
		b.Fatal(err)
	}
	val := bytes.Repeat([]byte("v"), 256)
	if err := eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpPut, Key: k, Meta: kvstore.Meta{Version: 1, ValueLen: uint32(len(val))}, Value: val},
	}, 1, 1); err != nil {
		b.Fatal(err)
	}
	if _, err := eng.Flush(); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, pin, ok, err := eng.Get(k)
		if err != nil || !ok {
			b.Fatalf("Get failed: ok=%v err=%v", ok, err)
		}
		pin.Release()
	}
	b.StopTimer()
}

func BenchmarkEngineGetMeta(b *testing.B) {
	ctx := context.Background()
	cache := pebble.NewCache(64 << 20)
	defer cache.Unref()
	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:                b.TempDir(),
		Class:              pebblepool.ClassKV,
		NumDBs:             1,
		Cache:              cache,
		DisableAutoReclaim: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = pool.Close() }()

	h, err := pool.CreatePartition(ctx, 1, 1, 1)
	if err != nil {
		b.Fatal(err)
	}
	eng, err := New(h)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	k, err := kvstore.NewKey([32]byte{1}, kvstore.KindValue, "ns", "bench-meta")
	if err != nil {
		b.Fatal(err)
	}
	val := bytes.Repeat([]byte("v"), 256)
	if err := eng.ApplyWithPartitionSeq([]kvengine.Mutation{
		{Op: kvengine.OpPut, Key: k, Meta: kvstore.Meta{Version: 1, ValueLen: uint32(len(val))}, Value: val},
	}, 1, 1); err != nil {
		b.Fatal(err)
	}
	if _, err := eng.Flush(); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, ok, err := eng.GetMeta(k)
		if err != nil || !ok {
			b.Fatalf("GetMeta failed: ok=%v err=%v", ok, err)
		}
	}
	b.StopTimer()
}
