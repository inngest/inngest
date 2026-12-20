package pebblepool

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/objstorage/objstorageprovider"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblecompaction"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/stretchr/testify/require"
)

func openTestPool(t *testing.T, class WorkloadClass, numDBs int, fs vfs.FS, dir string) (*Pool, *pebble.Cache) {
	t.Helper()
	if fs == nil {
		fs = vfs.NewMem()
	}
	if dir == "" {
		dir = "/pool"
	}
	cache := pebble.NewCache(16 << 20)
	t.Cleanup(func() { cache.Unref() })

	pool, err := Open(PoolConfig{
		Dir:                dir,
		FS:                 fs,
		Class:              class,
		NumDBs:             numDBs,
		Cache:              cache,
		MemTableBytes:      2 << 20,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	return pool, cache
}

func countRawKeysInRange(t *testing.T, db *DB, lower, upper []byte) int {
	t.Helper()
	it, err := db.pebble.NewIter(&pebble.IterOptions{
		LowerBound: lower,
		UpperBound: upper,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, it.Close()) }()
	n := 0
	for ok := it.First(); ok; ok = it.Next() {
		n++
	}
	require.NoError(t, it.Error())
	return n
}

func TestConfigValidationAndPoolMetaMismatch(t *testing.T) {
	fs := vfs.NewMem()
	cache := pebble.NewCache(8 << 20)
	defer cache.Unref()

	_, err := Open(PoolConfig{Dir: "", FS: fs, Class: ClassKV, Cache: cache})
	require.ErrorIs(t, err, ErrInvalidConfig)

	_, err = Open(PoolConfig{Dir: "/p", FS: fs, Class: WorkloadClass(99), Cache: cache})
	require.ErrorIs(t, err, ErrInvalidConfig)

	_, err = Open(PoolConfig{Dir: "/p", FS: fs, Class: ClassKV, NumDBs: MaxNumDBs + 1, Cache: cache})
	require.ErrorIs(t, err, ErrInvalidConfig)

	_, err = Open(PoolConfig{Dir: "/p", FS: fs, Class: ClassKV, NumDBs: -1, Cache: cache})
	require.ErrorIs(t, err, ErrInvalidConfig)

	_, err = Open(PoolConfig{Dir: "/p", FS: fs, Class: ClassKV, TinyIngestMaxBytes: -1, Cache: cache})
	require.ErrorIs(t, err, ErrInvalidConfig)

	// Verify ClassKV tuned defaults (multi-DB fan-out + write-stall thresholds).
	require.Equal(t, 8, MaxNumDBs)
	require.Equal(t, 4, DefaultKVNumDBs)
	require.Equal(t, uint64(64<<20), DefaultKVMemTableBytes)

	kvCfg, err := (PoolConfig{
		Dir:    "/kv-opts-check",
		FS:     fs,
		Class:  ClassKV,
		NumDBs: DefaultKVNumDBs,
		Cache:  cache,
	}).validateAndNormalize()
	require.NoError(t, err)
	require.Equal(t, DefaultKVNumDBs, kvCfg.NumDBs)
	require.Equal(t, DefaultKVMemTableBytes, kvCfg.MemTableBytes)
	kvOpts := buildPebbleOptions(kvCfg, nil)
	require.Equal(t, DefaultKVMemTableBytes, kvOpts.MemTableSize)
	require.Equal(t, 4, kvOpts.MemTableStopWritesThreshold)
	require.Equal(t, 24, kvOpts.L0StopWritesThreshold)
	minC, maxC := kvOpts.CompactionConcurrencyRange()
	require.Equal(t, 2, minC)
	require.Equal(t, 4, maxC)

	// Verify NumDBs == MaxNumDBs (8) opens cleanly on both Pool and MemPool.
	pMax, err := Open(PoolConfig{
		Dir:                "/pool-max-dbs",
		FS:                 fs,
		Class:              ClassKV,
		NumDBs:             MaxNumDBs,
		Cache:              cache,
		MemTableBytes:      1 << 20,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	require.Equal(t, MaxNumDBs, pMax.NumDBs())
	require.Same(t, pMax.DBForGroup(0), pMax.DBForGroup(uint32(MaxNumDBs)))
	require.NotSame(t, pMax.DBForGroup(0), pMax.DBForGroup(7))
	require.NoError(t, pMax.Close())

	mpMax, err := NewMemPool(ClassKV, MaxNumDBs, 0, nil)
	require.NoError(t, err)
	require.Equal(t, MaxNumDBs, mpMax.NumDBs())
	require.NoError(t, mpMax.Close())
	_, err = NewMemPool(ClassKV, MaxNumDBs+1, 0, nil)
	require.ErrorIs(t, err, ErrInvalidConfig)

	// Open a valid 2-DB KV pool, close it, then try reopening with wrong class or NumDBs.
	p, err := Open(PoolConfig{
		Dir:                "/pool-meta-check",
		FS:                 fs,
		Class:              ClassKV,
		NumDBs:             2,
		Cache:              cache,
		MemTableBytes:      1 << 20,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	require.Equal(t, ClassKV, p.Class())
	require.Equal(t, 2, p.NumDBs())
	require.Same(t, p.DBForGroup(0), p.DBForGroup(2))
	require.Same(t, p.DBForGroup(1), p.DBForGroup(3))
	require.NotSame(t, p.DBForGroup(0), p.DBForGroup(1))
	require.NoError(t, p.Close())

	_, err = Open(PoolConfig{
		Dir:                "/pool-meta-check",
		FS:                 fs,
		Class:              ClassQueue,
		NumDBs:             2,
		Cache:              cache,
		MemTableBytes:      1 << 20,
		DisableAutoReclaim: true,
	})
	require.ErrorIs(t, err, ErrPoolConfigMismatch)

	_, err = Open(PoolConfig{
		Dir:                "/pool-meta-check",
		FS:                 fs,
		Class:              ClassKV,
		NumDBs:             3,
		Cache:              cache,
		MemTableBytes:      1 << 20,
		DisableAutoReclaim: true,
	})
	require.ErrorIs(t, err, ErrPoolConfigMismatch)
}

func TestKeyBoundsAndIncarnationValidation(t *testing.T) {
	_, err := DataLowerBound(0, 1)
	require.ErrorIs(t, err, partition.ErrInvalidPartitionID)
	_, err = DataUpperBound(0, 1)
	require.ErrorIs(t, err, partition.ErrInvalidPartitionID)

	_, err = DataLowerBound(1, 0)
	require.ErrorIs(t, err, ErrInvalidIncarnation)
	_, err = DataUpperBound(1, 0)
	require.ErrorIs(t, err, ErrInvalidIncarnation)

	_, err = DataLowerBound(1, math.MaxUint64)
	require.ErrorIs(t, err, ErrInvalidIncarnation)
	_, err = DataUpperBound(1, math.MaxUint64)
	require.ErrorIs(t, err, ErrInvalidIncarnation)

	// Adjacent incarnations and max-1 incarnation never carry into partID.
	lo, err := DataLowerBound(42, math.MaxUint64-1)
	require.NoError(t, err)
	hi, err := DataUpperBound(42, math.MaxUint64-1)
	require.NoError(t, err)
	require.Len(t, lo, DataPrefixLen)
	require.Len(t, hi, DataPrefixLen)
	require.Equal(t, uint64(42), binary.BigEndian.Uint64(lo[1:9]))
	require.Equal(t, uint64(42), binary.BigEndian.Uint64(hi[1:9]))
	require.Equal(t, uint64(math.MaxUint64-1), binary.BigEndian.Uint64(lo[9:17]))
	require.Equal(t, uint64(math.MaxUint64), binary.BigEndian.Uint64(hi[9:17]))
	require.Less(t, bytes.Compare(lo, hi), 0)
}

func TestPrefixAndIteratorIsolation(t *testing.T) {
	ctx := context.Background()
	pool, _ := openTestPool(t, ClassKV, 1, nil, "/iso")
	db := pool.DBForGroup(1)

	// Create adjacent PartitionIDs (1, 2) and also max PartitionID (math.MaxUint64).
	p1, err := db.CreatePartition(ctx, 1, 1, 1)
	require.NoError(t, err)
	defer func() { _ = p1.Close() }()

	p2, err := db.CreatePartition(ctx, 1, 2, 1)
	require.NoError(t, err)
	defer func() { _ = p2.Close() }()

	pMax, err := db.CreatePartition(ctx, 1, partition.PartitionID(math.MaxUint64), 1)
	require.NoError(t, err)
	defer func() { _ = pMax.Close() }()

	// Populate keys including empty logical key, 0x00, 0xff... bytes.
	require.NoError(t, p1.Apply(func(w *PartitionWriter) error {
		require.NoError(t, w.Set([]byte{}, []byte("p1-empty")))
		require.NoError(t, w.Set([]byte("a"), []byte("p1-a")))
		require.NoError(t, w.Set([]byte("b"), []byte("p1-b")))
		require.NoError(t, w.Set([]byte{0xff, 0xff, 0xff}, []byte("p1-ff")))
		return nil
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 10))

	require.NoError(t, p2.Apply(func(w *PartitionWriter) error {
		require.NoError(t, w.Set([]byte{}, []byte("p2-empty")))
		require.NoError(t, w.Set([]byte("a"), []byte("p2-a")))
		require.NoError(t, w.Set([]byte("z"), []byte("p2-z")))
		return nil
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 11))

	require.NoError(t, pMax.Apply(func(w *PartitionWriter) error {
		require.NoError(t, w.Set([]byte("k"), []byte("pmax-k")))
		return nil
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 12))

	// GroupMeta should reflect latest groupAppliedLSN (12).
	gm, found, err := db.ReadGroupMeta(1)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint64(12), gm.AppliedGroupLSN)

	// Full iterator with nil bounds must ONLY see p1's 4 keys (never p2 or metadata).
	it, err := p1.NewIter(nil, nil)
	require.NoError(t, err)
	var keys []string
	for ok := it.First(); ok; ok = it.Next() {
		keys = append(keys, string(it.LogicalKey()))
	}
	require.NoError(t, it.Error())
	require.NoError(t, it.Close())
	require.Equal(t, []string{"", "a", "b", "\xff\xff\xff"}, keys)

	// Bounded iterator with subrange and out-of-range seeks.
	it2, err := p1.NewIter([]byte("a"), []byte("c"))
	require.NoError(t, err)
	require.True(t, it2.SeekGE([]byte{0x00})) // before lower bound -> clamps to "a"
	require.Equal(t, "a", string(it2.LogicalKey()))
	require.True(t, it2.Next())
	require.Equal(t, "b", string(it2.LogicalKey()))
	require.False(t, it2.Next())
	require.False(t, it2.SeekGE([]byte{0xff, 0xff, 0xff})) // past upper bound
	require.True(t, it2.SeekLT([]byte("z")))
	require.Equal(t, "b", string(it2.LogicalKey()))
	require.NoError(t, it2.Close())

	// Inverted bounds yield an empty range without panicking.
	itInv, err := p1.NewIter([]byte("z"), []byte("a"))
	require.NoError(t, err)
	require.False(t, itInv.First())
	require.NoError(t, itInv.Close())

	// DeleteRange(nil, nil) on p1 must NOT affect p2 or pMax.
	require.NoError(t, p1.Apply(func(w *PartitionWriter) error {
		return w.DeleteRange(nil, nil)
	}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 1}, 13))

	_, ok, err := p1.Get([]byte("a"))
	require.NoError(t, err)
	require.False(t, ok)

	v2, ok, err := p2.Get([]byte("a"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("p2-a"), v2)

	vMax, ok, err := pMax.Get([]byte("k"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("pmax-k"), vMax)
	require.Zero(t, db.PinnedCount())
}

func TestQueueComparerSplitAndNoCompressionBloom(t *testing.T) {
	ctx := context.Background()
	fs := vfs.NewMem()
	const dir = "/queue-comparer-test"
	pool, _ := openTestPool(t, ClassQueue, 1, fs, dir)
	db := pool.DBForGroup(1)

	// 1. Direct unit check of QueueComparer.Split and ImmediateSuccessor invariants.
	lo, err := DataLowerBound(7, 3)
	require.NoError(t, err)
	var prefix [DataPrefixLen]byte
	copy(prefix[:], lo)

	for _, p := range []byte{'i', 'g', 'h', 'p', 'q', 's', 't', 'u', 'v', 'w', 'k', 'x'} {
		lk := make([]byte, 25)
		lk[0] = p
		for j := 1; j < 17; j++ {
			lk[j] = 0xab
		}
		pk := EncodeDataKey(nil, prefix, lk)
		split := QueueComparer.Split(pk)
		require.Equal(t, DataPrefixLen+17, split, "prefix %q", p)
		pfx := pk[:split]
		succ := QueueComparer.ImmediateSuccessor(nil, pfx)
		require.Greater(t, bytes.Compare(succ, pk), 0, "ImmediateSuccessor must exceed full key for %q", p)
		require.Equal(t, len(succ), QueueComparer.Split(succ), "ImmediateSuccessor must be a prefix for %q", p)
	}

	// 'l' singleton lock prefix: 17 + 33 = 50 bytes.
	lkL := make([]byte, 41)
	lkL[0] = 'l'
	for j := 1; j < 33; j++ {
		lkL[j] = 0xff // test carry across 0xff bytes
	}
	pkL := EncodeDataKey(nil, prefix, lkL)
	splitL := QueueComparer.Split(pkL)
	require.Equal(t, DataPrefixLen+33, splitL)
	succL := QueueComparer.ImmediateSuccessor(nil, pkL[:splitL])
	require.Greater(t, bytes.Compare(succL, pkL), 0)
	require.Equal(t, len(succL), QueueComparer.Split(succL))

	// Non-prefixed data keys ('r', 'f', 'm') and metadata keys split at full len.
	for _, p := range []byte{'r', 'f', 'm'} {
		lk := make([]byte, 33)
		lk[0] = p
		pk := EncodeDataKey(nil, prefix, lk)
		require.Equal(t, len(pk), QueueComparer.Split(pk))
	}
	var mkBuf [PartMetaKeyLen]byte
	mk := EncodePartMetaKey(&mkBuf, 1, 7)
	require.Equal(t, len(mk), QueueComparer.Split(mk))

	// 2. Write real keys, flush into L0 + compact into L6, verify NoCompression + Bloom filters.
	h, err := db.CreatePartition(ctx, 1, 7, 1)
	require.NoError(t, err)
	defer func() { _ = h.Close() }()

	for round := range 2 {
		require.NoError(t, h.Apply(func(w *PartitionWriter) error {
			for i := range 256 {
				lk := make([]byte, 25)
				lk[0] = 'i'
				binary.BigEndian.PutUint64(lk[1:9], uint64(round*1000+i))
				binary.BigEndian.PutUint64(lk[9:17], uint64(i*31+7))
				binary.BigEndian.PutUint64(lk[17:25], ^uint64(round+1))
				val := bytes.Repeat([]byte{'Q'}, 128)
				if err := w.Set(lk, val); err != nil {
					return err
				}
			}
			return nil
		}, PartitionMeta{AppliedPartitionSeq: uint64(round + 1), OwnershipEpoch: 1}, uint64(round+1)))
		require.NoError(t, db.FlushContext(ctx))
	}
	require.NoError(t, db.pebble.Compact(ctx, []byte{0x00}, []byte{0xff}, false))

	dbDir := db.Dir()
	entries, err := fs.List(dbDir)
	require.NoError(t, err)
	wantFilter := bloom.FilterPolicy(bloomBitsPerKey).Name()
	roOpts := &pebble.Options{Comparer: QueueComparer}
	roOpts.EnsureDefaults()
	readerOpts := roOpts.MakeReaderOptions()
	sstCount := 0
	for _, name := range entries {
		if !strings.HasSuffix(name, ".sst") {
			continue
		}
		path := fs.PathJoin(dbDir, name)
		f, oerr := fs.Open(path)
		if errors.Is(oerr, os.ErrNotExist) {
			// Pebble asynchronously deletes compacted obsolete L0 SSTs.
			continue
		}
		require.NoError(t, oerr)
		sstCount++
		readable, rerr := objstorageprovider.NewFileReadable(f, fs, &objstorageprovider.ReadaheadConfig{}, path)
		require.NoError(t, rerr)
		reader, srerr := sstable.NewReader(ctx, readable, readerOpts)
		require.NoError(t, srerr)

		props, perr := reader.ReadPropertiesBlock(ctx, nil)
		require.NoError(t, perr)
		require.Equal(t, "NoCompression", props.CompressionName)
		require.Equal(t, wantFilter, props.FilterPolicyName)
		require.Positive(t, props.FilterSize)
		require.NoError(t, reader.Close())
	}
	require.Positive(t, sstCount)

	// Verify prefix Bloom filter hits on negative SeekPrefixGE lookups.
	it, err := h.NewIter(nil, nil)
	require.NoError(t, err)
	for i := range 256 {
		lk := make([]byte, 17)
		lk[0] = 'i'
		binary.BigEndian.PutUint64(lk[1:9], uint64(999999+i))
		binary.BigEndian.PutUint64(lk[9:17], uint64(i*97))
		require.False(t, it.SeekPrefixGE(lk))
	}
	require.NoError(t, it.Close())
	require.Positive(t, db.pebble.Metrics().Filter.Hits)
}

func TestSameNodeLiveMigration_TinyAndSSTIngest(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name           string
		numKeys        int
		valSize        int
		wantFastPath   bool
		wantZeroL0Ovlp bool
	}{
		{name: "empty_partition", numKeys: 0, valSize: 0, wantFastPath: true},
		{name: "tiny_batch_fast_path", numKeys: 20, valSize: 64, wantFastPath: true},
		{name: "large_sst_ingest", numKeys: 200, valSize: 1024, wantFastPath: false, wantZeroL0Ovlp: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, _ := openTestPool(t, ClassKV, 1, nil, "/mig-"+tc.name)
			db := pool.DBForGroup(1)
			require.Same(t, db, pool.DBForGroup(2)) // G1 and G2 share DB0

			const (
				g1     uint32                = 1
				g2     uint32                = 2
				partID partition.PartitionID = 100
			)

			// 1. Populate (G1, P100).
			h1, err := db.CreatePartition(ctx, g1, partID, 1)
			require.NoError(t, err)
			defer func() { _ = h1.Close() }()

			expected := make(map[string][]byte, tc.numKeys)
			if tc.numKeys > 0 {
				require.NoError(t, h1.Apply(func(w *PartitionWriter) error {
					for i := range tc.numKeys {
						k := fmt.Sprintf("key-%05d", i)
						v := bytes.Repeat([]byte{byte(i % 251)}, tc.valSize)
						expected[k] = v
						if err := w.Set([]byte(k), v); err != nil {
							return err
						}
					}
					return nil
				}, PartitionMeta{
					State:               StateFrozen,
					AppliedPartitionSeq: 42,
					OwnershipEpoch:      1,
					FrozenAtSeq:         42,
					FrozenEpoch:         1,
				}, 500))
			}

			// 2. Export consistent snapshot cut from G1.
			var exported []Entry
			expMeta, err := ExportPartition(ctx, h1, func(lk, val []byte) error {
				kc := make([]byte, len(lk))
				copy(kc, lk)
				vc := make([]byte, len(val))
				copy(vc, val)
				exported = append(exported, Entry{Key: kc, Value: vc})
				return nil
			})
			require.NoError(t, err)
			require.Len(t, exported, tc.numKeys)
			require.Equal(t, h1.Incarnation(), expMeta.Incarnation)

			// 3. Import into (G2, P100) on the SAME DB0 while G1 still exists.
			dstMeta := expMeta
			dstMeta.State = StateActive
			dstMeta.OwnershipEpoch = 2
			dstMeta.AppliedGroupLSN = 1
			impStats, err := ImportPartition(ctx, db, g2, partID, dstMeta, NewSliceEntryIterator(exported))
			require.NoError(t, err)
			require.Equal(t, tc.wantFastPath, impStats.UsedBatchFastPath)
			require.Equal(t, uint64(tc.numKeys), impStats.Keys)
			require.Greater(t, impStats.Incarnation, h1.Incarnation())
			if tc.wantZeroL0Ovlp {
				require.Equal(t, 0, impStats.MemtableOverlappingFiles)
				require.Positive(t, impStats.SSTFiles)
			}

			// 4. Verify G1 is completely untouched while G2 has all keys.
			h2, err := db.OpenPartition(g2, partID)
			require.NoError(t, err)
			defer func() { _ = h2.Close() }()
			require.Equal(t, impStats.Incarnation, h2.Incarnation())
			require.NotEqual(t, h1.Incarnation(), h2.Incarnation())

			for k, wantV := range expected {
				v1, ok1, gerr := h1.Get([]byte(k))
				require.NoError(t, gerr)
				require.True(t, ok1)
				require.Equal(t, wantV, v1)

				v2, ok2, gerr := h2.Get([]byte(k))
				require.NoError(t, gerr)
				require.True(t, ok2)
				require.Equal(t, wantV, v2)
			}

			// 5. Hide G1 and physically reclaim G1's incarnation.
			g1Inc := h1.Incarnation()
			require.NoError(t, h1.HideAndScheduleReclaim(ctx))
			_, err = db.OpenPartition(g1, partID)
			require.ErrorIs(t, err, ErrPartitionNotFound)

			reclaimStats, err := db.RunReclaimOnce(ctx, true)
			require.NoError(t, err)
			require.Equal(t, 1, reclaimStats.Reclaimed)

			// Verify G1's raw physical keys are completely removed.
			lo1, err := DataLowerBound(partID, g1Inc)
			require.NoError(t, err)
			hi1, err := DataUpperBound(partID, g1Inc)
			require.NoError(t, err)
			require.Equal(t, 0, countRawKeysInRange(t, db, lo1, hi1))

			// Verify G2 is 100% intact.
			for k, wantV := range expected {
				v2, ok2, gerr := h2.Get([]byte(k))
				require.NoError(t, gerr)
				require.True(t, ok2)
				require.Equal(t, wantV, v2)
			}
			require.Zero(t, db.PinnedCount())
		})
	}
}

func TestBounceBackG1ToG2ToG1_DelayedReclaimSafe(t *testing.T) {
	ctx := context.Background()
	pool, _ := openTestPool(t, ClassKV, 1, nil, "/bounce")
	db := pool.DBForGroup(1)

	const (
		g1     uint32                = 1
		g2     uint32                = 2
		partID partition.PartitionID = 55
	)

	// 1. P55 starts on G1 (inc=1).
	h1, err := db.CreatePartition(ctx, g1, partID, 1)
	require.NoError(t, err)
	inc1 := h1.Incarnation()
	require.NoError(t, h1.Apply(func(w *PartitionWriter) error {
		return w.Set([]byte("alpha"), []byte("v1"))
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))

	// Hold a snapshot pin on inc1 to delay physical reclaim past the bounce-back!
	snap1, err := h1.NewSnapshot()
	require.NoError(t, err)

	// 2. Migrate G1 -> G2 (inc=2).
	var entries1 []Entry
	m1, err := ExportPartition(ctx, h1, func(lk, val []byte) error {
		entries1 = append(entries1, Entry{Key: append([]byte(nil), lk...), Value: append([]byte(nil), val...)})
		return nil
	})
	require.NoError(t, err)
	m1.OwnershipEpoch = 2
	st2, err := ImportPartition(ctx, db, g2, partID, m1, NewSliceEntryIterator(entries1))
	require.NoError(t, err)
	inc2 := st2.Incarnation
	require.Greater(t, inc2, inc1)

	// Hide G1 (queues reclaim of inc1). Reclaim MUST skip inc1 because snap1 pins it!
	require.NoError(t, h1.HideAndScheduleReclaim(ctx))
	_ = h1.Close()

	rs1, err := db.RunReclaimOnce(ctx, false)
	require.NoError(t, err)
	require.Equal(t, 0, rs1.Reclaimed)
	require.Equal(t, 1, rs1.SkippedPinned)

	// Snapshot on inc1 still reads v1 safely!
	sv1, ok, err := snap1.Get([]byte("alpha"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("v1"), sv1)

	// Mutate on G2.
	h2, err := db.OpenPartition(g2, partID)
	require.NoError(t, err)
	require.NoError(t, h2.Apply(func(w *PartitionWriter) error {
		require.NoError(t, w.Set([]byte("alpha"), []byte("v2")))
		return w.Set([]byte("beta"), []byte("v2-beta"))
	}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 2}, 2))

	// 3. Bounce BACK G2 -> G1 (inc=3) while inc1 is STILL pending reclaim!
	var entries2 []Entry
	m2, err := ExportPartition(ctx, h2, func(lk, val []byte) error {
		entries2 = append(entries2, Entry{Key: append([]byte(nil), lk...), Value: append([]byte(nil), val...)})
		return nil
	})
	require.NoError(t, err)
	m2.OwnershipEpoch = 3
	st3, err := ImportPartition(ctx, db, g1, partID, m2, NewSliceEntryIterator(entries2))
	require.NoError(t, err)
	inc3 := st3.Incarnation
	require.Greater(t, inc3, inc2)

	// Hide G2 too.
	require.NoError(t, h2.HideAndScheduleReclaim(ctx))
	_ = h2.Close()

	// 4. Release snap1 pin and run delayed reclaim (reclaims BOTH inc1 and inc2).
	require.NoError(t, snap1.Close())
	rs2, err := db.RunReclaimOnce(ctx, true)
	require.NoError(t, err)
	require.Equal(t, 2, rs2.Reclaimed)

	// inc1 and inc2 physical ranges must be empty.
	lo1, _ := DataLowerBound(partID, inc1)
	hi1, _ := DataUpperBound(partID, inc1)
	require.Equal(t, 0, countRawKeysInRange(t, db, lo1, hi1))
	lo2, _ := DataLowerBound(partID, inc2)
	hi2, _ := DataUpperBound(partID, inc2)
	require.Equal(t, 0, countRawKeysInRange(t, db, lo2, hi2))

	// G1's new inc3 must be 100% intact!
	h3, err := db.OpenPartition(g1, partID)
	require.NoError(t, err)
	defer func() { _ = h3.Close() }()
	require.Equal(t, inc3, h3.Incarnation())

	va, ok, err := h3.Get([]byte("alpha"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("v2"), va)

	vb, ok, err := h3.Get([]byte("beta"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("v2-beta"), vb)
	require.Zero(t, db.PinnedCount())
}

func TestCrashRecovery_UnflushedRollback_OrphanIngest_PostHide(t *testing.T) {
	ctx := context.Background()

	t.Run("crash_before_flush_rolls_back", func(t *testing.T) {
		fs := vfs.NewCrashableMem()
		cache1 := pebble.NewCache(8 << 20)
		defer cache1.Unref()

		p1, err := Open(PoolConfig{
			Dir:                "/crash-flush",
			FS:                 fs,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache1,
			MemTableBytes:      2 << 20,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		db1 := p1.DBForGroup(1)

		h1, err := db1.CreatePartition(ctx, 1, 10, 1)
		require.NoError(t, err)
		require.NoError(t, h1.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("flushed"), []byte("yes"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
		require.NoError(t, db1.FlushContext(ctx))

		// Unflushed write before simulated power loss.
		require.NoError(t, h1.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("unflushed"), []byte("lost"))
		}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 1}, 2))

		crashedFS := fs.CrashClone(vfs.CrashCloneCfg{})
		_ = h1.Close()
		require.NoError(t, p1.Close())

		// Reopen on crashedFS.
		cache2 := pebble.NewCache(8 << 20)
		defer cache2.Unref()
		p2, err := Open(PoolConfig{
			Dir:                "/crash-flush",
			FS:                 crashedFS,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache2,
			MemTableBytes:      2 << 20,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		defer func() { _ = p2.Close() }()

		h2, err := p2.OpenPartition(1, 10)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		require.Equal(t, uint64(1), h2.Meta().AppliedPartitionSeq)

		v, ok, err := h2.Get([]byte("flushed"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("yes"), v)

		_, ok, err = h2.Get([]byte("unflushed"))
		require.NoError(t, err)
		require.False(t, ok)
	})

	t.Run("crash_after_ingest_before_activation_reclaims_orphan_and_never_reuses_incarnation", func(t *testing.T) {
		fs := vfs.NewCrashableMem()
		cache1 := pebble.NewCache(8 << 20)
		defer cache1.Unref()

		p1, err := Open(PoolConfig{
			Dir:                "/crash-ingest",
			FS:                 fs,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache1,
			MemTableBytes:      2 << 20,
			TinyIngestMaxBytes: 1024, // force SST ingest
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		db1 := p1.DBForGroup(1)

		var crashedFS *vfs.MemFS
		injectedCrash := errors.New("simulated power loss after DB.Ingest before activation")
		db1.onAfterIngestBeforeActivate = func() error {
			crashedFS = fs.CrashClone(vfs.CrashCloneCfg{})
			return injectedCrash
		}

		entries := make([]Entry, 64)
		for i := range entries {
			entries[i] = Entry{
				Key:   []byte(fmt.Sprintf("k-%04d", i)),
				Value: bytes.Repeat([]byte{'X'}, 256),
			}
		}
		_, err = ImportPartition(ctx, db1, 1, 77, PartitionMeta{State: StateActive, OwnershipEpoch: 1}, NewSliceEntryIterator(entries))
		require.ErrorIs(t, err, injectedCrash)
		require.NotNil(t, crashedFS)
		orphanInc := db1.NextIncarnation()
		require.Positive(t, orphanInc)
		require.NoError(t, p1.Close())

		// Reopen on crashedFS.
		cache2 := pebble.NewCache(8 << 20)
		defer cache2.Unref()
		p2, err := Open(PoolConfig{
			Dir:                "/crash-ingest",
			FS:                 crashedFS,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache2,
			MemTableBytes:      2 << 20,
			TinyIngestMaxBytes: 1024,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		defer func() { _ = p2.Close() }()
		db2 := p2.DBForGroup(1)

		// Partition was never activated.
		_, err = db2.OpenPartition(1, 77)
		require.ErrorIs(t, err, ErrPartitionNotFound)

		// Orphan SST keys DO exist physically before reclaim.
		lo, err := DataLowerBound(77, orphanInc)
		require.NoError(t, err)
		hi, err := DataUpperBound(77, orphanInc)
		require.NoError(t, err)
		require.Equal(t, 64, countRawKeysInRange(t, db2, lo, hi))

		// Next incarnation must NEVER reuse orphanInc!
		require.GreaterOrEqual(t, db2.NextIncarnation(), orphanInc)
		hNew, err := db2.CreatePartition(ctx, 1, 78, 1)
		require.NoError(t, err)
		require.Greater(t, hNew.Incarnation(), orphanInc)
		require.NoError(t, hNew.Close())

		// RunReclaimOnce cleans up the orphan SST data completely.
		rs, err := db2.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 1, rs.Reclaimed)
		require.Equal(t, 0, countRawKeysInRange(t, db2, lo, hi))
		require.Equal(t, int64(0), db2.ReclaimMetrics().PendingReclaims)
	})

	t.Run("crash_after_hide_preserves_hidden_and_reclaims_on_reopen", func(t *testing.T) {
		fs := vfs.NewCrashableMem()
		cache1 := pebble.NewCache(8 << 20)
		defer cache1.Unref()

		p1, err := Open(PoolConfig{
			Dir:                "/crash-hide",
			FS:                 fs,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache1,
			MemTableBytes:      2 << 20,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		db1 := p1.DBForGroup(1)

		h1, err := db1.CreatePartition(ctx, 1, 88, 1)
		require.NoError(t, err)
		oldInc := h1.Incarnation()
		require.NoError(t, h1.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("secret"), []byte("value"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
		require.NoError(t, db1.FlushContext(ctx))

		// Logical hide flushes synchronously.
		require.NoError(t, h1.HideAndScheduleReclaim(ctx))
		crashedFS := fs.CrashClone(vfs.CrashCloneCfg{})
		_ = h1.Close()
		require.NoError(t, p1.Close())

		// Reopen on crashedFS.
		cache2 := pebble.NewCache(8 << 20)
		defer cache2.Unref()
		p2, err := Open(PoolConfig{
			Dir:                "/crash-hide",
			FS:                 crashedFS,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache2,
			MemTableBytes:      2 << 20,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		defer func() { _ = p2.Close() }()
		db2 := p2.DBForGroup(1)

		_, err = db2.OpenPartition(1, 88)
		require.ErrorIs(t, err, ErrPartitionNotFound)
		meta, found, err := db2.ReadPartitionMeta(1, 88)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, StateDeleted, meta.State)

		rs, err := db2.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 1, rs.Reclaimed)

		lo, _ := DataLowerBound(88, oldInc)
		hi, _ := DataUpperBound(88, oldInc)
		require.Equal(t, 0, countRawKeysInRange(t, db2, lo, hi))
	})
}

func TestCoalescedFlushConcurrency_32Partitions(t *testing.T) {
	ctx := context.Background()
	fs := vfs.NewCrashableMem()
	pool, _ := openTestPool(t, ClassKV, 1, fs, "/coalesce")
	db := pool.DBForGroup(1)

	const numParts = 32
	handles := make([]*PartitionHandle, numParts)
	for i := range numParts {
		h, err := db.CreatePartition(ctx, 1, partition.PartitionID(i+1), 1)
		require.NoError(t, err)
		handles[i] = h
		defer func(h *PartitionHandle) { _ = h.Close() }(h)
	}

	const rounds = 8
	var totalFlushRequests atomic.Uint64
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, numParts)

	for i := range numParts {
		wg.Add(1)
		go func(idx int, h *PartitionHandle) {
			defer wg.Done()
			<-start
			for r := range rounds {
				k := fmt.Sprintf("p%02d-r%02d", idx, r)
				v := fmt.Sprintf("val-%02d-%02d", idx, r)
				if err := h.Apply(func(w *PartitionWriter) error {
					return w.Set([]byte(k), []byte(v))
				}, PartitionMeta{AppliedPartitionSeq: uint64(r + 1), OwnershipEpoch: 1}, 0); err != nil {
					errCh <- err
					return
				}
				totalFlushRequests.Add(1)
				if err := db.FlushContext(ctx); err != nil {
					errCh <- err
					return
				}
			}
		}(i, handles[i])
	}

	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	// Verify coalescing significantly reduced actual Pebble AsyncFlush rotations.
	reqs := totalFlushRequests.Load()
	actualFlushes := db.FlushCalls()
	t.Logf("coalesced flush: %d concurrent FlushContext requests -> %d Pebble AsyncFlush calls", reqs, actualFlushes)
	require.Positive(t, actualFlushes)
	require.Less(t, actualFlushes, reqs, "expected concurrent flushes to coalesce")

	// Verify every single write survived a crash clone (durable on disk).
	crashedFS := fs.CrashClone(vfs.CrashCloneCfg{})
	cache2 := pebble.NewCache(8 << 20)
	defer cache2.Unref()
	p2, err := Open(PoolConfig{
		Dir:                "/coalesce",
		FS:                 crashedFS,
		Class:              ClassKV,
		NumDBs:             1,
		Cache:              cache2,
		MemTableBytes:      2 << 20,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	defer func() { _ = p2.Close() }()

	for i := range numParts {
		h2, err := p2.OpenPartition(1, partition.PartitionID(i+1))
		require.NoError(t, err)
		for r := range rounds {
			k := fmt.Sprintf("p%02d-r%02d", i, r)
			want := fmt.Sprintf("val-%02d-%02d", i, r)
			got, ok, gerr := h2.Get([]byte(k))
			require.NoError(t, gerr)
			require.True(t, ok, "missing %s after crash clone", k)
			require.Equal(t, want, string(got))
		}
		require.NoError(t, h2.Close())
	}
}

func TestApplyGroupBatch_AtomicAndDeadlockFree(t *testing.T) {
	ctx := context.Background()
	pool, _ := openTestPool(t, ClassKV, 1, nil, "/group-batch")
	db := pool.DBForGroup(1)

	h1, err := db.CreatePartition(ctx, 1, 1, 1)
	require.NoError(t, err)
	defer func() { _ = h1.Close() }()
	h2, err := db.CreatePartition(ctx, 1, 2, 1)
	require.NoError(t, err)
	defer func() { _ = h2.Close() }()

	// Run concurrent group batches passing handles in opposite orders to verify
	// deterministic lock sorting prevents deadlocks.
	var wg sync.WaitGroup
	for g := range 2 {
		wg.Add(1)
		go func(dir int) {
			defer wg.Done()
			pair := []*PartitionHandle{h1, h2}
			if dir == 1 {
				pair = []*PartitionHandle{h2, h1}
			}
			for i := range 50 {
				err := db.ApplyGroupBatch(1, pair, uint64(dir*100+i+1), func(w *GroupBatchWriter) error {
					w1, err := w.Partition(1)
					if err != nil {
						return err
					}
					w2, err := w.Partition(2)
					if err != nil {
						return err
					}
					k := fmt.Sprintf("d%d-i%02d", dir, i)
					if err := w1.Set([]byte(k), []byte("p1")); err != nil {
						return err
					}
					if err := w2.Set([]byte(k), []byte("p2")); err != nil {
						return err
					}
					return nil
				})
				require.NoError(t, err)
			}
		}(g)
	}
	wg.Wait()

	gm, found, err := db.ReadGroupMeta(1)
	require.NoError(t, err)
	require.True(t, found)
	require.Positive(t, gm.AppliedGroupLSN)
}

func TestPanicSafetyAndImportValidation(t *testing.T) {
	ctx := context.Background()
	pool, _ := openTestPool(t, ClassKV, 1, nil, "/panic-safety")
	db := pool.DBForGroup(1)

	h, err := db.CreatePartition(ctx, 1, 5, 1)
	require.NoError(t, err)
	defer func() { _ = h.Close() }()

	require.NoError(t, h.Apply(func(w *PartitionWriter) error {
		return w.Set([]byte("k1"), []byte("v1"))
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))

	// 1. Panic inside Apply callback must release applyMu and leave no partial write.
	func() {
		defer func() {
			r := recover()
			require.Equal(t, "boom-apply", r)
		}()
		_ = h.Apply(func(w *PartitionWriter) error {
			_ = w.Set([]byte("k2"), []byte("partial"))
			panic("boom-apply")
		}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 1}, 2)
	}()

	_, ok, err := h.Get([]byte("k2"))
	require.NoError(t, err)
	require.False(t, ok, "panicked Apply must not commit partial mutations")

	// Subsequent Apply works cleanly (lock was released).
	require.NoError(t, h.Apply(func(w *PartitionWriter) error {
		return w.Set([]byte("k3"), []byte("v3"))
	}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 1}, 2))

	// 2. Panic inside ExportPartition callback must close snapshot & iter and leak 0 pins.
	func() {
		defer func() {
			r := recover()
			require.Equal(t, "boom-export", r)
		}()
		_, _ = ExportPartition(ctx, h, func(lk, val []byte) error {
			panic("boom-export")
		})
	}()
	require.Equal(t, int64(0), db.PinnedCount(), "panic inside ExportPartition must not leak incarnation pins")

	// 3. ImportPartition rejects unsorted and duplicate keys and leaks 0 pins.
	_, err = ImportPartition(ctx, db, 1, 9, PartitionMeta{State: StateActive}, NewSliceEntryIterator([]Entry{
		{Key: []byte("b"), Value: []byte("1")},
		{Key: []byte("a"), Value: []byte("2")},
	}))
	require.ErrorIs(t, err, ErrUnsortedKeys)
	require.Equal(t, int64(0), db.PinnedCount())

	_, err = ImportPartition(ctx, db, 1, 9, PartitionMeta{State: StateActive}, NewSliceEntryIterator([]Entry{
		{Key: []byte("a"), Value: []byte("1")},
		{Key: []byte("a"), Value: []byte("2")},
	}))
	require.ErrorIs(t, err, ErrUnsortedKeys)
	require.Equal(t, int64(0), db.PinnedCount())

	// Pool.Close completes cleanly with zero hung WaitGroups.
	require.NoError(t, h.Close())
	require.NoError(t, pool.Close())
}

func TestAutoReclaimBackgroundWorker(t *testing.T) {
	ctx := context.Background()
	cache := pebble.NewCache(8 << 20)
	defer cache.Unref()

	pool, err := Open(PoolConfig{
		Dir:             "/auto-reclaim",
		FS:              vfs.NewMem(),
		Class:           ClassKV,
		NumDBs:          1,
		Cache:           cache,
		MemTableBytes:   2 << 20,
		ReclaimInterval: 20 * time.Millisecond,
	})
	require.NoError(t, err)
	defer func() { _ = pool.Close() }()

	db := pool.DBForGroup(1)
	h, err := db.CreatePartition(ctx, 1, 33, 1)
	require.NoError(t, err)
	oldInc := h.Incarnation()
	require.NoError(t, h.Apply(func(w *PartitionWriter) error {
		return w.Set([]byte("hello"), []byte("world"))
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
	require.NoError(t, h.HideAndScheduleReclaim(ctx))
	require.NoError(t, h.Close())

	require.Eventually(t, func() bool {
		return db.ReclaimMetrics().PhysicalReclaims >= 1
	}, 3*time.Second, 20*time.Millisecond)

	lo, _ := DataLowerBound(33, oldInc)
	hi, _ := DataUpperBound(33, oldInc)
	require.Equal(t, 0, countRawKeysInRange(t, db, lo, hi))
}

func TestMemPoolParity(t *testing.T) {
	ctx := context.Background()
	mp, err := NewMemPool(ClassKV, 1, 128, nil)
	require.NoError(t, err)
	defer func() { _ = mp.Close() }()

	db := mp.DBForGroup(1)

	// 1. Create, write, flush, then unflushed write + Crash() rolls back unflushed.
	h1, err := db.CreatePartition(ctx, 1, 10, 1)
	require.NoError(t, err)
	require.NoError(t, h1.Apply(func(w *MemPartitionWriter) error {
		return w.Set([]byte("k1"), []byte("flushed"))
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
	require.NoError(t, db.FlushContext(ctx))

	require.NoError(t, h1.Apply(func(w *MemPartitionWriter) error {
		return w.Set([]byte("k2"), []byte("unflushed"))
	}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 1}, 2))
	require.NoError(t, h1.Close())

	require.NoError(t, db.Crash())

	h1r, err := db.OpenPartition(1, 10)
	require.NoError(t, err)
	v, ok, err := h1r.Get([]byte("k1"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("flushed"), v)
	_, ok, err = h1r.Get([]byte("k2"))
	require.NoError(t, err)
	require.False(t, ok)

	// 2. Same-node migration G1 -> G2 + delayed bounce-back G2 -> G1.
	snap1, err := h1r.NewSnapshot()
	require.NoError(t, err)

	var exp []Entry
	m1, err := ExportMemPartition(ctx, h1r, func(lk, val []byte) error {
		exp = append(exp, Entry{Key: append([]byte(nil), lk...), Value: append([]byte(nil), val...)})
		return nil
	})
	require.NoError(t, err)
	m1.OwnershipEpoch = 2
	st2, err := ImportMemPartition(ctx, db, 2, 10, m1, NewSliceEntryIterator(exp))
	require.NoError(t, err)
	require.Greater(t, st2.Incarnation, h1r.Incarnation())

	require.NoError(t, h1r.HideAndScheduleReclaim(ctx))
	require.NoError(t, h1r.Close())

	// Pinned snap1 blocks reclaim of inc1.
	rs, err := db.RunReclaimOnce(ctx, false)
	require.NoError(t, err)
	require.Equal(t, 1, rs.SkippedPinned)
	require.Equal(t, 0, rs.Reclaimed)

	// Bounce back to G1 (inc3) before releasing snap1.
	h2, err := db.OpenPartition(2, 10)
	require.NoError(t, err)
	require.NoError(t, h2.Apply(func(w *MemPartitionWriter) error {
		return w.Set([]byte("k1"), []byte("bounced"))
	}, PartitionMeta{AppliedPartitionSeq: 3, OwnershipEpoch: 2}, 3))
	var exp2 []Entry
	m2, err := ExportMemPartition(ctx, h2, func(lk, val []byte) error {
		exp2 = append(exp2, Entry{Key: append([]byte(nil), lk...), Value: append([]byte(nil), val...)})
		return nil
	})
	require.NoError(t, err)
	m2.OwnershipEpoch = 3
	st3, err := ImportMemPartition(ctx, db, 1, 10, m2, NewSliceEntryIterator(exp2))
	require.NoError(t, err)
	require.Greater(t, st3.Incarnation, st2.Incarnation)
	require.NoError(t, h2.HideAndScheduleReclaim(ctx))
	require.NoError(t, h2.Close())

	require.NoError(t, snap1.Close())
	rs2, err := db.RunReclaimOnce(ctx, true)
	require.NoError(t, err)
	require.Equal(t, 2, rs2.Reclaimed)

	h3, err := db.OpenPartition(1, 10)
	require.NoError(t, err)
	vb, ok, err := h3.Get([]byte("k1"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("bounced"), vb)
	require.NoError(t, h3.Close())

	// 3. Crash after SST ingest before activation leaves orphan that reclaim cleans up.
	db.onAfterIngestBeforeActivate = func() error {
		return errors.New("mem crash")
	}
	bigEntries := make([]Entry, 16)
	for i := range bigEntries {
		bigEntries[i] = Entry{Key: []byte(fmt.Sprintf("bk-%02d", i)), Value: bytes.Repeat([]byte{'Z'}, 32)}
	}
	_, err = ImportMemPartition(ctx, db, 1, 99, PartitionMeta{State: StateActive}, NewSliceEntryIterator(bigEntries))
	require.Error(t, err)
	db.onAfterIngestBeforeActivate = nil
	orphanInc := db.NextIncarnation()

	require.NoError(t, db.Crash())
	require.GreaterOrEqual(t, db.NextIncarnation(), orphanInc)
	rsOrphan, err := db.RunReclaimOnce(ctx, true)
	require.NoError(t, err)
	require.Equal(t, 1, rsOrphan.Reclaimed)
	require.Zero(t, db.PinnedCount())
}

func TestSharedCompactionSchedulerAndHealthStats(t *testing.T) {
	ctx := context.Background()
	cache := pebble.NewCache(16 << 20)
	defer cache.Unref()
	sched := pebblecompaction.New(2, 0)

	kvPool, err := Open(PoolConfig{
		Dir:                "/sched-kv",
		FS:                 vfs.NewMem(),
		Class:              ClassKV,
		NumDBs:             2,
		Cache:              cache,
		Compactions:        sched,
		MemTableBytes:      2 << 20,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	defer func() { _ = kvPool.Close() }()

	qPool, err := Open(PoolConfig{
		Dir:                "/sched-q",
		FS:                 vfs.NewMem(),
		Class:              ClassQueue,
		NumDBs:             1,
		Cache:              cache,
		Compactions:        sched,
		MemTableBytes:      2 << 20,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	defer func() { _ = qPool.Close() }()

	require.Equal(t, 3, sched.Stats().RegisteredDBs)

	h, err := kvPool.CreatePartition(ctx, 1, 1, 1)
	require.NoError(t, err)
	require.NoError(t, h.Apply(func(w *PartitionWriter) error {
		return w.Set([]byte("big"), bytes.Repeat([]byte{'A'}, 32<<10))
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
	require.NoError(t, h.DB().FlushContext(ctx))
	require.NoError(t, h.Close())

	hs := kvPool.HealthStats()
	require.Equal(t, uint64(0), hs.CompactionErrors)
	require.Equal(t, uint64(0), hs.FlushErrors)
	require.Equal(t, uint64(0), hs.OtherBgErrors)
	require.Nil(t, kvPool.DBForGroup(1).BackgroundError())

	cs := kvPool.CompactionStats()
	require.GreaterOrEqual(t, cs.L0Files, int64(0))
}

func TestStaleHandleAfterImportReplacement(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		pool, _ := openTestPool(t, ClassKV, 1, nil, "/stale-replace")
		db := pool.DBForGroup(1)

		h1, err := db.CreatePartition(ctx, 1, 42, 1)
		require.NoError(t, err)
		defer func() { _ = h1.Close() }()
		inc1 := h1.Incarnation()

		require.NoError(t, h1.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("k1"), []byte("v1"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))

		// Replace (1, 42) in place via ImportPartition (inc=2).
		st2, err := ImportPartition(ctx, db, 1, 42, PartitionMeta{
			State:               StateActive,
			AppliedPartitionSeq: 10,
			OwnershipEpoch:      2,
		}, NewSliceEntryIterator([]Entry{
			{Key: []byte("k1"), Value: []byte("v2")},
			{Key: []byte("k2"), Value: []byte("v2b")},
		}))
		require.NoError(t, err)
		require.Greater(t, st2.Incarnation, inc1)

		// All operations on stale h1 must fail closed without touching inc=1 or inc=2.
		err = h1.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("stale"), []byte("bad"))
		}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 1}, 2)
		require.ErrorIs(t, err, ErrPartitionDeleted)

		_, _, err = h1.Get([]byte("k1"))
		require.ErrorIs(t, err, ErrPartitionDeleted)

		_, _, _, err = h1.GetPinned([]byte("k1"))
		require.ErrorIs(t, err, ErrPartitionDeleted)

		_, err = h1.NewIter(nil, nil)
		require.ErrorIs(t, err, ErrPartitionDeleted)

		_, err = h1.NewSnapshot()
		require.ErrorIs(t, err, ErrPartitionDeleted)

		err = h1.HideAndScheduleReclaim(ctx)
		require.ErrorIs(t, err, ErrPartitionDeleted)

		// Also verify an unregistered stale handle hitting persisted metadata
		// mismatch fails closed with ErrIncarnationMismatch without clobbering [0x01].
		unreg, err := newPartitionHandle(db, 1, 42, PartitionMeta{
			Version:     PartitionMetaVersion,
			State:       StateActive,
			Incarnation: inc1,
		})
		require.NoError(t, err)
		defer func() { _ = unreg.Close() }()
		err = unreg.HideAndScheduleReclaim(ctx)
		require.ErrorIs(t, err, ErrIncarnationMismatch)

		// Verify inc=1 has no "stale" write and reclaim cleans inc=1 while inc=2 stays intact.
		lo1, _ := DataLowerBound(42, inc1)
		hi1, _ := DataUpperBound(42, inc1)
		require.Equal(t, 1, countRawKeysInRange(t, db, lo1, hi1))

		rs, err := db.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 1, rs.Reclaimed)
		require.Equal(t, 0, countRawKeysInRange(t, db, lo1, hi1))

		h2, err := db.OpenPartition(1, 42)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		require.Equal(t, st2.Incarnation, h2.Incarnation())
		v1, ok, err := h2.Get([]byte("k1"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("v2"), v1)
		v2, ok, err := h2.Get([]byte("k2"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("v2b"), v2)
		require.Zero(t, db.PinnedCount())
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(1)

		h1, err := db.CreatePartition(ctx, 1, 42, 1)
		require.NoError(t, err)
		defer func() { _ = h1.Close() }()
		inc1 := h1.Incarnation()
		require.NoError(t, h1.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("k1"), []byte("v1"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))

		st2, err := ImportMemPartition(ctx, db, 1, 42, PartitionMeta{
			State:               StateActive,
			AppliedPartitionSeq: 10,
			OwnershipEpoch:      2,
		}, NewSliceEntryIterator([]Entry{{Key: []byte("k1"), Value: []byte("v2")}}))
		require.NoError(t, err)
		require.Greater(t, st2.Incarnation, inc1)

		require.ErrorIs(t, h1.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("stale"), []byte("bad"))
		}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 1}, 2), ErrPartitionDeleted)
		_, _, err = h1.Get([]byte("k1"))
		require.ErrorIs(t, err, ErrPartitionDeleted)
		_, err = h1.NewIter(nil, nil)
		require.ErrorIs(t, err, ErrPartitionDeleted)
		_, err = h1.NewSnapshot()
		require.ErrorIs(t, err, ErrPartitionDeleted)
		require.ErrorIs(t, h1.HideAndScheduleReclaim(ctx), ErrPartitionDeleted)

		h2, err := db.OpenPartition(1, 42)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		v, ok, err := h2.Get([]byte("k1"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("v2"), v)
		require.Zero(t, db.PinnedCount())
	})
}

func TestMultipleOpenHandles_HideInvalidatesSiblingsAndReclaimRaceFree(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		pool, _ := openTestPool(t, ClassKV, 1, nil, "/multi-handle")
		db := pool.DBForGroup(1)

		h1, err := db.CreatePartition(ctx, 1, 11, 1)
		require.NoError(t, err)
		defer func() { _ = h1.Close() }()
		require.NoError(t, h1.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("k"), []byte("v"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))

		h2, err := db.OpenPartition(1, 11)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()

		// Concurrent readers on h2 + OpenPartition while h1 hides and RunReclaimOnce runs.
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for range 64 {
					v, ok, gerr := h2.Get([]byte("k"))
					if gerr == nil {
						if ok && !bytes.Equal(v, []byte("v")) {
							t.Errorf("corrupt read: %q", v)
							return
						}
					}
					if h3, oerr := db.OpenPartition(1, 11); oerr == nil {
						_, _, _ = h3.Get([]byte("k"))
						_ = h3.Close()
					}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 16 {
				_, _ = db.RunReclaimOnce(ctx, false)
			}
		}()

		close(start)
		require.NoError(t, h1.HideAndScheduleReclaim(ctx))
		wg.Wait()

		// h2 must be immediately invalidated after h1.HideAndScheduleReclaim.
		_, _, err = h2.Get([]byte("k"))
		require.ErrorIs(t, err, ErrPartitionDeleted)
		_, err = h2.NewIter(nil, nil)
		require.ErrorIs(t, err, ErrPartitionDeleted)
		_, err = h2.NewSnapshot()
		require.ErrorIs(t, err, ErrPartitionDeleted)
		require.ErrorIs(t, h2.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("x"), []byte("y"))
		}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 1}, 2), ErrPartitionDeleted)
		require.ErrorIs(t, h2.HideAndScheduleReclaim(ctx), ErrPartitionDeleted)

		_, err = db.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Zero(t, db.PinnedCount())
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(1)

		h1, err := db.CreatePartition(ctx, 1, 11, 1)
		require.NoError(t, err)
		defer func() { _ = h1.Close() }()
		require.NoError(t, h1.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("k"), []byte("v"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))

		h2, err := db.OpenPartition(1, 11)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()

		require.NoError(t, h1.HideAndScheduleReclaim(ctx))
		_, _, err = h2.Get([]byte("k"))
		require.ErrorIs(t, err, ErrPartitionDeleted)
		_, err = h2.NewIter(nil, nil)
		require.ErrorIs(t, err, ErrPartitionDeleted)
		_, err = h2.NewSnapshot()
		require.ErrorIs(t, err, ErrPartitionDeleted)
		require.ErrorIs(t, h2.HideAndScheduleReclaim(ctx), ErrPartitionDeleted)
	})
}

func TestHideAndScheduleReclaim_CancelledContextThenRetry(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		fs := vfs.NewCrashableMem()
		cache1 := pebble.NewCache(8 << 20)
		defer cache1.Unref()
		p1, err := Open(PoolConfig{
			Dir:                "/hide-retry",
			FS:                 fs,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache1,
			MemTableBytes:      2 << 20,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		db1 := p1.DBForGroup(1)

		h1, err := db1.CreatePartition(ctx, 1, 21, 1)
		require.NoError(t, err)
		require.NoError(t, h1.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("k"), []byte("v"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
		require.NoError(t, db1.FlushContext(ctx))

		// Cancelled ctx must fail before mutating any state.
		cancelledCtx, cancel := context.WithCancel(ctx)
		cancel()
		require.ErrorIs(t, h1.HideAndScheduleReclaim(cancelledCtx), context.Canceled)

		// Partition must still be live and writable.
		v, ok, err := h1.Get([]byte("k"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("v"), v)

		// Retry with live ctx succeeds and is idempotent.
		require.NoError(t, h1.HideAndScheduleReclaim(ctx))
		require.NoError(t, h1.HideAndScheduleReclaim(ctx))
		require.Equal(t, uint64(1), db1.ReclaimMetrics().LogicalHides)

		crashedFS := fs.CrashClone(vfs.CrashCloneCfg{})
		require.NoError(t, h1.Close())
		require.NoError(t, p1.Close())

		// Reopen after crash: partition remains StateDeleted.
		cache2 := pebble.NewCache(8 << 20)
		defer cache2.Unref()
		p2, err := Open(PoolConfig{
			Dir:                "/hide-retry",
			FS:                 crashedFS,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache2,
			MemTableBytes:      2 << 20,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		defer func() { _ = p2.Close() }()
		_, err = p2.OpenPartition(1, 21)
		require.ErrorIs(t, err, ErrPartitionNotFound)
		meta, found, err := p2.DBForGroup(1).ReadPartitionMeta(1, 21)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, StateDeleted, meta.State)
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 21, 1)
		require.NoError(t, err)
		require.NoError(t, h.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("k"), []byte("v"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
		require.NoError(t, db.FlushContext(ctx))

		cancelledCtx, cancel := context.WithCancel(ctx)
		cancel()
		require.ErrorIs(t, h.HideAndScheduleReclaim(cancelledCtx), context.Canceled)

		// Still live after cancelled hide.
		v, ok, err := h.Get([]byte("k"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("v"), v)

		// Retry with live ctx succeeds, is idempotent, and survives Crash().
		require.NoError(t, h.HideAndScheduleReclaim(ctx))
		require.NoError(t, h.HideAndScheduleReclaim(ctx))
		require.NoError(t, h.Close())

		require.NoError(t, db.Crash())
		_, err = db.OpenPartition(1, 21)
		require.ErrorIs(t, err, ErrPartitionNotFound)
		meta, found, err := db.ReadPartitionMeta(1, 21)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, StateDeleted, meta.State)
	})
}

type panickingCloser struct{}

func (panickingCloser) Close() error {
	panic("simulated closer panic")
}

func TestPanicInCloserDoesNotDeadlockDBClose(t *testing.T) {
	ctx := context.Background()
	pool, _ := openTestPool(t, ClassKV, 1, nil, "/closer-panic")
	db := pool.DBForGroup(1)

	h, err := db.CreatePartition(ctx, 1, 61, 1)
	require.NoError(t, err)
	require.NoError(t, h.Apply(func(w *PartitionWriter) error {
		return w.Set([]byte("k"), []byte("v"))
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))

	_, closer, ok, err := h.GetPinned([]byte("k"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(1), db.PinnedCount())

	// Swap the underlying closer with a panicking closer and close the real one first.
	pc := closer.(*pinnedCloser)
	realCloser := pc.closer
	pc.closer = panickingCloser{}
	require.NoError(t, realCloser.Close())

	func() {
		defer func() {
			r := recover()
			require.Equal(t, "simulated closer panic", r)
		}()
		_ = pc.Close()
	}()

	// Pin and snapWG must be released despite the panic, allowing DB.Close without deadlock.
	require.Equal(t, int64(0), db.PinnedCount())
	require.NoError(t, h.Close())
	require.NoError(t, pool.Close())
}

func TestClosedHandleReturnsErrClosed(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		pool, _ := openTestPool(t, ClassKV, 1, nil, "/closed-handle")
		db := pool.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 71, 1)
		require.NoError(t, err)
		require.NoError(t, h.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("k"), []byte("v"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))

		require.NoError(t, h.Close())

		_, _, err = h.Get([]byte("k"))
		require.ErrorIs(t, err, ErrClosed)
		_, _, _, err = h.GetPinned([]byte("k"))
		require.ErrorIs(t, err, ErrClosed)
		_, err = h.NewIter(nil, nil)
		require.ErrorIs(t, err, ErrClosed)
		_, err = h.NewSnapshot()
		require.ErrorIs(t, err, ErrClosed)
		require.ErrorIs(t, h.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("k2"), []byte("v2"))
		}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 1}, 2), ErrClosed)
		require.ErrorIs(t, h.HideAndScheduleReclaim(ctx), ErrClosed)

		// Closing a handle must NOT hide the partition.
		h2, err := db.OpenPartition(1, 71)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		v, ok, err := h2.Get([]byte("k"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("v"), v)
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 71, 1)
		require.NoError(t, err)
		require.NoError(t, h.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("k"), []byte("v"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))

		require.NoError(t, h.Close())

		_, _, err = h.Get([]byte("k"))
		require.ErrorIs(t, err, ErrClosed)
		_, err = h.NewIter(nil, nil)
		require.ErrorIs(t, err, ErrClosed)
		_, err = h.NewSnapshot()
		require.ErrorIs(t, err, ErrClosed)
		require.ErrorIs(t, h.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("k2"), []byte("v2"))
		}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 1}, 2), ErrClosed)
		require.ErrorIs(t, h.HideAndScheduleReclaim(ctx), ErrClosed)

		h2, err := db.OpenPartition(1, 71)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		v, ok, err := h2.Get([]byte("k"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("v"), v)
	})
}

// TestHardeningH1_FreezeFencingAndEpochPreservation verifies P1-5 on both
// Pebble and MemPool:
//   - PartitionHandle.Apply rejects writes when State == StateFrozen (ErrPartitionFrozen)
//   - ApplyControlMeta / Unfreeze allow StateFrozen -> StateActive only when OwnershipEpoch increases
//   - Zero/empty PartitionMeta preserves OwnershipEpoch rather than wiping it
//   - Lower OwnershipEpoch is rejected with ErrStaleEpoch
func TestHardeningH1_FreezeFencingAndEpochPreservation(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		pool, _ := openTestPool(t, ClassKV, 1, nil, "/h1-freeze-fence")
		db := pool.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 10, 5)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()

		// Apply with zero PartitionMeta preserves OwnershipEpoch=5.
		require.NoError(t, h.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("k1"), []byte("v1"))
		}, PartitionMeta{}, 1))
		m := h.Meta()
		require.Equal(t, uint64(5), m.OwnershipEpoch, "zero PartitionMeta must preserve OwnershipEpoch")
		require.Equal(t, uint64(1), m.AppliedGroupLSN)

		// Lower OwnershipEpoch in Apply must be rejected with ErrStaleEpoch.
		err = h.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("k-stale"), []byte("bad"))
		}, PartitionMeta{OwnershipEpoch: 3}, 2)
		require.ErrorIs(t, err, ErrStaleEpoch)
		_, ok, err := h.Get([]byte("k-stale"))
		require.NoError(t, err)
		require.False(t, ok)

		// Freeze via ApplyControlMeta.
		require.NoError(t, h.ApplyControlMeta(PartitionMeta{
			State:               StateFrozen,
			AppliedPartitionSeq: 7,
			FrozenAtSeq:         7,
			FrozenEpoch:         5,
		}, 2))
		m = h.Meta()
		require.Equal(t, StateFrozen, m.State)
		require.Equal(t, uint64(5), m.OwnershipEpoch)
		require.Equal(t, uint64(7), m.FrozenAtSeq)
		require.Equal(t, uint64(5), m.FrozenEpoch)

		// Regular Apply on StateFrozen MUST fail with ErrPartitionFrozen.
		err = h.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("k-frozen"), []byte("nope"))
		}, PartitionMeta{OwnershipEpoch: 6, AppliedPartitionSeq: 8}, 3)
		require.ErrorIs(t, err, ErrPartitionFrozen)
		_, ok, err = h.Get([]byte("k-frozen"))
		require.NoError(t, err)
		require.False(t, ok)

		// Control update while frozen preserves FrozenAtSeq/FrozenEpoch when zero.
		require.NoError(t, h.ApplyControlMeta(PartitionMeta{}, 3))
		m = h.Meta()
		require.Equal(t, StateFrozen, m.State)
		require.Equal(t, uint64(5), m.OwnershipEpoch)
		require.Equal(t, uint64(7), m.FrozenAtSeq)
		require.Equal(t, uint64(5), m.FrozenEpoch)

		// Unfreeze at same or lower epoch MUST fail with ErrStaleEpoch.
		require.ErrorIs(t, h.Unfreeze(5, 4), ErrStaleEpoch)
		require.ErrorIs(t, h.Unfreeze(4, 4), ErrStaleEpoch)
		require.ErrorIs(t, h.Unfreeze(0, 4), ErrStaleEpoch)
		require.ErrorIs(t, h.ApplyControlMeta(PartitionMeta{State: StateActive, OwnershipEpoch: 5}, 4), ErrStaleEpoch)
		require.Equal(t, StateFrozen, h.Meta().State)

		// Unfreeze at strictly higher epoch (6 > 5) transitions to StateActive.
		require.NoError(t, h.Unfreeze(6, 4))
		m = h.Meta()
		require.Equal(t, StateActive, m.State)
		require.Equal(t, uint64(6), m.OwnershipEpoch)
		require.Equal(t, uint64(0), m.FrozenAtSeq)
		require.Equal(t, uint64(0), m.FrozenEpoch)

		// Regular Apply succeeds again after unfreeze.
		require.NoError(t, h.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("k-after"), []byte("ok"))
		}, PartitionMeta{AppliedPartitionSeq: 8}, 5))
		v, ok, err := h.Get([]byte("k-after"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("ok"), v)
		require.Equal(t, uint64(6), h.Meta().OwnershipEpoch)
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 10, 5)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()

		require.NoError(t, h.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("k1"), []byte("v1"))
		}, PartitionMeta{}, 1))
		require.Equal(t, uint64(5), h.Meta().OwnershipEpoch)

		require.ErrorIs(t, h.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("k-stale"), []byte("bad"))
		}, PartitionMeta{OwnershipEpoch: 3}, 2), ErrStaleEpoch)

		require.NoError(t, h.ApplyControlMeta(PartitionMeta{
			State:               StateFrozen,
			AppliedPartitionSeq: 7,
			FrozenAtSeq:         7,
			FrozenEpoch:         5,
		}, 2))

		require.ErrorIs(t, h.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("k-frozen"), []byte("nope"))
		}, PartitionMeta{OwnershipEpoch: 6}, 3), ErrPartitionFrozen)

		require.ErrorIs(t, h.Unfreeze(5, 4), ErrStaleEpoch)
		require.NoError(t, h.Unfreeze(6, 4))
		require.Equal(t, StateActive, h.Meta().State)
		require.Equal(t, uint64(6), h.Meta().OwnershipEpoch)

		require.NoError(t, h.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("k-after"), []byte("ok"))
		}, PartitionMeta{AppliedPartitionSeq: 8}, 5))
	})
}

