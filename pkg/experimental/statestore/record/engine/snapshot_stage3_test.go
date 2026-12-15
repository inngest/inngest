package engine

import (
	"bytes"
	"context"
	"errors"
	"hash/crc32"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestRunEngineWipeForInstallFastFailsConcurrentReads(t *testing.T) {
	for _, hookPoint := range []string{"record.install.before_wipe", "record.install.during_wipe"} {
		t.Run(hookPoint, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(7101))
			coldFS := sim.NewSimFS(sim.NewRand(7102))

			eng, err := New(
				WithShardID(71),
				WithClock(clk),
				WithWALStore(walFS),
				WithColdStore(coldFS),
				WithKeyTTL(time.Hour),
				WithArenaBytes(4<<20),
			)
			require.NoError(t, err)
			defer func() { _ = eng.Close() }()

			runID := makeFenceTestRunID(71)
			_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(runID, "wipe-run"))
			require.NoError(t, err)
			_, err = engAppendItem(ctx, eng, runID, "s1", []byte(`"val"`), 0)
			require.NoError(t, err)

			wipePaused := make(chan struct{})
			releaseWipe := make(chan struct{})
			var once sync.Once
			sim.SetPointHook(func(point string) {
				if point == hookPoint {
					once.Do(func() {
						close(wipePaused)
						<-releaseWipe
					})
				}
			})
			defer sim.SetPointHook(nil)

			wipeDone := make(chan error, 1)
			go func() {
				wipeDone <- eng.WipeColdAndAuxForInstall()
			}()

			select {
			case <-wipePaused:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for %s", hookPoint)
			}
			require.True(t, eng.Wiping())

			// All run read entry points MUST fast-fail immediately without blocking on lifecycleMu.LockAll().
			results := make(chan error, 5)
			go func() {
				_, rErr := eng.LoadSections(ctx, runID, record.SectionAll)
				results <- rErr
			}()
			go func() {
				_, rErr := eng.LoadItemsByID(ctx, runID, []string{"s1"})
				results <- rErr
			}()
			go func() {
				_, rErr := eng.RecordExists(ctx, runID)
				results <- rErr
			}()
			go func() {
				results <- eng.VisitStepChunks(runID, func([]byte, int) error { return nil })
			}()
			go func() {
				_, ok := eng.IndexLookup(runID)
				if ok {
					results <- errors.New("IndexLookup unexpectedly succeeded during wipe")
					return
				}
				results <- ErrFenced
			}()

			for range 5 {
				select {
				case rErr := <-results:
					require.ErrorIs(t, rErr, ErrFenced, "Run read during %s must fail fast with ErrFenced", hookPoint)
				case <-time.After(500 * time.Millisecond):
					close(releaseWipe)
					t.Fatalf("Run read blocked waiting for WipeColdAndAuxForInstall at %s", hookPoint)
				}
			}

			close(releaseWipe)
			require.NoError(t, <-wipeDone)
			require.False(t, eng.Wiping())
		})
	}
}

