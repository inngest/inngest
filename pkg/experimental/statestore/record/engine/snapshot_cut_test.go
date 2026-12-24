package engine

import (
	"context"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// CopyRunCutForTest copies the run.cut file of snap into e, as catchup does
// with the SnapshotFamilyAux file.
func (e *Engine) CopyRunCutForTest(t testing.TB, snap *CatchupSnapshot) {
	t.Helper()
	if err := e.WriteRunCutChunk(0, snap.Cut); err != nil {
		t.Fatalf("WriteRunCutChunk: %v", err)
	}
	if err := e.FinalizeRunCut(snap.CutChecksum); err != nil {
		t.Fatalf("FinalizeRunCut: %v", err)
	}
}

// WriteRunCutForTest writes run.cut for an install that does not come from a
// snapshot pin.  the block count is the number of block files in the cold
// directory of e.
func (e *Engine) WriteRunCutForTest(t testing.TB, snapLSN, maxFlushedLSN uint64) {
	t.Helper()
	n, err := countColdBlockFiles(e.coldFS)
	if err != nil {
		t.Fatalf("count cold block files: %v", err)
	}
	var digest uint64
	if e.cold != nil && n > 0 {
		digest = e.cold.SegmentsDigest()
	}
	cut := encodeRunSnapshotCut(runSnapshotCut{
		ShardID:        e.shardID,
		SnapLSN:        snapLSN,
		MaxFlushedLSN:  maxFlushedLSN,
		BlockCount:     uint32(n),
		SegmentsDigest: digest,
	})
	if err := e.WriteRunCutChunk(0, cut); err != nil {
		t.Fatalf("WriteRunCutChunk: %v", err)
	}
	if err := e.FinalizeRunCut(crc32cForTest(cut)); err != nil {
		t.Fatalf("FinalizeRunCut: %v", err)
	}
}

func crc32cForTest(b []byte) uint32 {
	return crc32.Checksum(b, runSnapCRC32Table)
}

func copySimFSForCutTest(t *testing.T, src *sim.SimFS, seed uint64, skip func(string) bool) *sim.SimFS {
	t.Helper()
	dst := sim.NewSimFS(sim.NewRand(seed))
	for name, data := range src.DurableSnapshot() {
		if strings.HasSuffix(name, ".lock") || (skip != nil && skip(name)) {
			continue
		}
		f, err := dst.Open(name)
		require.NoError(t, err)
		_, err = f.Pwrite(data, 0)
		require.NoError(t, err)
		require.NoError(t, f.Fdatasync())
		require.NoError(t, f.Close())
	}
	require.NoError(t, dst.SyncDir())
	return dst
}

// newCutTestEngine opens a run engine with its own WAL and the given cold
// directory.
func newCutTestEngine(t *testing.T, clk *sim.SimClock, shardID uint32, walFS, coldFS *sim.SimFS) *Engine {
	t.Helper()
	eng, err := New(
		WithShardID(shardID),
		WithClock(clk),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	return eng
}

// copyColdBlocksForCutTest copies every block file of src into the cold
// directory of dst through the install API.  it does not copy run.cut.
func copyColdBlocksForCutTest(t *testing.T, srcCold *sim.SimFS, dst *Engine) {
	t.Helper()
	for name, data := range srcCold.DurableSnapshot() {
		if !cold.IsBlockFileName(name) {
			continue
		}
		require.NoError(t, dst.WriteColdBlockChunk(name, 0, data))
		require.NoError(t, dst.FinalizeColdBlock(name))
	}
}

// writeFlushedRunsForCutTest writes and flushes one run for each seed into a
// new engine and returns its cold directory.  run i has flushed LSN i+1.
func writeFlushedRunsForCutTest(t *testing.T, clk *sim.SimClock, shardID uint32, seeds []uint64) *sim.SimFS {
	t.Helper()
	ctx := context.Background()
	coldFS := sim.NewSimFS(sim.NewRand(seeds[0] + 1))
	a := newCutTestEngine(t, clk, shardID, sim.NewSimFS(sim.NewRand(seeds[0]+2)), coldFS)
	for _, s := range seeds {
		id := makeFenceTestRunID(s)
		_, err := a.CreateRecord(ctx, makeFenceTestCreateState(id, "k"))
		require.NoError(t, err)
		require.NoError(t, a.FlushRun(id))
	}
	require.NoError(t, a.SealActiveColdBlock())
	require.Equal(t, uint64(len(seeds)), a.DurableLSN())
	require.NoError(t, a.Close())
	return coldFS
}

// cold blocks with runs flushed at LSN 1..3 are installed for snapLSN 1.  the
// install must fail without run.cut, and with a run.cut whose max flushed LSN
// is under the flushed LSN of a block.  otherwise the follower keeps runs that
// replay does not expect, from a different cut.
func TestRunInstallRejectsColdBlocksOutsideCutFile(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_700_000, 0))
	const shardID = 99
	srcCold := writeFlushedRunsForCutTest(t, clk, shardID, []uint64{99001, 99002, 99003})

	cases := []struct {
		name    string
		cut     func(t *testing.T, b *Engine)
		wantErr bool
	}{
		{
			name:    "missing",
			cut:     func(*testing.T, *Engine) {},
			wantErr: true,
		},
		{
			name: "max_flushed_under_blocks",
			cut: func(t *testing.T, b *Engine) {
				b.WriteRunCutForTest(t, 1, 1)
			},
			wantErr: true,
		},
		{
			name: "wrong_snap_lsn",
			cut: func(t *testing.T, b *Engine) {
				b.WriteRunCutForTest(t, 2, 3)
			},
			wantErr: true,
		},
		{
			name: "wrong_block_count",
			cut: func(t *testing.T, b *Engine) {
				cut := encodeRunSnapshotCut(runSnapshotCut{
					ShardID:        shardID,
					SnapLSN:        1,
					MaxFlushedLSN:  3,
					BlockCount:     7,
					SegmentsDigest: b.cold.SegmentsDigest(),
				})
				require.NoError(t, b.WriteRunCutChunk(0, cut))
				require.NoError(t, b.FinalizeRunCut(crc32cForTest(cut)))
			},
			wantErr: true,
		},
		{
			name: "other_shard",
			cut: func(t *testing.T, b *Engine) {
				n, err := countColdBlockFiles(b.coldFS)
				require.NoError(t, err)
				cut := encodeRunSnapshotCut(runSnapshotCut{
					ShardID:        shardID + 1,
					SnapLSN:        1,
					MaxFlushedLSN:  3,
					BlockCount:     uint32(n),
					SegmentsDigest: b.cold.SegmentsDigest(),
				})
				require.NoError(t, b.WriteRunCutChunk(0, cut))
				require.NoError(t, b.FinalizeRunCut(crc32cForTest(cut)))
			},
			wantErr: true,
		},
		{
			name: "covers_blocks",
			cut: func(t *testing.T, b *Engine) {
				b.WriteRunCutForTest(t, 1, 3)
			},
			wantErr: false,
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newCutTestEngine(t, clk, shardID, sim.NewSimFS(sim.NewRand(9903+uint64(i))), sim.NewSimFS(sim.NewRand(9950+uint64(i))))
			defer func() { _ = b.Close() }()
			_, _, _, err := b.Fence()
			require.NoError(t, err)
			require.NoError(t, b.WipeColdAndAuxForInstall())
			copyColdBlocksForCutTest(t, srcCold, b)
			tc.cut(t, b)
			err = b.ResetFromColdSnapshot(2, 1, 0x1234)
			if !tc.wantErr {
				require.NoError(t, err)
				ok, _ := b.RecordExists(ctx, makeFenceTestRunID(99003))
				require.True(t, ok)
				return
			}
			require.Error(t, err)
			require.True(t, b.NeedsCatchup())
			ok, _ := b.RecordExists(ctx, makeFenceTestRunID(99003))
			require.False(t, ok, "run flushed above the cut is readable after a rejected install")
		})
	}
}

