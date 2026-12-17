package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/stretchr/testify/require"
)

type coldIndexBackendFactory struct {
	name string
	open func(t *testing.T) ColdIndex
}

func coldIndexBackends(sharedCache *pebble.Cache) []coldIndexBackendFactory {
	return []coldIndexBackendFactory{
		{
			name: "PebbleDisk",
			open: func(t *testing.T) ColdIndex {
				t.Helper()
				idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
					Dir: filepath.Join(t.TempDir(), "coldidx"),
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = idx.Close() })
				return idx
			},
		},
		{
			name: "PebbleMemFS",
			open: func(t *testing.T) ColdIndex {
				t.Helper()
				idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
					Dir:           "/coldidx",
					FS:            vfs.NewMem(),
					Cache:         sharedCache,
					MemTableBytes: 1 << 20,
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = idx.Close() })
				return idx
			},
		},
		{
			name: "MemColdIndex",
			open: func(t *testing.T) ColdIndex {
				t.Helper()
				idx := NewMemColdIndex()
				t.Cleanup(func() { _ = idx.Close() })
				return idx
			},
		},
	}
}

func makeTestGroupID(n uint64) [16]byte {
	var g [16]byte
	g[0] = byte(n >> 56)
	g[1] = byte(n >> 48)
	g[2] = byte(n >> 40)
	g[3] = byte(n >> 32)
	g[4] = byte(n >> 24)
	g[5] = byte(n >> 16)
	g[6] = byte(n >> 8)
	g[7] = byte(n)
	g[15] = byte(n)
	return g
}

func makeTestColdEntry(id string, groupNum uint64, ptr uint64, atMS int64, enqLSN, mutLSN uint64, blockID uint32, blockEpoch uint64, slot uint16, blockType coldqueue.BlockType, validLoc, isWheel bool) ColdIndexEntry {
	idBytes := []byte(id)
	return ColdIndexEntry{
		ItemIDHash:  queue.HashItemID(idBytes),
		GroupID:     makeTestGroupID(groupNum),
		PointerHash: coldqueue.PointerHashFromUint64(ptr),
		AtMS:        atMS,
		EnqueueLSN:  enqLSN,
		MutLSN:      mutLSN,
		ColdLoc: coldqueue.ColdLocHint{
			BlockID:    blockID,
			BlockEpoch: blockEpoch,
			SlotOrPage: slot,
			BlockType:  blockType,
			Valid:      validLoc,
		},
		IsWheel: isWheel,
		ItemID:  idBytes,
	}
}

func assertColdEntryEqual(t *testing.T, want, got ColdIndexEntry, wantEpoch uint64, expectItemID bool) {
	t.Helper()
	require.Equal(t, want.ItemIDHash, got.ItemIDHash)
	require.Equal(t, want.GroupID, got.GroupID)
	require.Equal(t, want.PointerHash, got.PointerHash)
	require.Equal(t, want.AtMS, got.AtMS)
	require.Equal(t, want.EnqueueLSN, got.EnqueueLSN)
	require.Equal(t, want.MutLSN, got.MutLSN)
	require.Equal(t, want.ColdLoc, got.ColdLoc)
	require.Equal(t, want.IsWheel, got.IsWheel)
	require.Equal(t, wantEpoch, got.SpillEpoch)
	if expectItemID {
		if len(want.ItemID) == 0 {
			require.Empty(t, got.ItemID)
		} else {
			require.Equal(t, want.ItemID, got.ItemID)
		}
	} else {
		require.Nil(t, got.ItemID)
	}
}

func TestColdIndex_EpochHelpers(t *testing.T) {
	aborted := []EpochRange{{From: 2, To: 3}, {From: 7, To: 7}}

	require.False(t, IsEpochAborted(1, aborted))
	require.True(t, IsEpochAborted(2, aborted))
	require.True(t, IsEpochAborted(3, aborted))
	require.False(t, IsEpochAborted(4, aborted))
	require.True(t, IsEpochAborted(7, aborted))
	require.False(t, IsEpochAborted(8, aborted))

	require.False(t, IsValidColdIdxEpoch(0, 10, nil))
	require.False(t, IsValidColdIdxEpoch(1, 0, nil))
	require.True(t, IsValidColdIdxEpoch(1, 10, aborted))
	require.False(t, IsValidColdIdxEpoch(2, 10, aborted))
	require.False(t, IsValidColdIdxEpoch(3, 10, aborted))
	require.True(t, IsValidColdIdxEpoch(4, 10, aborted))
	require.False(t, IsValidColdIdxEpoch(7, 10, aborted))
	require.True(t, IsValidColdIdxEpoch(10, 10, aborted))
	require.False(t, IsValidColdIdxEpoch(11, 10, aborted))
}

func TestColdIndex_BasicRoundTrip(t *testing.T) {
	sharedCache := pebble.NewCache(8 << 20)
	defer sharedCache.Unref()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			require.Equal(t, uint64(0), idx.MaxWrittenEpoch())
			require.NoError(t, idx.BackgroundError())

			// Epoch 0 is invalid for PutBatch.
			require.ErrorIs(t, idx.PutBatch(0, []ColdIndexEntry{
				makeTestColdEntry("bad", 1, 1, 100, 1, 1, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false),
			}), ErrColdIndexInvalidArg)

			longID := string(bytes.Repeat([]byte("x"), 1024))
			binID := string([]byte{0x00, 0x01, 0xff, 0xfe, 'a', 'b'})

			e1 := makeTestColdEntry("item-fifo-1", 10, 0xaaa, 1_700_000_000_000, 11, 12, 42, 99, 3, coldqueue.BlockTypeFIFOSharedSlab, true, false)
			e2 := makeTestColdEntry(longID, 10, 0xbbb, 1_700_000_050_000, 13, 13, 77, 100, 0, coldqueue.BlockTypeWheelBucket, true, true)
			e3 := makeTestColdEntry(binID, 20, 0xccc, 1_700_000_090_000, 14, 15, 0, 0, 0, 0, false, false)
			e4 := makeTestColdEntry("", 20, 0xddd, 1_700_000_095_000, 16, 17, 9, 10, 1, coldqueue.BlockTypeFIFODedicated, true, false)

			require.NoError(t, idx.PutBatch(1, []ColdIndexEntry{e1, e2, e3, e4}))
			require.Equal(t, uint64(1), idx.MaxWrittenEpoch())
			require.NoError(t, idx.RecordCommittedEpoch(1))
			require.NoError(t, idx.Flush(context.Background()))
			require.NoError(t, idx.BackgroundError())

			// maxValidEpoch == 0 returns nothing (no ambiguity).
			_, found, err := idx.GetItem(e1.ItemIDHash, 0, nil)
			require.NoError(t, err)
			require.False(t, found)

			groupEmpty, err := idx.ItemsByGroup(e1.GroupID, 0, nil)
			require.NoError(t, err)
			require.Empty(t, groupEmpty)

			// Exact ItemID and metadata round-trip.
			for _, want := range []ColdIndexEntry{e1, e2, e3, e4} {
				got, ok, err := idx.GetItem(want.ItemIDHash, 1, nil)
				require.NoError(t, err)
				require.True(t, ok)
				assertColdEntryEqual(t, want, got, 1, true)
			}

			// Mutating caller's returned ItemID must not alias internal state.
			got1, ok, err := idx.GetItem(e1.ItemIDHash, 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			got1.ItemID[0] ^= 0xff
			got1Again, ok, err := idx.GetItem(e1.ItemIDHash, 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, e1.ItemID, got1Again.ItemID)

			// Missing item returns false, nil.
			_, ok, err = idx.GetItem(queue.HashItemID([]byte("does-not-exist")), math.MaxUint64, nil)
			require.NoError(t, err)
			require.False(t, ok)

			// ItemsByGroup returns all items in group sorted by ItemIDHash asc.
			g10, err := idx.ItemsByGroup(makeTestGroupID(10), 1, nil)
			require.NoError(t, err)
			require.Len(t, g10, 2)
			byHash := map[queue.ItemKey]ColdIndexEntry{e1.ItemIDHash: e1, e2.ItemIDHash: e2}
			require.True(t, g10[0].ItemIDHash.Less(g10[1].ItemIDHash))
			for _, got := range g10 {
				want, exists := byHash[got.ItemIDHash]
				require.True(t, exists)
				assertColdEntryEqual(t, want, got, 1, false)
			}

			gMissing, err := idx.ItemsByGroup(makeTestGroupID(999), 1, nil)
			require.NoError(t, err)
			require.Empty(t, gMissing)

			// Canceled Flush returns context.Canceled.
			canceledCtx, cancel := context.WithCancel(context.Background())
			cancel()
			require.ErrorIs(t, idx.Flush(canceledCtx), context.Canceled)
		})
	}
}

