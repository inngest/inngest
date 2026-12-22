package pebblepool

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/stretchr/testify/require"
)

const (
	defaultPebblePoolFuzzSeeds = 16
	defaultPebblePoolFuzzSteps = 80
)

var (
	errFuzzInjectedFlushSST = errors.New("pebblepool-fuzz: injected DB SST create error")
	errFuzzInjectedTmpSST   = errors.New("pebblepool-fuzz: injected ingest-tmp SST create error")
	errFuzzInjectedHook     = errors.New("pebblepool-fuzz: injected post-ingest pre-activate crash")
)

func pebblePoolFuzzEnvInt(name string, def int) int {
	if raw := os.Getenv(name); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return v
		}
	}
	return def
}

func pebblePoolFuzzTraceEnabled() bool {
	return os.Getenv("PEBBLEPOOL_FUZZ_TRACE") == "1"
}

// pebbleFuzzFS wraps a crash-cloneable *vfs.MemFS with surgical fault injection
// for DB flush SST creation (non-ingest-tmp .sst files) and temp ingest SST creation.
type pebbleFuzzFS struct {
	*vfs.MemFS
	failNextFlushSST atomic.Int32
	failNextTmpSST   atomic.Int32
	injectedFlushCnt atomic.Int64
	injectedTmpCnt   atomic.Int64
}

func newPebbleFuzzFS() *pebbleFuzzFS {
	return &pebbleFuzzFS{MemFS: vfs.NewCrashableMem()}
}

func (f *pebbleFuzzFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if strings.HasSuffix(name, ".sst") {
		if strings.Contains(name, "ingest-tmp") {
			for {
				cur := f.failNextTmpSST.Load()
				if cur <= 0 {
					break
				}
				if f.failNextTmpSST.CompareAndSwap(cur, cur-1) {
					f.injectedTmpCnt.Add(1)
					return nil, errFuzzInjectedTmpSST
				}
			}
		} else {
			for {
				cur := f.failNextFlushSST.Load()
				if cur <= 0 {
					break
				}
				if f.failNextFlushSST.CompareAndSwap(cur, cur-1) {
					f.injectedFlushCnt.Add(1)
					return nil, errFuzzInjectedFlushSST
				}
			}
		}
	}
	return f.MemFS.Create(name, category)
}

func (f *pebbleFuzzFS) crashClone() *pebbleFuzzFS {
	return &pebbleFuzzFS{MemFS: f.MemFS.CrashClone(vfs.CrashCloneCfg{})}
}

// --- Oracle & Raw-Storage Invariant Checker ---

type fuzzGPKey struct {
	groupID uint32
	partID  partition.PartitionID
}

type fuzzOracleGroup struct {
	liveLSN    uint64
	durableLSN uint64
}

type fuzzOraclePart struct {
	exists bool
	meta   PartitionMeta
	kv     map[string][]byte

	durableExists bool
	durableMeta   PartitionMeta
	durableKV     map[string][]byte

	// Monotonic high-water marks for invariant #4.
	maxLiveReclaimedBelow    uint64
	maxDurableReclaimedBelow uint64
	maxLiveEpoch             uint64
	maxLiveSeq               uint64
	liveSeqInc               uint64

	// Tracks logical keys touched since last durability boundary for crash checks.
	dirtyKeys map[string]struct{}
}

func newFuzzOraclePart() *fuzzOraclePart {
	return &fuzzOraclePart{
		kv:        make(map[string][]byte),
		durableKV: make(map[string][]byte),
		dirtyKeys: make(map[string]struct{}),
	}
}

type fuzzPinnedSnap struct {
	gp       fuzzGPKey
	inc      uint64
	snap     *PartitionSnapshot
	memSnap  *MemPartitionSnapshot
	wantMeta PartitionMeta
	wantKV   map[string][]byte
}

type fuzzPinnedIter struct {
	gp   fuzzGPKey
	inc  uint64
	iter *PartitionIter
}

type rawPebbleDump struct {
	groupMeta   map[uint32]GroupMeta
	partMeta    map[fuzzGPKey]PartitionMeta
	reclaimKeys map[incKey]ReclaimRecord
	dataByInc   map[incKey]map[string][]byte
	hasCounter  bool
	counterVal  uint64
}

func dumpRawPebble(t *testing.T, db *DB) rawPebbleDump {
	t.Helper()
	out := rawPebbleDump{
		groupMeta:   make(map[uint32]GroupMeta),
		partMeta:    make(map[fuzzGPKey]PartitionMeta),
		reclaimKeys: make(map[incKey]ReclaimRecord),
		dataByInc:   make(map[incKey]map[string][]byte),
	}
	it, err := db.pebble.NewIter(&pebble.IterOptions{
		LowerBound: []byte{0x00},
		UpperBound: []byte{0xff},
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, it.Close()) }()

	for ok := it.First(); ok; ok = it.Next() {
		k := it.Key()
		require.NotEmpty(t, k, "empty raw key in Pebble")
		v, verr := it.ValueAndErr()
		require.NoError(t, verr)

		switch k[0] {
		case nsGroupMeta:
			require.Len(t, k, GroupMetaKeyLen, "malformed [0x00] key len")
			gid := binary.BigEndian.Uint32(k[1:5])
			gm, derr := DecodeGroupMeta(v)
			require.NoError(t, derr)
			out.groupMeta[gid] = gm

		case nsPartMeta:
			gid, pid, derr := DecodePartMetaKey(k)
			require.NoError(t, derr)
			pm, derr := DecodePartMeta(v)
			require.NoError(t, derr)
			out.partMeta[fuzzGPKey{groupID: gid, partID: pid}] = pm

		case nsReclaim:
			pid, inc, derr := DecodeReclaimKey(k)
			require.NoError(t, derr)
			rec, derr := decodeReclaimVal(v)
			require.NoError(t, derr)
			out.reclaimKeys[incKey{partID: pid, inc: inc}] = rec

		case nsData:
			require.GreaterOrEqual(t, len(k), DataPrefixLen, "short [0x03] key len")
			pid := partition.PartitionID(binary.BigEndian.Uint64(k[1:9]))
			inc := binary.BigEndian.Uint64(k[9:17])
			require.True(t, pid.Valid(), "invalid partID in [0x03] key")
			require.True(t, ValidIncarnation(inc), "invalid inc %d in [0x03] key", inc)
			ik := incKey{partID: pid, inc: inc}
			m := out.dataByInc[ik]
			if m == nil {
				m = make(map[string][]byte)
				out.dataByInc[ik] = m
			}
			m[string(k[DataPrefixLen:])] = slices.Clone(v)

		case nsCounter:
			require.Equal(t, counterKey, k, "unexpected [0x04] key %x", k)
			c, derr := decodeCounterVal(v)
			require.NoError(t, derr)
			out.hasCounter = true
			out.counterVal = c

		default:
			t.Fatalf("unexpected raw namespace byte 0x%02x in key %x", k[0], k)
		}
	}
	require.NoError(t, it.Error())
	return out
}

// assertRawStructuralInvariants checks raw-storage invariants #2, #3, #5 and
// counter/reclaim consistency on any Pebble DB independent of oracle state.
func assertRawStructuralInvariants(t *testing.T, fs vfs.FS, db *DB, allowTmpFiles bool, ctxMsg string) rawPebbleDump {
	t.Helper()
	raw := dumpRawPebble(t, db)
	nextInc := db.NextIncarnation()

	if raw.hasCounter {
		require.GreaterOrEqual(t, nextInc, raw.counterVal, "%s: NextIncarnation (%d) < [0x04] counter (%d)", ctxMsg, nextInc, raw.counterVal)
	}

	// Collect live incarnations from [0x01].
	liveIncs := make(map[incKey]fuzzGPKey)
	for gp, pm := range raw.partMeta {
		require.GreaterOrEqual(t, nextInc, pm.Incarnation,
			"%s: Invariant #2 violated: NextIncarnation=%d < [0x01] (%d,%d) inc=%d",
			ctxMsg, nextInc, gp.groupID, gp.partID, pm.Incarnation)
		if pm.State != StateDeleted {
			ik := incKey{partID: gp.partID, inc: pm.Incarnation}
			if prev, dup := liveIncs[ik]; dup {
				t.Fatalf("%s: duplicate live incarnation (%d,%d) referenced by both (%d,%d) and (%d,%d)",
					ctxMsg, ik.partID, ik.inc, prev.groupID, prev.partID, gp.groupID, gp.partID)
			}
			liveIncs[ik] = gp
		}
	}

	// Check [0x02] incarnations against NextIncarnation.
	for ik := range raw.reclaimKeys {
		require.GreaterOrEqual(t, nextInc, ik.inc,
			"%s: Invariant #2 violated: NextIncarnation=%d < [0x02] (%d,%d)",
			ctxMsg, nextInc, ik.partID, ik.inc)
	}

	// Check PendingReclaims matches raw [0x02] count.
	require.Equal(t, int64(len(raw.reclaimKeys)), db.ReclaimMetrics().PendingReclaims,
		"%s: PendingReclaims (%d) != raw [0x02] count (%d)",
		ctxMsg, db.ReclaimMetrics().PendingReclaims, len(raw.reclaimKeys))

	// Invariant #2 & #3 on [0x03] data keys:
	// - NextIncarnation >= every [0x03] incarnation on disk
	// - Every [0x03][partID][inc] on disk is registered in EITHER [0x01] (live) OR [0x02] (reclaim_queue)
	for ik, kvs := range raw.dataByInc {
		require.GreaterOrEqual(t, nextInc, ik.inc,
			"%s: Invariant #2 violated: NextIncarnation=%d < [0x03] (%d,%d) (%d keys)",
			ctxMsg, nextInc, ik.partID, ik.inc, len(kvs))
		_, inLive := liveIncs[ik]
		_, inReclaim := raw.reclaimKeys[ik]
		require.True(t, inLive || inReclaim,
			"%s: Invariant #3 violated: orphaned [0x03] data for part=%d inc=%d (%d keys) in neither [0x01] nor [0x02]",
			ctxMsg, ik.partID, ik.inc, len(kvs))
	}

	// Invariant #5: zero leaked ingest-tmp files when no ingest/import is in-flight.
	if !allowTmpFiles {
		assertNoLeakedTempSSTs(t, fs, db)
	}
	return raw
}

// --- Fuzz Harness ---

type pebblePoolFuzzHarness struct {
	t         *testing.T
	seed      int64
	rng       *rand.Rand
	trace     bool
	class     WorkloadClass
	dir       string
	groups    []uint32
	parts     []partition.PartitionID
	keySpace  [][]byte
	rangeKeys [][]byte

	fs    *pebbleFuzzFS
	cache *pebble.Cache
	pool  *Pool
	db    *DB

	// Parallel MemDB differential oracle.
	memPool    *MemPool
	memDB      *MemDB
	memHandles map[fuzzGPKey][]*MemPartitionHandle
	memInSync  bool

	// Active handles (up to 2 sibling handles per (g,p)), pinned snapshots & iterators.
	handles map[fuzzGPKey][]*PartitionHandle
	snaps   []*fuzzPinnedSnap
	iters   []*fuzzPinnedIter

	// Ground-truth oracle.
	oracleGroups map[uint32]*fuzzOracleGroup
	oracleParts  map[fuzzGPKey]*fuzzOraclePart
	allFlushed   bool

	// Counters for bounded fault injection (keeps default battery < 3s).
	flushFaultBudget int
	step             int
	valSeq           uint64
}

func newPebblePoolFuzzHarness(t *testing.T, seed int64) *pebblePoolFuzzHarness {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	class := ClassQueue
	if seed%2 == 1 {
		class = ClassKV
	}
	dir := fmt.Sprintf("/fuzz-pool-%d", seed)

	h := &pebblePoolFuzzHarness{
		t:                t,
		seed:             seed,
		rng:              rng,
		trace:            pebblePoolFuzzTraceEnabled(),
		class:            class,
		dir:              dir,
		groups:           []uint32{1, 2},
		parts:            []partition.PartitionID{10, 20, 30},
		handles:          make(map[fuzzGPKey][]*PartitionHandle),
		memHandles:       make(map[fuzzGPKey][]*MemPartitionHandle),
		oracleGroups:     make(map[uint32]*fuzzOracleGroup),
		oracleParts:      make(map[fuzzGPKey]*fuzzOraclePart),
		allFlushed:       true,
		memInSync:        true,
		flushFaultBudget: 2,
	}
	h.buildKeySpace()
	for _, g := range h.groups {
		h.oracleGroups[g] = &fuzzOracleGroup{}
		for _, p := range h.parts {
			h.oracleParts[fuzzGPKey{groupID: g, partID: p}] = newFuzzOraclePart()
		}
	}

	h.fs = newPebbleFuzzFS()
	h.openPool(h.fs)

	mp, err := NewMemPool(class, 1, 512, nil)
	require.NoError(t, err)
	h.memPool = mp
	h.memDB = mp.DBForGroup(1)
	return h
}

func (h *pebblePoolFuzzHarness) buildKeySpace() {
	// Mix Queue v2 key families (0x79, 0x7A, 0x7B, 0x7C), legacy queue prefixes
	// ('i', 'l'), and adversarial boundary keys (all-0x00, all-0xff, short ASCII).
	keys := [][]byte{
		{0x00},
		{0x00, 0x00},
		[]byte("a"),
		[]byte("b"),
		[]byte("k-001"),
		[]byte("k-002"),
		[]byte("k-003"),
		[]byte("k-004"),
		[]byte("k-005"),
		[]byte("k-006"),
		[]byte("k-007"),
		[]byte("k-008"),
		makeQueueV2OrderKey(1, 100, 1),
		makeQueueV2OrderKey(1, 200, 2),
		makeQueueV2OrderKey(2, 100, 3),
		makeQueueV2OrderKey(math.MaxUint64, 50, 4),
		makeQueueV2EligibilityKey(100, 1),
		makeQueueV2EligibilityKey(200, 2),
		makeQueueV2ItemKey(1, 10, 1),
		makeQueueV2ItemKey(1, 10, 2),
		makeQueueV2ItemKey(2, 20, 1),
		makeQueueV2MetaKey(1),
		makeQueueV2MetaKey(2),
		append([]byte{'i'}, bytes.Repeat([]byte{0x11}, 24)...),
		append([]byte{'l'}, bytes.Repeat([]byte{0xff}, 32)...),
		{0xff, 0xfe},
		{0xff, 0xff, 0xff},
	}
	slices.SortFunc(keys, bytes.Compare)
	h.keySpace = keys
	h.rangeKeys = keys
}

func (h *pebblePoolFuzzHarness) openPool(fs *pebbleFuzzFS) {
	h.t.Helper()
	cache := pebble.NewCache(4 << 20)
	pool, err := Open(PoolConfig{
		Dir:                h.dir,
		FS:                 fs,
		Class:              h.class,
		NumDBs:             1,
		Cache:              cache,
		MemTableBytes:      1 << 20,
		TinyIngestMaxBytes: 512,
		DisableAutoReclaim: true,
	})
	require.NoError(h.t, err, "seed=%d step=%d Open failed", h.seed, h.step)
	h.fs = fs
	h.cache = cache
	h.pool = pool
	h.db = pool.DBForGroup(1)
}

func (h *pebblePoolFuzzHarness) closeAllOpenResources() {
	for _, s := range h.snaps {
		_ = s.snap.Close()
		if s.memSnap != nil {
			_ = s.memSnap.Close()
		}
	}
	h.snaps = nil

	for _, it := range h.iters {
		_ = it.iter.Close()
	}
	h.iters = nil

	for gp, hs := range h.handles {
		for _, ph := range hs {
			_ = ph.Close()
		}
		delete(h.handles, gp)
	}
}

