package pebblepool

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"
)

// TestWave2P0_CreateThenNonOverlappingIngestCrashNoIncarnationReuse verifies:
//   - CreatePartition / OpenOrCreatePartition followed immediately by a
//     non-overlapping IngestSortedSST flushes [0x04] and [0x01] BEFORE linking
//     any [0x03] SST into L6, so an immediate crash never loses [0x01]/[0x04]
//     or reuses the incarnation.
//   - Defense-in-depth in recoverIncarnationFloorAndPending / MemDB.Crash
//     scans distinct (partID, inc) prefixes in [0x03], raises nextIncarnation
//     above any orphaned incarnation, and schedules it in [0x02] for reclaim.
func TestWave2P0_CreateThenNonOverlappingIngestCrashNoIncarnationReuse(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble_CreatePartition_and_sibling", func(t *testing.T) {
		fs := vfs.NewCrashableMem()
		const dir = "/wave2-p0-create-ingest"
		p1, _ := openTestPool(t, ClassQueue, 1, fs, dir)
		db1 := p1.DBForGroup(1)

		// Create p10 without flushing and immediately ingest non-overlapping SST keys.
		h10, err := db1.CreatePartition(ctx, 1, 10, 1)
		require.NoError(t, err)
		defer func() { _ = h10.Close() }()
		inc10 := h10.Incarnation()

		entries10 := makeSortedEntries("p10", 64, 128)
		st10, err := h10.IngestSortedSST(ctx, NewSliceEntryIterator(entries10), IngestOptions{})
		require.NoError(t, err)
		require.True(t, st10.Committed)
		require.Equal(t, uint64(len(entries10)), st10.KeyCount)

		// OpenOrCreatePartition for p11 without flushing, open a sibling handle
		// h11b before flush, and ingest through the sibling handle.
		h11a, err := db1.OpenOrCreatePartition(ctx, 1, 11, 1)
		require.NoError(t, err)
		defer func() { _ = h11a.Close() }()
		inc11 := h11a.Incarnation()
		require.Greater(t, inc11, inc10)

		h11b, err := db1.OpenPartition(1, 11)
		require.NoError(t, err)
		defer func() { _ = h11b.Close() }()

		entries11 := makeSortedEntries("p11", 32, 128)
		st11, err := h11b.IngestSortedSST(ctx, NewSliceEntryIterator(entries11), IngestOptions{})
		require.NoError(t, err)
		require.True(t, st11.Committed)
		require.Equal(t, uint64(len(entries11)), st11.KeyCount)

		// Crash immediately WITHOUT calling db1.Flush().
		crashedFS := fs.CrashClone(vfs.CrashCloneCfg{})

		p2, _ := openTestPool(t, ClassQueue, 1, crashedFS, dir)
		db2 := p2.DBForGroup(1)
		require.GreaterOrEqual(t, db2.NextIncarnation(), inc11)

		// Both partitions and all their ingested keys must survive intact.
		r10, err := db2.OpenPartition(1, 10)
		require.NoError(t, err)
		defer func() { _ = r10.Close() }()
		require.Equal(t, inc10, r10.Incarnation())
		for _, e := range entries10 {
			got, ok, gerr := r10.Get(e.Key)
			require.NoError(t, gerr)
			require.True(t, ok)
			require.Equal(t, e.Value, got)
		}

		r11, err := db2.OpenPartition(1, 11)
		require.NoError(t, err)
		defer func() { _ = r11.Close() }()
		require.Equal(t, inc11, r11.Incarnation())
		for _, e := range entries11 {
			got, ok, gerr := r11.Get(e.Key)
			require.NoError(t, gerr)
			require.True(t, ok)
			require.Equal(t, e.Value, got)
		}

		// Creating a new partition must allocate a strictly higher incarnation.
		r12, err := db2.CreatePartition(ctx, 1, 12, 1)
		require.NoError(t, err)
		defer func() { _ = r12.Close() }()
		require.Greater(t, r12.Incarnation(), inc11)
	})

	t.Run("pebble_defense_in_depth_orphan_data", func(t *testing.T) {
		fs := vfs.NewCrashableMem()
		const dir = "/wave2-p0-orphan"
		p1, _ := openTestPool(t, ClassKV, 1, fs, dir)
		db1 := p1.DBForGroup(1)

		// Simulate a legacy DB containing orphaned [0x03][part=77][inc=42] keys
		// without any [0x01], [0x02], or [0x04] metadata for inc=42.
		lo, err := DataLowerBound(77, 42)
		require.NoError(t, err)
		var pfx [DataPrefixLen]byte
		copy(pfx[:], lo)
		b := db1.pebble.NewBatch()
		for i := range 20 {
			k := EncodeDataKey(nil, pfx, fmt.Appendf(nil, "zombie-%03d", i))
			require.NoError(t, b.Set(k, []byte("zombie-val"), nil))
		}
		require.NoError(t, db1.pebble.Apply(b, pebble.NoSync))
		require.NoError(t, b.Close())
		require.NoError(t, db1.pebble.Flush())

		crashedFS := fs.CrashClone(vfs.CrashCloneCfg{})

		// Reopen: recoverIncarnationFloorAndPending must jump over [0x03],
		// raise nextIncarnation >= 42, and enqueue (77, 42) into [0x02].
		p2, _ := openTestPool(t, ClassKV, 1, crashedFS, dir)
		db2 := p2.DBForGroup(1)
		require.GreaterOrEqual(t, db2.NextIncarnation(), uint64(42))
		require.Equal(t, int64(1), db2.ReclaimMetrics().PendingReclaims)

		// Creating part 77 must get inc > 42 and see zero zombie keys.
		h77, err := db2.CreatePartition(ctx, 1, 77, 1)
		require.NoError(t, err)
		defer func() { _ = h77.Close() }()
		require.Greater(t, h77.Incarnation(), uint64(42))
		_, ok, err := h77.Get([]byte("zombie-000"))
		require.NoError(t, err)
		require.False(t, ok)

		// RunReclaimOnce must physically remove the orphaned inc=42 data.
		rs, err := db2.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 1, rs.Reclaimed)
		require.Zero(t, db2.ReclaimMetrics().PendingReclaims)

		hi, err := DataUpperBound(77, 42)
		require.NoError(t, err)
		require.Zero(t, countRawKeysInRange(t, db2, lo, hi))
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassQueue, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(1)

		// Create without flush, immediately ingest non-overlapping SST, then crash.
		h10, err := db.CreatePartition(ctx, 1, 10, 1)
		require.NoError(t, err)
		inc10 := h10.Incarnation()
		entries := makeSortedEntries("mp", 16, 64)
		st, err := h10.IngestSortedSST(ctx, NewSliceEntryIterator(entries), IngestOptions{})
		require.NoError(t, err)
		require.True(t, st.Committed)
		require.NoError(t, h10.Close())

		require.NoError(t, db.Crash())
		require.GreaterOrEqual(t, db.NextIncarnation(), inc10)

		r10, err := db.OpenPartition(1, 10)
		require.NoError(t, err)
		defer func() { _ = r10.Close() }()
		require.Equal(t, inc10, r10.Incarnation())
		got, ok, err := r10.Get(entries[0].Key)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, entries[0].Value, got)

		// Defense-in-depth orphan in durable map.
		lo, err := DataLowerBound(88, 55)
		require.NoError(t, err)
		var pfx [DataPrefixLen]byte
		copy(pfx[:], lo)
		db.mu.Lock()
		db.durable[string(EncodeDataKey(nil, pfx, []byte("orphan")))] = []byte("zombie")
		db.mu.Unlock()

		require.NoError(t, db.Crash())
		require.GreaterOrEqual(t, db.NextIncarnation(), uint64(55))
		require.Equal(t, int64(1), db.ReclaimMetrics().PendingReclaims)

		h88, err := db.CreatePartition(ctx, 1, 88, 1)
		require.NoError(t, err)
		defer func() { _ = h88.Close() }()
		require.Greater(t, h88.Incarnation(), uint64(55))
		_, ok, err = h88.Get([]byte("orphan"))
		require.NoError(t, err)
		require.False(t, ok)

		rs, err := db.RunReclaimOnce(ctx, true)
		require.NoError(t, err)
		require.Equal(t, 1, rs.Reclaimed)
		require.Zero(t, db.ReclaimMetrics().PendingReclaims)
	})
}

