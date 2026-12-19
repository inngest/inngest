package engine

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/objstorage/objstorageprovider"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/stretchr/testify/require"
)

// TestPebbleColdIndex_NoCompressionAndBloomAcrossLevels verifies that hot
// levels (L0..L4) use NoCompression, deep levels (L5..L6) use Snappy, and
// every SSTable retains 10-bit prefix Bloom filters.
func TestPebbleColdIndex_NoCompressionAndBloomAcrossLevels(t *testing.T) {
	ctx := context.Background()
	fs := vfs.NewMem()
	cache := pebble.NewCache(16 << 20)
	defer cache.Unref()

	const dir = "/coldidx-tuning"
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           dir,
		FS:            fs,
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = idx.Close() }()

	// Write two overlapping flushed L0 tables (including compressible 'q'
	// shallow FIFO payloads) so db.Compact performs a real merge-rewrite into
	// L6 rather than a zero-rewrite move-compaction of a single L0 file.
	for ep := uint64(1); ep <= 4; ep++ {
		batch := make([]ColdIndexEntry, 256)
		for i := range batch {
			batch[i] = makeBenchColdEntry(ep*1000 + uint64(i))
		}
		require.NoError(t, idx.PutBatch(ep, batch))
		if ep == 2 || ep == 4 {
			require.NoError(t, idx.Flush(ctx))
		}
	}
	require.NoError(t, idx.db.Compact(ctx, []byte{0x00}, []byte{0xff}, false))

	// Write epoch 5 and flush so L0 also holds a fresh SSTable alongside L6.
	l0Batch := make([]ColdIndexEntry, 256)
	for i := range l0Batch {
		l0Batch[i] = makeBenchColdEntry(9000 + uint64(i))
	}
	require.NoError(t, idx.PutBatch(5, l0Batch))
	require.NoError(t, idx.Flush(ctx))

	m := idx.db.Metrics()
	require.Positive(t, m.Levels[0].TablesCount, "expected at least one L0 SSTable")
	require.Positive(t, m.Levels[6].TablesCount, "expected at least one L6 SSTable")

	entries, err := fs.List(dir)
	require.NoError(t, err)
	wantFilter := bloom.FilterPolicy(coldIdxBloomBitsPerKey).Name()
	sstCount := 0
	noCompCount := 0
	snappyCount := 0
	roOpts := &pebble.Options{Comparer: coldIndexComparer}
	roOpts.EnsureDefaults()
	readerOpts := roOpts.MakeReaderOptions()
	for _, name := range entries {
		if !strings.HasSuffix(name, ".sst") {
			continue
		}
		sstCount++
		path := fs.PathJoin(dir, name)
		f, openErr := fs.Open(path)
		require.NoError(t, openErr)
		readable, rErr := objstorageprovider.NewFileReadable(f, fs, &objstorageprovider.ReadaheadConfig{}, path)
		require.NoError(t, rErr)
		reader, srErr := sstable.NewReader(ctx, readable, readerOpts)
		require.NoError(t, srErr)

		props, propErr := reader.ReadPropertiesBlock(ctx, nil)
		require.NoError(t, propErr)
		switch props.CompressionName {
		case "NoCompression":
			noCompCount++
			require.True(t, strings.HasPrefix(props.CompressionStats, "NoCompression:"), "SST %s stats=%q", name, props.CompressionStats)
		case "Snappy":
			snappyCount++
			require.Contains(t, props.CompressionStats, "Snappy", "SST %s stats=%q", name, props.CompressionStats)
		default:
			t.Fatalf("unexpected compression %q on SST %s (stats=%q)", props.CompressionName, name, props.CompressionStats)
		}
		require.Equal(t, wantFilter, props.FilterPolicyName, "SST %s missing Bloom filter policy", name)
		require.Positive(t, props.FilterSize, "SST %s has empty Bloom filter", name)
		require.NoError(t, reader.Close())
	}
	require.GreaterOrEqual(t, sstCount, 2, "expected SSTables across both L0 and L6")
	require.Positive(t, noCompCount, "expected hot L0 SSTable to use NoCompression")
	require.Positive(t, snappyCount, "expected compacted L6 SSTable to use Snappy")

	// Query missing keys and verify prefix Bloom filters actively reject misses
	// across L0 and L6.
	maxEp := idx.MaxWrittenEpoch()
	for i := range 512 {
		k := queue.HashItemID([]byte(fmt.Sprintf("bloom-miss-%d", i)))
		_, found, gErr := idx.GetItem(k, maxEp, nil)
		require.NoError(t, gErr)
		require.False(t, found)
	}
	after := idx.db.Metrics()
	require.Positive(t, after.Filter.Hits, "expected Bloom filter hits on negative prefix lookups across L0/L6")
}