func TestColdIndex_EpochRollbackAndDoubleCrash(t *testing.T) {
	sharedCache := pebble.NewCache(8 << 20)
	defer sharedCache.Unref()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			const grp = 42
			// Epoch E = 1: committed baseline.
			e1 := makeTestColdEntry("item-respill", grp, 100, 1000, 10, 10, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
			eOther1 := makeTestColdEntry("item-stable", grp, 100, 1100, 11, 11, 1, 1, 1, coldqueue.BlockTypeFIFODedicated, true, false)
			require.NoError(t, idx.PutBatch(1, []ColdIndexEntry{e1, eOther1}))
			require.NoError(t, idx.RecordCommittedEpoch(1))
			require.NoError(t, idx.Flush(context.Background()))

			// Epoch E+1 = 2: re-spill item-respill + spill new item-only-ep2.
			e2 := makeTestColdEntry("item-respill", grp, 100, 2000, 10, 25, 2, 2, 4, coldqueue.BlockTypeWheelBucket, true, true)
			eOnly2 := makeTestColdEntry("item-only-ep2", grp, 100, 2500, 26, 26, 2, 2, 5, coldqueue.BlockTypeWheelBucket, true, true)
			require.NoError(t, idx.PutBatch(2, []ColdIndexEntry{e2, eOnly2}))
			require.Equal(t, uint64(2), idx.MaxWrittenEpoch())

			// Live view at maxValid=2 sees epoch 2 for item-respill and deduplicates ItemsByGroup.
			got, ok, err := idx.GetItem(e1.ItemIDHash, 2, nil)
			require.NoError(t, err)
			require.True(t, ok)
			assertColdEntryEqual(t, e2, got, 2, true)

			grpItems, err := idx.ItemsByGroup(makeTestGroupID(grp), 2, nil)
			require.NoError(t, err)
			require.Len(t, grpItems, 3)
			for _, gi := range grpItems {
				if gi.ItemIDHash == e1.ItemIDHash {
					assertColdEntryEqual(t, e2, gi, 2, false)
				}
			}

			// Crash 1: roll back to committed maxValid=1 with aborted=[2,2].
			aborted1 := []EpochRange{{From: 2, To: 2}}
			got, ok, err = idx.GetItem(e1.ItemIDHash, 1, aborted1)
			require.NoError(t, err)
			require.True(t, ok)
			assertColdEntryEqual(t, e1, got, 1, true)

			_, ok, err = idx.GetItem(eOnly2.ItemIDHash, 1, aborted1)
			require.NoError(t, err)
			require.False(t, ok)

			// Even with maxValid=2 and aborted=[2,2], epoch 2 stays invisible and epoch 1 wins.
			got, ok, err = idx.GetItem(e1.ItemIDHash, 2, aborted1)
			require.NoError(t, err)
			require.True(t, ok)
			assertColdEntryEqual(t, e1, got, 1, true)

			grpItems, err = idx.ItemsByGroup(makeTestGroupID(grp), 2, aborted1)
			require.NoError(t, err)
			require.Len(t, grpItems, 2)
			for _, gi := range grpItems {
				if gi.ItemIDHash == e1.ItemIDHash {
					assertColdEntryEqual(t, e1, gi, 1, false)
				}
			}

			// Epoch E+2 = 3: re-spill again after crash 1.
			e3 := makeTestColdEntry("item-respill", grp, 100, 3000, 10, 35, 3, 3, 7, coldqueue.BlockTypeFIFOSharedSlab, true, false)
			require.NoError(t, idx.PutBatch(3, []ColdIndexEntry{e3}))
			require.Equal(t, uint64(3), idx.MaxWrittenEpoch())

			// Live view at maxValid=3 with aborted=[2,2] sees epoch 3.
			got, ok, err = idx.GetItem(e1.ItemIDHash, 3, aborted1)
			require.NoError(t, err)
			require.True(t, ok)
			assertColdEntryEqual(t, e3, got, 3, true)

			// Crash 2 (double crash before committing epoch 3): aborted=[2,3].
			aborted2 := []EpochRange{{From: 2, To: 3}}
			got, ok, err = idx.GetItem(e1.ItemIDHash, 3, aborted2)
			require.NoError(t, err)
			require.True(t, ok)
			assertColdEntryEqual(t, e1, got, 1, true)

			grpItems, err = idx.ItemsByGroup(makeTestGroupID(grp), 3, aborted2)
			require.NoError(t, err)
			require.Len(t, grpItems, 2)
			for _, gi := range grpItems {
				if gi.ItemIDHash == e1.ItemIDHash {
					assertColdEntryEqual(t, e1, gi, 1, false)
				}
			}

			// Epoch E+3 = 4: third attempt succeeds and commits.
			e4 := makeTestColdEntry("item-respill", grp, 100, 4000, 10, 45, 4, 4, 2, coldqueue.BlockTypeFIFODedicated, true, false)
			require.NoError(t, idx.PutBatch(4, []ColdIndexEntry{e4}))
			require.NoError(t, idx.RecordCommittedEpoch(4))
			require.NoError(t, idx.Flush(context.Background()))

			got, ok, err = idx.GetItem(e1.ItemIDHash, 4, aborted2)
			require.NoError(t, err)
			require.True(t, ok)
			assertColdEntryEqual(t, e4, got, 4, true)

			// item-only-ep2 remains invisible forever under aborted=[2,3].
			_, ok, err = idx.GetItem(eOnly2.ItemIDHash, 4, aborted2)
			require.NoError(t, err)
			require.False(t, ok)
		})
	}
}

