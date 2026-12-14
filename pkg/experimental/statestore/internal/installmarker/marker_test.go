package installmarker_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

var (
	errFaultList    = errors.New("injected list fault")
	errFaultOpen    = errors.New("injected open fault")
	errFaultWrite   = errors.New("injected write fault")
	errFaultSync    = errors.New("injected fdatasync fault")
	errFaultClose   = errors.New("injected close fault")
	errFaultSyncDir = errors.New("injected syncdir fault")
	errFaultRemove  = errors.New("injected remove fault")
)

type faultFS struct {
	base sys.FileStore

	listErr     error
	openErr     error
	writeErr    error
	fdatasyncEr error
	closeErr    error
	removeErr   error

	// syncDirErrs pops one error per SyncDir call when non-empty; falls back to syncDirErr.
	syncDirErrs []error
	syncDirErr  error

	syncDirCalls int
	removeCalls  int
}

func (f *faultFS) Open(name string) (sys.File, error) {
	if f.openErr != nil {
		return nil, f.openErr
	}
	inner, err := f.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &faultFile{File: inner, fs: f}, nil
}

func (f *faultFS) Remove(name string) error {
	f.removeCalls++
	if f.removeErr != nil {
		return f.removeErr
	}
	return f.base.Remove(name)
}

func (f *faultFS) Rename(oldName, newName string) error {
	return f.base.Rename(oldName, newName)
}

func (f *faultFS) List() ([]string, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.base.List()
}

func (f *faultFS) SyncDir() error {
	f.syncDirCalls++
	if len(f.syncDirErrs) > 0 {
		err := f.syncDirErrs[0]
		f.syncDirErrs = f.syncDirErrs[1:]
		if err != nil {
			return err
		}
		return f.base.SyncDir()
	}
	if f.syncDirErr != nil {
		return f.syncDirErr
	}
	return f.base.SyncDir()
}

type faultFile struct {
	sys.File
	fs *faultFS
}

func (f *faultFile) Pwrite(p []byte, off int64) (int, error) {
	if f.fs.writeErr != nil {
		return 0, f.fs.writeErr
	}
	return f.File.Pwrite(p, off)
}

func (f *faultFile) Fdatasync() error {
	if f.fs.fdatasyncEr != nil {
		return f.fs.fdatasyncEr
	}
	return f.File.Fdatasync()
}

func (f *faultFile) Close() error {
	innerErr := f.File.Close()
	if f.fs.closeErr != nil {
		return f.fs.closeErr
	}
	return innerErr
}

func TestInstallMarkerBasicLifecycleAndAlignedIO(t *testing.T) {
	sfs := sim.NewSimFS(sim.NewRand(1))
	sfs.SetRequireAlignedIO(4096)

	has, err := installmarker.Has(sfs)
	require.NoError(t, err)
	require.False(t, has)

	require.NoError(t, installmarker.Write(sfs))
	has, err = installmarker.Has(sfs)
	require.NoError(t, err)
	require.True(t, has)

	// Verify the canonical filename exists in durable snapshot after simulated crash.
	sfs.Crash(sim.PowerLossDropAll)
	has, err = installmarker.Has(sfs)
	require.NoError(t, err)
	require.True(t, has, "install.inprogress must survive crash")
	names, err := sfs.List()
	require.NoError(t, err)
	require.Contains(t, names, installmarker.FileName)
	require.Equal(t, "install.inprogress", installmarker.FileName)

	// Remove is durable across crash and idempotent on repeat calls.
	require.NoError(t, installmarker.Remove(sfs))
	sfs.Crash(sim.PowerLossDropAll)
	has, err = installmarker.Has(sfs)
	require.NoError(t, err)
	require.False(t, has, "removed install.inprogress must stay absent after crash")
	require.NoError(t, installmarker.Remove(sfs))
}

func TestInstallMarkerNilFileStore(t *testing.T) {
	has, err := installmarker.Has(nil)
	require.NoError(t, err)
	require.False(t, has)
	require.NoError(t, installmarker.Write(nil))
	require.NoError(t, installmarker.Remove(nil))
}

func TestInstallMarkerHasNeverSwallowsListError(t *testing.T) {
	base := sim.NewSimFS(sim.NewRand(1))
	require.NoError(t, installmarker.Write(base))

	ffs := &faultFS{base: base, listErr: errFaultList}
	has, err := installmarker.Has(ffs)
	require.False(t, has)
	require.ErrorIs(t, err, errFaultList)
}