// an empty snapshot at a high LSN installs only with a run.cut for that LSN.
// a restart after the install keeps the shard and its durable LSN.
func TestRunEmptyInstallAtHighLSNNeedsCutFile(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_700_000, 0))
	const snapLSN = 1_000_000
	cases := []struct {
		name    string
		cut     func(t *testing.T, e *Engine)
		wantErr bool
	}{
		{
			name:    "missing",
			cut:     func(*testing.T, *Engine) {},
			wantErr: true,
		},
		{
			name: "previous_lsn",
			cut: func(t *testing.T, e *Engine) {
				e.WriteRunCutForTest(t, snapLSN-1, 0)
			},
			wantErr: true,
		},
		{
			name: "exact",
			cut: func(t *testing.T, e *Engine) {
				e.WriteRunCutForTest(t, snapLSN, 0)
			},
			wantErr: false,
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			walFS := sim.NewSimFS(sim.NewRand(7100 + uint64(i)))
			coldFS := sim.NewSimFS(sim.NewRand(7200 + uint64(i)))
			e := newCutTestEngine(t, clk, 71, walFS, coldFS)
			_, _, _, err := e.Fence()
			require.NoError(t, err)
			require.NoError(t, e.WipeColdAndAuxForInstall())
			tc.cut(t, e)
			err = e.ResetFromColdSnapshot(1, snapLSN, 0x7100)
			if tc.wantErr {
				require.Error(t, err)
				require.True(t, e.NeedsCatchup())
				require.NoError(t, e.Close())
				return
			}
			require.NoError(t, err)
			require.NoError(t, e.Close())

			re := newCutTestEngine(t, clk, 71, walFS, coldFS)
			defer func() { _ = re.Close() }()
			require.False(t, re.NeedsCatchup())
			require.Equal(t, uint64(snapLSN), re.DurableLSN())
		})
	}
}