func TestRunEnginePinSnapshotWithHandleOverlappingPinsAndChecksums(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7201))
	coldFS := sim.NewSimFS(sim.NewRand(7202))

	src, err := New(
		WithShardID(72),
		WithClock(clk),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = src.Close() }()

	// Snapshot 1: run A flushed to cold.
	runA := makeFenceTestRunID(101)
	_, err = src.CreateRecord(ctx, makeFenceTestCreateState(runA, "run-a"))
	require.NoError(t, err)
	_, err = engAppendItem(ctx, src, runA, "step-a", bytes.Repeat([]byte("A"), 256), 0)
	require.NoError(t, err)
	lsn1 := src.DurableLSN()
	require.NoError(t, src.FlushDirtyForSnapshot(ctx, lsn1, 0))

	snap1, err := src.PinCatchupSnapshotUpTo(lsn1)
	require.NoError(t, err)
	require.NotZero(t, snap1.PinID)
	require.NotEmpty(t, snap1.ColdBlocks)

	// Snapshot 2: run B flushed into a new cold block while snap1 is still pinned.
	runB := makeFenceTestRunID(102)
	_, err = src.CreateRecord(ctx, makeFenceTestCreateState(runB, "run-b"))
	require.NoError(t, err)
	_, err = engAppendItem(ctx, src, runB, "step-b", bytes.Repeat([]byte("B"), 256), 0)
	require.NoError(t, err)
	lsn2 := src.DurableLSN()
	require.NoError(t, src.FlushDirtyForSnapshot(ctx, lsn2, 0))

	pinID2, actual2, blocks2, unpin2, err := src.PinSnapshotWithHandle(lsn2)
	require.NoError(t, err)
	require.Greater(t, pinID2, snap1.PinID)
	require.Equal(t, lsn2, actual2)
	require.Greater(t, len(blocks2), len(snap1.ColdBlocks))

	// Find block unique to pin 2.
	pin1Files := make(map[string]bool, len(snap1.ColdBlocks))
	for _, b := range snap1.ColdBlocks {
		pin1Files[b.Filename] = true
	}
	var onlyInPin2 cold.BlockFileInfo
	for _, b := range blocks2 {
		if !pin1Files[b.Filename] {
			onlyInPin2 = b
			break
		}
	}
	require.NotEmpty(t, onlyInPin2.Filename)

	// Unknown pinID MUST return an error.
	buf := make([]byte, 4096)
	_, err = src.ReadSnapshotChunkForPin(999999, snap1.ColdBlocks[0].Filename, 0, buf)
	require.Error(t, err)

	// pin 1 MUST NOT be able to read pin 2's exclusive block file.
	_, err = src.ReadSnapshotChunkForPin(snap1.PinID, onlyInPin2.Filename, 0, buf)
	require.Error(t, err)

	// Verify CRC32C checksums on snap1 and test FinalizeColdBlockWithChecksum on follower.
	dstWALFS := sim.NewSimFS(sim.NewRand(7203))
	dstColdFS := sim.NewSimFS(sim.NewRand(7204))
	dst, err := New(
		WithShardID(72),
		WithClock(clk),
		WithWALStore(dstWALFS),
		WithColdStore(dstColdFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = dst.Close() }()

	require.NoError(t, dst.WipeColdAndAuxForInstall())
	tbl := crc32.MakeTable(crc32.Castagnoli)
	for _, b := range snap1.ColdBlocks {
		expectedCRC := snap1.Checksums[b.Filename]
		require.NotZero(t, expectedCRC)

		var full []byte
		for off := int64(0); off < b.Size; {
			n, rErr := src.ReadSnapshotChunkForPin(snap1.PinID, b.Filename, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				require.NoError(t, rErr)
			}
			if n > 0 {
				full = append(full, buf[:n]...)
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.Equal(t, int(b.Size), len(full))
		require.Equal(t, expectedCRC, crc32.Checksum(full, tbl))

		// Corrupt 1 byte and verify FinalizeColdBlockWithChecksum rejects with cold.ErrCorruptData.
		corrupt := bytes.Clone(full)
		corrupt[0] ^= 0xFF
		require.NoError(t, dst.WriteColdBlockChunk(b.Filename, 0, corrupt))
		err = dst.FinalizeColdBlockWithChecksum(b.Filename, expectedCRC)
		require.ErrorIs(t, err, cold.ErrCorruptData)

		// Rewrite valid bytes and finalize with expected CRC.
		require.NoError(t, dst.WriteColdBlockChunk(b.Filename, 0, full))
		require.NoError(t, dst.FinalizeColdBlockWithChecksum(b.Filename, expectedCRC))
	}

	// Unpinning snap1 invalidates snap1.PinID while pinID2 remains readable.
	snap1.Unpin()
	_, err = src.ReadSnapshotChunkForPin(snap1.PinID, snap1.ColdBlocks[0].Filename, 0, buf)
	require.Error(t, err)

	n, err := src.ReadSnapshotChunkForPin(pinID2, onlyInPin2.Filename, 0, buf)
	require.True(t, err == nil || errors.Is(err, io.EOF))
	require.Greater(t, n, 0)
	unpin2()

	// After unpin2, pinID2 is also rejected.
	_, err = src.ReadSnapshotChunkForPin(pinID2, onlyInPin2.Filename, 0, buf)
	require.Error(t, err)
}

func TestRunEngineResetFromColdSnapshotCanonicalN13Order(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7301))
	coldFS := sim.NewSimFS(sim.NewRand(7302))

	src, err := New(
		WithShardID(73),
		WithClock(clk),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = src.Close() }()

	runID := makeFenceTestRunID(73)
	_, err = src.CreateRecord(ctx, makeFenceTestCreateState(runID, "n13"))
	require.NoError(t, err)
	snapTerm, snapLSN, _, snapHash := src.WALState()
	require.Greater(t, snapLSN, uint64(0))
	require.NotZero(t, snapHash)
	require.NoError(t, src.FlushDirtyForSnapshot(ctx, snapLSN, 0))

	pinID, _, blocks, unpin, err := src.PinSnapshotWithHandle(snapLSN)
	require.NoError(t, err)
	defer unpin()

	dstWALFS := sim.NewSimFS(sim.NewRand(7303))
	dstColdFS := sim.NewSimFS(sim.NewRand(7304))
	dstWAL, err := wal.Open(dstWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	dstCoord := wal.NewNodeWALCoordinator(dstWAL, clk)
	defer func() { _ = dstCoord.Close() }()

	dst, err := New(
		WithShardID(73),
		WithClock(clk),
		WithSharedWAL(dstCoord),
		WithColdStore(dstColdFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = dst.Close() }()

	require.NoError(t, dst.WipeColdAndAuxForInstall())
	buf := make([]byte, 8192)
	for _, b := range blocks {
		for off := int64(0); off < b.Size; {
			n, rErr := src.ReadSnapshotChunkForPin(pinID, b.Filename, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				require.NoError(t, rErr)
			}
			if n > 0 {
				require.NoError(t, dst.WriteColdBlockChunk(b.Filename, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.NoError(t, dst.FinalizeColdBlock(b.Filename))
	}

	// 1. Zero prefixHash at snapLSN > 0 MUST fail BEFORE RecShardReset and keep install marker.
	dst.WriteRunCutForTest(t, snapLSN, src.coldMaxFlushedLSN.Load())
	err = dst.ResetFromColdSnapshot(snapTerm, snapLSN, 0)
	require.ErrorIs(t, err, wal.ErrPrefixHashMismatch)
	_, hasReset := dstWAL.ShardResetAnchor(73)
	require.False(t, hasReset, "RecShardReset must not be appended when prefixHash is 0")
	hasMarker, mErr := HasInstallMarker(dstColdFS)
	require.NoError(t, mErr)
	require.True(t, hasMarker)
	require.True(t, dst.NeedsCatchup())

	// 2. Non-empty cold blocks with snapLSN == 0 MUST fail VerifyCut BEFORE RecShardReset.
	err = dst.ResetFromColdSnapshot(snapTerm, 0, 0)
	require.ErrorIs(t, err, cold.ErrCorruptData)
	_, hasReset = dstWAL.ShardResetAnchor(73)
	require.False(t, hasReset, "RecShardReset must not be appended when VerifyCut fails")
	hasMarker, mErr = HasInstallMarker(dstColdFS)
	require.NoError(t, mErr)
	require.True(t, hasMarker)
	require.True(t, dst.NeedsCatchup())

	// 3. Valid ResetFromColdSnapshot succeeds in N13 order, removes marker, re-registers WAL, and clears NeedsCatchup.
	require.NoError(t, dst.ResetFromColdSnapshot(snapTerm, snapLSN, snapHash))
	anc, hasReset := dstWAL.ShardResetAnchor(73)
	require.True(t, hasReset)
	require.Equal(t, snapLSN, anc.LSN)
	require.Equal(t, snapHash, anc.PrefixHash)
	hasMarker, mErr = HasInstallMarker(dstColdFS)
	require.NoError(t, mErr)
	require.False(t, hasMarker)
	require.False(t, dst.NeedsCatchup())
	require.False(t, dstWAL.IsShardForgotten(73))

	dst.Unfence(snapTerm)
	exists, err := dst.RecordExists(ctx, runID)
	require.NoError(t, err)
	require.True(t, exists)
}

type stage3HookFileStore struct {
	sys.FileStore
	onPread  func(name string)
	onRemove func(name string) error
}

func (s *stage3HookFileStore) Open(name string) (sys.File, error) {
	f, err := s.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &stage3HookFile{File: f, name: name, store: s}, nil
}

func (s *stage3HookFileStore) Remove(name string) error {
	if s.onRemove != nil {
		if err := s.onRemove(name); err != nil {
			return err
		}
	}
	return s.FileStore.Remove(name)
}

type stage3HookFile struct {
	sys.File
	name  string
	store *stage3HookFileStore
}

func (f *stage3HookFile) Pread(p []byte, off int64) (int, error) {
	if f.store.onPread != nil {
		f.store.onPread(f.name)
	}
	return f.File.Pread(p, off)
}

func TestRunEnginePinCatchupSnapshotUpToProtectsWALAgainstConcurrentReclaim(t *testing.T) {
	for _, sharedWAL := range []bool{false, true} {
		name := "StandaloneWAL"
		if sharedWAL {
			name = "SharedWALCoordinator"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_100_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(7401))
			baseColdFS := sim.NewSimFS(sim.NewRand(7402))

			var armPreadPause atomic.Bool
			enteredPread := make(chan struct{})
			releasePread := make(chan struct{})
			var preadOnce sync.Once
			coldFS := &stage3HookFileStore{
				FileStore: baseColdFS,
				onPread: func(fname string) {
					if armPreadPause.Load() && strings.HasPrefix(fname, "blk-") {
						preadOnce.Do(func() {
							close(enteredPread)
							<-releasePread
						})
					}
				},
			}

			var (
				coord *wal.NodeWALCoordinator
				w     *wal.WAL
				opts  []Option
			)
			opts = []Option{
				WithShardID(74),
				WithClock(clk),
				WithColdStore(coldFS),
				WithKeyTTL(time.Hour),
				WithArenaBytes(4 << 20),
			}
			if sharedWAL {
				var err error
				w, err = wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				coord = wal.NewNodeWALCoordinator(w, clk)
				defer func() { _ = coord.Close() }()
				opts = append(opts, WithSharedWAL(coord))
			} else {
				opts = append(opts, WithWALStore(walFS))
			}

			eng, err := New(opts...)
			require.NoError(t, err)
			defer func() { _ = eng.Close() }()

			// Wave 1: create and flush run 1 at snapLSN.
			run1 := makeFenceTestRunID(7401)
			_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(run1, "wave1"))
			require.NoError(t, err)
			_, err = engAppendItem(ctx, eng, run1, "s1", bytes.Repeat([]byte("A"), 512), 0)
			require.NoError(t, err)
			snapLSN := eng.DurableLSN()
			require.Greater(t, snapLSN, uint64(0))
			require.NoError(t, eng.FlushDirtyForSnapshot(ctx, snapLSN, 0))

			// Wave 2: write additional runs ABOVE snapLSN, flush them to cold, and seal
			// the WAL segment so ReclaimWAL would advance past snapLSN+1 if unpinned!
			for i := range 6 {
				rid := makeFenceTestRunID(uint64(7410 + i))
				_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(rid, "wave2"))
				require.NoError(t, err)
				_, err = engAppendItem(ctx, eng, rid, "s2", bytes.Repeat([]byte("B"), 2048), 0)
				require.NoError(t, err)
				require.NoError(t, eng.FlushRun(rid))
			}
			durableTip := eng.DurableLSN()
			require.Greater(t, durableTip, snapLSN)
			require.NoError(t, eng.rt.WAL().SealActiveSegment())

			// Arm pause during cold-block CRC32C read inside PinCatchupSnapshotUpTo.
			armPreadPause.Store(true)
			type pinResult struct {
				snap *CatchupSnapshot
				err  error
			}
			pinCh := make(chan pinResult, 1)
			go func() {
				s, pErr := eng.PinCatchupSnapshotUpTo(snapLSN)
				pinCh <- pinResult{snap: s, err: pErr}
			}()

			select {
			case <-enteredPread:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for PinCatchupSnapshotUpTo to enter cold CRC read")
			}

			// Run concurrent ReclaimWAL WHILE PinCatchupSnapshotUpTo is mid-checksum!
			// Because WAL was pinned under reclaimMu BEFORE cold reads began,
			// ReclaimWAL MUST NOT advance past snapLSN+1 or delete the segment!
			_, err = eng.ReclaimWAL(0)
			require.NoError(t, err)
			if coord != nil {
				_, err = coord.Reclaim(0)
				require.NoError(t, err)
				safe, ok := coord.EffectiveSafeLSN(74)
				require.True(t, ok)
				require.LessOrEqual(t, safe, snapLSN+1)
			}

			close(releasePread)
			res := <-pinCh
			require.NoError(t, res.err)
			require.NotNil(t, res.snap)

			// Verify tail WAL record snapLSN+1..durableTip is STILL intact!
			var replayed []uint64
			require.NoError(t, eng.rt.WAL().ReplayShardRange(74, snapLSN+1, durableTip, func(rec wal.Record) error {
				replayed = append(replayed, rec.LSN)
				return nil
			}))
			require.NotEmpty(t, replayed)
			require.Equal(t, snapLSN+1, replayed[0], "WAL record snapLSN+1 must be protected during PinCatchupSnapshotUpTo")
			require.Equal(t, durableTip, replayed[len(replayed)-1])

			// Release pin -> ReclaimWAL now advances past snapLSN+1!
			res.snap.Unpin()
			require.NoError(t, eng.rt.WAL().SealActiveSegment())
			_, err = eng.ReclaimWAL(0)
			require.NoError(t, err)
			if coord != nil {
				_, err = coord.Reclaim(0)
				require.NoError(t, err)
				safeAfter, ok := coord.EffectiveSafeLSN(74)
				require.True(t, ok)
				require.Greater(t, safeAfter, snapLSN+1)
			} else {
				require.Greater(t, eng.rt.WAL().Checkpoint(74), snapLSN+1)
			}
		})
	}
}

func TestRunEngineActualSnapLSNZeroPinsWALAtLSN1(t *testing.T) {
	for _, sharedWAL := range []bool{false, true} {
		name := "StandaloneWAL"
		if sharedWAL {
			name = "SharedWALCoordinator"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(7501))
			coldFS := sim.NewSimFS(sim.NewRand(7502))

			var (
				coord *wal.NodeWALCoordinator
				opts  []Option
			)
			opts = []Option{
				WithShardID(75),
				WithClock(clk),
				WithColdStore(coldFS),
				WithKeyTTL(time.Hour),
				WithArenaBytes(4 << 20),
			}
			if sharedWAL {
				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				coord = wal.NewNodeWALCoordinator(w, clk)
				defer func() { _ = coord.Close() }()
				opts = append(opts, WithSharedWAL(coord))
			} else {
				opts = append(opts, WithWALStore(walFS))
			}

			eng, err := New(opts...)
			require.NoError(t, err)
			defer func() { _ = eng.Close() }()

			// Pin snapshot at snapLSN == 0 BEFORE writing any runs!
			snap0, err := eng.PinCatchupSnapshotUpTo(0)
			require.NoError(t, err)

			// Write runs at LSN >= 1, flush to cold, seal WAL segment, and reclaim.
			for i := range 6 {
				rid := makeFenceTestRunID(uint64(7510 + i))
				_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(rid, "lsn0-pin"))
				require.NoError(t, err)
				_, err = engAppendItem(ctx, eng, rid, "s1", bytes.Repeat([]byte("Z"), 1024), 0)
				require.NoError(t, err)
				require.NoError(t, eng.FlushRun(rid))
			}
			durableTip := eng.DurableLSN()
			require.Greater(t, durableTip, uint64(1))
			require.NoError(t, eng.rt.WAL().SealActiveSegment())

			_, err = eng.ReclaimWAL(0)
			require.NoError(t, err)
			if coord != nil {
				_, err = coord.Reclaim(0)
				require.NoError(t, err)
				safe, ok := coord.EffectiveSafeLSN(75)
				require.True(t, ok)
				require.LessOrEqual(t, safe, uint64(1), "snapLSN==0 pin must clamp EffectiveSafeLSN <= 1")
			} else {
				require.LessOrEqual(t, eng.rt.WAL().Checkpoint(75), uint64(1), "snapLSN==0 pin must clamp wal checkpoint <= 1")
			}

			// WAL record at LSN 1 MUST still be readable while snap0 is pinned!
			var replayed []uint64
			require.NoError(t, eng.rt.WAL().ReplayShardRange(75, 1, durableTip, func(rec wal.Record) error {
				replayed = append(replayed, rec.LSN)
				return nil
			}))
			require.NotEmpty(t, replayed)
			require.Equal(t, uint64(1), replayed[0], "LSN 1 must be protected when actualSnapLSN == 0 is pinned")

			// Release snap0 pin -> ReclaimWAL now advances past 1!
			snap0.Unpin()
			require.NoError(t, eng.rt.WAL().SealActiveSegment())
			_, err = eng.ReclaimWAL(0)
			require.NoError(t, err)
			if coord != nil {
				_, err = coord.Reclaim(0)
				require.NoError(t, err)
				safeAfter, ok := coord.EffectiveSafeLSN(75)
				require.True(t, ok)
				require.Greater(t, safeAfter, uint64(1))
			} else {
				require.Greater(t, eng.rt.WAL().Checkpoint(75), uint64(1))
			}
		})
	}
}