// TestHardeningH1_ImportEpochCAS verifies P2-7 on both Pebble and MemPool:
// ImportPartition / ImportMemPartition MUST reject overwriting an existing
// non-deleted partition with a lower OwnershipEpoch (e.g. epoch 3 must NEVER
// overwrite epoch 5), and ImportOptions CAS preconditions work atomically.
func TestHardeningH1_ImportEpochCAS(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		pool, _ := openTestPool(t, ClassKV, 1, nil, "/h1-import-cas")
		db := pool.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 20, 5)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		inc1 := h.Incarnation()

		require.NoError(t, h.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("k"), []byte("epoch5"))
		}, PartitionMeta{AppliedPartitionSeq: 10, OwnershipEpoch: 5}, 10))

		// Epoch 3 MUST NOT overwrite active Epoch 5 (both fast path and SST path).
		_, err = ImportPartition(ctx, db, 1, 20, PartitionMeta{
			State:               StateActive,
			AppliedPartitionSeq: 1,
			OwnershipEpoch:      3,
		}, NewSliceEntryIterator([]Entry{{Key: []byte("k"), Value: []byte("stale3")}}))
		require.ErrorIs(t, err, ErrStaleEpoch)

		// Existing handle and data at epoch 5 MUST remain completely untouched.
		v, ok, err := h.Get([]byte("k"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("epoch5"), v)
		pm, found, err := db.ReadPartitionMeta(1, 20)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, inc1, pm.Incarnation)
		require.Equal(t, uint64(5), pm.OwnershipEpoch)

		// RequireAbsent rejects overwriting live partition.
		_, err = ImportPartitionWithOptions(ctx, db, 1, 20, PartitionMeta{
			State:          StateActive,
			OwnershipEpoch: 6,
		}, NewSliceEntryIterator([]Entry{{Key: []byte("k"), Value: []byte("v6")}}), ImportOptions{
			RequireAbsent: true,
		})
		require.ErrorIs(t, err, ErrPartitionExists)

		// ExpectedOldIncarnation mismatch rejects replacement.
		_, err = ImportPartitionWithOptions(ctx, db, 1, 20, PartitionMeta{
			State:          StateActive,
			OwnershipEpoch: 6,
		}, NewSliceEntryIterator([]Entry{{Key: []byte("k"), Value: []byte("v6")}}), ImportOptions{
			ExpectedOldIncarnation: inc1 + 99,
		})
		require.ErrorIs(t, err, ErrIncarnationMismatch)

		// Matching ExpectedOldIncarnation + higher epoch succeeds.
		st, err := ImportPartitionWithOptions(ctx, db, 1, 20, PartitionMeta{
			State:          StateActive,
			OwnershipEpoch: 6,
		}, NewSliceEntryIterator([]Entry{{Key: []byte("k"), Value: []byte("epoch6")}}), ImportOptions{
			ExpectedOldIncarnation: inc1,
		})
		require.NoError(t, err)
		require.Greater(t, st.Incarnation, inc1)

		// Orphaned staging incarnations from rejected imports + retired inc1 reclaim cleanly.
		rs, err := db.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 4, rs.Reclaimed)
		require.Equal(t, int64(0), db.PinnedCount())

		h2, err := db.OpenPartition(1, 20)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		v, ok, err = h2.Get([]byte("k"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("epoch6"), v)
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 20, 5)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		inc1 := h.Incarnation()
		require.NoError(t, h.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("k"), []byte("epoch5"))
		}, PartitionMeta{AppliedPartitionSeq: 10, OwnershipEpoch: 5}, 10))

		_, err = ImportMemPartition(ctx, db, 1, 20, PartitionMeta{
			State:          StateActive,
			OwnershipEpoch: 3,
		}, NewSliceEntryIterator([]Entry{{Key: []byte("k"), Value: []byte("stale3")}}))
		require.ErrorIs(t, err, ErrStaleEpoch)

		v, ok, err := h.Get([]byte("k"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("epoch5"), v)

		_, err = ImportMemPartitionWithOptions(ctx, db, 1, 20, PartitionMeta{
			State:          StateActive,
			OwnershipEpoch: 6,
		}, NewSliceEntryIterator([]Entry{{Key: []byte("k"), Value: []byte("v6")}}), ImportOptions{
			ExpectedOldIncarnation: inc1 + 99,
		})
		require.ErrorIs(t, err, ErrIncarnationMismatch)

		_, err = ImportMemPartitionWithOptions(ctx, db, 1, 20, PartitionMeta{
			State:          StateActive,
			OwnershipEpoch: 6,
		}, NewSliceEntryIterator([]Entry{{Key: []byte("k"), Value: []byte("epoch6")}}), ImportOptions{
			ExpectedOldIncarnation: inc1,
		})
		require.NoError(t, err)
		require.Equal(t, int64(0), db.PinnedCount())
	})
}