// shard 0 at snapLSN 0 is the case where a zero run.cut matches every other
// field.  only the presence check rejects an install with no run.cut.
func TestRunEmptyInstallAtLSNZeroNeedsCutFile(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_700_000, 0))
	e := newCutTestEngine(t, clk, 0, sim.NewSimFS(sim.NewRand(7401)), sim.NewSimFS(sim.NewRand(7402)))
	defer func() { _ = e.Close() }()
	_, _, _, err := e.Fence()
	require.NoError(t, err)
	require.NoError(t, e.WipeColdAndAuxForInstall())
	require.Error(t, e.ResetFromColdSnapshot(1, 0, 0))
	require.True(t, e.NeedsCatchup())

	require.NoError(t, e.WipeColdAndAuxForInstall())
	e.WriteRunCutForTest(t, 0, 0)
	require.NoError(t, e.ResetFromColdSnapshot(1, 0, 0))
	require.False(t, e.NeedsCatchup())

	// the wipe of the next install deletes the run.cut of this install.
	_, _, _, err = e.Fence()
	require.NoError(t, err)
	require.NoError(t, e.WipeColdAndAuxForInstall())
	require.Error(t, e.ResetFromColdSnapshot(1, 0, 0))
	require.True(t, e.NeedsCatchup())
}

// runWALLossAfterInstallForTest installs an empty snapshot at LSN 5 with the
// given run.cut, writes four runs, and flushes them to cold.  it then reopens
// the shard with a copy of the WAL taken after the first two runs.  the cold
// files contain runs at LSN 8 and 9, which the reopened WAL does not contain.
func runWALLossAfterInstallForTest(t *testing.T, seed uint64, cut func(t *testing.T, e *Engine), afterClose func(coldFS *sim.SimFS)) (*Engine, []uint64) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_800_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 1))

	eng := newCutTestEngine(t, clk, 61, walFS, coldFS)
	_, _, _, err := eng.Fence()
	require.NoError(t, err)
	require.NoError(t, eng.WipeColdAndAuxForInstall())
	const snapLSN = 5
	cut(t, eng)
	require.NoError(t, eng.ResetFromColdSnapshot(1, snapLSN, 0x6101))
	require.False(t, eng.NeedsCatchup())
	eng.Unfence(1)

	runs := []uint64{6100, 6101, 6102, 6103}
	for _, s := range runs[:2] {
		_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(s), "w"))
		require.NoError(t, err)
	}
	walDur := eng.DurableLSN()
	require.Equal(t, uint64(snapLSN+2), walDur)
	lostWAL := copySimFSForCutTest(t, walFS, seed+2, nil)

	for _, s := range runs[2:] {
		_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(s), "w"))
		require.NoError(t, err)
	}
	for _, s := range runs {
		require.NoError(t, eng.FlushRun(makeFenceTestRunID(s)))
	}
	require.NoError(t, eng.SealActiveColdBlock())
	require.Greater(t, eng.coldMaxFlushedLSN.Load(), walDur)
	require.NoError(t, eng.Close())
	if afterClose != nil {
		afterClose(coldFS)
	}

	reopened, err := New(
		WithShardID(61),
		WithClock(clk),
		WithWALStore(lostWAL),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	return reopened, runs
}