func TestColdIndex_DeferredDeleteKeys(t *testing.T) {
	sharedCache := pebble.NewCache(8 << 20)
	defer sharedCache.Unref()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			const grp = 77
			eA1 := makeTestColdEntry("item-A", grp, 1, 1000, 1, 1, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
			eB1 := makeTestColdEntry("item-B", grp, 1, 1001, 2, 2, 1, 1, 1, coldqueue.BlockTypeFIFODedicated, true, false)
			require.NoError(t, idx.PutBatch(1, []ColdIndexEntry{eA1, eB1}))

			eB2 := makeTestColdEntry("item-B", grp, 1, 2001, 2, 20, 2, 2, 1, coldqueue.BlockTypeFIFOSharedSlab, true, false)
			require.NoError(t, idx.PutBatch(2, []ColdIndexEntry{eB2}))

			eA3 := makeTestColdEntry("item-A", grp, 1, 3000, 1, 30, 3, 3, 2, coldqueue.BlockTypeWheelBucket, true, true)
			require.NoError(t, idx.PutBatch(3, []ColdIndexEntry{eA3}))

			eC4 := makeTestColdEntry("item-C", grp, 1, 4000, 4, 40, 4, 4, 0, coldqueue.BlockTypeFIFODedicated, true, false)
			require.NoError(t, idx.PutBatch(4, []ColdIndexEntry{eC4}))

			// Flush first so deletes span SSTables + memtable.
			require.NoError(t, idx.Flush(context.Background()))

			// No-op calls.
			require.NoError(t, idx.DeleteKeys(0, []ColdIndexDeleteKey{{ItemIDHash: eA1.ItemIDHash, GroupID: eA1.GroupID}}))
			require.NoError(t, idx.DeleteKeys(4, nil))

			// Deferred delete up to maxSpillEpoch=2 for A and B.
			require.NoError(t, idx.DeleteKeys(2, []ColdIndexDeleteKey{
				{ItemIDHash: eA1.ItemIDHash, GroupID: eA1.GroupID},
				{ItemIDHash: eB1.ItemIDHash, GroupID: eB1.GroupID},
			}))

			// A's epoch 1 is gone, but A's epoch 3 (> 2) is preserved.
			_, ok, err := idx.GetItem(eA1.ItemIDHash, 2, nil)
			require.NoError(t, err)
			require.False(t, ok)

			gotA, ok, err := idx.GetItem(eA1.ItemIDHash, 4, nil)
			require.NoError(t, err)
			require.True(t, ok)
			assertColdEntryEqual(t, eA3, gotA, 3, true)

			// B's epochs 1 and 2 are both gone.
			_, ok, err = idx.GetItem(eB1.ItemIDHash, 4, nil)
			require.NoError(t, err)
			require.False(t, ok)

			// C is untouched.
			gotC, ok, err := idx.GetItem(eC4.ItemIDHash, 4, nil)
			require.NoError(t, err)
			require.True(t, ok)
			assertColdEntryEqual(t, eC4, gotC, 4, true)

			// Group scan shows only A (epoch 3) and C (epoch 4).
			gItems, err := idx.ItemsByGroup(makeTestGroupID(grp), 4, nil)
			require.NoError(t, err)
			require.Len(t, gItems, 2)
			byHash := map[queue.ItemKey]ColdIndexEntry{}
			for _, gi := range gItems {
				byHash[gi.ItemIDHash] = gi
			}
			require.Contains(t, byHash, eA3.ItemIDHash)
			assertColdEntryEqual(t, eA3, byHash[eA3.ItemIDHash], 3, false)
			require.Contains(t, byHash, eC4.ItemIDHash)
			assertColdEntryEqual(t, eC4, byHash[eC4.ItemIDHash], 4, false)
			require.NotContains(t, byHash, eB1.ItemIDHash)
		})
	}
}

func transferSnapshotConcurrent(t *testing.T, src, dst ColdIndex, pinID uint64, files []ColdIndexSnapshotFile, extraZeroFile bool) {
	t.Helper()
	require.NoError(t, dst.WipeForInstall())

	var wg sync.WaitGroup
	errCh := make(chan error, len(files)+1)

	for _, sf := range files {
		sf := sf
		wg.Add(1)
		go func() {
			defer wg.Done()
			if sf.Size == 0 {
				// Deliberately skip WriteSnapshotChunk for 0-byte files (e.g.
				// Pebble empty NNNNNN.log and marker.* files) and only call
				// FinalizeSnapshotFile.
				if err := dst.FinalizeSnapshotFile(sf.Name, sf.Checksum); err != nil {
					errCh <- fmt.Errorf("finalize 0-byte %s: %w", sf.Name, err)
				}
				return
			}

			buf := make([]byte, 512) // small chunks to exercise multi-chunk offsets
			var off int64
			for off < sf.Size {
				n, rErr := src.ReadSnapshotChunkForPin(pinID, sf.Name, off, buf)
				if n > 0 {
					if wErr := dst.WriteSnapshotChunk(sf.Name, off, buf[:n]); wErr != nil {
						errCh <- fmt.Errorf("write %s@%d: %w", sf.Name, off, wErr)
						return
					}
					off += int64(n)
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
				if rErr != nil {
					errCh <- fmt.Errorf("read %s@%d: %w", sf.Name, off, rErr)
					return
				}
			}
			if off != sf.Size {
				errCh <- fmt.Errorf("short read for %s: got %d, want %d", sf.Name, off, sf.Size)
				return
			}
			if err := dst.FinalizeSnapshotFile(sf.Name, sf.Checksum); err != nil {
				errCh <- fmt.Errorf("finalize %s: %w", sf.Name, err)
			}
		}()
	}

	if extraZeroFile {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := dst.FinalizeSnapshotFile("marker.zero-test", 0); err != nil {
				errCh <- fmt.Errorf("finalize extra zero file: %w", err)
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	require.NoError(t, dst.CommitSnapshotInstall())
}

func TestColdIndex_SnapshotOverlappingPinsAndInstall(t *testing.T) {
	sharedCache := pebble.NewCache(8 << 20)
	defer sharedCache.Unref()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			src := b.open(t)
			dst1 := b.open(t)
			dst2 := b.open(t)

			// Seed epoch 1 entries on source.
			e1 := makeTestColdEntry("snap-1", 100, 1, 1000, 1, 1, 10, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
			e2 := makeTestColdEntry("snap-2", 100, 2, 2000, 2, 2, 11, 1, 1, coldqueue.BlockTypeFIFOSharedSlab, true, false)
			require.NoError(t, src.PutBatch(1, []ColdIndexEntry{e1, e2}))
			require.NoError(t, src.RecordCommittedEpoch(1))
			require.NoError(t, src.Flush(context.Background()))

			// Pin 1 captures epoch 1.
			pin1, files1, unpin1, err := src.PinSnapshotWithHandle()
			require.NoError(t, err)
			require.NotEmpty(t, files1)

			// Mutate source into epoch 2 while pin1 is still active.
			e1v2 := makeTestColdEntry("snap-1", 100, 1, 1500, 1, 20, 12, 2, 3, coldqueue.BlockTypeWheelBucket, true, true)
			e3 := makeTestColdEntry("snap-3", 200, 3, 3000, 3, 3, 13, 2, 0, coldqueue.BlockTypeFIFODedicated, true, false)
			require.NoError(t, src.PutBatch(2, []ColdIndexEntry{e1v2, e3}))
			require.NoError(t, src.DeleteKeys(1, []ColdIndexDeleteKey{{ItemIDHash: e2.ItemIDHash, GroupID: e2.GroupID}}))
			require.NoError(t, src.RecordCommittedEpoch(2))
			require.NoError(t, src.Flush(context.Background()))

			// Pin 2 captures epoch 2 while pin1 is STILL active (overlapping pins).
			pin2, files2, unpin2, err := src.PinSnapshotWithHandle()
			require.NoError(t, err)
			require.NotEqual(t, pin1, pin2)
			require.NotEmpty(t, files2)

			// For Pebble backends, assert at least one 0-byte file (log/marker) exists
			// in files1 so the 0-byte FinalizeSnapshotFile path is exercised natively.
			if b.name != "MemColdIndex" {
				hasZero := false
				for _, sf := range files1 {
					if sf.Size == 0 {
						hasZero = true
						break
					}
				}
				require.True(t, hasZero, "expected Pebble checkpoint to contain at least one 0-byte marker/log file")
			}

			// Transfer pin1 concurrently into dst1.
			transferSnapshotConcurrent(t, src, dst1, pin1, files1, b.name == "MemColdIndex")
			require.Equal(t, uint64(1), dst1.MaxWrittenEpoch())

			got1, ok, err := dst1.GetItem(e1.ItemIDHash, 2, nil)
			require.NoError(t, err)
			require.True(t, ok)
			assertColdEntryEqual(t, e1, got1, 1, true)

			got2, ok, err := dst1.GetItem(e2.ItemIDHash, 2, nil)
			require.NoError(t, err)
			require.True(t, ok)
			assertColdEntryEqual(t, e2, got2, 1, true)

			_, ok, err = dst1.GetItem(e3.ItemIDHash, 2, nil)
			require.NoError(t, err)
			require.False(t, ok)

			// Unpin pin1; reads on pin1 must now fail while pin2 stays readable.
			unpin1()
			unpin1() // idempotent
			buf := make([]byte, 16)
			_, err = src.ReadSnapshotChunkForPin(pin1, files1[0].Name, 0, buf)
			require.Error(t, err)

			// Exercise AbortSnapshotInstall on dst2 before performing a clean install of pin2.
			require.NoError(t, dst2.WipeForInstall())
			require.NoError(t, dst2.WriteSnapshotChunk("partial.tmp", 0, []byte("incomplete")))
			require.NoError(t, dst2.AbortSnapshotInstall())
			require.ErrorIs(t, dst2.CommitSnapshotInstall(), ErrColdIndexInstallNotActive)
			require.ErrorIs(t, dst2.WriteSnapshotChunk("partial.tmp", 0, []byte("x")), ErrColdIndexInstallNotActive)
			require.ErrorIs(t, dst2.FinalizeSnapshotFile("partial.tmp", 0), ErrColdIndexInstallNotActive)

			// Now cleanly install pin2 into dst2 concurrently.
			transferSnapshotConcurrent(t, src, dst2, pin2, files2, false)
			require.Equal(t, uint64(2), dst2.MaxWrittenEpoch())

			got1v2, ok, err := dst2.GetItem(e1.ItemIDHash, 2, nil)
			require.NoError(t, err)
			require.True(t, ok)
			assertColdEntryEqual(t, e1v2, got1v2, 2, true)

			// e2 was deleted in epoch 2 before pin2.
			_, ok, err = dst2.GetItem(e2.ItemIDHash, 2, nil)
			require.NoError(t, err)
			require.False(t, ok)

			got3, ok, err := dst2.GetItem(e3.ItemIDHash, 2, nil)
			require.NoError(t, err)
			require.True(t, ok)
			assertColdEntryEqual(t, e3, got3, 2, true)

			g100, err := dst2.ItemsByGroup(makeTestGroupID(100), 2, nil)
			require.NoError(t, err)
			require.Len(t, g100, 1)
			assertColdEntryEqual(t, e1v2, g100[0], 2, false)

			unpin2()
			_, err = src.ReadSnapshotChunkForPin(pin2, files2[0].Name, 0, buf)
			require.Error(t, err)
		})
	}
}

func TestColdIndex_PebbleReopenAndLeftoverCkptCleanup(t *testing.T) {
	baseDir := t.TempDir()
	dbDir := filepath.Join(baseDir, "coldidx")

	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dbDir})
	require.NoError(t, err)

	e1 := makeTestColdEntry("persist-1", 5, 99, 5000, 50, 51, 7, 8, 9, coldqueue.BlockTypeFIFODedicated, true, false)
	require.NoError(t, idx.PutBatch(3, []ColdIndexEntry{e1}))
	require.NoError(t, idx.RecordCommittedEpoch(3))
	require.NoError(t, idx.Flush(context.Background()))
	require.NoError(t, idx.Close())

	// Create leftover checkpoint and install directories as if crashes occurred mid-snapshot/install.
	leftover := dbDir + ".ckpt-999"
	require.NoError(t, os.MkdirAll(leftover, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(leftover, "stale"), []byte("x"), 0o644))
	leftoverInstall := dbDir + ".install"
	require.NoError(t, os.MkdirAll(leftoverInstall, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(leftoverInstall, "partial"), []byte("y"), 0o644))

	reopened, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dbDir})
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()

	_, statErr := os.Stat(leftover)
	require.ErrorIs(t, statErr, os.ErrNotExist, "OpenPebbleColdIndex must remove leftover .ckpt-* dirs")
	_, installStatErr := os.Stat(leftoverInstall)
	require.ErrorIs(t, installStatErr, os.ErrNotExist, "OpenPebbleColdIndex must remove leftover .install dir")
	require.Equal(t, uint64(3), reopened.MaxWrittenEpoch())

	got, ok, err := reopened.GetItem(e1.ItemIDHash, 3, nil)
	require.NoError(t, err)
	require.True(t, ok)
	assertColdEntryEqual(t, e1, got, 3, true)

	g5, err := reopened.ItemsByGroup(e1.GroupID, 3, nil)
	require.NoError(t, err)
	require.Len(t, g5, 1)
	assertColdEntryEqual(t, e1, g5[0], 3, false)
}

