package engine

import (
	"context"
	"errors"
	"io"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// a run shard with a latched cold read error installs a snapshot with cold
// blocks and is healthy after.  if the block chunks fail on the latched
// error, the shard never leaves catchup.
func TestRunUnhealthyShardInstallsSnapshotWithBlocks(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_910_000, 0))
	prim := newCutTestEngine(t, clk, 73, sim.NewSimFS(sim.NewRand(7401)), sim.NewSimFS(sim.NewRand(7402)))
	defer func() { _ = prim.Close() }()
	primRun := makeFenceTestRunID(7403)
	_, err := prim.CreateRecord(ctx, makeFenceTestCreateState(primRun, "prim"))
	require.NoError(t, err)
	require.NoError(t, prim.FlushRun(primRun))
	require.NoError(t, prim.SealActiveColdBlock())
	snapLSN := prim.DurableLSN()
	snap, err := prim.PinCatchupSnapshotUpTo(snapLSN)
	require.NoError(t, err)
	defer snap.Unpin()
	require.NotEmpty(t, snap.ColdBlocks)

	follCold := sim.NewSimFS(sim.NewRand(7405))
	foll := newCutTestEngine(t, clk, 73, sim.NewSimFS(sim.NewRand(7404)), follCold)
	defer func() { _ = foll.Close() }()
	follRun := makeFenceTestRunID(7406)
	_, err = foll.CreateRecord(ctx, makeFenceTestCreateState(follRun, "foll"))
	require.NoError(t, err)
	require.NoError(t, foll.FlushRun(follRun))
	require.NoError(t, foll.SealActiveColdBlock())
	follCold.InjectPermanentReadError(syscall.EIO)
	_, err = foll.LoadSections(ctx, follRun, record.SectionMeta)
	require.ErrorIs(t, err, syscall.EIO)
	follCold.ClearFaults()
	require.ErrorIs(t, foll.UnhealthyError(), syscall.EIO)

	_, _, _, err = foll.Fence()
	require.NoError(t, err)
	require.NoError(t, foll.WipeColdAndAuxForInstall())
	copyPinnedSnapshotForTest(t, prim, snap, foll)
	_, _, _, prefixHash := prim.WALState()
	require.NoError(t, foll.ResetFromColdSnapshot(1, snapLSN, prefixHash))
	require.NoError(t, foll.UnhealthyError())
	require.False(t, foll.NeedsCatchup())
	ok, err := foll.RecordExists(ctx, primRun)
	require.NoError(t, err)
	require.True(t, ok)
}

// a cold block chunk outside a snapshot install is refused.  it would write
// into the live cold directory of the shard.
func TestRunColdBlockChunkNeedsInstall(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_910_000, 0))
	e := newCutTestEngine(t, clk, 74, sim.NewSimFS(sim.NewRand(7411)), sim.NewSimFS(sim.NewRand(7412)))
	defer func() { _ = e.Close() }()
	require.ErrorIs(t, e.WriteColdBlockChunk("blk-000001.dat", 0, []byte("x")), errRunInstallNotActive)
	require.ErrorIs(t, e.FinalizeColdBlock("blk-000001.dat"), errRunInstallNotActive)
	require.ErrorIs(t, e.FinalizeColdBlockWithChecksum("blk-000001.dat", 0), errRunInstallNotActive)
}

// copyPinnedSnapshotForTest copies the cold blocks and run.cut of snap from
// src into dst through the install API, as catchup does.
func copyPinnedSnapshotForTest(t *testing.T, src *Engine, snap *CatchupSnapshot, dst *Engine) {
	t.Helper()
	for _, blk := range snap.ColdBlocks {
		buf := make([]byte, blk.Size)
		var off int64
		for off < blk.Size {
			n, rErr := src.ReadSnapshotChunkForPin(snap.PinID, blk.Filename, off, buf[off:])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				require.NoError(t, rErr)
			}
			if n == 0 {
				break
			}
			off += int64(n)
		}
		require.NoError(t, dst.WriteColdBlockChunk(blk.Filename, 0, buf[:off]))
		require.NoError(t, dst.FinalizeColdBlockWithChecksum(blk.Filename, snap.Checksums[blk.Filename]))
	}
	dst.CopyRunCutForTest(t, snap)
}

// a file in the cold directory that only looks like a block file stays after
// the install wipe, because the cold store ignores it.  the install must not
// count it against the run.cut block count, or every install fails.
func TestRunInstallIgnoresForeignBlockLikeFile(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_910_000, 0))
	prim := newCutTestEngine(t, clk, 75, sim.NewSimFS(sim.NewRand(7421)), sim.NewSimFS(sim.NewRand(7422)))
	defer func() { _ = prim.Close() }()
	id := makeFenceTestRunID(7423)
	_, err := prim.CreateRecord(ctx, makeFenceTestCreateState(id, "prim"))
	require.NoError(t, err)
	require.NoError(t, prim.FlushRun(id))
	require.NoError(t, prim.SealActiveColdBlock())
	snapLSN := prim.DurableLSN()
	snap, err := prim.PinCatchupSnapshotUpTo(snapLSN)
	require.NoError(t, err)
	defer snap.Unpin()
	require.NotEmpty(t, snap.ColdBlocks)

	follCold := sim.NewSimFS(sim.NewRand(7425))
	f, err := follCold.Open("blk-backup.dat")
	require.NoError(t, err)
	_, err = f.Pwrite([]byte("not a block"), 0)
	require.NoError(t, err)
	require.NoError(t, f.Fdatasync())
	require.NoError(t, f.Close())
	require.NoError(t, follCold.SyncDir())

	foll := newCutTestEngine(t, clk, 75, sim.NewSimFS(sim.NewRand(7424)), follCold)
	defer func() { _ = foll.Close() }()
	_, _, _, err = foll.Fence()
	require.NoError(t, err)
	require.NoError(t, foll.WipeColdAndAuxForInstall())
	copyPinnedSnapshotForTest(t, prim, snap, foll)
	_, _, _, prefixHash := prim.WALState()
	require.NoError(t, foll.ResetFromColdSnapshot(1, snapLSN, prefixHash))
	ok, err := foll.RecordExists(ctx, id)
	require.NoError(t, err)
	require.True(t, ok)
}