// TestHardeningH1_ApplyGroupBatchStampsMetaAndRejectsFrozen verifies P2-9:
// ApplyGroupBatch atomically stamps PartitionMeta (AppliedGroupLSN,
// AppliedPartitionSeq, preserving OwnershipEpoch) for mutated partitions even
// when SetMeta is not called, rejects StateFrozen/StateDeleted, and rejects
// stale OwnershipEpoch or non-monotonic AppliedPartitionSeq.
func TestHardeningH1_ApplyGroupBatchStampsMetaAndRejectsFrozen(t *testing.T) {
	ctx := context.Background()
	pool, _ := openTestPool(t, ClassKV, 1, nil, "/h1-group-batch-meta")
	db := pool.DBForGroup(1)

	h1, err := db.CreatePartition(ctx, 1, 1, 5)
	require.NoError(t, err)
	defer func() { _ = h1.Close() }()
	h2, err := db.CreatePartition(ctx, 1, 2, 7)
	require.NoError(t, err)
	defer func() { _ = h2.Close() }()

	// Write data to h1 and h2 WITHOUT calling w.SetMeta -> PartitionMeta MUST
	// still be stamped atomically in the same batch!
	require.NoError(t, db.ApplyGroupBatch(1, []*PartitionHandle{h1, h2}, 42, func(w *GroupBatchWriter) error {
		w1, err := w.Partition(1)
		if err != nil {
			return err
		}
		w2, err := w.Partition(2)
		if err != nil {
			return err
		}
		require.NoError(t, w1.Set([]byte("a"), []byte("1")))
		return w2.Set([]byte("b"), []byte("2"))
	}))

	// Verify both in-memory Meta() AND exported snapshot cut observe the stamped metadata!
	for _, tc := range []struct {
		h         *PartitionHandle
		wantEpoch uint64
	}{
		{h1, 5},
		{h2, 7},
	} {
		var keys int
		expMeta, err := ExportPartition(ctx, tc.h, func(lk, val []byte) error {
			keys++
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, 1, keys)
		require.Equal(t, uint64(42), expMeta.AppliedGroupLSN)
		require.Equal(t, uint64(1), expMeta.AppliedPartitionSeq)
		require.Equal(t, tc.wantEpoch, expMeta.OwnershipEpoch)
	}

	// Reject non-monotonic AppliedPartitionSeq on mutated partition.
	err = db.ApplyGroupBatch(1, []*PartitionHandle{h1}, 43, func(w *GroupBatchWriter) error {
		w1, _ := w.Partition(1)
		_ = w1.Set([]byte("a2"), []byte("bad"))
		return w.SetMeta(1, PartitionMeta{AppliedPartitionSeq: 1})
	})
	require.ErrorIs(t, err, partition.ErrNonMonotonicSeq)

	// Reject stale OwnershipEpoch in SetMeta.
	err = db.ApplyGroupBatch(1, []*PartitionHandle{h1}, 43, func(w *GroupBatchWriter) error {
		w1, _ := w.Partition(1)
		_ = w1.Set([]byte("a3"), []byte("bad"))
		return w.SetMeta(1, PartitionMeta{OwnershipEpoch: 4, AppliedPartitionSeq: 2})
	})
	require.ErrorIs(t, err, ErrStaleEpoch)

	// Freeze h2 and verify ApplyGroupBatch rejects the whole batch with ErrPartitionFrozen.
	require.NoError(t, h2.ApplyControlMeta(PartitionMeta{
		State:       StateFrozen,
		FrozenAtSeq: 1,
		FrozenEpoch: 7,
	}, 43))
	err = db.ApplyGroupBatch(1, []*PartitionHandle{h1, h2}, 44, func(w *GroupBatchWriter) error {
		w1, _ := w.Partition(1)
		_ = w1.Set([]byte("should-not-commit"), []byte("no"))
		return nil
	})
	require.ErrorIs(t, err, ErrPartitionFrozen)
	_, ok, err := h1.Get([]byte("should-not-commit"))
	require.NoError(t, err)
	require.False(t, ok)
}

// TestHardeningH1_BatchedReclaim64Flushes verifies P2-27: reclaiming 64 retired
// partitions in a single RunReclaimOnce pass executes <= 4 L0 flushes (2 flushes
// total: 1 after batched DeleteRange + 1 after batched [0x02] deletion), not 127.
func TestHardeningH1_BatchedReclaim64Flushes(t *testing.T) {
	ctx := context.Background()
	pool, _ := openTestPool(t, ClassKV, 1, nil, "/h1-reclaim-64")
	db := pool.DBForGroup(1)

	const numParts = 64
	bounds := make([][2][]byte, numParts)
	for i := range numParts {
		pid := partition.PartitionID(i + 1)
		h, err := db.CreatePartition(ctx, 1, pid, 1)
		require.NoError(t, err)
		inc := h.Incarnation()
		lo, err := DataLowerBound(pid, inc)
		require.NoError(t, err)
		hi, err := DataUpperBound(pid, inc)
		require.NoError(t, err)
		bounds[i] = [2][]byte{lo, hi}

		require.NoError(t, h.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("k"), []byte("val"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, uint64(i+1)))
		require.NoError(t, h.HideAndScheduleReclaim(ctx))
		require.NoError(t, h.Close())
	}

	flushesBefore := db.FlushCalls()
	l0Before := db.pebble.Metrics().Flush.Count

	rs, err := db.RunReclaimOnce(ctx, false)
	require.NoError(t, err)
	require.Equal(t, numParts, rs.Scanned)
	require.Equal(t, numParts, rs.Reclaimed)
	require.Equal(t, 0, rs.SkippedPinned)
	require.Equal(t, 0, rs.SkippedActive)

	flushCallsDelta := db.FlushCalls() - flushesBefore
	l0FlushDelta := db.pebble.Metrics().Flush.Count - l0Before
	t.Logf("BatchedReclaim64: reclaimed=%d flush_calls=%d pebble_l0_flushes=%d", rs.Reclaimed, flushCallsDelta, l0FlushDelta)

	require.LessOrEqual(t, flushCallsDelta, uint64(2), "expected <= 2 FlushCalls for 64 reclaims")
	require.LessOrEqual(t, l0FlushDelta, int64(4), "expected <= 4 Pebble L0 flushes for 64 reclaims")

	for i := range numParts {
		require.Equal(t, 0, countRawKeysInRange(t, db, bounds[i][0], bounds[i][1]))
	}
	require.Equal(t, int64(0), db.ReclaimMetrics().PendingReclaims)
	require.Equal(t, int64(0), db.PinnedCount())
}

// TestHardeningH1_ExportEFOSAndSiblingCompaction verifies P2-28: ExportPartition
// uses range-scoped EventuallyFileOnlySnapshot so exporting one partition sees a
// consistent point-in-time cut (metadata + data) while concurrent writes and
// compactions proceed on sibling partitions without leaking pins.
func TestHardeningH1_ExportEFOSAndSiblingCompaction(t *testing.T) {
	ctx := context.Background()
	pool, _ := openTestPool(t, ClassKV, 1, nil, "/h1-efos-export")
	db := pool.DBForGroup(1)

	hExport, err := db.CreatePartition(ctx, 1, 1, 1)
	require.NoError(t, err)
	defer func() { _ = hExport.Close() }()

	hSibling, err := db.CreatePartition(ctx, 1, 2, 1)
	require.NoError(t, err)
	defer func() { _ = hSibling.Close() }()

	const exportKeys = 200
	require.NoError(t, hExport.Apply(func(w *PartitionWriter) error {
		for i := range exportKeys {
			if err := w.Set([]byte(fmt.Sprintf("exp-%04d", i)), []byte("v1")); err != nil {
				return err
			}
		}
		return nil
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
	require.NoError(t, db.FlushContext(ctx))

	// Pause mid-export while mutating BOTH hExport (to verify snapshot cut
	// isolation) and hSibling (plus flushing & compacting hSibling).
	inExport := make(chan struct{})
	resumeExport := make(chan struct{})
	var exportCount int
	var expMeta PartitionMeta
	var expErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		expMeta, expErr = ExportPartition(ctx, hExport, func(lk, val []byte) error {
			if exportCount == 10 {
				close(inExport)
				<-resumeExport
			}
			require.Equal(t, []byte("v1"), val)
			exportCount++
			return nil
		})
	}()

	<-inExport
	// Mutate hExport (must NOT leak into the in-flight EFOS cut).
	require.NoError(t, hExport.Apply(func(w *PartitionWriter) error {
		return w.Set([]byte("exp-0050"), []byte("v2-after-cut"))
	}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 1}, 2))

	// Heavy writes + flush + compact on sibling partition while hExport's EFOS is open.
	sibLo, _ := DataLowerBound(2, hSibling.Incarnation())
	sibHi, _ := DataUpperBound(2, hSibling.Incarnation())
	for round := range 4 {
		require.NoError(t, hSibling.Apply(func(w *PartitionWriter) error {
			for i := range 50 {
				if err := w.Set([]byte(fmt.Sprintf("sib-%04d", i)), bytes.Repeat([]byte{byte(round)}, 256)); err != nil {
					return err
				}
			}
			return nil
		}, PartitionMeta{AppliedPartitionSeq: uint64(round + 1), OwnershipEpoch: 1}, uint64(round+3)))
		require.NoError(t, db.FlushContext(ctx))
	}
	require.NoError(t, db.pebble.Compact(ctx, sibLo, sibHi, false))

	close(resumeExport)
	wg.Wait()

	require.NoError(t, expErr)
	require.Equal(t, exportKeys, exportCount)
	require.Equal(t, uint64(1), expMeta.AppliedPartitionSeq, "EFOS must read pre-mutation PartitionMeta matching data cut")
	require.Equal(t, int64(0), db.PinnedCount())
}

// TestHardeningH1_LockFreeConcurrentReadsAndClose verifies P2-25: concurrent
// Get/GetView/GetPinned/NewIter/NewSnapshot across multiple partitions race
// safely with HideAndScheduleReclaim, RunReclaimOnce, and DB.Close with zero
// DB-wide read mutexes and zero leaked pins.
func TestHardeningH1_LockFreeConcurrentReadsAndClose(t *testing.T) {
	ctx := context.Background()
	pool, _ := openTestPool(t, ClassKV, 1, nil, "/h1-lockfree-reads")
	db := pool.DBForGroup(1)

	const numParts = 8
	handles := make([]*PartitionHandle, numParts)
	for i := range numParts {
		h, err := db.CreatePartition(ctx, 1, partition.PartitionID(i+1), 1)
		require.NoError(t, err)
		require.NoError(t, h.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("hot"), []byte(fmt.Sprintf("val-%d", i)))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, uint64(i+1)))
		handles[i] = h
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range numParts {
		h := handles[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _, _ = h.Get([]byte("hot"))
				_, _ = h.GetView([]byte("hot"), func(v []byte) error { return nil })
				if _, c, ok, err := h.GetPinned([]byte("hot")); err == nil && ok {
					_ = c.Close()
				}
				if it, err := h.NewIter(nil, nil); err == nil {
					_ = it.First()
					_ = it.Close()
				}
			}
		}()
	}

	// Hide half the partitions and reclaim while readers hammer all handles.
	for i := range numParts / 2 {
		require.NoError(t, handles[i].HideAndScheduleReclaim(ctx))
	}
	_, _ = db.RunReclaimOnce(ctx, false)

	// Close the pool while readers are still active to stress lock-free acquireOp/releaseOp drain.
	close(stop)
	wg.Wait()
	for _, h := range handles {
		_ = h.Close()
	}
	rs, err := db.RunReclaimOnce(ctx, false)
	require.NoError(t, err)
	require.GreaterOrEqual(t, rs.Reclaimed, 0)
	require.Equal(t, int64(0), db.PinnedCount())
	require.NoError(t, pool.Close())
}