func TestColdIndex_PebbleComparerInvariants(t *testing.T) {
	cmp := coldIndexComparer

	var itemZero, itemFF [coldIdxItemKeyLen]byte
	encodeColdIdxItemKey(&itemZero, queue.ItemKey{}, 1)
	var allFFKey queue.ItemKey
	for i := range allFFKey {
		allFFKey[i] = 0xff
	}
	encodeColdIdxItemKey(&itemFF, allFFKey, 1)

	var grpFF [coldIdxGroupKeyLen]byte
	var allFFGroup [16]byte
	for i := range allFFGroup {
		allFFGroup[i] = 0xff
	}
	encodeColdIdxGroupKey(&grpFF, allFFGroup, allFFKey, 1)

	var hashFF [coldIdxHashKeyLen]byte
	var allFFHash coldqueue.PointerHash
	for i := range allFFHash {
		allFFHash[i] = 0xff
	}
	encodeColdIdxHashKey(&hashFF, allFFHash, 1)

	var ptrFF [coldIdxPtrKeyLen]byte
	encodeColdIdxPtrKey(&ptrFF, allFFGroup, allFFHash, 1)

	var queueFF [coldIdxQueueKeyLen]byte
	encodeColdIdxQueueKey(&queueFF, allFFHash, coldqueue.LaneNormal, math.MaxInt64, allFFKey, 1)

	var readyPtrFF [coldIdxReadyPtrKeyLen]byte
	encodeColdIdxReadyPtrKey(&readyPtrFF, allFFGroup, math.MaxInt64, allFFHash, 1)

	var readyScopeFF [coldIdxReadyScopeKeyLen]byte
	encodeColdIdxReadyScopeKey(&readyScopeFF, math.MaxInt64, allFFGroup, 1)

	require.Equal(t, 17, cmp.Split(itemZero[:]))
	require.Equal(t, 17, cmp.Split(itemFF[:]))
	require.Equal(t, 17, cmp.Split(grpFF[:]))
	require.Equal(t, 17, cmp.Split(hashFF[:]))
	require.Equal(t, 17, cmp.Split(ptrFF[:]))
	require.Equal(t, 17, cmp.Split(queueFF[:]))
	require.Equal(t, 17, cmp.Split(readyPtrFF[:]))
	require.Equal(t, len(readyScopeFF), cmp.Split(readyScopeFF[:]))
	require.Equal(t, 1, cmp.Split(coldIdxMetaKey))

	// Check ImmediateSuccessor invariants on prefix keys and unprefixed keys.
	prefixes := [][]byte{
		itemZero[:17],
		itemFF[:17],
		grpFF[:17],
		hashFF[:17],
		ptrFF[:17],
		queueFF[:17],
		readyPtrFF[:17],
		readyScopeFF[:],
		coldIdxMetaKey,
		{coldIdxPrefixItem, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
	}
	for _, p := range prefixes {
		require.Equal(t, len(p), cmp.Split(p), "input must be a prefix key")
		succ := cmp.ImmediateSuccessor(nil, p)
		require.Equal(t, len(succ), cmp.Split(succ), "ImmediateSuccessor must return a prefix key")
		require.Less(t, cmp.Compare(p, succ), 0, "ImmediateSuccessor must be strictly greater than prefix")
	}

	// Verify a full key with prefix p sorts strictly before ImmediateSuccessor(p).
	require.Less(t, cmp.Compare(itemFF[:], cmp.ImmediateSuccessor(nil, itemFF[:17])), 0)
	require.Less(t, cmp.Compare(grpFF[:], cmp.ImmediateSuccessor(nil, grpFF[:17])), 0)
	require.Less(t, cmp.Compare(hashFF[:], cmp.ImmediateSuccessor(nil, hashFF[:17])), 0)
	require.Less(t, cmp.Compare(ptrFF[:], cmp.ImmediateSuccessor(nil, ptrFF[:17])), 0)
	require.Less(t, cmp.Compare(queueFF[:], cmp.ImmediateSuccessor(nil, queueFF[:17])), 0)
	require.Less(t, cmp.Compare(readyPtrFF[:], cmp.ImmediateSuccessor(nil, readyPtrFF[:17])), 0)
}

func TestColdIndex_ConcurrentReadsAndWrites(t *testing.T) {
	sharedCache := pebble.NewCache(8 << 20)
	defer sharedCache.Unref()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			const numItems = 64
			entries := make([]ColdIndexEntry, numItems)
			for i := range numItems {
				entries[i] = makeTestColdEntry(fmt.Sprintf("conc-%d", i), uint64(i%4), uint64(i), int64(1000+i), uint64(i+1), uint64(i+1), uint32(i+1), 1, uint16(i), coldqueue.BlockTypeFIFOSharedSlab, true, i%2 == 0)
			}
			require.NoError(t, idx.PutBatch(1, entries))
			require.NoError(t, idx.Flush(context.Background()))

			var wg sync.WaitGroup
			for r := range 4 {
				r := r
				wg.Add(1)
				go func() {
					defer wg.Done()
					for iter := range 20 {
						e := entries[(r*7+iter)%numItems]
						got, ok, err := idx.GetItem(e.ItemIDHash, math.MaxUint64, nil)
						require.NoError(t, err)
						require.True(t, ok)
						require.Equal(t, e.ItemIDHash, got.ItemIDHash)

						gItems, err := idx.ItemsByGroup(e.GroupID, math.MaxUint64, nil)
						require.NoError(t, err)
						require.NotEmpty(t, gItems)
					}
				}()
			}

			wg.Add(1)
			go func() {
				defer wg.Done()
				for ep := uint64(2); ep <= 6; ep++ {
					updated := entries[int(ep)%numItems]
					updated.MutLSN = ep * 100
					require.NoError(t, idx.PutBatch(ep, []ColdIndexEntry{updated}))
					require.NoError(t, idx.Flush(context.Background()))
				}
			}()

			wg.Wait()
			require.Equal(t, uint64(6), idx.MaxWrittenEpoch())
		})
	}
}