func TestRunEngineWipeReleasesActiveSnapshotPinsAndResetRequiresActiveInstall(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_300_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7601))
	coldFS := sim.NewSimFS(sim.NewRand(7602))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	eng, err := New(
		WithShardID(76),
		WithClock(clk),
		WithSharedWAL(coord),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	runID := makeFenceTestRunID(7601)
	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(runID, "pin-wipe"))
	require.NoError(t, err)
	lsn := eng.DurableLSN()
	require.NoError(t, eng.FlushDirtyForSnapshot(ctx, lsn, 0))

	snap, err := eng.PinCatchupSnapshotUpTo(lsn)
	require.NoError(t, err)
	require.NotEmpty(t, snap.ColdBlocks)

	buf := make([]byte, 64)
	n, err := eng.ReadSnapshotChunkForPin(snap.PinID, snap.ColdBlocks[0].Filename, 0, buf)
	require.True(t, err == nil || errors.Is(err, io.EOF))
	require.Greater(t, n, 0)

	// WipeColdAndAuxForInstall MUST release all active snapshot pins and reset
	// committedLSN & appliedLSN to 0!
	require.NoError(t, eng.WipeColdAndAuxForInstall())
	require.Zero(t, eng.CommittedLSN())
	require.Zero(t, eng.AppliedLSN())

	_, err = eng.ReadSnapshotChunkForPin(snap.PinID, snap.ColdBlocks[0].Filename, 0, buf)
	require.Error(t, err, "WipeColdAndAuxForInstall must release active snapshot pins")

	// AbortSnapshotInstall clears snapshotInstalling -> ResetFromColdSnapshot MUST reject
	// calls without an active WipeColdAndAuxForInstall!
	eng.AbortSnapshotInstall()
	require.Zero(t, eng.CommittedLSN())
	require.Zero(t, eng.AppliedLSN())
	err = eng.ResetFromColdSnapshot(1, 0, 0)
	require.Error(t, err, "ResetFromColdSnapshot must require active snapshotInstalling")

	// Fresh WipeColdAndAuxForInstall + ResetFromColdSnapshot succeeds cleanly.
	require.NoError(t, eng.WipeColdAndAuxForInstall())
	eng.WriteRunCutForTest(t, 0, 0)
	require.NoError(t, eng.ResetFromColdSnapshot(1, 0, 0))
}