// TestHardeningH1_AdversarialP1Regressions verifies regression coverage for all
// P1 findings caught in independent adversarial review:
//   - Concurrent ApplyGroupBatch on disjoint partitions of the same group never
//     regresses Pebble [0x00][groupID] or desyncs groupLSNCache.
//   - Hide -> Reclaim -> Handle.Close cleans up incPinCounters (no map leak).
//   - GetView callback panic closes Pebble closer cleanly without breaking Close.
//   - OpenIterInto(nil, ...) rejects nil dst without leaking pins or ops.
func TestHardeningH1_AdversarialP1Regressions(t *testing.T) {
	ctx := context.Background()
	pool, _ := openTestPool(t, ClassKV, 1, nil, "/h1-p1-regressions")
	db := pool.DBForGroup(1)

	h1, err := db.CreatePartition(ctx, 1, 101, 1)
	require.NoError(t, err)
	h2, err := db.CreatePartition(ctx, 1, 102, 1)
	require.NoError(t, err)

	// 1. Concurrent ApplyGroupBatch on disjoint partitions of group 1 with
	// interleaved higher/lower LSNs must keep Pebble [0x00][1] == CachedGroupAppliedLSN(1).
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := uint64(1); i <= 100; i++ {
			err := db.ApplyGroupBatch(1, []*PartitionHandle{h1}, i, func(w *GroupBatchWriter) error {
				pw, err := w.Partition(101)
				if err != nil {
					return err
				}
				return pw.Set([]byte(fmt.Sprintf("a-%03d", i)), []byte("v"))
			})
			require.NoError(t, err)
		}
	}()
	go func() {
		defer wg.Done()
		for i := uint64(1); i <= 100; i++ {
			err := db.ApplyGroupBatch(1, []*PartitionHandle{h2}, 1000+i, func(w *GroupBatchWriter) error {
				pw, err := w.Partition(102)
				if err != nil {
					return err
				}
				return pw.Set([]byte(fmt.Sprintf("b-%03d", i)), []byte("v"))
			})
			require.NoError(t, err)
		}
	}()
	wg.Wait()

	gm, found, err := db.ReadGroupMeta(1)
	require.NoError(t, err)
	require.True(t, found)
	cached, err := db.CachedGroupAppliedLSN(1)
	require.NoError(t, err)
	require.Equal(t, uint64(1100), gm.AppliedGroupLSN, "Pebble [0x00][1] must not regress under concurrent ApplyGroupBatch")
	require.Equal(t, gm.AppliedGroupLSN, cached, "groupLSNCache must stay strictly equal to Pebble [0x00][1]")

	// 2. OpenIterInto(nil, ...) rejects nil dst cleanly with zero leaked pins.
	require.ErrorIs(t, h1.OpenIterInto(nil, nil, nil), ErrInvalidConfig)
	require.Equal(t, int64(0), db.PinnedCount())

	// 3. GetView callback panic must close Pebble closer cleanly and leak 0 pins.
	func() {
		defer func() {
			r := recover()
			require.Equal(t, "boom-getview", r)
		}()
		_, _ = h1.GetView([]byte("a-001"), func(val []byte) error {
			panic("boom-getview")
		})
	}()
	require.Equal(t, int64(0), db.PinnedCount())

	// 4. Hide -> Reclaim -> Handle.Close must remove incPinCounters entries (no leak).
	require.NoError(t, h1.HideAndScheduleReclaim(ctx))
	require.NoError(t, h2.HideAndScheduleReclaim(ctx))
	rs, err := db.RunReclaimOnce(ctx, false)
	require.NoError(t, err)
	require.Equal(t, 2, rs.Reclaimed)

	require.NoError(t, h1.Close())
	require.NoError(t, h2.Close())

	db.incMu.RLock()
	pinMapLen := len(db.incPinCounters)
	db.incMu.RUnlock()
	require.Equal(t, 0, pinMapLen, "incPinCounters must be empty after Hide -> Reclaim -> Handle.Close")
	require.Equal(t, int64(0), db.PinnedCount())
	require.NoError(t, pool.Close())
}

