package engine

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestRunCkptDetectsWALCkptAheadGap verifies the D5 fix: when wal.ckpt advances
// past run.ckpt in coldFS, runShardAdapter.Recover returns run.ckpt's
// CoveredLSN instead of inflating to walCkptInit-1, so shard recovery fires
// RecoverMissingPrefixReplayStartGap and enters NeedsCatchup instead of
// silently dropping un-flushed hot LSNs.
func TestRunCkptDetectsWALCkptAheadGap(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8101))
	coldFS := sim.NewSimFS(sim.NewRand(8102))
	const sid uint32 = 81

	eng := newCutTestEngine(t, clk, sid, walFS, coldFS)
	run1 := makeFenceTestRunID(8111)
	_, err := eng.CreateRecord(ctx, makeFenceTestCreateState(run1, "ckpt-run-1"))
	require.NoError(t, err)
	require.NoError(t, eng.FlushRun(run1))
	_, err = eng.ReclaimWAL(0)
	require.NoError(t, err)

	ckpt, err := readRunCheckpoint(coldFS)
	require.NoError(t, err, "ReclaimWAL must persist run.ckpt in coldFS")
	require.Equal(t, sid, ckpt.ShardID)
	require.Equal(t, eng.DurableLSN(), ckpt.CoveredLSN)
	require.Greater(t, ckpt.CoveredLSN, uint64(0))

	// Write a second run that stays hot (never flushed to cold, never checkpointed).
	run2 := makeFenceTestRunID(8112)
	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(run2, "hot-run-2"))
	require.NoError(t, err)
	hotLSN := eng.DurableLSN()
	require.Greater(t, hotLSN, ckpt.CoveredLSN)
	require.NoError(t, eng.Close())

	// Simulate wal.ckpt advancing past run.ckpt (exact D5 gap: walCkptInit-1 > ckpt.CoveredLSN).
	w, err := wal.Open(walFS, wal.WithClock(clk))
	require.NoError(t, err)
	require.NoError(t, w.SetCheckpoint(sid, hotLSN+1))
	require.NoError(t, w.Close())

	// Reopen: Recover must report run.ckpt.CoveredLSN (strictly < walCkptInit-1),
	// triggering RecoverMissingPrefixReplayStartGap -> NeedsCatchup + wipe.
	re := newCutTestEngine(t, clk, sid, walFS, coldFS)
	defer func() { _ = re.Close() }()
	require.True(t, re.NeedsCatchup(), "wal.ckpt ahead of run.ckpt must trigger NeedsCatchup")
	hasMarker, err := installmarker.Has(coldFS)
	require.NoError(t, err)
	require.True(t, hasMarker, "missing prefix gap must persist install.inprogress")
	hasCkpt, err := installmarker.HasNamed(coldFS, RunCkptFileName)
	require.NoError(t, err)
	require.False(t, hasCkpt, "WipeLocal on missing prefix gap must remove stale run.ckpt")
}

// TestRunCkptDetectsResetAnchorAheadGap verifies that when RecShardReset in the
// WAL is ahead of run.ckpt, Recover returns run.ckpt.CoveredLSN so shard
// recovery fires RecoverMissingPrefixResetAnchorAhead -> NeedsCatchup.
func TestRunCkptDetectsResetAnchorAheadGap(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_200_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8201))
	coldFS := sim.NewSimFS(sim.NewRand(8202))
	const sid uint32 = 82

	eng := newCutTestEngine(t, clk, sid, walFS, coldFS)
	run1 := makeFenceTestRunID(8211)
	_, err := eng.CreateRecord(ctx, makeFenceTestCreateState(run1, "reset-gap-run-1"))
	require.NoError(t, err)
	require.NoError(t, eng.FlushRun(run1))
	_, err = eng.ReclaimWAL(0)
	require.NoError(t, err)

	ckpt, err := readRunCheckpoint(coldFS)
	require.NoError(t, err)
	require.Greater(t, ckpt.CoveredLSN, uint64(0))
	require.NoError(t, eng.Close())

	// Append a RecShardReset anchor ahead of run.ckpt in the WAL.
	w, err := wal.Open(walFS, wal.WithClock(clk))
	require.NoError(t, err)
	require.NoError(t, w.AppendShardReset(sid, 2, ckpt.CoveredLSN+10, 0xfeedface))
	require.NoError(t, w.Close())

	re := newCutTestEngine(t, clk, sid, walFS, coldFS)
	defer func() { _ = re.Close() }()
	require.True(t, re.NeedsCatchup(), "RecShardReset ahead of run.ckpt must trigger NeedsCatchup")
	hasMarker, err := installmarker.Has(coldFS)
	require.NoError(t, err)
	require.True(t, hasMarker)
}