func TestColdIndex_LockrankOrdering(t *testing.T) {
	var coldGate lockrank.Mutex[lockrank.QueueColdGate]
	var commitMu lockrank.Mutex[lockrank.QueueCommit]
	var stripeMu lockrank.Mutex[lockrank.QueueStripe]
	var trackerMu lockrank.Mutex[lockrank.QueueTracker]
	var ptrRegMu lockrank.RWMutex[lockrank.QueuePtrRegistry]
	var tombLeafMu lockrank.RWMutex[lockrank.QueueTombLeaf]

	idx := NewMemColdIndex()
	defer func() { _ = idx.Close() }()

	e := makeTestColdEntry("lr-1", 1, 1, 1000, 1, 1, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)

	// QueueColdGate -> QueueColdIndex
	coldGate.Lock()
	require.NoError(t, idx.PutBatch(1, []ColdIndexEntry{e}))
	coldGate.Unlock()

	// QueueCommit -> QueueStripe -> QueueColdIndex
	commitMu.Lock()
	stripeMu.Lock()
	_, ok, err := idx.GetItem(e.ItemIDHash, 1, nil)
	require.NoError(t, err)
	require.True(t, ok)
	stripeMu.Unlock()
	commitMu.Unlock()

	// QueueTracker -> QueueColdIndex
	trackerMu.Lock()
	items, err := idx.ItemsByGroup(e.GroupID, 1, nil)
	require.NoError(t, err)
	require.Len(t, items, 1)
	trackerMu.Unlock()

	// Strict leaf ranks below QueueColdIndex: QueuePtrRegistry -> QueueTombLeaf.
	coldGate.Lock()
	ptrRegMu.RLock()
	tombLeafMu.RLock()
	tombLeafMu.RUnlock()
	ptrRegMu.RUnlock()
	coldGate.Unlock()
}

func TestColdIndex_MarkDeletedBatchDuplicateMaxMutLSN(t *testing.T) {
	sharedCache := pebble.NewCache(8 << 20)
	defer sharedCache.Unref()

	const grpNum = 88
	grp := makeTestGroupID(grpNum)

	eX := makeTestColdEntry("dup-X", grpNum, 1, 1000, 1, 20, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
	eY := makeTestColdEntry("dup-Y", grpNum, 1, 1100, 2, 100, 1, 1, 1, coldqueue.BlockTypeFIFODedicated, true, false)
	eY2 := makeTestColdEntry("dup-Y2", grpNum, 1, 1150, 3, 100, 1, 1, 2, coldqueue.BlockTypeFIFODedicated, true, false)
	eZ := makeTestColdEntry("dup-Z", grpNum, 1, 1200, 4, 25, 1, 1, 3, coldqueue.BlockTypeFIFODedicated, true, false)

	verify := func(t *testing.T, idx ColdIndex) {
		t.Helper()
		_, ok, err := idx.GetItem(eX.ItemIDHash, 2, nil)
		require.NoError(t, err)
		require.False(t, ok, "X (MutLSN=20) must remain masked when {X,20} precedes {X,10} in one MarkDeleted batch")

		_, ok, err = idx.GetItem(eY.ItemIDHash, 2, nil)
		require.NoError(t, err)
		require.False(t, ok, "Y (MutLSN=100) must remain masked when {Y,0} precedes {Y,5} in one MarkDeleted batch")

		_, ok, err = idx.GetItem(eY2.ItemIDHash, 2, nil)
		require.NoError(t, err)
		require.False(t, ok, "Y2 (MutLSN=100) must remain masked when {Y2,5} precedes {Y2,0} in one MarkDeleted batch")

		gotZ, ok, err := idx.GetItem(eZ.ItemIDHash, 2, nil)
		require.NoError(t, err)
		require.True(t, ok, "Z (MutLSN=25) must remain visible when merged MaxMutLSN is 20")
		assertColdEntryEqual(t, eZ, gotZ, 1, true)

		gItems, err := idx.ItemsByGroup(grp, 2, nil)
		require.NoError(t, err)
		require.Len(t, gItems, 1)
		assertColdEntryEqual(t, eZ, gItems[0], 1, false)
	}

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			var diskDir string
			var idx ColdIndex
			if b.name == "PebbleDisk" {
				diskDir = filepath.Join(t.TempDir(), "coldidx")
				var err error
				idx, err = OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: diskDir})
				require.NoError(t, err)
				defer func() {
					if idx != nil {
						_ = idx.Close()
					}
				}()
			} else {
				idx = b.open(t)
			}

			require.NoError(t, idx.PutBatch(1, []ColdIndexEntry{eX, eY, eY2, eZ}))
			require.NoError(t, idx.Flush(context.Background()))

			// Single MarkDeleted batch containing duplicate keys where narrower
			// bounds follow broader bounds (and delete-all 0 both before & after).
			require.NoError(t, idx.MarkDeleted(2, []ColdIndexDeleteKey{
				{ItemIDHash: eX.ItemIDHash, GroupID: grp, MaxMutLSN: 20},
				{ItemIDHash: eX.ItemIDHash, GroupID: grp, MaxMutLSN: 10},
				{ItemIDHash: eY.ItemIDHash, GroupID: grp, MaxMutLSN: 0},
				{ItemIDHash: eY.ItemIDHash, GroupID: grp, MaxMutLSN: 5},
				{ItemIDHash: eY2.ItemIDHash, GroupID: grp, MaxMutLSN: 5},
				{ItemIDHash: eY2.ItemIDHash, GroupID: grp, MaxMutLSN: 0},
				{ItemIDHash: eZ.ItemIDHash, GroupID: grp, MaxMutLSN: 20},
				{ItemIDHash: eZ.ItemIDHash, GroupID: grp, MaxMutLSN: 10},
			}))

			verify(t, idx)
			require.NoError(t, idx.Flush(context.Background()))
			verify(t, idx)

			if diskDir != "" {
				require.NoError(t, idx.Close())
				idx = nil
				reopened, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: diskDir})
				require.NoError(t, err)
				defer func() { _ = reopened.Close() }()
				verify(t, reopened)
			}
		})
	}
}