func (h *pebblePoolFuzzHarness) closeMemHandles() {
	for gp, hs := range h.memHandles {
		for _, mh := range hs {
			_ = mh.Close()
		}
		delete(h.memHandles, gp)
	}
}

func (h *pebblePoolFuzzHarness) closePool() {
	h.closeAllOpenResources()
	if h.pool != nil {
		require.NoError(h.t, h.pool.Close())
		h.pool = nil
		h.db = nil
	}
	if h.cache != nil {
		h.cache.Unref()
		h.cache = nil
	}
}

func (h *pebblePoolFuzzHarness) cleanup() {
	h.closePool()
	h.closeMemHandles()
	if h.memPool != nil {
		_ = h.memPool.Close()
		h.memPool = nil
		h.memDB = nil
	}
}

func (h *pebblePoolFuzzHarness) logf(format string, args ...any) {
	if h.trace {
		h.t.Logf("[seed=%d step=%d] "+format, append([]any{h.seed, h.step}, args...)...)
	}
}

func (h *pebblePoolFuzzHarness) pickGP() fuzzGPKey {
	return fuzzGPKey{
		groupID: h.groups[h.rng.Intn(len(h.groups))],
		partID:  h.parts[h.rng.Intn(len(h.parts))],
	}
}

func (h *pebblePoolFuzzHarness) pickKey() []byte {
	return slices.Clone(h.keySpace[h.rng.Intn(len(h.keySpace))])
}

func (h *pebblePoolFuzzHarness) nextVal(large bool) []byte {
	h.valSeq++
	sz := 16 + h.rng.Intn(48)
	if large {
		sz = 256 + h.rng.Intn(256)
	}
	b := make([]byte, sz)
	binary.BigEndian.PutUint64(b[:8], h.valSeq)
	fill := byte('a' + (h.valSeq % 26))
	for i := 8; i < len(b); i++ {
		b[i] = fill
	}
	return b
}

func (h *pebblePoolFuzzHarness) nextGroupLSN(g uint32) uint64 {
	og := h.oracleGroups[g]
	og.liveLSN += uint64(1 + h.rng.Intn(3))
	return og.liveLSN
}

func (h *pebblePoolFuzzHarness) markOracleFlushed() {
	for _, og := range h.oracleGroups {
		if og.liveLSN > og.durableLSN {
			og.durableLSN = og.liveLSN
		}
	}
	for _, op := range h.oracleParts {
		op.durableExists = op.exists
		op.durableMeta = op.meta
		op.durableKV = cloneKVMap(op.kv)
		if op.maxLiveReclaimedBelow > op.maxDurableReclaimedBelow {
			op.maxDurableReclaimedBelow = op.maxLiveReclaimedBelow
		}
		clear(op.dirtyKeys)
	}
	h.allFlushed = true
}

func (h *pebblePoolFuzzHarness) dropHandlesFor(gp fuzzGPKey) {
	for _, ph := range h.handles[gp] {
		_ = ph.Close()
	}
	delete(h.handles, gp)
	for _, mh := range h.memHandles[gp] {
		_ = mh.Close()
	}
	delete(h.memHandles, gp)
}

func (h *pebblePoolFuzzHarness) ensureHandle(gp fuzzGPKey) (*PartitionHandle, *MemPartitionHandle) {
	h.t.Helper()
	hs := h.handles[gp]
	if len(hs) == 0 {
		ph, err := h.db.OpenPartition(gp.groupID, gp.partID)
		require.NoError(h.t, err, "seed=%d step=%d OpenPartition(%d,%d)", h.seed, h.step, gp.groupID, gp.partID)
		h.handles[gp] = []*PartitionHandle{ph}
		hs = h.handles[gp]
	}
	idx := h.rng.Intn(len(hs))
	ph := hs[idx]

	var mh *MemPartitionHandle
	if h.memInSync {
		mhs := h.memHandles[gp]
		if len(mhs) == 0 {
			var err error
			mh, err = h.memDB.OpenPartition(gp.groupID, gp.partID)
			require.NoError(h.t, err, "seed=%d step=%d MemDB.OpenPartition(%d,%d)", h.seed, h.step, gp.groupID, gp.partID)
			h.memHandles[gp] = []*MemPartitionHandle{mh}
			mhs = h.memHandles[gp]
		}
		if idx < len(mhs) {
			mh = mhs[idx]
		} else {
			mh = mhs[0]
		}
	}
	return ph, mh
}

func (h *pebblePoolFuzzHarness) resyncMemDBFromPebble(raw rawPebbleDump) {
	h.t.Helper()
	h.closeMemHandles()
	for _, s := range h.snaps {
		if s.memSnap != nil {
			_ = s.memSnap.Close()
			s.memSnap = nil
		}
	}
	if h.memPool != nil {
		_ = h.memPool.Close()
	}
	mp, err := NewMemPool(h.class, 1, 512, nil)
	require.NoError(h.t, err)
	h.memPool = mp
	h.memDB = mp.DBForGroup(1)

	// Reconstruct durable MemDB state matching raw Pebble exactly.
	ctx := context.Background()
	for gid, gm := range raw.groupMeta {
		require.NoError(h.t, h.memDB.SetGroupAppliedLSN(gid, gm.AppliedGroupLSN))
	}
	for gp, pm := range raw.partMeta {
		if pm.State == StateDeleted {
			if pm.ReclaimedBelowEpoch > 0 {
				require.NoError(h.t, h.memDB.RecordPartitionTombstone(ctx, gp.groupID, gp.partID, pm.ReclaimedBelowEpoch))
			}
			continue
		}
		kvs := raw.dataByInc[incKey{partID: gp.partID, inc: pm.Incarnation}]
		entries := make([]Entry, 0, len(kvs))
		for k, v := range kvs {
			entries = append(entries, Entry{Key: []byte(k), Value: slices.Clone(v)})
		}
		slices.SortFunc(entries, func(a, b Entry) int { return bytes.Compare(a.Key, b.Key) })
		_, err := ImportMemPartition(ctx, h.memDB, gp.groupID, gp.partID, pm, NewSliceEntryIterator(entries))
		require.NoError(h.t, err)
	}
	require.NoError(h.t, h.memDB.FlushContext(ctx))
	h.memInSync = true
}

// assertPebblePoolInvariants enforces all 6 required per-step raw-storage
// invariants against the live Pebble DB, the ground-truth oracle, open
// snapshots, and (when in sync) the parallel MemDB differential oracle.
func (h *pebblePoolFuzzHarness) assertPebblePoolInvariants(ctxMsg string) {
	h.t.Helper()
	raw := assertRawStructuralInvariants(h.t, h.fs, h.db, false, fmt.Sprintf("seed=%d step=%d %s", h.seed, h.step, ctxMsg))

	// Invariant #4: [0x00][groupID] LSN matches oracle & never regresses.
	for _, g := range h.groups {
		og := h.oracleGroups[g]
		gm, found := raw.groupMeta[g]
		if og.liveLSN == 0 {
			if found {
				require.Zero(h.t, gm.AppliedGroupLSN, "seed=%d step=%d %s: unexpected non-zero group LSN", h.seed, h.step, ctxMsg)
			}
		} else {
			require.True(h.t, found, "seed=%d step=%d %s: missing [0x00][%d] GroupMeta", h.seed, h.step, ctxMsg, g)
			require.Equal(h.t, og.liveLSN, gm.AppliedGroupLSN,
				"seed=%d step=%d %s: Invariant #4 [0x00][%d] LSN mismatch/regression", h.seed, h.step, ctxMsg, g)
			require.GreaterOrEqual(h.t, gm.AppliedGroupLSN, og.durableLSN,
				"seed=%d step=%d %s: Invariant #4 [0x00][%d] regressed below durableLSN", h.seed, h.step, ctxMsg, g)
		}
		cached, err := h.db.CachedGroupAppliedLSN(g)
		require.NoError(h.t, err)
		require.Equal(h.t, og.liveLSN, cached,
			"seed=%d step=%d %s: CachedGroupAppliedLSN(%d) diverged from raw [0x00]", h.seed, h.step, ctxMsg, g)
	}

	// Invariants #1 & #4: every (g,p) metadata and live [0x03][partID][inc] KV map match oracle 1-to-1.
	for _, g := range h.groups {
		for _, p := range h.parts {
			gp := fuzzGPKey{groupID: g, partID: p}
			op := h.oracleParts[gp]
			pm, found := raw.partMeta[gp]

			require.Equal(h.t, op.exists, found,
				"seed=%d step=%d %s: [0x01](%d,%d) existence mismatch", h.seed, h.step, ctxMsg, g, p)
			if !op.exists {
				continue
			}

			// Check monotonic floors on [0x01].
			require.GreaterOrEqual(h.t, pm.ReclaimedBelowEpoch, op.maxLiveReclaimedBelow,
				"seed=%d step=%d %s: Invariant #4 (%d,%d) ReclaimedBelowEpoch regressed (%d < %d)",
				h.seed, h.step, ctxMsg, g, p, pm.ReclaimedBelowEpoch, op.maxLiveReclaimedBelow)
			require.GreaterOrEqual(h.t, pm.ReclaimedBelowEpoch, op.maxDurableReclaimedBelow,
				"seed=%d step=%d %s: Invariant #4 (%d,%d) ReclaimedBelowEpoch regressed below durable (%d < %d)",
				h.seed, h.step, ctxMsg, g, p, pm.ReclaimedBelowEpoch, op.maxDurableReclaimedBelow)

			require.Equal(h.t, op.meta.State, pm.State,
				"seed=%d step=%d %s: (%d,%d) State mismatch", h.seed, h.step, ctxMsg, g, p)
			require.Equal(h.t, op.meta.Incarnation, pm.Incarnation,
				"seed=%d step=%d %s: (%d,%d) Incarnation mismatch", h.seed, h.step, ctxMsg, g, p)
			require.Equal(h.t, op.meta.OwnershipEpoch, pm.OwnershipEpoch,
				"seed=%d step=%d %s: (%d,%d) OwnershipEpoch mismatch", h.seed, h.step, ctxMsg, g, p)
			require.Equal(h.t, op.meta.AppliedPartitionSeq, pm.AppliedPartitionSeq,
				"seed=%d step=%d %s: (%d,%d) AppliedPartitionSeq mismatch", h.seed, h.step, ctxMsg, g, p)
			require.Equal(h.t, op.meta.ReclaimedBelowEpoch, pm.ReclaimedBelowEpoch,
				"seed=%d step=%d %s: (%d,%d) ReclaimedBelowEpoch mismatch", h.seed, h.step, ctxMsg, g, p)

			if pm.State != StateDeleted {
				require.GreaterOrEqual(h.t, pm.OwnershipEpoch, op.maxLiveEpoch,
					"seed=%d step=%d %s: Invariant #4 (%d,%d) OwnershipEpoch regressed", h.seed, h.step, ctxMsg, g, p)
				if pm.Incarnation == op.liveSeqInc {
					require.GreaterOrEqual(h.t, pm.AppliedPartitionSeq, op.maxLiveSeq,
						"seed=%d step=%d %s: Invariant #4 (%d,%d) AppliedPartitionSeq regressed", h.seed, h.step, ctxMsg, g, p)
				}

				// Raw [0x03][partID][inc] KV bijection with oracle!
				ik := incKey{partID: p, inc: pm.Incarnation}
				gotKV := raw.dataByInc[ik]
				require.Equal(h.t, len(op.kv), len(gotKV),
					"seed=%d step=%d %s: Invariant #1 (%d,%d) inc=%d key count mismatch (oracle=%d raw=%d)",
					h.seed, h.step, ctxMsg, g, p, pm.Incarnation, len(op.kv), len(gotKV))
				for k, wantV := range op.kv {
					gotV, ok := gotKV[k]
					require.True(h.t, ok, "seed=%d step=%d %s: Invariant #1 (%d,%d) lost key %x",
						h.seed, h.step, ctxMsg, g, p, []byte(k))
					require.Equal(h.t, wantV, gotV, "seed=%d step=%d %s: Invariant #1 (%d,%d) value mismatch for key %x",
						h.seed, h.step, ctxMsg, g, p, []byte(k))
				}

				// Also cross-check via PartitionHandle iterator if a handle is open.
				if hs := h.handles[gp]; len(hs) > 0 {
					it, err := hs[0].NewIter(nil, nil)
					require.NoError(h.t, err)
					seen := 0
					for ok := it.First(); ok; ok = it.Next() {
						lk := string(it.LogicalKey())
						wantV, exists := op.kv[lk]
						require.True(h.t, exists, "seed=%d step=%d %s: handle iter saw unexpected/bleed key %x on (%d,%d)",
							h.seed, h.step, ctxMsg, it.LogicalKey(), g, p)
						require.Equal(h.t, wantV, it.Value())
						seen++
					}
					require.NoError(h.t, it.Error())
					require.NoError(h.t, it.Close())
					require.Equal(h.t, len(op.kv), seen)
				}
			}

			// Parallel MemDB differential parity check.
			if h.memInSync {
				mpm, mFound, err := h.memDB.ReadPartitionMeta(g, p)
				require.NoError(h.t, err)
				if op.exists && op.meta.State != StateDeleted {
					require.True(h.t, mFound, "seed=%d step=%d %s: MemDB missing live (%d,%d)", h.seed, h.step, ctxMsg, g, p)
					require.Equal(h.t, pm.State, mpm.State, "seed=%d step=%d %s: MemDB State mismatch (%d,%d)", h.seed, h.step, ctxMsg, g, p)
					require.Equal(h.t, pm.OwnershipEpoch, mpm.OwnershipEpoch, "seed=%d step=%d %s: MemDB Epoch mismatch (%d,%d)", h.seed, h.step, ctxMsg, g, p)
					require.Equal(h.t, pm.AppliedPartitionSeq, mpm.AppliedPartitionSeq, "seed=%d step=%d %s: MemDB Seq mismatch (%d,%d)", h.seed, h.step, ctxMsg, g, p)
					require.Equal(h.t, pm.ReclaimedBelowEpoch, mpm.ReclaimedBelowEpoch, "seed=%d step=%d %s: MemDB ReclaimedBelowEpoch mismatch (%d,%d)", h.seed, h.step, ctxMsg, g, p)

					mh, err := h.memDB.OpenPartition(g, p)
					require.NoError(h.t, err)
					mit, err := mh.NewIter(nil, nil)
					require.NoError(h.t, err)
					mSeen := 0
					for ok := mit.First(); ok; ok = mit.Next() {
						lk := string(mit.LogicalKey())
						wantV, ok := op.kv[lk]
						require.True(h.t, ok, "seed=%d step=%d %s: MemDB extra key %x on (%d,%d)", h.seed, h.step, ctxMsg, mit.LogicalKey(), g, p)
						require.Equal(h.t, wantV, mit.Value())
						mSeen++
					}
					require.NoError(h.t, mit.Close())
					require.NoError(h.t, mh.Close())
					require.Equal(h.t, len(op.kv), mSeen, "seed=%d step=%d %s: MemDB key count mismatch (%d,%d)", h.seed, h.step, ctxMsg, g, p)
				} else if op.exists && op.meta.State == StateDeleted && mFound {
					require.Equal(h.t, StateDeleted, mpm.State, "seed=%d step=%d %s: MemDB should be deleted (%d,%d)", h.seed, h.step, ctxMsg, g, p)
					require.Equal(h.t, pm.ReclaimedBelowEpoch, mpm.ReclaimedBelowEpoch, "seed=%d step=%d %s: MemDB tombstone epoch mismatch (%d,%d)", h.seed, h.step, ctxMsg, g, p)
				}
			}
		}
	}

	// Verify pinned snapshots still read their exact snapshot-cut data & meta!
	for _, s := range h.snaps {
		it, err := s.snap.NewIter(nil, nil)
		require.NoError(h.t, err, "seed=%d step=%d %s: pinned snap NewIter failed", h.seed, h.step, ctxMsg)
		gotCount := 0
		for ok := it.First(); ok; ok = it.Next() {
			wantV, exists := s.wantKV[string(it.LogicalKey())]
			require.True(h.t, exists, "seed=%d step=%d %s: pinned snap saw unexpected key %x", h.seed, h.step, ctxMsg, it.LogicalKey())
			require.Equal(h.t, wantV, it.Value(), "seed=%d step=%d %s: pinned snap value drift", h.seed, h.step, ctxMsg)
			gotCount++
		}
		require.NoError(h.t, it.Error())
		require.NoError(h.t, it.Close())
		require.Equal(h.t, len(s.wantKV), gotCount, "seed=%d step=%d %s: pinned snap key count drift", h.seed, h.step, ctxMsg)

		gotMeta, err := s.snap.ReadMeta()
		require.NoError(h.t, err)
		require.Equal(h.t, s.wantMeta.Incarnation, gotMeta.Incarnation)
		require.Equal(h.t, s.wantMeta.AppliedPartitionSeq, gotMeta.AppliedPartitionSeq)
	}
}