// a node installs a snapshot, takes writes, and flushes runs to cold.  then
// its WAL loses records that the cold files already contain.  the RecShardReset
// record from the install is still in the WAL.  startup must quarantine the
// cold files, because they are above the max flushed LSN in run.cut and the
// WAL can no longer replay the history they contain.
func TestRunWALLossAfterInstallQuarantinesColdAheadOfWAL(t *testing.T) {
	ctx := context.Background()
	reopened, runs := runWALLossAfterInstallForTest(t, 6101, func(t *testing.T, e *Engine) {
		e.WriteRunCutForTest(t, 5, 0)
	}, nil)
	defer func() { _ = reopened.Close() }()
	ok, _ := reopened.RecordExists(ctx, makeFenceTestRunID(runs[3]))
	require.True(t, reopened.NeedsCatchup(), "cold files ahead of the WAL were kept")
	require.False(t, ok)
}

// run.cut bounds the cold data that startup keeps above the WAL after an
// install.  a damaged or missing run.cut quarantines the shard.  a valid
// run.cut that covers the local flushes keeps them, which is the known
// limitation at runShardAdapter.MaxPersistedLSN.
func TestRunWALLossAfterInstallCutFileBoundsCap(t *testing.T) {
	ctx := context.Background()
	coverAll := func(t *testing.T, e *Engine) {
		e.WriteRunCutForTest(t, 5, 100)
	}
	cases := []struct {
		name           string
		afterClose     func(coldFS *sim.SimFS)
		wantQuarantine bool
	}{
		{
			name: "damaged",
			afterClose: func(coldFS *sim.SimFS) {
				f, err := coldFS.Open(runCutFileName)
				require.NoError(t, err)
				_, err = f.Pwrite([]byte{0xff}, 12)
				require.NoError(t, err)
				require.NoError(t, f.Fdatasync())
				require.NoError(t, f.Close())
			},
			wantQuarantine: true,
		},
		{
			name: "missing",
			afterClose: func(coldFS *sim.SimFS) {
				require.NoError(t, coldFS.Remove(runCutFileName))
				require.NoError(t, coldFS.SyncDir())
			},
			wantQuarantine: true,
		},
		{
			name: "other_snap_lsn",
			afterClose: func(coldFS *sim.SimFS) {
				cut := encodeRunSnapshotCut(runSnapshotCut{
					ShardID:       61,
					SnapLSN:       4,
					MaxFlushedLSN: 100,
				})
				f, err := coldFS.Open(runCutFileName)
				require.NoError(t, err)
				_, err = f.Pwrite(cut, 0)
				require.NoError(t, err)
				require.NoError(t, f.Fdatasync())
				require.NoError(t, f.Close())
			},
			wantQuarantine: true,
		},
		{
			name: "other_shard",
			afterClose: func(coldFS *sim.SimFS) {
				cut := encodeRunSnapshotCut(runSnapshotCut{
					ShardID:       62,
					SnapLSN:       5,
					MaxFlushedLSN: 100,
				})
				f, err := coldFS.Open(runCutFileName)
				require.NoError(t, err)
				_, err = f.Pwrite(cut, 0)
				require.NoError(t, err)
				require.NoError(t, f.Fdatasync())
				require.NoError(t, f.Close())
			},
			wantQuarantine: true,
		},
		{
			name:           "valid_covers_flushes",
			wantQuarantine: false,
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reopened, runs := runWALLossAfterInstallForTest(t, 6200+uint64(i)*10, coverAll, tc.afterClose)
			defer func() { _ = reopened.Close() }()
			require.Equal(t, tc.wantQuarantine, reopened.NeedsCatchup())
			ok, _ := reopened.RecordExists(ctx, makeFenceTestRunID(runs[3]))
			require.Equal(t, !tc.wantQuarantine, ok)
		})
	}
}