// TestWave2P1_RecordPartitionTombstonePreservedAcrossHandleApply verifies that
// RecordPartitionTombstone updates all open sibling handles' cached meta so a
// subsequent Apply cannot silently reset ReclaimedBelowEpoch backwards.
func TestWave2P1_RecordPartitionTombstonePreservedAcrossHandleApply(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		pool, _ := openTestPool(t, ClassKV, 1, nil, "/wave2-p1-tombstone")
		db := pool.DBForGroup(1)

		h1, err := db.CreatePartition(ctx, 1, 10, 1)
		require.NoError(t, err)
		defer func() { _ = h1.Close() }()
		h2, err := db.OpenPartition(1, 10)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()

		require.NoError(t, db.RecordPartitionTombstone(ctx, 1, 10, 7))
		require.Equal(t, uint64(7), h1.Meta().ReclaimedBelowEpoch)
		require.Equal(t, uint64(7), h2.Meta().ReclaimedBelowEpoch)

		// Apply with zero ReclaimedBelowEpoch must preserve 7 on both handles and disk.
		require.NoError(t, h1.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("k"), []byte("v"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))

		require.Equal(t, uint64(7), h1.Meta().ReclaimedBelowEpoch)
		require.Equal(t, uint64(7), h2.Meta().ReclaimedBelowEpoch)
		persisted, found, err := db.ReadPartitionMeta(1, 10)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, uint64(7), persisted.ReclaimedBelowEpoch)
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(1)

		h1, err := db.CreatePartition(ctx, 1, 10, 1)
		require.NoError(t, err)
		defer func() { _ = h1.Close() }()
		h2, err := db.OpenPartition(1, 10)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()

		require.NoError(t, db.RecordPartitionTombstone(ctx, 1, 10, 7))
		require.Equal(t, uint64(7), h1.Meta().ReclaimedBelowEpoch)
		require.Equal(t, uint64(7), h2.Meta().ReclaimedBelowEpoch)

		require.NoError(t, h1.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("k"), []byte("v"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))

		require.Equal(t, uint64(7), h1.Meta().ReclaimedBelowEpoch)
		require.Equal(t, uint64(7), h2.Meta().ReclaimedBelowEpoch)
		persisted, found, err := db.ReadPartitionMeta(1, 10)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, uint64(7), persisted.ReclaimedBelowEpoch)
	})
}