func TestPebbleColdIndex_FlushSurfacesBackgroundAndCompactionErrors(t *testing.T) {
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir: "/coldidx-bgerr",
		FS:  vfs.NewMem(),
	})
	require.NoError(t, err)
	defer func() { _ = idx.Close() }()

	e1 := makeTestColdEntry("bg-1", 1, 1, 1000, 1, 1, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
	require.NoError(t, idx.PutBatch(1, []ColdIndexEntry{e1}))
	require.NoError(t, idx.Flush(context.Background()))
	// two L0 files start a background compaction.  its success clears
	// lastCompactionErr, so move the first file out of L0.
	require.NoError(t, idx.db.Compact(context.Background(), []byte{0}, bytes.Repeat([]byte{0xff}, 64), false))

	// 1. When writeSeq == flushedSeq, Flush MUST surface an active lastBgErr.
	bgErr := errors.New("injected background error")
	idx.lastBgErr.Store(&bgErr)
	require.ErrorIs(t, idx.Flush(context.Background()), bgErr)

	// 2. When a compaction error is active, a later successful flush MUST NOT
	//    clobber lastCompactionErr and Flush MUST still return it.
	idx.lastBgErr.Store(nil)
	compErr := errors.New("injected compaction error")
	idx.lastCompactionErr.Store(&compErr)
	require.ErrorIs(t, idx.Flush(context.Background()), compErr)

	e2 := makeTestColdEntry("bg-2", 1, 2, 2000, 2, 2, 2, 2, 0, coldqueue.BlockTypeFIFODedicated, true, false)
	require.NoError(t, idx.PutBatch(2, []ColdIndexEntry{e2}))
	require.ErrorIs(t, idx.Flush(context.Background()), compErr)
	require.ErrorIs(t, idx.BackgroundError(), compErr)

	// Once compaction error clears, Flush succeeds cleanly.
	idx.lastCompactionErr.Store(nil)
	require.NoError(t, idx.Flush(context.Background()))
	require.NoError(t, idx.BackgroundError())
}

func TestPebbleColdIndex_ConcurrentPinCloseAndInstallIO(t *testing.T) {
	t.Run("ReadSnapshotChunkForPin_vs_Close", func(t *testing.T) {
		for iter := range 10 {
			baseDir := t.TempDir()
			dbDir := filepath.Join(baseDir, fmt.Sprintf("coldidx-%d", iter))
			idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dbDir})
			require.NoError(t, err)

			entries := make([]ColdIndexEntry, 32)
			for i := range entries {
				entries[i] = makeTestColdEntry(fmt.Sprintf("pin-close-%d-%d", iter, i), uint64(i%4), uint64(i), int64(1000+i), uint64(i+1), uint64(i+1), uint32(i+1), 1, uint16(i), coldqueue.BlockTypeFIFODedicated, true, false)
			}
			require.NoError(t, idx.PutBatch(1, entries))
			require.NoError(t, idx.Flush(context.Background()))

			pinID, files, unpin, err := idx.PinSnapshotWithHandle()
			require.NoError(t, err)
			require.NotEmpty(t, files)

			var target ColdIndexSnapshotFile
			for _, sf := range files {
				if sf.Size > 0 {
					target = sf
					break
				}
			}
			require.NotEmpty(t, target.Name)

			start := make(chan struct{})
			var wg sync.WaitGroup
			for range 6 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					buf := make([]byte, 256)
					<-start
					for range 40 {
						_, rErr := idx.ReadSnapshotChunkForPin(pinID, target.Name, 0, buf)
						if rErr != nil && !errors.Is(rErr, io.EOF) {
							// Expected once Close or unpin invalidates the pin.
							return
						}
					}
				}()
			}

			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_ = idx.Close()
			}()

			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				unpin()
			}()

			close(start)
			wg.Wait()

			// After Close returns, zero leftover .ckpt-* directories may remain.
			entriesOnDisk, err := os.ReadDir(baseDir)
			require.NoError(t, err)
			for _, de := range entriesOnDisk {
				require.NotContains(t, de.Name(), ".ckpt-", "leftover checkpoint dir after Close: %s", de.Name())
			}
		}
	})

	t.Run("WriteSnapshotChunk_vs_AbortSnapshotInstall", func(t *testing.T) {
		for iter := range 10 {
			baseDir := t.TempDir()
			dbDir := filepath.Join(baseDir, fmt.Sprintf("coldidx-install-%d", iter))
			idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dbDir})
			require.NoError(t, err)

			require.NoError(t, idx.WipeForInstall())

			start := make(chan struct{})
			var wg sync.WaitGroup
			errCh := make(chan error, 16)
			payload := bytes.Repeat([]byte("chunk-data-"), 64)
			fullFileCRC := crc32.Checksum(bytes.Repeat(payload, 8), crc32.MakeTable(crc32.Castagnoli))

			for w := range 6 {
				w := w
				wg.Add(1)
				go func() {
					defer wg.Done()
					name := fmt.Sprintf("file-%d.sst", w)
					<-start
					for off := int64(0); off < int64(len(payload)*8); off += int64(len(payload)) {
						if wErr := idx.WriteSnapshotChunk(name, off, payload); wErr != nil {
							if !errors.Is(wErr, ErrColdIndexInstallNotActive) && !errors.Is(wErr, ErrColdIndexClosed) {
								errCh <- fmt.Errorf("unexpected WriteSnapshotChunk error: %w", wErr)
							}
							return
						}
					}
					if fErr := idx.FinalizeSnapshotFile(name, fullFileCRC); fErr != nil {
						if !errors.Is(fErr, ErrColdIndexInstallNotActive) && !errors.Is(fErr, ErrColdIndexClosed) {
							errCh <- fmt.Errorf("unexpected FinalizeSnapshotFile error: %w", fErr)
						}
					}
				}()
			}

			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if aErr := idx.AbortSnapshotInstall(); aErr != nil {
					errCh <- fmt.Errorf("AbortSnapshotInstall: %w", aErr)
				}
			}()

			close(start)
			wg.Wait()
			close(errCh)
			for e := range errCh {
				require.NoError(t, e)
			}

			_, statErr := os.Stat(dbDir + ".install")
			require.ErrorIs(t, statErr, os.ErrNotExist, "staging dir must be removed after AbortSnapshotInstall")
			require.NoError(t, idx.Close())
		}
	})
}

func TestColdIndex_ScrubRelocatedHints(t *testing.T) {
	cache := pebble.NewCache(4 << 20)
	defer cache.Unref()
	for _, b := range coldIndexBackends(cache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)
			entry := makeTestColdEntry("relocated", 1, 2, 1000, 10, 11, 7, 1, 1, coldqueue.BlockTypeWheelBucket, true, true)
			write := func(epoch, mut uint64) {
				t.Helper()
				e := entry
				e.ColdLoc.BlockEpoch = epoch
				e.MutLSN = mut
				require.NoError(t, idx.WriteSpillBatch(epoch, ColdSpillBatch{Items: []ColdIndexEntry{e}}))
			}
			check := func(src ColdIndex, at, epoch, mut uint64) {
				t.Helper()
				want := entry
				want.ColdLoc.BlockEpoch = epoch
				want.MutLSN = mut
				got, ok, err := src.GetItem(entry.ItemIDHash, at, nil)
				require.NoError(t, err)
				require.True(t, ok)
				assertColdEntryEqual(t, want, got, epoch, true)
				group, err := src.ItemsByGroup(entry.GroupID, at, nil)
				require.NoError(t, err)
				require.Len(t, group, 1)
				assertColdEntryEqual(t, want, group[0], epoch, false)
			}
			scrub := func(cut uint64, aborted []EpochRange, wantDeleted int) {
				t.Helper()
				var cursor ColdIndexScrubCursor
				var deleted int
				for steps := 0; ; steps++ {
					require.Less(t, steps, 32)
					st, err := idx.ScrubStep(t.Context(), &cursor, 1, cut, aborted, nil)
					require.NoError(t, err)
					deleted += st.Deleted
					if st.Done {
						break
					}
				}
				require.Equal(t, wantDeleted, deleted)
			}

			// neither the aborted move nor a move above the checkpoint
			// can replace the location that recovery needs at epoch 2.
			write(1, 20)
			write(2, 11)
			write(3, 11)
			write(4, 11)
			scrub(3, []EpochRange{{From: 3, To: 3}}, 2)
			check(idx, 3, 2, 11)
			check(idx, 4, 4, 11)
			pinID, files, unpin, err := idx.PinSnapshotWithHandle()
			require.NoError(t, err)
			defer unpin()
			write(5, 11)
			write(6, 11)
			scrub(5, nil, 4)
			check(idx, 4, 1, 20)
			check(idx, 5, 5, 11)
			check(idx, 6, 6, 11)
			scrub(5, nil, 0)
			snapshot := b.open(t)
			transferColdIdxSnapshot(t, idx, pinID, files, snapshot)
			check(snapshot, 2, 2, 11)
			check(snapshot, 4, 4, 11)

			// a finite marker exposes the earlier mutation with a larger LSN.
			require.NoError(t, idx.MarkDeleted(7, []ColdIndexDeleteKey{{
				ItemIDHash: entry.ItemIDHash, GroupID: entry.GroupID, MaxMutLSN: 11,
			}}))
			check(idx, 7, 1, 20)
			scrub(7, nil, 6)
			check(idx, 7, 1, 20)
		})
	}
}