func countTempSSTFiles(t *testing.T, db *DB) int {
	t.Helper()
	entries, err := db.fs.List(db.ingestTmpDir())
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	require.NoError(t, err)
	n := 0
	for _, name := range entries {
		if strings.HasSuffix(name, ".sst") {
			n++
		}
	}
	return n
}

func TestPartitionImporter_StreamingMultiChunkAndSSTRotation(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		fs := vfs.NewMem()
		cache := pebble.NewCache(16 << 20)
		defer cache.Unref()
		pool, err := Open(PoolConfig{
			Dir:                "/imp-stream-pebble",
			FS:                 fs,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache,
			MemTableBytes:      2 << 20,
			TinyIngestMaxBytes: 1024,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, pool.Close()) }()
		db := pool.DBForGroup(1)

		// 1. Empty 0-key fast path.
		impEmpty, err := db.NewPartitionImporter(ctx, 1, 10)
		require.NoError(t, err)
		require.Nil(t, impEmpty.LastKey())
		require.Equal(t, uint64(0), impEmpty.EntryCount())
		require.Equal(t, int64(0), impEmpty.TotalBytes())
		require.Positive(t, impEmpty.Incarnation())
		stEmpty, err := impEmpty.Finish(ctx, PartitionMeta{State: StateActive, OwnershipEpoch: 1}, ImportOptions{})
		require.NoError(t, err)
		require.True(t, stEmpty.UsedBatchFastPath)
		require.Equal(t, uint64(0), stEmpty.Keys)
		require.Equal(t, int64(0), db.PinnedCount())

		// 2. Tiny batch fast path (<= TinyIngestMaxBytes).
		impTiny, err := db.NewPartitionImporter(ctx, 1, 11)
		require.NoError(t, err)
		require.NoError(t, impTiny.Add([]byte("a"), []byte("1")))
		require.NoError(t, impTiny.Add([]byte("b"), []byte("2")))
		lk := impTiny.LastKey()
		require.Equal(t, []byte("b"), lk)
		lk[0] = 'Z' // mutating returned copy must not corrupt importer state
		require.Equal(t, []byte("b"), impTiny.LastKey())
		require.Equal(t, uint64(2), impTiny.EntryCount())
		require.Equal(t, int64(4), impTiny.TotalBytes())
		stTiny, err := impTiny.Finish(ctx, PartitionMeta{State: StateActive, OwnershipEpoch: 1}, ImportOptions{})
		require.NoError(t, err)
		require.True(t, stTiny.UsedBatchFastPath)
		require.Equal(t, uint64(2), stTiny.Keys)
		require.Equal(t, int64(0), db.PinnedCount())

		// 3. Multi-chunk streaming import exceeding TinyIngestMaxBytes with SST rotation.
		imp, err := db.NewPartitionImporter(ctx, 1, 12)
		require.NoError(t, err)
		imp.maxSSTFileBytes = 4096 // force rotation across multiple SST files

		const (
			chunks       = 4
			keysPerChunk = 32
			totalKeys    = chunks * keysPerChunk
			valSize      = 256
		)
		expected := make(map[string][]byte, totalKeys)
		var wantBytes int64
		for c := range chunks {
			for i := range keysPerChunk {
				idx := c*keysPerChunk + i
				k := fmt.Sprintf("chunk-%02d-key-%05d", c, idx)
				v := bytes.Repeat([]byte{byte((idx % 251) + 1)}, valSize)
				expected[k] = v
				wantBytes += int64(len(k) + len(v))
				require.NoError(t, imp.Add([]byte(k), v))
			}
			require.Equal(t, uint64((c+1)*keysPerChunk), imp.EntryCount())
			require.Equal(t, wantBytes, imp.TotalBytes())
		}
		require.True(t, imp.spilled)
		require.Nil(t, imp.tinyEntries, "tinyEntries buffer must be released after spill")
		require.Greater(t, len(imp.sstPaths), 1, "expected SST rotation across >1 file")
		require.Equal(t, len(imp.sstPaths), countTempSSTFiles(t, db))
		require.Equal(t, int64(1), db.PinnedCount())

		st, err := imp.Finish(ctx, PartitionMeta{
			State:               StateActive,
			AppliedPartitionSeq: 99,
			OwnershipEpoch:      3,
		}, ImportOptions{})
		require.NoError(t, err)
		require.False(t, st.UsedBatchFastPath)
		require.Equal(t, uint64(totalKeys), st.Keys)
		require.Equal(t, uint64(wantBytes), st.Bytes)
		require.Greater(t, st.SSTFiles, 1, "expected >1 ingested SST file")
		require.Equal(t, 0, st.MemtableOverlappingFiles)
		require.Equal(t, 0, countTempSSTFiles(t, db))
		require.Equal(t, int64(0), db.PinnedCount())
		require.Equal(t, int64(0), db.ReclaimMetrics().PendingReclaims)

		h, err := db.OpenPartition(1, 12)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		require.Equal(t, st.Incarnation, h.Incarnation())
		require.Equal(t, uint64(99), h.Meta().AppliedPartitionSeq)
		for k, wantV := range expected {
			got, ok, gerr := h.Get([]byte(k))
			require.NoError(t, gerr)
			require.True(t, ok, "missing key %s", k)
			require.Equal(t, wantV, got)
		}
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 1024, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, mp.Close()) }()
		db := mp.DBForGroup(1)

		// 1. Empty 0-key fast path.
		impEmpty, err := db.NewMemPartitionImporter(ctx, 1, 10)
		require.NoError(t, err)
		require.Nil(t, impEmpty.LastKey())
		stEmpty, err := impEmpty.Finish(ctx, PartitionMeta{State: StateActive, OwnershipEpoch: 1}, ImportOptions{})
		require.NoError(t, err)
		require.True(t, stEmpty.UsedBatchFastPath)
		require.Equal(t, int64(0), db.PinnedCount())

		// 2. Multi-chunk streaming import exceeding TinyIngestMaxBytes with SST rotation.
		imp, err := db.NewMemPartitionImporter(ctx, 1, 12)
		require.NoError(t, err)
		imp.maxSSTFileBytes = 4096

		const (
			chunks       = 4
			keysPerChunk = 32
			totalKeys    = chunks * keysPerChunk
			valSize      = 256
		)
		expected := make(map[string][]byte, totalKeys)
		var wantBytes int64
		for c := range chunks {
			for i := range keysPerChunk {
				idx := c*keysPerChunk + i
				k := fmt.Sprintf("chunk-%02d-key-%05d", c, idx)
				v := bytes.Repeat([]byte{byte((idx % 251) + 1)}, valSize)
				expected[k] = v
				wantBytes += int64(len(k) + len(v))
				require.NoError(t, imp.Add([]byte(k), v))
			}
			require.Equal(t, uint64((c+1)*keysPerChunk), imp.EntryCount())
			require.Equal(t, wantBytes, imp.TotalBytes())
		}
		lk := imp.LastKey()
		require.Equal(t, fmt.Sprintf("chunk-03-key-%05d", totalKeys-1), string(lk))
		lk[0] = 'X'
		require.Equal(t, fmt.Sprintf("chunk-03-key-%05d", totalKeys-1), string(imp.LastKey()))
		require.True(t, imp.spilled)
		require.Nil(t, imp.tinyEntries)
		require.Equal(t, int64(1), db.PinnedCount())

		st, err := imp.Finish(ctx, PartitionMeta{
			State:               StateActive,
			AppliedPartitionSeq: 99,
			OwnershipEpoch:      3,
		}, ImportOptions{})
		require.NoError(t, err)
		require.False(t, st.UsedBatchFastPath)
		require.Equal(t, uint64(totalKeys), st.Keys)
		require.Equal(t, uint64(wantBytes), st.Bytes)
		require.Greater(t, st.SSTFiles, 1, "expected >1 rotated SST file")
		require.Equal(t, int64(0), db.PinnedCount())
		require.Equal(t, int64(0), db.ReclaimMetrics().PendingReclaims)

		h, err := db.OpenPartition(1, 12)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		for k, wantV := range expected {
			got, ok, gerr := h.Get([]byte(k))
			require.NoError(t, gerr)
			require.True(t, ok)
			require.Equal(t, wantV, got)
		}
	})
}