// TestPebbleColdIndex_DeleteKeysSortedPrefixReuseMatchesMem verifies that
// PebbleColdIndex.DeleteKeys (two-pass sorted scan with 'g' prefix reuse and
// duplicate-key MaxMutLSN merging) produces the exact same surviving state as
// MemColdIndex across complex multi-group, multi-epoch, unsorted inputs.
func TestPebbleColdIndex_DeleteKeysSortedPrefixReuseMatchesMem(t *testing.T) {
	ctx := context.Background()
	cache := pebble.NewCache(16 << 20)
	defer cache.Unref()

	peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/coldidx-del-parity",
		FS:            vfs.NewMem(),
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = peb.Close() }()
	mem := NewMemColdIndex()
	defer func() { _ = mem.Close() }()

	// Populate 5 groups with 20 items each across epochs 1, 2, 3, and 5.
	// Group 0..4 each get multiple items (testing intra-group iterator reuse,
	// gaps, missing keys, and newer epochs > maxSpillEpoch).
	type itemRef struct {
		id  queue.ItemKey
		gid [16]byte
	}
	var allRefs []itemRef
	for g := uint64(0); g < 5; g++ {
		gid := makeTestGroupID(g + 1)
		for i := range 20 {
			idStr := fmt.Sprintf("g%d-item-%02d", g, i)
			idHash := queue.HashItemID([]byte(idStr))
			allRefs = append(allRefs, itemRef{id: idHash, gid: gid})
			e1 := makeTestColdEntry(idStr, g+1, g+1, int64(i), 10, 10, 1, 1, uint16(i), coldqueue.BlockType(0x11), true, false)
			e2 := makeTestColdEntry(idStr, g+1, g+1, int64(i), 10, 20, 2, 1, uint16(i), coldqueue.BlockType(0x11), true, false)
			require.NoError(t, peb.PutBatch(1, []ColdIndexEntry{e1}))
			require.NoError(t, mem.PutBatch(1, []ColdIndexEntry{e1}))
			if i%2 == 0 {
				require.NoError(t, peb.PutBatch(2, []ColdIndexEntry{e2}))
				require.NoError(t, mem.PutBatch(2, []ColdIndexEntry{e2}))
			}
			// Some items also get a newer version at epoch 5 (> maxSpillEpoch=3).
			if i%3 == 0 {
				e5 := makeTestColdEntry(idStr, g+1, g+1, int64(i), 10, 50, 5, 1, uint16(i), coldqueue.BlockType(0x11), true, false)
				require.NoError(t, peb.PutBatch(5, []ColdIndexEntry{e5}))
				require.NoError(t, mem.PutBatch(5, []ColdIndexEntry{e5}))
			}
		}
	}
	// Write delete markers at epoch 3 for some items (narrow and delete-all).
	markers := []ColdIndexDeleteKey{
		{ItemIDHash: allRefs[0].id, GroupID: allRefs[0].gid, MaxMutLSN: 0},  // delete-all marker
		{ItemIDHash: allRefs[1].id, GroupID: allRefs[1].gid, MaxMutLSN: 25}, // broad marker
		{ItemIDHash: allRefs[2].id, GroupID: allRefs[2].gid, MaxMutLSN: 15}, // narrow marker
	}
	require.NoError(t, peb.MarkDeleted(3, markers))
	require.NoError(t, mem.MarkDeleted(3, markers))
	require.NoError(t, peb.Flush(ctx))

	// Build an unsorted delete batch containing:
	// - items with narrow MaxMutLSN (10), broader MaxMutLSN (20), and 0 (all)
	// - duplicate keys with different MaxMutLSN (testing mergeColdIdxDeleteMaxMutLSN)
	// - nonexistent items inside existing and nonexistent groups
	var delKeys []ColdIndexDeleteKey
	for i, r := range allRefs {
		switch i % 4 {
		case 0:
			delKeys = append(delKeys, ColdIndexDeleteKey{ItemIDHash: r.id, GroupID: r.gid, MaxMutLSN: 10})
		case 1:
			delKeys = append(delKeys, ColdIndexDeleteKey{ItemIDHash: r.id, GroupID: r.gid, MaxMutLSN: 20})
		case 2:
			delKeys = append(delKeys, ColdIndexDeleteKey{ItemIDHash: r.id, GroupID: r.gid, MaxMutLSN: 0})
		case 3:
			// Leave untouched (creates gaps in sorted order inside each group).
		}
	}
	// Duplicate item with wider MaxMutLSN (0 overrides 10).
	delKeys = append(delKeys,
		ColdIndexDeleteKey{ItemIDHash: allRefs[4].id, GroupID: allRefs[4].gid, MaxMutLSN: 0},
		ColdIndexDeleteKey{ItemIDHash: allRefs[8].id, GroupID: allRefs[8].gid, MaxMutLSN: 25},
		ColdIndexDeleteKey{ItemIDHash: queue.HashItemID([]byte("missing-in-g1")), GroupID: makeTestGroupID(1), MaxMutLSN: 0},
		ColdIndexDeleteKey{ItemIDHash: queue.HashItemID([]byte("missing-in-g99")), GroupID: makeTestGroupID(99), MaxMutLSN: 0},
	)
	rng := rand.New(rand.NewSource(42))
	rng.Shuffle(len(delKeys), func(i, j int) { delKeys[i], delKeys[j] = delKeys[j], delKeys[i] })

	require.NoError(t, peb.DeleteKeys(3, delKeys))
	require.NoError(t, mem.DeleteKeys(3, delKeys))

	// Verify exact parity for both 'i' (GetItem) and 'g' (ItemsByGroup) across
	// both epoch 3 and epoch 5.
	for _, viewEp := range []uint64{3, 5} {
		for _, r := range allRefs {
			pe, pok, perr := peb.GetItem(r.id, viewEp, nil)
			me, mok, merr := mem.GetItem(r.id, viewEp, nil)
			require.NoError(t, perr)
			require.NoError(t, merr)
			require.Equal(t, mok, pok, "item %x at ep %d", r.id, viewEp)
			if mok {
				require.Equal(t, me.MutLSN, pe.MutLSN)
				require.Equal(t, me.SpillEpoch, pe.SpillEpoch)
			}
		}
		for g := uint64(0); g < 5; g++ {
			gid := makeTestGroupID(g + 1)
			pg, perr := peb.ItemsByGroup(gid, viewEp, nil)
			mg, merr := mem.ItemsByGroup(gid, viewEp, nil)
			require.NoError(t, perr)
			require.NoError(t, merr)
			require.Len(t, pg, len(mg), "group %d at ep %d", g+1, viewEp)
			pm := make(map[queue.ItemKey]ColdIndexEntry, len(pg))
			for _, e := range pg {
				pm[e.ItemIDHash] = e
			}
			for _, e := range mg {
				got, ok := pm[e.ItemIDHash]
				require.True(t, ok, "group %d missing item %x at ep %d", g+1, e.ItemIDHash, viewEp)
				require.Equal(t, e.MutLSN, got.MutLSN)
				require.Equal(t, e.SpillEpoch, got.SpillEpoch)
			}
		}
	}
}