func TestInstallMarkerWriteFailCleanRemoveNotIndeterminate(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(ffs *faultFS)
		wantCause error
	}{
		{
			name:      "open_fail",
			setup:     func(ffs *faultFS) { ffs.openErr = errFaultOpen },
			wantCause: errFaultOpen,
		},
		{
			name:      "pwrite_fail",
			setup:     func(ffs *faultFS) { ffs.writeErr = errFaultWrite },
			wantCause: errFaultWrite,
		},
		{
			name:      "fdatasync_fail",
			setup:     func(ffs *faultFS) { ffs.fdatasyncEr = errFaultSync },
			wantCause: errFaultSync,
		},
		{
			name:      "close_fail",
			setup:     func(ffs *faultFS) { ffs.closeErr = errFaultClose },
			wantCause: errFaultClose,
		},
		{
			name: "syncdir_fail_then_clean_cleanup_syncdir",
			setup: func(ffs *faultFS) {
				ffs.syncDirErrs = []error{errFaultSyncDir, nil}
			},
			wantCause: errFaultSyncDir,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := sim.NewSimFS(sim.NewRand(1))
			ffs := &faultFS{base: base}
			tc.setup(ffs)

			err := installmarker.Write(ffs)
			require.ErrorIs(t, err, tc.wantCause)
			require.NotErrorIs(t, err, installmarker.ErrIndeterminate,
				"clean rollback must NOT wrap ErrIndeterminate")

			has, hErr := installmarker.Has(base)
			require.NoError(t, hErr)
			require.False(t, has, "failed write must clean up newly created marker")

			base.Crash(sim.PowerLossDropAll)
			has, hErr = installmarker.Has(base)
			require.NoError(t, hErr)
			require.False(t, has, "cleanup removal must be synced across crash")
		})
	}
}

func TestInstallMarkerDoubleFaultReturnsIndeterminate(t *testing.T) {
	t.Run("write_fail_and_cleanup_remove_fail", func(t *testing.T) {
		base := sim.NewSimFS(sim.NewRand(1))
		ffs := &faultFS{
			base:      base,
			writeErr:  errFaultWrite,
			removeErr: errFaultRemove,
		}

		err := installmarker.Write(ffs)
		require.ErrorIs(t, err, errFaultWrite)
		require.ErrorIs(t, err, errFaultRemove)
		require.ErrorIs(t, err, installmarker.ErrIndeterminate)

		// The file is still present on disk because cleanup Remove failed.
		has, hErr := installmarker.Has(base)
		require.NoError(t, hErr)
		require.True(t, has)
	})

	t.Run("write_fail_and_cleanup_syncdir_fail", func(t *testing.T) {
		base := sim.NewSimFS(sim.NewRand(1))
		ffs := &faultFS{
			base:       base,
			writeErr:   errFaultWrite,
			syncDirErr: errFaultSyncDir,
		}

		err := installmarker.Write(ffs)
		require.ErrorIs(t, err, errFaultWrite)
		require.ErrorIs(t, err, errFaultSyncDir)
		require.ErrorIs(t, err, installmarker.ErrIndeterminate)
		require.Equal(t, 1, ffs.removeCalls)
	})

	t.Run("syncdir_fail_and_cleanup_syncdir_fail", func(t *testing.T) {
		base := sim.NewSimFS(sim.NewRand(1))
		ffs := &faultFS{
			base:       base,
			syncDirErr: errFaultSyncDir,
		}

		err := installmarker.Write(ffs)
		require.ErrorIs(t, err, errFaultSyncDir)
		require.ErrorIs(t, err, installmarker.ErrIndeterminate)
		require.Equal(t, 1, ffs.removeCalls)
		require.Equal(t, 2, ffs.syncDirCalls)
	})

	t.Run("list_fail_before_write", func(t *testing.T) {
		base := sim.NewSimFS(sim.NewRand(1))
		ffs := &faultFS{
			base:    base,
			listErr: errFaultList,
		}

		err := installmarker.Write(ffs)
		require.ErrorIs(t, err, errFaultList)
		require.ErrorIs(t, err, installmarker.ErrIndeterminate)
		require.Equal(t, 0, ffs.removeCalls, "must not remove when existence is unknown")
	})
}