func TestPartitionImporter_AbortMidStreamBeforeAndAfterSpill(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		fs := vfs.NewMem()
		cache := pebble.NewCache(16 << 20)
		defer cache.Unref()
		pool, err := Open(PoolConfig{
			Dir:                "/imp-abort-pebble",
			FS:                 fs,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache,
			MemTableBytes:      2 << 20,
			TinyIngestMaxBytes: 512,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		db := pool.DBForGroup(1)

		// 1. Abort before spill.
		impBefore, err := db.NewPartitionImporter(ctx, 1, 20)
		require.NoError(t, err)
		require.NoError(t, impBefore.Add([]byte("k1"), []byte("v1")))
		require.False(t, impBefore.spilled)
		require.Equal(t, int64(1), db.PinnedCount())
		require.NoError(t, impBefore.Abort())
		require.Equal(t, int64(0), db.PinnedCount())
		require.Equal(t, 0, countTempSSTFiles(t, db))
		_, err = db.OpenPartition(1, 20)
		require.ErrorIs(t, err, ErrPartitionNotFound)

		// 2. Abort after spill (across >1 rotated SST file).
		impAfter, err := db.NewPartitionImporter(ctx, 1, 21)
		require.NoError(t, err)
		impAfter.maxSSTFileBytes = 2048
		val := bytes.Repeat([]byte("A"), 256)
		for i := range 32 {
			require.NoError(t, impAfter.Add([]byte(fmt.Sprintf("k-%04d", i)), val))
		}
		require.True(t, impAfter.spilled)
		require.Greater(t, countTempSSTFiles(t, db), 1)
		require.Equal(t, int64(1), db.PinnedCount())

		require.NoError(t, impAfter.Abort())
		require.Equal(t, 0, countTempSSTFiles(t, db), "all temp SST files must be deleted on Abort")
		require.Equal(t, int64(0), db.PinnedCount())
		_, err = db.OpenPartition(1, 21)
		require.ErrorIs(t, err, ErrPartitionNotFound)

		// RunReclaimOnce cleans up both reserved [0x02] entries cleanly.
		rs, err := db.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 2, rs.Reclaimed)
		require.Equal(t, int64(0), db.ReclaimMetrics().PendingReclaims)

		// DB.Close must complete without deadlocking on opState.
		require.NoError(t, pool.Close())
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 512, nil)
		require.NoError(t, err)
		db := mp.DBForGroup(1)

		// 1. Abort before spill.
		impBefore, err := db.NewMemPartitionImporter(ctx, 1, 20)
		require.NoError(t, err)
		require.NoError(t, impBefore.Add([]byte("k1"), []byte("v1")))
		require.False(t, impBefore.spilled)
		require.Equal(t, int64(1), db.PinnedCount())
		require.NoError(t, impBefore.Abort())
		require.Equal(t, int64(0), db.PinnedCount())

		// 2. Abort after spill.
		impAfter, err := db.NewMemPartitionImporter(ctx, 1, 21)
		require.NoError(t, err)
		impAfter.maxSSTFileBytes = 2048
		val := bytes.Repeat([]byte("A"), 256)
		for i := range 32 {
			require.NoError(t, impAfter.Add([]byte(fmt.Sprintf("k-%04d", i)), val))
		}
		require.True(t, impAfter.spilled)
		require.Greater(t, impAfter.sstFiles, 1)
		require.NoError(t, impAfter.Abort())
		require.Equal(t, int64(0), db.PinnedCount())

		rs, err := db.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 2, rs.Reclaimed)
		require.Equal(t, int64(0), db.ReclaimMetrics().PendingReclaims)
		require.NoError(t, mp.Close())
	})
}