// a run flush can write its block before the pin and advance
// coldMaxFlushedLSN after the pin.  run.cut must still cover that run, or the
// follower rejects the snapshot and catchup never completes.
func TestRunSnapshotCutCoversFlushInProgressAtPin(t *testing.T) {
	cases := []struct {
		name  string
		flush func(e *Engine, id ulid.ULID) error
	}{
		{
			name: "single",
			flush: func(e *Engine, id ulid.ULID) error {
				return e.FlushRun(id)
			},
		},
		{
			name: "batch",
			flush: func(e *Engine, _ ulid.ULID) error {
				_, err := e.DrainBufferedHotRuns(context.Background(), nil)
				return err
			},
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
			seed := 7300 + uint64(i)*10
			prim := newCutTestEngine(t, clk, 72, sim.NewSimFS(sim.NewRand(seed+1)), sim.NewSimFS(sim.NewRand(seed+2)))
			defer func() { _ = prim.Close() }()
			ids := []ulid.ULID{makeFenceTestRunID(seed), makeFenceTestRunID(seed + 1)}
			_, err := prim.CreateRecord(ctx, makeFenceTestCreateState(ids[0], "p"))
			require.NoError(t, err)
			require.NoError(t, prim.FlushRun(ids[0]))
			_, err = prim.CreateRecord(ctx, makeFenceTestCreateState(ids[1], "p"))
			require.NoError(t, err)
			snapLSN := prim.DurableLSN()

			var (
				once sync.Once
				snap *CatchupSnapshot
				pErr error
			)
			sim.SetPointHook(func(point string) {
				if point != "record.flush.after_cold_write" {
					return
				}
				once.Do(func() {
					done := make(chan struct{})
					go func() {
						defer close(done)
						snap, pErr = prim.PinCatchupSnapshotUpTo(snapLSN)
					}()
					<-done
				})
			})
			err = tc.flush(prim, ids[1])
			sim.SetPointHook(nil)
			require.NoError(t, err)
			require.NoError(t, pErr)
			require.NotNil(t, snap)
			defer snap.Unpin()
			cut, err := decodeRunSnapshotCut(snap.Cut)
			require.NoError(t, err)
			require.GreaterOrEqual(t, cut.MaxFlushedLSN, uint64(2), "run.cut misses a run flushed before the pin")

			foll := newCutTestEngine(t, clk, 72, sim.NewSimFS(sim.NewRand(seed+3)), sim.NewSimFS(sim.NewRand(seed+4)))
			defer func() { _ = foll.Close() }()
			_, _, _, err = foll.Fence()
			require.NoError(t, err)
			require.NoError(t, foll.WipeColdAndAuxForInstall())
			for _, blk := range snap.ColdBlocks {
				buf := make([]byte, blk.Size)
				var off int64
				for off < blk.Size {
					n, rErr := prim.ReadSnapshotChunkForPin(snap.PinID, blk.Filename, off, buf[off:])
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						require.NoError(t, rErr)
					}
					if n == 0 {
						break
					}
					off += int64(n)
				}
				require.NoError(t, foll.WriteColdBlockChunk(blk.Filename, 0, buf[:off]))
				require.NoError(t, foll.FinalizeColdBlockWithChecksum(blk.Filename, snap.Checksums[blk.Filename]))
			}
			foll.CopyRunCutForTest(t, snap)
			_, _, _, prefixHash := prim.WALState()
			require.NoError(t, foll.ResetFromColdSnapshot(1, snapLSN, prefixHash))
		})
	}
}

// shortPreadAndSyncFaultFS wraps *sim.SimFS to cap Pread chunk lengths on
// run.cut and optionally inject Fdatasync or SyncDir errors on run.cut.
type shortPreadAndSyncFaultFS struct {
	*sim.SimFS
	maxPread      int
	failFdatasync error
	failSyncDir   error
	mu            sync.Mutex
}