// TestWave2P1_SiblingHandlesShareFrozenAndMetaState verifies that duplicate
// open handles for the same (groupID, partID, inc) share canonical metadata,
// freeze state, and apply serialization, while keeping Close() per-handle.
func TestWave2P1_SiblingHandlesShareFrozenAndMetaState(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		pool, _ := openTestPool(t, ClassQueue, 1, nil, "/wave2-p1-sibling")
		db := pool.DBForGroup(1)

		h1, err := db.CreatePartition(ctx, 1, 20, 1)
		require.NoError(t, err)
		h2, err := db.OpenPartition(1, 20)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()

		require.NoError(t, h1.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("a"), []byte("1"))
		}, PartitionMeta{
			AppliedPartitionSeq: 5,
			OwnershipEpoch:      1,
			StagingTargetGen:    3,
			SnapDigest:          0xabc,
		}, 5))

		// h2 immediately sees h1's committed metadata.
		m2 := h2.Meta()
		require.Equal(t, uint64(5), m2.AppliedPartitionSeq)
		require.Equal(t, uint64(3), m2.StagingTargetGen)
		require.Equal(t, uint64(0xabc), m2.SnapDigest)

		// Freezing via h1 immediately blocks Apply and IngestSortedSST on h2.
		require.NoError(t, h1.ApplyControlMeta(PartitionMeta{
			State:          StateFrozen,
			OwnershipEpoch: 1,
			FrozenAtSeq:    5,
			FrozenEpoch:    1,
		}, 0))
		require.Equal(t, StateFrozen, h2.Meta().State)
		require.ErrorIs(t, h2.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("b"), []byte("2"))
		}, PartitionMeta{AppliedPartitionSeq: 6, OwnershipEpoch: 1}, 6), ErrPartitionFrozen)
		_, err = h2.IngestSortedSST(ctx, NewSliceEntryIterator([]Entry{{Key: []byte("b"), Value: []byte("2")}}), IngestOptions{})
		require.ErrorIs(t, err, ErrPartitionFrozen)

		// Unfreezing via h1 immediately allows h2 to write again.
		require.NoError(t, h1.Unfreeze(2, 6))
		require.Equal(t, StateActive, h2.Meta().State)
		require.Equal(t, uint64(2), h2.Meta().OwnershipEpoch)

		// Concurrent writers across h1 and h2 serialize cleanly without races.
		var wg sync.WaitGroup
		for worker, h := range []*PartitionHandle{h1, h2} {
			wg.Add(1)
			go func(id int, handle *PartitionHandle) {
				defer wg.Done()
				for i := range 25 {
					k := fmt.Appendf(nil, "w%d-%03d", id, i)
					if aerr := handle.Apply(func(w *PartitionWriter) error {
						return w.Set(k, []byte("ok"))
					}, PartitionMeta{OwnershipEpoch: 2}, 0); aerr != nil {
						t.Errorf("worker %d apply %d: %v", id, i, aerr)
						return
					}
				}
			}(worker, h)
		}
		wg.Wait()

		// Closing h1 must NOT close h2.
		require.NoError(t, h1.Close())
		_, _, err = h1.Get([]byte("a"))
		require.ErrorIs(t, err, ErrClosed)
		got, ok, err := h2.Get([]byte("a"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("1"), got)
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassQueue, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(1)

		h1, err := db.CreatePartition(ctx, 1, 20, 1)
		require.NoError(t, err)
		h2, err := db.OpenPartition(1, 20)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()

		require.NoError(t, h1.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("a"), []byte("1"))
		}, PartitionMeta{
			AppliedPartitionSeq: 5,
			OwnershipEpoch:      1,
			StagingTargetGen:    3,
			SnapDigest:          0xabc,
		}, 5))
		require.Equal(t, uint64(5), h2.Meta().AppliedPartitionSeq)
		require.Equal(t, uint64(3), h2.Meta().StagingTargetGen)

		require.NoError(t, h1.ApplyControlMeta(PartitionMeta{
			State:          StateFrozen,
			OwnershipEpoch: 1,
			FrozenAtSeq:    5,
			FrozenEpoch:    1,
		}, 0))
		require.Equal(t, StateFrozen, h2.Meta().State)
		require.ErrorIs(t, h2.Apply(func(w *MemPartitionWriter) error {
			return w.Set([]byte("b"), []byte("2"))
		}, PartitionMeta{AppliedPartitionSeq: 6, OwnershipEpoch: 1}, 6), ErrPartitionFrozen)
		_, err = h2.IngestSortedSST(ctx, NewSliceEntryIterator([]Entry{{Key: []byte("b"), Value: []byte("2")}}), IngestOptions{})
		require.ErrorIs(t, err, ErrPartitionFrozen)

		require.NoError(t, h1.Unfreeze(2, 6))
		require.NoError(t, h1.Close())
		_, _, err = h1.Get([]byte("a"))
		require.ErrorIs(t, err, ErrClosed)
		got, ok, err := h2.Get([]byte("a"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("1"), got)
	})
}

// TestWave2P1_ApplyGroupBatchPreservesReclaimedStagingAndDigest verifies that
// ApplyGroupBatch delegates metadata merging to mergeApplyMeta and preserves
// ReclaimedBelowEpoch, StagingTargetGen, and SnapDigest when explicit SetMeta
// leaves them zero.
func TestWave2P1_ApplyGroupBatchPreservesReclaimedStagingAndDigest(t *testing.T) {
	ctx := context.Background()
	pool, _ := openTestPool(t, ClassKV, 1, nil, "/wave2-p1-groupbatch")
	db := pool.DBForGroup(1)

	h, err := db.CreatePartition(ctx, 1, 30, 1)
	require.NoError(t, err)
	defer func() { _ = h.Close() }()

	require.NoError(t, h.ApplyControlMeta(PartitionMeta{
		State:               StateActive,
		OwnershipEpoch:      2,
		ReclaimedBelowEpoch: 9,
		StagingTargetGen:    4,
		SnapDigest:          0xdeadbeef,
	}, 5))

	err = db.ApplyGroupBatch(1, []*PartitionHandle{h}, 10, func(gw *GroupBatchWriter) error {
		pw, werr := gw.Partition(30)
		if werr != nil {
			return werr
		}
		if err := pw.Set([]byte("k1"), []byte("v1")); err != nil {
			return err
		}
		return gw.SetMeta(30, PartitionMeta{
			AppliedPartitionSeq: 3,
			OwnershipEpoch:      2,
		})
	})
	require.NoError(t, err)

	gotMeta := h.Meta()
	require.Equal(t, uint64(3), gotMeta.AppliedPartitionSeq)
	require.Equal(t, uint64(10), gotMeta.AppliedGroupLSN)
	require.Equal(t, uint64(9), gotMeta.ReclaimedBelowEpoch)
	require.Equal(t, uint64(4), gotMeta.StagingTargetGen)
	require.Equal(t, uint64(0xdeadbeef), gotMeta.SnapDigest)

	persisted, found, err := db.ReadPartitionMeta(1, 30)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, gotMeta, persisted)
}