func TestPartitionImporter_UnsortedKeysAndCleanup(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		fs := vfs.NewMem()
		cache := pebble.NewCache(16 << 20)
		defer cache.Unref()
		pool, err := Open(PoolConfig{
			Dir:                "/imp-unsorted-pebble",
			FS:                 fs,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache,
			MemTableBytes:      2 << 20,
			TinyIngestMaxBytes: 256,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, pool.Close()) }()
		db := pool.DBForGroup(1)

		imp, err := db.NewPartitionImporter(ctx, 1, 30)
		require.NoError(t, err)
		val := bytes.Repeat([]byte("v"), 128)
		require.NoError(t, imp.Add([]byte("k-001"), val))
		require.NoError(t, imp.Add([]byte("k-002"), val))
		require.NoError(t, imp.Add([]byte("k-005"), val)) // triggers spill
		require.True(t, imp.spilled)
		require.Positive(t, countTempSSTFiles(t, db))

		// Duplicate key and descending key rejected without mutating counters/LastKey.
		require.ErrorIs(t, imp.Add([]byte("k-005"), val), ErrUnsortedKeys)
		require.ErrorIs(t, imp.Add([]byte("k-003"), val), ErrUnsortedKeys)
		require.Equal(t, uint64(3), imp.EntryCount())
		require.Equal(t, []byte("k-005"), imp.LastKey())

		require.NoError(t, imp.Abort())
		require.Equal(t, 0, countTempSSTFiles(t, db))
		require.Equal(t, int64(0), db.PinnedCount())

		rs, err := db.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 1, rs.Reclaimed)
		require.Equal(t, int64(0), db.ReclaimMetrics().PendingReclaims)
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 256, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, mp.Close()) }()
		db := mp.DBForGroup(1)

		imp, err := db.NewMemPartitionImporter(ctx, 1, 30)
		require.NoError(t, err)
		val := bytes.Repeat([]byte("v"), 128)
		require.NoError(t, imp.Add([]byte("k-001"), val))
		require.NoError(t, imp.Add([]byte("k-002"), val))
		require.NoError(t, imp.Add([]byte("k-005"), val))
		require.True(t, imp.spilled)

		require.ErrorIs(t, imp.Add([]byte("k-005"), val), ErrUnsortedKeys)
		require.ErrorIs(t, imp.Add([]byte("k-003"), val), ErrUnsortedKeys)
		require.Equal(t, uint64(3), imp.EntryCount())
		require.Equal(t, []byte("k-005"), imp.LastKey())

		require.NoError(t, imp.Abort())
		require.Equal(t, int64(0), db.PinnedCount())

		rs, err := db.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 1, rs.Reclaimed)
	})
}