func (fs *shortPreadAndSyncFaultFS) Open(name string) (sys.File, error) {
	f, err := fs.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	if name != runCutFileName {
		return f, nil
	}
	return &shortPreadAndSyncFaultFile{File: f, parent: fs}, nil
}

func (fs *shortPreadAndSyncFaultFS) SyncDir() error {
	fs.mu.Lock()
	err := fs.failSyncDir
	fs.failSyncDir = nil
	fs.mu.Unlock()
	if err != nil {
		return err
	}
	return fs.SimFS.SyncDir()
}

type shortPreadAndSyncFaultFile struct {
	sys.File
	parent *shortPreadAndSyncFaultFS
}

func (f *shortPreadAndSyncFaultFile) Pread(p []byte, off int64) (int, error) {
	f.parent.mu.Lock()
	capN := f.parent.maxPread
	f.parent.mu.Unlock()
	if capN > 0 && len(p) > capN {
		p = p[:capN]
	}
	return f.File.Pread(p, off)
}

func (f *shortPreadAndSyncFaultFile) Fdatasync() error {
	f.parent.mu.Lock()
	err := f.parent.failFdatasync
	f.parent.failFdatasync = nil
	f.parent.mu.Unlock()
	if err != nil {
		return err
	}
	return f.File.Fdatasync()
}

func TestRunSnapshotCutAbortDeletesCutAndZeroesIntent(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_950_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7501))
	coldFS := sim.NewSimFS(sim.NewRand(7502))
	eng := newCutTestEngine(t, clk, 75, walFS, coldFS)
	defer func() { _ = eng.Close() }()

	_, _, _, err := eng.Fence()
	require.NoError(t, err)
	require.NoError(t, eng.WipeColdAndAuxForInstall())
	eng.WriteRunCutForTest(t, 10, 10)
	// Simulate stale coldFlushIntentLSN remaining set before abort.
	eng.coldFlushIntentLSN.Store(99)

	hasCut, err := installmarker.HasNamed(coldFS, runCutFileName)
	require.NoError(t, err)
	require.True(t, hasCut, "run.cut must exist before AbortSnapshotInstall")

	eng.AbortSnapshotInstall()

	require.True(t, eng.NeedsCatchup())
	require.Zero(t, eng.coldFlushIntentLSN.Load(), "AbortSnapshotInstall must zero coldFlushIntentLSN")
	hasCut, err = installmarker.HasNamed(coldFS, runCutFileName)
	require.NoError(t, err)
	require.False(t, hasCut, "AbortSnapshotInstall must remove run.cut")
	hasMarker, err := installmarker.Has(coldFS)
	require.NoError(t, err)
	require.True(t, hasMarker, "AbortSnapshotInstall must keep install.inprogress")
}