// TestPebbleColdIndex_DeleteKeysConcurrentReadersAndWriters exercises concurrent
// DeleteKeys, DeleteShallowFIFOKeys, DeleteReadyKeys, GetItem, GetItemsBatch,
// PutBatch, and Flush under -race to verify activeIO tracking and off-p.mu scans.
func TestPebbleColdIndex_DeleteKeysConcurrentReadersAndWriters(t *testing.T) {
	ctx := context.Background()
	cache := pebble.NewCache(16 << 20)
	defer cache.Unref()

	peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/coldidx-race",
		FS:            vfs.NewMem(),
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = peb.Close() }()

	const seedN = 1024
	seed := make([]ColdIndexEntry, seedN)
	delKeys := make([]ColdIndexDeleteKey, seedN)
	shallow := make([]ShallowFIFOKey, 64)
	readyPtrs := make([]ColdReadyPtrKey, 32)
	readyScopes := make([]ColdReadyScopeKey, 16)
	for i := range seed {
		seed[i] = makeBenchColdEntry(uint64(i + 1))
		delKeys[i] = ColdIndexDeleteKey{
			ItemIDHash: seed[i].ItemIDHash,
			GroupID:    seed[i].GroupID,
			MaxMutLSN:  seed[i].MutLSN,
		}
	}
	for i := range shallow {
		shallow[i] = ShallowFIFOKey{
			PointerHash: coldqueue.PointerHashFromUint64(uint64(i%8 + 1)),
			Lane:        coldqueue.LaneNormal,
			AtMS:        int64(i + 1),
			ItemIDHash:  seed[i].ItemIDHash,
			MaxMutLSN:   seed[i].MutLSN,
		}
	}
	for i := range readyPtrs {
		readyPtrs[i] = ColdReadyPtrKey{
			ScopeL4:     makeTestGroupID(uint64(i%4 + 1)),
			MinAtMS:     int64(i + 1),
			PointerHash: coldqueue.PointerHashFromUint64(uint64(i + 1)),
		}
	}
	for i := range readyScopes {
		readyScopes[i] = ColdReadyScopeKey{
			MinAtMS: int64(i + 1),
			ScopeL4: makeTestGroupID(uint64(i + 1)),
		}
	}
	require.NoError(t, peb.PutBatch(1, seed))
	require.NoError(t, peb.Flush(ctx))

	var (
		wg      sync.WaitGroup
		stop    atomic.Bool
		errOnce sync.Once
		first   error
	)
	record := func(e error) {
		if e != nil {
			errOnce.Do(func() { first = e })
		}
	}

	// Concurrent readers (GetItem + GetItemsBatch).
	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			batchKeys := make([]queue.ItemKey, 16)
			for !stop.Load() {
				for j := range batchKeys {
					batchKeys[j] = seed[(id*31+j)%seedN].ItemIDHash
				}
				if _, e := peb.GetItemsBatch(batchKeys, peb.MaxWrittenEpoch(), nil); e != nil {
					record(e)
					return
				}
				if _, _, e := peb.GetItem(batchKeys[0], peb.MaxWrittenEpoch(), nil); e != nil {
					record(e)
					return
				}
			}
		}(r)
	}

	// Concurrent writers at epochs > 1 + Flush.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ep := uint64(2); ep <= 20 && !stop.Load(); ep++ {
			ent := makeBenchColdEntry(100_000 + ep)
			if e := peb.PutBatch(ep, []ColdIndexEntry{ent}); e != nil {
				record(e)
				return
			}
			if ep%5 == 0 {
				if e := peb.Flush(ctx); e != nil {
					record(e)
					return
				}
			}
		}
	}()

	// Concurrent DeleteKeys, DeleteShallowFIFOKeys, and DeleteReadyKeys at epoch 1.
	for w := range 2 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			start := worker * (seedN / 2)
			end := start + (seedN / 2)
			for off := start; off < end; off += 128 {
				if e := peb.DeleteKeys(1, delKeys[off:min(off+128, end)]); e != nil {
					record(e)
					return
				}
			}
			if e := peb.DeleteShallowFIFOKeys(1, shallow); e != nil {
				record(e)
				return
			}
			if e := peb.DeleteReadyKeys(1, readyPtrs, readyScopes); e != nil {
				record(e)
				return
			}
		}(w)
	}

	// Wait for deleters + writer, then stop readers.
	// Signal stop once all epoch-1 keys are gone or after deleters finish via a separate barrier.
	var delDone sync.WaitGroup
	delDone.Add(1)
	go func() {
		defer delDone.Done()
		for off := 0; off < seedN; off += 256 {
			record(peb.DeleteKeys(1, delKeys[off:min(off+256, seedN)]))
		}
	}()
	delDone.Wait()
	stop.Store(true)
	wg.Wait()
	require.NoError(t, first)
}