// --- Fuzzer Step Actions ---

func (h *pebblePoolFuzzHarness) opCreateOrOpen(ctx context.Context) {
	gp := h.pickGP()
	op := h.oracleParts[gp]

	// If already live: open a sibling handle (up to 2) or verify CreatePartition fails with ErrPartitionExists.
	if op.exists && op.meta.State != StateDeleted {
		if len(h.handles[gp]) < 2 && h.rng.Intn(3) != 0 {
			var (
				ph  *PartitionHandle
				mh  *MemPartitionHandle
				err error
			)
			if h.rng.Intn(2) == 0 {
				ph, err = h.db.OpenPartition(gp.groupID, gp.partID)
				require.NoError(h.t, err)
				if h.memInSync {
					mh, err = h.memDB.OpenPartition(gp.groupID, gp.partID)
					require.NoError(h.t, err)
				}
			} else {
				ph, err = h.db.OpenOrCreatePartition(ctx, gp.groupID, gp.partID, op.meta.OwnershipEpoch)
				require.NoError(h.t, err)
				if h.memInSync {
					mh, err = h.memDB.OpenOrCreatePartition(ctx, gp.groupID, gp.partID, op.meta.OwnershipEpoch)
					require.NoError(h.t, err)
				}
			}
			require.Equal(h.t, op.meta.Incarnation, ph.Incarnation())
			h.handles[gp] = append(h.handles[gp], ph)
			if h.memInSync {
				h.memHandles[gp] = append(h.memHandles[gp], mh)
			}
			h.logf("OpenSibling(%d,%d) inc=%d totalHandles=%d", gp.groupID, gp.partID, ph.Incarnation(), len(h.handles[gp]))
		} else {
			_, err := h.db.CreatePartition(ctx, gp.groupID, gp.partID, op.meta.OwnershipEpoch+1)
			require.ErrorIs(h.t, err, ErrPartitionExists)
			if h.memInSync {
				_, merr := h.memDB.CreatePartition(ctx, gp.groupID, gp.partID, op.meta.OwnershipEpoch+1)
				require.ErrorIs(h.t, merr, ErrPartitionExists)
			}
		}
		return
	}

	epoch := max(uint64(1), op.maxLiveReclaimedBelow+1)
	if op.exists && op.meta.OwnershipEpoch >= epoch {
		epoch = op.meta.OwnershipEpoch + 1
	}

	var (
		ph  *PartitionHandle
		mh  *MemPartitionHandle
		err error
	)
	useOpenOrCreate := h.rng.Intn(2) == 0
	if useOpenOrCreate {
		ph, err = h.db.OpenOrCreatePartition(ctx, gp.groupID, gp.partID, epoch)
		require.NoError(h.t, err)
		if h.memInSync {
			mh, err = h.memDB.OpenOrCreatePartition(ctx, gp.groupID, gp.partID, epoch)
			require.NoError(h.t, err)
		}
	} else {
		ph, err = h.db.CreatePartition(ctx, gp.groupID, gp.partID, epoch)
		require.NoError(h.t, err)
		if h.memInSync {
			mh, err = h.memDB.CreatePartition(ctx, gp.groupID, gp.partID, epoch)
			require.NoError(h.t, err)
		}
	}

	meta := ph.Meta()
	op.exists = true
	op.meta = meta
	op.kv = make(map[string][]byte)
	if meta.ReclaimedBelowEpoch > op.maxLiveReclaimedBelow {
		op.maxLiveReclaimedBelow = meta.ReclaimedBelowEpoch
	}
	op.maxLiveEpoch = meta.OwnershipEpoch
	op.maxLiveSeq = meta.AppliedPartitionSeq
	op.liveSeqInc = meta.Incarnation
	h.allFlushed = false

	h.dropHandlesFor(gp)
	h.handles[gp] = []*PartitionHandle{ph}
	if h.memInSync {
		h.memHandles[gp] = []*MemPartitionHandle{mh}
	}
	h.logf("Create(%d,%d) openOrCreate=%v inc=%d epoch=%d", gp.groupID, gp.partID, useOpenOrCreate, meta.Incarnation, epoch)

	// P0-1 direct adversarial sequence: immediate non-overlapping IngestSortedSST
	// BEFORE any Flush, optionally followed immediately by a power-loss crash!
	if h.rng.Intn(3) == 0 {
		entries := h.makeRandomSortedEntries(3+h.rng.Intn(5), false)
		st, err := ph.IngestSortedSST(ctx, NewSliceEntryIterator(entries), IngestOptions{MaxSSTBytes: 256})
		require.NoError(h.t, err)
		require.True(h.t, st.Committed)
		for _, e := range entries {
			op.kv[string(e.Key)] = slices.Clone(e.Value)
			op.dirtyKeys[string(e.Key)] = struct{}{}
		}
		if h.memInSync {
			mst, merr := mh.IngestSortedSST(ctx, NewSliceEntryIterator(entries), IngestOptions{MaxSSTBytes: 256})
			require.NoError(h.t, merr)
			require.True(h.t, mst.Committed)
		}
		h.logf("ImmediateNonOverlapIngest(%d,%d) inc=%d keys=%d memOverlaps=%d",
			gp.groupID, gp.partID, meta.Incarnation, len(entries), st.MemtableOverlaps)
		h.assertPebblePoolInvariants("after-immediate-ingest")

		if h.rng.Intn(2) == 0 {
			h.logf("Triggering P0-1 crash right after Create+IngestSortedSST (before Flush)")
			h.opPowerLossCrash(ctx, false)
		}
	}
}

func (h *pebblePoolFuzzHarness) opApply(ctx context.Context) {
	gp, ok := h.pickLiveGP()
	if !ok {
		h.opCreateOrOpen(ctx)
		return
	}
	op := h.oracleParts[gp]
	ph, mh := h.ensureHandle(gp)

	// If frozen, verify Apply rejects with ErrPartitionFrozen (including via sibling handle!).
	if op.meta.State == StateFrozen {
		k := h.pickKey()
		v := h.nextVal(false)
		err := ph.Apply(func(w *PartitionWriter) error {
			return w.Set(k, v)
		}, PartitionMeta{}, 0)
		require.ErrorIs(h.t, err, ErrPartitionFrozen,
			"seed=%d step=%d frozen partition (%d,%d) accepted Apply via handle (sibling check)",
			h.seed, h.step, gp.groupID, gp.partID)
		if h.memInSync {
			merr := mh.Apply(func(w *MemPartitionWriter) error {
				return w.Set(k, v)
			}, PartitionMeta{}, 0)
			require.ErrorIs(h.t, merr, ErrPartitionFrozen)
		}
		return
	}

	type mut struct {
		kind  int // 0=Set, 1=Delete, 2=DeleteRange
		k, k2 []byte
		v     []byte
	}
	numMuts := 1 + h.rng.Intn(4)
	muts := make([]mut, 0, numMuts)
	for range numMuts {
		switch h.rng.Intn(10) {
		case 0, 1, 2, 3, 4, 5:
			muts = append(muts, mut{kind: 0, k: h.pickKey(), v: h.nextVal(h.rng.Intn(6) == 0)})
		case 6, 7:
			muts = append(muts, mut{kind: 1, k: h.pickKey()})
		default:
			i1 := h.rng.Intn(len(h.rangeKeys))
			var k2 []byte
			if h.rng.Intn(4) != 0 {
				i2 := i1 + h.rng.Intn(len(h.rangeKeys)-i1)
				k2 = slices.Clone(h.rangeKeys[i2])
			}
			muts = append(muts, mut{kind: 2, k: slices.Clone(h.rangeKeys[i1]), k2: k2})
		}
	}

	// Sometimes pass AppliedPartitionSeq=0 (preserve current, tests sibling handle
	// non-regression!) and sometimes advance it explicitly.
	var nextSeq uint64
	if h.rng.Intn(3) != 0 {
		nextSeq = op.meta.AppliedPartitionSeq + 1
	}
	var glsn uint64
	if h.rng.Intn(2) == 0 {
		glsn = h.nextGroupLSN(gp.groupID)
	}

	applyMeta := PartitionMeta{
		AppliedPartitionSeq: nextSeq,
	}
	if h.rng.Intn(5) == 0 {
		applyMeta.OwnershipEpoch = op.meta.OwnershipEpoch + 1
	}

	err := ph.Apply(func(w *PartitionWriter) error {
		for _, m := range muts {
			switch m.kind {
			case 0:
				if err := w.Set(m.k, m.v); err != nil {
					return err
				}
			case 1:
				if err := w.Delete(m.k); err != nil {
					return err
				}
			case 2:
				if err := w.DeleteRange(m.k, m.k2); err != nil {
					return err
				}
			}
		}
		return nil
	}, applyMeta, glsn)
	require.NoError(h.t, err, "seed=%d step=%d Apply(%d,%d)", h.seed, h.step, gp.groupID, gp.partID)

	if h.memInSync {
		merr := mh.Apply(func(w *MemPartitionWriter) error {
			for _, m := range muts {
				switch m.kind {
				case 0:
					if err := w.Set(m.k, m.v); err != nil {
						return err
					}
				case 1:
					if err := w.Delete(m.k); err != nil {
						return err
					}
				case 2:
					if err := w.DeleteRange(m.k, m.k2); err != nil {
						return err
					}
				}
			}
			return nil
		}, applyMeta, glsn)
		require.NoError(h.t, merr)
	}

	// Apply to oracle.
	for _, m := range muts {
		h.applyOracleMut(op, m.kind, m.k, m.k2, m.v)
	}
	if nextSeq > op.meta.AppliedPartitionSeq {
		op.meta.AppliedPartitionSeq = nextSeq
		op.maxLiveSeq = nextSeq
	}
	if applyMeta.OwnershipEpoch > op.meta.OwnershipEpoch {
		op.meta.OwnershipEpoch = applyMeta.OwnershipEpoch
		op.maxLiveEpoch = applyMeta.OwnershipEpoch
	}
	if glsn > 0 {
		op.meta.AppliedGroupLSN = glsn
	}
	h.allFlushed = false
	h.logf("Apply(%d,%d) muts=%d seq=%d epoch=%d glsn=%d", gp.groupID, gp.partID, len(muts), op.meta.AppliedPartitionSeq, op.meta.OwnershipEpoch, glsn)
}

func (h *pebblePoolFuzzHarness) applyOracleMut(op *fuzzOraclePart, kind int, k, k2, v []byte) {
	switch kind {
	case 0:
		op.kv[string(k)] = slices.Clone(v)
		op.dirtyKeys[string(k)] = struct{}{}
	case 1:
		delete(op.kv, string(k))
		op.dirtyKeys[string(k)] = struct{}{}
	case 2:
		if k2 != nil && bytes.Compare(k, k2) >= 0 {
			return
		}
		for ek := range op.kv {
			eb := []byte(ek)
			if bytes.Compare(eb, k) >= 0 && (k2 == nil || bytes.Compare(eb, k2) < 0) {
				delete(op.kv, ek)
				op.dirtyKeys[ek] = struct{}{}
			}
		}
		for ek := range op.durableKV {
			eb := []byte(ek)
			if bytes.Compare(eb, k) >= 0 && (k2 == nil || bytes.Compare(eb, k2) < 0) {
				op.dirtyKeys[ek] = struct{}{}
			}
		}
	}
}