func TestRunSnapshotCutFinalizeShortPreadTruncatedAndCleanup(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_960_000, 0))

	t.Run("offset_overflow_rejected", func(t *testing.T) {
		eng := newCutTestEngine(t, clk, 77, sim.NewSimFS(sim.NewRand(7701)), sim.NewSimFS(sim.NewRand(7702)))
		defer func() { _ = eng.Close() }()
		_, _, _, err := eng.Fence()
		require.NoError(t, err)
		require.NoError(t, eng.WipeColdAndAuxForInstall())

		err = eng.WriteRunCutChunk(math.MaxInt64, []byte("abcd"))
		require.ErrorIs(t, err, cold.ErrInvalidColdLoc, "int64 overflow in WriteRunCutChunk must be rejected")
		err = eng.WriteRunCutChunk(-1, []byte("a"))
		require.ErrorIs(t, err, cold.ErrInvalidColdLoc)
		err = eng.WriteRunCutChunk(runCutFileSize, []byte("a"))
		require.ErrorIs(t, err, cold.ErrInvalidColdLoc)
	})

	t.Run("short_pread_succeeds_in_loop", func(t *testing.T) {
		rawCold := sim.NewSimFS(sim.NewRand(7712))
		faultCold := &shortPreadAndSyncFaultFS{SimFS: rawCold, maxPread: 128}
		eng, err := New(
			WithShardID(77),
			WithClock(clk),
			WithWALStore(sim.NewSimFS(sim.NewRand(7711))),
			WithColdStore(faultCold),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		_, _, _, err = eng.Fence()
		require.NoError(t, err)
		require.NoError(t, eng.WipeColdAndAuxForInstall())

		cut := encodeRunSnapshotCut(runSnapshotCut{ShardID: 77, SnapLSN: 5, MaxFlushedLSN: 5, BlockCount: 0})
		require.NoError(t, eng.WriteRunCutChunk(0, cut))
		require.NoError(t, eng.FinalizeRunCut(crc32cForTest(cut)), "FinalizeRunCut must read all 4096 bytes across short Preads")
	})

	t.Run("truncated_file_rejected_and_removed", func(t *testing.T) {
		rawCold := sim.NewSimFS(sim.NewRand(7722))
		eng := newCutTestEngine(t, clk, 77, sim.NewSimFS(sim.NewRand(7721)), rawCold)
		defer func() { _ = eng.Close() }()
		_, _, _, err := eng.Fence()
		require.NoError(t, err)
		require.NoError(t, eng.WipeColdAndAuxForInstall())

		partial := encodeRunSnapshotCut(runSnapshotCut{ShardID: 77, SnapLSN: 5, MaxFlushedLSN: 5})[:512]
		require.NoError(t, eng.WriteRunCutChunk(0, partial))
		// Even if expectedCRC32C matches the truncated 512 bytes, FinalizeRunCut
		// MUST reject non-4096 size and remove run.cut!
		err = eng.FinalizeRunCut(crc32cForTest(partial))
		require.ErrorIs(t, err, cold.ErrCorruptData, "truncated run.cut must fail FinalizeRunCut even with matching CRC")
		hasCut, hErr := installmarker.HasNamed(rawCold, runCutFileName)
		require.NoError(t, hErr)
		require.False(t, hasCut, "truncated run.cut must be removed on rejection")
	})

	t.Run("corrupt_header_with_matching_crc_rejected_and_removed", func(t *testing.T) {
		rawCold := sim.NewSimFS(sim.NewRand(7732))
		eng := newCutTestEngine(t, clk, 77, sim.NewSimFS(sim.NewRand(7731)), rawCold)
		defer func() { _ = eng.Close() }()
		_, _, _, err := eng.Fence()
		require.NoError(t, err)
		require.NoError(t, eng.WipeColdAndAuxForInstall())

		bad := make([]byte, runCutFileSize)
		copy(bad[0:4], []byte("BAD!"))
		require.NoError(t, eng.WriteRunCutChunk(0, bad))
		err = eng.FinalizeRunCut(crc32cForTest(bad))
		require.ErrorIs(t, err, cold.ErrCorruptData, "corrupt run.cut header must fail FinalizeRunCut")
		hasCut, hErr := installmarker.HasNamed(rawCold, runCutFileName)
		require.NoError(t, hErr)
		require.False(t, hasCut, "corrupt run.cut must be removed on rejection")
	})

	t.Run("fdatasync_failure_removes_run_cut", func(t *testing.T) {
		rawCold := sim.NewSimFS(sim.NewRand(7742))
		faultCold := &shortPreadAndSyncFaultFS{SimFS: rawCold}
		eng, err := New(
			WithShardID(77),
			WithClock(clk),
			WithWALStore(sim.NewSimFS(sim.NewRand(7741))),
			WithColdStore(faultCold),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		_, _, _, err = eng.Fence()
		require.NoError(t, err)
		require.NoError(t, eng.WipeColdAndAuxForInstall())

		cut := encodeRunSnapshotCut(runSnapshotCut{ShardID: 77, SnapLSN: 5, MaxFlushedLSN: 5})
		require.NoError(t, eng.WriteRunCutChunk(0, cut))
		faultCold.mu.Lock()
		faultCold.failFdatasync = syscall.EIO
		faultCold.mu.Unlock()

		err = eng.FinalizeRunCut(crc32cForTest(cut))
		require.ErrorIs(t, err, syscall.EIO)
		hasCut, hErr := installmarker.HasNamed(rawCold, runCutFileName)
		require.NoError(t, hErr)
		require.False(t, hasCut, "run.cut must be removed when Fdatasync fails")
	})
}

func TestRunSnapshotCutCanUnfencePrimary(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_970_000, 0))
	eng := newCutTestEngine(t, clk, 79, sim.NewSimFS(sim.NewRand(7901)), sim.NewSimFS(sim.NewRand(7902)))
	defer func() { _ = eng.Close() }()

	adapter := &runShardAdapter{eng: eng}
	require.NoError(t, (&runShardAdapter{}).CanUnfencePrimary(0))

	eng.coldMaxFlushedLSN.Store(10)
	require.NoError(t, adapter.CanUnfencePrimary(10))
	require.NoError(t, adapter.CanUnfencePrimary(11))
	err := adapter.CanUnfencePrimary(9)
	require.ErrorIs(t, err, shard.ErrNeedsCatchup)
}