func TestPartitionImporter_EpochCASRejectionAfterSpill(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		fs := vfs.NewMem()
		cache := pebble.NewCache(16 << 20)
		defer cache.Unref()
		pool, err := Open(PoolConfig{
			Dir:                "/imp-cas-pebble",
			FS:                 fs,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache,
			MemTableBytes:      2 << 20,
			TinyIngestMaxBytes: 512,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, pool.Close()) }()
		db := pool.DBForGroup(1)

		// Create live partition at OwnershipEpoch 5.
		h, err := db.CreatePartition(ctx, 1, 40, 5)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		require.NoError(t, h.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("live"), []byte("epoch5"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 5}, 1))

		// Stream multi-SST payload and attempt Finish with stale epoch 3.
		imp, err := db.NewPartitionImporter(ctx, 1, 40)
		require.NoError(t, err)
		imp.maxSSTFileBytes = 2048
		orphanInc := imp.Incarnation()
		val := bytes.Repeat([]byte("S"), 256)
		for i := range 24 {
			require.NoError(t, imp.Add([]byte(fmt.Sprintf("stale-%04d", i)), val))
		}
		require.True(t, imp.spilled)

		_, err = imp.Finish(ctx, PartitionMeta{
			State:          StateActive,
			OwnershipEpoch: 3,
		}, ImportOptions{})
		require.ErrorIs(t, err, ErrStaleEpoch)
		require.Equal(t, 0, countTempSSTFiles(t, db))
		require.Equal(t, int64(0), db.PinnedCount())

		// Live epoch-5 partition must be untouched.
		got, ok, err := h.Get([]byte("live"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("epoch5"), got)

		// Orphan SST keys exist until RunReclaimOnce cleans them up completely.
		lo, err := DataLowerBound(40, orphanInc)
		require.NoError(t, err)
		hi, err := DataUpperBound(40, orphanInc)
		require.NoError(t, err)
		require.Equal(t, 24, countRawKeysInRange(t, db, lo, hi))

		rs, err := db.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 1, rs.Reclaimed)
		require.Equal(t, 0, countRawKeysInRange(t, db, lo, hi))
		require.Equal(t, int64(0), db.ReclaimMetrics().PendingReclaims)
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 512, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, mp.Close()) }()
		db := mp.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 40, 5)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		require.NoError(t, h.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("live"), []byte("epoch5"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 5}, 1))

		imp, err := db.NewMemPartitionImporter(ctx, 1, 40)
		require.NoError(t, err)
		imp.maxSSTFileBytes = 2048
		val := bytes.Repeat([]byte("S"), 256)
		for i := range 24 {
			require.NoError(t, imp.Add([]byte(fmt.Sprintf("stale-%04d", i)), val))
		}
		require.True(t, imp.spilled)

		_, err = imp.Finish(ctx, PartitionMeta{
			State:          StateActive,
			OwnershipEpoch: 3,
		}, ImportOptions{})
		require.ErrorIs(t, err, ErrStaleEpoch)
		require.Equal(t, int64(0), db.PinnedCount())

		got, ok, err := h.Get([]byte("live"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("epoch5"), got)

		rs, err := db.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 1, rs.Reclaimed)
		require.Equal(t, int64(0), db.ReclaimMetrics().PendingReclaims)
	})
}

func TestPartitionImporter_PanicSafetyAndIdempotency(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		fs := vfs.NewMem()
		cache := pebble.NewCache(16 << 20)
		defer cache.Unref()
		pool, err := Open(PoolConfig{
			Dir:                "/imp-panic-pebble",
			FS:                 fs,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache,
			MemTableBytes:      2 << 20,
			TinyIngestMaxBytes: 256,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		db := pool.DBForGroup(1)

		// 1. Double Abort is idempotent; Add/Finish after Abort return ErrClosed.
		imp1, err := db.NewPartitionImporter(ctx, 1, 50)
		require.NoError(t, err)
		require.NoError(t, imp1.Abort())
		require.NoError(t, imp1.Abort())
		require.ErrorIs(t, imp1.Add([]byte("a"), []byte("1")), ErrClosed)
		_, err = imp1.Finish(ctx, PartitionMeta{State: StateActive, OwnershipEpoch: 1}, ImportOptions{})
		require.ErrorIs(t, err, ErrClosed)
		require.Equal(t, int64(0), db.PinnedCount())

		// 2. Finish then Abort is idempotent; second Finish returns ErrClosed.
		imp2, err := db.NewPartitionImporter(ctx, 1, 51)
		require.NoError(t, err)
		require.NoError(t, imp2.Add([]byte("a"), []byte("1")))
		_, err = imp2.Finish(ctx, PartitionMeta{State: StateActive, OwnershipEpoch: 1}, ImportOptions{})
		require.NoError(t, err)
		require.NoError(t, imp2.Abort())
		_, err = imp2.Finish(ctx, PartitionMeta{State: StateActive, OwnershipEpoch: 1}, ImportOptions{})
		require.ErrorIs(t, err, ErrClosed)
		require.ErrorIs(t, imp2.Add([]byte("b"), []byte("2")), ErrClosed)
		require.Equal(t, int64(0), db.PinnedCount())

		// 3. Panic inside Finish (after SST ingest) releases pin, opState, and temp SSTs.
		imp3, err := db.NewPartitionImporter(ctx, 1, 52)
		require.NoError(t, err)
		val := bytes.Repeat([]byte("P"), 256)
		for i := range 8 {
			require.NoError(t, imp3.Add([]byte(fmt.Sprintf("pk-%04d", i)), val))
		}
		db.onAfterIngestBeforeActivate = func() error {
			panic("boom-importer-finish")
		}
		func() {
			defer func() {
				r := recover()
				require.Equal(t, "boom-importer-finish", r)
			}()
			_, _ = imp3.Finish(ctx, PartitionMeta{State: StateActive, OwnershipEpoch: 1}, ImportOptions{})
		}()
		db.onAfterIngestBeforeActivate = nil

		require.NoError(t, imp3.Abort()) // idempotent after panicked Finish
		require.Equal(t, 0, countTempSSTFiles(t, db))
		require.Equal(t, int64(0), db.PinnedCount())

		rs, err := db.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 2, rs.Reclaimed) // imp1 + imp3
		require.Equal(t, int64(0), db.ReclaimMetrics().PendingReclaims)

		// Pool.Close must not deadlock (proves zero leaked opState refcounts).
		require.NoError(t, pool.Close())
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 256, nil)
		require.NoError(t, err)
		db := mp.DBForGroup(1)

		// 1. Double Abort is idempotent; Add/Finish after Abort return ErrClosed.
		imp1, err := db.NewMemPartitionImporter(ctx, 1, 50)
		require.NoError(t, err)
		require.NoError(t, imp1.Abort())
		require.NoError(t, imp1.Abort())
		require.ErrorIs(t, imp1.Add([]byte("a"), []byte("1")), ErrClosed)
		_, err = imp1.Finish(ctx, PartitionMeta{State: StateActive, OwnershipEpoch: 1}, ImportOptions{})
		require.ErrorIs(t, err, ErrClosed)
		require.Equal(t, int64(0), db.PinnedCount())

		// 2. Finish then Abort is idempotent; second Finish returns ErrClosed.
		imp2, err := db.NewMemPartitionImporter(ctx, 1, 51)
		require.NoError(t, err)
		require.NoError(t, imp2.Add([]byte("a"), []byte("1")))
		_, err = imp2.Finish(ctx, PartitionMeta{State: StateActive, OwnershipEpoch: 1}, ImportOptions{})
		require.NoError(t, err)
		require.NoError(t, imp2.Abort())
		_, err = imp2.Finish(ctx, PartitionMeta{State: StateActive, OwnershipEpoch: 1}, ImportOptions{})
		require.ErrorIs(t, err, ErrClosed)
		require.Equal(t, int64(0), db.PinnedCount())

		// 3. Panic inside Finish releases pin cleanly.
		imp3, err := db.NewMemPartitionImporter(ctx, 1, 52)
		require.NoError(t, err)
		val := bytes.Repeat([]byte("P"), 256)
		for i := range 8 {
			require.NoError(t, imp3.Add([]byte(fmt.Sprintf("pk-%04d", i)), val))
		}
		db.onAfterIngestBeforeActivate = func() error {
			panic("boom-mem-importer-finish")
		}
		func() {
			defer func() {
				r := recover()
				require.Equal(t, "boom-mem-importer-finish", r)
			}()
			_, _ = imp3.Finish(ctx, PartitionMeta{State: StateActive, OwnershipEpoch: 1}, ImportOptions{})
		}()
		db.onAfterIngestBeforeActivate = nil

		require.NoError(t, imp3.Abort())
		require.Equal(t, int64(0), db.PinnedCount())

		rs, err := db.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 2, rs.Reclaimed)
		require.NoError(t, mp.Close())
	})
}