func (h *pebblePoolFuzzHarness) opApplyGroupBatch() {
	g := h.groups[h.rng.Intn(len(h.groups))]
	var (
		gps      []fuzzGPKey
		pHandles []*PartitionHandle
		mHandles []*MemPartitionHandle
	)
	for _, p := range h.parts {
		gp := fuzzGPKey{groupID: g, partID: p}
		op := h.oracleParts[gp]
		if op.exists && op.meta.State == StateActive {
			ph, mh := h.ensureHandle(gp)
			gps = append(gps, gp)
			pHandles = append(pHandles, ph)
			mHandles = append(mHandles, mh)
		}
	}
	if len(gps) == 0 {
		return
	}
	// Shuffle order to exercise canonical PartitionID lock sorting.
	perm := h.rng.Perm(len(gps))
	shuffledP := make([]*PartitionHandle, len(gps))
	shuffledM := make([]*MemPartitionHandle, len(gps))
	shuffledGP := make([]fuzzGPKey, len(gps))
	for i, idx := range perm {
		shuffledP[i] = pHandles[idx]
		shuffledM[i] = mHandles[idx]
		shuffledGP[i] = gps[idx]
	}

	type partPlan struct {
		gp           fuzzGPKey
		k            []byte
		v            []byte
		del          bool
		explicitMeta bool
	}
	plans := make([]partPlan, len(shuffledGP))
	for i, gp := range shuffledGP {
		plans[i] = partPlan{
			gp:           gp,
			k:            h.pickKey(),
			v:            h.nextVal(false),
			del:          h.rng.Intn(3) == 0,
			explicitMeta: h.rng.Intn(2) == 0,
		}
	}

	glsn := h.nextGroupLSN(g)
	err := h.db.ApplyGroupBatch(g, shuffledP, glsn, func(gw *GroupBatchWriter) error {
		for _, pl := range plans {
			w, err := gw.Partition(pl.gp.partID)
			if err != nil {
				return err
			}
			if pl.del {
				if err := w.Delete(pl.k); err != nil {
					return err
				}
			} else {
				if err := w.Set(pl.k, pl.v); err != nil {
					return err
				}
			}
			if pl.explicitMeta {
				op := h.oracleParts[pl.gp]
				if err := gw.SetMeta(pl.gp.partID, PartitionMeta{
					AppliedPartitionSeq: op.meta.AppliedPartitionSeq + 1,
					OwnershipEpoch:      op.meta.OwnershipEpoch,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	require.NoError(h.t, err, "seed=%d step=%d ApplyGroupBatch(g=%d)", h.seed, h.step, g)

	if h.memInSync {
		memOps := make([]MemGroupPartitionApply, len(plans))
		for i, pl := range plans {
			pl := pl
			op := h.oracleParts[pl.gp]
			memOps[i] = MemGroupPartitionApply{
				Handle: shuffledM[i],
				Meta: PartitionMeta{
					AppliedPartitionSeq: op.meta.AppliedPartitionSeq + 1,
					OwnershipEpoch:      op.meta.OwnershipEpoch,
				},
				Fn: func(w *MemPartitionWriter) error {
					if pl.del {
						return w.Delete(pl.k)
					}
					return w.Set(pl.k, pl.v)
				},
			}
		}
		require.NoError(h.t, h.memDB.ApplyGroupOps(g, glsn, memOps))
	}

	for _, pl := range plans {
		op := h.oracleParts[pl.gp]
		if pl.del {
			h.applyOracleMut(op, 1, pl.k, nil, nil)
		} else {
			h.applyOracleMut(op, 0, pl.k, nil, pl.v)
		}
		op.meta.AppliedPartitionSeq++
		op.maxLiveSeq = op.meta.AppliedPartitionSeq
		op.meta.AppliedGroupLSN = glsn
	}
	h.allFlushed = false
	h.logf("ApplyGroupBatch(g=%d) parts=%d glsn=%d", g, len(plans), glsn)
}

func (h *pebblePoolFuzzHarness) opApplyGroupOps() {
	g := h.groups[h.rng.Intn(len(h.groups))]
	// Occasionally exercise 0-op LSN-only advance.
	if h.rng.Intn(5) == 0 {
		glsn := h.nextGroupLSN(g)
		require.NoError(h.t, h.db.ApplyGroupOps(g, glsn, nil))
		if h.memInSync {
			require.NoError(h.t, h.memDB.ApplyGroupOps(g, glsn, nil))
		}
		h.allFlushed = false
		h.logf("ApplyGroupOps(g=%d, empty) glsn=%d", g, glsn)
		return
	}

	var (
		gps      []fuzzGPKey
		pHandles []*PartitionHandle
		mHandles []*MemPartitionHandle
	)
	for _, p := range h.parts {
		gp := fuzzGPKey{groupID: g, partID: p}
		op := h.oracleParts[gp]
		if op.exists && op.meta.State == StateActive {
			ph, mh := h.ensureHandle(gp)
			gps = append(gps, gp)
			pHandles = append(pHandles, ph)
			mHandles = append(mHandles, mh)
		}
	}
	if len(gps) == 0 {
		return
	}

	perm := h.rng.Perm(len(gps))
	glsn := h.nextGroupLSN(g)
	type opPlan struct {
		gp  fuzzGPKey
		k   []byte
		v   []byte
		del bool
		seq uint64
	}
	plans := make([]opPlan, len(perm))
	dbOps := make([]GroupPartitionApply, len(perm))
	memOps := make([]MemGroupPartitionApply, len(perm))
	for i, idx := range perm {
		gp := gps[idx]
		op := h.oracleParts[gp]
		pl := opPlan{
			gp:  gp,
			k:   h.pickKey(),
			v:   h.nextVal(false),
			del: h.rng.Intn(3) == 0,
			seq: op.meta.AppliedPartitionSeq + 1,
		}
		plans[i] = pl
		pm := PartitionMeta{AppliedPartitionSeq: pl.seq}
		dbOps[i] = GroupPartitionApply{
			Handle: pHandles[idx],
			Meta:   pm,
			Fn: func(w *PartitionWriter) error {
				if pl.del {
					return w.Delete(pl.k)
				}
				return w.Set(pl.k, pl.v)
			},
		}
		if h.memInSync {
			memOps[i] = MemGroupPartitionApply{
				Handle: mHandles[idx],
				Meta:   pm,
				Fn: func(w *MemPartitionWriter) error {
					if pl.del {
						return w.Delete(pl.k)
					}
					return w.Set(pl.k, pl.v)
				},
			}
		}
	}

	require.NoError(h.t, h.db.ApplyGroupOps(g, glsn, dbOps))
	if h.memInSync {
		require.NoError(h.t, h.memDB.ApplyGroupOps(g, glsn, memOps))
	}

	for _, pl := range plans {
		op := h.oracleParts[pl.gp]
		if pl.del {
			h.applyOracleMut(op, 1, pl.k, nil, nil)
		} else {
			h.applyOracleMut(op, 0, pl.k, nil, pl.v)
		}
		op.meta.AppliedPartitionSeq = pl.seq
		op.maxLiveSeq = pl.seq
		op.meta.AppliedGroupLSN = glsn
	}
	h.allFlushed = false
	h.logf("ApplyGroupOps(g=%d) parts=%d glsn=%d", g, len(plans), glsn)
}

func (h *pebblePoolFuzzHarness) opApplyControlMeta() {
	gp, ok := h.pickLiveGP()
	if !ok {
		return
	}
	op := h.oracleParts[gp]
	ph, mh := h.ensureHandle(gp)

	if op.meta.State == StateActive {
		// Freeze the partition.
		glsn := h.nextGroupLSN(gp.groupID)
		ctrl := PartitionMeta{
			State:       StateFrozen,
			FrozenAtSeq: op.meta.AppliedPartitionSeq,
			FrozenEpoch: op.meta.OwnershipEpoch,
		}
		require.NoError(h.t, ph.ApplyControlMeta(ctrl, glsn))
		if h.memInSync {
			require.NoError(h.t, mh.ApplyControlMeta(ctrl, glsn))
		}
		op.meta.State = StateFrozen
		op.meta.FrozenAtSeq = ctrl.FrozenAtSeq
		op.meta.FrozenEpoch = ctrl.FrozenEpoch
		op.meta.AppliedGroupLSN = glsn
		h.allFlushed = false
		h.logf("ControlMeta Freeze(%d,%d) epoch=%d seq=%d", gp.groupID, gp.partID, op.meta.OwnershipEpoch, op.meta.AppliedPartitionSeq)

		// If a sibling handle exists, immediately verify it rejects Apply with ErrPartitionFrozen!
		for _, sib := range h.handles[gp] {
			err := sib.Apply(func(w *PartitionWriter) error {
				return w.Set([]byte("should-fail"), []byte("nope"))
			}, PartitionMeta{}, 0)
			require.ErrorIs(h.t, err, ErrPartitionFrozen,
				"seed=%d step=%d sibling handle must see StateFrozen on (%d,%d)", h.seed, h.step, gp.groupID, gp.partID)
		}
		return
	}

	// Currently StateFrozen: first verify stale-epoch unfreeze is rejected, then unfreeze with epoch+1.
	staleErr := ph.Unfreeze(op.meta.OwnershipEpoch, 0)
	require.ErrorIs(h.t, staleErr, ErrStaleEpoch)
	if h.memInSync {
		require.ErrorIs(h.t, mh.Unfreeze(op.meta.OwnershipEpoch, 0), ErrStaleEpoch)
	}

	newEpoch := op.meta.OwnershipEpoch + 1
	glsn := h.nextGroupLSN(gp.groupID)
	require.NoError(h.t, ph.Unfreeze(newEpoch, glsn))
	if h.memInSync {
		require.NoError(h.t, mh.Unfreeze(newEpoch, glsn))
	}
	op.meta.State = StateActive
	op.meta.OwnershipEpoch = newEpoch
	op.meta.FrozenAtSeq = 0
	op.meta.FrozenEpoch = 0
	op.meta.AppliedGroupLSN = glsn
	op.maxLiveEpoch = newEpoch
	h.allFlushed = false
	h.logf("ControlMeta Unfreeze(%d,%d) newEpoch=%d", gp.groupID, gp.partID, newEpoch)
}

func (h *pebblePoolFuzzHarness) opRecordPartitionTombstone(ctx context.Context) {
	gp := h.pickGP()
	op := h.oracleParts[gp]

	var targetEpoch uint64
	if h.rng.Intn(4) == 0 && op.maxLiveReclaimedBelow > 1 {
		// Lower epoch: must be a monotonic no-op!
		targetEpoch = op.maxLiveReclaimedBelow - 1
	} else {
		targetEpoch = max(op.maxLiveReclaimedBelow, op.meta.OwnershipEpoch) + uint64(1+h.rng.Intn(3))
	}

	require.NoError(h.t, h.db.RecordPartitionTombstone(ctx, gp.groupID, gp.partID, targetEpoch))
	if h.memInSync {
		require.NoError(h.t, h.memDB.RecordPartitionTombstone(ctx, gp.groupID, gp.partID, targetEpoch))
	}

	if op.exists {
		if targetEpoch > op.meta.ReclaimedBelowEpoch {
			op.meta.ReclaimedBelowEpoch = targetEpoch
			op.maxLiveReclaimedBelow = targetEpoch
			h.allFlushed = false
		}
	} else if targetEpoch > 0 {
		pm, found, err := h.db.ReadPartitionMeta(gp.groupID, gp.partID)
		require.NoError(h.t, err)
		require.True(h.t, found)
		op.exists = true
		op.meta = pm
		op.kv = make(map[string][]byte)
		op.maxLiveReclaimedBelow = pm.ReclaimedBelowEpoch
		h.allFlushed = false
	}
	h.logf("RecordPartitionTombstone(%d,%d) targetEpoch=%d", gp.groupID, gp.partID, targetEpoch)
}

func (h *pebblePoolFuzzHarness) makeRandomSortedEntries(count int, large bool) []Entry {
	perm := h.rng.Perm(len(h.keySpace))
	if count > len(perm) {
		count = len(perm)
	}
	entries := make([]Entry, 0, count)
	for i := range count {
		k := slices.Clone(h.keySpace[perm[i]])
		if len(k) == 0 {
			continue
		}
		entries = append(entries, Entry{
			Key:   k,
			Value: h.nextVal(large),
		})
	}
	slices.SortFunc(entries, func(a, b Entry) int { return bytes.Compare(a.Key, b.Key) })
	return entries
}

func (h *pebblePoolFuzzHarness) opIngestSortedSST(ctx context.Context) {
	gp, ok := h.pickActiveGP()
	if !ok {
		return
	}
	op := h.oracleParts[gp]
	ph, mh := h.ensureHandle(gp)

	// Occasionally inject a temp SST build fault and verify zero leaked temp files & unchanged state.
	if h.rng.Intn(8) == 0 {
		entries := h.makeRandomSortedEntries(4, false)
		h.fs.failNextTmpSST.Store(1)
		st, err := ph.IngestSortedSST(ctx, NewSliceEntryIterator(entries), IngestOptions{MaxSSTBytes: 256})
		require.ErrorIs(h.t, err, errFuzzInjectedTmpSST)
		require.False(h.t, st.Committed)
		assertNoLeakedTempSSTs(h.t, h.fs, h.db)
		h.logf("IngestSortedSST(%d,%d) injected tmp SST error cleanly recovered", gp.groupID, gp.partID)
		return
	}

	entries := h.makeRandomSortedEntries(4+h.rng.Intn(8), h.rng.Intn(3) == 0)
	if len(entries) == 0 {
		return
	}

	var (
		excludeKeys   [][]byte
		excludeRanges []KeyRange
		postDeletes   [][]byte
		applyDelToDB  bool
	)
	if h.rng.Intn(2) == 0 {
		for _, e := range entries {
			if h.rng.Intn(4) == 0 {
				excludeKeys = append(excludeKeys, slices.Clone(e.Key))
			}
		}
	}
	if h.rng.Intn(2) == 0 {
		i1 := h.rng.Intn(len(h.rangeKeys))
		var end []byte
		if h.rng.Intn(3) != 0 {
			i2 := i1 + h.rng.Intn(len(h.rangeKeys)-i1)
			end = slices.Clone(h.rangeKeys[i2])
		}
		excludeRanges = append(excludeRanges, KeyRange{Start: slices.Clone(h.rangeKeys[i1]), End: end})
	}
	if h.rng.Intn(2) == 0 {
		for _, e := range entries {
			if h.rng.Intn(5) == 0 {
				postDeletes = append(postDeletes, slices.Clone(e.Key))
			}
		}
		applyDelToDB = h.rng.Intn(2) == 0
	}

	opts := IngestOptions{
		MaxSSTBytes:               256, // force multi-SST rotation
		ApplyPostBuildDeletesToDB: applyDelToDB,
	}
	if len(excludeKeys) > 0 {
		opts.PostBuildExcludeKeys = func() [][]byte { return excludeKeys }
	}
	if len(excludeRanges) > 0 {
		opts.PostBuildExcludeRanges = func() []KeyRange { return excludeRanges }
	}
	if len(postDeletes) > 0 {
		opts.PostBuildDeletes = func() [][]byte { return postDeletes }
	}

	st, err := ph.IngestSortedSST(ctx, NewSliceEntryIterator(entries), opts)
	require.NoError(h.t, err, "seed=%d step=%d IngestSortedSST(%d,%d)", h.seed, h.step, gp.groupID, gp.partID)
	require.True(h.t, st.Committed)

	if h.memInSync {
		mst, merr := mh.IngestSortedSST(ctx, NewSliceEntryIterator(entries), opts)
		require.NoError(h.t, merr)
		require.True(h.t, mst.Committed)
	}

	// Mirror exact filtering & DB delete semantics on oracle.
	normDel := sortAndDedupKeys(postDeletes)
	normExc := mergeSortedUniqueKeys(sortAndDedupKeys(excludeKeys), normDel)
	normRng := normalizeKeyRanges(excludeRanges)
	isExcluded := func(k []byte) bool {
		for _, ek := range normExc {
			if bytes.Equal(ek, k) {
				return true
			}
		}
		for _, r := range normRng {
			if bytes.Compare(k, r.Start) >= 0 && (r.End == nil || bytes.Compare(k, r.End) < 0) {
				return true
			}
		}
		return false
	}
	for _, e := range entries {
		if isExcluded(e.Key) {
			continue
		}
		op.kv[string(e.Key)] = slices.Clone(e.Value)
		op.dirtyKeys[string(e.Key)] = struct{}{}
	}
	if applyDelToDB {
		for _, dk := range normDel {
			delete(op.kv, string(dk))
			op.dirtyKeys[string(dk)] = struct{}{}
		}
	}
	if st.MemtableOverlaps > 0 || (applyDelToDB && len(normDel) > 0) {
		if h.memInSync {
			require.NoError(h.t, h.memDB.FlushContext(ctx))
		}
		h.markOracleFlushed()
	}
	h.logf("IngestSortedSST(%d,%d) entries=%d kept=%d filtered=%d memOverlaps=%d applyDelDB=%v",
		gp.groupID, gp.partID, len(entries), st.KeyCount, st.FilteredDeletes, st.MemtableOverlaps, applyDelToDB)
}

func (h *pebblePoolFuzzHarness) opPartitionImporter(ctx context.Context) {
	gp := h.pickGP()
	op := h.oracleParts[gp]

	imp, err := h.db.NewPartitionImporter(ctx, gp.groupID, gp.partID)
	require.NoError(h.t, err)
	defer func() { _ = imp.Abort() }()

	// NewPartitionImporter flushed the DB when reserving staging incarnation!
	if h.memInSync {
		require.NoError(h.t, h.memDB.FlushContext(ctx))
	}
	h.markOracleFlushed()

	// Choose tiny (<=512B) vs spilled SST (>512B).
	large := h.rng.Intn(2) == 0
	count := 3 + h.rng.Intn(5)
	entries := h.makeRandomSortedEntries(count, large)
	for _, e := range entries {
		require.NoError(h.t, imp.Add(e.Key, e.Value))
	}

	// Action variant: 0 = Abort, 1 = onAfterIngestBeforeActivate crash (if spilled),
	// 2 = transient post-activation flush error + live recovery, 3+ = normal Finish.
	variant := h.rng.Intn(7)
	if variant == 0 {
		require.NoError(h.t, imp.Abort())
		assertNoLeakedTempSSTs(h.t, h.fs, h.db)
		if h.memInSync {
			mImp, merr := h.memDB.NewMemPartitionImporter(ctx, gp.groupID, gp.partID)
			require.NoError(h.t, merr)
			require.NoError(h.t, mImp.Abort())
		}
		h.logf("PartitionImporter.Abort(%d,%d) inc=%d large=%v", gp.groupID, gp.partID, imp.Incarnation(), large)
		return
	}

	epoch := max(uint64(1), op.maxLiveReclaimedBelow+1)
	if op.exists && op.meta.OwnershipEpoch >= epoch {
		epoch = op.meta.OwnershipEpoch + 1
	}
	targetMeta := PartitionMeta{
		State:               StateActive,
		OwnershipEpoch:      epoch,
		AppliedPartitionSeq: uint64(1 + h.rng.Intn(10)),
		ReclaimedBelowEpoch: op.maxLiveReclaimedBelow,
	}

	if variant == 1 && large {
		// Crash right after DB.Ingest and before activation batch!
		var crashedFS *pebbleFuzzFS
		h.db.onAfterIngestBeforeActivate = func() error {
			crashedFS = h.fs.crashClone()
			return errFuzzInjectedHook
		}
		_, ferr := imp.Finish(ctx, targetMeta, ImportOptions{})
		h.db.onAfterIngestBeforeActivate = nil
		require.ErrorIs(h.t, ferr, errFuzzInjectedHook)
		require.NotNil(h.t, crashedFS)
		assertNoLeakedTempSSTs(h.t, h.fs, h.db)
		h.logf("PartitionImporter crash after DB.Ingest before activate (%d,%d) inc=%d", gp.groupID, gp.partID, imp.Incarnation())
		h.recoverFromClonedFS(ctx, crashedFS)
		return
	}

	injectFlushErr := variant == 2 && h.flushFaultBudget > 0
	if injectFlushErr {
		h.flushFaultBudget--
		h.fs.failNextFlushSST.Store(1)
	}

	st, ferr := imp.Finish(ctx, targetMeta, ImportOptions{})
	if injectFlushErr {
		h.fs.failNextFlushSST.Store(0)
		if ferr != nil {
			require.ErrorIs(h.t, ferr, errFuzzInjectedFlushSST)
			h.logf("PartitionImporter.Finish(%d,%d) hit transient post-activation flush error; recovering via FlushContext", gp.groupID, gp.partID)
			// Wait for Pebble background retry to clear and flush cleanly.
			h.retryFlushUntilRecovered(ctx)
			// Re-read committed meta from Pebble to verify activation took effect.
			pm, found, rerr := h.db.ReadPartitionMeta(gp.groupID, gp.partID)
			require.NoError(h.t, rerr)
			require.True(h.t, found)
			require.Equal(h.t, imp.Incarnation(), pm.Incarnation)
			st.Incarnation = pm.Incarnation
		}
	} else {
		require.NoError(h.t, ferr, "seed=%d step=%d PartitionImporter.Finish(%d,%d)", h.seed, h.step, gp.groupID, gp.partID)
	}

	// Mirror onto MemDB.
	if h.memInSync {
		mImp, merr := h.memDB.NewMemPartitionImporter(ctx, gp.groupID, gp.partID)
		require.NoError(h.t, merr)
		for _, e := range entries {
			require.NoError(h.t, mImp.Add(e.Key, e.Value))
		}
		_, merr = mImp.Finish(ctx, targetMeta, ImportOptions{})
		require.NoError(h.t, merr)
	}

	// Old handles for (g,p) are now hidden if an old live incarnation was replaced; verify and drop them.
	if op.exists && op.meta.State != StateDeleted {
		for _, oldH := range h.handles[gp] {
			_, _, gerr := oldH.Get([]byte("a"))
			require.ErrorIs(h.t, gerr, ErrPartitionDeleted,
				"seed=%d step=%d replaced handle on (%d,%d) must return ErrPartitionDeleted", h.seed, h.step, gp.groupID, gp.partID)
		}
	}
	h.dropHandlesFor(gp)

	pm, found, err := h.db.ReadPartitionMeta(gp.groupID, gp.partID)
	require.NoError(h.t, err)
	require.True(h.t, found)
	op.exists = true
	op.meta = pm
	op.kv = make(map[string][]byte, len(entries))
	for _, e := range entries {
		op.kv[string(e.Key)] = slices.Clone(e.Value)
	}
	op.maxLiveEpoch = pm.OwnershipEpoch
	op.maxLiveSeq = pm.AppliedPartitionSeq
	op.liveSeqInc = pm.Incarnation
	if pm.ReclaimedBelowEpoch > op.maxLiveReclaimedBelow {
		op.maxLiveReclaimedBelow = pm.ReclaimedBelowEpoch
	}
	h.markOracleFlushed()
	h.logf("PartitionImporter.Finish(%d,%d) inc=%d keys=%d large=%v injectedFlushErr=%v",
		gp.groupID, gp.partID, st.Incarnation, len(entries), large, injectFlushErr)
}

func (h *pebblePoolFuzzHarness) opSnapshotAndPin() {
	// Release an existing snapshot/iterator half the time if we already hold some.
	if len(h.snaps) > 0 && (len(h.snaps) >= 3 || h.rng.Intn(2) == 0) {
		idx := h.rng.Intn(len(h.snaps))
		s := h.snaps[idx]
		// Spot-check Get on one key before closing.
		for k, wantV := range s.wantKV {
			gotV, ok, err := s.snap.Get([]byte(k))
			require.NoError(h.t, err)
			require.True(h.t, ok)
			require.Equal(h.t, wantV, gotV)
			break
		}
		require.NoError(h.t, s.snap.Close())
		if s.memSnap != nil {
			require.NoError(h.t, s.memSnap.Close())
		}
		h.snaps = slices.Delete(h.snaps, idx, idx+1)
		h.logf("CloseSnapshot(%d,%d) inc=%d remaining=%d", s.gp.groupID, s.gp.partID, s.inc, len(h.snaps))
		return
	}

	gp, ok := h.pickLiveGP()
	if !ok {
		return
	}
	op := h.oracleParts[gp]
	ph, mh := h.ensureHandle(gp)

	snap, err := ph.NewSnapshot()
	require.NoError(h.t, err)
	meta, err := snap.ReadMeta()
	require.NoError(h.t, err)
	require.Equal(h.t, op.meta.Incarnation, meta.Incarnation)

	var mSnap *MemPartitionSnapshot
	if h.memInSync && mh != nil {
		mSnap, err = mh.NewSnapshot()
		require.NoError(h.t, err)
	}

	h.snaps = append(h.snaps, &fuzzPinnedSnap{
		gp:       gp,
		inc:      op.meta.Incarnation,
		snap:     snap,
		memSnap:  mSnap,
		wantMeta: op.meta,
		wantKV:   cloneKVMap(op.kv),
	})
	h.logf("NewSnapshot(%d,%d) inc=%d keys=%d totalSnaps=%d", gp.groupID, gp.partID, op.meta.Incarnation, len(op.kv), len(h.snaps))
}

func (h *pebblePoolFuzzHarness) opHideAndScheduleReclaim(ctx context.Context) {
	gp, ok := h.pickLiveGP()
	if !ok {
		return
	}
	op := h.oracleParts[gp]
	ph, mh := h.ensureHandle(gp)

	epoch1 := max(op.maxLiveReclaimedBelow, op.meta.OwnershipEpoch) + 1
	lsn1 := h.nextGroupLSN(gp.groupID)

	// With flush fault budget remaining, inject a flush error on the first call,
	// then live-retry HideAndScheduleReclaimWithMeta with a HIGHER epoch2 & lsn2!
	if h.flushFaultBudget > 0 && h.rng.Intn(3) == 0 {
		h.flushFaultBudget--
		h.fs.failNextFlushSST.Store(1)
		err := ph.HideAndScheduleReclaimWithMeta(ctx, epoch1, lsn1)
		h.fs.failNextFlushSST.Store(0)
		if err != nil {
			require.ErrorIs(h.t, err, errFuzzInjectedFlushSST)
			epoch2 := epoch1 + 2
			lsn2 := h.nextGroupLSN(gp.groupID)
			h.logf("Hide(%d,%d) hit flush error at (epoch=%d,lsn=%d); retrying with (epoch=%d,lsn=%d)",
				gp.groupID, gp.partID, epoch1, lsn1, epoch2, lsn2)

			h.retryHideUntilRecovered(ctx, ph, epoch2, lsn2)

			if h.memInSync {
				require.NoError(h.t, mh.HideAndScheduleReclaimWithMeta(ctx, epoch2, lsn2))
			}

			// Verify sibling handles are hidden too.
			for _, sib := range h.handles[gp] {
				_, _, gerr := sib.Get([]byte("a"))
				require.ErrorIs(h.t, gerr, ErrPartitionDeleted)
			}
			h.dropHandlesFor(gp)

			pm, found, rerr := h.db.ReadPartitionMeta(gp.groupID, gp.partID)
			require.NoError(h.t, rerr)
			require.True(h.t, found)
			require.Equal(h.t, StateDeleted, pm.State)
			require.GreaterOrEqual(h.t, pm.ReclaimedBelowEpoch, epoch2,
				"seed=%d step=%d Hide flush-failure live retry dropped higher reclaimedBelowEpoch (got %d want >= %d)",
				h.seed, h.step, pm.ReclaimedBelowEpoch, epoch2)
			gm, gFound, gerr := h.db.ReadGroupMeta(gp.groupID)
			require.NoError(h.t, gerr)
			require.True(h.t, gFound)
			require.GreaterOrEqual(h.t, gm.AppliedGroupLSN, lsn2,
				"seed=%d step=%d Hide flush-failure live retry dropped higher groupAppliedLSN (got %d want >= %d)",
				h.seed, h.step, gm.AppliedGroupLSN, lsn2)

			op.meta = pm
			op.kv = make(map[string][]byte)
			op.maxLiveReclaimedBelow = pm.ReclaimedBelowEpoch
			h.markOracleFlushed()
			return
		}
	}

	require.NoError(h.t, ph.HideAndScheduleReclaimWithMeta(ctx, epoch1, lsn1))
	// Idempotent second call on same handle must return nil.
	require.NoError(h.t, ph.HideAndScheduleReclaimWithMeta(ctx, epoch1, lsn1))
	if h.memInSync {
		require.NoError(h.t, mh.HideAndScheduleReclaimWithMeta(ctx, epoch1, lsn1))
	}

	for _, sib := range h.handles[gp] {
		_, _, gerr := sib.Get([]byte("a"))
		require.ErrorIs(h.t, gerr, ErrPartitionDeleted)
	}
	h.dropHandlesFor(gp)

	pm, found, err := h.db.ReadPartitionMeta(gp.groupID, gp.partID)
	require.NoError(h.t, err)
	require.True(h.t, found)
	require.Equal(h.t, StateDeleted, pm.State)
	op.meta = pm
	op.kv = make(map[string][]byte)
	op.maxLiveReclaimedBelow = pm.ReclaimedBelowEpoch
	h.markOracleFlushed()
	h.logf("Hide(%d,%d) inc=%d reclaimedBelow=%d glsn=%d", gp.groupID, gp.partID, pm.Incarnation, epoch1, lsn1)
}

func (h *pebblePoolFuzzHarness) retryFlushUntilRecovered(ctx context.Context) {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		err := h.db.FlushContext(ctx)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("seed=%d step=%d FlushContext did not recover after transient error: %v", h.seed, h.step, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *pebblePoolFuzzHarness) retryHideUntilRecovered(ctx context.Context, ph *PartitionHandle, epoch, lsn uint64) {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		err := ph.HideAndScheduleReclaimWithMeta(ctx, epoch, lsn)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("seed=%d step=%d HideAndScheduleReclaimWithMeta did not recover after transient error: %v", h.seed, h.step, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *pebblePoolFuzzHarness) opRunReclaimOnce(ctx context.Context) {
	compact := h.rng.Intn(3) == 0
	st, err := h.db.RunReclaimOnce(ctx, compact)
	require.NoError(h.t, err, "seed=%d step=%d RunReclaimOnce", h.seed, h.step)
	if h.memInSync {
		_, merr := h.memDB.RunReclaimOnce(ctx, compact)
		require.NoError(h.t, merr)
	}
	if st.Reclaimed > 0 {
		if h.memInSync {
			require.NoError(h.t, h.memDB.FlushContext(ctx))
		}
		h.markOracleFlushed()
	}
	h.logf("RunReclaimOnce(compact=%v) scanned=%d reclaimed=%d skippedPinned=%d skippedActive=%d",
		compact, st.Scanned, st.Reclaimed, st.SkippedPinned, st.SkippedActive)
}

func (h *pebblePoolFuzzHarness) opFlush(ctx context.Context) {
	require.NoError(h.t, h.db.FlushContext(ctx))
	if h.memInSync {
		require.NoError(h.t, h.memDB.FlushContext(ctx))
	}
	h.markOracleFlushed()
	h.logf("FlushContext")
}

func (h *pebblePoolFuzzHarness) opPowerLossCrash(ctx context.Context, allowDoubleCrash bool) {
	crashedFS := h.fs.crashClone()
	h.logf("PowerLossCrash (allFlushed=%v, doubleEligible=%v)", h.allFlushed, allowDoubleCrash)
	h.recoverFromClonedFS(ctx, crashedFS)

	if allowDoubleCrash && h.rng.Intn(2) == 0 {
		// Perform 0..1 quick post-crash op (e.g. RunReclaimOnce or unflushed write) and crash AGAIN!
		switch h.rng.Intn(3) {
		case 0:
			// Immediate back-to-back double crash before any post-crash flush.
		case 1:
			h.opRunReclaimOnce(ctx)
		case 2:
			if _, ok := h.pickActiveGP(); ok {
				h.opApply(ctx)
			}
		}
		crashedFS2 := h.fs.crashClone()
		h.logf("DoublePowerLossCrash (allFlushed=%v)", h.allFlushed)
		h.recoverFromClonedFS(ctx, crashedFS2)
	}
}

func (h *pebblePoolFuzzHarness) recoverFromClonedFS(ctx context.Context, crashedFS *pebbleFuzzFS) {
	h.t.Helper()
	wasAllFlushed := h.allFlushed
	h.closePool()
	h.openPool(crashedFS)

	// Immediately verify ALL raw structural invariants (#2, #3, #5) before any post-crash op!
	raw := assertRawStructuralInvariants(h.t, h.fs, h.db, false, fmt.Sprintf("seed=%d step=%d post-crash", h.seed, h.step))

	// Check durability guarantees (no durable LSN/epoch/seq/KV loss or regression!).
	for _, g := range h.groups {
		og := h.oracleGroups[g]
		var gotLSN uint64
		if gm, ok := raw.groupMeta[g]; ok {
			gotLSN = gm.AppliedGroupLSN
		}
		require.GreaterOrEqual(h.t, gotLSN, og.durableLSN,
			"seed=%d step=%d post-crash: durable [0x00][%d] LSN lost (%d < %d)", h.seed, h.step, g, gotLSN, og.durableLSN)
		require.LessOrEqual(h.t, gotLSN, og.liveLSN,
			"seed=%d step=%d post-crash: [0x00][%d] LSN exceeded live (%d > %d)", h.seed, h.step, g, gotLSN, og.liveLSN)
		if wasAllFlushed {
			require.Equal(h.t, og.liveLSN, gotLSN,
				"seed=%d step=%d post-crash (allFlushed): [0x00][%d] LSN mismatch", h.seed, h.step, g)
		}
		og.liveLSN = gotLSN
		og.durableLSN = gotLSN
	}

	for _, g := range h.groups {
		for _, p := range h.parts {
			gp := fuzzGPKey{groupID: g, partID: p}
			op := h.oracleParts[gp]
			pm, found := raw.partMeta[gp]

			if op.durableExists {
				require.True(h.t, found,
					"seed=%d step=%d post-crash: durable [0x01](%d,%d) vanished", h.seed, h.step, g, p)
				require.GreaterOrEqual(h.t, pm.ReclaimedBelowEpoch, op.maxDurableReclaimedBelow,
					"seed=%d step=%d post-crash: durable ReclaimedBelowEpoch regressed on (%d,%d)", h.seed, h.step, g, p)
				require.GreaterOrEqual(h.t, pm.Incarnation, op.durableMeta.Incarnation,
					"seed=%d step=%d post-crash: durable Incarnation regressed on (%d,%d)", h.seed, h.step, g, p)
			}

			if wasAllFlushed {
				require.Equal(h.t, op.exists, found,
					"seed=%d step=%d post-crash (allFlushed): [0x01](%d,%d) existence mismatch", h.seed, h.step, g, p)
				if found {
					require.Equal(h.t, op.meta.State, pm.State)
					require.Equal(h.t, op.meta.Incarnation, pm.Incarnation)
					require.Equal(h.t, op.meta.OwnershipEpoch, pm.OwnershipEpoch)
					require.Equal(h.t, op.meta.AppliedPartitionSeq, pm.AppliedPartitionSeq)
					require.Equal(h.t, op.meta.ReclaimedBelowEpoch, pm.ReclaimedBelowEpoch)
					if pm.State != StateDeleted {
						gotKV := raw.dataByInc[incKey{partID: p, inc: pm.Incarnation}]
						require.Equal(h.t, len(op.kv), len(gotKV))
						for k, wantV := range op.kv {
							require.Equal(h.t, wantV, gotKV[k])
						}
					}
				}
			} else if found && op.durableExists && pm.Incarnation == op.durableMeta.Incarnation && pm.State != StateDeleted {
				// Same durable incarnation survived: durable unmodified keys must be intact,
				// and monotonic metadata fields must not regress below durable!
				require.GreaterOrEqual(h.t, pm.OwnershipEpoch, op.durableMeta.OwnershipEpoch,
					"seed=%d step=%d post-crash: durable OwnershipEpoch regressed on (%d,%d)", h.seed, h.step, g, p)
				require.GreaterOrEqual(h.t, pm.AppliedPartitionSeq, op.durableMeta.AppliedPartitionSeq,
					"seed=%d step=%d post-crash: durable AppliedPartitionSeq regressed on (%d,%d)", h.seed, h.step, g, p)
				gotKV := raw.dataByInc[incKey{partID: p, inc: pm.Incarnation}]
				for k, durV := range op.durableKV {
					if _, dirty := op.dirtyKeys[k]; !dirty {
						gotV, ok := gotKV[k]
						require.True(h.t, ok, "seed=%d step=%d post-crash: unmodified durable key %x lost on (%d,%d)",
							h.seed, h.step, []byte(k), g, p)
						require.Equal(h.t, durV, gotV, "seed=%d step=%d post-crash: unmodified durable key %x corrupted on (%d,%d)",
							h.seed, h.step, []byte(k), g, p)
					}
				}
			}

			// Resync oracle to verified recovered durable state.
			op.exists = found
			op.durableExists = found
			if found {
				op.meta = pm
				op.durableMeta = pm
				if pm.State != StateDeleted {
					op.kv = cloneKVMap(raw.dataByInc[incKey{partID: p, inc: pm.Incarnation}])
					op.durableKV = cloneKVMap(op.kv)
					op.maxLiveEpoch = pm.OwnershipEpoch
					op.maxLiveSeq = pm.AppliedPartitionSeq
					op.liveSeqInc = pm.Incarnation
				} else {
					op.kv = make(map[string][]byte)
					op.durableKV = make(map[string][]byte)
					op.maxLiveEpoch = 0
					op.maxLiveSeq = 0
					op.liveSeqInc = 0
				}
				if pm.ReclaimedBelowEpoch > op.maxDurableReclaimedBelow {
					op.maxDurableReclaimedBelow = pm.ReclaimedBelowEpoch
				}
				op.maxLiveReclaimedBelow = op.maxDurableReclaimedBelow
			} else {
				op.meta = PartitionMeta{}
				op.durableMeta = PartitionMeta{}
				op.kv = make(map[string][]byte)
				op.durableKV = make(map[string][]byte)
				op.maxLiveEpoch = 0
				op.maxLiveSeq = 0
				op.liveSeqInc = 0
				op.maxLiveReclaimedBelow = op.maxDurableReclaimedBelow
			}
			clear(op.dirtyKeys)
		}
	}
	h.allFlushed = true

	// Crash MemDB too; if allFlushed, verify MemDB.Crash() matches recovered Pebble before resyncing.
	if h.memInSync {
		h.closeMemHandles()
		require.NoError(h.t, h.memDB.Crash())
		if wasAllFlushed {
			for gp, pm := range raw.partMeta {
				if pm.State == StateDeleted {
					continue
				}
				mpm, mFound, err := h.memDB.ReadPartitionMeta(gp.groupID, gp.partID)
				require.NoError(h.t, err)
				require.True(h.t, mFound, "seed=%d step=%d MemDB.Crash() lost flushed partition (%d,%d)", h.seed, h.step, gp.groupID, gp.partID)
				require.Equal(h.t, pm.State, mpm.State)
				require.Equal(h.t, pm.OwnershipEpoch, mpm.OwnershipEpoch)
				require.Equal(h.t, pm.AppliedPartitionSeq, mpm.AppliedPartitionSeq)
			}
		} else {
			h.resyncMemDBFromPebble(raw)
		}
	}
	h.assertPebblePoolInvariants("post-crash-recovered")
}

func (h *pebblePoolFuzzHarness) pickLiveGP() (fuzzGPKey, bool) {
	var live []fuzzGPKey
	for _, g := range h.groups {
		for _, p := range h.parts {
			gp := fuzzGPKey{groupID: g, partID: p}
			if op := h.oracleParts[gp]; op.exists && op.meta.State != StateDeleted {
				live = append(live, gp)
			}
		}
	}
	if len(live) == 0 {
		return fuzzGPKey{}, false
	}
	return live[h.rng.Intn(len(live))], true
}

func (h *pebblePoolFuzzHarness) pickActiveGP() (fuzzGPKey, bool) {
	var active []fuzzGPKey
	for _, g := range h.groups {
		for _, p := range h.parts {
			gp := fuzzGPKey{groupID: g, partID: p}
			if op := h.oracleParts[gp]; op.exists && op.meta.State == StateActive {
				active = append(active, gp)
			}
		}
	}
	if len(active) == 0 {
		return fuzzGPKey{}, false
	}
	return active[h.rng.Intn(len(active))], true
}

func (h *pebblePoolFuzzHarness) runStep(ctx context.Context) {
	roll := h.rng.Intn(100)
	switch {
	case roll < 14:
		h.opCreateOrOpen(ctx)
	case roll < 32:
		h.opApply(ctx)
	case roll < 40:
		h.opApplyGroupBatch()
	case roll < 48:
		h.opApplyGroupOps()
	case roll < 56:
		h.opApplyControlMeta()
	case roll < 61:
		h.opRecordPartitionTombstone(ctx)
	case roll < 71:
		h.opIngestSortedSST(ctx)
	case roll < 79:
		h.opPartitionImporter(ctx)
	case roll < 84:
		h.opSnapshotAndPin()
	case roll < 90:
		h.opHideAndScheduleReclaim(ctx)
	case roll < 94:
		h.opRunReclaimOnce(ctx)
	case roll < 97:
		h.opFlush(ctx)
	default:
		h.opPowerLossCrash(ctx, true)
	}
	h.assertPebblePoolInvariants("end-of-step")
}

// drainAndVerifyResourceReturn implements Invariant #6 (post-drain resource-return gate).
func (h *pebblePoolFuzzHarness) drainAndVerifyResourceReturn(ctx context.Context) {
	h.t.Helper()
	h.logf("DrainAndVerifyResourceReturn begin")

	// 1. Close all snapshots & iterators.
	for _, s := range h.snaps {
		require.NoError(h.t, s.snap.Close())
		if s.memSnap != nil {
			require.NoError(h.t, s.memSnap.Close())
		}
	}
	h.snaps = nil
	for _, it := range h.iters {
		require.NoError(h.t, it.iter.Close())
	}
	h.iters = nil

	// 2. Hide all live partitions and close all handles.
	for _, g := range h.groups {
		entries, err := h.db.ListPartitions(g)
		require.NoError(h.t, err)
		for _, e := range entries {
			gp := fuzzGPKey{groupID: g, partID: e.PartitionID}
			op := h.oracleParts[gp]
			ph, mh := h.ensureHandle(gp)
			epoch := max(op.maxLiveReclaimedBelow, op.meta.OwnershipEpoch) + 1
			lsn := h.nextGroupLSN(g)
			require.NoError(h.t, ph.HideAndScheduleReclaimWithMeta(ctx, epoch, lsn))
			if h.memInSync && mh != nil {
				require.NoError(h.t, mh.HideAndScheduleReclaimWithMeta(ctx, epoch, lsn))
			}
			h.dropHandlesFor(gp)

			pm, found, rerr := h.db.ReadPartitionMeta(g, e.PartitionID)
			require.NoError(h.t, rerr)
			require.True(h.t, found)
			op.meta = pm
			op.kv = make(map[string][]byte)
			op.maxLiveReclaimedBelow = pm.ReclaimedBelowEpoch
			h.markOracleFlushed()
		}
	}
	h.closeAllOpenResources()
	h.closeMemHandles()

	// 3. Reclaim all retired/aborted incarnations physically.
	st, err := h.db.RunReclaimOnce(ctx, true)
	require.NoError(h.t, err)
	require.Zero(h.t, st.SkippedPinned, "seed=%d drain: unexpected SkippedPinned=%d", h.seed, st.SkippedPinned)
	require.Zero(h.t, st.SkippedActive, "seed=%d drain: unexpected SkippedActive=%d", h.seed, st.SkippedActive)
	if h.memInSync {
		_, merr := h.memDB.RunReclaimOnce(ctx, true)
		require.NoError(h.t, merr)
	}

	// 4. Final per-step invariant check + post-drain zero-garbage assertions.
	h.assertPebblePoolInvariants("post-drain")
	raw := dumpRawPebble(h.t, h.db)
	require.Zero(h.t, h.db.PinnedCount(), "seed=%d drain: PinnedCount leaked", h.seed)
	require.Zero(h.t, h.db.ReclaimMetrics().PendingReclaims, "seed=%d drain: PendingReclaims != 0", h.seed)
	require.Empty(h.t, raw.reclaimKeys, "seed=%d drain: leftover [0x02] reclaim keys on disk", h.seed)
	require.Empty(h.t, raw.dataByInc, "seed=%d drain: leftover [0x03] data keys on disk", h.seed)
	assertNoLeakedTempSSTs(h.t, h.fs, h.db)

	// 5. Clean Close().
	h.closePool()
}

// TestPebblePoolCrashAndFaultFuzzer runs an always-on deterministic seed battery
// exercising multi-group, multi-partition, sibling-handle, SST ingest, streaming
// import, snapshots, hides, reclaims, live error retries, and power-loss / double
// crashes with strict per-step raw-storage invariants and post-drain resource return.
func TestPebblePoolCrashAndFaultFuzzer(t *testing.T) {
	seeds := pebblePoolFuzzEnvInt("PEBBLEPOOL_FUZZ_SEEDS", defaultPebblePoolFuzzSeeds)
	steps := pebblePoolFuzzEnvInt("PEBBLEPOOL_FUZZ_STEPS", defaultPebblePoolFuzzSteps)

	for seedIdx := range seeds {
		seed := int64(20261222 + seedIdx*1009)
		t.Run(fmt.Sprintf("seed_%02d", seedIdx), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			h := newPebblePoolFuzzHarness(t, seed)
			defer h.cleanup()

			for step := range steps {
				h.step = step
				h.runStep(ctx)
			}
			h.step = steps
			h.drainAndVerifyResourceReturn(ctx)
		})
	}
}

// --- Below-TLA+ Concurrent -race / -tags=lockrank / -tags=invariants Stress Test ---

// TestPebblePoolConcurrentIngestApplyReclaimRace hammers multiple partitions and
// sibling handles concurrently with Apply, ApplyGroupBatch, ApplyGroupOps,
// IngestSortedSST (with PostBuildExcludeKeys racing Apply deletes), NewSnapshot +
// ReadMeta + Get + NewIter, RecordPartitionTombstone, HideAndScheduleReclaimWithMeta,
// RunReclaimOnce, and FlushContext.
func TestPebblePoolConcurrentIngestApplyReclaimRace(t *testing.T) {
	ctx := context.Background()
	fs := newPebbleFuzzFS()
	cache := pebble.NewCache(16 << 20)
	defer cache.Unref()

	pool, err := Open(PoolConfig{
		Dir:                "/concurrent-race-pool",
		FS:                 fs,
		Class:              ClassQueue,
		NumDBs:             1,
		Cache:              cache,
		MemTableBytes:      1 << 20,
		TinyIngestMaxBytes: 512,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, pool.Close()) }()
	db := pool.DBForGroup(1)

	// Partition 10 (Group 1): dedicated resurrection-check partition (never hidden
	// during the stress window so we can assert zero resurrections across concurrent
	// IngestSortedSST + Apply(Delete) + sibling readers/writers!).
	pResA, err := db.CreatePartition(ctx, 1, 10, 1)
	require.NoError(t, err)
	pResB, err := db.OpenPartition(1, 10)
	require.NoError(t, err)

	// Partitions 20, 30 (Group 1) & 40 (Group 2): churned with Apply, ApplyGroupBatch,
	// ApplyGroupOps, NewSnapshot, HideAndScheduleReclaimWithMeta, OpenOrCreatePartition,
	// RecordPartitionTombstone, RunReclaimOnce, and FlushContext.
	type churnSlot struct {
		mu      sync.Mutex
		groupID uint32
		partID  partition.PartitionID
		epoch   uint64
		hA      *PartitionHandle
		hB      *PartitionHandle
	}
	slots := []*churnSlot{
		{groupID: 1, partID: 20, epoch: 1},
		{groupID: 1, partID: 30, epoch: 1},
		{groupID: 2, partID: 40, epoch: 1},
	}
	for _, sl := range slots {
		hA, cerr := db.CreatePartition(ctx, sl.groupID, sl.partID, sl.epoch)
		require.NoError(t, cerr)
		hB, oerr := db.OpenPartition(sl.groupID, sl.partID)
		require.NoError(t, oerr)
		sl.hA = hA
		sl.hB = hB
	}
	require.NoError(t, db.FlushContext(ctx))

	var (
		delMu             sync.Mutex
		pendingExcludes   [][]byte
		confirmedDeleted  = make(map[string]struct{})
		confirmedDelSlice [][]byte
		confirmedMu       sync.RWMutex
		resurrections     atomic.Int64
		snapCorruptions   atomic.Int64
		unexpectedErrs    atomic.Int64
		firstUnexpected   atomic.Pointer[string]
		stop              atomic.Bool
		groupLSN          [3]atomic.Uint64
		wg                sync.WaitGroup
	)
	recordUnexpected := func(where string, err error) {
		if err == nil ||
			errors.Is(err, ErrPartitionDeleted) ||
			errors.Is(err, ErrPartitionFrozen) ||
			errors.Is(err, ErrIncarnationMismatch) ||
			errors.Is(err, ErrStaleEpoch) ||
			errors.Is(err, ErrPartitionExists) ||
			errors.Is(err, ErrClosed) {
			return
		}
		unexpectedErrs.Add(1)
		msg := fmt.Sprintf("%s: %v", where, err)
		firstUnexpected.CompareAndSwap(nil, &msg)
	}

	const resKeyCount = 256
	resKeys := make([][]byte, resKeyCount)
	for i := range resKeyCount {
		resKeys[i] = makeQueueV2ItemKey(1, uint64(i+1), uint64(i+1))
	}

	// Goroutine 1: IngestSortedSST on pResA with PostBuildExcludeKeys racing Apply(Delete).
	wg.Add(1)
	go func() {
		defer wg.Done()
		round := uint64(0)
		for !stop.Load() {
			round++
			entries := make([]Entry, resKeyCount)
			for i, k := range resKeys {
				v := make([]byte, 32)
				binary.BigEndian.PutUint64(v[:8], round)
				binary.BigEndian.PutUint64(v[8:16], uint64(i))
				entries[i] = Entry{Key: k, Value: v}
			}
			_, err := pResA.IngestSortedSST(ctx, NewSliceEntryIterator(entries), IngestOptions{
				MaxSSTBytes: 2 << 10,
				PostBuildExcludeKeys: func() [][]byte {
					delMu.Lock()
					out := slices.Clone(pendingExcludes)
					delMu.Unlock()
					return out
				},
			})
			recordUnexpected("IngestSortedSST", err)
		}
	}()

	// Goroutine 2: Apply(Delete) on pResA (linearized with PostBuildExcludeKeys via applyMu!).
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewSource(101))
		for !stop.Load() {
			idx := rng.Intn(resKeyCount / 2) // delete keys in first half; never re-insert them
			k := resKeys[idx]
			err := pResA.Apply(func(w *PartitionWriter) error {
				if err := w.Delete(k); err != nil {
					return err
				}
				delMu.Lock()
				pendingExcludes = append(pendingExcludes, k)
				delMu.Unlock()
				return nil
			}, PartitionMeta{}, groupLSN[1].Add(1))
			recordUnexpected("pResA.Apply(Delete)", err)
			if err == nil {
				confirmedMu.Lock()
				if _, dup := confirmedDeleted[string(k)]; !dup {
					confirmedDeleted[string(k)] = struct{}{}
					confirmedDelSlice = append(confirmedDelSlice, k)
				}
				confirmedMu.Unlock()
			}
		}
	}()

	// Goroutine 3: Continuous lock-free reader on sibling handle pResB asserting ZERO resurrections!
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			confirmedMu.RLock()
			n := len(confirmedDelSlice)
			if n == 0 {
				confirmedMu.RUnlock()
				continue
			}
			sample := slices.Clone(confirmedDelSlice[max(0, n-32):])
			confirmedMu.RUnlock()
			for _, k := range sample {
				_, found, err := pResB.Get(k)
				if err != nil {
					recordUnexpected("pResB.Get", err)
					continue
				}
				if found {
					resurrections.Add(1)
				}
			}
		}
	}()

	// Goroutine 4: Concurrent Apply + ApplyGroupBatch + ApplyGroupOps on churned slots (both sibling handles!).
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewSource(202))
		var seq uint64
		for !stop.Load() {
			seq++
			sl := slots[rng.Intn(len(slots))]
			sl.mu.Lock()
			hA, hB := sl.hA, sl.hB
			sl.mu.Unlock()
			if hA == nil || hB == nil {
				continue
			}
			target := hA
			if rng.Intn(2) == 0 {
				target = hB
			}
			k := makeQueueV2OrderKey(uint64(1+rng.Intn(8)), uint64(rng.Intn(500)), seq)
			v := fmt.Appendf(nil, "v-%d", seq)
			err := target.Apply(func(w *PartitionWriter) error {
				if rng.Intn(4) == 0 {
					return w.Delete(k)
				}
				return w.Set(k, v)
			}, PartitionMeta{}, groupLSN[sl.groupID].Add(1))
			recordUnexpected("churn.Apply", err)

			// Multi-partition ApplyGroupBatch / ApplyGroupOps across slots[0] & slots[1] (both group 1).
			if rng.Intn(3) == 0 {
				slots[0].mu.Lock()
				s0 := slots[0].hA
				slots[0].mu.Unlock()
				slots[1].mu.Lock()
				s1 := slots[1].hB
				slots[1].mu.Unlock()
				if s0 != nil && s1 != nil {
					glsn := groupLSN[1].Add(1)
					if rng.Intn(2) == 0 {
						err = db.ApplyGroupBatch(1, []*PartitionHandle{s1, s0}, glsn, func(gw *GroupBatchWriter) error {
							w0, err := gw.Partition(20)
							if err != nil {
								return err
							}
							w1, err := gw.Partition(30)
							if err != nil {
								return err
							}
							if err := w0.Set([]byte("gb-k"), v); err != nil {
								return err
							}
							return w1.Set([]byte("gb-k"), v)
						})
						recordUnexpected("ApplyGroupBatch", err)
					} else {
						err = db.ApplyGroupOps(1, glsn, []GroupPartitionApply{
							{Handle: s1, Fn: func(w *PartitionWriter) error { return w.Set([]byte("go-k"), v) }},
							{Handle: s0, Fn: func(w *PartitionWriter) error { return w.Set([]byte("go-k"), v) }},
						})
						recordUnexpected("ApplyGroupOps", err)
					}
				}
			}
		}
	}()

	// Goroutine 5: Snapshot pinners reading ReadMeta + Get + NewIter while partitions hide/reclaim!
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewSource(303))
		for !stop.Load() {
			sl := slots[rng.Intn(len(slots))]
			sl.mu.Lock()
			h := sl.hB
			sl.mu.Unlock()
			if h == nil {
				continue
			}
			snap, err := h.NewSnapshot()
			if err != nil {
				recordUnexpected("NewSnapshot", err)
				continue
			}
			// Once a snapshot is pinned, ReadMeta & NewIter MUST NEVER fail with ErrPartitionDeleted!
			meta, merr := snap.ReadMeta()
			if merr != nil {
				snapCorruptions.Add(1)
				recordUnexpected("snap.ReadMeta", merr)
				_ = snap.Close()
				continue
			}
			if meta.Incarnation == 0 {
				snapCorruptions.Add(1)
			}
			it, ierr := snap.NewIter(nil, nil)
			if ierr != nil {
				snapCorruptions.Add(1)
				recordUnexpected("snap.NewIter", ierr)
				_ = snap.Close()
				continue
			}
			count := 0
			for ok := it.First(); ok && count < 32; ok = it.Next() {
				_ = it.LogicalKey()
				_ = it.Value()
				count++
			}
			if it.Error() != nil {
				snapCorruptions.Add(1)
				recordUnexpected("snap.Iter.Error", it.Error())
			}
			_ = it.Close()
			_ = snap.Close()
		}
	}()

	// Goroutine 6: Lifecycle churn — HideAndScheduleReclaimWithMeta + RecordPartitionTombstone + OpenOrCreatePartition.
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewSource(404))
		for !stop.Load() {
			sl := slots[rng.Intn(len(slots))]
			sl.mu.Lock()
			oldA, oldB := sl.hA, sl.hB
			sl.epoch++
			nextEpoch := sl.epoch
			sl.mu.Unlock()

			if oldA != nil {
				err := oldA.HideAndScheduleReclaimWithMeta(ctx, nextEpoch, groupLSN[sl.groupID].Add(1))
				recordUnexpected("HideAndScheduleReclaimWithMeta", err)
			}
			err := db.RecordPartitionTombstone(ctx, sl.groupID, sl.partID, nextEpoch+1)
			recordUnexpected("RecordPartitionTombstone", err)

			newA, err := db.OpenOrCreatePartition(ctx, sl.groupID, sl.partID, nextEpoch+2)
			recordUnexpected("OpenOrCreatePartition", err)
			var newB *PartitionHandle
			if err == nil {
				newB, err = db.OpenPartition(sl.groupID, sl.partID)
				recordUnexpected("OpenPartition(sibling)", err)
			}

			sl.mu.Lock()
			sl.hA = newA
			sl.hB = newB
			sl.epoch = nextEpoch + 2
			sl.mu.Unlock()

			if oldA != nil {
				_ = oldA.Close()
			}
			if oldB != nil {
				_ = oldB.Close()
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Goroutine 7: Concurrent RunReclaimOnce + FlushContext.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			_, err := db.RunReclaimOnce(ctx, false)
			recordUnexpected("RunReclaimOnce", err)
			err = db.FlushContext(ctx)
			recordUnexpected("FlushContext", err)
			time.Sleep(2 * time.Millisecond)
		}
	}()

	time.Sleep(350 * time.Millisecond)
	stop.Store(true)
	wg.Wait()

	if p := firstUnexpected.Load(); p != nil {
		t.Fatalf("unexpected concurrent error (%d total): %s", unexpectedErrs.Load(), *p)
	}
	require.Zero(t, resurrections.Load(), "concurrent readers observed resurrected deleted keys")
	require.Zero(t, snapCorruptions.Load(), "pinned snapshots observed corruption or ErrPartitionDeleted")

	// Final check on pResA/pResB: none of confirmedDeleted keys may exist!
	confirmedMu.RLock()
	for ks := range confirmedDeleted {
		_, found, gerr := pResA.Get([]byte(ks))
		require.NoError(t, gerr)
		require.False(t, found, "confirmed-deleted key %x was resurrected", []byte(ks))
	}
	confirmedMu.RUnlock()

	// Check raw structural invariants mid-state before drain.
	assertRawStructuralInvariants(t, fs, db, false, "concurrent-race-post-run")

	// Post-drain cleanup: hide & close every partition, reclaim all, assert zero leftovers!
	require.NoError(t, pResA.HideAndScheduleReclaim(ctx))
	require.NoError(t, pResA.Close())
	require.NoError(t, pResB.Close())
	for _, sl := range slots {
		if sl.hA != nil {
			_ = sl.hA.HideAndScheduleReclaim(ctx)
			require.NoError(t, sl.hA.Close())
		}
		if sl.hB != nil {
			require.NoError(t, sl.hB.Close())
		}
	}

	rst, err := db.RunReclaimOnce(ctx, true)
	require.NoError(t, err)
	require.Zero(t, rst.SkippedPinned)
	require.Zero(t, rst.SkippedActive)

	raw := assertRawStructuralInvariants(t, fs, db, false, "concurrent-race-post-drain")
	require.Zero(t, db.PinnedCount())
	require.Zero(t, db.ReclaimMetrics().PendingReclaims)
	require.Empty(t, raw.reclaimKeys)
	require.Empty(t, raw.dataByInc)
}