// TestWave2P1_ImportFinishSetsCommittedOnPostActivationFlushError verifies that
// PartitionImporter.Finish and MemPartitionImporter.Finish return
// ImportStats{Committed: true, ...} with populated stats when activation
// succeeds and the trailing FlushContext fails (both fast path and SST path).
func TestWave2P1_ImportFinishSetsCommittedOnPostActivationFlushError(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble_fast_and_sst_paths", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			entries []Entry
			fast    bool
		}{
			{
				name:    "fast_path",
				entries: []Entry{{Key: []byte("a"), Value: []byte("1")}, {Key: []byte("b"), Value: []byte("2")}},
				fast:    true,
			},
			{
				name:    "sst_path",
				entries: makeSortedEntries("big", 300, 512), // > 64 KiB -> spills to SST
				fast:    false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fs := &ingestFaultFS{FS: vfs.NewMem()}
				pool, _ := openTestPool(t, ClassKV, 1, fs, "/wave2-p1-import-"+tc.name)
				t.Cleanup(func() { fs.failCreate.Store(false) })
				db := pool.DBForGroup(1)

				hOld, err := db.CreatePartition(ctx, 1, 40, 1)
				require.NoError(t, err)
				defer func() { _ = hOld.Close() }()
				oldInc := hOld.Incarnation()
				require.NoError(t, db.FlushContext(ctx))

				imp, err := db.NewPartitionImporter(ctx, 1, 40)
				require.NoError(t, err)
				defer func() { _ = imp.Abort() }()
				for _, e := range tc.entries {
					require.NoError(t, imp.Add(e.Key, e.Value))
				}

				if tc.fast {
					// Fast path creates no SST before FlushContext; fail all SST creates now.
					fs.failCreate.Store(true)
				} else {
					// SST path ingests first, then runs onAfterIngestBeforeActivate, then
					// commits activation batch, then calls FlushContext.
					db.onAfterIngestBeforeActivate = func() error {
						fs.failCreate.Store(true)
						return nil
					}
					defer func() { db.onAfterIngestBeforeActivate = nil }()
				}

				st, err := imp.Finish(ctx, PartitionMeta{
					State:          StateActive,
					OwnershipEpoch: 2,
				}, ImportOptions{ExpectedOldIncarnation: oldInc})
				require.Error(t, err)
				require.True(t, st.Committed, "Committed must be true when activation succeeded before flush failed")
				require.Greater(t, st.Incarnation, oldInc)
				require.Equal(t, uint64(len(tc.entries)), st.Keys)
				require.Positive(t, st.Bytes)
				require.Equal(t, tc.fast, st.UsedBatchFastPath)
				if !tc.fast {
					require.Positive(t, st.SSTFiles)
					require.Positive(t, st.IngestBytes)
				}

				// Old handle must already be hidden and new incarnation must be live.
				_, _, gerr := hOld.Get([]byte("a"))
				require.ErrorIs(t, gerr, ErrPartitionDeleted)

				hNew, err := db.OpenPartition(1, 40)
				require.NoError(t, err)
				defer func() { _ = hNew.Close() }()
				require.Equal(t, st.Incarnation, hNew.Incarnation())
				got, ok, err := hNew.Get(tc.entries[0].Key)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, tc.entries[0].Value, got)

				// Clear fault and allow Pebble flush recovery cleanly.
				fs.failCreate.Store(false)
			})
		}
	})

	t.Run("mempool_fast_and_sst_paths", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			entries []Entry
			fast    bool
		}{
			{
				name:    "fast_path",
				entries: []Entry{{Key: []byte("a"), Value: []byte("1")}},
				fast:    true,
			},
			{
				name:    "sst_path",
				entries: makeSortedEntries("mbig", 300, 512),
				fast:    false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mp, err := NewMemPool(ClassKV, 1, 0, nil)
				require.NoError(t, err)
				defer func() { _ = mp.Close() }()
				db := mp.DBForGroup(1)

				hOld, err := db.CreatePartition(ctx, 1, 40, 1)
				require.NoError(t, err)
				defer func() { _ = hOld.Close() }()
				oldInc := hOld.Incarnation()

				imp, err := db.NewMemPartitionImporter(ctx, 1, 40)
				require.NoError(t, err)
				defer func() { _ = imp.Abort() }()
				for _, e := range tc.entries {
					require.NoError(t, imp.Add(e.Key, e.Value))
				}

				injected := errors.New("injected mem flush failure")
				db.onBeforeFlush = func() error { return injected }
				st, err := imp.Finish(ctx, PartitionMeta{
					State:          StateActive,
					OwnershipEpoch: 2,
				}, ImportOptions{ExpectedOldIncarnation: oldInc})
				db.onBeforeFlush = nil

				require.ErrorIs(t, err, injected)
				require.True(t, st.Committed)
				require.Greater(t, st.Incarnation, oldInc)
				require.Equal(t, uint64(len(tc.entries)), st.Keys)
				require.Positive(t, st.Bytes)
				require.Equal(t, tc.fast, st.UsedBatchFastPath)
				if !tc.fast {
					require.Positive(t, st.SSTFiles)
				}
			})
		}
	})
}