func TestColdIndex_ScrubStepDeletesDeadAbortedAndMarkers(t *testing.T) {
	sharedCache := pebble.NewCache(8 << 20)
	defer sharedCache.Unref()

	type rawKeySet struct {
		items  map[queue.ItemKey][]uint64
		groups map[coldIdxGroupItemKey][]uint64
	}
	scanRawKeys := func(t *testing.T, idx ColdIndex) rawKeySet {
		t.Helper()
		res := rawKeySet{
			items:  make(map[queue.ItemKey][]uint64),
			groups: make(map[coldIdxGroupItemKey][]uint64),
		}
		switch ci := idx.(type) {
		case *MemColdIndex:
			ci.mu.Lock()
			defer ci.mu.Unlock()
			for ik, byEp := range ci.items {
				for ep := range byEp {
					res.items[ik] = append(res.items[ik], ep)
				}
			}
			for gid, gItems := range ci.groups {
				for ik, byEp := range gItems {
					gk := coldIdxGroupItemKey{GroupID: gid, ItemIDHash: ik}
					for ep := range byEp {
						res.groups[gk] = append(res.groups[gk], ep)
					}
				}
			}
		case *PebbleColdIndex:
			ci.mu.RLock()
			defer ci.mu.RUnlock()
			it, err := ci.db.NewIter(nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, it.Close()) }()
			for ok := it.First(); ok; ok = it.Next() {
				pk := it.Key()
				switch pk[0] {
				case coldIdxPrefixItem:
					require.Len(t, pk, coldIdxItemKeyLen)
					var ik queue.ItemKey
					copy(ik[:], pk[1:17])
					ep := ^uint64(uint64(pk[17])<<56 | uint64(pk[18])<<48 | uint64(pk[19])<<40 | uint64(pk[20])<<32 |
						uint64(pk[21])<<24 | uint64(pk[22])<<16 | uint64(pk[23])<<8 | uint64(pk[24]))
					res.items[ik] = append(res.items[ik], ep)
				case coldIdxPrefixGroup:
					require.Len(t, pk, coldIdxGroupKeyLen)
					var gid [16]byte
					var ik queue.ItemKey
					copy(gid[:], pk[1:17])
					copy(ik[:], pk[17:33])
					ep := ^uint64(uint64(pk[33])<<56 | uint64(pk[34])<<48 | uint64(pk[35])<<40 | uint64(pk[36])<<32 |
						uint64(pk[37])<<24 | uint64(pk[38])<<16 | uint64(pk[39])<<8 | uint64(pk[40]))
					gk := coldIdxGroupItemKey{GroupID: gid, ItemIDHash: ik}
					res.groups[gk] = append(res.groups[gk], ep)
				}
			}
			require.NoError(t, it.Error())
		default:
			t.Fatalf("unexpected ColdIndex type %T", idx)
		}
		return res
	}

	const maxEpoch uint64 = 6
	aborted := []EpochRange{{From: 2, To: 3}}

	populate := func(t *testing.T, idx ColdIndex) (
		liveEntry, deadPredEntry, markedAllEntry, markedPartialEntry, abortedMarkerEntry, futureMarkerEntry ColdIndexEntry,
	) {
		t.Helper()
		liveEntry = makeTestColdEntry("scrub-live", 1, 100, 1000, 10, 10, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
		deadPredEntry = makeTestColdEntry("scrub-dead-pred", 1, 200, 1100, 11, 11, 1, 1, 1, coldqueue.BlockTypeFIFODedicated, true, false)
		markedAllEntry = makeTestColdEntry("scrub-marked-all", 2, 100, 1200, 12, 12, 1, 1, 2, coldqueue.BlockTypeFIFODedicated, true, false)
		markedPartialEntry = makeTestColdEntry("scrub-marked-partial", 2, 100, 1300, 13, 13, 1, 1, 3, coldqueue.BlockTypeFIFODedicated, true, false)
		abortedMarkerEntry = makeTestColdEntry("scrub-aborted-marker", 3, 100, 1400, 14, 14, 1, 1, 4, coldqueue.BlockTypeFIFODedicated, true, false)
		futureMarkerEntry = makeTestColdEntry("scrub-future-marker", 3, 100, 1500, 15, 15, 1, 1, 5, coldqueue.BlockTypeFIFODedicated, true, false)

		// Epoch 1: baseline live entries for all 6 items.
		require.NoError(t, idx.PutBatch(1, []ColdIndexEntry{
			liveEntry, deadPredEntry, markedAllEntry, markedPartialEntry, abortedMarkerEntry, futureMarkerEntry,
		}))
		// Epoch 2 (aborted): stale version of markedAllEntry.
		eMarkAllEp2 := markedAllEntry
		eMarkAllEp2.MutLSN = 20
		require.NoError(t, idx.PutBatch(2, []ColdIndexEntry{eMarkAllEp2}))
		// Epoch 3 (aborted): stale version of liveEntry + aborted delete marker on abortedMarkerEntry.
		eLiveEp3 := liveEntry
		eLiveEp3.MutLSN = 21
		require.NoError(t, idx.PutBatch(3, []ColdIndexEntry{eLiveEp3}))
		require.NoError(t, idx.MarkDeleted(3, []ColdIndexDeleteKey{
			{ItemIDHash: abortedMarkerEntry.ItemIDHash, GroupID: abortedMarkerEntry.GroupID, MaxMutLSN: 0},
		}))
		// Epoch 4: newer versions for deadPred, markedAll, and markedPartial (MutLSN=50 > partial marker 25).
		eDeadEp4 := deadPredEntry
		eDeadEp4.MutLSN = 30
		eMarkAllEp4 := markedAllEntry
		eMarkAllEp4.MutLSN = 31
		eMarkPartialEp4 := markedPartialEntry
		eMarkPartialEp4.MutLSN = 50
		require.NoError(t, idx.PutBatch(4, []ColdIndexEntry{eDeadEp4, eMarkAllEp4, eMarkPartialEp4}))
		// Epoch 5: committed live update for liveEntry + committed delete markers for markedAll (delete-all) and markedPartial (MaxMutLSN=25).
		eLiveEp5 := liveEntry
		eLiveEp5.MutLSN = 40
		require.NoError(t, idx.PutBatch(5, []ColdIndexEntry{eLiveEp5}))
		require.NoError(t, idx.MarkDeleted(5, []ColdIndexDeleteKey{
			{ItemIDHash: markedAllEntry.ItemIDHash, GroupID: markedAllEntry.GroupID, MaxMutLSN: 0},
			{ItemIDHash: markedPartialEntry.ItemIDHash, GroupID: markedPartialEntry.GroupID, MaxMutLSN: 25},
		}))
		// Epochs 7 & 8 (> maxEpoch=6): MUST NOT be deleted even if isDead==true or marked!
		eMarkAllEp7 := markedAllEntry
		eMarkAllEp7.MutLSN = 70
		require.NoError(t, idx.PutBatch(7, []ColdIndexEntry{eMarkAllEp7}))
		eDeadEp8 := deadPredEntry
		eDeadEp8.MutLSN = 80
		require.NoError(t, idx.PutBatch(8, []ColdIndexEntry{eDeadEp8}))
		require.NoError(t, idx.MarkDeleted(8, []ColdIndexDeleteKey{
			{ItemIDHash: futureMarkerEntry.ItemIDHash, GroupID: futureMarkerEntry.GroupID, MaxMutLSN: 0},
		}))
		require.NoError(t, idx.Flush(context.Background()))
		return liveEntry, deadPredEntry, markedAllEntry, markedPartialEntry, abortedMarkerEntry, futureMarkerEntry
	}

	verifyScrubbed := func(
		t *testing.T,
		idx ColdIndex,
		liveEntry, deadPredEntry, markedAllEntry, markedPartialEntry, abortedMarkerEntry, futureMarkerEntry ColdIndexEntry,
	) {
		t.Helper()
		raw := scanRawKeys(t, idx)
		checkItemAndGroup := func(name string, e ColdIndexEntry, wantEpochs []uint64) {
			t.Helper()
			require.ElementsMatch(t, wantEpochs, raw.items[e.ItemIDHash], "%s: 'i' epochs mismatch", name)
			gk := coldIdxGroupItemKey{GroupID: e.GroupID, ItemIDHash: e.ItemIDHash}
			require.ElementsMatch(t, wantEpochs, raw.groups[gk], "%s: 'g' epochs mismatch", name)
		}
		// liveEntry: aborted ep=3 deleted; ep=1 and ep=5 survive.
		checkItemAndGroup("live", liveEntry, []uint64{5, 1})
		// deadPredEntry: ep=1 & ep=4 deleted by isDead; ep=8 (> maxEpoch) survives!
		checkItemAndGroup("deadPred", deadPredEntry, []uint64{8})
		// markedAllEntry: committed marker ep=5 + masked ep=4 + aborted ep=2 + masked ep=1 all deleted; ep=7 (> maxEpoch) survives!
		checkItemAndGroup("markedAll", markedAllEntry, []uint64{7})
		// markedPartialEntry: committed marker ep=5 (MaxMutLSN=25) + masked ep=1 (MutLSN=13) deleted; ep=4 (MutLSN=50) survives!
		checkItemAndGroup("markedPartial", markedPartialEntry, []uint64{4})
		// abortedMarkerEntry: aborted marker ep=3 deleted; ep=1 survives!
		checkItemAndGroup("abortedMarker", abortedMarkerEntry, []uint64{1})
		// futureMarkerEntry: uncommitted marker ep=8 (> maxEpoch) and ep=1 both survive!
		checkItemAndGroup("futureMarker", futureMarkerEntry, []uint64{8, 1})

		// Verify logical reads still see the exact expected view under maxEpoch=6 (with aborted already cleared!).
		gotLive, ok, err := idx.GetItem(liveEntry.ItemIDHash, maxEpoch, nil)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(5), gotLive.SpillEpoch)
		require.Equal(t, uint64(40), gotLive.MutLSN)

		_, ok, err = idx.GetItem(deadPredEntry.ItemIDHash, maxEpoch, nil)
		require.NoError(t, err)
		require.False(t, ok)

		_, ok, err = idx.GetItem(markedAllEntry.ItemIDHash, maxEpoch, nil)
		require.NoError(t, err)
		require.False(t, ok)

		gotPartial, ok, err := idx.GetItem(markedPartialEntry.ItemIDHash, maxEpoch, nil)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(4), gotPartial.SpillEpoch)
		require.Equal(t, uint64(50), gotPartial.MutLSN)

		gotAbortedMarker, ok, err := idx.GetItem(abortedMarkerEntry.ItemIDHash, maxEpoch, nil)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(1), gotAbortedMarker.SpillEpoch)

		gotFuture, ok, err := idx.GetItem(futureMarkerEntry.ItemIDHash, maxEpoch, nil)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(1), gotFuture.SpillEpoch)

		// Under epoch 8, ep=7 (markedAll) and ep=8 (deadPred) are still visible,
		// and ep=8 delete marker still hides futureMarkerEntry.
		gotMarkAll7, ok, err := idx.GetItem(markedAllEntry.ItemIDHash, 8, nil)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(7), gotMarkAll7.SpillEpoch)

		_, ok, err = idx.GetItem(futureMarkerEntry.ItemIDHash, 8, nil)
		require.NoError(t, err)
		require.False(t, ok)
	}

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)
			liveE, deadE, markAllE, markPartE, abortMarkE, futMarkE := populate(t, idx)

			// Validation & cancellation checks.
			_, err := idx.ScrubStep(context.Background(), nil, 4, maxEpoch, aborted, nil)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)

			canceledCtx, cancel := context.WithCancel(context.Background())
			cancel()
			var cancelCur ColdIndexScrubCursor
			_, err = idx.ScrubStep(canceledCtx, &cancelCur, 4, maxEpoch, aborted, nil)
			require.ErrorIs(t, err, context.Canceled)

			// Run cursor-paginated ScrubStep with tiny maxKeys=2 to force many
			// steps across both 'i' and 'g' prefixes while respecting group atomicity.
			var cur ColdIndexScrubCursor
			steps := 0
			totalScanned := 0
			totalDeleted := 0
			isDead := func(e ColdIndexEntry) bool {
				return e.PointerHash == deadE.PointerHash
			}
			for {
				st, sErr := idx.ScrubStep(context.Background(), &cur, 2, maxEpoch, aborted, isDead)
				require.NoError(t, sErr)
				steps++
				totalScanned += st.Scanned
				totalDeleted += st.Deleted
				if st.Done {
					break
				}
				require.Less(t, steps, 100, "ScrubStep did not terminate")
			}
			require.GreaterOrEqual(t, steps, 6, "expected multi-step pagination across 'i' and 'g'")
			require.Equal(t, coldIdxScrubPhaseDone, cur.Phase)
			require.Nil(t, cur.NextKey)
			// 10 dead/aborted/marker keys per prefix ('i' and 'g') = 20 total deletions:
			// live(ep3=1), deadPred(ep1,ep4=2), markedAll(ep1,ep2,ep4,ep5=4),
			// markedPartial(ep1,ep5=2), abortedMarker(ep3=1) => 10 * 2 = 20.
			require.Equal(t, 20, totalDeleted)
			require.Greater(t, totalScanned, totalDeleted)

			// Calling ScrubStep again after Done is a no-op returning Done=true.
			stAgain, err := idx.ScrubStep(context.Background(), &cur, 2, maxEpoch, aborted, isDead)
			require.NoError(t, err)
			require.True(t, stAgain.Done)
			require.Equal(t, 0, stAgain.Scanned)
			require.Equal(t, 0, stAgain.Deleted)

			verifyScrubbed(t, idx, liveE, deadE, markAllE, markPartE, abortMarkE, futMarkE)

			// Closed index returns ErrColdIndexClosed.
			require.NoError(t, idx.Close())
			var closedCur ColdIndexScrubCursor
			_, err = idx.ScrubStep(context.Background(), &closedCur, 4, maxEpoch, aborted, nil)
			require.ErrorIs(t, err, ErrColdIndexClosed)
		})
	}

	// Verify PebbleDisk durability across Flush + reopen.
	t.Run("PebbleDisk_FlushAndReopen", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "coldidx-scrub-reopen")
		idx1, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir})
		require.NoError(t, err)
		liveE, deadE, markAllE, markPartE, abortMarkE, futMarkE := populate(t, idx1)

		var cur ColdIndexScrubCursor
		isDead := func(e ColdIndexEntry) bool { return e.PointerHash == deadE.PointerHash }
		for {
			st, sErr := idx1.ScrubStep(context.Background(), &cur, 3, maxEpoch, aborted, isDead)
			require.NoError(t, sErr)
			if st.Done {
				break
			}
		}
		require.NoError(t, idx1.Flush(context.Background()))
		require.NoError(t, idx1.Close())

		idx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir})
		require.NoError(t, err)
		defer func() { require.NoError(t, idx2.Close()) }()

		verifyScrubbed(t, idx2, liveE, deadE, markAllE, markPartE, abortMarkE, futMarkE)
	})
}