// --- QueueComparer & Prefix/Bounds Property Test ---

// TestPebblePoolQueueComparerAndBoundsProperty exhaustively validates Pebble's
// Comparer contract invariants (reflexivity, antisymmetry, transitivity, Equal,
// AbbreviatedKey, Split, ImmediateSuccessor, Separator, Successor) across 1,500+
// adversarial keys AND verifies zero cross-partition bleed across Get, NewIter,
// SeekPrefixGE, and DeleteRange on a real ClassQueue Pebble DB.
func TestPebblePoolQueueComparerAndBoundsProperty(t *testing.T) {
	cmp := QueueComparer
	rng := rand.New(rand.NewSource(20261222))

	keys := make([][]byte, 0, 1600)

	// 1. Fixed adversarial boundary keys.
	keys = append(keys,
		[]byte{},
		[]byte{0x00},
		[]byte{0x01},
		[]byte{0x02},
		[]byte{0x03},
		[]byte{0x04},
		[]byte{0x05},
		[]byte{0xff},
		bytes.Repeat([]byte{0x00}, 17),
		bytes.Repeat([]byte{0x00}, 26),
		bytes.Repeat([]byte{0x00}, 42),
		bytes.Repeat([]byte{0x00}, 50),
		bytes.Repeat([]byte{0xff}, 17),
		bytes.Repeat([]byte{0xff}, 26),
		bytes.Repeat([]byte{0xff}, 42),
		bytes.Repeat([]byte{0xff}, 50),
	)

	// GroupMeta, PartMeta, Reclaim, Counter boundary keys.
	for _, gid := range []uint32{0, 1, 2, math.MaxUint32 - 1, math.MaxUint32} {
		var gk [GroupMetaKeyLen]byte
		keys = append(keys, slices.Clone(EncodeGroupMetaKey(&gk, gid)))
		for _, pid := range []partition.PartitionID{1, 2, math.MaxUint64 - 1, math.MaxUint64} {
			var mk [PartMetaKeyLen]byte
			keys = append(keys, slices.Clone(EncodePartMetaKey(&mk, gid, pid)))
		}
	}
	for _, pid := range []partition.PartitionID{1, 2, math.MaxUint64 - 1, math.MaxUint64} {
		for _, inc := range []uint64{1, 2, math.MaxUint64 - 1} {
			var rk [ReclaimKeyLen]byte
			b, err := EncodeReclaimKey(&rk, pid, inc)
			require.NoError(t, err)
			keys = append(keys, slices.Clone(b))
		}
	}
	keys = append(keys, slices.Clone(counterKey))

	// Data keys across extreme partIDs and incarnations, covering every QueueComparer Split branch.
	partIDs := []partition.PartitionID{1, 2, math.MaxUint64 - 1, math.MaxUint64}
	incs := []uint64{1, 2, math.MaxUint64 - 1}
	legacyPrefixes := []byte{'i', 'g', 'h', 'p', 'q', 's', 't', 'u', 'v', 'w', 'k', 'x', 'l', 'r', 'f', 'm'}

	for _, pid := range partIDs {
		for _, inc := range incs {
			lo, err := DataLowerBound(pid, inc)
			require.NoError(t, err)
			hi, err := DataUpperBound(pid, inc)
			require.NoError(t, err)
			keys = append(keys, lo, hi)
			var pfx [DataPrefixLen]byte
			copy(pfx[:], lo)

			// Queue v2 0x79 (short, exact prefix, full, all-0x00, all-0xff, trailing-0xff carry).
			keys = append(keys,
				EncodeDataKey(nil, pfx, []byte{QueueV2OrderFamily}),
				EncodeDataKey(nil, pfx, []byte{QueueV2OrderFamily, 0xff, 0xff}),
				EncodeDataKey(nil, pfx, append([]byte{QueueV2OrderFamily}, bytes.Repeat([]byte{0x00}, 8)...)),
				EncodeDataKey(nil, pfx, append([]byte{QueueV2OrderFamily}, bytes.Repeat([]byte{0xff}, 8)...)),
				EncodeDataKey(nil, pfx, makeQueueV2OrderKey(0, 0, 0)),
				EncodeDataKey(nil, pfx, makeQueueV2OrderKey(math.MaxUint64, math.MaxUint64, math.MaxUint64)),
				EncodeDataKey(nil, pfx, makeQueueV2OrderKey(0x01020304050607ff, 100, 1)),
			)
			// Queue v2 0x7A (Eligibility).
			keys = append(keys,
				EncodeDataKey(nil, pfx, makeQueueV2EligibilityKey(0, 0)),
				EncodeDataKey(nil, pfx, makeQueueV2EligibilityKey(math.MaxUint64, math.MaxUint64)),
			)
			// Queue v2 0x7B (Item: short, exact prefix, full, all-0x00, all-0xff).
			allFFItem := make([]byte, 1+16+8)
			allFFItem[0] = QueueV2ItemFamily
			for i := 1; i < len(allFFItem); i++ {
				allFFItem[i] = 0xff
			}
			keys = append(keys,
				EncodeDataKey(nil, pfx, []byte{QueueV2ItemFamily, 0x00}),
				EncodeDataKey(nil, pfx, makeQueueV2ItemPrefix(0, 0)),
				EncodeDataKey(nil, pfx, makeQueueV2ItemKey(0, 0, 0)),
				EncodeDataKey(nil, pfx, allFFItem[:1+16]),
				EncodeDataKey(nil, pfx, allFFItem),
			)
			// Queue v2 0x7C (Meta).
			keys = append(keys,
				EncodeDataKey(nil, pfx, makeQueueV2MetaKey(0)),
				EncodeDataKey(nil, pfx, makeQueueV2MetaKey(math.MaxUint64)),
			)
			// Legacy 'l' singleton lock & 'i'..'x' prefixes (short, exact, full, all-0xff).
			keys = append(keys,
				EncodeDataKey(nil, pfx, append([]byte{'l'}, bytes.Repeat([]byte{0xff}, 31)...)), // len 49 (<50)
				EncodeDataKey(nil, pfx, append([]byte{'l'}, bytes.Repeat([]byte{0xff}, 32)...)), // len 50 (==50)
				EncodeDataKey(nil, pfx, append([]byte{'l'}, bytes.Repeat([]byte{0xff}, 40)...)), // len 58 (>50)
				EncodeDataKey(nil, pfx, append([]byte{'i'}, bytes.Repeat([]byte{0xff}, 15)...)), // len 33 (<34)
				EncodeDataKey(nil, pfx, append([]byte{'i'}, bytes.Repeat([]byte{0xff}, 16)...)), // len 34 (==34)
				EncodeDataKey(nil, pfx, append([]byte{'i'}, bytes.Repeat([]byte{0xff}, 24)...)), // len 42 (>34)
			)
		}
	}

	// 2. 1,200+ random adversarial keys across all families & edge lengths.
	for range 1250 {
		switch rng.Intn(5) {
		case 0:
			// Random raw key with bias toward 0x00/0xff.
			ln := rng.Intn(64)
			k := make([]byte, ln)
			for i := range k {
				switch rng.Intn(6) {
				case 0:
					k[i] = 0x00
				case 1:
					k[i] = 0xff
				default:
					k[i] = byte(rng.Intn(256))
				}
			}
			keys = append(keys, k)
		case 1:
			// Random Queue v2 0x79 / 0x7A / 0x7B / 0x7C under random part/inc.
			pid := partIDs[rng.Intn(len(partIDs))]
			inc := incs[rng.Intn(len(incs))]
			lo, _ := DataLowerBound(pid, inc)
			var pfx [DataPrefixLen]byte
			copy(pfx[:], lo)
			fams := []byte{QueueV2GroupFamily, QueueV2OrderFamily, QueueV2EligibilityFamily, QueueV2ItemFamily, QueueV2MetaFamily}
			fam := fams[rng.Intn(len(fams))]
			lk := make([]byte, 1+rng.Intn(40))
			lk[0] = fam
			for i := 1; i < len(lk); i++ {
				switch rng.Intn(5) {
				case 0:
					lk[i] = 0x00
				case 1:
					lk[i] = 0xff
				default:
					lk[i] = byte(rng.Intn(256))
				}
			}
			keys = append(keys, EncodeDataKey(nil, pfx, lk))
		case 2:
			// Random legacy queue prefix key.
			pid := partIDs[rng.Intn(len(partIDs))]
			inc := incs[rng.Intn(len(incs))]
			lo, _ := DataLowerBound(pid, inc)
			var pfx [DataPrefixLen]byte
			copy(pfx[:], lo)
			lk := make([]byte, 1+rng.Intn(44))
			lk[0] = legacyPrefixes[rng.Intn(len(legacyPrefixes))]
			for i := 1; i < len(lk); i++ {
				if rng.Intn(4) == 0 {
					lk[i] = 0xff
				} else {
					lk[i] = byte(rng.Intn(256))
				}
			}
			keys = append(keys, EncodeDataKey(nil, pfx, lk))
		case 3:
			// Share prefix with an existing key to stress Split + Suffix comparisons!
			base := keys[rng.Intn(len(keys))]
			if len(base) > 0 {
				sp := cmp.Split(base)
				ext := make([]byte, sp+rng.Intn(16))
				copy(ext, base[:sp])
				for i := sp; i < len(ext); i++ {
					ext[i] = byte(rng.Intn(256))
				}
				keys = append(keys, ext)
			}
		case 4:
			// ImmediateSuccessor of an existing key's prefix fed back into the corpus!
			base := keys[rng.Intn(len(keys))]
			sp := cmp.Split(base)
			succ := cmp.ImmediateSuccessor(nil, base[:sp])
			keys = append(keys, succ)
		}
	}

	require.GreaterOrEqual(t, len(keys), 1200)

	// Sort & deduplicate using QueueComparer.Compare so we can verify total order properties.
	slices.SortFunc(keys, cmp.Compare)
	uniq := keys[:0]
	for _, k := range keys {
		if len(uniq) == 0 || cmp.Compare(uniq[len(uniq)-1], k) != 0 {
			uniq = append(uniq, k)
		}
	}
	keys = uniq

	// Verify unary & prefix properties on every key.
	for i, a := range keys {
		// Reflexivity & Equal.
		require.Zero(t, cmp.Compare(a, a), "reflexivity failed for key %d (%x)", i, a)
		require.True(t, cmp.Equal(a, a), "Equal reflexivity failed for key %d (%x)", i, a)

		// Split bounds & idempotence.
		sp := cmp.Split(a)
		require.GreaterOrEqual(t, sp, 0)
		require.LessOrEqual(t, sp, len(a))
		pfx := a[:sp]
		require.Equal(t, sp, cmp.Split(pfx), "Split not idempotent on prefix of key %x (sp=%d)", a, sp)

		// ImmediateSuccessor invariants.
		succ := cmp.ImmediateSuccessor(nil, pfx)
		require.Less(t, cmp.Compare(pfx, succ), 0, "ImmediateSuccessor(%x) not > prefix", pfx)
		require.Less(t, cmp.Compare(a, succ), 0, "ImmediateSuccessor(%x) not > full key %x", pfx, a)
		require.Equal(t, len(succ), cmp.Split(succ), "ImmediateSuccessor(%x) = %x is not a prefix", pfx, succ)

		// ImmediateSuccessor must append to non-empty dst without clobbering.
		dstPref := []byte{0xde, 0xad}
		succApp := cmp.ImmediateSuccessor(slices.Clone(dstPref), pfx)
		require.Equal(t, dstPref, succApp[:2])
		require.Equal(t, succ, succApp[2:])

		// Successor invariant.
		s := cmp.Successor(nil, a)
		require.LessOrEqual(t, cmp.Compare(a, s), 0, "Successor(%x) < key", a)

		// Adjacent sorted pair invariants + immediate-successor minimality against next key!
		if i+1 < len(keys) {
			b := keys[i+1]
			require.Less(t, cmp.Compare(a, b), 0, "sorted order violated at %d", i)
			require.Greater(t, cmp.Compare(b, a), 0, "antisymmetry violated at %d", i)
			require.False(t, cmp.Equal(a, b), "Equal false positive at %d", i)
			require.LessOrEqual(t, cmp.AbbreviatedKey(a), cmp.AbbreviatedKey(b), "AbbreviatedKey monotonicity violated at %d", i)

			spB := cmp.Split(b)
			pfxB := b[:spB]
			pfxCmp := cmp.Compare(pfx, pfxB)
			require.LessOrEqual(t, pfxCmp, 0, "Split prefix order violated: a=%x b=%x", a, b)
			if pfxCmp == 0 {
				// Same prefix -> suffix comparers must agree with full Compare.
				require.Equal(t, cmp.Compare(a, b), cmp.ComparePointSuffixes(a[sp:], b[spB:]))
				require.Equal(t, cmp.Compare(a, b), cmp.CompareRangeSuffixes(a[sp:], b[spB:]))
			} else {
				// Distinct prefixes -> ImmediateSuccessor(pfx) MUST be <= b (no key with different prefix can sneak between pfx and succ)!
				require.LessOrEqual(t, cmp.Compare(succ, b), 0,
					"ImmediateSuccessor(%x)=%x skipped over distinct-prefix key %x", pfx, succ, b)
			}

			// Separator invariant: a <= sep < b (Pebble's DefaultComparer.Separator
			// requires non-empty keys).
			if len(a) > 0 && len(b) > 0 {
				sep := cmp.Separator(nil, a, b)
				require.LessOrEqual(t, cmp.Compare(a, sep), 0, "Separator(%x, %x)=%x < a", a, b, sep)
				require.Less(t, cmp.Compare(sep, b), 0, "Separator(%x, %x)=%x >= b", a, b, sep)
			}
		}
	}

	// Random triple transitivity + antisymmetry + Equal checks.
	for range 2000 {
		i := rng.Intn(len(keys))
		j := rng.Intn(len(keys))
		k := rng.Intn(len(keys))
		a, b, c := keys[i], keys[j], keys[k]
		ab := cmp.Compare(a, b)
		ba := cmp.Compare(b, a)
		require.Equal(t, -ab, ba)
		require.Equal(t, ab == 0, cmp.Equal(a, b))
		bc := cmp.Compare(b, c)
		ac := cmp.Compare(a, c)
		if ab <= 0 && bc <= 0 {
			require.LessOrEqual(t, ac, 0, "transitivity violated")
		}
		if ab >= 0 && bc >= 0 {
			require.GreaterOrEqual(t, ac, 0, "transitivity violated")
		}
	}

	// 3. Real ClassQueue DB cross-partition zero-bleed check across extreme IDs!
	ctx := context.Background()
	fs := vfs.NewMem()
	pool, _ := openTestPool(t, ClassQueue, 1, fs, "/queue-comparer-bleed")
	db := pool.DBForGroup(1)

	targets := []fuzzGPKey{
		{groupID: 1, partID: 1},
		{groupID: 1, partID: 2},
		{groupID: 1, partID: math.MaxUint64 - 1},
		{groupID: 1, partID: math.MaxUint64},
		{groupID: math.MaxUint32, partID: 1},
		{groupID: math.MaxUint32, partID: math.MaxUint64},
	}

	handles := make(map[fuzzGPKey]*PartitionHandle, len(targets))
	expected := make(map[fuzzGPKey]map[string][]byte, len(targets))
	logicalSample := [][]byte{
		{},
		{0x00},
		makeQueueV2OrderKey(1, 10, 1),
		makeQueueV2OrderKey(math.MaxUint64, math.MaxUint64, 2),
		makeQueueV2EligibilityKey(10, 1),
		makeQueueV2ItemKey(1, 1, 1),
		makeQueueV2ItemKey(math.MaxUint64, math.MaxUint64, 9),
		makeQueueV2MetaKey(1),
		append([]byte{'i'}, bytes.Repeat([]byte{0xff}, 24)...),
		append([]byte{'l'}, bytes.Repeat([]byte{0xff}, 40)...),
		{0xff, 0xff, 0xff, 0xff},
	}

	for idx, gp := range targets {
		h, err := db.CreatePartition(ctx, gp.groupID, gp.partID, 1)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		handles[gp] = h
		exp := make(map[string][]byte, len(logicalSample))
		require.NoError(t, h.Apply(func(w *PartitionWriter) error {
			for kIdx, lk := range logicalSample {
				val := fmt.Appendf(nil, "g%d-p%d-k%d", gp.groupID, gp.partID, kIdx)
				exp[string(lk)] = val
				if err := w.Set(lk, val); err != nil {
					return err
				}
			}
			return nil
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, uint64(idx+1)))
		expected[gp] = exp
	}
	require.NoError(t, db.FlushContext(ctx))
	require.NoError(t, db.pebble.Compact(ctx, []byte{0x00}, []byte{0xff}, false))

	verifyAll := func() {
		for _, gp := range targets {
			h := handles[gp]
			exp := expected[gp]

			// Point Gets.
			for kStr, wantV := range exp {
				gotV, ok, err := h.Get([]byte(kStr))
				require.NoError(t, err)
				require.True(t, ok, "missing key %x on (%d,%d)", []byte(kStr), gp.groupID, gp.partID)
				require.Equal(t, wantV, gotV)
			}

			// Full forward & reverse iteration: zero cross-partition bleed!
			it, err := h.NewIter(nil, nil)
			require.NoError(t, err)
			fwdCount := 0
			for ok := it.First(); ok; ok = it.Next() {
				wantV, exists := exp[string(it.LogicalKey())]
				require.True(t, exists, "forward iter bleed key %x on (%d,%d)", it.LogicalKey(), gp.groupID, gp.partID)
				require.Equal(t, wantV, it.Value())
				fwdCount++
			}
			require.NoError(t, it.Error())
			require.Equal(t, len(exp), fwdCount)

			revCount := 0
			for ok := it.Last(); ok; ok = it.Prev() {
				wantV, exists := exp[string(it.LogicalKey())]
				require.True(t, exists, "reverse iter bleed key %x on (%d,%d)", it.LogicalKey(), gp.groupID, gp.partID)
				require.Equal(t, wantV, it.Value())
				revCount++
			}
			require.NoError(t, it.Error())
			require.Equal(t, len(exp), revCount)

			// SeekPrefixGE on 0x79 and 0x7B prefixes.
			if len(exp) > 0 {
				var pfx79 [1 + 8]byte
				pfx79[0] = QueueV2OrderFamily
				binary.BigEndian.PutUint64(pfx79[1:9], 1)
				require.True(t, it.SeekPrefixGE(pfx79[:]))
				require.Equal(t, exp[string(makeQueueV2OrderKey(1, 10, 1))], it.Value())

				require.True(t, it.SeekPrefixGE(makeQueueV2ItemPrefix(1, 1)))
				require.Equal(t, exp[string(makeQueueV2ItemKey(1, 1, 1))], it.Value())
			}
			require.NoError(t, it.Close())
		}
	}

	verifyAll()

	// DeleteRange(nil, nil) on (1, 1) and (1, math.MaxUint64): must NOT bleed into ANY sibling partition!
	for _, delGP := range []fuzzGPKey{{groupID: 1, partID: 1}, {groupID: 1, partID: math.MaxUint64}} {
		require.NoError(t, handles[delGP].Apply(func(w *PartitionWriter) error {
			return w.DeleteRange(nil, nil)
		}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 1}, 100))
		expected[delGP] = map[string][]byte{}
	}
	require.NoError(t, db.FlushContext(ctx))
	verifyAll()
}