// TestWave2P1_FlushContextTransientCompactionAndEmptyTableErrors covers P1-4,
// P1-7, and P2-3:
//   - Ignored "pebble: empty table" flush errors never clear a real flush error.
//   - Stale historical compaction errors do not permanently fail idle flushes.
//   - Repeated FlushContext calls while a disk flush is failing fail fast
//     without rotating extra memtables or deadlocking DB.Close().
//   - IngestSortedSST preserves full IngestStats on post-commit flush error.
func TestWave2P1_FlushContextTransientCompactionAndEmptyTableErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("empty_table_does_not_clear_real_flush_err", func(t *testing.T) {
		pool, _ := openTestPool(t, ClassKV, 1, nil, "/wave2-p1-empty-table")
		db := pool.DBForGroup(1)

		errDisk := errors.New("injected ENOSPC")
		db.bgJobMu.Lock()
		db.flushSeq[1] = db.bgErrSeq
		db.bgJobMu.Unlock()
		db.onFlushEnd(pebble.FlushInfo{JobID: 1, Err: errDisk})
		require.ErrorIs(t, db.BackgroundError(), errDisk)

		// Ignored "pebble: empty table" must NOT clear lastFlushErr.
		db.bgJobMu.Lock()
		db.flushSeq[2] = db.bgErrSeq
		db.bgJobMu.Unlock()
		db.onFlushEnd(pebble.FlushInfo{JobID: 2, Err: errors.New("pebble: empty table")})
		require.ErrorIs(t, db.BackgroundError(), errDisk)

		// A genuine nil-error flush clears lastFlushErr.
		db.bgJobMu.Lock()
		db.flushSeq[3] = db.bgErrSeq
		db.bgJobMu.Unlock()
		db.onFlushEnd(pebble.FlushInfo{JobID: 3, Err: nil})
		require.NoError(t, db.BackgroundError())
	})

	t.Run("stale_compaction_err_does_not_fail_idle_flush", func(t *testing.T) {
		pool, _ := openTestPool(t, ClassKV, 1, nil, "/wave2-p1-compaction-idle")
		db := pool.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 50, 1)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		require.NoError(t, db.FlushContext(ctx))

		errComp := errors.New("transient compaction I/O error")
		db.bgJobMu.Lock()
		db.compactSeq[10] = db.bgErrSeq
		db.bgJobMu.Unlock()
		db.onCompactionEnd(pebble.CompactionInfo{JobID: 10, Err: errComp})
		require.ErrorIs(t, db.BackgroundError(), errComp)

		// Idle FlushContext (wantSeq <= flushedSeq) must succeed despite stale compaction err.
		require.NoError(t, db.FlushContext(ctx))
	})

	t.Run("failing_flush_no_extra_rotations_and_close_no_deadlock", func(t *testing.T) {
		fs := &ingestFaultFS{FS: vfs.NewMem()}
		cache := pebble.NewCache(8 << 20)
		defer cache.Unref()
		pool, err := Open(PoolConfig{
			Dir:                "/wave2-p1-flush-stall-close",
			FS:                 fs,
			Class:              ClassKV,
			NumDBs:             1,
			Cache:              cache,
			MemTableBytes:      2 << 20,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		db := pool.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 51, 1)
		require.NoError(t, err)
		require.NoError(t, db.FlushContext(ctx))

		// Break SST creation so flush fails.
		fs.failCreate.Store(true)
		require.NoError(t, h.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("k0"), []byte("v0"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
		require.Error(t, db.FlushContext(ctx))

		callsAfterFirstErr := db.FlushCalls()
		// Repeated writes + FlushContext (more than KVMemTableStopWritesThreshold=4)
		// must fail fast without initiating extra AsyncFlush memtable rotations.
		for i := range 6 {
			require.NoError(t, h.Apply(func(w *PartitionWriter) error {
				return w.Set(fmt.Appendf(nil, "k%d", i+1), []byte("v"))
			}, PartitionMeta{AppliedPartitionSeq: uint64(i + 2), OwnershipEpoch: 1}, uint64(i+2)))
			require.Error(t, db.FlushContext(ctx))
		}
		require.Equal(t, callsAfterFirstErr, db.FlushCalls(), "must not rotate extra memtables while lastFlushErr is active")

		// Close handle and pool while disk is STILL failing; Close must not deadlock.
		require.NoError(t, h.Close())
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- pool.Close()
		}()
		select {
		case cerr := <-closeDone:
			require.NoError(t, cerr)
		case <-time.After(10 * time.Second):
			fs.failCreate.Store(false)
			t.Fatal("DB.Close() deadlocked after flush error")
		}
	})

	t.Run("ingest_post_commit_flush_error_preserves_full_stats", func(t *testing.T) {
		fs := &ingestFaultFS{FS: vfs.NewMem()}
		pool, _ := openTestPool(t, ClassQueue, 1, fs, "/wave2-p1-ingest-stats-err")
		t.Cleanup(func() { fs.failCreate.Store(false) })
		db := pool.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 52, 1)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		require.NoError(t, h.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("old-del"), []byte("stale"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
		require.NoError(t, db.FlushContext(ctx))

		entries := []Entry{
			{Key: []byte("k1"), Value: []byte("v1")},
			{Key: []byte("k2"), Value: []byte("v2")},
			{Key: []byte("old-del"), Value: []byte("filtered")},
		}
		st, err := h.IngestSortedSST(ctx, NewSliceEntryIterator(entries), IngestOptions{
			PostBuildDeletes: func() [][]byte {
				// Fail trailing flush for ApplyPostBuildDeletesToDB after SST build.
				fs.failCreate.Store(true)
				return [][]byte{[]byte("old-del")}
			},
			ApplyPostBuildDeletesToDB: true,
		})
		// Because PostBuildDeletes filtered 1 key, filterSSTFile needed to create a
		// filtered SST. Verify instead with an untouched SST + ApplyPostBuildDeletesToDB
		// on a separate key so IngestWithStats commits cleanly and trailing Flush fails.
		_ = st
		_ = err
		fs.failCreate.Store(false)

		h2, err := db.CreatePartition(ctx, 1, 53, 1)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		require.NoError(t, h2.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte("a-old-del"), []byte("stale"))
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
		require.NoError(t, db.FlushContext(ctx))

		entries2 := []Entry{
			{Key: []byte("m1"), Value: []byte("v1")},
			{Key: []byte("m2"), Value: []byte("v2")},
		}
		st2, err := h2.IngestSortedSST(ctx, NewSliceEntryIterator(entries2), IngestOptions{
			PostBuildDeletes: func() [][]byte {
				// Key "a-old-del" does not overlap ["m1", "m2"], so no filtered SST
				// is written; IngestWithStats links the built SST, applyBatch deletes
				// "a-old-del", and Step 4 FlushContext fails with errIngestFault.
				fs.failCreate.Store(true)
				return [][]byte{[]byte("a-old-del")}
			},
			ApplyPostBuildDeletesToDB: true,
		})
		require.Error(t, err)
		require.True(t, st2.Committed)
		require.Equal(t, 1, st2.SSTCount)
		require.Equal(t, uint64(2), st2.KeyCount)
		require.Positive(t, st2.BytesWritten)
		fs.failCreate.Store(false)

		// Live view reflects both ingested keys and deleted older key.
		_, okDel, gerr := h2.Get([]byte("a-old-del"))
		require.NoError(t, gerr)
		require.False(t, okDel)
		gotM1, okM1, gerr := h2.Get([]byte("m1"))
		require.NoError(t, gerr)
		require.True(t, okM1)
		require.Equal(t, []byte("v1"), gotM1)
	})
}

// TestWave2P1_MemDBHideUpdatesGroupLSNCacheNoRegression verifies that
// MemPartitionHandle.HideAndScheduleReclaimWithMeta updates MemDB.groupLSNCache
// so a subsequent Apply with a lower groupAppliedLSN never regresses [0x00].
func TestWave2P1_MemDBHideUpdatesGroupLSNCacheNoRegression(t *testing.T) {
	ctx := context.Background()
	mp, err := NewMemPool(ClassKV, 1, 0, nil)
	require.NoError(t, err)
	defer func() { _ = mp.Close() }()
	db := mp.DBForGroup(1)

	h1, err := db.CreatePartition(ctx, 1, 60, 1)
	require.NoError(t, err)
	defer func() { _ = h1.Close() }()
	h2, err := db.CreatePartition(ctx, 1, 61, 1)
	require.NoError(t, err)
	defer func() { _ = h2.Close() }()

	require.NoError(t, h1.Apply(func(w *MemPartitionWriter) error {
		return w.Set([]byte("k"), []byte("v"))
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 10))
	lsn, err := db.CachedGroupAppliedLSN(1)
	require.NoError(t, err)
	require.Equal(t, uint64(10), lsn)

	// Hide h1 advancing groupAppliedLSN to 50.
	require.NoError(t, h1.HideAndScheduleReclaimWithMeta(ctx, 2, 50))
	lsn, err = db.CachedGroupAppliedLSN(1)
	require.NoError(t, err)
	require.Equal(t, uint64(50), lsn)

	// Applying on h2 with a lower groupAppliedLSN (20) must NOT regress [0x00][1].
	require.NoError(t, h2.Apply(func(w *MemPartitionWriter) error {
		return w.Set([]byte("k2"), []byte("v2"))
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 20))

	gm, found, err := db.ReadGroupMeta(1)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint64(50), gm.AppliedGroupLSN)
	lsn, err = db.CachedGroupAppliedLSN(1)
	require.NoError(t, err)
	require.Equal(t, uint64(50), lsn)
}

// TestWave2P1_HideRetryPreservesHigherEpochAndLSN verifies that when
// HideAndScheduleReclaimWithMeta fails during its trailing FlushContext and is
// retried with higher reclaimedBelowEpoch / groupAppliedLSN, the retry persists
// the higher values durably instead of dropping them.
func TestWave2P1_HideRetryPreservesHigherEpochAndLSN(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		fs := &ingestFaultFS{FS: vfs.NewCrashableMem()}
		const dir = "/wave2-p1-hide-retry"
		pool, _ := openTestPool(t, ClassKV, 1, fs, dir)
		t.Cleanup(func() { fs.failCreate.Store(false) })
		db := pool.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 70, 1)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		require.NoError(t, db.FlushContext(ctx))

		// Fail flush on first hide attempt with (epoch=5, lsn=100).
		fs.failCreate.Store(true)
		err = h.HideAndScheduleReclaimWithMeta(ctx, 5, 100)
		require.Error(t, err)

		// Recover disk and wait briefly for Pebble's retry flush to clear if needed,
		// then retry hide with HIGHER (epoch=9, lsn=250).
		fs.failCreate.Store(false)
		require.Eventually(t, func() bool {
			return db.BackgroundError() == nil
		}, 5*time.Second, 10*time.Millisecond)

		require.NoError(t, h.HideAndScheduleReclaimWithMeta(ctx, 9, 250))

		meta, found, err := db.ReadPartitionMeta(1, 70)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, StateDeleted, meta.State)
		require.Equal(t, uint64(9), meta.ReclaimedBelowEpoch)
		require.Equal(t, uint64(250), meta.AppliedGroupLSN)

		gm, gfound, err := db.ReadGroupMeta(1)
		require.NoError(t, err)
		require.True(t, gfound)
		require.Equal(t, uint64(250), gm.AppliedGroupLSN)

		// Verify durability across crash clone.
		crashMem := fs.FS.(*vfs.MemFS)
		crashedFS := crashMem.CrashClone(vfs.CrashCloneCfg{})
		p2, _ := openTestPool(t, ClassKV, 1, crashedFS, dir)
		db2 := p2.DBForGroup(1)

		meta2, found2, err := db2.ReadPartitionMeta(1, 70)
		require.NoError(t, err)
		require.True(t, found2)
		require.Equal(t, StateDeleted, meta2.State)
		require.Equal(t, uint64(9), meta2.ReclaimedBelowEpoch)
		require.Equal(t, uint64(250), meta2.AppliedGroupLSN)

		gm2, gfound2, err := db2.ReadGroupMeta(1)
		require.NoError(t, err)
		require.True(t, gfound2)
		require.Equal(t, uint64(250), gm2.AppliedGroupLSN)
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 70, 1)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		require.NoError(t, db.FlushContext(ctx))

		injected := errors.New("injected mem hide flush error")
		db.onBeforeFlush = func() error { return injected }
		require.ErrorIs(t, h.HideAndScheduleReclaimWithMeta(ctx, 5, 100), injected)
		db.onBeforeFlush = nil

		require.NoError(t, h.HideAndScheduleReclaimWithMeta(ctx, 9, 250))

		require.NoError(t, db.Crash())
		meta, found, err := db.ReadPartitionMeta(1, 70)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, StateDeleted, meta.State)
		require.Equal(t, uint64(9), meta.ReclaimedBelowEpoch)
		require.Equal(t, uint64(250), meta.AppliedGroupLSN)

		gm, gfound, err := db.ReadGroupMeta(1)
		require.NoError(t, err)
		require.True(t, gfound)
		require.Equal(t, uint64(250), gm.AppliedGroupLSN)
	})
}