func TestInstallMarkerPreExistingMarkerNotDeletedOnWriteFail(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(ffs *faultFS)
		wantCause error
	}{
		{
			name:      "open_fail",
			setup:     func(ffs *faultFS) { ffs.openErr = errFaultOpen },
			wantCause: errFaultOpen,
		},
		{
			name:      "pwrite_fail",
			setup:     func(ffs *faultFS) { ffs.writeErr = errFaultWrite },
			wantCause: errFaultWrite,
		},
		{
			name:      "fdatasync_fail",
			setup:     func(ffs *faultFS) { ffs.fdatasyncEr = errFaultSync },
			wantCause: errFaultSync,
		},
		{
			name:      "syncdir_fail",
			setup:     func(ffs *faultFS) { ffs.syncDirErr = errFaultSyncDir },
			wantCause: errFaultSyncDir,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := sim.NewSimFS(sim.NewRand(1))
			require.NoError(t, installmarker.Write(base))

			ffs := &faultFS{base: base}
			tc.setup(ffs)

			err := installmarker.Write(ffs)
			require.ErrorIs(t, err, tc.wantCause)
			require.ErrorIs(t, err, installmarker.ErrIndeterminate)
			require.Equal(t, 0, ffs.removeCalls, "must NEVER delete a pre-existing marker")

			has, hErr := installmarker.Has(base)
			require.NoError(t, hErr)
			require.True(t, has, "pre-existing marker must remain present")

			base.Crash(sim.PowerLossDropAll)
			has, hErr = installmarker.Has(base)
			require.NoError(t, hErr)
			require.True(t, has, "pre-existing marker must survive crash")
		})
	}
}

func TestInstallMarkerRemoveFaultsAndIdempotency(t *testing.T) {
	t.Run("remove_not_exist_still_syncs_dir", func(t *testing.T) {
		base := sim.NewSimFS(sim.NewRand(1))
		ffs := &faultFS{base: base}
		require.NoError(t, installmarker.Remove(ffs))
		require.Equal(t, 1, ffs.syncDirCalls)
	})

	t.Run("remove_io_error_wraps_indeterminate", func(t *testing.T) {
		base := sim.NewSimFS(sim.NewRand(1))
		require.NoError(t, installmarker.Write(base))
		ffs := &faultFS{base: base, removeErr: errFaultRemove}

		err := installmarker.Remove(ffs)
		require.ErrorIs(t, err, errFaultRemove)
		require.ErrorIs(t, err, installmarker.ErrIndeterminate)

		has, hErr := installmarker.Has(base)
		require.NoError(t, hErr)
		require.True(t, has)
	})

	t.Run("remove_syncdir_error_wraps_indeterminate", func(t *testing.T) {
		base := sim.NewSimFS(sim.NewRand(1))
		require.NoError(t, installmarker.Write(base))
		ffs := &faultFS{base: base, syncDirErr: errFaultSyncDir}

		err := installmarker.Remove(ffs)
		require.ErrorIs(t, err, errFaultSyncDir)
		require.ErrorIs(t, err, installmarker.ErrIndeterminate)
	})

	t.Run("os_filestore_roundtrip", func(t *testing.T) {
		osfs, err := sys.NewOSFileStore(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, installmarker.Write(osfs))
		has, err := installmarker.Has(osfs)
		require.NoError(t, err)
		require.True(t, has)
		require.NoError(t, installmarker.Remove(osfs))
		has, err = installmarker.Has(osfs)
		require.NoError(t, err)
		require.False(t, has)
		// Second remove returns nil (os.ErrNotExist is idempotent).
		require.NoError(t, installmarker.Remove(osfs))
		_, statErr := os.Stat(installmarker.FileName)
		require.True(t, os.IsNotExist(statErr))
	})
}

func TestInstallMarkerVFSRoundTripAndCanonicalFilename(t *testing.T) {
	t.Run("mem_vfs", func(t *testing.T) {
		mem := vfs.NewMem()
		dir := "/data/shard.marker"

		has, err := installmarker.HasVFS(mem, dir)
		require.NoError(t, err)
		require.False(t, has)

		// Idempotent remove when marker dir does not exist yet.
		require.NoError(t, installmarker.RemoveVFS(mem, dir))

		require.NoError(t, installmarker.WriteVFS(mem, dir))
		has, err = installmarker.HasVFS(mem, dir)
		require.NoError(t, err)
		require.True(t, has)

		_, statErr := mem.Stat(mem.PathJoin(dir, installmarker.FileName))
		require.NoError(t, statErr)

		require.NoError(t, installmarker.RemoveVFS(mem, dir))
		has, err = installmarker.HasVFS(mem, dir)
		require.NoError(t, err)
		require.False(t, has)
	})

	t.Run("os_vfs", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "kv.marker")
		require.NoError(t, installmarker.WriteVFS(vfs.Default, dir))
		has, err := installmarker.HasVFS(vfs.Default, dir)
		require.NoError(t, err)
		require.True(t, has)
		_, statErr := os.Stat(filepath.Join(dir, installmarker.FileName))
		require.NoError(t, statErr)

		require.NoError(t, installmarker.RemoveVFS(vfs.Default, dir))
		has, err = installmarker.HasVFS(vfs.Default, dir)
		require.NoError(t, err)
		require.False(t, has)
	})
}