// TestRunCkptAlignedIOCompatibility verifies that writing, reading, reopening,
// wiping, and resetting run.ckpt all work under strict 4 KiB O_DIRECT alignment.
func TestRunCkptAlignedIOCompatibility(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_300_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8301))
	coldFS := sim.NewSimFS(sim.NewRand(8302))
	coldFS.SetRequireAlignedIO(cold.PageSize)
	const sid uint32 = 83

	eng := newCutTestEngine(t, clk, sid, walFS, coldFS)
	run1 := makeFenceTestRunID(8311)
	_, err := eng.CreateRecord(ctx, makeFenceTestCreateState(run1, "aligned-io-run"))
	require.NoError(t, err)
	require.NoError(t, eng.FlushRun(run1))
	_, err = eng.ReclaimWAL(0)
	require.NoError(t, err)

	ckptLSN := eng.DurableLSN()
	ckpt, err := readRunCheckpoint(coldFS)
	require.NoError(t, err)
	require.Equal(t, sid, ckpt.ShardID)
	require.Equal(t, ckptLSN, ckpt.CoveredLSN)
	require.NoError(t, eng.Close())

	// Reopen with 4 KiB aligned I/O still strictly enforced.
	re := newCutTestEngine(t, clk, sid, walFS, coldFS)
	defer func() { _ = re.Close() }()
	require.False(t, re.NeedsCatchup())
	exists, err := re.RecordExists(ctx, run1)
	require.NoError(t, err)
	require.True(t, exists)

	// Wipe + ResetFromColdSnapshot under strict 4 KiB alignment must also succeed
	// and persist run.ckpt at snapLSN.
	require.NoError(t, re.WipeColdAndAuxForInstall())
	re.WriteRunCutForTest(t, 0, 0)
	require.NoError(t, re.ResetFromColdSnapshot(1, 0, 0))
	ckpt, err = readRunCheckpoint(coldFS)
	require.NoError(t, err)
	require.Equal(t, sid, ckpt.ShardID)
	require.Equal(t, uint64(0), ckpt.CoveredLSN)
}

// TestRunCkptCorruptionAndWrongShardFailClosed verifies that corrupt CRC,
// truncated files, bad magic, or mismatched shardID fail closed with
// cold.ErrCorruptData and never silently fall back to walCkptInit.
func TestRunCkptCorruptionAndWrongShardFailClosed(t *testing.T) {
	ctx := context.Background()
	const sid uint32 = 84

	cases := []struct {
		name    string
		corrupt func(t *testing.T, coldFS *sim.SimFS)
	}{
		{
			name: "CorruptHeaderCRC",
			corrupt: func(t *testing.T, coldFS *sim.SimFS) {
				f, err := coldFS.Open(RunCkptFileName)
				require.NoError(t, err)
				buf := make([]byte, runCkptFileSize)
				_, err = f.Pread(buf, 0)
				require.NoError(t, err)
				buf[18] ^= 0xFF
				_, err = f.Pwrite(buf, 0)
				require.NoError(t, err)
				require.NoError(t, f.Fdatasync())
				require.NoError(t, f.Close())
				require.NoError(t, coldFS.SyncDir())
			},
		},
		{
			name: "CorruptTailPadding",
			corrupt: func(t *testing.T, coldFS *sim.SimFS) {
				f, err := coldFS.Open(RunCkptFileName)
				require.NoError(t, err)
				buf := make([]byte, runCkptFileSize)
				_, err = f.Pread(buf, 0)
				require.NoError(t, err)
				buf[runCkptFileSize-1] ^= 0x01
				_, err = f.Pwrite(buf, 0)
				require.NoError(t, err)
				require.NoError(t, f.Fdatasync())
				require.NoError(t, f.Close())
				require.NoError(t, coldFS.SyncDir())
			},
		},
		{
			name: "BadMagic",
			corrupt: func(t *testing.T, coldFS *sim.SimFS) {
				f, err := coldFS.Open(RunCkptFileName)
				require.NoError(t, err)
				buf := make([]byte, runCkptFileSize)
				_, err = f.Pread(buf, 0)
				require.NoError(t, err)
				buf[0] = 'X'
				binary.LittleEndian.PutUint32(buf[18:22], runCkptChecksum(buf))
				_, err = f.Pwrite(buf, 0)
				require.NoError(t, err)
				require.NoError(t, f.Fdatasync())
				require.NoError(t, f.Close())
				require.NoError(t, coldFS.SyncDir())
			},
		},
		{
			name: "TruncatedFile",
			corrupt: func(t *testing.T, coldFS *sim.SimFS) {
				f, err := coldFS.Open(RunCkptFileName)
				require.NoError(t, err)
				require.NoError(t, f.Truncate(128))
				require.NoError(t, f.Fdatasync())
				require.NoError(t, f.Close())
				require.NoError(t, coldFS.SyncDir())
			},
		},
		{
			name: "WrongShardID",
			corrupt: func(t *testing.T, coldFS *sim.SimFS) {
				require.NoError(t, writeRunCheckpoint(coldFS, runCheckpoint{
					ShardID:    sid + 1,
					CoveredLSN: 1,
				}))
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_767_400_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(uint64(8401 + i*10)))
			coldFS := sim.NewSimFS(sim.NewRand(uint64(8402 + i*10)))

			eng := newCutTestEngine(t, clk, sid, walFS, coldFS)
			run1 := makeFenceTestRunID(uint64(8411 + i))
			_, err := eng.CreateRecord(ctx, makeFenceTestCreateState(run1, "corrupt-test"))
			require.NoError(t, err)
			require.NoError(t, eng.FlushRun(run1))
			_, err = eng.ReclaimWAL(0)
			require.NoError(t, err)
			require.NoError(t, eng.Close())

			tc.corrupt(t, coldFS)

			re, err := New(
				WithShardID(sid),
				WithClock(clk),
				WithWALStore(walFS),
				WithColdStore(coldFS),
				WithKeyTTL(time.Hour),
				WithArenaBytes(4<<20),
			)
			require.Error(t, err, "corrupt/mismatched run.ckpt must fail closed")
			require.ErrorIs(t, err, cold.ErrCorruptData)
			require.Nil(t, re)
		})
	}
}