// TestWave2P2_SnapshotReadMetaRejectsReclaimedIncarnation verifies that
// PartitionSnapshot.ReadMeta and MemPartitionSnapshot.ReadMeta reject
// snapshots whose cut observes StateDeleted or a mismatched incarnation.
func TestWave2P2_SnapshotReadMetaRejectsReclaimedIncarnation(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		pool, _ := openTestPool(t, ClassKV, 1, nil, "/wave2-p2-snapmeta")
		db := pool.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 80, 1)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		inc1 := h.Incarnation()

		// Snapshot taken before hide sees inc1 active -> ReadMeta succeeds.
		snapBefore, err := h.NewSnapshot()
		require.NoError(t, err)
		defer func() { _ = snapBefore.Close() }()
		m, err := snapBefore.ReadMeta()
		require.NoError(t, err)
		require.Equal(t, inc1, m.Incarnation)
		require.Equal(t, StateActive, m.State)

		// Hide partition -> a snapshot cut observing StateDeleted must return ErrPartitionDeleted.
		require.NoError(t, h.HideAndScheduleReclaim(ctx))
		// snapBefore's cut is still pre-hide and remains valid.
		mBefore, err := snapBefore.ReadMeta()
		require.NoError(t, err)
		require.Equal(t, inc1, mBefore.Incarnation)

		// Construct a snapshot cut pinned to inc1 taken AFTER hide (simulating the
		// race window between acquirePinnedRead and pebble.NewSnapshot).
		var dummyPin atomic.Int64
		require.NoError(t, db.acquireOp())
		dummyPin.Add(1)
		snapDeleted := &PartitionSnapshot{
			snap:    db.pebble.NewSnapshot(),
			db:      db,
			groupID: 1,
			partID:  80,
			inc:     inc1,
			pin:     &dummyPin,
		}
		_, err = snapDeleted.ReadMeta()
		require.ErrorIs(t, err, ErrPartitionDeleted)
		require.NoError(t, snapDeleted.Close())

		// Recreate partition at inc2 > inc1 -> a snapshot pinned to inc1 observing
		// inc2 must also return ErrPartitionDeleted.
		h2, err := db.CreatePartition(ctx, 1, 80, 2)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		require.Greater(t, h2.Incarnation(), inc1)

		require.NoError(t, db.acquireOp())
		dummyPin.Add(1)
		snapMismatch := &PartitionSnapshot{
			snap:    db.pebble.NewSnapshot(),
			db:      db,
			groupID: 1,
			partID:  80,
			inc:     inc1,
			pin:     &dummyPin,
		}
		_, err = snapMismatch.ReadMeta()
		require.ErrorIs(t, err, ErrPartitionDeleted)
		require.NoError(t, snapMismatch.Close())
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(1)

		h, err := db.CreatePartition(ctx, 1, 80, 1)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		inc1 := h.Incarnation()

		require.NoError(t, h.HideAndScheduleReclaim(ctx))
		db.mu.RLock()
		kvDeleted := cloneKVMap(db.live)
		db.mu.RUnlock()
		snapDeleted := &MemPartitionSnapshot{
			db:      db,
			groupID: 1,
			partID:  80,
			inc:     inc1,
			kv:      kvDeleted,
		}
		_, err = snapDeleted.ReadMeta()
		require.ErrorIs(t, err, ErrPartitionDeleted)

		h2, err := db.CreatePartition(ctx, 1, 80, 2)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		db.mu.RLock()
		kvReplaced := cloneKVMap(db.live)
		db.mu.RUnlock()
		snapMismatch := &MemPartitionSnapshot{
			db:      db,
			groupID: 1,
			partID:  80,
			inc:     inc1,
			kv:      kvReplaced,
		}
		_, err = snapMismatch.ReadMeta()
		require.ErrorIs(t, err, ErrPartitionDeleted)
	})
}