// a snapshot pinned at snapLSN 0 installs on a follower although the primary
// flushed and sealed a cold block before the pin.  the blocks contain runs
// above snapLSN 0, and an install with them fails the run.cut check.
func TestRunSnapshotAtLSNZeroPinsNoBlocks(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_910_000, 0))
	prim := newCutTestEngine(t, clk, 76, sim.NewSimFS(sim.NewRand(7431)), sim.NewSimFS(sim.NewRand(7432)))
	defer func() { _ = prim.Close() }()
	id := makeFenceTestRunID(7433)
	_, err := prim.CreateRecord(ctx, makeFenceTestCreateState(id, "prim"))
	require.NoError(t, err)
	require.NoError(t, prim.FlushRun(id))
	require.NoError(t, prim.SealActiveColdBlock())
	snap, err := prim.PinCatchupSnapshotUpTo(0)
	require.NoError(t, err)
	defer snap.Unpin()
	require.Empty(t, snap.ColdBlocks)

	foll := newCutTestEngine(t, clk, 76, sim.NewSimFS(sim.NewRand(7434)), sim.NewSimFS(sim.NewRand(7435)))
	defer func() { _ = foll.Close() }()
	_, _, _, err = foll.Fence()
	require.NoError(t, err)
	require.NoError(t, foll.WipeColdAndAuxForInstall())
	copyPinnedSnapshotForTest(t, prim, snap, foll)
	require.NoError(t, foll.ResetFromColdSnapshot(1, 0, 0))
	require.False(t, foll.NeedsCatchup())
	ok, err := foll.RecordExists(ctx, id)
	require.NoError(t, err)
	require.False(t, ok, "a run above snapLSN 0 is readable before WAL replay")
}

// TestRunInstallGuardRunCut verifies WriteRunCutChunk and FinalizeRunCut
// enforce checkInstallChunkWrite: reject non-installing shards, reject
// WAL-halted shards, and allow cold-halted shards during an active install.
func TestRunInstallGuardRunCut(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_920_000, 0))
	cut := encodeRunSnapshotCut(runSnapshotCut{ShardID: 78, SnapLSN: 1, MaxFlushedLSN: 1, BlockCount: 0})
	cutCRC := crc32cForTest(cut)

	t.Run("non_installing_rejected", func(t *testing.T) {
		e := newCutTestEngine(t, clk, 78, sim.NewSimFS(sim.NewRand(7801)), sim.NewSimFS(sim.NewRand(7802)))
		defer func() { _ = e.Close() }()
		require.ErrorIs(t, e.WriteRunCutChunk(0, cut), errRunInstallNotActive)
		require.ErrorIs(t, e.FinalizeRunCut(cutCRC), errRunInstallNotActive)
	})

	t.Run("wal_halted_rejected_during_install", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(7811))
		coldFS := sim.NewSimFS(sim.NewRand(7812))
		e := newCutTestEngine(t, clk, 78, walFS, coldFS)
		defer func() { _ = e.Close() }()

		_, _, _, err := e.Fence()
		require.NoError(t, err)
		require.NoError(t, e.WipeColdAndAuxForInstall())

		// Halt the WAL while install is active.
		walFS.InjectPermanentWriteError(syscall.EIO)
		_ = e.rt.AppendShardReset(1, 1, 0x1234)
		require.True(t, e.rt.WALHalted(), "WAL must be halted after write EIO")

		require.ErrorIs(t, e.WriteRunCutChunk(0, cut), shard.ErrWALHalted)
		require.ErrorIs(t, e.FinalizeRunCut(cutCRC), shard.ErrWALHalted)
	})

	t.Run("cold_halted_accepted_during_install", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(7821))
		coldFS := sim.NewSimFS(sim.NewRand(7822))
		e := newCutTestEngine(t, clk, 78, walFS, coldFS)
		defer func() { _ = e.Close() }()

		runID := makeFenceTestRunID(7823)
		_, err := e.CreateRecord(ctx, makeFenceTestCreateState(runID, "cold-halt"))
		require.NoError(t, err)
		require.NoError(t, e.FlushRun(runID))
		require.NoError(t, e.SealActiveColdBlock())

		// Latch a cold read error, then clear disk fault so install can recover.
		coldFS.InjectPermanentReadError(syscall.EIO)
		_, err = e.LoadSections(ctx, runID, record.SectionMeta)
		require.ErrorIs(t, err, syscall.EIO)
		coldFS.ClearFaults()
		require.ErrorIs(t, e.UnhealthyError(), syscall.EIO)

		_, _, _, err = e.Fence()
		require.NoError(t, err)
		require.NoError(t, e.WipeColdAndAuxForInstall())
		require.NoError(t, e.WriteRunCutChunk(0, cut))
		require.NoError(t, e.FinalizeRunCut(cutCRC))
	})
}
