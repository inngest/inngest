package shard

import (
	"context"
	"errors"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// markerSyncFaultFS wraps *sim.SimFS to inject EIO on SyncDir/marker writes
// after an unlink of install.inprogress, simulating the crash/EIO
// window where installmarker.Remove unlinks the file and then fails SyncDir.
type markerSyncFaultFS struct {
	*sim.SimFS

	mu                   sync.Mutex
	failNextSyncDir      int
	failAllSyncDir       bool
	failMarkerWrite      bool
	failNextMarkerWrites int
	unlinkedMarker       bool
	syncDirErr           error
	writeMarkerErr       error
}

func (f *markerSyncFaultFS) Remove(name string) error {
	err := f.SimFS.Remove(name)
	if err == nil && name == installmarker.FileName {
		f.mu.Lock()
		f.unlinkedMarker = true
		f.mu.Unlock()
	}
	return err
}

func (f *markerSyncFaultFS) Open(name string) (sys.File, error) {
	if name == installmarker.FileName {
		f.mu.Lock()
		if f.failAllSyncDir || f.failMarkerWrite || f.failNextMarkerWrites > 0 {
			if f.failNextMarkerWrites > 0 {
				f.failNextMarkerWrites--
			}
			err := f.writeMarkerErr
			if err == nil {
				err = syscall.EIO
			}
			f.mu.Unlock()
			return nil, err
		}
		f.mu.Unlock()
	}
	return f.SimFS.Open(name)
}

func (f *markerSyncFaultFS) SyncDir() error {
	f.mu.Lock()
	if f.failAllSyncDir {
		err := f.syncDirErr
		if err == nil {
			err = syscall.EIO
		}
		f.mu.Unlock()
		return err
	}
	if f.failNextSyncDir > 0 {
		f.failNextSyncDir--
		err := f.syncDirErr
		if err == nil {
			err = syscall.EIO
		}
		f.mu.Unlock()
		return err
	}
	f.mu.Unlock()
	return f.SimFS.SyncDir()
}

// abortWipingMapEngine extends *mapEngine with SnapshotInstallAborter (wiping
// the persisted checkpoint file just like KV/Queue/Idem/Run do) and uses
// installmarker.Has/Write/Remove on its fault-injectable FileStore.
type abortWipingMapEngine struct {
	*mapEngine
	markerFS       sys.FileStore
	abortCallCount int
	abortMu        sync.Mutex
}

var (
	_ InstallMarkerStore     = (*abortWipingMapEngine)(nil)
	_ SnapshotInstallAborter = (*abortWipingMapEngine)(nil)
)

func (e *abortWipingMapEngine) HasInstallMarker() (bool, error) {
	return installmarker.Has(e.markerFS)
}

func (e *abortWipingMapEngine) WriteInstallMarker() error {
	return installmarker.Write(e.markerFS)
}

func (e *abortWipingMapEngine) RemoveInstallMarker() error {
	return installmarker.Remove(e.markerFS)
}

func (e *abortWipingMapEngine) AbortSnapshotInstall() error {
	e.abortMu.Lock()
	e.abortCallCount++
	e.abortMu.Unlock()
	// Wipe persisted snapshot data on disk, matching KV/Queue/Idem/Run aborters.
	if err := e.fs.Remove(mapCkptFileName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := e.fs.SyncDir(); err != nil {
		return err
	}
	e.mu.Lock()
	e.ckptData = make(map[string]string)
	e.applied = make(map[string]string)
	e.appliedLSN = 0
	e.ckptLSN = 0
	e.spilledThroughLSN = 0
	e.mu.Unlock()
	return nil
}

func (e *abortWipingMapEngine) abortCalls() int {
	e.abortMu.Lock()
	defer e.abortMu.Unlock()
	return e.abortCallCount
}

// TestRuntimeInstallMarkerRemoveFailureThenAbort verifies that when
// RemoveInstallMarker fails AFTER unlinking install.inprogress (e.g., SyncDir
// returns EIO while WAL already contains RecShardReset(snapLSN)), a subsequent
// AbortSnapshotInstall NEVER deletes the installed snapshot data without a
// durable install marker on disk.
func TestRuntimeInstallMarkerRemoveFailureThenAbort(t *testing.T) {
	const (
		shardID    uint32 = 42
		snapTerm   uint64 = 3
		snapLSN    uint64 = 10
		prefixHash uint64 = 0xfeedface12345678
	)

	openEngineRuntime := func(t *testing.T, clk *sim.SimClock, walFS *sim.SimFS, fs *markerSyncFaultFS) (*wal.WAL, *wal.NodeWALCoordinator, *abortWipingMapEngine, *Runtime) {
		t.Helper()
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		baseEng := newMapEngine(mapEngineConfig{
			Mode: VisibilityCommitOverlay,
			FS:   fs.SimFS,
		})
		eng := &abortWipingMapEngine{
			mapEngine: baseEng,
			markerFS:  fs,
		}
		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                   shardID,
			RecordType:                wal.RecKVOp,
			VisibilityMode:            VisibilityCommitOverlay,
			ApplyNeedsPersistedCommit: true,
			Engine:                    eng,
			WAL:                       w,
			WALCoord:                  coord,
			Clock:                     clk,
			DirtySet:                  NewDirtySet(),
			Term:                      1,
			CommitTracking:            true,
			StartFenced:               true,
			ApplyMode:                 ApplyModeManual,
		})
		require.NoError(t, err)
		return w, coord, eng, rt
	}

	t.Run("rewrite_succeeds_during_reset_rollback", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(1001))
		engFS := &markerSyncFaultFS{SimFS: sim.NewSimFS(sim.NewRand(1002))}

		w, coord, eng, rt := openEngineRuntime(t, clk, walFS, engFS)
		require.NoError(t, rt.WipeForInstall())

		// Stage verified snapshot data on disk at snapLSN.
		require.NoError(t, eng.StageSnapshotFiles(snapLSN, map[string]string{"k1": "v1", "k2": "v2"}, true))

		// Fail ONLY the SyncDir inside RemoveInstallMarker (after unlink!).
		// Re-writing install.inprogress during ResetFromSnapshot rollback succeeds.
		engFS.mu.Lock()
		engFS.failNextSyncDir = 1
		engFS.mu.Unlock()

		err := rt.ResetFromSnapshot(context.Background(), snapTerm, snapLSN, prefixHash)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrInstallMarkerIndeterminate)
		require.True(t, engFS.unlinkedMarker, "RemoveInstallMarker must have unlinked the marker before SyncDir failed")

		// Even before AbortSnapshotInstall, the install marker must be restored.
		marked, mErr := installmarker.Has(engFS.SimFS)
		require.NoError(t, mErr)
		require.True(t, marked, "ResetFromSnapshot must restore install marker after failed RemoveInstallMarker")

		// AbortSnapshotInstall now safely wipes snapshot data while marker stays durable.
		require.NoError(t, rt.AbortSnapshotInstall())
		require.False(t, rt.Installing())
		require.True(t, rt.NeedsCatchup())
		require.True(t, rt.Fenced())

		require.NoError(t, rt.Close())
		require.NoError(t, coord.Close())
		require.NoError(t, w.Close())

		// Reopen: MUST detect NeedsCatchup == true (zero silent data loss).
		w2, coord2, _, rt2 := openEngineRuntime(t, clk, walFS, &markerSyncFaultFS{SimFS: engFS.SimFS})
		defer func() {
			_ = rt2.Close()
			_ = coord2.Close()
			_ = w2.Close()
		}()
		require.True(t, rt2.NeedsCatchup(), "reopen after aborted install must latch NeedsCatchup (no silent empty shard at snapLSN)")
		require.True(t, rt2.Fenced())
	})

	t.Run("rewrite_fails_in_reset_then_succeeds_in_abort", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(1011))
		engFS := &markerSyncFaultFS{SimFS: sim.NewSimFS(sim.NewRand(1012))}

		w, coord, eng, rt := openEngineRuntime(t, clk, walFS, engFS)
		require.NoError(t, rt.WipeForInstall())
		require.NoError(t, eng.StageSnapshotFiles(snapLSN, map[string]string{"k1": "v1"}, true))

		// Fail SyncDir on RemoveInstallMarker AND fail the immediate re-write attempt
		// in ResetFromSnapshot, leaving install.inprogress missing on disk when
		// AbortSnapshotInstall is called!
		engFS.mu.Lock()
		engFS.failNextSyncDir = 1
		engFS.failNextMarkerWrites = 1
		engFS.mu.Unlock()

		err := rt.ResetFromSnapshot(context.Background(), snapTerm, snapLSN, prefixHash)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrInstallMarkerIndeterminate)

		markedBeforeAbort, mErr := installmarker.Has(engFS.SimFS)
		require.NoError(t, mErr)
		require.False(t, markedBeforeAbort, "marker must be missing right before AbortSnapshotInstall")

		// AbortSnapshotInstall must re-write install.inprogress BEFORE calling aborter.
		require.NoError(t, rt.AbortSnapshotInstall())
		require.Equal(t, 1, eng.abortCalls(), "aborter should run once marker is durably restored")
		markedAfterAbort, mErr := installmarker.Has(engFS.SimFS)
		require.NoError(t, mErr)
		require.True(t, markedAfterAbort, "AbortSnapshotInstall must restore install.inprogress before wiping snapshot data")

		require.NoError(t, rt.Close())
		require.NoError(t, coord.Close())
		require.NoError(t, w.Close())

		// Reopen: MUST latch NeedsCatchup == true (no silent empty shard at snapLSN).
		w2, coord2, _, rt2 := openEngineRuntime(t, clk, walFS, &markerSyncFaultFS{SimFS: engFS.SimFS})
		defer func() {
			_ = rt2.Close()
			_ = coord2.Close()
			_ = w2.Close()
		}()
		require.True(t, rt2.NeedsCatchup(), "reopen must detect install marker and latch NeedsCatchup")
		require.True(t, rt2.Fenced())
	})

	t.Run("rewrite_fails_in_abort_refuses_to_delete_snapshot_data", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(1021))
		engFS := &markerSyncFaultFS{SimFS: sim.NewSimFS(sim.NewRand(1022))}

		w, coord, eng, rt := openEngineRuntime(t, clk, walFS, engFS)
		require.NoError(t, rt.WipeForInstall())
		require.NoError(t, eng.StageSnapshotFiles(snapLSN, map[string]string{"k1": "v1", "k2": "v2"}, true))

		// Persistent EIO on SyncDir + marker writes so RemoveInstallMarker unlinks
		// the marker and fails SyncDir, AND both re-write attempts fail!
		engFS.mu.Lock()
		engFS.failAllSyncDir = true
		engFS.failMarkerWrite = true
		engFS.mu.Unlock()

		err := rt.ResetFromSnapshot(context.Background(), snapTerm, snapLSN, prefixHash)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrInstallMarkerIndeterminate)
		require.True(t, engFS.unlinkedMarker)
		// Because WriteInstallMarker failed, the shard must stay registered at
		// snapLSN+1 so another shard's WAL reclaim cannot delete RecShardReset(snapLSN).
		wmAfterReset := rt.Watermarks()
		require.True(t, wmAfterReset.WALRegistered, "shard must stay WAL-registered when marker restore fails")
		require.Equal(t, snapLSN+1, wmAfterReset.F, "reclaim floor must stay at snapLSN+1 when marker restore fails")
		require.NoError(t, wmAfterReset.CheckLSNOrder())

		// AbortSnapshotInstall MUST fail with the marker error and MUST NOT invoke
		// aborter.AbortSnapshotInstall() (snapshot data on disk must survive!).
		abortErr := rt.AbortSnapshotInstall()
		require.Error(t, abortErr)
		require.Equal(t, 0, eng.abortCalls(), "AbortSnapshotInstall must NOT delete snapshot data when WriteInstallMarker fails")
		require.False(t, rt.Installing(), "installing flag must be cleared even when abort cannot wipe")
		require.True(t, rt.NeedsCatchup(), "NeedsCatchup must remain latched")
		require.True(t, rt.Fenced(), "shard must remain fenced")
		require.True(t, rt.Watermarks().WALRegistered, "failed abort must keep shard WAL-registered")

		require.NoError(t, rt.Close())
		require.NoError(t, coord.Close())
		require.NoError(t, w.Close())

		// Disk recovers; reopen cleanly. Either NeedsCatchup == true OR full
		// snapshot data at snapLSN is completely intact (ZERO silent data loss!).
		w2, coord2, eng2, rt2 := openEngineRuntime(t, clk, walFS, &markerSyncFaultFS{SimFS: engFS.SimFS})
		defer func() {
			_ = rt2.Close()
			_ = coord2.Close()
			_ = w2.Close()
		}()
		if !rt2.NeedsCatchup() {
			require.Equal(t, snapLSN, rt2.AppliedLSN(), "recovered shard without NeedsCatchup must be at snapLSN")
			v1, ok1 := eng2.Get("k1")
			require.True(t, ok1, "snapshot key k1 must not be silently lost")
			require.Equal(t, "v1", v1)
			v2, ok2 := eng2.Get("k2")
			require.True(t, ok2, "snapshot key k2 must not be silently lost")
			require.Equal(t, "v2", v2)
		}
	})
}