// TestWave2P2_MergeControlMetaBlocksFrozenToStagingSameEpoch verifies that
// leaving StateFrozen into ANY non-frozen state (StateActive OR StateStaging)
// requires a strictly higher OwnershipEpoch so Frozen -> Staging -> Active
// cannot bypass the unfreeze epoch fence.
func TestWave2P2_MergeControlMetaBlocksFrozenToStagingSameEpoch(t *testing.T) {
	ctx := context.Background()

	// Direct unit check on mergeControlMeta.
	frozen := PartitionMeta{
		Version:        PartitionMetaVersion,
		State:          StateFrozen,
		Incarnation:    1,
		OwnershipEpoch: 3,
		FrozenAtSeq:    10,
		FrozenEpoch:    3,
	}
	_, err := mergeControlMeta(frozen, 1, PartitionMeta{State: StateStaging, OwnershipEpoch: 3}, 0)
	require.ErrorIs(t, err, ErrStaleEpoch)
	_, err = mergeControlMeta(frozen, 1, PartitionMeta{State: StateActive, OwnershipEpoch: 3}, 0)
	require.ErrorIs(t, err, ErrStaleEpoch)
	merged, err := mergeControlMeta(frozen, 1, PartitionMeta{State: StateStaging, OwnershipEpoch: 4}, 0)
	require.NoError(t, err)
	require.Equal(t, StateStaging, merged.State)
	require.Equal(t, uint64(4), merged.OwnershipEpoch)

	// End-to-end check on both DB and MemDB.
	t.Run("pebble", func(t *testing.T) {
		pool, _ := openTestPool(t, ClassKV, 1, nil, "/wave2-p2-frozen-staging")
		db := pool.DBForGroup(1)
		h, err := db.CreatePartition(ctx, 1, 90, 3)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()

		require.NoError(t, h.ApplyControlMeta(PartitionMeta{
			State:          StateFrozen,
			OwnershipEpoch: 3,
			FrozenAtSeq:    1,
			FrozenEpoch:    3,
		}, 1))

		require.ErrorIs(t, h.ApplyControlMeta(PartitionMeta{
			State:          StateStaging,
			OwnershipEpoch: 3,
		}, 2), ErrStaleEpoch)
		require.Equal(t, StateFrozen, h.Meta().State)

		require.NoError(t, h.ApplyControlMeta(PartitionMeta{
			State:          StateStaging,
			OwnershipEpoch: 4,
		}, 2))
		require.Equal(t, StateStaging, h.Meta().State)
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(1)
		h, err := db.CreatePartition(ctx, 1, 90, 3)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()

		require.NoError(t, h.ApplyControlMeta(PartitionMeta{
			State:          StateFrozen,
			OwnershipEpoch: 3,
			FrozenAtSeq:    1,
			FrozenEpoch:    3,
		}, 1))

		require.ErrorIs(t, h.ApplyControlMeta(PartitionMeta{
			State:          StateStaging,
			OwnershipEpoch: 3,
		}, 2), ErrStaleEpoch)
		require.Equal(t, StateFrozen, h.Meta().State)

		require.NoError(t, h.ApplyControlMeta(PartitionMeta{
			State:          StateStaging,
			OwnershipEpoch: 4,
		}, 2))
		require.Equal(t, StateStaging, h.Meta().State)
	})
}