// TestRunCkptResetFromSnapshotWipeAndMissingCkptRequiresCatchup verifies:
//   - WipeLocal removes run.ckpt
//   - ResetFromSnapshot persists run.ckpt at snapLSN
//   - AbortSnapshotInstall removes run.ckpt
//   - Missing run.ckpt (or a completely wiped data volume) while WAL retains
//     checkpoint > 1 refuses to open healthy and requires catchup.
func TestRunCkptResetFromSnapshotWipeAndMissingCkptRequiresCatchup(t *testing.T) {
	ctx := context.Background()

	t.Run("ResetFromSnapshotUpdatesAndWipeRemoves", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_767_500_000, 0))
		srcWAL := sim.NewSimFS(sim.NewRand(8501))
		srcCold := sim.NewSimFS(sim.NewRand(8502))
		const sid uint32 = 85

		src := newCutTestEngine(t, clk, sid, srcWAL, srcCold)
		defer func() { _ = src.Close() }()
		run1 := makeFenceTestRunID(8511)
		_, err := src.CreateRecord(ctx, makeFenceTestCreateState(run1, "snap-ckpt-src"))
		require.NoError(t, err)
		require.NoError(t, src.FlushRun(run1))
		snapTerm, snapLSN, _, snapHash := src.WALState()
		require.Greater(t, snapLSN, uint64(0))
		require.NotZero(t, snapHash)
		require.NoError(t, src.FlushDirtyForSnapshot(ctx, snapLSN, 0))
		snap, err := src.PinCatchupSnapshotUpTo(snapLSN)
		require.NoError(t, err)
		defer snap.Unpin()

		dstWAL := sim.NewSimFS(sim.NewRand(8503))
		dstCold := sim.NewSimFS(sim.NewRand(8504))
		dst := newCutTestEngine(t, clk, sid, dstWAL, dstCold)

		// Pre-populate run.ckpt on dst via a local checkpoint, then verify WipeLocal removes it.
		localRun := makeFenceTestRunID(8512)
		_, err = dst.CreateRecord(ctx, makeFenceTestCreateState(localRun, "local-before-wipe"))
		require.NoError(t, err)
		require.NoError(t, dst.FlushRun(localRun))
		_, err = dst.ReclaimWAL(0)
		require.NoError(t, err)
		hasCkpt, err := installmarker.HasNamed(dstCold, RunCkptFileName)
		require.NoError(t, err)
		require.True(t, hasCkpt)

		require.NoError(t, dst.WipeColdAndAuxForInstall())
		hasCkpt, err = installmarker.HasNamed(dstCold, RunCkptFileName)
		require.NoError(t, err)
		require.False(t, hasCkpt, "WipeLocal must remove run.ckpt")

		copyColdBlocksForCutTest(t, srcCold, dst)
		dst.CopyRunCutForTest(t, snap)
		require.NoError(t, dst.ResetFromColdSnapshot(snapTerm, snapLSN, snapHash))

		ckpt, err := readRunCheckpoint(dstCold)
		require.NoError(t, err, "ResetFromSnapshot must persist run.ckpt")
		require.Equal(t, sid, ckpt.ShardID)
		require.Equal(t, snapLSN, ckpt.CoveredLSN)
		require.NoError(t, dst.Close())

		// Reopen dst and verify clean recovery from run.ckpt at snapLSN.
		re := newCutTestEngine(t, clk, sid, dstWAL, dstCold)
		require.False(t, re.NeedsCatchup())
		exists, err := re.RecordExists(ctx, run1)
		require.NoError(t, err)
		require.True(t, exists)

		// AbortSnapshotInstall must remove run.ckpt too.
		require.NoError(t, re.WipeColdAndAuxForInstall())
		re.AbortSnapshotInstall()
		hasCkpt, err = installmarker.HasNamed(dstCold, RunCkptFileName)
		require.NoError(t, err)
		require.False(t, hasCkpt)
		require.NoError(t, re.Close())
	})

	t.Run("MissingRunCkptForcesCatchup", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_767_600_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(8601))
		coldFS := sim.NewSimFS(sim.NewRand(8602))
		const sid uint32 = 86

		eng := newCutTestEngine(t, clk, sid, walFS, coldFS)
		run1 := makeFenceTestRunID(8611)
		_, err := eng.CreateRecord(ctx, makeFenceTestCreateState(run1, "missing-ckpt-run-1"))
		require.NoError(t, err)
		require.NoError(t, eng.FlushRun(run1))
		_, err = eng.ReclaimWAL(0)
		require.NoError(t, err)
		require.NoError(t, eng.Close())

		// Remove run.ckpt while WAL retains checkpoint > 1.
		require.NoError(t, removeRunCheckpoint(coldFS))
		hasCkpt, err := installmarker.HasNamed(coldFS, RunCkptFileName)
		require.NoError(t, err)
		require.False(t, hasCkpt)

		// Reopen must NOT trust wal.ckpt; it must report covered=0 and require catchup.
		re := newCutTestEngine(t, clk, sid, walFS, coldFS)
		defer func() { _ = re.Close() }()
		require.True(t, re.NeedsCatchup(), "missing run.ckpt with WAL checkpoint > 1 must require catchup")
		require.True(t, re.IsFenced(), "shard requiring catchup must remain fenced")
		hasMarker, err := installmarker.Has(coldFS)
		require.NoError(t, err)
		require.True(t, hasMarker, "missing run.ckpt catchup must persist install.inprogress")
	})

	t.Run("WipedDataVolumeWithRetainedWALRequiresCatchup", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_767_700_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(8701))
		coldFS := sim.NewSimFS(sim.NewRand(8702))
		const sid uint32 = 87

		eng := newCutTestEngine(t, clk, sid, walFS, coldFS)
		run1 := makeFenceTestRunID(8711)
		_, err := eng.CreateRecord(ctx, makeFenceTestCreateState(run1, "wiped-vol-run-1"))
		require.NoError(t, err)
		require.NoError(t, eng.FlushRun(run1))
		_, err = eng.ReclaimWAL(0)
		require.NoError(t, err)

		// Write a second run after checkpoint so WAL has records past checkpoint too.
		run2 := makeFenceTestRunID(8712)
		_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(run2, "wiped-vol-run-2"))
		require.NoError(t, err)
		require.NoError(t, eng.Close())

		// Simulate complete data-volume loss: fresh empty coldFS (no cold blocks, no run.ckpt)
		// while walFS still retains checkpoint > 1.
		freshColdFS := sim.NewSimFS(sim.NewRand(8703))
		re := newCutTestEngine(t, clk, sid, walFS, freshColdFS)
		defer func() { _ = re.Close() }()

		require.True(t, re.NeedsCatchup(), "wiped data volume with WAL checkpoint > 1 must refuse to open healthy and require catchup")
		require.True(t, re.IsFenced(), "shard with wiped data volume must stay fenced until snapshot install")
		hasMarker, err := installmarker.Has(freshColdFS)
		require.NoError(t, err)
		require.True(t, hasMarker, "wiped data volume recovery must persist install.inprogress")
	})
}