// TestRunInstallRejectsSegmentsDigestMismatch verifies that verifyColdSnapshotCutLocked
// fails closed when run.cut's SegmentsDigest disagrees with the installed coldlog
// segments even when ShardID, SnapLSN, MaxFlushedLSN, and BlockCount all match.
func TestRunInstallRejectsSegmentsDigestMismatch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_980_000, 0))
	const shardID = 88

	prim := newCutTestEngine(t, clk, shardID, sim.NewSimFS(sim.NewRand(8801)), sim.NewSimFS(sim.NewRand(8802)))
	defer func() { _ = prim.Close() }()

	id := makeFenceTestRunID(8803)
	_, err := prim.CreateRecord(ctx, makeFenceTestCreateState(id, "digest-test"))
	require.NoError(t, err)
	require.NoError(t, prim.FlushRun(id))
	require.NoError(t, prim.SealActiveColdBlock())

	term, snapLSN, _, prefixHash := prim.WALState()
	require.Greater(t, snapLSN, uint64(0))
	snap, err := prim.PinCatchupSnapshotUpTo(snapLSN)
	require.NoError(t, err)
	defer snap.Unpin()
	require.NotEmpty(t, snap.ColdBlocks)

	decodedCut, err := decodeRunSnapshotCut(snap.Cut)
	require.NoError(t, err)
	require.NotZero(t, decodedCut.SegmentsDigest)

	follCold := sim.NewSimFS(sim.NewRand(8805))
	foll := newCutTestEngine(t, clk, shardID, sim.NewSimFS(sim.NewRand(8804)), follCold)
	defer func() { _ = foll.Close() }()

	_, _, _, err = foll.Fence()
	require.NoError(t, err)
	require.NoError(t, foll.WipeColdAndAuxForInstall())

	// Install valid segments from primary.
	for _, blk := range snap.ColdBlocks {
		buf := make([]byte, blk.Size)
		var off int64
		for off < blk.Size {
			n, rErr := prim.ReadSnapshotChunkForPin(snap.PinID, blk.Filename, off, buf[off:])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				require.NoError(t, rErr)
			}
			if n == 0 {
				break
			}
			off += int64(n)
		}
		require.NoError(t, foll.WriteColdBlockChunk(blk.Filename, 0, buf[:off]))
		require.NoError(t, foll.FinalizeColdBlockWithChecksum(blk.Filename, snap.Checksums[blk.Filename]))
	}

	// Tamper ONLY SegmentsDigest in run.cut while keeping ShardID, SnapLSN,
	// MaxFlushedLSN, and BlockCount exact.
	tampered := decodedCut
	tampered.SegmentsDigest ^= 1
	tamperedBytes := encodeRunSnapshotCut(tampered)
	require.NoError(t, foll.WriteRunCutChunk(0, tamperedBytes))
	require.NoError(t, foll.FinalizeRunCut(crc32cForTest(tamperedBytes)))

	err = foll.ResetFromColdSnapshot(term, snapLSN, prefixHash)
	require.ErrorIs(t, err, cold.ErrCorruptData, "SegmentsDigest mismatch must be rejected by verifyColdSnapshotCutLocked")
	require.True(t, foll.NeedsCatchup(), "NeedsCatchup must remain latched on SegmentsDigest mismatch")
	hasMarker, mErr := installmarker.Has(follCold)
	require.NoError(t, mErr)
	require.True(t, hasMarker, "install.inprogress must remain on disk on SegmentsDigest mismatch")
}