// TestPebbleColdIndex_SameEpochSkipReadAndCollisionSafety verifies that
// epoch-scoped write-kind tracking lets repeated PutBatch calls at the same
// spillEpoch skip Pebble pre-read checks (0 Filter/Block reads), while still
// rejecting live/delete collisions, merging duplicate MarkDeleted retries,
// pruning cleanly on RecordCommittedEpoch, and falling back conservatively
// across reopens.
func TestPebbleColdIndex_SameEpochSkipReadAndCollisionSafety(t *testing.T) {
	ctx := context.Background()
	fs := vfs.NewMem()
	cache := pebble.NewCache(16 << 20)
	defer cache.Unref()

	const dir = "/coldidx-same-epoch"
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           dir,
		FS:            fs,
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)

	// Seed and flush an earlier epoch so SSTs exist on disk.
	seed := make([]ColdIndexEntry, 128)
	for i := range seed {
		seed[i] = makeBenchColdEntry(uint64(i + 1))
	}
	require.NoError(t, idx.PutBatch(1, seed))
	require.NoError(t, idx.Flush(ctx))

	// Repeated PutBatch calls at spillEpoch=2 must NOT trigger any Pebble
	// Filter/Table point lookups (hasExistingItemDeleteAtEpochLocked(2)==false).
	eA := makeBenchColdEntry(5001)
	eB := makeBenchColdEntry(5002)
	eC := makeBenchColdEntry(5003)
	require.NoError(t, idx.PutBatch(2, []ColdIndexEntry{eA}))
	require.NoError(t, idx.Flush(ctx))

	before := idx.db.Metrics()
	require.NoError(t, idx.PutBatch(2, []ColdIndexEntry{eB, eC}))
	after := idx.db.Metrics()
	require.Equal(t, before.Filter.Hits, after.Filter.Hits, "repeated PutBatch at same epoch must not perform Pebble point lookups")
	require.Equal(t, before.Filter.Misses, after.Filter.Misses, "repeated PutBatch at same epoch must not perform Pebble point lookups")

	// MarkDeleted at epoch 2 for an existing live item MUST still reject!
	err = idx.MarkDeleted(2, []ColdIndexDeleteKey{{
		ItemIDHash: eA.ItemIDHash,
		GroupID:    eA.GroupID,
		MaxMutLSN:  eA.MutLSN,
	}})
	require.ErrorIs(t, err, ErrColdIndexInvalidArg)

	// MarkDeleted at fresh epoch 3 with MaxMutLSN=0 (delete-all), then PutBatch
	// at epoch 3 for that same key MUST reject! Also verify positive control:
	// writing an unrelated key at epoch 3 DOES perform Pebble filter probes
	// because epoch 3 has delete markers.
	require.NoError(t, idx.MarkDeleted(3, []ColdIndexDeleteKey{{
		ItemIDHash: eA.ItemIDHash,
		GroupID:    eA.GroupID,
		MaxMutLSN:  0,
	}}))
	require.NoError(t, idx.Flush(ctx))
	posBefore := idx.db.Metrics()
	require.NoError(t, idx.PutBatch(3, []ColdIndexEntry{makeBenchColdEntry(5999)}))
	posAfter := idx.db.Metrics()
	require.Greater(t, (posAfter.Filter.Hits+posAfter.Filter.Misses)-(posBefore.Filter.Hits+posBefore.Filter.Misses), int64(0),
		"positive control: PutBatch at an epoch with delete markers must probe Pebble")

	err = idx.PutBatch(3, []ColdIndexEntry{eA})
	require.ErrorIs(t, err, ErrColdIndexInvalidArg)

	// Second MarkDeleted at epoch 3 with narrower MaxMutLSN=50 (< eA.MutLSN)
	// MUST merge with existing 0 (delete-all wins over 50; a blind overwrite
	// would make eA visible again!).
	require.NoError(t, idx.MarkDeleted(3, []ColdIndexDeleteKey{{
		ItemIDHash: eA.ItemIDHash,
		GroupID:    eA.GroupID,
		MaxMutLSN:  50,
	}}))
	_, found, gErr := idx.GetItem(eA.ItemIDHash, 3, nil)
	require.NoError(t, gErr)
	require.False(t, found)

	// WriteSpillBatch live write at epoch 3 for deleted key MUST reject;
	// retire at epoch 2 for live key MUST reject.
	err = idx.WriteSpillBatch(3, ColdSpillBatch{Items: []ColdIndexEntry{eA}})
	require.ErrorIs(t, err, ErrColdIndexInvalidArg)
	err = idx.WriteSpillBatch(2, ColdSpillBatch{RetireItemKeys: []ColdIndexDeleteKey{{
		ItemIDHash: eB.ItemIDHash,
		GroupID:    eB.GroupID,
		MaxMutLSN:  eB.MutLSN,
	}}})
	require.ErrorIs(t, err, ErrColdIndexInvalidArg)

	// WriteSpillBatch with disjoint Items and RetireItemKeys at fresh epoch 4
	// succeeds and records BOTH live and delete tracking for epoch 4.
	eX := makeBenchColdEntry(5101)
	eY := makeBenchColdEntry(5102)
	require.NoError(t, idx.WriteSpillBatch(4, ColdSpillBatch{
		Items:          []ColdIndexEntry{eX},
		RetireItemKeys: []ColdIndexDeleteKey{{ItemIDHash: eY.ItemIDHash, GroupID: eY.GroupID, MaxMutLSN: 0}},
	}))
	require.ErrorIs(t, idx.PutBatch(4, []ColdIndexEntry{eY}), ErrColdIndexInvalidArg)
	require.ErrorIs(t, idx.MarkDeleted(4, []ColdIndexDeleteKey{{ItemIDHash: eX.ItemIDHash, GroupID: eX.GroupID, MaxMutLSN: eX.MutLSN}}), ErrColdIndexInvalidArg)

	// Partial prune via RecordCommittedEpoch(3): epochs <= 3 clear while
	// uncommitted epoch 4 stays tracked.
	require.NoError(t, idx.RecordCommittedEpoch(3))
	idx.mu.RLock()
	require.Equal(t, uint64(3), idx.trackedEpochFloor)
	require.Contains(t, idx.itemLiveEpochs, uint64(4))
	require.Contains(t, idx.itemDeleteEpochs, uint64(4))
	require.NotContains(t, idx.itemLiveEpochs, uint64(2))
	require.NotContains(t, idx.itemDeleteEpochs, uint64(3))
	idx.mu.RUnlock()

	// Full prune via RecordCommittedEpoch(4): maps are nil'd out to release
	// Go map backing arrays, yet writing back at epoch <= 4 still conservatively
	// checks Pebble and rejects collisions!
	require.NoError(t, idx.RecordCommittedEpoch(4))
	idx.mu.RLock()
	require.Nil(t, idx.itemLiveEpochs)
	require.Nil(t, idx.itemDeleteEpochs)
	require.Equal(t, uint64(4), idx.trackedEpochFloor)
	idx.mu.RUnlock()

	err = idx.PutBatch(3, []ColdIndexEntry{eA})
	require.ErrorIs(t, err, ErrColdIndexInvalidArg)
	err = idx.MarkDeleted(2, []ColdIndexDeleteKey{{
		ItemIDHash: eB.ItemIDHash,
		GroupID:    eB.GroupID,
		MaxMutLSN:  eB.MutLSN,
	}})
	require.ErrorIs(t, err, ErrColdIndexInvalidArg)

	// Hard cap: writing > coldIdxMaxTrackedEpochs distinct epochs without
	// RecordCommittedEpoch bounds map size by advancing trackedEpochFloor.
	for ep := uint64(10); ep < 10+coldIdxMaxTrackedEpochs+50; ep++ {
		require.NoError(t, idx.PutBatch(ep, []ColdIndexEntry{makeBenchColdEntry(10000 + ep)}))
	}
	idx.mu.RLock()
	require.LessOrEqual(t, len(idx.itemLiveEpochs)+len(idx.itemDeleteEpochs), coldIdxMaxTrackedEpochs)
	require.Greater(t, idx.trackedEpochFloor, uint64(10))
	maxEp := idx.maxWrittenEpoch
	idx.mu.RUnlock()

	// Reopen DB: trackedEpochFloor initializes to maxWrittenEpoch, so
	// post-reopen writes at epoch <= maxEp conservatively reject collisions while
	// fresh epoch maxEp+1 repeated PutBatch / WriteSpillBatch calls skip Pebble lookups.
	require.NoError(t, idx.Flush(ctx))
	require.NoError(t, idx.Close())

	idx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           dir,
		FS:            fs,
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = idx2.Close() }()

	err = idx2.PutBatch(3, []ColdIndexEntry{eA})
	require.ErrorIs(t, err, ErrColdIndexInvalidArg)
	err = idx2.MarkDeleted(2, []ColdIndexDeleteKey{{
		ItemIDHash: eB.ItemIDHash,
		GroupID:    eB.GroupID,
		MaxMutLSN:  eB.MutLSN,
	}})
	require.ErrorIs(t, err, ErrColdIndexInvalidArg)

	freshEp := maxEp + 1
	require.NoError(t, idx2.PutBatch(freshEp, []ColdIndexEntry{makeBenchColdEntry(6001)}))
	require.NoError(t, idx2.Flush(ctx))
	before2 := idx2.db.Metrics()
	require.NoError(t, idx2.PutBatch(freshEp, []ColdIndexEntry{makeBenchColdEntry(6002)}))
	require.NoError(t, idx2.WriteSpillBatch(freshEp, ColdSpillBatch{Items: []ColdIndexEntry{makeBenchColdEntry(6003)}}))
	after2 := idx2.db.Metrics()
	require.Equal(t, before2.Filter.Hits, after2.Filter.Hits)
	require.Equal(t, before2.Filter.Misses, after2.Filter.Misses)
}