// TestWave2SecondPass_EmptyTableRecoveryClearsFlushWedge verifies that if
// lastFlushErr is set while MemTable.Count == 1 (e.g., after a retrying flush
// completed with ignored "pebble: empty table" once disk recovered), a
// subsequent write + FlushContext is NOT permanently wedged by wouldWriteStall,
// flushes cleanly to disk, and clears lastFlushErr.
func TestWave2SecondPass_EmptyTableRecoveryClearsFlushWedge(t *testing.T) {
	ctx := context.Background()
	pool, _ := openTestPool(t, ClassKV, 1, nil, "/wave2-2p-empty-table-recover")
	db := pool.DBForGroup(1)

	h, err := db.CreatePartition(ctx, 1, 91, 1)
	require.NoError(t, err)
	defer func() { _ = h.Close() }()
	require.NoError(t, db.FlushContext(ctx))

	// Simulate a prior flush error followed by an ignored "pebble: empty table"
	// completion (leaving lastFlushErr set while MemTable.Count == 1).
	errDisk := errors.New("transient ENOSPC")
	db.bgJobMu.Lock()
	db.flushSeq[100] = db.bgErrSeq
	db.bgJobMu.Unlock()
	db.onFlushEnd(pebble.FlushInfo{JobID: 100, Err: errDisk})

	db.bgJobMu.Lock()
	db.flushSeq[101] = db.bgErrSeq
	db.bgJobMu.Unlock()
	db.onFlushEnd(pebble.FlushInfo{JobID: 101, Err: errors.New("pebble: empty table")})
	require.ErrorIs(t, db.BackgroundError(), errDisk)
	require.LessOrEqual(t, db.pebble.Metrics().MemTable.Count, int64(1))

	// A new write + FlushContext must succeed (not wedge in wouldWriteStall)
	// and clear lastFlushErr via the real nil-error FlushEnd.
	require.NoError(t, h.Apply(func(w *PartitionWriter) error {
		return w.Set([]byte("recover-k"), []byte("recover-v"))
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
	require.NoError(t, db.FlushContext(ctx))
	require.NoError(t, db.BackgroundError())
}

// TestWave2SecondPass_ImportPostFlushErrThenIngestCrashPreservesData verifies
// that commitActivationBatch / MemPartitionImporter.Finish record
// createdWriteSeq for dstInc so that if Finish's trailing FlushContext fails
// (Committed: true), a subsequent OpenPartition -> IngestSortedSST flushes the
// activation batch BEFORE linking L6 SSTs, surviving an immediate crash on both
// DB and MemDB.
func TestWave2SecondPass_ImportPostFlushErrThenIngestCrashPreservesData(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble", func(t *testing.T) {
		crashMem := vfs.NewCrashableMem()
		fs := &ingestFaultFS{FS: crashMem}
		const dir = "/wave2-2p-import-ingest-crash"
		p1, _ := openTestPool(t, ClassQueue, 1, fs, dir)
		t.Cleanup(func() { fs.failCreate.Store(false) })
		db1 := p1.DBForGroup(1)

		imp, err := db1.NewPartitionImporter(ctx, 1, 92)
		require.NoError(t, err)
		defer func() { _ = imp.Abort() }()
		require.NoError(t, imp.Add([]byte("a-init"), []byte("init-v")))

		// Fail Finish's trailing FlushContext after activation commits.
		fs.failCreate.Store(true)
		impStats, err := imp.Finish(ctx, PartitionMeta{
			State:          StateActive,
			OwnershipEpoch: 1,
		}, ImportOptions{})
		require.Error(t, err)
		require.True(t, impStats.Committed)
		dstInc := impStats.Incarnation

		// Recover disk; do NOT explicitly call FlushContext before OpenPartition + IngestSortedSST.
		fs.failCreate.Store(false)
		require.Eventually(t, func() bool {
			return db1.BackgroundError() == nil
		}, 5*time.Second, 10*time.Millisecond)

		h, err := db1.OpenPartition(1, 92)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		require.Equal(t, dstInc, h.Incarnation())
		require.Greater(t, h.shared.createdWriteSeq, db1.flushedSeq.Load(), "OpenPartition must inherit unflushed activation createdWriteSeq")

		entries := makeSortedEntries("z-ing", 16, 64)
		ingStats, err := h.IngestSortedSST(ctx, NewSliceEntryIterator(entries), IngestOptions{})
		require.NoError(t, err)
		require.True(t, ingStats.Committed)

		// Crash immediately without extra Flush: activation + imported key + ingested keys must survive!
		crashedFS := crashMem.CrashClone(vfs.CrashCloneCfg{})
		p2, _ := openTestPool(t, ClassQueue, 1, crashedFS, dir)
		db2 := p2.DBForGroup(1)

		h2, err := db2.OpenPartition(1, 92)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		require.Equal(t, dstInc, h2.Incarnation())

		gotInit, okInit, err := h2.Get([]byte("a-init"))
		require.NoError(t, err)
		require.True(t, okInit)
		require.Equal(t, []byte("init-v"), gotInit)

		for _, e := range entries {
			got, ok, gerr := h2.Get(e.Key)
			require.NoError(t, gerr)
			require.True(t, ok)
			require.Equal(t, e.Value, got)
		}
	})

	t.Run("mempool", func(t *testing.T) {
		mp, err := NewMemPool(ClassQueue, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(1)

		imp, err := db.NewMemPartitionImporter(ctx, 1, 92)
		require.NoError(t, err)
		defer func() { _ = imp.Abort() }()
		require.NoError(t, imp.Add([]byte("a-init"), []byte("init-v")))

		injected := errors.New("injected mem finish flush err")
		db.onBeforeFlush = func() error { return injected }
		impStats, err := imp.Finish(ctx, PartitionMeta{
			State:          StateActive,
			OwnershipEpoch: 1,
		}, ImportOptions{})
		db.onBeforeFlush = nil
		require.ErrorIs(t, err, injected)
		require.True(t, impStats.Committed)
		dstInc := impStats.Incarnation

		// OpenPartition -> IngestSortedSST -> immediate Crash without manual Flush.
		h, err := db.OpenPartition(1, 92)
		require.NoError(t, err)
		require.Equal(t, dstInc, h.Incarnation())
		require.Greater(t, h.shared.createdWriteSeq, db.flushedSeq.Load(), "OpenPartition must inherit unflushed activation createdWriteSeq")

		entries := makeSortedEntries("z-ing", 16, 64)
		ingStats, err := h.IngestSortedSST(ctx, NewSliceEntryIterator(entries), IngestOptions{})
		require.NoError(t, err)
		require.True(t, ingStats.Committed)
		require.NoError(t, h.Close())

		require.NoError(t, db.Crash())

		h2, err := db.OpenPartition(1, 92)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		require.Equal(t, dstInc, h2.Incarnation())

		gotInit, okInit, err := h2.Get([]byte("a-init"))
		require.NoError(t, err)
		require.True(t, okInit)
		require.Equal(t, []byte("init-v"), gotInit)

		for _, e := range entries {
			got, ok, gerr := h2.Get(e.Key)
			require.NoError(t, gerr)
			require.True(t, ok)
			require.Equal(t, e.Value, got)
		}
	})
}