func TestRunEngineStep5RemoveInstallMarkerFailureRollsBackWatermarksAndIndex(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_400_000, 0))
	srcWALFS := sim.NewSimFS(sim.NewRand(7701))
	srcColdFS := sim.NewSimFS(sim.NewRand(7702))

	src, err := New(
		WithShardID(77),
		WithClock(clk),
		WithWALStore(srcWALFS),
		WithColdStore(srcColdFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = src.Close() }()

	runID := makeFenceTestRunID(7701)
	_, err = src.CreateRecord(ctx, makeFenceTestCreateState(runID, "step5-rollback"))
	require.NoError(t, err)
	snapTerm, snapLSN, _, snapHash := src.WALState()
	require.Greater(t, snapLSN, uint64(0))
	require.NotZero(t, snapHash)
	require.NoError(t, src.FlushDirtyForSnapshot(ctx, snapLSN, 0))

	snap, err := src.PinCatchupSnapshotUpTo(snapLSN)
	require.NoError(t, err)
	defer snap.Unpin()

	dstWALFS := sim.NewSimFS(sim.NewRand(7703))
	baseDstColdFS := sim.NewSimFS(sim.NewRand(7704))
	var failMarkerRemove atomic.Bool
	markerRemoveErr := errors.New("injected install marker remove error")
	dstColdFS := &stage3HookFileStore{
		FileStore: baseDstColdFS,
		onRemove: func(name string) error {
			if failMarkerRemove.Load() && name == installInProgressMarker {
				return markerRemoveErr
			}
			return nil
		},
	}

	dstWAL, err := wal.Open(dstWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	dstCoord := wal.NewNodeWALCoordinator(dstWAL, clk)
	defer func() { _ = dstCoord.Close() }()

	dst, err := New(
		WithShardID(77),
		WithClock(clk),
		WithSharedWAL(dstCoord),
		WithColdStore(dstColdFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = dst.Close() }()

	require.NoError(t, dst.WipeColdAndAuxForInstall())
	buf := make([]byte, 8192)
	for _, b := range snap.ColdBlocks {
		for off := int64(0); off < b.Size; {
			n, rErr := src.ReadSnapshotChunkForPin(snap.PinID, b.Filename, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				require.NoError(t, rErr)
			}
			if n > 0 {
				require.NoError(t, dst.WriteColdBlockChunk(b.Filename, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.NoError(t, dst.FinalizeColdBlockWithChecksum(b.Filename, snap.Checksums[b.Filename]))
	}

	// Inject Step 5 RemoveInstallMarker failure -> rollbackInstall() MUST reset
	// index, coldMaxFlushedLSN, committedLSN, and appliedLSN to 0!
	failMarkerRemove.Store(true)
	dst.CopyRunCutForTest(t, snap)
	err = dst.ResetFromColdSnapshot(snapTerm, snapLSN, snapHash)
	require.ErrorIs(t, err, markerRemoveErr)
	require.Zero(t, dst.CommittedLSN(), "rollbackInstall must reset committedLSN to 0")
	require.Zero(t, dst.AppliedLSN(), "rollbackInstall must reset appliedLSN to 0")
	require.Zero(t, dst.coldMaxFlushedLSN.Load(), "rollbackInstall must reset coldMaxFlushedLSN to 0")
	require.Zero(t, dst.index.Stats().LiveRuns, "rollbackInstall must clear mounted RunIndex state")
	require.True(t, dst.NeedsCatchup())
	require.True(t, dstWAL.IsShardForgotten(77))
	hasMarker, mErr := HasInstallMarker(baseDstColdFS)
	require.NoError(t, mErr)
	require.True(t, hasMarker)

	// Clear fault and retry ResetFromColdSnapshot -> succeeds cleanly!
	failMarkerRemove.Store(false)
	require.NoError(t, dst.ResetFromColdSnapshot(snapTerm, snapLSN, snapHash))
	require.Equal(t, snapLSN, dst.CommittedLSN())
	require.Equal(t, snapLSN, dst.AppliedLSN())
	require.False(t, dst.NeedsCatchup())
	dst.Unfence(snapTerm)
	exists, err := dst.RecordExists(ctx, runID)
	require.NoError(t, err)
	require.True(t, exists)
}

func TestRunEngineFinalizeColdBlockWithChecksumRejectsZeroOnNonEmpty(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7801))
	coldFS := sim.NewSimFS(sim.NewRand(7802))

	eng, err := New(
		WithShardID(78),
		WithClock(clk),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	require.NoError(t, eng.WipeColdAndAuxForInstall())
	require.NoError(t, eng.WriteColdBlockChunk("blk-000001.dat", 0, []byte("non-empty-cold-block")))
	err = eng.FinalizeColdBlockWithChecksum("blk-000001.dat", 0)
	require.ErrorIs(t, err, cold.ErrCorruptData, "expectedCRC32C==0 must fail on non-empty cold block")

	names, listErr := coldFS.List()
	require.NoError(t, listErr)
	require.NotContains(t, names, "blk-000001.dat", "corrupt cold block must be deleted on CRC mismatch")
}

func TestRunEngineWipeFastFailsStats(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_600_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7901))
	coldFS := sim.NewSimFS(sim.NewRand(7902))

	eng, err := New(
		WithShardID(79),
		WithClock(clk),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	runID := makeFenceTestRunID(7901)
	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(runID, "stats-wipe"))
	require.NoError(t, err)

	wipePaused := make(chan struct{})
	releaseWipe := make(chan struct{})
	var once sync.Once
	sim.SetPointHook(func(point string) {
		if point == "record.install.during_wipe" {
			once.Do(func() {
				close(wipePaused)
				<-releaseWipe
			})
		}
	})
	defer sim.SetPointHook(nil)

	wipeDone := make(chan error, 1)
	go func() {
		wipeDone <- eng.WipeColdAndAuxForInstall()
	}()

	select {
	case <-wipePaused:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for record.install.during_wipe")
	}

	// ResourceStats, SlabStats, and IndexStats MUST fast-return zero without
	// blocking on lifecycleMu.LockAll() held by WipeColdAndAuxForInstall.
	done := make(chan struct{})
	go func() {
		rs := eng.ResourceStats()
		ss := eng.SlabStats()
		is := eng.IndexStats()
		require.Zero(t, rs.LiveRuns)
		require.Zero(t, ss.AllocatedChunks)
		require.Zero(t, is.LiveRuns)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		close(releaseWipe)
		t.Fatal("Stats call blocked waiting for WipeColdAndAuxForInstall")
	}

	close(releaseWipe)
	require.NoError(t, <-wipeDone)
}

// stage3PauseRemoveFS wraps a sys.FileStore to pause inside Remove or SyncDir
// once armed, simulating slow disk I/O inside cold.Store.Wipe().
type stage3PauseRemoveFS struct {
	sys.FileStore
	armed   atomic.Bool
	paused  chan struct{}
	release chan struct{}
	once    sync.Once
}

func (f *stage3PauseRemoveFS) Remove(name string) error {
	if f.armed.Load() && strings.HasPrefix(name, "blk-") {
		f.once.Do(func() {
			close(f.paused)
			<-f.release
		})
	}
	return f.FileStore.Remove(name)
}

// TestRunEngineInFlightReaderNeverWaitsOutColdWipe verifies U14: a reader that
// already passed the pre-RLock wiping/snapshotInstalling check right before
// WipeColdAndAuxForInstall started MUST NOT block waiting out slow disk
// e.cold.Wipe(), because WipeColdAndAuxForInstall releases lifecycleMu.LockAll()
// before running e.cold.Wipe().
func TestRunEngineInFlightReaderNeverWaitsOutColdWipe(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_700_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7951))
	baseColdFS := sim.NewSimFS(sim.NewRand(7952))
	coldFS := &stage3PauseRemoveFS{
		FileStore: baseColdFS,
		paused:    make(chan struct{}),
		release:   make(chan struct{}),
	}

	eng, err := New(
		WithShardID(80),
		WithClock(clk),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	runID := makeFenceTestRunID(8001)
	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(runID, "in-flight-wipe"))
	require.NoError(t, err)
	_, err = engAppendItem(ctx, eng, runID, "s1", bytes.Repeat([]byte("w"), 512), 0)
	require.NoError(t, err)
	require.NoError(t, eng.FlushDirtyForSnapshot(ctx, eng.DurableLSN(), 0))

	readPaused := make(chan struct{})
	releaseRead := make(chan struct{})
	var readOnce sync.Once
	sim.SetPointHook(func(point string) {
		if point == "record.read.before_lifecycle_rlock" {
			readOnce.Do(func() {
				close(readPaused)
				<-releaseRead
			})
		}
	})
	defer sim.SetPointHook(nil)

	// 1. Start LoadSections; it passes the initial wiping/snapshotInstalling
	//    check while both are false, then pauses immediately before lifecycleMu.RLock.
	readErrCh := make(chan error, 1)
	go func() {
		_, rErr := eng.LoadSections(ctx, runID, record.SectionAll)
		readErrCh <- rErr
	}()
	select {
	case <-readPaused:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reader to pause before lifecycleMu.RLock")
	}

	// 2. Arm slow cold.Wipe() pause and start WipeColdAndAuxForInstall.
	coldFS.armed.Store(true)
	wipeDone := make(chan error, 1)
	go func() {
		wipeDone <- eng.WipeColdAndAuxForInstall()
	}()
	select {
	case <-coldFS.paused:
	case <-time.After(2 * time.Second):
		close(releaseRead)
		t.Fatal("timed out waiting for WipeColdAndAuxForInstall to enter cold.Wipe()")
	}

	// 3. Release the in-flight reader WHILE cold.Wipe() is paused on slow disk I/O.
	//    It must acquire lifecycleMu.RLock and fast-fail with ErrFenced immediately.
	close(releaseRead)
	select {
	case rErr := <-readErrCh:
		require.ErrorIs(t, rErr, ErrFenced, "in-flight reader must fast-fail with ErrFenced instead of blocking on cold.Wipe()")
	case <-time.After(500 * time.Millisecond):
		close(coldFS.release)
		t.Fatal("in-flight reader blocked waiting out slow cold.Wipe()")
	}

	close(coldFS.release)
	require.NoError(t, <-wipeDone)
}

// TestRunEngineVerifyColdSnapshotCutRejectsCorruptOrUnsealedBlocks verifies U15:
// verifyColdSnapshotCutLocked rejects corrupt/truncated or unsealed cold block
// files when snapLSN > 0 strictly before RecShardReset or marker removal.
func TestRunEngineVerifyColdSnapshotCutRejectsCorruptOrUnsealedBlocks(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_800_000, 0))

	t.Run("corrupt_truncated_block_at_positive_snapLSN", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(8101))
		coldFS := sim.NewSimFS(sim.NewRand(8102))
		dst, err := New(
			WithShardID(81),
			WithClock(clk),
			WithWALStore(walFS),
			WithColdStore(coldFS),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = dst.Close() }()

		require.NoError(t, dst.WipeColdAndAuxForInstall())
		// Write a 512-byte truncated/corrupt block file (RecoverInto classifies as scanUncommittedOrFree).
		corruptBytes := bytes.Repeat([]byte{0xab}, 512)
		require.NoError(t, dst.WriteColdBlockChunk("blk-000001.dat", 0, corruptBytes))
		require.NoError(t, dst.FinalizeColdBlock("blk-000001.dat"))

		err = dst.ResetFromColdSnapshot(1, 5, 0x123456789abcdef0)
		require.ErrorIs(t, err, cold.ErrCorruptData, "corrupt/truncated cold block must be rejected by verifyColdSnapshotCutLocked")
		require.True(t, dst.NeedsCatchup(), "NeedsCatchup must stay true after cut verification failure")
		marked, mErr := HasInstallMarker(coldFS)
		require.NoError(t, mErr)
		require.True(t, marked, "install.inprogress must remain on disk after cut verification failure")
		_, hasReset := dst.rt.WAL().ShardResetAnchor(81)
		require.False(t, hasReset, "RecShardReset must not be appended when cut verification fails")
	})

	t.Run("unsealed_block_at_positive_snapLSN", func(t *testing.T) {
		srcWALFS := sim.NewSimFS(sim.NewRand(8201))
		srcColdFS := sim.NewSimFS(sim.NewRand(8202))
		src, err := New(
			WithShardID(82),
			WithClock(clk),
			WithWALStore(srcWALFS),
			WithColdStore(srcColdFS),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = src.Close() }()

		runID := makeFenceTestRunID(8201)
		_, err = src.CreateRecord(ctx, makeFenceTestCreateState(runID, "unsealed-cut"))
		require.NoError(t, err)
		_, err = engAppendItem(ctx, src, runID, "s1", bytes.Repeat([]byte("u"), 512), 0)
		require.NoError(t, err)
		snapTerm, snapLSN, _, snapHash := src.WALState()
		require.Greater(t, snapLSN, uint64(0))
		require.NotZero(t, snapHash)
		require.NoError(t, src.FlushDirtyForSnapshot(ctx, snapLSN, 0))

		snap, err := src.PinCatchupSnapshotUpTo(snapLSN)
		require.NoError(t, err)
		defer snap.Unpin()
		require.NotEmpty(t, snap.ColdBlocks)

		blk := snap.ColdBlocks[0]
		raw := make([]byte, blk.Size)
		var off int64
		for off < blk.Size {
			n, rErr := src.ReadSnapshotChunkForPin(snap.PinID, blk.Filename, off, raw[off:])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				require.NoError(t, rErr)
			}
			off += int64(n)
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.GreaterOrEqual(t, len(raw), cold.PageSize*2, "expected sealed block with at least header+data+footer")

		// Zero the sealed footer page so RecoverInto scans the block as unsealed.
		unsealed := bytes.Clone(raw)
		clear(unsealed[len(unsealed)-cold.PageSize:])

		dstWALFS := sim.NewSimFS(sim.NewRand(8203))
		dstColdFS := sim.NewSimFS(sim.NewRand(8204))
		dst, err := New(
			WithShardID(82),
			WithClock(clk),
			WithWALStore(dstWALFS),
			WithColdStore(dstColdFS),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = dst.Close() }()

		require.NoError(t, dst.WipeColdAndAuxForInstall())
		require.NoError(t, dst.WriteColdBlockChunk(blk.Filename, 0, unsealed))
		require.NoError(t, dst.FinalizeColdBlock(blk.Filename))

		err = dst.ResetFromColdSnapshot(snapTerm, snapLSN, snapHash)
		require.ErrorIs(t, err, cold.ErrCorruptData, "unsealed cold block must be rejected by verifyColdSnapshotCutLocked")
		require.True(t, dst.NeedsCatchup())
		marked, mErr := HasInstallMarker(dstColdFS)
		require.NoError(t, mErr)
		require.True(t, marked)
		_, hasReset := dst.rt.WAL().ShardResetAnchor(82)
		require.False(t, hasReset)
	})
}
